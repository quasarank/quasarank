package rank_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// failedRound is a task that failed upstream.
func failedRound() fakeRound { return fakeRound{Status: 40000} }

// gotoItemRound answers with a Google /goto organic item whose breadcrumb credits
// www.example.com at rank_group 2 (rank_absolute 5).
func gotoItemRound(gotoURL string) fakeRound {
	return fakeRound{Status: 20000, Items: []map[string]any{{
		"type":          "organic",
		"rank_group":    2,
		"rank_absolute": 5,
		"domain":        "google.com",
		"title":         "B2B Onboarding Guide",
		"url":           gotoURL,
		"breadcrumb":    "https://www.example.com › blog › guide",
	}}}
}

// runToEnd wakes the job at each NextPollAt until it is terminal.
func (h *jobHarness) runToEnd(t *testing.T, jobID uuid.UUID) jobs.Job {
	t.Helper()
	for range 64 {
		job := h.job(t, jobID)
		if job.Status.IsTerminal() {
			return job
		}
		if job.NextPollAt != nil && job.NextPollAt.After(h.f.clk.Now()) {
			h.f.clk.Set(*job.NextPollAt)
		}
		h.drain(t)
	}
	t.Fatalf("job %s is not terminal after 64 wakes", jobID)
	return jobs.Job{}
}

func eventPhases(evs []rank.RankProgressEvent) []string {
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = ev.Phase
	}
	return out
}

// runSnapshots maps the run's snapshots by "<keyword id>:<device>".
func runSnapshots(t *testing.T, f *rankFixture, runID uuid.UUID) map[string]rank.Snapshot {
	t.Helper()
	snaps, err := f.repo.ListRunSnapshots(f.ctx, runID)
	if err != nil {
		t.Fatalf("ListRunSnapshots: %v", err)
	}
	out := make(map[string]rank.Snapshot, len(snaps))
	for _, s := range snaps {
		out[s.KeywordID.String()+":"+s.Device] = s
	}
	return out
}

func postTags(batch []map[string]any) []string {
	tags := make([]string, len(batch))
	for i, task := range batch {
		tags[i] = fmt.Sprint(task["tag"])
	}
	slices.Sort(tags)
	return tags
}

func sortedStrings(s ...string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

func jobStep(t *testing.T, f *rankFixture, jobID uuid.UUID, prefix string) []jobs.JobStep {
	t.Helper()
	_, steps, err := f.jobsRepo.GetJobWithSteps(f.ctx, jobID)
	if err != nil {
		t.Fatalf("GetJobWithSteps: %v", err)
	}
	var out []jobs.JobStep
	for _, s := range steps {
		if strings.HasPrefix(s.StepKey, prefix) {
			out = append(out, s)
		}
	}
	return out
}

func timeIs(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

// ---------------------------------------------------------------------------
// Phase 3: SuspectMiss round 2 and false-drop deletion (G5)
// ---------------------------------------------------------------------------

func TestRankCheckJob_SuspectMissRecoveryAndFalseDrop(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg := mustCreateConfig(t, f, h.svc, f.project.ID, desktopManual("example.com"))
		kws := seedKeywords(t, f, cfg, "kw prev", "kw drop", "kw never")
		prev, drop, never := kws[0], kws[1], kws[2]
		run1 := seedRun(t, f, cfg, f.clk.Now().Add(-24*time.Hour), rank.RunCompleted, false, 3,
			seedSnap{prev.ID, rankPtr(4)}, seedSnap{drop.ID, rankPtr(5)}, seedSnap{never.ID, nil})
		if err := f.repo.SetSkipReason(f.ctx, cfg.ID, rankStrPtr(rank.SkipBudgetExceeded)); err != nil {
			t.Fatalf("SetSkipReason: %v", err)
		}

		// (a) #4 earlier, NULL then (one queued read later) #3 now; (b) #5 earlier,
		// NULL twice now; (d) never ranked anywhere.
		f.fake.ScriptTask(taskTag(prev, rank.DeviceDesktop), noResultsRound(), pendingRound(), rankedRound("www.example.com", 3))
		f.fake.ScriptTask(taskTag(drop, rank.DeviceDesktop), noResultsRound(), noResultsRound())
		f.fake.ScriptTask(taskTag(never, rank.DeviceDesktop), noResultsRound())

		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		f.clk.Advance(4 * time.Minute)
		h.drain(t)

		// Round 1 read three answered misses; the two previously ranked keywords are
		// re-posted as one paid round-2 step, the never-ranked one is not.
		posts := f.fake.Posts()
		if len(posts) != 2 {
			t.Fatalf("task_posts = %d, want 2 (round 1 and one round-2 batch)", len(posts))
		}
		if got, want := postTags(posts[1]), sortedStrings(taskTag(prev, rank.DeviceDesktop), taskTag(drop, rank.DeviceDesktop)); !slices.Equal(got, want) {
			t.Fatalf("round-2 post tags = %v, want %v", got, want)
		}
		steps := jobStep(t, f, res.JobID, "r2:")
		if len(steps) != 1 || steps[0].StepKey != "r2:pass1:post:0" || steps[0].StepKind != jobs.StepKindPaidSubmission ||
			steps[0].MaxRetries != 0 || steps[0].Status != jobs.StepStatusCompleted {
			t.Fatalf("round-2 steps = %+v, want one completed paid_submission r2:pass1:post:0 with max_retries 0", steps)
		}

		// Round 2 polls on QueuedPollIntervals: +4m after the post, then +2m.
		r2Posted := f.clk.Now()
		job := h.job(t, res.JobID)
		if job.Status != jobs.StatusSleeping || !timeIs(job.NextPollAt, r2Posted.Add(rank.QueuedPollIntervals[0])) {
			t.Fatalf("after the round-2 post: job %s next %v, want sleeping until %v", job.Status, job.NextPollAt, r2Posted.Add(4*time.Minute))
		}
		f.clk.Set(*job.NextPollAt)
		h.drain(t)
		job = h.job(t, res.JobID)
		want := r2Posted.Add(rank.QueuedPollIntervals[0] + rank.QueuedPollIntervals[1])
		if job.Status != jobs.StatusSleeping || !timeIs(job.NextPollAt, want) {
			t.Fatalf("after the first round-2 poll: job %s next %v, want sleeping until %v", job.Status, job.NextPollAt, want)
		}
		if cp := h.lastCheckpoint(t, res.JobID, "r2_poll"); len(cp.PendingTasks) != 1 || cp.PendingTasks[0].KeywordID != prev.ID || cp.PollRound != 1 {
			t.Fatalf("r2_poll checkpoint pending %+v round %d, want kw prev pending at round 1", cp.PendingTasks, cp.PollRound)
		}
		f.clk.Set(*job.NextPollAt)
		h.drain(t)

		job = h.job(t, res.JobID)
		if job.Status != jobs.StatusPartial || job.AttemptCount != 1 {
			t.Fatalf("job = %s attempt %d (%v), want partial at attempt 1", job.Status, job.AttemptCount, job.ErrorMessage)
		}
		if n := len(f.fake.Posts()); n != 2 {
			t.Fatalf("task_posts at the end = %d, want 2", n)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunPartial || run.KeywordsChecked != 2 || !timeIs(run.CompletedAt, f.clk.Now()) ||
			!strPtrIs(run.ErrorMessage, "Checked 2 keyword(s). Not checked: kw drop (desktop).") {
			t.Fatalf("run = %s checked %d at %v message %s, want partial, 2, at the job clock, kw drop not checked",
				run.Status, run.KeywordsChecked, run.CompletedAt, fmtStrPtr(run.ErrorMessage))
		}
		snaps := runSnapshots(t, f, res.RunID)
		if s, ok := snaps[taskTag(prev, rank.DeviceDesktop)]; !ok || !intPtrEq(s.Position, 3) {
			t.Fatalf("(a) kw prev snapshot = %+v (%v), want the recovered position 3", s, ok)
		}
		if s, ok := snaps[taskTag(drop, rank.DeviceDesktop)]; ok {
			t.Fatalf("(b) kw drop snapshot = %+v, want the unconfirmed NULL deleted", s)
		}
		if s, ok := snaps[taskTag(never, rank.DeviceDesktop)]; !ok || s.Position != nil {
			t.Fatalf("(d) kw never snapshot = %+v (%v), want a kept NULL", s, ok)
		}
		if old := runSnapshots(t, f, run1.ID); len(old) != 3 {
			t.Fatalf("run 1 snapshots = %d, want all 3 untouched", len(old))
		}

		// Latest results keep #5 for kw drop; the Run 2 matrix cell is not checked.
		latest, err := h.svc.GetLatestResults(f.ctx, cfg.ProjectID, cfg.ID, "7d")
		if err != nil {
			t.Fatalf("GetLatestResults: %v", err)
		}
		byKw := map[uuid.UUID]rank.RankResultRow{}
		for _, r := range latest.Rows {
			byKw[r.KeywordID] = r
		}
		if !intPtrEq(byKw[drop.ID].Position, 5) || !intPtrEq(byKw[prev.ID].Position, 3) || byKw[never.ID].Position != nil {
			t.Fatalf("latest positions drop %s prev %s never %s, want 5, 3, nil",
				fmtIntPtr(byKw[drop.ID].Position), fmtIntPtr(byKw[prev.ID].Position), fmtIntPtr(byKw[never.ID].Position))
		}
		matrix, err := h.svc.GetPositionMatrix(f.ctx, cfg.ProjectID, cfg.ID, rank.DeviceDesktop, 12, nil)
		if err != nil {
			t.Fatalf("GetPositionMatrix: %v", err)
		}
		var dropCell, prevCell *rank.MatrixCell
		for i, c := range matrix.Cells {
			if c.RunID != res.RunID {
				continue
			}
			switch c.KeywordID {
			case drop.ID:
				dropCell = &matrix.Cells[i]
			case prev.ID:
				prevCell = &matrix.Cells[i]
			}
		}
		if dropCell == nil || dropCell.Checked || prevCell == nil || !prevCell.Checked || !intPtrEq(prevCell.Position, 3) {
			t.Fatalf("run 2 matrix cells drop %+v prev %+v, want drop unchecked and prev checked at 3", dropCell, prevCell)
		}

		// partial marks the config successful at the job clock and clears the skip reason.
		if got := mustConfig(t, f, cfg); !timeIs(got.LastSuccessfulRunAt, f.clk.Now()) || got.LastSkipReason != nil {
			t.Fatalf("config last_successful_run_at %v skip %s, want %v and nil", got.LastSuccessfulRunAt, fmtStrPtr(got.LastSkipReason), f.clk.Now())
		}
		phases := eventPhases(h.events.forRun(res.RunID))
		if !slices.Contains(phases, "r2_retry") || !slices.Contains(phases, "goto_unwrap") || phases[len(phases)-1] != "partial" {
			t.Fatalf("rank.progress phases = %v, want r2_retry and goto_unwrap, ending partial", phases)
		}

		// (c) A never-ranked keyword ranking on mobile makes its desktop NULL a
		// SuspectMiss: desktop is re-read and the still-NULL result is deleted.
		sib := mustCreateConfig(t, f, h.svc, f.project.ID, rank.CreateConfigRequest{
			Domain: "sibling.example.com", Devices: rankStrPtr(rank.DevicesBoth), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		sibKw := seedKeywords(t, f, sib, "kw sibling")[0]
		f.fake.ScriptTask(taskTag(sibKw, rank.DeviceMobile), rankedRound("sibling.example.com", 3))
		f.fake.ScriptTask(taskTag(sibKw, rank.DeviceDesktop), noResultsRound(), noResultsRound())
		// A crash between the round-2 post and its r2_poll checkpoint replays the
		// cached r2:pass1:post:0 output instead of posting (and paying) again.
		h.store.failNextSave("r2_poll")
		res = mustTrigger(t, f, h.svc, sib, rank.TriggerRunRequest{})
		if job := h.runToEnd(t, res.JobID); job.Status != jobs.StatusPartial || job.AttemptCount != 2 {
			t.Fatalf("sibling job = %s attempt %d (%v), want partial after one replay", job.Status, job.AttemptCount, job.ErrorMessage)
		}
		posts = f.fake.Posts()
		if len(posts) != 4 || len(posts[2]) != 2 || !slices.Equal(postTags(posts[3]), []string{taskTag(sibKw, rank.DeviceDesktop)}) {
			t.Fatalf("sibling task_posts = %d (last %v), want round 1 for both devices then desktop only", len(posts), postTags(posts[len(posts)-1]))
		}
		if steps := jobStep(t, f, res.JobID, "r2:"); len(steps) != 1 || steps[0].StepKey != "r2:pass1:post:0" {
			t.Fatalf("sibling round-2 steps = %+v, want only r2:pass1:post:0", steps)
		}
		if n := len(paidLedger(t, f)); n != 4 {
			t.Fatalf("paid ledger rows = %d, want 4 (one per post)", n)
		}
		if run := mustGetRun(t, f, sib, res.RunID); !sameFloat(run.ActualCostUSD, 3*0.00165) {
			t.Fatalf("sibling run cost = %v, want 3 tasks at 0.00165", run.ActualCostUSD)
		}
		snaps = runSnapshots(t, f, res.RunID)
		if s, ok := snaps[taskTag(sibKw, rank.DeviceMobile)]; !ok || !intPtrEq(s.Position, 3) {
			t.Fatalf("(c) mobile snapshot = %+v (%v), want position 3", s, ok)
		}
		if s, ok := snaps[taskTag(sibKw, rank.DeviceDesktop)]; ok {
			t.Fatalf("(c) desktop snapshot = %+v, want the false NULL deleted", s)
		}
		run = mustGetRun(t, f, sib, res.RunID)
		if run.Status != rank.RunPartial || !strPtrIs(run.ErrorMessage, "Checked 1 keyword(s). Not checked: kw sibling (desktop).") {
			t.Fatalf("sibling run = %s %s, want partial with kw sibling (desktop) not checked", run.Status, fmtStrPtr(run.ErrorMessage))
		}
	})
}

// ---------------------------------------------------------------------------
// Phase 3: carried-straggler-only fast path (G4)
// ---------------------------------------------------------------------------

func TestRankCheckJob_StragglerOnlyFastPath(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, kws := h.newDesktopTracker(t, "example.com", 100)
		stragglers := map[uuid.UUID]bool{kws[10].ID: true, kws[77].ID: true}
		for _, k := range kws {
			if stragglers[k.ID] {
				f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), fakeRound{Status: 40602}, rankedRound("www.example.com", 7))
			} else {
				f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), rankedRound("www.example.com", 5))
			}
		}
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		posted := f.clk.Now()
		f.clk.Advance(4 * time.Minute)
		h.drain(t)

		// All 98 answered with positions, so nothing is re-posted: the two carried
		// stragglers are polled straight away (at +4m) and land.
		if n := len(f.fake.Posts()); n != 1 {
			t.Fatalf("task_posts = %d, want 1", n)
		}
		if steps := jobStep(t, f, res.JobID, "r2:pass"); len(steps) != 0 {
			t.Fatalf("round-2 steps = %+v, want none", steps)
		}
		cp := h.lastCheckpoint(t, res.JobID, "r2_poll")
		if len(cp.PendingTasks) != 2 || len(cp.CarriedStragglers) != 0 || cp.PollRound != 0 || len(cp.PolledKeys) != 2 || cp.RetryPass != 1 {
			t.Fatalf("r2_poll checkpoint pending %d carried %d round %d polled %v pass %d, want 2, 0, 0, the 2 straggler keys, 1",
				len(cp.PendingTasks), len(cp.CarriedStragglers), cp.PollRound, cp.PolledKeys, cp.RetryPass)
		}
		if n := f.fake.TaskGets(); n != 102 {
			t.Fatalf("task_gets = %d, want 100 + 2 straggler reads", n)
		}
		job := h.job(t, res.JobID)
		if job.Status != jobs.StatusCompleted {
			t.Fatalf("job = %s (%v), want completed", job.Status, job.ErrorMessage)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunCompleted || run.KeywordsChecked != 100 || run.ErrorMessage != nil {
			t.Fatalf("run = %s checked %d message %s, want completed with 100 checked", run.Status, run.KeywordsChecked, fmtStrPtr(run.ErrorMessage))
		}
		snaps := runSnapshots(t, f, res.RunID)
		for id := range stragglers {
			s := snaps[id.String()+":"+rank.DeviceDesktop]
			// Read in the same wake as round 1 (+4m plus its 3s of batch-floor waits),
			// not a QueuedPollIntervals round later.
			if !intPtrEq(s.Position, 7) || s.CheckedAt.Before(posted.Add(4*time.Minute)) || s.CheckedAt.After(posted.Add(4*time.Minute+3*time.Second)) {
				t.Fatalf("straggler snapshot = position %s at %v, want 7 checked at +4m", fmtIntPtr(s.Position), s.CheckedAt)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Phase 4: free /goto unwrap and finalize (G6)
// ---------------------------------------------------------------------------

func TestRankCheckJob_GotoUnwrapAndFinalize(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, kws := h.newDesktopTracker(t, "example.com", 101)
		if err := f.repo.SetSkipReason(f.ctx, cfg.ID, rankStrPtr(rank.SkipNoKeywords)); err != nil {
			t.Fatalf("SetSkipReason: %v", err)
		}
		gotoURLs := make([]string, len(kws))
		resolved := map[string]string{}
		for i, k := range kws {
			gotoURLs[i] = fmt.Sprintf("https://www.google.com/goto?url=kw%d", i)
			f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), gotoItemRound(gotoURLs[i]))
			if i > 0 && i < 100 {
				resolved[gotoURLs[i]] = fmt.Sprintf("https://www.example.com/p/%d?srsltid=s%d", i, i)
			}
		}
		resolved[gotoURLs[0]] = "https://www.example.com/blog/guide?ref=1&srsltid=xyz"
		f.fake.SetGoto(resolved, http.StatusOK)

		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)

		// m13: exhaust the daily budget only once the round-1 posts have settled.
		sum, err := f.guard.Summary(f.ctx, external.BudgetSummaryQuery{})
		if err != nil {
			t.Fatalf("Summary: %v", err)
		}
		setDailyUSDLimit(f, sum.TodaySpendUSD)
		t.Cleanup(func() { setDailyUSDLimit(f, 10) })
		if sum, err = f.guard.Summary(f.ctx, external.BudgetSummaryQuery{}); err != nil || sum.RemainingDailyUSD != 0 {
			t.Fatalf("remaining daily budget = %v (%v), want 0 before the unwrap", sum.RemainingDailyUSD, err)
		}

		f.clk.Advance(4 * time.Minute)
		h.drain(t)
		if n := f.fake.GotoCalls(); n != 2 {
			t.Fatalf("goto_url_converter calls = %d, want 2 for 101 URLs", n)
		}
		snaps := runSnapshots(t, f, res.RunID)
		first := snaps[taskTag(kws[0], rank.DeviceDesktop)]
		if !intPtrEq(first.Position, 2) || first.URL == nil || *first.URL != "https://www.example.com/blog/guide?ref=1" {
			t.Fatalf("resolved snapshot = position %s url %s, want 2 at https://www.example.com/blog/guide?ref=1", fmtIntPtr(first.Position), fmtStrPtr(first.URL))
		}
		if s := snaps[taskTag(kws[42], rank.DeviceDesktop)]; !strPtrIs(s.URL, "https://www.example.com/p/42") {
			t.Fatalf("resolved snapshot 42 url = %s, want the srsltid-free target", fmtStrPtr(s.URL))
		}
		if s := snaps[taskTag(kws[100], rank.DeviceDesktop)]; !strPtrIs(s.URL, gotoURLs[100]) {
			t.Fatalf("unresolved snapshot url = %s, want the /goto URL kept", fmtStrPtr(s.URL))
		}
		job := h.job(t, res.JobID)
		if job.Status != jobs.StatusCompleted {
			t.Fatalf("job = %s (%v), want completed", job.Status, job.ErrorMessage)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunCompleted || run.ErrorMessage != nil || run.KeywordsChecked != 101 ||
			!sameFloat(run.ActualCostUSD, 0.16665) || !timeIs(run.CompletedAt, f.clk.Now()) {
			t.Fatalf("run = %s %s checked %d cost %v at %v, want completed, 101, 0.16665 at the job clock",
				run.Status, fmtStrPtr(run.ErrorMessage), run.KeywordsChecked, run.ActualCostUSD, run.CompletedAt)
		}
		if got := mustConfig(t, f, cfg); !timeIs(got.LastSuccessfulRunAt, f.clk.Now()) || got.LastSkipReason != nil {
			t.Fatalf("config last_successful_run_at %v skip %s, want %v and nil", got.LastSuccessfulRunAt, fmtStrPtr(got.LastSkipReason), f.clk.Now())
		}
		phases := eventPhases(h.events.forRun(res.RunID))
		if n := len(phases); n < 2 || phases[n-2] != "goto_unwrap" || phases[n-1] != "completed" {
			t.Fatalf("rank.progress phases = %v, want goto_unwrap then completed", phases)
		}

		// A converter 500 is logged and skipped: the run still completes with the
		// /goto URLs kept.
		setDailyUSDLimit(f, 10)
		down, downKws := h.newDesktopTracker(t, "down.example.com", 2)
		for i, k := range downKws {
			item := gotoItemRound(fmt.Sprintf("https://www.google.com/goto?url=down%d", i))
			item.Items[0]["breadcrumb"] = "https://down.example.com › guide"
			f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), item)
		}
		f.fake.SetGoto(nil, http.StatusInternalServerError)
		calls := f.fake.GotoCalls()
		res = mustTrigger(t, f, h.svc, down, rank.TriggerRunRequest{})
		if job := h.runToEnd(t, res.JobID); job.Status != jobs.StatusCompleted {
			t.Fatalf("converter-500 job = %s (%v), want completed", job.Status, job.ErrorMessage)
		}
		if f.fake.GotoCalls() == calls {
			t.Fatal("the converter was never called")
		}
		if run := mustGetRun(t, f, down, res.RunID); run.Status != rank.RunCompleted || run.KeywordsChecked != 2 {
			t.Fatalf("converter-500 run = %s checked %d, want completed with 2", run.Status, run.KeywordsChecked)
		}
		for i, k := range downKws {
			if s := runSnapshots(t, f, res.RunID)[taskTag(k, rank.DeviceDesktop)]; !strPtrIs(s.URL, fmt.Sprintf("https://www.google.com/goto?url=down%d", i)) {
				t.Fatalf("snapshot url after a converter 500 = %s, want the /goto URL", fmtStrPtr(s.URL))
			}
		}
	})
}

// TestRankCheckJob_PositionlessMatchKeepsURL: a first organic match without any rank
// is stored with a nil position at its URL (Spec 3.3 Phase 2 step 3), the /goto unwrap
// still rewrites that URL, and the latest results show it unranked at the target URL.
func TestRankCheckJob_PositionlessMatchKeepsURL(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, kws := h.newDesktopTracker(t, "example.com", 1)
		gotoURL := "https://www.google.com/goto?url=positionless"
		round := gotoItemRound(gotoURL)
		delete(round.Items[0], "rank_group")
		delete(round.Items[0], "rank_absolute")
		f.fake.ScriptTask(taskTag(kws[0], rank.DeviceDesktop), round)
		f.fake.SetGoto(map[string]string{gotoURL: "https://www.example.com/blog/guide?srsltid=abc"}, http.StatusOK)

		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		if job := h.runToEnd(t, res.JobID); job.Status != jobs.StatusCompleted {
			t.Fatalf("job = %s (%v), want completed", job.Status, job.ErrorMessage)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunCompleted || run.KeywordsChecked != 1 {
			t.Fatalf("run = %s checked %d, want completed with 1", run.Status, run.KeywordsChecked)
		}
		const want = "https://www.example.com/blog/guide"
		s := runSnapshots(t, f, res.RunID)[taskTag(kws[0], rank.DeviceDesktop)]
		if s.Position != nil || !strPtrIs(s.URL, want) {
			t.Fatalf("snapshot = position %s url %s, want no position at the unwrapped %s", fmtIntPtr(s.Position), fmtStrPtr(s.URL), want)
		}
		latest, err := h.svc.GetLatestResults(f.ctx, cfg.ProjectID, cfg.ID, "7d")
		if err != nil {
			t.Fatalf("GetLatestResults: %v", err)
		}
		if len(latest.Rows) != 1 || latest.Rows[0].Position != nil || !strPtrIs(latest.Rows[0].URL, want) || latest.Rows[0].CheckedAt == nil {
			t.Fatalf("latest rows = %+v, want one checked row with no position at %s", latest.Rows, want)
		}
	})
}

// TestRankCheckJob_FinalizeReplayRunsFinalizing: a retry that resumes at the finalize
// checkpoint (past goto_unwrap) re-enters the finalizing state, and replaying a run this
// job already closed repeats the config update at the stored completed_at.
func TestRankCheckJob_FinalizeReplayRunsFinalizing(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, _ := h.newDesktopTracker(t, "example.com", 2)
		h.repo.failMarkSucceeded.Store(true)
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		f.clk.Advance(4 * time.Minute)
		h.drain(t)

		crashed := h.job(t, res.JobID)
		if crashed.Status != jobs.StatusQueued || crashed.NextPollAt == nil {
			t.Fatalf("job after the injected failure = %s, want queued for retry", crashed.Status)
		}
		if cp := h.store.checkpoints(res.JobID); cp[len(cp)-1].Phase != "finalize" {
			t.Fatalf("last checkpoint phase = %q, want finalize", cp[len(cp)-1].Phase)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunCompleted || run.CompletedAt == nil {
			t.Fatalf("run after attempt 1 = %s, want completed", run.Status)
		}
		before := h.store.finalizingCalls(res.JobID)

		f.clk.Set(*crashed.NextPollAt)
		h.drain(t)
		if got := h.store.finalizingCalls(res.JobID) - before; got != 1 {
			t.Fatalf("EnterFinalizing calls on the finalize replay = %d, want 1", got)
		}
		if job := h.job(t, res.JobID); job.Status != jobs.StatusCompleted || job.AttemptCount != 2 {
			t.Fatalf("replayed job = %s attempt %d (%v), want completed at attempt 2", job.Status, job.AttemptCount, job.ErrorMessage)
		}
		if got := mustConfig(t, f, cfg); !timeIs(got.LastSuccessfulRunAt, *run.CompletedAt) {
			t.Fatalf("last_successful_run_at = %v, want the run's completed_at %v", got.LastSuccessfulRunAt, *run.CompletedAt)
		}
		if phases := eventPhases(h.events.forRun(res.RunID)); phases[len(phases)-1] != "completed" {
			t.Fatalf("rank.progress phases = %v, want a final completed", phases)
		}
	})
}

// ---------------------------------------------------------------------------
// Finalize: zero checked fails without retry (G4, D10)
// ---------------------------------------------------------------------------

func TestRankCheckJob_FinalizeFailedIsNonRetryable(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, kws := h.newDesktopTracker(t, "example.com", 2)
		for _, k := range kws {
			f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), failedRound())
		}
		succeeded := f.clk.Now().Add(-24 * time.Hour)
		if err := f.repo.MarkConfigSucceeded(f.ctx, cfg.ID, succeeded); err != nil {
			t.Fatalf("MarkConfigSucceeded: %v", err)
		}
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		job := h.runToEnd(t, res.JobID)

		// Both rounds failed: one round-1 post and one round-2 retry of both pairs.
		posts := f.fake.Posts()
		if len(posts) != 2 || len(posts[1]) != 2 {
			t.Fatalf("task_posts = %d, want round 1 and a round-2 retry of both tasks", len(posts))
		}
		if job.Status != jobs.StatusFailed || job.AttemptCount != 1 || job.NextPollAt != nil ||
			job.ErrorMessage == nil || !strings.Contains(*job.ErrorMessage, "No keywords could be checked.") {
			t.Fatalf("job = %s attempt %d next %v error %s, want failed at attempt 1 without a requeue",
				job.Status, job.AttemptCount, job.NextPollAt, fmtStrPtr(job.ErrorMessage))
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunFailed || run.KeywordsChecked != 0 || !strPtrIs(run.ErrorMessage, "No keywords could be checked.") ||
			!timeIs(run.CompletedAt, f.clk.Now()) {
			t.Fatalf("run = %s checked %d message %s at %v, want failed \"No keywords could be checked.\" at the job clock",
				run.Status, run.KeywordsChecked, fmtStrPtr(run.ErrorMessage), run.CompletedAt)
		}
		if got := mustConfig(t, f, cfg); !timeIs(got.LastSuccessfulRunAt, succeeded) {
			t.Fatalf("last_successful_run_at = %v, want it unchanged at %v", got.LastSuccessfulRunAt, succeeded)
		}
		if phases := eventPhases(h.events.forRun(res.RunID)); phases[len(phases)-1] != "failed" {
			t.Fatalf("rank.progress phases = %v, want a final failed", phases)
		}
		f.clk.Advance(time.Hour)
		h.drain(t)
		if again := h.job(t, res.JobID); again.Status != jobs.StatusFailed || again.AttemptCount != 1 {
			t.Fatalf("job after an hour = %s attempt %d, want still failed at attempt 1", again.Status, again.AttemptCount)
		}

		// A refused round-2 batch is that pass's failed read: it is never posted
		// again, and the run fails with the batch error.
		refused, refusedKws := h.newDesktopTracker(t, "refused.example.com", 2)
		for _, k := range refusedKws {
			f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), failedRound())
		}
		h.serp.beforePost = func(n int) {
			if n == 4 {
				f.fake.FailNextPost(50000, 0.0033)
			}
		}
		res = mustTrigger(t, f, h.svc, refused, rank.TriggerRunRequest{})
		job = h.runToEnd(t, res.JobID)
		h.serp.beforePost = nil
		if n := len(f.fake.Posts()); n != 4 {
			t.Fatalf("task_posts = %d, want 4 (no repost of the refused round-2 batch)", n)
		}
		if job.Status != jobs.StatusFailed || job.AttemptCount != 1 {
			t.Fatalf("refused job = %s attempt %d, want failed at attempt 1", job.Status, job.AttemptCount)
		}
		run = mustGetRun(t, f, refused, res.RunID)
		if run.Status != rank.RunFailed || !strPtrIs(run.ErrorMessage, "Our search data provider did not accept every rank check task.") ||
			!sameFloat(run.ActualCostUSD, 2*0.00165+0.0033) {
			t.Fatalf("refused run = %s %s cost %v, want failed with the batch error at 0.0066", run.Status, fmtStrPtr(run.ErrorMessage), run.ActualCostUSD)
		}
	})
}

// ---------------------------------------------------------------------------
// Cancellation (D10)
// ---------------------------------------------------------------------------

func TestRankCheckJob_CancelRequested(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)

		// A running job in r1_poll sees the request before its next chunk.
		cfg, _ := h.newDesktopTracker(t, "example.com", 2)
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		h.store.setBeforeCancelCheck(func(jobID uuid.UUID) {
			if jobID == res.JobID {
				if _, err := h.engine.Cancel(f.ctx, jobID); err != nil {
					t.Errorf("Cancel(running): %v", err)
				}
			}
		})
		f.clk.Advance(4 * time.Minute)
		gets := f.fake.TaskGets()
		h.drain(t)
		h.store.setBeforeCancelCheck(nil)

		if n := f.fake.TaskGets() - gets; n != 0 {
			t.Fatalf("task_gets after the cancel request = %d, want 0", n)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunCancelled || !timeIs(run.CompletedAt, f.clk.Now()) {
			t.Fatalf("run = %s at %v, want cancelled at the job clock", run.Status, run.CompletedAt)
		}
		evs := h.events.forRun(res.RunID)
		if last := evs[len(evs)-1]; last.Phase != "cancelled" {
			t.Fatalf("last rank.progress = %+v, want cancelled", last)
		}
		job := h.job(t, res.JobID)
		if job.Status != jobs.StatusCancelled || job.AttemptCount != 1 || job.NextPollAt != nil {
			t.Fatalf("job = %s attempt %d next %v, want cancelled at attempt 1 with no retry", job.Status, job.AttemptCount, job.NextPollAt)
		}
		f.clk.Advance(time.Hour)
		h.drain(t)
		if again := h.job(t, res.JobID); again.Status != jobs.StatusCancelled || again.AttemptCount != 1 {
			t.Fatalf("job after an hour = %s attempt %d, want still cancelled", again.Status, again.AttemptCount)
		}

		// A sleeping job is cancelled at once; reconciliation closes its run and a new
		// trigger is accepted.
		sleepy, _ := h.newDesktopTracker(t, "sleepy.example.com", 2)
		res = mustTrigger(t, f, h.svc, sleepy, rank.TriggerRunRequest{})
		h.drain(t)
		if got := h.job(t, res.JobID); got.Status != jobs.StatusSleeping {
			t.Fatalf("job before cancel = %s, want sleeping", got.Status)
		}
		cancelled, err := h.engine.Cancel(f.ctx, res.JobID)
		if err != nil || cancelled.Status != jobs.StatusCancelled {
			t.Fatalf("Cancel(sleeping) = %s, %v; want cancelled", cancelled.Status, err)
		}
		if err := h.svc.ReconcileActiveRun(f.ctx, sleepy.ID); err != nil {
			t.Fatalf("ReconcileActiveRun: %v", err)
		}
		if run := mustGetRun(t, f, sleepy, res.RunID); run.Status != rank.RunCancelled {
			t.Fatalf("reconciled run = %s, want cancelled", run.Status)
		}
		next := mustTrigger(t, f, h.svc, sleepy, rank.TriggerRunRequest{})
		if next.RunID == res.RunID || next.JobID == res.JobID {
			t.Fatalf("new trigger = %+v, want a fresh run and job", next)
		}
	})
}

// ---------------------------------------------------------------------------
// Phase 0 carry-in: every budget refusal records budget_exceeded (M2)
// ---------------------------------------------------------------------------

func TestRankCheckJob_Prepare_CallerCeilingRecordsBudgetSkip(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, _ := h.newDesktopTracker(t, "example.com", 2)
		// 2 keywords fit the caller ceiling at trigger time; a third added before the
		// job runs pushes the re-priced estimate (0.0099) over it.
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{MaxCostUSD: rankPtr(0.007)})
		seedKeywords(t, f, cfg, "late keyword")
		h.drain(t)

		if job := h.job(t, res.JobID); job.Status != jobs.StatusFailed || job.AttemptCount != 1 {
			t.Fatalf("job = %s attempt %d, want failed at attempt 1", job.Status, job.AttemptCount)
		}
		if run := mustGetRun(t, f, cfg, res.RunID); run.Status != rank.RunFailed || !strPtrIs(run.ErrorMessage, "BUDGET_EXCEEDED") {
			t.Fatalf("run = %s %s, want failed BUDGET_EXCEEDED", run.Status, fmtStrPtr(run.ErrorMessage))
		}
		if got := mustConfig(t, f, cfg); !strPtrIs(got.LastSkipReason, rank.SkipBudgetExceeded) {
			t.Fatalf("skip reason = %s, want %s", fmtStrPtr(got.LastSkipReason), rank.SkipBudgetExceeded)
		}
		if n := len(f.fake.Posts()); n != 0 {
			t.Fatalf("task_posts = %d, want 0", n)
		}
	})
}
