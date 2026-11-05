// Package httpapi: AI protocol endpoints (M1 serves model listing only).
package httpapi

import (
	"context"
	"net/http"
)

// ModelLister returns the enabled public model names.
type ModelLister interface {
	ListModels(ctx context.Context) ([]string, error)
}

// AIHandler serves OpenAI-compatible endpoints.
type AIHandler struct {
	Models ModelLister
}

// RegisterRoutes mounts AI endpoints.
func (h *AIHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/models", h.listModels)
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
