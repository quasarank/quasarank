package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

type sqliteRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ListAudits lists project audits ordered newest-first with aggregated issue counts.
func (r *AuditRepository) ListAudits(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]domain.AuditListItem, int, error) {
	if limit == 0 {
		limit = defaultListAuditsLimit
	}
	if limit < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be >= 0", domain.ErrValidation)
	}
	if limit > maxListAuditsLimit {
		limit = maxListAuditsLimit
	}
	if offset < 0 {
		return nil, 0, fmt.Errorf("%w: offset must be >= 0", domain.ErrValidation)
	}

	projIDStr := projectID.String()

	var total int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM audits WHERE project_id = ?`, projIDStr).Scan(&total); err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}

	rows, err := r.db.ReadDB().QueryContext(ctx, `
		WITH page_audits AS (
			SELECT
				id, project_id, job_id, start_url, status, current_phase,
				pages_crawled, pages_total,
				lighthouse_total, lighthouse_completed, lighthouse_failed,
				error_code, started_at, completed_at
			FROM audits
			WHERE project_id = ?
			ORDER BY started_at DESC, id DESC
			LIMIT ? OFFSET ?
		),
		issue_counts AS (
			SELECT
				audit_id,
				COUNT(*) AS issue_count,
				COUNT(*) FILTER (WHERE severity = 'critical') AS critical_count,
				COUNT(*) FILTER (WHERE severity = 'warning')  AS warning_count,
				COUNT(*) FILTER (WHERE severity = 'info')     AS info_count
			FROM audit_issues
			WHERE audit_id IN (SELECT id FROM page_audits)
			GROUP BY audit_id
		)
		SELECT
			a.id, a.project_id, a.job_id, a.start_url, a.status, a.current_phase,
			a.pages_crawled, a.pages_total,
			a.lighthouse_total, a.lighthouse_completed, a.lighthouse_failed,
			COALESCE(ic.issue_count, 0),
			COALESCE(ic.critical_count, 0),
			COALESCE(ic.warning_count, 0),
			COALESCE(ic.info_count, 0),
			a.error_code, a.started_at, a.completed_at
		FROM page_audits a
		LEFT JOIN issue_counts ic ON ic.audit_id = a.id
		ORDER BY a.started_at DESC, a.id DESC
	`, projIDStr, limit, offset)
	if err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}
	defer rows.Close()

	items := make([]domain.AuditListItem, 0)
	for rows.Next() {
		var (
			item         domain.AuditListItem
			idStr        string
			rowProjIDStr string
			jobIDRaw     sql.NullString
			status       string
			phase        string
			errCode      sql.NullString
			startedStr   string
			completedRaw sql.NullString
		)
		if scanErr := rows.Scan(
			&idStr, &rowProjIDStr, &jobIDRaw, &item.StartURL, &status, &phase,
			&item.PagesCrawled, &item.PagesTotal,
			&item.LighthouseTotal, &item.LighthouseCompleted, &item.LighthouseFailed,
			&item.IssueCount, &item.CriticalCount, &item.WarningCount, &item.InfoCount,
			&errCode, &startedStr, &completedRaw,
		); scanErr != nil {
			return nil, 0, mapAuditSQLiteError(scanErr)
		}
		id, parseErr := uuid.Parse(idStr)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("%w: parse audit id %q: %v", domain.ErrDatabase, idStr, parseErr)
		}
		projID, parseErr := uuid.Parse(rowProjIDStr)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("%w: parse audit project_id %q: %v", domain.ErrDatabase, rowProjIDStr, parseErr)
		}
		jobID, parseErr := parseNullUUIDSQLite(jobIDRaw, "job_id")
		if parseErr != nil {
			return nil, 0, parseErr
		}
		startedAt, parseErr := ParseTime(startedStr)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("%w: parse audit started_at: %v", domain.ErrDatabase, parseErr)
		}
		completedAt, parseErr := ParseNullTime(completedRaw)
		if parseErr != nil {
			return nil, 0, fmt.Errorf("%w: parse audit completed_at: %v", domain.ErrDatabase, parseErr)
		}
		item.ID = id
		item.ProjectID = projID
		item.JobID = jobID
		item.Status = domain.AuditStatus(status)
		item.CurrentPhase = domain.AuditPhase(phase)
		if errCode.Valid {
			ec := domain.AuditErrorCode(errCode.String)
			item.ErrorCode = &ec
		}
		item.StartedAt = startedAt
		item.CompletedAt = completedAt
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}
	return items, total, nil
}

// GetSummary returns aggregated audit statistics, issue groups, fetch class breakdown,
// predominant canonical host, and Lighthouse summary rows.
func (r *AuditRepository) GetSummary(ctx context.Context, projectID, auditID uuid.UUID) (domain.AuditSummary, error) {
	audit, err := r.GetAudit(ctx, projectID, auditID)
	if err != nil {
		return domain.AuditSummary{}, err
	}

	auditIDStr := auditID.String()

	groupRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT issue_type, severity, COUNT(*) AS cnt
		FROM audit_issues
		WHERE audit_id = ?
		GROUP BY issue_type, severity
		ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END,
			cnt DESC,
			issue_type ASC
	`, auditIDStr)
	if err != nil {
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}
	issueGroups := make([]domain.IssueGroupCount, 0)
	totalIssues := 0
	for groupRows.Next() {
		var g domain.IssueGroupCount
		var sev string
		if scanErr := groupRows.Scan(&g.IssueType, &sev, &g.Count); scanErr != nil {
			_ = groupRows.Close()
			return domain.AuditSummary{}, mapAuditSQLiteError(scanErr)
		}
		g.Severity = domain.IssueSeverity(sev)
		totalIssues += g.Count
		issueGroups = append(issueGroups, g)
	}
	if err := groupRows.Err(); err != nil {
		_ = groupRows.Close()
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}
	if err := groupRows.Close(); err != nil {
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}

	fcRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT fetch_class, COUNT(*), COUNT(response_time_ms), COALESCE(SUM(response_time_ms), 0)
		FROM audit_pages
		WHERE audit_id = ?
		GROUP BY fetch_class
	`, auditIDStr)
	if err != nil {
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}
	var fc domain.FetchClassCounts
	pageCount := 0
	measuredCount := 0
	var totalResponseMs int64
	for fcRows.Next() {
		var cls string
		var cnt int
		var respCount int
		var respSum int64
		if scanErr := fcRows.Scan(&cls, &cnt, &respCount, &respSum); scanErr != nil {
			_ = fcRows.Close()
			return domain.AuditSummary{}, mapAuditSQLiteError(scanErr)
		}
		pageCount += cnt
		measuredCount += respCount
		totalResponseMs += respSum
		switch domain.FetchClass(cls) {
		case domain.FetchClassOK:
			fc.OK += cnt
		case domain.FetchClassBlocked:
			fc.Blocked += cnt
		case domain.FetchClassRateLimited:
			fc.RateLimited += cnt
		case domain.FetchClassError:
			fc.Error += cnt
		}
	}
	if err := fcRows.Err(); err != nil {
		_ = fcRows.Close()
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}
	if err := fcRows.Close(); err != nil {
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}

	avgResponseMs := 0
	if measuredCount > 0 {
		avgResponseMs = int(math.Round(float64(totalResponseMs) / float64(measuredCount)))
	}

	okURLRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT url
		FROM audit_pages
		WHERE audit_id = ?
		  AND status_code >= 200
		  AND status_code < 300
		ORDER BY id ASC
		LIMIT ?
	`, auditIDStr, summaryHostSampleSize)
	if err != nil {
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}
	okURLs := make([]string, 0)
	for okURLRows.Next() {
		var u string
		if scanErr := okURLRows.Scan(&u); scanErr != nil {
			_ = okURLRows.Close()
			return domain.AuditSummary{}, mapAuditSQLiteError(scanErr)
		}
		okURLs = append(okURLs, u)
	}
	if err := okURLRows.Err(); err != nil {
		_ = okURLRows.Close()
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}
	if err := okURLRows.Close(); err != nil {
		return domain.AuditSummary{}, mapAuditSQLiteError(err)
	}

	lighthouse, err := r.queryLighthouseRows(ctx, auditID, domain.LighthouseFilter{})
	if err != nil {
		return domain.AuditSummary{}, err
	}

	return domain.AuditSummary{
		Audit:             audit,
		PageCount:         pageCount,
		IssueCount:        totalIssues,
		IssueGroups:       issueGroups,
		FetchClassCounts:  fc,
		AverageResponseMs: avgResponseMs,
		CanonicalHost:     predominantHostSQLite(okURLs, audit.StartURL),
		Lighthouse:        lighthouse,
	}, nil
}

// ListPages queries crawled audit_pages with server-side filters, whitelist-validated ORDER BY,
// pagination, and computed missingTitle.
func (r *AuditRepository) ListPages(ctx context.Context, projectID, auditID uuid.UUID, filter domain.PageFilter) ([]domain.AuditPageRow, int, error) {
	if err := r.requireAuditOwnership(ctx, projectID, auditID); err != nil {
		return nil, 0, err
	}

	page := filter.Page
	if page == 0 {
		page = 1
	}
	if page < 1 {
		return nil, 0, fmt.Errorf("%w: page must be >= 1", domain.ErrValidation)
	}
	pageSize := filter.PageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if pageSize < 1 {
		return nil, 0, fmt.Errorf("%w: pageSize must be >= 1", domain.ErrValidation)
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	orderBy, err := buildPagesOrderByClauseSQLite(filter.Sort, filter.Order)
	if err != nil {
		return nil, 0, err
	}

	conditions := []string{"p.audit_id = ?"}
	args := []any{auditID.String()}

	if q := strings.TrimSpace(domain.SanitizeNUL(filter.Query)); q != "" {
		pattern := "%" + escapeLikeSQLite(strings.ToLower(q)) + "%"
		conditions = append(conditions,
			`(LOWER(p.url) LIKE ? ESCAPE '\' OR LOWER(COALESCE(p.title, '')) LIKE ? ESCAPE '\' OR LOWER(COALESCE(p.meta_description, '')) LIKE ? ESCAPE '\')`,
		)
		args = append(args, pattern, pattern, pattern)
	}
	if uc := strings.TrimSpace(domain.SanitizeNUL(filter.URLContains)); uc != "" {
		pattern := "%" + escapeLikeSQLite(strings.ToLower(uc)) + "%"
		conditions = append(conditions, `LOWER(p.url) LIKE ? ESCAPE '\'`)
		args = append(args, pattern)
	}
	if filter.StatusCode != nil {
		conditions = append(conditions, `p.status_code = ?`)
		args = append(args, *filter.StatusCode)
	}

	switch strings.ToLower(strings.TrimSpace(filter.Status)) {
	case "", "all":
	case "ok":
		conditions = append(conditions, `p.status_code >= 200 AND p.status_code < 300`)
	case "redirect":
		conditions = append(conditions, `p.status_code >= 300 AND p.status_code < 400`)
	case "error":
		conditions = append(conditions, `p.status_code >= 400`)
	case "missing":
		conditions = append(conditions, `p.status_code IS NULL`)
	default:
		return nil, 0, fmt.Errorf("%w: invalid status filter %q", domain.ErrValidation, filter.Status)
	}

	switch strings.ToLower(strings.TrimSpace(filter.FetchClass)) {
	case "", "all":
	case string(domain.FetchClassOK), string(domain.FetchClassBlocked), string(domain.FetchClassRateLimited), string(domain.FetchClassError):
		conditions = append(conditions, `p.fetch_class = ?`)
		args = append(args, strings.ToLower(strings.TrimSpace(filter.FetchClass)))
	default:
		return nil, 0, fmt.Errorf("%w: invalid fetchClass filter %q", domain.ErrValidation, filter.FetchClass)
	}

	if filter.MinWords != nil {
		conditions = append(conditions, `p.word_count >= ?`)
		args = append(args, *filter.MinWords)
	}
	if filter.MaxWords != nil {
		conditions = append(conditions, `p.word_count <= ?`)
		args = append(args, *filter.MaxWords)
	}
	if filter.MinResponseMs != nil {
		conditions = append(conditions, `p.response_time_ms >= ?`)
		args = append(args, *filter.MinResponseMs)
	}
	if filter.MaxResponseMs != nil {
		conditions = append(conditions, `p.response_time_ms <= ?`)
		args = append(args, *filter.MaxResponseMs)
	}

	switch strings.ToLower(strings.TrimSpace(filter.MissingAlt)) {
	case "", "all":
	case "yes":
		conditions = append(conditions, `p.images_missing_alt > 0`)
	case "no":
		conditions = append(conditions, `p.images_missing_alt <= 0`)
	default:
		return nil, 0, fmt.Errorf("%w: invalid missingAlt filter %q", domain.ErrValidation, filter.MissingAlt)
	}

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	var total int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_pages p `+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}

	listArgs := make([]any, len(args), len(args)+2)
	copy(listArgs, args)
	offset := (page - 1) * pageSize
	listArgs = append(listArgs, pageSize, offset)

	listSQL := fmt.Sprintf(`
		SELECT
			p.id, p.url, p.status_code, p.redirect_url,
			p.title, p.meta_description, p.h1_count, p.word_count,
			p.images_total, p.images_missing_alt, p.fetch_class,
			p.response_time_ms, p.is_indexable, p.crawl_depth,
			p.in_sitemap, p.internal_link_count,
			EXISTS (
				SELECT 1 FROM audit_issues ai
				WHERE ai.page_id = p.id
				  AND ai.issue_type = 'missing-title'
			) AS missing_title
		FROM audit_pages p
		%s
		ORDER BY %s
		LIMIT ? OFFSET ?
	`, whereClause, orderBy)

	rows, err := r.db.ReadDB().QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}
	defer rows.Close()

	out := make([]domain.AuditPageRow, 0)
	for rows.Next() {
		var (
			row            domain.AuditPageRow
			statusCode     sql.NullInt64
			redirectURL    sql.NullString
			title          sql.NullString
			metaDesc       sql.NullString
			fetchClass     string
			responseTimeMs sql.NullInt64
			isIndexableInt int
			crawlDepth     sql.NullInt64
			inSitemapInt   int
			missingTitle   int
		)
		if scanErr := rows.Scan(
			&row.ID, &row.URL, &statusCode, &redirectURL,
			&title, &metaDesc, &row.H1Count, &row.WordCount,
			&row.ImagesTotal, &row.ImagesMissingAlt, &fetchClass,
			&responseTimeMs, &isIndexableInt, &crawlDepth,
			&inSitemapInt, &row.InternalLinkCount, &missingTitle,
		); scanErr != nil {
			return nil, 0, mapAuditSQLiteError(scanErr)
		}
		row.StatusCode = nullIntPtr(statusCode)
		row.RedirectURL = nullStringPtr(redirectURL)
		row.Title = nullStringPtr(title)
		row.MetaDescription = nullStringPtr(metaDesc)
		row.FetchClass = domain.FetchClass(fetchClass)
		row.ResponseTimeMs = nullIntPtr(responseTimeMs)
		row.IsIndexable = isIndexableInt != 0
		row.CrawlDepth = nullIntPtr(crawlDepth)
		row.InSitemap = inSitemapInt != 0
		row.MissingTitle = missingTitle != 0
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}
	return out, total, nil
}

// GetPageByID loads all 32 audit_pages columns, associated issues, and Lighthouse rows for one page.
func (r *AuditRepository) GetPageByID(ctx context.Context, projectID, auditID uuid.UUID, pageID string) (domain.AuditPage, []domain.AuditIssue, []domain.AuditLighthouseResult, error) {
	page, err := scanAuditPageSQLite(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+auditPageSelectColsSQLite+`
		FROM audit_pages p
		INNER JOIN audits a ON a.id = p.audit_id
		WHERE p.id = ? AND p.audit_id = ? AND a.project_id = ?
	`, domain.SanitizeNUL(pageID), auditID.String(), projectID.String()))
	if err != nil {
		return domain.AuditPage{}, nil, nil, err
	}

	issueRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT id, audit_id, page_id, page_url, issue_type, severity, details_json
		FROM audit_issues
		WHERE audit_id = ? AND page_id = ?
		ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END,
			issue_type ASC,
			id ASC
	`, auditID.String(), page.ID)
	if err != nil {
		return domain.AuditPage{}, nil, nil, mapAuditSQLiteError(err)
	}
	issues := make([]domain.AuditIssue, 0)
	for issueRows.Next() {
		iss, scanErr := scanAuditIssueSQLite(issueRows)
		if scanErr != nil {
			_ = issueRows.Close()
			return domain.AuditPage{}, nil, nil, scanErr
		}
		issues = append(issues, iss)
	}
	if err := issueRows.Err(); err != nil {
		_ = issueRows.Close()
		return domain.AuditPage{}, nil, nil, mapAuditSQLiteError(err)
	}
	if err := issueRows.Close(); err != nil {
		return domain.AuditPage{}, nil, nil, mapAuditSQLiteError(err)
	}

	lighthouse, err := r.queryLighthouseRows(ctx, auditID, domain.LighthouseFilter{PageID: page.ID})
	if err != nil {
		return domain.AuditPage{}, nil, nil, err
	}

	return page, issues, lighthouse, nil
}

// QueryLivePageLinks reads bounded inlinks and outlinks directly from transient audit_page_links
// while an audit is still running or before temp-table purge.
func (r *AuditRepository) QueryLivePageLinks(ctx context.Context, auditID uuid.UUID, pageID, pageURL string, limit int) (inlinks []string, outlinks []string, hasRows bool, err error) {
	if limit <= 0 {
		limit = defaultLiveLinksLimit
	}
	inlinks = make([]string, 0)
	outlinks = make([]string, 0)

	auditIDStr := auditID.String()

	var hasRowsInt int
	if err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM audit_page_links WHERE audit_id = ?)
	`, auditIDStr).Scan(&hasRowsInt); err != nil {
		return nil, nil, false, mapAuditSQLiteError(err)
	}
	if hasRowsInt == 0 {
		return inlinks, outlinks, false, nil
	}

	var targetsRaw string
	qErr := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT targets_json
		FROM audit_page_links
		WHERE audit_id = ? AND page_id = ?
	`, auditIDStr, domain.SanitizeNUL(pageID)).Scan(&targetsRaw)
	if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
		return nil, nil, false, mapAuditSQLiteError(qErr)
	}
	if len(targetsRaw) > 0 {
		var parsed []string
		if unmarshalErr := json.Unmarshal([]byte(targetsRaw), &parsed); unmarshalErr != nil {
			return nil, nil, false, fmt.Errorf("%w: unmarshal live outlinks: %v", domain.ErrDatabase, unmarshalErr)
		}
		if len(parsed) > limit {
			parsed = parsed[:limit]
		}
		if parsed != nil {
			outlinks = parsed
		}
	}

	cleanURL := domain.SanitizeNUL(pageURL)
	if cleanURL != "" {
		rows, qErr := r.db.ReadDB().QueryContext(ctx, `
			SELECT url
			FROM audit_page_links
			WHERE audit_id = ?
			  AND url <> ?
			  AND EXISTS (
				  SELECT 1 FROM json_each(audit_page_links.targets_json) WHERE value = ?
			  )
			ORDER BY url ASC
			LIMIT ?
		`, auditIDStr, cleanURL, cleanURL, limit)
		if qErr != nil {
			return nil, nil, false, mapAuditSQLiteError(qErr)
		}
		defer rows.Close()
		for rows.Next() {
			var src string
			if scanErr := rows.Scan(&src); scanErr != nil {
				return nil, nil, false, mapAuditSQLiteError(scanErr)
			}
			inlinks = append(inlinks, src)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, false, mapAuditSQLiteError(err)
		}
	}

	return inlinks, outlinks, true, nil
}

// ListIssues queries audit_issues sorted by severity rank (critical < warning < info),
// issue_type ASC, page_url ASC, id ASC.
func (r *AuditRepository) ListIssues(ctx context.Context, projectID, auditID uuid.UUID, filter domain.IssueFilter) ([]domain.AuditIssue, int, error) {
	if err := r.requireAuditOwnership(ctx, projectID, auditID); err != nil {
		return nil, 0, err
	}

	page := filter.Page
	if page == 0 {
		page = 1
	}
	if page < 1 {
		return nil, 0, fmt.Errorf("%w: page must be >= 1", domain.ErrValidation)
	}
	pageSize := filter.PageSize
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	if pageSize < 1 {
		return nil, 0, fmt.Errorf("%w: pageSize must be >= 1", domain.ErrValidation)
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	conditions := []string{"audit_id = ?"}
	args := []any{auditID.String()}

	if it := strings.TrimSpace(domain.SanitizeNUL(filter.IssueType)); it != "" {
		conditions = append(conditions, "issue_type = ?")
		args = append(args, it)
	}
	if filter.Severity != "" {
		if !filter.Severity.IsValid() {
			return nil, 0, fmt.Errorf("%w: invalid issue severity %q", domain.ErrValidation, filter.Severity)
		}
		conditions = append(conditions, "severity = ?")
		args = append(args, string(filter.Severity))
	}

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	var total int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_issues `+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}

	listArgs := make([]any, len(args), len(args)+2)
	copy(listArgs, args)
	offset := (page - 1) * pageSize
	listArgs = append(listArgs, pageSize, offset)

	listSQL := fmt.Sprintf(`
		SELECT id, audit_id, page_id, page_url, issue_type, severity, details_json
		FROM audit_issues
		%s
		ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END,
			issue_type ASC,
			page_url ASC,
			id ASC
		LIMIT ? OFFSET ?
	`, whereClause)

	rows, err := r.db.ReadDB().QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}
	defer rows.Close()

	out := make([]domain.AuditIssue, 0)
	for rows.Next() {
		iss, scanErr := scanAuditIssueSQLite(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, iss)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAuditSQLiteError(err)
	}
	return out, total, nil
}

// GetLighthouse queries audit_lighthouse_results scoped to projectID and auditID.
func (r *AuditRepository) GetLighthouse(ctx context.Context, projectID, auditID uuid.UUID, filter domain.LighthouseFilter) ([]domain.AuditLighthouseResult, error) {
	if err := r.requireAuditOwnership(ctx, projectID, auditID); err != nil {
		return nil, err
	}
	return r.queryLighthouseRows(ctx, auditID, filter)
}

// --- Internal query and scan helpers ---

func (r *AuditRepository) requireAuditExists(ctx context.Context, auditID uuid.UUID) error {
	var exists int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM audits WHERE id = ?)`, auditID.String()).Scan(&exists); err != nil {
		return mapAuditSQLiteError(err)
	}
	if exists == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *AuditRepository) requireAuditOwnership(ctx context.Context, projectID, auditID uuid.UUID) error {
	var exists int
	if err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM audits WHERE id = ? AND project_id = ?
		)
	`, auditID.String(), projectID.String()).Scan(&exists); err != nil {
		return mapAuditSQLiteError(err)
	}
	if exists == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func queryFrontierStatsSQLite(ctx context.Context, q sqliteRowQuerier, auditID uuid.UUID) (domain.FrontierStats, error) {
	var stats domain.FrontierStats
	err := q.QueryRowContext(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE state = 'crawled') AS attempted,
			COUNT(*) FILTER (WHERE state = 'pending') AS pending,
			COUNT(*) FILTER (WHERE state = 'leased')  AS leased,
			COUNT(*) AS seen
		FROM audit_frontier
		WHERE audit_id = ?
	`, auditID.String()).Scan(&stats.Attempted, &stats.Pending, &stats.Leased, &stats.Seen)
	if err != nil {
		return domain.FrontierStats{}, mapAuditSQLiteError(err)
	}
	return stats, nil
}

func (r *AuditRepository) queryLighthouseRows(ctx context.Context, auditID uuid.UUID, filter domain.LighthouseFilter) ([]domain.AuditLighthouseResult, error) {
	conditions := []string{"lr.audit_id = ?"}
	args := []any{auditID.String()}

	if pid := strings.TrimSpace(domain.SanitizeNUL(filter.PageID)); pid != "" {
		conditions = append(conditions, "lr.page_id = ?")
		args = append(args, pid)
	}
	if strat := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(filter.Strategy))); strat != "" {
		if strat != "mobile" && strat != "desktop" {
			return nil, fmt.Errorf("%w: invalid lighthouse strategy %q", domain.ErrValidation, filter.Strategy)
		}
		conditions = append(conditions, "lr.strategy = ?")
		args = append(args, strat)
	}

	query := fmt.Sprintf(`
		SELECT `+lighthouseSelectColsSQLite+`
		FROM audit_lighthouse_results lr
		LEFT JOIN audit_pages p ON p.id = lr.page_id
		WHERE %s
		ORDER BY COALESCE(p.url, '') ASC, lr.strategy ASC, lr.id ASC
	`, strings.Join(conditions, " AND "))

	rows, err := r.db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	defer rows.Close()

	out := make([]domain.AuditLighthouseResult, 0)
	for rows.Next() {
		res, scanErr := scanLighthouseResultSQLite(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, res)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	return out, nil
}

func scanAuditSQLite(row rowScanner) (domain.Audit, error) {
	var (
		a            domain.Audit
		idStr        string
		projIDStr    string
		jobIDRaw     sql.NullString
		status       string
		cfgRaw       string
		robotsTxt    sql.NullString
		throttleRaw  sql.NullString
		phase        string
		errCode      sql.NullString
		errDetail    sql.NullString
		failedPhase  sql.NullString
		startedStr   string
		completedRaw sql.NullString
	)

	if err := row.Scan(
		&idStr, &projIDStr, &jobIDRaw, &a.StartURL, &status, &cfgRaw,
		&robotsTxt, &throttleRaw, &a.PagesCrawled, &a.PagesTotal,
		&a.LighthouseTotal, &a.LighthouseCompleted, &a.LighthouseFailed,
		&phase, &errCode, &errDetail, &failedPhase,
		&startedStr, &completedRaw,
	); err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("%w: parse audit id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("%w: parse audit project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	jobID, err := parseNullUUIDSQLite(jobIDRaw, "job_id")
	if err != nil {
		return domain.Audit{}, err
	}
	startedAt, err := ParseTime(startedStr)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("%w: parse audit started_at: %v", domain.ErrDatabase, err)
	}
	completedAt, err := ParseNullTime(completedRaw)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("%w: parse audit completed_at: %v", domain.ErrDatabase, err)
	}

	a.ID = id
	a.ProjectID = projID
	a.JobID = jobID
	a.Status = domain.AuditStatus(status)
	a.RobotsTxt = nullStringPtr(robotsTxt)
	a.CurrentPhase = domain.AuditPhase(phase)
	if errCode.Valid {
		ec := domain.AuditErrorCode(errCode.String)
		a.ErrorCode = &ec
	}
	a.ErrorDetail = nullStringPtr(errDetail)
	a.FailedPhase = nullStringPtr(failedPhase)
	a.StartedAt = startedAt
	a.CompletedAt = completedAt

	if len(cfgRaw) > 0 {
		if err := json.Unmarshal([]byte(cfgRaw), &a.Config); err != nil {
			return domain.Audit{}, fmt.Errorf("%w: unmarshal audit config_json: %v", domain.ErrDatabase, err)
		}
	}
	if throttleRaw.Valid {
		trimmed := bytes.TrimSpace([]byte(throttleRaw.String))
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var ts domain.CrawlThrottleState
			if err := json.Unmarshal(trimmed, &ts); err != nil {
				return domain.Audit{}, fmt.Errorf("%w: unmarshal audit throttle_state_json: %v", domain.ErrDatabase, err)
			}
			a.ThrottleState = &ts
		}
	}

	return a, nil
}

func scanAuditPageSQLite(row rowScanner) (domain.AuditPage, error) {
	var (
		p                              domain.AuditPage
		auditIDStr                     string
		statusCode, crawlDepth, respMs sql.NullInt64
		redirectURL, title, metaDesc   sql.NullString
		canonicalURL, robotsMeta       sql.NullString
		ogTitle, ogDesc, ogImage       sql.NullString
		hasStructInt, isIndexableInt   int
		xRobotsTag, headerCanon        sql.NullString
		inSitemapInt                   int
		contentHash                    sql.NullString
		fetchClass                     string
	)
	if err := row.Scan(
		&p.ID, &auditIDStr, &p.URL,
		&statusCode, &redirectURL,
		&title, &metaDesc, &canonicalURL, &robotsMeta,
		&ogTitle, &ogDesc, &ogImage,
		&p.H1Count, &p.H2Count, &p.H3Count, &p.H4Count, &p.H5Count, &p.H6Count,
		&p.WordCount,
		&p.ImagesTotal, &p.ImagesMissingAlt,
		&p.InternalLinkCount, &p.ExternalLinkCount,
		&hasStructInt, &isIndexableInt, &xRobotsTag, &headerCanon,
		&crawlDepth, &inSitemapInt, &contentHash, &fetchClass,
		&respMs,
	); err != nil {
		return domain.AuditPage{}, mapAuditSQLiteError(err)
	}
	auditID, err := uuid.Parse(auditIDStr)
	if err != nil {
		return domain.AuditPage{}, fmt.Errorf("%w: parse audit_page audit_id %q: %v", domain.ErrDatabase, auditIDStr, err)
	}
	p.AuditID = auditID
	p.StatusCode = nullIntPtr(statusCode)
	p.RedirectURL = nullStringPtr(redirectURL)
	p.Title = nullStringPtr(title)
	p.MetaDescription = nullStringPtr(metaDesc)
	p.CanonicalURL = nullStringPtr(canonicalURL)
	p.RobotsMeta = nullStringPtr(robotsMeta)
	p.OGTitle = nullStringPtr(ogTitle)
	p.OGDescription = nullStringPtr(ogDesc)
	p.OGImage = nullStringPtr(ogImage)
	p.HasStructuredData = hasStructInt != 0
	p.IsIndexable = isIndexableInt != 0
	p.XRobotsTag = nullStringPtr(xRobotsTag)
	p.HeaderCanonicalURL = nullStringPtr(headerCanon)
	p.CrawlDepth = nullIntPtr(crawlDepth)
	p.InSitemap = inSitemapInt != 0
	p.ContentHash = nullStringPtr(contentHash)
	p.FetchClass = domain.FetchClass(fetchClass)
	p.ResponseTimeMs = nullIntPtr(respMs)
	return p, nil
}

func scanAuditIssueSQLite(row rowScanner) (domain.AuditIssue, error) {
	var (
		iss        domain.AuditIssue
		auditIDStr string
		pageIDRaw  sql.NullString
		sev        string
		detailsRaw sql.NullString
	)
	if err := row.Scan(
		&iss.ID, &auditIDStr, &pageIDRaw, &iss.PageURL,
		&iss.IssueType, &sev, &detailsRaw,
	); err != nil {
		return domain.AuditIssue{}, mapAuditSQLiteError(err)
	}
	auditID, err := uuid.Parse(auditIDStr)
	if err != nil {
		return domain.AuditIssue{}, fmt.Errorf("%w: parse audit_issue audit_id %q: %v", domain.ErrDatabase, auditIDStr, err)
	}
	iss.AuditID = auditID
	iss.PageID = nullStringPtr(pageIDRaw)
	iss.Severity = domain.IssueSeverity(sev)
	if detailsRaw.Valid && len(detailsRaw.String) > 0 {
		iss.DetailsJSON = cloneRawJSONSQLite([]byte(detailsRaw.String))
	}
	return iss, nil
}

func scanLighthouseResultSQLite(row rowScanner) (domain.AuditLighthouseResult, error) {
	var (
		res                               domain.AuditLighthouseResult
		auditIDStr                        string
		perf, a11y, bp, seo, payloadBytes sql.NullInt64
		lcp, cls, inp, ttfb               sql.NullFloat64
		errMsg, cacheKey                  sql.NullString
	)
	if err := row.Scan(
		&res.ID, &auditIDStr, &res.PageID, &res.PageURL,
		&res.Strategy,
		&perf, &a11y, &bp, &seo,
		&lcp, &cls, &inp, &ttfb,
		&errMsg, &cacheKey, &payloadBytes,
	); err != nil {
		return domain.AuditLighthouseResult{}, mapAuditSQLiteError(err)
	}
	auditID, err := uuid.Parse(auditIDStr)
	if err != nil {
		return domain.AuditLighthouseResult{}, fmt.Errorf("%w: parse lighthouse audit_id %q: %v", domain.ErrDatabase, auditIDStr, err)
	}
	res.AuditID = auditID
	res.PerformanceScore = nullIntPtr(perf)
	res.AccessibilityScore = nullIntPtr(a11y)
	res.BestPracticesScore = nullIntPtr(bp)
	res.SEOScore = nullIntPtr(seo)
	res.LCPMs = nullFloat64Ptr(lcp)
	res.CLS = nullFloat64Ptr(cls)
	res.INPMs = nullFloat64Ptr(inp)
	res.TTFBMs = nullFloat64Ptr(ttfb)
	res.ErrorMessage = nullStringPtr(errMsg)
	res.CacheKey = nullStringPtr(cacheKey)
	res.PayloadSizeBytes = nullIntPtr(payloadBytes)
	return res, nil
}

func scanStoredCrawlerCredentialSQLite(row rowScanner) (domain.StoredCrawlerCredential, error) {
	var (
		c          domain.StoredCrawlerCredential
		idStr      string
		projIDStr  string
		secretEnc  sql.NullString
		expiresRaw sql.NullString
		createdStr string
		updatedStr string
	)
	if err := row.Scan(
		&idStr, &projIDStr, &c.Host, &c.Provider, &secretEnc,
		&expiresRaw, &createdStr, &updatedStr,
	); err != nil {
		return domain.StoredCrawlerCredential{}, mapAuditSQLiteError(err)
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: parse crawler credential id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: parse crawler credential project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	expiresAt, err := ParseNullTime(expiresRaw)
	if err != nil {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: parse crawler credential expires_at: %v", domain.ErrDatabase, err)
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: parse crawler credential created_at: %v", domain.ErrDatabase, err)
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: parse crawler credential updated_at: %v", domain.ErrDatabase, err)
	}
	c.ID = id
	c.ProjectID = projID
	c.SecretPayloadEnc = nullStringPtr(secretEnc)
	c.ExpiresAt = expiresAt
	c.CreatedAt = createdAt
	c.UpdatedAt = updatedAt
	return c, nil
}

func buildPagesOrderByClauseSQLite(sortCol, orderDir string) (string, error) {
	dir := "ASC"
	switch strings.ToLower(strings.TrimSpace(orderDir)) {
	case "", "asc":
		dir = "ASC"
	case "desc":
		dir = "DESC"
	default:
		return "", fmt.Errorf("%w: invalid sort order %q", domain.ErrValidation, orderDir)
	}

	switch strings.TrimSpace(sortCol) {
	case "", "url":
		return fmt.Sprintf("p.url %s, p.id ASC", dir), nil
	case "statusCode", "status_code":
		return fmt.Sprintf("(p.status_code IS NULL) ASC, p.status_code %s, p.id ASC", dir), nil
	case "title":
		return fmt.Sprintf("(COALESCE(p.title, '') = '') ASC, p.title %s, p.id ASC", dir), nil
	case "h1Count", "h1_count":
		return fmt.Sprintf("p.h1_count %s, p.id ASC", dir), nil
	case "wordCount", "word_count":
		return fmt.Sprintf("p.word_count %s, p.id ASC", dir), nil
	case "images":
		return fmt.Sprintf("p.images_missing_alt %s, p.images_total %s, p.id ASC", dir, dir), nil
	case "images_total":
		return fmt.Sprintf("p.images_total %s, p.id ASC", dir), nil
	case "responseTimeMs", "response_time_ms":
		return fmt.Sprintf("(p.response_time_ms IS NULL) ASC, p.response_time_ms %s, p.id ASC", dir), nil
	default:
		return "", fmt.Errorf("%w: invalid sort column %q", domain.ErrValidation, sortCol)
	}
}

func predominantHostSQLite(okURLs []string, startURL string) string {
	counts := make(map[string]int)
	for _, raw := range okURLs {
		host := hostnameOfSQLite(raw)
		if host != "" {
			counts[host]++
		}
	}
	best := hostnameOfSQLite(startURL)
	bestCount := 0
	for host, cnt := range counts {
		if cnt > bestCount || (cnt == bestCount && bestCount > 0 && host < best) {
			best = host
			bestCount = cnt
		}
	}
	return best
}

func hostnameOfSQLite(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw
	}
	return strings.ToLower(u.Hostname())
}

func escapeLikeSQLite(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(v)
}
