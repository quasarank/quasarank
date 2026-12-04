package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

// ---------------------------------------------------------------------------
// Fakes.

type fakeGSCReader struct {
	mu        sync.Mutex
	overviews []gsc.OverviewQuery
	queries   []gsc.PerformanceRequest
	overview  gsc.Overview
	result    gsc.PerformanceResult
	err       error
}

func (f *fakeGSCReader) GetConnectionSummary(context.Context, uuid.UUID) (gsc.ConnectionSummary, error) {
	return gsc.ConnectionSummary{}, errors.New("fakeGSCReader: GetConnectionSummary not expected")
}

func (f *fakeGSCReader) GetOverview(_ context.Context, _ uuid.UUID, q gsc.OverviewQuery) (gsc.Overview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.overviews = append(f.overviews, q)
	return f.overview, f.err
}

func (f *fakeGSCReader) QueryPerformance(_ context.Context, _ uuid.UUID, req gsc.PerformanceRequest) (gsc.PerformanceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, req)
	if f.err != nil {
		return gsc.PerformanceResult{}, f.err
	}
	res := f.result
	if res.SiteURL != "" && len(req.Dimensions) == 1 && req.Dimensions[0] == gsc.DimensionQuery && res.Rows == nil {
		res.Rows = []gsc.PerformanceRow{{Dimensions: map[string]string{"query": "q " + req.StartDate}, Impressions: 42}}
	}
	return res, nil
}

type fakeGA4Reader struct {
	report  ga4.OverviewReport
	err     error
	refresh []bool
}

func (f *fakeGA4Reader) GetConnectionSummary(context.Context, uuid.UUID) (ga4.ConnectionSummary, error) {
	return ga4.ConnectionSummary{}, errors.New("fakeGA4Reader: GetConnectionSummary not expected")
}

func (f *fakeGA4Reader) GetOrganicOverview(_ context.Context, _ uuid.UUID, refresh bool) (ga4.OverviewReport, error) {
	f.refresh = append(f.refresh, refresh)
	return f.report, f.err
}

type latestCall struct {
	projectID, configID uuid.UUID
	compare             string
}

// fakeRankService serves ListConfigs and GetLatestResults per project; every
// other rank.Service method panics through the nil embedded interface.
type fakeRankService struct {
	rank.Service
	configs     map[uuid.UUID][]rank.ConfigSummary
	latest      map[uuid.UUID]rank.LatestResultsResponse
	listCalls   []uuid.UUID
	latestCalls []latestCall
}

func (f *fakeRankService) ListConfigs(_ context.Context, projectID uuid.UUID) ([]rank.ConfigSummary, error) {
	f.listCalls = append(f.listCalls, projectID)
	return f.configs[projectID], nil
}

func (f *fakeRankService) GetLatestResults(_ context.Context, projectID, configID uuid.UUID, compare string) (rank.LatestResultsResponse, error) {
	f.latestCalls = append(f.latestCalls, latestCall{projectID, configID, compare})
	res, ok := f.latest[configID]
	if !ok || res.Config.ProjectID != projectID {
		return rank.LatestResultsResponse{}, fmt.Errorf("%w: rank config not found", domain.ErrNotFound)
	}
	res.Rows = slices.Clone(res.Rows)
	return res, nil
}

func jsonString(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return string(raw)
}

func rankFixtureConfig(projectID uuid.UUID, domainName string) rank.Config {
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	return rank.Config{
		ID: uuid.New(), ProjectID: projectID, Domain: domainName, CountryCode: "US", LocationCode: 2840,
		LanguageCode: "en", Devices: "both", SERPDepth: 20, ScheduleInterval: "manual", ScheduleTimezone: "UTC",
		IsActive: true, CreatedAt: created, UpdatedAt: created,
	}
}

// rankFixtureRows builds n keywords on both devices, desktop first.
func rankFixtureRows(n int) []rank.RankResultRow {
	rows := make([]rank.RankResultRow, 0, 2*n)
	for i := range n {
		id := uuid.New()
		pos := i + 1
		for _, dev := range []string{"desktop", "mobile"} {
			rows = append(rows, rank.RankResultRow{KeywordID: id, Keyword: fmt.Sprintf("kw %03d", i), Device: dev, Position: &pos, SERPFeatures: []string{}})
		}
	}
	return rows
}

// ---------------------------------------------------------------------------
// Dashboard adapters.

// TestGSCMetricsAdapter_WindowsUseDataLag pins R50-F5 and m9: KPIs come from
// GetOverview(last_28_days) with a nil position kept nil, and with now
// 2026-12-02 the recent window is 2026-11-23..2026-11-29 and the baseline
// 2026-10-26..2026-11-22, both ["query"] at rowLimit 25000.
func TestGSCMetricsAdapter_WindowsUseDataLag(t *testing.T) {
	clock := fakeclock.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	pid := uuid.New()
	reader := &fakeGSCReader{
		overview: gsc.Overview{
			Connected: true,
			Totals:    gsc.Totals{Clicks: 120, Impressions: 4500, CTR: 0.0267},
			StrikingDistance: []gsc.QueryPageRow{
				{Query: "crm", Page: "https://example.com/crm", Clicks: 3, Impressions: 900, CTR: 0.003, Position: 7.5},
			},
		},
		result: gsc.PerformanceResult{SiteURL: "sc-domain:example.com"},
	}
	adapter := newGSCMetricsAdapter(reader, clock.Now)

	kpis, err := adapter.ReadKPIs(context.Background(), pid)
	if err != nil {
		t.Fatalf("ReadKPIs: %v", err)
	}
	if len(reader.overviews) != 1 || reader.overviews[0].Range != gsc.PresetLast28Days || reader.overviews[0].Type != "" {
		t.Fatalf("GetOverview queries = %+v, want one last_28_days", reader.overviews)
	}
	if kpis.AvgPosition != nil {
		t.Fatalf("AvgPosition = %v, want nil when GSC reports none", *kpis.AvgPosition)
	}
	want := dashboard.GSCKPIs{
		Clicks: 120, Impressions: 4500, CTR: 0.0267,
		StrikingDistance: []dashboard.OpportunityItem{{Query: "crm", Page: "https://example.com/crm", Clicks: 3, Impressions: 900, Position: 7.5}},
	}
	if !reflect.DeepEqual(kpis, want) {
		t.Fatalf("KPIs = %+v, want %+v", kpis, want)
	}
	if raw := jsonString(t, dashboard.GSCSummary{AvgPosition: kpis.AvgPosition}); !strings.Contains(raw, `"avg_position":null`) {
		t.Fatalf("GSCSummary JSON = %s, want avg_position null", raw)
	}
	pos := 8.25
	reader.overview.Totals.Position = &pos
	if kpis, err = adapter.ReadKPIs(context.Background(), pid); err != nil || kpis.AvgPosition == nil || *kpis.AvgPosition != 8.25 {
		t.Fatalf("ReadKPIs with position = %+v, %v", kpis, err)
	}

	recent, baseline, err := adapter.ReadQueryImpressions(context.Background(), pid, dashboard.EmergingBaselineRowLimit)
	if err != nil {
		t.Fatalf("ReadQueryImpressions: %v", err)
	}
	if len(reader.queries) != 2 {
		t.Fatalf("QueryPerformance calls = %d, want 2", len(reader.queries))
	}
	byStart := map[string]gsc.PerformanceRequest{}
	for _, q := range reader.queries {
		byStart[q.StartDate] = q
	}
	for _, w := range []struct{ start, end string }{{"2026-11-23", "2026-11-29"}, {"2026-10-26", "2026-11-22"}} {
		q, ok := byStart[w.start]
		if !ok {
			t.Fatalf("no window starting %s in %+v", w.start, reader.queries)
		}
		if q.EndDate != w.end || q.RowLimit != 25000 || !slices.Equal(q.Dimensions, []string{"query"}) || q.DateRange != "" || len(q.Filters) != 0 {
			t.Fatalf("window %s request = %+v, want %s..%s, rowLimit 25000, [query]", w.start, q, w.start, w.end)
		}
	}
	if !reflect.DeepEqual(recent, []dashboard.EmergingQuery{{Query: "q 2026-11-23", Impressions: 42}}) ||
		!reflect.DeepEqual(baseline, []dashboard.EmergingQuery{{Query: "q 2026-10-26", Impressions: 42}}) {
		t.Fatalf("recent = %+v, baseline = %+v", recent, baseline)
	}

	reader.err = errors.New("upstream boom")
	if _, _, err := adapter.ReadQueryImpressions(context.Background(), pid, 10); err == nil {
		t.Fatal("ReadQueryImpressions swallowed an upstream error")
	}
	if _, err := adapter.ReadKPIs(context.Background(), pid); err == nil {
		t.Fatal("ReadKPIs swallowed an upstream error")
	}
}

// TestGA4OrganicAdapter_ReadsSessionsAndKeyEvents pins m8: current-period
// values round to int64 and an absent metric stays nil.
func TestGA4OrganicAdapter_ReadsSessionsAndKeyEvents(t *testing.T) {
	f64 := func(v float64) *float64 { return &v }
	reader := &fakeGA4Reader{report: ga4.OverviewReport{Current: map[string]*float64{"sessions": f64(1234), "keyEvents": nil}}}
	adapter := newGA4OrganicAdapter(reader)
	sessions, keyEvents, err := adapter.ReadOrganic(context.Background(), uuid.New())
	if err != nil || sessions == nil || *sessions != 1234 || keyEvents != nil {
		t.Fatalf("ReadOrganic = (%v, %v, %v), want (1234, nil, nil)", sessions, keyEvents, err)
	}
	if !slices.Equal(reader.refresh, []bool{false}) {
		t.Fatalf("GetOrganicOverview refresh = %v, want [false]", reader.refresh)
	}
	reader.report.Current = map[string]*float64{"sessions": f64(10.5), "keyEvents": f64(2.4)}
	sessions, keyEvents, err = adapter.ReadOrganic(context.Background(), uuid.New())
	if err != nil || *sessions != 11 || *keyEvents != 2 {
		t.Fatalf("rounded ReadOrganic = (%v, %v, %v), want (11, 2)", *sessions, *keyEvents, err)
	}
	reader.report.Current = map[string]*float64{}
	if sessions, keyEvents, _ = adapter.ReadOrganic(context.Background(), uuid.New()); sessions != nil || keyEvents != nil {
		t.Fatalf("missing metrics = (%v, %v), want nil", sessions, keyEvents)
	}
	reader.err = errors.New("ga4 down")
	if _, _, err := adapter.ReadOrganic(context.Background(), uuid.New()); err == nil {
		t.Fatal("ReadOrganic swallowed an error")
	}
}

// ---------------------------------------------------------------------------
// Embed sources.

// TestRankEmbedSource_UsesGetRankTrackerPayload proves the rank embed is the
// get_rank_tracker payload: the list form without a tracker, the 7d latest
// results with one, filtered by device before mapping and paged past 100 rows
// with a limit clamped to 1..200 (R50-F3).
func TestRankEmbedSource_UsesGetRankTrackerPayload(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	cfg := rankFixtureConfig(pid, "example.com")
	configs := []rank.ConfigSummary{{Config: cfg, KeywordCount: 130}}
	latest := rank.LatestResultsResponse{Config: cfg, ComparePeriod: "7d", Rows: rankFixtureRows(130)}
	svc := &fakeRankService{
		configs: map[uuid.UUID][]rank.ConfigSummary{pid: configs},
		latest:  map[uuid.UUID]rank.LatestResultsResponse{cfg.ID: latest},
	}
	src := newRankEmbedSource(svc)

	list, err := src.ReadRankOverview(ctx, pid, embeds.RankOverviewQuery{Device: "both", Limit: 100})
	if err != nil {
		t.Fatalf("list form: %v", err)
	}
	if got, want := jsonString(t, list), jsonString(t, mcptransport.RankTrackerStructuredContentPage(configs, nil, 0, 0)); got != want {
		t.Fatalf("list form = %s\nwant %s", got, want)
	}
	if len(svc.latestCalls) != 0 {
		t.Fatalf("list form read latest results: %+v", svc.latestCalls)
	}

	tid := cfg.ID
	full, err := src.ReadRankOverview(ctx, pid, embeds.RankOverviewQuery{TrackerID: &tid, Device: "both", Limit: 100})
	if err != nil {
		t.Fatalf("tracker form: %v", err)
	}
	if got, want := jsonString(t, full), jsonString(t, mcptransport.RankTrackerStructuredContentPage(nil, &latest, 0, 100)); got != want {
		t.Fatalf("tracker default page differs from RankTrackerStructuredContentPage(0, 100)")
	}
	if len(svc.latestCalls) != 1 || svc.latestCalls[0] != (latestCall{pid, cfg.ID, "7d"}) {
		t.Fatalf("GetLatestResults calls = %+v, want one (%s, %s, 7d)", svc.latestCalls, pid, cfg.ID)
	}

	type page struct {
		Rows []struct {
			Keyword string `json:"keyword"`
			Device  string `json:"device"`
		} `json:"rows"`
		Offset int `json:"offset"`
		Limit  int `json:"limit"`
		Total  int `json:"total"`
	}
	read := func(q embeds.RankOverviewQuery) page {
		t.Helper()
		q.TrackerID = &tid
		snap, err := src.ReadRankOverview(ctx, pid, q)
		if err != nil {
			t.Fatalf("ReadRankOverview(%+v): %v", q, err)
		}
		var p page
		if err := json.Unmarshal([]byte(jsonString(t, snap)), &p); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		return p
	}

	mobile := read(embeds.RankOverviewQuery{Device: "mobile", Limit: 100, Offset: 100})
	if mobile.Total != 130 || mobile.Offset != 100 || mobile.Limit != 100 || len(mobile.Rows) != 30 {
		t.Fatalf("mobile second page = total %d offset %d limit %d rows %d, want 130/100/100/30", mobile.Total, mobile.Offset, mobile.Limit, len(mobile.Rows))
	}
	if mobile.Rows[0].Keyword != "kw 100" || mobile.Rows[29].Keyword != "kw 129" {
		t.Fatalf("mobile second page spans %s..%s, want kw 100..kw 129", mobile.Rows[0].Keyword, mobile.Rows[29].Keyword)
	}
	for _, r := range mobile.Rows {
		if r.Device != "mobile" {
			t.Fatalf("device filter leaked %s row", r.Device)
		}
	}
	both := read(embeds.RankOverviewQuery{Device: "both", Limit: 200, Offset: 100})
	if both.Total != 260 || len(both.Rows) != 160 {
		t.Fatalf("both page = total %d rows %d, want 260/160", both.Total, len(both.Rows))
	}
	if clamped := read(embeds.RankOverviewQuery{Device: "desktop", Limit: 500}); clamped.Limit != 200 || len(clamped.Rows) != 130 {
		t.Fatalf("limit 500 = limit %d rows %d, want clamped 200 with 130 desktop rows", clamped.Limit, len(clamped.Rows))
	}
	if zero := read(embeds.RankOverviewQuery{Device: "desktop", Limit: 0}); zero.Limit != embeds.DefaultQueryLimit || len(zero.Rows) != 100 {
		t.Fatalf("limit 0 = limit %d rows %d, want the default 100", zero.Limit, len(zero.Rows))
	}
	if beyond := read(embeds.RankOverviewQuery{Device: "desktop", Limit: 10, Offset: 400}); len(beyond.Rows) != 0 || beyond.Total != 130 {
		t.Fatalf("offset past the end = %d rows total %d", len(beyond.Rows), beyond.Total)
	}
}

// TestRankEmbedSource_CrossProjectTrackerIsNotFound is the Task 7 MUST: a
// viewer-supplied tracker_id from another project, or an unknown one, answers
// domain.ErrNotFound and never reaches GetLatestResults.
func TestRankEmbedSource_CrossProjectTrackerIsNotFound(t *testing.T) {
	ctx := context.Background()
	pidA, pidB := uuid.New(), uuid.New()
	cfgA, cfgB := rankFixtureConfig(pidA, "a.example.com"), rankFixtureConfig(pidB, "b.example.com")
	svc := &fakeRankService{
		configs: map[uuid.UUID][]rank.ConfigSummary{pidA: {{Config: cfgA}}, pidB: {{Config: cfgB}}},
		latest: map[uuid.UUID]rank.LatestResultsResponse{
			cfgA.ID: {Config: cfgA, ComparePeriod: "7d", Rows: rankFixtureRows(1)},
			cfgB.ID: {Config: cfgB, ComparePeriod: "7d", Rows: rankFixtureRows(2)},
		},
	}
	src := newRankEmbedSource(svc)
	for name, id := range map[string]uuid.UUID{"project B tracker": cfgB.ID, "unknown tracker": uuid.New()} {
		snap, err := src.ReadRankOverview(ctx, pidA, embeds.RankOverviewQuery{TrackerID: &id, Device: "both", Limit: 100})
		if !errors.Is(err, domain.ErrNotFound) || snap != nil {
			t.Fatalf("%s: (%v, %v), want ErrNotFound and no data", name, snap, err)
		}
	}
	if len(svc.latestCalls) != 0 {
		t.Fatalf("GetLatestResults reached for a foreign tracker: %+v", svc.latestCalls)
	}

	// Through the embed service: an embed in project A with ?tracker_id=<B>.
	data := embeds.NewDataReader(src, nil)
	if _, err := data.ReadRankOverview(ctx, pidA, embeds.RankOverviewQuery{TrackerID: &cfgB.ID, Device: "both", Limit: 100}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("data reader with B's tracker err = %v, want ErrNotFound", err)
	}
	own, err := src.ReadRankOverview(ctx, pidA, embeds.RankOverviewQuery{TrackerID: &cfgA.ID, Device: "both", Limit: 100})
	if err != nil || strings.Contains(jsonString(t, own), "b.example.com") {
		t.Fatalf("own tracker = %v, %v", own, err)
	}
}

// TestGSCEmbedSource_BrandedMappingAndNotConnected pins the GSC embed source:
// the branded, page and explicit filters, the query-to-request mapping, the
// public not-connected payload for every classified connection state (no
// connectUrl), and pass-through of other errors.
func TestGSCEmbedSource_BrandedMappingAndNotConnected(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	minPos := 2.0
	connected := gsc.PerformanceResult{SiteURL: "sc-domain:example.com", StartDate: "2026-11-02", EndDate: "2026-11-29", Dimensions: []string{"page"}, Rows: []gsc.PerformanceRow{}}

	cases := []struct {
		branded string
		want    []gsc.Filter
	}{
		{"branded", []gsc.Filter{{Dimension: "brandedClassification", Operator: "equals", Expression: "BRANDED"}}},
		{"non_branded", []gsc.Filter{{Dimension: "brandedClassification", Operator: "equals", Expression: "NON_BRANDED"}}},
		{"all", []gsc.Filter{}},
	}
	for _, tc := range cases {
		reader := &fakeGSCReader{result: connected}
		src := newGSCEmbedSource(reader)
		if _, err := src.ReadSearchConsolePerformance(ctx, pid, embeds.SearchConsoleQuery{Type: "web", BrandedClassification: tc.branded, Limit: 100}); err != nil {
			t.Fatalf("%s: %v", tc.branded, err)
		}
		if got := reader.queries[0].Filters; !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s filters = %+v, want %+v", tc.branded, got, tc.want)
		}
	}

	reader := &fakeGSCReader{result: connected}
	src := newGSCEmbedSource(reader)
	q := embeds.SearchConsoleQuery{
		DateRange: "last_3_months", StartDate: "2026-09-01", EndDate: "2026-09-30", Dimensions: []string{"query", "page"},
		Type: "news", MinPosition: &minPos, Page: "https://example.com/pricing",
		Filters:               []embeds.DimensionFilter{{Dimension: "country", Operator: "equals", Expression: "deu"}},
		BrandedClassification: "branded", StartRow: 50, Limit: 25,
	}
	snap, err := src.ReadSearchConsolePerformance(ctx, pid, q)
	if err != nil {
		t.Fatalf("full query: %v", err)
	}
	wantReq := gsc.PerformanceRequest{
		Type: "news", DateRange: "last_3_months", StartDate: "2026-09-01", EndDate: "2026-09-30", Dimensions: []string{"query", "page"},
		Filters: []gsc.Filter{
			{Dimension: "country", Operator: "equals", Expression: "deu"},
			{Dimension: "page", Operator: "equals", Expression: "https://example.com/pricing"},
			{Dimension: "brandedClassification", Operator: "equals", Expression: "BRANDED"},
		},
		RowLimit: 25, StartRow: 50, MinPosition: &minPos,
	}
	if !reflect.DeepEqual(reader.queries[0], wantReq) {
		t.Fatalf("request = %+v\nwant %+v", reader.queries[0], wantReq)
	}
	if got, want := jsonString(t, snap), jsonString(t, mcptransport.SearchConsoleStructuredContent(connected, "")); got != want {
		t.Fatalf("connected payload = %s, want the MCP mapper output %s", got, want)
	}

	wantNotConnected := func(label string, snap embeds.SearchConsoleSnapshot, err error, reason string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: err = %v, want the not-connected payload", label, err)
		}
		want := fmt.Sprintf(`{"connected":false,"ok":false,"reason":%q,"rows":[]}`, reason)
		if got := jsonString(t, snap); got != want {
			t.Fatalf("%s payload = %s, want %s", label, got, want)
		}
	}
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{fmt.Errorf("gsc: %w", domain.ErrNotConnected), "not_connected"},
		{fmt.Errorf("token: %w", domain.ErrRequiresReconnect), "requires_reconnect"},
		{domain.ErrPropertyNotSelected, "property_not_selected"},
	} {
		snap, err := newGSCEmbedSource(&fakeGSCReader{err: tc.err}).ReadSearchConsolePerformance(ctx, pid, embeds.SearchConsoleQuery{Type: "web", Limit: 100})
		wantNotConnected(tc.reason, snap, err, tc.reason)
	}
	snap, err = newGSCEmbedSource(&fakeGSCReader{}).ReadSearchConsolePerformance(ctx, pid, embeds.SearchConsoleQuery{Type: "web", Limit: 100})
	wantNotConnected("zero result", snap, err, "not_connected")

	quota := errors.New("quota exhausted for sc-domain:example.com")
	if snap, err := newGSCEmbedSource(&fakeGSCReader{err: quota}).ReadSearchConsolePerformance(ctx, pid, embeds.SearchConsoleQuery{Type: "web", Limit: 100}); !errors.Is(err, quota) || snap != nil {
		t.Fatalf("non-connection error = (%v, %v), want pass-through", snap, err)
	}
}

// TestSerpSnapshotResolver_ScopesToEmbedProject proves the snapshot_key
// resolver reads the shared WidgetStore with the embed project only.
func TestSerpSnapshotResolver_ScopesToEmbedProject(t *testing.T) {
	ctx := context.Background()
	svcs := openInternalTestServices(t, testutil.NewTempSQLitePath(t), t.TempDir(), t.TempDir(), loopbackTestDeps())
	projA, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "Snapshot A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	projB, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "Snapshot B"})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	store := mcptransport.NewWidgetStore(filecache.New(t.TempDir()), svcs.projects, nil)
	out := store.Remember(ctx, "get_serp_results", json.RawMessage(`{"projectId":"`+projA.ID.String()+`"}`), mcptransport.ToolOutput{
		Text: "serp", StructuredContent: map[string]any{"keyword": "crm", "volume": json.Number("9007199254740993")},
	})
	rid, _ := out.StructuredContent.(map[string]any)["resultId"].(string)
	resolver := newSerpSnapshotResolver(store)

	snap, ok, err := resolver.ResolveSerpSnapshot(ctx, projA.ID, "  "+rid+" ")
	if err != nil || !ok || snap["keyword"] != "crm" || snap["volume"] != json.Number("9007199254740993") {
		t.Fatalf("own project = (%v, %v, %v)", snap, ok, err)
	}
	if snap, ok, err := resolver.ResolveSerpSnapshot(ctx, projB.ID, rid); err != nil || ok || snap != nil {
		t.Fatalf("cross project = (%v, %v, %v), want a miss", snap, ok, err)
	}
	if _, ok, _ := newSerpSnapshotResolver(nil).ResolveSerpSnapshot(ctx, projA.ID, rid); ok {
		t.Fatal("nil store resolved a snapshot")
	}
}
