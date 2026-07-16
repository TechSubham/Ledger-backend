# AI-Ledger API

Go + PostgreSQL backend for AI-Ledger.

For the full project guide, architecture, setup flow, dashboard details, API examples, auth model, and testing notes, see the top-level README:

```text
../README.md
```

## Run Locally

With PostgreSQL from Docker Compose:

```bash
docker compose up -d postgres
DB_PORT=5433 go run ./cmd/server
```

Or run PostgreSQL and the API together:

```bash
docker compose up --build
```

The API listens on:

```text
http://localhost:8080
```

## Main Packages

- `cmd/server`: application entrypoint.
- `internal/api`: auth, route handlers, CORS, request/response mapping.
- `internal/db`: PostgreSQL connection and schema preparation.
- `internal/ledger`: double-entry validation, transaction creation, balances, reconciliation, idempotency, and concurrency safety.

## Verification

```bash
go test ./...
```

If Go cannot write to the default build cache:

```bash
GOCACHE=/private/tmp/ai-ledger-gocache go test ./...
```

