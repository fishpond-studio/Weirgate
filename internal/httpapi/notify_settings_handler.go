package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/notify"
)

// NotifySettingsRepository is the persistence surface the notify-settings
// handler needs.
type NotifySettingsRepository interface {
	ListNotifySettings(ctx context.Context) ([]notify.Setting, error)
	UpsertNotifySettingWithAudit(ctx context.Context, setting notify.Setting, userID int64, audit channel.AuditEntry) (notify.Setting, error)
}

// NotifySettingsHandler serves the notification configuration endpoints
// (admin only).
type NotifySettingsHandler struct {
	Settings NotifySettingsRepository
}

// RegisterRoutes mounts notify-settings endpoints on mux.
func (h *NotifySettingsHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/notify-settings", h.list)
	mux.HandleFunc("PUT /api/notify-settings", h.upsert)
}

// notifySettingView is the wire shape shared by GET items and the PUT
// response.
type notifySettingView struct {
	ID        int64           `json:"id"`
	Scene     string          `json:"scene"`
	Channel   string          `json:"channel"`
	Enabled   bool            `json:"enabled"`
	Config    json.RawMessage `json:"config"`
	UpdatedAt string          `json:"updated_at"`
}

func newNotifySettingView(s notify.Setting) notifySettingView {
	return notifySettingView{
		ID:        s.ID,
		Scene:     string(s.Scene),
		Channel:   string(s.Channel),
		Enabled:   s.Enabled,
		Config:    s.Config,
		UpdatedAt: s.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (h *NotifySettingsHandler) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.admin(w, r); !ok {
		return
	}

	rows, err := h.Settings.ListNotifySettings(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list notify settings")
		return
	}

	items := make([]notifySettingView, 0, len(rows))
	for _, row := range rows {
		items = append(items, newNotifySettingView(row))
	}
	writeAdminOK(w, map[string]any{"items": items})
}

// upsertNotifySettingRequest mirrors the documented PUT body. ID is
// intentionally absent: it is read-only.
type upsertNotifySettingRequest struct {
	Scene   string          `json:"scene"`
	Channel string          `json:"channel"`
	Enabled *bool           `json:"enabled"`
	Config  json.RawMessage `json:"config"`
}

func (h *NotifySettingsHandler) upsert(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.admin(w, r)
	if !ok {
		return
	}

	var req upsertNotifySettingRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if req.Scene == "" || req.Channel == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "scene and channel are required")
		return
	}
	if req.Enabled == nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "enabled is required")
		return
	}

	setting := notify.Setting{
		Scene:   notify.Scene(req.Scene),
		Channel: notify.Channel(req.Channel),
		Enabled: *req.Enabled,
		Config:  req.Config,
	}
	if err := setting.Validate(); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	saved, err := h.Settings.UpsertNotifySettingWithAudit(r.Context(), setting, viewer.ID,
		auditEntry(r, viewer, "notify_setting.update"))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to save notify setting")
		return
	}
	writeAdminOK(w, newNotifySettingView(saved))
}

func (h *NotifySettingsHandler) admin(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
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
