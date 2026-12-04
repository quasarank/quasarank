package ga4_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// organicFilterJSON is the exact spec 3.2 Organic Search dimension filter.
const organicFilterJSON = `{"filter":{"fieldName":"sessionDefaultChannelGroup","stringFilter":{"matchType":"EXACT","value":"Organic Search"}}}`

// landingReq is the organic_landing_pages request the landing cassettes answer.
func landingReq(offset int) ga4.RunReportRequest {
	return ga4.RunReportRequest{
		DateRange:       ga4.DateRange{StartDate: "2026-11-04", EndDate: "2026-12-01"},
		Dimensions:      []string{"hostName", "landingPage"},
		Metrics:         []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents", "sessionKeyEventRate"},
		DimensionFilter: ga4.OrganicSearchFilter(),
		OrderBys:        []ga4.OrderBy{{Metric: "sessions", Desc: true}},
		Limit:           100,
		Offset:          offset,
	}
}

// smallReq is a two-metric request for inline bodies.
func smallReq(offset int) ga4.RunReportRequest {
	return ga4.RunReportRequest{
		DateRange:  ga4.DateRange{StartDate: "2026-11-04", EndDate: "2026-12-01"},
		Dimensions: []string{"eventName"},
		Metrics:    []string{"keyEvents", "totalUsers"},
		Limit:      100,
		Offset:     offset,
	}
}

const smallHeaders = `"dimensionHeaders":[{"name":"eventName"}],"metricHeaders":[{"name":"keyEvents","type":"TYPE_INTEGER"},{"name":"totalUsers","type":"TYPE_INTEGER"}]`

func smallRow(event, keyEvents, users string) string {
	return `{"dimensionValues":[{"value":"` + event + `"}],"metricValues":[{"value":"` + keyEvents + `"},{"value":"` + users + `"}]}`
}

func f64(v float64) *float64 { return &v }

func isMalformed(err error) bool { return errors.Is(err, domain.ErrMalformedResponse) }

func TestNormalizeGA4Response_HeadersRestrictionsAndMetadata(t *testing.T) {
	t.Run("headerless empty body is a valid empty report", func(t *testing.T) {
		body := dummyvendor.Load(t, ga4Vendor, "run-report-headerless-empty-200").Response.Body
		got, err := ga4.NormalizeGA4Response(body, landingReq(0))
		if err != nil {
			t.Fatalf("NormalizeGA4Response: %v", err)
		}
		if len(got.Rows) != 0 || got.TotalRowCount != 0 || got.Metadata.HasLimitedData {
			t.Fatalf("got %+v, want 0 rows and no limited data", got)
		}
		js := mustJSON(t, got)
		if !strings.Contains(js, `"rows":[]`) || !strings.Contains(js, `"restricted_metrics":[]`) || !strings.Contains(js, `"sampling":[]`) {
			t.Fatalf("empty collections must marshal as []: %s", js)
		}
	})

	t.Run("landing cassette parses every row in header order", func(t *testing.T) {
		body := dummyvendor.Load(t, ga4Vendor, "run-report-landing-pages-200").Response.Body
		got, err := ga4.NormalizeGA4Response(body, landingReq(0))
		if err != nil {
			t.Fatalf("NormalizeGA4Response: %v", err)
		}
		if len(got.Rows) != 3 || got.TotalRowCount != 3 || got.Metadata.HasLimitedData {
			t.Fatalf("got %d rows / total %d / limited %v", len(got.Rows), got.TotalRowCount, got.Metadata.HasLimitedData)
		}
		r := got.Rows[0]
		if r.Dimensions["hostName"] != "www.example.com" || r.Dimensions["landingPage"] != "/pricing" {
			t.Fatalf("row 0 dimensions = %v", r.Dimensions)
		}
		if *r.Metrics["sessions"] != 412 || *r.Metrics["keyEvents"] != 38 || *r.Metrics["engagementRate"] != 0.7305825242718447 {
			t.Fatalf("row 0 metrics = %v", r.Metrics)
		}
	})

	malformed := []struct {
		name string
		body string
		req  ga4.RunReportRequest
	}{
		{
			name: "reordered metric headers",
			body: `{"dimensionHeaders":[{"name":"eventName"}],"metricHeaders":[{"name":"totalUsers"},{"name":"keyEvents"}],"rows":[` + smallRow("sign_up", "1", "2") + `],"rowCount":1}`,
			req:  smallReq(0),
		},
		{
			name: "missing dimension header",
			body: `{"metricHeaders":[{"name":"keyEvents"},{"name":"totalUsers"}],"rows":[],"rowCount":0}`,
			req:  smallReq(0),
		},
		{
			name: "short metric cell row",
			body: `{` + smallHeaders + `,"rows":[{"dimensionValues":[{"value":"sign_up"}],"metricValues":[{"value":"1"}]}],"rowCount":1}`,
			req:  smallReq(0),
		},
		{
			name: "short dimension cell row",
			body: `{` + smallHeaders + `,"rows":[{"dimensionValues":[],"metricValues":[{"value":"1"},{"value":"2"}]}],"rowCount":1}`,
			req:  smallReq(0),
		},
		{name: "NaN value", body: `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "NaN", "2") + `],"rowCount":1}`, req: smallReq(0)},
		{name: "Infinity value", body: `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "Infinity", "2") + `],"rowCount":1}`, req: smallReq(0)},
		{name: "overflowing value", body: `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "1e400", "2") + `],"rowCount":1}`, req: smallReq(0)},
		{name: "non-numeric value", body: `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "abc", "2") + `],"rowCount":1}`, req: smallReq(0)},
		{name: "empty value", body: `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "", "2") + `],"rowCount":1}`, req: smallReq(0)},
		{name: "rows without headers", body: `{"rows":[` + smallRow("sign_up", "1", "2") + `],"rowCount":1}`, req: smallReq(0)},
		{name: "negative rowCount", body: `{` + smallHeaders + `,"rows":[],"rowCount":-1}`, req: smallReq(0)},
		{name: "not JSON", body: `<html>`, req: smallReq(0)},
		{name: "empty page before the end", body: `{` + smallHeaders + `,"rows":[],"rowCount":250}`, req: smallReq(100)},
	}
	for _, c := range malformed {
		t.Run("malformed: "+c.name, func(t *testing.T) {
			_, err := ga4.NormalizeGA4Response([]byte(c.body), c.req)
			if !isMalformed(err) {
				t.Fatalf("err = %v, want domain.ErrMalformedResponse", err)
			}
		})
	}

	t.Run("empty page at or past the end is valid", func(t *testing.T) {
		for _, offset := range []int{250, 300} {
			got, err := ga4.NormalizeGA4Response([]byte(`{`+smallHeaders+`,"rows":[],"rowCount":250}`), smallReq(offset))
			if err != nil {
				t.Fatalf("offset %d: %v", offset, err)
			}
			if len(got.Rows) != 0 || got.TotalRowCount != 250 {
				t.Fatalf("offset %d: got %d rows / total %d", offset, len(got.Rows), got.TotalRowCount)
			}
		}
	})

	t.Run("restricted keyEvents stay null, never zero", func(t *testing.T) {
		body := `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "0", "7") + `,` + smallRow("demo_request", "abc", "3") + `],"rowCount":2,` +
			`"metadata":{"schemaRestrictionResponse":{"activeMetricRestrictions":[{"metricName":"keyEvents","restrictedMetricTypes":["REVENUE_DATA"]}]}}}`
		got, err := ga4.NormalizeGA4Response([]byte(body), smallReq(0))
		if err != nil {
			t.Fatalf("NormalizeGA4Response: %v", err)
		}
		for i, r := range got.Rows {
			v, present := r.Metrics["keyEvents"]
			if !present || v != nil {
				t.Fatalf("row %d keyEvents = %v (present %v), want present nil", i, v, present)
			}
			if r.Metrics["totalUsers"] == nil {
				t.Fatalf("row %d totalUsers must stay numeric", i)
			}
		}
		if !slices.Equal(got.Metadata.RestrictedMetrics, []string{"keyEvents"}) || !got.Metadata.HasLimitedData {
			t.Fatalf("metadata = %+v, want restricted [keyEvents] and has_limited_data", got.Metadata)
		}
		js := mustJSON(t, got)
		if !strings.Contains(js, `"keyEvents":null`) || strings.Contains(js, `"keyEvents":0`) {
			t.Fatalf("JSON must carry keyEvents:null and never 0: %s", js)
		}
		if !strings.Contains(js, `"restricted_metrics":["keyEvents"]`) || !strings.Contains(js, `"has_limited_data":true`) {
			t.Fatalf("JSON metadata: %s", js)
		}
	})

	t.Run("restricted cassette nulls both conversion metrics", func(t *testing.T) {
		body := dummyvendor.Load(t, ga4Vendor, "run-report-restricted-200").Response.Body
		got, err := ga4.NormalizeGA4Response(body, landingReq(0))
		if err != nil {
			t.Fatalf("NormalizeGA4Response: %v", err)
		}
		want := []string{"keyEvents", "sessionKeyEventRate"}
		if !slices.Equal(got.Metadata.RestrictedMetrics, want) || !got.Metadata.SubjectToThresholding || !got.Metadata.HasLimitedData {
			t.Fatalf("metadata = %+v", got.Metadata)
		}
		for i, r := range got.Rows {
			if r.Metrics["keyEvents"] != nil || r.Metrics["sessionKeyEventRate"] != nil || r.Metrics["sessions"] == nil {
				t.Fatalf("row %d metrics = %v", i, r.Metrics)
			}
		}
	})

	limited := []struct {
		name     string
		metadata string
		check    func(ga4.ReportMetadata) bool
	}{
		{"subjectToThresholding", `{"subjectToThresholding":true}`, func(m ga4.ReportMetadata) bool { return m.SubjectToThresholding }},
		{"dataLossFromOtherRow", `{"dataLossFromOtherRow":true}`, func(m ga4.ReportMetadata) bool { return m.DataLossFromOtherRow }},
		{"sampling", `{"samplingMetadatas":[{"samplesReadCount":"5000","samplingSpaceSize":"120000"}]}`, func(m ga4.ReportMetadata) bool {
			return slices.Equal(m.Sampling, []ga4.SamplingMetadata{{SamplesReadCount: "5000", SamplingSpaceSize: "120000"}})
		}},
	}
	for _, c := range limited {
		t.Run(c.name+" alone sets has_limited_data", func(t *testing.T) {
			body := `{` + smallHeaders + `,"rows":[` + smallRow("sign_up", "1", "2") + `],"rowCount":1,"metadata":` + c.metadata + `}`
			got, err := ga4.NormalizeGA4Response([]byte(body), smallReq(0))
			if err != nil {
				t.Fatalf("NormalizeGA4Response: %v", err)
			}
			if !c.check(got.Metadata) || !got.Metadata.HasLimitedData || len(got.Metadata.RestrictedMetrics) != 0 {
				t.Fatalf("metadata = %+v", got.Metadata)
			}
			if *got.Rows[0].Metrics["keyEvents"] != 1 {
				t.Fatalf("keyEvents = %v, want 1", got.Rows[0].Metrics["keyEvents"])
			}
		})
	}

	t.Run("emptyReason is surfaced", func(t *testing.T) {
		body := `{` + smallHeaders + `,"rowCount":0,"metadata":{"emptyReason":"no data in range"}}`
		got, err := ga4.NormalizeGA4Response([]byte(body), smallReq(0))
		if err != nil || got.Metadata.EmptyReason != "no data in range" || got.Metadata.HasLimitedData {
			t.Fatalf("got %+v %v", got.Metadata, err)
		}
	})

	t.Run("propertyQuota is kept byte for byte", func(t *testing.T) {
		quota := `{ "tokensPerDay" : {"consumed":12,"remaining":199988},"tokensPerHour":{"consumed":12, "remaining":39988} }`
		body := `{` + smallHeaders + `,"rows":[],"rowCount":0,"propertyQuota":` + quota + `}`
		got, err := ga4.NormalizeGA4Response([]byte(body), smallReq(0))
		if err != nil {
			t.Fatalf("NormalizeGA4Response: %v", err)
		}
		if string(got.Quota) != quota {
			t.Fatalf("quota = %s, want %s", got.Quota, quota)
		}
	})
}

func TestMergeMetadata_UnionAndLimitedData(t *testing.T) {
	a := ga4.ReportMetadata{RestrictedMetrics: []string{"keyEvents"}, HasLimitedData: true}
	b := ga4.ReportMetadata{SubjectToThresholding: true, RestrictedMetrics: []string{"sessionKeyEventRate", "keyEvents"}, EmptyReason: "late", HasLimitedData: true}
	c := ga4.ReportMetadata{DataLossFromOtherRow: true, Sampling: []ga4.SamplingMetadata{{SamplesReadCount: "1", SamplingSpaceSize: "2"}}, HasLimitedData: true}
	got := ga4.MergeMetadata(a, ga4.ReportMetadata{}, b, c)
	want := ga4.ReportMetadata{
		DataLossFromOtherRow:  true,
		SubjectToThresholding: true,
		Sampling:              []ga4.SamplingMetadata{{SamplesReadCount: "1", SamplingSpaceSize: "2"}},
		RestrictedMetrics:     []string{"keyEvents", "sessionKeyEventRate"},
		EmptyReason:           "late",
		HasLimitedData:        true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeMetadata = %+v, want %+v", got, want)
	}
	empty := ga4.MergeMetadata()
	if empty.HasLimitedData || empty.RestrictedMetrics == nil || empty.Sampling == nil {
		t.Fatalf("MergeMetadata() = %+v, want clean metadata with non-nil slices", empty)
	}
}

func TestRunReportRequest_WireEnvelope(t *testing.T) {
	t.Run("organic landing request", func(t *testing.T) {
		body, err := json.Marshal(landingReq(200))
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		want := `{
			"dateRanges":[{"startDate":"2026-11-04","endDate":"2026-12-01"}],
			"dimensions":[{"name":"hostName"},{"name":"landingPage"}],
			"metrics":[{"name":"sessions"},{"name":"activeUsers"},{"name":"engagedSessions"},{"name":"engagementRate"},{"name":"keyEvents"},{"name":"sessionKeyEventRate"}],
			"dimensionFilter":` + organicFilterJSON + `,
			"orderBys":[{"metric":{"metricName":"sessions"},"desc":true}],
			"limit":100,
			"offset":200,
			"keepEmptyRows":false,
			"returnPropertyQuota":true
		}`
		assertJSONEqual(t, body, want)
		if !bytes.Contains(body, []byte(`"keepEmptyRows":false`)) || !bytes.Contains(body, []byte(`"returnPropertyQuota":true`)) {
			t.Fatalf("envelope flags missing: %s", body)
		}
	})

	t.Run("summary request omits empty parts and keeps the flags", func(t *testing.T) {
		body, err := json.Marshal(ga4.RunReportRequest{
			DateRange:    ga4.DateRange{StartDate: "2026-10-07", EndDate: "2026-11-03"},
			Metrics:      []string{"keyEvents"},
			MetricFilter: json.RawMessage(`{"filter":{"fieldName":"keyEvents","numericFilter":{"operation":"GREATER_THAN","value":{"int64Value":"0"}}}}`),
			OrderBys:     []ga4.OrderBy{{Dimension: "date"}},
			Limit:        1,
		})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		want := `{
			"dateRanges":[{"startDate":"2026-10-07","endDate":"2026-11-03"}],
			"metrics":[{"name":"keyEvents"}],
			"metricFilter":{"filter":{"fieldName":"keyEvents","numericFilter":{"operation":"GREATER_THAN","value":{"int64Value":"0"}}}},
			"orderBys":[{"dimension":{"dimensionName":"date"},"desc":false}],
			"limit":1,
			"keepEmptyRows":false,
			"returnPropertyQuota":true
		}`
		assertJSONEqual(t, body, want)
	})

	t.Run("an order by must name exactly one field", func(t *testing.T) {
		for _, ob := range []ga4.OrderBy{{}, {Metric: "sessions", Dimension: "date"}} {
			if _, err := json.Marshal(ga4.RunReportRequest{Metrics: []string{"sessions"}, OrderBys: []ga4.OrderBy{ob}, Limit: 1}); err == nil {
				t.Fatalf("Marshal with order by %+v: want error", ob)
			}
		}
	})

	// A zero limit would vanish from the wire and silently fall back to GA4's
	// 10,000-row default, so every request must carry a positive limit.
	t.Run("a non-positive limit is rejected", func(t *testing.T) {
		for _, limit := range []int{0, -1} {
			if body, err := json.Marshal(ga4.RunReportRequest{Metrics: []string{"sessions"}, Limit: limit}); err == nil {
				t.Fatalf("Marshal with limit %d = %s, want error", limit, body)
			}
		}
	})

	t.Run("organic filter is the exact spec JSON and a fresh copy", func(t *testing.T) {
		f := ga4.OrganicSearchFilter()
		if string(f) != organicFilterJSON {
			t.Fatalf("OrganicSearchFilter = %s, want %s", f, organicFilterJSON)
		}
		f[0] = 'x'
		if string(ga4.OrganicSearchFilter()) != organicFilterJSON {
			t.Fatal("OrganicSearchFilter must return a fresh copy")
		}
	})
}

func TestBuildComparison_UnionOrderAndNulls(t *testing.T) {
	dims := []string{"eventName"}
	metrics := []string{"keyEvents"}
	row := func(name string, v *float64) ga4.Row {
		return ga4.Row{Dimensions: map[string]string{"eventName": name}, Metrics: map[string]*float64{"keyEvents": v}}
	}
	current := []ga4.Row{row("b", f64(5)), row("a", f64(5))}
	previous := []ga4.Row{row("a", f64(10)), row("c", f64(0))}

	got := ga4.BuildComparison(current, previous, dims, metrics)
	var keys []string
	for _, r := range got {
		keys = append(keys, r.Key["eventName"])
	}
	if !slices.Equal(keys, []string{"b", "a", "c"}) {
		t.Fatalf("keys = %v, want [b a c]", keys)
	}
	b, a, c := got[0], got[1], got[2]
	if b.Previous != nil || *b.Current["keyEvents"] != 5 || b.PercentChange["keyEvents"] != nil {
		t.Fatalf("b = %+v, want previous nil and percent change nil", b)
	}
	if pc := a.PercentChange["keyEvents"]; pc == nil || *pc != -0.5 {
		t.Fatalf("a percent change = %v, want -0.5", pc)
	}
	if c.Current != nil || *c.Previous["keyEvents"] != 0 || c.PercentChange["keyEvents"] != nil {
		t.Fatalf("c = %+v, want current nil and percent change nil", c)
	}

	js := mustJSON(t, got)
	for _, frag := range []string{
		`{"key":{"eventName":"b"},"current":{"keyEvents":5},"previous":null,"percent_change":{"keyEvents":null}}`,
		`{"key":{"eventName":"a"},"current":{"keyEvents":5},"previous":{"keyEvents":10},"percent_change":{"keyEvents":-0.5}}`,
		`{"key":{"eventName":"c"},"current":null,"previous":{"keyEvents":0},"percent_change":{"keyEvents":null}}`,
	} {
		if !strings.Contains(js, frag) {
			t.Fatalf("comparison JSON missing %s in %s", frag, js)
		}
	}

	t.Run("multi-dimension keys do not collide", func(t *testing.T) {
		dims := []string{"sessionSource", "sessionMedium"}
		mk := func(s, m string) ga4.Row {
			return ga4.Row{Dimensions: map[string]string{"sessionSource": s, "sessionMedium": m}, Metrics: map[string]*float64{"keyEvents": f64(1)}}
		}
		got := ga4.BuildComparison([]ga4.Row{mk("a|b", "c")}, []ga4.Row{mk("a", "b|c")}, dims, metrics)
		if len(got) != 2 {
			t.Fatalf("got %d rows, want 2 distinct keys", len(got))
		}
	})

	t.Run("empty sides give an empty, non-nil result", func(t *testing.T) {
		if got := ga4.BuildComparison(nil, nil, dims, metrics); got == nil || len(got) != 0 {
			t.Fatalf("BuildComparison(nil, nil) = %#v, want []", got)
		}
	})
}

func TestPercentChange(t *testing.T) {
	cases := []struct {
		name      string
		cur, prev *float64
		want      *float64
	}{
		{"decline", f64(5), f64(10), f64(-0.5)},
		{"growth", f64(15), f64(10), f64(0.5)},
		{"previous zero", f64(5), f64(0), nil},
		{"previous nil", f64(5), nil, nil},
		{"current nil", nil, f64(10), nil},
	}
	for _, c := range cases {
		got := ga4.PercentChange(c.cur, c.prev)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: PercentChange = %v, want %v", c.name, deref(got), deref(c.want))
		}
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(b)
}

func assertJSONEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("unmarshal got: %v (%s)", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("unmarshal want: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("JSON mismatch\n got: %s\nwant: %s", got, want)
	}
}
