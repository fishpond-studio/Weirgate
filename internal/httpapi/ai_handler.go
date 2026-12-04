// Package httpapi: AI protocol endpoints (/v1/chat/completions, /v1/responses,
// /v1/embeddings, /v1/messages, /v1/models).
package httpapi

import (
	"context"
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
	}
	return meta
}

func (h *AIHandler) chatCompletions(w http.ResponseWriter, r *http.Request) {
	if h.Relay == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "channel_unavailable",
			relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeOpenAIChat(w, r, h.callerMeta(r))
}

func (h *AIHandler) responses(w http.ResponseWriter, r *http.Request) {
	if h.Relay == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "channel_unavailable",
			relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeOpenAIResponses(w, r, h.callerMeta(r))
}

func (h *AIHandler) embeddings(w http.ResponseWriter, r *http.Request) {
	if h.Relay == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "channel_unavailable",
			relay.Safe5xxMessage)
		return
	}
	h.Relay.ServeOpenAIEmbeddings(w, r, h.callerMeta(r))
}

func (h *AIHandler) claudeMessages(w http.ResponseWriter, r *http.Request) {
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
