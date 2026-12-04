package httpserver

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/domain"
)

// ga4UpstreamWriteDeadline is the Spec 20 5.2 write deadline for the GA4
// routes: the 45s GA4 upstream budget plus 5s.
const ga4UpstreamWriteDeadline = ga4.UpstreamTimeout + 5*time.Second

type ga4BindPropertyRequest struct {
	PropertyID string `json:"property_id"`
}

// handleGA4Properties lists the GA4 properties the connected account can read.
func (s *Server) handleGA4Properties(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	refresh, ok := parseBoolQuery(w, r, "refresh", false)
	if !ok {
		return
	}
	s.extendWriteDeadline(w, r, ga4UpstreamWriteDeadline)
	res, err := s.ga4.ListProperties(r.Context(), projectID, refresh)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleGA4BindProperty binds the project to one listed GA4 property.
func (s *Server) handleGA4BindProperty(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req ga4BindPropertyRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	s.extendWriteDeadline(w, r, ga4UpstreamWriteDeadline)
	res, err := s.ga4.BindProperty(r.Context(), projectID, req.PropertyID)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleGA4Report runs one allowlisted GA4 report. The kind comes from the URL
// path only: it is checked against the allowlist before the body is read, and
// a body that names a kind is rejected, so no request reaches the service with
// a kind other than the path's. The response is polymorphic by kind.
func (s *Server) handleGA4Report(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	kind := chi.URLParam(r, "kind")
	if !ga4.IsReportKind(kind) {
		s.writeFirstPartyError(w, r, fmt.Errorf("%w: kind must be one of %s",
			domain.ErrValidation, strings.Join(ga4.ReportKinds(), ", ")))
		return
	}
	var req ga4.ReportRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.Kind != "" {
		s.writeFirstPartyError(w, r, fmt.Errorf("%w: kind comes from the URL path and must not appear in the body",
			domain.ErrValidation))
		return
	}
	req.Kind = kind
	s.extendWriteDeadline(w, r, ga4UpstreamWriteDeadline)
	res, err := s.ga4.RunReport(r.Context(), projectID, req)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
