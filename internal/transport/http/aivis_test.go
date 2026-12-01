package httpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

type stubAIVisDFSClient struct {
	mu         sync.RWMutex
	configured bool
}

func (c *stubAIVisDFSClient) setConfigured(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.configured = v
}

func (c *stubAIVisDFSClient) IsConfigured(context.Context) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.configured
}

func (c *stubAIVisDFSClient) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	return aivis.TrackingTaskPostResp{}, errors.New("not implemented in HTTP contract stub")
}

func (c *stubAIVisDFSClient) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	return aivis.TrackingLiveResp{}, errors.New("not implemented in HTTP contract stub")
}

func (c *stubAIVisDFSClient) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	return aivis.TrackingTaskOutcome{}, errors.New("not implemented in HTTP contract stub")
}

func (c *stubAIVisDFSClient) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	return []string{"claude-sonnet-5"}, nil
}

func (c *stubAIVisDFSClient) ResolveLatestModelName(context.Context, aivis.ModelSlug) (string, error) {
	return "claude-sonnet-5", nil
}

func (c *stubAIVisDFSClient) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	return nil
}

func (c *stubAIVisDFSClient) FetchLLMResponse(context.Context, aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	return aivis.LLMResponseResult{}, errors.New("not implemented in HTTP contract stub")
}

func (c *stubAIVisDFSClient) MentionsSearch(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	return nil, 0, nil
}

func (c *stubAIVisDFSClient) AggregatedMetrics(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	return aivis.AggregatedTotal{}, 0, nil
}

func (c *stubAIVisDFSClient) TopPages(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	return nil, 0, nil
}

func (c *stubAIVisDFSClient) CrossAggregatedMetrics(context.Context, aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	return nil, 0, nil
}

type stubAIVisLLMClient struct {
	mu         sync.RWMutex
	configured bool
	generateFn func(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (aivis.GeneratedTopic, float64, error)
}

func (c *stubAIVisLLMClient) setConfigured(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.configured = v
}

func (c *stubAIVisLLMClient) IsConfigured(context.Context) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.configured
}

func (c *stubAIVisLLMClient) FilterRelevantQuestionIDs(context.Context, string, string, int) ([]int, float64, error) {
	return nil, 0, nil
}

func (c *stubAIVisLLMClient) GenerateTopicPrompts(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (aivis.GeneratedTopic, float64, error) {
	c.mu.RLock()
	fn := c.generateFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, systemPrompt, userPrompt, maxTokens)
	}
	return aivis.GeneratedTopic{
		Name: "Observability",
		Prompts: []string{
			"best distributed tracing software for b2b saas",
			"enterprise log observability tools comparison",
		},
	}, 0.005, nil
}

type stubAIVisBudgetChecker struct {
	mu  sync.RWMutex
	err error
}

func (b *stubAIVisBudgetChecker) CheckBudget(_ context.Context, _ uuid.UUID, _ float64, _ *float64) error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.err
}

type aivisHTTPTestEnv struct {
	bundle      *db.Bundle
	clock       *fakeclock.Clock
	broker      *httpserver.EventBroker
	projectsSvc *projects.Service
	ctxSvc      *projctx.Service
	jobsRepo    *jobs.Repository
	jobsEngine  *jobs.Engine
	dfs         *stubAIVisDFSClient
	llm         *stubAIVisLLMClient
	budget      *stubAIVisBudgetChecker
	configSvc   *aivis.ConfigService
	resultsSvc  *aivis.ResultsService
	registry    *provider.Registry
	exportDir   string
	server      *httpserver.Server
	cookie      *http.Cookie
}

func newAIVisHTTPTestEnv(t *testing.T, optsMut func(*httpserver.Options)) *aivisHTTPTestEnv {
	t.Helper()

	bundle := openExternalTestSQLiteBundle(t)
	clk := fakeclock.New(time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC))
	broker := httpserver.NewEventBroker()
	projectsSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projectsSvc)
	jobsRepo := jobs.NewRepository(bundle.Jobs)
	jobsEngine := jobs.NewEngine(bundle.Jobs, broker, jobs.EngineConfig{Clock: clk.Now})

	reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}

	dfs := &stubAIVisDFSClient{configured: true}
	llm := &stubAIVisLLMClient{configured: true}
	budget := &stubAIVisBudgetChecker{}
	exportDir := t.TempDir()

	projReader := aivis.NewProjectContextReaderAdapter(projectsSvc, ctxSvc)
	schedSync := aivis.NewScheduleSyncerAdapter(jobsRepo)

	cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:          bundle.AIVisRepo,
		Projects:      projReader,
		DataForSEO:    dfs,
		LLM:           llm,
		Budget:        budget,
		Schedules:     schedSync,
		Jobs:          jobsEngine,
		JobLookup:     jobsRepo,
		EvaluatorMode: func() string { return reg.StatusSnapshot()[domain.CapAIVisibilityEvaluator] },
		Now:           clk.Now,
	})
	resSvc := aivis.NewResultsService(aivis.ResultsServiceOptions{
		Repo:      bundle.AIVisRepo,
		Projects:  projReader,
		Config:    cfgSvc,
		Registry:  reg,
		ExportDir: exportDir,
		Now:       clk.Now,
	})

	opts := httpserver.Options{
		EventBroker:  broker,
		Registry:     reg,
		AIVisConfig:  cfgSvc,
		AIVisResults: resSvc,
	}
	if optsMut != nil {
		optsMut(&opts)
	}

	srv := newTestServer(t, opts)
	cookie := exchangeSessionCookie(t, srv.Handler(), srv.BootstrapToken())

	return &aivisHTTPTestEnv{
		bundle:      bundle,
		clock:       clk,
		broker:      broker,
		projectsSvc: projectsSvc,
		ctxSvc:      ctxSvc,
		jobsRepo:    jobsRepo,
		jobsEngine:  jobsEngine,
		dfs:         dfs,
		llm:         llm,
		budget:      budget,
		configSvc:   cfgSvc,
		resultsSvc:  resSvc,
		registry:    reg,
		exportDir:   exportDir,
		server:      srv,
		cookie:      cookie,
	}
}

func (e *aivisHTTPTestEnv) do(method, path, contentType, body string, authed bool) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+path, rdr)
	req.Host = "127.0.0.1:7810"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if authed {
		req.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *aivisHTTPTestEnv) doJSON(method, path, body string) *httptest.ResponseRecorder {
	ct := ""
	if body != "" {
		ct = "application/json"
	}
	return e.do(method, path, ct, body, true)
}

type aivisErrorEnvelope struct {
	Error  string `json:"error"`
	Code   string `json:"code"`
	RunID  string `json:"run_id,omitempty"`
	Errors []struct {
		Row    int    `json:"row"`
		Reason string `json:"reason"`
	} `json:"errors,omitempty"`
}

func assertAIVisError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) aivisErrorEnvelope {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, wantStatus, rec.Body.String())
	}
	var env aivisErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error envelope %q: %v", rec.Body.String(), err)
	}
	if env.Code != wantCode {
		t.Fatalf("code = %q, want %q (body=%s)", env.Code, wantCode, rec.Body.String())
	}
	if strings.TrimSpace(env.Error) == "" {
		t.Fatalf("expected non-empty error message in envelope: %s", rec.Body.String())
	}
	return env
}

func seedCompletedAIVisRun(
	t *testing.T,
	repo aivis.Repository,
	projectID, trackerID, promptID uuid.UUID,
	trigger string,
	createdAt time.Time,
	answerText string,
	brandName, brandDomain string,
	mentioned, cited bool,
	rivalMentioned bool,
) (aivis.Run, aivis.Observation) {
	t.Helper()
	ctx := context.Background()

	runID := uuid.New()
	obsID := uuid.New()
	run := aivis.Run{
		ID:                 runID,
		ProjectID:          projectID,
		TrackerID:          trackerID,
		Trigger:            trigger,
		Status:             aivis.RunStatusQueued,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
		ExpectedCount:      1,
		PendingCount:       1,
		EngineCounts:       map[aivis.Engine]aivis.EngineRunCounts{aivis.EngineChatGPT: {Expected: 1, Pending: 1}},
		EvaluatorMode:      config.ModeLocal,
		EvaluatorDegraded:  false,
		LateReadDeadlineAt: createdAt.Add(aivis.LateReadWindow),
		CreatedAt:          createdAt,
	}
	obs := aivis.Observation{
		ID:               obsID,
		ProjectID:        projectID,
		RunID:            runID,
		PromptID:         promptID,
		Engine:           aivis.EngineChatGPT,
		Branded:          false,
		CollectionStatus: aivis.CollectionStatusPending,
		RawMetadataJSON:  json.RawMessage(`{}`),
		CreatedAt:        createdAt,
		UpdatedAt:        createdAt,
	}
	if _, err := repo.CreateRunWithObservations(ctx, run, []aivis.Observation{obs}); err != nil {
		t.Fatalf("CreateRunWithObservations: %v", err)
	}

	rawMD := answerText
	cleaned := answerText
	matchSource := aivis.MatchSourceNone
	switch {
	case mentioned && cited:
		matchSource = aivis.MatchSourceBoth
	case mentioned:
		matchSource = aivis.MatchSourceProse
	case cited:
		matchSource = aivis.MatchSourceCitation
	}
	var firstOffset *int
	var spans []domain.AIVisibilityTextSpan
	if mentioned {
		idx := strings.Index(strings.ToLower(cleaned), strings.ToLower(brandName))
		if idx < 0 {
			idx = 0
		}
		o := idx
		firstOffset = &o
		spans = []domain.AIVisibilityTextSpan{{Start: idx, End: idx + len(brandName)}}
	} else {
		spans = []domain.AIVisibilityTextSpan{}
	}

	titleAcme := "Acme Platform Docs"
	titleRival := "Rival Platform Guide"
	sources := []aivis.Source{
		{
			ID:            uuid.New(),
			ProjectID:     projectID,
			ObservationID: obsID,
			URL:           "https://docs." + brandDomain + "/guide",
			Domain:        "docs." + brandDomain,
			Title:         &titleAcme,
			Rank:          1,
			SourceOrigin:  aivis.SourceOriginReference,
			CreatedAt:     createdAt,
		},
		{
			ID:            uuid.New(),
			ProjectID:     projectID,
			ObservationID: obsID,
			URL:           "https://rival.io/overview",
			Domain:        "rival.io",
			Title:         &titleRival,
			Rank:          2,
			SourceOrigin:  aivis.SourceOriginReference,
			CreatedAt:     createdAt,
		},
	}

	rivalMatchSource := aivis.MatchSourceCitation
	var rivalOffset *int
	rivalSpans := []domain.AIVisibilityTextSpan{}
	if rivalMentioned {
		rivalMatchSource = aivis.MatchSourceBoth
		ro := 0
		rivalOffset = &ro
		rivalSpans = []domain.AIVisibilityTextSpan{{Start: 0, End: 7}}
	}

	matches := []aivis.Match{
		{
			ID:                 uuid.New(),
			ProjectID:          projectID,
			ObservationID:      obsID,
			BrandName:          brandName,
			BrandDomain:        brandDomain,
			IsTargetBrand:      true,
			Mentioned:          mentioned,
			Cited:              cited,
			MatchSource:        matchSource,
			FirstMentionOffset: firstOffset,
			HighlightSpans:     spans,
			CreatedAt:          createdAt,
		},
		{
			ID:                 uuid.New(),
			ProjectID:          projectID,
			ObservationID:      obsID,
			BrandName:          "RivalCo",
			BrandDomain:        "rival.io",
			IsTargetBrand:      false,
			Mentioned:          rivalMentioned,
			Cited:              true,
			MatchSource:        rivalMatchSource,
			FirstMentionOffset: rivalOffset,
			HighlightSpans:     rivalSpans,
			CreatedAt:          createdAt,
		},
	}

	if err := repo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:         projectID,
		ObservationID:     obsID,
		CollectionStatus:  aivis.CollectionStatusCompleted,
		OutcomeStatus:     aivis.OutcomeStatusAnswered,
		RawAnswerMarkdown: &rawMD,
		CleanedAnswerText: &cleaned,
		RawMetadataJSON:   json.RawMessage(`{"source":"test"}`),
		CollectedAt:       createdAt.Add(time.Minute),
		Sources:           sources,
		Matches:           matches,
	}); err != nil {
		t.Fatalf("PersistObservationEvidence: %v", err)
	}

	finalRun, err := repo.RecomputeRunCounts(ctx, runID, config.ModeLocal, false, true, createdAt.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("RecomputeRunCounts: %v", err)
	}
	return finalRun, obs
}

func TestHTTPAIVis_All17RoutesAndErrorCodes(t *testing.T) {
	t.Parallel()

	env := newAIVisHTTPTestEnv(t, nil)
	ctx := context.Background()

	// Create one project without a domain (to exercise BRAND_REQUIRED) and one primary project.
	noDomProj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name: "NoDomainCo",
	})
	if err != nil {
		t.Fatalf("create no-domain project: %v", err)
	}
	dom := "acme.io"
	brand := "Acme"
	proj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name:      "Acme SaaS",
		BrandName: &brand,
		Domain:    &dom,
	})
	if err != nil {
		t.Fatalf("create primary project: %v", err)
	}

	base := "/api/v1/projects/" + proj.ID.String() + "/ai-visibility"
	noDomBase := "/api/v1/projects/" + noDomProj.ID.String() + "/ai-visibility"

	// 1. Unauthenticated request -> 401; spoofed Host -> 403; invalid UUID -> 400.
	t.Run("auth_host_and_uuid_guards", func(t *testing.T) {
		rec := env.do(http.MethodGet, base+"/tracker", "", "", false)
		assertAIVisError(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")

		badHostReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810"+base+"/tracker", nil)
		badHostReq.Host = "evil.example:7810"
		badHostReq.AddCookie(env.cookie)
		badHostRec := httptest.NewRecorder()
		env.server.Handler().ServeHTTP(badHostRec, badHostReq)
		assertAIVisError(t, badHostRec, http.StatusForbidden, "FORBIDDEN")

		rec = env.doJSON(http.MethodGet, "/api/v1/projects/not-a-uuid/ai-visibility/tracker", "")
		assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	})

	// 2. BRAND_REQUIRED, TRACKER_REQUIRED, UNSUPPORTED_MARKET, RUN_NOT_FOUND, NO_RESULTS, unknown JSON fields.
	t.Run("precondition_and_validation_error_codes", func(t *testing.T) {
		rec := env.doJSON(http.MethodPut, noDomBase+"/tracker", `{"engines":["chatgpt"]}`)
		assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeBrandRequired)

		rec = env.doJSON(http.MethodPost, noDomBase+"/prompts/generate", `{"location_code":2840,"language_code":"en"}`)
		assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeBrandRequired)

		rec = env.doJSON(http.MethodPost, base+"/estimate", `{}`)
		assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeTrackerRequired)

		rec = env.doJSON(http.MethodPatch, base+"/schedule", `{"enabled":true}`)
		assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeTrackerRequired)

		rec = env.doJSON(http.MethodPost, base+"/runs", `{"max_cost_usd":5.0}`)
		assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeTrackerRequired)

		rec = env.doJSON(http.MethodPut, base+"/tracker", `{"engines":["chatgpt"],"location_code":2016,"language_code":"en"}`)
		assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeUnsupportedMarket)

		rec = env.doJSON(http.MethodPut, base+"/tracker", `{"engines":["chatgpt"],"unknown_field":123}`)
		assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

		rec = env.doJSON(http.MethodGet, base+"/runs/"+uuid.New().String(), "")
		assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeRunNotFound)

		rec = env.doJSON(http.MethodPost, base+"/export", `{"format":"json"}`)
		assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeNoResults)
	})

	// 3. Route 1: GET /tracker (unconfigured).
	rec := env.doJSON(http.MethodGet, base+"/tracker", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tracker status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var initState aivis.TrackerState
	if err := json.Unmarshal(rec.Body.Bytes(), &initState); err != nil {
		t.Fatalf("unmarshal initial tracker state: %v", err)
	}
	if initState.Configured || initState.Tracker != nil || len(initState.Capabilities) != 6 {
		t.Fatalf("unexpected initial tracker state: %+v", initState)
	}

	// 4. Route 2: PUT /tracker + DUPLICATE_PROMPT (409).
	putBody := `{
		"target_brand_name": "Acme",
		"target_brand_domain": "acme.io",
		"brand_aliases": ["Acme Cloud"],
		"competitors": [{"name": "RivalCo", "domain": "rival.io"}],
		"engines": ["chatgpt", "gemini"],
		"location_code": 2840,
		"language_code": "en",
		"prompts": [
			{"text": "best b2b observability platform", "topic": "Observability"},
			{"text": "enterprise monitoring tools for saas", "topic": "Observability"}
		]
	}`
	rec = env.doJSON(http.MethodPut, base+"/tracker", putBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /tracker status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var saveRes aivis.SaveTrackerResult
	if err := json.Unmarshal(rec.Body.Bytes(), &saveRes); err != nil {
		t.Fatalf("unmarshal PUT /tracker: %v", err)
	}
	if !saveRes.State.Configured || saveRes.State.Tracker == nil || saveRes.Created != 2 || len(saveRes.State.Prompts) != 2 {
		t.Fatalf("unexpected PUT /tracker result: %+v", saveRes)
	}
	trackerID := saveRes.State.Tracker.ID
	prompt1 := saveRes.State.Prompts[0]
	prompt2 := saveRes.State.Prompts[1]

	// Duplicate prompt edit -> 409 DUPLICATE_PROMPT.
	dupBody, _ := json.Marshal(map[string]any{
		"prompts": []map[string]any{
			{"id": prompt2.ID, "text": prompt1.Text, "topic": "Observability"},
		},
	})
	rec = env.doJSON(http.MethodPut, base+"/tracker", string(dupBody))
	assertAIVisError(t, rec, http.StatusConflict, aivis.CodeDuplicatePrompt)

	// 5. Route 3: POST /prompts/generate (412, 402, 200).
	env.llm.setConfigured(false)
	rec = env.doJSON(http.MethodPost, base+"/prompts/generate", `{"topic":"Observability","location_code":2840,"language_code":"en"}`)
	assertAIVisError(t, rec, http.StatusPreconditionFailed, aivis.CodeProviderNotConfigured)

	env.llm.setConfigured(true)
	rec = env.doJSON(http.MethodPost, base+"/prompts/generate", `{"topic":"Observability","location_code":2840,"language_code":"en","max_cost_usd":0.000001}`)
	assertAIVisError(t, rec, http.StatusPaymentRequired, aivis.CodeCostLimitExceeded)

	rec = env.doJSON(http.MethodPost, base+"/prompts/generate", `{"topic":"Observability","location_code":2840,"language_code":"en","max_cost_usd":0.5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /prompts/generate status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var genRes aivis.GeneratePromptsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &genRes); err != nil {
		t.Fatalf("unmarshal generate result: %v", err)
	}
	if genRes.Topic != "Observability" || len(genRes.Prompts) == 0 {
		t.Fatalf("unexpected generate result: %+v", genRes)
	}

	// 6. Route 4: PATCH /schedule (supports Spec §5.1 time_zone & timeZone, rejects missing enabled / conflicting tz / unknown field).
	rec = env.doJSON(http.MethodPatch, base+"/schedule", `{}`)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodPatch, base+"/schedule", `{"enabled":false,"bogus":true}`)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodPatch, base+"/schedule", `{"enabled":false,"schedule_time":{"hour":6,"minute":30,"time_zone":"UTC","timeZone":"America/New_York"}}`)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodPatch, base+"/schedule", `{"enabled":false,"schedule_interval":"weekly","schedule_time":{"hour":6,"minute":30,"weekday":1,"time_zone":"America/New_York"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /schedule status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var schedRes aivis.SetScheduleResult
	if err := json.Unmarshal(rec.Body.Bytes(), &schedRes); err != nil {
		t.Fatalf("unmarshal PATCH /schedule: %v", err)
	}
	if schedRes.State.Tracker == nil || schedRes.State.Tracker.Enabled {
		t.Fatalf("expected schedule disabled, got %+v", schedRes.State.Tracker)
	}

	// 7. Route 5: POST /prompts/import (text/csv raw body, JSON {"csv":...}, invalid row 400, >1MiB 413, unsupported Content-Type 400).
	rec = env.do(http.MethodPost, base+"/prompts/import", "text/csv; charset=utf-8", "prompt,topic,paused\nbest cloud telemetry tool,Telemetry,false\n", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /prompts/import (text/csv) status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var impCSV aivis.ImportPromptsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &impCSV); err != nil || impCSV.Created != 1 {
		t.Fatalf("unexpected text/csv import result: %+v err=%v", impCSV, err)
	}

	rec = env.doJSON(http.MethodPost, base+"/prompts/import", `{"csv":"prompt,topic,paused\nenterprise log analytics platform,Telemetry,true\n"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /prompts/import (json) status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var impJSON aivis.ImportPromptsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &impJSON); err != nil || impJSON.Created != 1 {
		t.Fatalf("unexpected json import result: %+v err=%v", impJSON, err)
	}

	rec = env.do(http.MethodPost, base+"/prompts/import", "text/csv", "prompt,topic,paused\nbad paused row,Telemetry,maybe\n", true)
	rowErrEnv := assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	if len(rowErrEnv.Errors) != 1 || rowErrEnv.Errors[0].Row != 2 {
		t.Fatalf("expected structured CSV row error for row 2, got %+v", rowErrEnv)
	}

	oversizedCSV := "prompt\n" + strings.Repeat("a", (1<<20)+16)
	rec = env.do(http.MethodPost, base+"/prompts/import", "text/csv", oversizedCSV, true)
	assertAIVisError(t, rec, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")

	rec = env.do(http.MethodPost, base+"/prompts/import", "text/plain", "hello", true)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.do(http.MethodPost, base+"/prompts/import", "text/csv; bad==param", "prompt\nhi\n", true)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodPost, base+"/prompts/import", `{"csv":"prompt\nhi\n","unknown":1}`)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	// 8. Route 6: GET /prompts/export.
	rec = env.doJSON(http.MethodGet, base+"/prompts/export?include_archived=false", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /prompts/export status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("prompts export Content-Type = %q, want text/csv", ct)
	}
	if !strings.Contains(rec.Body.String(), "prompt,topic,paused,branded,has_results") {
		t.Fatalf("prompts export missing CSV header: %s", rec.Body.String())
	}

	// 9. Route 7: POST /estimate.
	rec = env.doJSON(http.MethodPost, base+"/estimate", `{"schedule_interval":"weekly"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /estimate status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var estResp struct {
		Estimate aivis.CostEstimate `json:"estimate"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &estResp); err != nil {
		t.Fatalf("unmarshal POST /estimate: %v", err)
	}
	if estResp.Estimate.PromptCount != 3 || estResp.Estimate.EngineCount != 2 || estResp.Estimate.Observations != 6 || estResp.Estimate.Currency != "USD" {
		t.Fatalf("unexpected cost estimate: %+v", estResp.Estimate)
	}

	// 10. Route 8: POST /runs (412, 402, 201, 409 RUN_IN_PROGRESS with run_id).
	env.dfs.setConfigured(false)
	rec = env.doJSON(http.MethodPost, base+"/runs", `{"max_cost_usd":5.0}`)
	assertAIVisError(t, rec, http.StatusPreconditionFailed, aivis.CodeProviderNotConfigured)

	env.dfs.setConfigured(true)
	rec = env.doJSON(http.MethodPost, base+"/runs", `{"max_cost_usd":0.0001}`)
	assertAIVisError(t, rec, http.StatusPaymentRequired, aivis.CodeCostLimitExceeded)

	rec = env.doJSON(http.MethodPost, base+"/runs", `{"max_cost_usd":5.0}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /runs status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var runCheckRes aivis.RunCheckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &runCheckRes); err != nil {
		t.Fatalf("unmarshal POST /runs: %v", err)
	}
	if runCheckRes.Run.ID == uuid.Nil || runCheckRes.JobID == uuid.Nil {
		t.Fatalf("expected non-nil run & job IDs: %+v", runCheckRes)
	}

	// Second concurrent POST /runs -> 409 RUN_IN_PROGRESS carrying active run_id.
	rec = env.doJSON(http.MethodPost, base+"/runs", `{"max_cost_usd":5.0}`)
	conflictEnv := assertAIVisError(t, rec, http.StatusConflict, aivis.CodeRunInProgress)
	if conflictEnv.RunID != runCheckRes.Run.ID.String() {
		t.Fatalf("409 RUN_IN_PROGRESS run_id = %q, want %q", conflictEnv.RunID, runCheckRes.Run.ID.String())
	}

	// Cancel active run's job so reconciliation finishes it cleanly before seeding completed runs.
	if _, err := env.jobsEngine.Cancel(ctx, runCheckRes.JobID); err != nil {
		t.Fatalf("cancel active job: %v", err)
	}
	if err := env.configSvc.ReconcileActiveRun(ctx, proj.ID); err != nil {
		t.Fatalf("ReconcileActiveRun: %v", err)
	}

	// Seed two finished scheduled runs (previous & current window) for ResultsService routes 9-17.
	now := env.clock.Now()
	_, _ = seedCompletedAIVisRun(t, env.bundle.AIVisRepo, proj.ID, trackerID, prompt1.ID, aivis.RunTriggerScheduled, now.Add(-10*24*time.Hour),
		"RivalCo leads in enterprise monitoring.", "Acme", "acme.io", false, false, true)
	currRun, currObs := seedCompletedAIVisRun(t, env.bundle.AIVisRepo, proj.ID, trackerID, prompt1.ID, aivis.RunTriggerScheduled, now.Add(-2*24*time.Hour),
		"Acme and RivalCo are strong B2B observability platforms.", "Acme", "acme.io", true, true, true)

	// 11. Route 9: GET /runs (+ invalid limit boundary checks).
	rec = env.doJSON(http.MethodGet, base+"/runs?limit=0", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	rec = env.doJSON(http.MethodGet, base+"/runs?limit=101", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodGet, base+"/runs?limit=10", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /runs status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var listRunsResp struct {
		Runs []aivis.RunView `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listRunsResp); err != nil || len(listRunsResp.Runs) < 2 {
		t.Fatalf("unexpected GET /runs response: %+v err=%v", listRunsResp, err)
	}

	// 12. Route 10: GET /runs/{runId}.
	rec = env.doJSON(http.MethodGet, base+"/runs/"+currRun.ID.String(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /runs/{runId} status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var getRunResp struct {
		Run aivis.RunView `json:"run"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &getRunResp); err != nil || getRunResp.Run.ID != currRun.ID {
		t.Fatalf("unexpected GET /runs/{runId}: %+v err=%v", getRunResp, err)
	}

	// 13. Route 11: POST /runs/{runId}/re-evaluate (unknown field 400 + 200 local + 502 EVALUATOR_UNAVAILABLE).
	rec = env.doJSON(http.MethodPost, base+"/runs/"+currRun.ID.String()+"/re-evaluate", `{"unknown":true}`)
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodPost, base+"/runs/"+currRun.ID.String()+"/re-evaluate", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /re-evaluate status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var reEvalResp aivis.ReEvaluateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &reEvalResp); err != nil {
		t.Fatalf("unmarshal /re-evaluate: %v", err)
	}
	if reEvalResp.EvaluatedObservations != 1 || reEvalResp.Meta.EvaluatorMode != config.ModeLocal || reEvalResp.Meta.Degraded {
		t.Fatalf("unexpected /re-evaluate response: %+v", reEvalResp)
	}

	// Remote evaluator returning 500 under fail_closed -> 502 EVALUATOR_UNAVAILABLE.
	failingEvalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"remote evaluator exploded"}`))
	}))
	defer failingEvalSrv.Close()

	failSwapCfg := config.APISwapConfig{
		BaseURL:        failingEvalSrv.URL,
		APIKey:         "test-remote-eval-key",
		TimeoutMS:      2000,
		FallbackPolicy: config.FallbackPolicyFailClosed,
		Capabilities: map[string]config.CapabilitySlotConfig{
			domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
		},
	}
	failReg, err := provider.NewRegistry(failSwapCfg, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
	}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
	if err != nil {
		t.Fatalf("failReg NewRegistry: %v", err)
	}
	failResSvc := aivis.NewResultsService(aivis.ResultsServiceOptions{
		Repo:      env.bundle.AIVisRepo,
		Projects:  aivis.NewProjectContextReaderAdapter(env.projectsSvc, env.ctxSvc),
		Config:    env.configSvc,
		Registry:  failReg,
		ExportDir: env.exportDir,
		Now:       env.clock.Now,
	})
	failHTTP := newTestServer(t, httpserver.Options{
		Registry:     failReg,
		AIVisConfig:  env.configSvc,
		AIVisResults: failResSvc,
	})
	failCookie := exchangeSessionCookie(t, failHTTP.Handler(), failHTTP.BootstrapToken())
	req502 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810"+base+"/runs/"+currRun.ID.String()+"/re-evaluate", strings.NewReader(`{}`))
	req502.Host = "127.0.0.1:7810"
	req502.Header.Set("Content-Type", "application/json")
	req502.AddCookie(failCookie)
	rec502 := httptest.NewRecorder()
	failHTTP.Handler().ServeHTTP(rec502, req502)
	assertAIVisError(t, rec502, http.StatusBadGateway, aivis.CodeEvaluatorUnavailable)

	// Remote content.semantic_processor returning 500 under fail_closed yields bare domain.ErrRemoteUnavailable -> 502 EVALUATOR_UNAVAILABLE.
	semFailSwapCfg := config.APISwapConfig{
		BaseURL:        failingEvalSrv.URL,
		APIKey:         "test-remote-sem-key",
		TimeoutMS:      2000,
		FallbackPolicy: config.FallbackPolicyFailClosed,
		Capabilities: map[string]config.CapabilitySlotConfig{
			domain.CapAIVisibilityEvaluator:    {Mode: config.ModeLocal},
			domain.CapContentSemanticProcessor: {Mode: config.ModeRemoteAPI},
		},
	}
	semFailReg, err := provider.NewRegistry(semFailSwapCfg, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
	}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
	if err != nil {
		t.Fatalf("semFailReg NewRegistry: %v", err)
	}
	semFailResSvc := aivis.NewResultsService(aivis.ResultsServiceOptions{
		Repo:      env.bundle.AIVisRepo,
		Projects:  aivis.NewProjectContextReaderAdapter(env.projectsSvc, env.ctxSvc),
		Config:    env.configSvc,
		Registry:  semFailReg,
		ExportDir: env.exportDir,
		Now:       env.clock.Now,
	})
	semFailHTTP := newTestServer(t, httpserver.Options{
		Registry:     semFailReg,
		AIVisConfig:  env.configSvc,
		AIVisResults: semFailResSvc,
	})
	semFailCookie := exchangeSessionCookie(t, semFailHTTP.Handler(), semFailHTTP.BootstrapToken())
	reqSem502 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810"+base+"/runs/"+currRun.ID.String()+"/re-evaluate", strings.NewReader(`{}`))
	reqSem502.Host = "127.0.0.1:7810"
	reqSem502.Header.Set("Content-Type", "application/json")
	reqSem502.AddCookie(semFailCookie)
	recSem502 := httptest.NewRecorder()
	semFailHTTP.Handler().ServeHTTP(recSem502, reqSem502)
	assertAIVisError(t, recSem502, http.StatusBadGateway, aivis.CodeEvaluatorUnavailable)

	// 14. Route 12: GET /results (400 PROMPT_REQUIRED, invalid limit, invalid engine + 200 happy path).
	rec = env.doJSON(http.MethodGet, base+"/results?include_history=true", "")
	assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodePromptRequired)

	rec = env.doJSON(http.MethodGet, base+"/results?limit=0", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodGet, base+"/results?engines=bogus_engine", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodGet, base+"/results?engines=chatgpt&branded=neutral&limit=25", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /results status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resultsResp aivis.ResultsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resultsResp); err != nil {
		t.Fatalf("unmarshal GET /results: %v", err)
	}
	if resultsResp.RunID == nil || *resultsResp.RunID != currRun.ID || len(resultsResp.Rows) != 1 || len(resultsResp.Summaries) == 0 {
		t.Fatalf("unexpected GET /results response: %+v", resultsResp)
	}

	// 15. Route 13: GET /observations/{observationId}.
	rec = env.doJSON(http.MethodGet, base+"/observations/"+currObs.ID.String()+"?full=false", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /observations/{id} status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var obsResp aivis.AnswerDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &obsResp); err != nil {
		t.Fatalf("unmarshal GET /observations: %v", err)
	}
	if obsResp.Observation.ID != currObs.ID || obsResp.AnswerText == nil || len(obsResp.Sources) != 2 || len(obsResp.Mentions) != 2 {
		t.Fatalf("unexpected GET /observations response: %+v", obsResp)
	}

	// 16. Route 14: GET /sources.
	rec = env.doJSON(http.MethodGet, base+"/sources?group_by=domain&ownership=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sources status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var sourcesResp aivis.SourcesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sourcesResp); err != nil {
		t.Fatalf("unmarshal GET /sources: %v", err)
	}
	if sourcesResp.GroupBy != "domain" || sourcesResp.TotalCount != 2 {
		t.Fatalf("unexpected GET /sources response: %+v", sourcesResp)
	}

	// 17. Route 15: GET /trend (invalid days 400 + 200 verifying 90% coverage gate with failed manual run in current window).
	rec = env.doJSON(http.MethodGet, base+"/trend?days=0", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodGet, base+"/trend?days=14", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodGet, base+"/trend?days=7&branded=neutral", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /trend status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var trendResp aivis.TrendResult
	if err := json.Unmarshal(rec.Body.Bytes(), &trendResp); err != nil {
		t.Fatalf("unmarshal GET /trend: %v", err)
	}
	// Current 7d window includes the cancelled manual run (0/6) plus currRun (1/1) -> <90% answered coverage -> incomplete with suppressed delta.
	if trendResp.Days != 7 || trendResp.Comparison != aivis.ComparisonIncomplete || trendResp.Mentions.Change != nil || trendResp.Citations.Change != nil {
		t.Fatalf("unexpected GET /trend response: %+v", trendResp)
	}

	// 18. Route 16: POST /export (400 EXPORT_SCOPE + 201 without host path leak).
	rec = env.doJSON(http.MethodPost, base+"/export", `{"include_history":true,"format":"json"}`)
	assertAIVisError(t, rec, http.StatusBadRequest, aivis.CodeExportScope)

	rec = env.doJSON(http.MethodPost, base+"/export", `{"run_id":"`+currRun.ID.String()+`","format":"json"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /export status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), env.exportDir) {
		t.Fatalf("POST /export leaked local export directory path in body: %s", rec.Body.String())
	}
	var expMeta aivis.ExportMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &expMeta); err != nil {
		t.Fatalf("unmarshal POST /export: %v", err)
	}
	wantDownloadURL := base + "/exports/" + expMeta.ExportID.String()
	if expMeta.DownloadURL != wantDownloadURL || expMeta.Format != "json" {
		t.Fatalf("unexpected export metadata: %+v (want download_url=%s)", expMeta, wantDownloadURL)
	}

	// 19. Route 17: GET /exports/{exportId} (200 within TTL + 410 EXPORT_EXPIRED after 1h).
	rec = env.doJSON(http.MethodGet, wantDownloadURL, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /exports/{id} status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("export Cache-Control = %q, want private, no-store", cc)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("export X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	var expDoc aivis.ExportJSONDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &expDoc); err != nil || expDoc.ProjectID != proj.ID.String() || len(expDoc.Answers) != 1 {
		t.Fatalf("unexpected export JSON document: %+v err=%v", expDoc, err)
	}

	// Advance clock past 1h TTL -> 410 EXPORT_EXPIRED.
	env.clock.Advance(61 * time.Minute)
	rec = env.doJSON(http.MethodGet, wantDownloadURL, "")
	assertAIVisError(t, rec, http.StatusGone, aivis.CodeExportExpired)
}

func TestHTTPAIVis_GenerateWriteDeadlineAndCSVFormulaSafety(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	release := make(chan struct{})

	env := newAIVisHTTPTestEnv(t, nil)
	env.llm.generateFn = func(ctx context.Context, _, _ string, _ int) (aivis.GeneratedTopic, float64, error) {
		close(entered)
		select {
		case <-release:
			return aivis.GeneratedTopic{
				Name:    "Analytics",
				Prompts: []string{"best b2b product analytics platform"},
			}, 0.004, nil
		case <-ctx.Done():
			return aivis.GeneratedTopic{}, 0, ctx.Err()
		}
	}

	ctx := context.Background()
	dom := "acme.io"
	brand := "@Acme"
	proj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name:      "Acme Analytics",
		BrandName: &brand,
		Domain:    &dom,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Part A: real httptest.NewUnstartedServer with WriteTimeout = 150ms; release LLM after 250ms.
	ts := httptest.NewUnstartedServer(env.server.Handler())
	ts.Config.WriteTimeout = 150 * time.Millisecond
	ts.Start()
	defer ts.Close()

	client := netguard.NewTestClientAllowLoopback().HTTPClient()
	exReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+env.server.BootstrapToken()+`"}`))
	if err != nil {
		t.Fatalf("new exchange request: %v", err)
	}
	exReq.Header.Set("Content-Type", "application/json")
	exResp, err := client.Do(exReq)
	if err != nil {
		t.Fatalf("auth exchange failed: %v", err)
	}
	sessCookie := findCookie(t, exResp.Cookies(), httpserver.SessionCookieName)
	_ = exResp.Body.Close()

	base := "/api/v1/projects/" + proj.ID.String() + "/ai-visibility"

	type respResult struct {
		status int
		body   string
		err    error
	}
	resCh := make(chan respResult, 1)
	go func() {
		req, rErr := http.NewRequest(http.MethodPost, ts.URL+base+"/prompts/generate", strings.NewReader(`{"topic":"Analytics","location_code":2840,"language_code":"en"}`))
		if rErr != nil {
			resCh <- respResult{err: rErr}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(sessCookie)
		resp, doErr := client.Do(req)
		if doErr != nil {
			resCh <- respResult{err: doErr}
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		resCh <- respResult{status: resp.StatusCode, body: string(raw)}
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GeneratePrompts stub to start")
	}

	// Hold open longer than the server's 150ms WriteTimeout before releasing.
	holdTimer := time.NewTimer(250 * time.Millisecond)
	defer holdTimer.Stop()
	<-holdTimer.C
	close(release)

	got := <-resCh
	if got.err != nil {
		t.Fatalf("POST /prompts/generate failed past WriteTimeout: %v", got.err)
	}
	if got.status != http.StatusOK {
		t.Fatalf("POST /prompts/generate status = %d, want 200 (body=%s)", got.status, got.body)
	}
	var genOut aivis.GeneratePromptsResult
	if err := json.Unmarshal([]byte(got.body), &genOut); err != nil || len(genOut.Prompts) != 1 {
		t.Fatalf("unexpected generate output: %+v err=%v", genOut, err)
	}

	// Part B: CSV headers, formula neutralization, and non-UUID exportId rejection.
	saveRes, err := env.configSvc.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: []aivis.PromptPatchItem{
			{
				Text:  `=HYPERLINK("http://evil.example","click")`,
				Topic: ptrStr("  +SUM(1,2)"),
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveTracker formula prompt: %v", err)
	}

	// Prompts CSV export headers + formula neutralization.
	rec := env.doJSON(http.MethodGet, base+"/prompts/export", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /prompts/export status = %d, want 200", rec.Code)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="ai-prompts.csv"` {
		t.Fatalf("prompts export Content-Disposition = %q", cd)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("prompts export X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	pRows, err := csv.NewReader(bytes.NewReader(rec.Body.Bytes())).ReadAll()
	if err != nil || len(pRows) != 2 {
		t.Fatalf("parse prompts CSV rows=%v err=%v", pRows, err)
	}
	if !strings.HasPrefix(pRows[1][0], "'=") {
		t.Fatalf("prompt formula cell not neutralized: %q", pRows[1][0])
	}
	if !strings.HasPrefix(pRows[1][1], "'") || !strings.Contains(pRows[1][1], "+SUM(1,2)") {
		t.Fatalf("topic formula cell not neutralized: %q", pRows[1][1])
	}

	// Seed completed run with formula-leading answer and brand mention, then export CSV.
	seedCompletedAIVisRun(t, env.bundle.AIVisRepo, proj.ID, saveRes.State.Tracker.ID, saveRes.State.Prompts[0].ID,
		aivis.RunTriggerScheduled, env.clock.Now().Add(-time.Hour),
		"-cmd|'/C calc'!A0 mentions @Acme", "@Acme", "acme.io", true, true, false)

	rec = env.doJSON(http.MethodPost, base+"/export", `{"format":"csv"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /export csv status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var csvMeta aivis.ExportMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &csvMeta); err != nil {
		t.Fatalf("unmarshal csv export meta: %v", err)
	}

	rec = env.doJSON(http.MethodGet, csvMeta.DownloadURL, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /exports/{id} csv status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Fatalf("run CSV Content-Type = %q, want text/csv; charset=utf-8", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment; filename=") || !strings.Contains(cd, ".csv") {
		t.Fatalf("run CSV Content-Disposition = %q", cd)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("run CSV X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("run CSV Cache-Control = %q, want private, no-store", cc)
	}
	rawCSV := rec.Body.String()
	wantHeader := "\"run_id\",\"observation_id\",\"prompt\",\"engine\",\"status\",\"collected_at\",\"brand_mentions\",\"citation_urls\",\"answer\"\r\n"
	if !strings.HasPrefix(rawCSV, wantHeader) {
		t.Fatalf("run CSV header mismatch:\ngot:  %q\nwant: %q", rawCSV[:min(len(rawCSV), len(wantHeader)+20)], wantHeader)
	}
	runRows, err := csv.NewReader(strings.NewReader(rawCSV)).ReadAll()
	if err != nil || len(runRows) != 2 {
		t.Fatalf("parse run CSV rows=%v err=%v", runRows, err)
	}
	if !strings.HasPrefix(runRows[1][2], "'=") {
		t.Fatalf("run CSV prompt cell not neutralized: %q", runRows[1][2])
	}
	if !strings.HasPrefix(runRows[1][6], "'@") {
		t.Fatalf("run CSV brand_mentions cell not neutralized: %q", runRows[1][6])
	}
	if !strings.HasPrefix(runRows[1][8], "'-") {
		t.Fatalf("run CSV answer cell not neutralized: %q", runRows[1][8])
	}

	// Non-UUID exportId rejected with 400.
	rec = env.doJSON(http.MethodGet, base+"/exports/not-a-uuid", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.doJSON(http.MethodGet, base+"/exports/..%2Fsecret", "")
	assertAIVisError(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestHTTPAIVis_SSEProgressAndCrossProjectIsolation(t *testing.T) {
	t.Parallel()

	env := newAIVisHTTPTestEnv(t, func(o *httpserver.Options) {
		o.HeartbeatInterval = 5 * time.Second
	})
	ctx := context.Background()

	// Part A: SSE aivis.progress delivery over /api/v1/events.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- env.server.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancelSrv()
		select {
		case sErr := <-serveErrCh:
			if sErr != nil {
				t.Errorf("Serve shutdown error: %v", sErr)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("Serve did not exit within 2s")
		}
	})

	baseURL := "http://" + ln.Addr().String()
	client := netguard.NewTestClientAllowLoopback().HTTPClient()
	client.Timeout = 0

	exReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+env.server.BootstrapToken()+`"}`))
	exReq.Header.Set("Content-Type", "application/json")
	exResp, err := client.Do(exReq)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	sessCookie := findCookie(t, exResp.Cookies(), httpserver.SessionCookieName)
	_ = exResp.Body.Close()

	streamCtx, cancelStream := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelStream()
	sseReq, _ := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL+"/api/v1/events", nil)
	sseReq.AddCookie(sessCookie)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer sseResp.Body.Close()

	reader := bufio.NewReader(sseResp.Body)
	// Wait for initial ": connected" comment so the subscriber is registered before publishing.
	for {
		line, rErr := reader.ReadString('\n')
		if rErr != nil {
			t.Fatalf("reading SSE connected banner: %v", rErr)
		}
		if strings.TrimSpace(line) == ": connected" {
			break
		}
	}

	wantEv := aivis.ProgressEvent{
		ProjectID: uuid.New(),
		RunID:     uuid.New(),
		JobID:     uuid.New(),
		Phase:     aivis.PhaseLateRead,
		Status:    aivis.RunStatusPartial,
		Expected:  12,
		Answered:  10,
		NoAnswer:  1,
		Failed:    1,
		Pending:   0,
		EngineCounts: map[aivis.Engine]aivis.EngineRunCounts{
			aivis.EngineChatGPT:          {Expected: 6, Answered: 5, NoAnswer: 0, Failed: 1, Pending: 0},
			aivis.EngineGoogleAIOverview: {Expected: 6, Answered: 5, NoAnswer: 1, Failed: 0, Pending: 0},
		},
		LateReadRound:      2,
		LateReadDeadlineAt: time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC),
		EvaluatorDegraded:  false,
		UpdatedAt:          time.Date(2026, 11, 24, 11, 30, 0, 0, time.UTC),
	}
	env.broker.Publish(aivis.EventAIVisProgress, wantEv)

	var gotEventName, gotData string
	for {
		line, rErr := reader.ReadString('\n')
		if rErr != nil {
			t.Fatalf("reading SSE aivis.progress frame: %v", rErr)
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "event: ") {
			gotEventName = strings.TrimPrefix(trimmed, "event: ")
		} else if strings.HasPrefix(trimmed, "data: ") {
			gotData = strings.TrimPrefix(trimmed, "data: ")
		} else if trimmed == "" && gotEventName != "" {
			break
		}
	}
	if gotEventName != aivis.EventAIVisProgress {
		t.Fatalf("SSE event = %q, want %q", gotEventName, aivis.EventAIVisProgress)
	}

	var gotEv aivis.ProgressEvent
	if err := json.Unmarshal([]byte(gotData), &gotEv); err != nil {
		t.Fatalf("unmarshal aivis.progress JSON %q: %v", gotData, err)
	}
	if gotEv.ProjectID != wantEv.ProjectID ||
		gotEv.RunID != wantEv.RunID ||
		gotEv.JobID != wantEv.JobID ||
		gotEv.Phase != aivis.PhaseLateRead ||
		gotEv.Status != aivis.RunStatusPartial ||
		gotEv.Expected != 12 ||
		gotEv.Answered != 10 ||
		gotEv.NoAnswer != 1 ||
		gotEv.Failed != 1 ||
		gotEv.Pending != 0 ||
		gotEv.LateReadRound != 2 ||
		len(gotEv.EngineCounts) != 2 {
		t.Fatalf("unexpected SSE aivis.progress payload: %+v", gotEv)
	}

	var rawFields map[string]any
	if err := json.Unmarshal([]byte(gotData), &rawFields); err != nil {
		t.Fatalf("unmarshal raw aivis.progress map: %v", err)
	}
	for _, key := range []string{
		"project_id", "run_id", "job_id", "phase", "status",
		"expected", "answered", "no_answer", "failed", "pending",
		"engine_counts", "late_read_round", "late_read_deadline_at",
		"evaluator_degraded", "updated_at",
	} {
		if _, ok := rawFields[key]; !ok {
			t.Fatalf("aivis.progress missing Spec §5.2 key %q in %s", key, gotData)
		}
	}

	// Part B: Cross-project 404 isolation for runId, promptId, observationId, and exportId.
	domA := "alpha.example.io"
	projA, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{Name: "Alpha", Domain: &domA})
	if err != nil {
		t.Fatalf("create project A: %v", err)
	}
	domB := "beta.example.io"
	projB, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{Name: "Beta", Domain: &domB})
	if err != nil {
		t.Fatalf("create project B: %v", err)
	}

	saveA, err := env.configSvc.SaveTracker(ctx, projA.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: []aivis.PromptPatchItem{{Text: "best b2b workflow automation"}},
	})
	if err != nil {
		t.Fatalf("SaveTracker projA: %v", err)
	}
	promptA := saveA.State.Prompts[0]
	runA, obsA := seedCompletedAIVisRun(t, env.bundle.AIVisRepo, projA.ID, saveA.State.Tracker.ID, promptA.ID,
		aivis.RunTriggerScheduled, env.clock.Now().Add(-time.Hour),
		"Alpha automates enterprise B2B workflows.", "Alpha", domA, true, true, false)

	expA, err := env.resultsSvc.CreateExport(ctx, projA.ID, aivis.ExportInput{
		RunID:  &runA.ID,
		Format: "json",
	})
	if err != nil {
		t.Fatalf("CreateExport projA: %v", err)
	}

	baseB := "/api/v1/projects/" + projB.ID.String() + "/ai-visibility"

	rec := env.doJSON(http.MethodGet, baseB+"/runs/"+runA.ID.String(), "")
	assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeRunNotFound)

	rec = env.doJSON(http.MethodPost, baseB+"/runs/"+runA.ID.String()+"/re-evaluate", `{}`)
	assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeRunNotFound)

	rec = env.doJSON(http.MethodGet, baseB+"/results?run_id="+runA.ID.String(), "")
	assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeRunNotFound)

	rec = env.doJSON(http.MethodGet, baseB+"/results?prompt_id="+promptA.ID.String(), "")
	assertAIVisError(t, rec, http.StatusNotFound, "NOT_FOUND")

	rec = env.doJSON(http.MethodGet, baseB+"/sources?run_id="+runA.ID.String(), "")
	assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeRunNotFound)

	rec = env.doJSON(http.MethodGet, baseB+"/observations/"+obsA.ID.String(), "")
	assertAIVisError(t, rec, http.StatusNotFound, "NOT_FOUND")

	rec = env.doJSON(http.MethodPost, baseB+"/export", `{"run_id":"`+runA.ID.String()+`","format":"json"}`)
	assertAIVisError(t, rec, http.StatusNotFound, aivis.CodeRunNotFound)

	rec = env.doJSON(http.MethodGet, baseB+"/exports/"+expA.ExportID.String(), "")
	assertAIVisError(t, rec, http.StatusNotFound, "NOT_FOUND")
}

func TestHTTPAIVis_PromptGenerateInvalidResponseReturns502InvalidResponse(t *testing.T) {
	t.Parallel()

	env := newAIVisHTTPTestEnv(t, nil)
	ctx := context.Background()

	proj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name:      "MalformedLLM SaaS",
		BrandName: ptrStr("MalformedLLM"),
		Domain:    ptrStr("malformedllm.io"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	env.llm.mu.Lock()
	env.llm.generateFn = func(context.Context, string, string, int) (aivis.GeneratedTopic, float64, error) {
		return aivis.GeneratedTopic{}, 0.002, errors.Join(domain.ErrInvalidResponse, errors.New("decode generated topic prompts JSON: invalid character"))
	}
	env.llm.mu.Unlock()

	base := "/api/v1/projects/" + proj.ID.String() + "/ai-visibility"
	rec := env.doJSON(http.MethodPost, base+"/prompts/generate", `{"topic":"Observability","location_code":2840,"language_code":"en"}`)
	assertAIVisError(t, rec, http.StatusBadGateway, "INVALID_RESPONSE")
}

func ptrStr(s string) *string { return &s }
