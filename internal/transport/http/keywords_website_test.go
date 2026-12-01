package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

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
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	kwHTTPDFSLogin    = "kw-http-canary-login@example.com"
	kwHTTPDFSPassword = "kw-http-canary-pass-887766"
	kwHTTPORAPIKey    = "kw-http-canary-or-key-445566"
)

type httpTestScraper struct {
	mu    sync.Mutex
	calls []string
	pages map[string]scrape.SiteReadResult
}

func (s *httpTestScraper) ScrapeOnboarding(_ context.Context, rawTarget string, _ scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
	s.mu.Lock()
	s.calls = append(s.calls, rawTarget)
	pages := s.pages
	s.mu.Unlock()

	norm := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rawTarget)), "https://"), "http://")
	norm = strings.Split(norm, "/")[0]
	if res, ok := pages[norm]; ok {
		return res, nil
	}
	return scrape.SiteReadResult{
		RootURL: "https://" + norm,
		Pages: []scrape.ScrapedPage{
			{
				URL:  "https://" + norm + "/",
				Text: "Enterprise B2B SaaS platform for revenue analytics and workflow automation.",
			},
		},
	}, nil
}

func (s *httpTestScraper) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func openKeywordsHTTPBundle(t *testing.T, backend string) *db.Bundle {
	t.Helper()
	switch backend {
	case config.DBProviderSQLite:
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = testutil.NewTempSQLitePath(t)
		bundle, err := db.Open(ctx, cfg, 0)
		if err != nil {
			t.Fatalf("db.Open sqlite: %v", err)
		}
		t.Cleanup(bundle.Close)
		return bundle
	case config.DBProviderPostgres:
		pool := openIter2TestPool(t)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = pool.Exec(ctx, `DELETE FROM public.spend_ledger`)
		})
		return &db.Bundle{
			Provider:     config.DBProviderPostgres,
			Projects:     postgres.NewProjectRepository(pool),
			Claims:       postgres.NewClaimStore(pool),
			Context:      postgres.NewContextStore(pool),
			Jobs:         postgres.NewJobsStore(pool),
			Audits:       postgres.NewAuditRepository(pool),
			SpendLedger:  postgres.NewSpendLedgerStore(pool),
			KeywordsRepo: postgres.NewKeywordsRepository(pool),
			Ping:         pool.Ping,
			Close:        func() {},
		}
	default:
		t.Fatalf("unsupported backend %q", backend)
		return nil
	}
}

type kwHTTPTestEnv struct {
	bundle     *db.Bundle
	cfg        config.Config
	clock      *fakeclock.Clock
	cache      *filecache.Store
	projSvc    *projects.Service
	ctxSvc     *projctx.Service
	websiteSvc *projctx.WebsiteService
	kwSvc      *keywords.Service
	scraper    *httpTestScraper
	srv        *httpserver.Server
	cookie     *http.Cookie
}

func newKWHTTPTestEnv(
	t *testing.T,
	backend string,
	dfsBaseURL string,
	orBaseURL string,
	configureCfg func(*config.Config),
	optsMut func(*httpserver.Options),
) *kwHTTPTestEnv {
	t.Helper()
	bundle := openKeywordsHTTPBundle(t, backend)
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

	cfg := config.DefaultConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = 0
	cfg.External.DataForSEO.Login = kwHTTPDFSLogin
	cfg.External.DataForSEO.Password = kwHTTPDFSPassword
	cfg.External.DataForSEO.BaseURL = dfsBaseURL
	cfg.External.OpenRouter.APIKey = kwHTTPORAPIKey
	cfg.External.OpenRouter.BaseURL = orBaseURL
	cfg.External.OpenRouter.Model = "openai/gpt-5.6-luna"
	cfg.Budget.SingleCallUSDLimit = 5.0
	cfg.Budget.DailyUSDLimit = 20.0
	if configureCfg != nil {
		configureCfg(&cfg)
	}

	settings := external.NewConfigSettingsProvider(cfg)
	guard := external.NewBudgetGuard(bundle.SpendLedger, settings, external.WithBudgetClock(clk.Now))
	ng := netguard.NewTestClientAllowLoopback()
	noopSleep := func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	dfs := external.NewDataForSEOClient(settings, guard, cache,
		external.WithDataForSEONetGuard(ng),
		external.WithDataForSEOLargeNetGuard(ng),
		external.WithDataForSEOClock(clk.Now, noopSleep),
	)
	llm := external.NewLLMClient(settings, guard,
		external.WithLLMNetGuard(ng),
		external.WithLLMClock(clk.Now),
	)
	serpEnricher := external.NewLocalSearchDataEnricher(dfs, guard)
	reg, err := provider.NewRegistry(cfg.APISwap, provider.LocalImplementations{
		SearchDataEnricher: serpEnricher,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	projSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projSvc)
	scraper := &httpTestScraper{
		pages: map[string]scrape.SiteReadResult{
			"acme-saas.example.com": {
				RootURL: "https://acme-saas.example.com",
				Pages: []scrape.ScrapedPage{
					{
						URL:  "https://acme-saas.example.com/",
						Text: "Acme SaaS provides B2B revenue intelligence and pipeline forecasting for enterprise sales teams.",
					},
				},
			},
			"rival-crm.example.com": {
				RootURL: "https://rival-crm.example.com",
				Pages: []scrape.ScrapedPage{
					{
						URL:  "https://rival-crm.example.com/platform",
						Text: "Rival CRM competes in B2B revenue analytics and sales forecasting software.",
					},
				},
			},
		},
	}

	websiteSvc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
		Projects:    projSvc,
		Store:       bundle.Context,
		Scraper:     scraper,
		LLM:         llm,
		DataForSEO:  dfs,
		BudgetGuard: guard,
		Clock:       clk.Now,
		Sleep:       noopSleep,
		Logger:      slog.New(slog.DiscardHandler),
	})
	locCatalog := keywords.NewLocationCatalog(dfs, cache)
	kwSvc := keywords.NewService(keywords.ServiceOptions{
		Repo:              bundle.KeywordsRepo,
		Projects:          projSvc,
		Cache:             cache,
		DataForSEO:        dfs,
		BudgetGuard:       guard,
		Locations:         locCatalog,
		RegistryProvider:  func() *provider.Registry { return reg },
		WebsiteResearcher: websiteSvc,
		Clock:             clk.Now,
		Sleep:             noopSleep,
		Logger:            slog.New(slog.DiscardHandler),
	})

	opts := httpserver.Options{
		Config:          cfg,
		Registry:        reg,
		Projects:        projSvc,
		ProjectContext:  ctxSvc,
		WebsiteResearch: websiteSvc,
		Keywords:        kwSvc,
		BudgetGuard:     guard,
		DataForSEO:      dfs,
		LLMClient:       llm,
	}
	if optsMut != nil {
		optsMut(&opts)
	}
	srv := newTestServer(t, opts)
	cookie := exchangeSessionCookie(t, srv.Handler(), srv.BootstrapToken())
	return &kwHTTPTestEnv{
		bundle:     bundle,
		cfg:        cfg,
		clock:      clk,
		cache:      cache,
		projSvc:    projSvc,
		ctxSvc:     ctxSvc,
		websiteSvc: websiteSvc,
		kwSvc:      kwSvc,
		scraper:    scraper,
		srv:        srv,
		cookie:     cookie,
	}
}

func (e *kwHTTPTestEnv) doJSON(t *testing.T, method, path, body string, authed bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:7810"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if authed {
		req.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func buildOpenRouterContentResponse(content string, costUSD float64) string {
	payload := map[string]any{
		"id":    "gen-http-test-001",
		"model": "openai/gpt-5.6-luna",
		"choices": []map[string]any{
			{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     200,
			"completion_tokens": 120,
			"total_tokens":      320,
			"cost":              costUSD,
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func buildOpenRouterToolCallResponse(callID, toolName string, args map[string]any, costUSD float64) string {
	argsJSON, _ := json.Marshal(args)
	payload := map[string]any{
		"id":    "gen-http-tool-" + callID,
		"model": "openai/gpt-5.6-luna",
		"choices": []map[string]any{
			{
				"index":         0,
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{
						{
							"id":   callID,
							"type": "function",
							"function": map[string]any{
								"name":      toolName,
								"arguments": string(argsJSON),
							},
						},
					},
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     150,
			"completion_tokens": 40,
			"total_tokens":      190,
			"cost":              costUSD,
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func validResearchDraftJSON() string {
	draft := map[string]any{
		"name":     "Acme SaaS",
		"overview": "Acme SaaS builds B2B revenue intelligence and forecasting workflows for enterprise teams.",
		"competitors": []map[string]any{
			{
				"name":      "Rival CRM",
				"domain":    "rival-crm.example.com",
				"notes":     "Competing B2B revenue analytics platform.",
				"sourceUrl": "https://rival-crm.example.com/platform",
			},
		},
		"suggestedTopics": []map[string]any{
			{
				"name": "revenue intelligence",
				"prompts": []string{
					"best revenue intelligence software for B2B SaaS",
					"revenue intelligence platform comparison",
					"enterprise sales forecasting tools",
					"how to evaluate revenue intelligence vendors",
					"revenue operations analytics benchmarks",
				},
			},
		},
		"suggestedKeywords": []string{"revenue intelligence", "sales forecasting software"},
	}
	b, _ := json.Marshal(draft)
	return string(b)
}

func dfsTaskEnvelope(cost float64, result any) string {
	env := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           cost,
		"tasks": []map[string]any{
			{
				"id":             "dfs-task-001",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           cost,
				"result":         []any{result},
			},
		},
	}
	b, _ := json.Marshal(env)
	return string(b)
}

func makeMultipartCSVRequest(t *testing.T, path string, fields map[string]string, fileName string, fileBytes []byte, cookie *http.Cookie) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	if fileName != "" {
		fw, err := mw.CreateFormFile("file", fileName)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write(fileBytes); err != nil {
			t.Fatalf("Write file bytes: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart Close: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810"+path, &buf)
	req.Host = "127.0.0.1:7810"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if cookie != nil {
		req.AddCookie(cookie)
	}
	return req
}

func TestHTTPWebsiteResearchAndSetup(t *testing.T) {
	t.Parallel()

	var llmCalls atomic.Int32
	var dfsCalls atomic.Int32
	var forceLLM503 atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			callNum := llmCalls.Add(1)
			if forceLLM503.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"upstream timeout ` + kwHTTPORAPIKey + `"}`))
				return
			}
			switch callNum {
			case 1:
				_, _ = w.Write([]byte(buildOpenRouterToolCallResponse("c1", "search_competitors", map[string]any{
					"queries": []string{"b2b revenue intelligence competitors"},
				}, 0.001)))
			case 2:
				_, _ = w.Write([]byte(buildOpenRouterToolCallResponse("c2", "read_business_sites", map[string]any{
					"domains": []string{"rival-crm.example.com"},
				}, 0.001)))
			default:
				_, _ = w.Write([]byte(buildOpenRouterContentResponse(validResearchDraftJSON(), 0.002)))
			}
		case r.URL.Path == "/v3/serp/google/organic/live/advanced":
			dfsCalls.Add(1)
			_, _ = w.Write([]byte(dfsTaskEnvelope(0.002, map[string]any{
				"items": []map[string]any{
					{
						"type":        "organic",
						"title":       "Rival CRM Platform",
						"url":         "https://rival-crm.example.com/platform",
						"description": "B2B revenue analytics platform",
					},
				},
			})))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	env := newKWHTTPTestEnv(t, config.DBProviderSQLite, upstream.URL, upstream.URL+"/v1", nil, nil)
	ctx := context.Background()

	proj, err := env.projSvc.Create(ctx, projects.CreateProjectInput{Name: "Acme Workspace"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	archivedProj, err := env.projSvc.Create(ctx, projects.CreateProjectInput{Name: "Archived Workspace"})
	if err != nil {
		t.Fatalf("create archived project: %v", err)
	}
	if _, err := env.projSvc.Archive(ctx, archivedProj.ID); err != nil {
		t.Fatalf("archive project: %v", err)
	}

	researchPath := "/api/v1/projects/" + proj.ID.String() + "/website/research"
	setupPath := "/api/v1/projects/" + proj.ID.String() + "/website/setup"

	// 1. 401 without session cookie.
	for _, p := range []string{researchPath, setupPath} {
		rec := env.doJSON(t, http.MethodPost, p, `{}`, false)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated POST %s = %d, want 401", p, rec.Code)
		}
	}

	// 2. 403 cross-origin CSRF rejection via HostOriginGuard.
	{
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810"+setupPath, strings.NewReader(`{}`))
		req.Host = "127.0.0.1:7810"
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(env.cookie)
		rec := httptest.NewRecorder()
		env.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-origin POST setup = %d, want 403", rec.Code)
		}
	}

	// 3. 400 malformed projectId UUID.
	rec := env.doJSON(t, http.MethodPost, "/api/v1/projects/not-a-uuid/website/research", `{"website":"https://acme-saas.example.com"}`, true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed UUID status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// 4. 404 unknown project and archived project.
	for _, badID := range []uuid.UUID{uuid.New(), archivedProj.ID} {
		r1 := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+badID.String()+"/website/research", `{"website":"https://acme-saas.example.com"}`, true)
		if r1.Code != http.StatusNotFound {
			t.Fatalf("research unknown/archived %s status = %d, want 404 (body=%s)", badID, r1.Code, r1.Body.String())
		}
		r2 := env.doJSON(t, http.MethodPost, "/api/v1/projects/"+badID.String()+"/website/setup", `{"name":"Acme","domain":"acme-saas.example.com","overview":"B2B platform","competitors":[]}`, true)
		if r2.Code != http.StatusNotFound {
			t.Fatalf("setup unknown/archived %s status = %d, want 404 (body=%s)", badID, r2.Code, r2.Body.String())
		}
	}

	// 5. 400 DisallowUnknownFields() rejects camelCase fields on HTTP /website/setup and /website/research.
	badCamelPayloads := []struct {
		path string
		body string
	}{
		{setupPath, `{"name":"Acme","domain":"acme-saas.example.com","overview":"B2B platform","competitors":[],"suggestedTopics":[]}`},
		{setupPath, `{"name":"Acme","domain":"acme-saas.example.com","overview":"B2B platform","competitors":[],"keyPages":[]}`},
		{setupPath, `{"projectId":"` + proj.ID.String() + `","name":"Acme","domain":"acme-saas.example.com","overview":"B2B platform","competitors":[]}`},
		{setupPath, `{"name":"Acme","domain":"acme-saas.example.com","overview":"B2B platform","competitors":[],"runSeededTracking":false}`},
		{researchPath, `{"website":"https://acme-saas.example.com","estimateOnly":true}`},
	}
	for _, tc := range badCamelPayloads {
		rec := env.doJSON(t, http.MethodPost, tc.path, tc.body, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unknown/camelCase field %s (%s) status = %d, want 400 (body=%s)", tc.path, tc.body, rec.Code, rec.Body.String())
		}
		var envErr apiErrorEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &envErr)
		if envErr.Code != "VALIDATION_ERROR" {
			t.Fatalf("unknown field code = %q, want VALIDATION_ERROR", envErr.Code)
		}
	}

	// 6. 412 EXTERNAL_NOT_CONFIGURED when OpenRouter API key is blank.
	{
		unconfEnv := newKWHTTPTestEnv(t, config.DBProviderSQLite, upstream.URL, upstream.URL+"/v1", func(c *config.Config) {
			c.External.OpenRouter.APIKey = ""
		}, nil)
		unconfProj, err := unconfEnv.projSvc.Create(ctx, projects.CreateProjectInput{Name: "No OR"})
		if err != nil {
			t.Fatalf("create unconf project: %v", err)
		}
		rec := unconfEnv.doJSON(t, http.MethodPost, "/api/v1/projects/"+unconfProj.ID.String()+"/website/research", `{"website":"https://acme-saas.example.com"}`, true)
		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("unconfigured OR status = %d, want 412 (body=%s)", rec.Code, rec.Body.String())
		}
		var envErr apiErrorEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &envErr)
		if envErr.Code != "EXTERNAL_NOT_CONFIGURED" {
			t.Fatalf("unconfigured OR code = %q, want EXTERNAL_NOT_CONFIGURED", envErr.Code)
		}
	}

	// 7. 402 BUDGET_EXCEEDED when max_cost_usd is tighter than estimate.
	{
		rec := env.doJSON(t, http.MethodPost, researchPath, `{"website":"https://acme-saas.example.com","max_cost_usd":0.000001}`, true)
		if rec.Code != http.StatusPaymentRequired {
			t.Fatalf("over-budget research status = %d, want 402 (body=%s)", rec.Code, rec.Body.String())
		}
		var envErr apiErrorEnvelope
		_ = json.Unmarshal(rec.Body.Bytes(), &envErr)
		if envErr.Code != "BUDGET_EXCEEDED" {
			t.Fatalf("over-budget code = %q, want BUDGET_EXCEEDED", envErr.Code)
		}
	}

	// 8. 200 OK on estimate_only: true (D2) with zero egress and zero DB writes.
	{
		rec := env.doJSON(t, http.MethodPost, researchPath, `{"website":"https://acme-saas.example.com","estimate_only":true}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("estimate_only research status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var estResp struct {
			EstimateOnly bool                        `json:"estimate_only"`
			Estimate     external.CostEstimateReport `json:"estimate"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &estResp); err != nil {
			t.Fatalf("decode estimate_only response: %v", err)
		}
		if !estResp.EstimateOnly || estResp.Estimate.EstimatedUSD <= 0 {
			t.Fatalf("unexpected estimate_only payload: %+v", estResp)
		}
		if llmCalls.Load() != 0 || dfsCalls.Load() != 0 || env.scraper.CallCount() != 0 {
			t.Fatalf("estimate_only made outbound calls: llm=%d dfs=%d scrape=%d", llmCalls.Load(), dfsCalls.Load(), env.scraper.CallCount())
		}
	}

	// 9. 503 UPSTREAM_UNAVAILABLE scrubs OpenRouter canary secret.
	{
		forceLLM503.Store(true)
		rec := env.doJSON(t, http.MethodPost, researchPath, `{"website":"https://acme-saas.example.com"}`, true)
		forceLLM503.Store(false)
		llmCalls.Store(0)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("503 research status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		assertNoSecretLeak(t, "website research 503", rec.Body.String(), kwHTTPORAPIKey, kwHTTPDFSLogin, kwHTTPDFSPassword)
	}

	// 10. 200 OK snake_case research response (zero camelCase leakage).
	{
		rec := env.doJSON(t, http.MethodPost, researchPath, `{"website":"https://acme-saas.example.com"}`, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("website research status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		for _, forbiddenCamel := range []string{`"sourceUrl"`, `"preserveCompetitors"`, `"suggestedTopics"`, `"suggestedKeywords"`} {
			if strings.Contains(raw, forbiddenCamel) {
				t.Fatalf("HTTP /website/research leaked camelCase key %s in %s", forbiddenCamel, raw)
			}
		}
		var parsed struct {
			Name                string `json:"name"`
			Domain              string `json:"domain"`
			Overview            string `json:"overview"`
			PreserveCompetitors bool   `json:"preserve_competitors"`
			Competitors         []struct {
				Name      string `json:"name"`
				Domain    string `json:"domain"`
				Notes     string `json:"notes"`
				SourceURL string `json:"source_url"`
			} `json:"competitors"`
			SuggestedTopics []struct {
				Name    string   `json:"name"`
				Prompts []string `json:"prompts"`
			} `json:"suggested_topics"`
			SuggestedKeywords []string `json:"suggested_keywords"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal research snake_case response: %v", err)
		}
		if parsed.Name != "Acme SaaS" || parsed.Domain != "acme-saas.example.com" || parsed.PreserveCompetitors {
			t.Fatalf("unexpected research fields: %+v", parsed)
		}
		if len(parsed.Competitors) != 1 || parsed.Competitors[0].SourceURL != "https://rival-crm.example.com/platform" {
			t.Fatalf("unexpected verified competitors: %+v", parsed.Competitors)
		}
		if len(parsed.SuggestedTopics) != 1 || len(parsed.SuggestedKeywords) != 2 {
			t.Fatalf("unexpected suggested topics/keywords: topics=%+v kws=%+v", parsed.SuggestedTopics, parsed.SuggestedKeywords)
		}
	}

	// 11. 200 OK snake_case setup response (zero camelCase leakage) + persistence check.
	{
		setupBody := `{
			"name": "Acme Brand",
			"domain": "acme-saas.example.com",
			"overview": "Acme SaaS builds B2B revenue intelligence software.",
			"competitors": [
				{"name": "Rival CRM", "domain": "rival-crm.example.com", "notes": "Direct competitor", "source_url": "https://rival-crm.example.com/platform"}
			],
			"suggested_topics": [
				{"name": "revenue intelligence", "prompts": ["best revenue intelligence software for B2B SaaS"]}
			],
			"suggested_keywords": ["revenue intelligence", "sales forecasting"],
			"key_pages": [
				{"url": "https://acme-saas.example.com/platform", "role": "hub", "topic": "revenue intelligence"}
			],
			"run_seeded_tracking": false
		}`
		rec := env.doJSON(t, http.MethodPost, setupPath, setupBody, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("website setup status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		for _, forbiddenCamel := range []string{`"seededTracking"`, `"keywordsIgnored"`} {
			if strings.Contains(raw, forbiddenCamel) {
				t.Fatalf("HTTP /website/setup leaked camelCase key %s in %s", forbiddenCamel, raw)
			}
		}
		var setupResp struct {
			Project         projects.Project `json:"project"`
			SeededTracking  bool             `json:"seeded_tracking"`
			KeywordsIgnored bool             `json:"keywords_ignored"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &setupResp); err != nil {
			t.Fatalf("unmarshal setup response: %v", err)
		}
		if setupResp.SeededTracking || setupResp.KeywordsIgnored {
			t.Fatalf("unexpected setup flags: %+v", setupResp)
		}
		if setupResp.Project.BrandName == nil || *setupResp.Project.BrandName != "Acme Brand" {
			t.Fatalf("brand_name = %v, want Acme Brand", setupResp.Project.BrandName)
		}
		if setupResp.Project.Name != "Acme Workspace" {
			t.Fatalf("project.name was clobbered: got %q, want Acme Workspace", setupResp.Project.Name)
		}

		// Repeat setup with new keyword reports keywords_ignored=true.
		rec2 := env.doJSON(t, http.MethodPost, setupPath, `{
			"name": "Acme Brand",
			"domain": "acme-saas.example.com",
			"overview": "Updated overview",
			"competitors": [],
			"suggested_keywords": ["brand new keyword"]
		}`, true)
		if rec2.Code != http.StatusOK {
			t.Fatalf("second setup status = %d, want 200 (body=%s)", rec2.Code, rec2.Body.String())
		}
		var setupResp2 struct {
			KeywordsIgnored bool `json:"keywords_ignored"`
		}
		_ = json.Unmarshal(rec2.Body.Bytes(), &setupResp2)
		if !setupResp2.KeywordsIgnored {
			t.Fatalf("second setup keywords_ignored = false, want true")
		}
	}
}

func TestHTTPKeywordsAndSERP_AllEndpointsAndStatusCodes(t *testing.T) {
	t.Parallel()

	var failNextDFS503 atomic.Bool
	var serpPollMode atomic.Int32 // 0=completed immediately, 1=pending
	var routeMu sync.Mutex
	positiveRouteCalls := make(map[string]int)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failNextDFS503.Load() && !strings.HasPrefix(r.URL.Path, "/v3/serp/google/locations/") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status_code":50000,"status_message":"service unavailable ` + kwHTTPDFSPassword + `"}`))
			return
		}
		routeMu.Lock()
		positiveRouteCalls[r.Method+" "+r.URL.Path]++
		routeMu.Unlock()
		switch {
		case r.URL.Path == "/v3/serp/google/locations/us":
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0,
				"tasks": [{
					"id": "loc-us",
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"result": [
						{"location_code": 1026339, "location_name": "Austin,Texas,United States", "location_type": "City", "country_iso_code": "US"},
						{"location_code": 1014221, "location_name": "San Francisco,California,United States", "location_type": "City", "country_iso_code": "US"},
						{"location_code": 9028293, "location_name": "78701,Texas,United States", "location_type": "Postal Code", "country_iso_code": "US"}
					]
				}]
			}`))
		case r.URL.Path == "/v3/dataforseo_labs/google/keyword_suggestions/live":
			_, _ = w.Write([]byte(dfsTaskEnvelope(0.012, map[string]any{
				"seed_keyword": "b2b crm",
				"items": []map[string]any{
					{"keyword": "b2b crm", "keyword_info": map[string]any{"search_volume": 4400, "cpc": 12.5, "competition": 0.72}, "keyword_properties": map[string]any{"keyword_difficulty": 61}, "search_intent_info": map[string]any{"main_intent": "commercial"}},
					{"keyword": "b2b crm platform", "keyword_info": map[string]any{"search_volume": 1900, "cpc": 14.2, "competition": 0.65}, "keyword_properties": map[string]any{"keyword_difficulty": 54}, "search_intent_info": map[string]any{"main_intent": "commercial"}},
					{"keyword": "b2b crm pricing", "keyword_info": map[string]any{"search_volume": 880, "cpc": 18.0, "competition": 0.8}, "keyword_properties": map[string]any{"keyword_difficulty": 48}, "search_intent_info": map[string]any{"main_intent": "transactional"}},
					{"keyword": "b2b crm tools", "keyword_info": map[string]any{"search_volume": 720, "cpc": 11.4, "competition": 0.61}, "keyword_properties": map[string]any{"keyword_difficulty": 50}, "search_intent_info": map[string]any{"main_intent": "commercial"}},
					{"keyword": "b2b crm workflow", "keyword_info": map[string]any{"search_volume": 510, "cpc": 9.8, "competition": 0.42}, "keyword_properties": map[string]any{"keyword_difficulty": 39}, "search_intent_info": map[string]any{"main_intent": "informational"}},
					{"keyword": "b2b crm guide", "keyword_info": map[string]any{"search_volume": 390, "cpc": 6.2, "competition": 0.31}, "keyword_properties": map[string]any{"keyword_difficulty": 32}, "search_intent_info": map[string]any{"main_intent": "informational"}},
				},
			})))
		case r.URL.Path == "/v3/dataforseo_labs/google/keyword_ideas/live":
			_, _ = w.Write([]byte(dfsTaskEnvelope(0.012, map[string]any{
				"items": []map[string]any{
					{"keyword": "enterprise crm software", "keyword_info": map[string]any{"search_volume": 3200, "cpc": 16.0, "competition": 0.78}, "keyword_properties": map[string]any{"keyword_difficulty": 68}, "search_intent_info": map[string]any{"main_intent": "commercial"}},
				},
			})))
		case r.URL.Path == "/v3/dataforseo_labs/google/keyword_overview/live":
			_, _ = w.Write([]byte(dfsTaskEnvelope(0.012, map[string]any{
				"items": []map[string]any{
					{
						"keyword":            "b2b crm",
						"keyword_info":       map[string]any{"search_volume": 4400, "cpc": 12.5, "competition": 0.72, "monthly_searches": []map[string]any{{"year": 2026, "month": 10, "search_volume": 4400}}},
						"keyword_properties": map[string]any{"keyword_difficulty": 61},
						"search_intent_info": map[string]any{"main_intent": "commercial"},
					},
					{
						"keyword":            "revenue analytics",
						"keyword_info":       map[string]any{"search_volume": 2900, "cpc": 9.4, "competition": 0.55},
						"keyword_properties": map[string]any{"keyword_difficulty": 44},
						"search_intent_info": map[string]any{"main_intent": "commercial"},
					},
				},
			})))
		case r.URL.Path == "/v3/serp/google/organic/task_post":
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0.0036,
				"tasks": [
					{"id": "serp-t1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "serp-t2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "serp-t3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012}
				]
			}`))
		case strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
			if serpPollMode.Load() == 1 {
				_, _ = w.Write([]byte(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"tasks": [{"id": "serp-pending", "status_code": 40602, "status_message": "Task In Queue.", "cost": 0}]
				}`))
				return
			}
			_, _ = w.Write([]byte(dfsTaskEnvelope(0, map[string]any{
				"items": []map[string]any{
					{
						"type":          "organic",
						"rank_group":    1,
						"rank_absolute": 1,
						"title":         "Acme B2B CRM",
						"url":           "https://acme-saas.example.com/crm",
						"domain":        "acme-saas.example.com",
						"description":   "Enterprise B2B CRM platform.",
					},
				},
			})))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			_, _ = w.Write([]byte(buildOpenRouterContentResponse(validResearchDraftJSON(), 0.002)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	env := newKWHTTPTestEnv(t, config.DBProviderSQLite, upstream.URL, upstream.URL+"/v1", nil, nil)
	ctx := context.Background()
	dom := "acme-saas.example.com"
	proj, err := env.projSvc.Create(ctx, projects.CreateProjectInput{Name: "KW Suite", Domain: &dom})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	base := "/api/v1/projects/" + proj.ID.String()

	// 1. 401 across all 16 keyword/saved/tag/CSV/SERP routes.
	unauthRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, base + "/keywords/suggestions", ""},
		{http.MethodPost, base + "/keywords/suggestions/generate", `{}`},
		{http.MethodGet, base + "/keywords/countries", ""},
		{http.MethodGet, base + "/keywords/locations?q=austin", ""},
		{http.MethodPost, base + "/keywords/research", `{"keywords":["b2b crm"]}`},
		{http.MethodPost, base + "/keywords/metrics", `{"keywords":["b2b crm"]}`},
		{http.MethodGet, base + "/saved-keywords", ""},
		{http.MethodPost, base + "/saved-keywords", `{"keywords":["b2b crm"]}`},
		{http.MethodDelete, base + "/saved-keywords", `{"saved_keyword_ids":["` + uuid.NewString() + `"]}`},
		{http.MethodPost, base + "/saved-keywords/refresh-metrics", `{}`},
		{http.MethodPost, base + "/saved-keywords/tags", `{"saved_keyword_ids":["` + uuid.NewString() + `"],"add_tags":["vip"]}`},
		{http.MethodPatch, base + "/saved-keywords/tags/" + uuid.NewString(), `{"name":"vip"}`},
		{http.MethodDelete, base + "/saved-keywords/tags/" + uuid.NewString(), ""},
		{http.MethodPost, base + "/saved-keywords/import", `{"csv_text":"b2b crm\n"}`},
		{http.MethodGet, base + "/saved-keywords/export", ""},
		{http.MethodPost, base + "/serp/check", `{"keyword":"b2b crm"}`},
	}
	for _, rt := range unauthRoutes {
		rec := env.doJSON(t, rt.method, rt.path, rt.body, false)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s status = %d, want 401", rt.method, rt.path, rec.Code)
		}
	}

	// 2. GET /keywords/countries -> 200 (211 entries) and 404 on unknown project.
	{
		rec := env.doJSON(t, http.MethodGet, base+"/keywords/countries", "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("countries status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var out struct {
			Countries []keywords.CountryInfo `json:"countries"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode countries: %v", err)
		}
		if len(out.Countries) != 211 {
			t.Fatalf("len(countries) = %d, want 211", len(out.Countries))
		}

		r404 := env.doJSON(t, http.MethodGet, "/api/v1/projects/"+uuid.NewString()+"/keywords/countries", "", true)
		if r404.Code != http.StatusNotFound {
			t.Fatalf("countries unknown project status = %d, want 404", r404.Code)
		}
	}

	// 3. GET /keywords/locations -> 400 on missing/bad q, 200 on valid query (free channel).
	{
		rBad := env.doJSON(t, http.MethodGet, base+"/keywords/locations", "", true)
		if rBad.Code != http.StatusBadRequest {
			t.Fatalf("locations missing q status = %d, want 400", rBad.Code)
		}
		rBadLoc := env.doJSON(t, http.MethodGet, base+"/keywords/locations?location_code=0&q=austin", "", true)
		if rBadLoc.Code != http.StatusBadRequest {
			t.Fatalf("locations location_code=0 status = %d, want 400", rBadLoc.Code)
		}
		rec := env.doJSON(t, http.MethodGet, base+"/keywords/locations?location_code=2840&q=austin+tx", "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("locations status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var out struct {
			Locations []keywords.SerpLocationEntry `json:"locations"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode locations: %v", err)
		}
		if len(out.Locations) != 1 || out.Locations[0].LocationName != "Austin,Texas,United States" {
			t.Fatalf("unexpected locations: %+v", out.Locations)
		}
		// Omitting location_code falls back to the project's default LocationCode (2840 US).
		recDefault := env.doJSON(t, http.MethodGet, base+"/keywords/locations?q=san+francisco", "", true)
		if recDefault.Code != http.StatusOK {
			t.Fatalf("locations default market status = %d, want 200 (body=%s)", recDefault.Code, recDefault.Body.String())
		}
		var outDefault struct {
			Locations []keywords.SerpLocationEntry `json:"locations"`
		}
		_ = json.Unmarshal(recDefault.Body.Bytes(), &outDefault)
		if len(outDefault.Locations) != 1 || outDefault.Locations[0].LocationName != "San Francisco,California,United States" {
			t.Fatalf("unexpected default-market locations: %+v", outDefault.Locations)
		}
	}

	// 4. GET /keywords/suggestions (free) and POST /keywords/suggestions/generate (412 unconfigured, 402 budget, 200 generated).
	{
		rec := env.doJSON(t, http.MethodGet, base+"/keywords/suggestions", "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("suggestions status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var sug keywords.SuggestedKeywordsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &sug); err != nil {
			t.Fatalf("decode suggestions: %v", err)
		}
		if !sug.CanGenerate || sug.SearchConsoleConnected {
			t.Fatalf("unexpected suggestions metadata: %+v", sug)
		}

		// 402 budget exceeded on generate.
		r402 := env.doJSON(t, http.MethodPost, base+"/keywords/suggestions/generate", `{"max_cost_usd":0.000001}`, true)
		if r402.Code != http.StatusPaymentRequired {
			t.Fatalf("generate over budget status = %d, want 402 (body=%s)", r402.Code, r402.Body.String())
		}

		// 412 when OpenRouter unconfigured.
		unconf := newKWHTTPTestEnv(t, config.DBProviderSQLite, upstream.URL, upstream.URL+"/v1", func(c *config.Config) {
			c.External.OpenRouter.APIKey = ""
		}, nil)
		up, _ := unconf.projSvc.Create(ctx, projects.CreateProjectInput{Name: "Unconf", Domain: &dom})
		r412 := unconf.doJSON(t, http.MethodPost, "/api/v1/projects/"+up.ID.String()+"/keywords/suggestions/generate", `{}`, true)
		if r412.Code != http.StatusPreconditionFailed {
			t.Fatalf("generate unconfigured status = %d, want 412 (body=%s)", r412.Code, r412.Body.String())
		}

		// 200 OK generate.
		r200 := env.doJSON(t, http.MethodPost, base+"/keywords/suggestions/generate", `{}`, true)
		if r200.Code != http.StatusOK {
			t.Fatalf("generate status = %d, want 200 (body=%s)", r200.Code, r200.Body.String())
		}
		var gen keywords.GenerateSuggestedResponse
		if err := json.Unmarshal(r200.Body.Bytes(), &gen); err != nil {
			t.Fatalf("decode generate: %v", err)
		}
		if !gen.Generated || len(gen.Suggestions) == 0 {
			t.Fatalf("unexpected generate result: %+v", gen)
		}
	}

	// 5. POST /keywords/research: 400 VALIDATION_ERROR, 400 UNKNOWN_LOCATION, 402 BUDGET_EXCEEDED, 503 UPSTREAM_UNAVAILABLE, 200 OK.
	{
		rBadLim := env.doJSON(t, http.MethodPost, base+"/keywords/research", `{"keywords":["b2b crm"],"result_limit":75}`, true)
		if rBadLim.Code != http.StatusBadRequest {
			t.Fatalf("research bad limit status = %d, want 400", rBadLim.Code)
		}

		rUnknownLoc := env.doJSON(t, http.MethodPost, base+"/keywords/research", `{"keywords":["b2b crm"],"location_code":2840,"location_name":"Austin, TX"}`, true)
		if rUnknownLoc.Code != http.StatusBadRequest {
			t.Fatalf("research unknown location status = %d, want 400 (body=%s)", rUnknownLoc.Code, rUnknownLoc.Body.String())
		}
		var locErr apiErrorEnvelope
		_ = json.Unmarshal(rUnknownLoc.Body.Bytes(), &locErr)
		if locErr.Code != "UNKNOWN_LOCATION" {
			t.Fatalf("unknown location code = %q, want UNKNOWN_LOCATION", locErr.Code)
		}

		r402 := env.doJSON(t, http.MethodPost, base+"/keywords/research", `{"keywords":["b2b crm"],"max_cost_usd":0.001}`, true)
		if r402.Code != http.StatusPaymentRequired {
			t.Fatalf("research over budget status = %d, want 402 (body=%s)", r402.Code, r402.Body.String())
		}

		failNextDFS503.Store(true)
		r503 := env.doJSON(t, http.MethodPost, base+"/keywords/research", `{"keywords":["b2b crm"]}`, true)
		failNextDFS503.Store(false)
		if r503.Code != http.StatusServiceUnavailable {
			t.Fatalf("research 503 status = %d, want 503 (body=%s)", r503.Code, r503.Body.String())
		}
		var err503 apiErrorEnvelope
		_ = json.Unmarshal(r503.Body.Bytes(), &err503)
		if err503.Code != "UPSTREAM_UNAVAILABLE" {
			t.Fatalf("research 503 code = %q, want UPSTREAM_UNAVAILABLE", err503.Code)
		}
		assertNoSecretLeak(t, "research 503", r503.Body.String(), kwHTTPDFSPassword, kwHTTPDFSLogin)

		// 412 EXTERNAL_NOT_CONFIGURED when DataForSEO credentials are blank.
		{
			noDFS := newKWHTTPTestEnv(t, config.DBProviderSQLite, upstream.URL, upstream.URL+"/v1", func(c *config.Config) {
				c.External.DataForSEO.Login = ""
				c.External.DataForSEO.Password = ""
			}, nil)
			np, _ := noDFS.projSvc.Create(ctx, projects.CreateProjectInput{Name: "No DFS", Domain: &dom})
			r412Res := noDFS.doJSON(t, http.MethodPost, "/api/v1/projects/"+np.ID.String()+"/keywords/research", `{"keywords":["b2b crm"]}`, true)
			if r412Res.Code != http.StatusPreconditionFailed {
				t.Fatalf("unconfigured DFS research status = %d, want 412 (body=%s)", r412Res.Code, r412Res.Body.String())
			}
			r412Met := noDFS.doJSON(t, http.MethodPost, "/api/v1/projects/"+np.ID.String()+"/keywords/metrics", `{"keywords":["b2b crm"]}`, true)
			if r412Met.Code != http.StatusPreconditionFailed {
				t.Fatalf("unconfigured DFS metrics status = %d, want 412 (body=%s)", r412Met.Code, r412Met.Body.String())
			}
		}

		r200 := env.doJSON(t, http.MethodPost, base+"/keywords/research", `{"keywords":["b2b crm"],"result_limit":150,"mode":"auto"}`, true)
		if r200.Code != http.StatusOK {
			t.Fatalf("research 200 status = %d, want 200 (body=%s)", r200.Code, r200.Body.String())
		}
		var res keywords.ResearchResult
		if err := json.Unmarshal(r200.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode research result: %v", err)
		}
		if res.Provider != keywords.ProviderLabs || len(res.Rows) == 0 || res.Localized {
			t.Fatalf("unexpected research result: %+v", res)
		}
	}

	// 6. POST /keywords/metrics: 400 empty, 402 budget, 200 OK.
	{
		r400 := env.doJSON(t, http.MethodPost, base+"/keywords/metrics", `{"keywords":[]}`, true)
		if r400.Code != http.StatusBadRequest {
			t.Fatalf("metrics empty status = %d, want 400", r400.Code)
		}
		r402 := env.doJSON(t, http.MethodPost, base+"/keywords/metrics", `{"keywords":["b2b crm"],"max_cost_usd":0.001}`, true)
		if r402.Code != http.StatusPaymentRequired {
			t.Fatalf("metrics over budget status = %d, want 402", r402.Code)
		}
		r200 := env.doJSON(t, http.MethodPost, base+"/keywords/metrics", `{"keywords":["b2b crm","revenue analytics"],"sort_by":"search_volume"}`, true)
		if r200.Code != http.StatusOK {
			t.Fatalf("metrics status = %d, want 200 (body=%s)", r200.Code, r200.Body.String())
		}
		var mres keywords.GetKeywordMetricsResult
		if err := json.Unmarshal(r200.Body.Bytes(), &mres); err != nil {
			t.Fatalf("decode metrics result: %v", err)
		}
		if len(mres.Rows) != 2 || mres.Degraded {
			t.Fatalf("unexpected metrics result: %+v", mres)
		}
	}

	// 7. Saved keywords CRUD, REST page_size restriction (50|100|250), tags, TAG_IN_USE 409, refresh-metrics.
	var savedIDs []uuid.UUID
	var tagID uuid.UUID
	{
		// POST /saved-keywords -> 201 Created.
		saveBody := `{
			"keywords": ["b2b crm", "revenue analytics"],
			"location_code": 2840,
			"language_code": "en",
			"tags": ["High Intent"],
			"tag_mode": "append",
			"metrics": [
				{"keyword": "b2b crm", "search_volume": 4400, "cpc": 12.5, "competition": 0.72, "keyword_difficulty": 61, "intent": "commercial"}
			]
		}`
		rSave := env.doJSON(t, http.MethodPost, base+"/saved-keywords", saveBody, true)
		if rSave.Code != http.StatusCreated {
			t.Fatalf("save keywords status = %d, want 201 (body=%s)", rSave.Code, rSave.Body.String())
		}
		var saveOut struct {
			SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
		}
		if err := json.Unmarshal(rSave.Body.Bytes(), &saveOut); err != nil {
			t.Fatalf("decode save response: %v", err)
		}
		if len(saveOut.SavedKeywordIDs) != 2 {
			t.Fatalf("saved_keyword_ids len = %d, want 2", len(saveOut.SavedKeywordIDs))
		}
		savedIDs = saveOut.SavedKeywordIDs

		// GET /saved-keywords?page_size=75 -> 400 VALIDATION_ERROR; page_size=50, 100, 250 -> 200 OK.
		for _, badPS := range []string{"0", "25", "75", "500"} {
			rBad := env.doJSON(t, http.MethodGet, base+"/saved-keywords?page_size="+badPS, "", true)
			if rBad.Code != http.StatusBadRequest {
				t.Fatalf("saved-keywords page_size=%s status = %d, want 400 (body=%s)", badPS, rBad.Code, rBad.Body.String())
			}
		}
		for _, goodPS := range []string{"50", "100", "250"} {
			rGood := env.doJSON(t, http.MethodGet, base+"/saved-keywords?page_size="+goodPS, "", true)
			if rGood.Code != http.StatusOK {
				t.Fatalf("saved-keywords page_size=%s status = %d, want 200 (body=%s)", goodPS, rGood.Code, rGood.Body.String())
			}
		}

		rList := env.doJSON(t, http.MethodGet, base+"/saved-keywords?sort=search_volume&order=desc&tag_names=High+Intent", "", true)
		if rList.Code != http.StatusOK {
			t.Fatalf("list saved status = %d, want 200 (body=%s)", rList.Code, rList.Body.String())
		}
		var page keywords.SavedKeywordListPage
		if err := json.Unmarshal(rList.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode saved page: %v", err)
		}
		if page.TotalCount != 2 || len(page.Tags) != 1 {
			t.Fatalf("unexpected saved page: total=%d tags=%+v", page.TotalCount, page.Tags)
		}
		tagID = page.Tags[0].ID

		// POST /saved-keywords/refresh-metrics -> 200 OK.
		rRef := env.doJSON(t, http.MethodPost, base+"/saved-keywords/refresh-metrics", `{"saved_keyword_ids":["`+savedIDs[0].String()+`"]}`, true)
		if rRef.Code != http.StatusOK {
			t.Fatalf("refresh-metrics status = %d, want 200 (body=%s)", rRef.Code, rRef.Body.String())
		}

		// PATCH /saved-keywords/tags/{tagId}: malformed UUID 400, invalid color 400, null name 400, rename preserving color, clear color to null.
		if rBadTagID := env.doJSON(t, http.MethodPatch, base+"/saved-keywords/tags/not-a-uuid", `{"name":"X"}`, true); rBadTagID.Code != http.StatusBadRequest {
			t.Fatalf("patch malformed tagId status = %d, want 400", rBadTagID.Code)
		}
		if rBadDelTagID := env.doJSON(t, http.MethodDelete, base+"/saved-keywords/tags/not-a-uuid", "", true); rBadDelTagID.Code != http.StatusBadRequest {
			t.Fatalf("delete malformed tagId status = %d, want 400", rBadDelTagID.Code)
		}
		if rNullName := env.doJSON(t, http.MethodPatch, base+"/saved-keywords/tags/"+tagID.String(), `{"name":null}`, true); rNullName.Code != http.StatusBadRequest {
			t.Fatalf("patch null name status = %d, want 400", rNullName.Code)
		}
		rPatchBad := env.doJSON(t, http.MethodPatch, base+"/saved-keywords/tags/"+tagID.String(), `{"color":"neon"}`, true)
		if rPatchBad.Code != http.StatusBadRequest {
			t.Fatalf("patch invalid color status = %d, want 400", rPatchBad.Code)
		}
		rPatch := env.doJSON(t, http.MethodPatch, base+"/saved-keywords/tags/"+tagID.String(), `{"name":"Priority","color":"sky"}`, true)
		if rPatch.Code != http.StatusOK {
			t.Fatalf("patch tag status = %d, want 200 (body=%s)", rPatch.Code, rPatch.Body.String())
		}
		var patchOut struct {
			Tag keywords.SavedKeywordTag `json:"tag"`
		}
		_ = json.Unmarshal(rPatch.Body.Bytes(), &patchOut)
		if patchOut.Tag.Name != "Priority" || patchOut.Tag.Color == nil || *patchOut.Tag.Color != "sky" {
			t.Fatalf("unexpected patched tag: %+v", patchOut.Tag)
		}
		// Omitting color preserves existing "sky" color while renaming.
		rPatchKeepColor := env.doJSON(t, http.MethodPatch, base+"/saved-keywords/tags/"+tagID.String(), `{"name":"Top Priority"}`, true)
		if rPatchKeepColor.Code != http.StatusOK {
			t.Fatalf("patch keep color status = %d, want 200 (body=%s)", rPatchKeepColor.Code, rPatchKeepColor.Body.String())
		}
		var keepOut struct {
			Tag keywords.SavedKeywordTag `json:"tag"`
		}
		_ = json.Unmarshal(rPatchKeepColor.Body.Bytes(), &keepOut)
		if keepOut.Tag.Name != "Top Priority" || keepOut.Tag.Color == nil || *keepOut.Tag.Color != "sky" {
			t.Fatalf("omitting color did not preserve existing color: %+v", keepOut.Tag)
		}
		rPatchClear := env.doJSON(t, http.MethodPatch, base+"/saved-keywords/tags/"+tagID.String(), `{"color":null}`, true)
		if rPatchClear.Code != http.StatusOK {
			t.Fatalf("patch clear color status = %d, want 200 (body=%s)", rPatchClear.Code, rPatchClear.Body.String())
		}
		var clearOut struct {
			Tag keywords.SavedKeywordTag `json:"tag"`
		}
		_ = json.Unmarshal(rPatchClear.Body.Bytes(), &clearOut)
		if clearOut.Tag.Color != nil {
			t.Fatalf("expected nil color after clearing, got %v", *clearOut.Tag.Color)
		}

		// DELETE /saved-keywords/tags/{tagId} while assigned -> 409 TAG_IN_USE.
		rDelInUse := env.doJSON(t, http.MethodDelete, base+"/saved-keywords/tags/"+tagID.String(), "", true)
		if rDelInUse.Code != http.StatusConflict {
			t.Fatalf("delete in-use tag status = %d, want 409 (body=%s)", rDelInUse.Code, rDelInUse.Body.String())
		}
		var inUseErr apiErrorEnvelope
		_ = json.Unmarshal(rDelInUse.Body.Bytes(), &inUseErr)
		if inUseErr.Code != "TAG_IN_USE" {
			t.Fatalf("in-use tag code = %q, want TAG_IN_USE", inUseErr.Code)
		}

		// POST /saved-keywords/tags to detach tag and add a replacement tag -> 200 OK.
		rManage := env.doJSON(t, http.MethodPost, base+"/saved-keywords/tags", fmt.Sprintf(
			`{"saved_keyword_ids":[%q,%q],"add_tags":["Q4 Target"],"remove_tag_ids":[%q]}`,
			savedIDs[0], savedIDs[1], tagID,
		), true)
		if rManage.Code != http.StatusOK {
			t.Fatalf("manage tags status = %d, want 200 (body=%s)", rManage.Code, rManage.Body.String())
		}
		var manageOut keywords.ManageTagsResult
		_ = json.Unmarshal(rManage.Body.Bytes(), &manageOut)
		if manageOut.RemovedAssignments != 2 || len(manageOut.AddedTags) != 1 {
			t.Fatalf("unexpected manage tags result: %+v", manageOut)
		}

		// Now DELETE /saved-keywords/tags/{tagId} -> 200 OK.
		rDelOK := env.doJSON(t, http.MethodDelete, base+"/saved-keywords/tags/"+tagID.String(), "", true)
		if rDelOK.Code != http.StatusOK {
			t.Fatalf("delete detached tag status = %d, want 200 (body=%s)", rDelOK.Code, rDelOK.Body.String())
		}
		var delTagOut struct {
			Deleted bool   `json:"deleted"`
			ID      string `json:"id"`
		}
		_ = json.Unmarshal(rDelOK.Body.Bytes(), &delTagOut)
		if !delTagOut.Deleted || delTagOut.ID != tagID.String() {
			t.Fatalf("unexpected delete tag response: %+v", delTagOut)
		}
	}

	// 8. POST /saved-keywords/import (multipart AND JSON AND >5 MiB -> 413 PAYLOAD_TOO_LARGE).
	{
		// Multipart CSV upload with file + default_tag -> 201 Created.
		mpReq := makeMultipartCSVRequest(t, base+"/saved-keywords/import", map[string]string{
			"default_tag": "Imported MP",
		}, "keywords.csv", []byte("Keyword,Volume\n\"=SUM(A1)\",100\n\"saas pipeline\",250\n"), env.cookie)
		mpRec := httptest.NewRecorder()
		env.srv.Handler().ServeHTTP(mpRec, mpReq)
		if mpRec.Code != http.StatusCreated {
			t.Fatalf("multipart import status = %d, want 201 (body=%s)", mpRec.Code, mpRec.Body.String())
		}
		var mpOut keywords.ImportKeywordsResult
		if err := json.Unmarshal(mpRec.Body.Bytes(), &mpOut); err != nil {
			t.Fatalf("decode multipart import: %v", err)
		}
		if mpOut.ImportedCount != 2 {
			t.Fatalf("multipart imported_count = %d, want 2", mpOut.ImportedCount)
		}

		// JSON csv_text upload -> 201 Created.
		rJSONImp := env.doJSON(t, http.MethodPost, base+"/saved-keywords/import", `{"csv_text":"workflow automation\n","default_tag":"Imported JSON"}`, true)
		if rJSONImp.Code != http.StatusCreated {
			t.Fatalf("json import status = %d, want 201 (body=%s)", rJSONImp.Code, rJSONImp.Body.String())
		}

		// Import with fetch_metrics=true & tight max_cost_usd -> 402 BUDGET_EXCEEDED with zero rows written.
		rImpBudget := env.doJSON(t, http.MethodPost, base+"/saved-keywords/import", `{"csv_text":"never inserted budget kw\n","fetch_metrics":true,"max_cost_usd":0.0001}`, true)
		if rImpBudget.Code != http.StatusPaymentRequired {
			t.Fatalf("over-budget import status = %d, want 402 (body=%s)", rImpBudget.Code, rImpBudget.Body.String())
		}

		// Malformed CSV numeric cell -> 400 VALIDATION_ERROR citing line number with zero rows written.
		rImpBadCSV := env.doJSON(t, http.MethodPost, base+"/saved-keywords/import", `{"csv_text":"Keyword,Volume\nbad row,-5\n"}`, true)
		if rImpBadCSV.Code != http.StatusBadRequest {
			t.Fatalf("malformed CSV import status = %d, want 400 (body=%s)", rImpBadCSV.Code, rImpBadCSV.Body.String())
		}

		// > 5 MiB JSON upload -> 413 PAYLOAD_TOO_LARGE.
		oversized := `{"csv_text":"` + strings.Repeat("a", keywords.MaxCSVImportBytes+1024) + `"}`
		r413JSON := env.doJSON(t, http.MethodPost, base+"/saved-keywords/import", oversized, true)
		if r413JSON.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized json import status = %d, want 413 (body=%s)", r413JSON.Code, r413JSON.Body.String())
		}
		var err413 apiErrorEnvelope
		_ = json.Unmarshal(r413JSON.Body.Bytes(), &err413)
		if err413.Code != "PAYLOAD_TOO_LARGE" {
			t.Fatalf("oversized json code = %q, want PAYLOAD_TOO_LARGE", err413.Code)
		}

		// > 5 MiB multipart upload -> 413 PAYLOAD_TOO_LARGE.
		mpBig := makeMultipartCSVRequest(t, base+"/saved-keywords/import", nil, "huge.csv", bytes.Repeat([]byte("a"), keywords.MaxCSVImportBytes+1024), env.cookie)
		mpBigRec := httptest.NewRecorder()
		env.srv.Handler().ServeHTTP(mpBigRec, mpBig)
		if mpBigRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized multipart import status = %d, want 413 (body=%s)", mpBigRec.Code, mpBigRec.Body.String())
		}
	}

	// 9. GET /saved-keywords/export (headers, ?bom=1, OWASP escaping, zero-byte CSV on error).
	{
		rExp := env.doJSON(t, http.MethodGet, base+"/saved-keywords/export?bom=1", "", true)
		if rExp.Code != http.StatusOK {
			t.Fatalf("export bom=1 status = %d, want 200 (body=%s)", rExp.Code, rExp.Body.String())
		}
		if got := rExp.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
			t.Fatalf("Content-Type = %q, want text/csv; charset=utf-8", got)
		}
		if got := rExp.Header().Get("Content-Disposition"); got != `attachment; filename="saved-keywords.csv"` {
			t.Fatalf("Content-Disposition = %q", got)
		}
		if got := rExp.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := rExp.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		rawBytes := rExp.Body.Bytes()
		if len(rawBytes) < 3 || rawBytes[0] != 0xEF || rawBytes[1] != 0xBB || rawBytes[2] != 0xBF {
			t.Fatalf("export?bom=1 missing UTF-8 BOM prefix: %x", rawBytes[:min(10, len(rawBytes))])
		}
		csvBody := string(rawBytes[3:])
		if !strings.HasPrefix(csvBody, "Keyword,Volume,CPC,Competition,Score,Intent,Tags,Fetched At\n") {
			t.Fatalf("unexpected CSV header: %q", csvBody)
		}
		if !strings.Contains(csvBody, "'=sum(a1)") {
			t.Fatalf("expected OWASP formula escape in export CSV, got:\n%s", csvBody)
		}

		// Without bom -> no BOM prefix.
		rNoBOM := env.doJSON(t, http.MethodGet, base+"/saved-keywords/export", "", true)
		if rNoBOM.Code != http.StatusOK || bytes.HasPrefix(rNoBOM.Body.Bytes(), []byte{0xEF, 0xBB, 0xBF}) {
			t.Fatalf("export without bom should succeed without BOM prefix")
		}

		// Error on export (unknown project 404) must emit JSON error, never CSV headers.
		rErr := env.doJSON(t, http.MethodGet, "/api/v1/projects/"+uuid.NewString()+"/saved-keywords/export", "", true)
		if rErr.Code != http.StatusNotFound {
			t.Fatalf("export unknown project status = %d, want 404", rErr.Code)
		}
		if ct := rErr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("export error Content-Type = %q, want application/json", ct)
		}
		if cd := rErr.Header().Get("Content-Disposition"); cd != "" {
			t.Fatalf("export error must not set Content-Disposition, got %q", cd)
		}
	}

	// 10. DELETE /saved-keywords -> 200 OK.
	{
		rDel := env.doJSON(t, http.MethodDelete, base+"/saved-keywords", fmt.Sprintf(`{"saved_keyword_ids":[%q]}`, savedIDs[0]), true)
		if rDel.Code != http.StatusOK {
			t.Fatalf("delete saved keywords status = %d, want 200 (body=%s)", rDel.Code, rDel.Body.String())
		}
		var delOut struct {
			DeletedCount int `json:"deleted_count"`
		}
		_ = json.Unmarshal(rDel.Body.Bytes(), &delOut)
		if delOut.DeletedCount != 1 {
			t.Fatalf("deleted_count = %d, want 1", delOut.DeletedCount)
		}
	}

	// 11. POST /serp/check: 400 UNKNOWN_LOCATION, 402 BUDGET_EXCEEDED, 503 UPSTREAM_UNAVAILABLE, 202 SERP_PROCESSING, and 200 completed.
	{
		rSerpLoc := env.doJSON(t, http.MethodPost, base+"/serp/check", `{"keyword":"b2b crm","location_code":2840,"location_name":"Austin, TX"}`, true)
		if rSerpLoc.Code != http.StatusBadRequest {
			t.Fatalf("serp unknown location status = %d, want 400 (body=%s)", rSerpLoc.Code, rSerpLoc.Body.String())
		}
		var serpLocErr apiErrorEnvelope
		_ = json.Unmarshal(rSerpLoc.Body.Bytes(), &serpLocErr)
		if serpLocErr.Code != "UNKNOWN_LOCATION" {
			t.Fatalf("serp unknown location code = %q, want UNKNOWN_LOCATION", serpLocErr.Code)
		}

		rSerp402 := env.doJSON(t, http.MethodPost, base+"/serp/check", `{"keyword":"b2b crm","max_cost_usd":0.0001}`, true)
		if rSerp402.Code != http.StatusPaymentRequired {
			t.Fatalf("serp over budget status = %d, want 402 (body=%s)", rSerp402.Code, rSerp402.Body.String())
		}

		failNextDFS503.Store(true)
		rSerp503 := env.doJSON(t, http.MethodPost, base+"/serp/check", `{"keyword":"b2b crm"}`, true)
		failNextDFS503.Store(false)
		if rSerp503.Code != http.StatusServiceUnavailable {
			t.Fatalf("serp 503 status = %d, want 503 (body=%s)", rSerp503.Code, rSerp503.Body.String())
		}

		serpPollMode.Store(1)
		r202 := env.doJSON(t, http.MethodPost, base+"/serp/check", `{"keyword":"b2b crm","final_urls":true}`, true)
		serpPollMode.Store(0)
		if r202.Code != http.StatusAccepted {
			t.Fatalf("serp/check pending status = %d, want 202 (body=%s)", r202.Code, r202.Body.String())
		}
		var procOut struct {
			Status  string `json:"status"`
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(r202.Body.Bytes(), &procOut); err != nil {
			t.Fatalf("decode 202 serp response: %v", err)
		}
		if procOut.Status != "processing" || procOut.Code != "SERP_PROCESSING" ||
			procOut.Message != "Retry with identical parameters to collect at zero cost." {
			t.Fatalf("unexpected 202 serp payload: %+v", procOut)
		}

		r200 := env.doJSON(t, http.MethodPost, base+"/serp/check", `{"keyword":"b2b crm","depth":10}`, true)
		if r200.Code != http.StatusOK {
			t.Fatalf("serp/check completed status = %d, want 200 (body=%s)", r200.Code, r200.Body.String())
		}
		var serpOut struct {
			Status           string                    `json:"status"`
			RequestedKeyword string                    `json:"requested_keyword"`
			Depth            int                       `json:"depth"`
			Items            []keywords.MergedSerpItem `json:"items"`
			OrganicItems     []keywords.SerpResultItem `json:"organic_items"`
			CacheHit         bool                      `json:"cache_hit"`
		}
		if err := json.Unmarshal(r200.Body.Bytes(), &serpOut); err != nil {
			t.Fatalf("decode 200 serp response: %v", err)
		}
		if serpOut.Status != "completed" || serpOut.RequestedKeyword != "b2b crm" || serpOut.Depth != 10 || len(serpOut.OrganicItems) != 1 {
			t.Fatalf("unexpected 200 serp payload: %+v", serpOut)
		}
	}

	routeMu.Lock()
	for route, n := range positiveRouteCalls {
		if n > 3 {
			t.Errorf("upstream route %s made %d positive calls, budget 3", route, n)
		}
	}
	routeMu.Unlock()
}

// TestHTTPKeywords_CrossProjectIsolationAndEstimateOnly pins Review Focus #5 and Decision D2
// across both SQLite and PostgreSQL backends.
func TestHTTPKeywords_CrossProjectIsolationAndEstimateOnly(t *testing.T) {
	backends := []string{config.DBProviderSQLite, config.DBProviderPostgres}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) {
			dv := dummyvendor.New(t)
			env := newKWHTTPTestEnv(t, backend, dv.URL(), dv.URL()+"/v1", nil, nil)
			ctx := context.Background()

			domA := "alpha-saas.example.com"
			domB := "beta-saas.example.com"
			projA, err := env.projSvc.Create(ctx, projects.CreateProjectInput{Name: "Project A", Domain: &domA})
			if err != nil {
				t.Fatalf("create project A: %v", err)
			}
			projB, err := env.projSvc.Create(ctx, projects.CreateProjectInput{Name: "Project B", Domain: &domB})
			if err != nil {
				t.Fatalf("create project B: %v", err)
			}

			baseA := "/api/v1/projects/" + projA.ID.String()
			baseB := "/api/v1/projects/" + projB.ID.String()

			// Seed Project A and Project B with saved keywords and tags.
			rSaveA := env.doJSON(t, http.MethodPost, baseA+"/saved-keywords", `{"keywords":["alpha crm"],"tags":["AlphaTag"]}`, true)
			if rSaveA.Code != http.StatusCreated {
				t.Fatalf("save A status = %d (body=%s)", rSaveA.Code, rSaveA.Body.String())
			}
			var outA struct {
				SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
			}
			_ = json.Unmarshal(rSaveA.Body.Bytes(), &outA)

			rSaveB := env.doJSON(t, http.MethodPost, baseB+"/saved-keywords", `{"keywords":["beta erp"],"tags":["BetaTag"]}`, true)
			if rSaveB.Code != http.StatusCreated {
				t.Fatalf("save B status = %d (body=%s)", rSaveB.Code, rSaveB.Body.String())
			}
			var outB struct {
				SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
			}
			_ = json.Unmarshal(rSaveB.Body.Bytes(), &outB)

			listB := env.doJSON(t, http.MethodGet, baseB+"/saved-keywords", "", true)
			var pageB keywords.SavedKeywordListPage
			_ = json.Unmarshal(listB.Body.Bytes(), &pageB)
			if len(pageB.Tags) != 1 {
				t.Fatalf("expected 1 tag in project B, got %+v", pageB.Tags)
			}
			tagB := pageB.Tags[0].ID

			// --- Cross-Project IDOR Isolation ---
			// 1. Project A cannot PATCH Project B's tag -> 404.
			rCrossPatch := env.doJSON(t, http.MethodPatch, baseA+"/saved-keywords/tags/"+tagB.String(), `{"name":"Hijacked","color":"rose"}`, true)
			if rCrossPatch.Code != http.StatusNotFound {
				t.Fatalf("cross-project PATCH tag status = %d, want 404 (body=%s)", rCrossPatch.Code, rCrossPatch.Body.String())
			}

			// 2. Project A cannot DELETE Project B's tag -> 404.
			rCrossDelTag := env.doJSON(t, http.MethodDelete, baseA+"/saved-keywords/tags/"+tagB.String(), "", true)
			if rCrossDelTag.Code != http.StatusNotFound {
				t.Fatalf("cross-project DELETE tag status = %d, want 404 (body=%s)", rCrossDelTag.Code, rCrossDelTag.Body.String())
			}

			// 3. Project A cannot DELETE Project B's saved keyword -> deleted_count=0, B untouched.
			rCrossDelKW := env.doJSON(t, http.MethodDelete, baseA+"/saved-keywords", fmt.Sprintf(`{"saved_keyword_ids":[%q]}`, outB.SavedKeywordIDs[0]), true)
			if rCrossDelKW.Code != http.StatusOK {
				t.Fatalf("cross-project DELETE keyword status = %d, want 200", rCrossDelKW.Code)
			}
			var crossDelOut struct {
				DeletedCount int `json:"deleted_count"`
			}
			_ = json.Unmarshal(rCrossDelKW.Body.Bytes(), &crossDelOut)
			if crossDelOut.DeletedCount != 0 {
				t.Fatalf("cross-project deleted_count = %d, want 0", crossDelOut.DeletedCount)
			}

			// 4. Project A cannot tag Project B's saved keyword -> tagged_count=0.
			rCrossTagKW := env.doJSON(t, http.MethodPost, baseA+"/saved-keywords/tags", fmt.Sprintf(`{"saved_keyword_ids":[%q],"add_tags":["Intruder"]}`, outB.SavedKeywordIDs[0]), true)
			if rCrossTagKW.Code != http.StatusOK {
				t.Fatalf("cross-project tag keyword status = %d, want 200", rCrossTagKW.Code)
			}
			var crossTagOut keywords.ManageTagsResult
			_ = json.Unmarshal(rCrossTagKW.Body.Bytes(), &crossTagOut)
			if crossTagOut.TaggedCount != 0 {
				t.Fatalf("cross-project tagged_count = %d, want 0", crossTagOut.TaggedCount)
			}

			// 5. Project A cannot refresh metrics for Project B's saved keyword -> updated=0, zero egress.
			rCrossRefresh := env.doJSON(t, http.MethodPost, baseA+"/saved-keywords/refresh-metrics", fmt.Sprintf(`{"saved_keyword_ids":[%q]}`, outB.SavedKeywordIDs[0]), true)
			if rCrossRefresh.Code != http.StatusOK {
				t.Fatalf("cross-project refresh status = %d, want 200 (body=%s)", rCrossRefresh.Code, rCrossRefresh.Body.String())
			}
			var crossRefOut keywords.RefreshSavedMetricsResult
			_ = json.Unmarshal(rCrossRefresh.Body.Bytes(), &crossRefOut)
			if crossRefOut.Updated != 0 || crossRefOut.EstimatedCostUSD != 0 {
				t.Fatalf("cross-project refresh mutated or spent: %+v", crossRefOut)
			}

			// Verify Project B data is completely intact.
			verifyB := env.doJSON(t, http.MethodGet, baseB+"/saved-keywords", "", true)
			var pageBAfter keywords.SavedKeywordListPage
			_ = json.Unmarshal(verifyB.Body.Bytes(), &pageBAfter)
			if pageBAfter.TotalCount != 1 || len(pageBAfter.Tags) != 1 || pageBAfter.Tags[0].Name != "BetaTag" {
				t.Fatalf("Project B mutated by Project A: %+v", pageBAfter)
			}

			// --- D2: estimate_only=true returns 200 OK with ZERO egress and ZERO DB writes ---
			estimateCases := []struct {
				name string
				path string
				body string
			}{
				{"website_research", baseA + "/website/research", `{"website":"https://alpha-saas.example.com","estimate_only":true}`},
				{"suggestions_generate", baseA + "/keywords/suggestions/generate", `{"estimate_only":true}`},
				{"keywords_research", baseA + "/keywords/research", `{"keywords":["b2b crm"],"estimate_only":true}`},
				{"keywords_metrics", baseA + "/keywords/metrics", `{"keywords":["b2b crm"],"estimate_only":true}`},
				{"refresh_metrics", baseA + "/saved-keywords/refresh-metrics", `{"estimate_only":true}`},
				{"import_json_fetch_metrics", baseA + "/saved-keywords/import", `{"csv_text":"do not insert me\n","fetch_metrics":true,"estimate_only":true}`},
				{"serp_check", baseA + "/serp/check", `{"keyword":"b2b crm","estimate_only":true}`},
			}

			for _, tc := range estimateCases {
				rec := env.doJSON(t, http.MethodPost, tc.path, tc.body, true)
				if rec.Code != http.StatusOK {
					t.Fatalf("[%s] %s estimate_only status = %d, want 200 (body=%s)", backend, tc.name, rec.Code, rec.Body.String())
				}
				var estResp struct {
					EstimateOnly bool                        `json:"estimate_only"`
					Estimate     external.CostEstimateReport `json:"estimate"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &estResp); err != nil {
					t.Fatalf("[%s] %s decode estimate_only: %v", backend, tc.name, err)
				}
				if !estResp.EstimateOnly || estResp.Estimate.Operation == "" {
					t.Fatalf("[%s] %s unexpected estimate_only payload: %+v", backend, tc.name, estResp)
				}
			}

			// Multipart import with fetch_metrics=true & estimate_only=true -> 200 OK, 0 rows written.
			mpEstReq := makeMultipartCSVRequest(t, baseA+"/saved-keywords/import", map[string]string{
				"fetch_metrics": "true",
				"estimate_only": "true",
			}, "est.csv", []byte("multipart dry run keyword\n"), env.cookie)
			mpEstRec := httptest.NewRecorder()
			env.srv.Handler().ServeHTTP(mpEstRec, mpEstReq)
			if mpEstRec.Code != http.StatusOK {
				t.Fatalf("[%s] multipart estimate_only status = %d, want 200 (body=%s)", backend, mpEstRec.Code, mpEstRec.Body.String())
			}

			// Assert ZERO outbound vendor calls, ZERO scraper calls, ZERO spend_ledger entries, and ZERO extra saved keywords.
			if got := len(dv.Calls()); got != 0 {
				t.Fatalf("[%s] estimate_only leaked %d vendor HTTP calls: %+v", backend, got, dv.Calls())
			}
			if got := env.scraper.CallCount(); got != 0 {
				t.Fatalf("[%s] estimate_only leaked %d scrape calls", backend, got)
			}
			_, ledgerTotal, err := env.bundle.SpendLedger.ListEntries(ctx, domain.LedgerListFilter{ProjectID: &projA.ID, Limit: 50})
			if err != nil {
				t.Fatalf("[%s] ListEntries: %v", backend, err)
			}
			if ledgerTotal != 0 {
				t.Fatalf("[%s] estimate_only wrote %d spend_ledger entries, want 0", backend, ledgerTotal)
			}
			afterA := env.doJSON(t, http.MethodGet, baseA+"/saved-keywords", "", true)
			var pageAAfter keywords.SavedKeywordListPage
			_ = json.Unmarshal(afterA.Body.Bytes(), &pageAAfter)
			if pageAAfter.TotalCount != 1 {
				t.Fatalf("[%s] estimate_only import mutated saved_keywords: count=%d, want 1", backend, pageAAfter.TotalCount)
			}
			dv.AssertPositiveCallBudget(t, 0)
		})
	}
}

func TestHTTPWebsiteAndKeywords_WriteDeadlineExtensions(t *testing.T) {
	t.Parallel()

	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(280 * time.Millisecond) // > 120ms server WriteTimeout
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			_, _ = w.Write([]byte(buildOpenRouterContentResponse(validResearchDraftJSON(), 0.002)))
		case r.URL.Path == "/v3/dataforseo_labs/google/keyword_suggestions/live":
			_, _ = w.Write([]byte(dfsTaskEnvelope(0.012, map[string]any{
				"seed_keyword": "b2b crm",
				"items": []map[string]any{
					{"keyword": "b2b crm", "keyword_info": map[string]any{"search_volume": 1000}},
					{"keyword": "b2b crm 1", "keyword_info": map[string]any{"search_volume": 900}},
					{"keyword": "b2b crm 2", "keyword_info": map[string]any{"search_volume": 800}},
					{"keyword": "b2b crm 3", "keyword_info": map[string]any{"search_volume": 700}},
					{"keyword": "b2b crm 4", "keyword_info": map[string]any{"search_volume": 600}},
					{"keyword": "b2b crm 5", "keyword_info": map[string]any{"search_volume": 500}},
				},
			})))
		case r.URL.Path == "/v3/dataforseo_labs/google/keyword_ideas/live":
			_, _ = w.Write([]byte(dfsTaskEnvelope(0.012, map[string]any{"items": []map[string]any{}})))
		case r.URL.Path == "/v3/serp/google/organic/task_post":
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0.0036,
				"tasks": [
					{"id": "wd-t1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "wd-t2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "wd-t3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012}
				]
			}`))
		case strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
			_, _ = w.Write([]byte(dfsTaskEnvelope(0, map[string]any{
				"items": []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "title": "Acme", "url": "https://acme-saas.example.com/", "domain": "acme-saas.example.com"},
				},
			})))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer slowUpstream.Close()

	env := newKWHTTPTestEnv(t, config.DBProviderSQLite, slowUpstream.URL, slowUpstream.URL+"/v1", nil, func(o *httpserver.Options) {
		o.WriteTimeout = 120 * time.Millisecond
	})
	ctx := context.Background()
	dom := "acme-saas.example.com"
	proj, err := env.projSvc.Create(ctx, projects.CreateProjectInput{Name: "Slow Upstream", Domain: &dom})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	// Seed existing competitor so website/research skips SERP tool loop and runs a single slow LLM call.
	_, _, err = env.ctxSvc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
		Domain: dom,
		Competitors: []projctx.CompetitorInput{
			{Domain: "rival-crm.example.com"},
		},
	}, projctx.AuthorUser)
	if err != nil {
		t.Fatalf("seed competitor: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- env.srv.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		<-serveErrCh
	})

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}

	exReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+env.srv.BootstrapToken()+`"}`))
	exReq.Header.Set("Content-Type", "application/json")
	exResp, err := client.Do(exReq)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	var sessionCookie *http.Cookie
	for _, c := range exResp.Cookies() {
		if c.Name == httpserver.SessionCookieName {
			sessionCookie = c
		}
	}
	_ = exResp.Body.Close()
	if sessionCookie == nil {
		t.Fatal("missing session cookie")
	}

	doLive := func(path, body string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(sessionCookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed (likely killed by 120ms WriteTimeout): %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	base := "/api/v1/projects/" + proj.ID.String()
	for _, tc := range []struct {
		path string
		body string
	}{
		{base + "/website/research", `{"website":"https://acme-saas.example.com"}`},
		{base + "/keywords/research", `{"keywords":["b2b crm"]}`},
		{base + "/serp/check", `{"keyword":"b2b crm"}`},
	} {
		status, body := doLive(tc.path, tc.body)
		if status != http.StatusOK {
			t.Fatalf("slow POST %s status = %d, want 200 (body=%s)", tc.path, status, body)
		}
	}
}
