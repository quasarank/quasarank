package keywords_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func boolPtr(v bool) *bool          { return &v }
func float64Ptr(v float64) *float64 { return &v }

// recordingKeywordsRepo wraps a real keywords.Repository to record UpsertKeywordMetrics chunk sizes and calls.
type recordingKeywordsRepo struct {
	keywords.Repository
	mu              sync.Mutex
	upsertBatches   [][]keywords.KeywordMetricUpsert
	upsertCallCount int
}

func (r *recordingKeywordsRepo) UpsertKeywordMetrics(
	ctx context.Context,
	projectID uuid.UUID,
	metrics []keywords.KeywordMetricUpsert,
) (int, error) {
	r.mu.Lock()
	r.upsertCallCount++
	r.upsertBatches = append(r.upsertBatches, slices.Clone(metrics))
	r.mu.Unlock()
	return r.Repository.UpsertKeywordMetrics(ctx, projectID, metrics)
}

func (r *recordingKeywordsRepo) UpsertChunkSizes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.upsertBatches))
	for i, batch := range r.upsertBatches {
		out[i] = len(batch)
	}
	return out
}

func (r *recordingKeywordsRepo) AllUpsertedMetrics() []keywords.KeywordMetricUpsert {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []keywords.KeywordMetricUpsert
	for _, batch := range r.upsertBatches {
		out = append(out, batch...)
	}
	return out
}

type testKeywordsHarness struct {
	db         *sqlite.DB
	projSvc    *projects.Service
	repo       *recordingKeywordsRepo
	spendStore domain.SpendLedgerStore
	guard      *external.BudgetGuard
	cache      *filecache.Store
	dfs        *external.DataForSEOClient
	locations  *keywords.LocationCatalog
	clock      *fakeclock.Clock
	project    projects.Project
	registry   *provider.Registry
	svc        *keywords.Service
}

func newTestKeywordsHarness(
	t *testing.T,
	baseURL string,
	registry *provider.Registry,
	dailyLimit float64,
	singleLimit float64,
) *testKeywordsHarness {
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

	rawRepo := sqlite.NewKeywordsRepository(db)
	recRepo := &recordingKeywordsRepo{Repository: rawRepo}
	spendStore := sqlite.NewSpendLedgerStore(db)
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

	if dailyLimit <= 0 {
		dailyLimit = 25.0
	}
	if singleLimit <= 0 {
		singleLimit = 5.0
	}

	settings := staticSettingsProvider{
		settings: external.RuntimeSettings{
			DataForSEOLogin:    "test-login@example.com",
			DataForSEOPassword: "test-password-0000",
			DataForSEOBaseURL:  baseURL,
			SingleCallUSDLimit: singleLimit,
			DailyUSDLimit:      dailyLimit,
		},
	}
	guard := external.NewBudgetGuard(spendStore, settings, external.WithBudgetClock(clk.Now))
	dfs := external.NewDataForSEOClient(
		settings,
		guard,
		cache,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
		external.WithDataForSEOClock(clk.Now, func(ctx context.Context, _ time.Duration) error { return ctx.Err() }),
	)
	locations := keywords.NewLocationCatalog(dfs, cache)

	h := &testKeywordsHarness{
		db:         db,
		projSvc:    projSvc,
		repo:       recRepo,
		spendStore: spendStore,
		guard:      guard,
		cache:      cache,
		dfs:        dfs,
		locations:  locations,
		clock:      clk,
		project:    proj,
		registry:   registry,
	}
	h.svc = keywords.NewService(keywords.ServiceOptions{
		Repo:        recRepo,
		Projects:    projSvc,
		Cache:       cache,
		DataForSEO:  dfs,
		BudgetGuard: guard,
		Locations:   locations,
		RegistryProvider: func() *provider.Registry {
			return h.registry
		},
		Clock: clk.Now,
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	return h
}

func decodeTaskRequestBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var tasks []map[string]any
	if err := json.Unmarshal(body, &tasks); err != nil {
		t.Fatalf("unmarshal task body %s: %v", string(body), err)
	}
	if len(tasks) != 1 {
		t.Fatalf("len(tasks) = %d, want 1", len(tasks))
	}
	return tasks[0]
}

func makeLabsEnvelope(path []string, cost float64, result any) []byte {
	env := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           cost,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{
			{
				"id":             "01010101-0000-0000-0000-000000000999",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           cost,
				"path":           path,
				"result_count":   1,
				"result":         []any{result},
			},
		},
	}
	raw, _ := json.Marshal(env)
	return raw
}

func makeAdsEnvelope(path []string, cost float64, rows []map[string]any) []byte {
	env := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           cost,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{
			{
				"id":             "01010101-0000-0000-0000-000000000888",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           cost,
				"path":           path,
				"result_count":   len(rows),
				"result":         rows,
			},
		},
	}
	raw, _ := json.Marshal(env)
	return raw
}

func writeJSONResponse(w http.ResponseWriter, status int, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func approxEqual(a, b, eps float64) bool {
	return math.Abs(a-b) <= eps
}

func TestResearch_LabsAutoInterleaveFallbackClickstreamAndWildcard(t *testing.T) {
	t.Run("pure helpers NormalizeIntent and InterleaveRows", func(t *testing.T) {
		intentCases := []struct {
			raw  *string
			want string
		}{
			{nil, "unknown"},
			{strPtr(""), "unknown"},
			{strPtr("Informational"), "informational"},
			{strPtr("HIGH_COMMERCIAL"), "commercial"},
			{strPtr("transactional_buy"), "transactional"},
			{strPtr("Navigational"), "navigational"},
			{strPtr("custom_other"), "unknown"},
		}
		for _, tc := range intentCases {
			if got := keywords.NormalizeIntent(tc.raw); got != tc.want {
				t.Errorf("NormalizeIntent(%v) = %q, want %q", tc.raw, got, tc.want)
			}
		}

		a := []keywords.KeywordResearchRow{
			{Keyword: "b2b crm software", SearchVolume: intPtr(5400), Intent: "commercial"},
			{Keyword: "b2b crm platform", SearchVolume: intPtr(1900), Intent: "commercial"},
			{Keyword: "b2b crm pricing", SearchVolume: intPtr(1200), Intent: "transactional"},
		}
		b := []keywords.KeywordResearchRow{
			{Keyword: "saas pipeline management", SearchVolume: intPtr(3100), Intent: "informational"},
			{Keyword: "B2B CRM Platform", SearchVolume: intPtr(999), Intent: "informational"},
			{Keyword: "revenue operations software", SearchVolume: intPtr(2400), Intent: "commercial"},
		}
		got := keywords.InterleaveRows(a, b, 4)
		wantKWs := []string{
			"b2b crm software",
			"saas pipeline management",
			"b2b crm platform",
			"b2b crm pricing",
		}
		if len(got) != len(wantKWs) {
			t.Fatalf("len(InterleaveRows) = %d, want %d", len(got), len(wantKWs))
		}
		for i, wantKW := range wantKWs {
			if got[i].Keyword != wantKW {
				t.Errorf("got[%d].Keyword = %q, want %q", i, got[i].Keyword, wantKW)
			}
		}
		if got[2].SearchVolume == nil || *got[2].SearchVolume != 1900 {
			t.Errorf("duplicate row took volume %v, want 1900 from slice a", got[2].SearchVolume)
		}
		if empty := keywords.InterleaveRows(a, b, 0); empty == nil || len(empty) != 0 {
			t.Errorf("InterleaveRows(limit=0) = %#v, want empty non-nil slice", empty)
		}
	})

	t.Run("auto mode interleaves suggestions and ideas, persists national metrics, and hits 24h cache", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-suggestions-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-ideas-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		ctx := context.Background()

		res, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"  B2B CRM Software "},
		})
		if err != nil {
			t.Fatalf("Research(auto) error = %v", err)
		}

		if res.Source != "blended" || res.UsedFallback || res.Provider != keywords.ProviderLabs || res.Localized || res.CacheHit {
			t.Fatalf("unexpected ResearchResult metadata: %+v", res)
		}
		if !approxEqual(res.EstimatedCostUSD, 0.072, 1e-9) {
			t.Fatalf("EstimatedCostUSD = %.6f, want 0.072", res.EstimatedCostUSD)
		}

		// Verify exact interleaved order with seed_keyword_data prepended and duplicate skipped.
		wantOrder := []string{
			"b2b crm software",
			"saas pipeline management",
			"enterprise b2b crm software",
			"revenue operations software",
			"b2b crm platform",
			"b2b crm pricing",
			"account based sales crm",
		}
		if len(res.Rows) != len(wantOrder) {
			t.Fatalf("len(Rows) = %d, want %d (%+v)", len(res.Rows), len(wantOrder), res.Rows)
		}
		for i, wantKW := range wantOrder {
			if res.Rows[i].Keyword != wantKW {
				t.Errorf("Rows[%d].Keyword = %q, want %q", i, res.Rows[i].Keyword, wantKW)
			}
		}
		// Seed row must use non-clickstream volume (5400, not 6100) when IncludeClickstream defaults false.
		if res.Rows[0].SearchVolume == nil || *res.Rows[0].SearchVolume != 5400 {
			t.Errorf("seed volume = %v, want 5400", res.Rows[0].SearchVolume)
		}
		// Duplicate "b2b crm platform" must come from suggestions (1900), not ideas (1500).
		if res.Rows[4].SearchVolume == nil || *res.Rows[4].SearchVolume != 1900 {
			t.Errorf("duplicate b2b crm platform volume = %v, want 1900", res.Rows[4].SearchVolume)
		}

		// Inspect both request contracts sent to DataForSEO Labs.
		calls := srv.Calls()
		if len(calls) != 2 {
			t.Fatalf("len(calls) = %d, want 2", len(calls))
		}
		byPath := make(map[string]map[string]any, 2)
		for _, c := range calls {
			byPath[c.Path] = decodeTaskRequestBody(t, c.Body)
		}
		suggReq := byPath["/v3/dataforseo_labs/google/keyword_suggestions/live"]
		if suggReq == nil {
			t.Fatal("missing keyword_suggestions call")
		}
		if suggReq["keyword"] != "b2b crm software" || suggReq["limit"] != float64(75) ||
			suggReq["include_seed_keyword"] != true || suggReq["exact_match"] != false ||
			suggReq["include_serp_info"] != false || suggReq["include_clickstream_data"] != false ||
			suggReq["ignore_synonyms"] != true {
			t.Fatalf("unexpected keyword_suggestions payload: %#v", suggReq)
		}
		ideasReq := byPath["/v3/dataforseo_labs/google/keyword_ideas/live"]
		if ideasReq == nil {
			t.Fatal("missing keyword_ideas call")
		}
		if ideasReq["limit"] != float64(75) || ideasReq["closely_variants"] != false ||
			ideasReq["include_serp_info"] != false || ideasReq["include_clickstream_data"] != false ||
			ideasReq["ignore_synonyms"] != true {
			t.Fatalf("unexpected keyword_ideas payload: %#v", ideasReq)
		}

		srv.AssertPositiveCallBudget(t, 1)

		// Second identical call must hit 24h filecache at $0 and 0 new outbound calls.
		cachedRes, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"b2b crm software"},
		})
		if err != nil {
			t.Fatalf("second Research(auto) error = %v", err)
		}
		if !cachedRes.CacheHit || cachedRes.EstimatedCostUSD != 0 {
			t.Fatalf("expected CacheHit=true EstimatedCostUSD=0, got %+v", cachedRes)
		}
		if len(srv.Calls()) != 2 {
			t.Fatalf("cache hit triggered outbound call: len(calls) = %d", len(srv.Calls()))
		}

		// Decision D1: estimate_only on cache hit still calls BudgetGuard.CheckBudget(ctx, op, 0).
		_, estErr := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software"},
			EstimateOnly: true,
		})
		var estOnly *external.EstimateOnlyError
		if !errors.As(estErr, &estOnly) {
			t.Fatalf("estimate_only on cache hit err = %v, want *external.EstimateOnlyError", estErr)
		}
		if estOnly.Estimate.EstimatedUSD != 0 {
			t.Fatalf("estimate_only on cache hit EstimatedUSD = %v, want 0", estOnly.Estimate.EstimatedUSD)
		}

		// Advancing fakeclock past 24h expires keywords-research cache and triggers a fresh fetch.
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-suggestions-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-ideas-200"))
		h.clock.Advance(24*time.Hour + time.Second)
		freshRes, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"b2b crm software"},
		})
		if err != nil {
			t.Fatalf("post-expiry Research(auto) error = %v", err)
		}
		if freshRes.CacheHit {
			t.Fatal("expected CacheHit=false after 24h TTL elapsed")
		}
		if len(srv.Calls()) != 4 {
			t.Fatalf("len(calls) after 24h expiry = %d, want 4", len(srv.Calls()))
		}
		srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("manual Labs modes call their single endpoint with used_fallback=false", func(t *testing.T) {
		modes := []struct {
			mode     keywords.ResearchMode
			cassette string
			wantSrc  string
		}{
			{keywords.ModeSuggestions, "labs-keyword-suggestions-200", "suggestions"},
			{keywords.ModeIdeas, "labs-keyword-ideas-200", "ideas"},
			{keywords.ModeRelated, "labs-related-keywords-200", "related"},
		}
		for _, tc := range modes {
			t.Run(string(tc.mode), func(t *testing.T) {
				srv := dummyvendor.New(t)
				srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", tc.cassette))

				h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
				res, err := h.svc.Research(context.Background(), keywords.ResearchInput{
					ProjectID: h.project.ID,
					Keywords:  []string{"b2b crm software"},
					Mode:      tc.mode,
				})
				if err != nil {
					t.Fatalf("Research(%s) error = %v", tc.mode, err)
				}
				if res.Source != tc.wantSrc || res.UsedFallback || len(res.Rows) == 0 {
					t.Fatalf("Research(%s) got Source=%q UsedFallback=%v len=%d", tc.mode, res.Source, res.UsedFallback, len(res.Rows))
				}
				if len(srv.Calls()) != 1 {
					t.Fatalf("Research(%s) calls = %d, want 1", tc.mode, len(srv.Calls()))
				}
				srv.AssertPositiveCallBudget(t, 1)
			})
		}
	})

	t.Run("auto mode waits for both parallel goroutines to settle when one fails", func(t *testing.T) {
		ideasStarted := make(chan struct{})
		releaseIdeas := make(chan struct{})
		var suggCalls, ideasCalls atomic.Int32

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/dataforseo_labs/google/keyword_suggestions/live":
				suggCalls.Add(1)
				// Non-retryable upstream balance error (402) fails immediately.
				writeJSONResponse(w, http.StatusPaymentRequired, []byte(`{"status_code":40200,"status_message":"Payment required"}`))
			case "/v3/dataforseo_labs/google/keyword_ideas/live":
				ideasCalls.Add(1)
				close(ideasStarted)
				<-releaseIdeas
				body := makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_ideas", "live"},
					0.01212,
					map[string]any{
						"items": []map[string]any{
							{"keyword": "b2b workflow", "keyword_info": map[string]any{"search_volume": 500}},
						},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)

		h := newTestKeywordsHarness(t, ts.URL, nil, 25.0, 5.0)
		errCh := make(chan error, 1)
		go func() {
			_, err := h.svc.Research(context.Background(), keywords.ResearchInput{
				ProjectID: h.project.ID,
				Keywords:  []string{"b2b crm software"},
			})
			errCh <- err
		}()

		<-ideasStarted
		// Verify Research does not return while keyword_ideas is still in flight.
		select {
		case err := <-errCh:
			t.Fatalf("Research returned early (%v) before sibling goroutine settled", err)
		case <-time.After(40 * time.Millisecond):
		}

		close(releaseIdeas)
		err := <-errCh
		if !errors.Is(err, domain.ErrExternalBalance) {
			t.Fatalf("Research err = %v, want errors.Is ErrExternalBalance", err)
		}
		if suggCalls.Load() != 1 || ideasCalls.Load() != 1 {
			t.Fatalf("calls sugg=%d ideas=%d, want 1 and 1", suggCalls.Load(), ideasCalls.Load())
		}

		// Both spend_ledger entries must be settled (zero lingering reserved rows).
		page, lErr := h.guard.ListLedger(context.Background(), external.LedgerListQuery{
			ProjectID: &h.project.ID,
			Limit:     10,
		})
		if lErr != nil {
			t.Fatalf("ListLedger: %v", lErr)
		}
		if len(page.Entries) != 2 {
			t.Fatalf("len(spend_ledger entries) = %d, want 2", len(page.Entries))
		}
		for _, entry := range page.Entries {
			if entry.ActualUSD == nil {
				t.Errorf("ledger entry %s was not settled (ActualUSD == nil)", entry.Operation)
			}
		}
	})

	t.Run("thin auto results trigger related_keywords fallback depth 3", func(t *testing.T) {
		var relatedReq map[string]any
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v3/dataforseo_labs/google/keyword_suggestions/live":
				body := makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_suggestions", "live"},
					0.01224,
					map[string]any{
						"seed_keyword_data": map[string]any{
							"keyword":      "niche b2b erp",
							"keyword_info": map[string]any{"search_volume": 400},
						},
						"items": []map[string]any{
							{"keyword": "niche b2b erp demo", "keyword_info": map[string]any{"search_volume": 120}},
						},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			case "/v3/dataforseo_labs/google/keyword_ideas/live":
				body := makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_ideas", "live"},
					0.01224,
					map[string]any{
						"items": []map[string]any{
							{"keyword": "niche erp cloud", "keyword_info": map[string]any{"search_volume": 90}},
							{"keyword": "niche erp pricing", "keyword_info": map[string]any{"search_volume": 70}},
						},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			case "/v3/dataforseo_labs/google/related_keywords/live":
				relatedReq = decodeTaskRequestBody(t, raw)
				cass := dummyvendor.Load(t, "dataforseo_v3", "labs-related-keywords-200")
				writeJSONResponse(w, http.StatusOK, cass.Response.Body)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)

		h := newTestKeywordsHarness(t, ts.URL, nil, 25.0, 5.0)
		res, err := h.svc.Research(context.Background(), keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"niche b2b erp"},
		})
		if err != nil {
			t.Fatalf("Research(thin) error = %v", err)
		}
		if res.Source != "blended" || !res.UsedFallback {
			t.Fatalf("got Source=%q UsedFallback=%v, want blended/true", res.Source, res.UsedFallback)
		}
		if relatedReq == nil || relatedReq["depth"] != float64(3) || relatedReq["limit"] != float64(150) {
			t.Fatalf("unexpected related_keywords request: %#v", relatedReq)
		}
		foundUnwrapped := false
		for _, row := range res.Rows {
			if row.Keyword == "b2b sales automation" && row.SearchVolume != nil && *row.SearchVolume == 2200 && row.Intent == "commercial" {
				foundUnwrapped = true
				break
			}
		}
		if !foundUnwrapped {
			t.Fatalf("expected unwrapped item.keyword_data 'b2b sales automation' in rows: %+v", res.Rows)
		}
	})

	t.Run("clickstream doubles upper-bound estimate and prefers clickstream volume and trend while preserving cpc and competition", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-suggestions-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-ideas-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		ctx := context.Background()

		// Estimate-only check: 2x normal auto estimate (0.072 -> 0.144) with 0 outbound calls.
		_, estErr := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:          h.project.ID,
			Keywords:           []string{"b2b crm software"},
			IncludeClickstream: true,
			EstimateOnly:       true,
		})
		var estOnly *external.EstimateOnlyError
		if !errors.As(estErr, &estOnly) {
			t.Fatalf("estimate_only err = %v, want *external.EstimateOnlyError", estErr)
		}
		if !approxEqual(estOnly.Estimate.EstimatedUSD, 0.144, 1e-9) {
			t.Fatalf("clickstream EstimatedUSD = %.6f, want 0.144 (2x 0.072)", estOnly.Estimate.EstimatedUSD)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("estimate_only made %d outbound calls, want 0", len(srv.Calls()))
		}

		res, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:          h.project.ID,
			Keywords:           []string{"b2b crm software"},
			IncludeClickstream: true,
		})
		if err != nil {
			t.Fatalf("Research(clickstream) error = %v", err)
		}
		for _, c := range srv.Calls() {
			reqObj := decodeTaskRequestBody(t, c.Body)
			if reqObj["include_clickstream_data"] != true {
				t.Errorf("%s include_clickstream_data = %v, want true", c.Path, reqObj["include_clickstream_data"])
			}
		}
		seed := res.Rows[0]
		if seed.SearchVolume == nil || *seed.SearchVolume != 6100 {
			t.Errorf("clickstream seed SearchVolume = %v, want 6100", seed.SearchVolume)
		}
		if len(seed.Trend) != 2 || seed.Trend[0].SearchVolume != 6100 || seed.Trend[1].SearchVolume != 5500 {
			t.Errorf("clickstream seed Trend = %+v, want [6100, 5500]", seed.Trend)
		}
		if seed.CPC == nil || !approxEqual(*seed.CPC, 14.25, 1e-9) || seed.Competition == nil || !approxEqual(*seed.Competition, 0.72, 1e-9) {
			t.Errorf("clickstream seed CPC=%v Competition=%v, want 14.25 and 0.72 from keyword_info", seed.CPC, seed.Competition)
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("wildcard overrides mode to suggestions with 4-clause word-bounded filter and rejects non-Labs countries at zero calls", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-suggestions-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		ctx := context.Background()

		// Non-Labs country (Iceland 2352) fails with ErrValidation at 0 calls.
		_, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"Best * for crm"},
			LocationCode: intPtr(2352),
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("wildcard on Iceland err = %v, want ErrValidation", err)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("wildcard validation failure made %d calls, want 0", len(srv.Calls()))
		}

		// Empty anchor fails with ErrValidation at 0 calls.
		_, err = h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"***"},
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("wildcard empty anchor err = %v, want ErrValidation", err)
		}

		// Labs wildcard overrides ModeIdeas -> suggestions, sends anchor "for crm", include_seed_keyword=false, and exact 4-clause filters.
		res, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"Best * for crm"},
			Mode:      keywords.ModeIdeas,
		})
		if err != nil {
			t.Fatalf("wildcard Research error = %v", err)
		}
		if res.Source != "suggestions" || res.UsedFallback {
			t.Fatalf("wildcard result Source=%q UsedFallback=%v, want suggestions/false", res.Source, res.UsedFallback)
		}
		if len(srv.Calls()) != 1 {
			t.Fatalf("wildcard calls = %d, want 1", len(srv.Calls()))
		}
		reqObj := decodeTaskRequestBody(t, srv.Calls()[0].Body)
		if reqObj["keyword"] != "for crm" {
			t.Errorf("wildcard keyword = %v, want 'for crm'", reqObj["keyword"])
		}
		if reqObj["include_seed_keyword"] != false {
			t.Errorf("wildcard include_seed_keyword = %v, want false", reqObj["include_seed_keyword"])
		}
		_, wantFilters, _ := keywords.BuildWildcardFilters("Best * for crm")
		wantFiltersJSON, _ := json.Marshal(wantFilters)
		gotFiltersJSON, _ := json.Marshal(reqObj["filters"])
		if string(gotFiltersJSON) != string(wantFiltersJSON) {
			t.Errorf("wildcard filters = %s, want %s", string(gotFiltersJSON), string(wantFiltersJSON))
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("google ads country canonicalizes options and normalizes competition index", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "ads-keywords-for-keywords-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		ctx := context.Background()

		res, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:          h.project.ID,
			Keywords:           []string{"b2b crm software"},
			LocationCode:       intPtr(2352), // Iceland (GoogleAdsOnly)
			Mode:               keywords.ModeRelated,
			IncludeClickstream: true,
			GroupKeywords:      true,
		})
		if err != nil {
			t.Fatalf("Research(Iceland) error = %v", err)
		}
		if res.Source != "google_ads" || res.UsedFallback || res.Provider != keywords.ProviderGoogleAds {
			t.Fatalf("unexpected Iceland metadata: %+v", res)
		}
		if !approxEqual(res.EstimatedCostUSD, 0.09, 1e-9) {
			t.Fatalf("EstimatedCostUSD = %.6f, want 0.09", res.EstimatedCostUSD)
		}
		if len(res.Rows) != 3 {
			t.Fatalf("len(Rows) = %d, want 3", len(res.Rows))
		}
		if res.Rows[0].Competition == nil || !approxEqual(*res.Rows[0].Competition, 0.45, 1e-9) {
			t.Errorf("Rows[0].Competition = %v, want 0.45", res.Rows[0].Competition)
		}
		if res.Rows[1].Competition == nil || !approxEqual(*res.Rows[1].Competition, 0.2, 1e-9) {
			t.Errorf("Rows[1].Competition = %v, want 0.2", res.Rows[1].Competition)
		}
		if res.Rows[2].Competition != nil {
			t.Errorf("Rows[2].Competition = %v, want nil", res.Rows[2].Competition)
		}
		for i, row := range res.Rows {
			if row.KeywordDifficulty != nil {
				t.Errorf("Rows[%d].KeywordDifficulty = %v, want nil", i, row.KeywordDifficulty)
			}
			if row.Intent != "unknown" {
				t.Errorf("Rows[%d].Intent = %q, want unknown", i, row.Intent)
			}
		}

		reqObj := decodeTaskRequestBody(t, srv.Calls()[0].Body)
		if reqObj["location_code"] != float64(2352) || reqObj["language_code"] != "is" || reqObj["sort_by"] != "search_volume" {
			t.Fatalf("unexpected Google Ads request: %#v", reqObj)
		}

		// Calling again with canonical (auto, clickstream=false, group=false) must hit the same cache entry!
		cachedRes, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software"},
			LocationCode: intPtr(2352),
			Mode:         keywords.ModeAuto,
		})
		if err != nil {
			t.Fatalf("canonical cache check error = %v", err)
		}
		if !cachedRes.CacheHit {
			t.Fatalf("expected canonicalized Google Ads request to hit cache")
		}
		srv.AssertPositiveCallBudget(t, 1)

		// Unsupported Google Ads language ("mk") on a Google Ads country must omit language_code from request JSON.
		srv2 := dummyvendor.New(t)
		srv2.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "ads-keywords-for-keywords-200"))
		h2 := newTestKeywordsHarness(t, srv2.URL(), nil, 25.0, 5.0)
		_, err = h2.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:    h2.project.ID,
			Keywords:     []string{"b2b crm software"},
			LocationCode: intPtr(2352), // Iceland (GoogleAdsOnly)
			LanguageCode: strPtr("mk"), // Valid SERP language, omitted by AdsLanguageCode
		})
		if err != nil {
			t.Fatalf("Research(Iceland/mk) error = %v", err)
		}
		mkReq := decodeTaskRequestBody(t, srv2.Calls()[0].Body)
		if _, exists := mkReq["language_code"]; exists {
			t.Fatalf("Google Ads request with unsupported language 'mk' must omit language_code, got %#v", mkReq)
		}
		srv2.AssertPositiveCallBudget(t, 1)
	})

	t.Run("validation and budget refusals occur at zero outbound calls", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		ctx := context.Background()

		badInputs := []struct {
			name string
			in   keywords.ResearchInput
			want error
		}{
			{
				name: "empty keywords",
				in:   keywords.ResearchInput{ProjectID: h.project.ID, Keywords: []string{"  "}},
				want: domain.ErrValidation,
			},
			{
				name: "invalid result limit",
				in:   keywords.ResearchInput{ProjectID: h.project.ID, Keywords: []string{"b2b crm"}, ResultLimit: 200},
				want: domain.ErrValidation,
			},
			{
				name: "invalid mode",
				in:   keywords.ResearchInput{ProjectID: h.project.ID, Keywords: []string{"b2b crm"}, Mode: "bogus"},
				want: domain.ErrValidation,
			},
			{
				name: "unsupported Labs language pair",
				in:   keywords.ResearchInput{ProjectID: h.project.ID, Keywords: []string{"b2b crm"}, LocationCode: intPtr(2840), LanguageCode: strPtr("ru")},
				want: domain.ErrValidation,
			},
			{
				name: "unknown project",
				in:   keywords.ResearchInput{ProjectID: uuid.New(), Keywords: []string{"b2b crm"}},
				want: domain.ErrNotFound,
			},
			{
				name: "max_cost_usd lower than upper-bound estimate",
				in:   keywords.ResearchInput{ProjectID: h.project.ID, Keywords: []string{"b2b crm"}, MaxCostUSD: float64Ptr(0.01)},
				want: domain.ErrBudgetExceeded,
			},
		}
		for _, tc := range badInputs {
			t.Run(tc.name, func(t *testing.T) {
				_, err := h.svc.Research(ctx, tc.in)
				if !errors.Is(err, tc.want) {
					t.Errorf("Research(%s) err = %v, want %v", tc.name, err, tc.want)
				}
			})
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("validation/budget rejections made %d calls, want 0", len(srv.Calls()))
		}
	})
}

func TestLocalResearch_NoFallbackNoNationalPollutionAndCacheIsolation(t *testing.T) {
	t.Run("IsAdsKeyword rejects invalid lengths, words, disallowed ASCII, control chars, and Extended_Pictographic", func(t *testing.T) {
		valid := []string{
			"b2b saas crm",
			"cafe\u0301 analytics",
			strings.Repeat("a", 80),
			"one two three four five six seven eight nine ten",
			"cloud-native/kubernetes",
			"c++ developer tools",
		}
		for _, kw := range valid {
			if !keywords.IsAdsKeyword(kw) {
				t.Errorf("IsAdsKeyword(%q) = false, want true", kw)
			}
		}

		invalid := []string{
			"",
			"   ",
			strings.Repeat("a", 81),
			strings.Repeat("\u00e9", 81),
			"one two three four five six seven eight nine ten eleven",
			"crm \U0001F680",
			"launch \U0001F600",
			"sun \u2600",
			"sparkle \u2728",
			"check \u2705",
			"brand \u00A9",
			"security (24/7)",
			"null\x00byte",
			"line\nbreak",
			"tab\tchar",
		}
		for _, ch := range "!@%,*(){}<>|^~;=?`" {
			invalid = append(invalid, "saas "+string(ch)+" tool")
		}
		for _, kw := range invalid {
			if keywords.IsAdsKeyword(kw) {
				t.Errorf("IsAdsKeyword(%q) = true, want false", kw)
			}
		}
	})

	t.Run("1500 valid keywords slice into exact 3 batches (700, 700, 100) with location_name omitting location_code", func(t *testing.T) {
		var mu sync.Mutex
		var batchSizes []int
		var sawLocationCode bool
		var sawLocationNames []string

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v3/serp/google/locations/is":
				body := makeAdsEnvelope(
					[]string{"v3", "serp", "google", "locations", "is"},
					0,
					[]map[string]any{
						{"location_code": 1007978, "location_name": "Reykjavik,Iceland", "location_type": "City"},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			case "/v3/keywords_data/google_ads/search_volume/live":
				reqObj := decodeTaskRequestBody(t, raw)
				kwsRaw, _ := reqObj["keywords"].([]any)
				mu.Lock()
				batchSizes = append(batchSizes, len(kwsRaw))
				if _, exists := reqObj["location_code"]; exists {
					sawLocationCode = true
				}
				if ln, ok := reqObj["location_name"].(string); ok {
					sawLocationNames = append(sawLocationNames, ln)
				}
				mu.Unlock()

				rows := make([]map[string]any, 0, len(kwsRaw))
				for _, kwAny := range kwsRaw {
					kw, _ := kwAny.(string)
					rows = append(rows, map[string]any{
						"keyword":           kw,
						"search_volume":     100,
						"cpc":               2.5,
						"competition_index": 20,
						"monthly_searches":  []any{},
					})
				}
				writeJSONResponse(w, http.StatusOK, makeAdsEnvelope(
					[]string{"v3", "keywords_data", "google_ads", "search_volume", "live"},
					0.09,
					rows,
				))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)

		h := newTestKeywordsHarness(t, ts.URL, nil, 25.0, 5.0)
		allKWs := make([]string, 1500)
		for i := range allKWs {
			allKWs[i] = fmt.Sprintf("b2b saas term %04d", i)
		}

		res, err := h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
			ProjectID:    h.project.ID,
			Keywords:     allKWs,
			LocationCode: intPtr(2352), // Iceland (Ads-only) -> hits Ads search_volume directly
			LocationName: "Reykjavik,Iceland",
		})
		if err != nil {
			t.Fatalf("GetKeywordMetrics(1500) error = %v", err)
		}
		if len(res.Rows) != 1500 || res.MissingVolumeCount != 0 {
			t.Fatalf("got len(Rows)=%d MissingVolumeCount=%d, want 1500/0", len(res.Rows), res.MissingVolumeCount)
		}
		if !slices.Equal(batchSizes, []int{700, 700, 100}) {
			t.Fatalf("batchSizes = %v, want [700 700 100]", batchSizes)
		}
		if sawLocationCode {
			t.Fatal("localized Ads request must omit location_code")
		}
		for i, ln := range sawLocationNames {
			if ln != "Reykjavik,Iceland" {
				t.Errorf("batch %d location_name = %q, want Reykjavik,Iceland", i, ln)
			}
		}
	})

	t.Run("unknown location_name fails before any paid call with ErrUnknownLocation", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		_, err := h.svc.Research(context.Background(), keywords.ResearchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software"},
			LocationName: "Austin, TX",
		})
		if !errors.Is(err, domain.ErrUnknownLocation) {
			t.Fatalf("Research(unknown location) err = %v, want ErrUnknownLocation", err)
		}
		// Only the 1 free serp-locations GET should have fired; 0 paid calls.
		for _, c := range srv.Calls() {
			if c.Path != "/v3/serp/google/locations/us" {
				t.Fatalf("unexpected paid call %s after unknown location_name", c.Path)
			}
		}
		page, lErr := h.guard.ListLedger(context.Background(), external.LedgerListQuery{Channel: "paid"})
		if lErr != nil {
			t.Fatalf("ListLedger: %v", lErr)
		}
		if len(page.Entries) != 0 {
			t.Fatalf("paid ledger entries = %d, want 0", len(page.Entries))
		}
	})

	t.Run("local research enforces clickstream=false, strict no-fallback, zero national DB pollution, and cache isolation", func(t *testing.T) {
		var mu sync.Mutex
		var labsCalls int
		var adsCalls int
		var labsSawClickstreamTrue bool
		var adsSentKeywords []string
		var adsSawLocationCode bool
		var adsLocationName string

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			switch r.URL.Path {
			case "/v3/serp/google/locations/us":
				body := makeAdsEnvelope(
					[]string{"v3", "serp", "google", "locations", "us"},
					0,
					[]map[string]any{
						{"location_code": 1014221, "location_name": "San Francisco,California,United States", "location_type": "City"},
						{"location_code": 1026339, "location_name": "Austin,Texas,United States", "location_type": "City"},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			case "/v3/dataforseo_labs/google/keyword_suggestions/live":
				reqObj := decodeTaskRequestBody(t, raw)
				mu.Lock()
				labsCalls++
				if reqObj["include_clickstream_data"] == true {
					labsSawClickstreamTrue = true
				}
				mu.Unlock()
				body := makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_suggestions", "live"},
					0.01248,
					map[string]any{
						"seed_keyword_data": map[string]any{
							"keyword": "b2b crm software",
							"keyword_info": map[string]any{
								"search_volume":    5400,
								"cpc":              14.25,
								"competition":      0.72,
								"monthly_searches": []map[string]any{{"year": 2026, "month": 10, "search_volume": 5400}},
							},
							"keyword_properties": map[string]any{"keyword_difficulty": 64},
							"search_intent_info": map[string]any{"main_intent": "commercial"},
						},
						"items": []map[string]any{
							{
								"keyword": "enterprise b2b crm software",
								"keyword_info": map[string]any{
									"search_volume":    2900,
									"cpc":              18.5,
									"competition":      0.81,
									"monthly_searches": []map[string]any{{"year": 2026, "month": 10, "search_volume": 2900}},
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 58},
								"search_intent_info": map[string]any{"main_intent": "commercial"},
							},
							{
								"keyword": "security (24/7)",
								"keyword_info": map[string]any{
									"search_volume": 1200,
									"cpc":           16.0,
									"competition":   0.78,
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 46},
								"search_intent_info": map[string]any{"main_intent": "transactional"},
							},
							{
								"keyword": "crm \U0001F680",
								"keyword_info": map[string]any{
									"search_volume": 950,
									"cpc":           9.5,
									"competition":   0.44,
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 40},
								"search_intent_info": map[string]any{"main_intent": "informational"},
							},
						},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			case "/v3/dataforseo_labs/google/keyword_ideas/live":
				reqObj := decodeTaskRequestBody(t, raw)
				mu.Lock()
				labsCalls++
				if reqObj["include_clickstream_data"] == true {
					labsSawClickstreamTrue = true
				}
				mu.Unlock()
				body := makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_ideas", "live"},
					0.01248,
					map[string]any{
						"items": []map[string]any{
							{
								"keyword": "b2b crm platform",
								"keyword_info": map[string]any{
									"search_volume":    1900,
									"cpc":              12.4,
									"competition":      0.65,
									"monthly_searches": []map[string]any{{"year": 2026, "month": 10, "search_volume": 1900}},
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 51},
								"search_intent_info": map[string]any{"main_intent": "commercial"},
							},
							{
								"keyword": "saas pipeline management",
								"keyword_info": map[string]any{
									"search_volume": 3100,
									"cpc":           11.2,
									"competition":   0.59,
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 49},
								"search_intent_info": map[string]any{"main_intent": "informational"},
							},
							{
								"keyword": "revenue operations software",
								"keyword_info": map[string]any{
									"search_volume": 2400,
									"cpc":           13.8,
									"competition":   0.62,
								},
								"keyword_properties": map[string]any{"keyword_difficulty": 54},
								"search_intent_info": map[string]any{"main_intent": "commercial"},
							},
						},
					},
				)
				writeJSONResponse(w, http.StatusOK, body)
			case "/v3/keywords_data/google_ads/search_volume/live":
				reqObj := decodeTaskRequestBody(t, raw)
				mu.Lock()
				adsCalls++
				if _, exists := reqObj["location_code"]; exists {
					adsSawLocationCode = true
				}
				adsLocationName, _ = reqObj["location_name"].(string)
				adsSentKeywords = nil
				for _, kwAny := range reqObj["keywords"].([]any) {
					adsSentKeywords = append(adsSentKeywords, kwAny.(string))
				}
				mu.Unlock()
				// Return ONLY two keywords; omit "b2b crm platform", "saas pipeline management", "revenue operations software".
				cass := dummyvendor.Load(t, "dataforseo_v3", "ads-search-volume-200")
				writeJSONResponse(w, http.StatusOK, cass.Response.Body)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)

		h := newTestKeywordsHarness(t, ts.URL, nil, 25.0, 5.0)
		ctx := context.Background()

		// Save the keywords first so we can verify keyword_metrics DB values through ListSavedKeywords!
		_, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software", "enterprise b2b crm software", "b2b crm platform", "security (24/7)", "crm \U0001F680"},
			LocationCode: 2840,
			LanguageCode: "en",
		})
		if err != nil {
			t.Fatalf("SaveKeywords: %v", err)
		}

		res, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:          h.project.ID,
			Keywords:           []string{"b2b crm software"},
			LocationName:       "San Francisco,California,United States",
			IncludeClickstream: true, // MUST be forced false on local research!
		})
		if err != nil {
			t.Fatalf("Research(local) error = %v", err)
		}
		if !res.Localized || res.LocationName != "San Francisco,California,United States" || res.CacheHit {
			t.Fatalf("unexpected local metadata: %+v", res)
		}
		if labsSawClickstreamTrue {
			t.Fatal("local research failed to force include_clickstream_data=false on Labs calls")
		}
		if adsSawLocationCode || adsLocationName != "San Francisco,California,United States" {
			t.Fatalf("ads location_code=%v location_name=%q, want omitted / San Francisco", adsSawLocationCode, adsLocationName)
		}
		if slices.Contains(adsSentKeywords, "security (24/7)") || slices.Contains(adsSentKeywords, "crm \U0001F680") {
			t.Fatalf("IsAdsKeyword-rejected terms were sent to Google Ads: %v", adsSentKeywords)
		}

		rowByKW := make(map[string]keywords.KeywordResearchRow, len(res.Rows))
		for _, r := range res.Rows {
			rowByKW[r.Keyword] = r
		}

		// Matched local row: local volume/CPC/competition/trend + national KD/intent.
		sfSeed := rowByKW["b2b crm software"]
		if sfSeed.SearchVolume == nil || *sfSeed.SearchVolume != 880 {
			t.Errorf("local seed SearchVolume = %v, want 880", sfSeed.SearchVolume)
		}
		if sfSeed.CPC == nil || !approxEqual(*sfSeed.CPC, 18.5, 1e-9) {
			t.Errorf("local seed CPC = %v, want 18.5", sfSeed.CPC)
		}
		if sfSeed.Competition == nil || !approxEqual(*sfSeed.Competition, 0.2, 1e-9) {
			t.Errorf("local seed Competition = %v, want 0.2 (20/100)", sfSeed.Competition)
		}
		if sfSeed.KeywordDifficulty == nil || *sfSeed.KeywordDifficulty != 64 || sfSeed.Intent != "commercial" {
			t.Errorf("local seed national KD/Intent = %v/%q, want 64/commercial", sfSeed.KeywordDifficulty, sfSeed.Intent)
		}

		// Strict No-Fallback: Ads-omitted and IsAdsKeyword-rejected keywords MUST have nil volume/CPC/competition and empty [] trend, while keeping national KD & intent!
		noFallbackExpect := map[string]struct {
			kd     int
			intent string
		}{
			"b2b crm platform": {kd: 51, intent: "commercial"},
			"security (24/7)":  {kd: 46, intent: "transactional"},
			"crm \U0001F680":   {kd: 40, intent: "informational"},
		}
		for kw, exp := range noFallbackExpect {
			row, ok := rowByKW[kw]
			if !ok {
				t.Fatalf("missing keyword %q in localized results", kw)
			}
			if row.SearchVolume != nil || row.CPC != nil || row.Competition != nil {
				t.Errorf("%q leaked national metrics into local result: vol=%v cpc=%v comp=%v", kw, row.SearchVolume, row.CPC, row.Competition)
			}
			if row.Trend == nil || len(row.Trend) != 0 {
				t.Errorf("%q Trend = %#v, want non-nil empty slice", kw, row.Trend)
			}
			if row.KeywordDifficulty == nil || *row.KeywordDifficulty != exp.kd || row.Intent != exp.intent {
				t.Errorf("%q national KD/Intent = %v/%q, want %d/%q", kw, row.KeywordDifficulty, row.Intent, exp.kd, exp.intent)
			}
		}

		// Zero national DB pollution: keyword_metrics table MUST hold strictly NATIONAL values!
		savedPage, err := h.repo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
			ProjectID: h.project.ID,
			Page:      1,
			PageSize:  50,
		})
		if err != nil {
			t.Fatalf("ListSavedKeywords: %v", err)
		}
		wantNationalVols := map[string]int{
			"b2b crm software":            5400,
			"enterprise b2b crm software": 2900,
			"b2b crm platform":            1900,
			"security (24/7)":             1200,
			"crm \U0001F680":              950,
		}
		for _, saved := range savedPage.Rows {
			wantVol, ok := wantNationalVols[saved.Keyword]
			if !ok {
				continue
			}
			if saved.SearchVolume == nil || *saved.SearchVolume != wantVol {
				t.Errorf("DB keyword_metrics[%q].SearchVolume = %v, want national %d (local pollution detected)", saved.Keyword, saved.SearchVolume, wantVol)
			}
		}

		// Second identical localized call hits keywords-local cache (0 new calls).
		cachedLocal, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software"},
			LocationName: "San Francisco,California,United States",
		})
		if err != nil {
			t.Fatalf("second local Research error = %v", err)
		}
		if !cachedLocal.CacheHit || !cachedLocal.Localized {
			t.Fatalf("expected CacheHit=true Localized=true, got %+v", cachedLocal)
		}
		if labsCalls != 2 || adsCalls != 1 {
			t.Fatalf("cache hit caused extra calls: labs=%d ads=%d, want 2/1", labsCalls, adsCalls)
		}

		// National call hits keywords-research cache (0 new calls) and returns NATIONAL volume 5400 (strict cache isolation!).
		cachedNational, err := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"b2b crm software"},
		})
		if err != nil {
			t.Fatalf("national Research after local error = %v", err)
		}
		if !cachedNational.CacheHit || cachedNational.Localized {
			t.Fatalf("expected national cache hit Localized=false, got %+v", cachedNational)
		}
		if cachedNational.Rows[0].SearchVolume == nil || *cachedNational.Rows[0].SearchVolume != 5400 {
			t.Fatalf("national cache polluted by local volume: got %v, want 5400", cachedNational.Rows[0].SearchVolume)
		}
		if labsCalls != 2 || adsCalls != 1 {
			t.Fatalf("national cache hit caused extra calls: labs=%d ads=%d, want 2/1", labsCalls, adsCalls)
		}

		// Estimate-only for another valid US city when national is cached costs ONLY $0.09 (Ads override only).
		_, austinEstErr := h.svc.Research(ctx, keywords.ResearchInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software"},
			LocationName: "Austin,Texas,United States",
			EstimateOnly: true,
		})
		var austinEst *external.EstimateOnlyError
		if !errors.As(austinEstErr, &austinEst) {
			t.Fatalf("Austin estimate_only err = %v, want *external.EstimateOnlyError", austinEstErr)
		}
		if !approxEqual(austinEst.Estimate.EstimatedUSD, 0.09, 1e-9) {
			t.Fatalf("Austin estimate with cached national = %.6f, want 0.09", austinEst.Estimate.EstimatedUSD)
		}
	})
}

func TestGetKeywordMetrics_HotSwapAndRefreshSavedMetrics(t *testing.T) {
	t.Run("Labs national distinguishes zero volume from nil, honors sort_by, clickstream, and include_monthly_trends", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-overview-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		ctx := context.Background()

		res, err := h.svc.GetKeywordMetrics(ctx, keywords.GetKeywordMetricsInput{
			ProjectID:            h.project.ID,
			Keywords:             []string{"zero volume saas term", "unlisted saas query", "enterprise analytics platform", "b2b crm software"},
			IncludeClickstream:   true,
			IncludeMonthlyTrends: boolPtr(false),
			SortBy:               "cpc",
		})
		if err != nil {
			t.Fatalf("GetKeywordMetrics error = %v", err)
		}
		if res.Degraded || res.MissingVolumeCount != 1 {
			t.Fatalf("Degraded=%v MissingVolumeCount=%d, want false/1", res.Degraded, res.MissingVolumeCount)
		}
		// Sorted by CPC DESC, nil last: enterprise analytics platform (19.1), b2b crm software (14.25), then nil CPCs by keyword ASC ("unlisted saas query", "zero volume saas term").
		wantOrder := []string{"enterprise analytics platform", "b2b crm software", "unlisted saas query", "zero volume saas term"}
		if len(res.Rows) != len(wantOrder) {
			t.Fatalf("len(Rows) = %d, want %d", len(res.Rows), len(wantOrder))
		}
		for i, wantKW := range wantOrder {
			if res.Rows[i].Keyword != wantKW {
				t.Errorf("Rows[%d].Keyword = %q, want %q", i, res.Rows[i].Keyword, wantKW)
			}
			if res.Rows[i].Trend == nil || len(res.Rows[i].Trend) != 0 {
				t.Errorf("Rows[%d].Trend = %#v, want empty slice when IncludeMonthlyTrends=false", i, res.Rows[i].Trend)
			}
		}
		// Clickstream preferred: b2b crm software volume is 6100, enterprise analytics platform is 2100.
		if res.Rows[0].SearchVolume == nil || *res.Rows[0].SearchVolume != 2100 {
			t.Errorf("enterprise analytics platform clickstream vol = %v, want 2100", res.Rows[0].SearchVolume)
		}
		if res.Rows[1].SearchVolume == nil || *res.Rows[1].SearchVolume != 6100 {
			t.Errorf("b2b crm software clickstream vol = %v, want 6100", res.Rows[1].SearchVolume)
		}
		// Distinguish nil (unlisted) vs explicit 0 (zero volume saas term).
		if res.Rows[2].SearchVolume != nil {
			t.Errorf("unlisted saas query SearchVolume = %v, want nil", res.Rows[2].SearchVolume)
		}
		if res.Rows[3].SearchVolume == nil || *res.Rows[3].SearchVolume != 0 {
			t.Errorf("zero volume saas term SearchVolume = %v, want &0", res.Rows[3].SearchVolume)
		}

		// Invalid sort_by rejects at 0 calls.
		_, err = h.svc.GetKeywordMetrics(ctx, keywords.GetKeywordMetricsInput{
			ProjectID: h.project.ID,
			Keywords:  []string{"b2b crm software"},
			SortBy:    "invalid_col",
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("invalid sort_by err = %v, want ErrValidation", err)
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("Labs + local parallel merge forces clickstream=false and preserves national KD/intent with strict no-fallback", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-overview-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "ads-search-volume-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		res, err := h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
			ProjectID:          h.project.ID,
			Keywords:           []string{"b2b crm software", "enterprise analytics platform", "security (24/7)"},
			LocationName:       "San Francisco,California,United States",
			IncludeClickstream: true, // MUST be forced false!
			SortBy:             "search_volume",
		})
		if err != nil {
			t.Fatalf("GetKeywordMetrics(local merge) error = %v", err)
		}
		// Only "b2b crm software" returned by ads-search-volume-200 (880); the other 2 have nil volume!
		if res.MissingVolumeCount != 2 {
			t.Fatalf("MissingVolumeCount = %d, want 2", res.MissingVolumeCount)
		}
		if res.Rows[0].Keyword != "b2b crm software" || res.Rows[0].SearchVolume == nil || *res.Rows[0].SearchVolume != 880 {
			t.Fatalf("Rows[0] = %+v, want b2b crm software with local vol 880", res.Rows[0])
		}
		if res.Rows[0].KeywordDifficulty == nil || *res.Rows[0].KeywordDifficulty != 64 || res.Rows[0].Intent != "commercial" {
			t.Fatalf("Rows[0] national KD/intent = %v/%q, want 64/commercial", res.Rows[0].KeywordDifficulty, res.Rows[0].Intent)
		}
		// "enterprise analytics platform" was omitted by Ads -> nil volume/CPC/competition, national KD=71 preserved!
		var entRow keywords.KeywordResearchRow
		for _, r := range res.Rows {
			if r.Keyword == "enterprise analytics platform" {
				entRow = r
			}
		}
		if entRow.SearchVolume != nil || entRow.CPC != nil || entRow.Competition != nil {
			t.Fatalf("omitted local keyword leaked national metrics: %+v", entRow)
		}
		if entRow.KeywordDifficulty == nil || *entRow.KeywordDifficulty != 71 || entRow.Intent != "transactional" {
			t.Fatalf("omitted local keyword lost national KD/intent: %+v", entRow)
		}

		// Verify Labs received include_clickstream_data=false and Ads received location_name without location_code.
		for _, c := range srv.Calls() {
			switch c.Path {
			case "/v3/dataforseo_labs/google/keyword_overview/live":
				reqObj := decodeTaskRequestBody(t, c.Body)
				if reqObj["include_clickstream_data"] != false {
					t.Errorf("local merge Labs include_clickstream_data = %v, want false", reqObj["include_clickstream_data"])
				}
			case "/v3/keywords_data/google_ads/search_volume/live":
				reqObj := decodeTaskRequestBody(t, c.Body)
				if _, exists := reqObj["location_code"]; exists {
					t.Error("local merge Ads request must omit location_code")
				}
				if reqObj["location_name"] != "San Francisco,California,United States" {
					t.Errorf("local merge Ads location_name = %v", reqObj["location_name"])
				}
			}
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("Google Ads country pre-filters invalid keywords and returns explicit nullMetricRow", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "ads-search-volume-200"))

		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		res, err := h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
			ProjectID:    h.project.ID,
			Keywords:     []string{"b2b crm software", "crm \U0001F680"},
			LocationCode: intPtr(2352),
		})
		if err != nil {
			t.Fatalf("GetKeywordMetrics(Iceland) error = %v", err)
		}
		if res.MissingVolumeCount != 1 {
			t.Fatalf("MissingVolumeCount = %d, want 1", res.MissingVolumeCount)
		}
		if res.Rows[0].SearchVolume == nil || *res.Rows[0].SearchVolume != 880 || res.Rows[0].KeywordDifficulty != nil || res.Rows[0].Intent != "unknown" {
			t.Fatalf("unexpected Iceland valid row: %+v", res.Rows[0])
		}
		if res.Rows[1].SearchVolume != nil || res.Rows[1].CPC != nil || res.Rows[1].Competition != nil || res.Rows[1].Intent != "unknown" {
			t.Fatalf("unexpected Iceland rejected row: %+v", res.Rows[1])
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("data.serp_enrichment remote_api hot-swap: ok, fallback_local degraded=true, and fail_closed zero DataForSEO calls", func(t *testing.T) {
		t.Run("remote_api 200 OK bypasses DataForSEO", func(t *testing.T) {
			dfsSrv := dummyvendor.New(t)
			var remoteCalls atomic.Int32
			remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/capabilities/"+domain.CapDataSERPEnrichment {
					http.NotFound(w, r)
					return
				}
				remoteCalls.Add(1)
				writeJSONResponse(w, http.StatusOK, []byte(`{
					"status":"ok",
					"capability":"data.serp_enrichment",
					"schema_version":"v1",
					"result":{
						"keywords":[
							{"keyword":"b2b crm software","search_volume":7700,"difficulty":68,"cpc":15.5,"competition":0.74,"intent":"commercial","source":"remote"}
						]
					},
					"meta":{"provider_version":"remote-v1","latency_ms":12,"degraded":false}
				}`))
			}))
			t.Cleanup(remoteSrv.Close)

			h := newTestKeywordsHarness(t, dfsSrv.URL(), nil, 25.0, 5.0)
			reg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        remoteSrv.URL,
				APIKey:         "test-swap-key-0000",
				FallbackPolicy: config.FallbackPolicyFailClosed,
				TimeoutMS:      2000,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataSERPEnrichment: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{
				SearchDataEnricher: external.NewLocalSearchDataEnricher(h.dfs, h.guard),
			}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			h.registry = reg

			res, err := h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
				ProjectID: h.project.ID,
				Keywords:  []string{"b2b crm software"},
			})
			if err != nil {
				t.Fatalf("GetKeywordMetrics(remote ok) error = %v", err)
			}
			if res.Degraded {
				t.Fatal("Degraded = true, want false on remote 200 OK")
			}
			if len(res.Rows) != 1 || res.Rows[0].SearchVolume == nil || *res.Rows[0].SearchVolume != 7700 {
				t.Fatalf("unexpected remote rows: %+v", res.Rows)
			}
			if len(dfsSrv.Calls()) != 0 {
				t.Fatalf("remote 200 OK made %d DataForSEO calls, want 0", len(dfsSrv.Calls()))
			}

			// EstimateOnly in remote_api mode makes 0 remote and 0 DataForSEO calls.
			_, estErr := h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
				ProjectID:    h.project.ID,
				Keywords:     []string{"b2b crm software"},
				EstimateOnly: true,
			})
			var estOnly *external.EstimateOnlyError
			if !errors.As(estErr, &estOnly) {
				t.Fatalf("remote_api estimate_only err = %v, want *external.EstimateOnlyError", estErr)
			}
			if len(dfsSrv.Calls()) != 0 {
				t.Fatalf("remote_api estimate_only made %d DataForSEO calls, want 0", len(dfsSrv.Calls()))
			}
			if remoteCalls.Load() != 1 {
				t.Fatalf("remote_api estimate_only triggered extra remote call: count = %d, want 1", remoteCalls.Load())
			}
		})

		t.Run("remote_api fallback_local on 503 surfaces Degraded=true", func(t *testing.T) {
			dfsSrv := dummyvendor.New(t)
			dfsSrv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-keyword-overview-200"))

			remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSONResponse(w, http.StatusServiceUnavailable, []byte(`{"error":"upstream overloaded"}`))
			}))
			t.Cleanup(remoteSrv.Close)

			h := newTestKeywordsHarness(t, dfsSrv.URL(), nil, 25.0, 5.0)
			reg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        remoteSrv.URL,
				APIKey:         "test-swap-key-0000",
				FallbackPolicy: config.FallbackPolicyFallbackLocal,
				TimeoutMS:      2000,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataSERPEnrichment: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{
				SearchDataEnricher: external.NewLocalSearchDataEnricher(h.dfs, h.guard),
			}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			h.registry = reg

			res, err := h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
				ProjectID: h.project.ID,
				Keywords:  []string{"b2b crm software"},
			})
			if err != nil {
				t.Fatalf("GetKeywordMetrics(fallback_local) error = %v", err)
			}
			if !res.Degraded {
				t.Fatal("Degraded = false, want true when fallback_local succeeded after remote 503")
			}
			if len(res.Rows) != 1 || res.Rows[0].SearchVolume == nil || *res.Rows[0].SearchVolume != 5400 {
				t.Fatalf("unexpected fallback rows: %+v", res.Rows)
			}
			dfsSrv.AssertPositiveCallBudget(t, 1)
		})

		t.Run("remote_api fail_closed on 503 returns remote error with zero DataForSEO calls for both GetKeywordMetrics and RefreshSavedKeywordMetrics", func(t *testing.T) {
			dfsSrv := dummyvendor.New(t)
			remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSONResponse(w, http.StatusServiceUnavailable, []byte(`{"error":"upstream down"}`))
			}))
			t.Cleanup(remoteSrv.Close)

			h := newTestKeywordsHarness(t, dfsSrv.URL(), nil, 25.0, 5.0)
			reg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        remoteSrv.URL,
				APIKey:         "test-swap-key-0000",
				FallbackPolicy: config.FallbackPolicyFailClosed,
				TimeoutMS:      2000,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataSERPEnrichment: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{
				SearchDataEnricher: external.NewLocalSearchDataEnricher(h.dfs, h.guard),
			}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			h.registry = reg

			ctx := context.Background()
			_, err = h.svc.GetKeywordMetrics(ctx, keywords.GetKeywordMetricsInput{
				ProjectID: h.project.ID,
				Keywords:  []string{"b2b crm software"},
			})
			if !errors.Is(err, domain.ErrRemoteUnavailable) {
				t.Fatalf("GetKeywordMetrics(fail_closed) err = %v, want ErrRemoteUnavailable", err)
			}

			_, saveErr := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
				ProjectID:    h.project.ID,
				Keywords:     []string{"b2b crm software"},
				LocationCode: 2840,
				LanguageCode: "en",
			})
			if saveErr != nil {
				t.Fatalf("SaveKeywords: %v", saveErr)
			}
			_, err = h.svc.RefreshSavedKeywordMetrics(ctx, keywords.RefreshSavedMetricsInput{
				ProjectID: h.project.ID,
			})
			if !errors.Is(err, domain.ErrRemoteUnavailable) {
				t.Fatalf("RefreshSavedKeywordMetrics(fail_closed) err = %v, want ErrRemoteUnavailable", err)
			}

			if len(dfsSrv.Calls()) != 0 {
				t.Fatalf("fail_closed made %d DataForSEO calls, want 0", len(dfsSrv.Calls()))
			}
		})

		t.Run("remote_api fallback_local >700 keywords scopes idempotency key per chunk without ErrConflict", func(t *testing.T) {
			var mu sync.Mutex
			var labsBatchSizes []int

			dfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v3/dataforseo_labs/google/keyword_overview/live" {
					http.NotFound(w, r)
					return
				}
				raw, _ := io.ReadAll(r.Body)
				reqObj := decodeTaskRequestBody(t, raw)
				kwsRaw, _ := reqObj["keywords"].([]any)
				mu.Lock()
				labsBatchSizes = append(labsBatchSizes, len(kwsRaw))
				mu.Unlock()
				items := make([]map[string]any, 0, len(kwsRaw))
				for i, kwAny := range kwsRaw {
					kw := kwAny.(string)
					items = append(items, map[string]any{
						"keyword": kw,
						"keyword_info": map[string]any{
							"search_volume": 500 + i,
							"cpc":           4.5,
							"competition":   0.5,
						},
						"keyword_properties": map[string]any{"keyword_difficulty": 40},
						"search_intent_info": map[string]any{"main_intent": "commercial"},
					})
				}
				cost := 0.012 + float64(len(kwsRaw))*0.00012
				writeJSONResponse(w, http.StatusOK, makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_overview", "live"},
					cost,
					map[string]any{"items": items},
				))
			}))
			t.Cleanup(dfsSrv.Close)

			remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSONResponse(w, http.StatusServiceUnavailable, []byte(`{"error":"remote overloaded"}`))
			}))
			t.Cleanup(remoteSrv.Close)

			h := newTestKeywordsHarness(t, dfsSrv.URL, nil, 25.0, 5.0)
			reg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        remoteSrv.URL,
				APIKey:         "test-swap-key-0000",
				FallbackPolicy: config.FallbackPolicyFallbackLocal,
				TimeoutMS:      2000,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataSERPEnrichment: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{
				SearchDataEnricher: external.NewLocalSearchDataEnricher(h.dfs, h.guard),
			}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			h.registry = reg

			kws := make([]string, 750)
			for i := range kws {
				kws[i] = fmt.Sprintf("b2b fallback term %04d", i)
			}

			idemCtx := external.WithIdempotencyKey(context.Background(), "remote-fallback-metrics-1")
			res, err := h.svc.GetKeywordMetrics(idemCtx, keywords.GetKeywordMetricsInput{
				ProjectID: h.project.ID,
				Keywords:  kws,
			})
			if err != nil {
				t.Fatalf("GetKeywordMetrics(>700 fallback_local with idempotency key) error = %v", err)
			}
			if !res.Degraded || len(res.Rows) != 750 || res.MissingVolumeCount != 0 {
				t.Fatalf("got Degraded=%v len=%d Missing=%d, want true/750/0", res.Degraded, len(res.Rows), res.MissingVolumeCount)
			}
			if !slices.Equal(labsBatchSizes, []int{700, 50}) {
				t.Fatalf("labsBatchSizes = %v, want [700 50]", labsBatchSizes)
			}

			page, lErr := h.guard.ListLedger(context.Background(), external.LedgerListQuery{
				ProjectID: &h.project.ID,
				Channel:   "paid",
				Limit:     10,
			})
			if lErr != nil {
				t.Fatalf("ListLedger: %v", lErr)
			}
			if len(page.Entries) != 2 {
				t.Fatalf("paid ledger entries = %d, want 2", len(page.Entries))
			}
			seenKeys := make(map[string]struct{}, 2)
			for _, e := range page.Entries {
				if e.IdempotencyKey == nil || !strings.HasPrefix(*e.IdempotencyKey, "remote-fallback-metrics-1:serp-enrich:") {
					t.Errorf("unexpected scoped idempotency_key: %v", e.IdempotencyKey)
				} else {
					seenKeys[*e.IdempotencyKey] = struct{}{}
				}
			}
			if len(seenKeys) != 2 {
				t.Fatalf("expected 2 distinct scoped idempotency keys, got %v", seenKeys)
			}
		})

		t.Run("remote_api fallback_local enforces aggregate MaxCostUSD across >700-keyword chunks and multi-group refresh", func(t *testing.T) {
			var dfsCalls atomic.Int32
			var remoteCalls atomic.Int32

			dfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dfsCalls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				reqObj := decodeTaskRequestBody(t, raw)
				kwsRaw, _ := reqObj["keywords"].([]any)
				switch r.URL.Path {
				case "/v3/dataforseo_labs/google/keyword_overview/live":
					items := make([]map[string]any, 0, len(kwsRaw))
					for _, kwAny := range kwsRaw {
						kw := kwAny.(string)
						items = append(items, map[string]any{
							"keyword":            kw,
							"keyword_info":       map[string]any{"search_volume": 600, "cpc": 5.0, "competition": 0.4},
							"keyword_properties": map[string]any{"keyword_difficulty": 45},
							"search_intent_info": map[string]any{"main_intent": "commercial"},
						})
					}
					cost := 0.012 + float64(len(kwsRaw))*0.00012
					writeJSONResponse(w, http.StatusOK, makeLabsEnvelope(
						[]string{"v3", "dataforseo_labs", "google", "keyword_overview", "live"},
						cost,
						map[string]any{"items": items},
					))
				case "/v3/keywords_data/google_ads/search_volume/live":
					rows := make([]map[string]any, 0, len(kwsRaw))
					for _, kwAny := range kwsRaw {
						rows = append(rows, map[string]any{
							"keyword":           kwAny.(string),
							"search_volume":     200,
							"cpc":               3.0,
							"competition_index": 30,
						})
					}
					writeJSONResponse(w, http.StatusOK, makeAdsEnvelope(
						[]string{"v3", "keywords_data", "google_ads", "search_volume", "live"},
						0.09,
						rows,
					))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(dfsSrv.Close)

			remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				remoteCalls.Add(1)
				writeJSONResponse(w, http.StatusServiceUnavailable, []byte(`{"error":"remote down"}`))
			}))
			t.Cleanup(remoteSrv.Close)

			h := newTestKeywordsHarness(t, dfsSrv.URL, nil, 25.0, 5.0)
			reg, err := provider.NewRegistry(config.APISwapConfig{
				BaseURL:        remoteSrv.URL,
				APIKey:         "test-swap-key-0000",
				FallbackPolicy: config.FallbackPolicyFallbackLocal,
				TimeoutMS:      2000,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapDataSERPEnrichment: {Mode: config.ModeRemoteAPI},
				},
			}, provider.LocalImplementations{
				SearchDataEnricher: external.NewLocalSearchDataEnricher(h.dfs, h.guard),
			}, provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()))
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			h.registry = reg

			// 750 Labs keywords: chunk 0 = $0.096, chunk 1 = $0.018 (aggregate $0.114).
			// With MaxCostUSD = $0.10, chunk 0 degrades ($0.096) and chunk 1 MUST reject with ErrBudgetExceeded before starting.
			kws := make([]string, 750)
			for i := range kws {
				kws[i] = fmt.Sprintf("b2b cap term %04d", i)
			}
			_, err = h.svc.GetKeywordMetrics(context.Background(), keywords.GetKeywordMetricsInput{
				ProjectID:  h.project.ID,
				Keywords:   kws,
				MaxCostUSD: float64Ptr(0.10),
			})
			if !errors.Is(err, domain.ErrBudgetExceeded) {
				t.Fatalf("GetKeywordMetrics(>700 fallback cap) err = %v, want ErrBudgetExceeded", err)
			}
			if dfsCalls.Load() != 1 || remoteCalls.Load() != 1 {
				t.Fatalf("expected chunk 1 rejected before egress: dfsCalls=%d remoteCalls=%d, want 1/1", dfsCalls.Load(), remoteCalls.Load())
			}

			sum, sErr := h.guard.Summary(context.Background(), external.BudgetSummaryQuery{ProjectID: &h.project.ID})
			if sErr != nil {
				t.Fatalf("Summary: %v", sErr)
			}
			if sum.TodaySpendUSD > 0.10+1e-9 {
				t.Fatalf("aggregate fallback spend %.6f exceeded MaxCostUSD 0.10", sum.TodaySpendUSD)
			}

			// Multi-group RefreshSavedKeywordMetrics in remote_api + fallback_local (sorted by location_code ASC):
			// Group 1 (2352/is, 2 kws) = $0.09, Group 2 (2840/en, 2 kws) = $0.01224 (aggregate $0.10224).
			// With MaxCostUSD = $0.095, Group 1 degrades ($0.09, remaining $0.005) and Group 2 MUST reject before starting.
			dfsCalls.Store(0)
			remoteCalls.Store(0)
			ctx := context.Background()
			if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
				ProjectID: h.project.ID, Keywords: []string{"b2b crm cap a", "b2b crm cap b"}, LocationCode: 2840, LanguageCode: "en",
			}); err != nil {
				t.Fatalf("SaveKeywords US: %v", err)
			}
			if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
				ProjectID: h.project.ID, Keywords: []string{"iceland cap a", "iceland cap b"}, LocationCode: 2352, LanguageCode: "is",
			}); err != nil {
				t.Fatalf("SaveKeywords IS: %v", err)
			}

			_, err = h.svc.RefreshSavedKeywordMetrics(
				external.WithIdempotencyKey(ctx, "refresh-fallback-cap-1"),
				keywords.RefreshSavedMetricsInput{
					ProjectID:  h.project.ID,
					MaxCostUSD: float64Ptr(0.095),
				},
			)
			if !errors.Is(err, domain.ErrBudgetExceeded) {
				t.Fatalf("RefreshSavedKeywordMetrics(multi-group fallback cap) err = %v, want ErrBudgetExceeded", err)
			}
			if dfsCalls.Load() != 1 || remoteCalls.Load() != 1 {
				t.Fatalf("expected group 2 rejected before egress: dfsCalls=%d remoteCalls=%d, want 1/1", dfsCalls.Load(), remoteCalls.Load())
			}
		})
	})

	t.Run("RefreshSavedKeywordMetrics groups by (location_code, language_code), batches at 700, and upserts in 100-row chunks", func(t *testing.T) {
		var mu sync.Mutex
		var labsBatchSizes []int
		var adsBatchSizes []int

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			reqObj := decodeTaskRequestBody(t, raw)
			kwsRaw, _ := reqObj["keywords"].([]any)
			switch r.URL.Path {
			case "/v3/dataforseo_labs/google/keyword_overview/live":
				mu.Lock()
				labsBatchSizes = append(labsBatchSizes, len(kwsRaw))
				mu.Unlock()
				items := make([]map[string]any, 0, len(kwsRaw))
				for i, kwAny := range kwsRaw {
					kw := kwAny.(string)
					items = append(items, map[string]any{
						"keyword": kw,
						"keyword_info": map[string]any{
							"search_volume": 1000 + i,
							"cpc":           5.5,
							"competition":   0.4,
						},
						"keyword_properties": map[string]any{"keyword_difficulty": 42},
						"search_intent_info": map[string]any{"main_intent": "commercial"},
					})
				}
				writeJSONResponse(w, http.StatusOK, makeLabsEnvelope(
					[]string{"v3", "dataforseo_labs", "google", "keyword_overview", "live"},
					0.02,
					map[string]any{"items": items},
				))
			case "/v3/keywords_data/google_ads/search_volume/live":
				mu.Lock()
				adsBatchSizes = append(adsBatchSizes, len(kwsRaw))
				mu.Unlock()
				rows := make([]map[string]any, 0, len(kwsRaw))
				for _, kwAny := range kwsRaw {
					kw := kwAny.(string)
					rows = append(rows, map[string]any{
						"keyword":           kw,
						"search_volume":     250,
						"cpc":               3.25,
						"competition_index": 35,
					})
				}
				writeJSONResponse(w, http.StatusOK, makeAdsEnvelope(
					[]string{"v3", "keywords_data", "google_ads", "search_volume", "live"},
					0.09,
					rows,
				))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)

		h := newTestKeywordsHarness(t, ts.URL, nil, 25.0, 5.0)
		ctx := context.Background()

		// Empty saved keywords with estimate_only=true returns $0 EstimateOnlyError (Decision D1).
		_, emptyEstErr := h.svc.RefreshSavedKeywordMetrics(ctx, keywords.RefreshSavedMetricsInput{
			ProjectID:    h.project.ID,
			EstimateOnly: true,
		})
		var emptyEst *external.EstimateOnlyError
		if !errors.As(emptyEstErr, &emptyEst) || emptyEst.Estimate.EstimatedUSD != 0 {
			t.Fatalf("empty refresh estimate_only = %v, want EstimateOnlyError($0)", emptyEstErr)
		}

		// Seed 750 keywords in (2840, "en") (saved in two <=500 batches) + 2 keywords in (2352, "is")!
		enBatch1 := make([]string, 400)
		for i := range enBatch1 {
			enBatch1[i] = fmt.Sprintf("b2b refresh term %04d", i)
		}
		enBatch2 := make([]string, 350)
		for i := range enBatch2 {
			enBatch2[i] = fmt.Sprintf("b2b refresh term %04d", 400+i)
		}
		if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: h.project.ID, Keywords: enBatch1, LocationCode: 2840, LanguageCode: "en",
		}); err != nil {
			t.Fatalf("SaveKeywords enBatch1: %v", err)
		}
		if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: h.project.ID, Keywords: enBatch2, LocationCode: 2840, LanguageCode: "en",
		}); err != nil {
			t.Fatalf("SaveKeywords enBatch2: %v", err)
		}
		if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: h.project.ID, Keywords: []string{"iceland b2b crm", "iceland saas"}, LocationCode: 2352, LanguageCode: "is",
		}); err != nil {
			t.Fatalf("SaveKeywords is: %v", err)
		}

		// MaxCostUSD below multi-group total rejects upfront at 0 outbound calls.
		_, budgetErr := h.svc.RefreshSavedKeywordMetrics(ctx, keywords.RefreshSavedMetricsInput{
			ProjectID:  h.project.ID,
			MaxCostUSD: float64Ptr(0.05),
		})
		if !errors.Is(budgetErr, domain.ErrBudgetExceeded) {
			t.Fatalf("RefreshSavedKeywordMetrics(tight cap) err = %v, want ErrBudgetExceeded", budgetErr)
		}
		if len(labsBatchSizes) != 0 || len(adsBatchSizes) != 0 {
			t.Fatalf("tight cap made outbound calls: labs=%v ads=%v", labsBatchSizes, adsBatchSizes)
		}

		// Full refresh across both markets (including a caller idempotency key to prove multi-batch scoping)!
		refreshCtx := external.WithIdempotencyKey(ctx, "refresh-job-key-1")
		res, err := h.svc.RefreshSavedKeywordMetrics(refreshCtx, keywords.RefreshSavedMetricsInput{
			ProjectID: h.project.ID,
		})
		if err != nil {
			t.Fatalf("RefreshSavedKeywordMetrics error = %v", err)
		}
		if res.Updated != 752 {
			t.Fatalf("Updated = %d, want 752", res.Updated)
		}
		if !slices.Equal(labsBatchSizes, []int{700, 50}) {
			t.Fatalf("labsBatchSizes = %v, want [700 50]", labsBatchSizes)
		}
		if !slices.Equal(adsBatchSizes, []int{2}) {
			t.Fatalf("adsBatchSizes = %v, want [2]", adsBatchSizes)
		}

		// Verify UpsertKeywordMetrics was called strictly in <= 100-row chunks (sum = 752).
		chunkSizes := h.repo.UpsertChunkSizes()
		sumChunks := 0
		for _, sz := range chunkSizes {
			if sz <= 0 || sz > 100 {
				t.Errorf("UpsertKeywordMetrics chunk size %d outside 1..100 (all: %v)", sz, chunkSizes)
			}
			sumChunks += sz
		}
		if sumChunks != 752 {
			t.Errorf("sum(UpsertChunkSizes) = %d, want 752 (chunks=%v)", sumChunks, chunkSizes)
		}

		// Spot-check DB rows via ListSavedKeywords.
		page, err := h.repo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
			ProjectID: h.project.ID,
			Search:    "iceland b2b crm",
			Page:      1,
			PageSize:  10,
		})
		if err != nil {
			t.Fatalf("ListSavedKeywords: %v", err)
		}
		if len(page.Rows) != 1 || page.Rows[0].SearchVolume == nil || *page.Rows[0].SearchVolume != 250 {
			t.Fatalf("iceland saved row after refresh = %+v, want SearchVolume=250", page.Rows)
		}
		if page.Rows[0].Competition == nil || !approxEqual(*page.Rows[0].Competition, 0.35, 1e-9) {
			t.Fatalf("iceland Competition = %v, want 0.35", page.Rows[0].Competition)
		}
	})

	t.Run("RefreshSavedKeywordMetrics filters Google Ads keywords before 700-row batching to match estimate_only and MaxCostUSD", func(t *testing.T) {
		var mu sync.Mutex
		var adsBatchSizes []int

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/keywords_data/google_ads/search_volume/live" {
				http.NotFound(w, r)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			reqObj := decodeTaskRequestBody(t, raw)
			kwsRaw, _ := reqObj["keywords"].([]any)
			mu.Lock()
			adsBatchSizes = append(adsBatchSizes, len(kwsRaw))
			mu.Unlock()

			rows := make([]map[string]any, 0, len(kwsRaw))
			for _, kwAny := range kwsRaw {
				kw := kwAny.(string)
				rows = append(rows, map[string]any{
					"keyword":           kw,
					"search_volume":     250,
					"cpc":               2.5,
					"competition_index": 40,
				})
			}
			writeJSONResponse(w, http.StatusOK, makeAdsEnvelope(
				[]string{"v3", "keywords_data", "google_ads", "search_volume", "live"},
				0.09,
				rows,
			))
		}))
		t.Cleanup(ts.Close)

		h := newTestKeywordsHarness(t, ts.URL, nil, 25.0, 5.0)
		ctx := context.Background()

		// Seed 1,000 Iceland (2352, Google Ads) keywords: 650 valid Ads keywords + 350 Ads-rejected keywords (containing '?').
		batch1 := make([]string, 0, 500)
		for i := 0; i < 500; i++ {
			batch1 = append(batch1, fmt.Sprintf("iceland valid kw %04d", i))
		}
		batch2 := make([]string, 0, 500)
		for i := 500; i < 650; i++ {
			batch2 = append(batch2, fmt.Sprintf("iceland valid kw %04d", i))
		}
		for i := 0; i < 350; i++ {
			batch2 = append(batch2, fmt.Sprintf("iceland invalid kw? %04d", i))
		}
		if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: h.project.ID, Keywords: batch1, LocationCode: 2352, LanguageCode: "is",
		}); err != nil {
			t.Fatalf("SaveKeywords batch1: %v", err)
		}
		if _, err := h.repo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
			ProjectID: h.project.ID, Keywords: batch2, LocationCode: 2352, LanguageCode: "is",
		}); err != nil {
			t.Fatalf("SaveKeywords batch2: %v", err)
		}

		// Pre-flight estimate_only must report exactly 1 Google Ads batch ($0.09) with 0 egress.
		_, estErr := h.svc.RefreshSavedKeywordMetrics(ctx, keywords.RefreshSavedMetricsInput{
			ProjectID:    h.project.ID,
			EstimateOnly: true,
		})
		var estOnly *external.EstimateOnlyError
		if !errors.As(estErr, &estOnly) {
			t.Fatalf("estimate_only err = %v, want *external.EstimateOnlyError", estErr)
		}
		if !approxEqual(estOnly.Estimate.EstimatedUSD, 0.09, 1e-9) {
			t.Fatalf("estimate_only EstimatedUSD = %.6f, want 0.09", estOnly.Estimate.EstimatedUSD)
		}
		if len(adsBatchSizes) != 0 {
			t.Fatalf("estimate_only made outbound calls: %v", adsBatchSizes)
		}

		// Executing with MaxCostUSD == pre-flight estimate MUST issue exactly 1 Ads batch (650 keywords),
		// stay within $0.09 spend, and upsert all 1,000 rows cleanly (650 with metrics + 350 null rows).
		res, err := h.svc.RefreshSavedKeywordMetrics(
			external.WithIdempotencyKey(ctx, "refresh-ads-mixed-1"),
			keywords.RefreshSavedMetricsInput{
				ProjectID:  h.project.ID,
				MaxCostUSD: float64Ptr(estOnly.Estimate.EstimatedUSD),
			},
		)
		if err != nil {
			t.Fatalf("RefreshSavedKeywordMetrics(MaxCostUSD==estimate) err = %v", err)
		}
		if res.Updated != 1000 {
			t.Fatalf("Updated = %d, want 1000", res.Updated)
		}
		if !approxEqual(res.EstimatedCostUSD, 0.09, 1e-9) {
			t.Fatalf("EstimatedCostUSD = %.6f, want 0.09", res.EstimatedCostUSD)
		}
		if !slices.Equal(adsBatchSizes, []int{650}) {
			t.Fatalf("adsBatchSizes = %v, want [650] (exact 1 Google Ads batch)", adsBatchSizes)
		}

		sum, sErr := h.guard.Summary(ctx, external.BudgetSummaryQuery{ProjectID: &h.project.ID})
		if sErr != nil {
			t.Fatalf("Summary: %v", sErr)
		}
		if sum.TodaySpendUSD > 0.09+1e-9 {
			t.Fatalf("TodaySpendUSD = %.6f, want <= 0.09", sum.TodaySpendUSD)
		}

		validPage, err := h.repo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
			ProjectID: h.project.ID,
			Search:    "iceland valid kw 0000",
			Page:      1,
			PageSize:  10,
		})
		if err != nil || len(validPage.Rows) != 1 || validPage.Rows[0].SearchVolume == nil || *validPage.Rows[0].SearchVolume != 250 {
			t.Fatalf("valid Ads row after refresh = %+v (err=%v), want SearchVolume=250", validPage.Rows, err)
		}
		rejPage, err := h.repo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
			ProjectID: h.project.ID,
			Search:    "iceland invalid kw? 0000",
			Page:      1,
			PageSize:  10,
		})
		if err != nil || len(rejPage.Rows) != 1 || rejPage.Rows[0].SearchVolume != nil || rejPage.Rows[0].FetchedAt == nil {
			t.Fatalf("rejected Ads row after refresh = %+v (err=%v), want SearchVolume=nil with non-nil FetchedAt", rejPage.Rows, err)
		}
	})
}
