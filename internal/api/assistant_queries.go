package api

import (
	"database/sql"

	"github.com/subham/ai-ledger/internal/assistant"
	"github.com/subham/ai-ledger/internal/ledger"
)

// These mirror the query logic in ListAccounts/ListTransactions, kept
// as standalone functions (rather than reusing the handler methods
// directly) so wiring up the assistant doesn't require refactoring
// your existing, working handlers.

func FetchAccountsForAssistant(db *sql.DB, store *ledger.Store, userID int64) ([]assistant.AccountInfo, error) {
	rows, err := db.Query(`SELECT id, name, type FROM accounts WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []assistant.AccountInfo
	for rows.Next() {
		var a assistant.AccountInfo
		if err := rows.Scan(&a.ID, &a.Name, &a.Type); err != nil {
			return nil, err
		}
		balance, err := store.AccountBalanceForUser(userID, a.ID)
		if err != nil {
			return nil, err
		}
		a.BalanceCents = balance
		out = append(out, a)
	}
	return out, rows.Err()
}

func FetchTransactionsForAssistant(db *sql.DB, userID int64, limit int) ([]assistant.TransactionInfo, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}

	rows, err := db.Query(`
		SELECT t.id, t.description, e.account_id, e.entry_type, e.amount_cents
		FROM transactions t
		JOIN transaction_entries e ON e.transaction_id = t.id
		WHERE t.user_id = $1
		ORDER BY t.id DESC, e.id ASC
		LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := map[int64]*assistant.TransactionInfo{}
	var order []int64

	for rows.Next() {
		var id int64
		var desc string
		var entry assistant.EntryInfo
		if err := rows.Scan(&id, &desc, &entry.AccountID, &entry.Type, &entry.AmountCents); err != nil {
			return nil, err
		}
		tx, ok := byID[id]
		if !ok {
			tx = &assistant.TransactionInfo{ID: id, Description: desc}
			byID[id] = tx
			order = append(order, id)
		}
		tx.Entries = append(tx.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]assistant.TransactionInfo, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}
