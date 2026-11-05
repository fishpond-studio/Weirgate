package httpapi

import (
	"context"
	"fmt"

	"github.com/coreos/go-oidc/v3/oidc"
)

// goOIDCProvider adapts go-oidc to the VerifierProvider interface.
//
// go-oidc fetches the discovery document and JWKS lazily and refreshes keys
// when it encounters an unknown key ID, which is what we want for IdP key
// rotation.
type goOIDCProvider struct {
	verifier *oidc.IDTokenVerifier
}

// newOIDCProvider builds a provider for the given issuer and client.
func newOIDCProvider(ctx context.Context, issuer, clientID string) (VerifierProvider, error) {
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: clientID})
	return &goOIDCProvider{verifier: verifier}, nil
}

// Verify checks the signature and the standard iss/aud/exp claims.
func (p *goOIDCProvider) Verify(ctx context.Context, rawIDToken string) (*VerifiedToken, error) {
	token, err := p.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, err
	}
	return &VerifiedToken{
		Subject: token.Subject,
		Claims:  token.Claims,
	}, nil
}
