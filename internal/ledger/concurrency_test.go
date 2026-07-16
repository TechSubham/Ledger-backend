package ledger

import (
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"

	_ "github.com/lib/pq"
)

// openTestDB connects to a real Postgres instance for integration
// testing. Skips the test entirely if LEDGER_TEST_DSN isn't set, so
// `go test ./...` still works fine in environments without a DB.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LEDGER_TEST_DSN")
	if dsn == "" {
		t.Skip("LEDGER_TEST_DSN not set, skipping integration test (needs a real Postgres)")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("failed to ping test db: %v", err)
	}
	return db
}

// resetTestData wipes transactional data (but keeps the seeded
// accounts) so each test run starts from a known state.
func resetTestData(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.Exec(`TRUNCATE idempotency_keys, transaction_entries, transactions RESTART IDENTITY CASCADE`)
	if err != nil {
		t.Fatalf("failed to reset test data: %v", err)
	}
}

// TestConcurrentWithdrawals_CannotOverdraw is the actual proof point
// for the concurrency-safety feature: it fires many concurrent
// withdrawal transactions against a single asset account with a
// limited balance, and confirms that the account never goes negative
// — no matter how the goroutines interleave.
//
// Run with: LEDGER_TEST_DSN="host=localhost port=5432 user=postgres password=postgres dbname=ai_ledger_test sslmode=disable" go test ./internal/ledger/... -run TestConcurrentWithdrawals -v
func TestConcurrentWithdrawals_CannotOverdraw(t *testing.T) {
	db := openTestDB(t)
	defer db.Close()
	resetTestData(t, db)

	store := NewStore(db)

	// Cash (id 1, asset) starts with a known balance: fund it with a
	// single deposit from Salary (id 4, income) first.
	const startingBalanceCents = 100_00 // ₹100.00
	if _, err := store.CreateTransaction("Starting balance", []Entry{
		{AccountID: 1, Type: Debit, AmountCents: startingBalanceCents},
		{AccountID: 4, Type: Credit, AmountCents: startingBalanceCents},
	}); err != nil {
		t.Fatalf("failed to set up starting balance: %v", err)
	}

	// Fire 20 concurrent withdrawals of ₹10 each against Cash. Total
	// demand is ₹200 against a ₹100 balance — at most 10 can succeed.
	// Without correct locking, more than 10 could succeed because
	// concurrent goroutines might all read the same stale balance
	// before any of them commit.
	const numWithdrawals = 20
	const withdrawalCents = 10_00 // ₹10.00

	var wg sync.WaitGroup
	successCount := 0
	insufficientCount := 0
	var mu sync.Mutex

	for i := 0; i < numWithdrawals; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.CreateTransaction("Concurrent withdrawal", []Entry{
				{AccountID: 3, Type: Debit, AmountCents: withdrawalCents},  // Groceries (expense)
				{AccountID: 1, Type: Credit, AmountCents: withdrawalCents}, // Cash (asset)
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successCount++
			case isInsufficientFunds(err):
				insufficientCount++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	if successCount != 10 {
		t.Errorf("expected exactly 10 successful withdrawals (₹100 balance / ₹10 each), got %d", successCount)
	}
	if successCount+insufficientCount != numWithdrawals {
		t.Errorf("expected all %d requests to resolve to success or insufficient-funds, got %d success + %d insufficient = %d total",
			numWithdrawals, successCount, insufficientCount, successCount+insufficientCount)
	}

	finalBalance, err := store.AccountBalance(1)
	if err != nil {
		t.Fatalf("failed to fetch final balance: %v", err)
	}
	if finalBalance < 0 {
		t.Fatalf("CRITICAL: Cash balance went negative (%d cents) — the race condition is NOT fixed", finalBalance)
	}
	if finalBalance != 0 {
		t.Errorf("expected final balance of exactly 0 (10 withdrawals of ₹10 from ₹100), got %d cents", finalBalance)
	}

	balanced, _, _, err := store.Reconcile()
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if !balanced {
		t.Fatal("ledger is not balanced after concurrent writes")
	}
}

func isInsufficientFunds(err error) bool {
	return errors.Is(err, ErrInsufficientFunds)
}
