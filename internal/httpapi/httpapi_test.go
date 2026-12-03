package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- helpers ---------------------------------------------------------------

type memSessions struct {
	mu    sync.RWMutex
	items map[string]*auth.Session
}

func (m *memSessions) Get(_ context.Context, key string) (*auth.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session := m.items[key]
	if session == nil {
		return nil, nil
	}
	copy := *session
	return &copy, nil
}
func (m *memSessions) Put(_ context.Context, key string, s *auth.Session, _ time.Duration) error {
	copy := *s
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[key] = &copy
	return nil
}
func (m *memSessions) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, key)
	return nil
}

type okPinger struct{ err error }

func (p okPinger) Ping(context.Context) error { return p.err }

type staticModels []string

func (s staticModels) ListModels(context.Context) ([]string, error) { return s, nil }

func newTestHandler(t *testing.T) (http.Handler, *auth.SessionManager, string) {
	t.Helper()

	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)

	_, sess, err := sessions.NewSession(context.Background(), &auth.User{
		ID: 1, Name: "alice", Role: auth.RoleAdmin,
	})
	require.NoError(t, err)

	handler := NewRouter(RouterConfig{
		Health: &HealthHandler{
			DB:        okPinger{},
			Redis:     okPinger{},
			Version:   "test",
			StartedAt: time.Now(),
		},
		Auth:              &AuthHandler{Users: nil, Session: sessions},
		AI:                &AIHandler{Models: staticModels{"gpt-4o"}},
		SessionMiddleware: SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1, Role: auth.RoleAdmin})),
		TokenMiddleware:   AuthMiddleware(auth.NewAuthenticator(nil)),
		PublicOrigin:      "https://gateway.example.com",
	})
	return handler, sessions, sess.CSRFToken
}

// --- health ----------------------------------------------------------------

func TestHealth_OK(t *testing.T) {
	h, _, _ := newTestHandler(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"status":"ok"`)
}

func TestHealth_PostgresDown_Returns503(t *testing.T) {
	h := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{err: assert.AnError}, Redis: okPinger{}, Version: "t", StartedAt: time.Now()},
		Auth:   &AuthHandler{}, AI: &AIHandler{Models: staticModels{}},
		SessionMiddleware: func(n http.Handler) http.Handler { return n },
		TokenMiddleware:   func(n http.Handler) http.Handler { return n },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), `"postgres":"fail"`)
}

func TestHealth_RedisDown_Stays200(t *testing.T) {
	h := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{}, Redis: okPinger{err: assert.AnError}, Version: "t", StartedAt: time.Now()},
		Auth:   &AuthHandler{}, AI: &AIHandler{Models: staticModels{}},
		SessionMiddleware: func(n http.Handler) http.Handler { return n },
		TokenMiddleware:   func(n http.Handler) http.Handler { return n },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"degraded"`)
}

func TestHealth_StaleCache_Returns503(t *testing.T) {
	h := NewRouter(RouterConfig{
		Health: &HealthHandler{
			DB: okPinger{}, Redis: okPinger{}, Version: "t", StartedAt: time.Now(),
			CacheAge: func() time.Duration { return 10 * time.Minute },
		},
		Auth: &AuthHandler{}, AI: &AIHandler{Models: staticModels{}},
		SessionMiddleware: func(n http.Handler) http.Handler { return n },
		TokenMiddleware:   func(n http.Handler) http.Handler { return n },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

// --- /v1 auth --------------------------------------------------------------

type fixedTokens map[string]*auth.TokenRecord

func (f fixedTokens) FindTokenByHash(_ context.Context, hash string) (*auth.TokenRecord, error) {
	return f[hash], nil
}

func TestV1_RequiresBearer(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	authenticator := auth.NewAuthenticator(fixedTokens{
		cryptox.HashToken("sk-good"): {TokenID: 1, UserID: 1, ExpiresAt: &expiry, User: auth.User{ID: 1}},
	})

	h := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{}, Redis: okPinger{}, Version: "t", StartedAt: time.Now()},
		Auth:   &AuthHandler{}, AI: &AIHandler{Models: staticModels{"gpt-4o"}},
		SessionMiddleware: func(n http.Handler) http.Handler { return n },
		TokenMiddleware:   AuthMiddleware(authenticator),
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestV1_RejectsInvalidToken(t *testing.T) {
	authenticator := auth.NewAuthenticator(fixedTokens{})

	h := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{}, Redis: okPinger{}, Version: "t", StartedAt: time.Now()},
		Auth:   &AuthHandler{}, AI: &AIHandler{Models: staticModels{"gpt-4o"}},
		SessionMiddleware: func(n http.Handler) http.Handler { return n },
		TokenMiddleware:   AuthMiddleware(authenticator),
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-nope")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"unauthorized"`)
}

func TestV1_ListsModelsWithValidToken(t *testing.T) {
	expiry := time.Now().Add(time.Hour)
	authenticator := auth.NewAuthenticator(fixedTokens{
		cryptox.HashToken("sk-good"): {TokenID: 1, UserID: 1, ExpiresAt: &expiry, User: auth.User{ID: 1}},
	})

	h := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{}, Redis: okPinger{}, Version: "t", StartedAt: time.Now()},
		Auth:   &AuthHandler{}, AI: &AIHandler{Models: staticModels{"gpt-4o", "claude-sonnet-4-6"}},
		SessionMiddleware: func(n http.Handler) http.Handler { return n },
		TokenMiddleware:   AuthMiddleware(authenticator),
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-good")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"id":"gpt-4o"`)
	assert.Contains(t, rec.Body.String(), `"id":"claude-sonnet-4-6"`)
}

// --- /api session + CSRF ---------------------------------------------------

func TestAPI_RequiresSession(t *testing.T) {
	h, _, _ := newTestHandler(t)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAPI_MeWithSession(t *testing.T) {
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	sessionID, _, err := sessions.NewSession(context.Background(), &auth.User{ID: 1, Name: "alice", Role: auth.RoleAdmin})
	require.NoError(t, err)

	h := NewRouter(RouterConfig{
		Health: &HealthHandler{DB: okPinger{}, Redis: okPinger{}, Version: "t", StartedAt: time.Now()},
		Auth:   &AuthHandler{Session: sessions}, AI: &AIHandler{Models: staticModels{}},
		SessionMiddleware: SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1, Role: auth.RoleAdmin})),
		TokenMiddleware:   func(n http.Handler) http.Handler { return n },
		PublicOrigin:      "https://gateway.example.com",
	})

	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"role":"admin"`)
}

func TestCSRF_RejectsWriteWithoutToken(t *testing.T) {
	next := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

	req := httptest.NewRequest(http.MethodPost, "/api/x", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()
	CSRFMiddleware("https://gateway.example.com")(http.HandlerFunc(next)).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "csrf_rejected")
}

func TestCSRF_AllowsMatchingOrigin(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/x", nil)
	req.Header.Set("Origin", "https://gateway.example.com")
	rec := httptest.NewRecorder()
	CSRFMiddleware("https://gateway.example.com")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestCSRF_AllowsDoubleSubmitToken(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/x", nil)
	req.Header.Set("X-CSRF-Token", "abc")
	req.AddCookie(&http.Cookie{Name: "weirgate_csrf", Value: "abc"})
	rec := httptest.NewRecorder()
	CSRFMiddleware("https://gateway.example.com")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestCSRF_AllowsSafeMethods(t *testing.T) {
	rec := httptest.NewRecorder()
	CSRFMiddleware("https://gateway.example.com")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/x", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
}

// --- middleware ------------------------------------------------------------

func TestRequestID_EchoesClientHeader(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = RequestIDFrom(r.Context())
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-Id", "abc-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, "abc-123", got)
	assert.Equal(t, "abc-123", rec.Header().Get("X-Request-Id"))
}

func TestRequestID_GeneratesWhenAbsent(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = RequestIDFrom(r.Context())
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	assert.NotEmpty(t, got)
	assert.Equal(t, got, rec.Header().Get("X-Request-Id"))
}

// A client id that fails the charset/length guard must be replaced, not echoed,
// so logs and the usage_logs idempotency key never carry caller junk (issue #34).
func TestRequestID_ReplacesInvalidClientHeader(t *testing.T) {
	invalid := []string{
		"bad id",                 // space
		"line\nbreak",            // newline -> log injection
		"ctl\x00byte",            // control byte
		"colon:sep",              // look-alike separator
		"unicode-中文",             // non-ASCII
		strings.Repeat("a", 129), // too long
		"",
	}

	for _, id := range invalid {
		t.Run(id, func(t *testing.T) {
			var got string
			h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = RequestIDFrom(r.Context())
			}))

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Request-Id", id)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assert.NotEqual(t, id, got, "invalid id must not be echoed")
			assert.NotEmpty(t, got)
			assert.Equal(t, got, rec.Header().Get("X-Request-Id"))
		})
	}
}

func TestRequestID_AcceptsConservativeCharset(t *testing.T) {
	for _, id := range []string{"abc-123", "A.b_c-9", strings.Repeat("a", 128)} {
		t.Run(id, func(t *testing.T) {
			var got string
			h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = RequestIDFrom(r.Context())
			}))

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Request-Id", id)
			h.ServeHTTP(httptest.NewRecorder(), req)

			assert.Equal(t, id, got, "valid client id must be preserved verbatim")
		})
	}
}

func TestStatusRecorder_Flush(t *testing.T) {
	rec := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: rec, status: http.StatusOK}
	sr.WriteHeader(http.StatusTeapot)
	sr.WriteHeader(http.StatusOK) // second call must be ignored
	sr.Flush()

	assert.Equal(t, http.StatusTeapot, sr.status)
}

func TestChainOrder(t *testing.T) {
	var order []string
	mw := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}

	Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), mw("a"), mw("b")).ServeHTTP(
		httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	assert.Equal(t, []string{"a", "b"}, order)
}
