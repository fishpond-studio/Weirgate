package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

// TokenRepository is the persistence surface the token handler needs.
type TokenRepository interface {
	ListTokens(ctx context.Context, userID int64) ([]auth.TokenInfo, error)
	GetToken(ctx context.Context, id int64) (*auth.TokenInfo, error)
	CreateTokenWithAudit(ctx context.Context, userID int64, hash, name string, expiresAt *time.Time, dailyTokenLimit int64, audit channel.AuditEntry) (int64, error)
	DeleteToken(ctx context.Context, id int64, audit channel.AuditEntry) error
	UpdateTokenDailyLimit(ctx context.Context, id int64, limit int64, audit channel.AuditEntry) (*auth.TokenInfo, error)
}

// TokenHandler serves the token management endpoints.
type TokenHandler struct {
	Tokens TokenRepository
}

// RegisterRoutes mounts token endpoints on mux.
func (h *TokenHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tokens", h.list)
	mux.HandleFunc("POST /api/tokens", h.create)
	mux.HandleFunc("DELETE /api/tokens/{id}", h.remove)
	mux.HandleFunc("PATCH /api/tokens/{id}", h.update)
}

// tokenView is the wire shape; the hash and plaintext never appear here.
type tokenView struct {
	ID        int64   `json:"id"`
	UserID    int64   `json:"user_id"`
	Name      string  `json:"name"`
	Status    int     `json:"status"`
	ExpiresAt *string `json:"expires_at"`
	CreatedAt string  `json:"created_at"`
	// DailyTokenLimit is 0 for unlimited.
	DailyTokenLimit int64 `json:"daily_token_limit"`
}

func newTokenView(info *auth.TokenInfo) tokenView {
	v := tokenView{
		ID:              info.ID,
		UserID:          info.UserID,
		Name:            info.Name,
		Status:          info.Status,
		CreatedAt:       info.CreatedAt.UTC().Format(time.RFC3339),
		DailyTokenLimit: info.DailyTokenLimit,
	}
	if info.ExpiresAt != nil {
		s := info.ExpiresAt.UTC().Format(time.RFC3339)
		v.ExpiresAt = &s
	}
	return v
}

func (h *TokenHandler) list(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	userID := viewer.ID
	if v := r.URL.Query().Get("user_id"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "user_id must be a positive integer")
			return
		}
		if n != viewer.ID && !viewer.IsAdmin() {
			writeAdminError(w, http.StatusForbidden, "forbidden", "only an admin can list another user's tokens")
			return
		}
		userID = n
	}

	infos, err := h.Tokens.ListTokens(r.Context(), userID)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list tokens")
		return
	}

	items := make([]tokenView, 0, len(infos))
	for i := range infos {
		items = append(items, newTokenView(&infos[i]))
	}
	writeAdminOK(w, map[string]any{
		"items": items,
		"total": len(items),
	})
}

type createTokenRequest struct {
	Name      string  `json:"name"`
	ExpiresAt *string `json:"expires_at"`
	UserID    *int64  `json:"user_id"`
	// DailyTokenLimit caps prompt+completion tokens per UTC day. Omitted or
	// 0 means unlimited.
	DailyTokenLimit *int64 `json:"daily_token_limit"`
}

func (h *TokenHandler) create(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req createTokenRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 128 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "name must be 1-128 characters")
		return
	}

	var expiresAt *time.Time
	if req.ExpiresAt != nil && *req.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "expires_at must be an RFC3339 timestamp")
			return
		}
		if !t.After(time.Now()) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "expires_at must be in the future")
			return
		}
		expiresAt = &t
	}

	var dailyLimit int64
	if req.DailyTokenLimit != nil {
		if *req.DailyTokenLimit < 0 {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "daily_token_limit must be >= 0")
			return
		}
		dailyLimit = *req.DailyTokenLimit
	}

	userID := viewer.ID
	if req.UserID != nil {
		if *req.UserID != viewer.ID && !viewer.IsAdmin() {
			writeAdminError(w, http.StatusForbidden, "forbidden", "only an admin can create tokens for another user")
			return
		}
		userID = *req.UserID
	}

	plain, hash, err := cryptox.GenerateToken()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to generate token")
		return
	}

	id, err := h.Tokens.CreateTokenWithAudit(r.Context(), userID, hash, name, expiresAt, dailyLimit, auditEntry(r, viewer, "token.create"))
	switch {
	case errors.Is(err, auth.ErrUserNotFound):
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "user_id does not reference an active user")
		return
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to create token")
		return
	}

	var expiresView *string
	if expiresAt != nil {
		s := expiresAt.UTC().Format(time.RFC3339)
		expiresView = &s
	}
	// The plaintext key appears only in this response, never again.
	writeJSON(w, http.StatusCreated, map[string]any{
		"success": true,
		"data": map[string]any{
			"id":                id,
			"key":               plain,
			"name":              name,
			"expires_at":        expiresView,
			"daily_token_limit": dailyLimit,
		},
	})
}

func (h *TokenHandler) remove(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid token id")
		return
	}

	info, err := h.Tokens.GetToken(r.Context(), id)
	if errors.Is(err, auth.ErrTokenNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "token not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load token")
		return
	}
	if info.UserID != viewer.ID && !viewer.IsAdmin() {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the token owner or an admin can delete this token")
		return
	}

	if err := h.Tokens.DeleteToken(r.Context(), id, auditEntry(r, viewer, "token.delete")); err != nil {
		if errors.Is(err, auth.ErrTokenNotFound) {
			writeAdminError(w, http.StatusNotFound, "not_found", "token not found")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to delete token")
		return
	}
	writeAdminOK(w, nil)
}

type updateTokenRequest struct {
	// DailyTokenLimit is required: PATCH on this endpoint only changes the
	// daily ceiling, so a missing field is a caller error rather than "keep".
	DailyTokenLimit *int64 `json:"daily_token_limit"`
}

// update changes a token's daily token ceiling. The plaintext key and hash
// never change; only the budget does, so there is no re-issue path.
func (h *TokenHandler) update(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid token id")
		return
	}

	var req updateTokenRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if req.DailyTokenLimit == nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "daily_token_limit is required")
		return
	}
	if *req.DailyTokenLimit < 0 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "daily_token_limit must be >= 0")
		return
	}

	info, err := h.Tokens.GetToken(r.Context(), id)
	switch {
	case errors.Is(err, auth.ErrTokenNotFound):
		writeAdminError(w, http.StatusNotFound, "not_found", "token not found")
		return
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to load token")
		return
	}
	if info.UserID != viewer.ID && !viewer.IsAdmin() {
		writeAdminError(w, http.StatusForbidden, "forbidden", "only the token owner or an admin can change this token")
		return
	}

	updated, err := h.Tokens.UpdateTokenDailyLimit(r.Context(), id, *req.DailyTokenLimit,
		auditEntry(r, viewer, "token.limit"))
	if errors.Is(err, auth.ErrTokenNotFound) {
		writeAdminError(w, http.StatusNotFound, "not_found", "token not found")
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to update token")
		return
	}
	writeAdminOK(w, newTokenView(updated))
}
