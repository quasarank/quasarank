package httpserver_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

const (
	fpGA4Vendor   = "ga4"
	fpGA4Property = "properties/123456"
	fpGA4RunPath  = "/v1beta/properties/123456:runReport"
)

// connectGA4 seeds a ga4 connection for projectID. A non-empty property binds
// it (row present, property set); an empty one leaves property_id NULL.
func (e *fpEnv) connectGA4(t *testing.T, projectID uuid.UUID, property string, expired bool) {
	t.Helper()
	e.seedConnection(t, projectID, google.ProviderGA4, google.ScopeAnalyticsReadonly, expired)
	if property == "" {
		return
	}
	if _, err := e.bundle.GoogleConnections.BindGA4Property(e.ctx, projectID, google.GA4PropertyBinding{
		PropertyID: property, DisplayName: "Acme Marketing Site", TimeZone: "America/New_York", CurrencyCode: "USD",
		Now: e.clk.Now(),
	}); err != nil {
		t.Fatalf("bind ga4 property: %v", err)
	}
}

// ga4Golden loads one GA4 golden cassette.
func ga4Golden(t *testing.T, name string) dummyvendor.Cassette {
	t.Helper()
	return dummyvendor.Load(t, fpGA4Vendor, name)
}

// ga4AtRunReport retargets a golden error cassette at the bound property's
// runReport route.
func ga4AtRunReport(c dummyvendor.Cassette) dummyvendor.Cassette {
	c.Request.Method = http.MethodPost
	c.Request.Path = fpGA4RunPath
	c.Request.Query = nil
	c.Request.JSONFields = nil
	return c
}

// ga4LandingPages answers an organic_landing_pages runReport with one row per
// page on host.
func ga4LandingPages(t *testing.T, host string, pages ...string) dummyvendor.Cassette {
	t.Helper()
	c := ga4Golden(t, "run-report-landing-pages-200")
	type value struct {
		Value string `json:"value"`
	}
	type row struct {
		DimensionValues []value `json:"dimensionValues"`
		MetricValues    []value `json:"metricValues"`
	}
	rows := make([]row, 0, len(pages))
	for i, page := range pages {
		rows = append(rows, row{
			DimensionValues: []value{{host}, {page}},
			MetricValues: []value{
				{fmt.Sprint(400 - 100*i)}, {fmt.Sprint(350 - 100*i)}, {fmt.Sprint(300 - 100*i)},
				{"0.75"}, {fmt.Sprint(20 - 5*i)}, {"0.05"},
			},
		})
	}
	var body map[string]any
	if err := json.Unmarshal(c.Response.Body, &body); err != nil {
		t.Fatalf("decode golden body: %v", err)
	}
	body["rows"] = rows
	body["rowCount"] = len(rows)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode body: %v", err)
	}
	c.Name = "inline-landing-pages"
	c.Response.Body = raw
	return c
}

// enqueueHealth scripts every Admin API call of one measurement_health run.
func enqueueHealth(t *testing.T, srv *dummyvendor.Server) {
	t.Helper()
	for _, name := range []string{
		"key-events-200", "custom-dimensions-200", "custom-metrics-200", "data-streams-200", "enhanced-measurement-200",
	} {
		srv.Enqueue(ga4Golden(t, name))
	}
}

// decodeObject decodes a JSON object body.
func decodeObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode object: %v (body=%q)", err, raw)
	}
	return out
}

func objectKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func requireKeys(t *testing.T, what string, m map[string]any, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := objectKeys(m); !slices.Equal(got, want) {
		t.Fatalf("%s keys = %v, want %v", what, got, want)
	}
}

func asObject(t *testing.T, what string, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s = %#v, want a JSON object", what, v)
	}
	return m
}

func asArray(t *testing.T, what string, v any) []any {
	t.Helper()
	a, ok := v.([]any)
	if !ok {
		t.Fatalf("%s = %#v, want a JSON array", what, v)
	}
	return a
}

// assertGA4Error asserts the flat envelope and that error is a JSON string.
func assertGA4Error(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) fpEnvelope {
	t.Helper()
	got := assertFPEnvelope(t, rec, status, code)
	body := decodeObject(t, rec.Body.Bytes())
	if _, ok := body["error"].(string); !ok {
		t.Fatalf("%s: error is %T, want a string (body=%s)", code, body["error"], rec.Body.String())
	}
	return got
}

func (e *fpEnv) requireGA4Calls(t *testing.T, want int) {
	t.Helper()
	if got := len(e.ga4.Calls()); got != want {
		t.Fatalf("GA4 upstream calls = %d, want %d: %+v", got, want, e.ga4.Calls())
	}
}

func TestHTTPGA4_PropertiesAndBind(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	env.connectGA4(t, env.projectID, "", false)
	properties := env.path("/ga4/properties")
	bind := env.path("/ga4/property")

	env.ga4.Enqueue(ga4Golden(t, "account-summaries-200"))
	rec := env.api(t, http.MethodGet, properties, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET properties = %d %s", rec.Code, rec.Body.String())
	}
	body := decodeObject(t, rec.Body.Bytes())
	requireKeys(t, "properties response", body, "properties", "cached")
	if body["cached"] != false {
		t.Fatalf("cached = %v, want false", body["cached"])
	}
	list := asArray(t, "properties", body["properties"])
	if len(list) != 3 {
		t.Fatalf("properties = %v, want 3 entries", list)
	}
	for _, item := range list {
		p := asObject(t, "property", item)
		requireKeys(t, "property", p, "property_id", "display_name", "account_display_name", "is_selected")
		if p["is_selected"] != false {
			t.Fatalf("unbound property %v is selected", p)
		}
	}

	env.ga4.Enqueue(ga4Golden(t, "account-summaries-200"))
	env.ga4.Enqueue(ga4Golden(t, "property-get-200"))
	rec = env.api(t, http.MethodPut, bind, `{"property_id":"`+fpGA4Property+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT property = %d %s", rec.Code, rec.Body.String())
	}
	bound := decodeObject(t, rec.Body.Bytes())
	requireKeys(t, "bind response", bound, "property_id", "property_display_name", "property_time_zone", "property_currency_code")
	if bound["property_id"] != fpGA4Property || bound["property_display_name"] != "Acme Marketing Site" ||
		bound["property_time_zone"] != "America/New_York" || bound["property_currency_code"] != "USD" {
		t.Fatalf("bind response = %v", bound)
	}

	// refresh=true refetches and marks the bound property; the next read is cached.
	env.ga4.Enqueue(ga4Golden(t, "account-summaries-200"))
	rec = env.api(t, http.MethodGet, properties+"?refresh=true", "")
	body = decodeObject(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || body["cached"] != false {
		t.Fatalf("GET properties?refresh=true = %d %s", rec.Code, rec.Body.String())
	}
	selected := 0
	for _, item := range asArray(t, "properties", body["properties"]) {
		p := asObject(t, "property", item)
		if p["is_selected"] == true {
			selected++
			if p["property_id"] != fpGA4Property {
				t.Fatalf("selected property = %v, want %s", p, fpGA4Property)
			}
		}
	}
	if selected != 1 {
		t.Fatalf("selected properties = %d, want 1 (body=%s)", selected, rec.Body.String())
	}
	rec = env.api(t, http.MethodGet, properties, "")
	if body = decodeObject(t, rec.Body.Bytes()); rec.Code != http.StatusOK || body["cached"] != true {
		t.Fatalf("repeat GET properties = %d %s, want cached", rec.Code, rec.Body.String())
	}
	env.requireGA4Calls(t, 4)

	// Validation and decoding failures cost no upstream call.
	assertGA4Error(t, env.api(t, http.MethodPut, bind, `{"property_id":"x"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertGA4Error(t, env.api(t, http.MethodPut, bind, `{"property_id":"`+fpGA4Property+`","extra":1}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertGA4Error(t, env.api(t, http.MethodPut, bind, `["`+fpGA4Property+`"]`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertGA4Error(t, env.api(t, http.MethodGet, properties+"?refresh=maybe", ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertGA4Error(t, env.api(t, http.MethodGet, "/api/v1/projects/not-a-uuid/ga4/properties", ""), http.StatusBadRequest, "VALIDATION_ERROR")
	env.requireGA4Calls(t, 4)

	// A property absent from accountSummaries is NOT_FOUND.
	env.ga4.Enqueue(ga4Golden(t, "account-summaries-200"))
	assertGA4Error(t, env.api(t, http.MethodPut, bind, `{"property_id":"properties/999999"}`), http.StatusNotFound, "NOT_FOUND")
	env.requireGA4Calls(t, 5)

	// Every GA4 route sits behind lab_session.
	for _, rt := range []struct{ method, target, body string }{
		{http.MethodGet, properties, ""},
		{http.MethodPut, bind, `{"property_id":"` + fpGA4Property + `"}`},
		{http.MethodPost, env.path("/ga4/reports/organic_landing_pages"), `{}`},
	} {
		rec := env.do(t, rt.method, "127.0.0.1:7810", rt.target, nil, rt.body)
		assertGA4Error(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
	}
	env.requireGA4Calls(t, 5)
}

func TestHTTPGA4_ReportsPolymorphicAndAllowlist(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	env.connectGA4(t, env.projectID, fpGA4Property, false)
	report := func(kind, body string) *httptest.ResponseRecorder {
		t.Helper()
		return env.api(t, http.MethodPost, env.path("/ga4/reports/"+kind), body)
	}

	// The kind allowlist, the channel locks, the path-only kind and the strict
	// decoder all reject with zero upstream calls.
	for _, tc := range []struct{ kind, body string }{
		{"unknown_kind", `{}`},
		{"ORGANIC_LANDING_PAGES", `{}`},
		{"organic_landing_pages", `{"channel":"all"}`},
		{"traffic_acquisition", `{"channel":"organic_search"}`},
		{"organic_landing_pages", `{"kind":"measurement_health"}`},
		{"organic_landing_pages", `{"kind":"organic_landing_pages"}`},
		{"organic_landing_pages", `{"bogus":true}`},
		{"organic_landing_pages", `{"limit":0}`},
		{"organic_landing_pages", ``},
	} {
		rec := report(tc.kind, tc.body)
		assertGA4Error(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	}
	env.requireGA4Calls(t, 0)

	// Tabular reports.
	env.ga4.Enqueue(ga4Golden(t, "run-report-landing-pages-200"))
	rec := report("organic_landing_pages", `{"limit":10}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("organic_landing_pages = %d %s", rec.Code, rec.Body.String())
	}
	tab := decodeObject(t, rec.Body.Bytes())
	requireKeys(t, "tabular report", tab,
		"source", "kind", "request", "rows", "row_count", "total_row_count", "page_info", "report_metadata", "quota", "warnings")
	if tab["source"] != "ga4" || tab["kind"] != "organic_landing_pages" {
		t.Fatalf("tabular source/kind = %v/%v", tab["source"], tab["kind"])
	}
	req := asObject(t, "request", tab["request"])
	if req["channel"] != "organic_search" || req["limit"] != float64(10) {
		t.Fatalf("tabular request = %v", req)
	}
	if rows := asArray(t, "rows", tab["rows"]); len(rows) != 3 || tab["row_count"] != float64(3) {
		t.Fatalf("tabular rows = %v", tab["rows"])
	}
	asObject(t, "page_info", tab["page_info"])
	asObject(t, "report_metadata", tab["report_metadata"])

	// Restricted metrics are JSON null, never 0.
	env.ga4.Enqueue(ga4Golden(t, "run-report-restricted-200"))
	rec = report("organic_landing_pages", `{"refresh":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("restricted report = %d %s", rec.Code, rec.Body.String())
	}
	tab = decodeObject(t, rec.Body.Bytes())
	for _, item := range asArray(t, "rows", tab["rows"]) {
		metrics := asObject(t, "metrics", asObject(t, "row", item)["metrics"])
		for _, name := range []string{"keyEvents", "sessionKeyEventRate"} {
			if v, ok := metrics[name]; !ok || v != nil {
				t.Fatalf("restricted %s = %v (present=%v), want JSON null", name, v, ok)
			}
		}
		if metrics["sessions"] == nil {
			t.Fatalf("unrestricted sessions is null: %v", metrics)
		}
	}
	if md := asObject(t, "report_metadata", tab["report_metadata"]); md["has_limited_data"] != true {
		t.Fatalf("report_metadata = %v, want has_limited_data", md)
	}

	// organic_overview: three parallel calls; headerless empty responses are valid.
	for range 3 {
		env.ga4.Enqueue(ga4Golden(t, "run-report-headerless-empty-200"))
	}
	rec = report("organic_overview", `{"trend":"weekly"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("organic_overview = %d %s", rec.Code, rec.Body.String())
	}
	ov := decodeObject(t, rec.Body.Bytes())
	requireKeys(t, "overview report", ov,
		"source", "kind", "request", "current", "previous", "comparison", "trend", "diagnostics", "report_metadata", "quota", "warnings")
	if ov["source"] != "ga4" || ov["kind"] != "organic_overview" {
		t.Fatalf("overview source/kind = %v/%v", ov["source"], ov["kind"])
	}
	ovReq := asObject(t, "overview request", ov["request"])
	requireKeys(t, "overview request", ovReq,
		"start_date", "end_date", "previous_start_date", "previous_end_date", "channel", "trend")
	if ovReq["trend"] != "weekly" || ovReq["channel"] != "organic_search" {
		t.Fatalf("overview request = %v", ovReq)
	}

	// measurement_health over the Admin API.
	enqueueHealth(t, env.ga4)
	rec = report("measurement_health", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("measurement_health = %d %s", rec.Code, rec.Body.String())
	}
	health := decodeObject(t, rec.Body.Bytes())
	requireKeys(t, "health report", health,
		"source", "kind", "property_id", "summary", "issues", "web_streams", "other_streams", "key_events", "custom_definitions", "warnings")
	if health["source"] != "ga4" || health["kind"] != "measurement_health" || health["property_id"] != fpGA4Property {
		t.Fatalf("health source/kind/property = %v/%v/%v", health["source"], health["kind"], health["property_id"])
	}
	summary := asObject(t, "summary", health["summary"])
	requireKeys(t, "health summary", summary, "web_stream_count", "other_stream_count", "key_event_count",
		"custom_dimension_count", "custom_metric_count", "issue_count")
	defs := asObject(t, "custom_definitions", health["custom_definitions"])
	dims := asArray(t, "custom dimensions", defs["dimensions"])
	if len(dims) == 0 {
		t.Fatalf("custom dimensions are empty: %v", defs)
	}
	requireKeys(t, "custom definition", asObject(t, "custom definition", dims[0]), "parameter_name", "display_name", "scope")

	// A failure after validation still answers with a flat envelope, and an
	// incompatible Data API request is REPORT_INCOMPATIBLE.
	env.ga4.Enqueue(ga4Golden(t, "invalid-argument-400"))
	got := assertGA4Error(t, report("page_performance", `{"include_date":true,"channel":"all"}`), http.StatusBadRequest, "REPORT_INCOMPATIBLE")
	if got.Retryable != nil {
		t.Fatalf("REPORT_INCOMPATIBLE is retryable: %+v", got)
	}
}

func TestHTTPGA4_ErrorEnvelopes(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID, clientSecret: fpClientSecret, ga4Timeout: 300 * time.Millisecond})
	properties := env.path("/ga4/properties")
	bind := env.path("/ga4/property")
	reportPath := env.path("/ga4/reports/organic_landing_pages")
	const refresh = `{"refresh":true}`

	// R20-F8: no GA4 row is NOT_CONNECTED on every route.
	for _, rt := range []struct{ method, target, body string }{
		{http.MethodGet, properties, ""},
		{http.MethodPut, bind, `{"property_id":"` + fpGA4Property + `"}`},
		{http.MethodPost, reportPath, refresh},
	} {
		assertGA4Error(t, env.api(t, rt.method, rt.target, rt.body), http.StatusNotFound, "NOT_CONNECTED")
	}
	// A row without a bound property is PROPERTY_NOT_SELECTED.
	env.connectGA4(t, env.projectID, "", false)
	assertGA4Error(t, env.api(t, http.MethodPost, reportPath, refresh), http.StatusConflict, "PROPERTY_NOT_SELECTED")
	env.requireGA4Calls(t, 0)

	if _, err := env.bundle.GoogleConnections.BindGA4Property(env.ctx, env.projectID, google.GA4PropertyBinding{
		PropertyID: fpGA4Property, DisplayName: "Acme Marketing Site", TimeZone: "America/New_York", CurrencyCode: "USD",
		Now: env.clk.Now(),
	}); err != nil {
		t.Fatalf("bind ga4 property: %v", err)
	}

	// The property routes share one upstream budget across their Admin calls:
	// a hang on the second call is a 504 envelope, and a failed PUT binds nothing.
	page1 := ga4Golden(t, "account-summaries-200")
	var page1Body map[string]any
	if err := json.Unmarshal(page1.Response.Body, &page1Body); err != nil {
		t.Fatalf("decode golden body: %v", err)
	}
	page1Body["nextPageToken"] = "tok-2"
	raw, err := json.Marshal(page1Body)
	if err != nil {
		t.Fatalf("encode body: %v", err)
	}
	page1.Response.Body = raw
	env.ga4.Enqueue(page1)
	env.ga4.EnqueueFault(http.MethodGet, "/v1beta/accountSummaries", dummyvendor.FaultHang)
	got := assertGA4Error(t, env.api(t, http.MethodGet, properties+"?refresh=true", ""), http.StatusGatewayTimeout, "TRANSIENT_ERROR")
	if got.Retryable == nil || !*got.Retryable {
		t.Fatalf("properties timeout retryable = %v, want true", got.Retryable)
	}
	env.ga4.Enqueue(ga4Golden(t, "account-summaries-200"))
	env.ga4.EnqueueFault(http.MethodGet, "/v1beta/properties/234567", dummyvendor.FaultHang)
	assertGA4Error(t, env.api(t, http.MethodPut, bind, `{"property_id":"properties/234567"}`), http.StatusGatewayTimeout, "TRANSIENT_ERROR")
	conn, err := env.bundle.GoogleConnections.GetConnection(env.ctx, google.ProviderGA4, env.projectID)
	if err != nil || conn.PropertyID == nil || *conn.PropertyID != fpGA4Property {
		t.Fatalf("after a timed-out bind the property = %v (err=%v), want %s kept", conn.PropertyID, err, fpGA4Property)
	}
	env.requireGA4Calls(t, 4)

	quota := ga4Golden(t, "quota-429")
	quota.Response.Headers["Retry-After"] = "30"
	for _, tc := range []struct {
		name      string
		script    func()
		status    int
		code      string
		retryable bool
		retryIn   int
		contains  string
	}{
		{
			name:   "api disabled",
			script: func() { env.ga4.Enqueue(ga4Golden(t, "service-disabled-403")) },
			status: http.StatusServiceUnavailable, code: "API_DISABLED", contains: "Google Analytics Data API",
		},
		{
			name:   "quota",
			script: func() { env.ga4.Enqueue(quota) },
			status: http.StatusTooManyRequests, code: "QUOTA_EXHAUSTED", retryable: true, retryIn: 30,
		},
		{
			name:   "upstream 503",
			script: func() { env.ga4.Enqueue(ga4AtRunReport(ga4Golden(t, "backend-error-503"))) },
			status: http.StatusBadGateway, code: "TRANSIENT_ERROR", retryable: true,
		},
		{
			name:   "hang",
			script: func() { env.ga4.EnqueueFault(http.MethodPost, fpGA4RunPath, dummyvendor.FaultHang) },
			status: http.StatusGatewayTimeout, code: "TRANSIENT_ERROR", retryable: true,
		},
		{
			name:   "report incompatible",
			script: func() { env.ga4.Enqueue(ga4Golden(t, "invalid-argument-400")) },
			status: http.StatusBadRequest, code: "REPORT_INCOMPATIBLE",
		},
		{
			name:   "property inaccessible",
			script: func() { env.ga4.Enqueue(ga4AtRunReport(ga4Golden(t, "permission-denied-403"))) },
			status: http.StatusForbidden, code: "PROPERTY_INACCESSIBLE",
		},
		// Last: an upstream 401 marks the grant requires_reconnect.
		{
			name:   "upstream 401",
			script: func() { env.ga4.Enqueue(ga4AtRunReport(ga4Golden(t, "unauthenticated-401"))) },
			status: http.StatusFailedDependency, code: "REQUIRES_RECONNECT",
		},
	} {
		tc.script()
		rec := env.api(t, http.MethodPost, reportPath, refresh)
		got := assertGA4Error(t, rec, tc.status, tc.code)
		if tc.retryable != (got.Retryable != nil && *got.Retryable) {
			t.Fatalf("%s: retryable = %v, want %v (body=%s)", tc.name, got.Retryable, tc.retryable, rec.Body.String())
		}
		if tc.retryIn != 0 {
			if got.RetryAfterSeconds == nil || *got.RetryAfterSeconds != tc.retryIn {
				t.Fatalf("%s: retry_after_seconds = %v, want %d", tc.name, got.RetryAfterSeconds, tc.retryIn)
			}
		} else if got.RetryAfterSeconds != nil {
			t.Fatalf("%s: unexpected retry_after_seconds (body=%s)", tc.name, rec.Body.String())
		}
		if tc.contains != "" && !strings.Contains(got.Error, tc.contains) {
			t.Fatalf("%s: message %q does not name %q", tc.name, got.Error, tc.contains)
		}
	}
	env.requireGA4Calls(t, 11)

	// The blocked grant short-circuits with 424 before any upstream call.
	assertGA4Error(t, env.api(t, http.MethodPost, reportPath, refresh), http.StatusFailedDependency, "REQUIRES_RECONNECT")
	assertGA4Error(t, env.api(t, http.MethodGet, properties+"?refresh=true", ""), http.StatusFailedDependency, "REQUIRES_RECONNECT")
	env.requireGA4Calls(t, 11)

	// A token refresh rejected with invalid_grant is 424 REQUIRES_RECONNECT,
	// never the 401 reserved for lab_session, and leaks no secret.
	other, err := env.projects.Create(env.ctx, projects.CreateProjectInput{Name: "GA4 reconnect"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	env.connectGA4(t, other.ID, fpGA4Property, true)
	env.google.setRefresh(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"client %s is not allowed"}`, fpClientSecret)
	})
	otherBase := "/api/v1/projects/" + other.ID.String()
	for _, rt := range []struct{ method, target, body string }{
		{http.MethodPost, otherBase + "/ga4/reports/organic_landing_pages", refresh},
		{http.MethodGet, otherBase + "/ga4/properties", ""},
	} {
		rec := env.api(t, rt.method, rt.target, rt.body)
		assertGA4Error(t, rec, http.StatusFailedDependency, "REQUIRES_RECONNECT")
		if strings.Contains(rec.Body.String(), fpClientSecret) {
			t.Fatalf("body leaked the client secret: %s", rec.Body.String())
		}
	}
	env.requireGA4Calls(t, 11)
	if strings.Contains(env.logs.String(), fpClientSecret) {
		t.Fatalf("log leaked the client secret:\n%s", env.logs.String())
	}
}

func TestHTTPGA4_WriteDeadlineExtension(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	env.connectGSC(t, env.projectID, true, false)
	env.connectGA4(t, env.projectID, fpGA4Property, false)

	routes := []struct {
		method, path, body string
		script             func()
		lo, hi             time.Duration
	}{
		{
			http.MethodGet, env.path("/ga4/properties?refresh=true"), "",
			func() { env.ga4.Enqueue(ga4Golden(t, "account-summaries-200")) },
			49 * time.Second, 51 * time.Second,
		},
		{
			http.MethodPut, env.path("/ga4/property"), `{"property_id":"` + fpGA4Property + `"}`,
			func() {
				env.ga4.Enqueue(ga4Golden(t, "account-summaries-200"))
				env.ga4.Enqueue(ga4Golden(t, "property-get-200"))
			},
			49 * time.Second, 51 * time.Second,
		},
		{
			http.MethodPost, env.path("/ga4/reports/organic_landing_pages"), `{"refresh":true}`,
			func() { env.ga4.Enqueue(ga4Golden(t, "run-report-landing-pages-200")) },
			49 * time.Second, 51 * time.Second,
		},
		{
			http.MethodGet, env.path("/search-opportunities?refresh=true"), "",
			func() { env.ga4.Enqueue(ga4LandingPages(t, "example.com", "/p0")) },
			64 * time.Second, 66 * time.Second,
		},
	}
	for _, rt := range routes {
		rt.script()
		req := httptest.NewRequest(rt.method, "http://127.0.0.1:7810"+rt.path, strings.NewReader(rt.body))
		req.Header.Set("Content-Type", "application/json")
		req.Host = "127.0.0.1:7810"
		req.AddCookie(env.cookie)
		rec := &deadlineRecordingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %.300s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
		deadlines := rec.recordedDeadlines()
		// Exactly one deadline: a later reset (say, back to the 15s chassis
		// default) would otherwise go unnoticed.
		if len(deadlines) != 1 {
			t.Fatalf("%s %s set %d write deadlines %v, want exactly 1", rt.method, rt.path, len(deadlines), deadlines)
		}
		if delta := deadlines[0].Sub(before); delta < rt.lo || delta > rt.hi {
			t.Fatalf("%s %s deadline = now+%s, want within [%s, %s]", rt.method, rt.path, delta, rt.lo, rt.hi)
		}
	}
	env.requireGA4Calls(t, 5)
}

func TestHTTPSearchOpportunities_ModeAEnvelope(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	env.connectGSC(t, env.projectID, true, false)
	env.connectGA4(t, env.projectID, fpGA4Property, false)

	// GSC ranks /p0, /p1 and /p2; GA4 reports /p0 and /p1, so /p2 is gsc_only.
	env.ga4.Enqueue(ga4LandingPages(t, "example.com", "/p0", "/p1"))
	rec := env.api(t, http.MethodGet, env.path("/search-opportunities"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search-opportunities = %d %s", rec.Code, rec.Body.String())
	}
	res := decodeObject(t, rec.Body.Bytes())
	for _, key := range []string{"source", "request", "row_count", "total_candidate_rows", "rows", "scoring", "coverage", "truncated", "warnings", "report_metadata", "meta"} {
		if _, ok := res[key]; !ok {
			t.Fatalf("envelope lacks %q: %s", key, rec.Body.String())
		}
	}
	scoring := asObject(t, "scoring", res["scoring"])
	for _, key := range []string{"formula", "business_value_metric", "engagement_fallback", "score_data_limited", "ga4_connected"} {
		if _, ok := scoring[key]; !ok {
			t.Fatalf("scoring lacks %q: %v", key, scoring)
		}
	}
	if scoring["ga4_connected"] != true {
		t.Fatalf("scoring = %v, want Mode A", scoring)
	}
	requireKeys(t, "coverage", asObject(t, "coverage", res["coverage"]),
		"gsc_rows_considered", "ga4_rows_considered", "gsc_candidate_pages", "joined_pages", "gsc_only_pages",
		"unmatched_ga4_rows", "invalid_ga4_rows")
	request := asObject(t, "request", res["request"])
	if request["gsc_time_zone"] != "America/Los_Angeles" {
		t.Fatalf("request.gsc_time_zone = %v", request["gsc_time_zone"])
	}
	if _, ok := request["time_zone"]; ok {
		t.Fatalf("request still carries time_zone: %v", request)
	}
	if request["ga4_time_zone"] != "America/New_York" {
		t.Fatalf("request.ga4_time_zone = %v", request["ga4_time_zone"])
	}
	asObject(t, "report_metadata", res["report_metadata"])
	meta := asObject(t, "meta", res["meta"])
	for _, key := range []string{"provider_version", "latency_ms", "degraded"} {
		if _, ok := meta[key]; !ok {
			t.Fatalf("meta lacks %q: %v", key, meta)
		}
	}
	unscored, scored := 0, 0
	for _, item := range asArray(t, "rows", res["rows"]) {
		row := asObject(t, "row", item)
		score, present := row["score"]
		if !present {
			t.Fatalf("row lacks score: %v", row)
		}
		if row["join_status"] == opportunities.JoinStatusGSCOnly {
			unscored++
			if score != nil {
				t.Fatalf("unscored row score = %v, want null", score)
			}
			continue
		}
		scored++
		if _, ok := score.(float64); !ok {
			t.Fatalf("joined row score = %v, want a number", score)
		}
	}
	if unscored != 1 || scored != 2 {
		t.Fatalf("rows scored/unscored = %d/%d, want 2/1 (body=%s)", scored, unscored, rec.Body.String())
	}

	// No GA4 row: the default falls back to Mode B; require_ga4=true is NOT_CONNECTED.
	noRow, err := env.projects.Create(env.ctx, projects.CreateProjectInput{Name: "GSC only"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	env.connectGSC(t, noRow.ID, true, false)
	noRowPath := "/api/v1/projects/" + noRow.ID.String() + "/search-opportunities"
	rec = env.api(t, http.MethodGet, noRowPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("Mode B fallback = %d %s", rec.Code, rec.Body.String())
	}
	res = decodeObject(t, rec.Body.Bytes())
	if asObject(t, "scoring", res["scoring"])["ga4_connected"] != false ||
		!slices.Contains(asArray(t, "warnings", res["warnings"]), any(opportunities.WarningGA4NotConnectedFallback)) {
		t.Fatalf("Mode B fallback = %s", rec.Body.String())
	}
	assertGA4Error(t, env.api(t, http.MethodGet, noRowPath+"?require_ga4=true", ""), http.StatusNotFound, "NOT_CONNECTED")

	// A row with a NULL property under require_ga4=true is PROPERTY_NOT_SELECTED.
	unbound, err := env.projects.Create(env.ctx, projects.CreateProjectInput{Name: "GA4 unbound"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	env.connectGSC(t, unbound.ID, true, false)
	env.connectGA4(t, unbound.ID, "", false)
	assertGA4Error(t, env.api(t, http.MethodGet, "/api/v1/projects/"+unbound.ID.String()+"/search-opportunities?require_ga4=true", ""),
		http.StatusConflict, "PROPERTY_NOT_SELECTED")
	env.requireGA4Calls(t, 1)
}
