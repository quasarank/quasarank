package ga4_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

var overviewMetrics = []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents"}

// The three organic_overview runReport calls, told apart by their bodies.
const (
	roleCurrent  = "current"
	rolePrevious = "previous"
	roleTrend    = "trend"
)

// previousStart is the first day of the period before the harness default range.
const previousStart = "2026-10-07"

// overviewFake is a loopback Data API that answers the three organic_overview
// runReport calls by role. dummyvendor keys its queue on method and path only,
// and the three calls share one path, so the role comes from the body: a call
// with dimensions is the trend, and the summaries differ by start date.
type overviewFake struct {
	t       *testing.T
	srv     *httptest.Server
	closing chan struct{}

	mu        sync.Mutex
	responses map[string]overviewResponse
	bodies    map[string][]string
	inFlight  int
	peak      int
	// gate, when positive, holds every call until gate calls are in flight
	// (or a fallback timer fires), proving the calls run in parallel.
	gate    int
	gateHit chan struct{}
}

type overviewResponse struct {
	status int
	body   []byte
	hang   bool
}

func newOverviewFake(t *testing.T) *overviewFake {
	f := &overviewFake{
		t:         t,
		closing:   make(chan struct{}),
		responses: map[string]overviewResponse{},
		bodies:    map[string][]string{},
		gateHit:   make(chan struct{}),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		close(f.closing)
		f.srv.Close()
	})
	return f
}

func (f *overviewFake) set(role string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[role] = overviewResponse{status: http.StatusOK, body: body}
}

func (f *overviewFake) setRaw(role string, r overviewResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[role] = r
}

func (f *overviewFake) setGate(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = n
}

func (f *overviewFake) peakInFlight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peak
}

func (f *overviewFake) calls() map[string][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]string, len(f.bodies))
	for k, v := range f.bodies {
		out[k] = slices.Clone(v)
	}
	return out
}

func (f *overviewFake) total() int {
	n := 0
	for _, v := range f.calls() {
		n += len(v)
	}
	return n
}

func (f *overviewFake) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != runReportPath || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		DateRanges []struct {
			StartDate string `json:"startDate"`
		} `json:"dateRanges"`
		Dimensions []any `json:"dimensions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.DateRanges) != 1 {
		f.t.Errorf("unexpected body %s", raw)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	role := roleCurrent
	switch {
	case len(body.Dimensions) > 0:
		role = roleTrend
	case body.DateRanges[0].StartDate == previousStart:
		role = rolePrevious
	}

	f.mu.Lock()
	f.bodies[role] = append(f.bodies[role], string(raw))
	f.inFlight++
	f.peak = max(f.peak, f.inFlight)
	if f.gate > 0 && f.inFlight == f.gate {
		close(f.gateHit)
	}
	gate := f.gate
	resp, ok := f.responses[role]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	if gate > 0 {
		select {
		case <-f.gateHit:
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			return
		}
	}
	if !ok {
		f.t.Errorf("no %s response scripted", role)
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	if resp.hang {
		select {
		case <-r.Context().Done():
		case <-f.closing:
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.status)
	_, _ = w.Write(resp.body)
}

// newOverviewHarness wires the service harness to an overviewFake.
func newOverviewHarness(t *testing.T, boundProperty string, budget time.Duration) (*svcHarness, *overviewFake) {
	t.Helper()
	h := newSvcHarness(t, boundProperty)
	f := newOverviewFake(t)
	h.svc = ga4.NewService(ga4.ServiceOptions{
		Repo:            h.repo,
		Google:          h.access,
		Projects:        h.projects,
		HTTP:            netguard.NewTestClientAllowLoopback(),
		Cache:           h.cache,
		Endpoints:       ga4.Endpoints{AdminV1Beta: f.srv.URL + "/v1beta", AdminV1Alpha: f.srv.URL + "/v1alpha", Data: f.srv.URL + "/v1beta"},
		Now:             h.clk.Now,
		UpstreamTimeout: budget,
	})
	return h, f
}

// summaryBody is a no-dimension runReport body with one row of the five
// overview metrics (sessions, activeUsers, engagedSessions, engagementRate,
// keyEvents).
func summaryBody(values []string, metadata string) []byte {
	return reportCassette(runReportPath, nil, overviewMetrics, []fakeRow{{metrics: values}}, 1, metadata).Response.Body
}

// trendBody is a trend runReport body of n rows over dim with rowCount total.
func trendBody(dim string, n, total int, metadata string) []byte {
	return reportCassette(runReportPath, []string{dim}, overviewMetrics, genRows([]string{dim}, overviewMetrics, 0, n), total, metadata).Response.Body
}

// script answers the three calls: current and previous summaries with the
// given keyEvents (sessions 100 and 120) and a complete 28-day trend.
func (f *overviewFake) script(curKeyEvents, prevKeyEvents string) {
	f.set(roleCurrent, summaryBody([]string{"100", "80", "60", "0.6", curKeyEvents}, ""))
	f.set(rolePrevious, summaryBody([]string{"120", "90", "70", "0.58", prevKeyEvents}, ""))
	f.set(roleTrend, trendBody("date", 28, 28, ""))
}

func (h *svcHarness) overview(t *testing.T, req ga4.ReportRequest) *ga4.OverviewReport {
	t.Helper()
	req.Kind = ga4.KindOrganicOverview
	res, err := h.svc.RunReport(h.ctx, h.projectID, req)
	if err != nil {
		t.Fatalf("RunReport(%+v): %v", req, err)
	}
	if res.Overview == nil || res.Tabular != nil || res.Health != nil {
		t.Fatalf("RunReport(%+v) = %+v, want an overview report only", req, res)
	}
	return res.Overview
}

func metricValue(m map[string]*float64, name string) any {
	v, ok := m[name]
	if !ok {
		return "absent"
	}
	return deref(v)
}

func jsonKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sorted(s ...string) []string {
	out := slices.Clone(s)
	sort.Strings(out)
	return out
}

func TestOrganicOverview_ParallelCallsDiagnosticsAndTrend(t *testing.T) {
	for _, c := range []struct {
		trend, dim string
	}{{"", "date"}, {"weekly", "yearWeek"}} {
		t.Run("three parallel organic calls with trend "+c.dim, func(t *testing.T) {
			h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
			f.script("4", "4")
			f.set(roleTrend, trendBody(c.dim, 4, 4, ""))
			f.setGate(3)
			rep := h.overview(t, ga4.ReportRequest{Trend: c.trend})

			calls := f.calls()
			if len(calls[roleCurrent]) != 1 || len(calls[rolePrevious]) != 1 || len(calls[roleTrend]) != 1 || f.total() != 3 {
				t.Fatalf("calls = %v, want one per role", calls)
			}
			if peak := f.peakInFlight(); peak != 3 {
				t.Fatalf("peak in-flight = %d, want the 3 calls in parallel", peak)
			}
			summary := func(dates string) string {
				return wireBody(dates, `"metrics":`+wireNames(overviewMetrics...), wireOrganic, `"limit":1`, wireFlags)
			}
			assertJSONEqual(t, []byte(calls[roleCurrent][0]), summary(wireDates))
			assertJSONEqual(t, []byte(calls[rolePrevious][0]), summary(`"dateRanges":[{"startDate":"2026-10-07","endDate":"2026-11-03"}]`))
			assertJSONEqual(t, []byte(calls[roleTrend][0]), wireBody(wireDates, `"dimensions":`+wireNames(c.dim),
				`"metrics":`+wireNames(overviewMetrics...), wireOrganic,
				`"orderBys":[{"dimension":{"dimensionName":"`+c.dim+`"},"desc":false}]`, `"limit":1000`, wireFlags))

			wantTrend := "daily"
			if c.trend != "" {
				wantTrend = c.trend
			}
			wantReq := ga4.OverviewRequest{
				StartDate: "2026-11-04", EndDate: "2026-12-01",
				PreviousStartDate: "2026-10-07", PreviousEndDate: "2026-11-03",
				Channel: "organic_search", Trend: wantTrend,
			}
			if rep.Source != "ga4" || rep.Kind != ga4.KindOrganicOverview || rep.Request != wantReq {
				t.Fatalf("header = %s %s %+v", rep.Source, rep.Kind, rep.Request)
			}
			if len(rep.Trend) != 4 || rep.Trend[0].Period != c.dim+"-0" || metricValue(rep.Trend[3].Metrics, "sessions") != 4.0 {
				t.Fatalf("trend = %+v", rep.Trend)
			}
			if metricValue(rep.Current, "sessions") != 100.0 || metricValue(rep.Previous, "sessions") != 120.0 {
				t.Fatalf("summaries = %v / %v", rep.Current, rep.Previous)
			}
			if got := metricValue(rep.Comparison, "sessions").(float64); got > -0.1666 || got < -0.1667 {
				t.Fatalf("comparison sessions = %v", got)
			}
			if metricValue(rep.Comparison, "keyEvents") != 0.0 || len(rep.Comparison) != len(overviewMetrics) {
				t.Fatalf("comparison = %v", rep.Comparison)
			}
			if len(rep.Diagnostics) != 0 || rep.Diagnostics == nil || len(rep.Warnings) != 0 || rep.Warnings == nil {
				t.Fatalf("diagnostics %#v warnings %#v, want empty and non-nil", rep.Diagnostics, rep.Warnings)
			}
			if string(rep.Quota) == "" || string(rep.Quota) == "null" {
				t.Fatalf("quota = %s", rep.Quota)
			}
		})
	}

	decline := []struct {
		name      string
		cur, prev string
		want      bool
	}{
		{"10 to 4 declines sharply", "4", "10", true},
		{"10 to 5 is exactly -50%", "5", "10", true},
		{"10 to 6 is -40%", "6", "10", false},
		{"previous 4 is below the floor", "0", "4", false},
		{"previous 5 is the floor", "2", "5", true},
	}
	for _, c := range decline {
		t.Run(c.name, func(t *testing.T) {
			h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
			f.script(c.cur, c.prev)
			rep := h.overview(t, ga4.ReportRequest{})
			got := diagnosticCodes(rep.Diagnostics)
			if c.want != slices.Equal(got, []string{codeKeyEventsDecline}) || (!c.want && len(got) != 0) {
				t.Fatalf("diagnostics = %v, want decline %v", got, c.want)
			}
			if slices.Contains(rep.Warnings, codeKeyEventsDecline) {
				t.Fatalf("warnings = %v must not carry %s", rep.Warnings, codeKeyEventsDecline)
			}
			if c.want && (rep.Diagnostics[0].Severity != "warning" || rep.Diagnostics[0].Message == "") {
				t.Fatalf("decline diagnostic = %+v", rep.Diagnostics[0])
			}
		})
	}

	for _, role := range []string{roleCurrent, rolePrevious, roleTrend} {
		t.Run("thresholding on the "+role+" call suppresses the decline", func(t *testing.T) {
			h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
			f.script("4", "10")
			switch role {
			case roleCurrent:
				f.set(roleCurrent, summaryBody([]string{"100", "80", "60", "0.6", "4"}, `{"subjectToThresholding":true}`))
			case rolePrevious:
				f.set(rolePrevious, summaryBody([]string{"120", "90", "70", "0.58", "10"}, `{"subjectToThresholding":true}`))
			default:
				f.set(roleTrend, trendBody("date", 28, 28, `{"subjectToThresholding":true}`))
			}
			rep := h.overview(t, ga4.ReportRequest{})
			if len(rep.Diagnostics) != 0 || !rep.ReportMetadata.SubjectToThresholding || !rep.ReportMetadata.HasLimitedData {
				t.Fatalf("diagnostics %v metadata %+v", diagnosticCodes(rep.Diagnostics), rep.ReportMetadata)
			}
		})
	}

	t.Run("a restricted previous keyEvents never declines", func(t *testing.T) {
		h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
		f.script("4", "10")
		restricted := `{"schemaRestrictionResponse":{"activeMetricRestrictions":[{"metricName":"keyEvents","restrictedMetricTypes":["REVENUE_DATA"]}]}}`
		f.set(rolePrevious, summaryBody([]string{"120", "90", "70", "0.58", "10"}, restricted))
		rep := h.overview(t, ga4.ReportRequest{})
		if len(rep.Diagnostics) != 0 || metricValue(rep.Previous, "keyEvents") != nil || metricValue(rep.Comparison, "keyEvents") != nil {
			t.Fatalf("diagnostics %v previous %v comparison %v", diagnosticCodes(rep.Diagnostics), rep.Previous, rep.Comparison)
		}
	})

	t.Run("a capped trend warns trend_truncated", func(t *testing.T) {
		h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
		f.script("4", "4")
		f.set(roleTrend, trendBody("date", 1000, 1200, ""))
		rep := h.overview(t, ga4.ReportRequest{})
		if !slices.Equal(rep.Warnings, []string{ga4.WarnTrendTruncated}) || len(rep.Trend) != 1000 || len(rep.Diagnostics) != 0 {
			t.Fatalf("warnings %v trend %d diagnostics %v", rep.Warnings, len(rep.Trend), diagnosticCodes(rep.Diagnostics))
		}
	})

	t.Run("empty summaries give 0 or null for restricted metrics", func(t *testing.T) {
		h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
		restricted := `{"schemaRestrictionResponse":{"activeMetricRestrictions":[{"metricName":"keyEvents"}]}}`
		f.set(roleCurrent, reportCassette(runReportPath, nil, overviewMetrics, nil, 0, restricted).Response.Body)
		f.set(rolePrevious, []byte(`{"rowCount":0}`))
		f.set(roleTrend, []byte(`{"rowCount":0}`))
		rep := h.overview(t, ga4.ReportRequest{})
		for _, m := range overviewMetrics {
			want := any(0.0)
			if m == "keyEvents" {
				want = nil
			}
			if got := metricValue(rep.Current, m); got != want {
				t.Fatalf("current %s = %v, want %v", m, got, want)
			}
			if got := metricValue(rep.Previous, m); got != 0.0 {
				t.Fatalf("previous %s = %v, want 0", m, got)
			}
			if got := metricValue(rep.Comparison, m); got != nil {
				t.Fatalf("comparison %s = %v, want null", m, got)
			}
		}
		raw, err := json.Marshal(ga4.ReportResult{Overview: rep})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, frag := range []string{`"keyEvents":null`, `"trend":[]`, `"diagnostics":[]`, `"warnings":[]`} {
			if !strings.Contains(string(raw), frag) {
				t.Fatalf("JSON lacks %s:\n%s", frag, raw)
			}
		}
	})

	t.Run("the JSON keys are exact and the request echo has no paging", func(t *testing.T) {
		h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
		f.script("4", "4")
		raw, err := json.Marshal(ga4.ReportResult{Overview: h.overview(t, ga4.ReportRequest{})})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if got, want := jsonKeys(t, raw), sorted("source", "kind", "request", "current", "previous", "comparison",
			"trend", "diagnostics", "report_metadata", "quota", "warnings"); !slices.Equal(got, want) {
			t.Fatalf("keys = %v, want %v", got, want)
		}
		var doc struct {
			Request json.RawMessage `json:"request"`
		}
		_ = json.Unmarshal(raw, &doc)
		if got, want := jsonKeys(t, doc.Request), sorted("start_date", "end_date", "previous_start_date", "previous_end_date",
			"channel", "trend"); !slices.Equal(got, want) {
			t.Fatalf("request keys = %v, want %v", got, want)
		}
	})

	t.Run("the first failure cancels the sibling calls", func(t *testing.T) {
		h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
		f.setRaw(roleCurrent, overviewResponse{status: http.StatusBadRequest, body: []byte(bodyInvalidArgument)})
		f.setRaw(rolePrevious, overviewResponse{hang: true})
		f.setRaw(roleTrend, overviewResponse{hang: true})
		start := time.Now()
		_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindOrganicOverview})
		requireErrIs(t, err, domain.ErrReportIncompatible)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("overview failed after %v, want the hanging calls cancelled", elapsed)
		}
	})

	t.Run("the three calls share one upstream budget", func(t *testing.T) {
		const budget = 400 * time.Millisecond
		h, f := newOverviewHarness(t, testPropertyPath, budget)
		f.script("4", "4")
		f.setRaw(roleTrend, overviewResponse{hang: true})
		start := time.Now()
		_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindOrganicOverview})
		requireErrIs(t, err, domain.ErrTransientUpstream)
		if elapsed := time.Since(start); elapsed >= budget*14/10 {
			t.Fatalf("overview failed after %v, want within one %v budget", elapsed, budget)
		}
		if f.total() != 3 {
			t.Fatalf("calls = %d, want 3", f.total())
		}
	})
}

// Date warnings belong to the request: requests that resolve to one range share
// the ga4_overview entry, and each gets only its own end_date_clamped.
func TestOrganicOverview_CacheAndRequestDateWarnings(t *testing.T) {
	h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
	f.script("4", "4")
	f.set(roleTrend, trendBody("date", 1000, 1200, ""))

	first := h.overview(t, ga4.ReportRequest{})
	if f.total() != 3 || !slices.Equal(first.Warnings, []string{ga4.WarnTrendTruncated}) {
		t.Fatalf("first = %d calls, warnings %v", f.total(), first.Warnings)
	}
	canon, err := json.Marshal(first.Request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	key := ga4.OverviewCacheKey(h.projectID, testPropertyPath, h.repo.conn.UpdatedAt, canon)
	if hit := h.cachedKeys(t, map[string]string{key: ga4.NamespaceOverview}); !hit[key] {
		t.Fatalf("no ga4_overview entry at %s", key)
	}

	clamped := h.overview(t, ga4.ReportRequest{StartDate: "2026-11-04", EndDate: "2026-12-31"})
	if f.total() != 3 || !slices.Equal(clamped.Warnings, []string{ga4.WarnEndDateClamped, ga4.WarnTrendTruncated}) {
		t.Fatalf("clamped hit = %d calls, warnings %v", f.total(), clamped.Warnings)
	}
	again := h.overview(t, ga4.ReportRequest{})
	if f.total() != 3 || !slices.Equal(again.Warnings, []string{ga4.WarnTrendTruncated}) {
		t.Fatalf("default after clamped = %d calls, warnings %v", f.total(), again.Warnings)
	}

	// A clamped miss caches no date warning either.
	h2, f2 := newOverviewHarness(t, testPropertyPath, 5*time.Second)
	f2.script("4", "4")
	if w := h2.overview(t, ga4.ReportRequest{StartDate: "2026-11-04", EndDate: "2026-12-31"}).Warnings; !slices.Equal(w, []string{ga4.WarnEndDateClamped}) {
		t.Fatalf("clamped miss warnings = %v", w)
	}
	if w := h2.overview(t, ga4.ReportRequest{}).Warnings; f2.total() != 3 || len(w) != 0 || w == nil {
		t.Fatalf("default hit after a clamped miss = %d calls, warnings %#v", f2.total(), w)
	}

	f.set(roleTrend, trendBody("yearWeek", 4, 4, ""))
	h.overview(t, ga4.ReportRequest{Trend: "weekly"})
	if f.total() != 6 {
		t.Fatalf("weekly calls = %d, want a separate entry", f.total())
	}
	f.set(roleTrend, trendBody("date", 1000, 1200, ""))
	h.overview(t, ga4.ReportRequest{Refresh: true})
	if f.total() != 9 {
		t.Fatalf("refresh calls = %d, want a bypass", f.total())
	}
	h.overview(t, ga4.ReportRequest{})
	if f.total() != 9 {
		t.Fatalf("calls after refresh = %d, want the rewritten entry", f.total())
	}
	h.clk.Advance(ga4.OverviewTTL + time.Minute)
	h.overview(t, ga4.ReportRequest{})
	if f.total() != 12 {
		t.Fatalf("calls after the TTL = %d, want a refetch", f.total())
	}
}

// m5: the Wave 50 dashboard card reads the default 28-day organic overview
// through the narrow GA4Reader port.
func TestOrganicOverview_GA4ReaderDefaultWindow(t *testing.T) {
	h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
	f.script("4", "10")
	var reader ga4.GA4Reader = h.svc

	sum, err := reader.GetConnectionSummary(h.ctx, h.projectID)
	if err != nil || !sum.Connected || sum.PropertyDisplayName == nil || *sum.PropertyDisplayName != "Bound Site" {
		t.Fatalf("GetConnectionSummary = %+v, %v", sum, err)
	}

	rep, err := reader.GetOrganicOverview(h.ctx, h.projectID, false)
	if err != nil {
		t.Fatalf("GetOrganicOverview: %v", err)
	}
	if rep.Kind != ga4.KindOrganicOverview || rep.Request.StartDate != "2026-11-04" || rep.Request.EndDate != "2026-12-01" ||
		rep.Request.Trend != "daily" || f.total() != 3 {
		t.Fatalf("overview = %s %+v after %d calls", rep.Kind, rep.Request, f.total())
	}
	if metricValue(rep.Current, "sessions") != 100.0 || metricValue(rep.Current, "keyEvents") != 4.0 ||
		!slices.Equal(diagnosticCodes(rep.Diagnostics), []string{codeKeyEventsDecline}) {
		t.Fatalf("current %v diagnostics %v", rep.Current, diagnosticCodes(rep.Diagnostics))
	}

	// The reader shares the RunReport cache entry.
	if _, err := reader.GetOrganicOverview(h.ctx, h.projectID, false); err != nil || f.total() != 3 {
		t.Fatalf("cached read = %v after %d calls", err, f.total())
	}
	if hit := h.overview(t, ga4.ReportRequest{}); f.total() != 3 || metricValue(hit.Current, "sessions") != 100.0 {
		t.Fatalf("RunReport after the reader = %d calls", f.total())
	}
	if _, err := reader.GetOrganicOverview(h.ctx, h.projectID, true); err != nil || f.total() != 6 {
		t.Fatalf("refresh read = %v after %d calls", err, f.total())
	}

	t.Run("an unbound property is PROPERTY_NOT_SELECTED", func(t *testing.T) {
		h, f := newOverviewHarness(t, "", 5*time.Second)
		_, err := h.svc.GetOrganicOverview(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrPropertyNotSelected)
		if f.total() != 0 {
			t.Fatalf("calls = %d, want 0", f.total())
		}
	})
	t.Run("no GA4 row is NOT_CONNECTED", func(t *testing.T) {
		h, f := newOverviewHarness(t, testPropertyPath, 5*time.Second)
		h.repo.conn = nil
		_, err := h.svc.GetOrganicOverview(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrNotConnected)
		if f.total() != 0 {
			t.Fatalf("calls = %d, want 0", f.total())
		}
	})
}
