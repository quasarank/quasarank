package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	DefaultWorkerConcurrency    = 4
	DefaultLeaseTTL             = 60 * time.Second
	DefaultHeartbeatInterval    = 15 * time.Second
	DefaultWorkerPollInterval   = 1 * time.Second
	DefaultWatchdogInterval     = 60 * time.Second
	DefaultScheduleTickInterval = 60 * time.Second
	DefaultGracefulReleaseLimit = 8 * time.Second
	DefaultMisfireGraceWindow   = 5 * time.Minute

	// Deterministic 64-bit PostgreSQL session advisory lock identifiers (ASCII "OSEO" prefix).
	AdvisoryLockWatchdog  int64 = 0x4F53454F00000001 // 5716001386320166913
	AdvisoryLockScheduler int64 = 0x4F53454F00000002 // 5716001386320166914

	JobTypeMaintenancePrune = "maintenance_prune"

	// Canonical SSE named event types published to EventPublisher.
	EventJobUpdated   = "job.updated"
	EventJobProgress  = "job.progress"
	EventJobCompleted = "job.completed"

	// Canonical schedule kinds and misfire policies.
	ScheduleKindCron         = "cron"
	ScheduleKindInterval     = "interval"
	MisfirePolicyCoalesceOne = "coalesce_one"
	MisfirePolicySkip        = "skip"

	// Canonical job_steps statuses.
	StepStatusRunning   = "running"
	StepStatusCompleted = "completed"
	StepStatusFailed    = "failed"
	StepStatusSkipped   = "skipped"

	defaultJobMaxAttempts  = 3
	defaultListJobsLimit   = 50
	maxListJobsLimit       = 200
	minIntervalSeconds     = 60
	maxRetryBackoff        = 15 * time.Minute
	baseRetryBackoff       = 10 * time.Second
	detachedPersistTimeout = 5 * time.Second
	shutdownCleanupTimeout = 2 * time.Second
	advisoryUnlockTimeout  = 3 * time.Second
)

// Status represents a state in the durable public.jobs state machine.
type Status string

const (
	StatusQueued     Status = "queued"
	StatusRunning    Status = "running"
	StatusSleeping   Status = "sleeping"
	StatusFinalizing Status = "finalizing"
	StatusCompleted  Status = "completed"
	StatusPartial    Status = "partial"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
)

// IsValid reports whether s is a canonical job status.
func (s Status) IsValid() bool {
	switch s {
	case StatusQueued, StatusRunning, StatusSleeping, StatusFinalizing,
		StatusCompleted, StatusPartial, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal job state.
func (s Status) IsTerminal() bool {
	switch s {
	case StatusCompleted, StatusPartial, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

// IsActive reports whether s is a non-terminal active job state.
func (s Status) IsActive() bool {
	switch s {
	case StatusQueued, StatusRunning, StatusSleeping, StatusFinalizing:
		return true
	default:
		return false
	}
}

// StepKind classifies an idempotent step recorded in public.job_steps.
type StepKind string

const (
	StepKindGeneral        StepKind = "general"
	StepKindPaidSubmission StepKind = "paid_submission" // Forces MaxRetries = 0
	StepKindPoll           StepKind = "poll"
	StepKindFinalize       StepKind = "finalize"
)

// IsValid reports whether k is a canonical job step kind.
func (k StepKind) IsValid() bool {
	switch k {
	case StepKindGeneral, StepKindPaidSubmission, StepKindPoll, StepKindFinalize:
		return true
	default:
		return false
	}
}

// Job represents one durable async job row in public.jobs.
type Job struct {
	ID                uuid.UUID       `json:"id"`
	ProjectID         *uuid.UUID      `json:"project_id"`
	ScheduleID        *uuid.UUID      `json:"schedule_id"`
	JobType           string          `json:"job_type"`
	Status            Status          `json:"status"`
	Priority          int             `json:"priority"`
	PayloadJSON       json.RawMessage `json:"payload_json"`
	CheckpointJSON    json.RawMessage `json:"checkpoint_json"`
	ProgressJSON      json.RawMessage `json:"progress_json"`
	ResultSummaryJSON json.RawMessage `json:"result_summary_json"`
	ErrorCode         *string         `json:"error_code"`
	ErrorMessage      *string         `json:"error_message"`
	LeaseOwner        *string         `json:"lease_owner"`
	LeaseExpiresAt    *time.Time      `json:"lease_expires_at"`
	NextPollAt        *time.Time      `json:"next_poll_at"`
	AttemptCount      int             `json:"attempt_count"`
	MaxAttempts       int             `json:"max_attempts"`
	CancelRequestedAt *time.Time      `json:"cancel_requested_at"`
	StartedAt         *time.Time      `json:"started_at"`
	FinishedAt        *time.Time      `json:"finished_at"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

// JobStep represents one idempotent step ledger row in public.job_steps.
type JobStep struct {
	ID           uuid.UUID       `json:"id"`
	JobID        uuid.UUID       `json:"job_id"`
	StepKey      string          `json:"step_key"`
	StepKind     StepKind        `json:"step_kind"`
	Status       string          `json:"status"`
	Attempts     int             `json:"attempts"`
	MaxRetries   int             `json:"max_retries"`
	OutputJSON   json.RawMessage `json:"output_json"`
	ErrorMessage *string         `json:"error_message"`
	StartedAt    time.Time       `json:"started_at"`
	FinishedAt   *time.Time      `json:"finished_at"`
}

// Schedule represents one recurring schedule definition in public.schedules.
type Schedule struct {
	ID              uuid.UUID       `json:"id"`
	ProjectID       *uuid.UUID      `json:"project_id"`
	Name            string          `json:"name"`
	JobType         string          `json:"job_type"`
	PayloadJSON     json.RawMessage `json:"payload_json"`
	ScheduleKind    string          `json:"schedule_kind"`
	CronExpr        *string         `json:"cron_expr"`
	IntervalSeconds *int            `json:"interval_seconds"`
	Timezone        string          `json:"timezone"`
	Enabled         bool            `json:"enabled"`
	MisfirePolicy   string          `json:"misfire_policy"`
	NextRunAt       time.Time       `json:"next_run_at"`
	LastRunAt       *time.Time      `json:"last_run_at"`
	LastJobID       *uuid.UUID      `json:"last_job_id"`
	LastSkipReason  *string         `json:"last_skip_reason"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// Outcome is returned by a job Handler on non-error exit.
type Outcome struct {
	Status     Status          // StatusCompleted | StatusPartial | StatusSleeping
	NextPollAt *time.Time      // Required when Status == StatusSleeping
	Summary    json.RawMessage // Persisted to jobs.result_summary_json on terminal outcome
}

// StepOptions configures one idempotent step in RecordIdempotentStep.
type StepOptions struct {
	Key        string   // Unique within job_id (1..200 chars)
	Kind       StepKind // Defaults to StepKindGeneral
	MaxRetries int      // Forced to 0 when Kind == StepKindPaidSubmission (rejected if > 0)
}

// StepResult carries the output and replay status of RecordIdempotentStep.
type StepResult struct {
	Output   json.RawMessage
	Replayed bool // True when returned from previously completed job_steps row
	Attempts int
}

// ProgressUpdate describes structured live progress written to jobs.progress_json
// and fanned out over SSE as job.progress.
type ProgressUpdate struct {
	Phase     string         `json:"phase"`
	Completed int            `json:"completed"`
	Total     int            `json:"total"`
	Message   string         `json:"message,omitempty"`
	Extra     map[string]any `json:"extra,omitempty"`
}

// JobEventPayload is the canonical SSE data envelope for job.updated, job.progress,
// and job.completed events.
type JobEventPayload struct {
	JobID     uuid.UUID       `json:"job_id"`
	ProjectID *uuid.UUID      `json:"project_id"`
	JobType   string          `json:"job_type"`
	Status    Status          `json:"status"`
	Progress  json.RawMessage `json:"progress"`
	ErrorCode *string         `json:"error_code"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// EventPublisher decouples internal/app/jobs from internal/transport/http.
// *httpserver.EventBroker implements this interface directly.
type EventPublisher interface {
	Publish(event string, payload any)
}

// Handler executes a specific job_type inside the Engine worker pool.
type Handler interface {
	Type() string
	Execute(ctx context.Context, exec *Execution) (Outcome, error)
}

// EngineConfig controls worker concurrency, lease intervals, and injectable clocks.
type EngineConfig struct {
	Clock                func() time.Time
	Concurrency          int
	LeaseTTL             time.Duration
	HeartbeatInterval    time.Duration
	PollInterval         time.Duration
	WatchdogInterval     time.Duration
	ScheduleTickInterval time.Duration
	GracefulReleaseLimit time.Duration
	MisfireGraceWindow   time.Duration
	LeaseOwner           string
}

// EnqueueRequest carries parameters to enqueue a durable job.
type EnqueueRequest struct {
	ProjectID   *uuid.UUID      `json:"project_id,omitempty"`
	ScheduleID  *uuid.UUID      `json:"schedule_id,omitempty"`
	JobType     string          `json:"job_type"`
	Priority    int             `json:"priority,omitempty"`
	Payload     json.RawMessage `json:"payload_json,omitempty"`
	MaxAttempts int             `json:"max_attempts,omitempty"`
	NextPollAt  *time.Time      `json:"next_poll_at,omitempty"`
}

// WatchdogReport summarizes one advisory-locked stale lease recovery sweep.
type WatchdogReport struct {
	LockAcquired bool `json:"lock_acquired"`
	Reclaimed    int  `json:"reclaimed"`
	Requeued     int  `json:"requeued"`
	Failed       int  `json:"failed"`
	Cancelled    int  `json:"cancelled"`
}

// SchedulerTickReport summarizes one advisory-locked recurring schedule tick.
type SchedulerTickReport struct {
	LockAcquired bool `json:"lock_acquired"`
	SchedulesDue int  `json:"schedules_due"`
	Enqueued     int  `json:"enqueued"`
	Skipped      int  `json:"skipped"`
}

// ListJobsFilter filters public.jobs queries.
type ListJobsFilter struct {
	ProjectID *uuid.UUID
	JobType   string
	Status    Status
	Limit     int
	Offset    int
}

// ListSchedulesFilter filters public.schedules queries.
type ListSchedulesFilter struct {
	ProjectID *uuid.UUID
	Enabled   *bool
}

// CreateScheduleInput carries caller-supplied attributes for creating a schedule.
type CreateScheduleInput struct {
	ProjectID       *uuid.UUID      `json:"project_id,omitempty"`
	Name            string          `json:"name"`
	JobType         string          `json:"job_type"`
	PayloadJSON     json.RawMessage `json:"payload_json,omitempty"`
	ScheduleKind    string          `json:"schedule_kind"`
	CronExpr        *string         `json:"cron_expr,omitempty"`
	IntervalSeconds *int            `json:"interval_seconds,omitempty"`
	Timezone        string          `json:"timezone,omitempty"`
	Enabled         *bool           `json:"enabled,omitempty"`
	MisfirePolicy   string          `json:"misfire_policy,omitempty"`
	NextRunAt       *time.Time      `json:"next_run_at,omitempty"`
}

// UpdateScheduleInput carries partial updates applied to an existing schedule.
type UpdateScheduleInput struct {
	Name            *string          `json:"name,omitempty"`
	PayloadJSON     *json.RawMessage `json:"payload_json,omitempty"`
	ScheduleKind    *string          `json:"schedule_kind,omitempty"`
	CronExpr        *string          `json:"cron_expr,omitempty"`
	IntervalSeconds *int             `json:"interval_seconds,omitempty"`
	Timezone        *string          `json:"timezone,omitempty"`
	Enabled         *bool            `json:"enabled,omitempty"`
	MisfirePolicy   *string          `json:"misfire_policy,omitempty"`
	NextRunAt       *time.Time       `json:"next_run_at,omitempty"`
}

// MaintenancePruneSummary is persisted to jobs.result_summary_json by maintenance_prune.
type MaintenancePruneSummary struct {
	CacheFilesRemoved  int `json:"cache_files_removed"`
	ResearchLogsPruned int `json:"research_logs_pruned"`
	ClaimsPruned       int `json:"claims_pruned"`
}

type retryClassError struct {
	err       error
	retryable bool
}

func (e *retryClassError) Error() string { return e.err.Error() }
func (e *retryClassError) Unwrap() error { return e.err }

// Retryable marks err as retryable up to jobs.max_attempts.
func Retryable(err error) error {
	if err == nil {
		return nil
	}
	return &retryClassError{err: err, retryable: true}
}

// NonRetryable marks err as a terminal failure that must not be retried.
func NonRetryable(err error) error {
	if err == nil {
		return nil
	}
	return &retryClassError{err: err, retryable: false}
}

// isRetryableError classifies handler errors. Paid-step safety sentinels are
// always fail-closed non-retryable even if wrapped.
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, domain.ErrPaidStepUncertain) || errors.Is(err, domain.ErrStepRetriesExhausted) {
		return false
	}
	var rce *retryClassError
	if errors.As(err, &rce) {
		return rce.retryable
	}
	switch {
	case errors.Is(err, domain.ErrValidation),
		errors.Is(err, domain.ErrBlockedTarget),
		errors.Is(err, domain.ErrNotFound):
		return false
	default:
		return true
	}
}

func jobEventPayload(j Job) JobEventPayload {
	progress := cloneRawJSON(j.ProgressJSON)
	if len(bytes.TrimSpace(progress)) == 0 {
		progress = json.RawMessage(`{}`)
	}
	return JobEventPayload{
		JobID:     j.ID,
		ProjectID: j.ProjectID,
		JobType:   j.JobType,
		Status:    j.Status,
		Progress:  progress,
		ErrorCode: j.ErrorCode,
		UpdatedAt: j.UpdatedAt.UTC(),
	}
}

func cloneRawJSON(src json.RawMessage) json.RawMessage {
	if src == nil {
		return nil
	}
	out := make(json.RawMessage, len(src))
	copy(out, src)
	return out
}

func normalizeJSONPayload(raw json.RawMessage, fieldName string) (json.RawMessage, error) {
	cleaned := bytes.TrimSpace(postgres.SanitizeNULJSON(raw))
	if len(cleaned) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(cleaned) {
		return nil, fmt.Errorf("%w: %s must be valid JSON", domain.ErrValidation, fieldName)
	}
	return cloneRawJSON(cleaned), nil
}

func normalizeOptionalJSON(raw json.RawMessage, fieldName string) (json.RawMessage, error) {
	cleaned := bytes.TrimSpace(postgres.SanitizeNULJSON(raw))
	if len(cleaned) == 0 {
		return nil, nil
	}
	if !json.Valid(cleaned) {
		return nil, fmt.Errorf("%w: %s must be valid JSON", domain.ErrValidation, fieldName)
	}
	return cloneRawJSON(cleaned), nil
}
