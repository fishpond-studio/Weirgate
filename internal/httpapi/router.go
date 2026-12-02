package httpapi

import (
	"net/http"
)

// RouterConfig bundles everything needed to build the HTTP handler.
type RouterConfig struct {
	Health  *HealthHandler
	Auth    *AuthHandler
	AI      *AIHandler
	Channel *ChannelHandler
	Rule    *RuleHandler
	Usage   *UsageHandler
	Token   *TokenHandler
	User    *UserHandler
	Setting *SettingsHandler
	Notify  *NotifySettingsHandler
	Audit   *AuditHandler
	// Sessions authenticates /api/* requests.
	SessionMiddleware func(http.Handler) http.Handler
	// Tokens authenticates /v1/* requests.
	TokenMiddleware func(http.Handler) http.Handler
	// Rate limits. Any may be nil to disable that scope.
	TokenRateLimit   func(http.Handler) http.Handler
	SessionRateLimit func(http.Handler) http.Handler
	LoginRateLimit   func(http.Handler) http.Handler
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

	// Login and callback are public but IP rate limited.
	public := http.NewServeMux()
	cfg.Auth.RegisterPublicRoutes(public)
	loginHandler := http.Handler(public)
	if cfg.LoginRateLimit != nil {
		loginHandler = cfg.LoginRateLimit(public)
	}
	// Register the two public paths individually so they do not shadow
	// other /api/auth/* routes handled by the session-protected mux.
	mux.Handle("/api/auth/login", loginHandler)
	mux.Handle("/api/auth/callback", loginHandler)

	// /v1/* requires a Bearer token, then a per-token rate limit.
	v1 := http.NewServeMux()
	cfg.AI.RegisterRoutes(v1)
	var v1Handler http.Handler = v1
	if cfg.TokenRateLimit != nil {
		v1Handler = cfg.TokenRateLimit(v1Handler)
	}
	mux.Handle("/v1/", cfg.TokenMiddleware(v1Handler))

	// /api/* requires a session and CSRF; the rest is per-session rate limited.
	protected := http.NewServeMux()
	cfg.Auth.RegisterProtectedRoutes(protected)
	if cfg.Channel != nil {
		cfg.Channel.RegisterRoutes(protected)
	}
	if cfg.Rule != nil {
		cfg.Rule.RegisterRoutes(protected)
	}
	if cfg.Usage != nil {
		cfg.Usage.RegisterRoutes(protected)
	}
	if cfg.Token != nil {
		cfg.Token.RegisterRoutes(protected)
	}
	if cfg.User != nil {
		cfg.User.RegisterRoutes(protected)
	}
	if cfg.Setting != nil {
		cfg.Setting.RegisterRoutes(protected)
	}
	if cfg.Notify != nil {
		cfg.Notify.RegisterRoutes(protected)
	}
	if cfg.Audit != nil {
		cfg.Audit.RegisterRoutes(protected)
	}
	var apiHandler http.Handler = protected
	if cfg.SessionRateLimit != nil {
		apiHandler = cfg.SessionRateLimit(apiHandler)
	}
	apiHandler = CSRFMiddleware(cfg.PublicOrigin)(apiHandler)
	mux.Handle("/api/", cfg.SessionMiddleware(apiHandler))

	if cfg.Static != nil {
		mux.Handle("/", cfg.Static)
	}
	return mux
}
