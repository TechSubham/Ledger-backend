package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/subham/ai-ledger/internal/assistant"
)

type assistantQueryRequest struct {
	Question string `json:"question" binding:"required"`
}

type assistantQueryResponse struct {
	Answer string `json:"answer"`
}

// AssistantQuery answers a natural-language question about the
// authenticated user's own ledger data. The assistant is read-only —
// it can look things up but can never create, edit, or delete a
// transaction or account.
func (h *Handler) AssistantQuery(c *gin.Context) {
	user, _ := userFromContext(c)

	var req assistantQueryRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "a question is required"})
		return
	}

	if h.assistant == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "the assistant is not configured on this server (missing GEMINI_API_KEY)"})
		return
	}

	answer, err := h.assistant.Answer(c.Request.Context(), user.ID, req.Question)
	if err != nil {
		if rateLimitErr, ok := err.(*assistant.ErrRateLimited); ok {
			c.Header("Retry-After", strconv.Itoa(rateLimitErr.RetryAfterSeconds))
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":               "the assistant is temporarily rate-limited, please try again shortly",
				"retry_after_seconds": rateLimitErr.RetryAfterSeconds,
			})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "the assistant couldn't answer that: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, assistantQueryResponse{Answer: answer})
}
