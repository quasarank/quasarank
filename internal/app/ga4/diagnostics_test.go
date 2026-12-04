package ga4_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/ga4"
)

// Diagnostic codes (spec 20 3.2 guards 2-5).
const (
	codeNotSetShareHigh   = "attribution_not_set_share_high"
	codeInternalReferral  = "internal_referral_traffic_detected"
	codeCaseVariants      = "source_medium_case_variants_detected"
	codeNoSiteSearch      = "no_site_search_activity"
	codeKeyEventsDecline  = "key_events_sharp_decline"
	codeNoWebStream       = "no_web_stream"
	codeEnhancedDisabled  = "enhanced_measurement_disabled"
	codeSiteSearchMeasure = "site_search_measurement_disabled"
	codeNoKeyEvents       = "no_key_events_configured"
)

var sourceMediumDims = []string{"sessionSourceMedium"}

// sourceMediumRow is one traffic_acquisition source_medium row with the given
// sessions; every other metric is 1.
func sourceMediumRow(value, sessions string) fakeRow {
	return fakeRow{dims: []string{value}, metrics: []string{sessions, "1", "1", "0.5", "1"}}
}

// attributionRows covers every attribution diagnostic for project domain acme.io.
func attributionRows() []fakeRow {
	return []fakeRow{
		sourceMediumRow("google / organic", "50"),
		sourceMediumRow("Google / organic", "10"),
		sourceMediumRow("localhost:3000 / referral", "5"),
		sourceMediumRow("192.168.1.5 / referral", "5"),
		sourceMediumRow("172.31.0.1 / referral", "5"),
		sourceMediumRow("app.acme.io / referral", "5"),
		sourceMediumRow("172.15.0.1 / referral", "5"),
		sourceMediumRow("docs.partner.io / referral", "5"),
		sourceMediumRow("localhost:3000 / referral", "1"),
		sourceMediumRow("(not set) / (not set)", "15"),
	}
}

func diagnosticCodes(ds []ga4.Diagnostic) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Code
	}
	return out
}

func findDiagnostic(ds []ga4.Diagnostic, code string) (ga4.Diagnostic, bool) {
	for _, d := range ds {
		if d.Code == code {
			return d, true
		}
	}
	return ga4.Diagnostic{}, false
}

func strp(s string) *string { return &s }

func TestTrafficAcquisition_SourceMediumCoverageAndDiagnostics(t *testing.T) {
	req := ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition, Breakdown: ga4.BreakdownSourceMedium}

	t.Run("a complete fetch emits all three diagnostics", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.repo.domain = strp("acme.io")
		rows := attributionRows()
		h.srv.Enqueue(reportCassette(runReportPath, sourceMediumDims, trafficMetrics, rows, len(rows), ""))
		rep := h.run(t, req)

		calls := h.requireCalls(t, 1)
		for _, c := range calls {
			if strings.Contains(c.Path, "dataStreams") {
				t.Fatalf("source_medium diagnostics called %s", c.Path)
			}
		}
		if b := requestBody(t, calls[0]); b["limit"] != float64(1000) {
			t.Fatalf("source_medium request = %v, want the 1000-row buffer", b)
		}
		want := ga4.DiagnosticCoverage{Complete: true, FetchedRowCount: len(rows), TotalRowCount: len(rows)}
		if rep.DiagnosticCoverage == nil || *rep.DiagnosticCoverage != want {
			t.Fatalf("diagnostic_coverage = %+v, want %+v", rep.DiagnosticCoverage, want)
		}
		if got := diagnosticCodes(rep.Diagnostics); !slices.Equal(got, []string{codeNotSetShareHigh, codeInternalReferral, codeCaseVariants}) {
			t.Fatalf("diagnostic codes = %v", got)
		}
		for _, d := range rep.Diagnostics {
			if d.Severity != "warning" || d.Message == "" {
				t.Fatalf("diagnostic %+v: want severity warning and a message", d)
			}
		}
		internal, _ := findDiagnostic(rep.Diagnostics, codeInternalReferral)
		if wantHosts := []string{"localhost:3000", "192.168.1.5", "172.31.0.1", "app.acme.io"}; !slices.Equal(internal.Hosts, wantHosts) {
			t.Fatalf("internal referral hosts = %v, want %v", internal.Hosts, wantHosts)
		}
		if h.repo.domainCalls != 1 {
			t.Fatalf("GetProjectDomain calls = %d, want 1", h.repo.domainCalls)
		}

		raw, err := json.Marshal(ga4.ReportResult{Tabular: rep})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, frag := range []string{
			`"diagnostic_coverage":{"complete":true,"limited_data":false,"fetched_row_count":10,"total_row_count":10}`,
			`"hosts":["localhost:3000","192.168.1.5","172.31.0.1","app.acme.io"]`,
		} {
			if !strings.Contains(string(raw), frag) {
				t.Fatalf("JSON lacks %s:\n%s", frag, raw)
			}
		}

		// The diagnostics are cached with the report.
		again := h.run(t, req)
		h.requireCalls(t, 1)
		if got := diagnosticCodes(again.Diagnostics); len(got) != 3 || again.DiagnosticCoverage == nil {
			t.Fatalf("cached report = %v, %+v", got, again.DiagnosticCoverage)
		}
	})

	t.Run("a NULL project domain still flags private hosts", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		rows := attributionRows()
		h.srv.Enqueue(reportCassette(runReportPath, sourceMediumDims, trafficMetrics, rows, len(rows), ""))
		rep := h.run(t, req)
		internal, ok := findDiagnostic(rep.Diagnostics, codeInternalReferral)
		if !ok || !slices.Equal(internal.Hosts, []string{"localhost:3000", "192.168.1.5", "172.31.0.1"}) {
			t.Fatalf("internal referral = %+v, %v", internal, ok)
		}
	})

	t.Run("an incomplete fetch suppresses every diagnostic", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.repo.domain = strp("acme.io")
		rows := append(attributionRows(), genRows(sourceMediumDims, trafficMetrics, 0, 990)...)
		h.srv.Enqueue(reportCassette(runReportPath, sourceMediumDims, trafficMetrics, rows, 1500, ""))
		rep := h.run(t, req)
		h.requireCalls(t, 1)
		want := ga4.DiagnosticCoverage{Complete: false, FetchedRowCount: 1000, TotalRowCount: 1500}
		if rep.DiagnosticCoverage == nil || *rep.DiagnosticCoverage != want {
			t.Fatalf("diagnostic_coverage = %+v, want %+v", rep.DiagnosticCoverage, want)
		}
		if len(rep.Diagnostics) != 0 {
			t.Fatalf("diagnostics = %v, want none", diagnosticCodes(rep.Diagnostics))
		}
	})

	t.Run("limited data suppresses every diagnostic", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.repo.domain = strp("acme.io")
		rows := attributionRows()
		h.srv.Enqueue(reportCassette(runReportPath, sourceMediumDims, trafficMetrics, rows, len(rows), `{"subjectToThresholding":true}`))
		rep := h.run(t, req)
		want := ga4.DiagnosticCoverage{Complete: true, LimitedData: true, FetchedRowCount: len(rows), TotalRowCount: len(rows)}
		if rep.DiagnosticCoverage == nil || *rep.DiagnosticCoverage != want {
			t.Fatalf("diagnostic_coverage = %+v, want %+v", rep.DiagnosticCoverage, want)
		}
		if len(rep.Diagnostics) != 0 {
			t.Fatalf("diagnostics = %v, want none", diagnosticCodes(rep.Diagnostics))
		}
	})

	t.Run("other breakdowns carry no coverage and read no domain", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.repo.domain = strp("acme.io")
		h.srv.Enqueue(reportCassette(runReportPath, []string{"sessionDefaultChannelGroup"}, trafficMetrics,
			genRows([]string{"sessionDefaultChannelGroup"}, trafficMetrics, 0, 2), 2, ""))
		rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition})
		if rep.DiagnosticCoverage != nil || rep.Diagnostics != nil || h.repo.domainCalls != 0 {
			t.Fatalf("channel_group = coverage %+v diagnostics %v domain reads %d", rep.DiagnosticCoverage, rep.Diagnostics, h.repo.domainCalls)
		}
		raw, _ := json.Marshal(ga4.ReportResult{Tabular: rep})
		if strings.Contains(string(raw), "diagnostic") {
			t.Fatalf("channel_group JSON carries diagnostics: %s", raw)
		}
	})
}

func TestTrafficAcquisition_SourceMediumDiagnosticThresholds(t *testing.T) {
	row := func(value string, sessions float64) ga4.Row {
		return ga4.Row{
			Dimensions: map[string]string{"sessionSourceMedium": value},
			Metrics:    map[string]*float64{"sessions": &sessions},
		}
	}
	md := ga4.MergeMetadata()

	t.Run("the not-set share fires at exactly 10 percent", func(t *testing.T) {
		rows := []ga4.Row{row("google / organic", 90), row("(not set) / (not set)", 10)}
		cov, ds := ga4.SourceMediumDiagnostics(rows, 2, md, nil)
		if !cov.Complete || !slices.Equal(diagnosticCodes(ds), []string{codeNotSetShareHigh}) {
			t.Fatalf("10%% = %+v %v", cov, diagnosticCodes(ds))
		}
		rows = []ga4.Row{row("google / organic", 91), row("(not set) / (not set)", 9)}
		if _, ds := ga4.SourceMediumDiagnostics(rows, 2, md, nil); len(ds) != 0 {
			t.Fatalf("9%% = %v, want none", diagnosticCodes(ds))
		}
	})

	t.Run("zero sessions never divides", func(t *testing.T) {
		rows := []ga4.Row{row("(not set) / (not set)", 0)}
		if _, ds := ga4.SourceMediumDiagnostics(rows, 1, md, nil); len(ds) != 0 {
			t.Fatalf("zero sessions = %v", diagnosticCodes(ds))
		}
	})

	t.Run("case variants need two spellings of one value", func(t *testing.T) {
		rows := []ga4.Row{row("google / organic", 5), row("google / organic", 5), row("bing / organic", 5)}
		if _, ds := ga4.SourceMediumDiagnostics(rows, 3, md, nil); len(ds) != 0 {
			t.Fatalf("exact duplicates = %v, want none", diagnosticCodes(ds))
		}
		rows = append(rows, row("Bing / Organic", 5))
		_, ds := ga4.SourceMediumDiagnostics(rows, 4, md, nil)
		d, ok := findDiagnostic(ds, codeCaseVariants)
		if !ok || !strings.Contains(d.Message, "Bing / Organic") || len(d.Hosts) != 0 {
			t.Fatalf("case variants = %+v, %v", d, ok)
		}
	})

	t.Run("only the referral medium is inspected", func(t *testing.T) {
		rows := []ga4.Row{row("localhost / (none)", 5), row("10.0.0.8 / cpc", 5), row("10.0.0.9 / Referral", 5)}
		_, ds := ga4.SourceMediumDiagnostics(rows, 3, md, nil)
		d, ok := findDiagnostic(ds, codeInternalReferral)
		if !ok || !slices.Equal(d.Hosts, []string{"10.0.0.9"}) {
			t.Fatalf("referral filter = %+v, %v", d, ok)
		}
	})

	t.Run("empty input is complete and silent", func(t *testing.T) {
		cov, ds := ga4.SourceMediumDiagnostics(nil, 0, md, strp("acme.io"))
		if cov != (ga4.DiagnosticCoverage{Complete: true}) || ds == nil || len(ds) != 0 {
			t.Fatalf("empty = %+v %#v", cov, ds)
		}
	})
}

func TestTrafficAcquisition_InternalReferralHosts(t *testing.T) {
	acme := strp("acme.io")
	cases := []struct {
		host   string
		domain *string
		want   bool
	}{
		{"localhost", nil, true},
		{"LOCALHOST:3000", nil, true},
		{"127.0.0.1", nil, true},
		{"127.255.1.1:8080", nil, true},
		{"::1", nil, true},
		{"[::1]:3000", nil, true},
		{"10.1.2.3", nil, true},
		{"172.16.0.1", nil, true},
		{"172.31.255.255", nil, true},
		{"172.15.0.1", nil, false},
		{"172.32.0.1", nil, false},
		{"192.168.1.5", nil, true},
		{"192.169.0.1", nil, false},
		{"::ffff:10.0.0.1", nil, true},
		{"8.8.8.8", nil, false},
		{"", nil, false},
		{"acme.io", nil, false},
		{"acme.io", acme, true},
		{"ACME.io.", acme, true},
		{"app.acme.io", acme, true},
		{"app.acme.io:8443", acme, true},
		{"www.acme.io", strp("www.acme.io"), true},
		{"app.acme.io", strp("WWW.Acme.IO"), true},
		{"notacme.io", acme, false},
		{"acme.io.evil.example", acme, false},
		{"docs.partner.io", acme, false},
		{"app.acme.io", strp(""), false},
	}
	for _, c := range cases {
		if got := ga4.IsInternalReferralHost(c.host, c.domain); got != c.want {
			d := "<nil>"
			if c.domain != nil {
				d = *c.domain
			}
			t.Errorf("IsInternalReferralHost(%q, %s) = %v, want %v", c.host, d, got, c.want)
		}
	}
}

func TestSiteSearch_ActivityStatusAndGating(t *testing.T) {
	searchDims := []string{"searchTerm"}
	cases := []struct {
		name       string
		rows       []fakeRow
		rowCount   int
		metadata   string
		wantStatus string
		wantDiag   bool
	}{
		{"3 of 3 is detected", genRows(searchDims, searchMetrics, 0, 3), 3, "", "detected", false},
		{"0 of 0 is none", nil, 0, "", "none", true},
		{"thresholded is unknown", genRows(searchDims, searchMetrics, 0, 3), 3, `{"subjectToThresholding":true}`, "unknown", false},
		{"thresholded empty is unknown", nil, 0, `{"subjectToThresholding":true}`, "unknown", false},
		{"1000 of 1200 is unknown", genRows(searchDims, searchMetrics, 0, 1000), 1200, "", "unknown", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newSvcHarness(t, testPropertyPath)
			h.srv.Enqueue(reportCassette(runReportPath, searchDims, searchMetrics, c.rows, c.rowCount, c.metadata))
			rep := h.run(t, ga4.ReportRequest{Kind: ga4.KindSiteSearch})
			h.requireCalls(t, 1)
			if rep.SiteSearchActivity == nil || rep.SiteSearchActivity.Status != c.wantStatus {
				t.Fatalf("site_search_activity = %+v, want %s", rep.SiteSearchActivity, c.wantStatus)
			}
			if c.wantDiag {
				if len(rep.Diagnostics) != 1 {
					t.Fatalf("diagnostics = %+v, want one info %s", rep.Diagnostics, codeNoSiteSearch)
				}
				d := rep.Diagnostics[0]
				if d.Code != codeNoSiteSearch || d.Severity != "info" || d.Message == "" || len(d.Hosts) != 0 {
					t.Fatalf("diagnostic = %+v, want one info %s", d, codeNoSiteSearch)
				}
			} else if len(rep.Diagnostics) != 0 {
				t.Fatalf("diagnostics = %v, want none", diagnosticCodes(rep.Diagnostics))
			}
			raw, _ := json.Marshal(ga4.ReportResult{Tabular: rep})
			if !strings.Contains(string(raw), `"site_search_activity":{"status":"`+c.wantStatus+`"}`) {
				t.Fatalf("JSON = %s", raw)
			}
		})
	}

	t.Run("SiteSearchStatus", func(t *testing.T) {
		for _, c := range []struct {
			fetched, total int
			limited        bool
			want           string
		}{
			{3, 3, false, "detected"},
			{0, 0, false, "none"},
			{3, 3, true, "unknown"},
			{0, 0, true, "unknown"},
			{1000, 1200, false, "unknown"},
			{0, 5, false, "unknown"},
		} {
			if got := ga4.SiteSearchStatus(c.fetched, c.total, c.limited); got != c.want {
				t.Errorf("SiteSearchStatus(%d, %d, %v) = %q, want %q", c.fetched, c.total, c.limited, got, c.want)
			}
		}
	})
}
