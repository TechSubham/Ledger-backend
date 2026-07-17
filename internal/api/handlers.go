// Package api translates HTTP requests into ledger.Store calls and
// back into JSON responses. It intentionally contains NO accounting
// logic itself — that all lives in the ledger package, so this layer
// stays thin and easy to test/replace.
package api

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/subham/ai-ledger/internal/ledger"
	"github.com/subham/ai-ledger/internal/assistant"
)

// Handler bundles the dependencies HTTP handlers need.
type Handler struct {
	store     *ledger.Store
	db        *sql.DB
	assistant *assistant.Assistant  // add this
}

// NewHandler wires up a Handler with its dependencies.
func NewHandler(store *ledger.Store, db *sql.DB, a *assistant.Assistant) *Handler {
	return &Handler{store: store, db: db, assistant: a}  // add the param
}

// RegisterRoutes attaches all ledger endpoints to the given router.
func RegisterRoutes(r *gin.Engine, h *Handler) {
	r.Use(corsMiddleware())

	r.GET("/healthz", h.HealthCheck)

	auth := r.Group("/auth")
	{
		auth.POST("/register", h.Register)
		auth.POST("/login", h.Login)
		auth.GET("/me", h.requireAuth(), h.Me)
		auth.POST("/logout", h.requireAuth(), h.Logout)
	}

	protected := r.Group("")
	protected.Use(h.requireAuth())

	accounts := protected.Group("/accounts")
	{
		accounts.GET("", h.ListAccounts)
		accounts.POST("", h.CreateAccount)
		accounts.GET("/:id/balance", h.GetBalance)
	}

	transactions := protected.Group("/transactions")
	{
		transactions.GET("", h.ListTransactions)
		transactions.POST("", h.CreateTransaction)
	}

	protected.GET("/reconcile", h.Reconcile)
	protected.POST("/assistant/query", h.AssistantQuery) 
}

// HealthCheck confirms the server and DB connection are alive.
func (h *Handler) HealthCheck(c *gin.Context) {
	if err := h.db.Ping(); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "db unreachable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// --- Accounts ---

type accountResponse struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// ListAccounts returns the authenticated user's accounts.
func (h *Handler) ListAccounts(c *gin.Context) {
	user, _ := userFromContext(c)

	rows, err := h.db.Query(`SELECT id, name, type FROM accounts WHERE user_id = $1 ORDER BY id`, user.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	accounts := []accountResponse{}
	for rows.Next() {
		var a accountResponse
		if err := rows.Scan(&a.ID, &a.Name, &a.Type); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		accounts = append(accounts, a)
	}
	c.JSON(http.StatusOK, accounts)
}

type createAccountRequest struct {
	Name string `json:"name" binding:"required"`
	Type string `json:"type" binding:"required,oneof=asset liability expense income equity"`
}

// CreateAccount creates a new account for the authenticated user.
func (h *Handler) CreateAccount(c *gin.Context) {
	user, _ := userFromContext(c)

	var req createAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var id int64
	err := h.db.QueryRow(
		`INSERT INTO accounts (user_id, name, type) VALUES ($1, $2, $3) RETURNING id`,
		user.ID, req.Name, req.Type,
	).Scan(&id)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "an account with that name already exists"})
		return
	}

	c.JSON(http.StatusCreated, accountResponse{ID: id, Name: req.Name, Type: req.Type})
}

// GetBalance returns an account's current computed balance.
func (h *Handler) GetBalance(c *gin.Context) {
	user, _ := userFromContext(c)

	id, err := parseIDParam(c, "id")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid account id"})
		return
	}

	balance, err := h.store.AccountBalanceForUser(user.ID, id)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"account_id": id, "balance_cents": balance})
}

// --- Transactions ---

type entryRequest struct {
	AccountID   int64  `json:"account_id" binding:"required"`
	Type        string `json:"type" binding:"required,oneof=debit credit"`
	AmountCents int64  `json:"amount_cents" binding:"required,gt=0"`
}

type createTransactionRequest struct {
	Description string         `json:"description" binding:"required"`
	Entries     []entryRequest `json:"entries" binding:"required,min=2,dive"`
}

// CreateTransaction validates and records a new double-entry transaction.
// This is the main write path of the whole system.
func (h *Handler) CreateTransaction(c *gin.Context) {
	user, _ := userFromContext(c)

	var req createTransactionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	entries := make([]ledger.Entry, len(req.Entries))
	for i, e := range req.Entries {
		entries[i] = ledger.Entry{
			AccountID:   e.AccountID,
			Type:        ledger.EntryType(e.Type),
			AmountCents: e.AmountCents,
		}
	}

	tx, replayed, err := h.store.CreateTransactionForUser(user.ID, req.Description, entries, c.GetHeader("Idempotency-Key"))
	if err != nil {
		if errors.Is(err, ledger.ErrUnbalanced) || errors.Is(err, ledger.ErrTooFewEntries) || errors.Is(err, ledger.ErrInvalidAmount) {
			// Client error: their transaction doesn't balance.
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrInsufficientFunds) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		if errors.Is(err, ledger.ErrAccountNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if replayed {
		// Same key seen before: return the ORIGINAL result, same
		// status code as a fresh creation would give, so clients
		// can't tell the difference between "created" and "replayed"
		// just from the HTTP status.
		c.Header("Idempotent-Replayed", "true")
	}
	c.JSON(http.StatusCreated, tx)
}

// ListTransactions returns recent transactions for the authenticated user.
func (h *Handler) ListTransactions(c *gin.Context) {
	user, _ := userFromContext(c)

	rows, err := h.db.Query(`
		SELECT t.id, t.description, e.account_id, e.entry_type, e.amount_cents
		FROM transactions t
		JOIN transaction_entries e ON e.transaction_id = t.id
		JOIN accounts a ON a.id = e.account_id
		WHERE t.user_id = $1
		  AND a.user_id = $1
		ORDER BY t.id DESC, e.id ASC
		LIMIT 500
	`, user.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()

	type entryOut struct {
		AccountID   int64  `json:"account_id"`
		Type        string `json:"type"`
		AmountCents int64  `json:"amount_cents"`
	}
	type txOut struct {
		ID          int64      `json:"id"`
		Description string     `json:"description"`
		Entries     []entryOut `json:"entries"`
	}

	byID := map[int64]*txOut{}
	order := []int64{}

	for rows.Next() {
		var id int64
		var desc string
		var e entryOut
		if err := rows.Scan(&id, &desc, &e.AccountID, &e.Type, &e.AmountCents); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		t, ok := byID[id]
		if !ok {
			t = &txOut{ID: id, Description: desc, Entries: []entryOut{}}
			byID[id] = t
			order = append(order, id)
		}
		t.Entries = append(t.Entries, e)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	out := make([]*txOut, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}

	c.JSON(http.StatusOK, out)
}

// Reconcile reports whether the authenticated user's ledger is internally balanced.
func (h *Handler) Reconcile(c *gin.Context) {
	user, _ := userFromContext(c)

	balanced, debits, credits, err := h.store.ReconcileForUser(user.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"balanced":      balanced,
		"total_debits":  debits,
		"total_credits": credits,
	})
}

func parseIDParam(c *gin.Context, name string) (int64, error) {
	return strconv.ParseInt(c.Param(name), 10, 64)
}

// corsMiddleware allows the Next.js dev server (a different origin)
// to call this API from the browser. Locked to localhost origins by
// default — widen this deliberately, not by accident, before deploying.
func corsMiddleware() gin.HandlerFunc {
	allowedOrigins := map[string]bool{
		"http://localhost:3000": true,
		"http://127.0.0.1:3000": true,
	}
	for _, origin := range strings.Split(os.Getenv("ALLOWED_ORIGINS"), ",") {
		origin = strings.TrimSpace(origin)
		if origin != "" {
			allowedOrigins[origin] = true
		}
	}

	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")
		if allowedOrigins[origin] {
			c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
			c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
			c.Writer.Header().Set("Vary", "Origin")
		}
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		// Idempotency-Key must be explicitly allowlisted here, or the
		// browser's CORS preflight rejects it before the real request
		// is ever sent — custom request headers aren't allowed by default.
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key")
		// Idempotent-Replayed is a custom response header the frontend
		// reads from fetch(); without exposing it, browsers hide it
		// from JS even though it's present on the wire.
		c.Writer.Header().Set("Access-Control-Expose-Headers", "Idempotent-Replayed")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	}
}
