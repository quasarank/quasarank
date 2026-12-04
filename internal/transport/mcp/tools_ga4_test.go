package mcptransport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

const (
	ga4ToolsAccount  = "acct-1"
	ga4ToolsProperty = "properties/123456"
	ga4ToolsRunPath  = "/v1beta/properties/123456:runReport"
	ga4ToolsVendor   = "ga4"
)

// ga4ToolNames lists the 11 ga4 tools in GA4Tools catalog order.
var ga4ToolNames = []string{
	"list_google_analytics_properties",
	"set_google_analytics_property",
	"get_google_analytics_organic_landing_pages",
	"get_google_analytics_page_performance",
	"get_google_analytics_key_events",
	"get_search_opportunities",
	"get_google_analytics_organic_overview",
	"get_google_analytics_traffic_acquisition",
	"get_google_analytics_measurement_health",
	"get_google_analytics_site_search",
	"get_google_analytics_audience_breakdown",
}

// ga4ReadOnlyAnn is the annotation set of the 10 read-only ga4 tools.
var ga4ReadOnlyAnn = ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true}

// ga4SetPropertyAnn is the set_google_analytics_property annotation set.
var ga4SetPropertyAnn = ToolAnnotations{DestructiveHint: true, IdempotentHint: true, OpenWorldHint: true}

// ---------------------------------------------------------------------------
// Fakes.

// ga4RunRequest is the part of a runReport body the Data API fake reads.
type ga4RunRequest struct {
	DateRanges []struct {
		StartDate string `json:"startDate"`
		EndDate   string `json:"endDate"`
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

func (r ga4RunRequest) startDate() string {
	if len(r.DateRanges) == 0 {
		return ""
	}
	return r.DateRanges[0].StartDate
}

// ga4FakeRow is one scripted row; a missing dimension is "" and a missing
// metric is "0".
type ga4FakeRow struct {
	dims    map[string]string
	metrics map[string]string
}

// ga4RunAnswer is a scripted runReport answer. rowCount 0 means len(rows).
type ga4RunAnswer struct {
	rows     []ga4FakeRow
	rowCount int
	metadata map[string]any
}

// ga4DataFake is a loopback GA4 Data API runReport endpoint that echoes the
// requested dimension and metric headers and fills the rows from a script,
// so parallel calls (the organic overview) are answered by their content
// rather than by arrival order.
type ga4DataFake struct {
	srv   *httptest.Server
	calls atomic.Int32

	mu     sync.Mutex
	script func(ga4RunRequest) ga4RunAnswer
}

func newGA4DataFake(t *testing.T) *ga4DataFake {
	t.Helper()
	f := &ga4DataFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *ga4DataFake) set(script func(ga4RunRequest) ga4RunAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = script
}

func (f *ga4DataFake) serve(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, ":runReport") {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`)
		return
	}
	var req ga4RunRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	script := f.script
	f.mu.Unlock()
	var ans ga4RunAnswer
	if script != nil {
		ans = script(req)
	}
	type header struct {
		Name string `json:"name"`
	}
	type value struct {
		Value string `json:"value"`
	}
	type row struct {
		DimensionValues []value `json:"dimensionValues"`
		MetricValues    []value `json:"metricValues"`
	}
	body := map[string]any{
		"kind":          "analyticsData#runReport",
		"propertyQuota": map[string]any{"tokensPerDay": map[string]any{"consumed": 3, "remaining": 199997}},
	}
	dimHeaders := make([]header, 0, len(req.Dimensions))
	for _, d := range req.Dimensions {
		dimHeaders = append(dimHeaders, header{d.Name})
	}
	metricHeaders := make([]header, 0, len(req.Metrics))
	for _, m := range req.Metrics {
		metricHeaders = append(metricHeaders, header{m.Name})
	}
	body["dimensionHeaders"] = dimHeaders
	body["metricHeaders"] = metricHeaders
	rows := make([]row, 0, len(ans.rows))
	for _, fr := range ans.rows {
		var out row
		for _, d := range req.Dimensions {
			out.DimensionValues = append(out.DimensionValues, value{fr.dims[d.Name]})
		}
		for _, m := range req.Metrics {
			v, ok := fr.metrics[m.Name]
			if !ok {
				v = "0"
			}
			out.MetricValues = append(out.MetricValues, value{v})
		}
		rows = append(rows, out)
	}
	body["rows"] = rows
	count := ans.rowCount
	if count == 0 {
		count = len(ans.rows)
	}
	body["rowCount"] = count
	if ans.metadata != nil {
		body["metadata"] = ans.metadata
	}
	_ = json.NewEncoder(w).Encode(body)
}

// countingGA4Repo counts BindGA4Property calls on the real repository.
type countingGA4Repo struct {
	ga4.ConnectionRepository
	binds atomic.Int32
}

func (r *countingGA4Repo) BindGA4Property(ctx context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error) {
	r.binds.Add(1)
	return r.ConnectionRepository.BindGA4Property(ctx, projectID, in)
}

// ga4LocalScorers routes opportunity scoring to the local 50/30/20 scorer.
type ga4LocalScorers struct{}

func (ga4LocalScorers) OpportunityScorer() domain.OpportunityScorer {
	return opportunities.NewLocalScorer()
}

func (ga4LocalScorers) StatusSnapshot() map[string]string {
	return map[string]string{domain.CapSearchOpportunityScorer: config.ModeLocal}
}

// ---------------------------------------------------------------------------
// Fixture.

type ga4FixtureOptions struct {
	clientID        string
	fallbackBaseURL string
	// scripted serves the GA4 Data API from a ga4DataFake instead of the
	// golden-cassette server, which keeps serving the Admin API.
	scripted bool
	// noCache disables the GA4 report and property caches.
	noCache bool
}

// ga4ToolsFixture wires the ga4 tool group through NewDefaultRegistry over a
// temporary SQLite database, the real Google, Search Console, GA4 and
// opportunity services, and loopback fakes.
type ga4ToolsFixture struct {
	ctx      context.Context
	clk      *fakeclock.Clock
	bundle   *db.Bundle
	projects *projects.Service
	ga4      *ga4.Service
	opps     *opportunities.Service
	reg      *Registry
	vendor   *dummyvendor.Server
	data     *ga4DataFake
	gscUp    *gscUpstream
	repo     *countingGA4Repo
}

func newGA4ToolsFixture(t *testing.T, o ga4FixtureOptions) *ga4ToolsFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	bundle, _ := openMCPSQLiteBundle(t)
	clk := fakeclock.New(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	gscUp := newGSCUpstream(t)
	gscUp.setAnalytics(func(_ string, body map[string]any) (int, string) {
		return http.StatusOK, gscOpportunityRows(body)
	})
	vendor := dummyvendor.New(t)
	projSvc := projects.NewService(bundle.Projects)
	googleSvc := google.NewService(google.ServiceOptions{
		OAuth:     config.GoogleOAuthConfig{ClientID: o.clientID},
		MasterKey: gscToolsMasterKey,
		Store:     bundle.GoogleConnections,
		Projects:  projSvc,
		Cache:     cache,
		HTTP:      netguard.NewTestClientAllowLoopback(),
		Endpoints: google.ClientOptions{
			AuthURL:     "https://accounts.example.com/o/oauth2/v2/auth",
			TokenURL:    gscUp.srv.URL + "/token",
			RevokeURL:   gscUp.srv.URL + "/revoke",
			UserinfoURL: gscUp.srv.URL + "/v1/userinfo",
			Timeout:     5 * time.Second,
		},
		Now: clk.Now,
	})
	gscSvc := gsc.NewService(gsc.ServiceOptions{
		Google: googleSvc,
		Cache:  cache,
		HTTP:   netguard.NewTestClientAllowLoopback(),
		Endpoints: gsc.Endpoints{
			WebmastersBaseURL: gscUp.srv.URL + "/webmasters/v3",
			InspectionBaseURL: gscUp.srv.URL + "/v1",
			Timeout:           5 * time.Second,
		},
		Now: clk.Now,
	})
	dataBase := vendor.URL() + "/v1beta"
	var data *ga4DataFake
	if o.scripted {
		data = newGA4DataFake(t)
		dataBase = data.srv.URL + "/v1beta"
	}
	ga4Cache := cache
	if o.noCache {
		ga4Cache = nil
	}
	repo := &countingGA4Repo{ConnectionRepository: bundle.GA4Connections}
	ga4Svc := ga4.NewService(ga4.ServiceOptions{
		Repo:     repo,
		Google:   googleSvc,
		Projects: projSvc,
		HTTP:     netguard.NewTestClientAllowLoopback(),
		Cache:    ga4Cache,
		Endpoints: ga4.Endpoints{
			AdminV1Beta:  vendor.URL() + "/v1beta",
			AdminV1Alpha: vendor.URL() + "/v1alpha",
			Data:         dataBase,
		},
		Now:             clk.Now,
		UpstreamTimeout: 5 * time.Second,
	})
	oppSvc, err := opportunities.NewService(gscSvc, ga4Svc, ga4LocalScorers{}, cache, opportunities.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opportunities.NewService: %v", err)
	}
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: projSvc},
		GA4ToolDeps:     GA4ToolDeps{GA4: ga4Svc, Opportunities: oppSvc},
		Logger:          discardLogger(),
		FallbackBaseURL: o.fallbackBaseURL,
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	return &ga4ToolsFixture{
		ctx: ctx, clk: clk, bundle: bundle, projects: projSvc, ga4: ga4Svc, opps: oppSvc, reg: reg,
		vendor: vendor, data: data, gscUp: gscUp, repo: repo,
	}
}

func (f *ga4ToolsFixture) newProject(t *testing.T) uuid.UUID {
	t.Helper()
	domainName := "example.com"
	p, err := f.projects.Create(f.ctx, projects.CreateProjectInput{Name: "GA4 tools " + uuid.NewString()[:8], Domain: &domainName})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return p.ID
}

// seed upserts a provider connection with sealed tokens; expired makes the
// access token stale, so the next call refreshes it.
func (f *ga4ToolsFixture) seed(t *testing.T, pid uuid.UUID, provider, scope string, expired bool) {
	t.Helper()
	access, err := config.EncryptSecretWithAAD(gscToolsMasterKey, "ga4-tools-access", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal access: %v", err)
	}
	refresh, err := config.EncryptSecretWithAAD(gscToolsMasterKey, "ga4-tools-refresh", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal refresh: %v", err)
	}
	expiresAt := f.clk.Now().Add(24 * time.Hour)
	if expired {
		expiresAt = f.clk.Now().Add(-time.Hour)
	}
	email := gscToolsEmail
	if _, err := f.bundle.GoogleConnections.UpsertConnection(f.ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: provider, GoogleAccountID: ga4ToolsAccount,
		AccountEmail: &email, AccessTokenEnc: access, RefreshTokenEnc: refresh,
		TokenExpiresAt: expiresAt, GrantedScopes: scope, Now: f.clk.Now(),
	}); err != nil {
		t.Fatalf("seed %s connection: %v", provider, err)
	}
}

// connectGA4 seeds a ga4 row; a non-empty property binds it, an empty one
// leaves property_id NULL.
func (f *ga4ToolsFixture) connectGA4(t *testing.T, pid uuid.UUID, property string, expired bool) {
	t.Helper()
	f.seed(t, pid, google.ProviderGA4, google.ScopeAnalyticsReadonly, expired)
	if property == "" {
		return
	}
	if _, err := f.bundle.GoogleConnections.BindGA4Property(f.ctx, pid, google.GA4PropertyBinding{
		PropertyID: property, DisplayName: "Acme Marketing Site", TimeZone: "America/New_York", CurrencyCode: "USD",
		Now: f.clk.Now(),
	}); err != nil {
		t.Fatalf("bind ga4 property: %v", err)
	}
}

// connectGSC seeds a gsc row bound to sc-domain:example.com.
func (f *ga4ToolsFixture) connectGSC(t *testing.T, pid uuid.UUID) {
	t.Helper()
	f.seed(t, pid, google.ProviderGSC, google.ScopeWebmastersReadonly, false)
	if _, err := f.bundle.GoogleConnections.BindGSCSite(f.ctx, pid, gscToolsSite, "siteOwner", f.clk.Now()); err != nil {
		t.Fatalf("bind gsc site: %v", err)
	}
}

func (f *ga4ToolsFixture) invoke(t *testing.T, ctx context.Context, tool string, args map[string]any) ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := f.reg.Invoke(ctx, tool, raw)
	if err != nil {
		t.Fatalf("Invoke(%s): %v", tool, err)
	}
	return out
}

func (f *ga4ToolsFixture) requireVendorCalls(t *testing.T, want int) {
	t.Helper()
	if got := len(f.vendor.Calls()); got != want {
		t.Fatalf("GA4 vendor calls = %d, want %d: %+v", got, want, f.vendor.Calls())
	}
}

// gscOpportunityRows answers a Search Analytics query with three pages of
// example.com in the opportunity position band.
func gscOpportunityRows(body map[string]any) string {
	dims, _ := body["dimensions"].([]any)
	positions := []float64{5.5, 9.2, 14.0}
	rows := make([]map[string]any, 0, len(positions))
	for i, pos := range positions {
		keys := make([]string, 0, len(dims))
		for _, d := range dims {
			if d == "page" {
				keys = append(keys, fmt.Sprintf("https://example.com/p%d", i))
			} else {
				keys = append(keys, fmt.Sprintf("%v %d", d, i))
			}
		}
		rows = append(rows, map[string]any{"keys": keys, "clicks": 40 - 10*i, "impressions": 4000 - 1000*i, "ctr": 0.01, "position": pos})
	}
	raw, _ := json.Marshal(map[string]any{"rows": rows})
	return string(raw)
}

// ga4Cassette loads one GA4 golden cassette.
func ga4Cassette(t *testing.T, name string) dummyvendor.Cassette {
	t.Helper()
	return dummyvendor.Load(t, ga4ToolsVendor, name)
}

// ga4AtRun retargets a golden error cassette at the bound property's runReport route.
func ga4AtRun(c dummyvendor.Cassette) dummyvendor.Cassette {
	c.Request.Method = http.MethodPost
	c.Request.Path = ga4ToolsRunPath
	c.Request.Query = nil
	c.Request.JSONFields = nil
	return c
}

// enqueueGA4Health scripts every Admin API call of one measurement_health run.
func enqueueGA4Health(t *testing.T, srv *dummyvendor.Server) {
	t.Helper()
	for _, name := range []string{
		"key-events-200", "custom-dimensions-200", "custom-metrics-200", "data-streams-200", "enhanced-measurement-200",
	} {
		srv.Enqueue(ga4Cassette(t, name))
	}
}

// ga4ArgsFor returns minimal valid arguments for every ga4 tool.
func ga4ArgsFor(pid uuid.UUID) map[string]map[string]any {
	p := pid.String()
	args := make(map[string]map[string]any, len(ga4ToolNames))
	for _, name := range ga4ToolNames {
		args[name] = map[string]any{"projectId": p}
	}
	args["set_google_analytics_property"]["propertyId"] = ga4ToolsProperty
	return args
}

// wantGA4Error asserts the direct GA4 error shape (cleanup D3): IsError with
// exactly {status:"error", code, message, actionUrl}.
func wantGA4Error(t *testing.T, label string, out ToolOutput, code, actionURL string) map[string]any {
	t.Helper()
	if !out.IsError {
		t.Fatalf("%s: IsError = false (%q), want a %s error", label, out.Text, code)
	}
	sc := genericMap(t, out.StructuredContent)
	keys := make([]string, 0, len(sc))
	for k := range sc {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"actionUrl", "code", "message", "status"}; !slices.Equal(keys, want) {
		t.Fatalf("%s: structured keys = %v, want %v (%v)", label, keys, want, sc)
	}
	if sc["status"] != "error" || sc["code"] != code || sc["actionUrl"] != actionURL {
		t.Fatalf("%s: structured = %v, want status error, code %s, actionUrl %s", label, sc, code, actionURL)
	}
	if msg, _ := sc["message"].(string); strings.TrimSpace(msg) == "" {
		t.Fatalf("%s: empty message", label)
	}
	if !strings.Contains(out.Text, actionURL) || !strings.Contains(out.Text, "(code: "+code+")") {
		t.Fatalf("%s: text %q does not name the action URL and code", label, out.Text)
	}
	return sc
}

func wantActionURL(base string, pid uuid.UUID) string {
	return base + "/projects/" + pid.String() + "/integrations"
}

func objectAt(t *testing.T, label string, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s = %#v, want a JSON object", label, v)
	}
	return m
}

func arrayAt(t *testing.T, label string, v any) []any {
	t.Helper()
	a, ok := v.([]any)
	if !ok {
		t.Fatalf("%s = %#v, want a JSON array", label, v)
	}
	return a
}

func inputProps(t *testing.T, def ToolDefinition) (map[string]any, []any) {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal(def.InputSchema, &schema); err != nil {
		t.Fatalf("%s: decode input schema: %v", def.Name, err)
	}
	props := objectAt(t, def.Name+" properties", schema["properties"])
	req, _ := schema["required"].([]any)
	return props, req
}

func propKeys(props map[string]any) []string {
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ---------------------------------------------------------------------------
// Tests.

func TestGA4Tools_ElevenToolsMetadataAndSchemas(t *testing.T) {
	slice := GA4Tools(GA4ToolDeps{}, nil)
	if got := defNames(slice); !slices.Equal(got, ga4ToolNames) {
		t.Fatalf("GA4Tools order = %v, want %v", got, ga4ToolNames)
	}
	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	listed := reg.List(ListOptions{Groups: []string{"ga4"}, IncludeWidgets: true})
	want := slices.Clone(ga4ToolNames)
	slices.Sort(want)
	if got := defNames(listed); !slices.Equal(got, want) {
		t.Fatalf("ga4 group = %v, want %v", got, want)
	}

	paged := []string{
		"get_google_analytics_organic_landing_pages", "get_google_analytics_page_performance", "get_google_analytics_key_events",
		"get_google_analytics_traffic_acquisition", "get_google_analytics_site_search", "get_google_analytics_audience_breakdown",
	}
	locked := []string{
		"get_google_analytics_organic_landing_pages", "get_google_analytics_organic_overview",
		"get_google_analytics_traffic_acquisition", "get_google_analytics_site_search",
	}
	channelTools := []string{"get_google_analytics_page_performance", "get_google_analytics_key_events", "get_google_analytics_audience_breakdown"}
	wantProps := map[string][]string{
		"list_google_analytics_properties":           {"projectId"},
		"set_google_analytics_property":              {"ga4AccountId", "projectId", "propertyId"},
		"get_google_analytics_organic_landing_pages": {"endDate", "limit", "offset", "projectId", "startDate"},
		"get_google_analytics_page_performance":      {"channel", "endDate", "includeDate", "limit", "offset", "projectId", "startDate"},
		"get_google_analytics_key_events":            {"breakdown", "channel", "comparePreviousPeriod", "endDate", "limit", "offset", "projectId", "startDate"},
		"get_search_opportunities":                   {"endDate", "limit", "projectId", "startDate"},
		"get_google_analytics_organic_overview":      {"endDate", "projectId", "startDate", "trend"},
		"get_google_analytics_traffic_acquisition":   {"breakdown", "comparePreviousPeriod", "endDate", "limit", "offset", "projectId", "startDate"},
		"get_google_analytics_measurement_health":    {"projectId"},
		"get_google_analytics_site_search":           {"endDate", "limit", "offset", "projectId", "startDate"},
		"get_google_analytics_audience_breakdown":    {"breakdown", "channel", "comparePreviousPeriod", "endDate", "limit", "offset", "projectId", "startDate"},
	}
	wantBreakdowns := map[string][]any{
		"get_google_analytics_key_events":          {"event", "event_and_landing_page"},
		"get_google_analytics_traffic_acquisition": {"channel_group", "source_medium", "campaign"},
		"get_google_analytics_audience_breakdown":  {"device", "country", "new_vs_returning"},
	}

	for _, def := range listed {
		if def.Group != "ga4" || !def.RequiresProjectID || def.IsWidget || def.WidgetSource {
			t.Errorf("%s: group %q RequiresProjectID %v IsWidget %v WidgetSource %v", def.Name, def.Group, def.RequiresProjectID, def.IsWidget, def.WidgetSource)
		}
		wantAnn, wantWrite := ga4ReadOnlyAnn, false
		if def.Name == "set_google_analytics_property" {
			wantAnn, wantWrite = ga4SetPropertyAnn, true
		}
		if def.Annotations == nil || *def.Annotations != wantAnn || def.IsWrite != wantWrite {
			t.Errorf("%s: annotations %+v IsWrite %v, want %+v and %v", def.Name, def.Annotations, def.IsWrite, wantAnn, wantWrite)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", def.Name)
		}
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: %v", def.Name, err)
		}
		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)

		props, required := inputProps(t, def)
		if got := propKeys(props); !slices.Equal(got, wantProps[def.Name]) {
			t.Errorf("%s: input properties = %v, want %v", def.Name, got, wantProps[def.Name])
		}
		if !slices.Contains(required, any("projectId")) {
			t.Errorf("%s: projectId is not required", def.Name)
		}
		if slices.Contains(paged, def.Name) {
			limit := objectAt(t, def.Name+" limit", props["limit"])
			offset := objectAt(t, def.Name+" offset", props["offset"])
			if limit["minimum"] != float64(1) || limit["maximum"] != float64(1000) || limit["default"] != float64(100) {
				t.Errorf("%s: limit = %v, want 1..1000 default 100", def.Name, limit)
			}
			if offset["minimum"] != float64(0) || offset["default"] != float64(0) {
				t.Errorf("%s: offset = %v, want >= 0 default 0", def.Name, offset)
			}
		}
		if slices.Contains(locked, def.Name) {
			if _, ok := props["channel"]; ok {
				t.Errorf("%s: locked-channel tool exposes a channel input", def.Name)
			}
		}
		if slices.Contains(channelTools, def.Name) {
			ch := objectAt(t, def.Name+" channel", props["channel"])
			if !reflect.DeepEqual(ch["enum"], []any{"organic_search", "all"}) || ch["default"] != "organic_search" {
				t.Errorf("%s: channel = %v, want enum organic_search|all default organic_search", def.Name, ch)
			}
		}
		if bd, ok := wantBreakdowns[def.Name]; ok {
			got := objectAt(t, def.Name+" breakdown", props["breakdown"])
			if !reflect.DeepEqual(got["enum"], bd) || got["default"] != bd[0] {
				t.Errorf("%s: breakdown = %v, want enum %v default %v", def.Name, got, bd, bd[0])
			}
		}
		for _, name := range []string{"startDate", "endDate"} {
			if p, ok := props[name]; ok && objectAt(t, def.Name+" "+name, p)["pattern"] != gscDatePattern {
				t.Errorf("%s: %s pattern = %v, want YYYY-MM-DD", def.Name, name, p)
			}
		}
	}

	byName := make(map[string]ToolDefinition, len(listed))
	for _, def := range listed {
		byName[def.Name] = def
	}
	opp, _ := inputProps(t, byName["get_search_opportunities"])
	if limit := objectAt(t, "opportunities limit", opp["limit"]); limit["minimum"] != float64(1) || limit["maximum"] != float64(100) || limit["default"] != float64(50) {
		t.Errorf("get_search_opportunities limit = %v, want 1..100 default 50", limit)
	}
	if _, ok := opp["requireGA4"]; ok {
		t.Error("get_search_opportunities exposes requireGA4")
	}
	set, setRequired := inputProps(t, byName["set_google_analytics_property"])
	if p := objectAt(t, "propertyId", set["propertyId"]); p["pattern"] != "^properties/[0-9]+$" {
		t.Errorf("propertyId = %v, want pattern ^properties/[0-9]+$", p)
	}
	if !slices.Contains(setRequired, any("propertyId")) || slices.Contains(setRequired, any("ga4AccountId")) {
		t.Errorf("set_google_analytics_property required = %v, want propertyId and not ga4AccountId", setRequired)
	}
	ov, _ := inputProps(t, byName["get_google_analytics_organic_overview"])
	if tr := objectAt(t, "trend", ov["trend"]); !reflect.DeepEqual(tr["enum"], []any{"daily", "weekly"}) || tr["default"] != "daily" {
		t.Errorf("overview trend = %v, want enum daily|weekly default daily", tr)
	}
	pp, _ := inputProps(t, byName["get_google_analytics_page_performance"])
	if inc := objectAt(t, "includeDate", pp["includeDate"]); inc["type"] != "boolean" || inc["default"] != false {
		t.Errorf("includeDate = %v, want boolean default false", inc)
	}

	// The locked-channel tools reject a channel before any service call,
	// so the unwired registry answers input_validation.
	pid := uuid.NewString()
	for _, name := range locked {
		raw, _ := json.Marshal(map[string]any{"projectId": pid, "channel": "all"})
		out, err := reg.Invoke(context.Background(), name, raw)
		if err != nil {
			t.Fatalf("Invoke(%s): %v", name, err)
		}
		if code := errorCode(t, out); code != "input_validation" {
			t.Errorf("%s with channel: code = %q, want input_validation (%q)", name, code, out.Text)
		}
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"set_google_analytics_property", map[string]any{"projectId": pid, "propertyId": "properties/abc"}},
		{"get_google_analytics_organic_landing_pages", map[string]any{"projectId": pid, "limit": 1001}},
		{"get_google_analytics_organic_landing_pages", map[string]any{"projectId": pid, "offset": -1}},
		{"get_google_analytics_organic_landing_pages", map[string]any{"projectId": pid, "startDate": "11/01/2026"}},
		{"get_google_analytics_key_events", map[string]any{"projectId": pid, "breakdown": "page"}},
		{"get_google_analytics_page_performance", map[string]any{"projectId": pid, "channel": "paid"}},
		{"get_google_analytics_organic_overview", map[string]any{"projectId": pid, "limit": 10}},
		{"get_search_opportunities", map[string]any{"projectId": pid, "limit": 101}},
		{"get_search_opportunities", map[string]any{"projectId": pid, "requireGA4": false}},
		{"get_google_analytics_measurement_health", map[string]any{"projectId": pid, "startDate": "2026-11-01"}},
	} {
		raw, _ := json.Marshal(tc.args)
		out, err := reg.Invoke(context.Background(), tc.tool, raw)
		if err != nil {
			t.Fatalf("Invoke(%s): %v", tc.tool, err)
		}
		if code := errorCode(t, out); code != "input_validation" {
			t.Errorf("%s %v: code = %q, want input_validation (%q)", tc.tool, tc.args, code, out.Text)
		}
	}
}

func TestGA4Tools_DirectErrorOutputsWithActionURL(t *testing.T) {
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client"})
	ctx := gscToolsCtx() // BaseURL "http://127.0.0.1:7810/"

	t.Run("not_connected", func(t *testing.T) {
		pid := f.newProject(t)
		f.connectGSC(t, pid) // get_search_opportunities is strict: no GA4 row is not_connected
		args := ga4ArgsFor(pid)
		for _, name := range ga4ToolNames {
			wantGA4Error(t, name, f.invoke(t, ctx, name, args[name]), "not_connected", wantActionURL(gscToolsBaseURL, pid))
		}
	})

	t.Run("property_not_selected", func(t *testing.T) {
		pid := f.newProject(t)
		f.connectGSC(t, pid)
		f.connectGA4(t, pid, "", false)
		args := ga4ArgsFor(pid)
		for _, name := range ga4ToolNames {
			if name == "list_google_analytics_properties" || name == "set_google_analytics_property" {
				continue // listing and binding need no bound property
			}
			sc := wantGA4Error(t, name, f.invoke(t, ctx, name, args[name]), "property_not_selected", wantActionURL(gscToolsBaseURL, pid))
			if name != "get_search_opportunities" && !strings.Contains(sc["message"].(string), "set_google_analytics_property") {
				t.Errorf("%s: message %q does not point at set_google_analytics_property", name, sc["message"])
			}
		}
	})
	f.requireVendorCalls(t, 0)

	pid := f.newProject(t)
	f.connectGA4(t, pid, ga4ToolsProperty, false)
	landing := map[string]any{"projectId": pid.String()}
	for _, tc := range []struct {
		code     string
		cassette dummyvendor.Cassette
		contains string
	}{
		{"api_disabled", ga4Cassette(t, "service-disabled-403"), "Google Analytics Data API"},
		{"property_inaccessible", ga4AtRun(ga4Cassette(t, "permission-denied-403")), "Analytics property"},
		// Last: an upstream 401 blocks the grant.
		{"requires_reconnect", ga4AtRun(ga4Cassette(t, "unauthenticated-401")), "Reconnect Google"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f.vendor.Enqueue(tc.cassette)
			sc := wantGA4Error(t, tc.code, f.invoke(t, ctx, "get_google_analytics_organic_landing_pages", landing), tc.code, wantActionURL(gscToolsBaseURL, pid))
			if !strings.Contains(sc["message"].(string), tc.contains) {
				t.Fatalf("%s: message %q does not contain %q", tc.code, sc["message"], tc.contains)
			}
		})
	}
	f.requireVendorCalls(t, 3)

	t.Run("auth_config_missing", func(t *testing.T) {
		g := newGA4ToolsFixture(t, ga4FixtureOptions{})
		gp := g.newProject(t)
		g.connectGA4(t, gp, ga4ToolsProperty, true)
		wantGA4Error(t, "auth_config_missing", g.invoke(t, ctx, "get_google_analytics_organic_landing_pages", map[string]any{"projectId": gp.String()}),
			"auth_config_missing", wantActionURL(gscToolsBaseURL, gp))
		g.requireVendorCalls(t, 0)
	})

	t.Run("no base URL anywhere", func(t *testing.T) {
		np := f.newProject(t)
		out := f.invoke(t, context.Background(), "list_google_analytics_properties", map[string]any{"projectId": np.String()})
		wantGA4Error(t, "stdio default", out, "not_connected", "http://127.0.0.1:7810/projects/"+np.String()+"/integrations")
	})

	t.Run("quota_exhausted", func(t *testing.T) {
		f.vendor.Enqueue(ga4Cassette(t, "quota-429"))
		qp := f.newProject(t)
		f.connectGA4(t, qp, ga4ToolsProperty, false)
		out := f.invoke(t, ctx, "get_google_analytics_organic_landing_pages", map[string]any{"projectId": qp.String()})
		if code := errorCode(t, out); code != "quota_exhausted" {
			t.Fatalf("code = %q, want quota_exhausted (%q)", code, out.Text)
		}
		sc := structured(t, out)
		if sc["retryAfterSeconds"] != 120 {
			t.Fatalf("retryAfterSeconds = %v, want 120", sc["retryAfterSeconds"])
		}
		if _, ok := sc["actionUrl"]; ok {
			t.Fatalf("quota_exhausted carries actionUrl: %v", sc)
		}
	})
}

func TestGA4Tools_ActionURLStdioAbsolute(t *testing.T) {
	const fallback = "http://127.0.0.1:17999"
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client", fallbackBaseURL: fallback + "/"})
	pid := f.newProject(t)
	args := map[string]any{"projectId": pid.String()}

	// A stdio call carries no base URL: the registry fallback makes it absolute.
	stdio := WithCaller(context.Background(), CallerInfo{Source: "mcp_stdio"})
	wantGA4Error(t, "stdio", f.invoke(t, stdio, "get_google_analytics_measurement_health", args), "not_connected", wantActionURL(fallback, pid))
	// The caller's base URL wins over the fallback.
	wantGA4Error(t, "http", f.invoke(t, gscToolsCtx(), "get_google_analytics_measurement_health", args), "not_connected", wantActionURL(gscToolsBaseURL, pid))

	// With neither, the default loopback port keeps it absolute.
	g := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client"})
	gp := g.newProject(t)
	wantGA4Error(t, "default", g.invoke(t, stdio, "get_google_analytics_measurement_health", map[string]any{"projectId": gp.String()}),
		"not_connected", fmt.Sprintf("http://127.0.0.1:%d/projects/%s/integrations", config.DefaultPort, gp))
}

func TestGA4Tools_NonConnectionErrorsUseMapToolError(t *testing.T) {
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client"})
	ctx := gscToolsCtx()
	pid := f.newProject(t)
	f.connectGA4(t, pid, ga4ToolsProperty, false)

	noAction := func(t *testing.T, label string, out ToolOutput, code string) map[string]any {
		t.Helper()
		if got := errorCode(t, out); got != code {
			t.Fatalf("%s: code = %q, want %s (%q)", label, got, code, out.Text)
		}
		sc := structured(t, out)
		for _, key := range []string{"actionUrl", "status"} {
			if _, ok := sc[key]; ok {
				t.Fatalf("%s: MapToolError output carries %s: %v", label, key, sc)
			}
		}
		return sc
	}

	f.vendor.Enqueue(ga4Cassette(t, "invalid-argument-400"))
	noAction(t, "report_incompatible", f.invoke(t, ctx, "get_google_analytics_organic_landing_pages", map[string]any{"projectId": pid.String()}), "report_incompatible")

	quota := ga4Cassette(t, "quota-429")
	quota.Response.Headers["Retry-After"] = "30"
	f.vendor.Enqueue(quota)
	sc := noAction(t, "quota", f.invoke(t, ctx, "get_google_analytics_site_search", map[string]any{"projectId": pid.String()}), "quota_exhausted")
	if sc["retryAfterSeconds"] != 30 {
		t.Fatalf("retryAfterSeconds = %v, want 30", sc["retryAfterSeconds"])
	}
	f.requireVendorCalls(t, 2)

	// The service validates the report parameters (here compare_previous_period
	// on a breakdown that does not support it) with zero upstream calls.
	noAction(t, "validation", f.invoke(t, ctx, "get_google_analytics_key_events",
		map[string]any{"projectId": pid.String(), "breakdown": "event_and_landing_page", "comparePreviousPeriod": true}), "validation_error")
	noAction(t, "half range", f.invoke(t, ctx, "get_google_analytics_page_performance",
		map[string]any{"projectId": pid.String(), "startDate": "2026-11-01"}), "validation_error")
	noAction(t, "unknown project", f.invoke(t, ctx, "get_google_analytics_measurement_health",
		map[string]any{"projectId": uuid.NewString()}), "not_found")
	f.requireVendorCalls(t, 2)
}

func TestGA4Tools_SetPropertyAccountMismatch(t *testing.T) {
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client"})
	ctx := gscToolsCtx()
	pid := f.newProject(t)
	f.connectGA4(t, pid, "", false)

	out := f.invoke(t, ctx, "set_google_analytics_property",
		map[string]any{"projectId": pid.String(), "propertyId": ga4ToolsProperty, "ga4AccountId": "acct-other"})
	if code := errorCode(t, out); code != "validation_error" {
		t.Fatalf("mismatch code = %q, want validation_error (%q)", code, out.Text)
	}
	if n := f.repo.binds.Load(); n != 0 {
		t.Fatalf("BindGA4Property calls = %d, want 0", n)
	}
	f.requireVendorCalls(t, 0)
	conn, err := f.bundle.GoogleConnections.GetConnection(f.ctx, google.ProviderGA4, pid)
	if err != nil || conn.PropertyID != nil {
		t.Fatalf("after a mismatch the property = %v (err=%v), want NULL", conn.PropertyID, err)
	}

	// The listing marks nothing selected before the bind.
	f.vendor.Enqueue(ga4Cassette(t, "account-summaries-200"))
	out = f.invoke(t, ctx, "list_google_analytics_properties", map[string]any{"projectId": pid.String()})
	sc := structured(t, out)
	if out.IsError || sc["status"] != "ok" {
		t.Fatalf("list = %v (%q)", sc, out.Text)
	}
	props := arrayAt(t, "properties", sc["properties"])
	if len(props) != 3 {
		t.Fatalf("properties = %v, want 3", props)
	}
	for _, p := range props {
		item := objectAt(t, "property", p)
		if got := propKeys(item); !slices.Equal(got, []string{"accountDisplayName", "displayName", "isSelected", "propertyId"}) {
			t.Fatalf("property keys = %v", got)
		}
		if item["isSelected"] != false {
			t.Fatalf("unbound property %v is selected", item)
		}
	}
	if !strings.Contains(out.Text, "set_google_analytics_property") {
		t.Fatalf("unbound list text %q does not suggest set_google_analytics_property", out.Text)
	}

	// The matching account binds once, and the listing then marks it.
	f.vendor.Enqueue(ga4Cassette(t, "account-summaries-200"))
	f.vendor.Enqueue(ga4Cassette(t, "property-get-200"))
	out = f.invoke(t, ctx, "set_google_analytics_property",
		map[string]any{"projectId": pid.String(), "propertyId": ga4ToolsProperty, "ga4AccountId": ga4ToolsAccount})
	want := map[string]any{
		"status": "ok", "propertyId": ga4ToolsProperty, "propertyDisplayName": "Acme Marketing Site",
		"propertyTimeZone": "America/New_York", "propertyCurrencyCode": "USD",
	}
	if got := genericMap(t, out.StructuredContent); out.IsError || !reflect.DeepEqual(got, want) {
		t.Fatalf("bind = %v (%q), want %v", got, out.Text, want)
	}
	if n := f.repo.binds.Load(); n != 1 {
		t.Fatalf("BindGA4Property calls = %d, want 1", n)
	}
	if out.Meta["projectId"] != pid.String() {
		t.Fatalf("Meta = %v, want projectId %s", out.Meta, pid)
	}
	f.vendor.Enqueue(ga4Cassette(t, "account-summaries-200"))
	out = f.invoke(t, ctx, "list_google_analytics_properties", map[string]any{"projectId": pid.String()})
	selected := 0
	for _, p := range arrayAt(t, "properties", structured(t, out)["properties"]) {
		if item := objectAt(t, "property", p); item["isSelected"] == true {
			selected++
			if item["propertyId"] != ga4ToolsProperty {
				t.Fatalf("selected = %v, want %s", item, ga4ToolsProperty)
			}
		}
	}
	if selected != 1 || !strings.Contains(out.Text, "bound property: "+ga4ToolsProperty) {
		t.Fatalf("after bind selected = %d, text %q", selected, out.Text)
	}
	f.requireVendorCalls(t, 4)
}

func TestGA4Tools_TextFormattingAndHints(t *testing.T) {
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client", scripted: true})
	ctx := gscToolsCtx()
	pid := f.newProject(t)
	f.connectGA4(t, pid, ga4ToolsProperty, false)

	t.Run("restricted, limited data, clamped end date and paging", func(t *testing.T) {
		f.data.set(func(req ga4RunRequest) ga4RunAnswer {
			rows := make([]ga4FakeRow, 0, req.Limit)
			for i := range min(req.Limit, 100) {
				rows = append(rows, ga4FakeRow{
					dims:    map[string]string{"hostName": "www.example.com", "landingPage": fmt.Sprintf("/page-%03d", i)},
					metrics: map[string]string{"sessions": fmt.Sprint(500 - i), "engagementRate": "0.5", "keyEvents": "3"},
				})
			}
			return ga4RunAnswer{rows: rows, rowCount: 250, metadata: map[string]any{
				"subjectToThresholding": true,
				"schemaRestrictionResponse": map[string]any{"activeMetricRestrictions": []any{
					map[string]any{"metricName": "keyEvents", "restrictedMetricTypes": []any{"REVENUE_DATA"}},
				}},
			}}
		})
		out := f.invoke(t, ctx, "get_google_analytics_organic_landing_pages",
			map[string]any{"projectId": pid.String(), "startDate": "2026-11-20", "endDate": "2026-12-05", "limit": 100})
		if out.IsError {
			t.Fatalf("report failed: %q", out.Text)
		}
		// A restricted cell reads "restricted" in the rows table, never 0 or the absent dash.
		for _, want := range []string{"| restricted", "property's time zone", "subjectToThresholding", "restrictedMetrics", "nextOffset 100"} {
			if !strings.Contains(out.Text, want) {
				t.Errorf("text lacks %q:\n%s", want, out.Text)
			}
		}
		sc := genericMap(t, out.StructuredContent)
		if sc["status"] != "ok" || sc["kind"] != "organic_landing_pages" || sc["source"] != "ga4" {
			t.Fatalf("structured head = %v/%v/%v", sc["status"], sc["kind"], sc["source"])
		}
		if md := objectAt(t, "reportMetadata", sc["reportMetadata"]); md["hasLimitedData"] != true || md["subjectToThresholding"] != true {
			t.Fatalf("reportMetadata = %v", md)
		}
		if pi := objectAt(t, "pageInfo", sc["pageInfo"]); pi["hasMore"] != true || pi["nextOffset"] != float64(100) {
			t.Fatalf("pageInfo = %v", pi)
		}
		req := objectAt(t, "request", sc["request"])
		if req["endDate"] != "2026-12-01" || req["channel"] != "organic_search" {
			t.Fatalf("request = %v, want endDate clamped to 2026-12-01", req)
		}
		if _, ok := req["include_date"]; ok {
			t.Fatalf("request keeps a snake_case key: %v", req)
		}
		if !slices.Contains(arrayAt(t, "warnings", sc["warnings"]), any(ga4.WarnEndDateClamped)) {
			t.Fatalf("warnings = %v", sc["warnings"])
		}
		row := objectAt(t, "row", arrayAt(t, "rows", sc["rows"])[0])
		if dims := objectAt(t, "dimensions", row["dimensions"]); dims["landingPage"] != "/page-000" || dims["hostName"] != "www.example.com" {
			t.Fatalf("row dimensions = %v", dims)
		}
		if v, ok := objectAt(t, "metrics", row["metrics"])["keyEvents"]; !ok || v != nil {
			t.Fatalf("restricted keyEvents = %v (present %v), want null", v, ok)
		}
		if quota := objectAt(t, "quota", sc["quota"]); quota["tokensPerDay"] == nil {
			t.Fatalf("quota = %v, want GA4 propertyQuota verbatim", quota)
		}
		if out.Meta["projectId"] != pid.String() {
			t.Fatalf("Meta = %v, want projectId %s", out.Meta, pid)
		}
	})

	t.Run("empty organic report", func(t *testing.T) {
		f.data.set(func(ga4RunRequest) ga4RunAnswer { return ga4RunAnswer{} })
		out := f.invoke(t, ctx, "get_google_analytics_organic_landing_pages",
			map[string]any{"projectId": pid.String(), "startDate": "2026-10-01", "endDate": "2026-10-07"})
		for _, want := range []string{"get_google_analytics_traffic_acquisition", "get_google_analytics_measurement_health"} {
			if out.IsError || !strings.Contains(out.Text, want) {
				t.Fatalf("empty organic text lacks %q:\n%s", want, out.Text)
			}
		}
	})

	t.Run("comparison preview cap", func(t *testing.T) {
		f.data.set(func(req ga4RunRequest) ga4RunAnswer {
			rows := make([]ga4FakeRow, 0, 60)
			base := 1000
			if req.startDate() != "2026-11-01" {
				base = 800
			}
			for i := range 60 {
				rows = append(rows, ga4FakeRow{
					dims:    map[string]string{"sessionDefaultChannelGroup": fmt.Sprintf("Channel %02d", i)},
					metrics: map[string]string{"sessions": fmt.Sprint(base - i)},
				})
			}
			return ga4RunAnswer{rows: rows}
		})
		out := f.invoke(t, ctx, "get_google_analytics_traffic_acquisition",
			map[string]any{"projectId": pid.String(), "startDate": "2026-11-01", "endDate": "2026-11-28", "comparePreviousPeriod": true})
		if out.IsError {
			t.Fatalf("comparison failed: %q", out.Text)
		}
		if !strings.Contains(out.Text, "10 more rows in structuredContent") {
			t.Fatalf("comparison text lacks the overflow line:\n%s", out.Text)
		}
		// The rows table shows all 60 keys; the comparison preview only the first 50.
		if n := strings.Count(out.Text, "Channel 05"); n != 2 {
			t.Fatalf("Channel 05 appears %d times, want 2", n)
		}
		if n := strings.Count(out.Text, "Channel 55"); n != 1 {
			t.Fatalf("Channel 55 appears %d times, want 1", n)
		}
		sc := genericMap(t, out.StructuredContent)
		cmp := objectAt(t, "comparison", sc["comparison"])
		rows := arrayAt(t, "comparison rows", cmp["rows"])
		if len(rows) != 60 || cmp["previousStartDate"] != "2026-10-04" {
			t.Fatalf("comparison = %d rows, previousStartDate %v", len(rows), cmp["previousStartDate"])
		}
		first := objectAt(t, "comparison row", rows[0])
		if objectAt(t, "key", first["key"])["sessionDefaultChannelGroup"] != "Channel 00" {
			t.Fatalf("comparison key = %v", first["key"])
		}
		if _, ok := first["percentChange"]; !ok {
			t.Fatalf("comparison row lacks percentChange: %v", first)
		}
	})

	// At limit 1000 the rows table alone fills the text budget; the paging
	// hint, the comparison, the clamped endDate note and the limited-data
	// caveat must still reach a text-only client.
	t.Run("limit 1000 keeps hints and caveats", func(t *testing.T) {
		f.data.set(func(req ga4RunRequest) ga4RunAnswer {
			rows := make([]ga4FakeRow, 0, req.Limit)
			for i := range req.Limit {
				rows = append(rows, ga4FakeRow{
					dims:    map[string]string{"sessionDefaultChannelGroup": fmt.Sprintf("Channel %04d %s", i, strings.Repeat("x", 60))},
					metrics: map[string]string{"sessions": fmt.Sprint(5000 - i), "activeUsers": "40", "engagementRate": "0.5", "keyEvents": "3"},
				})
			}
			return ga4RunAnswer{rows: rows, rowCount: 2500, metadata: map[string]any{"subjectToThresholding": true}}
		})
		out := f.invoke(t, ctx, "get_google_analytics_traffic_acquisition", map[string]any{
			"projectId": pid.String(), "startDate": "2026-11-20", "endDate": "2026-12-05",
			"limit": 1000, "comparePreviousPeriod": true,
		})
		if out.IsError {
			t.Fatalf("report failed: %q", out.Text)
		}
		if n := utf8.RuneCountInString(out.Text); n > MCPTextCharBudget {
			t.Fatalf("text rune count = %d, want at most %d", n, MCPTextCharBudget)
		}
		for _, want := range []string{
			"nextOffset 1000",
			"Comparison with the previous period",
			"more rows in structuredContent",
			"property's time zone",
			"Limited data (hasLimitedData)",
			"subjectToThresholding",
		} {
			if !strings.Contains(out.Text, want) {
				t.Errorf("limit 1000 text lacks %q", want)
			}
		}
	})

	t.Run("overview session drop", func(t *testing.T) {
		f.data.set(func(req ga4RunRequest) ga4RunAnswer {
			if len(req.Dimensions) > 0 {
				return ga4RunAnswer{rows: []ga4FakeRow{
					{dims: map[string]string{"date": "20261101"}, metrics: map[string]string{"sessions": "40"}},
					{dims: map[string]string{"date": "20261102"}, metrics: map[string]string{"sessions": "30"}},
				}}
			}
			if req.startDate() == "2026-11-01" {
				return ga4RunAnswer{rows: []ga4FakeRow{{metrics: map[string]string{"sessions": "70", "keyEvents": "5"}}}}
			}
			return ga4RunAnswer{rows: []ga4FakeRow{{metrics: map[string]string{"sessions": "100", "keyEvents": "20"}}}}
		})
		out := f.invoke(t, ctx, "get_google_analytics_organic_overview",
			map[string]any{"projectId": pid.String(), "startDate": "2026-11-01", "endDate": "2026-11-28"})
		if out.IsError {
			t.Fatalf("overview failed: %q", out.Text)
		}
		for _, want := range []string{"Organic sessions dropped 30%", ga4.DiagKeyEventsSharpDecline} {
			if !strings.Contains(out.Text, want) {
				t.Errorf("overview text lacks %q:\n%s", want, out.Text)
			}
		}
		sc := genericMap(t, out.StructuredContent)
		req := objectAt(t, "request", sc["request"])
		if got := propKeys(req); !slices.Equal(got, []string{"channel", "endDate", "previousEndDate", "previousStartDate", "startDate", "trend"}) {
			t.Fatalf("overview request keys = %v", got)
		}
		if req["previousStartDate"] != "2026-10-04" || req["trend"] != "daily" {
			t.Fatalf("overview request = %v", req)
		}
		if cmp := objectAt(t, "comparison", sc["comparison"]); cmp["sessions"] != -0.3 {
			t.Fatalf("comparison = %v, want sessions -0.3", cmp)
		}
		if diags := arrayAt(t, "diagnostics", sc["diagnostics"]); len(diags) != 1 {
			t.Fatalf("diagnostics = %v", diags)
		}
		if _, ok := sc["reportMetadata"]; !ok {
			t.Fatalf("overview lacks reportMetadata: %v", sc)
		}
	})
}

func TestGA4Tools_SearchOpportunitiesStrictMode(t *testing.T) {
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client", scripted: true})
	ctx := gscToolsCtx()

	// R20-F8: no GA4 row is not_connected under MCP, while the same service
	// without require_ga4 (the REST default) falls back to Mode B.
	noRow := f.newProject(t)
	f.connectGSC(t, noRow)
	wantGA4Error(t, "no GA4 row", f.invoke(t, ctx, "get_search_opportunities", map[string]any{"projectId": noRow.String()}),
		"not_connected", wantActionURL(gscToolsBaseURL, noRow))
	modeB, err := f.opps.GetOpportunities(f.ctx, noRow, opportunities.Request{})
	if err != nil {
		t.Fatalf("optional-mode GetOpportunities: %v", err)
	}
	if modeB.Scoring.GA4Connected || !slices.Contains(modeB.Warnings, opportunities.WarningGA4NotConnectedFallback) {
		t.Fatalf("optional mode = %+v, want Mode B", modeB.Scoring)
	}

	// A row without a bound property is property_not_selected.
	unbound := f.newProject(t)
	f.connectGSC(t, unbound)
	f.connectGA4(t, unbound, "", false)
	wantGA4Error(t, "unbound GA4", f.invoke(t, ctx, "get_search_opportunities", map[string]any{"projectId": unbound.String()}),
		"property_not_selected", wantActionURL(gscToolsBaseURL, unbound))
	if n := f.data.calls.Load(); n != 0 {
		t.Fatalf("GA4 Data API calls = %d, want 0", n)
	}

	// Bound: GSC ranks /p0, /p1 and /p2; GA4 reports /p0 and /p1, so /p2 is
	// gsc_only and unscored.
	bound := f.newProject(t)
	f.connectGSC(t, bound)
	f.connectGA4(t, bound, ga4ToolsProperty, false)
	f.data.set(func(ga4RunRequest) ga4RunAnswer {
		return ga4RunAnswer{rows: []ga4FakeRow{
			{dims: map[string]string{"hostName": "example.com", "landingPage": "/p0"}, metrics: map[string]string{"sessions": "400", "engagementRate": "0.7", "keyEvents": "20", "sessionKeyEventRate": "0.05"}},
			{dims: map[string]string{"hostName": "example.com", "landingPage": "/p1"}, metrics: map[string]string{"sessions": "300", "engagementRate": "0.6", "keyEvents": "9", "sessionKeyEventRate": "0.03"}},
		}, metadata: map[string]any{"subjectToThresholding": true}}
	})
	out := f.invoke(t, ctx, "get_search_opportunities", map[string]any{"projectId": bound.String(), "limit": 10})
	if out.IsError {
		t.Fatalf("bound opportunities failed: %q", out.Text)
	}
	sc := genericMap(t, out.StructuredContent)
	scoring := objectAt(t, "scoring", sc["scoring"])
	if sc["status"] != "ok" || scoring["scoreDataLimited"] != true || scoring["ga4Connected"] != true {
		t.Fatalf("bound result status %v scoring %v", sc["status"], scoring)
	}
	if req := objectAt(t, "request", sc["request"]); req["requireGa4"] != true || req["ga4TimeZone"] != "America/New_York" {
		t.Fatalf("request = %v, want requireGa4 true", req)
	}
	coverage := objectAt(t, "coverage", sc["coverage"])
	if coverage["joinedPages"] != float64(2) || coverage["gscOnlyPages"] != float64(1) {
		t.Fatalf("coverage = %v", coverage)
	}
	unscored := ""
	for _, line := range strings.Split(out.Text, "\n") {
		if strings.Contains(line, "https://example.com/p2") {
			unscored = line
		}
	}
	if !strings.HasPrefix(unscored, emptyCell+" |") {
		t.Fatalf("unscored row line = %q, want a leading %q score:\n%s", unscored, emptyCell, out.Text)
	}
	if !strings.Contains(out.Text, "scoreDataLimited") {
		t.Fatalf("text does not flag scoreDataLimited:\n%s", out.Text)
	}
	if out.Meta["projectId"] != bound.String() {
		t.Fatalf("Meta = %v", out.Meta)
	}

	// GA4 bound with no organic landing pages while GSC has candidates.
	empty := f.newProject(t)
	f.connectGSC(t, empty)
	f.connectGA4(t, empty, ga4ToolsProperty, false)
	f.data.set(func(ga4RunRequest) ga4RunAnswer { return ga4RunAnswer{} })
	out = f.invoke(t, ctx, "get_search_opportunities", map[string]any{"projectId": empty.String()})
	if out.IsError {
		t.Fatalf("empty GA4 opportunities failed: %q", out.Text)
	}
	if !slices.Contains(arrayAt(t, "warnings", genericMap(t, out.StructuredContent)["warnings"]), any(opportunities.WarningGA4NoOrganicLandingPages)) ||
		!strings.Contains(out.Text, "GA4 returned no organic landing pages") {
		t.Fatalf("empty GA4 result lacks the ga4_no_organic_landing_pages hint:\n%s", out.Text)
	}
}

func TestSnakeToCamelKeys_PreservesDataMapKeys(t *testing.T) {
	in := map[string]any{
		"total_row_count": 2,
		"page_info":       map[string]any{"has_more": true, "next_offset": 100},
		"rows": []any{map[string]any{
			"dimensions": map[string]any{"customEvent:form_id": "demo_request", "landingPage": "/pricing"},
			"metrics":    map[string]any{"key_events_custom": 1, "keyEvents": nil},
		}},
		"quota": map[string]any{"tokens_per_day": map[string]any{"consumed": 1}},
		"comparison": map[string]any{
			"previous_start_date": "2026-10-04",
			"rows": []any{map[string]any{
				"key":            map[string]any{"session_source_medium": "google / organic"},
				"current":        map[string]any{"active_users": 3},
				"previous":       nil,
				"percent_change": map[string]any{"active_users": nil},
			}},
		},
		"custom_definitions": map[string]any{
			"dimensions": []any{map[string]any{"parameter_name": "form_id", "display_name": "Form"}},
		},
	}
	got, err := snakeToCamelKeys(in)
	if err != nil {
		t.Fatalf("snakeToCamelKeys: %v", err)
	}
	want := map[string]any{
		"totalRowCount": float64(2),
		"pageInfo":      map[string]any{"hasMore": true, "nextOffset": float64(100)},
		"rows": []any{map[string]any{
			"dimensions": map[string]any{"customEvent:form_id": "demo_request", "landingPage": "/pricing"},
			"metrics":    map[string]any{"key_events_custom": float64(1), "keyEvents": nil},
		}},
		"quota": map[string]any{"tokens_per_day": map[string]any{"consumed": float64(1)}},
		"comparison": map[string]any{
			"previousStartDate": "2026-10-04",
			"rows": []any{map[string]any{
				"key":           map[string]any{"session_source_medium": "google / organic"},
				"current":       map[string]any{"active_users": float64(3)},
				"previous":      nil,
				"percentChange": map[string]any{"active_users": nil},
			}},
		},
		"customDefinitions": map[string]any{
			"dimensions": []any{map[string]any{"parameterName": "form_id", "displayName": "Form"}},
		},
	}
	if g := generic(t, got); !reflect.DeepEqual(g, want) {
		gj, _ := json.MarshalIndent(g, "", "  ")
		t.Fatalf("snakeToCamelKeys =\n%s", gj)
	}
}

func TestFormatGA4MetricCell_RestrictedVersusAbsent(t *testing.T) {
	v := 0.73
	zero := 0.0
	metrics := map[string]*float64{"engagementRate": &v, "keyEvents": nil, "sessions": &zero}
	for name, want := range map[string]string{"engagementRate": "0.73", "keyEvents": "restricted", "sessions": "0", "activeUsers": emptyCell} {
		if got := formatGA4MetricCell(metrics, name); got != want {
			t.Errorf("formatGA4MetricCell(%s) = %q, want %q", name, got, want)
		}
	}
	if got := formatGA4MetricCell(nil, "sessions"); got != emptyCell {
		t.Errorf("formatGA4MetricCell(nil map) = %q, want %q", got, emptyCell)
	}
}

// ga4ParityScenario lists properties and runs measurement_health over one
// session, returning their structured content.
func ga4ParityScenario(t *testing.T, label string, cs *mcp.ClientSession, pid string) []any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := make([]any, 0, 2)
	for _, name := range []string{"list_google_analytics_properties", "get_google_analytics_measurement_health"} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"projectId": pid}})
		if err != nil {
			t.Fatalf("%s: CallTool(%s): %v", label, name, err)
		}
		if res.IsError {
			t.Fatalf("%s: CallTool(%s) IsError: %v", label, name, res.StructuredContent)
		}
		out = append(out, map[string]any{"tool": name, "structured": generic(t, res.StructuredContent)})
	}
	return out
}

func TestGA4Tools_TransportParity_InMemoryStdioHTTP(t *testing.T) {
	f := newGA4ToolsFixture(t, ga4FixtureOptions{clientID: "ga4-tools-client", noCache: true})
	pid := f.newProject(t)
	f.connectGA4(t, pid, ga4ToolsProperty, false)
	script := func() {
		f.vendor.Enqueue(ga4Cassette(t, "account-summaries-200"))
		enqueueGA4Health(t, f.vendor)
	}
	clientInfo := &mcp.Implementation{Name: "ga4-parity-client", Version: "1"}
	newServer := func(source string) *mcp.Server {
		return NewServer(f.reg, ServerOptions{Version: "0.7.0-parity", Source: source, BaseURL: gscToolsBaseURL, Logger: discardLogger()})
	}
	runs := map[string][]any{}

	script()
	runs["inmem"] = ga4ParityScenario(t, "inmem", connectInMemory(t, newServer(SourceStdio), mcp.NewClient(clientInfo, nil)), pid.String())

	{
		script()
		srv := newServer(SourceStdio)
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return srv.Run(context.Background(), &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: gscNopWriteCloser{stdout}})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			stdio.CloseStdin()
			cancel()
			t.Fatalf("stdio connect: %v", err)
		}
		runs["stdio"] = ga4ParityScenario(t, "stdio", cs, pid.String())
		stdio.CloseStdin()
		if err := stdio.Wait(10 * time.Second); err != nil {
			cancel()
			t.Fatalf("stdio wait: %v", err)
		}
		_ = cs.Close()
		cancel()
	}

	{
		script()
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newServer(SourceHTTP) },
			&mcp.StreamableHTTPOptions{JSONResponse: true, Logger: discardLogger()})
		mux := http.NewServeMux()
		mux.Handle("/mcp", handler)
		ts := httptest.NewServer(mux)
		defer ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: ts.Client()}, nil)
		if err != nil {
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		runs["http"] = ga4ParityScenario(t, "http", cs, pid.String())
		_ = cs.Close()
	}

	want := runs["inmem"]
	health := want[1].(map[string]any)["structured"].(map[string]any)
	summary := objectAt(t, "summary", health["summary"])
	for _, key := range []string{"webStreamCount", "otherStreamCount", "keyEventCount", "customDimensionCount", "customMetricCount", "issueCount"} {
		if _, ok := summary[key]; !ok {
			t.Fatalf("health summary lacks %s: %v", key, summary)
		}
	}
	defs := objectAt(t, "customDefinitions", health["customDefinitions"])
	dims := arrayAt(t, "custom dimensions", defs["dimensions"])
	if len(dims) == 0 {
		t.Fatalf("custom dimensions are empty: %v", defs)
	}
	if got := propKeys(objectAt(t, "custom definition", dims[0])); !slices.Equal(got, []string{"displayName", "parameterName", "scope"}) {
		t.Fatalf("custom definition keys = %v", got)
	}
	if health["status"] != "ok" || health["propertyId"] != ga4ToolsProperty {
		t.Fatalf("health = %v", health)
	}
	for _, label := range []string{"stdio", "http"} {
		if !reflect.DeepEqual(want, runs[label]) {
			w, _ := json.MarshalIndent(want, "", "  ")
			g, _ := json.MarshalIndent(runs[label], "", "  ")
			t.Fatalf("structured content differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
	}
	f.requireVendorCalls(t, 18)
}
