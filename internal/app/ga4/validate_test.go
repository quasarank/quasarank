package ga4_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/domain"
)

func intp(v int) *int { return &v }

// testDates is the resolved default range for the harness clock and zone.
var testDates = ga4.DateRange{StartDate: "2026-11-04", EndDate: "2026-12-01"}

func TestValidateReportRequest_AllowlistChannelAndParams(t *testing.T) {
	t.Run("the allowlist is exactly the 8 kinds in spec order", func(t *testing.T) {
		want := []string{
			"organic_landing_pages", "page_performance", "key_events", "organic_overview",
			"traffic_acquisition", "measurement_health", "site_search", "audience",
		}
		got := ga4.ReportKinds()
		if !slices.Equal(got, want) {
			t.Fatalf("ReportKinds = %v, want %v", got, want)
		}
		got[0] = "mutated"
		if ga4.ReportKinds()[0] != "organic_landing_pages" {
			t.Fatal("ReportKinds must return a fresh copy")
		}
		for _, k := range want {
			if !ga4.IsReportKind(k) {
				t.Fatalf("IsReportKind(%q) = false", k)
			}
		}
		for _, k := range []string{"unknown_kind", "", "Organic_Landing_Pages", "organic_landing_pages "} {
			if ga4.IsReportKind(k) {
				t.Fatalf("IsReportKind(%q) = true", k)
			}
		}
	})

	t.Run("defaults and channel locks per kind", func(t *testing.T) {
		organic := func(r ga4.ResolvedRequest) ga4.ResolvedRequest {
			r.StartDate, r.EndDate = testDates.StartDate, testDates.EndDate
			return r
		}
		cases := []struct {
			kind  string
			dates ga4.DateRange
			want  ga4.ResolvedRequest
		}{
			{ga4.KindOrganicLandingPages, testDates, organic(ga4.ResolvedRequest{Channel: "organic_search", Limit: 100})},
			{ga4.KindPagePerformance, testDates, organic(ga4.ResolvedRequest{Channel: "organic_search", Limit: 100})},
			{ga4.KindKeyEvents, testDates, organic(ga4.ResolvedRequest{Channel: "organic_search", Breakdown: "event", Limit: 100})},
			{ga4.KindOrganicOverview, testDates, organic(ga4.ResolvedRequest{Channel: "organic_search", Trend: "daily"})},
			{ga4.KindTrafficAcquisition, testDates, organic(ga4.ResolvedRequest{Channel: "all", Breakdown: "channel_group", Limit: 100})},
			{ga4.KindMeasurementHealth, ga4.DateRange{}, ga4.ResolvedRequest{}},
			{ga4.KindSiteSearch, testDates, organic(ga4.ResolvedRequest{Channel: "all", Limit: 100})},
			{ga4.KindAudience, testDates, organic(ga4.ResolvedRequest{Channel: "organic_search", Breakdown: "device", Limit: 100})},
		}
		for _, c := range cases {
			got, err := ga4.ValidateReportRequest(ga4.ReportRequest{Kind: c.kind}, c.dates)
			if err != nil || got != c.want {
				t.Fatalf("%s: ValidateReportRequest = %+v, %v; want %+v", c.kind, got, err, c.want)
			}
		}
	})

	t.Run("explicit values pass through", func(t *testing.T) {
		cases := []struct {
			req  ga4.ReportRequest
			want ga4.ResolvedRequest
		}{
			{
				ga4.ReportRequest{Kind: ga4.KindPagePerformance, Channel: "all", IncludeDate: true, Limit: intp(1000), Offset: intp(2000), Refresh: true},
				ga4.ResolvedRequest{Channel: "all", IncludeDate: true, Limit: 1000, Offset: 2000},
			},
			{
				ga4.ReportRequest{Kind: ga4.KindKeyEvents, Channel: "all", Breakdown: "event_and_landing_page", Limit: intp(1)},
				ga4.ResolvedRequest{Channel: "all", Breakdown: "event_and_landing_page", Limit: 1},
			},
			{
				ga4.ReportRequest{Kind: ga4.KindAudience, Channel: "organic_search", Breakdown: "country"},
				ga4.ResolvedRequest{Channel: "organic_search", Breakdown: "country", Limit: 100},
			},
			{
				ga4.ReportRequest{Kind: ga4.KindOrganicOverview, Channel: "organic_search", Trend: "weekly"},
				ga4.ResolvedRequest{Channel: "organic_search", Trend: "weekly"},
			},
			{
				ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition, Channel: "all", Breakdown: "campaign"},
				ga4.ResolvedRequest{Channel: "all", Breakdown: "campaign", Limit: 100},
			},
		}
		for _, c := range cases {
			got, err := ga4.ValidateReportRequest(c.req, testDates)
			c.want.StartDate, c.want.EndDate = testDates.StartDate, testDates.EndDate
			if err != nil || got != c.want {
				t.Fatalf("ValidateReportRequest(%+v) = %+v, %v; want %+v", c.req, got, err, c.want)
			}
		}
	})

	t.Run("page_performance, key_events and audience accept both channels", func(t *testing.T) {
		for _, kind := range []string{ga4.KindPagePerformance, ga4.KindKeyEvents, ga4.KindAudience} {
			for _, ch := range []string{ga4.ChannelOrganicSearch, ga4.ChannelAll} {
				got, err := ga4.ValidateReportRequest(ga4.ReportRequest{Kind: kind, Channel: ch}, testDates)
				if err != nil || got.Channel != ch {
					t.Fatalf("%s channel %s = %+v, %v", kind, ch, got, err)
				}
			}
		}
	})

	t.Run("compare is accepted only on the four supported breakdowns", func(t *testing.T) {
		accepted := []ga4.ReportRequest{
			{Kind: ga4.KindKeyEvents},
			{Kind: ga4.KindKeyEvents, Breakdown: "event"},
			{Kind: ga4.KindTrafficAcquisition},
			{Kind: ga4.KindTrafficAcquisition, Breakdown: "channel_group"},
			{Kind: ga4.KindAudience},
			{Kind: ga4.KindAudience, Breakdown: "device"},
			{Kind: ga4.KindAudience, Breakdown: "new_vs_returning"},
		}
		for _, req := range accepted {
			req.ComparePreviousPeriod = true
			got, err := ga4.ValidateReportRequest(req, testDates)
			if err != nil || !got.ComparePreviousPeriod {
				t.Fatalf("compare on %+v = %+v, %v; want accepted", req, got, err)
			}
		}
		rejected := []ga4.ReportRequest{
			{Kind: ga4.KindKeyEvents, Breakdown: "event_and_landing_page"},
			{Kind: ga4.KindTrafficAcquisition, Breakdown: "source_medium"},
			{Kind: ga4.KindTrafficAcquisition, Breakdown: "campaign"},
			{Kind: ga4.KindAudience, Breakdown: "country"},
			{Kind: ga4.KindOrganicLandingPages},
			{Kind: ga4.KindPagePerformance},
			{Kind: ga4.KindSiteSearch},
			{Kind: ga4.KindOrganicOverview},
			{Kind: ga4.KindMeasurementHealth},
		}
		for _, req := range rejected {
			req.ComparePreviousPeriod = true
			dates := testDates
			if req.Kind == ga4.KindMeasurementHealth {
				dates = ga4.DateRange{}
			}
			if _, err := ga4.ValidateReportRequest(req, dates); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("compare on %+v: err = %v, want ErrValidation", req, err)
			}
		}
	})

	t.Run("invalid requests are ErrValidation", func(t *testing.T) {
		cases := []struct {
			name  string
			req   ga4.ReportRequest
			dates ga4.DateRange
		}{
			{"unknown kind", ga4.ReportRequest{Kind: "unknown_kind"}, testDates},
			{"empty kind", ga4.ReportRequest{}, testDates},
			{"organic_landing_pages channel all", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Channel: "all"}, testDates},
			{"organic_overview channel all", ga4.ReportRequest{Kind: ga4.KindOrganicOverview, Channel: "all"}, testDates},
			{"traffic_acquisition channel organic_search", ga4.ReportRequest{Kind: ga4.KindTrafficAcquisition, Channel: "organic_search"}, testDates},
			{"site_search channel organic_search", ga4.ReportRequest{Kind: ga4.KindSiteSearch, Channel: "organic_search"}, testDates},
			{"unknown channel", ga4.ReportRequest{Kind: ga4.KindPagePerformance, Channel: "paid_search"}, testDates},
			{"limit 0", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Limit: intp(0)}, testDates},
			{"limit 1001", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Limit: intp(1001)}, testDates},
			{"limit -1", ga4.ReportRequest{Kind: ga4.KindSiteSearch, Limit: intp(-1)}, testDates},
			{"offset -1", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Offset: intp(-1)}, testDates},
			{"include_date on organic_landing_pages", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, IncludeDate: true}, testDates},
			{"include_date on key_events", ga4.ReportRequest{Kind: ga4.KindKeyEvents, IncludeDate: true}, testDates},
			{"trend on page_performance", ga4.ReportRequest{Kind: ga4.KindPagePerformance, Trend: "daily"}, testDates},
			{"unknown trend", ga4.ReportRequest{Kind: ga4.KindOrganicOverview, Trend: "monthly"}, testDates},
			{"limit on organic_overview", ga4.ReportRequest{Kind: ga4.KindOrganicOverview, Limit: intp(100)}, testDates},
			{"offset on organic_overview", ga4.ReportRequest{Kind: ga4.KindOrganicOverview, Offset: intp(0)}, testDates},
			{"breakdown on organic_landing_pages", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Breakdown: "event"}, testDates},
			{"breakdown on site_search", ga4.ReportRequest{Kind: ga4.KindSiteSearch, Breakdown: "device"}, testDates},
			{"unknown key_events breakdown", ga4.ReportRequest{Kind: ga4.KindKeyEvents, Breakdown: "channel_group"}, testDates},
			{"unknown audience breakdown", ga4.ReportRequest{Kind: ga4.KindAudience, Breakdown: "browser"}, testDates},
			{"measurement_health start_date", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, StartDate: "2026-11-01"}, ga4.DateRange{}},
			{"measurement_health end_date", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, EndDate: "2026-11-30"}, ga4.DateRange{}},
			{"measurement_health resolved dates", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth}, testDates},
			{"measurement_health channel", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, Channel: "all"}, ga4.DateRange{}},
			{"measurement_health limit", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, Limit: intp(100)}, ga4.DateRange{}},
			{"measurement_health offset", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, Offset: intp(0)}, ga4.DateRange{}},
			{"measurement_health breakdown", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, Breakdown: "event"}, ga4.DateRange{}},
			{"measurement_health trend", ga4.ReportRequest{Kind: ga4.KindMeasurementHealth, Trend: "daily"}, ga4.DateRange{}},
			{"tabular kind without a resolved range", ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages}, ga4.DateRange{}},
			{"tabular kind with a half range", ga4.ReportRequest{Kind: ga4.KindAudience}, ga4.DateRange{StartDate: "2026-11-04"}},
		}
		for _, c := range cases {
			got, err := ga4.ValidateReportRequest(c.req, c.dates)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("%s: ValidateReportRequest = %+v, %v; want ErrValidation", c.name, got, err)
			}
		}
	})

	t.Run("limit bounds are inclusive", func(t *testing.T) {
		for _, limit := range []int{1, ga4.MaxLimit} {
			got, err := ga4.ValidateReportRequest(ga4.ReportRequest{Kind: ga4.KindOrganicLandingPages, Limit: intp(limit)}, testDates)
			if err != nil || got.Limit != limit {
				t.Fatalf("limit %d = %+v, %v", limit, got, err)
			}
		}
		if ga4.DefaultLimit != 100 || ga4.MaxLimit != 1000 || ga4.ComparisonFetchLimit != 1000 {
			t.Fatalf("limits = %d/%d/%d, want 100/1000/1000", ga4.DefaultLimit, ga4.MaxLimit, ga4.ComparisonFetchLimit)
		}
		if ga4.ChannelOrganicSearch != "organic_search" || ga4.ChannelAll != "all" {
			t.Fatalf("channels = %q/%q", ga4.ChannelOrganicSearch, ga4.ChannelAll)
		}
	})
}
