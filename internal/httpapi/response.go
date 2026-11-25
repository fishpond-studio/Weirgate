package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/fishpond-studio/Weirgate/internal/auth"
)

// tokenContextKey carries the authenticated token record.
type tokenContextKey struct{}

func withTokenContext(ctx context.Context, rec *auth.TokenRecord) context.Context {
	return context.WithValue(ctx, tokenContextKey{}, rec)
}

// TokenFrom returns the token record attached by AuthMiddleware.
func TokenFrom(ctx context.Context) (*auth.TokenRecord, bool) {
	rec, ok := ctx.Value(tokenContextKey{}).(*auth.TokenRecord)
	return rec, ok
}

// writeJSON writes a JSON body with the given status.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeOpenAIError emits the OpenAI error envelope.
func writeOpenAIError(w http.ResponseWriter, status int, errType, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
			"param":   nil,
		},
	})
}

// writeClaudeError emits the Anthropic Claude error envelope.
func writeClaudeError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}

// writeV1Error emits a Claude error envelope on /v1/messages and an OpenAI
// error envelope on all other /v1/* endpoints.
func writeV1Error(w http.ResponseWriter, r *http.Request, status int, oaType, clType, code, message string) {
	if r != nil && r.URL.Path == "/v1/messages" {
		writeClaudeError(w, status, clType, message)
		return
	}
	writeOpenAIError(w, status, oaType, code, message)
}

// writeAdminError emits the management error envelope.
func writeAdminError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"success": false,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

// writeAdminOK emits a success envelope.
func writeAdminOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    data,
	})
}

// requireAdmin wraps a management handler so only admins reach it.
func requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		viewer, ok := UserFrom(r.Context())
		if !ok {
			writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if !viewer.IsAdmin() {
			writeAdminError(w, http.StatusForbidden, "forbidden", "admin role required")
			return
		}
		next(w, r)
	}
}
