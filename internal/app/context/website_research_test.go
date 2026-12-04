package projctx_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type staticSettingsProvider struct {
	settings external.RuntimeSettings
}

func (p staticSettingsProvider) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return p.settings, nil
}

type staticLoopbackResolver struct {
	hosts map[string]struct{}
}

func (r staticLoopbackResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	if _, ok := r.hosts[strings.ToLower(strings.TrimSpace(host))]; ok {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	return nil, fmt.Errorf("unknown test host %q", host)
}

type websiteTestBackend struct {
	contextTestBackend
	spendStore domain.SpendLedgerStore
}

func forEachWebsiteBackend(t *testing.T, fn func(t *testing.T, name string, b websiteTestBackend)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := openTestSQLite(t)
		store := sqlite.NewContextStore(db)
		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		ctxSvc := projctx.NewService(store, projSvc)
		spendStore := sqlite.NewSpendLedgerStore(db)

		b := websiteTestBackend{
			contextTestBackend: contextTestBackend{
				name:    "sqlite",
				store:   store,
				projSvc: projSvc,
				ctxSvc:  ctxSvc,
				createProject: func(t *testing.T, name string) projects.Project {
					t.Helper()
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()

					proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: name})
					if err != nil {
						t.Fatalf("create test project failed: %v", err)
					}
					t.Cleanup(func() {
						cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cleanCancel()
						_, _ = db.WriteDB().ExecContext(cleanCtx, `DELETE FROM projects WHERE id = ?`, proj.ID.String())
					})
					return proj
				},
			},
			spendStore: spendStore,
		}
		fn(t, "sqlite", b)
	})

	t.Run("postgres", func(t *testing.T) {
		pool := openTestPool(t)
		store := postgres.NewContextStore(pool)
		projSvc := projects.NewService(postgres.NewProjectRepository(pool))
		ctxSvc := projctx.NewService(store, projSvc)
		spendStore := postgres.NewSpendLedgerStore(pool)

		b := websiteTestBackend{
			contextTestBackend: contextTestBackend{
				name:    "postgres",
				store:   store,
				projSvc: projSvc,
				ctxSvc:  ctxSvc,
				createProject: func(t *testing.T, name string) projects.Project {
					t.Helper()
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()

					proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: name})
					if err != nil {
						t.Fatalf("create test project failed: %v", err)
					}
					t.Cleanup(func() {
						cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cleanCancel()
						_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, proj.ID)
						_, _ = pool.Exec(cleanCtx, `DELETE FROM public.spend_ledger WHERE project_id = $1`, proj.ID)
					})
					return proj
				},
			},
			spendStore: spendStore,
		}
		fn(t, "postgres", b)
	})
}

type scrapeCallRecord struct {
	Target string
	Opts   scrape.OnboardingOptions
}

type recordingScraper struct {
	mu      sync.Mutex
	calls   []scrapeCallRecord
	handler func(ctx context.Context, rawTarget string, opts scrape.OnboardingOptions) (scrape.SiteReadResult, error)
}

func (r *recordingScraper) ScrapeOnboarding(ctx context.Context, rawTarget string, opts scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, scrapeCallRecord{Target: rawTarget, Opts: opts})
	h := r.handler
	r.mu.Unlock()
	if h != nil {
		return h(ctx, rawTarget, opts)
	}
	return scrape.SiteReadResult{Pages: []scrape.ScrapedPage{}}, nil
}

func (r *recordingScraper) Calls() []scrapeCallRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]scrapeCallRecord(nil), r.calls...)
}

type fakeLLM struct {
	mu      sync.Mutex
	calls   []external.LLMRequest
	handler func(ctx context.Context, callIndex int, req external.LLMRequest) (external.LLMResponse, error)
}

func (f *fakeLLM) Complete(ctx context.Context, req external.LLMRequest) (external.LLMResponse, error) {
	f.mu.Lock()
	idx := len(f.calls)
	f.calls = append(f.calls, req)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, idx, req)
	}
	return external.LLMResponse{}, fmt.Errorf("unexpected LLM call #%d", idx)
}

func (f *fakeLLM) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeSERPClient struct {
	mu      sync.Mutex
	calls   []external.PaidCallRequest
	handler func(ctx context.Context, callIndex int, req external.PaidCallRequest, decodeFn func(external.DataForSEOTask) error) (external.PaidCallResponse, error)
}

func (f *fakeSERPClient) DoPaid(ctx context.Context, req external.PaidCallRequest, decodeFn func(external.DataForSEOTask) error) (external.PaidCallResponse, error) {
	f.mu.Lock()
	idx := len(f.calls)
	f.calls = append(f.calls, req)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, idx, req, decodeFn)
	}
	return external.PaidCallResponse{}, fmt.Errorf("unexpected SERP call #%d", idx)
}

func (f *fakeSERPClient) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeTrackingSeeder struct {
	mu            sync.Mutex
	prepareCalls  int
	lastProject   projects.Project
	lastTopics    []projctx.SuggestedTopicDraft
	prepareResult bool
	prepareErr    error
	baselineCalls int
	lastBaseline  uuid.UUID
}

func (f *fakeTrackingSeeder) PrepareAndWriteSeededTracker(_ context.Context, project projects.Project, topics []projctx.SuggestedTopicDraft) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepareCalls++
	f.lastProject = project
	f.lastTopics = append([]projctx.SuggestedTopicDraft(nil), topics...)
	return f.prepareResult, f.prepareErr
}

func (f *fakeTrackingSeeder) StartSeededBaselineRun(_ context.Context, projectID uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.baselineCalls++
	f.lastBaseline = projectID
}

type recordingBudgetGuard struct {
	inner     *external.BudgetGuard
	mu        sync.Mutex
	calls     []budgetCheckCall
	returnErr error
}

type budgetCheckCall struct {
	Operation    string
	EstimatedUSD float64
	Opts         external.CallOptions
}

func (g *recordingBudgetGuard) CheckBudget(ctx context.Context, operation string, totalEstimatedUSD float64) error {
	g.mu.Lock()
	g.calls = append(g.calls, budgetCheckCall{
		Operation:    operation,
		EstimatedUSD: totalEstimatedUSD,
		Opts:         external.CallOptionsFromContext(ctx),
	})
	forcedErr := g.returnErr
	g.mu.Unlock()
	if forcedErr != nil {
		return forcedErr
	}
	return g.inner.CheckBudget(ctx, operation, totalEstimatedUSD)
}

func (g *recordingBudgetGuard) Calls() []budgetCheckCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]budgetCheckCall(nil), g.calls...)
}

func samplePrompts(prefix string) []string {
	return []string{
		prefix + " best tools for mid-market teams",
		prefix + " enterprise comparison guide",
		prefix + " pricing and ROI benchmarks",
		prefix + " security and SOC2 requirements",
		prefix + " implementation timeline checklist",
	}
}

func countProjectLedgerRows(t *testing.T, ctx context.Context, store domain.SpendLedgerStore, projectID uuid.UUID) int {
	t.Helper()
	_, total, err := store.ListEntries(ctx, domain.LedgerListFilter{
		ProjectID: &projectID,
		Limit:     100,
	})
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	return total
}

func TestWebsiteService_ShortCircuitAndEstimateOnly(t *testing.T) {
	forEachWebsiteBackend(t, func(t *testing.T, _ string, b websiteTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				OpenRouterAPIKey:   "test-openrouter-token-active",
				OpenRouterModel:    "openai/gpt-5.6-luna",
				DataForSEOLogin:    "api-user@example.com",
				DataForSEOPassword: "test-dfs-password",
				SingleCallUSDLimit: 2.0,
				DailyUSDLimit:      10.0,
			},
		}
		realGuard := external.NewBudgetGuard(b.spendStore, settings, external.WithBudgetClock(clk.Now))

		// 1. Short-circuit on fully populated project (0 outbound calls) + EstimateOnly == 0 USD.
		populated := b.createProject(t, "Populated SaaS "+uuid.NewString()[:8])
		populated, err := b.projSvc.Update(ctx, populated.ID, projects.ProjectUpdate{
			BrandName:          projects.OptionalStringValue("Acme Cloud"),
			Domain:             projects.OptionalStringValue("acme.com"),
			AIResearchKeywords: projects.OptionalStringValue("revenue intelligence\npipeline analytics"),
		})
		if err != nil {
			t.Fatalf("seed populated project failed: %v", err)
		}
		_, err = b.ctxSvc.Update(ctx, populated.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionBusinessOverview), Content: ptr("Saved B2B SaaS overview.")},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "rival.io", Name: ptr("Rival")}}},
		}, projctx.AuthorUser)
		if err != nil {
			t.Fatalf("seed populated context failed: %v", err)
		}

		scraper := &recordingScraper{}
		llm := &fakeLLM{}
		serp := &fakeSERPClient{}
		guard := &recordingBudgetGuard{inner: realGuard}

		svc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:    b.projSvc,
			Store:       b.store,
			Scraper:     scraper,
			LLM:         llm,
			DataForSEO:  serp,
			BudgetGuard: guard,
			Clock:       clk.Now,
			Sleep:       clk.Sleep,
		})

		got, err := svc.Research(ctx, populated.ID, "https://acme.com", projctx.ResearchWebsiteOptions{})
		if err != nil {
			t.Fatalf("short-circuit Research failed: %v", err)
		}
		if got.Name != "Acme Cloud" || got.Domain != "acme.com" || got.Overview != "Saved B2B SaaS overview." {
			t.Fatalf("short-circuit result = %+v, want saved values", got)
		}
		if !got.PreserveCompetitors || len(got.Competitors) != 0 || len(got.SuggestedTopics) != 0 || len(got.SuggestedKeywords) != 0 {
			t.Fatalf("short-circuit slices/flags = %+v, want PreserveCompetitors=true and empty drafts", got)
		}
		if len(scraper.Calls()) != 0 || llm.CallCount() != 0 || serp.CallCount() != 0 {
			t.Fatalf("short-circuit made outbound calls: scrape=%d llm=%d serp=%d", len(scraper.Calls()), llm.CallCount(), serp.CallCount())
		}

		// Short-circuit with EstimateOnly == true must call CheckBudget(..., 0) and return EstimatedUSD == 0.
		_, err = svc.Research(ctx, populated.ID, "https://acme.com", projctx.ResearchWebsiteOptions{EstimateOnly: true})
		var estErr *external.EstimateOnlyError
		if !errors.As(err, &estErr) {
			t.Fatalf("short-circuit EstimateOnly err = %v, want *external.EstimateOnlyError", err)
		}
		if estErr.Estimate.EstimatedUSD != 0 {
			t.Fatalf("short-circuit EstimateOnly EstimatedUSD = %v, want 0", estErr.Estimate.EstimatedUSD)
		}
		if gotCalls := guard.Calls(); len(gotCalls) != 1 || gotCalls[0].EstimatedUSD != 0 || gotCalls[0].Opts.ProjectID == nil || *gotCalls[0].Opts.ProjectID != populated.ID {
			t.Fatalf("short-circuit CheckBudget calls = %+v, want 1 call with 0 USD and project attribution", gotCalls)
		}
		if countProjectLedgerRows(t, ctx, b.spendStore, populated.ID) != 0 {
			t.Fatalf("short-circuit EstimateOnly wrote ledger rows")
		}

		// 2. Cold project EstimateOnly == true: positive upper-bound USD, 0 outbound calls, 0 ledger rows.
		cold := b.createProject(t, "Cold SaaS "+uuid.NewString()[:8])
		_, err = svc.Research(ctx, cold.ID, "https://coldsaas.com", projctx.ResearchWebsiteOptions{EstimateOnly: true})
		var coldEst *external.EstimateOnlyError
		if !errors.As(err, &coldEst) {
			t.Fatalf("cold EstimateOnly err = %v, want *external.EstimateOnlyError", err)
		}
		if coldEst.Estimate.EstimatedUSD <= 0 {
			t.Fatalf("cold EstimateOnly EstimatedUSD = %v, want > 0", coldEst.Estimate.EstimatedUSD)
		}
		if len(scraper.Calls()) != 0 || llm.CallCount() != 0 || serp.CallCount() != 0 {
			t.Fatalf("cold EstimateOnly made outbound calls: scrape=%d llm=%d serp=%d", len(scraper.Calls()), llm.CallCount(), serp.CallCount())
		}
		if countProjectLedgerRows(t, ctx, b.spendStore, cold.ID) != 0 {
			t.Fatalf("cold EstimateOnly wrote spend_ledger rows")
		}

		// 3. MaxCostUSD budget refusal before any scraping or external calls.
		tinyCap := 0.0001
		_, err = svc.Research(ctx, cold.ID, "https://coldsaas.com", projctx.ResearchWebsiteOptions{MaxCostUSD: &tinyCap})
		if !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("MaxCostUSD err = %v, want domain.ErrBudgetExceeded", err)
		}
		if len(scraper.Calls()) != 0 || llm.CallCount() != 0 || serp.CallCount() != 0 {
			t.Fatalf("budget exceeded made outbound calls")
		}

		// 4. LLM == nil fails with domain.ErrExternalNotConfigured (0 scrape calls).
		svcNoLLM := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:    b.projSvc,
			Store:       b.store,
			Scraper:     scraper,
			LLM:         nil,
			DataForSEO:  serp,
			BudgetGuard: realGuard,
			Clock:       clk.Now,
			Sleep:       clk.Sleep,
		})
		if _, err := svcNoLLM.Research(ctx, cold.ID, "https://coldsaas.com", projctx.ResearchWebsiteOptions{}); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("LLM==nil err = %v, want domain.ErrExternalNotConfigured", err)
		}
		if len(scraper.Calls()) != 0 {
			t.Fatalf("LLM==nil scraped target site before failing")
		}

		// 5. Real LLMClient with blank API key fails with domain.ErrExternalNotConfigured (0 scrape calls).
		unconfiguredSettings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				OpenRouterAPIKey:   "",
				SingleCallUSDLimit: 2.0,
				DailyUSDLimit:      10.0,
			},
		}
		unconfiguredGuard := external.NewBudgetGuard(b.spendStore, unconfiguredSettings, external.WithBudgetClock(clk.Now))
		unconfiguredLLM := external.NewLLMClient(
			unconfiguredSettings,
			unconfiguredGuard,
			external.WithLLMNetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithLLMClock(clk.Now),
		)
		svcUnconf := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:    b.projSvc,
			Store:       b.store,
			Scraper:     scraper,
			LLM:         unconfiguredLLM,
			DataForSEO:  serp,
			BudgetGuard: unconfiguredGuard,
			Clock:       clk.Now,
			Sleep:       clk.Sleep,
		})
		if _, err := svcUnconf.Research(ctx, cold.ID, "https://coldsaas.com", projctx.ResearchWebsiteOptions{}); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("unconfigured LLMClient err = %v, want domain.ErrExternalNotConfigured", err)
		}
		if len(scraper.Calls()) != 0 {
			t.Fatalf("unconfigured LLMClient scraped target site before failing")
		}

		// 6. Unreadable target website (len(Pages) == 0) fails with domain.ErrValidation containing WebsiteUnreadableMessage.
		emptyScraper := &recordingScraper{
			handler: func(_ context.Context, _ string, _ scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
				return scrape.SiteReadResult{Pages: []scrape.ScrapedPage{}, Blocked: true}, nil
			},
		}
		svcUnreadable := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:    b.projSvc,
			Store:       b.store,
			Scraper:     emptyScraper,
			LLM:         llm,
			DataForSEO:  serp,
			BudgetGuard: realGuard,
			Clock:       clk.Now,
			Sleep:       clk.Sleep,
		})
		_, err = svcUnreadable.Research(ctx, cold.ID, "https://unreadable-saas.com", projctx.ResearchWebsiteOptions{})
		if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), projctx.WebsiteUnreadableMessage) {
			t.Fatalf("unreadable site err = %v, want ErrValidation containing %q", err, projctx.WebsiteUnreadableMessage)
		}
		if llm.CallCount() != 0 || serp.CallCount() != 0 {
			t.Fatalf("unreadable site invoked LLM/SERP: llm=%d serp=%d", llm.CallCount(), serp.CallCount())
		}

		// 7. Invalid domain rejected upfront; unknown project fails with ErrNotFound.
		if _, err := svc.Research(ctx, cold.ID, "http://127.0.0.1:8080", projctx.ResearchWebsiteOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("IP website err = %v, want domain.ErrValidation", err)
		}
		if _, err := svc.Research(ctx, uuid.New(), "https://coldsaas.com", projctx.ResearchWebsiteOptions{}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing project err = %v, want domain.ErrNotFound", err)
		}
	})
}

func TestWebsiteService_ToolLoopCapsRetriesAndSERPOutage(t *testing.T) {
	// 1. Full loopback 7-step tool loop with real DataForSEOClient, LLMClient, BudgetGuard, and Scraper.
	t.Run("full_loopback_tool_loop_caps_and_retries", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		db := openTestSQLite(t)
		store := sqlite.NewContextStore(db)
		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		spendStore := sqlite.NewSpendLedgerStore(db)

		proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Acme Workspace"})
		if err != nil {
			t.Fatalf("create project failed: %v", err)
		}

		// Loopback website fixture serving target + 6 candidate competitor hosts.
		siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := strings.Split(r.Host, ":")[0]
			if r.URL.Path == "/sitemap.xml" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/", "":
				fmt.Fprintf(w, `<html><head><title>%s Home</title></head><body><h1>%s B2B SaaS Platform</h1><p>Enterprise revenue workflow software.</p><a href="/pricing">Pricing</a><a href="/features">Features</a></body></html>`, host, host)
			case "/pricing":
				fmt.Fprintf(w, `<html><head><title>%s Pricing</title></head><body><h1>Plans</h1><p>Transparent B2B SaaS tiers.</p></body></html>`, host)
			default:
				fmt.Fprintf(w, `<html><head><title>%s Features</title></head><body><h1>Capabilities</h1><p>Automated analytics and reporting.</p></body></html>`, host)
			}
		}))
		defer siteSrv.Close()

		parsedSiteURL, err := url.Parse(siteSrv.URL)
		if err != nil {
			t.Fatalf("parse site server url: %v", err)
		}
		sitePort := parsedSiteURL.Port()

		resolver := staticLoopbackResolver{
			hosts: map[string]struct{}{
				"acme.com":   {},
				"rival1.com": {},
				"rival2.com": {},
				"rival3.com": {},
				"rival4.com": {},
				"rival5.com": {},
				"rival6.com": {},
			},
		}
		realScraper := scrape.New(netguard.NewTestClientAllowLoopback(netguard.WithResolver(resolver)), nil)
		recScraper := &recordingScraper{
			handler: func(ctx context.Context, rawTarget string, opts scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
				return realScraper.ScrapeOnboarding(ctx, rawTarget, opts)
			},
		}

		// Loopback DataForSEO server via dummyvendor:
		// First query sees 3 transient failures (HTTP 503, 40101 charged task, HTTP 503) then 200 OK.
		// Second query returns 200 OK with mixed organic + paid items.
		dfsSrv := dummyvendor.New(t)
		dfsPath := "/v3/serp/google/organic/live/advanced"

		enqueueDFSCassette := func(name string, status int, body string) {
			dfsSrv.Enqueue(dummyvendor.Cassette{
				Vendor:     "dataforseo",
				Name:       name,
				Provenance: "synthetic-loopback-g2",
				Request: dummyvendor.RequestSpec{
					Method:     http.MethodPost,
					Path:       dfsPath,
					JSONFields: []string{"0.keyword", "0.location_code", "0.language_code", "0.depth"},
				},
				Response: dummyvendor.ResponseSpec{
					Status:   status,
					Headers:  map[string]string{"Content-Type": "application/json"},
					BodyText: ptr(body),
				},
			})
		}

		// Query A attempts: 503 -> 40101 (charged $0.001) -> 503 -> 200 OK; Query B: 200 OK.
		// Because the 2 queries execute concurrently, script 3 transient errors + 2 successes.
		enqueueDFSCassette("serp-503-1", http.StatusServiceUnavailable, `{"status_code":50300,"status_message":"Service Unavailable"}`)
		enqueueDFSCassette("serp-40101-charged", http.StatusOK, `{"status_code":20000,"status_message":"Ok.","cost":0.001,"tasks":[{"id":"t-40101","status_code":40101,"status_message":"Transient upstream flake","cost":0.001}]}`)
		enqueueDFSCassette("serp-503-2", http.StatusServiceUnavailable, `{"status_code":50300,"status_message":"Backend busy"}`)
		serpOK1 := fmt.Sprintf(`{"status_code":20000,"status_message":"Ok.","cost":0.002,"tasks":[{"id":"t-ok-1","status_code":20000,"status_message":"Ok.","cost":0.002,"result":[{"items":[{"type":"paid","title":"Ad","url":"https://ad.example.com","description":"Ignore paid"},{"type":"organic","title":"Rival One","url":"http://rival1.com:%s/","description":"B2B workflow rival"},{"type":"organic","title":"Rival Two","url":"http://rival2.com:%s/","description":"Enterprise SaaS rival"}]}]}]}`, sitePort, sitePort)
		serpOK2 := fmt.Sprintf(`{"status_code":20000,"status_message":"Ok.","cost":0.002,"tasks":[{"id":"t-ok-2","status_code":20000,"status_message":"Ok.","cost":0.002,"result":[{"items":[{"type":"people_also_ask","title":"FAQ","url":"https://faq.example.com","description":"Ignore PAA"},{"type":"organic","title":"Rival Three","url":"http://rival3.com:%s/","description":"Another rival"}]}]}]}`, sitePort)
		enqueueDFSCassette("serp-ok-1", http.StatusOK, serpOK1)
		enqueueDFSCassette("serp-ok-2", http.StatusOK, serpOK2)

		// Track sleep durations passed to WebsiteService.
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		var (
			sleepMu        sync.Mutex
			sleepDurations []time.Duration
		)
		trackedSleep := func(ctx context.Context, d time.Duration) error {
			sleepMu.Lock()
			sleepDurations = append(sleepDurations, d)
			sleepMu.Unlock()
			return clk.Sleep(ctx, d)
		}

		// Loopback OpenRouter LLM server driving the 6-turn tool loop.
		var (
			llmMu             sync.Mutex
			llmTurn           int
			sawSearchExhaust  bool
			sawReadExhaust    bool
			sawOrganicOnly    bool
			sawRequestedModel string
		)
		llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var reqBody struct {
				Model          string                `json:"model"`
				MaxTokens      int                   `json:"max_tokens"`
				Reasoning      map[string]any        `json:"reasoning"`
				Messages       []external.LLMMessage `json:"messages"`
				Tools          []any                 `json:"tools"`
				ResponseFormat map[string]any        `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Errorf("decode LLM request failed: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if reqBody.MaxTokens != 6000 {
				t.Errorf("LLM max_tokens = %d, want 6000", reqBody.MaxTokens)
			}
			if reqBody.Reasoning["effort"] != "low" {
				t.Errorf("LLM reasoning.effort = %v, want low", reqBody.Reasoning["effort"])
			}

			llmMu.Lock()
			turn := llmTurn
			llmTurn++
			sawRequestedModel = reqBody.Model
			llmMu.Unlock()

			// Inspect previous tool outputs when present.
			for _, msg := range reqBody.Messages {
				if msg.Role != "tool" {
					continue
				}
				if strings.Contains(msg.Content, "The search budget is exhausted. Use the existing results.") {
					llmMu.Lock()
					sawSearchExhaust = true
					llmMu.Unlock()
				}
				if strings.Contains(msg.Content, "The website research budget is exhausted.") {
					llmMu.Lock()
					sawReadExhaust = true
					llmMu.Unlock()
				}
				if strings.Contains(msg.Content, "Rival One") && !strings.Contains(msg.Content, "Ignore paid") && !strings.Contains(msg.Content, "Ignore PAA") {
					llmMu.Lock()
					sawOrganicOnly = true
					llmMu.Unlock()
				}
			}

			w.Header().Set("Content-Type", "application/json")
			writeToolTurn := func(callID, name, args string) {
				resp := map[string]any{
					"id":    fmt.Sprintf("chatcmpl-%d", turn),
					"model": reqBody.Model,
					"choices": []map[string]any{{
						"index": 0,
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{{
								"id":   callID,
								"type": "function",
								"function": map[string]any{
									"name":      name,
									"arguments": args,
								},
							}},
						},
						"finish_reason": "tool_calls",
					}},
					"usage": map[string]any{"prompt_tokens": 200, "completion_tokens": 50, "total_tokens": 250, "cost": 0.002},
				}
				_ = json.NewEncoder(w).Encode(resp)
			}

			switch turn {
			case 0:
				writeToolTurn("call-search-1", "search_competitors", `{"queries":["b2b revenue workflow platform","enterprise pipeline analytics alternatives"]}`)
			case 1:
				// Second search_competitors in the same attempt -> must be rejected with search budget exhausted.
				writeToolTurn("call-search-2", "search_competitors", `{"queries":["extra query"]}`)
			case 2:
				// First read_business_sites batch: includes malformed string "Acme Corp" + 3 valid domains.
				args := fmt.Sprintf(`{"domains":["Acme Corp","http://rival1.com:%s","http://rival2.com:%s","http://rival3.com:%s"]}`, sitePort, sitePort, sitePort)
				writeToolTurn("call-read-1", "read_business_sites", args)
			case 3:
				// Second batch brings cumulative count to 5.
				args := fmt.Sprintf(`{"domains":["http://rival4.com:%s","http://rival5.com:%s"]}`, sitePort, sitePort)
				writeToolTurn("call-read-2", "read_business_sites", args)
			case 4:
				// Third batch exceeds 5 domains -> must return website research budget exhausted.
				args := fmt.Sprintf(`{"domains":["http://rival6.com:%s"]}`, sitePort)
				writeToolTurn("call-read-3", "read_business_sites", args)
			default:
				finalPayload := map[string]any{
					"name":     "Acme Cloud",
					"overview": "Acme Cloud provides enterprise B2B revenue workflow automation.",
					"competitors": []map[string]any{
						{
							"name":      "Rival One",
							"domain":    "rival1.com",
							"notes":     "Direct workflow competitor.",
							"sourceUrl": fmt.Sprintf("http://rival1.com:%s/", sitePort),
						},
						{
							"name":      "Unverified Hallucination",
							"domain":    "ghost-rival.com",
							"notes":     "Never visited.",
							"sourceUrl": "https://ghost-rival.com/",
						},
					},
					"suggestedTopics": []map[string]any{
						{"name": "revenue workflow", "prompts": samplePrompts("revenue workflow")},
						{"name": "pipeline analytics", "prompts": samplePrompts("pipeline analytics")},
					},
					"suggestedKeywords": []string{"revenue workflow", "pipeline analytics", "b2b saas automation"},
				}
				contentBytes, _ := json.Marshal(finalPayload)
				resp := map[string]any{
					"id":    fmt.Sprintf("chatcmpl-%d", turn),
					"model": reqBody.Model,
					"choices": []map[string]any{{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": string(contentBytes),
						},
						"finish_reason": "stop",
					}},
					"usage": map[string]any{"prompt_tokens": 500, "completion_tokens": 300, "total_tokens": 800, "cost": 0.005},
				}
				_ = json.NewEncoder(w).Encode(resp)
			}
		}))
		defer llmSrv.Close()

		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				DataForSEOLogin:    "api-user@example.com",
				DataForSEOPassword: "test-dfs-password",
				DataForSEOBaseURL:  dfsSrv.URL(),
				OpenRouterAPIKey:   "test-openrouter-token-loop",
				OpenRouterBaseURL:  llmSrv.URL,
				OpenRouterModel:    "openai/gpt-5.6-luna",
				SingleCallUSDLimit: 2.0,
				DailyUSDLimit:      10.0,
			},
		}
		guard := external.NewBudgetGuard(spendStore, settings, external.WithBudgetClock(clk.Now))
		dfsClient := external.NewDataForSEOClient(
			settings,
			guard,
			nil,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithDataForSEOClock(clk.Now, clk.Sleep),
		)
		llmClient := external.NewLLMClient(
			settings,
			guard,
			external.WithLLMNetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithLLMClock(clk.Now),
		)

		svc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:    projSvc,
			Store:       store,
			Scraper:     recScraper,
			LLM:         llmClient,
			DataForSEO:  dfsClient,
			BudgetGuard: guard,
			Clock:       clk.Now,
			Sleep:       trackedSleep,
		})

		got, err := svc.Research(ctx, proj.ID, fmt.Sprintf("http://acme.com:%s", sitePort), projctx.ResearchWebsiteOptions{})
		if err != nil {
			t.Fatalf("full loopback Research failed: %v", err)
		}

		// Verify target scrape options (MaxPages: 3, AllowJSRenderFallback: true) and candidate scrape options (MaxPages: 2, AllowJSRenderFallback: true).
		scrapeCalls := recScraper.Calls()
		if len(scrapeCalls) != 6 { // 1 target + 5 candidate domains (rival6 was blocked by overflow)
			t.Fatalf("scrape calls = %d, want 6 (1 target + 5 candidates): %+v", len(scrapeCalls), scrapeCalls)
		}
		if scrapeCalls[0].Opts.MaxPages != 3 || !scrapeCalls[0].Opts.AllowJSRenderFallback {
			t.Fatalf("target scrape opts = %+v, want MaxPages=3 AllowJSRenderFallback=true", scrapeCalls[0].Opts)
		}
		for i := 1; i < len(scrapeCalls); i++ {
			if scrapeCalls[i].Opts.MaxPages != 2 || !scrapeCalls[i].Opts.AllowJSRenderFallback {
				t.Fatalf("candidate scrape[%d] opts = %+v, want MaxPages=2 AllowJSRenderFallback=true", i, scrapeCalls[i].Opts)
			}
		}

		// Verify SERP retries, backoff schedule, budget messages, organic-only filtering, and verified competitors.
		if !sawSearchExhaust {
			t.Fatalf("expected second search_competitors call to return search budget exhausted error")
		}
		if !sawReadExhaust {
			t.Fatalf("expected 6th candidate domain to trigger website research budget exhausted error")
		}
		if !sawOrganicOnly {
			t.Fatalf("expected SERP tool results to filter to organic items only")
		}
		if sawRequestedModel != "openai/gpt-5.6-luna" {
			t.Fatalf("model = %q, want openai/gpt-5.6-luna", sawRequestedModel)
		}

		sleepMu.Lock()
		gotSleeps := append([]time.Duration(nil), sleepDurations...)
		sleepMu.Unlock()
		if len(gotSleeps) < 1 {
			t.Fatalf("expected transient SERP retry sleeps, got %v", gotSleeps)
		}
		for _, d := range gotSleeps {
			if d != 1*time.Second && d != 2*time.Second && d != 4*time.Second {
				t.Fatalf("unexpected retry backoff duration %v (all sleeps: %v)", d, gotSleeps)
			}
		}

		// Positive call budget on DataForSEO server (1 charged 40101 + 2 OK = 3 2xx calls).
		dfsSrv.AssertPositiveCallBudget(t, 3)

		// Verify ChargedTaskError from 40101 was settled in spend_ledger.
		entries, _, err := spendStore.ListEntries(ctx, domain.LedgerListFilter{ProjectID: &proj.ID, Provider: "dataforseo", Limit: 50})
		if err != nil {
			t.Fatalf("ListEntries failed: %v", err)
		}
		sawSettled40101 := false
		for _, e := range entries {
			if e.UpstreamStatusCode != nil && *e.UpstreamStatusCode == 40101 && e.ActualUSD != nil && *e.ActualUSD > 0 {
				sawSettled40101 = true
			}
		}
		if !sawSettled40101 {
			t.Fatalf("expected settled spend_ledger row for charged 40101 task, got %+v", entries)
		}

		if got.Name != "Acme Cloud" || got.Domain != "acme.com" {
			t.Fatalf("unexpected name/domain: %+v", got)
		}
		if len(got.Competitors) != 1 || got.Competitors[0].Domain != "rival1.com" {
			t.Fatalf("competitors = %+v, want only verified rival1.com", got.Competitors)
		}
	})

	// 2. Backoff schedule exact sequence (1s, 2s, 4s) on transient errors and NEVER retrying timeouts.
	t.Run("exact_backoff_and_no_timeout_retry", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		db := openTestSQLite(t)
		store := sqlite.NewContextStore(db)
		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Retry Test"})
		if err != nil {
			t.Fatalf("create project failed: %v", err)
		}

		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		var sleeps []time.Duration
		recSleep := func(ctx context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return clk.Sleep(ctx, d)
		}

		scraper := &recordingScraper{
			handler: func(_ context.Context, target string, _ scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
				return scrape.SiteReadResult{
					RootURL: target,
					Pages:   []scrape.ScrapedPage{{URL: "https://retry-test.com/", Text: "B2B SaaS"}},
				}, nil
			},
		}

		// Case A: Single query fails all 4 attempts (1 initial + 3 retries with 1s, 2s, 4s) -> outage!
		serpAllFail := &fakeSERPClient{
			handler: func(_ context.Context, _ int, _ external.PaidCallRequest, _ func(external.DataForSEOTask) error) (external.PaidCallResponse, error) {
				return external.PaidCallResponse{}, &external.ChargedTaskError{
					Endpoint:           "/v3/serp/google/organic/live/advanced",
					UpstreamStatusCode: 40101,
					Sentinel:           domain.ErrExternalUnavailable,
					CostUSD:            0.001,
				}
			},
		}
		var sawOutageToolMsg bool
		llmOutage := &fakeLLM{
			handler: func(_ context.Context, idx int, req external.LLMRequest) (external.LLMResponse, error) {
				if idx == 0 {
					return external.LLMResponse{
						ToolCalls: []external.LLMToolCall{{
							ID:   "s1",
							Type: "function",
							Function: external.LLMFunctionCall{
								Name:      "search_competitors",
								Arguments: `{"queries":["b2b workflow software"]}`,
							},
						}},
					}, nil
				}
				for _, m := range req.Messages {
					if m.Role == "tool" && strings.Contains(m.Content, "Live search is unavailable. Skip competitor research and return no competitors.") {
						sawOutageToolMsg = true
					}
				}
				return external.LLMResponse{
					Content: `{"name":"RetryCo","overview":"B2B workflow software.","competitors":[{"name":"Fake","domain":"fake.com","notes":"should be stripped","sourceUrl":"https://fake.com/"}],"suggestedTopics":[{"name":"workflow automation","prompts":["p1","p2","p3","p4","p5"]}],"suggestedKeywords":["workflow automation"]}`,
				}, nil
			},
		}

		svc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:   projSvc,
			Store:      store,
			Scraper:    scraper,
			LLM:        llmOutage,
			DataForSEO: serpAllFail,
			Clock:      clk.Now,
			Sleep:      recSleep,
		})

		got, err := svc.Research(ctx, proj.ID, "https://retry-test.com", projctx.ResearchWebsiteOptions{})
		if err != nil {
			t.Fatalf("SERP outage Research failed: %v", err)
		}
		if serpAllFail.CallCount() != 4 {
			t.Fatalf("SERP call count = %d, want 4 (1 initial + 3 retries)", serpAllFail.CallCount())
		}
		wantSleeps := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
		if len(sleeps) != len(wantSleeps) || sleeps[0] != wantSleeps[0] || sleeps[1] != wantSleeps[1] || sleeps[2] != wantSleeps[2] {
			t.Fatalf("retry sleeps = %v, want %v", sleeps, wantSleeps)
		}
		if !sawOutageToolMsg {
			t.Fatalf("expected live search unavailable tool error message")
		}
		if len(got.Competitors) != 0 {
			t.Fatalf("SERP outage competitors = %+v, want empty", got.Competitors)
		}
		if got.Overview != "B2B workflow software." || len(got.SuggestedTopics) != 1 || len(got.SuggestedKeywords) != 1 {
			t.Fatalf("SERP outage lost drafted overview/topics/keywords: %+v", got)
		}

		// Case B: Upstream SERP timeout is NEVER retried (0 sleeps, 1 call, graceful searchOutage).
		sleeps = nil
		serpTimeout := &fakeSERPClient{
			handler: func(_ context.Context, _ int, _ external.PaidCallRequest, _ func(external.DataForSEOTask) error) (external.PaidCallResponse, error) {
				return external.PaidCallResponse{}, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, context.DeadlineExceeded)
			},
		}
		llmTimeout := &fakeLLM{
			handler: func(_ context.Context, idx int, _ external.LLMRequest) (external.LLMResponse, error) {
				if idx == 0 {
					return external.LLMResponse{
						ToolCalls: []external.LLMToolCall{{
							ID:   "s-timeout",
							Type: "function",
							Function: external.LLMFunctionCall{
								Name:      "search_competitors",
								Arguments: `{"queries":["b2b timeout test"]}`,
							},
						}},
					}, nil
				}
				return external.LLMResponse{
					Content: `{"name":"RetryCo","overview":"Preserved overview.","competitors":[],"suggestedTopics":[{"name":"analytics","prompts":["a1","a2","a3","a4","a5"]}],"suggestedKeywords":["analytics"]}`,
				}, nil
			},
		}
		svcTimeout := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:   projSvc,
			Store:      store,
			Scraper:    scraper,
			LLM:        llmTimeout,
			DataForSEO: serpTimeout,
			Clock:      clk.Now,
			Sleep:      recSleep,
		})
		gotTimeout, err := svcTimeout.Research(ctx, proj.ID, "https://retry-test.com", projctx.ResearchWebsiteOptions{})
		if err != nil {
			t.Fatalf("SERP timeout outage Research failed: %v", err)
		}
		if serpTimeout.CallCount() != 1 || len(sleeps) != 0 {
			t.Fatalf("SERP timeout was retried: calls=%d sleeps=%v, want calls=1 sleeps=0", serpTimeout.CallCount(), sleeps)
		}
		if len(gotTimeout.Competitors) != 0 || gotTimeout.Overview != "Preserved overview." {
			t.Fatalf("SERP timeout result = %+v", gotTimeout)
		}

		// Case C: DataForSEO == nil triggers graceful searchOutage without failing research.
		llmNilDFS := &fakeLLM{
			handler: func(_ context.Context, idx int, req external.LLMRequest) (external.LLMResponse, error) {
				if idx == 0 {
					return external.LLMResponse{
						ToolCalls: []external.LLMToolCall{{
							ID:   "s-nil",
							Type: "function",
							Function: external.LLMFunctionCall{
								Name:      "search_competitors",
								Arguments: `{"queries":["b2b nil dfs"]}`,
							},
						}},
					}, nil
				}
				found := false
				for _, m := range req.Messages {
					if m.Role == "tool" && strings.Contains(m.Content, "Live search is unavailable. Skip competitor research and return no competitors.") {
						found = true
					}
				}
				if !found {
					t.Errorf("expected outage message when DataForSEO is nil")
				}
				return external.LLMResponse{
					Content: `{"name":"NilDFSCo","overview":"Draft without DataForSEO.","competitors":[],"suggestedTopics":[{"name":"crm","prompts":["c1","c2","c3","c4","c5"]}],"suggestedKeywords":["b2b crm"]}`,
				}, nil
			},
		}
		svcNilDFS := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:   projSvc,
			Store:      store,
			Scraper:    scraper,
			LLM:        llmNilDFS,
			DataForSEO: nil,
			Clock:      clk.Now,
			Sleep:      recSleep,
		})
		gotNilDFS, err := svcNilDFS.Research(ctx, proj.ID, "https://retry-test.com", projctx.ResearchWebsiteOptions{})
		if err != nil {
			t.Fatalf("nil DataForSEO Research failed: %v", err)
		}
		if len(gotNilDFS.Competitors) != 0 || gotNilDFS.Overview != "Draft without DataForSEO." {
			t.Fatalf("nil DataForSEO result = %+v", gotNilDFS)
		}
	})

	// 3. Malformed-JSON retries (OUTPUT_RETRIES = 2 -> 3 attempts total), incomplete search, and deadline timeout.
	t.Run("malformed_json_retries_incomplete_and_deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		db := openTestSQLite(t)
		store := sqlite.NewContextStore(db)
		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Retry JSON"})
		if err != nil {
			t.Fatalf("create project failed: %v", err)
		}

		scraper := &recordingScraper{
			handler: func(_ context.Context, target string, _ scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
				return scrape.SiteReadResult{
					RootURL: target,
					Pages:   []scrape.ScrapedPage{{URL: "https://json-test.com/", Text: "B2B SaaS"}},
				}, nil
			},
		}

		// Succeeds on 3rd attempt (after 2 malformed JSON outputs).
		llm3 := &fakeLLM{
			handler: func(_ context.Context, idx int, _ external.LLMRequest) (external.LLMResponse, error) {
				switch idx {
				case 0:
					return external.LLMResponse{Content: "not valid json"}, nil
				case 1:
					return external.LLMResponse{Content: `{"name":"Broken"`}, nil
				default:
					return external.LLMResponse{
						Content: `{"name":"JsonCo","overview":"Recovered on attempt 3.","suggestedTopics":[{"name":"security","prompts":["s1","s2","s3","s4","s5"]}],"suggestedKeywords":["cloud security"]}`,
					}, nil
				}
			},
		}
		svc3 := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects: projSvc,
			Store:    store,
			Scraper:  scraper,
			LLM:      llm3,
		})
		got3, err := svc3.Research(ctx, proj.ID, "https://json-test.com", projctx.ResearchWebsiteOptions{SkipCompetitors: true})
		if err != nil {
			t.Fatalf("attempt 3 recovery failed: %v", err)
		}
		if llm3.CallCount() != 3 || got3.Overview != "Recovered on attempt 3." {
			t.Fatalf("calls=%d got=%+v", llm3.CallCount(), got3)
		}

		// All 3 attempts malformed -> fails after exactly 3 attempts with ErrExternalUnavailable + clean UserMessage.
		llmAllBad := &fakeLLM{
			handler: func(_ context.Context, _ int, _ external.LLMRequest) (external.LLMResponse, error) {
				return external.LLMResponse{Content: "still not json"}, nil
			},
		}
		svcAllBad := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects: projSvc,
			Store:    store,
			Scraper:  scraper,
			LLM:      llmAllBad,
		})
		_, err = svcAllBad.Research(ctx, proj.ID, "https://json-test.com", projctx.ResearchWebsiteOptions{SkipCompetitors: true})
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("exhausted malformed JSON err = %v, want domain.ErrExternalUnavailable", err)
		}
		if gotMsg := domain.UserMessage(err); gotMsg != "Website research was incomplete. Please try again." {
			t.Fatalf("exhausted malformed JSON UserMessage = %q, want %q", gotMsg, "Website research was incomplete. Please try again.")
		}
		if llmAllBad.CallCount() != 3 {
			t.Fatalf("malformed retry count = %d, want 3", llmAllBad.CallCount())
		}

		// Non-outage SERP error (429 RATE_LIMITED) aborts immediately without a follow-up LLM turn and preserves sentinel.
		serpRateLimited := &fakeSERPClient{
			handler: func(_ context.Context, _ int, _ external.PaidCallRequest, _ func(external.DataForSEOTask) error) (external.PaidCallResponse, error) {
				return external.PaidCallResponse{}, fmt.Errorf("%w: HTTP 429 from dataforseo", domain.ErrExternalRateLimited)
			},
		}
		llmRateLimited := &fakeLLM{
			handler: func(_ context.Context, idx int, _ external.LLMRequest) (external.LLMResponse, error) {
				if idx == 0 {
					return external.LLMResponse{
						ToolCalls: []external.LLMToolCall{{
							ID:   "s-429",
							Type: "function",
							Function: external.LLMFunctionCall{
								Name:      "search_competitors",
								Arguments: `{"queries":["b2b rate limited query"]}`,
							},
						}},
					}, nil
				}
				return external.LLMResponse{}, fmt.Errorf("unexpected follow-up LLM turn #%d after 429 SERP error", idx)
			},
		}
		svcRateLimited := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:   projSvc,
			Store:      store,
			Scraper:    scraper,
			LLM:        llmRateLimited,
			DataForSEO: serpRateLimited,
		})
		_, err = svcRateLimited.Research(ctx, proj.ID, "https://json-test.com", projctx.ResearchWebsiteOptions{})
		if !errors.Is(err, domain.ErrExternalRateLimited) {
			t.Fatalf("rate-limited SERP err = %v, want domain.ErrExternalRateLimited", err)
		}
		if llmRateLimited.CallCount() != 1 {
			t.Fatalf("rate-limited SERP LLM call count = %d, want 1 (must abort without follow-up turn)", llmRateLimited.CallCount())
		}

		// Non-outage SERP error (ErrInvalidResponse when all queries fail) also aborts immediately preserving sentinel.
		serpInvalid := &fakeSERPClient{
			handler: func(_ context.Context, _ int, _ external.PaidCallRequest, _ func(external.DataForSEOTask) error) (external.PaidCallResponse, error) {
				return external.PaidCallResponse{}, fmt.Errorf("%w: malformed upstream envelope", domain.ErrInvalidResponse)
			},
		}
		llmInvalidSERP := &fakeLLM{
			handler: func(_ context.Context, idx int, _ external.LLMRequest) (external.LLMResponse, error) {
				if idx == 0 {
					return external.LLMResponse{
						ToolCalls: []external.LLMToolCall{{
							ID:   "s-invalid",
							Type: "function",
							Function: external.LLMFunctionCall{
								Name:      "search_competitors",
								Arguments: `{"queries":["b2b invalid response query"]}`,
							},
						}},
					}, nil
				}
				return external.LLMResponse{}, fmt.Errorf("unexpected follow-up LLM turn #%d after non-outage SERP error", idx)
			},
		}
		svcInvalidSERP := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:   projSvc,
			Store:      store,
			Scraper:    scraper,
			LLM:        llmInvalidSERP,
			DataForSEO: serpInvalid,
		})
		_, err = svcInvalidSERP.Research(ctx, proj.ID, "https://json-test.com", projctx.ResearchWebsiteOptions{})
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("invalid-response SERP err = %v, want domain.ErrInvalidResponse", err)
		}
		if llmInvalidSERP.CallCount() != 1 {
			t.Fatalf("invalid-response SERP LLM call count = %d, want 1", llmInvalidSERP.CallCount())
		}

		// Missing competitors but model never called search_competitors -> incomplete research error.
		llmSkippedSearch := &fakeLLM{
			handler: func(_ context.Context, _ int, _ external.LLMRequest) (external.LLMResponse, error) {
				return external.LLMResponse{
					Content: `{"name":"SkipCo","overview":"No search.","competitors":[],"suggestedTopics":[{"name":"crm","prompts":["p1","p2","p3","p4","p5"]}],"suggestedKeywords":["crm"]}`,
				}, nil
			},
		}
		svcSkipped := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:   projSvc,
			Store:      store,
			Scraper:    scraper,
			LLM:        llmSkippedSearch,
			DataForSEO: &fakeSERPClient{},
		})
		_, err = svcSkipped.Research(ctx, proj.ID, "https://json-test.com", projctx.ResearchWebsiteOptions{})
		if !errors.Is(err, domain.ErrExternalUnavailable) || !strings.Contains(err.Error(), "Website research was incomplete. Please try again.") {
			t.Fatalf("incomplete research err = %v, want Website research was incomplete", err)
		}

		// Shared deadline expiration -> "Website research took too long. Please try again."
		llmDeadline := &fakeLLM{
			handler: func(_ context.Context, _ int, _ external.LLMRequest) (external.LLMResponse, error) {
				return external.LLMResponse{}, context.DeadlineExceeded
			},
		}
		svcDeadline := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects: projSvc,
			Store:    store,
			Scraper:  scraper,
			LLM:      llmDeadline,
		})
		_, err = svcDeadline.Research(ctx, proj.ID, "https://json-test.com", projctx.ResearchWebsiteOptions{SkipCompetitors: true})
		if !errors.Is(err, domain.ErrExternalUnavailable) || !strings.Contains(err.Error(), "Website research took too long. Please try again.") {
			t.Fatalf("deadline err = %v, want Website research took too long", err)
		}
		if llmDeadline.CallCount() != 1 {
			t.Fatalf("deadline should abort immediately without retrying, got %d calls", llmDeadline.CallCount())
		}
	})
}

func TestWebsiteService_FaultTolerantVerificationAndSaveSemantics(t *testing.T) {
	// 1. Pure helper tests: KeepVerifiedCompetitors, DropRepeatedTopics, Parse/FormatAIResearchKeywords.
	t.Run("pure_verification_helpers", func(t *testing.T) {
		sources := map[string]struct{}{
			"https://www.rival.io/about": {},
			"https://other.io/pricing":   {},
			"https://acme.com/":          {},
		}
		verified := projctx.KeepVerifiedCompetitors([]projctx.VerifiedCompetitorDraft{
			{Name: "Valid Rival", Domain: "WWW.Rival.io", Notes: "Verified B2B competitor", SourceURL: "https://www.rival.io/about"},
			{Name: "Duplicate Rival", Domain: "rival.io", Notes: "Dup", SourceURL: "https://www.rival.io/about"},
			{Name: "Unvisited", Domain: "ghost.io", Notes: "Unvisited URL", SourceURL: "https://ghost.io/about"},
			{Name: "Host Mismatch", Domain: "mismatch.io", Notes: "Points to other.io", SourceURL: "https://other.io/pricing"},
			{Name: "Own Site", Domain: "acme.com", Notes: "Self", SourceURL: "https://acme.com/"},
			{Name: "Malformed Brand", Domain: "Acme Corp", Notes: "Not a domain", SourceURL: "https://www.rival.io/about"},
			{Name: "Malformed Domain", Domain: "not a domain", Notes: "Bad domain", SourceURL: "not a url"},
		}, sources, "acme.com")

		if len(verified) != 1 || verified[0].Domain != "rival.io" || verified[0].SourceURL != "https://www.rival.io/about" {
			t.Fatalf("KeepVerifiedCompetitors = %+v, want only rival.io", verified)
		}

		// DropRepeatedTopics: NFKC/whitespace duplicate name, internal duplicate prompt, cross-topic duplicate prompt.
		topics := projctx.DropRepeatedTopics([]projctx.SuggestedTopicDraft{
			{Name: "Cloud Security", Prompts: []string{"best cloud security", "soc2 tools", "iam compare", "siem pricing", "zero trust"}},
			{Name: "  \uFF23loud   security ", Prompts: []string{"u1", "u2", "u3", "u4", "u5"}},       // NFKC duplicate topic name
			{Name: "DevSecOps", Prompts: []string{"dup prompt", "DUP   PROMPT", "d3", "d4", "d5"}},    // internal duplicate prompt (must NOT poison "d3")
			{Name: "DevSecOps", Prompts: []string{"d3", "d6", "d7", "d8", "d9"}},                      // valid after dropped topic above!
			{Name: "Container Sec", Prompts: []string{"best cloud security", "c2", "c3", "c4", "c5"}}, // repeats topic 1 prompt
		})
		if len(topics) != 2 || topics[0].Name != "Cloud Security" || topics[1].Name != "DevSecOps" {
			t.Fatalf("DropRepeatedTopics = %+v, want [Cloud Security, DevSecOps]", topics)
		}

		// Parse/FormatAIResearchKeywords round-trip with CRLF, NUL, dedup, and 100-entry cap.
		raw := "  Alpha\x00 \r\nBeta\nalpha\n\n" + strings.Repeat("x", 101) + "\nGamma  "
		parsed := projctx.ParseAIResearchKeywords(&raw)
		if len(parsed) != 3 || parsed[0] != "Alpha" || parsed[1] != "Beta" || parsed[2] != "Gamma" {
			t.Fatalf("ParseAIResearchKeywords = %v, want [Alpha Beta Gamma]", parsed)
		}
		formatted := projctx.FormatAIResearchKeywords(parsed)
		if formatted == nil || *formatted != "Alpha\nBeta\nGamma" {
			t.Fatalf("FormatAIResearchKeywords = %v, want Alpha\\nBeta\\nGamma", formatted)
		}
	})

	// 2. Research post-filtering: SuggestedKeywords <=5 words & cap 15; PromptSavedTopics preserves saved[:3] verbatim.
	t.Run("research_keyword_filter_and_prompt_saved_topics", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		db := openTestSQLite(t)
		store := sqlite.NewContextStore(db)
		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Filter Project"})
		if err != nil {
			t.Fatalf("create project failed: %v", err)
		}

		scraper := &recordingScraper{
			handler: func(_ context.Context, target string, _ scrape.OnboardingOptions) (scrape.SiteReadResult, error) {
				return scrape.SiteReadResult{
					RootURL: target,
					Pages:   []scrape.ScrapedPage{{URL: "https://filter-saas.com/", Text: "B2B SaaS"}},
				}, nil
			},
		}

		// Cold run with 18 keywords including >5 word phrases and duplicates -> keeps <=15 valid <=5-word items.
		manyKeywords := []string{
			"one two three four five six", // 6 words -> dropped
			"valid one two three four",    // 5 words -> kept
		}
		for i := 1; i <= 18; i++ {
			manyKeywords = append(manyKeywords, fmt.Sprintf("kw %d", i))
		}
		payloadBytes, _ := json.Marshal(map[string]any{
			"name":     "FilterCo",
			"overview": "FilterCo builds B2B data pipelines.",
			"suggestedTopics": []map[string]any{
				{"name": "data pipelines", "prompts": samplePrompts("data pipelines")},
			},
			"suggestedKeywords": manyKeywords,
		})
		llm1 := &fakeLLM{
			handler: func(_ context.Context, _ int, _ external.LLMRequest) (external.LLMResponse, error) {
				return external.LLMResponse{Content: string(payloadBytes)}, nil
			},
		}
		svc1 := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects: projSvc,
			Store:    store,
			Scraper:  scraper,
			LLM:      llm1,
		})
		res1, err := svc1.Research(ctx, proj.ID, "https://filter-saas.com", projctx.ResearchWebsiteOptions{SkipCompetitors: true})
		if err != nil {
			t.Fatalf("keyword filter Research failed: %v", err)
		}
		if len(res1.SuggestedKeywords) != projctx.MaxSuggestedKeywords {
			t.Fatalf("SuggestedKeywords len = %d, want %d: %v", len(res1.SuggestedKeywords), projctx.MaxSuggestedKeywords, res1.SuggestedKeywords)
		}
		for _, kw := range res1.SuggestedKeywords {
			if len(strings.Fields(kw)) > 5 {
				t.Fatalf("keyword %q exceeded 5 words", kw)
			}
		}

		// PromptSavedTopics: true preserves savedTopics[:min(3, len)] verbatim even if LLM alters casing/names.
		_, err = projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			BrandName:          projects.OptionalStringValue("FilterCo"),
			Domain:             projects.OptionalStringValue("filter-saas.com"),
			AIResearchKeywords: projects.OptionalStringValue("Exact Topic One\nEXACT Topic Two\nTopic Three\nTopic Four"),
		})
		if err != nil {
			t.Fatalf("update project keywords failed: %v", err)
		}
		_, err = projctx.NewService(store, projSvc).Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionBusinessOverview), Content: ptr("Saved overview.")},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "rival.io"}}},
		}, projctx.AuthorUser)
		if err != nil {
			t.Fatalf("seed context failed: %v", err)
		}

		savedTopicsResp, _ := json.Marshal(map[string]any{
			"suggestedTopics": []map[string]any{
				{"name": "mutated topic 1", "prompts": samplePrompts("t1")},
				{"name": "mutated topic 2", "prompts": samplePrompts("t2")},
				{"name": "mutated topic 3", "prompts": samplePrompts("t3")},
			},
		})
		llm2 := &fakeLLM{
			handler: func(_ context.Context, _ int, _ external.LLMRequest) (external.LLMResponse, error) {
				return external.LLMResponse{Content: string(savedTopicsResp)}, nil
			},
		}
		svc2 := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects: projSvc,
			Store:    store,
			Scraper:  scraper,
			LLM:      llm2,
		})
		res2, err := svc2.Research(ctx, proj.ID, "https://filter-saas.com", projctx.ResearchWebsiteOptions{PromptSavedTopics: true})
		if err != nil {
			t.Fatalf("PromptSavedTopics Research failed: %v", err)
		}
		if len(res2.SuggestedTopics) != 3 ||
			res2.SuggestedTopics[0].Name != "Exact Topic One" ||
			res2.SuggestedTopics[1].Name != "EXACT Topic Two" ||
			res2.SuggestedTopics[2].Name != "Topic Three" {
			t.Fatalf("PromptSavedTopics names = %+v, want exact saved[:3] verbatim", res2.SuggestedTopics)
		}
	})

	// 3. Dual-backend Save semantics on both SQLite and PostgreSQL.
	forEachWebsiteBackend(t, func(t *testing.T, _ string, b websiteTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		seeder := &fakeTrackingSeeder{prepareResult: true}
		svc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:       b.projSvc,
			Store:          b.store,
			TrackingSeeder: seeder,
		})

		// Create project with an initial Step 1 brand_name that MUST be overwritten while preserving projects.name.
		proj := b.createProject(t, "Workspace Name Preserved")
		proj, err := b.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			BrandName: projects.OptionalStringValue("Initial Step 1 Brand"),
		})
		if err != nil {
			t.Fatalf("seed Step 1 brand_name failed: %v", err)
		}

		// A. Reject own domain in competitors atomically before writing anything.
		_, err = svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "Acme Cloud",
			Domain:    "https://www.acme.com",
			Overview:  "B2B cloud platform.",
			Competitors: []projctx.VerifiedCompetitorDraft{
				{Name: "Self", Domain: "acme.com", Notes: "Own site"},
			},
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{})
		if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "Your own website cannot be a competitor.") {
			t.Fatalf("own-domain competitor err = %v, want ErrValidation with exact message", err)
		}

		// B. First valid Save: overwrites brand_name, sets domain, inserts overview + 3 competitors + key pages + keywords, calls seeder (no baseline run when RunSeededTracking=false).
		save1, err := svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "Acme\x00 Cloud",
			Domain:    "https://www.acme.com",
			Overview:  "Enterprise\x00 B2B SaaS overview.",
			Competitors: []projctx.VerifiedCompetitorDraft{
				{Name: "Rival One", Domain: "rival1.com", Notes: "First rival"},
				{Name: "Rival Two", Domain: "https://www.rival2.com/about", Notes: "Second rival"},
				{Name: "Rival One Dup", Domain: "rival1.com", Notes: "Duplicate ignored"},
				{Name: "Rival Three", Domain: "rival3.io", Notes: "Third rival"},
			},
			SuggestedTopics: []projctx.SuggestedTopicDraft{
				{Name: "Revenue Ops", Prompts: samplePrompts("revops")},
				{Name: "Pipeline AI", Prompts: samplePrompts("pipeline")},
				{Name: "Forecasting", Prompts: samplePrompts("forecast")},
				{Name: "Territory Planning", Prompts: samplePrompts("territory")},
			},
			SuggestedKeywords: []string{"revenue ops", "b2b crm"},
			KeyPages: []projctx.KeyPageSetupInput{
				{URL: "https://www.acme.com/pricing#top", Role: "money", Topic: ptr("Pricing"), Notes: ptr("Primary funnel")},
				{URL: "https://acme.com/docs", Role: ""}, // defaults to "other"
			},
		}, projctx.AuthorMCP, projctx.SaveWebsiteSetupOptions{RunSeededTracking: false})
		if err != nil {
			t.Fatalf("first Save failed: %v", err)
		}

		if save1.Project.Name != "Workspace Name Preserved" {
			t.Fatalf("projects.name mutated = %q, want Workspace Name Preserved", save1.Project.Name)
		}
		if save1.Project.BrandName == nil || *save1.Project.BrandName != "Acme Cloud" {
			t.Fatalf("brand_name = %v, want Acme Cloud", save1.Project.BrandName)
		}
		if save1.Project.Domain == nil || *save1.Project.Domain != "acme.com" {
			t.Fatalf("domain = %v, want acme.com", save1.Project.Domain)
		}
		if save1.KeywordsIgnored {
			t.Fatalf("first Save KeywordsIgnored = true, want false")
		}
		if !save1.SeededTracking {
			t.Fatalf("first Save SeededTracking = false, want true")
		}
		if seeder.prepareCalls != 1 || len(seeder.lastTopics) != 3 {
			t.Fatalf("seeder prepareCalls=%d topics=%d, want 1 and 3", seeder.prepareCalls, len(seeder.lastTopics))
		}
		if seeder.baselineCalls != 0 {
			t.Fatalf("StartSeededBaselineRun called %d times when RunSeededTracking=false, want 0", seeder.baselineCalls)
		}

		gotKeywords := projctx.ParseAIResearchKeywords(save1.Project.AIResearchKeywords)
		wantKeywords := []string{"Revenue Ops", "Pipeline AI", "Forecasting", "Territory Planning", "b2b crm"}
		if len(gotKeywords) != len(wantKeywords) {
			t.Fatalf("saved ai_research_keywords = %v, want %v", gotKeywords, wantKeywords)
		}
		for i := range wantKeywords {
			if gotKeywords[i] != wantKeywords[i] {
				t.Fatalf("saved ai_research_keywords[%d] = %q, want %q", i, gotKeywords[i], wantKeywords[i])
			}
		}

		savedCtx, err := b.ctxSvc.GetContext(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GetContext failed: %v", err)
		}
		if len(savedCtx.Sections) != 1 || savedCtx.Sections[0].Content != "Enterprise B2B SaaS overview." {
			t.Fatalf("saved sections = %+v", savedCtx.Sections)
		}
		if len(savedCtx.Competitors) != 3 {
			t.Fatalf("saved competitors count = %d, want 3: %+v", len(savedCtx.Competitors), savedCtx.Competitors)
		}
		if len(savedCtx.KeyPages) != 2 {
			t.Fatalf("saved key_pages count = %d, want 2: %+v", len(savedCtx.KeyPages), savedCtx.KeyPages)
		}

		// C. Second Save on same project:
		// - "default" maps brand_name -> NULL while preserving projects.name
		// - domain COALESCE keeps existing "acme.com"
		// - business_overview ON CONFLICT DO NOTHING keeps existing overview
		// - existing competitors preserved (new competitor list ignored)
		// - existing key_page role/notes preserved on conflict while new key page is added
		// - existing ai_research_keywords preserved and KeywordsIgnored == true because new keyword differs
		// - RunSeededTracking == true invokes StartSeededBaselineRun
		save2, err := svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "default",
			Domain:    "other-domain.com",
			Overview:  "Attempted overwrite overview.",
			Competitors: []projctx.VerifiedCompetitorDraft{
				{Name: "New Rival", Domain: "newrival.com", Notes: "Must not replace existing"},
			},
			SuggestedTopics: []projctx.SuggestedTopicDraft{
				{Name: "Brand New Topic", Prompts: samplePrompts("new")},
			},
			SuggestedKeywords: []string{"brand new kw"},
			KeyPages: []projctx.KeyPageSetupInput{
				{URL: "https://acme.com/pricing", Role: "spoke", Notes: ptr("Must not overwrite money")},
				{URL: "https://acme.com/blog", Role: "hub"},
			},
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{RunSeededTracking: true})
		if err != nil {
			t.Fatalf("second Save failed: %v", err)
		}

		if save2.Project.Name != "Workspace Name Preserved" {
			t.Fatalf("second Save mutated projects.name = %q", save2.Project.Name)
		}
		if save2.Project.BrandName != nil {
			t.Fatalf("second Save name='default' got brand_name = %v, want nil", *save2.Project.BrandName)
		}
		if save2.Project.Domain == nil || *save2.Project.Domain != "acme.com" {
			t.Fatalf("second Save overwrote domain = %v, want acme.com", save2.Project.Domain)
		}
		if !save2.KeywordsIgnored {
			t.Fatalf("second Save KeywordsIgnored = false, want true")
		}
		if seeder.baselineCalls != 1 || seeder.lastBaseline != proj.ID {
			t.Fatalf("StartSeededBaselineRun calls=%d id=%v, want 1 and %v", seeder.baselineCalls, seeder.lastBaseline, proj.ID)
		}

		savedCtx2, err := b.ctxSvc.GetContext(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GetContext after second Save failed: %v", err)
		}
		if len(savedCtx2.Sections) != 1 || savedCtx2.Sections[0].Content != "Enterprise B2B SaaS overview." {
			t.Fatalf("second Save overwrote business_overview: %+v", savedCtx2.Sections)
		}
		if len(savedCtx2.Competitors) != 3 {
			t.Fatalf("second Save altered competitors: %+v", savedCtx2.Competitors)
		}
		if len(savedCtx2.KeyPages) != 3 {
			t.Fatalf("second Save key_pages count = %d, want 3: %+v", len(savedCtx2.KeyPages), savedCtx2.KeyPages)
		}
		for _, kp := range savedCtx2.KeyPages {
			if kp.URL == "https://acme.com/pricing" && kp.Role != "money" {
				t.Fatalf("second Save overwrote existing key_page role: %+v", kp)
			}
		}

		// D. Third Save with only already-existing keywords -> KeywordsIgnored == false.
		save3, err := svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID:         proj.ID,
			Name:              "Default",
			Domain:            "acme.com",
			Overview:          "Still ignored.",
			SuggestedKeywords: []string{"revenue ops", "b2b crm"},
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{})
		if err != nil {
			t.Fatalf("third Save failed: %v", err)
		}
		if save3.KeywordsIgnored {
			t.Fatalf("third Save with subset of existing keywords got KeywordsIgnored = true, want false")
		}

		// E. Boundary validation errors and missing project handling on Save.
		if _, err := svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "Acme",
			Domain:    "acme.com",
			Overview:  "Valid overview",
			KeyPages:  []projctx.KeyPageSetupInput{{URL: "ftp://acme.com/pricing", Role: "money"}},
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("non-http key page err = %v, want domain.ErrValidation", err)
		}
		if _, err := svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "Acme",
			Domain:    "acme.com",
			Overview:  "Valid overview",
			KeyPages:  []projctx.KeyPageSetupInput{{URL: "https://acme.com/pricing", Role: "invalid-role"}},
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("invalid key page role err = %v, want domain.ErrValidation", err)
		}
		if _, err := svc.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: uuid.New(),
			Name:      "Acme",
			Domain:    "acme.com",
			Overview:  "Valid overview",
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing project Save err = %v, want domain.ErrNotFound", err)
		}
	})
}
