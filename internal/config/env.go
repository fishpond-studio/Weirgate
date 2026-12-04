// Package config loads immutable startup configuration from the environment
// and exposes it as a validated struct.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/cryptox"
)

// Env holds process-lifetime configuration read from environment variables.
// It is immutable after startup; runtime-tunable values live in the settings
// table instead.
type Env struct {
	HTTPAddr string
	// PublicBaseURL is the externally reachable root, used for OIDC redirects
	// and Origin checks.
	PublicBaseURL string
	TrustProxy    bool

	DBDSN     string
	RedisAddr string
	RedisPass string
	RedisDB   int

	EncryptionKey []byte
	SessionSecret []byte

	// OIDCIssuerURL is kept verbatim: go-oidc compares it byte for byte with
	// the issuer in the discovery document, so a trailing slash on a
	// path-based issuer must survive loading.
	OIDCIssuerURL    string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCRedirectURL  string
	OIDCScopes       []string

	BootstrapAdminEmail string

	LogLevel  string
	LogFormat string

	// DataDir holds local state such as usage fallback files.
	DataDir string

	// MetricsToken, when set, requires this bearer token on GET /metrics.
	// Empty leaves the endpoint open (the compose stack binds it to loopback).
	MetricsToken string
}

// LoadEnv reads and validates configuration from the process environment.
func LoadEnv() (*Env, error) {
	return loadEnv(os.Getenv)
}

func loadEnv(get func(string) string) (*Env, error) {
	e := &Env{
		HTTPAddr:            getOrDefault(get, "WEIRGATE_HTTP_ADDR", ":8080"),
		PublicBaseURL:       strings.TrimSuffix(strings.TrimSpace(get("WEIRGATE_PUBLIC_BASE_URL")), "/"),
		TrustProxy:          strings.EqualFold(get("WEIRGATE_TRUST_PROXY"), "true"),
		DBDSN:               get("WEIRGATE_DB_DSN"),
		RedisAddr:           get("WEIRGATE_REDIS_ADDR"),
		RedisPass:           get("WEIRGATE_REDIS_PASSWORD"),
		OIDCIssuerURL:       strings.TrimSpace(get("WEIRGATE_OIDC_ISSUER_URL")),
		OIDCClientID:        get("WEIRGATE_OIDC_CLIENT_ID"),
		OIDCClientSecret:    get("WEIRGATE_OIDC_CLIENT_SECRET"),
		OIDCRedirectURL:     get("WEIRGATE_OIDC_REDIRECT_URL"),
		BootstrapAdminEmail: strings.ToLower(strings.TrimSpace(get("WEIRGATE_BOOTSTRAP_ADMIN_EMAIL"))),
		LogLevel:            getOrDefault(get, "WEIRGATE_LOG_LEVEL", "info"),
		LogFormat:           getOrDefault(get, "WEIRGATE_LOG_FORMAT", "json"),
		DataDir:             getOrDefault(get, "WEIRGATE_DATA_DIR", "/var/lib/weirgate"),
		MetricsToken:        strings.TrimSpace(get("WEIRGATE_METRICS_TOKEN")),
	}

	var missing []string
	for _, item := range []struct{ name, value string }{
		{"WEIRGATE_PUBLIC_BASE_URL", e.PublicBaseURL},
		{"WEIRGATE_DB_DSN", e.DBDSN},
		{"WEIRGATE_REDIS_ADDR", e.RedisAddr},
		{"WEIRGATE_OIDC_ISSUER_URL", e.OIDCIssuerURL},
		{"WEIRGATE_OIDC_CLIENT_ID", e.OIDCClientID},
		{"WEIRGATE_OIDC_CLIENT_SECRET", e.OIDCClientSecret},
		{"WEIRGATE_OIDC_REDIRECT_URL", e.OIDCRedirectURL},
		{"WEIRGATE_BOOTSTRAP_ADMIN_EMAIL", e.BootstrapAdminEmail},
	} {
		if strings.TrimSpace(item.value) == "" {
			missing = append(missing, item.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required env vars: %s", strings.Join(missing, ", "))
	}

	// Documented in 09-configuration; the value feeds redisstore.Open.
	if raw := strings.TrimSpace(get("WEIRGATE_REDIS_DB")); raw != "" {
		db, err := strconv.Atoi(raw)
		if err != nil || db < 0 {
			return nil, fmt.Errorf("WEIRGATE_REDIS_DB must be a non-negative integer, got %q", raw)
		}
		e.RedisDB = db
	}

	var err error
	if e.EncryptionKey, err = requiredHexKey(get, "WEIRGATE_ENCRYPTION_KEY"); err != nil {
		return nil, err
	}
	if e.SessionSecret, err = requiredHexKey(get, "WEIRGATE_SESSION_SECRET"); err != nil {
		return nil, err
	}

	if err := e.validateURLs(); err != nil {
		return nil, err
	}
	if err := validateEmail(e.BootstrapAdminEmail); err != nil {
		return nil, fmt.Errorf("WEIRGATE_BOOTSTRAP_ADMIN_EMAIL: %w", err)
	}
	if err := validateLogSettings(e.LogLevel, e.LogFormat); err != nil {
		return nil, err
	}

	e.OIDCScopes = splitScopes(getOrDefault(get, "WEIRGATE_OIDC_SCOPES", "openid profile email"))
	return e, nil
}

func (e *Env) validateURLs() error {
	publicURL, err := url.Parse(e.PublicBaseURL)
	if err != nil {
		return fmt.Errorf("WEIRGATE_PUBLIC_BASE_URL: %w", err)
	}
	if publicURL.Scheme != "https" && !isLocalHost(publicURL) {
		return errors.New("WEIRGATE_PUBLIC_BASE_URL must use https (http is only allowed for localhost)")
	}

	redirectURL, err := url.Parse(e.OIDCRedirectURL)
	if err != nil {
		return fmt.Errorf("WEIRGATE_OIDC_REDIRECT_URL: %w", err)
	}
	if redirectURL.Scheme == "" || redirectURL.Host == "" {
		return errors.New("WEIRGATE_OIDC_REDIRECT_URL must be an absolute URL")
	}
	if !strings.EqualFold(redirectURL.Scheme+"://"+redirectURL.Host, publicURL.Scheme+"://"+publicURL.Host) {
		return errors.New("WEIRGATE_OIDC_REDIRECT_URL origin must match WEIRGATE_PUBLIC_BASE_URL")
	}

	issuerURL, err := url.Parse(e.OIDCIssuerURL)
	if err != nil {
		return fmt.Errorf("WEIRGATE_OIDC_ISSUER_URL: %w", err)
	}
	if issuerURL.Scheme != "https" && !isLocalHost(issuerURL) {
		return errors.New("WEIRGATE_OIDC_ISSUER_URL must use https")
	}
	return nil
}

func isLocalHost(u *url.URL) bool {
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

func validateEmail(s string) error {
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || strings.ContainsAny(s, " \t") {
		return errors.New("not a valid email address")
	}
	if !strings.Contains(s[at+1:], ".") {
		return errors.New("not a valid email address")
	}
	return nil
}

func validateLogSettings(level, format string) error {
	switch level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("WEIRGATE_LOG_LEVEL must be one of debug/info/warn/error, got %q", level)
	}
	switch format {
	case "json", "text":
	default:
		return fmt.Errorf("WEIRGATE_LOG_FORMAT must be json or text, got %q", format)
	}
	return nil
}

func requiredHexKey(get func(string) string, name string) ([]byte, error) {
	raw := strings.TrimSpace(get(name))
	if raw == "" {
		return nil, fmt.Errorf("missing required env vars: %s", name)
	}
	key, err := cryptox.ParseHexKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%s must be 64 hex characters (32 bytes): %w", name, err)
	}
	return key, nil
}

func splitScopes(s string) []string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return []string{"openid"}
	}
	return fields
}

func getOrDefault(get func(string) string, name, fallback string) string {
	if v := strings.TrimSpace(get(name)); v != "" {
		return v
	}
	return fallback
}

// SessionTTL returns the default lifetime for a browser session.
func (e *Env) SessionTTL() time.Duration { return 7 * 24 * time.Hour }
