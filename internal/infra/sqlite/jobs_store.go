package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	sqliteWatchdogLockKey          = "system:jobs:watchdog"
	sqliteSchedulerLockKey         = "system:jobs:scheduler"
	sqliteSystemLockTTL            = 30 * time.Second
	sqliteSystemLockReleaseTimeout = 3 * time.Second
)

const jobSelectColsSQLite = `
	id, project_id, schedule_id, job_type, status, priority,
	payload_json, checkpoint_json, progress_json, result_summary_json,
	error_code, error_message, lease_owner, lease_expires_at,
	next_poll_at, attempt_count, max_attempts, cancel_requested_at,
	started_at, finished_at, created_at, updated_at
`

const jobStepSelectColsSQLite = `
	id, job_id, step_key, step_kind, status, attempts,
	max_retries, output_json, error_message, started_at, finished_at
`

const scheduleSelectColsSQLite = `
	id, project_id, name, job_type, payload_json, schedule_kind,
	cron_expr, interval_seconds, timezone, enabled, misfire_policy,
	next_run_at, last_run_at, last_job_id, last_skip_reason,
	created_at, updated_at
`

// JobsStore implements jobs.Store over SQLite WAL using dual-handle read/write
// isolation, BEGIN IMMEDIATE write transactions, and cross-process lease rows
// in data_refresh_claims for watchdog and scheduler coordination.
type JobsStore struct {
	db            *DB
	watchdogBusy  atomic.Bool
	schedulerBusy atomic.Bool
}

var _ jobs.Store = (*JobsStore)(nil)

// NewJobsStore constructs a SQLite-backed jobs.Store.
func NewJobsStore(db *DB) jobs.Store {
	return &JobsStore{db: db}
}

// ListJobs queries jobs matching optional project_id, job_type, and status filters.
func (s *JobsStore) ListJobs(ctx context.Context, filter jobs.ListJobsFilter, limit int) ([]jobs.Job, int, error) {
	var conditions []string
	var args []any

	if filter.ProjectID != nil {
		conditions = append(conditions, "project_id = ?")
		args = append(args, filter.ProjectID.String())
	}
	if jt := strings.TrimSpace(domain.SanitizeNUL(filter.JobType)); jt != "" {
		conditions = append(conditions, "job_type = ?")
		args = append(args, jt)
	}
	if filter.Status != "" {
		conditions = append(conditions, "status = ?")
		args = append(args, string(filter.Status))
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	var total int
	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM jobs %s", whereClause)
	if err := s.db.ReadDB().QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, MapError(err, "")
	}

	listArgs := make([]any, len(args), len(args)+2)
	copy(listArgs, args)
	listArgs = append(listArgs, limit, filter.Offset)
	listSQL := fmt.Sprintf(
		"SELECT %s FROM jobs %s ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?",
		jobSelectColsSQLite,
		whereClause,
	)

	rows, err := s.db.ReadDB().QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, MapError(err, "")
	}
	defer rows.Close()

	out := make([]jobs.Job, 0)
	for rows.Next() {
		j, scanErr := scanJobSQLite(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, MapError(err, "")
	}
	return out, total, nil
}

// GetJob loads a single job by ID.
func (s *JobsStore) GetJob(ctx context.Context, jobID uuid.UUID) (jobs.Job, error) {
	row := s.db.ReadDB().QueryRowContext(
		ctx,
		fmt.Sprintf("SELECT %s FROM jobs WHERE id = ?", jobSelectColsSQLite),
		jobID.String(),
	)
	return scanJobSQLite(row)
}

// GetJobWithSteps loads a job and its ordered idempotent step ledger.
func (s *JobsStore) GetJobWithSteps(ctx context.Context, jobID uuid.UUID) (jobs.Job, []jobs.JobStep, error) {
	job, err := s.GetJob(ctx, jobID)
	if err != nil {
		return jobs.Job{}, nil, err
	}

	rows, err := s.db.ReadDB().QueryContext(ctx, fmt.Sprintf(
		"SELECT %s FROM job_steps WHERE job_id = ? ORDER BY started_at ASC, id ASC",
		jobStepSelectColsSQLite,
	), jobID.String())
	if err != nil {
		return jobs.Job{}, nil, MapError(err, "")
	}
	defer rows.Close()

	steps := make([]jobs.JobStep, 0)
	for rows.Next() {
		st, scanErr := scanJobStepSQLite(rows)
		if scanErr != nil {
			return jobs.Job{}, nil, scanErr
		}
		steps = append(steps, st)
	}
	if err := rows.Err(); err != nil {
		return jobs.Job{}, nil, MapError(err, "")
	}
	return job, steps, nil
}

// ListSchedules lists schedules matching optional project_id and enabled filters.
func (s *JobsStore) ListSchedules(ctx context.Context, filter jobs.ListSchedulesFilter) ([]jobs.Schedule, error) {
	var conditions []string
	var args []any

	if filter.ProjectID != nil {
		conditions = append(conditions, "project_id = ?")
		args = append(args, filter.ProjectID.String())
	}
	if filter.Enabled != nil {
		conditions = append(conditions, "enabled = ?")
		args = append(args, boolToSQLiteInt(*filter.Enabled))
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := fmt.Sprintf(
		"SELECT %s FROM schedules %s ORDER BY (project_id IS NOT NULL) ASC, created_at ASC, id ASC",
		scheduleSelectColsSQLite,
		whereClause,
	)
	rows, err := s.db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, MapError(err, "")
	}
	defer rows.Close()

	out := make([]jobs.Schedule, 0)
	for rows.Next() {
		sc, scanErr := scanScheduleSQLite(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, MapError(err, "")
	}
	return out, nil
}

// GetSchedule loads a schedule by ID.
func (s *JobsStore) GetSchedule(ctx context.Context, id uuid.UUID) (jobs.Schedule, error) {
	row := s.db.ReadDB().QueryRowContext(
		ctx,
		fmt.Sprintf("SELECT %s FROM schedules WHERE id = ?", scheduleSelectColsSQLite),
		id.String(),
	)
	return scanScheduleSQLite(row)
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
	payload := string(nonEmptyJSONObjectSQLite(sched.PayloadJSON))

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("jobs: begin create schedule tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	created, err := scanScheduleSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		INSERT INTO schedules (
			id, project_id, name, job_type, payload_json, schedule_kind,
			cron_expr, interval_seconds, timezone, enabled, misfire_policy,
			next_run_at, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING %s
	`, scheduleSelectColsSQLite),
		sched.ID.String(),
		nullableUUIDArg(sched.ProjectID),
		sched.Name,
		sched.JobType,
		payload,
		sched.ScheduleKind,
		nullableStringArg(sched.CronExpr),
		nullableIntArg(sched.IntervalSeconds),
		sched.Timezone,
		boolToSQLiteInt(sched.Enabled),
		sched.MisfirePolicy,
		FormatTime(sched.NextRunAt),
		FormatTime(createdAt),
		FormatTime(updatedAt),
	))
	if err != nil {
		return jobs.Schedule{}, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Schedule{}, fmt.Errorf("jobs: commit create schedule tx: %w", MapError(err, ""))
	}
	return created, nil
}

// UpdateSchedule reads the schedule row inside a BEGIN IMMEDIATE transaction, applies mutate, and persists the result.
func (s *JobsStore) UpdateSchedule(
	ctx context.Context,
	id uuid.UUID,
	mutate func(cur jobs.Schedule) (jobs.Schedule, error),
) (jobs.Schedule, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("jobs: begin update schedule tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanScheduleSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(
		"SELECT %s FROM schedules WHERE id = ?",
		scheduleSelectColsSQLite,
	), id.String()))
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
	payload := string(nonEmptyJSONObjectSQLite(next.PayloadJSON))

	updated, err := scanScheduleSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		UPDATE schedules
		SET name = ?,
		    payload_json = ?,
		    schedule_kind = ?,
		    cron_expr = ?,
		    interval_seconds = ?,
		    timezone = ?,
		    enabled = ?,
		    misfire_policy = ?,
		    next_run_at = ?,
		    updated_at = ?
		WHERE id = ?
		RETURNING %s
	`, scheduleSelectColsSQLite),
		next.Name,
		payload,
		next.ScheduleKind,
		nullableStringArg(next.CronExpr),
		nullableIntArg(next.IntervalSeconds),
		next.Timezone,
		boolToSQLiteInt(next.Enabled),
		next.MisfirePolicy,
		FormatTime(next.NextRunAt),
		FormatTime(updatedAt),
		id.String(),
	))
	if err != nil {
		return jobs.Schedule{}, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Schedule{}, fmt.Errorf("jobs: commit update schedule tx: %w", MapError(err, ""))
	}
	return updated, nil
}

// DeleteSchedule deletes a project-owned schedule and protects system schedules with ErrConflict.
func (s *JobsStore) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin delete schedule tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var projectID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM schedules WHERE id = ?`, id.String()).Scan(&projectID); err != nil {
		return MapError(err, "")
	}
	if !projectID.Valid {
		return fmt.Errorf("%w: system schedules cannot be deleted", domain.ErrConflict)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id.String()); err != nil {
		return MapError(err, "")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("jobs: commit delete schedule tx: %w", MapError(err, ""))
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
	nowStr := FormatTime(now)
	payload := string(nonEmptyJSONObjectSQLite(j.PayloadJSON))

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("jobs: begin enqueue tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	created, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		INSERT INTO jobs (
			id, project_id, schedule_id, job_type, status, priority,
			payload_json, max_attempts, next_poll_at, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?)
		RETURNING %s
	`, jobSelectColsSQLite),
		j.ID.String(),
		nullableUUIDArg(j.ProjectID),
		nullableUUIDArg(j.ScheduleID),
		j.JobType,
		j.Priority,
		payload,
		j.MaxAttempts,
		FormatNullTime(j.NextPollAt),
		nowStr,
		nowStr,
	))
	if err != nil {
		return jobs.Job{}, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, fmt.Errorf("jobs: commit enqueue tx: %w", MapError(err, ""))
	}
	return created, nil
}

// CancelJob cancels a queued/sleeping job immediately or marks cancel_requested_at on a running/finalizing job.
func (s *JobsStore) CancelJob(ctx context.Context, jobID uuid.UUID, now time.Time) (jobs.Job, bool, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin cancel tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(
		"SELECT %s FROM jobs WHERE id = ?",
		jobSelectColsSQLite,
	), jobID.String()))
	if err != nil {
		return jobs.Job{}, false, err
	}

	if cur.Status.IsTerminal() {
		return jobs.Job{}, false, fmt.Errorf("%w: cannot cancel terminal job in status %q", domain.ErrConflict, cur.Status)
	}

	nowStr := FormatTime(now)
	var updated jobs.Job
	var completedEvent bool

	switch cur.Status {
	case jobs.StatusQueued, jobs.StatusSleeping:
		updated, err = scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
			UPDATE jobs
			SET status = 'cancelled',
			    cancel_requested_at = COALESCE(cancel_requested_at, ?),
			    next_poll_at = NULL,
			    finished_at = ?,
			    updated_at = ?
			WHERE id = ?
			RETURNING %s
		`, jobSelectColsSQLite), nowStr, nowStr, nowStr, jobID.String()))
		completedEvent = true
	case jobs.StatusRunning, jobs.StatusFinalizing:
		updated, err = scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
			UPDATE jobs
			SET cancel_requested_at = COALESCE(cancel_requested_at, ?),
			    updated_at = ?
			WHERE id = ?
			RETURNING %s
		`, jobSelectColsSQLite), nowStr, nowStr, jobID.String()))
		completedEvent = false
	default:
		return jobs.Job{}, false, fmt.Errorf("%w: cannot cancel job in status %q", domain.ErrConflict, cur.Status)
	}
	if err != nil {
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit cancel tx: %w", MapError(err, ""))
	}
	return updated, completedEvent, nil
}

// TriggerSchedule atomically enqueues one job for scheduleID if no active job is in flight.
func (s *JobsStore) TriggerSchedule(ctx context.Context, scheduleID uuid.UUID, now time.Time, defaultMaxAttempts int) (jobs.Job, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("jobs: begin trigger schedule tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	sched, err := scanScheduleSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(
		"SELECT %s FROM schedules WHERE id = ?",
		scheduleSelectColsSQLite,
	), scheduleID.String()))
	if err != nil {
		return jobs.Job{}, err
	}

	var hasActive int
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM jobs
			WHERE schedule_id = ?
			  AND status IN ('queued', 'running', 'sleeping', 'finalizing')
		)
	`, scheduleID.String()).Scan(&hasActive); err != nil {
		return jobs.Job{}, MapError(err, "")
	}
	if hasActive != 0 {
		return jobs.Job{}, fmt.Errorf("%w: schedule already has an active job in flight", domain.ErrConflict)
	}

	nowStr := FormatTime(now)
	newJobID := uuid.New()
	job, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		INSERT INTO jobs (
			id, project_id, schedule_id, job_type, status, priority,
			payload_json, max_attempts, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, 'queued', 0, ?, ?, ?, ?)
		RETURNING %s
	`, jobSelectColsSQLite),
		newJobID.String(),
		nullableUUIDArg(sched.ProjectID),
		sched.ID.String(),
		sched.JobType,
		string(sched.PayloadJSON),
		defaultMaxAttempts,
		nowStr,
		nowStr,
	))
	if err != nil {
		return jobs.Job{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE schedules
		SET last_run_at = ?,
		    last_job_id = ?,
		    last_skip_reason = NULL,
		    updated_at = ?
		WHERE id = ?
	`, nowStr, job.ID.String(), nowStr, sched.ID.String()); err != nil {
		return jobs.Job{}, MapError(err, "")
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, fmt.Errorf("jobs: commit trigger schedule tx: %w", MapError(err, ""))
	}
	return job, nil
}

// ClaimNextJob claims one due queued or sleeping job matching jobTypes inside a BEGIN IMMEDIATE transaction.
func (s *JobsStore) ClaimNextJob(
	ctx context.Context,
	leaseOwner string,
	jobTypes []string,
	now, leaseExpiresAt time.Time,
) (jobs.Job, bool, error) {
	if len(jobTypes) == 0 {
		return jobs.Job{}, false, nil
	}

	nowStr := FormatTime(now)
	leaseExpStr := FormatTime(leaseExpiresAt)

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(jobTypes)), ",")
	selectArgs := make([]any, 0, len(jobTypes)+2)
	for _, jt := range jobTypes {
		selectArgs = append(selectArgs, jt)
	}
	selectArgs = append(selectArgs, nowStr, nowStr)

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin claim tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var candidateID string
	selectSQL := fmt.Sprintf(`
		SELECT id
		FROM jobs
		WHERE job_type IN (%s)
		  AND (
			(status = 'queued' AND (next_poll_at IS NULL OR next_poll_at <= ?))
			OR (status = 'sleeping' AND next_poll_at <= ?)
		  )
		ORDER BY priority DESC, created_at ASC, id ASC
		LIMIT 1
	`, placeholders)
	if err := tx.QueryRowContext(ctx, selectSQL, selectArgs...).Scan(&candidateID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, MapError(err, "")
	}

	claimed, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		UPDATE jobs
		SET status           = 'running',
		    lease_owner      = ?,
		    lease_expires_at = ?,
		    attempt_count    = CASE WHEN status = 'queued' THEN attempt_count + 1 ELSE attempt_count END,
		    started_at       = COALESCE(started_at, ?),
		    updated_at       = ?
		WHERE id = ?
		RETURNING %s
	`, jobSelectColsSQLite), leaseOwner, leaseExpStr, nowStr, nowStr, candidateID))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit claim tx: %w", MapError(err, ""))
	}
	return claimed, true, nil
}

// HeartbeatJob extends lease_expires_at for a leased running/finalizing job and returns cancel_requested_at.
func (s *JobsStore) HeartbeatJob(
	ctx context.Context,
	jobID uuid.UUID,
	leaseOwner string,
	leaseUntil, now time.Time,
) (*time.Time, bool, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("jobs: begin heartbeat tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var cancelReqStr sql.NullString
	err = tx.QueryRowContext(ctx, `
		UPDATE jobs
		SET lease_expires_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND lease_owner = ?
		  AND status IN ('running', 'finalizing')
		RETURNING cancel_requested_at
	`, FormatTime(leaseUntil), FormatTime(now), jobID.String(), leaseOwner).Scan(&cancelReqStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, MapError(err, "")
	}

	cancelRequestedAt, err := ParseNullTime(cancelReqStr)
	if err != nil {
		return nil, false, fmt.Errorf("%w: parse cancel_requested_at: %v", domain.ErrDatabase, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("jobs: commit heartbeat tx: %w", MapError(err, ""))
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
	nowStr := FormatTime(now)
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin terminal success tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	updated, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		UPDATE jobs
		SET status = ?,
		    result_summary_json = ?,
		    error_code = NULL,
		    error_message = NULL,
		    lease_owner = NULL,
		    lease_expires_at = NULL,
		    next_poll_at = NULL,
		    finished_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND lease_owner = ?
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectColsSQLite), string(status), nullableStringArg(summary), nowStr, nowStr, jobID.String(), leaseOwner))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit terminal success tx: %w", MapError(err, ""))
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
	nowStr := FormatTime(now)
	nextPollStr := FormatTime(nextPollAt)

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin sleeping tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	updated, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		UPDATE jobs
		SET status = CASE WHEN cancel_requested_at IS NOT NULL THEN 'cancelled' ELSE 'sleeping' END,
		    lease_owner = NULL,
		    lease_expires_at = NULL,
		    next_poll_at = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL ELSE ? END,
		    finished_at = CASE WHEN cancel_requested_at IS NOT NULL THEN ? ELSE NULL END,
		    updated_at = ?
		WHERE id = ?
		  AND lease_owner = ?
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectColsSQLite), nextPollStr, nowStr, nowStr, jobID.String(), leaseOwner))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit sleeping tx: %w", MapError(err, ""))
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
	nowStr := FormatTime(now)
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin cancelled tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	updated, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
		UPDATE jobs
		SET status = 'cancelled',
		    lease_owner = NULL,
		    lease_expires_at = NULL,
		    next_poll_at = NULL,
		    finished_at = ?,
		    updated_at = ?
		WHERE id = ?
		  AND lease_owner = ?
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectColsSQLite), nowStr, nowStr, jobID.String(), leaseOwner))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit cancelled tx: %w", MapError(err, ""))
	}
	return updated, true, nil
}

// PersistFailure transitions a leased job after handler failure (fail-closed, retry backoff, or terminal).
func (s *JobsStore) PersistFailure(ctx context.Context, in jobs.FailurePersistInput) (jobs.Job, bool, error) {
	nowStr := FormatTime(in.Now)
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: begin failure tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var updated jobs.Job
	if in.PreserveFailure {
		updated, err = scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
			UPDATE jobs
			SET status = 'failed',
			    error_code = ?,
			    error_message = ?,
			    lease_owner = NULL,
			    lease_expires_at = NULL,
			    next_poll_at = NULL,
			    finished_at = ?,
			    updated_at = ?
			WHERE id = ?
			  AND lease_owner = ?
			  AND status IN ('running', 'finalizing')
			RETURNING %s
		`, jobSelectColsSQLite), in.ErrCode, in.ErrMessage, nowStr, nowStr, in.JobID.String(), in.LeaseOwner))
	} else if in.Retryable {
		updated, err = scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
			UPDATE jobs
			SET status = CASE WHEN cancel_requested_at IS NOT NULL THEN 'cancelled' ELSE 'queued' END,
			    error_code = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL ELSE ? END,
			    error_message = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL ELSE ? END,
			    lease_owner = NULL,
			    lease_expires_at = NULL,
			    next_poll_at = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL ELSE ? END,
			    finished_at = CASE WHEN cancel_requested_at IS NOT NULL THEN ? ELSE NULL END,
			    updated_at = ?
			WHERE id = ?
			  AND lease_owner = ?
			  AND status IN ('running', 'finalizing')
			RETURNING %s
		`, jobSelectColsSQLite), in.ErrCode, in.ErrMessage, FormatNullTime(in.NextPollAt), nowStr, nowStr, in.JobID.String(), in.LeaseOwner))
	} else {
		updated, err = scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
			UPDATE jobs
			SET status = CASE WHEN cancel_requested_at IS NOT NULL THEN 'cancelled' ELSE 'failed' END,
			    error_code = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL ELSE ? END,
			    error_message = CASE WHEN cancel_requested_at IS NOT NULL THEN NULL ELSE ? END,
			    lease_owner = NULL,
			    lease_expires_at = NULL,
			    next_poll_at = NULL,
			    finished_at = ?,
			    updated_at = ?
			WHERE id = ?
			  AND lease_owner = ?
			  AND status IN ('running', 'finalizing')
			RETURNING %s
		`, jobSelectColsSQLite), in.ErrCode, in.ErrMessage, nowStr, nowStr, in.JobID.String(), in.LeaseOwner))
	}
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Job{}, false, nil
		}
		return jobs.Job{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return jobs.Job{}, false, fmt.Errorf("jobs: commit failure tx: %w", MapError(err, ""))
	}
	return updated, true, nil
}

// ReleaseOwnedLeases releases all running/finalizing leases held by leaseOwner on orderly shutdown.
func (s *JobsStore) ReleaseOwnedLeases(ctx context.Context, leaseOwner string, now time.Time) ([]jobs.Job, error) {
	nowStr := FormatTime(now)
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("jobs: begin release owned leases tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		UPDATE jobs
		SET status = CASE
				WHEN cancel_requested_at IS NOT NULL THEN 'cancelled'
				ELSE 'queued'
			END,
			lease_owner = NULL,
			lease_expires_at = NULL,
			next_poll_at = CASE
				WHEN cancel_requested_at IS NOT NULL THEN NULL
				ELSE ?
			END,
			attempt_count = CASE
				WHEN cancel_requested_at IS NOT NULL THEN attempt_count
				ELSE MAX(attempt_count - 1, 0)
			END,
			finished_at = CASE
				WHEN cancel_requested_at IS NOT NULL THEN ?
				ELSE NULL
			END,
			updated_at = ?
		WHERE lease_owner = ?
		  AND status IN ('running', 'finalizing')
		RETURNING %s
	`, jobSelectColsSQLite), nowStr, nowStr, nowStr, leaseOwner)
	if err != nil {
		return nil, MapError(err, "")
	}

	released := make([]jobs.Job, 0)
	for rows.Next() {
		j, scanErr := scanJobSQLite(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		released = append(released, j)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, MapError(rowsErr, "")
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("jobs: commit release owned leases tx: %w", MapError(err, ""))
	}
	return released, nil
}

// ReconcileStaleLeases acquires process-local and cross-process watchdog coordination locks
// and reclaims running/finalizing jobs whose lease_expires_at < now.
func (s *JobsStore) ReconcileStaleLeases(ctx context.Context, now time.Time) ([]jobs.Job, bool, error) {
	if !s.watchdogBusy.CompareAndSwap(false, true) {
		return nil, false, nil
	}
	defer s.watchdogBusy.Store(false)

	token, acquired, err := s.tryAcquireSystemLock(ctx, sqliteWatchdogLockKey)
	if err != nil {
		return nil, false, err
	}
	if !acquired {
		return nil, false, nil
	}
	defer s.releaseSystemLock(ctx, sqliteWatchdogLockKey, token)

	nowStr := FormatTime(now)
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, true, fmt.Errorf("jobs: begin watchdog tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		UPDATE jobs
		SET status = CASE
				WHEN cancel_requested_at IS NOT NULL THEN 'cancelled'
				WHEN attempt_count >= max_attempts THEN 'failed'
				ELSE 'queued'
			END,
			error_code = CASE
				WHEN cancel_requested_at IS NOT NULL THEN NULL
				WHEN attempt_count >= max_attempts THEN 'LEASE_EXPIRED'
				ELSE error_code
			END,
			error_message = CASE
				WHEN cancel_requested_at IS NOT NULL THEN NULL
				WHEN attempt_count >= max_attempts THEN 'worker lease expired after max attempts'
				ELSE 'reclaimed after stale worker lease'
			END,
			lease_owner = NULL,
			lease_expires_at = NULL,
			next_poll_at = CASE
				WHEN cancel_requested_at IS NULL AND attempt_count < max_attempts THEN ?
				ELSE NULL
			END,
			finished_at = CASE
				WHEN cancel_requested_at IS NOT NULL OR attempt_count >= max_attempts THEN ?
				ELSE NULL
			END,
			updated_at = ?
		WHERE status IN ('running', 'finalizing')
		  AND lease_expires_at < ?
		RETURNING %s
	`, jobSelectColsSQLite), nowStr, nowStr, nowStr, nowStr)
	if err != nil {
		return nil, true, MapError(err, "")
	}

	reclaimed := make([]jobs.Job, 0)
	for rows.Next() {
		j, scanErr := scanJobSQLite(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, true, scanErr
		}
		reclaimed = append(reclaimed, j)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, true, MapError(rowsErr, "")
	}

	if err := tx.Commit(); err != nil {
		return nil, true, fmt.Errorf("jobs: commit watchdog tx: %w", MapError(err, ""))
	}
	return reclaimed, true, nil
}

// RunSchedulerTick acquires process-local and cross-process scheduler coordination locks
// and processes due enabled schedules inside a single BEGIN IMMEDIATE transaction.
func (s *JobsStore) RunSchedulerTick(
	ctx context.Context,
	now time.Time,
	graceWindow time.Duration,
	defaultMaxAttempts int,
	nextRun func(jobs.Schedule, time.Time) (time.Time, error),
) ([]jobs.Job, jobs.SchedulerTickReport, error) {
	if !s.schedulerBusy.CompareAndSwap(false, true) {
		return nil, jobs.SchedulerTickReport{LockAcquired: false}, nil
	}
	defer s.schedulerBusy.Store(false)

	token, acquired, err := s.tryAcquireSystemLock(ctx, sqliteSchedulerLockKey)
	if err != nil {
		return nil, jobs.SchedulerTickReport{}, err
	}
	if !acquired {
		return nil, jobs.SchedulerTickReport{LockAcquired: false}, nil
	}
	defer s.releaseSystemLock(ctx, sqliteSchedulerLockKey, token)

	nowUTC := now.UTC()
	nowStr := FormatTime(nowUTC)

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: begin scheduler tick tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s
		FROM schedules
		WHERE enabled = 1
		  AND next_run_at <= ?
		ORDER BY next_run_at ASC, id ASC
	`, scheduleSelectColsSQLite), nowStr)
	if err != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, MapError(err, "")
	}

	due := make([]jobs.Schedule, 0)
	for rows.Next() {
		sc, scanErr := scanScheduleSQLite(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, scanErr
		}
		due = append(due, sc)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, MapError(rowsErr, "")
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
		nextFutureStr := FormatTime(nextFutureRun)

		if sc.MisfirePolicy == jobs.MisfirePolicySkip && nowUTC.Sub(sc.NextRunAt) > graceWindow {
			if _, err := tx.ExecContext(ctx, `
				UPDATE schedules
				SET next_run_at = ?,
				    last_skip_reason = 'misfire_skipped',
				    updated_at = ?
				WHERE id = ?
			`, nextFutureStr, nowStr, sc.ID.String()); err != nil {
				return nil, jobs.SchedulerTickReport{LockAcquired: true}, MapError(err, "")
			}
			report.Skipped++
			continue
		}

		var hasActive int
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM jobs
				WHERE schedule_id = ?
				  AND status IN ('queued', 'running', 'sleeping', 'finalizing')
			)
		`, sc.ID.String()).Scan(&hasActive); err != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, MapError(err, "")
		}

		if hasActive != 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE schedules
				SET next_run_at = ?,
				    last_skip_reason = 'active_job_in_flight',
				    updated_at = ?
				WHERE id = ?
			`, nextFutureStr, nowStr, sc.ID.String()); err != nil {
				return nil, jobs.SchedulerTickReport{LockAcquired: true}, MapError(err, "")
			}
			report.Skipped++
			continue
		}

		newJobID := uuid.New()
		newJob, err := scanJobSQLite(tx.QueryRowContext(ctx, fmt.Sprintf(`
			INSERT INTO jobs (
				id, project_id, schedule_id, job_type, status, priority,
				payload_json, max_attempts, created_at, updated_at
			)
			VALUES (?, ?, ?, ?, 'queued', 0, ?, ?, ?, ?)
			RETURNING %s
		`, jobSelectColsSQLite),
			newJobID.String(),
			nullableUUIDArg(sc.ProjectID),
			sc.ID.String(),
			sc.JobType,
			string(sc.PayloadJSON),
			defaultMaxAttempts,
			nowStr,
			nowStr,
		))
		if err != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE schedules
			SET last_run_at = ?,
			    last_job_id = ?,
			    last_skip_reason = NULL,
			    next_run_at = ?,
			    updated_at = ?
			WHERE id = ?
		`, nowStr, newJob.ID.String(), nextFutureStr, nowStr, sc.ID.String()); err != nil {
			return nil, jobs.SchedulerTickReport{LockAcquired: true}, MapError(err, "")
		}

		enqueuedJobs = append(enqueuedJobs, newJob)
		report.Enqueued++
	}

	if err := tx.Commit(); err != nil {
		return nil, jobs.SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: commit scheduler tick tx: %w", MapError(err, ""))
	}
	return enqueuedJobs, report, nil
}

// BeginIdempotentStep executes phase 1 of the 4-branch short-transaction step protocol.
func (s *JobsStore) BeginIdempotentStep(
	ctx context.Context,
	jobID uuid.UUID,
	stepKey string,
	kind jobs.StepKind,
	maxRetries int,
	now time.Time,
) (jobs.StepBeginDecision, error) {
	nowStr := FormatTime(now)

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return jobs.StepBeginDecision{}, fmt.Errorf("jobs: begin step tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var (
		rowIDStr      string
		rowKindStr    string
		rowStatus     string
		rowAttempts   int
		rowMaxRetries int
		rowOutput     sql.NullString
	)
	err = tx.QueryRowContext(ctx, `
		SELECT id, step_kind, status, attempts, max_retries, output_json
		FROM job_steps
		WHERE job_id = ? AND step_key = ?
	`, jobID.String(), stepKey).Scan(&rowIDStr, &rowKindStr, &rowStatus, &rowAttempts, &rowMaxRetries, &rowOutput)

	switch {
	case err == nil:
		rowID, parseErr := uuid.Parse(rowIDStr)
		if parseErr != nil {
			return jobs.StepBeginDecision{}, fmt.Errorf("%w: parse job_step id %q: %v", domain.ErrDatabase, rowIDStr, parseErr)
		}
		rowKind := jobs.StepKind(rowKindStr)

		switch rowStatus {
		case jobs.StepStatusCompleted, jobs.StepStatusSkipped:
			if commitErr := tx.Commit(); commitErr != nil {
				return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit step replay tx: %w", MapError(commitErr, ""))
			}
			return jobs.StepBeginDecision{
				Replayed: true,
				Output:   nullRawJSONSQLite(rowOutput),
				StepID:   rowID,
				Attempts: rowAttempts,
			}, nil

		case jobs.StepStatusRunning:
			if rowKind == jobs.StepKindPaidSubmission || kind == jobs.StepKindPaidSubmission {
				if commitErr := tx.Commit(); commitErr != nil {
					return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit uncertain paid step tx: %w", MapError(commitErr, ""))
				}
				return jobs.StepBeginDecision{}, fmt.Errorf("%w: paid_submission step %q found in running state", domain.ErrPaidStepUncertain, stepKey)
			}
			if rowAttempts > rowMaxRetries {
				if _, uerr := tx.ExecContext(ctx, `
					UPDATE job_steps
					SET status = 'failed',
					    error_message = 'step retries exhausted',
					    finished_at = ?
					WHERE id = ?
				`, nowStr, rowIDStr); uerr != nil {
					return jobs.StepBeginDecision{}, MapError(uerr, "")
				}
				if commitErr := tx.Commit(); commitErr != nil {
					return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit exhausted running step tx: %w", MapError(commitErr, ""))
				}
				return jobs.StepBeginDecision{}, fmt.Errorf("%w: step %q attempts=%d max_retries=%d", domain.ErrStepRetriesExhausted, stepKey, rowAttempts, rowMaxRetries)
			}
			var attempts int
			if uerr := tx.QueryRowContext(ctx, `
				UPDATE job_steps
				SET attempts = attempts + 1,
				    started_at = ?
				WHERE id = ?
				RETURNING attempts
			`, nowStr, rowIDStr).Scan(&attempts); uerr != nil {
				return jobs.StepBeginDecision{}, MapError(uerr, "")
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit retry running step tx: %w", MapError(commitErr, ""))
			}
			return jobs.StepBeginDecision{
				Replayed: false,
				StepID:   rowID,
				Attempts: attempts,
			}, nil

		case jobs.StepStatusFailed:
			if rowKind == jobs.StepKindPaidSubmission || kind == jobs.StepKindPaidSubmission || rowAttempts > rowMaxRetries {
				if commitErr := tx.Commit(); commitErr != nil {
					return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit exhausted failed step tx: %w", MapError(commitErr, ""))
				}
				return jobs.StepBeginDecision{}, fmt.Errorf("%w: step %q failed with attempts=%d max_retries=%d", domain.ErrStepRetriesExhausted, stepKey, rowAttempts, rowMaxRetries)
			}
			var attempts int
			if uerr := tx.QueryRowContext(ctx, `
				UPDATE job_steps
				SET status = 'running',
				    attempts = attempts + 1,
				    error_message = NULL,
				    finished_at = NULL,
				    started_at = ?
				WHERE id = ?
				RETURNING attempts
			`, nowStr, rowIDStr).Scan(&attempts); uerr != nil {
				return jobs.StepBeginDecision{}, MapError(uerr, "")
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit retry failed step tx: %w", MapError(commitErr, ""))
			}
			return jobs.StepBeginDecision{
				Replayed: false,
				StepID:   rowID,
				Attempts: attempts,
			}, nil

		default:
			return jobs.StepBeginDecision{}, fmt.Errorf("%w: unexpected step status %q", domain.ErrConflict, rowStatus)
		}

	case errors.Is(err, sql.ErrNoRows):
		newID := uuid.New()
		if _, insErr := tx.ExecContext(ctx, `
			INSERT INTO job_steps (
				id, job_id, step_key, step_kind, status, attempts, max_retries, started_at
			)
			VALUES (?, ?, ?, ?, 'running', 1, ?, ?)
		`, newID.String(), jobID.String(), stepKey, string(kind), maxRetries, nowStr); insErr != nil {
			return jobs.StepBeginDecision{}, MapError(insErr, "")
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return jobs.StepBeginDecision{}, fmt.Errorf("jobs: commit new step tx: %w", MapError(commitErr, ""))
		}
		return jobs.StepBeginDecision{
			Replayed: false,
			StepID:   newID,
			Attempts: 1,
		}, nil

	default:
		return jobs.StepBeginDecision{}, MapError(err, "")
	}
}

// CompleteIdempotentStep marks a step completed and stores its optional output JSON.
func (s *JobsStore) CompleteIdempotentStep(ctx context.Context, stepID uuid.UUID, output *string, finishedAt time.Time) error {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin complete step tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE job_steps
		SET status = 'completed',
		    output_json = ?,
		    error_message = NULL,
		    finished_at = ?
		WHERE id = ?
	`, nullableStringArg(output), FormatTime(finishedAt), stepID.String()); err != nil {
		return MapError(err, "")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("jobs: commit complete step tx: %w", MapError(err, ""))
	}
	return nil
}

// FailIdempotentStep marks a step failed with errMsg.
func (s *JobsStore) FailIdempotentStep(ctx context.Context, stepID uuid.UUID, errMsg string, finishedAt time.Time) error {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin fail step tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE job_steps
		SET status = 'failed',
		    error_message = ?,
		    finished_at = ?
		WHERE id = ?
	`, errMsg, FormatTime(finishedAt), stepID.String()); err != nil {
		return MapError(err, "")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("jobs: commit fail step tx: %w", MapError(err, ""))
	}
	return nil
}

// SaveCheckpoint updates checkpoint_json on a leased job.
func (s *JobsStore) SaveCheckpoint(ctx context.Context, jobID uuid.UUID, leaseOwner string, checkpointJSON string, now time.Time) error {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin save checkpoint tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET checkpoint_json = ?,
		    updated_at = ?
		WHERE id = ? AND lease_owner = ? AND status IN ('running', 'finalizing')
	`, checkpointJSON, FormatTime(now), jobID.String(), leaseOwner)
	if err != nil {
		return MapError(err, "")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%w: save checkpoint rows affected: %v", domain.ErrDatabase, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: job lease lost while saving checkpoint", domain.ErrConflict)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("jobs: commit save checkpoint tx: %w", MapError(err, ""))
	}
	return nil
}

// PublishProgress updates progress_json on a leased job.
func (s *JobsStore) PublishProgress(ctx context.Context, jobID uuid.UUID, leaseOwner string, progressJSON string, now time.Time) error {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin publish progress tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET progress_json = ?,
		    updated_at = ?
		WHERE id = ? AND lease_owner = ? AND status IN ('running', 'finalizing')
	`, progressJSON, FormatTime(now), jobID.String(), leaseOwner)
	if err != nil {
		return MapError(err, "")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%w: publish progress rows affected: %v", domain.ErrDatabase, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: job lease lost while publishing progress", domain.ErrConflict)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("jobs: commit publish progress tx: %w", MapError(err, ""))
	}
	return nil
}

// EnterFinalizing transitions a leased job into status = 'finalizing'.
func (s *JobsStore) EnterFinalizing(ctx context.Context, jobID uuid.UUID, leaseOwner string, now time.Time) error {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jobs: begin enter finalizing tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET status = 'finalizing',
		    updated_at = ?
		WHERE id = ? AND lease_owner = ? AND status IN ('running', 'finalizing')
	`, FormatTime(now), jobID.String(), leaseOwner)
	if err != nil {
		return MapError(err, "")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%w: enter finalizing rows affected: %v", domain.ErrDatabase, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: job lease lost while entering finalizing", domain.ErrConflict)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("jobs: commit enter finalizing tx: %w", MapError(err, ""))
	}
	return nil
}

// IsCancelRequested reports whether cancel_requested_at is set on jobID.
func (s *JobsStore) IsCancelRequested(ctx context.Context, jobID uuid.UUID) (bool, error) {
	var cancelRequestedAt sql.NullString
	err := s.db.ReadDB().QueryRowContext(
		ctx,
		`SELECT cancel_requested_at FROM jobs WHERE id = ?`,
		jobID.String(),
	).Scan(&cancelRequestedAt)
	if err != nil {
		return false, MapError(err, "")
	}
	ts, err := ParseNullTime(cancelRequestedAt)
	if err != nil {
		return false, fmt.Errorf("%w: parse cancel_requested_at: %v", domain.ErrDatabase, err)
	}
	return ts != nil, nil
}

// PruneExpiredRecords deletes stale project_research_log rows before researchCutoffDate
// and expired data_refresh_claims rows before claimsCutoff.
func (s *JobsStore) PruneExpiredRecords(ctx context.Context, researchCutoffDate string, claimsCutoff time.Time) (int, int, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("maintenance_prune: begin prune tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	logRes, err := tx.ExecContext(ctx, `
		DELETE FROM project_research_log
		WHERE entry_date < ?
	`, researchCutoffDate)
	if err != nil {
		return 0, 0, fmt.Errorf("maintenance_prune: prune project_research_log: %w", MapError(err, ""))
	}
	logsPruned, err := logRes.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("%w: research log rows affected: %v", domain.ErrDatabase, err)
	}

	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}

	claimRes, err := tx.ExecContext(ctx, `
		DELETE FROM data_refresh_claims
		WHERE next_attempt_at < ?
	`, FormatTime(claimsCutoff))
	if err != nil {
		return 0, 0, fmt.Errorf("maintenance_prune: prune data_refresh_claims: %w", MapError(err, ""))
	}
	claimsPruned, err := claimRes.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("%w: claims rows affected: %v", domain.ErrDatabase, err)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("maintenance_prune: commit prune tx: %w", MapError(err, ""))
	}
	return int(logsPruned), int(claimsPruned), nil
}

func (s *JobsStore) tryAcquireSystemLock(ctx context.Context, claimKey string) (uuid.UUID, bool, error) {
	now := time.Now().UTC()
	nowStr := FormatTime(now)
	expiresStr := FormatTime(now.Add(sqliteSystemLockTTL))
	token := uuid.New()

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("jobs: begin lock tx %q: %w", claimKey, MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var returnedTokenStr string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO data_refresh_claims (
			claim_key, project_id, fence_token, next_attempt_at, created_at, updated_at
		)
		VALUES (?, NULL, ?, ?, ?, ?)
		ON CONFLICT (claim_key) DO UPDATE
			SET project_id = excluded.project_id,
			    fence_token = excluded.fence_token,
			    next_attempt_at = excluded.next_attempt_at,
			    updated_at = excluded.updated_at
			WHERE data_refresh_claims.next_attempt_at <= ?
		RETURNING fence_token
	`, claimKey, token.String(), expiresStr, nowStr, nowStr, nowStr).Scan(&returnedTokenStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, fmt.Errorf("jobs: acquire lock %q: %w", claimKey, MapError(err, ""))
	}

	returnedToken, err := uuid.Parse(returnedTokenStr)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("%w: parse lock fence_token %q: %v", domain.ErrDatabase, returnedTokenStr, err)
	}
	if err := tx.Commit(); err != nil {
		return uuid.Nil, false, fmt.Errorf("jobs: commit lock tx %q: %w", claimKey, MapError(err, ""))
	}
	return returnedToken, true, nil
}

func (s *JobsStore) releaseSystemLock(ctx context.Context, claimKey string, token uuid.UUID) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sqliteSystemLockReleaseTimeout)
	defer cancel()

	tx, err := s.db.WriteDB().BeginTx(unlockCtx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	_, _ = tx.ExecContext(unlockCtx, `
		DELETE FROM data_refresh_claims
		WHERE claim_key = ? AND fence_token = ?
	`, claimKey, token.String())
	_ = tx.Commit()
}

func scanJobSQLite(row rowScanner) (jobs.Job, error) {
	var (
		idStr             string
		projectIDStr      sql.NullString
		scheduleIDStr     sql.NullString
		jobType           string
		status            string
		priority          int
		payloadStr        string
		checkpointStr     string
		progressStr       string
		summaryStr        sql.NullString
		errorCode         sql.NullString
		errorMessage      sql.NullString
		leaseOwner        sql.NullString
		leaseExpiresAtStr sql.NullString
		nextPollAtStr     sql.NullString
		attemptCount      int
		maxAttempts       int
		cancelReqStr      sql.NullString
		startedAtStr      sql.NullString
		finishedAtStr     sql.NullString
		createdAtStr      string
		updatedAtStr      string
	)
	if err := row.Scan(
		&idStr,
		&projectIDStr,
		&scheduleIDStr,
		&jobType,
		&status,
		&priority,
		&payloadStr,
		&checkpointStr,
		&progressStr,
		&summaryStr,
		&errorCode,
		&errorMessage,
		&leaseOwner,
		&leaseExpiresAtStr,
		&nextPollAtStr,
		&attemptCount,
		&maxAttempts,
		&cancelReqStr,
		&startedAtStr,
		&finishedAtStr,
		&createdAtStr,
		&updatedAtStr,
	); err != nil {
		return jobs.Job{}, MapError(err, "")
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse job id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projectID, err := parseNullUUIDSQLite(projectIDStr, "project_id")
	if err != nil {
		return jobs.Job{}, err
	}
	scheduleID, err := parseNullUUIDSQLite(scheduleIDStr, "schedule_id")
	if err != nil {
		return jobs.Job{}, err
	}
	leaseExpiresAt, err := ParseNullTime(leaseExpiresAtStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse lease_expires_at: %v", domain.ErrDatabase, err)
	}
	nextPollAt, err := ParseNullTime(nextPollAtStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse next_poll_at: %v", domain.ErrDatabase, err)
	}
	cancelRequestedAt, err := ParseNullTime(cancelReqStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse cancel_requested_at: %v", domain.ErrDatabase, err)
	}
	startedAt, err := ParseNullTime(startedAtStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse started_at: %v", domain.ErrDatabase, err)
	}
	finishedAt, err := ParseNullTime(finishedAtStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse finished_at: %v", domain.ErrDatabase, err)
	}
	createdAt, err := ParseTime(createdAtStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse created_at: %v", domain.ErrDatabase, err)
	}
	updatedAt, err := ParseTime(updatedAtStr)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("%w: parse updated_at: %v", domain.ErrDatabase, err)
	}

	return jobs.Job{
		ID:                id,
		ProjectID:         projectID,
		ScheduleID:        scheduleID,
		JobType:           jobType,
		Status:            jobs.Status(status),
		Priority:          priority,
		PayloadJSON:       nonEmptyJSONObjectSQLite([]byte(payloadStr)),
		CheckpointJSON:    nonEmptyJSONObjectSQLite([]byte(checkpointStr)),
		ProgressJSON:      nonEmptyJSONObjectSQLite([]byte(progressStr)),
		ResultSummaryJSON: nullRawJSONSQLite(summaryStr),
		ErrorCode:         nullStringPtr(errorCode),
		ErrorMessage:      nullStringPtr(errorMessage),
		LeaseOwner:        nullStringPtr(leaseOwner),
		LeaseExpiresAt:    leaseExpiresAt,
		NextPollAt:        nextPollAt,
		AttemptCount:      attemptCount,
		MaxAttempts:       maxAttempts,
		CancelRequestedAt: cancelRequestedAt,
		StartedAt:         startedAt,
		FinishedAt:        finishedAt,
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
	}, nil
}

func scanJobStepSQLite(row rowScanner) (jobs.JobStep, error) {
	var (
		idStr         string
		jobIDStr      string
		stepKey       string
		stepKind      string
		status        string
		attempts      int
		maxRetries    int
		outputStr     sql.NullString
		errorMessage  sql.NullString
		startedAtStr  string
		finishedAtStr sql.NullString
	)
	if err := row.Scan(
		&idStr,
		&jobIDStr,
		&stepKey,
		&stepKind,
		&status,
		&attempts,
		&maxRetries,
		&outputStr,
		&errorMessage,
		&startedAtStr,
		&finishedAtStr,
	); err != nil {
		return jobs.JobStep{}, MapError(err, "")
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return jobs.JobStep{}, fmt.Errorf("%w: parse job_step id %q: %v", domain.ErrDatabase, idStr, err)
	}
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		return jobs.JobStep{}, fmt.Errorf("%w: parse job_step job_id %q: %v", domain.ErrDatabase, jobIDStr, err)
	}
	startedAt, err := ParseTime(startedAtStr)
	if err != nil {
		return jobs.JobStep{}, fmt.Errorf("%w: parse job_step started_at: %v", domain.ErrDatabase, err)
	}
	finishedAt, err := ParseNullTime(finishedAtStr)
	if err != nil {
		return jobs.JobStep{}, fmt.Errorf("%w: parse job_step finished_at: %v", domain.ErrDatabase, err)
	}

	return jobs.JobStep{
		ID:           id,
		JobID:        jobID,
		StepKey:      stepKey,
		StepKind:     jobs.StepKind(stepKind),
		Status:       status,
		Attempts:     attempts,
		MaxRetries:   maxRetries,
		OutputJSON:   nullRawJSONSQLite(outputStr),
		ErrorMessage: nullStringPtr(errorMessage),
		StartedAt:    startedAt,
		FinishedAt:   finishedAt,
	}, nil
}

func scanScheduleSQLite(row rowScanner) (jobs.Schedule, error) {
	var (
		idStr           string
		projectIDStr    sql.NullString
		name            string
		jobType         string
		payloadStr      string
		scheduleKind    string
		cronExpr        sql.NullString
		intervalSeconds sql.NullInt64
		timezone        string
		enabledInt      int
		misfirePolicy   string
		nextRunAtStr    string
		lastRunAtStr    sql.NullString
		lastJobIDStr    sql.NullString
		lastSkipReason  sql.NullString
		createdAtStr    string
		updatedAtStr    string
	)
	if err := row.Scan(
		&idStr,
		&projectIDStr,
		&name,
		&jobType,
		&payloadStr,
		&scheduleKind,
		&cronExpr,
		&intervalSeconds,
		&timezone,
		&enabledInt,
		&misfirePolicy,
		&nextRunAtStr,
		&lastRunAtStr,
		&lastJobIDStr,
		&lastSkipReason,
		&createdAtStr,
		&updatedAtStr,
	); err != nil {
		return jobs.Schedule{}, MapError(err, "")
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("%w: parse schedule id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projectID, err := parseNullUUIDSQLite(projectIDStr, "project_id")
	if err != nil {
		return jobs.Schedule{}, err
	}
	lastJobID, err := parseNullUUIDSQLite(lastJobIDStr, "last_job_id")
	if err != nil {
		return jobs.Schedule{}, err
	}
	nextRunAt, err := ParseTime(nextRunAtStr)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("%w: parse next_run_at: %v", domain.ErrDatabase, err)
	}
	lastRunAt, err := ParseNullTime(lastRunAtStr)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("%w: parse last_run_at: %v", domain.ErrDatabase, err)
	}
	createdAt, err := ParseTime(createdAtStr)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("%w: parse created_at: %v", domain.ErrDatabase, err)
	}
	updatedAt, err := ParseTime(updatedAtStr)
	if err != nil {
		return jobs.Schedule{}, fmt.Errorf("%w: parse updated_at: %v", domain.ErrDatabase, err)
	}

	var intervalPtr *int
	if intervalSeconds.Valid {
		v := int(intervalSeconds.Int64)
		intervalPtr = &v
	}

	return jobs.Schedule{
		ID:              id,
		ProjectID:       projectID,
		Name:            name,
		JobType:         jobType,
		PayloadJSON:     nonEmptyJSONObjectSQLite([]byte(payloadStr)),
		ScheduleKind:    scheduleKind,
		CronExpr:        nullStringPtr(cronExpr),
		IntervalSeconds: intervalPtr,
		Timezone:        timezone,
		Enabled:         enabledInt != 0,
		MisfirePolicy:   misfirePolicy,
		NextRunAt:       nextRunAt,
		LastRunAt:       lastRunAt,
		LastJobID:       lastJobID,
		LastSkipReason:  nullStringPtr(lastSkipReason),
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
	}, nil
}

func parseNullUUIDSQLite(ns sql.NullString, col string) (*uuid.UUID, error) {
	if !ns.Valid {
		return nil, nil
	}
	id, err := uuid.Parse(ns.String)
	if err != nil {
		return nil, fmt.Errorf("%w: parse %s %q: %v", domain.ErrDatabase, col, ns.String, err)
	}
	return &id, nil
}

func nullableUUIDArg(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

func nullableStringArg(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func nullableIntArg(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func boolToSQLiteInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func cloneRawJSONSQLite(src []byte) json.RawMessage {
	if src == nil {
		return nil
	}
	out := make(json.RawMessage, len(src))
	copy(out, src)
	return out
}

func nonEmptyJSONObjectSQLite(b []byte) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(`{}`)
	}
	return cloneRawJSONSQLite(b)
}

func nullRawJSONSQLite(ns sql.NullString) json.RawMessage {
	if !ns.Valid {
		return nil
	}
	return cloneRawJSONSQLite([]byte(ns.String))
}
