package rank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// ---------------------------------------------------------------------------
// Phase 1: paid batch task_post (phase r1_post)
// ---------------------------------------------------------------------------

// postRound1 posts every (keyword, device) task in batches of MaxTasksPerPost, one paid
// step per batch. The phase always re-enters from its entry checkpoint, so each cached
// step output (and its cost) is applied exactly once (D9). A failed batch records
// BatchError and the remaining batches still post and poll.
func (j *RankCheckJob) postRound1(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	tasks := ExpandTasks(cp.Keywords, cp.Devices)
	pending := make([]PostedTask, 0, len(tasks))
	for b, start := 0, 0; start < len(tasks); b, start = b+1, start+MaxTasksPerPost {
		batch := tasks[start:min(start+MaxTasksPerPost, len(tasks))]
		out, err := j.postBatch(ctx, exec, cp, fmt.Sprintf("r1:post:%d", b), batch)
		if err != nil {
			return nil, err
		}
		cp.ActualCostUSD = RoundCostUSD(cp.ActualCostUSD + out.CostUSD)
		pending = append(pending, out.Accepted...)
		if out.Error != nil && cp.BatchError == nil {
			cp.BatchError = ptr(rankCheckSubmitError)
		}
	}
	cp.PendingTasks = pending
	cp.CarriedStragglers = nil
	cp.PollRound = 0
	cp.FewEnoughToCarry = int(math.Floor(float64(len(pending)) * StragglerShare))
	if _, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{ActualCostUSD: &cp.ActualCostUSD}); err != nil {
		return nil, err
	}

	if len(pending) == 0 {
		if err := j.advance(ctx, exec, cp, phaseR2Plan); err != nil {
			return nil, err
		}
		j.publish(exec, cp, phaseR1Post, 0, nil)
		return nil, nil
	}
	cp.Phase = phaseR1Poll
	next := j.now().Add(FirstReadPollIntervals[0])
	out, err := j.sleepUntil(ctx, exec, cp, next)
	if err != nil {
		return nil, err
	}
	j.publish(exec, cp, phaseR1Post, 0, &next)
	return out, nil
}

// postBatch runs one paid task_post step (StepKindPaidSubmission, MaxRetries 0) and
// returns its output, replayed from the step ledger once the step completed. A step left
// uncertain by a crash, or failed earlier, becomes an Error output so the job continues
// (D9); any other step error is returned.
func (j *RankCheckJob) postBatch(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint, key string, batch []PostedTask) (PostBatchOutput, error) {
	res, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{Key: key, Kind: jobs.StepKindPaidSubmission, MaxRetries: 0},
		func(ctx context.Context) (json.RawMessage, error) {
			out, err := j.submitBatch(ctx, cp, batch)
			if err != nil {
				return nil, err
			}
			return json.Marshal(out)
		})
	if errors.Is(err, domain.ErrPaidStepUncertain) || errors.Is(err, domain.ErrStepRetriesExhausted) {
		j.logger.Warn("rank: task_post step cannot be replayed; its tasks are not polled", "step", key, "run_id", cp.RunID, "error", err)
		return PostBatchOutput{Error: ptr(err.Error())}, nil
	}
	if err != nil {
		return PostBatchOutput{}, err
	}
	var out PostBatchOutput
	if err := json.Unmarshal(res.Output, &out); err != nil {
		j.logger.Warn("rank: task_post step output is unreadable", "step", key, "run_id", cp.RunID, "error", err)
		return PostBatchOutput{Error: ptr("unreadable task_post step output")}, nil
	}
	if out.Error != nil {
		j.logger.Warn("rank: task_post batch failed", "step", key, "run_id", cp.RunID, "cost_usd", out.CostUSD, "error", *out.Error)
	}
	return out, nil
}

// submitBatch posts one batch and maps every vendor outcome to a PostBatchOutput: the
// charged cost of a *external.ChargedTaskError is kept, and refusals land in Error. It
// errors only when ctx is done before any charge is known.
func (j *RankCheckJob) submitBatch(ctx context.Context, cp *RankCheckCheckpoint, batch []PostedTask) (PostBatchOutput, error) {
	body := make([]map[string]any, len(batch))
	texts := make([]string, len(batch))
	byTag := make(map[string]PostedTask, len(batch))
	for i, t := range batch {
		tag := pairKey(t.KeywordID, t.Device)
		body[i] = taskPostBody(cp, t, tag)
		texts[i] = t.Keyword
		byTag[tag] = t
	}
	resp, err := j.serp.DoPaidMultiTask(ctx, external.PaidCallRequest{
		Product:            external.ProductSERP,
		Operation:          external.OperationSERPRankCheckTaskPost,
		Method:             http.MethodPost,
		Path:               taskPostPath,
		Body:               body,
		EstimateInput:      external.EstimateInput{Keywords: texts, Depth: cp.SERPDepth},
		ExpectedTaskStatus: taskPostAccepted,
		Retryable:          false,
	}, nil)
	if err != nil {
		var out PostBatchOutput
		var charged *external.ChargedTaskError
		if errors.As(err, &charged) {
			out.CostUSD = charged.CostUSD
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return PostBatchOutput{}, ctxErr
		}
		msg := err.Error()
		out.Error = &msg
		return out, nil
	}

	out := PostBatchOutput{Accepted: make([]PostedTask, 0, len(batch)), CostUSD: resp.ActualCostUSD}
	for _, entry := range resp.Tasks {
		if entry.StatusCode != taskPostAccepted || entry.ID == "" {
			continue
		}
		var data struct {
			Tag string `json:"tag"`
		}
		if json.Unmarshal(entry.Data, &data) != nil {
			continue
		}
		t, known := byTag[data.Tag]
		if !known {
			continue
		}
		delete(byTag, data.Tag)
		t.TaskID = entry.ID
		out.Accepted = append(out.Accepted, t)
	}
	if rejected := len(batch) - len(out.Accepted); rejected > 0 {
		j.logger.Warn("rank: task_post rejected some tasks", "run_id", cp.RunID, "rejected", rejected, "posted", len(batch))
	}
	return out, nil
}

// taskPostBody is one task_post entry (Spec 3.3 Phase 1): location_name for a city
// tracker, location_code otherwise, never both.
func taskPostBody(cp *RankCheckCheckpoint, t PostedTask, tag string) map[string]any {
	os := "windows"
	if t.Device == DeviceMobile {
		os = "android"
	}
	body := map[string]any{
		"keyword":                  t.Keyword,
		"language_code":            cp.LanguageCode,
		"device":                   t.Device,
		"os":                       os,
		"depth":                    cp.SERPDepth,
		"resolve_poisoned_results": true,
		"tag":                      tag,
	}
	if cp.LocationName != nil {
		body["location_name"] = *cp.LocationName
	} else {
		body["location_code"] = cp.LocationCode
	}
	return body
}

// ---------------------------------------------------------------------------
// Phase 2: gradient polling and straggler carry (phase r1_poll)
// ---------------------------------------------------------------------------

// pollRound1 reads every pending task once, stores the answered SERPs, and then either
// advances to r2_plan (nothing pending, few enough stragglers to carry, or the 6h
// first-read window exhausted) or sleeps until the next FirstReadPollIntervals round.
// The round is scheduled from its start, so throttle waits never drift the gradient.
func (j *RankCheckJob) pollRound1(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	roundStart := j.now()
	res, err := j.collect(ctx, exec, cp.Domain, cp.PendingTasks)
	if err != nil {
		return nil, err
	}
	if res.cancelled {
		return nil, j.cancelRun(ctx, exec, cp)
	}
	checked, err := j.saveSnapshots(ctx, cp, res.answered)
	if err != nil {
		return nil, err
	}
	cp.PendingTasks = res.pending

	switch {
	case len(cp.PendingTasks) == 0:
	case roundStart.Before(cp.ReadsEndAt) && len(cp.PendingTasks) <= cp.FewEnoughToCarry:
		cp.CarriedStragglers = cp.PendingTasks
		cp.PendingTasks = nil
	case cp.PollRound+1 < len(FirstReadPollIntervals):
		cp.PollRound++
		next := roundStart.Add(FirstReadPollIntervals[cp.PollRound])
		out, err := j.sleepUntil(ctx, exec, cp, next)
		if err != nil {
			return nil, err
		}
		j.publish(exec, cp, phaseR1Poll, checked, &next)
		return out, nil
	default:
		cp.FirstReadTimedOut = true
		cp.BatchError = ptr(RankCheckDelayedError)
		cp.PendingTasks = nil
	}
	if err := j.advance(ctx, exec, cp, phaseR2Plan); err != nil {
		return nil, err
	}
	j.publish(exec, cp, phaseR1Poll, checked, nil)
	return nil, nil
}

// polledTask is one task whose SERP arrived (an empty SERP included).
type polledTask struct {
	Task   PostedTask
	Parsed ParsedSERP
}

// collectResult splits one read of the pending tasks. Failed tasks are in neither list:
// they become unanswered pairs for round 2.
type collectResult struct {
	answered  []polledTask
	pending   []PostedTask
	cancelled bool
}

// collect reads tasks once through the free task_get channel (Spec 3.3 Phase 2 step 2).
// It checks for cancellation before each TaskGetsPerCollectChunk chunk, reads each chunk
// in batches of TaskGetConcurrency concurrent calls, and, when more than one batch is
// pending, holds every batch but the last to at least TaskGetBatchFloor so one job stays
// at or under 1,500 task_get calls per minute.
func (j *RankCheckJob) collect(ctx context.Context, exec *jobs.Execution, target string, tasks []PostedTask) (collectResult, error) {
	var res collectResult
	throttled := len(tasks) > TaskGetConcurrency
	for chunk := 0; chunk < len(tasks); chunk += TaskGetsPerCollectChunk {
		cancelled, err := exec.IsCancelRequested(ctx)
		if err != nil {
			return collectResult{}, err
		}
		if cancelled {
			return collectResult{cancelled: true}, nil
		}
		end := min(chunk+TaskGetsPerCollectChunk, len(tasks))
		for start := chunk; start < end; start += TaskGetConcurrency {
			batch := tasks[start:min(start+TaskGetConcurrency, end)]
			began := j.clock()
			reads := j.readBatch(ctx, target, batch)
			if err := ctx.Err(); err != nil {
				return collectResult{}, err
			}
			for i, r := range reads {
				switch {
				case r.answered:
					res.answered = append(res.answered, polledTask{Task: batch[i], Parsed: r.parsed})
				case !r.failed:
					res.pending = append(res.pending, batch[i])
				}
			}
			if throttled && start+len(batch) < len(tasks) {
				if wait := TaskGetBatchFloor - j.clock().Sub(began); wait > 0 {
					if err := j.sleep(ctx, wait); err != nil {
						return collectResult{}, err
					}
				}
			}
		}
	}
	return res, nil
}

// taskRead is the outcome of one task_get: answered (parsed holds the SERP), failed
// (terminal, drop the task), or neither (still queued or unreachable, keep it pending).
type taskRead struct {
	answered bool
	failed   bool
	parsed   ParsedSERP
}

// readBatch reads up to TaskGetConcurrency tasks concurrently. Each worker writes only
// its own slot and per-task errors are outcomes, never group errors, so one slow or
// failing task_get never cancels its siblings.
func (j *RankCheckJob) readBatch(ctx context.Context, target string, batch []PostedTask) []taskRead {
	reads := make([]taskRead, len(batch))
	var g errgroup.Group
	g.SetLimit(TaskGetConcurrency)
	for i, t := range batch {
		g.Go(func() error {
			reads[i] = j.readTask(ctx, target, t)
			return nil
		})
	}
	_ = g.Wait()
	return reads
}

// readTask classifies one free task_get (Spec 3.3 Phase 2 step 2).
func (j *RankCheckJob) readTask(ctx context.Context, target string, t PostedTask) taskRead {
	out, err := j.serp.FetchTaskResult(ctx, taskGetPathPrefix+t.TaskID)
	if err != nil {
		if ctx.Err() == nil {
			j.logger.Warn("rank: task_get failed; the task stays pending", "task_id", t.TaskID, "error", err)
		}
		return taskRead{}
	}
	switch out.State {
	case external.TaskStatePending:
		return taskRead{}
	case external.TaskStateCompleted:
		parsed, err := ParseSERPTask(out.Task, target)
		if err != nil {
			j.logger.Warn("rank: unreadable SERP; the task is dropped", "task_id", t.TaskID, "error", err)
			return taskRead{failed: true}
		}
		return taskRead{answered: true, parsed: parsed}
	default:
		j.logger.Warn("rank: task failed upstream; the task is dropped", "task_id", t.TaskID,
			"upstream_status", out.UpstreamStatusCode, "message", out.StatusMessage)
		return taskRead{failed: true}
	}
}

// saveSnapshots inserts the answered SERPs (ON CONFLICT DO NOTHING, so a replayed round
// is harmless), recomputes keywords_checked and returns it.
func (j *RankCheckJob) saveSnapshots(ctx context.Context, cp *RankCheckCheckpoint, answered []polledTask) (int, error) {
	if len(answered) > 0 {
		now := j.now()
		snaps := make([]Snapshot, len(answered))
		for i, a := range answered {
			snaps[i] = snapshotOf(cp, a, now)
		}
		if _, err := j.repo.InsertSnapshots(ctx, snaps); err != nil {
			return 0, err
		}
	}
	checked, _, err := j.repo.RecomputeKeywordsChecked(ctx, cp.RunID)
	return checked, err
}

// snapshotOf is the run snapshot of one answered task, checked at at.
func snapshotOf(cp *RankCheckCheckpoint, a polledTask, at time.Time) Snapshot {
	return Snapshot{
		RunID:        cp.RunID,
		ConfigID:     cp.ConfigID,
		ProjectID:    cp.ProjectID,
		KeywordID:    a.Task.KeywordID,
		Keyword:      a.Task.Keyword,
		Device:       a.Task.Device,
		Position:     a.Parsed.Position,
		URL:          a.Parsed.URL,
		SERPFeatures: a.Parsed.Features,
		CheckedAt:    at,
	}
}
