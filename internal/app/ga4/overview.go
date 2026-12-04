package ga4

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/app/google"
)

// overviewMetrics are the organic_overview metrics (Spec 20 3.3 row 4).
var overviewMetrics = []string{"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents"}

// Overview limits and the key_events_sharp_decline rule (Spec 20 3.2 guard 5):
// the previous period has at least sharpDeclineFloor key events and the
// change is at most sharpDeclineChange.
const (
	overviewTrendLimit = 1000
	sharpDeclineFloor  = 5
	sharpDeclineChange = -0.5
)

// Trend dimensions by trend.
var trendDims = map[string]string{
	TrendDaily:  "date",
	TrendWeekly: "yearWeek",
}

// GA4Reader is the narrow read port for the Wave 50 dashboard GA4 card: the
// connection state and the default 28-day organic overview.
type GA4Reader interface {
	GetConnectionSummary(ctx context.Context, projectID uuid.UUID) (ConnectionSummary, error)
	GetOrganicOverview(ctx context.Context, projectID uuid.UUID, refresh bool) (OverviewReport, error)
}

var _ GA4Reader = (*Service)(nil)

// GetOrganicOverview runs the default organic_overview report: the 28 complete
// days ending on the property's last complete day, against the period before
// it, with a daily trend. It shares RunReport's validation, connection checks
// and ga4_overview cache entry.
func (s *Service) GetOrganicOverview(ctx context.Context, projectID uuid.UUID, refresh bool) (OverviewReport, error) {
	res, err := s.RunReport(ctx, projectID, ReportRequest{Kind: KindOrganicOverview, Refresh: refresh})
	if err != nil {
		return OverviewReport{}, err
	}
	return *res.Overview, nil
}

// runOverview serves the organic_overview report from ga4_overview or fetches
// and caches it. The key carries the connection's updated_at, so a rebind
// never reads an entry written for an earlier binding. As in runTabular, the
// cached report holds only report-derived warnings, and this request's
// dateWarnings are put ahead of them on every hit and miss.
func (s *Service) runOverview(ctx context.Context, conn google.Connection, propertyID string, r ResolvedRequest, dateWarnings []string, refresh bool) (OverviewReport, error) {
	current := DateRange{StartDate: r.StartDate, EndDate: r.EndDate}
	previous := PreviousPeriod(current)
	req := OverviewRequest{
		StartDate:         current.StartDate,
		EndDate:           current.EndDate,
		PreviousStartDate: previous.StartDate,
		PreviousEndDate:   previous.EndDate,
		Channel:           r.Channel,
		Trend:             r.Trend,
	}
	canon, err := json.Marshal(req)
	if err != nil {
		return OverviewReport{}, fmt.Errorf("ga4: encode overview request: %w", err)
	}
	key := OverviewCacheKey(conn.ProjectID, propertyID, conn.UpdatedAt, canon)
	var rep OverviewReport
	if refresh || !s.cacheGet(ctx, NamespaceOverview, key, &rep) {
		budgetCtx, cancel := s.upstreamBudget(ctx)
		rep, err = s.fetchOverview(budgetCtx, conn, propertyID, req)
		cancel()
		if err != nil {
			return OverviewReport{}, err
		}
		s.cacheSet(ctx, NamespaceOverview, key, OverviewTTL, rep)
	}
	rep.Warnings = withDateWarnings(dateWarnings, rep.Warnings)
	return rep, nil
}

// fetchOverview runs the three Organic Search runReport calls of the overview
// in parallel under the caller's upstreamBudget: the current and previous
// summaries (no dimensions, limit 1, no orderBys) and the trend (date or
// yearWeek ascending, limit overviewTrendLimit). The first failure cancels the
// other calls and is returned.
func (s *Service) fetchOverview(ctx context.Context, conn google.Connection, propertyID string, req OverviewRequest) (OverviewReport, error) {
	current := DateRange{StartDate: req.StartDate, EndDate: req.EndDate}
	previous := DateRange{StartDate: req.PreviousStartDate, EndDate: req.PreviousEndDate}
	trendDim := trendDims[req.Trend]
	if trendDim == "" {
		return OverviewReport{}, fmt.Errorf("ga4: overview trend %q has no dimension", req.Trend)
	}
	summary := func(d DateRange) RunReportRequest {
		return RunReportRequest{DateRange: d, Metrics: overviewMetrics, DimensionFilter: OrganicSearchFilter(), Limit: 1}
	}
	calls := [3]RunReportRequest{
		summary(current),
		summary(previous),
		{
			DateRange:       current,
			Dimensions:      []string{trendDim},
			Metrics:         overviewMetrics,
			DimensionFilter: OrganicSearchFilter(),
			OrderBys:        []OrderBy{{Dimension: trendDim}},
			Limit:           overviewTrendLimit,
		},
	}
	var results [3]NormalizedReport
	g, gctx := errgroup.WithContext(ctx)
	for i := range calls {
		g.Go(func() error {
			res, err := s.runReportCall(gctx, conn, propertyID, calls[i])
			if err != nil {
				return err
			}
			results[i] = res
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return OverviewReport{}, err
	}
	cur, prev, trend := results[0], results[1], results[2]

	rep := OverviewReport{
		Source:         SourceGA4,
		Kind:           KindOrganicOverview,
		Request:        req,
		Current:        summaryMetrics(cur),
		Previous:       summaryMetrics(prev),
		Comparison:     make(map[string]*float64, len(overviewMetrics)),
		Trend:          make([]TrendPoint, 0, len(trend.Rows)),
		ReportMetadata: MergeMetadata(cur.Metadata, prev.Metadata, trend.Metadata),
		Warnings:       []string{},
	}
	for _, m := range overviewMetrics {
		rep.Comparison[m] = PercentChange(rep.Current[m], rep.Previous[m])
	}
	for _, row := range trend.Rows {
		rep.Trend = append(rep.Trend, TrendPoint{Period: row.Dimensions[trendDim], Metrics: row.Metrics})
	}
	if trend.TotalRowCount > len(trend.Rows) {
		rep.Warnings = append(rep.Warnings, WarnTrendTruncated)
	}
	for _, res := range results {
		if len(res.Quota) > 0 && string(res.Quota) != "null" {
			rep.Quota = res.Quota
		}
	}
	rep.Diagnostics = overviewDiagnostics(rep)
	return rep, nil
}

// summaryMetrics maps a no-dimension summary to its overview metrics. An empty
// summary gives 0 for every metric except those GA4 restricted, which stay
// nil so they marshal as JSON null.
func summaryMetrics(res NormalizedReport) map[string]*float64 {
	out := make(map[string]*float64, len(overviewMetrics))
	for _, m := range overviewMetrics {
		switch {
		case len(res.Rows) > 0:
			if v := res.Rows[0].Metrics[m]; v != nil {
				cp := *v
				out[m] = &cp
			} else {
				out[m] = nil
			}
		case slices.Contains(res.Metadata.RestrictedMetrics, m):
			out[m] = nil
		default:
			zero := 0.0
			out[m] = &zero
		}
	}
	return out
}

// overviewDiagnostics returns the structured overview diagnostics (Spec 20 3.2
// guard 5): key_events_sharp_decline when the data is not limited, the
// previous period has at least sharpDeclineFloor key events, and key events
// changed by sharpDeclineChange or less. It is never nil.
func overviewDiagnostics(rep OverviewReport) []Diagnostic {
	out := []Diagnostic{}
	prev, cur, change := rep.Previous["keyEvents"], rep.Current["keyEvents"], rep.Comparison["keyEvents"]
	if rep.ReportMetadata.HasLimitedData || prev == nil || cur == nil || change == nil ||
		*prev < sharpDeclineFloor || *change > sharpDeclineChange {
		return out
	}
	return append(out, Diagnostic{
		Code:     DiagKeyEventsSharpDecline,
		Severity: SeverityWarning,
		Message: fmt.Sprintf("Organic key events fell %.0f%% versus the previous period (%g to %g). Check key event configuration and recent site changes.",
			-100*(*change), *prev, *cur),
	})
}

// withDateWarnings returns this request's date warnings followed by the
// report's own warnings, as a new slice that is never nil.
func withDateWarnings(dateWarnings, reportWarnings []string) []string {
	return append(append(make([]string, 0, len(dateWarnings)+len(reportWarnings)), dateWarnings...), reportWarnings...)
}
