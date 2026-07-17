package assistant

import (
	"context"
	"fmt"

	"github.com/subham/ai-ledger/internal/ledger"
)

const systemInstruction = `You are a helpful assistant embedded in a personal double-entry ledger app.
You can answer questions about the user's accounts, balances, transaction history, and whether their ledger is balanced.
You can ONLY read data via the tools provided — you cannot create, edit, or delete transactions or accounts under any circumstances, even if the user asks you to. If asked to record a transaction, tell the user to use the "Record a transaction" form instead.
Always call a tool to get real data before answering questions about specific numbers — never guess or make up amounts.
Amounts are in cents; convert to a normal currency format (e.g. 50000 cents -> "₹500.00") when speaking to the user.
Keep answers short and conversational.`

// maxToolRounds caps how many times the model can call a tool in a
// single query, so a confused model can't loop indefinitely.
const maxToolRounds = 5

// Assistant answers natural-language questions about a user's ledger.
type Assistant struct {
	gemini   *Client
	registry *toolRegistry
}

// New creates an Assistant. listAccounts and listTransactions are the
// same listing logic the regular API endpoints use — injected here so
// the assistant's view of the data never diverges from what the user
// sees in the dashboard.
func New(
	gemini *Client,
	store *ledger.Store,
	listAccounts func(userID int64) ([]AccountInfo, error),
	listTransactions func(userID int64, limit int) ([]TransactionInfo, error),
) *Assistant {
	return &Assistant{
		gemini:   gemini,
		registry: newToolRegistry(store, listAccounts, listTransactions),
	}
}

// Answer runs the full ask -> (maybe call tools) -> answer loop for a
// single user question and returns the final natural-language reply.
func (a *Assistant) Answer(ctx context.Context, userID int64, question string) (string, error) {
	history := []Content{
		{Role: "user", Parts: []Part{{Text: question}}},
	}

	for round := 0; round < maxToolRounds; round++ {
		response, err := a.gemini.Generate(ctx, systemInstruction, history, a.registry.tools)
		if err != nil {
			return "", err
		}

		// Look for a function call in this turn's parts. A single
		// turn could in principle contain multiple calls; Gemini
		// typically sends one at a time for this kind of tool set,
		// so we handle them sequentially in the order given.
		var functionCalls []*FunctionCall
		var textAnswer string
		for i := range response.Parts {
			if response.Parts[i].FunctionCall != nil {
				functionCalls = append(functionCalls, response.Parts[i].FunctionCall)
			}
			if response.Parts[i].Text != "" {
				textAnswer += response.Parts[i].Text
			}
		}

		if len(functionCalls) == 0 {
			// No tool calls: the model is done, this is the answer.
			if textAnswer == "" {
				return "", fmt.Errorf("assistant: model returned an empty response")
			}
			return textAnswer, nil
		}

		// Record the model's turn (including its function call requests)
		// in history, then append our function results as the next turn.
		history = append(history, *response)

		var resultParts []Part
		for _, call := range functionCalls {
			result, err := a.registry.execute(userID, call)
			if err != nil {
				// This shouldn't normally happen since execute()
				// converts tool errors into {"error": ...} results,
				// but guard against unexpected failures anyway.
				result = map[string]any{"error": err.Error()}
			}
			resultParts = append(resultParts, Part{
				FunctionResponse: &FunctionResponse{
					Name:     call.Name,
					Response: result,
				},
			})
		}
		history = append(history, Content{Role: "function", Parts: resultParts})
	}

	return "", fmt.Errorf("assistant: exceeded maximum tool-call rounds (%d) without reaching an answer", maxToolRounds)
}
