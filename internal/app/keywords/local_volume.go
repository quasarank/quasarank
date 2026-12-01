package keywords

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	// KeywordMetricsBatchSize is the maximum number of keywords sent per DataForSEO Labs
	// keyword_overview or Google Ads search_volume batch request.
	KeywordMetricsBatchSize = 700
	// KeywordsLocalCacheNamespace is the filecache namespace strictly isolating localized
	// city/county keyword research results from national keywords-research entries.
	KeywordsLocalCacheNamespace = "keywords-local"
	// KeywordsLocalCacheVersion is the schema version for cached keywords-local payloads.
	KeywordsLocalCacheVersion = 1
	// KeywordsResearchCacheTTL is the 24-hour cache lifetime for national and local research entries.
	KeywordsResearchCacheTTL = 24 * time.Hour

	googleAdsSearchVolumePath = "/v3/keywords_data/google_ads/search_volume/live"
	maxAdsKeywordRunes        = 80
	maxAdsKeywordWords        = 10
	adsDisallowedChars        = "!@%,*(){}<>|^~;=?`"
)

// LocalAdsMetric holds Google Ads search_volume metrics returned for one keyword.
type LocalAdsMetric struct {
	SearchVolume *int                 `json:"search_volume"`
	CPC          *float64             `json:"cpc"`
	Competition  *float64             `json:"competition"`
	Trend        []MonthlySearchPoint `json:"trend"`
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

// IsAdsKeyword reports whether kw satisfies Google Ads search_volume syntax constraints:
// non-empty, <= 80 runes, <= 10 words, no disallowed ASCII punctuation [!@%,*(){}<>|^~;=?`],
// no Unicode control characters, and no Unicode Extended_Pictographic code points.
func IsAdsKeyword(kw string) bool {
	trimmed := strings.TrimSpace(kw)
	if trimmed == "" {
		return false
	}
	for _, r := range kw {
		if unicode.IsControl(r) {
			return false
		}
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
		if unicode.Is(extendedPictographicTable, r) {
			return false
		}
	}
	return true
}

func sliceBatches(items []string, size int) [][]string {
	if len(items) == 0 || size <= 0 {
		return nil
	}
	batches := make([][]string, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		batches = append(batches, items[start:end])
	}
	return batches
}

func filterAdsKeywords(items []string) []string {
	valid, _ := partitionAdsKeywords(items)
	return valid
}

func partitionAdsKeywords(items []string) (valid, rejected []string) {
	if len(items) == 0 {
		return nil, nil
	}
	seenValid := make(map[string]struct{}, len(items))
	seenRejected := make(map[string]struct{})
	for _, raw := range items {
		norm := NormalizeKeyword(domain.SanitizeNUL(raw))
		if norm == "" {
			continue
		}
		if IsAdsKeyword(raw) && IsAdsKeyword(norm) {
			if _, dup := seenValid[norm]; dup {
				continue
			}
			seenValid[norm] = struct{}{}
			valid = append(valid, norm)
			continue
		}
		if _, dup := seenRejected[norm]; dup {
			continue
		}
		seenRejected[norm] = struct{}{}
		rejected = append(rejected, norm)
	}
	return valid, rejected
}

type adsSearchVolumeTaskReq struct {
	Keywords     []string `json:"keywords"`
	LocationCode *int     `json:"location_code,omitempty"`
	LocationName string   `json:"location_name,omitempty"`
	LanguageCode *string  `json:"language_code,omitempty"`
}

type rawAdsKeywordRow struct {
	Keyword          string             `json:"keyword"`
	SearchVolume     *int64             `json:"search_volume"`
	CPC              *float64           `json:"cpc"`
	CompetitionIndex *float64           `json:"competition_index"`
	MonthlySearches  []rawMonthlySearch `json:"monthly_searches"`
}

func decodeAdsMetricFromRawRow(row rawAdsKeywordRow) LocalAdsMetric {
	var comp *float64
	if row.CompetitionIndex != nil && !math.IsNaN(*row.CompetitionIndex) && !math.IsInf(*row.CompetitionIndex, 0) {
		v := *row.CompetitionIndex / 100.0
		if v < 0 {
			v = 0
		} else if v > 1 {
			v = 1
		}
		comp = &v
	}
	return LocalAdsMetric{
		SearchVolume: nonNegIntPtrFromInt64(row.SearchVolume),
		CPC:          nonNegFloat64Ptr(row.CPC),
		Competition:  comp,
		Trend:        convertRawMonthlySearches(row.MonthlySearches),
	}
}

func decodeAdsSearchVolumeTask(task external.DataForSEOTask, dest map[string]LocalAdsMetric) error {
	for _, rawRow := range task.Result {
		trimmed := bytes.TrimSpace(rawRow)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var row rawAdsKeywordRow
		if err := json.Unmarshal(trimmed, &row); err != nil {
			return fmt.Errorf("decode google_ads search_volume row: %w", err)
		}
		key := NormalizeKeyword(domain.SanitizeNUL(row.Keyword))
		if key == "" {
			continue
		}
		dest[key] = decodeAdsMetricFromRawRow(row)
	}
	return nil
}

// fetchAdsSearchVolumeForKeywords filters keywords via IsAdsKeyword, slices valid entries
// into 700-keyword batches, and invokes POST /v3/keywords_data/google_ads/search_volume/live
// (omitting location_code when locationName is non-empty, and omitting language_code when
// AdsLanguageCode returns nil).
func (s *Service) fetchAdsSearchVolumeForKeywords(
	ctx context.Context,
	rawKeywords []string,
	locationCode int,
	locationName string,
	languageCode string,
	scopeIdemKey bool,
	idemLane string,
) (map[string]LocalAdsMetric, error) {
	valid := filterAdsKeywords(rawKeywords)
	if len(valid) == 0 {
		return map[string]LocalAdsMetric{}, nil
	}
	if s == nil || s.dataForSEO == nil {
		return nil, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	batches := sliceBatches(valid, KeywordMetricsBatchSize)
	adsLang := AdsLanguageCode(languageCode)
	trimmedLocName := strings.TrimSpace(domain.SanitizeNUL(locationName))

	out := make(map[string]LocalAdsMetric, len(valid))
	needScopedIdem := scopeIdemKey || len(batches) > 1
	for idx, chunk := range batches {
		callCtx := scopedSubCallContext(ctx, needScopedIdem, idemLane, idx)
		taskReq := adsSearchVolumeTaskReq{
			Keywords:     chunk,
			LanguageCode: adsLang,
		}
		if trimmedLocName != "" {
			taskReq.LocationName = trimmedLocName
		} else if locationCode > 0 {
			loc := locationCode
			taskReq.LocationCode = &loc
		}

		_, err := s.dataForSEO.DoPaid(callCtx, external.PaidCallRequest{
			Product:       external.ProductKeywords,
			Operation:     external.OperationKeywordsAdsSearchVolume,
			Method:        http.MethodPost,
			Path:          googleAdsSearchVolumePath,
			Body:          []adsSearchVolumeTaskReq{taskReq},
			EstimateInput: external.EstimateInput{TaskCount: 1},
			Retryable:     true,
		}, func(task external.DataForSEOTask) error {
			return decodeAdsSearchVolumeTask(task, out)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
