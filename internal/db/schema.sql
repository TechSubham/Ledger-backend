-- AI-Ledger schema: double-entry bookkeeping core
-- Run with: psql -U postgres -d ai_ledger -f internal/db/schema.sql

-- Authentication. Passwords are stored as bcrypt hashes and session
-- tokens are stored as hashes so leaked database rows are not usable
-- as bearer credentials.
CREATE TABLE IF NOT EXISTS users (
    id            SERIAL PRIMARY KEY,
    email         VARCHAR(255) NOT NULL UNIQUE,
    password_hash VARCHAR(255) NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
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

CREATE TABLE IF NOT EXISTS accounts (
    id          SERIAL PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name        VARCHAR(100) NOT NULL,
    type        VARCHAR(20) NOT NULL CHECK (type IN ('asset', 'liability', 'expense', 'income', 'equity')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A "transaction" is a logical event (e.g. "Bought groceries").
-- It has NO amount or account of its own — those live in transaction_entries.
CREATE TABLE IF NOT EXISTS transactions (
    id          SERIAL PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    description VARCHAR(255) NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Each row here is one leg (debit or credit) of a transaction.
-- Every transaction must have entries that sum to zero when
-- debits are positive and credits are negative (or vice versa —
-- see ledger.go for the exact sign convention used).
CREATE TABLE IF NOT EXISTS transaction_entries (
    id             SERIAL PRIMARY KEY,
    transaction_id INTEGER NOT NULL REFERENCES transactions(id) ON DELETE CASCADE,
    account_id     INTEGER NOT NULL REFERENCES accounts(id),
    entry_type     VARCHAR(6) NOT NULL CHECK (entry_type IN ('debit', 'credit')),
    amount_cents   BIGINT NOT NULL CHECK (amount_cents > 0),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Speeds up per-user account and transaction views.
CREATE INDEX IF NOT EXISTS idx_accounts_user_id ON accounts(user_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_user_name ON accounts(user_id, name);
CREATE INDEX IF NOT EXISTS idx_transactions_user_id ON transactions(user_id);
CREATE INDEX IF NOT EXISTS idx_entries_account_id ON transaction_entries(account_id);
CREATE INDEX IF NOT EXISTS idx_entries_transaction_id ON transaction_entries(transaction_id);

-- Idempotency support: maps a client-supplied key to the transaction
-- it originally created. If the same key is submitted again (e.g. a
-- client retry after a network timeout), the API returns the
-- original transaction instead of recording a duplicate.
CREATE TABLE IF NOT EXISTS idempotency_keys (
    key            VARCHAR(255) NOT NULL,
    user_id        INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    transaction_id INTEGER NOT NULL REFERENCES transactions(id),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_idempotency_keys_user_key ON idempotency_keys(user_id, key);
