package aivis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

const (
	// CacheNamespacePromptExplorer is the filecache namespace for 7-day Prompt Explorer responses.
	CacheNamespacePromptExplorer = "aivis-prompt-explorer"

	// PromptExplorerCacheSchemaVersion is the canonical v7 schema version for Prompt Explorer cache entries.
	PromptExplorerCacheSchemaVersion = 7

	// PromptExplorerCacheTTL is the 7-day TTL for Prompt Explorer cached responses.
	PromptExplorerCacheTTL = 7 * 24 * time.Hour

	// ExplorerMaxPromptRunes caps the trimmed rune length of an explored prompt.
	ExplorerMaxPromptRunes = 500

	// ExplorerMaxHighlightBrandRunes caps the trimmed rune length of highlight_brand.
	ExplorerMaxHighlightBrandRunes = 250

	// ExplorerMaxCitations caps normalized citations returned per model.
	ExplorerMaxCitations = 25

	// ExplorerMaxFanOutQueries caps web-search fan-out queries returned per model.
	ExplorerMaxFanOutQueries = 20

	// CodeUnsupportedCountry is the per-model error code when a model rejects web_search_country_code.
	CodeUnsupportedCountry = "UNSUPPORTED_COUNTRY"

	// CodeUpstreamError is the per-model error code for isolated upstream model failures.
	CodeUpstreamError = "UPSTREAM_ERROR"

	explorerStatusOK               = "ok"
	explorerStatusError            = "error"
	explorerMaxModels              = 4
	explorerDefaultMaxOutputTokens = 4096
)

var explorerCountryByLocationCode = func() map[int]string {
	markets := projects.AllMarkets()
	m := make(map[int]string, len(markets))
	for _, opt := range markets {
		if opt.LocationCode > 0 && strings.TrimSpace(opt.Country) != "" {
			m[opt.LocationCode] = strings.ToUpper(strings.TrimSpace(opt.Country))
		}
	}
	return m
}()

// PromptExplorerOptions wires decoupled consumer ports, filecache, and clock for PromptExplorer.
type PromptExplorerOptions struct {
	Projects   ProjectContextReader
	DataForSEO DataForSEOAIClient
	Budget     BudgetChecker
	Cache      *filecache.Store
	Now        func() time.Time
}

// PromptExplorer executes stateless 1-4 model live side-by-side LLM response comparisons
// with per-model fault isolation, country capability enforcement, pure-Go brand highlighting,
// retry-once web-search enforcement, and a 7-day highlight-independent file cache.
type PromptExplorer struct {
	projects   ProjectContextReader
	dfs        DataForSEOAIClient
	budget     BudgetChecker
	cache      *filecache.Store
	now        func() time.Time
	mu         sync.RWMutex
	lastModels map[ModelSlug]string
}

// NewPromptExplorer constructs a PromptExplorer engine from decoupled consumer ports.
func NewPromptExplorer(opts PromptExplorerOptions) *PromptExplorer {
	return &PromptExplorer{
		projects:   opts.Projects,
		dfs:        opts.DataForSEO,
		budget:     opts.Budget,
		cache:      opts.Cache,
		now:        opts.Now,
		lastModels: make(map[ModelSlug]string, explorerMaxModels),
	}
}

// ExplorePromptInput carries caller inputs for a stateless 1-4 model Prompt Explorer run.
type ExplorePromptInput struct {
	Prompt                    string      `json:"prompt"`
	Models                    []ModelSlug `json:"models,omitempty"`
	WebSearch                 *bool       `json:"web_search,omitempty"`
	WebSearchCountryCode      string      `json:"web_search_country_code,omitempty"`
	HighlightBrand            string      `json:"highlight_brand,omitempty"`
	AutoResolveProjectCountry bool        `json:"-"`
	EstimateOnly              bool        `json:"estimate_only,omitempty"`
	MaxCostUSD                *float64    `json:"max_cost_usd,omitempty"`
}

// ExplorerCitation holds one normalized safe http(s) citation with brand-match tagging.
type ExplorerCitation struct {
	URL          string  `json:"url"`
	Domain       string  `json:"domain"`
	Title        *string `json:"title,omitempty"`
	MatchedBrand bool    `json:"matched_brand"`
}

// ExplorerModelResult carries the isolated outcome for one requested model in PromptExplorerResult.
type ExplorerModelResult struct {
	Model                ModelSlug                     `json:"model"`
	ModelName            string                        `json:"model_name,omitempty"`
	Status               string                        `json:"status"`
	Text                 string                        `json:"text,omitempty"`
	Citations            []ExplorerCitation            `json:"citations"`
	FanOutQueries        []string                      `json:"fan_out_queries"`
	OutputTokens         int                           `json:"output_tokens"`
	WebSearch            bool                          `json:"web_search"`
	WebSearchCountryCode *string                       `json:"web_search_country_code,omitempty"`
	BrandMentioned       bool                          `json:"brand_mentioned"`
	HighlightSpans       []domain.AIVisibilityTextSpan `json:"highlight_spans"`
	CacheHit             bool                          `json:"cache_hit"`
	ErrorCode            string                        `json:"error_code,omitempty"`
	Message              string                        `json:"message,omitempty"`
}

// PromptExplorerResult summarizes a stateless 1-4 model Prompt Explorer execution.
type PromptExplorerResult struct {
	Prompt           string                `json:"prompt"`
	HighlightBrand   *string               `json:"highlight_brand"`
	FetchedAt        time.Time             `json:"fetched_at"`
	Results          []ExplorerModelResult `json:"results"`
	EstimatedCostUSD float64               `json:"estimated_cost_usd"`
}

// --- Unexported cache and raw DataForSEO wire structs ---

type explorerCachedCitation struct {
	URL    string  `json:"url"`
	Domain string  `json:"domain"`
	Title  *string `json:"title,omitempty"`
}

type explorerCachePayload struct {
	ModelName            string                   `json:"model_name"`
	Text                 string                   `json:"text"`
	Citations            []explorerCachedCitation `json:"citations"`
	FanOutQueries        []string                 `json:"fan_out_queries"`
	OutputTokens         int                      `json:"output_tokens"`
	WebSearch            bool                     `json:"web_search"`
	WebSearchCountryCode *string                  `json:"web_search_country_code,omitempty"`
}

type explorerRawItemPayload struct {
	Type          string                      `json:"type"`
	Sections      []llmResponseSectionPayload `json:"sections"`
	FanOutQueries []string                    `json:"fan_out_queries"`
}

type explorerRawPayload struct {
	ModelName     string                   `json:"model_name"`
	Model         string                   `json:"model"`
	OutputTokens  int                      `json:"output_tokens"`
	WebSearch     bool                     `json:"web_search"`
	FanOutQueries []string                 `json:"fan_out_queries"`
	SearchResults []rawCitationPayload     `json:"search_results"`
	Items         []explorerRawItemPayload `json:"items"`
}

type parsedExplorerResponse struct {
	ModelName     string
	Text          string
	Citations     []ExplorerCitation
	FanOutQueries []string
	OutputTokens  int
	WebSearch     bool
}

type explorerModelPlan struct {
	index         int
	slug          ModelSlug
	modelCC       string
	ceilingUSD    float64
	modelName     string
	cacheKey      string
	preflightErr  *ExplorerModelResult
	cachedResult  *ExplorerModelResult
	needsLiveCall bool
}

type explorerLiveOutcome struct {
	result   ExplorerModelResult
	abortErr error
}

// --- Exported pure helpers ---

// ExplorerModelCostCeilingUSD returns the conservative pre-flight USD cost ceiling for
// a single ai.llm_response call, matching internal/infra/external/pricing.go verbatim.
func ExplorerModelCostCeilingUSD(slug ModelSlug, webSearch bool) (float64, error) {
	switch ModelSlug(strings.TrimSpace(domain.SanitizeNUL(string(slug)))) {
	case ModelSlugChatGPT:
		if webSearch {
			return 0.09, nil
		}
		return 0.05, nil
	case ModelSlugClaude:
		if webSearch {
			return 0.18, nil
		}
		return 0.08, nil
	case ModelSlugGemini:
		if webSearch {
			return 0.11, nil
		}
		return 0.05, nil
	case ModelSlugPerplexity:
		return 0.04, nil
	default:
		return 0, fmt.Errorf("%w: unsupported prompt explorer model %q", domain.ErrValidation, slug)
	}
}

// ProjectWebSearchCountry resolves a project's DataForSEO location_code to its ISO 3166-1
// alpha-2 country code if and only if every requested model supports web_search_country_code
// for that country (Gemini ignores country and returns "", Claude enforces its 36-country allowlist).
func ProjectWebSearchCountry(locationCode int, models []ModelSlug) string {
	if len(models) == 0 {
		return ""
	}
	cc, ok := explorerCountryByLocationCode[locationCode]
	if !ok || cc == "" {
		return ""
	}
	for _, rawSlug := range models {
		slug := ModelSlug(strings.TrimSpace(domain.SanitizeNUL(string(rawSlug))))
		switch slug {
		case ModelSlugChatGPT, ModelSlugPerplexity:
			// Supports any ISO 3166-1 alpha-2 country code.
		case ModelSlugClaude:
			if !isClaudeAllowedCountry(cc) {
				return ""
			}
		case ModelSlugGemini:
			// Gemini LLM Responses ignores web_search_country_code.
			return ""
		default:
			return ""
		}
	}
	return cc
}

// ReapplyHighlightBrand scans text case-insensitively in pure Go (no RE2 lookarounds)
// with exact UTF-16 code-unit offset tracking and punctuation-aware boundary rules
// (so "C++" matches "Use C++" without matching "C+++" or "SC++", and "AT&T" / ".NET"
// match cleanly), and returns a cloned citations slice with case-insensitive URL/title
// MatchedBrand flags updated. mentioned is true iff len(spans) > 0.
func ReapplyHighlightBrand(
	text string,
	citations []ExplorerCitation,
	highlightBrand string,
) (mentioned bool, spans []domain.AIVisibilityTextSpan, updated []ExplorerCitation) {
	brand := strings.TrimSpace(domain.SanitizeNUL(highlightBrand))

	updated = make([]ExplorerCitation, len(citations))
	lowerBrand := strings.ToLower(brand)
	for i, c := range citations {
		matched := false
		if lowerBrand != "" {
			if strings.Contains(strings.ToLower(c.URL), lowerBrand) {
				matched = true
			} else if c.Title != nil && strings.Contains(strings.ToLower(*c.Title), lowerBrand) {
				matched = true
			}
		}
		updated[i] = ExplorerCitation{
			URL:          c.URL,
			Domain:       c.Domain,
			Title:        cloneStrPtr(c.Title),
			MatchedBrand: matched,
		}
	}

	spans = []domain.AIVisibilityTextSpan{}
	if brand == "" || text == "" {
		return false, spans, updated
	}

	// Lowercase brand rune-by-rune to stay 1:1 with rune-by-rune lowercasing of text.
	brandRunes := make([]rune, 0, utf8.RuneCountInString(brand))
	for _, r := range brand {
		brandRunes = append(brandRunes, unicode.ToLower(r))
	}
	bLen := len(brandRunes)
	if bLen == 0 {
		return false, spans, updated
	}

	// Build 1:1 rune slices with exact original UTF-16 [Start, End) offsets per rune
	// so multi-byte / non-BMP surrogate pairs and case-mapping differences never drift.
	runeCount := utf8.RuneCountInString(text)
	if runeCount < bLen {
		return false, spans, updated
	}
	origRunes := make([]rune, 0, runeCount)
	lowerRunes := make([]rune, 0, runeCount)
	origStart := make([]int, 0, runeCount)
	origEnd := make([]int, 0, runeCount)
	utf16Pos := 0
	for _, r := range text {
		rLen16 := utf16RuneLen(r)
		origRunes = append(origRunes, r)
		lowerRunes = append(lowerRunes, unicode.ToLower(r))
		origStart = append(origStart, utf16Pos)
		origEnd = append(origEnd, utf16Pos+rLen16)
		utf16Pos += rLen16
	}

	firstBrand := brandRunes[0]
	lastBrand := brandRunes[bLen-1]
	firstIsWord := isWordRune(firstBrand)
	lastIsWord := isWordRune(lastBrand)

	for i := 0; i <= len(lowerRunes)-bLen; {
		if lowerRunes[i] != firstBrand {
			i++
			continue
		}
		matched := true
		for j := 1; j < bLen; j++ {
			if lowerRunes[i+j] != brandRunes[j] {
				matched = false
				break
			}
		}
		if !matched {
			i++
			continue
		}

		leftOK := i == 0
		if !leftOK {
			if firstIsWord {
				leftOK = !isWordRune(origRunes[i-1])
			} else {
				leftOK = lowerRunes[i-1] != firstBrand
			}
		}

		rightOK := i+bLen == len(lowerRunes)
		if !rightOK {
			if lastIsWord {
				rightOK = !isWordRune(origRunes[i+bLen])
			} else {
				rightOK = lowerRunes[i+bLen] != lastBrand
			}
		}

		if leftOK && rightOK {
			spans = append(spans, domain.AIVisibilityTextSpan{
				Start: origStart[i],
				End:   origEnd[i+bLen-1],
			})
			// Advance past the full match so emitted highlight spans are strictly non-overlapping.
			i += bLen
			continue
		}
		i++
	}

	return len(spans) > 0, spans, updated
}

// --- Service method ---

// ExplorePrompt executes a stateless 1-4 model side-by-side LLM comparison backed by
// the 7-day v7 filecache, per-model fault isolation, country capability enforcement,
// single web-search retry-once heuristic on non-Claude models, and $0 brand re-highlighting.
func (s *PromptExplorer) ExplorePrompt(
	ctx context.Context,
	projectID uuid.UUID,
	in ExplorePromptInput,
) (PromptExplorerResult, error) {
	if s == nil || s.projects == nil {
		return PromptExplorerResult{}, fmt.Errorf("%w: PromptExplorer service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return PromptExplorerResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	trimmedPrompt := strings.TrimSpace(domain.SanitizeNUL(in.Prompt))
	promptRunes := utf8.RuneCountInString(trimmedPrompt)
	if promptRunes < 1 || promptRunes > ExplorerMaxPromptRunes {
		return PromptExplorerResult{}, fmt.Errorf("%w: prompt must be between 1 and %d characters", domain.ErrValidation, ExplorerMaxPromptRunes)
	}
	collapsedPrompt := strings.Join(strings.Fields(trimmedPrompt), " ")

	models, err := validateExplorerModels(in.Models)
	if err != nil {
		return PromptExplorerResult{}, err
	}

	webSearch := true
	if in.WebSearch != nil {
		webSearch = *in.WebSearch
	}

	requestedCC, err := normalizeExplorerCountryCode(in.WebSearchCountryCode)
	if err != nil {
		return PromptExplorerResult{}, err
	}

	highlightBrand := strings.TrimSpace(domain.SanitizeNUL(in.HighlightBrand))
	if utf8.RuneCountInString(highlightBrand) > ExplorerMaxHighlightBrandRunes {
		return PromptExplorerResult{}, fmt.Errorf("%w: highlight_brand must not exceed %d characters", domain.ErrValidation, ExplorerMaxHighlightBrandRunes)
	}
	var highlightBrandPtr *string
	if highlightBrand != "" {
		hb := highlightBrand
		highlightBrandPtr = &hb
	}

	if err := validateOptionalResearchMaxCost(in.MaxCostUSD); err != nil {
		return PromptExplorerResult{}, err
	}

	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return PromptExplorerResult{}, err
	}

	effectiveRequestedCC := requestedCC
	if webSearch && effectiveRequestedCC == "" && in.AutoResolveProjectCountry {
		effectiveRequestedCC = ProjectWebSearchCountry(project.LocationCode, models)
	}

	// Build per-model execution plans (pre-flight country checks first, zero outbound calls).
	plans := make([]explorerModelPlan, len(models))
	for i, slug := range models {
		ceiling, cErr := ExplorerModelCostCeilingUSD(slug, webSearch)
		if cErr != nil {
			return PromptExplorerResult{}, cErr
		}
		plan := explorerModelPlan{
			index:      i,
			slug:       slug,
			ceilingUSD: ceiling,
		}
		if webSearch {
			switch slug {
			case ModelSlugGemini:
				// Gemini ignores web_search_country_code.
				plan.modelCC = ""
			case ModelSlugClaude:
				if effectiveRequestedCC != "" && !isClaudeAllowedCountry(effectiveRequestedCC) {
					errRes := newExplorerErrorResult(
						slug,
						"",
						CodeUnsupportedCountry,
						fmt.Sprintf("Claude web search does not support country %q", effectiveRequestedCC),
					)
					plan.preflightErr = &errRes
				} else {
					plan.modelCC = effectiveRequestedCC
				}
			default:
				plan.modelCC = effectiveRequestedCC
			}
		}
		plans[i] = plan
	}

	// EstimateOnly dry-run: zero outbound calls, zero ledger writes, accounts for warm filecache hits.
	if in.EstimateOnly {
		var estimatedUSD float64
		for i := range plans {
			p := &plans[i]
			if p.preflightErr != nil {
				continue
			}
			if cachedModelName, ok := s.cachedLatestModelName(p.slug); ok && s.cache != nil {
				key := explorerCacheKey(projectID, p.slug, cachedModelName, webSearch, p.modelCC, collapsedPrompt)
				var probe explorerCachePayload
				if hit, cacheErr := s.cache.Get(CacheNamespacePromptExplorer, key, PromptExplorerCacheSchemaVersion, &probe); cacheErr == nil && hit {
					continue
				}
			}
			estimatedUSD += p.ceilingUSD
		}
		return PromptExplorerResult{
			Prompt:           trimmedPrompt,
			HighlightBrand:   highlightBrandPtr,
			FetchedAt:        s.nowUTC(),
			Results:          []ExplorerModelResult{},
			EstimatedCostUSD: round6(estimatedUSD),
		}, nil
	}

	// Resolve model_name and probe 7-day v7 filecache for every eligible model.
	dfsConfigured := s.dfs != nil && s.dfs.IsConfigured(ctx)
	uncachedCount := 0
	var uncachedCeilingUSD float64

	for i := range plans {
		p := &plans[i]
		if p.preflightErr != nil {
			continue
		}

		var modelName string
		if dfsConfigured {
			resolved, rErr := s.dfs.ResolveLatestModelName(ctx, p.slug)
			if rErr != nil {
				if ctx.Err() != nil {
					return PromptExplorerResult{}, ctx.Err()
				}
				if isExplorerAbortError(rErr) {
					return PromptExplorerResult{}, mapExternalError(rErr)
				}
				errRes := newExplorerErrorResult(p.slug, "", CodeUpstreamError, explorerErrorMessage(rErr))
				p.preflightErr = &errRes
				continue
			}
			modelName = strings.TrimSpace(domain.SanitizeNUL(resolved))
			if modelName == "" {
				errRes := newExplorerErrorResult(p.slug, "", CodeUpstreamError, fmt.Sprintf("resolved empty model_name for %s", p.slug))
				p.preflightErr = &errRes
				continue
			}
			s.recordLatestModelName(p.slug, modelName)
		} else if cachedModelName, ok := s.cachedLatestModelName(p.slug); ok {
			modelName = cachedModelName
		}

		p.modelName = modelName
		if modelName != "" {
			p.cacheKey = explorerCacheKey(projectID, p.slug, modelName, webSearch, p.modelCC, collapsedPrompt)
			if s.cache != nil {
				var cached explorerCachePayload
				if hit, cacheErr := s.cache.Get(CacheNamespacePromptExplorer, p.cacheKey, PromptExplorerCacheSchemaVersion, &cached); cacheErr == nil && hit {
					res := buildCachedExplorerResult(p.slug, modelName, cached, highlightBrand)
					p.cachedResult = &res
					continue
				}
			}
		}

		p.needsLiveCall = true
		uncachedCount++
		uncachedCeilingUSD += p.ceilingUSD
	}

	uncachedCeilingUSD = round6(uncachedCeilingUSD)

	// Pre-flight provider configuration and aggregate budget check for uncached eligible models.
	if uncachedCount > 0 {
		if !dfsConfigured {
			return PromptExplorerResult{}, ErrProviderNotConfigured("DataForSEO credentials are not configured")
		}
		if err := s.checkExplorerBudget(ctx, projectID, uncachedCeilingUSD, in.MaxCostUSD); err != nil {
			return PromptExplorerResult{}, err
		}
	}

	// Execute uncached eligible models concurrently while preserving exact caller order.
	liveOutcomes := make([]explorerLiveOutcome, len(plans))
	var (
		retryMaxMu         sync.Mutex
		reservedCeilingUSD = uncachedCeilingUSD
	)
	tryReserveRetryCeiling := func(ceiling float64) bool {
		if in.MaxCostUSD == nil {
			return true
		}
		retryMaxMu.Lock()
		defer retryMaxMu.Unlock()
		if round6(reservedCeilingUSD+ceiling) > round6(*in.MaxCostUSD) {
			return false
		}
		reservedCeilingUSD = round6(reservedCeilingUSD + ceiling)
		return true
	}

	if uncachedCount > 0 {
		var wg sync.WaitGroup
		for i := range plans {
			if !plans[i].needsLiveCall {
				continue
			}
			plan := plans[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				liveOutcomes[plan.index] = s.executeLiveModel(
					ctx,
					projectID,
					plan,
					trimmedPrompt,
					webSearch,
					highlightBrand,
					tryReserveRetryCeiling,
				)
			}()
		}
		wg.Wait()
	}

	// Inspect abort errors in deterministic caller order before assembling results.
	for i := range plans {
		if plans[i].needsLiveCall && liveOutcomes[i].abortErr != nil {
			return PromptExplorerResult{}, liveOutcomes[i].abortErr
		}
	}

	results := make([]ExplorerModelResult, len(plans))
	for i := range plans {
		switch {
		case plans[i].preflightErr != nil:
			results[i] = *plans[i].preflightErr
		case plans[i].cachedResult != nil:
			results[i] = *plans[i].cachedResult
		default:
			results[i] = liveOutcomes[i].result
		}
	}

	return PromptExplorerResult{
		Prompt:           trimmedPrompt,
		HighlightBrand:   highlightBrandPtr,
		FetchedAt:        s.nowUTC(),
		Results:          results,
		EstimatedCostUSD: uncachedCeilingUSD,
	}, nil
}

// --- Internal helpers ---

func (s *PromptExplorer) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *PromptExplorer) checkExplorerBudget(ctx context.Context, projectID uuid.UUID, ceilingUSD float64, callerMaxCostUSD *float64) error {
	if callerMaxCostUSD != nil && round6(ceilingUSD) > round6(*callerMaxCostUSD) {
		return ErrCostLimitExceeded(
			fmt.Sprintf("estimated prompt explorer cost $%.6f exceeds max_cost_usd $%.6f", ceilingUSD, *callerMaxCostUSD),
		)
	}
	if s.budget != nil {
		if err := s.budget.CheckBudget(ctx, projectID, ceilingUSD, callerMaxCostUSD); err != nil {
			return wrapBudgetError(err)
		}
	}
	return nil
}

func (s *PromptExplorer) executeLiveModel(
	ctx context.Context,
	projectID uuid.UUID,
	plan explorerModelPlan,
	trimmedPrompt string,
	webSearch bool,
	highlightBrand string,
	tryReserveRetryCeiling func(float64) bool,
) explorerLiveOutcome {
	req := LLMResponseReq{
		ProjectID:               projectID,
		Slug:                    plan.slug,
		ModelName:               plan.modelName,
		UserPrompt:              trimmedPrompt,
		WebSearch:               webSearch,
		ForceWebSearch:          webSearch && plan.slug == ModelSlugClaude,
		WebSearchCountryISOCode: plan.modelCC,
		MaxOutputTokens:         explorerDefaultMaxOutputTokens,
	}

	resp, err := s.dfs.FetchLLMResponse(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return explorerLiveOutcome{abortErr: ctx.Err()}
		}
		if isExplorerAbortError(err) {
			return explorerLiveOutcome{abortErr: mapExternalError(err)}
		}
		errCode := CodeUpstreamError
		var aiErr *AiVisibilityError
		if errors.As(err, &aiErr) && (aiErr.Code == CodeUnsupportedMarket || aiErr.Code == CodeUnsupportedCountry) {
			errCode = CodeUnsupportedCountry
		}
		return explorerLiveOutcome{
			result: newExplorerErrorResult(plan.slug, plan.modelName, errCode, explorerErrorMessage(err)),
		}
	}

	parsed, parseErr := parseExplorerLLMResponse(resp, plan.modelName)
	if parseErr != nil {
		return explorerLiveOutcome{
			result: newExplorerErrorResult(plan.slug, plan.modelName, CodeUpstreamError, explorerErrorMessage(parseErr)),
		}
	}

	// Retry-once heuristic on non-Claude models when web_search=true returned web_search=false.
	// Guarded by BudgetChecker; fail-open retains call 1's paid response if budget declines,
	// retry fails, or retry returns an unparseable/blank payload.
	if webSearch && plan.slug != ModelSlugClaude && !parsed.WebSearch {
		if tryReserveRetryCeiling(plan.ceilingUSD) {
			allowRetry := true
			if s.budget != nil {
				if bErr := s.budget.CheckBudget(ctx, projectID, plan.ceilingUSD, nil); bErr != nil {
					allowRetry = false
				}
			}
			if allowRetry {
				retryResp, retryErr := s.dfs.FetchLLMResponse(ctx, req)
				if retryErr == nil {
					retryParsed, retryParseErr := parseExplorerLLMResponse(retryResp, plan.modelName)
					if retryParseErr == nil && retryParsed.WebSearch && (strings.TrimSpace(retryParsed.Text) != "" || strings.TrimSpace(parsed.Text) == "") {
						parsed = retryParsed
					}
				}
			}
		}
	}

	var countryPtr *string
	if parsed.WebSearch && plan.modelCC != "" {
		cc := plan.modelCC
		countryPtr = &cc
	}

	// Only persist non-empty answers to the 7-day cache so transient blank responses never freeze.
	if s.cache != nil && plan.cacheKey != "" && strings.TrimSpace(parsed.Text) != "" {
		cachedCitations := make([]explorerCachedCitation, len(parsed.Citations))
		for i, c := range parsed.Citations {
			cachedCitations[i] = explorerCachedCitation{
				URL:    c.URL,
				Domain: c.Domain,
				Title:  cloneStrPtr(c.Title),
			}
		}
		payload := explorerCachePayload{
			ModelName:            parsed.ModelName,
			Text:                 parsed.Text,
			Citations:            cachedCitations,
			FanOutQueries:        nonNilStringSlice(parsed.FanOutQueries),
			OutputTokens:         parsed.OutputTokens,
			WebSearch:            parsed.WebSearch,
			WebSearchCountryCode: cloneStrPtr(countryPtr),
		}
		if setErr := s.cache.Set(CacheNamespacePromptExplorer, plan.cacheKey, PromptExplorerCacheSchemaVersion, PromptExplorerCacheTTL, payload); setErr != nil {
			slog.Warn("aivis: write prompt explorer filecache failed", "model", string(plan.slug), "error", setErr)
		}
	}

	mentioned, spans, updatedCitations := ReapplyHighlightBrand(parsed.Text, parsed.Citations, highlightBrand)
	return explorerLiveOutcome{
		result: ExplorerModelResult{
			Model:                plan.slug,
			ModelName:            parsed.ModelName,
			Status:               explorerStatusOK,
			Text:                 parsed.Text,
			Citations:            updatedCitations,
			FanOutQueries:        nonNilStringSlice(parsed.FanOutQueries),
			OutputTokens:         parsed.OutputTokens,
			WebSearch:            parsed.WebSearch,
			WebSearchCountryCode: countryPtr,
			BrandMentioned:       mentioned,
			HighlightSpans:       spans,
			CacheHit:             false,
		},
	}
}

func (s *PromptExplorer) recordLatestModelName(slug ModelSlug, modelName string) {
	if s == nil || modelName == "" {
		return
	}
	s.mu.Lock()
	if s.lastModels == nil {
		s.lastModels = make(map[ModelSlug]string, explorerMaxModels)
	}
	s.lastModels[slug] = modelName
	s.mu.Unlock()

	if s.cache != nil {
		if setErr := s.cache.Set(CacheNamespacePromptExplorer, explorerLatestModelKey(slug), PromptExplorerCacheSchemaVersion, PromptExplorerCacheTTL, modelName); setErr != nil {
			slog.Warn("aivis: write prompt explorer latest model pointer failed", "model", string(slug), "error", setErr)
		}
	}
}

func (s *PromptExplorer) cachedLatestModelName(slug ModelSlug) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.RLock()
	name := s.lastModels[slug]
	s.mu.RUnlock()
	if name != "" {
		return name, true
	}
	if s.cache != nil {
		var diskName string
		if hit, err := s.cache.Get(CacheNamespacePromptExplorer, explorerLatestModelKey(slug), PromptExplorerCacheSchemaVersion, &diskName); err == nil && hit {
			cleaned := strings.TrimSpace(domain.SanitizeNUL(diskName))
			if cleaned != "" {
				return cleaned, true
			}
		}
	}
	return "", false
}

func explorerLatestModelKey(slug ModelSlug) string {
	return "v7:latest-model:" + string(slug)
}

func explorerCacheKey(projectID uuid.UUID, slug ModelSlug, modelName string, webSearch bool, modelCC, collapsedPrompt string) string {
	ccOrNone := "none"
	if webSearch && modelCC != "" {
		ccOrNone = modelCC
	}
	return fmt.Sprintf("v7:project:%s:model:%s:modelName:%s:web:%t:cc:%s:prompt:%s",
		projectID.String(),
		string(slug),
		modelName,
		webSearch,
		ccOrNone,
		collapsedPrompt,
	)
}

func buildCachedExplorerResult(
	slug ModelSlug,
	resolvedModelName string,
	cached explorerCachePayload,
	highlightBrand string,
) ExplorerModelResult {
	modelName := strings.TrimSpace(domain.SanitizeNUL(cached.ModelName))
	if modelName == "" {
		modelName = resolvedModelName
	}
	text := domain.SanitizeNUL(cached.Text)

	baseCitations := make([]ExplorerCitation, 0, min(len(cached.Citations), ExplorerMaxCitations))
	for _, c := range cached.Citations {
		if len(baseCitations) >= ExplorerMaxCitations {
			break
		}
		baseCitations = append(baseCitations, ExplorerCitation{
			URL:          c.URL,
			Domain:       c.Domain,
			Title:        cloneStrPtr(c.Title),
			MatchedBrand: false,
		})
	}

	fanOut := sanitizeFanOutQueries(cached.FanOutQueries)
	tokens := cached.OutputTokens
	if tokens < 0 {
		tokens = 0
	}

	mentioned, spans, updatedCitations := ReapplyHighlightBrand(text, baseCitations, highlightBrand)
	return ExplorerModelResult{
		Model:                slug,
		ModelName:            modelName,
		Status:               explorerStatusOK,
		Text:                 text,
		Citations:            updatedCitations,
		FanOutQueries:        fanOut,
		OutputTokens:         tokens,
		WebSearch:            cached.WebSearch,
		WebSearchCountryCode: cloneStrPtr(cached.WebSearchCountryCode),
		BrandMentioned:       mentioned,
		HighlightSpans:       spans,
		CacheHit:             true,
	}
}

func parseExplorerLLMResponse(resp LLMResponseResult, resolvedModelName string) (parsedExplorerResponse, error) {
	cleanedInput := bytes.TrimSpace(domain.SanitizeNULJSON(resp.Result))
	if len(cleanedInput) == 0 {
		return parsedExplorerResponse{}, errors.New("upstream returned empty LLM response payload")
	}
	if bytes.Equal(cleanedInput, []byte("null")) {
		return parsedExplorerResponse{}, errors.New("upstream returned null LLM response payload")
	}
	if cleanedInput[0] != '{' || !json.Valid(cleanedInput) {
		return parsedExplorerResponse{}, errors.New("upstream returned malformed LLM response JSON")
	}

	var payload explorerRawPayload
	if err := json.Unmarshal(cleanedInput, &payload); err != nil {
		return parsedExplorerResponse{}, fmt.Errorf("decode LLM response payload: %w", err)
	}

	var (
		parts                []string
		annotationCandidates []RawCitation
		rawFanOut            []string
	)
	rawFanOut = append(rawFanOut, payload.FanOutQueries...)

	for _, item := range payload.Items {
		if len(item.FanOutQueries) > 0 {
			rawFanOut = append(rawFanOut, item.FanOutQueries...)
		}
		if item.Type != "message" {
			continue
		}
		for _, sec := range item.Sections {
			txt := domain.SanitizeNUL(sec.Text)
			if strings.TrimSpace(txt) != "" {
				parts = append(parts, txt)
			}
			annotationCandidates = appendRawCitations(annotationCandidates, sec.Annotations, SourceOriginAnnotation)
		}
	}

	normSources := NormalizeCitations(annotationCandidates)
	if len(normSources) == 0 && len(payload.SearchResults) > 0 {
		normSources = NormalizeCitations(appendRawCitations(nil, payload.SearchResults, SourceOriginReference))
	}
	if len(normSources) > ExplorerMaxCitations {
		normSources = normSources[:ExplorerMaxCitations]
	}
	citations := make([]ExplorerCitation, 0, len(normSources))
	for _, src := range normSources {
		citations = append(citations, ExplorerCitation{
			URL:          src.URL,
			Domain:       src.Domain,
			Title:        cloneStrPtr(src.Title),
			MatchedBrand: false,
		})
	}

	tokens := payload.OutputTokens
	if tokens < 0 {
		tokens = 0
	}

	modelName := firstNonEmptySanitizedString(payload.ModelName, payload.Model, resp.ModelName, resolvedModelName)
	return parsedExplorerResponse{
		ModelName:     modelName,
		Text:          domain.SanitizeNUL(strings.Join(parts, "\n\n")),
		Citations:     citations,
		FanOutQueries: sanitizeFanOutQueries(rawFanOut),
		OutputTokens:  tokens,
		WebSearch:     payload.WebSearch,
	}, nil
}

func validateExplorerModels(raw []ModelSlug) ([]ModelSlug, error) {
	if len(raw) == 0 {
		return []ModelSlug{ModelSlugChatGPT}, nil
	}
	if len(raw) > explorerMaxModels {
		return nil, fmt.Errorf("%w: models cannot exceed %d entries", domain.ErrValidation, explorerMaxModels)
	}
	seen := make(map[ModelSlug]struct{}, len(raw))
	out := make([]ModelSlug, 0, len(raw))
	for _, entry := range raw {
		slug := ModelSlug(strings.TrimSpace(domain.SanitizeNUL(string(entry))))
		if _, err := ExplorerModelCostCeilingUSD(slug, true); err != nil {
			return nil, err
		}
		if _, dup := seen[slug]; dup {
			return nil, fmt.Errorf("%w: duplicate model %q", domain.ErrValidation, slug)
		}
		seen[slug] = struct{}{}
		out = append(out, slug)
	}
	return out, nil
}

func normalizeExplorerCountryCode(raw string) (string, error) {
	cc := strings.ToUpper(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if cc == "" {
		return "", nil
	}
	if len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
		return "", fmt.Errorf("%w: web_search_country_code must be a 2-letter ISO 3166-1 alpha-2 code, got %q", domain.ErrValidation, raw)
	}
	return cc, nil
}

func isClaudeAllowedCountry(cc string) bool {
	_, ok := claudeAllowedCountrySet[cc]
	return ok
}

func isExplorerAbortError(err error) bool {
	if err == nil {
		return false
	}
	var aiErr *AiVisibilityError
	if errors.As(err, &aiErr) {
		switch aiErr.Code {
		case CodeCostLimitExceeded, CodeProviderNotConfigured:
			return true
		}
	}
	return errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrExternalNotConfigured) ||
		errors.Is(err, domain.ErrExternalAuth) ||
		errors.Is(err, domain.ErrExternalBalance) ||
		errors.Is(err, domain.ErrDatabase)
}

func newExplorerErrorResult(slug ModelSlug, modelName, errorCode, msg string) ExplorerModelResult {
	return ExplorerModelResult{
		Model:          slug,
		ModelName:      modelName,
		Status:         explorerStatusError,
		Citations:      []ExplorerCitation{},
		FanOutQueries:  []string{},
		HighlightSpans: []domain.AIVisibilityTextSpan{},
		ErrorCode:      errorCode,
		Message:        strings.TrimSpace(domain.SanitizeNUL(msg)),
	}
}

func explorerErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(domain.SanitizeNUL(domain.UserMessage(err)))
	if msg == "" {
		return "upstream model request failed"
	}
	return msg
}

func sanitizeFanOutQueries(raw []string) []string {
	out := make([]string, 0, min(len(raw), ExplorerMaxFanOutQueries))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		if len(out) >= ExplorerMaxFanOutQueries {
			break
		}
		q := strings.TrimSpace(domain.SanitizeNUL(entry))
		if q == "" {
			continue
		}
		if _, dup := seen[q]; dup {
			continue
		}
		seen[q] = struct{}{}
		out = append(out, q)
	}
	return out
}

func nonNilStringSlice(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func firstNonEmptySanitizedString(values ...string) string {
	for _, v := range values {
		if cleaned := strings.TrimSpace(domain.SanitizeNUL(v)); cleaned != "" {
			return cleaned
		}
	}
	return ""
}
