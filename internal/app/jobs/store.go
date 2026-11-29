package jobs

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// StepBeginDecision is returned by Store.BeginIdempotentStep to tell Execution
// whether an idempotent step was replayed from a completed ledger row or must execute.
type StepBeginDecision struct {
	Replayed bool
	Output   json.RawMessage
	StepID   uuid.UUID
	Attempts int
}

// FailurePersistInput carries failure persistence fields for Store.PersistFailure.
type FailurePersistInput struct {
	JobID           uuid.UUID
	LeaseOwner      string
	ErrCode         string
	ErrMessage      string
	PreserveFailure bool
	Retryable       bool
	NextPollAt      *time.Time
	Now             time.Time
}

// Store is the database persistence port for durable jobs, idempotent step ledgers,
// recurring schedules, stale-lease recovery, and maintenance pruning.
type Store interface {
	ListJobs(ctx context.Context, filter ListJobsFilter, limit int) ([]Job, int, error)
	GetJob(ctx context.Context, jobID uuid.UUID) (Job, error)
	GetJobWithSteps(ctx context.Context, jobID uuid.UUID) (Job, []JobStep, error)
	ListSchedules(ctx context.Context, filter ListSchedulesFilter) ([]Schedule, error)
	GetSchedule(ctx context.Context, id uuid.UUID) (Schedule, error)
	CreateSchedule(ctx context.Context, s Schedule) (Schedule, error)
	UpdateSchedule(ctx context.Context, id uuid.UUID, mutate func(cur Schedule) (Schedule, error)) (Schedule, error)
	DeleteSchedule(ctx context.Context, id uuid.UUID) error
	EnqueueJob(ctx context.Context, j Job) (Job, error)
	CancelJob(ctx context.Context, jobID uuid.UUID, now time.Time) (updated Job, completedEvent bool, err error)
	TriggerSchedule(ctx context.Context, scheduleID uuid.UUID, now time.Time, defaultMaxAttempts int) (Job, error)
	ClaimNextJob(ctx context.Context, leaseOwner string, jobTypes []string, now, leaseExpiresAt time.Time) (Job, bool, error)
	HeartbeatJob(ctx context.Context, jobID uuid.UUID, leaseOwner string, leaseUntil, now time.Time) (cancelRequestedAt *time.Time, owned bool, err error)
	PersistTerminalSuccess(ctx context.Context, jobID uuid.UUID, leaseOwner string, status Status, summary *string, now time.Time) (Job, bool, error)
	PersistSleeping(ctx context.Context, jobID uuid.UUID, leaseOwner string, nextPollAt, now time.Time) (Job, bool, error)
	PersistCancelled(ctx context.Context, jobID uuid.UUID, leaseOwner string, now time.Time) (Job, bool, error)
	PersistFailure(ctx context.Context, in FailurePersistInput) (Job, bool, error)
	ReleaseOwnedLeases(ctx context.Context, leaseOwner string, now time.Time) ([]Job, error)
	ReconcileStaleLeases(ctx context.Context, now time.Time) (reclaimed []Job, lockAcquired bool, err error)
	RunSchedulerTick(ctx context.Context, now time.Time, graceWindow time.Duration, defaultMaxAttempts int, nextRun func(Schedule, time.Time) (time.Time, error)) (enqueued []Job, report SchedulerTickReport, err error)
	BeginIdempotentStep(ctx context.Context, jobID uuid.UUID, stepKey string, kind StepKind, maxRetries int, now time.Time) (StepBeginDecision, error)
	CompleteIdempotentStep(ctx context.Context, stepID uuid.UUID, output *string, finishedAt time.Time) error
	FailIdempotentStep(ctx context.Context, stepID uuid.UUID, errMsg string, finishedAt time.Time) error
	SaveCheckpoint(ctx context.Context, jobID uuid.UUID, leaseOwner string, checkpointJSON string, now time.Time) error
	PublishProgress(ctx context.Context, jobID uuid.UUID, leaseOwner string, progressJSON string, now time.Time) error
	EnterFinalizing(ctx context.Context, jobID uuid.UUID, leaseOwner string, now time.Time) error
	IsCancelRequested(ctx context.Context, jobID uuid.UUID) (bool, error)
	PruneExpiredRecords(ctx context.Context, researchCutoffDate string, claimsCutoff time.Time) (researchPruned int, claimsPruned int, err error)
}
