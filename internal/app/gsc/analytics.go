package gsc

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
)

// maxCount bounds decoded click and impression counts; anything larger cannot
// be a real Search Console count and is not safely representable.
const maxCount = 1 << 53

// saFilter, saFilterGroup and saRequest are the Search Analytics wire request.
type saFilter struct {
	Dimension  string `json:"dimension"`
	Operator   string `json:"operator"`
	Expression string `json:"expression"`
}

type saFilterGroup struct {
	GroupType string     `json:"groupType"`
	Filters   []saFilter `json:"filters"`
}

type saRequest struct {
	StartDate             string          `json:"startDate"`
	EndDate               string          `json:"endDate"`
	Dimensions            []string        `json:"dimensions"`
	Type                  string          `json:"type"`
	DimensionFilterGroups []saFilterGroup `json:"dimensionFilterGroups,omitempty"`
	RowLimit              int             `json:"rowLimit"`
	StartRow              int             `json:"startRow"`
	DataState             string          `json:"dataState"`
}

// saResponse is the decoded Search Analytics body. Counts decode as float64
// because Google sends doubles.
type saResponse struct {
	Rows []struct {
		Keys        []string `json:"keys"`
		Clicks      float64  `json:"clicks"`
		Impressions float64  `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    *float64 `json:"position"`
	} `json:"rows"`
}

// QueryPerformance runs one Search Analytics query against the project's bound
// site (Spec 4.2). req is validated with HardRowLimit. Without metric filters it
// fetches RowLimit+1 rows to compute HasMore (D15; at HardRowLimit a full page
// counts as HasMore). With MinPosition, MaxPosition or MinImpressions it fetches
// max(MetricFilterFetchSize, RowLimit) rows from StartRow, filters them, and
// reports NextStartRow in Google's upstream row space. Results are cached for
// one hour per upstream page; req.Refresh bypasses the cache. Errors:
// domain.ErrValidation, domain.ErrNotConnected, domain.ErrPropertyNotSelected,
// or a *google.APIError for upstream failures.
func (s *Service) QueryPerformance(ctx context.Context, projectID uuid.UUID, req PerformanceRequest) (PerformanceResult, error) {
	norm, err := ValidatePerformanceRequest(req, HardRowLimit)
	if err != nil {
		return PerformanceResult{}, err
	}
	window, err := ResolveDateRange(s.today(), norm.DateRange, norm.StartDate, norm.EndDate)
	if err != nil {
		return PerformanceResult{}, err
	}
	b, err := s.boundSite(ctx, projectID)
	if err != nil {
		return PerformanceResult{}, err
	}

	upstream := norm
	if norm.hasMetricFilters() {
		upstream.RowLimit = min(max(MetricFilterFetchSize, norm.RowLimit), HardRowLimit)
	} else {
		upstream.RowLimit = min(norm.RowLimit+1, HardRowLimit)
	}
	rows, cached, err := s.fetchRows(ctx, b, upstream, window)
	if err != nil {
		return PerformanceResult{}, err
	}

	var page []Row
	var hasMore bool
	var next *int
	if norm.hasMetricFilters() {
		page, hasMore, next = metricPage(rows, norm, upstream.RowLimit)
	} else {
		page = rows
		hasMore = len(rows) > norm.RowLimit || (norm.RowLimit == HardRowLimit && len(rows) == HardRowLimit)
		if len(page) > norm.RowLimit {
			page = page[:norm.RowLimit]
		}
		if hasMore {
			n := norm.StartRow + norm.RowLimit
			next = &n
		}
	}

	out := PerformanceResult{
		SiteURL:      b.siteURL,
		StartDate:    window.StartDate.Format(dateLayout),
		EndDate:      window.EndDate.Format(dateLayout),
		Dimensions:   append([]string(nil), norm.Dimensions...),
		Request:      norm,
		RowCount:     len(page),
		Rows:         make([]PerformanceRow, 0, len(page)),
		HasMore:      hasMore,
		NextStartRow: next,
		Cached:       cached,
	}
	for _, row := range page {
		out.Rows = append(out.Rows, toPerformanceRow(norm.Dimensions, row))
	}
	return out, nil
}

// metricPage filters fetched rows (an upstream page of fetchSize rows starting
// at req.StartRow) with the metric filters and slices to req.RowLimit (Spec
// 4.2). A filled page continues after its last match; a page that scanned a
// full upstream page without filling continues after it; a short upstream page
// with no further match ends pagination.
func metricPage(rows []Row, req PerformanceRequest, fetchSize int) ([]Row, bool, *int) {
	page := make([]Row, 0, min(req.RowLimit, len(rows)))
	lastIdx := -1
	for i, row := range rows {
		if !req.matchesMetrics(row) {
			continue
		}
		if len(page) == req.RowLimit {
			// Another match exists beyond the filled page.
			n := req.StartRow + lastIdx + 1
			return page, true, &n
		}
		page = append(page, row)
		lastIdx = i
	}
	if len(rows) < fetchSize {
		return page, false, nil
	}
	n := req.StartRow + len(rows)
	if len(page) == req.RowLimit {
		n = req.StartRow + lastIdx + 1
	}
	return page, true, &n
}

// fetchRows returns the rows of exactly one upstream Search Analytics request
// for req (already validated), sending req.RowLimit and req.StartRow as given
// over window's dates. Metric filters are not applied. The rows are cached in
// gsc_analytics under the canonical upstream request; req.Refresh bypasses the
// cache. Overview, table, detail and seed extraction share this path.
func (s *Service) fetchRows(ctx context.Context, b binding, req PerformanceRequest, window DateWindow) ([]Row, bool, error) {
	keyReq := req
	keyReq.DateRange = ""
	keyReq.StartDate = window.StartDate.Format(dateLayout)
	keyReq.EndDate = window.EndDate.Format(dateLayout)
	keyReq.MinPosition, keyReq.MaxPosition, keyReq.MinImpressions = nil, nil, nil
	key, err := analyticsCacheKey(b, keyReq)
	if err != nil {
		return nil, false, err
	}
	if !req.Refresh {
		var cached []Row
		if s.cacheGet(ctx, NamespaceAnalytics, key, &cached) {
			if cached == nil {
				cached = []Row{}
			}
			return cached, true, nil
		}
	}

	wire := saRequest{
		StartDate:  keyReq.StartDate,
		EndDate:    keyReq.EndDate,
		Dimensions: req.Dimensions,
		Type:       req.Type,
		RowLimit:   req.RowLimit,
		StartRow:   req.StartRow,
		DataState:  req.DataState,
	}
	if len(req.Filters) > 0 {
		group := saFilterGroup{GroupType: "and", Filters: make([]saFilter, len(req.Filters))}
		for i, f := range req.Filters {
			group.Filters[i] = saFilter(f)
		}
		wire.DimensionFilterGroups = []saFilterGroup{group}
	}
	payload, err := json.Marshal(wire)
	if err != nil {
		return nil, false, fmt.Errorf("gsc: encode search analytics request: %w", err)
	}

	endpoint := s.endpoints.WebmastersBaseURL + "/sites/" + url.PathEscape(b.siteURL) + "/searchAnalytics/query"
	var rows []Row
	err = s.call(ctx, b.projectID, http.MethodPost, endpoint, payload, google.ResourceGSCSite, func(resp apiResponse) error {
		var derr error
		rows, derr = decodeRows(resp, req)
		return derr
	})
	if err != nil {
		return nil, false, err
	}
	s.cacheSet(ctx, NamespaceAnalytics, key, analyticsCacheTTL, rows)
	return rows, false, nil
}

// decodeRows validates a 2xx Search Analytics body (Spec 3.5 malformed_response):
// invalid JSON, keys whose length differs from the dimension count, negative
// or non-finite numbers are domain.ErrMalformedResponse. discover and
// googleNews rows never carry a position; a zero position means no rank.
func decodeRows(resp apiResponse, req PerformanceRequest) ([]Row, error) {
	var decoded saResponse
	if err := json.Unmarshal(resp.body, &decoded); err != nil {
		return nil, google.MalformedResponse(google.ResourceGSCSite, resp.status, "search analytics response is not valid JSON")
	}
	rows := make([]Row, 0, len(decoded.Rows))
	for i, r := range decoded.Rows {
		if len(r.Keys) != len(req.Dimensions) {
			return nil, google.MalformedResponse(google.ResourceGSCSite, resp.status, fmt.Sprintf("search analytics row %d has %d keys for %d dimensions", i, len(r.Keys), len(req.Dimensions)))
		}
		if !validCount(r.Clicks) || !validCount(r.Impressions) || !validNonNegative(r.CTR) {
			return nil, google.MalformedResponse(google.ResourceGSCSite, resp.status, fmt.Sprintf("search analytics row %d has a negative or non-finite metric", i))
		}
		row := Row{
			Keys:        append([]string(nil), r.Keys...),
			Clicks:      int64(math.Round(r.Clicks)),
			Impressions: int64(math.Round(r.Impressions)),
			CTR:         r.CTR,
		}
		if r.Position != nil {
			if !validNonNegative(*r.Position) {
				return nil, google.MalformedResponse(google.ResourceGSCSite, resp.status, fmt.Sprintf("search analytics row %d has a negative or non-finite position", i))
			}
			if *r.Position > 0 && !suppressesQuery(req.Type) {
				p := *r.Position
				row.Position = &p
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func validNonNegative(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func validCount(v float64) bool {
	return validNonNegative(v) && v <= maxCount
}

// toPerformanceRow keys a row's values by the request's dimension names.
func toPerformanceRow(dimensions []string, row Row) PerformanceRow {
	dims := make(map[string]string, len(dimensions))
	for i, name := range dimensions {
		dims[name] = row.Keys[i]
	}
	var pos *float64
	if row.Position != nil {
		p := *row.Position
		pos = &p
	}
	return PerformanceRow{Dimensions: dims, Clicks: row.Clicks, Impressions: row.Impressions, CTR: row.CTR, Position: pos}
}
