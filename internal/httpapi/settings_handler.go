package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
)

// SettingsRepository is the persistence surface the settings handler needs.
type SettingsRepository interface {
	ListSettings(ctx context.Context) ([]config.SettingRow, error)
	UpsertSettingWithAudit(ctx context.Context, key string, value json.RawMessage, userID int64, audit channel.AuditEntry) error
}

// SettingsConfig validates proposed updates and reloads the live snapshot.
type SettingsConfig interface {
	ValidateUpdate(key string, value json.RawMessage) error
	Reload(ctx context.Context) error
}

// SettingsHandler serves the system settings endpoints (admin only).
type SettingsHandler struct {
	Settings SettingsRepository
	Config   SettingsConfig
}

// RegisterRoutes mounts settings endpoints on mux.
func (h *SettingsHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/settings", h.list)
	mux.HandleFunc("PUT /api/settings", h.update)
}

type settingView struct {
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	UpdatedAt string          `json:"updated_at"`
	UpdatedBy *int64          `json:"updated_by"`
}

func (h *SettingsHandler) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.admin(w, r); !ok {
		return
	}

	rows, err := h.Settings.ListSettings(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list settings")
		return
	}

	items := make([]settingView, 0, len(rows))
	for _, row := range rows {
		items = append(items, settingView{
			Key:       row.Key,
			Value:     row.Value,
			UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339),
			UpdatedBy: row.UpdatedBy,
		})
	}
	writeAdminOK(w, map[string]any{
		"items": items,
		"total": len(items),
	})
}

type updateSettingRequest struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

func (h *SettingsHandler) update(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.admin(w, r)
	if !ok {
		return
	}

	var req updateSettingRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if req.Key == "" || len(req.Value) == 0 || string(req.Value) == "null" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "key and value are required")
		return
	}

	if err := h.Config.ValidateUpdate(req.Key, req.Value); err != nil {
		if errors.Is(err, config.ErrUnknownSetting) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "key is not a writable setting")
			return
		}
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	if err := h.Settings.UpsertSettingWithAudit(r.Context(), req.Key, req.Value, viewer.ID, auditEntry(r, viewer, "setting.update")); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to save setting")
		return
	}

	// The contract requires the new value to take effect immediately,
	// not at the next periodic reload.
	if err := h.Config.Reload(r.Context()); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "setting saved but reload failed")
		return
	}
	writeAdminOK(w, nil)
}

func (h *SettingsHandler) admin(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return nil, false
	}
	if !viewer.IsAdmin() {
		writeAdminError(w, http.StatusForbidden, "forbidden", "admin role required")
		return nil, false
	}
	return viewer, true
}
