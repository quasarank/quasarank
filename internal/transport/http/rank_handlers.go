package httpserver

import (
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

// Errors: every rank handler writes errors through writeExternalDomainError, the writer
// for vendor-backed non-first-party routes. It keeps the domain status and code mapping
// and redacts configured vendor secrets from the response message and the 5xx log.

const (
	// rankLocationProbeWriteDeadline covers create and PATCH, which may run one
	// sub-national location_name sandbox probe (10s timeout) plus 5s of headroom.
	rankLocationProbeWriteDeadline = 15 * time.Second

	// rankRunsDefaultLimit is the runs page size when the limit query is absent (Spec 4.1).
	// The rank service owns the 1..100 range; the handler only rejects an explicit 0,
	// which the service would read as "use the default".
	rankRunsDefaultLimit = 20
)

// ---------------------------------------------------------------------------
// Request DTOs (snake_case, Spec 4.1). Unknown fields, including a body copy of a path
// parameter (project_id, config_id), are rejected by decodeJSONBody.
// ---------------------------------------------------------------------------

type rankCreateConfigHTTPRequest struct {
	Domain           string             `json:"domain"`
	CountryCode      *string            `json:"country_code"`
	LocationCode     *int               `json:"location_code"`
	LanguageCode     *string            `json:"language_code"`
	LocationName     *string            `json:"location_name"`
	Devices          *string            `json:"devices"`
	SERPDepth        *int               `json:"serp_depth"`
	ScheduleInterval *string            `json:"schedule_interval"`
	ScheduleTime     *rank.ScheduleTime `json:"schedule_time"`
}

type rankUpdateConfigHTTPRequest struct {
	Domain           *string            `json:"domain"`
	CountryCode      *string            `json:"country_code"`
	LocationCode     *int               `json:"location_code"`
	LanguageCode     *string            `json:"language_code"`
	LocationName     *string            `json:"location_name"`
	Devices          *string            `json:"devices"`
	SERPDepth        *int               `json:"serp_depth"`
	ScheduleInterval *string            `json:"schedule_interval"`
	ScheduleTime     *rank.ScheduleTime `json:"schedule_time"`
	IsActive         *bool              `json:"is_active"`
}

type rankAddKeywordsHTTPRequest struct {
	Keywords  []string `json:"keywords"`
	MatchCase bool     `json:"match_case"`
}

type rankKeywordIDsHTTPRequest struct {
	KeywordIDs []uuid.UUID `json:"keyword_ids"`
}

type rankPinKeywordsHTTPRequest struct {
	KeywordIDs []uuid.UUID `json:"keyword_ids"`
	Pinned     *bool       `json:"pinned"`
}

type rankRefreshMetricsHTTPRequest struct {
	KeywordIDs []uuid.UUID `json:"keyword_ids"`
	MaxCostUSD *float64    `json:"max_cost_usd"`
}

type rankEstimateHTTPRequest struct {
	AdditionalKeywords []string    `json:"additional_keywords"`
	KeywordIDs         []uuid.UUID `json:"keyword_ids"`
}

type rankTriggerRunHTTPRequest struct {
	KeywordIDs []uuid.UUID `json:"keyword_ids"`
	MaxCostUSD *float64    `json:"max_cost_usd"`
}

// ---------------------------------------------------------------------------
// Response wrappers (Spec 4.1)
// ---------------------------------------------------------------------------

type rankConfigsHTTPResponse struct {
	Configs []rank.ConfigSummary `json:"configs"`
}

type rankConfigHTTPResponse struct {
	Config rank.Config `json:"config"`
}

type rankConfigDetailHTTPResponse struct {
	Config    rank.Config     `json:"config"`
	LatestRun *rank.RunStatus `json:"latest_run"`
}

type rankDeleteConfigHTTPResponse struct {
	Archived bool      `json:"archived"`
	Deleted  bool      `json:"deleted"`
	ID       uuid.UUID `json:"id"`
}

type rankKeywordsHTTPResponse struct {
	Keywords []rank.Keyword `json:"keywords"`
}

// rankAddKeywordsHTTPResponse is the Spec 4.1 add wrapper; the service's skipped count
// is not part of it.
type rankAddKeywordsHTTPResponse struct {
	Added     int             `json:"added"`
	AddedIDs  []uuid.UUID     `json:"added_ids"`
	OverLimit *rank.OverLimit `json:"over_limit,omitempty"`
}

type rankPinKeywordsHTTPResponse struct {
	Updated int `json:"updated"`
}

type rankRunsHTTPResponse struct {
	Runs []rank.RunStatus `json:"runs"`
}

type rankTrendHTTPResponse struct {
	Points []rank.ConfigTrendPoint `json:"points"`
}

type rankKeywordHistoryHTTPResponse struct {
	KeywordID uuid.UUID                  `json:"keyword_id"`
	Points    []rank.KeywordHistoryPoint `json:"points"`
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// rankScope parses the projectId and configId path parameters (400 on a non-UUID).
func rankScope(w http.ResponseWriter, r *http.Request) (projectID, configID uuid.UUID, ok bool) {
	if projectID, ok = parseUUIDParam(w, r, "projectId"); !ok {
		return uuid.Nil, uuid.Nil, false
	}
	if configID, ok = parseUUIDParam(w, r, "configId"); !ok {
		return uuid.Nil, uuid.Nil, false
	}
	return projectID, configID, true
}

// rankIntQuery reads an optional integer query parameter: def when absent, 400 on a
// non-integer. Range checks stay in the rank service, so an explicit value such as
// since_days=0 still reaches it and is rejected there. The one exception is the runs
// limit, whose explicit 0 handleListRankRuns rejects because ListRuns reads 0 as the
// default.
func rankIntQuery(w http.ResponseWriter, r *http.Request, key string, def int) (int, bool) {
	n, present, ok := parseOptionalIntQuery(w, r, key)
	if !ok {
		return 0, false
	}
	if !present {
		return def, true
	}
	return n, true
}

// ---------------------------------------------------------------------------
// Configs
// ---------------------------------------------------------------------------

func (s *Server) handleListRankConfigs(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	configs, err := s.rank.ListConfigs(r.Context(), projectID)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if configs == nil {
		configs = []rank.ConfigSummary{}
	}
	writeJSON(w, http.StatusOK, rankConfigsHTTPResponse{Configs: configs})
}

func (s *Server) handleCreateRankConfig(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req rankCreateConfigHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	s.extendWriteDeadline(w, r, rankLocationProbeWriteDeadline)
	cfg, err := s.rank.CreateConfig(r.Context(), projectID, rank.CreateConfigRequest{
		Domain:           req.Domain,
		CountryCode:      req.CountryCode,
		LocationCode:     req.LocationCode,
		LanguageCode:     req.LanguageCode,
		LocationName:     req.LocationName,
		Devices:          req.Devices,
		SERPDepth:        req.SERPDepth,
		ScheduleInterval: req.ScheduleInterval,
		ScheduleTime:     req.ScheduleTime,
		Surface:          rank.SurfaceUI,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, rankConfigHTTPResponse{Config: cfg})
}

func (s *Server) handleGetRankConfig(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	cfg, err := s.rank.GetConfig(r.Context(), projectID, configID)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	latest, err := s.rank.GetLatestRun(r.Context(), projectID, configID)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rankConfigDetailHTTPResponse{Config: cfg, LatestRun: latest})
}

func (s *Server) handlePatchRankConfig(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankUpdateConfigHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	s.extendWriteDeadline(w, r, rankLocationProbeWriteDeadline)
	cfg, err := s.rank.UpdateConfig(r.Context(), projectID, configID, rank.UpdateConfigRequest{
		Domain:           req.Domain,
		CountryCode:      req.CountryCode,
		LocationCode:     req.LocationCode,
		LanguageCode:     req.LanguageCode,
		LocationName:     req.LocationName,
		Devices:          req.Devices,
		SERPDepth:        req.SERPDepth,
		ScheduleInterval: req.ScheduleInterval,
		ScheduleTime:     req.ScheduleTime,
		IsActive:         req.IsActive,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rankConfigHTTPResponse{Config: cfg})
}

// handleDeleteRankConfig archives the config (default) or, with permanent=true, deletes
// it with its schedule.
func (s *Server) handleDeleteRankConfig(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	permanent, ok := parseBoolQuery(w, r, "permanent", false)
	if !ok {
		return
	}
	var err error
	if permanent {
		err = s.rank.DeleteConfig(r.Context(), projectID, configID)
	} else {
		err = s.rank.ArchiveConfig(r.Context(), projectID, configID)
	}
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rankDeleteConfigHTTPResponse{Archived: !permanent, Deleted: permanent, ID: configID})
}

// ---------------------------------------------------------------------------
// Keywords
// ---------------------------------------------------------------------------

func (s *Server) handleListRankKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	kws, err := s.rank.ListKeywords(r.Context(), projectID, configID)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if kws == nil {
		kws = []rank.Keyword{}
	}
	writeJSON(w, http.StatusOK, rankKeywordsHTTPResponse{Keywords: kws})
}

// handleAddRankKeywords adds keywords with $0 cached metrics. UI clicks are exempt from
// the scheduled-cost ceiling and never enqueue a check.
func (s *Server) handleAddRankKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankAddKeywordsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	res, err := s.rank.AddKeywords(r.Context(), projectID, configID, rank.AddKeywordsRequest{
		Keywords:  req.Keywords,
		MatchCase: req.MatchCase,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if res.AddedIDs == nil {
		res.AddedIDs = []uuid.UUID{}
	}
	writeJSON(w, http.StatusOK, rankAddKeywordsHTTPResponse{Added: res.Added, AddedIDs: res.AddedIDs, OverLimit: res.OverLimit})
}

func (s *Server) handleRemoveRankKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankKeywordIDsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	res, err := s.rank.RemoveKeywords(r.Context(), projectID, configID, req.KeywordIDs)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if res.RemovedIDs == nil {
		res.RemovedIDs = []uuid.UUID{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePinRankKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankPinKeywordsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.Pinned == nil {
		s.writeExternalDomainError(w, r, fmt.Errorf("%w: pinned is required", domain.ErrValidation))
		return
	}
	updated, err := s.rank.SetKeywordsPinned(r.Context(), projectID, configID, req.KeywordIDs, *req.Pinned)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rankPinKeywordsHTTPResponse{Updated: updated})
}

// handleRefreshRankMetrics runs the explicit, budget-guarded metrics refresh under the
// keywords upstream write deadline (m14).
func (s *Server) handleRefreshRankMetrics(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankRefreshMetricsHTTPRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}
	s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)
	res, err := s.rank.RefreshMetrics(r.Context(), projectID, configID, rank.RefreshMetricsRequest{
		KeywordIDs: req.KeywordIDs,
		MaxCostUSD: req.MaxCostUSD,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------------------
// Estimate and runs
// ---------------------------------------------------------------------------

func (s *Server) handleEstimateRankCheck(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankEstimateHTTPRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}
	est, err := s.rank.EstimateCost(r.Context(), projectID, configID, rank.EstimateRequest{
		AdditionalKeywords: req.AdditionalKeywords,
		KeywordIDs:         req.KeywordIDs,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, est)
}

// handleTriggerRankRun starts a manual check (202). An active run gives 409 CONFLICT
// through rank.ActiveRunConflictError, which unwraps to domain.ErrConflict.
func (s *Server) handleTriggerRankRun(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	var req rankTriggerRunHTTPRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}
	res, err := s.rank.TriggerRun(r.Context(), projectID, configID, rank.TriggerRunRequest{
		KeywordIDs: req.KeywordIDs,
		MaxCostUSD: req.MaxCostUSD,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleListRankRuns(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	limit, ok := rankIntQuery(w, r, "limit", rankRunsDefaultLimit)
	if !ok {
		return
	}
	if limit == 0 {
		// Same wording as rank.Service.ListRuns, which owns the range.
		s.writeExternalDomainError(w, r, fmt.Errorf("%w: limit must be 1..100, got 0", domain.ErrValidation))
		return
	}
	runs, err := s.rank.ListRuns(r.Context(), projectID, configID, limit)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if runs == nil {
		runs = []rank.RunStatus{}
	}
	writeJSON(w, http.StatusOK, rankRunsHTTPResponse{Runs: runs})
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

func (s *Server) handleGetRankResults(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	compare := r.URL.Query().Get("compare")
	if !r.URL.Query().Has("compare") {
		compare = rank.DefaultComparePeriod
	}
	res, err := s.rank.GetLatestResults(r.Context(), projectID, configID, compare)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if res.Rows == nil {
		res.Rows = []rank.RankResultRow{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetRankTrend(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	sinceDays, ok := rankIntQuery(w, r, "since_days", rank.DefaultHistoryDays)
	if !ok {
		return
	}
	points, err := s.rank.GetConfigTrend(r.Context(), projectID, configID, r.URL.Query().Get("device"), sinceDays)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if points == nil {
		points = []rank.ConfigTrendPoint{}
	}
	writeJSON(w, http.StatusOK, rankTrendHTTPResponse{Points: points})
}

func (s *Server) handleGetRankMatrix(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	runLimit, ok := rankIntQuery(w, r, "run_limit", rank.DefaultMatrixRuns)
	if !ok {
		return
	}
	res, err := s.rank.GetPositionMatrix(r.Context(), projectID, configID, r.URL.Query().Get("device"), runLimit, nil)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetRankKeywordHistory(w http.ResponseWriter, r *http.Request) {
	projectID, configID, ok := rankScope(w, r)
	if !ok {
		return
	}
	keywordID, ok := parseUUIDParam(w, r, "keywordId")
	if !ok {
		return
	}
	sinceDays, ok := rankIntQuery(w, r, "since_days", rank.DefaultHistoryDays)
	if !ok {
		return
	}
	points, err := s.rank.GetKeywordHistory(r.Context(), projectID, configID, keywordID, sinceDays)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if points == nil {
		points = []rank.KeywordHistoryPoint{}
	}
	writeJSON(w, http.StatusOK, rankKeywordHistoryHTTPResponse{KeywordID: keywordID, Points: points})
}
