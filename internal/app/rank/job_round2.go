package rank

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

// ---------------------------------------------------------------------------
// Phase 3: SuspectMiss round 2 and false-drop deletion
// (phases r2_plan, r2_post, r2_poll and drop_misses; all publish r2_retry, D21)
// ---------------------------------------------------------------------------

// planRound2 opens round 2 on first entry (RetryPass 0) by building RetryPairs and
// RankedEarlier, then selects the pairs to read again (Spec 3.3 Phase 3 steps 1-2):
// it posts them (r2_post), polls only the carried stragglers when nothing needs posting
// (r2_poll fast path), or moves on to drop_misses.
func (j *RankCheckJob) planRound2(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	tasks := ExpandTasks(cp.Keywords, cp.Devices)
	if cp.RetryPass == 0 {
		if err := j.initRetryPairs(ctx, cp, tasks); err != nil {
			return nil, err
		}
		cp.RetryPass = 1
	} else if err := checkRetryPairs(cp, tasks); err != nil {
		return nil, err
	}

	waiting := taskKeys(cp.CarriedStragglers)
	ranked := rankedKeywords(tasks, cp.RetryPairs, cp.RankedEarlier)
	toRead := selectToRead(tasks, cp.RetryPairs, ranked, waiting, j.now().Before(cp.ReadsEndAt))
	next := phaseR2Post
	switch {
	case len(toRead) > 0:
	case len(cp.CarriedStragglers) == 0:
		next = phaseDropMisses
	default:
		// Carried-straggler-only fast path: skip task_post and poll the stragglers now.
		cp.PolledKeys = taskKeyList(cp.CarriedStragglers)
		cp.PendingTasks = cp.CarriedStragglers
		cp.CarriedStragglers = nil
		cp.PollRound = 0
		next = phaseR2Poll
	}
	checked, err := j.keywordsChecked(ctx, cp)
	if err != nil {
		return nil, err
	}
	if err := j.advance(ctx, exec, cp, next); err != nil {
		return nil, err
	}
	j.publish(exec, cp, progressR2Retry, checked, nil)
	return nil, nil
}

// initRetryPairs builds RetryPairs aligned with tasks from the run's snapshots (Spec 3.3
// Phase 3 step 1) and RankedEarlier, also aligned with tasks: true when an earlier
// finished run of the config ranked the task's keyword.
func (j *RankCheckJob) initRetryPairs(ctx context.Context, cp *RankCheckCheckpoint, tasks []PostedTask) error {
	snaps, err := j.repo.ListRunSnapshots(ctx, cp.RunID)
	if err != nil {
		return err
	}
	saved := make(map[string]*int, len(snaps))
	for _, s := range snaps {
		saved[pairKey(s.KeywordID, s.Device)] = s.Position
	}
	waiting := taskKeys(cp.CarriedStragglers)
	cp.RetryPairs = make([]PairReads, len(tasks))
	for i, t := range tasks {
		key := pairKey(t.KeywordID, t.Device)
		if pos, ok := saved[key]; ok {
			cp.RetryPairs[i] = PairReads{Reads: []*int{pos}, Answered: true}
		} else if waiting[key] {
			cp.RetryPairs[i] = PairReads{Reads: []*int{}} // still in flight: never posted twice
		} else {
			cp.RetryPairs[i] = PairReads{Reads: []*int{nil}} // round-1 failure
		}
	}

	ids := make([]uuid.UUID, len(cp.Keywords))
	for i, k := range cp.Keywords {
		ids[i] = k.ID
	}
	best, err := j.repo.GetBestPositionsForKeywords(ctx, cp.ConfigID, ids)
	if err != nil {
		return err
	}
	cp.RankedEarlier = make([]bool, len(tasks))
	for i, t := range tasks {
		cp.RankedEarlier[i] = best[t.KeywordID] != nil
	}
	return nil
}

// postRound2 posts the selected pairs in paid batches keyed r2:pass<N>:post:<b> (Spec 3.3
// Phase 3 step 3), then polls them together with any carried stragglers. Like r1_post it
// re-enters from its entry checkpoint, so each cached step output applies once (D9). A
// selected pair whose task was not accepted records a failed read for this pass, so a
// refused retry is never posted again.
func (j *RankCheckJob) postRound2(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	tasks := ExpandTasks(cp.Keywords, cp.Devices)
	if err := checkRetryPairs(cp, tasks); err != nil {
		return nil, err
	}
	// r2_plan entered this phase while reads were still allowed, and the checkpoint is
	// unchanged since, so the plan's selection is replayed with canReadAgain true.
	ranked := rankedKeywords(tasks, cp.RetryPairs, cp.RankedEarlier)
	selected := selectToRead(tasks, cp.RetryPairs, ranked, taskKeys(cp.CarriedStragglers), true)
	toRead := make([]PostedTask, len(selected))
	for n, i := range selected {
		toRead[n] = tasks[i]
	}

	var accepted []PostedTask
	for b, start := 0, 0; start < len(toRead); b, start = b+1, start+MaxTasksPerPost {
		batch := toRead[start:min(start+MaxTasksPerPost, len(toRead))]
		out, err := j.postBatch(ctx, exec, cp, fmt.Sprintf("r2:pass%d:post:%d", cp.RetryPass, b), batch)
		if err != nil {
			return nil, err
		}
		cp.ActualCostUSD = RoundCostUSD(cp.ActualCostUSD + out.CostUSD)
		accepted = append(accepted, out.Accepted...)
		if out.Error != nil && cp.BatchError == nil {
			cp.BatchError = ptr(rankCheckSubmitError)
		}
	}
	posted := taskKeys(accepted)
	for _, i := range selected {
		if !posted[pairKey(tasks[i].KeywordID, tasks[i].Device)] {
			mergeRead(&cp.RetryPairs[i], nil, false)
		}
	}
	cp.PolledKeys = slices.Concat(taskKeyList(cp.CarriedStragglers), taskKeyList(toRead))
	cp.PendingTasks = slices.Concat(cp.CarriedStragglers, accepted)
	cp.CarriedStragglers = nil
	cp.PollRound = 0
	if _, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{ActualCostUSD: &cp.ActualCostUSD}); err != nil {
		return nil, err
	}
	checked, err := j.keywordsChecked(ctx, cp)
	if err != nil {
		return nil, err
	}
	if len(cp.PendingTasks) == 0 {
		return nil, j.endRetryPass(ctx, exec, cp, checked)
	}
	cp.Phase = phaseR2Poll
	next := j.now().Add(QueuedPollIntervals[0])
	out, err := j.sleepUntil(ctx, exec, cp, next)
	if err != nil {
		return nil, err
	}
	j.publish(exec, cp, progressR2Retry, checked, &next)
	return out, nil
}

// pollRound2 reads the round-2 tasks once and merges every settled read into its pair
// (Spec 3.3 Phase 3 step 3, saveReads): an answered read is upserted when it improves the
// pair or is its first answer, while a failed task, or one still queued after the last
// QueuedPollIntervals round (60m, no early carry), counts as a failed read. The round
// sleeps while tasks are queued and otherwise ends the pass back in r2_plan.
func (j *RankCheckJob) pollRound2(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	tasks := ExpandTasks(cp.Keywords, cp.Devices)
	if err := checkRetryPairs(cp, tasks); err != nil {
		return nil, err
	}
	index := make(map[string]int, len(tasks))
	for i, t := range tasks {
		index[pairKey(t.KeywordID, t.Device)] = i
	}

	roundStart := j.now()
	res, err := j.collect(ctx, exec, cp.Domain, cp.PendingTasks)
	if err != nil {
		return nil, err
	}
	if res.cancelled {
		return nil, j.cancelRun(ctx, exec, cp)
	}

	settled := make(map[string]bool, len(res.answered))
	var upserts []Snapshot
	for _, a := range res.answered {
		key := pairKey(a.Task.KeywordID, a.Task.Device)
		settled[key] = true
		if i, ok := index[key]; ok && mergeRead(&cp.RetryPairs[i], a.Parsed.Position, true) {
			upserts = append(upserts, snapshotOf(cp, a, roundStart))
		}
	}
	still := res.pending
	if cp.PollRound+1 >= len(QueuedPollIntervals) {
		still = nil
	}
	queued := taskKeys(still)
	for _, t := range cp.PendingTasks {
		key := pairKey(t.KeywordID, t.Device)
		if i, ok := index[key]; ok && !settled[key] && !queued[key] {
			mergeRead(&cp.RetryPairs[i], nil, false)
		}
	}
	if len(upserts) > 0 {
		if err := j.repo.UpsertSnapshots(ctx, upserts); err != nil {
			return nil, err
		}
	}
	checked, err := j.keywordsChecked(ctx, cp)
	if err != nil {
		return nil, err
	}

	cp.PendingTasks = still
	if len(still) == 0 {
		return nil, j.endRetryPass(ctx, exec, cp, checked)
	}
	cp.PollRound++
	next := roundStart.Add(QueuedPollIntervals[cp.PollRound])
	out, err := j.sleepUntil(ctx, exec, cp, next)
	if err != nil {
		return nil, err
	}
	j.publish(exec, cp, progressR2Retry, checked, &next)
	return out, nil
}

// endRetryPass closes a round-2 pass and returns to r2_plan, which gives a carried
// straggler that just landed empty its single retry while reads are still allowed.
func (j *RankCheckJob) endRetryPass(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint, checked int) error {
	cp.PendingTasks = nil
	cp.RetryPass++
	if err := j.advance(ctx, exec, cp, phaseR2Plan); err != nil {
		return err
	}
	j.publish(exec, cp, progressR2Retry, checked, nil)
	return nil
}

// dropMisses is the false-miss curve protection (Spec 3.3 Phase 3 step 4). It always
// runs: every pair of a ranked keyword that never ranked in this run loses its NULL
// snapshot, so the keyword shows as not checked instead of a false drop to unranked.
// The delete is scoped to this run and to position IS NULL.
func (j *RankCheckJob) dropMisses(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	tasks := ExpandTasks(cp.Keywords, cp.Devices)
	if err := checkRetryPairs(cp, tasks); err != nil {
		return nil, err
	}
	ranked := rankedKeywords(tasks, cp.RetryPairs, cp.RankedEarlier)
	var drop []PairKey
	for i, t := range tasks {
		if ranked[t.KeywordID] && bestPosition(cp.RetryPairs[i]) == nil {
			drop = append(drop, PairKey{KeywordID: t.KeywordID, Device: t.Device})
		}
	}
	if len(drop) > 0 {
		if _, err := j.repo.DeleteNullSnapshots(ctx, cp.RunID, drop); err != nil {
			return nil, err
		}
	}
	checked, err := j.keywordsChecked(ctx, cp)
	if err != nil {
		return nil, err
	}
	if err := j.advance(ctx, exec, cp, phaseGotoUnwrap); err != nil {
		return nil, err
	}
	j.publish(exec, cp, progressR2Retry, checked, nil)
	return nil, nil
}

// checkRetryPairs rejects a checkpoint whose round-2 state is not aligned with its tasks.
func checkRetryPairs(cp *RankCheckCheckpoint, tasks []PostedTask) error {
	if len(cp.RetryPairs) != len(tasks) || len(cp.RankedEarlier) != len(tasks) {
		return jobs.NonRetryable(fmt.Errorf("%w: rank_check checkpoint has %d retry pairs and %d ranked flags for %d tasks",
			domain.ErrValidation, len(cp.RetryPairs), len(cp.RankedEarlier), len(tasks)))
	}
	return nil
}

// keywordsChecked recomputes and stores the run's keywords_checked.
func (j *RankCheckJob) keywordsChecked(ctx context.Context, cp *RankCheckCheckpoint) (int, error) {
	checked, _, err := j.repo.RecomputeKeywordsChecked(ctx, cp.RunID)
	return checked, err
}

// taskKeys is the set of pair keys of tasks.
func taskKeys(tasks []PostedTask) map[string]bool {
	keys := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		keys[pairKey(t.KeywordID, t.Device)] = true
	}
	return keys
}

// taskKeyList lists the pair keys of tasks in order.
func taskKeyList(tasks []PostedTask) []string {
	keys := make([]string, len(tasks))
	for i, t := range tasks {
		keys[i] = pairKey(t.KeywordID, t.Device)
	}
	return keys
}
