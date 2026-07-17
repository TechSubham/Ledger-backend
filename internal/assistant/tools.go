package assistant

import (
	"encoding/json"
	"fmt"

	"github.com/subham/ai-ledger/internal/ledger"
)

// ToolExecutor runs one tool call against the ledger, scoped to a
// single user. It's given the raw args Gemini supplied and returns a
// plain map that gets serialized back to the model as the function's
// result.
type ToolExecutor func(userID int64, args map[string]any) (map[string]any, error)

// toolRegistry pairs each declared tool with its executor. Every tool
// here is read-only by design — there is deliberately no
// "create_transaction" tool, so the assistant can explain and
// summarize the ledger but can never move money on its own.
type toolRegistry struct {
	store     *ledger.Store
	tools     []FunctionDeclaration
	executors map[string]ToolExecutor
}

// newToolRegistry wires up the declarations Gemini sees alongside the
// Go functions that actually execute them. listAccounts and
// listTransactions are injected rather than implemented here, since
// that read-only listing logic already lives in the api package
// (reusing it keeps the response shape identical to the regular
// /accounts and /transactions endpoints).
func newToolRegistry(
	store *ledger.Store,
	listAccounts func(userID int64) ([]AccountInfo, error),
	listTransactions func(userID int64, limit int) ([]TransactionInfo, error),
) *toolRegistry {
	r := &toolRegistry{
		store:     store,
		executors: map[string]ToolExecutor{},
	}

	r.register(
		FunctionDeclaration{
			Name:        "list_accounts",
			Description: "List all of the user's accounts with their current balances. Use this first if you don't already know an account's ID.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		func(userID int64, _ map[string]any) (map[string]any, error) {
			accounts, err := listAccounts(userID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"accounts": accounts}, nil
		},
	)

	r.register(
		FunctionDeclaration{
			Name:        "get_account_balance",
			Description: "Get the current balance of a specific account by its ID. Call list_accounts first if you don't know the ID.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account_id": map[string]any{
						"type":        "integer",
						"description": "The account's numeric ID",
					},
				},
				"required": []string{"account_id"},
			},
		},
		func(userID int64, args map[string]any) (map[string]any, error) {
			accountID, err := intArg(args, "account_id")
			if err != nil {
				return nil, err
			}
			balance, err := r.store.AccountBalanceForUser(userID, accountID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"account_id": accountID, "balance_cents": balance}, nil
		},
	)

	r.register(
		FunctionDeclaration{
			Name:        "list_recent_transactions",
			Description: "List the user's most recent transactions, each with its description and debit/credit entries. Use this to answer questions about spending history, e.g. 'how much did I spend on X'.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of transactions to return, most recent first. Defaults to 20 if not given.",
					},
				},
			},
		},
		func(userID int64, args map[string]any) (map[string]any, error) {
			limit := 20
			if n, err := intArg(args, "limit"); err == nil {
				limit = int(n)
			}
			txs, err := listTransactions(userID, limit)
			if err != nil {
				return nil, err
			}
			return map[string]any{"transactions": txs}, nil
		},
	)

	r.register(
		FunctionDeclaration{
			Name:        "get_reconciliation",
			Description: "Check whether the user's ledger is internally balanced (total debits equal total credits), and get those totals.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		func(userID int64, _ map[string]any) (map[string]any, error) {
			balanced, debits, credits, err := r.store.ReconcileForUser(userID)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"balanced":      balanced,
				"total_debits":  debits,
				"total_credits": credits,
			}, nil
		},
	)

	return r
}

func (r *toolRegistry) register(decl FunctionDeclaration, exec ToolExecutor) {
	r.tools = append(r.tools, decl)
	r.executors[decl.Name] = exec
}

func (r *toolRegistry) execute(userID int64, call *FunctionCall) (map[string]any, error) {
	exec, ok := r.executors[call.Name]
	if !ok {
		return nil, fmt.Errorf("assistant: unknown tool %q", call.Name)
	}
	result, err := exec(userID, call.Args)
	if err != nil {
		// Errors get surfaced back to the model as data, not as a
		// failed request — this lets the model explain "that account
		// doesn't exist" in natural language instead of the whole
		// query erroring out.
		return map[string]any{"error": err.Error()}, nil
	}
	return result, nil
}

// AccountInfo is what list_accounts returns to the model — deliberately
// a small, flat shape rather than the internal ledger.Account type.
type AccountInfo struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	BalanceCents int64  `json:"balance_cents"`
}

// TransactionInfo is what list_recent_transactions returns — a flat,
// model-friendly shape mirroring the JSON the regular API returns.
type TransactionInfo struct {
	ID          int64             `json:"id"`
	Description string            `json:"description"`
	Entries     []EntryInfo `json:"entries"`
}

type EntryInfo struct {
	AccountID   int64  `json:"account_id"`
	Type        string `json:"type"`
	AmountCents int64  `json:"amount_cents"`
}

func intArg(args map[string]any, key string) (int64, error) {
	raw, ok := args[key]
	if !ok {
		return 0, fmt.Errorf("assistant: missing required arg %q", key)
	}
	switch v := raw.(type) {
	case float64: // JSON numbers decode as float64
		return int64(v), nil
	case json.Number:
		return v.Int64()
	default:
		return 0, fmt.Errorf("assistant: arg %q has unexpected type %T", key, raw)
	}
}
