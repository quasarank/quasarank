package google_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// echoedToken is a fake access token that fixture bodies echo back, standing in for an
// upstream that reflects the Authorization header into its error text.
const echoedToken = "ya29-secret"

var classifyNow = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// googleJSONError builds a Google API error envelope. detailReasons fill error.details[].reason
// (google.rpc.ErrorInfo) and legacyReasons fill error.errors[].reason.
func googleJSONError(code int, status, message string, detailReasons, legacyReasons []string) []byte {
	details := []map[string]string{}
	for _, r := range detailReasons {
		details = append(details, map[string]string{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": r, "domain": "googleapis.com"})
	}
	legacy := []map[string]string{}
	for _, r := range legacyReasons {
		legacy = append(legacy, map[string]string{"message": message, "domain": "global", "reason": r})
	}
	body, err := json.Marshal(map[string]any{"error": map[string]any{
		"code": code, "message": message, "status": status, "details": details, "errors": legacy,
	}})
	if err != nil {
		panic(err)
	}
	return body
}

func retryAfter(v string) http.Header {
	h := http.Header{}
	h.Set("Retry-After", v)
	return h
}

func requireAPIError(t *testing.T, err error, want error) *google.APIError {
	t.Helper()
	if err == nil {
		t.Fatalf("classified error = nil, want %v", want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("errors.Is(%v, %v) = false", err, want)
	}
	var apiErr *google.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("errors.As(%T, *google.APIError) = false", err)
	}
	if apiErr.Sentinel != want {
		t.Fatalf("APIError.Sentinel = %v, want %v", apiErr.Sentinel, want)
	}
	if !errors.Is(apiErr.Unwrap(), want) {
		t.Fatalf("APIError.Unwrap() = %v, want %v", apiErr.Unwrap(), want)
	}
	if strings.Contains(apiErr.Message, echoedToken) || strings.Contains(err.Error(), echoedToken) {
		t.Fatalf("echoed bearer token leaked: Message=%q Error()=%q", apiErr.Message, err.Error())
	}
	return apiErr
}

func TestClassifyAPIResponse_Matrix(t *testing.T) {
	bearerEcho := "Received: Bearer " + echoedToken
	cases := []struct {
		name            string
		status          int
		header          http.Header
		body            []byte
		res             google.Resource
		want            error
		reason          string
		retryAfter      int
		messageContains string
	}{
		{
			name:   "401 invalid access token with echoed bearer",
			status: 401,
			body:   googleJSONError(401, "UNAUTHENTICATED", "Request had invalid authentication credentials. "+bearerEcho, nil, []string{"authError"}),
			res:    google.ResourceGSCSite, want: domain.ErrRequiresReconnect, reason: google.ReasonInvalidAccessToken,
			messageContains: "invalid authentication credentials",
		},
		{
			name: "401 empty body on GA4 data", status: 401, res: google.ResourceGA4Data,
			want: domain.ErrRequiresReconnect, reason: google.ReasonInvalidAccessToken,
		},
		{
			name:   "403 SERVICE_DISABLED in details json",
			status: 403,
			body:   googleJSONError(403, "PERMISSION_DENIED", "Google Search Console API has not been used in project 123 before or it is disabled.", []string{"SERVICE_DISABLED"}, nil),
			res:    google.ResourceGSCSite, want: domain.ErrAPIDisabled, reason: google.ReasonServiceDisabled,
		},
		{
			name:   "403 SERVICE_DISABLED in plain-text body with echoed bearer",
			status: 403,
			body:   []byte("SERVICE_DISABLED: Search Console API is disabled for this project. Authorization: Bearer " + echoedToken),
			res:    google.ResourceGSCSite, want: domain.ErrAPIDisabled, reason: google.ReasonServiceDisabled,
		},
		{
			name:   "403 ACCESS_TOKEN_SCOPE_INSUFFICIENT",
			status: 403,
			body:   googleJSONError(403, "PERMISSION_DENIED", "Request had insufficient authentication scopes.", []string{"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}, nil),
			res:    google.ResourceGA4Data, want: domain.ErrRequiresReconnect, reason: google.ReasonInsufficientScope,
		},
		{
			name:   "403 insufficientPermissions",
			status: 403,
			body:   googleJSONError(403, "PERMISSION_DENIED", "Insufficient Permission", nil, []string{"insufficientPermissions"}),
			res:    google.ResourceGSCSite, want: domain.ErrRequiresReconnect, reason: google.ReasonInsufficientScope,
		},
		{
			name:   "plain 403 on bound GSC site",
			status: 403,
			body:   googleJSONError(403, "PERMISSION_DENIED", "User does not have sufficient permission for site 'https://example.com/'.", nil, []string{"forbidden"}),
			res:    google.ResourceGSCSite, want: domain.ErrSiteInaccessible,
			messageContains: "sufficient permission for site",
		},
		{
			name: "plain 404 on bound GSC site", status: 404,
			body: googleJSONError(404, "NOT_FOUND", "Requested entity was not found.", nil, nil),
			res:  google.ResourceGSCSite, want: domain.ErrSiteInaccessible,
		},
		{
			name: "plain 403 on GA4 property", status: 403,
			body: googleJSONError(403, "PERMISSION_DENIED", "User does not have sufficient permissions for this property.", nil, nil),
			res:  google.ResourceGA4Property, want: domain.ErrPropertyInaccessible,
		},
		{
			name: "plain 404 on GA4 property", status: 404, body: []byte("Not Found"),
			res: google.ResourceGA4Property, want: domain.ErrPropertyInaccessible,
		},
		{
			name: "plain 403 on GA4 data", status: 403,
			body: googleJSONError(403, "PERMISSION_DENIED", "User does not have sufficient permissions for this property.", nil, nil),
			res:  google.ResourceGA4Data, want: domain.ErrPropertyInaccessible,
		},
		{
			name: "400 on GA4 data is report incompatible", status: 400,
			body: googleJSONError(400, "INVALID_ARGUMENT", "Please remove sessionSource to make the request compatible.", nil, nil),
			res:  google.ResourceGA4Data, want: domain.ErrReportIncompatible,
			messageContains: "make the request compatible",
		},
		{
			name: "400 on GSC site is validation carrying the upstream message", status: 400,
			body: googleJSONError(400, "INVALID_ARGUMENT", "Invalid value for dimension 'foo'. "+bearerEcho, nil, []string{"badRequest"}),
			res:  google.ResourceGSCSite, want: domain.ErrValidation,
			messageContains: "Invalid value for dimension 'foo'.",
		},
		{
			name: "429 Retry-After 120", status: 429, header: retryAfter("120"),
			body: googleJSONError(429, "RESOURCE_EXHAUSTED", "Quota exceeded.", nil, nil),
			res:  google.ResourceGSCSite, want: domain.ErrQuotaExhausted, retryAfter: 120,
		},
		{
			name: "429 Retry-After 0 clamps to 1", status: 429, header: retryAfter("0"),
			res: google.ResourceGSCSite, want: domain.ErrQuotaExhausted, retryAfter: 1,
		},
		{
			name: "429 Retry-After 999999 clamps to 86400", status: 429, header: retryAfter("999999"),
			res: google.ResourceGSCSite, want: domain.ErrQuotaExhausted, retryAfter: 86400,
		},
		{
			name: "429 Retry-After HTTP-date 90s ahead", status: 429,
			header: retryAfter(classifyNow.Add(90 * time.Second).Format(http.TimeFormat)),
			res:    google.ResourceGA4Data, want: domain.ErrQuotaExhausted, retryAfter: 90,
		},
		{
			name: "429 without Retry-After defaults to 60", status: 429,
			res: google.ResourceGSCSite, want: domain.ErrQuotaExhausted, retryAfter: 60,
		},
		{
			name: "403 rateLimitExceeded on GSC site stays site inaccessible", status: 403,
			body: googleJSONError(403, "PERMISSION_DENIED", "Rate limit exceeded.", nil, []string{"rateLimitExceeded"}),
			res:  google.ResourceGSCSite, want: domain.ErrSiteInaccessible,
		},
		{
			name: "403 with SERVICE_DISABLED and a scope reason is api disabled, never reconnect", status: 403,
			body: googleJSONError(403, "PERMISSION_DENIED", "API disabled and scopes insufficient.", []string{"SERVICE_DISABLED", "ACCESS_TOKEN_SCOPE_INSUFFICIENT"}, []string{"insufficientPermissions"}),
			res:  google.ResourceGSCSite, want: domain.ErrAPIDisabled, reason: google.ReasonServiceDisabled,
		},
		{
			name: "408 is transient", status: 408,
			res: google.ResourceGSCSite, want: domain.ErrTransientUpstream,
		},
		{
			name: "409 is validation carrying the upstream message", status: 409,
			body: googleJSONError(409, "ABORTED", "The operation was aborted.", nil, nil),
			res:  google.ResourceGSCSite, want: domain.ErrValidation,
			messageContains: "operation was aborted",
		},
		{
			name: "302 is malformed", status: 302,
			res: google.ResourceGSCSite, want: domain.ErrMalformedResponse,
		},
		{
			name: "503 is transient", status: 503, body: []byte("Service Unavailable"),
			res: google.ResourceGSCSite, want: domain.ErrTransientUpstream,
		},
		{
			name: "500 is transient", status: 500,
			body: googleJSONError(500, "INTERNAL", "Internal error encountered.", nil, nil),
			res:  google.ResourceGA4Data, want: domain.ErrTransientUpstream,
		},
		{
			name: "token endpoint invalid_grant is reconnect", status: 400,
			body: []byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`),
			res:  google.ResourceAccount, want: domain.ErrRequiresReconnect, reason: google.ReasonInvalidGrant,
			messageContains: "expired or revoked",
		},
		{
			name: "401 with invalid_grant is reconnect with reason invalid_grant", status: 401,
			body: []byte(`{"error":"invalid_grant","error_description":"Bad Request"}`),
			res:  google.ResourceAccount, want: domain.ErrRequiresReconnect, reason: google.ReasonInvalidGrant,
		},
		{
			name: "plain 403 on account is forbidden", status: 403,
			body: googleJSONError(403, "PERMISSION_DENIED", "The caller does not have permission.", nil, nil),
			res:  google.ResourceAccount, want: domain.ErrForbidden,
		},
		{
			name: "404 on account is not found", status: 404,
			res: google.ResourceAccount, want: domain.ErrNotFound,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := tc.header
			if header == nil {
				header = http.Header{}
			}
			err := google.ClassifyAPIResponse(tc.status, header, tc.body, tc.res, classifyNow)
			apiErr := requireAPIError(t, err, tc.want)
			if apiErr.HTTPStatus != tc.status {
				t.Fatalf("HTTPStatus = %d, want %d", apiErr.HTTPStatus, tc.status)
			}
			if apiErr.Reason != tc.reason {
				t.Fatalf("Reason = %q, want %q", apiErr.Reason, tc.reason)
			}
			if apiErr.RetryAfterSeconds != tc.retryAfter {
				t.Fatalf("RetryAfterSeconds = %d, want %d", apiErr.RetryAfterSeconds, tc.retryAfter)
			}
			if apiErr.Timeout {
				t.Fatal("Timeout = true for an HTTP response, want false")
			}
			if apiErr.API == "" {
				t.Fatal("API name is empty")
			}
			if tc.messageContains != "" {
				if !strings.Contains(apiErr.Message, tc.messageContains) {
					t.Fatalf("Message = %q, want it to contain %q", apiErr.Message, tc.messageContains)
				}
				if got := domain.UserMessage(err); !strings.Contains(got, tc.messageContains) {
					t.Fatalf("domain.UserMessage = %q, want it to contain %q", got, tc.messageContains)
				}
			}
			if status, _ := domain.ErrorStatusAndCode(err); status == http.StatusUnauthorized {
				t.Fatal("classified error maps to 401; upstream auth must never look like a local session 401")
			}
		})
	}
}

func TestClassifyAPIResponse_SuccessIsNil(t *testing.T) {
	for _, status := range []int{200, 204} {
		if err := google.ClassifyAPIResponse(status, http.Header{}, []byte(`{}`), google.ResourceGSCSite, classifyNow); err != nil {
			t.Fatalf("ClassifyAPIResponse(%d) = %v, want nil", status, err)
		}
	}
}

func TestClassifyAPIResponse_APINameAndRetryAfterDefault(t *testing.T) {
	disabled := googleJSONError(403, "PERMISSION_DENIED", "Google Analytics Data API has not been used in project 123.", []string{"SERVICE_DISABLED"}, nil)
	err := google.ClassifyAPIResponse(403, http.Header{}, disabled, google.ResourceGA4Data, classifyNow)
	apiErr := requireAPIError(t, err, domain.ErrAPIDisabled)
	if apiErr.API != "Google Analytics Data API" {
		t.Fatalf("API = %q, want %q", apiErr.API, "Google Analytics Data API")
	}

	apiNames := map[google.Resource]string{
		google.ResourceAccount:     "Search Console API",
		google.ResourceGSCSite:     "Search Console API",
		google.ResourceGA4Property: "Google Analytics Admin API",
		google.ResourceGA4Data:     "Google Analytics Data API",
	}
	for res, want := range apiNames {
		err := google.ClassifyAPIResponse(503, http.Header{}, nil, res, classifyNow)
		if got := requireAPIError(t, err, domain.ErrTransientUpstream).API; got != want {
			t.Fatalf("resource %d API = %q, want %q", res, got, want)
		}
	}

	err = google.ClassifyAPIResponse(429, http.Header{}, nil, google.ResourceGSCSite, classifyNow)
	if got := requireAPIError(t, err, domain.ErrQuotaExhausted).RetryAfterSeconds; got != 60 {
		t.Fatalf("missing Retry-After RetryAfterSeconds = %d, want 60", got)
	}
	err = google.ClassifyAPIResponse(429, retryAfter("0"), nil, google.ResourceGSCSite, classifyNow)
	if got := requireAPIError(t, err, domain.ErrQuotaExhausted).RetryAfterSeconds; got != 1 {
		t.Fatalf("Retry-After 0 RetryAfterSeconds = %d, want 1", got)
	}
}

// TestClassifyAPIResponse_TokenEndpoint400And401RequireReconnect pins the Spec 3.5 /token
// rule: every 400 or 401 from the OAuth token endpoint, whatever its error code, means the
// grant is unusable and maps to ErrRequiresReconnect with reason invalid_grant.
func TestClassifyAPIResponse_TokenEndpoint400And401RequireReconnect(t *testing.T) {
	oauthErr := func(code string) []byte {
		return []byte(`{"error":"` + code + `","error_description":"Bearer ` + echoedToken + ` rejected"}`)
	}
	for _, tc := range []struct {
		status int
		body   []byte
	}{
		{400, oauthErr("invalid_grant")},
		{400, oauthErr("invalid_request")},
		{400, oauthErr("unauthorized_client")},
		{401, oauthErr("invalid_client")},
		{401, nil},
		{400, []byte("<html>Bad Request</html>")},
	} {
		err := google.ClassifyAPIResponse(tc.status, http.Header{}, tc.body, google.ResourceOAuthToken, classifyNow)
		apiErr := requireAPIError(t, err, domain.ErrRequiresReconnect)
		if apiErr.Reason != google.ReasonInvalidGrant || apiErr.HTTPStatus != tc.status {
			t.Fatalf("/token %d %s: Reason=%q HTTPStatus=%d, want %q/%d", tc.status, tc.body, apiErr.Reason, apiErr.HTTPStatus, google.ReasonInvalidGrant, tc.status)
		}
	}

	// Outside 400/401 the token endpoint follows the shared matrix.
	for _, tc := range []struct {
		status int
		want   error
	}{
		{500, domain.ErrTransientUpstream},
		{503, domain.ErrTransientUpstream},
		{429, domain.ErrQuotaExhausted},
		{403, domain.ErrForbidden},
	} {
		err := google.ClassifyAPIResponse(tc.status, http.Header{}, nil, google.ResourceOAuthToken, classifyNow)
		if apiErr := requireAPIError(t, err, tc.want); apiErr.Reason == google.ReasonInvalidGrant {
			t.Fatalf("/token %d reason = invalid_grant, want none", tc.status)
		}
	}

	// An API endpoint 400 without invalid_grant is not a reconnect.
	err := google.ClassifyAPIResponse(400, http.Header{}, oauthErr("invalid_request"), google.ResourceAccount, classifyNow)
	requireAPIError(t, err, domain.ErrValidation)
}

func TestClassifyAPIResponse_MessageSanitizedAndTruncated(t *testing.T) {
	long := "bad\x00request " + strings.Repeat("é", 400)
	body := googleJSONError(400, "INVALID_ARGUMENT", long, nil, nil)
	err := google.ClassifyAPIResponse(400, http.Header{}, body, google.ResourceGSCSite, classifyNow)
	apiErr := requireAPIError(t, err, domain.ErrValidation)
	if n := utf8.RuneCountInString(apiErr.Message); n > 300 {
		t.Fatalf("Message has %d runes, want <= 300", n)
	}
	if !utf8.ValidString(apiErr.Message) {
		t.Fatalf("Message is not valid UTF-8: %q", apiErr.Message)
	}
	if strings.ContainsRune(apiErr.Message, 0) {
		t.Fatalf("Message contains NUL: %q", apiErr.Message)
	}
	if !strings.HasPrefix(apiErr.Message, "badrequest ") {
		t.Fatalf("Message = %q, want it to start with the sanitized upstream text", apiErr.Message)
	}

	// HTML error pages carry no useful text for the user.
	err = google.ClassifyAPIResponse(404, http.Header{}, []byte("<!DOCTYPE html><html><body>Error 404</body></html>"), google.ResourceGSCSite, classifyNow)
	if msg := requireAPIError(t, err, domain.ErrSiteInaccessible).Message; strings.Contains(msg, "<") {
		t.Fatalf("Message = %q, want no HTML markup", msg)
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

func TestClassifyTransportError(t *testing.T) {
	if err := google.ClassifyTransportError(nil); err != nil {
		t.Fatalf("ClassifyTransportError(nil) = %v, want nil", err)
	}

	leakyURL := "https://example.com/revoke?token=" + echoedToken
	cases := []struct {
		name    string
		err     error
		timeout bool
	}{
		{"deadline exceeded", context.DeadlineExceeded, true},
		{"wrapped deadline in url error", &url.Error{Op: "Post", URL: leakyURL, Err: context.DeadlineExceeded}, true},
		{"net timeout", &url.Error{Op: "Get", URL: leakyURL, Err: timeoutNetError{}}, true},
		{"connection refused", &url.Error{Op: "Post", URL: leakyURL, Err: errors.New("dial tcp 127.0.0.1:1: connect: connection refused")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := google.ClassifyTransportError(tc.err)
			apiErr := requireAPIError(t, err, domain.ErrTransientUpstream)
			if apiErr.Timeout != tc.timeout {
				t.Fatalf("Timeout = %v, want %v", apiErr.Timeout, tc.timeout)
			}
			if apiErr.HTTPStatus != 0 {
				t.Fatalf("HTTPStatus = %d, want 0 for a transport failure", apiErr.HTTPStatus)
			}
		})
	}

	t.Run("caller cancellation passes through", func(t *testing.T) {
		in := fmt.Errorf("request: %w", context.Canceled)
		if err := google.ClassifyTransportError(in); !errors.Is(err, context.Canceled) {
			t.Fatalf("ClassifyTransportError(canceled) = %v, want context.Canceled", err)
		}
	})
	t.Run("already classified passes through", func(t *testing.T) {
		in := google.ClassifyAPIResponse(401, http.Header{}, nil, google.ResourceGSCSite, classifyNow)
		if err := google.ClassifyTransportError(in); err != in {
			t.Fatalf("ClassifyTransportError(APIError) = %v, want the same error", err)
		}
	})
	t.Run("blocked target passes through", func(t *testing.T) {
		in := fmt.Errorf("dial: %w", domain.ErrBlockedTarget)
		if err := google.ClassifyTransportError(in); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("ClassifyTransportError(blocked) = %v, want domain.ErrBlockedTarget", err)
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  int
	}{
		{"empty", "", 60},
		{"blank", "   ", 60},
		{"seconds", "120", 120},
		{"padded seconds", " 30 ", 30},
		{"zero clamps up", "0", 1},
		{"negative clamps up", "-5", 1},
		{"large clamps down", "999999", 86400},
		{"overflow clamps down", "99999999999999999999999", 86400},
		{"fractional is invalid", "1.5", 60},
		{"garbage", "soon", 60},
		{"http date ahead", classifyNow.Add(90 * time.Second).Format(http.TimeFormat), 90},
		{"http date in the past", classifyNow.Add(-time.Hour).Format(http.TimeFormat), 1},
		{"http date far ahead", classifyNow.Add(72 * time.Hour).Format(http.TimeFormat), 86400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := google.ParseRetryAfter(tc.value, classifyNow); got != tc.want {
				t.Fatalf("ParseRetryAfter(%q) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
	// A sub-second clock offset rounds the remaining wait up, never down to zero.
	if got := google.ParseRetryAfter(classifyNow.Add(90*time.Second).Format(http.TimeFormat), classifyNow.Add(500*time.Millisecond)); got != 90 {
		t.Fatalf("ParseRetryAfter with sub-second offset = %d, want 90", got)
	}
}
