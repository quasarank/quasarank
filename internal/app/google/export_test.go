package google

import (
	"context"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// LenForTest reports how many pending states the store holds.
func (s *StateStore) LenForTest() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// TokenForTest mirrors the decoded token-endpoint response.
type TokenForTest struct {
	AccessToken  string
	RefreshToken string
	Scope        string
	ExpiresIn    int64
}

// OAuthClientForTest exposes the unexported OAuth endpoint client to the external tests.
type OAuthClientForTest struct{ c *oauthClient }

// NewOAuthClientForTest builds the OAuth endpoint client the service uses.
func NewOAuthClientForTest(endpoints ClientOptions, httpc *netguard.Client, oauth config.GoogleOAuthConfig) OAuthClientForTest {
	return OAuthClientForTest{c: newOAuthClient(endpoints, httpc, oauth)}
}

func tokenForTest(t tokenResponse) TokenForTest {
	return TokenForTest{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken, Scope: t.Scope, ExpiresIn: t.ExpiresIn}
}

// Exchange runs the authorization-code exchange.
func (o OAuthClientForTest) Exchange(ctx context.Context, code, verifier, redirectURI string) (TokenForTest, error) {
	t, err := o.c.exchangeCode(ctx, code, verifier, redirectURI)
	return tokenForTest(t), err
}

// Refresh runs the refresh-token grant.
func (o OAuthClientForTest) Refresh(ctx context.Context, refreshToken string) (TokenForTest, error) {
	t, err := o.c.refreshAccessToken(ctx, refreshToken)
	return tokenForTest(t), err
}

// Userinfo fetches the account identity.
func (o OAuthClientForTest) Userinfo(ctx context.Context, accessToken string) (string, string, error) {
	u, err := o.c.fetchUserinfo(ctx, accessToken)
	return u.Sub, u.Email, err
}

// Revoke revokes a token.
func (o OAuthClientForTest) Revoke(ctx context.Context, token string) error {
	return o.c.revokeToken(ctx, token)
}
