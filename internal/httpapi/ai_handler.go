// Package httpapi: AI protocol endpoints (/v1/chat/completions, /v1/responses,
// /v1/embeddings, /v1/messages, /v1/models).
package httpapi

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/fishpond-studio/Weirgate/internal/relay"
)

// ModelLister returns the enabled public model names.
type ModelLister interface {
	ListModels(ctx context.Context) ([]string, error)
}

// AIRelayer executes OpenAI and Anthropic AI requests.
type AIRelayer interface {
	ServeOpenAIChat(w http.ResponseWriter, r *http.Request, meta relay.CallerMeta)
	ServeOpenAIEmbeddings(w http.ResponseWriter, r *http.Request, meta relay.CallerMeta)
	ServeOpenAIResponses(w http.ResponseWriter, r *http.Request, meta relay.CallerMeta)
	ServeClaudeMessages(w http.ResponseWriter, r *http.Request, meta relay.CallerMeta)
}

// AIHandler serves OpenAI-compatible and Anthropic Claude /v1 endpoints.
type AIHandler struct {
	Models       ModelLister
	Relay        AIRelayer
	TrustedProxy bool
	// Quota enforces per-token daily ceilings. Nil disables the check.
	Quota DailyQuotaGate
	// Logger records non-fatal operational warnings (such as daily quota
	// fail-open errors). Nil falls back to slog.Default().
	Logger *slog.Logger
	// OnQuotaError, when non-nil, is called whenever Quota.Exhausted fails and
	// admission fails open (typically wired to a Prometheus counter).
	OnQuotaError func()
	// Allowlist, when it returns a non-empty list, restricts which model names
	// GET /v1/models advertises. Nil means every routed model is listed.
	// Relay.dispatch enforces the same list for actual traffic; keeping the
	// list endpoint consistent is what stops it from disclosing models the
	// gateway refuses to serve.
	Allowlist func() []string
}

// RegisterRoutes mounts AI endpoints.
func (h *AIHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/models", h.listModels)
	mux.HandleFunc("POST /v1/chat/completions", h.chatCompletions)
	mux.HandleFunc("POST /v1/responses", h.responses)
	mux.HandleFunc("POST /v1/embeddings", h.embeddings)
	mux.HandleFunc("POST /v1/messages", h.claudeMessages)
}

func (h *AIHandler) callerMeta(r *http.Request) relay.CallerMeta {
	ip, ok := ClientIPFrom(r.Context())
	if !ok {
		ip = clientIP(r, h.TrustedProxy)
	}
	meta := relay.CallerMeta{
		RequestID: RequestIDFrom(r.Context()),
		ClientIP:  ip,
	}
	if tok, ok := TokenFrom(r.Context()); ok {
		meta.UserID = tok.UserID
		meta.TokenID = tok.TokenID
		meta.DailyTokenLimit = tok.DailyTokenLimit
	}
	return meta
}

// quotaBlocked checks the token's daily ceiling. It returns true when the
// request must be rejected (and has already written the response). A Redis
// error fails open: the budget check must not take the gateway down, and
// usage_logs still records the spend for later reconciliation.
func (h *AIHandler) quotaBlocked(w http.ResponseWriter, r *http.Request, claude bool) bool {
	if h.Quota == nil {
		return false
	}
	tok, ok := TokenFrom(r.Context())
	if !ok || tok.DailyTokenLimit <= 0 {
		return false
	}
	exhausted, err := h.Quota.Exhausted(r.Context(), tok.TokenID, tok.DailyTokenLimit)
	if err != nil {
		logger := h.Logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("daily quota check failed, failing open",
			"request_id", RequestIDFrom(r.Context()),
			"token_id", tok.TokenID,
			"err", err)
		if h.OnQuotaError != nil {
			h.OnQuotaError()
		}
		return false
	}
	if !exhausted {
		return false
	}
	msg := "daily token limit exceeded for this token"
	if claude {
		writeClaudeError(w, http.StatusTooManyRequests, "rate_limit_error", msg)
	} else {
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", msg)
	}
	return true
}

func (h *AIHandler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	if h.quotaBlocked(w, r, false) {
		return
	}
	if h.Relay == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "channel_unavailable",
			relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeOpenAIChat(w, r, h.callerMeta(r))
}

func (h *AIHandler) responses(w http.ResponseWriter, r *http.Request) {
	if h.quotaBlocked(w, r, false) {
		return
	}
	if h.Relay == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "channel_unavailable",
			relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeOpenAIResponses(w, r, h.callerMeta(r))
}

func (h *AIHandler) embeddings(w http.ResponseWriter, r *http.Request) {
	if h.quotaBlocked(w, r, false) {
		return
	}
	if h.Relay == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "channel_unavailable",
			relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeOpenAIEmbeddings(w, r, h.callerMeta(r))
}

func (h *AIHandler) claudeMessages(w http.ResponseWriter, r *http.Request) {
	if h.quotaBlocked(w, r, true) {
		return
	}
	if h.Relay == nil {
		writeClaudeError(w, http.StatusServiceUnavailable, "api_error", relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeClaudeMessages(w, r, h.callerMeta(r))
}

func (h *AIHandler) listModels(w http.ResponseWriter, r *http.Request) {
	models, err := h.Models.ListModels(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "internal_error",
			"failed to list models")
		return
	}

	// Apply the same allowlist dispatch enforces, so the public model list
	// cannot reveal a model the gateway would reject with model_not_found.
	allow := h.allowlist()
	if len(allow) > 0 {
		// Build a new slice rather than filtering in place: ListModels may
		// return a shared cache slice that must not be reordered or truncated.
		filtered := make([]string, 0, len(models))
		for _, m := range models {
			if modelAllowlisted(allow, m) {
				filtered = append(filtered, m)
			}
		}
		models = filtered
	}

	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		data = append(data, map[string]any{
			"id":       m,
			"object":   "model",
			"owned_by": "weirgate",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// allowlist returns the configured model allowlist, or nil when it is not
// wired.
func (h *AIHandler) allowlist() []string {
	if h.Allowlist == nil {
		return nil
	}
	return h.Allowlist()
}

// modelAllowlisted mirrors relay.modelAllowed: an empty list allows
// everything and membership is exact on the public model name. Duplicating the
// three-line predicate keeps httpapi from importing relay internals for it.
func modelAllowlisted(allow []string, model string) bool {
	if len(allow) == 0 {
		return true
	}
	for _, a := range allow {
		if a == model {
			return true
		}
	}
	return false
}
