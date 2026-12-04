package httpserver

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/app/opportunities"
)

// opportunitiesWriteDeadline is the D23 deadline: the 60s GSC fetch plus 5s.
const opportunitiesWriteDeadline = 65 * time.Second

// handleSearchOpportunities serves the opportunity leaderboard. Remote scorer
// failures map to SCORER_* codes (D24) through writeFirstPartyError.
func (s *Server) handleSearchOpportunities(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if hasLimit && (limit < 1 || limit > opportunities.MaxLimit) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %d: must be between 1 and %d", limit, opportunities.MaxLimit))
		return
	}
	requireGA4, ok := parseBoolQuery(w, r, "require_ga4", false)
	if !ok {
		return
	}
	refresh, ok := parseBoolQuery(w, r, "refresh", false)
	if !ok {
		return
	}
	q := r.URL.Query()
	s.extendWriteDeadline(w, r, opportunitiesWriteDeadline)
	res, err := s.opportunities.GetOpportunities(r.Context(), projectID, opportunities.Request{
		StartDate:  strings.TrimSpace(q.Get("start_date")),
		EndDate:    strings.TrimSpace(q.Get("end_date")),
		Limit:      limit,
		RequireGA4: requireGA4,
		Refresh:    refresh,
	})
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
