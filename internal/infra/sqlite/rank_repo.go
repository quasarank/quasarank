package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

// rankConfigSelectSQ reads next_check_at from the linked schedule row, which the
// scheduler advances after every run; the stored column is the fallback (and the
// D8 recovery anchor) when no schedule row exists.
const rankConfigSelectSQ = `
	c.id, c.project_id, c.domain, c.country_code, c.location_code, c.language_code, c.location_name,
	c.devices, c.serp_depth, c.schedule_interval, c.schedule_id, c.schedule_timezone, c.is_active,
	c.last_successful_run_at, COALESCE(s.next_run_at, c.next_check_at), c.last_skip_reason, c.created_at, c.updated_at, s.cron_expr`

const rankConfigFromSQ = `
	FROM rank_tracking_configs c
	LEFT JOIN schedules s ON s.id = c.schedule_id`

const rankKeywordColsSQ = `id, config_id, project_id, keyword, match_case, search_volume,
	keyword_difficulty, cpc, metrics_fetched_at, pinned_at, created_at`

const rankKeywordOrderSQ = `ORDER BY CASE WHEN pinned_at IS NULL THEN 1 ELSE 0 END ASC, pinned_at DESC, created_at ASC, id ASC`

const rankRunColsSQ = `r.id, r.config_id, r.project_id, r.job_id, r.trigger, r.status,
	r.keywords_total, r.keywords_checked, r.is_subset_run, r.estimated_cost_usd, r.actual_cost_usd,
	r.error_message, r.started_at, r.completed_at`

const rankSnapshotColsSQ = `s.id, s.run_id, s.config_id, s.project_id, s.keyword_id, s.keyword,
	s.device, s.position, s.url, s.serp_features, s.checked_at`

// rankFinishedSnapshotsSQ joins snapshots to finished runs of the config bound first.
const rankFinishedSnapshotsSQ = `
	FROM rank_snapshots s
	JOIN rank_check_runs r ON r.id = s.run_id
	WHERE s.config_id = ? AND r.status IN ('completed', 'partial')`

// rankMaxIDsPerQuery keeps IN lists far below SQLite's bound-variable limit.
const rankMaxIDsPerQuery = 10000

// RankRepository implements rank.Repository over SQLite WAL.
type RankRepository struct {
	db *DB
}

var _ rank.Repository = (*RankRepository)(nil)

// NewRankRepository constructs a SQLite-backed rank.Repository.
func NewRankRepository(db *DB) rank.Repository {
	return &RankRepository{db: db}
}

func rankNowOrSQ(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func rankBoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func rankNullUUID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

func rankNullString(s *string) any {
	if s == nil {
		return nil
	}
	return domain.SanitizeNUL(*s)
}

func rankNullInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func rankNullFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func rankParseUUID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: parse uuid %q: %v", domain.ErrDatabase, raw, err)
	}
	return id, nil
}

func rankParseNullUUID(ns sql.NullString) (*uuid.UUID, error) {
	if !ns.Valid {
		return nil, nil
	}
	id, err := rankParseUUID(ns.String)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func rankNullStringPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func rankNullIntPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func rankNullFloatPtr(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

func rankUUIDArgs(ids []uuid.UUID) ([]any, error) {
	if len(ids) > rankMaxIDsPerQuery {
		return nil, fmt.Errorf("%w: at most %d ids per request", domain.ErrValidation, rankMaxIDsPerQuery)
	}
	out := make([]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out, nil
}

func rankPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func rankFeaturesJSONSQ(features []string) (string, error) {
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

func scanRankConfigSQ(row rowScanner, extra ...any) (rank.Config, error) {
	var (
		c                                      rank.Config
		idStr, projStr                         string
		locName, schedID, lastOK, nextAt, skip sql.NullString
		cron                                   sql.NullString
		isActive                               int
		createdStr, updatedStr                 string
	)
	dest := []any{
		&idStr, &projStr, &c.Domain, &c.CountryCode, &c.LocationCode, &c.LanguageCode, &locName,
		&c.Devices, &c.SERPDepth, &c.ScheduleInterval, &schedID, &c.ScheduleTimezone, &isActive,
		&lastOK, &nextAt, &skip, &createdStr, &updatedStr, &cron,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return rank.Config{}, err
	}
	var err error
	if c.ID, err = rankParseUUID(idStr); err != nil {
		return rank.Config{}, err
	}
	if c.ProjectID, err = rankParseUUID(projStr); err != nil {
		return rank.Config{}, err
	}
	if c.ScheduleID, err = rankParseNullUUID(schedID); err != nil {
		return rank.Config{}, err
	}
	if c.LastSuccessfulRunAt, err = ParseNullTime(lastOK); err != nil {
		return rank.Config{}, err
	}
	if c.NextCheckAt, err = ParseNullTime(nextAt); err != nil {
		return rank.Config{}, err
	}
	if c.CreatedAt, err = ParseTime(createdStr); err != nil {
		return rank.Config{}, err
	}
	if c.UpdatedAt, err = ParseTime(updatedStr); err != nil {
		return rank.Config{}, err
	}
	c.LocationName = rankNullStringPtr(locName)
	c.LastSkipReason = rankNullStringPtr(skip)
	c.CronExpr = rankNullStringPtr(cron)
	c.IsActive = isActive == 1
	return c, nil
}

func scanRankKeywordSQ(row rowScanner) (rank.Keyword, error) {
	var (
		k                      rank.Keyword
		idStr, cfgStr, projStr string
		matchCase              int
		volume, kd             sql.NullInt64
		cpc                    sql.NullFloat64
		fetched, pinned        sql.NullString
		createdStr             string
	)
	if err := row.Scan(&idStr, &cfgStr, &projStr, &k.Keyword, &matchCase, &volume, &kd, &cpc, &fetched, &pinned, &createdStr); err != nil {
		return rank.Keyword{}, err
	}
	var err error
	if k.ID, err = rankParseUUID(idStr); err != nil {
		return rank.Keyword{}, err
	}
	if k.ConfigID, err = rankParseUUID(cfgStr); err != nil {
		return rank.Keyword{}, err
	}
	if k.ProjectID, err = rankParseUUID(projStr); err != nil {
		return rank.Keyword{}, err
	}
	if k.MetricsFetchedAt, err = ParseNullTime(fetched); err != nil {
		return rank.Keyword{}, err
	}
	if k.PinnedAt, err = ParseNullTime(pinned); err != nil {
		return rank.Keyword{}, err
	}
	if k.CreatedAt, err = ParseTime(createdStr); err != nil {
		return rank.Keyword{}, err
	}
	k.MatchCase = matchCase == 1
	k.SearchVolume = rankNullIntPtr(volume)
	k.KeywordDifficulty = rankNullIntPtr(kd)
	k.CPC = rankNullFloatPtr(cpc)
	return k, nil
}

func scanRankRunSQ(row rowScanner, extra ...any) (rank.Run, error) {
	var (
		r                        rank.Run
		idStr, cfgStr, projStr   string
		jobID, errMsg, completed sql.NullString
		subset                   int
		startedStr               string
	)
	dest := []any{
		&idStr, &cfgStr, &projStr, &jobID, &r.Trigger, &r.Status,
		&r.KeywordsTotal, &r.KeywordsChecked, &subset, &r.EstimatedCostUSD, &r.ActualCostUSD,
		&errMsg, &startedStr, &completed,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return rank.Run{}, err
	}
	var err error
	if r.ID, err = rankParseUUID(idStr); err != nil {
		return rank.Run{}, err
	}
	if r.ConfigID, err = rankParseUUID(cfgStr); err != nil {
		return rank.Run{}, err
	}
	if r.ProjectID, err = rankParseUUID(projStr); err != nil {
		return rank.Run{}, err
	}
	if r.JobID, err = rankParseNullUUID(jobID); err != nil {
		return rank.Run{}, err
	}
	if r.StartedAt, err = ParseTime(startedStr); err != nil {
		return rank.Run{}, err
	}
	if r.CompletedAt, err = ParseNullTime(completed); err != nil {
		return rank.Run{}, err
	}
	r.IsSubsetRun = subset == 1
	r.ErrorMessage = rankNullStringPtr(errMsg)
	return r, nil
}

func scanRankSnapshotSQ(row rowScanner) (rank.Snapshot, error) {
	var (
		s                                     rank.Snapshot
		idStr, runStr, cfgStr, projStr, kwStr string
		pos                                   sql.NullInt64
		u                                     sql.NullString
		features, checkedStr                  string
	)
	if err := row.Scan(&idStr, &runStr, &cfgStr, &projStr, &kwStr, &s.Keyword, &s.Device, &pos, &u, &features, &checkedStr); err != nil {
		return rank.Snapshot{}, err
	}
	var err error
	for _, p := range []struct {
		raw string
		dst *uuid.UUID
	}{{idStr, &s.ID}, {runStr, &s.RunID}, {cfgStr, &s.ConfigID}, {projStr, &s.ProjectID}, {kwStr, &s.KeywordID}} {
		if *p.dst, err = rankParseUUID(p.raw); err != nil {
			return rank.Snapshot{}, err
		}
	}
	if s.CheckedAt, err = ParseTime(checkedStr); err != nil {
		return rank.Snapshot{}, err
	}
	s.Position = rankNullIntPtr(pos)
	s.URL = rankNullStringPtr(u)
	s.SERPFeatures = []string{}
	if features != "" {
		if err := json.Unmarshal([]byte(features), &s.SERPFeatures); err != nil {
			return rank.Snapshot{}, fmt.Errorf("%w: decode serp_features: %v", domain.ErrDatabase, err)
		}
	}
	return s, nil
}

func collectRankRowsSQ[T any](rows *sql.Rows, scan func(rowScanner) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, mapRepoSQError(err, "")
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return out, nil
}

func rankAffectedSQ(res sql.Result, err error, notFoundMsg string) error {
	if err != nil {
		return mapRepoSQError(err, notFoundMsg)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapRepoSQError(err, notFoundMsg)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, notFoundMsg)
	}
	return nil
}

// withTx runs fn inside one BEGIN IMMEDIATE write transaction.
func (r *RankRepository) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapRepoSQError(err, "")
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return mapRepoSQError(err, "")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Configs
// ---------------------------------------------------------------------------

// InsertOrReactivateConfig inserts cfg or reactivates the archived row with the same tuple.
func (r *RankRepository) InsertOrReactivateConfig(ctx context.Context, cfg rank.Config, maxActive int) (rank.Config, bool, error) {
	if maxActive <= 0 {
		maxActive = rank.MaxConfigsPerProject
	}
	now := FormatTime(rankNowOrSQ(cfg.UpdatedAt))
	createdAt := FormatTime(rankNowOrSQ(cfg.CreatedAt))
	dom := domain.SanitizeNUL(cfg.Domain)
	lang := domain.SanitizeNUL(cfg.LanguageCode)
	loc := rankNullString(cfg.LocationName)

	var (
		out   rank.Config
		found bool
	)
	err := r.withTx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, cfg.ProjectID.String()).Scan(&one); err != nil {
			return mapRepoSQError(err, "project not found")
		}

		var (
			existingID     string
			existingActive int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, is_active FROM rank_tracking_configs
			WHERE project_id = ? AND domain = ? AND location_code = ? AND language_code = ? AND location_name IS ?
		`, cfg.ProjectID.String(), dom, cfg.LocationCode, lang, loc).Scan(&existingID, &existingActive)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			found = false
		case err != nil:
			return mapRepoSQError(err, "")
		default:
			found = true
		}
		if found && existingActive == 1 {
			return fmt.Errorf("%w: an active rank tracker already exists for this domain and market", domain.ErrConflict)
		}

		var active int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM rank_tracking_configs WHERE project_id = ? AND is_active = 1
		`, cfg.ProjectID.String()).Scan(&active); err != nil {
			return mapRepoSQError(err, "")
		}
		if active >= maxActive {
			return fmt.Errorf("%w: project already has %d active rank trackers (max %d)", domain.ErrValidation, active, maxActive)
		}

		id := existingID
		if found {
			if _, err := tx.ExecContext(ctx, `
				UPDATE rank_tracking_configs SET
					country_code = ?, devices = ?, serp_depth = ?, schedule_interval = ?,
					schedule_timezone = ?, is_active = 1, last_skip_reason = NULL, updated_at = ?
				WHERE id = ?
			`, domain.SanitizeNUL(cfg.CountryCode), domain.SanitizeNUL(cfg.Devices), cfg.SERPDepth,
				domain.SanitizeNUL(cfg.ScheduleInterval), domain.SanitizeNUL(cfg.ScheduleTimezone), now, id); err != nil {
				return mapRepoSQError(err, "rank tracker not found")
			}
		} else {
			newID := cfg.ID
			if newID == uuid.Nil {
				newID = uuid.New()
			}
			id = newID.String()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO rank_tracking_configs (
					id, project_id, domain, country_code, location_code, language_code, location_name,
					devices, serp_depth, schedule_interval, schedule_id, schedule_timezone, is_active,
					last_successful_run_at, next_check_at, last_skip_reason, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, NULL, ?, NULL, ?, ?)
			`, id, cfg.ProjectID.String(), dom, domain.SanitizeNUL(cfg.CountryCode), cfg.LocationCode, lang, loc,
				domain.SanitizeNUL(cfg.Devices), cfg.SERPDepth, domain.SanitizeNUL(cfg.ScheduleInterval),
				rankNullUUID(cfg.ScheduleID), domain.SanitizeNUL(cfg.ScheduleTimezone),
				FormatNullTime(cfg.NextCheckAt), createdAt, now); err != nil {
				return mapRepoSQError(err, "project or schedule not found")
			}
		}

		c, err := scanRankConfigSQ(tx.QueryRowContext(ctx, `SELECT `+rankConfigSelectSQ+rankConfigFromSQ+` WHERE c.id = ?`, id))
		if err != nil {
			return mapRepoSQError(err, "rank tracker not found")
		}
		out = c
		return nil
	})
	if err != nil {
		return rank.Config{}, false, err
	}
	return out, found, nil
}

// GetConfig returns the project-scoped config, archived rows included.
func (r *RankRepository) GetConfig(ctx context.Context, projectID, configID uuid.UUID) (rank.Config, error) {
	c, err := scanRankConfigSQ(r.db.ReadDB().QueryRowContext(ctx, `SELECT `+rankConfigSelectSQ+rankConfigFromSQ+`
		WHERE c.id = ? AND c.project_id = ?`, configID.String(), projectID.String()))
	if err != nil {
		return rank.Config{}, mapRepoSQError(err, "rank tracker not found")
	}
	return c, nil
}

// ListActiveConfigs returns active configs oldest first with keyword counts.
func (r *RankRepository) ListActiveConfigs(ctx context.Context, projectID uuid.UUID) ([]rank.ConfigSummary, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT `+rankConfigSelectSQ+`,
			(SELECT COUNT(*) FROM rank_tracking_keywords k WHERE k.config_id = c.id)
		`+rankConfigFromSQ+`
		WHERE c.project_id = ? AND c.is_active = 1
		ORDER BY c.created_at ASC, c.id ASC
	`, projectID.String())
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, func(row rowScanner) (rank.ConfigSummary, error) {
		var n int
		c, err := scanRankConfigSQ(row, &n)
		if err != nil {
			return rank.ConfigSummary{}, err
		}
		return rank.ConfigSummary{Config: c, KeywordCount: n}, nil
	})
}

// CountActiveConfigs counts the project's active configs.
func (r *RankRepository) CountActiveConfigs(ctx context.Context, projectID uuid.UUID) (int, error) {
	var n int
	if err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rank_tracking_configs WHERE project_id = ? AND is_active = 1
	`, projectID.String()).Scan(&n); err != nil {
		return 0, mapRepoSQError(err, "")
	}
	return n, nil
}

// UpdateConfig writes the editable settings of the project-scoped row; never is_active.
func (r *RankRepository) UpdateConfig(ctx context.Context, cfg rank.Config) (rank.Config, error) {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE rank_tracking_configs SET
			domain = ?, country_code = ?, location_code = ?, language_code = ?, location_name = ?,
			devices = ?, serp_depth = ?, schedule_interval = ?, schedule_timezone = ?,
			updated_at = ?
		WHERE id = ? AND project_id = ?
	`, domain.SanitizeNUL(cfg.Domain), domain.SanitizeNUL(cfg.CountryCode), cfg.LocationCode,
		domain.SanitizeNUL(cfg.LanguageCode), rankNullString(cfg.LocationName), domain.SanitizeNUL(cfg.Devices),
		cfg.SERPDepth, domain.SanitizeNUL(cfg.ScheduleInterval), domain.SanitizeNUL(cfg.ScheduleTimezone),
		FormatTime(rankNowOrSQ(cfg.UpdatedAt)), cfg.ID.String(), cfg.ProjectID.String())
	if err := rankAffectedSQ(res, err, "rank tracker not found"); err != nil {
		return rank.Config{}, err
	}
	return r.GetConfig(ctx, cfg.ProjectID, cfg.ID)
}

// SetScheduleLink writes schedule_id and next_check_at exactly.
func (r *RankRepository) SetScheduleLink(ctx context.Context, configID uuid.UUID, scheduleID *uuid.UUID, nextCheckAt *time.Time) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE rank_tracking_configs SET schedule_id = ?, next_check_at = ?, updated_at = ? WHERE id = ?
	`, rankNullUUID(scheduleID), FormatNullTime(nextCheckAt), FormatTime(time.Now()), configID.String())
	return rankAffectedSQ(res, err, "rank tracker or schedule not found")
}

// ArchiveConfig deactivates the config and disables its schedule in one transaction.
func (r *RankRepository) ArchiveConfig(ctx context.Context, projectID, configID uuid.UUID) error {
	now := FormatTime(time.Now())
	return r.withTx(ctx, func(tx *sql.Tx) error {
		var schedID sql.NullString
		if err := tx.QueryRowContext(ctx, `
			UPDATE rank_tracking_configs SET is_active = 0, updated_at = ?
			WHERE id = ? AND project_id = ?
			RETURNING schedule_id
		`, now, configID.String(), projectID.String()).Scan(&schedID); err != nil {
			return mapRepoSQError(err, "rank tracker not found")
		}
		if schedID.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE schedules SET enabled = 0, updated_at = ? WHERE id = ?`, now, schedID.String); err != nil {
				return mapRepoSQError(err, "")
			}
		}
		return nil
	})
}

// DeleteConfig deletes the config and its schedule in one transaction.
func (r *RankRepository) DeleteConfig(ctx context.Context, projectID, configID uuid.UUID) error {
	return r.withTx(ctx, func(tx *sql.Tx) error {
		var schedID sql.NullString
		if err := tx.QueryRowContext(ctx, `
			DELETE FROM rank_tracking_configs WHERE id = ? AND project_id = ? RETURNING schedule_id
		`, configID.String(), projectID.String()).Scan(&schedID); err != nil {
			return mapRepoSQError(err, "rank tracker not found")
		}
		if schedID.Valid {
			if _, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, schedID.String); err != nil {
				return mapRepoSQError(err, "")
			}
		}
		return nil
	})
}

// SetSkipReason writes last_skip_reason exactly.
func (r *RankRepository) SetSkipReason(ctx context.Context, configID uuid.UUID, reason *string) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE rank_tracking_configs SET last_skip_reason = ?, updated_at = ? WHERE id = ?
	`, rankNullString(reason), FormatTime(time.Now()), configID.String())
	return rankAffectedSQ(res, err, "rank tracker not found")
}

// MarkConfigSucceeded records a successful run and clears the skip reason.
func (r *RankRepository) MarkConfigSucceeded(ctx context.Context, configID uuid.UUID, at time.Time) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE rank_tracking_configs SET last_successful_run_at = ?, last_skip_reason = NULL, updated_at = ?
		WHERE id = ?
	`, FormatTime(at), FormatTime(time.Now()), configID.String())
	return rankAffectedSQ(res, err, "rank tracker not found")
}

// ---------------------------------------------------------------------------
// Keywords
// ---------------------------------------------------------------------------

// ListKeywords returns the config's keywords in pin order.
func (r *RankRepository) ListKeywords(ctx context.Context, configID uuid.UUID) ([]rank.Keyword, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT `+rankKeywordColsSQ+` FROM rank_tracking_keywords
		WHERE config_id = ? `+rankKeywordOrderSQ, configID.String())
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, scanRankKeywordSQ)
}

// GetKeywordsByIDs returns the listed keywords of configID in pin order.
func (r *RankRepository) GetKeywordsByIDs(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]rank.Keyword, error) {
	if len(ids) == 0 {
		return []rank.Keyword{}, nil
	}
	idArgs, err := rankUUIDArgs(ids)
	if err != nil {
		return nil, err
	}
	args := append([]any{configID.String()}, idArgs...)
	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT `+rankKeywordColsSQ+` FROM rank_tracking_keywords
		WHERE config_id = ? AND id IN (`+rankPlaceholders(len(ids))+`) `+rankKeywordOrderSQ, args...)
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, scanRankKeywordSQ)
}

// CountKeywords counts the config's tracked keywords.
func (r *RankRepository) CountKeywords(ctx context.Context, configID uuid.UUID) (int, error) {
	var n int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM rank_tracking_keywords WHERE config_id = ?`, configID.String()).Scan(&n); err != nil {
		return 0, mapRepoSQError(err, "")
	}
	return n, nil
}

// InsertKeywords inserts keywords, skipping (config_id, keyword) conflicts.
func (r *RankRepository) InsertKeywords(ctx context.Context, projectID, configID uuid.UUID, keywords []rank.NewKeyword) ([]rank.Keyword, error) {
	now := time.Now().UTC()
	inserted := make([]rank.Keyword, 0, len(keywords))
	err := r.withTx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM rank_tracking_configs WHERE id = ? AND project_id = ?
		`, configID.String(), projectID.String()).Scan(&one); err != nil {
			return mapRepoSQError(err, "rank tracker not found")
		}
		if len(keywords) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO rank_tracking_keywords (
				id, config_id, project_id, keyword, match_case, search_volume,
				keyword_difficulty, cpc, metrics_fetched_at, pinned_at, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)
			ON CONFLICT (config_id, keyword) DO NOTHING
		`)
		if err != nil {
			return mapRepoSQError(err, "")
		}
		defer stmt.Close()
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
				CreatedAt:         now,
			}
			if nk.MetricsFetchedAt != nil {
				v := nk.MetricsFetchedAt.UTC()
				k.MetricsFetchedAt = &v
			}
			if !nk.CreatedAt.IsZero() {
				k.CreatedAt = nk.CreatedAt.UTC()
			}
			res, err := stmt.ExecContext(ctx, k.ID.String(), configID.String(), projectID.String(), k.Keyword,
				rankBoolInt(k.MatchCase), rankNullInt(k.SearchVolume), rankNullInt(k.KeywordDifficulty),
				rankNullFloat(k.CPC), FormatNullTime(k.MetricsFetchedAt), FormatTime(k.CreatedAt))
			if err != nil {
				return mapRepoSQError(err, "rank tracker not found")
			}
			if n, _ := res.RowsAffected(); n > 0 {
				inserted = append(inserted, k)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

// DeleteKeywords deletes the listed keywords of configID and returns the deleted ids.
func (r *RankRepository) DeleteKeywords(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return []uuid.UUID{}, nil
	}
	idArgs, err := rankUUIDArgs(ids)
	if err != nil {
		return nil, err
	}
	args := append([]any{configID.String()}, idArgs...)
	rows, err := r.db.WriteDB().QueryContext(ctx, `
		DELETE FROM rank_tracking_keywords WHERE config_id = ? AND id IN (`+rankPlaceholders(len(ids))+`) RETURNING id
	`, args...)
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, func(row rowScanner) (uuid.UUID, error) {
		var raw string
		if err := row.Scan(&raw); err != nil {
			return uuid.Nil, err
		}
		return rankParseUUID(raw)
	})
}

// SetKeywordsPinned writes pinned_at for the listed keywords of configID.
func (r *RankRepository) SetKeywordsPinned(ctx context.Context, configID uuid.UUID, ids []uuid.UUID, pinnedAt *time.Time) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	idArgs, err := rankUUIDArgs(ids)
	if err != nil {
		return 0, err
	}
	args := append([]any{FormatNullTime(pinnedAt), configID.String()}, idArgs...)
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE rank_tracking_keywords SET pinned_at = ? WHERE config_id = ? AND id IN (`+rankPlaceholders(len(ids))+`)
	`, args...)
	if err != nil {
		return 0, mapRepoSQError(err, "")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, mapRepoSQError(err, "")
	}
	return int(n), nil
}

// UpdateKeywordMetrics overwrites cached metrics in one transaction.
func (r *RankRepository) UpdateKeywordMetrics(ctx context.Context, configID uuid.UUID, updates []rank.KeywordMetricsUpdate) (int, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	args := make([][]any, 0, len(updates))
	for _, u := range updates {
		args = append(args, []any{rankNullInt(u.SearchVolume), rankNullInt(u.KeywordDifficulty), rankNullFloat(u.CPC),
			FormatTime(rankNowOrSQ(u.FetchedAt)), configID.String(), u.KeywordID.String()})
	}
	return r.execEachCount(ctx, `
		UPDATE rank_tracking_keywords
		SET search_volume = ?, keyword_difficulty = ?, cpc = ?, metrics_fetched_at = ?
		WHERE config_id = ? AND id = ?
	`, args)
}

// execEachCount runs one prepared statement per argument list in one transaction and
// sums the affected rows.
func (r *RankRepository) execEachCount(ctx context.Context, query string, argLists [][]any) (int, error) {
	total := 0
	err := r.withTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			return mapRepoSQError(err, "")
		}
		defer stmt.Close()
		for _, args := range argLists {
			res, err := stmt.ExecContext(ctx, args...)
			if err != nil {
				return mapRepoSQError(err, "referenced rank row not found")
			}
			n, err := res.RowsAffected()
			if err != nil {
				return mapRepoSQError(err, "")
			}
			total += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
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
	run.StartedAt = rankNowOrSQ(run.StartedAt)
	if run.CompletedAt != nil {
		v := run.CompletedAt.UTC()
		run.CompletedAt = &v
	}
	run.EstimatedCostUSD = rank.RoundCostUSD(run.EstimatedCostUSD)
	run.ActualCostUSD = rank.RoundCostUSD(run.ActualCostUSD)
	if run.ErrorMessage != nil {
		v := domain.SanitizeNUL(*run.ErrorMessage)
		run.ErrorMessage = &v
	}
	run.Status = domain.SanitizeNUL(run.Status)
	run.Trigger = domain.SanitizeNUL(run.Trigger)

	err := r.withTx(ctx, func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM rank_tracking_configs WHERE id = ? AND project_id = ?
		`, run.ConfigID.String(), run.ProjectID.String()).Scan(&one); err != nil {
			return mapRepoSQError(err, "rank tracker not found")
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rank_check_runs (
				id, config_id, project_id, job_id, trigger, status, keywords_total, keywords_checked,
				is_subset_run, estimated_cost_usd, actual_cost_usd, error_message, started_at, completed_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, run.ID.String(), run.ConfigID.String(), run.ProjectID.String(), rankNullUUID(run.JobID), run.Trigger,
			run.Status, run.KeywordsTotal, run.KeywordsChecked, rankBoolInt(run.IsSubsetRun), run.EstimatedCostUSD,
			run.ActualCostUSD, rankNullString(run.ErrorMessage), FormatTime(run.StartedAt), FormatNullTime(run.CompletedAt)); err != nil {
			return mapRepoSQError(err, "rank tracker or job not found")
		}
		return nil
	})
	if err != nil {
		return rank.Run{}, err
	}
	return run, nil
}

// AttachRunJob links jobID onto the run.
func (r *RankRepository) AttachRunJob(ctx context.Context, runID, jobID uuid.UUID) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `UPDATE rank_check_runs SET job_id = ? WHERE id = ?`, jobID.String(), runID.String())
	return rankAffectedSQ(res, err, "rank check run or job not found")
}

// GetActiveRun returns the config's active run joined with its job, or (nil, nil).
func (r *RankRepository) GetActiveRun(ctx context.Context, configID uuid.UUID) (*rank.ActiveRunState, error) {
	var jobStatus, nextPoll, leaseExp sql.NullString
	run, err := scanRankRunSQ(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+rankRunColsSQ+`, j.status, j.next_poll_at, j.lease_expires_at
		FROM rank_check_runs r
		LEFT JOIN jobs j ON j.id = r.job_id
		WHERE r.config_id = ? AND r.status IN ('pending', 'running')
		ORDER BY r.started_at DESC, r.id DESC
		LIMIT 1
	`, configID.String()), &jobStatus, &nextPoll, &leaseExp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	st := &rank.ActiveRunState{Run: run, JobStatus: rankNullStringPtr(jobStatus)}
	if st.JobNextPollAt, err = ParseNullTime(nextPoll); err != nil {
		return nil, err
	}
	if st.JobLeaseExpiresAt, err = ParseNullTime(leaseExp); err != nil {
		return nil, err
	}
	return st, nil
}

// TransitionRun applies upd to an active run and reports whether a row changed.
func (r *RankRepository) TransitionRun(ctx context.Context, runID uuid.UUID, upd rank.RunUpdate) (bool, error) {
	var status any
	if upd.Status != "" {
		status = domain.SanitizeNUL(upd.Status)
	}
	terminal := rank.IsTerminalRunStatus(upd.Status)
	completedAt := upd.CompletedAt
	if terminal && completedAt == nil {
		return false, fmt.Errorf("%w: completed_at is required for terminal run status %q", domain.ErrValidation, upd.Status)
	}
	var estimated, actual any
	if upd.EstimatedCostUSD != nil {
		estimated = rank.RoundCostUSD(*upd.EstimatedCostUSD)
	}
	if upd.ActualCostUSD != nil {
		actual = rank.RoundCostUSD(*upd.ActualCostUSD)
	}
	errMsg := rankNullString(upd.ErrorMessage)
	res, err := r.db.WriteDB().ExecContext(ctx, `
		UPDATE rank_check_runs SET
			status = COALESCE(?, status),
			keywords_total = COALESCE(?, keywords_total),
			keywords_checked = COALESCE(?, keywords_checked),
			estimated_cost_usd = COALESCE(?, estimated_cost_usd),
			actual_cost_usd = COALESCE(?, actual_cost_usd),
			error_message = CASE WHEN ? = 1 THEN ? ELSE COALESCE(?, error_message) END,
			completed_at = COALESCE(?, completed_at)
		WHERE id = ? AND status IN ('pending', 'running')
	`, status, rankNullInt(upd.KeywordsTotal), rankNullInt(upd.KeywordsChecked), estimated, actual,
		rankBoolInt(terminal), errMsg, errMsg, FormatNullTime(completedAt), runID.String())
	if err != nil {
		return false, mapRepoSQError(err, "rank check run not found")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, mapRepoSQError(err, "")
	}
	return n > 0, nil
}

// GetRun returns a run scoped to project and config.
func (r *RankRepository) GetRun(ctx context.Context, projectID, configID, runID uuid.UUID) (rank.Run, error) {
	run, err := scanRankRunSQ(r.db.ReadDB().QueryRowContext(ctx, `SELECT `+rankRunColsSQ+` FROM rank_check_runs r
		WHERE r.id = ? AND r.config_id = ? AND r.project_id = ?`, runID.String(), configID.String(), projectID.String()))
	if err != nil {
		return rank.Run{}, mapRepoSQError(err, "rank check run not found")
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
	run, err := scanRankRunSQ(r.db.ReadDB().QueryRowContext(ctx, `SELECT `+rankRunColsSQ+` FROM rank_check_runs r
		WHERE r.config_id = ?`+cond+`
		ORDER BY r.started_at DESC, r.id DESC LIMIT 1`, configID.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapRepoSQError(err, "")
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
	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT `+rankRunColsSQ+` FROM rank_check_runs r
		WHERE r.config_id = ? ORDER BY r.started_at DESC, r.id DESC LIMIT ?`, configID.String(), limit)
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, func(row rowScanner) (rank.Run, error) { return scanRankRunSQ(row) })
}

// ---------------------------------------------------------------------------
// Snapshots
// ---------------------------------------------------------------------------

func rankSnapshotArgs(snaps []rank.Snapshot) ([][]any, error) {
	now := time.Now().UTC()
	out := make([][]any, 0, len(snaps))
	for _, s := range snaps {
		id := s.ID
		if id == uuid.Nil {
			id = uuid.New()
		}
		features, err := rankFeaturesJSONSQ(s.SERPFeatures)
		if err != nil {
			return nil, err
		}
		checkedAt := now
		if !s.CheckedAt.IsZero() {
			checkedAt = s.CheckedAt
		}
		out = append(out, []any{id.String(), s.RunID.String(), s.ConfigID.String(), s.ProjectID.String(),
			s.KeywordID.String(), domain.SanitizeNUL(s.Keyword), domain.SanitizeNUL(s.Device),
			rankNullInt(s.Position), rankNullString(s.URL), features, FormatTime(checkedAt)})
	}
	return out, nil
}

const rankSnapshotInsertSQ = `
	INSERT INTO rank_snapshots (
		id, run_id, config_id, project_id, keyword_id, keyword, device, position, url, serp_features, checked_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (run_id, keyword_id, device) `

// InsertSnapshots inserts snapshots, skipping (run_id, keyword_id, device) conflicts.
func (r *RankRepository) InsertSnapshots(ctx context.Context, snaps []rank.Snapshot) (int, error) {
	if len(snaps) == 0 {
		return 0, nil
	}
	args, err := rankSnapshotArgs(snaps)
	if err != nil {
		return 0, err
	}
	return r.execEachCount(ctx, rankSnapshotInsertSQ+`DO NOTHING`, args)
}

// UpsertSnapshots inserts snapshots or overwrites position, url and serp_features.
func (r *RankRepository) UpsertSnapshots(ctx context.Context, snaps []rank.Snapshot) error {
	if len(snaps) == 0 {
		return nil
	}
	args, err := rankSnapshotArgs(snaps)
	if err != nil {
		return err
	}
	_, err = r.execEachCount(ctx, rankSnapshotInsertSQ+`DO UPDATE SET
		position = excluded.position, url = excluded.url, serp_features = excluded.serp_features`, args)
	return err
}

// ListRunSnapshots returns every snapshot of the run.
func (r *RankRepository) ListRunSnapshots(ctx context.Context, runID uuid.UUID) ([]rank.Snapshot, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT `+rankSnapshotColsSQ+` FROM rank_snapshots s
		WHERE s.run_id = ? ORDER BY s.checked_at ASC, s.keyword ASC, s.device ASC, s.id ASC`, runID.String())
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, scanRankSnapshotSQ)
}

// RecomputeKeywordsChecked counts distinct snapshot keywords and stores the total on an active run.
func (r *RankRepository) RecomputeKeywordsChecked(ctx context.Context, runID uuid.UUID) (int, map[string]int, error) {
	var total, desktop, mobile int
	err := r.withTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT keyword_id),
				COUNT(DISTINCT CASE WHEN device = 'desktop' THEN keyword_id END),
				COUNT(DISTINCT CASE WHEN device = 'mobile' THEN keyword_id END)
			FROM rank_snapshots WHERE run_id = ?
		`, runID.String()).Scan(&total, &desktop, &mobile); err != nil {
			return mapRepoSQError(err, "")
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE rank_check_runs SET keywords_checked = ? WHERE id = ? AND status IN ('pending', 'running')
		`, total, runID.String()); err != nil {
			return mapRepoSQError(err, "")
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return total, map[string]int{rank.DeviceDesktop: desktop, rank.DeviceMobile: mobile}, nil
}

// DeleteNullSnapshots deletes the listed NULL-position pairs of the run.
func (r *RankRepository) DeleteNullSnapshots(ctx context.Context, runID uuid.UUID, pairs []rank.PairKey) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	args := make([][]any, 0, len(pairs))
	for _, p := range pairs {
		args = append(args, []any{runID.String(), p.KeywordID.String(), domain.SanitizeNUL(p.Device)})
	}
	return r.execEachCount(ctx, `
		DELETE FROM rank_snapshots WHERE run_id = ? AND keyword_id = ? AND device = ? AND position IS NULL
	`, args)
}

// ListRunSnapshotURLs returns the run's snapshots that carry a URL.
func (r *RankRepository) ListRunSnapshotURLs(ctx context.Context, runID uuid.UUID) ([]rank.SnapshotURL, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT id, url FROM rank_snapshots WHERE run_id = ? AND url IS NOT NULL ORDER BY id
	`, runID.String())
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, func(row rowScanner) (rank.SnapshotURL, error) {
		var (
			s   rank.SnapshotURL
			raw string
		)
		if err := row.Scan(&raw, &s.URL); err != nil {
			return rank.SnapshotURL{}, err
		}
		id, err := rankParseUUID(raw)
		s.ID = id
		return s, err
	})
}

// UpdateSnapshotURLs rewrites snapshot URLs by id in one transaction.
func (r *RankRepository) UpdateSnapshotURLs(ctx context.Context, urls map[uuid.UUID]string) error {
	if len(urls) == 0 {
		return nil
	}
	args := make([][]any, 0, len(urls))
	for id, u := range urls {
		args = append(args, []any{domain.SanitizeNUL(u), id.String()})
	}
	_, err := r.execEachCount(ctx, `UPDATE rank_snapshots SET url = ? WHERE id = ?`, args)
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
	idArgs, err := rankUUIDArgs(keywordIDs)
	if err != nil {
		return nil, err
	}
	args := append([]any{configID.String()}, idArgs...)
	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT s.keyword_id, MIN(s.position)`+rankFinishedSnapshotsSQ+`
		AND s.keyword_id IN (`+rankPlaceholders(len(keywordIDs))+`) GROUP BY s.keyword_id`, args...)
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	defer rows.Close()
	for rows.Next() {
		var (
			raw string
			pos sql.NullInt64
		)
		if err := rows.Scan(&raw, &pos); err != nil {
			return nil, mapRepoSQError(err, "")
		}
		id, err := rankParseUUID(raw)
		if err != nil {
			return nil, err
		}
		out[id] = rankNullIntPtr(pos)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return out, nil
}

// windowedSnapshots returns one finished snapshot per (keyword, device), picked by order.
func (r *RankRepository) windowedSnapshots(ctx context.Context, order, cond string, args ...any) ([]rank.Snapshot, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT id, run_id, config_id, project_id, keyword_id, keyword, device, position, url, serp_features, checked_at
		FROM (
			SELECT `+rankSnapshotColsSQ+`,
				ROW_NUMBER() OVER (PARTITION BY s.keyword_id, s.device ORDER BY `+order+`) AS rn
			`+rankFinishedSnapshotsSQ+cond+`
		) w
		WHERE rn = 1
		ORDER BY keyword_id, device`, args...)
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, scanRankSnapshotSQ)
}

const (
	rankNewestFirstSQ = `s.checked_at DESC, r.started_at DESC, s.id DESC`
	rankOldestFirstSQ = `s.checked_at ASC, r.started_at ASC, s.id ASC`
)

// GetLatestSnapshots returns the newest finished snapshot per (keyword, device).
func (r *RankRepository) GetLatestSnapshots(ctx context.Context, configID uuid.UUID) ([]rank.Snapshot, error) {
	return r.windowedSnapshots(ctx, rankNewestFirstSQ, "", configID.String())
}

// GetComparisonSnapshots returns the newest finished snapshot per pair at or before notAfter.
func (r *RankRepository) GetComparisonSnapshots(ctx context.Context, configID uuid.UUID, notAfter time.Time) ([]rank.Snapshot, error) {
	return r.windowedSnapshots(ctx, rankNewestFirstSQ, ` AND s.checked_at <= ?`, configID.String(), FormatTime(notAfter))
}

// GetEarliestSnapshotsForKeywords returns the oldest finished snapshot per pair for the keywords.
func (r *RankRepository) GetEarliestSnapshotsForKeywords(ctx context.Context, configID uuid.UUID, keywordIDs []uuid.UUID) ([]rank.Snapshot, error) {
	if len(keywordIDs) == 0 {
		return []rank.Snapshot{}, nil
	}
	idArgs, err := rankUUIDArgs(keywordIDs)
	if err != nil {
		return nil, err
	}
	args := append([]any{configID.String()}, idArgs...)
	return r.windowedSnapshots(ctx, rankOldestFirstSQ, ` AND s.keyword_id IN (`+rankPlaceholders(len(keywordIDs))+`)`, args...)
}

// GetNewestSnapshotAt returns MAX(checked_at) over finished snapshots, or nil.
func (r *RankRepository) GetNewestSnapshotAt(ctx context.Context, configID uuid.UUID) (*time.Time, error) {
	var at sql.NullString
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT MAX(s.checked_at)`+rankFinishedSnapshotsSQ, configID.String()).Scan(&at); err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return ParseNullTime(at)
}

// GetKeywordHistory returns one keyword's finished snapshots since since, oldest first.
func (r *RankRepository) GetKeywordHistory(ctx context.Context, configID, keywordID uuid.UUID, since time.Time) ([]rank.Snapshot, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT `+rankSnapshotColsSQ+rankFinishedSnapshotsSQ+`
		AND s.keyword_id = ? AND s.checked_at >= ?
		ORDER BY s.checked_at ASC, s.device ASC, s.id ASC`, configID.String(), keywordID.String(), FormatTime(since))
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, scanRankSnapshotSQ)
}

// GetConfigTrend returns position buckets per finished non-subset run since since.
func (r *RankRepository) GetConfigTrend(ctx context.Context, configID uuid.UUID, device string, since time.Time) ([]rank.TrendRow, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT r.id, r.started_at, r.keywords_total,
			COALESCE(SUM(CASE WHEN s.position BETWEEN 1 AND 3 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN s.position BETWEEN 4 AND 10 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN s.position BETWEEN 11 AND 20 THEN 1 ELSE 0 END), 0),
			COUNT(s.id)
		FROM rank_check_runs r
		LEFT JOIN rank_snapshots s ON s.run_id = r.id AND s.device = ?
		WHERE r.config_id = ? AND r.status IN ('completed', 'partial')
		  AND r.is_subset_run = 0 AND r.started_at >= ?
		GROUP BY r.id, r.started_at, r.keywords_total
		ORDER BY r.started_at ASC, r.id ASC
	`, domain.SanitizeNUL(device), configID.String(), FormatTime(since))
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return collectRankRowsSQ(rows, func(row rowScanner) (rank.TrendRow, error) {
		var (
			t               rank.TrendRow
			idStr, startStr string
		)
		if err := row.Scan(&idStr, &startStr, &t.KeywordsTotal, &t.Top3, &t.Top4to10, &t.Top11to20, &t.Total); err != nil {
			return rank.TrendRow{}, err
		}
		var err error
		if t.RunID, err = rankParseUUID(idStr); err != nil {
			return rank.TrendRow{}, err
		}
		if t.StartedAt, err = ParseTime(startStr); err != nil {
			return rank.TrendRow{}, err
		}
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

	rows, err := r.db.ReadDB().QueryContext(ctx, `SELECT `+rankRunColsSQ+` FROM rank_check_runs r
		WHERE r.config_id = ? AND r.status IN ('completed', 'partial') AND r.is_subset_run = 0
		ORDER BY r.started_at DESC, r.id DESC LIMIT ?`, configID.String(), runLimit)
	if err != nil {
		return rank.MatrixData{}, mapRepoSQError(err, "")
	}
	runs, err := collectRankRowsSQ(rows, func(row rowScanner) (rank.Run, error) { return scanRankRunSQ(row) })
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
			removed, err = r.removedKeywordSQ(ctx, configID, *keywordID)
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
	runArgs, err := rankUUIDArgs(runIDs)
	if err != nil {
		return rank.MatrixData{}, err
	}
	kwArgs, err := rankUUIDArgs(kwIDs)
	if err != nil {
		return rank.MatrixData{}, err
	}
	args := append(append(runArgs, domain.SanitizeNUL(device)), kwArgs...)
	rows, err = r.db.ReadDB().QueryContext(ctx, `SELECT `+rankSnapshotColsSQ+` FROM rank_snapshots s
		WHERE s.run_id IN (`+rankPlaceholders(len(runIDs))+`) AND s.device = ?
		  AND s.keyword_id IN (`+rankPlaceholders(len(kwIDs))+`)
		ORDER BY s.checked_at ASC, s.keyword_id ASC, s.id ASC`, args...)
	if err != nil {
		return rank.MatrixData{}, mapRepoSQError(err, "")
	}
	out.Snapshots, err = collectRankRowsSQ(rows, scanRankSnapshotSQ)
	if err != nil {
		return rank.MatrixData{}, err
	}
	return out, nil
}

// removedKeywordSQ synthesizes a removed keyword from its finished snapshots: the newest
// keyword text, and the start of its first run as created_at. It returns nil when the
// keyword has no finished snapshot.
func (r *RankRepository) removedKeywordSQ(ctx context.Context, configID, keywordID uuid.UUID) (*rank.Keyword, error) {
	var projStr, firstStarted string
	k := rank.Keyword{ID: keywordID, ConfigID: configID}
	err := r.db.ReadDB().QueryRowContext(ctx, `SELECT s.project_id, s.keyword, MIN(r.started_at) OVER ()`+rankFinishedSnapshotsSQ+`
		AND s.keyword_id = ?
		ORDER BY s.checked_at DESC, s.id DESC LIMIT 1`, configID.String(), keywordID.String()).Scan(&projStr, &k.Keyword, &firstStarted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	if k.ProjectID, err = rankParseUUID(projStr); err != nil {
		return nil, err
	}
	if k.CreatedAt, err = ParseTime(firstStarted); err != nil {
		return nil, err
	}
	return &k, nil
}
