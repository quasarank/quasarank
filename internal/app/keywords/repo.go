package keywords

import (
	"context"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// MonthlySearchPoint represents one month of historical search volume data.
type MonthlySearchPoint struct {
	Year         int `json:"year"`
	Month        int `json:"month"`
	SearchVolume int `json:"search_volume"`
}

// KeywordMetricUpsert carries national keyword metrics to upsert into keyword_metrics.
type KeywordMetricUpsert struct {
	Keyword           string               `json:"keyword"`
	LocationCode      int                  `json:"location_code"`
	LanguageCode      string               `json:"language_code"`
	SearchVolume      *int                 `json:"search_volume"`
	CPC               *float64             `json:"cpc"`
	Competition       *float64             `json:"competition"`
	KeywordDifficulty *int                 `json:"keyword_difficulty"`
	Intent            *string              `json:"intent"`
	MonthlySearches   []MonthlySearchPoint `json:"monthly_searches"`
	FetchedAt         time.Time            `json:"fetched_at"`
}

// SavedKeywordTag is a project-scoped color tag for organizing saved keywords.
type SavedKeywordTag struct {
	ID             uuid.UUID `json:"id"`
	ProjectID      uuid.UUID `json:"project_id"`
	Name           string    `json:"name"`
	NormalizedName string    `json:"normalized_name"`
	Color          *string   `json:"color"`
	CreatedAt      time.Time `json:"created_at"`
}

// SavedKeywordTagSummary summarizes one project tag along with its assigned keyword count.
type SavedKeywordTagSummary struct {
	ID             uuid.UUID `json:"id"`
	Name           string    `json:"name"`
	NormalizedName string    `json:"normalized_name"`
	Color          *string   `json:"color"`
	KeywordCount   int       `json:"keyword_count"`
}

// SavedKeywordRow combines a saved keyword with its joined national metrics and assigned tags.
type SavedKeywordRow struct {
	ID                uuid.UUID            `json:"id"`
	ProjectID         uuid.UUID            `json:"project_id"`
	Keyword           string               `json:"keyword"`
	LocationCode      int                  `json:"location_code"`
	LanguageCode      string               `json:"language_code"`
	CreatedAt         time.Time            `json:"created_at"`
	SearchVolume      *int                 `json:"search_volume"`
	CPC               *float64             `json:"cpc"`
	Competition       *float64             `json:"competition"`
	KeywordDifficulty *int                 `json:"keyword_difficulty"`
	Intent            *string              `json:"intent"`
	MonthlySearches   []MonthlySearchPoint `json:"monthly_searches"`
	FetchedAt         *time.Time           `json:"fetched_at"`
	Tags              []SavedKeywordTag    `json:"tags"`
}

// SavedKeywordListFilter defines filter, pagination, and sort options for listing saved keywords.
type SavedKeywordListFilter struct {
	ProjectID     uuid.UUID   `json:"project_id"`
	Search        string      `json:"search,omitempty"`
	IncludeTerms  []string    `json:"include_terms,omitempty"`
	ExcludeTerms  []string    `json:"exclude_terms,omitempty"`
	MinVolume     *int        `json:"min_volume,omitempty"`
	MaxVolume     *int        `json:"max_volume,omitempty"`
	MinCPC        *float64    `json:"min_cpc,omitempty"`
	MaxCPC        *float64    `json:"max_cpc,omitempty"`
	MinDifficulty *int        `json:"min_difficulty,omitempty"`
	MaxDifficulty *int        `json:"max_difficulty,omitempty"`
	TagIDs        []uuid.UUID `json:"tag_ids,omitempty"`
	TagNames      []string    `json:"tag_names,omitempty"`
	Page          int         `json:"page"`
	PageSize      int         `json:"page_size"`
	Sort          string      `json:"sort,omitempty"`
	Order         string      `json:"order,omitempty"`
}

// SavedKeywordListPage is one paginated listing of saved keywords plus project tag summaries.
type SavedKeywordListPage struct {
	Rows       []SavedKeywordRow        `json:"rows"`
	TotalCount int                      `json:"total_count"`
	Page       int                      `json:"page"`
	PageSize   int                      `json:"page_size"`
	Tags       []SavedKeywordTagSummary `json:"tags"`
}

// SaveKeywordsBatchInput defines a batch save of keywords with optional tags and national metrics.
type SaveKeywordsBatchInput struct {
	ProjectID    uuid.UUID             `json:"project_id"`
	Keywords     []string              `json:"keywords"`
	LocationCode int                   `json:"location_code"`
	LanguageCode string                `json:"language_code"`
	TagNames     []string              `json:"tag_names,omitempty"`
	TagMode      string                `json:"tag_mode,omitempty"`
	Metrics      []KeywordMetricUpsert `json:"metrics,omitempty"`
}

// ImportKeywordRecord represents one normalized keyword row in an atomic CSV/plain-text import.
type ImportKeywordRecord struct {
	Keyword      string               `json:"keyword"`
	LocationCode int                  `json:"location_code"`
	LanguageCode string               `json:"language_code"`
	TagNames     []string             `json:"tag_names,omitempty"`
	Metric       *KeywordMetricUpsert `json:"metric,omitempty"`
}

// ManageTagsInput attaches tags by name and/or detaches tags by ID across saved keywords.
type ManageTagsInput struct {
	ProjectID       uuid.UUID   `json:"project_id"`
	SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
	AddTagNames     []string    `json:"add_tag_names,omitempty"`
	RemoveTagIDs    []uuid.UUID `json:"remove_tag_ids,omitempty"`
}

// ManageTagsResult reports the mutations applied by ManageSavedKeywordTags.
type ManageTagsResult struct {
	TaggedCount        int               `json:"tagged_count"`
	AddedTags          []SavedKeywordTag `json:"added_tags"`
	RemovedTagIDs      []uuid.UUID       `json:"removed_tag_ids"`
	RemovedAssignments int               `json:"removed_assignments"`
}

// UpdateTagInput updates a tag's name and/or color (ColorSet distinguishes clearing color to nil from omitting it).
type UpdateTagInput struct {
	Name     *string `json:"name,omitempty"`
	ColorSet bool    `json:"color_set,omitempty"`
	Color    *string `json:"color,omitempty"`
}

// CachedKeywordMetric is one national keyword_metrics row returned by the zero-cost cached lookup.
type CachedKeywordMetric struct {
	SearchVolume      *int      `json:"search_volume"`
	KeywordDifficulty *int      `json:"keyword_difficulty"`
	CPC               *float64  `json:"cpc"`
	FetchedAt         time.Time `json:"fetched_at"`
}

// cachedMetricKeyMaxRunes mirrors the keyword_metrics.keyword length CHECK (1..255 characters).
const cachedMetricKeyMaxRunes = 255

// CachedMetricLookupKeys normalizes raw keywords exactly as the keyword_metrics writers store them
// (NUL bytes stripped, then NormalizeKeyword) and dedupes them in first-seen order.
// Keys that can never match a stored row (empty after normalization, or longer than 255 characters) are dropped.
func CachedMetricLookupKeys(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		k := NormalizeKeyword(domain.SanitizeNUL(r))
		if k == "" || utf8.RuneCountInString(k) > cachedMetricKeyMaxRunes {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// Repository is the driver-free persistence port for saved keywords, color tags, and national keyword metrics.
type Repository interface {
	ListSavedKeywords(ctx context.Context, filter SavedKeywordListFilter) (SavedKeywordListPage, error)
	ListSavedKeywordsForRefresh(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) ([]SavedKeywordRow, error)
	SaveKeywords(ctx context.Context, in SaveKeywordsBatchInput) ([]uuid.UUID, error)
	ImportKeywordsAtomic(ctx context.Context, projectID uuid.UUID, rows []ImportKeywordRecord) ([]uuid.UUID, error)
	RemoveSavedKeywords(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) (int, error)
	UpsertKeywordMetrics(ctx context.Context, projectID uuid.UUID, metrics []KeywordMetricUpsert) (int, error)
	ListTags(ctx context.Context, projectID uuid.UUID) ([]SavedKeywordTagSummary, error)
	ManageSavedKeywordTags(ctx context.Context, in ManageTagsInput) (ManageTagsResult, error)
	UpdateTag(ctx context.Context, projectID, tagID uuid.UUID, patch UpdateTagInput) (SavedKeywordTag, error)
	DeleteTag(ctx context.Context, projectID, tagID uuid.UUID) error
	// GetCachedKeywordMetrics reads stored national keyword_metrics at zero cost (no vendor call), keyed by
	// NormalizeKeyword. Misses are simply absent from the non-nil result map.
	GetCachedKeywordMetrics(ctx context.Context, projectID uuid.UUID, locationCode int, languageCode string, keywords []string) (map[string]CachedKeywordMetric, error)
}
