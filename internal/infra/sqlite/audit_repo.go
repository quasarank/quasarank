package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	auditJobType            = "site_audit"
	auditDefaultJobRetries  = 3
	sqliteFrontierBatchSize = 200
	summaryHostSampleSize   = 1000
	defaultListAuditsLimit  = 20
	maxListAuditsLimit      = 200
	defaultPageSize         = 100
	maxPageSize             = 2000
	defaultLiveLinksLimit   = 50
)

const auditSelectColsSQLite = `
	id, project_id, job_id, start_url, status, config_json,
	robots_txt, throttle_state_json, pages_crawled, pages_total,
	lighthouse_total, lighthouse_completed, lighthouse_failed,
	current_phase, error_code, error_detail, failed_phase,
	started_at, completed_at
`

const auditPageSelectColsSQLite = `
	p.id, p.audit_id, p.url,
	p.status_code, p.redirect_url,
	p.title, p.meta_description, p.canonical_url, p.robots_meta,
	p.og_title, p.og_description, p.og_image,
	p.h1_count, p.h2_count, p.h3_count, p.h4_count, p.h5_count, p.h6_count,
	p.word_count,
	p.images_total, p.images_missing_alt,
	p.internal_link_count, p.external_link_count,
	p.has_structured_data, p.is_indexable, p.x_robots_tag, p.header_canonical_url,
	p.crawl_depth, p.in_sitemap, p.content_hash, p.fetch_class,
	p.response_time_ms
`

const crawlerCredentialSelectColsSQLite = `
	id, project_id, host, provider, secret_payload_enc,
	expires_at, created_at, updated_at
`

const lighthouseSelectColsSQLite = `
	lr.id, lr.audit_id, lr.page_id, COALESCE(p.url, ''),
	lr.strategy,
	lr.performance_score, lr.accessibility_score, lr.best_practices_score, lr.seo_score,
	lr.lcp_ms, lr.cls, lr.inp_ms, lr.ttfb_ms,
	lr.error_message, lr.cache_key, lr.payload_size_bytes
`

// AuditRepository implements domain.AuditRepository over SQLite WAL using
// dual-handle read/write isolation and BEGIN IMMEDIATE transactions.
type AuditRepository struct {
	db *DB
}

var _ domain.AuditRepository = (*AuditRepository)(nil)

// NewAuditRepository constructs a SQLite-backed AuditRepository.
func NewAuditRepository(db *DB) *AuditRepository {
	return &AuditRepository{db: db}
}

// CreateAuditWithJob verifies that the target project exists and is active, then
// atomically inserts the queued jobs row and running audits row in one transaction.
func (r *AuditRepository) CreateAuditWithJob(ctx context.Context, in domain.CreateAuditRecordInput) (domain.Audit, error) {
	auditID := in.AuditID
	if auditID == uuid.Nil {
		auditID = uuid.New()
	}
	jobID := in.JobID
	if jobID == uuid.Nil {
		jobID = uuid.New()
	}

	startURL := domain.SanitizeNUL(in.StartURL)
	if strings.TrimSpace(startURL) == "" {
		return domain.Audit{}, fmt.Errorf("%w: start_url must not be empty", domain.ErrValidation)
	}

	cfgBytes, err := marshalSanitizedJSONSQLite(in.Config)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: marshal config_json: %w", err)
	}

	jobPayload, err := marshalSanitizedJSONSQLite(map[string]string{
		"audit_id":   auditID.String(),
		"project_id": in.ProjectID.String(),
	})
	if err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: marshal job payload_json: %w", err)
	}

	now := FormatTime(time.Now().UTC())

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `
		SELECT 1
		FROM projects
		WHERE id = ? AND archived_at IS NULL
	`, in.ProjectID.String()).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Audit{}, fmt.Errorf("%w: active project not found", domain.ErrNotFound)
		}
		return domain.Audit{}, mapAuditSQLiteError(err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (
			id, project_id, job_type, status, priority, payload_json, max_attempts, created_at, updated_at
		)
		VALUES (?, ?, ?, 'queued', 0, ?, ?, ?, ?)
	`, jobID.String(), in.ProjectID.String(), auditJobType, string(jobPayload), auditDefaultJobRetries, now, now); err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}

	pagesTotal := in.PagesTotal
	if pagesTotal < 0 {
		pagesTotal = 0
	}

	audit, err := scanAuditSQLite(tx.QueryRowContext(ctx, `
		INSERT INTO audits (
			id, project_id, job_id, start_url, status, config_json,
			pages_total, current_phase, started_at
		)
		VALUES (?, ?, ?, ?, 'running', ?, ?, 'start_probe', ?)
		RETURNING `+auditSelectColsSQLite,
		auditID.String(), in.ProjectID.String(), jobID.String(), startURL, string(cfgBytes), pagesTotal, now,
	))
	if err != nil {
		return domain.Audit{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}
	return audit, nil
}

// GetAudit fetches a single audit scoped to projectID.
func (r *AuditRepository) GetAudit(ctx context.Context, projectID, auditID uuid.UUID) (domain.Audit, error) {
	row := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+auditSelectColsSQLite+`
		FROM audits
		WHERE id = ? AND project_id = ?
	`, auditID.String(), projectID.String())
	return scanAuditSQLite(row)
}

// ResolveAuditProjectID looks up the owning project_id for auditID.
func (r *AuditRepository) ResolveAuditProjectID(ctx context.Context, auditID uuid.UUID) (uuid.UUID, error) {
	var projectIDStr string
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT project_id FROM audits WHERE id = ?`, auditID.String()).Scan(&projectIDStr); err != nil {
		return uuid.Nil, mapAuditSQLiteError(err)
	}
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: parse audit project_id %q: %v", domain.ErrDatabase, projectIDStr, err)
	}
	return projectID, nil
}

// UpdateProbeResult persists Phase 0 resolved start_url, updated config_json, and next phase.
func (r *AuditRepository) UpdateProbeResult(ctx context.Context, auditID uuid.UUID, startURL string, cfg domain.AuditConfig, nextPhase domain.AuditPhase) error {
	cleanStartURL := domain.SanitizeNUL(startURL)
	cfgBytes, err := marshalSanitizedJSONSQLite(cfg)
	if err != nil {
		return fmt.Errorf("audit_repo: marshal probe config_json: %w", err)
	}
	if nextPhase == "" {
		nextPhase = domain.AuditPhaseDiscovery
	}

	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE audits
		SET start_url = ?,
		    config_json = ?,
		    current_phase = CASE WHEN status = 'running' THEN ? ELSE current_phase END
		WHERE id = ?
	`, cleanStartURL, string(cfgBytes), string(nextPhase), auditID.String())
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SaveDiscoveryAndSeedFrontier stores verbatim robots.txt and bulk-seeds audit_frontier
// inside a single BEGIN IMMEDIATE transaction using 200-row parameter-bounded batches.
func (r *AuditRepository) SaveDiscoveryAndSeedFrontier(ctx context.Context, in domain.SeedFrontierInput) (int, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := in.AuditID.String()

	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM audits WHERE id = ?`, auditIDStr).Scan(&status); err != nil {
		return 0, mapAuditSQLiteError(err)
	}
	if domain.AuditStatus(status) != domain.AuditStatusRunning {
		return 0, nil
	}

	if in.StartURL != nil {
		cleanStart := domain.SanitizeNUL(*in.StartURL)
		if cleanStart != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audit_frontier (audit_id, url, depth, source, in_sitemap)
				VALUES (?, ?, 0, 'link', 0)
				ON CONFLICT (audit_id, url) DO NOTHING
			`, auditIDStr, cleanStart); err != nil {
				return 0, mapAuditSQLiteError(err)
			}
		}
	}

	dedupSitemap := make([]string, 0, len(in.SitemapURLs))
	seen := make(map[string]struct{}, len(in.SitemapURLs))
	for _, raw := range in.SitemapURLs {
		clean := domain.SanitizeNUL(raw)
		if clean == "" {
			continue
		}
		if _, exists := seen[clean]; exists {
			continue
		}
		seen[clean] = struct{}{}
		dedupSitemap = append(dedupSitemap, clean)
	}

	for offset := 0; offset < len(dedupSitemap); offset += sqliteFrontierBatchSize {
		end := offset + sqliteFrontierBatchSize
		if end > len(dedupSitemap) {
			end = len(dedupSitemap)
		}
		batch := dedupSitemap[offset:end]

		var sb strings.Builder
		sb.WriteString(`INSERT INTO audit_frontier (audit_id, url, depth, source, in_sitemap) VALUES `)
		args := make([]any, 0, len(batch)*2)
		for i, u := range batch {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("(?, ?, NULL, 'sitemap', 1)")
			args = append(args, auditIDStr, u)
		}
		sb.WriteString(` ON CONFLICT (audit_id, url) DO UPDATE SET in_sitemap = 1`)

		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return 0, mapAuditSQLiteError(err)
		}
	}

	var seededCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_frontier WHERE audit_id = ?`, auditIDStr).Scan(&seededCount); err != nil {
		return 0, mapAuditSQLiteError(err)
	}

	pagesTotal := seededCount
	if in.MaxPages > 0 && pagesTotal > in.MaxPages {
		pagesTotal = in.MaxPages
	}
	nextPhase := in.NextPhase
	if nextPhase == "" {
		nextPhase = domain.AuditPhaseCrawling
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE audits
		SET robots_txt = ?,
		    pages_total = ?,
		    current_phase = ?
		WHERE id = ? AND status = 'running'
	`, sanitizeNullableString(in.RobotsTxt), pagesTotal, string(nextPhase), auditIDStr); err != nil {
		return 0, mapAuditSQLiteError(err)
	}

	if err := tx.Commit(); err != nil {
		return 0, mapAuditSQLiteError(err)
	}
	return seededCount, nil
}

// SaveThrottleState persists serialized 429 throttle state onto audits.
func (r *AuditRepository) SaveThrottleState(ctx context.Context, auditID uuid.UUID, state domain.CrawlThrottleState) error {
	raw, err := marshalSanitizedJSONSQLite(state)
	if err != nil {
		return fmt.Errorf("audit_repo: marshal throttle_state_json: %w", err)
	}

	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE audits
		SET throttle_state_json = ?
		WHERE id = ?
	`, string(raw), auditID.String())
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// UpdatePhaseAndProgress updates phase and crawl/Lighthouse progress counters on a running audit.
func (r *AuditRepository) UpdatePhaseAndProgress(
	ctx context.Context,
	auditID uuid.UUID,
	phase domain.AuditPhase,
	pagesCrawled, pagesTotal, lhTotal, lhCompleted, lhFailed int,
) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE audits
		SET current_phase = ?,
		    pages_crawled = ?,
		    pages_total = ?,
		    lighthouse_total = ?,
		    lighthouse_completed = ?,
		    lighthouse_failed = ?
		WHERE id = ? AND status = 'running'
	`, string(phase), pagesCrawled, pagesTotal, lhTotal, lhCompleted, lhFailed, auditID.String())
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	if n == 0 {
		return r.requireAuditExists(ctx, auditID)
	}
	return nil
}

// ClaimChunk executes the 3-step idempotent frontier claim inside a BEGIN IMMEDIATE tx:
// (1) existing leased rows for (audit_id, chunk_no) -> IsRetry: true;
// (2) already-crawled rows for (audit_id, chunk_no) -> empty + IsRetry: true;
// (3) fresh claim with Sitemap budget protection and link-before-sitemap ordering.
func (r *AuditRepository) ClaimChunk(ctx context.Context, auditID uuid.UUID, chunkNo, limit, pagesLeft int) (domain.ClaimedChunk, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := auditID.String()

	// Step 1: check existing leased rows for this chunk (crash recovery).
	leasedRows, err := tx.QueryContext(ctx, `
		SELECT url, depth, in_sitemap
		FROM audit_frontier
		WHERE audit_id = ? AND state = 'leased' AND chunk_no = ?
		ORDER BY CASE source WHEN 'link' THEN 0 ELSE 1 END, seq ASC
	`, auditIDStr, chunkNo)
	if err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}
	existing := make([]domain.ClaimedURL, 0)
	for leasedRows.Next() {
		var u domain.ClaimedURL
		var depth sql.NullInt64
		var inSitemapInt int
		if scanErr := leasedRows.Scan(&u.URL, &depth, &inSitemapInt); scanErr != nil {
			_ = leasedRows.Close()
			return domain.ClaimedChunk{}, mapAuditSQLiteError(scanErr)
		}
		u.Depth = nullIntPtr(depth)
		u.InSitemap = inSitemapInt != 0
		existing = append(existing, u)
	}
	if err := leasedRows.Err(); err != nil {
		_ = leasedRows.Close()
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}
	if err := leasedRows.Close(); err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}

	if len(existing) > 0 {
		if err := tx.Commit(); err != nil {
			return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
		}
		return domain.ClaimedChunk{URLs: existing, IsRetry: true}, nil
	}

	// Step 2: check already-crawled rows for this chunk so retries never double-claim.
	var crawledCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM audit_frontier
		WHERE audit_id = ? AND chunk_no = ? AND state = 'crawled'
	`, auditIDStr, chunkNo).Scan(&crawledCount); err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}
	if crawledCount > 0 {
		if err := tx.Commit(); err != nil {
			return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
		}
		return domain.ClaimedChunk{URLs: []domain.ClaimedURL{}, IsRetry: true}, nil
	}

	if limit <= 0 || pagesLeft <= 0 {
		if err := tx.Commit(); err != nil {
			return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
		}
		return domain.ClaimedChunk{URLs: []domain.ClaimedURL{}, IsRetry: false}, nil
	}

	effectiveLimit := limit
	if pagesLeft < effectiveLimit {
		effectiveLimit = pagesLeft
	}
	pagesLeftAfterChunk := pagesLeft - effectiveLimit

	// Step 3: atomic frontier claim with Sitemap budget protection.
	freshRows, err := tx.QueryContext(ctx, `
		UPDATE audit_frontier
		SET state = 'leased', chunk_no = ?
		WHERE seq IN (
			SELECT seq
			FROM audit_frontier
			WHERE audit_id = ?
			  AND state = 'pending'
			  AND (
				  in_sitemap = 1
				  OR depth = 0
				  OR (
					  SELECT COUNT(*)
					  FROM audit_frontier
					  WHERE audit_id = ? AND state = 'pending' AND in_sitemap = 1
				  ) <= ?
			  )
			ORDER BY CASE source WHEN 'link' THEN 0 ELSE 1 END, seq ASC
			LIMIT ?
		)
		RETURNING url, depth, in_sitemap,
		          CASE source WHEN 'link' THEN 0 ELSE 1 END AS source_rank,
		          seq
	`, chunkNo, auditIDStr, auditIDStr, pagesLeftAfterChunk, effectiveLimit)
	if err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}

	type orderedClaim struct {
		item       domain.ClaimedURL
		sourceRank int
		seq        int64
	}
	ordered := make([]orderedClaim, 0)
	for freshRows.Next() {
		var row orderedClaim
		var depth sql.NullInt64
		var inSitemapInt int
		if scanErr := freshRows.Scan(&row.item.URL, &depth, &inSitemapInt, &row.sourceRank, &row.seq); scanErr != nil {
			_ = freshRows.Close()
			return domain.ClaimedChunk{}, mapAuditSQLiteError(scanErr)
		}
		row.item.Depth = nullIntPtr(depth)
		row.item.InSitemap = inSitemapInt != 0
		ordered = append(ordered, row)
	}
	if err := freshRows.Err(); err != nil {
		_ = freshRows.Close()
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}
	if err := freshRows.Close(); err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}

	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].sourceRank != ordered[j].sourceRank {
			return ordered[i].sourceRank < ordered[j].sourceRank
		}
		return ordered[i].seq < ordered[j].seq
	})

	urls := make([]domain.ClaimedURL, len(ordered))
	for i, row := range ordered {
		urls[i] = row.item
	}

	if err := tx.Commit(); err != nil {
		return domain.ClaimedChunk{}, mapAuditSQLiteError(err)
	}
	return domain.ClaimedChunk{URLs: urls, IsRetry: false}, nil
}

// RecordBatch atomically persists one crawled sub-batch: upserts audit_pages,
// inserts audit_issues (idempotently), upserts audit_page_links, marks crawled URLs
// in audit_frontier, enqueues newly discovered URLs, and returns updated FrontierStats.
func (r *AuditRepository) RecordBatch(ctx context.Context, auditID uuid.UUID, in domain.RecordBatchInput) (domain.FrontierStats, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return domain.FrontierStats{}, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := auditID.String()

	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM audits WHERE id = ?`, auditIDStr).Scan(&status); err != nil {
		return domain.FrontierStats{}, mapAuditSQLiteError(err)
	}
	if domain.AuditStatus(status) != domain.AuditStatusRunning {
		if err := tx.Commit(); err != nil {
			return domain.FrontierStats{}, mapAuditSQLiteError(err)
		}
		return domain.FrontierStats{}, nil
	}

	if len(in.Pages) > 0 {
		pageStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO audit_pages (
				id, audit_id, url,
				status_code, redirect_url,
				title, meta_description, canonical_url, robots_meta,
				og_title, og_description, og_image,
				h1_count, h2_count, h3_count, h4_count, h5_count, h6_count,
				word_count,
				images_total, images_missing_alt,
				internal_link_count, external_link_count,
				has_structured_data, is_indexable, x_robots_tag, header_canonical_url,
				crawl_depth, in_sitemap, content_hash, fetch_class,
				response_time_ms
			)
			VALUES (
				?, ?, ?,
				?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?, ?, ?,
				?,
				?, ?,
				?, ?,
				?, ?, ?, ?,
				?, ?, ?, ?,
				?
			)
			ON CONFLICT (id) DO UPDATE SET
				url = excluded.url,
				status_code = excluded.status_code,
				redirect_url = excluded.redirect_url,
				title = excluded.title,
				meta_description = excluded.meta_description,
				canonical_url = excluded.canonical_url,
				robots_meta = excluded.robots_meta,
				og_title = excluded.og_title,
				og_description = excluded.og_description,
				og_image = excluded.og_image,
				h1_count = excluded.h1_count,
				h2_count = excluded.h2_count,
				h3_count = excluded.h3_count,
				h4_count = excluded.h4_count,
				h5_count = excluded.h5_count,
				h6_count = excluded.h6_count,
				word_count = excluded.word_count,
				images_total = excluded.images_total,
				images_missing_alt = excluded.images_missing_alt,
				internal_link_count = excluded.internal_link_count,
				external_link_count = excluded.external_link_count,
				has_structured_data = excluded.has_structured_data,
				is_indexable = excluded.is_indexable,
				x_robots_tag = excluded.x_robots_tag,
				header_canonical_url = excluded.header_canonical_url,
				crawl_depth = excluded.crawl_depth,
				in_sitemap = excluded.in_sitemap,
				content_hash = excluded.content_hash,
				fetch_class = excluded.fetch_class,
				response_time_ms = excluded.response_time_ms
		`)
		if err != nil {
			return domain.FrontierStats{}, mapAuditSQLiteError(err)
		}
		for _, p := range in.Pages {
			cleanURL := domain.SanitizeNUL(p.URL)
			pageID := domain.SanitizeNUL(p.ID)
			if pageID == "" {
				pageID = domain.DeterministicAuditRowID(auditIDStr, cleanURL)
			}
			fetchClass := p.FetchClass
			if fetchClass == "" {
				fetchClass = domain.FetchClassOK
			}
			if _, execErr := pageStmt.ExecContext(ctx,
				pageID, auditIDStr, cleanURL,
				nullableIntArg(p.StatusCode), sanitizeNullableString(p.RedirectURL),
				sanitizeNullableString(p.Title), sanitizeNullableString(p.MetaDescription), sanitizeNullableString(p.CanonicalURL), sanitizeNullableString(p.RobotsMeta),
				sanitizeNullableString(p.OGTitle), sanitizeNullableString(p.OGDescription), sanitizeNullableString(p.OGImage),
				p.H1Count, p.H2Count, p.H3Count, p.H4Count, p.H5Count, p.H6Count,
				p.WordCount,
				p.ImagesTotal, p.ImagesMissingAlt,
				p.InternalLinkCount, p.ExternalLinkCount,
				boolToSQLiteInt(p.HasStructuredData), boolToSQLiteInt(p.IsIndexable), sanitizeNullableString(p.XRobotsTag), sanitizeNullableString(p.HeaderCanonicalURL),
				nullableIntArg(p.CrawlDepth), boolToSQLiteInt(p.InSitemap), sanitizeNullableString(p.ContentHash), string(fetchClass),
				nullableIntArg(p.ResponseTimeMs),
			); execErr != nil {
				_ = pageStmt.Close()
				return domain.FrontierStats{}, mapAuditSQLiteError(execErr)
			}
		}
		if err := pageStmt.Close(); err != nil {
			return domain.FrontierStats{}, mapAuditSQLiteError(err)
		}
	}

	if len(in.Issues) > 0 {
		if err := execInsertIssuesTx(ctx, tx, auditID, in.Issues); err != nil {
			return domain.FrontierStats{}, err
		}
	}

	if len(in.Links) > 0 {
		linkStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO audit_page_links (audit_id, page_id, url, targets_json)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (audit_id, page_id) DO UPDATE
			SET url = excluded.url,
			    targets_json = excluded.targets_json
		`)
		if err != nil {
			return domain.FrontierStats{}, mapAuditSQLiteError(err)
		}
		for _, lr := range in.Links {
			cleanTargets := make([]string, 0, len(lr.Targets))
			for _, t := range lr.Targets {
				cleanTargets = append(cleanTargets, domain.SanitizeNUL(t))
			}
			targetsJSON, marshalErr := marshalSanitizedJSONSQLite(cleanTargets)
			if marshalErr != nil {
				_ = linkStmt.Close()
				return domain.FrontierStats{}, fmt.Errorf("audit_repo: marshal link targets_json: %w", marshalErr)
			}
			if _, execErr := linkStmt.ExecContext(ctx,
				auditIDStr, domain.SanitizeNUL(lr.PageID), domain.SanitizeNUL(lr.URL), string(targetsJSON),
			); execErr != nil {
				_ = linkStmt.Close()
				return domain.FrontierStats{}, mapAuditSQLiteError(execErr)
			}
		}
		if err := linkStmt.Close(); err != nil {
			return domain.FrontierStats{}, mapAuditSQLiteError(err)
		}
	}

	if len(in.CrawledURLs) > 0 {
		cleanCrawled := make([]string, 0, len(in.CrawledURLs))
		for _, u := range in.CrawledURLs {
			if cu := domain.SanitizeNUL(u); cu != "" {
				cleanCrawled = append(cleanCrawled, cu)
			}
		}
		for offset := 0; offset < len(cleanCrawled); offset += sqliteFrontierBatchSize {
			end := offset + sqliteFrontierBatchSize
			if end > len(cleanCrawled) {
				end = len(cleanCrawled)
			}
			batch := cleanCrawled[offset:end]
			args := make([]any, 0, len(batch)+1)
			args = append(args, auditIDStr)
			for _, u := range batch {
				args = append(args, u)
			}
			query := `UPDATE audit_frontier SET state = 'crawled' WHERE audit_id = ? AND url IN (` + placeholders(len(batch)) + `)`
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return domain.FrontierStats{}, mapAuditSQLiteError(err)
			}
		}
	}

	if len(in.Discovered) > 0 {
		dedupURLs := make([]string, 0, len(in.Discovered))
		dedupDepths := make([]*int, 0, len(in.Discovered))
		idxByURL := make(map[string]int, len(in.Discovered))

		for _, disc := range in.Discovered {
			cleanURL := domain.SanitizeNUL(disc.URL)
			if cleanURL == "" {
				continue
			}
			var depthCopy *int
			if disc.Depth != nil {
				d := *disc.Depth
				depthCopy = &d
			}
			if idx, exists := idxByURL[cleanURL]; exists {
				if depthCopy != nil && (dedupDepths[idx] == nil || *depthCopy < *dedupDepths[idx]) {
					dedupDepths[idx] = depthCopy
				}
				continue
			}
			idxByURL[cleanURL] = len(dedupURLs)
			dedupURLs = append(dedupURLs, cleanURL)
			dedupDepths = append(dedupDepths, depthCopy)
		}

		for offset := 0; offset < len(dedupURLs); offset += sqliteFrontierBatchSize {
			end := offset + sqliteFrontierBatchSize
			if end > len(dedupURLs) {
				end = len(dedupURLs)
			}
			var sb strings.Builder
			sb.WriteString(`INSERT INTO audit_frontier (audit_id, url, depth, source, in_sitemap) VALUES `)
			args := make([]any, 0, (end-offset)*3)
			for i := offset; i < end; i++ {
				if i > offset {
					sb.WriteString(", ")
				}
				sb.WriteString("(?, ?, ?, 'link', 0)")
				args = append(args, auditIDStr, dedupURLs[i], nullableIntArg(dedupDepths[i]))
			}
			sb.WriteString(`
				ON CONFLICT (audit_id, url) DO UPDATE
				SET source = 'link', depth = excluded.depth
				WHERE audit_frontier.state = 'pending'
				  AND audit_frontier.depth IS NULL
				  AND excluded.depth IS NOT NULL
			`)
			if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
				return domain.FrontierStats{}, mapAuditSQLiteError(err)
			}
		}
	}

	stats, err := queryFrontierStatsSQLite(ctx, tx, auditID)
	if err != nil {
		return domain.FrontierStats{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.FrontierStats{}, mapAuditSQLiteError(err)
	}
	return stats, nil
}

// ReleaseLeasedURLs returns unattempted leased URLs back to pending with chunk_no = NULL.
func (r *AuditRepository) ReleaseLeasedURLs(ctx context.Context, auditID uuid.UUID, urls []string) error {
	if len(urls) == 0 {
		return nil
	}
	clean := make([]string, 0, len(urls))
	for _, u := range urls {
		if cu := domain.SanitizeNUL(u); cu != "" {
			clean = append(clean, cu)
		}
	}
	if len(clean) == 0 {
		return nil
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := auditID.String()
	for offset := 0; offset < len(clean); offset += sqliteFrontierBatchSize {
		end := offset + sqliteFrontierBatchSize
		if end > len(clean) {
			end = len(clean)
		}
		batch := clean[offset:end]
		args := make([]any, 0, len(batch)+1)
		args = append(args, auditIDStr)
		for _, u := range batch {
			args = append(args, u)
		}
		query := `
			UPDATE audit_frontier
			SET state = 'pending', chunk_no = NULL
			WHERE audit_id = ? AND state = 'leased' AND url IN (` + placeholders(len(batch)) + `)`
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return mapAuditSQLiteError(err)
		}
	}

	if err := tx.Commit(); err != nil {
		return mapAuditSQLiteError(err)
	}
	return nil
}

// GetFrontierStats returns attempted, pending, leased, and total seen frontier counts.
func (r *AuditRepository) GetFrontierStats(ctx context.Context, auditID uuid.UUID) (domain.FrontierStats, error) {
	return queryFrontierStatsSQLite(ctx, r.db.ReadDB(), auditID)
}

// LoadFinalizeInputs loads slim pages, compressed outlink rows, and JS-shell page IDs for Phase 4.
func (r *AuditRepository) LoadFinalizeInputs(ctx context.Context, auditID uuid.UUID) ([]domain.SlimPage, []domain.AuditPageLinkRow, map[string]bool, error) {
	auditIDStr := auditID.String()

	pageRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT
			id, url, status_code, fetch_class, redirect_url,
			title, meta_description, canonical_url, header_canonical_url,
			content_hash, word_count, is_indexable, crawl_depth,
			in_sitemap, internal_link_count, response_time_ms
		FROM audit_pages
		WHERE audit_id = ?
		ORDER BY url ASC, id ASC
	`, auditIDStr)
	if err != nil {
		return nil, nil, nil, mapAuditSQLiteError(err)
	}
	pages := make([]domain.SlimPage, 0)
	for pageRows.Next() {
		var p domain.SlimPage
		var (
			statusCode, crawlDepth, responseTimeMs sql.NullInt64
			fetchClass                             string
			redirectURL, title, metaDesc           sql.NullString
			canonicalURL, headerCanon, contentHash sql.NullString
			isIndexableInt, inSitemapInt           int
		)
		if scanErr := pageRows.Scan(
			&p.ID, &p.URL, &statusCode, &fetchClass, &redirectURL,
			&title, &metaDesc, &canonicalURL, &headerCanon,
			&contentHash, &p.WordCount, &isIndexableInt, &crawlDepth,
			&inSitemapInt, &p.InternalLinkCount, &responseTimeMs,
		); scanErr != nil {
			_ = pageRows.Close()
			return nil, nil, nil, mapAuditSQLiteError(scanErr)
		}
		p.StatusCode = nullIntPtr(statusCode)
		p.FetchClass = domain.FetchClass(fetchClass)
		p.RedirectURL = nullStringPtr(redirectURL)
		p.Title = nullStringPtr(title)
		p.MetaDescription = nullStringPtr(metaDesc)
		p.CanonicalURL = nullStringPtr(canonicalURL)
		p.HeaderCanonicalURL = nullStringPtr(headerCanon)
		p.ContentHash = nullStringPtr(contentHash)
		p.IsIndexable = isIndexableInt != 0
		p.CrawlDepth = nullIntPtr(crawlDepth)
		p.InSitemap = inSitemapInt != 0
		p.ResponseTimeMs = nullIntPtr(responseTimeMs)
		pages = append(pages, p)
	}
	if err := pageRows.Err(); err != nil {
		_ = pageRows.Close()
		return nil, nil, nil, mapAuditSQLiteError(err)
	}
	if err := pageRows.Close(); err != nil {
		return nil, nil, nil, mapAuditSQLiteError(err)
	}

	linkRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT audit_id, page_id, url, targets_json
		FROM audit_page_links
		WHERE audit_id = ?
		ORDER BY page_id ASC
	`, auditIDStr)
	if err != nil {
		return nil, nil, nil, mapAuditSQLiteError(err)
	}
	links := make([]domain.AuditPageLinkRow, 0)
	for linkRows.Next() {
		var row domain.AuditPageLinkRow
		var rowAuditIDStr, targetsRaw string
		if scanErr := linkRows.Scan(&rowAuditIDStr, &row.PageID, &row.URL, &targetsRaw); scanErr != nil {
			_ = linkRows.Close()
			return nil, nil, nil, mapAuditSQLiteError(scanErr)
		}
		parsedAuditID, parseErr := uuid.Parse(rowAuditIDStr)
		if parseErr != nil {
			_ = linkRows.Close()
			return nil, nil, nil, fmt.Errorf("%w: parse link audit_id %q: %v", domain.ErrDatabase, rowAuditIDStr, parseErr)
		}
		row.AuditID = parsedAuditID
		row.Targets = make([]string, 0)
		if len(targetsRaw) > 0 {
			if unmarshalErr := json.Unmarshal([]byte(targetsRaw), &row.Targets); unmarshalErr != nil {
				_ = linkRows.Close()
				return nil, nil, nil, fmt.Errorf("%w: unmarshal targets_json for page %s: %v", domain.ErrDatabase, row.PageID, unmarshalErr)
			}
		}
		links = append(links, row)
	}
	if err := linkRows.Err(); err != nil {
		_ = linkRows.Close()
		return nil, nil, nil, mapAuditSQLiteError(err)
	}
	if err := linkRows.Close(); err != nil {
		return nil, nil, nil, mapAuditSQLiteError(err)
	}

	shellRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT DISTINCT page_id
		FROM audit_issues
		WHERE audit_id = ?
		  AND issue_type = 'javascript-rendering-suspected'
		  AND page_id IS NOT NULL
	`, auditIDStr)
	if err != nil {
		return nil, nil, nil, mapAuditSQLiteError(err)
	}
	shellPageIDs := make(map[string]bool)
	for shellRows.Next() {
		var pageID string
		if scanErr := shellRows.Scan(&pageID); scanErr != nil {
			_ = shellRows.Close()
			return nil, nil, nil, mapAuditSQLiteError(scanErr)
		}
		shellPageIDs[pageID] = true
	}
	if err := shellRows.Err(); err != nil {
		_ = shellRows.Close()
		return nil, nil, nil, mapAuditSQLiteError(err)
	}
	if err := shellRows.Close(); err != nil {
		return nil, nil, nil, mapAuditSQLiteError(err)
	}

	return pages, links, shellPageIDs, nil
}

// InsertIssuesBatch idempotently inserts finalized issues into audit_issues.
func (r *AuditRepository) InsertIssuesBatch(ctx context.Context, issues []domain.AuditIssue) error {
	if len(issues) == 0 {
		return nil
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := execInsertIssuesTx(ctx, tx, uuid.Nil, issues); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return mapAuditSQLiteError(err)
	}
	return nil
}

// CompleteAuditAndPurgeTemp transitions a running audit to completed and atomically
// purges transient audit_frontier and audit_page_links rows in one transaction.
// Returns completed=false if the audit was already cancelled or terminal.
func (r *AuditRepository) CompleteAuditAndPurgeTemp(ctx context.Context, auditID uuid.UUID, pagesCrawled int) (bool, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return false, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := auditID.String()
	now := FormatTime(time.Now().UTC())

	res, err := tx.ExecContext(ctx, `
		UPDATE audits
		SET status = 'completed',
		    current_phase = 'completed',
		    pages_crawled = ?,
		    pages_total = ?,
		    completed_at = ?
		WHERE id = ? AND status = 'running'
	`, pagesCrawled, pagesCrawled, now, auditIDStr)
	if err != nil {
		return false, mapAuditSQLiteError(err)
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return false, mapAuditSQLiteError(err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM audit_frontier WHERE audit_id = ?`, auditIDStr); err != nil {
		return false, mapAuditSQLiteError(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM audit_page_links WHERE audit_id = ?`, auditIDStr); err != nil {
		return false, mapAuditSQLiteError(err)
	}

	if err := tx.Commit(); err != nil {
		return false, mapAuditSQLiteError(err)
	}
	return rowsAffected > 0, nil
}

// FailAudit marks a running audit as failed with structured diagnostics without overwriting terminal runs.
func (r *AuditRepository) FailAudit(ctx context.Context, auditID uuid.UUID, errCode domain.AuditErrorCode, detail, failedPhase string) error {
	if errCode == "" {
		errCode = domain.AuditErrorUnknown
	}
	var detailArg any
	if clean := domain.SanitizeNUL(detail); clean != "" {
		detailArg = clean
	}
	var phaseArg any
	if clean := strings.TrimSpace(domain.SanitizeNUL(failedPhase)); clean != "" {
		phaseArg = clean
	}
	now := FormatTime(time.Now().UTC())

	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE audits
		SET status = 'failed',
		    current_phase = 'failed',
		    error_code = ?,
		    error_detail = ?,
		    failed_phase = ?,
		    completed_at = ?
		WHERE id = ? AND status = 'running'
	`, string(errCode), detailArg, phaseArg, now, auditID.String())
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	if n == 0 {
		return r.requireAuditExists(ctx, auditID)
	}
	return nil
}

// CancelAuditAndPurgeTemp cancels a running audit and purges transient frontier and link rows atomically.
func (r *AuditRepository) CancelAuditAndPurgeTemp(ctx context.Context, projectID, auditID uuid.UUID) (domain.Audit, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := auditID.String()
	projectIDStr := projectID.String()

	cur, err := scanAuditSQLite(tx.QueryRowContext(ctx, `
		SELECT `+auditSelectColsSQLite+`
		FROM audits
		WHERE id = ? AND project_id = ?
	`, auditIDStr, projectIDStr))
	if err != nil {
		return domain.Audit{}, err
	}
	if cur.Status != domain.AuditStatusRunning {
		return domain.Audit{}, fmt.Errorf("%w: cannot cancel audit in status %q", domain.ErrConflict, cur.Status)
	}

	now := FormatTime(time.Now().UTC())
	updated, err := scanAuditSQLite(tx.QueryRowContext(ctx, `
		UPDATE audits
		SET status = 'cancelled',
		    current_phase = 'cancelled',
		    error_code = 'cancelled',
		    completed_at = ?
		WHERE id = ? AND project_id = ?
		RETURNING `+auditSelectColsSQLite,
		now, auditIDStr, projectIDStr,
	))
	if err != nil {
		return domain.Audit{}, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM audit_frontier WHERE audit_id = ?`, auditIDStr); err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM audit_page_links WHERE audit_id = ?`, auditIDStr); err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}

	if err := tx.Commit(); err != nil {
		return domain.Audit{}, mapAuditSQLiteError(err)
	}
	return updated, nil
}

// DeleteAudit collects associated Lighthouse filecache keys before cascade-deleting the audit row.
func (r *AuditRepository) DeleteAudit(ctx context.Context, projectID, auditID uuid.UUID) ([]string, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := auditID.String()
	projectIDStr := projectID.String()

	var exists string
	if err := tx.QueryRowContext(ctx, `
		SELECT id
		FROM audits
		WHERE id = ? AND project_id = ?
	`, auditIDStr, projectIDStr).Scan(&exists); err != nil {
		return nil, mapAuditSQLiteError(err)
	}

	keyRows, err := tx.QueryContext(ctx, `
		SELECT cache_key
		FROM audit_lighthouse_results
		WHERE audit_id = ?
		  AND cache_key IS NOT NULL
		  AND cache_key <> ''
		ORDER BY cache_key ASC
	`, auditIDStr)
	if err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	cacheKeys := make([]string, 0)
	for keyRows.Next() {
		var key string
		if scanErr := keyRows.Scan(&key); scanErr != nil {
			_ = keyRows.Close()
			return nil, mapAuditSQLiteError(scanErr)
		}
		cacheKeys = append(cacheKeys, key)
	}
	if err := keyRows.Err(); err != nil {
		_ = keyRows.Close()
		return nil, mapAuditSQLiteError(err)
	}
	if err := keyRows.Close(); err != nil {
		return nil, mapAuditSQLiteError(err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM audits WHERE id = ? AND project_id = ?`, auditIDStr, projectIDStr); err != nil {
		return nil, mapAuditSQLiteError(err)
	}

	if err := tx.Commit(); err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	return cacheKeys, nil
}

// --- Crawler credentials ---

// UpsertCrawlerCredential inserts or replaces (ON CONFLICT (project_id, host)) one
// encrypted crawler credential row, keeping the existing id on conflict.
func (r *AuditRepository) UpsertCrawlerCredential(ctx context.Context, cred domain.StoredCrawlerCredential) (domain.StoredCrawlerCredential, error) {
	host := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(cred.Host)))
	if cred.ProjectID == uuid.Nil || host == "" {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: crawler credential projectId and host are required", domain.ErrValidation)
	}
	id := uuid.New()
	now := FormatTime(time.Now().UTC())
	row := r.db.WriteDB().QueryRowContext(ctx, `
		INSERT INTO crawler_credentials (
			id, project_id, host, provider, secret_payload_enc, expires_at, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, host) DO UPDATE
		SET provider = excluded.provider,
		    secret_payload_enc = excluded.secret_payload_enc,
		    expires_at = excluded.expires_at,
		    updated_at = excluded.updated_at
		RETURNING `+crawlerCredentialSelectColsSQLite,
		id.String(), cred.ProjectID.String(), host, domain.SanitizeNUL(cred.Provider),
		sanitizeNullableString(cred.SecretPayloadEnc),
		FormatNullTime(cred.ExpiresAt),
		now, now,
	)
	return scanStoredCrawlerCredentialSQLite(row)
}

// ListCrawlerCredentials returns secret-free summaries for projectID ordered by host.
func (r *AuditRepository) ListCrawlerCredentials(ctx context.Context, projectID uuid.UUID) ([]domain.CrawlerCredentialSummary, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT id, project_id, host, provider, created_at, expires_at
		FROM crawler_credentials
		WHERE project_id = ?
		ORDER BY host ASC, id ASC
	`, projectID.String())
	if err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	defer rows.Close()

	out := make([]domain.CrawlerCredentialSummary, 0)
	for rows.Next() {
		var (
			s          domain.CrawlerCredentialSummary
			idStr      string
			projIDStr  string
			createdStr string
			expiresRaw sql.NullString
		)
		if scanErr := rows.Scan(&idStr, &projIDStr, &s.Host, &s.Provider, &createdStr, &expiresRaw); scanErr != nil {
			return nil, mapAuditSQLiteError(scanErr)
		}
		id, parseErr := uuid.Parse(idStr)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: parse crawler credential id %q: %v", domain.ErrDatabase, idStr, parseErr)
		}
		projID, parseErr := uuid.Parse(projIDStr)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: parse crawler credential project_id %q: %v", domain.ErrDatabase, projIDStr, parseErr)
		}
		createdAt, parseErr := ParseTime(createdStr)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: parse crawler credential created_at: %v", domain.ErrDatabase, parseErr)
		}
		expiresAt, parseErr := ParseNullTime(expiresRaw)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: parse crawler credential expires_at: %v", domain.ErrDatabase, parseErr)
		}
		s.ID = id
		s.ProjectID = projID
		s.CreatedAt = createdAt
		s.ExpiresAt = expiresAt
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	return out, nil
}

// GetCrawlerCredentialByHost fetches the encrypted credential for (projectID, lower(host)).
func (r *AuditRepository) GetCrawlerCredentialByHost(ctx context.Context, projectID uuid.UUID, host string) (domain.StoredCrawlerCredential, error) {
	cleanHost := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(host)))
	if cleanHost == "" {
		return domain.StoredCrawlerCredential{}, domain.ErrNotFound
	}
	row := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+crawlerCredentialSelectColsSQLite+`
		FROM crawler_credentials
		WHERE project_id = ? AND host = ?
	`, projectID.String(), cleanHost)
	return scanStoredCrawlerCredentialSQLite(row)
}

// DeleteCrawlerCredential removes credentialID scoped to projectID (ErrNotFound otherwise).
func (r *AuditRepository) DeleteCrawlerCredential(ctx context.Context, projectID, credentialID uuid.UUID) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		DELETE FROM crawler_credentials
		WHERE id = ? AND project_id = ?
	`, credentialID.String(), projectID.String())
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// --- Phase 3 Lighthouse persistence ---

// ListLighthouseCandidates returns crawled 2xx "ok" pages ordered by crawl_depth ASC NULLS LAST, url ASC.
func (r *AuditRepository) ListLighthouseCandidates(ctx context.Context, auditID uuid.UUID) ([]domain.LighthouseCandidatePage, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT id, url, status_code, fetch_class, crawl_depth
		FROM audit_pages
		WHERE audit_id = ?
		  AND fetch_class = 'ok'
		  AND status_code BETWEEN 200 AND 299
		ORDER BY crawl_depth ASC NULLS LAST, url ASC
	`, auditID.String())
	if err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	defer rows.Close()

	out := make([]domain.LighthouseCandidatePage, 0)
	for rows.Next() {
		var (
			p          domain.LighthouseCandidatePage
			fetchClass string
			depth      sql.NullInt64
		)
		if scanErr := rows.Scan(&p.ID, &p.URL, &p.StatusCode, &fetchClass, &depth); scanErr != nil {
			return nil, mapAuditSQLiteError(scanErr)
		}
		p.FetchClass = domain.FetchClass(fetchClass)
		p.CrawlDepth = nullIntPtr(depth)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAuditSQLiteError(err)
	}
	return out, nil
}

// UpsertLighthouseResult inserts or replaces the (audit_id, page_id, strategy) Lighthouse row
// only while the audit is running; writes against a terminal audit are silent no-ops.
// An empty res.ID defaults to DeterministicAuditRowID(auditID, pageID, strategy).
func (r *AuditRepository) UpsertLighthouseResult(ctx context.Context, res domain.AuditLighthouseResult) error {
	pageID := strings.TrimSpace(domain.SanitizeNUL(res.PageID))
	strategy := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(res.Strategy)))
	if res.AuditID == uuid.Nil || pageID == "" {
		return fmt.Errorf("%w: lighthouse result auditId and pageId are required", domain.ErrValidation)
	}
	if strategy != "mobile" && strategy != "desktop" {
		return fmt.Errorf("%w: invalid lighthouse strategy %q", domain.ErrValidation, res.Strategy)
	}
	id := strings.TrimSpace(domain.SanitizeNUL(res.ID))
	if id == "" {
		id = domain.DeterministicAuditRowID(res.AuditID.String(), pageID, strategy)
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	defer func() { _ = tx.Rollback() }()

	auditIDStr := res.AuditID.String()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM audits WHERE id = ?`, auditIDStr).Scan(&status); err != nil {
		return mapAuditSQLiteError(err)
	}
	if domain.AuditStatus(status) != domain.AuditStatusRunning {
		if err := tx.Commit(); err != nil {
			return mapAuditSQLiteError(err)
		}
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_lighthouse_results (
			id, audit_id, page_id, strategy,
			performance_score, accessibility_score, best_practices_score, seo_score,
			lcp_ms, cls, inp_ms, ttfb_ms,
			error_message, cache_key, payload_size_bytes
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (audit_id, page_id, strategy) DO UPDATE
		SET performance_score = excluded.performance_score,
		    accessibility_score = excluded.accessibility_score,
		    best_practices_score = excluded.best_practices_score,
		    seo_score = excluded.seo_score,
		    lcp_ms = excluded.lcp_ms,
		    cls = excluded.cls,
		    inp_ms = excluded.inp_ms,
		    ttfb_ms = excluded.ttfb_ms,
		    error_message = excluded.error_message,
		    cache_key = excluded.cache_key,
		    payload_size_bytes = excluded.payload_size_bytes
	`,
		id, auditIDStr, pageID, strategy,
		nullableIntArg(res.PerformanceScore), nullableIntArg(res.AccessibilityScore),
		nullableIntArg(res.BestPracticesScore), nullableIntArg(res.SEOScore),
		nullableFloat64Arg(res.LCPMs), nullableFloat64Arg(res.CLS),
		nullableFloat64Arg(res.INPMs), nullableFloat64Arg(res.TTFBMs),
		sanitizeNullableString(res.ErrorMessage), sanitizeNullableString(res.CacheKey),
		nullableIntArg(res.PayloadSizeBytes),
	); err != nil {
		return mapAuditSQLiteError(err)
	}

	if err := tx.Commit(); err != nil {
		return mapAuditSQLiteError(err)
	}
	return nil
}

// UpdateLighthouseProgress updates Phase 3 Lighthouse counters only while the audit is running.
func (r *AuditRepository) UpdateLighthouseProgress(ctx context.Context, auditID uuid.UUID, lhTotal, lhCompleted, lhFailed int) error {
	if lhTotal < 0 || lhCompleted < 0 || lhFailed < 0 {
		return fmt.Errorf("%w: lighthouse progress counters must be non-negative", domain.ErrValidation)
	}
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE audits
		SET lighthouse_total = ?,
		    lighthouse_completed = ?,
		    lighthouse_failed = ?
		WHERE id = ? AND status = 'running'
	`, lhTotal, lhCompleted, lhFailed, auditID.String())
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapAuditSQLiteError(err)
	}
	if n == 0 {
		return r.requireAuditExists(ctx, auditID)
	}
	return nil
}

// GetLighthouseResultByID fetches one Lighthouse row scoped to projectID and auditID.
func (r *AuditRepository) GetLighthouseResultByID(ctx context.Context, projectID, auditID uuid.UUID, resultID string) (domain.AuditLighthouseResult, error) {
	if err := r.requireAuditOwnership(ctx, projectID, auditID); err != nil {
		return domain.AuditLighthouseResult{}, err
	}
	row := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+lighthouseSelectColsSQLite+`
		FROM audit_lighthouse_results lr
		LEFT JOIN audit_pages p ON p.id = lr.page_id
		WHERE lr.audit_id = ? AND lr.id = ?
	`, auditID.String(), strings.TrimSpace(domain.SanitizeNUL(resultID)))
	return scanLighthouseResultSQLite(row)
}

// --- Shared write helpers ---

func execInsertIssuesTx(ctx context.Context, tx *sql.Tx, defaultAuditID uuid.UUID, issues []domain.AuditIssue) error {
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO audit_issues (
			id, audit_id, page_id, page_url, issue_type, severity, details_json
		)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO NOTHING
	`)
	if err != nil {
		return mapAuditSQLiteError(err)
	}

	for _, iss := range issues {
		aid := iss.AuditID
		if aid == uuid.Nil {
			aid = defaultAuditID
		}
		aidStr := aid.String()
		cleanPageURL := domain.SanitizeNUL(iss.PageURL)
		cleanType := domain.SanitizeNUL(iss.IssueType)
		id := domain.SanitizeNUL(iss.ID)
		if id == "" {
			id = domain.DeterministicAuditRowID(aidStr, cleanPageURL, cleanType, "")
		}
		sev := iss.Severity
		if sev == "" {
			sev = domain.IssueSeverityInfo
		}

		var detailsArg any
		cleanedDetails := bytes.TrimSpace(domain.SanitizeNULJSON(iss.DetailsJSON))
		if len(cleanedDetails) > 0 && !bytes.Equal(cleanedDetails, []byte("null")) {
			detailsArg = string(cleanedDetails)
		}

		if _, execErr := stmt.ExecContext(ctx,
			id, aidStr, sanitizeNullableString(iss.PageID), cleanPageURL, cleanType, string(sev), detailsArg,
		); execErr != nil {
			_ = stmt.Close()
			return mapAuditSQLiteError(execErr)
		}
	}

	if err := stmt.Close(); err != nil {
		return mapAuditSQLiteError(err)
	}
	return nil
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	var sb strings.Builder
	sb.Grow(n*2 - 1)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
	}
	return sb.String()
}

func marshalSanitizedJSONSQLite(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return domain.SanitizeNULJSON(raw), nil
}

func nullableFloat64Arg(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullIntPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func nullFloat64Ptr(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

func mapAuditSQLiteError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	mapped := MapError(err, "")
	if errors.Is(mapped, domain.ErrNotFound) ||
		errors.Is(mapped, domain.ErrConflict) ||
		errors.Is(mapped, domain.ErrValidation) ||
		errors.Is(mapped, domain.ErrDatabase) {
		return mapped
	}
	return fmt.Errorf("%w: %v", domain.ErrDatabase, mapped)
}
