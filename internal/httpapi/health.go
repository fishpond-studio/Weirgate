package httpapi

import (
	"context"
	"io/fs"
	"net/http"
	"time"
)

// HealthChecker reports dependency health.
type HealthChecker interface {
	Check(ctx context.Context) (map[string]string, error)
}

// HealthHandler serves GET /health.
type HealthHandler struct {
	DB         Pinger
	Redis      Pinger
	CacheAge   func() time.Duration
	Version    string
	StartedAt  time.Time
}

// Pinger is the minimal interface a dependency must satisfy.
type Pinger interface {
	Ping(ctx context.Context) error
}

// ServeHTTP implements the health endpoint.
//
// Postgres failure or a badly stale cache means the gateway cannot serve
// correctly, so it reports 503. A Redis failure only degrades rate limiting
// and sessions; AI traffic still works, so it stays 200.
func (h *HealthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	checks := map[string]string{}
	status := "ok"

	if err := h.DB.Ping(ctx); err != nil {
		checks["postgres"] = "fail"
		status = "degraded"
	} else {
		checks["postgres"] = "ok"
	}

	if err := h.Redis.Ping(ctx); err != nil {
		checks["redis"] = "degraded"
		status = "degraded"
	} else {
		checks["redis"] = "ok"
	}

	cacheStale := false
	if h.CacheAge != nil {
		age := int(h.CacheAge().Seconds())
		checks["channel_cache_age_seconds"] = itoa(age)
		cacheStale = age > 120
		if cacheStale {
			status = "degraded"
		}
	}

	code := http.StatusOK
	if checks["postgres"] != "ok" || cacheStale {
		code = http.StatusServiceUnavailable
	}

	writeJSON(w, code, map[string]any{
		"status":         status,
		"version":        h.Version,
		"uptime_seconds": int(time.Since(h.StartedAt).Seconds()),
		"checks":         checks,
	})
}

// StaticHandler serves the embedded Vue build, falling back to index.html
// for client-side routes.
func StaticHandler(dist fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := trimLeadingSlash(r.URL.Path)
		if name == "" {
			name = "index.html"
		}
		if _, err := fs.Stat(dist, name); err != nil {
			name = "index.html"
		}
		http.ServeFileFS(w, r, dist, name)
	})
}

func trimLeadingSlash(p string) string {
	for len(p) > 0 && p[0] == '/' {
		p = p[1:]
	}
	return p
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
