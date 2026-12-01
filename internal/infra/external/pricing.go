package external

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
)

// OperationKey identifies a paid external DataForSEO or LLM operation for cost estimation and ledger accounting.
type OperationKey string

const (
	OperationLabsKeywordSuggestions    OperationKey = "labs.keyword_suggestions"
	OperationLabsKeywordIdeas          OperationKey = "labs.keyword_ideas"
	OperationLabsRelatedKeywords       OperationKey = "labs.related_keywords"
	OperationLabsKeywordOverview       OperationKey = "labs.keyword_overview"
	OperationLabsDomainRankOverview    OperationKey = "labs.domain_rank_overview"
	OperationLabsRankedKeywords        OperationKey = "labs.ranked_keywords"
	OperationLabsRelevantPages         OperationKey = "labs.relevant_pages"
	OperationLabsSERPCompetitors       OperationKey = "labs.serp_competitors"
	OperationKeywordsAdsIdeas          OperationKey = "keywords.ads_ideas"
	OperationKeywordsAdsSearchVolume   OperationKey = "keywords.ads_search_volume"
	OperationBacklinksSummary          OperationKey = "backlinks.summary"
	OperationBacklinksRows             OperationKey = "backlinks.rows"
	OperationBacklinksReferringDomains OperationKey = "backlinks.referring_domains"
	OperationBacklinksDomainPages      OperationKey = "backlinks.domain_pages"
	OperationBacklinksHistory          OperationKey = "backlinks.history"
	OperationSERPReadsTaskPost         OperationKey = "serp.reads_task_post"
	OperationSERPRankCheckTaskPost     OperationKey = "serp.rank_check_task_post"
	OperationSERPLiveOrganic           OperationKey = "serp.live_organic"
	OperationLighthouseLive            OperationKey = "lighthouse.live"
	OperationAIMentionsSearch          OperationKey = "ai.mentions_search"
	OperationAIMentionsAggregated      OperationKey = "ai.mentions_aggregated"
	OperationAIMentionsTopPages        OperationKey = "ai.mentions_top_pages"
	OperationAIMentionsCrossAggregated OperationKey = "ai.mentions_cross_aggregated"
	OperationAITrackingTaskPost        OperationKey = "ai.tracking_task_post"
	OperationAITrackingLive            OperationKey = "ai.tracking_live"
	OperationAILLMResponse             OperationKey = "ai.llm_response"
	OperationLLMChatCompletions        OperationKey = "llm.chat_completions"
)

// EstimateInput provides parameters for upper-bound raw USD cost estimation.
type EstimateInput struct {
	Rows             int
	Keywords         []string
	Keyword          string
	Clickstream      bool
	DateFrom         string
	DateTo           string
	Depth            int
	FinalURLs        bool
	TaskCount        int
	Engine           string
	DisableWebSearch bool
	Model            string
	PromptBytes      int
	MaxOutputTokens  int
}

const (
	defaultLLMMaxOutputTokens = 2048
	maxUSDForMicroConversion  = 9e12
)

var serpOperatorRe = regexp.MustCompile(`(?i)(allinanchor|allintext|allintitle|allinurl|cache|define|definition|filetype|id|inanchor|info|intext|intitle|inurl|link|site):`)

// USDToMicro converts a non-negative finite USD float64 to exact integer micro-dollars (1 USD = 1_000_000 microUSD).
func USDToMicro(usd float64) (int64, error) {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		return 0, fmt.Errorf("%w: USD amount must be a finite number >= 0", domain.ErrValidation)
	}
	if usd > maxUSDForMicroConversion {
		return 0, fmt.Errorf("%w: USD amount exceeds supported precision", domain.ErrValidation)
	}
	return int64(math.Round(usd * 1e6)), nil
}

// MicroToUSD converts integer micro-dollars back to a USD float64.
func MicroToUSD(micro int64) float64 {
	return float64(micro) / 1e6
}

func roundUSD(v float64) float64 {
	return math.Round(v*1e9) / 1e9
}

func clampSerpDepth(depth int) int {
	if depth < 10 {
		return 10
	}
	if depth > 100 {
		return 100
	}
	return depth
}

func serpPages(depth int) int {
	d := clampSerpDepth(depth)
	return (d + 9) / 10
}

func costPerSerpAtDepth(depth int) float64 {
	pages := serpPages(depth)
	return 0.0006 + float64(pages-1)*0.00045
}

func serpKeywordMultiplier(keyword string) float64 {
	if serpOperatorRe.MatchString(keyword) {
		return 5
	}
	return 1
}

func parseDateDay(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse("2006-01-02", trimmed); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		u := t.UTC()
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC), true
	}
	return time.Time{}, false
}

func daysInclusive(dateFrom, dateTo string) int {
	from, okFrom := parseDateDay(dateFrom)
	to, okTo := parseDateDay(dateTo)
	if !okFrom || !okTo || to.Before(from) {
		return 1
	}
	days := int(to.Sub(from)/(24*time.Hour)) + 1
	if days < 1 {
		return 1
	}
	return days
}

func llmTokenRatesPer1M(model string) (inputUSDPer1M, outputUSDPer1M float64) {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, "openai/gpt-5"):
		return 2.50, 15.00
	case strings.HasPrefix(m, "anthropic/claude-sonnet"):
		return 3.00, 15.00
	case strings.HasPrefix(m, "google/gemini-") && strings.Contains(m, "-pro"):
		return 1.25, 10.00
	case strings.HasPrefix(m, "google/gemini-") && strings.Contains(m, "-flash"):
		return 0.30, 2.50
	case strings.HasPrefix(m, "minimax/minimax-m3"):
		return 0.60, 2.40
	default:
		return 5.00, 20.00
	}
}

// EstimateLLMTokensCostUSD computes conservative raw USD cost from token counts and model slug.
func EstimateLLMTokensCostUSD(model string, promptTokens, completionTokens int) float64 {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	inRate, outRate := llmTokenRatesPer1M(model)
	return roundUSD((float64(promptTokens)*inRate + float64(completionTokens)*outRate) / 1_000_000)
}

// EstimateCostUSD returns a deterministic upper-bound raw USD cost estimate for any of the 27 paid OperationKeys.
func EstimateCostUSD(op OperationKey, in EstimateInput) (float64, error) {
	switch op {
	case OperationLabsKeywordSuggestions, OperationLabsKeywordIdeas, OperationLabsRelatedKeywords:
		if in.Rows < 0 {
			return 0, fmt.Errorf("%w: rows must be >= 0", domain.ErrValidation)
		}
		mult := 1.0
		if in.Clickstream {
			mult = 2.0
		}
		return roundUSD((0.012 + float64(in.Rows)*0.00012) * mult), nil

	case OperationLabsKeywordOverview:
		mult := 1.0
		if in.Clickstream {
			mult = 2.0
		}
		return roundUSD((0.012 + float64(len(in.Keywords))*0.00012) * mult), nil

	case OperationLabsDomainRankOverview:
		return roundUSD(0.012 + 1*0.00012), nil

	case OperationLabsRankedKeywords, OperationLabsRelevantPages, OperationLabsSERPCompetitors:
		if in.Rows < 0 {
			return 0, fmt.Errorf("%w: rows must be >= 0", domain.ErrValidation)
		}
		return roundUSD(0.012 + float64(in.Rows)*0.00012), nil

	case OperationKeywordsAdsIdeas, OperationKeywordsAdsSearchVolume:
		if in.TaskCount < 0 {
			return 0, fmt.Errorf("%w: task_count must be >= 0", domain.ErrValidation)
		}
		tasks := in.TaskCount
		if tasks == 0 {
			tasks = 1
		}
		return roundUSD(float64(tasks) * 0.09), nil

	case OperationBacklinksSummary:
		return roundUSD(0.024 + 1*0.000036), nil

	case OperationBacklinksRows, OperationBacklinksReferringDomains, OperationBacklinksDomainPages:
		if in.Rows < 0 {
			return 0, fmt.Errorf("%w: rows must be >= 0", domain.ErrValidation)
		}
		rows := in.Rows
		if rows == 0 {
			rows = 100
		}
		return roundUSD(0.024 + float64(rows)*0.000036), nil

	case OperationBacklinksHistory:
		days := daysInclusive(in.DateFrom, in.DateTo)
		return roundUSD(0.024 + float64(days)*0.000036), nil

	case OperationSERPReadsTaskPost:
		finalMult := 2.0
		if in.FinalURLs {
			finalMult = 1.0
		}
		return roundUSD(3 * finalMult * costPerSerpAtDepth(in.Depth) * serpKeywordMultiplier(in.Keyword)), nil

	case OperationSERPRankCheckTaskPost:
		unit := costPerSerpAtDepth(in.Depth) + 0.0006
		keywords := in.Keywords
		if len(keywords) == 0 {
			keywords = []string{in.Keyword}
		}
		var total float64
		for _, kw := range keywords {
			total += unit * serpKeywordMultiplier(kw)
		}
		return roundUSD(total), nil

	case OperationSERPLiveOrganic:
		pages := serpPages(in.Depth)
		return roundUSD((0.002 + float64(pages-1)*0.0015) * serpKeywordMultiplier(in.Keyword)), nil

	case OperationLighthouseLive:
		return 0.005, nil

	case OperationAIMentionsSearch:
		if in.Rows < 0 {
			return 0, fmt.Errorf("%w: rows must be >= 0", domain.ErrValidation)
		}
		rows := in.Rows
		if rows == 0 {
			rows = 100
		}
		if rows > 1000 {
			rows = 1000
		}
		return roundUSD(0.10 + float64(rows)*0.001), nil

	case OperationAIMentionsAggregated, OperationAIMentionsTopPages, OperationAIMentionsCrossAggregated:
		return 0.101, nil

	case OperationAITrackingTaskPost:
		if in.TaskCount < 0 {
			return 0, fmt.Errorf("%w: task_count must be >= 0", domain.ErrValidation)
		}
		tasks := in.TaskCount
		if tasks == 0 {
			tasks = 1
		}
		return roundUSD(float64(tasks) * 0.0012), nil

	case OperationAITrackingLive:
		return 0.004, nil

	case OperationAILLMResponse:
		// webSearch defaults to true unless DisableWebSearch is explicitly set,
		// so Go zero-values never underestimate live search-augmented AI responses.
		webSearch := !in.DisableWebSearch
		switch strings.ToLower(strings.TrimSpace(in.Engine)) {
		case "chat_gpt":
			if webSearch {
				return 0.09, nil
			}
			return 0.05, nil
		case "claude":
			if webSearch {
				return 0.18, nil
			}
			return 0.08, nil
		case "gemini":
			if webSearch {
				return 0.11, nil
			}
			return 0.05, nil
		case "perplexity":
			return 0.04, nil
		default:
			return 0, fmt.Errorf("%w: unsupported ai.llm_response engine %q", domain.ErrValidation, in.Engine)
		}

	case OperationLLMChatCompletions:
		if in.PromptBytes < 0 {
			return 0, fmt.Errorf("%w: prompt_bytes must be >= 0", domain.ErrValidation)
		}
		if in.MaxOutputTokens < 0 {
			return 0, fmt.Errorf("%w: max_output_tokens must be >= 0", domain.ErrValidation)
		}
		estInputTokens := int(math.Ceil(float64(in.PromptBytes)/3.5)) + 64
		maxOutput := in.MaxOutputTokens
		if maxOutput == 0 {
			maxOutput = defaultLLMMaxOutputTokens
		}
		return EstimateLLMTokensCostUSD(in.Model, estInputTokens, maxOutput), nil

	default:
		return 0, fmt.Errorf("%w: unknown pricing operation %q", domain.ErrValidation, op)
	}
}
