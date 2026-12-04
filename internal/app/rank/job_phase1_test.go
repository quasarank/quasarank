package rank_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// ---------------------------------------------------------------------------
// Job harness: the real jobs engine over a recording jobs.Store (R30-F6)
// ---------------------------------------------------------------------------

var (
	errInjectedCheckpoint = errors.New("injected checkpoint save failure")
	errInjectedRepo       = errors.New("injected repository failure")
)

// savedCheckpoint is one checkpoint the job persisted.
type savedCheckpoint struct {
	jobID uuid.UUID
	cp    rank.RankCheckCheckpoint
}

// recordingStore wraps the real jobs.Store. It records every persisted rank checkpoint
// and counts cancellation checks, and can fail the first save of one phase.
type recordingStore struct {
	jobs.Store
	mu           sync.Mutex
	saved        []savedCheckpoint
	cancelChecks int
	failPhase    string
	finalizing   map[uuid.UUID]int // EnterFinalizing calls per job
	// beforeCancelCheck, when set, runs ahead of each IsCancelRequested call.
	beforeCancelCheck func(jobID uuid.UUID)
}

func (s *recordingStore) SaveCheckpoint(ctx context.Context, jobID uuid.UUID, leaseOwner, checkpointJSON string, now time.Time) error {
	var cp rank.RankCheckCheckpoint
	if err := json.Unmarshal([]byte(checkpointJSON), &cp); err != nil {
		return fmt.Errorf("recordingStore: decode checkpoint: %w", err)
	}
	s.mu.Lock()
	if s.failPhase != "" && cp.Phase == s.failPhase {
		s.failPhase = ""
		s.mu.Unlock()
		return errInjectedCheckpoint
	}
	s.mu.Unlock()
	if err := s.Store.SaveCheckpoint(ctx, jobID, leaseOwner, checkpointJSON, now); err != nil {
		return err
	}
	s.mu.Lock()
	s.saved = append(s.saved, savedCheckpoint{jobID: jobID, cp: cp})
	s.mu.Unlock()
	return nil
}

func (s *recordingStore) IsCancelRequested(ctx context.Context, jobID uuid.UUID) (bool, error) {
	s.mu.Lock()
	s.cancelChecks++
	hook := s.beforeCancelCheck
	s.mu.Unlock()
	if hook != nil {
		hook(jobID)
	}
	return s.Store.IsCancelRequested(ctx, jobID)
}

func (s *recordingStore) failNextSave(phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failPhase = phase
}

func (s *recordingStore) setBeforeCancelCheck(hook func(jobID uuid.UUID)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeCancelCheck = hook
}

func (s *recordingStore) EnterFinalizing(ctx context.Context, jobID uuid.UUID, leaseOwner string, now time.Time) error {
	s.mu.Lock()
	if s.finalizing == nil {
		s.finalizing = map[uuid.UUID]int{}
	}
	s.finalizing[jobID]++
	s.mu.Unlock()
	return s.Store.EnterFinalizing(ctx, jobID, leaseOwner, now)
}

// finalizingCalls counts the EnterFinalizing calls of jobID.
func (s *recordingStore) finalizingCalls(jobID uuid.UUID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finalizing[jobID]
}

func (s *recordingStore) cancelCheckCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancelChecks
}

// checkpoints returns the checkpoints jobID persisted, oldest first.
func (s *recordingStore) checkpoints(jobID uuid.UUID) []rank.RankCheckCheckpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []rank.RankCheckCheckpoint
	for _, sc := range s.saved {
		if sc.jobID == jobID {
			out = append(out, sc.cp)
		}
	}
	return out
}

// recordingEvents records rank.progress events.
type recordingEvents struct {
	mu     sync.Mutex
	events []rank.RankProgressEvent
}

func (r *recordingEvents) Publish(event string, payload any) {
	if event != rank.EventRankProgress {
		return
	}
	ev, ok := payload.(rank.RankProgressEvent)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

// forRun returns the run's events, oldest first.
func (r *recordingEvents) forRun(runID uuid.UUID) []rank.RankProgressEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []rank.RankProgressEvent
	for _, ev := range r.events {
		if ev.RunID == runID {
			out = append(out, ev)
		}
	}
	return out
}

// hookSERP wraps the real DataForSEO client and runs beforePost ahead of the nth
// (1-based) task_post of the test.
type hookSERP struct {
	rank.SERPGateway
	mu         sync.Mutex
	posts      int
	beforePost func(n int)
}

func (h *hookSERP) DoPaidMultiTask(ctx context.Context, req external.PaidCallRequest, decodeFn func([]external.DataForSEOTask) error) (external.PaidCallResponse, error) {
	h.mu.Lock()
	h.posts++
	n, hook := h.posts, h.beforePost
	h.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return h.SERPGateway.DoPaidMultiTask(ctx, req, decodeFn)
}

// faultRepo wraps the real repository and fails the next ListKeywords, or the next
// MarkConfigSucceeded, once armed.
type faultRepo struct {
	rank.Repository
	failListKeywords  atomic.Bool
	failMarkSucceeded atomic.Bool
}

func (r *faultRepo) MarkConfigSucceeded(ctx context.Context, configID uuid.UUID, at time.Time) error {
	if r.failMarkSucceeded.CompareAndSwap(true, false) {
		return errInjectedRepo
	}
	return r.Repository.MarkConfigSucceeded(ctx, configID, at)
}

func (r *faultRepo) ListKeywords(ctx context.Context, configID uuid.UUID) ([]rank.Keyword, error) {
	if r.failListKeywords.CompareAndSwap(true, false) {
		return nil, errInjectedRepo
	}
	return r.Repository.ListKeywords(ctx, configID)
}

type jobHarness struct {
	f      *rankFixture
	store  *recordingStore
	engine *jobs.Engine
	events *recordingEvents
	serp   *hookSERP
	repo   *faultRepo
	svc    *rank.ServiceImpl
}

// newJobHarness registers a RankCheckJob wired like production (real repo, DataForSEO
// client and BudgetGuard, fake-clock time and sleeps) on an engine over a recording store.
func newJobHarness(t *testing.T, f *rankFixture) *jobHarness {
	t.Helper()
	h := &jobHarness{
		f:      f,
		store:  &recordingStore{Store: f.bundle.Jobs},
		events: &recordingEvents{},
		serp:   &hookSERP{SERPGateway: f.dfs},
		repo:   &faultRepo{Repository: f.repo},
	}
	h.engine = jobs.NewEngine(h.store, nil, jobs.EngineConfig{Clock: f.clk.Now})
	if err := h.engine.Register(rank.NewRankCheckJob(rank.JobOptions{
		Repo:   h.repo,
		SERP:   h.serp,
		Budget: f.guard,
		Events: h.events,
		Clock:  f.clk.Now,
		Sleep:  f.clk.Sleep,
		Logger: slog.New(slog.DiscardHandler),
	})); err != nil {
		t.Fatalf("Register: %v", err)
	}
	h.svc = f.service(func(o *rank.ServiceOptions) { o.Jobs = h.engine })
	return h
}

// drain runs every due job once.
func (h *jobHarness) drain(t *testing.T) int {
	t.Helper()
	n, err := h.engine.DrainOnce(h.f.ctx, 0)
	if err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	return n
}

func (h *jobHarness) job(t *testing.T, id uuid.UUID) jobs.Job {
	t.Helper()
	job, err := h.f.jobsRepo.GetJob(h.f.ctx, id)
	if err != nil {
		t.Fatalf("GetJob(%s): %v", id, err)
	}
	return job
}

// lastCheckpoint returns the newest checkpoint jobID saved with phase.
func (h *jobHarness) lastCheckpoint(t *testing.T, jobID uuid.UUID, phase string) rank.RankCheckCheckpoint {
	t.Helper()
	cps := h.store.checkpoints(jobID)
	for i := len(cps) - 1; i >= 0; i-- {
		if cps[i].Phase == phase {
			return cps[i]
		}
	}
	phases := make([]string, len(cps))
	for i, cp := range cps {
		phases[i] = cp.Phase
	}
	t.Fatalf("job %s saved no %q checkpoint (saved phases %v)", jobID, phase, phases)
	return rank.RankCheckCheckpoint{}
}

// enqueueScheduled enqueues the payload a schedules row fires (no run_id).
func (h *jobHarness) enqueueScheduled(t *testing.T, cfg rank.Config) jobs.Job {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"config_id": cfg.ID, "project_id": cfg.ProjectID, "trigger": rank.TriggerScheduled})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	pid := cfg.ProjectID
	job, err := h.engine.Enqueue(h.f.ctx, jobs.EnqueueRequest{ProjectID: &pid, JobType: rank.JobTypeRankCheck, Payload: raw})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	return job
}

// newDesktopTracker creates a desktop manual tracker for dom with n keywords.
func (h *jobHarness) newDesktopTracker(t *testing.T, dom string, n int) (rank.Config, []rank.Keyword) {
	t.Helper()
	cfg := mustCreateConfig(t, h.f, h.svc, h.f.project.ID, desktopManual(dom))
	return cfg, seedKeywords(t, h.f, cfg, numberedKeywords("rank kw", n)...)
}

func seedKeywords(t *testing.T, f *rankFixture, cfg rank.Config, texts ...string) []rank.Keyword {
	t.Helper()
	if len(texts) == 0 {
		return nil
	}
	rows := make([]rank.NewKeyword, len(texts))
	for i, s := range texts {
		rows[i] = rank.NewKeyword{Keyword: s, CreatedAt: f.clk.Now()}
	}
	kws, err := f.repo.InsertKeywords(f.ctx, cfg.ProjectID, cfg.ID, rows)
	if err != nil || len(kws) != len(texts) {
		t.Fatalf("InsertKeywords = %d rows, %v; want %d", len(kws), err, len(texts))
	}
	return kws
}

func taskTag(kw rank.Keyword, device string) string {
	return kw.ID.String() + ":" + device
}

// paidLedger returns the project's paid spend_ledger rows.
func paidLedger(t *testing.T, f *rankFixture) []domain.SpendLedgerEntry {
	t.Helper()
	pid := f.project.ID
	rows, _, err := f.bundle.SpendLedger.ListEntries(f.ctx, domain.LedgerListFilter{ProjectID: &pid, Channel: "paid", Limit: 200})
	if err != nil {
		t.Fatalf("ListEntries(paid): %v", err)
	}
	return rows
}

func mustConfig(t *testing.T, f *rankFixture, cfg rank.Config) rank.Config {
	t.Helper()
	got, err := f.repo.GetConfig(f.ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	return got
}

func strPtrIs(p *string, want string) bool { return p != nil && *p == want }

func fmtStrPtr(p *string) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprintf("%q", *p)
}

// ---------------------------------------------------------------------------
// Phase 0: prepare
// ---------------------------------------------------------------------------

func TestRankCheckJob_Prepare_SkipsAndBudget(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)

		// A scheduled fire while another run is active records the skip and completes.
		busy, _ := h.newDesktopTracker(t, "busy.example.com", 2)
		if _, err := f.repo.TryCreateRun(f.ctx, rank.Run{
			ConfigID: busy.ID, ProjectID: busy.ProjectID, Trigger: rank.TriggerManual, Status: rank.RunRunning, StartedAt: f.clk.Now(),
		}); err != nil {
			t.Fatalf("seed active run: %v", err)
		}
		job := h.enqueueScheduled(t, busy)
		h.drain(t)
		if got := h.job(t, job.ID); got.Status != jobs.StatusCompleted {
			t.Fatalf("active-run skip job = %s (%v), want completed", got.Status, got.ErrorMessage)
		}
		if got := mustConfig(t, f, busy); !strPtrIs(got.LastSkipReason, rank.SkipActiveJobInFlight) {
			t.Fatalf("skip reason = %s, want %s", fmtStrPtr(got.LastSkipReason), rank.SkipActiveJobInFlight)
		}
		if n := runCount(t, f, busy); n != 1 {
			t.Fatalf("runs after the skip = %d, want 1", n)
		}

		// An archived tracker fails the run and completes the job.
		archived, _ := h.newDesktopTracker(t, "archived.example.com", 2)
		res := mustTrigger(t, f, h.svc, archived, rank.TriggerRunRequest{})
		if err := f.repo.ArchiveConfig(f.ctx, archived.ProjectID, archived.ID); err != nil {
			t.Fatalf("ArchiveConfig: %v", err)
		}
		h.drain(t)
		if got := h.job(t, res.JobID); got.Status != jobs.StatusCompleted {
			t.Fatalf("archived job = %s (%v), want completed", got.Status, got.ErrorMessage)
		}
		if run := mustGetRun(t, f, archived, res.RunID); run.Status != rank.RunFailed || !strPtrIs(run.ErrorMessage, "Config has been archived") || run.CompletedAt == nil || !run.CompletedAt.Equal(f.clk.Now()) {
			t.Fatalf("archived run = %s %s at %v, want failed \"Config has been archived\" at the job clock", run.Status, fmtStrPtr(run.ErrorMessage), run.CompletedAt)
		}

		// A scheduled run with no keywords fails, records no_keywords and is not retried.
		empty := mustCreateConfig(t, f, h.svc, f.project.ID, desktopManual("empty.example.com"))
		job = h.enqueueScheduled(t, empty)
		h.drain(t)
		if got := h.job(t, job.ID); got.Status != jobs.StatusFailed || got.AttemptCount != 1 {
			t.Fatalf("no-keyword job = %s attempt %d, want failed attempt 1", got.Status, got.AttemptCount)
		}
		latest, err := f.repo.GetLatestRun(f.ctx, empty.ID)
		if err != nil || latest == nil {
			t.Fatalf("GetLatestRun = %v, %v", latest, err)
		}
		if latest.Trigger != rank.TriggerScheduled || latest.JobID == nil || *latest.JobID != job.ID ||
			latest.Status != rank.RunFailed || !strPtrIs(latest.ErrorMessage, "No keywords to track") {
			t.Fatalf("no-keyword run = %+v, want a scheduled run of job %s failed \"No keywords to track\"", *latest, job.ID)
		}
		if got := mustConfig(t, f, empty); !strPtrIs(got.LastSkipReason, rank.SkipNoKeywords) {
			t.Fatalf("skip reason = %s, want %s", fmtStrPtr(got.LastSkipReason), rank.SkipNoKeywords)
		}

		// A daily budget that no longer covers the estimate fails the run before any post.
		poor, _ := h.newDesktopTracker(t, "poor.example.com", 2)
		res = mustTrigger(t, f, h.svc, poor, rank.TriggerRunRequest{})
		setDailyUSDLimit(f, 0.001)
		h.drain(t)
		setDailyUSDLimit(f, 10)
		if got := h.job(t, res.JobID); got.Status != jobs.StatusFailed || got.AttemptCount != 1 {
			t.Fatalf("budget job = %s attempt %d, want failed attempt 1", got.Status, got.AttemptCount)
		}
		if run := mustGetRun(t, f, poor, res.RunID); run.Status != rank.RunFailed || !strPtrIs(run.ErrorMessage, "BUDGET_EXCEEDED") {
			t.Fatalf("budget run = %s %s, want failed BUDGET_EXCEEDED", run.Status, fmtStrPtr(run.ErrorMessage))
		}
		if got := mustConfig(t, f, poor); !strPtrIs(got.LastSkipReason, rank.SkipBudgetExceeded) {
			t.Fatalf("skip reason = %s, want %s", fmtStrPtr(got.LastSkipReason), rank.SkipBudgetExceeded)
		}
		if n := len(f.fake.Posts()); n != 0 {
			t.Fatalf("task_posts after the refusals = %d, want 0", n)
		}

		// A queued job whose run was already failed (TriggerRun's attach-failure path)
		// exits cleanly: no vendor call, no spend.
		closed, _ := h.newDesktopTracker(t, "closed.example.com", 2)
		res = mustTrigger(t, f, h.svc, closed, rank.TriggerRunRequest{})
		finishRun(t, f, res.RunID, rank.RunFailed)
		calls, paid := f.fake.TotalCalls(), len(paidLedger(t, f))
		h.drain(t)
		if got := h.job(t, res.JobID); got.Status != jobs.StatusCompleted {
			t.Fatalf("closed-run job = %s (%v), want completed", got.Status, got.ErrorMessage)
		}
		if n := f.fake.TotalCalls() - calls; n != 0 {
			t.Fatalf("vendor calls for a closed run = %d, want 0", n)
		}
		if n := len(paidLedger(t, f)) - paid; n != 0 {
			t.Fatalf("paid ledger rows for a closed run = %d, want 0", n)
		}

		// Success: Phase 0 re-prices the reloaded keywords (closing the add race),
		// opens the 60m read window and publishes rank.progress "prepare".
		ok, kws := h.newDesktopTracker(t, "ok.example.com", 2)
		res = mustTrigger(t, f, h.svc, ok, rank.TriggerRunRequest{})
		seedKeywords(t, f, ok, "late keyword")
		start := f.clk.Now()
		h.drain(t)
		cp := h.lastCheckpoint(t, res.JobID, "r1_post")
		if cp.RunID != res.RunID || len(cp.Keywords) != len(kws)+1 || !cp.ReadsEndAt.Equal(start.Add(60*time.Minute)) {
			t.Fatalf("r1_post checkpoint run %s keywords %d reads_end_at %v, want run %s, 3 keywords, %v",
				cp.RunID, len(cp.Keywords), cp.ReadsEndAt, res.RunID, start.Add(60*time.Minute))
		}
		if cp.Domain != "ok.example.com" || cp.LocationCode != 2840 || cp.LanguageCode != "en" || cp.Devices != rank.DeviceDesktop || cp.SERPDepth != 20 {
			t.Fatalf("r1_post checkpoint market = %+v", cp)
		}
		run := mustGetRun(t, f, ok, res.RunID)
		if run.Status != rank.RunRunning || run.KeywordsTotal != 3 || !sameFloat(run.EstimatedCostUSD, 0.0099) {
			t.Fatalf("prepared run = %s total %d estimate %v, want running, 3, 0.0099", run.Status, run.KeywordsTotal, run.EstimatedCostUSD)
		}
		evs := h.events.forRun(res.RunID)
		if len(evs) == 0 || evs[0].Phase != "prepare" || evs[0].KeywordsTotal != 3 || evs[0].JobID != res.JobID ||
			evs[0].ConfigID != ok.ID || evs[0].ProjectID != ok.ProjectID {
			t.Fatalf("first rank.progress = %+v, want phase prepare for 3 keywords of job %s", evs, res.JobID)
		}

		// A scheduled fire creates its own run (job_id set); a forced prepare retry
		// adopts that run instead of conflicting with it (D22).
		sched, _ := h.newDesktopTracker(t, "sched.example.com", 2)
		h.repo.failListKeywords.Store(true)
		job = h.enqueueScheduled(t, sched)
		h.drain(t)
		failed := h.job(t, job.ID)
		if failed.Status != jobs.StatusQueued || failed.NextPollAt == nil {
			t.Fatalf("job after the injected failure = %s, want queued for retry", failed.Status)
		}
		first, err := f.repo.GetActiveRun(f.ctx, sched.ID)
		if err != nil || first == nil || first.Run.JobID == nil || *first.Run.JobID != job.ID || first.Run.Trigger != rank.TriggerScheduled {
			t.Fatalf("scheduled run after attempt 1 = %+v, %v; want an active scheduled run of job %s", first, err, job.ID)
		}
		f.clk.Set(*failed.NextPollAt)
		h.drain(t)
		if got := h.job(t, job.ID); got.Status != jobs.StatusSleeping || got.AttemptCount != 2 {
			t.Fatalf("retried job = %s attempt %d (%v), want sleeping attempt 2", got.Status, got.AttemptCount, got.ErrorMessage)
		}
		if n := runCount(t, f, sched); n != 1 {
			t.Fatalf("runs after the retry = %d, want 1 (adopted)", n)
		}
		if cp := h.lastCheckpoint(t, job.ID, "r1_post"); cp.RunID != first.Run.ID || cp.Trigger != rank.TriggerScheduled {
			t.Fatalf("retry checkpoint run %s trigger %q, want the adopted run %s", cp.RunID, cp.Trigger, first.Run.ID)
		}
	})
}

// ---------------------------------------------------------------------------
// Phase 1: paid batch posts
// ---------------------------------------------------------------------------

func TestRankCheckJob_R1PostStepsAndChargedCost(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, kws := h.newDesktopTracker(t, "example.com", 150)
		byID := make(map[uuid.UUID]rank.Keyword, len(kws))
		for _, k := range kws {
			byID[k.ID] = k
		}
		h.serp.beforePost = func(n int) {
			if n == 2 {
				f.fake.FailNextPost(50000, 0.0825)
			}
		}
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		h.serp.beforePost = nil

		posts := f.fake.Posts()
		if len(posts) != 2 || len(posts[0]) != 100 || len(posts[1]) != 50 {
			sizes := make([]int, len(posts))
			for i, p := range posts {
				sizes[i] = len(p)
			}
			t.Fatalf("task_post batch sizes = %v, want [100 50]", sizes)
		}
		seen := map[string]bool{}
		for _, batch := range posts {
			for _, task := range batch {
				tag, _ := task["tag"].(string)
				kwID, device, _ := strings.Cut(tag, ":")
				kw, known := byID[uuid.MustParse(kwID)]
				if !known || device != rank.DeviceDesktop || task["keyword"] != kw.Keyword || seen[tag] {
					t.Fatalf("task %v: tag %q does not name a fresh desktop task of its keyword", task, tag)
				}
				seen[tag] = true
				if _, hasName := task["location_name"]; hasName || task["location_code"] != float64(2840) ||
					task["language_code"] != "en" || task["device"] != "desktop" || task["os"] != "windows" ||
					task["depth"] != float64(20) || task["resolve_poisoned_results"] != true {
					t.Fatalf("national desktop task body = %v", task)
				}
			}
		}

		_, steps, err := f.jobsRepo.GetJobWithSteps(f.ctx, res.JobID)
		if err != nil {
			t.Fatalf("GetJobWithSteps: %v", err)
		}
		postSteps := map[string]jobs.JobStep{}
		for _, s := range steps {
			if strings.HasPrefix(s.StepKey, "r1:post:") {
				postSteps[s.StepKey] = s
			}
		}
		for _, key := range []string{"r1:post:0", "r1:post:1"} {
			if s, ok := postSteps[key]; !ok || s.StepKind != jobs.StepKindPaidSubmission || s.MaxRetries != 0 || s.Status != jobs.StepStatusCompleted {
				t.Fatalf("step %s = %+v, want a completed paid_submission step with max_retries 0", key, s)
			}
		}
		if len(postSteps) != 2 {
			t.Fatalf("r1 post steps = %d, want 2", len(postSteps))
		}

		cp := h.lastCheckpoint(t, res.JobID, "r1_poll")
		if len(cp.PendingTasks) != 100 || cp.FewEnoughToCarry != 2 || cp.PollRound != 0 || cp.ActualCostUSD != 0.2475 || cp.BatchError == nil {
			t.Fatalf("r1_poll checkpoint pending %d carry %d round %d cost %v batch_error %s, want 100, 2, 0, 0.2475, set",
				len(cp.PendingTasks), cp.FewEnoughToCarry, cp.PollRound, cp.ActualCostUSD, fmtStrPtr(cp.BatchError))
		}
		for _, pt := range cp.PendingTasks {
			if pt.TaskID == "" || byID[pt.KeywordID].Keyword != pt.Keyword {
				t.Fatalf("pending task %+v is not an accepted task of a tracked keyword", pt)
			}
		}
		ledger := paidLedger(t, f)
		var settled float64
		for _, row := range ledger {
			if row.ActualUSD == nil {
				t.Fatalf("unsettled paid ledger row %+v", row)
			}
			settled += *row.ActualUSD
		}
		if len(ledger) != 2 || !sameFloat(settled, 0.2475) {
			t.Fatalf("paid ledger = %d rows settling %v, want 2 rows settling 0.2475", len(ledger), settled)
		}
		if run := mustGetRun(t, f, cfg, res.RunID); !sameFloat(run.ActualCostUSD, 0.2475) {
			t.Fatalf("run actual_cost_usd = %v, want 0.2475", run.ActualCostUSD)
		}
		if evs := h.events.forRun(res.RunID); len(evs) != 2 || evs[1].Phase != "r1_post" || evs[1].PendingTasks != 100 || evs[1].NextPollAt == nil {
			t.Fatalf("rank.progress after posting = %+v, want prepare then r1_post with 100 pending and a next poll", evs)
		}

		// The accepted first batch is still polled despite the failed second batch.
		f.clk.Advance(4 * time.Minute)
		h.drain(t)
		if n := f.fake.TaskGets(); n != 100 {
			t.Fatalf("task_gets = %d, want 100", n)
		}
		next := h.lastCheckpoint(t, res.JobID, "r2_plan")
		if next.BatchError == nil || len(next.PendingTasks) != 0 || next.ActualCostUSD != 0.2475 {
			t.Fatalf("r2_plan checkpoint batch_error %s pending %d cost %v", fmtStrPtr(next.BatchError), len(next.PendingTasks), next.ActualCostUSD)
		}
		if run := mustGetRun(t, f, cfg, res.RunID); run.KeywordsChecked != 100 {
			t.Fatalf("keywords_checked = %d, want 100", run.KeywordsChecked)
		}
		// Round 2 retries the 50 refused (never answered) tasks once.
		posts = f.fake.Posts()
		if len(posts) != 3 || len(posts[2]) != 50 {
			t.Fatalf("task_posts after round 1 = %d, want a third (round-2) post of the 50 refused tasks", len(posts))
		}
		refused := map[string]bool{}
		for _, task := range posts[1] {
			refused[fmt.Sprint(task["tag"])] = true
		}
		for _, task := range posts[2] {
			if !refused[fmt.Sprint(task["tag"])] {
				t.Fatalf("round-2 task %v was not refused in round 1", task)
			}
		}

		// A city tracker sends location_name instead of location_code; mobile uses
		// android. 49 tasks carry no stragglers.
		city := mustCreateConfig(t, f, h.svc, f.project.ID, rank.CreateConfigRequest{
			Domain: "example.com", LocationName: rankStrPtr(austin), Devices: rankStrPtr(rank.DeviceMobile), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		cityKws := seedKeywords(t, f, city, numberedKeywords("city kw", 49)...)
		res = mustTrigger(t, f, h.svc, city, rank.TriggerRunRequest{})
		h.drain(t)
		posts = f.fake.Posts()
		if len(posts) != 4 || len(posts[3]) != 49 {
			t.Fatalf("city task_posts = %d (last %d tasks), want a fourth post of 49", len(posts), len(posts[len(posts)-1]))
		}
		cityIDs := map[string]bool{}
		for _, k := range cityKws {
			cityIDs[taskTag(k, rank.DeviceMobile)] = true
		}
		for _, task := range posts[3] {
			if _, hasCode := task["location_code"]; hasCode || task["location_name"] != austin ||
				task["device"] != "mobile" || task["os"] != "android" || !cityIDs[fmt.Sprint(task["tag"])] {
				t.Fatalf("city mobile task body = %v", task)
			}
		}
		if cp := h.lastCheckpoint(t, res.JobID, "r1_poll"); len(cp.PendingTasks) != 49 || cp.FewEnoughToCarry != 0 {
			t.Fatalf("49-task checkpoint pending %d carry %d, want 49, 0", len(cp.PendingTasks), cp.FewEnoughToCarry)
		}
	})
}

// ---------------------------------------------------------------------------
// Phase 2: gradient polling and straggler carry
// ---------------------------------------------------------------------------

func TestRankCheckJob_StragglerCarryAndFewEnough(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)

		// 98 of 100 answer at +4m and 2 stay queued (40602): the 2 are carried and
		// the job moves past r1_poll without another first-read round or post.
		cfg, kws := h.newDesktopTracker(t, "example.com", 100)
		stragglers := map[uuid.UUID]bool{kws[10].ID: true, kws[77].ID: true}
		for _, k := range kws {
			if stragglers[k.ID] {
				f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), fakeRound{Status: 40602})
			} else {
				f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), rankedRound("www.example.com", 5))
			}
		}
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		f.clk.Advance(4 * time.Minute)
		h.drain(t)

		cp := h.lastCheckpoint(t, res.JobID, "r2_plan")
		if len(cp.CarriedStragglers) != 2 || len(cp.PendingTasks) != 0 || cp.PollRound != 0 || cp.FirstReadTimedOut {
			t.Fatalf("r2_plan checkpoint carried %d pending %d round %d timed_out %v, want 2, 0, 0, false",
				len(cp.CarriedStragglers), len(cp.PendingTasks), cp.PollRound, cp.FirstReadTimedOut)
		}
		for _, pt := range cp.CarriedStragglers {
			if !stragglers[pt.KeywordID] || pt.TaskID == "" {
				t.Fatalf("carried %+v, want one of the two queued tasks", pt)
			}
		}
		for _, saved := range h.store.checkpoints(res.JobID) {
			if saved.Phase == "r1_poll" && saved.PollRound > 0 {
				t.Fatalf("job scheduled another first-read round: %+v", saved)
			}
		}
		// Past r1_poll, the carried stragglers are polled straight away in r2_poll and,
		// still queued, wait there for the next QueuedPollIntervals round.
		if r2 := h.lastCheckpoint(t, res.JobID, "r2_poll"); len(r2.PendingTasks) != 2 || r2.PollRound != 1 {
			t.Fatalf("r2_poll checkpoint pending %d round %d, want the 2 stragglers at round 1", len(r2.PendingTasks), r2.PollRound)
		}
		if n := len(f.fake.Posts()); n != 1 {
			t.Fatalf("task_posts = %d, want 1", n)
		}
		run := mustGetRun(t, f, cfg, res.RunID)
		snaps, err := f.repo.ListRunSnapshots(f.ctx, res.RunID)
		if err != nil || len(snaps) != 98 || run.KeywordsChecked != 98 {
			t.Fatalf("snapshots %d (%v), keywords_checked %d; want 98, 98", len(snaps), err, run.KeywordsChecked)
		}
		for _, s := range snaps {
			if !intPtrEq(s.Position, 5) || s.URL == nil || *s.URL != "https://www.example.com/page" || s.Device != rank.DeviceDesktop {
				t.Fatalf("snapshot %+v, want desktop position 5 at the ranked page", s)
			}
		}
		var last rank.RankProgressEvent
		for _, ev := range h.events.forRun(res.RunID) {
			if ev.Phase == "r1_poll" {
				last = ev
			}
		}
		if last.Phase != "r1_poll" || last.KeywordsChecked != 98 || last.StragglersCarried != 2 || last.PendingTasks != 0 || last.NextPollAt != nil {
			t.Fatalf("last r1_poll rank.progress = %+v, want 98 checked and 2 carried", last)
		}

		// 49 tasks never carry (FewEnoughToCarry 0): one queued task sleeps to +6m.
		small, smallKws := h.newDesktopTracker(t, "small.example.com", 49)
		f.fake.ScriptTask(taskTag(smallKws[3], rank.DeviceDesktop), pendingRound())
		res = mustTrigger(t, f, h.svc, small, rank.TriggerRunRequest{})
		h.drain(t)
		posted := f.clk.Now()
		f.clk.Advance(4 * time.Minute)
		h.drain(t)
		job := h.job(t, res.JobID)
		if job.Status != jobs.StatusSleeping || job.NextPollAt == nil || !job.NextPollAt.Equal(posted.Add(6*time.Minute)) {
			t.Fatalf("49-task job = %s next %v, want sleeping until %v", job.Status, job.NextPollAt, posted.Add(6*time.Minute))
		}
		cp = h.lastCheckpoint(t, res.JobID, "r1_poll")
		if cp.PollRound != 1 || len(cp.PendingTasks) != 1 || len(cp.CarriedStragglers) != 0 {
			t.Fatalf("49-task checkpoint round %d pending %d carried %d, want 1, 1, 0", cp.PollRound, len(cp.PendingTasks), len(cp.CarriedStragglers))
		}
	})
}

func TestRankCheckJob_PollConcurrencyAndThrottle(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)

		// 100 pending: 4 batches of 25 in flight together, a <= 1s floor between them.
		cfg, _ := h.newDesktopTracker(t, "example.com", 100)
		mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		f.fake.Barrier(25)
		f.clk.Advance(4 * time.Minute)
		h.drain(t)
		if got := f.fake.MaxInFlight(); got != 25 {
			t.Fatalf("MaxInFlight = %d, want 25", got)
		}
		if !(f.clk.SleepCalls() == 3 && f.clk.TotalSlept() <= 3*time.Second) {
			t.Fatalf("floor waits = %d calls, %v slept; want 3 calls, <= 3s", f.clk.SleepCalls(), f.clk.TotalSlept())
		}

		// 20 pending fit one batch: no floor wait.
		twenty, _ := h.newDesktopTracker(t, "twenty.example.com", 20)
		mustTrigger(t, f, h.svc, twenty, rank.TriggerRunRequest{})
		h.drain(t)
		f.clk.Advance(4 * time.Minute)
		sleeps, gets := f.clk.SleepCalls(), f.fake.TaskGets()
		h.drain(t)
		if n := f.fake.TaskGets() - gets; n != 20 {
			t.Fatalf("task_gets for 20 pending = %d, want 20", n)
		}
		if n := f.clk.SleepCalls() - sleeps; n != 0 {
			t.Fatalf("floor waits for 20 pending = %d, want 0", n)
		}

		// 600 pending span 2 collect chunks of 500: one cancellation check each.
		big, bigKws := h.newDesktopTracker(t, "big.example.com", 600)
		for _, k := range bigKws {
			f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), pendingRound())
		}
		res := mustTrigger(t, f, h.svc, big, rank.TriggerRunRequest{})
		h.drain(t)
		f.clk.Advance(4 * time.Minute)
		checks, gets := h.store.cancelCheckCount(), f.fake.TaskGets()
		h.drain(t)
		if n := h.store.cancelCheckCount() - checks; n != 2 {
			t.Fatalf("IsCancelRequested checks for 600 pending = %d, want 2", n)
		}
		if n := f.fake.TaskGets() - gets; n != 600 {
			t.Fatalf("task_gets for 600 pending = %d, want 600", n)
		}
		if got := f.fake.MaxInFlight(); got != 25 {
			t.Fatalf("MaxInFlight after 600 = %d, want 25", got)
		}
		if got := h.job(t, res.JobID); got.Status != jobs.StatusSleeping {
			t.Fatalf("600-pending job = %s, want sleeping", got.Status)
		}
	})
}

func TestRankCheckJob_FirstReadTimeout(t *testing.T) {
	var sum time.Duration
	for _, d := range rank.FirstReadPollIntervals {
		sum += d
	}
	if len(rank.FirstReadPollIntervals) != 21 || sum != 360*time.Minute {
		t.Fatalf("FirstReadPollIntervals = %d intervals summing %v, want 21 summing 6h", len(rank.FirstReadPollIntervals), sum)
	}
	sum = 0
	for _, d := range rank.QueuedPollIntervals {
		sum += d
	}
	if len(rank.QueuedPollIntervals) != 11 || sum != 60*time.Minute || rank.QueuedPollIntervals[0] != 4*time.Minute {
		t.Fatalf("QueuedPollIntervals = %v, want 11 intervals from 4m summing 60m", rank.QueuedPollIntervals)
	}

	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		cfg, kws := h.newDesktopTracker(t, "example.com", 2)
		for _, k := range kws {
			f.fake.ScriptTask(taskTag(k, rank.DeviceDesktop), pendingRound())
		}
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)
		posted := f.clk.Now()

		var elapsed time.Duration
		for round, interval := range rank.FirstReadPollIntervals {
			elapsed += interval
			job := h.job(t, res.JobID)
			if job.Status != jobs.StatusSleeping || job.NextPollAt == nil || !job.NextPollAt.Equal(posted.Add(elapsed)) || job.AttemptCount != 1 {
				t.Fatalf("before round %d: job %s next %v attempt %d, want sleeping until +%v at attempt 1",
					round, job.Status, job.NextPollAt, job.AttemptCount, elapsed)
			}
			f.clk.Set(*job.NextPollAt)
			h.drain(t)
		}
		if got := f.clk.Now().Sub(posted); got != 360*time.Minute {
			t.Fatalf("first read waited %v, want 6h", got)
		}
		if n := f.fake.TaskGets(); n != 2*len(rank.FirstReadPollIntervals) {
			t.Fatalf("task_gets = %d, want %d", n, 2*len(rank.FirstReadPollIntervals))
		}
		cp := h.lastCheckpoint(t, res.JobID, "r2_plan")
		if !cp.FirstReadTimedOut || !strPtrIs(cp.BatchError, rank.RankCheckDelayedError) || len(cp.PendingTasks) != 0 || len(cp.CarriedStragglers) != 0 || cp.PollRound != 20 {
			t.Fatalf("r2_plan checkpoint timed_out %v batch_error %s pending %d carried %d round %d",
				cp.FirstReadTimedOut, fmtStrPtr(cp.BatchError), len(cp.PendingTasks), len(cp.CarriedStragglers), cp.PollRound)
		}
		// R30-F6 terminal outcome: past the read window nothing is re-posted, and a
		// run with nothing checked fails with the delayed notice, without retry.
		got := h.job(t, res.JobID)
		if got.AttemptCount != 1 || got.Status != jobs.StatusFailed || got.NextPollAt != nil {
			t.Fatalf("job after 21 rounds = %s attempt %d next %v, want failed at attempt 1 without a requeue", got.Status, got.AttemptCount, got.NextPollAt)
		}
		if n := len(f.fake.Posts()); n != 1 {
			t.Fatalf("task_posts = %d, want 1 (no round 2 after the read window)", n)
		}
		if run := mustGetRun(t, f, cfg, res.RunID); run.Status != rank.RunFailed || !strPtrIs(run.ErrorMessage, rank.RankCheckDelayedError) ||
			run.CompletedAt == nil || !run.CompletedAt.Equal(f.clk.Now()) {
			t.Fatalf("timed-out run = %s %s at %v, want failed with the delayed notice at the job clock", run.Status, fmtStrPtr(run.ErrorMessage), run.CompletedAt)
		}
	})
}

// TestRankCheckJob_CrashReplayNoDoublePostOrDoubleCost pins Review Focus 2: a crash
// between the paid posts and the r1_poll checkpoint replays the cached post steps.
func TestRankCheckJob_CrashReplayNoDoublePostOrDoubleCost(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		h := newJobHarness(t, f)
		f.fake.SetPostCost(0.00165)
		cfg, _ := h.newDesktopTracker(t, "example.com", 150)
		h.store.failNextSave("r1_poll")
		res := mustTrigger(t, f, h.svc, cfg, rank.TriggerRunRequest{})
		h.drain(t)

		crashed := h.job(t, res.JobID)
		if crashed.Status != jobs.StatusQueued || crashed.NextPollAt == nil || len(f.fake.Posts()) != 2 {
			t.Fatalf("after the failed save: job %s, posts %d; want queued for retry after 2 posts", crashed.Status, len(f.fake.Posts()))
		}
		f.clk.Set(*crashed.NextPollAt)
		h.drain(t)
		replayed := h.job(t, res.JobID)
		if replayed.Status != jobs.StatusSleeping || replayed.AttemptCount != 2 {
			t.Fatalf("replayed job = %s attempt %d (%v), want sleeping attempt 2", replayed.Status, replayed.AttemptCount, replayed.ErrorMessage)
		}
		if n := len(f.fake.Posts()); n != 2 {
			t.Fatalf("task_posts after the replay = %d, want 2", n)
		}

		f.clk.Set(*replayed.NextPollAt)
		h.drain(t)
		cp := h.lastCheckpoint(t, res.JobID, "r2_plan")
		if cp.ActualCostUSD != 0.2475 || cp.BatchError != nil || len(cp.PendingTasks) != 0 {
			t.Fatalf("r2_plan checkpoint cost %v batch_error %s pending %d, want 0.2475, nil, 0", cp.ActualCostUSD, fmtStrPtr(cp.BatchError), len(cp.PendingTasks))
		}
		if n := len(f.fake.Posts()); n != 2 {
			t.Fatalf("task_posts = %d, want 2", n)
		}
		ledger := paidLedger(t, f)
		var settled float64
		for _, row := range ledger {
			if row.ActualUSD == nil {
				t.Fatalf("unsettled paid ledger row %+v", row)
			}
			settled += *row.ActualUSD
		}
		if len(ledger) != 2 || !sameFloat(settled, 0.2475) {
			t.Fatalf("paid ledger = %d rows settling %v, want exactly 2 settling 0.2475", len(ledger), settled)
		}
		// R30-F6 end to end: the replayed run finishes completed at exactly the posted cost.
		if job := h.job(t, res.JobID); job.Status != jobs.StatusCompleted || job.AttemptCount != 2 {
			t.Fatalf("job = %s attempt %d (%v), want completed at attempt 2", job.Status, job.AttemptCount, job.ErrorMessage)
		}
		if run := mustGetRun(t, f, cfg, res.RunID); run.Status != rank.RunCompleted || !sameFloat(run.ActualCostUSD, 0.2475) || run.KeywordsChecked != 150 {
			t.Fatalf("run %s cost %v checked %d, want completed at 0.2475 with 150", run.Status, run.ActualCostUSD, run.KeywordsChecked)
		}
	})
}
