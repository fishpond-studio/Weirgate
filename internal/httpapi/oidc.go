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

	"github.com/fishpond-studio/Weirgate/internal/auth"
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

	// ProviderFactory builds the verifier provider. Tests override it; the
	// default fetches discovery and JWKS from the issuer.
	ProviderFactory func(ctx context.Context, issuer, clientID string) (VerifierProvider, error)

	mu        sync.RWMutex
	discovery *discoveryDoc
	fetchedAt time.Time
	provider  VerifierProvider
}

// VerifierProvider verifies ID Token signatures against the IdP keys.
type VerifierProvider interface {
	// Verify checks the signature and standard claims (iss, aud, exp, iat).
	Verify(ctx context.Context, rawIDToken string) (*VerifiedToken, error)
}

// VerifiedToken is a token whose signature has been checked.
type VerifiedToken struct {
	Subject string
	// Claims gives access to provider-specific fields such as email.
	Claims func(dst any) error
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
//
// Signature, issuer, audience and expiry are validated by the provider
// verifier before these claims are trusted.
type idTokenClaims struct {
	Subject       string `json:"sub"`
	Nonce         string `json:"nonce"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	PreferredName string `json:"preferred_username"`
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
func (c *OIDCClient) CompleteLogin(ctx context.Context, code, state string) (auth.OIDCIdentity, error) {
	st, err := c.States.Take(ctx, state)
	if err != nil {
		return auth.OIDCIdentity{}, fmt.Errorf("consume login state: %w", err)
	}
	if st == nil {
		return auth.OIDCIdentity{}, errors.New("unknown or expired login state")
	}

	doc, err := c.discover(ctx)
	if err != nil {
		return auth.OIDCIdentity{}, err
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
		return auth.OIDCIdentity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return auth.OIDCIdentity{}, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return auth.OIDCIdentity{}, fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}

	var tr struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tr); err != nil {
		return auth.OIDCIdentity{}, fmt.Errorf("decode token response: %w", err)
	}
	if tr.IDToken == "" {
		return auth.OIDCIdentity{}, errors.New("token response missing id_token")
	}

	claims, err := c.verifyIDToken(ctx, tr.IDToken, st.Nonce)
	if err != nil {
		return auth.OIDCIdentity{}, err
	}

	name := claims.Name
	if name == "" {
		name = claims.PreferredName
	}
	if name == "" {
		name = claims.Email
	}

	return auth.OIDCIdentity{
		Issuer:        c.Issuer,
		Subject:       claims.Subject,
		Email:         strings.ToLower(claims.Email),
		EmailVerified: claims.EmailVerified,
		Name:          name,
	}, nil
}

// RedirectAfterLogin only allows same-site relative paths.
//
// A leading "//" or a backslash is rejected: browsers treat "\" as "/" in a
// URL path, so "/\evil.com" and "/\/evil.com" would normalise to
// "//evil.com" and redirect off-site. Control characters (which could smuggle
// a header split or further normalisation) are rejected for the same reason.
func (c *OIDCClient) RedirectAfterLogin(redirect string) string {
	if redirect == "" || redirect[0] != '/' {
		return "/"
	}
	if len(redirect) > 1 && redirect[1] == '/' {
		return "/"
	}
	for i := 0; i < len(redirect); i++ {
		ch := redirect[i]
		if ch == '\\' || ch < 0x20 || ch == 0x7f {
			return "/"
		}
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

	wellKnown := strings.TrimSuffix(c.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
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

// verifyIDToken checks the signature against the IdP JWKS, then the nonce.
//
// Signature, issuer, audience and expiry are handled by the provider verifier;
// nonce binding is not, so it is checked here against the value stored at
// BeginLogin.
func (c *OIDCClient) verifyIDToken(ctx context.Context, raw, nonce string) (*idTokenClaims, error) {
	provider, err := c.getProvider(ctx)
	if err != nil {
		return nil, err
	}

	verified, err := provider.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("verify id_token: %w", err)
	}

	var claims idTokenClaims
	if err := verified.Claims(&claims); err != nil {
		return nil, fmt.Errorf("decode id_token claims: %w", err)
	}
	if claims.Subject == "" {
		claims.Subject = verified.Subject
	}
	if claims.Nonce != nonce {
		return nil, errors.New("id_token nonce mismatch")
	}
	return &claims, nil
}

// getProvider lazily builds and caches the verifier provider.
func (c *OIDCClient) getProvider(ctx context.Context) (VerifierProvider, error) {
	c.mu.RLock()
	p := c.provider
	c.mu.RUnlock()
	if p != nil {
		return p, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.provider != nil {
		return c.provider, nil
	}

	factory := c.ProviderFactory
	if factory == nil {
		factory = newOIDCProvider
	}
	built, err := factory(ctx, c.Issuer, c.ClientID)
	if err != nil {
		return nil, fmt.Errorf("init oidc provider: %w", err)
	}
	c.provider = built
	return built, nil
}

func (c *OIDCClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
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
