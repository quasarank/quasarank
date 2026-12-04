package external_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"

	"github.com/quasarank/quasarank/internal/infra/external"
)

const testOpenRouterCanaryKey = "golden-canary-openrouter-key-0000"

type staticHostResolver struct {
	records map[string][]netip.Addr
}

func (r staticHostResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	clean := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if ips, ok := r.records[clean]; ok {
		return ips, nil
	}
	return nil, fmt.Errorf("unexpected lookup for host %q", host)
}

func openRouterLoopbackNetGuard(t *testing.T) *netguard.Client {
	t.Helper()
	loop := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	resolver := staticHostResolver{
		records: map[string][]netip.Addr{
			"openrouter.ai":     loop,
			"api.openrouter.ai": loop,
			"localhost":         loop,
		},
	}
	return netguard.NewTestClientAllowLoopback(
		netguard.WithTimeout(15*time.Second),
		netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
		netguard.WithResolver(resolver),
	)
}

func openRouterHostURL(t *testing.T, serverURL, host string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatalf("parse server URL %q: %v", serverURL, err)
	}
	return fmt.Sprintf("http://%s:%s/api/v1", host, u.Port())
}

func newTestLLMClient(
	t *testing.T,
	store domain.SpendLedgerStore,
	settings external.RuntimeSettings,
	clk *fakeclock.Clock,
	opts ...external.LLMOption,
) (*external.LLMClient, *external.BudgetGuard) {
	t.Helper()
	sp := staticSettingsProvider{settings: settings}
	guard := external.NewBudgetGuard(store, sp, external.WithBudgetClock(clk.Now))

	baseOpts := []external.LLMOption{
		external.WithLLMNetGuard(openRouterLoopbackNetGuard(t)),
		external.WithLLMClock(clk.Now),
	}
	baseOpts = append(baseOpts, opts...)
	return external.NewLLMClient(sp, guard, baseOpts...), guard
}

func TestLLMClient_Complete_ProviderCost_FallbackTokens_AndMinimaxRouting(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC))

	t.Run("OpenRouter host sends X-Title and usage.include and settles exact usage.cost", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "openrouter", "complete-200"))

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  openRouterHostURL(t, srv.URL(), "openrouter.ai"),
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		resp, err := client.Complete(context.Background(), external.LLMRequest{
			Messages: []external.LLMMessage{
				{Role: "system", Content: "You are a B2B SEO assistant."},
				{Role: "user", Content: "Summarize technical audit priorities."},
			},
			MaxTokens: 512,
		})
		if err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		if resp.ID != "gen-canary-complete-001" {
			t.Fatalf("ID = %q, want gen-canary-complete-001", resp.ID)
		}
		if resp.Model != "openai/gpt-5.6-luna" {
			t.Fatalf("Model = %q, want openai/gpt-5.6-luna", resp.Model)
		}
		if resp.Content != "Synthetic SEO analysis summary." {
			t.Fatalf("Content = %q", resp.Content)
		}
		if resp.Reasoning != "Evaluated canonical tags and crawl depth." {
			t.Fatalf("Reasoning = %q", resp.Reasoning)
		}
		if resp.FinishReason != "stop" {
			t.Fatalf("FinishReason = %q, want stop", resp.FinishReason)
		}
		if resp.Usage.PromptTokens != 120 || resp.Usage.CompletionTokens != 45 || resp.Usage.ReasoningTokens != 15 {
			t.Fatalf("unexpected usage counts: %+v", resp.Usage)
		}
		if resp.Usage.ProviderCostUSD == nil {
			t.Fatalf("expected non-nil ProviderCostUSD")
		}
		assertFloatEqual(t, "ProviderCostUSD", *resp.Usage.ProviderCostUSD, 0.001234)
		assertFloatEqual(t, "SettledCostUSD", resp.Usage.SettledCostUSD, 0.001234)

		calls := srv.Calls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 HTTP call, got %d", len(calls))
		}
		if got := calls[0].Header.Get("Authorization"); got != "Bearer "+testOpenRouterCanaryKey {
			t.Fatalf("Authorization = %q", got)
		}
		if got := calls[0].Header.Get("X-Title"); got != "quasarank" {
			t.Fatalf("X-Title = %q, want quasarank", got)
		}

		var sent map[string]any
		if err := json.Unmarshal(calls[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal sent body: %v", err)
		}
		usageOpt, ok := sent["usage"].(map[string]any)
		if !ok || usageOpt["include"] != true {
			t.Fatalf("expected usage.include=true on openrouter.ai, got %#v", sent["usage"])
		}
		if _, hasProvider := sent["provider"]; hasProvider {
			t.Fatalf("unexpected provider routing block for non-minimax model: %#v", sent["provider"])
		}

		row := latestLedgerEntry(t, store)
		if row.Provider != "openrouter" || row.Operation != string(external.OperationLLMChatCompletions) || row.Endpoint != "/chat/completions" {
			t.Fatalf("unexpected ledger metadata: %+v", row)
		}
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd")
		}
		assertFloatEqual(t, "ledger actual_usd", *row.ActualUSD, 0.001234)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("custom host omits OpenRouter extras and bills completion_tokens without double-counting reasoning_tokens", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "openrouter", "complete-fallback-tokens-200"))

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		resp, err := client.Complete(context.Background(), external.LLMRequest{
			Messages: []external.LLMMessage{{Role: "user", Content: "Audit canonical links."}},
		})
		if err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		if resp.Reasoning != "Checked internal link graph." {
			t.Fatalf("Reasoning = %q, want reasoning_content fallback", resp.Reasoning)
		}
		if resp.Usage.ProviderCostUSD != nil {
			t.Fatalf("expected nil ProviderCostUSD, got %v", *resp.Usage.ProviderCostUSD)
		}
		if resp.Usage.ReasoningTokens != 40 {
			t.Fatalf("ReasoningTokens = %d, want 40", resp.Usage.ReasoningTokens)
		}
		// openai/gpt-5* rates: $2.50/1M input, $15.00/1M output.
		// prompt=200 ($0.0005) + completion=100 ($0.0015) = $0.0020 (NOT 140 output tokens = $0.0026).
		wantUSD := external.EstimateLLMTokensCostUSD("openai/gpt-5.6-luna", 200, 100)
		assertFloatEqual(t, "SettledCostUSD", resp.Usage.SettledCostUSD, wantUSD)

		calls := srv.Calls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 HTTP call, got %d", len(calls))
		}
		if got := calls[0].Header.Get("X-Title"); got != "" {
			t.Fatalf("custom host must omit X-Title, got %q", got)
		}
		var sent map[string]any
		if err := json.Unmarshal(calls[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal sent body: %v", err)
		}
		if _, hasUsage := sent["usage"]; hasUsage {
			t.Fatalf("custom host must omit usage.include, got %#v", sent["usage"])
		}

		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd")
		}
		assertFloatEqual(t, "ledger actual_usd", *row.ActualUSD, wantUSD)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("non-standard provider with completion_tokens=0 and top-level reasoning_tokens=40 bills 40 output tokens", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "top-level-reasoning-only-200",
			Provenance: "Synthetic non-standard provider reporting completion_tokens=0 with top-level reasoning_tokens=40",
			Request: dummyvendor.RequestSpec{
				Method: http.MethodPost,
				Path:   "/api/v1/chat/completions",
				Headers: map[string]string{
					"Authorization": "Bearer " + testOpenRouterCanaryKey,
				},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body: mustRawJSON(t, map[string]any{
					"id":    "gen-reasoning-only",
					"model": "openai/gpt-5.6-luna",
					"choices": []map[string]any{{
						"index": 0,
						"message": map[string]any{
							"role":      "assistant",
							"content":   "",
							"reasoning": "Deep reasoning pass.",
						},
						"finish_reason": "length",
					}},
					"usage": map[string]any{
						"prompt_tokens":     200,
						"completion_tokens": 0,
						"reasoning_tokens":  40,
						"total_tokens":      240,
					},
				}),
			},
		})

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		resp, err := client.Complete(context.Background(), external.LLMRequest{
			Messages: []external.LLMMessage{{Role: "user", Content: "Reason through schema."}},
		})
		if err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		wantUSD := external.EstimateLLMTokensCostUSD("openai/gpt-5.6-luna", 200, 40)
		assertFloatEqual(t, "SettledCostUSD", resp.Usage.SettledCostUSD, wantUSD)
		if resp.Usage.ReasoningTokens != 40 {
			t.Fatalf("ReasoningTokens = %d, want 40", resp.Usage.ReasoningTokens)
		}
		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd")
		}
		assertFloatEqual(t, "ledger actual_usd", *row.ActualUSD, wantUSD)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("minimax/minimax-m3 down-maps effort max->medium and attaches ZDR provider on OpenRouter only", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		minimaxResponse := mustRawJSON(t, map[string]any{
			"id":    "gen-minimax-1",
			"model": "minimax/minimax-m3",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":     50,
				"completion_tokens": 20,
				"total_tokens":      70,
				"cost":              0.00015,
			},
		})
		// 1st call: openrouter.ai host
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "minimax-openrouter-200",
			Provenance: "Synthetic minimax-m3 OpenRouter ZDR routing check",
			Request: dummyvendor.RequestSpec{
				Method: http.MethodPost,
				Path:   "/api/v1/chat/completions",
				Headers: map[string]string{
					"Authorization": "Bearer " + testOpenRouterCanaryKey,
					"X-Title":       "quasarank",
				},
				JSONFields: []string{"reasoning.effort", "provider.order.0", "provider.zdr", "provider.allow_fallbacks", "usage.include"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    minimaxResponse,
			},
		})
		// 2nd call: custom host
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "minimax-custom-200",
			Provenance: "Synthetic minimax-m3 custom host check",
			Request: dummyvendor.RequestSpec{
				Method: http.MethodPost,
				Path:   "/api/v1/chat/completions",
				Headers: map[string]string{
					"Authorization": "Bearer " + testOpenRouterCanaryKey,
				},
				JSONFields: []string{"reasoning.effort"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    minimaxResponse,
			},
		})

		orClient, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  openRouterHostURL(t, srv.URL(), "openrouter.ai"),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		if _, err := orClient.Complete(context.Background(), external.LLMRequest{
			Model:           "minimax/minimax-m3",
			Messages:        []external.LLMMessage{{Role: "user", Content: "Analyze robots.txt"}},
			ReasoningEffort: "max",
		}); err != nil {
			t.Fatalf("OpenRouter minimax Complete failed: %v", err)
		}

		customClient, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		if _, err := customClient.Complete(context.Background(), external.LLMRequest{
			Model:           "minimax/minimax-m3",
			Messages:        []external.LLMMessage{{Role: "user", Content: "Analyze robots.txt"}},
			ReasoningEffort: "max",
		}); err != nil {
			t.Fatalf("custom minimax Complete failed: %v", err)
		}

		calls := srv.Calls()
		if len(calls) != 2 {
			t.Fatalf("expected 2 calls, got %d", len(calls))
		}

		var orPayload map[string]any
		if err := json.Unmarshal(calls[0].Body, &orPayload); err != nil {
			t.Fatalf("unmarshal OpenRouter payload: %v", err)
		}
		reasoning, _ := orPayload["reasoning"].(map[string]any)
		if reasoning["effort"] != "medium" {
			t.Fatalf("OpenRouter minimax reasoning.effort = %v, want medium", reasoning["effort"])
		}
		prov, _ := orPayload["provider"].(map[string]any)
		order, _ := prov["order"].([]any)
		if len(order) != 2 || order[0] != "together" || order[1] != "atlas-cloud/fp8" {
			t.Fatalf("provider.order = %#v, want [together atlas-cloud/fp8]", order)
		}
		if prov["zdr"] != true || prov["allow_fallbacks"] != true {
			t.Fatalf("provider flags = %#v, want zdr=true allow_fallbacks=true", prov)
		}

		var customPayload map[string]any
		if err := json.Unmarshal(calls[1].Body, &customPayload); err != nil {
			t.Fatalf("unmarshal custom payload: %v", err)
		}
		customReasoning, _ := customPayload["reasoning"].(map[string]any)
		if customReasoning["effort"] != "medium" {
			t.Fatalf("custom minimax reasoning.effort = %v, want medium", customReasoning["effort"])
		}
		if _, hasProv := customPayload["provider"]; hasProv {
			t.Fatalf("custom host must not include OpenRouter provider routing block: %#v", customPayload["provider"])
		}
		srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("unbilled 401 403 400 429 settle zero and 502 is never retried", func(t *testing.T) {
		cases := []struct {
			name        string
			cassette    dummyvendor.Cassette
			wantErr     error
			wantZeroUSD bool
		}{
			{
				name:        "401 unauthorized",
				cassette:    dummyvendor.Load(t, "openrouter", "unauthorized-401"),
				wantErr:     domain.ErrExternalAuth,
				wantZeroUSD: true,
			},
			{
				name: "403 forbidden",
				cassette: dummyvendor.Cassette{
					Vendor:     "openrouter",
					Name:       "forbidden-403",
					Provenance: "Synthetic HTTP 403 forbidden LLM error",
					Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/api/v1/chat/completions"},
					Response: dummyvendor.ResponseSpec{
						Status:  http.StatusForbidden,
						Headers: map[string]string{"Content-Type": "application/json"},
						Body:    mustRawJSON(t, map[string]any{"error": map[string]any{"message": "Key disabled"}}),
					},
				},
				wantErr:     domain.ErrExternalAuth,
				wantZeroUSD: true,
			},
			{
				name: "400 bad request",
				cassette: dummyvendor.Cassette{
					Vendor:     "openrouter",
					Name:       "bad-request-400",
					Provenance: "Synthetic HTTP 400 bad request LLM error",
					Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/api/v1/chat/completions"},
					Response: dummyvendor.ResponseSpec{
						Status:  http.StatusBadRequest,
						Headers: map[string]string{"Content-Type": "application/json"},
						Body:    mustRawJSON(t, map[string]any{"error": map[string]any{"message": "Unsupported parameter"}}),
					},
				},
				wantErr:     domain.ErrValidation,
				wantZeroUSD: true,
			},
			{
				name:        "429 rate limited",
				cassette:    dummyvendor.Load(t, "openrouter", "rate-limited-429"),
				wantErr:     domain.ErrExternalRateLimited,
				wantZeroUSD: true,
			},
			{
				name:        "502 bad gateway zero retry",
				cassette:    dummyvendor.Load(t, "openrouter", "server-error-502"),
				wantErr:     domain.ErrExternalUnavailable,
				wantZeroUSD: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store := newSQLiteTestSpendLedger(t)
				srv := dummyvendor.New(t)
				srv.Enqueue(tc.cassette)

				client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
					OpenRouterAPIKey:   testOpenRouterCanaryKey,
					OpenRouterBaseURL:  srv.URL() + "/api/v1",
					OpenRouterModel:    "openai/gpt-5.6-luna",
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      10.0,
				}, clk)

				_, err := client.Complete(context.Background(), external.LLMRequest{
					Messages: []external.LLMMessage{{Role: "user", Content: "Hello"}},
				})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Complete err = %v, want %v", err, tc.wantErr)
				}
				if got := len(srv.Calls()); got != 1 {
					t.Fatalf("expected exactly 1 HTTP request (zero auto-retry), got %d", got)
				}
				row := latestLedgerEntry(t, store)
				if row.ActualUSD == nil {
					t.Fatalf("expected settled actual_usd on %s", tc.name)
				}
				if tc.wantZeroUSD {
					assertFloatEqual(t, "unbilled actual_usd", *row.ActualUSD, 0)
				} else if *row.ActualUSD <= 0 {
					t.Fatalf("expected conservative > 0 settlement on 502, got %v", *row.ActualUSD)
				}
				if row.HTTPStatus == nil || *row.HTTPStatus != tc.cassette.Response.Status {
					t.Fatalf("ledger http_status = %v, want %d", row.HTTPStatus, tc.cassette.Response.Status)
				}
				srv.AssertPositiveCallBudget(t, 0)
			})
		}
	})

	t.Run("missing OpenRouterAPIKey returns ErrExternalNotConfigured with zero HTTP calls", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   "",
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.Complete(context.Background(), external.LLMRequest{
			Messages: []external.LLMMessage{{Role: "user", Content: "Hello"}},
		})
		if !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("Complete err = %v, want domain.ErrExternalNotConfigured", err)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
	})

	t.Run("exceeded daily budget blocks Fail-Closed with zero HTTP calls", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0005, // smaller than 2048 max_tokens estimate (~$0.0309)
		}, clk)

		_, err := client.Complete(context.Background(), external.LLMRequest{
			Messages: []external.LLMMessage{{Role: "user", Content: "Hello"}},
		})
		if !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("Complete err = %v, want domain.ErrBudgetExceeded", err)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls when budget exceeded, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
	})

	t.Run("concurrency semaphore bounds in-flight requests", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)

		var inFlight atomic.Int32
		var maxSeen atomic.Int32
		entered := make(chan struct{}, 4)
		release := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := inFlight.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inFlight.Add(-1)

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"gen-c","model":"minimax/minimax-m3","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"cost":0.0001}}`))
		}))
		defer srv.Close()

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL + "/api/v1",
			OpenRouterModel:    "minimax/minimax-m3",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk, external.WithLLMConcurrency(2))

		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := client.Complete(context.Background(), external.LLMRequest{
					Messages:  []external.LLMMessage{{Role: "user", Content: "ping"}},
					MaxTokens: 32,
				})
				errs <- err
			}()
		}

		// Wait for 2 requests to enter the handler (limit = 2).
		<-entered
		<-entered
		close(release)
		wg.Wait()
		close(errs)

		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent Complete failed: %v", err)
			}
		}
		if got := maxSeen.Load(); got > 2 {
			t.Fatalf("max concurrent in-flight requests = %d, want <= 2", got)
		}
	})

	t.Run("isOpenRouterHost rejects spoofed lookalike domains", func(t *testing.T) {
		cases := []struct {
			raw  string
			want bool
		}{
			{"https://openrouter.ai/api/v1", true},
			{"https://API.OPENROUTER.AI/api/v1", true},
			{"http://openrouter.ai:8080/api/v1", true},
			{"https://evil-openrouter.ai/api/v1", false},
			{"https://openrouter.ai.example.com/api/v1", false},
			{"http://127.0.0.1:7810/api/v1", false},
			{"", false},
		}
		for _, tc := range cases {
			if got := external.IsOpenRouterHost(tc.raw); got != tc.want {
				t.Fatalf("isOpenRouterHost(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("WithEstimateOnly returns ErrEstimateOnly with zero HTTP calls and zero ledger rows", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.Complete(external.WithEstimateOnly(context.Background(), true), external.LLMRequest{
			Messages:  []external.LLMMessage{{Role: "user", Content: "Estimate cost only."}},
			MaxTokens: 256,
		})
		if !errors.Is(err, domain.ErrEstimateOnly) {
			t.Fatalf("Complete err = %v, want domain.ErrEstimateOnly", err)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls in estimate-only mode, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
	})

	t.Run("malformed 200 JSON settles conservative cost with charged_on_parse_error", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		badBody := `{"id":"gen-bad","choices":[`
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "malformed-200",
			Provenance: "Synthetic malformed HTTP 200 JSON LLM response",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/api/v1/chat/completions"},
			Response: dummyvendor.ResponseSpec{
				Status:   http.StatusOK,
				Headers:  map[string]string{"Content-Type": "application/json"},
				BodyText: &badBody,
			},
		})

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.Complete(context.Background(), external.LLMRequest{
			Messages:  []external.LLMMessage{{Role: "user", Content: "Hello"}},
			MaxTokens: 128,
		})
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("Complete err = %v, want domain.ErrInvalidResponse", err)
		}
		row := latestLedgerEntry(t, store)
		if !row.ChargedOnParseError || row.ActualUSD == nil {
			t.Fatalf("expected ChargedOnParseError=true and settled actual_usd, got %+v", row)
		}
		assertFloatEqual(t, "conservative parse-error actual_usd", *row.ActualUSD, row.EstimatedUSD)
		srv.AssertPositiveCallBudget(t, 1)
	})
}

func TestLLMClient_CheckConnectivity(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC))

	t.Run("missing API key returns EXTERNAL_NOT_CONFIGURED with zero HTTP calls", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   "",
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk)

		res, err := client.CheckConnectivity(context.Background())
		if err != nil {
			t.Fatalf("CheckConnectivity error: %v", err)
		}
		if res.Provider != "openrouter" || res.Configured || res.OK || res.Code != "EXTERNAL_NOT_CONFIGURED" {
			t.Fatalf("unexpected CheckConnectivity result: %+v", res)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
	})

	t.Run("custom host calls GET /models at zero daily budget and records free ledger row", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "openrouter", "models-check-200"))

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  srv.URL() + "/api/v1",
			OpenRouterModel:    "openai/gpt-5.6-luna",
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0, // zero daily budget must NOT block connectivity check
		}, clk)

		res, err := client.CheckConnectivity(context.Background())
		if err != nil {
			t.Fatalf("CheckConnectivity error: %v", err)
		}
		if res.Provider != "openrouter" || !res.Configured || !res.OK {
			t.Fatalf("unexpected CheckConnectivity result: %+v", res)
		}
		rawRes, _ := json.Marshal(res)
		if strings.Contains(string(rawRes), testOpenRouterCanaryKey) {
			t.Fatalf("CheckConnectivity result leaked API key: %s", rawRes)
		}

		calls := srv.Calls()
		if len(calls) != 1 || calls[0].Path != "/api/v1/models" {
			t.Fatalf("unexpected calls: %+v", calls)
		}
		if got := calls[0].Header.Get("X-Title"); got != "" {
			t.Fatalf("custom host models check must omit X-Title, got %q", got)
		}

		assertAllEntriesFreeZeroCost(t, store, 1)
		row := latestLedgerEntry(t, store)
		if row.Provider != "openrouter" || row.Operation != "llm.models_check" || row.Endpoint != "/models" {
			t.Fatalf("unexpected free ledger row: %+v", row)
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("OpenRouter host calls GET /key at zero daily budget and returns credit details without echoing API key", func(t *testing.T) {
		for _, host := range []string{"openrouter.ai", "api.openrouter.ai"} {
			t.Run(host, func(t *testing.T) {
				store := newSQLiteTestSpendLedger(t)
				srv := dummyvendor.New(t)
				srv.Enqueue(dummyvendor.Load(t, "openrouter", "key-check-200"))

				client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
					OpenRouterAPIKey:   testOpenRouterCanaryKey,
					OpenRouterBaseURL:  openRouterHostURL(t, srv.URL(), host),
					OpenRouterModel:    "openai/gpt-5.6-luna",
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      0.0,
				}, clk)

				res, err := client.CheckConnectivity(context.Background())
				if err != nil {
					t.Fatalf("CheckConnectivity error: %v", err)
				}
				if res.Provider != "openrouter" || !res.Configured || !res.OK {
					t.Fatalf("unexpected CheckConnectivity result: %+v", res)
				}
				assertFloatEqual(t, "limit_usd", res.Detail["limit_usd"].(float64), 20.0)
				assertFloatEqual(t, "limit_remaining_usd", res.Detail["limit_remaining_usd"].(float64), 18.4)
				assertFloatEqual(t, "usage_usd", res.Detail["usage_usd"].(float64), 1.6)
				if res.Detail["is_free_tier"] != false {
					t.Fatalf("is_free_tier = %#v, want false", res.Detail["is_free_tier"])
				}
				rawRes, _ := json.Marshal(res)
				if strings.Contains(string(rawRes), testOpenRouterCanaryKey) {
					t.Fatalf("CheckConnectivity result leaked API key: %s", rawRes)
				}

				assertAllEntriesFreeZeroCost(t, store, 1)
				row := latestLedgerEntry(t, store)
				if row.Provider != "openrouter" || row.Operation != "llm.key_check" || row.Endpoint != "/key" {
					t.Fatalf("unexpected free ledger row: %+v", row)
				}
				srv.AssertPositiveCallBudget(t, 1)
			})
		}
	})

	t.Run("unauthorized 401 on connectivity check returns EXTERNAL_AUTH_FAILED without leaking API key", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "key-check-401",
			Provenance: "Synthetic OpenRouter /key 401 failure",
			Request: dummyvendor.RequestSpec{
				Method: http.MethodGet,
				Path:   "/api/v1/key",
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusUnauthorized,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    mustRawJSON(t, map[string]any{"error": map[string]any{"message": "Invalid credentials"}}),
			},
		})

		client, _ := newTestLLMClient(t, store, external.RuntimeSettings{
			OpenRouterAPIKey:   testOpenRouterCanaryKey,
			OpenRouterBaseURL:  openRouterHostURL(t, srv.URL(), "openrouter.ai"),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      0.0,
		}, clk)

		res, err := client.CheckConnectivity(context.Background())
		if err != nil {
			t.Fatalf("CheckConnectivity error: %v", err)
		}
		if !res.Configured || res.OK || res.Code != "EXTERNAL_AUTH_FAILED" {
			t.Fatalf("unexpected CheckConnectivity result: %+v", res)
		}
		rawRes, _ := json.Marshal(res)
		if strings.Contains(string(rawRes), testOpenRouterCanaryKey) {
			t.Fatalf("CheckConnectivity result leaked API key: %s", rawRes)
		}
		assertAllEntriesFreeZeroCost(t, store, 1)
		srv.AssertPositiveCallBudget(t, 0)
	})
}

// TestLLMClient_NoStreamingSurface guards the owner-approved removal of the unused
// SSE streaming client: LLMClient exposes no Stream method and no non-test source in
// this package declares a type whose name contains "Stream" (the former stream,
// chunk and raw-chunk types).
func TestLLMClient_NoStreamingSurface(t *testing.T) {
	t.Parallel()

	if _, ok := reflect.TypeOf(&external.LLMClient{}).MethodByName("Stream"); ok {
		t.Errorf("LLMClient still exposes a Stream method")
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && strings.Contains(ts.Name.Name, "Stream") {
					t.Errorf("%s still declares streaming type %s", name, ts.Name.Name)
				}
			}
		}
	}
}
