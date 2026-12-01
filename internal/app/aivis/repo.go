package aivis

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Repository defines driver-free dual-backend persistence operations across all 6 ai_* tables.
type Repository interface {
	// GetTrackerByProject returns the project's tracker, or (nil, nil) when none is configured.
	GetTrackerByProject(ctx context.Context, projectID uuid.UUID) (*Tracker, error)
	// UpsertTracker creates or updates the project's single ai_trackers row.
	UpsertTracker(ctx context.Context, t Tracker) (Tracker, error)
	// InsertTrackerIfAbsent idempotently inserts a tracker and initialPrompts only when absent.
	InsertTrackerIfAbsent(ctx context.Context, t Tracker, initialPrompts []Prompt) (created bool, tracker Tracker, err error)
	// UpdateTrackerSchedule updates schedule metadata on a project's tracker.
	UpdateTrackerSchedule(ctx context.Context, projectID uuid.UUID, enabled bool, interval ScheduleInterval, scheduleID *uuid.UUID, nextCheckAt *time.Time, lastSkipReason *string) (Tracker, error)
	// SetTrackerSkipReason updates or clears last_skip_reason on a project's tracker.
	SetTrackerSkipReason(ctx context.Context, projectID uuid.UUID, reason *string) error

	// ListPrompts lists active (or active + archived) prompts for trackerID.
	ListPrompts(ctx context.Context, trackerID uuid.UUID, includeArchived bool) ([]Prompt, error)
	// GetPrompt returns a single prompt scoped to projectID.
	GetPrompt(ctx context.Context, projectID, promptID uuid.UUID) (Prompt, error)
	// ApplyPromptMutations atomically applies archives, additions, in-place topic/paused updates,
	// and immutable text replacements (archive old + restore matching archived or insert new).
	ApplyPromptMutations(ctx context.Context, projectID, trackerID uuid.UUID, edits []PromptMutationOp, archiveIDs []uuid.UUID, now time.Time) (PromptMutationResult, error)

	// CreateRunWithObservations atomically creates an ai_runs row and seeds its ai_observations rows.
	// Conflicting active runs return an *AiVisibilityError with CodeRunInProgress wrapping domain.ErrConflict.
	CreateRunWithObservations(ctx context.Context, run Run, obs []Observation) (Run, error)
	// AttachRunJob links a queued jobs.id onto an existing ai_runs row.
	AttachRunJob(ctx context.Context, runID, jobID uuid.UUID) error
	// GetRun loads one run scoped to projectID.
	GetRun(ctx context.Context, projectID, runID uuid.UUID) (Run, error)
	// GetActiveRun returns the active (queued/running) run with its linked jobs.status, or (nil, nil).
	GetActiveRun(ctx context.Context, projectID uuid.UUID) (*ActiveRunJobState, error)
	// GetLatestScheduledRun returns the newest non-manual (baseline or scheduled) run, or (nil, nil).
	GetLatestScheduledRun(ctx context.Context, projectID uuid.UUID) (*Run, error)
	// ListRuns returns newest runs for projectID bounded by limit.
	ListRuns(ctx context.Context, projectID uuid.UUID, limit int) ([]Run, error)
	// HasScheduledOrBaselineRun reports whether the project has at least one baseline or scheduled run.
	HasScheduledOrBaselineRun(ctx context.Context, projectID uuid.UUID) (bool, error)
	// TransitionRunToRunning transitions a queued run to running (returning true for queued/running, false if terminal).
	TransitionRunToRunning(ctx context.Context, runID uuid.UUID) (bool, error)

	// ListRunObservations returns all observations belonging to runID scoped to projectID.
	ListRunObservations(ctx context.Context, projectID, runID uuid.UUID) ([]Observation, error)
	// SetObservationExternalTaskID stores the upstream task ID for an async standard-queue observation.
	SetObservationExternalTaskID(ctx context.Context, observationID uuid.UUID, taskID string, now time.Time) error
	// PersistObservationEvidence atomically updates one observation row and replaces its ai_sources and ai_matches.
	PersistObservationEvidence(ctx context.Context, in ObservationEvidenceInput) error
	// ReplaceObservationMatches atomically replaces ai_matches for one observation during offline re-evaluation.
	ReplaceObservationMatches(ctx context.Context, projectID, observationID uuid.UUID, matches []Match) error
	// FailPendingObservations marks all still-pending observations in runID as failed with errorCode/errorMessage.
	FailPendingObservations(ctx context.Context, runID uuid.UUID, errorCode, errorMessage string, now time.Time) (int, error)
	// RecomputeRunCounts atomically recomputes 3-state + pending counts, engine_counts_json, evaluator metadata, and status.
	RecomputeRunCounts(ctx context.Context, runID uuid.UUID, evaluatorMode string, evaluatorDegraded bool, finalize bool, now time.Time) (Run, error)

	// QueryResults returns filtered, paginated observations joined with prompt/run metadata plus total matching count.
	QueryResults(ctx context.Context, filter ResultsQueryFilter) ([]ObservationWithDetails, int, error)
	// GetObservationDetail returns one observation joined with prompt/run metadata plus its sources and matches.
	GetObservationDetail(ctx context.Context, projectID, observationID uuid.UUID) (ObservationWithDetails, error)
	// ListObservationSources batch-loads normalized citation sources grouped by observation ID.
	ListObservationSources(ctx context.Context, observationIDs []uuid.UUID) (map[uuid.UUID][]Source, error)
	// ListObservationMatches batch-loads point-in-time brand matches grouped by observation ID.
	ListObservationMatches(ctx context.Context, observationIDs []uuid.UUID) (map[uuid.UUID][]Match, error)
	// ListTrendObservations loads up to maxRuns finished runs since `since` and their observations joined with target brand matches.
	ListTrendObservations(ctx context.Context, projectID uuid.UUID, since time.Time, maxRuns int, branded string) ([]Run, []TrendObservationRow, error)
}
