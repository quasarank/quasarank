package keywords_test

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

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type testSERPHarness struct {
	db         *sqlite.DB
	projSvc    *projects.Service
	spendStore domain.SpendLedgerStore
	guard      *external.BudgetGuard
	cache      *filecache.Store
	dfs        *external.DataForSEOClient
	locations  *keywords.LocationCatalog
	clock      *fakeclock.Clock
	project    projects.Project
	svc        *keywords.Service
}

func newTestSERPHarness(
	t *testing.T,
	baseURL string,
	sleepFn func(context.Context, time.Duration, *fakeclock.Clock, *external.DataForSEOClient) error,
	dfsOpts ...external.DataForSEOOption,
) *testSERPHarness {
	t.Helper()

	clk := fakeclock.New(time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC))
	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(context.Background(), dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp: %v", err)
	}
	db, err := sqlite.OpenDB(context.Background(), dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite.OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	projSvc := projects.NewService(sqlite.NewProjectRepository(db))
	domainStr := "example.com"
	proj, err := projSvc.Create(context.Background(), projects.CreateProjectInput{
		Name:            "Acme B2B SaaS",
		Domain:          &domainStr,
		DefaultCountry:  strPtr("US"),
		LocationCode:    intPtr(2840),
		DefaultLanguage: strPtr("en"),
	})
	if err != nil {
		t.Fatalf("projSvc.Create: %v", err)
	}

	spendStore := sqlite.NewSpendLedgerStore(db)
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

	settings := staticSettingsProvider{
		settings: external.RuntimeSettings{
			DataForSEOLogin:    "test-login@example.com",
			DataForSEOPassword: "test-password-0000",
			DataForSEOBaseURL:  baseURL,
			SingleCallUSDLimit: 5.0,
			DailyUSDLimit:      25.0,
		},
	}
	guard := external.NewBudgetGuard(spendStore, settings, external.WithBudgetClock(clk.Now))

	allDFSOpts := []external.DataForSEOOption{
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
		external.WithDataForSEOClock(clk.Now, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
	}
	allDFSOpts = append(allDFSOpts, dfsOpts...)
	dfs := external.NewDataForSEOClient(settings, guard, cache, allDFSOpts...)
	locations := keywords.NewLocationCatalog(dfs, cache)

	wrappedSleep := func(ctx context.Context, d time.Duration) error {
		if sleepFn != nil {
			return sleepFn(ctx, d, clk, dfs)
		}
		return clk.Sleep(ctx, d)
	}

	svc := keywords.NewService(keywords.ServiceOptions{
		Repo:        sqlite.NewKeywordsRepository(db),
		Projects:    projSvc,
		Cache:       cache,
		DataForSEO:  dfs,
		BudgetGuard: guard,
		Locations:   locations,
		Clock:       clk.Now,
		Sleep:       wrappedSleep,
	})

	return &testSERPHarness{
		db:         db,
		projSvc:    projSvc,
		spendStore: spendStore,
		guard:      guard,
		cache:      cache,
		dfs:        dfs,
		locations:  locations,
		clock:      clk,
		project:    proj,
		svc:        svc,
	}
}

func makeSerpTaskPostEnvelope(tasks []map[string]any, totalCost float64) []byte {
	env := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           totalCost,
		"tasks_count":    len(tasks),
		"tasks_error":    0,
		"tasks":          tasks,
	}
	b, _ := json.Marshal(env)
	return b
}

func makeSerpTaskGetEnvelope(taskID string, statusCode int, statusMessage string, items []map[string]any) []byte {
	var result any
	resultCount := 0
	if statusCode == 20000 {
		if items == nil {
			items = []map[string]any{}
		}
		result = []map[string]any{
			{
				"keyword":     "test",
				"type":        "organic",
				"items_count": len(items),
				"items":       items,
			},
		}
		resultCount = 1
	}
	env := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           0,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{
			{
				"id":             taskID,
				"status_code":    statusCode,
				"status_message": statusMessage,
				"cost":           0,
				"path":           []string{"v3", "serp", "google", "organic", "task_get", "advanced", taskID},
				"result_count":   resultCount,
				"result":         result,
			},
		},
	}
	b, _ := json.Marshal(env)
	return b
}

func makeSerpTaskGetCassette(
	t *testing.T,
	base dummyvendor.Cassette,
	taskID string,
	statusCode int,
	statusMessage string,
	items []map[string]any,
) dummyvendor.Cassette {
	t.Helper()
	c := base
	c.Request.Path = "/v3/serp/google/organic/task_get/advanced/" + taskID
	if statusCode != 0 {
		c.Response.Body = makeSerpTaskGetEnvelope(taskID, statusCode, statusMessage, items)
	}
	return c
}

func TestIsGoogleGotoURL(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://www.google.com/goto?url=abc", true},
		{"https://google.co.uk/goto?x=1", true},
		{"  https://WWW.Google.DE/goto?url=abc  ", true},
		{"https://example.com/goto", false},
		{"https://www.google.com/search?q=x", false},
		{"https://www.google.com/goto/extra", false},
		{"https://maps.google.com/goto?url=abc", false},
		{"", false},
		{"   ", false},
		{"not a url", false},
		{"http://[::1/%zz", false},
		{"\x00goto", false},
	} {
		if got := keywords.IsGoogleGotoURL(tc.raw); got != tc.want {
			t.Errorf("IsGoogleGotoURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestMergeSerpReads_RRFFormulaGotoUnwrapAndDeterministicOrder(t *testing.T) {
	t.Run("constants match Spec 4.4.A verbatim", func(t *testing.T) {
		if keywords.SERPAnalysisDepth != 10 {
			t.Fatalf("SERPAnalysisDepth = %d, want 10", keywords.SERPAnalysisDepth)
		}
		if keywords.SERPMaxDepth != 100 {
			t.Fatalf("SERPMaxDepth = %d, want 100", keywords.SERPMaxDepth)
		}
		if keywords.SERPReadsPerQuery != 3 {
			t.Fatalf("SERPReadsPerQuery = %d, want 3", keywords.SERPReadsPerQuery)
		}
		if keywords.TaskPriorityHigh != 2 {
			t.Fatalf("TaskPriorityHigh = %d, want 2", keywords.TaskPriorityHigh)
		}
		if keywords.FusionK != 60.0 {
			t.Fatalf("FusionK = %v, want 60.0", keywords.FusionK)
		}
		if keywords.ReadCollectTimeout != 40*time.Second {
			t.Fatalf("ReadCollectTimeout = %v, want 40s", keywords.ReadCollectTimeout)
		}
		if keywords.ReadPollInterval != 3*time.Second {
			t.Fatalf("ReadPollInterval = %v, want 3s", keywords.ReadPollInterval)
		}
		if keywords.ReadPollMinTimeout != 1*time.Second {
			t.Fatalf("ReadPollMinTimeout = %v, want 1s", keywords.ReadPollMinTimeout)
		}
		if keywords.SERPCacheTTL != 12*time.Hour {
			t.Fatalf("SERPCacheTTL = %v, want 12h", keywords.SERPCacheTTL)
		}
		if keywords.ReadReceiptTTL != 12*time.Hour {
			t.Fatalf("ReadReceiptTTL = %v, want 12h", keywords.ReadReceiptTTL)
		}
		if keywords.SERPAnalysisCacheNamespace != "serp-analysis" {
			t.Fatalf("SERPAnalysisCacheNamespace = %q, want serp-analysis", keywords.SERPAnalysisCacheNamespace)
		}
		if keywords.SERPReadsCacheNamespace != "serp-reads" {
			t.Fatalf("SERPReadsCacheNamespace = %q, want serp-reads", keywords.SERPReadsCacheNamespace)
		}
	})

	t.Run("consensus rank #10 in 2 reads strictly beats 1-read rank #1 outlier", func(t *testing.T) {
		reads := [][]keywords.SerpItem{
			{
				{
					Type:         "organic",
					RankGroup:    intPtr(1),
					RankAbsolute: intPtr(1),
					Title:        "Outlier Rank 1",
					URL:          "https://outlier.example.org/promo",
					Domain:       strPtr("outlier.example.org"),
					Description:  "Single-read outlier",
				},
				{
					Type:         "organic",
					RankGroup:    intPtr(10),
					RankAbsolute: intPtr(12),
					Title:        "Consensus Read 1",
					URL:          "https://consensus.example.com/guide",
					Domain:       strPtr("www.consensus.example.com"),
					Description:  "Consensus result read 1",
				},
			},
			{
				{
					Type:         "organic",
					RankGroup:    intPtr(10),
					RankAbsolute: intPtr(11),
					Title:        "Consensus Read 2",
					URL:          "https://consensus.example.com/guide-2",
					Domain:       strPtr("consensus.example.com"),
					Description:  "Consensus result read 2",
				},
			},
			{},
		}

		merged := keywords.MergeSerpReads(reads)
		if len(merged) != 2 {
			t.Fatalf("len(merged) = %d, want 2", len(merged))
		}

		first := merged[0]
		second := merged[1]
		if first.Domain == nil || !strings.Contains(*first.Domain, "consensus.example.com") {
			t.Fatalf("merged[0].Domain = %v, want consensus.example.com", first.Domain)
		}
		if first.SeenIn != 2 || first.BestPosition != 10 {
			t.Fatalf("merged[0] SeenIn=%d BestPosition=%d, want 2/10", first.SeenIn, first.BestPosition)
		}
		wantConsensusScore := 2.0 / 70.0
		if !approxEqual(first.Score, wantConsensusScore, 1e-12) {
			t.Fatalf("merged[0].Score = %.12f, want %.12f", first.Score, wantConsensusScore)
		}
		// Tie on BestPosition (both 10) keeps earliest read as representative item.
		if first.Title != "Consensus Read 1" {
			t.Fatalf("merged[0].Title = %q, want earliest-read tie winner %q", first.Title, "Consensus Read 1")
		}
		if first.Rank == nil || *first.Rank != 1 {
			t.Fatalf("merged[0].Rank = %v, want 1", first.Rank)
		}

		if second.Domain == nil || *second.Domain != "outlier.example.org" {
			t.Fatalf("merged[1].Domain = %v, want outlier.example.org", second.Domain)
		}
		if second.SeenIn != 1 || second.BestPosition != 1 {
			t.Fatalf("merged[1] SeenIn=%d BestPosition=%d, want 1/1", second.SeenIn, second.BestPosition)
		}
		wantOutlierScore := 1.0 / 61.0
		if !approxEqual(second.Score, wantOutlierScore, 1e-12) {
			t.Fatalf("merged[1].Score = %.12f, want %.12f", second.Score, wantOutlierScore)
		}
		if !(first.Score > second.Score) {
			t.Fatalf("expected consensus score (%v) > outlier score (%v)", first.Score, second.Score)
		}
		if second.Rank == nil || *second.Rank != 2 {
			t.Fatalf("merged[1].Rank = %v, want 2", second.Rank)
		}

		organic := keywords.ExtractOrganicItems(merged)
		if len(organic) != 2 || organic[0].Rank != 1 || organic[1].Rank != 2 {
			t.Fatalf("ExtractOrganicItems = %+v, want sequential ranks 1, 2", organic)
		}
	})

	t.Run("per-read deduplication keeps first occurrence only and picks smallest bestPos across reads", func(t *testing.T) {
		reads := [][]keywords.SerpItem{
			{
				{
					Type:      "organic",
					RankGroup: intPtr(4),
					Title:     "Dup First In Read 1",
					URL:       "https://dup.example.com/a",
					Domain:    strPtr("www.dup.example.com"),
				},
				{
					Type:      "organic",
					RankGroup: intPtr(6),
					Title:     "Dup Second In Read 1 (must be ignored)",
					URL:       "https://dup.example.com/b",
					Domain:    strPtr("dup.example.com"),
				},
			},
			{
				{
					Type:      "organic",
					RankGroup: intPtr(2),
					Title:     "Dup Best In Read 2",
					URL:       "https://dup.example.com/best",
					Domain:    strPtr("DUP.EXAMPLE.COM"),
				},
			},
		}

		merged := keywords.MergeSerpReads(reads)
		if len(merged) != 1 {
			t.Fatalf("len(merged) = %d, want 1", len(merged))
		}
		got := merged[0]
		if got.SeenIn != 2 {
			t.Fatalf("SeenIn = %d, want 2 (per-read dedup must ignore duplicate in read 1)", got.SeenIn)
		}
		if got.BestPosition != 2 {
			t.Fatalf("BestPosition = %d, want 2", got.BestPosition)
		}
		if got.Title != "Dup Best In Read 2" {
			t.Fatalf("Title = %q, want representative with smallest bestPos %q", got.Title, "Dup Best In Read 2")
		}
		wantScore := 1.0/64.0 + 1.0/62.0
		if !approxEqual(got.Score, wantScore, 1e-12) {
			t.Fatalf("Score = %.12f, want %.12f", got.Score, wantScore)
		}
	})

	t.Run("google goto redirect unwrap and non-http breadcrumb guard", func(t *testing.T) {
		unwrapped := keywords.UnwrapGoogleGotoItem(keywords.SerpItem{
			Type:       "organic",
			RankGroup:  intPtr(1),
			Title:      "Acme Guide",
			URL:        "https://www.google.com/goto?url=https%3A%2F%2Fwww.acme.example%2Fdocs%2Fguide",
			Domain:     strPtr("www.google.com"),
			Breadcrumb: "https://www.acme.example \u203a docs \u203a guide",
		})
		if unwrapped.Domain == nil || *unwrapped.Domain != "acme.example" {
			t.Fatalf("unwrapped.Domain = %v, want %q", unwrapped.Domain, "acme.example")
		}

		ukUnwrapped := keywords.UnwrapGoogleGotoItem(keywords.SerpItem{
			Type:       "organic",
			RankGroup:  intPtr(2),
			Title:      "Subdomain Docs",
			URL:        "https://google.co.uk/goto?u=123",
			Domain:     strPtr("google.co.uk"),
			Breadcrumb: "http://Docs.Beta.Example/start \u203a overview",
		})
		if ukUnwrapped.Domain == nil || *ukUnwrapped.Domain != "docs.beta.example" {
			t.Fatalf("ukUnwrapped.Domain = %v, want %q", ukUnwrapped.Domain, "docs.beta.example")
		}

		for _, tc := range []struct {
			name       string
			breadcrumb string
		}{
			{name: "missing scheme", breadcrumb: "acme.example \u203a docs"},
			{name: "javascript scheme", breadcrumb: "javascript:alert(1) \u203a bad"},
			{name: "empty breadcrumb", breadcrumb: ""},
			{name: "empty host", breadcrumb: "https:// \u203a docs"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := keywords.UnwrapGoogleGotoItem(keywords.SerpItem{
					Type:       "organic",
					RankGroup:  intPtr(3),
					Title:      "Fallback Title",
					URL:        "https://www.google.com/goto?url=opaque",
					Domain:     strPtr("google.com"),
					Breadcrumb: tc.breadcrumb,
				})
				if got.Domain != nil {
					t.Fatalf("Domain = %q, want nil (never credit google.com)", *got.Domain)
				}
			})
		}

		nonGoto := keywords.UnwrapGoogleGotoItem(keywords.SerpItem{
			Type:       "organic",
			RankGroup:  intPtr(1),
			Title:      "Google Search Docs",
			URL:        "https://www.google.com/search?q=crm",
			Domain:     strPtr("www.google.com"),
			Breadcrumb: "ignored",
		})
		if nonGoto.Domain == nil || *nonGoto.Domain != "www.google.com" {
			t.Fatalf("non-goto URL should remain untouched, got %v", nonGoto.Domain)
		}

		// End-to-end merge: two /goto reads for acme.example merge together (SeenIn == 2),
		// while a /goto with non-http breadcrumb never credits google.com.
		merged := keywords.MergeSerpReads([][]keywords.SerpItem{
			{
				{
					Type:       "organic",
					RankGroup:  intPtr(1),
					Title:      "Acme Guide",
					URL:        "https://www.google.com/goto?url=1",
					Domain:     strPtr("google.com"),
					Breadcrumb: "https://www.acme.example \u203a docs \u203a guide",
				},
				{
					Type:       "organic",
					RankGroup:  intPtr(2),
					Title:      "Unresolved Redirect",
					URL:        "https://www.google.com/goto?url=2",
					Domain:     strPtr("google.com"),
					Breadcrumb: "plain text breadcrumb",
				},
			},
			{
				{
					Type:       "organic",
					RankGroup:  intPtr(1),
					Title:      "Acme Guide",
					URL:        "https://www.google.com/goto?url=3",
					Domain:     strPtr("google.com"),
					Breadcrumb: "https://www.acme.example \u203a docs \u203a guide",
				},
			},
		})
		if len(merged) != 2 {
			t.Fatalf("len(merged) = %d, want 2", len(merged))
		}
		if merged[0].Domain == nil || *merged[0].Domain != "acme.example" || merged[0].SeenIn != 2 {
			t.Fatalf("merged[0] = %+v, want domain=acme.example seenIn=2", merged[0])
		}
		if merged[1].Domain != nil || merged[1].Title != "Unresolved Redirect" {
			t.Fatalf("merged[1] = %+v, want nil domain (not google.com)", merged[1])
		}
	})

	t.Run("organic rows appear first then non-organic features sorted deterministically", func(t *testing.T) {
		reads := [][]keywords.SerpItem{
			{
				{Type: "people_also_ask", RankGroup: intPtr(1), RankAbsolute: intPtr(5), Title: "People also ask"},
				{Type: "knowledge_graph", Title: "Knowledge Graph (no rank)"},
				{Type: "organic", RankGroup: intPtr(2), RankAbsolute: intPtr(3), Title: "Zeta", Domain: strPtr("zeta.example.com"), URL: "https://zeta.example.com/"},
				{Type: "featured_snippet", RankGroup: intPtr(1), RankAbsolute: intPtr(2), Title: "Featured Snippet", Domain: strPtr("snippet.example.org")},
				{Type: "organic", RankGroup: intPtr(2), RankAbsolute: intPtr(4), Title: "Alpha", Domain: strPtr("alpha.example.com"), URL: "https://alpha.example.com/"},
				{Type: "ai_overview", RankGroup: intPtr(1), RankAbsolute: intPtr(1), Title: "AI Overview"},
			},
		}

		merged := keywords.MergeSerpReads(reads)
		if len(merged) != 6 {
			t.Fatalf("len(merged) = %d, want 6", len(merged))
		}

		// Organic rows first; tie on Score/SeenIn/BestPosition breaks by mergeKey ASC (alpha before zeta).
		if merged[0].Type != "organic" || merged[0].Domain == nil || *merged[0].Domain != "alpha.example.com" {
			t.Fatalf("merged[0] = %+v, want organic alpha.example.com", merged[0])
		}
		if merged[0].Rank == nil || *merged[0].Rank != 1 {
			t.Fatalf("merged[0].Rank = %v, want 1", merged[0].Rank)
		}
		if merged[1].Type != "organic" || merged[1].Domain == nil || *merged[1].Domain != "zeta.example.com" {
			t.Fatalf("merged[1] = %+v, want organic zeta.example.com", merged[1])
		}
		if merged[1].Rank == nil || *merged[1].Rank != 2 {
			t.Fatalf("merged[1].Rank = %v, want 2", merged[1].Rank)
		}

		// Non-organic SERP features follow sorted by rank_absolute ASC (MaxInt last), tie mergeKey ASC.
		wantFeatureTypes := []string{"ai_overview", "featured_snippet", "people_also_ask", "knowledge_graph"}
		for i, wantType := range wantFeatureTypes {
			got := merged[2+i]
			if got.Type != wantType {
				t.Fatalf("merged[%d].Type = %q, want %q", 2+i, got.Type, wantType)
			}
			if got.Rank != nil {
				t.Fatalf("merged[%d].Rank = %v, want nil for non-organic feature", 2+i, *got.Rank)
			}
		}

		organic := keywords.ExtractOrganicItems(merged)
		if len(organic) != 2 {
			t.Fatalf("len(ExtractOrganicItems) = %d, want 2", len(organic))
		}
		if organic[0].Rank != 1 || *organic[0].Domain != "alpha.example.com" ||
			organic[1].Rank != 2 || *organic[1].Domain != "zeta.example.com" {
			t.Fatalf("unexpected organic items: %+v", organic)
		}
	})

	t.Run("empty reads return non-nil empty slices", func(t *testing.T) {
		if got := keywords.MergeSerpReads(nil); got == nil || len(got) != 0 {
			t.Fatalf("MergeSerpReads(nil) = %#v, want non-nil empty slice", got)
		}
		if got := keywords.ExtractOrganicItems(nil); got == nil || len(got) != 0 {
			t.Fatalf("ExtractOrganicItems(nil) = %#v, want non-nil empty slice", got)
		}
	})
}

func TestCheckSERP_TwoStageReceiptsFinalURLsAndDepthCache(t *testing.T) {
	t.Run("cold miss desktop final_urls=false uses golden cassettes, polls free, upgrades Stage-2, and caches repeat at $0", func(t *testing.T) {
		srv := dummyvendor.New(t)
		postCass := dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-post-200")
		getCass := dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-get-200")

		srv.Enqueue(postCass)
		// Round 0: all 3 tasks still pending (40602).
		for _, id := range []string{
			"01010101-0000-0000-0000-000000000201",
			"01010101-0000-0000-0000-000000000202",
			"01010101-0000-0000-0000-000000000203",
		} {
			srv.Enqueue(makeSerpTaskGetCassette(t, getCass, id, 40602, "Task In Queue.", nil))
		}
		// Round 1 (after 3s sleep): all 3 tasks complete using golden response structure.
		srv.Enqueue(getCass)
		srv.Enqueue(makeSerpTaskGetCassette(t, getCass, "01010101-0000-0000-0000-000000000202", 0, "", nil))
		srv.Enqueue(makeSerpTaskGetCassette(t, getCass, "01010101-0000-0000-0000-000000000203", 0, "", nil))

		h := newTestSERPHarness(t, srv.URL(), nil)

		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "B2B CRM Software",
		})
		if err != nil {
			t.Fatalf("CheckSERP cold miss failed: %v", err)
		}
		if res.Status != "completed" || res.CacheHit {
			t.Fatalf("res = %+v, want status=completed cache_hit=false", res)
		}
		if res.RequestedKeyword != "b2b crm software" || res.Depth != 10 {
			t.Fatalf("keyword/depth = %q/%d, want b2b crm software/10", res.RequestedKeyword, res.Depth)
		}
		// IncludeFeatures defaults to false, so Items contains only the 3 organic items.
		if len(res.OrganicItems) != 3 || len(res.Items) != 3 {
			t.Fatalf("len(OrganicItems)=%d len(Items)=%d, want 3/3", len(res.OrganicItems), len(res.Items))
		}
		if res.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("OrganicItems[0].SeenIn = %d, want 3", res.OrganicItems[0].SeenIn)
		}

		// Verify posted body had 3 identical desktop/windows/priority=2 tasks.
		calls := srv.Calls()
		if len(calls) != 7 {
			t.Fatalf("len(calls) = %d, want 7 (1 post + 3 pending get + 3 completed get)", len(calls))
		}
		var posted []map[string]any
		if err := json.Unmarshal(calls[0].Body, &posted); err != nil {
			t.Fatalf("unmarshal task_post body: %v", err)
		}
		if len(posted) != 3 {
			t.Fatalf("len(posted) = %d, want 3", len(posted))
		}
		for i, task := range posted {
			if task["keyword"] != "b2b crm software" || task["device"] != "desktop" || task["os"] != "windows" {
				t.Fatalf("posted[%d] = %+v, want desktop/windows b2b crm software", i, task)
			}
			if prio, ok := task["priority"].(float64); !ok || int(prio) != 2 {
				t.Fatalf("posted[%d].priority = %v, want 2", i, task["priority"])
			}
			if depth, ok := task["depth"].(float64); !ok || int(depth) != 10 {
				t.Fatalf("posted[%d].depth = %v, want 10", i, task["depth"])
			}
		}
		if h.clock.SleepCalls() != 1 || h.clock.TotalSlept() != 3*time.Second {
			t.Fatalf("sleep calls=%d total=%v, want 1 / 3s", h.clock.SleepCalls(), h.clock.TotalSlept())
		}

		// Repeat call with IncludeFeatures=true hits serp-analysis cache with 0 upstream calls and returns features too.
		cachedRes, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:       h.project.ID,
			Keyword:         "b2b crm software",
			IncludeFeatures: true,
		})
		if err != nil {
			t.Fatalf("CheckSERP cache hit failed: %v", err)
		}
		if !cachedRes.CacheHit || cachedRes.Status != "completed" {
			t.Fatalf("cachedRes = %+v, want cache_hit=true completed", cachedRes)
		}
		if len(cachedRes.OrganicItems) != 3 || len(cachedRes.Items) != 5 {
			t.Fatalf("cachedRes len(OrganicItems)=%d len(Items)=%d, want 3/5 (incl. ai_overview & people_also_ask)", len(cachedRes.OrganicItems), len(cachedRes.Items))
		}

		// D1: EstimateOnly on cache hit calls BudgetGuard.CheckBudget(..., 0) -> EstimateOnlyError with EstimatedUSD == 0.
		_, estErr := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:    h.project.ID,
			Keyword:      "b2b crm software",
			EstimateOnly: true,
		})
		var estOnly *external.EstimateOnlyError
		if !errors.As(estErr, &estOnly) {
			t.Fatalf("EstimateOnly on cache hit err = %v, want *external.EstimateOnlyError", estErr)
		}
		if estOnly.Estimate.EstimatedUSD != 0 {
			t.Fatalf("EstimateOnly cache hit EstimatedUSD = %v, want 0", estOnly.Estimate.EstimatedUSD)
		}

		srv.AssertPositiveCallBudget(t, 7)
	})

	t.Run("final_urls=true omits priority, persists Stage-1 receipt, replays 1 free poll per task, and upgrades", func(t *testing.T) {
		var (
			mu          sync.Mutex
			postBodies  [][]map[string]any
			getCountMap = map[string]int{}
			ready       atomic.Bool
		)

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				var tasks []map[string]any
				_ = json.Unmarshal(raw, &tasks)
				mu.Lock()
				postBodies = append(postBodies, tasks)
				mu.Unlock()
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": "fu-task-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
					{"id": "fu-task-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
					{"id": "fu-task-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
				}, 0.0018))

			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				mu.Lock()
				getCountMap[id]++
				mu.Unlock()
				if !ready.Load() {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{
						"type":          "organic",
						"rank_group":    1,
						"rank_absolute": 1,
						"domain":        "final-target.example.com",
						"title":         "Final Target",
						"url":           "https://final-target.example.com/landing",
						"description":   "Unwrapped final URL result.",
					},
				}))

			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Cold miss with final_urls=true: posts 3 tasks WITHOUT priority, returns processing immediately, 0 task_get calls.
		res1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "enterprise observability",
			FinalURLs: true,
		})
		if err != nil {
			t.Fatalf("Call 1 failed: %v", err)
		}
		if res1.Status != "processing" || res1.Code != "SERP_PROCESSING" || strings.TrimSpace(res1.Message) == "" {
			t.Fatalf("Call 1 = %+v, want status=processing code=SERP_PROCESSING", res1)
		}
		mu.Lock()
		if len(postBodies) != 1 || len(postBodies[0]) != 3 {
			mu.Unlock()
			t.Fatalf("postBodies = %+v, want 1 post of 3 tasks", postBodies)
		}
		for i, task := range postBodies[0] {
			if _, hasPriority := task["priority"]; hasPriority {
				mu.Unlock()
				t.Fatalf("final_urls=true task[%d] unexpectedly included priority: %+v", i, task)
			}
			if task["os"] != "windows" {
				mu.Unlock()
				t.Fatalf("task[%d].os = %v, want windows", i, task["os"])
			}
		}
		if len(getCountMap) != 0 {
			mu.Unlock()
			t.Fatalf("expected 0 task_get calls on cold final_urls=true, got %+v", getCountMap)
		}
		mu.Unlock()

		// D1: EstimateOnly while Stage-1 receipt is pending returns EstimatedUSD == 0 (free replay!).
		_, estErr := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:    h.project.ID,
			Keyword:      "enterprise observability",
			FinalURLs:    true,
			EstimateOnly: true,
		})
		var estOnly *external.EstimateOnlyError
		if !errors.As(estErr, &estOnly) || estOnly.Estimate.EstimatedUSD != 0 {
			t.Fatalf("EstimateOnly on Stage-1 receipt = %v, want *EstimateOnlyError($0)", estErr)
		}

		// Call 2 (still pending): replay=true issues EXACTLY 1 free FetchTaskResult per taskId, 0 sleeps, 0 duplicate posts!
		res2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "enterprise observability",
			FinalURLs: true,
		})
		if err != nil {
			t.Fatalf("Call 2 replay failed: %v", err)
		}
		if res2.Status != "processing" || res2.Code != "SERP_PROCESSING" {
			t.Fatalf("Call 2 = %+v, want processing", res2)
		}
		if h.clock.SleepCalls() != 0 {
			t.Fatalf("replay must not sleep/loop, SleepCalls = %d", h.clock.SleepCalls())
		}
		mu.Lock()
		if len(postBodies) != 1 {
			mu.Unlock()
			t.Fatalf("replay must NOT post duplicate paid tasks, len(postBodies) = %d", len(postBodies))
		}
		for _, id := range []string{"fu-task-1", "fu-task-2", "fu-task-3"} {
			if getCountMap[id] != 1 {
				mu.Unlock()
				t.Fatalf("replay getCountMap[%s] = %d, want exactly 1", id, getCountMap[id])
			}
		}
		mu.Unlock()

		// Call 3 (now ready): single free poll per task upgrades Stage-1 receipt -> Stage-2 value.
		ready.Store(true)
		res3, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "enterprise observability",
			FinalURLs: true,
		})
		if err != nil {
			t.Fatalf("Call 3 replay completion failed: %v", err)
		}
		if res3.Status != "completed" || res3.CacheHit || len(res3.OrganicItems) != 1 || res3.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("Call 3 = %+v, want completed cache_hit=false 1 organic seen_in=3", res3)
		}

		// Call 4: Stage-2 cache hit (0 additional upstream calls).
		res4, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "enterprise observability",
			FinalURLs: true,
		})
		if err != nil {
			t.Fatalf("Call 4 cache hit failed: %v", err)
		}
		if !res4.CacheHit || res4.Status != "completed" || len(res4.OrganicItems) != 1 {
			t.Fatalf("Call 4 = %+v, want cache_hit=true completed", res4)
		}
		mu.Lock()
		if len(postBodies) != 1 || getCountMap["fu-task-1"] != 2 {
			mu.Unlock()
			t.Fatalf("unexpected upstream call counts after Stage-2 hit: posts=%d gets=%+v", len(postBodies), getCountMap)
		}
		mu.Unlock()

		// Verify final_urls=true NEVER polluted desktop serp-analysis cache:
		// EstimateOnly for desktop final_urls=false must still be a cold miss (> $0).
		_, desktopEstErr := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:    h.project.ID,
			Keyword:      "enterprise observability",
			FinalURLs:    false,
			EstimateOnly: true,
		})
		var desktopEst *external.EstimateOnlyError
		if !errors.As(desktopEstErr, &desktopEst) || !approxEqual(desktopEst.Estimate.EstimatedUSD, 0.0036, 1e-9) {
			t.Fatalf("desktop final_urls=false estimate = %v, want $0.0036 cold miss (isolated from final_urls=true)", desktopEstErr)
		}
	})

	t.Run("40501 No Search Results across all 3 reads deletes Stage-1 receipt and returns no_organic_results", func(t *testing.T) {
		var postCalls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("empty-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("empty-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("empty-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40501, "No Search Results.", nil))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "zzznonexistentb2bquery999",
		})
		if err != nil {
			t.Fatalf("CheckSERP 40501 failed: %v", err)
		}
		if res.Status != "completed" || res.Reason != "no_organic_results" || len(res.Items) != 0 || len(res.OrganicItems) != 0 {
			t.Fatalf("res = %+v, want completed + no_organic_results + empty items", res)
		}

		// Stage-1 receipt must have been deleted, so a retry posts fresh tasks instead of replaying dead IDs.
		_, err = h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "zzznonexistentb2bquery999",
		})
		if err != nil {
			t.Fatalf("second CheckSERP failed: %v", err)
		}
		if got := postCalls.Load(); got != 2 {
			t.Fatalf("postCalls = %d, want 2 (Stage-1 receipt must be deleted when all 3 reads return 40501)", got)
		}
	})

	t.Run("cached depth=100 in serp-analysis serves depth=10 at $0 cost; mobile bypasses serp-analysis with android OS", func(t *testing.T) {
		var (
			mu          sync.Mutex
			postedTasks [][]map[string]any
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				var tasks []map[string]any
				_ = json.Unmarshal(raw, &tasks)
				mu.Lock()
				idx := len(postedTasks) + 1
				postedTasks = append(postedTasks, tasks)
				mu.Unlock()
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("depth-%d-1", idx), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("depth-%d-2", idx), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("depth-%d-3", idx), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				domainName := "desktop-top100.example.com"
				if strings.HasPrefix(id, "depth-2-") {
					domainName = "mobile-top10.example.org"
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{
						"type":          "organic",
						"rank_group":    1,
						"rank_absolute": 1,
						"domain":        domainName,
						"title":         "Result " + domainName,
						"url":           "https://" + domainName + "/",
					},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Step 1: Populate desktop depth=100 snapshot.
		deepRes, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cloud data warehouse",
			Depth:     100,
		})
		if err != nil {
			t.Fatalf("depth=100 failed: %v", err)
		}
		if deepRes.Status != "completed" || deepRes.CacheHit || deepRes.Depth != 100 {
			t.Fatalf("deepRes = %+v, want completed depth=100 cache_hit=false", deepRes)
		}

		// Step 2: Request desktop depth=10 -> served from depth=100 serp-analysis cache at $0 cost!
		shallowRes, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cloud data warehouse",
			Depth:     10,
		})
		if err != nil {
			t.Fatalf("depth=10 from depth=100 cache failed: %v", err)
		}
		if !shallowRes.CacheHit || shallowRes.Status != "completed" || len(shallowRes.OrganicItems) != 1 || *shallowRes.OrganicItems[0].Domain != "desktop-top100.example.com" {
			t.Fatalf("shallowRes = %+v, want cache_hit=true with desktop-top100.example.com", shallowRes)
		}

		// Step 3: Mobile depth=10 MUST bypass serp-analysis, post with device="mobile", os="android", priority=2,
		// and NEVER overwrite desktop serp-analysis!
		mobileRes, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cloud data warehouse",
			Depth:     10,
			Device:    "mobile",
		})
		if err != nil {
			t.Fatalf("mobile CheckSERP failed: %v", err)
		}
		if mobileRes.CacheHit || len(mobileRes.OrganicItems) != 1 || *mobileRes.OrganicItems[0].Domain != "mobile-top10.example.org" {
			t.Fatalf("mobileRes = %+v, want fresh mobile-top10.example.org", mobileRes)
		}

		mu.Lock()
		if len(postedTasks) != 2 {
			mu.Unlock()
			t.Fatalf("len(postedTasks) = %d, want 2 (desktop-100 and mobile-10)", len(postedTasks))
		}
		if postedTasks[1][0]["device"] != "mobile" || postedTasks[1][0]["os"] != "android" {
			mu.Unlock()
			t.Fatalf("mobile posted task = %+v, want device=mobile os=android", postedTasks[1][0])
		}
		mu.Unlock()

		// Step 4: Desktop depth=10 STILL serves desktop-top100.example.com from serp-analysis (untouched by mobile!).
		stillDesktop, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cloud data warehouse",
			Depth:     10,
		})
		if err != nil {
			t.Fatalf("desktop re-check failed: %v", err)
		}
		if !stillDesktop.CacheHit || *stillDesktop.OrganicItems[0].Domain != "desktop-top100.example.com" {
			t.Fatalf("desktop serp-analysis was polluted by mobile: %+v", stillDesktop)
		}
	})

	t.Run("location_name validation rejects unknown location at $0 cost and omits location_code when valid", func(t *testing.T) {
		var postBody []map[string]any
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/serp/google/locations/us":
				cass := dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200")
				writeJSONResponse(w, http.StatusOK, cass.Response.Body)
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &postBody)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": "loc-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "loc-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "loc-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "sf-saas.example.com", "title": "SF SaaS", "url": "https://sf-saas.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Invalid location fails with ErrUnknownLocation at 0 paid calls.
		_, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:    h.project.ID,
			Keyword:      "managed soc services",
			LocationName: "San Francisco, CA",
		})
		if !errors.Is(err, domain.ErrUnknownLocation) {
			t.Fatalf("unknown location err = %v, want domain.ErrUnknownLocation", err)
		}
		if len(postBody) != 0 {
			t.Fatalf("expected 0 paid posts on unknown location, got %d", len(postBody))
		}

		// Valid location succeeds and sends location_name without location_code.
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:    h.project.ID,
			Keyword:      "managed soc services",
			LocationName: "San Francisco,California,United States",
		})
		if err != nil {
			t.Fatalf("valid location CheckSERP failed: %v", err)
		}
		if res.Status != "completed" || len(res.OrganicItems) != 1 {
			t.Fatalf("res = %+v, want completed with 1 organic item", res)
		}
		if len(postBody) != 3 {
			t.Fatalf("len(postBody) = %d, want 3", len(postBody))
		}
		if postBody[0]["location_name"] != "San Francisco,California,United States" {
			t.Fatalf("location_name = %v, want San Francisco,California,United States", postBody[0]["location_name"])
		}
		if _, hasLocCode := postBody[0]["location_code"]; hasLocCode {
			t.Fatalf("expected location_code to be omitted when location_name is set: %+v", postBody[0])
		}
	})

	t.Run("partial completion on !final_urls returns partial items without upgrading receipt or writing serp-analysis", func(t *testing.T) {
		var (
			postCalls atomic.Int32
			release23 atomic.Bool
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": "part-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "part-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "part-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				if id != "part-1" && !release23.Load() {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "partial.example.com", "title": "Partial", "url": "https://partial.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Call 1: task 1 completes, tasks 2 & 3 stay pending past 40s deadline -> returns partial result (SeenIn == 1),
		// keeps Stage-1 receipt un-upgraded, does NOT pollute serp-analysis.
		res1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "api gateway comparison",
		})
		if err != nil {
			t.Fatalf("Call 1 partial failed: %v", err)
		}
		if res1.Status != "completed" || len(res1.OrganicItems) != 1 || res1.OrganicItems[0].SeenIn != 1 {
			t.Fatalf("Call 1 = %+v, want completed with partial SeenIn=1", res1)
		}

		// Call 2: now tasks 2 & 3 finish -> replays free from Stage-1 receipt (still only 1 task_post!), upgrades to SeenIn=3!
		release23.Store(true)
		res2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "api gateway comparison",
		})
		if err != nil {
			t.Fatalf("Call 2 replay failed: %v", err)
		}
		if res2.Status != "completed" || res2.CacheHit || len(res2.OrganicItems) != 1 || res2.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("Call 2 = %+v, want completed cache_hit=false SeenIn=3", res2)
		}
		if postCalls.Load() != 1 {
			t.Fatalf("postCalls = %d, want 1 (partial completion must preserve Stage-1 receipt for free replay)", postCalls.Load())
		}
	})

	t.Run("EstimateOnly search operator 5x multiplier and MaxCostUSD refusal abort at 0 calls", func(t *testing.T) {
		var calls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		_, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:    h.project.ID,
			Keyword:      "site:example.com b2b crm",
			Depth:        10,
			EstimateOnly: true,
		})
		var estErr *external.EstimateOnlyError
		if !errors.As(err, &estErr) {
			t.Fatalf("err = %v, want *external.EstimateOnlyError", err)
		}
		// 3 * 2 * 0.0006 * 5 = 0.018
		if !approxEqual(estErr.Estimate.EstimatedUSD, 0.018, 1e-9) {
			t.Fatalf("EstimatedUSD = %v, want 0.018", estErr.Estimate.EstimatedUSD)
		}

		_, err = h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID:  h.project.ID,
			Keyword:    "b2b crm software",
			Depth:      10,
			MaxCostUSD: float64Ptr(0.001),
		})
		if !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("MaxCostUSD err = %v, want domain.ErrBudgetExceeded", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("calls = %d, want 0", calls.Load())
		}
	})
}

func TestReadMergedSERPs_SharedDeadlineNoEvictionAndReceiptInvalidation(t *testing.T) {
	t.Run("validation rejects nil/unknown project, 0 queries, >10 queries, invalid depth, and invalid device", func(t *testing.T) {
		h := newTestSERPHarness(t, "http://127.0.0.1:1", nil)

		if _, err := h.svc.ReadMergedSERPs(context.Background(), uuid.Nil, []string{"crm"}, keywords.SerpReadOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("nil project err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), uuid.New(), []string{"crm"}, keywords.SerpReadOptions{}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing project err = %v, want ErrNotFound", err)
		}
		if _, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{ProjectID: h.project.ID, Keyword: "  "}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("blank keyword CheckSERP err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{ProjectID: h.project.ID, Keyword: "crm", Depth: 20}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("depth=20 CheckSERP err = %v, want ErrValidation (must be 10 or 100)", err)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, nil, keywords.SerpReadOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("empty queries err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"   "}, keywords.SerpReadOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("blank query err = %v, want ErrValidation", err)
		}

		eleven := make([]string, 11)
		for i := range eleven {
			eleven[i] = fmt.Sprintf("b2b query %d", i+1)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, eleven, keywords.SerpReadOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("11 queries err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"crm"}, keywords.SerpReadOptions{Depth: 15}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("depth=15 err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"crm"}, keywords.SerpReadOptions{Depth: 200}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("depth=200 err = %v, want ErrValidation", err)
		}
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"crm"}, keywords.SerpReadOptions{Device: "tablet"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("device=tablet err = %v, want ErrValidation", err)
		}
	})

	t.Run("10-query batch shares ONE 40s deadline, never holds HTTP semaphores across 3s sleeps, and isolates per-query failures", func(t *testing.T) {
		var (
			mu             sync.Mutex
			taskToQuery    = map[string]string{}
			queryPollCount = map[string]int{}
			postCountByKW  = map[string]int{}
			nextTaskSeq    int
		)

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/appendix/user_data":
				cass := dummyvendor.Load(t, "dataforseo_v3", "user-data-200")
				writeJSONResponse(w, http.StatusOK, cass.Response.Body)

			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				var tasks []map[string]any
				_ = json.Unmarshal(raw, &tasks)
				kw, _ := tasks[0]["keyword"].(string)

				mu.Lock()
				postCountByKW[kw]++
				respTasks := make([]map[string]any, 0, len(tasks))
				for i := range tasks {
					nextTaskSeq++
					id := fmt.Sprintf("batch-task-%03d-%d", nextTaskSeq, i)
					taskToQuery[id] = kw
					respTasks = append(respTasks, map[string]any{
						"id":             id,
						"status_code":    20100,
						"status_message": "Task Created.",
						"cost":           0.0012,
					})
				}
				mu.Unlock()
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope(respTasks, 0.0036))

			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				mu.Lock()
				kw := taskToQuery[id]
				queryPollCount[kw]++
				polls := queryPollCount[kw]
				mu.Unlock()

				switch kw {
				case "q1-fast", "q2-fast", "q3-fast":
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": kw + ".example.com", "title": kw, "url": "https://" + kw + ".example.com/"},
					}))
				case "q4-delayed", "q5-delayed", "q6-delayed":
					// Ready after round 2 (3 tasks * 2 pending rounds = 6 polls).
					if polls <= 6 {
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
						return
					}
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": kw + ".example.org", "title": kw, "url": "https://" + kw + ".example.org/"},
					}))
				case "q7-slow-timeout", "q8-slow-timeout":
					// Never finishes before shared 40s deadline.
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
				case "q9-all-fail":
					// All 3 reads fail permanently on first batch; succeed on retry after receipt deletion!
					mu.Lock()
					attempt := postCountByKW[kw]
					mu.Unlock()
					if attempt == 1 {
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40402, "Task Not Found.", nil))
						return
					}
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "recovered.example.net", "title": "Recovered", "url": "https://recovered.example.net/"},
					}))
				case "q10-empty-40501":
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40501, "No Search Results.", nil))
				default:
					http.NotFound(w, r)
				}

			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		var sleepProbeCount atomic.Int32
		sleepHook := func(ctx context.Context, d time.Duration, clk *fakeclock.Clock, dfs *external.DataForSEOClient) error {
			if d != keywords.ReadPollInterval {
				t.Errorf("sleep duration = %v, want %v", d, keywords.ReadPollInterval)
			}
			// Prove ProductFreeAux (concurrency=1!) is NOT held across the 3s poll sleep.
			probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := dfs.FetchUserData(probeCtx); err != nil {
				t.Errorf("semaphore probe inside Sleep failed (HTTP semaphore held across poll sleep!): %v", err)
			}
			sleepProbeCount.Add(1)
			return clk.Sleep(ctx, d)
		}

		// Constrain ProductFreeAux and ProductSERP to 1 slot to strictly prove semaphores are released before Sleep.
		h := newTestSERPHarness(
			t,
			ts.URL,
			sleepHook,
			external.WithProductConcurrency(external.ProductFreeAux, 1),
			external.WithProductConcurrency(external.ProductSERP, 1),
		)

		queries := []string{
			"q1-fast", "q2-fast", "q3-fast",
			"q4-delayed", "q5-delayed", "q6-delayed",
			"q7-slow-timeout", "q8-slow-timeout",
			"q9-all-fail", "q10-empty-40501",
		}

		outcomes, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, queries, keywords.SerpReadOptions{
			Depth: 10,
		})
		if err != nil {
			t.Fatalf("ReadMergedSERPs batch failed: %v", err)
		}
		if len(outcomes) != 10 {
			t.Fatalf("len(outcomes) = %d, want 10", len(outcomes))
		}

		// Shared 40s deadline: total slept MUST be <= 40s (13 * 3s = 39s), NEVER 10 * 40s.
		if slept := h.clock.TotalSlept(); slept <= 0 || slept > keywords.ReadCollectTimeout {
			t.Fatalf("TotalSlept = %v, want (0, %v] (single shared 40s deadline)", slept, keywords.ReadCollectTimeout)
		}
		if probes := sleepProbeCount.Load(); probes == 0 || int(probes) != h.clock.SleepCalls() {
			t.Fatalf("sleepProbeCount = %d, SleepCalls = %d, want equal > 0", probes, h.clock.SleepCalls())
		}

		for _, kw := range []string{"q1-fast", "q2-fast", "q3-fast", "q4-delayed", "q5-delayed", "q6-delayed"} {
			o := outcomes[kw]
			if !o.OK || o.Status != "completed" || o.Err != nil || len(o.OrganicItems) != 1 {
				t.Fatalf("outcome[%s] = %+v, want OK completed with 1 organic item", kw, o)
			}
		}
		for _, kw := range []string{"q7-slow-timeout", "q8-slow-timeout"} {
			o := outcomes[kw]
			if !o.OK || o.Status != "processing" || o.Err != nil {
				t.Fatalf("outcome[%s] = %+v, want OK processing", kw, o)
			}
		}
		// Partial failure isolation: q9 failed cleanly without aborting sibling queries.
		q9 := outcomes["q9-all-fail"]
		if q9.OK || q9.Status != "failed" || !errors.Is(q9.Err, domain.ErrExternalUnavailable) {
			t.Fatalf("outcome[q9-all-fail] = %+v, want OK=false status=failed Err=ErrExternalUnavailable", q9)
		}
		// Empty 40501 completed with no_organic_results.
		q10 := outcomes["q10-empty-40501"]
		if !q10.OK || q10.Status != "completed" || q10.Err != nil || q10.Reason != "no_organic_results" || len(q10.Items) != 0 {
			t.Fatalf("outcome[q10-empty-40501] = %+v, want OK completed no_organic_results", q10)
		}

		// Verify q9's dead Stage-1 receipt was deleted via filecache.Delete so retry posts fresh tasks and recovers!
		retryOutcomes, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"q9-all-fail"}, keywords.SerpReadOptions{
			Depth: 10,
		})
		if err != nil {
			t.Fatalf("retry ReadMergedSERPs failed: %v", err)
		}
		if r9 := retryOutcomes["q9-all-fail"]; !r9.OK || r9.Status != "completed" || len(r9.OrganicItems) != 1 || *r9.OrganicItems[0].Domain != "recovered.example.net" {
			t.Fatalf("retry outcome[q9-all-fail] = %+v, want recovered.example.net", r9)
		}
		mu.Lock()
		q9Posts := postCountByKW["q9-all-fail"]
		mu.Unlock()
		if q9Posts != 2 {
			t.Fatalf("postCountByKW[q9-all-fail] = %d, want 2 (receipt invalidated on failure)", q9Posts)
		}
	})

	t.Run("empty depth=100 fetch NEVER evicts populated depth=10 serp-analysis cache", func(t *testing.T) {
		var (
			mu          sync.Mutex
			taskDepth   = map[string]int{}
			postCounter int
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				var tasks []map[string]any
				_ = json.Unmarshal(raw, &tasks)
				d := int(tasks[0]["depth"].(float64))
				mu.Lock()
				postCounter++
				n := postCounter
				ids := []string{fmt.Sprintf("ev-%d-1", n), fmt.Sprintf("ev-%d-2", n), fmt.Sprintf("ev-%d-3", n)}
				for _, id := range ids {
					taskDepth[id] = d
				}
				mu.Unlock()
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": ids[0], "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": ids[1], "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": ids[2], "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))

			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				mu.Lock()
				d := taskDepth[id]
				mu.Unlock()
				if d == 100 {
					// Deep fetch comes back completely empty (40501 No Search Results).
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40501, "No Search Results.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "shallow-1.example.com", "title": "Shallow 1", "url": "https://shallow-1.example.com/"},
					{"type": "organic", "rank_group": 2, "rank_absolute": 2, "domain": "shallow-2.example.org", "title": "Shallow 2", "url": "https://shallow-2.example.org/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Step 1: Populate depth=10 serp-analysis cache with 2 organic items.
		shallow1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "zero trust security",
			Depth:     10,
		})
		if err != nil {
			t.Fatalf("depth=10 populate failed: %v", err)
		}
		if len(shallow1.OrganicItems) != 2 || shallow1.CacheHit {
			t.Fatalf("shallow1 = %+v, want 2 organic items fresh", shallow1)
		}

		// Step 2: Request depth=100 -> upstream returns empty 40501 across all 3 reads.
		deepEmpty, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "zero trust security",
			Depth:     100,
		})
		if err != nil {
			t.Fatalf("depth=100 empty failed: %v", err)
		}
		if deepEmpty.Status != "completed" || len(deepEmpty.Items) != 0 || deepEmpty.Reason != "no_organic_results" {
			t.Fatalf("deepEmpty = %+v, want completed empty no_organic_results", deepEmpty)
		}

		// Step 3: Request depth=10 again -> MUST STILL HIT the populated depth=10 serp-analysis entry at 0 upstream calls!
		mu.Lock()
		postsBefore := postCounter
		mu.Unlock()
		shallow2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "zero trust security",
			Depth:     10,
		})
		if err != nil {
			t.Fatalf("depth=10 after empty depth=100 failed: %v", err)
		}
		if !shallow2.CacheHit || len(shallow2.OrganicItems) != 2 || *shallow2.OrganicItems[0].Domain != "shallow-1.example.com" {
			t.Fatalf("shallow2 = %+v, want CacheHit=true with preserved 2 organic items", shallow2)
		}
		mu.Lock()
		postsAfter := postCounter
		mu.Unlock()
		if postsAfter != postsBefore {
			t.Fatalf("expected 0 new upstream posts on preserved depth=10 cache hit, got %d", postsAfter-postsBefore)
		}
	})

	t.Run("CheckSERP returns ErrExternalUnavailable when all 3 reads fail and deletes dead receipt", func(t *testing.T) {
		var postCalls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("fail-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("fail-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("fail-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				if strings.HasPrefix(id, "fail-1-") {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40402, "Task Not Found.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "fresh-retry.example.com", "title": "Fresh", "url": "https://fresh-retry.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		_, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "data pipeline orchestration",
		})
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("CheckSERP all-fail err = %v, want domain.ErrExternalUnavailable", err)
		}

		// Retry must post fresh tasks (dead receipt deleted!) and succeed.
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "data pipeline orchestration",
		})
		if err != nil {
			t.Fatalf("CheckSERP retry after failure failed: %v", err)
		}
		if res.Status != "completed" || len(res.OrganicItems) != 1 || *res.OrganicItems[0].Domain != "fresh-retry.example.com" {
			t.Fatalf("retry res = %+v, want fresh-retry.example.com", res)
		}
		if postCalls.Load() != 2 {
			t.Fatalf("postCalls = %d, want 2", postCalls.Load())
		}
	})

	t.Run("final_urls=true partial replay stays processing until all 3 tasks finish", func(t *testing.T) {
		var (
			postCalls atomic.Int32
			allDone   atomic.Bool
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": "fup-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
					{"id": "fup-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
					{"id": "fup-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
				}, 0.0018))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				if id != "fup-1" && !allDone.Load() {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "fup.example.com", "title": "FUP", "url": "https://fup.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Cold miss -> processing.
		res1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "saas billing software",
			FinalURLs: true,
		})
		if err != nil || res1.Status != "processing" {
			t.Fatalf("Call 1 = %+v, err=%v; want processing", res1, err)
		}

		// Replay with only 1 of 3 tasks ready -> Spec §4.4.B.4 requires status="processing" WITHOUT upgrading!
		res2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "saas billing software",
			FinalURLs: true,
		})
		if err != nil || res2.Status != "processing" || len(res2.Items) != 0 {
			t.Fatalf("Call 2 partial final_urls replay = %+v, err=%v; want processing with empty items", res2, err)
		}

		// All 3 ready -> replay completes and upgrades Stage-2.
		allDone.Store(true)
		res3, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "saas billing software",
			FinalURLs: true,
		})
		if err != nil || res3.Status != "completed" || len(res3.OrganicItems) != 1 || res3.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("Call 3 = %+v, err=%v; want completed SeenIn=3", res3, err)
		}
		if postCalls.Load() != 1 {
			t.Fatalf("postCalls = %d, want 1", postCalls.Load())
		}
	})

	t.Run("mixed batch EstimateOnly bills only cold misses and auth 401 aborts upfront", func(t *testing.T) {
		var (
			mu          sync.Mutex
			postedKWs   []string
			forceAuth41 atomic.Bool
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if forceAuth41.Load() {
				http.Error(w, `{"status_code":40100,"status_message":"Unauthorized"}`, http.StatusUnauthorized)
				return
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				var tasks []map[string]any
				_ = json.Unmarshal(raw, &tasks)
				kw, _ := tasks[0]["keyword"].(string)
				mu.Lock()
				postedKWs = append(postedKWs, kw)
				idx := len(postedKWs)
				mu.Unlock()
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("mix-%d-1", idx), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("mix-%d-2", idx), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("mix-%d-3", idx), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": id + ".example.com", "title": id, "url": "https://" + id + ".example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Pre-populate Stage-2 cache for "cached-kw".
		if _, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"cached-kw"}, keywords.SerpReadOptions{Depth: 10}); err != nil {
			t.Fatalf("seed cached-kw failed: %v", err)
		}

		// EstimateOnly across [cached-kw, cold-kw] must estimate ONLY 1 cold miss ($0.0036).
		_, err := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"cached-kw", "cold-kw"}, keywords.SerpReadOptions{
			Depth:        10,
			EstimateOnly: true,
		})
		var estOnly *external.EstimateOnlyError
		if !errors.As(err, &estOnly) || !approxEqual(estOnly.Estimate.EstimatedUSD, 0.0036, 1e-9) {
			t.Fatalf("mixed EstimateOnly err = %v, want *EstimateOnlyError($0.0036)", err)
		}

		// Auth 401 on all-cold batch bubbles ErrExternalAuth directly.
		forceAuth41.Store(true)
		_, authErr := h.svc.ReadMergedSERPs(context.Background(), h.project.ID, []string{"cold-auth-1", "cold-auth-2"}, keywords.SerpReadOptions{
			Depth: 10,
		})
		if !errors.Is(authErr, domain.ErrExternalAuth) {
			t.Fatalf("auth 401 err = %v, want domain.ErrExternalAuth", authErr)
		}
	})

	t.Run("partial task_post acceptance with empty accepted reads returns ErrExternalUnavailable and deletes receipt", func(t *testing.T) {
		var postCalls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				if n == 1 {
					// 2 accepted + 1 rejected (50000).
					writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
						{"id": "pt-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "pt-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "pt-3", "status_code": 50000, "status_message": "Internal Error.", "cost": 0},
					}, 0.0024))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": "pt2-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "pt2-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": "pt2-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				if strings.HasPrefix(id, "pt-") {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40501, "No Search Results.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "recovered2.example.com", "title": "Recovered 2", "url": "https://recovered2.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// 1 task rejected during task_post + 2 accepted tasks returned empty 40501 -> must NOT falsely claim no_organic_results;
		// must delete receipt and return ErrExternalUnavailable!
		_, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "partial post recovery",
		})
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("partial post + empty err = %v, want domain.ErrExternalUnavailable", err)
		}

		// Retry must post fresh tasks and succeed.
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "partial post recovery",
		})
		if err != nil || res.Status != "completed" || len(res.OrganicItems) != 1 {
			t.Fatalf("retry res = %+v, err=%v; want completed", res, err)
		}
		if postCalls.Load() != 2 {
			t.Fatalf("postCalls = %d, want 2", postCalls.Load())
		}
	})
}

func TestSERPCancellation_PreservesReceiptsNoPartialPoisonAndReturnsCtxErr(t *testing.T) {
	t.Run("cancel during FetchTaskResult with 0-of-3 completed preserves Stage-1 receipt and returns context.Canceled", func(t *testing.T) {
		var (
			postCalls  atomic.Int32
			blockGets  atomic.Bool
			getStarted = make(chan struct{}, 3)
		)
		blockGets.Store(true)

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("c0-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("c0-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("c0-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				if blockGets.Load() {
					select {
					case getStarted <- struct{}{}:
					default:
					}
					<-r.Context().Done()
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "cancel0.example.com", "title": "Cancel 0", "url": "https://cancel0.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-getStarted
			cancel()
		}()

		_, err := h.svc.CheckSERP(ctx, keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cancel mid fetch zero",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckSERP err = %v, want context.Canceled", err)
		}

		// Recovery retry MUST replay preserved Stage-1 receipt with 0 duplicate paid task_post calls.
		blockGets.Store(false)
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cancel mid fetch zero",
		})
		if err != nil {
			t.Fatalf("recovery CheckSERP failed: %v", err)
		}
		if res.Status != "completed" || res.CacheHit || len(res.OrganicItems) != 1 || res.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("recovery res = %+v, want completed cache_hit=false SeenIn=3", res)
		}
		if got := postCalls.Load(); got != 1 {
			t.Fatalf("postCalls = %d, want 1 (Stage-1 receipt must NOT be deleted on caller cancellation)", got)
		}
	})

	t.Run("cancel during FetchTaskResult with 1-of-3 completed preserves receipt and prevents 12h partial poisoning", func(t *testing.T) {
		var (
			postCalls    atomic.Int32
			mu           sync.Mutex
			getCallsByID = map[string]int{}
			blockRound1  atomic.Bool
			r1Started    = make(chan struct{}, 4)
		)
		blockRound1.Store(true)

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("c1-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("c1-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("c1-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				mu.Lock()
				getCallsByID[id]++
				callNum := getCallsByID[id]
				mu.Unlock()

				if strings.HasSuffix(id, "-1") {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "cancel1.example.com", "title": "Cancel 1", "url": "https://cancel1.example.com/"},
					}))
					return
				}
				if blockRound1.Load() {
					if callNum == 1 {
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
						return
					}
					select {
					case r1Started <- struct{}{}:
					default:
					}
					<-r.Context().Done()
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "cancel1.example.com", "title": "Cancel 1", "url": "https://cancel1.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-r1Started
			cancel()
		}()

		_, err := h.svc.CheckSERP(ctx, keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cancel mid fetch partial",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckSERP err = %v, want context.Canceled", err)
		}

		// Recovery call MUST NOT hit a poisoned 1-of-3 serp-analysis/Stage-2 cache;
		// it must replay the preserved Stage-1 receipt (still 1 post) and return full SeenIn=3.
		blockRound1.Store(false)
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cancel mid fetch partial",
		})
		if err != nil {
			t.Fatalf("recovery CheckSERP failed: %v", err)
		}
		if res.CacheHit {
			t.Fatalf("recovery CheckSERP hit poisoned cache instead of replaying Stage-1 receipt: %+v", res)
		}
		if res.Status != "completed" || len(res.OrganicItems) != 1 || res.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("recovery res = %+v, want completed SeenIn=3", res)
		}
		if got := postCalls.Load(); got != 1 {
			t.Fatalf("postCalls = %d, want 1", got)
		}
	})

	t.Run("cancel during 3s poll Sleep preserves Stage-1 receipt and returns context.Canceled", func(t *testing.T) {
		var (
			postCalls atomic.Int32
			ready     atomic.Bool
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("cs-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("cs-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": fmt.Sprintf("cs-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				if !ready.Load() {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40602, "Task In Queue.", nil))
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "cancelsleep.example.com", "title": "Cancel Sleep", "url": "https://cancelsleep.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		ctx, cancel := context.WithCancel(context.Background())
		var cancelOnSleep atomic.Bool
		cancelOnSleep.Store(true)

		sleepHook := func(sctx context.Context, d time.Duration, clk *fakeclock.Clock, _ *external.DataForSEOClient) error {
			if cancelOnSleep.CompareAndSwap(true, false) {
				cancel()
				return sctx.Err()
			}
			return clk.Sleep(sctx, d)
		}

		h := newTestSERPHarness(t, ts.URL, sleepHook)
		_, err := h.svc.CheckSERP(ctx, keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cancel during sleep",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckSERP during canceled sleep err = %v, want context.Canceled", err)
		}

		ready.Store(true)
		res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "cancel during sleep",
		})
		if err != nil {
			t.Fatalf("recovery CheckSERP after sleep cancel failed: %v", err)
		}
		if res.Status != "completed" || res.CacheHit || len(res.OrganicItems) != 1 || res.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("recovery res = %+v, want completed cache_hit=false SeenIn=3", res)
		}
		if got := postCalls.Load(); got != 1 {
			t.Fatalf("postCalls = %d, want 1", got)
		}
	})
}

func TestSERPFetchTaskResult_NonTerminalErrorsPreserveReceiptsAndPreventPartialPoison(t *testing.T) {
	t.Run("HTTP 429 on 0-of-3 during Stage-1 replay preserves receipt with zero duplicate posts", func(t *testing.T) {
		var (
			postCalls atomic.Int32
			rateLimit atomic.Bool
		)
		rateLimit.Store(true)

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				n := postCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": fmt.Sprintf("rl0-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
					{"id": fmt.Sprintf("rl0-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
					{"id": fmt.Sprintf("rl0-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
				}, 0.0018))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				if rateLimit.Load() {
					http.Error(w, `{"status_code":42900,"status_message":"Too Many Requests"}`, http.StatusTooManyRequests)
					return
				}
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "rl0.example.com", "title": "RL0", "url": "https://rl0.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Cold miss final_urls=true posts once and persists Stage-1 receipt.
		res1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "rate limited replay",
			FinalURLs: true,
		})
		if err != nil || res1.Status != "processing" {
			t.Fatalf("Call 1 = %+v, err=%v; want processing", res1, err)
		}

		// Replay hits HTTP 429 on all 3 task_get calls -> MUST keep Stage-1 receipt intact!
		res2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "rate limited replay",
			FinalURLs: true,
		})
		if err != nil || res2.Status != "processing" {
			t.Fatalf("Call 2 (429 replay) = %+v, err=%v; want processing (preserving Stage-1 receipt)", res2, err)
		}

		// Recovery replay after 429 lifts MUST collect free from preserved Stage-1 receipt (1 total post!).
		rateLimit.Store(false)
		res3, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "rate limited replay",
			FinalURLs: true,
		})
		if err != nil || res3.Status != "completed" || res3.CacheHit || len(res3.OrganicItems) != 1 || res3.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("Call 3 (recovery) = %+v, err=%v; want completed cache_hit=false SeenIn=3", res3, err)
		}
		if got := postCalls.Load(); got != 1 {
			t.Fatalf("postCalls = %d, want 1 (429 must never delete paid Stage-1 receipt)", got)
		}
	})

	t.Run("HTTP 429 on 2-of-3 with 1-of-3 completed retries on next 3s round and never poisons 12h cache", func(t *testing.T) {
		var (
			postCalls    atomic.Int32
			mu           sync.Mutex
			getCallsByID = map[string]int{}
			always429KW  = map[string]bool{}
			taskToKW     = map[string]string{}
			lift429      atomic.Bool
		)

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
				raw, _ := io.ReadAll(r.Body)
				var tasks []map[string]any
				_ = json.Unmarshal(raw, &tasks)
				kw, _ := tasks[0]["keyword"].(string)
				n := postCalls.Add(1)
				ids := []string{fmt.Sprintf("rlp-%d-1", n), fmt.Sprintf("rlp-%d-2", n), fmt.Sprintf("rlp-%d-3", n)}
				mu.Lock()
				for _, id := range ids {
					taskToKW[id] = kw
				}
				mu.Unlock()
				writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
					{"id": ids[0], "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": ids[1], "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					{"id": ids[2], "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
				}, 0.0036))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
				id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
				mu.Lock()
				getCallsByID[id]++
				callNum := getCallsByID[id]
				kw := taskToKW[id]
				persistent := always429KW[kw]
				mu.Unlock()

				if strings.HasSuffix(id, "-1") {
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "rlp.example.com", "title": "RLP", "url": "https://rlp.example.com/"},
					}))
					return
				}
				if persistent && !lift429.Load() {
					http.Error(w, `{"status_code":42900,"status_message":"Too Many Requests"}`, http.StatusTooManyRequests)
					return
				}
				if !persistent && callNum == 1 {
					http.Error(w, `{"status_code":42900,"status_message":"Too Many Requests"}`, http.StatusTooManyRequests)
					return
				}
				writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "rlp.example.com", "title": "RLP", "url": "https://rlp.example.com/"},
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		defer ts.Close()

		h := newTestSERPHarness(t, ts.URL, nil)

		// Part A: 1-of-3 completes in Round 0, 2-of-3 hit 429 -> retries in Round 1 after 3s sleep and achieves full SeenIn=3.
		resA, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "transient partial 429",
		})
		if err != nil {
			t.Fatalf("Part A failed: %v", err)
		}
		if resA.Status != "completed" || len(resA.OrganicItems) != 1 || resA.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("Part A res = %+v, want completed SeenIn=3 after Round 1 retry", resA)
		}
		if h.clock.SleepCalls() != 1 {
			t.Fatalf("Part A SleepCalls = %d, want 1", h.clock.SleepCalls())
		}

		// Part B: 2-of-3 hit 429 for entire 40s window -> returns partial SeenIn=1 WITHOUT upgrading Stage-2 or writing serp-analysis!
		mu.Lock()
		always429KW["persistent partial 429"] = true
		mu.Unlock()
		resB1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "persistent partial 429",
		})
		if err != nil {
			t.Fatalf("Part B call 1 failed: %v", err)
		}
		if resB1.Status != "completed" || len(resB1.OrganicItems) != 1 || resB1.OrganicItems[0].SeenIn != 1 {
			t.Fatalf("Part B call 1 = %+v, want partial SeenIn=1", resB1)
		}

		// After 429 lifts, next call MUST NOT hit a poisoned 1-of-3 12h cache; it replays preserved Stage-1 receipt -> SeenIn=3.
		lift429.Store(true)
		resB2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
			ProjectID: h.project.ID,
			Keyword:   "persistent partial 429",
		})
		if err != nil {
			t.Fatalf("Part B call 2 recovery failed: %v", err)
		}
		if resB2.CacheHit || len(resB2.OrganicItems) != 1 || resB2.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("Part B call 2 = %+v, want cache_hit=false SeenIn=3 (no 12h partial poisoning)", resB2)
		}
		if got := postCalls.Load(); got != 2 {
			t.Fatalf("postCalls = %d, want 2 (1 for Part A + 1 for Part B)", got)
		}
	})

	t.Run("HTTP 401 and 402 during FetchTaskResult bubble error, preserve Stage-1 receipt, and never poison 12h cache", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			statusCode int
			wantErr    error
			partialOne bool
			keyword    string
			body       string
		}{
			{
				name:       "401 on 0-of-3",
				statusCode: http.StatusUnauthorized,
				wantErr:    domain.ErrExternalAuth,
				partialOne: false,
				keyword:    "auth error during poll",
				body:       `{"status_code":40100,"status_message":"Unauthorized"}`,
			},
			{
				name:       "402 on 2-of-3 with 1-of-3 completed",
				statusCode: http.StatusPaymentRequired,
				wantErr:    domain.ErrExternalBalance,
				partialOne: true,
				keyword:    "balance error during partial poll",
				body:       `{"status_code":40200,"status_message":"Payment Required"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var (
					postCalls atomic.Int32
					failPoll  atomic.Bool
				)
				failPoll.Store(true)

				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
						n := postCalls.Add(1)
						writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
							{"id": fmt.Sprintf("ab-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
							{"id": fmt.Sprintf("ab-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
							{"id": fmt.Sprintf("ab-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						}, 0.0036))
					case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
						id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
						if failPoll.Load() && (!tc.partialOne || !strings.HasSuffix(id, "-1")) {
							http.Error(w, tc.body, tc.statusCode)
							return
						}
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
							{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "ab-recover.example.com", "title": "AB Recover", "url": "https://ab-recover.example.com/"},
						}))
					default:
						http.NotFound(w, r)
					}
				}))
				defer ts.Close()

				h := newTestSERPHarness(t, ts.URL, nil)

				_, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
					ProjectID: h.project.ID,
					Keyword:   tc.keyword,
				})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("CheckSERP err = %v, want %v", err, tc.wantErr)
				}
				// Must fail fast without wasting 3s poll loops on fatal auth/balance errors.
				if h.clock.SleepCalls() != 0 {
					t.Fatalf("SleepCalls = %d, want 0 on fatal %d", h.clock.SleepCalls(), tc.statusCode)
				}

				// Once auth/balance recovers, retry MUST replay preserved Stage-1 receipt (still 1 post!)
				// and NOT hit a poisoned 1-of-3 cache.
				failPoll.Store(false)
				res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
					ProjectID: h.project.ID,
					Keyword:   tc.keyword,
				})
				if err != nil {
					t.Fatalf("recovery CheckSERP failed: %v", err)
				}
				if res.CacheHit || res.Status != "completed" || len(res.OrganicItems) != 1 || res.OrganicItems[0].SeenIn != 3 {
					t.Fatalf("recovery res = %+v, want cache_hit=false completed SeenIn=3", res)
				}
				if got := postCalls.Load(); got != 1 {
					t.Fatalf("postCalls = %d, want 1 (Stage-1 receipt must be preserved across %d)", got, tc.statusCode)
				}
			})
		}
	})

	t.Run("Retryable TaskStateFailed (50000/40101) retries and preserves Stage-1 receipt, while ErrValidation fails fast", func(t *testing.T) {
		t.Run("transient 50000 and 40101 recover in Round 1 with full SeenIn=3", func(t *testing.T) {
			var (
				postCalls atomic.Int32
				mu        sync.Mutex
				pollCount = make(map[string]int)
			)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
					postCalls.Add(1)
					writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
						{"id": "flake-rec-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "flake-rec-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "flake-rec-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					}, 0.0036))
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
					id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
					mu.Lock()
					pollCount[id]++
					attempt := pollCount[id]
					mu.Unlock()
					if attempt == 1 && id == "flake-rec-2" {
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 50000, "Internal Error.", nil))
						return
					}
					if attempt == 1 && id == "flake-rec-3" {
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 40101, "Internal upstream flake.", nil))
						return
					}
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "flake-ok.example.com", "title": "Flake Recovered", "url": "https://flake-ok.example.com/"},
					}))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			h := newTestSERPHarness(t, ts.URL, nil)
			res, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
				ProjectID: h.project.ID,
				Keyword:   "transient 50000 flake",
			})
			if err != nil {
				t.Fatalf("CheckSERP failed: %v", err)
			}
			if res.Status != "completed" || len(res.OrganicItems) != 1 || res.OrganicItems[0].SeenIn != 3 {
				t.Fatalf("res = %+v, want completed SeenIn=3 after retryable flake recovery", res)
			}
			if h.clock.SleepCalls() != 1 {
				t.Fatalf("SleepCalls = %d, want 1", h.clock.SleepCalls())
			}
			if got := postCalls.Load(); got != 1 {
				t.Fatalf("postCalls = %d, want 1", got)
			}
		})

		t.Run("persistent 50000 flake returns processing and preserves Stage-1 receipt for $0 replay", func(t *testing.T) {
			var (
				postCalls   atomic.Int32
				flakeActive atomic.Bool
			)
			flakeActive.Store(true)

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post":
					n := postCalls.Add(1)
					writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
						{"id": fmt.Sprintf("pflake-%d-1", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": fmt.Sprintf("pflake-%d-2", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": fmt.Sprintf("pflake-%d-3", n), "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					}, 0.0036))
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/"):
					id := strings.TrimPrefix(r.URL.Path, "/v3/serp/google/organic/task_get/advanced/")
					if flakeActive.Load() {
						writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 50000, "Internal Error.", nil))
						return
					}
					writeJSONResponse(w, http.StatusOK, makeSerpTaskGetEnvelope(id, 20000, "Ok.", []map[string]any{
						{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "pflake-ok.example.com", "title": "Persistent Flake Recovered", "url": "https://pflake-ok.example.com/"},
					}))
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			h := newTestSERPHarness(t, ts.URL, nil)
			res1, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
				ProjectID: h.project.ID,
				Keyword:   "persistent 50000 flake",
			})
			if err != nil {
				t.Fatalf("Call 1 err = %v, want nil (processing with preserved receipt)", err)
			}
			if res1.Status != "processing" {
				t.Fatalf("Call 1 status = %q, want processing", res1.Status)
			}

			// Lift 50000 flake; Call 2 must replay the preserved Stage-1 receipt at $0 cost (postCalls stays 1).
			flakeActive.Store(false)
			res2, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
				ProjectID: h.project.ID,
				Keyword:   "persistent 50000 flake",
			})
			if err != nil {
				t.Fatalf("Call 2 recovery err = %v", err)
			}
			if res2.Status != "completed" || len(res2.OrganicItems) != 1 || res2.OrganicItems[0].SeenIn != 3 {
				t.Fatalf("Call 2 res = %+v, want completed SeenIn=3", res2)
			}
			if got := postCalls.Load(); got != 1 {
				t.Fatalf("postCalls = %d, want 1 (Stage-1 receipt must NOT be deleted on retryable 50000)", got)
			}
		})

		t.Run("ErrValidation on malformed task_get path fails fast without 40s polling", func(t *testing.T) {
			var postCalls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v3/serp/google/organic/task_post" {
					postCalls.Add(1)
					// Spaces in task ID fail FetchTaskResult's taskGetPathRe with domain.ErrValidation.
					writeJSONResponse(w, http.StatusOK, makeSerpTaskPostEnvelope([]map[string]any{
						{"id": "bad task id 1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "bad task id 2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "bad task id 3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
					}, 0.0036))
					return
				}
				http.NotFound(w, r)
			}))
			defer ts.Close()

			h := newTestSERPHarness(t, ts.URL, nil)
			_, err := h.svc.CheckSERP(context.Background(), keywords.CheckSERPInput{
				ProjectID: h.project.ID,
				Keyword:   "malformed task id path",
			})
			if !errors.Is(err, domain.ErrExternalUnavailable) {
				t.Fatalf("CheckSERP err = %v, want ErrExternalUnavailable", err)
			}
			if h.clock.SleepCalls() != 0 {
				t.Fatalf("SleepCalls = %d, want 0 (ErrValidation must fail fast, not poll for 40s)", h.clock.SleepCalls())
			}
			if got := postCalls.Load(); got != 1 {
				t.Fatalf("postCalls = %d, want 1", got)
			}
		})
	})
}
