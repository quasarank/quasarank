package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/dashboard"
)

const dashboardAuditCandidatesSQ = `
	SELECT id, start_url, status, pages_crawled, pages_total, current_phase, started_at, completed_at
	FROM audits
	WHERE project_id = ?
	ORDER BY started_at DESC, id DESC
`

const dashboardAuditCountsSQ = `
	SELECT
		COALESCE(SUM(CASE WHEN severity = 'critical' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN severity = 'warning' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN severity = 'info' THEN 1 ELSE 0 END), 0),
		COUNT(DISTINCT CASE WHEN severity = 'critical' THEN page_url END),
		COUNT(DISTINCT CASE WHEN severity = 'warning' AND page_url NOT IN (
			SELECT c.page_url FROM audit_issues c WHERE c.audit_id = ?1 AND c.severity = 'critical'
		) THEN page_url END)
	FROM audit_issues
	WHERE audit_id = ?1
`

const dashboardAuditTopIssuesSQ = `
	SELECT issue_type,
		MIN(CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END) AS severity_rank,
		COUNT(DISTINCT page_url) AS affected_pages
	FROM audit_issues
	WHERE audit_id = ?
	GROUP BY issue_type
	ORDER BY severity_rank ASC, affected_pages DESC, issue_type ASC
	LIMIT ?
`

const dashboardAuditLighthouseSQ = `
	SELECT AVG(performance_score), AVG(accessibility_score), AVG(best_practices_score), AVG(seo_score)
	FROM audit_lighthouse_results
	WHERE audit_id = ?
`

const dashboardGSCConnectionSQ = `
	SELECT id, updated_at, site_url, auth_status FROM gsc_connections WHERE project_id = ?
`

const dashboardGA4ConnectionSQ = `
	SELECT id, updated_at, property_id, property_display_name, auth_status FROM ga4_connections WHERE project_id = ?
`

func mapDashboardSQError(err error, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("dashboard %s: %w", what, MapError(err, ""))
}

// TableProber reports whether a main-schema table exists, for the
// backend-neutral dashboard readers (R50-F4).
type TableProber struct {
	db *DB
}

// NewTableProber constructs a SQLite TableProber.
func NewTableProber(sdb *DB) *TableProber {
	return &TableProber{db: sdb}
}

// TableExists reports whether the table exists in sqlite_master.
func (p *TableProber) TableExists(ctx context.Context, name string) (bool, error) {
	var n int
	if err := p.db.ReadDB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name,
	).Scan(&n); err != nil {
		return false, mapDashboardSQError(err, "probe table")
	}
	return n > 0, nil
}

// DashboardAuditReader is the SQLite dashboard.AuditSummaryReader.
type DashboardAuditReader struct {
	db *DB
}

var _ dashboard.AuditSummaryReader = (*DashboardAuditReader)(nil)

// NewDashboardAuditReader constructs a SQLite dashboard audit reader.
func NewDashboardAuditReader(sdb *DB) *DashboardAuditReader {
	return &DashboardAuditReader{db: sdb}
}

// ReadAuditSummary implements dashboard.AuditSummaryReader (spec 3.2, D6):
//   - it picks the newest audit whose start_url host matches the project
//     domain (ignoring a leading "www."), or the newest audit when the
//     domain is unset;
//   - no matching audit gives (empty, nil, nil);
//   - missing audit tables ("no such table") give (not_configured, nil, nil).
func (r *DashboardAuditReader) ReadAuditSummary(ctx context.Context, project dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AuditSummary, error) {
	sum, err := r.pickAudit(ctx, project)
	if isUndefinedTable(err) {
		return dashboard.CardStatusNotConfigured, nil, nil
	}
	if err != nil {
		return "", nil, mapDashboardSQError(err, "read audits")
	}
	if sum == nil {
		return dashboard.CardStatusEmpty, nil, nil
	}
	auditID := sum.AuditID.String()

	var criticalPages, warningPages int
	if err := r.db.ReadDB().QueryRowContext(ctx, dashboardAuditCountsSQ, auditID).Scan(
		&sum.CriticalCount, &sum.WarningCount, &sum.InfoCount, &criticalPages, &warningPages,
	); err != nil {
		if isUndefinedTable(err) {
			return dashboard.CardStatusNotConfigured, nil, nil
		}
		return "", nil, mapDashboardSQError(err, "count audit issues")
	}
	sum.HealthScore = dashboard.HealthScore(criticalPages, warningPages, sum.PagesCrawled)

	top, err := r.topIssues(ctx, auditID)
	if isUndefinedTable(err) {
		return dashboard.CardStatusNotConfigured, nil, nil
	}
	if err != nil {
		return "", nil, mapDashboardSQError(err, "read top audit issues")
	}
	sum.TopIssues = top

	var perf, a11y, bp, seo sql.NullFloat64
	if err := r.db.ReadDB().QueryRowContext(ctx, dashboardAuditLighthouseSQ, auditID).Scan(&perf, &a11y, &bp, &seo); err != nil {
		if isUndefinedTable(err) {
			return dashboard.CardStatusNotConfigured, nil, nil
		}
		return "", nil, mapDashboardSQError(err, "average lighthouse scores")
	}
	sum.LighthouseAvg = dashboard.NewLighthouseAverages(nullFloatPtr(perf), nullFloatPtr(a11y), nullFloatPtr(bp), nullFloatPtr(seo))
	return dashboard.CardStatusOK, sum, nil
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func (r *DashboardAuditReader) pickAudit(ctx context.Context, project dashboard.ProjectMeta) (*dashboard.AuditSummary, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, dashboardAuditCandidatesSQ, project.ID.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	projectHost := dashboard.ProjectAuditHost(project.Domain)
	for rows.Next() {
		var (
			rawID, startURL, status, phase, startedAt string
			crawled, total                            int
			completedAt                               sql.NullString
		)
		if err := rows.Scan(&rawID, &startURL, &status, &crawled, &total, &phase, &startedAt, &completedAt); err != nil {
			return nil, err
		}
		if !dashboard.AuditHostMatches(startURL, projectHost) {
			continue
		}
		id, err := uuid.Parse(rawID)
		if err != nil {
			return nil, fmt.Errorf("parse audit id %q: %w", rawID, err)
		}
		started, err := ParseTime(startedAt)
		if err != nil {
			return nil, err
		}
		completed, err := ParseNullTime(completedAt)
		if err != nil {
			return nil, err
		}
		return &dashboard.AuditSummary{
			AuditID:      id,
			Status:       status,
			StartURL:     startURL,
			PagesCrawled: crawled,
			PagesTotal:   total,
			CurrentPhase: phase,
			StartedAt:    started,
			CompletedAt:  completed,
			TopIssues:    []dashboard.TopIssue{},
		}, nil
	}
	return nil, rows.Err()
}

func (r *DashboardAuditReader) topIssues(ctx context.Context, auditID string) ([]dashboard.TopIssue, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, dashboardAuditTopIssuesSQ, auditID, dashboard.MaxTopIssues)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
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

// DashboardSearchConnectionReader is the SQLite
// dashboard.SearchConnectionReader over gsc_connections and ga4_connections.
type DashboardSearchConnectionReader struct {
	db *DB
}

var _ dashboard.SearchConnectionReader = (*DashboardSearchConnectionReader)(nil)

// NewDashboardSearchConnectionReader constructs a SQLite search connection reader.
func NewDashboardSearchConnectionReader(sdb *DB) *DashboardSearchConnectionReader {
	return &DashboardSearchConnectionReader{db: sdb}
}

// ReadSearchConnections implements dashboard.SearchConnectionReader (D24).
// GSC is connected when its row is active with a bound site_url; GA4 when its
// row is active with a bound property_id. The stored site URL and property
// display name are returned whenever present. Missing tables give
// (zero, not_configured, nil).
func (r *DashboardSearchConnectionReader) ReadSearchConnections(ctx context.Context, projectID uuid.UUID) (dashboard.SearchConnections, dashboard.CardStatus, error) {
	var out dashboard.SearchConnections
	pid := projectID.String()

	var gscID, gscUpdatedAt string
	var siteURL sql.NullString
	var gscStatus string
	err := r.db.ReadDB().QueryRowContext(ctx, dashboardGSCConnectionSQ, pid).Scan(&gscID, &gscUpdatedAt, &siteURL, &gscStatus)
	switch {
	case isUndefinedTable(err):
		return dashboard.SearchConnections{}, dashboard.CardStatusNotConfigured, nil
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return dashboard.SearchConnections{}, "", mapDashboardSQError(err, "read gsc connection")
	default:
		out.GSCSiteURL = nullStringPtr(siteURL)
		out.GSCConnected = dashboard.SearchConnectionActive(gscStatus, siteURL.Valid)
		out.GSCVersion = gscID + "@" + gscUpdatedAt
	}

	var ga4ID, ga4UpdatedAt string
	var propertyID, displayName sql.NullString
	var ga4Status string
	err = r.db.ReadDB().QueryRowContext(ctx, dashboardGA4ConnectionSQ, pid).Scan(&ga4ID, &ga4UpdatedAt, &propertyID, &displayName, &ga4Status)
	switch {
	case isUndefinedTable(err):
		return dashboard.SearchConnections{}, dashboard.CardStatusNotConfigured, nil
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return dashboard.SearchConnections{}, "", mapDashboardSQError(err, "read ga4 connection")
	default:
		out.GA4PropertyID = nullStringPtr(propertyID)
		out.GA4PropertyDisplayName = nullStringPtr(displayName)
		out.GA4Connected = dashboard.SearchConnectionActive(ga4Status, propertyID.Valid)
		out.GA4Version = ga4ID + "@" + ga4UpdatedAt
	}
	return out, dashboard.CardStatusOK, nil
}
