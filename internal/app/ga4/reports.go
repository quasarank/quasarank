package ga4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// SourceGA4 is the source of every GA4 report.
const SourceGA4 = "ga4"

// keyEventsPositiveFilter is the key_events metricFilter: keyEvents > 0.
const keyEventsPositiveFilter = `{"filter":{"fieldName":"keyEvents","numericFilter":{"operation":"GREATER_THAN","value":{"int64Value":"0"}}}}`

// siteSearchFilter is the site_search dimensionFilter: eventName ==
// view_search_results AND NOT searchTerm == "(not set)".
const siteSearchFilter = `{"andGroup":{"expressions":[` +
	`{"filter":{"fieldName":"eventName","stringFilter":{"matchType":"EXACT","value":"view_search_results"}}},` +
	`{"notExpression":{"filter":{"fieldName":"searchTerm","stringFilter":{"matchType":"EXACT","value":"(not set)"}}}}]}}`

// PageInfo is a tabular report's pagination state. NextOffset is null when
// HasMore is false.
type PageInfo struct {
	HasMore    bool `json:"has_more"`
	NextOffset *int `json:"next_offset"`
}

// Comparison is the previous-period comparison of a tabular report: the union
// of current and previous keys (current order first) over the buffered rows.
type Comparison struct {
	PreviousStartDate string          `json:"previous_start_date"`
	PreviousEndDate   string          `json:"previous_end_date"`
	Rows              []ComparisonRow `json:"rows"`
}

// TabularReport is the REST shape of the six row-oriented reports. Rows and
// Warnings are never nil. Quota is GA4's propertyQuota verbatim (null when
// absent). The trailing omitempty members are report-specific.
type TabularReport struct {
	Source             string              `json:"source"`
	Kind               string              `json:"kind"`
	Request            ResolvedRequest     `json:"request"`
	Rows               []Row               `json:"rows"`
	RowCount           int                 `json:"row_count"`
	TotalRowCount      int                 `json:"total_row_count"`
	PageInfo           PageInfo            `json:"page_info"`
	ReportMetadata     ReportMetadata      `json:"report_metadata"`
	Quota              json.RawMessage     `json:"quota"`
	Warnings           []string            `json:"warnings"`
	Diagnostics        []Diagnostic        `json:"diagnostics,omitempty"`
	DiagnosticCoverage *DiagnosticCoverage `json:"diagnostic_coverage,omitempty"`
	Comparison         *Comparison         `json:"comparison,omitempty"`
	SiteSearchActivity *SiteSearchActivity `json:"site_search_activity,omitempty"`
}

// ReportResult is the polymorphic RunReport result: exactly one member is set.
type ReportResult struct {
	Tabular  *TabularReport
	Overview *OverviewReport
	Health   *HealthReport
}

// MarshalJSON emits the set member as the whole document. A result with no
// member or more than one is an error.
func (r ReportResult) MarshalJSON() ([]byte, error) {
	switch {
	case r.Tabular != nil && r.Overview == nil && r.Health == nil:
		return json.Marshal(r.Tabular)
	case r.Overview != nil && r.Tabular == nil && r.Health == nil:
		return json.Marshal(r.Overview)
	case r.Health != nil && r.Tabular == nil && r.Overview == nil:
		return json.Marshal(r.Health)
	default:
		return nil, errors.New("ga4: a report result must hold exactly one report")
	}
}

// RunReport runs one allowlisted GA4 report for the project's bound property
// (Spec 20 3.3). In order it:
//   - validates req with zero I/O: an unknown kind or invalid parameter is
//     domain.ErrValidation before any lookup, token mint or HTTP call;
//   - resolves the project and its GA4 row (domain.ErrNotFound,
//     domain.ErrNotConnected) and requires a bound property
//     (domain.ErrPropertyNotSelected);
//   - resolves the date range in the property's time zone and produces the
//     ResolvedRequest with ValidateReportRequest;
//   - dispatches by kind: organic_overview to the three-call overview
//     (ga4_overview), measurement_health to the Admin API health check
//     (ga4_health), and every other kind to a tabular runReport (ga4_reports).
//     Each serves its cache entry unless req.Refresh, else fetches, normalizes
//     and caches the report.
func (s *Service) RunReport(ctx context.Context, projectID uuid.UUID, req ReportRequest) (ReportResult, error) {
	if _, err := resolveReportParams(req); err != nil {
		return ReportResult{}, err
	}
	conn, err := s.connection(ctx, projectID)
	if err != nil {
		return ReportResult{}, err
	}
	if conn.PropertyID == nil || *conn.PropertyID == "" {
		return ReportResult{}, domain.ErrPropertyNotSelected
	}
	propertyID := *conn.PropertyID
	if !PropertyIDPattern.MatchString(propertyID) {
		return ReportResult{}, errors.New("ga4: the bound property id is not a GA4 property resource name")
	}

	var dates DateRange
	var warnings []string
	if kindPolicies[req.Kind].dated {
		tz := ""
		if conn.PropertyTimeZone != nil {
			tz = *conn.PropertyTimeZone
		}
		if dates, warnings, err = ResolveGA4DateRange(s.now(), tz, req.StartDate, req.EndDate); err != nil {
			return ReportResult{}, err
		}
	}
	resolved, err := ValidateReportRequest(req, dates)
	if err != nil {
		return ReportResult{}, err
	}

	switch req.Kind {
	case KindOrganicOverview:
		rep, err := s.runOverview(ctx, conn, propertyID, resolved, warnings, req.Refresh)
		if err != nil {
			return ReportResult{}, err
		}
		return ReportResult{Overview: &rep}, nil
	case KindMeasurementHealth:
		rep, err := s.runHealth(ctx, conn, propertyID, req.Refresh)
		if err != nil {
			return ReportResult{}, err
		}
		return ReportResult{Health: &rep}, nil
	}
	spec, ok := tabularSpec(req.Kind, resolved)
	if !ok {
		return ReportResult{}, fmt.Errorf("ga4: report kind %s has no runReport shape", req.Kind)
	}
	rep, err := s.runTabular(ctx, conn, propertyID, req.Kind, spec, resolved, warnings, req.Refresh)
	if err != nil {
		return ReportResult{}, err
	}
	return ReportResult{Tabular: &rep}, nil
}

// reportSpec is the runReport shape of one tabular report.
type reportSpec struct {
	dims, metrics []string
	dimFilter     json.RawMessage
	metricFilter  json.RawMessage
	orderMetric   string // ordered by this metric, descending
	// buffered reports fetch ComparisonFetchLimit rows from offset 0 and slice
	// the requested page from that buffer.
	buffered bool
}

// request builds the runReport call for r at (offset, limit).
func (sp reportSpec) request(r DateRange, limit, offset int) RunReportRequest {
	return RunReportRequest{
		DateRange:       r,
		Dimensions:      sp.dims,
		Metrics:         sp.metrics,
		DimensionFilter: sp.dimFilter,
		MetricFilter:    sp.metricFilter,
		OrderBys:        []OrderBy{{Metric: sp.orderMetric, Desc: true}},
		Limit:           limit,
		Offset:          offset,
	}
}

// Spec 20 3.3 breakdown dimensions.
var breakdownDims = map[string][]string{
	BreakdownEvent:               {"eventName"},
	BreakdownEventAndLandingPage: {"eventName", "hostName", "landingPage"},
	BreakdownChannelGroup:        {"sessionDefaultChannelGroup"},
	BreakdownSourceMedium:        {"sessionSourceMedium"},
	BreakdownCampaign:            {"sessionCampaignName"},
	BreakdownDevice:              {"deviceCategory"},
	BreakdownCountry:             {"country"},
	BreakdownNewVsReturning:      {"newVsReturning"},
}

// tabularSpec returns the Spec 20 3.3 runReport shape of a tabular kind for a
// resolved request; ok is false for organic_overview and measurement_health.
func tabularSpec(kind string, r ResolvedRequest) (reportSpec, bool) {
	var channelFilter json.RawMessage
	if r.Channel == ChannelOrganicSearch {
		channelFilter = OrganicSearchFilter()
	}
	dims := breakdownDims[r.Breakdown]
	switch kind {
	case KindOrganicLandingPages:
		return reportSpec{
			dims:        []string{"hostName", "landingPage"},
			metrics:     []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents", "sessionKeyEventRate"},
			dimFilter:   channelFilter,
			orderMetric: "sessions",
		}, true
	case KindPagePerformance:
		dims := []string{"hostName", "pagePath"}
		if r.IncludeDate {
			dims = append(dims, "date")
		}
		return reportSpec{
			dims:        dims,
			metrics:     []string{"screenPageViews", "activeUsers", "userEngagementDuration", "keyEvents"},
			dimFilter:   channelFilter,
			orderMetric: "screenPageViews",
		}, true
	case KindKeyEvents:
		return reportSpec{
			dims:         dims,
			metrics:      []string{"keyEvents", "totalUsers"},
			dimFilter:    channelFilter,
			metricFilter: json.RawMessage(keyEventsPositiveFilter),
			orderMetric:  "keyEvents",
		}, true
	case KindTrafficAcquisition:
		return reportSpec{
			dims:        dims,
			metrics:     []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents"},
			orderMetric: "sessions",
			buffered:    r.Breakdown == BreakdownSourceMedium,
		}, true
	case KindSiteSearch:
		return reportSpec{
			dims:        []string{"searchTerm"},
			metrics:     []string{"eventCount", "activeUsers", "sessions", "engagedSessions", "engagementRate"},
			dimFilter:   json.RawMessage(siteSearchFilter),
			orderMetric: "eventCount",
			buffered:    true,
		}, true
	case KindAudience:
		return reportSpec{
			dims:        dims,
			metrics:     []string{"activeUsers", "sessions", "engagementRate", "keyEvents"},
			dimFilter:   channelFilter,
			orderMetric: "activeUsers",
		}, true
	default:
		return reportSpec{}, false
	}
}

// runTabular serves a tabular report from ga4_reports or fetches and caches it.
// The key carries the connection's updated_at, so a rebind never reads an
// entry written for an earlier binding.
//
// The key holds only the resolved dates, so requests that resolve to the same
// range (a default range and an explicit one clamped onto it) share an entry.
// The cached report therefore carries only report-derived warnings, and this
// request's dateWarnings are put ahead of them on every hit and miss.
func (s *Service) runTabular(ctx context.Context, conn google.Connection, propertyID, kind string, spec reportSpec, r ResolvedRequest, dateWarnings []string, refresh bool) (TabularReport, error) {
	canon, err := json.Marshal(r)
	if err != nil {
		return TabularReport{}, fmt.Errorf("ga4: encode report request: %w", err)
	}
	key := ReportsCacheKey(conn.ProjectID, propertyID, conn.UpdatedAt, kind, canon)
	var rep TabularReport
	if refresh || !s.cacheGet(ctx, NamespaceReports, key, &rep) {
		budgetCtx, cancel := s.upstreamBudget(ctx)
		rep, err = s.fetchTabular(budgetCtx, conn, propertyID, kind, spec, r)
		cancel()
		if err != nil {
			return TabularReport{}, err
		}
		s.cacheSet(ctx, NamespaceReports, key, ReportsTTL, rep)
	}
	rep.Warnings = withDateWarnings(dateWarnings, rep.Warnings)
	return rep, nil
}

// upstreamBudget bounds every upstream call of one report run by a single
// upstream timeout (UpstreamTimeout unless the service was built with
// another), so a report that makes several sequential calls fits the same
// write deadline as one call. When the budget expires the pending call fails
// as the classified transient timeout a single slow call gives.
func (s *Service) upstreamBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.client.timeout)
}

// fetchTabular runs the runReport calls behind one tabular report.
//
// An unbuffered report makes one call at the requested (offset, limit). A
// buffered report (comparisons, source_medium, site_search) first fetches
// ComparisonFetchLimit rows from offset 0 and slices the page from them; only
// when the page reaches past that buffer and the report has more rows than it
// holds does it make a secondary call at (offset, limit). A comparison then
// fetches the previous period's buffer and appends WarnComparisonIncomplete
// when either period has more rows than its buffer. Calls run sequentially
// (current buffer, secondary page, previous buffer) under the caller's
// upstreamBudget. Warnings hold only these report-derived entries.
//
// A source_medium traffic_acquisition report also carries its diagnostic
// coverage and attribution diagnostics, and a site_search report its activity
// status and no_site_search_activity diagnostic. Both are judged on the
// complete buffer, never on the requested page.
func (s *Service) fetchTabular(ctx context.Context, conn google.Connection, propertyID, kind string, spec reportSpec, r ResolvedRequest) (TabularReport, error) {
	current := DateRange{StartDate: r.StartDate, EndDate: r.EndDate}
	warnings := []string{}
	var metas []ReportMetadata
	var quota json.RawMessage
	call := func(req RunReportRequest) (NormalizedReport, error) {
		res, err := s.runReportCall(ctx, conn, propertyID, req)
		if err != nil {
			return NormalizedReport{}, err
		}
		metas = append(metas, res.Metadata)
		if len(res.Quota) > 0 && string(res.Quota) != "null" {
			quota = res.Quota
		}
		return res, nil
	}

	rep := TabularReport{Source: SourceGA4, Kind: kind, Request: r}
	var buf NormalizedReport
	if !spec.buffered && !r.ComparePreviousPeriod {
		res, err := call(spec.request(current, r.Limit, r.Offset))
		if err != nil {
			return TabularReport{}, err
		}
		rep.Rows, rep.TotalRowCount = res.Rows, res.TotalRowCount
	} else {
		var err error
		if buf, err = call(spec.request(current, ComparisonFetchLimit, 0)); err != nil {
			return TabularReport{}, err
		}
		rep.TotalRowCount = buf.TotalRowCount
		rep.Rows = pageOf(buf.Rows, r.Offset, r.Limit)
		if r.Offset+r.Limit > len(buf.Rows) && buf.TotalRowCount > len(buf.Rows) {
			page, err := call(spec.request(current, r.Limit, r.Offset))
			if err != nil {
				return TabularReport{}, err
			}
			rep.Rows = page.Rows
		}
		if r.ComparePreviousPeriod {
			prevRange := PreviousPeriod(current)
			prev, err := call(spec.request(prevRange, ComparisonFetchLimit, 0))
			if err != nil {
				return TabularReport{}, err
			}
			if buf.TotalRowCount > len(buf.Rows) || prev.TotalRowCount > len(prev.Rows) {
				warnings = append(warnings, WarnComparisonIncomplete)
			}
			rep.Comparison = &Comparison{
				PreviousStartDate: prevRange.StartDate,
				PreviousEndDate:   prevRange.EndDate,
				Rows:              BuildComparison(buf.Rows, prev.Rows, spec.dims, spec.metrics),
			}
		}
	}

	rep.RowCount = len(rep.Rows)
	rep.PageInfo = pageInfo(r.Offset, rep.RowCount, rep.TotalRowCount)
	rep.ReportMetadata = MergeMetadata(metas...)
	rep.Quota = quota
	rep.Warnings = warnings

	// Guards 2 and 3 judge the complete buffer, never the requested page.
	switch {
	case kind == KindTrafficAcquisition && r.Breakdown == BreakdownSourceMedium:
		projectDomain, err := s.repo.GetProjectDomain(ctx, conn.ProjectID)
		if err != nil {
			return TabularReport{}, fmt.Errorf("ga4: read project domain: %w", err)
		}
		cov, diags := SourceMediumDiagnostics(buf.Rows, buf.TotalRowCount, rep.ReportMetadata, projectDomain)
		rep.DiagnosticCoverage, rep.Diagnostics = &cov, diags
	case kind == KindSiteSearch:
		status := SiteSearchStatus(len(buf.Rows), buf.TotalRowCount, rep.ReportMetadata.HasLimitedData)
		rep.SiteSearchActivity = &SiteSearchActivity{Status: status}
		rep.Diagnostics = siteSearchDiagnostics(status)
	}
	return rep, nil
}

// runReportCall posts one runReport for propertyID and normalizes the body
// against req. A budget that has already expired fails before the token mint,
// classified exactly as a transport timeout.
func (s *Service) runReportCall(ctx context.Context, conn google.Connection, propertyID string, req RunReportRequest) (NormalizedReport, error) {
	if err := ctx.Err(); err != nil {
		return NormalizedReport{}, google.WithAPIName(google.ClassifyTransportError(err), string(APIData))
	}
	var raw json.RawMessage
	if err := s.client.postJSON(ctx, conn, APIData, s.client.endpoints.Data, propertyID+":runReport", req, &raw); err != nil {
		return NormalizedReport{}, err
	}
	res, err := NormalizeGA4Response(raw, req)
	if err != nil {
		return NormalizedReport{}, google.WithAPIName(err, string(APIData))
	}
	return res, nil
}

// pageOf returns a copy of rows[offset : offset+limit], clipped to rows. It is
// never nil.
func pageOf(rows []Row, offset, limit int) []Row {
	if offset >= len(rows) {
		return []Row{}
	}
	end := min(offset+limit, len(rows))
	return append([]Row{}, rows[offset:end]...)
}

// pageInfo reports whether rows remain after a page of n rows at offset.
func pageInfo(offset, n, total int) PageInfo {
	next := offset + n
	if next >= total {
		return PageInfo{}
	}
	return PageInfo{HasMore: true, NextOffset: &next}
}
