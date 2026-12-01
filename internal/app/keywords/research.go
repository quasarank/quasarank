package keywords

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	// KeywordsResearchCacheNamespace is the canonical filecache namespace for national keyword research.
	KeywordsResearchCacheNamespace = "keywords-research"
	// KeywordsResearchCacheVersion is the schema version for cached keywords-research payloads.
	KeywordsResearchCacheVersion = 5
	// MinNonSeedForAuto is the minimum non-seed count required before auto mode skips related_keywords fallback.
	MinNonSeedForAuto = 5

	defaultResearchLimit          = 150
	relatedKeywordsDepth          = 3
	keywordMetricsUpsertChunkSize = 100
	maxKeywordRunes               = 255

	labsKeywordSuggestionsPath       = "/v3/dataforseo_labs/google/keyword_suggestions/live"
	labsKeywordIdeasPath             = "/v3/dataforseo_labs/google/keyword_ideas/live"
	labsRelatedKeywordsPath          = "/v3/dataforseo_labs/google/related_keywords/live"
	labsKeywordOverviewPath          = "/v3/dataforseo_labs/google/keyword_overview/live"
	googleAdsKeywordsForKeywordsPath = "/v3/keywords_data/google_ads/keywords_for_keywords/live"

	opKeywordsResearch      = "keywords.research"
	opKeywordsMetrics       = "keywords.metrics"
	opKeywordsRefreshMetric = "keywords.refresh_saved_metrics"
)

// ResearchMode selects which DataForSEO Labs discovery strategy runs for keyword research.
type ResearchMode string

const (
	ModeAuto        ResearchMode = "auto"
	ModeSuggestions ResearchMode = "suggestions"
	ModeIdeas       ResearchMode = "ideas"
	ModeRelated     ResearchMode = "related"
)

// KeywordResearchRow represents one keyword and its commercial SEO metrics.
type KeywordResearchRow struct {
	Keyword           string               `json:"keyword"`
	SearchVolume      *int                 `json:"search_volume"`
	CPC               *float64             `json:"cpc"`
	Competition       *float64             `json:"competition"`
	KeywordDifficulty *int                 `json:"keyword_difficulty"`
	Intent            string               `json:"intent"`
	Trend             []MonthlySearchPoint `json:"trend"`
}

// ResearchInput configures a 211-country national or city/county local keyword research request.
type ResearchInput struct {
	ProjectID          uuid.UUID    `json:"project_id"`
	Keywords           []string     `json:"keywords"`
	LocationCode       *int         `json:"location_code,omitempty"`
	LanguageCode       *string      `json:"language_code,omitempty"`
	LocationName       string       `json:"location_name,omitempty"`
	ResultLimit        int          `json:"result_limit,omitempty"`
	Mode               ResearchMode `json:"mode,omitempty"`
	IncludeClickstream bool         `json:"include_clickstream,omitempty"`
	GroupKeywords      bool         `json:"group_keywords,omitempty"`
	EstimateOnly       bool         `json:"estimate_only,omitempty"`
	MaxCostUSD         *float64     `json:"max_cost_usd,omitempty"`
}

// ResearchResult contains keyword research rows and execution/cache metadata.
type ResearchResult struct {
	Rows             []KeywordResearchRow `json:"rows"`
	Source           string               `json:"source"`
	UsedFallback     bool                 `json:"used_fallback"`
	Provider         Provider             `json:"provider"`
	Localized        bool                 `json:"localized"`
	LocationName     string               `json:"location_name,omitempty"`
	CacheHit         bool                 `json:"cache_hit"`
	EstimatedCostUSD float64              `json:"estimated_cost_usd"`
}

// GetKeywordMetricsInput configures a batch metric lookup across Labs, local Ads, or Google Ads markets.
type GetKeywordMetricsInput struct {
	ProjectID            uuid.UUID `json:"project_id"`
	Keywords             []string  `json:"keywords"`
	LocationCode         *int      `json:"location_code,omitempty"`
	LanguageCode         *string   `json:"language_code,omitempty"`
	LocationName         string    `json:"location_name,omitempty"`
	IncludeClickstream   bool      `json:"include_clickstream,omitempty"`
	IncludeMonthlyTrends *bool     `json:"include_monthly_trends,omitempty"`
	SortBy               string    `json:"sort_by,omitempty"`
	EstimateOnly         bool      `json:"estimate_only,omitempty"`
	MaxCostUSD           *float64  `json:"max_cost_usd,omitempty"`
}

// GetKeywordMetricsResult contains batch keyword metric rows and missing/degraded telemetry.
type GetKeywordMetricsResult struct {
	Rows               []KeywordResearchRow `json:"rows"`
	MissingVolumeCount int                  `json:"missing_volume_count"`
	Degraded           bool                 `json:"degraded"`
	EstimatedCostUSD   float64              `json:"estimated_cost_usd"`
}

// RefreshSavedMetricsInput refreshes national keyword metrics for a project's saved keywords.
type RefreshSavedMetricsInput struct {
	ProjectID       uuid.UUID   `json:"project_id"`
	SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids,omitempty"`
	EstimateOnly    bool        `json:"estimate_only,omitempty"`
	MaxCostUSD      *float64    `json:"max_cost_usd,omitempty"`
}

// RefreshSavedMetricsResult reports the number of saved keyword metric rows upserted.
type RefreshSavedMetricsResult struct {
	Updated          int     `json:"updated"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
}

// ServiceOptions wires dependencies for keywords.Service.
type ServiceOptions struct {
	Repo              Repository
	Projects          *projects.Service
	Cache             *filecache.Store
	DataForSEO        *external.DataForSEOClient
	BudgetGuard       *external.BudgetGuard
	Locations         *LocationCatalog
	RegistryProvider  func() *provider.Registry
	WebsiteResearcher WebsiteResearcher
	GSCSeeds          GSCSeedSource
	TrackerTopics     TrackerTopicSource
	Clock             func() time.Time
	Sleep             func(context.Context, time.Duration) error
	Logger            *slog.Logger
}

// Service orchestrates 211-country keyword research, city/county local volume overrides,
// batch keyword metric enrichment (with data.serp_enrichment hot-swap), zero-cost seed suggestions,
// saved keyword and tag management, OWASP-safe CSV import/export, and saved metric refresh.
type Service struct {
	repo              Repository
	projects          *projects.Service
	cache             *filecache.Store
	dataForSEO        *external.DataForSEOClient
	budgetGuard       *external.BudgetGuard
	locations         *LocationCatalog
	registryProvider  func() *provider.Registry
	websiteResearcher WebsiteResearcher
	gscSeeds          GSCSeedSource
	trackerTopics     TrackerTopicSource
	now               func() time.Time
	sleep             func(context.Context, time.Duration) error
	logger            *slog.Logger
}

// NewService constructs a keywords.Service with safe defaults for optional helpers.
func NewService(opts ServiceOptions) *Service {
	nowFn := opts.Clock
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultContextSleep
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	locations := opts.Locations
	if locations == nil && opts.DataForSEO != nil {
		locations = NewLocationCatalog(opts.DataForSEO, opts.Cache)
	}
	return &Service{
		repo:              opts.Repo,
		projects:          opts.Projects,
		cache:             opts.Cache,
		dataForSEO:        opts.DataForSEO,
		budgetGuard:       opts.BudgetGuard,
		locations:         locations,
		registryProvider:  opts.RegistryProvider,
		websiteResearcher: normalizeNilWebsiteResearcher(opts.WebsiteResearcher),
		gscSeeds:          normalizeNilGSCSeedSource(opts.GSCSeeds),
		trackerTopics:     normalizeNilTrackerTopicSource(opts.TrackerTopics),
		now:               nowFn,
		sleep:             sleepFn,
		logger:            logger,
	}
}

func defaultContextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NormalizeIntent maps raw upstream search intent labels to the 5 canonical values
// ("informational", "commercial", "transactional", "navigational", "unknown").
func NormalizeIntent(raw *string) string {
	if raw == nil {
		return "unknown"
	}
	lower := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(*raw)))
	switch {
	case strings.Contains(lower, "inform"):
		return "informational"
	case strings.Contains(lower, "commerc"):
		return "commercial"
	case strings.Contains(lower, "transact"):
		return "transactional"
	case strings.Contains(lower, "navig"):
		return "navigational"
	default:
		return "unknown"
	}
}

// InterleaveRows merges slices a and b by alternating a[i] then b[i], deduplicating
// case-insensitively by normalized keyword (earlier element wins) and capping at limit.
func InterleaveRows(a, b []KeywordResearchRow, limit int) []KeywordResearchRow {
	if limit <= 0 {
		return []KeywordResearchRow{}
	}
	maxLen := max(len(a), len(b))
	out := make([]KeywordResearchRow, 0, min(len(a)+len(b), limit))
	seen := make(map[string]struct{}, min(len(a)+len(b), limit))

	appendIfNew := func(row KeywordResearchRow) bool {
		key := NormalizeKeyword(domain.SanitizeNUL(row.Keyword))
		if key == "" {
			return false
		}
		if _, dup := seen[key]; dup {
			return false
		}
		seen[key] = struct{}{}
		out = append(out, cloneResearchRow(row))
		return len(out) >= limit
	}

	for i := 0; i < maxLen; i++ {
		if i < len(a) && appendIfNew(a[i]) {
			return out
		}
		if i < len(b) && appendIfNew(b[i]) {
			return out
		}
	}
	return out
}

type rawMonthlySearch struct {
	Year         int    `json:"year"`
	Month        int    `json:"month"`
	SearchVolume *int64 `json:"search_volume"`
}

type rawLabsKeywordInfo struct {
	SearchVolume    *int64             `json:"search_volume"`
	CPC             *float64           `json:"cpc"`
	Competition     *float64           `json:"competition"`
	MonthlySearches []rawMonthlySearch `json:"monthly_searches"`
}

type rawLabsClickstreamInfo struct {
	SearchVolume    *int64             `json:"search_volume"`
	MonthlySearches []rawMonthlySearch `json:"monthly_searches"`
}

type rawLabsKeywordProperties struct {
	KeywordDifficulty *float64 `json:"keyword_difficulty"`
}

type rawLabsSearchIntentInfo struct {
	MainIntent *string `json:"main_intent"`
}

type rawLabsKeywordItem struct {
	Keyword                string                    `json:"keyword"`
	KeywordInfo            *rawLabsKeywordInfo       `json:"keyword_info"`
	KeywordInfoClickstream *rawLabsClickstreamInfo   `json:"keyword_info_normalized_with_clickstream"`
	KeywordProperties      *rawLabsKeywordProperties `json:"keyword_properties"`
	SearchIntentInfo       *rawLabsSearchIntentInfo  `json:"search_intent_info"`
}

type rawLabsSuggestionsResult struct {
	SeedKeyword     string               `json:"seed_keyword"`
	SeedKeywordData *rawLabsKeywordItem  `json:"seed_keyword_data"`
	Items           []rawLabsKeywordItem `json:"items"`
}

type rawLabsIdeasResult struct {
	Items []rawLabsKeywordItem `json:"items"`
}

type rawLabsRelatedWrapper struct {
	KeywordData *rawLabsKeywordItem `json:"keyword_data"`
}

type rawLabsRelatedResult struct {
	Items []rawLabsRelatedWrapper `json:"items"`
}

type rawLabsOverviewResult struct {
	Items []rawLabsKeywordItem `json:"items"`
}

type labsSuggestionsTaskReq struct {
	Keyword                string `json:"keyword"`
	LocationCode           int    `json:"location_code"`
	LanguageCode           string `json:"language_code"`
	Limit                  int    `json:"limit"`
	IncludeSeedKeyword     bool   `json:"include_seed_keyword"`
	ExactMatch             bool   `json:"exact_match"`
	IncludeSerpInfo        bool   `json:"include_serp_info"`
	IncludeClickstreamData bool   `json:"include_clickstream_data"`
	IgnoreSynonyms         bool   `json:"ignore_synonyms"`
	Filters                []any  `json:"filters,omitempty"`
}

type labsIdeasTaskReq struct {
	Keywords               []string `json:"keywords"`
	LocationCode           int      `json:"location_code"`
	LanguageCode           string   `json:"language_code"`
	Limit                  int      `json:"limit"`
	CloselyVariants        bool     `json:"closely_variants"`
	IncludeSerpInfo        bool     `json:"include_serp_info"`
	IncludeClickstreamData bool     `json:"include_clickstream_data"`
	IgnoreSynonyms         bool     `json:"ignore_synonyms"`
}

type labsRelatedTaskReq struct {
	Keyword                string `json:"keyword"`
	LocationCode           int    `json:"location_code"`
	LanguageCode           string `json:"language_code"`
	Depth                  int    `json:"depth"`
	Limit                  int    `json:"limit"`
	IncludeSerpInfo        bool   `json:"include_serp_info"`
	IncludeClickstreamData bool   `json:"include_clickstream_data"`
	IgnoreSynonyms         bool   `json:"ignore_synonyms"`
}

type labsOverviewTaskReq struct {
	Keywords               []string `json:"keywords"`
	LocationCode           int      `json:"location_code"`
	LanguageCode           string   `json:"language_code"`
	IncludeSerpInfo        bool     `json:"include_serp_info"`
	IncludeClickstreamData bool     `json:"include_clickstream_data"`
}

type adsKeywordsForKeywordsTaskReq struct {
	Keywords     []string `json:"keywords"`
	LocationCode int      `json:"location_code"`
	LanguageCode *string  `json:"language_code,omitempty"`
	SortBy       string   `json:"sort_by"`
}

type cachedResearchPayload struct {
	Rows         []KeywordResearchRow `json:"rows"`
	Source       string               `json:"source"`
	UsedFallback bool                 `json:"used_fallback"`
	Provider     Provider             `json:"provider"`
	Localized    bool                 `json:"localized"`
	LocationName string               `json:"location_name,omitempty"`
}

func roundUSD(v float64) float64 {
	return math.Round(v*1e9) / 1e9
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMonthlyPoints(pts []MonthlySearchPoint) []MonthlySearchPoint {
	if len(pts) == 0 {
		return []MonthlySearchPoint{}
	}
	return slices.Clone(pts)
}

func cloneResearchRow(r KeywordResearchRow) KeywordResearchRow {
	return KeywordResearchRow{
		Keyword:           r.Keyword,
		SearchVolume:      cloneIntPtr(r.SearchVolume),
		CPC:               cloneFloat64Ptr(r.CPC),
		Competition:       cloneFloat64Ptr(r.Competition),
		KeywordDifficulty: cloneIntPtr(r.KeywordDifficulty),
		Intent:            r.Intent,
		Trend:             cloneMonthlyPoints(r.Trend),
	}
}

func cloneResearchRows(rows []KeywordResearchRow) []KeywordResearchRow {
	if len(rows) == 0 {
		return []KeywordResearchRow{}
	}
	out := make([]KeywordResearchRow, len(rows))
	for i, r := range rows {
		out[i] = cloneResearchRow(r)
	}
	return out
}

func nonNegIntPtrFromInt64(p *int64) *int {
	if p == nil || *p < 0 {
		return nil
	}
	v := int(*p)
	return &v
}

func nonNegFloat64Ptr(p *float64) *float64 {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p < 0 {
		return nil
	}
	v := *p
	return &v
}

func clampedUnitFloat64Ptr(p *float64) *float64 {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return nil
	}
	v := *p
	if v < 0 {
		v = 0
	} else if v > 1 {
		v = 1
	}
	return &v
}

func clampedKDPtr(p *float64) *int {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return nil
	}
	v := int(math.Round(*p))
	if v < 0 {
		v = 0
	} else if v > 100 {
		v = 100
	}
	return &v
}

func convertRawMonthlySearches(rows []rawMonthlySearch) []MonthlySearchPoint {
	if len(rows) == 0 {
		return []MonthlySearchPoint{}
	}
	out := make([]MonthlySearchPoint, 0, len(rows))
	for _, r := range rows {
		vol := 0
		if r.SearchVolume != nil && *r.SearchVolume > 0 {
			vol = int(*r.SearchVolume)
		}
		out = append(out, MonthlySearchPoint{
			Year:         r.Year,
			Month:        r.Month,
			SearchVolume: vol,
		})
	}
	return out
}

func decodeLabsRow(item rawLabsKeywordItem, fallbackKeyword string, includeClickstream bool) (KeywordResearchRow, bool) {
	kw := NormalizeKeyword(domain.SanitizeNUL(item.Keyword))
	if kw == "" {
		kw = NormalizeKeyword(domain.SanitizeNUL(fallbackKeyword))
	}
	if kw == "" {
		return KeywordResearchRow{}, false
	}

	var (
		vol   *int
		cpc   *float64
		comp  *float64
		kd    *int
		trend = []MonthlySearchPoint{}
	)

	if item.KeywordInfo != nil {
		vol = nonNegIntPtrFromInt64(item.KeywordInfo.SearchVolume)
		cpc = nonNegFloat64Ptr(item.KeywordInfo.CPC)
		comp = clampedUnitFloat64Ptr(item.KeywordInfo.Competition)
		trend = convertRawMonthlySearches(item.KeywordInfo.MonthlySearches)
	}

	if includeClickstream && item.KeywordInfoClickstream != nil && item.KeywordInfoClickstream.SearchVolume != nil {
		vol = nonNegIntPtrFromInt64(item.KeywordInfoClickstream.SearchVolume)
		if len(item.KeywordInfoClickstream.MonthlySearches) > 0 {
			trend = convertRawMonthlySearches(item.KeywordInfoClickstream.MonthlySearches)
		}
	}

	if item.KeywordProperties != nil {
		kd = clampedKDPtr(item.KeywordProperties.KeywordDifficulty)
	}

	var rawIntent *string
	if item.SearchIntentInfo != nil {
		rawIntent = item.SearchIntentInfo.MainIntent
	}

	return KeywordResearchRow{
		Keyword:           kw,
		SearchVolume:      vol,
		CPC:               cpc,
		Competition:       comp,
		KeywordDifficulty: kd,
		Intent:            NormalizeIntent(rawIntent),
		Trend:             trend,
	}, true
}

func normalizeInputKeywords(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		kw := NormalizeKeyword(domain.SanitizeNUL(r))
		if kw == "" {
			continue
		}
		if utf8.RuneCountInString(kw) > maxKeywordRunes {
			return nil, fmt.Errorf("%w: keyword exceeds %d characters", domain.ErrValidation, maxKeywordRunes)
		}
		if _, dup := seen[kw]; dup {
			continue
		}
		seen[kw] = struct{}{}
		out = append(out, kw)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	return out, nil
}

func validateResultLimit(limit int) (int, error) {
	if limit == 0 {
		return defaultResearchLimit, nil
	}
	switch limit {
	case 150, 300, 500:
		return limit, nil
	default:
		return 0, fmt.Errorf("%w: result_limit must be 150, 300, or 500", domain.ErrValidation)
	}
}

func validateResearchMode(mode ResearchMode) (ResearchMode, error) {
	m := ResearchMode(strings.ToLower(strings.TrimSpace(string(mode))))
	if m == "" {
		return ModeAuto, nil
	}
	switch m {
	case ModeAuto, ModeSuggestions, ModeIdeas, ModeRelated:
		return m, nil
	default:
		return "", fmt.Errorf("%w: unsupported research mode %q", domain.ErrValidation, mode)
	}
}

func validateMetricsSortBy(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "search_volume", "keyword_difficulty", "cpc", "competition":
		return s, nil
	default:
		return "", fmt.Errorf("%w: unsupported sort_by %q", domain.ErrValidation, raw)
	}
}

func buildResearchCacheKey(
	projectID uuid.UUID,
	keywords []string,
	locationCode int,
	languageCode string,
	resultLimit int,
	mode ResearchMode,
	includeClickstream bool,
	groupKeywords bool,
	locationName string,
) string {
	// json.Marshal sorts map keys deterministically in lexicographic order.
	m := map[string]any{
		"clickstream":    includeClickstream,
		"depth":          relatedKeywordsDepth,
		"group_keywords": groupKeywords,
		"keywords":       keywords,
		"language_code":  languageCode,
		"location_code":  locationCode,
		"mode":           string(mode),
		"project_id":     projectID.String(),
		"result_limit":   resultLimit,
	}
	if locationName != "" {
		m["location_name"] = locationName
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func scopedSubCallContext(ctx context.Context, scope bool, lane string, idx int) context.Context {
	if !scope {
		return ctx
	}
	opts := external.CallOptionsFromContext(ctx)
	if strings.TrimSpace(opts.IdempotencyKey) == "" {
		return ctx
	}
	opts.IdempotencyKey = fmt.Sprintf("%s:%s:%d", strings.TrimSpace(opts.IdempotencyKey), lane, idx)
	return external.WithCallOptions(ctx, opts)
}

func (s *Service) buildCallContext(ctx context.Context, projectID uuid.UUID, estimateOnly bool, maxCostUSD *float64) (context.Context, bool) {
	callCtx := external.WithProjectID(ctx, projectID)
	if estimateOnly {
		callCtx = external.WithEstimateOnly(callCtx, true)
	}
	if maxCostUSD != nil {
		callCtx = external.WithMaxCostUSD(callCtx, *maxCostUSD)
	}
	isEstimateOnly := estimateOnly || external.CallOptionsFromContext(callCtx).EstimateOnly
	return callCtx, isEstimateOnly
}

func (s *Service) checkBudget(ctx context.Context, operation string, estUSD float64) error {
	if s != nil && s.budgetGuard != nil {
		return s.budgetGuard.CheckBudget(ctx, operation, estUSD)
	}
	if external.CallOptionsFromContext(ctx).EstimateOnly {
		return &external.EstimateOnlyError{
			Estimate: external.CostEstimateReport{
				Operation:    operation,
				EstimatedUSD: roundUSD(estUSD),
			},
		}
	}
	return nil
}

func (s *Service) remoteSERPEnricher() domain.SearchDataEnricher {
	if s == nil || s.registryProvider == nil {
		return nil
	}
	reg := s.registryProvider()
	if reg == nil {
		return nil
	}
	if reg.StatusSnapshot()[domain.CapDataSERPEnrichment] != config.ModeRemoteAPI {
		return nil
	}
	return reg.SearchDataEnricher()
}

func estimateNationalResearchUSD(
	provider Provider,
	seedKeyword string,
	mode ResearchMode,
	resultLimit int,
	includeClickstream bool,
) (float64, error) {
	if provider == ProviderGoogleAds {
		return external.EstimateCostUSD(external.OperationKeywordsAdsIdeas, external.EstimateInput{TaskCount: 1})
	}
	if HasKeywordWildcard(seedKeyword) {
		return external.EstimateCostUSD(external.OperationLabsKeywordSuggestions, external.EstimateInput{
			Rows:        resultLimit,
			Clickstream: includeClickstream,
		})
	}
	switch mode {
	case ModeAuto:
		half := (resultLimit + 1) / 2
		sEst, err := external.EstimateCostUSD(external.OperationLabsKeywordSuggestions, external.EstimateInput{
			Rows:        half,
			Clickstream: includeClickstream,
		})
		if err != nil {
			return 0, err
		}
		iEst, err := external.EstimateCostUSD(external.OperationLabsKeywordIdeas, external.EstimateInput{
			Rows:        half,
			Clickstream: includeClickstream,
		})
		if err != nil {
			return 0, err
		}
		rEst, err := external.EstimateCostUSD(external.OperationLabsRelatedKeywords, external.EstimateInput{
			Rows:        resultLimit,
			Clickstream: includeClickstream,
		})
		if err != nil {
			return 0, err
		}
		return roundUSD(sEst + iEst + rEst), nil
	case ModeSuggestions:
		return external.EstimateCostUSD(external.OperationLabsKeywordSuggestions, external.EstimateInput{
			Rows:        resultLimit,
			Clickstream: includeClickstream,
		})
	case ModeIdeas:
		return external.EstimateCostUSD(external.OperationLabsKeywordIdeas, external.EstimateInput{
			Rows:        resultLimit,
			Clickstream: includeClickstream,
		})
	case ModeRelated:
		return external.EstimateCostUSD(external.OperationLabsRelatedKeywords, external.EstimateInput{
			Rows:        resultLimit,
			Clickstream: includeClickstream,
		})
	default:
		return 0, fmt.Errorf("%w: unsupported research mode %q", domain.ErrValidation, mode)
	}
}

func (s *Service) rejectBudgetCap(ctx context.Context, operation string, estUSD, limitUSD float64) error {
	cappedCtx := external.WithMaxCostUSD(ctx, limitUSD)
	if s != nil && s.budgetGuard != nil {
		if err := s.budgetGuard.CheckBudget(cappedCtx, operation, estUSD); err != nil {
			return err
		}
	}
	return &external.BudgetExceededError{
		Scope:        "max_cost_override",
		Operation:    operation,
		EstimatedUSD: roundUSD(estUSD),
		LimitUSD:     roundUSD(limitUSD),
	}
}

func appendNationalMetricUpserts(
	dst []KeywordMetricUpsert,
	locationCode int,
	languageCode string,
	rows []KeywordResearchRow,
	fetchedAt time.Time,
) []KeywordMetricUpsert {
	for _, r := range rows {
		kw := NormalizeKeyword(domain.SanitizeNUL(r.Keyword))
		if kw == "" || utf8.RuneCountInString(kw) > maxKeywordRunes {
			continue
		}
		intent := NormalizeIntent(&r.Intent)
		dst = append(dst, KeywordMetricUpsert{
			Keyword:           kw,
			LocationCode:      locationCode,
			LanguageCode:      languageCode,
			SearchVolume:      cloneIntPtr(r.SearchVolume),
			CPC:               nonNegFloat64Ptr(r.CPC),
			Competition:       clampedUnitFloat64Ptr(r.Competition),
			KeywordDifficulty: cloneIntPtr(r.KeywordDifficulty),
			Intent:            &intent,
			MonthlySearches:   cloneMonthlyPoints(r.Trend),
			FetchedAt:         fetchedAt,
		})
	}
	return dst
}

func (s *Service) upsertMetricChunks(ctx context.Context, projectID uuid.UUID, upserts []KeywordMetricUpsert) (int, error) {
	if s == nil || s.repo == nil || len(upserts) == 0 {
		return 0, nil
	}
	totalUpdated := 0
	for start := 0; start < len(upserts); start += keywordMetricsUpsertChunkSize {
		end := min(start+keywordMetricsUpsertChunkSize, len(upserts))
		n, err := s.repo.UpsertKeywordMetrics(ctx, projectID, upserts[start:end])
		if err != nil {
			return totalUpdated, err
		}
		totalUpdated += n
	}
	return totalUpdated, nil
}

func (s *Service) persistNationalMetrics(
	ctx context.Context,
	projectID uuid.UUID,
	locationCode int,
	languageCode string,
	rows []KeywordResearchRow,
) (int, error) {
	if s == nil || s.repo == nil || len(rows) == 0 {
		return 0, nil
	}
	upserts := appendNationalMetricUpserts(make([]KeywordMetricUpsert, 0, len(rows)), locationCode, languageCode, rows, s.now().UTC())
	return s.upsertMetricChunks(ctx, projectID, upserts)
}

// Research executes 211-country national keyword research (94 Labs countries with auto interleaving,
// thin related_keywords fallback, clickstream, and word-bounded wildcards; 117 Google Ads countries)
// or city/county local search volume override with strict no-fallback and zero national DB pollution.
func (s *Service) Research(ctx context.Context, in ResearchInput) (ResearchResult, error) {
	if s == nil || s.projects == nil {
		return ResearchResult{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.ProjectID == uuid.Nil {
		return ResearchResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	project, err := s.projects.Get(ctx, in.ProjectID, false)
	if err != nil {
		return ResearchResult{}, err
	}

	uniqueKeywords, err := normalizeInputKeywords(in.Keywords)
	if err != nil {
		return ResearchResult{}, err
	}
	seedKeyword := uniqueKeywords[0]

	resultLimit, err := validateResultLimit(in.ResultLimit)
	if err != nil {
		return ResearchResult{}, err
	}
	mode, err := validateResearchMode(in.Mode)
	if err != nil {
		return ResearchResult{}, err
	}

	locCode, langCode := ResolveMarket(in.LocationCode, in.LanguageCode, project)
	if err := AssertLanguageForLocation(locCode, langCode); err != nil {
		return ResearchResult{}, err
	}
	if err := ValidateWildcard(seedKeyword, locCode); err != nil {
		return ResearchResult{}, err
	}

	provider := GetKeywordDataProvider(locCode)
	locationName := strings.TrimSpace(domain.SanitizeNUL(in.LocationName))

	// Canonicalize effective flags before cache lookup (Spec §4.2.A).
	effMode := mode
	effClickstream := in.IncludeClickstream
	effGroupKeywords := in.GroupKeywords
	if provider == ProviderGoogleAds {
		effMode = ModeAuto
		effClickstream = false
		effGroupKeywords = false
	}
	if HasKeywordWildcard(seedKeyword) {
		effMode = ModeSuggestions
	}
	if locationName != "" {
		effClickstream = false
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, in.EstimateOnly, in.MaxCostUSD)

	if locationName != "" {
		return s.researchLocalized(
			ctx,
			callCtx,
			isEstimateOnly,
			project.ID,
			uniqueKeywords,
			seedKeyword,
			locCode,
			langCode,
			locationName,
			resultLimit,
			effMode,
			effGroupKeywords,
			provider,
		)
	}

	return s.researchNational(
		ctx,
		callCtx,
		isEstimateOnly,
		project.ID,
		uniqueKeywords,
		seedKeyword,
		locCode,
		langCode,
		resultLimit,
		effMode,
		effClickstream,
		effGroupKeywords,
		provider,
	)
}

func (s *Service) readResearchCache(namespace, key string, version int) (cachedResearchPayload, bool) {
	if s == nil || s.cache == nil {
		return cachedResearchPayload{}, false
	}
	var cached cachedResearchPayload
	hit, err := s.cache.Get(namespace, key, version, &cached)
	if err != nil || !hit {
		return cachedResearchPayload{}, false
	}
	return cached, true
}

func (s *Service) writeResearchCache(namespace, key string, version int, payload cachedResearchPayload) {
	if s == nil || s.cache == nil {
		return
	}
	if err := s.cache.Set(namespace, key, version, KeywordsResearchCacheTTL, payload); err != nil {
		s.logger.Warn("write keywords filecache entry failed", "namespace", namespace, "error", err)
	}
}

func (s *Service) researchNational(
	ctx context.Context,
	callCtx context.Context,
	isEstimateOnly bool,
	projectID uuid.UUID,
	uniqueKeywords []string,
	seedKeyword string,
	locCode int,
	langCode string,
	resultLimit int,
	effMode ResearchMode,
	effClickstream bool,
	effGroupKeywords bool,
	provider Provider,
) (ResearchResult, error) {
	natCacheKey := buildResearchCacheKey(
		projectID, uniqueKeywords, locCode, langCode, resultLimit, effMode, effClickstream, effGroupKeywords, "",
	)
	if cached, hit := s.readResearchCache(KeywordsResearchCacheNamespace, natCacheKey, KeywordsResearchCacheVersion); hit {
		if isEstimateOnly {
			return ResearchResult{}, s.checkBudget(callCtx, opKeywordsResearch, 0)
		}
		return ResearchResult{
			Rows:             cloneResearchRows(cached.Rows),
			Source:           cached.Source,
			UsedFallback:     cached.UsedFallback,
			Provider:         provider,
			Localized:        false,
			LocationName:     "",
			CacheHit:         true,
			EstimatedCostUSD: 0,
		}, nil
	}

	totalEst, err := estimateNationalResearchUSD(provider, seedKeyword, effMode, resultLimit, effClickstream)
	if err != nil {
		return ResearchResult{}, err
	}
	if isEstimateOnly || totalEst > 0 {
		if err := s.checkBudget(callCtx, opKeywordsResearch, totalEst); err != nil {
			return ResearchResult{}, err
		}
	}

	rows, source, usedFallback, err := s.executeNationalResearchUpstream(
		callCtx, seedKeyword, locCode, langCode, resultLimit, effMode, effClickstream, effGroupKeywords, provider,
	)
	if err != nil {
		return ResearchResult{}, err
	}

	if _, err := s.persistNationalMetrics(ctx, projectID, locCode, langCode, rows); err != nil {
		return ResearchResult{}, err
	}

	s.writeResearchCache(KeywordsResearchCacheNamespace, natCacheKey, KeywordsResearchCacheVersion, cachedResearchPayload{
		Rows:         rows,
		Source:       source,
		UsedFallback: usedFallback,
		Provider:     provider,
		Localized:    false,
	})

	return ResearchResult{
		Rows:             rows,
		Source:           source,
		UsedFallback:     usedFallback,
		Provider:         provider,
		Localized:        false,
		LocationName:     "",
		CacheHit:         false,
		EstimatedCostUSD: totalEst,
	}, nil
}

func (s *Service) researchLocalized(
	ctx context.Context,
	callCtx context.Context,
	isEstimateOnly bool,
	projectID uuid.UUID,
	uniqueKeywords []string,
	seedKeyword string,
	locCode int,
	langCode string,
	locationName string,
	resultLimit int,
	effMode ResearchMode,
	effGroupKeywords bool,
	provider Provider,
) (ResearchResult, error) {
	// Step 1: Validate sub-country location BEFORE any paid call (0 paid cost).
	if s.locations == nil {
		return ResearchResult{}, fmt.Errorf("%w: location catalog is not configured", domain.ErrExternalNotConfigured)
	}
	if _, err := s.locations.AssertLocalResearchLocation(ctx, locCode, locationName); err != nil {
		return ResearchResult{}, err
	}

	// Step 2: Check 24h keywords-local cache (strictly isolated from keywords-research).
	localCacheKey := buildResearchCacheKey(
		projectID, uniqueKeywords, locCode, langCode, resultLimit, effMode, false, effGroupKeywords, locationName,
	)
	if cached, hit := s.readResearchCache(KeywordsLocalCacheNamespace, localCacheKey, KeywordsLocalCacheVersion); hit {
		if isEstimateOnly {
			return ResearchResult{}, s.checkBudget(callCtx, opKeywordsResearch, 0)
		}
		return ResearchResult{
			Rows:             cloneResearchRows(cached.Rows),
			Source:           cached.Source,
			UsedFallback:     cached.UsedFallback,
			Provider:         provider,
			Localized:        true,
			LocationName:     locationName,
			CacheHit:         true,
			EstimatedCostUSD: 0,
		}, nil
	}

	// Step 3: Check national cache (clickstream forced false) to compute accurate upfront estimate.
	natCacheKey := buildResearchCacheKey(
		projectID, uniqueKeywords, locCode, langCode, resultLimit, effMode, false, effGroupKeywords, "",
	)
	cachedNat, natHit := s.readResearchCache(KeywordsResearchCacheNamespace, natCacheKey, KeywordsResearchCacheVersion)

	var totalEst float64
	if natHit {
		natKWs := make([]string, len(cachedNat.Rows))
		for i, r := range cachedNat.Rows {
			natKWs[i] = r.Keyword
		}
		adsBatches := len(sliceBatches(filterAdsKeywords(natKWs), KeywordMetricsBatchSize))
		if adsBatches > 0 {
			adsEst, err := external.EstimateCostUSD(external.OperationKeywordsAdsSearchVolume, external.EstimateInput{
				TaskCount: adsBatches,
			})
			if err != nil {
				return ResearchResult{}, err
			}
			totalEst = roundUSD(adsEst)
		}
	} else {
		natEst, err := estimateNationalResearchUSD(provider, seedKeyword, effMode, resultLimit, false)
		if err != nil {
			return ResearchResult{}, err
		}
		adsBatches := (resultLimit + KeywordMetricsBatchSize - 1) / KeywordMetricsBatchSize
		adsEst, err := external.EstimateCostUSD(external.OperationKeywordsAdsSearchVolume, external.EstimateInput{
			TaskCount: adsBatches,
		})
		if err != nil {
			return ResearchResult{}, err
		}
		totalEst = roundUSD(natEst + adsEst)
	}

	if isEstimateOnly || totalEst > 0 {
		if err := s.checkBudget(callCtx, opKeywordsResearch, totalEst); err != nil {
			return ResearchResult{}, err
		}
	}

	// Step 4: Resolve national rows (cache or upstream) and persist national rows into keyword_metrics.
	var (
		natRows      []KeywordResearchRow
		source       string
		usedFallback bool
	)
	if natHit {
		natRows = cloneResearchRows(cachedNat.Rows)
		source = cachedNat.Source
		usedFallback = cachedNat.UsedFallback
	} else {
		var err error
		natRows, source, usedFallback, err = s.executeNationalResearchUpstream(
			callCtx, seedKeyword, locCode, langCode, resultLimit, effMode, false, effGroupKeywords, provider,
		)
		if err != nil {
			return ResearchResult{}, err
		}
		s.writeResearchCache(KeywordsResearchCacheNamespace, natCacheKey, KeywordsResearchCacheVersion, cachedResearchPayload{
			Rows:         natRows,
			Source:       source,
			UsedFallback: usedFallback,
			Provider:     provider,
			Localized:    false,
		})
	}

	// Persist NATIONAL rows into keyword_metrics (even if national came from cache).
	if _, err := s.persistNationalMetrics(ctx, projectID, locCode, langCode, natRows); err != nil {
		return ResearchResult{}, err
	}

	// Step 5: Fetch local Google Ads search_volume in 700-keyword batches with location_name (omitting location_code).
	natKWs := make([]string, len(natRows))
	for i, r := range natRows {
		natKWs[i] = r.Keyword
	}
	localMap, err := s.fetchAdsSearchVolumeForKeywords(callCtx, natKWs, locCode, locationName, langCode, true, "local-ads")
	if err != nil {
		return ResearchResult{}, err
	}

	// Step 6: Build localized rows with STRICT NO-FALLBACK (never substitute national volume/CPC/competition/trend).
	localizedRows := make([]KeywordResearchRow, len(natRows))
	for i, nat := range natRows {
		row := KeywordResearchRow{
			Keyword:           nat.Keyword,
			SearchVolume:      nil,
			CPC:               nil,
			Competition:       nil,
			KeywordDifficulty: cloneIntPtr(nat.KeywordDifficulty),
			Intent:            nat.Intent,
			Trend:             []MonthlySearchPoint{},
		}
		normKW := NormalizeKeyword(nat.Keyword)
		if IsAdsKeyword(normKW) {
			if local, ok := localMap[normKW]; ok {
				row.SearchVolume = cloneIntPtr(local.SearchVolume)
				row.CPC = cloneFloat64Ptr(local.CPC)
				row.Competition = cloneFloat64Ptr(local.Competition)
				row.Trend = cloneMonthlyPoints(local.Trend)
			}
		}
		localizedRows[i] = row
	}

	// Step 7: Cache strictly in keywords-local (24h). NEVER write local rows to keyword_metrics.
	s.writeResearchCache(KeywordsLocalCacheNamespace, localCacheKey, KeywordsLocalCacheVersion, cachedResearchPayload{
		Rows:         localizedRows,
		Source:       source,
		UsedFallback: usedFallback,
		Provider:     provider,
		Localized:    true,
		LocationName: locationName,
	})

	return ResearchResult{
		Rows:             localizedRows,
		Source:           source,
		UsedFallback:     usedFallback,
		Provider:         provider,
		Localized:        true,
		LocationName:     locationName,
		CacheHit:         false,
		EstimatedCostUSD: totalEst,
	}, nil
}

func (s *Service) executeNationalResearchUpstream(
	callCtx context.Context,
	seedKeyword string,
	locCode int,
	langCode string,
	resultLimit int,
	effMode ResearchMode,
	effClickstream bool,
	effGroupKeywords bool,
	provider Provider,
) (rows []KeywordResearchRow, source string, usedFallback bool, err error) {
	if s.dataForSEO == nil {
		return nil, "", false, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	if provider == ProviderGoogleAds {
		adsRows, err := s.fetchAdsKeywordsForKeywords(callCtx, seedKeyword, locCode, langCode, resultLimit)
		if err != nil {
			return nil, "", false, err
		}
		return adsRows, "google_ads", false, nil
	}

	if HasKeywordWildcard(seedKeyword) {
		anchor, filters, err := BuildWildcardFilters(seedKeyword)
		if err != nil {
			return nil, "", false, err
		}
		suggRows, err := s.fetchLabsSuggestions(
			callCtx, anchor, locCode, langCode, resultLimit, false, effClickstream, effGroupKeywords, filters,
		)
		if err != nil {
			return nil, "", false, err
		}
		return suggRows, "suggestions", false, nil
	}

	switch effMode {
	case ModeAuto:
		half := (resultLimit + 1) / 2
		var (
			wg       sync.WaitGroup
			suggRows []KeywordResearchRow
			suggErr  error
			ideaRows []KeywordResearchRow
			ideaErr  error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			suggCtx := scopedSubCallContext(callCtx, true, "suggestions", 0)
			suggRows, suggErr = s.fetchLabsSuggestions(
				suggCtx, seedKeyword, locCode, langCode, half, true, effClickstream, effGroupKeywords, nil,
			)
		}()
		go func() {
			defer wg.Done()
			ideasCtx := scopedSubCallContext(callCtx, true, "ideas", 0)
			ideaRows, ideaErr = s.fetchLabsIdeas(
				ideasCtx, seedKeyword, locCode, langCode, half, effClickstream, effGroupKeywords,
			)
		}()
		// Always wait for BOTH parallel goroutines to finish so spend_ledger settlements never race or leak.
		wg.Wait()
		if suggErr != nil && ideaErr != nil {
			return nil, "", false, errors.Join(suggErr, ideaErr)
		}
		if suggErr != nil {
			return nil, "", false, suggErr
		}
		if ideaErr != nil {
			return nil, "", false, ideaErr
		}

		blended := InterleaveRows(suggRows, ideaRows, resultLimit)
		nonSeed := 0
		for _, r := range blended {
			if NormalizeKeyword(r.Keyword) != seedKeyword {
				nonSeed++
			}
		}
		if nonSeed < MinNonSeedForAuto {
			relCtx := scopedSubCallContext(callCtx, true, "related", 0)
			relRows, relErr := s.fetchLabsRelated(
				relCtx, seedKeyword, locCode, langCode, resultLimit, effClickstream, effGroupKeywords,
			)
			if relErr != nil {
				return nil, "", false, relErr
			}
			return InterleaveRows(blended, relRows, resultLimit), "blended", true, nil
		}
		return blended, "blended", false, nil

	case ModeSuggestions:
		suggRows, err := s.fetchLabsSuggestions(
			callCtx, seedKeyword, locCode, langCode, resultLimit, true, effClickstream, effGroupKeywords, nil,
		)
		if err != nil {
			return nil, "", false, err
		}
		return suggRows, "suggestions", false, nil

	case ModeIdeas:
		ideaRows, err := s.fetchLabsIdeas(
			callCtx, seedKeyword, locCode, langCode, resultLimit, effClickstream, effGroupKeywords,
		)
		if err != nil {
			return nil, "", false, err
		}
		return ideaRows, "ideas", false, nil

	case ModeRelated:
		relRows, err := s.fetchLabsRelated(
			callCtx, seedKeyword, locCode, langCode, resultLimit, effClickstream, effGroupKeywords,
		)
		if err != nil {
			return nil, "", false, err
		}
		return relRows, "related", false, nil

	default:
		return nil, "", false, fmt.Errorf("%w: unsupported research mode %q", domain.ErrValidation, effMode)
	}
}

func (s *Service) fetchLabsSuggestions(
	ctx context.Context,
	keyword string,
	locationCode int,
	languageCode string,
	limit int,
	includeSeed bool,
	includeClickstream bool,
	groupKeywords bool,
	filters []any,
) ([]KeywordResearchRow, error) {
	reqBody := []labsSuggestionsTaskReq{{
		Keyword:                keyword,
		LocationCode:           locationCode,
		LanguageCode:           languageCode,
		Limit:                  limit,
		IncludeSeedKeyword:     includeSeed,
		ExactMatch:             false,
		IncludeSerpInfo:        false,
		IncludeClickstreamData: includeClickstream,
		IgnoreSynonyms:         !groupKeywords,
		Filters:                filters,
	}}

	rows := make([]KeywordResearchRow, 0)
	seen := make(map[string]struct{})
	appendRow := func(r KeywordResearchRow) {
		if len(rows) >= limit {
			return
		}
		if _, dup := seen[r.Keyword]; dup {
			return
		}
		seen[r.Keyword] = struct{}{}
		rows = append(rows, r)
	}

	_, err := s.dataForSEO.DoPaid(ctx, external.PaidCallRequest{
		Product:   external.ProductLabs,
		Operation: external.OperationLabsKeywordSuggestions,
		Method:    http.MethodPost,
		Path:      labsKeywordSuggestionsPath,
		Body:      reqBody,
		EstimateInput: external.EstimateInput{
			Rows:        limit,
			Clickstream: includeClickstream,
		},
		Retryable: true,
	}, func(task external.DataForSEOTask) error {
		for _, rawRes := range task.Result {
			trimmed := bytes.TrimSpace(rawRes)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var res rawLabsSuggestionsResult
			if err := json.Unmarshal(trimmed, &res); err != nil {
				return fmt.Errorf("decode labs keyword_suggestions result: %w", err)
			}
			if includeSeed && res.SeedKeywordData != nil {
				if row, ok := decodeLabsRow(*res.SeedKeywordData, res.SeedKeyword, includeClickstream); ok {
					appendRow(row)
				}
			}
			for _, item := range res.Items {
				if row, ok := decodeLabsRow(item, "", includeClickstream); ok {
					appendRow(row)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *Service) fetchLabsIdeas(
	ctx context.Context,
	seedKeyword string,
	locationCode int,
	languageCode string,
	limit int,
	includeClickstream bool,
	groupKeywords bool,
) ([]KeywordResearchRow, error) {
	reqBody := []labsIdeasTaskReq{{
		Keywords:               []string{seedKeyword},
		LocationCode:           locationCode,
		LanguageCode:           languageCode,
		Limit:                  limit,
		CloselyVariants:        false,
		IncludeSerpInfo:        false,
		IncludeClickstreamData: includeClickstream,
		IgnoreSynonyms:         !groupKeywords,
	}}

	rows := make([]KeywordResearchRow, 0)
	seen := make(map[string]struct{})
	_, err := s.dataForSEO.DoPaid(ctx, external.PaidCallRequest{
		Product:   external.ProductLabs,
		Operation: external.OperationLabsKeywordIdeas,
		Method:    http.MethodPost,
		Path:      labsKeywordIdeasPath,
		Body:      reqBody,
		EstimateInput: external.EstimateInput{
			Rows:        limit,
			Clickstream: includeClickstream,
		},
		Retryable: true,
	}, func(task external.DataForSEOTask) error {
		for _, rawRes := range task.Result {
			trimmed := bytes.TrimSpace(rawRes)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var res rawLabsIdeasResult
			if err := json.Unmarshal(trimmed, &res); err != nil {
				return fmt.Errorf("decode labs keyword_ideas result: %w", err)
			}
			for _, item := range res.Items {
				if len(rows) >= limit {
					break
				}
				if row, ok := decodeLabsRow(item, "", includeClickstream); ok {
					if _, dup := seen[row.Keyword]; dup {
						continue
					}
					seen[row.Keyword] = struct{}{}
					rows = append(rows, row)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *Service) fetchLabsRelated(
	ctx context.Context,
	seedKeyword string,
	locationCode int,
	languageCode string,
	limit int,
	includeClickstream bool,
	groupKeywords bool,
) ([]KeywordResearchRow, error) {
	reqBody := []labsRelatedTaskReq{{
		Keyword:                seedKeyword,
		LocationCode:           locationCode,
		LanguageCode:           languageCode,
		Depth:                  relatedKeywordsDepth,
		Limit:                  limit,
		IncludeSerpInfo:        false,
		IncludeClickstreamData: includeClickstream,
		IgnoreSynonyms:         !groupKeywords,
	}}

	rows := make([]KeywordResearchRow, 0)
	seen := make(map[string]struct{})
	_, err := s.dataForSEO.DoPaid(ctx, external.PaidCallRequest{
		Product:   external.ProductLabs,
		Operation: external.OperationLabsRelatedKeywords,
		Method:    http.MethodPost,
		Path:      labsRelatedKeywordsPath,
		Body:      reqBody,
		EstimateInput: external.EstimateInput{
			Rows:        limit,
			Clickstream: includeClickstream,
		},
		Retryable: true,
	}, func(task external.DataForSEOTask) error {
		for _, rawRes := range task.Result {
			trimmed := bytes.TrimSpace(rawRes)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var res rawLabsRelatedResult
			if err := json.Unmarshal(trimmed, &res); err != nil {
				return fmt.Errorf("decode labs related_keywords result: %w", err)
			}
			for _, wrapper := range res.Items {
				if len(rows) >= limit {
					break
				}
				if wrapper.KeywordData == nil {
					continue
				}
				if row, ok := decodeLabsRow(*wrapper.KeywordData, "", includeClickstream); ok {
					if _, dup := seen[row.Keyword]; dup {
						continue
					}
					seen[row.Keyword] = struct{}{}
					rows = append(rows, row)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *Service) fetchAdsKeywordsForKeywords(
	ctx context.Context,
	seedKeyword string,
	locationCode int,
	languageCode string,
	limit int,
) ([]KeywordResearchRow, error) {
	reqBody := []adsKeywordsForKeywordsTaskReq{{
		Keywords:     []string{seedKeyword},
		LocationCode: locationCode,
		LanguageCode: AdsLanguageCode(languageCode),
		SortBy:       "search_volume",
	}}

	rows := make([]KeywordResearchRow, 0)
	seen := make(map[string]struct{})
	_, err := s.dataForSEO.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductKeywords,
		Operation:     external.OperationKeywordsAdsIdeas,
		Method:        http.MethodPost,
		Path:          googleAdsKeywordsForKeywordsPath,
		Body:          reqBody,
		EstimateInput: external.EstimateInput{TaskCount: 1},
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		for _, rawRow := range task.Result {
			if len(rows) >= limit {
				break
			}
			trimmed := bytes.TrimSpace(rawRow)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var row rawAdsKeywordRow
			if err := json.Unmarshal(trimmed, &row); err != nil {
				return fmt.Errorf("decode google_ads keywords_for_keywords row: %w", err)
			}
			kw := NormalizeKeyword(domain.SanitizeNUL(row.Keyword))
			if kw == "" {
				continue
			}
			if _, dup := seen[kw]; dup {
				continue
			}
			seen[kw] = struct{}{}
			metric := decodeAdsMetricFromRawRow(row)
			rows = append(rows, KeywordResearchRow{
				Keyword:           kw,
				SearchVolume:      metric.SearchVolume,
				CPC:               metric.CPC,
				Competition:       metric.Competition,
				KeywordDifficulty: nil,
				Intent:            "unknown",
				Trend:             metric.Trend,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *Service) fetchLabsOverviewBatches(
	ctx context.Context,
	chunks [][]string,
	locationCode int,
	languageCode string,
	includeClickstream bool,
	scopeIdemKey bool,
) (map[string]KeywordResearchRow, error) {
	if len(chunks) == 0 {
		return map[string]KeywordResearchRow{}, nil
	}
	if s == nil || s.dataForSEO == nil {
		return nil, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	out := make(map[string]KeywordResearchRow)
	needScoped := scopeIdemKey || len(chunks) > 1
	for idx, chunk := range chunks {
		callCtx := scopedSubCallContext(ctx, needScoped, "labs-overview", idx)
		reqBody := []labsOverviewTaskReq{{
			Keywords:               chunk,
			LocationCode:           locationCode,
			LanguageCode:           languageCode,
			IncludeSerpInfo:        false,
			IncludeClickstreamData: includeClickstream,
		}}
		_, err := s.dataForSEO.DoPaid(callCtx, external.PaidCallRequest{
			Product:   external.ProductLabs,
			Operation: external.OperationLabsKeywordOverview,
			Method:    http.MethodPost,
			Path:      labsKeywordOverviewPath,
			Body:      reqBody,
			EstimateInput: external.EstimateInput{
				Keywords:    chunk,
				Clickstream: includeClickstream,
			},
			Retryable: true,
		}, func(task external.DataForSEOTask) error {
			for _, rawRes := range task.Result {
				trimmed := bytes.TrimSpace(rawRes)
				if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
					continue
				}
				var res rawLabsOverviewResult
				if err := json.Unmarshal(trimmed, &res); err != nil {
					return fmt.Errorf("decode labs keyword_overview result: %w", err)
				}
				for _, item := range res.Items {
					if row, ok := decodeLabsRow(item, "", includeClickstream); ok {
						out[row.Keyword] = row
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func nullMetricRow(kw string) KeywordResearchRow {
	return KeywordResearchRow{
		Keyword:           kw,
		SearchVolume:      nil,
		CPC:               nil,
		Competition:       nil,
		KeywordDifficulty: nil,
		Intent:            "unknown",
		Trend:             []MonthlySearchPoint{},
	}
}

func comparePtrDescNilLast[T cmp.Ordered](a, b *T) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return cmp.Compare(*b, *a)
	}
}

func sortKeywordMetricRows(rows []KeywordResearchRow, sortBy string) {
	if sortBy == "" || len(rows) <= 1 {
		return
	}
	sort.SliceStable(rows, func(i, j int) bool {
		var c int
		switch sortBy {
		case "search_volume":
			c = comparePtrDescNilLast(rows[i].SearchVolume, rows[j].SearchVolume)
		case "keyword_difficulty":
			c = comparePtrDescNilLast(rows[i].KeywordDifficulty, rows[j].KeywordDifficulty)
		case "cpc":
			c = comparePtrDescNilLast(rows[i].CPC, rows[j].CPC)
		case "competition":
			c = comparePtrDescNilLast(rows[i].Competition, rows[j].Competition)
		}
		if c != 0 {
			return c < 0
		}
		return rows[i].Keyword < rows[j].Keyword
	})
}

func estimateMetricsLookupUSD(
	provider Provider,
	uniqueKeywords []string,
	locationName string,
	includeClickstream bool,
) (float64, error) {
	switch {
	case provider == ProviderLabs && locationName == "":
		chunks := sliceBatches(uniqueKeywords, KeywordMetricsBatchSize)
		var total float64
		for _, chunk := range chunks {
			est, err := external.EstimateCostUSD(external.OperationLabsKeywordOverview, external.EstimateInput{
				Keywords:    chunk,
				Clickstream: includeClickstream,
			})
			if err != nil {
				return 0, err
			}
			total += est
		}
		return roundUSD(total), nil

	case provider == ProviderLabs && locationName != "":
		labsChunks := sliceBatches(uniqueKeywords, KeywordMetricsBatchSize)
		adsChunks := sliceBatches(filterAdsKeywords(uniqueKeywords), KeywordMetricsBatchSize)
		var total float64
		for _, chunk := range labsChunks {
			est, err := external.EstimateCostUSD(external.OperationLabsKeywordOverview, external.EstimateInput{
				Keywords:    chunk,
				Clickstream: false,
			})
			if err != nil {
				return 0, err
			}
			total += est
		}
		if len(adsChunks) > 0 {
			adsEst, err := external.EstimateCostUSD(external.OperationKeywordsAdsSearchVolume, external.EstimateInput{
				TaskCount: len(adsChunks),
			})
			if err != nil {
				return 0, err
			}
			total += adsEst
		}
		return roundUSD(total), nil

	default:
		adsChunks := sliceBatches(filterAdsKeywords(uniqueKeywords), KeywordMetricsBatchSize)
		if len(adsChunks) == 0 {
			return 0, nil
		}
		return external.EstimateCostUSD(external.OperationKeywordsAdsSearchVolume, external.EstimateInput{
			TaskCount: len(adsChunks),
		})
	}
}

func convertEnrichedKeywordToRow(ek domain.EnrichedKeyword, kw string, localized bool, provider Provider) KeywordResearchRow {
	row := nullMetricRow(kw)
	row.CPC = nonNegFloat64Ptr(ek.CPC)
	row.Competition = clampedUnitFloat64Ptr(ek.Competition)
	if ek.Intent != "" {
		intent := ek.Intent
		row.Intent = NormalizeIntent(&intent)
	}
	if ek.Difficulty > 0 {
		d := ek.Difficulty
		row.KeywordDifficulty = clampedKDPtr(&d)
	}
	if len(ek.MonthlySearches) > 0 {
		pts := make([]MonthlySearchPoint, 0, len(ek.MonthlySearches))
		for _, m := range ek.MonthlySearches {
			vol := 0
			if m.SearchVolume > 0 {
				vol = int(m.SearchVolume)
			}
			pts = append(pts, MonthlySearchPoint{
				Year:         m.Year,
				Month:        m.Month,
				SearchVolume: vol,
			})
		}
		row.Trend = pts
	}
	hasMetricSignal := ek.SearchVolume > 0 || row.CPC != nil || row.Competition != nil || len(row.Trend) > 0
	if hasMetricSignal && ek.SearchVolume >= 0 {
		vol := int(ek.SearchVolume)
		row.SearchVolume = &vol
	} else if !localized && provider == ProviderLabs && ek.SearchVolume == 0 && (row.KeywordDifficulty != nil || row.Intent != "unknown") {
		vol := 0
		row.SearchVolume = &vol
	}
	return row
}

// GetKeywordMetrics fetches national or localized metrics for 1..N keywords (batching at 700),
// routing through registry.SearchDataEnricher() when data.serp_enrichment is in remote_api mode
// and running direct DataForSEO Labs / Google Ads batches in default local mode.
func (s *Service) GetKeywordMetrics(ctx context.Context, in GetKeywordMetricsInput) (GetKeywordMetricsResult, error) {
	if s == nil || s.projects == nil {
		return GetKeywordMetricsResult{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.ProjectID == uuid.Nil {
		return GetKeywordMetricsResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	project, err := s.projects.Get(ctx, in.ProjectID, false)
	if err != nil {
		return GetKeywordMetricsResult{}, err
	}

	uniqueKeywords, err := normalizeInputKeywords(in.Keywords)
	if err != nil {
		return GetKeywordMetricsResult{}, err
	}

	sortBy, err := validateMetricsSortBy(in.SortBy)
	if err != nil {
		return GetKeywordMetricsResult{}, err
	}

	includeMonthlyTrends := true
	if in.IncludeMonthlyTrends != nil {
		includeMonthlyTrends = *in.IncludeMonthlyTrends
	}

	locationName := strings.TrimSpace(domain.SanitizeNUL(in.LocationName))
	locCode, langCode := ResolveMarket(in.LocationCode, in.LanguageCode, project)
	if locCode <= 0 {
		return GetKeywordMetricsResult{}, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
	}
	locCode = ResolveKeywordDataCountryCode(locCode, locationName)
	resolvedLang := ResolveKeywordDataLanguage(locCode, langCode)
	provider := GetKeywordDataProvider(locCode)

	effClickstream := in.IncludeClickstream
	if locationName != "" || provider == ProviderGoogleAds {
		effClickstream = false
	}

	// Validate sub-country location before any paid or remote call.
	if locationName != "" {
		if s.locations == nil {
			return GetKeywordMetricsResult{}, fmt.Errorf("%w: location catalog is not configured", domain.ErrExternalNotConfigured)
		}
		if _, err := s.locations.AssertLocalResearchLocation(ctx, locCode, locationName); err != nil {
			return GetKeywordMetricsResult{}, err
		}
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, in.EstimateOnly, in.MaxCostUSD)

	// Decision D8: Hot-swap through registry.SearchDataEnricher() when data.serp_enrichment == remote_api.
	if remoteEnricher := s.remoteSERPEnricher(); remoteEnricher != nil {
		estUSD, err := estimateMetricsLookupUSD(provider, uniqueKeywords, locationName, effClickstream)
		if err != nil {
			return GetKeywordMetricsResult{}, err
		}
		if isEstimateOnly {
			return GetKeywordMetricsResult{}, s.checkBudget(callCtx, opKeywordsMetrics, estUSD)
		}

		var projDomain string
		if project.Domain != nil {
			projDomain = *project.Domain
		}
		callOpts := external.CallOptionsFromContext(callCtx)
		var (
			hasMaxCost     bool
			remainingMicro int64
		)
		if callOpts.MaxCostUSD != nil {
			remainingMicro, err = external.USDToMicro(*callOpts.MaxCostUSD)
			if err != nil {
				return GetKeywordMetricsResult{}, fmt.Errorf("%w: invalid max_cost_usd", err)
			}
			hasMaxCost = true
		}

		chunks := sliceBatches(uniqueKeywords, KeywordMetricsBatchSize)
		byKW := make(map[string]domain.EnrichedKeyword, len(uniqueKeywords))
		degraded := false
		for idx, chunk := range chunks {
			chunkEst, estErr := estimateMetricsLookupUSD(provider, chunk, locationName, effClickstream)
			if estErr != nil {
				return GetKeywordMetricsResult{}, estErr
			}
			chunkMicro, microErr := external.USDToMicro(chunkEst)
			if microErr != nil {
				return GetKeywordMetricsResult{}, microErr
			}

			chunkCtx := scopedSubCallContext(callCtx, len(chunks) > 1, "serp-enrich", idx)
			if hasMaxCost {
				if degraded && chunkMicro > remainingMicro {
					return GetKeywordMetricsResult{}, s.rejectBudgetCap(chunkCtx, opKeywordsMetrics, chunkEst, external.MicroToUSD(remainingMicro))
				}
				chunkCtx = external.WithMaxCostUSD(chunkCtx, external.MicroToUSD(remainingMicro))
			}

			resp, enrichErr := remoteEnricher.Enrich(chunkCtx, domain.SearchDataEnrichRequest{
				ProjectContext: domain.ProjectContextMeta{
					Domain: projDomain,
					Locale: resolvedLang,
				},
				Payload: domain.SearchDataEnrichPayload{
					Keywords:           chunk,
					Country:            strings.ToUpper(GetISOCountryCode(locCode)),
					Language:           resolvedLang,
					LocationCode:       locCode,
					LocationName:       locationName,
					IncludeClickstream: effClickstream,
				},
			})
			if enrichErr != nil {
				return GetKeywordMetricsResult{}, enrichErr
			}
			if resp.Status == domain.StatusNotConfigured {
				return GetKeywordMetricsResult{}, fmt.Errorf("%w: %s is not configured", domain.ErrNotConfigured, domain.CapDataSERPEnrichment)
			}
			if resp.Status != domain.StatusOK {
				return GetKeywordMetricsResult{}, fmt.Errorf("%w: unexpected %s status %q", domain.ErrInvalidResponse, domain.CapDataSERPEnrichment, resp.Status)
			}
			if resp.Meta.Degraded {
				degraded = true
				if hasMaxCost {
					remainingMicro = max(int64(0), remainingMicro-chunkMicro)
				}
			}
			for _, ek := range resp.Result.Keywords {
				norm := NormalizeKeyword(domain.SanitizeNUL(ek.Keyword))
				if norm != "" {
					byKW[norm] = ek
				}
			}
		}

		rows := make([]KeywordResearchRow, 0, len(uniqueKeywords))
		for _, kw := range uniqueKeywords {
			if ek, ok := byKW[kw]; ok {
				rows = append(rows, convertEnrichedKeywordToRow(ek, kw, locationName != "", provider))
			} else {
				rows = append(rows, nullMetricRow(kw))
			}
		}
		return finalizeKeywordMetricsResult(rows, includeMonthlyTrends, sortBy, degraded, estUSD), nil
	}

	// Default local mode: direct Labs / Google Ads batches preserving nullable *int semantics.
	totalEst, err := estimateMetricsLookupUSD(provider, uniqueKeywords, locationName, effClickstream)
	if err != nil {
		return GetKeywordMetricsResult{}, err
	}

	budgetOp := opKeywordsMetrics
	switch {
	case provider == ProviderLabs && locationName == "":
		budgetOp = string(external.OperationLabsKeywordOverview)
	case provider == ProviderGoogleAds:
		budgetOp = string(external.OperationKeywordsAdsSearchVolume)
	}
	if isEstimateOnly || totalEst > 0 {
		if err := s.checkBudget(callCtx, budgetOp, totalEst); err != nil {
			return GetKeywordMetricsResult{}, err
		}
	}

	var rows []KeywordResearchRow
	switch {
	case provider == ProviderLabs && locationName == "":
		labsChunks := sliceBatches(uniqueKeywords, KeywordMetricsBatchSize)
		labsMap, err := s.fetchLabsOverviewBatches(callCtx, labsChunks, locCode, resolvedLang, effClickstream, len(labsChunks) > 1)
		if err != nil {
			return GetKeywordMetricsResult{}, err
		}
		rows = make([]KeywordResearchRow, 0, len(uniqueKeywords))
		for _, kw := range uniqueKeywords {
			if row, ok := labsMap[kw]; ok {
				rows = append(rows, row)
			} else {
				rows = append(rows, nullMetricRow(kw))
			}
		}

	case provider == ProviderLabs && locationName != "":
		labsChunks := sliceBatches(uniqueKeywords, KeywordMetricsBatchSize)
		multiCall := len(labsChunks) > 0
		var (
			wg      sync.WaitGroup
			labsMap map[string]KeywordResearchRow
			labsErr error
			adsMap  map[string]LocalAdsMetric
			adsErr  error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			labsMap, labsErr = s.fetchLabsOverviewBatches(callCtx, labsChunks, locCode, resolvedLang, false, multiCall)
		}()
		go func() {
			defer wg.Done()
			adsMap, adsErr = s.fetchAdsSearchVolumeForKeywords(callCtx, uniqueKeywords, 0, locationName, resolvedLang, multiCall, "local-ads")
		}()
		wg.Wait()
		if labsErr != nil && adsErr != nil {
			return GetKeywordMetricsResult{}, errors.Join(labsErr, adsErr)
		}
		if labsErr != nil {
			return GetKeywordMetricsResult{}, labsErr
		}
		if adsErr != nil {
			return GetKeywordMetricsResult{}, adsErr
		}

		rows = make([]KeywordResearchRow, 0, len(uniqueKeywords))
		for _, kw := range uniqueKeywords {
			row := nullMetricRow(kw)
			if lr, ok := labsMap[kw]; ok {
				row.KeywordDifficulty = cloneIntPtr(lr.KeywordDifficulty)
				row.Intent = lr.Intent
			}
			if IsAdsKeyword(kw) {
				if am, ok := adsMap[kw]; ok {
					row.SearchVolume = cloneIntPtr(am.SearchVolume)
					row.CPC = cloneFloat64Ptr(am.CPC)
					row.Competition = cloneFloat64Ptr(am.Competition)
					row.Trend = cloneMonthlyPoints(am.Trend)
				}
			}
			rows = append(rows, row)
		}

	default:
		adsMap, err := s.fetchAdsSearchVolumeForKeywords(callCtx, uniqueKeywords, locCode, locationName, resolvedLang, false, "ads")
		if err != nil {
			return GetKeywordMetricsResult{}, err
		}
		rows = make([]KeywordResearchRow, 0, len(uniqueKeywords))
		for _, kw := range uniqueKeywords {
			row := nullMetricRow(kw)
			if IsAdsKeyword(kw) {
				if am, ok := adsMap[kw]; ok {
					row.SearchVolume = cloneIntPtr(am.SearchVolume)
					row.CPC = cloneFloat64Ptr(am.CPC)
					row.Competition = cloneFloat64Ptr(am.Competition)
					row.Trend = cloneMonthlyPoints(am.Trend)
				}
			}
			rows = append(rows, row)
		}
	}

	return finalizeKeywordMetricsResult(rows, includeMonthlyTrends, sortBy, false, totalEst), nil
}

func finalizeKeywordMetricsResult(
	rows []KeywordResearchRow,
	includeMonthlyTrends bool,
	sortBy string,
	degraded bool,
	estUSD float64,
) GetKeywordMetricsResult {
	missingCount := 0
	for i := range rows {
		if !includeMonthlyTrends || rows[i].Trend == nil {
			rows[i].Trend = []MonthlySearchPoint{}
		}
		if rows[i].SearchVolume == nil {
			missingCount++
		}
	}
	sortKeywordMetricRows(rows, sortBy)
	return GetKeywordMetricsResult{
		Rows:               rows,
		MissingVolumeCount: missingCount,
		Degraded:           degraded,
		EstimatedCostUSD:   estUSD,
	}
}

type marketGroupKey struct {
	locationCode int
	languageCode string
}

type marketKeywordEntry struct {
	keyword      string
	locationCode int
	languageCode string
}

func groupMarketKeywords(entries []marketKeywordEntry) ([]marketGroupKey, map[marketGroupKey][]string) {
	groupMap := make(map[marketGroupKey][]string)
	groupSeen := make(map[marketGroupKey]map[string]struct{})
	for _, entry := range entries {
		kw := NormalizeKeyword(domain.SanitizeNUL(entry.keyword))
		if kw == "" {
			continue
		}
		key := marketGroupKey{
			locationCode: entry.locationCode,
			languageCode: strings.TrimSpace(entry.languageCode),
		}
		seen, ok := groupSeen[key]
		if !ok {
			seen = make(map[string]struct{})
			groupSeen[key] = seen
		}
		if _, dup := seen[kw]; dup {
			continue
		}
		seen[kw] = struct{}{}
		groupMap[key] = append(groupMap[key], kw)
	}

	groupKeys := make([]marketGroupKey, 0, len(groupMap))
	for k := range groupMap {
		groupKeys = append(groupKeys, k)
	}
	slices.SortFunc(groupKeys, func(a, b marketGroupKey) int {
		if c := cmp.Compare(a.locationCode, b.locationCode); c != 0 {
			return c
		}
		return cmp.Compare(a.languageCode, b.languageCode)
	})
	return groupKeys, groupMap
}

func estimateMarketGroupsUSD(groupKeys []marketGroupKey, groupMap map[marketGroupKey][]string) (float64, error) {
	var total float64
	for _, key := range groupKeys {
		countryCode := ResolveKeywordDataCountryCode(key.locationCode, "")
		prov := GetKeywordDataProvider(countryCode)
		groupEst, err := estimateMetricsLookupUSD(prov, groupMap[key], "", false)
		if err != nil {
			return 0, err
		}
		total += groupEst
	}
	return roundUSD(total), nil
}

// RefreshSavedKeywordMetrics groups a project's saved keywords by (location_code, language_code),
// fetches national metrics in 700-keyword batches (honoring data.serp_enrichment remote_api hot-swap),
// and upserts national keyword_metrics in 100-row chunks.
func (s *Service) RefreshSavedKeywordMetrics(ctx context.Context, in RefreshSavedMetricsInput) (RefreshSavedMetricsResult, error) {
	if s == nil || s.projects == nil || s.repo == nil {
		return RefreshSavedMetricsResult{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.ProjectID == uuid.Nil {
		return RefreshSavedMetricsResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	project, err := s.projects.Get(ctx, in.ProjectID, false)
	if err != nil {
		return RefreshSavedMetricsResult{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, in.EstimateOnly, in.MaxCostUSD)

	savedRows, err := s.repo.ListSavedKeywordsForRefresh(ctx, project.ID, in.SavedKeywordIDs)
	if err != nil {
		return RefreshSavedMetricsResult{}, err
	}
	if len(savedRows) == 0 {
		if isEstimateOnly {
			return RefreshSavedMetricsResult{}, s.checkBudget(callCtx, opKeywordsRefreshMetric, 0)
		}
		return RefreshSavedMetricsResult{Updated: 0, EstimatedCostUSD: 0}, nil
	}

	// Group keywords deterministically by (location_code, language_code).
	entries := make([]marketKeywordEntry, 0, len(savedRows))
	for _, row := range savedRows {
		entries = append(entries, marketKeywordEntry{
			keyword:      row.Keyword,
			locationCode: row.LocationCode,
			languageCode: row.LanguageCode,
		})
	}
	groupKeys, groupMap := groupMarketKeywords(entries)

	// Compute multi-group upper-bound estimate up front (Spec §5 Two-Layer Budget Guard Discipline).
	totalEst, err := estimateMarketGroupsUSD(groupKeys, groupMap)
	if err != nil {
		return RefreshSavedMetricsResult{}, err
	}

	isRemoteMode := s.remoteSERPEnricher() != nil
	if isEstimateOnly || (!isRemoteMode && totalEst > 0) {
		if err := s.checkBudget(callCtx, opKeywordsRefreshMetric, totalEst); err != nil {
			return RefreshSavedMetricsResult{}, err
		}
	}

	callOpts := external.CallOptionsFromContext(callCtx)
	var (
		hasMaxCost     bool
		remainingMicro int64
	)
	if callOpts.MaxCostUSD != nil {
		remainingMicro, err = external.USDToMicro(*callOpts.MaxCostUSD)
		if err != nil {
			return RefreshSavedMetricsResult{}, fmt.Errorf("%w: invalid max_cost_usd", err)
		}
		hasMaxCost = true
	}

	now := s.now().UTC()
	allUpserts := make([]KeywordMetricUpsert, 0, len(savedRows))
	includeTrends := true
	anyDegraded := false

	for _, key := range groupKeys {
		kws := groupMap[key]
		locCode := key.locationCode
		langCode := key.languageCode
		prov := GetKeywordDataProvider(ResolveKeywordDataCountryCode(locCode, ""))
		var (
			batches  [][]string
			rejected []string
		)
		if prov == ProviderGoogleAds && !isRemoteMode {
			var valid []string
			valid, rejected = partitionAdsKeywords(kws)
			batches = sliceBatches(valid, KeywordMetricsBatchSize)
		} else {
			batches = sliceBatches(kws, KeywordMetricsBatchSize)
		}
		scopeBatch := len(groupKeys) > 1 || len(batches) > 1
		lane := fmt.Sprintf("refresh-%d-%s", locCode, langCode)
		for batchIdx, batch := range batches {
			batchCtx := scopedSubCallContext(ctx, scopeBatch, lane, batchIdx)

			var batchMicro int64
			var batchMaxCost *float64
			if hasMaxCost {
				batchEst, estErr := estimateMetricsLookupUSD(prov, batch, "", false)
				if estErr != nil {
					return RefreshSavedMetricsResult{}, estErr
				}
				batchMicro, err = external.USDToMicro(batchEst)
				if err != nil {
					return RefreshSavedMetricsResult{}, err
				}
				if isRemoteMode && anyDegraded && batchMicro > remainingMicro {
					return RefreshSavedMetricsResult{}, s.rejectBudgetCap(batchCtx, opKeywordsRefreshMetric, batchEst, external.MicroToUSD(remainingMicro))
				}
				remUSD := external.MicroToUSD(remainingMicro)
				batchMaxCost = &remUSD
			}

			metricsRes, err := s.GetKeywordMetrics(batchCtx, GetKeywordMetricsInput{
				ProjectID:            project.ID,
				Keywords:             batch,
				LocationCode:         &locCode,
				LanguageCode:         &langCode,
				IncludeClickstream:   false,
				IncludeMonthlyTrends: &includeTrends,
				MaxCostUSD:           batchMaxCost,
			})
			if err != nil {
				return RefreshSavedMetricsResult{}, err
			}
			if metricsRes.Degraded {
				anyDegraded = true
			}
			if hasMaxCost && (!isRemoteMode || metricsRes.Degraded) {
				remainingMicro = max(int64(0), remainingMicro-batchMicro)
			}
			allUpserts = appendNationalMetricUpserts(allUpserts, locCode, langCode, metricsRes.Rows, now)
		}
		if len(rejected) > 0 {
			rejectedRows := make([]KeywordResearchRow, 0, len(rejected))
			for _, kw := range rejected {
				rejectedRows = append(rejectedRows, nullMetricRow(kw))
			}
			allUpserts = appendNationalMetricUpserts(allUpserts, locCode, langCode, rejectedRows, now)
		}
	}

	totalUpdated, err := s.upsertMetricChunks(ctx, project.ID, allUpserts)
	if err != nil {
		return RefreshSavedMetricsResult{}, err
	}

	return RefreshSavedMetricsResult{
		Updated:          totalUpdated,
		EstimatedCostUSD: totalEst,
	}, nil
}
