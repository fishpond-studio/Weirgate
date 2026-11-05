package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OIDCClient performs the authorization-code + PKCE flow against a single
// configured identity provider.
type OIDCClient struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       []string
	// SecureCookies controls the Secure flag on session cookies.
	SecureCookies bool

	HTTP   *http.Client
	States StateStore
	Now    func() time.Time

	mu        sync.RWMutex
	discovery *discoveryDoc
	fetchedAt time.Time
}

// StateStore holds short-lived login state between /login and /callback.
type StateStore interface {
	Put(ctx context.Context, state string, st *LoginState, ttl time.Duration) error
	Take(ctx context.Context, state string) (*LoginState, error)
}
// LoginState is what must survive the round trip to the IdP.
type LoginState struct {
	Verifier string
	Nonce    string
	Redirect string
}

type discoveryDoc struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

// idTokenClaims is the subset of ID Token claims Weirgate reads.
type idTokenClaims struct {
	Issuer        string      `json:"iss"`
	Subject       string      `json:"sub"`
	Audience      audience    `json:"aud"`
	Expiry        int64       `json:"exp"`
	IssuedAt      int64       `json:"iat"`
	Nonce         string      `json:"nonce"`
	Email         string      `json:"email"`
	EmailVerified bool        `json:"email_verified"`
	Name          string      `json:"name"`
	PreferredName string      `json:"preferred_username"`
}

// audience decodes either a string or an array of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*a = []string{s}
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	*a = list
	return nil
}

// BeginLogin returns the IdP authorization URL to redirect the browser to.
func (c *OIDCClient) BeginLogin(ctx context.Context) (string, error) {
	doc, err := c.discover(ctx)
	if err != nil {
		return "", err
	}

	state, err := randomURLSafe(32)
	if err != nil {
		return "", err
	}
	verifier, err := randomURLSafe(48)
	if err != nil {
		return "", err
	}
	nonce, err := randomURLSafe(32)
	if err != nil {
		return "", err
	}

	if err := c.States.Put(ctx, state, &LoginState{Verifier: verifier, Nonce: nonce}, 10*time.Minute); err != nil {
		return "", fmt.Errorf("store login state: %w", err)
	}

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.ClientID)
	q.Set("redirect_uri", c.RedirectURL)
	q.Set("scope", strings.Join(c.Scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", pkceChallenge(verifier))
	q.Set("code_challenge_method", "S256")

	sep := "?"
	if strings.Contains(doc.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return doc.AuthorizationEndpoint + sep + q.Encode(), nil
}

// CompleteLogin exchanges the code and validates the ID Token.
func (c *OIDCClient) CompleteLogin(ctx context.Context, code, state string) (OIDCIdentity, error) {
	st, err := c.States.Take(ctx, state)
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("consume login state: %w", err)
	}
	if st == nil {
		return OIDCIdentity{}, errors.New("unknown or expired login state")
	}

	doc, err := c.discover(ctx)
	if err != nil {
		return OIDCIdentity{}, err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.RedirectURL)
	form.Set("client_id", c.ClientID)
	form.Set("client_secret", c.ClientSecret)
	form.Set("code_verifier", st.Verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return OIDCIdentity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return OIDCIdentity{}, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return OIDCIdentity{}, fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}

	var tr struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return OIDCIdentity{}, fmt.Errorf("decode token response: %w", err)
	}
	if tr.IDToken == "" {
		return OIDCIdentity{}, errors.New("token response missing id_token")
	}

	claims, err := c.validateIDToken(ctx, tr.IDToken, st.Nonce)
	if err != nil {
		return OIDCIdentity{}, err
	}

	name := claims.Name
	if name == "" {
		name = claims.PreferredName
	}
	if name == "" {
		name = claims.Email
	}

	return OIDCIdentity{
		Issuer:        claims.Issuer,
		Subject:       claims.Subject,
		Email:         strings.ToLower(claims.Email),
		EmailVerified: claims.EmailVerified,
		Name:          name,
	}, nil
}

// RedirectAfterLogin only allows same-site relative paths.
func (c *OIDCClient) RedirectAfterLogin(redirect string) string {
	if redirect == "" || !strings.HasPrefix(redirect, "/") || strings.HasPrefix(redirect, "//") {
		return "/"
	}
	return redirect
}

// httpClient returns the client used for discovery and token exchange.
func (c *OIDCClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (c *OIDCClient) discover(ctx context.Context) (*discoveryDoc, error) {
	c.mu.RLock()
	doc := c.discovery
	c.mu.RUnlock()
	if doc != nil {
		return doc, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc discovery returned %d", resp.StatusCode)
	}

	var parsed discoveryDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode discovery: %w", err)
	}
	if parsed.AuthorizationEndpoint == "" || parsed.TokenEndpoint == "" {
		return nil, errors.New("discovery document missing endpoints")
	}

	c.mu.Lock()
	c.discovery = &parsed
	c.fetchedAt = c.now()
	c.mu.Unlock()
	return &parsed, nil
}

func (c *OIDCClient) validateIDToken(ctx context.Context, raw, nonce string) (*idTokenClaims, error) {
	// TODO(M1): verify the signature against the IdP JWKS before decoding.
	// Until then the claims are decoded but treated as untrusted input; this
	// must not ship.
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed id_token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("decode id_token payload: %w", err)
	}

	var claims idTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("decode id_token claims: %w", err)
	}

	if claims.Issuer != c.Issuer {
		return nil, fmt.Errorf("id_token issuer mismatch: %q", claims.Issuer)
	}
	if !containsString(claims.Audience, c.ClientID) {
		return nil, errors.New("id_token audience mismatch")
	}
	if claims.Expiry != 0 && c.now().After(time.Unix(claims.Expiry, 0).Add(60*time.Second)) {
		return nil, errors.New("id_token expired")
	}
	if claims.Nonce != nonce {
		return nil, errors.New("id_token nonce mismatch")
	}
	return &claims, nil
}

func (c *OIDCClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
