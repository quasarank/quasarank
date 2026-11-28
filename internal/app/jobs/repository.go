package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	pgCodeForeignKeyViolation = "23503"
	pgCodeUniqueViolation     = "23505"
	pgCodeCheckViolation      = "23514"
)

const jobSelectCols = `
	id, project_id, schedule_id, job_type, status, priority,
	payload_json, checkpoint_json, progress_json, result_summary_json,
	error_code, error_message, lease_owner, lease_expires_at,
	next_poll_at, attempt_count, max_attempts, cancel_requested_at,
	started_at, finished_at, created_at, updated_at
`

const jobStepSelectCols = `
	id, job_id, step_key, step_kind, status, attempts,
	max_retries, output_json, error_message, started_at, finished_at
`

const scheduleSelectCols = `
	id, project_id, name, job_type, payload_json, schedule_kind,
	cron_expr, interval_seconds, timezone, enabled, misfire_policy,
	next_run_at, last_run_at, last_job_id, last_skip_reason,
	created_at, updated_at
`

// Repository provides PostgreSQL read/write queries for public.jobs, public.job_steps,
// and public.schedules.
type Repository struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// NewRepository constructs a PostgreSQL-backed jobs and schedules Repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool: pool,
		now:  time.Now,
	}
}

// ListJobs queries jobs matching optional project_id, job_type, and status filters
// with bounded pagination (limit 1..200, default 50) and returns the rows plus total count.
func (r *Repository) ListJobs(ctx context.Context, filter ListJobsFilter) ([]Job, int, error) {
	limit := filter.Limit
	if limit == 0 {
		limit = defaultListJobsLimit
	}
	if limit < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be >= 0", domain.ErrValidation)
	}
	if limit > maxListJobsLimit {
		limit = maxListJobsLimit
	}
	if filter.Offset < 0 {
		return nil, 0, fmt.Errorf("%w: offset must be >= 0", domain.ErrValidation)
	}
	if filter.Status != "" && !filter.Status.IsValid() {
		return nil, 0, fmt.Errorf("%w: invalid job status %q", domain.ErrValidation, filter.Status)
	}

	var conditions []string
	var args []any
	addCond := func(expr string, val any) {
		args = append(args, val)
		conditions = append(conditions, fmt.Sprintf(expr, len(args)))
	}

	if filter.ProjectID != nil {
		addCond("project_id = $%d", *filter.ProjectID)
	}
	if jt := strings.TrimSpace(postgres.SanitizeNUL(filter.JobType)); jt != "" {
		addCond("job_type = $%d", jt)
	}
	if filter.Status != "" {
		addCond("status = $%d", string(filter.Status))
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	var total int
	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM public.jobs %s", whereClause)
	if err := r.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, mapPGError(err)
	}

	listArgs := make([]any, len(args), len(args)+2)
	copy(listArgs, args)
	listArgs = append(listArgs, limit, filter.Offset)
	listSQL := fmt.Sprintf(
		"SELECT %s FROM public.jobs %s ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d",
		jobSelectCols,
		whereClause,
		len(args)+1,
		len(args)+2,
	)

	rows, err := r.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapPGError(err)
	}
	defer rows.Close()

	jobs := make([]Job, 0)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, 0, err
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapPGError(err)
	}
	return jobs, total, nil
}

// GetJob loads a single job by ID.
func (r *Repository) GetJob(ctx context.Context, jobID uuid.UUID) (Job, error) {
	row := r.pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM public.jobs WHERE id = $1", jobSelectCols), jobID)
	return scanJob(row)
}

// GetJobWithSteps loads a job and its ordered idempotent step ledger.
func (r *Repository) GetJobWithSteps(ctx context.Context, jobID uuid.UUID) (Job, []JobStep, error) {
	job, err := r.GetJob(ctx, jobID)
	if err != nil {
		return Job{}, nil, err
	}

	rows, err := r.pool.Query(ctx, fmt.Sprintf(
		"SELECT %s FROM public.job_steps WHERE job_id = $1 ORDER BY started_at ASC, id ASC",
		jobStepSelectCols,
	), jobID)
	if err != nil {
		return Job{}, nil, mapPGError(err)
	}
	defer rows.Close()

	steps := make([]JobStep, 0)
	for rows.Next() {
		s, err := scanJobStep(rows)
		if err != nil {
			return Job{}, nil, err
		}
		steps = append(steps, s)
	}
	if err := rows.Err(); err != nil {
		return Job{}, nil, mapPGError(err)
	}
	return job, steps, nil
}

// ListSchedules lists schedules matching optional project_id and enabled filters.
func (r *Repository) ListSchedules(ctx context.Context, filter ListSchedulesFilter) ([]Schedule, error) {
	var conditions []string
	var args []any
	addCond := func(expr string, val any) {
		args = append(args, val)
		conditions = append(conditions, fmt.Sprintf(expr, len(args)))
	}

	if filter.ProjectID != nil {
		addCond("project_id = $%d", *filter.ProjectID)
	}
	if filter.Enabled != nil {
		addCond("enabled = $%d", *filter.Enabled)
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := fmt.Sprintf(
		"SELECT %s FROM public.schedules %s ORDER BY (project_id IS NOT NULL) ASC, created_at ASC, id ASC",
		scheduleSelectCols,
		whereClause,
	)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, mapPGError(err)
	}
	defer rows.Close()

	out := make([]Schedule, 0)
	for rows.Next() {
		s, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err)
	}
	return out, nil
}

// GetSchedule loads a schedule by ID.
func (r *Repository) GetSchedule(ctx context.Context, id uuid.UUID) (Schedule, error) {
	row := r.pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM public.schedules WHERE id = $1", scheduleSelectCols), id)
	return scanSchedule(row)
}

// CreateSchedule validates and inserts a new recurring schedule.
func (r *Repository) CreateSchedule(ctx context.Context, in CreateScheduleInput) (Schedule, error) {
	name := strings.TrimSpace(postgres.SanitizeNUL(in.Name))
	if n := utf8.RuneCountInString(name); n < 1 || n > 120 {
		return Schedule{}, fmt.Errorf("%w: schedule name must be 1..120 characters", domain.ErrValidation)
	}

	jobType := strings.TrimSpace(postgres.SanitizeNUL(in.JobType))
	if n := utf8.RuneCountInString(jobType); n < 1 || n > 80 {
		return Schedule{}, fmt.Errorf("%w: job_type must be 1..80 characters", domain.ErrValidation)
	}

	payload, err := normalizeJSONPayload(in.PayloadJSON, "payload_json")
	if err != nil {
		return Schedule{}, err
	}

	tz := strings.TrimSpace(postgres.SanitizeNUL(in.Timezone))
	if tz == "" {
		tz = "UTC"
	}
	if utf8.RuneCountInString(tz) > 64 {
		return Schedule{}, fmt.Errorf("%w: timezone must be <= 64 characters", domain.ErrValidation)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return Schedule{}, fmt.Errorf("%w: invalid timezone %q", domain.ErrValidation, tz)
	}

	policy := strings.TrimSpace(postgres.SanitizeNUL(in.MisfirePolicy))
	if policy == "" {
		policy = MisfirePolicyCoalesceOne
	}
	if policy != MisfirePolicyCoalesceOne && policy != MisfirePolicySkip {
		return Schedule{}, fmt.Errorf("%w: invalid misfire_policy %q", domain.ErrValidation, policy)
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	kind := strings.TrimSpace(postgres.SanitizeNUL(in.ScheduleKind))
	var cronExpr *string
	var intervalSec *int
	now := r.now().UTC()
	var nextRun time.Time

	switch kind {
	case ScheduleKindCron:
		if in.CronExpr == nil || in.IntervalSeconds != nil {
			return Schedule{}, fmt.Errorf("%w: cron schedule requires cron_expr and forbids interval_seconds", domain.ErrValidation)
		}
		expr := strings.TrimSpace(postgres.SanitizeNUL(*in.CronExpr))
		if err := ValidateCronExpr(expr); err != nil {
			return Schedule{}, err
		}
		cronExpr = &expr
		if in.NextRunAt != nil {
			nextRun = in.NextRunAt.UTC()
		} else {
			nextRun, err = NextCronTime(expr, tz, now)
			if err != nil {
				return Schedule{}, err
			}
		}
	case ScheduleKindInterval:
		if in.IntervalSeconds == nil || in.CronExpr != nil {
			return Schedule{}, fmt.Errorf("%w: interval schedule requires interval_seconds and forbids cron_expr", domain.ErrValidation)
		}
		sec := *in.IntervalSeconds
		if sec < minIntervalSeconds {
			return Schedule{}, fmt.Errorf("%w: interval_seconds must be >= %d", domain.ErrValidation, minIntervalSeconds)
		}
		intervalSec = &sec
		if in.NextRunAt != nil {
			nextRun = in.NextRunAt.UTC()
		} else {
			nextRun = now.Add(time.Duration(sec) * time.Second)
		}
	default:
		return Schedule{}, fmt.Errorf("%w: schedule_kind must be 'cron' or 'interval'", domain.ErrValidation)
	}

	id := uuid.New()
	row := r.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO public.schedules (
			id, project_id, name, job_type, payload_json, schedule_kind,
			cron_expr, interval_seconds, timezone, enabled, misfire_policy,
			next_run_at, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $13)
		RETURNING %s
	`, scheduleSelectCols),
		id, in.ProjectID, name, jobType, string(payload), kind,
		cronExpr, intervalSec, tz, enabled, policy,
		nextRun.UTC(), now,
	)
	return scanSchedule(row)
}

// UpdateSchedule applies a validated partial update to an existing schedule.
func (r *Repository) UpdateSchedule(ctx context.Context, id uuid.UUID, patch UpdateScheduleInput) (Schedule, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Schedule{}, fmt.Errorf("jobs: begin update schedule tx: %w", err)
	}
	defer tx.Rollback(ctx)

	cur, err := scanSchedule(tx.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.schedules WHERE id = $1 FOR UPDATE",
		scheduleSelectCols,
	), id))
	if err != nil {
		return Schedule{}, err
	}

	cadenceChanged := false

	if patch.Name != nil {
		name := strings.TrimSpace(postgres.SanitizeNUL(*patch.Name))
		if n := utf8.RuneCountInString(name); n < 1 || n > 120 {
			return Schedule{}, fmt.Errorf("%w: schedule name must be 1..120 characters", domain.ErrValidation)
		}
		cur.Name = name
	}

	if patch.PayloadJSON != nil {
		payload, err := normalizeJSONPayload(*patch.PayloadJSON, "payload_json")
		if err != nil {
			return Schedule{}, err
		}
		cur.PayloadJSON = payload
	}

	if patch.Timezone != nil {
		tz := strings.TrimSpace(postgres.SanitizeNUL(*patch.Timezone))
		if tz == "" || utf8.RuneCountInString(tz) > 64 {
			return Schedule{}, fmt.Errorf("%w: timezone must be 1..64 characters", domain.ErrValidation)
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return Schedule{}, fmt.Errorf("%w: invalid timezone %q", domain.ErrValidation, tz)
		}
		if tz != cur.Timezone {
			cadenceChanged = true
		}
		cur.Timezone = tz
	}

	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
	}

	if patch.MisfirePolicy != nil {
		policy := strings.TrimSpace(postgres.SanitizeNUL(*patch.MisfirePolicy))
		if policy != MisfirePolicyCoalesceOne && policy != MisfirePolicySkip {
			return Schedule{}, fmt.Errorf("%w: invalid misfire_policy %q", domain.ErrValidation, policy)
		}
		cur.MisfirePolicy = policy
	}

	if patch.ScheduleKind != nil {
		kind := strings.TrimSpace(postgres.SanitizeNUL(*patch.ScheduleKind))
		if kind != ScheduleKindCron && kind != ScheduleKindInterval {
			return Schedule{}, fmt.Errorf("%w: schedule_kind must be 'cron' or 'interval'", domain.ErrValidation)
		}
		if kind != cur.ScheduleKind {
			cadenceChanged = true
			if kind == ScheduleKindCron {
				cur.IntervalSeconds = nil
			} else {
				cur.CronExpr = nil
			}
		}
		cur.ScheduleKind = kind
	}

	if patch.CronExpr != nil {
		expr := strings.TrimSpace(postgres.SanitizeNUL(*patch.CronExpr))
		if cur.CronExpr == nil || *cur.CronExpr != expr {
			cadenceChanged = true
		}
		cur.CronExpr = &expr
	}

	if patch.IntervalSeconds != nil {
		sec := *patch.IntervalSeconds
		if cur.IntervalSeconds == nil || *cur.IntervalSeconds != sec {
			cadenceChanged = true
		}
		cur.IntervalSeconds = &sec
	}

	now := r.now().UTC()
	switch cur.ScheduleKind {
	case ScheduleKindCron:
		if cur.CronExpr == nil || cur.IntervalSeconds != nil {
			return Schedule{}, fmt.Errorf("%w: cron schedule requires cron_expr and forbids interval_seconds", domain.ErrValidation)
		}
		if err := ValidateCronExpr(*cur.CronExpr); err != nil {
			return Schedule{}, err
		}
		if patch.NextRunAt != nil {
			cur.NextRunAt = patch.NextRunAt.UTC()
		} else if cadenceChanged {
			nextRun, err := NextCronTime(*cur.CronExpr, cur.Timezone, now)
			if err != nil {
				return Schedule{}, err
			}
			cur.NextRunAt = nextRun.UTC()
		}
	case ScheduleKindInterval:
		if cur.IntervalSeconds == nil || cur.CronExpr != nil {
			return Schedule{}, fmt.Errorf("%w: interval schedule requires interval_seconds and forbids cron_expr", domain.ErrValidation)
		}
		if *cur.IntervalSeconds < minIntervalSeconds {
			return Schedule{}, fmt.Errorf("%w: interval_seconds must be >= %d", domain.ErrValidation, minIntervalSeconds)
		}
		if patch.NextRunAt != nil {
			cur.NextRunAt = patch.NextRunAt.UTC()
		} else if cadenceChanged {
			cur.NextRunAt = now.Add(time.Duration(*cur.IntervalSeconds) * time.Second)
		}
	default:
		return Schedule{}, fmt.Errorf("%w: invalid schedule_kind %q", domain.ErrValidation, cur.ScheduleKind)
	}

	updated, err := scanSchedule(tx.QueryRow(ctx, fmt.Sprintf(`
		UPDATE public.schedules
		SET name = $2,
		    payload_json = $3::jsonb,
		    schedule_kind = $4,
		    cron_expr = $5,
		    interval_seconds = $6,
		    timezone = $7,
		    enabled = $8,
		    misfire_policy = $9,
		    next_run_at = $10,
		    updated_at = $11
		WHERE id = $1
		RETURNING %s
	`, scheduleSelectCols),
		id, cur.Name, string(cur.PayloadJSON), cur.ScheduleKind,
		cur.CronExpr, cur.IntervalSeconds, cur.Timezone, cur.Enabled,
		cur.MisfirePolicy, cur.NextRunAt.UTC(), now,
	))
	if err != nil {
		return Schedule{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Schedule{}, fmt.Errorf("jobs: commit update schedule tx: %w", err)
	}
	return updated, nil
}

// DeleteSchedule deletes a project-owned schedule. System schedules (project_id IS NULL)
// are protected and rejected with domain.ErrConflict.
func (r *Repository) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("jobs: begin delete schedule tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var projectID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT project_id FROM public.schedules WHERE id = $1 FOR UPDATE`, id).Scan(&projectID); err != nil {
		return mapPGError(err)
	}
	if projectID == nil {
		return fmt.Errorf("%w: system schedules cannot be deleted", domain.ErrConflict)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM public.schedules WHERE id = $1`, id); err != nil {
		return mapPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("jobs: commit delete schedule tx: %w", err)
	}
	return nil
}

func scanJob(row pgx.Row) (Job, error) {
	var j Job
	var status string
	var priority int16
	var payloadRaw, checkpointRaw, progressRaw, summaryRaw []byte

	err := row.Scan(
		&j.ID,
		&j.ProjectID,
		&j.ScheduleID,
		&j.JobType,
		&status,
		&priority,
		&payloadRaw,
		&checkpointRaw,
		&progressRaw,
		&summaryRaw,
		&j.ErrorCode,
		&j.ErrorMessage,
		&j.LeaseOwner,
		&j.LeaseExpiresAt,
		&j.NextPollAt,
		&j.AttemptCount,
		&j.MaxAttempts,
		&j.CancelRequestedAt,
		&j.StartedAt,
		&j.FinishedAt,
		&j.CreatedAt,
		&j.UpdatedAt,
	)
	if err != nil {
		return Job{}, mapPGError(err)
	}

	j.Status = Status(status)
	j.Priority = int(priority)
	j.PayloadJSON = nonEmptyJSONObject(payloadRaw)
	j.CheckpointJSON = nonEmptyJSONObject(checkpointRaw)
	j.ProgressJSON = nonEmptyJSONObject(progressRaw)
	if summaryRaw != nil {
		j.ResultSummaryJSON = cloneRawJSON(summaryRaw)
	}
	return j, nil
}

func scanJobStep(row pgx.Row) (JobStep, error) {
	var s JobStep
	var kind string
	var outputRaw []byte

	err := row.Scan(
		&s.ID,
		&s.JobID,
		&s.StepKey,
		&kind,
		&s.Status,
		&s.Attempts,
		&s.MaxRetries,
		&outputRaw,
		&s.ErrorMessage,
		&s.StartedAt,
		&s.FinishedAt,
	)
	if err != nil {
		return JobStep{}, mapPGError(err)
	}

	s.StepKind = StepKind(kind)
	if outputRaw != nil {
		s.OutputJSON = cloneRawJSON(outputRaw)
	}
	return s, nil
}

func scanSchedule(row pgx.Row) (Schedule, error) {
	var s Schedule
	var payloadRaw []byte

	err := row.Scan(
		&s.ID,
		&s.ProjectID,
		&s.Name,
		&s.JobType,
		&payloadRaw,
		&s.ScheduleKind,
		&s.CronExpr,
		&s.IntervalSeconds,
		&s.Timezone,
		&s.Enabled,
		&s.MisfirePolicy,
		&s.NextRunAt,
		&s.LastRunAt,
		&s.LastJobID,
		&s.LastSkipReason,
		&s.CreatedAt,
		&s.UpdatedAt,
	)
	if err != nil {
		return Schedule{}, mapPGError(err)
	}

	s.PayloadJSON = nonEmptyJSONObject(payloadRaw)
	return s, nil
}

func nonEmptyJSONObject(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`{}`)
	}
	return cloneRawJSON(b)
}

func mapPGError(err error) error {
	if err == nil {
		return nil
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
		}
	}
	return err
}
