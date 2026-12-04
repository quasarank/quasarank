package httpserver

import (
	"net/http"

	"github.com/quasarank/quasarank/internal/app/dashboard"
)

// Errors: the dashboard is local and not vendor-backed, so failures go through
// handleDomainError (domain status and code; 5xx bodies are generic). Card-level
// load errors are already sanitized inside the dashboard service and travel in
// the 200 response as card envelopes, never as an HTTP error.

// dashboardRefreshHTTPRequest is the optional refresh body. An absent body, an
// empty object or an empty sections list refreshes every card.
type dashboardRefreshHTTPRequest struct {
	Sections []string `json:"sections"`
}

// handleGetDashboard serves GET /api/v1/projects/{projectId}/dashboard.
func (s *Server) handleGetDashboard(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	force, ok := parseBoolQuery(w, r, "force_refresh", false)
	if !ok {
		return
	}
	resp, err := s.dashboard.GetOverview(r.Context(), projectID, dashboard.Options{ForceRefresh: force})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleRefreshDashboard serves POST /api/v1/projects/{projectId}/dashboard/refresh.
func (s *Server) handleRefreshDashboard(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req dashboardRefreshHTTPRequest
	if err := decodeOptionalJSONBody(w, r, &req); err != nil {
		return
	}
	resp, err := s.dashboard.Refresh(r.Context(), projectID, req.Sections)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
