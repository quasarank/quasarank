package ga4_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// runReportPath is the Data API runReport path of the harness property.
const runReportPath = "/v1beta/" + testPropertyPath + ":runReport"

// fakeRow is one runReport row: dimension values, then metric values.
type fakeRow struct {
	dims    []string
	metrics []string
}

// genRows builds n synthetic rows starting at index from. Dimension values are
// "<dimension>-<index>" and every metric value is index+1.
func genRows(dims, metrics []string, from, n int) []fakeRow {
	out := make([]fakeRow, n)
	for i := range n {
		idx := from + i
		r := fakeRow{}
		for _, d := range dims {
			r.dims = append(r.dims, d+"-"+strconv.Itoa(idx))
		}
		for range metrics {
			r.metrics = append(r.metrics, strconv.Itoa(idx+1))
		}
		out[i] = r
	}
	return out
}

// reportCassette answers one POST path runReport with headers for dims and
// metrics, the rows, and rowCount. metadata is a raw JSON object or "".
func reportCassette(path string, dims, metrics []string, rows []fakeRow, rowCount int, metadata string) dummyvendor.Cassette {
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
		"rowCount":      rowCount,
		"propertyQuota": map[string]any{"tokensPerDay": map[string]int{"consumed": 7, "remaining": 199993}},
	}
	var dh, mh []header
	for _, d := range dims {
		dh = append(dh, header{d})
	}
	for _, m := range metrics {
		mh = append(mh, header{m})
	}
	body["dimensionHeaders"], body["metricHeaders"] = dh, mh
	rs := make([]row, len(rows))
	for i, r := range rows {
		for _, v := range r.dims {
			rs[i].DimensionValues = append(rs[i].DimensionValues, value{v})
		}
		for _, v := range r.metrics {
			rs[i].MetricValues = append(rs[i].MetricValues, value{v})
		}
	}
	body["rows"] = rs
	if metadata != "" {
		body["metadata"] = json.RawMessage(metadata)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return dummyvendor.Cassette{
		Vendor:     ga4Vendor,
		Name:       "inline-run-report",
		Provenance: "inline test response; synthetic",
		Request: dummyvendor.RequestSpec{
			Method:     http.MethodPost,
			Path:       path,
			Headers:    map[string]string{"Authorization": "Bearer " + testAccessToken},
			JSONFields: []string{"dateRanges.0.startDate", "dateRanges.0.endDate", "metrics", "limit", "keepEmptyRows", "returnPropertyQuota"},
		},
		Response: dummyvendor.ResponseSpec{Status: http.StatusOK, Body: raw},
	}
}

// Per-kind dimensions and metrics (spec 20 3.3).
var (
	landingDims     = []string{"hostName", "landingPage"}
	landingMetrics  = []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents", "sessionKeyEventRate"}
	pageMetrics     = []string{"screenPageViews", "activeUsers", "userEngagementDuration", "keyEvents"}
	keyEventMetrics = []string{"keyEvents", "totalUsers"}
	trafficMetrics  = []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents"}
	searchMetrics   = []string{"eventCount", "activeUsers", "sessions", "engagedSessions", "engagementRate"}
	audienceMetrics = []string{"activeUsers", "sessions", "engagementRate", "keyEvents"}
)

func (h *svcHarness) run(t *testing.T, req ga4.ReportRequest) *ga4.TabularReport {
	t.Helper()
	res, err := h.svc.RunReport(h.ctx, h.projectID, req)
	if err != nil {
		t.Fatalf("RunReport(%+v): %v", req, err)
	}
	if res.Tabular == nil || res.Overview != nil || res.Health != nil {
		t.Fatalf("RunReport(%+v) = %+v, want a tabular report only", req, res)
	}
	return res.Tabular
}

func requestBody(t *testing.T, c dummyvendor.Call) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(c.Body, &body); err != nil {
		t.Fatalf("request body: %v (%s)", err, c.Body)
	}
	return body
}

func firstDim(r ga4.Row, dim string) string { return r.Dimensions[dim] }

func TestRunReport_UnknownKindZeroUpstreamCalls(t *testing.T) {
	h := newSvcHarness(t, testPropertyPath)
	for _, kind := range []string{"unknown_kind", "", "ORGANIC_LANDING_PAGES"} {
		_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: kind})
		requireErrIs(t, err, domain.ErrValidation)
	}
	// Every other invalid parameter is rejected before any lookup too.
	_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Channel: "all"})
	requireErrIs(t, err, domain.ErrValidation)
	h.requireCalls(t, 0)
	if h.access.tokenCalls != 0 {
		t.Fatalf("token mints = %d, want 0", h.access.tokenCalls)
	}
	if gets, _ := h.repo.counts(); gets != 0 || len(h.projects.calls) != 0 {
		t.Fatalf("lookups = %d repo, %d projects; want 0", gets, len(h.projects.calls))
	}
}

func TestRunReport_ConnectionStates(t *testing.T) {
	t.Run("no row is ErrNotConnected", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.repo.conn = nil
		_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages})
		requireErrIs(t, err, domain.ErrNotConnected)
		h.requireCalls(t, 0)
		if h.access.tokenCalls != 0 {
			t.Fatalf("token mints = %d, want 0", h.access.tokenCalls)
		}
	})
	t.Run("a NULL property is ErrPropertyNotSelected", func(t *testing.T) {
		h := newSvcHarness(t, "")
		_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindAudience})
		requireErrIs(t, err, domain.ErrPropertyNotSelected)
		h.requireCalls(t, 0)
		if h.access.tokenCalls != 0 {
			t.Fatalf("token mints = %d, want 0", h.access.tokenCalls)
		}
	})
	t.Run("an unknown project is ErrNotFound", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.projects.archived = true
		_, err := h.svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages})
		requireErrIs(t, err, domain.ErrNotFound)
		h.requireCalls(t, 0)
	})
}

// Wire fragments of the expected runReport bodies.
const (
	wireDates       = `"dateRanges":[{"startDate":"2026-11-04","endDate":"2026-12-01"}]`
	wireFlags       = `"keepEmptyRows":false,"returnPropertyQuota":true`
	wireOrganic     = `"dimensionFilter":` + organicFilterJSON
	wireKeyEventsGT = `"metricFilter":{"filter":{"fieldName":"keyEvents","numericFilter":{"operation":"GREATER_THAN","value":{"int64Value":"0"}}}}`
	wireSiteSearch  = `"dimensionFilter":{"andGroup":{"expressions":[` +
		`{"filter":{"fieldName":"eventName","stringFilter":{"matchType":"EXACT","value":"view_search_results"}}},` +
		`{"notExpression":{"filter":{"fieldName":"searchTerm","stringFilter":{"matchType":"EXACT","value":"(not set)"}}}}]}}`
)

func wireNames(names ...string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = `{"name":"` + n + `"}`
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func wireOrder(metric string) string {
	return `"orderBys":[{"metric":{"metricName":"` + metric + `"},"desc":true}]`
}

func wireBody(parts ...string) string { return "{" + strings.Join(parts, ",") + "}" }

func TestRunReport_TabularPayloadsPerKind(t *testing.T) {
	cases := []struct {
		name    string
		req     ga4.ReportRequest
		dims    []string
		metrics []string
		want    string
	}{
		{
			name: "organic_landing_pages", req: ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages},
			dims: landingDims, metrics: landingMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames(landingDims...), `"metrics":`+wireNames(landingMetrics...),
				wireOrganic, wireOrder("sessions"), `"limit":100`, wireFlags),
		},
		{
			name: "page_performance default", req: ga4.ReportRequest{Kind: ga4.KindPagePerformance},
			dims: []string{"hostName", "pagePath"}, metrics: pageMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("hostName", "pagePath"), `"metrics":`+wireNames(pageMetrics...),
				wireOrganic, wireOrder("screenPageViews"), `"limit":100`, wireFlags),
		},
		{
			name: "page_performance include_date", req: ga4.ReportRequest{Kind: ga4.KindPagePerformance, IncludeDate: true},
			dims: []string{"hostName", "pagePath", "date"}, metrics: pageMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("hostName", "pagePath", "date"), `"metrics":`+wireNames(pageMetrics...),
				wireOrganic, wireOrder("screenPageViews"), `"limit":100`, wireFlags),
		},
		{
			name: "page_performance channel all", req: ga4.ReportRequest{Kind: ga4.KindPagePerformance, Channel: "all", Limit: intp(50), Offset: intp(50)},
			dims: []string{"hostName", "pagePath"}, metrics: pageMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("hostName", "pagePath"), `"metrics":`+wireNames(pageMetrics...),
				wireOrder("screenPageViews"), `"limit":50`, `"offset":50`, wireFlags),
		},
		{
			name: "key_events event", req: ga4.ReportRequest{Kind: ga4.KindKeyEvents},
			dims: []string{"eventName"}, metrics: keyEventMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("eventName"), `"metrics":`+wireNames(keyEventMetrics...),
				wireOrganic, wireKeyEventsGT, wireOrder("keyEvents"), `"limit":100`, wireFlags),
		},
		{
			name: "key_events event_and_landing_page", req: ga4.ReportRequest{Kind: ga4.KindKeyEvents, Breakdown: "event_and_landing_page"},
			dims: []string{"eventName", "hostName", "landingPage"}, metrics: keyEventMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("eventName", "hostName", "landingPage"), `"metrics":`+wireNames(keyEventMetrics...),
				wireOrganic, wireKeyEventsGT, wireOrder("keyEvents"), `"limit":100`, wireFlags),
		},
		{
			name: "key_events channel all", req: ga4.ReportRequest{Kind: ga4.KindKeyEvents, Channel: "all"},
			dims: []string{"eventName"}, metrics: keyEventMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("eventName"), `"metrics":`+wireNames(keyEventMetrics...),
				wireKeyEventsGT, wireOrder("keyEvents"), `"limit":100`, wireFlags),
		},
		{
			name: "traffic_acquisition channel_group", req: ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition},
			dims: []string{"sessionDefaultChannelGroup"}, metrics: trafficMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("sessionDefaultChannelGroup"), `"metrics":`+wireNames(trafficMetrics...),
				wireOrder("sessions"), `"limit":100`, wireFlags),
		},
		{
			name: "traffic_acquisition source_medium", req: ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition, Breakdown: "source_medium"},
			dims: []string{"sessionSourceMedium"}, metrics: trafficMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("sessionSourceMedium"), `"metrics":`+wireNames(trafficMetrics...),
				wireOrder("sessions"), `"limit":1000`, wireFlags),
		},
		{
			name: "traffic_acquisition campaign", req: ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition, Breakdown: "campaign"},
			dims: []string{"sessionCampaignName"}, metrics: trafficMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("sessionCampaignName"), `"metrics":`+wireNames(trafficMetrics...),
				wireOrder("sessions"), `"limit":100`, wireFlags),
		},
		{
			name: "site_search", req: ga4.ReportRequest{Kind: ga4.KindSiteSearch},
			dims: []string{"searchTerm"}, metrics: searchMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("searchTerm"), `"metrics":`+wireNames(searchMetrics...),
				wireSiteSearch, wireOrder("eventCount"), `"limit":1000`, wireFlags),
		},
		{
			name: "audience device", req: ga4.ReportRequest{Kind: ga4.KindAudience},
			dims: []string{"deviceCategory"}, metrics: audienceMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("deviceCategory"), `"metrics":`+wireNames(audienceMetrics...),
				wireOrganic, wireOrder("activeUsers"), `"limit":100`, wireFlags),
		},
		{
			name: "audience country", req: ga4.ReportRequest{Kind: ga4.KindAudience, Breakdown: "country"},
			dims: []string{"country"}, metrics: audienceMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("country"), `"metrics":`+wireNames(audienceMetrics...),
				wireOrganic, wireOrder("activeUsers"), `"limit":100`, wireFlags),
		},
		{
			name: "audience new_vs_returning channel all", req: ga4.ReportRequest{Kind: ga4.KindAudience, Breakdown: "new_vs_returning", Channel: "all"},
			dims: []string{"newVsReturning"}, metrics: audienceMetrics,
			want: wireBody(wireDates, `"dimensions":`+wireNames("newVsReturning"), `"metrics":`+wireNames(audienceMetrics...),
				wireOrder("activeUsers"), `"limit":100`, wireFlags),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newSvcHarness(t, testPropertyPath)
			total := 2
			if c.req.Offset != nil {
				total += *c.req.Offset
			}
			h.srv.Enqueue(reportCassette(runReportPath, c.dims, c.metrics, genRows(c.dims, c.metrics, 0, 2), total, ""))

			rep := h.run(t, c.req)
			calls := h.requireCalls(t, 1)
			if calls[0].Path != runReportPath || calls[0].Method != http.MethodPost {
				t.Fatalf("call = %s %s, want POST %s", calls[0].Method, calls[0].Path, runReportPath)
			}
			assertJSONEqual(t, calls[0].Body, c.want)

			if rep.Source != "ga4" || rep.Kind != c.req.Kind || rep.RowCount != 2 || len(rep.Rows) != 2 || rep.TotalRowCount != total {
				t.Fatalf("report = %+v", rep)
			}
			if rep.Rows[0].Dimensions[c.dims[0]] != c.dims[0]+"-0" {
				t.Fatalf("first row = %+v", rep.Rows[0])
			}
			if rep.Warnings == nil || len(rep.Warnings) != 0 || rep.Comparison != nil {
				t.Fatalf("warnings = %#v, comparison = %+v; want [] and none", rep.Warnings, rep.Comparison)
			}
			if rep.Request.StartDate != "2026-11-04" || rep.Request.EndDate != "2026-12-01" {
				t.Fatalf("request echo = %+v", rep.Request)
			}
		})
	}
}

func TestRunReport_PaginationAndBufferedSecondaryFetch(t *testing.T) {
	t.Run("page info from offset and total", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 100), 250, ""))
		first := h.run(t, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Limit: intp(100)})
		if !first.PageInfo.HasMore || first.PageInfo.NextOffset == nil || *first.PageInfo.NextOffset != 100 ||
			first.RowCount != 100 || first.TotalRowCount != 250 {
			t.Fatalf("offset 0 = rows %d total %d page %+v", first.RowCount, first.TotalRowCount, first.PageInfo)
		}

		h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 200, 50), 250, ""))
		last := h.run(t, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Limit: intp(100), Offset: intp(200)})
		if last.PageInfo.HasMore || last.PageInfo.NextOffset != nil || last.RowCount != 50 {
			t.Fatalf("offset 200 = rows %d page %+v", last.RowCount, last.PageInfo)
		}
		raw, err := json.Marshal(ga4.ReportResult{Tabular: last})
		if err != nil || !bytes.Contains(raw, []byte(`"page_info":{"has_more":false,"next_offset":null}`)) {
			t.Fatalf("page_info JSON = %s, %v", raw, err)
		}
		calls := h.requireCalls(t, 2)
		if b := requestBody(t, calls[1]); b["offset"] != float64(200) || b["limit"] != float64(100) {
			t.Fatalf("second request = %v", b)
		}
	})

	searchDims := []string{"searchTerm"}
	t.Run("site_search past the buffer makes one secondary call", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, searchDims, searchMetrics, genRows(searchDims, searchMetrics, 0, 1000), 1500, ""))
		h.srv.Enqueue(reportCassette(runReportPath, searchDims, searchMetrics, genRows(searchDims, searchMetrics, 950, 100), 1500, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindSiteSearch, Limit: intp(100), Offset: intp(950)})
		calls := h.requireCalls(t, 2)
		if b := requestBody(t, calls[0]); b["limit"] != float64(1000) || b["offset"] != nil {
			t.Fatalf("buffer request = %v, want limit 1000 at offset 0", b)
		}
		if b := requestBody(t, calls[1]); b["limit"] != float64(100) || b["offset"] != float64(950) {
			t.Fatalf("secondary request = %v, want (950, 100)", b)
		}
		if rep.RowCount != 100 || firstDim(rep.Rows[0], "searchTerm") != "searchTerm-950" ||
			firstDim(rep.Rows[99], "searchTerm") != "searchTerm-1049" || rep.TotalRowCount != 1500 {
			t.Fatalf("page = %d rows from %q, total %d", rep.RowCount, firstDim(rep.Rows[0], "searchTerm"), rep.TotalRowCount)
		}
		if !rep.PageInfo.HasMore || *rep.PageInfo.NextOffset != 1050 {
			t.Fatalf("page info = %+v", rep.PageInfo)
		}
	})

	t.Run("site_search inside the buffer slices it with one call", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, searchDims, searchMetrics, genRows(searchDims, searchMetrics, 0, 1000), 1500, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindSiteSearch, Limit: intp(100), Offset: intp(900)})
		h.requireCalls(t, 1)
		if rep.RowCount != 100 || firstDim(rep.Rows[0], "searchTerm") != "searchTerm-900" ||
			firstDim(rep.Rows[99], "searchTerm") != "searchTerm-999" {
			t.Fatalf("page = %d rows from %q", rep.RowCount, firstDim(rep.Rows[0], "searchTerm"))
		}
		if !rep.PageInfo.HasMore || *rep.PageInfo.NextOffset != 1000 {
			t.Fatalf("page info = %+v", rep.PageInfo)
		}
	})

	t.Run("a complete buffer never makes a secondary call", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, searchDims, searchMetrics, genRows(searchDims, searchMetrics, 0, 3), 3, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindSiteSearch, Limit: intp(2), Offset: intp(2)})
		h.requireCalls(t, 1)
		if rep.RowCount != 1 || rep.PageInfo.HasMore || rep.PageInfo.NextOffset != nil {
			t.Fatalf("page = %+v", rep)
		}
		beyond := newSvcHarness(t, testPropertyPath)
		beyond.srv.Enqueue(reportCassette(runReportPath, searchDims, searchMetrics, genRows(searchDims, searchMetrics, 0, 3), 3, ""))
		rep = beyond.run(t, ga4.ReportRequest{Kind: ga4.KindSiteSearch, Offset: intp(10)})
		beyond.requireCalls(t, 1)
		if rep.Rows == nil || rep.RowCount != 0 || rep.PageInfo.HasMore {
			t.Fatalf("past-the-end page = %+v", rep)
		}
	})
}

// eventRows builds key_events rows from name/keyEvents pairs.
func eventRows(pairs ...string) []fakeRow {
	out := make([]fakeRow, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, fakeRow{dims: []string{pairs[i]}, metrics: []string{pairs[i+1], "1"}})
	}
	return out
}

func TestRunReport_ComparisonUnionAndIncomplete(t *testing.T) {
	eventDims := []string{"eventName"}
	t.Run("key_events union keeps current order and nulls missing sides", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, eventRows("form_submit", "10", "demo_request", "4", "signup", "2"), 3, ""))
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, eventRows("demo_request", "8", "trial_start", "3"), 2, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true})

		calls := h.requireCalls(t, 2)
		wantRanges := []string{"2026-11-04..2026-12-01", "2026-10-07..2026-11-03"}
		for i, c := range calls {
			b := requestBody(t, c)
			dr := b["dateRanges"].([]any)[0].(map[string]any)
			if got := fmt.Sprint(dr["startDate"], "..", dr["endDate"]); got != wantRanges[i] || b["limit"] != float64(1000) {
				t.Fatalf("call %d = range %s limit %v; want %s limit 1000", i, got, b["limit"], wantRanges[i])
			}
		}
		if rep.Comparison == nil || rep.Comparison.PreviousStartDate != "2026-10-07" || rep.Comparison.PreviousEndDate != "2026-11-03" {
			t.Fatalf("comparison = %+v", rep.Comparison)
		}
		var keys []string
		for _, r := range rep.Comparison.Rows {
			keys = append(keys, r.Key["eventName"])
		}
		if !slices.Equal(keys, []string{"form_submit", "demo_request", "signup", "trial_start"}) {
			t.Fatalf("union keys = %v", keys)
		}
		if rep.Comparison.Rows[0].Previous != nil || rep.Comparison.Rows[3].Current != nil {
			t.Fatalf("missing sides = %+v / %+v, want nil", rep.Comparison.Rows[0], rep.Comparison.Rows[3])
		}
		if pc := rep.Comparison.Rows[1].PercentChange["keyEvents"]; pc == nil || *pc != -0.5 {
			t.Fatalf("demo_request percent change = %v, want -0.5", pc)
		}
		if rep.RowCount != 3 || rep.Rows[0].Dimensions["eventName"] != "form_submit" || len(rep.Warnings) != 0 {
			t.Fatalf("rows %d, warnings %v", rep.RowCount, rep.Warnings)
		}
		raw, err := json.Marshal(ga4.ReportResult{Tabular: rep})
		if err != nil || !bytes.Contains(raw, []byte(`"previous":null`)) || !bytes.Contains(raw, []byte(`"current":null`)) {
			t.Fatalf("comparison JSON = %s, %v", raw, err)
		}
	})

	t.Run("a capped current period is comparison_incomplete", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, genRows(eventDims, keyEventMetrics, 0, 1000), 1200, ""))
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, eventRows("demo_request", "8"), 1, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true})
		h.requireCalls(t, 2)
		if !slices.Equal(rep.Warnings, []string{ga4.WarnComparisonIncomplete}) {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
		if rep.RowCount != 100 || !rep.PageInfo.HasMore || *rep.PageInfo.NextOffset != 100 || len(rep.Comparison.Rows) != 1001 {
			t.Fatalf("rows %d page %+v comparison rows %d", rep.RowCount, rep.PageInfo, len(rep.Comparison.Rows))
		}
	})

	t.Run("a capped previous period is comparison_incomplete", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, eventRows("demo_request", "8"), 1, ""))
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, genRows(eventDims, keyEventMetrics, 0, 1000), 1200, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true})
		h.requireCalls(t, 2)
		if !slices.Equal(rep.Warnings, []string{ga4.WarnComparisonIncomplete}) {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
	})

	t.Run("an explicit clamped range keeps end_date_clamped before comparison_incomplete", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, genRows(eventDims, keyEventMetrics, 0, 1000), 1200, ""))
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, nil, 0, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true, StartDate: "2026-11-25", EndDate: "2026-12-31"})
		calls := h.requireCalls(t, 2)
		if !slices.Equal(rep.Warnings, []string{ga4.WarnEndDateClamped, ga4.WarnComparisonIncomplete}) {
			t.Fatalf("warnings = %v", rep.Warnings)
		}
		prev := requestBody(t, calls[1])["dateRanges"].([]any)[0].(map[string]any)
		if prev["startDate"] != "2026-11-18" || prev["endDate"] != "2026-11-24" {
			t.Fatalf("previous range = %v", prev)
		}
	})

	for _, c := range []struct {
		name string
		req  ga4.ReportRequest
		dims []string
		mets []string
	}{
		{"audience new_vs_returning", ga4.ReportRequest{Kind: ga4.KindAudience, Breakdown: "new_vs_returning", ComparePreviousPeriod: true}, []string{"newVsReturning"}, audienceMetrics},
		{"traffic_acquisition channel_group", ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition, ComparePreviousPeriod: true}, []string{"sessionDefaultChannelGroup"}, trafficMetrics},
	} {
		t.Run(c.name+" compares", func(t *testing.T) {
			h := newSvcHarness(t, testPropertyPath)
			h.srv.Enqueue(reportCassette(runReportPath, c.dims, c.mets, genRows(c.dims, c.mets, 0, 2), 2, ""))
			h.srv.Enqueue(reportCassette(runReportPath, c.dims, c.mets, genRows(c.dims, c.mets, 1, 2), 2, ""))
			rep := h.run(t, c.req)
			calls := h.requireCalls(t, 2)
			for _, call := range calls {
				if b := requestBody(t, call); b["limit"] != float64(1000) {
					t.Fatalf("limit = %v, want 1000", b["limit"])
				}
			}
			if rep.Comparison == nil || len(rep.Comparison.Rows) != 3 || rep.Comparison.Rows[0].Previous != nil ||
				rep.Comparison.Rows[2].Current != nil || rep.Comparison.Rows[1].Current == nil || rep.Comparison.Rows[1].Previous == nil {
				t.Fatalf("comparison = %+v", rep.Comparison)
			}
		})
	}
}

func TestRunReport_RestrictedKeyEventsNullInJSON(t *testing.T) {
	h := newSvcHarness(t, testPropertyPath)
	h.srv.Enqueue(dummyvendor.Load(t, ga4Vendor, "run-report-restricted-200"))
	rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages})
	if rep.Rows[0].Metrics["keyEvents"] != nil || rep.Rows[0].Metrics["sessions"] == nil {
		t.Fatalf("row metrics = %+v", rep.Rows[0].Metrics)
	}
	raw, err := json.Marshal(ga4.ReportResult{Tabular: rep})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"keyEvents":null`, `"sessionKeyEventRate":null`, `"has_limited_data":true`, `"source":"ga4"`, `"tokensPerDay"`} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Fatalf("report JSON lacks %s: %s", want, raw)
		}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var keys []string
	for k := range top {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"kind", "page_info", "quota", "report_metadata", "request", "row_count", "rows", "source", "total_row_count", "warnings"}
	if !slices.Equal(keys, want) {
		t.Fatalf("tabular keys = %v, want %v", keys, want)
	}
}

func TestReportResult_MarshalEmitsTheSetMember(t *testing.T) {
	if _, err := json.Marshal(ga4.ReportResult{}); err == nil {
		t.Fatal("an empty ReportResult must not marshal")
	}
	if _, err := json.Marshal(ga4.ReportResult{Tabular: &ga4.TabularReport{}, Health: &ga4.HealthReport{}}); err == nil {
		t.Fatal("a ReportResult with two members must not marshal")
	}
	raw, err := json.Marshal(ga4.ReportResult{Health: &ga4.HealthReport{Source: "ga4", Kind: ga4.KindMeasurementHealth}})
	if err != nil || !bytes.HasPrefix(raw, []byte(`{"source":"ga4","kind":"measurement_health"`)) {
		t.Fatalf("health JSON = %s, %v", raw, err)
	}
	raw, err = json.Marshal(ga4.ReportResult{Overview: &ga4.OverviewReport{Source: "ga4", Kind: ga4.KindOrganicOverview}})
	if err != nil || !bytes.HasPrefix(raw, []byte(`{"source":"ga4","kind":"organic_overview"`)) {
		t.Fatalf("overview JSON = %s, %v", raw, err)
	}
}

func TestRunReport_CacheVersioningAndRefresh(t *testing.T) {
	h := newSvcHarness(t, testPropertyPath)
	req := ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages}
	h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 2), 2, ""))
	first := h.run(t, req)
	h.requireCalls(t, 1)

	// The entry lives under the versioned ga4_reports key of the resolved request.
	canon, err := json.Marshal(first.Request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	key := ga4.ReportsCacheKey(h.projectID, testPropertyPath, h.repo.conn.UpdatedAt, ga4.KindOrganicLandingPages, canon)
	if hit := h.cachedKeys(t, map[string]string{key: ga4.NamespaceReports}); !hit[key] {
		t.Fatalf("no ga4_reports entry at %s", key)
	}

	again := h.run(t, req)
	h.requireCalls(t, 1)
	a, _ := json.Marshal(ga4.ReportResult{Tabular: first})
	b, _ := json.Marshal(ga4.ReportResult{Tabular: again})
	if !bytes.Equal(a, b) {
		t.Fatalf("cached report differs:\n%s\n%s", a, b)
	}

	// A different resolved request is a different key.
	h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 2), 2, ""))
	h.run(t, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Limit: intp(50)})
	h.requireCalls(t, 2)

	// refresh bypasses and rewrites the entry.
	h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 5, 2), 2, ""))
	fresh := h.run(t, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Refresh: true})
	h.requireCalls(t, 3)
	if fresh.Rows[0].Dimensions["landingPage"] != "landingPage-5" {
		t.Fatalf("refresh rows = %+v", fresh.Rows[0])
	}
	cached := h.run(t, req)
	h.requireCalls(t, 3)
	if cached.Rows[0].Dimensions["landingPage"] != "landingPage-5" {
		t.Fatalf("after refresh the cache holds %+v", cached.Rows[0])
	}

	// Explicit dates equal to the resolved defaults share the canonical key.
	explicit := ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, StartDate: "2026-11-04", EndDate: "2026-12-01"}
	if hit := h.run(t, explicit); hit.Rows[0].Dimensions["landingPage"] != "landingPage-5" {
		t.Fatalf("explicit-date hit = %+v", hit.Rows[0])
	}
	h.requireCalls(t, 3)

	// The entry expires after ReportsTTL.
	h.clk.Advance(ga4.ReportsTTL + time.Minute)
	h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 2), 2, ""))
	h.run(t, explicit)
	h.requireCalls(t, 4)
}

// Date warnings belong to the request, not to the cached report: requests that
// resolve to the same range share one entry, and each gets its own warnings.
func TestRunReport_CachedReportCarriesRequestDateWarnings(t *testing.T) {
	defaults := ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages}
	clamped := ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, StartDate: "2026-11-04", EndDate: "2026-12-31"}
	for _, c := range []struct {
		name          string
		first, second ga4.ReportRequest
		wantFirst     []string
		wantSecond    []string
	}{
		{"default then clamped", defaults, clamped, []string{}, []string{ga4.WarnEndDateClamped}},
		{"clamped then default", clamped, defaults, []string{ga4.WarnEndDateClamped}, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSvcHarness(t, testPropertyPath)
			h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 2), 2, ""))
			first := h.run(t, c.first)
			second := h.run(t, c.second)
			h.requireCalls(t, 1)
			if !slices.Equal(first.Warnings, c.wantFirst) || !slices.Equal(second.Warnings, c.wantSecond) {
				t.Fatalf("warnings = %#v then %#v; want %#v then %#v", first.Warnings, second.Warnings, c.wantFirst, c.wantSecond)
			}
			if second.Warnings == nil {
				t.Fatal("warnings must never be nil")
			}
		})
	}

	t.Run("a cached comparison keeps date-then-comparison order", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		eventDims := []string{"eventName"}
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, genRows(eventDims, keyEventMetrics, 0, 1000), 1200, ""))
		h.srv.Enqueue(reportCassette(runReportPath, eventDims, keyEventMetrics, eventRows("demo_request", "8"), 1, ""))
		plain := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true})
		hit := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true, StartDate: "2026-11-04", EndDate: "2026-12-31"})
		h.requireCalls(t, 2)
		if !slices.Equal(plain.Warnings, []string{ga4.WarnComparisonIncomplete}) ||
			!slices.Equal(hit.Warnings, []string{ga4.WarnEndDateClamped, ga4.WarnComparisonIncomplete}) {
			t.Fatalf("warnings = %v then %v", plain.Warnings, hit.Warnings)
		}
		again := h.run(t, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true})
		h.requireCalls(t, 2)
		if !slices.Equal(again.Warnings, []string{ga4.WarnComparisonIncomplete}) {
			t.Fatalf("warnings after a clamped hit = %v", again.Warnings)
		}
	})
}

// Review Focus 4, cache half: parameterized report caches are versioned by the
// connection's updated_at, so a rebind never serves a stale report, even when
// it rebinds the original property within one clock instant.
func TestBindProperty_RebindNeverServesStaleCache(t *testing.T) {
	h := newSvcHarness(t, "")
	bind := func(property string) {
		t.Helper()
		h.srv.Enqueue(summariesPage("",
			summary{"Acme Analytics", "properties/1", "Acme Marketing"},
			summary{"Acme Analytics", "properties/2", "Acme Docs"}))
		h.srv.Enqueue(propertyCassette(property, "Site "+property, "Europe/Berlin", "EUR"))
		if _, err := h.svc.BindProperty(h.ctx, h.projectID, property); err != nil {
			t.Fatalf("BindProperty(%s): %v", property, err)
		}
	}
	report := func(property string, wantCalls int) {
		t.Helper()
		before := len(h.srv.Calls())
		path := "/v1beta/" + property + ":runReport"
		if wantCalls > 0 {
			h.srv.Enqueue(reportCassette(path, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 1), 1, ""))
		}
		h.run(t, ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages})
		calls := h.srv.Calls()[before:]
		if len(calls) != wantCalls {
			t.Fatalf("report on %s made %d calls, want %d", property, len(calls), wantCalls)
		}
		for _, c := range calls {
			if c.Path != path {
				t.Fatalf("report hit %s, want %s", c.Path, path)
			}
		}
	}

	bind("properties/1")
	report("properties/1", 1)
	report("properties/1", 0) // served from ga4_reports

	bind("properties/2")
	report("properties/2", 1)

	// Same fakeclock instant: only the monotonic updated_at bump separates the versions.
	bind("properties/1")
	report("properties/1", 1)
	report("properties/1", 0)
}

// One report run spends a single UpstreamTimeout budget across all of its
// sequential calls, so a comparison fits the same REST write deadline as a
// single call. The first (current) call succeeds after most of the budget;
// the second (previous) call hangs and must fail when the shared budget
// expires, not after a fresh per-call timeout.
func TestRunReport_SequentialCallsShareOneUpstreamBudget(t *testing.T) {
	const budget = 500 * time.Millisecond
	eventDims := []string{"eventName"}
	current := reportCassette(runReportPath, eventDims, keyEventMetrics, eventRows("demo_request", "4"), 1, "").Response.Body

	var calls atomic.Int32
	closing := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != runReportPath {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		if calls.Add(1) == 1 {
			time.Sleep(budget * 6 / 10)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(current)
			return
		}
		select {
		case <-r.Context().Done():
		case <-closing:
		}
	}))
	t.Cleanup(func() {
		close(closing)
		srv.Close()
	})

	h := newSvcHarness(t, testPropertyPath)
	svc := ga4.NewService(ga4.ServiceOptions{
		Repo:            h.repo,
		Google:          h.access,
		Projects:        h.projects,
		HTTP:            netguard.NewTestClientAllowLoopback(),
		Cache:           h.cache,
		Endpoints:       ga4.Endpoints{AdminV1Beta: srv.URL + "/v1beta", AdminV1Alpha: srv.URL + "/v1alpha", Data: srv.URL + "/v1beta"},
		Now:             h.clk.Now,
		UpstreamTimeout: budget,
	})

	start := time.Now()
	_, err := svc.RunReport(h.ctx, h.projectID, ga4.ReportRequest{Kind: ga4.KindKeyEvents, ComparePreviousPeriod: true})
	elapsed := time.Since(start)

	requireErrIs(t, err, domain.ErrTransientUpstream)
	var apiErr *google.APIError
	if !errors.As(err, &apiErr) || !apiErr.Timeout || apiErr.API != string(ga4.APIData) {
		t.Fatalf("err = %#v, want a Data API timeout", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("upstream calls = %d, want 2", n)
	}
	// Two per-call budgets would take about 1.6 budgets; one shared budget about 1.
	if elapsed >= budget*14/10 {
		t.Fatalf("report failed after %v, want within one %v budget", elapsed, budget)
	}
}
