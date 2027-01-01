package httpapi

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/config"
)

// RateLimiter is the shared-window counter used by the middleware.
type RateLimiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, remaining int, err error)
}

// LocalLimiter is an in-process fallback used when Redis is unavailable.
//
// Single-instance deployments behave identically to Redis; the only difference
// is that counters do not survive a restart.
type LocalLimiter struct {
	mu      sync.Mutex
	buckets map[string]localBucket
	now     func() time.Time
}

type localBucket struct {
	count   int
	resetAt time.Time
}

// NewLocalLimiter builds an empty LocalLimiter.
func NewLocalLimiter() *LocalLimiter {
	return &LocalLimiter{buckets: make(map[string]localBucket), now: time.Now}
}

// Allow implements RateLimiter.
func (l *LocalLimiter) Allow(_ context.Context, key string, limit int, window time.Duration) (bool, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	bucket, ok := l.buckets[key]
	if !ok || now.After(bucket.resetAt) {
		bucket = localBucket{resetAt: now.Add(window)}
	}
	bucket.count++
	l.buckets[key] = bucket

	// Opportunistic cleanup so the map does not grow without bound.
	if len(l.buckets) > 10000 {
		for k, b := range l.buckets {
			if now.After(b.resetAt) {
				delete(l.buckets, k)
			}
		}
	}

	remaining := limit - bucket.count
	if remaining < 0 {
		remaining = 0
	}
	return bucket.count <= limit, remaining, nil
}

// FallbackLimiter tries the primary limiter and falls back to a local counter
// when the primary fails, so a Redis outage never rejects all traffic.
type FallbackLimiter struct {
	primary  RateLimiter
	fallback RateLimiter
}

// NewFallbackLimiter builds a limiter with the given primary and fallback.
func NewFallbackLimiter(primary, fallback RateLimiter) *FallbackLimiter {
	return &FallbackLimiter{primary: primary, fallback: fallback}
}

// Allow implements RateLimiter.
func (f *FallbackLimiter) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, int, error) {
	allowed, remaining, err := f.primary.Allow(ctx, key, limit, window)
	if err == nil {
		return allowed, remaining, nil
	}
	return f.fallback.Allow(ctx, key, limit, window)
}

// RateLimitConfig supplies the current limits, the clock, and an optional
// counter that records rejections by scope.
type RateLimitConfig struct {
	Settings func() *config.Settings
	Now      func() time.Time
	// OnReject is called when a request is rejected, with the scope name.
	OnReject func(scope string)
}

func (c RateLimitConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c RateLimitConfig) reject(scope string) {
	if c.OnReject != nil {
		c.OnReject(scope)
	}
}

// RateLimitByToken limits /v1 requests per API token.
func RateLimitByToken(limiter RateLimiter, cfg RateLimitConfig) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec, ok := TokenFrom(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}

			limit := cfg.Settings().RateLimit.TokenPerMinute
			allowed, remaining, err := limiter.Allow(r.Context(), "token:"+strconv.FormatInt(rec.TokenID, 10), limit, time.Minute)
			if err != nil {
				// Redis is down: fail open rather than reject all traffic.
				next.ServeHTTP(w, r)
				return
			}
			if !allowed {
				cfg.reject("token")
				writeRateLimited(w, r, limit, remaining, cfg.now().Add(time.Minute))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimitBySession limits /api requests per browser session.
func RateLimitBySession(limiter RateLimiter, cfg RateLimitConfig) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess, ok := SessionFrom(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}

			limit := cfg.Settings().RateLimit.AdminPerMinute
			allowed, remaining, err := limiter.Allow(r.Context(), "session:"+strconv.FormatInt(sess.UserID, 10), limit, time.Minute)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			if !allowed {
				cfg.reject("session")
				writeRateLimited(w, r, limit, remaining, cfg.now().Add(time.Minute))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimitLogin limits the unauthenticated login endpoints by client IP.
func RateLimitLogin(limiter RateLimiter, cfg RateLimitConfig, trustedProxy bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit := cfg.Settings().Auth.LoginIPPerMinute
			// Prefer the address the ClientIP middleware resolved so the limit
			// key matches the IP recorded elsewhere; fall back to resolving it
			// here for callers that mount this outside that middleware.
			ip, ok := ClientIPFrom(r.Context())
			if !ok {
				ip = clientIP(r, trustedProxy)
			}
			key := "login:" + ip
			allowed, remaining, err := limiter.Allow(r.Context(), key, limit, time.Minute)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			if !allowed {
				cfg.reject("login")
				writeRateLimited(w, r, limit, remaining, cfg.now().Add(time.Minute))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// clientIP resolves the caller address, honoring X-Forwarded-For only when
// the deployment declares a trusted proxy.
//
// When X-Forwarded-For is honored, the rightmost entry is used: that is the
// address the trusted proxy appended for the client. Any entries to its left
// were supplied by the caller and cannot be trusted — reading the leftmost (as
// before) let a client prepend an arbitrary value and evade the per-IP login
// rate limit or forge the IP recorded in usage and audit rows.
//
// Only a valid IP is returned. A malformed X-Forwarded-For entry (an empty
// rightmost field, a comma, a hostname, junk) falls through to RemoteAddr
// instead of being passed on: audit_logs.ip is an INET column, so a bad value
// would fail the whole insert and turn an admin action into a 500. Falling
// back never widens trust — a trusted proxy always sets RemoteAddr to its own
// address, so the value is at worst the proxy, never attacker-supplied.
func clientIP(r *http.Request, trustedProxy bool) string {
	if trustedProxy {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			// Rightmost entry, the one the trusted proxy appended.
			candidate := fwd
			if i := strings.LastIndexByte(fwd, ','); i >= 0 {
				candidate = fwd[i+1:]
			}
			if ip := trimSpace(candidate); isIPLiteral(ip) {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// RemoteAddr may be a bare IP (no port) in tests and some transports.
		if isIPLiteral(r.RemoteAddr) {
			return r.RemoteAddr
		}
		return ""
	}
	if isIPLiteral(host) {
		return host
	}
	return ""
}

// isIPLiteral reports whether s parses as an IP address accepted by
// Postgres' INET type. IPv6 zone suffixes (fe80::1%en0) are rejected: the
// database does not accept them and they are link-local to the client anyway.
func isIPLiteral(s string) bool {
	if s == "" || strings.ContainsAny(s, "%,") {
		return false
	}
	return net.ParseIP(s) != nil
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

func writeRateLimited(w http.ResponseWriter, r *http.Request, limit, remaining int, resetAt time.Time) {
	w.Header().Set("Retry-After", "30")
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
	writeV1Error(w, r, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_error", "rate_limited",
		"Rate limit exceeded. Retry after 30 seconds.")
}
