package opportunities_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const testSiteURL = "https://www.example.com/"

var testNow = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

// gscRow is one fake Search Console page row.
type gscRow struct {
	page        string
	impressions int64
	clicks      int64
	position    *float64
}

func pos(v float64) *float64 { return &v }

// fakeGSC is a scriptable gsc.GSCReader that records every QueryPerformance request.
type fakeGSC struct {
	mu       sync.Mutex
	summary  gsc.ConnectionSummary
	rows     []gscRow
	err      error
	requests []gsc.PerformanceRequest
	// onQuery, when set, runs before each QueryPerformance answer (outside the
	// lock); a non-nil result fails the call.
	onQuery func(ctx context.Context) error
}

var _ gsc.GSCReader = (*fakeGSC)(nil)

func newFakeGSC(rows ...gscRow) *fakeGSC {
	site := testSiteURL
	return &fakeGSC{
		summary: gsc.ConnectionSummary{
			Connected:    true,
			ConnectionID: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
			UpdatedAt:    time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC),
			AuthStatus:   "active",
			SiteURL:      &site,
		},
		rows: rows,
	}
}

func (f *fakeGSC) GetConnectionSummary(context.Context, uuid.UUID) (gsc.ConnectionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.summary, nil
}

func (f *fakeGSC) GetOverview(context.Context, uuid.UUID, gsc.OverviewQuery) (gsc.Overview, error) {
	return gsc.Overview{}, errors.New("fakeGSC: GetOverview is not used by opportunities")
}

func (f *fakeGSC) QueryPerformance(ctx context.Context, _ uuid.UUID, req gsc.PerformanceRequest) (gsc.PerformanceResult, error) {
	if f.onQuery != nil {
		if err := f.onQuery(ctx); err != nil {
			return gsc.PerformanceResult{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.err != nil {
		return gsc.PerformanceResult{}, f.err
	}
	out := gsc.PerformanceResult{
		SiteURL:    *f.summary.SiteURL,
		StartDate:  req.StartDate,
		EndDate:    req.EndDate,
		Dimensions: req.Dimensions,
		Request:    req,
		RowCount:   len(f.rows),
		Rows:       make([]gsc.PerformanceRow, 0, len(f.rows)),
	}
	for _, r := range f.rows {
		ctr := 0.0
		if r.impressions > 0 {
			ctr = float64(r.clicks) / float64(r.impressions)
		}
		out.Rows = append(out.Rows, gsc.PerformanceRow{
			Dimensions:  map[string]string{"page": r.page},
			Clicks:      r.clicks,
			Impressions: r.impressions,
			CTR:         ctr,
			Position:    r.position,
		})
	}
	return out, nil
}

func (f *fakeGSC) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeGSC) setSummary(mut func(*gsc.ConnectionSummary)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mut(&f.summary)
}

// countingScorer wraps the local scorer and counts Score calls.
type countingScorer struct {
	mu    sync.Mutex
	n     int
	inner domain.OpportunityScorer
}

func (c *countingScorer) Score(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.inner.Score(ctx, req)
}

func (c *countingScorer) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func newCountingScorer() *countingScorer {
	return &countingScorer{inner: opportunities.NewLocalScorer()}
}

func localRegistry(t *testing.T, scorer domain.OpportunityScorer) *provider.Registry {
	t.Helper()
	reg, err := provider.NewRegistry(config.APISwapConfig{}, provider.LocalImplementations{OpportunityScorer: scorer})
	if err != nil {
		t.Fatalf("NewRegistry(local) error = %v", err)
	}
	return reg
}

func remoteRegistry(t *testing.T, baseURL, policy string, local domain.OpportunityScorer) *provider.Registry {
	t.Helper()
	cfg := config.APISwapConfig{
		BaseURL:        baseURL,
		APIKey:         "golden-canary-api-key-0000",
		TimeoutMS:      2000,
		FallbackPolicy: policy,
		Capabilities: map[string]config.CapabilitySlotConfig{
			domain.CapSearchOpportunityScorer: {Mode: config.ModeRemoteAPI},
		},
	}
	reg, err := provider.NewRegistry(cfg, provider.LocalImplementations{OpportunityScorer: local},
		provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
	if err != nil {
		t.Fatalf("NewRegistry(remote_api, %s) error = %v", policy, err)
	}
	return reg
}

func newCache(t *testing.T, clock *fakeclock.Clock) *filecache.Store {
	t.Helper()
	return filecache.New(t.TempDir(), filecache.WithClock(clock.Now))
}

// newService wires the service over a GA4 source with no GA4 row (A20-8), so
// every run is Mode B.
func newService(t *testing.T, reader gsc.GSCReader, reg opportunities.ScorerRegistry, cache *filecache.Store, clock *fakeclock.Clock) *opportunities.Service {
	t.Helper()
	return newServiceWithGA4(t, reader, &fakeGA4{}, reg, cache, clock)
}

func newServiceWithGA4(t *testing.T, reader gsc.GSCReader, src opportunities.GA4LandingPageSource, reg opportunities.ScorerRegistry, cache *filecache.Store, clock *fakeclock.Clock) *opportunities.Service {
	t.Helper()
	svc, err := opportunities.NewService(reader, src, reg, cache, opportunities.WithClock(clock.Now))
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	return svc
}

func mustGet(t *testing.T, svc *opportunities.Service, req opportunities.Request) opportunities.Result {
	t.Helper()
	res, err := svc.GetOpportunities(context.Background(), uuid.MustParse("22222222-2222-4222-8222-222222222222"), req)
	if err != nil {
		t.Fatalf("GetOpportunities(%+v) error = %v", req, err)
	}
	return res
}

func getErr(svc *opportunities.Service, req opportunities.Request) error {
	_, err := svc.GetOpportunities(context.Background(), uuid.MustParse("22222222-2222-4222-8222-222222222222"), req)
	return err
}

func rowURLs(rows []opportunities.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.URL
	}
	return out
}

func fiveCandidates() []gscRow {
	return []gscRow{
		{page: "https://www.example.com/a", impressions: 900, clicks: 9, position: pos(5)},
		{page: "https://www.example.com/b", impressions: 500, clicks: 5, position: pos(8)},
		{page: "https://www.example.com/c", impressions: 300, clicks: 3, position: pos(12)},
		{page: "https://www.example.com/d", impressions: 200, clicks: 2, position: pos(15)},
		{page: "https://example.com/guide", impressions: 100, clicks: 1, position: pos(19)},
	}
}

func TestResolveWindow_AnchorsCalendarDayInTimeZone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		now       time.Time
		tz        string
		wantStart string
		wantEnd   string
	}{
		{"LA noon UTC", testNow, opportunities.DefaultAnchorTimeZone, "2026-11-02", "2026-11-29"},
		{"LA is still the previous day", time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC), "America/Los_Angeles", "2026-11-01", "2026-11-28"},
		{"empty means LA", time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC), "", "2026-11-01", "2026-11-28"},
		{"UTC", time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC), "UTC", "2026-11-02", "2026-11-29"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			start, end, err := opportunities.ResolveWindow(tc.now, tc.tz)
			if err != nil {
				t.Fatalf("ResolveWindow() error = %v", err)
			}
			if start != tc.wantStart || end != tc.wantEnd {
				t.Errorf("ResolveWindow() = %s..%s, want %s..%s", start, end, tc.wantStart, tc.wantEnd)
			}
		})
	}

	if _, _, err := opportunities.ResolveWindow(testNow, "Mars/Olympus_Mons"); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("ResolveWindow(unknown zone) error = %v, want ErrValidation", err)
	}
}

func TestOpportunitiesService_WindowAndGSCRequest(t *testing.T) {
	t.Parallel()

	t.Run("default window, exact GSC request and inclusive position band", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC(
			gscRow{page: "https://www.example.com/too-high", impressions: 100, position: pos(3.9)},
			gscRow{page: "https://www.example.com/no-rank", impressions: 100, position: nil},
			gscRow{page: "https://www.example.com/too-low", impressions: 100, position: pos(20.01)},
			gscRow{page: "https://www.example.com/edge-4", impressions: 50, clicks: 2, position: pos(4.0)},
			gscRow{page: "https://www.example.com/edge-20/", impressions: 80, clicks: 1, position: pos(20.0)},
		)
		svc := newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)

		res := mustGet(t, svc, opportunities.Request{})

		if len(reader.requests) != 1 {
			t.Fatalf("QueryPerformance calls = %d, want 1", len(reader.requests))
		}
		got := reader.requests[0]
		if len(got.Dimensions) != 1 || got.Dimensions[0] != "page" {
			t.Errorf("Dimensions = %v, want [page]", got.Dimensions)
		}
		if got.Type != "web" || got.DataState != "final" || got.RowLimit != 1000 || got.StartRow != 0 {
			t.Errorf("request = type %q data_state %q row_limit %d start_row %d, want web/final/1000/0",
				got.Type, got.DataState, got.RowLimit, got.StartRow)
		}
		if got.StartDate != "2026-11-02" || got.EndDate != "2026-11-29" {
			t.Errorf("GSC window = %s..%s, want 2026-11-02..2026-11-29", got.StartDate, got.EndDate)
		}
		if got.DateRange != "" || len(got.Filters) != 0 || got.MinPosition != nil || got.MaxPosition != nil {
			t.Errorf("request carries unexpected preset or filters: %+v", got)
		}

		if res.Request.StartDate != "2026-11-02" || res.Request.EndDate != "2026-11-29" {
			t.Errorf("resolved window = %s..%s", res.Request.StartDate, res.Request.EndDate)
		}
		if res.Request.GSCTimeZone != "America/Los_Angeles" || res.Request.GA4TimeZone != nil || res.Request.SiteURL != testSiteURL {
			t.Errorf("resolved request = %+v", res.Request)
		}
		if res.Request.GA4PropertyID != nil || res.Request.Limit != opportunities.DefaultLimit || res.Request.RequireGA4 {
			t.Errorf("resolved request = %+v, want nil property, limit 50, require_ga4 false", res.Request)
		}

		if res.TotalCandidateRows != 2 || res.RowCount != 2 {
			t.Fatalf("TotalCandidateRows %d RowCount %d, want 2/2 (rows %v)", res.TotalCandidateRows, res.RowCount, rowURLs(res.Rows))
		}
		for _, r := range res.Rows {
			if r.URL != "https://www.example.com/edge-4" && r.URL != "https://www.example.com/edge-20/" {
				t.Errorf("unexpected candidate %q", r.URL)
			}
		}
		edge := res.Rows[0]
		for _, r := range res.Rows {
			if r.URL == "https://www.example.com/edge-20/" {
				edge = r
			}
		}
		if edge.NormalizedPage != "www.example.com/edge-20" || edge.Impressions != 80 || edge.Clicks != 1 || edge.Position != 20.0 {
			t.Errorf("row telemetry = %+v", edge)
		}
		if res.Coverage.GSCRowsConsidered != 5 || res.Coverage.GSCCandidatePages != 2 || res.Coverage.GSCOnlyPages != 2 {
			t.Errorf("coverage = %+v, want 5 considered, 2 candidates, 2 gsc_only", res.Coverage)
		}
	})

	t.Run("explicit dates pass through", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC()
		svc := newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)

		res := mustGet(t, svc, opportunities.Request{StartDate: "2026-10-01", EndDate: "2026-10-31", Limit: 7})
		if got := reader.requests[0]; got.StartDate != "2026-10-01" || got.EndDate != "2026-10-31" {
			t.Errorf("GSC window = %s..%s, want 2026-10-01..2026-10-31", got.StartDate, got.EndDate)
		}
		if res.Request.StartDate != "2026-10-01" || res.Request.EndDate != "2026-10-31" || res.Request.Limit != 7 {
			t.Errorf("resolved request = %+v", res.Request)
		}
	})

	t.Run("half range and malformed dates are validation errors without upstream calls", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC()
		svc := newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)

		for _, req := range []opportunities.Request{
			{StartDate: "2026-11-01"},
			{EndDate: "2026-11-20"},
			{StartDate: "2026-11-20", EndDate: "2026-11-01"},
			{StartDate: "2026/11/01", EndDate: "2026-11-20"},
		} {
			if err := getErr(svc, req); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("GetOpportunities(%+v) error = %v, want ErrValidation", req, err)
			}
		}
		if reader.calls() != 0 {
			t.Errorf("QueryPerformance calls = %d, want 0", reader.calls())
		}
	})

	t.Run("unconnected and unbound", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC()
		reader.setSummary(func(s *gsc.ConnectionSummary) { *s = gsc.ConnectionSummary{} })
		svc := newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		if err := getErr(svc, opportunities.Request{}); !errors.Is(err, domain.ErrNotConnected) {
			t.Errorf("unconnected error = %v, want ErrNotConnected", err)
		}

		unbound := newFakeGSC()
		unbound.setSummary(func(s *gsc.ConnectionSummary) { s.SiteURL = nil })
		svc = newService(t, unbound, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		if err := getErr(svc, opportunities.Request{}); !errors.Is(err, domain.ErrPropertyNotSelected) {
			t.Errorf("unbound error = %v, want ErrPropertyNotSelected", err)
		}
		if reader.calls()+unbound.calls() != 0 {
			t.Errorf("QueryPerformance calls = %d, want 0", reader.calls()+unbound.calls())
		}
	})

	t.Run("GSC errors propagate", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC()
		reader.err = fmt.Errorf("wrapped: %w", domain.ErrRequiresReconnect)
		svc := newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		if err := getErr(svc, opportunities.Request{}); !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Errorf("error = %v, want ErrRequiresReconnect", err)
		}
	})
}

func TestOpportunitiesService_ModeBAndRequireGA4WithoutSource(t *testing.T) {
	t.Parallel()

	clock := fakeclock.New(testNow)
	reader := newFakeGSC(fiveCandidates()...)
	svc := newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)

	res := mustGet(t, svc, opportunities.Request{})
	if res.Source != "gsc" {
		t.Errorf("Source = %q, want gsc", res.Source)
	}
	if res.Scoring.GA4Connected || res.Scoring.Ceiling != 70 || res.Scoring.ScoreDataLimited {
		t.Errorf("Scoring = %+v, want ga4_connected false, ceiling 70, score_data_limited false", res.Scoring)
	}
	if res.Scoring.Formula != opportunities.Formula || res.Scoring.BusinessValueMetric != opportunities.MetricNone || res.Scoring.EngagementFallback {
		t.Errorf("Scoring = %+v, want local formula, metric none, no engagement fallback", res.Scoring)
	}
	if len(res.Warnings) != 1 || res.Warnings[0] != opportunities.WarningGA4NotConnectedFallback {
		t.Errorf("Warnings = %v, want [%s]", res.Warnings, opportunities.WarningGA4NotConnectedFallback)
	}
	if res.Coverage.GA4RowsConsidered != 0 || res.Coverage.JoinedPages != 0 || res.Coverage.UnmatchedGA4Rows != 0 || res.Coverage.InvalidGA4Rows != 0 {
		t.Errorf("Coverage = %+v, want zero GA4 counts", res.Coverage)
	}
	if res.ReportMetadata != nil || res.Quota != nil {
		t.Errorf("report_metadata/quota = %s/%s, want absent", res.ReportMetadata, res.Quota)
	}
	for _, r := range res.Rows {
		if !r.Scored || r.Score == nil || *r.Score > 70 || r.JoinStatus != opportunities.JoinStatusGSCOnly || r.ScoreComponents == nil {
			t.Errorf("row %+v, want scored gsc_only with score <= 70", r)
		}
		if r.Sessions != nil || r.EngagementRate != nil || r.KeyEvents != nil || r.SessionKeyEventRate != nil {
			t.Errorf("row %s carries GA4 metrics in Mode B", r.URL)
		}
	}
	if res.Meta.ProviderVersion != opportunities.ProviderVersion || res.Meta.Degraded {
		t.Errorf("Meta = %+v", res.Meta)
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(result) error = %v", err)
	}
	for _, want := range []string{`"source":"gsc"`, `"ga4_property_id":null`, `"degraded":false`, `"ceiling":70`, `"cached":false`, `"gsc_time_zone":"America/Los_Angeles"`, `"ga4_time_zone":null`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("result JSON lacks %s: %s", want, raw)
		}
	}
	assertRequestKeys(t, raw)

	calls := reader.calls()
	err = getErr(svc, opportunities.Request{RequireGA4: true})
	if !errors.Is(err, domain.ErrNotConnected) || !strings.Contains(err.Error(), "ga4_not_connected") {
		t.Errorf("RequireGA4 error = %v, want ErrNotConnected mentioning ga4_not_connected", err)
	}
	if reader.calls() != calls {
		t.Errorf("RequireGA4 failure reached GSC (%d calls, want %d)", reader.calls(), calls)
	}
}

func TestOpportunitiesService_RegistryHotSwap(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, reg opportunities.ScorerRegistry) (opportunities.Result, error) {
		t.Helper()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC(fiveCandidates()...)
		svc := newService(t, reader, reg, newCache(t, clock), clock)
		return svc.GetOpportunities(context.Background(), uuid.New(), opportunities.Request{})
	}

	t.Run("local", func(t *testing.T) {
		t.Parallel()
		res, err := run(t, localRegistry(t, opportunities.NewLocalScorer()))
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if res.Meta.ProviderVersion != "local-quasarank-v1" || res.Meta.Degraded {
			t.Errorf("Meta = %+v, want local-quasarank-v1 not degraded", res.Meta)
		}
		if res.RowCount != 5 {
			t.Errorf("RowCount = %d, want 5", res.RowCount)
		}
	})

	t.Run("remote_api ok-200", func(t *testing.T) {
		t.Parallel()
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "remote_capability", "ok-200"))
		res, err := run(t, remoteRegistry(t, srv.URL(), config.FallbackPolicyFailClosed, opportunities.NewLocalScorer()))
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if res.Meta.ProviderVersion != "golden-v1" || res.Meta.Degraded {
			t.Errorf("Meta = %+v, want golden-v1 not degraded", res.Meta)
		}
		if res.RowCount != 1 {
			t.Fatalf("rows = %v, want the single cassette item", rowURLs(res.Rows))
		}
		r := res.Rows[0]
		if r.URL != "https://example.com/guide" || r.NormalizedPage != "example.com/guide" || r.Impressions != 100 || r.Clicks != 1 || r.Position != 19 {
			t.Errorf("row = %+v, want the cassette URL with its GSC telemetry", r)
		}
		if !r.Scored || r.Score == nil || *r.Score != 72.5 || r.Action != "refresh" {
			t.Errorf("row = %+v, want scored 72.5 with action refresh", r)
		}
		if r.JoinStatus != opportunities.JoinStatusGSCOnly {
			t.Errorf("JoinStatus = %q, want gsc_only", r.JoinStatus)
		}
		if !res.Truncated.Candidates {
			t.Error("Truncated.Candidates = false, want true (1 item for 5 candidates)")
		}
		if len(srv.Calls()) != 1 {
			t.Errorf("remote calls = %d, want 1", len(srv.Calls()))
		}
	})

	t.Run("fail_closed bad-gateway-502", func(t *testing.T) {
		t.Parallel()
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "remote_capability", "bad-gateway-502"))
		_, err := run(t, remoteRegistry(t, srv.URL(), config.FallbackPolicyFailClosed, opportunities.NewLocalScorer()))
		if !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Errorf("error = %v, want ErrRemoteUnavailable", err)
		}
	})

	t.Run("fallback_local gateway-timeout-504", func(t *testing.T) {
		t.Parallel()
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "remote_capability", "gateway-timeout-504"))
		res, err := run(t, remoteRegistry(t, srv.URL(), config.FallbackPolicyFallbackLocal, opportunities.NewLocalScorer()))
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		if !res.Meta.Degraded || res.Meta.ProviderVersion != "local-quasarank-v1" {
			t.Errorf("Meta = %+v, want degraded local-quasarank-v1", res.Meta)
		}
		if res.RowCount != 5 || res.Scoring.Formula != opportunities.Formula {
			t.Errorf("RowCount %d formula %q, want the 5 local items", res.RowCount, res.Scoring.Formula)
		}
	})
}

func TestOpportunitiesService_DegradedResultsNeverCachedAndRebindInvalidates(t *testing.T) {
	t.Parallel()

	t.Run("degraded results are never cached", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "remote_capability", "gateway-timeout-504"))
		srv.Enqueue(dummyvendor.Load(t, "remote_capability", "gateway-timeout-504"))
		local := newCountingScorer()
		reader := newFakeGSC(fiveCandidates()...)
		svc := newService(t, reader, remoteRegistry(t, srv.URL(), config.FallbackPolicyFallbackLocal, local), newCache(t, clock), clock)

		for i := range 2 {
			res := mustGet(t, svc, opportunities.Request{})
			if !res.Meta.Degraded || res.Cached {
				t.Errorf("call %d: degraded %v cached %v, want degraded and not cached", i, res.Meta.Degraded, res.Cached)
			}
		}
		if got := len(srv.Calls()); got != 2 {
			t.Errorf("remote calls = %d, want 2 (the degraded result was served from cache)", got)
		}
		if local.count() != 2 {
			t.Errorf("local fallback calls = %d, want 2", local.count())
		}
	})

	t.Run("healthy results are cached until rebind, reconnect or refresh", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		scorer := newCountingScorer()
		reader := newFakeGSC(fiveCandidates()...)
		svc := newService(t, reader, localRegistry(t, scorer), newCache(t, clock), clock)

		first := mustGet(t, svc, opportunities.Request{})
		if first.Cached || scorer.count() != 1 {
			t.Fatalf("first call cached %v scorer calls %d, want fresh and 1", first.Cached, scorer.count())
		}
		second := mustGet(t, svc, opportunities.Request{})
		if !second.Cached || scorer.count() != 1 || reader.calls() != 1 {
			t.Errorf("second call cached %v scorer %d gsc %d, want cached with zero new calls", second.Cached, scorer.count(), reader.calls())
		}
		if len(second.Rows) != len(first.Rows) || second.Meta != first.Meta {
			t.Errorf("cached result differs: %+v vs %+v", second, first)
		}

		// A different limit is a different key.
		if res := mustGet(t, svc, opportunities.Request{Limit: 3}); res.Cached || scorer.count() != 2 {
			t.Errorf("limit 3: cached %v scorer %d, want miss", res.Cached, scorer.count())
		}

		// Same-instant rebind: updated_at moves by one microsecond.
		reader.setSummary(func(s *gsc.ConnectionSummary) { s.UpdatedAt = s.UpdatedAt.Add(time.Microsecond) })
		if res := mustGet(t, svc, opportunities.Request{}); res.Cached || scorer.count() != 3 {
			t.Errorf("after rebind: cached %v scorer %d, want miss", res.Cached, scorer.count())
		}
		if res := mustGet(t, svc, opportunities.Request{}); !res.Cached || scorer.count() != 3 {
			t.Errorf("after rebind repeat: cached %v scorer %d, want hit", res.Cached, scorer.count())
		}

		// Reconnect: a new connection id.
		reader.setSummary(func(s *gsc.ConnectionSummary) {
			s.ConnectionID = uuid.MustParse("33333333-3333-4333-8333-333333333333")
		})
		if res := mustGet(t, svc, opportunities.Request{}); res.Cached || scorer.count() != 4 {
			t.Errorf("after reconnect: cached %v scorer %d, want miss", res.Cached, scorer.count())
		}

		// Refresh bypasses the cache and forwards refresh to GSC.
		before := reader.calls()
		if res := mustGet(t, svc, opportunities.Request{Refresh: true}); res.Cached || scorer.count() != 5 {
			t.Errorf("refresh: cached %v scorer %d, want bypass", res.Cached, scorer.count())
		}
		if reader.calls() != before+1 || !reader.requests[len(reader.requests)-1].Refresh {
			t.Errorf("refresh did not reach GSC with Refresh=true")
		}

		// The TTL is one hour.
		clock.Advance(opportunities.CacheTTL + time.Second)
		if res := mustGet(t, svc, opportunities.Request{}); res.Cached || scorer.count() != 6 {
			t.Errorf("after TTL: cached %v scorer %d, want miss", res.Cached, scorer.count())
		}
	})

	t.Run("scorer mode is part of the key", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		cache := newCache(t, clock)
		reader := newFakeGSC(fiveCandidates()...)
		if res := mustGet(t, newService(t, reader, localRegistry(t, opportunities.NewLocalScorer()), cache, clock), opportunities.Request{}); res.Cached {
			t.Fatal("first local call was cached")
		}
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "remote_capability", "ok-200"))
		res := mustGet(t, newService(t, reader, remoteRegistry(t, srv.URL(), config.FallbackPolicyFailClosed, nil), cache, clock), opportunities.Request{})
		if res.Cached || res.Meta.ProviderVersion != "golden-v1" {
			t.Errorf("remote after local: cached %v provider %q, want a fresh remote result", res.Cached, res.Meta.ProviderVersion)
		}
	})
}

func TestOpportunitiesService_EmptyGSCReturnsEmptyLeaderboard(t *testing.T) {
	t.Parallel()

	clock := fakeclock.New(testNow)
	svc := newService(t, newFakeGSC(), localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)

	res := mustGet(t, svc, opportunities.Request{})
	if res.RowCount != 0 || res.TotalCandidateRows != 0 {
		t.Errorf("RowCount %d TotalCandidateRows %d, want 0/0", res.RowCount, res.TotalCandidateRows)
	}
	if res.Rows == nil || len(res.Rows) != 0 {
		t.Errorf("Rows = %#v, want non-nil empty", res.Rows)
	}
	if res.Truncated.GSC || res.Truncated.GA4 || res.Truncated.Candidates {
		t.Errorf("Truncated = %+v, want all false", res.Truncated)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(empty result) error = %v (NaN or Inf leaked)", err)
	}
	if !strings.Contains(string(raw), `"rows":[]`) || strings.Contains(strings.ToLower(string(raw)), "nan") {
		t.Errorf("empty result JSON = %s, want rows [] and no NaN", raw)
	}
}

func TestOpportunitiesService_TruncationFlags(t *testing.T) {
	t.Parallel()

	t.Run("1000 GSC rows set truncated.gsc", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		rows := make([]gscRow, 1000)
		for i := range rows {
			rows[i] = gscRow{page: fmt.Sprintf("https://www.example.com/p%04d", i), impressions: int64(1000 - i), position: pos(10)}
		}
		svc := newService(t, newFakeGSC(rows...), localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		res := mustGet(t, svc, opportunities.Request{Limit: 500})
		if !res.Truncated.GSC || res.Truncated.GA4 {
			t.Errorf("Truncated = %+v, want gsc true, ga4 false", res.Truncated)
		}
		if res.TotalCandidateRows != 1000 || res.RowCount != opportunities.MaxLimit || !res.Truncated.Candidates {
			t.Errorf("candidates %d rows %d truncated %+v, want 1000/100/candidates", res.TotalCandidateRows, res.RowCount, res.Truncated)
		}
		if res.Request.Limit != opportunities.MaxLimit {
			t.Errorf("resolved limit = %d, want %d", res.Request.Limit, opportunities.MaxLimit)
		}
	})

	t.Run("limit 2 over 5 candidates", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		svc := newService(t, newFakeGSC(fiveCandidates()...), localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		res := mustGet(t, svc, opportunities.Request{Limit: 2})
		if res.RowCount != 2 || res.TotalCandidateRows != 5 {
			t.Errorf("RowCount %d TotalCandidateRows %d, want 2/5", res.RowCount, res.TotalCandidateRows)
		}
		if !res.Truncated.Candidates || res.Truncated.GSC || res.Truncated.GA4 {
			t.Errorf("Truncated = %+v, want candidates only", res.Truncated)
		}
		// Sorted by score DESC: the highest-impression, best-position page leads.
		if res.Rows[0].URL != "https://www.example.com/a" {
			t.Errorf("first row = %q, want /a", res.Rows[0].URL)
		}
	})

	t.Run("limit 5 over 5 candidates is not truncated", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		svc := newService(t, newFakeGSC(fiveCandidates()...), localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		res := mustGet(t, svc, opportunities.Request{Limit: 5})
		if res.Truncated.Candidates || res.Truncated.GSC || res.Truncated.GA4 {
			t.Errorf("Truncated = %+v, want all false", res.Truncated)
		}
	})
}

// countCacheFiles counts the regular files a filecache store wrote under dir.
func countCacheFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk cache dir: %v", err)
	}
	return n
}

func TestOpportunitiesService_StubScorerIsNotConfiguredAndNeverCached(t *testing.T) {
	t.Parallel()

	stubCfg := config.APISwapConfig{Capabilities: map[string]config.CapabilitySlotConfig{
		domain.CapSearchOpportunityScorer: {Mode: config.ModeStub},
	}}
	for name, build := range map[string]func(t *testing.T) *provider.Registry{
		"explicit stub mode": func(t *testing.T) *provider.Registry {
			reg, err := provider.NewRegistry(stubCfg, provider.LocalImplementations{OpportunityScorer: opportunities.NewLocalScorer()})
			if err != nil {
				t.Fatalf("NewRegistry(stub) error = %v", err)
			}
			return reg
		},
		"local mode without a local scorer": func(t *testing.T) *provider.Registry {
			return localRegistry(t, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := build(t)
			if mode := reg.StatusSnapshot()[domain.CapSearchOpportunityScorer]; mode != config.ModeStub {
				t.Fatalf("scorer slot mode = %q, want %q", mode, config.ModeStub)
			}
			clock := fakeclock.New(testNow)
			dir := t.TempDir()
			cache := filecache.New(dir, filecache.WithClock(clock.Now))
			svc := newService(t, newFakeGSC(fiveCandidates()...), reg, cache, clock)

			for i := range 2 {
				err := getErr(svc, opportunities.Request{})
				if !errors.Is(err, domain.ErrNotConfigured) {
					t.Fatalf("call %d: error = %v, want domain.ErrNotConfigured", i, err)
				}
			}
			if n := countCacheFiles(t, dir); n != 0 {
				t.Errorf("cache files after stub scoring = %d, want 0", n)
			}
		})
	}
}
