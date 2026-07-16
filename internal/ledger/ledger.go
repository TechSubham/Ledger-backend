// Package ledger implements the core double-entry bookkeeping logic.
// It has no knowledge of HTTP, JSON, or routing — just accounting rules.
// This separation means the logic can be unit-tested in isolation and
// reused behind any transport layer.
package ledger

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"

	"github.com/lib/pq"
)

// EntryType is either a debit or a credit leg of a transaction.
type EntryType string

const (
	Debit  EntryType = "debit"
	Credit EntryType = "credit"
)

// AccountType categorizes an account for reporting purposes.
type AccountType string

const (
	Asset     AccountType = "asset"
	Liability AccountType = "liability"
	Expense   AccountType = "expense"
	Income    AccountType = "income"
	Equity    AccountType = "equity"
)

// Account represents a single ledger account.
type Account struct {
	ID   int64
	Name string
	Type AccountType
}

// Entry is one leg of a transaction: money moving in or out of a
// single account. AmountCents is always positive; the sign/direction
// comes from EntryType, not the amount itself.
type Entry struct {
	AccountID   int64
	Type        EntryType
	AmountCents int64
}

// Transaction is a logical event made up of two or more balanced entries.
type Transaction struct {
	ID          int64
	Description string
	Entries     []Entry
}

var (
	// ErrUnbalanced is returned when total debits != total credits.
	ErrUnbalanced = errors.New("ledger: transaction entries are not balanced (debits must equal credits)")
	// ErrTooFewEntries is returned when a transaction has fewer than 2 entries.
	ErrTooFewEntries = errors.New("ledger: a transaction needs at least two entries")
	// ErrInvalidAmount is returned when an entry has a zero or negative amount.
	ErrInvalidAmount = errors.New("ledger: entry amount must be positive")
	// ErrInsufficientFunds is returned when a transaction would push
	// an asset account's balance below zero.
	ErrInsufficientFunds = errors.New("ledger: transaction would overdraw an asset account")
	// ErrAccountNotFound is returned when an account does not exist
	// in the current ledger scope.
	ErrAccountNotFound = errors.New("ledger: account not found")
)

// Validate checks the fundamental double-entry invariant: every
// transaction's debits must exactly equal its credits. This is the
// single most important rule in the whole system — if this function
// is wrong, the books can never be trusted.
func Validate(entries []Entry) error {
	if len(entries) < 2 {
		return ErrTooFewEntries
	}

	var totalDebits, totalCredits int64
	for _, e := range entries {
		if e.AmountCents <= 0 {
			return ErrInvalidAmount
		}
		switch e.Type {
		case Debit:
			totalDebits += e.AmountCents
		case Credit:
			totalCredits += e.AmountCents
		default:
			return fmt.Errorf("ledger: unknown entry type %q", e.Type)
		}
	}

	if totalDebits != totalCredits {
		return ErrUnbalanced
	}
	return nil
}

// Store wraps a *sql.DB and provides ledger operations backed by Postgres.
type Store struct {
	db *sql.DB
}

// NewStore creates a ledger Store from an existing DB connection.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// CreateTransaction validates the entries, then writes the transaction
// and all its entries inside a single SQL transaction so the write is
// all-or-nothing: either the whole balanced transaction lands, or none
// of it does.
func (s *Store) CreateTransaction(description string, entries []Entry) (*Transaction, error) {
	tx, _, err := s.CreateTransactionIdempotent(description, entries, "")
	return tx, err
}

func (s *Store) CreateTransactionForUser(userID int64, description string, entries []Entry, idempotencyKey string) (tx *Transaction, replayed bool, err error) {
	return s.createTransaction(userID, description, entries, idempotencyKey)
}

// CreateTransactionIdempotent behaves like CreateTransaction, but if
// idempotencyKey is non-empty, it guarantees the same key can never
// produce two transactions — even under concurrent requests.
//
// This mirrors how Stripe's own API handles retries: a client that
// times out waiting for a response can safely resend the exact same
// request with the exact same key, and will get back the original
// result instead of being charged twice.
//
// It's also concurrency-safe against a different problem: two
// simultaneous transactions touching the SAME account. Before writing
// anything, it locks every account row involved (via SELECT ... FOR
// UPDATE) and checks that no asset account would be overdrawn. Any
// other transaction trying to touch the same account has to wait for
// this one to commit or roll back first — so two concurrent
// withdrawals can never both succeed based on stale balance reads.
func (s *Store) CreateTransactionIdempotent(description string, entries []Entry, idempotencyKey string) (tx *Transaction, replayed bool, err error) {
	return s.createTransaction(0, description, entries, idempotencyKey)
}

func (s *Store) createTransaction(userID int64, description string, entries []Entry, idempotencyKey string) (tx *Transaction, replayed bool, err error) {
	if idempotencyKey != "" {
		// Fast path: if we've already seen this key, return the
		// original result without touching the write path at all.
		if existing, err := s.transactionByIdempotencyKey(userID, idempotencyKey); err == nil {
			return existing, true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}

	if err := Validate(entries); err != nil {
		return nil, false, err
	}

	dbTx, err := s.db.Begin()
	if err != nil {
		return nil, false, fmt.Errorf("ledger: begin tx: %w", err)
	}
	defer dbTx.Rollback()

	if err := lockAccountsAndCheckFunds(dbTx, userID, entries); err != nil {
		return nil, false, err
	}

	var txID int64
	if userID > 0 {
		err = dbTx.QueryRow(
			`INSERT INTO transactions (user_id, description) VALUES ($1, $2) RETURNING id`,
			userID, description,
		).Scan(&txID)
	} else {
		err = dbTx.QueryRow(
			`INSERT INTO transactions (description) VALUES ($1) RETURNING id`,
			description,
		).Scan(&txID)
	}
	if err != nil {
		return nil, false, fmt.Errorf("ledger: insert transaction: %w", err)
	}

	stmt, err := dbTx.Prepare(
		`INSERT INTO transaction_entries (transaction_id, account_id, entry_type, amount_cents)
		 VALUES ($1, $2, $3, $4)`,
	)
	if err != nil {
		return nil, false, fmt.Errorf("ledger: prepare entry insert: %w", err)
	}
	defer stmt.Close()

	for _, e := range entries {
		if _, err := stmt.Exec(txID, e.AccountID, string(e.Type), e.AmountCents); err != nil {
			return nil, false, fmt.Errorf("ledger: insert entry: %w", err)
		}
	}

	if idempotencyKey != "" {
		// Claim the idempotency key inside the SAME transaction as the
		// write. The key column is PRIMARY KEY, so if another request
		// with the same key committed first, this INSERT fails with a
		// unique-violation and our whole transaction (including the
		// transaction/entries we just wrote) rolls back — no duplicate
		// is ever left behind.
		if userID > 0 {
			_, err = dbTx.Exec(
				`INSERT INTO idempotency_keys (user_id, key, transaction_id) VALUES ($1, $2, $3)`,
				userID, idempotencyKey, txID,
			)
		} else {
			_, err = dbTx.Exec(
				`INSERT INTO idempotency_keys (key, transaction_id) VALUES ($1, $2)`,
				idempotencyKey, txID,
			)
		}
		if err != nil {
			if isUniqueViolation(err) {
				// We lost the race. Our writes above will roll back via
				// the deferred Rollback(). Fetch the winner's result instead.
				existing, fetchErr := s.transactionByIdempotencyKey(userID, idempotencyKey)
				if fetchErr != nil {
					return nil, false, fmt.Errorf("ledger: lost idempotency race but couldn't fetch winner: %w", fetchErr)
				}
				return existing, true, nil
			}
			return nil, false, fmt.Errorf("ledger: claim idempotency key: %w", err)
		}
	}

	if err := dbTx.Commit(); err != nil {
		return nil, false, fmt.Errorf("ledger: commit: %w", err)
	}

	return &Transaction{ID: txID, Description: description, Entries: entries}, false, nil
}

// lockAccountsAndCheckFunds locks every account touched by entries
// (via SELECT ... FOR UPDATE, inside the caller's open transaction)
// and verifies the transaction wouldn't overdraw any asset account.
//
// Locking happens in ascending account-ID order regardless of the
// order entries were given in. This matters: if two concurrent
// transactions both touch accounts 1 and 2, but one locks 1-then-2
// while the other locks 2-then-1, they can deadlock waiting on each
// other. A consistent lock order makes that impossible — every
// transaction queues for the same accounts in the same sequence.
func lockAccountsAndCheckFunds(dbTx *sql.Tx, userID int64, entries []Entry) error {
	// Net each account's debit/credit delta from this transaction's
	// entries, and collect the unique account IDs in sorted order.
	delta := map[int64]int64{} // positive = net debit, negative = net credit
	var accountIDs []int64
	seen := map[int64]bool{}
	for _, e := range entries {
		if !seen[e.AccountID] {
			seen[e.AccountID] = true
			accountIDs = append(accountIDs, e.AccountID)
		}
		if e.Type == Debit {
			delta[e.AccountID] += e.AmountCents
		} else {
			delta[e.AccountID] -= e.AmountCents
		}
	}
	sort.Slice(accountIDs, func(i, j int) bool { return accountIDs[i] < accountIDs[j] })

	for _, accountID := range accountIDs {
		var accType string
		var err error
		if userID > 0 {
			err = dbTx.QueryRow(
				`SELECT type FROM accounts WHERE id = $1 AND user_id = $2 FOR UPDATE`, accountID, userID,
			).Scan(&accType)
		} else {
			err = dbTx.QueryRow(
				`SELECT type FROM accounts WHERE id = $1 FOR UPDATE`, accountID,
			).Scan(&accType)
		}
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: account %d", ErrAccountNotFound, accountID)
			}
			return fmt.Errorf("ledger: lock account %d: %w", accountID, err)
		}

		if AccountType(accType) != Asset {
			// Overdraft protection only applies to asset accounts
			// (e.g. Cash, Bank) — expense/income/liability/equity
			// accounts are allowed to carry whatever balance the
			// accounting entries produce.
			continue
		}

		var debitSum, creditSum sql.NullInt64
		err = dbTx.QueryRow(`
			SELECT
				COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = 'debit'), 0),
				COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = 'credit'), 0)
			FROM transaction_entries
			WHERE account_id = $1
		`, accountID).Scan(&debitSum, &creditSum)
		if err != nil {
			return fmt.Errorf("ledger: sum entries for account %d: %w", accountID, err)
		}

		currentBalance := debitSum.Int64 - creditSum.Int64
		prospectiveBalance := currentBalance + delta[accountID]
		if prospectiveBalance < 0 {
			return fmt.Errorf("%w: account %d would go to %d cents", ErrInsufficientFunds, accountID, prospectiveBalance)
		}
	}

	return nil
}

// transactionByIdempotencyKey looks up the transaction previously
// created for a given key, returning sql.ErrNoRows if the key hasn't
// been used yet.
func (s *Store) transactionByIdempotencyKey(userID int64, key string) (*Transaction, error) {
	var txID int64
	var err error
	if userID > 0 {
		err = s.db.QueryRow(
			`SELECT transaction_id FROM idempotency_keys WHERE user_id = $1 AND key = $2`, userID, key,
		).Scan(&txID)
	} else {
		err = s.db.QueryRow(
			`SELECT transaction_id FROM idempotency_keys WHERE key = $1`, key,
		).Scan(&txID)
	}
	if err != nil {
		return nil, err
	}
	if userID > 0 {
		return s.TransactionByIDForUser(userID, txID)
	}
	return s.TransactionByID(txID)
}

// TransactionByID fetches a transaction and all of its entries.
func (s *Store) TransactionByID(id int64) (*Transaction, error) {
	var description string
	err := s.db.QueryRow(`SELECT description FROM transactions WHERE id = $1`, id).Scan(&description)
	if err != nil {
		return nil, fmt.Errorf("ledger: fetch transaction: %w", err)
	}

	rows, err := s.db.Query(
		`SELECT account_id, entry_type, amount_cents FROM transaction_entries WHERE transaction_id = $1 ORDER BY id`,
		id,
	)
	if err != nil {
		return nil, fmt.Errorf("ledger: fetch entries: %w", err)
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var e Entry
		var entryType string
		if err := rows.Scan(&e.AccountID, &entryType, &e.AmountCents); err != nil {
			return nil, fmt.Errorf("ledger: scan entry: %w", err)
		}
		e.Type = EntryType(entryType)
		entries = append(entries, e)
	}

	return &Transaction{ID: id, Description: description, Entries: entries}, nil
}

// TransactionByIDForUser fetches a transaction owned by one user.
func (s *Store) TransactionByIDForUser(userID, id int64) (*Transaction, error) {
	var description string
	err := s.db.QueryRow(`SELECT description FROM transactions WHERE id = $1 AND user_id = $2`, id, userID).Scan(&description)
	if err != nil {
		return nil, fmt.Errorf("ledger: fetch transaction: %w", err)
	}

	rows, err := s.db.Query(
		`SELECT e.account_id, e.entry_type, e.amount_cents
		 FROM transaction_entries e
		 JOIN transactions t ON t.id = e.transaction_id
		 JOIN accounts a ON a.id = e.account_id
		 WHERE e.transaction_id = $1
		   AND t.user_id = $2
		   AND a.user_id = $2
		 ORDER BY e.id`,
		id, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("ledger: fetch entries: %w", err)
	}
	defer rows.Close()

	var entries []Entry
	for rows.Next() {
		var e Entry
		var entryType string
		if err := rows.Scan(&e.AccountID, &entryType, &e.AmountCents); err != nil {
			return nil, fmt.Errorf("ledger: scan entry: %w", err)
		}
		e.Type = EntryType(entryType)
		entries = append(entries, e)
	}

	return &Transaction{ID: id, Description: description, Entries: entries}, nil
}

// isUniqueViolation checks whether err is a Postgres unique
// constraint violation (SQLSTATE 23505), without importing the
// lib/pq driver package directly into this file's public API.
func isUniqueViolation(err error) bool {
	if pqErr, ok := err.(*pq.Error); ok {
		return pqErr.Code == "23505"
	}
	return false
}

// AccountBalance computes an account's balance by summing its entries.
// It is deliberately recomputed from the transaction log every time,
// rather than stored as a running counter, so that the balance is
// always a true reflection of history — this is what makes the ledger
// tamper-evident: you can't corrupt the balance without corrupting the
// underlying entries, and every entry is auditable.
//
// Sign convention: for asset/expense accounts, debits increase the
// balance. For liability/income/equity accounts, credits increase the
// balance. This mirrors standard accounting convention.
func (s *Store) AccountBalance(accountID int64) (int64, error) {
	var accType string
	err := s.db.QueryRow(`SELECT type FROM accounts WHERE id = $1`, accountID).Scan(&accType)
	if err != nil {
		return 0, fmt.Errorf("ledger: lookup account: %w", err)
	}

	var debitSum, creditSum sql.NullInt64
	err = s.db.QueryRow(`
		SELECT
			COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = 'debit'), 0),
			COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = 'credit'), 0)
		FROM transaction_entries
		WHERE account_id = $1
	`, accountID).Scan(&debitSum, &creditSum)
	if err != nil {
		return 0, fmt.Errorf("ledger: sum entries: %w", err)
	}

	debits, credits := debitSum.Int64, creditSum.Int64

	switch AccountType(accType) {
	case Asset, Expense:
		return debits - credits, nil
	case Liability, Income, Equity:
		return credits - debits, nil
	default:
		return 0, fmt.Errorf("ledger: unknown account type %q", accType)
	}
}

// AccountBalanceForUser computes a balance only if the account belongs to userID.
func (s *Store) AccountBalanceForUser(userID, accountID int64) (int64, error) {
	var accType string
	err := s.db.QueryRow(`SELECT type FROM accounts WHERE id = $1 AND user_id = $2`, accountID, userID).Scan(&accType)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%w: account %d", ErrAccountNotFound, accountID)
		}
		return 0, fmt.Errorf("ledger: lookup account: %w", err)
	}

	var debitSum, creditSum sql.NullInt64
	err = s.db.QueryRow(`
		SELECT
			COALESCE(SUM(e.amount_cents) FILTER (WHERE e.entry_type = 'debit'), 0),
			COALESCE(SUM(e.amount_cents) FILTER (WHERE e.entry_type = 'credit'), 0)
		FROM transaction_entries e
		JOIN transactions t ON t.id = e.transaction_id
		WHERE e.account_id = $1
		  AND t.user_id = $2
	`, accountID, userID).Scan(&debitSum, &creditSum)
	if err != nil {
		return 0, fmt.Errorf("ledger: sum entries: %w", err)
	}

	debits, credits := debitSum.Int64, creditSum.Int64

	switch AccountType(accType) {
	case Asset, Expense:
		return debits - credits, nil
	case Liability, Income, Equity:
		return credits - debits, nil
	default:
		return 0, fmt.Errorf("ledger: unknown account type %q", accType)
	}
}

// Reconcile checks system-wide integrity: across ALL transactions,
// total debits must equal total credits. If this ever fails, it means
// data was written outside of CreateTransaction (e.g. a manual SQL
// edit), because CreateTransaction can never produce unbalanced data.
func (s *Store) Reconcile() (balanced bool, totalDebits int64, totalCredits int64, err error) {
	err = s.db.QueryRow(`
		SELECT
			COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = 'debit'), 0),
			COALESCE(SUM(amount_cents) FILTER (WHERE entry_type = 'credit'), 0)
		FROM transaction_entries
	`).Scan(&totalDebits, &totalCredits)
	if err != nil {
		return false, 0, 0, fmt.Errorf("ledger: reconcile query: %w", err)
	}
	return totalDebits == totalCredits, totalDebits, totalCredits, nil
}

// ReconcileForUser checks integrity across one user's transactions.
func (s *Store) ReconcileForUser(userID int64) (balanced bool, totalDebits int64, totalCredits int64, err error) {
	err = s.db.QueryRow(`
		SELECT
			COALESCE(SUM(e.amount_cents) FILTER (WHERE e.entry_type = 'debit'), 0),
			COALESCE(SUM(e.amount_cents) FILTER (WHERE e.entry_type = 'credit'), 0)
		FROM transaction_entries e
		JOIN transactions t ON t.id = e.transaction_id
		JOIN accounts a ON a.id = e.account_id
		WHERE t.user_id = $1
		  AND a.user_id = $1
	`, userID).Scan(&totalDebits, &totalCredits)
	if err != nil {
		return false, 0, 0, fmt.Errorf("ledger: reconcile query: %w", err)
	}
	return totalDebits == totalCredits, totalDebits, totalCredits, nil
}
