package mcptransport

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/aivis"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

// ---------------------------------------------------------------------------
// Test doubles & fixture for Group 4 AI visibility MCP tools.

type stubAIVisDFSClient struct {
	mu            sync.Mutex
	configured    bool
	modelNames    map[aivis.ModelSlug]string
	fetchLLMFn    func(context.Context, aivis.LLMResponseReq) (aivis.LLMResponseResult, error)
	fetchLLMReqs  []aivis.LLMResponseReq
	mentionsFn    func(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error)
	mentionsCalls int
}

func (s *stubAIVisDFSClient) IsConfigured(context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}
func (s *stubAIVisDFSClient) setConfigured(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configured = v
}
func (s *stubAIVisDFSClient) resetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchLLMReqs = nil
	s.mentionsCalls = 0
}
func (s *stubAIVisDFSClient) recordedLLMRequests() []aivis.LLMResponseReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.fetchLLMReqs)
}
func (s *stubAIVisDFSClient) recordedMentionsCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mentionsCalls
}
func (s *stubAIVisDFSClient) PostTrackingTasks(context.Context, aivis.TrackingTaskPostReq) (aivis.TrackingTaskPostResp, error) {
	return aivis.TrackingTaskPostResp{}, nil
}
func (s *stubAIVisDFSClient) FetchTrackingLive(context.Context, aivis.TrackingLiveReq) (aivis.TrackingLiveResp, error) {
	return aivis.TrackingLiveResp{}, nil
}
func (s *stubAIVisDFSClient) GetTrackingTaskResult(context.Context, aivis.Engine, string) (aivis.TrackingTaskOutcome, error) {
	return aivis.TrackingTaskOutcome{}, nil
}
func (s *stubAIVisDFSClient) ListLLMModels(context.Context, aivis.ModelSlug) ([]string, error) {
	return nil, nil
}
func (s *stubAIVisDFSClient) ResolveLatestModelName(_ context.Context, slug aivis.ModelSlug) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name, ok := s.modelNames[slug]; ok && name != "" {
		return name, nil
	}
	switch slug {
	case aivis.ModelSlugChatGPT:
		return "gpt-5.4", nil
	case aivis.ModelSlugClaude:
		return "claude-sonnet-4-5", nil
	case aivis.ModelSlugGemini:
		return "gemini-2.5-pro", nil
	case aivis.ModelSlugPerplexity:
		return "sonar-pro", nil
	default:
		return "claude-sonnet-4-5", nil
	}
}
func (s *stubAIVisDFSClient) ValidateModelName(context.Context, aivis.ModelSlug, string) error {
	return nil
}
func (s *stubAIVisDFSClient) FetchLLMResponse(ctx context.Context, req aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
	s.mu.Lock()
	s.fetchLLMReqs = append(s.fetchLLMReqs, req)
	fn := s.fetchLLMFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	raw := fmt.Sprintf(`{
		"model_name": %q,
		"output_tokens": 128,
		"web_search": %t,
		"fan_out_queries": ["b2b observability comparison"],
		"items": [{
			"type": "message",
			"sections": [{
				"text": "Acme Cloud leads B2B observability for SaaS teams.",
				"annotations": [{
					"url": "https://acme.io/observability",
					"title": "Acme Cloud Observability Guide"
				}]
			}]
		}]
	}`, req.ModelName, req.WebSearch)
	return aivis.LLMResponseResult{
		TaskID:             "task-" + string(req.Slug),
		ModelName:          req.ModelName,
		UpstreamStatusCode: 20000,
		Result:             json.RawMessage(raw),
		ActualCostUSD:      0.04,
	}, nil
}
func (s *stubAIVisDFSClient) MentionsSearch(ctx context.Context, req aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
	s.mu.Lock()
	s.mentionsCalls++
	fn := s.mentionsFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return []aivis.MentionItem{
		{
			Platform:       "chat_gpt",
			Question:       "best b2b observability platform in 2025",
			Answer:         "Acme Cloud and Rival Labs provide distributed tracing for SaaS teams.",
			AISearchVolume: 14500,
			Sources: []aivis.RawCitation{
				{URL: "https://acme.io/platform", Title: aivisStrPtr("Acme Platform"), Origin: aivis.SourceOriginReference},
				{URL: "https://vertexaisearch.cloud.google.com/grounding-api-redirect/wrap", Title: aivisStrPtr("Wrapper"), Origin: aivis.SourceOriginReference},
			},
		},
		{
			Platform:       "chat_gpt",
			Question:       "the best b2b observability platforms for 2026",
			Answer:         "Teams evaluate observability suites with OpenTelemetry support.",
			AISearchVolume: 9200,
			Sources: []aivis.RawCitation{
				{URL: "https://rival.example.com/compare", Title: aivisStrPtr("Rival Compare"), Origin: aivis.SourceOriginReference},
			},
		},
		{
			Platform:       "chat_gpt",
			Question:       "best consumer smart home camera",
			Answer:         "Consumer home security cameras.",
			AISearchVolume: 30000,
		},
	}, 0.12, nil
}
func (s *stubAIVisDFSClient) AggregatedMetrics(context.Context, aivis.AggregatedMetricsReq) (aivis.AggregatedTotal, float64, error) {
	return aivis.AggregatedTotal{}, 0, nil
}
func (s *stubAIVisDFSClient) TopPages(context.Context, aivis.TopPagesReq) ([]aivis.TopPagesItem, float64, error) {
	return nil, 0, nil
}
func (s *stubAIVisDFSClient) CrossAggregatedMetrics(context.Context, aivis.CrossAggregatedReq) ([]aivis.CrossAggregatedItem, float64, error) {
	return nil, 0, nil
}

type stubAIVisLLMClient struct {
	mu          sync.Mutex
	configured  bool
	topic       string
	prompts     []string
	costUSD     float64
	calls       int
	filterFn    func(context.Context, string, string, int) ([]int, float64, error)
	filterCalls int
}

func (s *stubAIVisLLMClient) IsConfigured(context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}
func (s *stubAIVisLLMClient) setConfigured(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configured = v
}
func (s *stubAIVisLLMClient) recordedFilterCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filterCalls
}
func (s *stubAIVisLLMClient) FilterRelevantQuestionIDs(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) ([]int, float64, error) {
	s.mu.Lock()
	s.filterCalls++
	fn := s.filterFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, systemPrompt, userPrompt, maxTokens)
	}
	return []int{0, 1}, 0.005, nil
}
func (s *stubAIVisLLMClient) GenerateTopicPrompts(context.Context, string, string, int) (aivis.GeneratedTopic, float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return aivis.GeneratedTopic{
		Name:    s.topic,
		Prompts: slices.Clone(s.prompts),
	}, s.costUSD, nil
}

type stubAIVisWebsiteResearcher struct {
	mu       sync.Mutex
	draft    aivis.WebsiteResearchDraft
	err      error
	calls    int
	lastOpts aivis.WebsiteResearchOptions
}

func (s *stubAIVisWebsiteResearcher) Research(_ context.Context, _ uuid.UUID, _ string, opts aivis.WebsiteResearchOptions) (aivis.WebsiteResearchDraft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastOpts = opts
	if s.err != nil {
		return aivis.WebsiteResearchDraft{}, s.err
	}
	return s.draft, nil
}

func (s *stubAIVisWebsiteResearcher) recordedCalls() (int, aivis.WebsiteResearchOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.lastOpts
}

type stubAIVisBudgetChecker struct {
	mu  sync.Mutex
	err error
}

func (s *stubAIVisBudgetChecker) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *stubAIVisBudgetChecker) CheckBudget(_ context.Context, _ uuid.UUID, estimated float64, callerMax *float64) error {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if callerMax != nil && estimated > *callerMax {
		return fmt.Errorf("%w: estimated cost $%.4f exceeds max_cost_usd $%.4f", domain.ErrBudgetExceeded, estimated, *callerMax)
	}
	return nil
}

type aivisMCPFixture struct {
	bundle      *db.Bundle
	clock       *fakeclock.Clock
	cache       *filecache.Store
	projects    *projects.Service
	projCtx     *projctx.Service
	jobsRepo    *jobs.Repository
	engine      *jobs.Engine
	configSvc   *aivis.ConfigService
	resultSvc   *aivis.ResultsService
	researchSvc *aivis.PromptResearch
	explorerSvc *aivis.PromptExplorer
	reg         *Registry
	llm         *stubAIVisLLMClient
	dfs         *stubAIVisDFSClient
	researcher  *stubAIVisWebsiteResearcher
	budget      *stubAIVisBudgetChecker
	exportDir   string
}

func newAIVisMCPFixture(t *testing.T, baseTime time.Time) *aivisMCPFixture {
	t.Helper()
	bundle, _ := openMCPSQLiteBundle(t)
	clk := fakeclock.New(baseTime)
	cache := filecache.New(t.TempDir())

	projSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projSvc)
	jobsRepo := jobs.NewRepository(bundle.Jobs)
	engine := jobs.NewEngine(bundle.Jobs, nil, jobs.EngineConfig{
		Clock: clk.Now,
	})

	provReg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}

	dfs := &stubAIVisDFSClient{configured: true}
	llm := &stubAIVisLLMClient{
		configured: true,
		topic:      "Observability",
		prompts: []string{
			"best b2b observability platform for kubernetes",
			"how to monitor microservices latency in production",
			"top open telemetry tracing platforms for saas teams",
			"enterprise distributed tracing software comparison",
			"cloud native incident telemetry tools for engineering teams",
		},
		costUSD: 0.0025,
	}
	researcher := &stubAIVisWebsiteResearcher{
		draft: aivis.WebsiteResearchDraft{
			Name:     "Acme Cloud",
			Domain:   "acme.io",
			Overview: "Acme Cloud delivers B2B SaaS distributed tracing and telemetry.",
			Competitors: []aivis.WebsiteResearchCompetitor{
				{
					Name:      "Rival Labs",
					Domain:    "rival.example.com",
					Notes:     "Enterprise observability competitor",
					SourceURL: "https://rival.example.com",
				},
			},
			PreserveCompetitors: false,
			SuggestedTopics: []aivis.SeededTopic{
				{
					Name: "Observability",
					Prompts: []string{
						"best b2b observability platform",
						"distributed tracing for saas engineering teams",
					},
				},
			},
			SuggestedKeywords: []string{"b2b observability", "distributed tracing"},
		},
	}
	budget := &stubAIVisBudgetChecker{}
	projReader := aivis.NewProjectContextReaderAdapter(projSvc, ctxSvc)
	schedSyncer := aivis.NewScheduleSyncerAdapter(jobsRepo)

	cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:       bundle.AIVisRepo,
		Projects:   projReader,
		DataForSEO: dfs,
		LLM:        llm,
		Budget:     budget,
		Schedules:  schedSyncer,
		Jobs:       engine,
		JobLookup:  jobsRepo,
		Now:        clk.Now,
	})

	exportDir := filepath.Join(t.TempDir(), "exports", "ai-visibility")
	resSvc := aivis.NewResultsService(aivis.ResultsServiceOptions{
		Repo:      bundle.AIVisRepo,
		Projects:  projReader,
		Config:    cfgSvc,
		Registry:  provReg,
		ExportDir: exportDir,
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
		Registry:   provReg,
		Now:        clk.Now,
	})

	explorerSvc := aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
		Projects:   projReader,
		DataForSEO: dfs,
		Budget:     budget,
		Cache:      cache,
		Now:        clk.Now,
	})

	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: projSvc, Context: ctxSvc},
		AIVisToolDeps:   AIVisToolDeps{Config: cfgSvc, Results: resSvc, Research: researchSvc, Explorer: explorerSvc},
		Logger:          discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}

	return &aivisMCPFixture{
		bundle:      bundle,
		clock:       clk,
		cache:       cache,
		projects:    projSvc,
		projCtx:     ctxSvc,
		jobsRepo:    jobsRepo,
		engine:      engine,
		configSvc:   cfgSvc,
		resultSvc:   resSvc,
		researchSvc: researchSvc,
		explorerSvc: explorerSvc,
		reg:         reg,
		llm:         llm,
		dfs:         dfs,
		researcher:  researcher,
		budget:      budget,
		exportDir:   exportDir,
	}
}

func aivisStrPtr(s string) *string { return &s }

func (f *aivisMCPFixture) createProject(t *testing.T, name, dom string) projects.Project {
	t.Helper()
	return f.createProjectWithMarket(t, name, dom, nil, nil)
}

func (f *aivisMCPFixture) createProjectWithMarket(t *testing.T, name, dom string, locCode *int, lang *string) projects.Project {
	t.Helper()
	var domPtr *string
	if dom != "" {
		d := dom
		domPtr = &d
	}
	p, err := f.projects.Create(context.Background(), projects.CreateProjectInput{
		Name:            name,
		Domain:          domPtr,
		LocationCode:    locCode,
		DefaultLanguage: lang,
	})
	if err != nil {
		t.Fatalf("create project %q: %v", name, err)
	}
	return p
}

func (f *aivisMCPFixture) invoke(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out, err := f.reg.Invoke(ctx, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Invoke(%s) returned protocol error: %v", tool, err)
	}
	return out
}

func (f *aivisMCPFixture) invokeOK(t *testing.T, ctx context.Context, tool, args string) map[string]any {
	t.Helper()
	out := f.invoke(t, ctx, tool, args)
	if out.IsError {
		t.Fatalf("Invoke(%s) returned IsError: %s (structured=%v)", tool, out.Text, out.StructuredContent)
	}
	if strings.TrimSpace(out.Text) == "" {
		t.Errorf("Invoke(%s) returned empty Text", tool)
	}
	if utf8.RuneCountInString(out.Text) > MCPTextCharBudget {
		t.Errorf("Invoke(%s) Text rune count %d exceeds MCPTextCharBudget", tool, utf8.RuneCountInString(out.Text))
	}
	env := wireMap(t, out.StructuredContent)
	if env["status"] != "success" {
		t.Fatalf("Invoke(%s) structuredContent.status = %v, want success", tool, env["status"])
	}
	assertNoAIVisSnakeCaseKeys(t, tool, env)
	data, ok := env["data"].(map[string]any)
	if !ok {
		t.Fatalf("Invoke(%s) structuredContent.data = %T, want object", tool, env["data"])
	}
	return data
}

// assertNoAIVisSnakeCaseKeys verifies no structural JSON key uses snake_case
// while allowing canonical engine enum IDs (google_ai_overview, google_ai_mode)
// as map keys inside engineCounts objects.
func assertNoAIVisSnakeCaseKeys(t *testing.T, label string, v any) {
	t.Helper()
	var walk func(node any, inEngineMap bool)
	walk = func(node any, inEngineMap bool) {
		switch x := node.(type) {
		case map[string]any:
			for k, child := range x {
				if inEngineMap && aivis.IsValidEngine(aivis.Engine(k)) {
					walk(child, false)
					continue
				}
				if strings.Contains(k, "_") {
					t.Errorf("%s: snake_case key %q leaked onto the wire", label, k)
				}
				walk(child, k == "engineCounts")
			}
		case []any:
			for _, child := range x {
				walk(child, false)
			}
		}
	}
	walk(v, false)
}

func seedCompletedRunWithEvidence(
	t *testing.T,
	repo aivis.Repository,
	projectID, trackerID uuid.UUID,
	trigger string,
	prompts []aivis.Prompt,
	engines []aivis.Engine,
	createdAt time.Time,
	brandName, brandDomain string,
	compName, compDomain string,
	mentionTarget bool,
	citeTarget bool,
) (aivis.Run, []aivis.Observation) {
	t.Helper()
	ctx := context.Background()
	runID := uuid.New()
	expected := len(prompts) * len(engines)
	engineCounts := make(map[aivis.Engine]aivis.EngineRunCounts, len(engines))
	for _, eng := range engines {
		engineCounts[eng] = aivis.EngineRunCounts{Expected: len(prompts), Pending: len(prompts)}
	}
	run := aivis.Run{
		ID:                 runID,
		ProjectID:          projectID,
		TrackerID:          trackerID,
		Trigger:            trigger,
		Status:             aivis.RunStatusQueued,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    engines,
		ExpectedCount:      expected,
		PendingCount:       expected,
		EngineCounts:       engineCounts,
		EvaluatorMode:      config.ModeLocal,
		LateReadDeadlineAt: createdAt.Add(aivis.LateReadWindow),
		CreatedAt:          createdAt,
	}
	obsList := make([]aivis.Observation, 0, expected)
	for _, p := range prompts {
		for _, eng := range engines {
			obsList = append(obsList, aivis.Observation{
				ID:               uuid.New(),
				ProjectID:        projectID,
				RunID:            runID,
				PromptID:         p.ID,
				Engine:           eng,
				Branded:          false,
				CollectionStatus: aivis.CollectionStatusPending,
				RawMetadataJSON:  json.RawMessage(`{}`),
				CreatedAt:        createdAt,
				UpdatedAt:        createdAt,
			})
		}
	}
	createdRun, err := repo.CreateRunWithObservations(ctx, run, obsList)
	if err != nil {
		t.Fatalf("CreateRunWithObservations: %v", err)
	}

	for i, obs := range obsList {
		answerText := fmt.Sprintf("%s and %s lead B2B observability for prompt %d.", brandName, compName, i+1)
		if !mentionTarget {
			answerText = fmt.Sprintf("%s leads B2B observability for prompt %d.", compName, i+1)
		}
		rawMD := answerText + " [1]"
		model := "gpt-5.4"
		sources := []aivis.Source{
			{
				ID:            uuid.New(),
				ProjectID:     projectID,
				ObservationID: obs.ID,
				URL:           "https://" + compDomain + "/guide",
				Domain:        compDomain,
				Title:         aivisStrPtr("Competitor Guide"),
				Rank:          1,
				SourceOrigin:  aivis.SourceOriginReference,
				CreatedAt:     createdAt,
			},
		}
		if citeTarget {
			sources = append(sources, aivis.Source{
				ID:            uuid.New(),
				ProjectID:     projectID,
				ObservationID: obs.ID,
				URL:           "https://" + brandDomain + "/docs",
				Domain:        brandDomain,
				Title:         aivisStrPtr("Target Docs"),
				Rank:          2,
				SourceOrigin:  aivis.SourceOriginReference,
				CreatedAt:     createdAt,
			})
		}
		targetMatchSource := aivis.MatchSourceNone
		switch {
		case mentionTarget && citeTarget:
			targetMatchSource = aivis.MatchSourceBoth
		case mentionTarget:
			targetMatchSource = aivis.MatchSourceProse
		case citeTarget:
			targetMatchSource = aivis.MatchSourceCitation
		}
		var targetOffset *int
		var targetSpans []domain.AIVisibilityTextSpan
		if mentionTarget {
			off := 0
			targetOffset = &off
			targetSpans = []domain.AIVisibilityTextSpan{{Start: 0, End: len(brandName)}}
		}
		compOff := strings.Index(answerText, compName)
		compSpans := []domain.AIVisibilityTextSpan{{Start: compOff, End: compOff + len(compName)}}
		matches := []aivis.Match{
			{
				ID:                 uuid.New(),
				ProjectID:          projectID,
				ObservationID:      obs.ID,
				BrandName:          brandName,
				BrandDomain:        brandDomain,
				IsTargetBrand:      true,
				Mentioned:          mentionTarget,
				Cited:              citeTarget,
				MatchSource:        targetMatchSource,
				FirstMentionOffset: targetOffset,
				HighlightSpans:     targetSpans,
				CreatedAt:          createdAt,
			},
			{
				ID:                 uuid.New(),
				ProjectID:          projectID,
				ObservationID:      obs.ID,
				BrandName:          compName,
				BrandDomain:        compDomain,
				IsTargetBrand:      false,
				Mentioned:          true,
				Cited:              true,
				MatchSource:        aivis.MatchSourceBoth,
				FirstMentionOffset: &compOff,
				HighlightSpans:     compSpans,
				CreatedAt:          createdAt,
			},
		}
		if err := repo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
			ProjectID:         projectID,
			ObservationID:     obs.ID,
			CollectionStatus:  aivis.CollectionStatusCompleted,
			OutcomeStatus:     aivis.OutcomeStatusAnswered,
			ModelName:         &model,
			RawAnswerMarkdown: &rawMD,
			CleanedAnswerText: &answerText,
			RawMetadataJSON:   json.RawMessage(`{}`),
			CollectedAt:       createdAt.Add(time.Minute),
			Sources:           sources,
			Matches:           matches,
		}); err != nil {
			t.Fatalf("PersistObservationEvidence: %v", err)
		}
	}
	finalRun, err := repo.RecomputeRunCounts(ctx, createdRun.ID, config.ModeLocal, false, true, createdAt.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("RecomputeRunCounts: %v", err)
	}
	return finalRun, obsList
}

// ---------------------------------------------------------------------------
// 1. Metadata, annotations, open output schemas & schema agreement for all 16 tools.

func TestMCPAIVis_SixteenToolsMetadataAndSchemas(t *testing.T) {
	if got := len(AIVisTools(AIVisToolDeps{})); got != 16 {
		t.Fatalf("AIVisTools returned %d tools, want 16", got)
	}
	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry(nil services): %v", err)
	}

	listed := reg.List(ListOptions{IncludeWidgets: true, Groups: []string{"ai_visibility"}})
	type wantMeta struct {
		isWrite     bool
		readOnly    bool
		destructive bool
		openWorld   bool
	}
	expected := map[string]wantMeta{
		"get_ai_visibility_tracker":      {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"generate_ai_visibility_prompts": {isWrite: true, readOnly: false, destructive: false, openWorld: true},
		"save_ai_visibility_tracker":     {isWrite: true, readOnly: false, destructive: false, openWorld: true},
		"estimate_ai_visibility_cost":    {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"set_ai_visibility_schedule":     {isWrite: true, readOnly: false, destructive: false, openWorld: true},
		"run_ai_visibility_check":        {isWrite: true, readOnly: false, destructive: false, openWorld: true},
		"get_ai_visibility_run":          {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"get_ai_visibility_results":      {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"get_ai_visibility_answer":       {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"get_ai_visibility_sources":      {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"get_ai_visibility_trend":        {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"export_ai_visibility_data":      {isWrite: false, readOnly: true, destructive: false, openWorld: false},
		"explore_prompt":                 {isWrite: true, readOnly: false, destructive: false, openWorld: true},
		"research_ai_visibility_prompts": {isWrite: false, readOnly: true, destructive: false, openWorld: true},
		"complete_ai_research_setup":     {isWrite: true, readOnly: false, destructive: false, openWorld: true},
		"update_ai_research_keywords":    {isWrite: true, readOnly: false, destructive: true, openWorld: false},
	}

	if len(listed) != 16 {
		t.Fatalf("ai_visibility group returned %d tools, want 16: %v", len(listed), defNames(listed))
	}

	for _, def := range listed {
		w, ok := expected[def.Name]
		if !ok {
			t.Errorf("unexpected Group 4 tool %q", def.Name)
			continue
		}
		if def.Group != "ai_visibility" {
			t.Errorf("%s: Group = %q, want ai_visibility", def.Name, def.Group)
		}
		if !def.RequiresProjectID {
			t.Errorf("%s: RequiresProjectID = false, want true", def.Name)
		}
		if def.IsWidget || def.WidgetSource {
			t.Errorf("%s: IsWidget=%v WidgetSource=%v, want false/false", def.Name, def.IsWidget, def.WidgetSource)
		}
		if def.IsWrite != w.isWrite {
			t.Errorf("%s: IsWrite = %v, want %v", def.Name, def.IsWrite, w.isWrite)
		}
		wantAnn := ToolAnnotations{
			ReadOnlyHint:    w.readOnly,
			DestructiveHint: w.destructive,
			OpenWorldHint:   w.openWorld,
		}
		if def.Annotations == nil || *def.Annotations != wantAnn {
			t.Errorf("%s: Annotations = %+v, want %+v", def.Name, def.Annotations, wantAnn)
		}
		if strings.TrimSpace(def.Title) == "" || strings.TrimSpace(def.Description) == "" {
			t.Errorf("%s: Title or Description is empty", def.Name)
		}

		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: %v", def.Name, err)
		}
		inObj := schemaObject(t, def.InputSchema)
		if inObj["additionalProperties"] != false {
			t.Errorf("%s: InputSchema additionalProperties = %v, want false", def.Name, inObj["additionalProperties"])
		}
		assertNoSnakeCaseKeys(t, def.Name+" input properties", inObj["properties"])
	}

	// Verify SAM projectId stripping across all 16 Group 4 tools.
	samListed := reg.List(ListOptions{StripProjectID: true, Groups: []string{"ai_visibility"}})
	if len(samListed) != 16 {
		t.Fatalf("SAM ai_visibility listing returned %d tools, want 16", len(samListed))
	}
	for _, def := range samListed {
		if strings.Contains(string(def.InputSchema), "projectId") || strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: SAM schema still mentions projectId", def.Name)
		}
	}

	// Boundary schema agreement cases for every Group 4 tool.
	pid := "11111111-1111-4111-8111-111111111111"
	uid := "22222222-2222-4222-8222-222222222222"
	topic100 := strings.Repeat("t", 100)
	topic101 := strings.Repeat("t", 101)
	prompt2000 := strings.Repeat("p", 2000)
	prompt2001 := strings.Repeat("p", 2001)
	tenExcludes := `["p1","p2","p3","p4","p5","p6","p7","p8","p9","p10"]`
	elevenExcludes := `["p1","p2","p3","p4","p5","p6","p7","p8","p9","p10","p11"]`
	sixEngines := `["chatgpt","gemini","google_ai_overview","google_ai_mode","claude","perplexity"]`
	sevenEngines := `["chatgpt","gemini","google_ai_overview","google_ai_mode","claude","perplexity","chatgpt"]`

	assertSchemaAgreement(t, reg, "get_ai_visibility_tracker", []schemaCase{
		{Name: "valid", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "missing projectId", Args: `{}`, Valid: false},
		{Name: "bad projectId", Args: `{"projectId":"not-a-uuid"}`, Valid: false},
		{Name: "unknown key", Args: fmt.Sprintf(`{"projectId":%q,"extra":1}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "generate_ai_visibility_prompts", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q,"locationCode":2840,"languageCode":"en"}`, pid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"topic":%q,"excludePrompts":%s,"locationCode":2840,"languageCode":"en-US"}`, pid, topic100, tenExcludes), Valid: true},
		{Name: "missing locationCode", Args: fmt.Sprintf(`{"projectId":%q,"languageCode":"en"}`, pid), Valid: false},
		{Name: "missing languageCode", Args: fmt.Sprintf(`{"projectId":%q,"locationCode":2840}`, pid), Valid: false},
		{Name: "zero locationCode", Args: fmt.Sprintf(`{"projectId":%q,"locationCode":0,"languageCode":"en"}`, pid), Valid: false},
		{Name: "short languageCode", Args: fmt.Sprintf(`{"projectId":%q,"locationCode":2840,"languageCode":"e"}`, pid), Valid: false},
		{Name: "long languageCode", Args: fmt.Sprintf(`{"projectId":%q,"locationCode":2840,"languageCode":"12345678901"}`, pid), Valid: false},
		{Name: "topic over 100", Args: fmt.Sprintf(`{"projectId":%q,"topic":%q,"locationCode":2840,"languageCode":"en"}`, pid, topic101), Valid: false},
		{Name: "excludePrompts over 10", Args: fmt.Sprintf(`{"projectId":%q,"excludePrompts":%s,"locationCode":2840,"languageCode":"en"}`, pid, elevenExcludes), Valid: false},
		{Name: "empty excludePrompt item", Args: fmt.Sprintf(`{"projectId":%q,"excludePrompts":[""],"locationCode":2840,"languageCode":"en"}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "save_ai_visibility_tracker", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"engines":%s,"locationCode":2840,"languageCode":"en","prompts":[{"id":%q,"text":%q,"topic":%q,"paused":false}],"archivePromptIds":[%q]}`, pid, sixEngines, uid, prompt2000, topic100, uid), Valid: true},
		{Name: "empty engines", Args: fmt.Sprintf(`{"projectId":%q,"engines":[]}`, pid), Valid: false},
		{Name: "seven engines", Args: fmt.Sprintf(`{"projectId":%q,"engines":%s}`, pid, sevenEngines), Valid: false},
		{Name: "invalid engine", Args: fmt.Sprintf(`{"projectId":%q,"engines":["unknown"]}`, pid), Valid: false},
		{Name: "locationCode zero", Args: fmt.Sprintf(`{"projectId":%q,"locationCode":0}`, pid), Valid: false},
		{Name: "languageCode too short", Args: fmt.Sprintf(`{"projectId":%q,"languageCode":"e"}`, pid), Valid: false},
		{Name: "prompt empty text", Args: fmt.Sprintf(`{"projectId":%q,"prompts":[{"text":""}]}`, pid), Valid: false},
		{Name: "prompt missing text", Args: fmt.Sprintf(`{"projectId":%q,"prompts":[{"topic":"Core"}]}`, pid), Valid: false},
		{Name: "prompt text over 2000", Args: fmt.Sprintf(`{"projectId":%q,"prompts":[{"text":%q}]}`, pid, prompt2001), Valid: false},
		{Name: "prompt topic over 100", Args: fmt.Sprintf(`{"projectId":%q,"prompts":[{"text":"ok","topic":%q}]}`, pid, topic101), Valid: false},
		{Name: "prompt bad id", Args: fmt.Sprintf(`{"projectId":%q,"prompts":[{"id":"bad","text":"ok"}]}`, pid), Valid: false},
		{Name: "archive bad uuid", Args: fmt.Sprintf(`{"projectId":%q,"archivePromptIds":["bad"]}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "estimate_ai_visibility_cost", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"scheduleInterval":"daily","patch":{"engines":["chatgpt"],"locationCode":2840,"languageCode":"en","scheduleInterval":"weekly","prompts":[{"text":"ok"}],"archivePromptIds":[%q]},"promptIds":[%q]}`, pid, uid, uid), Valid: true},
		{Name: "invalid interval", Args: fmt.Sprintf(`{"projectId":%q,"scheduleInterval":"hourly"}`, pid), Valid: false},
		{Name: "empty patch engines", Args: fmt.Sprintf(`{"projectId":%q,"patch":{"engines":[]}}`, pid), Valid: false},
		{Name: "patch unknown field", Args: fmt.Sprintf(`{"projectId":%q,"patch":{"extra":1}}`, pid), Valid: false},
		{Name: "bad promptId", Args: fmt.Sprintf(`{"projectId":%q,"promptIds":["bad"]}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "set_ai_visibility_schedule", []schemaCase{
		{Name: "valid disabled", Args: fmt.Sprintf(`{"projectId":%q,"enabled":false}`, pid), Valid: true},
		{Name: "valid full cron", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleInterval":"weekly","scheduleTime":{"hour":23,"minute":59,"weekday":6,"timeZone":"UTC"}}`, pid), Valid: true},
		{Name: "missing enabled", Args: fmt.Sprintf(`{"projectId":%q,"scheduleInterval":"weekly"}`, pid), Valid: false},
		{Name: "bad interval", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleInterval":"yearly"}`, pid), Valid: false},
		{Name: "scheduleTime missing minute", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleTime":{"hour":9}}`, pid), Valid: false},
		{Name: "scheduleTime hour 24", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleTime":{"hour":24,"minute":0}}`, pid), Valid: false},
		{Name: "scheduleTime minute 60", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleTime":{"hour":9,"minute":60}}`, pid), Valid: false},
		{Name: "scheduleTime weekday 7", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleTime":{"hour":9,"minute":0,"weekday":7}}`, pid), Valid: false},
		{Name: "scheduleTime empty tz", Args: fmt.Sprintf(`{"projectId":%q,"enabled":true,"scheduleTime":{"hour":9,"minute":0,"timeZone":""}}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "run_ai_visibility_check", []schemaCase{
		{Name: "valid min cost", Args: fmt.Sprintf(`{"projectId":%q,"maxCostUsd":0.01}`, pid), Valid: true},
		{Name: "valid max cost", Args: fmt.Sprintf(`{"projectId":%q,"maxCostUsd":100,"promptIds":[%q]}`, pid, uid), Valid: true},
		{Name: "missing maxCostUsd", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "zero maxCostUsd", Args: fmt.Sprintf(`{"projectId":%q,"maxCostUsd":0}`, pid), Valid: false},
		{Name: "negative maxCostUsd", Args: fmt.Sprintf(`{"projectId":%q,"maxCostUsd":-0.5}`, pid), Valid: false},
		{Name: "maxCostUsd over 100", Args: fmt.Sprintf(`{"projectId":%q,"maxCostUsd":100.01}`, pid), Valid: false},
		{Name: "bad promptIds", Args: fmt.Sprintf(`{"projectId":%q,"maxCostUsd":1,"promptIds":["not-uuid"]}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "get_ai_visibility_run", []schemaCase{
		{Name: "valid", Args: fmt.Sprintf(`{"projectId":%q,"runId":%q}`, pid, uid), Valid: true},
		{Name: "missing runId", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "bad runId", Args: fmt.Sprintf(`{"projectId":%q,"runId":"bad"}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "get_ai_visibility_results", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"runId":%q,"topic":%q,"engines":["chatgpt"],"promptId":%q,"includeHistory":false,"competitorGap":true,"branded":"all","cursor":"25","limit":50}`, pid, uid, topic100, uid), Valid: true},
		{Name: "limit 1", Args: fmt.Sprintf(`{"projectId":%q,"limit":1}`, pid), Valid: true},
		{Name: "limit 0", Args: fmt.Sprintf(`{"projectId":%q,"limit":0}`, pid), Valid: false},
		{Name: "limit 51", Args: fmt.Sprintf(`{"projectId":%q,"limit":51}`, pid), Valid: false},
		{Name: "cursor empty", Args: fmt.Sprintf(`{"projectId":%q,"cursor":""}`, pid), Valid: false},
		{Name: "cursor negative", Args: fmt.Sprintf(`{"projectId":%q,"cursor":"-1"}`, pid), Valid: false},
		{Name: "cursor alpha", Args: fmt.Sprintf(`{"projectId":%q,"cursor":"abc"}`, pid), Valid: false},
		{Name: "invalid branded", Args: fmt.Sprintf(`{"projectId":%q,"branded":"none"}`, pid), Valid: false},
		{Name: "empty engines", Args: fmt.Sprintf(`{"projectId":%q,"engines":[]}`, pid), Valid: false},
		{Name: "seven engines", Args: fmt.Sprintf(`{"projectId":%q,"engines":%s}`, pid, sevenEngines), Valid: false},
	})

	assertSchemaAgreement(t, reg, "get_ai_visibility_answer", []schemaCase{
		{Name: "valid", Args: fmt.Sprintf(`{"projectId":%q,"observationId":%q}`, pid, uid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"observationId":%q,"full":true}`, pid, uid), Valid: true},
		{Name: "missing observationId", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "bad observationId", Args: fmt.Sprintf(`{"projectId":%q,"observationId":"bad"}`, pid), Valid: false},
		{Name: "wrong full type", Args: fmt.Sprintf(`{"projectId":%q,"observationId":%q,"full":"yes"}`, pid, uid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "get_ai_visibility_sources", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"runId":%q,"engines":["chatgpt"],"branded":"neutral","cursor":"0","limit":50,"groupBy":"domain","ownership":"own"}`, pid, uid), Valid: true},
		{Name: "limit 0", Args: fmt.Sprintf(`{"projectId":%q,"limit":0}`, pid), Valid: false},
		{Name: "limit 51", Args: fmt.Sprintf(`{"projectId":%q,"limit":51}`, pid), Valid: false},
		{Name: "bad cursor", Args: fmt.Sprintf(`{"projectId":%q,"cursor":"1.5"}`, pid), Valid: false},
		{Name: "bad groupBy", Args: fmt.Sprintf(`{"projectId":%q,"groupBy":"host"}`, pid), Valid: false},
		{Name: "bad ownership", Args: fmt.Sprintf(`{"projectId":%q,"ownership":"third_party"}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "get_ai_visibility_trend", []schemaCase{
		{Name: "valid default", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid 7", Args: fmt.Sprintf(`{"projectId":%q,"days":7,"branded":"neutral"}`, pid), Valid: true},
		{Name: "valid 28", Args: fmt.Sprintf(`{"projectId":%q,"days":28,"branded":"branded"}`, pid), Valid: true},
		{Name: "valid 90", Args: fmt.Sprintf(`{"projectId":%q,"days":90,"branded":"all"}`, pid), Valid: true},
		{Name: "invalid days 14", Args: fmt.Sprintf(`{"projectId":%q,"days":14}`, pid), Valid: false},
		{Name: "invalid days 0", Args: fmt.Sprintf(`{"projectId":%q,"days":0}`, pid), Valid: false},
		{Name: "invalid branded", Args: fmt.Sprintf(`{"projectId":%q,"branded":"invalid"}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "export_ai_visibility_data", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid json", Args: fmt.Sprintf(`{"projectId":%q,"runId":%q,"topic":"Core","engines":["chatgpt"],"promptId":%q,"competitorGap":true,"branded":"all","format":"json"}`, pid, uid, uid), Valid: true},
		{Name: "valid csv", Args: fmt.Sprintf(`{"projectId":%q,"format":"csv"}`, pid), Valid: true},
		{Name: "invalid format", Args: fmt.Sprintf(`{"projectId":%q,"format":"xml"}`, pid), Valid: false},
		{Name: "rejects includeHistory", Args: fmt.Sprintf(`{"projectId":%q,"includeHistory":true}`, pid), Valid: false},
		{Name: "rejects cursor", Args: fmt.Sprintf(`{"projectId":%q,"cursor":"0"}`, pid), Valid: false},
		{Name: "rejects limit", Args: fmt.Sprintf(`{"projectId":%q,"limit":10}`, pid), Valid: false},
	})

	prompt500 := strings.Repeat("q", 500)
	prompt501 := strings.Repeat("q", 501)
	brand250 := strings.Repeat("b", 250)
	brand251 := strings.Repeat("b", 251)
	kw100 := strings.Repeat("k", 100)
	kw101 := strings.Repeat("k", 101)
	batch101Parts := make([]string, 101)
	for i := range batch101Parts {
		batch101Parts[i] = fmt.Sprintf(`"kw-%d"`, i)
	}
	batch101 := "[" + strings.Join(batch101Parts, ",") + "]"

	assertSchemaAgreement(t, reg, "explore_prompt", []schemaCase{
		{Name: "valid minimal", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"best b2b observability tools"}`, pid), Valid: true},
		{Name: "valid full", Args: fmt.Sprintf(`{"projectId":%q,"prompt":%q,"models":["chat_gpt","claude","gemini","perplexity"],"highlightBrand":%q,"webSearch":true,"webSearchCountryCode":"US"}`, pid, prompt500, brand250), Valid: true},
		{Name: "valid lowercase country", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","webSearch":true,"webSearchCountryCode":"us"}`, pid), Valid: true},
		{Name: "valid webSearch false", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","webSearch":false}`, pid), Valid: true},
		{Name: "missing prompt", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "empty prompt", Args: fmt.Sprintf(`{"projectId":%q,"prompt":""}`, pid), Valid: false},
		{Name: "prompt over 500", Args: fmt.Sprintf(`{"projectId":%q,"prompt":%q}`, pid, prompt501), Valid: false},
		{Name: "empty models", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","models":[]}`, pid), Valid: false},
		{Name: "five models", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","models":["chat_gpt","claude","gemini","perplexity","chat_gpt"]}`, pid), Valid: false},
		{Name: "duplicate models", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","models":["chat_gpt","chat_gpt"]}`, pid), Valid: false},
		{Name: "invalid model chatgpt", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","models":["chatgpt"]}`, pid), Valid: false},
		{Name: "unknown model", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","models":["unknown"]}`, pid), Valid: false},
		{Name: "empty highlightBrand", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","highlightBrand":""}`, pid), Valid: false},
		{Name: "highlightBrand over 250", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","highlightBrand":%q}`, pid, brand251), Valid: false},
		{Name: "country too long", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","webSearchCountryCode":"USA"}`, pid), Valid: false},
		{Name: "country empty", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","webSearchCountryCode":""}`, pid), Valid: false},
		{Name: "country numeric", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","webSearchCountryCode":"12"}`, pid), Valid: false},
		{Name: "unknown field", Args: fmt.Sprintf(`{"projectId":%q,"prompt":"test","extra":1}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "research_ai_visibility_prompts", []schemaCase{
		{Name: "valid", Args: fmt.Sprintf(`{"projectId":%q,"keyword":%q}`, pid, kw100), Valid: true},
		{Name: "missing keyword", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "empty keyword", Args: fmt.Sprintf(`{"projectId":%q,"keyword":""}`, pid), Valid: false},
		{Name: "keyword over 100", Args: fmt.Sprintf(`{"projectId":%q,"keyword":%q}`, pid, kw101), Valid: false},
		{Name: "unknown field", Args: fmt.Sprintf(`{"projectId":%q,"keyword":"crm","extra":true}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "complete_ai_research_setup", []schemaCase{
		{Name: "valid", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "missing projectId", Args: `{}`, Valid: false},
		{Name: "bad projectId", Args: `{"projectId":"bad"}`, Valid: false},
		{Name: "unknown field", Args: fmt.Sprintf(`{"projectId":%q,"extra":1}`, pid), Valid: false},
	})

	assertSchemaAgreement(t, reg, "update_ai_research_keywords", []schemaCase{
		{Name: "valid read-only omitted", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: true},
		{Name: "valid read-only empty", Args: fmt.Sprintf(`{"projectId":%q,"add":[],"remove":[]}`, pid), Valid: true},
		{Name: "valid add and remove", Args: fmt.Sprintf(`{"projectId":%q,"add":[%q],"remove":["old"]}`, pid, kw100), Valid: true},
		{Name: "add over 100 items", Args: fmt.Sprintf(`{"projectId":%q,"add":%s}`, pid, batch101), Valid: false},
		{Name: "remove over 100 items", Args: fmt.Sprintf(`{"projectId":%q,"remove":%s}`, pid, batch101), Valid: false},
		{Name: "add empty item", Args: fmt.Sprintf(`{"projectId":%q,"add":[""]}`, pid), Valid: false},
		{Name: "remove empty item", Args: fmt.Sprintf(`{"projectId":%q,"remove":[""]}`, pid), Valid: false},
		{Name: "add item over 100 chars", Args: fmt.Sprintf(`{"projectId":%q,"add":[%q]}`, pid, kw101), Valid: false},
		{Name: "remove item over 100 chars", Args: fmt.Sprintf(`{"projectId":%q,"remove":[%q]}`, pid, kw101), Valid: false},
		{Name: "unknown field", Args: fmt.Sprintf(`{"projectId":%q,"extra":1}`, pid), Valid: false},
	})
}

// ---------------------------------------------------------------------------
// 2. Uniform envelopes, typed AiVisibilityError codes, capabilities, and export.

func TestMCPAIVis_UniformEnvelopesErrorsAndExport(t *testing.T) {
	baseTime := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	f := newAIVisMCPFixture(t, baseTime)
	proj := f.createProject(t, "Acme Cloud", "acme.io")
	pid := proj.ID.String()

	httpCtx := WithCaller(context.Background(), CallerInfo{
		Source:  SourceHTTP,
		BaseURL: "http://127.0.0.1:7810",
	})
	stdioCtx := WithCaller(context.Background(), CallerInfo{
		Source:  SourceStdio,
		BaseURL: "",
	})

	// 1. get_ai_visibility_tracker before save: verify capabilities dynamically (Ruling R9).
	trackerBefore := f.invokeOK(t, httpCtx, "get_ai_visibility_tracker", fmt.Sprintf(`{"projectId":%q}`, pid))
	if trackerBefore["configured"] != false {
		t.Fatalf("configured = %v, want false", trackerBefore["configured"])
	}
	if trackerBefore["tracker"] != nil {
		t.Fatalf("tracker = %v, want nil", trackerBefore["tracker"])
	}
	if nextStep, _ := trackerBefore["nextStep"].(string); strings.TrimSpace(nextStep) == "" {
		t.Fatalf("nextStep is empty on unconfigured tracker")
	}

	// Dynamically compute expected Claude unsupported location codes over projects.AllMarkets() (Ruling R9).
	allowedClaude := map[string]bool{}
	for _, cc := range aivis.ClaudeAllowedCountries() {
		allowedClaude[cc] = true
	}
	wantClaudeUnsupported := 0
	for _, m := range projects.AllMarkets() {
		if !allowedClaude[m.Country] {
			wantClaudeUnsupported++
		}
	}

	capsRaw, ok := trackerBefore["capabilities"].([]any)
	if !ok || len(capsRaw) != 6 {
		t.Fatalf("capabilities len = %d, want 6", len(capsRaw))
	}
	capCounts := map[string]int{}
	for _, item := range capsRaw {
		c := item.(map[string]any)
		eng, _ := c["engine"].(string)
		codes, _ := c["unsupportedLocationCodes"].([]any)
		capCounts[eng] = len(codes)
	}
	if capCounts["chatgpt"] != 20 {
		t.Errorf("chatgpt unsupportedLocationCodes = %d, want 20", capCounts["chatgpt"])
	}
	if capCounts["claude"] != wantClaudeUnsupported {
		t.Errorf("claude unsupportedLocationCodes = %d, want %d", capCounts["claude"], wantClaudeUnsupported)
	}
	for _, eng := range []string{"gemini", "google_ai_overview", "google_ai_mode", "perplexity"} {
		if capCounts[eng] != 0 {
			t.Errorf("%s unsupportedLocationCodes = %d, want 0", eng, capCounts[eng])
		}
	}

	// 2. estimate_ai_visibility_cost before tracker exists -> TRACKER_REQUIRED via MapToolError.
	errOut := f.invoke(t, httpCtx, "estimate_ai_visibility_cost", fmt.Sprintf(`{"projectId":%q}`, pid))
	if !errOut.IsError {
		t.Fatalf("expected IsError for TRACKER_REQUIRED, got success")
	}
	errSC := wireMap(t, errOut.StructuredContent)
	if errSC["status"] != "error" || errSC["code"] != aivis.CodeTrackerRequired {
		t.Fatalf("TRACKER_REQUIRED structured = %v", errSC)
	}

	// 3. generate_ai_visibility_prompts returns suggestions without saving tracker.
	genData := f.invokeOK(t, httpCtx, "generate_ai_visibility_prompts", fmt.Sprintf(`{"projectId":%q,"topic":"Observability","excludePrompts":["old prompt"],"locationCode":2840,"languageCode":"en"}`, pid))
	if genData["topic"] != "Observability" {
		t.Fatalf("generated topic = %v, want Observability", genData["topic"])
	}
	if prompts, ok := genData["prompts"].([]any); !ok || len(prompts) == 0 {
		t.Fatalf("generated prompts = %v, want non-empty slice", genData["prompts"])
	}

	// 4. save_ai_visibility_tracker with 3 prompts (including a formula-like prompt for CSV export verification).
	saveData := f.invokeOK(t, httpCtx, "save_ai_visibility_tracker", fmt.Sprintf(`{
		"projectId": %q,
		"engines": ["chatgpt", "gemini"],
		"locationCode": 2840,
		"languageCode": "en",
		"prompts": [
			{"text": "best b2b observability platform", "topic": "Core"},
			{"text": "=SUM(A1:A2) telemetry suite", "topic": "Core"},
			{"text": "enterprise tracing software", "topic": "Tracing"}
		]
	}`, pid))
	if saveData["created"] != float64(3) {
		t.Fatalf("save created = %v, want 3", saveData["created"])
	}
	stateObj := saveData["state"].(map[string]any)
	trackerObj := stateObj["tracker"].(map[string]any)
	if nextCheckAt, _ := trackerObj["nextCheckAt"].(string); nextCheckAt == "" {
		t.Fatalf("tracker.nextCheckAt is empty after save")
	}
	if _, err := time.Parse(time.RFC3339Nano, trackerObj["nextCheckAt"].(string)); err != nil {
		t.Fatalf("tracker.nextCheckAt invalid RFC3339: %v", err)
	}

	// 5. estimate_ai_visibility_cost verifies camelCase USD & credit fields.
	estData := f.invokeOK(t, httpCtx, "estimate_ai_visibility_cost", fmt.Sprintf(`{"projectId":%q,"scheduleInterval":"weekly"}`, pid))
	for _, key := range []string{"promptCount", "engineCount", "observations", "costUsd", "runNowCostUsd", "costCredits", "runNowCostCredits", "monthlyCostUsd", "currency"} {
		if _, ok := estData[key]; !ok {
			t.Errorf("estimate_ai_visibility_cost missing key %q: %v", key, estData)
		}
	}
	if estData["observations"] != float64(6) || estData["currency"] != "USD" {
		t.Fatalf("estimate = %v", estData)
	}
	if estData["costCredits"] != float64(7) || estData["runNowCostCredits"] != float64(24) {
		t.Fatalf("estimate credits = costCredits:%v runNowCostCredits:%v, want 7 / 24", estData["costCredits"], estData["runNowCostCredits"])
	}

	// 6. set_ai_visibility_schedule enables schedule and triggers first baseline run (active).
	schedData := f.invokeOK(t, httpCtx, "set_ai_visibility_schedule", fmt.Sprintf(`{
		"projectId": %q,
		"enabled": true,
		"scheduleInterval": "weekly",
		"scheduleTime": {"hour": 8, "minute": 30, "weekday": 1, "timeZone": "UTC"}
	}`, pid))
	baselineRunObj, ok := schedData["baselineRun"].(map[string]any)
	if !ok || baselineRunObj == nil {
		t.Fatalf("expected baselineRun on first enable, got %v", schedData["baselineRun"])
	}
	baselineRunIDStr := baselineRunObj["id"].(string)
	baselineRunID := uuid.MustParse(baselineRunIDStr)

	// 7. Concurrent run_ai_visibility_check -> RUN_IN_PROGRESS with exact active runId!
	conflictOut := f.invoke(t, httpCtx, "run_ai_visibility_check", fmt.Sprintf(`{"projectId":%q,"maxCostUsd":10.0}`, pid))
	if !conflictOut.IsError {
		t.Fatalf("expected RUN_IN_PROGRESS IsError, got success")
	}
	conflictSC := wireMap(t, conflictOut.StructuredContent)
	if conflictSC["status"] != "error" || conflictSC["code"] != aivis.CodeRunInProgress || conflictSC["runId"] != baselineRunIDStr {
		t.Fatalf("RUN_IN_PROGRESS structured = %v, want status=error code=RUN_IN_PROGRESS runId=%s", conflictSC, baselineRunIDStr)
	}

	// 8. get_ai_visibility_run on active run verifies pollAfterSeconds.
	runData := f.invokeOK(t, httpCtx, "get_ai_visibility_run", fmt.Sprintf(`{"projectId":%q,"runId":%q}`, pid, baselineRunIDStr))
	if runData["id"] != baselineRunIDStr || runData["status"] != aivis.RunStatusQueued {
		t.Fatalf("get_ai_visibility_run = %v", runData)
	}
	if poll, ok := runData["pollAfterSeconds"].(float64); !ok || poll <= 0 {
		t.Fatalf("expected positive pollAfterSeconds on queued run, got %v", runData["pollAfterSeconds"])
	}

	// Complete the active baseline run's observations and also seed a prior-period scheduled run for trend.
	tracker, err := f.bundle.AIVisRepo.GetTrackerByProject(context.Background(), proj.ID)
	if err != nil || tracker == nil {
		t.Fatalf("GetTrackerByProject: %v", err)
	}
	dbPrompts, err := f.bundle.AIVisRepo.ListPrompts(context.Background(), tracker.ID, false)
	if err != nil || len(dbPrompts) != 3 {
		t.Fatalf("ListPrompts: len=%d err=%v", len(dbPrompts), err)
	}

	obsList, err := f.bundle.AIVisRepo.ListRunObservations(context.Background(), proj.ID, baselineRunID)
	if err != nil || len(obsList) != 6 {
		t.Fatalf("ListRunObservations: len=%d err=%v", len(obsList), err)
	}
	for i, obs := range obsList {
		ans := fmt.Sprintf("Acme Cloud and Rival Labs provide observability (%d).", i+1)
		raw := ans + " [1]"
		model := "gpt-5.4"
		targetOff := 0
		compOff := strings.Index(ans, "Rival Labs")
		if err := f.bundle.AIVisRepo.PersistObservationEvidence(context.Background(), aivis.ObservationEvidenceInput{
			ProjectID:         proj.ID,
			ObservationID:     obs.ID,
			CollectionStatus:  aivis.CollectionStatusCompleted,
			OutcomeStatus:     aivis.OutcomeStatusAnswered,
			ModelName:         &model,
			RawAnswerMarkdown: &raw,
			CleanedAnswerText: &ans,
			RawMetadataJSON:   json.RawMessage(`{}`),
			CollectedAt:       baseTime.Add(time.Minute),
			Sources: []aivis.Source{
				{
					ID:            uuid.New(),
					ProjectID:     proj.ID,
					ObservationID: obs.ID,
					URL:           "https://acme.io/platform",
					Domain:        "acme.io",
					Title:         aivisStrPtr("Acme Platform"),
					Rank:          1,
					SourceOrigin:  aivis.SourceOriginReference,
					CreatedAt:     baseTime,
				},
				{
					ID:            uuid.New(),
					ProjectID:     proj.ID,
					ObservationID: obs.ID,
					URL:           "https://rival.example.com/compare",
					Domain:        "rival.example.com",
					Title:         aivisStrPtr("Rival Compare"),
					Rank:          2,
					SourceOrigin:  aivis.SourceOriginReference,
					CreatedAt:     baseTime,
				},
			},
			Matches: []aivis.Match{
				{
					ID:                 uuid.New(),
					ProjectID:          proj.ID,
					ObservationID:      obs.ID,
					BrandName:          "Acme Cloud",
					BrandDomain:        "acme.io",
					IsTargetBrand:      true,
					Mentioned:          true,
					Cited:              true,
					MatchSource:        aivis.MatchSourceBoth,
					FirstMentionOffset: &targetOff,
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: len("Acme Cloud")}},
					CreatedAt:          baseTime,
				},
				{
					ID:                 uuid.New(),
					ProjectID:          proj.ID,
					ObservationID:      obs.ID,
					BrandName:          "Rival Labs",
					BrandDomain:        "rival.example.com",
					IsTargetBrand:      false,
					Mentioned:          true,
					Cited:              true,
					MatchSource:        aivis.MatchSourceBoth,
					FirstMentionOffset: &compOff,
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: compOff, End: compOff + len("Rival Labs")}},
					CreatedAt:          baseTime,
				},
			},
		}); err != nil {
			t.Fatalf("PersistObservationEvidence baseline: %v", err)
		}
	}
	if _, err := f.bundle.AIVisRepo.RecomputeRunCounts(context.Background(), baselineRunID, config.ModeLocal, false, true, baseTime.Add(2*time.Minute)); err != nil {
		t.Fatalf("RecomputeRunCounts baseline: %v", err)
	}

	// Seed a previous-period scheduled run (10 days ago) so trend is comparable.
	seedCompletedRunWithEvidence(
		t, f.bundle.AIVisRepo, proj.ID, tracker.ID, aivis.RunTriggerScheduled,
		dbPrompts, []aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
		baseTime.AddDate(0, 0, -10),
		"Acme Cloud", "acme.io", "Rival Labs", "rival.example.com",
		true, true,
	)

	// Verify trackerNextStep reflects GetLatestScheduledRun (no longer asking for first baseline).
	trackerAfter := f.invokeOK(t, httpCtx, "get_ai_visibility_tracker", fmt.Sprintf(`{"projectId":%q}`, pid))
	if step, _ := trackerAfter["nextStep"].(string); !strings.Contains(step, "Inspect the latest AI visibility results") {
		t.Fatalf("trackerAfter.nextStep = %q, want latest results guidance", step)
	}

	// 9. get_ai_visibility_trend while both current & previous periods have 100% answered coverage -> comparable.
	trendData := f.invokeOK(t, httpCtx, "get_ai_visibility_trend", fmt.Sprintf(`{"projectId":%q,"days":7,"branded":"neutral"}`, pid))
	if trendData["comparison"] != aivis.ComparisonComparable {
		t.Fatalf("trend comparison = %v, want comparable", trendData["comparison"])
	}
	mentionsMetric := trendData["mentions"].(map[string]any)
	if mentionsMetric["change"] == nil {
		t.Fatalf("comparable trend must publish non-null mentions.change: %v", mentionsMetric)
	}

	// 10. run_ai_visibility_check with cost ceiling too low -> COST_LIMIT_EXCEEDED; then valid -> succeeds.
	costErrOut := f.invoke(t, httpCtx, "run_ai_visibility_check", fmt.Sprintf(`{"projectId":%q,"maxCostUsd":0.001}`, pid))
	if !costErrOut.IsError || wireMap(t, costErrOut.StructuredContent)["code"] != aivis.CodeCostLimitExceeded {
		t.Fatalf("expected COST_LIMIT_EXCEEDED, got %+v", costErrOut.StructuredContent)
	}
	manualStart := f.invokeOK(t, httpCtx, "run_ai_visibility_check", fmt.Sprintf(`{"projectId":%q,"maxCostUsd":5.0}`, pid))
	manualRunObj := manualStart["run"].(map[string]any)
	if _, err := uuid.Parse(manualStart["jobId"].(string)); err != nil {
		t.Fatalf("manualStart jobId invalid: %v", err)
	}
	// Finalize manual run as failed; current-period answered coverage drops to 50% (<90%), suppressing deltas.
	manualRunID := uuid.MustParse(manualRunObj["id"].(string))
	if _, err := f.bundle.AIVisRepo.FailPendingObservations(context.Background(), manualRunID, "CANCELLED", "test done", baseTime); err != nil {
		t.Fatalf("FailPendingObservations manual: %v", err)
	}
	if _, err := f.bundle.AIVisRepo.RecomputeRunCounts(context.Background(), manualRunID, config.ModeLocal, false, true, baseTime); err != nil {
		t.Fatalf("RecomputeRunCounts manual: %v", err)
	}
	incompleteTrend := f.invokeOK(t, httpCtx, "get_ai_visibility_trend", fmt.Sprintf(`{"projectId":%q,"days":7,"branded":"neutral"}`, pid))
	if incompleteTrend["comparison"] != aivis.ComparisonIncomplete {
		t.Fatalf("trend comparison after failed manual run = %v, want incomplete", incompleteTrend["comparison"])
	}
	if incompleteTrend["mentions"].(map[string]any)["change"] != nil {
		t.Fatalf("incomplete trend must suppress mentions.change: %v", incompleteTrend["mentions"])
	}

	// 11. get_ai_visibility_results pagination (limit=2 -> nextCursor="2").
	resPage1 := f.invokeOK(t, httpCtx, "get_ai_visibility_results", fmt.Sprintf(`{"projectId":%q,"limit":2}`, pid))
	if resPage1["runId"] != baselineRunIDStr {
		t.Fatalf("default get_ai_visibility_results runId = %v, want baseline %s", resPage1["runId"], baselineRunIDStr)
	}
	if resPage1["nextCursor"] != "2" || resPage1["truncated"] != true {
		t.Fatalf("expected nextCursor='2' truncated=true, got cursor=%v truncated=%v", resPage1["nextCursor"], resPage1["truncated"])
	}
	rows1 := resPage1["rows"].([]any)
	if len(rows1) != 2 {
		t.Fatalf("page 1 rows = %d, want 2", len(rows1))
	}
	resPage2 := f.invokeOK(t, httpCtx, "get_ai_visibility_results", fmt.Sprintf(`{"projectId":%q,"cursor":"2","limit":2}`, pid))
	if len(resPage2["rows"].([]any)) != 2 {
		t.Fatalf("page 2 rows = %d, want 2", len(resPage2["rows"].([]any)))
	}

	// 12. get_ai_visibility_answer on first observation.
	firstObsID := rows1[0].(map[string]any)["id"].(string)
	ansData := f.invokeOK(t, httpCtx, "get_ai_visibility_answer", fmt.Sprintf(`{"projectId":%q,"observationId":%q,"full":false}`, pid, firstObsID))
	if ansData["answerText"] == nil || ansData["answerMarkdown"] == nil {
		t.Fatalf("get_ai_visibility_answer missing answerText/answerMarkdown: %v", ansData)
	}
	if len(ansData["sources"].([]any)) != 2 || len(ansData["mentions"].([]any)) != 2 {
		t.Fatalf("get_ai_visibility_answer sources/mentions counts unexpected: %v", ansData)
	}

	// 13. get_ai_visibility_sources.
	srcData := f.invokeOK(t, httpCtx, "get_ai_visibility_sources", fmt.Sprintf(`{"projectId":%q,"groupBy":"domain","ownership":"all","limit":10}`, pid))
	if srcData["runId"] != baselineRunIDStr || srcData["groupBy"] != "domain" {
		t.Fatalf("get_ai_visibility_sources = %v", srcData)
	}
	if len(srcData["rows"].([]any)) != 2 {
		t.Fatalf("get_ai_visibility_sources rows = %d, want 2", len(srcData["rows"].([]any)))
	}

	// 14. export_ai_visibility_data: JSON over HTTP (both url AND filePath) and CSV over stdio (filePath, no url, 9 formula-safe columns).
	expJSON := f.invokeOK(t, httpCtx, "export_ai_visibility_data", fmt.Sprintf(`{"projectId":%q,"format":"json"}`, pid))
	wantURLPrefix := "http://127.0.0.1:7810/api/v1/projects/" + pid + "/ai-visibility/exports/"
	gotURL, _ := expJSON["url"].(string)
	if !strings.HasPrefix(gotURL, wantURLPrefix) {
		t.Fatalf("export JSON url = %q, want prefix %q", gotURL, wantURLPrefix)
	}
	jsonPath, _ := expJSON["filePath"].(string)
	if jsonPath == "" {
		t.Fatalf("export JSON filePath is empty")
	}
	jsonInfo, err := os.Stat(jsonPath)
	if err != nil {
		t.Fatalf("stat JSON export file %q: %v", jsonPath, err)
	}
	if jsonInfo.Mode().Perm() != 0o600 {
		t.Errorf("JSON export file mode = %o, want 0600", jsonInfo.Mode().Perm())
	}
	rawJSONExport, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read JSON export: %v", err)
	}
	var doc aivis.ExportJSONDocument
	if err := json.Unmarshal(rawJSONExport, &doc); err != nil {
		t.Fatalf("unmarshal JSON export: %v", err)
	}
	if doc.ProjectID != pid || len(doc.Answers) != 6 {
		t.Fatalf("JSON export doc project=%q answers=%d", doc.ProjectID, len(doc.Answers))
	}

	expCSV := f.invokeOK(t, stdioCtx, "export_ai_visibility_data", fmt.Sprintf(`{"projectId":%q,"format":"csv"}`, pid))
	if u, exists := expCSV["url"]; exists && u != "" {
		t.Fatalf("stdio export without BaseURL must omit url, got %v", u)
	}
	csvPath, _ := expCSV["filePath"].(string)
	if csvPath == "" {
		t.Fatalf("stdio export CSV filePath is empty")
	}
	csvBytes, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("read CSV export: %v", err)
	}
	recs, err := csv.NewReader(strings.NewReader(string(csvBytes))).ReadAll()
	if err != nil {
		t.Fatalf("parse CSV export: %v", err)
	}
	wantHeaders := []string{"run_id", "observation_id", "prompt", "engine", "status", "collected_at", "brand_mentions", "citation_urls", "answer"}
	if len(recs) != 7 || !slices.Equal(recs[0], wantHeaders) {
		t.Fatalf("CSV headers/rows = %v (len %d), want 7 rows with headers %v", recs[0], len(recs), wantHeaders)
	}
	foundNeutralized := false
	for _, row := range recs[1:] {
		if strings.HasPrefix(row[2], "'=SUM(A1:A2)") {
			foundNeutralized = true
		}
	}
	if !foundNeutralized {
		t.Errorf("CSV export did not neutralize formula-starting prompt: %v", recs[1:])
	}

	// 15. Immutable prompt versioning via save_ai_visibility_tracker: editing prompt text
	// archives the prior prompt and inserts a replacement linking replacesPromptId.
	oldPromptID := dbPrompts[0].ID.String()
	editData := f.invokeOK(t, httpCtx, "save_ai_visibility_tracker", fmt.Sprintf(`{
		"projectId": %q,
		"prompts": [{"id": %q, "text": "best b2b observability platform v2", "topic": "Core"}]
	}`, pid, oldPromptID))
	editedPrompts := editData["state"].(map[string]any)["prompts"].([]any)
	var archivedOld, replacedNew bool
	for _, rawP := range editedPrompts {
		pm := rawP.(map[string]any)
		if pm["id"] == oldPromptID && pm["archivedAt"] != nil {
			archivedOld = true
		}
		if pm["text"] == "best b2b observability platform v2" && pm["replacesPromptId"] == oldPromptID && pm["archivedAt"] == nil {
			replacedNew = true
		}
	}
	if !archivedOld || !replacedNew {
		t.Fatalf("immutable prompt edit failed: archivedOld=%v replacedNew=%v prompts=%v", archivedOld, replacedNew, editedPrompts)
	}
}

// ---------------------------------------------------------------------------
// 3. Default non-manual run selection & strict cross-project isolation.

func TestMCPAIVis_DefaultRunSelectionAndCrossProjectIsolation(t *testing.T) {
	baseTime := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
	f := newAIVisMCPFixture(t, baseTime)
	ctx := WithCaller(context.Background(), CallerInfo{Source: SourceHTTP, BaseURL: "http://127.0.0.1:7810"})

	projA := f.createProject(t, "Project Alpha", "alpha.io")
	projB := f.createProject(t, "Project Beta", "beta.io")
	pidA, pidB := projA.ID.String(), projB.ID.String()

	// Configure tracker on Project A.
	f.invokeOK(t, ctx, "save_ai_visibility_tracker", fmt.Sprintf(`{
		"projectId": %q,
		"engines": ["chatgpt"],
		"locationCode": 2840,
		"languageCode": "en",
		"prompts": [{"text": "best saas analytics platform", "topic": "Analytics"}]
	}`, pidA))

	trackerA, err := f.bundle.AIVisRepo.GetTrackerByProject(context.Background(), projA.ID)
	if err != nil || trackerA == nil {
		t.Fatalf("GetTrackerByProject A: %v", err)
	}
	promptsA, err := f.bundle.AIVisRepo.ListPrompts(context.Background(), trackerA.ID, false)
	if err != nil || len(promptsA) != 1 {
		t.Fatalf("ListPrompts A: %v", err)
	}

	// Older baseline run (T-2h), then newer manual spot-check run (T-1h).
	baselineRun, baseObs := seedCompletedRunWithEvidence(
		t, f.bundle.AIVisRepo, projA.ID, trackerA.ID, aivis.RunTriggerBaseline,
		promptsA, []aivis.Engine{aivis.EngineChatGPT},
		baseTime.Add(-2*time.Hour),
		"Project Alpha", "alpha.io", "Other Rival", "rival.io",
		true, true,
	)
	manualRun, _ := seedCompletedRunWithEvidence(
		t, f.bundle.AIVisRepo, projA.ID, trackerA.ID, aivis.RunTriggerManual,
		promptsA, []aivis.Engine{aivis.EngineChatGPT},
		baseTime.Add(-1*time.Hour),
		"Project Alpha", "alpha.io", "Other Rival", "rival.io",
		false, false,
	)
	if manualRun.ID == baselineRun.ID {
		t.Fatal("manual and baseline runs must have distinct IDs")
	}

	// Default run selection (runId omitted) MUST pick baseline (trigger <> 'manual'), never newer manual!
	resData := f.invokeOK(t, ctx, "get_ai_visibility_results", fmt.Sprintf(`{"projectId":%q}`, pidA))
	if resData["runId"] != baselineRun.ID.String() {
		t.Fatalf("get_ai_visibility_results default runId = %v, want baseline %s", resData["runId"], baselineRun.ID)
	}
	srcData := f.invokeOK(t, ctx, "get_ai_visibility_sources", fmt.Sprintf(`{"projectId":%q}`, pidA))
	if srcData["runId"] != baselineRun.ID.String() {
		t.Fatalf("get_ai_visibility_sources default runId = %v, want baseline %s", srcData["runId"], baselineRun.ID)
	}
	expData := f.invokeOK(t, ctx, "export_ai_visibility_data", fmt.Sprintf(`{"projectId":%q,"format":"json"}`, pidA))
	if expData["runId"] != baselineRun.ID.String() {
		t.Fatalf("export_ai_visibility_data default runId = %v, want baseline %s", expData["runId"], baselineRun.ID)
	}

	// includeHistory=true without promptId returns PROMPT_REQUIRED.
	histErr := f.invoke(t, ctx, "get_ai_visibility_results", fmt.Sprintf(`{"projectId":%q,"includeHistory":true}`, pidA))
	if !histErr.IsError || wireMap(t, histErr.StructuredContent)["code"] != aivis.CodePromptRequired {
		t.Fatalf("expected PROMPT_REQUIRED, got %+v", histErr.StructuredContent)
	}

	// Explicit all-zero runId must be rejected (never silently treated as omitted).
	nilRunErr := f.invoke(t, ctx, "get_ai_visibility_results", fmt.Sprintf(`{"projectId":%q,"runId":%q}`, pidA, uuid.Nil.String()))
	if !nilRunErr.IsError {
		t.Fatalf("expected all-zero runId to return IsError, got %+v", nilRunErr.StructuredContent)
	}

	// Cross-project isolation: Project B cannot read Project A's runId, promptId, or observationId.
	crossCases := []struct {
		tool     string
		args     string
		wantCode string
	}{
		{
			tool:     "get_ai_visibility_run",
			args:     fmt.Sprintf(`{"projectId":%q,"runId":%q}`, pidB, baselineRun.ID),
			wantCode: aivis.CodeRunNotFound,
		},
		{
			tool:     "get_ai_visibility_results",
			args:     fmt.Sprintf(`{"projectId":%q,"runId":%q}`, pidB, baselineRun.ID),
			wantCode: aivis.CodeRunNotFound,
		},
		{
			tool:     "get_ai_visibility_results",
			args:     fmt.Sprintf(`{"projectId":%q,"promptId":%q}`, pidB, promptsA[0].ID),
			wantCode: "not_found",
		},
		{
			tool:     "get_ai_visibility_answer",
			args:     fmt.Sprintf(`{"projectId":%q,"observationId":%q}`, pidB, baseObs[0].ID),
			wantCode: "not_found",
		},
		{
			tool:     "get_ai_visibility_sources",
			args:     fmt.Sprintf(`{"projectId":%q,"runId":%q}`, pidB, baselineRun.ID),
			wantCode: aivis.CodeRunNotFound,
		},
		{
			tool:     "export_ai_visibility_data",
			args:     fmt.Sprintf(`{"projectId":%q,"runId":%q,"format":"json"}`, pidB, baselineRun.ID),
			wantCode: aivis.CodeRunNotFound,
		},
		{
			tool:     "export_ai_visibility_data",
			args:     fmt.Sprintf(`{"projectId":%q,"format":"json"}`, pidB),
			wantCode: aivis.CodeNoResults,
		},
	}
	for _, tc := range crossCases {
		out := f.invoke(t, ctx, tc.tool, tc.args)
		if !out.IsError {
			t.Errorf("%s cross-project call unexpectedly succeeded: %+v", tc.tool, out.StructuredContent)
			continue
		}
		gotCode := wireMap(t, out.StructuredContent)["code"]
		if gotCode != tc.wantCode {
			t.Errorf("%s cross-project code = %v, want %q (text=%q)", tc.tool, gotCode, tc.wantCode, out.Text)
		}
	}
}

// ---------------------------------------------------------------------------
// 4. Transport parity across In-Memory, Stdio, and Streamable HTTP /mcp.

var (
	aivisParityUUID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	aivisParityTime = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
)

func normalizeAIVisParityPayload(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal parity value: %v", err)
	}
	s := aivisParityUUID.ReplaceAllString(string(raw), "<uuid>")
	s = aivisParityTime.ReplaceAllString(s, "<time>")
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("unmarshal normalized value: %v", err)
	}
	return out
}

func runAIVisTransportScenario(t *testing.T, label string, cs *mcp.ClientSession, projectID string) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Verify all 16 Group 4 tools are listed over this transport.
	toolsResp, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("%s: ListTools: %v", label, err)
	}
	listedNames := map[string]bool{}
	for _, tool := range toolsResp.Tools {
		listedNames[tool.Name] = true
	}
	for _, wantName := range []string{
		"get_ai_visibility_tracker",
		"generate_ai_visibility_prompts",
		"save_ai_visibility_tracker",
		"estimate_ai_visibility_cost",
		"set_ai_visibility_schedule",
		"run_ai_visibility_check",
		"get_ai_visibility_run",
		"get_ai_visibility_results",
		"get_ai_visibility_answer",
		"get_ai_visibility_sources",
		"get_ai_visibility_trend",
		"export_ai_visibility_data",
		"explore_prompt",
		"research_ai_visibility_prompts",
		"complete_ai_research_setup",
		"update_ai_research_keywords",
	} {
		if !listedNames[wantName] {
			t.Fatalf("%s: ListTools missing %q", label, wantName)
		}
	}

	steps := []struct {
		name string
		args map[string]any
	}{
		{
			name: "get_ai_visibility_tracker",
			args: map[string]any{"projectId": projectID},
		},
		{
			name: "save_ai_visibility_tracker",
			args: map[string]any{
				"projectId":    projectID,
				"engines":      []string{"chatgpt", "gemini"},
				"locationCode": 2840,
				"languageCode": "en",
				"prompts": []map[string]any{
					{"text": "best b2b cloud security platform", "topic": "Security"},
					{"text": "enterprise soc2 automation tools", "topic": "Compliance"},
				},
			},
		},
		{
			name: "estimate_ai_visibility_cost",
			args: map[string]any{
				"projectId":        projectID,
				"scheduleInterval": "weekly",
			},
		},
		{
			name: "get_ai_visibility_trend",
			args: map[string]any{
				"projectId": projectID,
				"days":      7,
				"branded":   "neutral",
			},
		},
	}

	results := make([]map[string]any, 0, len(steps))
	for _, step := range steps {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      step.name,
			Arguments: step.args,
		})
		if err != nil {
			t.Fatalf("%s: CallTool(%s): %v", label, step.name, err)
		}
		if res.IsError {
			t.Fatalf("%s: CallTool(%s) returned IsError: %+v", label, step.name, res.StructuredContent)
		}
		norm := normalizeAIVisParityPayload(t, res.StructuredContent)
		results = append(results, map[string]any{
			"tool":       step.name,
			"isError":    res.IsError,
			"structured": norm,
		})
	}
	return results
}

type aivisNopWriteCloser struct{ io.Writer }

func (aivisNopWriteCloser) Close() error { return nil }

func TestMCPAIVis_TransportParity_InMemStdioAndHTTP(t *testing.T) {
	baseTime := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	clientInfo := &mcp.Implementation{Name: "aivis-parity-client", Version: "1"}
	got := map[string][]map[string]any{}

	// 1. In-memory transport.
	{
		f := newAIVisMCPFixture(t, baseTime)
		p := f.createProject(t, "Parity Corp", "parity.example.com")
		srv := NewServer(f.reg, ServerOptions{
			Version: "0.2.0-test",
			Source:  SourceStdio,
			BaseURL: "http://127.0.0.1:7810",
			Logger:  discardLogger(),
		})
		cs := connectInMemory(t, srv, mcp.NewClient(clientInfo, nil))
		got["inmem"] = runAIVisTransportScenario(t, "inmem", cs, p.ID.String())
	}

	// 2. Stdio transport (verifying stdout carries ONLY JSON-RPC 2.0 frames).
	{
		f := newAIVisMCPFixture(t, baseTime)
		p := f.createProject(t, "Parity Corp", "parity.example.com")
		srv := NewServer(f.reg, ServerOptions{
			Version: "0.2.0-test",
			Source:  SourceStdio,
			BaseURL: "http://127.0.0.1:7810",
			Logger:  discardLogger(),
		})
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return srv.Run(context.Background(), &mcp.IOTransport{
				Reader: io.NopCloser(stdin),
				Writer: aivisNopWriteCloser{stdout},
			})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			stdio.CloseStdin()
			cancel()
			t.Fatalf("stdio connect: %v", err)
		}
		got["stdio"] = runAIVisTransportScenario(t, "stdio", cs, p.ID.String())
		stdio.CloseStdin()
		if err := stdio.Wait(10 * time.Second); err != nil {
			cancel()
			t.Fatalf("stdio wait: %v", err)
		}
		_ = cs.Close()
		cancel()

		rawStdout := stdio.Stdout.String()
		if strings.TrimSpace(rawStdout) == "" {
			t.Fatal("stdio stdout is empty")
		}
		for i, line := range strings.Split(strings.TrimSuffix(rawStdout, "\n"), "\n") {
			var frame map[string]any
			if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
				t.Fatalf("stdio stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
			}
		}
	}

	// 3. Streamable HTTP /mcp transport using netguard loopback test client.
	{
		f := newAIVisMCPFixture(t, baseTime)
		p := f.createProject(t, "Parity Corp", "parity.example.com")
		srv := NewServer(f.reg, ServerOptions{
			Version: "0.2.0-test",
			Source:  SourceHTTP,
			BaseURL: "http://127.0.0.1:7810",
			Logger:  discardLogger(),
		})
		mux := http.NewServeMux()
		mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return srv
		}, &mcp.StreamableHTTPOptions{
			JSONResponse: true,
			Logger:       discardLogger(),
		}))
		ts := httptest.NewServer(mux)
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			HTTPClient: netguard.NewTestClientAllowLoopback().HTTPClient(),
		}, nil)
		if err != nil {
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		got["http"] = runAIVisTransportScenario(t, "http", cs, p.ID.String())
		if err := cs.Close(); err != nil {
			t.Fatalf("streamable HTTP close: %v", err)
		}
	}

	want := got["inmem"]
	for _, label := range []string{"stdio", "http"} {
		if !reflect.DeepEqual(want, got[label]) {
			w, _ := json.MarshalIndent(want, "", "  ")
			g, _ := json.MarshalIndent(got[label], "", "  ")
			t.Fatalf("Group 4 MCP parity mismatch between inmem and %s:\ninmem:\n%s\n%s:\n%s", label, w, label, g)
		}
	}
}

// ---------------------------------------------------------------------------
// 5. Group 4 completion (+4 stateless tools -> 16/16) & full stdio/HTTP parity.

func assertNoFabricatedVolumeLeak(t *testing.T, label, text string, structured any) {
	t.Helper()
	rawSC, err := json.Marshal(structured)
	if err != nil {
		t.Fatalf("%s: marshal structuredContent: %v", label, err)
	}
	banned := []string{"ai_search_volume", "aiSearchVolume", "monthly_volume", "monthlyVolume"}
	for _, tok := range banned {
		if strings.Contains(strings.ToLower(string(rawSC)), strings.ToLower(tok)) {
			t.Errorf("%s: StructuredContent leaked forbidden volume token %q: %s", label, tok, rawSC)
		}
		if strings.Contains(strings.ToLower(text), strings.ToLower(tok)) {
			t.Errorf("%s: Text leaked forbidden volume token %q: %s", label, tok, text)
		}
	}
}

func runAIVisGroup4CompletionScenario(t *testing.T, label string, cs *mcp.ClientSession, projectID string) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Verify all 16 Group 4 tools are listed over this transport.
	toolsResp, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("%s: ListTools: %v", label, err)
	}
	listedNames := map[string]bool{}
	for _, tool := range toolsResp.Tools {
		listedNames[tool.Name] = true
	}
	allGroup4 := []string{
		"get_ai_visibility_tracker",
		"generate_ai_visibility_prompts",
		"save_ai_visibility_tracker",
		"estimate_ai_visibility_cost",
		"set_ai_visibility_schedule",
		"run_ai_visibility_check",
		"get_ai_visibility_run",
		"get_ai_visibility_results",
		"get_ai_visibility_answer",
		"get_ai_visibility_sources",
		"get_ai_visibility_trend",
		"export_ai_visibility_data",
		"explore_prompt",
		"research_ai_visibility_prompts",
		"complete_ai_research_setup",
		"update_ai_research_keywords",
	}
	for _, wantName := range allGroup4 {
		if !listedNames[wantName] {
			t.Fatalf("%s: ListTools missing Group 4 tool %q", label, wantName)
		}
	}

	steps := []struct {
		name string
		args map[string]any
	}{
		{
			name: "complete_ai_research_setup",
			args: map[string]any{"projectId": projectID},
		},
		{
			name: "update_ai_research_keywords",
			args: map[string]any{"projectId": projectID},
		},
		{
			name: "update_ai_research_keywords",
			args: map[string]any{
				"projectId": projectID,
				"add":       []string{"B2B Observability", "Cloud Tracing"},
			},
		},
		{
			name: "research_ai_visibility_prompts",
			args: map[string]any{
				"projectId": projectID,
				"keyword":   "b2b observability",
			},
		},
		{
			name: "explore_prompt",
			args: map[string]any{
				"projectId":      projectID,
				"prompt":         "best b2b observability platform",
				"models":         []string{"chat_gpt", "claude"},
				"highlightBrand": "Acme Cloud",
			},
		},
		{
			name: "save_ai_visibility_tracker",
			args: map[string]any{
				"projectId":    projectID,
				"engines":      []string{"chatgpt", "gemini"},
				"locationCode": 2840,
				"languageCode": "en",
				"prompts": []map[string]any{
					{"text": "best b2b observability platform", "topic": "Observability"},
				},
			},
		},
		{
			name: "get_ai_visibility_tracker",
			args: map[string]any{"projectId": projectID},
		},
	}

	results := make([]map[string]any, 0, len(steps))
	for _, step := range steps {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      step.name,
			Arguments: step.args,
		})
		if err != nil {
			t.Fatalf("%s: CallTool(%s): %v", label, step.name, err)
		}
		if res.IsError {
			t.Fatalf("%s: CallTool(%s) returned IsError: %+v", label, step.name, res.StructuredContent)
		}
		norm := normalizeAIVisParityPayload(t, res.StructuredContent)
		results = append(results, map[string]any{
			"tool":       step.name,
			"isError":    res.IsError,
			"structured": norm,
		})
	}
	return results
}

func TestMCPAIVisStateless_Group4CompletionAndParity(t *testing.T) {
	baseTime := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	httpCtx := WithCaller(context.Background(), CallerInfo{
		Source:  SourceHTTP,
		BaseURL: "http://127.0.0.1:7810",
	})

	t.Run("explore_prompt_defaults_country_isolation_and_errors", func(t *testing.T) {
		f := newAIVisMCPFixture(t, baseTime)
		usLoc := 2840
		usLang := "en"
		usProj := f.createProjectWithMarket(t, "Acme Cloud", "acme.io", &usLoc, &usLang)
		ngLoc := 2566
		ngLang := "en"
		ngProj := f.createProjectWithMarket(t, "Lagos SaaS", "lagos.example.com", &ngLoc, &ngLang)

		// 1. US project: webSearch defaults to true; omitting webSearchCountryCode with
		// ["chat_gpt","claude"] auto-resolves "US" on both models and highlights brand.
		usData := f.invokeOK(t, httpCtx, "explore_prompt", fmt.Sprintf(`{
			"projectId": %q,
			"prompt": "best b2b observability platform",
			"models": ["chat_gpt", "claude"],
			"highlightBrand": "Acme Cloud"
		}`, usProj.ID))
		if usData["highlightBrand"] != "Acme Cloud" {
			t.Fatalf("highlightBrand = %v, want Acme Cloud", usData["highlightBrand"])
		}
		reqs := f.dfs.recordedLLMRequests()
		if len(reqs) != 2 {
			t.Fatalf("US explore FetchLLMResponse calls = %d, want 2", len(reqs))
		}
		for _, r := range reqs {
			if !r.WebSearch {
				t.Errorf("model %s: WebSearch = false, want default true", r.Slug)
			}
			if r.WebSearchCountryISOCode != "US" {
				t.Errorf("model %s: WebSearchCountryISOCode = %q, want US", r.Slug, r.WebSearchCountryISOCode)
			}
		}
		usResults := usData["results"].([]any)
		if len(usResults) != 2 {
			t.Fatalf("US explore results len = %d, want 2", len(usResults))
		}
		for _, rawRes := range usResults {
			m := rawRes.(map[string]any)
			if m["status"] != "ok" || m["webSearch"] != true || m["webSearchCountryCode"] != "US" {
				t.Fatalf("unexpected US model result: %+v", m)
			}
			if m["brandMentioned"] != true {
				t.Errorf("model %v: brandMentioned = %v, want true", m["model"], m["brandMentioned"])
			}
			if spans, ok := m["highlightSpans"].([]any); !ok || len(spans) == 0 {
				t.Errorf("model %v: highlightSpans = %v, want non-empty", m["model"], m["highlightSpans"])
			}
			if cites, ok := m["citations"].([]any); !ok || len(cites) != 1 || cites[0].(map[string]any)["matchedBrand"] != true {
				t.Errorf("model %v: citations = %v, want 1 matchedBrand citation", m["model"], m["citations"])
			}
		}

		// 2. Cache hit with a different highlightBrand re-applies brand highlighting at $0.
		f.dfs.resetRequests()
		cachedData := f.invokeOK(t, httpCtx, "explore_prompt", fmt.Sprintf(`{
			"projectId": %q,
			"prompt": "best b2b observability platform",
			"models": ["chat_gpt", "claude"],
			"highlightBrand": "Unrelated Corp"
		}`, usProj.ID))
		if len(f.dfs.recordedLLMRequests()) != 0 {
			t.Fatalf("expected 0 live calls on 7d cache hit, got %d", len(f.dfs.recordedLLMRequests()))
		}
		for _, rawRes := range cachedData["results"].([]any) {
			m := rawRes.(map[string]any)
			if m["cacheHit"] != true || m["brandMentioned"] != false {
				t.Errorf("cached model %v = %+v, want cacheHit=true brandMentioned=false", m["model"], m)
			}
			if spans, ok := m["highlightSpans"].([]any); !ok || len(spans) != 0 {
				t.Errorf("cached model %v highlightSpans = %v, want non-nil empty []", m["model"], m["highlightSpans"])
			}
		}

		// 3. NG project: omitting webSearchCountryCode with ["chat_gpt","claude"] auto-resolves ""
		// because Claude does not allow NG, so both models succeed with empty country code.
		f.dfs.resetRequests()
		ngAutoData := f.invokeOK(t, httpCtx, "explore_prompt", fmt.Sprintf(`{
			"projectId": %q,
			"prompt": "best b2b analytics platform",
			"models": ["chat_gpt", "claude"]
		}`, ngProj.ID))
		ngReqs := f.dfs.recordedLLMRequests()
		if len(ngReqs) != 2 {
			t.Fatalf("NG auto-resolve FetchLLMResponse calls = %d, want 2", len(ngReqs))
		}
		for _, r := range ngReqs {
			if r.WebSearchCountryISOCode != "" {
				t.Errorf("NG auto-resolve model %s: WebSearchCountryISOCode = %q, want empty", r.Slug, r.WebSearchCountryISOCode)
			}
		}
		for _, rawRes := range ngAutoData["results"].([]any) {
			m := rawRes.(map[string]any)
			if m["status"] != "ok" {
				t.Errorf("NG auto-resolve model %v status = %v, want ok", m["model"], m["status"])
			}
		}

		// 4. Explicit webSearchCountryCode="NG" with ["chat_gpt","claude"]: ChatGPT succeeds with
		// NG while Claude returns isolated UNSUPPORTED_COUNTRY error without calling DataForSEO.
		f.dfs.resetRequests()
		ngExplicitData := f.invokeOK(t, httpCtx, "explore_prompt", fmt.Sprintf(`{
			"projectId": %q,
			"prompt": "best b2b billing software",
			"models": ["chat_gpt", "claude"],
			"webSearchCountryCode": "NG"
		}`, usProj.ID))
		expReqs := f.dfs.recordedLLMRequests()
		if len(expReqs) != 1 || expReqs[0].Slug != aivis.ModelSlugChatGPT || expReqs[0].WebSearchCountryISOCode != "NG" {
			t.Fatalf("explicit NG FetchLLMResponse calls = %+v, want only chat_gpt with NG", expReqs)
		}
		expResults := ngExplicitData["results"].([]any)
		if len(expResults) != 2 {
			t.Fatalf("explicit NG results len = %d, want 2", len(expResults))
		}
		gptRes := expResults[0].(map[string]any)
		claudeRes := expResults[1].(map[string]any)
		if gptRes["model"] != "chat_gpt" || gptRes["status"] != "ok" || gptRes["webSearchCountryCode"] != "NG" {
			t.Fatalf("explicit NG chat_gpt result = %+v", gptRes)
		}
		if claudeRes["model"] != "claude" || claudeRes["status"] != "error" || claudeRes["errorCode"] != aivis.CodeUnsupportedCountry {
			t.Fatalf("explicit NG claude result = %+v, want isolated UNSUPPORTED_COUNTRY", claudeRes)
		}
		if _, ok := claudeRes["citations"].([]any); !ok {
			t.Errorf("error card citations must be non-nil array, got %T", claudeRes["citations"])
		}
		if _, ok := claudeRes["fanOutQueries"].([]any); !ok {
			t.Errorf("error card fanOutQueries must be non-nil array, got %T", claudeRes["fanOutQueries"])
		}
		if _, ok := claudeRes["highlightSpans"].([]any); !ok {
			t.Errorf("error card highlightSpans must be non-nil array, got %T", claudeRes["highlightSpans"])
		}

		// 5. Per-model upstream failure isolates into UPSTREAM_ERROR without blocking sibling model.
		f.dfs.mu.Lock()
		f.dfs.fetchLLMFn = func(_ context.Context, req aivis.LLMResponseReq) (aivis.LLMResponseResult, error) {
			if req.Slug == aivis.ModelSlugPerplexity {
				return aivis.LLMResponseResult{}, fmt.Errorf("%w: temporary timeout", domain.ErrExternalUnavailable)
			}
			return aivis.LLMResponseResult{
				TaskID:    "task-ok",
				ModelName: req.ModelName,
				Result:    json.RawMessage(`{"model_name":"gpt-5.4","output_tokens":42,"web_search":true,"items":[{"type":"message","sections":[{"text":"Solid B2B SaaS option."}]}]}`),
			}, nil
		}
		f.dfs.mu.Unlock()
		isoData := f.invokeOK(t, httpCtx, "explore_prompt", fmt.Sprintf(`{
			"projectId": %q,
			"prompt": "isolated upstream error test prompt",
			"models": ["chat_gpt", "perplexity"]
		}`, usProj.ID))
		isoResults := isoData["results"].([]any)
		if isoResults[0].(map[string]any)["status"] != "ok" ||
			isoResults[1].(map[string]any)["status"] != "error" ||
			isoResults[1].(map[string]any)["errorCode"] != aivis.CodeUpstreamError {
			t.Fatalf("isolated upstream failure results = %+v", isoResults)
		}
		f.dfs.mu.Lock()
		f.dfs.fetchLLMFn = nil
		f.dfs.mu.Unlock()

		// 6. Invalid models, whitespace prompt, unknown projectId, unconfigured provider, budget exceeded.
		badModelOut := f.invoke(t, httpCtx, "explore_prompt", fmt.Sprintf(`{"projectId":%q,"prompt":"test","models":["chatgpt"]}`, usProj.ID))
		if !badModelOut.IsError || wireMap(t, badModelOut.StructuredContent)["code"] != "input_validation" {
			t.Fatalf("invalid models = %+v, want input_validation", badModelOut.StructuredContent)
		}
		blankPromptOut := f.invoke(t, httpCtx, "explore_prompt", fmt.Sprintf(`{"projectId":%q,"prompt":"   "}`, usProj.ID))
		if !blankPromptOut.IsError || wireMap(t, blankPromptOut.StructuredContent)["code"] != "validation_error" {
			t.Fatalf("blank prompt = %+v, want validation_error", blankPromptOut.StructuredContent)
		}
		notFoundOut := f.invoke(t, httpCtx, "explore_prompt", fmt.Sprintf(`{"projectId":%q,"prompt":"test"}`, uuid.New()))
		if !notFoundOut.IsError || wireMap(t, notFoundOut.StructuredContent)["code"] != "not_found" {
			t.Fatalf("unknown projectId = %+v, want not_found", notFoundOut.StructuredContent)
		}
		f.dfs.setConfigured(false)
		unconfOut := f.invoke(t, httpCtx, "explore_prompt", fmt.Sprintf(`{"projectId":%q,"prompt":"unconfigured check prompt"}`, usProj.ID))
		if !unconfOut.IsError || wireMap(t, unconfOut.StructuredContent)["code"] != aivis.CodeProviderNotConfigured {
			t.Fatalf("unconfigured provider = %+v, want PROVIDER_NOT_CONFIGURED", unconfOut.StructuredContent)
		}
		f.dfs.setConfigured(true)
		f.budget.setErr(fmt.Errorf("%w: daily limit reached", domain.ErrBudgetExceeded))
		budgetOut := f.invoke(t, httpCtx, "explore_prompt", fmt.Sprintf(`{"projectId":%q,"prompt":"budget exceeded check prompt"}`, usProj.ID))
		if !budgetOut.IsError || wireMap(t, budgetOut.StructuredContent)["code"] != aivis.CodeCostLimitExceeded {
			t.Fatalf("budget exceeded = %+v, want COST_LIMIT_EXCEEDED", budgetOut.StructuredContent)
		}
		f.budget.setErr(nil)
	})

	t.Run("research_ai_visibility_prompts_zero_volume_and_cache", func(t *testing.T) {
		f := newAIVisMCPFixture(t, baseTime)
		proj := f.createProject(t, "Acme Cloud", "acme.io")

		out := f.invoke(t, httpCtx, "research_ai_visibility_prompts", fmt.Sprintf(`{
			"projectId": %q,
			"keyword": "B2B Observability"
		}`, proj.ID))
		if out.IsError {
			t.Fatalf("research_ai_visibility_prompts failed: %s (%+v)", out.Text, out.StructuredContent)
		}
		assertNoFabricatedVolumeLeak(t, "research_ai_visibility_prompts", out.Text, out.StructuredContent)
		env := wireMap(t, out.StructuredContent)
		assertNoAIVisSnakeCaseKeys(t, "research_ai_visibility_prompts", env)
		data := env["data"].(map[string]any)

		if data["keyword"] != "b2b observability" {
			t.Fatalf("keyword = %v, want normalized 'b2b observability'", data["keyword"])
		}
		cacheHit := data["cacheHit"].(map[string]any)
		if cacheHit["stage1"] != false || cacheHit["stage2"] != false {
			t.Fatalf("first call cacheHit = %+v, want false/false", cacheHit)
		}
		metaObj, ok := data["meta"].(map[string]any)
		if !ok || metaObj["degraded"] != false {
			t.Fatalf("meta = %+v, want degraded=false", data["meta"])
		}
		if _, ok := data["semanticTopics"].([]any); !ok {
			t.Fatalf("semanticTopics = %T, want non-nil array", data["semanticTopics"])
		}
		prompts := data["prompts"].([]any)
		if len(prompts) != 1 {
			t.Fatalf("merged prompts len = %d, want 1 (two near-duplicates merged): %+v", len(prompts), prompts)
		}
		first := prompts[0].(map[string]any)
		if first["ownDomainCited"] != true || first["brandMentioned"] != true {
			t.Fatalf("first prompt flags = %+v, want ownDomainCited=true brandMentioned=true", first)
		}
		if variants := first["variants"].([]any); len(variants) != 1 {
			t.Fatalf("first prompt variants = %+v, want 1 merged variant", variants)
		}
		if sources := first["sources"].([]any); len(sources) != 2 {
			t.Fatalf("first prompt sources = %+v, want 2 (google wrapper dropped)", sources)
		}

		// Second call hits both Stage-1 and Stage-2 24h caches with zero extra upstream calls.
		mentionsBefore := f.dfs.recordedMentionsCalls()
		filterBefore := f.llm.recordedFilterCalls()
		out2 := f.invoke(t, httpCtx, "research_ai_visibility_prompts", fmt.Sprintf(`{
			"projectId": %q,
			"keyword": "b2b observability"
		}`, proj.ID))
		if out2.IsError {
			t.Fatalf("cached research_ai_visibility_prompts failed: %s", out2.Text)
		}
		assertNoFabricatedVolumeLeak(t, "research_ai_visibility_prompts cached", out2.Text, out2.StructuredContent)
		cacheHit2 := wireMap(t, out2.StructuredContent)["data"].(map[string]any)["cacheHit"].(map[string]any)
		if cacheHit2["stage1"] != true || cacheHit2["stage2"] != true {
			t.Fatalf("second call cacheHit = %+v, want true/true", cacheHit2)
		}
		if f.dfs.recordedMentionsCalls() != mentionsBefore || f.llm.recordedFilterCalls() != filterBefore {
			t.Fatalf("expected 0 extra calls on cache hit, got mentions=%d filter=%d",
				f.dfs.recordedMentionsCalls()-mentionsBefore, f.llm.recordedFilterCalls()-filterBefore)
		}

		// Error mapping: unknown project, provider unconfigured, budget exceeded, upstream unavailable.
		nfOut := f.invoke(t, httpCtx, "research_ai_visibility_prompts", fmt.Sprintf(`{"projectId":%q,"keyword":"saas"}`, uuid.New()))
		if !nfOut.IsError || wireMap(t, nfOut.StructuredContent)["code"] != "not_found" {
			t.Fatalf("unknown project = %+v, want not_found", nfOut.StructuredContent)
		}
		f.dfs.setConfigured(false)
		pcOut := f.invoke(t, httpCtx, "research_ai_visibility_prompts", fmt.Sprintf(`{"projectId":%q,"keyword":"fresh unconfigured kw"}`, proj.ID))
		if !pcOut.IsError || wireMap(t, pcOut.StructuredContent)["code"] != aivis.CodeProviderNotConfigured {
			t.Fatalf("unconfigured = %+v, want PROVIDER_NOT_CONFIGURED", pcOut.StructuredContent)
		}
		f.dfs.setConfigured(true)
		f.budget.setErr(fmt.Errorf("%w: over budget", domain.ErrBudgetExceeded))
		bgOut := f.invoke(t, httpCtx, "research_ai_visibility_prompts", fmt.Sprintf(`{"projectId":%q,"keyword":"fresh budget kw"}`, proj.ID))
		if !bgOut.IsError || wireMap(t, bgOut.StructuredContent)["code"] != aivis.CodeCostLimitExceeded {
			t.Fatalf("budget exceeded = %+v, want COST_LIMIT_EXCEEDED", bgOut.StructuredContent)
		}
		f.budget.setErr(nil)
		f.dfs.mu.Lock()
		f.dfs.mentionsFn = func(context.Context, aivis.MentionsSearchReq) ([]aivis.MentionItem, float64, error) {
			return nil, 0, fmt.Errorf("%w: mentions down", domain.ErrExternalUnavailable)
		}
		f.dfs.mu.Unlock()
		upOut := f.invoke(t, httpCtx, "research_ai_visibility_prompts", fmt.Sprintf(`{"projectId":%q,"keyword":"fresh upstream err kw"}`, proj.ID))
		if !upOut.IsError || wireMap(t, upOut.StructuredContent)["code"] != "upstream_unavailable" {
			t.Fatalf("upstream error = %+v, want upstream_unavailable", upOut.StructuredContent)
		}
	})

	t.Run("complete_ai_research_setup_review_ready_and_never_runs_baseline", func(t *testing.T) {
		f := newAIVisMCPFixture(t, baseTime)

		// 1. Domainless project -> RequireDomain=true validation_error.
		noDomProj := f.createProject(t, "No Domain", "")
		noDomOut := f.invoke(t, httpCtx, "complete_ai_research_setup", fmt.Sprintf(`{"projectId":%q}`, noDomProj.ID))
		if !noDomOut.IsError {
			t.Fatalf("expected IsError for domainless project, got %+v", noDomOut.StructuredContent)
		}
		noDomSC := wireMap(t, noDomOut.StructuredContent)
		if noDomSC["code"] != "validation_error" || !strings.Contains(noDomOut.Text, "Set your project's website before generating keywords.") {
			t.Fatalf("domainless error = %+v (text=%q)", noDomSC, noDomOut.Text)
		}

		// 2. Project with domain but missing overview & competitors -> status="review" + camelCase draft.
		revProj := f.createProject(t, "Acme Cloud", "acme.io")
		revData := f.invokeOK(t, httpCtx, "complete_ai_research_setup", fmt.Sprintf(`{"projectId":%q}`, revProj.ID))
		if revData["status"] != "review" {
			t.Fatalf("missing context status = %v, want review", revData["status"])
		}
		reviewObj, ok := revData["review"].(map[string]any)
		if !ok || reviewObj == nil {
			t.Fatalf("review = %v, want non-nil camelCase draft object", revData["review"])
		}
		for _, key := range []string{"name", "domain", "overview", "competitors", "preserveCompetitors", "suggestedTopics", "suggestedKeywords"} {
			if _, exists := reviewObj[key]; !exists {
				t.Errorf("review draft missing camelCase key %q: %+v", key, reviewObj)
			}
		}
		if _, opts := f.researcher.recordedCalls(); !opts.PromptSavedTopics {
			t.Errorf("WebsiteResearcher PromptSavedTopics = false, want true")
		}
		if runs, err := f.bundle.AIVisRepo.ListRuns(context.Background(), revProj.ID, 10); err != nil || len(runs) != 0 {
			t.Fatalf("review setup must not create runs: len=%d err=%v", len(runs), err)
		}

		// 3. Project with domain + overview + competitors -> status="ready", review=nil,
		// seeds tracker & keywords, and NEVER enqueues a paid baseline run (RunSeededTracking=false).
		readyProj := f.createProject(t, "Acme Cloud Ready", "acme.io")
		overviewKey := projctx.SectionBusinessOverview
		overviewText := "Acme Cloud is a B2B SaaS distributed tracing platform."
		compName := "Rival Labs"
		if _, err := f.projCtx.Update(context.Background(), readyProj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: &overviewKey, Content: &overviewText},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "rival.example.com", Name: &compName}}},
		}, projctx.AuthorUser); err != nil {
			t.Fatalf("seed context: %v", err)
		}

		readyData := f.invokeOK(t, httpCtx, "complete_ai_research_setup", fmt.Sprintf(`{"projectId":%q}`, readyProj.ID))
		if readyData["status"] != "ready" || readyData["review"] != nil {
			t.Fatalf("complete context setup = %+v, want status=ready review=nil", readyData)
		}
		kws := readyData["keywords"].([]any)
		if len(kws) == 0 {
			t.Fatalf("complete context setup returned empty keywords")
		}
		tracker, err := f.bundle.AIVisRepo.GetTrackerByProject(context.Background(), readyProj.ID)
		if err != nil || tracker == nil {
			t.Fatalf("expected seeded tracker after ready setup, got tracker=%v err=%v", tracker, err)
		}
		if runs, err := f.bundle.AIVisRepo.ListRuns(context.Background(), readyProj.ID, 10); err != nil || len(runs) != 0 {
			t.Fatalf("complete_ai_research_setup MUST NEVER start a baseline run: runs=%d err=%v", len(runs), err)
		}
		if jobList, _, err := f.jobsRepo.ListJobs(context.Background(), jobs.ListJobsFilter{ProjectID: &readyProj.ID}); err != nil || len(jobList) != 0 {
			t.Fatalf("complete_ai_research_setup MUST NEVER enqueue a job: jobs=%d err=%v", len(jobList), err)
		}

		// 4. Repeat call when tracker exists -> short-circuits at $0 (no extra researcher call).
		callsBefore, _ := f.researcher.recordedCalls()
		shortData := f.invokeOK(t, httpCtx, "complete_ai_research_setup", fmt.Sprintf(`{"projectId":%q}`, readyProj.ID))
		callsAfter, _ := f.researcher.recordedCalls()
		if shortData["status"] != "ready" || shortData["review"] != nil || callsAfter != callsBefore {
			t.Fatalf("repeat setup = %+v (researcher calls %d -> %d), want $0 ready short-circuit", shortData, callsBefore, callsAfter)
		}
	})

	t.Run("update_ai_research_keywords_read_prepend_remove_and_errors", func(t *testing.T) {
		f := newAIVisMCPFixture(t, baseTime)
		proj := f.createProject(t, "Acme Cloud", "acme.io")

		// Seed tracker with active non-General topic "Observability".
		f.invokeOK(t, httpCtx, "save_ai_visibility_tracker", fmt.Sprintf(`{
			"projectId": %q,
			"engines": ["chatgpt"],
			"locationCode": 2840,
			"languageCode": "en",
			"prompts": [{"text": "best b2b observability platform", "topic": "Observability"}]
		}`, proj.ID))

		// 1. Both add and remove omitted -> $0 read returning trackedTopics with zero DB writes.
		readData := f.invokeOK(t, httpCtx, "update_ai_research_keywords", fmt.Sprintf(`{"projectId":%q}`, proj.ID))
		if gotKWs := readData["keywords"].([]any); len(gotKWs) != 1 || gotKWs[0] != "observability" {
			t.Fatalf("read-only keywords = %v, want [observability]", gotKWs)
		}
		if gotTopics := readData["trackedTopics"].([]any); len(gotTopics) != 1 || gotTopics[0] != "observability" {
			t.Fatalf("read-only trackedTopics = %v, want [observability]", gotTopics)
		}
		storedBefore, err := f.projects.Get(context.Background(), proj.ID, false)
		if err != nil {
			t.Fatalf("Get project: %v", err)
		}
		if storedBefore.AIResearchKeywords != nil && strings.TrimSpace(*storedBefore.AIResearchKeywords) != "" {
			t.Fatalf("read-only call unexpectedly wrote ai_research_keywords = %q", *storedBefore.AIResearchKeywords)
		}

		// 2. Add keywords -> saved normalized.
		add1 := f.invokeOK(t, httpCtx, "update_ai_research_keywords", fmt.Sprintf(`{
			"projectId": %q,
			"add": ["B2B Telemetry", "Cloud Logging"]
		}`, proj.ID))
		if got := add1["keywords"].([]any); len(got) != 3 || got[0] != "b2b telemetry" || got[1] != "cloud logging" || got[2] != "observability" {
			t.Fatalf("add1 keywords = %v", got)
		}

		// 3. Add existing + new -> prepends/moves to top!
		add2 := f.invokeOK(t, httpCtx, "update_ai_research_keywords", fmt.Sprintf(`{
			"projectId": %q,
			"add": ["Cloud Logging", "Distributed Tracing"]
		}`, proj.ID))
		if got := add2["keywords"].([]any); len(got) != 4 || got[0] != "cloud logging" || got[1] != "distributed tracing" || got[2] != "b2b telemetry" {
			t.Fatalf("add2 prepend keywords = %v", got)
		}

		// 4. Remove deletes matching saved keyword.
		rem := f.invokeOK(t, httpCtx, "update_ai_research_keywords", fmt.Sprintf(`{
			"projectId": %q,
			"remove": ["B2B Telemetry"]
		}`, proj.ID))
		for _, item := range rem["keywords"].([]any) {
			if item == "b2b telemetry" {
				t.Fatalf("removed keyword still present: %v", rem["keywords"])
			}
		}

		// 5. Rejects len(add) > 100 and unknown projectId.
		tooMany := make([]string, 101)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf(`"kw-%d"`, i)
		}
		overOut := f.invoke(t, httpCtx, "update_ai_research_keywords", fmt.Sprintf(`{"projectId":%q,"add":[%s]}`, proj.ID, strings.Join(tooMany, ",")))
		if !overOut.IsError || wireMap(t, overOut.StructuredContent)["code"] != "input_validation" {
			t.Fatalf("len(add)>100 = %+v, want input_validation", overOut.StructuredContent)
		}
		nfOut := f.invoke(t, httpCtx, "update_ai_research_keywords", fmt.Sprintf(`{"projectId":%q}`, uuid.New()))
		if !nfOut.IsError || wireMap(t, nfOut.StructuredContent)["code"] != "not_found" {
			t.Fatalf("unknown projectId = %+v, want not_found", nfOut.StructuredContent)
		}
	})

	t.Run("transport_parity_inmem_stdio_and_http_for_all_16_tools", func(t *testing.T) {
		clientInfo := &mcp.Implementation{Name: "aivis-group4-parity-client", Version: "1"}
		got := map[string][]map[string]any{}

		// 1. In-memory transport.
		{
			f := newAIVisMCPFixture(t, baseTime)
			p := f.createProject(t, "Acme Cloud", "acme.io")
			srv := NewServer(f.reg, ServerOptions{
				Version: "0.2.0-test",
				Source:  SourceStdio,
				BaseURL: "http://127.0.0.1:7810",
				Logger:  discardLogger(),
			})
			cs := connectInMemory(t, srv, mcp.NewClient(clientInfo, nil))
			got["inmem"] = runAIVisGroup4CompletionScenario(t, "inmem", cs, p.ID.String())
		}

		// 2. Stdio transport (verifying stdout carries ONLY JSON-RPC 2.0 frames).
		{
			f := newAIVisMCPFixture(t, baseTime)
			p := f.createProject(t, "Acme Cloud", "acme.io")
			srv := NewServer(f.reg, ServerOptions{
				Version: "0.2.0-test",
				Source:  SourceStdio,
				BaseURL: "http://127.0.0.1:7810",
				Logger:  discardLogger(),
			})
			stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
				return srv.Run(context.Background(), &mcp.IOTransport{
					Reader: io.NopCloser(stdin),
					Writer: aivisNopWriteCloser{stdout},
				})
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
			if err != nil {
				stdio.CloseStdin()
				cancel()
				t.Fatalf("stdio connect: %v", err)
			}
			got["stdio"] = runAIVisGroup4CompletionScenario(t, "stdio", cs, p.ID.String())
			stdio.CloseStdin()
			if err := stdio.Wait(10 * time.Second); err != nil {
				cancel()
				t.Fatalf("stdio wait: %v", err)
			}
			_ = cs.Close()
			cancel()

			rawStdout := stdio.Stdout.String()
			if strings.TrimSpace(rawStdout) == "" {
				t.Fatal("stdio stdout is empty")
			}
			for i, line := range strings.Split(strings.TrimSuffix(rawStdout, "\n"), "\n") {
				var frame map[string]any
				if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
					t.Fatalf("stdio stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
				}
			}
		}

		// 3. Streamable HTTP /mcp transport using netguard loopback test client.
		{
			f := newAIVisMCPFixture(t, baseTime)
			p := f.createProject(t, "Acme Cloud", "acme.io")
			srv := NewServer(f.reg, ServerOptions{
				Version: "0.2.0-test",
				Source:  SourceHTTP,
				BaseURL: "http://127.0.0.1:7810",
				Logger:  discardLogger(),
			})
			mux := http.NewServeMux()
			mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				return srv
			}, &mcp.StreamableHTTPOptions{
				JSONResponse: true,
				Logger:       discardLogger(),
			}))
			ts := httptest.NewServer(mux)
			defer ts.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   ts.URL + "/mcp",
				HTTPClient: netguard.NewTestClientAllowLoopback().HTTPClient(),
			}, nil)
			if err != nil {
				t.Fatalf("streamable HTTP connect: %v", err)
			}
			got["http"] = runAIVisGroup4CompletionScenario(t, "http", cs, p.ID.String())
			if err := cs.Close(); err != nil {
				t.Fatalf("streamable HTTP close: %v", err)
			}
		}

		want := got["inmem"]
		for _, label := range []string{"stdio", "http"} {
			if !reflect.DeepEqual(want, got[label]) {
				w, _ := json.MarshalIndent(want, "", "  ")
				g, _ := json.MarshalIndent(got[label], "", "  ")
				t.Fatalf("Group 4 stateless MCP parity mismatch between inmem and %s:\ninmem:\n%s\n%s:\n%s", label, w, label, g)
			}
		}
	})
}
