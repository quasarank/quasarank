package google

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// Read-only Google data scopes. No write scope is ever requested.
const (
	ScopeWebmastersReadonly = "https://www.googleapis.com/auth/webmasters.readonly"
	ScopeAnalyticsReadonly  = "https://www.googleapis.com/auth/analytics.readonly"
)

// identityScopes are requested with every data scope to read the account sub and email.
const identityScopes = "openid email profile"

// ScopesFor returns the space-delimited scope parameter for provider and the data
// scopes the callback must find granted. Unknown providers return domain.ErrValidation.
func ScopesFor(provider string) (requested string, mandatory []string, err error) {
	switch provider {
	case ProviderGSC:
		mandatory = []string{ScopeWebmastersReadonly}
	case ProviderGA4:
		mandatory = []string{ScopeAnalyticsReadonly}
	case ProviderBoth:
		mandatory = []string{ScopeWebmastersReadonly, ScopeAnalyticsReadonly}
	default:
		return "", nil, fmt.Errorf("%w: provider must be one of gsc, ga4 or both", domain.ErrValidation)
	}
	return identityScopes + " " + strings.Join(mandatory, " "), mandatory, nil
}

// randomToken returns 32 bytes from crypto/rand as 43 base64url characters.
func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("google: read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// NewCodeVerifier returns a fresh RFC 7636 code_verifier (43 URL-safe characters).
func NewCodeVerifier() (string, error) { return randomToken() }

// NewState returns a fresh 256-bit CSRF state (43 URL-safe characters).
func NewState() (string, error) { return randomToken() }

// CodeChallengeS256 derives the S256 code_challenge for verifier.
func CodeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// defaultReturnPath is the post-consent landing page for projectID.
func defaultReturnPath(projectID uuid.UUID) string {
	return "/projects/" + projectID.String() + "/search-performance"
}

// SanitizeReturnPath accepts only a same-origin relative path: no scheme, no host,
// a leading "/" that is not "//", and no backslash (browsers treat "/\" like "//").
// Anything else falls back to /projects/{id}/search-performance.
func SanitizeReturnPath(raw string, projectID uuid.UUID) string {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\x00") {
		return defaultReturnPath(projectID)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return defaultReturnPath(projectID)
	}
	return raw
}
