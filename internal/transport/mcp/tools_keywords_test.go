package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

type kwStaticSettings struct {
	settings external.RuntimeSettings
}

func (s kwStaticSettings) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return s.settings, nil
}

type kwNopWriteCloser struct {
	io.Writer
}

func (kwNopWriteCloser) Close() error { return nil }

type kwRecordingScraper struct {
	calls atomic.Int32
}

func (s *kwRecordingScraper) ScrapeOnboarding(_ context.Context, rawTarget string, _ scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
	s.calls.Add(1)
	if strings.Contains(rawTarget, "rival-crm.example.com") {
		title := "RivalCRM — B2B Revenue Platform"
		return scrape.SiteReadResult{
			Pages: []scrape.ScrapedPage{
				{
					URL:   "https://rival-crm.example.com/",
					Title: &title,
					Text:  "Competing B2B CRM platform for mid-market sales teams. RivalCRM helps B2B SaaS teams automate pipeline tracking.",
				},
			},
		}, nil
	}
	title := "Acme Cloud — B2B SaaS Revenue Operations"
	return scrape.SiteReadResult{
		Pages: []scrape.ScrapedPage{
			{
				URL:   "https://acme-b2b.example.com/",
				Title: &title,
				Text:  "Automated revenue intelligence for B2B SaaS teams. Acme Cloud provides B2B SaaS pipeline analytics and forecasting.",
			},
		},
	}, nil
}

type kwScriptedLLM struct {
	mu    sync.Mutex
	calls int
}

func (l *kwScriptedLLM) Complete(_ context.Context, req external.LLMRequest) (external.LLMResponse, error) {
	l.mu.Lock()
	l.calls++
	l.mu.Unlock()

	hasReadToolResult := false
	hasSearchToolResult := false
	for _, msg := range req.Messages {
		if msg.Role == "tool" {
			if strings.Contains(msg.Content, "rival-crm.example.com") && strings.Contains(msg.Content, "RivalCRM") {
				hasReadToolResult = true
			}
			if strings.Contains(msg.Content, "results") && strings.Contains(msg.Content, "rival-crm.example.com") {
				hasSearchToolResult = true
			}
		}
	}

	if !hasSearchToolResult && len(req.Tools) > 0 {
		return external.LLMResponse{
			ToolCalls: []external.LLMToolCall{
				{
					ID:   "call_search_1",
					Type: "function",
					Function: external.LLMFunctionCall{
						Name:      "search_competitors",
						Arguments: `{"queries":["b2b saas revenue intelligence platform"]}`,
					},
				},
			},
			FinishReason: "tool_calls",
		}, nil
	}
	if !hasReadToolResult && len(req.Tools) > 0 {
		return external.LLMResponse{
			ToolCalls: []external.LLMToolCall{
				{
					ID:   "call_read_1",
					Type: "function",
					Function: external.LLMFunctionCall{
						Name:      "read_business_sites",
						Arguments: `{"domains":["rival-crm.example.com"]}`,
					},
				},
			},
			FinishReason: "tool_calls",
		}, nil
	}

	payload := map[string]any{
		"name":     "Acme Cloud",
		"overview": "Acme Cloud provides B2B SaaS revenue intelligence and pipeline forecasting software for mid-market sales teams.",
		"competitors": []map[string]any{
			{
				"name":      "RivalCRM",
				"domain":    "rival-crm.example.com",
				"notes":     "Mid-market B2B CRM competitor.",
				"sourceUrl": "https://rival-crm.example.com/",
			},
		},
		"suggestedTopics": []map[string]any{
			{
				"name": "revenue intelligence",
				"prompts": []string{
					"What are the top B2B revenue intelligence tools for SaaS?",
					"How do mid-market sales teams compare pipeline forecasting platforms?",
					"Which revenue intelligence platform integrates cleanly with CRM pipelines?",
					"What features matter most in B2B revenue intelligence software?",
					"How do RevOps leaders evaluate sales forecasting accuracy tools?",
				},
			},
		},
		"suggestedKeywords": []string{"b2b crm software", "revenue intelligence", "pipeline analytics"},
	}
	raw, _ := json.Marshal(payload)
	return external.LLMResponse{Content: string(raw)}, nil
}

func (l *kwScriptedLLM) Calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

type kwRecordingTrackingSeeder struct {
	mu                sync.Mutex
	prepareCalls      int
	startBaselineCall int
}

func (s *kwRecordingTrackingSeeder) PrepareAndWriteSeededTracker(_ context.Context, _ projects.Project, _ []projctx.SuggestedTopicDraft) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prepareCalls++
	return true, nil
}

func (s *kwRecordingTrackingSeeder) StartSeededBaselineRun(_ context.Context, _ uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startBaselineCall++
}

func (s *kwRecordingTrackingSeeder) Snapshot() (prepareCalls, startCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prepareCalls, s.startBaselineCall
}

type kwMCPFixture struct {
	bundle   *db.Bundle
	srv      *dummyvendor.Server
	clk      *fakeclock.Clock
	scraper  *kwRecordingScraper
	llm      *kwScriptedLLM
	seeder   *kwRecordingTrackingSeeder
	projects *projects.Service
	context  *projctx.Service
	website  *projctx.WebsiteService
	keywords *keywords.Service
	reg      *Registry
	logs     *bytes.Buffer
	project  projects.Project
}

func newKeywordsMCPFixture(t *testing.T, srv *dummyvendor.Server, mutateSettings func(*external.RuntimeSettings)) *kwMCPFixture {
	t.Helper()
	if srv == nil {
		srv = dummyvendor.New(t)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	bundle, _ := openMCPSQLiteBundle(t)
	projSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projSvc)

	dom := "acme-b2b.example.com"
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "Acme B2B Project",
		Domain: &dom,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	settings := external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "test-dfs-password",
		DataForSEOBaseURL:  srv.URL(),
		OpenRouterAPIKey:   "test-openrouter-key",
		OpenRouterBaseURL:  srv.URL(),
		SingleCallUSDLimit: 5.00,
		DailyUSDLimit:      25.00,
	}
	if mutateSettings != nil {
		mutateSettings(&settings)
	}
	sp := kwStaticSettings{settings: settings}
	guard := external.NewBudgetGuard(bundle.SpendLedger, sp, external.WithBudgetClock(clk.Now))
	dfs := external.NewDataForSEOClient(
		sp,
		guard,
		cache,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
		)),
		external.WithDataForSEOClock(clk.Now, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
	)
	provReg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}

	scraper := &kwRecordingScraper{}
	llm := &kwScriptedLLM{}
	seeder := &kwRecordingTrackingSeeder{}
	websiteSvc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
		Projects:       projSvc,
		Store:          bundle.Context,
		Scraper:        scraper,
		LLM:            llm,
		DataForSEO:     dfs,
		BudgetGuard:    guard,
		TrackingSeeder: seeder,
		Clock:          clk.Now,
		Sleep:          func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Logger:         slog.New(slog.DiscardHandler),
	})

	locCat := keywords.NewLocationCatalog(dfs, cache)
	kwSvc := keywords.NewService(keywords.ServiceOptions{
		Repo:              bundle.KeywordsRepo,
		Projects:          projSvc,
		Cache:             cache,
		DataForSEO:        dfs,
		BudgetGuard:       guard,
		Locations:         locCat,
		RegistryProvider:  func() *provider.Registry { return provReg },
		WebsiteResearcher: websiteSvc,
		Clock:             clk.Now,
		Sleep:             func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Logger:            slog.New(slog.DiscardHandler),
	})

	logs := &bytes.Buffer{}
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{
			Projects: projSvc,
			Context:  ctxSvc,
			Website:  websiteSvc,
		},
		KeywordsToolDeps: KeywordsToolDeps{
			Keywords: kwSvc,
		},
		Logger: newCapturingLogger(logs),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}

	return &kwMCPFixture{
		bundle:   bundle,
		srv:      srv,
		clk:      clk,
		scraper:  scraper,
		llm:      llm,
		seeder:   seeder,
		projects: projSvc,
		context:  ctxSvc,
		website:  websiteSvc,
		keywords: kwSvc,
		reg:      reg,
		logs:     logs,
		project:  proj,
	}
}

func (f *kwMCPFixture) invoke(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out, err := f.reg.Invoke(ctx, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Invoke(%s): protocol error %v", tool, err)
	}
	return out
}

func (f *kwMCPFixture) invokeOK(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out := f.invoke(t, ctx, tool, args)
	if out.IsError {
		t.Fatalf("Invoke(%s, %s) IsError: %s", tool, args, out.Text)
	}
	return out
}

func kwInlineCassette(t *testing.T, method, name, path string, status int, body any) dummyvendor.Cassette {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal inline cassette %s: %v", name, err)
	}
	headers := map[string]string{
		"Authorization": "Basic *",
		"Accept":        "application/json",
	}
	if method == http.MethodPost {
		headers["Content-Type"] = "application/json"
	}
	return dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       name,
		Provenance: "inline mcp keywords test fixture",
		Request: dummyvendor.RequestSpec{
			Method:  method,
			Path:    path,
			Headers: headers,
		},
		Response: dummyvendor.ResponseSpec{
			Status:  status,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		},
	}
}

func kwLabsTaskEnvelope(path []string, cost float64, result any) map[string]any {
	return map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           cost,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{
			{
				"id":             "11111111-1111-4111-8111-111111111111",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           cost,
				"path":           path,
				"result_count":   1,
				"result":         []any{result},
			},
		},
	}
}

func kwLabsItem(kw string, vol int, cpc, comp float64, kd int, intent string) map[string]any {
	return map[string]any{
		"keyword": kw,
		"keyword_info": map[string]any{
			"search_volume": vol,
			"cpc":           cpc,
			"competition":   comp,
			"monthly_searches": []map[string]any{
				{"year": 2026, "month": 10, "search_volume": vol},
				{"year": 2026, "month": 9, "search_volume": vol - 50},
			},
		},
		"keyword_properties": map[string]any{
			"keyword_difficulty": kd,
		},
		"search_intent_info": map[string]any{
			"main_intent": intent,
		},
	}
}

func enqueueStandardWebsiteAndKeywordsCassettes(t *testing.T, srv *dummyvendor.Server) {
	t.Helper()
	// 1. Live SERP for website research search_competitors.
	srv.Enqueue(kwInlineCassette(t, http.MethodPost, "website-serp", "/v3/serp/google/organic/live/advanced", http.StatusOK, kwLabsTaskEnvelope(
		[]string{"v3", "serp", "google", "organic", "live", "advanced"},
		0.002,
		map[string]any{
			"items": []map[string]any{
				{
					"type":        "organic",
					"title":       "RivalCRM B2B Platform",
					"url":         "https://rival-crm.example.com/",
					"description": "Mid-market B2B CRM platform.",
				},
			},
		},
	)))

	// 2. Research seed 1 ("b2b crm software") — auto mode calls suggestions + ideas (>=5 non-seed avoids related fallback).
	srv.Enqueue(kwInlineCassette(t, http.MethodPost, "sugg-seed-1", "/v3/dataforseo_labs/google/keyword_suggestions/live", http.StatusOK, kwLabsTaskEnvelope(
		[]string{"v3", "dataforseo_labs", "google", "keyword_suggestions", "live"},
		0.0124,
		map[string]any{
			"seed_keyword":      "b2b crm software",
			"seed_keyword_data": kwLabsItem("b2b crm software", 5400, 12.5, 0.72, 61, "commercial"),
			"items": []map[string]any{
				kwLabsItem("b2b crm platform", 2400, 10.1, 0.65, 54, "commercial"),
				kwLabsItem("b2b crm pricing", 1300, 14.2, 0.81, 49, "transactional"),
				kwLabsItem("b2b crm comparison", 900, 8.5, 0.52, 42, "commercial"),
			},
		},
	)))
	srv.Enqueue(kwInlineCassette(t, http.MethodPost, "ideas-seed-1", "/v3/dataforseo_labs/google/keyword_ideas/live", http.StatusOK, kwLabsTaskEnvelope(
		[]string{"v3", "dataforseo_labs", "google", "keyword_ideas", "live"},
		0.0124,
		map[string]any{
			"items": []map[string]any{
				kwLabsItem("enterprise crm pipeline", 1800, 11.4, 0.68, 57, "commercial"),
				kwLabsItem("saas sales crm tools", 1100, 9.8, 0.59, 46, "commercial"),
				kwLabsItem("what is b2b crm", 2100, 3.2, 0.28, 31, "informational"),
			},
		},
	)))

	// 3. Research seed 2 ("revenue intelligence") — auto mode calls suggestions + ideas.
	srv.Enqueue(kwInlineCassette(t, http.MethodPost, "sugg-seed-2", "/v3/dataforseo_labs/google/keyword_suggestions/live", http.StatusOK, kwLabsTaskEnvelope(
		[]string{"v3", "dataforseo_labs", "google", "keyword_suggestions", "live"},
		0.0124,
		map[string]any{
			"seed_keyword":      "revenue intelligence",
			"seed_keyword_data": kwLabsItem("revenue intelligence", 3200, 15.0, 0.74, 63, "commercial"),
			"items": []map[string]any{
				kwLabsItem("revenue intelligence software", 1600, 16.4, 0.77, 59, "commercial"),
				kwLabsItem("revenue intelligence tools", 1400, 13.8, 0.71, 55, "commercial"),
				kwLabsItem("revenue intelligence guide", 750, 4.1, 0.30, 34, "informational"),
			},
		},
	)))
	srv.Enqueue(kwInlineCassette(t, http.MethodPost, "ideas-seed-2", "/v3/dataforseo_labs/google/keyword_ideas/live", http.StatusOK, kwLabsTaskEnvelope(
		[]string{"v3", "dataforseo_labs", "google", "keyword_ideas", "live"},
		0.0124,
		map[string]any{
			"items": []map[string]any{
				kwLabsItem("b2b forecasting software", 1900, 14.5, 0.69, 52, "commercial"),
				kwLabsItem("revops analytics platform", 820, 11.2, 0.58, 44, "commercial"),
				kwLabsItem("sales pipeline forecasting", 2600, 9.5, 0.61, 48, "informational"),
			},
		},
	)))

	// 4. SERP locations for unknown_location negative check.
	srv.Enqueue(kwInlineCassette(t, http.MethodGet, "serp-locations-us", "/v3/serp/google/locations/us", http.StatusOK, map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           0,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{
			{
				"id":             "22222222-2222-4222-8222-222222222222",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0,
				"result_count":   1,
				"result": []map[string]any{
					{
						"location_code":    1026339,
						"location_name":    "Austin,Texas,United States",
						"location_type":    "City",
						"country_iso_code": "US",
					},
				},
			},
		},
	}))

	// 5. Keyword metrics lookup (labs keyword_overview).
	srv.Enqueue(kwInlineCassette(t, http.MethodPost, "keyword-overview", "/v3/dataforseo_labs/google/keyword_overview/live", http.StatusOK, kwLabsTaskEnvelope(
		[]string{"v3", "dataforseo_labs", "google", "keyword_overview", "live"},
		0.01224,
		map[string]any{
			"items": []map[string]any{
				kwLabsItem("b2b crm software", 5400, 12.5, 0.72, 61, "commercial"),
				kwLabsItem("revenue intelligence", 3200, 15.0, 0.74, 63, "commercial"),
			},
		},
	)))
}

func TestMCPGroups1And2_WaveSafeSliceSchemaAndAnnotations(t *testing.T) {
	reg, err := NewDefaultRegistry(ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry(nil services): %v", err)
	}

	type specExpect struct {
		group           string
		proj, write     bool
		ro, destructive bool
		openWorld       bool
	}

	wantProjects := map[string]specExpect{
		"list_projects":              {group: "projects", proj: false, write: false, ro: true, destructive: false, openWorld: false},
		"create_project":             {group: "projects", proj: false, write: true, ro: false, destructive: false, openWorld: false},
		"get_project_context":        {group: "projects", proj: true, write: false, ro: true, destructive: false, openWorld: false},
		"update_project_context":     {group: "projects", proj: true, write: true, ro: false, destructive: true, openWorld: false},
		"research_project_website":   {group: "projects", proj: true, write: true, ro: false, destructive: false, openWorld: true},
		"save_project_website_setup": {group: "projects", proj: true, write: true, ro: false, destructive: true, openWorld: false},
	}
	wantKeywords := map[string]specExpect{
		"list_saved_keywords":    {group: "keywords", proj: true, write: false, ro: true, destructive: false, openWorld: false},
		"remove_saved_keywords":  {group: "keywords", proj: true, write: true, ro: false, destructive: true, openWorld: false},
		"get_suggested_keywords": {group: "keywords", proj: true, write: false, ro: true, destructive: false, openWorld: true},
		"research_keywords":      {group: "keywords", proj: true, write: true, ro: false, destructive: false, openWorld: true},
		"save_keywords":          {group: "keywords", proj: true, write: true, ro: false, destructive: true, openWorld: false},
		"get_keyword_metrics":    {group: "keywords", proj: true, write: true, ro: false, destructive: false, openWorld: true},
	}

	// Wave-safe slice verification: assert exact Group 1 (6/6) and Group 2 (6/6) slices without hardcoding global total.
	projSlice := reg.List(ListOptions{Groups: []string{"projects"}})
	wantProjNames := []string{
		"create_project",
		"get_project_context",
		"list_projects",
		"research_project_website",
		"save_project_website_setup",
		"update_project_context",
	}
	if got := defNames(projSlice); !slices.Equal(got, wantProjNames) {
		t.Fatalf("projects group = %v, want exact 6 tools %v", got, wantProjNames)
	}

	kwSlice := reg.List(ListOptions{Groups: []string{"keywords"}})
	wantKWNames := []string{
		"get_keyword_metrics",
		"get_suggested_keywords",
		"list_saved_keywords",
		"remove_saved_keywords",
		"research_keywords",
		"save_keywords",
	}
	if got := defNames(kwSlice); !slices.Equal(got, wantKWNames) {
		t.Fatalf("keywords group = %v, want exact 6 tools %v", got, wantKWNames)
	}

	checkSlice := func(defs []ToolDefinition, want map[string]specExpect) {
		for _, def := range defs {
			w, ok := want[def.Name]
			if !ok {
				t.Errorf("unexpected tool %q in slice", def.Name)
				continue
			}
			if def.Group != w.group || def.RequiresProjectID != w.proj || def.IsWrite != w.write || def.IsWidget || def.WidgetSource {
				t.Errorf("%s: def metadata mismatch: group=%q proj=%v write=%v widget=%v source=%v",
					def.Name, def.Group, def.RequiresProjectID, def.IsWrite, def.IsWidget, def.WidgetSource)
			}
			wantAnn := ToolAnnotations{ReadOnlyHint: w.ro, DestructiveHint: w.destructive, OpenWorldHint: w.openWorld}
			if def.Annotations == nil || *def.Annotations != wantAnn {
				t.Errorf("%s: annotations = %+v, want %+v", def.Name, def.Annotations, wantAnn)
			}
			resolveDraft202012(t, def.Name+" input", def.InputSchema)
			resolveDraft202012(t, def.Name+" output", def.OutputSchema)
			if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
				t.Errorf("%s: output schema not open: %v", def.Name, err)
			}
			inObj := schemaObject(t, def.InputSchema)
			if inObj["additionalProperties"] != false {
				t.Errorf("%s: input schema must set additionalProperties: false", def.Name)
			}
			assertNoSnakeCaseKeys(t, def.Name+" input properties", inObj["properties"])
			if strings.Contains(string(def.OutputSchema), "projectId") {
				t.Errorf("%s: output schema must not mention projectId", def.Name)
			}
		}
	}
	checkSlice(projSlice, wantProjects)
	checkSlice(kwSlice, wantKeywords)

	// Verify SAM StripProjectID removes projectId from all RequiresProjectID tools in Groups 1 & 2.
	for _, grp := range []string{"projects", "keywords"} {
		for _, def := range reg.List(ListOptions{Groups: []string{grp}, StripProjectID: true}) {
			if strings.Contains(string(def.InputSchema), "projectId") {
				t.Errorf("%s (group %s): SAM stripped input schema still mentions projectId: %s", def.Name, grp, def.InputSchema)
			}
			resolveDraft202012(t, def.Name+" SAM input", def.InputSchema)
		}
	}
}

func TestMCPWebsiteAndKeywords_EndToEndAndTransportParity(t *testing.T) {
	uuidRe := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	tsRe := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	normalize := func(t *testing.T, v any) any {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal for normalize: %v", err)
		}
		s := uuidRe.ReplaceAllString(string(raw), "<uuid>")
		s = tsRe.ReplaceAllString(s, "<time>")
		var out any
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			t.Fatalf("unmarshal normalized: %v", err)
		}
		return out
	}

	type sessionTranscript struct {
		Calls map[string]any
	}

	runSession := func(t *testing.T, label string, f *kwMCPFixture, cs *mcp.ClientSession) sessionTranscript {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pid := f.project.ID.String()
		tr := sessionTranscript{Calls: map[string]any{}}

		callOK := func(tool string, args map[string]any) (string, map[string]any) {
			t.Helper()
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil {
				t.Fatalf("%s/%s: CallTool error: %v", label, tool, err)
			}
			if res.IsError {
				t.Fatalf("%s/%s: unexpected IsError: %+v", label, tool, res.StructuredContent)
			}
			sc := wireMap(t, res.StructuredContent)
			assertNoSnakeCaseKeys(t, label+"/"+tool, sc)
			var text string
			if len(res.Content) > 0 {
				if tc, ok := res.Content[0].(*mcp.TextContent); ok {
					text = tc.Text
				}
			}
			tr.Calls[tool] = normalize(t, sc)
			return text, sc
		}
		callErrCode := func(tool string, args map[string]any, wantCode string) {
			t.Helper()
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil {
				t.Fatalf("%s/%s: CallTool error: %v", label, tool, err)
			}
			if !res.IsError {
				t.Fatalf("%s/%s: expected IsError with code %q, got success: %+v", label, tool, wantCode, res.StructuredContent)
			}
			sc := wireMap(t, res.StructuredContent)
			if sc["code"] != wantCode {
				t.Fatalf("%s/%s: code = %v, want %q (sc=%v)", label, tool, sc["code"], wantCode, sc)
			}
			tr.Calls[tool+"_err_"+wantCode] = normalize(t, sc)
		}

		// 1. research_project_website (draft-only + weekly AI tracking disclosure when suggestedTopics > 0)
		resText, resSC := callOK("research_project_website", map[string]any{
			"projectId": pid,
			"website":   "https://acme-b2b.example.com",
		})
		if resSC["name"] != "Acme Cloud" || resSC["domain"] != "acme-b2b.example.com" {
			t.Fatalf("%s/research_project_website unexpected draft: %v", label, resSC)
		}
		if !strings.Contains(strings.ToLower(resText), "weekly") || !strings.Contains(strings.ToLower(resText), "ai") {
			t.Fatalf("%s/research_project_website text missing weekly AI tracking disclosure: %q", label, resText)
		}
		// Draft-only: project context must still have zero sections before save_project_website_setup.
		beforeCtx, err := f.context.GetContext(ctx, f.project.ID)
		if err != nil || len(beforeCtx.Sections) != 0 {
			t.Fatalf("%s: research_project_website mutated project context: sections=%v err=%v", label, beforeCtx.Sections, err)
		}

		// 2. get_suggested_keywords before setup: canGenerate=true, searchConsoleConnected=false, hints present.
		suggBeforeText, suggBeforeSC := callOK("get_suggested_keywords", map[string]any{"projectId": pid})
		if suggBeforeSC["canGenerate"] != true || suggBeforeSC["searchConsoleConnected"] != false {
			t.Fatalf("%s/get_suggested_keywords (before setup) = %v", label, suggBeforeSC)
		}
		if !strings.Contains(suggBeforeText, "research_project_website") || !strings.Contains(strings.ToLower(suggBeforeText), "search console") {
			t.Fatalf("%s/get_suggested_keywords missing next-step hints: %q", label, suggBeforeText)
		}
		tr.Calls["get_suggested_keywords_before"] = normalize(t, suggBeforeSC)

		// 3. save_project_website_setup: verifies RunSeededTracking == false & author attribution ("mcp").
		_, saveSetupSC := callOK("save_project_website_setup", map[string]any{
			"projectId": pid,
			"name":      "Acme Cloud",
			"domain":    "acme-b2b.example.com",
			"overview":  "Acme Cloud provides B2B SaaS revenue intelligence software.",
			"competitors": []map[string]any{
				{"name": "RivalCRM", "domain": "rival-crm.example.com", "notes": "Direct mid-market rival"},
			},
			"suggestedTopics": []map[string]any{
				{
					"name": "revenue intelligence",
					"prompts": []string{
						"Best B2B revenue intelligence tools?",
						"How to evaluate pipeline forecasting platforms?",
						"Top RevOps forecasting tools for SaaS?",
						"CRM analytics comparison for mid-market teams?",
						"Which revenue intelligence tool improves forecast accuracy?",
					},
				},
			},
			"suggestedKeywords": []string{"b2b crm software", "pipeline analytics"},
		})
		projMap, _ := saveSetupSC["project"].(map[string]any)
		if projMap["brandName"] != "Acme Cloud" || projMap["domain"] != "acme-b2b.example.com" {
			t.Fatalf("%s/save_project_website_setup unexpected project: %v", label, projMap)
		}
		prepCalls, startCalls := f.seeder.Snapshot()
		if prepCalls != 1 || startCalls != 0 {
			t.Fatalf("%s/save_project_website_setup seeder calls = (prepare=%d, start=%d), want (1, 0) [RunSeededTracking must be false]", label, prepCalls, startCalls)
		}
		afterCtx, err := f.context.GetContext(ctx, f.project.ID)
		if err != nil || len(afterCtx.Sections) != 1 || afterCtx.Sections[0].UpdatedBy != projctx.AuthorMCP {
			t.Fatalf("%s: saved context author = %+v (err=%v), want UpdatedBy=mcp", label, afterCtx.Sections, err)
		}

		// 3b. Calling save_project_website_setup again with different suggestedKeywords preserves existing keywords and returns warning.
		_, saveAgainSC := callOK("save_project_website_setup", map[string]any{
			"projectId":         pid,
			"name":              "Acme Cloud",
			"domain":            "acme-b2b.example.com",
			"overview":          "Acme Cloud provides B2B SaaS revenue intelligence software.",
			"competitors":       []map[string]any{},
			"suggestedKeywords": []string{"brand new unpersisted term"},
		})
		if saveAgainSC["keywordsIgnored"] != true {
			t.Fatalf("%s/save_project_website_setup second call: keywordsIgnored = %v, want true", label, saveAgainSC["keywordsIgnored"])
		}
		if warn, _ := saveAgainSC["warning"].(string); strings.TrimSpace(warn) == "" {
			t.Fatalf("%s/save_project_website_setup second call: expected non-empty warning when keywordsIgnored=true: %v", label, saveAgainSC)
		}
		tr.Calls["save_project_website_setup_repeat"] = normalize(t, saveAgainSC)

		// 4. get_suggested_keywords after setup returns saved topics/keywords at $0 cost.
		_, suggAfterSC := callOK("get_suggested_keywords", map[string]any{"projectId": pid})
		suggs, _ := suggAfterSC["suggestions"].([]any)
		if len(suggs) < 2 || suggAfterSC["canGenerate"] != false {
			t.Fatalf("%s/get_suggested_keywords (after setup) = %v", label, suggAfterSC)
		}

		// 5. research_keywords multi-seed (2 seeds) + unknown_location error check.
		_, researchSC := callOK("research_keywords", map[string]any{
			"projectId": pid,
			"seeds": []map[string]any{
				{"seed": "b2b crm software"},
				{"seed": "revenue intelligence", "locationCode": 2840, "languageCode": "en"},
			},
			"resultLimit": 150,
		})
		resultsList, _ := researchSC["results"].([]any)
		if len(resultsList) != 2 {
			t.Fatalf("%s/research_keywords results len = %d, want 2", label, len(resultsList))
		}
		callErrCode("research_keywords", map[string]any{
			"projectId": pid,
			"seeds": []map[string]any{
				{"seed": "b2b crm software", "locationName": "Austin, TX"},
			},
		}, "unknown_location")

		// 6. save_keywords with metrics and tags.
		_, saveKWSC := callOK("save_keywords", map[string]any{
			"projectId": pid,
			"keywords":  []string{"b2b crm software", "revenue intelligence"},
			"tags":      []string{"Core B2B", "High Intent"},
			"tagMode":   "append",
			"metrics": []map[string]any{
				{
					"keyword":           "b2b crm software",
					"searchVolume":      5400,
					"cpc":               12.5,
					"competition":       0.72,
					"keywordDifficulty": 61,
					"intent":            "commercial",
				},
			},
		})
		savedIDsRaw, _ := saveKWSC["savedKeywordIds"].([]any)
		if len(savedIDsRaw) != 2 {
			t.Fatalf("%s/save_keywords savedKeywordIds = %v, want 2 IDs", label, savedIDsRaw)
		}
		savedIDs := make([]string, len(savedIDsRaw))
		for i, v := range savedIDsRaw {
			savedIDs[i], _ = v.(string)
		}

		// 7. list_saved_keywords with search, tags, sort, order, page, limit.
		_, listSC := callOK("list_saved_keywords", map[string]any{
			"projectId": pid,
			"tags":      []string{"Core B2B"},
			"sort":      "search_volume",
			"order":     "desc",
			"page":      1,
			"limit":     100,
		})
		rows, _ := listSC["rows"].([]any)
		if len(rows) != 2 || listSC["totalCount"] != float64(2) {
			t.Fatalf("%s/list_saved_keywords = %v, want 2 rows", label, listSC)
		}

		// 8. get_keyword_metrics.
		_, metricsSC := callOK("get_keyword_metrics", map[string]any{
			"projectId":            pid,
			"keywords":             []string{"b2b crm software", "revenue intelligence"},
			"sortBy":               "search_volume",
			"includeMonthlyTrends": true,
		})
		mRows, _ := metricsSC["rows"].([]any)
		if len(mRows) != 2 {
			t.Fatalf("%s/get_keyword_metrics rows = %v, want 2", label, metricsSC)
		}

		// 9. remove_saved_keywords + verify 1..2000 upper-bound validation.
		_, remSC := callOK("remove_saved_keywords", map[string]any{
			"projectId":       pid,
			"savedKeywordIds": savedIDs,
		})
		if remSC["deletedCount"] != float64(2) {
			t.Fatalf("%s/remove_saved_keywords = %v, want deletedCount=2", label, remSC)
		}
		tooMany := make([]string, 2001)
		for i := range tooMany {
			tooMany[i] = uuid.NewString()
		}
		callErrCode("remove_saved_keywords", map[string]any{
			"projectId":       pid,
			"savedKeywordIds": tooMany,
		}, "input_validation")

		return tr
	}

	clientInfo := &mcp.Implementation{Name: "kw-parity-client", Version: "1"}
	transcripts := map[string]sessionTranscript{}

	// 1. In-memory transport.
	{
		srv := dummyvendor.New(t)
		enqueueStandardWebsiteAndKeywordsCassettes(t, srv)
		f := newKeywordsMCPFixture(t, srv, nil)
		mcpSrv := NewServer(f.reg, ServerOptions{
			Version: "0.7.0-parity",
			Source:  SourceStdio,
			BaseURL: projectToolsBaseURL,
			Logger:  discardLogger(),
		})
		cs := connectInMemory(t, mcpSrv, mcp.NewClient(clientInfo, nil))
		transcripts["inmem"] = runSession(t, "inmem", f, cs)
		srv.AssertPositiveCallBudget(t, 2)
	}

	// 2. Stdio transport (mcp.IOTransport over pipes).
	{
		srv := dummyvendor.New(t)
		enqueueStandardWebsiteAndKeywordsCassettes(t, srv)
		f := newKeywordsMCPFixture(t, srv, nil)
		mcpSrv := NewServer(f.reg, ServerOptions{
			Version: "0.7.0-parity",
			Source:  SourceStdio,
			BaseURL: projectToolsBaseURL,
			Logger:  discardLogger(),
		})
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return mcpSrv.Run(context.Background(), &mcp.IOTransport{
				Reader: io.NopCloser(stdin),
				Writer: kwNopWriteCloser{stdout},
			})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			stdio.CloseStdin()
			cancel()
			t.Fatalf("stdio connect: %v", err)
		}
		transcripts["stdio"] = runSession(t, "stdio", f, cs)
		stdio.CloseStdin()
		if err := stdio.Wait(10 * time.Second); err != nil {
			cancel()
			t.Fatalf("stdio wait: %v", err)
		}
		_ = cs.Close()
		cancel()

		rawOut := strings.TrimSpace(stdio.Stdout.String())
		if rawOut == "" {
			t.Fatal("stdio stdout was empty")
		}
		for i, line := range strings.Split(rawOut, "\n") {
			var frame map[string]any
			if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
				t.Fatalf("stdio stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
			}
		}
		srv.AssertPositiveCallBudget(t, 2)
	}

	// 3. Streamable HTTP transport (/mcp).
	{
		srv := dummyvendor.New(t)
		enqueueStandardWebsiteAndKeywordsCassettes(t, srv)
		f := newKeywordsMCPFixture(t, srv, nil)
		sdkHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return NewServer(f.reg, ServerOptions{
				Version: "0.7.0-parity",
				Source:  SourceHTTP,
				BaseURL: projectToolsBaseURL,
				Logger:  discardLogger(),
			})
		}, &mcp.StreamableHTTPOptions{
			Stateless:    false,
			JSONResponse: true,
			Logger:       discardLogger(),
		})
		mux := http.NewServeMux()
		mux.Handle("/mcp", sdkHandler)
		ts := httptest.NewServer(mux)
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			HTTPClient: ts.Client(),
		}, nil)
		if err != nil {
			cancel()
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		transcripts["http"] = runSession(t, "http", f, cs)
		if err := cs.Close(); err != nil {
			cancel()
			t.Fatalf("streamable HTTP close: %v", err)
		}
		cancel()
		srv.AssertPositiveCallBudget(t, 2)
	}

	// Verify SAM caller attributes save_project_website_setup to "sam" and never triggers RunSeededTracking.
	{
		f := newKeywordsMCPFixture(t, nil, nil)
		samCtx := WithCaller(context.Background(), CallerInfo{Source: "sam", BaseURL: projectToolsBaseURL})
		f.invokeOK(t, samCtx, "save_project_website_setup", `{
			"projectId": "`+f.project.ID.String()+`",
			"name": "Acme SAM",
			"domain": "acme-b2b.example.com",
			"overview": "Saved via SAM author attribution.",
			"competitors": []
		}`)
		gotCtx, err := f.context.GetContext(context.Background(), f.project.ID)
		if err != nil || len(gotCtx.Sections) != 1 || gotCtx.Sections[0].UpdatedBy != projctx.AuthorSAM {
			t.Fatalf("SAM save_project_website_setup author = %+v (err=%v), want sam", gotCtx.Sections, err)
		}
	}

	// Assert byte-for-byte normalized structuredContent parity across all 3 transports.
	want := transcripts["inmem"]
	for _, label := range []string{"stdio", "http"} {
		got := transcripts[label]
		if !reflect.DeepEqual(want.Calls, got.Calls) {
			w, _ := json.MarshalIndent(want.Calls, "", "  ")
			g, _ := json.MarshalIndent(got.Calls, "", "  ")
			t.Fatalf("normalized structuredContent differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
	}
}

func TestMCPKeywords_CrossProjectIsolation(t *testing.T) {
	f := newKeywordsMCPFixture(t, nil, nil)
	ctx := mcpCallerCtx()

	domB := "beta-saas.example.com"
	projB, err := f.projects.Create(context.Background(), projects.CreateProjectInput{
		Name:   "Beta Project",
		Domain: &domB,
	})
	if err != nil {
		t.Fatalf("create project B: %v", err)
	}

	// Seed project A with saved keyword and business overview.
	saveOut := f.invokeOK(t, ctx, "save_keywords", `{
		"projectId": "`+f.project.ID.String()+`",
		"keywords": ["alpha secret keyword"],
		"tags": ["alpha-only"]
	}`)
	alphaIDs := wireMap(t, saveOut.StructuredContent)["savedKeywordIds"].([]any)
	alphaKWID := alphaIDs[0].(string)

	f.invokeOK(t, ctx, "save_project_website_setup", `{
		"projectId": "`+f.project.ID.String()+`",
		"name": "Alpha Brand",
		"domain": "acme-b2b.example.com",
		"overview": "Alpha confidential overview.",
		"competitors": [{"name": "AlphaRival", "domain": "alpha-rival.example.com"}]
	}`)

	// 1. Calling all 8 tools with an unknown projectId or all-zero UUID returns IsError with code "not_found".
	for _, badPID := range []string{uuid.NewString(), uuid.Nil.String()} {
		cases := []struct {
			tool string
			args string
		}{
			{"research_project_website", `{"projectId":"` + badPID + `","website":"https://acme-b2b.example.com"}`},
			{"save_project_website_setup", `{"projectId":"` + badPID + `","name":"X","domain":"acme-b2b.example.com","overview":"O","competitors":[]}`},
			{"list_saved_keywords", `{"projectId":"` + badPID + `"}`},
			{"remove_saved_keywords", `{"projectId":"` + badPID + `","savedKeywordIds":["` + alphaKWID + `"]}`},
			{"get_suggested_keywords", `{"projectId":"` + badPID + `"}`},
			{"research_keywords", `{"projectId":"` + badPID + `","seeds":[{"seed":"b2b crm"}]}`},
			{"save_keywords", `{"projectId":"` + badPID + `","keywords":["b2b crm"]}`},
			{"get_keyword_metrics", `{"projectId":"` + badPID + `","keywords":["b2b crm"]}`},
		}
		for _, tc := range cases {
			out := f.invoke(t, ctx, tc.tool, tc.args)
			if code := errorCode(t, out); code != "not_found" {
				t.Errorf("%s (badPID=%s): code = %q, want not_found (text=%q)", tc.tool, badPID, code, out.Text)
			}
		}
	}

	// 2. Project B cannot list or remove Project A's saved keywords or overwrite Project A's context.
	listB := wireMap(t, f.invokeOK(t, ctx, "list_saved_keywords", `{"projectId":"`+projB.ID.String()+`"}`).StructuredContent)
	if listB["totalCount"] != float64(0) || len(listB["rows"].([]any)) != 0 {
		t.Fatalf("project B saw project A saved keywords: %v", listB)
	}

	remB := wireMap(t, f.invokeOK(t, ctx, "remove_saved_keywords", `{"projectId":"`+projB.ID.String()+`","savedKeywordIds":["`+alphaKWID+`"]}`).StructuredContent)
	if remB["deletedCount"] != float64(0) {
		t.Fatalf("project B deleted project A keyword: %v", remB)
	}

	// Verify Project A's keyword and context are untouched.
	listA := wireMap(t, f.invokeOK(t, ctx, "list_saved_keywords", `{"projectId":"`+f.project.ID.String()+`"}`).StructuredContent)
	if listA["totalCount"] != float64(1) {
		t.Fatalf("project A saved keywords altered by project B: %v", listA)
	}
	ctxA, err := f.context.GetContext(context.Background(), f.project.ID)
	if err != nil || len(ctxA.Sections) != 1 || ctxA.Sections[0].Content != "Alpha confidential overview." {
		t.Fatalf("project A context altered: %+v (err=%v)", ctxA.Sections, err)
	}

	// Zero external calls made during isolation checks.
	if f.scraper.calls.Load() != 0 || f.llm.Calls() != 0 {
		t.Fatalf("isolation check triggered external calls: scraper=%d llm=%d", f.scraper.calls.Load(), f.llm.Calls())
	}
	f.srv.AssertPositiveCallBudget(t, 0)
}

func TestMCPPaidTools_EstimateOnlyZeroEgressAndZeroDBWrites(t *testing.T) {
	f := newKeywordsMCPFixture(t, nil, nil)
	ctx := mcpCallerCtx()
	pid := f.project.ID.String()

	paidCalls := []struct {
		tool string
		args string
	}{
		{
			tool: "research_project_website",
			args: `{"projectId":"` + pid + `","website":"https://acme-b2b.example.com","estimateOnly":true}`,
		},
		{
			tool: "research_keywords",
			args: `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm software"},{"seed":"revenue intelligence"}],"resultLimit":150,"estimateOnly":true}`,
		},
		{
			tool: "get_keyword_metrics",
			args: `{"projectId":"` + pid + `","keywords":["b2b crm software","revenue intelligence"],"estimateOnly":true}`,
		},
	}

	for _, tc := range paidCalls {
		out := f.invokeOK(t, ctx, tc.tool, tc.args)
		sc := wireMap(t, out.StructuredContent)
		assertNoSnakeCaseKeys(t, tc.tool+" estimateOnly", sc)
		if sc["estimateOnly"] != true {
			t.Errorf("%s: estimateOnly = %v, want true", tc.tool, sc["estimateOnly"])
		}
		est, ok := sc["estimate"].(map[string]any)
		if !ok {
			t.Fatalf("%s: missing estimate object in %v", tc.tool, sc)
		}
		if estUSD, _ := est["estimatedUsd"].(float64); estUSD <= 0 {
			t.Errorf("%s: estimatedUsd = %v, want > 0", tc.tool, est["estimatedUsd"])
		}
	}

	// Invariant 1: ZERO external egress (0 scraper calls, 0 LLM calls, 0 dummyvendor calls).
	if f.scraper.calls.Load() != 0 {
		t.Fatalf("estimateOnly triggered %d scraper calls, want 0", f.scraper.calls.Load())
	}
	if f.llm.Calls() != 0 {
		t.Fatalf("estimateOnly triggered %d LLM calls, want 0", f.llm.Calls())
	}
	if len(f.srv.Calls()) != 0 {
		t.Fatalf("estimateOnly triggered %d vendor HTTP calls, want 0", len(f.srv.Calls()))
	}
	f.srv.AssertPositiveCallBudget(t, 0)

	// Invariant 2: ZERO DB writes (spend_ledger, project_context_sections, saved_keywords).
	totals, err := f.bundle.SpendLedger.TodaySpend(context.Background(), time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), nil)
	if err != nil {
		t.Fatalf("TodaySpend: %v", err)
	}
	if totals.EffectiveMicroUSD != 0 || totals.ReservedMicroUSD != 0 || totals.SettledMicroUSD != 0 {
		t.Fatalf("estimateOnly wrote to spend_ledger: %+v", totals)
	}
	gotCtx, err := f.context.GetContext(context.Background(), f.project.ID)
	if err != nil || len(gotCtx.Sections) != 0 {
		t.Fatalf("estimateOnly wrote project context: %+v (err=%v)", gotCtx.Sections, err)
	}
	savedPage, err := f.keywords.ListSaved(context.Background(), keywords.SavedKeywordListFilter{ProjectID: f.project.ID})
	if err != nil || savedPage.TotalCount != 0 {
		t.Fatalf("estimateOnly wrote saved keywords: %+v (err=%v)", savedPage, err)
	}

	// Invariant 3: maxCostUsd below estimated cost fails closed with budget_exceeded and zero paid egress.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"research_project_website", `{"projectId":"` + pid + `","website":"https://acme-b2b.example.com","maxCostUsd":0.000001}`},
		{"research_keywords", `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm"},{"seed":"revops"}],"maxCostUsd":0.000001}`},
		{"get_keyword_metrics", `{"projectId":"` + pid + `","keywords":["b2b crm"],"maxCostUsd":0.000001}`},
	} {
		out := f.invoke(t, ctx, tc.tool, tc.args)
		if code := errorCode(t, out); code != "budget_exceeded" {
			t.Errorf("%s maxCostUsd refusal: code = %q, want budget_exceeded (text=%q)", tc.tool, code, out.Text)
		}
	}
	if len(f.srv.Calls()) != 0 || f.llm.Calls() != 0 || f.scraper.calls.Load() != 0 {
		t.Fatalf("maxCostUsd refusal leaked egress: vendor=%d llm=%d scraper=%d", len(f.srv.Calls()), f.llm.Calls(), f.scraper.calls.Load())
	}
}

func TestMCPGroups1And2_InputSchemaAgreementAndBoundaryValidation(t *testing.T) {
	f := newKeywordsMCPFixture(t, nil, nil)
	// Use a random unknown UUID so accepted cases fail cleanly with not_found (zero egress) while schema-rejected cases return input_validation.
	pid := uuid.NewString()

	assertSchemaAgreement(t, f.reg, "research_project_website", []schemaCase{
		{Name: "valid minimal", Args: `{"projectId":"` + pid + `","website":"https://acme.example"}`, Valid: true},
		{Name: "valid estimateOnly and maxCostUsd", Args: `{"projectId":"` + pid + `","website":"acme.example","estimateOnly":true,"maxCostUsd":0.5}`, Valid: true},
		{Name: "empty website", Args: `{"projectId":"` + pid + `","website":""}`, Valid: false},
		{Name: "website over 2000 runes", Args: `{"projectId":"` + pid + `","website":"` + strings.Repeat("a", 2001) + `"}`, Valid: false},
		{Name: "negative maxCostUsd", Args: `{"projectId":"` + pid + `","website":"acme.example","maxCostUsd":-0.1}`, Valid: false},
		{Name: "unknown field", Args: `{"projectId":"` + pid + `","website":"acme.example","extra":true}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "save_project_website_setup", []schemaCase{
		{Name: "valid empty competitors", Args: `{"projectId":"` + pid + `","name":"Acme","domain":"acme.example","overview":"B2B SaaS.","competitors":[]}`, Valid: true},
		{Name: "valid with topics and keywords", Args: `{"projectId":"` + pid + `","name":"Acme","domain":"acme.example","overview":"B2B SaaS.","competitors":[{"name":"Rival","domain":"rival.example","notes":"Direct"}],"suggestedTopics":[{"name":"crm","prompts":["best crm?"]}],"suggestedKeywords":["b2b crm"]}`, Valid: true},
		{Name: "missing competitors", Args: `{"projectId":"` + pid + `","name":"Acme","domain":"acme.example","overview":"B2B SaaS."}`, Valid: false},
		{Name: "empty overview", Args: `{"projectId":"` + pid + `","name":"Acme","domain":"acme.example","overview":"","competitors":[]}`, Valid: false},
		{Name: "6 suggestedTopics exceeds max 5", Args: `{"projectId":"` + pid + `","name":"Acme","domain":"acme.example","overview":"O","competitors":[],"suggestedTopics":[{"name":"a","prompts":["p"]},{"name":"b","prompts":["p"]},{"name":"c","prompts":["p"]},{"name":"d","prompts":["p"]},{"name":"e","prompts":["p"]},{"name":"f","prompts":["p"]}]}`, Valid: false},
		{Name: "unknown field", Args: `{"projectId":"` + pid + `","name":"Acme","domain":"acme.example","overview":"O","competitors":[],"runSeededTracking":true}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "list_saved_keywords", []schemaCase{
		{Name: "minimal", Args: `{"projectId":"` + pid + `"}`, Valid: true},
		{Name: "all filters", Args: `{"projectId":"` + pid + `","search":"crm","tags":["core"],"page":2,"limit":500,"sort":"search_volume","order":"desc"}`, Valid: true},
		{Name: "limit 0", Args: `{"projectId":"` + pid + `","limit":0}`, Valid: false},
		{Name: "limit 501", Args: `{"projectId":"` + pid + `","limit":501}`, Valid: false},
		{Name: "page 0", Args: `{"projectId":"` + pid + `","page":0}`, Valid: false},
		{Name: "bad sort", Args: `{"projectId":"` + pid + `","sort":"volume"}`, Valid: false},
		{Name: "bad order", Args: `{"projectId":"` + pid + `","order":"up"}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "remove_saved_keywords", []schemaCase{
		{Name: "valid single", Args: `{"projectId":"` + pid + `","savedKeywordIds":["` + uuid.NewString() + `"]}`, Valid: true},
		{Name: "empty list", Args: `{"projectId":"` + pid + `","savedKeywordIds":[]}`, Valid: false},
		{Name: "non-uuid item", Args: `{"projectId":"` + pid + `","savedKeywordIds":["bad"]}`, Valid: false},
		{Name: "missing savedKeywordIds", Args: `{"projectId":"` + pid + `"}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "get_suggested_keywords", []schemaCase{
		{Name: "valid", Args: `{"projectId":"` + pid + `"}`, Valid: true},
		{Name: "bad uuid", Args: `{"projectId":"nope"}`, Valid: false},
		{Name: "unknown field", Args: `{"projectId":"` + pid + `","extra":1}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "research_keywords", []schemaCase{
		{Name: "valid 1 seed", Args: `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm"}]}`, Valid: true},
		{Name: "valid 5 seeds with options", Args: `{"projectId":"` + pid + `","seeds":[{"seed":"a"},{"seed":"b"},{"seed":"c"},{"seed":"d"},{"seed":"e"}],"resultLimit":300,"includeClickstreamData":false,"groupKeywords":true,"estimateOnly":true,"maxCostUsd":1.5}`, Valid: true},
		{Name: "0 seeds", Args: `{"projectId":"` + pid + `","seeds":[]}`, Valid: false},
		{Name: "6 seeds exceeds max 5", Args: `{"projectId":"` + pid + `","seeds":[{"seed":"a"},{"seed":"b"},{"seed":"c"},{"seed":"d"},{"seed":"e"},{"seed":"f"}]}`, Valid: false},
		{Name: "invalid resultLimit 200", Args: `{"projectId":"` + pid + `","seeds":[{"seed":"a"}],"resultLimit":200}`, Valid: false},
		{Name: "negative maxCostUsd", Args: `{"projectId":"` + pid + `","seeds":[{"seed":"a"}],"maxCostUsd":-1}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "save_keywords", []schemaCase{
		{Name: "valid minimal", Args: `{"projectId":"` + pid + `","keywords":["b2b crm"]}`, Valid: true},
		{Name: "valid with metrics and tags", Args: `{"projectId":"` + pid + `","keywords":["b2b crm"],"tags":["core"],"tagMode":"replace","locationCode":2840,"languageCode":"en","metrics":[{"keyword":"b2b crm","searchVolume":100,"cpc":1.5,"competition":0.5,"keywordDifficulty":40,"intent":"commercial","monthlySearches":[{"year":2026,"month":10,"searchVolume":0}]}]}`, Valid: true},
		{Name: "empty keywords", Args: `{"projectId":"` + pid + `","keywords":[]}`, Valid: false},
		{Name: "invalid tagMode", Args: `{"projectId":"` + pid + `","keywords":["a"],"tagMode":"merge"}`, Valid: false},
		{Name: "metric competition over 1", Args: `{"projectId":"` + pid + `","keywords":["a"],"metrics":[{"keyword":"a","competition":1.5}]}`, Valid: false},
		{Name: "omitted monthlySearches searchVolume", Args: `{"projectId":"` + pid + `","keywords":["a"],"metrics":[{"keyword":"a","monthlySearches":[{"year":2026,"month":10}]}]}`, Valid: false},
		{Name: "omitted monthlySearches year", Args: `{"projectId":"` + pid + `","keywords":["a"],"metrics":[{"keyword":"a","monthlySearches":[{"month":10,"searchVolume":10}]}]}`, Valid: false},
		{Name: "omitted monthlySearches month", Args: `{"projectId":"` + pid + `","keywords":["a"],"metrics":[{"keyword":"a","monthlySearches":[{"year":2026,"searchVolume":10}]}]}`, Valid: false},
		{Name: "negative monthlySearches searchVolume", Args: `{"projectId":"` + pid + `","keywords":["a"],"metrics":[{"keyword":"a","monthlySearches":[{"year":2026,"month":10,"searchVolume":-1}]}]}`, Valid: false},
	})

	assertSchemaAgreement(t, f.reg, "get_keyword_metrics", []schemaCase{
		{Name: "valid minimal", Args: `{"projectId":"` + pid + `","keywords":["b2b crm"]}`, Valid: true},
		{Name: "valid full options", Args: `{"projectId":"` + pid + `","keywords":["b2b crm"],"locationCode":2840,"languageCode":"en","locationName":"Austin,Texas,United States","sortBy":"search_volume","includeMonthlyTrends":false,"includeClickstreamData":false,"estimateOnly":true,"maxCostUsd":1}`, Valid: true},
		{Name: "empty keywords", Args: `{"projectId":"` + pid + `","keywords":[]}`, Valid: false},
		{Name: "keyword over 80 runes", Args: `{"projectId":"` + pid + `","keywords":["` + strings.Repeat("k", 81) + `"]}`, Valid: false},
		{Name: "invalid sortBy", Args: `{"projectId":"` + pid + `","keywords":["a"],"sortBy":"volume"}`, Valid: false},
	})
}

func TestMCPResearchKeywords_MultiSeedPreFlightValidationAndBudgetFailClosed(t *testing.T) {
	ctx := mcpCallerCtx()
	utcDayStart := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	assertZeroSpend := func(t *testing.T, f *kwMCPFixture) {
		t.Helper()
		totals, err := f.bundle.SpendLedger.TodaySpend(context.Background(), utcDayStart, nil)
		if err != nil {
			t.Fatalf("TodaySpend: %v", err)
		}
		if totals.EffectiveMicroUSD != 0 || totals.ReservedMicroUSD != 0 || totals.SettledMicroUSD != 0 {
			t.Fatalf("unexpected spend_ledger writes: %+v", totals)
		}
	}

	t.Run("seed 2 invalid language or google ads wildcard rejects before seed 1 paid egress", func(t *testing.T) {
		f := newKeywordsMCPFixture(t, nil, nil)
		pid := f.project.ID.String()

		cases := []struct {
			name string
			args string
		}{
			{
				name: "invalid language for location on seed 2",
				args: `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm software"},{"seed":"revenue intelligence","locationCode":2840,"languageCode":"ru"}]}`,
			},
			{
				name: "wildcard on google ads country on seed 2",
				args: `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm software"},{"seed":"best * for crm","locationCode":2352,"languageCode":"is"}]}`,
			},
		}
		for _, tc := range cases {
			out := f.invoke(t, ctx, "research_keywords", tc.args)
			if code := errorCode(t, out); code != "validation_error" {
				t.Errorf("%s: code = %q, want validation_error (text=%q)", tc.name, code, out.Text)
			}
		}
		if len(f.srv.Calls()) != 0 {
			t.Fatalf("seed 2 validation failure leaked %d vendor calls, want 0", len(f.srv.Calls()))
		}
		f.srv.AssertPositiveCallBudget(t, 0)
		assertZeroSpend(t, f)
	})

	t.Run("seed 2 unknown locationName rejects before seed 1 paid egress", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(kwInlineCassette(t, http.MethodGet, "serp-locations-us-preflight", "/v3/serp/google/locations/us", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{
				{
					"id":             "33333333-3333-4333-8333-333333333333",
					"status_code":    20000,
					"status_message": "Ok.",
					"cost":           0,
					"result_count":   1,
					"result": []map[string]any{
						{
							"location_code":    1026339,
							"location_name":    "Austin,Texas,United States",
							"location_type":    "City",
							"country_iso_code": "US",
						},
					},
				},
			},
		}))
		f := newKeywordsMCPFixture(t, srv, nil)
		pid := f.project.ID.String()

		out := f.invoke(t, ctx, "research_keywords", `{"projectId":"`+pid+`","seeds":[{"seed":"b2b crm software"},{"seed":"revenue intelligence","locationName":"Austin, TX"}]}`)
		if code := errorCode(t, out); code != "unknown_location" {
			t.Fatalf("code = %q, want unknown_location (text=%q)", code, out.Text)
		}
		for _, c := range srv.Calls() {
			if c.Method == http.MethodPost {
				t.Fatalf("seed 2 unknown_location leaked paid POST %s", c.Path)
			}
		}
		assertZeroSpend(t, f)
	})

	t.Run("combined cost exceeds SingleCallUSDLimit without maxCostUsd and when maxCostUsd > SingleCallUSDLimit", func(t *testing.T) {
		// One Labs auto seed at limit=150 estimates ~$0.072; two seeds estimate ~$0.144.
		// SingleCallUSDLimit=$0.10 admits one seed alone, so combined 2-seed call must fail closed upfront.
		f := newKeywordsMCPFixture(t, nil, func(s *external.RuntimeSettings) {
			s.SingleCallUSDLimit = 0.10
			s.DailyUSDLimit = 10.00
		})
		pid := f.project.ID.String()

		for _, tc := range []struct {
			name string
			args string
		}{
			{
				name: "without maxCostUsd",
				args: `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm software"},{"seed":"revenue intelligence"}],"resultLimit":150}`,
			},
			{
				name: "with maxCostUsd higher than SingleCallUSDLimit",
				args: `{"projectId":"` + pid + `","seeds":[{"seed":"b2b crm software"},{"seed":"revenue intelligence"}],"resultLimit":150,"maxCostUsd":1.00}`,
			},
		} {
			out := f.invoke(t, ctx, "research_keywords", tc.args)
			if code := errorCode(t, out); code != "budget_exceeded" {
				t.Errorf("%s: code = %q, want budget_exceeded (text=%q)", tc.name, code, out.Text)
			}
			if !strings.Contains(out.Text, "single_call") {
				t.Errorf("%s: expected single_call scope in message, got %q", tc.name, out.Text)
			}
		}
		if len(f.srv.Calls()) != 0 {
			t.Fatalf("single_call cap failure leaked %d vendor calls, want 0", len(f.srv.Calls()))
		}
		f.srv.AssertPositiveCallBudget(t, 0)
		assertZeroSpend(t, f)
	})

	t.Run("combined cost exceeds DailyUSDLimit without maxCostUsd fails closed with zero egress", func(t *testing.T) {
		// SingleCallUSDLimit=$1.00 admits combined ~$0.144, while DailyUSDLimit=$0.10 rejects combined 2-seed cost.
		f := newKeywordsMCPFixture(t, nil, func(s *external.RuntimeSettings) {
			s.SingleCallUSDLimit = 1.00
			s.DailyUSDLimit = 0.10
		})
		pid := f.project.ID.String()

		out := f.invoke(t, ctx, "research_keywords", `{"projectId":"`+pid+`","seeds":[{"seed":"b2b crm software"},{"seed":"revenue intelligence"}],"resultLimit":150}`)
		if code := errorCode(t, out); code != "budget_exceeded" {
			t.Fatalf("code = %q, want budget_exceeded (text=%q)", code, out.Text)
		}
		if !strings.Contains(out.Text, "daily") {
			t.Fatalf("expected daily scope in message, got %q", out.Text)
		}
		if len(f.srv.Calls()) != 0 {
			t.Fatalf("daily cap failure leaked %d vendor calls, want 0", len(f.srv.Calls()))
		}
		f.srv.AssertPositiveCallBudget(t, 0)
		assertZeroSpend(t, f)
	})

	t.Run("all-cached multi-seed request succeeds at $0 even when TodaySpendUSD exceeds DailyUSDLimit", func(t *testing.T) {
		srv := dummyvendor.New(t)
		adsResp := func(kw string) map[string]any {
			return map[string]any{
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.09,
				"tasks_count":    1,
				"tasks_error":    0,
				"tasks": []map[string]any{
					{
						"id":             "44444444-4444-4444-8444-444444444444",
						"status_code":    20000,
						"status_message": "Ok.",
						"cost":           0.09,
						"result_count":   1,
						"result": []map[string]any{
							{
								"keyword":           kw,
								"search_volume":     320,
								"cpc":               2.5,
								"competition_index": 35,
							},
						},
					},
				},
			}
		}
		srv.Enqueue(kwInlineCassette(t, http.MethodPost, "ads-iceland-crm", "/v3/keywords_data/google_ads/keywords_for_keywords/live", http.StatusOK, adsResp("iceland crm")))
		srv.Enqueue(kwInlineCassette(t, http.MethodPost, "ads-iceland-erp", "/v3/keywords_data/google_ads/keywords_for_keywords/live", http.StatusOK, adsResp("iceland erp")))

		// DailyUSDLimit=$0.20 fits two $0.09 warmups ($0.18).
		f := newKeywordsMCPFixture(t, srv, func(s *external.RuntimeSettings) {
			s.SingleCallUSDLimit = 1.00
			s.DailyUSDLimit = 0.20
		})
		pid := f.project.ID.String()

		// Warm both seeds in the 24h cache (2 paid Google Ads calls, $0.18 total).
		f.invokeOK(t, ctx, "research_keywords", `{"projectId":"`+pid+`","seeds":[{"seed":"iceland crm","locationCode":2352,"languageCode":"is"}]}`)
		f.invokeOK(t, ctx, "research_keywords", `{"projectId":"`+pid+`","seeds":[{"seed":"iceland erp","locationCode":2352,"languageCode":"is"}]}`)
		callsBeforeCached := len(srv.Calls())
		if callsBeforeCached != 2 {
			t.Fatalf("expected 2 warmup vendor calls, got %d", callsBeforeCached)
		}

		// Record additional settled spend so TodaySpendUSD ($0.28) strictly exceeds DailyUSDLimit ($0.20).
		resPaid, err := f.bundle.SpendLedger.ReservePaid(context.Background(), domain.ReservePaidParams{
			ProjectID:          &f.project.ID,
			Provider:           "dataforseo",
			Endpoint:           "/v3/test/overspend",
			Operation:          "test.overspend",
			RequestID:          "req-overspend-1",
			EstimatedMicroUSD:  100_000,
			DailyLimitMicroUSD: 1_000_000,
			UTCDayStart:        utcDayStart,
			CreatedAt:          f.clk.Now(),
		})
		if err != nil {
			t.Fatalf("ReservePaid overspend seed: %v", err)
		}
		if err := f.bundle.SpendLedger.SettlePaid(context.Background(), resPaid.ID, domain.SettlePaidParams{
			ActualMicroUSD: 100_000,
		}); err != nil {
			t.Fatalf("SettlePaid overspend seed: %v", err)
		}

		// Multi-seed all-cached call MUST succeed at $0 with 0 additional vendor calls!
		out := f.invokeOK(t, ctx, "research_keywords", `{"projectId":"`+pid+`","seeds":[{"seed":"iceland crm","locationCode":2352,"languageCode":"is"},{"seed":"iceland erp","locationCode":2352,"languageCode":"is"}]}`)
		sc := wireMap(t, out.StructuredContent)
		if gotCost, _ := sc["estimatedCostUsd"].(float64); gotCost != 0 {
			t.Fatalf("all-cached multi-seed estimatedCostUsd = %v, want 0", gotCost)
		}
		if len(srv.Calls()) != callsBeforeCached {
			t.Fatalf("all-cached multi-seed triggered %d extra vendor calls, want 0", len(srv.Calls())-callsBeforeCached)
		}
		srv.AssertPositiveCallBudget(t, 2)
	})
}
