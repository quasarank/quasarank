package external_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"

	"github.com/quasarank/quasarank/internal/infra/external"
)

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal inline cassette body: %v", err)
	}
	return json.RawMessage(b)
}

func newTestDataForSEOClientWithCache(
	t *testing.T,
	store domain.SpendLedgerStore,
	cache *filecache.Store,
	settings external.RuntimeSettings,
	clk *fakeclock.Clock,
	opts ...external.DataForSEOOption,
) (*external.DataForSEOClient, *external.BudgetGuard) {
	t.Helper()
	sp := staticSettingsProvider{settings: settings}
	guard := external.NewBudgetGuard(store, sp, external.WithBudgetClock(clk.Now))

	baseOpts := []external.DataForSEOOption{
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
			netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
		)),
		external.WithDataForSEOLargeNetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
			netguard.WithMaxBodyBytes(external.MaxLargeResponseBytes),
		)),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	}
	baseOpts = append(baseOpts, opts...)
	return external.NewDataForSEOClient(sp, guard, cache, baseOpts...), guard
}

func listAllLedgerEntries(t *testing.T, store domain.SpendLedgerStore) []domain.SpendLedgerEntry {
	t.Helper()
	entries, _, err := store.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 100})
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	return entries
}

func assertAllEntriesFreeZeroCost(t *testing.T, store domain.SpendLedgerStore, wantMin int) {
	t.Helper()
	entries := listAllLedgerEntries(t, store)
	if len(entries) < wantMin {
		t.Fatalf("expected at least %d free spend_ledger rows, got %d", wantMin, len(entries))
	}
	for i, e := range entries {
		if e.Channel != "free" {
			t.Fatalf("entry[%d].Channel = %q, want free (endpoint=%s, op=%s)", i, e.Channel, e.Endpoint, e.Operation)
		}
		if e.EstimatedUSD != 0 {
			t.Fatalf("entry[%d].EstimatedUSD = %v, want 0", i, e.EstimatedUSD)
		}
		if e.ActualUSD == nil || *e.ActualUSD != 0 {
			t.Fatalf("entry[%d].ActualUSD = %v, want 0", i, e.ActualUSD)
		}
		if e.ChargedOnParseError {
			t.Fatalf("entry[%d].ChargedOnParseError = true, want false", i)
		}
	}
}

func TestFreeChannels_AllFiveAndSelfCheckSucceedAtZeroDailyBudget(t *testing.T) {
	t.Run("paid call blocked at zero daily budget while free channels bypass", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("DoPaid err = %v, want domain.ErrBudgetExceeded", err)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls when daily budget is 0, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
		srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("channel 1 FetchTaskResult validates path and maps task status states", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk)

		// Invalid paths must be rejected with ErrValidation and zero egress.
		for _, badPath := range []string{
			"",
			"/v3/backlinks/summary/live",
			"/v3/serp/google/organic/task_post",
			"/v3/../task_get/12345",
			"/v3/serp/google/organic/task_get/advanced/bad/extra",
			"/v2/serp/google/organic/task_get/advanced/12345",
		} {
			if _, err := client.FetchTaskResult(context.Background(), badPath); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("FetchTaskResult(%q) err = %v, want domain.ErrValidation", badPath, err)
			}
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls for invalid task_get paths, got %d", len(srv.Calls()))
		}

		validPath := "/v3/serp/google/organic/task_get/advanced/01010101-0000-0000-0000-000000000099"
		cases := []struct {
			name          string
			taskStatus    int
			taskMsg       string
			result        []any
			wantState     external.TaskState
			wantRetryable bool
			wantEmptyRes  bool
		}{
			{
				name:          "20100 pending",
				taskStatus:    20100,
				taskMsg:       "Task Created.",
				wantState:     external.TaskStatePending,
				wantRetryable: false,
			},
			{
				name:          "40601 pending",
				taskStatus:    40601,
				taskMsg:       "Task Handed.",
				wantState:     external.TaskStatePending,
				wantRetryable: false,
			},
			{
				name:          "40602 pending",
				taskStatus:    40602,
				taskMsg:       "Task In Queue.",
				wantState:     external.TaskStatePending,
				wantRetryable: false,
			},
			{
				name:          "40501 no search results completed empty",
				taskStatus:    40501,
				taskMsg:       "No Search Results.",
				result:        []any{map[string]any{"unexpected": true}},
				wantState:     external.TaskStateCompleted,
				wantRetryable: false,
				wantEmptyRes:  true,
			},
			{
				name:          "20000 completed",
				taskStatus:    20000,
				taskMsg:       "Ok.",
				result:        []any{map[string]any{"keyword": "b2b saas"}},
				wantState:     external.TaskStateCompleted,
				wantRetryable: false,
			},
			{
				name:          "50301 flake failed retryable",
				taskStatus:    50301,
				taskMsg:       "Backend temporarily unavailable.",
				wantState:     external.TaskStateFailed,
				wantRetryable: true,
			},
			{
				name:          "40400 terminal failed non-retryable",
				taskStatus:    40400,
				taskMsg:       "Task Not Found.",
				wantState:     external.TaskStateFailed,
				wantRetryable: false,
			},
		}

		for _, tc := range cases {
			srv.Enqueue(dummyvendor.Cassette{
				Vendor:     "dataforseo_v3",
				Name:       "task-get-" + tc.name,
				Provenance: "inline task_get test fixture",
				Request:    dummyvendor.RequestSpec{Method: http.MethodGet, Path: validPath},
				Response: dummyvendor.ResponseSpec{
					Status:  http.StatusOK,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body: mustRawJSON(t, map[string]any{
						"status_code":    20000,
						"status_message": "Ok.",
						"cost":           0,
						"tasks_count":    1,
						"tasks_error":    0,
						"tasks": []any{
							map[string]any{
								"id":             "01010101-0000-0000-0000-000000000099",
								"status_code":    tc.taskStatus,
								"status_message": tc.taskMsg,
								"cost":           0,
								"result":         tc.result,
							},
						},
					}),
				},
			})

			out, err := client.FetchTaskResult(context.Background(), validPath)
			if err != nil {
				t.Fatalf("%s: FetchTaskResult error = %v", tc.name, err)
			}
			if out.State != tc.wantState {
				t.Fatalf("%s: State = %q, want %q", tc.name, out.State, tc.wantState)
			}
			if out.Retryable != tc.wantRetryable {
				t.Fatalf("%s: Retryable = %v, want %v", tc.name, out.Retryable, tc.wantRetryable)
			}
			if out.UpstreamStatusCode != tc.taskStatus {
				t.Fatalf("%s: UpstreamStatusCode = %d, want %d", tc.name, out.UpstreamStatusCode, tc.taskStatus)
			}
			if tc.wantEmptyRes && len(out.Task.Result) != 0 {
				t.Fatalf("%s: expected empty Task.Result on no search results, got %d", tc.name, len(out.Task.Result))
			}
			if tc.taskStatus == 20000 && len(out.Task.Result) != 1 {
				t.Fatalf("%s: expected 1 Task.Result item, got %d", tc.name, len(out.Task.Result))
			}
		}

		assertAllEntriesFreeZeroCost(t, store, len(cases))
		srv.AssertPositiveCallBudget(t, len(cases))
	})

	t.Run("channel 2 ResolveGotoURLs chunks 125 URLs 100+25 filters schemes and caches 24h", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		var (
			mu         sync.Mutex
			batchSizes []int
			reqCount   atomic.Int32
		)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/v3/appendix/goto_url_converter" {
				http.Error(w, "unexpected path", http.StatusNotFound)
				return
			}
			var body []struct {
				GotoURLs []string `json:"goto_urls"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			mu.Lock()
			batchSizes = append(batchSizes, len(body[0].GotoURLs))
			mu.Unlock()

			results := make([]map[string]any, 0, len(body[0].GotoURLs))
			for _, u := range body[0].GotoURLs {
				switch u {
				case "https://www.google.com/goto/bad-js":
					results = append(results, map[string]any{"goto_url": u, "url": "javascript:alert(1)"})
				case "https://www.google.com/goto/bad-ftp":
					results = append(results, map[string]any{"goto_url": u, "url": "ftp://files.example.com/a"})
				case "https://www.google.com/goto/unresolved":
					results = append(results, map[string]any{"goto_url": u, "url": ""})
				default:
					results = append(results, map[string]any{"goto_url": u, "url": "https://resolved.example.com/p?src=" + u[len(u)-4:]})
				}
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0,
				"tasks_count":    1,
				"tasks_error":    0,
				"tasks": []any{
					map[string]any{
						"id":             "goto-task-1",
						"status_code":    20000,
						"status_message": "Ok.",
						"cost":           0,
						"result_count":   len(results),
						"result":         results,
					},
				},
			})
		}))
		defer ts.Close()

		client, _ := newTestDataForSEOClientWithCache(t, store, cache, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  ts.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk)

		inputs := make([]string, 0, 128)
		for i := 0; i < 122; i++ {
			inputs = append(inputs, fmt.Sprintf("https://www.google.com/goto/u%04d", i))
		}
		// Add duplicates + 3 edge URLs (total 125 unique URLs).
		inputs = append(inputs,
			"https://www.google.com/goto/u0000",
			"https://www.google.com/goto/bad-js",
			"https://www.google.com/goto/bad-ftp",
			"https://www.google.com/goto/unresolved",
			"   ",
		)

		got, err := client.ResolveGotoURLs(context.Background(), inputs)
		if err != nil {
			t.Fatalf("ResolveGotoURLs failed: %v", err)
		}
		if len(got) != 122 {
			t.Fatalf("resolved count = %d, want 122", len(got))
		}
		if _, exists := got["https://www.google.com/goto/bad-js"]; exists {
			t.Fatalf("non-http javascript: URL must be rejected")
		}
		if _, exists := got["https://www.google.com/goto/bad-ftp"]; exists {
			t.Fatalf("non-http ftp: URL must be rejected")
		}
		if _, exists := got["https://www.google.com/goto/unresolved"]; exists {
			t.Fatalf("empty unresolved URL must be omitted")
		}

		mu.Lock()
		gotBatches := slices.Clone(batchSizes)
		mu.Unlock()
		if !slices.Equal(gotBatches, []int{100, 25}) {
			t.Fatalf("batch sizes = %v, want [100 25]", gotBatches)
		}
		if reqCount.Load() != 2 {
			t.Fatalf("request count = %d, want 2", reqCount.Load())
		}

		// Verify filecache namespace dfs_goto was populated and second call makes 0 upstream requests.
		var cachedVal string
		hit, err := cache.Get("dfs_goto", "https://www.google.com/goto/u0000", 1, &cachedVal)
		if err != nil || !hit || cachedVal == "" {
			t.Fatalf("expected dfs_goto filecache hit, got hit=%v val=%q err=%v", hit, cachedVal, err)
		}

		validOnly := inputs[:122]
		got2, err := client.ResolveGotoURLs(context.Background(), validOnly)
		if err != nil {
			t.Fatalf("second ResolveGotoURLs failed: %v", err)
		}
		if len(got2) != 122 {
			t.Fatalf("cached resolved count = %d, want 122", len(got2))
		}
		if reqCount.Load() != 2 {
			t.Fatalf("expected 0 additional upstream requests on cache hit, got total %d", reqCount.Load())
		}

		assertAllEntriesFreeZeroCost(t, store, 2)
	})

	t.Run("channel 3 FetchUserData direct snapshot", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "user-data-200"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk)

		snap, err := client.FetchUserData(context.Background())
		if err != nil {
			t.Fatalf("FetchUserData failed: %v", err)
		}
		if snap.Provider != "dataforseo" {
			t.Fatalf("Provider = %q, want dataforseo", snap.Provider)
		}
		if snap.Login != "ac***@example.com" {
			t.Fatalf("Login = %q, want masked ac***@example.com", snap.Login)
		}
		if snap.Timezone != "UTC" {
			t.Fatalf("Timezone = %q, want UTC", snap.Timezone)
		}
		assertFloatEqual(t, "MoneyTotal", snap.MoneyTotal, 100.0)
		assertFloatEqual(t, "MoneyBalance", snap.MoneyBalance, 42.75)
		if snap.DayStats["total"] != 1.25 {
			t.Fatalf("DayStats = %+v, want total=1.25", snap.DayStats)
		}
		if snap.MinuteStats["total"] != 0.02 {
			t.Fatalf("MinuteStats = %+v, want total=0.02", snap.MinuteStats)
		}
		if !snap.CheckedAt.Equal(clk.Now().UTC()) {
			t.Fatalf("CheckedAt = %v, want %v", snap.CheckedAt, clk.Now().UTC())
		}
		assertAllEntriesFreeZeroCost(t, store, 1)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("channel 4 FetchSERPLocations validates iso and decodes direct task.result using 32 MiB client", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))

		// Give small netClient a tiny cap (16 bytes) and largeNetClient 32 MiB so the test proves
		// FetchSERPLocations routes through the 32 MiB large client.
		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
				netguard.WithTimeout(15*time.Second),
				netguard.WithMaxBodyBytes(16),
			)),
			external.WithDataForSEOLargeNetGuard(netguard.NewTestClientAllowLoopback(
				netguard.WithTimeout(15*time.Second),
				netguard.WithMaxBodyBytes(external.MaxLargeResponseBytes),
			)),
		)

		for _, badISO := range []string{"", "US", "usa", "u", "12", "../us", "us/evil"} {
			if _, err := client.FetchSERPLocations(context.Background(), badISO); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("FetchSERPLocations(%q) err = %v, want domain.ErrValidation", badISO, err)
			}
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls on invalid ISO codes, got %d", len(srv.Calls()))
		}

		rows, err := client.FetchSERPLocations(context.Background(), "us")
		if err != nil {
			t.Fatalf("FetchSERPLocations(us) failed: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2", len(rows))
		}
		if rows[0].LocationCode != 2840 || rows[0].LocationName != "United States" || rows[0].LocationCodeParent != nil || rows[0].CountryISOCode != "US" || rows[0].LocationType != "Country" {
			t.Fatalf("unexpected row[0]: %+v", rows[0])
		}
		if rows[1].LocationCode != 1014221 || rows[1].LocationCodeParent == nil || *rows[1].LocationCodeParent != 21137 || rows[1].LocationType != "City" {
			t.Fatalf("unexpected row[1]: %+v", rows[1])
		}
		assertAllEntriesFreeZeroCost(t, store, 1)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("channel 5 AI model catalog pins regex tie-breaker caching and transient 503 self-heal", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "ai-models-chatgpt-200"))

		settings := external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}
		client, _ := newTestDataForSEOClientWithCache(t, store, cache, settings, clk)

		// Unknown engine rejected with ErrInvalidModelName.
		if _, err := client.ListAIModelNames(context.Background(), external.AIModelEngine("unknown")); !errors.Is(err, domain.ErrInvalidModelName) {
			t.Fatalf("ListAIModelNames(unknown) err = %v, want domain.ErrInvalidModelName", err)
		}

		// Live fetch populates memory + filecache dfs_ai_models.
		names, err := client.ListAIModelNames(context.Background(), external.EngineChatGPT)
		if err != nil {
			t.Fatalf("ListAIModelNames(chat_gpt) failed: %v", err)
		}
		if !slices.Equal(names, []string{"gpt-5.6-luna", "gpt-5.5"}) {
			t.Fatalf("names = %v, want [gpt-5.6-luna gpt-5.5]", names)
		}
		if len(srv.Calls()) != 1 {
			t.Fatalf("calls = %d, want 1", len(srv.Calls()))
		}

		// Second call hits in-memory cache (0 new HTTP calls).
		latest, err := client.ResolveLatestModelName(context.Background(), external.EngineChatGPT)
		if err != nil || latest != "gpt-5.6-luna" {
			t.Fatalf("ResolveLatestModelName = (%q, %v), want (gpt-5.6-luna, nil)", latest, err)
		}
		if len(srv.Calls()) != 1 {
			t.Fatalf("expected memory cache hit (1 call), got %d", len(srv.Calls()))
		}

		// Fresh client sharing filecache hits disk cache dfs_ai_models (0 new HTTP calls).
		freshClient, _ := newTestDataForSEOClientWithCache(t, store, cache, settings, clk)
		diskNames, err := freshClient.ListAIModelNames(context.Background(), external.EngineChatGPT)
		if err != nil || !slices.Equal(diskNames, []string{"gpt-5.6-luna", "gpt-5.5"}) {
			t.Fatalf("fresh client diskNames = (%v, %v)", diskNames, err)
		}
		if len(srv.Calls()) != 1 {
			t.Fatalf("expected filecache hit (1 call), got %d", len(srv.Calls()))
		}

		// After advancing 1h + 1s, cache expires and re-fetches live.
		clk.Advance(time.Hour + time.Second)
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo_v3",
			Name:       "ai-models-chatgpt-regex-max",
			Provenance: "inline regex version max fixture",
			Request:    dummyvendor.RequestSpec{Method: http.MethodGet, Path: "/v3/ai_optimization/chat_gpt/llm_responses/models"},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body: mustRawJSON(t, map[string]any{
					"status_code": 20000,
					"tasks": []any{
						map[string]any{
							"status_code": 20000,
							"result": []any{
								map[string]any{"model_name": "gpt-5.2"},
								map[string]any{"model_name": "gpt-5.10"},
								map[string]any{"model_name": "gpt-5.4"},
							},
						},
					},
				}),
			},
		})
		latest2, err := client.ResolveLatestModelName(context.Background(), external.EngineChatGPT)
		if err != nil || latest2 != "gpt-5.10" {
			t.Fatalf("regex max ResolveLatestModelName(chat_gpt) = (%q, %v), want (gpt-5.10, nil)", latest2, err)
		}
		if len(srv.Calls()) != 2 {
			t.Fatalf("expected re-fetch after 1h expiry (2 calls), got %d", len(srv.Calls()))
		}

		// Claude pinned vs regex max, Gemini pinned vs regex max, Perplexity fallback tie-breaker.
		engineCases := []struct {
			name   string
			engine external.AIModelEngine
			models []string
			want   string
		}{
			{
				name:   "claude pinned flagship preferred over higher regex",
				engine: external.EngineClaude,
				models: []string{"claude-sonnet-6-1", "claude-sonnet-5", "claude-sonnet-4-6"},
				want:   "claude-sonnet-5",
			},
			{
				name:   "claude regex numeric max when pin absent",
				engine: external.EngineClaude,
				models: []string{"claude-sonnet-4-6", "claude-sonnet-4-10", "claude-sonnet-4-5"},
				want:   "claude-sonnet-4-10",
			},
			{
				name:   "gemini pinned flagship preferred",
				engine: external.EngineGemini,
				models: []string{"gemini-4.0-flash", "gemini-3.5-flash"},
				want:   "gemini-3.5-flash",
			},
			{
				name:   "gemini regex numeric max when pin absent",
				engine: external.EngineGemini,
				models: []string{"gemini-3.2-flash", "gemini-3.10-flash", "gemini-3.4-flash"},
				want:   "gemini-3.10-flash",
			},
			{
				name:   "perplexity fallback tie-breaker prefers first FallbackModelNames present in live catalog",
				engine: external.EnginePerplexity,
				models: []string{"sonar", "sonar-pro"},
				want:   "sonar-pro",
			},
		}
		for _, tc := range engineCases {
			ecStore := newSQLiteTestSpendLedger(t)
			ecSrv := dummyvendor.New(t)
			resRows := make([]any, 0, len(tc.models))
			for _, m := range tc.models {
				resRows = append(resRows, map[string]any{"model_name": m})
			}
			ecSrv.Enqueue(dummyvendor.Cassette{
				Vendor:     "dataforseo_v3",
				Name:       "ai-models-" + tc.name,
				Provenance: "inline model selection fixture",
				Request:    dummyvendor.RequestSpec{Method: http.MethodGet, Path: fmt.Sprintf("/v3/ai_optimization/%s/llm_responses/models", tc.engine)},
				Response: dummyvendor.ResponseSpec{
					Status:  http.StatusOK,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body: mustRawJSON(t, map[string]any{
						"status_code": 20000,
						"tasks":       []any{map[string]any{"status_code": 20000, "result": resRows}},
					}),
				},
			})
			ecClient, _ := newTestDataForSEOClient(t, ecStore, external.RuntimeSettings{
				DataForSEOLogin:    "acct@example.com",
				DataForSEOPassword: "canary-dfs-password",
				DataForSEOBaseURL:  ecSrv.URL(),
				DailyUSDLimit:      0.0,
			}, clk)
			gotModel, err := ecClient.ResolveLatestModelName(context.Background(), tc.engine)
			if err != nil {
				t.Fatalf("%s: ResolveLatestModelName error = %v", tc.name, err)
			}
			if gotModel != tc.want {
				t.Fatalf("%s: got %q, want %q", tc.name, gotModel, tc.want)
			}
			// Chosen model must validate against the live catalog.
			if err := ecClient.ValidateModelName(context.Background(), tc.engine, gotModel); err != nil {
				t.Fatalf("%s: ValidateModelName(%q) failed: %v", tc.name, gotModel, err)
			}
			assertAllEntriesFreeZeroCost(t, ecStore, 1)
			ecSrv.AssertPositiveCallBudget(t, 1)
		}

		// Transient 503 falls back to snapshot WITHOUT caching failure, and next call self-heals.
		healStore := newSQLiteTestSpendLedger(t)
		healCache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
		var failMode atomic.Bool
		failMode.Store(true)
		var healReqs atomic.Int32
		healTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healReqs.Add(1)
			if failMode.Load() {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 20000,
				"tasks": []any{
					map[string]any{
						"status_code": 20000,
						"result":      []any{map[string]any{"model_name": "claude-sonnet-5-recovered"}},
					},
				},
			})
		}))
		defer healTS.Close()

		healClient, _ := newTestDataForSEOClientWithCache(t, healStore, healCache, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  healTS.URL,
			DailyUSDLimit:      0.0,
		}, clk)

		fallbackNames, err := healClient.ListAIModelNames(context.Background(), external.EngineClaude)
		if err != nil {
			t.Fatalf("ListAIModelNames on 503 error = %v", err)
		}
		if !slices.Equal(fallbackNames, external.FallbackModelNames[external.EngineClaude]) {
			t.Fatalf("fallbackNames = %v, want %v", fallbackNames, external.FallbackModelNames[external.EngineClaude])
		}
		// Failure must NOT be cached in filecache.
		var diskProbe []string
		if hit, _ := healCache.Get("dfs_ai_models", string(external.EngineClaude), 1, &diskProbe); hit {
			t.Fatalf("transient 503 fallback must NOT be written to filecache")
		}

		// Upstream recovers -> next call fetches live and recovers immediately (without advancing clock).
		failMode.Store(false)
		recovered, err := healClient.ListAIModelNames(context.Background(), external.EngineClaude)
		if err != nil {
			t.Fatalf("ListAIModelNames after recovery error = %v", err)
		}
		if !slices.Equal(recovered, []string{"claude-sonnet-5-recovered"}) {
			t.Fatalf("recovered = %v, want [claude-sonnet-5-recovered]", recovered)
		}
		assertAllEntriesFreeZeroCost(t, healStore, 2)
		assertAllEntriesFreeZeroCost(t, store, 2)
		srv.AssertPositiveCallBudget(t, 2)

		// Singleflight: 10 concurrent goroutines for one engine issue exactly 1 upstream GET.
		sfStore := newSQLiteTestSpendLedger(t)
		var sfHits atomic.Int32
		gate := make(chan struct{})
		sfTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sfHits.Add(1)
			<-gate
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 20000,
				"tasks": []any{
					map[string]any{
						"status_code": 20000,
						"result":      []any{map[string]any{"model_name": "gemini-3.5-flash"}},
					},
				},
			})
		}))
		defer sfTS.Close()

		sfClient, _ := newTestDataForSEOClient(t, sfStore, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  sfTS.URL,
			DailyUSDLimit:      0.0,
		}, clk)

		const workers = 10
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				gotNames, callErr := sfClient.ListAIModelNames(context.Background(), external.EngineGemini)
				if callErr != nil {
					errs <- callErr
					return
				}
				if !slices.Equal(gotNames, []string{"gemini-3.5-flash"}) {
					errs <- fmt.Errorf("unexpected singleflight names: %v", gotNames)
				}
			}()
		}
		close(gate)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatalf("singleflight worker failed: %v", e)
		}
		if sfHits.Load() != 1 {
			t.Fatalf("singleflight upstream calls = %d, want 1", sfHits.Load())
		}
		assertAllEntriesFreeZeroCost(t, sfStore, 1)
	})

	t.Run("CheckConnectivity direct user_data, Base64 paste validation, and unconfigured diagnostic", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

		// 1. Direct mode success via user_data.
		directStore := newSQLiteTestSpendLedger(t)
		directSrv := dummyvendor.New(t)
		directSrv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "user-data-200"))

		directClient, _ := newTestDataForSEOClient(t, directStore, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  directSrv.URL(),
			DailyUSDLimit:      0.0,
		}, clk)

		directRes, err := directClient.CheckConnectivity(context.Background())
		if err != nil {
			t.Fatalf("direct CheckConnectivity error = %v", err)
		}
		if !directRes.Configured || !directRes.OK || directRes.Provider != "dataforseo" {
			t.Fatalf("unexpected direct ConnectivityCheckResult: %+v", directRes)
		}
		if directRes.Detail["mode"] != "direct" || directRes.Detail["login_masked"] != "ac***@example.com" || directRes.Detail["balance_usd"] != 42.75 || directRes.Detail["timezone"] != "UTC" {
			t.Fatalf("unexpected direct Detail: %+v", directRes.Detail)
		}
		assertAllEntriesFreeZeroCost(t, directStore, 1)
		directSrv.AssertPositiveCallBudget(t, 1)

		// 2. Direct Base64 paste fails with VALIDATION_ERROR and 0 HTTP calls.
		badLoginSrv := dummyvendor.New(t)
		badLoginClient, _ := newTestDataForSEOClient(t, newSQLiteTestSpendLedger(t), external.RuntimeSettings{
			DataForSEOLogin:    "YWNjdEBleGFtcGxlLmNvbTpzZWNyZXQ=", // base64("acct@example.com:secret")
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  badLoginSrv.URL(),
			DailyUSDLimit:      0.0,
		}, clk)
		badLoginRes, err := badLoginClient.CheckConnectivity(context.Background())
		if err != nil {
			t.Fatalf("bad login CheckConnectivity error = %v", err)
		}
		if badLoginRes.OK || badLoginRes.Code != "VALIDATION_ERROR" {
			t.Fatalf("unexpected bad login check result: %+v", badLoginRes)
		}
		if len(badLoginSrv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls on Base64 login paste, got %d", len(badLoginSrv.Calls()))
		}

		// 3. Unconfigured returns Configured=false, Code=EXTERNAL_NOT_CONFIGURED, 0 HTTP calls, without removed proxy mention.
		unconfClient, _ := newTestDataForSEOClient(t, newSQLiteTestSpendLedger(t), external.RuntimeSettings{DailyUSDLimit: 0.0}, clk)
		unconfRes, err := unconfClient.CheckConnectivity(context.Background())
		if err != nil {
			t.Fatalf("unconfigured CheckConnectivity error = %v", err)
		}
		if unconfRes.Configured || unconfRes.OK || unconfRes.Code != "EXTERNAL_NOT_CONFIGURED" {
			t.Fatalf("unexpected unconfigured check result: %+v", unconfRes)
		}
		if unconfRes.Message != "QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD are not configured" {
			t.Fatalf("unconfigured Message = %q, want direct-only guidance", unconfRes.Message)
		}
	})

	t.Run("ProbeSERPLocation succeeds at zero daily budget and records free row", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		sandboxSrv := dummyvendor.New(t)
		sandboxSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo_v3",
			Name:       "sandbox-probe-ok",
			Provenance: "inline sandbox location probe ok fixture",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v3/serp/google/organic/live/advanced"},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body: mustRawJSON(t, map[string]any{
					"status_code": 20000,
					"tasks":       []any{map[string]any{"status_code": 20000, "status_message": "Ok."}},
				}),
			},
		})

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DailyUSDLimit:      0.0,
		}, clk, external.WithSandboxBaseURL(sandboxSrv.URL()))

		if err := client.ProbeSERPLocation(context.Background(), "United States", "en"); err != nil {
			t.Fatalf("ProbeSERPLocation failed: %v", err)
		}
		assertAllEntriesFreeZeroCost(t, store, 1)
		sandboxSrv.AssertPositiveCallBudget(t, 1)
	})
}

func TestDataForSEOClient_InvalidModelNameZeroPaidEgress(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	store := newSQLiteTestSpendLedger(t)

	var (
		modelsHits atomic.Int32
		paidHits   atomic.Int32
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/ai_optimization/chat_gpt/llm_responses/models":
			modelsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 20000,
				"tasks": []any{
					map[string]any{
						"status_code": 20000,
						"result":      []any{map[string]any{"model_name": "gpt-5.6-luna"}},
					},
				},
			})
		case "/v3/ai_optimization/chat_gpt/llm_responses/live":
			paidHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 20000,
				"cost":        0.05,
				"tasks": []any{
					map[string]any{
						"id":          "llm-live-1",
						"status_code": 20000,
						"cost":        0.05,
						"result":      []any{map[string]any{"ok": true}},
					},
				},
			})
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "canary-dfs-password",
		DataForSEOBaseURL:  ts.URL,
		SingleCallUSDLimit: 2.0,
		DailyUSDLimit:      10.0,
	}, clk)

	// 1. Direct ValidateModelName rejects unknown model.
	if err := client.ValidateModelName(context.Background(), external.EngineChatGPT, "gpt-invalid"); !errors.Is(err, domain.ErrInvalidModelName) {
		t.Fatalf("ValidateModelName(gpt-invalid) err = %v, want domain.ErrInvalidModelName", err)
	}

	// 2. DoPaid targeting llm_responses/live rejects unknown, omitted, empty-array, and nil-body model_name
	// BEFORE BudgetGuard.Reserve with zero paid HTTP calls and zero paid spend_ledger rows.
	invalidBodies := []struct {
		name string
		body any
	}{
		{name: "unknown model_name", body: []map[string]any{{"model_name": "gpt-invalid", "user_prompt": "hello"}}},
		{name: "omitted model_name in array", body: []map[string]any{{"user_prompt": "hello"}}},
		{name: "omitted model_name in object", body: map[string]any{"user_prompt": "hello"}},
		{name: "empty array body", body: []map[string]any{}},
		{name: "nil body", body: nil},
	}
	for _, tc := range invalidBodies {
		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductAIOptimization,
			Operation:     external.OperationAILLMResponse,
			Method:        http.MethodPost,
			Path:          "/v3/ai_optimization/chat_gpt/llm_responses/live",
			Body:          tc.body,
			EstimateInput: external.EstimateInput{Engine: "chat_gpt"},
		}, nil)
		if !errors.Is(err, domain.ErrInvalidModelName) {
			t.Fatalf("DoPaid(%s) err = %v, want domain.ErrInvalidModelName", tc.name, err)
		}
	}
	if paidHits.Load() != 0 {
		t.Fatalf("paidHits = %d, want 0", paidHits.Load())
	}
	if modelsHits.Load() != 1 {
		t.Fatalf("modelsHits = %d, want 1 (served from memory cache on subsequent checks)", modelsHits.Load())
	}

	// Verify 0 paid spend_ledger rows exist (only the 1 free models fetch row).
	paidEntries, paidTotal, err := store.ListEntries(context.Background(), domain.LedgerListFilter{
		Channel: "paid",
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("ListEntries(paid) failed: %v", err)
	}
	if paidTotal != 0 || len(paidEntries) != 0 {
		t.Fatalf("expected 0 paid spend_ledger rows, got total=%d entries=%+v", paidTotal, paidEntries)
	}

	// 3. Valid model passes validation and reaches paid endpoint.
	resp, err := client.DoPaid(context.Background(), external.PaidCallRequest{
		Product:       external.ProductAIOptimization,
		Operation:     external.OperationAILLMResponse,
		Method:        http.MethodPost,
		Path:          "/v3/ai_optimization/chat_gpt/llm_responses/live",
		Body:          []map[string]any{{"model_name": "gpt-5.6-luna", "user_prompt": "hello"}},
		EstimateInput: external.EstimateInput{Engine: "chat_gpt"},
	}, nil)
	if err != nil {
		t.Fatalf("DoPaid(gpt-5.6-luna) failed: %v", err)
	}
	if paidHits.Load() != 1 {
		t.Fatalf("paidHits = %d, want 1", paidHits.Load())
	}
	assertFloatEqual(t, "ActualCostUSD", resp.ActualCostUSD, 0.05)
}

func TestProbeSERPLocation_FailOpenAndInvalidLocationName(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	t.Run("sandbox 40501 Invalid Field location_name returns ErrValidation", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo_v3",
			Name:       "sandbox-invalid-location-40501",
			Provenance: "inline sandbox 40501 invalid location_name fixture",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v3/serp/google/organic/live/advanced"},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body: mustRawJSON(t, map[string]any{
					"status_code": 20000,
					"tasks": []any{
						map[string]any{
							"status_code":    40501,
							"status_message": "Invalid Field: 'location_name'.",
							"data":           map[string]any{"location_name": "Nowhere Land"},
						},
					},
				}),
			},
		})

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DailyUSDLimit:      0.0,
		}, clk, external.WithSandboxBaseURL(srv.URL()))

		err := client.ProbeSERPLocation(context.Background(), "Nowhere Land", "en")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ProbeSERPLocation err = %v, want domain.ErrValidation", err)
		}
		assertAllEntriesFreeZeroCost(t, store, 1)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("sandbox 503 fails open", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo_v3",
			Name:       "sandbox-503",
			Provenance: "inline sandbox 503 outage fixture",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v3/serp/google/organic/live/advanced"},
			Response:   dummyvendor.ResponseSpec{Status: http.StatusServiceUnavailable},
		})

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DailyUSDLimit:      0.0,
		}, clk, external.WithSandboxBaseURL(srv.URL()))

		if err := client.ProbeSERPLocation(context.Background(), "United States", "en"); err != nil {
			t.Fatalf("expected fail-open nil on 503, got %v", err)
		}
		srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("sandbox network fault fails open", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		deadURL := deadSrv.URL
		deadSrv.Close()

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DailyUSDLimit:      0.0,
		}, clk, external.WithSandboxBaseURL(deadURL))

		if err := client.ProbeSERPLocation(context.Background(), "United States", "en"); err != nil {
			t.Fatalf("expected fail-open nil on network fault, got %v", err)
		}
	})

	t.Run("unconfigured mode fails open with zero live calls", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		sandboxSrv := dummyvendor.New(t)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DailyUSDLimit: 0.0,
		}, clk, external.WithSandboxBaseURL(sandboxSrv.URL()))

		if err := client.ProbeSERPLocation(context.Background(), "United States", "en"); err != nil {
			t.Fatalf("expected fail-open nil when unconfigured, got %v", err)
		}
		if len(sandboxSrv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls when unconfigured, got sandbox=%d", len(sandboxSrv.Calls()))
		}
		assertZeroLedgerRows(t, store)
	})
}

func TestDataForSEOClient_FetchPaidLighthouse(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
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
	store := sqlite.NewSpendLedgerStore(sdb)

	projID := uuid.New()
	now := sqlite.FormatTime(clk.Now().UTC())
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (id, name, domain, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
	`, projID.String(), "Lighthouse Test", "example.com", now, now); err != nil {
		t.Fatalf("insert test project: %v", err)
	}

	srv := dummyvendor.New(t)
	srv.Enqueue(dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       "lighthouse-live-ok",
		Provenance: "inline lighthouse live json fixture",
		Request: dummyvendor.RequestSpec{
			Method: http.MethodPost,
			Path:   "/v3/on_page/lighthouse/live/json",
		},
		Response: dummyvendor.ResponseSpec{
			Status:  http.StatusOK,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body: mustRawJSON(t, map[string]any{
				"status_code": 20000,
				"cost":        0.005,
				"tasks": []any{
					map[string]any{
						"id":          "lh-task-1",
						"status_code": 20000,
						"cost":        0.005,
						"result": []any{
							map[string]any{"lighthouseVersion": "12.0.0", "requestedUrl": "https://example.com/"},
						},
					},
				},
			}),
		},
	})

	client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "canary-dfs-password",
		DataForSEOBaseURL:  srv.URL(),
		SingleCallUSDLimit: 2.0,
		DailyUSDLimit:      10.0,
	}, clk)

	raw, err := client.FetchPaidLighthouse(ctx, projID, "https://example.com/", "mobile")
	if err != nil {
		t.Fatalf("FetchPaidLighthouse failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal returned LHR JSON: %v", err)
	}
	if parsed["lighthouseVersion"] != "12.0.0" {
		t.Fatalf("unexpected LHR JSON: %s", string(raw))
	}

	calls := srv.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	var reqBody []map[string]any
	if err := json.Unmarshal(calls[0].Body, &reqBody); err != nil || len(reqBody) != 1 {
		t.Fatalf("unexpected request body: %s", string(calls[0].Body))
	}
	if reqBody[0]["url"] != "https://example.com/" || reqBody[0]["for_mobile"] != true {
		t.Fatalf("unexpected request payload: %+v", reqBody[0])
	}

	row := latestLedgerEntry(t, store)
	if row.Channel != "paid" || row.Operation != string(external.OperationLighthouseLive) {
		t.Fatalf("unexpected ledger row: %+v", row)
	}
	if row.ProjectID == nil || *row.ProjectID != projID {
		t.Fatalf("ledger ProjectID = %v, want %s", row.ProjectID, projID)
	}
	if row.ActualUSD == nil {
		t.Fatalf("expected settled actual_usd, got nil")
	}
	assertFloatEqual(t, "lighthouse actual_usd", *row.ActualUSD, 0.005)
	srv.AssertPositiveCallBudget(t, 1)
}

func TestDataForSEOClient_ResolveGotoURLs_NilReceiver(t *testing.T) {
	var c *external.DataForSEOClient
	got, err := c.ResolveGotoURLs(context.Background(), []string{"https://example.com"})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("nil receiver ResolveGotoURLs err = %v, want domain.ErrValidation", err)
	}
	if got != nil {
		t.Fatalf("nil receiver ResolveGotoURLs result = %v, want nil", got)
	}
}
