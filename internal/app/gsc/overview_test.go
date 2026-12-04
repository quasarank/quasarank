package gsc_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// Windows for the harness clock (2026-12-02).
const (
	cur28Start  = "2026-11-02"
	cur28End    = "2026-11-29"
	prev28Start = "2026-10-05"
	prev28End   = "2026-11-01"
	floorDay    = "2025-08-02"
)

type wireRow struct {
	Keys        []string `json:"keys"`
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position,omitempty"`
}

func rowsBody(rows []wireRow) string {
	raw, _ := json.Marshal(map[string]any{"rows": rows})
	return string(raw)
}

func callsWithDims(calls []saBody, dims ...string) []saBody {
	var out []saBody
	for _, c := range calls {
		if slices.Equal(c.Dimensions, dims) {
			out = append(out, c)
		}
	}
	return out
}

func filterOf(b saBody, dim string) (saFilter, bool) {
	for _, g := range b.DimensionFilterGroups {
		for _, f := range g.Filters {
			if f.Dimension == dim {
				return f, true
			}
		}
	}
	return saFilter{}, false
}

// overviewResponder answers every dashboard query shape with a little data.
func overviewResponder(body saBody) (int, string) {
	switch {
	case slices.Equal(body.Dimensions, []string{"date"}):
		return http.StatusOK, rowsBody([]wireRow{{Keys: []string{body.StartDate}, Clicks: 4, Impressions: 40, CTR: 0.1, Position: f64(7)}})
	case slices.Equal(body.Dimensions, []string{"query", "page"}):
		return http.StatusOK, rowsBody([]wireRow{
			{Keys: []string{"saas seo", "https://www.example.com/a"}, Clicks: 1, Impressions: 300, CTR: 0.003, Position: f64(8)},
			{Keys: []string{"saas seo", "https://www.example.com/b"}, Clicks: 1, Impressions: 30, CTR: 0.03, Position: f64(3)},
			{Keys: []string{"geo tools", "https://www.example.com/c"}, Clicks: 2, Impressions: 500, CTR: 0.004, Position: f64(11)},
		})
	case slices.Equal(body.Dimensions, []string{"country"}):
		return http.StatusOK, rowsBody([]wireRow{{Keys: []string{"usa"}, Clicks: 3, Impressions: 30, CTR: 0.1, Position: f64(5)}})
	case slices.Equal(body.Dimensions, []string{"brandedClassification"}):
		return http.StatusOK, rowsBody([]wireRow{{Keys: []string{"NON_BRANDED"}, Clicks: 3, Impressions: 30, CTR: 0.1, Position: f64(5)}})
	}
	return http.StatusOK, `{}`
}

func TestGetOverview_ParallelQueriesRowLimitsAndBrandProbe(t *testing.T) {
	t.Run("16 months skips the previous period", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, overviewResponder)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{Range: gsc.PresetLast16Months}})
		if err != nil {
			t.Fatalf("GetOverview: %v", err)
		}
		daily := callsWithDims(fake.calls(), "date")
		if len(daily) != 1 || daily[0].RowLimit != 1000 || daily[0].StartDate != floorDay || daily[0].EndDate != cur28End {
			t.Fatalf("daily calls = %+v, want one current query %s..%s at rowLimit 1000", daily, floorDay, cur28End)
		}
		if ov.PrevTotals != nil || len(ov.PrevTrend) != 0 || ov.PrevTrend == nil || ov.Range.PrevStartDate != nil || ov.Range.PrevEndDate != nil {
			t.Fatalf("16-month overview carries a previous period: %+v", ov)
		}
		if !ov.Connected || ov.Range.Preset != gsc.PresetLast16Months || ov.Range.StartDate != floorDay || ov.Range.EndDate != cur28End {
			t.Fatalf("range = %+v", ov.Range)
		}
		if len(ov.Trend) != 485 {
			t.Fatalf("trend has %d points, want 485", len(ov.Trend))
		}
	})

	t.Run("28 days runs every query with exact limits", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, overviewResponder)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{
			Country: "usa", Device: "mobile", PageText: "/blog",
		}})
		if err != nil {
			t.Fatalf("GetOverview: %v", err)
		}
		calls := fake.calls()
		if len(calls) != 5 {
			t.Fatalf("upstream calls = %d, want 5: %+v", len(calls), calls)
		}
		daily := callsWithDims(calls, "date")
		var cur, prev *saBody
		for i := range daily {
			switch daily[i].StartDate + ".." + daily[i].EndDate {
			case cur28Start + ".." + cur28End:
				cur = &daily[i]
			case prev28Start + ".." + prev28End:
				prev = &daily[i]
			}
		}
		if cur == nil || prev == nil || cur.RowLimit != 1000 || prev.RowLimit != 1000 {
			t.Fatalf("daily calls = %+v, want current and previous at rowLimit 1000", daily)
		}
		for _, b := range []*saBody{cur, prev} {
			if f, ok := filterOf(*b, "country"); !ok || f.Operator != "equals" || f.Expression != "usa" {
				t.Fatalf("daily call lacks the country filter: %+v", b)
			}
			if f, ok := filterOf(*b, "device"); !ok || f.Expression != "MOBILE" {
				t.Fatalf("daily call lacks the device filter: %+v", b)
			}
			if f, ok := filterOf(*b, "page"); !ok || f.Operator != "contains" || f.Expression != "/blog" {
				t.Fatalf("daily call lacks the page filter: %+v", b)
			}
		}
		qp := callsWithDims(calls, "query", "page")
		if len(qp) != 1 || qp[0].RowLimit != 1000 || qp[0].Type != "web" || qp[0].StartDate != cur28Start {
			t.Fatalf("striking calls = %+v, want one web query at rowLimit 1000", qp)
		}
		country := callsWithDims(calls, "country")
		if len(country) != 1 || country[0].RowLimit != 25 {
			t.Fatalf("country calls = %+v, want one at rowLimit 25", country)
		}
		if _, ok := filterOf(country[0], "country"); ok {
			t.Fatalf("country breakdown must omit the country filter: %+v", country[0])
		}
		probe := callsWithDims(calls, "brandedClassification")
		if len(probe) != 1 || probe[0].Type != "web" {
			t.Fatalf("brand probe calls = %+v, want one on web", probe)
		}

		if ov.BrandClassified == nil || !*ov.BrandClassified {
			t.Fatalf("BrandClassified = %v, want true", ov.BrandClassified)
		}
		if ov.Range.PrevStartDate == nil || *ov.Range.PrevStartDate != prev28Start || ov.Range.PrevEndDate == nil || *ov.Range.PrevEndDate != prev28End {
			t.Fatalf("range = %+v", ov.Range)
		}
		if ov.Totals.Clicks != 4 || ov.Totals.Impressions != 40 || ov.PrevTotals == nil || ov.PrevTotals.Clicks != 4 {
			t.Fatalf("totals = %+v prev %+v", ov.Totals, ov.PrevTotals)
		}
		if len(ov.Trend) != 28 || len(ov.PrevTrend) != 28 || ov.Trend[0].Clicks != 4 || ov.Trend[1].Position != nil {
			t.Fatalf("trend = %d points, prev %d", len(ov.Trend), len(ov.PrevTrend))
		}
		if len(ov.StrikingDistance) != 1 || ov.StrikingDistance[0].Query != "geo tools" {
			t.Fatalf("striking = %+v, want only geo tools (saas seo best page is position 3)", ov.StrikingDistance)
		}
		if len(ov.Countries) != 1 || ov.Countries[0] != (gsc.CountryRow{Country: "usa", Clicks: 3, Impressions: 30}) {
			t.Fatalf("countries = %+v", ov.Countries)
		}
	})

	t.Run("query text skips the brand probe", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, overviewResponder)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{QueryText: "crm", QueryMatch: "notContains"}})
		if err != nil {
			t.Fatalf("GetOverview: %v", err)
		}
		if probe := callsWithDims(fake.calls(), "brandedClassification"); len(probe) != 0 || ov.BrandClassified != nil {
			t.Fatalf("probe calls %d, BrandClassified %v; want none with a query filter", len(probe), ov.BrandClassified)
		}
		for _, c := range fake.calls() {
			if f, ok := filterOf(c, "query"); !ok || f.Operator != "notContains" || f.Expression != "crm" {
				t.Fatalf("call %+v lacks the query filter", c)
			}
		}
	})

	t.Run("branded plus query text is a validation error", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, overviewResponder)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		_, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{BrandFilter: gsc.BrandBranded, QueryText: "acme"}})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("error = %v, want ErrValidation", err)
		}
		if n := len(fake.calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
		for _, bad := range []gsc.DashboardFilter{
			{BrandFilter: "branded"}, {Type: "shopping"}, {Range: "last_2_days"}, {Device: "watch"},
			{PageText: "/x", PageMatch: "regex"}, {QueryText: "x", QueryMatch: "startsWith"},
		} {
			if _, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: bad}); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("filter %+v error = %v, want ErrValidation", bad, err)
			}
		}
	})

	t.Run("brand filter is sent on web", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, overviewResponder)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		if _, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{BrandFilter: gsc.BrandNonBranded}}); err != nil {
			t.Fatalf("GetOverview: %v", err)
		}
		for _, c := range callsWithDims(fake.calls(), "date") {
			if f, ok := filterOf(c, "brandedClassification"); !ok || f.Operator != "equals" || f.Expression != gsc.BrandNonBranded {
				t.Fatalf("daily call %+v lacks the brand filter", c)
			}
		}
		if probe := callsWithDims(fake.calls(), "brandedClassification"); len(probe) != 1 {
			t.Fatalf("probe calls = %d, want 1", len(probe))
		}
	})

	t.Run("discover silently drops device, brand and query filters", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, overviewResponder)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{
			Type: gsc.TypeDiscover, Device: "DESKTOP", BrandFilter: gsc.BrandBranded, QueryText: "acme", PageText: "/blog", Country: "deu",
		}})
		if err != nil {
			t.Fatalf("GetOverview: %v", err)
		}
		calls := fake.calls()
		if len(callsWithDims(calls, "query", "page")) != 0 || len(callsWithDims(calls, "brandedClassification")) != 0 {
			t.Fatalf("discover sent a striking or brand probe query: %+v", calls)
		}
		if len(calls) != 3 {
			t.Fatalf("discover calls = %d, want current daily, previous daily and country", len(calls))
		}
		for _, c := range calls {
			if c.Type != gsc.TypeDiscover {
				t.Fatalf("call type = %q, want discover", c.Type)
			}
			for _, dim := range []string{"device", "brandedClassification", "query"} {
				if _, ok := filterOf(c, dim); ok {
					t.Fatalf("discover call %+v keeps the %s filter", c, dim)
				}
			}
			if _, ok := filterOf(c, "page"); !ok {
				t.Fatalf("discover call %+v lost the page filter", c)
			}
		}
		if ov.BrandClassified != nil || ov.StrikingDistance == nil || len(ov.StrikingDistance) != 0 {
			t.Fatalf("discover overview = brand %v striking %#v", ov.BrandClassified, ov.StrikingDistance)
		}

		// googleNews drops brand and query but keeps the device filter.
		fake2 := newFakeGSCWith(t, 0, overviewResponder)
		h2 := newHarness(t, fake2.srv.URL, nil)
		h2.connectBound(t, domainSite)
		if _, err := h2.svc.GetOverview(h2.ctx, h2.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{
			Type: gsc.TypeGoogleNews, Device: "TABLET", BrandFilter: gsc.BrandBranded, QueryText: "acme",
		}}); err != nil {
			t.Fatalf("googleNews GetOverview: %v", err)
		}
		for _, c := range fake2.calls() {
			if _, ok := filterOf(c, "device"); !ok {
				t.Fatalf("googleNews call %+v lost the device filter", c)
			}
			if _, ok := filterOf(c, "query"); ok {
				t.Fatalf("googleNews call %+v keeps the query filter", c)
			}
		}
	})

	t.Run("a classified error aborts", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, func(body saBody) (int, string) {
			if slices.Equal(body.Dimensions, []string{"country"}) {
				return http.StatusTooManyRequests, `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`
			}
			return overviewResponder(body)
		})
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		if _, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{}); !errors.Is(err, domain.ErrQuotaExhausted) {
			t.Fatalf("error = %v, want ErrQuotaExhausted", err)
		}
	})
}

// tableResponder serves a 60-row current window and a 5-row previous window.
func tableResponder(body saBody) (int, string) {
	var rows []wireRow
	switch body.StartDate {
	case prev28Start:
		for i := 25; i < 30; i++ {
			rows = append(rows, wireRow{Keys: []string{fmt.Sprintf("q-%d", i)}, Clicks: 3, Impressions: 30, CTR: 0.1, Position: f64(9)})
		}
	default:
		for i := body.StartRow; i < 60 && len(rows) < body.RowLimit; i++ {
			rows = append(rows, wireRow{Keys: []string{fmt.Sprintf("q-%d", i)}, Clicks: int64(100 - i), Impressions: 1000, CTR: float64(100-i) / 1000, Position: f64(float64(i%20 + 1))})
		}
	}
	return http.StatusOK, rowsBody(rows)
}

func TestGetTable_PaginationAndPrevClicks(t *testing.T) {
	fake := newFakeGSCWith(t, 0, tableResponder)
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, domainSite)

	tbl, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{Dimension: "query", Page: 2, Size: 25})
	if err != nil {
		t.Fatalf("GetTable: %v", err)
	}
	var cur, prev []saBody
	for _, c := range fake.calls() {
		if c.StartDate == prev28Start {
			prev = append(prev, c)
		} else {
			cur = append(cur, c)
		}
	}
	if len(cur) != 1 || cur[0].RowLimit != 26 || cur[0].StartRow != 25 || !slices.Equal(cur[0].Dimensions, []string{"query"}) {
		t.Fatalf("current calls = %+v, want rowLimit 26 startRow 25", cur)
	}
	if len(prev) != 1 || prev[0].RowLimit != 1000 || prev[0].StartRow != 0 || prev[0].EndDate != prev28End {
		t.Fatalf("previous calls = %+v, want the top 1000", prev)
	}
	if !tbl.Connected || tbl.Dimension != "query" || tbl.Page != 2 || tbl.PageSize != 25 || !tbl.HasNextPage || tbl.TotalCount != nil || len(tbl.Rows) != 25 {
		t.Fatalf("table = %+v (rows %d)", tbl, len(tbl.Rows))
	}
	first := tbl.Rows[0]
	if first.Key != "q-25" || first.Clicks != 75 || first.PrevClicks == nil || *first.PrevClicks != 3 || first.Position == nil || *first.Position != 6 {
		t.Fatalf("first row = %+v", first)
	}
	// The previous period returned fewer than 1000 rows, so an absent key had zero clicks.
	if last := tbl.Rows[24]; last.Key != "q-49" || last.PrevClicks == nil || *last.PrevClicks != 0 {
		t.Fatalf("last row = %+v, want q-49 with prev clicks 0", last)
	}

	last, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{Page: 3, Size: 25})
	if err != nil {
		t.Fatalf("GetTable page 3: %v", err)
	}
	if last.HasNextPage || last.TotalCount == nil || *last.TotalCount != 60 || len(last.Rows) != 10 || last.Dimension != "query" {
		t.Fatalf("last page = %+v (rows %d)", last, len(last.Rows))
	}

	// Before the floor there is no previous period: no query and nil prev clicks.
	before := len(fake.calls())
	old, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{DashboardFilter: gsc.DashboardFilter{Range: gsc.PresetLast16Months}, Page: 1, Size: 25})
	if err != nil {
		t.Fatalf("GetTable 16 months: %v", err)
	}
	if n := len(fake.calls()) - before; n != 1 {
		t.Fatalf("16-month table made %d calls, want 1", n)
	}
	for _, r := range old.Rows {
		if r.PrevClicks != nil {
			t.Fatalf("row %+v has prev clicks before the floor", r)
		}
	}

	for _, bad := range []gsc.TableQuery{{Dimension: "country"}, {Page: -1}, {Size: 1001}, {DashboardFilter: gsc.DashboardFilter{Type: gsc.TypeDiscover}, Dimension: "query"}} {
		if _, err := h.svc.GetTable(h.ctx, h.projectID, bad); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("table %+v error = %v, want ErrValidation", bad, err)
		}
	}
	// discover defaults to the page dimension.
	disc, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{DashboardFilter: gsc.DashboardFilter{Type: gsc.TypeDiscover}})
	if err != nil || disc.Dimension != "page" || disc.Page != 1 || disc.PageSize != 25 {
		t.Fatalf("discover table = %+v, %v", disc, err)
	}
}

func TestGetChanges_GainedAndLostAcrossPeriods(t *testing.T) {
	fake := newFakeGSCWith(t, 0, func(body saBody) (int, string) {
		if body.StartDate == prev28Start {
			return http.StatusOK, rowsBody([]wireRow{{Keys: []string{"/a"}, Clicks: 2, Impressions: 20}, {Keys: []string{"/b"}, Clicks: 9, Impressions: 90}})
		}
		return http.StatusOK, rowsBody([]wireRow{{Keys: []string{"/a"}, Clicks: 7, Impressions: 70}, {Keys: []string{"/b"}, Clicks: 1, Impressions: 10}})
	})
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, domainSite)

	ch, err := h.svc.GetChanges(h.ctx, h.projectID, gsc.ChangesQuery{Dimension: "page"})
	if err != nil {
		t.Fatalf("GetChanges: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 2 || calls[0].RowLimit != 1000 || calls[1].RowLimit != 1000 || !slices.Equal(calls[0].Dimensions, []string{"page"}) {
		t.Fatalf("calls = %+v, want two page queries at rowLimit 1000", calls)
	}
	if !ch.Connected || len(ch.Gained) != 1 || ch.Gained[0] != (gsc.ClickChange{Key: "/a", CurrentClicks: 7, PreviousClicks: 2, Delta: 5}) ||
		len(ch.Lost) != 1 || ch.Lost[0].Key != "/b" || ch.Lost[0].Delta != -8 {
		t.Fatalf("changes = %+v", ch)
	}

	old, err := h.svc.GetChanges(h.ctx, h.projectID, gsc.ChangesQuery{DashboardFilter: gsc.DashboardFilter{Range: gsc.PresetLast16Months}})
	if err != nil || old.Gained == nil || old.Lost == nil || len(old.Gained)+len(old.Lost) != 0 || len(fake.calls()) != 2 {
		t.Fatalf("16-month changes = %+v, %v, calls %d; want empty lists and no query", old, err, len(fake.calls()))
	}
}

func TestGetDetail_RelatedTop10(t *testing.T) {
	const key = "https://www.example.com/pricing"
	fake := newFakeGSCWith(t, 0, func(body saBody) (int, string) {
		if slices.Equal(body.Dimensions, []string{"query"}) {
			var rows []wireRow
			for i := range 15 { // more than asked, so the service must cap
				rows = append(rows, wireRow{Keys: []string{fmt.Sprintf("rel-%d", i)}, Clicks: int64(20 - i), Impressions: 100, CTR: 0.1, Position: f64(4)})
			}
			return http.StatusOK, rowsBody(rows)
		}
		return http.StatusOK, rowsBody([]wireRow{{Keys: []string{body.EndDate}, Clicks: 2, Impressions: 20, CTR: 0.1, Position: f64(3)}})
	})
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, domainSite)

	d, err := h.svc.GetDetail(h.ctx, h.projectID, gsc.DetailQuery{Dimension: "page", Key: key, DashboardFilter: gsc.DashboardFilter{PageText: "/blog"}})
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	calls := fake.calls()
	if len(calls) != 3 {
		t.Fatalf("calls = %d, want current, previous and related", len(calls))
	}
	for _, c := range calls {
		f, ok := filterOf(c, "page")
		if !ok || f.Operator != "equals" || f.Expression != key {
			t.Fatalf("call %+v lacks the page equals filter", c)
		}
		if slices.Equal(c.Dimensions, []string{"date"}) && c.RowLimit != 1000 {
			t.Fatalf("daily call rowLimit = %d, want 1000", c.RowLimit)
		}
	}
	related := callsWithDims(calls, "query")
	if len(related) != 1 || related[0].RowLimit != 10 || related[0].Type != "web" {
		t.Fatalf("related calls = %+v, want one web query at rowLimit 10", related)
	}
	if !d.Connected || len(d.Related) != 10 || d.Related[0].Key != "rel-0" || d.Related[0].PrevClicks != nil {
		t.Fatalf("related = %+v", d.Related)
	}
	if len(d.Trend) != 28 || d.Trend[27].Clicks != 2 || d.PrevTotals == nil || len(d.PrevTrend) != 28 || d.Totals.Clicks != 2 {
		t.Fatalf("detail trend = %d points, totals %+v prev %+v", len(d.Trend), d.Totals, d.PrevTotals)
	}

	// A query key on web uses a query equals filter and asks for related pages.
	before := len(fake.calls())
	if _, err := h.svc.GetDetail(h.ctx, h.projectID, gsc.DetailQuery{Dimension: "query", Key: "b2b seo", DashboardFilter: gsc.DashboardFilter{BrandFilter: gsc.BrandBranded}}); err != nil {
		t.Fatalf("GetDetail query: %v", err)
	}
	for _, c := range fake.calls()[before:] {
		if f, ok := filterOf(c, "query"); !ok || f.Operator != "equals" || f.Expression != "b2b seo" {
			t.Fatalf("query detail call %+v lacks the query equals filter", c)
		}
		if _, ok := filterOf(c, "brandedClassification"); ok {
			t.Fatalf("query detail call %+v keeps the brand filter", c)
		}
	}
	if pages := callsWithDims(fake.calls()[before:], "page"); len(pages) != 1 || pages[0].RowLimit != 10 {
		t.Fatalf("related page calls = %+v", pages)
	}

	for _, bad := range []gsc.DetailQuery{{Dimension: "page"}, {Dimension: "device", Key: "x"}, {DashboardFilter: gsc.DashboardFilter{Type: gsc.TypeDiscover}, Dimension: "query", Key: "x"}} {
		if _, err := h.svc.GetDetail(h.ctx, h.projectID, bad); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("detail %+v error = %v, want ErrValidation", bad, err)
		}
	}
}

func TestGSCOverview_EmptyPropertyZeroFillsWithoutNaN(t *testing.T) {
	fake := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, `{}` })
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, prefixSite)

	ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{})
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	if ov.Totals != (gsc.Totals{0, 0, 0, nil}) || ov.PrevTotals == nil || *ov.PrevTotals != (gsc.Totals{}) {
		t.Fatalf("totals = %+v prev %+v, want zeros with a nil position", ov.Totals, ov.PrevTotals)
	}
	if len(ov.Trend) != 28 || len(ov.PrevTrend) != 28 {
		t.Fatalf("trend points = %d / %d, want 28", len(ov.Trend), len(ov.PrevTrend))
	}
	for _, p := range append(append([]gsc.TrendPoint(nil), ov.Trend...), ov.PrevTrend...) {
		if p.Clicks != 0 || p.Impressions != 0 || p.CTR != 0 || p.Position != nil {
			t.Fatalf("point %+v is not zero", p)
		}
	}
	if ov.StrikingDistance == nil || len(ov.StrikingDistance) != 0 || ov.Countries == nil || len(ov.Countries) != 0 {
		t.Fatalf("lists = %#v %#v, want empty non-nil", ov.StrikingDistance, ov.Countries)
	}
	if ov.BrandClassified == nil || *ov.BrandClassified {
		t.Fatalf("BrandClassified = %v, want false", ov.BrandClassified)
	}
	raw, err := json.Marshal(ov)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	s := string(raw)
	for _, want := range []string{`"connected":true`, `"totals":{"clicks":0,"impressions":0,"ctr":0,"position":null}`, `"striking_distance":[]`, `"countries":[]`, `"brand_classified":false`, `"prev_start_date":"2026-10-05"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("overview JSON %s lacks %s", s, want)
		}
	}
	if strings.Contains(s, "NaN") {
		t.Fatalf("overview JSON carries NaN: %s", s)
	}

	tbl, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{})
	if err != nil || tbl.Rows == nil || len(tbl.Rows) != 0 || tbl.HasNextPage || tbl.TotalCount == nil || *tbl.TotalCount != 0 {
		t.Fatalf("empty table = %+v, %v", tbl, err)
	}
	if raw, err := json.Marshal(tbl); err != nil || !strings.Contains(string(raw), `"rows":[]`) {
		t.Fatalf("empty table JSON = %s, %v", raw, err)
	}
}

func TestGetOverview_UnconnectedAndUnboundReturnDisconnectedShapes(t *testing.T) {
	srv := dummyvendor.New(t)
	h := newHarness(t, srv.URL(), nil)

	check := func(label string) {
		t.Helper()
		ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{})
		if err != nil || ov.Connected || ov.Trend == nil || ov.StrikingDistance == nil || ov.Countries == nil {
			t.Fatalf("%s overview = %+v, %v; want Connected false, nil error, empty lists", label, ov, err)
		}
		tbl, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{})
		if err != nil || tbl.Connected || tbl.Rows == nil {
			t.Fatalf("%s table = %+v, %v", label, tbl, err)
		}
		ch, err := h.svc.GetChanges(h.ctx, h.projectID, gsc.ChangesQuery{})
		if err != nil || ch.Connected || ch.Gained == nil || ch.Lost == nil {
			t.Fatalf("%s changes = %+v, %v", label, ch, err)
		}
		d, err := h.svc.GetDetail(h.ctx, h.projectID, gsc.DetailQuery{Dimension: "page", Key: "https://www.example.com/"})
		if err != nil || d.Connected || d.Related == nil || d.Trend == nil {
			t.Fatalf("%s detail = %+v, %v", label, d, err)
		}
		if raw, err := json.Marshal(ov); err != nil || !strings.Contains(string(raw), `"connected":false`) {
			t.Fatalf("%s overview JSON = %s, %v", label, raw, err)
		}
	}
	check("unconnected")
	h.connect(t, h.projectID, accountA)
	check("unbound")
	if n := len(srv.Calls()); n != 0 {
		t.Fatalf("upstream calls = %d, want 0", n)
	}

	var _ gsc.GSCReader = h.svc
}

func TestGetOverview_IneligibleBrandProbeDegradesToUnclassified(t *testing.T) {
	fake := newFakeGSCWith(t, 0, func(body saBody) (int, string) {
		if slices.Equal(body.Dimensions, []string{"brandedClassification"}) {
			return http.StatusBadRequest, `{"error":{"code":400,"message":"brandedClassification is not available for this property","status":"INVALID_ARGUMENT"}}`
		}
		return overviewResponder(body)
	})
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, domainSite)

	ov, err := h.svc.GetOverview(h.ctx, h.projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{
		Country: "usa", Device: "desktop", PageText: "/blog",
	}})
	if err != nil {
		t.Fatalf("GetOverview with an ineligible brand probe: %v", err)
	}
	if ov.BrandClassified == nil || *ov.BrandClassified {
		t.Fatalf("BrandClassified = %v, want false", ov.BrandClassified)
	}
	if !ov.Connected || ov.Totals.Clicks != 4 || ov.PrevTotals == nil || len(ov.Trend) != 28 || len(ov.StrikingDistance) != 1 || len(ov.Countries) != 1 {
		t.Fatalf("other sections not populated: %+v", ov)
	}
	raw, err := json.Marshal(ov)
	if err != nil || !strings.Contains(string(raw), `"brand_classified":false`) {
		t.Fatalf("overview JSON = %s, %v", raw, err)
	}
	probe := callsWithDims(fake.calls(), "brandedClassification")
	if len(probe) != 1 || probe[0].RowLimit != 2 || len(probe[0].DimensionFilterGroups) != 0 {
		t.Fatalf("probe calls = %+v, want one at rowLimit 2 without filter groups", probe)
	}

	// Any other probe failure still aborts the overview.
	quota := newFakeGSCWith(t, 0, func(body saBody) (int, string) {
		if slices.Equal(body.Dimensions, []string{"brandedClassification"}) {
			return http.StatusTooManyRequests, `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`
		}
		return overviewResponder(body)
	})
	hq := newHarness(t, quota.srv.URL, nil)
	hq.connectBound(t, domainSite)
	if _, err := hq.svc.GetOverview(hq.ctx, hq.projectID, gsc.OverviewQuery{}); !errors.Is(err, domain.ErrQuotaExhausted) {
		t.Fatalf("probe 429 error = %v, want ErrQuotaExhausted", err)
	}
}

func TestGetTable_OutOfRangePageAndTruncatedPrevious(t *testing.T) {
	fake := newFakeGSCWith(t, 0, func(body saBody) (int, string) {
		if body.StartDate == prev28Start {
			// A full previous top list with no zero-click row: absent keys are unknown.
			rows := []wireRow{{Keys: []string{"q-0"}, Clicks: 50, Impressions: 500}}
			for i := 1; i < body.RowLimit; i++ {
				rows = append(rows, wireRow{Keys: []string{fmt.Sprintf("p-%d", i)}, Clicks: 1, Impressions: 10})
			}
			return http.StatusOK, rowsBody(rows)
		}
		return tableResponder(body)
	})
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, domainSite)

	tbl, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{Page: 1, Size: 25})
	if err != nil {
		t.Fatalf("GetTable: %v", err)
	}
	if prev := fake.calls(); len(prev) != 2 {
		t.Fatalf("calls = %d, want current and previous", len(prev))
	}
	if len(tbl.Rows) != 25 || tbl.Rows[0].Key != "q-0" || tbl.Rows[0].PrevClicks == nil || *tbl.Rows[0].PrevClicks != 50 {
		t.Fatalf("first row = %+v, want q-0 with prev clicks 50", tbl.Rows[0])
	}
	if r := tbl.Rows[1]; r.Key != "q-1" || r.PrevClicks != nil {
		t.Fatalf("row %+v absent from a full 1000-row previous list must have nil prev clicks", r)
	}

	out, err := h.svc.GetTable(h.ctx, h.projectID, gsc.TableQuery{Page: 10, Size: 25})
	if err != nil {
		t.Fatalf("GetTable page 10: %v", err)
	}
	if !out.Connected || out.HasNextPage || out.TotalCount != nil || out.Rows == nil || len(out.Rows) != 0 || out.Page != 10 {
		t.Fatalf("out-of-range page = %+v (total %v), want no rows, no next page and nil total_count", out, out.TotalCount)
	}
}
