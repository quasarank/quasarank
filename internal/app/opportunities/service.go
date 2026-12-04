package opportunities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

// Result sources.
const (
	SourceGSC       = "gsc"
	SourceGSCAndGA4 = "gsc+ga4"
)

// Score ceilings: without GA4 business value the best possible score is 70.
const (
	CeilingWithoutGA4 = 70
	CeilingWithGA4    = 100
)

// gscPageRowLimit is the single Search Analytics page of rows a run considers (Spec 5.2.2).
const gscPageRowLimit = 1000

// cacheKeyNone fills the GA4 segments of the cache key when no GA4 property applies.
const cacheKeyNone = "none"

// Request selects an opportunity leaderboard. StartDate and EndDate are both set or
// both empty (the default window). Limit is normalized by NormalizeLimit.
type Request struct {
	StartDate  string
	EndDate    string
	Limit      int
	RequireGA4 bool
	Refresh    bool
}

// Row is one leaderboard entry. Score is nil (JSON null) for an unscored row.
// The GA4 metrics are nil unless the row joined GA4 data; a joined metric is
// also nil when GA4 restricted it, and RestrictedMetrics then names it.
type Row struct {
	URL                 string                             `json:"url"`
	NormalizedPage      string                             `json:"normalized_page"`
	JoinStatus          string                             `json:"join_status"`
	Action              string                             `json:"action,omitempty"`
	Score               *float64                           `json:"score"`
	Scored              bool                               `json:"scored"`
	ScoreComponents     *domain.OpportunityScoreComponents `json:"score_components"`
	Impressions         int64                              `json:"impressions"`
	Clicks              int64                              `json:"clicks"`
	CTR                 float64                            `json:"ctr"`
	Position            float64                            `json:"position"`
	Sessions            *int64                             `json:"sessions"`
	EngagementRate      *float64                           `json:"engagement_rate"`
	KeyEvents           *float64                           `json:"key_events"`
	SessionKeyEventRate *float64                           `json:"session_key_event_rate"`
	RestrictedMetrics   []string                           `json:"restricted_metrics,omitempty"`
}

// ResolvedRequest echoes the request as the service resolved it. GSCTimeZone is
// always Pacific Time, which fixes Search Console's day boundaries; GA4TimeZone
// is the bound property's time zone, which anchors the default window, and is
// nil (JSON null) when no GA4 property is bound.
type ResolvedRequest struct {
	StartDate     string  `json:"start_date"`
	EndDate       string  `json:"end_date"`
	GSCTimeZone   string  `json:"gsc_time_zone"`
	GA4TimeZone   *string `json:"ga4_time_zone"`
	SiteURL       string  `json:"site_url"`
	GA4PropertyID *string `json:"ga4_property_id"`
	Limit         int     `json:"limit"`
	RequireGA4    bool    `json:"require_ga4"`
}

// Scoring describes how the rows were scored. Ceiling is CeilingWithoutGA4 or CeilingWithGA4.
type Scoring struct {
	Formula             string `json:"formula"`
	BusinessValueMetric string `json:"business_value_metric"`
	EngagementFallback  bool   `json:"engagement_fallback"`
	GA4Connected        bool   `json:"ga4_connected"`
	ScoreDataLimited    bool   `json:"score_data_limited"`
	Ceiling             int    `json:"ceiling"`
}

// Coverage counts the inputs behind a leaderboard. GA4RowsConsidered counts every
// fetched GA4 row, invalid ones included.
type Coverage struct {
	GSCRowsConsidered int `json:"gsc_rows_considered"`
	GA4RowsConsidered int `json:"ga4_rows_considered"`
	GSCCandidatePages int `json:"gsc_candidate_pages"`
	JoinedPages       int `json:"joined_pages"`
	GSCOnlyPages      int `json:"gsc_only_pages"`
	UnmatchedGA4Rows  int `json:"unmatched_ga4_rows"`
	InvalidGA4Rows    int `json:"invalid_ga4_rows"`
}

// Truncated reports which inputs or outputs hit a limit.
type Truncated struct {
	GSC        bool `json:"gsc"`
	GA4        bool `json:"ga4"`
	Candidates bool `json:"candidates"`
}

// Meta is the scorer execution metadata. Degraded is always serialized.
type Meta struct {
	ProviderVersion string `json:"provider_version"`
	LatencyMS       int64  `json:"latency_ms"`
	Degraded        bool   `json:"degraded"`
}

// Result is the search-opportunities response (Spec 7.1) plus Cached.
type Result struct {
	Source             string          `json:"source"`
	Request            ResolvedRequest `json:"request"`
	RowCount           int             `json:"row_count"`
	TotalCandidateRows int             `json:"total_candidate_rows"`
	Rows               []Row           `json:"rows"`
	Scoring            Scoring         `json:"scoring"`
	Coverage           Coverage        `json:"coverage"`
	Truncated          Truncated       `json:"truncated"`
	Warnings           []string        `json:"warnings"`
	ReportMetadata     json.RawMessage `json:"report_metadata,omitempty"`
	Quota              json.RawMessage `json:"quota,omitempty"`
	Meta               Meta            `json:"meta"`
	Cached             bool            `json:"cached"`
}

// ServiceOption configures a Service.
type ServiceOption func(*Service)

// WithClock sets the clock that anchors the default window.
func WithClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithLogger sets the logger for cache read and write failures.
func WithLogger(logger *slog.Logger) ServiceOption {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// Service builds opportunity leaderboards from Search Console page data joined
// with GA4 organic landing pages, always scoring through the registry's
// search.opportunity_scorer slot (Spec 5.4, Spec 20 4).
type Service struct {
	gsc     gsc.GSCReader
	ga4     GA4LandingPageSource
	scorers ScorerRegistry
	cache   *filecache.Store
	now     func() time.Time
	logger  *slog.Logger
}

// NewService wires the opportunity service. The Search Console reader, the GA4
// source and the scorer registry are required (A20-8); a nil cache disables
// result caching.
func NewService(gscReader gsc.GSCReader, ga4 GA4LandingPageSource, scorers ScorerRegistry, cache *filecache.Store, opts ...ServiceOption) (*Service, error) {
	switch {
	case gscReader == nil:
		return nil, errors.New("opportunities: a Search Console reader is required")
	case ga4 == nil:
		return nil, errors.New("opportunities: a GA4 landing-page source is required")
	case scorers == nil:
		return nil, errors.New("opportunities: a scorer registry is required")
	}
	s := &Service{
		gsc:     gscReader,
		ga4:     ga4,
		scorers: scorers,
		cache:   cache,
		now:     time.Now,
		logger:  slog.New(slog.DiscardHandler),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// GetOpportunities returns the project's opportunity leaderboard (Spec 20 4.1-4.3).
//
// It requires a connected Search Console account with a bound site
// (domain.ErrNotConnected, domain.ErrPropertyNotSelected) and then resolves the
// bound GA4 property before any fetch, because the property's time zone anchors
// the default window. With RequireGA4, a missing GA4 connection is
// domain.ErrNotConnected and an unbound one domain.ErrPropertyNotSelected.
//
// One page of final GSC web page rows and the GA4 organic landing pages are
// fetched in parallel. GSC positions in [4, 20] become candidates. With GA4 data
// the candidates are joined to the GA4 pages and scored in Mode A; without a
// bound property they are scored in Mode B. In optional mode any GA4 failure
// falls back to Mode B with ga4_unavailable_fallback and never cancels the GSC
// fetch (D8); with RequireGA4 it is returned.
//
// Results are cached under a key versioned by both connections, the request and
// the scorer mode. Degraded (local fallback) results and GA4 fallbacks are never
// cached, and Refresh bypasses the cache read.
func (s *Service) GetOpportunities(ctx context.Context, projectID uuid.UUID, req Request) (Result, error) {
	explicitStart, explicitEnd, err := s.explicitWindow(req)
	if err != nil {
		return Result{}, err
	}

	summary, err := s.gsc.GetConnectionSummary(ctx, projectID)
	if err != nil {
		return Result{}, err
	}
	if !summary.Connected {
		return Result{}, fmt.Errorf("%w: gsc_not_connected: connect Search Console for this project", domain.ErrNotConnected)
	}
	if summary.SiteURL == nil || *summary.SiteURL == "" {
		return Result{}, fmt.Errorf("%w: select a Search Console site for this project", domain.ErrPropertyNotSelected)
	}
	siteURL := *summary.SiteURL

	ga4, err := s.resolveGA4(ctx, projectID, req.RequireGA4)
	if err != nil {
		return Result{}, err
	}

	anchorTZ := DefaultAnchorTimeZone
	if ga4.bound && ga4.property.PropertyTimeZone != "" {
		anchorTZ = ga4.property.PropertyTimeZone
	}
	startDate, endDate := explicitStart, explicitEnd
	if startDate == "" {
		if startDate, endDate, err = ResolveWindow(s.now(), anchorTZ); err != nil {
			return Result{}, err
		}
	}
	limit := NormalizeLimit(req.Limit)
	mode := s.scorers.StatusSnapshot()[domain.CapSearchOpportunityScorer]
	key := cacheKey(projectID, siteURL, summary, ga4, startDate, endDate, limit, req.RequireGA4, mode)

	if !req.Refresh && !ga4.unavailable {
		var cached Result
		if s.cacheGet(ctx, key, &cached) {
			cached.Cached = true
			return cached, nil
		}
	}

	f, err := s.fetch(ctx, projectID, ga4.bound, startDate, endDate, req)
	if err != nil {
		return Result{}, err
	}
	// The binding can disappear between GetBoundProperty and the fetch.
	if ga4.bound && f.ga4Err == nil && !f.ga4OK && req.RequireGA4 {
		return Result{}, ga4NotBoundError(ga4.property)
	}
	modeA := ga4.bound && f.ga4Err == nil && f.ga4OK
	unavailable := ga4.unavailable || f.ga4Err != nil

	candidates := candidatesFromRows(f.perf.Rows)
	coverage := Coverage{
		GSCRowsConsidered: len(f.perf.Rows),
		GSCCandidatePages: len(candidates),
		GSCOnlyPages:      len(candidates),
	}
	scored := candidates
	var extra []string
	if modeA {
		idx, invalid := IndexGA4LandingPages(f.ga4.Rows)
		var join JoinCoverage
		scored, join = JoinGA4(candidates, idx)
		coverage.GA4RowsConsidered = len(f.ga4.Rows)
		coverage.JoinedPages = join.JoinedPages
		coverage.GSCOnlyPages = join.GSCOnlyPages
		coverage.UnmatchedGA4Rows = join.UnmatchedGA4Rows
		coverage.InvalidGA4Rows = invalid
		extra = append(extra, f.ga4.Warnings...)
	} else {
		extra = append(extra, WarningGA4NotConnectedFallback)
		if unavailable {
			extra = append(extra, WarningGA4UnavailableFallback)
		}
	}
	if ga4.bound && anchorTZ != DefaultAnchorTimeZone {
		extra = append(extra, WarningSourceTimeZonesDiffer)
	}
	if modeA && len(f.ga4.Rows) == 0 && len(candidates) > 0 {
		extra = append(extra, WarningGA4NoOrganicLandingPages)
	}

	resp, err := s.scorers.OpportunityScorer().Score(ctx, domain.OpportunityScoreRequest{
		ProjectContext: domain.ProjectContextMeta{Domain: siteDomain(siteURL)},
		Payload: domain.OpportunityScorePayload{
			Candidates:   scored,
			GA4Connected: &modeA,
			Limit:        limit,
		},
	})
	if err != nil {
		return Result{}, fmt.Errorf("opportunities: score: %w", err)
	}
	// A stub slot (mode stub, or local without a local scorer) answers not_configured
	// with no items. Surface it instead of an empty leaderboard that would read like
	// an empty property, and never cache it.
	if resp.Status == domain.StatusNotConfigured {
		return Result{}, fmt.Errorf("%w: the %s slot has no active implementation", domain.ErrNotConfigured, domain.CapSearchOpportunityScorer)
	}

	items := slices.Clone(resp.Result.Items)
	SortScoredItems(items)
	items = TruncateScoredItems(items, limit)
	rows := rowsFromItems(items, scored)

	metric := resp.Result.BusinessValueMetric
	if metric == "" {
		metric = MetricNone
	}
	res := Result{
		Source: SourceGSC,
		Request: ResolvedRequest{
			StartDate:   startDate,
			EndDate:     endDate,
			GSCTimeZone: DefaultAnchorTimeZone,
			SiteURL:     siteURL,
			Limit:       limit,
			RequireGA4:  req.RequireGA4,
		},
		RowCount:           len(rows),
		TotalCandidateRows: len(candidates),
		Rows:               rows,
		Scoring: Scoring{
			Formula:             resp.Result.Formula,
			BusinessValueMetric: metric,
			EngagementFallback:  resp.Result.EngagementFallback,
			GA4Connected:        modeA,
			Ceiling:             CeilingWithoutGA4,
		},
		Coverage: coverage,
		Truncated: Truncated{
			GSC:        len(f.perf.Rows) >= gscPageRowLimit,
			Candidates: len(rows) < len(candidates),
		},
		Warnings: mergeWarnings(resp.Result.Warnings, extra...),
		Meta: Meta{
			ProviderVersion: resp.Meta.ProviderVersion,
			LatencyMS:       resp.Meta.LatencyMS,
			Degraded:        resp.Meta.Degraded,
		},
	}
	if ga4.bound {
		propertyID, tz := ga4.property.PropertyID, anchorTZ
		res.Request.GA4PropertyID = &propertyID
		res.Request.GA4TimeZone = &tz
	}
	if modeA {
		res.Source = SourceGSCAndGA4
		res.Scoring.Ceiling = CeilingWithGA4
		res.Scoring.ScoreDataLimited = f.ga4.HasLimitedData
		res.Truncated.GA4 = f.ga4.TotalRowCount > len(f.ga4.Rows)
		res.ReportMetadata = f.ga4.ReportMetadata
		res.Quota = f.ga4.Quota
	}
	// Cache only results that reflect the resolved GA4 state: Mode A, or Mode B
	// for a project without a bound property. GA4 fallbacks are never cached (D8).
	if cacheable := modeA || (!ga4.bound && !unavailable); cacheable && !res.Meta.Degraded {
		s.cacheSet(ctx, key, res)
	}
	return res, nil
}

// ga4Resolution is the GA4 state a run resolved before any fetch.
type ga4Resolution struct {
	property BoundGA4Property
	bound    bool
	// unavailable: reading the binding failed in optional mode (D8).
	unavailable bool
}

// resolveGA4 reads the bound GA4 property and applies the require_ga4 policy.
// In strict mode a read error is returned and a missing or unbound property is
// ga4NotBoundError; in optional mode both resolve to the unbound state, flagged
// unavailable for a read error.
func (s *Service) resolveGA4(ctx context.Context, projectID uuid.UUID, strict bool) (ga4Resolution, error) {
	prop, ok, err := s.ga4.GetBoundProperty(ctx, projectID)
	switch {
	case err != nil && strict:
		return ga4Resolution{}, err
	case err != nil:
		return ga4Resolution{unavailable: true}, nil
	case ok:
		return ga4Resolution{property: prop, bound: true}, nil
	case strict:
		return ga4Resolution{}, ga4NotBoundError(prop)
	default:
		return ga4Resolution{}, nil
	}
}

// ga4NotBoundError is the strict-mode error for a GA4 property that is not
// bound: domain.ErrNotConnected without a GA4 connection, else
// domain.ErrPropertyNotSelected (D4).
func ga4NotBoundError(prop BoundGA4Property) error {
	if prop.ConnectionID == uuid.Nil {
		return fmt.Errorf("%w: ga4_not_connected: require_ga4 needs a connected GA4 property", domain.ErrNotConnected)
	}
	return fmt.Errorf("%w: ga4_property_not_selected: select a GA4 property for this project", domain.ErrPropertyNotSelected)
}

// fetched holds the two parallel fetches of a run. ga4Err is a GA4 error in
// optional mode, where it never fails the run.
type fetched struct {
	perf   gsc.PerformanceResult
	ga4    GA4OpportunityInput
	ga4OK  bool
	ga4Err error
}

// fetch runs the GSC page query and, for a bound property, the GA4 landing-page
// fetch in parallel. A GSC error, or a GA4 error in strict mode, fails the run
// and cancels the other fetch. In optional mode the GA4 goroutine never returns
// its error to the group, so it cannot cancel the GSC fetch; the error is kept
// in ga4Err and decided after Wait (m6).
func (s *Service) fetch(ctx context.Context, projectID uuid.UUID, bound bool, startDate, endDate string, req Request) (fetched, error) {
	var f fetched
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		perf, err := s.gsc.QueryPerformance(gctx, projectID, gsc.PerformanceRequest{
			Dimensions: []string{gsc.DimensionPage},
			Type:       gsc.TypeWeb,
			DataState:  gsc.DataStateFinal,
			StartDate:  startDate,
			EndDate:    endDate,
			RowLimit:   gscPageRowLimit,
			StartRow:   0,
			Refresh:    req.Refresh,
		})
		f.perf = perf
		return err
	})
	if bound {
		g.Go(func() error {
			in, ok, err := s.ga4.FetchOrganicLandingPagesForOpportunities(gctx, projectID, startDate, endDate, req.Refresh)
			if err != nil && req.RequireGA4 {
				return err
			}
			f.ga4, f.ga4OK, f.ga4Err = in, ok, err
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return fetched{}, err
	}
	return f, nil
}

// explicitWindow validates an explicit start/end pair with the Search Console
// date rules (both or neither, YYYY-MM-DD, start <= end, start clamped to the
// 16-month floor). Both results are empty when the request uses the default window.
func (s *Service) explicitWindow(req Request) (string, string, error) {
	if req.StartDate == "" && req.EndDate == "" {
		return "", "", nil
	}
	w, err := gsc.ResolveDateRange(s.now(), "", req.StartDate, req.EndDate)
	if err != nil {
		return "", "", err
	}
	return w.StartDate.Format(time.DateOnly), w.EndDate.Format(time.DateOnly), nil
}

// candidatesFromRows keeps the page rows whose average position lies in
// [MinCandidatePosition, MaxCandidatePosition] (Spec 5.2.4). Rows without a
// position never qualify.
func candidatesFromRows(rows []gsc.PerformanceRow) []domain.OpportunityCandidate {
	out := make([]domain.OpportunityCandidate, 0, len(rows))
	for _, r := range rows {
		if r.Position == nil || *r.Position < MinCandidatePosition || *r.Position > MaxCandidatePosition {
			continue
		}
		page := r.Dimensions[gsc.DimensionPage]
		normalized, _ := NormalizePageKey(page)
		out = append(out, domain.OpportunityCandidate{
			URL:            page,
			NormalizedPage: normalized,
			Impressions:    r.Impressions,
			Clicks:         r.Clicks,
			CTR:            r.CTR,
			Position:       *r.Position,
		})
	}
	return out
}

// rowsFromItems maps scored items to rows. GSC telemetry and the joined GA4
// metrics come from the candidate with the item's URL, so remote scorers that
// echo only url and score still render full rows; an item for an unknown URL
// keeps its own fields. A missing join status follows the candidate's join.
func rowsFromItems(items []domain.OpportunityScoredItem, candidates []domain.OpportunityCandidate) []Row {
	byURL := make(map[string]domain.OpportunityCandidate, len(candidates))
	for _, c := range candidates {
		if _, dup := byURL[c.URL]; !dup {
			byURL[c.URL] = c
		}
	}
	rows := make([]Row, 0, len(items))
	for _, it := range items {
		row := Row{
			URL:             it.URL,
			NormalizedPage:  it.NormalizedPage,
			JoinStatus:      it.JoinStatus,
			Action:          it.Action,
			Scored:          ItemIsScored(it),
			ScoreComponents: it.ScoreComponents,
			Impressions:     it.Impressions,
			Clicks:          it.Clicks,
			CTR:             it.CTR,
			Position:        it.Position,
		}
		c, known := byURL[it.URL]
		if known {
			row.NormalizedPage = c.NormalizedPage
			row.Impressions = c.Impressions
			row.Clicks = c.Clicks
			row.CTR = c.CTR
			row.Position = c.Position
		}
		if known && c.GA4Joined {
			sessions := c.Sessions
			row.Sessions = &sessions
			row.EngagementRate = cloneFloat(c.EngagementRate)
			row.KeyEvents = cloneFloat(c.KeyEvents)
			row.SessionKeyEventRate = cloneFloat(c.SessionKeyEventRate)
			row.RestrictedMetrics = slices.Clone(c.RestrictedMetrics)
		}
		if row.JoinStatus == "" {
			row.JoinStatus = JoinStatusGSCOnly
			if known && c.GA4Joined {
				row.JoinStatus = JoinStatusJoined
			}
		}
		if row.Scored {
			score := it.Score
			row.Score = &score
		}
		rows = append(rows, row)
	}
	return rows
}

// mergeWarnings returns the scorer warnings followed by the extra ones, without
// duplicates and never nil.
func mergeWarnings(scorer []string, extra ...string) []string {
	out := make([]string, 0, len(scorer)+len(extra))
	for _, w := range slices.Concat(scorer, extra) {
		if w != "" && !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// siteDomain derives the project domain sent as scorer context from a Search
// Console site: sc-domain:example.com or a URL-prefix property.
func siteDomain(siteURL string) string {
	if d, ok := strings.CutPrefix(siteURL, "sc-domain:"); ok {
		return strings.ToLower(d)
	}
	u, err := url.Parse(siteURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// cacheKey is the search_opportunities key (Spec 5.3, D13). The GSC and GA4
// connection ids and updated_at values version it, so a disconnect, reconnect
// or rebind on either side is an O(1) miss. The GA4 segments are "none" when no
// GA4 property is bound.
func cacheKey(projectID uuid.UUID, siteURL string, conn gsc.ConnectionSummary, ga4 ga4Resolution, startDate, endDate string, limit int, requireGA4 bool, mode string) string {
	prop, ga4Conn, ga4Ver := cacheKeyNone, cacheKeyNone, cacheKeyNone
	if ga4.bound {
		prop = ga4.property.PropertyID
		ga4Conn = ga4.property.ConnectionID.String()
		ga4Ver = strconv.FormatInt(ga4.property.UpdatedAt.UTC().UnixNano(), 10)
	}
	return strings.Join([]string{
		"v1",
		"project", projectID.String(),
		"site", siteURL,
		"gscconn", conn.ConnectionID.String(),
		"gscver", strconv.FormatInt(conn.UpdatedAt.UTC().UnixNano(), 10),
		"prop", prop,
		"ga4conn", ga4Conn,
		"ga4ver", ga4Ver,
		"start", startDate,
		"end", endDate,
		"limit", strconv.Itoa(limit),
		"require_ga4", strconv.FormatBool(requireGA4),
		"mode", mode,
	}, ":")
}

// cacheGet reads a cached result. A disabled cache or a read failure (logged) is a miss.
func (s *Service) cacheGet(ctx context.Context, key string, out *Result) bool {
	if s.cache == nil {
		return false
	}
	ok, err := s.cache.Get(CacheNamespace, key, cacheSchemaVersion, out)
	if err != nil {
		s.logger.WarnContext(ctx, "opportunities cache read failed", slog.String("cause", err.Error()))
		return false
	}
	return ok
}

// cacheSet stores a result. A write failure is logged and never fails the request.
func (s *Service) cacheSet(ctx context.Context, key string, res Result) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Set(CacheNamespace, key, cacheSchemaVersion, CacheTTL, res); err != nil {
		s.logger.WarnContext(ctx, "opportunities cache write failed", slog.String("cause", err.Error()))
	}
}
