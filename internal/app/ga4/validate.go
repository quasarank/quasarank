package ga4

import (
	"fmt"
	"slices"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

// Report kinds (Spec 20 3.3).
const (
	KindOrganicLandingPages = "organic_landing_pages"
	KindPagePerformance     = "page_performance"
	KindKeyEvents           = "key_events"
	KindOrganicOverview     = "organic_overview"
	KindTrafficAcquisition  = "traffic_acquisition"
	KindMeasurementHealth   = "measurement_health"
	KindSiteSearch          = "site_search"
	KindAudience            = "audience"
)

// reportKinds is the exact report allowlist, in spec order. No other kind
// reaches an upstream call.
var reportKinds = [...]string{
	KindOrganicLandingPages,
	KindPagePerformance,
	KindKeyEvents,
	KindOrganicOverview,
	KindTrafficAcquisition,
	KindMeasurementHealth,
	KindSiteSearch,
	KindAudience,
}

// ReportKinds returns the 8 allowlisted report kinds in spec order.
func ReportKinds() []string { return slices.Clone(reportKinds[:]) }

// IsReportKind reports whether kind is exactly one of the allowlisted kinds.
func IsReportKind(kind string) bool { return slices.Contains(reportKinds[:], kind) }

// Channels (Spec 20 3.3 channel policy).
const (
	ChannelOrganicSearch = "organic_search"
	ChannelAll           = "all"
)

// Breakdowns and trends.
const (
	BreakdownEvent               = "event"
	BreakdownEventAndLandingPage = "event_and_landing_page"
	BreakdownChannelGroup        = "channel_group"
	BreakdownSourceMedium        = "source_medium"
	BreakdownCampaign            = "campaign"
	BreakdownDevice              = "device"
	BreakdownCountry             = "country"
	BreakdownNewVsReturning      = "new_vs_returning"

	TrendDaily  = "daily"
	TrendWeekly = "weekly"
)

// Pagination limits (Spec 20 3.2). ComparisonFetchLimit is the buffered
// complete-fetch size used by comparisons, source_medium and site_search.
const (
	DefaultLimit         = 100
	MaxLimit             = 1000
	ComparisonFetchLimit = 1000
)

// ReportRequest is one report request as REST, CLI and MCP receive it. Empty
// strings and nil pointers mean "use the default".
type ReportRequest struct {
	Kind                  string `json:"kind,omitempty"`
	StartDate             string `json:"start_date,omitempty"`
	EndDate               string `json:"end_date,omitempty"`
	Channel               string `json:"channel,omitempty"`
	Breakdown             string `json:"breakdown,omitempty"`
	Trend                 string `json:"trend,omitempty"`
	IncludeDate           bool   `json:"include_date,omitempty"`
	ComparePreviousPeriod bool   `json:"compare_previous_period,omitempty"`
	Refresh               bool   `json:"refresh,omitempty"`
	Limit                 *int   `json:"limit,omitempty"`
	Offset                *int   `json:"offset,omitempty"`
}

// ResolvedRequest is a validated request with every default applied and the
// date range resolved in the property's time zone. It is echoed as a report's
// request, and its JSON encoding is the canonical request in the ga4_reports
// cache key. Refresh is deliberately absent.
type ResolvedRequest struct {
	StartDate             string `json:"start_date"`
	EndDate               string `json:"end_date"`
	Channel               string `json:"channel"`
	Breakdown             string `json:"breakdown,omitempty"`
	Trend                 string `json:"trend,omitempty"`
	IncludeDate           bool   `json:"include_date"`
	ComparePreviousPeriod bool   `json:"compare_previous_period"`
	Limit                 int    `json:"limit"`
	Offset                int    `json:"offset"`
}

// kindPolicy is what one report kind accepts. The first channel, breakdown
// and trend are the defaults.
type kindPolicy struct {
	dated       bool     // takes a date range
	paged       bool     // takes limit and offset
	includeDate bool     // takes include_date
	channels    []string // empty: takes no channel
	breakdowns  []string // empty: takes no breakdown
	trends      []string // empty: takes no trend
	compare     []string // breakdowns that support compare_previous_period
}

var (
	organicFirst = []string{ChannelOrganicSearch, ChannelAll}
	lockOrganic  = []string{ChannelOrganicSearch}
	lockAll      = []string{ChannelAll}
)

// kindPolicies is the Spec 20 3.3 parameter matrix, keyed by allowlisted kind.
var kindPolicies = map[string]kindPolicy{
	KindOrganicLandingPages: {dated: true, paged: true, channels: lockOrganic},
	KindPagePerformance:     {dated: true, paged: true, includeDate: true, channels: organicFirst},
	KindKeyEvents: {
		dated: true, paged: true, channels: organicFirst,
		breakdowns: []string{BreakdownEvent, BreakdownEventAndLandingPage},
		compare:    []string{BreakdownEvent},
	},
	KindOrganicOverview: {dated: true, channels: lockOrganic, trends: []string{TrendDaily, TrendWeekly}},
	KindTrafficAcquisition: {
		dated: true, paged: true, channels: lockAll,
		breakdowns: []string{BreakdownChannelGroup, BreakdownSourceMedium, BreakdownCampaign},
		compare:    []string{BreakdownChannelGroup},
	},
	KindMeasurementHealth: {},
	KindSiteSearch:        {dated: true, paged: true, channels: lockAll},
	KindAudience: {
		dated: true, paged: true, channels: organicFirst,
		breakdowns: []string{BreakdownDevice, BreakdownCountry, BreakdownNewVsReturning},
		compare:    []string{BreakdownDevice, BreakdownNewVsReturning},
	},
}

// ValidateReportRequest checks req against the kind allowlist and the Spec 20
// 3.3 parameter matrix, applies the defaults and returns the resolved request.
// It does no I/O. dates is the range ResolveGA4DateRange resolved for req, so
// this is called after date resolution; it must be complete for every kind
// but measurement_health, which takes no dates and must get the zero range.
//
// Channel policy: organic_landing_pages and organic_overview are locked to
// organic_search, traffic_acquisition and site_search to all, and
// page_performance, key_events and audience accept both (default
// organic_search). measurement_health takes no date, channel, breakdown, trend,
// limit or offset; organic_overview takes no limit or offset. include_date is
// page_performance only, trend organic_overview only, and
// compare_previous_period is key_events/event, traffic_acquisition/
// channel_group and audience/device or new_vs_returning only. limit is in
// [1, MaxLimit] (default DefaultLimit) and offset >= 0 (default 0). Every
// rejection wraps domain.ErrValidation.
func ValidateReportRequest(req ReportRequest, dates DateRange) (ResolvedRequest, error) {
	out, err := resolveReportParams(req)
	if err != nil {
		return ResolvedRequest{}, err
	}
	if !kindPolicies[req.Kind].dated {
		if dates != (DateRange{}) {
			return ResolvedRequest{}, invalidReport("%s takes no date range", req.Kind)
		}
		return out, nil
	}
	if dates.StartDate == "" || dates.EndDate == "" {
		return ResolvedRequest{}, invalidReport("%s needs a resolved date range", req.Kind)
	}
	out.StartDate, out.EndDate = dates.StartDate, dates.EndDate
	return out, nil
}

// resolveReportParams validates and defaults everything but the date range.
// RunReport calls it before any lookup, so an invalid request costs no I/O.
func resolveReportParams(req ReportRequest) (ResolvedRequest, error) {
	if !IsReportKind(req.Kind) {
		return ResolvedRequest{}, invalidReport("kind must be one of %s", strings.Join(reportKinds[:], ", "))
	}
	pol := kindPolicies[req.Kind]
	var out ResolvedRequest
	var err error

	if !pol.dated && (req.StartDate != "" || req.EndDate != "") {
		return ResolvedRequest{}, invalidReport("%s takes no start_date or end_date", req.Kind)
	}
	if out.Channel, err = pick(req.Kind, "channel", req.Channel, pol.channels); err != nil {
		return ResolvedRequest{}, err
	}
	if out.Breakdown, err = pick(req.Kind, "breakdown", req.Breakdown, pol.breakdowns); err != nil {
		return ResolvedRequest{}, err
	}
	if out.Trend, err = pick(req.Kind, "trend", req.Trend, pol.trends); err != nil {
		return ResolvedRequest{}, err
	}
	if req.IncludeDate && !pol.includeDate {
		return ResolvedRequest{}, invalidReport("include_date is supported on %s only", KindPagePerformance)
	}
	out.IncludeDate = req.IncludeDate
	if req.ComparePreviousPeriod && !slices.Contains(pol.compare, out.Breakdown) {
		return ResolvedRequest{}, invalidReport("compare_previous_period is not supported on %s", describe(req.Kind, out.Breakdown))
	}
	out.ComparePreviousPeriod = req.ComparePreviousPeriod

	if !pol.paged {
		if req.Limit != nil || req.Offset != nil {
			return ResolvedRequest{}, invalidReport("%s takes no limit or offset", req.Kind)
		}
		return out, nil
	}
	out.Limit = DefaultLimit
	if req.Limit != nil {
		if *req.Limit < 1 || *req.Limit > MaxLimit {
			return ResolvedRequest{}, invalidReport("limit must be between 1 and %d", MaxLimit)
		}
		out.Limit = *req.Limit
	}
	if req.Offset != nil {
		if *req.Offset < 0 {
			return ResolvedRequest{}, invalidReport("offset must not be negative")
		}
		out.Offset = *req.Offset
	}
	return out, nil
}

// pick returns value when allowed lists it, the first allowed value when value
// is empty, and an error otherwise. An empty allowed list takes no value.
func pick(kind, field, value string, allowed []string) (string, error) {
	switch {
	case len(allowed) == 0 && value == "":
		return "", nil
	case len(allowed) == 0:
		return "", invalidReport("%s takes no %s", kind, field)
	case value == "":
		return allowed[0], nil
	case slices.Contains(allowed, value):
		return value, nil
	case len(allowed) == 1:
		return "", invalidReport("%s %s is locked to %q", kind, field, allowed[0])
	default:
		return "", invalidReport("%s %s must be one of %s", kind, field, strings.Join(allowed, ", "))
	}
}

func describe(kind, breakdown string) string {
	if breakdown == "" {
		return kind
	}
	return kind + " breakdown " + breakdown
}

func invalidReport(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{domain.ErrValidation}, args...)...)
}
