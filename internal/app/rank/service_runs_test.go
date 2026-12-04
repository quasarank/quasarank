package rank_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

// setDailyUSDLimit changes the global daily budget the BudgetGuard enforces.
func setDailyUSDLimit(f *rankFixture, usd float64) {
	f.settings.mu.Lock()
	defer f.settings.mu.Unlock()
	f.settings.settings.DailyUSDLimit = usd
}

// runCount counts every run of cfg, whatever its status.
func runCount(t *testing.T, f *rankFixture, cfg rank.Config) int {
	t.Helper()
	runs, err := f.repo.ListRuns(f.ctx, cfg.ID, 100)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	return len(runs)
}

func mustGetRun(t *testing.T, f *rankFixture, cfg rank.Config, runID uuid.UUID) rank.Run {
	t.Helper()
	run, err := f.repo.GetRun(f.ctx, cfg.ProjectID, cfg.ID, runID)
	if err != nil {
		t.Fatalf("GetRun(%s): %v", runID, err)
	}
	return run
}

func mustTrigger(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config, req rank.TriggerRunRequest) rank.TriggerRunResult {
	t.Helper()
	res, err := svc.TriggerRun(f.ctx, cfg.ProjectID, cfg.ID, req)
	if err != nil {
		t.Fatalf("TriggerRun(%+v): %v", req, err)
	}
	return res
}

func jobPayload(t *testing.T, f *rankFixture, jobID uuid.UUID) (jobs.Job, rank.RankCheckPayload) {
	t.Helper()
	job, err := f.jobsRepo.GetJob(f.ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob(%s): %v", jobID, err)
	}
	var payload rank.RankCheckPayload
	if err := json.Unmarshal(job.PayloadJSON, &payload); err != nil {
		t.Fatalf("decode payload %s: %v", job.PayloadJSON, err)
	}
	return job, payload
}

func finishRun(t *testing.T, f *rankFixture, runID uuid.UUID, status string) {
	t.Helper()
	done := f.clk.Now()
	if ok, err := f.repo.TransitionRun(f.ctx, runID, rank.RunUpdate{Status: status, CompletedAt: &done}); err != nil || !ok {
		t.Fatalf("TransitionRun(%s -> %s) = %v, %v", runID, status, ok, err)
	}
}

func sameFloat(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestService_TriggerRun_GuardsAndActiveConflict(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		ctx := f.ctx
		callsBefore := f.fake.TotalCalls()

		cfg := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{
			Domain: "example.com", Devices: rankStrPtr(rank.DeviceDesktop), SERPDepth: rankPtr(10),
			ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: numberedKeywords("crm tool", 1000)})

		// 1,000 desktop keywords at depth 10: $2.40 across 10 batches passes the $2.00
		// single-call limit (largest batch $0.12) within the $10 daily limit.
		res := mustTrigger(t, f, svc, cfg, rank.TriggerRunRequest{})
		if !res.OK || res.RunID == uuid.Nil || res.JobID == uuid.Nil || !sameFloat(res.EstimatedCostUSD, 2.40) {
			t.Fatalf("TriggerRun = %+v, want OK at 2.40", res)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		if run.Status != rank.RunPending || run.Trigger != rank.TriggerManual || run.KeywordsTotal != 1000 ||
			run.IsSubsetRun || !sameFloat(run.EstimatedCostUSD, 2.40) || run.JobID == nil || *run.JobID != res.JobID ||
			!run.StartedAt.Equal(f.clk.Now()) {
			t.Fatalf("run = %+v, want pending manual 1000/2.40 linked to job %s at %v", run, res.JobID, f.clk.Now())
		}
		job, payload := jobPayload(t, f, res.JobID)
		if job.JobType != rank.JobTypeRankCheck || job.ProjectID == nil || *job.ProjectID != pid {
			t.Fatalf("job = %s project %v, want rank_check for %s", job.JobType, job.ProjectID, pid)
		}
		if payload.RunID == nil || *payload.RunID != res.RunID || payload.Trigger != rank.TriggerManual ||
			payload.ConfigID != cfg.ID || payload.ProjectID != pid || len(payload.KeywordIDs) != 0 || payload.MaxCostUSD != nil {
			t.Fatalf("payload = %s, want run_id %s trigger manual", job.PayloadJSON, res.RunID)
		}

		// A second trigger is blocked by the active run.
		_, err := svc.TriggerRun(ctx, pid, cfg.ID, rank.TriggerRunRequest{})
		var conflict *rank.ActiveRunConflictError
		if !errors.As(err, &conflict) || conflict.RunID != res.RunID || !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("second TriggerRun err = %v, want *ActiveRunConflictError{%s} wrapping ErrConflict", err, res.RunID)
		}
		if n := f.jobCount(t, pid); n != 1 {
			t.Fatalf("jobs after conflict = %d, want 1", n)
		}
		finishRun(t, f, res.RunID, rank.RunFailed)

		// The caller ceiling refuses before any row.
		if _, err := svc.TriggerRun(ctx, pid, cfg.ID, rank.TriggerRunRequest{MaxCostUSD: rankPtr(1.00)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("MaxCostUSD 1.00 err = %v, want ErrValidation", err)
		}
		if n := runCount(t, f, cfg); n != 1 {
			t.Fatalf("runs after ceiling refusal = %d, want 1", n)
		}

		// Daily headroom refuses with ErrBudgetExceeded and records the skip reason.
		setDailyUSDLimit(f, 1.00)
		if _, err := svc.TriggerRun(ctx, pid, cfg.ID, rank.TriggerRunRequest{}); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("daily 1.00 err = %v, want ErrBudgetExceeded", err)
		}
		setDailyUSDLimit(f, 10.00)
		stored, err := svc.GetConfig(ctx, pid, cfg.ID)
		if err != nil || stored.LastSkipReason == nil || *stored.LastSkipReason != rank.SkipBudgetExceeded {
			t.Fatalf("skip reason = %v, %v; want budget_exceeded", stored.LastSkipReason, err)
		}
		if n := runCount(t, f, cfg); n != 1 {
			t.Fatalf("runs after budget refusal = %d, want 1", n)
		}
		if n := f.jobCount(t, pid); n != 1 {
			t.Fatalf("jobs after refusals = %d, want 1", n)
		}

		// A subset with a keyword of another tracker is not found; a valid subset runs.
		other := mustCreateConfig(t, f, svc, pid, manualConfig("example.org"))
		mustAddKeywords(t, f, svc, other, rank.AddKeywordsRequest{Keywords: []string{"foreign keyword"}})
		foreign := storedKeywords(t, f, other)["foreign keyword"].ID
		kws, err := f.repo.ListKeywords(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("ListKeywords: %v", err)
		}
		subset := []uuid.UUID{kws[0].ID, kws[1].ID, kws[2].ID}
		if _, err := svc.TriggerRun(ctx, pid, cfg.ID, rank.TriggerRunRequest{KeywordIDs: []uuid.UUID{kws[0].ID, foreign}}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("foreign subset err = %v, want ErrNotFound", err)
		}
		if n := runCount(t, f, cfg); n != 1 {
			t.Fatalf("runs after foreign subset = %d, want 1", n)
		}
		sub := mustTrigger(t, f, svc, cfg, rank.TriggerRunRequest{KeywordIDs: subset, MaxCostUSD: rankPtr(0.50)})
		subRun := mustGetRun(t, f, cfg, sub.RunID)
		if !subRun.IsSubsetRun || subRun.KeywordsTotal != 3 || !sameFloat(sub.EstimatedCostUSD, 0.0072) {
			t.Fatalf("subset run = %+v (estimate %v), want subset of 3 at 0.0072", subRun, sub.EstimatedCostUSD)
		}
		_, subPayload := jobPayload(t, f, sub.JobID)
		gotIDs := slices.SortedFunc(slices.Values(subPayload.KeywordIDs), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		wantIDs := slices.SortedFunc(slices.Values(subset), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if !slices.Equal(gotIDs, wantIDs) || subPayload.MaxCostUSD == nil || *subPayload.MaxCostUSD != 0.50 {
			t.Fatalf("subset payload keyword_ids %v max %v, want %v and 0.50", gotIDs, subPayload.MaxCostUSD, wantIDs)
		}
		finishRun(t, f, sub.RunID, rank.RunCompleted)

		// An archived tracker and a tracker without keywords refuse with ErrValidation.
		archived := mustCreateConfig(t, f, svc, pid, manualConfig("example.net"))
		mustAddKeywords(t, f, svc, archived, rank.AddKeywordsRequest{Keywords: []string{"archived keyword"}})
		if err := svc.ArchiveConfig(ctx, pid, archived.ID); err != nil {
			t.Fatalf("ArchiveConfig: %v", err)
		}
		if _, err := svc.TriggerRun(ctx, pid, archived.ID, rank.TriggerRunRequest{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("archived TriggerRun err = %v, want ErrValidation", err)
		}
		if _, err := svc.EstimateCost(ctx, pid, archived.ID, rank.EstimateRequest{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("archived EstimateCost err = %v, want ErrValidation", err)
		}
		empty := mustCreateConfig(t, f, svc, pid, manualConfig("empty.example.com"))
		if _, err := svc.TriggerRun(ctx, pid, empty.ID, rank.TriggerRunRequest{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("zero-keyword TriggerRun err = %v, want ErrValidation", err)
		}
		if n := runCount(t, f, archived) + runCount(t, f, empty); n != 0 {
			t.Fatalf("runs on refused trackers = %d, want 0", n)
		}

		// 5 tracked + 5 placeholder keywords, both devices, depth 20: $0.066 (66 credits).
		priced := mustCreateConfig(t, f, svc, pid, manualConfig("priced.example.com"))
		mustAddKeywords(t, f, svc, priced, rank.AddKeywordsRequest{Keywords: numberedKeywords("priced", 5)})
		est, err := svc.EstimateCost(ctx, pid, priced.ID, rank.EstimateRequest{AdditionalKeywordCount: 5})
		if err != nil || est.KeywordCount != 10 || !sameFloat(est.EstimatedCostUSD, 0.066) || est.EstimatedCostCredits != 66 ||
			est.DevicesCount != 2 || est.TotalTasks != 20 {
			t.Fatalf("EstimateCost = %+v, %v; want 10 keywords, 20 tasks, 0.066 / 66 credits", est, err)
		}
		// A subset estimate prices only the listed keywords.
		est, err = svc.EstimateCost(ctx, pid, cfg.ID, rank.EstimateRequest{KeywordIDs: subset, AdditionalKeywords: []string{"site:example.com"}})
		if err != nil || est.KeywordCount != 4 || !sameFloat(est.EstimatedCostUSD, 0.0072+0.012) {
			t.Fatalf("subset EstimateCost = %+v, %v; want 4 keywords at 0.0192", est, err)
		}

		if n := f.fake.TotalCalls(); n != callsBefore {
			t.Fatalf("fake vendor calls = %d, want 0", n-callsBefore)
		}
	})
}

// failingEnqueuer refuses every enqueue.
type failingEnqueuer struct{}

func (failingEnqueuer) Enqueue(_ context.Context, _ jobs.EnqueueRequest) (jobs.Job, error) {
	return jobs.Job{}, errors.New("enqueue refused")
}

func TestService_TriggerRun_EnqueueFailureFailsRun(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service(func(o *rank.ServiceOptions) { o.Jobs = failingEnqueuer{} })
		cfg := mustCreateConfig(t, f, svc, f.project.ID, manualConfig("example.com"))
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"crm software"}})

		if _, err := svc.TriggerRun(f.ctx, cfg.ProjectID, cfg.ID, rank.TriggerRunRequest{}); err == nil || !strings.Contains(err.Error(), "enqueue refused") {
			t.Fatalf("TriggerRun err = %v, want the enqueue error", err)
		}
		runs, err := f.repo.ListRuns(f.ctx, cfg.ID, 10)
		if err != nil || len(runs) != 1 {
			t.Fatalf("runs = %d, %v; want 1", len(runs), err)
		}
		r := runs[0]
		if r.Status != rank.RunFailed || r.CompletedAt == nil || !r.CompletedAt.Equal(f.clk.Now()) || r.ErrorMessage == nil || r.JobID != nil {
			t.Fatalf("run after enqueue failure = %+v, want failed at %v with an error and no job", r, f.clk.Now())
		}
		// The failed run no longer blocks a trigger.
		if active, err := f.repo.GetActiveRun(f.ctx, cfg.ID); err != nil || active != nil {
			t.Fatalf("active run = %+v, %v; want none", active, err)
		}
	})
}

// cancellingEnqueuer cancels the caller's request context during Enqueue and fails
// with its error, as a client disconnect mid-trigger would.
type cancellingEnqueuer struct {
	cancel context.CancelFunc
}

func (c cancellingEnqueuer) Enqueue(ctx context.Context, _ jobs.EnqueueRequest) (jobs.Job, error) {
	c.cancel()
	return jobs.Job{}, ctx.Err()
}

func TestService_TriggerRun_CancelledRequestStillFailsRun(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		svc := f.service(func(o *rank.ServiceOptions) { o.Jobs = cancellingEnqueuer{cancel: cancel} })
		cfg := mustCreateConfig(t, f, svc, f.project.ID, manualConfig("example.com"))
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"crm software"}})

		if _, err := svc.TriggerRun(ctx, cfg.ProjectID, cfg.ID, rank.TriggerRunRequest{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("TriggerRun err = %v, want context.Canceled", err)
		}
		runs, err := f.repo.ListRuns(f.ctx, cfg.ID, 10)
		if err != nil || len(runs) != 1 {
			t.Fatalf("runs = %d, %v; want 1", len(runs), err)
		}
		r := runs[0]
		if r.Status != rank.RunFailed || r.CompletedAt == nil || !r.CompletedAt.Equal(f.clk.Now()) || r.ErrorMessage == nil {
			t.Fatalf("run after a cancelled trigger = %+v, want failed at %v with an error", r, f.clk.Now())
		}
	})
}

// reconcileCase starts from a running run and drives one stale-run trigger.
type reconcileCase struct {
	name string
	// arrange brings the job behind the running run into the trigger state and returns
	// the run. It runs at the run's started_at.
	arrange func(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) rank.Run
	// holdUntil, when set, is the run age at which the run must still be active.
	holdUntil time.Duration
	// fireAt is the run age at which the trigger reconciles the run.
	fireAt  time.Duration
	want    string
	wantMsg string
}

// startRunningRun triggers a run and moves it to running, as Phase 0 would.
func startRunningRun(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) (rank.Run, uuid.UUID) {
	t.Helper()
	res := mustTrigger(t, f, svc, cfg, rank.TriggerRunRequest{})
	if ok, err := f.repo.TransitionRun(f.ctx, res.RunID, rank.RunUpdate{Status: rank.RunRunning}); err != nil || !ok {
		t.Fatalf("TransitionRun running = %v, %v", ok, err)
	}
	return mustGetRun(t, f, cfg, res.RunID), res.JobID
}

var reconcileCases = []reconcileCase{
	{
		name: "job cancelled",
		arrange: func(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) rank.Run {
			run, jobID := startRunningRun(t, f, svc, cfg)
			if _, err := f.engine.Cancel(f.ctx, jobID); err != nil {
				t.Fatalf("Cancel: %v", err)
			}
			return run
		},
		want: rank.RunCancelled, wantMsg: "cancelled",
	},
	{
		name: "job failed",
		arrange: func(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) rank.Run {
			run, jobID := startRunningRun(t, f, svc, cfg)
			f.setJobFailed(t, jobID)
			return run
		},
		want: rank.RunFailed, wantMsg: "failed",
	},
	{
		name: "job row deleted",
		arrange: func(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) rank.Run {
			run, jobID := startRunningRun(t, f, svc, cfg)
			f.deleteJob(t, jobID)
			return run
		},
		holdUntil: 34*time.Minute + 59*time.Second, fireAt: 35 * time.Minute,
		want: rank.RunFailed, wantMsg: "job is missing",
	},
	{
		name: "job_id NULL",
		arrange: func(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) rank.Run {
			run, err := f.repo.TryCreateRun(f.ctx, rank.Run{
				ConfigID: cfg.ID, ProjectID: cfg.ProjectID, Trigger: rank.TriggerManual, Status: rank.RunRunning,
				KeywordsTotal: 2, StartedAt: f.clk.Now(),
			})
			if err != nil {
				t.Fatalf("TryCreateRun: %v", err)
			}
			return run
		},
		holdUntil: 34*time.Minute + 59*time.Second, fireAt: 35 * time.Minute,
		want: rank.RunFailed, wantMsg: "job is missing",
	},
	{
		name: "sleeping job past 12h",
		arrange: func(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config) rank.Run {
			run, jobID := startRunningRun(t, f, svc, cfg)
			f.setJobSleeping(t, jobID, f.clk.Now().Add(15*time.Hour))
			return run
		},
		holdUntil: 12*time.Hour - time.Second, fireAt: 12 * time.Hour,
		want: rank.RunFailed, wantMsg: "12h",
	},
}

// runReconcileCase drives one case end to end and returns the reconciled run. At
// holdUntil the run is still active and a trigger conflicts; at fireAt the next
// TriggerRun reconciles it and succeeds.
func runReconcileCase(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config, tc reconcileCase) rank.Run {
	t.Helper()
	baseline := f.clk.Now().Add(-time.Hour)
	if err := f.repo.MarkConfigSucceeded(f.ctx, cfg.ID, baseline); err != nil {
		t.Fatalf("MarkConfigSucceeded: %v", err)
	}
	run := tc.arrange(t, f, svc, cfg)

	if tc.holdUntil > 0 {
		f.clk.Set(run.StartedAt.Add(tc.holdUntil))
		if err := svc.ReconcileActiveRun(f.ctx, cfg.ID); err != nil {
			t.Fatalf("ReconcileActiveRun at %v: %v", tc.holdUntil, err)
		}
		if got := mustGetRun(t, f, cfg, run.ID); got.Status != rank.RunRunning || got.CompletedAt != nil {
			t.Fatalf("run at %v = %s (completed %v), want running", tc.holdUntil, got.Status, got.CompletedAt)
		}
		var conflict *rank.ActiveRunConflictError
		if _, err := svc.TriggerRun(f.ctx, cfg.ProjectID, cfg.ID, rank.TriggerRunRequest{}); !errors.As(err, &conflict) || conflict.RunID != run.ID {
			t.Fatalf("TriggerRun at %v err = %v, want conflict on %s", tc.holdUntil, err, run.ID)
		}
	}
	f.clk.Set(run.StartedAt.Add(tc.fireAt))

	next := mustTrigger(t, f, svc, cfg, rank.TriggerRunRequest{})
	if next.RunID == run.ID {
		t.Fatalf("TriggerRun reused run %s", run.ID)
	}
	got := mustGetRun(t, f, cfg, run.ID)
	if got.Status != tc.want || got.CompletedAt == nil || !got.CompletedAt.Equal(f.clk.Now()) ||
		got.ErrorMessage == nil || !strings.Contains(*got.ErrorMessage, tc.wantMsg) {
		t.Fatalf("reconciled run = status %s completed %v error %v; want %s at %v mentioning %q",
			got.Status, got.CompletedAt, got.ErrorMessage, tc.want, f.clk.Now(), tc.wantMsg)
	}
	stored, err := f.repo.GetConfig(f.ctx, cfg.ProjectID, cfg.ID)
	if err != nil || stored.LastSuccessfulRunAt == nil || !stored.LastSuccessfulRunAt.Equal(baseline) {
		t.Fatalf("last_successful_run_at = %v, %v; want unchanged %v", stored.LastSuccessfulRunAt, err, baseline)
	}
	return got
}

func TestService_ReconcileActiveRun_AllFiveTriggers(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		for i, tc := range reconcileCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := mustCreateConfig(t, f, svc, f.project.ID, manualConfig(fmt.Sprintf("case%d.example.com", i)))
				mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"alpha", "beta"}})
				runReconcileCase(t, f, svc, cfg, tc)
			})
		}
	})
}

// TestReconcileActiveRun_DeletedJobViaJoin proves A30-4 and R30-F5: the GetActiveRun
// LEFT JOIN is the only job-status source, and a deleted job row nulls job_id, so the
// run is reconciled as an orphan once it is 35m old.
func TestReconcileActiveRun_DeletedJobViaJoin(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		cfg := mustCreateConfig(t, f, svc, f.project.ID, manualConfig("example.com"))
		mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"alpha"}})

		run, jobID := startRunningRun(t, f, svc, cfg)
		f.deleteJob(t, jobID)
		active, err := f.repo.GetActiveRun(f.ctx, cfg.ID)
		if err != nil || active == nil || active.Run.ID != run.ID || active.Run.JobID != nil || active.JobStatus != nil {
			t.Fatalf("active run after job delete = %+v, %v; want run %s with job_id and status nil", active, err, run.ID)
		}

		f.clk.Set(run.StartedAt.Add(34*time.Minute + 59*time.Second))
		if err := svc.ReconcileActiveRun(f.ctx, cfg.ID); err != nil {
			t.Fatalf("ReconcileActiveRun: %v", err)
		}
		if got := mustGetRun(t, f, cfg, run.ID); got.Status != rank.RunRunning || got.ErrorMessage != nil {
			t.Fatalf("run at 34m59s = %+v, want unchanged", got)
		}

		f.clk.Set(run.StartedAt.Add(rank.OrphanRunReconcileWindow))
		if err := svc.ReconcileActiveRun(f.ctx, cfg.ID); err != nil {
			t.Fatalf("ReconcileActiveRun: %v", err)
		}
		got := mustGetRun(t, f, cfg, run.ID)
		if got.Status != rank.RunFailed || got.CompletedAt == nil || !got.CompletedAt.Equal(f.clk.Now()) ||
			got.ErrorMessage == nil || !strings.Contains(*got.ErrorMessage, "job is missing") {
			t.Fatalf("run at 35m = %+v, want failed now with an error naming the missing job", got)
		}
		// Reconciling a config without an active run is a no-op.
		if err := svc.ReconcileActiveRun(f.ctx, cfg.ID); err != nil {
			t.Fatalf("ReconcileActiveRun without an active run: %v", err)
		}
	})
}
