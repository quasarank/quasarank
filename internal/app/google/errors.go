package google

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/domain"
)

// Resource names the kind of Google resource a request targeted. It picks the
// sentinel for a plain 403/404/400 and the human API name carried on APIError.
type Resource int

// Google resources addressed by first-party calls.
const (
	// ResourceAccount covers account-level calls: site listing, userinfo and revocation.
	ResourceAccount Resource = iota
	// ResourceGSCSite covers calls scoped to a bound Search Console site.
	ResourceGSCSite
	// ResourceGA4Property covers GA4 Admin API calls scoped to a bound property.
	ResourceGA4Property
	// ResourceGA4Data covers GA4 Data API report calls.
	ResourceGA4Data
	// ResourceOAuthToken covers the OAuth token endpoint (code exchange and refresh).
	// Spec 3.5: any 400 or 401 there means the grant is unusable (invalid_grant).
	ResourceOAuthToken
)

// apiName returns the human API name shown in API-enablement guidance.
func (r Resource) apiName() string {
	switch r {
	case ResourceGA4Property:
		return "Google Analytics Admin API"
	case ResourceGA4Data:
		return "Google Analytics Data API"
	case ResourceOAuthToken:
		return "Google OAuth 2.0 API"
	default:
		return "Search Console API"
	}
}

// Machine reasons recorded on APIError.Reason and persisted as last_error_code.
const (
	ReasonInvalidAccessToken  = "invalid_access_token"
	ReasonInsufficientScope   = "insufficient_scope"
	ReasonServiceDisabled     = "service_disabled"
	ReasonInvalidGrant        = "invalid_grant"
	ReasonMissingRefreshToken = "missing_refresh_token"
)

// Retry-After bounds, in seconds.
const (
	defaultRetryAfterSeconds = 60
	minRetryAfterSeconds     = 1
	maxRetryAfterSeconds     = 86400
)

// maxMessageRunes caps the upstream text carried on APIError.Message.
const maxMessageRunes = 300

// APIError is a classified first-party Google upstream failure. It unwraps to a
// domain sentinel, so domain.ErrorStatusAndCode and domain.UserMessage apply,
// and carries the retry and timeout metadata the transports need.
type APIError struct {
	// Sentinel is the domain sentinel this failure maps to.
	Sentinel error
	// API is the human API name, for example "Search Console API".
	API string
	// Reason is one of the Reason* constants, or empty when no finer reason applies.
	Reason string
	// HTTPStatus is the upstream HTTP status, or 0 for transport failures.
	HTTPStatus int
	// RetryAfterSeconds is set for quota failures, clamped to [1, 86400].
	RetryAfterSeconds int
	// Timeout reports a client-side deadline or network timeout.
	Timeout bool
	// Message is sanitized, redacted upstream text, at most 300 runes. It never
	// contains bearer tokens or token parameters.
	Message string
}

// Error returns "<sentinel text>: <message>", or the bare sentinel text when
// there is no message, so domain.UserMessage strips the sentinel prefix.
func (e *APIError) Error() string {
	if e == nil {
		return "<nil>"
	}
	base := "google api error"
	if e.Sentinel != nil {
		base = e.Sentinel.Error()
	}
	if e.Message == "" {
		return base
	}
	return base + ": " + e.Message
}

// Unwrap returns the domain sentinel.
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Sentinel
}

// googleErrorBody is the top level of both Google API error envelopes and
// OAuth token-endpoint errors ({"error":"invalid_grant","error_description":...}).
type googleErrorBody struct {
	Error            json.RawMessage `json:"error"`
	ErrorDescription string          `json:"error_description"`
}

// googleErrorObject is the {"error":{...}} object of a Google API error envelope.
type googleErrorObject struct {
	Message string `json:"message"`
	Status  string `json:"status"`
	Details []struct {
		Reason string `json:"reason"`
	} `json:"details"`
	Errors []struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"errors"`
}

// upstreamError is the best-effort decoding of an error body.
type upstreamError struct {
	raw        string
	message    string
	reasons    map[string]bool
	oauthError string
}

func decodeUpstreamError(body []byte) upstreamError {
	u := upstreamError{raw: string(body), reasons: map[string]bool{}}
	trimmed := strings.TrimSpace(string(body))
	var top googleErrorBody
	if json.Unmarshal(body, &top) != nil {
		// Plain-text bodies carry their text; HTML error pages carry nothing useful.
		if !strings.HasPrefix(trimmed, "<") {
			u.message = trimmed
		}
		return u
	}
	var code string
	var obj googleErrorObject
	switch {
	case json.Unmarshal(top.Error, &code) == nil:
		u.oauthError = code
		u.reasons[code] = true
		u.message = top.ErrorDescription
		if u.message == "" {
			u.message = code
		}
	case json.Unmarshal(top.Error, &obj) == nil:
		u.message = obj.Message
		if obj.Status != "" {
			u.reasons[obj.Status] = true
		}
		for _, d := range obj.Details {
			if d.Reason != "" {
				u.reasons[d.Reason] = true
			}
		}
		for _, e := range obj.Errors {
			if e.Reason != "" {
				u.reasons[e.Reason] = true
			}
			if u.message == "" {
				u.message = e.Message
			}
		}
	}
	return u
}

// mentions reports an exact reason match or, as a fallback for plain-text and
// partially decoded bodies, a substring match on the raw body.
func (u upstreamError) mentions(token string) bool {
	return u.reasons[token] || strings.Contains(u.raw, token)
}

// ClassifyAPIResponse maps a non-2xx Google API response to an *APIError that
// unwraps to a domain sentinel, following the Spec 3.5 matrix. A 2xx status
// returns nil. now anchors HTTP-date Retry-After values.
func ClassifyAPIResponse(status int, header http.Header, body []byte, res Resource, now time.Time) error {
	if status >= 200 && status < 300 {
		return nil
	}
	u := decodeUpstreamError(body)
	apiErr := &APIError{API: res.apiName(), HTTPStatus: status, Message: cleanMessage(u.message)}

	switch {
	case (status == http.StatusBadRequest || status == http.StatusUnauthorized) && (res == ResourceOAuthToken || u.oauthError == "invalid_grant"):
		apiErr.Sentinel, apiErr.Reason = domain.ErrRequiresReconnect, ReasonInvalidGrant
	case status == http.StatusUnauthorized:
		apiErr.Sentinel, apiErr.Reason = domain.ErrRequiresReconnect, ReasonInvalidAccessToken
	case status == http.StatusForbidden && u.mentions("SERVICE_DISABLED"):
		apiErr.Sentinel, apiErr.Reason = domain.ErrAPIDisabled, ReasonServiceDisabled
	case status == http.StatusForbidden && (u.mentions("ACCESS_TOKEN_SCOPE_INSUFFICIENT") || u.mentions("insufficientPermissions")):
		apiErr.Sentinel, apiErr.Reason = domain.ErrRequiresReconnect, ReasonInsufficientScope
	case status == http.StatusTooManyRequests:
		// Spec 3.5 reserves quota_exhausted for 429; a 403 quota reason stays a plain 403.
		apiErr.Sentinel = domain.ErrQuotaExhausted
		apiErr.RetryAfterSeconds = ParseRetryAfter(header.Get("Retry-After"), now)
	case status == http.StatusForbidden || status == http.StatusNotFound:
		apiErr.Sentinel = inaccessibleSentinel(status, res)
	case status == http.StatusBadRequest && res == ResourceGA4Data:
		apiErr.Sentinel = domain.ErrReportIncompatible
	case status == http.StatusRequestTimeout:
		apiErr.Sentinel = domain.ErrTransientUpstream
	case status >= 500:
		apiErr.Sentinel = domain.ErrTransientUpstream
	case status >= 400:
		apiErr.Sentinel = domain.ErrValidation
	default:
		// 1xx and 3xx are never valid answers from a Google JSON API.
		apiErr.Sentinel = domain.ErrMalformedResponse
	}
	return apiErr
}

// inaccessibleSentinel maps a plain 403/404 by the targeted resource.
func inaccessibleSentinel(status int, res Resource) error {
	switch res {
	case ResourceGSCSite:
		return domain.ErrSiteInaccessible
	case ResourceGA4Property, ResourceGA4Data:
		return domain.ErrPropertyInaccessible
	default:
		if status == http.StatusNotFound {
			return domain.ErrNotFound
		}
		return domain.ErrForbidden
	}
}

// ClassifyTransportError maps a failed round trip (timeout or network error) to
// an *APIError wrapping domain.ErrTransientUpstream. It returns nil for nil and
// passes through errors that are already classified, caller cancellations and
// egress-guard blocks unchanged. The Message is generic on purpose: transport
// errors embed request URLs, and the revoke endpoint carries a token in its query.
func ClassifyTransportError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) || errors.Is(err, context.Canceled) || errors.Is(err, domain.ErrBlockedTarget) {
		return err
	}
	out := &APIError{Sentinel: domain.ErrTransientUpstream, Message: "Google request failed: network error"}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		out.Timeout = true
		out.Message = "Google request timed out"
	}
	return out
}

// ParseRetryAfter parses a Retry-After header value (delta-seconds or HTTP-date)
// relative to now. The result is clamped to [1, 86400]; an empty or unparsable
// value yields 60.
func ParseRetryAfter(value string, now time.Time) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultRetryAfterSeconds
	}
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		return clampRetryAfter(secs)
	} else if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(value, "-") {
			return minRetryAfterSeconds
		}
		return maxRetryAfterSeconds
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return defaultRetryAfterSeconds
	}
	wait := math.Ceil(at.Sub(now).Seconds())
	if wait > maxRetryAfterSeconds {
		return maxRetryAfterSeconds
	}
	return clampRetryAfter(int64(wait))
}

func clampRetryAfter(secs int64) int {
	switch {
	case secs < minRetryAfterSeconds:
		return minRetryAfterSeconds
	case secs > maxRetryAfterSeconds:
		return maxRetryAfterSeconds
	default:
		return int(secs)
	}
}

// secretRedactions strip credentials an upstream might echo back into error text.
var secretRedactions = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`(?i)\bbearer\s+[^\s"',;]+`), "Bearer [redacted]"},
	{regexp.MustCompile(`\bya29\.[0-9A-Za-z._~+/=-]+`), "[redacted]"},
	{regexp.MustCompile(`(?i)\b(access_token|refresh_token|id_token|client_secret|token)(["']?\s*[:=]\s*["']?)[^\s"'&,;]+`), "${1}${2}[redacted]"},
}

// cleanMessage removes NUL bytes and invalid UTF-8, redacts echoed credentials,
// collapses whitespace and truncates to maxMessageRunes runes.
func cleanMessage(s string) string {
	s = strings.ToValidUTF8(domain.SanitizeNUL(s), "")
	for _, r := range secretRedactions {
		s = r.pattern.ReplaceAllString(s, r.replacement)
	}
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxMessageRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxMessageRunes]))
}
