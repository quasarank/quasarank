package httpserver

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/domain"
)

type startAuditRequest struct {
	StartURL           string   `json:"startUrl"`
	MaxPages           *int     `json:"maxPages"`
	LighthouseStrategy string   `json:"lighthouseStrategy"`
	RenderJavaScript   bool     `json:"renderJavaScript"`
	ExcludePaths       []string `json:"excludePaths"`
}

type startAuditResponse struct {
	AuditID      uuid.UUID          `json:"auditId"`
	JobID        *uuid.UUID         `json:"jobId"`
	Status       domain.AuditStatus `json:"status"`
	CurrentPhase domain.AuditPhase  `json:"currentPhase"`
}

type listAuditsResponse struct {
	Audits     []domain.AuditListItem `json:"audits"`
	TotalCount int                    `json:"totalCount"`
}

type listAuditPagesResponse struct {
	Rows       []domain.AuditPageRow `json:"rows"`
	TotalCount int                   `json:"totalCount"`
}

type listAuditIssuesResponse struct {
	Rows       []domain.AuditIssue `json:"rows"`
	TotalCount int                 `json:"totalCount"`
}

type cancelAuditResponse struct {
	AuditID uuid.UUID          `json:"auditId"`
	Status  domain.AuditStatus `json:"status"`
}

type deleteAuditResponse struct {
	Deleted bool `json:"deleted"`
}

func (s *Server) handleAuditError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, domain.ErrBlockedTarget) {
		writeJSONErrorWithCode(w, http.StatusUnprocessableEntity, "CRAWL_TARGET_BLOCKED", domain.UserMessage(err))
		return
	}
	s.handleDomainError(w, r, err)
}

func (s *Server) handleStartAudit(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req startAuditRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	maxPages := 0
	if req.MaxPages != nil {
		if *req.MaxPages < domain.MinAuditPages || *req.MaxPages > domain.MaxAuditPages {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("maxPages must be between %d and %d", domain.MinAuditPages, domain.MaxAuditPages))
			return
		}
		maxPages = *req.MaxPages
	}

	created, err := s.audits.StartAudit(r.Context(), audit.StartAuditInput{
		ProjectID:          projectID,
		StartURL:           req.StartURL,
		MaxPages:           maxPages,
		LighthouseStrategy: req.LighthouseStrategy,
		RenderJavaScript:   req.RenderJavaScript,
		ExcludePaths:       req.ExcludePaths,
	})
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}

	writeJSON(w, http.StatusAccepted, startAuditResponse{
		AuditID:      created.ID,
		JobID:        created.JobID,
		Status:       created.Status,
		CurrentPhase: created.CurrentPhase,
	})
}

func (s *Server) handleListAudits(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if hasLimit && limit < 1 {
		writeJSONError(w, http.StatusBadRequest, "limit must be >= 1")
		return
	}

	offset, hasOffset, ok := parseOptionalIntQuery(w, r, "offset")
	if !ok {
		return
	}
	if hasOffset && offset < 0 {
		writeJSONError(w, http.StatusBadRequest, "offset must be >= 0")
		return
	}

	items, total, err := s.audits.ListAudits(r.Context(), projectID, limit, offset)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	if items == nil {
		items = []domain.AuditListItem{}
	}

	writeJSON(w, http.StatusOK, listAuditsResponse{
		Audits:     items,
		TotalCount: total,
	})
}

func (s *Server) handleGetAuditCapabilities(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	caps, err := s.audits.GetCapabilities(r.Context(), projectID)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, caps)
}

func (s *Server) handleGetAuditSummary(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}

	summary, err := s.audits.GetSummary(r.Context(), projectID, auditID)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	if summary.IssueGroups == nil {
		summary.IssueGroups = []domain.IssueGroupCount{}
	}
	if summary.Lighthouse == nil {
		summary.Lighthouse = []domain.AuditLighthouseResult{}
	}

	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleListAuditPages(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}

	page, hasPage, ok := parseOptionalIntQuery(w, r, "page")
	if !ok {
		return
	}
	if hasPage && page < 1 {
		writeJSONError(w, http.StatusBadRequest, "page must be >= 1")
		return
	}

	pageSize, hasPageSize, ok := parseOptionalIntQuery(w, r, "pageSize")
	if !ok {
		return
	}
	if hasPageSize && pageSize < 1 {
		writeJSONError(w, http.StatusBadRequest, "pageSize must be >= 1")
		return
	}

	var statusCodePtr *int
	if sc, has, valid := parseOptionalIntQuery(w, r, "statusCode"); !valid {
		return
	} else if has {
		if sc < 0 {
			writeJSONError(w, http.StatusBadRequest, "statusCode must be >= 0")
			return
		}
		statusCodePtr = &sc
	}

	var minWordsPtr *int
	if v, has, valid := parseOptionalIntQuery(w, r, "minWords"); !valid {
		return
	} else if has {
		if v < 0 {
			writeJSONError(w, http.StatusBadRequest, "minWords must be >= 0")
			return
		}
		minWordsPtr = &v
	}

	var maxWordsPtr *int
	if v, has, valid := parseOptionalIntQuery(w, r, "maxWords"); !valid {
		return
	} else if has {
		if v < 0 {
			writeJSONError(w, http.StatusBadRequest, "maxWords must be >= 0")
			return
		}
		maxWordsPtr = &v
	}

	var minResponseMsPtr *int
	if v, has, valid := parseOptionalIntQuery(w, r, "minResponseMs"); !valid {
		return
	} else if has {
		if v < 0 {
			writeJSONError(w, http.StatusBadRequest, "minResponseMs must be >= 0")
			return
		}
		minResponseMsPtr = &v
	}

	var maxResponseMsPtr *int
	if v, has, valid := parseOptionalIntQuery(w, r, "maxResponseMs"); !valid {
		return
	} else if has {
		if v < 0 {
			writeJSONError(w, http.StatusBadRequest, "maxResponseMs must be >= 0")
			return
		}
		maxResponseMsPtr = &v
	}

	q := r.URL.Query()
	filter := domain.PageFilter{
		Page:          page,
		PageSize:      pageSize,
		Sort:          strings.TrimSpace(q.Get("sort")),
		Order:         strings.TrimSpace(q.Get("order")),
		Query:         strings.TrimSpace(q.Get("query")),
		URLContains:   strings.TrimSpace(q.Get("urlContains")),
		Status:        strings.TrimSpace(q.Get("status")),
		StatusCode:    statusCodePtr,
		FetchClass:    strings.TrimSpace(q.Get("fetchClass")),
		MinWords:      minWordsPtr,
		MaxWords:      maxWordsPtr,
		MinResponseMs: minResponseMsPtr,
		MaxResponseMs: maxResponseMsPtr,
		MissingAlt:    strings.TrimSpace(q.Get("missingAlt")),
	}

	rows, total, err := s.audits.ListPages(r.Context(), projectID, auditID, filter)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	if rows == nil {
		rows = []domain.AuditPageRow{}
	}

	writeJSON(w, http.StatusOK, listAuditPagesResponse{
		Rows:       rows,
		TotalCount: total,
	})
}

func (s *Server) handleGetAuditPageDetail(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}
	pageID := strings.TrimSpace(chi.URLParam(r, "pageId"))
	if pageID == "" {
		writeJSONError(w, http.StatusBadRequest, "pageId is required")
		return
	}

	detail, err := s.audits.GetPageDetail(r.Context(), projectID, auditID, pageID)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	if detail.Issues == nil {
		detail.Issues = []domain.AuditIssue{}
	}
	if detail.Lighthouse == nil {
		detail.Lighthouse = []domain.AuditLighthouseResult{}
	}
	if detail.Inlinks == nil {
		detail.Inlinks = []string{}
	}
	if detail.Outlinks == nil {
		detail.Outlinks = []string{}
	}

	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleListAuditIssues(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}

	page, hasPage, ok := parseOptionalIntQuery(w, r, "page")
	if !ok {
		return
	}
	if hasPage && page < 1 {
		writeJSONError(w, http.StatusBadRequest, "page must be >= 1")
		return
	}

	pageSize, hasPageSize, ok := parseOptionalIntQuery(w, r, "pageSize")
	if !ok {
		return
	}
	if hasPageSize && pageSize < 1 {
		writeJSONError(w, http.StatusBadRequest, "pageSize must be >= 1")
		return
	}

	q := r.URL.Query()
	filter := domain.IssueFilter{
		IssueType: strings.TrimSpace(q.Get("issueType")),
		Severity:  domain.IssueSeverity(strings.ToLower(strings.TrimSpace(q.Get("severity")))),
		Page:      page,
		PageSize:  pageSize,
	}

	rows, total, err := s.audits.ListIssues(r.Context(), projectID, auditID, filter)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	if rows == nil {
		rows = []domain.AuditIssue{}
	}

	writeJSON(w, http.StatusOK, listAuditIssuesResponse{
		Rows:       rows,
		TotalCount: total,
	})
}

func (s *Server) handleCancelAudit(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}
	if err := decodeJSONBody(w, r, nil); err != nil {
		return
	}

	cancelled, err := s.audits.CancelAudit(r.Context(), projectID, auditID)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, cancelAuditResponse{
		AuditID: cancelled.ID,
		Status:  cancelled.Status,
	})
}

func (s *Server) handleDeleteAudit(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}

	if err := s.audits.DeleteAudit(r.Context(), projectID, auditID); err != nil {
		s.handleAuditError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, deleteAuditResponse{
		Deleted: true,
	})
}

// --- 10/20 crawler credentials and Lighthouse export endpoints ---

// crawlerCredentialProblemCode is the machine code of a 422 credential rejection envelope.
const crawlerCredentialProblemCode = "CRAWLER_CREDENTIAL_INVALID"

// lighthouseCacheExpiredCode is the machine code of a 404 evicted-report envelope.
const lighthouseCacheExpiredCode = "CACHE_EXPIRED"

type putCrawlerCredentialRequest struct {
	Host          string     `json:"host"`
	Provider      string     `json:"provider"`
	SecretPayload string     `json:"secretPayload"`
	ExpiresAt     *time.Time `json:"expiresAt"`
}

type listCrawlerCredentialsResponse struct {
	Credentials []domain.CrawlerCredentialSummary `json:"credentials"`
}

type crawlerCredentialResponse struct {
	Credential domain.CrawlerCredentialSummary `json:"credential"`
}

type crawlerCredentialProblemResponse struct {
	Error   string                          `json:"error"`
	Code    string                          `json:"code"`
	Problem domain.CrawlerCredentialProblem `json:"problem"`
}

type lighthouseCacheExpiredResponse struct {
	Error  string                       `json:"error"`
	Code   string                       `json:"code"`
	Result domain.AuditLighthouseResult `json:"result"`
}

func (s *Server) handleListCrawlerCredentials(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	creds, err := s.audits.ListCrawlerCredentials(r.Context(), projectID)
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	if creds == nil {
		creds = []domain.CrawlerCredentialSummary{}
	}

	writeJSON(w, http.StatusOK, listCrawlerCredentialsResponse{Credentials: creds})
}

func (s *Server) handlePutCrawlerCredential(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req putCrawlerCredentialRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	saved, problem, err := s.audits.SaveCrawlerCredential(r.Context(), audit.SaveCrawlerCredentialInput{
		ProjectID:     projectID,
		Host:          req.Host,
		Provider:      req.Provider,
		SecretPayload: req.SecretPayload,
		ExpiresAt:     req.ExpiresAt,
	})
	if err != nil {
		s.handleAuditError(w, r, err)
		return
	}
	// Save reports a 422-class rejection as (zero summary, problem, nil).
	if problem != nil {
		writeJSON(w, http.StatusUnprocessableEntity, crawlerCredentialProblemResponse{
			Error:   CrawlerCredentialProblemMessage(*problem),
			Code:    crawlerCredentialProblemCode,
			Problem: *problem,
		})
		return
	}

	writeJSON(w, http.StatusOK, crawlerCredentialResponse{Credential: saved})
}

func (s *Server) handleDeleteCrawlerCredential(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	credentialID, ok := parseUUIDParam(w, r, "credentialId")
	if !ok {
		return
	}

	if err := s.audits.DeleteCrawlerCredential(r.Context(), projectID, credentialID); err != nil {
		s.handleAuditError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, deleteAuditResponse{Deleted: true})
}

func (s *Server) handleGetAuditLighthouseExport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	auditID, ok := parseUUIDParam(w, r, "auditId")
	if !ok {
		return
	}
	resultID := strings.TrimSpace(chi.URLParam(r, "resultId"))
	if resultID == "" {
		writeJSONError(w, http.StatusBadRequest, "resultId is required")
		return
	}

	q := r.URL.Query()
	resp, res, err := s.audits.GetLighthouseExport(r.Context(), projectID, auditID, resultID, q.Get("export"), q.Get("category"))
	if err != nil {
		if errors.Is(err, domain.ErrLighthouseCacheExpired) && res != nil {
			writeJSON(w, http.StatusNotFound, lighthouseCacheExpiredResponse{
				Error:  "lighthouse report is no longer cached; re-run the audit to regenerate it",
				Code:   lighthouseCacheExpiredCode,
				Result: *res,
			})
			return
		}
		s.handleAuditError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

// CrawlerCredentialProblemMessage renders a secret-free human-readable message for a
// rejected crawler credential save (hosts are public; cookie values are never echoed).
func CrawlerCredentialProblemMessage(p domain.CrawlerCredentialProblem) string {
	switch p.Reason {
	case audit.CrawlerProblemExpired:
		return fmt.Sprintf("the credential for %s has already expired", p.Host)
	default:
		return fmt.Sprintf("the credential for %s is invalid", p.Host)
	}
}
