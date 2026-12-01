package extadapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/aivis/extadapter"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type staticSettings struct {
	s external.RuntimeSettings
}

func (p staticSettings) ResolveExternalSettings(context.Context) (external.RuntimeSettings, error) {
	return p.s, nil
}

type memSpendStore struct {
	mu      sync.Mutex
	entries []domain.SpendLedgerEntry
}

func (m *memSpendStore) ReservePaid(_ context.Context, p domain.ReservePaidParams) (domain.ReservePaidResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var total int64
	for _, e := range m.entries {
		if e.Channel != "paid" {
			continue
		}
		if e.ActualUSD != nil {
			total += int64(*e.ActualUSD * 1_000_000)
		} else {
			total += int64(e.EstimatedUSD * 1_000_000)
		}
	}
	if p.DailyLimitMicroUSD > 0 && total+p.EstimatedMicroUSD > p.DailyLimitMicroUSD {
		return domain.ReservePaidResult{}, domain.ErrBudgetExceeded
	}
	id := uuid.New()
	var pidCopy *uuid.UUID
	if p.ProjectID != nil {
		cp := *p.ProjectID
		pidCopy = &cp
	}
	m.entries = append(m.entries, domain.SpendLedgerEntry{
		ID:           id,
		ProjectID:    pidCopy,
		Provider:     p.Provider,
		Endpoint:     p.Endpoint,
		Operation:    p.Operation,
		Channel:      "paid",
		EstimatedUSD: float64(p.EstimatedMicroUSD) / 1_000_000,
		RequestID:    p.RequestID,
		CreatedAt:    p.CreatedAt,
	})
	return domain.ReservePaidResult{ID: id, TodayEffectiveMicroUSD: total + p.EstimatedMicroUSD}, nil
}

func (m *memSpendStore) SettlePaid(_ context.Context, id uuid.UUID, p domain.SettlePaidParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.entries {
		if m.entries[i].ID == id {
			actual := float64(p.ActualMicroUSD) / 1_000_000
			m.entries[i].ActualUSD = &actual
			m.entries[i].ChargedOnParseError = p.ChargedOnParseError
			m.entries[i].HTTPStatus = p.HTTPStatus
			m.entries[i].UpstreamStatusCode = p.UpstreamStatusCode
			return nil
		}
	}
	return domain.ErrNotFound
}

func (m *memSpendStore) RecordFree(_ context.Context, p domain.RecordFreeParams) (uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.New()
	m.entries = append(m.entries, domain.SpendLedgerEntry{
		ID:                 id,
		ProjectID:          p.ProjectID,
		Provider:           p.Provider,
		Endpoint:           p.Endpoint,
		Operation:          p.Operation,
		Channel:            "free",
		HTTPStatus:         p.HTTPStatus,
		UpstreamStatusCode: p.UpstreamStatusCode,
		RequestID:          p.RequestID,
		CreatedAt:          p.CreatedAt,
	})
	return id, nil
}

func (m *memSpendStore) TodaySpend(_ context.Context, _ time.Time, _ *uuid.UUID) (domain.TodaySpendTotals, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out domain.TodaySpendTotals
	for _, e := range m.entries {
		if e.Channel == "free" {
			out.FreeCallCount++
			continue
		}
		out.PaidCallCount++
		if e.ActualUSD != nil {
			v := int64(*e.ActualUSD * 1_000_000)
			out.SettledMicroUSD += v
			out.EffectiveMicroUSD += v
		} else {
			v := int64(e.EstimatedUSD * 1_000_000)
			out.ReservedMicroUSD += v
			out.EffectiveMicroUSD += v
		}
	}
	return out, nil
}

func (m *memSpendStore) RollingSpend(_ context.Context, _ time.Time, _ *uuid.UUID) (int64, []domain.ProviderSpendTotal, error) {
	return 0, nil, nil
}

func (m *memSpendStore) ListEntries(_ context.Context, _ domain.LedgerListFilter) ([]domain.SpendLedgerEntry, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]domain.SpendLedgerEntry(nil), m.entries...)
	return cp, len(cp), nil
}

func TestChargedUpstreamError_WrapAndUnwrap(t *testing.T) {
	ctx := context.Background()
	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	store := &memSpendStore{}

	var (
		mu       sync.Mutex
		mode     = "task_50000"
		hitCount int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		curMode := mode
		hitCount++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		switch curMode {
		case "task_50000":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.002,"tasks_count":1,"tasks_error":1,"tasks":[{"id":"t-500","status_code":50000,"status_message":"Internal Error.","cost":0.002}]}`))
		case "corrupt_json":
			_, _ = w.Write([]byte(`{"status_code":20000,"tasks":[`))
		case "invalid_field":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.001,"tasks_count":1,"tasks_error":1,"tasks":[{"id":"t-inv","status_code":40501,"status_message":"Invalid Field: 'keyword'.","cost":0.001}]}`))
		}
	}))
	defer srv.Close()

	settings := staticSettings{s: external.RuntimeSettings{
		DataForSEOLogin:    "test-user@example.com",
		DataForSEOPassword: "test-password",
		DataForSEOBaseURL:  srv.URL,
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      10.00,
	}}
	netClient := netguard.NewTestClientAllowLoopback()
	guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))
	dfsClient := external.NewDataForSEOClient(
		settings,
		guard,
		nil,
		external.WithDataForSEONetGuard(netClient),
		external.WithDataForSEOClock(clk.Now, nil),
	)
	adapter := extadapter.NewDataForSEOAIClientAdapter(dfsClient, settings)
	projectID := uuid.New()

	// 1. Charged upstream task failure (50000) wraps into *aivis.ChargedUpstreamError while preserving *external.ChargedTaskError and domain sentinel.
	_, err := adapter.FetchTrackingLive(ctx, aivis.TrackingLiveReq{
		ProjectID:    projectID,
		Engine:       aivis.EngineChatGPT,
		Prompt:       "best b2b saas analytics",
		LocationCode: 2840,
		LanguageCode: "en",
	})
	if err == nil {
		t.Fatal("expected error for billed 50000 task failure")
	}
	var upErr *aivis.ChargedUpstreamError
	if !errors.As(err, &upErr) {
		t.Fatalf("expected *aivis.ChargedUpstreamError, got %T (%v)", err, err)
	}
	if upErr.UpstreamStatusCode != 50000 || upErr.ParseError || upErr.IsInvalidField {
		t.Fatalf("unexpected ChargedUpstreamError fields: %+v", upErr)
	}
	var chargedTask *external.ChargedTaskError
	if !errors.As(err, &chargedTask) {
		t.Fatalf("expected *external.ChargedTaskError in unwrap chain, got %v", err)
	}
	if !errors.Is(err, domain.ErrExternalUnavailable) {
		t.Fatalf("expected domain.ErrExternalUnavailable in unwrap chain, got %v", err)
	}

	// Verify spend ledger attributed to projectID.
	entries, _, _ := store.ListEntries(ctx, domain.LedgerListFilter{})
	if len(entries) != 1 || entries[0].ProjectID == nil || *entries[0].ProjectID != projectID {
		t.Fatalf("expected project_id %s on ledger entry, got %+v", projectID, entries)
	}

	// 2. Charged parse error on HTTP 200 corrupt JSON.
	mu.Lock()
	mode = "corrupt_json"
	mu.Unlock()
	_, err = adapter.FetchTrackingLive(ctx, aivis.TrackingLiveReq{
		ProjectID:    projectID,
		Engine:       aivis.EngineChatGPT,
		Prompt:       "corrupt json case",
		LocationCode: 2840,
		LanguageCode: "en",
	})
	if err == nil {
		t.Fatal("expected error for corrupt JSON response")
	}
	upErr = nil
	if !errors.As(err, &upErr) || !upErr.ParseError {
		t.Fatalf("expected ChargedUpstreamError{ParseError: true}, got %+v (%v)", upErr, err)
	}
	chargedTask = nil
	if !errors.As(err, &chargedTask) || !chargedTask.ParseError {
		t.Fatalf("expected *external.ChargedTaskError{ParseError: true}, got %v", err)
	}
	if !errors.Is(err, domain.ErrInvalidResponse) {
		t.Fatalf("expected domain.ErrInvalidResponse, got %v", err)
	}

	// 3. Charged invalid-field batch failure on DoPaidMultiTask.
	mu.Lock()
	mode = "invalid_field"
	mu.Unlock()
	_, err = adapter.PostTrackingTasks(ctx, aivis.TrackingTaskPostReq{
		ProjectID:    projectID,
		Engine:       aivis.EngineChatGPT,
		LocationCode: 2840,
		LanguageCode: "en",
		Tasks:        []aivis.TrackingTaskItem{{Tag: "t1", Prompt: "invalid field case"}},
	})
	if err == nil {
		t.Fatal("expected error for billed invalid-field task_post")
	}
	upErr = nil
	if !errors.As(err, &upErr) || !upErr.IsInvalidField || upErr.UpstreamStatusCode != 40501 {
		t.Fatalf("expected ChargedUpstreamError{IsInvalidField: true, UpstreamStatusCode: 40501}, got %+v (%v)", upErr, err)
	}
	chargedTask = nil
	if !errors.As(err, &chargedTask) || !chargedTask.IsInvalidField {
		t.Fatalf("expected *external.ChargedTaskError{IsInvalidField: true}, got %v", err)
	}

	// 4. Nil-safety and standalone Error()/Unwrap() on ChargedUpstreamError.
	var nilUp *aivis.ChargedUpstreamError
	if nilUp.Error() == "" || nilUp.Unwrap() != nil {
		t.Fatalf("unexpected nil ChargedUpstreamError behavior: err=%q unwrap=%v", nilUp.Error(), nilUp.Unwrap())
	}
	bare := &aivis.ChargedUpstreamError{UpstreamStatusCode: 50301}
	if !strings.Contains(bare.Error(), "50301") || bare.Unwrap() != nil {
		t.Fatalf("unexpected bare ChargedUpstreamError behavior: err=%q unwrap=%v", bare.Error(), bare.Unwrap())
	}

	// 5. ProjectIDFromContext nil / empty context returns (uuid.Nil, false).
	if id, ok := aivis.ProjectIDFromContext(nil); ok || id != uuid.Nil {
		t.Fatalf("ProjectIDFromContext(nil) = (%s, %v), want (Nil, false)", id, ok)
	}
	if id, ok := aivis.ProjectIDFromContext(ctx); ok || id != uuid.Nil {
		t.Fatalf("ProjectIDFromContext(bg) = (%s, %v), want (Nil, false)", id, ok)
	}

	// 6. BudgetCheckerAdapter nil guard & callerMaxCostUSD boundary.
	nilBudget := extadapter.NewBudgetCheckerAdapter(nil)
	if err := nilBudget.CheckBudget(ctx, projectID, 0.01, nil); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("nil guard CheckBudget = %v, want domain.ErrValidation", err)
	}
	budget := extadapter.NewBudgetCheckerAdapter(guard)
	capUSD := 0.05
	if err := budget.CheckBudget(ctx, projectID, 0.25, &capUSD); !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("over-cap CheckBudget = %v, want domain.ErrBudgetExceeded", err)
	}

	// 7. Unconfigured adapters return false and ErrProviderNotConfigured.
	nilDFS := extadapter.NewDataForSEOAIClientAdapter(nil, nil)
	if nilDFS.IsConfigured(ctx) {
		t.Fatal("nil DFS adapter must report IsConfigured=false")
	}
	if _, err := nilDFS.FetchTrackingLive(ctx, aivis.TrackingLiveReq{}); !errors.Is(err, domain.ErrExternalNotConfigured) {
		t.Fatalf("nil DFS FetchTrackingLive = %v, want ErrExternalNotConfigured", err)
	}
	nilLLM := extadapter.NewRelevanceLLMClientAdapter(nil, nil)
	if nilLLM.IsConfigured(ctx) {
		t.Fatal("nil LLM adapter must report IsConfigured=false")
	}
	if _, _, err := nilLLM.FilterRelevantQuestionIDs(ctx, "s", "u", 100); !errors.Is(err, domain.ErrExternalNotConfigured) {
		t.Fatalf("nil LLM FilterRelevantQuestionIDs = %v, want ErrExternalNotConfigured", err)
	}
}

func TestDataForSEOAIClientAdapter_ExplorerCountriesAndLLMMentionsWireShapes(t *testing.T) {
	ctx := context.Background()
	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	store := &memSpendStore{}

	var (
		mu             sync.Mutex
		capturedBodies = map[string][]byte{}
		liveHits       = map[string]int{}
		aggMode        = "flat"
		crossMode      = "map"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedBodies[r.URL.Path] = append([]byte(nil), bodyBytes...)
		curAggMode := aggMode
		curCrossMode := crossMode
		if strings.HasSuffix(r.URL.Path, "/live") {
			liveHits[r.URL.Path]++
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		switch r.URL.Path {
		case "/v3/ai_optimization/chat_gpt/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m-cg","status_code":20000,"status_message":"Ok.","result":[{"model_name":"gpt-5.6-luna"}]}]}`))
		case "/v3/ai_optimization/claude/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m-cl","status_code":20000,"status_message":"Ok.","result":[{"model_name":"claude-sonnet-5"}]}]}`))
		case "/v3/ai_optimization/gemini/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m-gm","status_code":20000,"status_message":"Ok.","result":[{"model_name":"gemini-2.5-pro"}]}]}`))
		case "/v3/ai_optimization/perplexity/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","tasks_count":1,"tasks_error":0,"tasks":[{"id":"m-px","status_code":20000,"status_message":"Ok.","result":[{"model_name":"sonar-pro"}]}]}`))

		case "/v3/ai_optimization/chat_gpt/llm_responses/live",
			"/v3/ai_optimization/claude/llm_responses/live",
			"/v3/ai_optimization/gemini/llm_responses/live",
			"/v3/ai_optimization/perplexity/llm_responses/live":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.04,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"resp-1","status_code":20000,"status_message":"Ok.","cost":0.04,"result":[{"model_name":"test","items":[{"type":"message","sections":[{"text":"B2B SaaS answer"}]}]}]}]}`))

		case "/v3/ai_optimization/llm_mentions/search/live":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ms-1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":[{"platform":"chat_gpt","question":"Best B2B CRM for SaaS","answer":"Acme and BetaCorp lead B2B CRM.","ai_search_volume":1450,"sources":[{"url":"https://acme.example/crm","title":"Acme CRM"}],"brand_entities":[{"title":"Acme"},{"title":"BetaCorp"}]}]}]}]}`))

		case "/v3/ai_optimization/llm_mentions/aggregated_metrics/live":
			switch curAggMode {
			case "flat":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ag-1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"total":{"mentions":42,"impressions":1500}}]}]}`))
			case "zero":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ag-z","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"total":{"mentions":0}}]}]}`))
			case "platform":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ag-2","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"total":{"platform":[{"key":"chat_gpt","mentions":19,"impressions":800},{"key":"google","mentions":5,"impressions":100}]}}]}]}`))
			case "empty":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ag-3","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"total":{"platform":[]}}]}]}`))
			}

		case "/v3/ai_optimization/llm_mentions/top_pages/live":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"tp-1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":[{"url":"https://acme.example/pricing","domain":"acme.example","title":"Acme Pricing","mentions":18,"sample_prompts":["best b2b crm pricing","acme plans"]},{"key":"https://docs.acme.example/api","mentions":7,"questions":["acme rest api guide"]}]}]}]}`))

		case "/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live":
			switch curCrossMode {
			case "map":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":{"acme.example":{"platform":[{"key":"chat_gpt","mentions":25,"impressions":1200}]},"beta.example":{"mentions":0,"impressions":0},"delta.example":{"platform":[]},"gamma.example":null}}]}]}`))
			case "array":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-2","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":[{"key":"acme.example","mentions":12,"impressions":400},{"key":"empty.example"}]}]}]}`))
			case "invalid":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-3","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":42}]}]}`))
			}

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	settings := staticSettings{s: external.RuntimeSettings{
		DataForSEOLogin:    "test-user@example.com",
		DataForSEOPassword: "test-password",
		DataForSEOBaseURL:  srv.URL,
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      25.00,
	}}
	netClient := netguard.NewTestClientAllowLoopback()
	guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))
	dfsClient := external.NewDataForSEOClient(
		settings,
		guard,
		nil,
		external.WithDataForSEONetGuard(netClient),
		external.WithDataForSEOClock(clk.Now, nil),
	)
	adapter := extadapter.NewDataForSEOAIClientAdapter(dfsClient, settings)
	projectID := uuid.New()

	// 1. FetchLLMResponse country & force_web_search rules across all 4 slugs.
	if _, err := adapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               projectID,
		Slug:                    aivis.ModelSlugChatGPT,
		ModelName:               "gpt-5.6-luna",
		UserPrompt:              "compare b2b crm",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "DE",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(chat_gpt): %v", err)
	}
	var cgPayload []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/chat_gpt/llm_responses/live"], &cgPayload)
	if cgPayload[0]["web_search_country_iso_code"] != "DE" {
		t.Fatalf("chat_gpt web_search_country_iso_code = %v, want DE", cgPayload[0]["web_search_country_iso_code"])
	}
	if _, hasForce := cgPayload[0]["force_web_search"]; hasForce {
		t.Fatalf("chat_gpt must omit force_web_search: %+v", cgPayload[0])
	}

	if _, err := adapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               projectID,
		Slug:                    aivis.ModelSlugPerplexity,
		ModelName:               "sonar-pro",
		UserPrompt:              "compare b2b crm",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "DE",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(perplexity): %v", err)
	}
	var pxPayload []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/perplexity/llm_responses/live"], &pxPayload)
	if pxPayload[0]["web_search_country_iso_code"] != "DE" {
		t.Fatalf("perplexity web_search_country_iso_code = %v, want DE", pxPayload[0]["web_search_country_iso_code"])
	}
	if _, hasForce := pxPayload[0]["force_web_search"]; hasForce {
		t.Fatalf("perplexity must omit force_web_search: %+v", pxPayload[0])
	}

	if _, err := adapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               projectID,
		Slug:                    aivis.ModelSlugGemini,
		ModelName:               "gemini-2.5-pro",
		UserPrompt:              "compare b2b crm",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "DE",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(gemini): %v", err)
	}
	var gmPayload []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/gemini/llm_responses/live"], &gmPayload)
	if _, hasCC := gmPayload[0]["web_search_country_iso_code"]; hasCC {
		t.Fatalf("gemini must omit web_search_country_iso_code: %+v", gmPayload[0])
	}
	if _, hasForce := gmPayload[0]["force_web_search"]; hasForce {
		t.Fatalf("gemini must omit force_web_search: %+v", gmPayload[0])
	}

	// Claude rejects unsupported country "NG" pre-flight with 0 outbound live calls.
	if _, err := adapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               projectID,
		Slug:                    aivis.ModelSlugClaude,
		ModelName:               "claude-sonnet-5",
		UserPrompt:              "compare b2b crm",
		WebSearch:               true,
		ForceWebSearch:          true,
		WebSearchCountryISOCode: "NG",
	}); err == nil {
		t.Fatal("expected pre-flight UNSUPPORTED_MARKET for Claude NG")
	} else {
		var aiErr *aivis.AiVisibilityError
		if !errors.As(err, &aiErr) || aiErr.Code != aivis.CodeUnsupportedMarket {
			t.Fatalf("Claude NG err = %v, want UNSUPPORTED_MARKET", err)
		}
	}
	mu.Lock()
	claudeLiveHits := liveHits["/v3/ai_optimization/claude/llm_responses/live"]
	mu.Unlock()
	if claudeLiveHits != 0 {
		t.Fatalf("expected 0 live calls for Claude NG rejection, got %d", claudeLiveHits)
	}

	// WebSearch=false omits web_search_country_iso_code even on chat_gpt.
	if _, err := adapter.FetchLLMResponse(ctx, aivis.LLMResponseReq{
		ProjectID:               projectID,
		Slug:                    aivis.ModelSlugChatGPT,
		ModelName:               "gpt-5.6-luna",
		UserPrompt:              "no web search",
		WebSearch:               false,
		WebSearchCountryISOCode: "DE",
	}); err != nil {
		t.Fatalf("FetchLLMResponse(chat_gpt, web_search=false): %v", err)
	}
	var cgNoWeb []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/chat_gpt/llm_responses/live"], &cgNoWeb)
	if _, hasCC := cgNoWeb[0]["web_search_country_iso_code"]; hasCC {
		t.Fatalf("chat_gpt web_search=false must omit web_search_country_iso_code: %+v", cgNoWeb[0])
	}

	// 2. MentionsSearch: search_scope []string, match_type, include_subdomains, ai_search_volume, brand_entities, sources.
	incSub := true
	mentions, _, err := adapter.MentionsSearch(ctx, aivis.MentionsSearchReq{
		ProjectID:    projectID,
		Platform:     "chat_gpt",
		LocationCode: 2840,
		LanguageCode: "en",
		Limit:        100,
		OrderBy:      []string{"ai_search_volume,desc"},
		Target: []aivis.MentionsTarget{
			{
				Keyword:           "b2b crm",
				SearchScope:       []string{"question", "answer"},
				MatchType:         "partial_match",
				IncludeSubdomains: &incSub,
			},
		},
	})
	if err != nil {
		t.Fatalf("MentionsSearch: %v", err)
	}
	var msBody []struct {
		Target []struct {
			Keyword           string   `json:"keyword"`
			SearchScope       []string `json:"search_scope"`
			MatchType         string   `json:"match_type"`
			IncludeSubdomains *bool    `json:"include_subdomains"`
		} `json:"target"`
	}
	if err := json.Unmarshal(capturedBodies["/v3/ai_optimization/llm_mentions/search/live"], &msBody); err != nil {
		t.Fatalf("unmarshal mentions search body: %v", err)
	}
	if len(msBody) != 1 || len(msBody[0].Target) != 1 {
		t.Fatalf("unexpected mentions search body: %s", string(capturedBodies["/v3/ai_optimization/llm_mentions/search/live"]))
	}
	tgt := msBody[0].Target[0]
	if !slices.Equal(tgt.SearchScope, []string{"question", "answer"}) || tgt.MatchType != "partial_match" || tgt.IncludeSubdomains == nil || !*tgt.IncludeSubdomains {
		t.Fatalf("unexpected MentionsSearch target payload: %+v", tgt)
	}
	if len(mentions) != 1 {
		t.Fatalf("expected 1 MentionItem, got %d", len(mentions))
	}
	if mentions[0].AISearchVolume != 1450 {
		t.Fatalf("MentionItem.AISearchVolume = %d, want 1450", mentions[0].AISearchVolume)
	}
	if !slices.Equal(mentions[0].BrandEntities, []string{"Acme", "BetaCorp"}) {
		t.Fatalf("MentionItem.BrandEntities = %v, want [Acme BetaCorp]", mentions[0].BrandEntities)
	}
	if len(mentions[0].Sources) != 1 || mentions[0].Sources[0].URL != "https://acme.example/crm" {
		t.Fatalf("MentionItem.Sources = %+v, want 1 acme source", mentions[0].Sources)
	}
	withoutRaw := mentions[0]
	withoutRaw.Raw = nil
	itemJSON, _ := json.Marshal(withoutRaw)
	var itemFields map[string]any
	if err := json.Unmarshal(itemJSON, &itemFields); err != nil {
		t.Fatalf("unmarshal MentionItem JSON: %v", err)
	}
	if _, hasVol := itemFields["ai_search_volume"]; hasVol {
		t.Fatalf("MentionItem JSON must omit ai_search_volume (json:\"-\"), got: %s", string(itemJSON))
	}
	if _, hasVolGo := itemFields["AISearchVolume"]; hasVolGo {
		t.Fatalf("MentionItem JSON must omit AISearchVolume (json:\"-\"), got: %s", string(itemJSON))
	}

	// Verify include_subdomains=false is serialized explicitly (not omitted) while nil is omitted.
	incSubFalse := false
	if _, _, err := adapter.MentionsSearch(ctx, aivis.MentionsSearchReq{
		ProjectID: projectID,
		Platform:  "chat_gpt",
		Target: []aivis.MentionsTarget{
			{Domain: "acme.example", IncludeSubdomains: &incSubFalse},
			{Keyword: "b2b crm"},
		},
	}); err != nil {
		t.Fatalf("MentionsSearch(include_subdomains=false/nil): %v", err)
	}
	var msRawTargets []struct {
		Target []map[string]any `json:"target"`
	}
	if err := json.Unmarshal(capturedBodies["/v3/ai_optimization/llm_mentions/search/live"], &msRawTargets); err != nil {
		t.Fatalf("unmarshal mentions search raw targets: %v", err)
	}
	if len(msRawTargets) != 1 || len(msRawTargets[0].Target) != 2 {
		t.Fatalf("unexpected raw targets: %+v", msRawTargets)
	}
	if v, ok := msRawTargets[0].Target[0]["include_subdomains"]; !ok || v != false {
		t.Fatalf("expected include_subdomains=false in target[0], got %+v", msRawTargets[0].Target[0])
	}
	if _, ok := msRawTargets[0].Target[1]["include_subdomains"]; ok {
		t.Fatalf("expected include_subdomains omitted in target[1] when nil, got %+v", msRawTargets[0].Target[1])
	}

	// 3. AggregatedMetrics: internal_list_limit=20 + flat {total:{mentions}} and nested {total:{platform:[...]}} + empty HasData.
	aggFlat, _, err := adapter.AggregatedMetrics(ctx, aivis.AggregatedMetricsReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		LocationCode:      2840,
		LanguageCode:      "en",
		InternalListLimit: 20,
		Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
	})
	if err != nil {
		t.Fatalf("AggregatedMetrics(flat): %v", err)
	}
	var aggBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/llm_mentions/aggregated_metrics/live"], &aggBody)
	if aggBody[0]["internal_list_limit"] != float64(20) {
		t.Fatalf("AggregatedMetrics internal_list_limit = %v, want 20", aggBody[0]["internal_list_limit"])
	}
	if !aggFlat.HasData || aggFlat.Mentions != 42 || aggFlat.Impressions != 1500 {
		t.Fatalf("AggregatedMetrics(flat) = %+v, want Mentions=42 Impressions=1500 HasData=true", aggFlat)
	}

	mu.Lock()
	aggMode = "platform"
	mu.Unlock()
	aggPlat, _, err := adapter.AggregatedMetrics(ctx, aivis.AggregatedMetricsReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		LocationCode:      2840,
		LanguageCode:      "en",
		InternalListLimit: 20,
		Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
	})
	if err != nil {
		t.Fatalf("AggregatedMetrics(platform): %v", err)
	}
	if !aggPlat.HasData || aggPlat.Mentions != 19 || aggPlat.Impressions != 800 {
		t.Fatalf("AggregatedMetrics(platform) = %+v, want Mentions=19 Impressions=800 HasData=true", aggPlat)
	}

	mu.Lock()
	aggMode = "zero"
	mu.Unlock()
	aggZero, _, err := adapter.AggregatedMetrics(ctx, aivis.AggregatedMetricsReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		InternalListLimit: 20,
		Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
	})
	if err != nil {
		t.Fatalf("AggregatedMetrics(zero): %v", err)
	}
	if !aggZero.HasData || aggZero.Mentions != 0 {
		t.Fatalf("AggregatedMetrics(zero) = %+v, want HasData=true Mentions=0", aggZero)
	}

	mu.Lock()
	aggMode = "empty"
	mu.Unlock()
	aggEmpty, _, err := adapter.AggregatedMetrics(ctx, aivis.AggregatedMetricsReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		InternalListLimit: 20,
		Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
	})
	if err != nil {
		t.Fatalf("AggregatedMetrics(empty): %v", err)
	}
	if aggEmpty.HasData || aggEmpty.Mentions != 0 {
		t.Fatalf("AggregatedMetrics(empty) = %+v, want HasData=false Mentions=0", aggEmpty)
	}

	// 4. TopPages: links_scope="sources", items_list_limit=10, internal_list_limit=5, url/domain/title/sample_prompts.
	topPages, _, err := adapter.TopPages(ctx, aivis.TopPagesReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		LocationCode:      2840,
		LanguageCode:      "en",
		LinksScope:        "sources",
		ItemsListLimit:    10,
		InternalListLimit: 5,
		Limit:             10,
		Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
	})
	if err != nil {
		t.Fatalf("TopPages: %v", err)
	}
	var tpBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/llm_mentions/top_pages/live"], &tpBody)
	if tpBody[0]["links_scope"] != "sources" || tpBody[0]["items_list_limit"] != float64(10) || tpBody[0]["internal_list_limit"] != float64(5) || tpBody[0]["limit"] != float64(10) {
		t.Fatalf("unexpected TopPages request payload: %+v", tpBody[0])
	}
	if len(topPages) != 2 {
		t.Fatalf("TopPages count = %d, want 2", len(topPages))
	}
	if topPages[0].URL != "https://acme.example/pricing" || topPages[0].Domain != "acme.example" || topPages[0].Title == nil || *topPages[0].Title != "Acme Pricing" || topPages[0].Mentions != 18 {
		t.Fatalf("unexpected TopPages[0]: %+v", topPages[0])
	}
	if !slices.Equal(topPages[0].SamplePrompts, []string{"best b2b crm pricing", "acme plans"}) {
		t.Fatalf("TopPages[0].SamplePrompts = %v, want 2 prompts", topPages[0].SamplePrompts)
	}
	if topPages[1].URL != "https://docs.acme.example/api" || topPages[1].Domain != "docs.acme.example" || !slices.Equal(topPages[1].SamplePrompts, []string{"acme rest api guide"}) {
		t.Fatalf("unexpected TopPages[1]: %+v", topPages[1])
	}

	// 5. CrossAggregatedMetrics: internal_list_limit=5 + both object-map items and array items preserving HasData.
	crossMap, _, err := adapter.CrossAggregatedMetrics(ctx, aivis.CrossAggregatedReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		LocationCode:      2840,
		LanguageCode:      "en",
		InternalListLimit: 5,
		AggregationKeys: map[string][]aivis.MentionsTarget{
			"acme.example": {{Domain: "acme.example"}},
			"beta.example": {{Domain: "beta.example"}},
		},
	})
	if err != nil {
		t.Fatalf("CrossAggregatedMetrics(map): %v", err)
	}
	var caBody []map[string]any
	_ = json.Unmarshal(capturedBodies["/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live"], &caBody)
	if caBody[0]["internal_list_limit"] != float64(5) {
		t.Fatalf("CrossAggregatedMetrics internal_list_limit = %v, want 5", caBody[0]["internal_list_limit"])
	}
	if len(crossMap) != 4 {
		t.Fatalf("CrossAggregatedMetrics(map) count = %d (%+v), want 4", len(crossMap), crossMap)
	}
	// Deterministic sorted key order: acme.example, beta.example, delta.example, gamma.example.
	if crossMap[0].Key != "acme.example" || !crossMap[0].HasData || crossMap[0].Mentions != 25 || crossMap[0].Impressions != 1200 {
		t.Fatalf("unexpected crossMap[0]: %+v", crossMap[0])
	}
	if crossMap[1].Key != "beta.example" || !crossMap[1].HasData || crossMap[1].Mentions != 0 {
		t.Fatalf("unexpected crossMap[1]: %+v", crossMap[1])
	}
	if crossMap[2].Key != "delta.example" || crossMap[2].HasData || crossMap[2].Mentions != 0 {
		t.Fatalf("unexpected crossMap[2]: %+v", crossMap[2])
	}
	if crossMap[3].Key != "gamma.example" || crossMap[3].HasData || crossMap[3].Mentions != 0 {
		t.Fatalf("unexpected crossMap[3]: %+v", crossMap[3])
	}

	mu.Lock()
	crossMode = "array"
	mu.Unlock()
	crossArr, _, err := adapter.CrossAggregatedMetrics(ctx, aivis.CrossAggregatedReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		InternalListLimit: 5,
		AggregationKeys: map[string][]aivis.MentionsTarget{
			"acme.example":  {{Domain: "acme.example"}},
			"empty.example": {{Domain: "empty.example"}},
		},
	})
	if err != nil {
		t.Fatalf("CrossAggregatedMetrics(array): %v", err)
	}
	if len(crossArr) != 2 {
		t.Fatalf("CrossAggregatedMetrics(array) count = %d, want 2", len(crossArr))
	}
	if crossArr[0].Key != "acme.example" || !crossArr[0].HasData || crossArr[0].Mentions != 12 || crossArr[0].Impressions != 400 {
		t.Fatalf("unexpected crossArr[0]: %+v", crossArr[0])
	}
	if crossArr[1].Key != "empty.example" || crossArr[1].HasData || crossArr[1].Mentions != 0 {
		t.Fatalf("unexpected crossArr[1]: %+v", crossArr[1])
	}

	mu.Lock()
	crossMode = "invalid"
	mu.Unlock()
	if _, _, err := adapter.CrossAggregatedMetrics(ctx, aivis.CrossAggregatedReq{
		ProjectID:         projectID,
		Platform:          "chat_gpt",
		InternalListLimit: 5,
	}); !errors.Is(err, domain.ErrInvalidResponse) {
		t.Fatalf("CrossAggregatedMetrics(invalid items) err = %v, want domain.ErrInvalidResponse", err)
	}
}

func TestDataForSEOAIClientAdapter_LLMMentionsStringPlatformAndFloatMetrics(t *testing.T) {
	ctx := context.Background()
	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	store := &memSpendStore{}

	var (
		mu        sync.Mutex
		aggMode   = "float_flat"
		crossMode = "array_string_platform_and_floats"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		curAggMode := aggMode
		curCrossMode := crossMode
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		switch r.URL.Path {
		case "/v3/ai_optimization/llm_mentions/aggregated_metrics/live":
			switch curAggMode {
			case "float_flat":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ag-f1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"platform":"chat_gpt","total":{"mentions":12.0,"impressions":800.5}}]}]}`))
			case "float_platform":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ag-f2","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"total":{"platform":[{"key":"chat_gpt","mentions":14.0,"impressions":900.5}]}}]}]}`))
			}

		case "/v3/ai_optimization/llm_mentions/top_pages/live":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"tp-f1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":[{"url":"https://acme.example/float","domain":"acme.example","platform":"chat_gpt","mentions":12.0},{"url":"https://acme.example/fallback","domain":"acme.example","platform":"chat_gpt","total":{"mentions":9.6,"impressions":120.4}}]}]}]}`))

		case "/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live":
			switch curCrossMode {
			case "array_string_platform_and_floats":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-f1","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":[{"key":"acme.example","platform":"chat_gpt","mentions":12.0,"impressions":800.5},{"key":"wrapped.example","platform":"chat_gpt","total":{"mentions":7.0,"impressions":250.4}}]}]}]}`))
			case "map_floats_and_string_platform":
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.10,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-f2","status_code":20000,"status_message":"Ok.","cost":0.10,"result":[{"items":{"acme.example":{"platform":[{"key":"chat_gpt","mentions":15.0,"impressions":1200.5}]},"beta.example":{"platform":"chat_gpt","mentions":3.0,"impressions":40.5}}}]}]}`))
			}

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	settings := staticSettings{s: external.RuntimeSettings{
		DataForSEOLogin:    "test-user@example.com",
		DataForSEOPassword: "test-password",
		DataForSEOBaseURL:  srv.URL,
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      25.00,
	}}
	netClient := netguard.NewTestClientAllowLoopback()
	guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))
	dfsClient := external.NewDataForSEOClient(
		settings,
		guard,
		nil,
		external.WithDataForSEONetGuard(netClient),
		external.WithDataForSEOClock(clk.Now, nil),
	)
	adapter := extadapter.NewDataForSEOAIClientAdapter(dfsClient, settings)
	projectID := uuid.New()

	t.Run("AggregatedMetrics_string_platform_and_float_totals", func(t *testing.T) {
		mu.Lock()
		aggMode = "float_flat"
		mu.Unlock()
		got, _, err := adapter.AggregatedMetrics(ctx, aivis.AggregatedMetricsReq{
			ProjectID:         projectID,
			Platform:          "chat_gpt",
			InternalListLimit: 20,
			Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
		})
		if err != nil {
			t.Fatalf("AggregatedMetrics(float_flat): %v", err)
		}
		if !got.HasData || got.Mentions != 12 || got.Impressions != 801 {
			t.Fatalf("AggregatedMetrics(float_flat) = %+v, want Mentions=12 Impressions=801 HasData=true", got)
		}

		mu.Lock()
		aggMode = "float_platform"
		mu.Unlock()
		gotPlat, _, err := adapter.AggregatedMetrics(ctx, aivis.AggregatedMetricsReq{
			ProjectID:         projectID,
			Platform:          "chat_gpt",
			InternalListLimit: 20,
			Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
		})
		if err != nil {
			t.Fatalf("AggregatedMetrics(float_platform): %v", err)
		}
		if !gotPlat.HasData || gotPlat.Mentions != 14 || gotPlat.Impressions != 901 {
			t.Fatalf("AggregatedMetrics(float_platform) = %+v, want Mentions=14 Impressions=901 HasData=true", gotPlat)
		}
	})

	t.Run("TopPages_float_mentions_and_string_platform_fallback", func(t *testing.T) {
		pages, _, err := adapter.TopPages(ctx, aivis.TopPagesReq{
			ProjectID:         projectID,
			Platform:          "chat_gpt",
			LinksScope:        "sources",
			ItemsListLimit:    10,
			InternalListLimit: 5,
			Target:            []aivis.MentionsTarget{{Domain: "acme.example"}},
		})
		if err != nil {
			t.Fatalf("TopPages: %v", err)
		}
		if len(pages) != 2 {
			t.Fatalf("TopPages count = %d, want 2", len(pages))
		}
		if pages[0].URL != "https://acme.example/float" || pages[0].Mentions != 12 {
			t.Fatalf("TopPages[0] = %+v, want URL=https://acme.example/float Mentions=12", pages[0])
		}
		if pages[1].URL != "https://acme.example/fallback" || pages[1].Mentions != 10 {
			t.Fatalf("TopPages[1] = %+v, want URL=https://acme.example/fallback Mentions=10", pages[1])
		}
	})

	t.Run("CrossAggregatedMetrics_array_and_map_with_string_platform_and_floats", func(t *testing.T) {
		mu.Lock()
		crossMode = "array_string_platform_and_floats"
		mu.Unlock()
		arr, _, err := adapter.CrossAggregatedMetrics(ctx, aivis.CrossAggregatedReq{
			ProjectID:         projectID,
			Platform:          "chat_gpt",
			InternalListLimit: 5,
		})
		if err != nil {
			t.Fatalf("CrossAggregatedMetrics(array): %v", err)
		}
		if len(arr) != 2 {
			t.Fatalf("CrossAggregatedMetrics(array) count = %d, want 2", len(arr))
		}
		if arr[0].Key != "acme.example" || !arr[0].HasData || arr[0].Mentions != 12 || arr[0].Impressions != 801 {
			t.Fatalf("arr[0] = %+v, want Key=acme.example Mentions=12 Impressions=801 HasData=true", arr[0])
		}
		if arr[1].Key != "wrapped.example" || !arr[1].HasData || arr[1].Mentions != 7 || arr[1].Impressions != 250 {
			t.Fatalf("arr[1] = %+v, want Key=wrapped.example Mentions=7 Impressions=250 HasData=true", arr[1])
		}

		mu.Lock()
		crossMode = "map_floats_and_string_platform"
		mu.Unlock()
		mapped, _, err := adapter.CrossAggregatedMetrics(ctx, aivis.CrossAggregatedReq{
			ProjectID:         projectID,
			Platform:          "chat_gpt",
			InternalListLimit: 5,
		})
		if err != nil {
			t.Fatalf("CrossAggregatedMetrics(map): %v", err)
		}
		if len(mapped) != 2 {
			t.Fatalf("CrossAggregatedMetrics(map) count = %d, want 2", len(mapped))
		}
		if mapped[0].Key != "acme.example" || !mapped[0].HasData || mapped[0].Mentions != 15 || mapped[0].Impressions != 1201 {
			t.Fatalf("mapped[0] = %+v, want Key=acme.example Mentions=15 Impressions=1201 HasData=true", mapped[0])
		}
		if mapped[1].Key != "beta.example" || !mapped[1].HasData || mapped[1].Mentions != 3 || mapped[1].Impressions != 41 {
			t.Fatalf("mapped[1] = %+v, want Key=beta.example Mentions=3 Impressions=41 HasData=true", mapped[1])
		}
	})
}
