package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockIdP is a minimal OIDC provider that signs real ID Tokens with an RSA
// key and serves the matching JWKS.
type mockIdP struct {
	srv      *httptest.Server
	key      *rsa.PrivateKey
	kid      string
	tokenHit bool
	// tokenFunc produces the id_token returned by /token.
	tokenFunc func(t *testing.T) string
	// signWith overrides the signing key to simulate a foreign IdP.
	signWith *rsa.PrivateKey
	// issuerSuffix is appended to the issuer published by the discovery
	// document, emulating IdPs that advertise a trailing slash.
	issuerSuffix string
	// paths records every request path as received, before any redirect.
	pathsMu sync.Mutex
	paths   []string
}

func (m *mockIdP) recordPath(p string) {
	m.pathsMu.Lock()
	defer m.pathsMu.Unlock()
	m.paths = append(m.paths, p)
}

func (m *mockIdP) recordedPaths() []string {
	m.pathsMu.Lock()
	defer m.pathsMu.Unlock()
	return slices.Clone(m.paths)
}

func newMockIdP(t *testing.T) *mockIdP {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	m := &mockIdP{key: key, kid: "test-key-1"}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                base + m.issuerSuffix,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"jwks_uri":                              base + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"kid": m.kid,
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(m.key.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(m.key.E)).Bytes()),
			}},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		m.tokenHit = true
		if r.FormValue("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if m.tokenFunc == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id_token": m.tokenFunc(t)})
	})

	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.recordPath(r.URL.Path)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockIdP) issuer() string { return m.srv.URL }

// idToken signs a token. The nonce must be set by the caller via claimsFor.
func (m *mockIdP) idToken(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	signingKey := m.key
	if m.signWith != nil {
		signingKey = m.signWith
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = m.kid
	signed, err := tok.SignedString(signingKey)
	require.NoError(t, err)
	return signed
}

func newOIDCFor(idp *mockIdP) *OIDCClient {
	return &OIDCClient{
		Issuer:       idp.issuer(),
		ClientID:     "weirgate",
		ClientSecret: "secret",
		RedirectURL:  "https://gateway.example.com/api/auth/callback",
		Scopes:       []string{"openid", "email"},
		HTTP:         http.DefaultClient,
		States:       NewMemoryStateStore(),
	}
}

func TestOIDC_BeginLoginBuildsPKCEURL(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	raw, err := c.BeginLogin(context.Background())
	require.NoError(t, err)

	u, err := url.Parse(raw)
	require.NoError(t, err)
	q := u.Query()

	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "weirgate", q.Get("client_id"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.NotEmpty(t, q.Get("state"))
	assert.NotEmpty(t, q.Get("nonce"))
	assert.NotEmpty(t, q.Get("code_challenge"))
	assert.Equal(t, "openid email", q.Get("scope"))
}

func TestOIDC_CompleteLoginVerifiesSignature(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)
	ctx := context.Background()

	raw, err := c.BeginLogin(ctx)
	require.NoError(t, err)
	u, _ := url.Parse(raw)
	state := u.Query().Get("state")

	stored, err := c.States.Take(ctx, state)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NoError(t, c.States.Put(ctx, state, stored, time.Minute))

	// The IdP signs with the nonce it received at /login.
	idp.tokenFunc = func(t *testing.T) string {
		return idp.idToken(t, jwt.MapClaims{
			"iss":            idp.issuer(),
			"sub":            "user-1",
			"aud":            "weirgate",
			"exp":            time.Now().Add(10 * time.Minute).Unix(),
			"iat":            time.Now().Unix(),
			"nonce":          stored.Nonce,
			"email":          "Alice@Example.com",
			"email_verified": true,
			"name":           "Alice",
		})
	}

	identity, err := c.CompleteLogin(ctx, "code-123", state)
	require.NoError(t, err)
	assert.True(t, idp.tokenHit)
	assert.Equal(t, "user-1", identity.Subject)
	assert.Equal(t, "alice@example.com", identity.Email)
	assert.Equal(t, "Alice", identity.Name)
	assert.True(t, identity.EmailVerified)
}

// IdPs may publish an issuer with a trailing slash. The configured value has to
// reach the verifier unchanged or every callback fails issuer validation, and
// discovery must not double the slash when composing the well-known URL.
func TestOIDC_CompleteLoginWithTrailingSlashIssuer(t *testing.T) {
	idp := newMockIdP(t)
	idp.issuerSuffix = "/"
	c := newOIDCFor(idp)
	c.Issuer = idp.issuer() + "/"
	ctx := context.Background()

	raw, err := c.BeginLogin(ctx)
	require.NoError(t, err)
	u, _ := url.Parse(raw)
	state := u.Query().Get("state")

	stored, err := c.States.Take(ctx, state)
	require.NoError(t, err)
	require.NoError(t, c.States.Put(ctx, state, stored, time.Minute))

	idp.tokenFunc = func(t *testing.T) string {
		return idp.idToken(t, jwt.MapClaims{
			"iss":            c.Issuer,
			"sub":            "user-1",
			"aud":            "weirgate",
			"exp":            time.Now().Add(10 * time.Minute).Unix(),
			"iat":            time.Now().Unix(),
			"nonce":          stored.Nonce,
			"email":          "alice@example.com",
			"email_verified": true,
		})
	}

	identity, err := c.CompleteLogin(ctx, "code-123", state)
	require.NoError(t, err)
	assert.Equal(t, "user-1", identity.Subject)
	assert.Equal(t, c.Issuer, identity.Issuer)

	paths := idp.recordedPaths()
	assert.Contains(t, paths, "/.well-known/openid-configuration")
	for _, p := range paths {
		assert.NotContains(t, p, "//", "request path %q was built from a doubled slash", p)
	}
}

func TestOIDC_CompleteLoginRejectsTokenFromForeignKey(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)
	ctx := context.Background()

	foreignKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	raw, err := c.BeginLogin(ctx)
	require.NoError(t, err)
	u, _ := url.Parse(raw)
	state := u.Query().Get("state")

	stored, err := c.States.Take(ctx, state)
	require.NoError(t, err)
	require.NoError(t, c.States.Put(ctx, state, stored, time.Minute))

	idp.signWith = foreignKey
	idp.tokenFunc = func(t *testing.T) string {
		return idp.idToken(t, jwt.MapClaims{
			"iss": idp.issuer(), "sub": "attacker", "aud": "weirgate",
			"exp": time.Now().Add(time.Hour).Unix(), "nonce": stored.Nonce,
		})
	}

	_, err = c.CompleteLogin(ctx, "code-123", state)
	require.Error(t, err, "a token signed by an unknown key must be rejected")
}

func TestOIDC_RejectsForeignSignature(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	foreignKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	claims := jwt.MapClaims{
		"iss":   idp.issuer(),
		"sub":   "attacker",
		"aud":   "weirgate",
		"exp":   time.Now().Add(time.Hour).Unix(),
		"iat":   time.Now().Unix(),
		"nonce": "n",
		"email": "attacker@example.com",
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = idp.kid
	signed, err := tok.SignedString(foreignKey)
	require.NoError(t, err)

	_, err = c.verifyIDToken(context.Background(), signed, "n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "verify id_token")
}

func TestOIDC_RejectsUnsignedToken(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	claims := jwt.MapClaims{
		"iss": idp.issuer(), "sub": "u", "aud": "weirgate",
		"exp": time.Now().Add(time.Hour).Unix(), "nonce": "n",
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	signed, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)

	_, err = c.verifyIDToken(context.Background(), signed, "n")
	require.Error(t, err, "alg=none must never be accepted")
}

func TestOIDC_RejectsWrongAudience(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	claims := jwt.MapClaims{
		"iss": idp.issuer(), "sub": "u", "aud": "other-client",
		"exp": time.Now().Add(time.Hour).Unix(), "nonce": "n",
	}
	_, err := c.verifyIDToken(context.Background(), idp.idToken(t, claims), "n")
	require.Error(t, err)
}

func TestOIDC_RejectsExpiredToken(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	claims := jwt.MapClaims{
		"iss": idp.issuer(), "sub": "u", "aud": "weirgate",
		"exp": time.Now().Add(-2 * time.Minute).Unix(), "nonce": "n",
	}
	_, err := c.verifyIDToken(context.Background(), idp.idToken(t, claims), "n")
	require.Error(t, err)
}

func TestOIDC_RejectsNonceMismatch(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	claims := jwt.MapClaims{
		"iss": idp.issuer(), "sub": "u", "aud": "weirgate",
		"exp": time.Now().Add(time.Hour).Unix(), "nonce": "wrong",
	}
	_, err := c.verifyIDToken(context.Background(), idp.idToken(t, claims), "expected")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nonce")
}

func TestOIDC_RejectsMalformedToken(t *testing.T) {
	idp := newMockIdP(t)
	c := newOIDCFor(idp)

	_, err := c.verifyIDToken(context.Background(), "not-a-jwt", "n")
	require.Error(t, err)
}

func TestOIDC_RejectsUnknownState(t *testing.T) {
	c := newOIDCFor(newMockIdP(t))
	_, err := c.CompleteLogin(context.Background(), "code", "unknown-state")
	require.Error(t, err)
}

func TestOIDC_RedirectAfterLogin(t *testing.T) {
	c := &OIDCClient{}

	assert.Equal(t, "/channels", c.RedirectAfterLogin("/channels"))
	assert.Equal(t, "/", c.RedirectAfterLogin(""))
	assert.Equal(t, "/", c.RedirectAfterLogin("https://evil.example.com"))
	assert.Equal(t, "/", c.RedirectAfterLogin("//evil.example.com"))
	// Backslash and control characters would normalise to an off-site URL or
	// smuggle a header split, so they are rejected too.
	assert.Equal(t, "/", c.RedirectAfterLogin(`/\evil.example.com`))
	assert.Equal(t, "/", c.RedirectAfterLogin(`/\/evil.example.com`))
	assert.Equal(t, "/", c.RedirectAfterLogin("/\t/evil.example.com"))
}

func TestMemoryStateStore_OneTimeUse(t *testing.T) {
	store := NewMemoryStateStore()
	require.NoError(t, store.Put(context.Background(), "s", &LoginState{Nonce: "n"}, time.Minute))

	got, err := store.Take(context.Background(), "s")
	require.NoError(t, err)
	require.NotNil(t, got)

	got, err = store.Take(context.Background(), "s")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestMemoryStateStore_Expires(t *testing.T) {
	start := time.Now()
	store := NewMemoryStateStore()
	store.now = func() time.Time { return start }

	require.NoError(t, store.Put(context.Background(), "s", &LoginState{Nonce: "n"}, time.Minute))

	// Advance past the TTL before reading.
	store.now = func() time.Time { return start.Add(2 * time.Minute) }

	got, err := store.Take(context.Background(), "s")
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestPKCEChallengeMatchesVerifier(t *testing.T) {
	verifier := "abc123"
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	assert.Equal(t, want, pkceChallenge(verifier))
	assert.False(t, strings.Contains(want, "="))
}
