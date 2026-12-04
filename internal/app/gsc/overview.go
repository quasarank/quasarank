package gsc

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/domain"
)

// Dashboard row limits (Spec 4.3.7, R-F2). Every dashboard fetch sends its exact
// limit except the table page, which sends pageSize+1 to detect a next page.
const (
	// DashboardDailyRowLimit covers a 16-month daily window (~488 days).
	DashboardDailyRowLimit = 1000
	// DashboardQueryPageRowLimit is the overview striking-distance fetch.
	DashboardQueryPageRowLimit = 1000
	// DashboardCountryRowLimit is the overview country breakdown.
	DashboardCountryRowLimit = 25
	// DashboardPreviousTopRowLimit is the previous-period top list joined into
	// table rows and compared by the click changes.
	DashboardPreviousTopRowLimit = 1000
	// DetailRelatedLimit is how many related pages or queries a detail lists.
	DetailRelatedLimit = 10
	// DefaultTablePageSize applies when a table query leaves Size at zero.
	DefaultTablePageSize = 25
	// brandProbeRowLimit fits both BRANDED and NON_BRANDED.
	brandProbeRowLimit = 2
)

// dashboardTypes are the search types the dashboard reads (Spec 6 REST).
var dashboardTypes = []string{TypeWeb, TypeDiscover, TypeGoogleNews}

// dashboardDevices are the Search Console device filter values.
var dashboardDevices = []string{"DESKTOP", "MOBILE", "TABLET"}

// DashboardFilter is the filter set shared by the dashboard reads. Empty
// values mean: type web, range DefaultDatePreset, no filter, and match
// operator contains. Device is DESKTOP, MOBILE or TABLET (any case); Country
// is an ISO 3166-1 alpha-3 code (any case); BrandFilter is BRANDED or
// NON_BRANDED and excludes QueryText. On discover and googleNews the query
// and brand filters are dropped, and on discover the device filter too (D15).
type DashboardFilter struct {
	Type        string `json:"type,omitempty"`
	Range       string `json:"range,omitempty"`
	Device      string `json:"device,omitempty"`
	Country     string `json:"country,omitempty"`
	BrandFilter string `json:"brand_filter,omitempty"`
	PageText    string `json:"page_text,omitempty"`
	PageMatch   string `json:"page_match,omitempty"`
	QueryText   string `json:"query_text,omitempty"`
	QueryMatch  string `json:"query_match,omitempty"`
	Refresh     bool   `json:"refresh,omitempty"`
}

// OverviewQuery selects a GetOverview.
type OverviewQuery struct {
	DashboardFilter
}

// Overview is the Search Performance summary (Spec 4.3.7). BrandClassified is
// set only on web without a query filter. PrevTotals is nil and PrevTrend empty
// when the previous period falls before the 16-month floor.
type Overview struct {
	Connected        bool           `json:"connected"`
	Range            DateRangeInfo  `json:"range"`
	BrandClassified  *bool          `json:"brand_classified,omitempty"`
	Totals           Totals         `json:"totals"`
	PrevTotals       *Totals        `json:"prev_totals"`
	Trend            []TrendPoint   `json:"trend"`
	PrevTrend        []TrendPoint   `json:"prev_trend"`
	StrikingDistance []QueryPageRow `json:"striking_distance"`
	Countries        []CountryRow   `json:"countries"`
}

// TableQuery selects one GetTable page. Dimension is query or page (default
// query, page on discover and googleNews); Page defaults to 1 and Size to
// DefaultTablePageSize, at most MaxRowLimit.
type TableQuery struct {
	DashboardFilter
	Dimension string `json:"dimension,omitempty"`
	Page      int    `json:"page,omitempty"`
	Size      int    `json:"size,omitempty"`
}

// TableRow is one table or related-list row. PrevClicks is nil when the
// previous period is skipped or the key's previous count is unknown.
type TableRow struct {
	Key         string   `json:"key"`
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position"`
	PrevClicks  *int64   `json:"prev_clicks"`
}

// Table is one GetTable page. TotalCount is set only on the last page, and is
// nil for an empty page past the end (page > 1 with no rows).
type Table struct {
	Connected   bool       `json:"connected"`
	Dimension   string     `json:"dimension"`
	Page        int        `json:"page"`
	PageSize    int        `json:"page_size"`
	HasNextPage bool       `json:"has_next_page"`
	TotalCount  *int       `json:"total_count"`
	Rows        []TableRow `json:"rows"`
}

// ChangesQuery selects a GetChanges; Dimension follows TableQuery.
type ChangesQuery struct {
	DashboardFilter
	Dimension string `json:"dimension,omitempty"`
}

// Changes lists the top gained and lost keys against the previous period.
type Changes struct {
	Connected bool          `json:"connected"`
	Gained    []ClickChange `json:"gained"`
	Lost      []ClickChange `json:"lost"`
}

// DetailQuery selects a GetDetail for one exact query or page Key.
type DetailQuery struct {
	DashboardFilter
	Dimension string `json:"dimension,omitempty"`
	Key       string `json:"key"`
}

// Detail is one key's trend plus, on web, its top related pages (for a query)
// or queries (for a page).
type Detail struct {
	Connected  bool         `json:"connected"`
	Totals     Totals       `json:"totals"`
	PrevTotals *Totals      `json:"prev_totals"`
	Trend      []TrendPoint `json:"trend"`
	PrevTrend  []TrendPoint `json:"prev_trend"`
	Related    []TableRow   `json:"related"`
}

// dashboardScope is a validated DashboardFilter with its resolved windows.
type dashboardScope struct {
	searchType string
	window     DateWindow
	prevStart  time.Time
	prevEnd    time.Time
	hasPrev    bool
	query      *Filter
	page       *Filter
	device     *Filter
	country    *Filter
	brand      *Filter
	refresh    bool
}

// resolveDashboard validates f against the service clock. Violations return
// domain.ErrValidation.
func (s *Service) resolveDashboard(f DashboardFilter) (dashboardScope, error) {
	d := dashboardScope{searchType: strings.TrimSpace(f.Type), refresh: f.Refresh}
	if d.searchType == "" {
		d.searchType = TypeWeb
	}
	if !slices.Contains(dashboardTypes, d.searchType) {
		return dashboardScope{}, invalid("type must be one of %s", strings.Join(dashboardTypes, ", "))
	}
	window, err := ResolveDateRange(s.today(), strings.TrimSpace(f.Range), "", "")
	if err != nil {
		return dashboardScope{}, err
	}
	d.window = window
	d.prevStart, d.prevEnd, d.hasPrev = PreviousPeriod(window.StartDate, window.EndDate, window.Floor)

	if brand := strings.TrimSpace(f.BrandFilter); brand != "" {
		if brand != BrandBranded && brand != BrandNonBranded {
			return dashboardScope{}, invalid("brand_filter must be %s or %s", BrandBranded, BrandNonBranded)
		}
		d.brand = &Filter{Dimension: DimensionBrandedClassification, Operator: OperatorEquals, Expression: brand}
	}
	if d.query, err = textFilter(DimensionQuery, f.QueryText, f.QueryMatch); err != nil {
		return dashboardScope{}, err
	}
	if d.page, err = textFilter(DimensionPage, f.PageText, f.PageMatch); err != nil {
		return dashboardScope{}, err
	}
	if device := strings.ToUpper(strings.TrimSpace(f.Device)); device != "" {
		if !slices.Contains(dashboardDevices, device) {
			return dashboardScope{}, invalid("device must be one of %s", strings.Join(dashboardDevices, ", "))
		}
		d.device = &Filter{Dimension: DimensionDevice, Operator: OperatorEquals, Expression: device}
	}
	if country := strings.ToLower(strings.TrimSpace(f.Country)); country != "" {
		if !isAlpha3(country) {
			return dashboardScope{}, invalid("country must be an ISO 3166-1 alpha-3 code")
		}
		d.country = &Filter{Dimension: DimensionCountry, Operator: OperatorEquals, Expression: country}
	}

	// D15: the dashboard drops, rather than rejects, filters the type forbids.
	if suppressesQuery(d.searchType) {
		d.query, d.brand = nil, nil
	}
	if d.searchType == TypeDiscover {
		d.device = nil
	}
	if d.brand != nil && d.query != nil {
		return dashboardScope{}, invalid("brand_filter cannot be combined with query_text")
	}
	return d, nil
}

// textFilter builds a page or query text filter; blank text means none and an
// empty match means contains.
func textFilter(dimension, text, match string) (*Filter, error) {
	text = strings.TrimSpace(domain.SanitizeNUL(text))
	if text == "" {
		return nil, nil
	}
	op := strings.TrimSpace(match)
	if op == "" {
		op = OperatorContains
	}
	if !slices.Contains(validOperators, op) {
		return nil, invalid("%s_match must be one of %s", dimension, strings.Join(validOperators, ", "))
	}
	return &Filter{Dimension: dimension, Operator: op, Expression: text}, nil
}

func isAlpha3(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, c := range s {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// filterOpts removes scope filters from one fetch.
type filterOpts struct {
	noCountry bool
	noQuery   bool // drops the query text and brand filters
	noPage    bool
}

// filters returns the scope's filters in a fixed order (stable cache keys),
// minus those o removes, followed by extra.
func (d dashboardScope) filters(o filterOpts, extra ...Filter) []Filter {
	var out []Filter
	add := func(f *Filter, skip bool) {
		if f != nil && !skip {
			out = append(out, *f)
		}
	}
	add(d.query, o.noQuery)
	add(d.brand, o.noQuery)
	add(d.page, o.noPage)
	add(d.device, false)
	add(d.country, o.noCountry)
	return append(out, extra...)
}

// rangeInfo describes the scope's windows.
func (d dashboardScope) rangeInfo() DateRangeInfo {
	info := DateRangeInfo{
		Preset:    d.window.Preset,
		StartDate: d.window.StartDate.Format(dateLayout),
		EndDate:   d.window.EndDate.Format(dateLayout),
	}
	if d.hasPrev {
		ps, pe := d.prevStart.Format(dateLayout), d.prevEnd.Format(dateLayout)
		info.PrevStartDate, info.PrevEndDate = &ps, &pe
	}
	return info
}

// drillDimension resolves a table, changes or detail dimension.
func (d dashboardScope) drillDimension(raw string) (string, error) {
	dim := strings.TrimSpace(raw)
	if dim == "" {
		if suppressesQuery(d.searchType) {
			return DimensionPage, nil
		}
		return DimensionQuery, nil
	}
	if dim != DimensionQuery && dim != DimensionPage {
		return "", invalid("dimension must be query or page")
	}
	if dim == DimensionQuery && suppressesQuery(d.searchType) {
		return "", invalid("type %s does not support the query dimension", d.searchType)
	}
	return dim, nil
}

// fetch validates one dashboard request with HardRowLimit, like
// QueryPerformance, and sends it with its exact rowLimit and startRow over
// [start, end] through the shared analytics cache.
func (s *Service) fetch(ctx context.Context, b binding, d dashboardScope, dims []string, filters []Filter, rowLimit, startRow int, start, end time.Time) ([]Row, error) {
	req, err := ValidatePerformanceRequest(PerformanceRequest{
		Type:       d.searchType,
		StartDate:  start.Format(dateLayout),
		EndDate:    end.Format(dateLayout),
		Dimensions: dims,
		Filters:    filters,
		RowLimit:   rowLimit,
		StartRow:   startRow,
		Refresh:    d.refresh,
	}, HardRowLimit)
	if err != nil {
		return nil, err
	}
	rows, _, err := s.fetchRows(ctx, b, req, DateWindow{StartDate: start, EndDate: end, Floor: d.window.Floor, Preset: PresetCustom})
	return rows, err
}

// dashboardBinding loads the bound site. An unconnected project or an unbound
// site is reported as ok false with a nil error, so the reads return
// Connected false shapes.
func (s *Service) dashboardBinding(ctx context.Context, projectID uuid.UUID) (binding, bool, error) {
	b, err := s.boundSite(ctx, projectID)
	switch {
	case errors.Is(err, domain.ErrNotConnected), errors.Is(err, domain.ErrPropertyNotSelected):
		return binding{}, false, nil
	case err != nil:
		return binding{}, false, err
	}
	return b, true, nil
}

// GetOverview builds the Search Performance overview (Spec 4.3.7). It runs, in
// parallel: the current daily trend, the previous daily trend (skipped before
// the floor), the web-only ["query","page"] striking-distance fetch, the
// ["country"] breakdown without the country filter, and, on web without a
// query filter, an unfiltered ["brandedClassification"] probe. A probe
// rejected as invalid (a 400 for an ineligible property) reports
// BrandClassified false; every other upstream error aborts the overview. An unconnected project or unbound site returns
// Connected false and a nil error.
func (s *Service) GetOverview(ctx context.Context, projectID uuid.UUID, q OverviewQuery) (Overview, error) {
	d, err := s.resolveDashboard(q.DashboardFilter)
	if err != nil {
		return Overview{}, err
	}
	out := Overview{
		Range:            d.rangeInfo(),
		Trend:            []TrendPoint{},
		PrevTrend:        []TrendPoint{},
		StrikingDistance: []QueryPageRow{},
		Countries:        []CountryRow{},
	}
	b, ok, err := s.dashboardBinding(ctx, projectID)
	if err != nil || !ok {
		return out, err
	}

	all := d.filters(filterOpts{})
	probeBrand := d.searchType == TypeWeb && d.query == nil
	var cur, prev, queryPages, countries, probe []Row
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		cur, err = s.fetch(gctx, b, d, []string{DimensionDate}, all, DashboardDailyRowLimit, 0, d.window.StartDate, d.window.EndDate)
		return err
	})
	if d.hasPrev {
		g.Go(func() (err error) {
			prev, err = s.fetch(gctx, b, d, []string{DimensionDate}, all, DashboardDailyRowLimit, 0, d.prevStart, d.prevEnd)
			return err
		})
	}
	if d.searchType == TypeWeb {
		g.Go(func() (err error) {
			queryPages, err = s.fetch(gctx, b, d, []string{DimensionQuery, DimensionPage}, all, DashboardQueryPageRowLimit, 0, d.window.StartDate, d.window.EndDate)
			return err
		})
	}
	g.Go(func() (err error) {
		countries, err = s.fetch(gctx, b, d, []string{DimensionCountry}, d.filters(filterOpts{noCountry: true}), DashboardCountryRowLimit, 0, d.window.StartDate, d.window.EndDate)
		return err
	})
	if probeBrand {
		g.Go(func() (err error) {
			probe, err = s.fetch(gctx, b, d, []string{DimensionBrandedClassification}, nil, brandProbeRowLimit, 0, d.window.StartDate, d.window.EndDate)
			if errors.Is(err, domain.ErrValidation) {
				// A property Google cannot classify rejects the dimension
				// with a 400; that only means "not classified".
				probe = nil
				return nil
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return Overview{}, err
	}

	out.Connected = true
	out.Totals = SumSearchTotals(cur)
	out.Trend = BuildDailyTrend(cur, d.window.StartDate, d.window.EndDate)
	if d.hasPrev {
		pt := SumSearchTotals(prev)
		out.PrevTotals = &pt
		out.PrevTrend = BuildDailyTrend(prev, d.prevStart, d.prevEnd)
	}
	out.StrikingDistance = BuildStrikingDistanceRows(queryPages, DefaultStrikingDistanceLimit)
	for _, r := range countries {
		if len(r.Keys) > 0 {
			out.Countries = append(out.Countries, CountryRow{Country: r.Keys[0], Clicks: r.Clicks, Impressions: r.Impressions})
		}
	}
	if probeBrand {
		classified := len(probe) > 0
		out.BrandClassified = &classified
	}
	return out, nil
}

// GetTable returns one page of the query or page table (Spec 4.3.7): it sends
// rowLimit pageSize+1 at startRow (page-1)*pageSize, and joins the previous
// period's top DashboardPreviousTopRowLimit clicks (skipped before the floor).
// A key absent from the previous top list gets 0 when that list provably
// covers it (BuildClickChanges rules) and nil otherwise.
func (s *Service) GetTable(ctx context.Context, projectID uuid.UUID, q TableQuery) (Table, error) {
	d, err := s.resolveDashboard(q.DashboardFilter)
	if err != nil {
		return Table{}, err
	}
	dim, err := d.drillDimension(q.Dimension)
	if err != nil {
		return Table{}, err
	}
	page, size := q.Page, q.Size
	if page == 0 {
		page = 1
	}
	if size == 0 {
		size = DefaultTablePageSize
	}
	if size < 1 || size > MaxRowLimit {
		return Table{}, invalid("size must be between 1 and %d", MaxRowLimit)
	}
	if page < 1 || page-1 > (math.MaxInt32-size)/size {
		return Table{}, invalid("page must be a positive page number")
	}
	out := Table{Dimension: dim, Page: page, PageSize: size, Rows: []TableRow{}}
	b, ok, err := s.dashboardBinding(ctx, projectID)
	if err != nil || !ok {
		return out, err
	}

	all := d.filters(filterOpts{})
	startRow := (page - 1) * size
	var cur, prev []Row
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		cur, err = s.fetch(gctx, b, d, []string{dim}, all, size+1, startRow, d.window.StartDate, d.window.EndDate)
		return err
	})
	if d.hasPrev {
		g.Go(func() (err error) {
			prev, err = s.fetch(gctx, b, d, []string{dim}, all, DashboardPreviousTopRowLimit, 0, d.prevStart, d.prevEnd)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return Table{}, err
	}

	out.Connected = true
	out.HasNextPage = len(cur) > size
	if out.HasNextPage {
		cur = cur[:size]
	} else if len(cur) > 0 || page == 1 {
		// An empty page past the end says nothing about the total.
		total := startRow + len(cur)
		out.TotalCount = &total
	}
	prevIdx := indexClicks(prev, DashboardPreviousTopRowLimit)
	for _, r := range cur {
		tr := tableRow(r)
		if d.hasPrev {
			if v, known := prevIdx.lookup(tr.Key); known {
				tr.PrevClicks = &v
			}
		}
		out.Rows = append(out.Rows, tr)
	}
	return out, nil
}

// GetChanges compares the current and previous periods' top
// DashboardPreviousTopRowLimit keys of the query or page dimension and returns
// the top gained and lost keys (Spec 4.3.6). Without a previous period both
// lists are empty and nothing is fetched.
func (s *Service) GetChanges(ctx context.Context, projectID uuid.UUID, q ChangesQuery) (Changes, error) {
	d, err := s.resolveDashboard(q.DashboardFilter)
	if err != nil {
		return Changes{}, err
	}
	dim, err := d.drillDimension(q.Dimension)
	if err != nil {
		return Changes{}, err
	}
	out := Changes{Gained: []ClickChange{}, Lost: []ClickChange{}}
	b, ok, err := s.dashboardBinding(ctx, projectID)
	if err != nil || !ok {
		return out, err
	}
	out.Connected = true
	if !d.hasPrev {
		return out, nil
	}

	all := d.filters(filterOpts{})
	var cur, prev []Row
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		cur, err = s.fetch(gctx, b, d, []string{dim}, all, DashboardPreviousTopRowLimit, 0, d.window.StartDate, d.window.EndDate)
		return err
	})
	g.Go(func() (err error) {
		prev, err = s.fetch(gctx, b, d, []string{dim}, all, DashboardPreviousTopRowLimit, 0, d.prevStart, d.prevEnd)
		return err
	})
	if err := g.Wait(); err != nil {
		return Changes{}, err
	}
	out.Gained, out.Lost = BuildClickChanges(cur, prev, DashboardPreviousTopRowLimit)
	return out, nil
}

// GetDetail returns one exact query or page key's daily trend for the current
// and previous periods and, on web, its top DetailRelatedLimit related pages
// (for a query) or queries (for a page). The key's equals filter replaces the
// same-dimension text filter; a query key also drops the brand filter, which
// Google cannot combine with a query filter.
func (s *Service) GetDetail(ctx context.Context, projectID uuid.UUID, q DetailQuery) (Detail, error) {
	d, err := s.resolveDashboard(q.DashboardFilter)
	if err != nil {
		return Detail{}, err
	}
	dim, err := d.drillDimension(q.Dimension)
	if err != nil {
		return Detail{}, err
	}
	key := domain.SanitizeNUL(q.Key)
	if strings.TrimSpace(key) == "" {
		return Detail{}, invalid("key must not be blank")
	}
	out := Detail{Trend: []TrendPoint{}, PrevTrend: []TrendPoint{}, Related: []TableRow{}}
	b, ok, err := s.dashboardBinding(ctx, projectID)
	if err != nil || !ok {
		return out, err
	}

	exact := Filter{Dimension: dim, Operator: OperatorEquals, Expression: key}
	var filters []Filter
	related := DimensionQuery
	if dim == DimensionQuery {
		filters = d.filters(filterOpts{noQuery: true}, exact)
		related = DimensionPage
	} else {
		filters = d.filters(filterOpts{noPage: true}, exact)
	}

	var cur, prev, rel []Row
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		cur, err = s.fetch(gctx, b, d, []string{DimensionDate}, filters, DashboardDailyRowLimit, 0, d.window.StartDate, d.window.EndDate)
		return err
	})
	if d.hasPrev {
		g.Go(func() (err error) {
			prev, err = s.fetch(gctx, b, d, []string{DimensionDate}, filters, DashboardDailyRowLimit, 0, d.prevStart, d.prevEnd)
			return err
		})
	}
	if d.searchType == TypeWeb {
		g.Go(func() (err error) {
			rel, err = s.fetch(gctx, b, d, []string{related}, filters, DetailRelatedLimit, 0, d.window.StartDate, d.window.EndDate)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return Detail{}, err
	}

	out.Connected = true
	out.Totals = SumSearchTotals(cur)
	out.Trend = BuildDailyTrend(cur, d.window.StartDate, d.window.EndDate)
	if d.hasPrev {
		pt := SumSearchTotals(prev)
		out.PrevTotals = &pt
		out.PrevTrend = BuildDailyTrend(prev, d.prevStart, d.prevEnd)
	}
	for _, r := range rel {
		if len(out.Related) == DetailRelatedLimit {
			break
		}
		out.Related = append(out.Related, tableRow(r))
	}
	return out, nil
}

// tableRow converts a single-dimension row.
func tableRow(r Row) TableRow {
	tr := TableRow{Clicks: r.Clicks, Impressions: r.Impressions, CTR: r.CTR, Position: cloneFloat(r.Position)}
	if len(r.Keys) > 0 {
		tr.Key = r.Keys[0]
	}
	return tr
}
