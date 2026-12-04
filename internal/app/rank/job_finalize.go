package rank

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
)

// noKeywordsCheckedError is the failed-run message when nothing could be checked and no
// batch error explains why (Spec 3.3 Phase 4 step 3).
const noKeywordsCheckedError = "No keywords could be checked."

// ---------------------------------------------------------------------------
// Phase 4: free /goto unwrap and finalization (phases goto_unwrap and finalize)
// ---------------------------------------------------------------------------

// unwrapGoto enters finalizing, resolves the run's Google /goto snapshot URLs through the
// free converter, and advances to finalize, publishing rank.progress goto_unwrap.
func (j *RankCheckJob) unwrapGoto(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	if err := exec.EnterFinalizing(ctx); err != nil {
		return nil, err
	}
	if err := j.resolveGotoURLs(ctx, cp); err != nil {
		return nil, err
	}
	checked, err := j.keywordsChecked(ctx, cp)
	if err != nil {
		return nil, err
	}
	if err := j.advance(ctx, exec, cp, phaseFinalize); err != nil {
		return nil, err
	}
	j.publish(exec, cp, phaseGotoUnwrap, checked, nil)
	return nil, nil
}

// resolveGotoURLs rewrites every distinct /goto snapshot URL of the run to its resolved
// target, minus srsltid (Spec 3.3 Phase 4 step 2). URLs go to the free converter in
// MaxGotoURLsPerRequest chunks, each written back before the next, so a restart only
// resolves what is still a /goto URL. The converter call is free: it bypasses the paid
// budget, so it also runs when the daily budget is spent (G6). A chunk the converter
// fails on is logged and keeps its /goto URLs, as does any URL it cannot resolve; the
// run never fails over /goto resolution.
func (j *RankCheckJob) resolveGotoURLs(ctx context.Context, cp *RankCheckCheckpoint) error {
	rows, err := j.repo.ListRunSnapshotURLs(ctx, cp.RunID)
	if err != nil {
		return err
	}
	var urls []string
	ids := map[string][]uuid.UUID{}
	for _, r := range rows {
		if !keywords.IsGoogleGotoURL(r.URL) {
			continue
		}
		if _, seen := ids[r.URL]; !seen {
			urls = append(urls, r.URL)
		}
		ids[r.URL] = append(ids[r.URL], r.ID)
	}

	for start := 0; start < len(urls); start += MaxGotoURLsPerRequest {
		chunk := urls[start:min(start+MaxGotoURLsPerRequest, len(urls))]
		resolved, err := j.serp.ResolveGotoURLs(ctx, chunk)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			j.logger.Warn("rank: /goto resolution failed; the /goto URLs are kept", "run_id", cp.RunID, "urls", len(chunk), "error", err)
			continue
		}
		updates := map[uuid.UUID]string{}
		for _, u := range chunk {
			target := strings.TrimSpace(resolved[u])
			if target == "" {
				continue
			}
			clean := domain.SanitizeNUL(StripGoogleTrackingParam(target))
			for _, id := range ids[u] {
				updates[id] = clean
			}
		}
		if len(updates) > 0 {
			if err := j.repo.UpdateSnapshotURLs(ctx, updates); err != nil {
				return err
			}
		}
	}
	return nil
}

// finalize closes the run (Spec 3.3 Phase 4 step 3) at the job clock:
//   - nothing checked: failed with BatchError or noKeywordsCheckedError, the config
//     success time untouched, and a NonRetryable job error (D10);
//   - a configured device short of keywords_total: partial with partialMessage;
//   - otherwise completed.
//
// completed and partial mark the config successful and clear its skip reason. The
// terminal run status is published as rank.progress. A replay after the run was closed
// by this job repeats the config update and the event; a run another writer closed
// fails the job without retry.
func (j *RankCheckJob) finalize(ctx context.Context, exec *jobs.Execution, cp *RankCheckCheckpoint) (*jobs.Outcome, error) {
	// Idempotent: a retry that resumes here, past goto_unwrap, must also finalize in
	// the finalizing state.
	if err := exec.EnterFinalizing(ctx); err != nil {
		return nil, err
	}
	now := j.now()
	checked, byDevice, err := j.repo.RecomputeKeywordsChecked(ctx, cp.RunID)
	if err != nil {
		return nil, err
	}
	devices := DevicesFor(cp.Devices)
	total := len(cp.Keywords)
	status := RunCompleted
	var message *string
	switch {
	case checked == 0 && total > 0:
		status = RunFailed
		message = ptr(noKeywordsCheckedError)
		if cp.BatchError != nil {
			message = ptr(*cp.BatchError)
		}
	case devicesShort(byDevice, devices, total):
		missed, err := j.missedTasks(ctx, cp)
		if err != nil {
			return nil, err
		}
		status = RunPartial
		message = ptr(partialMessage(checked, missed, devices))
	}

	closed, err := j.repo.TransitionRun(ctx, cp.RunID, RunUpdate{
		Status:          status,
		KeywordsChecked: &checked,
		ActualCostUSD:   &cp.ActualCostUSD,
		ErrorMessage:    message,
		CompletedAt:     &now,
	})
	if err != nil {
		return nil, err
	}
	if !closed {
		run, err := j.repo.GetRun(ctx, cp.ProjectID, cp.ConfigID, cp.RunID)
		if err != nil {
			return nil, err
		}
		if run.Status != status {
			return nil, jobs.NonRetryable(fmt.Errorf("%w: rank check run %s was already closed as %s", domain.ErrConflict, cp.RunID, run.Status))
		}
		if run.CompletedAt != nil {
			now = *run.CompletedAt
		}
	}
	if status != RunFailed {
		if err := j.repo.MarkConfigSucceeded(ctx, cp.ConfigID, now); err != nil {
			return nil, err
		}
	}
	j.publish(exec, cp, status, checked, nil)

	switch status {
	case RunFailed:
		return nil, jobs.NonRetryable(fmt.Errorf("%w: rank check run %s failed: %s", domain.ErrExternalUnavailable, cp.RunID, *message))
	case RunPartial:
		return &jobs.Outcome{Status: jobs.StatusPartial}, nil
	default:
		return &jobs.Outcome{Status: jobs.StatusCompleted}, nil
	}
}

// devicesShort reports whether any configured device checked fewer than total keywords.
func devicesShort(byDevice map[string]int, devices []string, total int) bool {
	for _, d := range devices {
		if byDevice[d] < total {
			return true
		}
	}
	return false
}

// missedTasks lists the run's (keyword, device) pairs without a snapshot, in task order.
func (j *RankCheckJob) missedTasks(ctx context.Context, cp *RankCheckCheckpoint) ([]PostedTask, error) {
	snaps, err := j.repo.ListRunSnapshots(ctx, cp.RunID)
	if err != nil {
		return nil, err
	}
	checked := make(map[string]bool, len(snaps))
	for _, s := range snaps {
		checked[pairKey(s.KeywordID, s.Device)] = true
	}
	var missed []PostedTask
	for _, t := range ExpandTasks(cp.Keywords, cp.Devices) {
		if !checked[pairKey(t.KeywordID, t.Device)] {
			missed = append(missed, t)
		}
	}
	return missed, nil
}
