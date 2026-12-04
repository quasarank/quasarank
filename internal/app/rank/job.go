package rank

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// Checkpoint phases (RankCheckCheckpoint.Phase). prepare, r1_post, r1_poll and
// goto_unwrap double as rank.progress phases (Spec 4.2).
const (
	phasePrepare    = "prepare"
	phaseR1Post     = "r1_post"
	phaseR1Poll     = "r1_poll"
	phaseR2Plan     = "r2_plan"
	phaseR2Post     = "r2_post"
	phaseR2Poll     = "r2_poll"
	phaseDropMisses = "drop_misses"
	phaseGotoUnwrap = "goto_unwrap"
	phaseFinalize   = "finalize"
)

// rank.progress phases that are not checkpoint phases (D10, D21): r2_plan, r2_post,
// r2_poll and drop_misses publish r2_retry; failed and cancelled close a run outside
// finalize, which publishes the terminal run status.
const (
	progressR2Retry   = "r2_retry"
	progressFailed    = "failed"
	progressCancelled = "cancelled"
)

// DataForSEO organic SERP endpoints and the accepted task_post entry status.
const (
	taskPostPath      = "/v3/serp/google/organic/task_post"
	taskGetPathPrefix = "/v3/serp/google/organic/task_get/advanced/"
	taskPostAccepted  = 20100
)

// rankCheckSubmitError is the run-facing BatchError when a task_post batch is refused
// or its step cannot run; the vendor detail goes to the log.
const rankCheckSubmitError = "Our search data provider did not accept every rank check task."

// QueuedPollIntervals: 11 intervals, cumulative 4 / 6 / 8 / 10 / 12 / 15 / 20 / 25 / 30 / 45 / 60 minutes.
var QueuedPollIntervals = []time.Duration{
	4 * time.Minute, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute,
	3 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute,
	15 * time.Minute, 15 * time.Minute,
}

// FirstReadPollIntervals: QueuedPollIntervals + 10 x 30m = 21 intervals, cumulative 360m (6 hours max).
// Round 1 waits through DataForSEO queue congestion because task_post is already paid and task_get is free.
var FirstReadPollIntervals = append(
	append([]time.Duration{}, QueuedPollIntervals...),
	30*time.Minute, 30*time.Minute, 30*time.Minute, 30*time.Minute, 30*time.Minute,
	30*time.Minute, 30*time.Minute, 30*time.Minute, 30*time.Minute, 30*time.Minute,
)

// JobOptions wires the rank_check job's consumer ports (ports.go, pricing.go), the
// rank.progress publisher and the injectable clock, sleep and logger. Job status comes
// only from the GetActiveRun join (A30-4), so there is no job lookup port.
type JobOptions struct {
	Repo   Repository
	SERP   SERPGateway
	Budget BudgetReader
	// Events receives rank.progress directly (Spec 4.2), never through
	// Execution.PublishProgress, which emits job.progress. Nil disables publishing.
	Events jobs.EventPublisher
	Clock  func() time.Time
	// Sleep waits out the task_get batch floor; it must honour ctx.
	Sleep  func(context.Context, time.Duration) error
	Logger *slog.Logger
}

// RankCheckJob is the durable rank_check handler (Spec 3.3). Execute loops over the
// checkpoint phase until the job sleeps or ends, saving the checkpoint at every phase
// boundary and before every sleep.
type RankCheckJob struct {
	repo   Repository
	serp   SERPGateway
	budget BudgetReader
	events jobs.EventPublisher
	clock  func() time.Time
	sleep  func(context.Context, time.Duration) error
	logger *slog.Logger
}

var _ jobs.Handler = (*RankCheckJob)(nil)

// NewRankCheckJob returns the rank_check handler over opts. A nil Clock, Sleep or Logger
// takes the wall clock, a timer sleep and slog.Default.
func NewRankCheckJob(opts JobOptions) *RankCheckJob {
	j := &RankCheckJob{
		repo:   opts.Repo,
		serp:   opts.SERP,
		budget: opts.Budget,
		events: opts.Events,
		clock:  opts.Clock,
		sleep:  opts.Sleep,
		logger: opts.Logger,
	}
	if j.clock == nil {
		j.clock = time.Now
	}
	if j.sleep == nil {
		j.sleep = sleepContext
	}
	if j.logger == nil {
		j.logger = slog.Default()
	}
	return j
}

// Type returns JobTypeRankCheck.
func (j *RankCheckJob) Type() string { return JobTypeRankCheck }

// Execute resumes the job at its checkpoint phase, or seeds the checkpoint from the
// payload on the first attempt, and runs phases until one sleeps or ends the job.
func (j *RankCheckJob) Execute(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
	if j == nil || j.repo == nil || j.serp == nil || j.budget == nil {
		return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: RankCheckJob is not initialized", domain.ErrValidation))
	}
	snap := exec.Job()
	var payload RankCheckPayload
	if err := json.Unmarshal(snap.PayloadJSON, &payload); err != nil || payload.ConfigID == uuid.Nil || payload.ProjectID == uuid.Nil {
		return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: invalid rank_check payload", domain.ErrValidation))
	}
	cp := RankCheckCheckpoint{Phase: phasePrepare, ConfigID: payload.ConfigID, ProjectID: payload.ProjectID}
	if raw := bytes.TrimSpace(snap.CheckpointJSON); len(raw) > 0 && !bytes.Equal(raw, []byte("{}")) && !bytes.Equal(raw, []byte("null")) {
		if err := json.Unmarshal(raw, &cp); err != nil {
			return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: decode rank_check checkpoint: %v", domain.ErrValidation, err))
		}
	}
	ctx = external.WithProjectID(ctx, cp.ProjectID)

	for {
		var (
			out *jobs.Outcome
			err error
		)
		switch p := cp.Phase; p {
		case phasePrepare:
			out, err = j.prepare(ctx, exec, payload, &cp)
		case phaseR1Post:
			out, err = j.postRound1(ctx, exec, &cp)
		case phaseR1Poll:
			out, err = j.pollRound1(ctx, exec, &cp)
		case phaseR2Plan:
			out, err = j.planRound2(ctx, exec, &cp)
		case phaseR2Post:
			out, err = j.postRound2(ctx, exec, &cp)
		case phaseR2Poll:
			out, err = j.pollRound2(ctx, exec, &cp)
		case phaseDropMisses:
			out, err = j.dropMisses(ctx, exec, &cp)
		case phaseGotoUnwrap:
			out, err = j.unwrapGoto(ctx, exec, &cp)
		case phaseFinalize:
			out, err = j.finalize(ctx, exec, &cp)
		default:
			return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: unknown rank_check phase %q", domain.ErrValidation, p))
		}
		if err != nil {
			return jobs.Outcome{}, err
		}
		if out != nil {
			return *out, nil
		}
	}
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// cancelRun handles a cancellation request (D10): the run becomes cancelled with the
// spend so far, rank.progress "cancelled" is published, and the job ends without retry.
func (j *RankCheckJob) cancelRun(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) error {
	ctx = context.WithoutCancel(ctx)
	now := j.now()
	checked, _, err := j.repo.RecomputeKeywordsChecked(ctx, cp.RunID)
	if err != nil {
		return err
	}
	msg := "The rank check was cancelled."
	if _, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{
		Status: RunCancelled, ActualCostUSD: &cp.ActualCostUSD, ErrorMessage: &msg, CompletedAt: &now,
	}); err != nil {
		return err
	}
	j.publish(exec, cp, progressCancelled, checked, nil)
	return jobs.NonRetryable(context.Canceled)
}

// advance moves cp to phase and saves the checkpoint at the boundary.
func (j *RankCheckJob) advance(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint, phase string) error {
	cp.Phase = phase
	return exec.SaveCheckpoint(ctx, cp)
}

// sleepUntil saves the checkpoint, then returns the sleeping outcome that wakes the job at at.
func (j *RankCheckJob) sleepUntil(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint, at time.Time) (*jobs.Outcome, error) {
	if err := exec.SaveCheckpoint(ctx, cp); err != nil {
		return nil, err
	}
	return &jobs.Outcome{Status: jobs.StatusSleeping, NextPollAt: &at}, nil
}

// publish emits one rank.progress event through the injected publisher (Spec 4.2, D21).
// Execution.PublishProgress is not used: it emits job.progress.
func (j *RankCheckJob) publish(exec *jobs.Execution, cp *RankCheckCheckpoint, phase string, checked int, nextPollAt *time.Time) {
	if j.events == nil {
		return
	}
	j.events.Publish(EventRankProgress, RankProgressEvent{
		ProjectID:         cp.ProjectID,
		ConfigID:          cp.ConfigID,
		RunID:             cp.RunID,
		JobID:             exec.Job().ID,
		Phase:             phase,
		KeywordsChecked:   checked,
		KeywordsTotal:     len(cp.Keywords),
		PendingTasks:      len(cp.PendingTasks),
		StragglersCarried: len(cp.CarriedStragglers),
		PollRound:         cp.PollRound,
		NextPollAt:        nextPollAt,
	})
}

func (j *RankCheckJob) now() time.Time {
	return j.clock().UTC()
}

// sleepContext waits d or until ctx is done.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
