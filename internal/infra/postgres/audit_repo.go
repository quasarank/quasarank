package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	auditJobType           = "site_audit"
	auditDefaultJobRetries = 3
	frontierCopyBatchSize  = 2000
	summaryHostSampleSize  = 1000
	defaultListAuditsLimit = 20
	maxListAuditsLimit     = 200
	defaultPageSize        = 100
	maxPageSize            = 2000
	defaultLiveLinksLimit  = 50

	pgCodeForeignKeyViolation = "23503"
	pgCodeUniqueViolation     = "23505"
	pgCodeCheckViolation      = "23514"
)

const auditSelectCols = `
	id, project_id, job_id, start_url, status, config_json,
	robots_txt, throttle_state_json, pages_crawled, pages_total,
	lighthouse_total, lighthouse_completed, lighthouse_failed,
	current_phase, error_code, error_detail, failed_phase,
	started_at, completed_at
`

const auditPageSelectCols = `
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

// AuditRepository implements domain.AuditRepository over PostgreSQL using pgx/v5.
type AuditRepository struct {
	pool *pgxpool.Pool
}

var _ domain.AuditRepository = (*AuditRepository)(nil)

// NewAuditRepository constructs a PostgreSQL-backed AuditRepository.
func NewAuditRepository(pool *pgxpool.Pool) *AuditRepository {
	return &AuditRepository{pool: pool}
}

// CreateAuditWithJob verifies that the target project exists and is active, then
// atomically inserts the queued public.jobs row and running public.audits row in one tx.
func (r *AuditRepository) CreateAuditWithJob(ctx context.Context, in domain.CreateAuditRecordInput) (domain.Audit, error) {
	auditID := in.AuditID
	if auditID == uuid.Nil {
		auditID = uuid.New()
	}
	jobID := in.JobID
	if jobID == uuid.Nil {
		jobID = uuid.New()
	}

	startURL := SanitizeNUL(in.StartURL)
	if strings.TrimSpace(startURL) == "" {
		return domain.Audit{}, fmt.Errorf("%w: start_url must not be empty", domain.ErrValidation)
	}

	cfgBytes, err := marshalSanitizedJSON(in.Config)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: marshal config_json: %w", err)
	}

	jobPayload, err := marshalSanitizedJSON(map[string]string{
		"audit_id":   auditID.String(),
		"project_id": in.ProjectID.String(),
	})
	if err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: marshal job payload_json: %w", err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: begin create tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists int
	if err := tx.QueryRow(ctx, `
		SELECT 1
		FROM public.projects
		WHERE id = $1 AND archived_at IS NULL
		FOR SHARE
	`, in.ProjectID).Scan(&exists); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Audit{}, fmt.Errorf("%w: active project not found", domain.ErrNotFound)
		}
		return domain.Audit{}, mapAuditPGError(err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO public.jobs (
			id, project_id, job_type, status, priority, payload_json, max_attempts
		)
		VALUES ($1, $2, $3, 'queued', 0, $4::jsonb, $5)
	`, jobID, in.ProjectID, auditJobType, string(jobPayload), auditDefaultJobRetries); err != nil {
		return domain.Audit{}, mapAuditPGError(err)
	}

	pagesTotal := in.PagesTotal
	if pagesTotal < 0 {
		pagesTotal = 0
	}

	audit, err := scanAudit(tx.QueryRow(ctx, `
		INSERT INTO public.audits (
			id, project_id, job_id, start_url, status, config_json,
			pages_total, current_phase
		)
		VALUES ($1, $2, $3, $4, 'running', $5::jsonb, $6, 'start_probe')
		RETURNING `+auditSelectCols,
		auditID, in.ProjectID, jobID, startURL, string(cfgBytes), pagesTotal,
	))
	if err != nil {
		return domain.Audit{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: commit create tx: %w", mapAuditPGError(err))
	}
	return audit, nil
}

// GetAudit fetches a single audit scoped to projectID.
func (r *AuditRepository) GetAudit(ctx context.Context, projectID, auditID uuid.UUID) (domain.Audit, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+auditSelectCols+`
		FROM public.audits
		WHERE id = $1 AND project_id = $2
	`, auditID, projectID)
	return scanAudit(row)
}

// ResolveAuditProjectID looks up the owning project_id for auditID.
func (r *AuditRepository) ResolveAuditProjectID(ctx context.Context, auditID uuid.UUID) (uuid.UUID, error) {
	var projectID uuid.UUID
	if err := r.pool.QueryRow(ctx, `SELECT project_id FROM public.audits WHERE id = $1`, auditID).Scan(&projectID); err != nil {
		return uuid.Nil, mapAuditPGError(err)
	}
	return projectID, nil
}

// UpdateProbeResult persists Phase 0 resolved start_url, updated config_json, and next phase.
func (r *AuditRepository) UpdateProbeResult(ctx context.Context, auditID uuid.UUID, startURL string, cfg domain.AuditConfig, nextPhase domain.AuditPhase) error {
	cleanStartURL := SanitizeNUL(startURL)
	cfgBytes, err := marshalSanitizedJSON(cfg)
	if err != nil {
		return fmt.Errorf("audit_repo: marshal probe config_json: %w", err)
	}
	if nextPhase == "" {
		nextPhase = domain.AuditPhaseDiscovery
	}

	tag, err := r.pool.Exec(ctx, `
		UPDATE public.audits
		SET start_url = $2,
		    config_json = $3::jsonb,
		    current_phase = CASE WHEN status = 'running' THEN $4 ELSE current_phase END
		WHERE id = $1
	`, auditID, cleanStartURL, string(cfgBytes), string(nextPhase))
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SaveDiscoveryAndSeedFrontier stores verbatim robots.txt and bulk-seeds public.audit_frontier
// inside a single transaction using a session-scoped TEMP TABLE + pgx.CopyFrom in 2,000-row batches.
func (r *AuditRepository) SaveDiscoveryAndSeedFrontier(ctx context.Context, in domain.SeedFrontierInput) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("audit_repo: begin discovery seed tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM public.audits WHERE id = $1 FOR UPDATE`, in.AuditID).Scan(&status); err != nil {
		return 0, mapAuditPGError(err)
	}
	if domain.AuditStatus(status) != domain.AuditStatusRunning {
		return 0, nil
	}

	if in.StartURL != nil {
		cleanStart := SanitizeNUL(*in.StartURL)
		if cleanStart != "" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.audit_frontier (audit_id, url, depth, source, in_sitemap)
				VALUES ($1, $2, 0, 'link', FALSE)
				ON CONFLICT (audit_id, url) DO NOTHING
			`, in.AuditID, cleanStart); err != nil {
				return 0, mapAuditPGError(err)
			}
		}
	}

	dedupSitemap := make([]string, 0, len(in.SitemapURLs))
	seen := make(map[string]struct{}, len(in.SitemapURLs))
	for _, raw := range in.SitemapURLs {
		clean := SanitizeNUL(raw)
		if clean == "" {
			continue
		}
		if _, exists := seen[clean]; exists {
			continue
		}
		seen[clean] = struct{}{}
		dedupSitemap = append(dedupSitemap, clean)
	}

	if len(dedupSitemap) > 0 {
		if _, err := tx.Exec(ctx, `
			CREATE TEMP TABLE tmp_frontier_seed (
				url TEXT,
				in_sitemap BOOLEAN
			) ON COMMIT DROP
		`); err != nil {
			return 0, mapAuditPGError(err)
		}

		for offset := 0; offset < len(dedupSitemap); offset += frontierCopyBatchSize {
			end := offset + frontierCopyBatchSize
			if end > len(dedupSitemap) {
				end = len(dedupSitemap)
			}
			batch := dedupSitemap[offset:end]
			_, err := tx.CopyFrom(
				ctx,
				pgx.Identifier{"tmp_frontier_seed"},
				[]string{"url", "in_sitemap"},
				pgx.CopyFromSlice(len(batch), func(i int) ([]any, error) {
					return []any{batch[i], true}, nil
				}),
			)
			if err != nil {
				return 0, mapAuditPGError(err)
			}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO public.audit_frontier (audit_id, url, depth, source, in_sitemap)
			SELECT $1, url, NULL, 'sitemap', TRUE
			FROM tmp_frontier_seed
			ON CONFLICT (audit_id, url) DO UPDATE
			SET in_sitemap = TRUE
		`, in.AuditID); err != nil {
			return 0, mapAuditPGError(err)
		}
	}

	var seededCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.audit_frontier WHERE audit_id = $1`, in.AuditID).Scan(&seededCount); err != nil {
		return 0, mapAuditPGError(err)
	}

	pagesTotal := seededCount
	if in.MaxPages > 0 && pagesTotal > in.MaxPages {
		pagesTotal = in.MaxPages
	}
	nextPhase := in.NextPhase
	if nextPhase == "" {
		nextPhase = domain.AuditPhaseCrawling
	}

	robotsTxt := sanitizeStringPtr(in.RobotsTxt)
	if _, err := tx.Exec(ctx, `
		UPDATE public.audits
		SET robots_txt = $2,
		    pages_total = $3,
		    current_phase = $4
		WHERE id = $1 AND status = 'running'
	`, in.AuditID, robotsTxt, pagesTotal, string(nextPhase)); err != nil {
		return 0, mapAuditPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("audit_repo: commit discovery seed tx: %w", mapAuditPGError(err))
	}
	return seededCount, nil
}

// SaveThrottleState persists serialized 429 throttle state onto public.audits.
func (r *AuditRepository) SaveThrottleState(ctx context.Context, auditID uuid.UUID, state domain.CrawlThrottleState) error {
	raw, err := marshalSanitizedJSON(state)
	if err != nil {
		return fmt.Errorf("audit_repo: marshal throttle_state_json: %w", err)
	}

	tag, err := r.pool.Exec(ctx, `
		UPDATE public.audits
		SET throttle_state_json = $2::jsonb
		WHERE id = $1
	`, auditID, string(raw))
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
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
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.audits
		SET current_phase = $2,
		    pages_crawled = $3,
		    pages_total = $4,
		    lighthouse_total = $5,
		    lighthouse_completed = $6,
		    lighthouse_failed = $7
		WHERE id = $1 AND status = 'running'
	`, auditID, string(phase), pagesCrawled, pagesTotal, lhTotal, lhCompleted, lhFailed)
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.audits WHERE id = $1)`, auditID).Scan(&exists); err != nil {
			return mapAuditPGError(err)
		}
		if !exists {
			return domain.ErrNotFound
		}
	}
	return nil
}

// ClaimChunk executes the 3-step idempotent frontier claim:
// (1) existing leased rows for (audit_id, chunk_no) -> IsRetry: true;
// (2) already-crawled rows for (audit_id, chunk_no) -> empty + IsRetry: true;
// (3) fresh FRONTIER_CLAIM_SQL with FOR UPDATE SKIP LOCKED and Sitemap budget protection.
func (r *AuditRepository) ClaimChunk(ctx context.Context, auditID uuid.UUID, chunkNo, limit, pagesLeft int) (domain.ClaimedChunk, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.ClaimedChunk{}, fmt.Errorf("audit_repo: begin claim chunk tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Step 1: check existing leased rows for this chunk (crash recovery).
	leasedRows, err := tx.Query(ctx, `
		SELECT url, depth, in_sitemap
		FROM public.audit_frontier
		WHERE audit_id = $1 AND state = 'leased' AND chunk_no = $2
		ORDER BY CASE source WHEN 'link' THEN 0 ELSE 1 END, seq ASC
	`, auditID, chunkNo)
	if err != nil {
		return domain.ClaimedChunk{}, mapAuditPGError(err)
	}
	existing := make([]domain.ClaimedURL, 0)
	for leasedRows.Next() {
		var u domain.ClaimedURL
		if scanErr := leasedRows.Scan(&u.URL, &u.Depth, &u.InSitemap); scanErr != nil {
			leasedRows.Close()
			return domain.ClaimedChunk{}, mapAuditPGError(scanErr)
		}
		existing = append(existing, u)
	}
	if err := leasedRows.Err(); err != nil {
		leasedRows.Close()
		return domain.ClaimedChunk{}, mapAuditPGError(err)
	}
	leasedRows.Close()

	if len(existing) > 0 {
		if err := tx.Commit(ctx); err != nil {
			return domain.ClaimedChunk{}, fmt.Errorf("audit_repo: commit claim retry tx: %w", mapAuditPGError(err))
		}
		return domain.ClaimedChunk{URLs: existing, IsRetry: true}, nil
	}

	// Step 2: check already-crawled rows for this chunk so retries never double-claim.
	var crawledCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM public.audit_frontier
		WHERE audit_id = $1 AND chunk_no = $2 AND state = 'crawled'
	`, auditID, chunkNo).Scan(&crawledCount); err != nil {
		return domain.ClaimedChunk{}, mapAuditPGError(err)
	}
	if crawledCount > 0 {
		if err := tx.Commit(ctx); err != nil {
			return domain.ClaimedChunk{}, fmt.Errorf("audit_repo: commit claim done tx: %w", mapAuditPGError(err))
		}
		return domain.ClaimedChunk{URLs: []domain.ClaimedURL{}, IsRetry: true}, nil
	}

	if limit <= 0 || pagesLeft <= 0 {
		if err := tx.Commit(ctx); err != nil {
			return domain.ClaimedChunk{}, fmt.Errorf("audit_repo: commit empty claim tx: %w", mapAuditPGError(err))
		}
		return domain.ClaimedChunk{URLs: []domain.ClaimedURL{}, IsRetry: false}, nil
	}

	effectiveLimit := limit
	if pagesLeft < effectiveLimit {
		effectiveLimit = pagesLeft
	}
	pagesLeftAfterChunk := pagesLeft - effectiveLimit

	// Step 3: atomic FRONTIER_CLAIM_SQL with Sitemap budget protection and FOR UPDATE SKIP LOCKED.
	freshRows, err := tx.Query(ctx, `
		WITH candidates AS (
			SELECT audit_id, url, depth, in_sitemap
			FROM public.audit_frontier
			WHERE audit_id = $1
			  AND state = 'pending'
			  AND (
				  in_sitemap = TRUE
				  OR depth = 0
				  OR (
					  SELECT COUNT(*)
					  FROM public.audit_frontier
					  WHERE audit_id = $1 AND state = 'pending' AND in_sitemap = TRUE
				  ) <= $2
			  )
			ORDER BY CASE source WHEN 'link' THEN 0 ELSE 1 END, seq ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE public.audit_frontier f
		SET state = 'leased', chunk_no = $4
		FROM candidates c
		WHERE f.audit_id = c.audit_id AND f.url = c.url
		RETURNING f.url, f.depth, f.in_sitemap,
		          CASE f.source WHEN 'link' THEN 0 ELSE 1 END AS source_rank,
		          f.seq
	`, auditID, pagesLeftAfterChunk, effectiveLimit, chunkNo)
	if err != nil {
		return domain.ClaimedChunk{}, mapAuditPGError(err)
	}

	type orderedClaim struct {
		item       domain.ClaimedURL
		sourceRank int
		seq        int64
	}
	ordered := make([]orderedClaim, 0)
	for freshRows.Next() {
		var row orderedClaim
		if scanErr := freshRows.Scan(&row.item.URL, &row.item.Depth, &row.item.InSitemap, &row.sourceRank, &row.seq); scanErr != nil {
			freshRows.Close()
			return domain.ClaimedChunk{}, mapAuditPGError(scanErr)
		}
		ordered = append(ordered, row)
	}
	if err := freshRows.Err(); err != nil {
		freshRows.Close()
		return domain.ClaimedChunk{}, mapAuditPGError(err)
	}
	freshRows.Close()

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

	if err := tx.Commit(ctx); err != nil {
		return domain.ClaimedChunk{}, fmt.Errorf("audit_repo: commit fresh claim tx: %w", mapAuditPGError(err))
	}
	return domain.ClaimedChunk{URLs: urls, IsRetry: false}, nil
}

// RecordBatch atomically persists one crawled sub-batch: upserts audit_pages,
// inserts audit_issues (idempotently), upserts audit_page_links, marks crawled URLs
// in audit_frontier, enqueues newly discovered URLs, and returns updated FrontierStats.
func (r *AuditRepository) RecordBatch(ctx context.Context, auditID uuid.UUID, in domain.RecordBatchInput) (domain.FrontierStats, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.FrontierStats{}, fmt.Errorf("audit_repo: begin record batch tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM public.audits WHERE id = $1 FOR SHARE`, auditID).Scan(&status); err != nil {
		return domain.FrontierStats{}, mapAuditPGError(err)
	}
	if domain.AuditStatus(status) != domain.AuditStatusRunning {
		if err := tx.Commit(ctx); err != nil {
			return domain.FrontierStats{}, fmt.Errorf("audit_repo: commit noop record batch tx: %w", mapAuditPGError(err))
		}
		return domain.FrontierStats{}, nil
	}

	batch := &pgx.Batch{}
	queued := 0

	for _, p := range in.Pages {
		cleanURL := SanitizeNUL(p.URL)
		pageID := SanitizeNUL(p.ID)
		if pageID == "" {
			pageID = domain.DeterministicAuditRowID(auditID.String(), cleanURL)
		}
		fetchClass := p.FetchClass
		if fetchClass == "" {
			fetchClass = domain.FetchClassOK
		}
		batch.Queue(`
			INSERT INTO public.audit_pages (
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
				$1, $2, $3,
				$4, $5,
				$6, $7, $8, $9,
				$10, $11, $12,
				$13, $14, $15, $16, $17, $18,
				$19,
				$20, $21,
				$22, $23,
				$24, $25, $26, $27,
				$28, $29, $30, $31,
				$32
			)
			ON CONFLICT (id) DO UPDATE SET
				url = EXCLUDED.url,
				status_code = EXCLUDED.status_code,
				redirect_url = EXCLUDED.redirect_url,
				title = EXCLUDED.title,
				meta_description = EXCLUDED.meta_description,
				canonical_url = EXCLUDED.canonical_url,
				robots_meta = EXCLUDED.robots_meta,
				og_title = EXCLUDED.og_title,
				og_description = EXCLUDED.og_description,
				og_image = EXCLUDED.og_image,
				h1_count = EXCLUDED.h1_count,
				h2_count = EXCLUDED.h2_count,
				h3_count = EXCLUDED.h3_count,
				h4_count = EXCLUDED.h4_count,
				h5_count = EXCLUDED.h5_count,
				h6_count = EXCLUDED.h6_count,
				word_count = EXCLUDED.word_count,
				images_total = EXCLUDED.images_total,
				images_missing_alt = EXCLUDED.images_missing_alt,
				internal_link_count = EXCLUDED.internal_link_count,
				external_link_count = EXCLUDED.external_link_count,
				has_structured_data = EXCLUDED.has_structured_data,
				is_indexable = EXCLUDED.is_indexable,
				x_robots_tag = EXCLUDED.x_robots_tag,
				header_canonical_url = EXCLUDED.header_canonical_url,
				crawl_depth = EXCLUDED.crawl_depth,
				in_sitemap = EXCLUDED.in_sitemap,
				content_hash = EXCLUDED.content_hash,
				fetch_class = EXCLUDED.fetch_class,
				response_time_ms = EXCLUDED.response_time_ms
		`,
			pageID, auditID, cleanURL,
			p.StatusCode, sanitizeStringPtr(p.RedirectURL),
			sanitizeStringPtr(p.Title), sanitizeStringPtr(p.MetaDescription), sanitizeStringPtr(p.CanonicalURL), sanitizeStringPtr(p.RobotsMeta),
			sanitizeStringPtr(p.OGTitle), sanitizeStringPtr(p.OGDescription), sanitizeStringPtr(p.OGImage),
			p.H1Count, p.H2Count, p.H3Count, p.H4Count, p.H5Count, p.H6Count,
			p.WordCount,
			p.ImagesTotal, p.ImagesMissingAlt,
			p.InternalLinkCount, p.ExternalLinkCount,
			p.HasStructuredData, p.IsIndexable, sanitizeStringPtr(p.XRobotsTag), sanitizeStringPtr(p.HeaderCanonicalURL),
			p.CrawlDepth, p.InSitemap, sanitizeStringPtr(p.ContentHash), string(fetchClass),
			p.ResponseTimeMs,
		)
		queued++
	}

	for _, iss := range in.Issues {
		queueInsertIssue(batch, auditID, iss)
		queued++
	}

	for _, lr := range in.Links {
		cleanTargets := make([]string, 0, len(lr.Targets))
		for _, t := range lr.Targets {
			cleanTargets = append(cleanTargets, SanitizeNUL(t))
		}
		targetsJSON, marshalErr := marshalSanitizedJSON(cleanTargets)
		if marshalErr != nil {
			return domain.FrontierStats{}, fmt.Errorf("audit_repo: marshal link targets_json: %w", marshalErr)
		}
		batch.Queue(`
			INSERT INTO public.audit_page_links (audit_id, page_id, url, targets_json)
			VALUES ($1, $2, $3, $4::jsonb)
			ON CONFLICT (audit_id, page_id) DO UPDATE
			SET url = EXCLUDED.url,
			    targets_json = EXCLUDED.targets_json
		`, auditID, SanitizeNUL(lr.PageID), SanitizeNUL(lr.URL), string(targetsJSON))
		queued++
	}

	if len(in.CrawledURLs) > 0 {
		cleanCrawled := make([]string, 0, len(in.CrawledURLs))
		for _, u := range in.CrawledURLs {
			if cu := SanitizeNUL(u); cu != "" {
				cleanCrawled = append(cleanCrawled, cu)
			}
		}
		if len(cleanCrawled) > 0 {
			batch.Queue(`
				UPDATE public.audit_frontier
				SET state = 'crawled'
				WHERE audit_id = $1 AND url = ANY($2)
			`, auditID, cleanCrawled)
			queued++
		}
	}

	if len(in.Discovered) > 0 {
		dedupURLs := make([]string, 0, len(in.Discovered))
		dedupDepths := make([]*int32, 0, len(in.Discovered))
		idxByURL := make(map[string]int, len(in.Discovered))

		for _, disc := range in.Discovered {
			cleanURL := SanitizeNUL(disc.URL)
			if cleanURL == "" {
				continue
			}
			var depth32 *int32
			if disc.Depth != nil {
				d := int32(*disc.Depth)
				depth32 = &d
			}
			if idx, exists := idxByURL[cleanURL]; exists {
				if depth32 != nil && (dedupDepths[idx] == nil || *depth32 < *dedupDepths[idx]) {
					dedupDepths[idx] = depth32
				}
				continue
			}
			idxByURL[cleanURL] = len(dedupURLs)
			dedupURLs = append(dedupURLs, cleanURL)
			dedupDepths = append(dedupDepths, depth32)
		}

		for offset := 0; offset < len(dedupURLs); offset += frontierCopyBatchSize {
			end := offset + frontierCopyBatchSize
			if end > len(dedupURLs) {
				end = len(dedupURLs)
			}
			batch.Queue(`
				INSERT INTO public.audit_frontier (audit_id, url, depth, source, in_sitemap)
				SELECT $1, u.url, u.depth, 'link', FALSE
				FROM unnest($2::text[], $3::int[]) AS u(url, depth)
				ON CONFLICT (audit_id, url) DO UPDATE
				SET source = 'link', depth = EXCLUDED.depth
				WHERE public.audit_frontier.state = 'pending'
				  AND public.audit_frontier.depth IS NULL
				  AND EXCLUDED.depth IS NOT NULL
			`, auditID, dedupURLs[offset:end], dedupDepths[offset:end])
			queued++
		}
	}

	if queued > 0 {
		br := tx.SendBatch(ctx, batch)
		for i := 0; i < queued; i++ {
			if _, execErr := br.Exec(); execErr != nil {
				_ = br.Close()
				return domain.FrontierStats{}, mapAuditPGError(execErr)
			}
		}
		if err := br.Close(); err != nil {
			return domain.FrontierStats{}, mapAuditPGError(err)
		}
	}

	stats, err := queryFrontierStats(ctx, tx, auditID)
	if err != nil {
		return domain.FrontierStats{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.FrontierStats{}, fmt.Errorf("audit_repo: commit record batch tx: %w", mapAuditPGError(err))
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
		if cu := SanitizeNUL(u); cu != "" {
			clean = append(clean, cu)
		}
	}
	if len(clean) == 0 {
		return nil
	}

	_, err := r.pool.Exec(ctx, `
		UPDATE public.audit_frontier
		SET state = 'pending', chunk_no = NULL
		WHERE audit_id = $1 AND url = ANY($2) AND state = 'leased'
	`, auditID, clean)
	return mapAuditPGError(err)
}

// GetFrontierStats returns attempted, pending, leased, and total seen frontier counts.
func (r *AuditRepository) GetFrontierStats(ctx context.Context, auditID uuid.UUID) (domain.FrontierStats, error) {
	return queryFrontierStats(ctx, r.pool, auditID)
}

// LoadFinalizeInputs loads slim pages, compressed outlink rows, and JS-shell page IDs for Phase 4.
func (r *AuditRepository) LoadFinalizeInputs(ctx context.Context, auditID uuid.UUID) ([]domain.SlimPage, []domain.AuditPageLinkRow, map[string]bool, error) {
	pageRows, err := r.pool.Query(ctx, `
		SELECT
			id, url, status_code, fetch_class, redirect_url,
			title, meta_description, canonical_url, header_canonical_url,
			content_hash, word_count, is_indexable, crawl_depth,
			in_sitemap, internal_link_count, response_time_ms
		FROM public.audit_pages
		WHERE audit_id = $1
		ORDER BY url ASC, id ASC
	`, auditID)
	if err != nil {
		return nil, nil, nil, mapAuditPGError(err)
	}
	pages := make([]domain.SlimPage, 0)
	for pageRows.Next() {
		var p domain.SlimPage
		var fetchClass string
		if scanErr := pageRows.Scan(
			&p.ID, &p.URL, &p.StatusCode, &fetchClass, &p.RedirectURL,
			&p.Title, &p.MetaDescription, &p.CanonicalURL, &p.HeaderCanonicalURL,
			&p.ContentHash, &p.WordCount, &p.IsIndexable, &p.CrawlDepth,
			&p.InSitemap, &p.InternalLinkCount, &p.ResponseTimeMs,
		); scanErr != nil {
			pageRows.Close()
			return nil, nil, nil, mapAuditPGError(scanErr)
		}
		p.FetchClass = domain.FetchClass(fetchClass)
		pages = append(pages, p)
	}
	if err := pageRows.Err(); err != nil {
		pageRows.Close()
		return nil, nil, nil, mapAuditPGError(err)
	}
	pageRows.Close()

	linkRows, err := r.pool.Query(ctx, `
		SELECT audit_id, page_id, url, targets_json
		FROM public.audit_page_links
		WHERE audit_id = $1
		ORDER BY page_id ASC
	`, auditID)
	if err != nil {
		return nil, nil, nil, mapAuditPGError(err)
	}
	links := make([]domain.AuditPageLinkRow, 0)
	for linkRows.Next() {
		var row domain.AuditPageLinkRow
		var targetsRaw []byte
		if scanErr := linkRows.Scan(&row.AuditID, &row.PageID, &row.URL, &targetsRaw); scanErr != nil {
			linkRows.Close()
			return nil, nil, nil, mapAuditPGError(scanErr)
		}
		row.Targets = make([]string, 0)
		if len(targetsRaw) > 0 {
			if unmarshalErr := json.Unmarshal(targetsRaw, &row.Targets); unmarshalErr != nil {
				linkRows.Close()
				return nil, nil, nil, fmt.Errorf("audit_repo: unmarshal targets_json for page %s: %w", row.PageID, unmarshalErr)
			}
		}
		links = append(links, row)
	}
	if err := linkRows.Err(); err != nil {
		linkRows.Close()
		return nil, nil, nil, mapAuditPGError(err)
	}
	linkRows.Close()

	shellRows, err := r.pool.Query(ctx, `
		SELECT DISTINCT page_id
		FROM public.audit_issues
		WHERE audit_id = $1
		  AND issue_type = 'javascript-rendering-suspected'
		  AND page_id IS NOT NULL
	`, auditID)
	if err != nil {
		return nil, nil, nil, mapAuditPGError(err)
	}
	shellPageIDs := make(map[string]bool)
	for shellRows.Next() {
		var pageID string
		if scanErr := shellRows.Scan(&pageID); scanErr != nil {
			shellRows.Close()
			return nil, nil, nil, mapAuditPGError(scanErr)
		}
		shellPageIDs[pageID] = true
	}
	if err := shellRows.Err(); err != nil {
		shellRows.Close()
		return nil, nil, nil, mapAuditPGError(err)
	}
	shellRows.Close()

	return pages, links, shellPageIDs, nil
}

// InsertIssuesBatch idempotently inserts finalized issues into public.audit_issues.
func (r *AuditRepository) InsertIssuesBatch(ctx context.Context, issues []domain.AuditIssue) error {
	if len(issues) == 0 {
		return nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("audit_repo: begin insert issues tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	batch := &pgx.Batch{}
	for _, iss := range issues {
		queueInsertIssue(batch, iss.AuditID, iss)
	}

	br := tx.SendBatch(ctx, batch)
	for i := 0; i < len(issues); i++ {
		if _, execErr := br.Exec(); execErr != nil {
			_ = br.Close()
			return mapAuditPGError(execErr)
		}
	}
	if err := br.Close(); err != nil {
		return mapAuditPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("audit_repo: commit insert issues tx: %w", mapAuditPGError(err))
	}
	return nil
}

// CompleteAuditAndPurgeTemp transitions a running audit to completed and atomically
// purges transient audit_frontier and audit_page_links rows in one transaction.
// Returns completed=false if the audit was already cancelled or terminal.
func (r *AuditRepository) CompleteAuditAndPurgeTemp(ctx context.Context, auditID uuid.UUID, pagesCrawled int) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("audit_repo: begin complete tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE public.audits
		SET status = 'completed',
		    current_phase = 'completed',
		    pages_crawled = $2,
		    pages_total = $2,
		    completed_at = NOW()
		WHERE id = $1 AND status = 'running'
	`, auditID, pagesCrawled)
	if err != nil {
		return false, mapAuditPGError(err)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM public.audit_frontier WHERE audit_id = $1`, auditID); err != nil {
		return false, mapAuditPGError(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM public.audit_page_links WHERE audit_id = $1`, auditID); err != nil {
		return false, mapAuditPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("audit_repo: commit complete tx: %w", mapAuditPGError(err))
	}
	return tag.RowsAffected() > 0, nil
}

// FailAudit marks a running audit as failed with structured diagnostics without overwriting terminal runs.
func (r *AuditRepository) FailAudit(ctx context.Context, auditID uuid.UUID, errCode domain.AuditErrorCode, detail, failedPhase string) error {
	if errCode == "" {
		errCode = domain.AuditErrorUnknown
	}
	var detailPtr *string
	if clean := SanitizeNUL(detail); clean != "" {
		detailPtr = &clean
	}
	var phasePtr *string
	if clean := strings.TrimSpace(SanitizeNUL(failedPhase)); clean != "" {
		phasePtr = &clean
	}

	tag, err := r.pool.Exec(ctx, `
		UPDATE public.audits
		SET status = 'failed',
		    current_phase = 'failed',
		    error_code = $2,
		    error_detail = $3,
		    failed_phase = $4,
		    completed_at = NOW()
		WHERE id = $1 AND status = 'running'
	`, auditID, string(errCode), detailPtr, phasePtr)
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.audits WHERE id = $1)`, auditID).Scan(&exists); err != nil {
			return mapAuditPGError(err)
		}
		if !exists {
			return domain.ErrNotFound
		}
	}
	return nil
}

// CancelAuditAndPurgeTemp cancels a running audit and purges transient frontier and link rows atomically.
func (r *AuditRepository) CancelAuditAndPurgeTemp(ctx context.Context, projectID, auditID uuid.UUID) (domain.Audit, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: begin cancel tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cur, err := scanAudit(tx.QueryRow(ctx, `
		SELECT `+auditSelectCols+`
		FROM public.audits
		WHERE id = $1 AND project_id = $2
		FOR UPDATE
	`, auditID, projectID))
	if err != nil {
		return domain.Audit{}, err
	}
	if cur.Status != domain.AuditStatusRunning {
		return domain.Audit{}, fmt.Errorf("%w: cannot cancel audit in status %q", domain.ErrConflict, cur.Status)
	}

	updated, err := scanAudit(tx.QueryRow(ctx, `
		UPDATE public.audits
		SET status = 'cancelled',
		    current_phase = 'cancelled',
		    error_code = 'cancelled',
		    completed_at = NOW()
		WHERE id = $1 AND project_id = $2
		RETURNING `+auditSelectCols,
		auditID, projectID,
	))
	if err != nil {
		return domain.Audit{}, err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM public.audit_frontier WHERE audit_id = $1`, auditID); err != nil {
		return domain.Audit{}, mapAuditPGError(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM public.audit_page_links WHERE audit_id = $1`, auditID); err != nil {
		return domain.Audit{}, mapAuditPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.Audit{}, fmt.Errorf("audit_repo: commit cancel tx: %w", mapAuditPGError(err))
	}
	return updated, nil
}

// DeleteAudit collects associated Lighthouse filecache keys before cascade-deleting the audit row.
func (r *AuditRepository) DeleteAudit(ctx context.Context, projectID, auditID uuid.UUID) ([]string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("audit_repo: begin delete tx: %w", mapAuditPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT id
		FROM public.audits
		WHERE id = $1 AND project_id = $2
		FOR UPDATE
	`, auditID, projectID).Scan(&exists); err != nil {
		return nil, mapAuditPGError(err)
	}

	keyRows, err := tx.Query(ctx, `
		SELECT cache_key
		FROM public.audit_lighthouse_results
		WHERE audit_id = $1
		  AND cache_key IS NOT NULL
		  AND cache_key <> ''
		ORDER BY cache_key ASC
	`, auditID)
	if err != nil {
		return nil, mapAuditPGError(err)
	}
	cacheKeys := make([]string, 0)
	for keyRows.Next() {
		var key string
		if scanErr := keyRows.Scan(&key); scanErr != nil {
			keyRows.Close()
			return nil, mapAuditPGError(scanErr)
		}
		cacheKeys = append(cacheKeys, key)
	}
	if err := keyRows.Err(); err != nil {
		keyRows.Close()
		return nil, mapAuditPGError(err)
	}
	keyRows.Close()

	if _, err := tx.Exec(ctx, `DELETE FROM public.audits WHERE id = $1 AND project_id = $2`, auditID, projectID); err != nil {
		return nil, mapAuditPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("audit_repo: commit delete tx: %w", mapAuditPGError(err))
	}
	return cacheKeys, nil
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

	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.audits WHERE project_id = $1`, projectID).Scan(&total); err != nil {
		return nil, 0, mapAuditPGError(err)
	}

	rows, err := r.pool.Query(ctx, `
		SELECT
			a.id, a.project_id, a.job_id, a.start_url, a.status, a.current_phase,
			a.pages_crawled, a.pages_total,
			a.lighthouse_total, a.lighthouse_completed, a.lighthouse_failed,
			COALESCE(ic.issue_count, 0),
			COALESCE(ic.critical_count, 0),
			COALESCE(ic.warning_count, 0),
			COALESCE(ic.info_count, 0),
			a.error_code, a.started_at, a.completed_at
		FROM public.audits a
		LEFT JOIN LATERAL (
			SELECT
				COUNT(*) AS issue_count,
				COUNT(*) FILTER (WHERE severity = 'critical') AS critical_count,
				COUNT(*) FILTER (WHERE severity = 'warning')  AS warning_count,
				COUNT(*) FILTER (WHERE severity = 'info')     AS info_count
			FROM public.audit_issues i
			WHERE i.audit_id = a.id
		) ic ON TRUE
		WHERE a.project_id = $1
		ORDER BY a.started_at DESC, a.id DESC
		LIMIT $2 OFFSET $3
	`, projectID, limit, offset)
	if err != nil {
		return nil, 0, mapAuditPGError(err)
	}
	defer rows.Close()

	items := make([]domain.AuditListItem, 0)
	for rows.Next() {
		var item domain.AuditListItem
		var status, phase string
		var errCode *string
		if scanErr := rows.Scan(
			&item.ID, &item.ProjectID, &item.JobID, &item.StartURL, &status, &phase,
			&item.PagesCrawled, &item.PagesTotal,
			&item.LighthouseTotal, &item.LighthouseCompleted, &item.LighthouseFailed,
			&item.IssueCount, &item.CriticalCount, &item.WarningCount, &item.InfoCount,
			&errCode, &item.StartedAt, &item.CompletedAt,
		); scanErr != nil {
			return nil, 0, mapAuditPGError(scanErr)
		}
		item.Status = domain.AuditStatus(status)
		item.CurrentPhase = domain.AuditPhase(phase)
		if errCode != nil {
			ec := domain.AuditErrorCode(*errCode)
			item.ErrorCode = &ec
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAuditPGError(err)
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

	groupRows, err := r.pool.Query(ctx, `
		SELECT issue_type, severity, COUNT(*) AS cnt
		FROM public.audit_issues
		WHERE audit_id = $1
		GROUP BY issue_type, severity
		ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END,
			cnt DESC,
			issue_type ASC
	`, auditID)
	if err != nil {
		return domain.AuditSummary{}, mapAuditPGError(err)
	}
	issueGroups := make([]domain.IssueGroupCount, 0)
	totalIssues := 0
	for groupRows.Next() {
		var g domain.IssueGroupCount
		var sev string
		if scanErr := groupRows.Scan(&g.IssueType, &sev, &g.Count); scanErr != nil {
			groupRows.Close()
			return domain.AuditSummary{}, mapAuditPGError(scanErr)
		}
		g.Severity = domain.IssueSeverity(sev)
		totalIssues += g.Count
		issueGroups = append(issueGroups, g)
	}
	if err := groupRows.Err(); err != nil {
		groupRows.Close()
		return domain.AuditSummary{}, mapAuditPGError(err)
	}
	groupRows.Close()

	fcRows, err := r.pool.Query(ctx, `
		SELECT fetch_class, COUNT(*), COUNT(response_time_ms), COALESCE(SUM(response_time_ms), 0)
		FROM public.audit_pages
		WHERE audit_id = $1
		GROUP BY fetch_class
	`, auditID)
	if err != nil {
		return domain.AuditSummary{}, mapAuditPGError(err)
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
			fcRows.Close()
			return domain.AuditSummary{}, mapAuditPGError(scanErr)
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
		fcRows.Close()
		return domain.AuditSummary{}, mapAuditPGError(err)
	}
	fcRows.Close()

	avgResponseMs := 0
	if measuredCount > 0 {
		avgResponseMs = int(math.Round(float64(totalResponseMs) / float64(measuredCount)))
	}

	okURLRows, err := r.pool.Query(ctx, `
		SELECT url
		FROM public.audit_pages
		WHERE audit_id = $1
		  AND status_code >= 200
		  AND status_code < 300
		ORDER BY id ASC
		LIMIT $2
	`, auditID, summaryHostSampleSize)
	if err != nil {
		return domain.AuditSummary{}, mapAuditPGError(err)
	}
	okURLs := make([]string, 0)
	for okURLRows.Next() {
		var u string
		if scanErr := okURLRows.Scan(&u); scanErr != nil {
			okURLRows.Close()
			return domain.AuditSummary{}, mapAuditPGError(scanErr)
		}
		okURLs = append(okURLs, u)
	}
	if err := okURLRows.Err(); err != nil {
		okURLRows.Close()
		return domain.AuditSummary{}, mapAuditPGError(err)
	}
	okURLRows.Close()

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
		CanonicalHost:     predominantHost(okURLs, audit.StartURL),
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

	orderBy, err := buildPagesOrderByClause(filter.Sort, filter.Order)
	if err != nil {
		return nil, 0, err
	}

	conditions := []string{"p.audit_id = $1"}
	args := []any{auditID}
	addArg := func(v any) int {
		args = append(args, v)
		return len(args)
	}

	if q := strings.TrimSpace(SanitizeNUL(filter.Query)); q != "" {
		idx := addArg("%" + escapeLike(strings.ToLower(q)) + "%")
		conditions = append(conditions, fmt.Sprintf(
			`(LOWER(p.url) LIKE $%d ESCAPE '\' OR LOWER(COALESCE(p.title, '')) LIKE $%d ESCAPE '\' OR LOWER(COALESCE(p.meta_description, '')) LIKE $%d ESCAPE '\')`,
			idx, idx, idx,
		))
	}
	if uc := strings.TrimSpace(SanitizeNUL(filter.URLContains)); uc != "" {
		idx := addArg("%" + escapeLike(strings.ToLower(uc)) + "%")
		conditions = append(conditions, fmt.Sprintf(`LOWER(p.url) LIKE $%d ESCAPE '\'`, idx))
	}
	if filter.StatusCode != nil {
		idx := addArg(*filter.StatusCode)
		conditions = append(conditions, fmt.Sprintf(`p.status_code = $%d`, idx))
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
		idx := addArg(strings.ToLower(strings.TrimSpace(filter.FetchClass)))
		conditions = append(conditions, fmt.Sprintf(`p.fetch_class = $%d`, idx))
	default:
		return nil, 0, fmt.Errorf("%w: invalid fetchClass filter %q", domain.ErrValidation, filter.FetchClass)
	}

	if filter.MinWords != nil {
		idx := addArg(*filter.MinWords)
		conditions = append(conditions, fmt.Sprintf(`p.word_count >= $%d`, idx))
	}
	if filter.MaxWords != nil {
		idx := addArg(*filter.MaxWords)
		conditions = append(conditions, fmt.Sprintf(`p.word_count <= $%d`, idx))
	}
	if filter.MinResponseMs != nil {
		idx := addArg(*filter.MinResponseMs)
		conditions = append(conditions, fmt.Sprintf(`p.response_time_ms >= $%d`, idx))
	}
	if filter.MaxResponseMs != nil {
		idx := addArg(*filter.MaxResponseMs)
		conditions = append(conditions, fmt.Sprintf(`p.response_time_ms <= $%d`, idx))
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
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.audit_pages p `+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, mapAuditPGError(err)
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
				SELECT 1 FROM public.audit_issues ai
				WHERE ai.page_id = p.id
				  AND ai.issue_type = 'missing-title'
			) AS missing_title
		FROM public.audit_pages p
		%s
		ORDER BY %s
		LIMIT $%d OFFSET $%d
	`, whereClause, orderBy, len(args)+1, len(args)+2)

	rows, err := r.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapAuditPGError(err)
	}
	defer rows.Close()

	out := make([]domain.AuditPageRow, 0)
	for rows.Next() {
		var row domain.AuditPageRow
		var fetchClass string
		if scanErr := rows.Scan(
			&row.ID, &row.URL, &row.StatusCode, &row.RedirectURL,
			&row.Title, &row.MetaDescription, &row.H1Count, &row.WordCount,
			&row.ImagesTotal, &row.ImagesMissingAlt, &fetchClass,
			&row.ResponseTimeMs, &row.IsIndexable, &row.CrawlDepth,
			&row.InSitemap, &row.InternalLinkCount, &row.MissingTitle,
		); scanErr != nil {
			return nil, 0, mapAuditPGError(scanErr)
		}
		row.FetchClass = domain.FetchClass(fetchClass)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAuditPGError(err)
	}
	return out, total, nil
}

// GetPageByID loads all 32 audit_pages columns, associated issues, and Lighthouse rows for one page.
func (r *AuditRepository) GetPageByID(ctx context.Context, projectID, auditID uuid.UUID, pageID string) (domain.AuditPage, []domain.AuditIssue, []domain.AuditLighthouseResult, error) {
	page, err := scanAuditPage(r.pool.QueryRow(ctx, `
		SELECT `+auditPageSelectCols+`
		FROM public.audit_pages p
		INNER JOIN public.audits a ON a.id = p.audit_id
		WHERE p.id = $1 AND p.audit_id = $2 AND a.project_id = $3
	`, SanitizeNUL(pageID), auditID, projectID))
	if err != nil {
		return domain.AuditPage{}, nil, nil, err
	}

	issueRows, err := r.pool.Query(ctx, `
		SELECT id, audit_id, page_id, page_url, issue_type, severity, details_json
		FROM public.audit_issues
		WHERE audit_id = $1 AND page_id = $2
		ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END,
			issue_type ASC,
			id ASC
	`, auditID, page.ID)
	if err != nil {
		return domain.AuditPage{}, nil, nil, mapAuditPGError(err)
	}
	issues := make([]domain.AuditIssue, 0)
	for issueRows.Next() {
		iss, scanErr := scanAuditIssue(issueRows)
		if scanErr != nil {
			issueRows.Close()
			return domain.AuditPage{}, nil, nil, scanErr
		}
		issues = append(issues, iss)
	}
	if err := issueRows.Err(); err != nil {
		issueRows.Close()
		return domain.AuditPage{}, nil, nil, mapAuditPGError(err)
	}
	issueRows.Close()

	lighthouse, err := r.queryLighthouseRows(ctx, auditID, domain.LighthouseFilter{PageID: page.ID})
	if err != nil {
		return domain.AuditPage{}, nil, nil, err
	}

	return page, issues, lighthouse, nil
}

// QueryLivePageLinks reads bounded inlinks and outlinks directly from transient public.audit_page_links
// while an audit is still running or before temp-table purge.
func (r *AuditRepository) QueryLivePageLinks(ctx context.Context, auditID uuid.UUID, pageID, pageURL string, limit int) (inlinks []string, outlinks []string, hasRows bool, err error) {
	if limit <= 0 {
		limit = defaultLiveLinksLimit
	}
	inlinks = make([]string, 0)
	outlinks = make([]string, 0)

	if err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM public.audit_page_links WHERE audit_id = $1)
	`, auditID).Scan(&hasRows); err != nil {
		return nil, nil, false, mapAuditPGError(err)
	}
	if !hasRows {
		return inlinks, outlinks, false, nil
	}

	var targetsRaw []byte
	qErr := r.pool.QueryRow(ctx, `
		SELECT targets_json
		FROM public.audit_page_links
		WHERE audit_id = $1 AND page_id = $2
	`, auditID, SanitizeNUL(pageID)).Scan(&targetsRaw)
	if qErr != nil && !errors.Is(qErr, pgx.ErrNoRows) {
		return nil, nil, false, mapAuditPGError(qErr)
	}
	if len(targetsRaw) > 0 {
		var parsed []string
		if unmarshalErr := json.Unmarshal(targetsRaw, &parsed); unmarshalErr != nil {
			return nil, nil, false, fmt.Errorf("audit_repo: unmarshal live outlinks: %w", unmarshalErr)
		}
		if len(parsed) > limit {
			parsed = parsed[:limit]
		}
		outlinks = parsed
	}

	cleanURL := SanitizeNUL(pageURL)
	if cleanURL != "" {
		rows, qErr := r.pool.Query(ctx, `
			SELECT url
			FROM public.audit_page_links
			WHERE audit_id = $1
			  AND url <> $2
			  AND targets_json @> jsonb_build_array($2::text)
			ORDER BY url ASC
			LIMIT $3
		`, auditID, cleanURL, limit)
		if qErr != nil {
			return nil, nil, false, mapAuditPGError(qErr)
		}
		defer rows.Close()
		for rows.Next() {
			var src string
			if scanErr := rows.Scan(&src); scanErr != nil {
				return nil, nil, false, mapAuditPGError(scanErr)
			}
			inlinks = append(inlinks, src)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, false, mapAuditPGError(err)
		}
	}

	return inlinks, outlinks, true, nil
}

// ListIssues queries public.audit_issues sorted by severity rank (critical < warning < info),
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

	conditions := []string{"audit_id = $1"}
	args := []any{auditID}
	addArg := func(v any) int {
		args = append(args, v)
		return len(args)
	}

	if it := strings.TrimSpace(SanitizeNUL(filter.IssueType)); it != "" {
		idx := addArg(it)
		conditions = append(conditions, fmt.Sprintf("issue_type = $%d", idx))
	}
	if filter.Severity != "" {
		if !filter.Severity.IsValid() {
			return nil, 0, fmt.Errorf("%w: invalid issue severity %q", domain.ErrValidation, filter.Severity)
		}
		idx := addArg(string(filter.Severity))
		conditions = append(conditions, fmt.Sprintf("severity = $%d", idx))
	}

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.audit_issues `+whereClause, args...).Scan(&total); err != nil {
		return nil, 0, mapAuditPGError(err)
	}

	listArgs := make([]any, len(args), len(args)+2)
	copy(listArgs, args)
	offset := (page - 1) * pageSize
	listArgs = append(listArgs, pageSize, offset)

	listSQL := fmt.Sprintf(`
		SELECT id, audit_id, page_id, page_url, issue_type, severity, details_json
		FROM public.audit_issues
		%s
		ORDER BY
			CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END,
			issue_type ASC,
			page_url ASC,
			id ASC
		LIMIT $%d OFFSET $%d
	`, whereClause, len(args)+1, len(args)+2)

	rows, err := r.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapAuditPGError(err)
	}
	defer rows.Close()

	out := make([]domain.AuditIssue, 0)
	for rows.Next() {
		iss, scanErr := scanAuditIssue(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, iss)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAuditPGError(err)
	}
	return out, total, nil
}

// GetLighthouse queries public.audit_lighthouse_results scoped to projectID and auditID.
func (r *AuditRepository) GetLighthouse(ctx context.Context, projectID, auditID uuid.UUID, filter domain.LighthouseFilter) ([]domain.AuditLighthouseResult, error) {
	if err := r.requireAuditOwnership(ctx, projectID, auditID); err != nil {
		return nil, err
	}
	return r.queryLighthouseRows(ctx, auditID, filter)
}

// --- Crawler credentials ---

const crawlerCredentialSelectCols = `
	id, project_id, host, provider, secret_payload_enc,
	expires_at, created_at, updated_at
`

// UpsertCrawlerCredential inserts or replaces (ON CONFLICT (project_id, host)) one
// encrypted crawler credential row, keeping the existing id on conflict.
func (r *AuditRepository) UpsertCrawlerCredential(ctx context.Context, cred domain.StoredCrawlerCredential) (domain.StoredCrawlerCredential, error) {
	host := strings.ToLower(strings.TrimSpace(SanitizeNUL(cred.Host)))
	if cred.ProjectID == uuid.Nil || host == "" {
		return domain.StoredCrawlerCredential{}, fmt.Errorf("%w: crawler credential projectId and host are required", domain.ErrValidation)
	}
	var expiresAt *time.Time
	if cred.ExpiresAt != nil {
		utc := cred.ExpiresAt.UTC()
		expiresAt = &utc
	}
	row := r.pool.QueryRow(ctx, `
		INSERT INTO public.crawler_credentials (
			project_id, host, provider, secret_payload_enc, expires_at
		)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (project_id, host) DO UPDATE
		SET provider = EXCLUDED.provider,
		    secret_payload_enc = EXCLUDED.secret_payload_enc,
		    expires_at = EXCLUDED.expires_at,
		    updated_at = NOW()
		RETURNING `+crawlerCredentialSelectCols,
		cred.ProjectID, host, SanitizeNUL(cred.Provider),
		sanitizeStringPtr(cred.SecretPayloadEnc),
		expiresAt,
	)
	return scanStoredCrawlerCredential(row)
}

// ListCrawlerCredentials returns secret-free summaries for projectID ordered by host.
func (r *AuditRepository) ListCrawlerCredentials(ctx context.Context, projectID uuid.UUID) ([]domain.CrawlerCredentialSummary, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, project_id, host, provider, created_at, expires_at
		FROM public.crawler_credentials
		WHERE project_id = $1
		ORDER BY host ASC, id ASC
	`, projectID)
	if err != nil {
		return nil, mapAuditPGError(err)
	}
	defer rows.Close()

	out := make([]domain.CrawlerCredentialSummary, 0)
	for rows.Next() {
		var s domain.CrawlerCredentialSummary
		if scanErr := rows.Scan(&s.ID, &s.ProjectID, &s.Host, &s.Provider, &s.CreatedAt, &s.ExpiresAt); scanErr != nil {
			return nil, mapAuditPGError(scanErr)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAuditPGError(err)
	}
	return out, nil
}

// GetCrawlerCredentialByHost fetches the encrypted credential for (projectID, lower(host)).
func (r *AuditRepository) GetCrawlerCredentialByHost(ctx context.Context, projectID uuid.UUID, host string) (domain.StoredCrawlerCredential, error) {
	cleanHost := strings.ToLower(strings.TrimSpace(SanitizeNUL(host)))
	if cleanHost == "" {
		return domain.StoredCrawlerCredential{}, domain.ErrNotFound
	}
	row := r.pool.QueryRow(ctx, `
		SELECT `+crawlerCredentialSelectCols+`
		FROM public.crawler_credentials
		WHERE project_id = $1 AND host = $2
	`, projectID, cleanHost)
	return scanStoredCrawlerCredential(row)
}

// DeleteCrawlerCredential removes credentialID scoped to projectID (ErrNotFound otherwise).
func (r *AuditRepository) DeleteCrawlerCredential(ctx context.Context, projectID, credentialID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM public.crawler_credentials
		WHERE id = $1 AND project_id = $2
	`, credentialID, projectID)
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// --- Phase 3 Lighthouse persistence ---

// ListLighthouseCandidates returns crawled 2xx "ok" pages ordered by crawl_depth ASC NULLS LAST, url ASC.
func (r *AuditRepository) ListLighthouseCandidates(ctx context.Context, auditID uuid.UUID) ([]domain.LighthouseCandidatePage, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, url, status_code, fetch_class, crawl_depth
		FROM public.audit_pages
		WHERE audit_id = $1
		  AND fetch_class = 'ok'
		  AND status_code BETWEEN 200 AND 299
		ORDER BY crawl_depth ASC NULLS LAST, url ASC
	`, auditID)
	if err != nil {
		return nil, mapAuditPGError(err)
	}
	defer rows.Close()

	out := make([]domain.LighthouseCandidatePage, 0)
	for rows.Next() {
		var p domain.LighthouseCandidatePage
		var fetchClass string
		if scanErr := rows.Scan(&p.ID, &p.URL, &p.StatusCode, &fetchClass, &p.CrawlDepth); scanErr != nil {
			return nil, mapAuditPGError(scanErr)
		}
		p.FetchClass = domain.FetchClass(fetchClass)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAuditPGError(err)
	}
	return out, nil
}

// UpsertLighthouseResult inserts or replaces the (audit_id, page_id, strategy) Lighthouse row
// only while the audit is running; writes against a terminal audit are silent no-ops.
// An empty res.ID defaults to DeterministicAuditRowID(auditID, pageID, strategy).
func (r *AuditRepository) UpsertLighthouseResult(ctx context.Context, res domain.AuditLighthouseResult) error {
	pageID := strings.TrimSpace(SanitizeNUL(res.PageID))
	strategy := strings.ToLower(strings.TrimSpace(SanitizeNUL(res.Strategy)))
	if res.AuditID == uuid.Nil || pageID == "" {
		return fmt.Errorf("%w: lighthouse result auditId and pageId are required", domain.ErrValidation)
	}
	if strategy != "mobile" && strategy != "desktop" {
		return fmt.Errorf("%w: invalid lighthouse strategy %q", domain.ErrValidation, res.Strategy)
	}
	id := strings.TrimSpace(SanitizeNUL(res.ID))
	if id == "" {
		id = domain.DeterministicAuditRowID(res.AuditID.String(), pageID, strategy)
	}

	tag, err := r.pool.Exec(ctx, `
		INSERT INTO public.audit_lighthouse_results (
			id, audit_id, page_id, strategy,
			performance_score, accessibility_score, best_practices_score, seo_score,
			lcp_ms, cls, inp_ms, ttfb_ms,
			error_message, cache_key, payload_size_bytes
		)
		SELECT $1::text, $2::uuid, $3::text, $4::text,
		       $5::integer, $6::integer, $7::integer, $8::integer,
		       $9::real, $10::real, $11::real, $12::real,
		       $13::text, $14::text, $15::integer
		WHERE EXISTS (SELECT 1 FROM public.audits WHERE id = $2 AND status = 'running')
		ON CONFLICT (audit_id, page_id, strategy) DO UPDATE
		SET performance_score = EXCLUDED.performance_score,
		    accessibility_score = EXCLUDED.accessibility_score,
		    best_practices_score = EXCLUDED.best_practices_score,
		    seo_score = EXCLUDED.seo_score,
		    lcp_ms = EXCLUDED.lcp_ms,
		    cls = EXCLUDED.cls,
		    inp_ms = EXCLUDED.inp_ms,
		    ttfb_ms = EXCLUDED.ttfb_ms,
		    error_message = EXCLUDED.error_message,
		    cache_key = EXCLUDED.cache_key,
		    payload_size_bytes = EXCLUDED.payload_size_bytes
	`,
		id, res.AuditID, pageID, strategy,
		res.PerformanceScore, res.AccessibilityScore, res.BestPracticesScore, res.SEOScore,
		res.LCPMs, res.CLS, res.INPMs, res.TTFBMs,
		sanitizeStringPtr(res.ErrorMessage), sanitizeStringPtr(res.CacheKey), res.PayloadSizeBytes,
	)
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return r.requireAuditExists(ctx, res.AuditID)
	}
	return nil
}

// UpdateLighthouseProgress updates Phase 3 Lighthouse counters only while the audit is running.
func (r *AuditRepository) UpdateLighthouseProgress(ctx context.Context, auditID uuid.UUID, lhTotal, lhCompleted, lhFailed int) error {
	if lhTotal < 0 || lhCompleted < 0 || lhFailed < 0 {
		return fmt.Errorf("%w: lighthouse progress counters must be non-negative", domain.ErrValidation)
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.audits
		SET lighthouse_total = $2,
		    lighthouse_completed = $3,
		    lighthouse_failed = $4
		WHERE id = $1 AND status = 'running'
	`, auditID, lhTotal, lhCompleted, lhFailed)
	if err != nil {
		return mapAuditPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return r.requireAuditExists(ctx, auditID)
	}
	return nil
}

// GetLighthouseResultByID fetches one Lighthouse row scoped to projectID and auditID.
func (r *AuditRepository) GetLighthouseResultByID(ctx context.Context, projectID, auditID uuid.UUID, resultID string) (domain.AuditLighthouseResult, error) {
	if err := r.requireAuditOwnership(ctx, projectID, auditID); err != nil {
		return domain.AuditLighthouseResult{}, err
	}
	row := r.pool.QueryRow(ctx, `
		SELECT `+lighthouseSelectCols+`
		FROM public.audit_lighthouse_results lr
		LEFT JOIN public.audit_pages p ON p.id = lr.page_id
		WHERE lr.audit_id = $1 AND lr.id = $2
	`, auditID, strings.TrimSpace(SanitizeNUL(resultID)))
	res, err := scanLighthouseResult(row)
	if err != nil {
		return domain.AuditLighthouseResult{}, mapAuditPGError(err)
	}
	return res, nil
}

// --- Internal query and scan helpers ---

const lighthouseSelectCols = `
	lr.id, lr.audit_id, lr.page_id, COALESCE(p.url, ''),
	lr.strategy,
	lr.performance_score, lr.accessibility_score, lr.best_practices_score, lr.seo_score,
	lr.lcp_ms, lr.cls, lr.inp_ms, lr.ttfb_ms,
	lr.error_message, lr.cache_key, lr.payload_size_bytes
`

func scanLighthouseResult(row pgx.Row) (domain.AuditLighthouseResult, error) {
	var res domain.AuditLighthouseResult
	err := row.Scan(
		&res.ID, &res.AuditID, &res.PageID, &res.PageURL,
		&res.Strategy,
		&res.PerformanceScore, &res.AccessibilityScore, &res.BestPracticesScore, &res.SEOScore,
		&res.LCPMs, &res.CLS, &res.INPMs, &res.TTFBMs,
		&res.ErrorMessage, &res.CacheKey, &res.PayloadSizeBytes,
	)
	return res, err
}

func scanStoredCrawlerCredential(row pgx.Row) (domain.StoredCrawlerCredential, error) {
	var c domain.StoredCrawlerCredential
	if err := row.Scan(
		&c.ID, &c.ProjectID, &c.Host, &c.Provider, &c.SecretPayloadEnc,
		&c.ExpiresAt, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return domain.StoredCrawlerCredential{}, mapAuditPGError(err)
	}
	return c, nil
}

func (r *AuditRepository) requireAuditExists(ctx context.Context, auditID uuid.UUID) error {
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.audits WHERE id = $1)`, auditID).Scan(&exists); err != nil {
		return mapAuditPGError(err)
	}
	if !exists {
		return domain.ErrNotFound
	}
	return nil
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func queryFrontierStats(ctx context.Context, q rowQuerier, auditID uuid.UUID) (domain.FrontierStats, error) {
	var stats domain.FrontierStats
	err := q.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE state = 'crawled') AS attempted,
			COUNT(*) FILTER (WHERE state = 'pending') AS pending,
			COUNT(*) FILTER (WHERE state = 'leased')  AS leased,
			COUNT(*) AS seen
		FROM public.audit_frontier
		WHERE audit_id = $1
	`, auditID).Scan(&stats.Attempted, &stats.Pending, &stats.Leased, &stats.Seen)
	if err != nil {
		return domain.FrontierStats{}, mapAuditPGError(err)
	}
	return stats, nil
}

func (r *AuditRepository) requireAuditOwnership(ctx context.Context, projectID, auditID uuid.UUID) error {
	var exists bool
	if err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.audits WHERE id = $1 AND project_id = $2
		)
	`, auditID, projectID).Scan(&exists); err != nil {
		return mapAuditPGError(err)
	}
	if !exists {
		return domain.ErrNotFound
	}
	return nil
}

func (r *AuditRepository) queryLighthouseRows(ctx context.Context, auditID uuid.UUID, filter domain.LighthouseFilter) ([]domain.AuditLighthouseResult, error) {
	conditions := []string{"lr.audit_id = $1"}
	args := []any{auditID}
	addArg := func(v any) int {
		args = append(args, v)
		return len(args)
	}

	if pid := strings.TrimSpace(SanitizeNUL(filter.PageID)); pid != "" {
		idx := addArg(pid)
		conditions = append(conditions, fmt.Sprintf("lr.page_id = $%d", idx))
	}
	if strat := strings.ToLower(strings.TrimSpace(SanitizeNUL(filter.Strategy))); strat != "" {
		if strat != "mobile" && strat != "desktop" {
			return nil, fmt.Errorf("%w: invalid lighthouse strategy %q", domain.ErrValidation, filter.Strategy)
		}
		idx := addArg(strat)
		conditions = append(conditions, fmt.Sprintf("lr.strategy = $%d", idx))
	}

	query := fmt.Sprintf(`
		SELECT `+lighthouseSelectCols+`
		FROM public.audit_lighthouse_results lr
		LEFT JOIN public.audit_pages p ON p.id = lr.page_id
		WHERE %s
		ORDER BY COALESCE(p.url, '') ASC, lr.strategy ASC, lr.id ASC
	`, strings.Join(conditions, " AND "))

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, mapAuditPGError(err)
	}
	defer rows.Close()

	out := make([]domain.AuditLighthouseResult, 0)
	for rows.Next() {
		res, scanErr := scanLighthouseResult(rows)
		if scanErr != nil {
			return nil, mapAuditPGError(scanErr)
		}
		out = append(out, res)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAuditPGError(err)
	}
	return out, nil
}

func queueInsertIssue(batch *pgx.Batch, defaultAuditID uuid.UUID, iss domain.AuditIssue) {
	aid := iss.AuditID
	if aid == uuid.Nil {
		aid = defaultAuditID
	}
	cleanPageURL := SanitizeNUL(iss.PageURL)
	cleanType := SanitizeNUL(iss.IssueType)
	id := SanitizeNUL(iss.ID)
	if id == "" {
		id = domain.DeterministicAuditRowID(aid.String(), cleanPageURL, cleanType, "")
	}
	sev := iss.Severity
	if sev == "" {
		sev = domain.IssueSeverityInfo
	}

	var detailsArg *string
	cleanedDetails := bytes.TrimSpace(SanitizeNULJSON(iss.DetailsJSON))
	if len(cleanedDetails) > 0 && !bytes.Equal(cleanedDetails, []byte("null")) {
		s := string(cleanedDetails)
		detailsArg = &s
	}

	batch.Queue(`
		INSERT INTO public.audit_issues (
			id, audit_id, page_id, page_url, issue_type, severity, details_json
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)
		ON CONFLICT (id) DO NOTHING
	`, id, aid, sanitizeStringPtr(iss.PageID), cleanPageURL, cleanType, string(sev), detailsArg)
}

func scanAudit(row pgx.Row) (domain.Audit, error) {
	var a domain.Audit
	var status, phase string
	var cfgRaw, throttleRaw []byte
	var errCode *string

	if err := row.Scan(
		&a.ID, &a.ProjectID, &a.JobID, &a.StartURL, &status, &cfgRaw,
		&a.RobotsTxt, &throttleRaw, &a.PagesCrawled, &a.PagesTotal,
		&a.LighthouseTotal, &a.LighthouseCompleted, &a.LighthouseFailed,
		&phase, &errCode, &a.ErrorDetail, &a.FailedPhase,
		&a.StartedAt, &a.CompletedAt,
	); err != nil {
		return domain.Audit{}, mapAuditPGError(err)
	}

	a.Status = domain.AuditStatus(status)
	a.CurrentPhase = domain.AuditPhase(phase)
	if errCode != nil {
		ec := domain.AuditErrorCode(*errCode)
		a.ErrorCode = &ec
	}
	if len(cfgRaw) > 0 {
		if err := json.Unmarshal(cfgRaw, &a.Config); err != nil {
			return domain.Audit{}, fmt.Errorf("audit_repo: unmarshal config_json: %w", err)
		}
	}
	if len(throttleRaw) > 0 && !bytes.Equal(bytes.TrimSpace(throttleRaw), []byte("null")) {
		var ts domain.CrawlThrottleState
		if err := json.Unmarshal(throttleRaw, &ts); err != nil {
			return domain.Audit{}, fmt.Errorf("audit_repo: unmarshal throttle_state_json: %w", err)
		}
		a.ThrottleState = &ts
	}
	return a, nil
}

func scanAuditPage(row pgx.Row) (domain.AuditPage, error) {
	var p domain.AuditPage
	var fetchClass string
	if err := row.Scan(
		&p.ID, &p.AuditID, &p.URL,
		&p.StatusCode, &p.RedirectURL,
		&p.Title, &p.MetaDescription, &p.CanonicalURL, &p.RobotsMeta,
		&p.OGTitle, &p.OGDescription, &p.OGImage,
		&p.H1Count, &p.H2Count, &p.H3Count, &p.H4Count, &p.H5Count, &p.H6Count,
		&p.WordCount,
		&p.ImagesTotal, &p.ImagesMissingAlt,
		&p.InternalLinkCount, &p.ExternalLinkCount,
		&p.HasStructuredData, &p.IsIndexable, &p.XRobotsTag, &p.HeaderCanonicalURL,
		&p.CrawlDepth, &p.InSitemap, &p.ContentHash, &fetchClass,
		&p.ResponseTimeMs,
	); err != nil {
		return domain.AuditPage{}, mapAuditPGError(err)
	}
	p.FetchClass = domain.FetchClass(fetchClass)
	return p, nil
}

func scanAuditIssue(row pgx.Row) (domain.AuditIssue, error) {
	var iss domain.AuditIssue
	var sev string
	var detailsRaw []byte
	if err := row.Scan(
		&iss.ID, &iss.AuditID, &iss.PageID, &iss.PageURL,
		&iss.IssueType, &sev, &detailsRaw,
	); err != nil {
		return domain.AuditIssue{}, mapAuditPGError(err)
	}
	iss.Severity = domain.IssueSeverity(sev)
	if len(detailsRaw) > 0 {
		cp := make(json.RawMessage, len(detailsRaw))
		copy(cp, detailsRaw)
		iss.DetailsJSON = cp
	}
	return iss, nil
}

func buildPagesOrderByClause(sortCol, orderDir string) (string, error) {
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

func predominantHost(okURLs []string, startURL string) string {
	counts := make(map[string]int)
	for _, raw := range okURLs {
		host := hostnameOf(raw)
		if host != "" {
			counts[host]++
		}
	}
	best := hostnameOf(startURL)
	bestCount := 0
	for host, cnt := range counts {
		if cnt > bestCount || (cnt == bestCount && bestCount > 0 && host < best) {
			best = host
			bestCount = cnt
		}
	}
	return best
}

func hostnameOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw
	}
	return strings.ToLower(u.Hostname())
}

func escapeLike(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(v)
}

func sanitizeStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	clean := SanitizeNUL(*s)
	return &clean
}

func marshalSanitizedJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return SanitizeNULJSON(raw), nil
}

func mapAuditPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: %s", domain.ErrConflict, pgErr.Message)
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: %s", domain.ErrNotFound, pgErr.Message)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: %s", domain.ErrValidation, pgErr.Message)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
}
