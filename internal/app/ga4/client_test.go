package ga4_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// ga4Vendor is the dummyvendor cassette directory for GA4.
const ga4Vendor = "ga4"

// testAccessToken is the bearer the fake Google access mints.
const testAccessToken = "test-access-token"

// testPropertyPath is the property every cassette addresses.
const testPropertyPath = "properties/123456"

// The real Google connection service must satisfy the GA4 port (A20-2).
var _ ga4.GoogleAccess = (*google.Service)(nil)

// outcomeCall is one RecordAPIOutcome invocation seen by fakeAccess.
type outcomeCall struct {
	provider  string
	projectID uuid.UUID
	err       error
}

// fakeAccess is a counting ga4.GoogleAccess: it mints a fixed token (or
// returns tokenErr) and records every RecordAPIOutcome call.
type fakeAccess struct {
	mu         sync.Mutex
	tokenErr   error
	tokenCalls int
	outcomes   []outcomeCall
}

func (f *fakeAccess) GetAccessToken(_ context.Context, provider string, _ uuid.UUID) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCalls++
	if provider != google.ProviderGA4 {
		return "", errors.New("fakeAccess: unexpected provider " + provider)
	}
	if f.tokenErr != nil {
		return "", f.tokenErr
	}
	return testAccessToken, nil
}

func (f *fakeAccess) RecordAPIOutcome(_ context.Context, provider string, projectID uuid.UUID, err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcomes = append(f.outcomes, outcomeCall{provider: provider, projectID: projectID, err: err})
	return nil
}

func (f *fakeAccess) recorded() []outcomeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]outcomeCall(nil), f.outcomes...)
}

// clientHarness wires the GA4 client to a dummyvendor server and a fakeAccess.
type clientHarness struct {
	ctx    context.Context
	srv    *dummyvendor.Server
	access *fakeAccess
	client ga4.ClientForTest
	conn   google.Connection
}

func newClientHarness(t *testing.T, timeout time.Duration) *clientHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	srv := dummyvendor.New(t)
	access := &fakeAccess{}
	clk := fakeclock.New(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC))
	property := testPropertyPath
	return &clientHarness{
		ctx:    ctx,
		srv:    srv,
		access: access,
		client: ga4.NewClientForTest(ga4.ClientOptionsForTest{
			Google: access,
			HTTP:   netguard.NewTestClientAllowLoopback(),
			Endpoints: ga4.Endpoints{
				AdminV1Beta:  srv.URL() + "/v1beta",
				AdminV1Alpha: srv.URL() + "/v1alpha",
				Data:         srv.URL() + "/v1beta",
			},
			Timeout: timeout,
			Now:     clk.Now,
		}),
		conn: google.Connection{
			ID:         uuid.New(),
			ProjectID:  uuid.New(),
			Provider:   google.ProviderGA4,
			PropertyID: &property,
			AuthStatus: google.AuthStatusActive,
		},
	}
}

// runReportBody is a minimal Data API runReport body satisfying the cassette contract.
func runReportBody() map[string]any {
	return map[string]any{
		"dateRanges":          []map[string]string{{"startDate": "2026-11-04", "endDate": "2026-12-01"}},
		"dimensions":          []map[string]string{{"name": "hostName"}, {"name": "landingPage"}},
		"metrics":             []map[string]string{{"name": "sessions"}, {"name": "keyEvents"}},
		"keepEmptyRows":       false,
		"returnPropertyQuota": true,
	}
}

// adminListQuery is the Admin list query every list cassette requires.
func adminListQuery() url.Values {
	return url.Values{"pageSize": {strconv.Itoa(ga4.AdminPageSize)}}
}

// route names one GA4 upstream call shape used by the inline cases.
type route int

const (
	routeRunReport route = iota
	routeProperty
	routeAccountSummaries
)

// path returns the request path the dummyvendor sees for r.
func (r route) path() string {
	switch r {
	case routeRunReport:
		return "/v1beta/" + testPropertyPath + ":runReport"
	case routeProperty:
		return "/v1beta/" + testPropertyPath
	default:
		return "/v1beta/accountSummaries"
	}
}

// method returns the HTTP method of r.
func (r route) method() string {
	if r == routeRunReport {
		return http.MethodPost
	}
	return http.MethodGet
}

// api returns the GA4 API r targets.
func (r route) api() ga4.API {
	if r == routeRunReport {
		return ga4.APIData
	}
	return ga4.APIAdmin
}

// call sends r through the client and decodes a 2xx body into out.
func (h *clientHarness) call(r route, out any) error {
	ep := h.client.Endpoints()
	switch r {
	case routeRunReport:
		return h.client.PostJSON(h.ctx, h.conn, ga4.APIData, ep.Data, testPropertyPath+":runReport", runReportBody(), out)
	case routeProperty:
		return h.client.GetJSON(h.ctx, h.conn, ga4.APIAdmin, ep.AdminV1Beta, testPropertyPath, nil, out)
	default:
		return h.client.GetJSON(h.ctx, h.conn, ga4.APIAdmin, ep.AdminV1Beta, "accountSummaries", adminListQuery(), out)
	}
}

// inline builds an unrecorded cassette for r answering status, headers and body.
func inline(r route, status int, headers map[string]string, body string) dummyvendor.Cassette {
	resp := dummyvendor.ResponseSpec{Status: status, Headers: headers}
	if json.Valid([]byte(body)) {
		resp.Body = json.RawMessage(body)
	} else {
		resp.BodyText = &body
	}
	return dummyvendor.Cassette{
		Vendor:     ga4Vendor,
		Name:       "inline-" + strconv.Itoa(status),
		Provenance: "inline test response; synthetic",
		Request: dummyvendor.RequestSpec{
			Method:  r.method(),
			Path:    r.path(),
			Headers: map[string]string{"Authorization": "Bearer " + testAccessToken},
		},
		Response: resp,
	}
}

// requireAPIError asserts err is a *google.APIError wrapping want.
func requireAPIError(t *testing.T, err, want error) *google.APIError {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	var apiErr *google.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %T %v, want *google.APIError", err, err)
	}
	return apiErr
}

// requireOneOutcome asserts exactly one RecordAPIOutcome("ga4", pid, ...) call
// and returns its error.
func (h *clientHarness) requireOneOutcome(t *testing.T) error {
	t.Helper()
	got := h.access.recorded()
	if len(got) != 1 {
		t.Fatalf("RecordAPIOutcome calls = %d (%+v), want 1", len(got), got)
	}
	if got[0].provider != google.ProviderGA4 || got[0].projectID != h.conn.ProjectID {
		t.Fatalf("RecordAPIOutcome(%q, %s), want (%q, %s)", got[0].provider, got[0].projectID, google.ProviderGA4, h.conn.ProjectID)
	}
	return got[0].err
}

const (
	bodyUnauthenticated = `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`
	bodyScope           = `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com"}]}}`
	bodyAdminDisabled   = `{"error":{"code":403,"message":"Google Analytics Admin API has not been used in project 123456789012 before or it is disabled.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED","domain":"googleapis.com","metadata":{"service":"analyticsadmin.googleapis.com"}}]}}`
	bodyDataDisabled    = `{"error":{"code":403,"message":"Google Analytics Data API has not been used in project 123456789012 before or it is disabled.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED","domain":"googleapis.com","metadata":{"service":"analyticsdata.googleapis.com"}}]}}`
	bodyPermission      = `{"error":{"code":403,"message":"User does not have sufficient permissions for this property.","status":"PERMISSION_DENIED"}}`
	bodyNotFound        = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	bodyQuota           = `{"error":{"code":429,"message":"Exhausted property tokens per hour for a property: 123456.","status":"RESOURCE_EXHAUSTED"}}`
	bodyInvalidArgument = `{"error":{"code":400,"message":"Field pageSize is invalid.","status":"INVALID_ARGUMENT"}}`
	bodyUnavailable     = `{"error":{"code":503,"message":"The service is currently unavailable.","status":"UNAVAILABLE"}}`
	bodyEchoedBearer    = `{"error":{"code":403,"message":"Rejected header Authorization: Bearer test-access-token for this property.","status":"PERMISSION_DENIED"}}`
)

func TestGA4Client_ErrorClassificationAndAuthStatus(t *testing.T) {
	cases := []struct {
		name       string
		route      route
		status     int
		headers    map[string]string
		body       string
		wantErr    error
		wantReason string
		wantRetry  int
	}{
		{name: "401 requires reconnect", route: routeProperty, status: 401, body: bodyUnauthenticated, wantErr: domain.ErrRequiresReconnect, wantReason: google.ReasonInvalidAccessToken},
		{name: "403 scope insufficient requires reconnect", route: routeRunReport, status: 403, body: bodyScope, wantErr: domain.ErrRequiresReconnect, wantReason: google.ReasonInsufficientScope},
		{name: "data 403 service disabled", route: routeRunReport, status: 403, body: bodyDataDisabled, wantErr: domain.ErrAPIDisabled, wantReason: google.ReasonServiceDisabled},
		{name: "admin 403 service disabled", route: routeProperty, status: 403, body: bodyAdminDisabled, wantErr: domain.ErrAPIDisabled, wantReason: google.ReasonServiceDisabled},
		{name: "account summaries 403 service disabled", route: routeAccountSummaries, status: 403, body: bodyAdminDisabled, wantErr: domain.ErrAPIDisabled, wantReason: google.ReasonServiceDisabled},
		{name: "403 property inaccessible", route: routeProperty, status: 403, body: bodyPermission, wantErr: domain.ErrPropertyInaccessible},
		{name: "404 property inaccessible", route: routeProperty, status: 404, body: bodyNotFound, wantErr: domain.ErrPropertyInaccessible},
		{name: "data 404 property inaccessible", route: routeRunReport, status: 404, body: bodyNotFound, wantErr: domain.ErrPropertyInaccessible},
		// m1: accountSummaries classifies as a GA4 Admin resource, never ResourceAccount
		// (which would give ErrForbidden / ErrNotFound).
		{name: "account summaries 403 uses ga4 resource", route: routeAccountSummaries, status: 403, body: bodyPermission, wantErr: domain.ErrPropertyInaccessible},
		{name: "account summaries 404 uses ga4 resource", route: routeAccountSummaries, status: 404, body: bodyNotFound, wantErr: domain.ErrPropertyInaccessible},
		{name: "429 retry-after 0 clamps to 1", route: routeRunReport, status: 429, headers: map[string]string{"Retry-After": "0"}, body: bodyQuota, wantErr: domain.ErrQuotaExhausted, wantRetry: 1},
		{name: "429 retry-after 999999 clamps to 86400", route: routeRunReport, status: 429, headers: map[string]string{"Retry-After": "999999"}, body: bodyQuota, wantErr: domain.ErrQuotaExhausted, wantRetry: 86400},
		{name: "429 retry-after absent defaults to 60", route: routeRunReport, status: 429, body: bodyQuota, wantErr: domain.ErrQuotaExhausted, wantRetry: 60},
		{name: "data 400 report incompatible", route: routeRunReport, status: 400, body: bodyInvalidArgument, wantErr: domain.ErrReportIncompatible},
		{name: "admin 400 validation", route: routeAccountSummaries, status: 400, body: bodyInvalidArgument, wantErr: domain.ErrValidation},
		{name: "503 transient", route: routeRunReport, status: 503, body: bodyUnavailable, wantErr: domain.ErrTransientUpstream},
		{name: "admin 500 html transient", route: routeProperty, status: 500, body: "<html>backend error</html>", wantErr: domain.ErrTransientUpstream},
		{name: "echoed bearer is redacted", route: routeProperty, status: 403, body: bodyEchoedBearer, wantErr: domain.ErrPropertyInaccessible},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newClientHarness(t, 5*time.Second)
			h.srv.Enqueue(inline(tc.route, tc.status, tc.headers, tc.body))

			var out map[string]any
			err := h.call(tc.route, &out)
			apiErr := requireAPIError(t, err, tc.wantErr)
			if apiErr.API != string(tc.route.api()) {
				t.Fatalf("API = %q, want %q", apiErr.API, tc.route.api())
			}
			if apiErr.Reason != tc.wantReason {
				t.Fatalf("Reason = %q, want %q", apiErr.Reason, tc.wantReason)
			}
			if apiErr.RetryAfterSeconds != tc.wantRetry {
				t.Fatalf("RetryAfterSeconds = %d, want %d", apiErr.RetryAfterSeconds, tc.wantRetry)
			}
			if apiErr.HTTPStatus != tc.status || apiErr.Timeout {
				t.Fatalf("HTTPStatus = %d Timeout = %v, want %d false", apiErr.HTTPStatus, apiErr.Timeout, tc.status)
			}
			if strings.Contains(err.Error(), testAccessToken) {
				t.Fatalf("error echoes the bearer token: %q", err.Error())
			}

			recorded := h.requireOneOutcome(t)
			if !errors.Is(recorded, tc.wantErr) {
				t.Fatalf("recorded outcome = %v, want %v", recorded, tc.wantErr)
			}
			var recordedAPI *google.APIError
			if !errors.As(recorded, &recordedAPI) || recordedAPI.API != apiErr.API || recordedAPI.Reason != apiErr.Reason {
				t.Fatalf("recorded outcome = %#v, want the classified *google.APIError %#v", recorded, apiErr)
			}
			if calls := h.srv.Calls(); len(calls) != 1 || calls[0].Header.Get("Authorization") != "Bearer "+testAccessToken {
				t.Fatalf("calls = %+v, want one with the bearer token", calls)
			}
		})
	}

	t.Run("200 with a wrongly typed field is malformed and records success", func(t *testing.T) {
		h := newClientHarness(t, 5*time.Second)
		h.srv.Enqueue(inline(routeRunReport, 200, nil, `{"rows":"x"}`))
		var out struct {
			Rows []json.RawMessage `json:"rows"`
		}
		err := h.call(routeRunReport, &out)
		apiErr := requireAPIError(t, err, domain.ErrMalformedResponse)
		if apiErr.API != string(ga4.APIData) || apiErr.HTTPStatus != 200 {
			t.Fatalf("APIError = %#v, want Data API with status 200", apiErr)
		}
		if recorded := h.requireOneOutcome(t); recorded != nil {
			t.Fatalf("recorded outcome = %v, want nil for a reached 200", recorded)
		}
	})

	t.Run("200 with a non-JSON body is malformed", func(t *testing.T) {
		h := newClientHarness(t, 5*time.Second)
		h.srv.Enqueue(inline(routeProperty, 200, nil, "<html>ok</html>"))
		var out map[string]any
		err := h.call(routeProperty, &out)
		apiErr := requireAPIError(t, err, domain.ErrMalformedResponse)
		if apiErr.API != string(ga4.APIAdmin) {
			t.Fatalf("API = %q, want %q", apiErr.API, ga4.APIAdmin)
		}
		if recorded := h.requireOneOutcome(t); recorded != nil {
			t.Fatalf("recorded outcome = %v, want nil", recorded)
		}
	})

	t.Run("hang past the timeout is a transient timeout with no outcome", func(t *testing.T) {
		h := newClientHarness(t, 50*time.Millisecond)
		h.srv.EnqueueFault(routeRunReport.method(), routeRunReport.path(), dummyvendor.FaultHang)
		var out map[string]any
		err := h.call(routeRunReport, &out)
		apiErr := requireAPIError(t, err, domain.ErrTransientUpstream)
		if !apiErr.Timeout {
			t.Fatalf("Timeout = false, want true (%#v)", apiErr)
		}
		if apiErr.API != string(ga4.APIData) {
			t.Fatalf("API = %q, want %q", apiErr.API, ga4.APIData)
		}
		if got := h.access.recorded(); len(got) != 0 {
			t.Fatalf("RecordAPIOutcome calls = %+v, want 0 for a transport failure", got)
		}
	})

	t.Run("connection reset is transient with no outcome", func(t *testing.T) {
		h := newClientHarness(t, 5*time.Second)
		h.srv.EnqueueFault(routeAccountSummaries.method(), routeAccountSummaries.path(), dummyvendor.FaultReset)
		var out map[string]any
		err := h.call(routeAccountSummaries, &out)
		apiErr := requireAPIError(t, err, domain.ErrTransientUpstream)
		if apiErr.Timeout || apiErr.API != string(ga4.APIAdmin) {
			t.Fatalf("APIError = %#v, want a non-timeout Admin API failure", apiErr)
		}
		if got := h.access.recorded(); len(got) != 0 {
			t.Fatalf("RecordAPIOutcome calls = %+v, want 0", got)
		}
	})

	t.Run("token errors are returned unchanged with no HTTP call", func(t *testing.T) {
		tokenErrs := []error{
			domain.ErrNotConnected,
			&google.APIError{Sentinel: domain.ErrRequiresReconnect, Reason: google.ReasonInvalidGrant},
		}
		for _, tokenErr := range tokenErrs {
			h := newClientHarness(t, 5*time.Second)
			h.access.tokenErr = tokenErr
			var out map[string]any
			// Identity, not errors.Is: the token error must come back unchanged.
			if err := h.call(routeRunReport, &out); err != tokenErr {
				t.Fatalf("err = %#v, want the token error unchanged %#v", err, tokenErr)
			}
			if calls := h.srv.Calls(); len(calls) != 0 {
				t.Fatalf("HTTP calls = %d, want 0", len(calls))
			}
			if got := h.access.recorded(); len(got) != 0 {
				t.Fatalf("RecordAPIOutcome calls = %+v, want 0", got)
			}
		}
	})
}

// TestGA4Client_APIDisabledClearsOnNextSuccess pins Review Focus 1 on the client
// side (R20-F3): after an api_disabled failure the next 200 reports a nil outcome
// exactly once. The status reset itself is W10's TestRecordAPIOutcome_SetsAndClearsStatus.
func TestGA4Client_APIDisabledClearsOnNextSuccess(t *testing.T) {
	h := newClientHarness(t, 5*time.Second)
	h.srv.Enqueue(dummyvendor.Load(t, ga4Vendor, "service-disabled-403"))
	h.srv.Enqueue(dummyvendor.Load(t, ga4Vendor, "run-report-landing-pages-200"))

	var out map[string]any
	if err := h.call(routeRunReport, &out); !errors.Is(err, domain.ErrAPIDisabled) {
		t.Fatalf("first call err = %v, want ErrAPIDisabled", err)
	}
	if err := h.call(routeRunReport, &out); err != nil {
		t.Fatalf("second call err = %v, want nil", err)
	}
	got := h.access.recorded()
	if len(got) != 2 {
		t.Fatalf("RecordAPIOutcome calls = %+v, want 2", got)
	}
	if !errors.Is(got[0].err, domain.ErrAPIDisabled) {
		t.Fatalf("first outcome = %v, want ErrAPIDisabled", got[0].err)
	}
	nils := 0
	for _, c := range got {
		if c.err == nil {
			nils++
		}
	}
	if nils != 1 || got[1].err != nil {
		t.Fatalf("outcomes = %+v, want exactly one nil, on the 200", got)
	}
}

// TestGA4Service_RecordsOutcomeThroughGoogleAccess is the A20-2 proving test:
// GA4 upstream results reach auth_status only through GoogleAccess.RecordAPIOutcome.
func TestGA4Service_RecordsOutcomeThroughGoogleAccess(t *testing.T) {
	h := newClientHarness(t, 5*time.Second)
	h.srv.Enqueue(dummyvendor.Load(t, ga4Vendor, "unauthenticated-401"))
	var out map[string]any
	err := h.call(routeAccountSummaries, &out)
	requireAPIError(t, err, domain.ErrRequiresReconnect)
	recorded := h.requireOneOutcome(t)
	var apiErr *google.APIError
	if !errors.As(recorded, &apiErr) || !errors.Is(recorded, domain.ErrRequiresReconnect) || apiErr.Reason != google.ReasonInvalidAccessToken {
		t.Fatalf("recorded outcome = %#v, want ErrRequiresReconnect / %s", recorded, google.ReasonInvalidAccessToken)
	}
}

func TestGA4Client_DefaultsAndConstants(t *testing.T) {
	if ga4.UpstreamTimeout != 45*time.Second || ga4.AdminPageSize != 200 || ga4.MaxAdminPages != 100 {
		t.Fatalf("constants = %v %d %d", ga4.UpstreamTimeout, ga4.AdminPageSize, ga4.MaxAdminPages)
	}
	want := ga4.Endpoints{
		AdminV1Beta:  "https://analyticsadmin.googleapis.com/v1beta",
		AdminV1Alpha: "https://analyticsadmin.googleapis.com/v1alpha",
		Data:         "https://analyticsdata.googleapis.com/v1beta",
	}
	if got := ga4.DefaultEndpoints(); got != want {
		t.Fatalf("DefaultEndpoints = %+v, want %+v", got, want)
	}

	c := ga4.NewClientForTest(ga4.ClientOptionsForTest{})
	if got := c.Endpoints(); got != want {
		t.Fatalf("zero Endpoints resolve to %+v, want defaults", got)
	}
	if c.Timeout() != ga4.UpstreamTimeout {
		t.Fatalf("zero timeout resolves to %v, want %v", c.Timeout(), ga4.UpstreamTimeout)
	}
	c = ga4.NewClientForTest(ga4.ClientOptionsForTest{Endpoints: ga4.Endpoints{Data: "http://127.0.0.1:9/v1beta/"}})
	if got := c.Endpoints(); got.Data != "http://127.0.0.1:9/v1beta" || got.AdminV1Beta != want.AdminV1Beta || got.AdminV1Alpha != want.AdminV1Alpha {
		t.Fatalf("partial Endpoints resolve to %+v", got)
	}

	// The GA4 API names match the single classifier's resource names (cleanup D2).
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	for api, res := range map[ga4.API]google.Resource{ga4.APIAdmin: google.ResourceGA4Property, ga4.APIData: google.ResourceGA4Data} {
		var apiErr *google.APIError
		if !errors.As(google.ClassifyAPIResponse(503, http.Header{}, nil, res, now), &apiErr) || apiErr.API != string(api) {
			t.Fatalf("classifier API for %v = %+v, want %q", res, apiErr, api)
		}
	}
}
