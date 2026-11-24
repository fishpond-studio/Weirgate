package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
)

// UserAdminRepository is the persistence surface the user handler needs.
type UserAdminRepository interface {
	ListUserInfos(ctx context.Context, f auth.UserFilter) ([]auth.UserInfo, int64, error)
	SetUserRoleWithAudit(ctx context.Context, id int64, role int, audit channel.AuditEntry) (*auth.UserInfo, error)
	SetUserStatusWithAudit(ctx context.Context, id int64, status int, audit channel.AuditEntry) (*auth.UserInfo, error)
}

// UserHandler serves the admin user management endpoints.
type UserHandler struct {
	Users UserAdminRepository
}

// RegisterRoutes mounts user endpoints on mux.
func (h *UserHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/users", h.list)
	mux.HandleFunc("PUT /api/users/{id}/role", h.setRole)
	mux.HandleFunc("PUT /api/users/{id}/status", h.setStatus)
}

type userView struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Email       string  `json:"email"`
	Role        string  `json:"role"`
	Status      int     `json:"status"`
	CreatedAt   string  `json:"created_at"`
	LastLoginAt *string `json:"last_login_at"`
}

func newUserView(info *auth.UserInfo) userView {
	v := userView{
		ID:        info.ID,
		Name:      info.Name,
		Email:     info.Email,
		Role:      roleName(info.Role),
		Status:    info.Status,
		CreatedAt: info.CreatedAt.UTC().Format(time.RFC3339),
	}
	if info.LastLoginAt != nil {
		s := info.LastLoginAt.UTC().Format(time.RFC3339)
		v.LastLoginAt = &s
	}
	return v
}

func (h *UserHandler) admin(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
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

func (h *UserHandler) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.admin(w, r); !ok {
		return
	}

	q := r.URL.Query()
	var f auth.UserFilter
	if v := q.Get("role"); v != "" {
		switch v {
		case "admin":
			role := auth.RoleAdmin
			f.Role = &role
		case "user":
			role := auth.RoleUser
			f.Role = &role
		default:
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "role must be admin or user")
			return
		}
	}
	if v := q.Get("status"); v != "" {
		switch v {
		case "1":
			status := 1
			f.Status = &status
		case "2":
			status := 2
			f.Status = &status
		default:
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "status must be 1 or 2")
			return
		}
	}
	f.Page = atoiDefault(q.Get("page"), 1)
	f.Size = atoiDefault(q.Get("page_size"), 50)

	infos, total, err := h.Users.ListUserInfos(r.Context(), f)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to list users")
		return
	}

	items := make([]userView, 0, len(infos))
	for i := range infos {
		items = append(items, newUserView(&infos[i]))
	}
	writeAdminOK(w, map[string]any{
		"items":     items,
		"total":     total,
		"page":      f.Page,
		"page_size": f.Limit(),
	})
}

type setRoleRequest struct {
	Role string `json:"role"`
}

func (h *UserHandler) setRole(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.admin(w, r)
	if !ok {
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid user id")
		return
	}
	if id == viewer.ID {
		writeAdminError(w, http.StatusForbidden, "forbidden", "cannot change your own role")
		return
	}

	var req setRoleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	var role int
	switch req.Role {
	case "admin":
		role = auth.RoleAdmin
	case "user":
		role = auth.RoleUser
	default:
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "role must be admin or user")
		return
	}

	info, err := h.Users.SetUserRoleWithAudit(r.Context(), id, role, auditEntry(r, viewer, "user.role"))
	h.writeMutationResult(w, info, err, "failed to update user role")
}

type setStatusRequest struct {
	Status int `json:"status"`
}

func (h *UserHandler) setStatus(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.admin(w, r)
	if !ok {
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "invalid user id")
		return
	}

	var req setStatusRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "malformed JSON body")
		return
	}
	if req.Status != 1 && req.Status != 2 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "status must be 1 or 2")
		return
	}

	info, err := h.Users.SetUserStatusWithAudit(r.Context(), id, req.Status, auditEntry(r, viewer, "user.status"))
	h.writeMutationResult(w, info, err, "failed to update user status")
}

func (h *UserHandler) writeMutationResult(w http.ResponseWriter, info *auth.UserInfo, err error, fallback string) {
	switch {
	case errors.Is(err, auth.ErrUserNotFound):
		writeAdminError(w, http.StatusNotFound, "not_found", "user not found")
	case errors.Is(err, auth.ErrLastAdmin):
		writeAdminError(w, http.StatusConflict, "last_admin", "cannot remove the last active admin")
	case err != nil:
		writeAdminError(w, http.StatusInternalServerError, "internal_error", fallback)
	default:
		writeAdminOK(w, newUserView(info))
	}
}
