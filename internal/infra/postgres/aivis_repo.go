package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	aivisDefaultListRunsLimit = 20
	aivisMaxListRunsLimit     = 400
	aivisDefaultTrendMaxRuns  = 400
	aivisHistoryMaxRuns       = 50
)

const aivisTrackerSelectCols = `
	id, project_id, target_brand_name, target_brand_domain,
	brand_aliases, competitors_json, enabled, active_engines,
	country_code, location_code, language_code, schedule_interval,
	schedule_id, next_check_at, last_skip_reason, created_at, updated_at
`

const aivisPromptSelectCols = `
	id, project_id, tracker_id, topic, text, paused,
	archived_at, replaces_prompt_id, created_at, updated_at
`

const aivisRunSelectCols = `
	id, project_id, tracker_id, job_id, trigger, status,
	country_code, location_code, language_code, engines_snapshot,
	expected_count, answered_count, no_answer_count, failed_count, pending_count,
	engine_counts_json, evaluator_mode, evaluator_degraded,
	late_read_deadline_at, created_at, completed_at
`

const aivisRunSelectColsPrefixed = `
	r.id, r.project_id, r.tracker_id, r.job_id, r.trigger, r.status,
	r.country_code, r.location_code, r.language_code, r.engines_snapshot,
	r.expected_count, r.answered_count, r.no_answer_count, r.failed_count, r.pending_count,
	r.engine_counts_json, r.evaluator_mode, r.evaluator_degraded,
	r.late_read_deadline_at, r.created_at, r.completed_at
`

const aivisObservationSelectCols = `
	id, project_id, run_id, prompt_id, engine, branded,
	collection_status, outcome_status, external_task_id, model_name,
	raw_answer_markdown, cleaned_answer_text, raw_metadata_json,
	error_code, error_message, collected_at, created_at, updated_at
`

const aivisObservationSelectColsPrefixed = `
	o.id, o.project_id, o.run_id, o.prompt_id, o.engine, o.branded,
	o.collection_status, o.outcome_status, o.external_task_id, o.model_name,
	o.raw_answer_markdown, o.cleaned_answer_text, o.raw_metadata_json,
	o.error_code, o.error_message, o.collected_at, o.created_at, o.updated_at
`

// AIVisRepository implements aivis.Repository over PostgreSQL public.ai_*.
type AIVisRepository struct {
	pool *pgxpool.Pool
}

var _ aivis.Repository = (*AIVisRepository)(nil)

// NewAIVisRepository constructs a PostgreSQL-backed aivis.Repository.
func NewAIVisRepository(pool *pgxpool.Pool) aivis.Repository {
	return &AIVisRepository{pool: pool}
}

func mapAIVisPGError(err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if msg := strings.TrimSpace(notFoundMsg); msg != "" {
			return fmt.Errorf("%w: %s", domain.ErrNotFound, msg)
		}
		return domain.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			switch pgErr.ConstraintName {
			case "ai_prompts_tracker_active_text_uidx":
				return aivis.ErrDuplicatePrompt("")
			case "ai_runs_one_active_per_tracker_uidx":
				return aivis.NewRunInProgressError(uuid.Nil, "")
			default:
				return fmt.Errorf("%w: ai visibility conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
			}
		case pgCodeForeignKeyViolation:
			if msg := strings.TrimSpace(notFoundMsg); msg != "" {
				return fmt.Errorf("%w: %s (%s)", domain.ErrNotFound, msg, pgErr.ConstraintName)
			}
			return fmt.Errorf("%w: referenced record not found (%s)", domain.ErrNotFound, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: ai visibility constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
}

func aivisIsPGUniqueConstraint(err error, constraintName string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgCodeUniqueViolation && pgErr.ConstraintName == constraintName
}

func aivisNowOrUTC(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func aivisSanitizeAliases(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, domain.SanitizeNUL(s))
	}
	return out
}

func aivisSanitizeCompetitors(in []aivis.TrackerCompetitor) []aivis.TrackerCompetitor {
	out := make([]aivis.TrackerCompetitor, 0, len(in))
	for _, c := range in {
		clean := aivis.TrackerCompetitor{
			Name:   domain.SanitizeNUL(c.Name),
			Domain: domain.SanitizeNUL(c.Domain),
		}
		if len(c.Aliases) > 0 {
			clean.Aliases = aivisSanitizeAliases(c.Aliases)
		}
		out = append(out, clean)
	}
	return out
}

func aivisSanitizeEngines(in []aivis.Engine) []aivis.Engine {
	out := make([]aivis.Engine, 0, len(in))
	for _, e := range in {
		out = append(out, aivis.Engine(domain.SanitizeNUL(string(e))))
	}
	return out
}

func aivisMarshalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return domain.SanitizeNULJSON(raw), nil
}

func aivisSanitizeRawObject(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}")
	}
	return domain.SanitizeNULJSON(trimmed)
}

func aivisComputeInitialRunCounts(engines []aivis.Engine, obs []aivis.Observation) (int, int, int, int, int, map[aivis.Engine]aivis.EngineRunCounts) {
	byEngine := make(map[aivis.Engine]aivis.EngineRunCounts, len(engines))
	for _, e := range engines {
		byEngine[e] = aivis.EngineRunCounts{}
	}
	var expected, answered, noAnswer, failed, pending int
	for _, o := range obs {
		cs := o.CollectionStatus
		if cs == "" {
			cs = aivis.CollectionStatusPending
		}
		c := byEngine[o.Engine]
		c.Expected++
		expected++
		switch cs {
		case aivis.CollectionStatusPending:
			c.Pending++
			pending++
		case aivis.CollectionStatusCompleted:
			if o.OutcomeStatus != nil && *o.OutcomeStatus == aivis.OutcomeStatusNoAnswer {
				c.NoAnswer++
				noAnswer++
			} else {
				c.Answered++
				answered++
			}
		case aivis.CollectionStatusFailed:
			c.Failed++
			failed++
		}
		byEngine[o.Engine] = c
	}
	return expected, answered, noAnswer, failed, pending, byEngine
}

func scanAIVisTracker(row pgx.Row) (aivis.Tracker, error) {
	var (
		t              aivis.Tracker
		aliasesRaw     []byte
		competitorsRaw []byte
		enginesRaw     []byte
		intervalStr    string
	)
	if err := row.Scan(
		&t.ID,
		&t.ProjectID,
		&t.TargetBrandName,
		&t.TargetBrandDomain,
		&aliasesRaw,
		&competitorsRaw,
		&t.Enabled,
		&enginesRaw,
		&t.CountryCode,
		&t.LocationCode,
		&t.LanguageCode,
		&intervalStr,
		&t.ScheduleID,
		&t.NextCheckAt,
		&t.LastSkipReason,
		&t.CreatedAt,
		&t.UpdatedAt,
	); err != nil {
		return aivis.Tracker{}, err
	}
	t.ScheduleInterval = aivis.ScheduleInterval(intervalStr)
	t.BrandAliases = make([]string, 0)
	if len(aliasesRaw) > 0 {
		if err := json.Unmarshal(aliasesRaw, &t.BrandAliases); err != nil {
			return aivis.Tracker{}, fmt.Errorf("%w: unmarshal brand_aliases: %v", domain.ErrDatabase, err)
		}
		if t.BrandAliases == nil {
			t.BrandAliases = make([]string, 0)
		}
	}
	t.Competitors = make([]aivis.TrackerCompetitor, 0)
	if len(competitorsRaw) > 0 {
		if err := json.Unmarshal(competitorsRaw, &t.Competitors); err != nil {
			return aivis.Tracker{}, fmt.Errorf("%w: unmarshal competitors_json: %v", domain.ErrDatabase, err)
		}
		if t.Competitors == nil {
			t.Competitors = make([]aivis.TrackerCompetitor, 0)
		}
	}
	t.ActiveEngines = make([]aivis.Engine, 0)
	if len(enginesRaw) > 0 {
		if err := json.Unmarshal(enginesRaw, &t.ActiveEngines); err != nil {
			return aivis.Tracker{}, fmt.Errorf("%w: unmarshal active_engines: %v", domain.ErrDatabase, err)
		}
		if t.ActiveEngines == nil {
			t.ActiveEngines = make([]aivis.Engine, 0)
		}
	}
	return t, nil
}

func scanAIVisPrompt(row pgx.Row) (aivis.Prompt, error) {
	var p aivis.Prompt
	if err := row.Scan(
		&p.ID,
		&p.ProjectID,
		&p.TrackerID,
		&p.Topic,
		&p.Text,
		&p.Paused,
		&p.ArchivedAt,
		&p.ReplacesPromptID,
		&p.CreatedAt,
		&p.UpdatedAt,
	); err != nil {
		return aivis.Prompt{}, err
	}
	return p, nil
}

func scanAIVisRun(row pgx.Row) (aivis.Run, error) {
	var (
		r               aivis.Run
		enginesRaw      []byte
		engineCountsRaw []byte
	)
	if err := row.Scan(
		&r.ID,
		&r.ProjectID,
		&r.TrackerID,
		&r.JobID,
		&r.Trigger,
		&r.Status,
		&r.CountryCode,
		&r.LocationCode,
		&r.LanguageCode,
		&enginesRaw,
		&r.ExpectedCount,
		&r.AnsweredCount,
		&r.NoAnswerCount,
		&r.FailedCount,
		&r.PendingCount,
		&engineCountsRaw,
		&r.EvaluatorMode,
		&r.EvaluatorDegraded,
		&r.LateReadDeadlineAt,
		&r.CreatedAt,
		&r.CompletedAt,
	); err != nil {
		return aivis.Run{}, err
	}
	if err := decodeAIVisRunJSON(&r, enginesRaw, engineCountsRaw); err != nil {
		return aivis.Run{}, err
	}
	return r, nil
}

func decodeAIVisRunJSON(r *aivis.Run, enginesRaw, engineCountsRaw []byte) error {
	r.EnginesSnapshot = make([]aivis.Engine, 0)
	if len(enginesRaw) > 0 {
		if err := json.Unmarshal(enginesRaw, &r.EnginesSnapshot); err != nil {
			return fmt.Errorf("%w: unmarshal engines_snapshot: %v", domain.ErrDatabase, err)
		}
		if r.EnginesSnapshot == nil {
			r.EnginesSnapshot = make([]aivis.Engine, 0)
		}
	}
	r.EngineCounts = make(map[aivis.Engine]aivis.EngineRunCounts)
	if len(engineCountsRaw) > 0 {
		if err := json.Unmarshal(engineCountsRaw, &r.EngineCounts); err != nil {
			return fmt.Errorf("%w: unmarshal engine_counts_json: %v", domain.ErrDatabase, err)
		}
		if r.EngineCounts == nil {
			r.EngineCounts = make(map[aivis.Engine]aivis.EngineRunCounts)
		}
	}
	return nil
}

func scanAIVisObservation(row pgx.Row) (aivis.Observation, error) {
	var (
		o          aivis.Observation
		engineStr  string
		rawMetaBuf []byte
	)
	if err := row.Scan(
		&o.ID,
		&o.ProjectID,
		&o.RunID,
		&o.PromptID,
		&engineStr,
		&o.Branded,
		&o.CollectionStatus,
		&o.OutcomeStatus,
		&o.ExternalTaskID,
		&o.ModelName,
		&o.RawAnswerMarkdown,
		&o.CleanedAnswerText,
		&rawMetaBuf,
		&o.ErrorCode,
		&o.ErrorMessage,
		&o.CollectedAt,
		&o.CreatedAt,
		&o.UpdatedAt,
	); err != nil {
		return aivis.Observation{}, err
	}
	o.Engine = aivis.Engine(engineStr)
	if len(bytes.TrimSpace(rawMetaBuf)) == 0 {
		o.RawMetadataJSON = json.RawMessage("{}")
	} else {
		o.RawMetadataJSON = json.RawMessage(append([]byte(nil), rawMetaBuf...))
	}
	return o, nil
}

// GetTrackerByProject returns the project's tracker, or (nil, nil) when absent.
func (r *AIVisRepository) GetTrackerByProject(ctx context.Context, projectID uuid.UUID) (*aivis.Tracker, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+aivisTrackerSelectCols+` FROM public.ai_trackers WHERE project_id = $1`, projectID)
	t, err := scanAIVisTracker(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, mapAIVisPGError(err, "tracker not found")
	}
	return &t, nil
}

// UpsertTracker creates or updates the project's single ai_trackers row.
func (r *AIVisRepository) UpsertTracker(ctx context.Context, t aivis.Tracker) (aivis.Tracker, error) {
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	createdAt := aivisNowOrUTC(t.CreatedAt)
	updatedAt := aivisNowOrUTC(t.UpdatedAt)

	aliasesJSON, err := aivisMarshalJSON(aivisSanitizeAliases(t.BrandAliases))
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: marshal brand_aliases: %v", domain.ErrValidation, err)
	}
	competitorsJSON, err := aivisMarshalJSON(aivisSanitizeCompetitors(t.Competitors))
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: marshal competitors_json: %v", domain.ErrValidation, err)
	}
	enginesJSON, err := aivisMarshalJSON(aivisSanitizeEngines(t.ActiveEngines))
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: marshal active_engines: %v", domain.ErrValidation, err)
	}

	interval := t.ScheduleInterval
	if interval == "" {
		interval = aivis.ScheduleIntervalWeekly
	}

	row := r.pool.QueryRow(ctx, `
		INSERT INTO public.ai_trackers (
			id, project_id, target_brand_name, target_brand_domain,
			brand_aliases, competitors_json, enabled, active_engines,
			country_code, location_code, language_code, schedule_interval,
			schedule_id, next_check_at, last_skip_reason, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4,
			$5::jsonb, $6::jsonb, $7, $8::jsonb,
			$9, $10, $11, $12,
			$13, $14, $15, $16, $17
		)
		ON CONFLICT (project_id) DO UPDATE SET
			target_brand_name   = EXCLUDED.target_brand_name,
			target_brand_domain = EXCLUDED.target_brand_domain,
			brand_aliases       = EXCLUDED.brand_aliases,
			competitors_json    = EXCLUDED.competitors_json,
			enabled             = EXCLUDED.enabled,
			active_engines      = EXCLUDED.active_engines,
			country_code        = EXCLUDED.country_code,
			location_code       = EXCLUDED.location_code,
			language_code       = EXCLUDED.language_code,
			schedule_interval   = EXCLUDED.schedule_interval,
			schedule_id         = EXCLUDED.schedule_id,
			next_check_at       = EXCLUDED.next_check_at,
			last_skip_reason    = EXCLUDED.last_skip_reason,
			updated_at          = EXCLUDED.updated_at
		RETURNING `+aivisTrackerSelectCols,
		t.ID,
		t.ProjectID,
		sanitizeStringPtr(t.TargetBrandName),
		sanitizeStringPtr(t.TargetBrandDomain),
		string(aliasesJSON),
		string(competitorsJSON),
		t.Enabled,
		string(enginesJSON),
		domain.SanitizeNUL(t.CountryCode),
		t.LocationCode,
		domain.SanitizeNUL(t.LanguageCode),
		domain.SanitizeNUL(string(interval)),
		t.ScheduleID,
		t.NextCheckAt,
		sanitizeStringPtr(t.LastSkipReason),
		createdAt,
		updatedAt,
	)

	saved, err := scanAIVisTracker(row)
	if err != nil {
		return aivis.Tracker{}, mapAIVisPGError(err, "project not found")
	}
	return saved, nil
}

// InsertTrackerIfAbsent idempotently creates a tracker and its initial prompts only when absent.
func (r *AIVisRepository) InsertTrackerIfAbsent(ctx context.Context, t aivis.Tracker, initialPrompts []aivis.Prompt) (bool, aivis.Tracker, error) {
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	createdAt := aivisNowOrUTC(t.CreatedAt)
	updatedAt := aivisNowOrUTC(t.UpdatedAt)

	aliasesJSON, err := aivisMarshalJSON(aivisSanitizeAliases(t.BrandAliases))
	if err != nil {
		return false, aivis.Tracker{}, fmt.Errorf("%w: marshal brand_aliases: %v", domain.ErrValidation, err)
	}
	competitorsJSON, err := aivisMarshalJSON(aivisSanitizeCompetitors(t.Competitors))
	if err != nil {
		return false, aivis.Tracker{}, fmt.Errorf("%w: marshal competitors_json: %v", domain.ErrValidation, err)
	}
	enginesJSON, err := aivisMarshalJSON(aivisSanitizeEngines(t.ActiveEngines))
	if err != nil {
		return false, aivis.Tracker{}, fmt.Errorf("%w: marshal active_engines: %v", domain.ErrValidation, err)
	}

	interval := t.ScheduleInterval
	if interval == "" {
		interval = aivis.ScheduleIntervalWeekly
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisPGError(err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		INSERT INTO public.ai_trackers (
			id, project_id, target_brand_name, target_brand_domain,
			brand_aliases, competitors_json, enabled, active_engines,
			country_code, location_code, language_code, schedule_interval,
			schedule_id, next_check_at, last_skip_reason, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4,
			$5::jsonb, $6::jsonb, $7, $8::jsonb,
			$9, $10, $11, $12,
			$13, $14, $15, $16, $17
		)
		ON CONFLICT (project_id) DO NOTHING
	`,
		t.ID,
		t.ProjectID,
		sanitizeStringPtr(t.TargetBrandName),
		sanitizeStringPtr(t.TargetBrandDomain),
		string(aliasesJSON),
		string(competitorsJSON),
		t.Enabled,
		string(enginesJSON),
		domain.SanitizeNUL(t.CountryCode),
		t.LocationCode,
		domain.SanitizeNUL(t.LanguageCode),
		domain.SanitizeNUL(string(interval)),
		t.ScheduleID,
		t.NextCheckAt,
		sanitizeStringPtr(t.LastSkipReason),
		createdAt,
		updatedAt,
	)
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisPGError(err, "project not found")
	}

	created := tag.RowsAffected() == 1
	if created {
		for _, p := range initialPrompts {
			pid := p.ID
			if pid == uuid.Nil {
				pid = uuid.New()
			}
			topic := strings.TrimSpace(domain.SanitizeNUL(p.Topic))
			if topic == "" {
				topic = aivis.DefaultTopic
			}
			pCreated := createdAt
			if !p.CreatedAt.IsZero() {
				pCreated = p.CreatedAt.UTC()
			}
			pUpdated := updatedAt
			if !p.UpdatedAt.IsZero() {
				pUpdated = p.UpdatedAt.UTC()
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.ai_prompts (
					id, project_id, tracker_id, topic, text, paused,
					archived_at, replaces_prompt_id, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, NULL, NULL, $7, $8)
				ON CONFLICT (tracker_id, text) WHERE archived_at IS NULL DO NOTHING
			`,
				pid,
				t.ProjectID,
				t.ID,
				topic,
				domain.SanitizeNUL(p.Text),
				p.Paused,
				pCreated,
				pUpdated,
			); err != nil {
				return false, aivis.Tracker{}, mapAIVisPGError(err, "tracker not found")
			}
		}
	}

	stored, err := scanAIVisTracker(tx.QueryRow(ctx, `SELECT `+aivisTrackerSelectCols+` FROM public.ai_trackers WHERE project_id = $1`, t.ProjectID))
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisPGError(err, "tracker not found")
	}

	if err := tx.Commit(ctx); err != nil {
		return false, aivis.Tracker{}, mapAIVisPGError(err, "")
	}
	return created, stored, nil
}

// UpdateTrackerSchedule updates schedule metadata on a project's tracker.
func (r *AIVisRepository) UpdateTrackerSchedule(ctx context.Context, projectID uuid.UUID, enabled bool, interval aivis.ScheduleInterval, scheduleID *uuid.UUID, nextCheckAt *time.Time, lastSkipReason *string) (aivis.Tracker, error) {
	if interval == "" {
		interval = aivis.ScheduleIntervalWeekly
	}
	row := r.pool.QueryRow(ctx, `
		UPDATE public.ai_trackers
		SET enabled          = $1,
		    schedule_interval = $2,
		    schedule_id      = $3,
		    next_check_at    = $4,
		    last_skip_reason = $5,
		    updated_at       = NOW()
		WHERE project_id = $6
		RETURNING `+aivisTrackerSelectCols,
		enabled,
		domain.SanitizeNUL(string(interval)),
		scheduleID,
		nextCheckAt,
		sanitizeStringPtr(lastSkipReason),
		projectID,
	)
	t, err := scanAIVisTracker(row)
	if err != nil {
		return aivis.Tracker{}, mapAIVisPGError(err, "tracker not found")
	}
	return t, nil
}

// SetTrackerSkipReason updates or clears last_skip_reason on a project's tracker.
func (r *AIVisRepository) SetTrackerSkipReason(ctx context.Context, projectID uuid.UUID, reason *string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.ai_trackers
		SET last_skip_reason = $1,
		    updated_at       = NOW()
		WHERE project_id = $2
	`, sanitizeStringPtr(reason), projectID)
	if err != nil {
		return mapAIVisPGError(err, "tracker not found")
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: tracker for project %s not found", domain.ErrNotFound, projectID)
	}
	return nil
}

// ListPrompts lists active (or all including archived) prompts for trackerID.
func (r *AIVisRepository) ListPrompts(ctx context.Context, trackerID uuid.UUID, includeArchived bool) ([]aivis.Prompt, error) {
	query := `SELECT ` + aivisPromptSelectCols + ` FROM public.ai_prompts WHERE tracker_id = $1`
	if !includeArchived {
		query += ` AND archived_at IS NULL`
	}
	query += ` ORDER BY (archived_at IS NOT NULL) ASC, topic ASC, created_at ASC, id ASC`

	rows, err := r.pool.Query(ctx, query, trackerID)
	if err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.Prompt, 0)
	for rows.Next() {
		p, scanErr := scanAIVisPrompt(rows)
		if scanErr != nil {
			return nil, mapAIVisPGError(scanErr, "")
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	return out, nil
}

// GetPrompt returns one prompt scoped to projectID.
func (r *AIVisRepository) GetPrompt(ctx context.Context, projectID, promptID uuid.UUID) (aivis.Prompt, error) {
	p, err := scanAIVisPrompt(r.pool.QueryRow(ctx, `
		SELECT `+aivisPromptSelectCols+`
		FROM public.ai_prompts
		WHERE project_id = $1 AND id = $2
	`, projectID, promptID))
	if err != nil {
		return aivis.Prompt{}, mapAIVisPGError(err, "prompt not found")
	}
	return p, nil
}

// ApplyPromptMutations atomically archives, adds, updates metadata, and replaces immutable prompt text.
func (r *AIVisRepository) ApplyPromptMutations(ctx context.Context, projectID, trackerID uuid.UUID, edits []aivis.PromptMutationOp, archiveIDs []uuid.UUID, now time.Time) (aivis.PromptMutationResult, error) {
	nowUTC := aivisNowOrUTC(now)
	res := aivis.PromptMutationResult{
		Prompts: make([]aivis.Prompt, 0, len(edits)),
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return aivis.PromptMutationResult{}, mapAIVisPGError(err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize concurrent prompt mutations per tracker and verify tracker ownership.
	var lockedTrackerID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT id FROM public.ai_trackers
		WHERE id = $1 AND project_id = $2
		FOR UPDATE
	`, trackerID, projectID).Scan(&lockedTrackerID); err != nil {
		return aivis.PromptMutationResult{}, mapAIVisPGError(err, "tracker not found")
	}

	// Archive requested prompt IDs first so subsequent adds/edits can reuse their text cleanly.
	for _, aid := range archiveIDs {
		tag, err := tx.Exec(ctx, `
			UPDATE public.ai_prompts
			SET archived_at = $1,
			    updated_at  = $1
			WHERE id = $2
			  AND project_id = $3
			  AND tracker_id = $4
			  AND archived_at IS NULL
		`, nowUTC, aid, projectID, trackerID)
		if err != nil {
			return aivis.PromptMutationResult{}, mapAIVisPGError(err, "prompt not found")
		}
		if tag.RowsAffected() > 0 {
			res.Archived++
		}
	}

	for _, op := range edits {
		text := domain.SanitizeNUL(op.Text)
		topic := strings.TrimSpace(domain.SanitizeNUL(op.Topic))
		if topic == "" {
			topic = aivis.DefaultTopic
		}

		if op.ID != nil {
			oldPrompt, err := scanAIVisPrompt(tx.QueryRow(ctx, `
				SELECT `+aivisPromptSelectCols+`
				FROM public.ai_prompts
				WHERE id = $1 AND project_id = $2 AND tracker_id = $3 AND archived_at IS NULL
			`, *op.ID, projectID, trackerID))
			if err != nil {
				return aivis.PromptMutationResult{}, mapAIVisPGError(err, "prompt not found")
			}

			if text == oldPrompt.Text {
				updated, err := scanAIVisPrompt(tx.QueryRow(ctx, `
					UPDATE public.ai_prompts
					SET topic      = $1,
					    paused     = $2,
					    updated_at = $3
					WHERE id = $4 AND project_id = $5 AND tracker_id = $6
					RETURNING `+aivisPromptSelectCols,
					topic, op.Paused, nowUTC, oldPrompt.ID, projectID, trackerID,
				))
				if err != nil {
					return aivis.PromptMutationResult{}, mapAIVisPGError(err, "prompt not found")
				}
				res.Updated++
				res.Prompts = append(res.Prompts, updated)
				continue
			}

			// Immutable text change: reject if another active prompt has exact target text.
			var dupExists bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM public.ai_prompts
					WHERE tracker_id = $1 AND text = $2 AND archived_at IS NULL AND id <> $3
				)
			`, trackerID, text, oldPrompt.ID).Scan(&dupExists); err != nil {
				return aivis.PromptMutationResult{}, mapAIVisPGError(err, "")
			}
			if dupExists {
				return aivis.PromptMutationResult{}, aivis.ErrDuplicatePrompt("")
			}

			// Archive old row.
			if _, err := tx.Exec(ctx, `
				UPDATE public.ai_prompts
				SET archived_at = $1,
				    updated_at  = $1
				WHERE id = $2 AND project_id = $3 AND tracker_id = $4
			`, nowUTC, oldPrompt.ID, projectID, trackerID); err != nil {
				return aivis.PromptMutationResult{}, mapAIVisPGError(err, "prompt not found")
			}
			res.Archived++

			// Restore matching archived prompt if one exists, otherwise insert a replacement row.
			var archivedID uuid.UUID
			findErr := tx.QueryRow(ctx, `
				SELECT id
				FROM public.ai_prompts
				WHERE tracker_id = $1 AND text = $2 AND archived_at IS NOT NULL
				ORDER BY archived_at DESC, created_at DESC
				LIMIT 1
			`, trackerID, text).Scan(&archivedID)
			if findErr == nil {
				restored, err := scanAIVisPrompt(tx.QueryRow(ctx, `
					UPDATE public.ai_prompts
					SET archived_at        = NULL,
					    topic              = $1,
					    paused             = $2,
					    replaces_prompt_id = COALESCE(replaces_prompt_id, $3),
					    updated_at         = $4
					WHERE id = $5 AND project_id = $6 AND tracker_id = $7
					RETURNING `+aivisPromptSelectCols,
					topic, op.Paused, oldPrompt.ID, nowUTC, archivedID, projectID, trackerID,
				))
				if err != nil {
					return aivis.PromptMutationResult{}, mapAIVisPGError(err, "prompt not found")
				}
				res.Restored++
				res.Updated++
				res.Prompts = append(res.Prompts, restored)
				continue
			}
			if !errors.Is(findErr, pgx.ErrNoRows) {
				return aivis.PromptMutationResult{}, mapAIVisPGError(findErr, "")
			}

			newID := uuid.New()
			inserted, err := scanAIVisPrompt(tx.QueryRow(ctx, `
				INSERT INTO public.ai_prompts (
					id, project_id, tracker_id, topic, text, paused,
					archived_at, replaces_prompt_id, created_at, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, $8, $8)
				RETURNING `+aivisPromptSelectCols,
				newID, projectID, trackerID, topic, text, op.Paused, oldPrompt.ID, nowUTC,
			))
			if err != nil {
				return aivis.PromptMutationResult{}, mapAIVisPGError(err, "tracker not found")
			}
			res.Updated++
			res.Prompts = append(res.Prompts, inserted)
			continue
		}

		// Bulk add (op.ID == nil): skip active duplicates, restore archived matches, otherwise insert.
		var activeExists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM public.ai_prompts
				WHERE tracker_id = $1 AND text = $2 AND archived_at IS NULL
			)
		`, trackerID, text).Scan(&activeExists); err != nil {
			return aivis.PromptMutationResult{}, mapAIVisPGError(err, "")
		}
		if activeExists {
			res.Skipped++
			continue
		}

		var archivedID uuid.UUID
		findErr := tx.QueryRow(ctx, `
			SELECT id
			FROM public.ai_prompts
			WHERE tracker_id = $1 AND text = $2 AND archived_at IS NOT NULL
			ORDER BY archived_at DESC, created_at DESC
			LIMIT 1
		`, trackerID, text).Scan(&archivedID)
		if findErr == nil {
			restored, err := scanAIVisPrompt(tx.QueryRow(ctx, `
				UPDATE public.ai_prompts
				SET archived_at = NULL,
				    topic       = $1,
				    paused      = $2,
				    updated_at  = $3
				WHERE id = $4 AND project_id = $5 AND tracker_id = $6
				RETURNING `+aivisPromptSelectCols,
				topic, op.Paused, nowUTC, archivedID, projectID, trackerID,
			))
			if err != nil {
				return aivis.PromptMutationResult{}, mapAIVisPGError(err, "prompt not found")
			}
			res.Restored++
			res.Prompts = append(res.Prompts, restored)
			continue
		}
		if !errors.Is(findErr, pgx.ErrNoRows) {
			return aivis.PromptMutationResult{}, mapAIVisPGError(findErr, "")
		}

		newID := uuid.New()
		inserted, err := scanAIVisPrompt(tx.QueryRow(ctx, `
			INSERT INTO public.ai_prompts (
				id, project_id, tracker_id, topic, text, paused,
				archived_at, replaces_prompt_id, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, NULL, NULL, $7, $7)
			RETURNING `+aivisPromptSelectCols,
			newID, projectID, trackerID, topic, text, op.Paused, nowUTC,
		))
		if err != nil {
			return aivis.PromptMutationResult{}, mapAIVisPGError(err, "tracker not found")
		}
		res.Created++
		res.Prompts = append(res.Prompts, inserted)
	}

	if err := tx.Commit(ctx); err != nil {
		return aivis.PromptMutationResult{}, mapAIVisPGError(err, "")
	}
	return res, nil
}

// CreateRunWithObservations atomically inserts an ai_runs row and seeds its ai_observations rows.
func (r *AIVisRepository) CreateRunWithObservations(ctx context.Context, run aivis.Run, obs []aivis.Observation) (aivis.Run, error) {
	if run.ID == uuid.Nil {
		run.ID = uuid.New()
	}
	createdAt := aivisNowOrUTC(run.CreatedAt)
	deadlineAt := run.LateReadDeadlineAt
	if deadlineAt.IsZero() {
		deadlineAt = createdAt.Add(aivis.LateReadWindow)
	} else {
		deadlineAt = deadlineAt.UTC()
	}
	status := run.Status
	if status == "" {
		status = aivis.RunStatusQueued
	}
	evalMode := run.EvaluatorMode
	if evalMode == "" {
		evalMode = "local"
	}

	engines := aivisSanitizeEngines(run.EnginesSnapshot)
	expected, answered, noAnswer, failed, pending, byEngine := aivisComputeInitialRunCounts(engines, obs)

	enginesJSON, err := aivisMarshalJSON(engines)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: marshal engines_snapshot: %v", domain.ErrValidation, err)
	}
	countsJSON, err := aivisMarshalJSON(byEngine)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: marshal engine_counts_json: %v", domain.ErrValidation, err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return aivis.Run{}, mapAIVisPGError(err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stored, err := scanAIVisRun(tx.QueryRow(ctx, `
		INSERT INTO public.ai_runs (
			id, project_id, tracker_id, job_id, trigger, status,
			country_code, location_code, language_code, engines_snapshot,
			expected_count, answered_count, no_answer_count, failed_count, pending_count,
			engine_counts_json, evaluator_mode, evaluator_degraded,
			late_read_deadline_at, created_at, completed_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10::jsonb,
			$11, $12, $13, $14, $15,
			$16::jsonb, $17, $18,
			$19, $20, $21
		)
		RETURNING `+aivisRunSelectCols,
		run.ID,
		run.ProjectID,
		run.TrackerID,
		run.JobID,
		domain.SanitizeNUL(run.Trigger),
		domain.SanitizeNUL(status),
		domain.SanitizeNUL(run.CountryCode),
		run.LocationCode,
		domain.SanitizeNUL(run.LanguageCode),
		string(enginesJSON),
		expected,
		answered,
		noAnswer,
		failed,
		pending,
		string(countsJSON),
		domain.SanitizeNUL(evalMode),
		run.EvaluatorDegraded,
		deadlineAt,
		createdAt,
		run.CompletedAt,
	))
	if err != nil {
		if aivisIsPGUniqueConstraint(err, "ai_runs_one_active_per_tracker_uidx") {
			_ = tx.Rollback(ctx)
			var activeID uuid.UUID
			_ = r.pool.QueryRow(ctx, `
				SELECT id FROM public.ai_runs
				WHERE tracker_id = $1 AND status IN ('queued', 'running')
				ORDER BY created_at DESC LIMIT 1
			`, run.TrackerID).Scan(&activeID)
			return aivis.Run{}, aivis.NewRunInProgressError(activeID, "")
		}
		return aivis.Run{}, mapAIVisPGError(err, "tracker or project not found")
	}

	for _, o := range obs {
		oid := o.ID
		if oid == uuid.Nil {
			oid = uuid.New()
		}
		cs := o.CollectionStatus
		if cs == "" {
			cs = aivis.CollectionStatusPending
		}
		oCreated := createdAt
		if !o.CreatedAt.IsZero() {
			oCreated = o.CreatedAt.UTC()
		}
		oUpdated := oCreated
		if !o.UpdatedAt.IsZero() {
			oUpdated = o.UpdatedAt.UTC()
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.ai_observations (
				id, project_id, run_id, prompt_id, engine, branded,
				collection_status, outcome_status, external_task_id, model_name,
				raw_answer_markdown, cleaned_answer_text, raw_metadata_json,
				error_code, error_message, collected_at, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9, $10,
				$11, $12, $13::jsonb,
				$14, $15, $16, $17, $18
			)
		`,
			oid,
			run.ProjectID,
			run.ID,
			o.PromptID,
			domain.SanitizeNUL(string(o.Engine)),
			o.Branded,
			domain.SanitizeNUL(cs),
			sanitizeStringPtr(o.OutcomeStatus),
			sanitizeStringPtr(o.ExternalTaskID),
			sanitizeStringPtr(o.ModelName),
			sanitizeStringPtr(o.RawAnswerMarkdown),
			sanitizeStringPtr(o.CleanedAnswerText),
			string(aivisSanitizeRawObject(o.RawMetadataJSON)),
			sanitizeStringPtr(o.ErrorCode),
			sanitizeStringPtr(o.ErrorMessage),
			o.CollectedAt,
			oCreated,
			oUpdated,
		); err != nil {
			return aivis.Run{}, mapAIVisPGError(err, "prompt or run not found")
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return aivis.Run{}, mapAIVisPGError(err, "")
	}
	return stored, nil
}

// AttachRunJob links a jobs.id onto an existing ai_runs row.
func (r *AIVisRepository) AttachRunJob(ctx context.Context, runID, jobID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `UPDATE public.ai_runs SET job_id = $1 WHERE id = $2`, jobID, runID)
	if err != nil {
		return mapAIVisPGError(err, "job or run not found")
	}
	if tag.RowsAffected() == 0 {
		return aivis.ErrRunNotFound("")
	}
	return nil
}

// GetRun returns one run scoped to projectID.
func (r *AIVisRepository) GetRun(ctx context.Context, projectID, runID uuid.UUID) (aivis.Run, error) {
	run, err := scanAIVisRun(r.pool.QueryRow(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM public.ai_runs
		WHERE project_id = $1 AND id = $2
	`, projectID, runID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return aivis.Run{}, aivis.ErrRunNotFound("")
		}
		return aivis.Run{}, mapAIVisPGError(err, "run not found")
	}
	return run, nil
}

// GetActiveRun returns the active (queued/running) run and linked jobs.status, or (nil, nil).
func (r *AIVisRepository) GetActiveRun(ctx context.Context, projectID uuid.UUID) (*aivis.ActiveRunJobState, error) {
	var (
		run             aivis.Run
		enginesRaw      []byte
		engineCountsRaw []byte
		jobStatus       *string
	)
	err := r.pool.QueryRow(ctx, `
		SELECT `+aivisRunSelectColsPrefixed+`, j.status
		FROM public.ai_runs r
		LEFT JOIN public.jobs j ON j.id = r.job_id
		WHERE r.project_id = $1
		  AND r.status IN ('queued', 'running')
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT 1
	`, projectID).Scan(
		&run.ID,
		&run.ProjectID,
		&run.TrackerID,
		&run.JobID,
		&run.Trigger,
		&run.Status,
		&run.CountryCode,
		&run.LocationCode,
		&run.LanguageCode,
		&enginesRaw,
		&run.ExpectedCount,
		&run.AnsweredCount,
		&run.NoAnswerCount,
		&run.FailedCount,
		&run.PendingCount,
		&engineCountsRaw,
		&run.EvaluatorMode,
		&run.EvaluatorDegraded,
		&run.LateReadDeadlineAt,
		&run.CreatedAt,
		&run.CompletedAt,
		&jobStatus,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, mapAIVisPGError(err, "")
	}
	if err := decodeAIVisRunJSON(&run, enginesRaw, engineCountsRaw); err != nil {
		return nil, err
	}
	return &aivis.ActiveRunJobState{
		Run:       run,
		JobStatus: jobStatus,
	}, nil
}

// GetLatestScheduledRun returns the newest non-manual (baseline or scheduled) run, or (nil, nil).
func (r *AIVisRepository) GetLatestScheduledRun(ctx context.Context, projectID uuid.UUID) (*aivis.Run, error) {
	run, err := scanAIVisRun(r.pool.QueryRow(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM public.ai_runs
		WHERE project_id = $1 AND trigger <> 'manual'
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, projectID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, mapAIVisPGError(err, "")
	}
	return &run, nil
}

// ListRuns returns newest runs for projectID bounded by limit.
func (r *AIVisRepository) ListRuns(ctx context.Context, projectID uuid.UUID, limit int) ([]aivis.Run, error) {
	if limit <= 0 {
		limit = aivisDefaultListRunsLimit
	}
	if limit > aivisMaxListRunsLimit {
		limit = aivisMaxListRunsLimit
	}

	rows, err := r.pool.Query(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM public.ai_runs
		WHERE project_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT $2
	`, projectID, limit)
	if err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.Run, 0)
	for rows.Next() {
		run, scanErr := scanAIVisRun(rows)
		if scanErr != nil {
			return nil, mapAIVisPGError(scanErr, "")
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	return out, nil
}

// HasScheduledOrBaselineRun reports whether projectID has any baseline or scheduled run.
func (r *AIVisRepository) HasScheduledOrBaselineRun(ctx context.Context, projectID uuid.UUID) (bool, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.ai_runs
			WHERE project_id = $1 AND trigger IN ('baseline', 'scheduled')
		)
	`, projectID).Scan(&exists); err != nil {
		return false, mapAIVisPGError(err, "")
	}
	return exists, nil
}

// TransitionRunToRunning transitions a queued run to running (idempotent if already running; false if terminal).
func (r *AIVisRepository) TransitionRunToRunning(ctx context.Context, runID uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.ai_runs
		SET status = 'running'
		WHERE id = $1 AND status IN ('queued', 'running')
	`, runID)
	if err != nil {
		return false, mapAIVisPGError(err, "")
	}
	return tag.RowsAffected() > 0, nil
}

// ListRunObservations returns all observations for runID scoped to projectID.
func (r *AIVisRepository) ListRunObservations(ctx context.Context, projectID, runID uuid.UUID) ([]aivis.Observation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+aivisObservationSelectCols+`
		FROM public.ai_observations
		WHERE project_id = $1 AND run_id = $2
		ORDER BY created_at ASC, id ASC
	`, projectID, runID)
	if err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.Observation, 0)
	for rows.Next() {
		o, scanErr := scanAIVisObservation(rows)
		if scanErr != nil {
			return nil, mapAIVisPGError(scanErr, "")
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	return out, nil
}

// SetObservationExternalTaskID stores the upstream standard-queue task ID on an observation.
func (r *AIVisRepository) SetObservationExternalTaskID(ctx context.Context, observationID uuid.UUID, taskID string, now time.Time) error {
	nowUTC := aivisNowOrUTC(now)
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.ai_observations
		SET external_task_id = $1,
		    updated_at       = $2
		WHERE id = $3
	`, domain.SanitizeNUL(taskID), nowUTC, observationID)
	if err != nil {
		return mapAIVisPGError(err, "observation not found")
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: observation %s not found", domain.ErrNotFound, observationID)
	}
	return nil
}

// PersistObservationEvidence atomically updates an observation and replaces its ai_sources and ai_matches.
func (r *AIVisRepository) PersistObservationEvidence(ctx context.Context, in aivis.ObservationEvidenceInput) error {
	collectedAt := aivisNowOrUTC(in.CollectedAt)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return mapAIVisPGError(err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var outcomePtr *string
	if strings.TrimSpace(in.OutcomeStatus) != "" {
		s := domain.SanitizeNUL(in.OutcomeStatus)
		outcomePtr = &s
	}

	tag, err := tx.Exec(ctx, `
		UPDATE public.ai_observations
		SET collection_status   = $1,
		    outcome_status      = $2,
		    external_task_id    = COALESCE($3, external_task_id),
		    model_name          = $4,
		    raw_answer_markdown = $5,
		    cleaned_answer_text = $6,
		    raw_metadata_json   = $7::jsonb,
		    error_code          = $8,
		    error_message       = $9,
		    collected_at        = $10,
		    updated_at          = $10
		WHERE id = $11 AND project_id = $12
	`,
		domain.SanitizeNUL(in.CollectionStatus),
		outcomePtr,
		sanitizeStringPtr(in.ExternalTaskID),
		sanitizeStringPtr(in.ModelName),
		sanitizeStringPtr(in.RawAnswerMarkdown),
		sanitizeStringPtr(in.CleanedAnswerText),
		string(aivisSanitizeRawObject(in.RawMetadataJSON)),
		sanitizeStringPtr(in.ErrorCode),
		sanitizeStringPtr(in.ErrorMessage),
		collectedAt,
		in.ObservationID,
		in.ProjectID,
	)
	if err != nil {
		return mapAIVisPGError(err, "observation not found")
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: observation %s not found", domain.ErrNotFound, in.ObservationID)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM public.ai_sources WHERE observation_id = $1 AND project_id = $2`, in.ObservationID, in.ProjectID); err != nil {
		return mapAIVisPGError(err, "")
	}
	for _, src := range in.Sources {
		sid := src.ID
		if sid == uuid.Nil {
			sid = uuid.New()
		}
		origin := src.SourceOrigin
		if origin == "" {
			origin = aivis.SourceOriginReference
		}
		srcCreated := collectedAt
		if !src.CreatedAt.IsZero() {
			srcCreated = src.CreatedAt.UTC()
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.ai_sources (
				id, project_id, observation_id, url, domain, title, rank, source_origin, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`,
			sid,
			in.ProjectID,
			in.ObservationID,
			domain.SanitizeNUL(src.URL),
			domain.SanitizeNUL(src.Domain),
			sanitizeStringPtr(src.Title),
			src.Rank,
			domain.SanitizeNUL(origin),
			srcCreated,
		); err != nil {
			return mapAIVisPGError(err, "observation not found")
		}
	}

	if err := aivisReplaceMatchesPG(ctx, tx, in.ProjectID, in.ObservationID, in.Matches, collectedAt); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return mapAIVisPGError(err, "")
	}
	return nil
}

// ReplaceObservationMatches atomically replaces ai_matches for one observation during re-evaluation.
func (r *AIVisRepository) ReplaceObservationMatches(ctx context.Context, projectID, observationID uuid.UUID, matches []aivis.Match) error {
	nowUTC := time.Now().UTC()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return mapAIVisPGError(err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM public.ai_observations WHERE id = $1 AND project_id = $2)
	`, observationID, projectID).Scan(&exists); err != nil {
		return mapAIVisPGError(err, "")
	}
	if !exists {
		return fmt.Errorf("%w: observation %s not found", domain.ErrNotFound, observationID)
	}

	if err := aivisReplaceMatchesPG(ctx, tx, projectID, observationID, matches, nowUTC); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return mapAIVisPGError(err, "")
	}
	return nil
}

func aivisReplaceMatchesPG(ctx context.Context, tx pgx.Tx, projectID, observationID uuid.UUID, matches []aivis.Match, defaultNow time.Time) error {
	if _, err := tx.Exec(ctx, `DELETE FROM public.ai_matches WHERE observation_id = $1 AND project_id = $2`, observationID, projectID); err != nil {
		return mapAIVisPGError(err, "")
	}
	for _, m := range matches {
		mid := m.ID
		if mid == uuid.Nil {
			mid = uuid.New()
		}
		spans := m.HighlightSpans
		if spans == nil {
			spans = []domain.AIVisibilityTextSpan{}
		}
		spansJSON, err := aivisMarshalJSON(spans)
		if err != nil {
			return fmt.Errorf("%w: marshal highlight_spans_json: %v", domain.ErrValidation, err)
		}
		mCreated := defaultNow
		if !m.CreatedAt.IsZero() {
			mCreated = m.CreatedAt.UTC()
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.ai_matches (
				id, project_id, observation_id, brand_name, brand_domain,
				is_target_brand, mentioned, cited, match_source,
				first_mention_offset, highlight_spans_json, sentiment, score, created_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9,
				$10, $11::jsonb, $12, $13, $14
			)
		`,
			mid,
			projectID,
			observationID,
			domain.SanitizeNUL(m.BrandName),
			domain.SanitizeNUL(m.BrandDomain),
			m.IsTargetBrand,
			m.Mentioned,
			m.Cited,
			domain.SanitizeNUL(m.MatchSource),
			m.FirstMentionOffset,
			string(spansJSON),
			sanitizeStringPtr(m.Sentiment),
			m.Score,
			mCreated,
		); err != nil {
			return mapAIVisPGError(err, "observation not found")
		}
	}
	return nil
}

// FailPendingObservations marks all pending observations in runID as failed.
func (r *AIVisRepository) FailPendingObservations(ctx context.Context, runID uuid.UUID, errorCode, errorMessage string, now time.Time) (int, error) {
	nowUTC := aivisNowOrUTC(now)
	tag, err := r.pool.Exec(ctx, `
		UPDATE public.ai_observations
		SET collection_status = 'failed',
		    outcome_status    = 'failed',
		    error_code        = $1,
		    error_message     = $2,
		    updated_at        = $3
		WHERE run_id = $4 AND collection_status = 'pending'
	`, domain.SanitizeNUL(errorCode), domain.SanitizeNUL(errorMessage), nowUTC, runID)
	if err != nil {
		return 0, mapAIVisPGError(err, "")
	}
	return int(tag.RowsAffected()), nil
}

// RecomputeRunCounts atomically recomputes 3-state + pending counts, engine_counts_json, evaluator metadata, and status.
func (r *AIVisRepository) RecomputeRunCounts(ctx context.Context, runID uuid.UUID, evaluatorMode string, evaluatorDegraded bool, finalize bool, now time.Time) (aivis.Run, error) {
	nowUTC := aivisNowOrUTC(now)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return aivis.Run{}, mapAIVisPGError(err, "")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := scanAIVisRun(tx.QueryRow(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM public.ai_runs
		WHERE id = $1
		FOR UPDATE
	`, runID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return aivis.Run{}, aivis.ErrRunNotFound("")
		}
		return aivis.Run{}, mapAIVisPGError(err, "run not found")
	}

	byEngine := make(map[aivis.Engine]aivis.EngineRunCounts, len(current.EnginesSnapshot))
	for _, e := range current.EnginesSnapshot {
		byEngine[e] = aivis.EngineRunCounts{}
	}

	rows, err := tx.Query(ctx, `
		SELECT
			engine,
			COUNT(*) AS expected_cnt,
			COUNT(*) FILTER (WHERE collection_status = 'completed' AND outcome_status = 'answered') AS answered_cnt,
			COUNT(*) FILTER (WHERE collection_status = 'completed' AND outcome_status = 'no_answer') AS no_answer_cnt,
			COUNT(*) FILTER (WHERE collection_status = 'failed'    AND outcome_status = 'failed') AS failed_cnt,
			COUNT(*) FILTER (WHERE collection_status = 'pending'   AND outcome_status IS NULL) AS pending_cnt
		FROM public.ai_observations
		WHERE run_id = $1
		GROUP BY engine
	`, runID)
	if err != nil {
		return aivis.Run{}, mapAIVisPGError(err, "")
	}

	var totalExpected, totalAnswered, totalNoAnswer, totalFailed, totalPending int
	for rows.Next() {
		var engStr string
		var c aivis.EngineRunCounts
		if err := rows.Scan(&engStr, &c.Expected, &c.Answered, &c.NoAnswer, &c.Failed, &c.Pending); err != nil {
			rows.Close()
			return aivis.Run{}, mapAIVisPGError(err, "")
		}
		byEngine[aivis.Engine(engStr)] = c
		totalExpected += c.Expected
		totalAnswered += c.Answered
		totalNoAnswer += c.NoAnswer
		totalFailed += c.Failed
		totalPending += c.Pending
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return aivis.Run{}, mapAIVisPGError(err, "")
	}
	rows.Close()

	newStatus := current.Status
	completedAt := current.CompletedAt
	isTerminal := current.Status == aivis.RunStatusCompleted || current.Status == aivis.RunStatusPartial || current.Status == aivis.RunStatusFailed
	if finalize || isTerminal {
		switch {
		case totalPending == 0 && totalFailed == 0:
			newStatus = aivis.RunStatusCompleted
		case totalAnswered+totalNoAnswer > 0:
			newStatus = aivis.RunStatusPartial
		default:
			newStatus = aivis.RunStatusFailed
		}
		if completedAt == nil {
			ts := nowUTC
			completedAt = &ts
		}
	}

	newEvalMode := current.EvaluatorMode
	if trimmed := strings.TrimSpace(domain.SanitizeNUL(evaluatorMode)); trimmed != "" {
		newEvalMode = trimmed
	}

	countsJSON, err := aivisMarshalJSON(byEngine)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: marshal engine_counts_json: %v", domain.ErrValidation, err)
	}

	updated, err := scanAIVisRun(tx.QueryRow(ctx, `
		UPDATE public.ai_runs
		SET expected_count     = $1,
		    answered_count     = $2,
		    no_answer_count    = $3,
		    failed_count       = $4,
		    pending_count      = $5,
		    engine_counts_json = $6::jsonb,
		    evaluator_mode     = $7,
		    evaluator_degraded = $8,
		    status             = $9,
		    completed_at       = $10
		WHERE id = $11
		RETURNING `+aivisRunSelectCols,
		totalExpected,
		totalAnswered,
		totalNoAnswer,
		totalFailed,
		totalPending,
		string(countsJSON),
		newEvalMode,
		evaluatorDegraded,
		newStatus,
		completedAt,
		runID,
	))
	if err != nil {
		return aivis.Run{}, mapAIVisPGError(err, "run not found")
	}

	if err := tx.Commit(ctx); err != nil {
		return aivis.Run{}, mapAIVisPGError(err, "")
	}
	return updated, nil
}

// QueryResults returns filtered, paginated observations joined with prompt and run context plus total count.
func (r *AIVisRepository) QueryResults(ctx context.Context, filter aivis.ResultsQueryFilter) ([]aivis.ObservationWithDetails, int, error) {
	if filter.Offset < 0 {
		filter.Offset = 0
	}

	var conditions []string
	var args []any
	addCond := func(expr string, val any) {
		args = append(args, val)
		conditions = append(conditions, fmt.Sprintf(expr, len(args)))
	}

	addCond("o.project_id = $%d", filter.ProjectID)
	switch {
	case filter.RunID != nil:
		addCond("o.run_id = $%d", *filter.RunID)
	case len(filter.RunIDs) > 0:
		addCond("o.run_id = ANY($%d)", filter.RunIDs)
	case filter.IncludeHistory:
		args = append(args, filter.ProjectID, aivisHistoryMaxRuns)
		conditions = append(conditions, fmt.Sprintf(
			"o.run_id IN (SELECT id FROM public.ai_runs WHERE project_id = $%d ORDER BY created_at DESC, id DESC LIMIT $%d)",
			len(args)-1, len(args),
		))
	}
	if topic := strings.TrimSpace(filter.Topic); topic != "" {
		addCond("p.topic = $%d", domain.SanitizeNUL(topic))
	}
	if len(filter.Engines) > 0 {
		engStrs := make([]string, len(filter.Engines))
		for i, e := range filter.Engines {
			engStrs[i] = string(e)
		}
		addCond("o.engine = ANY($%d)", engStrs)
	}
	if filter.PromptID != nil {
		addCond("o.prompt_id = $%d", *filter.PromptID)
	}
	switch strings.ToLower(strings.TrimSpace(filter.Branded)) {
	case "neutral":
		conditions = append(conditions, "o.branded = FALSE")
	case "branded":
		conditions = append(conditions, "o.branded = TRUE")
	}
	if outcome := strings.TrimSpace(filter.OutcomeStatus); outcome != "" {
		addCond("o.outcome_status = $%d", domain.SanitizeNUL(outcome))
	}
	if filter.CompetitorGap {
		conditions = append(conditions, `
			o.outcome_status = 'answered'
			AND EXISTS (
				SELECT 1 FROM public.ai_matches mc
				WHERE mc.observation_id = o.id
				  AND mc.is_target_brand = FALSE
				  AND (mc.mentioned = TRUE OR mc.cited = TRUE)
			)
			AND NOT EXISTS (
				SELECT 1 FROM public.ai_matches mt
				WHERE mt.observation_id = o.id
				  AND mt.is_target_brand = TRUE
				  AND (mt.mentioned = TRUE OR mt.cited = TRUE)
			)
		`)
	}

	fromClause := `
		FROM public.ai_observations o
		JOIN public.ai_prompts p ON p.id = o.prompt_id
		JOIN public.ai_runs r ON r.id = o.run_id
		WHERE ` + strings.Join(conditions, " AND ")

	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) `+fromClause, args...).Scan(&total); err != nil {
		return nil, 0, mapAIVisPGError(err, "")
	}

	selectQuery := `
		SELECT ` + aivisObservationSelectColsPrefixed + `,
		       p.text, p.topic, p.archived_at,
		       r.created_at, r.trigger, r.status,
		       r.country_code, r.location_code, r.language_code
	` + fromClause + `
		ORDER BY r.created_at DESC, p.topic ASC, p.text ASC, o.engine ASC, o.id ASC
	`
	queryArgs := append([]any(nil), args...)
	if filter.Limit > 0 {
		queryArgs = append(queryArgs, filter.Limit, filter.Offset)
		selectQuery += fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(queryArgs)-1, len(queryArgs))
	}

	rows, err := r.pool.Query(ctx, selectQuery, queryArgs...)
	if err != nil {
		return nil, 0, mapAIVisPGError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.ObservationWithDetails, 0)
	for rows.Next() {
		item, scanErr := scanAIVisObservationWithDetails(rows)
		if scanErr != nil {
			return nil, 0, mapAIVisPGError(scanErr, "")
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAIVisPGError(err, "")
	}
	return out, total, nil
}

func scanAIVisObservationWithDetails(row pgx.Row) (aivis.ObservationWithDetails, error) {
	var (
		d          aivis.ObservationWithDetails
		engineStr  string
		rawMetaBuf []byte
	)
	if err := row.Scan(
		&d.Observation.ID,
		&d.Observation.ProjectID,
		&d.Observation.RunID,
		&d.Observation.PromptID,
		&engineStr,
		&d.Observation.Branded,
		&d.Observation.CollectionStatus,
		&d.Observation.OutcomeStatus,
		&d.Observation.ExternalTaskID,
		&d.Observation.ModelName,
		&d.Observation.RawAnswerMarkdown,
		&d.Observation.CleanedAnswerText,
		&rawMetaBuf,
		&d.Observation.ErrorCode,
		&d.Observation.ErrorMessage,
		&d.Observation.CollectedAt,
		&d.Observation.CreatedAt,
		&d.Observation.UpdatedAt,
		&d.PromptText,
		&d.PromptTopic,
		&d.PromptArchivedAt,
		&d.RunCreatedAt,
		&d.RunTrigger,
		&d.RunStatus,
		&d.RunCountryCode,
		&d.RunLocationCode,
		&d.RunLanguageCode,
	); err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	d.Observation.Engine = aivis.Engine(engineStr)
	if len(bytes.TrimSpace(rawMetaBuf)) == 0 {
		d.Observation.RawMetadataJSON = json.RawMessage("{}")
	} else {
		d.Observation.RawMetadataJSON = json.RawMessage(append([]byte(nil), rawMetaBuf...))
	}
	d.Sources = make([]aivis.Source, 0)
	d.Matches = make([]aivis.Match, 0)
	return d, nil
}

// GetObservationDetail returns one observation with its prompt/run context, sources, and matches.
func (r *AIVisRepository) GetObservationDetail(ctx context.Context, projectID, observationID uuid.UUID) (aivis.ObservationWithDetails, error) {
	item, err := scanAIVisObservationWithDetails(r.pool.QueryRow(ctx, `
		SELECT `+aivisObservationSelectColsPrefixed+`,
		       p.text, p.topic, p.archived_at,
		       r.created_at, r.trigger, r.status,
		       r.country_code, r.location_code, r.language_code
		FROM public.ai_observations o
		JOIN public.ai_prompts p ON p.id = o.prompt_id
		JOIN public.ai_runs r ON r.id = o.run_id
		WHERE o.project_id = $1 AND o.id = $2
	`, projectID, observationID))
	if err != nil {
		return aivis.ObservationWithDetails{}, mapAIVisPGError(err, "observation not found")
	}

	srcMap, err := r.ListObservationSources(ctx, []uuid.UUID{observationID})
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	if srcs := srcMap[observationID]; srcs != nil {
		item.Sources = srcs
	}

	matchMap, err := r.ListObservationMatches(ctx, []uuid.UUID{observationID})
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	if ms := matchMap[observationID]; ms != nil {
		item.Matches = ms
	}

	return item, nil
}

// ListObservationSources batch-loads normalized citation sources grouped by observation ID.
func (r *AIVisRepository) ListObservationSources(ctx context.Context, observationIDs []uuid.UUID) (map[uuid.UUID][]aivis.Source, error) {
	out := make(map[uuid.UUID][]aivis.Source, len(observationIDs))
	if len(observationIDs) == 0 {
		return out, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT id, project_id, observation_id, url, domain, title, rank, source_origin, created_at
		FROM public.ai_sources
		WHERE observation_id = ANY($1)
		ORDER BY observation_id ASC, rank ASC, id ASC
	`, observationIDs)
	if err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	defer rows.Close()

	for rows.Next() {
		var s aivis.Source
		if err := rows.Scan(
			&s.ID,
			&s.ProjectID,
			&s.ObservationID,
			&s.URL,
			&s.Domain,
			&s.Title,
			&s.Rank,
			&s.SourceOrigin,
			&s.CreatedAt,
		); err != nil {
			return nil, mapAIVisPGError(err, "")
		}
		out[s.ObservationID] = append(out[s.ObservationID], s)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	return out, nil
}

// ListObservationMatches batch-loads point-in-time brand matches grouped by observation ID.
func (r *AIVisRepository) ListObservationMatches(ctx context.Context, observationIDs []uuid.UUID) (map[uuid.UUID][]aivis.Match, error) {
	out := make(map[uuid.UUID][]aivis.Match, len(observationIDs))
	if len(observationIDs) == 0 {
		return out, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT id, project_id, observation_id, brand_name, brand_domain,
		       is_target_brand, mentioned, cited, match_source,
		       first_mention_offset, highlight_spans_json, sentiment, score, created_at
		FROM public.ai_matches
		WHERE observation_id = ANY($1)
		ORDER BY observation_id ASC, is_target_brand DESC, brand_name ASC, id ASC
	`, observationIDs)
	if err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	defer rows.Close()

	for rows.Next() {
		var (
			m        aivis.Match
			spansRaw []byte
		)
		if err := rows.Scan(
			&m.ID,
			&m.ProjectID,
			&m.ObservationID,
			&m.BrandName,
			&m.BrandDomain,
			&m.IsTargetBrand,
			&m.Mentioned,
			&m.Cited,
			&m.MatchSource,
			&m.FirstMentionOffset,
			&spansRaw,
			&m.Sentiment,
			&m.Score,
			&m.CreatedAt,
		); err != nil {
			return nil, mapAIVisPGError(err, "")
		}
		m.HighlightSpans = make([]domain.AIVisibilityTextSpan, 0)
		if len(spansRaw) > 0 {
			if err := json.Unmarshal(spansRaw, &m.HighlightSpans); err != nil {
				return nil, fmt.Errorf("%w: unmarshal highlight_spans_json: %v", domain.ErrDatabase, err)
			}
			if m.HighlightSpans == nil {
				m.HighlightSpans = make([]domain.AIVisibilityTextSpan, 0)
			}
		}
		out[m.ObservationID] = append(out[m.ObservationID], m)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisPGError(err, "")
	}
	return out, nil
}

// ListTrendObservations loads up to maxRuns finished runs since `since` and their observations joined with target matches.
func (r *AIVisRepository) ListTrendObservations(ctx context.Context, projectID uuid.UUID, since time.Time, maxRuns int, branded string) ([]aivis.Run, []aivis.TrendObservationRow, error) {
	if maxRuns <= 0 {
		maxRuns = aivisDefaultTrendMaxRuns
	}
	if maxRuns > aivisDefaultTrendMaxRuns {
		maxRuns = aivisDefaultTrendMaxRuns
	}

	runRows, err := r.pool.Query(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM public.ai_runs
		WHERE project_id = $1
		  AND status NOT IN ('queued', 'running')
		  AND created_at >= $2
		ORDER BY created_at DESC, id DESC
		LIMIT $3
	`, projectID, since.UTC(), maxRuns)
	if err != nil {
		return nil, nil, mapAIVisPGError(err, "")
	}
	defer runRows.Close()

	runs := make([]aivis.Run, 0)
	runIDs := make([]uuid.UUID, 0)
	for runRows.Next() {
		run, scanErr := scanAIVisRun(runRows)
		if scanErr != nil {
			return nil, nil, mapAIVisPGError(scanErr, "")
		}
		runs = append(runs, run)
		runIDs = append(runIDs, run.ID)
	}
	if err := runRows.Err(); err != nil {
		return nil, nil, mapAIVisPGError(err, "")
	}
	if len(runIDs) == 0 {
		return runs, []aivis.TrendObservationRow{}, nil
	}

	obsQuery := `
		SELECT
			r.id, r.created_at,
			o.id, o.prompt_id, o.engine, o.branded,
			r.country_code, r.location_code, r.language_code,
			o.collection_status, o.outcome_status,
			m.brand_name, m.brand_domain,
			COALESCE(m.mentioned, FALSE), COALESCE(m.cited, FALSE)
		FROM public.ai_observations o
		JOIN public.ai_runs r ON r.id = o.run_id
		LEFT JOIN public.ai_matches m
		       ON m.observation_id = o.id
		      AND m.is_target_brand = TRUE
		WHERE o.project_id = $1
		  AND o.run_id = ANY($2)
	`
	switch strings.ToLower(strings.TrimSpace(branded)) {
	case "neutral":
		obsQuery += ` AND o.branded = FALSE`
	case "branded":
		obsQuery += ` AND o.branded = TRUE`
	}
	obsQuery += ` ORDER BY r.created_at ASC, o.id ASC`

	obsRows, err := r.pool.Query(ctx, obsQuery, projectID, runIDs)
	if err != nil {
		return nil, nil, mapAIVisPGError(err, "")
	}
	defer obsRows.Close()

	trendObs := make([]aivis.TrendObservationRow, 0)
	for obsRows.Next() {
		var (
			row       aivis.TrendObservationRow
			engineStr string
		)
		if err := obsRows.Scan(
			&row.RunID,
			&row.RunCreatedAt,
			&row.ObservationID,
			&row.PromptID,
			&engineStr,
			&row.Branded,
			&row.CountryCode,
			&row.LocationCode,
			&row.LanguageCode,
			&row.CollectionStatus,
			&row.OutcomeStatus,
			&row.TargetBrandName,
			&row.TargetBrandDomain,
			&row.TargetMentioned,
			&row.TargetCited,
		); err != nil {
			return nil, nil, mapAIVisPGError(err, "")
		}
		row.Engine = aivis.Engine(engineStr)
		trendObs = append(trendObs, row)
	}
	if err := obsRows.Err(); err != nil {
		return nil, nil, mapAIVisPGError(err, "")
	}
	return runs, trendObs, nil
}
