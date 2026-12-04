package rank_test

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

// seedSnap is one snapshot of a seeded run; a nil pos is an answered read with no match.
type seedSnap struct {
	kw  uuid.UUID
	pos *int
}

// seedRun stores a finished run started at startedAt whose desktop snapshots are
// checked at startedAt+1m; the run completes at startedAt+2m with status.
func seedRun(t *testing.T, f *rankFixture, cfg rank.Config, startedAt time.Time, status string, subset bool, keywordsTotal int, snaps ...seedSnap) rank.Run {
	t.Helper()
	run, err := f.repo.TryCreateRun(f.ctx, rank.Run{
		ConfigID: cfg.ID, ProjectID: cfg.ProjectID, Trigger: rank.TriggerManual, Status: rank.RunRunning,
		IsSubsetRun: subset, KeywordsTotal: keywordsTotal, StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("TryCreateRun at %v: %v", startedAt, err)
	}
	rows := make([]rank.Snapshot, 0, len(snaps))
	for _, s := range snaps {
		rows = append(rows, rank.Snapshot{
			RunID: run.ID, ConfigID: cfg.ID, ProjectID: cfg.ProjectID, KeywordID: s.kw, Keyword: "seeded",
			Device: rank.DeviceDesktop, Position: s.pos, URL: rankStrPtr("https://example.com/p"), CheckedAt: startedAt.Add(time.Minute),
		})
	}
	if len(rows) > 0 {
		if _, err := f.repo.InsertSnapshots(f.ctx, rows); err != nil {
			t.Fatalf("InsertSnapshots: %v", err)
		}
	}
	done := startedAt.Add(2 * time.Minute)
	if ok, err := f.repo.TransitionRun(f.ctx, run.ID, rank.RunUpdate{Status: status, KeywordsChecked: rankPtr(len(snaps)), CompletedAt: &done}); err != nil || !ok {
		t.Fatalf("TransitionRun(%s) = %v, %v", status, ok, err)
	}
	return mustGetRun(t, f, cfg, run.ID)
}

func desktopManual(dom string) rank.CreateConfigRequest {
	return rank.CreateConfigRequest{Domain: dom, Devices: rankStrPtr(rank.DeviceDesktop), ScheduleInterval: rankStrPtr(rank.IntervalManual)}
}

func intPtrEq(got *int, want int) bool { return got != nil && *got == want }

func fmtIntPtr(p *int) string {
	if p == nil {
		return "nil"
	}
	return strconv.Itoa(*p)
}

func TestComputeDelta(t *testing.T) {
	cases := []struct {
		name              string
		current, baseline *int
		want              *int
	}{
		{"improved", rankPtr(4), rankPtr(12), rankPtr(8)},
		{"dropped", rankPtr(9), rankPtr(6), rankPtr(-3)},
		{"unchanged", rankPtr(5), rankPtr(5), rankPtr(0)},
		{"no current", nil, rankPtr(5), nil},
		{"no baseline", rankPtr(5), nil, nil},
		{"neither", nil, nil, nil},
	}
	for _, tc := range cases {
		got := rank.ComputeDelta(tc.current, tc.baseline)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: ComputeDelta = %s, want %s", tc.name, fmtIntPtr(got), fmtIntPtr(tc.want))
		}
	}
}

func TestService_GetLatestResults_DeltasFallbackAndRunStatus(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		ctx := f.ctx
		cfg := mustCreateConfig(t, f, svc, pid, desktopManual("example.com"))
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"kw one", "kw two"}})
		kws := storedKeywords(t, f, cfg)
		kw1, kw2 := kws["kw one"].ID, kws["kw two"].ID
		if _, err := svc.SetKeywordsPinned(ctx, pid, cfg.ID, []uuid.UUID{kw2}, true); err != nil {
			t.Fatalf("SetKeywordsPinned: %v", err)
		}

		t0 := f.clk.Now()
		day := 24 * time.Hour
		seedRun(t, f, cfg, t0.Add(-35*day), rank.RunCompleted, false, 2, seedSnap{kw1, rankPtr(12)})
		older := seedRun(t, f, cfg, t0.Add(-5*day), rank.RunCompleted, false, 2, seedSnap{kw1, rankPtr(8)})
		seedRun(t, f, cfg, t0.Add(-2*day), rank.RunCompleted, false, 2, seedSnap{kw2, rankPtr(9)})
		latest := seedRun(t, f, cfg, t0, rank.RunCompleted, false, 2, seedSnap{kw1, rankPtr(4)}, seedSnap{kw2, rankPtr(6)})
		configSuccess := *older.CompletedAt
		if err := f.repo.MarkConfigSucceeded(ctx, cfg.ID, configSuccess); err != nil {
			t.Fatalf("MarkConfigSucceeded: %v", err)
		}
		f.clk.Advance(10 * time.Minute)
		latestCheckedAt := t0.Add(time.Minute)

		checkRows := func(t *testing.T, res rank.LatestResultsResponse) {
			t.Helper()
			if len(res.Rows) != 2 {
				t.Fatalf("rows = %+v, want 2", res.Rows)
			}
			// Pinned first: kw2, then kw1.
			r2, r1 := res.Rows[0], res.Rows[1]
			if r2.KeywordID != kw2 || r2.PinnedAt == nil || r1.KeywordID != kw1 || r1.PinnedAt != nil {
				t.Fatalf("row order = %s, %s; want pinned kw two first", r2.Keyword, r1.Keyword)
			}
			if !intPtrEq(r1.Position, 4) || !intPtrEq(r1.PreviousPosition, 12) || !intPtrEq(r1.Delta, 8) {
				t.Fatalf("kw one = pos %v prev %v delta %v, want 4 / 12 / +8", r1.Position, r1.PreviousPosition, r1.Delta)
			}
			if !intPtrEq(r2.Position, 6) || !intPtrEq(r2.PreviousPosition, 9) || !intPtrEq(r2.Delta, 3) {
				t.Fatalf("kw two = pos %v prev %v delta %v, want 6 / 9 / +3 (earliest fallback)", r2.Position, r2.PreviousPosition, r2.Delta)
			}
			for _, r := range res.Rows {
				if r.Device != rank.DeviceDesktop || r.CheckedAt == nil || !r.CheckedAt.Equal(latestCheckedAt) ||
					!strings.HasPrefix(r.GoogleSERPURL, "https://www.google.com/search?") || r.Keyword == "" {
					t.Fatalf("row = %+v, want desktop checked at %v with a Google SERP URL", r, latestCheckedAt)
				}
			}
		}

		res, err := svc.GetLatestResults(ctx, pid, cfg.ID, "7d")
		if err != nil {
			t.Fatalf("GetLatestResults(7d): %v", err)
		}
		if res.ComparePeriod != "7d" || res.Config.ID != cfg.ID {
			t.Fatalf("response compare %q config %s", res.ComparePeriod, res.Config.ID)
		}
		checkRows(t, res)
		if res.Run == nil || res.Run.ID != latest.ID || res.Run.Status != rank.RunCompleted || res.Run.LastRunIncomplete {
			t.Fatalf("run = %+v, want completed latest run %s", res.Run, latest.ID)
		}

		res, err = svc.GetLatestResults(ctx, pid, cfg.ID, "")
		if err != nil || res.ComparePeriod != rank.DefaultComparePeriod {
			t.Fatalf("GetLatestResults(\"\") compare = %q, %v; want 7d", res.ComparePeriod, err)
		}
		checkRows(t, res)
		if _, err := svc.GetLatestResults(ctx, pid, cfg.ID, "2d"); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetLatestResults(2d) err = %v, want ErrValidation", err)
		}

		// A later failed run with 0 snapshots keeps the T-0 freshness.
		f.clk.Advance(time.Hour)
		failedStart := f.clk.Now()
		failed, err := f.repo.TryCreateRun(ctx, rank.Run{ConfigID: cfg.ID, ProjectID: pid, Trigger: rank.TriggerManual, Status: rank.RunRunning, KeywordsTotal: 2, StartedAt: failedStart})
		if err != nil {
			t.Fatalf("TryCreateRun failed run: %v", err)
		}
		failedAt := failedStart.Add(3 * time.Minute)
		if ok, err := f.repo.TransitionRun(ctx, failed.ID, rank.RunUpdate{Status: rank.RunFailed, ErrorMessage: rankStrPtr("boom"), CompletedAt: &failedAt}); err != nil || !ok {
			t.Fatalf("fail run: %v %v", ok, err)
		}
		f.clk.Advance(5 * time.Minute)
		res, err = svc.GetLatestResults(ctx, pid, cfg.ID, "7d")
		if err != nil {
			t.Fatalf("GetLatestResults after failure: %v", err)
		}
		checkRows(t, res)
		run := res.Run
		if run == nil || run.ID != failed.ID || run.Status != rank.RunFailed || run.ErrorMessage == nil || *run.ErrorMessage != "boom" {
			t.Fatalf("run = %+v, want the failed run with its error", run)
		}
		assertTimeEq(t, "Run.LastSuccessfulRunAt", run.LastSuccessfulRunAt, latestCheckedAt)
		assertTimeEq(t, "Run.LastRunCompletedAt", run.LastRunCompletedAt, *latest.CompletedAt)
		if run.LastRunIncomplete || run.KeywordCount != 2 || run.IsDelayed || run.MaybeStale || run.StaleReason != nil {
			t.Fatalf("run diagnostics = %+v, want complete, 2 keywords, not stale", run)
		}
		stored, err := svc.GetConfig(ctx, pid, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		assertTimeEq(t, "config last_successful_run_at", stored.LastSuccessfulRunAt, configSuccess)

		// ListRuns reports every run newest first with the shared diagnostics.
		runs, err := svc.ListRuns(ctx, pid, cfg.ID, 20)
		if err != nil || len(runs) != 5 || runs[0].ID != failed.ID || runs[1].ID != latest.ID || runs[0].KeywordCount != 2 {
			t.Fatalf("ListRuns = %d runs, %v; want 5 newest first", len(runs), err)
		}
		if _, err := svc.ListRuns(ctx, pid, cfg.ID, 101); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListRuns(101) err = %v, want ErrValidation", err)
		}

		// A 61m-old active run with nothing checked is delayed, and its provisional
		// error stays hidden. It links a live sleeping job, so it is not reconciled.
		f.clk.Advance(2 * time.Hour)
		now := f.clk.Now()
		active, err := f.repo.TryCreateRun(ctx, rank.Run{
			ConfigID: cfg.ID, ProjectID: pid, Trigger: rank.TriggerManual, Status: rank.RunRunning, KeywordsTotal: 2,
			ErrorMessage: rankStrPtr("provisional batch error"), StartedAt: now.Add(-61 * time.Minute),
		})
		if err != nil {
			t.Fatalf("TryCreateRun active: %v", err)
		}
		f.linkSleepingJob(t, active.ID, now.Add(10*time.Minute))
		res, err = svc.GetLatestResults(ctx, pid, cfg.ID, "7d")
		if err != nil {
			t.Fatalf("GetLatestResults with an active run: %v", err)
		}
		run = res.Run
		if run == nil || run.ID != active.ID || run.Status != rank.RunRunning || !run.IsDelayed || !run.MaybeStale ||
			run.StaleReason == nil || run.ErrorMessage != nil {
			t.Fatalf("active run status = %+v, want delayed, maybe stale with a reason and no error", run)
		}
		latestRun, err := svc.GetLatestRun(ctx, pid, cfg.ID)
		if err != nil || latestRun == nil || latestRun.ID != active.ID || !latestRun.IsDelayed {
			t.Fatalf("GetLatestRun = %+v, %v; want the delayed active run", latestRun, err)
		}

		// Both reads reconcile first: once the job is cancelled, the run reads cancelled.
		if _, err := f.engine.Cancel(ctx, *latestRun.JobID); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		res, err = svc.GetLatestResults(ctx, pid, cfg.ID, "7d")
		if err != nil || res.Run == nil || res.Run.ID != active.ID || res.Run.Status != rank.RunCancelled ||
			res.Run.ErrorMessage == nil || res.Run.IsDelayed || res.Run.MaybeStale {
			t.Fatalf("GetLatestResults after cancel = %+v, %v; want the reconciled cancelled run", res.Run, err)
		}

		// A partial latest finished run is reported as incomplete.
		partialCfg := mustCreateConfig(t, f, svc, pid, desktopManual("example.org"))
		mustAddKeywords(t, f, svc, partialCfg, rank.AddKeywordsRequest{Keywords: []string{"partial kw"}})
		pkw := storedKeywords(t, f, partialCfg)["partial kw"].ID
		partialRun := seedRun(t, f, partialCfg, f.clk.Now().Add(-time.Hour), rank.RunPartial, false, 1, seedSnap{pkw, rankPtr(3)})
		// Finalization stamps the config after the snapshot, so the config column wins.
		if err := f.repo.MarkConfigSucceeded(ctx, partialCfg.ID, *partialRun.CompletedAt); err != nil {
			t.Fatalf("MarkConfigSucceeded: %v", err)
		}
		partial, err := svc.GetLatestRun(ctx, pid, partialCfg.ID)
		if err != nil || partial == nil || partial.Status != rank.RunPartial || !partial.LastRunIncomplete {
			t.Fatalf("partial GetLatestRun = %+v, %v; want last_run_incomplete", partial, err)
		}
		assertTimeEq(t, "partial Run.LastSuccessfulRunAt", partial.LastSuccessfulRunAt, *partialRun.CompletedAt)

		// A sleeping job overdue for its poll by more than 15m is maybe stale.
		pollCfg := mustCreateConfig(t, f, svc, pid, desktopManual("example.net"))
		mustAddKeywords(t, f, svc, pollCfg, rank.AddKeywordsRequest{Keywords: []string{"poll kw"}})
		pollRun, err := f.repo.TryCreateRun(ctx, rank.Run{
			ConfigID: pollCfg.ID, ProjectID: pid, Trigger: rank.TriggerManual, Status: rank.RunRunning, KeywordsTotal: 1,
			StartedAt: f.clk.Now().Add(-5 * time.Minute),
		})
		if err != nil {
			t.Fatalf("TryCreateRun poll run: %v", err)
		}
		jobID := f.linkSleepingJob(t, pollRun.ID, f.clk.Now().Add(-16*time.Minute))
		stale, err := svc.GetLatestRun(ctx, pid, pollCfg.ID)
		if err != nil || stale == nil || stale.IsDelayed || !stale.MaybeStale || stale.StaleReason == nil {
			t.Fatalf("overdue poll GetLatestRun = %+v, %v; want maybe stale, not delayed", stale, err)
		}
		f.setJobSleeping(t, jobID, f.clk.Now().Add(-14*time.Minute))
		fresh, err := svc.GetLatestRun(ctx, pid, pollCfg.ID)
		if err != nil || fresh == nil || fresh.MaybeStale || fresh.StaleReason != nil {
			t.Fatalf("poll overdue by 14m GetLatestRun = %+v, %v; want not stale", fresh, err)
		}
		// A running job whose worker lease expired is maybe stale.
		f.setJobRunning(t, jobID, f.clk.Now().Add(-time.Second))
		leased, err := svc.GetLatestRun(ctx, pid, pollCfg.ID)
		if err != nil || leased == nil || leased.Status != rank.RunRunning || !leased.MaybeStale || leased.StaleReason == nil {
			t.Fatalf("expired lease GetLatestRun = %+v, %v; want maybe stale", leased, err)
		}
		f.setJobRunning(t, jobID, f.clk.Now().Add(time.Minute))
		if leased, err = svc.GetLatestRun(ctx, pid, pollCfg.ID); err != nil || leased == nil || leased.MaybeStale {
			t.Fatalf("live lease GetLatestRun = %+v, %v; want not stale", leased, err)
		}

		f.setJobFailed(t, jobID)
		closed, err := svc.GetLatestRun(ctx, pid, pollCfg.ID)
		if err != nil || closed == nil || closed.ID != pollRun.ID || closed.Status != rank.RunFailed || closed.CompletedAt == nil {
			t.Fatalf("GetLatestRun after the job failed = %+v, %v; want the reconciled failed run", closed, err)
		}
	})
}

// linkSleepingJob enqueues a rank_check job, puts it to sleep until nextPollAt and links
// it to runID.
func (f *rankFixture) linkSleepingJob(t *testing.T, runID uuid.UUID, nextPollAt time.Time) uuid.UUID {
	t.Helper()
	pid := f.project.ID
	job, err := f.engine.Enqueue(f.ctx, jobs.EnqueueRequest{ProjectID: &pid, JobType: rank.JobTypeRankCheck, Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	f.setJobSleeping(t, job.ID, nextPollAt)
	if err := f.repo.AttachRunJob(f.ctx, runID, job.ID); err != nil {
		t.Fatalf("AttachRunJob: %v", err)
	}
	return job.ID
}

func TestService_GetLatestRun_OverdueScheduleIsMaybeStale(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		awayFromWallClock(f)
		cfg := mustCreateConfig(t, f, svc, f.project.ID, rank.CreateConfigRequest{Domain: "example.com", Devices: rankStrPtr(rank.DeviceDesktop)})
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"scheduled kw"}})
		kw := storedKeywords(t, f, cfg)["scheduled kw"].ID
		seedRun(t, f, cfg, f.clk.Now(), rank.RunCompleted, false, 1, seedSnap{kw, rankPtr(2)})
		due := f.schedule(t, cfg).NextRunAt

		f.clk.Set(due.Add(rank.DelayedNoticeAfter - time.Second))
		st, err := svc.GetLatestRun(f.ctx, f.project.ID, cfg.ID)
		if err != nil || st == nil || st.MaybeStale {
			t.Fatalf("GetLatestRun before the notice window = %+v, %v; want not stale", st, err)
		}
		f.clk.Set(due.Add(rank.DelayedNoticeAfter))
		st, err = svc.GetLatestRun(f.ctx, f.project.ID, cfg.ID)
		if err != nil || st == nil || !st.MaybeStale || st.StaleReason == nil || st.IsDelayed {
			t.Fatalf("GetLatestRun with an overdue schedule = %+v, %v; want maybe stale with a reason", st, err)
		}
	})
}

func TestService_TrendMatrixAndHistory(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		ctx := f.ctx
		cfg := mustCreateConfig(t, f, svc, pid, desktopManual("example.com"))
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: numberedKeywords("kw", 6)})
		kws := storedKeywords(t, f, cfg)
		k := func(i int) uuid.UUID { return kws[numberedKeywords("kw", 6)[i-1]].ID }

		buckets := func() []seedSnap {
			return []seedSnap{{k(1), rankPtr(2)}, {k(2), rankPtr(7)}, {k(3), rankPtr(15)}, {k(4), rankPtr(40)}, {k(5), nil}}
		}
		c := f.clk.Now()
		r1 := seedRun(t, f, cfg, c.Add(1*time.Hour), rank.RunCompleted, false, 10, buckets()...)
		r2 := seedRun(t, f, cfg, c.Add(2*time.Hour), rank.RunCompleted, false, 10, buckets()...)
		seedRun(t, f, cfg, c.Add(3*time.Hour), rank.RunCompleted, true, 1, seedSnap{k(2), rankPtr(1)})
		f.clk.Set(c.Add(4 * time.Hour))
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"late kw"}})
		late := storedKeywords(t, f, cfg)["late kw"].ID
		r3 := seedRun(t, f, cfg, c.Add(5*time.Hour), rank.RunCompleted, false, 10, buckets()...)
		f.clk.Set(c.Add(6 * time.Hour))

		// Trend: three non-subset runs; keywords_total and Total are both per-device
		// keyword counts, so not_checked = 10 - 5.
		trend, err := svc.GetConfigTrend(ctx, pid, cfg.ID, rank.DeviceDesktop, rank.DefaultHistoryDays)
		if err != nil || len(trend) != 3 {
			t.Fatalf("GetConfigTrend = %d points, %v; want 3", len(trend), err)
		}
		for i, want := range []rank.Run{r1, r2, r3} {
			p := trend[i]
			if p.RunID != want.ID || !p.CheckedAt.Equal(want.StartedAt) || p.KeywordsTotal != 10 || p.Top3 != 1 || p.Top4to10 != 1 ||
				p.Top11to20 != 1 || p.NotRanking != 2 || p.NotChecked != 5 {
				t.Fatalf("trend[%d] = %+v, want run %s: 1/1/1, not_ranking 2, not_checked 5", i, p, want.ID)
			}
		}
		for _, days := range []int{0, 731} {
			if _, err := svc.GetConfigTrend(ctx, pid, cfg.ID, rank.DeviceDesktop, days); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("GetConfigTrend(since_days %d) err = %v, want ErrValidation", days, err)
			}
		}
		if _, err := svc.GetConfigTrend(ctx, pid, cfg.ID, rank.DevicesBoth, 30); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetConfigTrend(both) err = %v, want ErrValidation", err)
		}

		// Matrix: the two newest runs (r2, r3).
		m, err := svc.GetPositionMatrix(ctx, pid, cfg.ID, rank.DeviceDesktop, 2, nil)
		if err != nil {
			t.Fatalf("GetPositionMatrix: %v", err)
		}
		if m.Device != rank.DeviceDesktop || len(m.Runs) != 2 || m.Runs[0].RunID != r2.ID || m.Runs[1].RunID != r3.ID ||
			!m.Runs[0].CheckedAt.Equal(r2.StartedAt) || len(m.Keywords) != 7 {
			t.Fatalf("matrix = runs %+v, %d keywords; want [r2 r3] x 7", m.Runs, len(m.Keywords))
		}
		cells := map[[2]uuid.UUID]rank.MatrixCell{}
		for _, cell := range m.Cells {
			cells[[2]uuid.UUID{cell.RunID, cell.KeywordID}] = cell
		}
		if len(m.Cells) != 13 || len(cells) != 13 {
			t.Fatalf("matrix cells = %d, want 13 (6 for r2, 7 for r3)", len(m.Cells))
		}
		if _, ok := cells[[2]uuid.UUID{r2.ID, late}]; ok {
			t.Fatal("keyword created after r2 has an r2 cell")
		}
		if cell := cells[[2]uuid.UUID{r3.ID, late}]; cell.Checked || cell.Position != nil || cell.RunID != r3.ID {
			t.Fatalf("late keyword r3 cell = %+v, want unchecked", cell)
		}
		if cell := cells[[2]uuid.UUID{r2.ID, k(6)}]; cell.Checked || cell.Position != nil || cell.RunID != r2.ID || !cell.CheckedAt.Equal(r2.StartedAt) {
			t.Fatalf("unchecked older keyword cell = %+v, want Checked false", cell)
		}
		if cell := cells[[2]uuid.UUID{r3.ID, k(1)}]; !cell.Checked || !intPtrEq(cell.Position, 2) {
			t.Fatalf("r3 kw 01 cell = %+v, want checked at 2", cell)
		}
		if cell := cells[[2]uuid.UUID{r2.ID, k(5)}]; !cell.Checked || cell.Position != nil {
			t.Fatalf("r2 kw 05 cell = %+v, want checked with no position", cell)
		}
		for _, limit := range []int{0, 27} {
			if _, err := svc.GetPositionMatrix(ctx, pid, cfg.ID, rank.DeviceDesktop, limit, nil); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("GetPositionMatrix(runLimit %d) err = %v, want ErrValidation", limit, err)
			}
		}

		// A removed keyword keeps its history and its matrix row.
		if _, err := svc.RemoveKeywords(ctx, pid, cfg.ID, []uuid.UUID{k(1)}); err != nil {
			t.Fatalf("RemoveKeywords: %v", err)
		}
		history, err := svc.GetKeywordHistory(ctx, pid, cfg.ID, k(1), rank.DefaultHistoryDays)
		if err != nil || len(history) != 3 {
			t.Fatalf("removed keyword history = %d points, %v; want 3", len(history), err)
		}
		for i, p := range history {
			if p.Device != rank.DeviceDesktop || !intPtrEq(p.Position, 2) || p.URL == nil || (i > 0 && p.CheckedAt.Before(history[i-1].CheckedAt)) {
				t.Fatalf("history[%d] = %+v, want desktop #2 oldest first", i, p)
			}
		}
		if _, err := svc.GetKeywordHistory(ctx, pid, cfg.ID, k(1), 0); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetKeywordHistory(0) err = %v, want ErrValidation", err)
		}
		// A tracked keyword without snapshots has an empty history; an id that is
		// neither tracked nor removed in this tracker is not found.
		if points, err := svc.GetKeywordHistory(ctx, pid, cfg.ID, k(6), rank.DefaultHistoryDays); err != nil || len(points) != 0 {
			t.Fatalf("unsnapshotted keyword history = %d points, %v; want 0, nil", len(points), err)
		}
		if _, err := svc.GetKeywordHistory(ctx, pid, cfg.ID, uuid.New(), rank.DefaultHistoryDays); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown keyword history err = %v, want ErrNotFound", err)
		}
		// A removed keyword whose snapshots predate the window is still known: empty, not 404.
		f.clk.Set(c.Add(3 * 24 * time.Hour))
		if points, err := svc.GetKeywordHistory(ctx, pid, cfg.ID, k(1), 1); err != nil || len(points) != 0 {
			t.Fatalf("removed keyword outside the window = %d points, %v; want 0, nil", len(points), err)
		}
		f.clk.Set(c.Add(6 * time.Hour))
		removed, err := svc.GetPositionMatrix(ctx, pid, cfg.ID, rank.DeviceDesktop, 2, rankPtr(k(1)))
		if err != nil || len(removed.Keywords) != 1 || removed.Keywords[0].KeywordID != k(1) || !removed.Keywords[0].Removed || len(removed.Cells) != 2 {
			t.Fatalf("removed keyword matrix = %+v, %v; want one Removed keyword with 2 cells", removed, err)
		}
		if _, err := svc.GetPositionMatrix(ctx, pid, cfg.ID, rank.DeviceDesktop, 2, rankPtr(uuid.New())); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown keyword matrix err = %v, want ErrNotFound", err)
		}
	})
}
