// Package httpapi wires routing, middleware, and handlers.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

type ctxKey string

const (
	ctxKeyRequestID ctxKey = "request_id"
	ctxKeyUser      ctxKey = "user"
	ctxKeySession   ctxKey = "session"
	ctxKeyClientIP  ctxKey = "client_ip"
)

// RequestIDFrom returns the request ID stored in ctx, if any.
func RequestIDFrom(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyRequestID).(string); ok {
		return v
	}
	return ""
}

func withRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKeyRequestID, id)
}

// requestIDMaxLen bounds the client-supplied id so it fits the log and
// usage_logs.request_id (TEXT) columns without truncation.
const requestIDMaxLen = 128

// validRequestID reports whether a client-supplied id is safe to echo.
//
// The id flows into access/panic logs and into usage_logs.request_id, which is
// part of the (request_id, created_at) idempotency key. Restricting it to an
// unambiguous ASCII set keeps control characters and newlines out of logs and
// stops callers from smuggling look-alike separators into the key. Anything
// else is rejected and the server mints its own id instead (issue #34).
func validRequestID(id string) bool {
	if id == "" || len(id) > requestIDMaxLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// RequestID assigns or echoes X-Request-Id.
//
// A client id is only echoed when it passes validRequestID; otherwise a fresh
// server-side uuid replaces it, so logs and the usage idempotency key never
// carry caller-chosen junk.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !validRequestID(id) {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(withRequestID(r.Context(), id)))
	})
}

// ClientIPFrom returns the client address resolved by the ClientIP middleware.
func ClientIPFrom(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctxKeyClientIP).(string)
	return v, ok
}

// ClientIP resolves the caller's address once per request and stores it in the
// context, so rate limiting, usage records, and audit entries all use the same
// value. Resolving it per call site let the audit trail disagree with the rest
// of the system under a trusted proxy.
func ClientIP(trustedProxy bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := clientIP(r, trustedProxy)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyClientIP, ip)))
		})
	}
}

// Recovery turns panics into 500 responses.
func Recovery(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if v := recover(); v != nil {
					logger.Error("panic recovered",
						"request_id", RequestIDFrom(r.Context()),
						"panic", v,
					)
					http.Error(w, "internal server error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// RequireBearer wraps h so it is reachable only with a matching
// "Authorization: Bearer <token>" header. It protects operator endpoints such
// as /metrics when they are exposed beyond loopback.
func RequireBearer(token string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain, ok := bearerToken(r)
		if !ok || !cryptox.SecureCompare(plain, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			writeAdminError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// SecurityHeaders sets baseline hardening headers on every response.
//
// The management panel is a same-origin SPA that renders JSON data and never
// needs to be framed or loaded as a document type other than HTML, so
// denying framing (clickjacking) and MIME sniffing is safe. The CSP allows the
// inline theme bootstrap script in index.html and same-origin fetches; it is a
// fallback defense, not a substitute for escaping.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self' 'unsafe-inline'; "+
				"style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
				"connect-src 'self'; frame-ancestors 'none'; base-uri 'self'")
		next.ServeHTTP(w, r)
	})
}

// AccessLog records method, path, status, and duration for every request.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)

			logger.Info("request completed",
				"request_id", RequestIDFrom(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"status", rec.status,
				"duration_ms", time.Since(start).Milliseconds(),
			)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.wroteHeader {
		return
	}
	s.wroteHeader = true
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.wroteHeader = true
	}
	return s.ResponseWriter.Write(b)
}

// Flush forwards to the underlying writer so SSE keeps working through the
// logging wrapper.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Chain applies middleware in order: the first listed runs outermost.
func Chain(h http.Handler, middlewares ...func(http.Handler) http.Handler) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		h = middlewares[i](h)
	}
	return h
}
