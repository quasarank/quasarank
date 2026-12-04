package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

// The adapters below bind the Wave 50 dashboard and embed consumer ports to the
// first-party producers (D1, D7). They live in the composition root, so
// internal/app/dashboard and internal/app/embeds import no producer package,
// and the embed payloads come from the MCP tool mappers so MCP and embeds
// cannot drift (A50-6).

// Embed query values the adapters interpret (embeds.SearchConsoleQuery and
// embeds.RankOverviewQuery).
const (
	embedBrandedBranded    = "branded"
	embedBrandedNonBranded = "non_branded"
	embedDeviceBoth        = "both"
	gscBrandedValue        = "BRANDED"
	gscNonBrandedValue     = "NON_BRANDED"
	// gscEmergingRecentDays is the recent emerging-query window (D25).
	gscEmergingRecentDays = 7
	// gscEmergingBaselineDays is the baseline window before the recent one (D25).
	gscEmergingBaselineDays = 28
)

// ---------------------------------------------------------------------------
// Dashboard project reader (D23).

type dashboardProjectReader struct{ projects *projects.Service }

// newDashboardProjectReader adapts projects.Service.Get(ctx, id, false):
// missing and archived projects answer an error wrapping domain.ErrNotFound.
func newDashboardProjectReader(svc *projects.Service) dashboard.ProjectReader {
	return dashboardProjectReader{projects: svc}
}

func (r dashboardProjectReader) GetActiveProject(ctx context.Context, projectID uuid.UUID) (dashboard.ProjectMeta, error) {
	p, err := r.projects.Get(ctx, projectID, false)
	if err != nil {
		return dashboard.ProjectMeta{}, err
	}
	return dashboard.ProjectMeta{
		ID:              p.ID,
		Name:            p.Name,
		BrandName:       p.BrandName,
		Domain:          p.Domain,
		DefaultCountry:  p.DefaultCountry,
		LocationCode:    p.LocationCode,
		DefaultLanguage: p.DefaultLanguage,
	}, nil
}

// ---------------------------------------------------------------------------
// Search Console metrics for the dashboard search card (D25, R50-F5).

type gscMetricsAdapter struct {
	gsc gsc.GSCReader
	now func() time.Time
}

// newGSCMetricsAdapter implements dashboard.GSCMetricsReader over the Wave 10
// GSCReader. now resolves the emerging-query windows; it must not be nil.
func newGSCMetricsAdapter(reader gsc.GSCReader, now func() time.Time) dashboard.GSCMetricsReader {
	if now == nil {
		panic("cli: newGSCMetricsAdapter requires a clock")
	}
	return gscMetricsAdapter{gsc: reader, now: now}
}

// ReadKPIs reads the last_28_days overview: totals plus the striking-distance
// rows Wave 10 already filters and orders. A nil average position stays nil.
func (a gscMetricsAdapter) ReadKPIs(ctx context.Context, projectID uuid.UUID) (dashboard.GSCKPIs, error) {
	ov, err := a.gsc.GetOverview(ctx, projectID, gsc.OverviewQuery{DashboardFilter: gsc.DashboardFilter{Range: gsc.PresetLast28Days}})
	if err != nil {
		return dashboard.GSCKPIs{}, err
	}
	out := dashboard.GSCKPIs{
		Clicks:           ov.Totals.Clicks,
		Impressions:      ov.Totals.Impressions,
		CTR:              ov.Totals.CTR,
		StrikingDistance: make([]dashboard.OpportunityItem, 0, len(ov.StrikingDistance)),
	}
	if ov.Totals.Position != nil {
		pos := *ov.Totals.Position
		out.AvgPosition = &pos
	}
	for _, row := range ov.StrikingDistance {
		out.StrikingDistance = append(out.StrikingDistance, dashboard.OpportunityItem{
			Query:       row.Query,
			Page:        row.Page,
			Clicks:      row.Clicks,
			Impressions: row.Impressions,
			Position:    row.Position,
		})
	}
	return out, nil
}

// gscEmergingWindows returns the recent [end-6d, end] and baseline
// [end-34d, end-7d] windows, where end is the UTC day of now minus
// gsc.DataLagDays (D25).
func gscEmergingWindows(now time.Time) (recentStart, recentEnd, baselineStart, baselineEnd string) {
	today := now.UTC()
	end := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -gsc.DataLagDays)
	recentFrom := end.AddDate(0, 0, -(gscEmergingRecentDays - 1))
	baseTo := recentFrom.AddDate(0, 0, -1)
	baseFrom := baseTo.AddDate(0, 0, -(gscEmergingBaselineDays - 1))
	return recentFrom.Format(time.DateOnly), end.Format(time.DateOnly), baseFrom.Format(time.DateOnly), baseTo.Format(time.DateOnly)
}

// ReadQueryImpressions reads per-query impressions for the recent and the
// baseline window, each with rowLimit rows at most.
func (a gscMetricsAdapter) ReadQueryImpressions(ctx context.Context, projectID uuid.UUID, rowLimit int) (recent, baseline []dashboard.EmergingQuery, err error) {
	rs, re, bs, be := gscEmergingWindows(a.now())
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		recent, err = a.queryImpressions(gctx, projectID, rs, re, rowLimit)
		return err
	})
	g.Go(func() (err error) {
		baseline, err = a.queryImpressions(gctx, projectID, bs, be, rowLimit)
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	return recent, baseline, nil
}

func (a gscMetricsAdapter) queryImpressions(ctx context.Context, projectID uuid.UUID, start, end string, rowLimit int) ([]dashboard.EmergingQuery, error) {
	res, err := a.gsc.QueryPerformance(ctx, projectID, gsc.PerformanceRequest{
		Dimensions: []string{gsc.DimensionQuery},
		StartDate:  start,
		EndDate:    end,
		RowLimit:   rowLimit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]dashboard.EmergingQuery, 0, len(res.Rows))
	for _, row := range res.Rows {
		out = append(out, dashboard.EmergingQuery{Query: row.Dimensions[gsc.DimensionQuery], Impressions: row.Impressions})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// GA4 organic metrics for the dashboard search card (m8).

type ga4OrganicAdapter struct{ ga4 ga4.GA4Reader }

// newGA4OrganicAdapter implements dashboard.GA4OrganicReader over the Wave 20
// GA4Reader's default organic overview.
func newGA4OrganicAdapter(reader ga4.GA4Reader) dashboard.GA4OrganicReader {
	return ga4OrganicAdapter{ga4: reader}
}

// ReadOrganic rounds the current-period sessions and keyEvents to int64; an
// absent or non-finite value stays nil.
func (a ga4OrganicAdapter) ReadOrganic(ctx context.Context, projectID uuid.UUID) (sessions, keyEvents *int64, err error) {
	rep, err := a.ga4.GetOrganicOverview(ctx, projectID, false)
	if err != nil {
		return nil, nil, err
	}
	return roundGA4Metric(rep.Current["sessions"]), roundGA4Metric(rep.Current["keyEvents"]), nil
}

func roundGA4Metric(v *float64) *int64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	n := int64(math.Round(*v))
	return &n
}

// ---------------------------------------------------------------------------
// rank_overview embed source (D7, R50-F3).

type rankEmbedSource struct{ rank rank.Service }

// newRankEmbedSource reads stored rank data through rank.Service and maps it
// with the get_rank_tracker payload mapper.
func newRankEmbedSource(svc rank.Service) embeds.RankOverviewSource {
	return rankEmbedSource{rank: svc}
}

// ReadRankOverview lists the project's trackers when q.TrackerID is nil.
// Otherwise the tracker must be one of the embed project's active trackers
// (any other id answers domain.ErrNotFound before any result read); its
// latest 7-day results are filtered by device, then paged by offset and a
// limit clamped to 1..embeds.MaxQueryLimit.
func (s rankEmbedSource) ReadRankOverview(ctx context.Context, projectID uuid.UUID, q embeds.RankOverviewQuery) (embeds.RankOverviewSnapshot, error) {
	configs, err := s.rank.ListConfigs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if q.TrackerID == nil {
		return embeds.RankOverviewSnapshot(mcptransport.RankTrackerStructuredContentPage(configs, nil, 0, 0)), nil
	}
	if !trackerInProject(configs, projectID, *q.TrackerID) {
		return nil, fmt.Errorf("%w: rank tracker not found", domain.ErrNotFound)
	}
	latest, err := s.rank.GetLatestResults(ctx, projectID, *q.TrackerID, rank.DefaultComparePeriod)
	if err != nil {
		return nil, err
	}
	if q.Device != "" && q.Device != embedDeviceBoth {
		rows := make([]rank.RankResultRow, 0, len(latest.Rows))
		for _, row := range latest.Rows {
			if row.Device == q.Device {
				rows = append(rows, row)
			}
		}
		latest.Rows = rows
	}
	limit := q.Limit
	if limit < 1 {
		limit = embeds.DefaultQueryLimit
	}
	limit = min(limit, embeds.MaxQueryLimit)
	return embeds.RankOverviewSnapshot(mcptransport.RankTrackerStructuredContentPage(nil, &latest, max(q.Offset, 0), limit)), nil
}

func trackerInProject(configs []rank.ConfigSummary, projectID, trackerID uuid.UUID) bool {
	for _, c := range configs {
		if c.ID == trackerID && c.ProjectID == projectID {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// search_console_performance embed source (D7, R50-F2).

type gscEmbedSource struct{ gsc gsc.GSCReader }

// newGSCEmbedSource reads Search Console rows through the read-only GSCReader
// and maps them with the get_search_console_performance mapper.
func newGSCEmbedSource(reader gsc.GSCReader) embeds.SearchConsoleSource {
	return gscEmbedSource{gsc: reader}
}

// ReadSearchConsolePerformance answers the connected rows payload, or the
// public not-connected payload {ok:false, connected:false, reason, rows:[]}
// (never a connectUrl) for every connection state mcptransport.
// GSCConnectionReason classifies, so a disconnected or reconnect-required
// project gives a clean 200 instead of an error. Other errors pass through.
func (s gscEmbedSource) ReadSearchConsolePerformance(ctx context.Context, projectID uuid.UUID, q embeds.SearchConsoleQuery) (embeds.SearchConsoleSnapshot, error) {
	res, err := s.gsc.QueryPerformance(ctx, projectID, gscEmbedRequest(q))
	if err != nil {
		if reason, ok := mcptransport.GSCConnectionReason(err); ok {
			return gscEmbedNotConnected(reason), nil
		}
		return nil, err
	}
	if res.SiteURL == "" {
		reason, _ := mcptransport.GSCConnectionReason(domain.ErrNotConnected)
		return gscEmbedNotConnected(reason), nil
	}
	return embeds.SearchConsoleSnapshot(mcptransport.SearchConsoleStructuredContent(res, "")), nil
}

func gscEmbedNotConnected(reason string) embeds.SearchConsoleSnapshot {
	return embeds.SearchConsoleSnapshot{"ok": false, "connected": false, "reason": reason, "rows": []any{}}
}

// gscEmbedRequest maps the parsed embed query onto a Search Analytics request:
// page becomes a page equals filter and brandedClassification a
// brandedClassification equals filter (all adds none).
func gscEmbedRequest(q embeds.SearchConsoleQuery) gsc.PerformanceRequest {
	filters := make([]gsc.Filter, 0, len(q.Filters)+2)
	for _, f := range q.Filters {
		filters = append(filters, gsc.Filter{Dimension: f.Dimension, Operator: f.Operator, Expression: f.Expression})
	}
	if q.Page != "" {
		filters = append(filters, gsc.Filter{Dimension: gsc.DimensionPage, Operator: gsc.OperatorEquals, Expression: q.Page})
	}
	switch q.BrandedClassification {
	case embedBrandedBranded:
		filters = append(filters, gsc.Filter{Dimension: gsc.DimensionBrandedClassification, Operator: gsc.OperatorEquals, Expression: gscBrandedValue})
	case embedBrandedNonBranded:
		filters = append(filters, gsc.Filter{Dimension: gsc.DimensionBrandedClassification, Operator: gsc.OperatorEquals, Expression: gscNonBrandedValue})
	}
	return gsc.PerformanceRequest{
		Type:           q.Type,
		DateRange:      q.DateRange,
		StartDate:      q.StartDate,
		EndDate:        q.EndDate,
		Dimensions:     q.Dimensions,
		Filters:        filters,
		RowLimit:       q.Limit,
		StartRow:       q.StartRow,
		MinPosition:    q.MinPosition,
		MaxPosition:    q.MaxPosition,
		MinImpressions: q.MinImpressions,
	}
}

// ---------------------------------------------------------------------------
// SERP snapshot resolver (D8, A50-8).

// serpSnapshotTool is the widget source whose resultId an embed snapshot_key names.
const serpSnapshotTool = "get_serp_results"

type serpSnapshotResolver struct{ widgets *mcptransport.WidgetStore }

// newSerpSnapshotResolver resolves a get_serp_results resultId through the
// process's one WidgetStore, scoped to the embed project.
func newSerpSnapshotResolver(widgets *mcptransport.WidgetStore) *serpSnapshotResolver {
	return &serpSnapshotResolver{widgets: widgets}
}

var _ embeds.SnapshotResolver = (*serpSnapshotResolver)(nil)

// ResolveSerpSnapshot returns the saved structured content, decoded with exact
// numbers. Unknown, expired, cross-tool and cross-project keys answer false.
func (r *serpSnapshotResolver) ResolveSerpSnapshot(ctx context.Context, projectID uuid.UUID, key string) (map[string]any, bool, error) {
	if r == nil || r.widgets == nil {
		return nil, false, nil
	}
	snap, ok := r.widgets.Lookup(ctx, serpSnapshotTool, projectID.String(), strings.TrimSpace(key))
	if !ok {
		return nil, false, nil
	}
	raw, ok := snap.Data.(json.RawMessage)
	if !ok {
		return nil, false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil || out == nil {
		// A snapshot that is not a JSON object cannot be frozen into an embed;
		// it is treated like an expired one.
		return nil, false, nil
	}
	return out, true, nil
}
