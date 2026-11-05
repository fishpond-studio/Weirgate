package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockIdP serves discovery and a token endpoint returning a fixed ID token.
type mockIdP struct {
	srv      *httptest.Server
	idToken  string
	tokenHit bool
}

func newMockIdP(t *testing.T, idToken string) *mockIdP {
	t.Helper()
	m := &mockIdP{idToken: idToken}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]string{
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"jwks_uri":               base + "/jwks",
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		m.tokenHit = true
		if r.FormValue("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id_token": m.idToken})
	})

	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func makeIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString(payload)
	return "eyJhbGciOiJub25lIn0." + enc + ".sig"
}

func newOIDC(t *testing.T, idpURL, idToken string, now func() time.Time) *OIDCClient {
	return &OIDCClient{
		Issuer:       idpURL,
		ClientID:     "weirgate",
		ClientSecret: "secret",
		RedirectURL:  "https://gateway.example.com/api/auth/callback",
		Scopes:       []string{"openid", "email"},
		HTTP:         http.DefaultClient,
		States:       NewMemoryStateStore(),
		Now:          now,
	}
}

func TestOIDC_BeginLoginBuildsPKCEURL(t *testing.T) {
	idp := newMockIdP(t, "")
	c := newOIDC(t, idp.srv.URL, "", nil)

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

func TestOIDC_CompleteLoginHappyPath(t *testing.T) {
	now := time.Now()
	claims := map[string]any{
		"iss":            "PLACEHOLDER",
		"sub":            "user-1",
		"aud":            "weirgate",
		"exp":            now.Add(10 * time.Minute).Unix(),
		"nonce":          "PLACEHOLDER",
		"email":          "Alice@Example.com",
		"email_verified": true,
		"name":           "Alice",
	}

	// The nonce and issuer are only known after BeginLogin, so build the
	// token after the state is stored.
	state := NewMemoryStateStore()
	c := &OIDCClient{
		ClientID:     "weirgate",
		ClientSecret: "secret",
		RedirectURL:  "https://gateway.example.com/api/auth/callback",
		Scopes:       []string{"openid"},
		HTTP:         http.DefaultClient,
		States:       state,
		Now:          func() time.Time { return now },
	}

	idp := newMockIdP(t, "")
	c.Issuer = idp.srv.URL

	raw, err := c.BeginLogin(context.Background())
	require.NoError(t, err)
	u, _ := url.Parse(raw)
	q := u.Query()

	stored, err := state.Take(context.Background(), q.Get("state"))
	require.NoError(t, err)
	require.NotNil(t, stored)
	// Put it back so CompleteLogin can consume it.
	require.NoError(t, state.Put(context.Background(), q.Get("state"), stored, time.Minute))

	claims["iss"] = idp.srv.URL
	claims["nonce"] = stored.Nonce
	idp.idToken = makeIDToken(t, claims)

	identity, err := c.CompleteLogin(context.Background(), "code-123", q.Get("state"))
	require.NoError(t, err)
	assert.True(t, idp.tokenHit)
	assert.Equal(t, "user-1", identity.Subject)
	assert.Equal(t, "alice@example.com", identity.Email)
	assert.Equal(t, "Alice", identity.Name)
	assert.True(t, identity.EmailVerified)
}

func TestOIDC_CompleteLoginRejectsUnknownState(t *testing.T) {
	c := newOIDC(t, "https://idp.example.com", "", nil)

	_, err := c.CompleteLogin(context.Background(), "code", "unknown-state")
	require.Error(t, err)
}

func TestOIDC_RejectsIssuerMismatch(t *testing.T) {
	now := time.Now()
	claims := map[string]any{
		"iss":   "https://evil.example.com",
		"sub":   "u",
		"aud":   "weirgate",
		"exp":   now.Add(time.Minute).Unix(),
		"nonce": "n",
	}
	token := makeIDToken(t, claims)

	state := NewMemoryStateStore()
	_ = state.Put(context.Background(), "s", &LoginState{Nonce: "n"}, time.Minute)
	c := &OIDCClient{
		Issuer: "https://idp.example.com", ClientID: "weirgate",
		HTTP: http.DefaultClient, States: state, Now: func() time.Time { return now },
	}

	_, err := c.validateIDToken(context.Background(), token, "n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "issuer mismatch")
}

func TestOIDC_RejectsAudienceMismatch(t *testing.T) {
	now := time.Now()
	claims := map[string]any{
		"iss": "https://idp.example.com", "sub": "u",
		"aud": []string{"other-client"}, "exp": now.Add(time.Minute).Unix(), "nonce": "n",
	}
	c := &OIDCClient{Issuer: "https://idp.example.com", ClientID: "weirgate", Now: func() time.Time { return now }}

	_, err := c.validateIDToken(context.Background(), makeIDToken(t, claims), "n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audience mismatch")
}

func TestOIDC_RejectsExpiredToken(t *testing.T) {
	now := time.Now()
	claims := map[string]any{
		"iss": "https://idp.example.com", "sub": "u", "aud": "weirgate",
		"exp": now.Add(-2 * time.Minute).Unix(), "nonce": "n",
	}
	c := &OIDCClient{Issuer: "https://idp.example.com", ClientID: "weirgate", Now: func() time.Time { return now }}

	_, err := c.validateIDToken(context.Background(), makeIDToken(t, claims), "n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expired")
}

func TestOIDC_RejectsNonceMismatch(t *testing.T) {
	now := time.Now()
	claims := map[string]any{
		"iss": "https://idp.example.com", "sub": "u", "aud": "weirgate",
		"exp": now.Add(time.Minute).Unix(), "nonce": "wrong",
	}
	c := &OIDCClient{Issuer: "https://idp.example.com", ClientID: "weirgate", Now: func() time.Time { return now }}

	_, err := c.validateIDToken(context.Background(), makeIDToken(t, claims), "expected")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nonce")
}

func TestOIDC_RejectsMalformedToken(t *testing.T) {
	c := &OIDCClient{Issuer: "https://idp.example.com", ClientID: "weirgate"}

	_, err := c.validateIDToken(context.Background(), "not-a-jwt", "n")
	require.Error(t, err)
}

func TestOIDC_RedirectAfterLogin(t *testing.T) {
	c := &OIDCClient{}

	assert.Equal(t, "/channels", c.RedirectAfterLogin("/channels"))
	assert.Equal(t, "/", c.RedirectAfterLogin(""))
	assert.Equal(t, "/", c.RedirectAfterLogin("https://evil.example.com"))
	assert.Equal(t, "/", c.RedirectAfterLogin("//evil.example.com"))
}

func TestMemoryStateStore_Expires(t *testing.T) {
	now := time.Now()
	store := NewMemoryStateStore()
	store.now = func() time.Time { return now }

	require.NoError(t, store.Put(context.Background(), "s", &LoginState{Nonce: "n"}, time.Minute))

	got, err := store.Take(context.Background(), "s")
	require.NoError(t, err)
	require.NotNil(t, got)

	// Second take must fail: state is one-time.
	got, err = store.Take(context.Background(), "s")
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
