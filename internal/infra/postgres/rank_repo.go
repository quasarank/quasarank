package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

// rankConfigSelectPG reads next_check_at from the linked schedule row, which the
// scheduler advances after every run; the stored column is the fallback (and the
// D8 recovery anchor) when no schedule row exists.
const rankConfigSelectPG = `
	c.id, c.project_id, c.domain, c.country_code, c.location_code, c.language_code, c.location_name,
	c.devices, c.serp_depth, c.schedule_interval, c.schedule_id, c.schedule_timezone, c.is_active,
	c.last_successful_run_at, COALESCE(s.next_run_at, c.next_check_at), c.last_skip_reason, c.created_at, c.updated_at, s.cron_expr`

const rankConfigFromPG = `
	FROM public.rank_tracking_configs c
	LEFT JOIN public.schedules s ON s.id = c.schedule_id`

const rankKeywordColsPG = `id, config_id, project_id, keyword, match_case, search_volume,
	keyword_difficulty, cpc, metrics_fetched_at, pinned_at, created_at`

const rankKeywordOrderPG = `ORDER BY pinned_at DESC NULLS LAST, created_at ASC, id ASC`

const rankRunColsPG = `r.id, r.config_id, r.project_id, r.job_id, r.trigger, r.status,
	r.keywords_total, r.keywords_checked, r.is_subset_run,
	r.estimated_cost_usd::double precision, r.actual_cost_usd::double precision,
	r.error_message, r.started_at, r.completed_at`

const rankSnapshotColsPG = `s.id, s.run_id, s.config_id, s.project_id, s.keyword_id, s.keyword,
	s.device, s.position, s.url, s.serp_features, s.checked_at`

// rankFinishedSnapshotsPG joins snapshots to finished runs of config $1.
const rankFinishedSnapshotsPG = `
	FROM public.rank_snapshots s
	JOIN public.rank_check_runs r ON r.id = s.run_id
	WHERE s.config_id = $1 AND r.status IN ('completed', 'partial')`

// RankRepository implements rank.Repository over PostgreSQL public.rank_*.
type RankRepository struct {
	pool *pgxpool.Pool
}

var _ rank.Repository = (*RankRepository)(nil)

// NewRankRepository constructs a PostgreSQL-backed rank.Repository.
func NewRankRepository(pool *pgxpool.Pool) rank.Repository {
	return &RankRepository{pool: pool}
}

// rankErrNounPG names rank tracking in mapRepoPGError constraint messages.
const rankErrNounPG = "rank tracking"

func rankNowOr(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func rankRoundCostPtr(x *float64) *float64 {
	if x == nil {
		return nil
	}
	v := rank.RoundCostUSD(*x)
	return &v
}

func rankUTCPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func rankFeaturesJSON(features []string) (string, error) {
	clean := make([]string, 0, len(features))
	for _, f := range features {
		clean = append(clean, domain.SanitizeNUL(f))
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return "", fmt.Errorf("%w: encode serp_features: %v", domain.ErrValidation, err)
	}
	return string(domain.SanitizeNULJSON(raw)), nil
}

func scanRankConfigPG(row pgx.Row, extra ...any) (rank.Config, error) {
	var c rank.Config
	dest := []any{
		&c.ID, &c.ProjectID, &c.Domain, &c.CountryCode, &c.LocationCode, &c.LanguageCode, &c.LocationName,
		&c.Devices, &c.SERPDepth, &c.ScheduleInterval, &c.ScheduleID, &c.ScheduleTimezone, &c.IsActive,
		&c.LastSuccessfulRunAt, &c.NextCheckAt, &c.LastSkipReason, &c.CreatedAt, &c.UpdatedAt, &c.CronExpr,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return rank.Config{}, err
	}
	c.LastSuccessfulRunAt = rankUTCPtr(c.LastSuccessfulRunAt)
	c.NextCheckAt = rankUTCPtr(c.NextCheckAt)
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, nil
}

func scanRankKeywordPG(row pgx.Row) (rank.Keyword, error) {
	var k rank.Keyword
	if err := row.Scan(
		&k.ID, &k.ConfigID, &k.ProjectID, &k.Keyword, &k.MatchCase, &k.SearchVolume,
		&k.KeywordDifficulty, &k.CPC, &k.MetricsFetchedAt, &k.PinnedAt, &k.CreatedAt,
	); err != nil {
		return rank.Keyword{}, err
	}
	k.MetricsFetchedAt = rankUTCPtr(k.MetricsFetchedAt)
	k.PinnedAt = rankUTCPtr(k.PinnedAt)
	k.CreatedAt = k.CreatedAt.UTC()
	return k, nil
}

func scanRankRunPG(row pgx.Row) (rank.Run, error) {
	var r rank.Run
	if err := row.Scan(
		&r.ID, &r.ConfigID, &r.ProjectID, &r.JobID, &r.Trigger, &r.Status,
		&r.KeywordsTotal, &r.KeywordsChecked, &r.IsSubsetRun,
		&r.EstimatedCostUSD, &r.ActualCostUSD,
		&r.ErrorMessage, &r.StartedAt, &r.CompletedAt,
	); err != nil {
		return rank.Run{}, err
	}
	r.StartedAt = r.StartedAt.UTC()
	r.CompletedAt = rankUTCPtr(r.CompletedAt)
	return r, nil
}

func scanRankSnapshotPG(row pgx.Row) (rank.Snapshot, error) {
	var (
		s        rank.Snapshot
		features []byte
	)
	if err := row.Scan(
		&s.ID, &s.RunID, &s.ConfigID, &s.ProjectID, &s.KeywordID, &s.Keyword,
		&s.Device, &s.Position, &s.URL, &features, &s.CheckedAt,
	); err != nil {
		return rank.Snapshot{}, err
	}
	s.SERPFeatures = []string{}
	if len(features) > 0 {
		if err := json.Unmarshal(features, &s.SERPFeatures); err != nil {
			return rank.Snapshot{}, fmt.Errorf("%w: decode serp_features: %v", domain.ErrDatabase, err)
		}
	}
	s.CheckedAt = s.CheckedAt.UTC()
	return s, nil
}

func collectRankRowsPG[T any](rows pgx.Rows, scan func(pgx.Row) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, mapRepoPGError(rankErrNounPG, err, "")
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Configs
// ---------------------------------------------------------------------------

// InsertOrReactivateConfig inserts cfg or reactivates the archived row with the same tuple.
func (r *RankRepository) InsertOrReactivateConfig(ctx context.Context, cfg rank.Config, maxActive int) (rank.Config, bool, error) {
	if maxActive <= 0 {
		maxActive = rank.MaxConfigsPerProject
	}
	now := rankNowOr(cfg.UpdatedAt)
	createdAt := rankNowOr(cfg.CreatedAt)
	dom := domain.SanitizeNUL(cfg.Domain)
	lang := domain.SanitizeNUL(cfg.LanguageCode)
	loc := sanitizeOptionalPG(cfg.LocationName)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the project row so the active-config cap is enforced under concurrency.
	// FOR NO KEY UPDATE serializes concurrent config creates for the project without
	// blocking unrelated FK inserts, which only take FOR KEY SHARE on the project.
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM public.projects WHERE id = $1 FOR NO KEY UPDATE`, cfg.ProjectID).Scan(&one); err != nil {
		return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "project not found")
	}

	var (
		existingID     uuid.UUID
		existingActive bool
		found          = true
	)
	err = tx.QueryRow(ctx, `
		SELECT id, is_active FROM public.rank_tracking_configs
		WHERE project_id = $1 AND domain = $2 AND location_code = $3 AND language_code = $4
		  AND location_name IS NOT DISTINCT FROM $5
		FOR UPDATE
	`, cfg.ProjectID, dom, cfg.LocationCode, lang, loc).Scan(&existingID, &existingActive)
	if errors.Is(err, pgx.ErrNoRows) {
		found = false
	} else if err != nil {
		return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "")
	}
	if found && existingActive {
		return rank.Config{}, false, fmt.Errorf("%w: an active rank tracker already exists for this domain and market", domain.ErrConflict)
	}

	var active int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.rank_tracking_configs WHERE project_id = $1 AND is_active
	`, cfg.ProjectID).Scan(&active); err != nil {
		return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "")
	}
	if active >= maxActive {
		return rank.Config{}, false, fmt.Errorf("%w: project already has %d active rank trackers (max %d)", domain.ErrValidation, active, maxActive)
	}

	id := existingID
	if found {
		if _, err := tx.Exec(ctx, `
			UPDATE public.rank_tracking_configs SET
				country_code = $2, devices = $3, serp_depth = $4, schedule_interval = $5,
				schedule_timezone = $6, is_active = TRUE, last_skip_reason = NULL, updated_at = $7
			WHERE id = $1
		`, id, domain.SanitizeNUL(cfg.CountryCode), domain.SanitizeNUL(cfg.Devices), cfg.SERPDepth,
			domain.SanitizeNUL(cfg.ScheduleInterval), domain.SanitizeNUL(cfg.ScheduleTimezone), now); err != nil {
			return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
		}
	} else {
		id = cfg.ID
		if id == uuid.Nil {
			id = uuid.New()
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.rank_tracking_configs (
				id, project_id, domain, country_code, location_code, language_code, location_name,
				devices, serp_depth, schedule_interval, schedule_id, schedule_timezone, is_active,
				last_successful_run_at, next_check_at, last_skip_reason, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, TRUE, NULL, $13, NULL, $14, $15)
		`, id, cfg.ProjectID, dom, domain.SanitizeNUL(cfg.CountryCode), cfg.LocationCode, lang, loc,
			domain.SanitizeNUL(cfg.Devices), cfg.SERPDepth, domain.SanitizeNUL(cfg.ScheduleInterval), cfg.ScheduleID,
			domain.SanitizeNUL(cfg.ScheduleTimezone), rankUTCPtr(cfg.NextCheckAt), createdAt, now); err != nil {
			return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "project or schedule not found")
		}
	}

	out, err := scanRankConfigPG(tx.QueryRow(ctx, `SELECT `+rankConfigSelectPG+rankConfigFromPG+` WHERE c.id = $1`, id))
	if err != nil {
		return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	if err := tx.Commit(ctx); err != nil {
		return rank.Config{}, false, mapRepoPGError(rankErrNounPG, err, "")
	}
	return out, found, nil
}

// GetConfig returns the project-scoped config, archived rows included.
func (r *RankRepository) GetConfig(ctx context.Context, projectID, configID uuid.UUID) (rank.Config, error) {
	c, err := scanRankConfigPG(r.pool.QueryRow(ctx, `SELECT `+rankConfigSelectPG+rankConfigFromPG+`
		WHERE c.id = $1 AND c.project_id = $2`, configID, projectID))
	if err != nil {
		return rank.Config{}, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	return c, nil
}

// ListActiveConfigs returns active configs oldest first with keyword counts.
func (r *RankRepository) ListActiveConfigs(ctx context.Context, projectID uuid.UUID) ([]rank.ConfigSummary, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+rankConfigSelectPG+`,
			(SELECT COUNT(*) FROM public.rank_tracking_keywords k WHERE k.config_id = c.id)
		`+rankConfigFromPG+`
		WHERE c.project_id = $1 AND c.is_active
		ORDER BY c.created_at ASC, c.id ASC
	`, projectID)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, func(row pgx.Row) (rank.ConfigSummary, error) {
		var n int
		c, err := scanRankConfigPG(row, &n)
		if err != nil {
			return rank.ConfigSummary{}, err
		}
		return rank.ConfigSummary{Config: c, KeywordCount: n}, nil
	})
}

// CountActiveConfigs counts the project's active configs.
func (r *RankRepository) CountActiveConfigs(ctx context.Context, projectID uuid.UUID) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.rank_tracking_configs WHERE project_id = $1 AND is_active
	`, projectID).Scan(&n); err != nil {
		return 0, mapRepoPGError(rankErrNounPG, err, "")
	}
	return n, nil
}

// UpdateConfig writes the editable settings of the project-scoped row; never is_active.
func (r *RankRepository) UpdateConfig(ctx context.Context, cfg rank.Config) (rank.Config, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.rank_tracking_configs SET
			domain = $3, country_code = $4, location_code = $5, language_code = $6, location_name = $7,
			devices = $8, serp_depth = $9, schedule_interval = $10, schedule_timezone = $11,
			updated_at = $12
		WHERE id = $1 AND project_id = $2
	`, cfg.ID, cfg.ProjectID, domain.SanitizeNUL(cfg.Domain), domain.SanitizeNUL(cfg.CountryCode), cfg.LocationCode,
		domain.SanitizeNUL(cfg.LanguageCode), sanitizeOptionalPG(cfg.LocationName), domain.SanitizeNUL(cfg.Devices),
		cfg.SERPDepth, domain.SanitizeNUL(cfg.ScheduleInterval), domain.SanitizeNUL(cfg.ScheduleTimezone),
		rankNowOr(cfg.UpdatedAt))
	if err != nil {
		return rank.Config{}, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	if tag.RowsAffected() == 0 {
		return rank.Config{}, fmt.Errorf("%w: rank tracker not found", domain.ErrNotFound)
	}
	return r.GetConfig(ctx, cfg.ProjectID, cfg.ID)
}

// SetScheduleLink writes schedule_id and next_check_at exactly.
func (r *RankRepository) SetScheduleLink(ctx context.Context, configID uuid.UUID, scheduleID *uuid.UUID, nextCheckAt *time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.rank_tracking_configs SET schedule_id = $2, next_check_at = $3, updated_at = $4 WHERE id = $1
	`, configID, scheduleID, rankUTCPtr(nextCheckAt), time.Now().UTC())
	return rankAffectedPG(tag, err, "rank tracker or schedule not found")
}

// ArchiveConfig deactivates the config and disables its schedule in one transaction.
func (r *RankRepository) ArchiveConfig(ctx context.Context, projectID, configID uuid.UUID) error {
	now := time.Now().UTC()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return mapRepoPGError(rankErrNounPG, err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var scheduleID *uuid.UUID
	if err := tx.QueryRow(ctx, `
		UPDATE public.rank_tracking_configs SET is_active = FALSE, updated_at = $3
		WHERE id = $1 AND project_id = $2
		RETURNING schedule_id
	`, configID, projectID, now).Scan(&scheduleID); err != nil {
		return mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	if scheduleID != nil {
		if _, err := tx.Exec(ctx, `UPDATE public.schedules SET enabled = FALSE, updated_at = $2 WHERE id = $1`, *scheduleID, now); err != nil {
			return mapRepoPGError(rankErrNounPG, err, "")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return mapRepoPGError(rankErrNounPG, err, "")
	}
	return nil
}

// DeleteConfig deletes the config and its schedule in one transaction.
func (r *RankRepository) DeleteConfig(ctx context.Context, projectID, configID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return mapRepoPGError(rankErrNounPG, err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var scheduleID *uuid.UUID
	if err := tx.QueryRow(ctx, `
		DELETE FROM public.rank_tracking_configs WHERE id = $1 AND project_id = $2 RETURNING schedule_id
	`, configID, projectID).Scan(&scheduleID); err != nil {
		return mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	if scheduleID != nil {
		if _, err := tx.Exec(ctx, `DELETE FROM public.schedules WHERE id = $1`, *scheduleID); err != nil {
			return mapRepoPGError(rankErrNounPG, err, "")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return mapRepoPGError(rankErrNounPG, err, "")
	}
	return nil
}

// SetSkipReason writes last_skip_reason exactly.
func (r *RankRepository) SetSkipReason(ctx context.Context, configID uuid.UUID, reason *string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.rank_tracking_configs SET last_skip_reason = $2, updated_at = $3 WHERE id = $1
	`, configID, sanitizeOptionalPG(reason), time.Now().UTC())
	return rankAffectedPG(tag, err, "rank tracker not found")
}

// MarkConfigSucceeded records a successful run and clears the skip reason.
func (r *RankRepository) MarkConfigSucceeded(ctx context.Context, configID uuid.UUID, at time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.rank_tracking_configs
		SET last_successful_run_at = $2, last_skip_reason = NULL, updated_at = $3
		WHERE id = $1
	`, configID, at.UTC(), time.Now().UTC())
	return rankAffectedPG(tag, err, "rank tracker not found")
}

func rankAffectedPG(tag pgconn.CommandTag, err error, notFoundMsg string) error {
	if err != nil {
		return mapRepoPGError(rankErrNounPG, err, notFoundMsg)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, notFoundMsg)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Keywords
// ---------------------------------------------------------------------------

// ListKeywords returns the config's keywords in pin order.
func (r *RankRepository) ListKeywords(ctx context.Context, configID uuid.UUID) ([]rank.Keyword, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+rankKeywordColsPG+` FROM public.rank_tracking_keywords
		WHERE config_id = $1 `+rankKeywordOrderPG, configID)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, scanRankKeywordPG)
}

// GetKeywordsByIDs returns the listed keywords of configID in pin order.
func (r *RankRepository) GetKeywordsByIDs(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]rank.Keyword, error) {
	if len(ids) == 0 {
		return []rank.Keyword{}, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT `+rankKeywordColsPG+` FROM public.rank_tracking_keywords
		WHERE config_id = $1 AND id = ANY($2) `+rankKeywordOrderPG, configID, ids)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, scanRankKeywordPG)
}

// CountKeywords counts the config's tracked keywords.
func (r *RankRepository) CountKeywords(ctx context.Context, configID uuid.UUID) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.rank_tracking_keywords WHERE config_id = $1`, configID).Scan(&n); err != nil {
		return 0, mapRepoPGError(rankErrNounPG, err, "")
	}
	return n, nil
}

// InsertKeywords inserts keywords, skipping (config_id, keyword) conflicts.
func (r *RankRepository) InsertKeywords(ctx context.Context, projectID, configID uuid.UUID, keywords []rank.NewKeyword) ([]rank.Keyword, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var one int
	if err := tx.QueryRow(ctx, `
		SELECT 1 FROM public.rank_tracking_configs WHERE id = $1 AND project_id = $2
	`, configID, projectID).Scan(&one); err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	if len(keywords) == 0 {
		return []rank.Keyword{}, nil
	}

	now := time.Now().UTC()
	candidates := make([]rank.Keyword, 0, len(keywords))
	batch := &pgx.Batch{}
	for _, nk := range keywords {
		k := rank.Keyword{
			ID:                uuid.New(),
			ConfigID:          configID,
			ProjectID:         projectID,
			Keyword:           domain.SanitizeNUL(nk.Keyword),
			MatchCase:         nk.MatchCase,
			SearchVolume:      nk.SearchVolume,
			KeywordDifficulty: nk.KeywordDifficulty,
			CPC:               nk.CPC,
			MetricsFetchedAt:  rankUTCPtr(nk.MetricsFetchedAt),
			CreatedAt:         now,
		}
		if !nk.CreatedAt.IsZero() {
			k.CreatedAt = nk.CreatedAt.UTC()
		}
		candidates = append(candidates, k)
		batch.Queue(`
			INSERT INTO public.rank_tracking_keywords (
				id, config_id, project_id, keyword, match_case, search_volume,
				keyword_difficulty, cpc, metrics_fetched_at, pinned_at, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULL, $10)
			ON CONFLICT (config_id, keyword) DO NOTHING
		`, k.ID, k.ConfigID, k.ProjectID, k.Keyword, k.MatchCase, k.SearchVolume,
			k.KeywordDifficulty, k.CPC, k.MetricsFetchedAt, k.CreatedAt)
	}
	br := tx.SendBatch(ctx, batch)
	inserted := make([]rank.Keyword, 0, len(candidates))
	for _, k := range candidates {
		tag, err := br.Exec()
		if err != nil {
			_ = br.Close()
			return nil, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
		}
		if tag.RowsAffected() > 0 {
			inserted = append(inserted, k)
		}
	}
	if err := br.Close(); err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return inserted, nil
}

// DeleteKeywords deletes the listed keywords of configID and returns the deleted ids.
func (r *RankRepository) DeleteKeywords(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return []uuid.UUID{}, nil
	}
	rows, err := r.pool.Query(ctx, `
		DELETE FROM public.rank_tracking_keywords WHERE config_id = $1 AND id = ANY($2) RETURNING id
	`, configID, ids)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, func(row pgx.Row) (uuid.UUID, error) {
		var id uuid.UUID
		err := row.Scan(&id)
		return id, err
	})
}

// SetKeywordsPinned writes pinned_at for the listed keywords of configID.
func (r *RankRepository) SetKeywordsPinned(ctx context.Context, configID uuid.UUID, ids []uuid.UUID, pinnedAt *time.Time) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.rank_tracking_keywords SET pinned_at = $3 WHERE config_id = $1 AND id = ANY($2)
	`, configID, ids, rankUTCPtr(pinnedAt))
	if err != nil {
		return 0, mapRepoPGError(rankErrNounPG, err, "")
	}
	return int(tag.RowsAffected()), nil
}

// UpdateKeywordMetrics overwrites cached metrics in one transaction.
func (r *RankRepository) UpdateKeywordMetrics(ctx context.Context, configID uuid.UUID, updates []rank.KeywordMetricsUpdate) (int, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	batch := &pgx.Batch{}
	for _, u := range updates {
		batch.Queue(`
			UPDATE public.rank_tracking_keywords
			SET search_volume = $3, keyword_difficulty = $4, cpc = $5, metrics_fetched_at = $6
			WHERE config_id = $1 AND id = $2
		`, configID, u.KeywordID, u.SearchVolume, u.KeywordDifficulty, u.CPC, rankNowOr(u.FetchedAt))
	}
	return r.execBatchCount(ctx, batch, len(updates))
}

// execBatchCount runs batch inside one transaction and sums the affected rows.
func (r *RankRepository) execBatchCount(ctx context.Context, batch *pgx.Batch, n int) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, mapRepoPGError(rankErrNounPG, err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	br := tx.SendBatch(ctx, batch)
	total := 0
	for i := 0; i < n; i++ {
		tag, err := br.Exec()
		if err != nil {
			_ = br.Close()
			return 0, mapRepoPGError(rankErrNounPG, err, "referenced rank row not found")
		}
		total += int(tag.RowsAffected())
	}
	if err := br.Close(); err != nil {
		return 0, mapRepoPGError(rankErrNounPG, err, "")
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, mapRepoPGError(rankErrNounPG, err, "")
	}
	return total, nil
}

// ---------------------------------------------------------------------------
// Runs
// ---------------------------------------------------------------------------

// TryCreateRun verifies that the config belongs to the project and inserts the run
// in one transaction; an active run of the same config gives ErrConflict.
func (r *RankRepository) TryCreateRun(ctx context.Context, run rank.Run) (rank.Run, error) {
	if run.ID == uuid.Nil {
		run.ID = uuid.New()
	}
	if run.Status == "" {
		run.Status = rank.RunPending
	}
	if run.Trigger == "" {
		run.Trigger = rank.TriggerManual
	}
	run.StartedAt = rankNowOr(run.StartedAt)
	run.CompletedAt = rankUTCPtr(run.CompletedAt)
	run.EstimatedCostUSD = rank.RoundCostUSD(run.EstimatedCostUSD)
	run.ActualCostUSD = rank.RoundCostUSD(run.ActualCostUSD)
	run.ErrorMessage = sanitizeOptionalPG(run.ErrorMessage)
	run.Status = domain.SanitizeNUL(run.Status)
	run.Trigger = domain.SanitizeNUL(run.Trigger)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return rank.Run{}, mapRepoPGError(rankErrNounPG, err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var one int
	if err := tx.QueryRow(ctx, `
		SELECT 1 FROM public.rank_tracking_configs WHERE id = $1 AND project_id = $2
	`, run.ConfigID, run.ProjectID).Scan(&one); err != nil {
		return rank.Run{}, mapRepoPGError(rankErrNounPG, err, "rank tracker not found")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.rank_check_runs (
			id, config_id, project_id, job_id, trigger, status, keywords_total, keywords_checked,
			is_subset_run, estimated_cost_usd, actual_cost_usd, error_message, started_at, completed_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
	`, run.ID, run.ConfigID, run.ProjectID, run.JobID, run.Trigger, run.Status, run.KeywordsTotal,
		run.KeywordsChecked, run.IsSubsetRun, run.EstimatedCostUSD, run.ActualCostUSD, run.ErrorMessage,
		run.StartedAt, run.CompletedAt); err != nil {
		return rank.Run{}, mapRepoPGError(rankErrNounPG, err, "rank tracker or job not found")
	}
	if err := tx.Commit(ctx); err != nil {
		return rank.Run{}, mapRepoPGError(rankErrNounPG, err, "")
	}
	return run, nil
}

// AttachRunJob links jobID onto the run.
func (r *RankRepository) AttachRunJob(ctx context.Context, runID, jobID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `UPDATE public.rank_check_runs SET job_id = $2 WHERE id = $1`, runID, jobID)
	return rankAffectedPG(tag, err, "rank check run or job not found")
}

// GetActiveRun returns the config's active run joined with its job, or (nil, nil).
func (r *RankRepository) GetActiveRun(ctx context.Context, configID uuid.UUID) (*rank.ActiveRunState, error) {
	var st rank.ActiveRunState
	run := &st.Run
	err := r.pool.QueryRow(ctx, `
		SELECT `+rankRunColsPG+`, j.status, j.next_poll_at, j.lease_expires_at
		FROM public.rank_check_runs r
		LEFT JOIN public.jobs j ON j.id = r.job_id
		WHERE r.config_id = $1 AND r.status IN ('pending', 'running')
		ORDER BY r.started_at DESC, r.id DESC
		LIMIT 1
	`, configID).Scan(
		&run.ID, &run.ConfigID, &run.ProjectID, &run.JobID, &run.Trigger, &run.Status,
		&run.KeywordsTotal, &run.KeywordsChecked, &run.IsSubsetRun,
		&run.EstimatedCostUSD, &run.ActualCostUSD,
		&run.ErrorMessage, &run.StartedAt, &run.CompletedAt,
		&st.JobStatus, &st.JobNextPollAt, &st.JobLeaseExpiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	run.StartedAt = run.StartedAt.UTC()
	run.CompletedAt = rankUTCPtr(run.CompletedAt)
	st.JobNextPollAt = rankUTCPtr(st.JobNextPollAt)
	st.JobLeaseExpiresAt = rankUTCPtr(st.JobLeaseExpiresAt)
	return &st, nil
}

// TransitionRun applies upd to an active run and reports whether a row changed.
func (r *RankRepository) TransitionRun(ctx context.Context, runID uuid.UUID, upd rank.RunUpdate) (bool, error) {
	var status *string
	if upd.Status != "" {
		s := domain.SanitizeNUL(upd.Status)
		status = &s
	}
	terminal := rank.IsTerminalRunStatus(upd.Status)
	completedAt := rankUTCPtr(upd.CompletedAt)
	if terminal && completedAt == nil {
		return false, fmt.Errorf("%w: completed_at is required for terminal run status %q", domain.ErrValidation, upd.Status)
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.rank_check_runs SET
			status = COALESCE($2, status),
			keywords_total = COALESCE($3, keywords_total),
			keywords_checked = COALESCE($4, keywords_checked),
			estimated_cost_usd = COALESCE($5, estimated_cost_usd),
			actual_cost_usd = COALESCE($6, actual_cost_usd),
			error_message = CASE WHEN $7::boolean THEN $8 ELSE COALESCE($8, error_message) END,
			completed_at = COALESCE($9, completed_at)
		WHERE id = $1 AND status IN ('pending', 'running')
	`, runID, status, upd.KeywordsTotal, upd.KeywordsChecked, rankRoundCostPtr(upd.EstimatedCostUSD),
		rankRoundCostPtr(upd.ActualCostUSD), terminal, sanitizeOptionalPG(upd.ErrorMessage), completedAt)
	if err != nil {
		return false, mapRepoPGError(rankErrNounPG, err, "rank check run not found")
	}
	return tag.RowsAffected() > 0, nil
}

// GetRun returns a run scoped to project and config.
func (r *RankRepository) GetRun(ctx context.Context, projectID, configID, runID uuid.UUID) (rank.Run, error) {
	run, err := scanRankRunPG(r.pool.QueryRow(ctx, `SELECT `+rankRunColsPG+` FROM public.rank_check_runs r
		WHERE r.id = $1 AND r.config_id = $2 AND r.project_id = $3`, runID, configID, projectID))
	if err != nil {
		return rank.Run{}, mapRepoPGError(rankErrNounPG, err, "rank check run not found")
	}
	return run, nil
}

// GetLatestRun returns the newest run of any status, or nil.
func (r *RankRepository) GetLatestRun(ctx context.Context, configID uuid.UUID) (*rank.Run, error) {
	return r.latestRun(ctx, configID, "")
}

// GetLatestFinishedRun returns the newest completed or partial run, or nil.
func (r *RankRepository) GetLatestFinishedRun(ctx context.Context, configID uuid.UUID) (*rank.Run, error) {
	return r.latestRun(ctx, configID, ` AND r.status IN ('completed', 'partial')`)
}

func (r *RankRepository) latestRun(ctx context.Context, configID uuid.UUID, cond string) (*rank.Run, error) {
	run, err := scanRankRunPG(r.pool.QueryRow(ctx, `SELECT `+rankRunColsPG+` FROM public.rank_check_runs r
		WHERE r.config_id = $1`+cond+`
		ORDER BY r.started_at DESC, r.id DESC LIMIT 1`, configID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return &run, nil
}

// ListRuns returns the newest runs of any status.
func (r *RankRepository) ListRuns(ctx context.Context, configID uuid.UUID, limit int) ([]rank.Run, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := r.pool.Query(ctx, `SELECT `+rankRunColsPG+` FROM public.rank_check_runs r
		WHERE r.config_id = $1 ORDER BY r.started_at DESC, r.id DESC LIMIT $2`, configID, limit)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, scanRankRunPG)
}

// ---------------------------------------------------------------------------
// Snapshots
// ---------------------------------------------------------------------------

func (r *RankRepository) queueSnapshots(snaps []rank.Snapshot, conflict string) (*pgx.Batch, error) {
	now := time.Now().UTC()
	batch := &pgx.Batch{}
	for _, s := range snaps {
		id := s.ID
		if id == uuid.Nil {
			id = uuid.New()
		}
		features, err := rankFeaturesJSON(s.SERPFeatures)
		if err != nil {
			return nil, err
		}
		checkedAt := now
		if !s.CheckedAt.IsZero() {
			checkedAt = s.CheckedAt.UTC()
		}
		batch.Queue(`
			INSERT INTO public.rank_snapshots (
				id, run_id, config_id, project_id, keyword_id, keyword, device, position, url, serp_features, checked_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11)
			ON CONFLICT (run_id, keyword_id, device) `+conflict,
			id, s.RunID, s.ConfigID, s.ProjectID, s.KeywordID, domain.SanitizeNUL(s.Keyword),
			domain.SanitizeNUL(s.Device), s.Position, sanitizeOptionalPG(s.URL), features, checkedAt)
	}
	return batch, nil
}

// InsertSnapshots inserts snapshots, skipping (run_id, keyword_id, device) conflicts.
func (r *RankRepository) InsertSnapshots(ctx context.Context, snaps []rank.Snapshot) (int, error) {
	if len(snaps) == 0 {
		return 0, nil
	}
	batch, err := r.queueSnapshots(snaps, `DO NOTHING`)
	if err != nil {
		return 0, err
	}
	return r.execBatchCount(ctx, batch, len(snaps))
}

// UpsertSnapshots inserts snapshots or overwrites position, url and serp_features.
func (r *RankRepository) UpsertSnapshots(ctx context.Context, snaps []rank.Snapshot) error {
	if len(snaps) == 0 {
		return nil
	}
	batch, err := r.queueSnapshots(snaps, `DO UPDATE SET
		position = EXCLUDED.position, url = EXCLUDED.url, serp_features = EXCLUDED.serp_features`)
	if err != nil {
		return err
	}
	_, err = r.execBatchCount(ctx, batch, len(snaps))
	return err
}

// ListRunSnapshots returns every snapshot of the run.
func (r *RankRepository) ListRunSnapshots(ctx context.Context, runID uuid.UUID) ([]rank.Snapshot, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+rankSnapshotColsPG+` FROM public.rank_snapshots s
		WHERE s.run_id = $1 ORDER BY s.checked_at ASC, s.keyword ASC, s.device ASC, s.id ASC`, runID)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, scanRankSnapshotPG)
}

// RecomputeKeywordsChecked counts distinct snapshot keywords and stores the total on an
// active run. One statement counts and updates from the same snapshot, so the stored
// total always equals the returned one.
func (r *RankRepository) RecomputeKeywordsChecked(ctx context.Context, runID uuid.UUID) (int, map[string]int, error) {
	var total, desktop, mobile int
	if err := r.pool.QueryRow(ctx, `
		WITH counts AS (
			SELECT COUNT(DISTINCT keyword_id) AS total,
				COUNT(DISTINCT CASE WHEN device = 'desktop' THEN keyword_id END) AS desktop,
				COUNT(DISTINCT CASE WHEN device = 'mobile' THEN keyword_id END) AS mobile
			FROM public.rank_snapshots WHERE run_id = $1
		), stored AS (
			UPDATE public.rank_check_runs SET keywords_checked = (SELECT total FROM counts)
			WHERE id = $1 AND status IN ('pending', 'running')
		)
		SELECT total, desktop, mobile FROM counts
	`, runID).Scan(&total, &desktop, &mobile); err != nil {
		return 0, nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return total, map[string]int{rank.DeviceDesktop: desktop, rank.DeviceMobile: mobile}, nil
}

// DeleteNullSnapshots deletes the listed NULL-position pairs of the run.
func (r *RankRepository) DeleteNullSnapshots(ctx context.Context, runID uuid.UUID, pairs []rank.PairKey) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	batch := &pgx.Batch{}
	for _, p := range pairs {
		batch.Queue(`
			DELETE FROM public.rank_snapshots
			WHERE run_id = $1 AND keyword_id = $2 AND device = $3 AND position IS NULL
		`, runID, p.KeywordID, domain.SanitizeNUL(p.Device))
	}
	return r.execBatchCount(ctx, batch, len(pairs))
}

// ListRunSnapshotURLs returns the run's snapshots that carry a URL.
func (r *RankRepository) ListRunSnapshotURLs(ctx context.Context, runID uuid.UUID) ([]rank.SnapshotURL, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, url FROM public.rank_snapshots WHERE run_id = $1 AND url IS NOT NULL ORDER BY id
	`, runID)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, func(row pgx.Row) (rank.SnapshotURL, error) {
		var s rank.SnapshotURL
		err := row.Scan(&s.ID, &s.URL)
		return s, err
	})
}

// UpdateSnapshotURLs rewrites snapshot URLs by id in one transaction.
func (r *RankRepository) UpdateSnapshotURLs(ctx context.Context, urls map[uuid.UUID]string) error {
	if len(urls) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for id, u := range urls {
		batch.Queue(`UPDATE public.rank_snapshots SET url = $2 WHERE id = $1`, id, domain.SanitizeNUL(u))
	}
	_, err := r.execBatchCount(ctx, batch, len(urls))
	return err
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// GetBestPositionsForKeywords returns MIN(position) over finished runs per keyword.
func (r *RankRepository) GetBestPositionsForKeywords(ctx context.Context, configID uuid.UUID, keywordIDs []uuid.UUID) (map[uuid.UUID]*int, error) {
	out := map[uuid.UUID]*int{}
	if len(keywordIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT s.keyword_id, MIN(s.position)`+rankFinishedSnapshotsPG+`
		AND s.keyword_id = ANY($2) GROUP BY s.keyword_id`, configID, keywordIDs)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id  uuid.UUID
			pos *int
		)
		if err := rows.Scan(&id, &pos); err != nil {
			return nil, mapRepoPGError(rankErrNounPG, err, "")
		}
		out[id] = pos
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return out, nil
}

// windowedSnapshots returns one finished snapshot per (keyword, device), picked by order.
func (r *RankRepository) windowedSnapshots(ctx context.Context, order, cond string, args ...any) ([]rank.Snapshot, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, run_id, config_id, project_id, keyword_id, keyword, device, position, url, serp_features, checked_at
		FROM (
			SELECT `+rankSnapshotColsPG+`,
				ROW_NUMBER() OVER (PARTITION BY s.keyword_id, s.device ORDER BY `+order+`) AS rn
			`+rankFinishedSnapshotsPG+cond+`
		) w
		WHERE rn = 1
		ORDER BY keyword_id, device`, args...)
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, scanRankSnapshotPG)
}

const (
	rankNewestFirstPG = `s.checked_at DESC, r.started_at DESC, s.id DESC`
	rankOldestFirstPG = `s.checked_at ASC, r.started_at ASC, s.id ASC`
)

// GetLatestSnapshots returns the newest finished snapshot per (keyword, device).
func (r *RankRepository) GetLatestSnapshots(ctx context.Context, configID uuid.UUID) ([]rank.Snapshot, error) {
	return r.windowedSnapshots(ctx, rankNewestFirstPG, "", configID)
}

// GetComparisonSnapshots returns the newest finished snapshot per pair at or before notAfter.
func (r *RankRepository) GetComparisonSnapshots(ctx context.Context, configID uuid.UUID, notAfter time.Time) ([]rank.Snapshot, error) {
	return r.windowedSnapshots(ctx, rankNewestFirstPG, ` AND s.checked_at <= $2`, configID, notAfter.UTC())
}

// GetEarliestSnapshotsForKeywords returns the oldest finished snapshot per pair for the keywords.
func (r *RankRepository) GetEarliestSnapshotsForKeywords(ctx context.Context, configID uuid.UUID, keywordIDs []uuid.UUID) ([]rank.Snapshot, error) {
	if len(keywordIDs) == 0 {
		return []rank.Snapshot{}, nil
	}
	return r.windowedSnapshots(ctx, rankOldestFirstPG, ` AND s.keyword_id = ANY($2)`, configID, keywordIDs)
}

// GetNewestSnapshotAt returns MAX(checked_at) over finished snapshots, or nil.
func (r *RankRepository) GetNewestSnapshotAt(ctx context.Context, configID uuid.UUID) (*time.Time, error) {
	var at *time.Time
	if err := r.pool.QueryRow(ctx, `SELECT MAX(s.checked_at)`+rankFinishedSnapshotsPG, configID).Scan(&at); err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return rankUTCPtr(at), nil
}

// GetKeywordHistory returns one keyword's finished snapshots since since, oldest first.
func (r *RankRepository) GetKeywordHistory(ctx context.Context, configID, keywordID uuid.UUID, since time.Time) ([]rank.Snapshot, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+rankSnapshotColsPG+rankFinishedSnapshotsPG+`
		AND s.keyword_id = $2 AND s.checked_at >= $3
		ORDER BY s.checked_at ASC, s.device ASC, s.id ASC`, configID, keywordID, since.UTC())
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, scanRankSnapshotPG)
}

// GetConfigTrend returns position buckets per finished non-subset run since since.
func (r *RankRepository) GetConfigTrend(ctx context.Context, configID uuid.UUID, device string, since time.Time) ([]rank.TrendRow, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT r.id, r.started_at, r.keywords_total,
			COALESCE(SUM(CASE WHEN s.position BETWEEN 1 AND 3 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN s.position BETWEEN 4 AND 10 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN s.position BETWEEN 11 AND 20 THEN 1 ELSE 0 END), 0),
			COUNT(s.id)
		FROM public.rank_check_runs r
		LEFT JOIN public.rank_snapshots s ON s.run_id = r.id AND s.device = $2
		WHERE r.config_id = $1 AND r.status IN ('completed', 'partial')
		  AND r.is_subset_run = FALSE AND r.started_at >= $3
		GROUP BY r.id, r.started_at, r.keywords_total
		ORDER BY r.started_at ASC, r.id ASC
	`, configID, domain.SanitizeNUL(device), since.UTC())
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	return collectRankRowsPG(rows, func(row pgx.Row) (rank.TrendRow, error) {
		var t rank.TrendRow
		if err := row.Scan(&t.RunID, &t.StartedAt, &t.KeywordsTotal, &t.Top3, &t.Top4to10, &t.Top11to20, &t.Total); err != nil {
			return rank.TrendRow{}, err
		}
		t.StartedAt = t.StartedAt.UTC()
		return t, nil
	})
}

// GetPositionMatrix returns the newest finished non-subset runs with their snapshots for device.
func (r *RankRepository) GetPositionMatrix(ctx context.Context, configID uuid.UUID, device string, runLimit int, keywordID *uuid.UUID) (rank.MatrixData, error) {
	if runLimit <= 0 {
		runLimit = rank.DefaultMatrixRuns
	}
	if runLimit > rank.MaxMatrixRuns {
		runLimit = rank.MaxMatrixRuns
	}
	out := rank.MatrixData{Runs: []rank.Run{}, Keywords: []rank.Keyword{}, Removed: map[uuid.UUID]bool{}, Snapshots: []rank.Snapshot{}}

	rows, err := r.pool.Query(ctx, `SELECT `+rankRunColsPG+` FROM public.rank_check_runs r
		WHERE r.config_id = $1 AND r.status IN ('completed', 'partial') AND r.is_subset_run = FALSE
		ORDER BY r.started_at DESC, r.id DESC LIMIT $2`, configID, runLimit)
	if err != nil {
		return rank.MatrixData{}, mapRepoPGError(rankErrNounPG, err, "")
	}
	runs, err := collectRankRowsPG(rows, scanRankRunPG)
	if err != nil {
		return rank.MatrixData{}, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		out.Runs = append(out.Runs, runs[i])
	}

	if keywordID == nil {
		out.Keywords, err = r.ListKeywords(ctx, configID)
	} else {
		out.Keywords, err = r.GetKeywordsByIDs(ctx, configID, []uuid.UUID{*keywordID})
		if err == nil && len(out.Keywords) == 0 {
			var removed *rank.Keyword
			removed, err = r.removedKeywordPG(ctx, configID, *keywordID)
			if removed != nil {
				out.Keywords = append(out.Keywords, *removed)
				out.Removed[removed.ID] = true
			}
		}
	}
	if err != nil {
		return rank.MatrixData{}, err
	}
	if len(out.Runs) == 0 || len(out.Keywords) == 0 {
		return out, nil
	}

	runIDs := make([]uuid.UUID, 0, len(out.Runs))
	for _, run := range out.Runs {
		runIDs = append(runIDs, run.ID)
	}
	kwIDs := make([]uuid.UUID, 0, len(out.Keywords))
	for _, k := range out.Keywords {
		kwIDs = append(kwIDs, k.ID)
	}
	rows, err = r.pool.Query(ctx, `SELECT `+rankSnapshotColsPG+` FROM public.rank_snapshots s
		WHERE s.run_id = ANY($1) AND s.device = $2 AND s.keyword_id = ANY($3)
		ORDER BY s.checked_at ASC, s.keyword_id ASC, s.id ASC`, runIDs, domain.SanitizeNUL(device), kwIDs)
	if err != nil {
		return rank.MatrixData{}, mapRepoPGError(rankErrNounPG, err, "")
	}
	out.Snapshots, err = collectRankRowsPG(rows, scanRankSnapshotPG)
	if err != nil {
		return rank.MatrixData{}, err
	}
	return out, nil
}

// removedKeywordPG synthesizes a removed keyword from its finished snapshots: the newest
// keyword text, and the start of its first run as created_at. It returns nil when the
// keyword has no finished snapshot.
func (r *RankRepository) removedKeywordPG(ctx context.Context, configID, keywordID uuid.UUID) (*rank.Keyword, error) {
	k := rank.Keyword{ID: keywordID, ConfigID: configID}
	err := r.pool.QueryRow(ctx, `SELECT s.project_id, s.keyword, MIN(r.started_at) OVER ()`+rankFinishedSnapshotsPG+`
		AND s.keyword_id = $2
		ORDER BY s.checked_at DESC, s.id DESC LIMIT 1`, configID, keywordID).Scan(&k.ProjectID, &k.Keyword, &k.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapRepoPGError(rankErrNounPG, err, "")
	}
	k.CreatedAt = k.CreatedAt.UTC()
	return &k, nil
}
