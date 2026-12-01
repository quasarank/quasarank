package external

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	localSERPEnricherProviderVersion = "local-dataforseo-v1"
	labsKeywordOverviewPath          = "/v3/dataforseo_labs/google/keyword_overview/live"
	googleAdsSearchVolumePath        = "/v3/keywords_data/google_ads/search_volume/live"
	maxLabsKeywordsPerBatch          = 700
	maxGoogleAdsKeywordsPerBatch     = 700
	maxAdsKeywordRunes               = 80
	maxAdsKeywordWords               = 10
	adsDisallowedChars               = "!@%,*(){}<>|^~;=?`"
)

var _ domain.SearchDataEnricher = (*LocalSearchDataEnricher)(nil)

var (
	serpMarketsByCode    map[int]projects.MarketOption
	serpMarketsByCountry map[string]projects.MarketOption
	serpMarketsByLabel   map[string]projects.MarketOption
)

// adsLanguageCodes is the exact 46-code allowlist accepted by Google Ads search_volume.
var adsLanguageCodes = map[string]struct{}{
	"ar":    {},
	"bn":    {},
	"bg":    {},
	"ca":    {},
	"zh_CN": {},
	"zh_TW": {},
	"hr":    {},
	"cs":    {},
	"da":    {},
	"nl":    {},
	"en":    {},
	"et":    {},
	"fa":    {},
	"fi":    {},
	"fr":    {},
	"de":    {},
	"el":    {},
	"iw":    {},
	"hi":    {},
	"hu":    {},
	"is":    {},
	"id":    {},
	"it":    {},
	"ja":    {},
	"ko":    {},
	"lv":    {},
	"lt":    {},
	"ms":    {},
	"no":    {},
	"pl":    {},
	"pt":    {},
	"ro":    {},
	"ru":    {},
	"sr":    {},
	"sk":    {},
	"sl":    {},
	"es":    {},
	"sv":    {},
	"tl":    {},
	"ta":    {},
	"te":    {},
	"th":    {},
	"tr":    {},
	"uk":    {},
	"ur":    {},
	"vi":    {},
}

// adsLanguageAliases maps DataForSEO/BCP-47 language codes to Google Ads canonical codes.
var adsLanguageAliases = map[string]string{
	"nb":    "no",
	"he":    "iw",
	"zh-CN": "zh_CN",
	"zh-TW": "zh_TW",
}

// extendedPictographicTable covers Unicode Extended_Pictographic code points using hex rune
// literals only (Go RE2 does not support \p{Extended_Pictographic}).
var extendedPictographicTable = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x00A9, Hi: 0x00A9, Stride: 1},
		{Lo: 0x00AE, Hi: 0x00AE, Stride: 1},
		{Lo: 0x203C, Hi: 0x203C, Stride: 1},
		{Lo: 0x2049, Hi: 0x2049, Stride: 1},
		{Lo: 0x2122, Hi: 0x2122, Stride: 1},
		{Lo: 0x2139, Hi: 0x2139, Stride: 1},
		{Lo: 0x2194, Hi: 0x2199, Stride: 1},
		{Lo: 0x21A9, Hi: 0x21AA, Stride: 1},
		{Lo: 0x231A, Hi: 0x231B, Stride: 1},
		{Lo: 0x2328, Hi: 0x2328, Stride: 1},
		{Lo: 0x2388, Hi: 0x2388, Stride: 1},
		{Lo: 0x23CF, Hi: 0x23CF, Stride: 1},
		{Lo: 0x23E9, Hi: 0x23F3, Stride: 1},
		{Lo: 0x23F8, Hi: 0x23FA, Stride: 1},
		{Lo: 0x24C2, Hi: 0x24C2, Stride: 1},
		{Lo: 0x25AA, Hi: 0x25AB, Stride: 1},
		{Lo: 0x25B6, Hi: 0x25B6, Stride: 1},
		{Lo: 0x25C0, Hi: 0x25C0, Stride: 1},
		{Lo: 0x25FB, Hi: 0x25FE, Stride: 1},
		{Lo: 0x2600, Hi: 0x2605, Stride: 1},
		{Lo: 0x2607, Hi: 0x2612, Stride: 1},
		{Lo: 0x2614, Hi: 0x2685, Stride: 1},
		{Lo: 0x2690, Hi: 0x2705, Stride: 1},
		{Lo: 0x2708, Hi: 0x2712, Stride: 1},
		{Lo: 0x2714, Hi: 0x2714, Stride: 1},
		{Lo: 0x2716, Hi: 0x2716, Stride: 1},
		{Lo: 0x271D, Hi: 0x271D, Stride: 1},
		{Lo: 0x2721, Hi: 0x2721, Stride: 1},
		{Lo: 0x2728, Hi: 0x2728, Stride: 1},
		{Lo: 0x2733, Hi: 0x2734, Stride: 1},
		{Lo: 0x2744, Hi: 0x2744, Stride: 1},
		{Lo: 0x2747, Hi: 0x2747, Stride: 1},
		{Lo: 0x274C, Hi: 0x274C, Stride: 1},
		{Lo: 0x274E, Hi: 0x274E, Stride: 1},
		{Lo: 0x2753, Hi: 0x2755, Stride: 1},
		{Lo: 0x2757, Hi: 0x2757, Stride: 1},
		{Lo: 0x2763, Hi: 0x2767, Stride: 1},
		{Lo: 0x2795, Hi: 0x2797, Stride: 1},
		{Lo: 0x27A1, Hi: 0x27A1, Stride: 1},
		{Lo: 0x27B0, Hi: 0x27B0, Stride: 1},
		{Lo: 0x27BF, Hi: 0x27BF, Stride: 1},
		{Lo: 0x2934, Hi: 0x2935, Stride: 1},
		{Lo: 0x2B05, Hi: 0x2B07, Stride: 1},
		{Lo: 0x2B1B, Hi: 0x2B1C, Stride: 1},
		{Lo: 0x2B50, Hi: 0x2B50, Stride: 1},
		{Lo: 0x2B55, Hi: 0x2B55, Stride: 1},
		{Lo: 0x3030, Hi: 0x3030, Stride: 1},
		{Lo: 0x303D, Hi: 0x303D, Stride: 1},
		{Lo: 0x3297, Hi: 0x3297, Stride: 1},
		{Lo: 0x3299, Hi: 0x3299, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0x1F000, Hi: 0x1F0FF, Stride: 1},
		{Lo: 0x1F10D, Hi: 0x1F10F, Stride: 1},
		{Lo: 0x1F12F, Hi: 0x1F12F, Stride: 1},
		{Lo: 0x1F16C, Hi: 0x1F171, Stride: 1},
		{Lo: 0x1F17E, Hi: 0x1F17F, Stride: 1},
		{Lo: 0x1F18E, Hi: 0x1F18E, Stride: 1},
		{Lo: 0x1F191, Hi: 0x1F19A, Stride: 1},
		{Lo: 0x1F1AD, Hi: 0x1F1E5, Stride: 1},
		{Lo: 0x1F201, Hi: 0x1F20F, Stride: 1},
		{Lo: 0x1F21A, Hi: 0x1F21A, Stride: 1},
		{Lo: 0x1F22F, Hi: 0x1F22F, Stride: 1},
		{Lo: 0x1F232, Hi: 0x1F23A, Stride: 1},
		{Lo: 0x1F23C, Hi: 0x1F23F, Stride: 1},
		{Lo: 0x1F249, Hi: 0x1F3FA, Stride: 1},
		{Lo: 0x1F400, Hi: 0x1F53D, Stride: 1},
		{Lo: 0x1F546, Hi: 0x1F64F, Stride: 1},
		{Lo: 0x1F680, Hi: 0x1F6FF, Stride: 1},
		{Lo: 0x1F774, Hi: 0x1F77F, Stride: 1},
		{Lo: 0x1F7D5, Hi: 0x1F7FF, Stride: 1},
		{Lo: 0x1F80C, Hi: 0x1F80F, Stride: 1},
		{Lo: 0x1F848, Hi: 0x1F84F, Stride: 1},
		{Lo: 0x1F85A, Hi: 0x1F85F, Stride: 1},
		{Lo: 0x1F888, Hi: 0x1F88F, Stride: 1},
		{Lo: 0x1F8AE, Hi: 0x1F8FF, Stride: 1},
		{Lo: 0x1F90C, Hi: 0x1F93A, Stride: 1},
		{Lo: 0x1F93C, Hi: 0x1F945, Stride: 1},
		{Lo: 0x1F947, Hi: 0x1FAFF, Stride: 1},
		{Lo: 0x1FC00, Hi: 0x1FFFD, Stride: 1},
	},
	LatinOffset: 2,
}

func init() {
	markets := projects.AllMarkets()
	serpMarketsByCode = make(map[int]projects.MarketOption, len(markets))
	serpMarketsByCountry = make(map[string]projects.MarketOption, len(markets)+1)
	serpMarketsByLabel = make(map[string]projects.MarketOption, len(markets))
	for _, m := range markets {
		serpMarketsByCode[m.LocationCode] = m
		serpMarketsByCountry[strings.ToUpper(strings.TrimSpace(m.Country))] = m
		serpMarketsByLabel[strings.ToLower(strings.TrimSpace(m.Label))] = m
	}
	if gb, ok := serpMarketsByCountry["GB"]; ok {
		serpMarketsByCountry["UK"] = gb
	}
}

// ResolveKeywordDataCountryCode resolves a sub-country location code (such as a city code)
// back to its 211-country DataForSEO location_code by matching the trimmed last comma segment
// of locationName against projects.AllMarkets(). Known country codes and unmatched inputs pass
// through unchanged.
func ResolveKeywordDataCountryCode(locationCode int, locationName string) int {
	if _, ok := serpMarketsByCode[locationCode]; ok {
		return locationCode
	}
	trimmed := strings.TrimSpace(locationName)
	if trimmed == "" {
		return locationCode
	}
	lastSegment := trimmed
	if idx := strings.LastIndexByte(trimmed, ','); idx >= 0 {
		lastSegment = strings.TrimSpace(trimmed[idx+1:])
	}
	if lastSegment == "" {
		return locationCode
	}
	if market, ok := serpMarketsByLabel[strings.ToLower(lastSegment)]; ok {
		return market.LocationCode
	}
	return locationCode
}

// ResolveKeywordDataLanguage returns language when supported for countryLocationCode in
// projects.AllMarkets(), otherwise snaps to that country's DefaultLanguage so Labs never
// bills 40501 Invalid Field: 'language_code'.
func ResolveKeywordDataLanguage(countryLocationCode int, language string) string {
	lang := strings.TrimSpace(language)
	market, ok := serpMarketsByCode[countryLocationCode]
	if !ok {
		if lang != "" {
			return lang
		}
		return projects.DefaultLanguage
	}
	if lang != "" && slices.Contains(market.Languages, lang) {
		return lang
	}
	return market.DefaultLanguage
}

// IsAdsKeyword reports whether keyword satisfies Google Ads search_volume syntax constraints:
// non-empty, <= 80 runes, <= 10 words, no control characters, none of [!@%,*(){}<>|^~;=?`],
// and no Unicode Extended_Pictographic code points.
func IsAdsKeyword(keyword string) bool {
	trimmed := strings.TrimSpace(keyword)
	if trimmed == "" {
		return false
	}
	if utf8.RuneCountInString(trimmed) > maxAdsKeywordRunes {
		return false
	}
	if len(strings.Fields(trimmed)) > maxAdsKeywordWords {
		return false
	}
	if strings.ContainsAny(trimmed, adsDisallowedChars) {
		return false
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.Is(extendedPictographicTable, r) {
			return false
		}
	}
	return true
}

// AdsLanguageCode translates a language code into the Google Ads 46-code allowlist (with
// aliases nb->no, he->iw, zh-CN->zh_CN, zh-TW->zh_TW), returning "" if unsupported.
func AdsLanguageCode(languageCode string) string {
	code := strings.TrimSpace(languageCode)
	if code == "" {
		return ""
	}
	if mapped, ok := adsLanguageAliases[code]; ok {
		code = mapped
	}
	if _, ok := adsLanguageCodes[code]; ok {
		return code
	}
	return ""
}

// LocalSearchDataEnricher implements domain.SearchDataEnricher for the data.serp_enrichment
// placeholder slot using DataForSEO Labs and Google Ads search_volume endpoints behind BudgetGuard.
type LocalSearchDataEnricher struct {
	dfs   *DataForSEOClient
	guard *BudgetGuard
}

// NewLocalSearchDataEnricher constructs a LocalSearchDataEnricher backed by dfs and guard.
func NewLocalSearchDataEnricher(dfs *DataForSEOClient, guard *BudgetGuard) *LocalSearchDataEnricher {
	return &LocalSearchDataEnricher{
		dfs:   dfs,
		guard: guard,
	}
}

type normalizedKeyword struct {
	original string
	lower    string
}

type labsKeywordOverviewTaskReq struct {
	Keywords               []string `json:"keywords"`
	LocationCode           int      `json:"location_code"`
	LanguageCode           string   `json:"language_code"`
	IncludeClickstreamData bool     `json:"include_clickstream_data"`
}

type labsMonthlySearch struct {
	Year         int    `json:"year"`
	Month        int    `json:"month"`
	SearchVolume *int64 `json:"search_volume"`
}

type labsKeywordInfo struct {
	SearchVolume    *int64              `json:"search_volume"`
	CPC             *float64            `json:"cpc"`
	Competition     *float64            `json:"competition"`
	MonthlySearches []labsMonthlySearch `json:"monthly_searches"`
}

type labsClickstreamInfo struct {
	SearchVolume    *int64              `json:"search_volume"`
	MonthlySearches []labsMonthlySearch `json:"monthly_searches"`
}

type labsKeywordProperties struct {
	KeywordDifficulty *float64 `json:"keyword_difficulty"`
}

type labsSearchIntentInfo struct {
	MainIntent string `json:"main_intent"`
}

type labsKeywordOverviewItem struct {
	Keyword                string                 `json:"keyword"`
	KeywordInfo            *labsKeywordInfo       `json:"keyword_info"`
	KeywordInfoClickstream *labsClickstreamInfo   `json:"keyword_info_normalized_with_clickstream"`
	KeywordProperties      *labsKeywordProperties `json:"keyword_properties"`
	SearchIntentInfo       *labsSearchIntentInfo  `json:"search_intent_info"`
}

type labsKeywordOverviewResult struct {
	Items []labsKeywordOverviewItem `json:"items"`
}

type googleAdsSearchVolumeTaskReq struct {
	Keywords     []string `json:"keywords"`
	LocationCode int      `json:"location_code,omitempty"`
	LocationName string   `json:"location_name,omitempty"`
	LanguageCode string   `json:"language_code,omitempty"`
}

type googleAdsSearchVolumeRow struct {
	Keyword          string              `json:"keyword"`
	SearchVolume     *int64              `json:"search_volume"`
	CPC              *float64            `json:"cpc"`
	CompetitionIndex *float64            `json:"competition_index"`
	MonthlySearches  []labsMonthlySearch `json:"monthly_searches"`
}

type labsKeywordMetrics struct {
	SearchVolume    int64
	Difficulty      float64
	CPC             *float64
	Competition     *float64
	Intent          string
	MonthlySearches []domain.MonthlySearchVolume
}

type adsKeywordMetrics struct {
	SearchVolume    int64
	CPC             *float64
	Competition     *float64
	MonthlySearches []domain.MonthlySearchVolume
}

// Enrich routes keyword metric enrichment across Labs national (Branch A), Labs + Google Ads
// local parallel merge (Branch B), and Google-Ads-only countries (Branch C), running an upfront
// multi-batch BudgetGuard.CheckBudget before dispatching any outbound call.
func (e *LocalSearchDataEnricher) Enrich(
	ctx context.Context,
	req domain.SearchDataEnrichRequest,
) (domain.SearchDataEnrichResponse, error) {
	if e == nil || e.dfs == nil || e.guard == nil {
		return domain.SearchDataEnrichResponse{}, fmt.Errorf("%w: LocalSearchDataEnricher is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	startedAt := e.dfs.nowUTC()
	latencyMS := func() int64 {
		ms := e.dfs.nowUTC().Sub(startedAt).Milliseconds()
		if ms < 0 {
			return 0
		}
		return ms
	}

	normalized, err := normalizeAndDedupeKeywords(req.Payload.Keywords)
	if err != nil {
		return domain.SearchDataEnrichResponse{}, err
	}

	countryCode, locationName, market, knownMarket, err := resolveEnrichMarket(req.Payload)
	if err != nil {
		return domain.SearchDataEnrichResponse{}, err
	}
	resolvedLang := ResolveKeywordDataLanguage(countryCode, req.Payload.Language)
	isLabsCountry := knownMarket && !market.GoogleAdsOnly

	var enriched []domain.EnrichedKeyword
	switch {
	case isLabsCountry && locationName == "":
		enriched, err = e.enrichBranchA(ctx, normalized, countryCode, resolvedLang, req.Payload.IncludeClickstream)
	case isLabsCountry && locationName != "":
		enriched, err = e.enrichBranchB(ctx, normalized, countryCode, locationName, resolvedLang)
	default:
		enriched, err = e.enrichBranchC(ctx, normalized, countryCode, locationName, resolvedLang)
	}
	if err != nil {
		return domain.SearchDataEnrichResponse{}, err
	}

	return domain.SearchDataEnrichResponse{
		Status: domain.StatusOK,
		Result: domain.SearchDataEnrichResult{
			Keywords: enriched,
		},
		Meta: domain.CapabilityMeta{
			ProviderVersion: localSERPEnricherProviderVersion,
			LatencyMS:       latencyMS(),
		},
	}, nil
}

func normalizeAndDedupeKeywords(rawKeywords []string) ([]normalizedKeyword, error) {
	if len(rawKeywords) == 0 {
		return nil, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	seen := make(map[string]struct{}, len(rawKeywords))
	out := make([]normalizedKeyword, 0, len(rawKeywords))
	for _, raw := range rawKeywords {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, exists := seen[lower]; exists {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, normalizedKeyword{
			original: trimmed,
			lower:    lower,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	return out, nil
}

func resolveEnrichMarket(payload domain.SearchDataEnrichPayload) (
	countryCode int,
	locationName string,
	market projects.MarketOption,
	knownMarket bool,
	err error,
) {
	if payload.LocationCode < 0 {
		return 0, "", projects.MarketOption{}, false, fmt.Errorf("%w: location_code must be >= 0", domain.ErrValidation)
	}
	locationName = strings.TrimSpace(payload.LocationName)
	country := strings.ToUpper(strings.TrimSpace(payload.Country))

	switch {
	case payload.LocationCode > 0:
		countryCode = ResolveKeywordDataCountryCode(payload.LocationCode, locationName)
	case country != "":
		opt, ok := serpMarketsByCountry[country]
		if !ok {
			return 0, "", projects.MarketOption{}, false, fmt.Errorf("%w: unsupported country %q", domain.ErrValidation, payload.Country)
		}
		countryCode = opt.LocationCode
	case locationName != "":
		resolved := ResolveKeywordDataCountryCode(0, locationName)
		if _, ok := serpMarketsByCode[resolved]; ok {
			countryCode = resolved
		} else {
			countryCode = projects.DefaultLocationCode
		}
	default:
		countryCode = projects.DefaultLocationCode
	}

	market, knownMarket = serpMarketsByCode[countryCode]
	return countryCode, locationName, market, knownMarket, nil
}

// enrichBranchA executes the Labs national path (Labs country, no sub-country location_name).
func (e *LocalSearchDataEnricher) enrichBranchA(
	ctx context.Context,
	normalized []normalizedKeyword,
	countryCode int,
	languageCode string,
	includeClickstream bool,
) ([]domain.EnrichedKeyword, error) {
	allLower := extractLowerKeywords(normalized)
	labsChunks := chunkStrings(allLower, maxLabsKeywordsPerBatch)

	var totalEst float64
	for _, chunk := range labsChunks {
		est, err := EstimateCostUSD(OperationLabsKeywordOverview, EstimateInput{
			Keywords:    chunk,
			Clickstream: includeClickstream,
		})
		if err != nil {
			return nil, err
		}
		totalEst += est
	}
	totalEst = roundUSD(totalEst)

	if err := e.guard.CheckBudget(ctx, string(OperationLabsKeywordOverview), totalEst); err != nil {
		return nil, err
	}

	labsMap, err := e.fetchLabsBatches(ctx, labsChunks, countryCode, languageCode, includeClickstream, len(labsChunks) > 1)
	if err != nil {
		return nil, err
	}

	out := make([]domain.EnrichedKeyword, 0, len(normalized))
	for _, nk := range normalized {
		ek := domain.EnrichedKeyword{
			Keyword: nk.original,
			Source:  "labs",
		}
		if lm, ok := labsMap[nk.lower]; ok {
			ek.SearchVolume = lm.SearchVolume
			ek.Difficulty = lm.Difficulty
			ek.CPC = cloneFloatPtr(lm.CPC)
			ek.Competition = cloneFloatPtr(lm.Competition)
			ek.Intent = lm.Intent
			ek.MonthlySearches = cloneMonthlySearches(lm.MonthlySearches)
		}
		out = append(out, ek)
	}
	return out, nil
}

// enrichBranchB executes the Labs national (clickstream forced false) + Google Ads local
// parallel merge path, retaining national Difficulty/Intent from Labs and taking SearchVolume,
// CPC, Competition, and MonthlySearches strictly from Google Ads with zero fallback.
func (e *LocalSearchDataEnricher) enrichBranchB(
	ctx context.Context,
	normalized []normalizedKeyword,
	countryCode int,
	locationName string,
	languageCode string,
) ([]domain.EnrichedKeyword, error) {
	allLower := extractLowerKeywords(normalized)
	labsChunks := chunkStrings(allLower, maxLabsKeywordsPerBatch)

	validAds := filterValidAdsKeywords(normalized)
	adsChunks := chunkStrings(validAds, maxGoogleAdsKeywordsPerBatch)

	var totalEst float64
	for _, chunk := range labsChunks {
		est, err := EstimateCostUSD(OperationLabsKeywordOverview, EstimateInput{
			Keywords:    chunk,
			Clickstream: false,
		})
		if err != nil {
			return nil, err
		}
		totalEst += est
	}
	if len(adsChunks) > 0 {
		adsEst, err := EstimateCostUSD(OperationKeywordsAdsSearchVolume, EstimateInput{
			TaskCount: len(adsChunks),
		})
		if err != nil {
			return nil, err
		}
		totalEst += adsEst
	}
	totalEst = roundUSD(totalEst)

	if err := e.guard.CheckBudget(ctx, domain.CapDataSERPEnrichment, totalEst); err != nil {
		return nil, err
	}

	multiCall := len(labsChunks)+len(adsChunks) > 1
	adsLang := AdsLanguageCode(languageCode)

	var (
		wg      sync.WaitGroup
		labsMap map[string]labsKeywordMetrics
		labsErr error
		adsMap  map[string]adsKeywordMetrics
		adsErr  error
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		labsMap, labsErr = e.fetchLabsBatches(ctx, labsChunks, countryCode, languageCode, false, multiCall)
	}()

	if len(adsChunks) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			adsMap, adsErr = e.fetchGoogleAdsBatches(ctx, adsChunks, 0, locationName, adsLang, multiCall)
		}()
	}

	wg.Wait()

	if labsErr != nil && adsErr != nil {
		return nil, errors.Join(labsErr, adsErr)
	}
	if labsErr != nil {
		return nil, labsErr
	}
	if adsErr != nil {
		return nil, adsErr
	}

	out := make([]domain.EnrichedKeyword, 0, len(normalized))
	for _, nk := range normalized {
		ek := domain.EnrichedKeyword{
			Keyword: nk.original,
			Source:  "google_ads",
		}
		if lm, ok := labsMap[nk.lower]; ok {
			ek.Difficulty = lm.Difficulty
			ek.Intent = lm.Intent
		}
		if am, ok := adsMap[nk.lower]; ok {
			ek.SearchVolume = am.SearchVolume
			ek.CPC = cloneFloatPtr(am.CPC)
			ek.Competition = cloneFloatPtr(am.Competition)
			ek.MonthlySearches = cloneMonthlySearches(am.MonthlySearches)
		}
		out = append(out, ek)
	}
	return out, nil
}

// enrichBranchC executes the Google-Ads-only country path (117 non-Labs countries), pre-filtering
// invalid keywords without failing the batch and chunking valid keywords into batches of 700.
func (e *LocalSearchDataEnricher) enrichBranchC(
	ctx context.Context,
	normalized []normalizedKeyword,
	countryCode int,
	locationName string,
	languageCode string,
) ([]domain.EnrichedKeyword, error) {
	validAds := filterValidAdsKeywords(normalized)
	adsChunks := chunkStrings(validAds, maxGoogleAdsKeywordsPerBatch)

	var totalEst float64
	if len(adsChunks) > 0 {
		est, err := EstimateCostUSD(OperationKeywordsAdsSearchVolume, EstimateInput{
			TaskCount: len(adsChunks),
		})
		if err != nil {
			return nil, err
		}
		totalEst = roundUSD(est)
	}

	if err := e.guard.CheckBudget(ctx, string(OperationKeywordsAdsSearchVolume), totalEst); err != nil {
		return nil, err
	}

	var adsMap map[string]adsKeywordMetrics
	if len(adsChunks) > 0 {
		adsLang := AdsLanguageCode(languageCode)
		locCode := countryCode
		if locationName != "" {
			locCode = 0
		}
		var err error
		adsMap, err = e.fetchGoogleAdsBatches(ctx, adsChunks, locCode, locationName, adsLang, len(adsChunks) > 1)
		if err != nil {
			return nil, err
		}
	}

	out := make([]domain.EnrichedKeyword, 0, len(normalized))
	for _, nk := range normalized {
		ek := domain.EnrichedKeyword{
			Keyword: nk.original,
			Source:  "google_ads",
		}
		if am, ok := adsMap[nk.lower]; ok {
			ek.SearchVolume = am.SearchVolume
			ek.CPC = cloneFloatPtr(am.CPC)
			ek.Competition = cloneFloatPtr(am.Competition)
			ek.MonthlySearches = cloneMonthlySearches(am.MonthlySearches)
		}
		out = append(out, ek)
	}
	return out, nil
}

func (e *LocalSearchDataEnricher) fetchLabsBatches(
	ctx context.Context,
	chunks [][]string,
	countryCode int,
	languageCode string,
	includeClickstream bool,
	scopeIdemKey bool,
) (map[string]labsKeywordMetrics, error) {
	metrics := make(map[string]labsKeywordMetrics)
	for idx, chunk := range chunks {
		callCtx := scopedSubCallContext(ctx, scopeIdemKey, "labs", idx)
		body := []labsKeywordOverviewTaskReq{{
			Keywords:               chunk,
			LocationCode:           countryCode,
			LanguageCode:           languageCode,
			IncludeClickstreamData: includeClickstream,
		}}
		_, err := e.dfs.DoPaid(callCtx, PaidCallRequest{
			Product:       ProductLabs,
			Operation:     OperationLabsKeywordOverview,
			Method:        http.MethodPost,
			Path:          labsKeywordOverviewPath,
			Body:          body,
			EstimateInput: EstimateInput{Keywords: chunk, Clickstream: includeClickstream},
			Retryable:     true,
		}, func(task DataForSEOTask) error {
			return decodeLabsOverviewTask(task, includeClickstream, metrics)
		})
		if err != nil {
			return nil, err
		}
	}
	return metrics, nil
}

func (e *LocalSearchDataEnricher) fetchGoogleAdsBatches(
	ctx context.Context,
	chunks [][]string,
	locationCode int,
	locationName string,
	adsLang string,
	scopeIdemKey bool,
) (map[string]adsKeywordMetrics, error) {
	metrics := make(map[string]adsKeywordMetrics)
	for idx, chunk := range chunks {
		callCtx := scopedSubCallContext(ctx, scopeIdemKey, "ads", idx)
		taskReq := googleAdsSearchVolumeTaskReq{
			Keywords:     chunk,
			LanguageCode: adsLang,
		}
		if locationName != "" {
			taskReq.LocationName = locationName
		} else if locationCode > 0 {
			taskReq.LocationCode = locationCode
		}
		_, err := e.dfs.DoPaid(callCtx, PaidCallRequest{
			Product:       ProductKeywords,
			Operation:     OperationKeywordsAdsSearchVolume,
			Method:        http.MethodPost,
			Path:          googleAdsSearchVolumePath,
			Body:          []googleAdsSearchVolumeTaskReq{taskReq},
			EstimateInput: EstimateInput{TaskCount: 1},
			Retryable:     true,
		}, func(task DataForSEOTask) error {
			return decodeGoogleAdsVolumeTask(task, metrics)
		})
		if err != nil {
			return nil, err
		}
	}
	return metrics, nil
}

func decodeLabsOverviewTask(
	task DataForSEOTask,
	includeClickstream bool,
	dest map[string]labsKeywordMetrics,
) error {
	for _, rawRes := range task.Result {
		trimmed := bytes.TrimSpace(rawRes)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var res labsKeywordOverviewResult
		if err := json.Unmarshal(trimmed, &res); err != nil {
			return fmt.Errorf("decode labs keyword_overview result: %w", err)
		}
		for _, item := range res.Items {
			key := strings.ToLower(strings.TrimSpace(item.Keyword))
			if key == "" {
				continue
			}
			var m labsKeywordMetrics
			if item.KeywordInfo != nil {
				if item.KeywordInfo.SearchVolume != nil {
					m.SearchVolume = *item.KeywordInfo.SearchVolume
				}
				m.CPC = cloneFloatPtr(item.KeywordInfo.CPC)
				m.Competition = cloneFloatPtr(item.KeywordInfo.Competition)
				m.MonthlySearches = convertMonthlySearches(item.KeywordInfo.MonthlySearches)
			}
			if includeClickstream && item.KeywordInfoClickstream != nil && item.KeywordInfoClickstream.SearchVolume != nil {
				m.SearchVolume = *item.KeywordInfoClickstream.SearchVolume
				if len(item.KeywordInfoClickstream.MonthlySearches) > 0 {
					m.MonthlySearches = convertMonthlySearches(item.KeywordInfoClickstream.MonthlySearches)
				}
			}
			if item.KeywordProperties != nil && item.KeywordProperties.KeywordDifficulty != nil {
				m.Difficulty = *item.KeywordProperties.KeywordDifficulty
			}
			if item.SearchIntentInfo != nil {
				m.Intent = strings.TrimSpace(item.SearchIntentInfo.MainIntent)
			}
			dest[key] = m
		}
	}
	return nil
}

func decodeGoogleAdsVolumeTask(task DataForSEOTask, dest map[string]adsKeywordMetrics) error {
	for _, rawRow := range task.Result {
		trimmed := bytes.TrimSpace(rawRow)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var row googleAdsSearchVolumeRow
		if err := json.Unmarshal(trimmed, &row); err != nil {
			return fmt.Errorf("decode google_ads search_volume row: %w", err)
		}
		key := strings.ToLower(strings.TrimSpace(row.Keyword))
		if key == "" {
			continue
		}
		var m adsKeywordMetrics
		if row.SearchVolume != nil {
			m.SearchVolume = *row.SearchVolume
		}
		m.CPC = cloneFloatPtr(row.CPC)
		if row.CompetitionIndex != nil {
			norm := *row.CompetitionIndex / 100.0
			m.Competition = &norm
		}
		m.MonthlySearches = convertMonthlySearches(row.MonthlySearches)
		dest[key] = m
	}
	return nil
}

func scopedSubCallContext(ctx context.Context, scope bool, lane string, idx int) context.Context {
	if !scope {
		return ctx
	}
	opts := CallOptionsFromContext(ctx)
	if strings.TrimSpace(opts.IdempotencyKey) == "" {
		return ctx
	}
	opts.IdempotencyKey = fmt.Sprintf("%s:%s:%d", strings.TrimSpace(opts.IdempotencyKey), lane, idx)
	return WithCallOptions(ctx, opts)
}

func extractLowerKeywords(items []normalizedKeyword) []string {
	out := make([]string, len(items))
	for i, nk := range items {
		out[i] = nk.lower
	}
	return out
}

func filterValidAdsKeywords(items []normalizedKeyword) []string {
	out := make([]string, 0, len(items))
	for _, nk := range items {
		if IsAdsKeyword(nk.original) {
			out = append(out, nk.lower)
		}
	}
	return out
}

func chunkStrings(items []string, chunkSize int) [][]string {
	if len(items) == 0 || chunkSize <= 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(items)+chunkSize-1)/chunkSize)
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

func convertMonthlySearches(rows []labsMonthlySearch) []domain.MonthlySearchVolume {
	if len(rows) == 0 {
		return nil
	}
	out := make([]domain.MonthlySearchVolume, 0, len(rows))
	for _, r := range rows {
		var vol int64
		if r.SearchVolume != nil {
			vol = *r.SearchVolume
		}
		out = append(out, domain.MonthlySearchVolume{
			Year:         r.Year,
			Month:        r.Month,
			SearchVolume: vol,
		})
	}
	return out
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMonthlySearches(rows []domain.MonthlySearchVolume) []domain.MonthlySearchVolume {
	if len(rows) == 0 {
		return nil
	}
	return slices.Clone(rows)
}
