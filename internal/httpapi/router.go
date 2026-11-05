package httpapi

import (
	"net/http"
)

// RouterConfig bundles everything needed to build the HTTP handler.
type RouterConfig struct {
	Health *HealthHandler
	Auth   *AuthHandler
	AI     *AIHandler
	// Sessions authenticates /api/* requests.
	SessionMiddleware func(http.Handler) http.Handler
	// Tokens authenticates /v1/* requests.
	TokenMiddleware func(http.Handler) http.Handler
	// PublicOrigin is the expected Origin header value for CSRF checks.
	PublicOrigin string
	// Static serves the embedded frontend; may be nil.
	Static http.Handler
	// Metrics serves Prometheus metrics; may be nil.
	Metrics http.Handler
}

// NewRouter builds the top-level handler.
func NewRouter(cfg RouterConfig) http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /health", cfg.Health)
	if cfg.Metrics != nil {
		mux.Handle("GET /metrics", cfg.Metrics)
	}

	// Auth: login/callback are public, me/logout require a session.
	cfg.Auth.RegisterPublicRoutes(mux)

	// /v1/* requires a Bearer token.
	v1 := http.NewServeMux()
	cfg.AI.RegisterRoutes(v1)
	mux.Handle("/v1/", cfg.TokenMiddleware(v1))

	// /api/* requires a session; state-changing methods also require CSRF.
	// Protected routes are registered on the inner mux so they inherit both.
	protected := http.NewServeMux()
	cfg.Auth.RegisterProtectedRoutes(protected)
	mux.Handle("/api/", cfg.SessionMiddleware(CSRFMiddleware(cfg.PublicOrigin)(protected)))

	if cfg.Static != nil {
		mux.Handle("/", cfg.Static)
	}
	return mux
}
