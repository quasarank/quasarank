package httpserver

import (
	"net/http"
	"time"

	"github.com/quasarank/quasarank/internal/app/gsc"
)

// gscUpstreamWriteDeadline is the D23 deadline for Search Console routes: the
// 60s GSC timeout plus 5s.
const gscUpstreamWriteDeadline = 65 * time.Second

type gscBindSiteRequest struct {
	SiteURL string `json:"site_url"`
}

func (s *Server) handleGSCSites(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	refresh, ok := parseBoolQuery(w, r, "refresh", false)
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.ListSites(r.Context(), projectID, refresh)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGSCBindSite(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req gscBindSiteRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.BindSite(r.Context(), projectID, req.SiteURL)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleGSCPerformance runs a Search Analytics query. The transport caps
// row_limit at gsc.MaxRowLimit (D15) before the service applies its own cap.
func (s *Server) handleGSCPerformance(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req gsc.PerformanceRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if _, err := gsc.ValidatePerformanceRequest(req, gsc.MaxRowLimit); err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.QueryPerformance(r.Context(), projectID, req)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGSCOverview(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	filter, ok := parseDashboardFilter(w, r)
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.GetOverview(r.Context(), projectID, gsc.OverviewQuery{DashboardFilter: filter})
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGSCTable(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	filter, ok := parseDashboardFilter(w, r)
	if !ok {
		return
	}
	page, _, ok := parseOptionalIntQuery(w, r, "page")
	if !ok {
		return
	}
	size, _, ok := parseOptionalIntQuery(w, r, "size")
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.GetTable(r.Context(), projectID, gsc.TableQuery{
		DashboardFilter: filter,
		Dimension:       r.URL.Query().Get("dimension"),
		Page:            page,
		Size:            size,
	})
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGSCChanges(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	filter, ok := parseDashboardFilter(w, r)
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.GetChanges(r.Context(), projectID, gsc.ChangesQuery{
		DashboardFilter: filter,
		Dimension:       r.URL.Query().Get("dimension"),
	})
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGSCDetail(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	filter, ok := parseDashboardFilter(w, r)
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.GetDetail(r.Context(), projectID, gsc.DetailQuery{
		DashboardFilter: filter,
		Dimension:       r.URL.Query().Get("dimension"),
		Key:             r.URL.Query().Get("key"),
	})
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleGSCInspect inspects 1..10 URLs. Per-URL failures, including an inline
// requires_reconnect, stay inside the 200 batch; only batch-aborting failures
// become an error envelope. The body uses the default 1 MiB decoder.
func (s *Server) handleGSCInspect(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req gsc.InspectRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.InspectURLs(r.Context(), projectID, req)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGSCSeeds(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	refresh, ok := parseBoolQuery(w, r, "refresh", false)
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	res, err := s.gsc.ExtractSeeds(r.Context(), projectID, refresh)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// parseDashboardFilter reads the shared dashboard query parameters. Value
// validation (type, range, device, country, brand filter, match operators)
// belongs to the service, which reports it as VALIDATION_ERROR.
func parseDashboardFilter(w http.ResponseWriter, r *http.Request) (gsc.DashboardFilter, bool) {
	refresh, ok := parseBoolQuery(w, r, "refresh", false)
	if !ok {
		return gsc.DashboardFilter{}, false
	}
	q := r.URL.Query()
	return gsc.DashboardFilter{
		Type:        q.Get("type"),
		Range:       q.Get("range"),
		Device:      q.Get("device"),
		Country:     q.Get("country"),
		BrandFilter: q.Get("brand_filter"),
		PageText:    q.Get("page_text"),
		PageMatch:   q.Get("page_match"),
		QueryText:   q.Get("query_text"),
		QueryMatch:  q.Get("query_match"),
		Refresh:     refresh,
	}, true
}
