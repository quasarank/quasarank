package domainintel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type staticSettingsProvider struct {
	settings external.RuntimeSettings
}

func (p staticSettingsProvider) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return p.settings, nil
}

type serviceTestHarness struct {
	svc        *Service
	kwSvc      *keywords.Service
	projSvc    *projects.Service
	srv        *dummyvendor.Server
	clk        *fakeclock.Clock
	ledger     domain.SpendLedgerStore
	cache      *filecache.Store
	cacheRoot  string
	guard      *external.BudgetGuard
	dfs        *external.DataForSEOClient
	locations  *keywords.LocationCatalog
	usProject  projects.Project
	isProject  projects.Project
	archProjID uuid.UUID
}

func newServiceTestHarness(t *testing.T) *serviceTestHarness {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	srv := dummyvendor.New(t)

	bundle, err := db.Open(ctx, config.Config{
		DBProvider: config.DBProviderSQLite,
		SQLitePath: testutil.NewTempSQLitePath(t),
	}, 4)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(bundle.Close)

	projSvc := projects.NewService(bundle.Projects)

	usDom := "example.com"
	usCountry := "US"
	usLoc := 2840
	usLang := "en"
	usProj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:            "Acme B2B SaaS US",
		Domain:          &usDom,
		DefaultCountry:  &usCountry,
		LocationCode:    &usLoc,
		DefaultLanguage: &usLang,
	})
	if err != nil {
		t.Fatalf("create US project: %v", err)
	}

	isDom := "nordic.example.org"
	isCountry := "IS"
	isLoc := 2352
	isLang := "is"
	isProj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:            "Nordic B2B SaaS IS",
		Domain:          &isDom,
		DefaultCountry:  &isCountry,
		LocationCode:    &isLoc,
		DefaultLanguage: &isLang,
	})
	if err != nil {
		t.Fatalf("create Iceland project: %v", err)
	}

	archDom := "archived.example.net"
	archProj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:            "Archived B2B SaaS",
		Domain:          &archDom,
		DefaultCountry:  &usCountry,
		LocationCode:    &usLoc,
		DefaultLanguage: &usLang,
	})
	if err != nil {
		t.Fatalf("create archived project: %v", err)
	}
	if _, err := projSvc.Archive(ctx, archProj.ID); err != nil {
		t.Fatalf("archive project: %v", err)
	}

	cacheRoot := t.TempDir()
	cache := filecache.New(cacheRoot, filecache.WithClock(clk.Now))

	sp := staticSettingsProvider{
		settings: external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "test-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.00,
			DailyUSDLimit:      10.00,
		},
	}

	guard := external.NewBudgetGuard(bundle.SpendLedger, sp, external.WithBudgetClock(clk.Now))
	dfs := external.NewDataForSEOClient(
		sp,
		guard,
		cache,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
		)),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	)
	locations := keywords.NewLocationCatalog(dfs, cache)

	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{
		Level: slog.LevelError,
	}))

	kwSvc := keywords.NewService(keywords.ServiceOptions{
		Repo:        bundle.KeywordsRepo,
		Projects:    projSvc,
		Cache:       cache,
		DataForSEO:  dfs,
		BudgetGuard: guard,
		Locations:   locations,
		Clock:       clk.Now,
		Sleep:       clk.Sleep,
		Logger:      logger,
	})

	svc := NewService(ServiceOptions{
		DFS:         dfs,
		BudgetGuard: guard,
		Cache:       cache,
		Projects:    projSvc,
		Keywords:    kwSvc,
		Locations:   locations,
		Logger:      logger,
		Now:         clk.Now,
	})

	return &serviceTestHarness{
		svc:        svc,
		kwSvc:      kwSvc,
		projSvc:    projSvc,
		srv:        srv,
		clk:        clk,
		ledger:     bundle.SpendLedger,
		cache:      cache,
		cacheRoot:  cacheRoot,
		guard:      guard,
		dfs:        dfs,
		locations:  locations,
		usProject:  usProj,
		isProject:  isProj,
		archProjID: archProj.ID,
	}
}

func (h *serviceTestHarness) ledgerCount(t *testing.T) int {
	t.Helper()
	_, total, err := h.ledger.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 200})
	if err != nil {
		t.Fatalf("ledger.ListEntries: %v", err)
	}
	return total
}

func strPtr(v string) *string { return &v }

func mustInlineCassette(t *testing.T, name, method, path string, status int, body any) dummyvendor.Cassette {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal cassette %s body: %v", name, err)
		}
		rawBody = b
	}
	return dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       name,
		Provenance: "Synthetic domainintel service test fixture",
		Request: dummyvendor.RequestSpec{
			Method: method,
			Path:   path,
			Headers: map[string]string{
				"Authorization": "Basic *",
				"Accept":        "application/json",
			},
		},
		Response: dummyvendor.ResponseSpec{
			Status:  status,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    rawBody,
		},
	}
}

func decodeFirstTaskReq(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("unmarshal POST task array: %v (raw=%s)", err, string(raw))
	}
	if len(arr) != 1 {
		t.Fatalf("expected 1 task in POST body, got %d", len(arr))
	}
	return arr[0]
}

func makeLabsEnvelope(pathSegs []string, cost float64, result any) map[string]any {
	return map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           cost,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{
			{
				"id":             "01010101-0000-0000-0000-000000000901",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           cost,
				"path":           pathSegs,
				"result_count":   1,
				"result":         result,
			},
		},
	}
}

func makeSerpTaskPostCassette(t *testing.T, name string, taskIDs []string, totalCost float64) dummyvendor.Cassette {
	t.Helper()
	perTaskCost := 0.0
	if len(taskIDs) > 0 {
		perTaskCost = totalCost / float64(len(taskIDs))
	}
	tasks := make([]map[string]any, 0, len(taskIDs))
	for _, id := range taskIDs {
		tasks = append(tasks, map[string]any{
			"id":             id,
			"status_code":    20100,
			"status_message": "Task Created.",
			"cost":           perTaskCost,
			"path":           []string{"v3", "serp", "google", "organic", "task_post"},
			"result_count":   0,
			"result":         nil,
		})
	}
	return mustInlineCassette(t, name, http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusOK, map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           totalCost,
		"tasks_count":    len(tasks),
		"tasks_error":    0,
		"tasks":          tasks,
	})
}

func makeSerpTaskGetCassetteFromGolden(t *testing.T, taskID string) dummyvendor.Cassette {
	t.Helper()
	base := dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-get-200")
	base.Name = "serp-task-get-" + taskID
	base.Request.Path = "/v3/serp/google/organic/task_get/advanced/" + taskID
	var env map[string]any
	if err := json.Unmarshal(base.Response.Body, &env); err != nil {
		t.Fatalf("unmarshal golden task_get body: %v", err)
	}
	tasks := env["tasks"].([]any)
	task0 := tasks[0].(map[string]any)
	task0["id"] = taskID
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal task_get body: %v", err)
	}
	base.Response.Body = b
	return base
}

func assertCacheNamespaceEmpty(t *testing.T, cacheRoot, namespace string) {
	t.Helper()
	nsDir := filepath.Join(cacheRoot, "cache", namespace)
	if _, err := os.Stat(nsDir); errors.Is(err, os.ErrNotExist) {
		return
	}
	var found []string
	err := filepath.WalkDir(nsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".json") {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", nsDir, err)
	}
	if len(found) > 0 {
		t.Fatalf("expected cache namespace %q to remain empty, found %d entries: %v", namespace, len(found), found)
	}
}

func assertNearUSD(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.6f, want %.6f", label, got, want)
	}
}

func TestService_LabsCountryGuard_RejectsIcelandAtZeroCalls(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	const wantIcelandMsg = "Domain analytics is not available for this country. Keyword research and rank tracking work; domain-level data is limited to DataForSEO Labs locations."

	// Nil UUID and missing/archived project guards fail at 0 calls.
	if _, err := h.svc.GetOverview(ctx, OverviewInput{ProjectID: uuid.Nil, Domain: "example.com"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("nil project_id err = %v, want domain.ErrValidation", err)
	}
	if _, err := h.svc.GetOverview(ctx, OverviewInput{ProjectID: uuid.New(), Domain: "example.com"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown project_id err = %v, want domain.ErrNotFound", err)
	}
	if _, err := h.svc.GetOverview(ctx, OverviewInput{ProjectID: h.archProjID, Domain: "example.com"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("archived project_id err = %v, want domain.ErrNotFound", err)
	}

	// Explicit Iceland (2352) fails across all 5 Labs operations with exact message at 0 upstream calls.
	icelandCalls := []struct {
		name string
		fn   func() error
	}{
		{
			name: "GetOverview",
			fn: func() error {
				_, err := h.svc.GetOverview(ctx, OverviewInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2352),
				})
				return err
			},
		},
		{
			name: "GetRankedKeywords",
			fn: func() error {
				_, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2352),
				})
				return err
			},
		},
		{
			name: "GetRelevantPages",
			fn: func() error {
				_, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2352),
				})
				return err
			},
		},
		{
			name: "GetSuggestedKeywords",
			fn: func() error {
				_, err := h.svc.GetSuggestedKeywords(ctx, SuggestedKeywordsInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2352),
				})
				return err
			},
		},
		{
			name: "FindSerpCompetitors",
			fn: func() error {
				_, err := h.svc.FindSerpCompetitors(ctx, FindSerpCompetitorsInput{
					ProjectID:    h.usProject.ID,
					Keywords:     []string{"b2b saas crm"},
					LocationCode: intPtr(2352),
				})
				return err
			},
		},
	}

	for _, tc := range icelandCalls {
		err := tc.fn()
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s(2352) err = %v, want domain.ErrValidation", tc.name, err)
		}
		if !strings.Contains(err.Error(), wantIcelandMsg) {
			t.Fatalf("%s(2352) err = %q, want substring %q", tc.name, err.Error(), wantIcelandMsg)
		}
	}

	// Unsupported Labs language (2276 Germany + "en") fails across all 5 Labs operations at 0 calls.
	badLangCalls := []struct {
		name string
		fn   func() error
	}{
		{
			name: "GetOverview",
			fn: func() error {
				_, err := h.svc.GetOverview(ctx, OverviewInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2276),
					LanguageCode: strPtr("en"),
				})
				return err
			},
		},
		{
			name: "GetRankedKeywords",
			fn: func() error {
				_, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2276),
					LanguageCode: strPtr("en"),
				})
				return err
			},
		},
		{
			name: "GetRelevantPages",
			fn: func() error {
				_, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2276),
					LanguageCode: strPtr("en"),
				})
				return err
			},
		},
		{
			name: "GetSuggestedKeywords",
			fn: func() error {
				_, err := h.svc.GetSuggestedKeywords(ctx, SuggestedKeywordsInput{
					ProjectID:    h.usProject.ID,
					Domain:       "example.com",
					LocationCode: intPtr(2276),
					LanguageCode: strPtr("en"),
				})
				return err
			},
		},
		{
			name: "FindSerpCompetitors",
			fn: func() error {
				_, err := h.svc.FindSerpCompetitors(ctx, FindSerpCompetitorsInput{
					ProjectID:    h.usProject.ID,
					Keywords:     []string{"b2b saas crm"},
					LocationCode: intPtr(2276),
					LanguageCode: strPtr("en"),
				})
				return err
			},
		},
	}

	for _, tc := range badLangCalls {
		if err := tc.fn(); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s(2276, en) err = %v, want domain.ErrValidation", tc.name, err)
		}
	}

	if got := len(h.srv.Calls()); got != 0 {
		t.Fatalf("expected 0 upstream calls after guard rejections, got %d", got)
	}

	// Project whose default market is Iceland (2352) falls back cleanly to (2840, "en") when request omits location_code.
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))
	res, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.isProject.ID,
		Domain:    "example.com",
	})
	if err != nil {
		t.Fatalf("GetOverview on Iceland-default project fallback failed: %v", err)
	}
	if !res.HasData || res.OrganicKeywords == nil || *res.OrganicKeywords != 1420 {
		t.Fatalf("unexpected overview result on fallback: %+v", res)
	}
	calls := h.srv.Calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 upstream call on fallback, got %d", len(calls))
	}
	body := decodeFirstTaskReq(t, calls[0].Body)
	if body["location_code"] != float64(2840) || body["language_code"] != "en" {
		t.Fatalf("fallback request market = (%v, %v), want (2840, en)", body["location_code"], body["language_code"])
	}

	h.srv.AssertPositiveCallBudget(t, 1)
}

func TestService_GetOverview_EmptyNotCachedCrossScopeShareAndEstimateOnly(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	emptyBody := makeLabsEnvelope(
		[]string{"v3", "dataforseo_labs", "google", "domain_rank_overview", "live"},
		0.01212,
		[]map[string]any{
			{
				"target":      "example.com",
				"total_count": 1,
				"items_count": 1,
				"items": []map[string]any{
					{
						"metrics": map[string]any{
							"organic": map[string]any{"count": 0, "etv": 0},
						},
					},
				},
			},
		},
	)

	// Two empty responses: neither is cached so call 2 hits upstream again.
	h.srv.Enqueue(mustInlineCassette(t, "overview-empty-1", http.MethodPost, "/v3/dataforseo_labs/google/domain_rank_overview/live", http.StatusOK, emptyBody))
	h.srv.Enqueue(mustInlineCassette(t, "overview-empty-2", http.MethodPost, "/v3/dataforseo_labs/google/domain_rank_overview/live", http.StatusOK, emptyBody))

	res1, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
	})
	if err != nil {
		t.Fatalf("GetOverview empty #1: %v", err)
	}
	if res1.HasData || res1.CacheHit {
		t.Fatalf("empty #1 expected HasData=false, CacheHit=false, got %+v", res1)
	}
	if res1.OrganicKeywords == nil || *res1.OrganicKeywords != 0 {
		t.Fatalf("empty #1 OrganicKeywords = %v, want 0", res1.OrganicKeywords)
	}

	res2, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
	})
	if err != nil {
		t.Fatalf("GetOverview empty #2: %v", err)
	}
	if res2.HasData || res2.CacheHit {
		t.Fatalf("empty #2 expected HasData=false, CacheHit=false (empty must NOT be cached), got %+v", res2)
	}
	if got := len(h.srv.Calls()); got != 2 {
		t.Fatalf("expected 2 upstream calls for uncached empty responses, got %d", got)
	}

	// Now serve populated golden response (count: 1420, etv: 28500.5 -> rounded traffic 28501).
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))
	populated, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "https://www.example.com",
	})
	if err != nil {
		t.Fatalf("GetOverview populated: %v", err)
	}
	if !populated.HasData || populated.CacheHit || populated.DomainWide {
		t.Fatalf("populated overview flags mismatch: %+v", populated)
	}
	if populated.Scope != ScopeSubdomains || populated.Domain != "example.com" || populated.DisplayTarget != "example.com" {
		t.Fatalf("populated target metadata mismatch: %+v", populated)
	}
	if populated.OrganicTraffic == nil || *populated.OrganicTraffic != 28501 {
		t.Fatalf("OrganicTraffic = %v, want 28501", populated.OrganicTraffic)
	}
	if populated.OrganicKeywords == nil || *populated.OrganicKeywords != 1420 {
		t.Fatalf("OrganicKeywords = %v, want 1420", populated.OrganicKeywords)
	}

	// Cross-scope cache sharing across domain (via deprecated IncludeSubdomains=false), subfolder, and exact_url (via "url" alias).
	domainHit, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID:         h.usProject.ID,
		Domain:            "example.com",
		IncludeSubdomains: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("GetOverview domain cache hit: %v", err)
	}
	if !domainHit.CacheHit || !domainHit.DomainWide || domainHit.Scope != ScopeDomain || domainHit.DisplayTarget != "example.com" {
		t.Fatalf("domain scope hit mismatch: %+v", domainHit)
	}

	subfolderHit, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com/blog",
	})
	if err != nil {
		t.Fatalf("GetOverview subfolder cache hit: %v", err)
	}
	if !subfolderHit.CacheHit || !subfolderHit.DomainWide || subfolderHit.Scope != ScopeSubfolder || subfolderHit.DisplayTarget != "example.com/blog" {
		t.Fatalf("subfolder scope hit mismatch: %+v", subfolderHit)
	}

	urlAlias := Scope("url")
	exactHit, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "https://example.com/blog/post",
		Scope:     &urlAlias,
	})
	if err != nil {
		t.Fatalf("GetOverview exact_url alias cache hit: %v", err)
	}
	if !exactHit.CacheHit || !exactHit.DomainWide || exactHit.Scope != ScopeExactURL || exactHit.DisplayTarget != "example.com/blog/post" {
		t.Fatalf("exact_url alias hit mismatch: %+v", exactHit)
	}
	if exactHit.OrganicTraffic == nil || *exactHit.OrganicTraffic != 28501 || exactHit.OrganicKeywords == nil || *exactHit.OrganicKeywords != 1420 {
		t.Fatalf("exact_url cached metrics mismatch: %+v", exactHit)
	}

	if got := len(h.srv.Calls()); got != 3 {
		t.Fatalf("expected zero additional upstream calls on cross-scope hits, got %d total calls", got)
	}

	// While warm, EstimateOnly: true returns $0.00 with zero upstream calls and zero new spend_ledger rows.
	ledgerBefore := h.ledgerCount(t)
	_, err = h.svc.GetOverview(ctx, OverviewInput{
		ProjectID:    h.usProject.ID,
		Domain:       "example.com/blog",
		EstimateOnly: true,
	})
	var estErr *external.EstimateOnlyError
	if !errors.As(err, &estErr) {
		t.Fatalf("warm EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "warm overview EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0)
	if h.ledgerCount(t) != ledgerBefore || len(h.srv.Calls()) != 3 {
		t.Fatalf("warm EstimateOnly mutated ledger (%d -> %d) or called upstream (%d)", ledgerBefore, h.ledgerCount(t), len(h.srv.Calls()))
	}

	// Context-level EstimateOnly also respected on warm cache.
	_, err = h.svc.GetOverview(external.WithEstimateOnly(ctx, true), OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
	})
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("warm ctx EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "warm ctx overview EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0)

	// Advance fakeclock past 12h TTL -> cache expires and EstimateOnly returns $0.01212 with 0 upstream calls & 0 new ledger rows.
	h.clk.Advance(12*time.Hour + time.Minute)
	_, err = h.svc.GetOverview(ctx, OverviewInput{
		ProjectID:    h.usProject.ID,
		Domain:       "example.com",
		EstimateOnly: true,
	})
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("cold EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "cold overview EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.01212)
	if h.ledgerCount(t) != ledgerBefore || len(h.srv.Calls()) != 3 {
		t.Fatalf("cold EstimateOnly mutated ledger (%d -> %d) or called upstream (%d)", ledgerBefore, h.ledgerCount(t), len(h.srv.Calls()))
	}

	// Input MaxCostUSD takes precedence over looser ctx MaxCostUSD.
	looseCtx := external.WithMaxCostUSD(ctx, 1.00)
	_, err = h.svc.GetOverview(looseCtx, OverviewInput{
		ProjectID:  h.usProject.ID,
		Domain:     "example.com",
		MaxCostUSD: float64Ptr(0.001),
	})
	if !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("tight input MaxCostUSD override err = %v, want domain.ErrBudgetExceeded", err)
	}
	if len(h.srv.Calls()) != 3 {
		t.Fatalf("budget rejection should make 0 upstream calls, got %d total", len(h.srv.Calls()))
	}

	// Upstream 502 (load-balancer-502 mentioning "balancer") maps to ErrExternalUnavailable (not ErrExternalBalance) after retries.
	for i := 0; i < 3; i++ {
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "load-balancer-502"))
	}
	if _, err := h.svc.GetOverview(ctx, OverviewInput{
		ProjectID: h.usProject.ID,
		Domain:    "outage.example.com",
	}); !errors.Is(err, domain.ErrExternalUnavailable) || errors.Is(err, domain.ErrExternalBalance) {
		t.Fatalf("502 load-balancer err = %v, want domain.ErrExternalUnavailable (not ErrExternalBalance)", err)
	}

	h.srv.AssertPositiveCallBudget(t, 3)
}

func TestService_GetRankedKeywordsAndSuggested_ScopePushdownItemTypesAndBudget(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))

	reqIn := RankedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "https://example.com/blog/",
		Scope:     scopePtr(ScopeSubfolder),
		ItemTypes: []string{"organic", "featured_snippet", "local_pack", "ai_overview_reference"},
		SortMode:  "rank",
		PageSize:  100,
		Filters: RankedKeywordsFilter{
			ExcludeBrandTerms: []string{"acme"},
		},
	}

	page, err := h.svc.GetRankedKeywords(ctx, reqIn)
	if err != nil {
		t.Fatalf("GetRankedKeywords: %v", err)
	}
	if page.CacheHit || page.Domain != "example.com" || page.DisplayTarget != "example.com/blog" || page.Scope != ScopeSubfolder {
		t.Fatalf("ranked keywords metadata mismatch: %+v", page)
	}
	if page.Page != 1 || page.PageSize != 100 || page.HasMore {
		t.Fatalf("ranked keywords pagination mismatch: %+v", page)
	}
	if page.TotalCount == nil || *page.TotalCount != 2 {
		t.Fatalf("TotalCount = %v, want 2", page.TotalCount)
	}
	if len(page.Keywords) != 2 {
		t.Fatalf("len(Keywords) = %d, want 2", len(page.Keywords))
	}
	first := page.Keywords[0]
	if first.Keyword != "b2b saas analytics platform" || first.ItemType != "organic" || first.Rank == nil || *first.Rank != 2 ||
		first.URL != "https://example.com/pricing" || first.RelativeURL != "/pricing" ||
		first.SearchVolume == nil || *first.SearchVolume != 4400 ||
		first.KeywordDifficulty == nil || *first.KeywordDifficulty != 58 ||
		first.Intent != "commercial" || first.Traffic == nil || *first.Traffic != 920.5 {
		t.Fatalf("unexpected first ranked keyword row: %+v", first)
	}

	// Inspect recorded POST body.
	calls := h.srv.Calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 upstream call, got %d", len(calls))
	}
	if calls[0].Path != "/v3/dataforseo_labs/google/ranked_keywords/live" {
		t.Fatalf("unexpected POST path %q", calls[0].Path)
	}
	postReq := decodeFirstTaskReq(t, calls[0].Body)
	if postReq["target"] != "example.com" || postReq["limit"] != float64(100) || postReq["offset"] != float64(0) {
		t.Fatalf("unexpected task base fields: %#v", postReq)
	}
	wantItemTypes := []any{"organic", "featured_snippet", "local_pack", "ai_overview_reference"}
	if !reflect.DeepEqual(postReq["item_types"], wantItemTypes) {
		t.Fatalf("item_types = %#v, want %#v", postReq["item_types"], wantItemTypes)
	}
	wantOrderBy := []any{"ranked_serp_element.serp_item.rank_absolute,asc"}
	if !reflect.DeepEqual(postReq["order_by"], wantOrderBy) {
		t.Fatalf("order_by = %#v, want %#v", postReq["order_by"], wantOrderBy)
	}

	target, err := ParseResearchTarget(reqIn.Domain, reqIn.Scope, nil)
	if err != nil {
		t.Fatalf("ParseResearchTarget: %v", err)
	}
	wantFilterAST, wantCount, err := BuildRankedKeywordsFilter(target, reqIn.Filters, "")
	if err != nil {
		t.Fatalf("BuildRankedKeywordsFilter: %v", err)
	}
	if wantCount != 5 {
		t.Fatalf("expected 5 filter slots (4 scope + 1 brand), got %d", wantCount)
	}
	if gotJSON, wantJSON := marshalJSONNoEscape(t, postReq["filters"]), marshalJSONNoEscape(t, wantFilterAST); gotJSON != wantJSON {
		t.Fatalf("filters AST mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
	}

	// Second identical call hits 12h domain-keywords cache.
	cachedPage, err := h.svc.GetRankedKeywords(ctx, reqIn)
	if err != nil {
		t.Fatalf("GetRankedKeywords cached: %v", err)
	}
	if !cachedPage.CacheHit || len(cachedPage.Keywords) != 2 {
		t.Fatalf("expected cache hit with 2 rows, got %+v", cachedPage)
	}
	if len(h.srv.Calls()) != 1 {
		t.Fatalf("expected 0 new calls on domain-keywords cache hit, got %d total", len(h.srv.Calls()))
	}

	// > 8 filter conditions fails with domain.ErrValidation at 0 calls.
	_, err = h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com/blog",
		Scope:     scopePtr(ScopeSubfolder), // 4 slots
		Search:    "pricing",                // +2 = 6
		Filters: RankedKeywordsFilter{
			Include: "crm, b2b+saas", // +3 = 9 > 8
		},
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf(">8 filter conditions err = %v, want domain.ErrValidation", err)
	}

	// Negative page and invalid page_size fail with domain.ErrValidation at 0 calls.
	if _, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
		Page:      -1,
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("page=-1 err = %v, want domain.ErrValidation", err)
	}
	if _, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
		PageSize:  25,
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("page_size=25 err = %v, want domain.ErrValidation", err)
	}

	// max_cost_usd: 0.001 fails with domain.ErrBudgetExceeded at 0 calls.
	_, err = h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
		ProjectID:  h.usProject.ID,
		Domain:     "example.org",
		MaxCostUSD: float64Ptr(0.001),
	})
	if !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("max_cost_usd=0.001 err = %v, want domain.ErrBudgetExceeded", err)
	}
	if len(h.srv.Calls()) != 1 {
		t.Fatalf("validation/budget rejections made unexpected upstream calls: total=%d", len(h.srv.Calls()))
	}

	// GetSuggestedKeywords requests limit: 100, order_by: [etv,desc], item_types: [organic], and caches 12h under domain-suggestions.
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))
	sugg, err := h.svc.GetSuggestedKeywords(ctx, SuggestedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com/blog",
		Scope:     scopePtr(ScopeSubfolder),
	})
	if err != nil {
		t.Fatalf("GetSuggestedKeywords: %v", err)
	}
	if sugg.CacheHit || len(sugg.Keywords) != 2 || sugg.Scope != ScopeSubfolder || sugg.DisplayTarget != "example.com/blog" {
		t.Fatalf("unexpected GetSuggestedKeywords result: %+v", sugg)
	}
	calls = h.srv.Calls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 total calls after GetSuggestedKeywords, got %d", len(calls))
	}
	suggBody := decodeFirstTaskReq(t, calls[1].Body)
	if suggBody["limit"] != float64(100) {
		t.Fatalf("suggested limit = %v, want 100", suggBody["limit"])
	}
	if !reflect.DeepEqual(suggBody["order_by"], []any{"ranked_serp_element.serp_item.etv,desc"}) {
		t.Fatalf("suggested order_by = %#v, want [ranked_serp_element.serp_item.etv,desc]", suggBody["order_by"])
	}
	if !reflect.DeepEqual(suggBody["item_types"], []any{"organic"}) {
		t.Fatalf("suggested item_types = %#v, want [organic]", suggBody["item_types"])
	}

	// Second call hits 12h domain-suggestions cache.
	suggCached, err := h.svc.GetSuggestedKeywords(ctx, SuggestedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com/blog",
		Scope:     scopePtr(ScopeSubfolder),
	})
	if err != nil {
		t.Fatalf("GetSuggestedKeywords cached: %v", err)
	}
	if !suggCached.CacheHit || len(suggCached.Keywords) != 2 {
		t.Fatalf("expected domain-suggestions cache hit, got %+v", suggCached)
	}
	if len(h.srv.Calls()) != 2 {
		t.Fatalf("expected 0 new upstream calls on domain-suggestions hit, got %d total", len(h.srv.Calls()))
	}

	h.srv.AssertPositiveCallBudget(t, 2)
}

func TestService_GetRelevantPages_LikeOnlyPushdownAndCache(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-relevant-pages-200"))

	in := RelevantPagesInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com/blog",
		Scope:     scopePtr(ScopeSubfolder),
		Filters: RelevantPagesFilter{
			MinTraffic: float64Ptr(100),
		},
	}

	res, err := h.svc.GetRelevantPages(ctx, in)
	if err != nil {
		t.Fatalf("GetRelevantPages: %v", err)
	}
	if res.CacheHit || res.Domain != "example.com" || res.DisplayTarget != "example.com/blog" || res.Scope != ScopeSubfolder {
		t.Fatalf("relevant pages metadata mismatch: %+v", res)
	}
	if res.Page != 1 || res.PageSize != 50 || res.HasMore || res.TotalCount == nil || *res.TotalCount != 2 {
		t.Fatalf("relevant pages pagination mismatch: %+v", res)
	}
	if len(res.Pages) != 2 {
		t.Fatalf("len(Pages) = %d, want 2", len(res.Pages))
	}
	if res.Pages[0].Page != "https://example.com/pricing" || res.Pages[0].RelativePath != "/pricing" ||
		res.Pages[0].OrganicTraffic == nil || *res.Pages[0].OrganicTraffic != 2451 ||
		res.Pages[0].Keywords == nil || *res.Pages[0].Keywords != 43 {
		t.Fatalf("unexpected row 0: %+v", res.Pages[0])
	}
	if res.Pages[1].Page != "https://example.com/blog/b2b-seo" || res.Pages[1].RelativePath != "/blog/b2b-seo" ||
		res.Pages[1].OrganicTraffic == nil || *res.Pages[1].OrganicTraffic != 1180 ||
		res.Pages[1].Keywords == nil || *res.Pages[1].Keywords != 30 {
		t.Fatalf("unexpected row 1: %+v", res.Pages[1])
	}

	calls := h.srv.Calls()
	if len(calls) != 1 || calls[0].Path != "/v3/dataforseo_labs/google/relevant_pages/live" {
		t.Fatalf("unexpected calls: %+v", calls)
	}
	postReq := decodeFirstTaskReq(t, calls[0].Body)
	filtersJSON := marshalJSONNoEscape(t, postReq["filters"])
	if !strings.Contains(filtersJSON, `"like"`) {
		t.Fatalf("relevant_pages filters missing like clause: %s", filtersJSON)
	}
	if strings.Contains(strings.ToLower(filtersJSON), "regex") {
		t.Fatalf("relevant_pages filters MUST NOT contain regex: %s", filtersJSON)
	}
	if !reflect.DeepEqual(postReq["order_by"], []any{"metrics.organic.etv,desc"}) {
		t.Fatalf("order_by = %#v, want [metrics.organic.etv,desc]", postReq["order_by"])
	}

	// Repeat call hits 12h domain-pages cache.
	cached, err := h.svc.GetRelevantPages(ctx, in)
	if err != nil {
		t.Fatalf("GetRelevantPages cached: %v", err)
	}
	if !cached.CacheHit || len(cached.Pages) != 2 {
		t.Fatalf("expected domain-pages cache hit, got %+v", cached)
	}
	if len(h.srv.Calls()) != 1 {
		t.Fatalf("expected 0 new upstream calls on domain-pages hit, got %d total", len(h.srv.Calls()))
	}

	// HasMore is true when total_count exceeds offset + len(pages).
	h.srv.Enqueue(mustInlineCassette(t, "pages-has-more", http.MethodPost, "/v3/dataforseo_labs/google/relevant_pages/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "relevant_pages", "live"}, 0.01212, []map[string]any{
			{
				"total_count": 120,
				"items": []map[string]any{
					{
						"page_address": "https://example.org/",
						"metrics":      map[string]any{"organic": map[string]any{"count": 10, "etv": 50.0}},
					},
				},
			},
		})))
	moreRes, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.org",
		SortMode:  "keywords",
		SortOrder: "asc",
	})
	if err != nil {
		t.Fatalf("GetRelevantPages has_more: %v", err)
	}
	if !moreRes.HasMore || len(moreRes.Pages) != 1 || moreRes.Pages[0].RelativePath != "/" {
		t.Fatalf("expected HasMore=true and root relative_path='/', got %+v", moreRes)
	}

	// Invalid pagination / sort_mode fail at 0 new calls.
	callsBeforeInvalid := len(h.srv.Calls())
	if _, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{ProjectID: h.usProject.ID, Domain: "example.org", Page: -2}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("page=-2 err = %v, want domain.ErrValidation", err)
	}
	if _, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{ProjectID: h.usProject.ID, Domain: "example.org", SortMode: "cpc"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("sort_mode=cpc on relevant_pages err = %v, want domain.ErrValidation", err)
	}
	if len(h.srv.Calls()) != callsBeforeInvalid {
		t.Fatalf("invalid relevant_pages params made unexpected upstream calls")
	}

	h.srv.AssertPositiveCallBudget(t, 2)
}

func TestService_DecodeNullResultsFloatIntsAndCompetitorExcludeSort(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	// Part A: result: [null] across overview, ranked_keywords, relevant_pages -> zero decode errors, non-nil empty slices.
	nullResult := []any{nil}
	h.srv.Enqueue(mustInlineCassette(t, "overview-null", http.MethodPost, "/v3/dataforseo_labs/google/domain_rank_overview/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "domain_rank_overview", "live"}, 0.01212, nullResult)))
	h.srv.Enqueue(mustInlineCassette(t, "ranked-null", http.MethodPost, "/v3/dataforseo_labs/google/ranked_keywords/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "ranked_keywords", "live"}, 0.01212, nullResult)))
	h.srv.Enqueue(mustInlineCassette(t, "pages-null", http.MethodPost, "/v3/dataforseo_labs/google/relevant_pages/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "relevant_pages", "live"}, 0.01212, nullResult)))

	ovNull, err := h.svc.GetOverview(ctx, OverviewInput{ProjectID: h.usProject.ID, Domain: "nullcase.example.com"})
	if err != nil {
		t.Fatalf("GetOverview result:[null] err = %v", err)
	}
	if ovNull.HasData || ovNull.OrganicTraffic != nil || ovNull.OrganicKeywords != nil {
		t.Fatalf("expected empty overview on result:[null], got %+v", ovNull)
	}

	rkNull, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{ProjectID: h.usProject.ID, Domain: "nullcase.example.com"})
	if err != nil {
		t.Fatalf("GetRankedKeywords result:[null] err = %v", err)
	}
	if rkNull.Keywords == nil || len(rkNull.Keywords) != 0 {
		t.Fatalf("expected non-nil empty Keywords slice on result:[null], got %#v", rkNull.Keywords)
	}

	rpNull, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{ProjectID: h.usProject.ID, Domain: "nullcase.example.com"})
	if err != nil {
		t.Fatalf("GetRelevantPages result:[null] err = %v", err)
	}
	if rpNull.Pages == nil || len(rpNull.Pages) != 0 {
		t.Fatalf("expected non-nil empty Pages slice on result:[null], got %#v", rpNull.Pages)
	}

	// Part B: Float-encoded integer counts (42.0, 1200.0, 3.0) decode cleanly without charged parse errors.
	h.srv.Enqueue(mustInlineCassette(t, "overview-float", http.MethodPost, "/v3/dataforseo_labs/google/domain_rank_overview/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "domain_rank_overview", "live"}, 0.01212, []map[string]any{
			{
				"items": []map[string]any{
					{"metrics": map[string]any{"organic": map[string]any{"count": 42.0, "etv": 100.6}}},
				},
			},
		})))
	h.srv.Enqueue(mustInlineCassette(t, "ranked-float", http.MethodPost, "/v3/dataforseo_labs/google/ranked_keywords/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "ranked_keywords", "live"}, 0.01212, []map[string]any{
			{
				"total_count": 1.0,
				"items": []map[string]any{
					{
						"keyword_data": map[string]any{
							"keyword":            "b2b workflow engine",
							"keyword_info":       map[string]any{"search_volume": 1200.0, "cpc": 5.25, "competition": 0.4},
							"keyword_properties": map[string]any{"keyword_difficulty": 39.0},
							"search_intent_info": map[string]any{"main_intent": "commercial"},
						},
						"ranked_serp_element": map[string]any{
							"serp_item": map[string]any{
								"type":          "organic",
								"rank_absolute": 3.0,
								"url":           "https://floatcase.example.com/workflow",
								"relative_url":  "/workflow",
								"title":         "Workflow Engine",
								"etv":           340.5,
							},
						},
					},
				},
			},
		})))
	h.srv.Enqueue(mustInlineCassette(t, "pages-float", http.MethodPost, "/v3/dataforseo_labs/google/relevant_pages/live", http.StatusOK,
		makeLabsEnvelope([]string{"v3", "dataforseo_labs", "google", "relevant_pages", "live"}, 0.01212, []map[string]any{
			{
				"total_count": 1.0,
				"items": []map[string]any{
					{
						"page_address": "https://floatcase.example.com/workflow",
						"metrics":      map[string]any{"organic": map[string]any{"count": 42.0, "etv": 210.4}},
					},
				},
			},
		})))

	ovFloat, err := h.svc.GetOverview(ctx, OverviewInput{ProjectID: h.usProject.ID, Domain: "floatcase.example.com"})
	if err != nil {
		t.Fatalf("GetOverview float-int err = %v", err)
	}
	if !ovFloat.HasData || ovFloat.OrganicKeywords == nil || *ovFloat.OrganicKeywords != 42 || ovFloat.OrganicTraffic == nil || *ovFloat.OrganicTraffic != 101 {
		t.Fatalf("overview float-int decode mismatch: %+v", ovFloat)
	}

	rkFloat, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{ProjectID: h.usProject.ID, Domain: "floatcase.example.com"})
	if err != nil {
		t.Fatalf("GetRankedKeywords float-int err = %v", err)
	}
	if len(rkFloat.Keywords) != 1 || rkFloat.Keywords[0].SearchVolume == nil || *rkFloat.Keywords[0].SearchVolume != 1200 ||
		rkFloat.Keywords[0].Rank == nil || *rkFloat.Keywords[0].Rank != 3 ||
		rkFloat.Keywords[0].KeywordDifficulty == nil || *rkFloat.Keywords[0].KeywordDifficulty != 39 {
		t.Fatalf("ranked keywords float-int decode mismatch: %+v", rkFloat.Keywords)
	}

	rpFloat, err := h.svc.GetRelevantPages(ctx, RelevantPagesInput{ProjectID: h.usProject.ID, Domain: "floatcase.example.com"})
	if err != nil {
		t.Fatalf("GetRelevantPages float-int err = %v", err)
	}
	if len(rpFloat.Pages) != 1 || rpFloat.Pages[0].Keywords == nil || *rpFloat.Pages[0].Keywords != 42 ||
		rpFloat.Pages[0].OrganicTraffic == nil || *rpFloat.Pages[0].OrganicTraffic != 210 {
		t.Fatalf("relevant pages float-int decode mismatch: %+v", rpFloat.Pages)
	}

	// Part C: SERP competitors exclude_domains boundary + avg_position asc nil-last + cache reuse across sort_by.
	compCassette := dummyvendor.Load(t, "dataforseo_v3", "labs-serp-competitors-200")
	var compEnv map[string]any
	if err := json.Unmarshal(compCassette.Response.Body, &compEnv); err != nil {
		t.Fatalf("unmarshal golden serp-competitors: %v", err)
	}
	tasks := compEnv["tasks"].([]any)
	task0 := tasks[0].(map[string]any)
	res0 := task0["result"].([]any)[0].(map[string]any)
	items := res0["items"].([]any)
	items = append(items, map[string]any{
		"se_type":             "google",
		"domain":              "notexample.com",
		"avg_position":        nil,
		"median_position":     nil,
		"rating":              90.0,
		"etv":                 30000.0,
		"keywords_count":      5.0,
		"visibility":          0.90,
		"relevant_serp_items": 8.0,
	})
	res0["items"] = items
	modifiedBody, err := json.Marshal(compEnv)
	if err != nil {
		t.Fatalf("marshal modified serp-competitors: %v", err)
	}
	compCassette.Response.Body = modifiedBody
	h.srv.Enqueue(compCassette)

	compRes, err := h.svc.FindSerpCompetitors(ctx, FindSerpCompetitorsInput{
		ProjectID:      h.usProject.ID,
		Keywords:       []string{"b2b saas analytics platform", "b2b seo strategy guide"},
		ExcludeDomains: []string{"example.com"},
		SortBy:         "avg_position",
	})
	if err != nil {
		t.Fatalf("FindSerpCompetitors avg_position: %v", err)
	}
	if compRes.CacheHit {
		t.Fatalf("expected cold miss on first FindSerpCompetitors")
	}
	gotDomains := make([]string, 0, len(compRes.Competitors))
	for _, c := range compRes.Competitors {
		gotDomains = append(gotDomains, c.Domain)
	}
	// docs.example.com excluded; notexample.com retained and placed last (avg_position == nil).
	wantAvgOrder := []string{"alpha.example.org", "beta.example.net", "notexample.com"}
	if !reflect.DeepEqual(gotDomains, wantAvgOrder) {
		t.Fatalf("avg_position order = %v, want %v", gotDomains, wantAvgOrder)
	}

	callsAfterComp := len(h.srv.Calls())

	// Switching sort_by to "visibility" hits 12h domain-competitors cache while re-sorting descending.
	visRes, err := h.svc.FindSerpCompetitors(ctx, FindSerpCompetitorsInput{
		ProjectID:      h.usProject.ID,
		Keywords:       []string{"B2B SEO Strategy Guide", "b2b saas analytics platform"}, // reversed order & case still hits sorted_keywords cache
		ExcludeDomains: []string{"example.com"},
		SortBy:         "visibility",
	})
	if err != nil {
		t.Fatalf("FindSerpCompetitors visibility cached: %v", err)
	}
	if !visRes.CacheHit {
		t.Fatalf("expected cache hit when switching sort_by on identical competitor parameters")
	}
	gotVisDomains := make([]string, 0, len(visRes.Competitors))
	for _, c := range visRes.Competitors {
		gotVisDomains = append(gotVisDomains, c.Domain)
	}
	wantVisOrder := []string{"notexample.com", "alpha.example.org", "beta.example.net"}
	if !reflect.DeepEqual(gotVisDomains, wantVisOrder) {
		t.Fatalf("visibility order = %v, want %v", gotVisDomains, wantVisOrder)
	}

	// Switching sort_by to traffic_estimate and keyword_count also reuses the 12h cache cleanly.
	kwCountRes, err := h.svc.FindSerpCompetitors(ctx, FindSerpCompetitorsInput{
		ProjectID:      h.usProject.ID,
		Keywords:       []string{"b2b saas analytics platform", "b2b seo strategy guide"},
		ExcludeDomains: []string{"example.com"},
		SortBy:         "keyword_count",
	})
	if err != nil || !kwCountRes.CacheHit {
		t.Fatalf("keyword_count cache reuse failed: res=%+v err=%v", kwCountRes, err)
	}
	// Tie-breaker between alpha.example.org (2) and beta.example.net (2) is deterministic domain ASC.
	gotKwOrder := []string{kwCountRes.Competitors[0].Domain, kwCountRes.Competitors[1].Domain, kwCountRes.Competitors[2].Domain}
	if !reflect.DeepEqual(gotKwOrder, []string{"notexample.com", "alpha.example.org", "beta.example.net"}) {
		t.Fatalf("keyword_count order = %v", gotKwOrder)
	}
	if len(h.srv.Calls()) != callsAfterComp {
		t.Fatalf("expected 0 new calls on domain-competitors cache hit")
	}

	// Part D: FindSerpCompetitors validation boundaries fail with domain.ErrValidation at 0 calls.
	tooManyKws := make([]string, 101)
	for i := range tooManyKws {
		tooManyKws[i] = "b2b kw " + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
	}
	tooManyExcl := make([]string, 51)
	for i := range tooManyExcl {
		tooManyExcl[i] = "sub.example.com"
	}

	invalidCompInputs := []struct {
		name string
		in   FindSerpCompetitorsInput
	}{
		{name: "empty keywords", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{}}},
		{name: "101 keywords", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: tooManyKws}},
		{name: "keyword > 120 runes", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{strings.Repeat("a", 121)}}},
		{name: "51 exclude_domains", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, ExcludeDomains: tooManyExcl}},
		{name: "limit > 100", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, Limit: 101}},
		{name: "limit < 0", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, Limit: -1}},
		{name: "offset > 1000", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, Offset: 1001}},
		{name: "offset < 0", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, Offset: -1}},
		{name: "ai_overview_reference rejected on serp_competitors", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, ItemTypes: []string{"ai_overview_reference"}}},
		{name: "invalid sort_by", in: FindSerpCompetitorsInput{ProjectID: h.usProject.ID, Keywords: []string{"b2b crm"}, SortBy: "bogus"}},
	}

	for _, tc := range invalidCompInputs {
		if _, err := h.svc.FindSerpCompetitors(ctx, tc.in); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("FindSerpCompetitors(%s) err = %v, want domain.ErrValidation", tc.name, err)
		}
	}
	if len(h.srv.Calls()) != callsAfterComp {
		t.Fatalf("validation rejections made unexpected upstream calls")
	}

	h.srv.AssertPositiveCallBudget(t, 2)
}

func TestService_GetSERPResults_MixedMarketsFaultIsolationAndBudgetAbort(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	// Case A: Mixed desktop + mobile batch, estimate_only (cold & warm), final_urls isolation, zero serp-analysis writes.
	mixedInput := GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "b2b crm software", Device: "desktop"},
			{Keyword: "b2b crm software", Device: "mobile"},
		},
		Depth: 10,
	}

	// Cold EstimateOnly returns combined upper-bound USD (2 * 0.0036 = 0.0072) with 0 upstream calls & 0 ledger rows.
	ledgerBefore := h.ledgerCount(t)
	estIn := mixedInput
	estIn.EstimateOnly = true
	_, err := h.svc.GetSERPResults(ctx, estIn)
	var estErr *external.EstimateOnlyError
	if !errors.As(err, &estErr) {
		t.Fatalf("cold mixed GetSERPResults EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "cold mixed SERP EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0072)
	if len(h.srv.Calls()) != 0 || h.ledgerCount(t) != ledgerBefore {
		t.Fatalf("cold EstimateOnly should make 0 calls and 0 ledger rows")
	}

	// Live mixed desktop + mobile batch: enqueue 2 task_post + 6 task_get (unique task IDs across both devices).
	idsA := []string{"01010101-0000-0000-0000-000000000301", "01010101-0000-0000-0000-000000000302", "01010101-0000-0000-0000-000000000303"}
	idsB := []string{"01010101-0000-0000-0000-000000000304", "01010101-0000-0000-0000-000000000305", "01010101-0000-0000-0000-000000000306"}
	h.srv.Enqueue(makeSerpTaskPostCassette(t, "serp-post-a", idsA, 0.0036))
	h.srv.Enqueue(makeSerpTaskPostCassette(t, "serp-post-b", idsB, 0.0036))
	for _, id := range append(idsA, idsB...) {
		h.srv.Enqueue(makeSerpTaskGetCassetteFromGolden(t, id))
	}

	batch, err := h.svc.GetSERPResults(ctx, mixedInput)
	if err != nil {
		t.Fatalf("GetSERPResults mixed live: %v", err)
	}
	if len(batch.Results) != 2 {
		t.Fatalf("len(Results) = %d, want 2", len(batch.Results))
	}
	if batch.Results[0].Device != "desktop" || batch.Results[1].Device != "mobile" {
		t.Fatalf("input order/device not preserved: [0]=%q [1]=%q", batch.Results[0].Device, batch.Results[1].Device)
	}
	for i, r := range batch.Results {
		if r.Status != "completed" || !r.OK || r.CacheHit || r.Depth != 10 {
			t.Fatalf("result[%d] unexpected status: %+v", i, r)
		}
		var organicCount, featureCount int
		for _, it := range r.Items {
			if it.Type == "organic" {
				organicCount++
				if it.Rank == nil || *it.Rank != organicCount {
					t.Fatalf("result[%d] organic row %d rank = %v, want %d", i, organicCount, it.Rank, organicCount)
				}
			} else {
				featureCount++
				if it.Rank != nil {
					t.Fatalf("result[%d] feature row %q has non-nil rank %v", i, it.Type, *it.Rank)
				}
			}
		}
		if organicCount != 3 || featureCount != 2 {
			t.Fatalf("result[%d] item mix = (%d organic, %d features), want (3, 2)", i, organicCount, featureCount)
		}
	}
	assertCacheNamespaceEmpty(t, h.cacheRoot, keywords.SERPAnalysisCacheNamespace)

	// Warm mixed batch: EstimateOnly returns $0.00 with 0 additional calls; live call returns CacheHit == true.
	callsAfterMixed := len(h.srv.Calls())
	ledgerAfterMixed := h.ledgerCount(t)
	_, err = h.svc.GetSERPResults(ctx, estIn)
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("warm mixed EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "warm mixed SERP EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0)
	if len(h.srv.Calls()) != callsAfterMixed || h.ledgerCount(t) != ledgerAfterMixed {
		t.Fatalf("warm mixed EstimateOnly made unexpected calls or ledger writes")
	}

	warmBatch, err := h.svc.GetSERPResults(ctx, mixedInput)
	if err != nil {
		t.Fatalf("warm mixed GetSERPResults: %v", err)
	}
	if !warmBatch.Results[0].CacheHit || !warmBatch.Results[1].CacheHit {
		t.Fatalf("expected CacheHit=true on both warm device queries: %+v", warmBatch.Results)
	}
	if len(h.srv.Calls()) != callsAfterMixed {
		t.Fatalf("warm mixed hit made unexpected upstream calls")
	}

	// final_urls: true isolates serp-reads cache key from warm final_urls: false entry.
	finalInput := GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries:   []SERPQueryInput{{Keyword: "b2b crm software", Device: "desktop"}},
		Depth:     10,
		FinalURLs: true,
	}
	finalEstIn := finalInput
	finalEstIn.EstimateOnly = true
	_, err = h.svc.GetSERPResults(ctx, finalEstIn)
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("final_urls cold EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "final_urls cold EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0018)

	idsFinal := []string{"01010101-0000-0000-0000-000000000311", "01010101-0000-0000-0000-000000000312", "01010101-0000-0000-0000-000000000313"}
	h.srv.Enqueue(makeSerpTaskPostCassette(t, "serp-post-final", idsFinal, 0.0018))
	procBatch, err := h.svc.GetSERPResults(ctx, finalInput)
	if err != nil {
		t.Fatalf("final_urls submit: %v", err)
	}
	if len(procBatch.Results) != 1 || procBatch.Results[0].Status != "processing" || !procBatch.Results[0].OK {
		t.Fatalf("expected processing result on final_urls submit, got %+v", procBatch.Results)
	}
	// Stage-1 receipt hit makes EstimateOnly == $0.00.
	_, err = h.svc.GetSERPResults(ctx, finalEstIn)
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("final_urls receipt EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "final_urls receipt EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0)
	// Free replay upgrades Stage-1 receipt to completed with organic + feature items.
	for _, id := range idsFinal {
		h.srv.Enqueue(makeSerpTaskGetCassetteFromGolden(t, id))
	}
	collectedBatch, err := h.svc.GetSERPResults(ctx, finalInput)
	if err != nil {
		t.Fatalf("final_urls replay collect: %v", err)
	}
	if len(collectedBatch.Results) != 1 || collectedBatch.Results[0].Status != "completed" || !collectedBatch.Results[0].OK || len(collectedBatch.Results[0].Items) != 5 {
		t.Fatalf("final_urls replay unexpected result: %+v", collectedBatch.Results)
	}
	assertCacheNamespaceEmpty(t, h.cacheRoot, keywords.SERPAnalysisCacheNamespace)

	// Mixed warm+cold heterogeneous batch EstimateOnly charges ONLY the cold query ($0.0036, not $0.0072).
	_, err = h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "b2b crm software", Device: "desktop"},                           // warm
			{Keyword: "enterprise crm", LocationCode: intPtr(2276), Device: "desktop"}, // cold DE market
		},
		Depth:        10,
		EstimateOnly: true,
	})
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("warm+cold mixed EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "warm+cold mixed EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.0036)

	// Case B: Per-query fault isolation on 2-query batch (Query 1 completes while Query 2 fails upstream).
	h.srv.Enqueue(mustInlineCassette(t, "serp-post-fail-502", http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusBadGateway, map[string]any{
		"status_code":    50000,
		"status_message": "Upstream gateway error",
	}))
	isolatedBatch, err := h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "b2b crm software", Device: "desktop"}, // warm in serp-reads -> completes
			{Keyword: "failing erp query", Device: "mobile"}, // cold -> fails with 502
		},
		Depth: 10,
	})
	if err != nil {
		t.Fatalf("GetSERPResults fault-isolated batch returned error %v, want nil", err)
	}
	if len(isolatedBatch.Results) != 2 {
		t.Fatalf("len(Results) = %d, want 2", len(isolatedBatch.Results))
	}
	q1, q2 := isolatedBatch.Results[0], isolatedBatch.Results[1]
	if q1.Status != "completed" || !q1.OK || len(q1.Items) == 0 || q1.Keyword != "b2b crm software" {
		t.Fatalf("Query 1 expected completed with items, got %+v", q1)
	}
	if q2.Status != "failed" || q2.OK || q2.Error == "" || q2.Items == nil || len(q2.Items) != 0 || q2.Keyword != "failing erp query" {
		t.Fatalf("Query 2 expected failed with error and non-nil empty items, got %+v", q2)
	}

	// Homogeneous cold 2-query batch fault isolation: 1 query completes while sibling fails upstream.
	idsCold := []string{"01010101-0000-0000-0000-000000000321", "01010101-0000-0000-0000-000000000322", "01010101-0000-0000-0000-000000000323"}
	h.srv.Enqueue(makeSerpTaskPostCassette(t, "serp-cold-ok", idsCold, 0.0036))
	h.srv.Enqueue(mustInlineCassette(t, "serp-cold-fail-502", http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusBadGateway, map[string]any{
		"status_code":    50000,
		"status_message": "Upstream gateway error",
	}))
	for _, id := range idsCold {
		h.srv.Enqueue(makeSerpTaskGetCassetteFromGolden(t, id))
	}
	coldIsoBatch, err := h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "cold isolated kw 1", Device: "desktop"},
			{Keyword: "cold isolated kw 2", Device: "desktop"},
		},
		Depth: 10,
	})
	if err != nil {
		t.Fatalf("cold homogeneous fault-isolated batch err = %v, want nil", err)
	}
	if len(coldIsoBatch.Results) != 2 {
		t.Fatalf("len(coldIsoBatch.Results) = %d, want 2", len(coldIsoBatch.Results))
	}
	var coldCompleted, coldFailed int
	for _, r := range coldIsoBatch.Results {
		switch {
		case r.Status == "completed" && r.OK && len(r.Items) > 0:
			coldCompleted++
		case r.Status == "failed" && !r.OK && r.Error != "" && r.Items != nil && len(r.Items) == 0:
			coldFailed++
		default:
			t.Fatalf("unexpected cold isolated outcome: %+v", r)
		}
	}
	if coldCompleted != 1 || coldFailed != 1 {
		t.Fatalf("cold isolated batch counts = (%d completed, %d failed), want (1, 1)", coldCompleted, coldFailed)
	}

	// Single-query error bubbles when len(queries) == 1.
	h.srv.Enqueue(mustInlineCassette(t, "serp-single-fail-502", http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusBadGateway, map[string]any{
		"status_code":    50000,
		"status_message": "Upstream gateway error",
	}))
	if _, err := h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries:   []SERPQueryInput{{Keyword: "single failing query", Device: "desktop"}},
		Depth:     10,
	}); !errors.Is(err, domain.ErrExternalUnavailable) {
		t.Fatalf("single-query 502 err = %v, want domain.ErrExternalUnavailable", err)
	}

	// Case C: Budget cap rejects upfront at 0 calls (even when per-group $0.0036 < cap $0.005 < combined $0.0072);
	// 401 auth error aborts with domain.ErrExternalAuth.
	callsBeforeCap := len(h.srv.Calls())
	_, err = h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "budget blocked kw 1", Device: "desktop"},
			{Keyword: "budget blocked kw 2", Device: "mobile"},
		},
		Depth:      10,
		MaxCostUSD: float64Ptr(0.005), // 0.0036 < 0.005 < 0.0072: proves atomic cross-group upfront budget check
	})
	if !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("cross-group max_cost_usd=0.005 err = %v, want domain.ErrBudgetExceeded", err)
	}
	_, err = h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "budget blocked kw 1", Device: "desktop"},
			{Keyword: "budget blocked kw 2", Device: "mobile"},
		},
		Depth:      10,
		MaxCostUSD: float64Ptr(0.0001),
	})
	if !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("max_cost_usd=0.0001 err = %v, want domain.ErrBudgetExceeded", err)
	}
	if len(h.srv.Calls()) != callsBeforeCap {
		t.Fatalf("budget cap should reject upfront with 0 calls, got %d new calls", len(h.srv.Calls())-callsBeforeCap)
	}

	// 401 auth failure across heterogeneous batch aborts with domain.ErrExternalAuth.
	h.srv.Enqueue(mustInlineCassette(t, "serp-auth-401-a", http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusUnauthorized, map[string]any{
		"status_code":    40100,
		"status_message": "You are not authorized",
	}))
	h.srv.Enqueue(mustInlineCassette(t, "serp-auth-401-b", http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusUnauthorized, map[string]any{
		"status_code":    40100,
		"status_message": "You are not authorized",
	}))
	_, err = h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries: []SERPQueryInput{
			{Keyword: "auth fail kw 1", Device: "desktop"},
			{Keyword: "auth fail kw 2", Device: "mobile"},
		},
		Depth: 10,
	})
	if !errors.Is(err, domain.ErrExternalAuth) {
		t.Fatalf("401 auth error = %v, want domain.ErrExternalAuth", err)
	}

	// Input validation boundaries fail with domain.ErrValidation at 0 new calls.
	callsBeforeVal := len(h.srv.Calls())
	if _, err := h.svc.GetSERPResults(ctx, GetSERPResultsInput{ProjectID: h.usProject.ID, Queries: nil}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("empty queries err = %v, want domain.ErrValidation", err)
	}
	if _, err := h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries:   []SERPQueryInput{{Keyword: "ok kw", Device: "tablet"}},
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("invalid device err = %v, want domain.ErrValidation", err)
	}
	if _, err := h.svc.GetSERPResults(ctx, GetSERPResultsInput{
		ProjectID: h.usProject.ID,
		Queries:   []SERPQueryInput{{Keyword: "ok kw"}},
		Depth:     15,
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("invalid depth err = %v, want domain.ErrValidation", err)
	}
	if len(h.srv.Calls()) != callsBeforeVal {
		t.Fatalf("validation rejections made unexpected calls")
	}

	assertCacheNamespaceEmpty(t, h.cacheRoot, keywords.SERPAnalysisCacheNamespace)
	h.srv.AssertPositiveCallBudget(t, 4)
}
