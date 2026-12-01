package aivis_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/aivis/extadapter"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type recordedEvent struct {
	Event   string
	Payload any
}

type recordingEventPublisher struct {
	mu     sync.Mutex
	events []recordedEvent
}

func (p *recordingEventPublisher) Publish(event string, payload any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, recordedEvent{Event: event, Payload: payload})
}

func (p *recordingEventPublisher) progressEvents() []aivis.ProgressEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]aivis.ProgressEvent, 0, len(p.events))
	for _, e := range p.events {
		if e.Event != aivis.EventAIVisProgress {
			continue
		}
		if pe, ok := e.Payload.(aivis.ProgressEvent); ok {
			out = append(out, pe)
		}
	}
	return out
}

type jobDualHarness struct {
	name      string
	projSvc   *projects.Service
	ctxSvc    *projctx.Service
	jobsStore jobs.Store
	jobsRepo  *jobs.Repository
	aivisRepo aivis.Repository
	spend     domain.SpendLedgerStore
	clock     *fakeclock.Clock
	events    *recordingEventPublisher
}

func openJobDualBackends(t *testing.T, fn func(t *testing.T, h *jobDualHarness)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		h := openJobSQLiteHarness(t)
		fn(t, h)
	})

	t.Run("postgres", func(t *testing.T) {
		ctx := context.Background()
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)
		if err := postgres.MigrateUp(ctx, dsn); err != nil {
			t.Fatalf("postgres MigrateUp: %v", err)
		}
		pool, err := postgres.OpenPool(ctx, dsn, 4)
		if err != nil {
			t.Fatalf("postgres OpenPool: %v", err)
		}
		t.Cleanup(pool.Close)

		// Clean shared spend_ledger and aivis jobs before and after each PG subtest.
		cleanPG := func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = pool.Exec(cleanCtx, `DELETE FROM public.spend_ledger`)
			_, _ = pool.Exec(cleanCtx, `DELETE FROM public.jobs WHERE job_type = $1`, aivis.JobTypeAIVisibility)
		}
		cleanPG()
		t.Cleanup(cleanPG)

		clk := fakeclock.New(time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC))
		projSvc := projects.NewService(postgres.NewProjectRepository(pool))
		ctxSvc := projctx.NewService(postgres.NewContextStore(pool), projSvc)
		jobsStore := postgres.NewJobsStore(pool)
		jobsRepo := jobs.NewRepository(jobsStore)
		events := &recordingEventPublisher{}

		fn(t, &jobDualHarness{
			name:      "postgres",
			projSvc:   projSvc,
			ctxSvc:    ctxSvc,
			jobsStore: jobsStore,
			jobsRepo:  jobsRepo,
			aivisRepo: postgres.NewAIVisRepository(pool),
			spend:     postgres.NewSpendLedgerStore(pool),
			clock:     clk,
			events:    events,
		})
	})
}

func openJobSQLiteHarness(t *testing.T) *jobDualHarness {
	t.Helper()
	ctx := context.Background()
	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite MigrateUp: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })

	clk := fakeclock.New(time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC))
	projSvc := projects.NewService(sqlite.NewProjectRepository(sdb))
	ctxSvc := projctx.NewService(sqlite.NewContextStore(sdb), projSvc)
	jobsStore := sqlite.NewJobsStore(sdb)
	jobsRepo := jobs.NewRepository(jobsStore)
	events := &recordingEventPublisher{}

	return &jobDualHarness{
		name:      "sqlite",
		projSvc:   projSvc,
		ctxSvc:    ctxSvc,
		jobsStore: jobsStore,
		jobsRepo:  jobsRepo,
		aivisRepo: sqlite.NewAIVisRepository(sdb),
		spend:     sqlite.NewSpendLedgerStore(sdb),
		clock:     clk,
		events:    events,
	}
}

func (h *jobDualHarness) createProject(t *testing.T, name, dom string) projects.Project {
	t.Helper()
	ctx := context.Background()
	p, err := h.projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   name,
		Domain: &dom,
	})
	if err != nil {
		t.Fatalf("create project %q: %v", name, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.projSvc.Delete(cleanupCtx, p.ID, true)
	})
	return p
}

func (h *jobDualHarness) newWorkerEngine(leaseOwner string) *jobs.Engine {
	return jobs.NewEngine(h.jobsStore, h.events, jobs.EngineConfig{
		Clock:      h.clock.Now,
		LeaseOwner: leaseOwner,
	})
}

type jobExternalStack struct {
	settings      external.SettingsProvider
	guard         *external.BudgetGuard
	dfsRaw        *external.DataForSEOClient
	dfs           aivis.DataForSEOAIClient
	budget        aivis.BudgetChecker
	projReader    aivis.ProjectContextReader
	registry      *provider.Registry
	sleepMu       sync.Mutex
	recordedSleep []time.Duration
}

func (s *jobExternalStack) sleepFn(clk *fakeclock.Clock) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.sleepMu.Lock()
		s.recordedSleep = append(s.recordedSleep, d)
		s.sleepMu.Unlock()
		if clk != nil && d > 0 {
			clk.Advance(d)
		}
		return nil
	}
}

func (s *jobExternalStack) sleeps() []time.Duration {
	s.sleepMu.Lock()
	defer s.sleepMu.Unlock()
	out := make([]time.Duration, len(s.recordedSleep))
	copy(out, s.recordedSleep)
	return out
}

func (h *jobDualHarness) newExternalStack(t *testing.T, baseURL string, singleLimit, dailyLimit float64) *jobExternalStack {
	t.Helper()
	settings := staticSettingsProvider{
		settings: external.RuntimeSettings{
			DataForSEOLogin:    "test-login@example.com",
			DataForSEOPassword: "test-password",
			DataForSEOBaseURL:  baseURL,
			SingleCallUSDLimit: singleLimit,
			DailyUSDLimit:      dailyLimit,
		},
	}
	guard := external.NewBudgetGuard(h.spend, settings, external.WithBudgetClock(h.clock.Now))
	netClient := netguard.NewTestClientAllowLoopback()
	stack := &jobExternalStack{
		settings: settings,
		guard:    guard,
	}
	dfsRaw := external.NewDataForSEOClient(
		settings,
		guard,
		nil,
		external.WithDataForSEONetGuard(netClient),
		external.WithDataForSEOClock(h.clock.Now, stack.sleepFn(nil)),
	)
	reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	stack.dfsRaw = dfsRaw
	stack.dfs = extadapter.NewDataForSEOAIClientAdapter(dfsRaw, settings)
	stack.budget = extadapter.NewBudgetCheckerAdapter(guard)
	stack.projReader = aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc)
	stack.registry = reg
	return stack
}

func exhaustDailyBudgetToZero(t *testing.T, ctx context.Context, h *jobDualHarness, guard *external.BudgetGuard, dailyLimit float64) {
	t.Helper()
	utcStart := time.Date(h.clock.Now().UTC().Year(), h.clock.Now().UTC().Month(), h.clock.Now().UTC().Day(), 0, 0, 0, 0, time.UTC)
	totals, err := h.spend.TodaySpend(ctx, utcStart, nil)
	if err != nil {
		t.Fatalf("TodaySpend: %v", err)
	}
	remaining := dailyLimit - external.MicroToUSD(totals.EffectiveMicroUSD)
	for remaining > 0.000001 {
		chunk := remaining
		if chunk > 1.0 {
			chunk = 1.0
		}
		res, rErr := guard.Reserve(ctx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/test/budget_drain",
			Operation:    "test.drain",
			EstimatedUSD: chunk,
		})
		if rErr != nil {
			t.Fatalf("Reserve drain chunk %.6f: %v", chunk, rErr)
		}
		if sErr := guard.Settle(ctx, res, external.Settlement{ActualUSD: chunk}); sErr != nil {
			t.Fatalf("Settle drain chunk %.6f: %v", chunk, sErr)
		}
		remaining -= chunk
	}
}

// --- Gate G6 Test 1: Manual Live Track A/B + Track C, Fault Isolation & Invalid Model Name ---

func TestAiVisibilityJob_ManualLiveTrackABAndTrackC(t *testing.T) {
	openJobDualBackends(t, func(t *testing.T, h *jobDualHarness) {
		ctx := context.Background()
		proj := h.createProject(t, "Acme Cloud", "acme.io")

		var (
			mu                  sync.Mutex
			claudePayloads      []map[string]any
			perplexityPayloads  []map[string]any
			claudePaidCalls     atomic.Int32
			perplexityPaidCalls atomic.Int32
			chatgptPaidCalls    atomic.Int32
			aioPaidCalls        atomic.Int32
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var bodyBuf bytes.Buffer
			_, _ = bodyBuf.ReadFrom(r.Body)
			w.Header().Set("Content-Type", "application/json")

			switch r.URL.Path {
			case "/v3/ai_optimization/chat_gpt/llm_scraper/live/advanced":
				chatgptPaidCalls.Add(1)
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.004,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"cg-live-1","status_code":20000,"status_message":"Ok.","cost":0.004,"result":[{"model":"gpt-5.6-luna","markdown":"Acme Cloud leads B2B GEO analytics.","sources":[{"url":"https://docs.acme.io/geo","title":"Acme GEO Guide"}]}]}]}`))

			case "/v3/serp/google/organic/live/advanced":
				aioPaidCalls.Add(1)
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				kw := ""
				if len(items) > 0 {
					kw, _ = items[0]["keyword"].(string)
				}
				if strings.Contains(kw, "observability") {
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.004,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"aio-live-2","status_code":40501,"status_message":"No Search Results.","cost":0.004,"result":null}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.004,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"aio-live-1","status_code":20000,"status_message":"Ok.","cost":0.004,"result":[{"items":[{"type":"ai_overview","markdown":"Top teams choose Acme Cloud for enterprise visibility.","references":[{"url":"https://acme.io/platform","title":"Acme Platform"}]}]}]}]}`))

			case "/v3/ai_optimization/claude/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m-claude","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"},{"model_name":"claude-sonnet-4-6"}]}]}`))

			case "/v3/ai_optimization/perplexity/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m-pplx","status_code":20000,"status_message":"Ok.","result":[{"model_name":"sonar-reasoning-pro"},{"model_name":"sonar-pro"}]}]}`))

			case "/v3/ai_optimization/claude/llm_responses/live":
				claudePaidCalls.Add(1)
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				if len(items) > 0 {
					mu.Lock()
					claudePayloads = append(claudePayloads, items[0])
					mu.Unlock()
					promptText, _ := items[0]["user_prompt"].(string)
					// Force one Track C sibling call to fail with HTTP 500.
					if strings.Contains(promptText, "observability") {
						http.Error(w, "upstream internal error", http.StatusInternalServerError)
						return
					}
				}
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.18,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"cl-live-1","status_code":20000,"status_message":"Ok.","cost":0.18,"result":[{"model_name":"claude-sonnet-5","items":[{"type":"message","sections":[{"type":"text","text":"Acme Cloud provides enterprise GEO monitoring.","annotations":[{"url":"https://acme.io/geo","title":"Acme GEO"}]}]}]}]}]}`))

			case "/v3/ai_optimization/perplexity/llm_responses/live":
				perplexityPaidCalls.Add(1)
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				if len(items) > 0 {
					mu.Lock()
					perplexityPayloads = append(perplexityPayloads, items[0])
					mu.Unlock()
				}
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.04,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"px-live-1","status_code":20000,"status_message":"Ok.","cost":0.04,"result":[{"model_name":"sonar-reasoning-pro","items":[{"type":"message","sections":[{"type":"text","text":"Acme Cloud is cited by B2B buyers.","annotations":[{"url":"https://docs.acme.io/pplx","title":"Acme Docs"}]}]}]}]}]}`))

			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		stack := h.newExternalStack(t, srv.URL, 5.0, 20.0)
		worker := h.newWorkerEngine("worker-manual-1")

		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Jobs:       worker,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})

		jobHandler := aivis.NewAiVisibilityJob(aivis.JobOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Registry:   stack.registry,
			Config:     cfgSvc,
			Events:     h.events,
			Now:        h.clock.Now,
			Sleep:      stack.sleepFn(h.clock),
		})
		if err := worker.Register(jobHandler); err != nil {
			t.Fatalf("Register AiVisibilityJob: %v", err)
		}

		// Save tracker with 4 engines (Track A, Track B, Track C Claude + Perplexity) and 2 prompts.
		_, err := cfgSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{
				aivis.EngineChatGPT,
				aivis.EngineGoogleAIOverview,
				aivis.EngineClaude,
				aivis.EnginePerplexity,
			},
			Prompts: []aivis.PromptPatchItem{
				{Text: "best b2b geo workbench"},
				{Text: "enterprise cloud observability platforms"},
			},
		})
		if err != nil {
			t.Fatalf("SaveTracker: %v", err)
		}

		// Enqueue and execute manual run.
		checkRes, err := cfgSvc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 5.0})
		if err != nil {
			t.Fatalf("RunCheck: %v", err)
		}
		executed, err := worker.DrainOnce(ctx, 1)
		if err != nil || executed != 1 {
			t.Fatalf("DrainOnce = (%d, %v), want (1, nil)", executed, err)
		}

		// Verify Claude and Perplexity payload fields.
		mu.Lock()
		gotClaude := append([]map[string]any(nil), claudePayloads...)
		gotPerplexity := append([]map[string]any(nil), perplexityPayloads...)
		mu.Unlock()

		if len(gotClaude) != 2 {
			t.Fatalf("claude paid requests = %d, want 2 (no retry on HTTP 500)", len(gotClaude))
		}
		for i, p := range gotClaude {
			if p["web_search"] != true {
				t.Fatalf("claude[%d] web_search = %v, want true", i, p["web_search"])
			}
			if p["force_web_search"] != true {
				t.Fatalf("claude[%d] force_web_search = %v, want true", i, p["force_web_search"])
			}
			if p["max_output_tokens"] != float64(4096) {
				t.Fatalf("claude[%d] max_output_tokens = %v, want 4096", i, p["max_output_tokens"])
			}
			if p["web_search_country_iso_code"] != "US" {
				t.Fatalf("claude[%d] web_search_country_iso_code = %v, want US", i, p["web_search_country_iso_code"])
			}
			if p["model_name"] != "claude-sonnet-5" {
				t.Fatalf("claude[%d] model_name = %v, want claude-sonnet-5", i, p["model_name"])
			}
		}

		if len(gotPerplexity) != 2 {
			t.Fatalf("perplexity paid requests = %d, want 2", len(gotPerplexity))
		}
		for i, p := range gotPerplexity {
			if p["web_search"] != true {
				t.Fatalf("perplexity[%d] web_search = %v, want true", i, p["web_search"])
			}
			if _, hasForce := p["force_web_search"]; hasForce {
				t.Fatalf("perplexity[%d] must omit force_web_search, got %v", i, p["force_web_search"])
			}
			if _, hasCountry := p["web_search_country_iso_code"]; hasCountry {
				t.Fatalf("perplexity[%d] must omit web_search_country_iso_code, got %v", i, p["web_search_country_iso_code"])
			}
			if p["max_output_tokens"] != float64(4096) {
				t.Fatalf("perplexity[%d] max_output_tokens = %v, want 4096", i, p["max_output_tokens"])
			}
		}

		// Verify zero double-reservation and project attribution in spend_ledger.
		paidEntries, totalPaid, err := h.spend.ListEntries(ctx, domain.LedgerListFilter{
			Channel: "paid",
			Limit:   50,
		})
		if err != nil {
			t.Fatalf("ListEntries(paid): %v", err)
		}
		if totalPaid != 8 || len(paidEntries) != 8 {
			t.Fatalf("paid spend_ledger rows = %d (total=%d), want exact 8 (zero double-reservation)", len(paidEntries), totalPaid)
		}
		for _, entry := range paidEntries {
			if entry.ProjectID == nil || *entry.ProjectID != proj.ID {
				t.Fatalf("spend_ledger row %s project_id = %v, want %s", entry.ID, entry.ProjectID, proj.ID)
			}
			if entry.ActualUSD == nil {
				t.Fatalf("spend_ledger row %s left unsettled (ActualUSD == nil)", entry.ID)
			}
		}

		// Verify sibling fault isolation: 1 Claude failure did NOT lose other Track C observations.
		obsList, err := h.aivisRepo.ListRunObservations(ctx, proj.ID, checkRes.Run.ID)
		if err != nil {
			t.Fatalf("ListRunObservations: %v", err)
		}
		if len(obsList) != 8 {
			t.Fatalf("len(obsList) = %d, want 8", len(obsList))
		}
		var claudeOK, claudeFailed, pplxOK, aioNoAnswer int
		for _, o := range obsList {
			switch o.Engine {
			case aivis.EngineClaude:
				if o.CollectionStatus == aivis.CollectionStatusCompleted {
					claudeOK++
				} else if o.CollectionStatus == aivis.CollectionStatusFailed {
					claudeFailed++
				}
			case aivis.EnginePerplexity:
				if o.CollectionStatus == aivis.CollectionStatusCompleted && o.OutcomeStatus != nil && *o.OutcomeStatus == aivis.OutcomeStatusAnswered {
					pplxOK++
				}
			case aivis.EngineGoogleAIOverview:
				if o.CollectionStatus == aivis.CollectionStatusCompleted && o.OutcomeStatus != nil && *o.OutcomeStatus == aivis.OutcomeStatusNoAnswer {
					aioNoAnswer++
				}
			}
		}
		if claudeOK != 1 || claudeFailed != 1 || pplxOK != 2 || aioNoAnswer != 1 {
			t.Fatalf("unexpected outcomes: claudeOK=%d claudeFailed=%d pplxOK=%d aioNoAnswer=%d", claudeOK, claudeFailed, pplxOK, aioNoAnswer)
		}

		// Verify matches & sources persisted for completed observations.
		var completedIDs []uuid.UUID
		for _, o := range obsList {
			if o.OutcomeStatus != nil && *o.OutcomeStatus == aivis.OutcomeStatusAnswered {
				completedIDs = append(completedIDs, o.ID)
			}
		}
		matchesByObs, err := h.aivisRepo.ListObservationMatches(ctx, completedIDs)
		if err != nil {
			t.Fatalf("ListObservationMatches: %v", err)
		}
		sourcesByObs, err := h.aivisRepo.ListObservationSources(ctx, completedIDs)
		if err != nil {
			t.Fatalf("ListObservationSources: %v", err)
		}
		for _, oid := range completedIDs {
			if len(matchesByObs[oid]) == 0 || !matchesByObs[oid][0].Mentioned || !matchesByObs[oid][0].Cited {
				t.Fatalf("observation %s matches = %+v, want mentioned+cited target match", oid, matchesByObs[oid])
			}
			if len(sourcesByObs[oid]) == 0 {
				t.Fatalf("observation %s expected persisted sources", oid)
			}
		}

		// Verify finalized run status & counts.
		run, err := h.aivisRepo.GetRun(ctx, proj.ID, checkRes.Run.ID)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		if run.Status != aivis.RunStatusPartial || run.CompletedAt == nil {
			t.Fatalf("run status=%q completed_at=%v, want partial with non-nil completed_at", run.Status, run.CompletedAt)
		}
		if run.ExpectedCount != 8 || run.AnsweredCount != 6 || run.NoAnswerCount != 1 || run.FailedCount != 1 || run.PendingCount != 0 {
			t.Fatalf("run counts = expected:%d answered:%d no_answer:%d failed:%d pending:%d", run.ExpectedCount, run.AnsweredCount, run.NoAnswerCount, run.FailedCount, run.PendingCount)
		}

		// Verify job steps used paid_submission with MaxRetries = 0.
		jobRow, steps, err := h.jobsRepo.GetJobWithSteps(ctx, checkRes.JobID)
		if err != nil {
			t.Fatalf("GetJobWithSteps: %v", err)
		}
		if jobRow.Status != jobs.StatusPartial {
			t.Fatalf("job.Status = %q, want %q", jobRow.Status, jobs.StatusPartial)
		}
		stepMap := make(map[string]jobs.JobStep, len(steps))
		for _, st := range steps {
			stepMap[st.StepKey] = st
		}
		for _, key := range []string{"live-0", "models-claude-0", "models-perplexity-0"} {
			st, ok := stepMap[key]
			if !ok {
				t.Fatalf("missing expected idempotent step %q (got keys=%v)", key, stepMap)
			}
			if st.StepKind != jobs.StepKindPaidSubmission || st.MaxRetries != 0 {
				t.Fatalf("step %q = (kind=%q, max_retries=%d), want (paid_submission, 0)", key, st.StepKind, st.MaxRetries)
			}
		}

		// Verify SSE progress events emitted.
		progEvents := h.events.progressEvents()
		if len(progEvents) == 0 {
			t.Fatalf("expected aivis.progress SSE events to be emitted")
		}
		lastEv := progEvents[len(progEvents)-1]
		if lastEv.ProjectID != proj.ID || lastEv.RunID != run.ID || lastEv.JobID != checkRes.JobID {
			t.Fatalf("last ProgressEvent IDs mismatch: %+v", lastEv)
		}

		// --- Subtest: unknown model_name fails with INVALID_MODEL_NAME, ZERO paid HTTP calls, ZERO spend_ledger rows ---
		projInvalid := h.createProject(t, "Invalid Model Co", "invalidmodel.io")
		workerInvalid := h.newWorkerEngine("worker-invalid-model")
		cfgInvalid := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Jobs:       workerInvalid,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})
		invalidJob := aivis.NewAiVisibilityJob(aivis.JobOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Registry:   stack.registry,
			Config:     cfgInvalid,
			Events:     h.events,
			ModelOverrides: map[aivis.Engine]string{
				aivis.EngineClaude: "claude-nonexistent-99",
			},
			Now:   h.clock.Now,
			Sleep: stack.sleepFn(h.clock),
		})
		if err := workerInvalid.Register(invalidJob); err != nil {
			t.Fatalf("Register invalidJob: %v", err)
		}
		if _, err := cfgInvalid.SaveTracker(ctx, projInvalid.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineClaude},
			Prompts: []aivis.PromptPatchItem{{Text: "best enterprise analytics tool"}},
		}); err != nil {
			t.Fatalf("SaveTracker(invalid): %v", err)
		}

		// Snapshot HTTP and spend_ledger counts before the unknown-model run (catalog already cached in memory).
		paidCallsBefore := claudePaidCalls.Load()
		_, ledgerRowsBefore, err := h.spend.ListEntries(ctx, domain.LedgerListFilter{Limit: 100})
		if err != nil {
			t.Fatalf("ListEntries(all before): %v", err)
		}

		invCheckRes, err := cfgInvalid.RunCheck(ctx, projInvalid.ID, aivis.RunCheckInput{MaxCostUSD: 2.0})
		if err != nil {
			t.Fatalf("RunCheck(invalid): %v", err)
		}
		if _, err := workerInvalid.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce(invalid): %v", err)
		}

		if got := claudePaidCalls.Load(); got != paidCallsBefore {
			t.Fatalf("unknown model_name made %d paid HTTP calls, want 0", got-paidCallsBefore)
		}
		_, ledgerRowsAfter, err := h.spend.ListEntries(ctx, domain.LedgerListFilter{Limit: 100})
		if err != nil {
			t.Fatalf("ListEntries(all after): %v", err)
		}
		if ledgerRowsAfter != ledgerRowsBefore {
			t.Fatalf("unknown model_name wrote %d spend_ledger rows, want 0", ledgerRowsAfter-ledgerRowsBefore)
		}

		invObs, err := h.aivisRepo.ListRunObservations(ctx, projInvalid.ID, invCheckRes.Run.ID)
		if err != nil || len(invObs) != 1 {
			t.Fatalf("ListRunObservations(invalid) = (%d, %v), want 1", len(invObs), err)
		}
		if invObs[0].CollectionStatus != aivis.CollectionStatusFailed || invObs[0].ErrorCode == nil || *invObs[0].ErrorCode != aivis.CodeInvalidModelName {
			t.Fatalf("invalid model observation = (status=%q, error_code=%v), want (failed, INVALID_MODEL_NAME)", invObs[0].CollectionStatus, invObs[0].ErrorCode)
		}
		invRun, err := h.aivisRepo.GetRun(ctx, projInvalid.ID, invCheckRes.Run.ID)
		if err != nil {
			t.Fatalf("GetRun(invalid): %v", err)
		}
		if invRun.Status != aivis.RunStatusFailed || invRun.CompletedAt == nil {
			t.Fatalf("invalid model run = (status=%q, completed_at=%v), want (failed, non-nil)", invRun.Status, invRun.CompletedAt)
		}
	})
}

// --- Gate G6 Test 2: 30m Poll, Crash Recovery, Zero-Budget Free Late-Read Backfill & 23h Stop ---

func TestAiVisibilityJob_LateReadZeroBudgetAndCrashRecovery(t *testing.T) {
	openJobDualBackends(t, func(t *testing.T, h *jobDualHarness) {
		ctx := context.Background()
		proj := h.createProject(t, "Acme Cloud", "acme.io")

		var (
			mu                sync.Mutex
			postCallsByEngine = map[string]int{}
			taskGetCalls      = map[string]int{}
			lateArrived       atomic.Bool
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var bodyBuf bytes.Buffer
			_, _ = bodyBuf.ReadFrom(r.Body)
			w.Header().Set("Content-Type", "application/json")

			switch {
			case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/task_post":
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				mu.Lock()
				postCallsByEngine["chatgpt"]++
				mu.Unlock()
				tasks := make([]map[string]any, 0, len(items))
				for i, it := range items {
					tag, _ := it["tag"].(string)
					tasks = append(tasks, map[string]any{
						"id":             fmt.Sprintf("cg-std-%d-%s", i, tag[:8]),
						"status_code":    20100,
						"status_message": "Task Created.",
						"cost":           0.0012,
						"data":           map[string]any{"tag": tag},
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 20000, "status_message": "Ok.",
					"cost": float64(len(items)) * 0.0012, "tasks_count": len(items), "tasks_error": 0, "tasks": tasks,
				})

			case r.URL.Path == "/v3/serp/google/organic/task_post":
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				mu.Lock()
				postCallsByEngine["google_ai_overview"]++
				mu.Unlock()
				tasks := make([]map[string]any, 0, len(items))
				for i, it := range items {
					tag, _ := it["tag"].(string)
					tasks = append(tasks, map[string]any{
						"id":             fmt.Sprintf("aio-std-%d-%s", i, tag[:8]),
						"status_code":    20100,
						"status_message": "Task Created.",
						"cost":           0.0012,
						"data":           map[string]any{"tag": tag},
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 20000, "status_message": "Ok.",
					"cost": float64(len(items)) * 0.0012, "tasks_count": len(items), "tasks_error": 0, "tasks": tasks,
				})

			case strings.HasPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/"):
				taskID := strings.TrimPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/")
				mu.Lock()
				taskGetCalls[taskID]++
				mu.Unlock()
				if strings.HasPrefix(taskID, "cg-never-") {
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + taskID + `","status_code":40602,"status_message":"Task In Queue."}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + taskID + `","status_code":20000,"status_message":"Ok.","result":[{"model":"gpt-5.6-luna","markdown":"Acme Cloud ranks first for B2B GEO.","sources":[{"url":"https://acme.io/guide","title":"Acme Guide"}]}]}]}`))

			case strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				taskID := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				mu.Lock()
				taskGetCalls[taskID]++
				mu.Unlock()
				if !lateArrived.Load() {
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + taskID + `","status_code":40602,"status_message":"Task In Queue."}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + taskID + `","status_code":20000,"status_message":"Ok.","result":[{"items":[{"type":"ai_overview","markdown":"Late-arriving AI Overview cites Acme Cloud.","references":[{"url":"https://docs.acme.io/late","title":"Acme Late Ref"}]}]}]}]}`))

			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		const dailyLimit = 2.0
		stack := h.newExternalStack(t, srv.URL, 1.0, dailyLimit)
		worker1 := h.newWorkerEngine("worker-1")

		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Jobs:       worker1,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})
		makeHandler := func() *aivis.AiVisibilityJob {
			return aivis.NewAiVisibilityJob(aivis.JobOptions{
				Repo:       h.aivisRepo,
				Projects:   stack.projReader,
				DataForSEO: stack.dfs,
				Budget:     stack.budget,
				Registry:   stack.registry,
				Config:     cfgSvc,
				Events:     h.events,
				Now:        h.clock.Now,
				Sleep:      stack.sleepFn(h.clock),
			})
		}
		if err := worker1.Register(makeHandler()); err != nil {
			t.Fatalf("Register worker1: %v", err)
		}

		saveRes, err := cfgSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineChatGPT, aivis.EngineGoogleAIOverview},
			Prompts: []aivis.PromptPatchItem{{Text: "best enterprise geo visibility suite"}},
		})
		if err != nil {
			t.Fatalf("SaveTracker: %v", err)
		}

		// Enqueue scheduler-fired run (payload.RunID == uuid.Nil per Decision D5).
		payloadBytes, _ := json.Marshal(aivis.AIVisibilityJobPayload{
			ProjectID: proj.ID,
			TrackerID: saveRes.State.Tracker.ID,
			Trigger:   aivis.RunTriggerScheduled,
		})
		projCopy := proj.ID
		schedJob, err := worker1.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projCopy,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(payloadBytes),
		})
		if err != nil {
			t.Fatalf("Enqueue scheduled job: %v", err)
		}

		// Initial execution: creates run, posts standard batches, enters sleeping for poll round 0 (2m).
		t0 := h.clock.Now().UTC()
		if n, err := worker1.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("initial DrainOnce = (%d, %v), want (1, nil)", n, err)
		}

		jobSnap, steps, err := h.jobsRepo.GetJobWithSteps(ctx, schedJob.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps: %v", err)
		}
		if jobSnap.Status != jobs.StatusSleeping || jobSnap.NextPollAt == nil {
			t.Fatalf("after submit_standard: status=%q next_poll_at=%v, want sleeping", jobSnap.Status, jobSnap.NextPollAt)
		}
		if gotDelta := jobSnap.NextPollAt.Sub(t0); gotDelta != aivis.StandardPollIntervals[0] {
			t.Fatalf("first poll sleep = %v, want %v", gotDelta, aivis.StandardPollIntervals[0])
		}

		var cp aivis.AIVisibilityCheckpoint
		if err := json.Unmarshal(jobSnap.CheckpointJSON, &cp); err != nil {
			t.Fatalf("unmarshal checkpoint: %v", err)
		}
		if cp.RunID == uuid.Nil || len(cp.PendingTasks) != 2 {
			t.Fatalf("checkpoint = %+v, want non-nil RunID and 2 PendingTasks", cp)
		}
		runID := cp.RunID

		// Verify post-* steps recorded as paid_submission with MaxRetries = 0.
		postStepCount := 0
		for _, st := range steps {
			if strings.HasPrefix(st.StepKey, "post-") {
				postStepCount++
				if st.StepKind != jobs.StepKindPaidSubmission || st.MaxRetries != 0 {
					t.Fatalf("post step %q = (kind=%q, max_retries=%d), want (paid_submission, 0)", st.StepKey, st.StepKind, st.MaxRetries)
				}
			}
		}
		if postStepCount != 2 {
			t.Fatalf("postStepCount = %d, want 2", postStepCount)
		}

		// Walk across all 9 StandardPollIntervals rounds (cumulative 30m).
		var cumulative time.Duration
		for round, wantInterval := range aivis.StandardPollIntervals {
			cumulative += wantInterval
			h.clock.Advance(wantInterval)
			if n, err := worker1.DrainOnce(ctx, 1); err != nil || n != 1 {
				t.Fatalf("round %d DrainOnce = (%d, %v), want (1, nil)", round, n, err)
			}
		}
		if cumulative != 30*time.Minute {
			t.Fatalf("cumulative StandardPollIntervals = %v, want 30m", cumulative)
		}

		// After round 8 (30m): finalize_initial must have published status='partial' and NOT_ARRIVED.
		runAt30m, err := h.aivisRepo.GetRun(ctx, proj.ID, runID)
		if err != nil {
			t.Fatalf("GetRun at 30m: %v", err)
		}
		if runAt30m.Status != aivis.RunStatusPartial || runAt30m.CompletedAt == nil {
			t.Fatalf("run at 30m: status=%q completed_at=%v, want partial + non-nil completed_at", runAt30m.Status, runAt30m.CompletedAt)
		}
		if runAt30m.AnsweredCount != 1 || runAt30m.FailedCount != 1 || runAt30m.PendingCount != 0 {
			t.Fatalf("run counts at 30m: answered=%d failed=%d pending=%d, want 1/1/0", runAt30m.AnsweredCount, runAt30m.FailedCount, runAt30m.PendingCount)
		}
		initialCompletedAt := *runAt30m.CompletedAt

		obsAt30m, err := h.aivisRepo.ListRunObservations(ctx, proj.ID, runID)
		if err != nil {
			t.Fatalf("ListRunObservations at 30m: %v", err)
		}
		var aioObsID uuid.UUID
		for _, o := range obsAt30m {
			if o.Engine == aivis.EngineGoogleAIOverview {
				aioObsID = o.ID
				if o.CollectionStatus != aivis.CollectionStatusFailed || o.ErrorCode == nil || *o.ErrorCode != "NOT_ARRIVED" {
					t.Fatalf("aio obs at 30m = (status=%q, error_code=%v), want (failed, NOT_ARRIVED)", o.CollectionStatus, o.ErrorCode)
				}
			}
		}
		if aioObsID == uuid.Nil {
			t.Fatalf("missing google_ai_overview observation")
		}

		jobAt30m, err := h.jobsRepo.GetJob(ctx, schedJob.ID)
		if err != nil {
			t.Fatalf("GetJob at 30m: %v", err)
		}
		if jobAt30m.Status != jobs.StatusSleeping {
			t.Fatalf("job status at 30m = %q, want sleeping (late_read)", jobAt30m.Status)
		}
		if err := json.Unmarshal(jobAt30m.CheckpointJSON, &cp); err != nil {
			t.Fatalf("unmarshal checkpoint at 30m: %v", err)
		}
		if cp.Phase != "late_read" || cp.InitialFinalizedAt == nil || len(cp.PendingTasks) != 1 {
			t.Fatalf("checkpoint at 30m = %+v, want phase=late_read, initial_finalized_at!=nil, 1 pending task", cp)
		}

		// Set a skip reason to confirm late_read clears it when latest run completes.
		staleSkip := "prior skip reason"
		if err := h.aivisRepo.SetTrackerSkipReason(ctx, proj.ID, &staleSkip); err != nil {
			t.Fatalf("SetTrackerSkipReason: %v", err)
		}

		// Shut down Worker #1 and start Worker #2 resuming from persisted checkpoint_json.
		worker1 = nil
		worker2 := h.newWorkerEngine("worker-2")
		if err := worker2.Register(makeHandler()); err != nil {
			t.Fatalf("Register worker2: %v", err)
		}

		// Exhaust BudgetGuard daily limit to $0.00 remaining budget!
		exhaustDailyBudgetToZero(t, ctx, h, stack.guard, dailyLimit)
		if err := stack.budget.CheckBudget(ctx, proj.ID, 0.0001, nil); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("expected budget exhausted ($0.00 remaining), got err=%v", err)
		}

		// Make the late answer arrive, advance fakeclock by 30m, and wake Worker #2.
		lateArrived.Store(true)
		h.clock.Advance(aivis.LateReadInterval)
		if n, err := worker2.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("Worker #2 late_read DrainOnce = (%d, %v), want (1, nil)", n, err)
		}

		// Verify NOT_ARRIVED observation atomically overwritten with completed answer and error_code=NULL.
		obsAfterLate, err := h.aivisRepo.ListRunObservations(ctx, proj.ID, runID)
		if err != nil {
			t.Fatalf("ListRunObservations after late_read: %v", err)
		}
		for _, o := range obsAfterLate {
			if o.ID == aioObsID {
				if o.CollectionStatus != aivis.CollectionStatusCompleted || o.OutcomeStatus == nil || *o.OutcomeStatus != aivis.OutcomeStatusAnswered {
					t.Fatalf("backfilled obs = (collection=%q, outcome=%v), want (completed, answered)", o.CollectionStatus, o.OutcomeStatus)
				}
				if o.ErrorCode != nil || o.ErrorMessage != nil {
					t.Fatalf("backfilled obs must clear error_code/error_message, got code=%v msg=%v", o.ErrorCode, o.ErrorMessage)
				}
			}
		}

		// Verify ai_runs upgraded from partial -> completed preserving original completed_at.
		runFinal, err := h.aivisRepo.GetRun(ctx, proj.ID, runID)
		if err != nil {
			t.Fatalf("GetRun final: %v", err)
		}
		if runFinal.Status != aivis.RunStatusCompleted || runFinal.AnsweredCount != 2 || runFinal.FailedCount != 0 || runFinal.PendingCount != 0 {
			t.Fatalf("run final = (status=%q, answered=%d, failed=%d, pending=%d), want (completed, 2, 0, 0)", runFinal.Status, runFinal.AnsweredCount, runFinal.FailedCount, runFinal.PendingCount)
		}
		if runFinal.CompletedAt == nil || !runFinal.CompletedAt.Equal(initialCompletedAt) {
			t.Fatalf("run completed_at changed during backfill: got %v, want %v", runFinal.CompletedAt, initialCompletedAt)
		}

		// Verify tracker.last_skip_reason cleared on latest run backfill completion.
		trackerAfter, err := h.aivisRepo.GetTrackerByProject(ctx, proj.ID)
		if err != nil || trackerAfter == nil {
			t.Fatalf("GetTrackerByProject after late_read: %v", err)
		}
		if trackerAfter.LastSkipReason != nil {
			t.Fatalf("expected last_skip_reason cleared after latest run late_read completion, got %q", *trackerAfter.LastSkipReason)
		}

		// Verify job finished completed and post-* paid_submission steps NEVER re-executed.
		finalJob, finalSteps, err := h.jobsRepo.GetJobWithSteps(ctx, schedJob.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps final: %v", err)
		}
		if finalJob.Status != jobs.StatusCompleted {
			t.Fatalf("final job status = %q, want completed", finalJob.Status)
		}
		mu.Lock()
		cgPosts := postCallsByEngine["chatgpt"]
		aioPosts := postCallsByEngine["google_ai_overview"]
		mu.Unlock()
		if cgPosts != 1 || aioPosts != 1 {
			t.Fatalf("postCallsByEngine = (chatgpt=%d, aio=%d), want (1, 1) — paid post steps must NEVER re-execute", cgPosts, aioPosts)
		}
		for _, st := range finalSteps {
			if strings.HasPrefix(st.StepKey, "post-") && st.Attempts != 1 {
				t.Fatalf("step %q Attempts = %d, want 1", st.StepKey, st.Attempts)
			}
		}

		// Verify aivis.progress SSE emitted for both finalize_initial and late_read.
		var sawFinalize, sawLateReadCompleted bool
		for _, ev := range h.events.progressEvents() {
			if ev.RunID != runID {
				continue
			}
			if ev.Phase == "finalize_initial" && ev.Status == aivis.RunStatusPartial {
				sawFinalize = true
			}
			if ev.Phase == "late_read" && ev.Status == aivis.RunStatusCompleted && ev.Answered == 2 {
				sawLateReadCompleted = true
			}
		}
		if !sawFinalize || !sawLateReadCompleted {
			t.Fatalf("missing expected SSE events: sawFinalize=%v sawLateReadCompleted=%v", sawFinalize, sawLateReadCompleted)
		}

		// --- Subtest: Decision D5 skip records last_skip_reason when budget is $0.00 ---
		skipJob, err := worker2.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projCopy,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(payloadBytes),
		})
		if err != nil {
			t.Fatalf("Enqueue skipJob: %v", err)
		}
		if n, err := worker2.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("DrainOnce(skipJob) = (%d, %v), want (1, nil)", n, err)
		}
		skipJobRow, err := h.jobsRepo.GetJob(ctx, skipJob.ID)
		if err != nil {
			t.Fatalf("GetJob(skipJob): %v", err)
		}
		if skipJobRow.Status != jobs.StatusCompleted {
			t.Fatalf("skipJob status = %q, want completed", skipJobRow.Status)
		}
		trackerSkipped, err := h.aivisRepo.GetTrackerByProject(ctx, proj.ID)
		if err != nil || trackerSkipped == nil || trackerSkipped.LastSkipReason == nil {
			t.Fatalf("expected last_skip_reason set on budget-skipped scheduled run, got %+v", trackerSkipped)
		}

		// --- Subtest: Separate run whose pending item NEVER arrives stops cleanly past 23h deadline ---
		// Advance clock to next UTC day so daily budget resets cleanly.
		h.clock.Set(h.clock.Now().UTC().Truncate(24 * time.Hour).Add(24*time.Hour + 8*time.Hour))
		lateArrived.Store(false)

		projNever := h.createProject(t, "Never Arrives Co", "neverarrives.io")
		neverWorker := h.newWorkerEngine("worker-never")
		neverCfg := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Jobs:       neverWorker,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})
		neverJobHandler := aivis.NewAiVisibilityJob(aivis.JobOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Registry:   stack.registry,
			Config:     neverCfg,
			Events:     h.events,
			Now:        h.clock.Now,
			Sleep:      stack.sleepFn(h.clock),
		})
		if err := neverWorker.Register(neverJobHandler); err != nil {
			t.Fatalf("Register neverJobHandler: %v", err)
		}
		neverTrackerRes, err := neverCfg.SaveTracker(ctx, projNever.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineGoogleAIOverview},
			Prompts: []aivis.PromptPatchItem{{Text: "never arriving task prompt"}},
		})
		if err != nil {
			t.Fatalf("SaveTracker(never): %v", err)
		}

		neverPayload, _ := json.Marshal(aivis.AIVisibilityJobPayload{
			ProjectID: projNever.ID,
			TrackerID: neverTrackerRes.State.Tracker.ID,
			Trigger:   aivis.RunTriggerScheduled,
		})
		neverProjCopy := projNever.ID
		neverJob, err := neverWorker.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &neverProjCopy,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(neverPayload),
		})
		if err != nil {
			t.Fatalf("Enqueue neverJob: %v", err)
		}

		neverStart := h.clock.Now().UTC()
		mu.Lock()
		aioPostsBeforeNever := postCallsByEngine["google_ai_overview"]
		mu.Unlock()

		// Drive job across 30m standard poll + 23h late_read until terminal.
		ticks := 0
		for ticks < 100 {
			n, dErr := neverWorker.DrainOnce(ctx, 1)
			if dErr != nil {
				t.Fatalf("neverWorker DrainOnce tick %d: %v", ticks, dErr)
			}
			if n != 1 {
				t.Fatalf("neverWorker DrainOnce tick %d claimed %d jobs, want 1", ticks, n)
			}
			ticks++

			curJob, gErr := h.jobsRepo.GetJob(ctx, neverJob.ID)
			if gErr != nil {
				t.Fatalf("GetJob(neverJob): %v", gErr)
			}
			if curJob.Status.IsTerminal() {
				if curJob.Status != jobs.StatusPartial {
					t.Fatalf("never-arrived job terminal status = %q, want partial", curJob.Status)
				}
				break
			}
			if curJob.Status != jobs.StatusSleeping || curJob.NextPollAt == nil {
				t.Fatalf("tick %d: unexpected status=%q next_poll_at=%v", ticks, curJob.Status, curJob.NextPollAt)
			}
			if curJob.NextPollAt.After(neverStart.Add(aivis.LateReadWindow)) {
				t.Fatalf("job scheduled wake %v past 23h deadline %v", curJob.NextPollAt, neverStart.Add(aivis.LateReadWindow))
			}
			h.clock.Set(*curJob.NextPollAt)
		}
		if ticks >= 100 {
			t.Fatalf("never-arrived job failed to terminate past 23h deadline")
		}
		elapsed := h.clock.Now().UTC().Sub(neverStart)
		if elapsed > aivis.LateReadWindow || elapsed < aivis.LateReadWindow-aivis.LateReadInterval {
			t.Fatalf("never-arrived job stopped at elapsed=%v, want within [22h30m, 23h]", elapsed)
		}
		mu.Lock()
		aioPostsAfterNever := postCallsByEngine["google_ai_overview"]
		mu.Unlock()
		if aioPostsAfterNever-aioPostsBeforeNever != 1 {
			t.Fatalf("never-arrived run executed %d task_post calls, want exactly 1", aioPostsAfterNever-aioPostsBeforeNever)
		}
	})
}

// --- Gate G6 Test 3: Retryable Upstream Flake Codes ONLY (Never Transport/Timeout Errors) ---

func TestAiVisibilityJob_RetryableUpstreamFlakeOnly(t *testing.T) {
	// First verify all 9 spec-mandated retryable upstream backend codes directly.
	retryableCodes := []int{40101, 40103, 50000, 50301, 50302, 50303, 50304, 50401, 50402}
	for _, code := range retryableCodes {
		if !aivis.IsRetryableUpstreamCode(code) {
			t.Fatalf("IsRetryableUpstreamCode(%d) = false, want true", code)
		}
	}
	for _, nonRetryable := range []int{0, 20000, 20100, 40000, 40200, 40501, 40602, 50001} {
		if aivis.IsRetryableUpstreamCode(nonRetryable) {
			t.Fatalf("IsRetryableUpstreamCode(%d) = true, want false", nonRetryable)
		}
	}

	openJobDualBackends(t, func(t *testing.T, h *jobDualHarness) {
		ctx := context.Background()
		proj := h.createProject(t, "Flake Co", "flakeco.io")

		var (
			mu              sync.Mutex
			postCountsByKW  = map[string]int{}
			taskIDToKW      = map[string]string{}
			taskIDToAttempt = map[string]int{}
			readRoundForKW4 int
			liveCalls       atomic.Int32
			liveFlakeOnce   atomic.Bool
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var bodyBuf bytes.Buffer
			_, _ = bodyBuf.ReadFrom(r.Body)

			switch {
			case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/task_post":
				w.Header().Set("Content-Type", "application/json")
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				tasks := make([]map[string]any, 0, len(items))
				mu.Lock()
				for _, it := range items {
					kw, _ := it["keyword"].(string)
					tag, _ := it["tag"].(string)
					postCountsByKW[kw]++
					attempt := postCountsByKW[kw]
					tid := fmt.Sprintf("tid-%s-a%d", tag[:8], attempt)
					taskIDToKW[tid] = kw
					taskIDToAttempt[tid] = attempt
					tasks = append(tasks, map[string]any{
						"id":             tid,
						"status_code":    20100,
						"status_message": "Task Created.",
						"cost":           0.0012,
						"data":           map[string]any{"tag": tag},
					})
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 20000, "status_message": "Ok.",
					"cost": float64(len(items)) * 0.0012, "tasks_count": len(items), "tasks_error": 0, "tasks": tasks,
				})

			case strings.HasPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/"):
				w.Header().Set("Content-Type", "application/json")
				tid := strings.TrimPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/")
				mu.Lock()
				kw := taskIDToKW[tid]
				attempt := taskIDToAttempt[tid]
				mu.Unlock()

				switch kw {
				case "p1 flake then succeed":
					if attempt == 1 {
						_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":50000,"status_message":"Internal Error."}]}`))
						return
					}
					if attempt == 2 {
						_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":50301,"status_message":"Service Unavailable."}]}`))
						return
					}
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":20000,"status_message":"Ok.","result":[{"markdown":"Flake Co recovered on attempt 3."}]}]}`))

				case "p2 exhaust 3 attempts":
					codes := []int{40101, 50304, 50402}
					code := codes[min(attempt-1, len(codes)-1)]
					_, _ = w.Write([]byte(fmt.Sprintf(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":%q,"status_code":%d,"status_message":"Upstream flake."}]}`, tid, code)))

				case "p3 non retryable 40000":
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":40000,"status_message":"Bad Request."}]}`))

				case "p4 flake only in round 8":
					mu.Lock()
					readRoundForKW4++
					seen := readRoundForKW4
					mu.Unlock()
					if seen < 9 {
						_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":40602,"status_message":"Task In Queue."}]}`))
						return
					}
					// Round 8 (9th read): retryable code 50401 MUST NOT repost in round 8.
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":50401,"status_message":"Gateway Timeout."}]}`))

				default:
					http.Error(w, "unknown kw "+kw, http.StatusNotFound)
				}

			case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/live/advanced":
				n := liveCalls.Add(1)
				if liveFlakeOnce.Load() {
					w.Header().Set("Content-Type", "application/json")
					if n == 1 {
						_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks_count":1,"tasks_error":1,"tasks":[{"id":"live-flake-1","status_code":50303,"status_message":"Upstream Flake.","cost":0}]}`))
						return
					}
					_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.004,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"live-flake-2","status_code":20000,"status_message":"Ok.","cost":0.004,"result":[{"markdown":"Flake Co live succeeded after retry."}]}]}`))
					return
				}
				// Simulate transport connection reset (no HTTP response) — MUST NEVER retry paid endpoint!
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, hErr := hj.Hijack()
					if hErr == nil {
						_ = conn.Close()
						return
					}
				}
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)

			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		stack := h.newExternalStack(t, srv.URL, 5.0, 20.0)
		worker := h.newWorkerEngine("worker-flake")
		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Jobs:       worker,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})
		handler := aivis.NewAiVisibilityJob(aivis.JobOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Registry:   stack.registry,
			Config:     cfgSvc,
			Events:     h.events,
			Now:        h.clock.Now,
			Sleep:      stack.sleepFn(h.clock),
		})
		if err := worker.Register(handler); err != nil {
			t.Fatalf("Register: %v", err)
		}

		saveRes, err := cfgSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineChatGPT},
			Prompts: []aivis.PromptPatchItem{
				{Text: "p1 flake then succeed"},
				{Text: "p2 exhaust 3 attempts"},
				{Text: "p3 non retryable 40000"},
				{Text: "p4 flake only in round 8"},
			},
		})
		if err != nil {
			t.Fatalf("SaveTracker: %v", err)
		}

		payloadBytes, _ := json.Marshal(aivis.AIVisibilityJobPayload{
			ProjectID: proj.ID,
			TrackerID: saveRes.State.Tracker.ID,
			Trigger:   aivis.RunTriggerScheduled,
		})
		projCopy := proj.ID
		schedJob, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projCopy,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(payloadBytes),
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		// Drive initial submit + all 9 standard poll rounds until terminal.
		for ticks := 0; ticks < 20; ticks++ {
			if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
				t.Fatalf("tick %d DrainOnce = (%d, %v), want (1, nil)", ticks, n, err)
			}
			cur, err := h.jobsRepo.GetJob(ctx, schedJob.ID)
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			if cur.Status.IsTerminal() {
				break
			}
			h.clock.Set(*cur.NextPollAt)
		}

		// Verify exact post counts:
		// p1: 3 (initial + round 0 repost + round 1 repost -> answered)
		// p2: 3 (initial + round 0 repost + round 1 repost -> exhausted, no 4th post)
		// p3: 1 (40000 non-retryable -> no repost)
		// p4: 1 (50401 in round 8 -> no repost in round 8)
		mu.Lock()
		gotPosts := map[string]int{
			"p1": postCountsByKW["p1 flake then succeed"],
			"p2": postCountsByKW["p2 exhaust 3 attempts"],
			"p3": postCountsByKW["p3 non retryable 40000"],
			"p4": postCountsByKW["p4 flake only in round 8"],
		}
		mu.Unlock()
		if gotPosts["p1"] != 3 || gotPosts["p2"] != 3 || gotPosts["p3"] != 1 || gotPosts["p4"] != 1 {
			t.Fatalf("post counts = %+v, want p1=3 p2=3 p3=1 p4=1", gotPosts)
		}

		// Verify repost-<round>-<idx> step records have StepKindPaidSubmission and MaxRetries = 0.
		finalJob, steps, err := h.jobsRepo.GetJobWithSteps(ctx, schedJob.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps: %v", err)
		}
		if !finalJob.Status.IsTerminal() {
			t.Fatalf("expected terminal job after round 8, got %q", finalJob.Status)
		}
		stepMap := make(map[string]jobs.JobStep, len(steps))
		for _, st := range steps {
			stepMap[st.StepKey] = st
		}
		for _, key := range []string{"repost-0-0", "repost-1-0"} {
			st, ok := stepMap[key]
			if !ok {
				t.Fatalf("missing repost step %q", key)
			}
			if st.StepKind != jobs.StepKindPaidSubmission || st.MaxRetries != 0 {
				t.Fatalf("repost step %q = (kind=%q, max_retries=%d), want (paid_submission, 0)", key, st.StepKind, st.MaxRetries)
			}
		}
		for key := range stepMap {
			if strings.HasPrefix(key, "repost-2-") || strings.HasPrefix(key, "repost-8-") {
				t.Fatalf("unexpected repost step %q (past AnswerMaxAttempts or in round 8)", key)
			}
		}

		// Verify transport/connection-reset error on paid live endpoint NEVER retries!
		liveCalls.Store(0)
		liveFlakeOnce.Store(false)
		promptID := saveRes.State.Prompts[0].ID
		transportCheck, err := cfgSvc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{
			MaxCostUSD: 1.0,
			PromptIDs:  []uuid.UUID{promptID},
		})
		if err != nil {
			t.Fatalf("RunCheck(transport): %v", err)
		}
		if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("DrainOnce(transport) = (%d, %v), want (1, nil)", n, err)
		}
		if got := liveCalls.Load(); got != 1 {
			t.Fatalf("transport error retried paid live endpoint: calls=%d, want exactly 1", got)
		}
		trRun, err := h.aivisRepo.GetRun(ctx, proj.ID, transportCheck.Run.ID)
		if err != nil {
			t.Fatalf("GetRun(transport): %v", err)
		}
		if trRun.Status != aivis.RunStatusFailed || trRun.FailedCount != 1 {
			t.Fatalf("transport run = (status=%q, failed=%d), want (failed, 1)", trRun.Status, trRun.FailedCount)
		}

		// Verify explicit upstream flake code 50303 on live endpoint retries once after RetryBackoff (3s) and succeeds.
		liveCalls.Store(0)
		liveFlakeOnce.Store(true)
		sleepsBefore := len(stack.sleeps())
		flakeLiveCheck, err := cfgSvc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{
			MaxCostUSD: 1.0,
			PromptIDs:  []uuid.UUID{promptID},
		})
		if err != nil {
			t.Fatalf("RunCheck(liveFlake): %v", err)
		}
		if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("DrainOnce(liveFlake) = (%d, %v), want (1, nil)", n, err)
		}
		if got := liveCalls.Load(); got != 2 {
			t.Fatalf("live upstream 50303 calls = %d, want 2", got)
		}
		sleepsAfter := stack.sleeps()
		if len(sleepsAfter) <= sleepsBefore || sleepsAfter[len(sleepsAfter)-1] != aivis.RetryBackoff {
			t.Fatalf("expected RetryBackoff=%v sleep on live 50303 retry, got sleeps=%v", aivis.RetryBackoff, sleepsAfter[sleepsBefore:])
		}
		flRun, err := h.aivisRepo.GetRun(ctx, proj.ID, flakeLiveCheck.Run.ID)
		if err != nil {
			t.Fatalf("GetRun(liveFlake): %v", err)
		}
		if flRun.Status != aivis.RunStatusCompleted || flRun.AnsweredCount != 1 {
			t.Fatalf("live flake run = (status=%q, answered=%d), want (completed, 1)", flRun.Status, flRun.AnsweredCount)
		}
	})
}

// --- Gate G6 Test 4: Cancel While Sleeping -> ReconcileActiveRun -> Next RunCheck Succeeds ---

func TestAiVisibilityJob_CancelWhileSleepingReconciles(t *testing.T) {
	openJobDualBackends(t, func(t *testing.T, h *jobDualHarness) {
		ctx := context.Background()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var bodyBuf bytes.Buffer
			_, _ = bodyBuf.ReadFrom(r.Body)
			w.Header().Set("Content-Type", "application/json")

			switch r.URL.Path {
			case "/v3/ai_optimization/chat_gpt/llm_scraper/task_post":
				var items []map[string]any
				_ = json.Unmarshal(bodyBuf.Bytes(), &items)
				tasks := make([]map[string]any, 0, len(items))
				for i, it := range items {
					tag, _ := it["tag"].(string)
					tasks = append(tasks, map[string]any{
						"id": fmt.Sprintf("cancel-cg-%d", i), "status_code": 20100,
						"status_message": "Task Created.", "cost": 0.0012, "data": map[string]any{"tag": tag},
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 20000, "status_message": "Ok.", "cost": 0.0012,
					"tasks_count": len(items), "tasks_error": 0, "tasks": tasks,
				})

			case "/v3/ai_optimization/claude/llm_responses/models":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m1","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"}]}]}`))

			case "/v3/ai_optimization/claude/llm_responses/live":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.18,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"cl-1","status_code":20000,"status_message":"Ok.","cost":0.18,"result":[{"model_name":"claude-sonnet-5","items":[{"type":"message","sections":[{"type":"text","text":"Cancel Co is a leading B2B SaaS platform."}]}]}]}]}`))

			default:
				// Opportunistic task_get stays pending so job enters StatusSleeping.
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"cancel-cg-0","status_code":40602,"status_message":"Task In Queue."}]}`))
			}
		}))
		defer srv.Close()

		stack := h.newExternalStack(t, srv.URL, 5.0, 20.0)
		worker := h.newWorkerEngine("worker-cancel")
		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Jobs:       worker,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})
		handler := aivis.NewAiVisibilityJob(aivis.JobOptions{
			Repo:       h.aivisRepo,
			Projects:   stack.projReader,
			DataForSEO: stack.dfs,
			Budget:     stack.budget,
			Registry:   stack.registry,
			Config:     cfgSvc,
			Events:     h.events,
			Now:        h.clock.Now,
			Sleep:      stack.sleepFn(h.clock),
		})
		if err := worker.Register(handler); err != nil {
			t.Fatalf("Register: %v", err)
		}

		// Case A: Track C answered before sleep -> cancelling sleeping job reconciles run to 'partial'.
		projPartial := h.createProject(t, "Cancel Co", "cancelco.io")
		savePartial, err := cfgSvc.SaveTracker(ctx, projPartial.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineChatGPT, aivis.EngineClaude},
			Prompts: []aivis.PromptPatchItem{{Text: "best b2b workflow tool"}},
		})
		if err != nil {
			t.Fatalf("SaveTracker(partial): %v", err)
		}

		payloadPartial, _ := json.Marshal(aivis.AIVisibilityJobPayload{
			ProjectID: projPartial.ID,
			TrackerID: savePartial.State.Tracker.ID,
			Trigger:   aivis.RunTriggerScheduled,
		})
		projPartialCopy := projPartial.ID
		jPartial, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projPartialCopy,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(payloadPartial),
		})
		if err != nil {
			t.Fatalf("Enqueue(partial): %v", err)
		}
		if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("DrainOnce(partial) = (%d, %v), want (1, nil)", n, err)
		}

		jSnap, err := h.jobsRepo.GetJob(ctx, jPartial.ID)
		if err != nil || jSnap.Status != jobs.StatusSleeping {
			t.Fatalf("expected sleeping job before cancel, got status=%q err=%v", jSnap.Status, err)
		}
		var cp aivis.AIVisibilityCheckpoint
		if err := json.Unmarshal(jSnap.CheckpointJSON, &cp); err != nil {
			t.Fatalf("unmarshal cp: %v", err)
		}

		// Cancel while sleeping via jobs.Engine.Cancel (does NOT re-invoke handler).
		cancelledJob, err := worker.Cancel(ctx, jPartial.ID)
		if err != nil || cancelledJob.Status != jobs.StatusCancelled {
			t.Fatalf("Cancel = (status=%q, err=%v), want cancelled", cancelledJob.Status, err)
		}

		// Next RunCheck triggers ConfigService.ReconcileActiveRun and must succeed without RUN_IN_PROGRESS!
		nextCheck, err := cfgSvc.RunCheck(ctx, projPartial.ID, aivis.RunCheckInput{MaxCostUSD: 5.0})
		if err != nil {
			t.Fatalf("subsequent RunCheck after cancelling sleeping job failed: %v", err)
		}
		if nextCheck.Run.ID == cp.RunID {
			t.Fatalf("expected new run ID, got old run ID %s", nextCheck.Run.ID)
		}

		oldRun, err := h.aivisRepo.GetRun(ctx, projPartial.ID, cp.RunID)
		if err != nil {
			t.Fatalf("GetRun(old): %v", err)
		}
		if oldRun.Status != aivis.RunStatusPartial || oldRun.CompletedAt == nil {
			t.Fatalf("reconciled old run = (status=%q, completed_at=%v), want (partial, non-nil)", oldRun.Status, oldRun.CompletedAt)
		}
		oldObs, err := h.aivisRepo.ListRunObservations(ctx, projPartial.ID, cp.RunID)
		if err != nil {
			t.Fatalf("ListRunObservations(old): %v", err)
		}
		for _, o := range oldObs {
			if o.Engine == aivis.EngineChatGPT {
				if o.CollectionStatus != aivis.CollectionStatusFailed || o.ErrorCode == nil || *o.ErrorCode != "CANCELLED" {
					t.Fatalf("cancelled chatgpt obs = (status=%q, error_code=%v), want (failed, CANCELLED)", o.CollectionStatus, o.ErrorCode)
				}
			}
		}

		// Cancel the newly queued Case A follow-up job so Case B claims its own job cleanly.
		if _, err := worker.Cancel(ctx, nextCheck.JobID); err != nil {
			t.Fatalf("Cancel(nextCheck.JobID): %v", err)
		}

		// Case B: All observations pending before sleep -> cancelling sleeping job reconciles run to 'failed'.
		projFailed := h.createProject(t, "Cancel Failed Co", "cancelfailed.io")
		saveFailed, err := cfgSvc.SaveTracker(ctx, projFailed.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineChatGPT},
			Prompts: []aivis.PromptPatchItem{{Text: "best enterprise security suite"}},
		})
		if err != nil {
			t.Fatalf("SaveTracker(failed): %v", err)
		}
		payloadFailed, _ := json.Marshal(aivis.AIVisibilityJobPayload{
			ProjectID: projFailed.ID,
			TrackerID: saveFailed.State.Tracker.ID,
			Trigger:   aivis.RunTriggerScheduled,
		})
		projFailedCopy := projFailed.ID
		jFailed, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projFailedCopy,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(payloadFailed),
		})
		if err != nil {
			t.Fatalf("Enqueue(failed): %v", err)
		}
		if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("DrainOnce(failed) = (%d, %v), want (1, nil)", n, err)
		}
		jFailedSnap, err := h.jobsRepo.GetJob(ctx, jFailed.ID)
		if err != nil || jFailedSnap.Status != jobs.StatusSleeping {
			t.Fatalf("expected sleeping job for failed-cancel case, got status=%q err=%v", jFailedSnap.Status, err)
		}
		var cpFailed aivis.AIVisibilityCheckpoint
		if err := json.Unmarshal(jFailedSnap.CheckpointJSON, &cpFailed); err != nil {
			t.Fatalf("unmarshal cpFailed: %v", err)
		}
		if _, err := worker.Cancel(ctx, jFailed.ID); err != nil {
			t.Fatalf("Cancel(failed): %v", err)
		}
		if _, err := cfgSvc.RunCheck(ctx, projFailed.ID, aivis.RunCheckInput{MaxCostUSD: 5.0}); err != nil {
			t.Fatalf("subsequent RunCheck(failed case) failed: %v", err)
		}
		oldFailedRun, err := h.aivisRepo.GetRun(ctx, projFailed.ID, cpFailed.RunID)
		if err != nil {
			t.Fatalf("GetRun(oldFailed): %v", err)
		}
		if oldFailedRun.Status != aivis.RunStatusFailed || oldFailedRun.FailedCount != 1 || oldFailedRun.PendingCount != 0 {
			t.Fatalf("reconciled all-pending run = (status=%q, failed=%d, pending=%d), want (failed, 1, 0)", oldFailedRun.Status, oldFailedRun.FailedCount, oldFailedRun.PendingCount)
		}
	})
}

// --- Extra Gate G6 Test 5: MaxTasksPerPost=100 Batching & TaskGetConcurrency=25 1000ms Chunk Pacing ---

func TestAiVisibilityJob_BatchLimitsAndTaskGetChunkPacing(t *testing.T) {
	ctx := context.Background()
	h := openJobSQLiteHarness(t)
	proj := h.createProject(t, "Scale Co", "scaleco.io")

	var (
		mu          sync.Mutex
		postBatches []int
		maxInFlight atomic.Int32
		curInFlight atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBuf bytes.Buffer
		_, _ = bodyBuf.ReadFrom(r.Body)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/task_post":
			var items []map[string]any
			_ = json.Unmarshal(bodyBuf.Bytes(), &items)
			mu.Lock()
			postBatches = append(postBatches, len(items))
			mu.Unlock()
			tasks := make([]map[string]any, 0, len(items))
			for i, it := range items {
				tag, _ := it["tag"].(string)
				tasks = append(tasks, map[string]any{
					"id": fmt.Sprintf("scale-%d-%s", i, tag[:8]), "status_code": 20100,
					"status_message": "Task Created.", "cost": 0.0012, "data": map[string]any{"tag": tag},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 20000, "status_message": "Ok.",
				"cost": float64(len(items)) * 0.0012, "tasks_count": len(items), "tasks_error": 0, "tasks": tasks,
			})

		case strings.HasPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/"):
			in := curInFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if in <= prev || maxInFlight.CompareAndSwap(prev, in) {
					break
				}
			}
			tid := strings.TrimPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/")
			curInFlight.Add(-1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":20000,"status_message":"Ok.","result":[{"markdown":"Scale Co scales B2B tracking."}]}]}`))

		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stack := h.newExternalStack(t, srv.URL, 5.0, 20.0)
	worker := h.newWorkerEngine("worker-scale")
	cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:       h.aivisRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Jobs:       worker,
		JobLookup:  h.jobsRepo,
		Now:        h.clock.Now,
	})
	handler := aivis.NewAiVisibilityJob(aivis.JobOptions{
		Repo:       h.aivisRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Registry:   stack.registry,
		Config:     cfgSvc,
		Events:     h.events,
		Now:        h.clock.Now,
		Sleep:      stack.sleepFn(h.clock),
	})
	if err := worker.Register(handler); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 105 prompts -> task_post batches of [100, 5] and 5 task_get chunks of [25, 25, 25, 25, 5] (4 pacing sleeps of 1000ms).
	prompts := make([]aivis.PromptPatchItem, 0, 105)
	for i := 0; i < 105; i++ {
		prompts = append(prompts, aivis.PromptPatchItem{
			Text: fmt.Sprintf("enterprise b2b geo prompt number %03d", i+1),
		})
	}
	saveRes, err := cfgSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: prompts,
	})
	if err != nil {
		t.Fatalf("SaveTracker(105): %v", err)
	}

	payloadBytes, _ := json.Marshal(aivis.AIVisibilityJobPayload{
		ProjectID: proj.ID,
		TrackerID: saveRes.State.Tracker.ID,
		Trigger:   aivis.RunTriggerScheduled,
	})
	projCopy := proj.ID
	schedJob, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &projCopy,
		JobType:   aivis.JobTypeAIVisibility,
		Payload:   json.RawMessage(payloadBytes),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Submit standard batches -> sleeping.
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("submit DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	mu.Lock()
	gotBatches := append([]int(nil), postBatches...)
	mu.Unlock()
	if len(gotBatches) != 2 || gotBatches[0] != aivis.MaxTasksPerPost || gotBatches[1] != 5 {
		t.Fatalf("task_post batch sizes = %v, want [100 5]", gotBatches)
	}

	// Wake for round 0 read: 105 tasks -> 5 chunks of <=25 -> 4 pacing sleeps of 1000ms.
	h.clock.Advance(aivis.StandardPollIntervals[0])
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("read-0 DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	if maxInFlight.Load() > aivis.TaskGetConcurrency {
		t.Fatalf("max concurrent task_get = %d, exceeds TaskGetConcurrency=%d", maxInFlight.Load(), aivis.TaskGetConcurrency)
	}
	pacingSleeps := stack.sleeps()
	if len(pacingSleeps) != 4 {
		t.Fatalf("chunk pacing sleeps = %v (count=%d), want 4 sleeps of %v", pacingSleeps, len(pacingSleeps), aivis.TaskGetChunkMinInterval)
	}
	for i, d := range pacingSleeps {
		if d != aivis.TaskGetChunkMinInterval {
			t.Fatalf("pacing sleep[%d] = %v, want %v", i, d, aivis.TaskGetChunkMinInterval)
		}
	}

	jFinal, err := h.jobsRepo.GetJob(ctx, schedJob.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if jFinal.Status != jobs.StatusCompleted {
		t.Fatalf("scale job final status = %q, want completed", jFinal.Status)
	}
}

// --- Regression Test 6: Transient DB Errors During Free task_get Preserve PendingTasks ---

type failPersistRepo struct {
	aivis.Repository
	failRemaining atomic.Int32
}

func (r *failPersistRepo) PersistObservationEvidence(ctx context.Context, in aivis.ObservationEvidenceInput) error {
	for {
		cur := r.failRemaining.Load()
		if cur <= 0 {
			break
		}
		if r.failRemaining.CompareAndSwap(cur, cur-1) {
			return fmt.Errorf("%w: transient database write failure", domain.ErrDatabase)
		}
	}
	return r.Repository.PersistObservationEvidence(ctx, in)
}

func TestAiVisibilityJob_TransientDBErrorPreservesPendingTasks(t *testing.T) {
	ctx := context.Background()
	h := openJobSQLiteHarness(t)

	var (
		postCount    atomic.Int32
		lateArrived  atomic.Bool
		return40000  atomic.Bool
		taskGetCount atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBuf bytes.Buffer
		_, _ = bodyBuf.ReadFrom(r.Body)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/task_post":
			postCount.Add(1)
			var items []map[string]any
			_ = json.Unmarshal(bodyBuf.Bytes(), &items)
			tasks := make([]map[string]any, 0, len(items))
			for i, it := range items {
				tag, _ := it["tag"].(string)
				tasks = append(tasks, map[string]any{
					"id":             fmt.Sprintf("db-err-cg-%d-%s", i, tag[:8]),
					"status_code":    20100,
					"status_message": "Task Created.",
					"cost":           0.0012,
					"data":           map[string]any{"tag": tag},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 20000, "status_message": "Ok.",
				"cost": float64(len(items)) * 0.0012, "tasks_count": len(items), "tasks_error": 0, "tasks": tasks,
			})

		case strings.HasPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/"):
			taskGetCount.Add(1)
			tid := strings.TrimPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/")
			if return40000.Load() {
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":40000,"status_message":"Invalid syntax."}]}`))
				return
			}
			if !lateArrived.Load() {
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":40602,"status_message":"Task In Queue."}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"` + tid + `","status_code":20000,"status_message":"Ok.","result":[{"markdown":"Acme Cloud survives transient DB write failures."}]}]}`))

		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	const dailyLimit = 2.0
	stack := h.newExternalStack(t, srv.URL, 1.0, dailyLimit)
	wrappedRepo := &failPersistRepo{Repository: h.aivisRepo}
	worker := h.newWorkerEngine("worker-db-err")
	cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:       h.aivisRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Jobs:       worker,
		JobLookup:  h.jobsRepo,
		Now:        h.clock.Now,
	})
	handler := aivis.NewAiVisibilityJob(aivis.JobOptions{
		Repo:       wrappedRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Registry:   stack.registry,
		Config:     cfgSvc,
		Events:     h.events,
		Now:        h.clock.Now,
		Sleep:      stack.sleepFn(h.clock),
	})
	if err := worker.Register(handler); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Sub-case A: transient PersistObservationEvidence error during poll_standard preserves task & recovers on next poll at $0.00.
	projA := h.createProject(t, "Acme Cloud", "acme.io")
	saveA, err := cfgSvc.SaveTracker(ctx, projA.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: []aivis.PromptPatchItem{{Text: "transient poll db error recovery"}},
	})
	if err != nil {
		t.Fatalf("SaveTracker(A): %v", err)
	}
	payloadA, _ := json.Marshal(aivis.AIVisibilityJobPayload{
		ProjectID: projA.ID,
		TrackerID: saveA.State.Tracker.ID,
		Trigger:   aivis.RunTriggerScheduled,
	})
	projACopy := projA.ID
	jobA, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &projACopy,
		JobType:   aivis.JobTypeAIVisibility,
		Payload:   json.RawMessage(payloadA),
	})
	if err != nil {
		t.Fatalf("Enqueue(A): %v", err)
	}
	lateArrived.Store(true)
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("submit(A) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	postsBeforeA := postCount.Load()

	// Inject transient DB error on round 0 persist.
	wrappedRepo.failRemaining.Store(1)
	h.clock.Advance(aivis.StandardPollIntervals[0])
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("round 0(A) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	jA0, err := h.jobsRepo.GetJob(ctx, jobA.ID)
	if err != nil {
		t.Fatalf("GetJob(A0): %v", err)
	}
	if jA0.Status != jobs.StatusSleeping {
		t.Fatalf("after transient DB error in poll_standard: job status = %q, want sleeping (task must stay in PendingTasks)", jA0.Status)
	}
	var cpA aivis.AIVisibilityCheckpoint
	if err := json.Unmarshal(jA0.CheckpointJSON, &cpA); err != nil {
		t.Fatalf("unmarshal cpA: %v", err)
	}
	if len(cpA.PendingTasks) != 1 {
		t.Fatalf("PendingTasks after transient DB error = %d, want 1", len(cpA.PendingTasks))
	}

	// Next poll round succeeds and recovers the paid answer at $0.00 (no extra task_post).
	h.clock.Advance(aivis.StandardPollIntervals[1])
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("round 1(A) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	if postCount.Load() != postsBeforeA {
		t.Fatalf("expected zero extra task_post calls, got %d", postCount.Load()-postsBeforeA)
	}
	runA, err := h.aivisRepo.GetRun(ctx, projA.ID, cpA.RunID)
	if err != nil {
		t.Fatalf("GetRun(A): %v", err)
	}
	if runA.Status != aivis.RunStatusCompleted || runA.AnsweredCount != 1 {
		t.Fatalf("runA = (status=%q, answered=%d), want (completed, 1)", runA.Status, runA.AnsweredCount)
	}

	// Sub-case B: transient DB error during late_read at $0.00 remaining budget preserves task & recovers on next late_read.
	projB := h.createProject(t, "Acme Late DB", "acmelatedb.io")
	saveB, err := cfgSvc.SaveTracker(ctx, projB.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: []aivis.PromptPatchItem{{Text: "transient late_read db error recovery"}},
	})
	if err != nil {
		t.Fatalf("SaveTracker(B): %v", err)
	}
	payloadB, _ := json.Marshal(aivis.AIVisibilityJobPayload{
		ProjectID: projB.ID,
		TrackerID: saveB.State.Tracker.ID,
		Trigger:   aivis.RunTriggerScheduled,
	})
	projBCopy := projB.ID
	jobB, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &projBCopy,
		JobType:   aivis.JobTypeAIVisibility,
		Payload:   json.RawMessage(payloadB),
	})
	if err != nil {
		t.Fatalf("Enqueue(B): %v", err)
	}
	lateArrived.Store(false)
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("submit(B) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	for _, iv := range aivis.StandardPollIntervals {
		h.clock.Advance(iv)
		if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
			t.Fatalf("poll(B) DrainOnce = (%d, %v), want (1, nil)", n, err)
		}
	}

	// Exhaust daily budget to $0.00 before late_read round 1.
	exhaustDailyBudgetToZero(t, ctx, h, stack.guard, dailyLimit)
	lateArrived.Store(true)
	wrappedRepo.failRemaining.Store(1)

	h.clock.Advance(aivis.LateReadInterval)
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("late_read 1(B) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	jB1, err := h.jobsRepo.GetJob(ctx, jobB.ID)
	if err != nil {
		t.Fatalf("GetJob(B1): %v", err)
	}
	if jB1.Status != jobs.StatusSleeping {
		t.Fatalf("after transient DB error in late_read: job status = %q, want sleeping", jB1.Status)
	}
	var cpB aivis.AIVisibilityCheckpoint
	if err := json.Unmarshal(jB1.CheckpointJSON, &cpB); err != nil {
		t.Fatalf("unmarshal cpB: %v", err)
	}
	if len(cpB.PendingTasks) != 1 {
		t.Fatalf("PendingTasks after late_read transient DB error = %d, want 1", len(cpB.PendingTasks))
	}

	// Next late_read wake succeeds at $0.00 budget and upgrades run failed -> completed!
	h.clock.Advance(aivis.LateReadInterval)
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("late_read 2(B) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	runB, err := h.aivisRepo.GetRun(ctx, projB.ID, cpB.RunID)
	if err != nil {
		t.Fatalf("GetRun(B): %v", err)
	}
	if runB.Status != aivis.RunStatusCompleted || runB.AnsweredCount != 1 {
		t.Fatalf("runB = (status=%q, answered=%d), want (completed, 1)", runB.Status, runB.AnsweredCount)
	}

	// Sub-case C: transient DB error persisting terminal upstream failure (40000) keeps task pending until persisted.
	h.clock.Set(h.clock.Now().UTC().Truncate(24 * time.Hour).Add(24*time.Hour + 8*time.Hour))
	projC := h.createProject(t, "Acme Fail DB", "acmefaildb.io")
	saveC, err := cfgSvc.SaveTracker(ctx, projC.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: []aivis.PromptPatchItem{{Text: "transient terminal fail persist error"}},
	})
	if err != nil {
		t.Fatalf("SaveTracker(C): %v", err)
	}
	payloadC, _ := json.Marshal(aivis.AIVisibilityJobPayload{
		ProjectID: projC.ID,
		TrackerID: saveC.State.Tracker.ID,
		Trigger:   aivis.RunTriggerScheduled,
	})
	projCCopy := projC.ID
	jobC, err := worker.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &projCCopy,
		JobType:   aivis.JobTypeAIVisibility,
		Payload:   json.RawMessage(payloadC),
	})
	if err != nil {
		t.Fatalf("Enqueue(C): %v", err)
	}
	return40000.Store(true)
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("submit(C) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}

	wrappedRepo.failRemaining.Store(1)
	h.clock.Advance(aivis.StandardPollIntervals[0])
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("round 0(C) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	jC0, err := h.jobsRepo.GetJob(ctx, jobC.ID)
	if err != nil {
		t.Fatalf("GetJob(C0): %v", err)
	}
	if jC0.Status != jobs.StatusSleeping {
		t.Fatalf("after transient DB error in persistObservationFailure: job status = %q, want sleeping", jC0.Status)
	}
	var cpC aivis.AIVisibilityCheckpoint
	if err := json.Unmarshal(jC0.CheckpointJSON, &cpC); err != nil {
		t.Fatalf("unmarshal cpC: %v", err)
	}
	if len(cpC.PendingTasks) != 1 {
		t.Fatalf("PendingTasks after persistObservationFailure DB error = %d, want 1", len(cpC.PendingTasks))
	}

	// Next poll persists UPSTREAM_40000 cleanly and finalizes.
	h.clock.Advance(aivis.StandardPollIntervals[1])
	if n, err := worker.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("round 1(C) DrainOnce = (%d, %v), want (1, nil)", n, err)
	}
	obsC, err := h.aivisRepo.ListRunObservations(ctx, projC.ID, cpC.RunID)
	if err != nil || len(obsC) != 1 {
		t.Fatalf("ListRunObservations(C) = (%d, %v), want 1", len(obsC), err)
	}
	if obsC[0].CollectionStatus != aivis.CollectionStatusFailed || obsC[0].ErrorCode == nil || *obsC[0].ErrorCode != "UPSTREAM_40000" {
		t.Fatalf("obsC = (status=%q, error_code=%v), want (failed, UPSTREAM_40000)", obsC[0].CollectionStatus, obsC[0].ErrorCode)
	}
}

// --- Regression Test 7: Replay of Completed live-<i> / models-<engine>-<i> Preserves evaluator_degraded ---

type crashOnRecomputeRepo struct {
	aivis.Repository
	cancelOnce sync.Once
	cancelFn   context.CancelFunc
}

func (r *crashOnRecomputeRepo) RecomputeRunCounts(ctx context.Context, runID uuid.UUID, evaluatorMode string, evaluatorDegraded bool, finalize bool, now time.Time) (aivis.Run, error) {
	crashed := false
	r.cancelOnce.Do(func() {
		crashed = true
		if r.cancelFn != nil {
			r.cancelFn()
		}
	})
	if crashed {
		return aivis.Run{}, context.Canceled
	}
	return r.Repository.RecomputeRunCounts(ctx, runID, evaluatorMode, evaluatorDegraded, finalize, now)
}

func TestAiVisibilityJob_ReplayPreservesEvaluatorDegradedMetadata(t *testing.T) {
	ctx := context.Background()

	// Remote evaluator loopback server returning HTTP 500 to force fallback_local (Meta.Degraded = true).
	evalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "remote evaluator down", http.StatusInternalServerError)
	}))
	defer evalSrv.Close()

	degradedReg, err := provider.NewRegistry(
		config.APISwapConfig{
			BaseURL:        evalSrv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFallbackLocal,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
			},
		},
		provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
		provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
	)
	if err != nil {
		t.Fatalf("provider.NewRegistry(degraded): %v", err)
	}

	var (
		liveCalls   atomic.Int32
		claudeCalls atomic.Int32
	)
	dfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/ai_optimization/chat_gpt/llm_scraper/live/advanced":
			liveCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.004,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"live-deg-1","status_code":20000,"status_message":"Ok.","cost":0.004,"result":[{"markdown":"Acme Cloud degraded fallback answer."}]}]}`))
		case "/v3/ai_optimization/claude/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m1","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"}]}]}`))
		case "/v3/ai_optimization/claude/llm_responses/live":
			claudeCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.18,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"cl-deg-1","status_code":20000,"status_message":"Ok.","cost":0.18,"result":[{"model_name":"claude-sonnet-5","items":[{"type":"message","sections":[{"type":"text","text":"Acme Cloud Track C degraded fallback answer."}]}]}]}]}`))
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer dfsSrv.Close()

	cases := []struct {
		name    string
		engine  aivis.Engine
		stepKey string
		callCtr *atomic.Int32
	}{
		{name: "live_batch_replay", engine: aivis.EngineChatGPT, stepKey: "live-0", callCtr: &liveCalls},
		{name: "models_batch_replay", engine: aivis.EngineClaude, stepKey: "models-claude-0", callCtr: &claudeCalls},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.callCtr.Store(0)
			h := openJobSQLiteHarness(t)
			proj := h.createProject(t, "Acme Cloud", "acme.io")
			stack := h.newExternalStack(t, dfsSrv.URL, 5.0, 20.0)

			worker1 := h.newWorkerEngine("worker-deg-1")
			cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
				Repo:       h.aivisRepo,
				Projects:   stack.projReader,
				DataForSEO: stack.dfs,
				Budget:     stack.budget,
				Jobs:       worker1,
				JobLookup:  h.jobsRepo,
				Now:        h.clock.Now,
			})
			if _, err := cfgSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
				Engines: []aivis.Engine{tc.engine},
				Prompts: []aivis.PromptPatchItem{{Text: "best b2b degraded replay test"}},
			}); err != nil {
				t.Fatalf("SaveTracker: %v", err)
			}

			runRes, err := cfgSvc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 2.0})
			if err != nil {
				t.Fatalf("RunCheck: %v", err)
			}

			// Worker #1 completes the paid batch step (committing job_steps) and crashes on RecomputeRunCounts
			// BEFORE ai_runs.evaluator_degraded is persisted.
			w1Ctx, w1Cancel := context.WithCancel(ctx)
			crashRepo := &crashOnRecomputeRepo{Repository: h.aivisRepo, cancelFn: w1Cancel}
			if err := worker1.Register(aivis.NewAiVisibilityJob(aivis.JobOptions{
				Repo:       crashRepo,
				Projects:   stack.projReader,
				DataForSEO: stack.dfs,
				Budget:     stack.budget,
				Registry:   degradedReg,
				Config:     cfgSvc,
				Events:     h.events,
				Now:        h.clock.Now,
				Sleep:      stack.sleepFn(h.clock),
			})); err != nil {
				t.Fatalf("Register worker1: %v", err)
			}

			_, w1Err := worker1.DrainOnce(w1Ctx, 1)
			if !errors.Is(w1Err, context.Canceled) {
				t.Fatalf("worker1 DrainOnce err = %v, want context.Canceled", w1Err)
			}

			// Verify step committed to job_steps while ai_runs.evaluator_degraded is still false.
			_, stepsAfterW1, err := h.jobsRepo.GetJobWithSteps(ctx, runRes.JobID)
			if err != nil {
				t.Fatalf("GetJobWithSteps(W1): %v", err)
			}
			foundCompleted := false
			for _, st := range stepsAfterW1 {
				if st.StepKey == tc.stepKey && st.Status == jobs.StepStatusCompleted {
					foundCompleted = true
				}
			}
			if !foundCompleted {
				t.Fatalf("expected step %q completed in job_steps before crash, got %+v", tc.stepKey, stepsAfterW1)
			}
			runBeforeW2, err := h.aivisRepo.GetRun(ctx, proj.ID, runRes.Run.ID)
			if err != nil {
				t.Fatalf("GetRun(before W2): %v", err)
			}
			if runBeforeW2.EvaluatorDegraded {
				t.Fatalf("expected ai_runs.evaluator_degraded == false prior to Worker #2 replay")
			}

			// Worker #2 resumes, replays the completed step with zero duplicate paid HTTP calls,
			// and must preserve ai_runs.evaluator_degraded == true through finalize_initial!
			worker2 := h.newWorkerEngine("worker-deg-2")
			if err := worker2.Register(aivis.NewAiVisibilityJob(aivis.JobOptions{
				Repo:       h.aivisRepo,
				Projects:   stack.projReader,
				DataForSEO: stack.dfs,
				Budget:     stack.budget,
				Registry:   degradedReg,
				Config:     cfgSvc,
				Events:     h.events,
				Now:        h.clock.Now,
				Sleep:      stack.sleepFn(h.clock),
			})); err != nil {
				t.Fatalf("Register worker2: %v", err)
			}
			if n, err := worker2.DrainOnce(ctx, 1); err != nil || n != 1 {
				t.Fatalf("worker2 DrainOnce = (%d, %v), want (1, nil)", n, err)
			}

			if got := tc.callCtr.Load(); got != 1 {
				t.Fatalf("paid HTTP calls across crash+replay = %d, want exactly 1", got)
			}
			runFinal, err := h.aivisRepo.GetRun(ctx, proj.ID, runRes.Run.ID)
			if err != nil {
				t.Fatalf("GetRun(final): %v", err)
			}
			if runFinal.Status != aivis.RunStatusCompleted {
				t.Fatalf("runFinal.Status = %q, want completed", runFinal.Status)
			}
			if !runFinal.EvaluatorDegraded {
				t.Fatalf("runFinal.EvaluatorDegraded = false after replaying %q, want true", tc.stepKey)
			}
			if runFinal.EvaluatorMode != config.ModeRemoteAPI {
				t.Fatalf("runFinal.EvaluatorMode = %q, want %q", runFinal.EvaluatorMode, config.ModeRemoteAPI)
			}
		})
	}
}

type failFirstNonFinalRecomputeRepo struct {
	aivis.Repository
	failedOnce atomic.Bool
}

func (r *failFirstNonFinalRecomputeRepo) RecomputeRunCounts(
	ctx context.Context,
	runID uuid.UUID,
	evaluatorMode string,
	evaluatorDegraded bool,
	finalize bool,
	now time.Time,
) (aivis.Run, error) {
	if !finalize && r.failedOnce.CompareAndSwap(false, true) {
		return aivis.Run{}, fmt.Errorf("%w: transient recompute failure during collect_live", domain.ErrDatabase)
	}
	return r.Repository.RecomputeRunCounts(ctx, runID, evaluatorMode, evaluatorDegraded, finalize, now)
}

func TestAiVisibilityJob_TransientRecomputeFailurePreservesDegradedAcrossPhaseTransition(t *testing.T) {
	ctx := context.Background()

	// Remote evaluator starts down (500 -> fallback_local degraded=true during Worker #1's collect_live),
	// then recovers (200 -> healthy remote_api degraded=false during Worker #2's collect_models).
	var failEval atomic.Bool
	failEval.Store(true)
	evalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failEval.Load() {
			http.Error(w, "remote evaluator temporarily unavailable", http.StatusInternalServerError)
			return
		}
		var req domain.AIVisibilityEvaluateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		obsID := ""
		if len(req.Payload.Observations) > 0 {
			obsID = req.Payload.Observations[0].ObservationID
		}
		matches := make([]domain.AIVisibilityMatch, 0, len(req.Payload.BrandSpecs))
		for _, b := range req.Payload.BrandSpecs {
			matches = append(matches, domain.AIVisibilityMatch{
				ObservationID: obsID,
				Brand:         b.Name,
				BrandDomain:   b.Domain,
				Mentioned:     true,
				Cited:         false,
				MatchSource:   aivis.MatchSourceProse,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         domain.StatusOK,
			"schema_version": domain.SchemaVersionV1,
			"result": map[string]any{
				"matches": matches,
			},
			"meta": map[string]any{
				"provider_version": "remote-v1",
				"latency_ms":       5,
				"degraded":         false,
			},
		})
	}))
	defer evalSrv.Close()

	reg, err := provider.NewRegistry(
		config.APISwapConfig{
			BaseURL:        evalSrv.URL,
			APIKey:         "test-remote-key",
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFallbackLocal,
			Capabilities: map[string]config.CapabilitySlotConfig{
				domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
			},
		},
		provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
		provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
	)
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}

	var (
		liveCalls     atomic.Int32
		claudeCalls   atomic.Int32
		crashOnClaude atomic.Bool
		worker1Cancel context.CancelFunc
	)
	crashOnClaude.Store(true)

	dfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/ai_optimization/chat_gpt/llm_scraper/live/advanced":
			liveCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.004,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"live-deg-phase-1","status_code":20000,"status_message":"Ok.","cost":0.004,"result":[{"markdown":"Acme Cloud live answer during degraded evaluator."}]}]}`))
		case "/v3/ai_optimization/claude/llm_responses/models":
			if crashOnClaude.CompareAndSwap(true, false) && worker1Cancel != nil {
				worker1Cancel()
				http.Error(w, "worker shutdown", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m1","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"}]}]}`))
		case "/v3/ai_optimization/claude/llm_responses/live":
			claudeCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.18,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"cl-ok-phase-2","status_code":20000,"status_message":"Ok.","cost":0.18,"result":[{"model_name":"claude-sonnet-5","items":[{"type":"message","sections":[{"type":"text","text":"Acme Cloud Track C answer after evaluator recovered."}]}]}]}]}`))
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer dfsSrv.Close()

	h := openJobSQLiteHarness(t)
	proj := h.createProject(t, "Acme Cloud", "acme.io")
	stack := h.newExternalStack(t, dfsSrv.URL, 5.0, 20.0)

	worker1 := h.newWorkerEngine("worker-phase-1")
	cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:       h.aivisRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Jobs:       worker1,
		JobLookup:  h.jobsRepo,
		Now:        h.clock.Now,
	})
	if _, err := cfgSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT, aivis.EngineClaude},
		Prompts: []aivis.PromptPatchItem{{Text: "best b2b observability platform"}},
	}); err != nil {
		t.Fatalf("SaveTracker: %v", err)
	}

	runRes, err := cfgSvc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 2.0})
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}

	// Worker #1 runs collect_live (degrades via fallback_local), suffers a transient
	// RecomputeRunCounts failure inside refreshAndPublish, transitions checkpoint to
	// collect_models, and then shuts down cleanly when entering collect_models.
	w1Ctx, cancel := context.WithCancel(ctx)
	worker1Cancel = cancel
	defer cancel()

	flakyRepo := &failFirstNonFinalRecomputeRepo{Repository: h.aivisRepo}
	if err := worker1.Register(aivis.NewAiVisibilityJob(aivis.JobOptions{
		Repo:       flakyRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Registry:   reg,
		Config:     cfgSvc,
		Events:     h.events,
		Now:        h.clock.Now,
		Sleep:      stack.sleepFn(h.clock),
	})); err != nil {
		t.Fatalf("Register worker1: %v", err)
	}

	_, w1Err := worker1.DrainOnce(w1Ctx, 1)
	if !errors.Is(w1Err, context.Canceled) {
		t.Fatalf("worker1 DrainOnce err = %v, want context.Canceled", w1Err)
	}
	if !flakyRepo.failedOnce.Load() {
		t.Fatal("expected RecomputeRunCounts to fail transiently during collect_live")
	}

	// Confirm ai_runs.evaluator_degraded is still false in DB and checkpoint advanced to collect_models.
	runMid, err := h.aivisRepo.GetRun(ctx, proj.ID, runRes.Run.ID)
	if err != nil {
		t.Fatalf("GetRun(mid): %v", err)
	}
	if runMid.EvaluatorDegraded {
		t.Fatal("expected ai_runs.evaluator_degraded == false after transient RecomputeRunCounts failure")
	}
	jobMid, err := h.jobsRepo.GetJob(ctx, runRes.JobID)
	if err != nil {
		t.Fatalf("GetJob(mid): %v", err)
	}
	var cpMid aivis.AIVisibilityCheckpoint
	if err := json.Unmarshal(jobMid.CheckpointJSON, &cpMid); err != nil {
		t.Fatalf("unmarshal mid checkpoint: %v", err)
	}
	if cpMid.Phase != aivis.PhaseCollectModels {
		t.Fatalf("mid checkpoint phase = %q, want %q", cpMid.Phase, aivis.PhaseCollectModels)
	}

	// Remote evaluator recovers before Worker #2 resumes at collect_models!
	failEval.Store(false)

	worker2 := h.newWorkerEngine("worker-phase-2")
	if err := worker2.Register(aivis.NewAiVisibilityJob(aivis.JobOptions{
		Repo:       h.aivisRepo,
		Projects:   stack.projReader,
		DataForSEO: stack.dfs,
		Budget:     stack.budget,
		Registry:   reg,
		Config:     cfgSvc,
		Events:     h.events,
		Now:        h.clock.Now,
		Sleep:      stack.sleepFn(h.clock),
	})); err != nil {
		t.Fatalf("Register worker2: %v", err)
	}
	if n, err := worker2.DrainOnce(ctx, 1); err != nil || n != 1 {
		t.Fatalf("worker2 DrainOnce = (%d, %v), want (1, nil)", n, err)
	}

	if got := liveCalls.Load(); got != 1 {
		t.Fatalf("liveCalls = %d, want 1", got)
	}
	if got := claudeCalls.Load(); got != 1 {
		t.Fatalf("claudeCalls = %d, want 1", got)
	}
	runFinal, err := h.aivisRepo.GetRun(ctx, proj.ID, runRes.Run.ID)
	if err != nil {
		t.Fatalf("GetRun(final): %v", err)
	}
	if runFinal.Status != aivis.RunStatusCompleted {
		t.Fatalf("runFinal.Status = %q, want completed", runFinal.Status)
	}
	if !runFinal.EvaluatorDegraded {
		t.Fatal("runFinal.EvaluatorDegraded = false, want true (preserved via checkpoint across phase transition)")
	}
	if runFinal.EvaluatorMode != config.ModeRemoteAPI {
		t.Fatalf("runFinal.EvaluatorMode = %q, want %q", runFinal.EvaluatorMode, config.ModeRemoteAPI)
	}
}
