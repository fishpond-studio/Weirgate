package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func baseEnv() map[string]string {
	return map[string]string{
		"WEIRGATE_PUBLIC_BASE_URL":       "https://gateway.example.com",
		"WEIRGATE_DB_DSN":                "postgres://user:pass@localhost:5432/weirgate",
		"WEIRGATE_REDIS_ADDR":            "localhost:6379",
		"WEIRGATE_ENCRYPTION_KEY":        validKey,
		"WEIRGATE_SESSION_SECRET":        validKey,
		"WEIRGATE_OIDC_ISSUER_URL":       "https://auth.example.com",
		"WEIRGATE_OIDC_CLIENT_ID":        "weirgate",
		"WEIRGATE_OIDC_CLIENT_SECRET":    "secret",
		"WEIRGATE_OIDC_REDIRECT_URL":     "https://gateway.example.com/api/auth/callback",
		"WEIRGATE_BOOTSTRAP_ADMIN_EMAIL": "admin@example.com",
	}
}

func envGetter(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadEnv_Defaults(t *testing.T) {
	e, err := loadEnv(envGetter(baseEnv()))
	require.NoError(t, err)

	assert.Equal(t, ":8080", e.HTTPAddr)
	assert.Equal(t, "info", e.LogLevel)
	assert.Equal(t, "json", e.LogFormat)
	assert.False(t, e.TrustProxy)
	assert.Equal(t, []string{"openid", "profile", "email"}, e.OIDCScopes)
	assert.Len(t, e.EncryptionKey, 32)
	assert.Len(t, e.SessionSecret, 32)
	assert.Equal(t, "admin@example.com", e.BootstrapAdminEmail)
	assert.Equal(t, 0, e.RedisDB)
	assert.Empty(t, e.MetricsToken)
}

func TestLoadEnv_MetricsToken(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_METRICS_TOKEN"] = "  secret-token  "
	e, err := loadEnv(envGetter(m))
	require.NoError(t, err)
	assert.Equal(t, "secret-token", e.MetricsToken)
}

func TestLoadEnv_RedisDB(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_REDIS_DB"] = "3"

	e, err := loadEnv(envGetter(m))
	require.NoError(t, err)
	assert.Equal(t, 3, e.RedisDB)
}

func TestLoadEnv_RedisDBInvalid(t *testing.T) {
	for _, v := range []string{"abc", "-1", "2.5"} {
		t.Run(v, func(t *testing.T) {
			m := baseEnv()
			m["WEIRGATE_REDIS_DB"] = v

			_, err := loadEnv(envGetter(m))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "WEIRGATE_REDIS_DB")
		})
	}
}

func TestLoadEnv_TrimsTrailingSlash(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_PUBLIC_BASE_URL"] = "https://gateway.example.com/"

	e, err := loadEnv(envGetter(m))
	require.NoError(t, err)
	assert.Equal(t, "https://gateway.example.com", e.PublicBaseURL)
}

// The issuer is compared byte for byte against the discovery document by
// go-oidc, so a path-based issuer must survive loading unchanged.
func TestLoadEnv_KeepsIssuerVerbatim(t *testing.T) {
	for _, issuer := range []string{
		"https://auth.example.com",
		"https://auth.example.com/application/o/gateway/",
	} {
		t.Run(issuer, func(t *testing.T) {
			m := baseEnv()
			m["WEIRGATE_OIDC_ISSUER_URL"] = "  " + issuer + "  "

			e, err := loadEnv(envGetter(m))
			require.NoError(t, err)
			assert.Equal(t, issuer, e.OIDCIssuerURL)
		})
	}
}

func TestLoadEnv_MissingRequired(t *testing.T) {
	tests := []struct {
		name   string
		unset  string
		expect string
	}{
		{"db dsn", "WEIRGATE_DB_DSN", "WEIRGATE_DB_DSN"},
		{"redis addr", "WEIRGATE_REDIS_ADDR", "WEIRGATE_REDIS_ADDR"},
		{"public base url", "WEIRGATE_PUBLIC_BASE_URL", "WEIRGATE_PUBLIC_BASE_URL"},
		{"oidc client id", "WEIRGATE_OIDC_CLIENT_ID", "WEIRGATE_OIDC_CLIENT_ID"},
		{"bootstrap admin", "WEIRGATE_BOOTSTRAP_ADMIN_EMAIL", "WEIRGATE_BOOTSTRAP_ADMIN_EMAIL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := baseEnv()
			delete(m, tt.unset)

			_, err := loadEnv(envGetter(m))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expect)
		})
	}
}

func TestLoadEnv_InvalidKeys(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_ENCRYPTION_KEY"] = "abc"

	_, err := loadEnv(envGetter(m))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "WEIRGATE_ENCRYPTION_KEY")
}

func TestLoadEnv_SessionSecretInvalid(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_SESSION_SECRET"] = strings.Repeat("zz", 32)

	_, err := loadEnv(envGetter(m))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "WEIRGATE_SESSION_SECRET")
}

func TestLoadEnv_RedirectOriginMismatch(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_OIDC_REDIRECT_URL"] = "https://evil.example.com/api/auth/callback"

	_, err := loadEnv(envGetter(m))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "origin must match")
}

func TestLoadEnv_PublicURLRequiresHTTPS(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_PUBLIC_BASE_URL"] = "http://gateway.example.com"
	m["WEIRGATE_OIDC_REDIRECT_URL"] = "http://gateway.example.com/api/auth/callback"

	_, err := loadEnv(envGetter(m))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https")
}

func TestLoadEnv_AllowsLocalhostHTTP(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_PUBLIC_BASE_URL"] = "http://localhost:8080"
	m["WEIRGATE_OIDC_REDIRECT_URL"] = "http://localhost:8080/api/auth/callback"

	e, err := loadEnv(envGetter(m))
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:8080", e.PublicBaseURL)
}

func TestLoadEnv_InvalidBootstrapEmail(t *testing.T) {
	for _, email := range []string{"not-an-email", "@example.com", "a@b"} {
		t.Run(email, func(t *testing.T) {
			m := baseEnv()
			m["WEIRGATE_BOOTSTRAP_ADMIN_EMAIL"] = email

			_, err := loadEnv(envGetter(m))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "WEIRGATE_BOOTSTRAP_ADMIN_EMAIL")
		})
	}
}

func TestLoadEnv_InvalidLogSettings(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_LOG_LEVEL"] = "trace"
	_, err := loadEnv(envGetter(m))
	require.Error(t, err)

	m = baseEnv()
	m["WEIRGATE_LOG_FORMAT"] = "xml"
	_, err = loadEnv(envGetter(m))
	require.Error(t, err)
}

func TestLoadEnv_TrustProxy(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_TRUST_PROXY"] = "TRUE"

	e, err := loadEnv(envGetter(m))
	require.NoError(t, err)
	assert.True(t, e.TrustProxy)
}

func TestLoadEnv_CustomScopes(t *testing.T) {
	m := baseEnv()
	m["WEIRGATE_OIDC_SCOPES"] = "openid email"

	e, err := loadEnv(envGetter(m))
	require.NoError(t, err)
	assert.Equal(t, []string{"openid", "email"}, e.OIDCScopes)
}
