package domainintel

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
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

const (
	// CacheNamespaceOverview stores 12h domain_rank_overview responses shared across all 4 scopes.
	CacheNamespaceOverview = "domain-overview"
	// CacheNamespaceKeywords stores 12h scoped ranked_keywords responses.
	CacheNamespaceKeywords = "domain-keywords"
	// CacheNamespacePages stores 12h scoped relevant_pages responses.
	CacheNamespacePages = "domain-pages"
	// CacheNamespaceSuggestions stores 12h top-100 organic suggested keyword responses.
	CacheNamespaceSuggestions = "domain-suggestions"
	// CacheNamespaceCompetitors stores 12h unfiltered serp_competitors responses.
	CacheNamespaceCompetitors = "domain-competitors"

	// CacheSchemaVersion is the filecache envelope schema version for all domainintel namespaces.
	CacheSchemaVersion = 1
	// CacheTTL is the 12-hour filecache TTL shared across all five domainintel namespaces.
	CacheTTL = 12 * time.Hour

	defaultPageSize        = 50
	maxPageNumber          = 10000
	suggestedKeywordsLimit = 100

	// Offset pagination bounds for RankedKeywordsInput.Limit and Offset.
	maxRankedKeywordsLimit  = 100
	maxRankedKeywordsOffset = 1000

	minCompetitorKeywords   = 1
	maxCompetitorKeywords   = 100
	maxCompetitorKwRunes    = 120
	maxExcludeDomains       = 50
	defaultCompetitorsLimit = 50
	maxCompetitorsLimit     = 100
	maxCompetitorsOffset    = 1000

	minSERPQueries         = 1
	maxSERPQueries         = 10
	maxSERPKeywordRunes    = 255
	maxSERPLocationRunes   = 200
	serpReadsCacheVersion  = 1
	serpStatusCompleted    = "completed"
	serpStatusProcessing   = "processing"
	serpStatusFailed       = "failed"
	serpDeviceDesktop      = "desktop"
	serpDeviceMobile       = "mobile"
	dfsLabsDomainOverview  = "/v3/dataforseo_labs/google/domain_rank_overview/live"
	dfsLabsRankedKeywords  = "/v3/dataforseo_labs/google/ranked_keywords/live"
	dfsLabsRelevantPages   = "/v3/dataforseo_labs/google/relevant_pages/live"
	dfsLabsSERPCompetitors = "/v3/dataforseo_labs/google/serp_competitors/live"
)

// ProjectGetter validates active workspace project ownership before cache, budget, or upstream calls.
type ProjectGetter interface {
	Get(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error)
}

// SERPBatchReader delegates multi-query 3-read SERP RRF collection to keywords.Service.ReadMergedSERPs.
type SERPBatchReader interface {
	ReadMergedSERPs(ctx context.Context, projectID uuid.UUID, queries []string, opts keywords.SerpReadOptions) (map[string]keywords.SerpReadOutcome, error)
}

// ServiceOptions configures a Domain Competitive Intelligence Service instance.
type ServiceOptions struct {
	DFS         *external.DataForSEOClient
	BudgetGuard *external.BudgetGuard
	Cache       *filecache.Store
	Projects    ProjectGetter
	Keywords    SERPBatchReader
	Locations   *keywords.LocationCatalog
	Logger      *slog.Logger
	Now         func() time.Time
}

// Service orchestrates the 5 DataForSEO Labs competitive intelligence operations
// (domain overview, ranked keywords, suggested keywords, relevant pages, SERP competitors)
// over 12-hour filecache namespaces plus fault-isolated multi-query SERP delegation.
type Service struct {
	dfs       *external.DataForSEOClient
	guard     *external.BudgetGuard
	cache     *filecache.Store
	projects  ProjectGetter
	keywords  SERPBatchReader
	locations *keywords.LocationCatalog
	logger    *slog.Logger
	now       func() time.Time
}

// NewService constructs a Domain Competitive Intelligence Service from opts.
func NewService(opts ServiceOptions) *Service {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	locations := opts.Locations
	if locations == nil && opts.DFS != nil {
		locations = keywords.NewLocationCatalog(opts.DFS, opts.Cache)
	}
	return &Service{
		dfs:       opts.DFS,
		guard:     opts.BudgetGuard,
		cache:     opts.Cache,
		projects:  opts.Projects,
		keywords:  opts.Keywords,
		locations: locations,
		logger:    logger,
		now:       nowFn,
	}
}

// --- Input & Result Structs ---

// OverviewInput parameterizes GetOverview.
type OverviewInput struct {
	ProjectID         uuid.UUID `json:"project_id"`
	Domain            string    `json:"domain"`
	Scope             *Scope    `json:"scope,omitempty"`
	IncludeSubdomains *bool     `json:"include_subdomains,omitempty"`
	LocationCode      *int      `json:"location_code,omitempty"`
	LanguageCode      *string   `json:"language_code,omitempty"`
	EstimateOnly      bool      `json:"estimate_only,omitempty"`
	MaxCostUSD        *float64  `json:"max_cost_usd,omitempty"`
}

// DomainOverviewResult holds the 12h domain-level organic overview metrics with scope metadata.
type DomainOverviewResult struct {
	Domain          string    `json:"domain"`
	DisplayTarget   string    `json:"display_target"`
	Scope           Scope     `json:"scope"`
	DomainWide      bool      `json:"domain_wide"`
	OrganicTraffic  *int64    `json:"organic_traffic"`
	OrganicKeywords *int64    `json:"organic_keywords"`
	HasData         bool      `json:"has_data"`
	FetchedAt       time.Time `json:"fetched_at"`
	CacheHit        bool      `json:"cache_hit"`
}

// RankedKeywordRow represents one ranked keyword record from DataForSEO Labs ranked_keywords/live.
type RankedKeywordRow struct {
	Keyword           string   `json:"keyword"`
	ItemType          string   `json:"item_type"`
	Rank              *int     `json:"rank"`
	URL               string   `json:"url"`
	RelativeURL       string   `json:"relative_url"`
	Title             string   `json:"title"`
	SearchVolume      *int     `json:"search_volume"`
	CPC               *float64 `json:"cpc"`
	Competition       *float64 `json:"competition"`
	KeywordDifficulty *int     `json:"keyword_difficulty"`
	Intent            string   `json:"intent"`
	Traffic           *float64 `json:"traffic"`
}

// RankedKeywordsInput parameterizes GetRankedKeywords.
type RankedKeywordsInput struct {
	ProjectID    uuid.UUID            `json:"project_id"`
	Domain       string               `json:"domain"`
	Scope        *Scope               `json:"scope,omitempty"`
	LocationCode *int                 `json:"location_code,omitempty"`
	LanguageCode *string              `json:"language_code,omitempty"`
	ItemTypes    []string             `json:"item_types,omitempty"`
	Page         int                  `json:"page,omitempty"`
	PageSize     int                  `json:"page_size,omitempty"`
	SortMode     string               `json:"sort_mode,omitempty"`
	SortOrder    string               `json:"sort_order,omitempty"`
	Filters      RankedKeywordsFilter `json:"filters,omitempty"`
	Search       string               `json:"search,omitempty"`
	EstimateOnly bool                 `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64             `json:"max_cost_usd,omitempty"`
	// Limit (1..100) and Offset (0..1000) select arbitrary offset pagination.
	// When either is set they bypass Page/PageSize and enter the cache key.
	Limit             *int  `json:"limit,omitempty"`
	Offset            *int  `json:"offset,omitempty"`
	IncludeSubdomains *bool `json:"include_subdomains,omitempty"`
}

// RankedKeywordsPage is one paginated response from DataForSEO Labs ranked_keywords/live.
type RankedKeywordsPage struct {
	Domain        string             `json:"domain"`
	DisplayTarget string             `json:"display_target"`
	Scope         Scope              `json:"scope"`
	Page          int                `json:"page"`
	PageSize      int                `json:"page_size"`
	TotalCount    *int64             `json:"total_count"`
	HasMore       bool               `json:"has_more"`
	Keywords      []RankedKeywordRow `json:"keywords"`
	FetchedAt     time.Time          `json:"fetched_at"`
	CacheHit      bool               `json:"cache_hit"`
	// Limit and Offset echo the effective offset pagination; they are set
	// only when the request used RankedKeywordsInput.Limit or Offset.
	Limit  int `json:"limit,omitempty"`
	Offset int `json:"offset,omitempty"`
}

// SuggestedKeywordRow represents one top-100 organic keyword suggestion for a domain target.
type SuggestedKeywordRow struct {
	Keyword           string   `json:"keyword"`
	Rank              *int     `json:"rank"`
	URL               string   `json:"url"`
	RelativeURL       string   `json:"relative_url"`
	SearchVolume      *int     `json:"search_volume"`
	CPC               *float64 `json:"cpc"`
	Competition       *float64 `json:"competition"`
	KeywordDifficulty *int     `json:"keyword_difficulty"`
	Intent            string   `json:"intent"`
	Traffic           *float64 `json:"traffic"`
}

// SuggestedKeywordsInput parameterizes GetSuggestedKeywords.
type SuggestedKeywordsInput struct {
	ProjectID         uuid.UUID `json:"project_id"`
	Domain            string    `json:"domain"`
	Scope             *Scope    `json:"scope,omitempty"`
	IncludeSubdomains *bool     `json:"include_subdomains,omitempty"`
	LocationCode      *int      `json:"location_code,omitempty"`
	LanguageCode      *string   `json:"language_code,omitempty"`
	EstimateOnly      bool      `json:"estimate_only,omitempty"`
	MaxCostUSD        *float64  `json:"max_cost_usd,omitempty"`
}

// SuggestedKeywordsResult holds the top-100 organic keywords ranked by estimated traffic.
type SuggestedKeywordsResult struct {
	Domain        string                `json:"domain"`
	DisplayTarget string                `json:"display_target"`
	Scope         Scope                 `json:"scope"`
	Keywords      []SuggestedKeywordRow `json:"keywords"`
	FetchedAt     time.Time             `json:"fetched_at"`
	CacheHit      bool                  `json:"cache_hit"`
}

// RelevantPageRow represents one top organic page from DataForSEO Labs relevant_pages/live.
type RelevantPageRow struct {
	Page           string `json:"page"`
	RelativePath   string `json:"relative_path"`
	OrganicTraffic *int64 `json:"organic_traffic"`
	Keywords       *int64 `json:"keywords"`
}

// RelevantPagesInput parameterizes GetRelevantPages.
type RelevantPagesInput struct {
	ProjectID    uuid.UUID           `json:"project_id"`
	Domain       string              `json:"domain"`
	Scope        *Scope              `json:"scope,omitempty"`
	LocationCode *int                `json:"location_code,omitempty"`
	LanguageCode *string             `json:"language_code,omitempty"`
	Page         int                 `json:"page,omitempty"`
	PageSize     int                 `json:"page_size,omitempty"`
	SortMode     string              `json:"sort_mode,omitempty"`
	SortOrder    string              `json:"sort_order,omitempty"`
	Filters      RelevantPagesFilter `json:"filters,omitempty"`
	Search       string              `json:"search,omitempty"`
	EstimateOnly bool                `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64            `json:"max_cost_usd,omitempty"`
}

// RelevantPagesPage is one paginated response from DataForSEO Labs relevant_pages/live.
type RelevantPagesPage struct {
	Domain        string            `json:"domain"`
	DisplayTarget string            `json:"display_target"`
	Scope         Scope             `json:"scope"`
	Page          int               `json:"page"`
	PageSize      int               `json:"page_size"`
	TotalCount    *int64            `json:"total_count"`
	HasMore       bool              `json:"has_more"`
	Pages         []RelevantPageRow `json:"pages"`
	FetchedAt     time.Time         `json:"fetched_at"`
	CacheHit      bool              `json:"cache_hit"`
}

// SerpCompetitorRow represents one competing domain discovered across a keyword set.
type SerpCompetitorRow struct {
	Domain            string   `json:"domain"`
	KeywordsCount     *int     `json:"keywords_count"`
	AvgPosition       *float64 `json:"avg_position"`
	MedianPosition    *float64 `json:"median_position"`
	Rating            *int     `json:"rating"`
	Visibility        *float64 `json:"visibility"`
	ETV               *float64 `json:"etv"`
	RelevantSerpItems *int     `json:"relevant_serp_items"`
}

// FindSerpCompetitorsInput parameterizes FindSerpCompetitors.
type FindSerpCompetitorsInput struct {
	ProjectID         uuid.UUID `json:"project_id"`
	Keywords          []string  `json:"keywords"`
	LocationCode      *int      `json:"location_code,omitempty"`
	LanguageCode      *string   `json:"language_code,omitempty"`
	ItemTypes         []string  `json:"item_types,omitempty"`
	IncludeSubdomains *bool     `json:"include_subdomains,omitempty"`
	ExcludeDomains    []string  `json:"exclude_domains,omitempty"`
	SortBy            string    `json:"sort_by,omitempty"`
	Limit             int       `json:"limit,omitempty"`
	Offset            int       `json:"offset,omitempty"`
	EstimateOnly      bool      `json:"estimate_only,omitempty"`
	MaxCostUSD        *float64  `json:"max_cost_usd,omitempty"`
}

// SerpCompetitorsResult holds post-filtered and sorted SERP competitors.
type SerpCompetitorsResult struct {
	Competitors []SerpCompetitorRow `json:"competitors"`
	CacheHit    bool                `json:"cache_hit"`
}

// SERPQueryInput configures one query inside a GetSERPResults batch.
type SERPQueryInput struct {
	Keyword      string  `json:"keyword"`
	LocationCode *int    `json:"location_code,omitempty"`
	LocationName string  `json:"location_name,omitempty"`
	LanguageCode *string `json:"language_code,omitempty"`
	Device       string  `json:"device,omitempty"`
}

// GetSERPResultsInput parameterizes GetSERPResults.
type GetSERPResultsInput struct {
	ProjectID    uuid.UUID        `json:"project_id"`
	Queries      []SERPQueryInput `json:"queries"`
	Depth        int              `json:"depth,omitempty"`
	FinalURLs    bool             `json:"final_urls,omitempty"`
	EstimateOnly bool             `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64         `json:"max_cost_usd,omitempty"`
}

// SERPResultRow represents one merged organic result or SERP feature row.
type SERPResultRow struct {
	Type         string  `json:"type"`
	Rank         *int    `json:"rank"`
	BestPosition int     `json:"best_position"`
	SeenIn       int     `json:"seen_in"`
	Title        string  `json:"title"`
	URL          string  `json:"url"`
	Domain       *string `json:"domain"`
	Description  string  `json:"description"`
}

// SERPQueryResult represents the isolated outcome of one query in a GetSERPResults batch.
type SERPQueryResult struct {
	Status       string          `json:"status"`
	OK           bool            `json:"ok"`
	Keyword      string          `json:"keyword"`
	Depth        int             `json:"depth"`
	Device       string          `json:"device"`
	LocationCode int             `json:"location_code"`
	LocationName string          `json:"location_name,omitempty"`
	LanguageCode string          `json:"language_code"`
	Items        []SERPResultRow `json:"items"`
	Reason       string          `json:"reason,omitempty"`
	Error        string          `json:"error,omitempty"`
	CacheHit     bool            `json:"cache_hit"`
}

// SERPResultsBatch holds per-query SERP outcomes in exact input order.
type SERPResultsBatch struct {
	Results []SERPQueryResult `json:"results"`
}

// --- Public Service Methods ---

type cachedOverviewPayload struct {
	Domain          string    `json:"domain"`
	OrganicTraffic  *int64    `json:"organic_traffic"`
	OrganicKeywords *int64    `json:"organic_keywords"`
	HasData         bool      `json:"has_data"`
	FetchedAt       time.Time `json:"fetched_at"`
}

// GetOverview fetches 12-hour hostname-shared domain_rank_overview metrics,
// setting domain_wide=true on narrow scopes and caching ONLY populated responses (organic_keywords > 0).
func (s *Service) GetOverview(ctx context.Context, in OverviewInput) (DomainOverviewResult, error) {
	ctx, proj, err := s.validateProject(ctx, in.ProjectID)
	if err != nil {
		return DomainOverviewResult{}, err
	}
	target, err := ParseResearchTarget(in.Domain, in.Scope, in.IncludeSubdomains)
	if err != nil {
		return DomainOverviewResult{}, err
	}
	locCode, langCode, err := resolveAndAssertLabsMarket(in.LocationCode, in.LanguageCode, proj)
	if err != nil {
		return DomainOverviewResult{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, proj.ID, in.EstimateOnly, in.MaxCostUSD)

	key, err := marshalCacheKey(map[string]any{
		"project_id":    proj.ID.String(),
		"hostname":      target.Hostname,
		"location_code": locCode,
		"language_code": langCode,
	})
	if err != nil {
		return DomainOverviewResult{}, err
	}

	var cached cachedOverviewPayload
	if s.readCache(CacheNamespaceOverview, key, &cached) {
		if isEstimateOnly {
			return DomainOverviewResult{}, s.checkBudget(callCtx, string(external.OperationLabsDomainRankOverview), 0)
		}
		return DomainOverviewResult{
			Domain:          target.Hostname,
			DisplayTarget:   target.DisplayTarget,
			Scope:           target.Scope,
			DomainWide:      target.Scope != ScopeSubdomains,
			OrganicTraffic:  cloneInt64Ptr(cached.OrganicTraffic),
			OrganicKeywords: cloneInt64Ptr(cached.OrganicKeywords),
			HasData:         cached.HasData,
			FetchedAt:       cached.FetchedAt,
			CacheHit:        true,
		}, nil
	}

	estUSD, err := external.EstimateCostUSD(external.OperationLabsDomainRankOverview, external.EstimateInput{})
	if err != nil {
		return DomainOverviewResult{}, err
	}
	if err := s.checkBudget(callCtx, string(external.OperationLabsDomainRankOverview), estUSD); err != nil {
		return DomainOverviewResult{}, err
	}
	if s.dfs == nil {
		return DomainOverviewResult{}, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	taskReq := map[string]any{
		"target":        target.Hostname,
		"location_code": locCode,
		"language_code": langCode,
		"limit":         1,
	}

	var (
		organicTraffic  *int64
		organicKeywords *int64
	)
	_, err = s.dfs.DoPaid(callCtx, external.PaidCallRequest{
		Product:       external.ProductLabs,
		Operation:     external.OperationLabsDomainRankOverview,
		Method:        http.MethodPost,
		Path:          dfsLabsDomainOverview,
		Body:          []map[string]any{taskReq},
		EstimateInput: external.EstimateInput{},
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		organicTraffic, organicKeywords, dErr = decodeOverviewTask(task)
		return dErr
	})
	if err != nil {
		return DomainOverviewResult{}, err
	}

	hasData := organicKeywords != nil && *organicKeywords > 0
	fetchedAt := s.nowUTC()

	if hasData {
		s.writeCache(CacheNamespaceOverview, key, cachedOverviewPayload{
			Domain:          target.Hostname,
			OrganicTraffic:  cloneInt64Ptr(organicTraffic),
			OrganicKeywords: cloneInt64Ptr(organicKeywords),
			HasData:         true,
			FetchedAt:       fetchedAt,
		})
	}

	return DomainOverviewResult{
		Domain:          target.Hostname,
		DisplayTarget:   target.DisplayTarget,
		Scope:           target.Scope,
		DomainWide:      target.Scope != ScopeSubdomains,
		OrganicTraffic:  organicTraffic,
		OrganicKeywords: organicKeywords,
		HasData:         hasData,
		FetchedAt:       fetchedAt,
		CacheHit:        false,
	}, nil
}

// GetRankedKeywords fetches a scoped, filtered, paginated page of ranked keywords
// from DataForSEO Labs ranked_keywords/live under the 8-condition filter cap.
func (s *Service) GetRankedKeywords(ctx context.Context, in RankedKeywordsInput) (RankedKeywordsPage, error) {
	ctx, proj, err := s.validateProject(ctx, in.ProjectID)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	target, err := ParseResearchTarget(in.Domain, in.Scope, in.IncludeSubdomains)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	locCode, langCode, err := resolveAndAssertLabsMarket(in.LocationCode, in.LanguageCode, proj)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	itemTypes, sortedItemTypes, err := resolveRankedKeywordItemTypes(in.ItemTypes)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	offsetMode := in.Limit != nil || in.Offset != nil
	var page, pageSize, offset int
	if offsetMode {
		pageSize, offset, err = resolveLimitOffset(in.Limit, in.Offset)
	} else {
		page, pageSize, offset, err = resolvePagination(in.Page, in.PageSize)
	}
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	canonicalSort, dfsSort, err := resolveRankedKeywordsSortMode(in.SortMode)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	defaultOrder := "desc"
	if canonicalSort == "rank" {
		defaultOrder = "asc"
	}
	sortOrder, err := resolveSortOrder(in.SortOrder, defaultOrder)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	filterAST, _, err := BuildRankedKeywordsFilter(target, in.Filters, in.Search)
	if err != nil {
		return RankedKeywordsPage{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, proj.ID, in.EstimateOnly, in.MaxCostUSD)
	cleanSearch := strings.TrimSpace(domain.SanitizeNUL(in.Search))

	keyFields := map[string]any{
		"project_id":    proj.ID.String(),
		"hostname":      target.Hostname,
		"scope":         string(target.Scope),
		"path":          target.Path,
		"location_code": locCode,
		"language_code": langCode,
		"item_types":    sortedItemTypes,
		"page":          page,
		"page_size":     pageSize,
		"sort":          canonicalSort,
		"order":         sortOrder,
		"filters":       filterAST,
		"search":        cleanSearch,
	}
	if offsetMode {
		// Offset pagination swaps page/page_size for limit/offset so it can
		// never read or overwrite a UI Page/PageSize entry.
		delete(keyFields, "page")
		delete(keyFields, "page_size")
		keyFields["limit"] = pageSize
		keyFields["offset"] = offset
	}
	key, err := marshalCacheKey(keyFields)
	if err != nil {
		return RankedKeywordsPage{}, err
	}

	var cached RankedKeywordsPage
	if s.readCache(CacheNamespaceKeywords, key, &cached) {
		if isEstimateOnly {
			return RankedKeywordsPage{}, s.checkBudget(callCtx, string(external.OperationLabsRankedKeywords), 0)
		}
		if cached.Keywords == nil {
			cached.Keywords = []RankedKeywordRow{}
		}
		cached.CacheHit = true
		return cached, nil
	}

	estInput := external.EstimateInput{Rows: pageSize}
	estUSD, err := external.EstimateCostUSD(external.OperationLabsRankedKeywords, estInput)
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	if err := s.checkBudget(callCtx, string(external.OperationLabsRankedKeywords), estUSD); err != nil {
		return RankedKeywordsPage{}, err
	}
	if s.dfs == nil {
		return RankedKeywordsPage{}, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	taskReq := map[string]any{
		"target":        target.Hostname,
		"location_code": locCode,
		"language_code": langCode,
		"item_types":    itemTypes,
		"limit":         pageSize,
		"offset":        offset,
		"order_by":      []string{dfsSort + "," + sortOrder},
	}
	if filterAST != nil {
		taskReq["filters"] = filterAST
	}

	var (
		rows       []RankedKeywordRow
		totalCount *int64
	)
	_, err = s.dfs.DoPaid(callCtx, external.PaidCallRequest{
		Product:       external.ProductLabs,
		Operation:     external.OperationLabsRankedKeywords,
		Method:        http.MethodPost,
		Path:          dfsLabsRankedKeywords,
		Body:          []map[string]any{taskReq},
		EstimateInput: estInput,
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rows, totalCount, dErr = decodeRankedKeywordsTask(task)
		return dErr
	})
	if err != nil {
		return RankedKeywordsPage{}, err
	}
	if rows == nil {
		rows = []RankedKeywordRow{}
	}

	res := RankedKeywordsPage{
		Domain:        target.Hostname,
		DisplayTarget: target.DisplayTarget,
		Scope:         target.Scope,
		Page:          page,
		PageSize:      pageSize,
		TotalCount:    totalCount,
		HasMore:       computeHasMore(offset, len(rows), pageSize, totalCount),
		Keywords:      rows,
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	if offsetMode {
		res.PageSize = 0
		res.Limit, res.Offset = pageSize, offset
	}
	s.writeCache(CacheNamespaceKeywords, key, res)
	return res, nil
}

// GetSuggestedKeywords fetches top 100 organic ranked keywords ordered by estimated traffic (etv,desc)
// and caches the result for 12 hours under domain-suggestions.
func (s *Service) GetSuggestedKeywords(ctx context.Context, in SuggestedKeywordsInput) (SuggestedKeywordsResult, error) {
	ctx, proj, err := s.validateProject(ctx, in.ProjectID)
	if err != nil {
		return SuggestedKeywordsResult{}, err
	}
	target, err := ParseResearchTarget(in.Domain, in.Scope, in.IncludeSubdomains)
	if err != nil {
		return SuggestedKeywordsResult{}, err
	}
	locCode, langCode, err := resolveAndAssertLabsMarket(in.LocationCode, in.LanguageCode, proj)
	if err != nil {
		return SuggestedKeywordsResult{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, proj.ID, in.EstimateOnly, in.MaxCostUSD)

	key, err := marshalCacheKey(map[string]any{
		"project_id":    proj.ID.String(),
		"hostname":      target.Hostname,
		"scope":         string(target.Scope),
		"path":          target.Path,
		"location_code": locCode,
		"language_code": langCode,
	})
	if err != nil {
		return SuggestedKeywordsResult{}, err
	}

	var cached SuggestedKeywordsResult
	if s.readCache(CacheNamespaceSuggestions, key, &cached) {
		if isEstimateOnly {
			return SuggestedKeywordsResult{}, s.checkBudget(callCtx, string(external.OperationLabsRankedKeywords), 0)
		}
		if cached.Keywords == nil {
			cached.Keywords = []SuggestedKeywordRow{}
		}
		cached.CacheHit = true
		return cached, nil
	}

	scopeFilter := BuildRankedKeywordsScopeFilter(target)
	estInput := external.EstimateInput{Rows: suggestedKeywordsLimit}
	estUSD, err := external.EstimateCostUSD(external.OperationLabsRankedKeywords, estInput)
	if err != nil {
		return SuggestedKeywordsResult{}, err
	}
	if err := s.checkBudget(callCtx, string(external.OperationLabsRankedKeywords), estUSD); err != nil {
		return SuggestedKeywordsResult{}, err
	}
	if s.dfs == nil {
		return SuggestedKeywordsResult{}, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	taskReq := map[string]any{
		"target":        target.Hostname,
		"location_code": locCode,
		"language_code": langCode,
		"item_types":    []string{"organic"},
		"limit":         suggestedKeywordsLimit,
		"offset":        0,
		"order_by":      []string{fieldSerpETV + ",desc"},
	}
	if len(scopeFilter) > 0 {
		taskReq["filters"] = scopeFilter
	}

	var rawRows []RankedKeywordRow
	_, err = s.dfs.DoPaid(callCtx, external.PaidCallRequest{
		Product:       external.ProductLabs,
		Operation:     external.OperationLabsRankedKeywords,
		Method:        http.MethodPost,
		Path:          dfsLabsRankedKeywords,
		Body:          []map[string]any{taskReq},
		EstimateInput: estInput,
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rawRows, _, dErr = decodeRankedKeywordsTask(task)
		return dErr
	})
	if err != nil {
		return SuggestedKeywordsResult{}, err
	}

	rows := make([]SuggestedKeywordRow, 0, len(rawRows))
	for _, r := range rawRows {
		rows = append(rows, SuggestedKeywordRow{
			Keyword:           r.Keyword,
			Rank:              cloneIntPtr(r.Rank),
			URL:               r.URL,
			RelativeURL:       r.RelativeURL,
			SearchVolume:      cloneIntPtr(r.SearchVolume),
			CPC:               cloneFloat64Ptr(r.CPC),
			Competition:       cloneFloat64Ptr(r.Competition),
			KeywordDifficulty: cloneIntPtr(r.KeywordDifficulty),
			Intent:            r.Intent,
			Traffic:           cloneFloat64Ptr(r.Traffic),
		})
	}

	res := SuggestedKeywordsResult{
		Domain:        target.Hostname,
		DisplayTarget: target.DisplayTarget,
		Scope:         target.Scope,
		Keywords:      rows,
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	s.writeCache(CacheNamespaceSuggestions, key, res)
	return res, nil
}

// GetRelevantPages fetches a scoped, like-only filtered, paginated page of top organic pages
// from DataForSEO Labs relevant_pages/live under the 8-condition filter cap.
func (s *Service) GetRelevantPages(ctx context.Context, in RelevantPagesInput) (RelevantPagesPage, error) {
	ctx, proj, err := s.validateProject(ctx, in.ProjectID)
	if err != nil {
		return RelevantPagesPage{}, err
	}
	target, err := ParseResearchTarget(in.Domain, in.Scope, nil)
	if err != nil {
		return RelevantPagesPage{}, err
	}
	locCode, langCode, err := resolveAndAssertLabsMarket(in.LocationCode, in.LanguageCode, proj)
	if err != nil {
		return RelevantPagesPage{}, err
	}
	page, pageSize, offset, err := resolvePagination(in.Page, in.PageSize)
	if err != nil {
		return RelevantPagesPage{}, err
	}
	canonicalSort, dfsSort, err := resolveRelevantPagesSortMode(in.SortMode)
	if err != nil {
		return RelevantPagesPage{}, err
	}
	sortOrder, err := resolveSortOrder(in.SortOrder, "desc")
	if err != nil {
		return RelevantPagesPage{}, err
	}
	filterAST, _, err := BuildRelevantPagesFilter(target, in.Filters, in.Search)
	if err != nil {
		return RelevantPagesPage{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, proj.ID, in.EstimateOnly, in.MaxCostUSD)
	cleanSearch := strings.TrimSpace(domain.SanitizeNUL(in.Search))

	key, err := marshalCacheKey(map[string]any{
		"project_id":    proj.ID.String(),
		"hostname":      target.Hostname,
		"scope":         string(target.Scope),
		"path":          target.Path,
		"location_code": locCode,
		"language_code": langCode,
		"page":          page,
		"page_size":     pageSize,
		"sort":          canonicalSort,
		"order":         sortOrder,
		"filters":       filterAST,
		"search":        cleanSearch,
	})
	if err != nil {
		return RelevantPagesPage{}, err
	}

	var cached RelevantPagesPage
	if s.readCache(CacheNamespacePages, key, &cached) {
		if isEstimateOnly {
			return RelevantPagesPage{}, s.checkBudget(callCtx, string(external.OperationLabsRelevantPages), 0)
		}
		if cached.Pages == nil {
			cached.Pages = []RelevantPageRow{}
		}
		cached.CacheHit = true
		return cached, nil
	}

	estInput := external.EstimateInput{Rows: pageSize}
	estUSD, err := external.EstimateCostUSD(external.OperationLabsRelevantPages, estInput)
	if err != nil {
		return RelevantPagesPage{}, err
	}
	if err := s.checkBudget(callCtx, string(external.OperationLabsRelevantPages), estUSD); err != nil {
		return RelevantPagesPage{}, err
	}
	if s.dfs == nil {
		return RelevantPagesPage{}, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	taskReq := map[string]any{
		"target":        target.Hostname,
		"location_code": locCode,
		"language_code": langCode,
		"limit":         pageSize,
		"offset":        offset,
		"order_by":      []string{dfsSort + "," + sortOrder},
	}
	if filterAST != nil {
		taskReq["filters"] = filterAST
	}

	var (
		pages      []RelevantPageRow
		totalCount *int64
	)
	_, err = s.dfs.DoPaid(callCtx, external.PaidCallRequest{
		Product:       external.ProductLabs,
		Operation:     external.OperationLabsRelevantPages,
		Method:        http.MethodPost,
		Path:          dfsLabsRelevantPages,
		Body:          []map[string]any{taskReq},
		EstimateInput: estInput,
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		pages, totalCount, dErr = decodeRelevantPagesTask(task)
		return dErr
	})
	if err != nil {
		return RelevantPagesPage{}, err
	}
	if pages == nil {
		pages = []RelevantPageRow{}
	}

	res := RelevantPagesPage{
		Domain:        target.Hostname,
		DisplayTarget: target.DisplayTarget,
		Scope:         target.Scope,
		Page:          page,
		PageSize:      pageSize,
		TotalCount:    totalCount,
		HasMore:       computeHasMore(offset, len(pages), pageSize, totalCount),
		Pages:         pages,
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	s.writeCache(CacheNamespacePages, key, res)
	return res, nil
}

type cachedCompetitorsPayload struct {
	Rows []SerpCompetitorRow `json:"rows"`
}

// FindSerpCompetitors identifies domains competing across 1..100 keywords from DataForSEO Labs
// serp_competitors/live, caching raw rows for 12h and applying exclude_domains and sort_by locally.
func (s *Service) FindSerpCompetitors(ctx context.Context, in FindSerpCompetitorsInput) (SerpCompetitorsResult, error) {
	ctx, proj, err := s.validateProject(ctx, in.ProjectID)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	locCode, langCode, err := resolveAndAssertLabsMarket(in.LocationCode, in.LanguageCode, proj)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	reqKeywords, sortedKeywords, err := normalizeCompetitorKeywords(in.Keywords)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	itemTypes, sortedItemTypes, err := resolveCompetitorItemTypes(in.ItemTypes)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	includeSubdomains := true
	if in.IncludeSubdomains != nil {
		includeSubdomains = *in.IncludeSubdomains
	}
	excludeDomains, err := normalizeExcludeDomains(in.ExcludeDomains)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	sortBy, err := resolveCompetitorsSortBy(in.SortBy)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	limit, offset, err := resolveCompetitorsPagination(in.Limit, in.Offset)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, proj.ID, in.EstimateOnly, in.MaxCostUSD)

	key, err := marshalCacheKey(map[string]any{
		"project_id":         proj.ID.String(),
		"sorted_keywords":    sortedKeywords,
		"location_code":      locCode,
		"language_code":      langCode,
		"item_types":         sortedItemTypes,
		"include_subdomains": includeSubdomains,
		"limit":              limit,
		"offset":             offset,
	})
	if err != nil {
		return SerpCompetitorsResult{}, err
	}

	var cached cachedCompetitorsPayload
	if s.readCache(CacheNamespaceCompetitors, key, &cached) {
		if isEstimateOnly {
			return SerpCompetitorsResult{}, s.checkBudget(callCtx, string(external.OperationLabsSERPCompetitors), 0)
		}
		return SerpCompetitorsResult{
			Competitors: filterAndSortCompetitors(cached.Rows, excludeDomains, sortBy),
			CacheHit:    true,
		}, nil
	}

	estInput := external.EstimateInput{Rows: limit}
	estUSD, err := external.EstimateCostUSD(external.OperationLabsSERPCompetitors, estInput)
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	if err := s.checkBudget(callCtx, string(external.OperationLabsSERPCompetitors), estUSD); err != nil {
		return SerpCompetitorsResult{}, err
	}
	if s.dfs == nil {
		return SerpCompetitorsResult{}, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}

	taskReq := map[string]any{
		"keywords":           reqKeywords,
		"location_code":      locCode,
		"language_code":      langCode,
		"item_types":         itemTypes,
		"include_subdomains": includeSubdomains,
		"limit":              limit,
		"offset":             offset,
	}

	var rawRows []SerpCompetitorRow
	_, err = s.dfs.DoPaid(callCtx, external.PaidCallRequest{
		Product:       external.ProductLabs,
		Operation:     external.OperationLabsSERPCompetitors,
		Method:        http.MethodPost,
		Path:          dfsLabsSERPCompetitors,
		Body:          []map[string]any{taskReq},
		EstimateInput: estInput,
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rawRows, dErr = decodeSerpCompetitorsTask(task)
		return dErr
	})
	if err != nil {
		return SerpCompetitorsResult{}, err
	}
	if rawRows == nil {
		rawRows = []SerpCompetitorRow{}
	}

	s.writeCache(CacheNamespaceCompetitors, key, cachedCompetitorsPayload{Rows: rawRows})

	return SerpCompetitorsResult{
		Competitors: filterAndSortCompetitors(rawRows, excludeDomains, sortBy),
		CacheHit:    false,
	}, nil
}

type serpGroupKey struct {
	locationCode int
	languageCode string
	locationName string
	device       string
}

type serpGroup struct {
	key           serpGroupKey
	uniqueQueries []string
	seenQuery     map[string]struct{}
}

type resolvedSERPQuery struct {
	groupIdx     int
	keyword      string
	locationCode int
	languageCode string
	locationName string
	device       string
}

// GetSERPResults executes 1..10 SERP queries (allowing heterogeneous per-query markets and devices)
// by grouping by (locationCode, languageCode, locationName, device), pre-flighting one atomic
// BudgetGuard check across all cold-miss queries, and dispatching groups concurrently to
// keywords.Service.ReadMergedSERPs under a single shared 40s deadline.
func (s *Service) GetSERPResults(ctx context.Context, in GetSERPResultsInput) (SERPResultsBatch, error) {
	ctx, proj, err := s.validateProject(ctx, in.ProjectID)
	if err != nil {
		return SERPResultsBatch{}, err
	}
	if len(in.Queries) < minSERPQueries || len(in.Queries) > maxSERPQueries {
		return SERPResultsBatch{}, fmt.Errorf("%w: queries must contain between %d and %d items", domain.ErrValidation, minSERPQueries, maxSERPQueries)
	}
	depth, err := validateSERPDepth(in.Depth)
	if err != nil {
		return SERPResultsBatch{}, err
	}

	groups := make([]*serpGroup, 0, len(in.Queries))
	groupIndexByKey := make(map[serpGroupKey]int, len(in.Queries))
	resolvedQueries := make([]resolvedSERPQuery, len(in.Queries))

	for i, q := range in.Queries {
		kw := keywords.NormalizeKeyword(domain.SanitizeNUL(q.Keyword))
		if kw == "" {
			return SERPResultsBatch{}, fmt.Errorf("%w: queries[%d].keyword must not be empty", domain.ErrValidation, i)
		}
		if utf8.RuneCountInString(kw) > maxSERPKeywordRunes {
			return SERPResultsBatch{}, fmt.Errorf("%w: queries[%d].keyword exceeds %d characters", domain.ErrValidation, i, maxSERPKeywordRunes)
		}
		device, err := validateSERPDevice(q.Device)
		if err != nil {
			return SERPResultsBatch{}, err
		}
		locCode, langCode := keywords.ResolveMarket(q.LocationCode, q.LanguageCode, proj)
		if locCode <= 0 {
			return SERPResultsBatch{}, fmt.Errorf("%w: location_code must be positive, got %d", domain.ErrValidation, locCode)
		}
		if strings.TrimSpace(langCode) == "" || !projects.IsSupportedLanguageCode(langCode) {
			return SERPResultsBatch{}, fmt.Errorf("%w: unsupported language_code %q", domain.ErrValidation, langCode)
		}
		locationName := strings.TrimSpace(domain.SanitizeNUL(q.LocationName))
		if locationName != "" {
			if utf8.RuneCountInString(locationName) > maxSERPLocationRunes {
				return SERPResultsBatch{}, fmt.Errorf("%w: location_name exceeds %d characters", domain.ErrValidation, maxSERPLocationRunes)
			}
			if s.locations != nil {
				if _, err := s.locations.AssertLocalResearchLocation(ctx, locCode, locationName); err != nil {
					return SERPResultsBatch{}, err
				}
			}
		}

		gKey := serpGroupKey{
			locationCode: locCode,
			languageCode: langCode,
			locationName: locationName,
			device:       device,
		}
		gIdx, exists := groupIndexByKey[gKey]
		if !exists {
			gIdx = len(groups)
			groupIndexByKey[gKey] = gIdx
			groups = append(groups, &serpGroup{
				key:       gKey,
				seenQuery: make(map[string]struct{}),
			})
		}
		grp := groups[gIdx]
		if _, dup := grp.seenQuery[kw]; !dup {
			grp.seenQuery[kw] = struct{}{}
			grp.uniqueQueries = append(grp.uniqueQueries, kw)
		}

		resolvedQueries[i] = resolvedSERPQuery{
			groupIdx:     gIdx,
			keyword:      kw,
			locationCode: locCode,
			languageCode: langCode,
			locationName: locationName,
			device:       device,
		}
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, proj.ID, in.EstimateOnly, in.MaxCostUSD)
	effectiveMaxCost := external.CallOptionsFromContext(callCtx).MaxCostUSD

	// Homogeneous single-group batch: delegate directly to keywords.Service.ReadMergedSERPs.
	if len(groups) == 1 {
		if s.keywords == nil {
			return SERPResultsBatch{}, fmt.Errorf("%w: keywords SERP reader is not configured", domain.ErrExternalNotConfigured)
		}
		grp := groups[0]
		locCopy := grp.key.locationCode
		langCopy := grp.key.languageCode
		outcomes, err := s.keywords.ReadMergedSERPs(callCtx, proj.ID, grp.uniqueQueries, keywords.SerpReadOptions{
			LocationCode: &locCopy,
			LanguageCode: &langCopy,
			LocationName: grp.key.locationName,
			Depth:        depth,
			Device:       grp.key.device,
			FinalURLs:    in.FinalURLs,
			EstimateOnly: isEstimateOnly,
			MaxCostUSD:   cloneFloat64Ptr(effectiveMaxCost),
		})
		if err != nil {
			return SERPResultsBatch{}, err
		}

		results := make([]SERPQueryResult, len(resolvedQueries))
		for i, rq := range resolvedQueries {
			outcome, ok := outcomes[rq.keyword]
			if !ok {
				if len(resolvedQueries) == 1 {
					return SERPResultsBatch{}, fmt.Errorf("%w: missing SERP outcome for %q", domain.ErrExternalUnavailable, rq.keyword)
				}
				results[i] = failedSERPQueryResult(rq, depth, "SERP result unavailable")
				continue
			}
			if outcome.Err != nil {
				if len(resolvedQueries) == 1 {
					return SERPResultsBatch{}, outcome.Err
				}
				results[i] = failedSERPQueryResult(rq, depth, domain.UserMessage(outcome.Err))
				continue
			}
			results[i] = mapSERPReadOutcome(rq, depth, outcome)
		}
		return SERPResultsBatch{Results: results}, nil
	}

	// Heterogeneous multi-group batch (Decision D3):
	// 1. Inspect serp-reads Stage-2 and Stage-1 cache across all unique (group, keyword) pairs.
	var totalEstUSD float64
	for _, grp := range groups {
		for _, kw := range grp.uniqueQueries {
			cacheKey := buildSerpReadsCacheKey(
				proj.ID,
				kw,
				grp.key.locationCode,
				grp.key.languageCode,
				grp.key.locationName,
				depth,
				grp.key.device,
				in.FinalURLs,
			)
			if s.hasSerpReadsCacheOrReceipt(cacheKey) {
				continue
			}
			qEst, err := external.EstimateCostUSD(external.OperationSERPReadsTaskPost, external.EstimateInput{
				Keyword:   kw,
				Depth:     depth,
				FinalURLs: in.FinalURLs,
			})
			if err != nil {
				return SERPResultsBatch{}, err
			}
			totalEstUSD += qEst
		}
	}
	totalEstUSD = roundUSD(totalEstUSD)

	// 2. Single atomic upfront BudgetGuard check covering all cold-miss queries across all groups.
	if isEstimateOnly || totalEstUSD > 0 {
		if err := s.checkBudget(callCtx, string(external.OperationSERPReadsTaskPost), totalEstUSD); err != nil {
			return SERPResultsBatch{}, err
		}
	}
	if s.keywords == nil {
		return SERPResultsBatch{}, fmt.Errorf("%w: keywords SERP reader is not configured", domain.ErrExternalNotConfigured)
	}
	if err := ctx.Err(); err != nil {
		return SERPResultsBatch{}, err
	}

	// 3. Dispatch all groups concurrently so all groups share one 40s ReadCollectTimeout deadline.
	groupOutcomes := make([]map[string]keywords.SerpReadOutcome, len(groups))
	groupErrs := make([]error, len(groups))

	var wg sync.WaitGroup
	for idx, grp := range groups {
		wg.Add(1)
		go func(gIdx int, g *serpGroup) {
			defer wg.Done()
			groupCtx := scopedSubCallContext(callCtx, fmt.Sprintf("serp-group:%d", gIdx))
			locCopy := g.key.locationCode
			langCopy := g.key.languageCode
			outcomes, gErr := s.keywords.ReadMergedSERPs(groupCtx, proj.ID, g.uniqueQueries, keywords.SerpReadOptions{
				LocationCode: &locCopy,
				LanguageCode: &langCopy,
				LocationName: g.key.locationName,
				Depth:        depth,
				Device:       g.key.device,
				FinalURLs:    in.FinalURLs,
				EstimateOnly: false,
				MaxCostUSD:   cloneFloat64Ptr(effectiveMaxCost),
			})
			groupOutcomes[gIdx] = outcomes
			groupErrs[gIdx] = gErr
		}(idx, grp)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return SERPResultsBatch{}, err
	}

	// 4. Map outcomes back in exact input query order with per-query fault isolation.
	results := make([]SERPQueryResult, len(resolvedQueries))
	var (
		hasNonFatalResult bool
		firstFatalErr     error
	)

	for i, rq := range resolvedQueries {
		if gErr := groupErrs[rq.groupIdx]; gErr != nil {
			if firstFatalErr == nil && isFatalSERPError(gErr) {
				firstFatalErr = gErr
			}
			results[i] = failedSERPQueryResult(rq, depth, domain.UserMessage(gErr))
			continue
		}
		outcome, ok := groupOutcomes[rq.groupIdx][rq.keyword]
		if !ok {
			results[i] = failedSERPQueryResult(rq, depth, "SERP result unavailable")
			continue
		}
		if outcome.Err != nil {
			if firstFatalErr == nil && isFatalSERPError(outcome.Err) {
				firstFatalErr = outcome.Err
			}
			results[i] = failedSERPQueryResult(rq, depth, domain.UserMessage(outcome.Err))
			continue
		}
		hasNonFatalResult = true
		results[i] = mapSERPReadOutcome(rq, depth, outcome)
	}

	if !hasNonFatalResult && firstFatalErr != nil {
		return SERPResultsBatch{}, firstFatalErr
	}

	return SERPResultsBatch{Results: results}, nil
}

// --- Common Validation, Context, Cache & Market Helpers ---

func (s *Service) validateProject(ctx context.Context, projectID uuid.UUID) (context.Context, projects.Project, error) {
	if s == nil || s.projects == nil {
		return ctx, projects.Project{}, fmt.Errorf("%w: domainintel service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return ctx, projects.Project{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	proj, err := s.projects.Get(ctx, projectID, false)
	if err != nil {
		return ctx, projects.Project{}, err
	}
	return ctx, proj, nil
}

func resolveAndAssertLabsMarket(reqLoc *int, reqLang *string, proj projects.Project) (int, string, error) {
	locCode, langCode := keywords.ResolveLabsMarket(reqLoc, reqLang, proj)
	if err := keywords.AssertLabsLocationCode(locCode); err != nil {
		return 0, "", err
	}
	if err := keywords.AssertLanguageForLocation(locCode, langCode); err != nil {
		return 0, "", err
	}
	return locCode, langCode, nil
}

func (s *Service) buildCallContext(ctx context.Context, projectID uuid.UUID, estimateOnly bool, maxCostUSD *float64) (context.Context, bool) {
	callCtx := external.WithProjectID(ctx, projectID)
	if estimateOnly {
		callCtx = external.WithEstimateOnly(callCtx, true)
	}
	if maxCostUSD != nil {
		callCtx = external.WithMaxCostUSD(callCtx, *maxCostUSD)
	}
	isEstimateOnly := external.CallOptionsFromContext(callCtx).EstimateOnly
	return callCtx, isEstimateOnly
}

func (s *Service) checkBudget(ctx context.Context, operation string, estUSD float64) error {
	if s != nil && s.guard != nil {
		return s.guard.CheckBudget(ctx, operation, estUSD)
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

func (s *Service) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) readCache(namespace, key string, out any) bool {
	if s == nil || s.cache == nil {
		return false
	}
	hit, err := s.cache.Get(namespace, key, CacheSchemaVersion, out)
	if err != nil {
		s.logger.Warn("domainintel filecache read failed", "namespace", namespace, "error", err)
		return false
	}
	return hit
}

func (s *Service) writeCache(namespace, key string, payload any) {
	if s == nil || s.cache == nil {
		return
	}
	if err := s.cache.Set(namespace, key, CacheSchemaVersion, CacheTTL, payload); err != nil {
		s.logger.Warn("domainintel filecache write failed", "namespace", namespace, "error", err)
	}
}

func (s *Service) hasSerpReadsCacheOrReceipt(key string) bool {
	if s == nil || s.cache == nil {
		return false
	}
	var stage2 struct {
		Reads [][]keywords.SerpItem `json:"reads"`
	}
	if hit, err := s.cache.Get(keywords.SERPReadsCacheNamespace, key, serpReadsCacheVersion, &stage2); err == nil && hit {
		return true
	}
	var receipt struct {
		TaskIDs []string `json:"task_ids"`
	}
	if hit, err := s.cache.GetReceipt(keywords.SERPReadsCacheNamespace, key, serpReadsCacheVersion, &receipt); err == nil && hit {
		for _, rawID := range receipt.TaskIDs {
			if strings.TrimSpace(domain.SanitizeNUL(rawID)) != "" {
				return true
			}
		}
	}
	return false
}

// buildSerpReadsCacheKey matches keywords/serp_rrf.go:553-574 byte-for-byte.
func buildSerpReadsCacheKey(
	projectID uuid.UUID,
	keyword string,
	locationCode int,
	languageCode string,
	locationName string,
	depth int,
	device string,
	finalURLs bool,
) string {
	raw, _ := json.Marshal(map[string]any{
		"depth":         depth,
		"device":        device,
		"final_urls":    finalURLs,
		"keyword":       keyword,
		"language_code": languageCode,
		"location_code": locationCode,
		"location_name": locationName,
		"project_id":    projectID.String(),
	})
	return string(raw)
}

func marshalCacheKey(fields map[string]any) (string, error) {
	b, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("domainintel: marshal cache key: %w", err)
	}
	return string(b), nil
}

func scopedSubCallContext(ctx context.Context, suffix string) context.Context {
	opts := external.CallOptionsFromContext(ctx)
	if trimmed := strings.TrimSpace(opts.IdempotencyKey); trimmed != "" {
		return external.WithIdempotencyKey(ctx, trimmed+":"+suffix)
	}
	return ctx
}

func resolvePagination(page, pageSize int) (int, int, int, error) {
	if page < 0 || page > maxPageNumber {
		return 0, 0, 0, fmt.Errorf("%w: page must be between 1 and %d", domain.ErrValidation, maxPageNumber)
	}
	if page == 0 {
		page = 1
	}
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	switch pageSize {
	case 50, 100, 200:
	default:
		return 0, 0, 0, fmt.Errorf("%w: page_size must be one of 50, 100, 200 (got %d)", domain.ErrValidation, pageSize)
	}
	return page, pageSize, (page - 1) * pageSize, nil
}

// resolveLimitOffset validates RankedKeywordsInput offset pagination: limit
// 1..100 (default defaultPageSize) and offset 0..1000 (default 0).
func resolveLimitOffset(limit, offset *int) (int, int, error) {
	lim, off := defaultPageSize, 0
	if limit != nil {
		lim = *limit
	}
	if offset != nil {
		off = *offset
	}
	if lim < 1 || lim > maxRankedKeywordsLimit {
		return 0, 0, fmt.Errorf("%w: limit must be between 1 and %d (got %d)", domain.ErrValidation, maxRankedKeywordsLimit, lim)
	}
	if off < 0 || off > maxRankedKeywordsOffset {
		return 0, 0, fmt.Errorf("%w: offset must be between 0 and %d (got %d)", domain.ErrValidation, maxRankedKeywordsOffset, off)
	}
	return lim, off, nil
}

func resolveSortOrder(raw, defaultOrder string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if trimmed == "" {
		return defaultOrder, nil
	}
	switch trimmed {
	case "asc", "desc":
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported sort_order %q (allowed: asc, desc)", domain.ErrValidation, raw)
	}
}

func resolveRankedKeywordsSortMode(raw string) (canonical, dfsField string, err error) {
	trimmed := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if trimmed == "" {
		return "traffic", fieldSerpETV, nil
	}
	switch trimmed {
	case "rank":
		return "rank", fieldSerpRankAbsolute, nil
	case "traffic":
		return "traffic", fieldSerpETV, nil
	case "volume":
		return "volume", fieldSearchVolume, nil
	case "score":
		return "score", fieldKD, nil
	case "cpc":
		return "cpc", fieldCPC, nil
	default:
		return "", "", fmt.Errorf("%w: unsupported sort_mode %q (allowed: rank, traffic, volume, score, cpc)", domain.ErrValidation, raw)
	}
}

func resolveRelevantPagesSortMode(raw string) (canonical, dfsField string, err error) {
	trimmed := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if trimmed == "" {
		return "traffic", fieldPageOrganicETV, nil
	}
	switch trimmed {
	case "traffic":
		return "traffic", fieldPageOrganicETV, nil
	case "keywords":
		return "keywords", fieldPageOrganicCount, nil
	default:
		return "", "", fmt.Errorf("%w: unsupported sort_mode %q (allowed: traffic, keywords)", domain.ErrValidation, raw)
	}
}

func resolveRankedKeywordItemTypes(raw []string) (ordered, sorted []string, err error) {
	allowed := map[string]struct{}{
		"organic":               {},
		"paid":                  {},
		"featured_snippet":      {},
		"local_pack":            {},
		"ai_overview_reference": {},
	}
	if len(raw) == 0 {
		return []string{"organic"}, []string{"organic"}, nil
	}
	return normalizeItemTypes(raw, allowed, "organic, paid, featured_snippet, local_pack, ai_overview_reference")
}

func resolveCompetitorItemTypes(raw []string) (ordered, sorted []string, err error) {
	allowed := map[string]struct{}{
		"organic":          {},
		"paid":             {},
		"featured_snippet": {},
		"local_pack":       {},
	}
	if len(raw) == 0 {
		return []string{"organic", "local_pack"}, []string{"local_pack", "organic"}, nil
	}
	return normalizeItemTypes(raw, allowed, "organic, paid, featured_snippet, local_pack")
}

func normalizeItemTypes(raw []string, allowed map[string]struct{}, allowedLabel string) (ordered, sorted []string, err error) {
	seen := make(map[string]struct{}, len(raw))
	ordered = make([]string, 0, len(raw))
	for _, entry := range raw {
		clean := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(entry)))
		if _, ok := allowed[clean]; !ok {
			return nil, nil, fmt.Errorf("%w: unsupported item_type %q (allowed: %s)", domain.ErrValidation, entry, allowedLabel)
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		ordered = append(ordered, clean)
	}
	if len(ordered) == 0 {
		return nil, nil, fmt.Errorf("%w: item_types must not be empty", domain.ErrValidation)
	}
	sorted = slices.Clone(ordered)
	sort.Strings(sorted)
	return ordered, sorted, nil
}

func normalizeCompetitorKeywords(raw []string) (ordered, sorted []string, err error) {
	if len(raw) < minCompetitorKeywords || len(raw) > maxCompetitorKeywords {
		return nil, nil, fmt.Errorf("%w: keywords must contain between %d and %d items", domain.ErrValidation, minCompetitorKeywords, maxCompetitorKeywords)
	}
	seen := make(map[string]struct{}, len(raw))
	ordered = make([]string, 0, len(raw))
	for _, item := range raw {
		kw := keywords.NormalizeKeyword(domain.SanitizeNUL(item))
		if kw == "" {
			continue
		}
		if utf8.RuneCountInString(kw) > maxCompetitorKwRunes {
			return nil, nil, fmt.Errorf("%w: keyword exceeds maximum length of %d characters", domain.ErrValidation, maxCompetitorKwRunes)
		}
		if _, dup := seen[kw]; dup {
			continue
		}
		seen[kw] = struct{}{}
		ordered = append(ordered, kw)
	}
	if len(ordered) < minCompetitorKeywords || len(ordered) > maxCompetitorKeywords {
		return nil, nil, fmt.Errorf("%w: keywords must contain between %d and %d non-empty items", domain.ErrValidation, minCompetitorKeywords, maxCompetitorKeywords)
	}
	sorted = slices.Clone(ordered)
	sort.Strings(sorted)
	return ordered, sorted, nil
}

func normalizeExcludeDomains(raw []string) ([]string, error) {
	if len(raw) > maxExcludeDomains {
		return nil, fmt.Errorf("%w: exclude_domains exceeds maximum of %d items", domain.ErrValidation, maxExcludeDomains)
	}
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		clean := strings.TrimSpace(domain.SanitizeNUL(entry))
		if clean == "" {
			continue
		}
		out = append(out, clean)
	}
	return out, nil
}

func resolveCompetitorsSortBy(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if trimmed == "" {
		return "visibility", nil
	}
	switch trimmed {
	case "visibility", "traffic_estimate", "avg_position", "keyword_count":
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported sort_by %q (allowed: visibility, traffic_estimate, avg_position, keyword_count)", domain.ErrValidation, raw)
	}
}

func resolveCompetitorsPagination(limit, offset int) (int, int, error) {
	if limit < 0 || limit > maxCompetitorsLimit {
		return 0, 0, fmt.Errorf("%w: limit must be between 1 and %d", domain.ErrValidation, maxCompetitorsLimit)
	}
	if limit == 0 {
		limit = defaultCompetitorsLimit
	}
	if offset < 0 || offset > maxCompetitorsOffset {
		return 0, 0, fmt.Errorf("%w: offset must be between 0 and %d", domain.ErrValidation, maxCompetitorsOffset)
	}
	return limit, offset, nil
}

func validateSERPDepth(depth int) (int, error) {
	if depth == 0 {
		return keywords.SERPAnalysisDepth, nil
	}
	if depth < keywords.SERPAnalysisDepth || depth > keywords.SERPMaxDepth || depth%10 != 0 {
		return 0, fmt.Errorf("%w: depth must be between %d and %d in steps of 10", domain.ErrValidation, keywords.SERPAnalysisDepth, keywords.SERPMaxDepth)
	}
	return depth, nil
}

func validateSERPDevice(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	switch trimmed {
	case "", serpDeviceDesktop:
		return serpDeviceDesktop, nil
	case serpDeviceMobile:
		return serpDeviceMobile, nil
	default:
		return "", fmt.Errorf("%w: unsupported device %q (allowed: desktop, mobile)", domain.ErrValidation, raw)
	}
}

func isFatalSERPError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, domain.ErrExternalAuth) ||
		errors.Is(err, domain.ErrExternalBalance) ||
		errors.Is(err, domain.ErrExternalNotConfigured) ||
		errors.Is(err, domain.ErrBlockedTarget) ||
		errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrEstimateOnly) ||
		errors.Is(err, domain.ErrValidation) ||
		errors.Is(err, domain.ErrNotFound) ||
		errors.Is(err, domain.ErrUnknownLocation)
}

func failedSERPQueryResult(rq resolvedSERPQuery, depth int, errMsg string) SERPQueryResult {
	return SERPQueryResult{
		Status:       serpStatusFailed,
		OK:           false,
		Keyword:      rq.keyword,
		Depth:        depth,
		Device:       rq.device,
		LocationCode: rq.locationCode,
		LocationName: rq.locationName,
		LanguageCode: rq.languageCode,
		Items:        []SERPResultRow{},
		Error:        errMsg,
		CacheHit:     false,
	}
}

func mapSERPReadOutcome(rq resolvedSERPQuery, depth int, outcome keywords.SerpReadOutcome) SERPQueryResult {
	items := make([]SERPResultRow, 0, len(outcome.Items))
	for _, it := range outcome.Items {
		items = append(items, SERPResultRow{
			Type:         it.Type,
			Rank:         cloneIntPtr(it.Rank),
			BestPosition: it.BestPosition,
			SeenIn:       it.SeenIn,
			Title:        it.Title,
			URL:          it.URL,
			Domain:       cloneStrPtr(it.Domain),
			Description:  it.Description,
		})
	}
	effectiveDepth := outcome.Depth
	if effectiveDepth == 0 {
		effectiveDepth = depth
	}
	status := outcome.Status
	if status == "" {
		status = serpStatusCompleted
	}
	return SERPQueryResult{
		Status:       status,
		OK:           outcome.OK,
		Keyword:      rq.keyword,
		Depth:        effectiveDepth,
		Device:       rq.device,
		LocationCode: rq.locationCode,
		LocationName: rq.locationName,
		LanguageCode: rq.languageCode,
		Items:        items,
		Reason:       outcome.Reason,
		CacheHit:     outcome.CacheHit,
	}
}

func filterAndSortCompetitors(raw []SerpCompetitorRow, excludeDomains []string, sortBy string) []SerpCompetitorRow {
	out := make([]SerpCompetitorRow, 0, len(raw))
	for _, row := range raw {
		excluded := false
		for _, excl := range excludeDomains {
			if HostMatchesDomain(row.Domain, excl) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}
		out = append(out, cloneCompetitorRow(row))
	}

	slices.SortFunc(out, func(a, b SerpCompetitorRow) int {
		var c int
		switch sortBy {
		case "avg_position":
			c = compareFloat64PtrAscNilLast(a.AvgPosition, b.AvgPosition)
		case "traffic_estimate":
			c = compareFloat64PtrDescNilLast(a.ETV, b.ETV)
		case "keyword_count":
			c = compareIntPtrDescNilLast(a.KeywordsCount, b.KeywordsCount)
		default: // "visibility"
			c = compareFloat64PtrDescNilLast(a.Visibility, b.Visibility)
		}
		if c != 0 {
			return c
		}
		return cmp.Compare(strings.ToLower(a.Domain), strings.ToLower(b.Domain))
	})

	return out
}

func compareFloat64PtrAscNilLast(a, b *float64) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return cmp.Compare(*a, *b)
	}
}

func compareFloat64PtrDescNilLast(a, b *float64) int {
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

func compareIntPtrDescNilLast(a, b *int) int {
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

func computeHasMore(offset, rowCount, pageSize int, totalCount *int64) bool {
	if rowCount <= 0 {
		return false
	}
	if totalCount != nil {
		return int64(offset+rowCount) < *totalCount
	}
	return rowCount >= pageSize
}

func roundUSD(v float64) float64 {
	return math.Round(v*1e9) / 1e9
}

func extractRelativePath(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	if u.RawQuery != "" {
		return p + "?" + u.RawQuery
	}
	return p
}

// --- Flexible JSON Numeric Decoding & Upstream Payload Decoders ---

// jsonFloat64 decodes JSON integers, floats, and nulls cleanly without failing on float-encoded integer counts.
type jsonFloat64 struct {
	Val   float64
	Valid bool
}

func (f *jsonFloat64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.Val = 0
		f.Valid = false
		return nil
	}
	var v float64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("non-finite numeric value")
	}
	f.Val = v
	f.Valid = true
	return nil
}

func (f jsonFloat64) Ptr() *float64 {
	if !f.Valid {
		return nil
	}
	v := f.Val
	return &v
}

func (f jsonFloat64) RoundToInt64Ptr() *int64 {
	if !f.Valid {
		return nil
	}
	return roundToInt64(f.Val)
}

func (f jsonFloat64) RoundToIntPtr() *int {
	if !f.Valid {
		return nil
	}
	return roundToInt(f.Val)
}

func roundToInt64(v float64) *int64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	rounded := math.Round(v)
	if rounded < -9223372036854775808.0 || rounded >= 9223372036854775808.0 {
		return nil
	}
	out := int64(rounded)
	return &out
}

func roundToInt(v float64) *int {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	rounded := math.Round(v)
	if rounded < float64(math.MinInt) || rounded >= float64(uint64(math.MaxInt)+1) {
		return nil
	}
	out := int(rounded)
	return &out
}

func firstNonNullResult(task external.DataForSEOTask) (json.RawMessage, bool) {
	for _, raw := range task.Result {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		return trimmed, true
	}
	return nil, false
}

type rawOrganicMetrics struct {
	Count jsonFloat64 `json:"count"`
	ETV   jsonFloat64 `json:"etv"`
}

type rawMetricsEnvelope struct {
	Organic *rawOrganicMetrics `json:"organic"`
}

type rawOverviewItem struct {
	Metrics *rawMetricsEnvelope `json:"metrics"`
}

type rawOverviewResult struct {
	Items []*rawOverviewItem `json:"items"`
}

func decodeOverviewTask(task external.DataForSEOTask) (organicTraffic, organicKeywords *int64, err error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return nil, nil, nil
	}
	var raw rawOverviewResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode domain_rank_overview: %w", err)
	}
	for _, item := range raw.Items {
		if item == nil || item.Metrics == nil || item.Metrics.Organic == nil {
			continue
		}
		org := item.Metrics.Organic
		return org.ETV.RoundToInt64Ptr(), org.Count.RoundToInt64Ptr(), nil
	}
	return nil, nil, nil
}

type rawLabsKeywordInfo struct {
	SearchVolume jsonFloat64 `json:"search_volume"`
	CPC          jsonFloat64 `json:"cpc"`
	Competition  jsonFloat64 `json:"competition"`
}

type rawLabsKeywordProperties struct {
	KeywordDifficulty jsonFloat64 `json:"keyword_difficulty"`
}

type rawLabsSearchIntentInfo struct {
	MainIntent *string `json:"main_intent"`
}

type rawLabsKeywordData struct {
	Keyword           string                    `json:"keyword"`
	KeywordInfo       *rawLabsKeywordInfo       `json:"keyword_info"`
	KeywordProperties *rawLabsKeywordProperties `json:"keyword_properties"`
	SearchIntentInfo  *rawLabsSearchIntentInfo  `json:"search_intent_info"`
}

type rawLabsSerpItem struct {
	Type         string      `json:"type"`
	RankGroup    jsonFloat64 `json:"rank_group"`
	RankAbsolute jsonFloat64 `json:"rank_absolute"`
	Title        string      `json:"title"`
	URL          string      `json:"url"`
	RelativeURL  string      `json:"relative_url"`
	ETV          jsonFloat64 `json:"etv"`
}

type rawLabsRankedSerpElement struct {
	SerpItem *rawLabsSerpItem `json:"serp_item"`
}

type rawRankedKeywordItem struct {
	KeywordData       *rawLabsKeywordData       `json:"keyword_data"`
	RankedSerpElement *rawLabsRankedSerpElement `json:"ranked_serp_element"`
}

type rawRankedKeywordsResult struct {
	TotalCount jsonFloat64             `json:"total_count"`
	Items      []*rawRankedKeywordItem `json:"items"`
}

func decodeRankedKeywordsTask(task external.DataForSEOTask) ([]RankedKeywordRow, *int64, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []RankedKeywordRow{}, nil, nil
	}
	var raw rawRankedKeywordsResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode ranked_keywords: %w", err)
	}
	rows := make([]RankedKeywordRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		var (
			kw           string
			searchVolume *int
			cpc          *float64
			competition  *float64
			kd           *int
			rawIntent    *string
		)
		if item.KeywordData != nil {
			kw = strings.TrimSpace(domain.SanitizeNUL(item.KeywordData.Keyword))
			if item.KeywordData.KeywordInfo != nil {
				searchVolume = item.KeywordData.KeywordInfo.SearchVolume.RoundToIntPtr()
				cpc = item.KeywordData.KeywordInfo.CPC.Ptr()
				competition = item.KeywordData.KeywordInfo.Competition.Ptr()
			}
			if item.KeywordData.KeywordProperties != nil {
				kd = item.KeywordData.KeywordProperties.KeywordDifficulty.RoundToIntPtr()
			}
			if item.KeywordData.SearchIntentInfo != nil {
				rawIntent = item.KeywordData.SearchIntentInfo.MainIntent
			}
		}
		if kw == "" {
			continue
		}

		var (
			itemType    string
			rank        *int
			itemURL     string
			relativeURL string
			title       string
			traffic     *float64
		)
		if item.RankedSerpElement != nil && item.RankedSerpElement.SerpItem != nil {
			si := item.RankedSerpElement.SerpItem
			itemType = strings.TrimSpace(domain.SanitizeNUL(si.Type))
			rank = coalesceIntPtr(si.RankAbsolute.RoundToIntPtr(), si.RankGroup.RoundToIntPtr())
			itemURL = strings.TrimSpace(domain.SanitizeNUL(si.URL))
			relativeURL = strings.TrimSpace(domain.SanitizeNUL(si.RelativeURL))
			if relativeURL == "" && itemURL != "" {
				relativeURL = extractRelativePath(itemURL)
			}
			title = strings.TrimSpace(domain.SanitizeNUL(si.Title))
			traffic = si.ETV.Ptr()
		}

		rows = append(rows, RankedKeywordRow{
			Keyword:           kw,
			ItemType:          itemType,
			Rank:              rank,
			URL:               itemURL,
			RelativeURL:       relativeURL,
			Title:             title,
			SearchVolume:      searchVolume,
			CPC:               cpc,
			Competition:       competition,
			KeywordDifficulty: kd,
			Intent:            keywords.NormalizeIntent(rawIntent),
			Traffic:           traffic,
		})
	}
	return rows, raw.TotalCount.RoundToInt64Ptr(), nil
}

type rawRelevantPageItem struct {
	PageAddress string              `json:"page_address"`
	Metrics     *rawMetricsEnvelope `json:"metrics"`
}

type rawRelevantPagesResult struct {
	TotalCount jsonFloat64            `json:"total_count"`
	Items      []*rawRelevantPageItem `json:"items"`
}

func decodeRelevantPagesTask(task external.DataForSEOTask) ([]RelevantPageRow, *int64, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []RelevantPageRow{}, nil, nil
	}
	var raw rawRelevantPagesResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode relevant_pages: %w", err)
	}
	rows := make([]RelevantPageRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		pageURL := strings.TrimSpace(domain.SanitizeNUL(item.PageAddress))
		if pageURL == "" {
			continue
		}
		var (
			organicTraffic *int64
			keywordsCount  *int64
		)
		if item.Metrics != nil && item.Metrics.Organic != nil {
			organicTraffic = item.Metrics.Organic.ETV.RoundToInt64Ptr()
			keywordsCount = item.Metrics.Organic.Count.RoundToInt64Ptr()
		}
		rows = append(rows, RelevantPageRow{
			Page:           pageURL,
			RelativePath:   extractRelativePath(pageURL),
			OrganicTraffic: organicTraffic,
			Keywords:       keywordsCount,
		})
	}
	return rows, raw.TotalCount.RoundToInt64Ptr(), nil
}

type rawSerpCompetitorItem struct {
	Domain            string      `json:"domain"`
	KeywordsCount     jsonFloat64 `json:"keywords_count"`
	AvgPosition       jsonFloat64 `json:"avg_position"`
	MedianPosition    jsonFloat64 `json:"median_position"`
	Rating            jsonFloat64 `json:"rating"`
	Visibility        jsonFloat64 `json:"visibility"`
	ETV               jsonFloat64 `json:"etv"`
	RelevantSerpItems jsonFloat64 `json:"relevant_serp_items"`
}

type rawSerpCompetitorsResult struct {
	Items []*rawSerpCompetitorItem `json:"items"`
}

func decodeSerpCompetitorsTask(task external.DataForSEOTask) ([]SerpCompetitorRow, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []SerpCompetitorRow{}, nil
	}
	var raw rawSerpCompetitorsResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode serp_competitors: %w", err)
	}
	rows := make([]SerpCompetitorRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		dom := strings.TrimSpace(domain.SanitizeNUL(item.Domain))
		if dom == "" {
			continue
		}
		rows = append(rows, SerpCompetitorRow{
			Domain:            dom,
			KeywordsCount:     item.KeywordsCount.RoundToIntPtr(),
			AvgPosition:       item.AvgPosition.Ptr(),
			MedianPosition:    item.MedianPosition.Ptr(),
			Rating:            item.Rating.RoundToIntPtr(),
			Visibility:        item.Visibility.Ptr(),
			ETV:               item.ETV.Ptr(),
			RelevantSerpItems: item.RelevantSerpItems.RoundToIntPtr(),
		})
	}
	return rows, nil
}

// --- Cloning & Pointer Helpers ---

func cloneCompetitorRow(r SerpCompetitorRow) SerpCompetitorRow {
	return SerpCompetitorRow{
		Domain:            r.Domain,
		KeywordsCount:     cloneIntPtr(r.KeywordsCount),
		AvgPosition:       cloneFloat64Ptr(r.AvgPosition),
		MedianPosition:    cloneFloat64Ptr(r.MedianPosition),
		Rating:            cloneIntPtr(r.Rating),
		Visibility:        cloneFloat64Ptr(r.Visibility),
		ETV:               cloneFloat64Ptr(r.ETV),
		RelevantSerpItems: cloneIntPtr(r.RelevantSerpItems),
	}
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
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

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func coalesceIntPtr(ptrs ...*int) *int {
	for _, p := range ptrs {
		if p != nil {
			v := *p
			return &v
		}
	}
	return nil
}
