package aivis_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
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
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type dualBackendHarness struct {
	name      string
	projSvc   *projects.Service
	ctxStore  projctx.Store
	ctxSvc    *projctx.Service
	jobsRepo  *jobs.Repository
	jobsEng   *jobs.Engine
	aivisRepo aivis.Repository
	spend     domain.SpendLedgerStore
	clock     *fakeclock.Clock
}

func openDualBackends(t *testing.T, fn func(t *testing.T, h *dualBackendHarness)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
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

		clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		projSvc := projects.NewService(sqlite.NewProjectRepository(sdb))
		ctxStore := sqlite.NewContextStore(sdb)
		ctxSvc := projctx.NewService(ctxStore, projSvc)
		jobsStore := sqlite.NewJobsStore(sdb)
		jobsRepo := jobs.NewRepository(jobsStore)
		jobsEng := jobs.NewEngine(jobsStore, nil, jobs.EngineConfig{Clock: clk.Now})

		fn(t, &dualBackendHarness{
			name:      "sqlite",
			projSvc:   projSvc,
			ctxStore:  ctxStore,
			ctxSvc:    ctxSvc,
			jobsRepo:  jobsRepo,
			jobsEng:   jobsEng,
			aivisRepo: sqlite.NewAIVisRepository(sdb),
			spend:     sqlite.NewSpendLedgerStore(sdb),
			clock:     clk,
		})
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

		clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
		projSvc := projects.NewService(postgres.NewProjectRepository(pool))
		ctxStore := postgres.NewContextStore(pool)
		ctxSvc := projctx.NewService(ctxStore, projSvc)
		jobsStore := postgres.NewJobsStore(pool)
		jobsRepo := jobs.NewRepository(jobsStore)
		jobsEng := jobs.NewEngine(jobsStore, nil, jobs.EngineConfig{Clock: clk.Now})

		fn(t, &dualBackendHarness{
			name:      "postgres",
			projSvc:   projSvc,
			ctxStore:  ctxStore,
			ctxSvc:    ctxSvc,
			jobsRepo:  jobsRepo,
			jobsEng:   jobsEng,
			aivisRepo: postgres.NewAIVisRepository(pool),
			spend:     postgres.NewSpendLedgerStore(pool),
			clock:     clk,
		})
	})
}

func (h *dualBackendHarness) createProject(t *testing.T, in projects.CreateProjectInput) projects.Project {
	t.Helper()
	ctx := context.Background()
	p, err := h.projSvc.Create(ctx, in)
	if err != nil {
		t.Fatalf("create project %q: %v", in.Name, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.projSvc.Delete(cleanupCtx, p.ID, true)
	})
	return p
}

func intPtr(v int) *int    { return &v }
func boolPtr(b bool) *bool { return &b }
func f64Ptr(v float64) *float64 {
	return &v
}

func assertAiVisErrorCode(t *testing.T, err error, wantSentinel error, wantCode string, wantStatus int) *aivis.AiVisibilityError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %q, got nil", wantCode)
	}
	if wantSentinel != nil && !errors.Is(err, wantSentinel) {
		t.Fatalf("expected errors.Is(err, %v), got %v", wantSentinel, err)
	}
	var aiErr *aivis.AiVisibilityError
	if !errors.As(err, &aiErr) {
		t.Fatalf("expected *aivis.AiVisibilityError, got %T (%v)", err, err)
	}
	if aiErr.Code != wantCode {
		t.Fatalf("AiVisibilityError.Code = %q, want %q (msg=%q)", aiErr.Code, wantCode, aiErr.Message)
	}
	if wantStatus > 0 {
		if status, _ := domain.ErrorStatusAndCode(err); status != wantStatus {
			t.Fatalf("HTTP status = %d, want %d (err=%v)", status, wantStatus, err)
		}
	}
	return aiErr
}

// --- Consumer-side in-memory fakes for external dependencies ---

type fakeDataForSEOAIClient struct {
	configured bool
	calls      atomic.Int32
}

func (f *fakeDataForSEOAIClient) IsConfigured(context.Context) bool { return f.configured }
func (f *fakeDataForSEOAIClient) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	f.calls.Add(1)
	return aivis.TrackingTaskPostResp{}, errors.New("unexpected PostTrackingTasks call")
}
func (f *fakeDataForSEOAIClient) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	f.calls.Add(1)
	return aivis.TrackingLiveResp{}, errors.New("unexpected FetchTrackingLive call")
}
func (f *fakeDataForSEOAIClient) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	f.calls.Add(1)
	return aivis.TrackingTaskOutcome{}, errors.New("unexpected GetTrackingTaskResult call")
}
func (f *fakeDataForSEOAIClient) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	f.calls.Add(1)
	return nil, errors.New("unexpected ListLLMModels call")
}
func (f *fakeDataForSEOAIClient) ResolveLatestModelName(context.Context, aivis.ModelSlug) (string, error) {
	f.calls.Add(1)
	return "", errors.New("unexpected ResolveLatestModelName call")
}
func (f *fakeDataForSEOAIClient) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	f.calls.Add(1)
	return errors.New("unexpected ValidateModelName call")
}
func (f *fakeDataForSEOAIClient) FetchLLMResponse(context.Context, aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	f.calls.Add(1)
	return aivis.LLMResponseResult{}, errors.New("unexpected FetchLLMResponse call")
}
func (f *fakeDataForSEOAIClient) MentionsSearch(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	f.calls.Add(1)
	return nil, 0, errors.New("unexpected MentionsSearch call")
}
func (f *fakeDataForSEOAIClient) AggregatedMetrics(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	f.calls.Add(1)
	return aivis.AggregatedTotal{}, 0, errors.New("unexpected AggregatedMetrics call")
}
func (f *fakeDataForSEOAIClient) TopPages(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	f.calls.Add(1)
	return nil, 0, errors.New("unexpected TopPages call")
}
func (f *fakeDataForSEOAIClient) CrossAggregatedMetrics(context.Context, aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	f.calls.Add(1)
	return nil, 0, errors.New("unexpected CrossAggregatedMetrics call")
}

type fakeRelevanceLLMClient struct {
	mu               sync.Mutex
	configured       bool
	calls            int
	lastSystemPrompt string
	lastUserPrompt   string
	lastMaxTokens    int
	result           aivis.GeneratedTopic
	costUSD          float64
	err              error
}

func (f *fakeRelevanceLLMClient) IsConfigured(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.configured
}

func (f *fakeRelevanceLLMClient) FilterRelevantQuestionIDs(context.Context, string, string, int) ([]int, float64, error) {
	return nil, 0, errors.New("not implemented")
}

func (f *fakeRelevanceLLMClient) GenerateTopicPrompts(_ context.Context, systemPrompt, userPrompt string, maxTokens int) (aivis.GeneratedTopic, float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastSystemPrompt = systemPrompt
	f.lastUserPrompt = userPrompt
	f.lastMaxTokens = maxTokens
	if f.err != nil {
		return aivis.GeneratedTopic{}, 0, f.err
	}
	return f.result, f.costUSD, nil
}

type fakeBudgetChecker struct {
	mu            sync.Mutex
	calls         int
	lastProjectID uuid.UUID
	lastEstUSD    float64
	lastMaxUSD    *float64
	err           error
}

func (f *fakeBudgetChecker) CheckBudget(_ context.Context, projectID uuid.UUID, estimatedUpperBoundUSD float64, callerMaxCostUSD *float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastProjectID = projectID
	f.lastEstUSD = estimatedUpperBoundUSD
	if callerMaxCostUSD != nil {
		v := *callerMaxCostUSD
		f.lastMaxUSD = &v
	} else {
		f.lastMaxUSD = nil
	}
	return f.err
}

type staticSettingsProvider struct {
	settings external.RuntimeSettings
}

func (s staticSettingsProvider) ResolveExternalSettings(context.Context) (external.RuntimeSettings, error) {
	return s.settings, nil
}

func openSQLiteHarness(t *testing.T) *dualBackendHarness {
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

	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	projSvc := projects.NewService(sqlite.NewProjectRepository(sdb))
	ctxSvc := projctx.NewService(sqlite.NewContextStore(sdb), projSvc)
	jobsStore := sqlite.NewJobsStore(sdb)
	jobsRepo := jobs.NewRepository(jobsStore)
	jobsEng := jobs.NewEngine(jobsStore, nil, jobs.EngineConfig{Clock: clk.Now})

	return &dualBackendHarness{
		name:      "sqlite",
		projSvc:   projSvc,
		ctxSvc:    ctxSvc,
		jobsRepo:  jobsRepo,
		jobsEng:   jobsEng,
		aivisRepo: sqlite.NewAIVisRepository(sdb),
		spend:     sqlite.NewSpendLedgerStore(sdb),
		clock:     clk,
	}
}

func newConfigServiceForHarness(
	h *dualBackendHarness,
	dfs aivis.DataForSEOAIClient,
	llm aivis.RelevanceLLMClient,
	budget aivis.BudgetChecker,
) *aivis.ConfigService {
	return aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:       h.aivisRepo,
		Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
		DataForSEO: dfs,
		LLM:        llm,
		Budget:     budget,
		Schedules:  aivis.NewScheduleSyncerAdapter(h.jobsRepo),
		Jobs:       h.jobsEng,
		JobLookup:  h.jobsRepo,
		Now:        h.clock.Now,
	})
}

// --- Test Group 1: Tracker Defaults, Capabilities, Caps & Market Validation ---

func TestConfigService_TrackerDefaultsCapabilitiesAndMarketValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := openSQLiteHarness(t)
	dfs := &fakeDataForSEOAIClient{configured: true}
	svc := newConfigServiceForHarness(h, dfs, &fakeRelevanceLLMClient{configured: true}, &fakeBudgetChecker{})

	// 1. Verify EngineCapabilities counts dynamically (Ruling R9: ClaudeAllowedCountries = 36,
	//    EngineUnsupportedLocationCodes(claude) = 211 - 34 = 177 because projects.AllMarkets omits CN & RU).
	caps := svc.EngineCapabilities()
	if len(caps) != 6 {
		t.Fatalf("len(EngineCapabilities()) = %d, want 6", len(caps))
	}
	claudeAllowed := aivis.ClaudeAllowedCountries()
	if len(claudeAllowed) != 36 {
		t.Fatalf("len(ClaudeAllowedCountries()) = %d, want 36", len(claudeAllowed))
	}
	allMarkets := projects.AllMarkets()
	allowedSet := make(map[string]bool, len(claudeAllowed))
	for _, cc := range claudeAllowed {
		allowedSet[cc] = true
	}
	wantClaudeUnsupported := 0
	for _, m := range allMarkets {
		if !allowedSet[m.Country] {
			wantClaudeUnsupported++
		}
	}
	capByEngine := make(map[aivis.Engine]aivis.EngineCapability, len(caps))
	for _, c := range caps {
		capByEngine[c.Engine] = c
	}
	if got := len(capByEngine[aivis.EngineChatGPT].UnsupportedLocationCodes); got != 20 {
		t.Fatalf("chatgpt unsupported locations = %d, want 20", got)
	}
	if got := len(capByEngine[aivis.EngineClaude].UnsupportedLocationCodes); got != wantClaudeUnsupported || got != 177 {
		t.Fatalf("claude unsupported locations = %d, want %d (177)", got, wantClaudeUnsupported)
	}
	for _, eng := range []aivis.Engine{
		aivis.EngineGemini,
		aivis.EngineGoogleAIOverview,
		aivis.EngineGoogleAIMode,
		aivis.EnginePerplexity,
	} {
		if got := len(capByEngine[eng].UnsupportedLocationCodes); got != 0 {
			t.Fatalf("%s unsupported locations = %d, want 0", eng, got)
		}
	}

	// 2. Missing project -> 404.
	if _, err := svc.GetTracker(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetTracker(missing project) = %v, want ErrNotFound", err)
	}

	// 3. Project with NO domain: rejects BRAND_REQUIRED when tracker specifies no target_brand_domain.
	noDomainProj := h.createProject(t, projects.CreateProjectInput{Name: "No Domain Co"})
	if _, err := svc.SaveTracker(ctx, noDomainProj.ID, aivis.SaveTrackerInput{}); err == nil {
		t.Fatal("expected BRAND_REQUIRED error")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeBrandRequired, http.StatusBadRequest)
	}

	// 4. TRACKER_REQUIRED on EstimateCost, RunCheck, SetSchedule before saving tracker.
	usProj := h.createProject(t, projects.CreateProjectInput{
		Name:      "Acme Cloud",
		BrandName: strPtr("Acme"),
		Domain:    strPtr("acme.io"),
	})
	if _, err := svc.EstimateCost(ctx, usProj.ID, aivis.EstimateCostInput{}); err == nil {
		t.Fatal("expected TRACKER_REQUIRED on EstimateCost")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeTrackerRequired, http.StatusBadRequest)
	}
	if _, err := svc.RunCheck(ctx, usProj.ID, aivis.RunCheckInput{MaxCostUSD: 1.0}); err == nil {
		t.Fatal("expected TRACKER_REQUIRED on RunCheck")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeTrackerRequired, http.StatusBadRequest)
	}
	if _, err := svc.SetSchedule(ctx, usProj.ID, aivis.SetScheduleInput{Enabled: true}); err == nil {
		t.Fatal("expected TRACKER_REQUIRED on SetSchedule")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeTrackerRequired, http.StatusBadRequest)
	}

	// 5. Rejects UNSUPPORTED_MARKET when Claude is selected with a non-36 country (Nigeria 2566)
	//    or ChatGPT with one of its 20 unsupported locations (Hong Kong 2344) or invalid language.
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Engines:      []aivis.Engine{aivis.EngineClaude},
		LocationCode: intPtr(2566),
		LanguageCode: strPtr("en"),
	}); err == nil {
		t.Fatal("expected UNSUPPORTED_MARKET for claude in NG (2566)")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeUnsupportedMarket, http.StatusBadRequest)
	}
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Engines:      []aivis.Engine{aivis.EngineChatGPT},
		LocationCode: intPtr(2344),
		LanguageCode: strPtr("en"),
	}); err == nil {
		t.Fatal("expected UNSUPPORTED_MARKET for chatgpt in HK (2344)")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeUnsupportedMarket, http.StatusBadRequest)
	}
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Engines:      []aivis.Engine{aivis.EngineChatGPT},
		LocationCode: intPtr(2840),
		LanguageCode: strPtr("zz-INVALID"),
	}); err == nil {
		t.Fatal("expected UNSUPPORTED_MARKET for invalid language")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeUnsupportedMarket, http.StatusBadRequest)
	}

	// 6. Auto-fallback to US / 2840 / en when creating default tracker if project market is
	//    unsupported by default engines and caller omitted explicit market params.
	hkProj := h.createProject(t, projects.CreateProjectInput{
		Name:            "HK SaaS",
		Domain:          strPtr("hksaas.io"),
		DefaultCountry:  strPtr("HK"),
		LocationCode:    intPtr(2344),
		DefaultLanguage: strPtr("en"),
	})
	savedHK, err := svc.SaveTracker(ctx, hkProj.ID, aivis.SaveTrackerInput{
		Prompts: []aivis.PromptPatchItem{
			{Text: "best cloud analytics platform"},
		},
	})
	if err != nil {
		t.Fatalf("SaveTracker default fallback failed: %v", err)
	}
	if !savedHK.State.Configured || savedHK.State.Tracker == nil {
		t.Fatalf("expected configured tracker")
	}
	tr := savedHK.State.Tracker
	if tr.CountryCode != "US" || tr.LocationCode != 2840 || tr.LanguageCode != "en" {
		t.Fatalf("auto-fallback market = %s/%d/%s, want US/2840/en", tr.CountryCode, tr.LocationCode, tr.LanguageCode)
	}
	if !slices.Equal(tr.ActiveEngines, []aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini}) {
		t.Fatalf("default active_engines = %v, want [chatgpt gemini]", tr.ActiveEngines)
	}
	if !tr.Enabled || tr.ScheduleInterval != aivis.ScheduleIntervalWeekly {
		t.Fatalf("default enabled=%v interval=%q, want true/weekly", tr.Enabled, tr.ScheduleInterval)
	}
	// next_check_at must be >= 7 full days ahead in the 04:00-10:00 UTC window.
	if tr.NextCheckAt == nil {
		t.Fatal("expected initial next_check_at to be populated")
	}
	if tr.NextCheckAt.Sub(h.clock.Now().UTC()) < 7*24*time.Hour {
		t.Fatalf("next_check_at %s is less than 7 full days after %s", tr.NextCheckAt, h.clock.Now().UTC())
	}
	if hr := tr.NextCheckAt.UTC().Hour(); hr < 4 || hr >= 10 {
		t.Fatalf("next_check_at UTC hour = %d, want in [4, 10)", hr)
	}

	// 7. Enforce MaxBrandAliases = 20, MaxActiveTopics = 30, MaxActivePrompts = 300, and unknown engine.
	tooManyAliases := make([]string, aivis.MaxBrandAliases+1)
	for i := range tooManyAliases {
		tooManyAliases[i] = fmt.Sprintf("Alias-%d", i+1)
	}
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		BrandAliases: &tooManyAliases,
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for 21 brand aliases, got %v", err)
	}

	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.Engine("not_an_engine")},
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for unknown engine, got %v", err)
	}
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{},
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for explicit empty engines slice, got %v", err)
	}

	tooManyTopics := make([]aivis.PromptPatchItem, aivis.MaxActiveTopics+1)
	for i := range tooManyTopics {
		topic := fmt.Sprintf("Topic %02d", i+1)
		tooManyTopics[i] = aivis.PromptPatchItem{
			Text:  fmt.Sprintf("best b2b saas tool for topic %02d", i+1),
			Topic: &topic,
		}
	}
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Prompts: tooManyTopics,
	}); err == nil {
		t.Fatal("expected TOPIC_LIMIT error for 31 topics")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeTopicLimit, http.StatusBadRequest)
	}

	tooManyPrompts := make([]aivis.PromptPatchItem, aivis.MaxActivePrompts+1)
	for i := range tooManyPrompts {
		tooManyPrompts[i] = aivis.PromptPatchItem{
			Text: fmt.Sprintf("enterprise prompt number %03d", i+1),
		}
	}
	if _, err := svc.SaveTracker(ctx, usProj.ID, aivis.SaveTrackerInput{
		Prompts: tooManyPrompts,
	}); err == nil {
		t.Fatal("expected PROMPT_LIMIT error for 301 prompts")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodePromptLimit, http.StatusBadRequest)
	}

	// Verify tracker was NOT half-created on rejected saves.
	st, err := svc.GetTracker(ctx, usProj.ID)
	if err != nil {
		t.Fatalf("GetTracker after failed saves: %v", err)
	}
	if st.Configured || st.Tracker != nil {
		t.Fatalf("expected tracker to remain unconfigured after rejected saves")
	}

	// Project without domain succeeds when tracker specifies target_brand_domain.
	if res, err := svc.SaveTracker(ctx, noDomainProj.ID, aivis.SaveTrackerInput{
		TargetBrandName:   strPtr("NoDomain"),
		TargetBrandDomain: strPtr("https://www.nodomain.io/about"),
	}); err != nil {
		t.Fatalf("SaveTracker with explicit target_brand_domain failed: %v", err)
	} else if res.State.Tracker.TargetBrandDomain == nil || *res.State.Tracker.TargetBrandDomain != "nodomain.io" {
		t.Fatalf("normalized target_brand_domain = %v, want nodomain.io", res.State.Tracker.TargetBrandDomain)
	}

	if dfs.calls.Load() != 0 {
		t.Fatalf("unexpected external DataForSEO calls: %d", dfs.calls.Load())
	}
}

// --- Test Group 2: Immutable Prompt Versioning, Restore & Brand Snapshot (SQLite + PostgreSQL) ---

func TestConfigService_ImmutablePromptVersioningRestoreAndBrandSnapshot(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		svc := newConfigServiceForHarness(h, &fakeDataForSEOAIClient{configured: true}, nil, &fakeBudgetChecker{})

		proj := h.createProject(t, projects.CreateProjectInput{
			Name:      "Acme Cloud",
			BrandName: strPtr("Acme"),
			Domain:    strPtr("acme.io"),
		})

		// Create tracker with initial prompt P1 and POther.
		save1, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineChatGPT},
			Prompts: []aivis.PromptPatchItem{
				{Text: "best b2b workflow orchestration platform", Topic: strPtr("Workflow")},
				{Text: "top enterprise observability suite", Topic: strPtr("Observability")},
			},
		})
		if err != nil {
			t.Fatalf("initial SaveTracker: %v", err)
		}
		if save1.Created != 2 {
			t.Fatalf("Created = %d, want 2", save1.Created)
		}
		trackerID := save1.State.Tracker.ID

		var p1, pOther aivis.PromptView
		for _, p := range save1.State.Prompts {
			if p.Text == "best b2b workflow orchestration platform" {
				p1 = p
			} else {
				pOther = p
			}
		}
		if p1.ID == uuid.Nil || pOther.ID == uuid.Nil {
			t.Fatalf("failed to find created prompts: %+v", save1.State.Prompts)
		}

		// Record a completed historical run R1 in the previous 7d window (now - 10d) linked to P1.
		tPrev := h.clock.Now().UTC().Add(-10 * 24 * time.Hour)
		obs1ID := uuid.New()
		run1, err := h.aivisRepo.CreateRunWithObservations(ctx, aivis.Run{
			ID:                 uuid.New(),
			ProjectID:          proj.ID,
			TrackerID:          trackerID,
			Trigger:            aivis.RunTriggerScheduled,
			Status:             aivis.RunStatusCompleted,
			CountryCode:        "US",
			LocationCode:       2840,
			LanguageCode:       "en",
			EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
			EvaluatorMode:      "local",
			LateReadDeadlineAt: tPrev.Add(aivis.LateReadWindow),
			CreatedAt:          tPrev,
			CompletedAt:        &tPrev,
		}, []aivis.Observation{
			{
				ID:               obs1ID,
				ProjectID:        proj.ID,
				PromptID:         p1.ID,
				Engine:           aivis.EngineChatGPT,
				Branded:          false,
				CollectionStatus: aivis.CollectionStatusPending,
				CreatedAt:        tPrev,
				UpdatedAt:        tPrev,
			},
		})
		if err != nil {
			t.Fatalf("CreateRunWithObservations R1: %v", err)
		}
		ans1 := "Acme leads enterprise workflow orchestration."
		if err := h.aivisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
			ProjectID:         proj.ID,
			ObservationID:     obs1ID,
			CollectionStatus:  aivis.CollectionStatusCompleted,
			OutcomeStatus:     aivis.OutcomeStatusAnswered,
			RawAnswerMarkdown: &ans1,
			CleanedAnswerText: &ans1,
			CollectedAt:       tPrev,
			Matches: []aivis.Match{
				{
					ID:                 uuid.New(),
					ProjectID:          proj.ID,
					ObservationID:      obs1ID,
					BrandName:          "Acme",
					BrandDomain:        "acme.io",
					IsTargetBrand:      true,
					Mentioned:          true,
					Cited:              false,
					MatchSource:        aivis.MatchSourceProse,
					FirstMentionOffset: intPtr(0),
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: 4}},
				},
			},
		}); err != nil {
			t.Fatalf("PersistObservationEvidence R1: %v", err)
		}
		if _, err := h.aivisRepo.RecomputeRunCounts(ctx, run1.ID, "local", false, true, tPrev); err != nil {
			t.Fatalf("RecomputeRunCounts R1: %v", err)
		}

		// Duplicate text edit conflict -> 409 DUPLICATE_PROMPT.
		if _, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Prompts: []aivis.PromptPatchItem{
				{ID: &p1.ID, Text: pOther.Text, Topic: strPtr("Workflow")},
			},
		}); err == nil {
			t.Fatal("expected DUPLICATE_PROMPT conflict")
		} else {
			assertAiVisErrorCode(t, err, domain.ErrConflict, aivis.CodeDuplicatePrompt, http.StatusConflict)
		}

		// Edit P1's text -> P1 archived, P2 inserted with ReplacesPromptID == &P1.ID.
		saveEdit, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Prompts: []aivis.PromptPatchItem{
				{ID: &p1.ID, Text: "leading enterprise workflow automation tools", Topic: strPtr("Workflow")},
			},
		})
		if err != nil {
			t.Fatalf("SaveTracker edit P1: %v", err)
		}
		if saveEdit.Updated != 1 {
			t.Fatalf("Updated = %d, want 1", saveEdit.Updated)
		}

		allPrompts, err := h.aivisRepo.ListPrompts(ctx, trackerID, true)
		if err != nil {
			t.Fatalf("ListPrompts: %v", err)
		}
		var gotP1, gotP2 *aivis.Prompt
		for i := range allPrompts {
			p := &allPrompts[i]
			switch p.Text {
			case p1.Text:
				gotP1 = p
			case "leading enterprise workflow automation tools":
				gotP2 = p
			}
		}
		if gotP1 == nil || gotP1.ArchivedAt == nil {
			t.Fatalf("expected P1 to be archived, got %+v", gotP1)
		}
		if gotP2 == nil || gotP2.ArchivedAt != nil || gotP2.ReplacesPromptID == nil || *gotP2.ReplacesPromptID != p1.ID {
			t.Fatalf("expected P2 active with ReplacesPromptID=%s, got %+v", p1.ID, gotP2)
		}

		// Historical observation remains linked to P1 with original exact text.
		detail, err := h.aivisRepo.GetObservationDetail(ctx, proj.ID, obs1ID)
		if err != nil {
			t.Fatalf("GetObservationDetail: %v", err)
		}
		if detail.Observation.PromptID != p1.ID || detail.PromptText != p1.Text {
			t.Fatalf("historical observation drifted: promptID=%s text=%q", detail.Observation.PromptID, detail.PromptText)
		}

		// Re-add P1's archived text -> P1 restored (ArchivedAt == nil, same ID) without creating duplicate.
		saveRestore, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Prompts: []aivis.PromptPatchItem{
				{Text: p1.Text, Topic: strPtr("Workflow")},
			},
		})
		if err != nil {
			t.Fatalf("SaveTracker restore P1: %v", err)
		}
		if saveRestore.Restored != 1 || saveRestore.Created != 0 {
			t.Fatalf("restore counts = (created=%d, restored=%d), want (0, 1)", saveRestore.Created, saveRestore.Restored)
		}
		restoredP1, err := h.aivisRepo.GetPrompt(ctx, proj.ID, p1.ID)
		if err != nil {
			t.Fatalf("GetPrompt P1 after restore: %v", err)
		}
		if restoredP1.ArchivedAt != nil {
			t.Fatalf("expected restored P1 ArchivedAt == nil, got %v", restoredP1.ArchivedAt)
		}
		afterRestorePrompts, err := h.aivisRepo.ListPrompts(ctx, trackerID, true)
		if err != nil {
			t.Fatalf("ListPrompts after restore: %v", err)
		}
		if len(afterRestorePrompts) != 3 {
			t.Fatalf("prompt row count after restore = %d, want 3 (no duplicate created)", len(afterRestorePrompts))
		}

		// In-place metadata update (topic + paused) with unchanged text updates the row in place without archiving.
		if _, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Prompts: []aivis.PromptPatchItem{
				{ID: &p1.ID, Text: p1.Text, Topic: strPtr("Core Workflow"), Paused: boolPtr(true)},
			},
		}); err != nil {
			t.Fatalf("in-place metadata edit P1: %v", err)
		}
		metaP1, err := h.aivisRepo.GetPrompt(ctx, proj.ID, p1.ID)
		if err != nil {
			t.Fatalf("GetPrompt P1 after metadata edit: %v", err)
		}
		if metaP1.ArchivedAt != nil || metaP1.Topic != "Core Workflow" || !metaP1.Paused {
			t.Fatalf("expected in-place update preserving P1 ID, got %+v", metaP1)
		}

		// Rename project brand & domain after R1 completed, record R2 in current 7d window ->
		// historical ai_matches keep original brand_name/brand_domain and ComputeTrend sees scope_changed.
		if _, err := h.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			BrandName: projects.OptionalStringValue("Acme Global"),
			Domain:    projects.OptionalStringValue("acmeglobal.com"),
		}); err != nil {
			t.Fatalf("rename project brand/domain: %v", err)
		}

		tCur := h.clock.Now().UTC().Add(-2 * 24 * time.Hour)
		obs2ID := uuid.New()
		run2, err := h.aivisRepo.CreateRunWithObservations(ctx, aivis.Run{
			ID:                 uuid.New(),
			ProjectID:          proj.ID,
			TrackerID:          trackerID,
			Trigger:            aivis.RunTriggerScheduled,
			Status:             aivis.RunStatusCompleted,
			CountryCode:        "US",
			LocationCode:       2840,
			LanguageCode:       "en",
			EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
			EvaluatorMode:      "local",
			LateReadDeadlineAt: tCur.Add(aivis.LateReadWindow),
			CreatedAt:          tCur,
			CompletedAt:        &tCur,
		}, []aivis.Observation{
			{
				ID:               obs2ID,
				ProjectID:        proj.ID,
				PromptID:         p1.ID,
				Engine:           aivis.EngineChatGPT,
				Branded:          false,
				CollectionStatus: aivis.CollectionStatusPending,
				CreatedAt:        tCur,
				UpdatedAt:        tCur,
			},
		})
		if err != nil {
			t.Fatalf("CreateRunWithObservations R2: %v", err)
		}
		ans2 := "Acme Global leads enterprise workflow orchestration."
		if err := h.aivisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
			ProjectID:         proj.ID,
			ObservationID:     obs2ID,
			CollectionStatus:  aivis.CollectionStatusCompleted,
			OutcomeStatus:     aivis.OutcomeStatusAnswered,
			RawAnswerMarkdown: &ans2,
			CleanedAnswerText: &ans2,
			CollectedAt:       tCur,
			Matches: []aivis.Match{
				{
					ID:                 uuid.New(),
					ProjectID:          proj.ID,
					ObservationID:      obs2ID,
					BrandName:          "Acme Global",
					BrandDomain:        "acmeglobal.com",
					IsTargetBrand:      true,
					Mentioned:          true,
					Cited:              false,
					MatchSource:        aivis.MatchSourceProse,
					FirstMentionOffset: intPtr(0),
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: 11}},
				},
			},
		}); err != nil {
			t.Fatalf("PersistObservationEvidence R2: %v", err)
		}
		if _, err := h.aivisRepo.RecomputeRunCounts(ctx, run2.ID, "local", false, true, tCur); err != nil {
			t.Fatalf("RecomputeRunCounts R2: %v", err)
		}

		// Verify R1 historical matches untouched.
		r1Matches, err := h.aivisRepo.ListObservationMatches(ctx, []uuid.UUID{obs1ID})
		if err != nil {
			t.Fatalf("ListObservationMatches: %v", err)
		}
		if len(r1Matches[obs1ID]) != 1 || r1Matches[obs1ID][0].BrandName != "Acme" || r1Matches[obs1ID][0].BrandDomain != "acme.io" {
			t.Fatalf("historical R1 match mutated: %+v", r1Matches[obs1ID])
		}

		// Verify ComputeTrend detects scope_changed and suppresses deltas.
		runs, rows, err := h.aivisRepo.ListTrendObservations(ctx, proj.ID, h.clock.Now().UTC().Add(-15*24*time.Hour), aivis.MaxTrendRuns, "neutral")
		if err != nil {
			t.Fatalf("ListTrendObservations: %v", err)
		}
		trend := aivis.ComputeTrend(h.clock.Now().UTC(), 7, "neutral", runs, rows)
		if trend.Comparison != aivis.ComparisonScopeChanged {
			t.Fatalf("trend.Comparison = %q, want %q", trend.Comparison, aivis.ComparisonScopeChanged)
		}
		if trend.Mentions.Change != nil || trend.Citations.Change != nil {
			t.Fatalf("expected suppressed deltas on scope_changed, got mentions=%v citations=%v", trend.Mentions.Change, trend.Citations.Change)
		}
	})
}

// --- Test Group 3: GeneratePrompts and CSV Import/Export ---

func TestConfigService_GeneratePromptsAndCSVImportExport(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := openSQLiteHarness(t)
	llm := &fakeRelevanceLLMClient{
		configured: true,
		result: aivis.GeneratedTopic{
			Name: "Workflow Automation",
			Prompts: []string{
				"best enterprise workflow automation tools",
				"BEST ENTERPRISE WORKFLOW AUTOMATION TOOLS", // duplicate via normalization
				"excluded buyer prompt",                     // excluded via excludePrompts
				"how to automate b2b approval pipelines",
				"top workflow orchestration platforms for saas",
				"compare workflow engines for mid-market teams",
				"secure workflow automation with audit logs",
				"extra sixth prompt should be capped",
			},
		},
		costUSD: 0.0085,
	}
	budget := &fakeBudgetChecker{}
	svc := newConfigServiceForHarness(h, &fakeDataForSEOAIClient{configured: true}, llm, budget)

	// 1. BRAND_REQUIRED when project has no domain.
	noDomProj := h.createProject(t, projects.CreateProjectInput{Name: "NoDom"})
	if _, err := svc.GeneratePrompts(ctx, noDomProj.ID, aivis.GeneratePromptsInput{
		LocationCode: 2840,
		LanguageCode: "en",
	}); err == nil {
		t.Fatal("expected BRAND_REQUIRED on GeneratePrompts")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeBrandRequired, http.StatusBadRequest)
	}

	// 2. Setup project with long section (> 3500 runes) + competitor.
	proj := h.createProject(t, projects.CreateProjectInput{
		Name:      "Acme Cloud",
		BrandName: strPtr("Acme"),
		Domain:    strPtr("acme.io"),
	})
	longOverview := strings.Repeat("a", 3900) // valid in projctx (<=4000), must be truncated to <=3500 in LLM prompt
	if _, _, err := h.ctxSvc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
		Domain:           "acme.io",
		BusinessOverview: &longOverview,
		Competitors:      []projctx.CompetitorInput{{Domain: "rival.io", Name: strPtr("Rival")}},
	}, projctx.AuthorUser); err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}

	// 3. PROVIDER_NOT_CONFIGURED (412) when LLM unconfigured.
	llm.configured = false
	if _, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		LocationCode: 2840,
		LanguageCode: "en",
	}); err == nil {
		t.Fatal("expected PROVIDER_NOT_CONFIGURED on GeneratePrompts")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrExternalNotConfigured, aivis.CodeProviderNotConfigured, http.StatusPreconditionFailed)
	}
	llm.configured = true

	// 4. BudgetChecker rejection -> 402 COST_LIMIT_EXCEEDED and zero LLM call.
	budget.err = &external.BudgetExceededError{Scope: "daily", Operation: "aivis.preflight", EstimatedUSD: 0.05, LimitUSD: 0.01}
	if _, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		LocationCode: 2840,
		LanguageCode: "en",
		MaxCostUSD:   f64Ptr(0.2),
	}); err == nil {
		t.Fatal("expected COST_LIMIT_EXCEEDED when budget rejects")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, http.StatusPaymentRequired)
	}
	if llm.calls != 0 {
		t.Fatalf("expected 0 LLM calls when budget rejected, got %d", llm.calls)
	}
	budget.err = nil

	// 5. Happy path: passes section truncated to <= 3500 runes + excludePrompts, returns <= 5 deduplicated prompts, saves nothing.
	genRes, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		Topic:          "Workflow Automation",
		ExcludePrompts: []string{"excluded buyer prompt"},
		LocationCode:   2840,
		LanguageCode:   "en",
	})
	if err != nil {
		t.Fatalf("GeneratePrompts happy path failed: %v", err)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls = %d, want 1", llm.calls)
	}
	if llm.lastMaxTokens != 2000 {
		t.Fatalf("LLM maxTokens = %d, want 2000", llm.lastMaxTokens)
	}
	if strings.Contains(llm.lastUserPrompt, strings.Repeat("a", 3501)) {
		t.Fatal("section content was not truncated to <= 3500 runes in LLM prompt")
	}
	if !strings.Contains(llm.lastUserPrompt, strings.Repeat("a", 3500)) {
		t.Fatal("expected 3500-rune truncated section content in LLM prompt")
	}
	if !strings.Contains(llm.lastUserPrompt, "excluded buyer prompt") {
		t.Fatal("expected excludePrompts to be included in LLM prompt")
	}
	if len(genRes.Prompts) != 5 {
		t.Fatalf("len(genRes.Prompts) = %d, want 5 (%v)", len(genRes.Prompts), genRes.Prompts)
	}
	for _, p := range genRes.Prompts {
		if strings.EqualFold(p, "excluded buyer prompt") {
			t.Fatalf("excluded prompt leaked into result: %q", p)
		}
	}
	// Also verify EstimateOnly makes 0 LLM calls and returns a positive estimate.
	estGen, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		Topic:        "Workflow Automation",
		LocationCode: 2840,
		LanguageCode: "en",
		EstimateOnly: true,
	})
	if err != nil {
		t.Fatalf("GeneratePrompts estimate_only: %v", err)
	}
	if estGen.EstimatedCostUSD <= 0 || len(estGen.Prompts) != 0 || llm.calls != 1 {
		t.Fatalf("EstimateOnly unexpected result: %+v calls=%d", estGen, llm.calls)
	}

	// Verify GeneratePrompts saved nothing.
	stAfterGen, err := svc.GetTracker(ctx, proj.ID)
	if err != nil {
		t.Fatalf("GetTracker after GeneratePrompts: %v", err)
	}
	if stAfterGen.Configured {
		t.Fatal("GeneratePrompts must not save tracker or prompts")
	}

	// 6. MaxActiveTopics enforcement on GeneratePrompts (30 topics rejects new topic, allows existing via NormalizeSuggestion).
	thirtyTopics := make([]aivis.PromptPatchItem, aivis.MaxActiveTopics)
	for i := range thirtyTopics {
		topic := fmt.Sprintf("Existing Topic %02d", i+1)
		thirtyTopics[i] = aivis.PromptPatchItem{
			Text:  fmt.Sprintf("prompt for existing topic %02d", i+1),
			Topic: &topic,
		}
	}
	if _, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{Prompts: thirtyTopics}); err != nil {
		t.Fatalf("seed 30 topics: %v", err)
	}
	if _, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		Topic:        "Brand New 31st Topic",
		LocationCode: 2840,
		LanguageCode: "en",
	}); err == nil {
		t.Fatal("expected TOPIC_LIMIT on 31st topic in GeneratePrompts")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeTopicLimit, http.StatusBadRequest)
	}
	// Matching existing topic via NormalizeSuggestion (extra spaces + lowercase) succeeds!
	if _, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		Topic:        "  existing   topic 01 ",
		LocationCode: 2840,
		LanguageCode: "en",
	}); err != nil {
		t.Fatalf("GeneratePrompts for existing normalized topic failed: %v", err)
	}

	// 7. CSV Import & Export tests on a fresh project.
	csvProj := h.createProject(t, projects.CreateProjectInput{
		Name:      "CSV Corp",
		BrandName: strPtr("Acme"),
		Domain:    strPtr("acme.io"),
	})

	// Reject > 1 MiB CSV.
	oversized := append([]byte("prompt\n"), bytes.Repeat([]byte("x"), 1<<20)...)
	if _, err := svc.ImportPromptsCSV(ctx, csvProj.ID, oversized); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for >1MiB CSV, got %v", err)
	}

	// Reject malformed paused value atomically (zero prompts written).
	badCSV := []byte("prompt,topic,paused\nvalid prompt,General,false\nbad row,General,notabool\n")
	if _, err := svc.ImportPromptsCSV(ctx, csvProj.ID, badCSV); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid paused CSV, got %v", err)
	}
	if st, err := svc.GetTracker(ctx, csvProj.ID); err != nil || st.Configured {
		t.Fatalf("expected atomic rollback on invalid CSV, got configured=%v err=%v", st.Configured, err)
	}

	// Reject > 300 prompts atomically.
	var bigCSV strings.Builder
	bigCSV.WriteString("prompt,topic\n")
	for i := 0; i < aivis.MaxActivePrompts+1; i++ {
		fmt.Fprintf(&bigCSV, "prompt %03d,General\n", i+1)
	}
	if _, err := svc.ImportPromptsCSV(ctx, csvProj.ID, []byte(bigCSV.String())); err == nil {
		t.Fatal("expected PROMPT_LIMIT for 301-row CSV")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodePromptLimit, http.StatusBadRequest)
	}

	// Import with UTF-8 BOM, "text" header, optional topic/paused (true|false|1|0), and formula payloads.
	bomCSV := append([]byte{0xEF, 0xBB, 0xBF}, []byte(strings.Join([]string{
		"text,topic,paused",
		"\"=SUM(A1:A2) enterprise crm\",CRM,0",
		"\"  +cmd best Acme alternatives\",Comparison,1",
		"\"-leading dash topic prompt\",@RiskTopic,true",
		"\"best b2b data pipelines\",Data,false",
		"\"best b2b data pipelines\",Data,false", // duplicate in CSV -> skipped
	}, "\n"))...)
	imp1, err := svc.ImportPromptsCSV(ctx, csvProj.ID, bomCSV)
	if err != nil {
		t.Fatalf("ImportPromptsCSV BOM+text failed: %v", err)
	}
	if imp1.Created != 4 || imp1.Restored != 0 || imp1.Skipped != 1 {
		t.Fatalf("imp1 = {created:%d restored:%d skipped:%d}, want {4 0 1}", imp1.Created, imp1.Restored, imp1.Skipped)
	}

	// Archive one prompt, then re-import via CSV to verify restored + skipped counts.
	var pipelinePromptID uuid.UUID
	for _, p := range imp1.State.Prompts {
		if p.Text == "best b2b data pipelines" {
			pipelinePromptID = p.ID
		}
	}
	if _, err := svc.SaveTracker(ctx, csvProj.ID, aivis.SaveTrackerInput{
		ArchivePromptIDs: []uuid.UUID{pipelinePromptID},
	}); err != nil {
		t.Fatalf("archive prompt: %v", err)
	}
	imp2, err := svc.ImportPromptsCSV(ctx, csvProj.ID, []byte("prompt,topic,paused\nbest b2b data pipelines,Data,false\n\"=SUM(A1:A2) enterprise crm\",CRM,0\n"))
	if err != nil {
		t.Fatalf("ImportPromptsCSV restore failed: %v", err)
	}
	if imp2.Created != 0 || imp2.Restored != 1 || imp2.Skipped != 1 {
		t.Fatalf("imp2 = {created:%d restored:%d skipped:%d}, want {0 1 1}", imp2.Created, imp2.Restored, imp2.Skipped)
	}

	// Seed one answered observation for pipelinePromptID so has_results=true is verified in ExportPromptsCSV.
	now := h.clock.Now().UTC()
	obsID := uuid.New()
	if _, err := h.aivisRepo.CreateRunWithObservations(ctx, aivis.Run{
		ID:                 uuid.New(),
		ProjectID:          csvProj.ID,
		TrackerID:          imp1.State.Tracker.ID,
		Trigger:            aivis.RunTriggerManual,
		Status:             aivis.RunStatusCompleted,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
		EvaluatorMode:      "local",
		LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
		CreatedAt:          now,
		CompletedAt:        &now,
	}, []aivis.Observation{
		{
			ID:               obsID,
			ProjectID:        csvProj.ID,
			PromptID:         pipelinePromptID,
			Engine:           aivis.EngineChatGPT,
			Branded:          false,
			CollectionStatus: aivis.CollectionStatusPending,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
	}); err != nil {
		t.Fatalf("seed run for export has_results: %v", err)
	}
	ans := "Pipeline tools overview."
	if err := h.aivisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:         csvProj.ID,
		ObservationID:     obsID,
		CollectionStatus:  aivis.CollectionStatusCompleted,
		OutcomeStatus:     aivis.OutcomeStatusAnswered,
		RawAnswerMarkdown: &ans,
		CleanedAnswerText: &ans,
		CollectedAt:       now,
	}); err != nil {
		t.Fatalf("PersistObservationEvidence export: %v", err)
	}

	// Also insert a prompt with leading whitespace before '+' directly via repo to verify
	// ExportPromptsCSV neutralizes formula prefixes even after leading spaces.
	if _, err := h.aivisRepo.ApplyPromptMutations(ctx, csvProj.ID, imp1.State.Tracker.ID, []aivis.PromptMutationOp{
		{Text: "  +spaced formula payload", Topic: "Security", Paused: false},
	}, nil, now); err != nil {
		t.Fatalf("seed spaced formula prompt: %v", err)
	}

	// Export CSV and verify exact headers, formula neutralization, branded & has_results.
	exported, err := svc.ExportPromptsCSV(ctx, csvProj.ID, false)
	if err != nil {
		t.Fatalf("ExportPromptsCSV: %v", err)
	}
	records, err := csv.NewReader(bytes.NewReader(exported)).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(records) != 6 {
		t.Fatalf("exported CSV rows = %d, want 6 (1 header + 5 prompts)", len(records))
	}
	wantHeader := []string{"prompt", "topic", "paused", "branded", "has_results"}
	if !slices.Equal(records[0], wantHeader) {
		t.Fatalf("CSV header = %v, want %v", records[0], wantHeader)
	}
	byPrompt := make(map[string][]string, 5)
	for _, rec := range records[1:] {
		byPrompt[rec[0]] = rec
	}
	if rec, ok := byPrompt["'=SUM(A1:A2) enterprise crm"]; !ok || rec[2] != "false" || rec[3] != "false" || rec[4] != "false" {
		t.Fatalf("missing or wrong neutralized '=' row: %v (all=%v)", rec, records)
	}
	if rec, ok := byPrompt["'+cmd best Acme alternatives"]; !ok || rec[2] != "true" || rec[3] != "true" || rec[4] != "false" {
		t.Fatalf("missing or wrong neutralized '+' branded row: %v", rec)
	}
	if rec, ok := byPrompt["'  +spaced formula payload"]; !ok || rec[1] != "Security" || rec[2] != "false" {
		t.Fatalf("missing or wrong neutralized leading-space '+' row: %v", rec)
	}
	if rec, ok := byPrompt["'-leading dash topic prompt"]; !ok || rec[1] != "'@RiskTopic" || rec[2] != "true" {
		t.Fatalf("missing or wrong neutralized '-' / '@' row: %v", rec)
	}
	if rec, ok := byPrompt["best b2b data pipelines"]; !ok || rec[4] != "true" {
		t.Fatalf("expected has_results=true for data pipelines row: %v", rec)
	}

	// Direct check on exported NeutralizeCSVCell helper.
	if got := aivis.NeutralizeCSVCell(" \t@HYPERLINK()"); got != "' \t@HYPERLINK()" {
		t.Fatalf("NeutralizeCSVCell = %q", got)
	}
	if got := aivis.NeutralizeCSVCell("safe text"); got != "safe text" {
		t.Fatalf("NeutralizeCSVCell(safe) = %q", got)
	}
}

// --- Test Group 4: EstimateCost, SetSchedule, RunCheck & ReconcileActiveRun (SQLite + PostgreSQL) ---

func TestConfigService_EstimateCostScheduleAndRunCheck(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		dfs := &fakeDataForSEOAIClient{configured: true}
		budget := &fakeBudgetChecker{}
		svc := newConfigServiceForHarness(h, dfs, nil, budget)

		proj := h.createProject(t, projects.CreateProjectInput{
			Name:      "Estimate Co",
			BrandName: strPtr("EstimateCo"),
			Domain:    strPtr("estimateco.io"),
		})

		// Save tracker with 2 active prompts (1 paused -> excluded by default) and 3 engines (chatgpt + claude + perplexity).
		saved, err := svc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
			Engines: []aivis.Engine{aivis.EngineChatGPT, aivis.EngineClaude, aivis.EnginePerplexity},
			Prompts: []aivis.PromptPatchItem{
				{Text: "best b2b financial planning software"},
				{Text: "top enterprise forecasting platforms"},
				{Text: "paused prompt should be skipped", Paused: boolPtr(true)},
			},
		})
		if err != nil {
			t.Fatalf("SaveTracker: %v", err)
		}

		// 1. EstimateCost: zero outbound calls, exact scheduled/live/credits/monthly projections.
		daily := aivis.ScheduleIntervalDaily
		estDaily, err := svc.EstimateCost(ctx, proj.ID, aivis.EstimateCostInput{ScheduleInterval: &daily})
		if err != nil {
			t.Fatalf("EstimateCost daily: %v", err)
		}
		// 2 active unpaused prompts * (chatgpt 0.0012/0.0040 + claude 0.18/0.18 + perplexity 0.04/0.04)
		// scheduled = 2 * 0.2212 = 0.4424; live = 2 * 0.2240 = 0.4480
		if estDaily.PromptCount != 2 || estDaily.EngineCount != 3 || estDaily.Observations != 6 {
			t.Fatalf("counts = %+v, want 2/3/6", estDaily)
		}
		if math.Abs(estDaily.ScheduledCostUSD-0.4424) > 1e-9 {
			t.Fatalf("ScheduledCostUSD = %v, want 0.4424", estDaily.ScheduledCostUSD)
		}
		if math.Abs(estDaily.RunNowCostUSD-0.4480) > 1e-9 {
			t.Fatalf("RunNowCostUSD = %v, want 0.4480", estDaily.RunNowCostUSD)
		}
		if estDaily.CostCredits != 442 || estDaily.RunNowCostCredits != 448 {
			t.Fatalf("credits = (%d, %d), want (442, 448)", estDaily.CostCredits, estDaily.RunNowCostCredits)
		}
		if estDaily.ChecksPerMonth != 30 || math.Abs(estDaily.MonthlyCostUSD-13.272) > 1e-9 {
			t.Fatalf("daily monthly = (%d, %v), want (30, 13.272)", estDaily.ChecksPerMonth, estDaily.MonthlyCostUSD)
		}
		if estDaily.Currency != "USD" {
			t.Fatalf("Currency = %q, want USD", estDaily.Currency)
		}

		weekly := aivis.ScheduleIntervalWeekly
		estWeekly, err := svc.EstimateCost(ctx, proj.ID, aivis.EstimateCostInput{ScheduleInterval: &weekly})
		if err != nil {
			t.Fatalf("EstimateCost weekly: %v", err)
		}
		if estWeekly.ChecksPerMonth != 4 || math.Abs(estWeekly.MonthlyCostUSD-1.7696) > 1e-9 {
			t.Fatalf("weekly monthly = (%d, %v), want (4, 1.7696)", estWeekly.ChecksPerMonth, estWeekly.MonthlyCostUSD)
		}

		monthly := aivis.ScheduleIntervalMonthly
		estMonthly, err := svc.EstimateCost(ctx, proj.ID, aivis.EstimateCostInput{ScheduleInterval: &monthly})
		if err != nil {
			t.Fatalf("EstimateCost monthly: %v", err)
		}
		if estMonthly.ChecksPerMonth != 1 || math.Abs(estMonthly.MonthlyCostUSD-0.4424) > 1e-9 {
			t.Fatalf("monthly = (%d, %v), want (1, 0.4424)", estMonthly.ChecksPerMonth, estMonthly.MonthlyCostUSD)
		}
		// Patch preview simulates additional prompt + single Track A engine without mutating DB.
		estPatch, err := svc.EstimateCost(ctx, proj.ID, aivis.EstimateCostInput{
			Patch: &aivis.TrackerPatch{
				Engines: []aivis.Engine{aivis.EngineChatGPT},
				Prompts: []aivis.PromptPatchItem{{Text: "hypothetical preview prompt"}},
			},
		})
		if err != nil {
			t.Fatalf("EstimateCost patch preview: %v", err)
		}
		if estPatch.PromptCount != 3 || estPatch.EngineCount != 1 || math.Abs(estPatch.RunNowCostUSD-0.012) > 1e-9 {
			t.Fatalf("unexpected patch estimate: %+v", estPatch)
		}
		if stCheck, err := svc.GetTracker(ctx, proj.ID); err != nil || len(stCheck.Prompts) != 3 {
			t.Fatalf("EstimateCost patch must not mutate DB prompts: len=%d err=%v", len(stCheck.Prompts), err)
		}
		if _, err := svc.EstimateCost(ctx, proj.ID, aivis.EstimateCostInput{
			Patch: &aivis.TrackerPatch{
				Engines: []aivis.Engine{},
			},
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for explicit empty patch engines slice, got %v", err)
		}
		if dfs.calls.Load() != 0 {
			t.Fatalf("EstimateCost must make 0 outbound calls, got %d", dfs.calls.Load())
		}

		// 2. SetSchedule with cron (weekly + scheduleTime) and budget rejection on first enable ->
		//    persists schedule and records last_skip_reason without failing SetSchedule!
		budget.err = &external.BudgetExceededError{Scope: "daily", Operation: "aivis.preflight", EstimatedUSD: 0.448, LimitUSD: 0.1}
		schedRes1, err := svc.SetSchedule(ctx, proj.ID, aivis.SetScheduleInput{
			Enabled:          true,
			ScheduleInterval: &weekly,
			ScheduleTime: &aivis.ScheduleTime{
				Hour:     6,
				Minute:   30,
				Weekday:  intPtr(2), // Tuesday
				TimeZone: "America/New_York",
			},
		})
		if err != nil {
			t.Fatalf("SetSchedule with budget refusal should still succeed: %v", err)
		}
		if schedRes1.BaselineRun != nil {
			t.Fatalf("expected nil BaselineRun when budget rejected, got %+v", schedRes1.BaselineRun)
		}
		if schedRes1.State.Tracker.ScheduleID == nil {
			t.Fatal("expected ScheduleID to be synced in schedules table")
		}
		if schedRes1.State.Tracker.NextCheckAt == nil {
			t.Fatal("expected NextCheckAt when enabled=true")
		}
		if schedRes1.State.Tracker.LastSkipReason == nil || *schedRes1.State.Tracker.LastSkipReason == "" {
			t.Fatal("expected last_skip_reason to be recorded when baseline run skipped by budget")
		}
		schedRow, err := h.jobsRepo.GetSchedule(ctx, *schedRes1.State.Tracker.ScheduleID)
		if err != nil {
			t.Fatalf("GetSchedule: %v", err)
		}
		if schedRow.ScheduleKind != jobs.ScheduleKindCron || schedRow.CronExpr == nil || *schedRow.CronExpr != "30 6 * * 2" {
			t.Fatalf("schedule row cron = (%s, %v), want (cron, 30 6 * * 2)", schedRow.ScheduleKind, schedRow.CronExpr)
		}
		if schedRow.MisfirePolicy != jobs.MisfirePolicyCoalesceOne || schedRow.Timezone != "America/New_York" || schedRow.JobType != aivis.JobTypeAIVisibility {
			t.Fatalf("unexpected schedule row metadata: %+v", schedRow)
		}

		// Disable schedule -> next_check_at = NULL.
		budget.err = nil
		schedDisabled, err := svc.SetSchedule(ctx, proj.ID, aivis.SetScheduleInput{
			Enabled:          false,
			ScheduleInterval: &monthly,
		})
		if err != nil {
			t.Fatalf("SetSchedule disable: %v", err)
		}
		if schedDisabled.State.Tracker.NextCheckAt != nil {
			t.Fatalf("expected next_check_at == nil when disabled, got %v", schedDisabled.State.Tracker.NextCheckAt)
		}
		schedRow2, err := h.jobsRepo.GetSchedule(ctx, *schedDisabled.State.Tracker.ScheduleID)
		if err != nil {
			t.Fatalf("GetSchedule after disable: %v", err)
		}
		if schedRow2.ScheduleKind != jobs.ScheduleKindInterval || schedRow2.IntervalSeconds == nil || *schedRow2.IntervalSeconds != 2592000 || schedRow2.Enabled {
			t.Fatalf("expected monthly interval 2592000 disabled, got %+v", schedRow2)
		}

		// Re-enable when no baseline run exists yet -> auto-starts baseline run!
		schedEnabled, err := svc.SetSchedule(ctx, proj.ID, aivis.SetScheduleInput{
			Enabled:          true,
			ScheduleInterval: &daily,
		})
		if err != nil {
			t.Fatalf("SetSchedule re-enable baseline: %v", err)
		}
		if schedEnabled.BaselineRun == nil || schedEnabled.BaselineRun.Trigger != aivis.RunTriggerBaseline {
			t.Fatalf("expected auto-started baseline run on first successful enable, got %+v", schedEnabled.BaselineRun)
		}
		schedRow3, err := h.jobsRepo.GetSchedule(ctx, *schedEnabled.State.Tracker.ScheduleID)
		if err != nil {
			t.Fatalf("GetSchedule daily: %v", err)
		}
		if schedRow3.ScheduleKind != jobs.ScheduleKindInterval || schedRow3.IntervalSeconds == nil || *schedRow3.IntervalSeconds != 86400 {
			t.Fatalf("expected daily interval 86400, got %+v", schedRow3)
		}

		// 3. Concurrent RunCheck while baseline run is active -> 409 RUN_IN_PROGRESS with active RunID!
		if _, err := svc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 5.0}); err == nil {
			t.Fatal("expected RUN_IN_PROGRESS while baseline run is active")
		} else {
			aiErr := assertAiVisErrorCode(t, err, domain.ErrConflict, aivis.CodeRunInProgress, http.StatusConflict)
			if aiErr.RunID == nil || *aiErr.RunID != schedEnabled.BaselineRun.ID {
				t.Fatalf("RUN_IN_PROGRESS RunID = %v, want %s", aiErr.RunID, schedEnabled.BaselineRun.ID)
			}
		}

		// 4. Cancel the baseline job via jobs.Engine.Cancel -> RunCheck reconciles it via ReconcileActiveRun!
		if schedEnabled.BaselineRun.JobID == nil {
			t.Fatal("expected baseline run to have linked JobID")
		}
		if _, err := h.jobsEng.Cancel(ctx, *schedEnabled.BaselineRun.JobID); err != nil {
			t.Fatalf("Cancel baseline job: %v", err)
		}

		// Validation bounds on RunCheck: max_cost_usd <= 0 or > 100 -> 400.
		if _, err := svc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 0}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for max_cost_usd=0, got %v", err)
		}
		if _, err := svc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 100.01}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for max_cost_usd>100, got %v", err)
		}

		// COST_LIMIT_EXCEEDED (402) when round6(run_now_cost_usd) > round6(max_cost_usd).
		if _, err := svc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 0.447999}); err == nil {
			t.Fatal("expected COST_LIMIT_EXCEEDED for max_cost_usd below run_now_cost_usd")
		} else {
			assertAiVisErrorCode(t, err, domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, http.StatusPaymentRequired)
		}

		// Verify cancelled baseline run was reconciled to failed with CANCELLED observations!
		reconciled, err := h.aivisRepo.GetRun(ctx, proj.ID, schedEnabled.BaselineRun.ID)
		if err != nil {
			t.Fatalf("GetRun reconciled: %v", err)
		}
		if reconciled.Status != aivis.RunStatusFailed || reconciled.PendingCount != 0 || reconciled.FailedCount != 6 {
			t.Fatalf("expected reconciled failed run with 6 failed obs, got status=%s pending=%d failed=%d", reconciled.Status, reconciled.PendingCount, reconciled.FailedCount)
		}
		obsList, err := h.aivisRepo.ListRunObservations(ctx, proj.ID, reconciled.ID)
		if err != nil {
			t.Fatalf("ListRunObservations: %v", err)
		}
		for _, o := range obsList {
			if o.ErrorCode == nil || *o.ErrorCode != "CANCELLED" {
				t.Fatalf("expected error_code=CANCELLED on reconciled obs, got %+v", o.ErrorCode)
			}
		}

		// Exact max_cost_usd == 0.448 succeeds and creates a manual run + job!
		runRes, err := svc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 0.448})
		if err != nil {
			t.Fatalf("RunCheck exact max_cost_usd failed: %v", err)
		}
		if runRes.Run.Trigger != aivis.RunTriggerManual || runRes.Run.ExpectedCount != 6 || runRes.JobID == uuid.Nil {
			t.Fatalf("unexpected RunCheck result: %+v", runRes)
		}

		// ReconcileActiveRun with partial answered observation transitions to 'partial' (not 'failed').
		manualObs, err := h.aivisRepo.ListRunObservations(ctx, proj.ID, runRes.Run.ID)
		if err != nil || len(manualObs) < 2 {
			t.Fatalf("ListRunObservations manual: len=%d err=%v", len(manualObs), err)
		}
		partialAns := "EstimateCo leads forecasting."
		if err := h.aivisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
			ProjectID:         proj.ID,
			ObservationID:     manualObs[0].ID,
			CollectionStatus:  aivis.CollectionStatusCompleted,
			OutcomeStatus:     aivis.OutcomeStatusAnswered,
			RawAnswerMarkdown: &partialAns,
			CleanedAnswerText: &partialAns,
			CollectedAt:       h.clock.Now().UTC(),
		}); err != nil {
			t.Fatalf("PersistObservationEvidence partial: %v", err)
		}
		if _, err := h.jobsEng.Cancel(ctx, runRes.JobID); err != nil {
			t.Fatalf("Cancel manual job: %v", err)
		}
		if err := svc.ReconcileActiveRun(ctx, proj.ID); err != nil {
			t.Fatalf("ReconcileActiveRun partial: %v", err)
		}
		partialRun, err := h.aivisRepo.GetRun(ctx, proj.ID, runRes.Run.ID)
		if err != nil {
			t.Fatalf("GetRun partial: %v", err)
		}
		if partialRun.Status != aivis.RunStatusPartial || partialRun.AnsweredCount != 1 || partialRun.FailedCount != 5 || partialRun.PendingCount != 0 {
			t.Fatalf("expected partial reconciled run (1 answered, 5 failed, 0 pending), got status=%s a=%d f=%d p=%d",
				partialRun.Status, partialRun.AnsweredCount, partialRun.FailedCount, partialRun.PendingCount)
		}

		// Orphan active run with job_id IS NULL stays queued before 35m and reconciles at >= 35m.
		orphanRunID := uuid.New()
		orphanCreated := h.clock.Now().UTC()
		if _, err := h.aivisRepo.CreateRunWithObservations(ctx, aivis.Run{
			ID:                 orphanRunID,
			ProjectID:          proj.ID,
			TrackerID:          saved.State.Tracker.ID,
			Trigger:            aivis.RunTriggerManual,
			Status:             aivis.RunStatusQueued,
			CountryCode:        "US",
			LocationCode:       2840,
			LanguageCode:       "en",
			EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
			EvaluatorMode:      "local",
			LateReadDeadlineAt: orphanCreated.Add(aivis.LateReadWindow),
			CreatedAt:          orphanCreated,
		}, []aivis.Observation{
			{
				ID:               uuid.New(),
				ProjectID:        proj.ID,
				PromptID:         saved.State.Prompts[0].ID,
				Engine:           aivis.EngineChatGPT,
				Branded:          false,
				CollectionStatus: aivis.CollectionStatusPending,
				CreatedAt:        orphanCreated,
				UpdatedAt:        orphanCreated,
			},
		}); err != nil {
			t.Fatalf("seed orphan run: %v", err)
		}
		h.clock.Advance(30 * time.Minute)
		if err := svc.ReconcileActiveRun(ctx, proj.ID); err != nil {
			t.Fatalf("ReconcileActiveRun before 35m: %v", err)
		}
		if rBefore, err := h.aivisRepo.GetRun(ctx, proj.ID, orphanRunID); err != nil || rBefore.Status != aivis.RunStatusQueued {
			t.Fatalf("expected orphan run to remain queued at 30m, got status=%s err=%v", rBefore.Status, err)
		}
		h.clock.Advance(6 * time.Minute) // now 36m elapsed
		if err := svc.ReconcileActiveRun(ctx, proj.ID); err != nil {
			t.Fatalf("ReconcileActiveRun past 35m: %v", err)
		}
		if rAfter, err := h.aivisRepo.GetRun(ctx, proj.ID, orphanRunID); err != nil || rAfter.Status != aivis.RunStatusFailed {
			t.Fatalf("expected orphan run reconciled to failed at 36m, got status=%s err=%v", rAfter.Status, err)
		}

		// PROVIDER_NOT_CONFIGURED (412) when DataForSEO unconfigured on RunCheck.
		dfs.configured = false
		if _, err := svc.RunCheck(ctx, proj.ID, aivis.RunCheckInput{MaxCostUSD: 5.0}); err == nil {
			t.Fatal("expected PROVIDER_NOT_CONFIGURED on RunCheck")
		} else {
			assertAiVisErrorCode(t, err, domain.ErrExternalNotConfigured, aivis.CodeProviderNotConfigured, http.StatusPreconditionFailed)
		}
		dfs.configured = true

		// Verify cross-project prompt_id rejected in EstimateCost.
		otherProj := h.createProject(t, projects.CreateProjectInput{Name: "Other", Domain: strPtr("other.io")})
		if _, err := svc.SaveTracker(ctx, otherProj.ID, aivis.SaveTrackerInput{
			Prompts: []aivis.PromptPatchItem{{Text: "other project prompt"}},
		}); err != nil {
			t.Fatalf("SaveTracker otherProj: %v", err)
		}
		if _, err := svc.EstimateCost(ctx, otherProj.ID, aivis.EstimateCostInput{
			PromptIDs: []uuid.UUID{saved.State.Prompts[0].ID},
		}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("expected ErrNotFound for cross-project prompt_id, got %v", err)
		}
	})
}

// --- Test Group 5: Driver-Free WebsiteTrackingSeeder (SQLite + PostgreSQL) ---

func TestConfigService_WebsiteTrackingSeeder(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		dfs := &fakeDataForSEOAIClient{configured: true}
		budget := &fakeBudgetChecker{}
		svc := newConfigServiceForHarness(h, dfs, nil, budget)

		// Project in Hong Kong (2344 — one of ChatGPT's 20 unsupported locations).
		hkProj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Seeded HK SaaS",
			BrandName:       strPtr("SeededCo"),
			Domain:          strPtr("seededco.io"),
			DefaultCountry:  strPtr("HK"),
			LocationCode:    intPtr(2344),
			DefaultLanguage: strPtr("en"),
		})
		meta := aivis.ProjectMeta{
			ID:              hkProj.ID,
			Name:            hkProj.Name,
			BrandName:       hkProj.BrandName,
			Domain:          hkProj.Domain,
			DefaultCountry:  hkProj.DefaultCountry,
			LocationCode:    hkProj.LocationCode,
			DefaultLanguage: hkProj.DefaultLanguage,
		}

		// Empty topics -> no-op returning false.
		if created, err := svc.PrepareAndWriteSeededTracker(ctx, meta, nil); err != nil || created {
			t.Fatalf("empty topics: created=%v err=%v, want false/nil", created, err)
		}

		// Provide 5 topics (with duplicate topic name and > 5 prompts per topic) ->
		// must seed ONLY first 3 unique topics, <= 5 prompts each (max 15 total).
		topics := []aivis.SeededTopic{
			{Name: "Observability", Prompts: []string{"obs 1", "obs 2", "obs 3", "obs 4", "obs 5", "obs 6"}},
			{Name: "  observability ", Prompts: []string{"dup topic prompt"}},
			{Name: "Incident Response", Prompts: []string{"inc 1", "inc 2", "inc 3", "inc 4", "inc 5", "inc 6"}},
			{Name: "Cloud Security", Prompts: []string{"sec 1", "sec 2", "sec 3", "sec 4", "sec 5", "sec 6"}},
			{Name: "Fourth Topic Ignored", Prompts: []string{"ignored 1"}},
		}
		nowBeforeSeed := h.clock.Now().UTC()
		created, err := svc.PrepareAndWriteSeededTracker(ctx, meta, topics)
		if err != nil {
			t.Fatalf("PrepareAndWriteSeededTracker: %v", err)
		}
		if !created {
			t.Fatal("expected PrepareAndWriteSeededTracker to return created=true")
		}

		st, err := svc.GetTracker(ctx, hkProj.ID)
		if err != nil {
			t.Fatalf("GetTracker seeded: %v", err)
		}
		if !st.Configured || st.Tracker == nil {
			t.Fatal("expected seeded tracker to exist")
		}
		if !st.Tracker.Enabled || st.Tracker.ScheduleInterval != aivis.ScheduleIntervalWeekly {
			t.Fatalf("seeded enabled=%v interval=%q, want true/weekly", st.Tracker.Enabled, st.Tracker.ScheduleInterval)
		}
		if !slices.Equal(st.Tracker.ActiveEngines, []aivis.Engine{aivis.EngineChatGPT}) {
			t.Fatalf("seeded engines = %v, want [chatgpt]", st.Tracker.ActiveEngines)
		}
		if st.Tracker.CountryCode != "US" || st.Tracker.LocationCode != 2840 || st.Tracker.LanguageCode != "en" {
			t.Fatalf("seeded market = %s/%d/%s, want US/2840/en snap", st.Tracker.CountryCode, st.Tracker.LocationCode, st.Tracker.LanguageCode)
		}
		if st.Tracker.ScheduleID == nil || st.Tracker.NextCheckAt == nil {
			t.Fatalf("expected seeded weekly schedule & next_check_at, got sched=%v next=%v", st.Tracker.ScheduleID, st.Tracker.NextCheckAt)
		}
		nextUTC := st.Tracker.NextCheckAt.UTC()
		minExpectedNext := nowBeforeSeed.Add(7 * 24 * time.Hour)
		if nextUTC.Before(minExpectedNext) {
			t.Fatalf("seeded NextCheckAt = %s, want >= %s (now + 7d)", nextUTC.Format(time.RFC3339), minExpectedNext.Format(time.RFC3339))
		}
		if hr := nextUTC.Hour(); hr < 4 || hr >= 10 {
			t.Fatalf("seeded NextCheckAt = %s (hour=%d UTC), want deterministic 04:00-10:00 UTC staggered window", nextUTC.Format(time.RFC3339), hr)
		}
		sched, err := h.jobsRepo.GetSchedule(ctx, *st.Tracker.ScheduleID)
		if err != nil {
			t.Fatalf("GetSchedule seeded: %v", err)
		}
		if !sched.NextRunAt.UTC().Equal(nextUTC) {
			t.Fatalf("schedules.next_run_at = %s, want equal to ai_trackers.next_check_at = %s", sched.NextRunAt.UTC().Format(time.RFC3339), nextUTC.Format(time.RFC3339))
		}
		if len(st.Topics) != 3 {
			t.Fatalf("seeded topics = %v (len=%d), want 3", st.Topics, len(st.Topics))
		}
		if len(st.Prompts) != 15 {
			t.Fatalf("seeded prompts len = %d, want 15", len(st.Prompts))
		}

		// Calling PrepareAndWriteSeededTracker a second time leaves existing tracker untouched and returns false.
		createdAgain, err := svc.PrepareAndWriteSeededTracker(ctx, meta, []aivis.SeededTopic{
			{Name: "New Topic", Prompts: []string{"should not overwrite"}},
		})
		if err != nil {
			t.Fatalf("second PrepareAndWriteSeededTracker: %v", err)
		}
		if createdAgain {
			t.Fatal("expected second PrepareAndWriteSeededTracker to return false (ON CONFLICT DO NOTHING)")
		}
		stAfter, err := svc.GetTracker(ctx, hkProj.ID)
		if err != nil || len(stAfter.Prompts) != 15 {
			t.Fatalf("existing tracker was altered: len(prompts)=%d err=%v", len(stAfter.Prompts), err)
		}

		// StartSeededBaselineRun(runSeededTracking=false) starts ZERO runs.
		if rv, err := svc.StartSeededBaselineRun(ctx, hkProj.ID, false); err != nil || rv != nil {
			t.Fatalf("StartSeededBaselineRun(false) = (%+v, %v), want (nil, nil)", rv, err)
		}
		if runs, err := h.aivisRepo.ListRuns(ctx, hkProj.ID, 10); err != nil || len(runs) != 0 {
			t.Fatalf("expected 0 runs after StartSeededBaselineRun(false), got %d err=%v", len(runs), err)
		}

		// StartSeededBaselineRun(runSeededTracking=true) starts a "baseline" run!
		rv, err := svc.StartSeededBaselineRun(ctx, hkProj.ID, true)
		if err != nil {
			t.Fatalf("StartSeededBaselineRun(true): %v", err)
		}
		if rv == nil || rv.Trigger != aivis.RunTriggerBaseline || rv.ExpectedCount != 15 {
			t.Fatalf("unexpected seeded baseline RunView: %+v", rv)
		}

		// Second call to StartSeededBaselineRun(true) is idempotent (already has baseline run).
		if rv2, err := svc.StartSeededBaselineRun(ctx, hkProj.ID, true); err != nil || rv2 != nil {
			t.Fatalf("second StartSeededBaselineRun(true) = (%+v, %v), want (nil, nil)", rv2, err)
		}
	})
}

// --- Test Group 6: External Adapters (Loopback httptest.Server + BudgetGuard) ---

func TestExternalAdapters_LoopbackAndBudget(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := openSQLiteHarness(t)
	proj := h.createProject(t, projects.CreateProjectInput{Name: "Adapter Co", Domain: strPtr("adapterco.io")})

	var (
		mu              sync.Mutex
		capturedPaths   []string
		capturedBodies  map[string]json.RawMessage
		paidCalls       int
		freeCalls       int
		llmCalls        int
		llmReqBody      map[string]any
		llmResponseJSON string
	)
	capturedBodies = make(map[string]json.RawMessage)
	llmResponseJSON = `{"name":"Cloud Security","prompts":["best b2b cloud security posture tools","enterprise zero trust platforms"]}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var bodyBuf bytes.Buffer
		_, _ = bodyBuf.ReadFrom(r.Body)

		mu.Lock()
		capturedPaths = append(capturedPaths, r.URL.Path)
		capturedBodies[r.URL.Path] = append([]byte(nil), bodyBuf.Bytes()...)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/task_post":
			mu.Lock()
			paidCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.0012,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"task-cg-1","status_code":20100,"status_message":"Task Created.","cost":0.0012,"data":{"tag":"obs-1"}}]}`))

		case r.URL.Path == "/v3/serp/google/organic/live/advanced":
			mu.Lock()
			paidCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.0040,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"task-aio-1","status_code":40501,"status_message":"No Search Results.","cost":0.0040,"result":null}]}`))

		case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/task-cg-40501":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"task-cg-40501","status_code":40501,"status_message":"No Search Results.","result":null}]}`))

		case strings.HasPrefix(r.URL.Path, "/v3/ai_optimization/chat_gpt/llm_scraper/task_get/advanced/"):
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"task-cg-1","status_code":20000,"status_message":"Ok.","result":[{"markdown":"Acme is great."}]}]}`))

		case r.URL.Path == "/v3/serp/google/organic/task_get/advanced/task-aio-no-results":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"task-aio-no-results","status_code":40501,"status_message":"No Search Results.","result":null}]}`))

		case r.URL.Path == "/v3/serp/google/organic/task_get/advanced/task-aio-failed-40501":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"task-aio-failed-40501","status_code":40501,"status_message":"Invalid query parameter.","result":null}]}`))

		case r.URL.Path == "/v3/ai_optimization/claude/llm_responses/models":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m1","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"},{"model_name":"claude-sonnet-4-6"}]}]}`))

		case r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_responses/models":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m0","status_code":20000,"status_message":"Ok.","result":[{"model_name":"gpt-5.6-luna"}]}]}`))

		case r.URL.Path == "/v3/ai_optimization/perplexity/llm_responses/models":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m2","status_code":20000,"status_message":"Ok.","result":[{"model_name":"sonar-reasoning-pro"},{"model_name":"sonar-pro"}]}]}`))

		case r.URL.Path == "/v3/ai_optimization/gemini/llm_responses/models":
			mu.Lock()
			freeCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m3","status_code":20000,"status_message":"Ok.","result":[{"model_name":"gemini-2.5-pro"}]}]}`))

		case r.URL.Path == "/v3/ai_optimization/claude/llm_responses/live",
			r.URL.Path == "/v3/ai_optimization/chat_gpt/llm_responses/live",
			r.URL.Path == "/v3/ai_optimization/gemini/llm_responses/live",
			r.URL.Path == "/v3/ai_optimization/perplexity/llm_responses/live":
			mu.Lock()
			paidCalls++
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.04,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"llm-1","status_code":20000,"status_message":"Ok.","cost":0.04,"result":[{"model_name":"claude-sonnet-5","items":[{"type":"message","sections":[{"text":"Enterprise answer"}]}]}]}]}`))

		case r.URL.Path == "/llm/chat/completions":
			mu.Lock()
			llmCalls++
			_ = json.Unmarshal(bodyBuf.Bytes(), &llmReqBody)
			content := llmResponseJSON
			mu.Unlock()
			respObj := map[string]any{
				"id":    "chatcmpl-1",
				"model": "openai/gpt-5.6-luna",
				"choices": []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"},
				},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150, "cost": 0.002},
			}
			_ = json.NewEncoder(w).Encode(respObj)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	settings := staticSettingsProvider{
		settings: external.RuntimeSettings{
			DataForSEOLogin:    "test-user@example.com",
			DataForSEOPassword: "test-password",
			DataForSEOBaseURL:  srv.URL,
			OpenRouterAPIKey:   "or-test-token",
			OpenRouterBaseURL:  srv.URL + "/llm",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.00,
			DailyUSDLimit:      10.00,
		},
	}
	netClient := netguard.NewTestClientAllowLoopback()
	guard := external.NewBudgetGuard(h.spend, settings, external.WithBudgetClock(h.clock.Now))
	dfsClient := external.NewDataForSEOClient(settings, guard, nil, external.WithDataForSEONetGuard(netClient), external.WithDataForSEOClock(h.clock.Now, nil))
	llmClient := external.NewLLMClient(settings, guard, external.WithLLMNetGuard(netClient), external.WithLLMClock(h.clock.Now))

	dfsAdapter := extadapter.NewDataForSEOAIClientAdapter(dfsClient, settings)
	llmAdapter := extadapter.NewRelevanceLLMClientAdapter(llmClient, settings)
	budgetAdapter := extadapter.NewBudgetCheckerAdapter(guard)

	if !dfsAdapter.IsConfigured(ctx) || !llmAdapter.IsConfigured(ctx) {
		t.Fatal("expected adapters to report configured=true")
	}

	// 1. BudgetCheckerAdapter: rejects > callerMaxCostUSD with ZERO ledger writes!
	if err := budgetAdapter.CheckBudget(ctx, proj.ID, 0.50, f64Ptr(0.10)); err == nil {
		t.Fatal("expected budget error")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, http.StatusPaymentRequired)
	}
	page, err := guard.ListLedger(ctx, external.LedgerListQuery{ProjectID: &proj.ID})
	if err != nil || page.Total != 0 {
		t.Fatalf("CheckBudget must write 0 spend_ledger rows, got %d err=%v", page.Total, err)
	}

	// 2. Track A PostTrackingTasks: escaping (% -> %25, + -> %2B) + language mapping (nb -> no) + project attribution.
	postResp, err := dfsAdapter.PostTrackingTasks(ctx, aivis.TrackingTaskPostReq{
		ProjectID:    proj.ID,
		Engine:       aivis.EngineChatGPT,
		LocationCode: 2578,
		LanguageCode: "nb",
		Tasks:        []aivis.TrackingTaskItem{{Tag: "obs-1", Prompt: "C++ 100% safe"}},
	})
	if err != nil {
		t.Fatalf("PostTrackingTasks: %v", err)
	}
	if len(postResp.Tasks) != 1 || !postResp.Tasks[0].Accepted || postResp.Tasks[0].TaskID != "task-cg-1" {
		t.Fatalf("unexpected PostTrackingTasks resp: %+v", postResp)
	}
	var cgBody []map[string]any
	if err := json.Unmarshal(capturedBodies["/v3/ai_optimization/chat_gpt/llm_scraper/task_post"], &cgBody); err != nil {
		t.Fatalf("unmarshal cg body: %v", err)
	}
	if cgBody[0]["keyword"] != "C%2B%2B 100%25 safe" || cgBody[0]["language_code"] != "no" {
		t.Fatalf("unexpected Track A payload: %+v", cgBody[0])
	}

	// 3. Track B FetchTrackingLive (google_ai_overview): depth=10, load_async_ai_overview=true, 40501 -> NoResults=true.
	liveResp, err := dfsAdapter.FetchTrackingLive(ctx, aivis.TrackingLiveReq{
		ProjectID:    proj.ID,
		Engine:       aivis.EngineGoogleAIOverview,
		Prompt:       "niche query",
		LocationCode: 2840,
		LanguageCode: "en",
	})
	if err != nil {
		t.Fatalf("FetchTrackingLive 40501: %v", err)
	}
	if !liveResp.NoResults {
		t.Fatalf("expected NoResults=true on 40501, got %+v", liveResp)
	}
	var aioBody []map[string]any
	if err := json.Unmarshal(capturedBodies["/v3/serp/google/organic/live/advanced"], &aioBody); err != nil {
		t.Fatalf("unmarshal aio body: %v", err)
	}
	if aioBody[0]["depth"] != float64(10) || aioBody[0]["load_async_ai_overview"] != true {
		t.Fatalf("unexpected Track B payload: %+v", aioBody[0])
	}

	// 4. Track C FetchLLMResponse: Claude includes force_web_search + web_search_country_iso_code;
	//    Perplexity omits both; invalid model name & unsupported Claude country fail before any paid call.
	claudeModel, err := dfsAdapter.ResolveLatestModelName(ctx, aivis.ModelSlugClaude)
	if err != nil || claudeModel != "claude-sonnet-5" {
		t.Fatalf("ResolveLatestModelName(claude) = %q, %v", claudeModel, err)
	}
	mu.Lock()
	paidBefore := paidCalls
	mu.Unlock()
	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugClaude,
		ModelName:               "unknown-model-99",
		UserPrompt:              "hello",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "US",
	}); err == nil {
		t.Fatal("expected INVALID_MODEL_NAME")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrInvalidModelName, aivis.CodeInvalidModelName, http.StatusBadRequest)
	}
	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugClaude,
		ModelName:               claudeModel,
		UserPrompt:              "hello",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "NG", // not in Claude's 36 allowed countries
	}); err == nil {
		t.Fatal("expected UNSUPPORTED_MARKET for Claude NG")
	} else {
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeUnsupportedMarket, http.StatusBadRequest)
	}
	mu.Lock()
	if paidCalls != paidBefore {
		t.Fatalf("invalid model/country dispatched %d paid calls, want 0", paidCalls-paidBefore)
	}
	mu.Unlock()

	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugClaude,
		ModelName:               claudeModel,
		UserPrompt:              "test prompt",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "US",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(claude): %v", err)
	}
	var claudeBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/claude/llm_responses/live"], &claudeBody)
	if claudeBody[0]["force_web_search"] != true || claudeBody[0]["web_search_country_iso_code"] != "US" || claudeBody[0]["max_output_tokens"] != float64(4096) {
		t.Fatalf("unexpected Claude payload: %+v", claudeBody[0])
	}

	// Claude with WebSearch=false MUST NOT send force_web_search or web_search_country_iso_code.
	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugClaude,
		ModelName:               claudeModel,
		UserPrompt:              "no web search prompt",
		WebSearch:               false,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "US",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(claude, web_search=false): %v", err)
	}
	var claudeNoSearchBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/claude/llm_responses/live"], &claudeNoSearchBody)
	if _, hasForce := claudeNoSearchBody[0]["force_web_search"]; hasForce {
		t.Fatalf("force_web_search must NOT be sent when web_search=false: %+v", claudeNoSearchBody[0])
	}
	if _, hasCountry := claudeNoSearchBody[0]["web_search_country_iso_code"]; hasCountry {
		t.Fatalf("web_search_country_iso_code must NOT be sent when web_search=false: %+v", claudeNoSearchBody[0])
	}

	// Non-Claude slugs (chat_gpt & perplexity) omit force_web_search while forwarding web_search_country_iso_code when WebSearch=true.
	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugChatGPT,
		ModelName:               "gpt-5.6-luna",
		UserPrompt:              "chatgpt prompt",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "US",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(chat_gpt): %v", err)
	}
	var cgRespBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/chat_gpt/llm_responses/live"], &cgRespBody)
	if _, hasForce := cgRespBody[0]["force_web_search"]; hasForce {
		t.Fatalf("force_web_search must NOT be sent for chat_gpt: %+v", cgRespBody[0])
	}
	if cgRespBody[0]["web_search_country_iso_code"] != "US" {
		t.Fatalf("web_search_country_iso_code must be US for chat_gpt when WebSearch=true: %+v", cgRespBody[0])
	}

	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugPerplexity,
		ModelName:               "sonar-reasoning-pro",
		UserPrompt:              "test prompt",
		WebSearch:               true,
		ForceWebSearch:          true, // MUST NOT be sent to Perplexity
		WebSearchCountryISOCode: "US", // Forwarded when WebSearch=true
	}); err != nil {
		t.Fatalf("FetchLLMResponse(perplexity): %v", err)
	}
	var pplxBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/perplexity/llm_responses/live"], &pplxBody)
	if _, hasForce := pplxBody[0]["force_web_search"]; hasForce {
		t.Fatalf("force_web_search must NOT be sent for perplexity: %+v", pplxBody[0])
	}
	if pplxBody[0]["web_search_country_iso_code"] != "US" {
		t.Fatalf("web_search_country_iso_code must be US for perplexity when WebSearch=true: %+v", pplxBody[0])
	}
	if pplxBody[0]["max_output_tokens"] != float64(4096) || pplxBody[0]["web_search"] != true {
		t.Fatalf("unexpected Perplexity payload: %+v", pplxBody[0])
	}

	// Gemini omits both force_web_search and web_search_country_iso_code even when WebSearch=true.
	if _, err := dfsAdapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               proj.ID,
		Slug:                    aivis.ModelSlugGemini,
		ModelName:               "gemini-2.5-pro",
		UserPrompt:              "gemini prompt",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "US",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(gemini): %v", err)
	}
	var geminiBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/gemini/llm_responses/live"], &geminiBody)
	if _, hasForce := geminiBody[0]["force_web_search"]; hasForce {
		t.Fatalf("force_web_search must NOT be sent for gemini: %+v", geminiBody[0])
	}
	if _, hasCountry := geminiBody[0]["web_search_country_iso_code"]; hasCountry {
		t.Fatalf("web_search_country_iso_code must NOT be sent for gemini: %+v", geminiBody[0])
	}

	// 5. Free GetTrackingTaskResult succeeds even when DailyUSDLimit == $0.00, and gates NoResults strictly.
	zeroSettings := settings
	zeroSettings.settings.DailyUSDLimit = 0.0
	zeroGuard := external.NewBudgetGuard(h.spend, zeroSettings, external.WithBudgetClock(h.clock.Now))
	zeroDFS := external.NewDataForSEOClient(zeroSettings, zeroGuard, nil, external.WithDataForSEONetGuard(netClient), external.WithDataForSEOClock(h.clock.Now, nil))
	zeroAdapter := extadapter.NewDataForSEOAIClientAdapter(zeroDFS, zeroSettings)
	outcome, err := zeroAdapter.GetTrackingTaskResult(ctx, aivis.EngineChatGPT, "task-cg-1")
	if err != nil {
		t.Fatalf("free GetTrackingTaskResult at $0 budget failed: %v", err)
	}
	if outcome.State != aivis.TaskOutcomeCompleted || len(outcome.Result) == 0 || outcome.NoResults {
		t.Fatalf("unexpected free task_get outcome: %+v", outcome)
	}
	// Track B completed 40501 ("No Search Results.") -> Completed + NoResults=true.
	aioNoRes, err := zeroAdapter.GetTrackingTaskResult(ctx, aivis.EngineGoogleAIOverview, "task-aio-no-results")
	if err != nil {
		t.Fatalf("GetTrackingTaskResult Track B 40501 no-results: %v", err)
	}
	if aioNoRes.State != aivis.TaskOutcomeCompleted || !aioNoRes.NoResults {
		t.Fatalf("expected Completed + NoResults=true for Track B 40501 no search results, got %+v", aioNoRes)
	}
	// Track B failed 40501 (non-"no search results" message) -> Failed + NoResults=false.
	aioFailed40501, err := zeroAdapter.GetTrackingTaskResult(ctx, aivis.EngineGoogleAIOverview, "task-aio-failed-40501")
	if err != nil {
		t.Fatalf("GetTrackingTaskResult Track B 40501 failed: %v", err)
	}
	if aioFailed40501.State != aivis.TaskOutcomeFailed || aioFailed40501.NoResults {
		t.Fatalf("expected Failed + NoResults=false for failed 40501, got %+v", aioFailed40501)
	}
	// Track A 40501 -> NoResults=false (Track A does not treat 40501 as no-results).
	cg40501, err := zeroAdapter.GetTrackingTaskResult(ctx, aivis.EngineChatGPT, "task-cg-40501")
	if err != nil {
		t.Fatalf("GetTrackingTaskResult Track A 40501: %v", err)
	}
	if cg40501.NoResults {
		t.Fatalf("expected NoResults=false for Track A 40501, got %+v", cg40501)
	}

	// 6. RelevanceLLMClientAdapter.GenerateTopicPrompts: MaxTokens=2000, ReasoningEffort="low", json_object.
	genTopic, cost, err := llmAdapter.GenerateTopicPrompts(ctx, "system prompt", "user prompt", 2000)
	if err != nil {
		t.Fatalf("GenerateTopicPrompts adapter: %v", err)
	}
	if genTopic.Name != "Cloud Security" || len(genTopic.Prompts) != 2 || cost <= 0 {
		t.Fatalf("unexpected GenerateTopicPrompts result: %+v cost=%v", genTopic, cost)
	}
	mu.Lock()
	if llmReqBody["max_tokens"] != float64(2000) {
		t.Fatalf("max_tokens = %v, want 2000", llmReqBody["max_tokens"])
	}
	if rf, _ := llmReqBody["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("response_format = %v, want json_object", llmReqBody["response_format"])
	}
	if rs, _ := llmReqBody["reasoning"].(map[string]any); rs["effort"] != "low" {
		t.Fatalf("reasoning = %v, want effort=low", llmReqBody["reasoning"])
	}
	// Malformed JSON response returns ErrInvalidResponse.
	llmResponseJSON = "not valid json"
	mu.Unlock()
	if _, _, err := llmAdapter.GenerateTopicPrompts(ctx, "sys", "usr", 2000); !errors.Is(err, domain.ErrInvalidResponse) {
		t.Fatalf("expected ErrInvalidResponse on malformed LLM JSON, got %v", err)
	}

	// 7. Verify paid calls recorded project-attributed spend_ledger rows for proj.ID.
	postLedger, err := guard.ListLedger(ctx, external.LedgerListQuery{ProjectID: &proj.ID})
	if err != nil {
		t.Fatalf("ListLedger after paid calls: %v", err)
	}
	if postLedger.Total < 4 {
		t.Fatalf("expected >= 4 project-attributed spend_ledger entries, got %d", postLedger.Total)
	}

	// 8. Verify ProjectContextReaderAdapter newline-separated research keywords & business overview round-trip.
	ctxReader := aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc)
	if err := ctxReader.ReplaceResearchKeywords(ctx, proj.ID, []string{" workflow automation ", "", "  ", "b2b saas\r"}); err != nil {
		t.Fatalf("ReplaceResearchKeywords: %v", err)
	}
	storedProj, err := h.projSvc.Get(ctx, proj.ID, false)
	if err != nil {
		t.Fatalf("Get project for raw ai_research_keywords: %v", err)
	}
	if storedProj.AIResearchKeywords == nil || *storedProj.AIResearchKeywords != "workflow automation\nb2b saas" {
		t.Fatalf("raw AIResearchKeywords = %v, want %q", storedProj.AIResearchKeywords, "workflow automation\nb2b saas")
	}
	gotKws, err := ctxReader.ListResearchKeywords(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ListResearchKeywords: %v", err)
	}
	if !slices.Equal(gotKws, []string{"workflow automation", "b2b saas"}) {
		t.Fatalf("ListResearchKeywords = %v", gotKws)
	}
	// Clearing keywords stores nil/empty and reads back as empty slice.
	if err := ctxReader.ReplaceResearchKeywords(ctx, proj.ID, []string{" ", ""}); err != nil {
		t.Fatalf("ReplaceResearchKeywords empty: %v", err)
	}
	clearedProj, err := h.projSvc.Get(ctx, proj.ID, false)
	if err != nil {
		t.Fatalf("Get project after clearing keywords: %v", err)
	}
	if clearedProj.AIResearchKeywords != nil && *clearedProj.AIResearchKeywords != "" {
		t.Fatalf("expected cleared AIResearchKeywords nil or empty, got %q", *clearedProj.AIResearchKeywords)
	}
	emptyKws, err := ctxReader.ListResearchKeywords(ctx, proj.ID)
	if err != nil || len(emptyKws) != 0 {
		t.Fatalf("ListResearchKeywords after clear = %v, %v", emptyKws, err)
	}
	if _, _, err := h.ctxSvc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
		Domain:           "adapterco.io",
		BusinessOverview: strPtr("B2B cloud workflow platform"),
	}, projctx.AuthorUser); err != nil {
		t.Fatalf("SaveOnboarding overview: %v", err)
	}
	overview, err := ctxReader.GetBusinessOverview(ctx, proj.ID)
	if err != nil || overview != "B2B cloud workflow platform" {
		t.Fatalf("GetBusinessOverview = %q, %v", overview, err)
	}
}

func TestConfigService_GeneratePromptsRejectsNegativeLocationCode(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := openSQLiteHarness(t)
	proj := h.createProject(t, projects.CreateProjectInput{
		Name:      "NegLoc SaaS",
		BrandName: strPtr("NegLoc"),
		Domain:    strPtr("negloc.io"),
	})
	svc := newConfigServiceForHarness(h, &fakeDataForSEOAIClient{configured: true}, &fakeRelevanceLLMClient{configured: true}, &fakeBudgetChecker{})

	_, err := svc.GeneratePrompts(ctx, proj.ID, aivis.GeneratePromptsInput{
		Topic:        "Observability",
		LocationCode: -1,
		EstimateOnly: true,
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("GeneratePrompts(location_code=-1) err = %v, want domain.ErrValidation", err)
	}
}

func TestScheduleSyncerAdapter_WithClockAndInitialNextRunAt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := openSQLiteHarness(t)
	proj := h.createProject(t, projects.CreateProjectInput{
		Name:      "ClockSched SaaS",
		BrandName: strPtr("ClockSched"),
		Domain:    strPtr("clocksched.io"),
	})

	clk := fakeclock.New(time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC))
	syncer := aivis.NewScheduleSyncerAdapterWithClock(h.jobsRepo, clk.Now)

	trackerID := uuid.New()
	staggered := time.Date(2026, 12, 9, 6, 45, 0, 0, time.UTC)

	schedID, nextAt, err := syncer.UpsertTrackerSchedule(ctx, proj.ID, trackerID, nil, true, aivis.ScheduleIntervalWeekly, nil, &staggered)
	if err != nil {
		t.Fatalf("UpsertTrackerSchedule create: %v", err)
	}
	if nextAt == nil || !nextAt.UTC().Equal(staggered) {
		t.Fatalf("initial nextAt = %v, want %s", nextAt, staggered.Format(time.RFC3339))
	}

	// Disable schedule, advance clock, then re-enable with nil initialNextRunAt -> must use injected clock.
	if _, _, err := syncer.UpsertTrackerSchedule(ctx, proj.ID, trackerID, &schedID, false, aivis.ScheduleIntervalWeekly, nil, nil); err != nil {
		t.Fatalf("UpsertTrackerSchedule disable: %v", err)
	}
	clk.Advance(2 * time.Hour)
	wantReenabled := clk.Now().UTC().Add(7 * 24 * time.Hour)

	_, reNextAt, err := syncer.UpsertTrackerSchedule(ctx, proj.ID, trackerID, &schedID, true, aivis.ScheduleIntervalWeekly, nil, nil)
	if err != nil {
		t.Fatalf("UpsertTrackerSchedule re-enable: %v", err)
	}
	if reNextAt == nil || !reNextAt.UTC().Equal(wantReenabled) {
		t.Fatalf("re-enabled nextAt = %v, want %s (from injected clock)", reNextAt, wantReenabled.Format(time.RFC3339))
	}
}
