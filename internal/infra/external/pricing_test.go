package external_test

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"

	"github.com/quasarank/quasarank/internal/infra/external"
)

func assertFloatEqual(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("%s = %.12f, want %.12f (diff=%g)", label, got, want, math.Abs(got-want))
	}
}

func TestEstimateCostUSD_All27OperationsAndEdgeCases(t *testing.T) {
	t.Parallel()

	// Verify all 27 OperationKey constants have exact canonical wire values.
	allOps := []struct {
		op   external.OperationKey
		want string
	}{
		{external.OperationLabsKeywordSuggestions, "labs.keyword_suggestions"},
		{external.OperationLabsKeywordIdeas, "labs.keyword_ideas"},
		{external.OperationLabsRelatedKeywords, "labs.related_keywords"},
		{external.OperationLabsKeywordOverview, "labs.keyword_overview"},
		{external.OperationLabsDomainRankOverview, "labs.domain_rank_overview"},
		{external.OperationLabsRankedKeywords, "labs.ranked_keywords"},
		{external.OperationLabsRelevantPages, "labs.relevant_pages"},
		{external.OperationLabsSERPCompetitors, "labs.serp_competitors"},
		{external.OperationKeywordsAdsIdeas, "keywords.ads_ideas"},
		{external.OperationKeywordsAdsSearchVolume, "keywords.ads_search_volume"},
		{external.OperationBacklinksSummary, "backlinks.summary"},
		{external.OperationBacklinksRows, "backlinks.rows"},
		{external.OperationBacklinksReferringDomains, "backlinks.referring_domains"},
		{external.OperationBacklinksDomainPages, "backlinks.domain_pages"},
		{external.OperationBacklinksHistory, "backlinks.history"},
		{external.OperationSERPReadsTaskPost, "serp.reads_task_post"},
		{external.OperationSERPRankCheckTaskPost, "serp.rank_check_task_post"},
		{external.OperationSERPLiveOrganic, "serp.live_organic"},
		{external.OperationLighthouseLive, "lighthouse.live"},
		{external.OperationAIMentionsSearch, "ai.mentions_search"},
		{external.OperationAIMentionsAggregated, "ai.mentions_aggregated"},
		{external.OperationAIMentionsTopPages, "ai.mentions_top_pages"},
		{external.OperationAIMentionsCrossAggregated, "ai.mentions_cross_aggregated"},
		{external.OperationAITrackingTaskPost, "ai.tracking_task_post"},
		{external.OperationAITrackingLive, "ai.tracking_live"},
		{external.OperationAILLMResponse, "ai.llm_response"},
		{external.OperationLLMChatCompletions, "llm.chat_completions"},
	}
	if len(allOps) != 27 {
		t.Fatalf("expected 27 OperationKey constants, got %d", len(allOps))
	}
	for _, tc := range allOps {
		if string(tc.op) != tc.want {
			t.Errorf("OperationKey = %q, want %q", tc.op, tc.want)
		}
	}

	cases := []struct {
		name string
		op   external.OperationKey
		in   external.EstimateInput
		want float64
	}{
		// Group 1: labs keyword suggestions / ideas / related
		{
			name: "labs.keyword_suggestions_base",
			op:   external.OperationLabsKeywordSuggestions,
			in:   external.EstimateInput{Rows: 100},
			want: 0.024,
		},
		{
			name: "labs.keyword_suggestions_clickstream",
			op:   external.OperationLabsKeywordSuggestions,
			in:   external.EstimateInput{Rows: 100, Clickstream: true},
			want: 0.048,
		},
		{
			name: "labs.keyword_ideas_base",
			op:   external.OperationLabsKeywordIdeas,
			in:   external.EstimateInput{Rows: 50},
			want: 0.018,
		},
		{
			name: "labs.related_keywords_clickstream",
			op:   external.OperationLabsRelatedKeywords,
			in:   external.EstimateInput{Rows: 25, Clickstream: true},
			want: 0.03,
		},

		// Group 2: labs keyword overview
		{
			name: "labs.keyword_overview_base",
			op:   external.OperationLabsKeywordOverview,
			in:   external.EstimateInput{Keywords: []string{"crm", "saas", "analytics", "b2b", "seo"}},
			want: 0.0126,
		},
		{
			name: "labs.keyword_overview_clickstream",
			op:   external.OperationLabsKeywordOverview,
			in:   external.EstimateInput{Keywords: []string{"crm", "saas", "analytics", "b2b", "seo"}, Clickstream: true},
			want: 0.0252,
		},

		// Group 3: labs domain rank overview
		{
			name: "labs.domain_rank_overview",
			op:   external.OperationLabsDomainRankOverview,
			in:   external.EstimateInput{},
			want: 0.01212,
		},

		// Group 4: labs ranked keywords / relevant pages / serp competitors
		{
			name: "labs.ranked_keywords",
			op:   external.OperationLabsRankedKeywords,
			in:   external.EstimateInput{Rows: 100},
			want: 0.024,
		},
		{
			name: "labs.relevant_pages",
			op:   external.OperationLabsRelevantPages,
			in:   external.EstimateInput{Rows: 50},
			want: 0.018,
		},
		{
			name: "labs.serp_competitors",
			op:   external.OperationLabsSERPCompetitors,
			in:   external.EstimateInput{Rows: 10},
			want: 0.0132,
		},

		// Group 5: keywords Google Ads
		{
			name: "keywords.ads_ideas_default",
			op:   external.OperationKeywordsAdsIdeas,
			in:   external.EstimateInput{},
			want: 0.09,
		},
		{
			name: "keywords.ads_search_volume_default",
			op:   external.OperationKeywordsAdsSearchVolume,
			in:   external.EstimateInput{},
			want: 0.09,
		},
		{
			name: "keywords.ads_search_volume_multi_task",
			op:   external.OperationKeywordsAdsSearchVolume,
			in:   external.EstimateInput{TaskCount: 2},
			want: 0.18,
		},

		// Group 6: backlinks summary
		{
			name: "backlinks.summary",
			op:   external.OperationBacklinksSummary,
			in:   external.EstimateInput{},
			want: 0.024036,
		},

		// Group 7: backlinks rows / referring_domains / domain_pages
		{
			name: "backlinks.rows_default_100",
			op:   external.OperationBacklinksRows,
			in:   external.EstimateInput{},
			want: 0.0276,
		},
		{
			name: "backlinks.referring_domains_250",
			op:   external.OperationBacklinksReferringDomains,
			in:   external.EstimateInput{Rows: 250},
			want: 0.033,
		},
		{
			name: "backlinks.domain_pages_10",
			op:   external.OperationBacklinksDomainPages,
			in:   external.EstimateInput{Rows: 10},
			want: 0.02436,
		},

		// Group 8: backlinks history
		{
			name: "backlinks.history_default_min_1_day",
			op:   external.OperationBacklinksHistory,
			in:   external.EstimateInput{},
			want: 0.024036,
		},
		{
			name: "backlinks.history_10_days_inclusive",
			op:   external.OperationBacklinksHistory,
			in:   external.EstimateInput{DateFrom: "2026-11-01", DateTo: "2026-11-10"},
			want: 0.02436,
		},
		{
			name: "backlinks.history_reversed_dates_min_1_day",
			op:   external.OperationBacklinksHistory,
			in:   external.EstimateInput{DateFrom: "2026-11-10", DateTo: "2026-11-01"},
			want: 0.024036,
		},

		// Group 9: serp reads task post
		{
			name: "serp.reads_task_post_default_no_final_urls",
			op:   external.OperationSERPReadsTaskPost,
			in:   external.EstimateInput{Depth: 10, FinalURLs: false, Keyword: "b2b saas"},
			want: 0.0036,
		},
		{
			name: "serp.reads_task_post_final_urls_operator_depth_30",
			op:   external.OperationSERPReadsTaskPost,
			in:   external.EstimateInput{Depth: 30, FinalURLs: true, Keyword: "site:example.com"},
			// pages=3 -> costPerSerp = 0.0006 + 2*0.00045 = 0.0015 -> 3 * 1 * 0.0015 * 5 = 0.0225
			want: 0.0225,
		},

		// Group 10: serp rank check task post
		{
			name: "serp.rank_check_task_post_mixed_keywords",
			op:   external.OperationSERPRankCheckTaskPost,
			in:   external.EstimateInput{Depth: 20, Keywords: []string{"b2b saas", "site:example.com"}},
			// pages=2 -> costPerSerp = 0.00105; unit = 0.00165 -> 0.00165*1 + 0.00165*5 = 0.0099
			want: 0.0099,
		},

		// Group 11: serp live organic
		{
			name: "serp.live_organic_depth_10",
			op:   external.OperationSERPLiveOrganic,
			in:   external.EstimateInput{Depth: 10, Keyword: "b2b saas"},
			want: 0.002,
		},
		{
			name: "serp.live_organic_depth_30_operator",
			op:   external.OperationSERPLiveOrganic,
			in:   external.EstimateInput{Depth: 30, Keyword: "inurl:pricing"},
			// pages=3 -> (0.002 + 2*0.0015) * 5 = 0.005 * 5 = 0.025
			want: 0.025,
		},
		{
			name: "serp.live_organic_depth_clamped_above_100",
			op:   external.OperationSERPLiveOrganic,
			in:   external.EstimateInput{Depth: 250, Keyword: "b2b saas"},
			// clamped to 100 -> pages=10 -> 0.002 + 9*0.0015 = 0.0155
			want: 0.0155,
		},

		// Group 12: lighthouse live
		{
			name: "lighthouse.live",
			op:   external.OperationLighthouseLive,
			in:   external.EstimateInput{},
			want: 0.005,
		},

		// Group 13: ai mentions search
		{
			name: "ai.mentions_search_default_100_rows",
			op:   external.OperationAIMentionsSearch,
			in:   external.EstimateInput{},
			want: 0.20,
		},
		{
			name: "ai.mentions_search_1_row",
			op:   external.OperationAIMentionsSearch,
			in:   external.EstimateInput{Rows: 1},
			want: 0.101,
		},
		{
			name: "ai.mentions_search_clamped_1000_rows",
			op:   external.OperationAIMentionsSearch,
			in:   external.EstimateInput{Rows: 2500},
			want: 1.10,
		},

		// Group 14: ai mentions aggregated / top_pages / cross_aggregated
		{
			name: "ai.mentions_aggregated",
			op:   external.OperationAIMentionsAggregated,
			in:   external.EstimateInput{},
			want: 0.101,
		},
		{
			name: "ai.mentions_top_pages",
			op:   external.OperationAIMentionsTopPages,
			in:   external.EstimateInput{},
			want: 0.101,
		},
		{
			name: "ai.mentions_cross_aggregated",
			op:   external.OperationAIMentionsCrossAggregated,
			in:   external.EstimateInput{},
			want: 0.101,
		},

		// Group 15: ai tracking task post
		{
			name: "ai.tracking_task_post_3_tasks",
			op:   external.OperationAITrackingTaskPost,
			in:   external.EstimateInput{TaskCount: 3},
			want: 0.0036,
		},
		{
			name: "ai.tracking_task_post_default_1_task",
			op:   external.OperationAITrackingTaskPost,
			in:   external.EstimateInput{},
			want: 0.0012,
		},

		// Group 16: ai tracking live
		{
			name: "ai.tracking_live",
			op:   external.OperationAITrackingLive,
			in:   external.EstimateInput{},
			want: 0.004,
		},

		// Group 17: ai llm_response (default webSearch=true when DisableWebSearch==false)
		{
			name: "ai.llm_response_claude_default_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "claude"},
			want: 0.18,
		},
		{
			name: "ai.llm_response_chat_gpt_default_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "chat_gpt"},
			want: 0.09,
		},
		{
			name: "ai.llm_response_gemini_default_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "gemini"},
			want: 0.11,
		},
		{
			name: "ai.llm_response_perplexity_default_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "perplexity"},
			want: 0.04,
		},
		{
			name: "ai.llm_response_claude_no_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "claude", DisableWebSearch: true},
			want: 0.08,
		},
		{
			name: "ai.llm_response_chat_gpt_no_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "chat_gpt", DisableWebSearch: true},
			want: 0.05,
		},
		{
			name: "ai.llm_response_gemini_no_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "gemini", DisableWebSearch: true},
			want: 0.05,
		},
		{
			name: "ai.llm_response_perplexity_no_web",
			op:   external.OperationAILLMResponse,
			in:   external.EstimateInput{Engine: "perplexity", DisableWebSearch: true},
			want: 0.04,
		},

		// Group 18: llm.chat_completions (5 prefixes + $5/$20 fallback)
		// PromptBytes=350 -> ceil(350/3.5)+64 = 164 input tokens; MaxOutputTokens=1000
		{
			name: "llm.chat_completions_openai_gpt5",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "openai/gpt-5.6-luna", PromptBytes: 350, MaxOutputTokens: 1000},
			want: (164*2.50 + 1000*15.00) / 1_000_000,
		},
		{
			name: "llm.chat_completions_anthropic_claude_sonnet",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "anthropic/claude-sonnet-4.5", PromptBytes: 350, MaxOutputTokens: 1000},
			want: (164*3.00 + 1000*15.00) / 1_000_000,
		},
		{
			name: "llm.chat_completions_google_gemini_pro",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "google/gemini-2.5-pro", PromptBytes: 350, MaxOutputTokens: 1000},
			want: (164*1.25 + 1000*10.00) / 1_000_000,
		},
		{
			name: "llm.chat_completions_google_gemini_flash",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "google/gemini-2.5-flash", PromptBytes: 350, MaxOutputTokens: 1000},
			want: (164*0.30 + 1000*2.50) / 1_000_000,
		},
		{
			name: "llm.chat_completions_minimax_m3",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "minimax/minimax-m3", PromptBytes: 350, MaxOutputTokens: 1000},
			want: (164*0.60 + 1000*2.40) / 1_000_000,
		},
		{
			name: "llm.chat_completions_fallback_unknown_model",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "custom/local-model", PromptBytes: 350, MaxOutputTokens: 1000},
			want: (164*5.00 + 1000*20.00) / 1_000_000,
		},
		{
			name: "llm.chat_completions_ceil_bytes_and_default_max_output",
			op:   external.OperationLLMChatCompletions,
			in:   external.EstimateInput{Model: "openai/gpt-5.6-luna", PromptBytes: 351, MaxOutputTokens: 0},
			// ceil(351/3.5)+64 = 101+64 = 165; default MaxOutputTokens = 2048
			want: (165*2.50 + 2048*15.00) / 1_000_000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := external.EstimateCostUSD(tc.op, tc.in)
			if err != nil {
				t.Fatalf("EstimateCostUSD(%q) unexpected error: %v", tc.op, err)
			}
			assertFloatEqual(t, tc.name, got, tc.want)
		})
	}

	// Verify helper formulas directly.
	if got := external.SerpKeywordMultiplier("site:example.com"); got != 5 {
		t.Fatalf("serpKeywordMultiplier(site:example.com) = %v, want 5", got)
	}
	if got := external.SerpKeywordMultiplier("ALLINTITLE:enterprise saas"); got != 5 {
		t.Fatalf("serpKeywordMultiplier(ALLINTITLE:...) = %v, want 5", got)
	}
	if got := external.SerpKeywordMultiplier("b2b saas"); got != 1 {
		t.Fatalf("serpKeywordMultiplier(b2b saas) = %v, want 1", got)
	}
	if got := external.ClampSerpDepth(0); got != 10 {
		t.Fatalf("clampSerpDepth(0) = %d, want 10", got)
	}
	if got := external.ClampSerpDepth(5); got != 10 {
		t.Fatalf("clampSerpDepth(5) = %d, want 10", got)
	}
	if got := external.ClampSerpDepth(150); got != 100 {
		t.Fatalf("clampSerpDepth(150) = %d, want 100", got)
	}

	// Verify EstimateLLMTokensCostUSD for all 5 prefixes + fallback + negative clamping.
	assertFloatEqual(t, "llm_tokens_gpt5", external.EstimateLLMTokensCostUSD("openai/gpt-5.6-luna", 1_000_000, 1_000_000), 17.50)
	assertFloatEqual(t, "llm_tokens_sonnet", external.EstimateLLMTokensCostUSD("anthropic/claude-sonnet-4", 1_000_000, 1_000_000), 18.00)
	assertFloatEqual(t, "llm_tokens_gemini_pro", external.EstimateLLMTokensCostUSD("google/gemini-2.5-pro", 1_000_000, 1_000_000), 11.25)
	assertFloatEqual(t, "llm_tokens_gemini_flash", external.EstimateLLMTokensCostUSD("google/gemini-2.5-flash-lite", 1_000_000, 1_000_000), 2.80)
	assertFloatEqual(t, "llm_tokens_minimax", external.EstimateLLMTokensCostUSD("minimax/minimax-m3-preview", 1_000_000, 1_000_000), 3.00)
	assertFloatEqual(t, "llm_tokens_fallback", external.EstimateLLMTokensCostUSD("unknown/provider-model", 1_000_000, 1_000_000), 25.00)
	assertFloatEqual(t, "llm_tokens_negative_clamped", external.EstimateLLMTokensCostUSD("openai/gpt-5", -100, -200), 0.0)

	// Verify validation failures.
	if _, err := external.EstimateCostUSD(external.OperationKey("unknown.op"), external.EstimateInput{}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("unknown OperationKey err = %v, want domain.ErrValidation", err)
	}
	if _, err := external.EstimateCostUSD(external.OperationAILLMResponse, external.EstimateInput{Engine: "unknown_engine"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("unknown ai.llm_response engine err = %v, want domain.ErrValidation", err)
	}
	if _, err := external.EstimateCostUSD(external.OperationLabsKeywordSuggestions, external.EstimateInput{Rows: -1}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("negative Rows err = %v, want domain.ErrValidation", err)
	}
	if _, err := external.EstimateCostUSD(external.OperationAITrackingTaskPost, external.EstimateInput{TaskCount: -2}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("negative TaskCount err = %v, want domain.ErrValidation", err)
	}
	if _, err := external.EstimateCostUSD(external.OperationLLMChatCompletions, external.EstimateInput{PromptBytes: -10}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("negative PromptBytes err = %v, want domain.ErrValidation", err)
	}

	// Verify USDToMicro and MicroToUSD edge cases.
	micro, err := external.USDToMicro(0.01212)
	if err != nil || micro != 12120 {
		t.Fatalf("USDToMicro(0.01212) = (%d, %v), want (12120, nil)", micro, err)
	}
	assertFloatEqual(t, "MicroToUSD(12120)", external.MicroToUSD(12120), 0.01212)
	for _, bad := range []float64{-0.000001, -1.0, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := external.USDToMicro(bad); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("USDToMicro(%v) err = %v, want domain.ErrValidation", bad, err)
		}
	}
}

func TestTypedErrors_ErrorAndUnwrap(t *testing.T) {
	t.Parallel()

	chargedErr := &external.ChargedTaskError{
		Endpoint:           "/v3/backlinks/summary/live",
		TaskID:             "task-123",
		CostUSD:            0.0245,
		HTTPStatus:         200,
		UpstreamStatusCode: 20000,
		ParseError:         true,
		Sentinel:           domain.ErrInvalidResponse,
		Cause:              errors.New("unexpected EOF"),
	}
	if !errors.Is(chargedErr, domain.ErrInvalidResponse) {
		t.Fatalf("ChargedTaskError does not unwrap to domain.ErrInvalidResponse")
	}
	if !strings.Contains(chargedErr.Error(), "0.0245") {
		t.Fatalf("ChargedTaskError.Error() = %q, missing cost", chargedErr.Error())
	}

	budgetErr := &external.BudgetExceededError{
		Scope:             "daily",
		Operation:         string(external.OperationLabsDomainRankOverview),
		EstimatedUSD:      0.01212,
		LimitUSD:          0.05,
		TodaySpendUSD:     0.04848,
		RemainingDailyUSD: 0.00152,
	}
	if !errors.Is(budgetErr, domain.ErrBudgetExceeded) {
		t.Fatalf("BudgetExceededError does not unwrap to domain.ErrBudgetExceeded")
	}
	if !strings.Contains(budgetErr.Error(), "daily") {
		t.Fatalf("BudgetExceededError.Error() = %q, missing scope", budgetErr.Error())
	}

	estErr := &external.EstimateOnlyError{
		Estimate: external.CostEstimateReport{
			Operation:          string(external.OperationLabsDomainRankOverview),
			Provider:           "dataforseo",
			Endpoint:           "/v3/dataforseo_labs/google/domain_rank_overview/live",
			EstimatedUSD:       0.01212,
			SingleCallLimitUSD: 2.0,
			DailyLimitUSD:      10.0,
			TodaySpendUSD:      0.0,
			RemainingDailyUSD:  10.0,
		},
	}
	if !errors.Is(estErr, domain.ErrEstimateOnly) {
		t.Fatalf("EstimateOnlyError does not unwrap to domain.ErrEstimateOnly")
	}
	if !strings.Contains(estErr.Error(), "labs.domain_rank_overview") {
		t.Fatalf("EstimateOnlyError.Error() = %q, missing operation", estErr.Error())
	}
}

func TestSettingsProvider_DefaultsValidationAndMaskLogin(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	cfg.External.DataForSEO.Login = "account@example.com"
	cfg.External.DataForSEO.Password = "plain-pass"
	cfg.External.OpenRouter.BaseURL = ""
	cfg.External.OpenRouter.Model = ""
	cfg.Budget.SingleCallUSDLimit = 1.50
	cfg.Budget.DailyUSDLimit = 7.50

	sp := external.NewConfigSettingsProvider(cfg)
	got, err := sp.ResolveExternalSettings(context.Background())
	if err != nil {
		t.Fatalf("ResolveExternalSettings error: %v", err)
	}
	if got.OpenRouterBaseURL != config.DefaultOpenRouterBaseURL {
		t.Fatalf("OpenRouterBaseURL = %q, want %q", got.OpenRouterBaseURL, config.DefaultOpenRouterBaseURL)
	}
	if got.OpenRouterModel != "openai/gpt-5.6-luna" {
		t.Fatalf("OpenRouterModel = %q, want %q", got.OpenRouterModel, "openai/gpt-5.6-luna")
	}
	assertFloatEqual(t, "SingleCallUSDLimit", got.SingleCallUSDLimit, 1.50)
	assertFloatEqual(t, "DailyUSDLimit", got.DailyUSDLimit, 7.50)

	// ValidateDataForSEOLogin delegation without echoing secret.
	encoded := base64.StdEncoding.EncodeToString([]byte("user@example.com:super-secret-pwd"))
	if err := external.ValidateDataForSEOLogin(encoded); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ValidateDataForSEOLogin(base64) = %v, want domain.ErrValidation", err)
	} else if strings.Contains(err.Error(), encoded) || strings.Contains(err.Error(), "super-secret-pwd") {
		t.Fatalf("ValidateDataForSEOLogin leaked secret in error: %v", err)
	}
	if err := external.ValidateDataForSEOLogin("account@example.com"); err != nil {
		t.Fatalf("ValidateDataForSEOLogin(valid email) = %v, want nil", err)
	}

	// MaskLogin cases.
	maskCases := map[string]string{
		"account@example.com": "ac***@example.com",
		"ab@example.com":      "a***@example.com",
		"a@example.com":       "a***@example.com",
		"myuser":              "my***",
		"x":                   "***",
		"":                    "",
	}
	for raw, want := range maskCases {
		if masked := external.MaskLogin(raw); masked != want {
			t.Errorf("MaskLogin(%q) = %q, want %q", raw, masked, want)
		}
	}
}
