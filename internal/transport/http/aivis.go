package httpserver

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

type putAIVisTrackerRequest struct {
	TargetBrandName   projects.OptionalString    `json:"target_brand_name"`
	TargetBrandDomain projects.OptionalString    `json:"target_brand_domain"`
	BrandAliases      *[]string                  `json:"brand_aliases"`
	Competitors       *[]aivis.TrackerCompetitor `json:"competitors"`
	Engines           []aivis.Engine             `json:"engines"`
	CountryCode       *string                    `json:"country_code"`
	LocationCode      *int                       `json:"location_code"`
	LanguageCode      *string                    `json:"language_code"`
	Prompts           []aivis.PromptPatchItem    `json:"prompts"`
	ArchivePromptIDs  []uuid.UUID                `json:"archive_prompt_ids"`
}

type patchAIVisScheduleTimeRequest struct {
	Hour        int    `json:"hour"`
	Minute      int    `json:"minute"`
	Weekday     *int   `json:"weekday"`
	TimeZone    string `json:"time_zone"`
	TimeZoneAlt string `json:"timeZone"`
}

type patchAIVisScheduleRequest struct {
	Enabled          *bool                          `json:"enabled"`
	ScheduleInterval *aivis.ScheduleInterval        `json:"schedule_interval"`
	ScheduleTime     *patchAIVisScheduleTimeRequest `json:"schedule_time"`
}

type importAIVisPromptsJSONRequest struct {
	CSV string `json:"csv"`
}

type reEvaluateAIVisRunRequest struct {
	BrandSpecs []domain.AIVisibilityBrandSpec `json:"brand_specs"`
}

// writeAIVisError maps typed *aivis.AiVisibilityError codes (including 410 EXPORT_EXPIRED,
// 502 EVALUATOR_UNAVAILABLE, and optional run_id on 409 RUN_IN_PROGRESS) and remote
// capability sentinels to deterministic JSON envelopes before delegating remaining errors
// to writeExternalDomainError.
func (s *Server) writeAIVisError(w http.ResponseWriter, r *http.Request, err error) {
	var aiErr *aivis.AiVisibilityError
	if errors.As(err, &aiErr) {
		status, fallbackCode := domain.ErrorStatusAndCode(aiErr)
		code := strings.TrimSpace(aiErr.Code)
		if code == "" {
			code = fallbackCode
		}
		switch code {
		case aivis.CodeExportExpired:
			status = http.StatusGone
		case aivis.CodeEvaluatorUnavailable:
			status = http.StatusBadGateway
		}
		if status >= http.StatusInternalServerError && s.logger != nil {
			s.logger.ErrorContext(r.Context(), "ai visibility http handler error",
				slog.String("method", r.Method),
				slog.String("path", redactedRequestPath(r)),
				slog.String("code", code),
				slog.String("err", s.sanitizeExternalText(err.Error())),
			)
		}
		msg := strings.TrimSpace(s.sanitizeExternalText(aiErr.Error()))
		if status >= http.StatusInternalServerError &&
			code != aivis.CodeEvaluatorUnavailable &&
			!errors.Is(err, domain.ErrExternalAuth) &&
			!errors.Is(err, domain.ErrExternalUnavailable) &&
			!errors.Is(err, domain.ErrExternalUnsupportedEndpoint) {
			msg = "internal server error"
		}
		if msg == "" {
			msg = "request failed"
		}
		payload := map[string]any{
			"error": msg,
			"code":  code,
		}
		if aiErr.RunID != nil && *aiErr.RunID != uuid.Nil {
			payload["run_id"] = aiErr.RunID.String()
		}
		writeJSON(w, status, payload)
		return
	}

	if errors.Is(err, domain.ErrRemoteUnavailable) ||
		errors.Is(err, domain.ErrRemoteAuth) ||
		errors.Is(err, domain.ErrRemoteQuota) {
		if s.logger != nil {
			s.logger.ErrorContext(r.Context(), "ai visibility remote capability error",
				slog.String("method", r.Method),
				slog.String("path", redactedRequestPath(r)),
				slog.String("code", aivis.CodeEvaluatorUnavailable),
				slog.String("err", s.sanitizeExternalText(err.Error())),
			)
		}
		msg := strings.TrimSpace(s.sanitizeExternalText(domain.UserMessage(err)))
		if msg == "" {
			msg = "remote evaluator request failed"
		}
		writeJSONErrorWithCode(w, http.StatusBadGateway, aivis.CodeEvaluatorUnavailable, msg)
		return
	}

	if errors.Is(err, domain.ErrInvalidResponse) {
		if s.logger != nil {
			s.logger.ErrorContext(r.Context(), "ai visibility invalid upstream response",
				slog.String("method", r.Method),
				slog.String("path", redactedRequestPath(r)),
				slog.String("code", "INVALID_RESPONSE"),
				slog.String("err", s.sanitizeExternalText(err.Error())),
			)
		}
		msg := strings.TrimSpace(s.sanitizeExternalText(domain.UserMessage(err)))
		if msg == "" {
			msg = "invalid upstream response"
		}
		writeJSONErrorWithCode(w, http.StatusBadGateway, "INVALID_RESPONSE", msg)
		return
	}

	s.writeExternalDomainError(w, r, err)
}

func parseAIVisEnginesQuery(r *http.Request) []aivis.Engine {
	values := r.URL.Query()["engines"]
	var out []aivis.Engine
	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		for _, part := range strings.Split(trimmed, ",") {
			out = append(out, aivis.Engine(strings.TrimSpace(part)))
		}
	}
	return out
}

func (s *Server) handleGetAIVisTracker(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	state, err := s.aivisConfig.GetTracker(r.Context(), projectID)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handlePutAIVisTracker(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req putAIVisTrackerRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	in := aivis.SaveTrackerInput{
		BrandAliases:     req.BrandAliases,
		Competitors:      req.Competitors,
		Engines:          req.Engines,
		CountryCode:      req.CountryCode,
		LocationCode:     req.LocationCode,
		LanguageCode:     req.LanguageCode,
		Prompts:          req.Prompts,
		ArchivePromptIDs: req.ArchivePromptIDs,
	}
	if req.TargetBrandName.Set {
		if req.TargetBrandName.Value == nil {
			in.ClearBrandName = true
		} else {
			in.TargetBrandName = req.TargetBrandName.Value
		}
	}
	if req.TargetBrandDomain.Set {
		if req.TargetBrandDomain.Value == nil {
			in.ClearBrandDomain = true
		} else {
			in.TargetBrandDomain = req.TargetBrandDomain.Value
		}
	}

	res, err := s.aivisConfig.SaveTracker(r.Context(), projectID, in)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGenerateAIVisPrompts(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var in aivis.GeneratePromptsInput
	if err := decodeJSONBody(w, r, &in); err != nil {
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.aivisConfig.GeneratePrompts(r.Context(), projectID, in)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePatchAIVisSchedule(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req patchAIVisScheduleRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "enabled is required")
		return
	}

	in := aivis.SetScheduleInput{
		Enabled:          *req.Enabled,
		ScheduleInterval: req.ScheduleInterval,
	}
	if req.ScheduleTime != nil {
		tz := strings.TrimSpace(req.ScheduleTime.TimeZone)
		tzAlt := strings.TrimSpace(req.ScheduleTime.TimeZoneAlt)
		if tz != "" && tzAlt != "" && tz != tzAlt {
			writeJSONError(w, http.StatusBadRequest, "specify only one of time_zone or timeZone")
			return
		}
		if tz == "" {
			tz = tzAlt
		}
		in.ScheduleTime = &aivis.ScheduleTime{
			Hour:     req.ScheduleTime.Hour,
			Minute:   req.ScheduleTime.Minute,
			Weekday:  req.ScheduleTime.Weekday,
			TimeZone: tz,
		}
	}

	res, err := s.aivisConfig.SetSchedule(r.Context(), projectID, in)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleImportAIVisPrompts(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	rawCT := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType := ""
	if rawCT != "" {
		parsed, _, err := mime.ParseMediaType(rawCT)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid Content-Type header")
			return
		}
		mediaType = strings.ToLower(strings.TrimSpace(parsed))
	}

	var csvData []byte
	switch mediaType {
	case "text/csv":
		if r.Body != nil {
			limited := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
			defer limited.Close()
			raw, err := io.ReadAll(limited)
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
					return
				}
				writeJSONError(w, http.StatusBadRequest, "failed to read request body")
				return
			}
			csvData = raw
		}
	case "", "application/json":
		var req importAIVisPromptsJSONRequest
		if err := decodeJSONBody(w, r, &req); err != nil {
			return
		}
		csvData = []byte(req.CSV)
	default:
		writeJSONError(w, http.StatusBadRequest, "unsupported Content-Type: expected text/csv or application/json")
		return
	}

	res, err := s.aivisConfig.ImportPromptsCSV(r.Context(), projectID, csvData)
	if err != nil {
		if len(res.Errors) > 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":  s.sanitizeExternalText(domain.UserMessage(err)),
				"code":   "VALIDATION_ERROR",
				"errors": res.Errors,
			})
			return
		}
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleExportAIVisPrompts(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	includeArchived, ok := parseBoolQuery(w, r, "include_archived", false)
	if !ok {
		return
	}

	csvBytes, err := s.aivisConfig.ExportPromptsCSV(r.Context(), projectID, includeArchived)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="ai-prompts.csv"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(csvBytes)
}

func (s *Server) handleEstimateAIVisCost(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var in aivis.EstimateCostInput
	if err := decodeOptionalJSONObject(w, r, &in); err != nil {
		return
	}

	est, err := s.aivisConfig.EstimateCost(r.Context(), projectID, in)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"estimate": est,
	})
}

func (s *Server) handleRunAIVisCheck(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var in aivis.RunCheckInput
	if err := decodeJSONBody(w, r, &in); err != nil {
		return
	}

	res, err := s.aivisConfig.RunCheck(r.Context(), projectID, in)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListAIVisRuns(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if hasLimit && (limit < 1 || limit > aivis.MaxListRunsLimit) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", aivis.MaxListRunsLimit))
		return
	}

	runs, err := s.aivisResults.ListRuns(r.Context(), projectID, limit)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	if runs == nil {
		runs = []aivis.RunView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"runs": runs,
	})
}

func (s *Server) handleGetAIVisRun(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	runID, ok := parseUUIDParam(w, r, "runId")
	if !ok {
		return
	}

	run, err := s.aivisResults.GetRun(r.Context(), projectID, runID)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"run": run,
	})
}

func (s *Server) handleReEvaluateAIVisRun(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	runID, ok := parseUUIDParam(w, r, "runId")
	if !ok {
		return
	}

	var req reEvaluateAIVisRunRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.aivisResults.ReEvaluateRun(r.Context(), projectID, runID, req.BrandSpecs)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAIVisResults(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	runID, ok := parseOptionalUUIDQuery(w, r, "run_id")
	if !ok {
		return
	}
	promptID, ok := parseOptionalUUIDQuery(w, r, "prompt_id")
	if !ok {
		return
	}
	includeHistory, ok := parseBoolQuery(w, r, "include_history", false)
	if !ok {
		return
	}
	competitorGap, ok := parseBoolQuery(w, r, "competitor_gap", false)
	if !ok {
		return
	}
	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if hasLimit && (limit < 1 || limit > aivis.MaxResultsLimit) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", aivis.MaxResultsLimit))
		return
	}

	q := r.URL.Query()
	res, err := s.aivisResults.GetResults(r.Context(), projectID, aivis.ResultsQueryInput{
		RunID:          runID,
		Topic:          strings.TrimSpace(q.Get("topic")),
		Engines:        parseAIVisEnginesQuery(r),
		PromptID:       promptID,
		IncludeHistory: includeHistory,
		CompetitorGap:  competitorGap,
		Branded:        strings.TrimSpace(q.Get("branded")),
		Cursor:         strings.TrimSpace(q.Get("cursor")),
		Limit:          limit,
	})
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAIVisObservation(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	observationID, ok := parseUUIDParam(w, r, "observationId")
	if !ok {
		return
	}
	full, ok := parseBoolQuery(w, r, "full", false)
	if !ok {
		return
	}

	res, err := s.aivisResults.GetAnswer(r.Context(), projectID, observationID, full)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAIVisSources(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	runID, ok := parseOptionalUUIDQuery(w, r, "run_id")
	if !ok {
		return
	}
	promptID, ok := parseOptionalUUIDQuery(w, r, "prompt_id")
	if !ok {
		return
	}
	includeHistory, ok := parseBoolQuery(w, r, "include_history", false)
	if !ok {
		return
	}
	competitorGap, ok := parseBoolQuery(w, r, "competitor_gap", false)
	if !ok {
		return
	}
	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if hasLimit && (limit < 1 || limit > aivis.MaxResultsLimit) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", aivis.MaxResultsLimit))
		return
	}

	q := r.URL.Query()
	res, err := s.aivisResults.GetSources(r.Context(), projectID, aivis.SourcesQueryInput{
		RunID:          runID,
		Topic:          strings.TrimSpace(q.Get("topic")),
		Engines:        parseAIVisEnginesQuery(r),
		PromptID:       promptID,
		IncludeHistory: includeHistory,
		CompetitorGap:  competitorGap,
		Branded:        strings.TrimSpace(q.Get("branded")),
		GroupBy:        strings.TrimSpace(q.Get("group_by")),
		Ownership:      strings.TrimSpace(q.Get("ownership")),
		Cursor:         strings.TrimSpace(q.Get("cursor")),
		Limit:          limit,
	})
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAIVisTrend(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	days, hasDays, ok := parseOptionalIntQuery(w, r, "days")
	if !ok {
		return
	}
	if hasDays && days != 7 && days != 28 && days != 90 {
		writeJSONError(w, http.StatusBadRequest, "days must be one of 7, 28, or 90")
		return
	}
	branded := strings.TrimSpace(r.URL.Query().Get("branded"))

	res, err := s.aivisResults.GetTrend(r.Context(), projectID, days, branded)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateAIVisExport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var in aivis.ExportInput
	if err := decodeOptionalJSONObject(w, r, &in); err != nil {
		return
	}

	meta, err := s.aivisResults.CreateExport(r.Context(), projectID, in)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (s *Server) handleDownloadAIVisExport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	exportID, ok := parseUUIDParam(w, r, "exportId")
	if !ok {
		return
	}

	file, err := s.aivisResults.OpenExport(r.Context(), projectID, exportID)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	defer func() { _ = file.Close() }()

	fileName := filepath.Base(strings.TrimSpace(file.FileName))
	if fileName == "" || fileName == "." || fileName == "/" || strings.ContainsAny(fileName, "\"\r\n\\") {
		fileName = fmt.Sprintf("ai-visibility-%s.%s", exportID.String(), file.Format)
	}
	contentType := strings.TrimSpace(file.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fileName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	if file.SizeBytes >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))
	}
	w.WriteHeader(http.StatusOK)
	if file.Reader != nil {
		_, _ = io.Copy(w, file.Reader)
	}
}

// --- Wave 30 Stateless AI Visibility HTTP Handlers ---

type patchAIVisResearchKeywordsRequest struct {
	Add    []string `json:"add"`
	Remove []string `json:"remove"`
}

type startAIVisResearchSetupRequest struct {
	EstimateOnly      bool     `json:"estimate_only"`
	MaxCostUSD        *float64 `json:"max_cost_usd"`
	RunSeededTracking bool     `json:"run_seeded_tracking"`
}

type startAIVisResearchSetupHTTPResponse struct {
	Keywords []string                     `json:"keywords"`
	Status   string                       `json:"status"`
	Review   *websiteResearchHTTPResponse `json:"review"`
}

type runAIVisPromptResearchRequest struct {
	Keyword      string   `json:"keyword"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
	EstimateOnly bool     `json:"estimate_only"`
}

type exploreAIVisPromptRequest struct {
	Prompt               string            `json:"prompt"`
	Models               []aivis.ModelSlug `json:"models"`
	WebSearch            *bool             `json:"web_search"`
	WebSearchCountryCode string            `json:"web_search_country_code"`
	HighlightBrand       string            `json:"highlight_brand"`
	MaxCostUSD           *float64          `json:"max_cost_usd"`
	EstimateOnly         bool              `json:"estimate_only"`
}

type brandLookupAIVisRequest struct {
	Query        string   `json:"query"`
	Competitors  []string `json:"competitors"`
	Scope        string   `json:"scope"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
	EstimateOnly bool     `json:"estimate_only"`
}

// writeAIVisPaidError handles dry-run *external.EstimateOnlyError / domain.ErrEstimateOnly
// identically to writePaidHandlerError while preserving typed *aivis.AiVisibilityError codes
// for all remaining errors.
func (s *Server) writeAIVisPaidError(w http.ResponseWriter, r *http.Request, err error) {
	var estErr *external.EstimateOnlyError
	if errors.As(err, &estErr) {
		writeJSON(w, http.StatusOK, estimateOnlyHTTPResponse{
			EstimateOnly: true,
			Estimate:     estErr.Estimate,
		})
		return
	}
	if errors.Is(err, domain.ErrEstimateOnly) {
		writeJSON(w, http.StatusOK, estimateOnlyHTTPResponse{
			EstimateOnly: true,
		})
		return
	}
	s.writeAIVisError(w, r, err)
}

func websiteResearchDraftToHTTPResponse(draft *aivis.WebsiteResearchDraft) *websiteResearchHTTPResponse {
	if draft == nil {
		return nil
	}
	competitors := make([]verifiedCompetitorHTTPDTO, 0, len(draft.Competitors))
	for _, c := range draft.Competitors {
		competitors = append(competitors, verifiedCompetitorHTTPDTO{
			Name:      c.Name,
			Domain:    c.Domain,
			Notes:     c.Notes,
			SourceURL: c.SourceURL,
		})
	}
	topics := make([]suggestedTopicHTTPDTO, 0, len(draft.SuggestedTopics))
	for _, t := range draft.SuggestedTopics {
		prompts := make([]string, len(t.Prompts))
		copy(prompts, t.Prompts)
		topics = append(topics, suggestedTopicHTTPDTO{
			Name:    t.Name,
			Prompts: prompts,
		})
	}
	keywordsList := make([]string, len(draft.SuggestedKeywords))
	copy(keywordsList, draft.SuggestedKeywords)

	return &websiteResearchHTTPResponse{
		Name:                draft.Name,
		Domain:              draft.Domain,
		Overview:            draft.Overview,
		Competitors:         competitors,
		PreserveCompetitors: draft.PreserveCompetitors,
		SuggestedTopics:     topics,
		SuggestedKeywords:   keywordsList,
	}
}

func normalizeResearchKeywordsResult(res *aivis.ResearchKeywordsResult) {
	if res.Keywords == nil {
		res.Keywords = []string{}
	}
	if res.TrackedTopics == nil {
		res.TrackedTopics = []string{}
	}
}

func allBrandLookupPlatformsFailed(r aivis.BrandLookupResult) bool {
	if r.HasData || r.TotalMentions != nil || len(r.PerPlatform) == 0 {
		return false
	}
	for _, entry := range r.ShareOfVoice {
		if entry.Mentions != nil {
			return false
		}
	}
	for _, p := range r.PerPlatform {
		if strings.TrimSpace(p.Error) == "" {
			return false
		}
		if p.Mentions != nil || len(p.TopPages) > 0 || len(p.TopQueries) > 0 {
			return false
		}
	}
	return true
}

func joinBrandLookupPlatformErrors(platforms []aivis.BrandLookupPlatformResult) string {
	parts := make([]string, 0, len(platforms))
	for _, p := range platforms {
		msg := strings.TrimSpace(p.Error)
		if msg == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", p.Platform, msg))
	}
	if len(parts) == 0 {
		return "brand lookup upstream provider unavailable"
	}
	return strings.Join(parts, "; ")
}

func (s *Server) handleGetAIVisResearchKeywords(w http.ResponseWriter, r *http.Request) {
	if s.aivisResearch == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	res, err := s.aivisResearch.ListResearchKeywords(r.Context(), projectID)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	normalizeResearchKeywordsResult(&res)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePatchAIVisResearchKeywords(w http.ResponseWriter, r *http.Request) {
	if s.aivisResearch == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req patchAIVisResearchKeywordsRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	res, err := s.aivisResearch.UpdateResearchKeywords(r.Context(), projectID, req.Add, req.Remove)
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	normalizeResearchKeywordsResult(&res)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStartAIVisResearchSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.aivisResearch == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req startAIVisResearchSetupRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, websiteResearchWriteDeadline)

	res, err := s.aivisResearch.StartResearchSetup(r.Context(), projectID, aivis.StartResearchSetupInput{
		EstimateOnly:      req.EstimateOnly,
		MaxCostUSD:        req.MaxCostUSD,
		RunSeededTracking: req.RunSeededTracking,
		RequireDomain:     false,
	})
	if err != nil {
		s.writeAIVisPaidError(w, r, err)
		return
	}

	kws := res.Keywords
	if kws == nil {
		kws = []string{}
	}
	writeJSON(w, http.StatusOK, startAIVisResearchSetupHTTPResponse{
		Keywords: kws,
		Status:   res.Status,
		Review:   websiteResearchDraftToHTTPResponse(res.Review),
	})
}

func (s *Server) handleRunAIVisPromptResearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.aivisResearch == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req runAIVisPromptResearchRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.aivisResearch.ResearchPrompts(r.Context(), projectID, aivis.ResearchPromptsInput{
		Keyword:      req.Keyword,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	if res.Prompts == nil {
		res.Prompts = []aivis.ResearchedPrompt{}
	}
	for i := range res.Prompts {
		if res.Prompts[i].Variants == nil {
			res.Prompts[i].Variants = []string{}
		}
		if res.Prompts[i].Sources == nil {
			res.Prompts[i].Sources = []aivis.ResearchedPromptSource{}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleExploreAIVisPrompt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.aivisExplorer == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req exploreAIVisPromptRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.aivisExplorer.ExplorePrompt(r.Context(), projectID, aivis.ExplorePromptInput{
		Prompt:                    req.Prompt,
		Models:                    req.Models,
		WebSearch:                 req.WebSearch,
		WebSearchCountryCode:      req.WebSearchCountryCode,
		HighlightBrand:            req.HighlightBrand,
		AutoResolveProjectCountry: false,
		EstimateOnly:              req.EstimateOnly,
		MaxCostUSD:                req.MaxCostUSD,
	})
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	if res.Results == nil {
		res.Results = []aivis.ExplorerModelResult{}
	}
	for i := range res.Results {
		if res.Results[i].Citations == nil {
			res.Results[i].Citations = []aivis.ExplorerCitation{}
		}
		if res.Results[i].FanOutQueries == nil {
			res.Results[i].FanOutQueries = []string{}
		}
		if res.Results[i].HighlightSpans == nil {
			res.Results[i].HighlightSpans = []domain.AIVisibilityTextSpan{}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAIVisBrandLookup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.aivisBrandLookup == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req brandLookupAIVisRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.aivisBrandLookup.Lookup(r.Context(), projectID, aivis.BrandLookupInput{
		Query:        req.Query,
		Competitors:  req.Competitors,
		Scope:        req.Scope,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writeAIVisError(w, r, err)
		return
	}
	if !req.EstimateOnly && allBrandLookupPlatformsFailed(res.Result) {
		s.writeAIVisError(w, r, fmt.Errorf("%w: %s", domain.ErrExternalUnavailable, joinBrandLookupPlatformErrors(res.Result.PerPlatform)))
		return
	}
	if res.Result.Competitors == nil {
		res.Result.Competitors = []string{}
	}
	if res.Result.PerPlatform == nil {
		res.Result.PerPlatform = []aivis.BrandLookupPlatformResult{}
	}
	if res.Result.ShareOfVoice == nil {
		res.Result.ShareOfVoice = []aivis.ShareOfVoiceEntry{}
	}
	writeJSON(w, http.StatusOK, res)
}
