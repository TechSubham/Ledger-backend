// Package assistant implements a read-only natural-language query
// layer over the ledger, using Gemini's function-calling API. The
// model never touches the database directly — it can only pick from
// a small, fixed set of safe tool functions (get balances, list
// transactions, etc.), each of which is scoped to the authenticated
// user exactly like every other part of this API. This is
// deliberately NOT able to create transactions: money movement still
// requires an explicit form submission, not a chat message.
package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const geminiEndpoint = "https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent"

// Client talks to the Gemini API.
type Client struct {
	apiKey     string
	model      string
	httpClient *http.Client
}

// NewClient creates a Gemini client. model is something like
// "gemini-2.0-flash" — kept configurable via env var rather than
// hardcoded, since model names change over time.
func NewClient(apiKey, model string) *Client {
	if model == "" {
		model = "gemini-2.0-flash"
	}
	return &Client{
		apiKey:     apiKey,
		model:      model,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// Content is one turn in the conversation (user, model, or a function result).
type Content struct {
	Role  string `json:"role,omitempty"` // "user", "model", or "function"
	Parts []Part `json:"parts"`
}

// Part is either plain text, a function call the model wants to make,
// or a function response we're feeding back to it.
type Part struct {
	Text             string            `json:"text,omitempty"`
	FunctionCall     *FunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *FunctionResponse `json:"functionResponse,omitempty"`
}

type FunctionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type FunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

// FunctionDeclaration describes one callable tool to the model, in
// Gemini's expected schema format.
type FunctionDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type generateRequest struct {
	Contents          []Content `json:"contents"`
	SystemInstruction *Content  `json:"systemInstruction,omitempty"`
	Tools             []tool    `json:"tools,omitempty"`
}

type tool struct {
	FunctionDeclarations []FunctionDeclaration `json:"functionDeclarations"`
}

type generateResponse struct {
	Candidates []struct {
		Content Content `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// ErrRateLimited is returned when Gemini responds with 429. Callers
// should surface this to the user rather than silently retrying
// forever — matching the fail-fast approach used in InvoiceAI.
type ErrRateLimited struct {
	RetryAfterSeconds int
}

func (e *ErrRateLimited) Error() string {
	return fmt.Sprintf("assistant: rate limited by Gemini, retry after %ds", e.RetryAfterSeconds)
}

// Generate sends the conversation so far (plus available tools) to
// Gemini and returns the model's response content, which is either a
// text answer or a function call the caller should execute.
func (c *Client) Generate(ctx context.Context, systemInstruction string, history []Content, tools []FunctionDeclaration) (*Content, error) {
	reqBody := generateRequest{
		Contents: history,
	}
	if systemInstruction != "" {
		reqBody.SystemInstruction = &Content{Parts: []Part{{Text: systemInstruction}}}
	}
	if len(tools) > 0 {
		reqBody.Tools = []tool{{FunctionDeclarations: tools}}
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("assistant: marshal request: %w", err)
	}

	url := fmt.Sprintf(geminiEndpoint, c.model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("assistant: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Using x-goog-api-key rather than an Authorization bearer token —
	// the bearer-token form returns a 401 ACCESS_TOKEN_TYPE_UNSUPPORTED
	// error against the public API key auth flow.
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("assistant: request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("assistant: read response: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := 5
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			fmt.Sscanf(ra, "%d", &retryAfter)
		}
		return nil, &ErrRateLimited{RetryAfterSeconds: retryAfter}
	}

	var parsed generateResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("assistant: parse response: %w (body: %s)", err, truncate(string(body), 500))
	}

	if parsed.Error != nil {
		return nil, fmt.Errorf("assistant: gemini error %d: %s", parsed.Error.Code, parsed.Error.Message)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("assistant: unexpected status %d: %s", resp.StatusCode, truncate(string(body), 500))
	}

	if len(parsed.Candidates) == 0 {
		return nil, fmt.Errorf("assistant: no candidates returned")
	}

	return &parsed.Candidates[0].Content, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
