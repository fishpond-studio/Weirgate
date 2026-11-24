package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/fishpond-studio/Weirgate/internal/auth"
)

const sessionCookie = "weirgate_session"

// AuthMiddleware authenticates AI requests with Bearer tokens (and x-api-key on /v1/messages).
func AuthMiddleware(authenticator *auth.Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			plain, ok := apiToken(r)
			if !ok {
				writeV1Error(w, r, http.StatusUnauthorized, "authentication_error", "authentication_error", "unauthorized",
					"missing or malformed Authorization header")
				return
			}

			rec, err := authenticator.Authenticate(r.Context(), plain)
			switch {
			case err == nil:
			case errors.Is(err, auth.ErrInvalidToken), errors.Is(err, auth.ErrTokenExpired), errors.Is(err, auth.ErrUserDisabled):
				writeV1Error(w, r, http.StatusUnauthorized, "authentication_error", "authentication_error", "unauthorized",
					"invalid or expired token")
				return
			default:
				writeV1Error(w, r, http.StatusInternalServerError, "server_error", "api_error", "internal_error",
					"authentication unavailable")
				return
			}

			ctx := withTokenContext(r.Context(), rec)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// SessionUserLookup supplies a user's live authorization state. The session
// carries a role snapshot frozen at login and is sliding-renewed on every
// request, so without a per-request check a demoted or disabled user would
// keep their old privileges indefinitely.
type SessionUserLookup interface {
	UserAuthState(ctx context.Context, id int64) (role int, status int, err error)
}

// SessionMiddleware authenticates management requests with a session cookie,
// then revalidates the user's live role/status so role and status changes take
// effect on the very next request. A lookup failure fails closed (500): the
// management plane must not grant access it cannot authorize.
func SessionMiddleware(sessions *auth.SessionManager, users SessionUserLookup) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cookie, err := r.Cookie(sessionCookie)
			if err != nil {
				writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
				return
			}

			sess, err := sessions.Get(r.Context(), cookie.Value)
			if err != nil {
				writeAdminError(w, http.StatusUnauthorized, "unauthorized", "session expired or invalid")
				return
			}

			role, status, err := users.UserAuthState(r.Context(), sess.UserID)
			if errors.Is(err, auth.ErrUserNotFound) {
				writeAdminError(w, http.StatusUnauthorized, "unauthorized", "session expired or invalid")
				return
			}
			if err != nil {
				writeAdminError(w, http.StatusInternalServerError, "internal_error", "failed to validate session")
				return
			}
			if status != 1 {
				writeAdminError(w, http.StatusUnauthorized, "unauthorized", "account disabled")
				return
			}

			u := &auth.User{ID: sess.UserID, Name: sess.Name, Email: sess.Email, Role: role}
			ctx := context.WithValue(r.Context(), ctxKeyUser, u)
			ctx = context.WithValue(ctx, ctxKeySession, sess)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireAdmin rejects users without the admin role.
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFrom(r.Context())
		if !ok || !u.IsAdmin() {
			writeAdminError(w, http.StatusForbidden, "forbidden", "admin role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// CSRFMiddleware enforces Origin or double-submit token checks on state changes.
func CSRFMiddleware(publicOrigin string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				next.ServeHTTP(w, r)
				return
			}

			if origin := r.Header.Get("Origin"); origin != "" {
				if !strings.EqualFold(origin, publicOrigin) {
					writeAdminError(w, http.StatusForbidden, "csrf_rejected", "origin mismatch")
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			header := r.Header.Get("X-CSRF-Token")
			cookie, err := r.Cookie("weirgate_csrf")
			if err != nil || header == "" || header != cookie.Value {
				writeAdminError(w, http.StatusForbidden, "csrf_rejected", "missing or invalid CSRF token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// UserFrom returns the authenticated session user.
func UserFrom(ctx context.Context) (*auth.User, bool) {
	u, ok := ctx.Value(ctxKeyUser).(*auth.User)
	return u, ok
}

// SessionFrom returns the current browser session.
func SessionFrom(ctx context.Context) (*auth.Session, bool) {
	s, ok := ctx.Value(ctxKeySession).(*auth.Session)
	return s, ok
}

func apiToken(r *http.Request) (string, bool) {
	if tok, ok := bearerToken(r); ok {
		return tok, true
	}
	if r.URL.Path == "/v1/messages" {
		if key := strings.TrimSpace(r.Header.Get("x-api-key")); key != "" {
			return key, true
		}
	}
	return "", false
}

func bearerToken(r *http.Request) (string, bool) {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		return "", false
	}
	return token, true
}
