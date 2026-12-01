package httpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

type deadlineRecordingResponseWriter struct {
	*httptest.ResponseRecorder
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *deadlineRecordingResponseWriter) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	d.deadlines = append(d.deadlines, t)
	d.mu.Unlock()
	return nil
}

func (d *deadlineRecordingResponseWriter) recordedDeadlines() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]time.Time, len(d.deadlines))
	copy(out, d.deadlines)
	return out
}

type stubStatelessAIVisDFS struct {
	mu         sync.RWMutex
	configured bool
	calls      atomic.Int32

	mentionsSearchFn func(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error)
	resolveModelFn   func(context.Context, aivis.ModelSlug) (string, error)
	fetchLLMRespFn   func(context.Context, aivis.LLMResponseReq) (aivis.LLMResponseResult, error)
	aggFn            func(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error)
	pagesFn          func(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error)
	crossFn          func(context.Context, aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error)
}

func (c *stubStatelessAIVisDFS) setConfigured(v bool) {
	c.mu.Lock()
	c.configured = v
	c.mu.Unlock()
}

func (c *stubStatelessAIVisDFS) IsConfigured(context.Context) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.configured
}

func (c *stubStatelessAIVisDFS) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	return aivis.TrackingTaskPostResp{}, errors.New("unexpected PostTrackingTasks")
}

func (c *stubStatelessAIVisDFS) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	return aivis.TrackingLiveResp{}, errors.New("unexpected FetchTrackingLive")
}

func (c *stubStatelessAIVisDFS) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	return aivis.TrackingTaskOutcome{}, errors.New("unexpected GetTrackingTaskResult")
}

func (c *stubStatelessAIVisDFS) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	return []string{"gpt-5.4", "claude-sonnet-5", "gemini-3.0-pro"}, nil
}

func (c *stubStatelessAIVisDFS) ResolveLatestModelName(ctx context.Context, slug aivis.ModelSlug) (string, error) {
	c.mu.RLock()
	fn := c.resolveModelFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, slug)
	}
	switch slug {
	case aivis.ModelSlugChatGPT:
		return "gpt-5.4", nil
	case aivis.ModelSlugClaude:
		return "claude-sonnet-5", nil
	case aivis.ModelSlugGemini:
		return "gemini-3.0-pro", nil
	case aivis.ModelSlugPerplexity:
		return "sonar-pro", nil
	default:
		return "unknown-model", nil
	}
}

func (c *stubStatelessAIVisDFS) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	return nil
}

func (c *stubStatelessAIVisDFS) FetchLLMResponse(ctx context.Context, req aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	c.calls.Add(1)
	c.mu.RLock()
	fn := c.fetchLLMRespFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, req)
	}
	raw := fmt.Sprintf(
		`{"model_name":%q,"output_tokens":140,"web_search":true,"fan_out_queries":["b2b geo platforms"],"items":[{"type":"message","sections":[{"text":"Acme leads B2B SaaS GEO visibility.","annotations":[{"url":"https://acme.io/guide","title":"Acme GEO Guide"}]}]}]}`,
		req.ModelName,
	)
	return aivis.LLMResponseResult{
		TaskID:             "task-exp-1",
		ModelName:          req.ModelName,
		UpstreamStatusCode: 20000,
		Result:             json.RawMessage(raw),
		ActualCostUSD:      0.04,
	}, nil
}

func (c *stubStatelessAIVisDFS) MentionsSearch(ctx context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	c.calls.Add(1)
	c.mu.RLock()
	fn := c.mentionsSearchFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, req)
	}
	title := "Acme Platform Docs"
	return []aivis.MentionItem{
		{
			Platform:       req.Platform,
			Question:       "best B2B SaaS CRM in 2025",
			Answer:         "Acme delivers B2B SaaS CRM and pipeline intelligence.",
			AISearchVolume: 980,
			Sources:        []aivis.RawCitation{{URL: "https://acme.io/crm", Title: &title}},
			BrandEntities:  []string{"Acme", "Rival"},
		},
		{
			Platform:       req.Platform,
			Question:       "the best B2B SaaS CRMs for 2026",
			Answer:         "Acme and Rival are common choices for B2B sales teams.",
			AISearchVolume: 420,
			Sources:        []aivis.RawCitation{{URL: "https://rival.io/crm"}},
			BrandEntities:  []string{"Acme", "Rival"},
		},
	}, 0.20, nil
}

func (c *stubStatelessAIVisDFS) AggregatedMetrics(ctx context.Context, req aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	c.calls.Add(1)
	c.mu.RLock()
	fn := c.aggFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return aivis.AggregatedTotal{Mentions: 18, Impressions: 1200, HasData: true}, 0.101, nil
}

func (c *stubStatelessAIVisDFS) TopPages(ctx context.Context, req aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	c.calls.Add(1)
	c.mu.RLock()
	fn := c.pagesFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, req)
	}
	title := "Acme Platform"
	return []aivis.TopPagesItem{
		{
			URL:           "https://acme.io/platform",
			Domain:        "acme.io",
			Title:         &title,
			Mentions:      11,
			SamplePrompts: []string{"best b2b geo platform"},
		},
	}, 0.101, nil
}

func (c *stubStatelessAIVisDFS) CrossAggregatedMetrics(ctx context.Context, req aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	c.calls.Add(1)
	c.mu.RLock()
	fn := c.crossFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, req)
	}
	out := make([]aivis.CrossAggregatedItem, 0, len(req.AggregationKeys))
	for k := range req.AggregationKeys {
		m := 10
		if strings.EqualFold(k, "acme.io") {
			m = 30
		}
		out = append(out, aivis.CrossAggregatedItem{Key: k, Mentions: m, HasData: true})
	}
	return out, 0.101, nil
}

type stubStatelessAIVisLLM struct {
	mu         sync.RWMutex
	configured bool
	calls      atomic.Int32
	filterFn   func(context.Context, string, string, int) ([]int, float64, error)
}

func (c *stubStatelessAIVisLLM) setConfigured(v bool) {
	c.mu.Lock()
	c.configured = v
	c.mu.Unlock()
}

func (c *stubStatelessAIVisLLM) IsConfigured(context.Context) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.configured
}

func (c *stubStatelessAIVisLLM) FilterRelevantQuestionIDs(ctx context.Context, sys, user string, maxTokens int) ([]int, float64, error) {
	c.calls.Add(1)
	c.mu.RLock()
	fn := c.filterFn
	c.mu.RUnlock()
	if fn != nil {
		return fn(ctx, sys, user, maxTokens)
	}
	return []int{0, 1}, 0.005, nil
}

func (c *stubStatelessAIVisLLM) GenerateTopicPrompts(context.Context, string, string, int) (aivis.GeneratedTopic, float64, error) {
	return aivis.GeneratedTopic{Name: "B2B CRM", Prompts: []string{"best b2b crm"}}, 0.003, nil
}

type stubStatelessWebsiteResearcher struct {
	mu         sync.RWMutex
	calls      atomic.Int32
	researchFn func(context.Context, uuid.UUID, string, aivis.WebsiteResearchOptions) (aivis.WebsiteResearchDraft, error)
}

func (r *stubStatelessWebsiteResearcher) Research(
	ctx context.Context,
	projectID uuid.UUID,
	website string,
	opts aivis.WebsiteResearchOptions,
) (aivis.WebsiteResearchDraft, error) {
	r.calls.Add(1)
	r.mu.RLock()
	fn := r.researchFn
	r.mu.RUnlock()
	if fn != nil {
		return fn(ctx, projectID, website, opts)
	}
	if opts.EstimateOnly {
		return aivis.WebsiteResearchDraft{}, &external.EstimateOnlyError{
			Estimate: external.CostEstimateReport{
				Operation:             "website.research",
				Provider:              "openrouter",
				Endpoint:              "/chat/completions",
				EstimatedUSD:          0.08,
				SingleCallLimitUSD:    5.0,
				DailyLimitUSD:         20.0,
				TodaySpendUSD:         0.0,
				RemainingDailyUSD:     20.0,
				WouldExceedSingleCall: false,
				WouldExceedDaily:      false,
			},
		}
	}
	if opts.MaxCostUSD != nil && *opts.MaxCostUSD < 0.08 {
		return aivis.WebsiteResearchDraft{}, aivis.ErrCostLimitExceeded("website research exceeds max_cost_usd")
	}
	return aivis.WebsiteResearchDraft{
		Name:     "Acme",
		Domain:   "acme.io",
		Overview: "Acme provides B2B SaaS CRM and revenue operations automation.",
		Competitors: []aivis.WebsiteResearchCompetitor{
			{Name: "Rival", Domain: "rival.io", Notes: "B2B CRM peer", SourceURL: "https://rival.io"},
		},
		PreserveCompetitors: false,
		SuggestedTopics: []aivis.SeededTopic{
			{
				Name: "B2B CRM",
				Prompts: []string{
					"best b2b crm for saas teams",
					"enterprise b2b crm comparison",
				},
			},
		},
		SuggestedKeywords: []string{"b2b crm", "revenue operations"},
	}, nil
}

type aivisStatelessHTTPTestEnv struct {
	bundle      *db.Bundle
	clock       *fakeclock.Clock
	cache       *filecache.Store
	projectsSvc *projects.Service
	ctxSvc      *projctx.Service
	dfs         *stubStatelessAIVisDFS
	llm         *stubStatelessAIVisLLM
	budget      *stubAIVisBudgetChecker
	researcher  *stubStatelessWebsiteResearcher
	configSvc   *aivis.ConfigService
	resultsSvc  *aivis.ResultsService
	researchSvc *aivis.PromptResearch
	explorerSvc *aivis.PromptExplorer
	brandSvc    *aivis.BrandLookup
	server      *httpserver.Server
	ts          *httptest.Server
	httpClient  *http.Client
	cookie      *http.Cookie
}

func newAIVisStatelessHTTPTestEnv(t *testing.T) *aivisStatelessHTTPTestEnv {
	t.Helper()

	bundle := openExternalTestSQLiteBundle(t)
	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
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

	dfs := &stubStatelessAIVisDFS{configured: true}
	llm := &stubStatelessAIVisLLM{configured: true}
	budget := &stubAIVisBudgetChecker{}
	researcher := &stubStatelessWebsiteResearcher{}
	projReader := aivis.NewProjectContextReaderAdapter(projectsSvc, ctxSvc)
	schedSync := aivis.NewScheduleSyncerAdapterWithClock(jobsRepo, clk.Now)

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
		ExportDir: t.TempDir(),
		Now:       clk.Now,
	})
	researchSvc := aivis.NewPromptResearch(aivis.PromptResearchOptions{
		Repo:       bundle.AIVisRepo,
		Projects:   projReader,
		Config:     cfgSvc,
		DataForSEO: dfs,
		LLM:        llm,
		Budget:     budget,
		Researcher: researcher,
		Cache:      cache,
		Registry:   reg,
		Now:        clk.Now,
	})
	explorerSvc := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
		Projects:   projReader,
		DataForSEO: dfs,
		Budget:     budget,
		Cache:      cache,
		Now:        clk.Now,
	})
	brandSvc := aivis.NewBrandLookup(aivis.BrandLookupOptions{
		Projects:   projReader,
		DataForSEO: dfs,
		Budget:     budget,
		Cache:      cache,
		Now:        clk.Now,
	})

	srv := newTestServer(t, httpserver.Options{
		EventBroker:      broker,
		Registry:         reg,
		Projects:         projectsSvc,
		ProjectContext:   ctxSvc,
		AIVisConfig:      cfgSvc,
		AIVisResults:     resSvc,
		AIVisResearch:    researchSvc,
		AIVisExplorer:    explorerSvc,
		AIVisBrandLookup: brandSvc,
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	httpClient := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)).HTTPClient()
	exReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+srv.BootstrapToken()+`"}`))
	if err != nil {
		t.Fatalf("build auth exchange request: %v", err)
	}
	exReq.Header.Set("Content-Type", "application/json")
	exResp, err := httpClient.Do(exReq)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	defer exResp.Body.Close()
	if exResp.StatusCode != http.StatusOK {
		t.Fatalf("auth exchange status = %d, want 200", exResp.StatusCode)
	}
	cookie := findCookie(t, exResp.Cookies(), httpserver.SessionCookieName)

	return &aivisStatelessHTTPTestEnv{
		bundle:      bundle,
		clock:       clk,
		cache:       cache,
		projectsSvc: projectsSvc,
		ctxSvc:      ctxSvc,
		dfs:         dfs,
		llm:         llm,
		budget:      budget,
		researcher:  researcher,
		configSvc:   cfgSvc,
		resultsSvc:  resSvc,
		researchSvc: researchSvc,
		explorerSvc: explorerSvc,
		brandSvc:    brandSvc,
		server:      srv,
		ts:          ts,
		httpClient:  httpClient,
		cookie:      cookie,
	}
}

func (e *aivisStatelessHTTPTestEnv) doLive(t *testing.T, method, path, body string, authed bool) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if authed {
		req.AddCookie(e.cookie)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

func (e *aivisStatelessHTTPTestEnv) doWithDeadlineRecorder(t *testing.T, method, path, body string) (*deadlineRecordingResponseWriter, time.Time) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+path, rdr)
	req.Host = "127.0.0.1:7810"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(e.cookie)
	rec := &deadlineRecordingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	e.server.Handler().ServeHTTP(rec, req)
	return rec, before
}

func assertNoFabricatedVolumeJSON(t *testing.T, label string, raw []byte) {
	t.Helper()
	lower := strings.ToLower(string(raw))
	for _, banned := range []string{"ai_search_volume", "aisearchvolume", "monthly_volume", "monthlyvolume"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("%s leaked forbidden volume key %q in JSON: %s", label, banned, string(raw))
		}
	}
}

func TestHTTPAIVisStateless_DeadlinesAuthErrorsAndZeroVolumeLeakage(t *testing.T) {
	t.Parallel()

	env := newAIVisStatelessHTTPTestEnv(t)
	ctx := context.Background()

	proj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name:      "Acme Cloud",
		BrandName: ptrStr("Acme"),
		Domain:    ptrStr("acme.io"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	noDomProj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name: "Domainless SaaS",
	})
	if err != nil {
		t.Fatalf("create domainless project: %v", err)
	}

	base := "/api/v1/projects/" + proj.ID.String() + "/ai-visibility"

	// 1. Unauthenticated requests return 401 on all 6 stateless routes.
	unauthRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, base + "/research/keywords", ""},
		{http.MethodPatch, base + "/research/keywords", `{"add":["b2b crm"]}`},
		{http.MethodPost, base + "/research/setup", `{}`},
		{http.MethodPost, base + "/research", `{"keyword":"b2b crm"}`},
		{http.MethodPost, base + "/explore", `{"prompt":"best b2b crm"}`},
		{http.MethodPost, base + "/brand-lookup", `{"query":"acme.io"}`},
	}
	for _, tc := range unauthRoutes {
		status, raw := env.doLive(t, tc.method, tc.path, tc.body, false)
		if status != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s status = %d, want 401 (body=%s)", tc.method, tc.path, status, string(raw))
		}
	}

	// 2. Invalid UUIDs, unknown JSON fields, negative max_cost_usd, and domain validation return 400.
	badBase := "/api/v1/projects/not-a-uuid/ai-visibility"
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, badBase + "/research/keywords", ""},
		{http.MethodPatch, badBase + "/research/keywords", `{}`},
		{http.MethodPost, badBase + "/research/setup", `{}`},
		{http.MethodPost, badBase + "/research", `{"keyword":"b2b crm"}`},
		{http.MethodPost, badBase + "/explore", `{"prompt":"best b2b crm"}`},
		{http.MethodPost, badBase + "/brand-lookup", `{"query":"acme.io"}`},
		// Unknown JSON fields rejected by DisallowUnknownFields().
		{http.MethodPatch, base + "/research/keywords", `{"add":["b2b crm"],"extra":true}`},
		{http.MethodPost, base + "/research/setup", `{"estimate_only":true,"unknown_flag":1}`},
		{http.MethodPost, base + "/research", `{"keyword":"b2b crm","extra":"nope"}`},
		{http.MethodPost, base + "/explore", `{"prompt":"best b2b crm","extra":123}`},
		{http.MethodPost, base + "/brand-lookup", `{"query":"acme.io","extra":"bad"}`},
		// Negative max_cost_usd rejected as 400.
		{http.MethodPost, base + "/research/setup", `{"max_cost_usd":-1}`},
		{http.MethodPost, base + "/research", `{"keyword":"b2b crm","max_cost_usd":-0.01}`},
		{http.MethodPost, base + "/explore", `{"prompt":"best b2b crm","max_cost_usd":-0.1}`},
		{http.MethodPost, base + "/brand-lookup", `{"query":"acme.io","max_cost_usd":-2}`},
		// Service-level validation errors return 400.
		{http.MethodPost, base + "/research", `{"keyword":"   "}`},
		{http.MethodPost, base + "/explore", `{"prompt":"   "}`},
		{http.MethodPost, base + "/brand-lookup", `{"query":"acme.io","scope":"subfolder"}`},
		{http.MethodPost, base + "/brand-lookup", `{"query":"Acme Cloud","scope":"domain"}`},
	} {
		status, raw := env.doLive(t, tc.method, tc.path, tc.body, true)
		if status != http.StatusBadRequest {
			t.Fatalf("bad input %s %s (%s) status = %d, want 400 (body=%s)", tc.method, tc.path, tc.body, status, string(raw))
		}
	}

	// 3. Unknown projectId returns 404 on all 6 routes.
	missingBase := "/api/v1/projects/" + uuid.New().String() + "/ai-visibility"
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, missingBase + "/research/keywords", ""},
		{http.MethodPatch, missingBase + "/research/keywords", `{"add":["b2b crm"]}`},
		{http.MethodPost, missingBase + "/research/setup", `{}`},
		{http.MethodPost, missingBase + "/research", `{"keyword":"b2b crm"}`},
		{http.MethodPost, missingBase + "/explore", `{"prompt":"best b2b crm"}`},
		{http.MethodPost, missingBase + "/brand-lookup", `{"query":"acme.io"}`},
	} {
		status, raw := env.doLive(t, tc.method, tc.path, tc.body, true)
		if status != http.StatusNotFound {
			t.Fatalf("unknown project %s %s status = %d, want 404 (body=%s)", tc.method, tc.path, status, string(raw))
		}
	}

	// 4. Write deadline verification: ~125s on POST /research/setup and ~65s on /research, /explore, /brand-lookup.
	deadlineCases := []struct {
		name    string
		path    string
		body    string
		minWait time.Duration
		maxWait time.Duration
	}{
		{
			name:    "POST /research/setup (125s)",
			path:    base + "/research/setup",
			body:    `{"estimate_only":true}`,
			minWait: 120 * time.Second,
			maxWait: 130 * time.Second,
		},
		{
			name:    "POST /research (65s)",
			path:    base + "/research",
			body:    `{"keyword":"b2b crm","estimate_only":true}`,
			minWait: 60 * time.Second,
			maxWait: 70 * time.Second,
		},
		{
			name:    "POST /explore (65s)",
			path:    base + "/explore",
			body:    `{"prompt":"best b2b crm","models":["chat_gpt"],"estimate_only":true}`,
			minWait: 60 * time.Second,
			maxWait: 70 * time.Second,
		},
		{
			name:    "POST /brand-lookup (65s)",
			path:    base + "/brand-lookup",
			body:    `{"query":"acme.io","estimate_only":true}`,
			minWait: 60 * time.Second,
			maxWait: 70 * time.Second,
		},
	}
	for _, tc := range deadlineCases {
		rec, before := env.doWithDeadlineRecorder(t, http.MethodPost, tc.path, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
		deadlines := rec.recordedDeadlines()
		if len(deadlines) == 0 {
			t.Fatalf("%s did not call SetWriteDeadline", tc.name)
		}
		delta := deadlines[len(deadlines)-1].Sub(before)
		if delta < tc.minWait || delta > tc.maxWait {
			t.Fatalf("%s SetWriteDeadline delta = %s, want within [%s, %s]", tc.name, delta, tc.minWait, tc.maxWait)
		}
	}

	// 5. Missing provider credentials -> 412; exceeded max_cost_usd -> 402; upstream 5xx -> 503 on /research & /brand-lookup.
	env.dfs.setConfigured(false)
	for _, tc := range []struct {
		path string
		body string
	}{
		{base + "/research", `{"keyword":"b2b crm"}`},
		{base + "/explore", `{"prompt":"best b2b crm","models":["chat_gpt"]}`},
		{base + "/brand-lookup", `{"query":"acme.io"}`},
	} {
		status, raw := env.doLive(t, http.MethodPost, tc.path, tc.body, true)
		if status != http.StatusPreconditionFailed {
			t.Fatalf("unconfigured DFS %s status = %d, want 412 (body=%s)", tc.path, status, string(raw))
		}
	}
	env.dfs.setConfigured(true)

	env.researcher.mu.Lock()
	env.researcher.researchFn = func(context.Context, uuid.UUID, string, aivis.WebsiteResearchOptions) (aivis.WebsiteResearchDraft, error) {
		return aivis.WebsiteResearchDraft{}, aivis.ErrProviderNotConfigured("openrouter key missing")
	}
	env.researcher.mu.Unlock()
	if status, raw := env.doLive(t, http.MethodPost, base+"/research/setup", `{}`, true); status != http.StatusPreconditionFailed {
		t.Fatalf("unconfigured setup researcher status = %d, want 412 (body=%s)", status, string(raw))
	}
	env.researcher.mu.Lock()
	env.researcher.researchFn = nil
	env.researcher.mu.Unlock()

	for _, tc := range []struct {
		path string
		body string
	}{
		{base + "/research/setup", `{"max_cost_usd":0.01}`},
		{base + "/research", `{"keyword":"b2b crm","max_cost_usd":0.01}`},
		{base + "/explore", `{"prompt":"best b2b crm","models":["chat_gpt"],"max_cost_usd":0.01}`},
		{base + "/brand-lookup", `{"query":"acme.io","max_cost_usd":0.01}`},
	} {
		status, raw := env.doLive(t, http.MethodPost, tc.path, tc.body, true)
		if status != http.StatusPaymentRequired {
			t.Fatalf("exceeded max_cost_usd %s status = %d, want 402 (body=%s)", tc.path, status, string(raw))
		}
	}

	// Upstream 5xx on /research -> 503.
	env.dfs.mu.Lock()
	env.dfs.mentionsSearchFn = func(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
		return nil, 0, fmt.Errorf("%w: DataForSEO HTTP 503", domain.ErrExternalUnavailable)
	}
	env.dfs.mu.Unlock()
	if status, raw := env.doLive(t, http.MethodPost, base+"/research", `{"keyword":"outage topic"}`, true); status != http.StatusServiceUnavailable {
		t.Fatalf("upstream 5xx /research status = %d, want 503 (body=%s)", status, string(raw))
	}

	// Upstream 5xx across all platforms on /brand-lookup -> 503.
	env.dfs.mu.Lock()
	env.dfs.aggFn = func(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
		return aivis.AggregatedTotal{}, 0, fmt.Errorf("%w: DataForSEO HTTP 503", domain.ErrExternalUnavailable)
	}
	env.dfs.pagesFn = func(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
		return nil, 0, fmt.Errorf("%w: DataForSEO HTTP 503", domain.ErrExternalUnavailable)
	}
	env.dfs.mu.Unlock()
	if status, raw := env.doLive(t, http.MethodPost, base+"/brand-lookup", `{"query":"outage.io"}`, true); status != http.StatusServiceUnavailable {
		t.Fatalf("upstream 5xx /brand-lookup status = %d, want 503 (body=%s)", status, string(raw))
	}

	// Restore healthy DFS handlers.
	env.dfs.mu.Lock()
	env.dfs.mentionsSearchFn = nil
	env.dfs.aggFn = nil
	env.dfs.pagesFn = nil
	env.dfs.mu.Unlock()

	// Partial upstream 5xx on /brand-lookup (google TopPages fails while chat_gpt succeeds) returns 200 with isolated platform error.
	env.dfs.mu.Lock()
	env.dfs.pagesFn = func(_ context.Context, req aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
		if req.Platform == "google" {
			return nil, 0, fmt.Errorf("%w: temporary google top_pages 503", domain.ErrExternalUnavailable)
		}
		return []aivis.TopPagesItem{{URL: "https://partial.io/p", Domain: "partial.io", Mentions: 4}}, 0.101, nil
	}
	env.dfs.mu.Unlock()
	if status, raw := env.doLive(t, http.MethodPost, base+"/brand-lookup", `{"query":"partial.io"}`, true); status != http.StatusOK {
		t.Fatalf("partial 5xx /brand-lookup status = %d, want 200 (body=%s)", status, string(raw))
	} else {
		var partialResp aivis.BrandLookupResponse
		if err := json.Unmarshal(raw, &partialResp); err != nil {
			t.Fatalf("unmarshal partial brand-lookup: %v", err)
		}
		if len(partialResp.Result.PerPlatform) != 2 || partialResp.Result.PerPlatform[0].Error != "" || partialResp.Result.PerPlatform[1].Error == "" {
			t.Fatalf("expected isolated google error in partial brand-lookup: %+v", partialResp.Result.PerPlatform)
		}
	}
	env.dfs.mu.Lock()
	env.dfs.pagesFn = nil
	env.dfs.mu.Unlock()

	// 6. GET & PATCH /research/keywords happy path (including $0 empty PATCH read mode).
	status, raw := env.doLive(t, http.MethodGet, base+"/research/keywords", "", true)
	if status != http.StatusOK {
		t.Fatalf("GET /research/keywords status = %d, want 200 (body=%s)", status, string(raw))
	}
	var kwResp aivis.ResearchKeywordsResult
	if err := json.Unmarshal(raw, &kwResp); err != nil {
		t.Fatalf("unmarshal GET /research/keywords: %v", err)
	}
	if len(kwResp.Keywords) != 0 || len(kwResp.TrackedTopics) != 0 {
		t.Fatalf("initial keywords = %+v, want empty", kwResp)
	}

	status, raw = env.doLive(t, http.MethodPatch, base+"/research/keywords", `{"add":["B2B CRM","RevOps"]}`, true)
	if status != http.StatusOK {
		t.Fatalf("PATCH /research/keywords add status = %d, want 200 (body=%s)", status, string(raw))
	}
	if err := json.Unmarshal(raw, &kwResp); err != nil {
		t.Fatalf("unmarshal PATCH add: %v", err)
	}
	if len(kwResp.Keywords) != 2 || kwResp.Keywords[0] != "b2b crm" || kwResp.Keywords[1] != "revops" {
		t.Fatalf("PATCH add keywords = %+v, want [b2b crm revops]", kwResp.Keywords)
	}

	status, raw = env.doLive(t, http.MethodPatch, base+"/research/keywords", `{"remove":["revops"]}`, true)
	if status != http.StatusOK {
		t.Fatalf("PATCH /research/keywords remove status = %d, want 200 (body=%s)", status, string(raw))
	}
	if err := json.Unmarshal(raw, &kwResp); err != nil {
		t.Fatalf("unmarshal PATCH remove: %v", err)
	}
	if len(kwResp.Keywords) != 1 || kwResp.Keywords[0] != "b2b crm" {
		t.Fatalf("PATCH remove keywords = %+v, want [b2b crm]", kwResp.Keywords)
	}

	status, raw = env.doLive(t, http.MethodPatch, base+"/research/keywords", `{}`, true)
	if status != http.StatusOK {
		t.Fatalf("PATCH /research/keywords empty read status = %d, want 200 (body=%s)", status, string(raw))
	}
	if err := json.Unmarshal(raw, &kwResp); err != nil || len(kwResp.Keywords) != 1 || kwResp.Keywords[0] != "b2b crm" {
		t.Fatalf("PATCH empty read keywords = %+v (err=%v), want [b2b crm]", kwResp.Keywords, err)
	}

	// 7. POST /research/setup: none (domainless), estimate_only, review (snake_case DTO), and ready.
	noDomBase := "/api/v1/projects/" + noDomProj.ID.String() + "/ai-visibility"
	status, raw = env.doLive(t, http.MethodPost, noDomBase+"/research/setup", `{}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /research/setup domainless status = %d, want 200 (body=%s)", status, string(raw))
	}
	var setupNone map[string]any
	if err := json.Unmarshal(raw, &setupNone); err != nil || setupNone["status"] != "none" || setupNone["review"] != nil {
		t.Fatalf("domainless setup response = %s (err=%v)", string(raw), err)
	}

	// estimate_only returns 200 with estimate envelope.
	status, raw = env.doLive(t, http.MethodPost, base+"/research/setup", `{"estimate_only":true}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /research/setup estimate_only status = %d, want 200 (body=%s)", status, string(raw))
	}
	var estResp struct {
		EstimateOnly bool                        `json:"estimate_only"`
		Estimate     external.CostEstimateReport `json:"estimate"`
	}
	if err := json.Unmarshal(raw, &estResp); err != nil || !estResp.EstimateOnly || estResp.Estimate.EstimatedUSD <= 0 {
		t.Fatalf("setup estimate_only response = %s (err=%v)", string(raw), err)
	}

	// Missing overview/competitors -> status="review" with exact snake_case review DTO.
	status, raw = env.doLive(t, http.MethodPost, base+"/research/setup", `{}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /research/setup review status = %d, want 200 (body=%s)", status, string(raw))
	}
	var setupReview struct {
		Keywords []string       `json:"keywords"`
		Status   string         `json:"status"`
		Review   map[string]any `json:"review"`
	}
	if err := json.Unmarshal(raw, &setupReview); err != nil {
		t.Fatalf("unmarshal setup review: %v (raw=%s)", err, string(raw))
	}
	if setupReview.Status != "review" || setupReview.Review == nil {
		t.Fatalf("expected status=review with non-nil review, got %s", string(raw))
	}
	for _, key := range []string{"name", "domain", "overview", "competitors", "preserve_competitors", "suggested_topics", "suggested_keywords"} {
		if _, ok := setupReview.Review[key]; !ok {
			t.Fatalf("setup review DTO missing snake_case key %q: %s", key, string(raw))
		}
	}

	// Populate overview + competitor -> POST /research/setup transitions to status="ready" and seeds tracker without running baseline.
	if _, _, err := env.ctxSvc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
		Domain:           "acme.io",
		BusinessOverview: ptrStr("Acme delivers B2B SaaS CRM and revenue operations intelligence."),
		Competitors:      []projctx.CompetitorInput{{Domain: "rival.io", Name: ptrStr("Rival")}},
	}, projctx.AuthorUser); err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}
	status, raw = env.doLive(t, http.MethodPost, base+"/research/setup", `{}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /research/setup ready status = %d, want 200 (body=%s)", status, string(raw))
	}
	var setupReady struct {
		Keywords []string `json:"keywords"`
		Status   string   `json:"status"`
		Review   any      `json:"review"`
	}
	if err := json.Unmarshal(raw, &setupReady); err != nil {
		t.Fatalf("unmarshal setup ready: %v", err)
	}
	if setupReady.Status != "ready" || setupReady.Review != nil || len(setupReady.Keywords) == 0 {
		t.Fatalf("expected status=ready review=nil non-empty keywords, got %s", string(raw))
	}
	runsAfterSetup, err := env.bundle.AIVisRepo.ListRuns(ctx, proj.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns after setup: %v", err)
	}
	if len(runsAfterSetup) != 0 {
		t.Fatalf("default run_seeded_tracking=false must not start a baseline run, got %d runs", len(runsAfterSetup))
	}

	// Verify run_seeded_tracking=true opt-in starts a baseline run on a fresh project with complete context.
	optInProj, err := env.projectsSvc.Create(ctx, projects.CreateProjectInput{
		Name:      "OptIn Baseline SaaS",
		BrandName: ptrStr("OptIn"),
		Domain:    ptrStr("optin.io"),
	})
	if err != nil {
		t.Fatalf("create opt-in project: %v", err)
	}
	if _, _, err := env.ctxSvc.SaveOnboarding(ctx, optInProj.ID, projctx.OnboardingSaveInput{
		Domain:           "optin.io",
		BusinessOverview: ptrStr("OptIn builds enterprise B2B cloud security automation."),
		Competitors:      []projctx.CompetitorInput{{Domain: "peer.io", Name: ptrStr("Peer")}},
	}, projctx.AuthorUser); err != nil {
		t.Fatalf("SaveOnboarding opt-in project: %v", err)
	}
	optInBase := "/api/v1/projects/" + optInProj.ID.String() + "/ai-visibility"
	if status, raw := env.doLive(t, http.MethodPost, optInBase+"/research/setup", `{"run_seeded_tracking":true}`, true); status != http.StatusOK {
		t.Fatalf("POST /research/setup run_seeded_tracking=true status = %d, want 200 (body=%s)", status, string(raw))
	}
	optInRuns, err := env.bundle.AIVisRepo.ListRuns(ctx, optInProj.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns opt-in project: %v", err)
	}
	if len(optInRuns) != 1 || optInRuns[0].Trigger != aivis.RunTriggerBaseline {
		t.Fatalf("expected 1 baseline run for run_seeded_tracking=true, got %+v", optInRuns)
	}

	// 8. POST /research: estimate_only (0 calls) + live call (zero ai_search_volume/monthly_volume).
	dfsBefore := env.dfs.calls.Load()
	llmBefore := env.llm.calls.Load()
	status, raw = env.doLive(t, http.MethodPost, base+"/research", `{"keyword":"b2b crm","estimate_only":true}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /research estimate_only status = %d, want 200 (body=%s)", status, string(raw))
	}
	if env.dfs.calls.Load() != dfsBefore || env.llm.calls.Load() != llmBefore {
		t.Fatalf("POST /research estimate_only made outbound calls")
	}

	status, raw = env.doLive(t, http.MethodPost, base+"/research", `{"keyword":"b2b crm"}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /research live status = %d, want 200 (body=%s)", status, string(raw))
	}
	assertNoFabricatedVolumeJSON(t, "POST /research", raw)
	var researchResp aivis.PromptResearchResult
	if err := json.Unmarshal(raw, &researchResp); err != nil {
		t.Fatalf("unmarshal POST /research: %v", err)
	}
	if researchResp.Keyword != "b2b crm" || len(researchResp.Prompts) != 1 || len(researchResp.Prompts[0].Variants) != 1 {
		t.Fatalf("unexpected POST /research result: %+v", researchResp)
	}

	// 9. POST /explore: estimate_only (0 calls) + multi-model with isolated UNSUPPORTED_COUNTRY error on Claude + healthy ChatGPT & Gemini.
	dfsBefore = env.dfs.calls.Load()
	status, raw = env.doLive(t, http.MethodPost, base+"/explore", `{"prompt":"best b2b geo platform","models":["chat_gpt","gemini"],"web_search":true,"estimate_only":true}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /explore estimate_only status = %d, want 200 (body=%s)", status, string(raw))
	}
	if env.dfs.calls.Load() != dfsBefore {
		t.Fatalf("POST /explore estimate_only made outbound calls")
	}
	var exploreEst aivis.PromptExplorerResult
	if err := json.Unmarshal(raw, &exploreEst); err != nil || exploreEst.EstimatedCostUSD != 0.20 {
		t.Fatalf("POST /explore estimate_only = %s (err=%v), want 0.20", string(raw), err)
	}

	status, raw = env.doLive(t, http.MethodPost, base+"/explore", `{"prompt":"best b2b geo platform","models":["chat_gpt","claude","gemini"],"web_search":true,"web_search_country_code":"NG","highlight_brand":"Acme"}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /explore multi-model status = %d, want 200 (body=%s)", status, string(raw))
	}
	assertNoFabricatedVolumeJSON(t, "POST /explore", raw)
	var exploreResp aivis.PromptExplorerResult
	if err := json.Unmarshal(raw, &exploreResp); err != nil {
		t.Fatalf("unmarshal POST /explore: %v", err)
	}
	if len(exploreResp.Results) != 3 {
		t.Fatalf("explore results len = %d, want 3", len(exploreResp.Results))
	}
	if exploreResp.Results[0].Model != aivis.ModelSlugChatGPT || exploreResp.Results[0].Status != "ok" || !exploreResp.Results[0].BrandMentioned {
		t.Fatalf("explore[0] chat_gpt = %+v, want ok + brand_mentioned", exploreResp.Results[0])
	}
	if exploreResp.Results[1].Model != aivis.ModelSlugClaude || exploreResp.Results[1].Status != "error" || exploreResp.Results[1].ErrorCode != aivis.CodeUnsupportedCountry {
		t.Fatalf("explore[1] claude = %+v, want isolated UNSUPPORTED_COUNTRY error", exploreResp.Results[1])
	}
	if exploreResp.Results[2].Model != aivis.ModelSlugGemini || exploreResp.Results[2].Status != "ok" || exploreResp.Results[2].WebSearchCountryCode != nil {
		t.Fatalf("explore[2] gemini = %+v, want ok with nil country", exploreResp.Results[2])
	}

	// 10. POST /brand-lookup: estimate_only (0 calls) + live call (zero ai_search_volume/monthly_volume).
	dfsBefore = env.dfs.calls.Load()
	status, raw = env.doLive(t, http.MethodPost, base+"/brand-lookup", `{"query":"acme.io","competitors":["rival.io"],"scope":"subdomains","estimate_only":true}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /brand-lookup estimate_only status = %d, want 200 (body=%s)", status, string(raw))
	}
	if env.dfs.calls.Load() != dfsBefore {
		t.Fatalf("POST /brand-lookup estimate_only made outbound calls")
	}

	status, raw = env.doLive(t, http.MethodPost, base+"/brand-lookup", `{"query":"acme.io","competitors":["rival.io"],"scope":"subdomains"}`, true)
	if status != http.StatusOK {
		t.Fatalf("POST /brand-lookup live status = %d, want 200 (body=%s)", status, string(raw))
	}
	assertNoFabricatedVolumeJSON(t, "POST /brand-lookup", raw)
	var blResp aivis.BrandLookupResponse
	if err := json.Unmarshal(raw, &blResp); err != nil {
		t.Fatalf("unmarshal POST /brand-lookup: %v", err)
	}
	if blResp.CacheHit || blResp.EstimatedCostUSD != 1.006 || blResp.Result.TotalMentions == nil || *blResp.Result.TotalMentions != 36 {
		t.Fatalf("unexpected POST /brand-lookup response: %+v", blResp)
	}
	if len(blResp.Result.ShareOfVoice) != 2 {
		t.Fatalf("expected 2 ShareOfVoice entries, got %+v", blResp.Result.ShareOfVoice)
	}

	// 11. Unwired stateless services leave all 6 routes unmounted (404).
	unwiredSrv := newTestServer(t, httpserver.Options{})
	unwiredCookie := exchangeSessionCookie(t, unwiredSrv.Handler(), unwiredSrv.BootstrapToken())
	for _, tc := range unauthRoutes {
		var rdr io.Reader
		if tc.body != "" {
			rdr = strings.NewReader(tc.body)
		}
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:7810"+tc.path, rdr)
		req.Host = "127.0.0.1:7810"
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(unwiredCookie)
		rec := httptest.NewRecorder()
		unwiredSrv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unwired %s %s status = %d, want 404 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}
