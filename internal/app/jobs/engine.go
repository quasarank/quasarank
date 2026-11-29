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

	"github.com/quasarank/quasarank/internal/domain"
)

var (
	errShutdownRelease = errors.New("jobs: engine shutting down; releasing lease")
	errLeaseLost       = errors.New("jobs: worker lease lost")
	errJobCancelled    = errors.New("jobs: cancellation requested")
)

// Engine runs durable background jobs, lease heartbeats, locked stale lease
// recovery, and misfire-coalescing schedule ticks backed by a Store.
type Engine struct {
	store  Store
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
func NewEngine(store Store, broker EventPublisher, cfg EngineConfig) *Engine {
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
	cfg.LeaseOwner = strings.TrimSpace(domain.SanitizeNUL(cfg.LeaseOwner))
	if cfg.LeaseOwner == "" {
		cfg.LeaseOwner = fmt.Sprintf("lab-%d-%s", os.Getpid(), uuid.NewString()[:8])
	}

	return &Engine{
		store:    store,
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
	jobType := strings.TrimSpace(domain.SanitizeNUL(h.Type()))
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
	jobType := strings.TrimSpace(domain.SanitizeNUL(req.JobType))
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
	job, err := e.store.EnqueueJob(ctx, Job{
		ID:          uuid.New(),
		ProjectID:   req.ProjectID,
		ScheduleID:  req.ScheduleID,
		JobType:     jobType,
		Status:      StatusQueued,
		Priority:    req.Priority,
		PayloadJSON: payload,
		MaxAttempts: maxAttempts,
		NextPollAt:  nextPollAt,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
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
	updated, completedEvent, err := e.store.CancelJob(ctx, jobID, e.now())
	if err != nil {
		return Job{}, err
	}

	if completedEvent {
		e.emit(EventJobCompleted, updated)
	} else {
		e.emit(EventJobUpdated, updated)
	}
	return updated, nil
}

// Retry clones a terminal failed or cancelled job as a fresh queued job.
// Non-terminal or completed/partial jobs are rejected with domain.ErrConflict.
func (e *Engine) Retry(ctx context.Context, jobID uuid.UUID) (Job, error) {
	orig, err := e.store.GetJob(ctx, jobID)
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
	job, err := e.store.TriggerSchedule(ctx, scheduleID, e.now(), defaultJobMaxAttempts)
	if err != nil {
		return Job{}, err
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

// RunWatchdogOnce acquires the store's watchdog coordination lock, reclaims stale leases
// (lease_expires_at < now), emits SSE events, and wakes workers if any job was requeued.
func (e *Engine) RunWatchdogOnce(ctx context.Context) (WatchdogReport, error) {
	reclaimed, lockAcquired, err := e.store.ReconcileStaleLeases(ctx, e.now())
	if err != nil {
		return WatchdogReport{LockAcquired: lockAcquired}, err
	}
	if !lockAcquired {
		return WatchdogReport{LockAcquired: false}, nil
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

// RunSchedulerTickOnce acquires the store's scheduler coordination lock, processes
// all due enabled schedules with desktop sleep misfire coalescing and active-job fencing,
// emits job.updated events, and wakes idle workers.
func (e *Engine) RunSchedulerTickOnce(ctx context.Context) (SchedulerTickReport, error) {
	enqueuedJobs, report, err := e.store.RunSchedulerTick(
		ctx,
		e.now(),
		e.cfg.MisfireGraceWindow,
		defaultJobMaxAttempts,
		computeNextFutureRun,
	)
	if err != nil {
		return report, err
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

	job, claimed, err := e.store.ClaimNextJob(ctx, e.cfg.LeaseOwner, types, now, leaseExpiresAt)
	if err != nil || !claimed {
		return Job{}, false, err
	}

	e.emit(EventJobUpdated, job)
	return job, true, nil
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

	exec := newExecution(e.store, job, e.cfg.LeaseOwner, e.broker, e.now)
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
		// Leave the lease owned by e.cfg.LeaseOwner so Shutdown's final cleanup query
		// releases it immediately with decremented attempt_count (or cancels if requested).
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
			cancelRequestedAt, owned, err := e.store.HeartbeatJob(hbCtx, jobID, e.cfg.LeaseOwner, leaseUntil, now)
			cancel()

			if err == nil && !owned {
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

	updated, ok, err := e.store.PersistTerminalSuccess(ctx, job.ID, e.cfg.LeaseOwner, outcome.Status, summaryArg, e.now())
	if err != nil || !ok {
		return
	}

	e.emit(EventJobCompleted, updated)
}

func (e *Engine) persistSleeping(job Job, nextPollAt time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()

	updated, ok, err := e.store.PersistSleeping(ctx, job.ID, e.cfg.LeaseOwner, nextPollAt, e.now())
	if err != nil || !ok {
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

	updated, ok, err := e.store.PersistCancelled(ctx, jobID, e.cfg.LeaseOwner, e.now())
	if err != nil || !ok {
		return
	}

	e.emit(EventJobCompleted, updated)
}

func (e *Engine) persistFailure(job Job, runErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()

	now := e.now()
	_, errCode := domain.ErrorStatusAndCode(runErr)
	errMsg := domain.SanitizeNUL(runErr.Error())
	preserveFailure := errors.Is(runErr, domain.ErrPaidStepUncertain) || errors.Is(runErr, domain.ErrStepRetriesExhausted)
	retryable := isRetryableError(runErr) && job.AttemptCount < job.MaxAttempts

	var nextPollAt *time.Time
	if !preserveFailure && retryable {
		t := now.Add(retryBackoff(job.AttemptCount))
		nextPollAt = &t
	}

	updated, ok, err := e.store.PersistFailure(ctx, FailurePersistInput{
		JobID:           job.ID,
		LeaseOwner:      e.cfg.LeaseOwner,
		ErrCode:         errCode,
		ErrMessage:      errMsg,
		PreserveFailure: preserveFailure,
		Retryable:       retryable,
		NextPollAt:      nextPollAt,
		Now:             now,
	})
	if err != nil || !ok {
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

	released, err := e.store.ReleaseOwnedLeases(ctx, e.cfg.LeaseOwner, e.now())
	if err != nil {
		return err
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

// Wake signals idle workers to immediately check the job queue for queued work,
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
