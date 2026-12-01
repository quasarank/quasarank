package backlinks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

const (
	// CacheNamespaceOverview stores 6h overview+trends responses (schema v2).
	CacheNamespaceOverview = "backlinks-overview"
	// CacheNamespaceRows stores 6h paginated backlinks/live responses (schema v2).
	CacheNamespaceRows = "backlinks-rows"
	// CacheNamespaceDomains stores 6h paginated referring_domains/live responses (schema v2).
	CacheNamespaceDomains = "backlinks-domains"
	// CacheNamespacePages stores 6h paginated domain_pages_summary/live responses (schema v2).
	CacheNamespacePages = "backlinks-pages"
	// CacheNamespaceHistory stores 6h history/live responses (schema v2).
	CacheNamespaceHistory = "backlinks-history"

	// CacheSchemaVersion is the filecache envelope schema version for all backlinks namespaces.
	CacheSchemaVersion = 2
	// CacheTTL is the 6-hour filecache TTL shared across all five backlinks namespaces.
	CacheTTL = 6 * time.Hour

	defaultPageSize = 50
	maxPageNumber   = 10000

	dfsBacklinksSummaryPath          = "/v3/backlinks/summary/live"
	dfsBacklinksRowsPath             = "/v3/backlinks/backlinks/live"
	dfsBacklinksReferringDomainsPath = "/v3/backlinks/referring_domains/live"
	dfsBacklinksDomainPagesPath      = "/v3/backlinks/domain_pages_summary/live"
	dfsBacklinksHistoryPath          = "/v3/backlinks/history/live"

	dfsRankScaleOneHundred = "one_hundred"

	compositeOverviewOperation = "backlinks.overview"
	subfolderOverviewScopeNote = "Referring domains breakdown is unavailable for subfolder targets; overview counts reflect filtered backlinks matching this path prefix."
)

// ProjectGetter validates active workspace project ownership before cache, budget, or upstream calls.
type ProjectGetter interface {
	Get(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error)
}

// ServiceOptions configures a Backlinks Intelligence Service instance.
type ServiceOptions struct {
	DFS         *external.DataForSEOClient
	BudgetGuard *external.BudgetGuard
	Cache       *filecache.Store
	Snapshots   SnapshotStore
	Projects    ProjectGetter
	Logger      *slog.Logger
	Now         func() time.Time
}

// Service orchestrates the 5 DataForSEO Backlinks v3 views, 6-hour filecache isolation,
// local budget guardrails, and dual-backend backlink_snapshots persistence.
type Service struct {
	dfs       *external.DataForSEOClient
	guard     *external.BudgetGuard
	cache     *filecache.Store
	snapshots SnapshotStore
	projects  ProjectGetter
	logger    *slog.Logger
	now       func() time.Time
}

// NewService constructs a Backlinks Intelligence Service from opts.
func NewService(opts ServiceOptions) *Service {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		dfs:       opts.DFS,
		guard:     opts.BudgetGuard,
		cache:     opts.Cache,
		snapshots: opts.Snapshots,
		projects:  opts.Projects,
		logger:    logger,
		now:       nowFn,
	}
}

// --- Input Structs ---

// SummaryInput parameterizes GetSummary.
type SummaryInput struct {
	ProjectID    uuid.UUID
	Target       string
	Scope        string
	SaveSnapshot bool
}

// OverviewCompositeInput parameterizes GetBacklinksOverview (summary + top-100 referring domains).
type OverviewCompositeInput struct {
	ProjectID uuid.UUID
	Target    string
	Scope     string
	HideSpam  *bool
}

// ListBacklinksInput parameterizes ListBacklinks (backlinks/live).
type ListBacklinksInput struct {
	ProjectID uuid.UUID
	Target    string
	Scope     string
	Page      int
	PageSize  int
	SortField string
	SortOrder string
	Mode      string
	Status    string
	HideSpam  *bool
	Filters   BacklinksListFilter
}

// ListReferringDomainsInput parameterizes ListReferringDomains (referring_domains/live).
type ListReferringDomainsInput struct {
	ProjectID uuid.UUID
	Target    string
	Scope     string
	Page      int
	PageSize  int
	SortField string
	SortOrder string
	HideSpam  *bool
	Filters   ReferringDomainsFilter
}

// ListTopPagesInput parameterizes ListTopPages (domain_pages_summary/live).
type ListTopPagesInput struct {
	ProjectID uuid.UUID
	Target    string
	Scope     string
	Page      int
	PageSize  int
	SortField string
	SortOrder string
	Filters   TopPagesFilter
}

// HistoryInput parameterizes GetHistory (history/live).
type HistoryInput struct {
	ProjectID uuid.UUID
	Target    string
	Scope     string
	DateFrom  string
	DateTo    string
}

// CaptureSnapshotInput parameterizes CaptureSnapshot.
type CaptureSnapshotInput struct {
	ProjectID uuid.UUID
	Target    string
	Scope     string
}

// --- Result Structs ---

// BacklinksSummaryMetrics holds normalized KPI metrics from summary/live (or subfolder 2-read totals).
type BacklinksSummaryMetrics struct {
	Rank                     *int             `json:"rank"`
	Backlinks                *int64           `json:"backlinks"`
	ReferringDomains         *int64           `json:"referring_domains"`
	ReferringMainDomains     *int64           `json:"referring_main_domains"`
	ReferringPages           *int64           `json:"referring_pages"`
	ReferringIPs             *int64           `json:"referring_ips"`
	ReferringSubnets         *int64           `json:"referring_subnets"`
	BrokenBacklinks          *int64           `json:"broken_backlinks"`
	BrokenPages              *int64           `json:"broken_pages"`
	SpamScore                *int             `json:"spam_score"`
	FirstSeen                *string          `json:"first_seen"`
	NewBacklinks             *int64           `json:"new_backlinks"`
	LostBacklinks            *int64           `json:"lost_backlinks"`
	NewReferringDomains      *int64           `json:"new_referring_domains"`
	LostReferringDomains     *int64           `json:"lost_referring_domains"`
	ReferringLinksTypes      map[string]int64 `json:"referring_links_types,omitempty"`
	ReferringLinksAttributes map[string]int64 `json:"referring_links_attributes,omitempty"`
	ReferringLinksTLD        map[string]int64 `json:"referring_links_tld,omitempty"`
}

// BacklinksTrendPoint is one point on the backlinks & referring-domains trend chart.
type BacklinksTrendPoint struct {
	Date             string `json:"date"`
	Backlinks        *int64 `json:"backlinks"`
	ReferringDomains *int64 `json:"referring_domains"`
	Rank             *int   `json:"rank"`
}

// BacklinksNewLostPoint is one point on the new-vs-lost trend chart.
type BacklinksNewLostPoint struct {
	Date                 string `json:"date"`
	NewBacklinks         *int64 `json:"new_backlinks"`
	LostBacklinks        *int64 `json:"lost_backlinks"`
	NewReferringDomains  *int64 `json:"new_referring_domains"`
	LostReferringDomains *int64 `json:"lost_referring_domains"`
}

// BacklinksOverviewResult holds the combined summary and 12-month trend response.
type BacklinksOverviewResult struct {
	Target            string                  `json:"target"`
	DisplayTarget     string                  `json:"display_target"`
	Scope             Scope                   `json:"scope"`
	IncludeSubdomains bool                    `json:"include_subdomains"`
	Path              string                  `json:"path"`
	HasData           bool                    `json:"has_data"`
	Summary           BacklinksSummaryMetrics `json:"summary"`
	Trends            []BacklinksTrendPoint   `json:"trends"`
	NewLostTrends     []BacklinksNewLostPoint `json:"new_lost_trends"`
	SnapshotID        *uuid.UUID              `json:"snapshot_id,omitempty"`
	FetchedAt         time.Time               `json:"fetched_at"`
	CacheHit          bool                    `json:"cache_hit"`
}

// BacklinkRow represents one individual backlink record from backlinks/live.
type BacklinkRow struct {
	Type           string   `json:"type,omitempty"`
	DomainFrom     string   `json:"domain_from"`
	URLFrom        string   `json:"url_from"`
	URLTo          string   `json:"url_to"`
	DomainFromRank *int     `json:"domain_from_rank"`
	PageFromRank   *int     `json:"page_from_rank"`
	Rank           *int     `json:"rank"`
	SpamScore      *int     `json:"spam_score"`
	Dofollow       bool     `json:"dofollow"`
	Anchor         string   `json:"anchor"`
	PageFromTitle  string   `json:"page_from_title,omitempty"`
	FirstSeen      *string  `json:"first_seen"`
	LastSeen       *string  `json:"last_seen"`
	LostDate       *string  `json:"lost_date"`
	IsNew          bool     `json:"is_new"`
	IsLost         bool     `json:"is_lost"`
	IsBroken       bool     `json:"is_broken"`
	RelAttributes  []string `json:"rel_attributes"`
	LinksCount     *int     `json:"links_count,omitempty"`
}

// BacklinksRowsPage is one paginated response from backlinks/live.
type BacklinksRowsPage struct {
	Target        string        `json:"target"`
	DisplayTarget string        `json:"display_target"`
	Scope         Scope         `json:"scope"`
	Mode          string        `json:"mode"`
	Status        string        `json:"status"`
	HideSpam      bool          `json:"hide_spam"`
	Rows          []BacklinkRow `json:"rows"`
	TotalCount    *int64        `json:"total_count"`
	HasMore       bool          `json:"has_more"`
	Page          int           `json:"page"`
	PageSize      int           `json:"page_size"`
	FetchedAt     time.Time     `json:"fetched_at"`
	CacheHit      bool          `json:"cache_hit"`
}

// ReferringDomainRow represents one referring domain from referring_domains/live.
type ReferringDomainRow struct {
	Domain           string  `json:"domain"`
	Rank             *int    `json:"rank"`
	Backlinks        *int64  `json:"backlinks"`
	ReferringPages   *int64  `json:"referring_pages"`
	ReferringIPs     *int64  `json:"referring_ips,omitempty"`
	ReferringSubnets *int64  `json:"referring_subnets,omitempty"`
	SpamScore        *int    `json:"spam_score"`
	BrokenBacklinks  *int64  `json:"broken_backlinks"`
	BrokenPages      *int64  `json:"broken_pages,omitempty"`
	FirstSeen        *string `json:"first_seen"`
	LostDate         *string `json:"lost_date,omitempty"`
}

// ReferringDomainsPage is one paginated response from referring_domains/live.
type ReferringDomainsPage struct {
	Target        string               `json:"target"`
	DisplayTarget string               `json:"display_target"`
	Scope         Scope                `json:"scope"`
	HideSpam      bool                 `json:"hide_spam"`
	Rows          []ReferringDomainRow `json:"rows"`
	TotalCount    *int64               `json:"total_count"`
	HasMore       bool                 `json:"has_more"`
	Page          int                  `json:"page"`
	PageSize      int                  `json:"page_size"`
	FetchedAt     time.Time            `json:"fetched_at"`
	CacheHit      bool                 `json:"cache_hit"`
}

// TopPageRow represents one linked page from domain_pages_summary/live.
type TopPageRow struct {
	URL                  string  `json:"url"`
	Rank                 *int    `json:"rank"`
	Backlinks            *int64  `json:"backlinks"`
	ReferringDomains     *int64  `json:"referring_domains"`
	ReferringMainDomains *int64  `json:"referring_main_domains,omitempty"`
	ReferringPages       *int64  `json:"referring_pages,omitempty"`
	BrokenBacklinks      *int64  `json:"broken_backlinks"`
	SpamScore            *int    `json:"spam_score,omitempty"`
	FirstSeen            *string `json:"first_seen,omitempty"`
}

// TopPagesPage is one paginated response from domain_pages_summary/live.
type TopPagesPage struct {
	Target        string       `json:"target"`
	DisplayTarget string       `json:"display_target"`
	Scope         Scope        `json:"scope"`
	Rows          []TopPageRow `json:"rows"`
	TotalCount    *int64       `json:"total_count"`
	HasMore       bool         `json:"has_more"`
	Page          int          `json:"page"`
	PageSize      int          `json:"page_size"`
	FetchedAt     time.Time    `json:"fetched_at"`
	CacheHit      bool         `json:"cache_hit"`
}

// BacklinksHistoryRow represents one time-series record from history/live.
type BacklinksHistoryRow struct {
	Date                 string `json:"date"`
	Rank                 *int   `json:"rank"`
	Backlinks            *int64 `json:"backlinks"`
	ReferringDomains     *int64 `json:"referring_domains"`
	ReferringMainDomains *int64 `json:"referring_main_domains,omitempty"`
	ReferringPages       *int64 `json:"referring_pages,omitempty"`
	BrokenBacklinks      *int64 `json:"broken_backlinks,omitempty"`
	SpamScore            *int   `json:"spam_score,omitempty"`
	NewBacklinks         *int64 `json:"new_backlinks"`
	LostBacklinks        *int64 `json:"lost_backlinks"`
	NewReferringDomains  *int64 `json:"new_referring_domains"`
	LostReferringDomains *int64 `json:"lost_referring_domains"`
}

// BacklinksHistoryResult holds a date-ranged time series from history/live.
type BacklinksHistoryResult struct {
	Target    string                `json:"target"`
	Scope     Scope                 `json:"scope"`
	DateFrom  string                `json:"date_from"`
	DateTo    string                `json:"date_to"`
	Rows      []BacklinksHistoryRow `json:"rows"`
	FetchedAt time.Time             `json:"fetched_at"`
	CacheHit  bool                  `json:"cache_hit"`
}

// BacklinksCompositeOverviewResult holds the composite GetBacklinksOverview response
// combining GetSummary with optional parallel top-100 ListReferringDomains.
type BacklinksCompositeOverviewResult struct {
	Target           string                  `json:"target"`
	Scope            Scope                   `json:"scope"`
	ScopeNote        *string                 `json:"scope_note,omitempty"`
	Overview         BacklinksOverviewResult `json:"overview"`
	ReferringDomains *ReferringDomainsPage   `json:"referring_domains"`
}

// --- Public Service Methods ---

// GetSummary fetches backlinks overview KPIs and 12-month trends (or 2-read subfolder totals),
// honoring the 6-hour filecache, budget guard, and optional backlink_snapshots capture.
func (s *Service) GetSummary(ctx context.Context, in SummaryInput) (BacklinksOverviewResult, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return BacklinksOverviewResult{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return BacklinksOverviewResult{}, err
	}
	if in.SaveSnapshot {
		if err := s.validateSnapshotSupport(norm); err != nil {
			return BacklinksOverviewResult{}, err
		}
	}

	res, err := s.getSummaryResolved(ctx, in.ProjectID, norm, false)
	if err != nil {
		return BacklinksOverviewResult{}, err
	}
	if in.SaveSnapshot {
		snap, snapErr := s.insertSnapshotFromSummary(ctx, in.ProjectID, norm, res.Summary)
		if snapErr != nil {
			return BacklinksOverviewResult{}, snapErr
		}
		id := snap.ID
		res.SnapshotID = &id
	}
	return res, nil
}

// GetBacklinksOverview runs GetSummary and (for non-subfolder scopes) top-100 ListReferringDomains
// in parallel, pre-flighting the combined uncached upper-bound USD estimate via BudgetGuard.
func (s *Service) GetBacklinksOverview(ctx context.Context, in OverviewCompositeInput) (BacklinksCompositeOverviewResult, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return BacklinksCompositeOverviewResult{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return BacklinksCompositeOverviewResult{}, err
	}
	hideSpam := resolveHideSpam(in.HideSpam)

	overviewKey, err := overviewCacheKey(in.ProjectID, norm)
	if err != nil {
		return BacklinksCompositeOverviewResult{}, err
	}
	var (
		cachedOverview BacklinksOverviewResult
		overviewHit    bool
	)
	if s.readCache(CacheNamespaceOverview, overviewKey, &cachedOverview) {
		overviewHit = true
		normalizeOverviewSlices(&cachedOverview)
		cachedOverview.CacheHit = true
		cachedOverview.SnapshotID = nil
	}

	var overviewEst float64
	if !overviewHit {
		overviewEst, err = s.estimateSummaryUSD(in.ProjectID, norm)
		if err != nil {
			return BacklinksCompositeOverviewResult{}, err
		}
	}

	var (
		domainsParams resolvedReferringDomainsParams
		domainsHit    bool
		cachedDomains ReferringDomainsPage
		domainsEst    float64
	)
	if norm.Scope != ScopeSubfolder {
		domainsParams, err = resolveReferringDomainsParams(in.ProjectID, norm, ListReferringDomainsInput{
			ProjectID: in.ProjectID,
			Target:    in.Target,
			Scope:     in.Scope,
			Page:      1,
			PageSize:  100,
			SortField: "backlinks",
			SortOrder: "desc",
			HideSpam:  &hideSpam,
		})
		if err != nil {
			return BacklinksCompositeOverviewResult{}, err
		}
		if s.readCache(CacheNamespaceDomains, domainsParams.cacheKey, &cachedDomains) {
			domainsHit = true
			normalizeReferringDomainsSlices(&cachedDomains)
			cachedDomains.CacheHit = true
		} else {
			domainsEst, err = external.EstimateCostUSD(external.OperationBacklinksReferringDomains, external.EstimateInput{
				Rows: domainsParams.pageSize,
			})
			if err != nil {
				return BacklinksCompositeOverviewResult{}, err
			}
		}
	}

	totalEst := roundUSD(overviewEst + domainsEst)
	if external.CallOptionsFromContext(ctx).EstimateOnly {
		return BacklinksCompositeOverviewResult{}, s.guard.CheckBudget(ctx, compositeOverviewOperation, totalEst)
	}
	if totalEst > 0 {
		if err := s.guard.CheckBudget(ctx, compositeOverviewOperation, totalEst); err != nil {
			return BacklinksCompositeOverviewResult{}, err
		}
	}

	if norm.Scope == ScopeSubfolder {
		var overview BacklinksOverviewResult
		if overviewHit {
			overview = cachedOverview
		} else {
			overview, err = s.getSummaryResolved(scopedSubCallContext(ctx, "overview"), in.ProjectID, norm, true)
			if err != nil {
				return BacklinksCompositeOverviewResult{}, err
			}
		}
		note := subfolderOverviewScopeNote
		return BacklinksCompositeOverviewResult{
			Target:           norm.APITarget,
			Scope:            norm.Scope,
			ScopeNote:        &note,
			Overview:         overview,
			ReferringDomains: nil,
		}, nil
	}

	var (
		wg          sync.WaitGroup
		overview    BacklinksOverviewResult
		overviewErr error
		domainsPage ReferringDomainsPage
		domainsErr  error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		if overviewHit {
			overview = cachedOverview
			return
		}
		overview, overviewErr = s.getSummaryResolved(scopedSubCallContext(ctx, "overview"), in.ProjectID, norm, true)
	}()
	go func() {
		defer wg.Done()
		if domainsHit {
			domainsPage = cachedDomains
			return
		}
		domainsPage, domainsErr = s.fetchReferringDomains(scopedSubCallContext(ctx, "referring_domains"), domainsParams)
	}()
	wg.Wait()

	if overviewErr != nil {
		return BacklinksCompositeOverviewResult{}, overviewErr
	}
	if domainsErr != nil {
		return BacklinksCompositeOverviewResult{}, domainsErr
	}

	return BacklinksCompositeOverviewResult{
		Target:           norm.APITarget,
		Scope:            norm.Scope,
		ScopeNote:        nil,
		Overview:         overview,
		ReferringDomains: &domainsPage,
	}, nil
}

// ListBacklinks fetches a paginated page of individual backlinks with server-side anti-spam pushdown.
func (s *Service) ListBacklinks(ctx context.Context, in ListBacklinksInput) (BacklinksRowsPage, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	page, pageSize, offset, err := resolvePagination(in.Page, in.PageSize)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	mode, err := resolveBacklinksMode(in.Mode)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	status, err := resolveBacklinksStatus(in.Status)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	canonicalSort, dfsSort, err := resolveBacklinksSortField(in.SortField)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	sortOrder, err := resolveSortOrder(in.SortOrder)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	hideSpam := resolveHideSpam(in.HideSpam)

	filterAST, _, err := BuildBacklinksFilter(norm, hideSpam, in.Filters)
	if err != nil {
		return BacklinksRowsPage{}, err
	}

	key, err := marshalCacheKey(map[string]any{
		"project_id":         in.ProjectID.String(),
		"api_target":         norm.APITarget,
		"scope":              string(norm.Scope),
		"include_subdomains": norm.IncludeSubdomains,
		"path":               norm.Path,
		"page":               page,
		"page_size":          pageSize,
		"sort":               canonicalSort,
		"order":              sortOrder,
		"filters":            filterAST,
		"mode":               mode,
		"status":             status,
		"hide_spam":          hideSpam,
	})
	if err != nil {
		return BacklinksRowsPage{}, err
	}

	var cached BacklinksRowsPage
	if s.readCache(CacheNamespaceRows, key, &cached) {
		if external.CallOptionsFromContext(ctx).EstimateOnly {
			return BacklinksRowsPage{}, s.guard.CheckBudget(ctx, string(external.OperationBacklinksRows), 0)
		}
		normalizeBacklinksRowsSlices(&cached)
		cached.CacheHit = true
		return cached, nil
	}

	estInput := external.EstimateInput{Rows: pageSize}
	estUSD, err := external.EstimateCostUSD(external.OperationBacklinksRows, estInput)
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	if err := s.guard.CheckBudget(ctx, string(external.OperationBacklinksRows), estUSD); err != nil {
		return BacklinksRowsPage{}, err
	}

	taskReq := commonBacklinksPayload(norm, status)
	taskReq["mode"] = mode
	taskReq["limit"] = pageSize
	taskReq["offset"] = offset
	taskReq["order_by"] = []string{dfsSort + "," + sortOrder}
	if filterAST != nil {
		taskReq["filters"] = filterAST
	}

	var (
		rows       []BacklinkRow
		totalCount *int64
	)
	_, err = s.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductBacklinks,
		Operation:     external.OperationBacklinksRows,
		Method:        http.MethodPost,
		Path:          dfsBacklinksRowsPath,
		Body:          []map[string]any{taskReq},
		EstimateInput: estInput,
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rows, totalCount, dErr = decodeBacklinksRowsTask(task)
		return dErr
	})
	if err != nil {
		return BacklinksRowsPage{}, err
	}
	if rows == nil {
		rows = []BacklinkRow{}
	}

	res := BacklinksRowsPage{
		Target:        norm.APITarget,
		DisplayTarget: norm.DisplayTarget,
		Scope:         norm.Scope,
		Mode:          mode,
		Status:        status,
		HideSpam:      hideSpam,
		Rows:          rows,
		TotalCount:    totalCount,
		HasMore:       computeHasMore(offset, len(rows), pageSize, totalCount),
		Page:          page,
		PageSize:      pageSize,
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	s.writeCache(CacheNamespaceRows, key, res)
	return res, nil
}

// ListReferringDomains fetches a paginated page of referring domains with server-side anti-spam pushdown.
// Subfolder scope is rejected with domain.ErrValidation before cache, budget, or upstream calls.
func (s *Service) ListReferringDomains(ctx context.Context, in ListReferringDomainsInput) (ReferringDomainsPage, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return ReferringDomainsPage{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return ReferringDomainsPage{}, err
	}
	params, err := resolveReferringDomainsParams(in.ProjectID, norm, in)
	if err != nil {
		return ReferringDomainsPage{}, err
	}

	var cached ReferringDomainsPage
	if s.readCache(CacheNamespaceDomains, params.cacheKey, &cached) {
		if external.CallOptionsFromContext(ctx).EstimateOnly {
			return ReferringDomainsPage{}, s.guard.CheckBudget(ctx, string(external.OperationBacklinksReferringDomains), 0)
		}
		normalizeReferringDomainsSlices(&cached)
		cached.CacheHit = true
		return cached, nil
	}

	estUSD, err := external.EstimateCostUSD(external.OperationBacklinksReferringDomains, external.EstimateInput{
		Rows: params.pageSize,
	})
	if err != nil {
		return ReferringDomainsPage{}, err
	}
	if err := s.guard.CheckBudget(ctx, string(external.OperationBacklinksReferringDomains), estUSD); err != nil {
		return ReferringDomainsPage{}, err
	}

	return s.fetchReferringDomains(ctx, params)
}

// ListTopPages fetches a paginated page of top linked pages from domain_pages_summary/live.
func (s *Service) ListTopPages(ctx context.Context, in ListTopPagesInput) (TopPagesPage, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return TopPagesPage{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return TopPagesPage{}, err
	}
	page, pageSize, offset, err := resolvePagination(in.Page, in.PageSize)
	if err != nil {
		return TopPagesPage{}, err
	}
	canonicalSort, dfsSort, err := resolveTopPagesSortField(in.SortField)
	if err != nil {
		return TopPagesPage{}, err
	}
	sortOrder, err := resolveSortOrder(in.SortOrder)
	if err != nil {
		return TopPagesPage{}, err
	}
	filterAST, _, err := BuildTopPagesFilter(norm, in.Filters)
	if err != nil {
		return TopPagesPage{}, err
	}

	key, err := marshalCacheKey(map[string]any{
		"project_id":         in.ProjectID.String(),
		"api_target":         norm.APITarget,
		"scope":              string(norm.Scope),
		"include_subdomains": norm.IncludeSubdomains,
		"path":               norm.Path,
		"page":               page,
		"page_size":          pageSize,
		"sort":               canonicalSort,
		"order":              sortOrder,
		"filters":            filterAST,
	})
	if err != nil {
		return TopPagesPage{}, err
	}

	var cached TopPagesPage
	if s.readCache(CacheNamespacePages, key, &cached) {
		if external.CallOptionsFromContext(ctx).EstimateOnly {
			return TopPagesPage{}, s.guard.CheckBudget(ctx, string(external.OperationBacklinksDomainPages), 0)
		}
		if cached.Rows == nil {
			cached.Rows = []TopPageRow{}
		}
		cached.CacheHit = true
		return cached, nil
	}

	estInput := external.EstimateInput{Rows: pageSize}
	estUSD, err := external.EstimateCostUSD(external.OperationBacklinksDomainPages, estInput)
	if err != nil {
		return TopPagesPage{}, err
	}
	if err := s.guard.CheckBudget(ctx, string(external.OperationBacklinksDomainPages), estUSD); err != nil {
		return TopPagesPage{}, err
	}

	taskReq := commonBacklinksPayload(norm, "live")
	taskReq["limit"] = pageSize
	taskReq["offset"] = offset
	taskReq["order_by"] = []string{dfsSort + "," + sortOrder}
	if filterAST != nil {
		taskReq["filters"] = filterAST
	}

	var (
		rows       []TopPageRow
		totalCount *int64
	)
	_, err = s.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductBacklinks,
		Operation:     external.OperationBacklinksDomainPages,
		Method:        http.MethodPost,
		Path:          dfsBacklinksDomainPagesPath,
		Body:          []map[string]any{taskReq},
		EstimateInput: estInput,
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rows, totalCount, dErr = decodeTopPagesTask(task)
		return dErr
	})
	if err != nil {
		return TopPagesPage{}, err
	}
	if rows == nil {
		rows = []TopPageRow{}
	}

	res := TopPagesPage{
		Target:        norm.APITarget,
		DisplayTarget: norm.DisplayTarget,
		Scope:         norm.Scope,
		Rows:          rows,
		TotalCount:    totalCount,
		HasMore:       computeHasMore(offset, len(rows), pageSize, totalCount),
		Page:          page,
		PageSize:      pageSize,
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	s.writeCache(CacheNamespacePages, key, res)
	return res, nil
}

// GetHistory fetches historical backlinks time-series points for subdomains or domain scopes.
func (s *Service) GetHistory(ctx context.Context, in HistoryInput) (BacklinksHistoryResult, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return BacklinksHistoryResult{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return BacklinksHistoryResult{}, err
	}
	if norm.Scope != ScopeSubdomains && norm.Scope != ScopeDomain {
		return BacklinksHistoryResult{}, fmt.Errorf("%w: backlinks history is only supported for subdomains and domain scopes", domain.ErrValidation)
	}
	dateFrom, dateTo, err := s.resolveHistoryDates(in.DateFrom, in.DateTo)
	if err != nil {
		return BacklinksHistoryResult{}, err
	}

	key, err := historyCacheKey(in.ProjectID, norm, dateFrom, dateTo)
	if err != nil {
		return BacklinksHistoryResult{}, err
	}
	var cached BacklinksHistoryResult
	if s.readCache(CacheNamespaceHistory, key, &cached) {
		if external.CallOptionsFromContext(ctx).EstimateOnly {
			return BacklinksHistoryResult{}, s.guard.CheckBudget(ctx, string(external.OperationBacklinksHistory), 0)
		}
		if cached.Rows == nil {
			cached.Rows = []BacklinksHistoryRow{}
		}
		cached.CacheHit = true
		return cached, nil
	}

	estInput := external.EstimateInput{DateFrom: dateFrom, DateTo: dateTo}
	estUSD, err := external.EstimateCostUSD(external.OperationBacklinksHistory, estInput)
	if err != nil {
		return BacklinksHistoryResult{}, err
	}
	if err := s.guard.CheckBudget(ctx, string(external.OperationBacklinksHistory), estUSD); err != nil {
		return BacklinksHistoryResult{}, err
	}

	return s.fetchHistory(ctx, in.ProjectID, norm, dateFrom, dateTo)
}

// CaptureSnapshot executes GetSummary for subdomains or domain scopes and persists one point-in-time snapshot.
func (s *Service) CaptureSnapshot(ctx context.Context, in CaptureSnapshotInput) (BacklinkSnapshot, error) {
	ctx, err := s.preparePaidCall(ctx, in.ProjectID)
	if err != nil {
		return BacklinkSnapshot{}, err
	}
	norm, err := NormalizeTarget(in.Target, in.Scope)
	if err != nil {
		return BacklinkSnapshot{}, err
	}
	if err := s.validateSnapshotSupport(norm); err != nil {
		return BacklinkSnapshot{}, err
	}

	overview, err := s.getSummaryResolved(ctx, in.ProjectID, norm, false)
	if err != nil {
		return BacklinkSnapshot{}, err
	}
	return s.insertSnapshotFromSummary(ctx, in.ProjectID, norm, overview.Summary)
}

// ListSnapshots reads retained backlink_snapshots for projectID at zero external cost.
func (s *Service) ListSnapshots(ctx context.Context, projectID uuid.UUID, domainFilter string, limit int) ([]BacklinkSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.projects == nil || s.snapshots == nil {
		return nil, fmt.Errorf("%w: backlinks service is not initialized", domain.ErrValidation)
	}
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id must not be empty", domain.ErrValidation)
	}
	if _, err := s.projects.Get(ctx, projectID, false); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: limit must be >= 0", domain.ErrValidation)
	}
	if limit == 0 {
		limit = DefaultSnapshotsLimit
	} else if limit > MaxSnapshotsLimit {
		limit = MaxSnapshotsLimit
	}

	var normHost string
	if trimmed := strings.TrimSpace(domainFilter); trimmed != "" {
		norm, err := NormalizeTarget(trimmed, string(ScopeDomain))
		if err != nil {
			return nil, err
		}
		normHost = norm.Host
	}

	snaps, err := s.snapshots.List(ctx, SnapshotListFilter{
		ProjectID: projectID,
		Domain:    normHost,
		Limit:     limit,
	})
	if err != nil {
		return nil, err
	}
	if snaps == nil {
		snaps = []BacklinkSnapshot{}
	}
	return snaps, nil
}

// --- Internal Orchestration Helpers ---

func (s *Service) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) preparePaidCall(ctx context.Context, projectID uuid.UUID) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil || s.projects == nil || s.dfs == nil || s.guard == nil {
		return ctx, fmt.Errorf("%w: backlinks service is not initialized", domain.ErrValidation)
	}
	if projectID == uuid.Nil {
		return ctx, fmt.Errorf("%w: project_id must not be empty", domain.ErrValidation)
	}
	if _, err := s.projects.Get(ctx, projectID, false); err != nil {
		return ctx, err
	}
	return external.WithProjectID(ctx, projectID), nil
}

func (s *Service) validateSnapshotSupport(norm NormalizedTarget) error {
	if norm.Scope != ScopeSubdomains && norm.Scope != ScopeDomain {
		return fmt.Errorf("%w: snapshots are only supported for subdomains and domain scopes", domain.ErrValidation)
	}
	if s.snapshots == nil {
		return fmt.Errorf("%w: backlinks snapshot store is not initialized", domain.ErrValidation)
	}
	return nil
}

func (s *Service) insertSnapshotFromSummary(
	ctx context.Context,
	projectID uuid.UUID,
	norm NormalizedTarget,
	summary BacklinksSummaryMetrics,
) (BacklinkSnapshot, error) {
	return s.snapshots.Insert(ctx, BacklinkSnapshot{
		ID:                   uuid.New(),
		ProjectID:            projectID,
		Domain:               norm.Host,
		Rank:                 cloneIntPtr(summary.Rank),
		Backlinks:            cloneInt64Ptr(summary.Backlinks),
		ReferringDomains:     cloneInt64Ptr(summary.ReferringDomains),
		BrokenBacklinks:      cloneInt64Ptr(summary.BrokenBacklinks),
		NewBacklinks:         cloneInt64Ptr(summary.NewBacklinks),
		LostBacklinks:        cloneInt64Ptr(summary.LostBacklinks),
		NewReferringDomains:  cloneInt64Ptr(summary.NewReferringDomains),
		LostReferringDomains: cloneInt64Ptr(summary.LostReferringDomains),
		CapturedAt:           s.nowUTC(),
	})
}

func (s *Service) defaultHistoryWindow() (dateFrom, dateTo string) {
	now := s.nowUTC()
	yesterday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	oneYearBefore := yesterday.AddDate(-1, 0, 0)
	return oneYearBefore.Format("2006-01-02"), yesterday.Format("2006-01-02")
}

func (s *Service) resolveHistoryDates(rawFrom, rawTo string) (string, string, error) {
	defFrom, defTo := s.defaultHistoryWindow()
	trimmedFrom := strings.TrimSpace(rawFrom)
	trimmedTo := strings.TrimSpace(rawTo)

	var (
		toTime   time.Time
		fromTime time.Time
		err      error
	)
	if trimmedTo == "" {
		trimmedTo = defTo
	}
	toTime, err = parseStrictISODate("date_to", trimmedTo)
	if err != nil {
		return "", "", err
	}

	if trimmedFrom == "" {
		if strings.TrimSpace(rawTo) == "" {
			trimmedFrom = defFrom
		} else {
			trimmedFrom = toTime.AddDate(-1, 0, 0).Format("2006-01-02")
		}
	}
	fromTime, err = parseStrictISODate("date_from", trimmedFrom)
	if err != nil {
		return "", "", err
	}
	if fromTime.After(toTime) {
		return "", "", fmt.Errorf("%w: date_from (%s) must not be after date_to (%s)", domain.ErrValidation, trimmedFrom, trimmedTo)
	}
	return trimmedFrom, trimmedTo, nil
}

func (s *Service) estimateSummaryUSD(projectID uuid.UUID, norm NormalizedTarget) (float64, error) {
	switch norm.Scope {
	case ScopeSubfolder:
		legEst, err := external.EstimateCostUSD(external.OperationBacklinksRows, external.EstimateInput{Rows: 1})
		if err != nil {
			return 0, err
		}
		return roundUSD(legEst * 2), nil
	case ScopeExactURL:
		return external.EstimateCostUSD(external.OperationBacklinksSummary, external.EstimateInput{})
	default:
		sumEst, err := external.EstimateCostUSD(external.OperationBacklinksSummary, external.EstimateInput{})
		if err != nil {
			return 0, err
		}
		dateFrom, dateTo := s.defaultHistoryWindow()
		histKey, err := historyCacheKey(projectID, norm, dateFrom, dateTo)
		if err != nil {
			return 0, err
		}
		var cachedHist BacklinksHistoryResult
		if s.readCache(CacheNamespaceHistory, histKey, &cachedHist) {
			return roundUSD(sumEst), nil
		}
		histEst, err := external.EstimateCostUSD(external.OperationBacklinksHistory, external.EstimateInput{
			DateFrom: dateFrom,
			DateTo:   dateTo,
		})
		if err != nil {
			return 0, err
		}
		return roundUSD(sumEst + histEst), nil
	}
}

func (s *Service) getSummaryResolved(
	ctx context.Context,
	projectID uuid.UUID,
	norm NormalizedTarget,
	skipPreflight bool,
) (BacklinksOverviewResult, error) {
	key, err := overviewCacheKey(projectID, norm)
	if err != nil {
		return BacklinksOverviewResult{}, err
	}

	var cached BacklinksOverviewResult
	if s.readCache(CacheNamespaceOverview, key, &cached) {
		if external.CallOptionsFromContext(ctx).EstimateOnly {
			return BacklinksOverviewResult{}, s.guard.CheckBudget(ctx, string(external.OperationBacklinksSummary), 0)
		}
		normalizeOverviewSlices(&cached)
		cached.CacheHit = true
		cached.SnapshotID = nil
		return cached, nil
	}

	if !skipPreflight {
		estUSD, err := s.estimateSummaryUSD(projectID, norm)
		if err != nil {
			return BacklinksOverviewResult{}, err
		}
		if err := s.guard.CheckBudget(ctx, string(external.OperationBacklinksSummary), estUSD); err != nil {
			return BacklinksOverviewResult{}, err
		}
	}

	switch norm.Scope {
	case ScopeSubfolder:
		return s.fetchSubfolderOverview(ctx, norm, key)
	case ScopeExactURL:
		return s.fetchExactURLOverview(ctx, norm, key)
	default:
		return s.fetchDomainOrSubdomainsOverview(ctx, projectID, norm, key)
	}
}

func (s *Service) fetchSubfolderOverview(
	ctx context.Context,
	norm NormalizedTarget,
	cacheKey string,
) (BacklinksOverviewResult, error) {
	sfFilter := BuildSubfolderFilter("url_to", norm.Host, norm.Path)
	if len(sfFilter) == 0 {
		return BacklinksOverviewResult{}, fmt.Errorf("%w: subfolder target requires non-empty host and path", domain.ErrValidation)
	}

	buildReq := func(mode string) map[string]any {
		req := commonBacklinksPayload(norm, "live")
		req["mode"] = mode
		req["limit"] = 1
		req["filters"] = sfFilter
		return req
	}

	var (
		wg             sync.WaitGroup
		asIsTotal      *int64
		asIsHasData    bool
		asIsErr        error
		onePerDomTotal *int64
		onePerDomHas   bool
		onePerDomErr   error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		asIsTotal, asIsHasData, asIsErr = s.fetchBacklinksTotalCount(
			scopedSubCallContext(ctx, "as_is"),
			buildReq("as_is"),
		)
	}()
	go func() {
		defer wg.Done()
		onePerDomTotal, onePerDomHas, onePerDomErr = s.fetchBacklinksTotalCount(
			scopedSubCallContext(ctx, "one_per_domain"),
			buildReq("one_per_domain"),
		)
	}()
	wg.Wait()

	if asIsErr != nil {
		return BacklinksOverviewResult{}, asIsErr
	}
	if onePerDomErr != nil {
		return BacklinksOverviewResult{}, onePerDomErr
	}

	res := BacklinksOverviewResult{
		Target:            norm.APITarget,
		DisplayTarget:     norm.DisplayTarget,
		Scope:             norm.Scope,
		IncludeSubdomains: norm.IncludeSubdomains,
		Path:              norm.Path,
		HasData:           asIsHasData || onePerDomHas,
		Summary: BacklinksSummaryMetrics{
			Backlinks:        asIsTotal,
			ReferringDomains: onePerDomTotal,
		},
		Trends:        []BacklinksTrendPoint{},
		NewLostTrends: []BacklinksNewLostPoint{},
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	s.writeCache(CacheNamespaceOverview, cacheKey, res)
	return res, nil
}

func (s *Service) fetchBacklinksTotalCount(ctx context.Context, taskReq map[string]any) (*int64, bool, error) {
	var (
		total   *int64
		hasData bool
	)
	_, err := s.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductBacklinks,
		Operation:     external.OperationBacklinksRows,
		Method:        http.MethodPost,
		Path:          dfsBacklinksRowsPath,
		Body:          []map[string]any{taskReq},
		EstimateInput: external.EstimateInput{Rows: 1},
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		total, hasData, dErr = decodeTotalCountOnlyTask(task)
		return dErr
	})
	if err != nil {
		return nil, false, err
	}
	return total, hasData, nil
}

func (s *Service) fetchExactURLOverview(
	ctx context.Context,
	norm NormalizedTarget,
	cacheKey string,
) (BacklinksOverviewResult, error) {
	summary, hasData, err := s.fetchSummaryOnly(ctx, norm)
	if err != nil {
		return BacklinksOverviewResult{}, err
	}
	res := BacklinksOverviewResult{
		Target:            norm.APITarget,
		DisplayTarget:     norm.DisplayTarget,
		Scope:             norm.Scope,
		IncludeSubdomains: norm.IncludeSubdomains,
		Path:              norm.Path,
		HasData:           hasData,
		Summary:           summary,
		Trends:            []BacklinksTrendPoint{},
		NewLostTrends:     []BacklinksNewLostPoint{},
		FetchedAt:         s.nowUTC(),
		CacheHit:          false,
	}
	s.writeCache(CacheNamespaceOverview, cacheKey, res)
	return res, nil
}

func (s *Service) fetchDomainOrSubdomainsOverview(
	ctx context.Context,
	projectID uuid.UUID,
	norm NormalizedTarget,
	cacheKey string,
) (BacklinksOverviewResult, error) {
	dateFrom, dateTo := s.defaultHistoryWindow()
	histKey, err := historyCacheKey(projectID, norm, dateFrom, dateTo)
	if err != nil {
		return BacklinksOverviewResult{}, err
	}

	var (
		wg        sync.WaitGroup
		summary   BacklinksSummaryMetrics
		hasData   bool
		sumErr    error
		histRows  []BacklinksHistoryRow
		histErr   error
		histHit   bool
		cachedHis BacklinksHistoryResult
	)
	if s.readCache(CacheNamespaceHistory, histKey, &cachedHis) {
		histHit = true
		histRows = cachedHis.Rows
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		summary, hasData, sumErr = s.fetchSummaryOnly(scopedSubCallContext(ctx, "summary"), norm)
	}()
	go func() {
		defer wg.Done()
		if histHit {
			return
		}
		var hRes BacklinksHistoryResult
		hRes, histErr = s.fetchHistory(scopedSubCallContext(ctx, "history"), projectID, norm, dateFrom, dateTo)
		if histErr == nil {
			histRows = hRes.Rows
		}
	}()
	wg.Wait()

	if sumErr != nil {
		return BacklinksOverviewResult{}, sumErr
	}

	historyDegraded := false
	if histErr != nil {
		if IsSubdomain(norm.Host) && !isHardHistoryError(histErr) {
			historyDegraded = true
			histRows = nil
			s.logger.Warn("backlinks history degraded to empty series on subdomain",
				"target", norm.APITarget,
				"scope", string(norm.Scope),
				"error", histErr,
			)
		} else {
			return BacklinksOverviewResult{}, histErr
		}
	}

	trends := make([]BacklinksTrendPoint, 0, len(histRows)+1)
	newLost := make([]BacklinksNewLostPoint, 0, len(histRows))
	for _, row := range histRows {
		trends = append(trends, BacklinksTrendPoint{
			Date:             row.Date,
			Backlinks:        cloneInt64Ptr(row.Backlinks),
			ReferringDomains: cloneInt64Ptr(row.ReferringDomains),
			Rank:             cloneIntPtr(row.Rank),
		})
		newLost = append(newLost, BacklinksNewLostPoint{
			Date:                 row.Date,
			NewBacklinks:         cloneInt64Ptr(row.NewBacklinks),
			LostBacklinks:        cloneInt64Ptr(row.LostBacklinks),
			NewReferringDomains:  cloneInt64Ptr(row.NewReferringDomains),
			LostReferringDomains: cloneInt64Ptr(row.LostReferringDomains),
		})
	}

	// Append today's summary point ONLY when len(history) > 0 && include_subdomains == true.
	if len(histRows) > 0 && norm.IncludeSubdomains && hasData {
		todayDate := s.nowUTC().Format("2006-01-02")
		if trends[len(trends)-1].Date != todayDate {
			trends = append(trends, BacklinksTrendPoint{
				Date:             todayDate,
				Backlinks:        cloneInt64Ptr(summary.Backlinks),
				ReferringDomains: cloneInt64Ptr(summary.ReferringDomains),
				Rank:             cloneIntPtr(summary.Rank),
			})
		}
	}

	res := BacklinksOverviewResult{
		Target:            norm.APITarget,
		DisplayTarget:     norm.DisplayTarget,
		Scope:             norm.Scope,
		IncludeSubdomains: norm.IncludeSubdomains,
		Path:              norm.Path,
		HasData:           hasData,
		Summary:           summary,
		Trends:            trends,
		NewLostTrends:     newLost,
		FetchedAt:         s.nowUTC(),
		CacheHit:          false,
	}
	if !historyDegraded {
		s.writeCache(CacheNamespaceOverview, cacheKey, res)
	}
	return res, nil
}

func (s *Service) fetchSummaryOnly(ctx context.Context, norm NormalizedTarget) (BacklinksSummaryMetrics, bool, error) {
	taskReq := commonBacklinksPayload(norm, "live")
	var (
		metrics BacklinksSummaryMetrics
		hasData bool
	)
	_, err := s.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductBacklinks,
		Operation:     external.OperationBacklinksSummary,
		Method:        http.MethodPost,
		Path:          dfsBacklinksSummaryPath,
		Body:          []map[string]any{taskReq},
		EstimateInput: external.EstimateInput{},
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		metrics, hasData, dErr = decodeSummaryTask(task)
		return dErr
	})
	if err != nil {
		return BacklinksSummaryMetrics{}, false, err
	}
	return metrics, hasData, nil
}

func (s *Service) fetchHistory(
	ctx context.Context,
	projectID uuid.UUID,
	norm NormalizedTarget,
	dateFrom, dateTo string,
) (BacklinksHistoryResult, error) {
	taskReq := map[string]any{
		"target":     norm.APITarget,
		"date_from":  dateFrom,
		"date_to":    dateTo,
		"rank_scale": dfsRankScaleOneHundred,
	}
	var rows []BacklinksHistoryRow
	_, err := s.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductBacklinks,
		Operation:     external.OperationBacklinksHistory,
		Method:        http.MethodPost,
		Path:          dfsBacklinksHistoryPath,
		Body:          []map[string]any{taskReq},
		EstimateInput: external.EstimateInput{DateFrom: dateFrom, DateTo: dateTo},
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rows, dErr = decodeHistoryTask(task)
		return dErr
	})
	if err != nil {
		return BacklinksHistoryResult{}, err
	}
	if rows == nil {
		rows = []BacklinksHistoryRow{}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].Date < rows[j].Date
	})

	res := BacklinksHistoryResult{
		Target:    norm.APITarget,
		Scope:     norm.Scope,
		DateFrom:  dateFrom,
		DateTo:    dateTo,
		Rows:      rows,
		FetchedAt: s.nowUTC(),
		CacheHit:  false,
	}
	if key, kErr := historyCacheKey(projectID, norm, dateFrom, dateTo); kErr == nil {
		s.writeCache(CacheNamespaceHistory, key, res)
	}
	return res, nil
}

type resolvedReferringDomainsParams struct {
	norm      NormalizedTarget
	page      int
	pageSize  int
	offset    int
	dfsSort   string
	sortOrder string
	hideSpam  bool
	filterAST any
	cacheKey  string
}

func resolveReferringDomainsParams(
	projectID uuid.UUID,
	norm NormalizedTarget,
	in ListReferringDomainsInput,
) (resolvedReferringDomainsParams, error) {
	if norm.Scope == ScopeSubfolder {
		return resolvedReferringDomainsParams{}, fmt.Errorf(
			"%w: Referring domains cannot be broken down for a subfolder; choose subdomains, domain, or exact_url instead",
			domain.ErrValidation,
		)
	}
	page, pageSize, offset, err := resolvePagination(in.Page, in.PageSize)
	if err != nil {
		return resolvedReferringDomainsParams{}, err
	}
	canonicalSort, dfsSort, err := resolveReferringDomainsSortField(in.SortField)
	if err != nil {
		return resolvedReferringDomainsParams{}, err
	}
	sortOrder, err := resolveSortOrder(in.SortOrder)
	if err != nil {
		return resolvedReferringDomainsParams{}, err
	}
	hideSpam := resolveHideSpam(in.HideSpam)
	filterAST, _, err := BuildReferringDomainsFilter(hideSpam, in.Filters)
	if err != nil {
		return resolvedReferringDomainsParams{}, err
	}
	key, err := marshalCacheKey(map[string]any{
		"project_id":         projectID.String(),
		"api_target":         norm.APITarget,
		"scope":              string(norm.Scope),
		"include_subdomains": norm.IncludeSubdomains,
		"path":               norm.Path,
		"page":               page,
		"page_size":          pageSize,
		"sort":               canonicalSort,
		"order":              sortOrder,
		"filters":            filterAST,
		"hide_spam":          hideSpam,
	})
	if err != nil {
		return resolvedReferringDomainsParams{}, err
	}
	return resolvedReferringDomainsParams{
		norm:      norm,
		page:      page,
		pageSize:  pageSize,
		offset:    offset,
		dfsSort:   dfsSort,
		sortOrder: sortOrder,
		hideSpam:  hideSpam,
		filterAST: filterAST,
		cacheKey:  key,
	}, nil
}

func (s *Service) fetchReferringDomains(
	ctx context.Context,
	p resolvedReferringDomainsParams,
) (ReferringDomainsPage, error) {
	taskReq := commonBacklinksPayload(p.norm, "live")
	taskReq["limit"] = p.pageSize
	taskReq["offset"] = p.offset
	taskReq["order_by"] = []string{p.dfsSort + "," + p.sortOrder}
	if p.filterAST != nil {
		taskReq["filters"] = p.filterAST
	}

	var (
		rows       []ReferringDomainRow
		totalCount *int64
	)
	_, err := s.dfs.DoPaid(ctx, external.PaidCallRequest{
		Product:       external.ProductBacklinks,
		Operation:     external.OperationBacklinksReferringDomains,
		Method:        http.MethodPost,
		Path:          dfsBacklinksReferringDomainsPath,
		Body:          []map[string]any{taskReq},
		EstimateInput: external.EstimateInput{Rows: p.pageSize},
		Retryable:     true,
	}, func(task external.DataForSEOTask) error {
		var dErr error
		rows, totalCount, dErr = decodeReferringDomainsTask(task)
		return dErr
	})
	if err != nil {
		return ReferringDomainsPage{}, err
	}
	if rows == nil {
		rows = []ReferringDomainRow{}
	}

	res := ReferringDomainsPage{
		Target:        p.norm.APITarget,
		DisplayTarget: p.norm.DisplayTarget,
		Scope:         p.norm.Scope,
		HideSpam:      p.hideSpam,
		Rows:          rows,
		TotalCount:    totalCount,
		HasMore:       computeHasMore(p.offset, len(rows), p.pageSize, totalCount),
		Page:          p.page,
		PageSize:      p.pageSize,
		FetchedAt:     s.nowUTC(),
		CacheHit:      false,
	}
	s.writeCache(CacheNamespaceDomains, p.cacheKey, res)
	return res, nil
}

// --- Payload, Cache & Validation Helpers ---

func commonBacklinksPayload(norm NormalizedTarget, status string) map[string]any {
	return map[string]any{
		"target":                     norm.APITarget,
		"include_subdomains":         norm.IncludeSubdomains,
		"include_indirect_links":     true,
		"exclude_internal_backlinks": true,
		"backlinks_status_type":      status,
		"rank_scale":                 dfsRankScaleOneHundred,
	}
}

func isHardHistoryError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, domain.ErrExternalAuth) ||
		errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrEstimateOnly) ||
		errors.Is(err, domain.ErrExternalNotConfigured) ||
		errors.Is(err, domain.ErrExternalBalance) ||
		errors.Is(err, domain.ErrBlockedTarget) ||
		errors.Is(err, context.Canceled)
}

func scopedSubCallContext(ctx context.Context, suffix string) context.Context {
	opts := external.CallOptionsFromContext(ctx)
	if trimmed := strings.TrimSpace(opts.IdempotencyKey); trimmed != "" {
		return external.WithIdempotencyKey(ctx, trimmed+":"+suffix)
	}
	return ctx
}

func (s *Service) readCache(namespace, key string, out any) bool {
	if s == nil || s.cache == nil {
		return false
	}
	hit, err := s.cache.Get(namespace, key, CacheSchemaVersion, out)
	if err != nil {
		s.logger.Warn("backlinks filecache read failed", "namespace", namespace, "error", err)
		return false
	}
	return hit
}

func (s *Service) writeCache(namespace, key string, payload any) {
	if s == nil || s.cache == nil {
		return
	}
	if err := s.cache.Set(namespace, key, CacheSchemaVersion, CacheTTL, payload); err != nil {
		s.logger.Warn("backlinks filecache write failed", "namespace", namespace, "error", err)
	}
}

func overviewCacheKey(projectID uuid.UUID, norm NormalizedTarget) (string, error) {
	return marshalCacheKey(map[string]any{
		"project_id":         projectID.String(),
		"api_target":         norm.APITarget,
		"scope":              string(norm.Scope),
		"include_subdomains": norm.IncludeSubdomains,
		"path":               norm.Path,
	})
}

func historyCacheKey(projectID uuid.UUID, norm NormalizedTarget, dateFrom, dateTo string) (string, error) {
	return marshalCacheKey(map[string]any{
		"project_id":         projectID.String(),
		"api_target":         norm.APITarget,
		"scope":              string(norm.Scope),
		"include_subdomains": norm.IncludeSubdomains,
		"path":               norm.Path,
		"date_from":          dateFrom,
		"date_to":            dateTo,
	})
}

func marshalCacheKey(fields map[string]any) (string, error) {
	b, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("backlinks: marshal cache key: %w", err)
	}
	return string(b), nil
}

func resolveHideSpam(ptr *bool) bool {
	if ptr == nil {
		return true
	}
	return *ptr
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

func resolveBacklinksMode(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "one_per_domain", nil
	}
	switch trimmed {
	case "one_per_domain", "as_is":
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported mode %q (allowed: one_per_domain, as_is)", domain.ErrValidation, raw)
	}
}

func resolveBacklinksStatus(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "live", nil
	}
	switch trimmed {
	case "live", "lost", "all":
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported status %q (allowed: live, lost, all)", domain.ErrValidation, raw)
	}
}

func resolveSortOrder(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "desc", nil
	}
	switch trimmed {
	case "asc", "desc":
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: unsupported sort_order %q (allowed: asc, desc)", domain.ErrValidation, raw)
	}
}

func resolveBacklinksSortField(raw string) (canonical, dfsField string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "first_seen", "first_seen", nil
	}
	switch strings.ToLower(trimmed) {
	case "rank":
		return "rank", "rank", nil
	case "domain_rank", "domainrank":
		return "domain_rank", "domain_from_rank", nil
	case "spam_score", "spamscore":
		return "spam_score", "backlink_spam_score", nil
	case "first_seen", "firstseen":
		return "first_seen", "first_seen", nil
	default:
		return "", "", fmt.Errorf("%w: unsupported sort_field %q (allowed: rank, domain_rank, spam_score, first_seen)", domain.ErrValidation, raw)
	}
}

func resolveReferringDomainsSortField(raw string) (canonical, dfsField string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "backlinks", "backlinks", nil
	}
	switch strings.ToLower(trimmed) {
	case "domain":
		return "domain", "domain", nil
	case "backlinks":
		return "backlinks", "backlinks", nil
	case "referring_pages", "referringpages":
		return "referring_pages", "referring_pages", nil
	case "rank":
		return "rank", "rank", nil
	case "spam_score", "spamscore":
		return "spam_score", "backlinks_spam_score", nil
	case "first_seen", "firstseen":
		return "first_seen", "first_seen", nil
	case "broken_backlinks", "brokenbacklinks":
		return "broken_backlinks", "broken_backlinks", nil
	default:
		return "", "", fmt.Errorf("%w: unsupported sort_field %q", domain.ErrValidation, raw)
	}
}

func resolveTopPagesSortField(raw string) (canonical, dfsField string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "backlinks", "backlinks", nil
	}
	switch strings.ToLower(trimmed) {
	case "backlinks":
		return "backlinks", "backlinks", nil
	case "referring_domains", "referringdomains":
		return "referring_domains", "referring_domains", nil
	case "rank":
		return "rank", "rank", nil
	case "broken_backlinks", "brokenbacklinks":
		return "broken_backlinks", "broken_backlinks", nil
	default:
		return "", "", fmt.Errorf("%w: unsupported sort_field %q", domain.ErrValidation, raw)
	}
}

func parseStrictISODate(label, raw string) (time.Time, error) {
	if len(raw) != 10 {
		return time.Time{}, fmt.Errorf("%w: %s %q must use YYYY-MM-DD format", domain.ErrValidation, label, raw)
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid %s %q (expected YYYY-MM-DD)", domain.ErrValidation, label, raw)
	}
	return t.UTC(), nil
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

func normalizeOverviewSlices(res *BacklinksOverviewResult) {
	if res.Trends == nil {
		res.Trends = []BacklinksTrendPoint{}
	}
	if res.NewLostTrends == nil {
		res.NewLostTrends = []BacklinksNewLostPoint{}
	}
}

func normalizeBacklinksRowsSlices(res *BacklinksRowsPage) {
	if res.Rows == nil {
		res.Rows = []BacklinkRow{}
	}
	for i := range res.Rows {
		if res.Rows[i].RelAttributes == nil {
			res.Rows[i].RelAttributes = []string{}
		}
	}
}

func normalizeReferringDomainsSlices(res *ReferringDomainsPage) {
	if res.Rows == nil {
		res.Rows = []ReferringDomainRow{}
	}
}

// --- Flexible JSON Numeric & Upstream Decoding Helpers ---

// flexInt decodes JSON integers or whole/rounded JSON floats and nulls cleanly so
// upstream numeric representation jitter never causes charged parse errors.
type flexInt struct {
	Val   int
	Valid bool
}

func (f *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.Val = 0
		f.Valid = false
		return nil
	}
	var i int64
	if err := json.Unmarshal(trimmed, &i); err == nil {
		if i < math.MinInt || i > math.MaxInt {
			return fmt.Errorf("integer value %d out of range", i)
		}
		f.Val = int(i)
		f.Valid = true
		return nil
	}
	var fl float64
	if err := json.Unmarshal(trimmed, &fl); err != nil {
		return err
	}
	if math.IsNaN(fl) || math.IsInf(fl, 0) {
		return fmt.Errorf("non-finite numeric value")
	}
	rounded := math.Round(fl)
	if rounded < float64(math.MinInt) || rounded >= float64(uint64(math.MaxInt)+1) {
		return fmt.Errorf("float value %v out of int range", fl)
	}
	f.Val = int(rounded)
	f.Valid = true
	return nil
}

func (f flexInt) Ptr() *int {
	if !f.Valid {
		return nil
	}
	v := f.Val
	return &v
}

// flexInt64 decodes JSON 64-bit integers or whole/rounded JSON floats and nulls cleanly.
type flexInt64 struct {
	Val   int64
	Valid bool
}

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.Val = 0
		f.Valid = false
		return nil
	}
	var i int64
	if err := json.Unmarshal(trimmed, &i); err == nil {
		f.Val = i
		f.Valid = true
		return nil
	}
	var fl float64
	if err := json.Unmarshal(trimmed, &fl); err != nil {
		return err
	}
	if math.IsNaN(fl) || math.IsInf(fl, 0) {
		return fmt.Errorf("non-finite numeric value")
	}
	rounded := math.Round(fl)
	if rounded < -9223372036854775808.0 || rounded >= 9223372036854775808.0 {
		return fmt.Errorf("float value %v out of int64 range", fl)
	}
	f.Val = int64(rounded)
	f.Valid = true
	return nil
}

func (f flexInt64) Ptr() *int64 {
	if !f.Valid {
		return nil
	}
	v := f.Val
	return &v
}

func convertFlexInt64Map(src map[string]flexInt64) map[string]int64 {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]int64, len(src))
	for k, v := range src {
		if !v.Valid {
			continue
		}
		cleanKey := domain.SanitizeNUL(k)
		if cleanKey == "" {
			continue
		}
		out[cleanKey] = v.Val
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func firstNonNullResult(task external.DataForSEOTask) (json.RawMessage, bool) {
	if len(task.Result) == 0 {
		return nil, false
	}
	trimmed := bytes.TrimSpace(task.Result[0])
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	return trimmed, true
}

type rawSummaryResult struct {
	Rank                     flexInt              `json:"rank"`
	Backlinks                flexInt64            `json:"backlinks"`
	ReferringDomains         flexInt64            `json:"referring_domains"`
	ReferringMainDomains     flexInt64            `json:"referring_main_domains"`
	ReferringPages           flexInt64            `json:"referring_pages"`
	ReferringIPs             flexInt64            `json:"referring_ips"`
	ReferringSubnets         flexInt64            `json:"referring_subnets"`
	BrokenBacklinks          flexInt64            `json:"broken_backlinks"`
	BrokenPages              flexInt64            `json:"broken_pages"`
	BacklinksSpamScore       flexInt              `json:"backlinks_spam_score"`
	SpamScore                flexInt              `json:"spam_score"`
	TargetSpamScore          flexInt              `json:"target_spam_score"`
	FirstSeen                *string              `json:"first_seen"`
	NewBacklinks             flexInt64            `json:"new_backlinks"`
	LostBacklinks            flexInt64            `json:"lost_backlinks"`
	NewReferringDomains      flexInt64            `json:"new_referring_domains"`
	NewRefferingDomains      flexInt64            `json:"new_reffering_domains"`
	LostReferringDomains     flexInt64            `json:"lost_referring_domains"`
	LostRefferingDomains     flexInt64            `json:"lost_reffering_domains"`
	ReferringLinksTypes      map[string]flexInt64 `json:"referring_links_types"`
	ReferringLinksAttributes map[string]flexInt64 `json:"referring_links_attributes"`
	ReferringLinksTLD        map[string]flexInt64 `json:"referring_links_tld"`
}

func decodeSummaryTask(task external.DataForSEOTask) (BacklinksSummaryMetrics, bool, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return BacklinksSummaryMetrics{}, false, nil
	}
	var raw rawSummaryResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return BacklinksSummaryMetrics{}, false, fmt.Errorf("decode backlinks summary: %w", err)
	}
	return BacklinksSummaryMetrics{
		Rank:                     raw.Rank.Ptr(),
		Backlinks:                raw.Backlinks.Ptr(),
		ReferringDomains:         raw.ReferringDomains.Ptr(),
		ReferringMainDomains:     raw.ReferringMainDomains.Ptr(),
		ReferringPages:           raw.ReferringPages.Ptr(),
		ReferringIPs:             raw.ReferringIPs.Ptr(),
		ReferringSubnets:         raw.ReferringSubnets.Ptr(),
		BrokenBacklinks:          raw.BrokenBacklinks.Ptr(),
		BrokenPages:              raw.BrokenPages.Ptr(),
		SpamScore:                coalesceIntPtr(raw.BacklinksSpamScore.Ptr(), raw.SpamScore.Ptr(), raw.TargetSpamScore.Ptr()),
		FirstSeen:                trimStringPtr(raw.FirstSeen),
		NewBacklinks:             raw.NewBacklinks.Ptr(),
		LostBacklinks:            raw.LostBacklinks.Ptr(),
		NewReferringDomains:      coalesceInt64Ptr(raw.NewReferringDomains.Ptr(), raw.NewRefferingDomains.Ptr()),
		LostReferringDomains:     coalesceInt64Ptr(raw.LostReferringDomains.Ptr(), raw.LostRefferingDomains.Ptr()),
		ReferringLinksTypes:      convertFlexInt64Map(raw.ReferringLinksTypes),
		ReferringLinksAttributes: convertFlexInt64Map(raw.ReferringLinksAttributes),
		ReferringLinksTLD:        convertFlexInt64Map(raw.ReferringLinksTLD),
	}, true, nil
}

type rawTotalCountOnly struct {
	TotalCount flexInt64 `json:"total_count"`
}

func decodeTotalCountOnlyTask(task external.DataForSEOTask) (*int64, bool, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return nil, false, nil
	}
	var raw rawTotalCountOnly
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, false, fmt.Errorf("decode backlinks total_count: %w", err)
	}
	return raw.TotalCount.Ptr(), raw.TotalCount.Valid, nil
}

type rawBacklinkItem struct {
	Type               string    `json:"type"`
	DomainFrom         string    `json:"domain_from"`
	URLFrom            string    `json:"url_from"`
	URLTo              string    `json:"url_to"`
	DomainFromRank     flexInt   `json:"domain_from_rank"`
	PageFromRank       flexInt   `json:"page_from_rank"`
	Rank               flexInt   `json:"rank"`
	BacklinkSpamScore  flexInt   `json:"backlink_spam_score"`
	BacklinksSpamScore flexInt   `json:"backlinks_spam_score"`
	Dofollow           *bool     `json:"dofollow"`
	Anchor             string    `json:"anchor"`
	PageFromTitle      string    `json:"page_from_title"`
	FirstSeen          *string   `json:"first_seen"`
	LastSeen           *string   `json:"last_seen"`
	LastVisited        *string   `json:"last_visited"`
	LostDate           *string   `json:"lost_date"`
	IsNew              *bool     `json:"is_new"`
	IsLost             *bool     `json:"is_lost"`
	IsBroken           *bool     `json:"is_broken"`
	RelAttributes      *[]string `json:"rel_attributes"`
	Attributes         *[]string `json:"attributes"`
	LinksCount         flexInt   `json:"links_count"`
}

type rawBacklinksListResult struct {
	TotalCount flexInt64          `json:"total_count"`
	Items      []*rawBacklinkItem `json:"items"`
}

func decodeBacklinksRowsTask(task external.DataForSEOTask) ([]BacklinkRow, *int64, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []BacklinkRow{}, nil, nil
	}
	var raw rawBacklinksListResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode backlinks rows: %w", err)
	}
	rows := make([]BacklinkRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		lostDate := trimStringPtr(item.LostDate)
		isLost := false
		if item.IsLost != nil {
			isLost = *item.IsLost
		} else if lostDate != nil {
			isLost = true
		}
		rows = append(rows, BacklinkRow{
			Type:           domain.SanitizeNUL(strings.TrimSpace(item.Type)),
			DomainFrom:     domain.SanitizeNUL(strings.TrimSpace(item.DomainFrom)),
			URLFrom:        domain.SanitizeNUL(strings.TrimSpace(item.URLFrom)),
			URLTo:          domain.SanitizeNUL(strings.TrimSpace(item.URLTo)),
			DomainFromRank: item.DomainFromRank.Ptr(),
			PageFromRank:   item.PageFromRank.Ptr(),
			Rank:           item.Rank.Ptr(),
			SpamScore:      coalesceIntPtr(item.BacklinkSpamScore.Ptr(), item.BacklinksSpamScore.Ptr()),
			Dofollow:       derefBool(item.Dofollow),
			Anchor:         domain.SanitizeNUL(item.Anchor),
			PageFromTitle:  domain.SanitizeNUL(item.PageFromTitle),
			FirstSeen:      trimStringPtr(item.FirstSeen),
			LastSeen:       coalesceStringPtr(lostDate, trimStringPtr(item.LastSeen), trimStringPtr(item.LastVisited)),
			LostDate:       lostDate,
			IsNew:          derefBool(item.IsNew),
			IsLost:         isLost,
			IsBroken:       derefBool(item.IsBroken),
			RelAttributes:  coalesceStringSlice(item.RelAttributes, item.Attributes),
			LinksCount:     item.LinksCount.Ptr(),
		})
	}
	return rows, raw.TotalCount.Ptr(), nil
}

type rawReferringDomainItem struct {
	Domain             string    `json:"domain"`
	Rank               flexInt   `json:"rank"`
	Backlinks          flexInt64 `json:"backlinks"`
	ReferringPages     flexInt64 `json:"referring_pages"`
	ReferringIPs       flexInt64 `json:"referring_ips"`
	ReferringSubnets   flexInt64 `json:"referring_subnets"`
	BacklinksSpamScore flexInt   `json:"backlinks_spam_score"`
	BacklinkSpamScore  flexInt   `json:"backlink_spam_score"`
	SpamScore          flexInt   `json:"spam_score"`
	BrokenBacklinks    flexInt64 `json:"broken_backlinks"`
	BrokenPages        flexInt64 `json:"broken_pages"`
	FirstSeen          *string   `json:"first_seen"`
	LostDate           *string   `json:"lost_date"`
}

type rawReferringDomainsResult struct {
	TotalCount flexInt64                 `json:"total_count"`
	Items      []*rawReferringDomainItem `json:"items"`
}

func decodeReferringDomainsTask(task external.DataForSEOTask) ([]ReferringDomainRow, *int64, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []ReferringDomainRow{}, nil, nil
	}
	var raw rawReferringDomainsResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode referring domains: %w", err)
	}
	rows := make([]ReferringDomainRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		rows = append(rows, ReferringDomainRow{
			Domain:           domain.SanitizeNUL(strings.TrimSpace(item.Domain)),
			Rank:             item.Rank.Ptr(),
			Backlinks:        item.Backlinks.Ptr(),
			ReferringPages:   item.ReferringPages.Ptr(),
			ReferringIPs:     item.ReferringIPs.Ptr(),
			ReferringSubnets: item.ReferringSubnets.Ptr(),
			SpamScore:        coalesceIntPtr(item.BacklinksSpamScore.Ptr(), item.BacklinkSpamScore.Ptr(), item.SpamScore.Ptr()),
			BrokenBacklinks:  item.BrokenBacklinks.Ptr(),
			BrokenPages:      item.BrokenPages.Ptr(),
			FirstSeen:        trimStringPtr(item.FirstSeen),
			LostDate:         trimStringPtr(item.LostDate),
		})
	}
	return rows, raw.TotalCount.Ptr(), nil
}

type rawTopPageItem struct {
	URL                  string    `json:"url"`
	Page                 string    `json:"page"`
	Rank                 flexInt   `json:"rank"`
	Backlinks            flexInt64 `json:"backlinks"`
	ReferringDomains     flexInt64 `json:"referring_domains"`
	ReferringMainDomains flexInt64 `json:"referring_main_domains"`
	ReferringPages       flexInt64 `json:"referring_pages"`
	BrokenBacklinks      flexInt64 `json:"broken_backlinks"`
	BacklinksSpamScore   flexInt   `json:"backlinks_spam_score"`
	BacklinkSpamScore    flexInt   `json:"backlink_spam_score"`
	SpamScore            flexInt   `json:"spam_score"`
	FirstSeen            *string   `json:"first_seen"`
}

type rawTopPagesResult struct {
	TotalCount flexInt64         `json:"total_count"`
	Items      []*rawTopPageItem `json:"items"`
}

func decodeTopPagesTask(task external.DataForSEOTask) ([]TopPageRow, *int64, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []TopPageRow{}, nil, nil
	}
	var raw rawTopPagesResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode top pages: %w", err)
	}
	rows := make([]TopPageRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		pageURL := strings.TrimSpace(domain.SanitizeNUL(item.URL))
		if pageURL == "" {
			pageURL = strings.TrimSpace(domain.SanitizeNUL(item.Page))
		}
		rows = append(rows, TopPageRow{
			URL:                  pageURL,
			Rank:                 item.Rank.Ptr(),
			Backlinks:            item.Backlinks.Ptr(),
			ReferringDomains:     item.ReferringDomains.Ptr(),
			ReferringMainDomains: item.ReferringMainDomains.Ptr(),
			ReferringPages:       item.ReferringPages.Ptr(),
			BrokenBacklinks:      item.BrokenBacklinks.Ptr(),
			SpamScore:            coalesceIntPtr(item.BacklinksSpamScore.Ptr(), item.BacklinkSpamScore.Ptr(), item.SpamScore.Ptr()),
			FirstSeen:            trimStringPtr(item.FirstSeen),
		})
	}
	return rows, raw.TotalCount.Ptr(), nil
}

type rawHistoryItem struct {
	Date                 string    `json:"date"`
	Rank                 flexInt   `json:"rank"`
	Backlinks            flexInt64 `json:"backlinks"`
	ReferringDomains     flexInt64 `json:"referring_domains"`
	ReferringMainDomains flexInt64 `json:"referring_main_domains"`
	ReferringPages       flexInt64 `json:"referring_pages"`
	BrokenBacklinks      flexInt64 `json:"broken_backlinks"`
	BacklinksSpamScore   flexInt   `json:"backlinks_spam_score"`
	SpamScore            flexInt   `json:"spam_score"`
	NewBacklinks         flexInt64 `json:"new_backlinks"`
	LostBacklinks        flexInt64 `json:"lost_backlinks"`
	NewReferringDomains  flexInt64 `json:"new_referring_domains"`
	NewRefferingDomains  flexInt64 `json:"new_reffering_domains"`
	LostReferringDomains flexInt64 `json:"lost_referring_domains"`
	LostRefferingDomains flexInt64 `json:"lost_reffering_domains"`
}

type rawHistoryResult struct {
	Items []*rawHistoryItem `json:"items"`
}

func decodeHistoryTask(task external.DataForSEOTask) ([]BacklinksHistoryRow, error) {
	rawBytes, ok := firstNonNullResult(task)
	if !ok {
		return []BacklinksHistoryRow{}, nil
	}
	var raw rawHistoryResult
	if err := json.Unmarshal(rawBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode backlinks history: %w", err)
	}
	rows := make([]BacklinksHistoryRow, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item == nil {
			continue
		}
		rows = append(rows, BacklinksHistoryRow{
			Date:                 normalizeHistoryDate(item.Date),
			Rank:                 item.Rank.Ptr(),
			Backlinks:            item.Backlinks.Ptr(),
			ReferringDomains:     item.ReferringDomains.Ptr(),
			ReferringMainDomains: item.ReferringMainDomains.Ptr(),
			ReferringPages:       item.ReferringPages.Ptr(),
			BrokenBacklinks:      item.BrokenBacklinks.Ptr(),
			SpamScore:            coalesceIntPtr(item.BacklinksSpamScore.Ptr(), item.SpamScore.Ptr()),
			NewBacklinks:         item.NewBacklinks.Ptr(),
			LostBacklinks:        item.LostBacklinks.Ptr(),
			NewReferringDomains:  coalesceInt64Ptr(item.NewReferringDomains.Ptr(), item.NewRefferingDomains.Ptr()),
			LostReferringDomains: coalesceInt64Ptr(item.LostReferringDomains.Ptr(), item.LostRefferingDomains.Ptr()),
		})
	}
	return rows, nil
}

// --- Pointer & String Coalescing Helpers ---

func normalizeHistoryDate(raw string) string {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
	if len(trimmed) >= 10 && trimmed[4] == '-' && trimmed[7] == '-' {
		return trimmed[:10]
	}
	return trimmed
}

func trimStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	trimmed := strings.TrimSpace(domain.SanitizeNUL(*p))
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func coalesceStringPtr(ptrs ...*string) *string {
	for _, p := range ptrs {
		if p != nil && strings.TrimSpace(*p) != "" {
			v := *p
			return &v
		}
	}
	return nil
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

func coalesceInt64Ptr(ptrs ...*int64) *int64 {
	for _, p := range ptrs {
		if p != nil {
			v := *p
			return &v
		}
	}
	return nil
}

func coalesceStringSlice(ptrs ...*[]string) []string {
	for _, p := range ptrs {
		if p != nil && *p != nil {
			out := make([]string, 0, len(*p))
			for _, item := range *p {
				if clean := strings.TrimSpace(domain.SanitizeNUL(item)); clean != "" {
					out = append(out, clean)
				}
			}
			return out
		}
	}
	return []string{}
}

func derefBool(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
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
