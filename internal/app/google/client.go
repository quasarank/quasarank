package google

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// ClientOptions holds the Google OAuth endpoints and the per-request timeout. Tests
// point the URLs at loopback fakes; production uses DefaultClientOptions.
type ClientOptions struct {
	AuthURL     string
	TokenURL    string
	RevokeURL   string
	UserinfoURL string
	Timeout     time.Duration
}

// defaultOAuthTimeout bounds every token, userinfo and revoke round trip.
const defaultOAuthTimeout = 10 * time.Second

// DefaultClientOptions returns the Spec 3.2 Google production endpoints.
func DefaultClientOptions() ClientOptions {
	return ClientOptions{
		AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:    "https://oauth2.googleapis.com/token",
		RevokeURL:   "https://oauth2.googleapis.com/revoke",
		UserinfoURL: "https://openidconnect.googleapis.com/v1/userinfo",
		Timeout:     defaultOAuthTimeout,
	}
}

// withDefaults fills every empty field from DefaultClientOptions.
func (o ClientOptions) withDefaults() ClientOptions {
	d := DefaultClientOptions()
	if o.AuthURL == "" {
		o.AuthURL = d.AuthURL
	}
	if o.TokenURL == "" {
		o.TokenURL = d.TokenURL
	}
	if o.RevokeURL == "" {
		o.RevokeURL = d.RevokeURL
	}
	if o.UserinfoURL == "" {
		o.UserinfoURL = d.UserinfoURL
	}
	if o.Timeout <= 0 {
		o.Timeout = d.Timeout
	}
	return o
}

const formContentType = "application/x-www-form-urlencoded"

// tokenResponse is the decoded 2xx body of the token endpoint.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
}

// userinfo is the decoded OpenID Connect userinfo body.
type userinfo struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
}

// oauthClient calls the Google token, userinfo and revoke endpoints. It never logs
// and never puts a token, code or secret into an error message.
type oauthClient struct {
	endpoints ClientOptions
	http      *netguard.Client
	oauth     config.GoogleOAuthConfig
	now       func() time.Time
}

func newOAuthClient(endpoints ClientOptions, httpc *netguard.Client, oauth config.GoogleOAuthConfig) *oauthClient {
	return &oauthClient{endpoints: endpoints.withDefaults(), http: httpc, oauth: oauth, now: time.Now}
}

// exchangeCode redeems an authorization code with its PKCE verifier.
func (c *oauthClient) exchangeCode(ctx context.Context, code, verifier, redirectURI string) (tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
	return c.postToken(ctx, form)
}

// refreshAccessToken mints a new access token from a refresh token.
func (c *oauthClient) refreshAccessToken(ctx context.Context, refreshToken string) (tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	return c.postToken(ctx, form)
}

// postToken adds the client credentials, POSTs the form to the token endpoint and
// classifies failures with ResourceOAuthToken, so every 400 or 401 becomes
// ErrRequiresReconnect (invalid_grant) and timeouts or 5xx become ErrTransientUpstream.
func (c *oauthClient) postToken(ctx context.Context, form url.Values) (tokenResponse, error) {
	if strings.TrimSpace(c.oauth.ClientID) == "" {
		return tokenResponse{}, domain.ErrAuthConfigMissing
	}
	form.Set("client_id", c.oauth.ClientID)
	if c.oauth.ClientSecret != "" {
		form.Set("client_secret", c.oauth.ClientSecret)
	}
	status, header, body, err := c.do(ctx, http.MethodPost, c.endpoints.TokenURL, form, "")
	if err != nil {
		return tokenResponse{}, err
	}
	if err := ClassifyAPIResponse(status, header, body, ResourceOAuthToken, c.now()); err != nil {
		return tokenResponse{}, err
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return tokenResponse{}, malformed(ResourceOAuthToken, status, "token response is not valid JSON")
	}
	if tok.AccessToken == "" || tok.ExpiresIn <= 0 {
		return tokenResponse{}, malformed(ResourceOAuthToken, status, "token response lacks access_token or expires_in")
	}
	return tok, nil
}

// fetchUserinfo reads the account identity; an empty sub is a malformed response.
func (c *oauthClient) fetchUserinfo(ctx context.Context, accessToken string) (userinfo, error) {
	status, header, body, err := c.do(ctx, http.MethodGet, c.endpoints.UserinfoURL, nil, accessToken)
	if err != nil {
		return userinfo{}, err
	}
	if err := ClassifyAPIResponse(status, header, body, ResourceAccount, c.now()); err != nil {
		return userinfo{}, err
	}
	var u userinfo
	if err := json.Unmarshal(body, &u); err != nil {
		return userinfo{}, malformed(ResourceAccount, status, "userinfo response is not valid JSON")
	}
	if strings.TrimSpace(u.Sub) == "" {
		return userinfo{}, malformed(ResourceAccount, status, "userinfo response lacks sub")
	}
	return u, nil
}

// revokeToken revokes token. HTTP 200 and HTTP 400 invalid_token both count as revoked.
func (c *oauthClient) revokeToken(ctx context.Context, token string) error {
	status, header, body, err := c.do(ctx, http.MethodPost, c.endpoints.RevokeURL, url.Values{"token": {token}}, "")
	if err != nil {
		return err
	}
	if status == http.StatusBadRequest && decodeUpstreamError(body).oauthError == "invalid_token" {
		return nil
	}
	return ClassifyAPIResponse(status, header, body, ResourceAccount, c.now())
}

// do sends one request under the OAuth timeout through the shared round trip.
// A non-nil form is sent form-encoded; a non-empty bearer is sent as the
// Authorization header.
func (c *oauthClient) do(ctx context.Context, method, endpoint string, form url.Values, bearer string) (int, http.Header, []byte, error) {
	var payload []byte
	if form != nil {
		payload = []byte(form.Encode())
	}
	return doRequest(ctx, c.http, c.endpoints.Timeout, method, endpoint, formContentType, payload, bearer)
}

func malformed(res Resource, status int, msg string) error {
	return &APIError{Sentinel: domain.ErrMalformedResponse, API: res.apiName(), HTTPStatus: status, Message: msg}
}
