package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// AuditRepository is the read surface the audit log handler needs.
type AuditRepository interface {
	ListAuditLogs(ctx context.Context, f channel.AuditFilter) ([]channel.AuditLogInfo, int64, error)
}

// AuditHandler serves the audit log endpoint (admin only).
type AuditHandler struct {
	Audit AuditRepository
}

// RegisterRoutes mounts audit endpoints on mux.
func (h *AuditHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/audit-logs", h.list)
}

type auditLogView struct {
	ID          int64           `json:"id"`
	ActorUserID *int64          `json:"actor_user_id"`
	Action      string          `json:"action"`
	ObjectType  string          `json:"object_type"`
	ObjectID    string          `json:"object_id"`
	Before      json.RawMessage `json:"before"`
	After       json.RawMessage `json:"after"`
	IP          string          `json:"ip"`
	CreatedAt   string          `json:"created_at"`
}

func (h *AuditHandler) list(w http.ResponseWriter, r *http.Request) {
	viewer, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !viewer.IsAdmin() {
		writeAdminError(w, http.StatusForbidden, "forbidden", "admin role required")
		return
	}

	q := r.URL.Query()
	var f channel.AuditFilter
	if v := q.Get("actor_user_id"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "actor_user_id must be a positive integer")
			return
		}
		f.ActorUserID = &n
	}
	f.ObjectType = q.Get("object_type")
	f.ObjectID = q.Get("object_id")
	if v := q.Get("start"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "start must be RFC3339")
			return
		}
		f.Start = &t
	}
	if v := q.Get("end"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "end must be RFC3339")
			return
		}
		f.End = &t
	}
	if f.Start != nil && f.End != nil && !f.End.After(*f.Start) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "end must be after start")
		return
	}
	f.Page = atoiDefault(q.Get("page"), 1)
	f.Size = atoiDefault(q.Get("page_size"), 50)

	infos, total, err := h.Audit.ListAuditLogs(r.Context(), f)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list audit logs")
		return
	}

	items := make([]auditLogView, 0, len(infos))
	for _, info := range infos {
		items = append(items, auditLogView{
			ID:          info.ID,
			ActorUserID: info.ActorUserID,
			Action:      info.Action,
			ObjectType:  info.ObjectType,
			ObjectID:    info.ObjectID,
			Before:      info.Before,
			After:       info.After,
			IP:          info.IP,
			CreatedAt:   info.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	writeAdminOK(w, map[string]any{
		"items":     items,
		"total":     total,
		"page":      f.Page,
		"page_size": f.Limit(),
	})
}
