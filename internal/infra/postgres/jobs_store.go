package postgres

import (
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

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

const jobsAdvisoryUnlockTimeout = 3 * time.Second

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

// JobsStore implements jobs.Store over PostgreSQL using FOR UPDATE SKIP LOCKED
// and session advisory locks.
type JobsStore struct {
	pool *pgxpool.Pool
}

var _ jobs.Store = (*JobsStore)(nil)

// NewJobsStore constructs a PostgreSQL-backed jobs.Store.
func NewJobsStore(pool *pgxpool.Pool) jobs.Store {
	return &JobsStore{pool: pool}
}

// ListJobs queries jobs matching optional project_id, job_type, and status filters.
func (s *JobsStore) ListJobs(ctx context.Context, filter jobs.ListJobsFilter, limit int) ([]jobs.Job, int, error) {
	var conditions []string
	var args []any
	addCond := func(expr string, val any) {
		args = append(args, val)
		conditions = append(conditions, fmt.Sprintf(expr, len(args)))
	}

	if filter.ProjectID != nil {
		addCond("project_id = $%d", *filter.ProjectID)
	}
	if jt := strings.TrimSpace(domain.SanitizeNUL(filter.JobType)); jt != "" {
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
	if err := s.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, mapJobsPGError(err)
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

	rows, err := s.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapJobsPGError(err)
	}
	defer rows.Close()

	out := make([]jobs.Job, 0)
	for rows.Next() {
		j, scanErr := scanJobPG(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapJobsPGError(err)
	}
	return out, total, nil
}

// GetJob loads a single job by ID.
func (s *JobsStore) GetJob(ctx context.Context, jobID uuid.UUID) (jobs.Job, error) {
	row := s.pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM public.jobs WHERE id = $1", jobSelectCols), jobID)
	return scanJobPG(row)
}

// GetJobWithSteps loads a job and its ordered idempotent step ledger.
func (s *JobsStore) GetJobWithSteps(ctx context.Context, jobID uuid.UUID) (jobs.Job, []jobs.JobStep, error) {
	job, err := s.GetJob(ctx, jobID)
	if err != nil {
		return jobs.Job{}, nil, err
	}

	rows, err := s.pool.Query(ctx, fmt.Sprintf(
		"SELECT %s FROM public.job_steps WHERE job_id = $1 ORDER BY started_at ASC, id ASC",
		jobStepSelectCols,
	), jobID)
	if err != nil {
		return jobs.Job{}, nil, mapJobsPGError(err)
	}
	defer rows.Close()

	steps := make([]jobs.JobStep, 0)
	for rows.Next() {
		st, scanErr := scanJobStepPG(rows)
		if scanErr != nil {
			return jobs.Job{}, nil, scanErr
		}
		steps = append(steps, st)
	}
	if err := rows.Err(); err != nil {
		return jobs.Job{}, nil, mapJobsPGError(err)
	}
	return job, steps, nil
}

// ListSchedules lists schedules matching optional project_id and enabled filters.
func (s *JobsStore) ListSchedules(ctx context.Context, filter jobs.ListSchedulesFilter) ([]jobs.Schedule, error) {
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
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, mapJobsPGError(err)
	}
	defer rows.Close()

	out := make([]jobs.Schedule, 0)
	for rows.Next() {
		sc, scanErr := scanSchedulePG(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, mapJobsPGError(err)
	}
	return out, nil
}

// GetSchedule loads a schedule by ID.
func (s *JobsStore) GetSchedule(ctx context.Context, id uuid.UUID) (jobs.Schedule, error) {
	row := s.pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM public.schedules WHERE id = $1", scheduleSelectCols), id)
	return scanSchedulePG(row)
}

// CreateSchedule inserts a validated schedule row.
func (s *JobsStore) CreateSchedule(ctx context.Context, sched jobs.Schedule) (jobs.Schedule, error) {
	if sched.ID == uuid.Nil {
		sched.ID = uuid.New()
	}
	createdAt := sched.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := sched.UpdatedAt.UTC()
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	payload := string(nonEmptyJSONObjectPG(sched.PayloadJSON))

	row := s.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO public.schedules (
			id, project_id, name, job_type, payload_json, schedule_kind,
			cron_expr, interval_seconds, timezone, enabled, misfire_policy,
			next_run_at, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		RETURNING %s
	`, scheduleSelectCols),
		sched.ID, sched.ProjectID, sched.Name, sched.JobType, payload, sched.ScheduleKind,
		sched.CronExpr, sched.IntervalSeconds, sched.Timezone, sched.Enabled, sched.MisfirePolicy,
		sched.NextRunAt.UTC(), createdAt, updatedAt,
	)
	return scanSchedulePG(row)
}

// UpdateSchedule locks the schedule row FOR UPDATE, applies mutate, and persists the result.
func (s *JobsStore) UpdateSchedule(
	ctx context.Context,
	id uuid.UUID,
	mutate func(cur jobs.Schedule) (jobs.Schedule, error),
) (jobs.Schedule, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("jobs: begin update schedule tx: %w", mapJobsPGError(err))
	}
	defer tx.Rollback(ctx)

	cur, err := scanSchedulePG(tx.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.schedules WHERE id = $1 FOR UPDATE",
		scheduleSelectCols,
	), id))
	if err != nil {
		return jobs.Schedule{}, err
	}

	next, err := mutate(cur)
	if err != nil {
		return jobs.Schedule{}, err
	}
	updatedAt := next.UpdatedAt.UTC()
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	payload := string(nonEmptyJSONObjectPG(next.PayloadJSON))

	updated, err := scanSchedulePG(tx.QueryRow(ctx, fmt.Sprintf(`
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
		id, next.Name, payload, next.ScheduleKind,
		next.CronExpr, next.IntervalSeconds, next.Timezone, next.Enabled,
		next.MisfirePolicy, next.NextRunAt.UTC(), updatedAt,
	))
	if err != nil {
		return jobs.Schedule{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return jobs.Schedule{}, fmt.Errorf("jobs: commit update schedule tx: %w", mapJobsPGError(err))
	}
	return updated, nil
}

// DeleteSchedule deletes a project-owned schedule and protects system schedules with ErrConflict.
func (s *JobsStore) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("jobs: begin delete schedule tx: %w", mapJobsPGError(err))
	}
	defer tx.Rollback(ctx)

	var projectID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT project_id FROM public.schedules WHERE id = $1 FOR UPDATE`, id).Scan(&projectID); err != nil {
		return mapJobsPGError(err)
	}
	if projectID == nil {
		return fmt.Errorf("%w: system schedules cannot be deleted", domain.ErrConflict)
	}

	if _, err := tx.Exec(ctx, `DELETE FROM public.schedules WHERE id = $1`, id); err != nil {
		return mapJobsPGError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("jobs: commit delete schedule tx: %w", mapJobsPGError(err))
	}
	return nil
}

// EnqueueJob inserts a new queued job row.
func (s *JobsStore) EnqueueJob(ctx context.Context, j jobs.Job) (jobs.Job, error) {
	if j.ID == uuid.Nil {
		j.ID = uuid.New()
	}
	now := j.CreatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payload := string(nonEmptyJSONObjectPG(j.PayloadJSON))

	return scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO public.jobs (
			id, project_id, schedule_id, job_type, status, priority,
			payload_json, max_attempts, next_poll_at, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, 'queued', $5, $6::jsonb, $7, $8, $9, $9)
		RETURNING %s
	`, jobSelectCols),
		j.ID, j.ProjectID, j.ScheduleID, j.JobType, int16(j.Priority),
		payload, j.MaxAttempts, j.NextPollAt, now,
	))
}

// CancelJob cancels a queued/sleeping job immediately or marks cancel_requested_at on a running/finalizing job.
func (s *JobsStore) CancelJob(ctx context.Context, jobID uuid.UUID, now time.Time) (jobs.Job, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin cancel tx: %w", mapJobsPGError(err))
	}
	defer tx.Rollback(ctx)

	cur, err := scanJobPG(tx.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.jobs WHERE id = $1 FOR UPDATE",
		jobSelectCols,
	), jobID))
	if err != nil {
		return jobs.Job{}, false, err
	}

	if cur.Status.IsTerminal() {
		return jobs.Job{}, false, fmt.Errorf("%w: cannot cancel terminal job in status %q", domain.ErrConflict, cur.Status)
	}

	nowUTC := now.UTC()
	var updated jobs.Job
	var completedEvent bool

	switch cur.Status {
	case jobs.StatusQueued, jobs.StatusSleeping:
		updated, err = scanJobPG(tx.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET status = 'cancelled',
			    cancel_requested_at = COALESCE(cancel_requested_at, $2),
			    next_poll_at = NULL,
			    finished_at = $2,
			    updated_at = $2
			WHERE id = $1
			RETURNING %s
		`, jobSelectCols), jobID, nowUTC))
		completedEvent = true
	case jobs.StatusRunning, jobs.StatusFinalizing:
		updated, err = scanJobPG(tx.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET cancel_requested_at = COALESCE(cancel_requested_at, $2),
			    updated_at = $2
			WHERE id = $1
			RETURNING %s
		`, jobSelectCols), jobID, nowUTC))
		completedEvent = false
	default:
		return jobs.Job{}, false, fmt.Errorf("%w: cannot cancel job in status %q", domain.ErrConflict, cur.Status)
	}
	if err != nil {
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit cancel tx: %w", mapJobsPGError(err))
	}
	return updated, completedEvent, nil
}

// TriggerSchedule atomically enqueues one job for scheduleID if no active job is in flight.
func (s *JobsStore) TriggerSchedule(ctx context.Context, scheduleID uuid.UUID, now time.Time, defaultMaxAttempts int) (jobs.Job, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("jobs: begin trigger schedule tx: %w", mapJobsPGError(err))
	}
	defer tx.Rollback(ctx)

	sched, err := scanSchedulePG(tx.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.schedules WHERE id = $1 FOR UPDATE",
		scheduleSelectCols,
	), scheduleID))
	if err != nil {
		return jobs.Job{}, err
	}

	var hasActive bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM public.jobs
			WHERE schedule_id = $1
			  AND status IN ('queued', 'running', 'sleeping', 'finalizing')
		)
	`, scheduleID).Scan(&hasActive); err != nil {
		return jobs.Job{}, mapJobsPGError(err)
	}
	if hasActive {
		return jobs.Job{}, fmt.Errorf("%w: schedule already has an active job in flight", domain.ErrConflict)
	}

	nowUTC := now.UTC()
	newJobID := uuid.New()
	job, err := scanJobPG(tx.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO public.jobs (
			id, project_id, schedule_id, job_type, status, priority,
			payload_json, max_attempts, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, 'queued', 0, $5::jsonb, $6, $7, $7)
		RETURNING %s
	`, jobSelectCols),
		newJobID, sched.ProjectID, sched.ID, sched.JobType,
		string(sched.PayloadJSON), defaultMaxAttempts, nowUTC,
	))
	if err != nil {
		return jobs.Job{}, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE public.schedules
		SET last_run_at = $2,
		    last_job_id = $3,
		    last_skip_reason = NULL,
		    updated_at = $2
		WHERE id = $1
	`, sched.ID, nowUTC, job.ID); err != nil {
		return jobs.Job{}, mapJobsPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("jobs: commit trigger schedule tx: %w", mapJobsPGError(err))
	}
	return job, nil
}

// ClaimNextJob claims one due queued or sleeping job matching jobTypes using FOR UPDATE SKIP LOCKED.
func (s *JobsStore) ClaimNextJob(
	ctx context.Context,
	leaseOwner string,
	jobTypes []string,
	now, leaseExpiresAt time.Time,
) (jobs.Job, bool, error) {
	if len(jobTypes) == 0 {
		return jobs.Job{}, false, nil
	}

	job, err := scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
		WITH candidate AS (
			SELECT id
			FROM public.jobs
			WHERE job_type = ANY($3)
			  AND (
				(status = 'queued'   AND (next_poll_at IS NULL OR next_poll_at <= $4))
				OR (status = 'sleeping' AND next_poll_at <= $4)
			  )
			ORDER BY priority DESC, created_at ASC, id ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE public.jobs j
		SET status           = 'running',
		    lease_owner      = $1,
		    lease_expires_at = $2,
		    attempt_count    = CASE WHEN j.status = 'queued' THEN j.attempt_count + 1 ELSE j.attempt_count END,
		    started_at       = COALESCE(j.started_at, $4),
		    updated_at       = $4
		FROM candidate
		WHERE j.id = candidate.id
		RETURNING %s
	`, qualifiedJobSelectCols("j")), leaseOwner, leaseExpiresAt.UTC(), jobTypes, now.UTC()))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}
	return job, true, nil
}

// HeartbeatJob extends lease_expires_at for a leased running/finalizing job and returns cancel_requested_at.
func (s *JobsStore) HeartbeatJob(
	ctx context.Context,
	jobID uuid.UUID,
	leaseOwner string,
	leaseUntil, now time.Time,
) (*time.Time, bool, error) {
	var cancelRequestedAt *time.Time
	err := s.pool.QueryRow(ctx, `
		UPDATE public.jobs
		SET lease_expires_at = $3,
		    updated_at = $4
		WHERE id = $1
		  AND lease_owner = $2
		  AND status IN ('running', 'finalizing')
		RETURNING cancel_requested_at
	`, jobID, leaseOwner, leaseUntil.UTC(), now.UTC()).Scan(&cancelRequestedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, mapJobsPGError(err)
	}
	return cancelRequestedAt, true, nil
}

// PersistTerminalSuccess transitions a leased job into completed or partial status.
func (s *JobsStore) PersistTerminalSuccess(
	ctx context.Context,
	jobID uuid.UUID,
	leaseOwner string,
	status jobs.Status,
	summary *string,
	now time.Time,
) (jobs.Job, bool, error) {
	updated, err := scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
		UPDATE public.jobs
		SET status = $1,
		    result_summary_json = $2::jsonb,
		    error_code = NULL,
		    error_message = NULL,
		    lease_owner = NULL,
		    lease_expires_at = NULL,
		    next_poll_at = NULL,
		    finished_at = $3,
		    updated_at = $3
		WHERE id = $4
		  AND lease_owner = $5
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectCols), string(status), summary, now.UTC(), jobID, leaseOwner))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}
	return updated, true, nil
}

// PersistSleeping transitions a leased job into sleeping (or cancelled if cancel was requested).
func (s *JobsStore) PersistSleeping(
	ctx context.Context,
	jobID uuid.UUID,
	leaseOwner string,
	nextPollAt, now time.Time,
) (jobs.Job, bool, error) {
	updated, err := scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
		UPDATE public.jobs
		SET status = CASE WHEN cancel_requested_at IS NOT NULL THEN 'cancelled' ELSE 'sleeping' END,
		    lease_owner = NULL,
		    lease_expires_at = NULL,
		    next_poll_at = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL::timestamptz ELSE $1::timestamptz END,
		    finished_at = CASE WHEN cancel_requested_at IS NOT NULL THEN $2::timestamptz ELSE NULL::timestamptz END,
		    updated_at = $2::timestamptz
		WHERE id = $3
		  AND lease_owner = $4
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectCols), nextPollAt.UTC(), now.UTC(), jobID, leaseOwner))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}
	return updated, true, nil
}

// PersistCancelled transitions a leased job into cancelled status.
func (s *JobsStore) PersistCancelled(
	ctx context.Context,
	jobID uuid.UUID,
	leaseOwner string,
	now time.Time,
) (jobs.Job, bool, error) {
	updated, err := scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
		UPDATE public.jobs
		SET status = 'cancelled',
		    lease_owner = NULL,
		    lease_expires_at = NULL,
		    next_poll_at = NULL,
		    finished_at = $1::timestamptz,
		    updated_at = $1::timestamptz
		WHERE id = $2
		  AND lease_owner = $3
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectCols), now.UTC(), jobID, leaseOwner))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}
	return updated, true, nil
}

// PersistFailure transitions a leased job after handler failure (fail-closed, retry backoff, or terminal).
func (s *JobsStore) PersistFailure(ctx context.Context, in jobs.FailurePersistInput) (jobs.Job, bool, error) {
	nowUTC := in.Now.UTC()
	var updated jobs.Job
	var err error

	if in.PreserveFailure {
		updated, err = scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET status = 'failed',
			    error_code = $1::text,
			    error_message = $2::text,
			    lease_owner = NULL,
			    lease_expires_at = NULL,
			    next_poll_at = NULL,
			    finished_at = $3::timestamptz,
			    updated_at = $3::timestamptz
			WHERE id = $4
			  AND lease_owner = $5
			  AND status IN ('running', 'finalizing')
			RETURNING %s
		`, jobSelectCols), in.ErrCode, in.ErrMessage, nowUTC, in.JobID, in.LeaseOwner))
	} else if in.Retryable {
		var nextPollAt *time.Time
		if in.NextPollAt != nil {
			t := in.NextPollAt.UTC()
			nextPollAt = &t
		}
		updated, err = scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET status = CASE WHEN cancel_requested_at IS NOT NULL THEN 'cancelled' ELSE 'queued' END,
			    error_code = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL::text ELSE $1::text END,
			    error_message = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL::text ELSE $2::text END,
			    lease_owner = NULL,
			    lease_expires_at = NULL,
			    next_poll_at = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL::timestamptz ELSE $3::timestamptz END,
			    finished_at = CASE WHEN cancel_requested_at IS NOT NULL THEN $4::timestamptz ELSE NULL::timestamptz END,
			    updated_at = $4::timestamptz
			WHERE id = $5
			  AND lease_owner = $6
			  AND status IN ('running', 'finalizing')
			RETURNING %s
		`, jobSelectCols), in.ErrCode, in.ErrMessage, nextPollAt, nowUTC, in.JobID, in.LeaseOwner))
	} else {
		updated, err = scanJobPG(s.pool.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET status = CASE WHEN cancel_requested_at IS NOT NULL THEN 'cancelled' ELSE 'failed' END,
			    error_code = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL::text ELSE $1::text END,
			    error_message = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL::text ELSE $2::text END,
			    lease_owner = NULL,
			    lease_expires_at = NULL,
			    next_poll_at = NULL,
			    finished_at = $3::timestamptz,
			    updated_at = $3::timestamptz
			WHERE id = $4
			  AND lease_owner = $5
			  AND status IN ('running', 'finalizing')
			RETURNING %s
		`, jobSelectCols), in.ErrCode, in.ErrMessage, nowUTC, in.JobID, in.LeaseOwner))
	}
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}
	return updated, true, nil
}

// ReleaseOwnedLeases releases all running/finalizing leases held by leaseOwner on orderly shutdown.
func (s *JobsStore) ReleaseOwnedLeases(ctx context.Context, leaseOwner string, now time.Time) ([]jobs.Job, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		UPDATE public.jobs
		SET status = CASE
				WHEN cancel_requested_at IS NOT NULL THEN 'cancelled'
				ELSE 'queued'
			END,
			lease_owner = NULL,
			lease_expires_at = NULL,
			next_poll_at = CASE
				WHEN cancel_requested_at IS NOT NULL THEN NULL::timestamptz
				ELSE $2::timestamptz
			END,
			attempt_count = CASE
				WHEN cancel_requested_at IS NOT NULL THEN attempt_count
				ELSE GREATEST(attempt_count - 1, 0)
			END,
			finished_at = CASE
				WHEN cancel_requested_at IS NOT NULL THEN $2::timestamptz
				ELSE NULL::timestamptz
			END,
			updated_at = $2::timestamptz
		WHERE lease_owner = $1
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectCols), leaseOwner, now.UTC())
	if err != nil {
		return nil, mapJobsPGError(err)
	}

	released := make([]jobs.Job, 0)
	for rows.Next() {
		j, scanErr := scanJobPG(rows)
		if scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		released = append(released, j)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, mapJobsPGError(rowsErr)
	}
	return released, nil
}

// ReconcileStaleLeases acquires AdvisoryLockWatchdog on a pinned connection and reclaims expired leases.
func (s *JobsStore) ReconcileStaleLeases(ctx context.Context, now time.Time) ([]jobs.Job, bool, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("jobs: acquire watchdog conn: %w", mapJobsPGError(err))
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, jobs.AdvisoryLockWatchdog).Scan(&locked); err != nil {
		return nil, false, fmt.Errorf("jobs: try watchdog advisory lock: %w", mapJobsPGError(err))
	}
	if !locked {
		return nil, false, nil
	}
	defer releaseAdvisoryLock(ctx, conn, jobs.AdvisoryLockWatchdog)

	rows, err := conn.Query(ctx, fmt.Sprintf(`
		UPDATE public.jobs
		SET status = CASE
				WHEN cancel_requested_at IS NOT NULL THEN 'cancelled'
				WHEN attempt_count >= max_attempts THEN 'failed'
				ELSE 'queued'
			END,
			error_code = CASE
				WHEN cancel_requested_at IS NOT NULL THEN NULL::text
				WHEN attempt_count >= max_attempts THEN 'LEASE_EXPIRED'
				ELSE error_code
			END,
			error_message = CASE
				WHEN cancel_requested_at IS NOT NULL THEN NULL::text
				WHEN attempt_count >= max_attempts THEN 'worker lease expired after max attempts'
				ELSE 'reclaimed after stale worker lease'
			END,
			lease_owner = NULL,
			lease_expires_at = NULL,
			next_poll_at = CASE
				WHEN cancel_requested_at IS NULL AND attempt_count < max_attempts THEN $1::timestamptz
				ELSE NULL::timestamptz
			END,
			finished_at = CASE
				WHEN cancel_requested_at IS NOT NULL OR attempt_count >= max_attempts THEN $1::timestamptz
				ELSE NULL::timestamptz
			END,
			updated_at = $1::timestamptz
		WHERE status IN ('running', 'finalizing')
		  AND lease_expires_at < $1::timestamptz
		RETURNING %s
	`, jobSelectCols), now.UTC())
	if err != nil {
		return nil, true, mapJobsPGError(err)
	}

	reclaimed := make([]jobs.Job, 0)
	for rows.Next() {
		j, scanErr := scanJobPG(rows)
		if scanErr != nil {
			rows.Close()
			return nil, true, scanErr
		}
		reclaimed = append(reclaimed, j)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, true, mapJobsPGError(rowsErr)
	}
	return reclaimed, true, nil
}

// RunSchedulerTick acquires AdvisoryLockScheduler on a pinned connection and processes due schedules.
func (s *JobsStore) RunSchedulerTick(
	ctx context.Context,
	now time.Time,
	graceWindow time.Duration,
	defaultMaxAttempts int,
	nextRun func(jobs.Schedule, time.Time) (time.Time, error),
) ([]jobs.Job, jobs.SchedulerTickReport, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, jobs.SchedulerTickReport{}, fmt.Errorf("jobs: acquire scheduler conn: %w", mapJobsPGError(err))
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, jobs.AdvisoryLockScheduler).Scan(&locked); err != nil {
		return nil, jobs.SchedulerTickReport{}, fmt.Errorf("jobs: try scheduler advisory lock: %w", mapJobsPGError(err))
	}
	if !locked {
		return nil, jobs.SchedulerTickReport{LockAcquired: false}, nil
	}
	defer releaseAdvisoryLock(ctx, conn, jobs.AdvisoryLockScheduler)

	nowUTC := now.UTC()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: begin scheduler tick tx: %w", mapJobsPGError(err))
	}
	// Roll back with a detached timeout context so a cancelled ctx cannot leave
	// the pinned connection in an aborted transaction before pg_advisory_unlock runs.
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobsAdvisoryUnlockTimeout)
		defer cancel()
		_ = tx.Rollback(rbCtx)
	}()

	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT %s
		FROM public.schedules
		WHERE enabled = TRUE
		  AND next_run_at <= $1
		ORDER BY next_run_at ASC, id ASC
		FOR UPDATE
	`, scheduleSelectCols), nowUTC)
	if err != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, mapJobsPGError(err)
	}

	due := make([]jobs.Schedule, 0)
	for rows.Next() {
		sc, scanErr := scanSchedulePG(rows)
		if scanErr != nil {
			rows.Close()
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, scanErr
		}
		due = append(due, sc)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, mapJobsPGError(rowsErr)
	}

	report := jobs.SchedulerTickReport{
		LockAcquired: true,
		SchedulesDue: len(due),
	}
	enqueuedJobs := make([]jobs.Job, 0, len(due))

	for _, sc := range due {
		nextFutureRun, calcErr := nextRun(sc, nowUTC)
		if calcErr != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: schedule %s (%s): %w", sc.ID, sc.Name, calcErr)
		}

		if sc.MisfirePolicy == jobs.MisfirePolicySkip && nowUTC.Sub(sc.NextRunAt) > graceWindow {
			if _, err := tx.Exec(ctx, `
				UPDATE public.schedules
				SET next_run_at = $2,
				    last_skip_reason = 'misfire_skipped',
				    updated_at = $3
				WHERE id = $1
			`, sc.ID, nextFutureRun.UTC(), nowUTC); err != nil {
				return nil, jobs.SchedulerTickReport{LockAcquired: true}, mapJobsPGError(err)
			}
			report.Skipped++
			continue
		}

		var hasActive bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM public.jobs
				WHERE schedule_id = $1
				  AND status IN ('queued', 'running', 'sleeping', 'finalizing')
			)
		`, sc.ID).Scan(&hasActive); err != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, mapJobsPGError(err)
		}

		if hasActive {
			if _, err := tx.Exec(ctx, `
				UPDATE public.schedules
				SET next_run_at = $2,
				    last_skip_reason = 'active_job_in_flight',
				    updated_at = $3
				WHERE id = $1
			`, sc.ID, nextFutureRun.UTC(), nowUTC); err != nil {
				return nil, jobs.SchedulerTickReport{LockAcquired: true}, mapJobsPGError(err)
			}
			report.Skipped++
			continue
		}

		newJobID := uuid.New()
		newJob, err := scanJobPG(tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO public.jobs (
				id, project_id, schedule_id, job_type, status, priority,
				payload_json, max_attempts, created_at, updated_at
			)
			VALUES ($1, $2, $3, $4, 'queued', 0, $5::jsonb, $6, $7, $7)
			RETURNING %s
		`, jobSelectCols),
			newJobID, sc.ProjectID, sc.ID, sc.JobType,
			string(sc.PayloadJSON), defaultMaxAttempts, nowUTC,
		))
		if err != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE public.schedules
			SET last_run_at = $2,
			    last_job_id = $3,
			    last_skip_reason = NULL,
			    next_run_at = $4,
			    updated_at = $2
			WHERE id = $1
		`, sc.ID, nowUTC, newJob.ID, nextFutureRun.UTC()); err != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, mapJobsPGError(err)
		}

		enqueuedJobs = append(enqueuedJobs, newJob)
		report.Enqueued++
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: commit scheduler tick tx: %w", mapJobsPGError(err))
	}
	return enqueuedJobs, report, nil
}

// BeginIdempotentStep executes phase 1 of the 4-branch FOR UPDATE short-transaction step protocol.
func (s *JobsStore) BeginIdempotentStep(
	ctx context.Context,
	jobID uuid.UUID,
	stepKey string,
	kind jobs.StepKind,
	maxRetries int,
	now time.Time,
) (jobs.StepBeginDecision, error) {
	nowUTC := now.UTC()

	for attemptInsert := 0; attemptInsert < 2; attemptInsert++ {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return jobs.StepBeginDecision{}, fmt.Errorf("jobs: begin step tx: %w", mapJobsPGError(err))
		}

		var (
			rowID         uuid.UUID
			rowKindStr    string
			rowStatus     string
			rowAttempts   int
			rowMaxRetries int
			rowOutput     []byte
		)
		err = tx.QueryRow(ctx, `
			SELECT id, step_kind, status, attempts, max_retries, output_json
			FROM public.job_steps
			WHERE job_id = $1 AND step_key = $2
			FOR UPDATE
		`, jobID, stepKey).Scan(&rowID, &rowKindStr, &rowStatus, &rowAttempts, &rowMaxRetries, &rowOutput)

		switch {
		case err == nil:
			rowKind := jobs.StepKind(rowKindStr)
			switch rowStatus {
			case jobs.StepStatusCompleted, jobs.StepStatusSkipped:
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit step replay tx: %w", mapJobsPGError(commitErr))
				}
				return jobs.StepBeginDecision{
					Replayed: true,
					Output:   cloneRawJSONPG(rowOutput),
					StepID:   rowID,
					Attempts: rowAttempts,
				}, nil

			case jobs.StepStatusRunning:
				if rowKind == jobs.StepKindPaidSubmission || kind == jobs.StepKindPaidSubmission {
					if commitErr := tx.Commit(ctx); commitErr != nil {
						return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit uncertain paid step tx: %w", mapJobsPGError(commitErr))
					}
					return jobs.StepBeginDecision{}, fmt.Errorf("%w: paid_submission step %q found in running state", domain.ErrPaidStepUncertain, stepKey)
				}
				if rowAttempts > rowMaxRetries {
					if _, uerr := tx.Exec(ctx, `
						UPDATE public.job_steps
						SET status = 'failed',
						    error_message = 'step retries exhausted',
						    finished_at = $2
						WHERE id = $1
					`, rowID, nowUTC); uerr != nil {
						_ = tx.Rollback(ctx)
						return jobs.StepBeginDecision{}, mapJobsPGError(uerr)
					}
					if commitErr := tx.Commit(ctx); commitErr != nil {
						return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit exhausted running step tx: %w", mapJobsPGError(commitErr))
					}
					return jobs.StepBeginDecision{}, fmt.Errorf("%w: step %q attempts=%d max_retries=%d", domain.ErrStepRetriesExhausted, stepKey, rowAttempts, rowMaxRetries)
				}
				var attempts int
				if uerr := tx.QueryRow(ctx, `
					UPDATE public.job_steps
					SET attempts = attempts + 1,
					    started_at = $2
					WHERE id = $1
					RETURNING attempts
				`, rowID, nowUTC).Scan(&attempts); uerr != nil {
					_ = tx.Rollback(ctx)
					return jobs.StepBeginDecision{}, mapJobsPGError(uerr)
				}
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit retry running step tx: %w", mapJobsPGError(commitErr))
				}
				return jobs.StepBeginDecision{
					Replayed: false,
					StepID:   rowID,
					Attempts: attempts,
				}, nil

			case jobs.StepStatusFailed:
				if rowKind == jobs.StepKindPaidSubmission || kind == jobs.StepKindPaidSubmission || rowAttempts > rowMaxRetries {
					if commitErr := tx.Commit(ctx); commitErr != nil {
						return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit exhausted failed step tx: %w", mapJobsPGError(commitErr))
					}
					return jobs.StepBeginDecision{}, fmt.Errorf("%w: step %q failed with attempts=%d max_retries=%d", domain.ErrStepRetriesExhausted, stepKey, rowAttempts, rowMaxRetries)
				}
				var attempts int
				if uerr := tx.QueryRow(ctx, `
					UPDATE public.job_steps
					SET status = 'running',
					    attempts = attempts + 1,
					    error_message = NULL,
					    finished_at = NULL,
					    started_at = $2
					WHERE id = $1
					RETURNING attempts
				`, rowID, nowUTC).Scan(&attempts); uerr != nil {
					_ = tx.Rollback(ctx)
					return jobs.StepBeginDecision{}, mapJobsPGError(uerr)
				}
				if commitErr := tx.Commit(ctx); commitErr != nil {
					return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit retry failed step tx: %w", mapJobsPGError(commitErr))
				}
				return jobs.StepBeginDecision{
					Replayed: false,
					StepID:   rowID,
					Attempts: attempts,
				}, nil

			default:
				_ = tx.Rollback(ctx)
				return jobs.StepBeginDecision{}, fmt.Errorf("%w: unexpected step status %q", domain.ErrConflict, rowStatus)
			}

		case errors.Is(err, pgx.ErrNoRows):
			newID := uuid.New()
			_, insErr := tx.Exec(ctx, `
				INSERT INTO public.job_steps (
					id, job_id, step_key, step_kind, status, attempts, max_retries, started_at
				)
				VALUES ($1, $2, $3, $4, 'running', 1, $5, $6)
			`, newID, jobID, stepKey, string(kind), maxRetries, nowUTC)
			if insErr != nil {
				_ = tx.Rollback(ctx)
				var pgErr *pgconn.PgError
				if errors.As(insErr, &pgErr) && pgErr.Code == pgCodeUniqueViolation && attemptInsert == 0 {
					continue
				}
				return jobs.StepBeginDecision{}, mapJobsPGError(insErr)
			}
			if commitErr := tx.Commit(ctx); commitErr != nil {
				return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit new step tx: %w", mapJobsPGError(commitErr))
			}
			return jobs.StepBeginDecision{
				Replayed: false,
				StepID:   newID,
				Attempts: 1,
			}, nil

		default:
			_ = tx.Rollback(ctx)
			return jobs.StepBeginDecision{}, mapJobsPGError(err)
		}
	}

	return jobs.StepBeginDecision{}, fmt.Errorf("%w: concurrent step registration conflict for %q", domain.ErrConflict, stepKey)
}

// CompleteIdempotentStep marks a step completed and stores its optional output JSON.
func (s *JobsStore) CompleteIdempotentStep(ctx context.Context, stepID uuid.UUID, output *string, finishedAt time.Time) error {
	if _, err := s.pool.Exec(ctx, `
		UPDATE public.job_steps
		SET status = 'completed',
		    output_json = $2::jsonb,
		    error_message = NULL,
		    finished_at = $3
		WHERE id = $1
	`, stepID, output, finishedAt.UTC()); err != nil {
		return mapJobsPGError(err)
	}
	return nil
}

// FailIdempotentStep marks a step failed with errMsg.
func (s *JobsStore) FailIdempotentStep(ctx context.Context, stepID uuid.UUID, errMsg string, finishedAt time.Time) error {
	if _, err := s.pool.Exec(ctx, `
		UPDATE public.job_steps
		SET status = 'failed',
		    error_message = $2,
		    finished_at = $3
		WHERE id = $1
	`, stepID, errMsg, finishedAt.UTC()); err != nil {
		return mapJobsPGError(err)
	}
	return nil
}

// SaveCheckpoint updates checkpoint_json on a leased job.
func (s *JobsStore) SaveCheckpoint(ctx context.Context, jobID uuid.UUID, leaseOwner string, checkpointJSON string, now time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE public.jobs
		SET checkpoint_json = $1::jsonb,
		    updated_at = $2
		WHERE id = $3 AND lease_owner = $4 AND status IN ('running', 'finalizing')
	`, checkpointJSON, now.UTC(), jobID, leaseOwner)
	if err != nil {
		return mapJobsPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: job lease lost while saving checkpoint", domain.ErrConflict)
	}
	return nil
}

// PublishProgress updates progress_json on a leased job.
func (s *JobsStore) PublishProgress(ctx context.Context, jobID uuid.UUID, leaseOwner string, progressJSON string, now time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE public.jobs
		SET progress_json = $1::jsonb,
		    updated_at = $2
		WHERE id = $3 AND lease_owner = $4 AND status IN ('running', 'finalizing')
	`, progressJSON, now.UTC(), jobID, leaseOwner)
	if err != nil {
		return mapJobsPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: job lease lost while publishing progress", domain.ErrConflict)
	}
	return nil
}

// EnterFinalizing transitions a leased job into status = 'finalizing'.
func (s *JobsStore) EnterFinalizing(ctx context.Context, jobID uuid.UUID, leaseOwner string, now time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE public.jobs
		SET status = 'finalizing',
		    updated_at = $1
		WHERE id = $2 AND lease_owner = $3 AND status IN ('running', 'finalizing')
	`, now.UTC(), jobID, leaseOwner)
	if err != nil {
		return mapJobsPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: job lease lost while entering finalizing", domain.ErrConflict)
	}
	return nil
}

// IsCancelRequested reports whether cancel_requested_at is set on jobID.
func (s *JobsStore) IsCancelRequested(ctx context.Context, jobID uuid.UUID) (bool, error) {
	var cancelRequestedAt *time.Time
	err := s.pool.QueryRow(ctx, `SELECT cancel_requested_at FROM public.jobs WHERE id = $1`, jobID).Scan(&cancelRequestedAt)
	if err != nil {
		return false, mapJobsPGError(err)
	}
	return cancelRequestedAt != nil, nil
}

// PruneExpiredRecords deletes stale project_research_log rows before researchCutoffDate
// and expired data_refresh_claims rows before claimsCutoff.
func (s *JobsStore) PruneExpiredRecords(ctx context.Context, researchCutoffDate string, claimsCutoff time.Time) (int, int, error) {
	logTag, err := s.pool.Exec(ctx, `
		DELETE FROM public.project_research_log
		WHERE entry_date < $1::date
	`, researchCutoffDate)
	if err != nil {
		return 0, 0, fmt.Errorf("maintenance_prune: prune project_research_log: %w", mapJobsPGError(err))
	}

	if err := ctx.Err(); err != nil {
		return int(logTag.RowsAffected()), 0, err
	}

	claimTag, err := s.pool.Exec(ctx, `
		DELETE FROM public.data_refresh_claims
		WHERE next_attempt_at < $1
	`, claimsCutoff.UTC())
	if err != nil {
		return int(logTag.RowsAffected()), 0, fmt.Errorf("maintenance_prune: prune data_refresh_claims: %w", mapJobsPGError(err))
	}

	return int(logTag.RowsAffected()), int(claimTag.RowsAffected()), nil
}

func qualifiedJobSelectCols(alias string) string {
	cols := []string{
		"id", "project_id", "schedule_id", "job_type", "status", "priority",
		"payload_json", "checkpoint_json", "progress_json", "result_summary_json",
		"error_code", "error_message", "lease_owner", "lease_expires_at",
		"next_poll_at", "attempt_count", "max_attempts", "cancel_requested_at",
		"started_at", "finished_at", "created_at", "updated_at",
	}
	qualified := make([]string, len(cols))
	for i, c := range cols {
		qualified[i] = alias + "." + c
	}
	return strings.Join(qualified, ", ")
}

func scanJobPG(row pgx.Row) (jobs.Job, error) {
	var j jobs.Job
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
		return jobs.Job{}, mapJobsPGError(err)
	}

	j.Status = jobs.Status(status)
	j.Priority = int(priority)
	j.PayloadJSON = nonEmptyJSONObjectPG(payloadRaw)
	j.CheckpointJSON = nonEmptyJSONObjectPG(checkpointRaw)
	j.ProgressJSON = nonEmptyJSONObjectPG(progressRaw)
	if summaryRaw != nil {
		j.ResultSummaryJSON = cloneRawJSONPG(summaryRaw)
	}
	return j, nil
}

func scanJobStepPG(row pgx.Row) (jobs.JobStep, error) {
	var st jobs.JobStep
	var kind string
	var outputRaw []byte

	err := row.Scan(
		&st.ID,
		&st.JobID,
		&st.StepKey,
		&kind,
		&st.Status,
		&st.Attempts,
		&st.MaxRetries,
		&outputRaw,
		&st.ErrorMessage,
		&st.StartedAt,
		&st.FinishedAt,
	)
	if err != nil {
		return jobs.JobStep{}, mapJobsPGError(err)
	}

	st.StepKind = jobs.StepKind(kind)
	if outputRaw != nil {
		st.OutputJSON = cloneRawJSONPG(outputRaw)
	}
	return st, nil
}

func scanSchedulePG(row pgx.Row) (jobs.Schedule, error) {
	var sc jobs.Schedule
	var payloadRaw []byte

	err := row.Scan(
		&sc.ID,
		&sc.ProjectID,
		&sc.Name,
		&sc.JobType,
		&payloadRaw,
		&sc.ScheduleKind,
		&sc.CronExpr,
		&sc.IntervalSeconds,
		&sc.Timezone,
		&sc.Enabled,
		&sc.MisfirePolicy,
		&sc.NextRunAt,
		&sc.LastRunAt,
		&sc.LastJobID,
		&sc.LastSkipReason,
		&sc.CreatedAt,
		&sc.UpdatedAt,
	)
	if err != nil {
		return jobs.Schedule{}, mapJobsPGError(err)
	}

	sc.PayloadJSON = nonEmptyJSONObjectPG(payloadRaw)
	return sc, nil
}

func cloneRawJSONPG(src []byte) json.RawMessage {
	if src == nil {
		return nil
	}
	out := make(json.RawMessage, len(src))
	copy(out, src)
	return out
}

func nonEmptyJSONObjectPG(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`{}`)
	}
	return cloneRawJSONPG(b)
}

func mapJobsPGError(err error) error {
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
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
}

// releaseAdvisoryLock releases a session-level PostgreSQL advisory lock on conn
// using a detached timeout context. If unlocking fails or returns false, the
// underlying connection is closed before pgxpool.Conn.Release so a locked session
// is discarded rather than returned to the pool.
func releaseAdvisoryLock(ctx context.Context, conn *pgxpool.Conn, lockKey int64) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobsAdvisoryUnlockTimeout)
	defer cancel()

	var unlocked bool
	unlockErr := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockKey).Scan(&unlocked)
	if unlockErr != nil || !unlocked {
		_ = conn.Conn().Close(unlockCtx)
	}
}
