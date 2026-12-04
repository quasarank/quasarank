package cli_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
)

const (
	ga4CLIProperty      = "properties/123"
	ga4CLIOtherProperty = "properties/456"
	ga4CLITimeZone      = "America/New_York"
	// The current period of the comparison run; its previous period is
	// 2026-09-24..2026-09-30.
	ga4CLICurStart = "2026-10-01"
	ga4CLICurEnd   = "2026-10-07"
	ga4CLIEmDash   = "\u2014"
)

// fpcGA4Fake stands in for the GA4 Admin (v1beta, v1alpha) and Data APIs on one
// loopback server. Every request it receives counts as one vendor call.
// keyEvents is always schema-restricted, so it normalizes to null.
type fpcGA4Fake struct {
	srv   *httptest.Server
	calls atomic.Int32
}

func newFPCGA4Fake(t *testing.T) *fpcGA4Fake {
	t.Helper()
	f := &fpcGA4Fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fpcGA4Fake) endpoints() *ga4.Endpoints {
	return &ga4.Endpoints{
		AdminV1Beta:  f.srv.URL + "/admin/v1beta",
		AdminV1Alpha: f.srv.URL + "/admin/v1alpha",
		Data:         f.srv.URL + "/data/v1beta",
	}
}

func (f *fpcGA4Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer "+fpcAccess {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
		return
	}
	switch p := r.URL.Path; {
	case p == "/admin/v1beta/accountSummaries":
		_, _ = fmt.Fprintf(w, `{"accountSummaries":[{"displayName":"Example Account","propertySummaries":[{"property":%q,"displayName":"Example Web"},{"property":%q,"displayName":"Example Docs"}]}]}`,
			ga4CLIProperty, ga4CLIOtherProperty)
	case p == "/admin/v1beta/"+ga4CLIProperty:
		_, _ = fmt.Fprintf(w, `{"name":%q,"displayName":"Example Web","timeZone":%q,"currencyCode":"USD"}`, ga4CLIProperty, ga4CLITimeZone)
	case p == "/admin/v1alpha/"+ga4CLIProperty+"/dataStreams":
		_, _ = fmt.Fprintf(w, `{"dataStreams":[{"name":"%s/dataStreams/7","type":"WEB_DATA_STREAM","displayName":"Example site","webStreamData":{"defaultUri":"https://example.com"}}]}`, ga4CLIProperty)
	case p == "/admin/v1alpha/"+ga4CLIProperty+"/dataStreams/7/enhancedMeasurementSettings":
		_, _ = io.WriteString(w, `{"streamEnabled":true,"siteSearchEnabled":false}`)
	case strings.HasPrefix(p, "/admin/"):
		_, _ = io.WriteString(w, `{}`)
	case p == "/data/v1beta/"+ga4CLIProperty+":runReport":
		ga4CLIRunReport(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":404,"status":"NOT_FOUND"}}`)
	}
}

// ga4CLIRunReport answers runReport with the requested headers and the
// requested limit/offset page of its rows, with rowCount the full count. An eventName
// report has generate_lead in every period and sign_up only in the
// ga4CLICurStart period; any other dimensioned report has two landing pages,
// /p0 and /p1 on example.com; a report without dimensions has one row.
func ga4CLIRunReport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DateRanges []struct {
			StartDate string `json:"startDate"`
		} `json:"dateRanges"`
		Dimensions []struct {
			Name string `json:"name"`
		} `json:"dimensions"`
		Metrics []struct {
			Name string `json:"name"`
		} `json:"metrics"`
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	type value struct {
		Value string `json:"value"`
	}
	dimNames := make([]string, 0, len(body.Dimensions))
	for _, d := range body.Dimensions {
		dimNames = append(dimNames, d.Name)
	}
	keys := []string{"p0", "p1"}
	switch {
	case len(dimNames) == 0:
		keys = []string{"total"}
	case dimNames[0] == "eventName":
		keys = []string{"generate_lead"}
		if len(body.DateRanges) > 0 && body.DateRanges[0].StartDate == ga4CLICurStart {
			keys = append(keys, "sign_up")
		}
	}
	var dimHeaders, metricHeaders []map[string]string
	for _, d := range dimNames {
		dimHeaders = append(dimHeaders, map[string]string{"name": d})
	}
	restricted := []map[string]string{}
	for _, m := range body.Metrics {
		metricHeaders = append(metricHeaders, map[string]string{"name": m.Name})
		if m.Name == "keyEvents" {
			restricted = append(restricted, map[string]string{"metricName": "keyEvents"})
		}
	}
	rows := make([]map[string]any, 0, len(keys))
	for i, key := range keys {
		var dims, metrics []value
		for _, d := range dimNames {
			switch d {
			case "eventName":
				dims = append(dims, value{key})
			case "hostName":
				dims = append(dims, value{"example.com"})
			case "landingPage", "pagePath":
				dims = append(dims, value{"/" + key})
			default:
				dims = append(dims, value{fmt.Sprintf("%s-%d", d, i)})
			}
		}
		for _, m := range body.Metrics {
			switch {
			case strings.HasSuffix(m.Name, "Rate"):
				metrics = append(metrics, value{"0.5"})
			default:
				metrics = append(metrics, value{fmt.Sprint(100 * (i + 1))})
			}
		}
		rows = append(rows, map[string]any{"dimensionValues": dims, "metricValues": metrics})
	}
	total := len(rows)
	page := rows[min(body.Offset, total):min(body.Offset+body.Limit, total)]
	_ = json.NewEncoder(w).Encode(map[string]any{
		"dimensionHeaders": dimHeaders,
		"metricHeaders":    metricHeaders,
		"rows":             page,
		"rowCount":         total,
		"metadata": map[string]any{
			"schemaRestrictionResponse": map[string]any{"activeMetricRestrictions": restricted},
		},
	})
}

// newFPCGA4Env is newFPCEnv with the GA4 endpoints pointed at a loopback fake.
func newFPCGA4Env(t *testing.T) (*fpcEnv, *fpcGA4Fake) {
	t.Helper()
	env := newFPCEnv(t, fpcClientID)
	fake := newFPCGA4Fake(t)
	env.deps.FirstPartyEndpoints.GA4 = fake.endpoints()
	return env, fake
}

// wantNoGA4Calls fails when the GA4 fake saw a request since before.
func wantNoGA4Calls(t *testing.T, label string, fake *fpcGA4Fake, before int32) {
	t.Helper()
	if got := fake.calls.Load(); got != before {
		t.Fatalf("%s: GA4 vendor calls = %d, want 0", label, got-before)
	}
}

func TestCLIGA4_PropertiesListAndBind(t *testing.T) {
	env, fake := newFPCGA4Env(t)
	projectID := env.createProject(t, "GA4 Properties", "example.com")

	// No GA4 row yet: not connected, exit 3, no vendor call.
	_, _, err := env.run(t, "ga4", "properties", "--project", projectID)
	wantExit(t, "ga4 properties before auth", err, 3)
	wantNoGA4Calls(t, "ga4 properties before auth", fake, 0)

	env.authorizeService(t, "ga4", "--project", projectID)

	stdout, stderr, err := env.run(t, "ga4", "properties", "--project", projectID, "--format", "json")
	if err != nil {
		t.Fatalf("ga4 properties json: %v (stderr=%s)", err, stderr)
	}
	var list ga4.PropertyList
	if err := json.Unmarshal([]byte(stdout), &list); err != nil {
		t.Fatalf("decode ga4 properties: %v (stdout=%q)", err, stdout)
	}
	if len(list.Properties) != 2 || list.Properties[0].IsSelected || list.Properties[1].IsSelected {
		t.Fatalf("ga4 properties before bind = %+v, want two unselected properties", list)
	}
	if !strings.Contains(stdout, `"is_selected": false`) {
		t.Fatalf("ga4 properties json lacks is_selected: %s", stdout)
	}

	// --bind validates the id before any lookup or vendor call.
	before := fake.calls.Load()
	_, _, err = env.run(t, "ga4", "properties", "--project", projectID, "--bind", "properties/abc")
	wantExit(t, "ga4 properties --bind properties/abc", err, 2)
	wantNoGA4Calls(t, "ga4 properties --bind properties/abc", fake, before)
	_, _, err = env.run(t, "ga4", "properties", "--project", projectID, "--bind", "  ")
	wantExit(t, "ga4 properties --bind blank", err, 2)
	wantNoGA4Calls(t, "ga4 properties --bind blank", fake, before)

	// A property the account cannot see is not found.
	_, _, err = env.run(t, "ga4", "properties", "--project", projectID, "--bind", "properties/999")
	wantExit(t, "ga4 properties --bind properties/999", err, 3)

	stdout, stderr, err = env.run(t, "ga4", "properties", "--project", projectID, "--bind", ga4CLIProperty)
	if err != nil {
		t.Fatalf("ga4 properties --bind: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{ga4CLIProperty, "Example Web", ga4CLITimeZone, "USD"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("ga4 properties --bind output lacks %q: %q", want, stdout)
		}
	}

	stdout, stderr, err = env.run(t, "ga4", "properties", "--project", projectID)
	if err != nil {
		t.Fatalf("ga4 properties text: %v (stderr=%s)", err, stderr)
	}
	if !regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(ga4CLIProperty)+`\s+Example Web\s+Example Account\s+true\s*$`).MatchString(stdout) ||
		!regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(ga4CLIOtherProperty)+`\s+Example Docs\s+Example Account\s+false\s*$`).MatchString(stdout) {
		t.Fatalf("ga4 properties text after bind:\n%s", stdout)
	}

	stdout, _, err = env.run(t, "ga4", "properties", "--project", projectID, "--format", "json", "--refresh")
	if err != nil {
		t.Fatalf("ga4 properties --refresh json: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &list); err != nil {
		t.Fatalf("decode ga4 properties after bind: %v", err)
	}
	if list.Cached || len(list.Properties) != 2 || list.Properties[0].PropertyID != ga4CLIProperty || !list.Properties[0].IsSelected || list.Properties[1].IsSelected {
		t.Fatalf("ga4 properties after bind = %+v, want only %s selected and not cached", list, ga4CLIProperty)
	}
	assertNoFirstPartySecrets(t, "ga4 properties", stdout, stderr)
}

func TestCLIGA4_ReportTextAndJSON(t *testing.T) {
	env, fake := newFPCGA4Env(t)
	projectID := env.createProject(t, "GA4 Reports", "example.com")
	env.authorizeService(t, "ga4", "--project", projectID)

	// Unbound: property not selected, exit 3, no Data API call.
	before := fake.calls.Load()
	_, _, err := env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindOrganicLandingPages)
	wantExit(t, "ga4 report unbound", err, 3)
	wantNoGA4Calls(t, "ga4 report unbound", fake, before)

	if _, stderr, err := env.run(t, "ga4", "properties", "--project", projectID, "--bind", ga4CLIProperty); err != nil {
		t.Fatalf("ga4 properties --bind: %v (stderr=%s)", err, stderr)
	}

	// The service's allowlist, channel locks and paging rules surface as exit 2
	// before any vendor call.
	before = fake.calls.Load()
	for _, args := range [][]string{
		{"--kind", ga4.KindOrganicLandingPages, "--channel", ga4.ChannelAll},
		{"--kind", "unknown_kind"},
		{"--kind", "transactions"},
		{},
		{"--kind", ga4.KindTrafficAcquisition, "--channel", ga4.ChannelOrganicSearch},
		{"--kind", ga4.KindOrganicOverview, "--limit", "10"},
		{"--kind", ga4.KindMeasurementHealth, "--offset", "0"},
		{"--kind", ga4.KindMeasurementHealth, "--start", "2026-10-01", "--end", "2026-10-07"},
		{"--kind", ga4.KindPagePerformance, "--limit", "1001"},
		{"--kind", ga4.KindAudience, "--breakdown", "country", "--compare-previous"},
	} {
		label := "ga4 report " + strings.Join(args, " ")
		_, _, err := env.run(t, append([]string{"ga4", "report", "--project", projectID}, args...)...)
		wantExit(t, label, err, 2)
		wantNoGA4Calls(t, label, fake, before)
	}

	// Text: a restricted metric reads "restricted"; a clamped end prints the warning.
	now := time.Now().UTC()
	start := now.AddDate(0, 0, -10).Format(time.DateOnly)
	end := now.AddDate(0, 0, 30).Format(time.DateOnly)
	stdout, stderr, err := env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindOrganicLandingPages, "--start", start, "--end", end)
	if err != nil {
		t.Fatalf("ga4 report organic_landing_pages: %v (stderr=%s)", err, stderr)
	}
	if !regexp.MustCompile(`(?m)^example\.com\s+/p0\s+.*\brestricted\b`).MatchString(stdout) {
		t.Fatalf("ga4 report text lacks a restricted keyEvents cell:\n%s", stdout)
	}
	if !regexp.MustCompile(`(?m)^warnings: .*\bend_date_clamped\b`).MatchString(stdout) {
		t.Fatalf("ga4 report text lacks the end_date_clamped warnings line:\n%s", stdout)
	}
	if !strings.Contains(stdout, "limited_data:") || !strings.Contains(stdout, "restricted_metrics=keyEvents") {
		t.Fatalf("ga4 report text lacks the limited-data notice:\n%s", stdout)
	}

	// JSON is the REST DTO.
	stdout, stderr, err = env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindOrganicLandingPages, "--limit", "1", "--format", "json")
	if err != nil {
		t.Fatalf("ga4 report json: %v (stderr=%s)", err, stderr)
	}
	var tab struct {
		Source         string `json:"source"`
		Kind           string `json:"kind"`
		Rows           []ga4.Row
		Request        ga4.ResolvedRequest `json:"request"`
		PageInfo       ga4.PageInfo        `json:"page_info"`
		ReportMetadata map[string]any      `json:"report_metadata"`
	}
	if err := json.Unmarshal([]byte(stdout), &tab); err != nil {
		t.Fatalf("decode ga4 report json: %v (stdout=%q)", err, stdout)
	}
	if hl, ok := tab.ReportMetadata["has_limited_data"].(bool); !ok || !hl {
		t.Fatalf("ga4 report json report_metadata = %v, want has_limited_data true", tab.ReportMetadata)
	}
	if tab.Source != "ga4" || tab.Kind != ga4.KindOrganicLandingPages || tab.Request.Limit != 1 || tab.Request.Channel != ga4.ChannelOrganicSearch || len(tab.Rows) != 1 || !tab.PageInfo.HasMore {
		t.Fatalf("ga4 report json = %+v, want one organic row with has_more", tab)
	}
	if !strings.Contains(stdout, `"keyEvents": null`) {
		t.Fatalf("ga4 report json must keep restricted keyEvents as null:\n%s", stdout)
	}
	stdout, _, err = env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindOrganicLandingPages, "--limit", "1")
	if err != nil {
		t.Fatalf("ga4 report --limit 1 text: %v", err)
	}
	if !strings.Contains(stdout, "rows: 1 of 2") || !strings.Contains(stdout, "has_more: true (next page: --offset 1)") {
		t.Fatalf("ga4 report --limit 1 text lacks the paging notice:\n%s", stdout)
	}

	// Text comparison: sign_up has no previous side, so it reads the em dash.
	stdout, stderr, err = env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindKeyEvents,
		"--breakdown", ga4.BreakdownEvent, "--compare-previous", "--start", ga4CLICurStart, "--end", ga4CLICurEnd, "--channel", ga4.ChannelAll)
	if err != nil {
		t.Fatalf("ga4 report key_events compare: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "comparison: previous 2026-09-24..2026-09-30") {
		t.Fatalf("ga4 report comparison header missing:\n%s", stdout)
	}
	signUp := regexp.MustCompile(`(?m)^sign_up\s.*$`).FindAllString(stdout, -1)
	if len(signUp) != 2 || strings.Count(signUp[1], ga4CLIEmDash) < 2 || !strings.Contains(signUp[1], "restricted") {
		t.Fatalf("ga4 report comparison sign_up rows = %q, want an absent previous side as %q and restricted keyEvents:\n%s", signUp, ga4CLIEmDash, stdout)
	}

	// organic_overview runs without --limit or --offset and prints raw trend periods.
	stdout, stderr, err = env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindOrganicOverview, "--trend", ga4.TrendWeekly)
	if err != nil {
		t.Fatalf("ga4 report organic_overview: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"kind: organic_overview", "trend: weekly", "yearWeek-0", "sessions", "restricted"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("ga4 report organic_overview text lacks %q:\n%s", want, stdout)
		}
	}
	stdout, stderr, err = env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindOrganicOverview, "--format", "json")
	if err != nil {
		t.Fatalf("ga4 report organic_overview json: %v (stderr=%s)", err, stderr)
	}
	var overview ga4.OverviewReport
	if err := json.Unmarshal([]byte(stdout), &overview); err != nil {
		t.Fatalf("decode organic_overview: %v", err)
	}
	if overview.Request.Channel != ga4.ChannelOrganicSearch || overview.Request.Trend != ga4.TrendDaily || overview.Request.PreviousEndDate == "" {
		t.Fatalf("organic_overview request echo = %+v", overview.Request)
	}

	// measurement_health renders the stream table and its issues.
	stdout, stderr, err = env.run(t, "ga4", "report", "--project", projectID, "--kind", ga4.KindMeasurementHealth)
	if err != nil {
		t.Fatalf("ga4 report measurement_health: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"kind: measurement_health", ga4CLIProperty + "/dataStreams/7", "https://example.com", "issue ["} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("ga4 report measurement_health text lacks %q:\n%s", want, stdout)
		}
	}
	assertNoDocsFooter(t, "ga4 report", stdout, stderr)
	assertNoFirstPartySecrets(t, "ga4 report", stdout, stderr)
}

func TestCLIGA4_OpportunitiesSharesRunner(t *testing.T) {
	env, fake := newFPCGA4Env(t)
	projectID := env.createProject(t, "GA4 Opportunities", "example.com")
	env.authorizeService(t, google.ProviderBoth, "--project", projectID)
	if _, stderr, err := env.run(t, "gsc", "sites", "--project", projectID, "--bind", fpcSite); err != nil {
		t.Fatalf("gsc sites --bind: %v (stderr=%s)", err, stderr)
	}

	// GA4 connected but no property bound: Mode B by default, exit 3 when strict.
	stdout, stderr, err := env.run(t, "ga4", "opportunities", "--project", projectID, "--format", "json")
	if err != nil {
		t.Fatalf("ga4 opportunities unbound: %v (stderr=%s)", err, stderr)
	}
	var opp struct {
		Scoring struct {
			GA4Connected     bool `json:"ga4_connected"`
			ScoreDataLimited bool `json:"score_data_limited"`
		} `json:"scoring"`
		Request map[string]any `json:"request"`
	}
	if err := json.Unmarshal([]byte(stdout), &opp); err != nil {
		t.Fatalf("decode ga4 opportunities: %v (stdout=%q)", err, stdout)
	}
	if opp.Scoring.GA4Connected {
		t.Fatalf("ga4 opportunities unbound scoring = %+v, want ga4_connected false", opp.Scoring)
	}
	before := fake.calls.Load()
	_, _, err = env.run(t, "ga4", "opportunities", "--project", projectID, "--require-ga4")
	wantExit(t, "ga4 opportunities --require-ga4 unbound", err, 3)
	wantNoGA4Calls(t, "ga4 opportunities --require-ga4 unbound", fake, before)
	_, _, err = env.run(t, "ga4", "opportunities", "--project", projectID, "--limit", "101")
	wantExit(t, "ga4 opportunities --limit 101", err, 2)

	stdout, _, err = env.run(t, "ga4", "opportunities", "--project", projectID)
	if err != nil {
		t.Fatalf("ga4 opportunities unbound text: %v", err)
	}
	if !regexp.MustCompile(`(?m)\bgsc_time_zone: America/Los_Angeles\s+ga4_time_zone: -`).MatchString(stdout) ||
		!strings.Contains(stdout, "score_data_limited: false") {
		t.Fatalf("ga4 opportunities unbound text lacks time zones or score_data_limited:\n%s", stdout)
	}

	// Bound: Mode A with restricted keyEvents limits the score data.
	if _, stderr, err := env.run(t, "ga4", "properties", "--project", projectID, "--bind", ga4CLIProperty); err != nil {
		t.Fatalf("ga4 properties --bind: %v (stderr=%s)", err, stderr)
	}
	ga4Text, stderr, err := env.run(t, "ga4", "opportunities", "--project", projectID, "--limit", "2", "--refresh")
	if err != nil {
		t.Fatalf("ga4 opportunities bound: %v (stderr=%s)", err, stderr)
	}
	gscText, stderr, err := env.run(t, "gsc", "opportunities", "--project", projectID, "--limit", "2", "--refresh")
	if err != nil {
		t.Fatalf("gsc opportunities bound: %v (stderr=%s)", err, stderr)
	}
	if ga4Text != gscText {
		t.Fatalf("ga4 opportunities stdout differs from gsc opportunities:\nga4:\n%s\ngsc:\n%s", ga4Text, gscText)
	}
	for _, want := range []string{"ga4_connected: true", "score_data_limited: true", "ga4_time_zone: " + ga4CLITimeZone, "gsc_time_zone: America/Los_Angeles"} {
		if !strings.Contains(ga4Text, want) {
			t.Fatalf("ga4 opportunities bound text lacks %q:\n%s", want, ga4Text)
		}
	}

	stdout, _, err = env.run(t, "ga4", "opportunities", "--project", projectID, "--require-ga4", "--format", "json")
	if err != nil {
		t.Fatalf("ga4 opportunities --require-ga4 bound: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &opp); err != nil {
		t.Fatalf("decode bound ga4 opportunities: %v", err)
	}
	if !opp.Scoring.GA4Connected || !opp.Scoring.ScoreDataLimited || opp.Request["ga4_time_zone"] != ga4CLITimeZone {
		t.Fatalf("ga4 opportunities bound json scoring=%+v request=%v, want Mode A, score_data_limited and the property time zone", opp.Scoring, opp.Request)
	}
	assertNoDocsFooter(t, "ga4 opportunities", ga4Text, stdout)
	assertNoFirstPartySecrets(t, "ga4 opportunities", ga4Text, gscText, stdout)
}
