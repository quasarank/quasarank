package opportunities_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const testGA4Property = "properties/123456"

// eventLog records the order of port calls across goroutines.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// rendezvous blocks each arriving party until n parties have arrived, proving
// that n calls were in flight at the same time.
type rendezvous struct {
	wg   sync.WaitGroup
	done chan struct{}
}

func newRendezvous(n int) *rendezvous {
	r := &rendezvous{done: make(chan struct{})}
	r.wg.Add(n)
	go func() {
		r.wg.Wait()
		close(r.done)
	}()
	return r
}

func (r *rendezvous) arrive(ctx context.Context) error {
	r.wg.Done()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("rendezvous: the GSC and GA4 fetches did not overlap")
	}
}

type fetchArgs struct {
	start, end string
	refresh    bool
}

// fakeGA4 is a scriptable opportunities.GA4LandingPageSource. The zero value
// has no GA4 row.
type fakeGA4 struct {
	mu       sync.Mutex
	bound    opportunities.BoundGA4Property
	ok       bool
	boundErr error
	input    opportunities.GA4OpportunityInput
	fetchErr error
	// warnAfter, when set, returns end_date_clamped for an end after it.
	warnAfter string
	// onFetch runs before each fetch answer; a non-nil result fails the fetch.
	onFetch    func(ctx context.Context) error
	log        *eventLog
	boundCalls int
	fetches    []fetchArgs
}

var _ opportunities.GA4LandingPageSource = (*fakeGA4)(nil)

func (f *fakeGA4) GetBoundProperty(context.Context, uuid.UUID) (opportunities.BoundGA4Property, bool, error) {
	f.log.add("ga4_bound")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boundCalls++
	if f.boundErr != nil {
		return opportunities.BoundGA4Property{}, false, f.boundErr
	}
	return f.bound, f.ok, nil
}

func (f *fakeGA4) FetchOrganicLandingPagesForOpportunities(ctx context.Context, _ uuid.UUID, startDate, endDate string, refresh bool) (opportunities.GA4OpportunityInput, bool, error) {
	f.log.add("ga4_fetch")
	if f.onFetch != nil {
		if err := f.onFetch(ctx); err != nil {
			return opportunities.GA4OpportunityInput{}, false, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches = append(f.fetches, fetchArgs{start: startDate, end: endDate, refresh: refresh})
	if f.fetchErr != nil {
		return opportunities.GA4OpportunityInput{}, false, f.fetchErr
	}
	in := f.input
	in.Warnings = slices.Clone(in.Warnings)
	if f.warnAfter != "" && endDate > f.warnAfter {
		in.Warnings = append(in.Warnings, "end_date_clamped")
	}
	return in, f.ok, nil
}

func (f *fakeGA4) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fetches)
}

func (f *fakeGA4) setFetchErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchErr = err
}

func boundBerlin() opportunities.BoundGA4Property {
	return opportunities.BoundGA4Property{
		PropertyID:           testGA4Property,
		PropertyDisplayName:  "Example Site",
		PropertyTimeZone:     "Europe/Berlin",
		PropertyCurrencyCode: "EUR",
		ConnectionID:         uuid.MustParse("44444444-4444-4444-8444-444444444444"),
		UpdatedAt:            time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC),
	}
}

// ga4Row is a fully measured GA4 landing-page row on www.example.com.
func ga4Row(page string, sessions int64, engagement, keyEvents, rate float64) opportunities.GA4LandingPageRow {
	return opportunities.GA4LandingPageRow{
		HostName:            "www.example.com",
		LandingPage:         page,
		Sessions:            sessions,
		ActiveUsers:         ip(sessions),
		EngagedSessions:     ip(sessions / 2),
		EngagementRate:      fp(engagement),
		KeyEvents:           fp(keyEvents),
		SessionKeyEventRate: fp(rate),
	}
}

// modeAGSCRows has 6 page rows, 4 of them inside the [4, 20] position band.
func modeAGSCRows() []gscRow {
	return []gscRow{
		{page: "https://www.example.com/pricing", impressions: 1000, clicks: 10, position: pos(5)},
		{page: "https://www.example.com/docs/", impressions: 800, clicks: 8, position: pos(9)},
		{page: "https://www.example.com/blog", impressions: 600, clicks: 6, position: pos(12)},
		{page: "https://www.example.com/about", impressions: 600, clicks: 3, position: pos(20)},
		{page: "https://www.example.com/top", impressions: 5000, clicks: 900, position: pos(2)},
		{page: "https://www.example.com/deep", impressions: 50, position: pos(25)},
	}
}

// modeAInput has 7 GA4 rows: /pricing and /pricing/ merge, /docs joins, /top
// and /gone are unmatched, and two rows are invalid landing pages.
func modeAInput() opportunities.GA4OpportunityInput {
	rows := []opportunities.GA4LandingPageRow{
		ga4Row("/pricing", 100, 0.5, 30, 0.2),
		ga4Row("/pricing/", 300, 0.7, 870, 0.6),
		ga4Row("/docs", 50, 0.4, 2, 0.04),
		ga4Row("/top", 900, 0.6, 9, 0.01),
		ga4Row("/gone", 10, 0.3, 0, 0),
		ga4Row("(not set)", 700, 0.9, 70, 0.1),
		ga4Row("", 600, 0.9, 60, 0.1),
	}
	return opportunities.GA4OpportunityInput{
		Rows:           rows,
		TotalRowCount:  len(rows),
		HasLimitedData: true,
		Warnings:       []string{},
		ReportMetadata: json.RawMessage(`{"has_limited_data":true}`),
		Quota:          json.RawMessage(`{"tokensPerDay":{"consumed":7,"remaining":199993}}`),
	}
}

// capturingScorer wraps the local scorer and keeps the last request.
type capturingScorer struct {
	mu   sync.Mutex
	last domain.OpportunityScoreRequest
}

func (c *capturingScorer) Score(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	c.mu.Lock()
	c.last = req
	c.mu.Unlock()
	return opportunities.NewLocalScorer().Score(ctx, req)
}

func (c *capturingScorer) request() domain.OpportunityScoreRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// assertRequestKeys checks the wire request carries gsc_time_zone and
// ga4_time_zone and no longer carries time_zone (A20-7).
func assertRequestKeys(t *testing.T, raw []byte) {
	t.Helper()
	var doc struct {
		Request map[string]json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	for _, k := range []string{"gsc_time_zone", "ga4_time_zone"} {
		if _, ok := doc.Request[k]; !ok {
			t.Errorf("request lacks %s: %s", k, raw)
		}
	}
	if _, ok := doc.Request["time_zone"]; ok {
		t.Errorf("request still carries time_zone: %s", raw)
	}
}

func rowByURL(t *testing.T, rows []opportunities.Row, url string) opportunities.Row {
	t.Helper()
	for _, r := range rows {
		if r.URL == url {
			return r
		}
	}
	t.Fatalf("no row %q in %v", url, rowURLs(rows))
	return opportunities.Row{}
}

// TestService_ModeA_JoinAndTimeZones is the A20-7 proving test (the brief's
// TestOpportunities_ModeAJoinScoringAndCoverage): Mode A join, scoring, coverage
// and the gsc_time_zone/ga4_time_zone request keys with time_zone absent.
func TestService_ModeA_JoinAndTimeZones(t *testing.T) {
	t.Parallel()

	clock := fakeclock.New(testNow)
	log := &eventLog{}
	reader := newFakeGSC(modeAGSCRows()...)
	src := &fakeGA4{bound: boundBerlin(), ok: true, input: modeAInput(), log: log}
	both := newRendezvous(2)
	reader.onQuery = func(ctx context.Context) error {
		log.add("gsc_fetch")
		return both.arrive(ctx)
	}
	src.onFetch = both.arrive
	scorer := &capturingScorer{}
	svc := newServiceWithGA4(t, reader, src, localRegistry(t, scorer), newCache(t, clock), clock)

	res := mustGet(t, svc, opportunities.Request{})

	events := log.snapshot()
	if len(events) != 3 || events[0] != "ga4_bound" {
		t.Fatalf("events = %v, want ga4_bound first, then both fetches", events)
	}
	if got := reader.requests[0]; got.StartDate != "2026-11-02" || got.EndDate != "2026-11-29" {
		t.Errorf("GSC window = %s..%s, want 2026-11-02..2026-11-29", got.StartDate, got.EndDate)
	}
	if src.fetches[0] != (fetchArgs{start: "2026-11-02", end: "2026-11-29"}) {
		t.Errorf("GA4 fetch = %+v, want 2026-11-02..2026-11-29 without refresh", src.fetches[0])
	}

	if res.Source != opportunities.SourceGSCAndGA4 {
		t.Errorf("Source = %q, want gsc+ga4", res.Source)
	}
	if res.Request.GSCTimeZone != opportunities.DefaultAnchorTimeZone || res.Request.GA4TimeZone == nil || *res.Request.GA4TimeZone != "Europe/Berlin" {
		t.Errorf("request time zones = %q / %v, want LA / Europe/Berlin", res.Request.GSCTimeZone, res.Request.GA4TimeZone)
	}
	if res.Request.GA4PropertyID == nil || *res.Request.GA4PropertyID != testGA4Property {
		t.Errorf("GA4PropertyID = %v, want %s", res.Request.GA4PropertyID, testGA4Property)
	}
	if !slices.Contains(res.Warnings, opportunities.WarningSourceTimeZonesDiffer) {
		t.Errorf("Warnings = %v, want %s", res.Warnings, opportunities.WarningSourceTimeZonesDiffer)
	}
	for _, w := range []string{opportunities.WarningGA4NotConnectedFallback, opportunities.WarningGA4NoOrganicLandingPages, opportunities.WarningGA4UnavailableFallback} {
		if slices.Contains(res.Warnings, w) {
			t.Errorf("Warnings = %v, must not carry %s", res.Warnings, w)
		}
	}

	wantCov := opportunities.Coverage{
		GSCRowsConsidered: 6, GA4RowsConsidered: 7, GSCCandidatePages: 4,
		JoinedPages: 2, GSCOnlyPages: 2, UnmatchedGA4Rows: 2, InvalidGA4Rows: 2,
	}
	if res.Coverage != wantCov {
		t.Errorf("Coverage = %+v, want %+v", res.Coverage, wantCov)
	}
	if res.TotalCandidateRows != 4 || res.RowCount != 4 {
		t.Errorf("TotalCandidateRows %d RowCount %d, want 4/4", res.TotalCandidateRows, res.RowCount)
	}
	if !res.Scoring.GA4Connected || !res.Scoring.ScoreDataLimited || res.Scoring.Ceiling != opportunities.CeilingWithGA4 {
		t.Errorf("Scoring = %+v, want ga4_connected, score_data_limited, ceiling 100", res.Scoring)
	}
	if res.Scoring.BusinessValueMetric != opportunities.MetricSessionKeyEventRate || res.Scoring.EngagementFallback {
		t.Errorf("Scoring = %+v, want sessionKeyEventRate without fallback", res.Scoring)
	}
	if string(res.ReportMetadata) != `{"has_limited_data":true}` || !strings.Contains(string(res.Quota), "tokensPerDay") {
		t.Errorf("report_metadata %s quota %s, want the GA4 values", res.ReportMetadata, res.Quota)
	}
	if res.Truncated.GA4 {
		t.Error("Truncated.GA4 = true, want false (all rows fetched)")
	}

	wantOrder := []string{
		"https://www.example.com/pricing",
		"https://www.example.com/docs/",
		"https://www.example.com/about",
		"https://www.example.com/blog",
	}
	if got := rowURLs(res.Rows); !slices.Equal(got, wantOrder) {
		t.Fatalf("row order = %v, want %v", got, wantOrder)
	}
	pricing := rowByURL(t, res.Rows, "https://www.example.com/pricing")
	if pricing.JoinStatus != opportunities.JoinStatusJoined || !pricing.Scored || pricing.Score == nil || *pricing.Score != 100 {
		t.Errorf("pricing row = %+v, want joined scored 100", pricing)
	}
	if pricing.Sessions == nil || *pricing.Sessions != 400 || *pricing.KeyEvents != 900 || !approx(*pricing.SessionKeyEventRate, 0.5) || !approx(*pricing.EngagementRate, 0.65) {
		t.Errorf("pricing GA4 metrics = %+v", pricing)
	}
	for _, u := range wantOrder[2:] {
		r := rowByURL(t, res.Rows, u)
		if r.JoinStatus != opportunities.JoinStatusGSCOnly || r.Scored || r.Score != nil || r.Sessions != nil || r.KeyEvents != nil {
			t.Errorf("row %s = %+v, want unscored gsc_only without GA4 metrics", u, r)
		}
	}
	// The trailing-slash GSC URL /docs/ joins the GA4 /docs page and is scored.
	docs := rowByURL(t, res.Rows, "https://www.example.com/docs/")
	if docs.JoinStatus != opportunities.JoinStatusJoined || !docs.Scored || docs.Score == nil || docs.Sessions == nil || *docs.Sessions != 50 {
		t.Errorf("docs/ row = %+v, want joined and scored with 50 sessions", docs)
	}

	payload := scorer.request().Payload
	if payload.GA4Connected == nil || !*payload.GA4Connected || len(payload.Candidates) != 4 {
		t.Fatalf("scorer payload = %+v, want ga4_connected true over 4 candidates", payload)
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	for _, want := range []string{`"score":null`, `"join_status":"gsc_only"`, `"gsc_time_zone":"America/Los_Angeles"`, `"ga4_time_zone":"Europe/Berlin"`, `"score_data_limited":true`, `"ga4_connected":true`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("result JSON lacks %s", want)
		}
	}
	assertRequestKeys(t, raw)

	// A healthy Mode A result is cached.
	if again := mustGet(t, svc, opportunities.Request{}); !again.Cached || src.fetchCount() != 1 {
		t.Errorf("repeat: cached %v GA4 fetches %d, want a cache hit", again.Cached, src.fetchCount())
	}
}

func TestOpportunities_ModeAWindowAnchorsInPropertyTimeZone(t *testing.T) {
	t.Parallel()

	// 03:00 UTC is already 2026-12-02 in Berlin but still 2026-12-01 in Los Angeles.
	clock := fakeclock.New(time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC))
	reader := newFakeGSC(modeAGSCRows()...)
	src := &fakeGA4{bound: boundBerlin(), ok: true, input: modeAInput()}
	res := mustGet(t, newServiceWithGA4(t, reader, src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock), opportunities.Request{})
	if res.Request.StartDate != "2026-11-02" || res.Request.EndDate != "2026-11-29" {
		t.Errorf("window = %s..%s, want the Berlin-anchored 2026-11-02..2026-11-29", res.Request.StartDate, res.Request.EndDate)
	}

	// Unbound runs anchor in Los Angeles.
	modeB := mustGet(t, newService(t, newFakeGSC(modeAGSCRows()...), localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock), opportunities.Request{})
	if modeB.Request.StartDate != "2026-11-01" || modeB.Request.EndDate != "2026-11-28" {
		t.Errorf("unbound window = %s..%s, want 2026-11-01..2026-11-28", modeB.Request.StartDate, modeB.Request.EndDate)
	}

	// A property in Pacific Time raises no time-zone warning.
	la := boundBerlin()
	la.PropertyTimeZone = opportunities.DefaultAnchorTimeZone
	src = &fakeGA4{bound: la, ok: true, input: modeAInput()}
	res = mustGet(t, newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock), opportunities.Request{})
	if slices.Contains(res.Warnings, opportunities.WarningSourceTimeZonesDiffer) {
		t.Errorf("Warnings = %v, want no %s for an LA property", res.Warnings, opportunities.WarningSourceTimeZonesDiffer)
	}
}

func TestOpportunities_ExplicitDatesForwardGA4Warnings(t *testing.T) {
	t.Parallel()

	clock := fakeclock.New(testNow)
	reader := newFakeGSC(modeAGSCRows()...)
	// Berlin's last complete day at testNow is 2026-12-01.
	src := &fakeGA4{bound: boundBerlin(), ok: true, input: modeAInput(), warnAfter: "2026-12-01"}
	src.input.Warnings = []string{"end_date_clamped"}
	svc := newServiceWithGA4(t, reader, src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)

	res := mustGet(t, svc, opportunities.Request{StartDate: "2026-11-10", EndDate: "2026-12-05"})
	if src.fetches[0] != (fetchArgs{start: "2026-11-10", end: "2026-12-05"}) || reader.requests[0].EndDate != "2026-12-05" {
		t.Errorf("explicit dates not passed through: GA4 %+v GSC %s", src.fetches[0], reader.requests[0].EndDate)
	}
	n := 0
	for _, w := range res.Warnings {
		if w == "end_date_clamped" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("Warnings = %v, want end_date_clamped exactly once", res.Warnings)
	}
}

func TestOpportunities_NoGA4RowsAndRestrictedNeverFallback(t *testing.T) {
	t.Parallel()

	t.Run("zero GA4 rows with candidates", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		src := &fakeGA4{bound: boundBerlin(), ok: true, input: opportunities.GA4OpportunityInput{Rows: []opportunities.GA4LandingPageRow{}, Warnings: []string{}}}
		res := mustGet(t, newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock), opportunities.Request{})
		if !slices.Contains(res.Warnings, opportunities.WarningGA4NoOrganicLandingPages) {
			t.Errorf("Warnings = %v, want %s", res.Warnings, opportunities.WarningGA4NoOrganicLandingPages)
		}
		if res.Coverage.JoinedPages != 0 || res.Coverage.GSCOnlyPages != 4 || res.Coverage.GA4RowsConsidered != 0 {
			t.Errorf("Coverage = %+v, want 0 joined, 4 gsc_only", res.Coverage)
		}
		for _, r := range res.Rows {
			if r.Score != nil || r.JoinStatus != opportunities.JoinStatusGSCOnly {
				t.Errorf("row %+v, want unscored gsc_only", r)
			}
		}
	})

	t.Run("restricted key events stay nil and never trigger the engagement fallback", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		in := modeAInput()
		for i := range in.Rows {
			in.Rows[i].KeyEvents = nil
			in.Rows[i].SessionKeyEventRate = nil
			in.Rows[i].RestrictedMetrics = []string{"keyEvents", "sessionKeyEventRate"}
		}
		src := &fakeGA4{bound: boundBerlin(), ok: true, input: in}
		scorer := &capturingScorer{}
		res := mustGet(t, newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, scorer), newCache(t, clock), clock), opportunities.Request{})

		joined := 0
		for _, c := range scorer.request().Payload.Candidates {
			if !c.GA4Joined {
				continue
			}
			joined++
			if c.KeyEvents != nil || c.SessionKeyEventRate != nil {
				t.Errorf("candidate %s carries key events %v / %v, want nil", c.URL, c.KeyEvents, c.SessionKeyEventRate)
			}
			if !slices.Contains(c.RestrictedMetrics, "keyEvents") {
				t.Errorf("candidate %s restricted_metrics = %v, want keyEvents", c.URL, c.RestrictedMetrics)
			}
		}
		if joined != 2 {
			t.Fatalf("joined candidates = %d, want 2", joined)
		}
		if res.Scoring.EngagementFallback || res.Scoring.BusinessValueMetric != opportunities.MetricNone {
			t.Errorf("Scoring = %+v, want engagement_fallback false and metric none", res.Scoring)
		}
		if !slices.Contains(res.Warnings, opportunities.WarningGA4MetricsRestricted) {
			t.Errorf("Warnings = %v, want %s", res.Warnings, opportunities.WarningGA4MetricsRestricted)
		}
		pricing := rowByURL(t, res.Rows, "https://www.example.com/pricing")
		if pricing.KeyEvents != nil || !slices.Equal(pricing.RestrictedMetrics, []string{"keyEvents", "sessionKeyEventRate"}) {
			t.Errorf("pricing row key_events %v restricted %v", pricing.KeyEvents, pricing.RestrictedMetrics)
		}
		raw, _ := json.Marshal(pricing)
		if !strings.Contains(string(raw), `"key_events":null`) || !strings.Contains(string(raw), `"restricted_metrics":["keyEvents","sessionKeyEventRate"]`) {
			t.Errorf("pricing row JSON = %s", raw)
		}
	})
}

// notBoundGA4Cases are the two "GA4 not bound" states: no GA4 row, and a row
// without a property (ConnectionID set, D4), with their strict-mode errors.
func notBoundGA4Cases() []struct {
	name string
	src  *fakeGA4
	want error
} {
	return []struct {
		name string
		src  *fakeGA4
		want error
	}{
		{"no GA4 row", &fakeGA4{}, domain.ErrNotConnected},
		{"unbound GA4 row", &fakeGA4{bound: opportunities.BoundGA4Property{ConnectionID: uuid.MustParse("55555555-5555-4555-8555-555555555555")}}, domain.ErrPropertyNotSelected},
	}
}

// TestService_GA4SourceNotConnected_ModeB is the A20-8 proving test: with the
// GA4 source always wired, a source that reports ok=false (no row or unbound)
// gives a Mode B result in optional mode, without any GA4 fetch.
func TestService_GA4SourceNotConnected_ModeB(t *testing.T) {
	t.Parallel()

	for _, tc := range notBoundGA4Cases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := fakeclock.New(testNow)
			src := tc.src
			svc := newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
			res := mustGet(t, svc, opportunities.Request{})
			if res.Scoring.GA4Connected || res.Source != opportunities.SourceGSC || !slices.Contains(res.Warnings, opportunities.WarningGA4NotConnectedFallback) {
				t.Errorf("result = source %q scoring %+v warnings %v, want Mode B fallback", res.Source, res.Scoring, res.Warnings)
			}
			if res.Request.GA4TimeZone != nil || res.Request.GA4PropertyID != nil {
				t.Errorf("unbound request carries GA4 fields: %+v", res.Request)
			}
			for _, r := range res.Rows {
				if r.Score == nil || *r.Score > 70 {
					t.Errorf("row %s score %v, want <= 70", r.URL, r.Score)
				}
			}
			if src.fetchCount() != 0 {
				t.Errorf("GA4 fetches = %d, want 0 when unbound", src.fetchCount())
			}
		})
	}
}

func TestOpportunities_RequireGA4Policy(t *testing.T) {
	t.Parallel()

	for _, tc := range notBoundGA4Cases() {
		t.Run("strict "+tc.name, func(t *testing.T) {
			t.Parallel()
			clock := fakeclock.New(testNow)
			reader := newFakeGSC(modeAGSCRows()...)
			svc := newServiceWithGA4(t, reader, tc.src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
			err := getErr(svc, opportunities.Request{RequireGA4: true})
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if reader.calls() != 0 || tc.src.fetchCount() != 0 {
				t.Errorf("strict failure reached upstream: gsc %d ga4 %d", reader.calls(), tc.src.fetchCount())
			}
		})
	}

	t.Run("strict with a bound property is Mode A", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		src := &fakeGA4{bound: boundBerlin(), ok: true, input: modeAInput()}
		res := mustGet(t, newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock), opportunities.Request{RequireGA4: true})
		if !res.Scoring.GA4Connected || !res.Request.RequireGA4 {
			t.Errorf("strict bound = %+v / %+v, want Mode A", res.Scoring, res.Request)
		}
	})
}

func TestNewService_NilGA4SourceRejected(t *testing.T) {
	t.Parallel()

	clock := fakeclock.New(testNow)
	svc, err := opportunities.NewService(newFakeGSC(), nil, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock))
	if err == nil || svc != nil {
		t.Fatalf("NewService(nil GA4) = %v, %v; want an error", svc, err)
	}
}

func TestOpportunities_GA4UpstreamErrorFallsBackWithoutCaching(t *testing.T) {
	t.Parallel()

	t.Run("optional mode falls back without cancelling GSC and never caches", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		reader := newFakeGSC(modeAGSCRows()...)
		ga4Failed := make(chan struct{}, 8)
		src := &fakeGA4{bound: boundBerlin(), ok: true, input: modeAInput(), fetchErr: fmt.Errorf("ga4: %w", domain.ErrQuotaExhausted)}
		src.onFetch = func(context.Context) error {
			ga4Failed <- struct{}{}
			return nil
		}
		// GSC answers only after GA4 has failed, and fails if that cancelled it (m6).
		reader.onQuery = func(ctx context.Context) error {
			select {
			case <-ga4Failed:
			case <-time.After(5 * time.Second):
				return errors.New("GA4 fetch never ran")
			}
			time.Sleep(20 * time.Millisecond)
			return ctx.Err()
		}
		scorer := newCountingScorer()
		svc := newServiceWithGA4(t, reader, src, localRegistry(t, scorer), newCache(t, clock), clock)

		for i := range 2 {
			res := mustGet(t, svc, opportunities.Request{})
			if res.Cached || res.Scoring.GA4Connected || res.Source != opportunities.SourceGSC || res.Scoring.Ceiling != opportunities.CeilingWithoutGA4 {
				t.Errorf("call %d: cached %v scoring %+v, want a fresh Mode B result", i, res.Cached, res.Scoring)
			}
			for _, w := range []string{opportunities.WarningGA4NotConnectedFallback, opportunities.WarningGA4UnavailableFallback} {
				if !slices.Contains(res.Warnings, w) {
					t.Errorf("call %d: Warnings = %v, want %s", i, res.Warnings, w)
				}
			}
			for _, r := range res.Rows {
				if r.Score == nil || *r.Score > 70 {
					t.Errorf("call %d: row %s score %v, want <= 70", i, r.URL, r.Score)
				}
			}
			if res.ReportMetadata != nil || res.Quota != nil {
				t.Errorf("call %d: fallback forwards GA4 metadata", i)
			}
		}
		if src.fetchCount() != 2 || reader.calls() != 2 || scorer.count() != 2 {
			t.Errorf("GA4 %d GSC %d scorer %d calls, want 2 each (fallback never cached)", src.fetchCount(), reader.calls(), scorer.count())
		}

		// Once GA4 recovers, the Mode A result is computed and cached.
		src.setFetchErr(nil)
		if res := mustGet(t, svc, opportunities.Request{}); res.Cached || !res.Scoring.GA4Connected {
			t.Errorf("after recovery: cached %v ga4_connected %v, want fresh Mode A", res.Cached, res.Scoring.GA4Connected)
		}
		if res := mustGet(t, svc, opportunities.Request{}); !res.Cached || !res.Scoring.GA4Connected {
			t.Errorf("after recovery repeat: cached %v, want the Mode A hit", res.Cached)
		}
	})

	t.Run("strict mode propagates the GA4 error", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		src := &fakeGA4{bound: boundBerlin(), ok: true, fetchErr: fmt.Errorf("ga4: %w", domain.ErrQuotaExhausted)}
		svc := newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		if err := getErr(svc, opportunities.Request{RequireGA4: true}); !errors.Is(err, domain.ErrQuotaExhausted) {
			t.Fatalf("error = %v, want ErrQuotaExhausted", err)
		}
	})

	t.Run("optional mode falls back when the bound property cannot be read", func(t *testing.T) {
		t.Parallel()
		clock := fakeclock.New(testNow)
		src := &fakeGA4{boundErr: fmt.Errorf("read: %w", domain.ErrDatabase)}
		svc := newServiceWithGA4(t, newFakeGSC(modeAGSCRows()...), src, localRegistry(t, opportunities.NewLocalScorer()), newCache(t, clock), clock)
		res := mustGet(t, svc, opportunities.Request{})
		if res.Scoring.GA4Connected || !slices.Contains(res.Warnings, opportunities.WarningGA4UnavailableFallback) {
			t.Errorf("result = %+v warnings %v, want the unavailable fallback", res.Scoring, res.Warnings)
		}
		if err := getErr(svc, opportunities.Request{RequireGA4: true}); !errors.Is(err, domain.ErrDatabase) {
			t.Errorf("strict error = %v, want ErrDatabase", err)
		}
	})
}

// fixedScorer is a remote-like scorer that returns canned, unsorted items.
type fixedScorer struct {
	items []domain.OpportunityScoredItem
}

func (f fixedScorer) Score(context.Context, domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	connected := true
	return domain.OpportunityScoreResponse{
		Status: domain.StatusOK,
		Result: domain.OpportunityScoreResult{
			Items:               slices.Clone(f.items),
			Formula:             "remote-formula",
			BusinessValueMetric: opportunities.MetricSessionKeyEventRate,
			GA4Connected:        &connected,
		},
		Meta: domain.CapabilityMeta{ProviderVersion: "fake-remote-v1"},
	}, nil
}

type fixedRegistry struct{ scorer domain.OpportunityScorer }

func (r fixedRegistry) OpportunityScorer() domain.OpportunityScorer { return r.scorer }

func (r fixedRegistry) StatusSnapshot() map[string]string {
	return map[string]string{domain.CapSearchOpportunityScorer: config.ModeRemoteAPI}
}

// Regression pin (m8): W10 already sorts scorer items with SortScoredItems.
func TestOpportunities_RemoteScorerSortAndScoredNil(t *testing.T) {
	t.Parallel()

	clock := fakeclock.New(testNow)
	page := func(p string) string { return "https://www.example.com/" + p }
	reader := newFakeGSC(
		gscRow{page: page("a"), impressions: 100, position: pos(10)},
		gscRow{page: page("b"), impressions: 500, position: pos(10)},
		gscRow{page: page("c"), impressions: 200, position: pos(10)},
		gscRow{page: page("u1"), impressions: 900, position: pos(10)},
		gscRow{page: page("u2"), impressions: 900, position: pos(10)},
	)
	f, tr := false, true
	scorer := fixedScorer{items: []domain.OpportunityScoredItem{
		{URL: page("u2"), Score: 0, Scored: &f, Impressions: 900},
		{URL: page("c"), Score: 50, Impressions: 200},
		{URL: page("u1"), Score: 0, Scored: &f, Impressions: 900},
		{URL: page("a"), Score: 90, Scored: &tr, Impressions: 100},
		{URL: page("b"), Score: 50, Impressions: 500},
	}}
	src := &fakeGA4{bound: boundBerlin(), ok: true, input: modeAInput()}
	svc := newServiceWithGA4(t, reader, src, fixedRegistry{scorer: scorer}, newCache(t, clock), clock)

	res := mustGet(t, svc, opportunities.Request{})
	want := []string{page("a"), page("b"), page("c"), page("u1"), page("u2")}
	if got := rowURLs(res.Rows); !slices.Equal(got, want) {
		t.Fatalf("row order = %v, want %v", got, want)
	}
	for i, r := range res.Rows {
		scored := i < 3
		if r.Scored != scored || (r.Score != nil) != scored {
			t.Errorf("row %s scored %v score %v, want scored=%v", r.URL, r.Scored, r.Score, scored)
		}
	}
	if res.Meta.ProviderVersion != "fake-remote-v1" || res.Scoring.Formula != "remote-formula" {
		t.Errorf("meta %+v formula %q, want the remote scorer's", res.Meta, res.Scoring.Formula)
	}
}
