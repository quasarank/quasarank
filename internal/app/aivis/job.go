package aivis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/provider"
)

// Locked AiVisibilityJob scheduling, batching, retry, and late-read constants (Spec §4.1.C).
// JobTypeAIVisibility, EventAIVisProgress, and LateReadWindow live in types.go.
const (
	MaxTasksPerPost         = 100
	LiveBatchSize           = 6
	TaskGetConcurrency      = 25
	TaskGetChunkMinInterval = 1000 * time.Millisecond
	AnswerMaxAttempts       = 3
	RetryBackoff            = 3 * time.Second
	LateReadInterval        = 30 * time.Minute

	PhasePrepare         = "prepare"
	PhaseCollectLive     = "collect_live"
	PhaseSubmitStandard  = "submit_standard"
	PhaseCollectModels   = "collect_models"
	PhasePollStandard    = "poll_standard"
	PhaseFinalizeInitial = "finalize_initial"
	PhaseLateRead        = "late_read"
	PhaseDone            = "done"

	errCodeNotArrived         = "NOT_ARRIVED"
	errCodeCancelled          = "CANCELLED"
	errCodePostRejected       = "TASK_POST_REJECTED"
	errCodePostMissing        = "TASK_POST_MISSING"
	errCodeUpstreamFailed     = "UPSTREAM_FAILED"
	errCodeEvaluationFailed   = "EVALUATION_FAILED"
	defaultJobTrackCMaxTokens = 4096
)

// StandardPollIntervals defines the 9 standard-queue poll intervals totaling 30 minutes.
var StandardPollIntervals = []time.Duration{
	2 * time.Minute,
	2 * time.Minute,
	3 * time.Minute,
	3 * time.Minute,
	4 * time.Minute,
	4 * time.Minute,
	4 * time.Minute,
	4 * time.Minute,
	4 * time.Minute,
}

var upstreamStatusCodeRe = regexp.MustCompile(`DataForSEO (?:task |batch )?status (\d{5}):`)

// IsRetryableUpstreamCode reports whether code is one of the 9 explicit DataForSEO
// upstream backend flake codes eligible for bounded paid retries / standard reposts.
func IsRetryableUpstreamCode(code int) bool {
	switch code {
	case 40101, 40103, 50000, 50301, 50302, 50303, 50304, 50401, 50402:
		return true
	default:
		return false
	}
}

// PendingTask tracks one in-flight standard-queue Track A/B task inside AIVisibilityCheckpoint.
type PendingTask struct {
	ObservationID uuid.UUID `json:"observation_id"`
	Engine        Engine    `json:"engine"`
	Prompt        string    `json:"prompt"`
	TaskID        string    `json:"task_id"`
	Attempts      int       `json:"attempts"`
	CostUSD       float64   `json:"cost_usd"`
}

// AIVisibilityCheckpoint is persisted in jobs.checkpoint_json across worker restarts and sleep wakes.
type AIVisibilityCheckpoint struct {
	RunID              uuid.UUID     `json:"run_id"`
	TrackerID          uuid.UUID     `json:"tracker_id"`
	ProjectID          uuid.UUID     `json:"project_id"`
	Trigger            string        `json:"trigger"`
	Phase              string        `json:"phase"`
	StandardPollRound  int           `json:"standard_poll_round"`
	LateReadRound      int           `json:"late_read_round"`
	InitialFinalizedAt *time.Time    `json:"initial_finalized_at,omitempty"`
	LateReadDeadlineAt time.Time     `json:"late_read_deadline_at"`
	PendingTasks       []PendingTask `json:"pending_tasks"`
	EvaluatorMode      string        `json:"evaluator_mode,omitempty"`
	EvaluatorDegraded  bool          `json:"evaluator_degraded,omitempty"`
}

// ProgressEvent is the canonical Spec §5.2 SSE payload emitted as EventAIVisProgress ("aivis.progress").
type ProgressEvent struct {
	ProjectID          uuid.UUID                  `json:"project_id"`
	RunID              uuid.UUID                  `json:"run_id"`
	JobID              uuid.UUID                  `json:"job_id"`
	Phase              string                     `json:"phase"`
	Status             string                     `json:"status"`
	Expected           int                        `json:"expected"`
	Answered           int                        `json:"answered"`
	NoAnswer           int                        `json:"no_answer"`
	Failed             int                        `json:"failed"`
	Pending            int                        `json:"pending"`
	EngineCounts       map[Engine]EngineRunCounts `json:"engine_counts"`
	LateReadRound      int                        `json:"late_read_round"`
	LateReadDeadlineAt time.Time                  `json:"late_read_deadline_at"`
	EvaluatorDegraded  bool                       `json:"evaluator_degraded"`
	UpdatedAt          time.Time                  `json:"updated_at"`
}

// JobOptions wires decoupled dependencies and injectable clock/sleep hooks for AiVisibilityJob.
type JobOptions struct {
	Repo           Repository
	Projects       ProjectContextReader
	DataForSEO     DataForSEOAIClient
	Budget         BudgetChecker
	Registry       *provider.Registry
	Config         *ConfigService
	JobLookup      JobLookup
	Events         jobs.EventPublisher
	ModelOverrides map[Engine]string
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
}

// AiVisibilityJob implements jobs.Handler for "ai_visibility_run" executing the 6-phase
// 3-track collection, 30-minute standard poll, initial publish, and 23-hour free late-read backfill.
type AiVisibilityJob struct {
	repo           Repository
	projects       ProjectContextReader
	dfs            DataForSEOAIClient
	budget         BudgetChecker
	registry       *provider.Registry
	config         *ConfigService
	jobLookup      JobLookup
	events         jobs.EventPublisher
	modelOverrides map[Engine]string
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
}

var _ jobs.Handler = (*AiVisibilityJob)(nil)

// NewAiVisibilityJob constructs an AiVisibilityJob handler from opts.
func NewAiVisibilityJob(opts JobOptions) *AiVisibilityJob {
	reg := opts.Registry
	if reg == nil {
		if defaultReg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{
			AIVisibilityEvaluator: NewLocalEvaluator(),
		}); err == nil {
			reg = defaultReg
		}
	}

	var overrides map[Engine]string
	if len(opts.ModelOverrides) > 0 {
		overrides = make(map[Engine]string, len(opts.ModelOverrides))
		for k, v := range opts.ModelOverrides {
			overrides[k] = strings.TrimSpace(domain.SanitizeNUL(v))
		}
	}

	return &AiVisibilityJob{
		repo:           opts.Repo,
		projects:       opts.Projects,
		dfs:            opts.DataForSEO,
		budget:         opts.Budget,
		registry:       reg,
		config:         opts.Config,
		jobLookup:      opts.JobLookup,
		events:         opts.Events,
		modelOverrides: overrides,
		now:            opts.Now,
		sleep:          opts.Sleep,
	}
}

// Type returns the canonical AI visibility job type ("ai_visibility_run").
func (j *AiVisibilityJob) Type() string {
	return JobTypeAIVisibility
}

func (j *AiVisibilityJob) nowUTC() time.Time {
	if j != nil && j.now != nil {
		return j.now().UTC()
	}
	return time.Now().UTC()
}

func (j *AiVisibilityJob) sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if j != nil && j.sleep != nil {
		return j.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (j *AiVisibilityJob) currentEvaluatorMode() string {
	if j != nil && j.registry != nil {
		if m := strings.TrimSpace(j.registry.StatusSnapshot()[domain.CapAIVisibilityEvaluator]); m != "" {
			return m
		}
	}
	return config.ModeLocal
}

// runExecState holds mutable per-execution context safely shared across concurrent workers.
type runExecState struct {
	jobID         uuid.UUID
	run           Run
	project       ProjectMeta
	tracker       *Tracker
	projectDomain string
	locale        string
	brandSpecs    []domain.AIVisibilityBrandSpec
	promptByID    map[uuid.UUID]Prompt

	evalMu       sync.Mutex
	evalMode     string
	evalDegraded bool
}

func (s *runExecState) recordEvalMeta(mode string, degraded bool) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	if strings.TrimSpace(mode) != "" {
		s.evalMode = mode
	}
	if degraded {
		s.evalDegraded = true
	}
}

func (s *runExecState) evalMetaSnapshot() (string, bool) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	return s.evalMode, s.evalDegraded
}

type postStepOutput struct {
	Pending []PendingTask `json:"pending"`
}

type batchStepOutput struct {
	EvalMode     string `json:"eval_mode,omitempty"`
	EvalDegraded bool   `json:"eval_degraded,omitempty"`
}

type readStepOutput struct {
	Remaining    []PendingTask `json:"remaining"`
	ToRepost     []PendingTask `json:"to_repost"`
	EvalMode     string        `json:"eval_mode,omitempty"`
	EvalDegraded bool          `json:"eval_degraded,omitempty"`
}

type lateReadStepOutput struct {
	Remaining         []PendingTask `json:"remaining"`
	ResolvedCount     int           `json:"resolved_count"`
	TerminalFailCount int           `json:"terminal_fail_count"`
	EvalMode          string        `json:"eval_mode,omitempty"`
	EvalDegraded      bool          `json:"eval_degraded,omitempty"`
}

type taskPollMode int

const (
	pollModeOpportunistic taskPollMode = iota
	pollModeStandard
	pollModeLateRead
)

type jobSummary struct {
	RunID         *uuid.UUID `json:"run_id,omitempty"`
	Status        string     `json:"status"`
	Skipped       bool       `json:"skipped,omitempty"`
	SkipReason    string     `json:"skip_reason,omitempty"`
	Expected      int        `json:"expected,omitempty"`
	Answered      int        `json:"answered,omitempty"`
	NoAnswer      int        `json:"no_answer,omitempty"`
	Failed        int        `json:"failed,omitempty"`
	Pending       int        `json:"pending,omitempty"`
	LateReadRound int        `json:"late_read_round,omitempty"`
}

// Execute drives the durable AiVisibilityJob state machine from persisted checkpoint_json.
func (j *AiVisibilityJob) Execute(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
	if j == nil || j.repo == nil || j.projects == nil || j.dfs == nil {
		return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: AiVisibilityJob is not initialized", domain.ErrValidation))
	}

	jobSnap := exec.Job()
	var payload AIVisibilityJobPayload
	if err := json.Unmarshal(jobSnap.PayloadJSON, &payload); err != nil || payload.ProjectID == uuid.Nil {
		return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: invalid ai_visibility_run payload", domain.ErrValidation))
	}

	cp := AIVisibilityCheckpoint{PendingTasks: []PendingTask{}}
	if trimmed := bytes.TrimSpace(jobSnap.CheckpointJSON); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("{}")) {
		if err := json.Unmarshal(trimmed, &cp); err != nil {
			return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: decode ai_visibility_run checkpoint: %v", domain.ErrValidation, err))
		}
	}
	if cp.ProjectID == uuid.Nil {
		cp.ProjectID = payload.ProjectID
	}
	if cp.TrackerID == uuid.Nil {
		cp.TrackerID = payload.TrackerID
	}
	if cp.RunID == uuid.Nil && payload.RunID != uuid.Nil {
		cp.RunID = payload.RunID
	}
	if cp.Trigger == "" {
		cp.Trigger = payload.Trigger
	}
	if cp.PendingTasks == nil {
		cp.PendingTasks = []PendingTask{}
	}

	ctx = withProjectContext(ctx, cp.ProjectID)

	// Decision D5: scheduler-fired runs arrive with payload.RunID == uuid.Nil.
	if cp.RunID == uuid.Nil {
		skipOutcome, skipped, err := j.initScheduledRun(ctx, exec, jobSnap.ID, &cp)
		if err != nil {
			return jobs.Outcome{}, err
		}
		if skipped {
			return skipOutcome, nil
		}
	}

	run, err := j.repo.GetRun(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Outcome{}, jobs.NonRetryable(err)
		}
		return jobs.Outcome{}, err
	}
	cp.TrackerID = run.TrackerID
	cp.Trigger = run.Trigger
	if cp.LateReadDeadlineAt.IsZero() {
		cp.LateReadDeadlineAt = run.LateReadDeadlineAt
	}
	if run.JobID == nil {
		_ = j.repo.AttachRunJob(ctx, run.ID, jobSnap.ID)
	}

	if cp.Phase == PhaseDone {
		return finishJobOutcome(run, cp), nil
	}

	// Check cooperative cancellation before loading full context.
	cancelEvalMode := strings.TrimSpace(run.EvaluatorMode)
	if cpMode := strings.TrimSpace(cp.EvaluatorMode); cpMode != "" {
		cancelEvalMode = cpMode
	}
	cancelEvalDegraded := run.EvaluatorDegraded || cp.EvaluatorDegraded
	if cancelled, cErr := j.checkAndHandleCancellation(ctx, exec, &run, &cp, cancelEvalMode, cancelEvalDegraded); cErr != nil {
		return jobs.Outcome{}, cErr
	} else if cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(context.Canceled)
	}

	// Handle terminal runs when resuming before late_read.
	if isTerminalRunStatus(run.Status) && cp.Phase != PhaseLateRead && cp.InitialFinalizedAt == nil {
		// Distinguish crash right after finalize_initial DB write from external cancellation/completion.
		obsList, oErr := j.repo.ListRunObservations(ctx, cp.ProjectID, run.ID)
		if oErr != nil {
			return jobs.Outcome{}, oErr
		}
		if hasNotArrivedPendingTasks(obsList, cp.PendingTasks) {
			now := j.nowUTC()
			cp.InitialFinalizedAt = &now
			cp.Phase = PhaseLateRead
			if cp.LateReadRound == 0 {
				cp.LateReadRound = 1
			}
		} else {
			return finishJobOutcome(run, cp), nil
		}
	}

	state, err := j.loadRunExecState(ctx, jobSnap.ID, run, cp)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Outcome{}, jobs.NonRetryable(err)
		}
		return jobs.Outcome{}, err
	}

	// --- Phase 1: prepare ---
	if cp.Phase == "" || cp.Phase == PhasePrepare {
		active, tErr := j.repo.TransitionRunToRunning(ctx, run.ID)
		if tErr != nil {
			return jobs.Outcome{}, tErr
		}
		if !active {
			refreshed, gErr := j.repo.GetRun(ctx, cp.ProjectID, run.ID)
			if gErr != nil {
				return jobs.Outcome{}, gErr
			}
			return finishJobOutcome(refreshed, cp), nil
		}
		run.Status = RunStatusRunning
		state.run = run

		j.publishProgress(ctx, exec, run, cp, PhasePrepare)

		allObs, oErr := j.repo.ListRunObservations(ctx, cp.ProjectID, run.ID)
		if oErr != nil {
			return jobs.Outcome{}, oErr
		}
		trackAB, trackC := partitionObservationsByTrack(allObs, true)
		switch {
		case len(trackAB) > 0 && run.Trigger == RunTriggerScheduled:
			cp.Phase = PhaseSubmitStandard
		case len(trackAB) > 0:
			cp.Phase = PhaseCollectLive
		case len(trackC) > 0:
			cp.Phase = PhaseCollectModels
		case len(cp.PendingTasks) > 0:
			cp.Phase = PhasePollStandard
		default:
			cp.Phase = PhaseFinalizeInitial
		}
		if err := j.saveCheckpoint(ctx, exec, state, &cp); err != nil {
			return jobs.Outcome{}, err
		}
	}

	// --- Phase 2a: collect_live (Track A/B Live for manual / baseline) ---
	if cp.Phase == PhaseCollectLive {
		if err := j.runCollectLivePhase(ctx, exec, state, &cp); err != nil {
			return j.handlePhaseError(ctx, exec, state, &cp, err)
		}
		allObs, oErr := j.repo.ListRunObservations(ctx, cp.ProjectID, run.ID)
		if oErr != nil {
			return jobs.Outcome{}, oErr
		}
		_, trackC := partitionObservationsByTrack(allObs, false)
		if len(trackC) > 0 {
			cp.Phase = PhaseCollectModels
		} else {
			cp.Phase = PhaseFinalizeInitial
		}
		if err := j.saveCheckpoint(ctx, exec, state, &cp); err != nil {
			return jobs.Outcome{}, err
		}
	}

	// --- Phase 2b: submit_standard (Track A/B Standard Queue for scheduled) ---
	if cp.Phase == PhaseSubmitStandard {
		if err := j.runSubmitStandardPhase(ctx, exec, state, &cp); err != nil {
			return j.handlePhaseError(ctx, exec, state, &cp, err)
		}
		allObs, oErr := j.repo.ListRunObservations(ctx, cp.ProjectID, run.ID)
		if oErr != nil {
			return jobs.Outcome{}, oErr
		}
		_, trackC := partitionObservationsByTrack(allObs, false)
		switch {
		case len(trackC) > 0:
			cp.Phase = PhaseCollectModels
		case len(cp.PendingTasks) > 0:
			cp.Phase = PhasePollStandard
		default:
			cp.Phase = PhaseFinalizeInitial
		}
		if err := j.saveCheckpoint(ctx, exec, state, &cp); err != nil {
			return jobs.Outcome{}, err
		}
	}

	// --- Phase 3: collect_models (Track C Live Model API for all triggers) ---
	if cp.Phase == PhaseCollectModels {
		if err := j.runCollectModelsPhase(ctx, exec, state, &cp); err != nil {
			return j.handlePhaseError(ctx, exec, state, &cp, err)
		}
		if len(cp.PendingTasks) > 0 {
			cp.Phase = PhasePollStandard
		} else {
			cp.Phase = PhaseFinalizeInitial
		}
		if err := j.saveCheckpoint(ctx, exec, state, &cp); err != nil {
			return jobs.Outcome{}, err
		}
	}

	// --- Phase 4: poll_standard (9 StandardPollIntervals = 30m) ---
	if cp.Phase == PhasePollStandard {
		outcome, slept, err := j.runPollStandardPhase(ctx, exec, state, &cp)
		if err != nil {
			return j.handlePhaseError(ctx, exec, state, &cp, err)
		}
		if slept {
			return outcome, nil
		}
		cp.Phase = PhaseFinalizeInitial
		if err := j.saveCheckpoint(ctx, exec, state, &cp); err != nil {
			return jobs.Outcome{}, err
		}
	}

	// --- Phase 5: finalize_initial (at live completion or 30m elapsed) ---
	if cp.Phase == PhaseFinalizeInitial {
		outcome, err := j.runFinalizeInitialPhase(ctx, exec, state, &cp)
		if err != nil {
			return j.handlePhaseError(ctx, exec, state, &cp, err)
		}
		return outcome, nil
	}

	// --- Phase 6: late_read (23h free task_get backfill) ---
	if cp.Phase == PhaseLateRead {
		outcome, err := j.runLateReadPhase(ctx, exec, state, &cp)
		if err != nil {
			return j.handlePhaseError(ctx, exec, state, &cp, err)
		}
		return outcome, nil
	}

	refreshed, err := j.repo.GetRun(ctx, cp.ProjectID, run.ID)
	if err != nil {
		return jobs.Outcome{}, err
	}
	return finishJobOutcome(refreshed, cp), nil
}

// --- Decision D5: Scheduler-Fired Run Initialization ---

func (j *AiVisibilityJob) initScheduledRun(
	ctx context.Context,
	exec *jobs.Execution,
	jobID uuid.UUID,
	cp *AIVisibilityCheckpoint,
) (jobs.Outcome, bool, error) {
	if err := j.reconcileActiveRun(ctx, cp.ProjectID); err != nil {
		return jobs.Outcome{}, false, err
	}

	project, err := j.projects.GetProject(ctx, cp.ProjectID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Outcome{}, false, jobs.NonRetryable(err)
		}
		return jobs.Outcome{}, false, err
	}

	tracker, err := j.repo.GetTrackerByProject(ctx, cp.ProjectID)
	if err != nil {
		return jobs.Outcome{}, false, err
	}
	if tracker == nil {
		return skippedJobOutcome("tracker_missing"), true, nil
	}
	if !tracker.Enabled {
		return skippedJobOutcome("tracker_disabled"), true, nil
	}

	// Check for an existing active run; recover our own run if checkpoint save crashed previously.
	active, err := j.repo.GetActiveRun(ctx, cp.ProjectID)
	if err != nil {
		return jobs.Outcome{}, false, err
	}
	if active != nil {
		if active.Run.JobID != nil && *active.Run.JobID == jobID {
			cp.RunID = active.Run.ID
			cp.TrackerID = active.Run.TrackerID
			cp.Trigger = active.Run.Trigger
			cp.LateReadDeadlineAt = active.Run.LateReadDeadlineAt
			cp.EvaluatorMode = active.Run.EvaluatorMode
			cp.EvaluatorDegraded = active.Run.EvaluatorDegraded
			cp.Phase = PhasePrepare
			if sErr := j.saveCheckpoint(ctx, exec, nil, cp); sErr != nil {
				return jobs.Outcome{}, false, sErr
			}
			return jobs.Outcome{}, false, nil
		}
		return j.skipScheduledRun(ctx, cp.ProjectID, "skipped: an AI visibility run is already in progress"), true, nil
	}

	if err := validateEnginesForMarket(tracker.ActiveEngines, tracker.CountryCode, tracker.LocationCode); err != nil {
		return j.skipScheduledRun(ctx, cp.ProjectID, err.Error()), true, nil
	}

	activePrompts, err := j.repo.ListPrompts(ctx, tracker.ID, false)
	if err != nil {
		return jobs.Outcome{}, false, err
	}
	selectedPrompts, err := selectPromptsForRun(activePrompts, nil)
	if err != nil {
		return j.skipScheduledRun(ctx, cp.ProjectID, err.Error()), true, nil
	}
	if len(selectedPrompts) == 0 {
		return j.skipScheduledRun(ctx, cp.ProjectID, "skipped: no active unpaused prompts to run"), true, nil
	}

	if !j.dfs.IsConfigured(ctx) {
		return j.skipScheduledRun(ctx, cp.ProjectID, "skipped: DataForSEO credentials are not configured"), true, nil
	}

	est := calculateCostEstimate(len(selectedPrompts), tracker.ActiveEngines, tracker.ScheduleInterval)
	if j.budget != nil {
		if bErr := j.budget.CheckBudget(ctx, cp.ProjectID, est.ScheduledCostUSD, nil); bErr != nil {
			if errors.Is(bErr, domain.ErrBudgetExceeded) {
				return j.skipScheduledRun(ctx, cp.ProjectID, bErr.Error()), true, nil
			}
			return jobs.Outcome{}, false, bErr
		}
	}

	now := j.nowUTC()
	runID := uuid.New()
	targetBrand := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, tracker)

	obs := make([]Observation, 0, len(selectedPrompts)*len(tracker.ActiveEngines))
	for _, p := range selectedPrompts {
		branded := PromptIsBranded(p.Text, targetBrand)
		for _, eng := range tracker.ActiveEngines {
			obs = append(obs, Observation{
				ID:               uuid.New(),
				ProjectID:        cp.ProjectID,
				RunID:            runID,
				PromptID:         p.ID,
				Engine:           eng,
				Branded:          branded,
				CollectionStatus: CollectionStatusPending,
				RawMetadataJSON:  json.RawMessage("{}"),
				CreatedAt:        now,
				UpdatedAt:        now,
			})
		}
	}

	trigger := cp.Trigger
	if trigger == "" {
		trigger = RunTriggerScheduled
	}
	jobIDCopy := jobID
	createdRun, err := j.repo.CreateRunWithObservations(ctx, Run{
		ID:                 runID,
		ProjectID:          cp.ProjectID,
		TrackerID:          tracker.ID,
		JobID:              &jobIDCopy,
		Trigger:            trigger,
		Status:             RunStatusQueued,
		CountryCode:        tracker.CountryCode,
		LocationCode:       tracker.LocationCode,
		LanguageCode:       tracker.LanguageCode,
		EnginesSnapshot:    slices.Clone(tracker.ActiveEngines),
		EvaluatorMode:      j.currentEvaluatorMode(),
		EvaluatorDegraded:  false,
		LateReadDeadlineAt: now.Add(LateReadWindow),
		CreatedAt:          now,
	}, obs)
	if err != nil {
		var aiErr *AiVisibilityError
		if errors.As(err, &aiErr) && aiErr.Code == CodeRunInProgress {
			return j.skipScheduledRun(ctx, cp.ProjectID, "skipped: an AI visibility run is already in progress"), true, nil
		}
		return jobs.Outcome{}, false, err
	}

	_ = j.repo.SetTrackerSkipReason(ctx, cp.ProjectID, nil)

	cp.RunID = createdRun.ID
	cp.TrackerID = createdRun.TrackerID
	cp.Trigger = createdRun.Trigger
	cp.LateReadDeadlineAt = createdRun.LateReadDeadlineAt
	cp.EvaluatorMode = createdRun.EvaluatorMode
	cp.EvaluatorDegraded = createdRun.EvaluatorDegraded
	cp.Phase = PhasePrepare
	if err := j.saveCheckpoint(ctx, exec, nil, cp); err != nil {
		return jobs.Outcome{}, false, err
	}
	return jobs.Outcome{}, false, nil
}

func (j *AiVisibilityJob) skipScheduledRun(ctx context.Context, projectID uuid.UUID, reason string) jobs.Outcome {
	cleaned := truncateRunes(strings.TrimSpace(domain.SanitizeNUL(reason)), 500)
	if cleaned == "" {
		cleaned = "skipped"
	}
	_ = j.repo.SetTrackerSkipReason(ctx, projectID, &cleaned)
	return skippedJobOutcome(cleaned)
}

func skippedJobOutcome(reason string) jobs.Outcome {
	raw, _ := json.Marshal(jobSummary{
		Status:     "skipped",
		Skipped:    true,
		SkipReason: reason,
	})
	return jobs.Outcome{
		Status:  jobs.StatusCompleted,
		Summary: json.RawMessage(raw),
	}
}

func (j *AiVisibilityJob) reconcileActiveRun(ctx context.Context, projectID uuid.UUID) error {
	if j.config != nil {
		return j.config.ReconcileActiveRun(ctx, projectID)
	}
	// Fallback reconciliation when JobOptions.Config is omitted.
	tmpCfg := &ConfigService{
		repo:      j.repo,
		jobLookup: j.jobLookup,
		now:       j.now,
	}
	return tmpCfg.ReconcileActiveRun(ctx, projectID)
}

// --- Phase 2a: Track A/B Live Collection ---

func (j *AiVisibilityJob) runCollectLivePhase(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) error {
	allObs, err := j.repo.ListRunObservations(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		return err
	}
	trackABAll, _ := partitionObservationsByTrack(allObs, false)
	if len(trackABAll) == 0 {
		return nil
	}

	batchIdx := 0
	for start := 0; start < len(trackABAll); start += LiveBatchSize {
		if cancelled, cErr := j.isCancelRequested(ctx, exec); cErr != nil {
			return cErr
		} else if cancelled {
			return context.Canceled
		}

		end := min(start+LiveBatchSize, len(trackABAll))
		batch := trackABAll[start:end]
		stepKey := fmt.Sprintf("live-%d", batchIdx)
		batchIdx++

		stepRes, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
			Key:        stepKey,
			Kind:       jobs.StepKindPaidSubmission,
			MaxRetries: 0,
		}, func(stepCtx context.Context) (json.RawMessage, error) {
			pendingBatch := filterPendingObservations(batch)
			if len(pendingBatch) > 0 {
				var (
					wg        sync.WaitGroup
					ctxErrMu  sync.Mutex
					cancelErr error
				)
				for _, obs := range pendingBatch {
					obs := obs
					prompt := state.promptByID[obs.PromptID]
					wg.Add(1)
					go func() {
						defer wg.Done()
						if err := j.collectOneLiveTrackAB(stepCtx, state, obs, prompt); err != nil && stepCtx.Err() != nil {
							ctxErrMu.Lock()
							if cancelErr == nil {
								cancelErr = stepCtx.Err()
							}
							ctxErrMu.Unlock()
						}
					}()
				}
				wg.Wait()
				if cancelErr != nil {
					return nil, cancelErr
				}
			}
			evalMode, evalDegraded := state.evalMetaSnapshot()
			raw, mErr := json.Marshal(batchStepOutput{
				EvalMode:     evalMode,
				EvalDegraded: evalDegraded,
			})
			if mErr != nil {
				return nil, mErr
			}
			return json.RawMessage(raw), nil
		})
		if err != nil {
			return err
		}

		if len(bytes.TrimSpace(stepRes.Output)) > 0 {
			var out batchStepOutput
			if uErr := json.Unmarshal(stepRes.Output, &out); uErr == nil {
				state.recordEvalMeta(out.EvalMode, out.EvalDegraded)
			}
		}

		if !stepRes.Replayed {
			j.refreshAndPublish(ctx, exec, state, *cp, PhaseCollectLive, false)
		}
	}
	return nil
}

func (j *AiVisibilityJob) collectOneLiveTrackAB(
	ctx context.Context,
	state *runExecState,
	obs Observation,
	prompt Prompt,
) error {
	req := TrackingLiveReq{
		ProjectID:    state.run.ProjectID,
		Engine:       obs.Engine,
		Prompt:       prompt.Text,
		LocationCode: state.run.LocationCode,
		LanguageCode: state.run.LanguageCode,
		Tag:          obs.ID.String(),
	}

	var (
		resp TrackingLiveResp
		err  error
	)
	for attempt := 1; attempt <= AnswerMaxAttempts; attempt++ {
		resp, err = j.dfs.FetchTrackingLive(ctx, req)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryablePaidError(err) || attempt == AnswerMaxAttempts {
			break
		}
		if sErr := j.sleepCtx(ctx, RetryBackoff); sErr != nil {
			return sErr
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return j.persistObservationFailure(ctx, obs, classifyErrorCode(err), err.Error(), nil, nil)
	}

	parsed := parseEngineAnswer(obs.Engine, resp.Result, resp.NoResults)
	_, persistErr := j.evaluateAndPersistAnswer(ctx, state, obs, prompt, parsed, resp.TaskID, "")
	return persistErr
}

// --- Phase 2b: Track A/B Standard Queue Submission ---

func (j *AiVisibilityJob) runSubmitStandardPhase(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) error {
	allObs, err := j.repo.ListRunObservations(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		return err
	}
	trackABAll, _ := partitionObservationsByTrack(allObs, false)
	if len(trackABAll) == 0 {
		return nil
	}

	obsByID := indexObservations(allObs)
	grouped := groupObservationsByEngine(trackABAll, state.run.EnginesSnapshot)

	for _, group := range grouped {
		batchIdx := 0
		for start := 0; start < len(group.Observations); start += MaxTasksPerPost {
			if cancelled, cErr := j.isCancelRequested(ctx, exec); cErr != nil {
				return cErr
			} else if cancelled {
				return context.Canceled
			}

			end := min(start+MaxTasksPerPost, len(group.Observations))
			chunk := group.Observations[start:end]
			stepKey := fmt.Sprintf("post-%s-%d", group.Engine, batchIdx)
			batchIdx++

			stepRes, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
				Key:        stepKey,
				Kind:       jobs.StepKindPaidSubmission,
				MaxRetries: 0,
			}, func(stepCtx context.Context) (json.RawMessage, error) {
				toSubmit := make([]Observation, 0, len(chunk))
				for _, o := range chunk {
					if o.CollectionStatus == CollectionStatusPending && (o.ExternalTaskID == nil || strings.TrimSpace(*o.ExternalTaskID) == "") {
						toSubmit = append(toSubmit, o)
					}
				}
				accepted, pErr := j.postStandardBatch(stepCtx, state, group.Engine, toSubmit, nil)
				if pErr != nil {
					return nil, pErr
				}
				raw, mErr := json.Marshal(postStepOutput{Pending: accepted})
				if mErr != nil {
					return nil, mErr
				}
				return json.RawMessage(raw), nil
			})
			if err != nil {
				return err
			}

			if len(bytes.TrimSpace(stepRes.Output)) > 0 {
				var out postStepOutput
				if uErr := json.Unmarshal(stepRes.Output, &out); uErr == nil {
					cp.PendingTasks = mergePendingTasks(cp.PendingTasks, out.Pending, obsByID)
				}
			}

			if err := j.saveCheckpoint(ctx, exec, state, cp); err != nil {
				return err
			}
			if !stepRes.Replayed {
				j.refreshAndPublish(ctx, exec, state, *cp, PhaseSubmitStandard, false)
			}
		}
	}
	return nil
}

func (j *AiVisibilityJob) postStandardBatch(
	ctx context.Context,
	state *runExecState,
	engine Engine,
	obsList []Observation,
	priorAttempts map[uuid.UUID]int,
) ([]PendingTask, error) {
	if len(obsList) == 0 {
		return []PendingTask{}, nil
	}

	batchCost := round6(float64(len(obsList)) * CostScheduledTrackAB)
	if j.budget != nil {
		if bErr := j.budget.CheckBudget(ctx, state.run.ProjectID, batchCost, nil); bErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			code := classifyErrorCode(bErr)
			for _, o := range obsList {
				_ = j.persistObservationFailure(ctx, o, code, bErr.Error(), nil, nil)
			}
			return []PendingTask{}, nil
		}
	}

	items := make([]TrackingTaskItem, 0, len(obsList))
	byTag := make(map[string]Observation, len(obsList))
	for _, o := range obsList {
		tag := o.ID.String()
		byTag[tag] = o
		items = append(items, TrackingTaskItem{
			Tag:    tag,
			Prompt: state.promptByID[o.PromptID].Text,
		})
	}

	resp, err := j.dfs.PostTrackingTasks(ctx, TrackingTaskPostReq{
		ProjectID:    state.run.ProjectID,
		Engine:       engine,
		LocationCode: state.run.LocationCode,
		LanguageCode: state.run.LanguageCode,
		Tasks:        items,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Never retry paid task_post on transport/timeout errors; fail batch observations cleanly.
		code := classifyErrorCode(err)
		for _, o := range obsList {
			_ = j.persistObservationFailure(ctx, o, code, err.Error(), nil, nil)
		}
		return []PendingTask{}, nil
	}

	accepted := make([]PendingTask, 0, len(resp.Tasks))
	handled := make(map[uuid.UUID]bool, len(resp.Tasks))
	now := j.nowUTC()

	for _, pt := range resp.Tasks {
		obs, ok := byTag[pt.Tag]
		if !ok {
			continue
		}
		handled[obs.ID] = true
		if pt.Accepted && strings.TrimSpace(pt.TaskID) != "" {
			if setErr := j.repo.SetObservationExternalTaskID(ctx, obs.ID, pt.TaskID, now); setErr != nil {
				return nil, setErr
			}
			attempts := 1
			if priorAttempts != nil {
				if prev := priorAttempts[obs.ID]; prev > 0 {
					attempts = prev + 1
				}
			}
			accepted = append(accepted, PendingTask{
				ObservationID: obs.ID,
				Engine:        obs.Engine,
				Prompt:        state.promptByID[obs.PromptID].Text,
				TaskID:        strings.TrimSpace(pt.TaskID),
				Attempts:      attempts,
				CostUSD:       pt.CostUSD,
			})
			continue
		}

		// Rejected tag fails immediately.
		errCode := formatUpstreamErrorCode(pt.UpstreamStatusCode, errCodePostRejected)
		errMsg := pt.StatusMessage
		if strings.TrimSpace(errMsg) == "" {
			errMsg = fmt.Sprintf("upstream rejected task_post with status %d", pt.UpstreamStatusCode)
		}
		_ = j.persistObservationFailure(ctx, obs, errCode, errMsg, nil, nil)
	}

	for _, o := range obsList {
		if handled[o.ID] {
			continue
		}
		_ = j.persistObservationFailure(ctx, o, errCodePostMissing, "upstream task_post response omitted task", nil, nil)
	}

	return accepted, nil
}

// --- Phase 3: Track C Live Model API Collection (claude, perplexity) ---

func (j *AiVisibilityJob) runCollectModelsPhase(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) error {
	allObs, err := j.repo.ListRunObservations(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		return err
	}
	_, trackCAll := partitionObservationsByTrack(allObs, false)
	if len(trackCAll) == 0 {
		return nil
	}

	grouped := groupObservationsByEngine(trackCAll, state.run.EnginesSnapshot)
	for _, group := range grouped {
		if cancelled, cErr := j.isCancelRequested(ctx, exec); cErr != nil {
			return cErr
		} else if cancelled {
			return context.Canceled
		}

		slug, ok := EngineToModelSlug(group.Engine)
		if !ok {
			for _, o := range filterPendingObservations(group.Observations) {
				_ = j.persistObservationFailure(ctx, o, CodeInvalidModelName, fmt.Sprintf("unsupported Track C engine %q", group.Engine), nil, nil)
			}
			j.refreshAndPublish(ctx, exec, state, *cp, PhaseCollectModels, false)
			continue
		}

		// Pre-resolve and pre-validate model_name BEFORE dispatching any paid Track C HTTP calls.
		modelName, modelErr := j.resolveAndValidateTrackCModel(ctx, group.Engine, slug)
		if modelErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errCode := classifyErrorCode(modelErr)
			if errors.Is(modelErr, domain.ErrInvalidModelName) {
				errCode = CodeInvalidModelName
			}
			for _, o := range filterPendingObservations(group.Observations) {
				_ = j.persistObservationFailure(ctx, o, errCode, modelErr.Error(), nil, nil)
			}
			j.refreshAndPublish(ctx, exec, state, *cp, PhaseCollectModels, false)
			continue
		}

		batchIdx := 0
		for start := 0; start < len(group.Observations); start += LiveBatchSize {
			if cancelled, cErr := j.isCancelRequested(ctx, exec); cErr != nil {
				return cErr
			} else if cancelled {
				return context.Canceled
			}

			end := min(start+LiveBatchSize, len(group.Observations))
			batch := group.Observations[start:end]
			stepKey := fmt.Sprintf("models-%s-%d", group.Engine, batchIdx)
			batchIdx++

			stepRes, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
				Key:        stepKey,
				Kind:       jobs.StepKindPaidSubmission,
				MaxRetries: 0,
			}, func(stepCtx context.Context) (json.RawMessage, error) {
				pendingBatch := filterPendingObservations(batch)
				if len(pendingBatch) > 0 {
					var (
						wg        sync.WaitGroup
						ctxErrMu  sync.Mutex
						cancelErr error
					)
					for _, obs := range pendingBatch {
						obs := obs
						prompt := state.promptByID[obs.PromptID]
						wg.Add(1)
						go func() {
							defer wg.Done()
							// Persist EVERY answer immediately upon arrival, independent of sibling outcomes.
							if err := j.collectOneTrackC(stepCtx, state, obs, prompt, slug, modelName); err != nil && stepCtx.Err() != nil {
								ctxErrMu.Lock()
								if cancelErr == nil {
									cancelErr = stepCtx.Err()
								}
								ctxErrMu.Unlock()
							}
						}()
					}
					wg.Wait()
					if cancelErr != nil {
						return nil, cancelErr
					}
				}
				evalMode, evalDegraded := state.evalMetaSnapshot()
				raw, mErr := json.Marshal(batchStepOutput{
					EvalMode:     evalMode,
					EvalDegraded: evalDegraded,
				})
				if mErr != nil {
					return nil, mErr
				}
				return json.RawMessage(raw), nil
			})
			if err != nil {
				return err
			}

			if len(bytes.TrimSpace(stepRes.Output)) > 0 {
				var out batchStepOutput
				if uErr := json.Unmarshal(stepRes.Output, &out); uErr == nil {
					state.recordEvalMeta(out.EvalMode, out.EvalDegraded)
				}
			}

			// Spec §4.1.C item 4: after each Track C batch during a scheduled run, perform 1 opportunistic
			// free task_get sweep on checkpoint.PendingTasks.
			if !stepRes.Replayed && state.run.Trigger == RunTriggerScheduled && len(cp.PendingTasks) > 0 {
				if sweepErr := j.opportunisticStandardSweep(ctx, exec, state, cp); sweepErr != nil {
					return sweepErr
				}
			}

			if !stepRes.Replayed {
				j.refreshAndPublish(ctx, exec, state, *cp, PhaseCollectModels, false)
			}
		}
	}
	return nil
}

func (j *AiVisibilityJob) resolveAndValidateTrackCModel(ctx context.Context, engine Engine, slug ModelSlug) (string, error) {
	modelName := ""
	if j.modelOverrides != nil {
		if override, ok := j.modelOverrides[engine]; ok && strings.TrimSpace(override) != "" {
			modelName = strings.TrimSpace(override)
		}
	}
	if modelName == "" {
		resolved, err := j.dfs.ResolveLatestModelName(ctx, slug)
		if err != nil {
			return "", err
		}
		modelName = strings.TrimSpace(resolved)
	}
	if err := j.dfs.ValidateModelName(ctx, slug, modelName); err != nil {
		return "", err
	}
	return modelName, nil
}

func (j *AiVisibilityJob) collectOneTrackC(
	ctx context.Context,
	state *runExecState,
	obs Observation,
	prompt Prompt,
	slug ModelSlug,
	modelName string,
) error {
	req := LLMResponseReq{
		ProjectID:       state.run.ProjectID,
		Slug:            slug,
		ModelName:       modelName,
		UserPrompt:      prompt.Text,
		WebSearch:       true,
		MaxOutputTokens: defaultJobTrackCMaxTokens,
		Tag:             obs.ID.String(),
	}
	if obs.Engine == EngineClaude {
		req.ForceWebSearch = true
		req.WebSearchCountryISOCode = strings.ToUpper(strings.TrimSpace(state.run.CountryCode))
	}

	var (
		resp LLMResponseResult
		err  error
	)
	for attempt := 1; attempt <= AnswerMaxAttempts; attempt++ {
		resp, err = j.dfs.FetchLLMResponse(ctx, req)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryablePaidError(err) || attempt == AnswerMaxAttempts {
			break
		}
		if sErr := j.sleepCtx(ctx, RetryBackoff); sErr != nil {
			return sErr
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mn := modelName
		return j.persistObservationFailure(ctx, obs, classifyErrorCode(err), err.Error(), nil, &mn)
	}

	parsed := ParseLLMResponseAnswer(resp.Result)
	resolvedModel := resp.ModelName
	if strings.TrimSpace(resolvedModel) == "" {
		resolvedModel = modelName
	}
	_, persistErr := j.evaluateAndPersistAnswer(ctx, state, obs, prompt, parsed, resp.TaskID, resolvedModel)
	return persistErr
}

func (j *AiVisibilityJob) opportunisticStandardSweep(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) error {
	allObs, err := j.repo.ListRunObservations(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		return err
	}
	obsByID := indexObservations(allObs)
	eligible := filterPendingTasksByStatus(cp.PendingTasks, obsByID, func(o Observation) bool {
		return o.CollectionStatus == CollectionStatusPending
	})
	if len(eligible) == 0 {
		cp.PendingTasks = []PendingTask{}
		return j.saveCheckpoint(ctx, exec, state, cp)
	}

	res, err := j.executeTaskGetSweep(ctx, state, obsByID, eligible, pollModeOpportunistic, false)
	if err != nil {
		return err
	}
	cp.PendingTasks = res.Remaining
	return j.saveCheckpoint(ctx, exec, state, cp)
}

// --- Phase 4: 30-Minute Standard Poll (9 Rounds) ---

func (j *AiVisibilityJob) runPollStandardPhase(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) (jobs.Outcome, bool, error) {
	if len(cp.PendingTasks) == 0 {
		return jobs.Outcome{}, false, nil
	}

	// First entry into poll_standard (StandardPollRound == 0): schedule initial 2m sleep before read-0.
	if cp.StandardPollRound == 0 {
		return j.scheduleNextStandardPollSleep(ctx, exec, state, cp)
	}

	readRound := cp.StandardPollRound - 1
	if readRound >= len(StandardPollIntervals) {
		return jobs.Outcome{}, false, nil
	}

	allowRepost := readRound < len(StandardPollIntervals)-1
	readKey := fmt.Sprintf("read-%d", readRound)

	readRes, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:        readKey,
		Kind:       jobs.StepKindPoll,
		MaxRetries: 2,
	}, func(stepCtx context.Context) (json.RawMessage, error) {
		allObs, oErr := j.repo.ListRunObservations(stepCtx, cp.ProjectID, cp.RunID)
		if oErr != nil {
			return nil, oErr
		}
		obsByID := indexObservations(allObs)
		eligible := filterPendingTasksByStatus(cp.PendingTasks, obsByID, func(o Observation) bool {
			return o.CollectionStatus == CollectionStatusPending
		})
		sweep, sErr := j.executeTaskGetSweep(stepCtx, state, obsByID, eligible, pollModeStandard, allowRepost)
		if sErr != nil {
			return nil, sErr
		}
		evalMode, evalDegraded := state.evalMetaSnapshot()
		raw, mErr := json.Marshal(readStepOutput{
			Remaining:    sweep.Remaining,
			ToRepost:     sweep.ToRepost,
			EvalMode:     evalMode,
			EvalDegraded: evalDegraded,
		})
		if mErr != nil {
			return nil, mErr
		}
		return json.RawMessage(raw), nil
	})
	if err != nil {
		return jobs.Outcome{}, false, err
	}

	var readOut readStepOutput
	if len(bytes.TrimSpace(readRes.Output)) > 0 {
		if uErr := json.Unmarshal(readRes.Output, &readOut); uErr != nil {
			return jobs.Outcome{}, false, uErr
		}
	}
	state.recordEvalMeta(readOut.EvalMode, readOut.EvalDegraded)
	if readOut.Remaining == nil {
		readOut.Remaining = []PendingTask{}
	}

	// Repost retryable upstream backend failures (rounds 0..7, attempts < AnswerMaxAttempts)
	// via repost-<round>-<idx> (StepKindPaidSubmission, MaxRetries: 0).
	repostedAll := make([]PendingTask, 0, len(readOut.ToRepost))
	if allowRepost && len(readOut.ToRepost) > 0 {
		allObs, oErr := j.repo.ListRunObservations(ctx, cp.ProjectID, cp.RunID)
		if oErr != nil {
			return jobs.Outcome{}, false, oErr
		}
		obsByID := indexObservations(allObs)

		priorAttempts := make(map[uuid.UUID]int, len(readOut.ToRepost))
		repostObs := make([]Observation, 0, len(readOut.ToRepost))
		for _, pt := range readOut.ToRepost {
			priorAttempts[pt.ObservationID] = pt.Attempts
			if obs, ok := obsByID[pt.ObservationID]; ok {
				repostObs = append(repostObs, obs)
			}
		}

		grouped := groupObservationsByEngine(repostObs, state.run.EnginesSnapshot)
		repostIdx := 0
		for _, group := range grouped {
			for start := 0; start < len(group.Observations); start += MaxTasksPerPost {
				end := min(start+MaxTasksPerPost, len(group.Observations))
				chunk := group.Observations[start:end]
				repostKey := fmt.Sprintf("repost-%d-%d", readRound, repostIdx)
				repostIdx++

				repostRes, rErr := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
					Key:        repostKey,
					Kind:       jobs.StepKindPaidSubmission,
					MaxRetries: 0,
				}, func(stepCtx context.Context) (json.RawMessage, error) {
					pendingChunk := filterPendingObservations(chunk)
					accepted, pErr := j.postStandardBatch(stepCtx, state, group.Engine, pendingChunk, priorAttempts)
					if pErr != nil {
						return nil, pErr
					}
					raw, mErr := json.Marshal(postStepOutput{Pending: accepted})
					if mErr != nil {
						return nil, mErr
					}
					return json.RawMessage(raw), nil
				})
				if rErr != nil {
					return jobs.Outcome{}, false, rErr
				}

				if len(bytes.TrimSpace(repostRes.Output)) > 0 {
					var out postStepOutput
					if uErr := json.Unmarshal(repostRes.Output, &out); uErr == nil {
						repostedAll = append(repostedAll, out.Pending...)
					}
				}
			}
		}
	}

	nextPending := make([]PendingTask, 0, len(readOut.Remaining)+len(repostedAll))
	nextPending = append(nextPending, readOut.Remaining...)
	nextPending = append(nextPending, repostedAll...)
	cp.PendingTasks = nextPending

	j.refreshAndPublish(ctx, exec, state, *cp, PhasePollStandard, false)

	if len(cp.PendingTasks) == 0 || cp.StandardPollRound >= len(StandardPollIntervals) {
		return jobs.Outcome{}, false, nil
	}
	return j.scheduleNextStandardPollSleep(ctx, exec, state, cp)
}

func (j *AiVisibilityJob) scheduleNextStandardPollSleep(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) (jobs.Outcome, bool, error) {
	round := cp.StandardPollRound
	if round >= len(StandardPollIntervals) || len(cp.PendingTasks) == 0 {
		return jobs.Outcome{}, false, nil
	}
	wakeAt := j.nowUTC().Add(StandardPollIntervals[round])
	cp.Phase = PhasePollStandard
	cp.StandardPollRound = round + 1
	if err := j.saveCheckpoint(ctx, exec, state, cp); err != nil {
		return jobs.Outcome{}, false, err
	}
	j.publishProgress(ctx, exec, state.run, *cp, PhasePollStandard)
	return jobs.Outcome{
		Status:     jobs.StatusSleeping,
		NextPollAt: &wakeAt,
	}, true, nil
}

// --- Phase 5: Initial Finalization (Live completion or 30m elapsed) ---

func (j *AiVisibilityJob) runFinalizeInitialPhase(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) (jobs.Outcome, error) {
	now := j.nowUTC()

	allObs, err := j.repo.ListRunObservations(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		return jobs.Outcome{}, err
	}
	obsByID := indexObservations(allObs)
	// Keep pending tasks still awaiting upstream arrival for 23h late-read backfill.
	cp.PendingTasks = filterPendingTasksByStatus(cp.PendingTasks, obsByID, func(o Observation) bool {
		if o.CollectionStatus == CollectionStatusPending {
			return true
		}
		return o.CollectionStatus == CollectionStatusFailed && o.ErrorCode != nil && *o.ErrorCode == errCodeNotArrived
	})

	if _, err := j.repo.FailPendingObservations(
		ctx,
		cp.RunID,
		errCodeNotArrived,
		"upstream task did not arrive within the 30m standard polling window",
		now,
	); err != nil {
		return jobs.Outcome{}, err
	}

	evalMode, evalDegraded := state.evalMetaSnapshot()
	updatedRun, err := j.repo.RecomputeRunCounts(ctx, cp.RunID, evalMode, evalDegraded, true, now)
	if err != nil {
		return jobs.Outcome{}, err
	}
	state.run = updatedRun

	finalizedAt := now
	cp.InitialFinalizedAt = &finalizedAt
	j.publishProgress(ctx, exec, updatedRun, *cp, PhaseFinalizeInitial)

	if len(cp.PendingTasks) > 0 {
		nextWake := now.Add(LateReadInterval)
		if !nextWake.After(cp.LateReadDeadlineAt) {
			cp.Phase = PhaseLateRead
			cp.LateReadRound = 1
			if err := j.saveCheckpoint(ctx, exec, state, cp); err != nil {
				return jobs.Outcome{}, err
			}
			return jobs.Outcome{
				Status:     jobs.StatusSleeping,
				NextPollAt: &nextWake,
			}, nil
		}
	}

	cp.Phase = PhaseDone
	if err := j.saveCheckpoint(ctx, exec, state, cp); err != nil {
		return jobs.Outcome{}, err
	}
	return finishJobOutcome(updatedRun, *cp), nil
}

// --- Phase 6: 23-Hour Free Late-Read Backfill ---

func (j *AiVisibilityJob) runLateReadPhase(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) (jobs.Outcome, error) {
	if cp.LateReadRound < 1 {
		cp.LateReadRound = 1
	}

	stepKey := fmt.Sprintf("late-read-%d", cp.LateReadRound)
	stepRes, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:        stepKey,
		Kind:       jobs.StepKindPoll,
		MaxRetries: 2,
	}, func(stepCtx context.Context) (json.RawMessage, error) {
		allObs, oErr := j.repo.ListRunObservations(stepCtx, cp.ProjectID, cp.RunID)
		if oErr != nil {
			return nil, oErr
		}
		obsByID := indexObservations(allObs)
		eligible := filterPendingTasksByStatus(cp.PendingTasks, obsByID, func(o Observation) bool {
			return o.CollectionStatus == CollectionStatusFailed && o.ErrorCode != nil && *o.ErrorCode == errCodeNotArrived
		})
		if len(eligible) == 0 {
			raw, _ := json.Marshal(lateReadStepOutput{Remaining: []PendingTask{}})
			return json.RawMessage(raw), nil
		}

		// Strictly free GetTrackingTaskResult bypassing BudgetGuard — zero paid endpoints, zero reposts.
		sweep, sErr := j.executeTaskGetSweep(stepCtx, state, obsByID, eligible, pollModeLateRead, false)
		if sErr != nil {
			return nil, sErr
		}
		evalMode, evalDegraded := state.evalMetaSnapshot()
		raw, mErr := json.Marshal(lateReadStepOutput{
			Remaining:         sweep.Remaining,
			ResolvedCount:     sweep.ResolvedCount,
			TerminalFailCount: sweep.TerminalFailCount,
			EvalMode:          evalMode,
			EvalDegraded:      evalDegraded,
		})
		if mErr != nil {
			return nil, mErr
		}
		return json.RawMessage(raw), nil
	})
	if err != nil {
		return jobs.Outcome{}, err
	}

	var out lateReadStepOutput
	if len(bytes.TrimSpace(stepRes.Output)) > 0 {
		if uErr := json.Unmarshal(stepRes.Output, &out); uErr != nil {
			return jobs.Outcome{}, uErr
		}
	}
	state.recordEvalMeta(out.EvalMode, out.EvalDegraded)
	if out.Remaining == nil {
		out.Remaining = []PendingTask{}
	}
	cp.PendingTasks = out.Remaining

	if out.ResolvedCount > 0 || out.TerminalFailCount > 0 {
		evalMode, evalDegraded := state.evalMetaSnapshot()
		updatedRun, rErr := j.repo.RecomputeRunCounts(ctx, cp.RunID, evalMode, evalDegraded, true, j.nowUTC())
		if rErr != nil {
			return jobs.Outcome{}, rErr
		}
		state.run = updatedRun

		// Clear stale tracker skip reason when a late backfill resolves on the project's latest run.
		if out.ResolvedCount > 0 && updatedRun.Status == RunStatusCompleted {
			if latestRuns, lErr := j.repo.ListRuns(ctx, cp.ProjectID, 1); lErr == nil && len(latestRuns) > 0 && latestRuns[0].ID == updatedRun.ID {
				_ = j.repo.SetTrackerSkipReason(ctx, cp.ProjectID, nil)
			}
		}

		j.publishProgress(ctx, exec, updatedRun, *cp, PhaseLateRead)
	}

	now := j.nowUTC()
	nextWake := now.Add(LateReadInterval)
	if len(cp.PendingTasks) > 0 && !nextWake.After(cp.LateReadDeadlineAt) {
		cp.LateReadRound++
		if err := j.saveCheckpoint(ctx, exec, state, cp); err != nil {
			return jobs.Outcome{}, err
		}
		return jobs.Outcome{
			Status:     jobs.StatusSleeping,
			NextPollAt: &nextWake,
		}, nil
	}

	refreshed, err := j.repo.GetRun(ctx, cp.ProjectID, cp.RunID)
	if err != nil {
		return jobs.Outcome{}, err
	}
	state.run = refreshed
	cp.Phase = PhaseDone
	if err := j.saveCheckpoint(ctx, exec, state, cp); err != nil {
		return jobs.Outcome{}, err
	}
	j.publishProgress(ctx, exec, refreshed, *cp, PhaseDone)
	return finishJobOutcome(refreshed, *cp), nil
}

// --- Shared Free Task-Get Chunked Sweeper (Concurrency 25, >= 1000ms/chunk) ---

type taskGetSweepResult struct {
	Remaining         []PendingTask
	ToRepost          []PendingTask
	ResolvedCount     int
	TerminalFailCount int
}

type singleTaskPollResult struct {
	remaining    *PendingTask
	toRepost     *PendingTask
	resolved     bool
	terminalFail bool
	ctxErr       error
}

func (j *AiVisibilityJob) executeTaskGetSweep(
	ctx context.Context,
	state *runExecState,
	obsByID map[uuid.UUID]Observation,
	tasks []PendingTask,
	mode taskPollMode,
	allowRepost bool,
) (taskGetSweepResult, error) {
	out := taskGetSweepResult{
		Remaining: make([]PendingTask, 0),
		ToRepost:  make([]PendingTask, 0),
	}
	if len(tasks) == 0 {
		return out, nil
	}

	for chunkStart := 0; chunkStart < len(tasks); chunkStart += TaskGetConcurrency {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		chunkEnd := min(chunkStart+TaskGetConcurrency, len(tasks))
		chunk := tasks[chunkStart:chunkEnd]
		chunkStartedAt := j.nowUTC()

		chunkResults := make([]singleTaskPollResult, len(chunk))
		var wg sync.WaitGroup
		for i, pt := range chunk {
			i := i
			pt := pt
			obs, hasObs := obsByID[pt.ObservationID]
			if !hasObs {
				continue
			}
			prompt := state.promptByID[obs.PromptID]
			wg.Add(1)
			go func() {
				defer wg.Done()
				chunkResults[i] = j.pollSingleTask(ctx, state, obs, prompt, pt, mode, allowRepost)
			}()
		}
		wg.Wait()

		for _, r := range chunkResults {
			if r.ctxErr != nil {
				return out, r.ctxErr
			}
			if r.remaining != nil {
				out.Remaining = append(out.Remaining, *r.remaining)
			}
			if r.toRepost != nil {
				out.ToRepost = append(out.ToRepost, *r.toRepost)
			}
			if r.resolved {
				out.ResolvedCount++
			}
			if r.terminalFail {
				out.TerminalFailCount++
			}
		}

		// Enforce TaskGetChunkMinInterval (1000ms) pacing between chunks (<= 1,500 req/min).
		if chunkEnd < len(tasks) {
			elapsed := j.nowUTC().Sub(chunkStartedAt)
			if elapsed < TaskGetChunkMinInterval {
				if err := j.sleepCtx(ctx, TaskGetChunkMinInterval-elapsed); err != nil {
					return out, err
				}
			}
		}
	}

	return out, nil
}

func (j *AiVisibilityJob) pollSingleTask(
	ctx context.Context,
	state *runExecState,
	obs Observation,
	prompt Prompt,
	pt PendingTask,
	mode taskPollMode,
	allowRepost bool,
) singleTaskPollResult {
	outcome, err := j.dfs.GetTrackingTaskResult(ctx, pt.Engine, pt.TaskID)
	if err != nil {
		if ctx.Err() != nil {
			return singleTaskPollResult{ctxErr: ctx.Err()}
		}
		// Transport or transient error on free poll: keep pending, NEVER trigger paid repost.
		ptCopy := pt
		return singleTaskPollResult{remaining: &ptCopy}
	}

	switch outcome.State {
	case TaskOutcomePending:
		ptCopy := pt
		return singleTaskPollResult{remaining: &ptCopy}

	case TaskOutcomeCompleted:
		parsed := parseEngineAnswer(pt.Engine, outcome.Result, outcome.NoResults)
		taskID := strings.TrimSpace(outcome.TaskID)
		if taskID == "" {
			taskID = pt.TaskID
		}
		completed, pErr := j.evaluateAndPersistAnswer(ctx, state, obs, prompt, parsed, taskID, "")
		if pErr != nil {
			if ctx.Err() != nil {
				return singleTaskPollResult{ctxErr: ctx.Err()}
			}
			// Transient DB write error on an already-paid answer: keep pending so the next
			// free poll or late_read sweep recovers it at $0.00.
			ptCopy := pt
			return singleTaskPollResult{remaining: &ptCopy}
		}
		if !completed {
			return singleTaskPollResult{terminalFail: true}
		}
		return singleTaskPollResult{resolved: true}

	default:
		// Upstream task failed. Repost ONLY on explicit retryable upstream backend flake codes
		// during poll_standard rounds 0..7 while attempts < AnswerMaxAttempts.
		if IsRetryableUpstreamCode(outcome.UpstreamStatusCode) && pt.Attempts < AnswerMaxAttempts {
			if mode == pollModeOpportunistic {
				// Defer retryable flake discovered during opportunistic Track C sweep to poll_standard round 0.
				ptCopy := pt
				return singleTaskPollResult{remaining: &ptCopy}
			}
			if mode == pollModeStandard && allowRepost {
				ptCopy := pt
				return singleTaskPollResult{toRepost: &ptCopy}
			}
		}

		errCode := formatUpstreamErrorCode(outcome.UpstreamStatusCode, errCodeUpstreamFailed)
		errMsg := strings.TrimSpace(outcome.StatusMessage)
		if errMsg == "" {
			errMsg = fmt.Sprintf("upstream task failed with status %d", outcome.UpstreamStatusCode)
		}
		taskID := pt.TaskID
		if pErr := j.persistObservationFailure(ctx, obs, errCode, errMsg, &taskID, nil); pErr != nil {
			if ctx.Err() != nil {
				return singleTaskPollResult{ctxErr: ctx.Err()}
			}
			ptCopy := pt
			return singleTaskPollResult{remaining: &ptCopy}
		}
		return singleTaskPollResult{terminalFail: true}
	}
}

// --- Cleaning, Evaluation & Immediate Atomic Persistence ---

func (j *AiVisibilityJob) evaluateAndPersistAnswer(
	ctx context.Context,
	state *runExecState,
	obs Observation,
	prompt Prompt,
	parsed ParsedAnswer,
	taskID string,
	modelNameOverride string,
) (bool, error) {
	var taskIDPtr *string
	if trimmed := strings.TrimSpace(domain.SanitizeNUL(taskID)); trimmed != "" {
		taskIDPtr = &trimmed
	} else {
		taskIDPtr = obs.ExternalTaskID
	}

	modelName := parsed.ModelName
	if modelName == nil {
		if trimmed := strings.TrimSpace(domain.SanitizeNUL(modelNameOverride)); trimmed != "" {
			modelName = &trimmed
		}
	}

	outcomeStatus := parsed.OutcomeStatus
	if outcomeStatus != OutcomeStatusAnswered {
		outcomeStatus = OutcomeStatusNoAnswer
	}

	obsForEval := obs
	obsForEval.CollectionStatus = CollectionStatusCompleted
	obsForEval.OutcomeStatus = &outcomeStatus
	obsForEval.RawAnswerMarkdown = parsed.RawMarkdown
	obsForEval.CleanedAnswerText = parsed.CleanedText

	evalOutcome, evalErr := EvaluateObservation(
		ctx,
		j.registry,
		state.projectDomain,
		state.locale,
		obsForEval,
		prompt.Topic,
		parsed.Sources,
		state.brandSpecs,
	)
	if evalErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		errCode := classifyErrorCode(evalErr)
		if errCode == errCodeUpstreamFailed {
			errCode = errCodeEvaluationFailed
		}
		errMsg := domain.SanitizeNUL(evalErr.Error())
		err := j.repo.PersistObservationEvidence(ctx, ObservationEvidenceInput{
			ProjectID:         obs.ProjectID,
			ObservationID:     obs.ID,
			CollectionStatus:  CollectionStatusFailed,
			OutcomeStatus:     OutcomeStatusFailed,
			ExternalTaskID:    taskIDPtr,
			ModelName:         modelName,
			RawAnswerMarkdown: parsed.RawMarkdown,
			CleanedAnswerText: parsed.CleanedText,
			RawMetadataJSON:   parsed.RawMetadataJSON,
			ErrorCode:         &errCode,
			ErrorMessage:      &errMsg,
			CollectedAt:       j.nowUTC(),
			Sources:           stampSources(obs, parsed.Sources),
			Matches:           []Match{},
		})
		return false, err
	}

	state.recordEvalMeta(evalOutcome.EvaluatorMode, evalOutcome.Meta.Degraded || evalOutcome.SemanticDegraded)

	rawMeta := parsed.RawMetadataJSON
	if len(evalOutcome.SemanticKeywords) > 0 {
		rawMeta = mergeSemanticMetadata(rawMeta, evalOutcome.SemanticKeywords)
	}

	err := j.repo.PersistObservationEvidence(ctx, ObservationEvidenceInput{
		ProjectID:         obs.ProjectID,
		ObservationID:     obs.ID,
		CollectionStatus:  CollectionStatusCompleted,
		OutcomeStatus:     outcomeStatus,
		ExternalTaskID:    taskIDPtr,
		ModelName:         modelName,
		RawAnswerMarkdown: parsed.RawMarkdown,
		CleanedAnswerText: parsed.CleanedText,
		RawMetadataJSON:   rawMeta,
		ErrorCode:         nil,
		ErrorMessage:      nil,
		CollectedAt:       j.nowUTC(),
		Sources:           stampSources(obs, parsed.Sources),
		Matches:           evalOutcome.Matches,
	})
	return err == nil, err
}

func (j *AiVisibilityJob) persistObservationFailure(
	ctx context.Context,
	obs Observation,
	errCode, errMsg string,
	taskID *string,
	modelName *string,
) error {
	code := strings.TrimSpace(domain.SanitizeNUL(errCode))
	if code == "" {
		code = errCodeUpstreamFailed
	}
	msg := truncateRunes(strings.TrimSpace(domain.SanitizeNUL(errMsg)), 2000)
	var msgPtr *string
	if msg != "" {
		msgPtr = &msg
	}
	return j.repo.PersistObservationEvidence(ctx, ObservationEvidenceInput{
		ProjectID:        obs.ProjectID,
		ObservationID:    obs.ID,
		CollectionStatus: CollectionStatusFailed,
		OutcomeStatus:    OutcomeStatusFailed,
		ExternalTaskID:   taskID,
		ModelName:        modelName,
		RawMetadataJSON:  json.RawMessage("{}"),
		ErrorCode:        &code,
		ErrorMessage:     msgPtr,
		CollectedAt:      j.nowUTC(),
		Sources:          []Source{},
		Matches:          []Match{},
	})
}

// --- Progress Publishing, Cancellation & Helpers ---

func (j *AiVisibilityJob) saveCheckpoint(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
) error {
	if state != nil {
		evalMode, evalDegraded := state.evalMetaSnapshot()
		if strings.TrimSpace(evalMode) != "" {
			cp.EvaluatorMode = evalMode
		}
		if evalDegraded {
			cp.EvaluatorDegraded = true
		}
	}
	return exec.SaveCheckpoint(ctx, *cp)
}

func (j *AiVisibilityJob) refreshAndPublish(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp AIVisibilityCheckpoint,
	phase string,
	finalize bool,
) {
	evalMode, evalDegraded := state.evalMetaSnapshot()
	updated, err := j.repo.RecomputeRunCounts(ctx, cp.RunID, evalMode, evalDegraded, finalize, j.nowUTC())
	if err != nil {
		slog.WarnContext(ctx, "ai visibility recompute run counts failed",
			slog.String("run_id", cp.RunID.String()),
			slog.String("phase", phase),
			slog.Bool("finalize", finalize),
			slog.Bool("evaluator_degraded", evalDegraded),
			slog.String("err", err.Error()),
		)
	} else {
		state.run = updated
	}
	runSnap := state.run
	if evalDegraded {
		runSnap.EvaluatorDegraded = true
	}
	j.publishProgress(ctx, exec, runSnap, cp, phase)
}

func (j *AiVisibilityJob) publishProgress(
	ctx context.Context,
	exec *jobs.Execution,
	run Run,
	cp AIVisibilityCheckpoint,
	phase string,
) {
	completed := run.AnsweredCount + run.NoAnswerCount + run.FailedCount
	_ = exec.PublishProgress(ctx, jobs.ProgressUpdate{
		Phase:     phase,
		Completed: completed,
		Total:     run.ExpectedCount,
	})

	if j.events == nil {
		return
	}
	engineCounts := make(map[Engine]EngineRunCounts, len(run.EngineCounts))
	for k, v := range run.EngineCounts {
		engineCounts[k] = v
	}
	j.events.Publish(EventAIVisProgress, ProgressEvent{
		ProjectID:          run.ProjectID,
		RunID:              run.ID,
		JobID:              exec.Job().ID,
		Phase:              phase,
		Status:             run.Status,
		Expected:           run.ExpectedCount,
		Answered:           run.AnsweredCount,
		NoAnswer:           run.NoAnswerCount,
		Failed:             run.FailedCount,
		Pending:            run.PendingCount,
		EngineCounts:       engineCounts,
		LateReadRound:      cp.LateReadRound,
		LateReadDeadlineAt: cp.LateReadDeadlineAt,
		EvaluatorDegraded:  run.EvaluatorDegraded,
		UpdatedAt:          j.nowUTC(),
	})
}

func (j *AiVisibilityJob) isCancelRequested(ctx context.Context, exec *jobs.Execution) (bool, error) {
	if exec == nil {
		return false, nil
	}
	return exec.IsCancelRequested(ctx)
}

func (j *AiVisibilityJob) checkAndHandleCancellation(
	ctx context.Context,
	exec *jobs.Execution,
	run *Run,
	cp *AIVisibilityCheckpoint,
	evalMode string,
	evalDegraded bool,
) (bool, error) {
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	cancelled, err := exec.IsCancelRequested(checkCtx)
	if err != nil || !cancelled {
		return false, nil
	}

	if cp.InitialFinalizedAt == nil && cp.Phase != PhaseLateRead && !isTerminalRunStatus(run.Status) {
		now := j.nowUTC()
		_, _ = j.repo.FailPendingObservations(checkCtx, run.ID, errCodeCancelled, "AI visibility job was cancelled", now)
		if updated, rErr := j.repo.RecomputeRunCounts(checkCtx, run.ID, evalMode, evalDegraded, true, now); rErr == nil {
			*run = updated
		}
		j.publishProgress(checkCtx, exec, *run, *cp, cp.Phase)
	}
	return true, nil
}

func (j *AiVisibilityJob) handlePhaseError(
	ctx context.Context,
	exec *jobs.Execution,
	state *runExecState,
	cp *AIVisibilityCheckpoint,
	phaseErr error,
) (jobs.Outcome, error) {
	evalMode, evalDegraded := state.evalMetaSnapshot()
	if cancelled, _ := j.checkAndHandleCancellation(ctx, exec, &state.run, cp, evalMode, evalDegraded); cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(context.Canceled)
	}
	// On graceful worker shutdown (ctx cancelled without cancel_requested_at), leave run & observations intact
	// so Engine.Shutdown releases the lease cleanly for the next worker to resume from checkpoint_json.
	if errors.Is(phaseErr, context.Canceled) {
		return jobs.Outcome{}, phaseErr
	}
	return jobs.Outcome{}, phaseErr
}

func (j *AiVisibilityJob) loadRunExecState(ctx context.Context, jobID uuid.UUID, run Run, cp AIVisibilityCheckpoint) (*runExecState, error) {
	project, err := j.projects.GetProject(ctx, run.ProjectID)
	if err != nil {
		return nil, err
	}
	tracker, err := j.repo.GetTrackerByProject(ctx, run.ProjectID)
	if err != nil {
		return nil, err
	}
	competitors, err := j.projects.ListCompetitors(ctx, run.ProjectID)
	if err != nil {
		return nil, err
	}
	prompts, err := j.repo.ListPrompts(ctx, run.TrackerID, true)
	if err != nil {
		return nil, err
	}
	promptByID := make(map[uuid.UUID]Prompt, len(prompts))
	for _, p := range prompts {
		promptByID[p.ID] = p
	}

	targetBrand := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, tracker)
	brandSpecs := ResolveBrandSpecs(project, tracker, competitors)

	evalMode := strings.TrimSpace(run.EvaluatorMode)
	if cpMode := strings.TrimSpace(cp.EvaluatorMode); cpMode != "" {
		evalMode = cpMode
	}
	evalDegraded := run.EvaluatorDegraded || cp.EvaluatorDegraded

	return &runExecState{
		jobID:         jobID,
		run:           run,
		project:       project,
		tracker:       tracker,
		projectDomain: targetBrand.Domain,
		locale:        formatRunLocale(run.LanguageCode, run.CountryCode),
		brandSpecs:    brandSpecs,
		promptByID:    promptByID,
		evalMode:      evalMode,
		evalDegraded:  evalDegraded,
	}, nil
}

func finishJobOutcome(run Run, cp AIVisibilityCheckpoint) jobs.Outcome {
	jobStatus := jobs.StatusCompleted
	if run.Status != RunStatusCompleted {
		jobStatus = jobs.StatusPartial
	}
	runID := run.ID
	raw, _ := json.Marshal(jobSummary{
		RunID:         &runID,
		Status:        run.Status,
		Expected:      run.ExpectedCount,
		Answered:      run.AnsweredCount,
		NoAnswer:      run.NoAnswerCount,
		Failed:        run.FailedCount,
		Pending:       run.PendingCount,
		LateReadRound: cp.LateReadRound,
	})
	return jobs.Outcome{
		Status:  jobStatus,
		Summary: json.RawMessage(raw),
	}
}

func isTerminalRunStatus(status string) bool {
	return status == RunStatusCompleted || status == RunStatusPartial || status == RunStatusFailed
}

func partitionObservationsByTrack(obs []Observation, pendingOnly bool) (trackAB, trackC []Observation) {
	for _, o := range obs {
		if pendingOnly && o.CollectionStatus != CollectionStatusPending {
			continue
		}
		switch EngineTrack(o.Engine) {
		case "track_a", "track_b":
			trackAB = append(trackAB, o)
		case "track_c":
			trackC = append(trackC, o)
		}
	}
	return trackAB, trackC
}

type engineObsGroup struct {
	Engine       Engine
	Observations []Observation
}

func groupObservationsByEngine(obs []Observation, snapshot []Engine) []engineObsGroup {
	byEngine := make(map[Engine][]Observation)
	for _, o := range obs {
		byEngine[o.Engine] = append(byEngine[o.Engine], o)
	}

	seen := make(map[Engine]bool, len(byEngine))
	out := make([]engineObsGroup, 0, len(byEngine))
	for _, eng := range snapshot {
		if list := byEngine[eng]; len(list) > 0 && !seen[eng] {
			seen[eng] = true
			out = append(out, engineObsGroup{Engine: eng, Observations: list})
		}
	}
	for _, eng := range AllEngines() {
		if list := byEngine[eng]; len(list) > 0 && !seen[eng] {
			seen[eng] = true
			out = append(out, engineObsGroup{Engine: eng, Observations: list})
		}
	}
	return out
}

func indexObservations(obs []Observation) map[uuid.UUID]Observation {
	m := make(map[uuid.UUID]Observation, len(obs))
	for _, o := range obs {
		m[o.ID] = o
	}
	return m
}

func filterPendingObservations(obs []Observation) []Observation {
	out := make([]Observation, 0, len(obs))
	for _, o := range obs {
		if o.CollectionStatus == CollectionStatusPending {
			out = append(out, o)
		}
	}
	return out
}

func filterPendingTasksByStatus(tasks []PendingTask, obsByID map[uuid.UUID]Observation, keep func(Observation) bool) []PendingTask {
	out := make([]PendingTask, 0, len(tasks))
	for _, pt := range tasks {
		obs, ok := obsByID[pt.ObservationID]
		if !ok {
			continue
		}
		if keep(obs) {
			out = append(out, pt)
		}
	}
	return out
}

func mergePendingTasks(existing, added []PendingTask, obsByID map[uuid.UUID]Observation) []PendingTask {
	seen := make(map[uuid.UUID]bool, len(existing)+len(added))
	out := make([]PendingTask, 0, len(existing)+len(added))
	for _, pt := range existing {
		if !seen[pt.ObservationID] {
			seen[pt.ObservationID] = true
			out = append(out, pt)
		}
	}
	for _, pt := range added {
		if seen[pt.ObservationID] {
			continue
		}
		if obs, ok := obsByID[pt.ObservationID]; ok && obs.CollectionStatus != CollectionStatusPending {
			continue
		}
		seen[pt.ObservationID] = true
		out = append(out, pt)
	}
	return out
}

func hasNotArrivedPendingTasks(obsList []Observation, pending []PendingTask) bool {
	if len(pending) == 0 {
		return false
	}
	byID := indexObservations(obsList)
	for _, pt := range pending {
		if o, ok := byID[pt.ObservationID]; ok && o.CollectionStatus == CollectionStatusFailed && o.ErrorCode != nil && *o.ErrorCode == errCodeNotArrived {
			return true
		}
	}
	return false
}

func parseEngineAnswer(engine Engine, raw json.RawMessage, noResults bool) ParsedAnswer {
	if noResults || len(bytes.TrimSpace(raw)) == 0 {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			Sources:         []Source{},
			RawMetadataJSON: json.RawMessage("{}"),
		}
	}
	switch EngineTrack(engine) {
	case "track_a":
		return ParseLLMScraperAnswer(raw)
	case "track_b":
		return ParseAIOverviewAnswer(raw)
	case "track_c":
		return ParseLLMResponseAnswer(raw)
	default:
		return ParseLLMScraperAnswer(raw)
	}
}

func stampSources(obs Observation, in []Source) []Source {
	if len(in) == 0 {
		return []Source{}
	}
	out := make([]Source, len(in))
	for i, s := range in {
		if s.ID == uuid.Nil {
			s.ID = uuid.New()
		}
		s.ProjectID = obs.ProjectID
		s.ObservationID = obs.ID
		out[i] = s
	}
	return out
}

func mergeSemanticMetadata(rawMeta json.RawMessage, keywords []string) json.RawMessage {
	obj := map[string]any{}
	cleaned := bytes.TrimSpace(domain.SanitizeNULJSON(rawMeta))
	if len(cleaned) > 0 && cleaned[0] == '{' {
		_ = json.Unmarshal(cleaned, &obj)
	}
	obj["semantic"] = map[string]any{
		"keywords": keywords,
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return sanitizeMetadataObject(rawMeta)
	}
	return sanitizeMetadataObject(json.RawMessage(b))
}

func formatRunLocale(lang, country string) string {
	l := strings.TrimSpace(domain.SanitizeNUL(lang))
	c := strings.ToUpper(strings.TrimSpace(domain.SanitizeNUL(country)))
	if l != "" && c != "" {
		return l + "-" + c
	}
	if l != "" {
		return l
	}
	return c
}

func formatUpstreamErrorCode(statusCode int, fallback string) string {
	if statusCode > 0 {
		return fmt.Sprintf("UPSTREAM_%d", statusCode)
	}
	return fallback
}

func extractUpstreamStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var charged *ChargedUpstreamError
	if errors.As(err, &charged) && charged != nil {
		if !charged.ParseError && !charged.IsInvalidField && charged.UpstreamStatusCode > 0 {
			return charged.UpstreamStatusCode, true
		}
		return 0, false
	}
	if errors.Is(err, domain.ErrExternalUnavailable) {
		if m := upstreamStatusCodeRe.FindStringSubmatch(err.Error()); len(m) == 2 {
			if code, pErr := strconv.Atoi(m[1]); pErr == nil && code > 0 {
				return code, true
			}
		}
	}
	return 0, false
}

func isRetryablePaidError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrInvalidModelName) ||
		errors.Is(err, domain.ErrExternalNotConfigured) ||
		errors.Is(err, domain.ErrExternalAuth) ||
		errors.Is(err, domain.ErrExternalBalance) ||
		errors.Is(err, domain.ErrValidation) {
		return false
	}
	code, ok := extractUpstreamStatusCode(err)
	return ok && IsRetryableUpstreamCode(code)
}

func classifyErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var aiErr *AiVisibilityError
	if errors.As(err, &aiErr) && strings.TrimSpace(aiErr.Code) != "" {
		return aiErr.Code
	}
	if code, ok := extractUpstreamStatusCode(err); ok {
		return fmt.Sprintf("UPSTREAM_%d", code)
	}
	switch {
	case errors.Is(err, domain.ErrInvalidModelName):
		return CodeInvalidModelName
	case errors.Is(err, domain.ErrBudgetExceeded):
		return CodeCostLimitExceeded
	case errors.Is(err, domain.ErrExternalNotConfigured):
		return CodeProviderNotConfigured
	case errors.Is(err, domain.ErrExternalAuth):
		return "EXTERNAL_AUTH"
	case errors.Is(err, domain.ErrExternalBalance):
		return "EXTERNAL_BALANCE"
	case errors.Is(err, domain.ErrExternalRateLimited):
		return "EXTERNAL_RATE_LIMITED"
	case errors.Is(err, domain.ErrRemoteUnavailable):
		return CodeEvaluatorUnavailable
	case errors.Is(err, domain.ErrExternalUnavailable):
		return "EXTERNAL_UNAVAILABLE"
	default:
		return errCodeUpstreamFailed
	}
}
