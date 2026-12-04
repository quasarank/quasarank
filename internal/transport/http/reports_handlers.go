package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
)

// Errors: reports and templates are local and not vendor-backed, so the REST routes go
// through handleDomainError (VALIDATION_ERROR, NOT_FOUND, CONFLICT; generic 5xx bodies)
// and decodeJSONBody (PAYLOAD_TOO_LARGE past 1 MiB, which still fits a 512,000-byte HTML
// with heavy JSON escaping; the service owns the 512,000-byte cap). The sandboxed /r
// document routes answer one fixed 404 for every miss, so malformed, unknown, rotated,
// revoked and archived share tokens are indistinguishable.

const (
	// reportsDefaultListLimit is the reports page size when limit is absent (spec 6.2).
	// The service owns the 1..100 range.
	reportsDefaultListLimit = 20

	// reportDocumentNotFoundMessage is the single /r miss message.
	reportDocumentNotFoundMessage = "report not found"

	// reportShareUnreadableMessage is the fixed 409 message for a stored share
	// token that no longer decrypts (for example after a master-key change). It
	// matches the recovery hint of the CLI and MCP transports.
	reportShareUnreadableMessage = "the stored share link cannot be read with the current master key; rotate or revoke it"
)

// handleReportShareError maps reports.ErrShareTokenUnreadable to 409 CONFLICT
// with the rotate/revoke hint and sends every other error through
// handleDomainError. The wrapped crypto error is never written to the body.
func (s *Server) handleReportShareError(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, reports.ErrShareTokenUnreadable) {
		s.handleDomainError(w, r, err)
		return
	}
	if s.logger != nil {
		s.logger.WarnContext(r.Context(), "report share token unreadable",
			slog.String("method", r.Method),
			slog.String("path", redactedRequestPath(r)),
		)
	}
	status, code := domain.ErrorStatusAndCode(domain.ErrConflict)
	writeJSONErrorWithCode(w, status, code, reportShareUnreadableMessage)
}

// ---------------------------------------------------------------------------
// Request DTOs (snake_case, spec 6.2). Unknown fields, including created_by and any copy
// of a path parameter, are rejected by decodeJSONBody. skill and template_id are raw so
// an omitted key (keep the stored value) differs from an explicit null (clear it).
// ---------------------------------------------------------------------------

type reportSaveHTTPRequest struct {
	ID          *uuid.UUID      `json:"id"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	HTML        string          `json:"html"`
	Skill       json.RawMessage `json:"skill"`
	TemplateID  json.RawMessage `json:"template_id"`
}

type reportPutHTTPRequest struct {
	Title       string          `json:"title"`
	Description string          `json:"description"`
	HTML        string          `json:"html"`
	Skill       json.RawMessage `json:"skill"`
	TemplateID  json.RawMessage `json:"template_id"`
}

type reportShareHTTPRequest struct {
	Rotate bool `json:"rotate"`
}

type reportTemplateSaveHTTPRequest struct {
	ID           *uuid.UUID `json:"id"`
	Name         string     `json:"name"`
	Description  string     `json:"description"`
	Instructions *string    `json:"instructions"`
	HTMLTemplate *string    `json:"html_template"`
}

type reportTemplatePutHTTPRequest struct {
	Name         string  `json:"name"`
	Description  string  `json:"description"`
	Instructions *string `json:"instructions"`
	HTMLTemplate *string `json:"html_template"`
}

// rawPatchIsNull reports whether a present raw JSON value is the literal null.
func rawPatchIsNull(raw json.RawMessage) bool {
	return string(raw) == "null"
}

// parseStringPatch maps an optional raw JSON string: absent keeps, null clears.
func parseStringPatch(field string, raw json.RawMessage) (reports.Patch[string], error) {
	if raw == nil {
		return reports.Patch[string]{}, nil
	}
	if rawPatchIsNull(raw) {
		return reports.Patch[string]{Set: true}, nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return reports.Patch[string]{}, fmt.Errorf("%w: %s must be a string or null", domain.ErrValidation, field)
	}
	return reports.Patch[string]{Set: true, Value: &v}, nil
}

// parseUUIDPatch maps an optional raw JSON UUID: absent keeps, null clears.
func parseUUIDPatch(field string, raw json.RawMessage) (reports.Patch[uuid.UUID], error) {
	if raw == nil {
		return reports.Patch[uuid.UUID]{}, nil
	}
	if rawPatchIsNull(raw) {
		return reports.Patch[uuid.UUID]{Set: true}, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return reports.Patch[uuid.UUID]{}, fmt.Errorf("%w: %s must be a UUID string or null", domain.ErrValidation, field)
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return reports.Patch[uuid.UUID]{}, fmt.Errorf("%w: %s must be a UUID string or null", domain.ErrValidation, field)
	}
	return reports.Patch[uuid.UUID]{Set: true, Value: &id}, nil
}

// buildReportSaveInput assembles a REST report write. REST always stamps user.
func buildReportSaveInput(projectID uuid.UUID, reportID *uuid.UUID, title, description, html string, skillRaw, templateRaw json.RawMessage) (reports.SaveReportInput, error) {
	skill, err := parseStringPatch("skill", skillRaw)
	if err != nil {
		return reports.SaveReportInput{}, err
	}
	templateID, err := parseUUIDPatch("template_id", templateRaw)
	if err != nil {
		return reports.SaveReportInput{}, err
	}
	return reports.SaveReportInput{
		ProjectID:   projectID,
		ReportID:    reportID,
		Title:       title,
		Description: description,
		HTML:        html,
		Skill:       skill,
		TemplateID:  templateID,
		CreatedBy:   reports.CreatedByUser,
	}, nil
}

// ---------------------------------------------------------------------------
// Reports REST.
// ---------------------------------------------------------------------------

// handleListReports serves GET /api/v1/projects/{projectId}/reports.
func (s *Server) handleListReports(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if !hasLimit {
		limit = reportsDefaultListLimit
	}
	offset, _, ok := parseOptionalIntQuery(w, r, "offset")
	if !ok {
		return
	}
	items, total, err := s.reports.List(r.Context(), projectID, limit, offset)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"reports":     items,
		"total_count": total,
		"remaining":   max(reports.MaxReportsPerProject-total, 0),
	})
}

// handleSaveReport serves POST /api/v1/projects/{projectId}/reports: a create (201), or
// an overwrite in place when id is supplied (200).
func (s *Server) handleSaveReport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req reportSaveHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	in, err := buildReportSaveInput(projectID, req.ID, req.Title, req.Description, req.HTML, req.Skill, req.TemplateID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	meta, created, err := s.reports.Save(r.Context(), in)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"report": meta, "created": created})
}

// handleGetReport serves GET /api/v1/projects/{projectId}/reports/{reportId}. The HTML
// is included only with include_html=true; share_url is the active decrypted link.
func (s *Server) handleGetReport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	reportID, ok := parseUUIDParam(w, r, "reportId")
	if !ok {
		return
	}
	includeHTML, ok := parseBoolQuery(w, r, "include_html", false)
	if !ok {
		return
	}
	detail, err := s.reports.GetDetail(r.Context(), projectID, reportID, includeHTML)
	if err != nil {
		s.handleReportShareError(w, r, err)
		return
	}
	body := map[string]any{"report": detail.Report}
	if includeHTML && detail.HTML != nil {
		body["html"] = *detail.HTML
	}
	if detail.ShareToken != nil {
		body["share_url"] = reports.ShareResult{ShareToken: *detail.ShareToken}.ShareURL()
	}
	writeJSON(w, http.StatusOK, body)
}

// handlePutReport serves PUT /api/v1/projects/{projectId}/reports/{reportId}. An omitted
// skill or template_id keeps the stored value; an explicit null clears it.
func (s *Server) handlePutReport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	reportID, ok := parseUUIDParam(w, r, "reportId")
	if !ok {
		return
	}
	var req reportPutHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	in, err := buildReportSaveInput(projectID, &reportID, req.Title, req.Description, req.HTML, req.Skill, req.TemplateID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	meta, _, err := s.reports.Save(r.Context(), in)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"report": meta})
}

// handleDeleteReport serves DELETE /api/v1/projects/{projectId}/reports/{reportId}.
func (s *Server) handleDeleteReport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	reportID, ok := parseUUIDParam(w, r, "reportId")
	if !ok {
		return
	}
	if err := s.reports.Delete(r.Context(), projectID, reportID); err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": reportID})
}

// handleShareReport serves POST /api/v1/projects/{projectId}/reports/{reportId}/share.
// This is the only REST response that carries the raw share token.
func (s *Server) handleShareReport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	reportID, ok := parseUUIDParam(w, r, "reportId")
	if !ok {
		return
	}
	var req reportShareHTTPRequest
	if err := decodeOptionalJSONBody(w, r, &req); err != nil {
		return
	}
	res, err := s.reports.ShareReport(r.Context(), projectID, reportID, req.Rotate)
	if err != nil {
		s.handleReportShareError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"report":         res.Report,
		"share_token":    res.ShareToken,
		"share_url":      res.ShareURL(),
		"already_shared": res.AlreadyShared,
	})
}

// handleUnshareReport serves DELETE /api/v1/projects/{projectId}/reports/{reportId}/share.
func (s *Server) handleUnshareReport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	reportID, ok := parseUUIDParam(w, r, "reportId")
	if !ok {
		return
	}
	meta, err := s.reports.UnshareReport(r.Context(), projectID, reportID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"report": meta, "revoked": true})
}

// ---------------------------------------------------------------------------
// Templates REST.
// ---------------------------------------------------------------------------

// handleListReportTemplates serves GET /api/v1/projects/{projectId}/templates.
func (s *Server) handleListReportTemplates(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	items, remaining, err := s.reportTemplates.List(r.Context(), projectID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": items, "remaining": remaining})
}

// handleSaveReportTemplate serves POST /api/v1/projects/{projectId}/templates: a create
// (201), or an overwrite in place when id is supplied (200).
func (s *Server) handleSaveReportTemplate(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req reportTemplateSaveHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	tmpl, created, err := s.reportTemplates.Save(r.Context(), reports.SaveTemplateInput{
		ProjectID:    projectID,
		TemplateID:   req.ID,
		Name:         req.Name,
		Description:  req.Description,
		Instructions: req.Instructions,
		HTMLTemplate: req.HTMLTemplate,
		CreatedBy:    reports.CreatedByUser,
	})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"template": tmpl, "created": created})
}

// handlePutReportTemplate serves PUT /api/v1/projects/{projectId}/templates/{templateId}.
// Built-in templates answer 409.
func (s *Server) handlePutReportTemplate(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	templateID, ok := parseUUIDParam(w, r, "templateId")
	if !ok {
		return
	}
	var req reportTemplatePutHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	tmpl, _, err := s.reportTemplates.Save(r.Context(), reports.SaveTemplateInput{
		ProjectID:    projectID,
		TemplateID:   &templateID,
		Name:         req.Name,
		Description:  req.Description,
		Instructions: req.Instructions,
		HTMLTemplate: req.HTMLTemplate,
		CreatedBy:    reports.CreatedByUser,
	})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"template": tmpl})
}

// handleDeleteReportTemplate serves DELETE /api/v1/projects/{projectId}/templates/{templateId}.
// Built-in templates answer 409.
func (s *Server) handleDeleteReportTemplate(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	templateID, ok := parseUUIDParam(w, r, "templateId")
	if !ok {
		return
	}
	if err := s.reportTemplates.Delete(r.Context(), projectID, templateID); err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": templateID})
}

// ---------------------------------------------------------------------------
// Sandboxed report documents (spec 4.2): /r/{reportId} (session) and /r/share/{token}
// (cookie-exempt local loopback link) share one renderer and one 404.
// ---------------------------------------------------------------------------

// handleReportDocument serves GET and HEAD /r/{reportId} inside the session group.
func (s *Server) handleReportDocument(w http.ResponseWriter, r *http.Request) {
	reportID, err := uuid.Parse(chi.URLParam(r, "reportId"))
	if err != nil {
		writeReportDocumentNotFound(w)
		return
	}
	doc, err := s.reports.DocumentByID(r.Context(), reportID)
	if err != nil {
		s.writeReportDocumentError(w, r, err)
		return
	}
	writeReportDocument(w, r, doc.HTML)
}

// handleSharedReportDocument serves GET and HEAD /r/share/{token} without a session. The
// service shape-gates the token and sees only its hash; every miss is the same 404.
func (s *Server) handleSharedReportDocument(w http.ResponseWriter, r *http.Request) {
	doc, err := s.reports.DocumentByShareToken(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		s.writeReportDocumentError(w, r, err)
		return
	}
	writeReportDocument(w, r, doc.HTML)
}

// writeReportDocument copies the shared renderer's headers verbatim and writes the body
// on GET only. It adds no cookie and no other security header.
func writeReportDocument(w http.ResponseWriter, r *http.Request, html string) {
	resp := reports.BuildDocumentResponse(html, r.URL.Query().Get("print") == "1")
	h := w.Header()
	for k, v := range resp.Headers {
		h.Set(k, v)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(resp.Body)
	}
}

// writeReportDocumentNotFound is the single /r miss response: fixed status, headers and
// body, independent of why the lookup missed.
func writeReportDocumentNotFound(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	writeJSONErrorWithCode(w, http.StatusNotFound, "NOT_FOUND", reportDocumentNotFoundMessage)
}

// writeReportDocumentError maps a document lookup failure. Not-found is the uniform 404;
// anything else is logged with the capability-redacted path and answered with a generic
// 500, so neither the token nor driver text reaches the client.
func (s *Server) writeReportDocumentError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, domain.ErrNotFound) {
		writeReportDocumentNotFound(w)
		return
	}
	if s.logger != nil {
		s.logger.ErrorContext(r.Context(), "report document error",
			slog.String("method", r.Method),
			slog.String("path", redactedRequestPath(r)),
			slog.String("err", err.Error()),
		)
	}
	writeJSONErrorWithCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
}
