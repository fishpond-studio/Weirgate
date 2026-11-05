package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/fishpond-studio/Weirgate/internal/auth"
)

// UserRepository is the persistence surface auth needs from users.
type UserRepository interface {
	FindTokenByHash(ctx context.Context, hash string) (*auth.TokenRecord, error)
	UpsertOIDCUser(ctx context.Context, u OIDCIdentity) (*auth.User, bool, error)
	GetUser(ctx context.Context, id int64) (*auth.User, error)
	ListUsers(ctx context.Context) ([]auth.User, error)
	SetUserRole(ctx context.Context, id int64, role int) error
	SetUserStatus(ctx context.Context, id int64, status int) error
	CountAdmins(ctx context.Context) (int, error)
}

// OIDCIdentity is the subset of an ID Token Weirgate stores.
type OIDCIdentity struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// AuthHandler serves the OIDC and account endpoints.
type AuthHandler struct {
	Users          UserRepository
	OIDC           *OIDCClient
	Session        *auth.SessionManager
	BootstrapEmail string
}

// RegisterPublicRoutes mounts login endpoints that must work without a session.
func (h *AuthHandler) RegisterPublicRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/login", h.login)
	mux.HandleFunc("GET /api/auth/callback", h.callback)
}

// RegisterProtectedRoutes mounts endpoints that require an active session.
func (h *AuthHandler) RegisterProtectedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/auth/logout", h.logout)
	mux.HandleFunc("GET /api/auth/me", h.me)
}

func (h *AuthHandler) login(w http.ResponseWriter, r *http.Request) {
	redirect, err := h.OIDC.BeginLogin(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusServiceUnavailable, "oidc_unavailable", "identity provider unavailable")
		return
	}
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (h *AuthHandler) callback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "missing authorization code")
		return
	}

	identity, err := h.OIDC.CompleteLogin(r.Context(), code, state)
	if err != nil {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "login failed")
		return
	}

	user, created, err := h.Users.UpsertOIDCUser(r.Context(), identity)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "login failed")
		return
	}

	// First login by the bootstrap admin email is promoted to admin.
	if created && identity.EmailVerified && h.BootstrapEmail != "" &&
		equalFold(identity.Email, h.BootstrapEmail) && !user.IsAdmin() {
		if err := h.Users.SetUserRole(r.Context(), user.ID, auth.RoleAdmin); err == nil {
			user.Role = auth.RoleAdmin
		}
	}

	sessionID, sess, err := h.Session.NewSession(r.Context(), user)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "internal_error", "login failed")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
		Secure:   h.OIDC.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(h.Session.TTL().Seconds()),
	})
	http.SetCookie(w, &http.Cookie{
		Name:     "weirgate_csrf",
		Value:    sess.CSRFToken,
		Path:     "/",
		HttpOnly: false,
		Secure:   h.OIDC.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(h.Session.TTL().Seconds()),
	})

	http.Redirect(w, r, h.OIDC.RedirectAfterLogin(r.URL.Query().Get("redirect")), http.StatusFound)
}

func (h *AuthHandler) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = h.Session.Logout(r.Context(), c.Value)
	}
	for _, name := range []string{sessionCookie, "weirgate_csrf"} {
		http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1})
	}
	writeAdminOK(w, nil)
}

func (h *AuthHandler) me(w http.ResponseWriter, r *http.Request) {
	u, ok := UserFrom(r.Context())
	if !ok {
		writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	writeAdminOK(w, map[string]any{
		"id":    u.ID,
		"name":  u.Name,
		"email": u.Email,
		"role":  roleName(u.Role),
	})
}

func roleName(role int) string {
	if role == auth.RoleAdmin {
		return "admin"
	}
	return "user"
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// decodeJSON decodes a request body with a size limit.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	return json.NewDecoder(r.Body).Decode(dst)
}
