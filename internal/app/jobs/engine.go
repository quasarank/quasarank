package jobs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

var (
	errShutdownRelease = errors.New("jobs: engine shutting down; releasing lease")
	errLeaseLost       = errors.New("jobs: worker lease lost")
	errJobCancelled    = errors.New("jobs: cancellation requested")
)

// Engine runs durable PostgreSQL-backed background jobs, lease heartbeats,
// advisory-locked stale lease recovery, and misfire-coalescing schedule ticks.
type Engine struct {
	pool   *pgxpool.Pool
	broker EventPublisher
	cfg    EngineConfig

	handlersMu sync.RWMutex
	handlers   map[string]Handler

	wakeCh chan struct{}

	stateMu       sync.Mutex
	started       bool
	stopping      bool
	stopped       bool
	shutdownDone  chan struct{}
	loopCancel    context.CancelFunc
	execCancel    context.CancelCauseFunc
	stopAfterFunc func() bool
	wg            sync.WaitGroup
}

// NewEngine constructs an Engine with canonical defaults for any omitted EngineConfig fields.
func NewEngine(pool *pgxpool.Pool, broker EventPublisher, cfg EngineConfig) *Engine {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultWorkerConcurrency
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = DefaultLeaseTTL
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if cfg.HeartbeatInterval >= cfg.LeaseTTL {
		hb := cfg.LeaseTTL / 4
		if hb < 10*time.Millisecond {
			hb = 10 * time.Millisecond
		}
		cfg.HeartbeatInterval = hb
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultWorkerPollInterval
	}
	if cfg.WatchdogInterval <= 0 {
		cfg.WatchdogInterval = DefaultWatchdogInterval
	}
	if cfg.ScheduleTickInterval <= 0 {
		cfg.ScheduleTickInterval = DefaultScheduleTickInterval
	}
	if cfg.GracefulReleaseLimit <= 0 {
		cfg.GracefulReleaseLimit = DefaultGracefulReleaseLimit
	}
	if cfg.MisfireGraceWindow <= 0 {
		cfg.MisfireGraceWindow = DefaultMisfireGraceWindow
	}
	cfg.LeaseOwner = strings.TrimSpace(postgres.SanitizeNUL(cfg.LeaseOwner))
	if cfg.LeaseOwner == "" {
		cfg.LeaseOwner = fmt.Sprintf("lab-%d-%s", os.Getpid(), uuid.NewString()[:8])
	}

	return &Engine{
		pool:     pool,
		broker:   broker,
		cfg:      cfg,
		handlers: make(map[string]Handler),
		wakeCh:   make(chan struct{}, 1),
	}
}

// Register registers a Handler for its job type.
func (e *Engine) Register(h Handler) error {
	if h == nil {
		return fmt.Errorf("%w: handler must not be nil", domain.ErrValidation)
	}
	jobType := strings.TrimSpace(postgres.SanitizeNUL(h.Type()))
	if n := utf8.RuneCountInString(jobType); n < 1 || n > 80 {
		return fmt.Errorf("%w: handler job type must be 1..80 characters", domain.ErrValidation)
	}

	e.handlersMu.Lock()
	defer e.handlersMu.Unlock()
	if _, exists := e.handlers[jobType]; exists {
		return fmt.Errorf("%w: handler already registered for job_type %q", domain.ErrConflict, jobType)
	}
	e.handlers[jobType] = h
	return nil
}

// Enqueue inserts a new queued job row, publishes job.updated, and wakes idle workers.
func (e *Engine) Enqueue(ctx context.Context, req EnqueueRequest) (Job, error) {
	jobType := strings.TrimSpace(postgres.SanitizeNUL(req.JobType))
	if n := utf8.RuneCountInString(jobType); n < 1 || n > 80 {
		return Job{}, fmt.Errorf("%w: job_type must be 1..80 characters", domain.ErrValidation)
	}
	if req.Priority < math.MinInt16 || req.Priority > math.MaxInt16 {
		return Job{}, fmt.Errorf("%w: priority must fit in int16", domain.ErrValidation)
	}
	maxAttempts := req.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = defaultJobMaxAttempts
	}
	if maxAttempts < 1 {
		return Job{}, fmt.Errorf("%w: max_attempts must be >= 1", domain.ErrValidation)
	}

	payload, err := normalizeJSONPayload(req.Payload, "payload_json")
	if err != nil {
		return Job{}, err
	}

	var nextPollAt *time.Time
	if req.NextPollAt != nil {
		t := req.NextPollAt.UTC()
		nextPollAt = &t
	}

	now := e.now()
	id := uuid.New()
	job, err := scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO public.jobs (
			id, project_id, schedule_id, job_type, status, priority,
			payload_json, max_attempts, next_poll_at, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, 'queued', $5, $6::jsonb, $7, $8, $9, $9)
		RETURNING %s
	`, jobSelectCols),
		id, req.ProjectID, req.ScheduleID, jobType, int16(req.Priority),
		string(payload), maxAttempts, nextPollAt, now,
	))
	if err != nil {
		return Job{}, err
	}

	e.emit(EventJobUpdated, job)
	e.wake()
	return job, nil
}

// Cancel cancels a queued or sleeping job immediately, marks cancel_requested_at on a
// running or finalizing job for cooperative cancellation, and rejects terminal jobs with ErrConflict.
func (e *Engine) Cancel(ctx context.Context, jobID uuid.UUID) (Job, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("jobs: begin cancel tx: %w", err)
	}
	defer tx.Rollback(ctx)

	cur, err := scanJob(tx.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.jobs WHERE id = $1 FOR UPDATE",
		jobSelectCols,
	), jobID))
	if err != nil {
		return Job{}, err
	}

	if cur.Status.IsTerminal() {
		return Job{}, fmt.Errorf("%w: cannot cancel terminal job in status %q", domain.ErrConflict, cur.Status)
	}

	now := e.now()
	var updated Job
	var eventName string

	switch cur.Status {
	case StatusQueued, StatusSleeping:
		updated, err = scanJob(tx.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET status = 'cancelled',
			    cancel_requested_at = COALESCE(cancel_requested_at, $2),
			    next_poll_at = NULL,
			    finished_at = $2,
			    updated_at = $2
			WHERE id = $1
			RETURNING %s
		`, jobSelectCols), jobID, now))
		eventName = EventJobCompleted
	case StatusRunning, StatusFinalizing:
		updated, err = scanJob(tx.QueryRow(ctx, fmt.Sprintf(`
			UPDATE public.jobs
			SET cancel_requested_at = COALESCE(cancel_requested_at, $2),
			    updated_at = $2
			WHERE id = $1
			RETURNING %s
		`, jobSelectCols), jobID, now))
		eventName = EventJobUpdated
	default:
		return Job{}, fmt.Errorf("%w: cannot cancel job in status %q", domain.ErrConflict, cur.Status)
	}
	if err != nil {
		return Job{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("jobs: commit cancel tx: %w", err)
	}

	e.emit(eventName, updated)
	return updated, nil
}

// Retry clones a terminal failed or cancelled job as a fresh queued job.
// Non-terminal or completed/partial jobs are rejected with domain.ErrConflict.
func (e *Engine) Retry(ctx context.Context, jobID uuid.UUID) (Job, error) {
	orig, err := scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.jobs WHERE id = $1",
		jobSelectCols,
	), jobID))
	if err != nil {
		return Job{}, err
	}

	if orig.Status != StatusFailed && orig.Status != StatusCancelled {
		return Job{}, fmt.Errorf("%w: only failed or cancelled jobs can be retried (status=%q)", domain.ErrConflict, orig.Status)
	}

	return e.Enqueue(ctx, EnqueueRequest{
		ProjectID:   orig.ProjectID,
		ScheduleID:  orig.ScheduleID,
		JobType:     orig.JobType,
		Priority:    orig.Priority,
		Payload:     orig.PayloadJSON,
		MaxAttempts: orig.MaxAttempts,
	})
}

// TriggerSchedule immediately enqueues 1 job for scheduleID if no active job for that
// schedule is currently in flight; otherwise returns domain.ErrConflict.
func (e *Engine) TriggerSchedule(ctx context.Context, scheduleID uuid.UUID) (Job, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return Job{}, fmt.Errorf("jobs: begin trigger schedule tx: %w", err)
	}
	defer tx.Rollback(ctx)

	sched, err := scanSchedule(tx.QueryRow(ctx, fmt.Sprintf(
		"SELECT %s FROM public.schedules WHERE id = $1 FOR UPDATE",
		scheduleSelectCols,
	), scheduleID))
	if err != nil {
		return Job{}, err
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
		return Job{}, mapPGError(err)
	}
	if hasActive {
		return Job{}, fmt.Errorf("%w: schedule already has an active job in flight", domain.ErrConflict)
	}

	now := e.now()
	newJobID := uuid.New()
	job, err := scanJob(tx.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO public.jobs (
			id, project_id, schedule_id, job_type, status, priority,
			payload_json, max_attempts, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, 'queued', 0, $5::jsonb, $6, $7, $7)
		RETURNING %s
	`, jobSelectCols),
		newJobID, sched.ProjectID, sched.ID, sched.JobType,
		string(sched.PayloadJSON), defaultJobMaxAttempts, now,
	))
	if err != nil {
		return Job{}, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE public.schedules
		SET last_run_at = $2,
		    last_job_id = $3,
		    last_skip_reason = NULL,
		    updated_at = $2
		WHERE id = $1
	`, sched.ID, now, job.ID); err != nil {
		return Job{}, mapPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Job{}, fmt.Errorf("jobs: commit trigger schedule tx: %w", err)
	}

	e.emit(EventJobUpdated, job)
	e.wake()
	return job, nil
}

// Start launches background worker, stale-lease watchdog, and recurring scheduler loops.
func (e *Engine) Start(ctx context.Context) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()

	if e.started {
		return fmt.Errorf("%w: engine already started", domain.ErrConflict)
	}

	loopCtx, loopCancel := context.WithCancel(ctx)
	execRootCtx, execCancel := context.WithCancelCause(context.Background())
	stopAfter := context.AfterFunc(ctx, func() {
		execCancel(errShutdownRelease)
	})

	e.started = true
	e.stopping = false
	e.stopped = false
	e.loopCancel = loopCancel
	e.execCancel = execCancel
	e.stopAfterFunc = stopAfter

	for i := 0; i < e.cfg.Concurrency; i++ {
		e.wg.Add(1)
		go e.workerLoop(loopCtx, execRootCtx)
	}

	e.wg.Add(1)
	go e.watchdogLoop(loopCtx)

	e.wg.Add(1)
	go e.schedulerLoop(loopCtx)

	return nil
}

// Shutdown stops claiming new jobs, cancels active worker execution contexts with an
// orderly shutdown cause, waits up to GracefulReleaseLimit, and releases any leases still
// held by this Engine so restarts never wait for LeaseTTL expiry or lose retry budget.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.stateMu.Lock()
	if !e.started || e.stopped {
		e.stateMu.Unlock()
		return nil
	}
	if e.stopping {
		ch := e.shutdownDone
		e.stateMu.Unlock()
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.stopping = true
	shutdownDone := make(chan struct{})
	e.shutdownDone = shutdownDone
	loopCancel := e.loopCancel
	execCancel := e.execCancel
	stopAfter := e.stopAfterFunc
	e.stateMu.Unlock()

	defer close(shutdownDone)

	if stopAfter != nil {
		stopAfter()
	}
	if loopCancel != nil {
		loopCancel()
	}
	if execCancel != nil {
		execCancel(errShutdownRelease)
	}

	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(e.cfg.GracefulReleaseLimit)
	defer timer.Stop()

	var waitErr error
	select {
	case <-done:
	case <-timer.C:
		waitErr = fmt.Errorf("jobs: graceful shutdown wait timed out after %s", e.cfg.GracefulReleaseLimit)
	case <-ctx.Done():
		waitErr = ctx.Err()
	}

	releaseErr := e.releaseOwnedLeases()

	e.stateMu.Lock()
	e.stopped = true
	e.stateMu.Unlock()

	if releaseErr != nil {
		return releaseErr
	}
	return waitErr
}

// RunWatchdogOnce acquires the session advisory lock AdvisoryLockWatchdog on a pinned
// connection, reclaims stale leases (lease_expires_at < now), emits SSE events, and
// guarantees pg_advisory_unlock via context.WithoutCancel before returning the conn.
func (e *Engine) RunWatchdogOnce(ctx context.Context) (WatchdogReport, error) {
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		return WatchdogReport{}, fmt.Errorf("jobs: acquire watchdog conn: %w", err)
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, AdvisoryLockWatchdog).Scan(&locked); err != nil {
		return WatchdogReport{}, fmt.Errorf("jobs: try watchdog advisory lock: %w", err)
	}
	if !locked {
		return WatchdogReport{LockAcquired: false}, nil
	}
	defer releaseAdvisoryLock(ctx, conn, AdvisoryLockWatchdog)

	now := e.now()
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
	`, jobSelectCols), now)
	if err != nil {
		return WatchdogReport{LockAcquired: true}, mapPGError(err)
	}

	reclaimed := make([]Job, 0)
	for rows.Next() {
		j, scanErr := scanJob(rows)
		if scanErr != nil {
			rows.Close()
			return WatchdogReport{LockAcquired: true}, scanErr
		}
		reclaimed = append(reclaimed, j)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return WatchdogReport{LockAcquired: true}, mapPGError(rowsErr)
	}

	report := WatchdogReport{
		LockAcquired: true,
		Reclaimed:    len(reclaimed),
	}
	woke := false
	for _, j := range reclaimed {
		switch j.Status {
		case StatusQueued:
			report.Requeued++
			e.emit(EventJobUpdated, j)
			woke = true
		case StatusFailed:
			report.Failed++
			e.emit(EventJobCompleted, j)
		case StatusCancelled:
			report.Cancelled++
			e.emit(EventJobCompleted, j)
		default:
			e.emit(EventJobUpdated, j)
		}
	}
	if woke {
		e.wake()
	}

	return report, nil
}

// RunSchedulerTickOnce acquires AdvisoryLockScheduler on a pinned connection, processes
// all due enabled schedules with desktop sleep misfire coalescing and active-job fencing,
// and guarantees pg_advisory_unlock via context.WithoutCancel before returning the conn.
func (e *Engine) RunSchedulerTickOnce(ctx context.Context) (SchedulerTickReport, error) {
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		return SchedulerTickReport{}, fmt.Errorf("jobs: acquire scheduler conn: %w", err)
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, AdvisoryLockScheduler).Scan(&locked); err != nil {
		return SchedulerTickReport{}, fmt.Errorf("jobs: try scheduler advisory lock: %w", err)
	}
	if !locked {
		return SchedulerTickReport{LockAcquired: false}, nil
	}
	defer releaseAdvisoryLock(ctx, conn, AdvisoryLockScheduler)

	now := e.now()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: begin scheduler tick tx: %w", err)
	}
	// Roll back with a detached timeout context so a cancelled ctx cannot leave
	// the pinned connection in an aborted transaction before pg_advisory_unlock runs.
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), advisoryUnlockTimeout)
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
	`, scheduleSelectCols), now)
	if err != nil {
		return SchedulerTickReport{LockAcquired: true}, mapPGError(err)
	}

	due := make([]Schedule, 0)
	for rows.Next() {
		s, scanErr := scanSchedule(rows)
		if scanErr != nil {
			rows.Close()
			return SchedulerTickReport{LockAcquired: true}, scanErr
		}
		due = append(due, s)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return SchedulerTickReport{LockAcquired: true}, mapPGError(rowsErr)
	}

	report := SchedulerTickReport{
		LockAcquired: true,
		SchedulesDue: len(due),
	}
	enqueuedJobs := make([]Job, 0, len(due))

	for _, s := range due {
		nextFutureRun, calcErr := computeNextFutureRun(s, now)
		if calcErr != nil {
			return SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: schedule %s (%s): %w", s.ID, s.Name, calcErr)
		}

		// Misfire policy 'skip' drops runs older than MisfireGraceWindow.
		if s.MisfirePolicy == MisfirePolicySkip && now.Sub(s.NextRunAt) > e.cfg.MisfireGraceWindow {
			if _, err := tx.Exec(ctx, `
				UPDATE public.schedules
				SET next_run_at = $2,
				    last_skip_reason = 'misfire_skipped',
				    updated_at = $3
				WHERE id = $1
			`, s.ID, nextFutureRun.UTC(), now); err != nil {
				return SchedulerTickReport{LockAcquired: true}, mapPGError(err)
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
		`, s.ID).Scan(&hasActive); err != nil {
			return SchedulerTickReport{LockAcquired: true}, mapPGError(err)
		}

		if hasActive {
			if _, err := tx.Exec(ctx, `
				UPDATE public.schedules
				SET next_run_at = $2,
				    last_skip_reason = 'active_job_in_flight',
				    updated_at = $3
				WHERE id = $1
			`, s.ID, nextFutureRun.UTC(), now); err != nil {
				return SchedulerTickReport{LockAcquired: true}, mapPGError(err)
			}
			report.Skipped++
			continue
		}

		newJobID := uuid.New()
		newJob, err := scanJob(tx.QueryRow(ctx, fmt.Sprintf(`
			INSERT INTO public.jobs (
				id, project_id, schedule_id, job_type, status, priority,
				payload_json, max_attempts, created_at, updated_at
			)
			VALUES ($1, $2, $3, $4, 'queued', 0, $5::jsonb, $6, $7, $7)
			RETURNING %s
		`, jobSelectCols),
			newJobID, s.ProjectID, s.ID, s.JobType,
			string(s.PayloadJSON), defaultJobMaxAttempts, now,
		))
		if err != nil {
			return SchedulerTickReport{LockAcquired: true}, err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE public.schedules
			SET last_run_at = $2,
			    last_job_id = $3,
			    last_skip_reason = NULL,
			    next_run_at = $4,
			    updated_at = $2
			WHERE id = $1
		`, s.ID, now, newJob.ID, nextFutureRun.UTC()); err != nil {
			return SchedulerTickReport{LockAcquired: true}, mapPGError(err)
		}

		enqueuedJobs = append(enqueuedJobs, newJob)
		report.Enqueued++
	}

	if err := tx.Commit(ctx); err != nil {
		return SchedulerTickReport{LockAcquired: true}, fmt.Errorf("jobs: commit scheduler tick tx: %w", err)
	}

	for _, j := range enqueuedJobs {
		e.emit(EventJobUpdated, j)
	}
	if len(enqueuedJobs) > 0 {
		e.wake()
	}

	return report, nil
}

// DrainOnce synchronously claims and executes up to maxJobs due jobs matching registered
// handlers (or all due jobs when maxJobs <= 0) and returns the number executed.
func (e *Engine) DrainOnce(ctx context.Context, maxJobs int) (int, error) {
	executed := 0
	for maxJobs <= 0 || executed < maxJobs {
		if err := ctx.Err(); err != nil {
			return executed, err
		}

		job, claimed, err := e.claimNextJob(ctx)
		if err != nil {
			return executed, err
		}
		if !claimed {
			break
		}

		execRootCtx, execCancel := context.WithCancelCause(context.Background())
		stopAfter := context.AfterFunc(ctx, func() {
			execCancel(errShutdownRelease)
		})
		e.executeClaimedJob(execRootCtx, job)
		stopAfter()
		if errors.Is(context.Cause(execRootCtx), errShutdownRelease) {
			_ = e.releaseOwnedLeases()
			execCancel(nil)
			return executed, ctx.Err()
		}
		execCancel(nil)
		executed++
	}
	return executed, nil
}

func computeNextFutureRun(s Schedule, now time.Time) (time.Time, error) {
	switch s.ScheduleKind {
	case ScheduleKindInterval:
		if s.IntervalSeconds == nil || *s.IntervalSeconds < minIntervalSeconds {
			return time.Time{}, fmt.Errorf("%w: invalid interval_seconds", domain.ErrValidation)
		}
		interval := time.Duration(*s.IntervalSeconds) * time.Second
		elapsed := now.Sub(s.NextRunAt)
		if elapsed < 0 {
			elapsed = 0
		}
		missedSlots := (elapsed / interval) + 1
		return s.NextRunAt.Add(missedSlots * interval), nil

	case ScheduleKindCron:
		if s.CronExpr == nil {
			return time.Time{}, fmt.Errorf("%w: missing cron_expr", domain.ErrValidation)
		}
		return NextCronTime(*s.CronExpr, s.Timezone, now)

	default:
		return time.Time{}, fmt.Errorf("%w: unsupported schedule_kind %q", domain.ErrValidation, s.ScheduleKind)
	}
}

func (e *Engine) workerLoop(loopCtx, execRootCtx context.Context) {
	defer e.wg.Done()

	timer := time.NewTimer(e.cfg.PollInterval)
	defer timer.Stop()

	for {
		if loopCtx.Err() != nil {
			return
		}

		job, claimed, err := e.claimNextJob(loopCtx)
		if err == nil && claimed {
			if execRootCtx.Err() != nil {
				// Shutdown raced right after claim; Shutdown's cleanup query releases our lease.
				return
			}
			e.executeClaimedJob(execRootCtx, job)
			continue
		}
		if loopCtx.Err() != nil {
			return
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(e.cfg.PollInterval)

		select {
		case <-loopCtx.Done():
			return
		case <-e.wakeCh:
		case <-timer.C:
		}
	}
}

func (e *Engine) watchdogLoop(loopCtx context.Context) {
	defer e.wg.Done()

	ticker := time.NewTicker(e.cfg.WatchdogInterval)
	defer ticker.Stop()

	for {
		select {
		case <-loopCtx.Done():
			return
		case <-ticker.C:
			if loopCtx.Err() != nil {
				return
			}
			_, _ = e.RunWatchdogOnce(loopCtx)
		}
	}
}

func (e *Engine) schedulerLoop(loopCtx context.Context) {
	defer e.wg.Done()

	ticker := time.NewTicker(e.cfg.ScheduleTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-loopCtx.Done():
			return
		case <-ticker.C:
			if loopCtx.Err() != nil {
				return
			}
			_, _ = e.RunSchedulerTickOnce(loopCtx)
		}
	}
}

func (e *Engine) registeredTypes() []string {
	e.handlersMu.RLock()
	defer e.handlersMu.RUnlock()
	if len(e.handlers) == 0 {
		return nil
	}
	types := make([]string, 0, len(e.handlers))
	for t := range e.handlers {
		types = append(types, t)
	}
	return types
}

func (e *Engine) lookupHandler(jobType string) Handler {
	e.handlersMu.RLock()
	defer e.handlersMu.RUnlock()
	return e.handlers[jobType]
}

func (e *Engine) claimNextJob(ctx context.Context) (Job, bool, error) {
	types := e.registeredTypes()
	if len(types) == 0 {
		return Job{}, false, nil
	}

	now := e.now()
	leaseExpiresAt := now.Add(e.cfg.LeaseTTL)

	job, err := scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
	`, qualifiedJobSelectCols("j")), e.cfg.LeaseOwner, leaseExpiresAt, types, now))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}

	e.emit(EventJobUpdated, job)
	return job, true, nil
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

func (e *Engine) executeClaimedJob(execRootCtx context.Context, job Job) {
	handler := e.lookupHandler(job.JobType)
	if handler == nil {
		e.persistFailure(job, NonRetryable(fmt.Errorf("%w: no handler registered for %q", domain.ErrValidation, job.JobType)))
		return
	}

	jobCtx, jobCancel := context.WithCancelCause(execRootCtx)
	defer jobCancel(nil)

	leaseDeadline := e.now().Add(e.cfg.LeaseTTL)
	if job.LeaseExpiresAt != nil {
		leaseDeadline = job.LeaseExpiresAt.UTC()
	}

	hbStop := make(chan struct{})
	hbDone := make(chan struct{})
	go e.heartbeatLoop(jobCtx, jobCancel, job.ID, leaseDeadline, hbStop, hbDone)

	exec := newExecution(e.pool, job, e.cfg.LeaseOwner, e.broker, e.now)
	outcome, runErr := invokeHandlerSafely(jobCtx, handler, exec)

	close(hbStop)
	<-hbDone

	cause := context.Cause(jobCtx)
	if errors.Is(cause, errLeaseLost) {
		return
	}
	if errors.Is(runErr, domain.ErrPaidStepUncertain) || errors.Is(runErr, domain.ErrStepRetriesExhausted) {
		e.persistFailure(job, runErr)
		return
	}
	if errors.Is(cause, errShutdownRelease) && runErr != nil {
		// Leave the lease owned by e.cfg.LeaseOwner so Shutdown's final cleanup SQL
		// releases it immediately with GREATEST(attempt_count - 1, 0) (or cancels if requested).
		return
	}
	if errors.Is(cause, errJobCancelled) {
		e.persistCancelled(job.ID)
		return
	}

	if runErr != nil {
		e.persistFailure(job, runErr)
		return
	}

	switch outcome.Status {
	case StatusCompleted, StatusPartial:
		e.persistTerminalSuccess(job, outcome)
	case StatusSleeping:
		if outcome.NextPollAt == nil {
			e.persistFailure(job, NonRetryable(fmt.Errorf("%w: sleeping outcome requires NextPollAt", domain.ErrValidation)))
			return
		}
		e.persistSleeping(job, outcome.NextPollAt.UTC())
	default:
		e.persistFailure(job, NonRetryable(fmt.Errorf("%w: unsupported handler outcome status %q", domain.ErrValidation, outcome.Status)))
	}
}

func invokeHandlerSafely(ctx context.Context, h Handler, exec *Execution) (outcome Outcome, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = NonRetryable(fmt.Errorf("job handler panic: %v", r))
		}
	}()
	return h.Execute(ctx, exec)
}

func (e *Engine) heartbeatLoop(
	jobCtx context.Context,
	jobCancel context.CancelCauseFunc,
	jobID uuid.UUID,
	leaseDeadline time.Time,
	stop <-chan struct{},
	done chan<- struct{},
) {
	defer close(done)

	if leaseDeadline.IsZero() {
		leaseDeadline = e.now().Add(e.cfg.LeaseTTL)
	}

	ticker := time.NewTicker(e.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-jobCtx.Done():
			return
		case <-ticker.C:
			hbCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
			now := e.now()
			leaseUntil := now.Add(e.cfg.LeaseTTL)
			var cancelRequestedAt *time.Time
			err := e.pool.QueryRow(hbCtx, `
				UPDATE public.jobs
				SET lease_expires_at = $3,
				    updated_at = $4
				WHERE id = $1
				  AND lease_owner = $2
				  AND status IN ('running', 'finalizing')
				RETURNING cancel_requested_at
			`, jobID, e.cfg.LeaseOwner, leaseUntil, now).Scan(&cancelRequestedAt)
			cancel()

			if errors.Is(err, pgx.ErrNoRows) {
				jobCancel(errLeaseLost)
				return
			}
			if err != nil {
				if !e.now().Before(leaseDeadline) {
					jobCancel(errLeaseLost)
					return
				}
				continue
			}
			leaseDeadline = leaseUntil
			if cancelRequestedAt != nil {
				jobCancel(errJobCancelled)
				return
			}
		}
	}
}

func (e *Engine) persistTerminalSuccess(job Job, outcome Outcome) {
	summary, err := normalizeOptionalJSON(outcome.Summary, "result_summary_json")
	if err != nil {
		e.persistFailure(job, NonRetryable(err))
		return
	}
	var summaryArg *string
	if summary != nil {
		s := string(summary)
		summaryArg = &s
	}

	ctx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()

	now := e.now()
	updated, err := scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
	`, jobSelectCols), string(outcome.Status), summaryArg, now, job.ID, e.cfg.LeaseOwner))
	if err != nil {
		return
	}

	e.emit(EventJobCompleted, updated)
}

func (e *Engine) persistSleeping(job Job, nextPollAt time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()

	now := e.now()
	updated, err := scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
	`, jobSelectCols), nextPollAt, now, job.ID, e.cfg.LeaseOwner))
	if err != nil {
		return
	}

	if updated.Status == StatusCancelled {
		e.emit(EventJobCompleted, updated)
	} else {
		e.emit(EventJobUpdated, updated)
	}
}

func (e *Engine) persistCancelled(jobID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()

	now := e.now()
	updated, err := scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
	`, jobSelectCols), now, jobID, e.cfg.LeaseOwner))
	if err != nil {
		return
	}

	e.emit(EventJobCompleted, updated)
}

func (e *Engine) persistFailure(job Job, runErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()

	now := e.now()
	_, errCode := domain.ErrorStatusAndCode(runErr)
	errMsg := postgres.SanitizeNUL(runErr.Error())
	preserveFailure := errors.Is(runErr, domain.ErrPaidStepUncertain) || errors.Is(runErr, domain.ErrStepRetriesExhausted)
	retryable := isRetryableError(runErr)

	var updated Job
	var err error

	if preserveFailure {
		updated, err = scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
		`, jobSelectCols), errCode, errMsg, now, job.ID, e.cfg.LeaseOwner))
	} else if retryable && job.AttemptCount < job.MaxAttempts {
		backoff := retryBackoff(job.AttemptCount)
		nextPollAt := now.Add(backoff)
		updated, err = scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
		`, jobSelectCols), errCode, errMsg, nextPollAt, now, job.ID, e.cfg.LeaseOwner))
	} else {
		updated, err = scanJob(e.pool.QueryRow(ctx, fmt.Sprintf(`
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
		`, jobSelectCols), errCode, errMsg, now, job.ID, e.cfg.LeaseOwner))
	}
	if err != nil {
		return
	}

	if updated.Status.IsTerminal() {
		e.emit(EventJobCompleted, updated)
	} else {
		e.emit(EventJobUpdated, updated)
	}
}

func retryBackoff(attemptCount int) time.Duration {
	shift := attemptCount - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 7 {
		return maxRetryBackoff
	}
	d := baseRetryBackoff * time.Duration(1<<uint(shift))
	if d > maxRetryBackoff {
		return maxRetryBackoff
	}
	return d
}

func (e *Engine) releaseOwnedLeases() error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownCleanupTimeout)
	defer cancel()

	now := e.now()
	rows, err := e.pool.Query(ctx, fmt.Sprintf(`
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
	`, jobSelectCols), e.cfg.LeaseOwner, now)
	if err != nil {
		return mapPGError(err)
	}

	released := make([]Job, 0)
	for rows.Next() {
		j, scanErr := scanJob(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		released = append(released, j)
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return mapPGError(rowsErr)
	}

	for _, j := range released {
		if j.Status.IsTerminal() {
			e.emit(EventJobCompleted, j)
		} else {
			e.emit(EventJobUpdated, j)
		}
	}
	return nil
}

func (e *Engine) now() time.Time {
	return e.cfg.Clock().UTC()
}

func (e *Engine) emit(event string, job Job) {
	if e.broker == nil {
		return
	}
	e.broker.Publish(event, jobEventPayload(job))
}

// Wake signals idle workers to immediately check public.jobs for queued work,
// such as after inserting a job row inside an external repository transaction.
func (e *Engine) Wake() {
	if e != nil {
		e.wake()
	}
}

func (e *Engine) wake() {
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

// releaseAdvisoryLock releases a session-level PostgreSQL advisory lock on conn
// using a detached timeout context. If unlocking fails or returns false, the
// underlying connection is closed before pgxpool.Conn.Release so a locked session
// is discarded rather than returned to the pool.
func releaseAdvisoryLock(ctx context.Context, conn *pgxpool.Conn, lockKey int64) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), advisoryUnlockTimeout)
	defer cancel()

	var unlocked bool
	unlockErr := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockKey).Scan(&unlocked)
	if unlockErr != nil || !unlocked {
		_ = conn.Conn().Close(unlockCtx)
	}
}
