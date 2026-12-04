package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubLimiter struct {
	allowed   bool
	remaining int
	err       error
	calls     int
}

func (s *stubLimiter) Allow(context.Context, string, int, time.Duration) (bool, int, error) {
	s.calls++
	return s.allowed, s.remaining, s.err
}

func settingsWith(admin, token, login int) *config.Settings {
	s := config.DefaultSettings()
	s.RateLimit.AdminPerMinute = admin
	s.RateLimit.TokenPerMinute = token
	s.Auth.LoginIPPerMinute = login
	return &s
}

func okHandler(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func TestLocalLimiter_AllowsWithinLimit(t *testing.T) {
	l := NewLocalLimiter()
	for i := 0; i < 3; i++ {
		allowed, _, err := l.Allow(context.Background(), "k", 3, time.Minute)
		require.NoError(t, err)
		assert.True(t, allowed, "request %d should be allowed", i+1)
	}

	allowed, remaining, err := l.Allow(context.Background(), "k", 3, time.Minute)
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Equal(t, 0, remaining)
}

func TestLocalLimiter_ResetsAfterWindow(t *testing.T) {
	start := time.Now()
	l := NewLocalLimiter()
	l.now = func() time.Time { return start }

	allowed, _, err := l.Allow(context.Background(), "k", 1, time.Minute)
	require.NoError(t, err)
	assert.True(t, allowed)

	allowed, _, err = l.Allow(context.Background(), "k", 1, time.Minute)
	require.NoError(t, err)
	assert.False(t, allowed)

	l.now = func() time.Time { return start.Add(2 * time.Minute) }
	allowed, _, err = l.Allow(context.Background(), "k", 1, time.Minute)
	require.NoError(t, err)
	assert.True(t, allowed, "counter must reset after the window")
}

func TestLocalLimiter_IsolatesKeys(t *testing.T) {
	l := NewLocalLimiter()
	allowed, _, _ := l.Allow(context.Background(), "a", 1, time.Minute)
	assert.True(t, allowed)
	allowed, _, _ = l.Allow(context.Background(), "b", 1, time.Minute)
	assert.True(t, allowed)
}

func TestFallbackLimiter_UsesPrimary(t *testing.T) {
	primary := &stubLimiter{allowed: true, remaining: 5}
	f := NewFallbackLimiter(primary, NewLocalLimiter())

	allowed, remaining, err := f.Allow(context.Background(), "k", 10, time.Minute)
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Equal(t, 5, remaining)
	assert.Equal(t, 1, primary.calls)
}

func TestFallbackLimiter_FallsBackOnError(t *testing.T) {
	primary := &stubLimiter{err: errors.New("redis down")}
	f := NewFallbackLimiter(primary, NewLocalLimiter())

	allowed, _, err := f.Allow(context.Background(), "k", 10, time.Minute)
	require.NoError(t, err)
	assert.True(t, allowed, "must not reject traffic when the primary fails")
}

func TestRateLimitBySession_RejectsOverLimit(t *testing.T) {
	limiter := &stubLimiter{allowed: false, remaining: 0}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	sessionID, _, err := sessions.NewSession(context.Background(), &auth.User{ID: 1})
	require.NoError(t, err)

	cfg := RateLimitConfig{
		Settings: func() *config.Settings { return settingsWith(2, 10, 10) },
		Now:      time.Now,
	}
	h := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1}))(
		RateLimitBySession(limiter, cfg)(http.HandlerFunc(okHandler)))

	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "2", rec.Header().Get("X-RateLimit-Limit"))
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
}

func TestRateLimitBySession_AllowsUnderLimit(t *testing.T) {
	limiter := &stubLimiter{allowed: true, remaining: 9}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	sessionID, _, err := sessions.NewSession(context.Background(), &auth.User{ID: 1})
	require.NoError(t, err)

	cfg := RateLimitConfig{Settings: func() *config.Settings { return settingsWith(10, 10, 10) }, Now: time.Now}
	h := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1}))(RateLimitBySession(limiter, cfg)(http.HandlerFunc(okHandler)))

	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestRateLimitBySession_SkipsWithoutSession(t *testing.T) {
	limiter := &stubLimiter{allowed: false}
	h := RateLimitBySession(limiter, RateLimitConfig{Settings: func() *config.Settings { return settingsWith(1, 1, 1) }})(http.HandlerFunc(okHandler))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/x", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 0, limiter.calls, "unauthenticated requests are handled by the session middleware")
}

func TestRateLimitByToken_RejectsOverLimit(t *testing.T) {
	limiter := &stubLimiter{allowed: false}

	expiry := time.Now().Add(time.Hour)
	authenticator := auth.NewAuthenticator(fixedTokens{
		cryptox.HashToken("sk-good"): {TokenID: 1, UserID: 1, ExpiresAt: &expiry, User: auth.User{ID: 1}},
	})

	cfg := RateLimitConfig{Settings: func() *config.Settings { return settingsWith(10, 2, 10) }, Now: time.Now}
	h := AuthMiddleware(authenticator)(RateLimitByToken(limiter, cfg)(http.HandlerFunc(okHandler)))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer sk-good")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "2", rec.Header().Get("X-RateLimit-Limit"))
}

func TestRateLimitLogin_KeysByIP(t *testing.T) {
	limiter := NewLocalLimiter()
	cfg := RateLimitConfig{Settings: func() *config.Settings { return settingsWith(10, 10, 1) }, Now: time.Now}
	h := RateLimitLogin(limiter, cfg, false)(http.HandlerFunc(okHandler))

	first := httptest.NewRequest(http.MethodGet, "/api/auth/login", nil)
	first.RemoteAddr = "10.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, first)
	assert.Equal(t, http.StatusOK, rec.Code)

	second := httptest.NewRequest(http.MethodGet, "/api/auth/login", nil)
	second.RemoteAddr = "10.0.0.1:1235"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, second)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)

	other := httptest.NewRequest(http.MethodGet, "/api/auth/login", nil)
	other.RemoteAddr = "10.0.0.2:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, other)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestClientIP_TrustedProxyUsesForwardedFor(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	// The trusted proxy appends the real client to the right; anything to its
	// left was supplied by the caller.
	req.Header.Set("X-Forwarded-For", "203.0.113.5, 10.0.0.9")

	assert.Equal(t, "10.0.0.9", clientIP(req, true), "rightmost entry is the trusted one")
	assert.Equal(t, "10.0.0.9", clientIP(req, false))
}

// A caller must not be able to spoof its address by prepending an XFF entry:
// the trusted proxy's appended value (rightmost) wins.
func TestClientIP_ProxySpoofIgnored(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")

	assert.Equal(t, "198.51.100.7", clientIP(req, true))
}

// The ClientIP middleware stores its resolution in context so every consumer
// reads the same value.
func TestClientIPMiddleware_PopulatesContext(t *testing.T) {
	var got string
	h := ClientIP(true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = ClientIPFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.9:1234"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7")
	h.ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, "198.51.100.7", got)
}

func TestRateLimit_FailsOpenOnLimiterError(t *testing.T) {
	limiter := &stubLimiter{err: errors.New("redis down")}
	sessions := auth.NewSessionManager(&memSessions{items: map[string]*auth.Session{}}, []byte("k"), time.Hour)
	sessionID, _, err := sessions.NewSession(context.Background(), &auth.User{ID: 1})
	require.NoError(t, err)

	cfg := RateLimitConfig{Settings: func() *config.Settings { return settingsWith(1, 1, 1) }, Now: time.Now}
	h := SessionMiddleware(sessions, lookupFor(&auth.User{ID: 1}))(RateLimitBySession(limiter, cfg)(http.HandlerFunc(okHandler)))

	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionID})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code, "limiter errors must not reject traffic")
}
