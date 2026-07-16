// Package db handles the Postgres connection setup.
package db

import (
	"database/sql"
	"fmt"

	_ "github.com/lib/pq" // registers the "postgres" driver with database/sql
)

// Config holds connection parameters. In main.go these are typically
// read from environment variables so secrets never live in code.
type Config struct {
	Host     string
	Port     int
	User     string
	Password string
	DBName   string
	SSLMode  string // "disable" for local dev, "require" in production
}

// Connect opens a connection pool to Postgres and verifies it's reachable.
func Connect(cfg Config) (*sql.DB, error) {
	dsn := fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.DBName, cfg.SSLMode,
	)

	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("db: open connection: %w", err)
	}

	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("db: ping failed (is Postgres running?): %w", err)
	}

	return conn, nil
}

// EnsureAuthSchema creates the authentication tables needed by the API.
// Keeping this small migration here makes local development databases work
// without needing to be dropped and recreated after auth is added.
func EnsureAuthSchema(conn *sql.DB) error {
	_, err := conn.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			id            SERIAL PRIMARY KEY,
			email         VARCHAR(255) NOT NULL UNIQUE,
			password_hash VARCHAR(255) NOT NULL,
			created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE TABLE IF NOT EXISTS accounts (
			id          SERIAL PRIMARY KEY,
			user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name        VARCHAR(100) NOT NULL,
			type        VARCHAR(20) NOT NULL CHECK (type IN ('asset', 'liability', 'expense', 'income', 'equity')),
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE TABLE IF NOT EXISTS transactions (
			id          SERIAL PRIMARY KEY,
			user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			description VARCHAR(255) NOT NULL,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE TABLE IF NOT EXISTS transaction_entries (
			id             SERIAL PRIMARY KEY,
			transaction_id INTEGER NOT NULL REFERENCES transactions(id) ON DELETE CASCADE,
			account_id     INTEGER NOT NULL REFERENCES accounts(id),
			entry_type     VARCHAR(6) NOT NULL CHECK (entry_type IN ('debit', 'credit')),
			amount_cents   BIGINT NOT NULL CHECK (amount_cents > 0),
			created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE TABLE IF NOT EXISTS auth_sessions (
			id         SERIAL PRIMARY KEY,
			user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			token_hash CHAR(64) NOT NULL UNIQUE,
			expires_at TIMESTAMPTZ NOT NULL,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE INDEX IF NOT EXISTS idx_auth_sessions_user_id ON auth_sessions(user_id);
		CREATE INDEX IF NOT EXISTS idx_auth_sessions_expires_at ON auth_sessions(expires_at);

		CREATE TABLE IF NOT EXISTS idempotency_keys (
			key            VARCHAR(255) PRIMARY KEY,
			user_id        INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			transaction_id INTEGER NOT NULL REFERENCES transactions(id),
			created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		ALTER TABLE accounts ADD COLUMN IF NOT EXISTS user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
		ALTER TABLE transactions ADD COLUMN IF NOT EXISTS user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
		ALTER TABLE idempotency_keys ADD COLUMN IF NOT EXISTS user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;

		DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'accounts_user_id_fkey') THEN
				ALTER TABLE accounts ADD CONSTRAINT accounts_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;
			END IF;
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'transactions_user_id_fkey') THEN
				ALTER TABLE transactions ADD CONSTRAINT transactions_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;
			END IF;
			IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'idempotency_keys_user_id_fkey') THEN
				ALTER TABLE idempotency_keys ADD CONSTRAINT idempotency_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE;
			END IF;
		END $$;

		WITH first_user AS (SELECT id FROM users ORDER BY id LIMIT 1)
		UPDATE accounts
		SET user_id = (SELECT id FROM first_user)
		WHERE user_id IS NULL AND EXISTS (SELECT 1 FROM first_user);

		WITH first_user AS (SELECT id FROM users ORDER BY id LIMIT 1)
		UPDATE transactions
		SET user_id = (SELECT id FROM first_user)
		WHERE user_id IS NULL AND EXISTS (SELECT 1 FROM first_user);

		WITH first_user AS (SELECT id FROM users ORDER BY id LIMIT 1)
		UPDATE idempotency_keys
		SET user_id = (SELECT id FROM first_user)
		WHERE user_id IS NULL AND EXISTS (SELECT 1 FROM first_user);

		ALTER TABLE accounts ALTER COLUMN user_id SET NOT NULL;
		ALTER TABLE transactions ALTER COLUMN user_id SET NOT NULL;
		ALTER TABLE idempotency_keys ALTER COLUMN user_id SET NOT NULL;

		ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_name_key;
		ALTER TABLE idempotency_keys DROP CONSTRAINT IF EXISTS idempotency_keys_pkey;

		CREATE INDEX IF NOT EXISTS idx_entries_account_id ON transaction_entries(account_id);
		CREATE INDEX IF NOT EXISTS idx_entries_transaction_id ON transaction_entries(transaction_id);
		CREATE INDEX IF NOT EXISTS idx_accounts_user_id ON accounts(user_id);
		CREATE INDEX IF NOT EXISTS idx_transactions_user_id ON transactions(user_id);
		CREATE INDEX IF NOT EXISTS idx_idempotency_keys_user_id ON idempotency_keys(user_id);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_user_name ON accounts(user_id, name);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_idempotency_keys_user_key ON idempotency_keys(user_id, key);
	`)
	if err != nil {
		return fmt.Errorf("db: ensure auth schema: %w", err)
	}
	return nil
}
