package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/domain"
)

const dashboardAuditCandidatesPG = `
	SELECT id, start_url, status, pages_crawled, pages_total, current_phase, started_at, completed_at
	FROM public.audits
	WHERE project_id = $1
	ORDER BY started_at DESC, id DESC
`

const dashboardAuditCountsPG = `
	SELECT
		COALESCE(SUM(CASE WHEN severity = 'critical' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN severity = 'warning' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN severity = 'info' THEN 1 ELSE 0 END), 0),
		COUNT(DISTINCT CASE WHEN severity = 'critical' THEN page_url END),
		COUNT(DISTINCT CASE WHEN severity = 'warning' AND page_url NOT IN (
			SELECT c.page_url FROM public.audit_issues c WHERE c.audit_id = $1 AND c.severity = 'critical'
		) THEN page_url END)
	FROM public.audit_issues
	WHERE audit_id = $1
`

const dashboardAuditTopIssuesPG = `
	SELECT issue_type,
		MIN(CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END) AS severity_rank,
		COUNT(DISTINCT page_url) AS affected_pages
	FROM public.audit_issues
	WHERE audit_id = $1
	GROUP BY issue_type
	ORDER BY severity_rank ASC, affected_pages DESC, issue_type COLLATE "C" ASC
	LIMIT $2
`

const dashboardAuditLighthousePG = `
	SELECT AVG(performance_score)::float8, AVG(accessibility_score)::float8,
		AVG(best_practices_score)::float8, AVG(seo_score)::float8
	FROM public.audit_lighthouse_results
	WHERE audit_id = $1
`

const dashboardGSCConnectionPG = `
	SELECT id, updated_at, site_url, auth_status FROM public.gsc_connections WHERE project_id = $1
`

const dashboardGA4ConnectionPG = `
	SELECT id, updated_at, property_id, property_display_name, auth_status FROM public.ga4_connections WHERE project_id = $1
`

// searchConnectionVersionPG is the opaque row version (connection id plus
// updated_at) that the dashboard folds into the search card cache key.
func searchConnectionVersionPG(id uuid.UUID, updatedAt time.Time) string {
	return id.String() + "@" + updatedAt.UTC().Format(time.RFC3339Nano)
}

func mapDashboardPGError(err error, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: dashboard %s: %w", domain.ErrDatabase, what, err)
}

// TableProber reports whether a public-schema table exists, for the
// backend-neutral dashboard readers (R50-F4).
type TableProber struct {
	pool *pgxpool.Pool
}

// NewTableProber constructs a PostgreSQL TableProber.
func NewTableProber(pool *pgxpool.Pool) *TableProber {
	return &TableProber{pool: pool}
}

// TableExists reports whether public.<name> exists, through to_regclass.
func (p *TableProber) TableExists(ctx context.Context, name string) (bool, error) {
	var exists bool
	if err := p.pool.QueryRow(ctx, `SELECT to_regclass('public.' || $1::text) IS NOT NULL`, name).Scan(&exists); err != nil {
		return false, mapDashboardPGError(err, "probe table")
	}
	return exists, nil
}

// DashboardAuditReader is the PostgreSQL dashboard.AuditSummaryReader.
type DashboardAuditReader struct {
	pool *pgxpool.Pool
}

var _ dashboard.AuditSummaryReader = (*DashboardAuditReader)(nil)

// NewDashboardAuditReader constructs a PostgreSQL dashboard audit reader.
func NewDashboardAuditReader(pool *pgxpool.Pool) *DashboardAuditReader {
	return &DashboardAuditReader{pool: pool}
}

// ReadAuditSummary implements dashboard.AuditSummaryReader (spec 3.2, D6):
//   - it picks the newest audit whose start_url host matches the project
//     domain (ignoring a leading "www."), or the newest audit when the
//     domain is unset;
//   - no matching audit gives (empty, nil, nil);
//   - missing audit tables (SQLSTATE 42P01) give (not_configured, nil, nil).
func (r *DashboardAuditReader) ReadAuditSummary(ctx context.Context, project dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AuditSummary, error) {
	sum, err := r.pickAudit(ctx, project)
	if isUndefinedTable(err) {
		return dashboard.CardStatusNotConfigured, nil, nil
	}
	if err != nil {
		return "", nil, mapDashboardPGError(err, "read audits")
	}
	if sum == nil {
		return dashboard.CardStatusEmpty, nil, nil
	}

	var criticalPages, warningPages int
	if err := r.pool.QueryRow(ctx, dashboardAuditCountsPG, sum.AuditID).Scan(
		&sum.CriticalCount, &sum.WarningCount, &sum.InfoCount, &criticalPages, &warningPages,
	); err != nil {
		if isUndefinedTable(err) {
			return dashboard.CardStatusNotConfigured, nil, nil
		}
		return "", nil, mapDashboardPGError(err, "count audit issues")
	}
	sum.HealthScore = dashboard.HealthScore(criticalPages, warningPages, sum.PagesCrawled)

	top, err := r.topIssues(ctx, sum.AuditID)
	if isUndefinedTable(err) {
		return dashboard.CardStatusNotConfigured, nil, nil
	}
	if err != nil {
		return "", nil, mapDashboardPGError(err, "read top audit issues")
	}
	sum.TopIssues = top

	var perf, a11y, bp, seo *float64
	if err := r.pool.QueryRow(ctx, dashboardAuditLighthousePG, sum.AuditID).Scan(&perf, &a11y, &bp, &seo); err != nil {
		if isUndefinedTable(err) {
			return dashboard.CardStatusNotConfigured, nil, nil
		}
		return "", nil, mapDashboardPGError(err, "average lighthouse scores")
	}
	sum.LighthouseAvg = dashboard.NewLighthouseAverages(perf, a11y, bp, seo)
	return dashboard.CardStatusOK, sum, nil
}

func (r *DashboardAuditReader) pickAudit(ctx context.Context, project dashboard.ProjectMeta) (*dashboard.AuditSummary, error) {
	rows, err := r.pool.Query(ctx, dashboardAuditCandidatesPG, project.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	projectHost := dashboard.ProjectAuditHost(project.Domain)
	for rows.Next() {
		var (
			id               uuid.UUID
			startURL, status string
			phase            string
			crawled, total   int
			startedAt        time.Time
			completedAt      *time.Time
		)
		if err := rows.Scan(&id, &startURL, &status, &crawled, &total, &phase, &startedAt, &completedAt); err != nil {
			return nil, err
		}
		if !dashboard.AuditHostMatches(startURL, projectHost) {
			continue
		}
		var completed *time.Time
		if completedAt != nil {
			c := completedAt.UTC()
			completed = &c
		}
		return &dashboard.AuditSummary{
			AuditID:      id,
			Status:       status,
			StartURL:     startURL,
			PagesCrawled: crawled,
			PagesTotal:   total,
			CurrentPhase: phase,
			StartedAt:    startedAt.UTC(),
			CompletedAt:  completed,
			TopIssues:    []dashboard.TopIssue{},
		}, nil
	}
	return nil, rows.Err()
}

func (r *DashboardAuditReader) topIssues(ctx context.Context, auditID uuid.UUID) ([]dashboard.TopIssue, error) {
	rows, err := r.pool.Query(ctx, dashboardAuditTopIssuesPG, auditID, dashboard.MaxTopIssues)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashboard.TopIssue{}
	for rows.Next() {
		var issue dashboard.TopIssue
		var rank int
		if err := rows.Scan(&issue.IssueType, &rank, &issue.AffectedPages); err != nil {
			return nil, err
		}
		issue.Severity = dashboard.AuditSeverityName(rank)
		out = append(out, issue)
	}
	return out, rows.Err()
}

// DashboardSearchConnectionReader is the PostgreSQL
// dashboard.SearchConnectionReader over gsc_connections and ga4_connections.
type DashboardSearchConnectionReader struct {
	pool *pgxpool.Pool
}

var _ dashboard.SearchConnectionReader = (*DashboardSearchConnectionReader)(nil)

// NewDashboardSearchConnectionReader constructs a PostgreSQL search connection reader.
func NewDashboardSearchConnectionReader(pool *pgxpool.Pool) *DashboardSearchConnectionReader {
	return &DashboardSearchConnectionReader{pool: pool}
}

// ReadSearchConnections implements dashboard.SearchConnectionReader (D24).
// GSC is connected when its row is active with a bound site_url; GA4 when its
// row is active with a bound property_id. The stored site URL and property
// display name are returned whenever present. Missing tables give
// (zero, not_configured, nil).
func (r *DashboardSearchConnectionReader) ReadSearchConnections(ctx context.Context, projectID uuid.UUID) (dashboard.SearchConnections, dashboard.CardStatus, error) {
	var out dashboard.SearchConnections

	var gscID uuid.UUID
	var gscUpdatedAt time.Time
	var siteURL *string
	var gscStatus string
	err := r.pool.QueryRow(ctx, dashboardGSCConnectionPG, projectID).Scan(&gscID, &gscUpdatedAt, &siteURL, &gscStatus)
	switch {
	case isUndefinedTable(err):
		return dashboard.SearchConnections{}, dashboard.CardStatusNotConfigured, nil
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return dashboard.SearchConnections{}, "", mapDashboardPGError(err, "read gsc connection")
	default:
		out.GSCSiteURL = siteURL
		out.GSCConnected = dashboard.SearchConnectionActive(gscStatus, siteURL != nil)
		out.GSCVersion = searchConnectionVersionPG(gscID, gscUpdatedAt)
	}

	var ga4ID uuid.UUID
	var ga4UpdatedAt time.Time
	var propertyID, displayName *string
	var ga4Status string
	err = r.pool.QueryRow(ctx, dashboardGA4ConnectionPG, projectID).Scan(&ga4ID, &ga4UpdatedAt, &propertyID, &displayName, &ga4Status)
	switch {
	case isUndefinedTable(err):
		return dashboard.SearchConnections{}, dashboard.CardStatusNotConfigured, nil
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return dashboard.SearchConnections{}, "", mapDashboardPGError(err, "read ga4 connection")
	default:
		out.GA4PropertyID = propertyID
		out.GA4PropertyDisplayName = displayName
		out.GA4Connected = dashboard.SearchConnectionActive(ga4Status, propertyID != nil)
		out.GA4Version = searchConnectionVersionPG(ga4ID, ga4UpdatedAt)
	}
	return out, dashboard.CardStatusOK, nil
}
