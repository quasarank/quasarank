package rank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

// NewService returns the rank tracking service over opts (D7).
func NewService(opts ServiceOptions) Service {
	return newService(opts)
}

var _ Service = (*service)(nil)

// placeholderKeyword prices each of EstimateRequest.AdditionalKeywordCount as a plain,
// operator-free query.
const placeholderKeyword = "keyword"

// defaultListRuns and maxListRuns bound ListRuns (Spec 4.1: default 20, max 100).
const (
	defaultListRuns = 20
	maxListRuns     = 100
)

// EstimateRequest prices a check of the tracked keywords plus AdditionalKeywords (or
// AdditionalKeywordCount placeholders), or of the KeywordIDs subset.
type EstimateRequest struct {
	AdditionalKeywords     []string    `json:"additional_keywords,omitempty"`
	AdditionalKeywordCount int         `json:"additional_keyword_count,omitempty"`
	KeywordIDs             []uuid.UUID `json:"keyword_ids,omitempty"`
}

// TriggerRunRequest starts a manual check of every tracked keyword or of a subset.
type TriggerRunRequest struct {
	KeywordIDs []uuid.UUID `json:"keyword_ids,omitempty"`
	MaxCostUSD *float64    `json:"max_cost_usd,omitempty"`
}

// TriggerRunResult reports the run and job a trigger created.
type TriggerRunResult struct {
	OK               bool      `json:"ok"`
	RunID            uuid.UUID `json:"run_id"`
	JobID            uuid.UUID `json:"job_id"`
	EstimatedCostUSD float64   `json:"estimated_cost_usd"`
}

// ActiveRunConflictError reports the active run that blocks a new trigger (D13). It
// unwraps to domain.ErrConflict.
type ActiveRunConflictError struct {
	RunID uuid.UUID
}

func (e *ActiveRunConflictError) Error() string {
	return fmt.Sprintf("%v: rank check run %s is already active for this tracker", domain.ErrConflict, e.RunID)
}

// Unwrap returns domain.ErrConflict.
func (e *ActiveRunConflictError) Unwrap() error {
	return domain.ErrConflict
}

// RunStatus is a run plus its freshness diagnostics (Spec 3.4).
type RunStatus struct {
	ID                  uuid.UUID  `json:"id"`
	JobID               *uuid.UUID `json:"job_id"`
	Trigger             string     `json:"trigger"`
	Status              string     `json:"status"`
	KeywordsTotal       int        `json:"keywords_total"`
	KeywordsChecked     int        `json:"keywords_checked"`
	KeywordCount        int        `json:"keyword_count"`
	EstimatedCostUSD    float64    `json:"estimated_cost_usd"`
	ActualCostUSD       float64    `json:"actual_cost_usd"`
	ErrorMessage        *string    `json:"error_message"`
	StartedAt           time.Time  `json:"started_at"`
	CompletedAt         *time.Time `json:"completed_at"`
	LastSuccessfulRunAt *time.Time `json:"last_successful_run_at"`
	LastRunCompletedAt  *time.Time `json:"last_run_completed_at"`
	LastRunIncomplete   bool       `json:"last_run_incomplete"`
	IsDelayed           bool       `json:"is_delayed"`
	MaybeStale          bool       `json:"maybe_stale"`
	StaleReason         *string    `json:"stale_reason"`
}

// ---------------------------------------------------------------------------
// Estimate and trigger
// ---------------------------------------------------------------------------

// EstimateCost prices a worst-case check of the tracked keywords (or the KeywordIDs
// subset) plus the additional keywords, on the config's devices, depth and interval.
func (s *service) EstimateCost(ctx context.Context, projectID, configID uuid.UUID, req EstimateRequest) (CostEstimate, error) {
	cfg, err := s.activeConfig(ctx, projectID, configID)
	if err != nil {
		return CostEstimate{}, err
	}
	if req.AdditionalKeywordCount < 0 || req.AdditionalKeywordCount > MaxKeywordsPerConfig || len(req.AdditionalKeywords) > MaxKeywordsPerConfig {
		return CostEstimate{}, fmt.Errorf("%w: additional keywords must number 0..%d", domain.ErrValidation, MaxKeywordsPerConfig)
	}
	kws, err := s.runKeywords(ctx, cfg.ID, req.KeywordIDs)
	if err != nil {
		return CostEstimate{}, err
	}
	texts := keywordTexts(kws)
	for _, raw := range req.AdditionalKeywords {
		if kw := strings.TrimSpace(domain.SanitizeNUL(raw)); kw != "" {
			texts = append(texts, kw)
		}
	}
	for range req.AdditionalKeywordCount {
		texts = append(texts, placeholderKeyword)
	}
	return EstimateCostUSD(texts, cfg.Devices, cfg.SERPDepth, cfg.ScheduleInterval)
}

// TriggerRun starts a manual check. It reconciles a stale active run, prices the
// keywords, runs the three budget guards (a daily-headroom refusal also records the
// budget_exceeded skip reason and creates no run), creates the run, enqueues the
// rank_check job and links it. An active run gives *ActiveRunConflictError.
func (s *service) TriggerRun(ctx context.Context, projectID, configID uuid.UUID, req TriggerRunRequest) (TriggerRunResult, error) {
	cfg, err := s.activeConfig(ctx, projectID, configID)
	if err != nil {
		return TriggerRunResult{}, err
	}
	if err := reconcileActiveRun(ctx, s.repo, s.now(), cfg.ID); err != nil {
		return TriggerRunResult{}, err
	}
	kws, err := s.runKeywords(ctx, cfg.ID, req.KeywordIDs)
	if err != nil {
		return TriggerRunResult{}, err
	}
	if len(kws) == 0 {
		return TriggerRunResult{}, fmt.Errorf("%w: rank tracker has no keywords to check", domain.ErrValidation)
	}
	est, err := EstimateCostUSD(keywordTexts(kws), cfg.Devices, cfg.SERPDepth, cfg.ScheduleInterval)
	if err != nil {
		return TriggerRunResult{}, err
	}
	if err := EnforceBudgetGuards(ctx, s.budget, projectID, est, req.MaxCostUSD); err != nil {
		if errors.Is(err, domain.ErrBudgetExceeded) {
			reason := SkipBudgetExceeded
			if skipErr := s.repo.SetSkipReason(ctx, cfg.ID, &reason); skipErr != nil {
				s.logger.Warn("rank: recording budget skip reason failed", "config_id", cfg.ID, "error", skipErr)
			}
		}
		return TriggerRunResult{}, err
	}

	subset := len(req.KeywordIDs) > 0
	run, err := s.repo.TryCreateRun(ctx, Run{
		ConfigID:         cfg.ID,
		ProjectID:        projectID,
		Trigger:          TriggerManual,
		Status:           RunPending,
		KeywordsTotal:    len(kws),
		IsSubsetRun:      subset,
		EstimatedCostUSD: est.EstimatedCostUSD,
		StartedAt:        s.now(),
	})
	if errors.Is(err, domain.ErrConflict) {
		active, getErr := s.repo.GetActiveRun(ctx, cfg.ID)
		if getErr != nil {
			return TriggerRunResult{}, getErr
		}
		if active != nil {
			return TriggerRunResult{}, &ActiveRunConflictError{RunID: active.Run.ID}
		}
		return TriggerRunResult{}, err
	}
	if err != nil {
		return TriggerRunResult{}, err
	}

	payload := RankCheckPayload{
		ConfigID:   cfg.ID,
		ProjectID:  projectID,
		RunID:      &run.ID,
		Trigger:    TriggerManual,
		MaxCostUSD: req.MaxCostUSD,
	}
	if subset {
		for _, k := range kws {
			payload.KeywordIDs = append(payload.KeywordIDs, k.ID)
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return TriggerRunResult{}, s.failNewRun(ctx, run.ID, "Could not encode the rank check job payload.", err)
	}
	job, err := s.jobs.Enqueue(ctx, jobs.EnqueueRequest{ProjectID: &projectID, JobType: JobTypeRankCheck, Payload: raw})
	if err != nil {
		return TriggerRunResult{}, s.failNewRun(ctx, run.ID, "Could not enqueue the rank check job.", fmt.Errorf("enqueue rank check job: %w", err))
	}
	if err := s.repo.AttachRunJob(ctx, run.ID, job.ID); err != nil {
		return TriggerRunResult{}, s.failNewRun(ctx, run.ID, "Could not link the rank check job to its run.", err)
	}
	return TriggerRunResult{OK: true, RunID: run.ID, JobID: job.ID, EstimatedCostUSD: RoundCostUSD(est.EstimatedCostUSD)}, nil
}

// failNewRun closes a run TriggerRun just created as failed, with completed_at from
// the service clock, and returns cause. The transition ignores the request's
// cancellation, so a disconnected caller never leaves the run blocking the tracker.
func (s *service) failNewRun(ctx context.Context, runID uuid.UUID, message string, cause error) error {
	now := s.now()
	if _, err := s.repo.TransitionRun(context.WithoutCancel(ctx), runID, RunUpdate{Status: RunFailed, ErrorMessage: &message, CompletedAt: &now}); err != nil {
		s.logger.Warn("rank: failing an unstarted run failed", "run_id", runID, "error", err)
	}
	return cause
}

// activeConfig loads the project-scoped config and refuses an archived one (D24).
func (s *service) activeConfig(ctx context.Context, projectID, configID uuid.UUID) (Config, error) {
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return Config{}, err
	}
	if !cfg.IsActive {
		return Config{}, fmt.Errorf("%w: rank tracker is archived; reactivate it before checking rankings", domain.ErrValidation)
	}
	return cfg, nil
}

// runKeywords returns the keywords a check covers: the subset ids, each of which must
// belong to the config (domain.ErrNotFound otherwise), or every tracked keyword.
func (s *service) runKeywords(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]Keyword, error) {
	if len(ids) > 0 {
		return s.keywordsInConfig(ctx, configID, ids)
	}
	return s.repo.ListKeywords(ctx, configID)
}

func keywordTexts(kws []Keyword) []string {
	out := make([]string, len(kws))
	for i, k := range kws {
		out[i] = k.Keyword
	}
	return out
}

// ---------------------------------------------------------------------------
// Reconciliation (Spec 3.3)
// ---------------------------------------------------------------------------

// ReconcileActiveRun closes the config's active run when its job is gone or stuck.
func (s *service) ReconcileActiveRun(ctx context.Context, configID uuid.UUID) error {
	return reconcileActiveRun(ctx, s.repo, s.now(), configID)
}

// reconcileActiveRun closes the config's active run when staleRunVerdict says so. Job
// status comes only from the GetActiveRun LEFT JOIN (A30-4). The terminal transition
// writes completed_at = now and a diagnostic error_message, and never touches
// last_successful_run_at. The service and the rank_check job share it.
func reconcileActiveRun(ctx context.Context, repo Repository, now time.Time, configID uuid.UUID) error {
	active, err := repo.GetActiveRun(ctx, configID)
	if err != nil || active == nil {
		return err
	}
	status, reason := staleRunVerdict(active, now)
	if status == "" {
		return nil
	}
	_, err = repo.TransitionRun(ctx, active.Run.ID, RunUpdate{Status: status, ErrorMessage: &reason, CompletedAt: &now})
	return err
}

// staleRunVerdict returns the terminal status and reason for an active run that must
// be closed, or "" when it may keep running:
//   - its job reached a terminal state: cancelled for a cancelled job, else failed;
//   - it has no job and is OrphanRunReconcileWindow old (never enqueued, or the job row
//     was deleted, which nulls job_id through ON DELETE SET NULL; R30-F5);
//   - it is StuckRunTimeout old, whatever its job is doing.
func staleRunVerdict(st *ActiveRunState, now time.Time) (string, string) {
	age := now.Sub(st.Run.StartedAt)
	switch {
	case st.JobStatus != nil && jobs.Status(*st.JobStatus).IsTerminal():
		if jobs.Status(*st.JobStatus) == jobs.StatusCancelled {
			return RunCancelled, "The rank check job was cancelled before the run finished."
		}
		return RunFailed, fmt.Sprintf("The rank check job ended with status %s before the run finished.", *st.JobStatus)
	case st.Run.JobID == nil && age >= OrphanRunReconcileWindow:
		return RunFailed, fmt.Sprintf("The rank check job is missing: the run had no linked job for %dm (the job row was deleted or never enqueued).",
			int(OrphanRunReconcileWindow.Minutes()))
	case age >= StuckRunTimeout:
		return RunFailed, fmt.Sprintf("The rank check run did not finish within the %dh limit.", int(StuckRunTimeout.Hours()))
	}
	return "", ""
}

// reconcileBestEffort reconciles before a read and logs, rather than returns, a failure.
func (s *service) reconcileBestEffort(ctx context.Context, configID uuid.UUID) {
	if err := reconcileActiveRun(ctx, s.repo, s.now(), configID); err != nil {
		s.logger.Warn("rank: best-effort run reconciliation failed", "config_id", configID, "error", err)
	}
}

// ---------------------------------------------------------------------------
// Run status reads (Spec 3.4)
// ---------------------------------------------------------------------------

// GetLatestRun reconciles best-effort, then returns the newest run of any status with
// its diagnostics, or nil when the tracker has never run.
func (s *service) GetLatestRun(ctx context.Context, projectID, configID uuid.UUID) (*RunStatus, error) {
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return nil, err
	}
	s.reconcileBestEffort(ctx, cfg.ID)
	return s.latestRunStatus(ctx, cfg)
}

// ListRuns returns the newest runs of any status (limit 1..100; 0 means 20), each
// with the tracker's shared diagnostics.
func (s *service) ListRuns(ctx context.Context, projectID, configID uuid.UUID, limit int) ([]RunStatus, error) {
	if limit == 0 {
		limit = defaultListRuns
	}
	if limit < 1 || limit > maxListRuns {
		return nil, fmt.Errorf("%w: limit must be 1..%d, got %d", domain.ErrValidation, maxListRuns, limit)
	}
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return nil, err
	}
	runs, err := s.repo.ListRuns(ctx, cfg.ID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]RunStatus, 0, len(runs))
	if len(runs) == 0 {
		return out, nil
	}
	now := s.now()
	fresh, err := s.loadRunFreshness(ctx, cfg, now)
	if err != nil {
		return nil, err
	}
	for i, run := range runs {
		out = append(out, fresh.status(run, now, i == 0))
	}
	return out, nil
}

// latestRunStatus returns the newest run with its diagnostics, or nil.
func (s *service) latestRunStatus(ctx context.Context, cfg Config) (*RunStatus, error) {
	run, err := s.repo.GetLatestRun(ctx, cfg.ID)
	if err != nil || run == nil {
		return nil, err
	}
	now := s.now()
	fresh, err := s.loadRunFreshness(ctx, cfg, now)
	if err != nil {
		return nil, err
	}
	st := fresh.status(*run, now, true)
	return &st, nil
}

// runFreshness holds the tracker-wide facts every RunStatus of one read shares.
type runFreshness struct {
	keywordCount int
	// lastSuccess is max(config.last_successful_run_at, newest finished snapshot), so a
	// newer failed run never hides the last valid data.
	lastSuccess    *time.Time
	lastCompleted  *time.Time
	lastIncomplete bool
	active         *ActiveRunState
	// scheduleOverdue: no run is active, the linked schedule is enabled, and its next
	// fire is at least DelayedNoticeAfter in the past (D24).
	scheduleOverdue bool
}

func (s *service) loadRunFreshness(ctx context.Context, cfg Config, now time.Time) (runFreshness, error) {
	count, err := s.repo.CountKeywords(ctx, cfg.ID)
	if err != nil {
		return runFreshness{}, err
	}
	newest, err := s.repo.GetNewestSnapshotAt(ctx, cfg.ID)
	if err != nil {
		return runFreshness{}, err
	}
	finished, err := s.repo.GetLatestFinishedRun(ctx, cfg.ID)
	if err != nil {
		return runFreshness{}, err
	}
	active, err := s.repo.GetActiveRun(ctx, cfg.ID)
	if err != nil {
		return runFreshness{}, err
	}
	f := runFreshness{keywordCount: count, lastSuccess: laterTime(cfg.LastSuccessfulRunAt, newest), active: active}
	if finished != nil {
		f.lastCompleted = finished.CompletedAt
		f.lastIncomplete = finished.Status == RunPartial
	}
	// The schedule row, not the config's copied next_check_at, is the source of truth:
	// the scheduler advances next_run_at on every fire.
	if active == nil && cfg.IsActive && cfg.ScheduleID != nil {
		sched, err := s.schedules.GetSchedule(ctx, *cfg.ScheduleID)
		switch {
		case errors.Is(err, domain.ErrNotFound):
		case err != nil:
			return runFreshness{}, err
		default:
			f.scheduleOverdue = sched.Enabled && !now.Before(sched.NextRunAt.Add(DelayedNoticeAfter))
		}
	}
	return f, nil
}

// status builds the RunStatus of run. latest marks the tracker's newest run, the only
// one the overdue-schedule diagnostic applies to.
func (f runFreshness) status(run Run, now time.Time, latest bool) RunStatus {
	st := RunStatus{
		ID:                  run.ID,
		JobID:               run.JobID,
		Trigger:             run.Trigger,
		Status:              run.Status,
		KeywordsTotal:       run.KeywordsTotal,
		KeywordsChecked:     run.KeywordsChecked,
		KeywordCount:        f.keywordCount,
		EstimatedCostUSD:    run.EstimatedCostUSD,
		ActualCostUSD:       run.ActualCostUSD,
		ErrorMessage:        run.ErrorMessage,
		StartedAt:           run.StartedAt,
		CompletedAt:         run.CompletedAt,
		LastSuccessfulRunAt: f.lastSuccess,
		LastRunCompletedAt:  f.lastCompleted,
		LastRunIncomplete:   f.lastIncomplete,
	}
	var reasons []string
	if !IsTerminalRunStatus(run.Status) {
		// Provisional errors stay hidden until the run is finalized.
		st.ErrorMessage = nil
		if run.KeywordsChecked == 0 && now.Sub(run.StartedAt) >= DelayedNoticeAfter {
			st.IsDelayed = true
			reasons = append(reasons, fmt.Sprintf("No keywords have been checked %dm after the run started.", int(DelayedNoticeAfter.Minutes())))
		}
		if f.active != nil && f.active.Run.ID == run.ID && f.active.JobStatus != nil {
			switch jobs.Status(*f.active.JobStatus) {
			case jobs.StatusSleeping:
				if next := f.active.JobNextPollAt; next != nil && !next.After(now.Add(-StalePollGrace)) {
					reasons = append(reasons, fmt.Sprintf("The rank check job is more than %dm overdue for its next poll.", int(StalePollGrace.Minutes())))
				}
			case jobs.StatusRunning, jobs.StatusFinalizing:
				if lease := f.active.JobLeaseExpiresAt; lease != nil && lease.Before(now) {
					reasons = append(reasons, "The rank check job's worker lease has expired.")
				}
			}
		}
	} else if latest && f.scheduleOverdue {
		reasons = append(reasons, fmt.Sprintf("The scheduled rank check is more than %dm overdue.", int(DelayedNoticeAfter.Minutes())))
	}
	if len(reasons) > 0 {
		st.MaybeStale = true
		reason := strings.Join(reasons, " ")
		st.StaleReason = &reason
	}
	return st
}

// laterTime returns the later of two optional instants.
func laterTime(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil || !b.After(*a):
		return a
	}
	return b
}
