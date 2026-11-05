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
