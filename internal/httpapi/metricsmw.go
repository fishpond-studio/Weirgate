package httpapi

import (
	"net/http"
	"time"
)

// MetricsRecorder is the subset of the metrics registry the middleware needs.
type MetricsRecorder interface {
	ObserveRequest(method, route string, status int, d time.Duration)
}

// Metrics records request counts and latency per route.
//
// The route label uses the registered pattern rather than the raw path so
// high-cardinality identifiers do not explode the metric.
func Metrics(rec MetricsRecorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(sw, r)
			rec.ObserveRequest(r.Method, routeLabel(r.Pattern), sw.status, time.Since(start))
		})
	}
}

// routeLabel keeps cardinality bounded for unmatched paths.
func routeLabel(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	return pattern
}
