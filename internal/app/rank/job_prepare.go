package rank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

// ---------------------------------------------------------------------------
// Phase 0: prepare (Spec 3.3, step_key "prepare")
// ---------------------------------------------------------------------------

// Ends of the prepare step other than proceeding to r1_post.
const (
	prepareCompleted = "completed" // job completes: skipped, archived or run already closed
	prepareFailed    = "failed"    // run failed: the job fails without retry (D10)
)

// prepareResult is the cached output of the prepare step: the checkpoint that opens
// r1_post, or how the job ends without posting. It is replayed verbatim if the job
// re-runs after the step completed, so it carries everything Execute needs.
type prepareResult struct {
	Checkpoint RankCheckCheckpoint `json:"checkpoint"`
	End        string              `json:"end,omitempty"`
	// RunClosed reports that prepare moved the run to failed, so rank.progress "failed"
	// is published.
	RunClosed bool `json:"run_closed,omitempty"`
	// Message and BudgetRefused rebuild the NonRetryable error of a prepareFailed end.
	Message       string `json:"message,omitempty"`
	BudgetRefused bool   `json:"budget_refused,omitempty"`
}

// failure is the NonRetryable job error of a prepareFailed end.
func (r prepareResult) failure() error {
	sentinel := domain.ErrValidation
	if r.BudgetRefused {
		sentinel = domain.ErrBudgetExceeded
	}
	return jobs.NonRetryable(fmt.Errorf("%w: rank check run %s failed: %s", sentinel, r.Checkpoint.RunID, r.Message))
}

// prepare runs Phase 0 as the "prepare" step (StepKindGeneral, MaxRetries 2), then saves
// the r1_post checkpoint and publishes rank.progress "prepare".
func (j *RankCheckJob) prepare(ctx context.Context, exec *jobs.Execution, payload RankCheckPayload, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	jobID := exec.Job().ID
	step, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{Key: phasePrepare, Kind: jobs.StepKindGeneral, MaxRetries: 2},
		func(ctx context.Context) (json.RawMessage, error) {
			res, err := j.runPrepare(ctx, jobID, payload, *cp)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		})
	if err != nil {
		return nil, err
	}
	var res prepareResult
	if err := json.Unmarshal(step.Output, &res); err != nil {
		return nil, jobs.NonRetryable(fmt.Errorf("%w: decode rank_check prepare output: %v", domain.ErrValidation, err))
	}
	*cp = res.Checkpoint
	if res.RunClosed {
		j.publish(exec, cp, progressFailed, 0, nil)
	}
	switch res.End {
	case prepareCompleted:
		return &jobs.Outcome{Status: jobs.StatusCompleted}, nil
	case prepareFailed:
		return nil, res.failure()
	}
	if err := exec.SaveCheckpoint(ctx, cp); err != nil {
		return nil, err
	}
	j.publish(exec, cp, phasePrepare, 0, nil)
	return nil, nil
}

// runPrepare is the prepare step body (Spec 3.3 Phase 0 steps 1-6).
func (j *RankCheckJob) runPrepare(ctx context.Context, jobID uuid.UUID, payload RankCheckPayload, cp RankCheckCheckpoint) (prepareResult, error) {
	now := j.now()
	cfg, err := j.repo.GetConfig(ctx, payload.ProjectID, payload.ConfigID)
	if err != nil {
		return prepareResult{}, err
	}
	if err := reconcileActiveRun(ctx, j.repo, now, cfg.ID); err != nil {
		return prepareResult{}, err
	}

	cp.Trigger = payload.Trigger
	if cp.Trigger == "" {
		cp.Trigger = TriggerManual
		if payload.RunID == nil {
			cp.Trigger = TriggerScheduled
		}
	}
	if payload.RunID != nil {
		cp.RunID = *payload.RunID
	} else {
		run, err := j.openScheduledRun(ctx, jobID, cfg, cp.Trigger, now)
		if err != nil {
			return prepareResult{}, err
		}
		if run == nil {
			j.setSkipReason(ctx, cfg.ID, SkipActiveJobInFlight)
			return prepareResult{Checkpoint: cp, End: prepareCompleted}, nil
		}
		cp.RunID = run.ID
	}
	cp.Domain = cfg.Domain
	cp.LocationCode = cfg.LocationCode
	cp.LanguageCode = cfg.LanguageCode
	cp.LocationName = cfg.LocationName
	cp.Devices = cfg.Devices
	cp.SERPDepth = cfg.SERPDepth

	if !cfg.IsActive {
		return j.failPreparedRun(ctx, cp, now, "Config has been archived", prepareCompleted, false)
	}
	// Guarded pending/running -> running: 0 rows means the run was already closed (for
	// example by TriggerRun's attach-failure path), so the job ends with no vendor call.
	moved, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{Status: RunRunning})
	if err != nil {
		return prepareResult{}, err
	}
	if !moved {
		return prepareResult{Checkpoint: cp, End: prepareCompleted}, nil
	}

	var kws []Keyword
	if len(payload.KeywordIDs) > 0 {
		kws, err = j.repo.GetKeywordsByIDs(ctx, cfg.ID, payload.KeywordIDs)
	} else {
		kws, err = j.repo.ListKeywords(ctx, cfg.ID)
	}
	if err != nil {
		return prepareResult{}, err
	}
	if len(kws) == 0 {
		if cp.Trigger == TriggerScheduled {
			j.setSkipReason(ctx, cfg.ID, SkipNoKeywords)
		}
		return j.failPreparedRun(ctx, cp, now, "No keywords to track", prepareFailed, false)
	}

	// Re-price the reloaded keywords, closing the race with keyword additions since the
	// trigger, and run the shared fail-closed guards before any paid submission.
	est, err := EstimateCostUSD(keywordTexts(kws), cfg.Devices, cfg.SERPDepth, cfg.ScheduleInterval)
	if err != nil {
		return prepareResult{}, err
	}
	if err := EnforceBudgetGuards(ctx, j.budget, cfg.ProjectID, est, payload.MaxCostUSD); err != nil {
		overBudget := errors.Is(err, domain.ErrBudgetExceeded)
		if !overBudget && !errors.Is(err, domain.ErrValidation) {
			return prepareResult{}, err
		}
		// Every budget refusal (the caller's ceiling included) records budget_exceeded
		// (Spec 3.3 Phase 0 step 5).
		j.logger.Warn("rank: pre-flight budget guard refused the check", "run_id", cp.RunID, "error", err)
		j.setSkipReason(ctx, cfg.ID, SkipBudgetExceeded)
		return j.failPreparedRun(ctx, cp, now, "BUDGET_EXCEEDED", prepareFailed, overBudget)
	}

	total := len(kws)
	if _, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{KeywordsTotal: &total, EstimatedCostUSD: &est.EstimatedCostUSD}); err != nil {
		return prepareResult{}, err
	}
	cp.Keywords = make([]KeywordRef, len(kws))
	for i, k := range kws {
		cp.Keywords[i] = KeywordRef{ID: k.ID, Keyword: k.Keyword}
	}
	cp.ReadsEndAt = now.Add(ReadWindow)
	cp.Phase = phaseR1Post
	return prepareResult{Checkpoint: cp}, nil
}

// openScheduledRun creates the run of a scheduled fire, linked to jobID. When the config
// already has an active run it returns that run if this job owns it (a prepare retry
// adopts its own run, D22) and nil otherwise.
func (j *RankCheckJob) openScheduledRun(ctx context.Context, jobID uuid.UUID, cfg Config, trigger string, now time.Time) (*Run, error) {
	run, err := j.repo.TryCreateRun(ctx, Run{
		ConfigID:  cfg.ID,
		ProjectID: cfg.ProjectID,
		JobID:     &jobID,
		Trigger:   trigger,
		Status:    RunPending,
		StartedAt: now,
	})
	if err == nil {
		return &run, nil
	}
	if !errors.Is(err, domain.ErrConflict) {
		return nil, err
	}
	active, getErr := j.repo.GetActiveRun(ctx, cfg.ID)
	if getErr != nil {
		return nil, getErr
	}
	if active == nil {
		// The blocking run closed in between: retry the step.
		return nil, err
	}
	if active.Run.JobID != nil && *active.Run.JobID == jobID {
		return &active.Run, nil
	}
	return nil, nil
}

// failPreparedRun closes the run as failed with message at now and ends prepare with end.
func (j *RankCheckJob) failPreparedRun(ctx context.Context, cp RankCheckCheckpoint, now time.Time, message, end string, budgetRefused bool) (prepareResult, error) {
	closed, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{Status: RunFailed, ErrorMessage: &message, CompletedAt: &now})
	if err != nil {
		return prepareResult{}, err
	}
	return prepareResult{Checkpoint: cp, End: end, RunClosed: closed, Message: message, BudgetRefused: budgetRefused}, nil
}

// setSkipReason records reason on the config; a write failure is logged, not returned,
// because the skip itself already happened.
func (j *RankCheckJob) setSkipReason(ctx context.Context, configID uuid.UUID, reason string) {
	if err := j.repo.SetSkipReason(ctx, configID, &reason); err != nil {
		j.logger.Warn("rank: recording the skip reason failed", "config_id", configID, "reason", reason, "error", err)
	}
}
