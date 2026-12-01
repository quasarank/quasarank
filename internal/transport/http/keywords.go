package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	keywordsUpstreamWriteDeadline = 65 * time.Second
	serpCheckWriteDeadline        = 45 * time.Second

	defaultRESTSavedPageSize = 50
	serpProcessingDefaultMsg = "Retry with identical parameters to collect at zero cost."
)

type generateKeywordSuggestionsHTTPRequest struct {
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type keywordsResearchHTTPRequest struct {
	Keywords           []string              `json:"keywords"`
	LocationCode       *int                  `json:"location_code"`
	LanguageCode       *string               `json:"language_code"`
	LocationName       string                `json:"location_name"`
	ResultLimit        int                   `json:"result_limit"`
	Mode               keywords.ResearchMode `json:"mode"`
	IncludeClickstream bool                  `json:"include_clickstream"`
	GroupKeywords      bool                  `json:"group_keywords"`
	EstimateOnly       bool                  `json:"estimate_only"`
	MaxCostUSD         *float64              `json:"max_cost_usd"`
}

type keywordsMetricsHTTPRequest struct {
	Keywords             []string `json:"keywords"`
	LocationCode         *int     `json:"location_code"`
	LanguageCode         *string  `json:"language_code"`
	LocationName         string   `json:"location_name"`
	IncludeClickstream   bool     `json:"include_clickstream"`
	IncludeMonthlyTrends *bool    `json:"include_monthly_trends"`
	SortBy               string   `json:"sort_by"`
	EstimateOnly         bool     `json:"estimate_only"`
	MaxCostUSD           *float64 `json:"max_cost_usd"`
}

type saveKeywordMetricHTTPRequest struct {
	Keyword           string                        `json:"keyword"`
	LocationCode      int                           `json:"location_code"`
	LanguageCode      string                        `json:"language_code"`
	SearchVolume      *int                          `json:"search_volume"`
	CPC               *float64                      `json:"cpc"`
	Competition       *float64                      `json:"competition"`
	KeywordDifficulty *int                          `json:"keyword_difficulty"`
	Intent            *string                       `json:"intent"`
	MonthlySearches   []keywords.MonthlySearchPoint `json:"monthly_searches"`
	Trend             []keywords.MonthlySearchPoint `json:"trend"`
	FetchedAt         *time.Time                    `json:"fetched_at"`
}

type saveKeywordsHTTPRequest struct {
	Keywords     []string                       `json:"keywords"`
	LocationCode *int                           `json:"location_code"`
	LanguageCode *string                        `json:"language_code"`
	Tags         []string                       `json:"tags"`
	TagMode      string                         `json:"tag_mode"`
	Metrics      []saveKeywordMetricHTTPRequest `json:"metrics"`
}

type deleteSavedKeywordsHTTPRequest struct {
	SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
}

type refreshSavedMetricsHTTPRequest struct {
	SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
	EstimateOnly    bool        `json:"estimate_only"`
	MaxCostUSD      *float64    `json:"max_cost_usd"`
}

type manageSavedKeywordTagsHTTPRequest struct {
	SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
	AddTags         []string    `json:"add_tags"`
	RemoveTagIDs    []uuid.UUID `json:"remove_tag_ids"`
}

type updateSavedKeywordTagHTTPRequest struct {
	Name  projects.OptionalString `json:"name"`
	Color projects.OptionalString `json:"color"`
}

type importSavedKeywordsHTTPRequest struct {
	CSVText      string   `json:"csv_text"`
	DefaultTag   string   `json:"default_tag"`
	FetchMetrics bool     `json:"fetch_metrics"`
	LocationCode *int     `json:"location_code"`
	LanguageCode *string  `json:"language_code"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type serpCheckHTTPRequest struct {
	Keyword         string   `json:"keyword"`
	LocationCode    *int     `json:"location_code"`
	LanguageCode    *string  `json:"language_code"`
	LocationName    string   `json:"location_name"`
	Depth           int      `json:"depth"`
	Device          string   `json:"device"`
	FinalURLs       bool     `json:"final_urls"`
	IncludeFeatures bool     `json:"include_features"`
	EstimateOnly    bool     `json:"estimate_only"`
	MaxCostUSD      *float64 `json:"max_cost_usd"`
}

type serpProcessingHTTPResponse struct {
	Status  string `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type serpCompletedHTTPResponse struct {
	Status           string                    `json:"status"`
	RequestedKeyword string                    `json:"requested_keyword"`
	Depth            int                       `json:"depth"`
	Items            []keywords.MergedSerpItem `json:"items"`
	OrganicItems     []keywords.SerpResultItem `json:"organic_items"`
	Reason           string                    `json:"reason,omitempty"`
	CacheHit         bool                      `json:"cache_hit"`
}

func (s *Server) handleGetKeywordSuggestions(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	res, err := s.keywords.GetSuggested(r.Context(), projectID)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if res.Suggestions == nil {
		res.Suggestions = []keywords.SuggestedKeyword{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGenerateKeywordSuggestions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req generateKeywordSuggestionsHTTPRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)

	res, err := s.keywords.GenerateSuggested(r.Context(), projectID, keywords.GenerateSuggestedOptions{
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}
	if res.Suggestions == nil {
		res.Suggestions = []keywords.SuggestedKeyword{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListKeywordCountries(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	countries, err := s.keywords.ListCountries(r.Context(), projectID)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if countries == nil {
		countries = []keywords.CountryInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"countries": countries,
	})
}

func (s *Server) handleSearchKeywordLocations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	locVal, hasLoc, ok := parseOptionalIntQuery(w, r, "location_code")
	if !ok {
		return
	}
	var locPtr *int
	if hasLoc {
		if locVal <= 0 {
			writeJSONError(w, http.StatusBadRequest, "location_code must be a positive integer")
			return
		}
		locPtr = &locVal
	}

	query := r.URL.Query().Get("q")
	s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)

	locations, err := s.keywords.SearchLocations(r.Context(), projectID, locPtr, query)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if locations == nil {
		locations = []keywords.SerpLocationEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"locations": locations,
	})
}

func (s *Server) handleResearchKeywords(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req keywordsResearchHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)

	res, err := s.keywords.Research(r.Context(), keywords.ResearchInput{
		ProjectID:          projectID,
		Keywords:           req.Keywords,
		LocationCode:       req.LocationCode,
		LanguageCode:       req.LanguageCode,
		LocationName:       req.LocationName,
		ResultLimit:        req.ResultLimit,
		Mode:               req.Mode,
		IncludeClickstream: req.IncludeClickstream,
		GroupKeywords:      req.GroupKeywords,
		EstimateOnly:       req.EstimateOnly,
		MaxCostUSD:         req.MaxCostUSD,
	})
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}
	normalizeResearchRowsNonNil(&res.Rows)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetKeywordMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req keywordsMetricsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)

	res, err := s.keywords.GetKeywordMetrics(r.Context(), keywords.GetKeywordMetricsInput{
		ProjectID:            projectID,
		Keywords:             req.Keywords,
		LocationCode:         req.LocationCode,
		LanguageCode:         req.LanguageCode,
		LocationName:         req.LocationName,
		IncludeClickstream:   req.IncludeClickstream,
		IncludeMonthlyTrends: req.IncludeMonthlyTrends,
		SortBy:               req.SortBy,
		EstimateOnly:         req.EstimateOnly,
		MaxCostUSD:           req.MaxCostUSD,
	})
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}
	normalizeResearchRowsNonNil(&res.Rows)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListSavedKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	filter, ok := parseSavedKeywordsListFilter(w, r, projectID, true)
	if !ok {
		return
	}

	page, err := s.keywords.ListSaved(r.Context(), filter)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if page.Rows == nil {
		page.Rows = []keywords.SavedKeywordRow{}
	}
	for i := range page.Rows {
		if page.Rows[i].Tags == nil {
			page.Rows[i].Tags = []keywords.SavedKeywordTag{}
		}
		if page.Rows[i].MonthlySearches == nil {
			page.Rows[i].MonthlySearches = []keywords.MonthlySearchPoint{}
		}
	}
	if page.Tags == nil {
		page.Tags = []keywords.SavedKeywordTagSummary{}
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleSaveKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req saveKeywordsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	var locCode int
	if req.LocationCode != nil {
		if *req.LocationCode <= 0 {
			writeJSONError(w, http.StatusBadRequest, "location_code must be a positive integer")
			return
		}
		locCode = *req.LocationCode
	}
	var langCode string
	if req.LanguageCode != nil {
		langCode = strings.TrimSpace(*req.LanguageCode)
	}

	metrics := make([]keywords.KeywordMetricUpsert, 0, len(req.Metrics))
	for _, m := range req.Metrics {
		monthly := m.MonthlySearches
		if len(monthly) == 0 && len(m.Trend) > 0 {
			monthly = m.Trend
		}
		var fetchedAt time.Time
		if m.FetchedAt != nil {
			fetchedAt = *m.FetchedAt
		}
		metrics = append(metrics, keywords.KeywordMetricUpsert{
			Keyword:           m.Keyword,
			LocationCode:      m.LocationCode,
			LanguageCode:      m.LanguageCode,
			SearchVolume:      m.SearchVolume,
			CPC:               m.CPC,
			Competition:       m.Competition,
			KeywordDifficulty: m.KeywordDifficulty,
			Intent:            m.Intent,
			MonthlySearches:   monthly,
			FetchedAt:         fetchedAt,
		})
	}

	ids, err := s.keywords.Save(r.Context(), keywords.SaveKeywordsBatchInput{
		ProjectID:    projectID,
		Keywords:     req.Keywords,
		LocationCode: locCode,
		LanguageCode: langCode,
		TagNames:     req.Tags,
		TagMode:      req.TagMode,
		Metrics:      metrics,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"saved_keyword_ids": ids,
	})
}

func (s *Server) handleDeleteSavedKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req deleteSavedKeywordsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	deleted, err := s.keywords.RemoveSaved(r.Context(), projectID, req.SavedKeywordIDs)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{
		"deleted_count": deleted,
	})
}

func (s *Server) handleRefreshSavedKeywordMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req refreshSavedMetricsHTTPRequest
	if err := decodeOptionalJSONObject(w, r, &req); err != nil {
		return
	}
	if req.SavedKeywordIDs != nil {
		if len(req.SavedKeywordIDs) == 0 || len(req.SavedKeywordIDs) > keywords.MaxRemoveOrTagKeywordIDs {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("saved_keyword_ids must contain between 1 and %d entries when provided", keywords.MaxRemoveOrTagKeywordIDs))
			return
		}
		for _, id := range req.SavedKeywordIDs {
			if id == uuid.Nil {
				writeJSONError(w, http.StatusBadRequest, "saved_keyword_ids must not contain nil UUID")
				return
			}
		}
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)

	res, err := s.keywords.RefreshSavedKeywordMetrics(r.Context(), keywords.RefreshSavedMetricsInput{
		ProjectID:       projectID,
		SavedKeywordIDs: req.SavedKeywordIDs,
		EstimateOnly:    req.EstimateOnly,
		MaxCostUSD:      req.MaxCostUSD,
	})
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleManageSavedKeywordTags(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req manageSavedKeywordTagsHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	res, err := s.keywords.ManageTags(r.Context(), keywords.ManageTagsInput{
		ProjectID:       projectID,
		SavedKeywordIDs: req.SavedKeywordIDs,
		AddTagNames:     req.AddTags,
		RemoveTagIDs:    req.RemoveTagIDs,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if res.AddedTags == nil {
		res.AddedTags = []keywords.SavedKeywordTag{}
	}
	if res.RemovedTagIDs == nil {
		res.RemovedTagIDs = []uuid.UUID{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateSavedKeywordTag(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	tagID, ok := parseUUIDParam(w, r, "tagId")
	if !ok {
		return
	}

	var req updateSavedKeywordTagHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.Name.Set && req.Name.Value == nil {
		writeJSONError(w, http.StatusBadRequest, "name must not be null")
		return
	}

	tag, err := s.keywords.UpdateTag(r.Context(), projectID, tagID, keywords.UpdateTagInput{
		Name:     req.Name.Value,
		ColorSet: req.Color.Set,
		Color:    req.Color.Value,
	})
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tag": tag,
	})
}

func (s *Server) handleDeleteSavedKeywordTag(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	tagID, ok := parseUUIDParam(w, r, "tagId")
	if !ok {
		return
	}

	if err := s.keywords.DeleteTag(r.Context(), projectID, tagID); err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      tagID.String(),
	})
}

func (s *Server) handleImportSavedKeywords(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	in, ok := parseImportSavedKeywordsInput(w, r, projectID)
	if !ok {
		return
	}

	if in.FetchMetrics {
		s.extendWriteDeadline(w, r, keywordsUpstreamWriteDeadline)
	}

	res, err := s.keywords.ImportKeywords(r.Context(), in)
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}
	if res.SavedKeywordIDs == nil {
		res.SavedKeywordIDs = []uuid.UUID{}
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleExportSavedKeywords(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	filter, ok := parseSavedKeywordsListFilter(w, r, projectID, false)
	if !ok {
		return
	}
	includeBOM, ok := parseBoolQuery(w, r, "bom", false)
	if !ok {
		return
	}

	var buf bytes.Buffer
	if _, err := s.keywords.ExportSavedKeywords(r.Context(), filter, &buf, includeBOM); err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="saved-keywords.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleCheckSERP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req serpCheckHTTPRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return
	}

	s.extendWriteDeadline(w, r, serpCheckWriteDeadline)

	res, err := s.keywords.CheckSERP(r.Context(), keywords.CheckSERPInput{
		ProjectID:       projectID,
		Keyword:         req.Keyword,
		LocationCode:    req.LocationCode,
		LanguageCode:    req.LanguageCode,
		LocationName:    req.LocationName,
		Depth:           req.Depth,
		Device:          req.Device,
		FinalURLs:       req.FinalURLs,
		IncludeFeatures: req.IncludeFeatures,
		EstimateOnly:    req.EstimateOnly,
		MaxCostUSD:      req.MaxCostUSD,
	})
	if err != nil {
		s.writePaidHandlerError(w, r, err)
		return
	}

	if res.Status == "processing" {
		code := res.Code
		if code == "" {
			code = "SERP_PROCESSING"
		}
		msg := res.Message
		if msg == "" {
			msg = serpProcessingDefaultMsg
		}
		writeJSON(w, http.StatusAccepted, serpProcessingHTTPResponse{
			Status:  "processing",
			Code:    code,
			Message: msg,
		})
		return
	}

	items := res.Items
	if items == nil {
		items = []keywords.MergedSerpItem{}
	}
	organic := res.OrganicItems
	if organic == nil {
		organic = []keywords.SerpResultItem{}
	}
	writeJSON(w, http.StatusOK, serpCompletedHTTPResponse{
		Status:           res.Status,
		RequestedKeyword: res.RequestedKeyword,
		Depth:            res.Depth,
		Items:            items,
		OrganicItems:     organic,
		Reason:           res.Reason,
		CacheHit:         res.CacheHit,
	})
}

func normalizeResearchRowsNonNil(rows *[]keywords.KeywordResearchRow) {
	if *rows == nil {
		*rows = []keywords.KeywordResearchRow{}
		return
	}
	for i := range *rows {
		if (*rows)[i].Trend == nil {
			(*rows)[i].Trend = []keywords.MonthlySearchPoint{}
		}
	}
}

func parseSavedKeywordsListFilter(w http.ResponseWriter, r *http.Request, projectID uuid.UUID, includePaging bool) (keywords.SavedKeywordListFilter, bool) {
	q := r.URL.Query()
	filter := keywords.SavedKeywordListFilter{
		ProjectID:    projectID,
		Search:       strings.TrimSpace(q.Get("search")),
		IncludeTerms: parseMultiStringQuery(q, "include_terms"),
		ExcludeTerms: parseMultiStringQuery(q, "exclude_terms"),
		TagNames:     parseMultiStringQuery(q, "tag_names"),
		Sort:         strings.TrimSpace(q.Get("sort")),
		Order:        strings.TrimSpace(q.Get("order")),
	}

	if v, has, ok := parseOptionalIntQuery(w, r, "min_volume"); !ok {
		return keywords.SavedKeywordListFilter{}, false
	} else if has {
		filter.MinVolume = &v
	}
	if v, has, ok := parseOptionalIntQuery(w, r, "max_volume"); !ok {
		return keywords.SavedKeywordListFilter{}, false
	} else if has {
		filter.MaxVolume = &v
	}
	if v, has, ok := parseOptionalFloatQuery(w, r, "min_cpc"); !ok {
		return keywords.SavedKeywordListFilter{}, false
	} else if has {
		filter.MinCPC = &v
	}
	if v, has, ok := parseOptionalFloatQuery(w, r, "max_cpc"); !ok {
		return keywords.SavedKeywordListFilter{}, false
	} else if has {
		filter.MaxCPC = &v
	}
	if v, has, ok := parseOptionalIntQuery(w, r, "min_difficulty"); !ok {
		return keywords.SavedKeywordListFilter{}, false
	} else if has {
		filter.MinDifficulty = &v
	}
	if v, has, ok := parseOptionalIntQuery(w, r, "max_difficulty"); !ok {
		return keywords.SavedKeywordListFilter{}, false
	} else if has {
		filter.MaxDifficulty = &v
	}

	rawTagIDs := parseMultiStringQuery(q, "tag_ids")
	if len(rawTagIDs) > 0 {
		tagIDs := make([]uuid.UUID, 0, len(rawTagIDs))
		for _, raw := range rawTagIDs {
			id, err := uuid.Parse(raw)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid UUID query parameter \"tag_ids\": %q", raw))
				return keywords.SavedKeywordListFilter{}, false
			}
			tagIDs = append(tagIDs, id)
		}
		filter.TagIDs = tagIDs
	}

	if includePaging {
		page, hasPage, ok := parseOptionalIntQuery(w, r, "page")
		if !ok {
			return keywords.SavedKeywordListFilter{}, false
		}
		if !hasPage {
			page = 1
		} else if page < 1 {
			writeJSONError(w, http.StatusBadRequest, "page must be >= 1")
			return keywords.SavedKeywordListFilter{}, false
		}
		filter.Page = page

		pageSize, hasPageSize, ok := parseOptionalIntQuery(w, r, "page_size")
		if !ok {
			return keywords.SavedKeywordListFilter{}, false
		}
		if !hasPageSize {
			pageSize = defaultRESTSavedPageSize
		} else if pageSize != 50 && pageSize != 100 && pageSize != 250 {
			writeJSONError(w, http.StatusBadRequest, "page_size must be one of 50, 100, or 250")
			return keywords.SavedKeywordListFilter{}, false
		}
		filter.PageSize = pageSize
	}

	return filter, true
}

func parseMultiStringQuery(q url.Values, key string) []string {
	rawVals := q[key]
	if len(rawVals) == 0 {
		return nil
	}
	out := make([]string, 0, len(rawVals))
	for _, raw := range rawVals {
		for _, part := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseOptionalFloatQuery(w http.ResponseWriter, r *http.Request, key string) (float64, bool, bool) {
	q := r.URL.Query()
	if !q.Has(key) {
		return 0, false, true
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return 0, false, true
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid numeric query parameter %q", key))
		return 0, false, false
	}
	return v, true, true
}

func parseImportSavedKeywordsInput(w http.ResponseWriter, r *http.Request, projectID uuid.UUID) (keywords.ImportKeywordsInput, bool) {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType := ""
	if ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid Content-Type header")
			return keywords.ImportKeywordsInput{}, false
		}
		mediaType = strings.ToLower(strings.TrimSpace(mt))
	}

	if mediaType == "multipart/form-data" {
		return parseMultipartImportInput(w, r, projectID)
	}
	return parseJSONImportInput(w, r, projectID)
}

func parseMultipartImportInput(w http.ResponseWriter, r *http.Request, projectID uuid.UUID) (keywords.ImportKeywordsInput, bool) {
	if r.Body == nil {
		writeJSONError(w, http.StatusBadRequest, "request body must not be empty")
		return keywords.ImportKeywordsInput{}, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, keywords.MaxCSVImportBytes)
	if err := r.ParseMultipartForm(keywords.MaxCSVImportBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "CSV upload exceeds 5 MiB limit")
			return keywords.ImportKeywordsInput{}, false
		}
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid multipart form: %v", err))
		return keywords.ImportKeywordsInput{}, false
	}
	if r.MultipartForm != nil {
		defer func() {
			_ = r.MultipartForm.RemoveAll()
		}()
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "multipart file field \"file\" is required")
		return keywords.ImportKeywordsInput{}, false
	}
	defer func() {
		_ = file.Close()
	}()

	rawCSV, err := io.ReadAll(io.LimitReader(file, keywords.MaxCSVImportBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "CSV upload exceeds 5 MiB limit")
			return keywords.ImportKeywordsInput{}, false
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read uploaded CSV file")
		return keywords.ImportKeywordsInput{}, false
	}
	if len(rawCSV) > keywords.MaxCSVImportBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "CSV upload exceeds 5 MiB limit")
		return keywords.ImportKeywordsInput{}, false
	}

	in := keywords.ImportKeywordsInput{
		ProjectID:  projectID,
		RawCSV:     rawCSV,
		DefaultTag: strings.TrimSpace(r.FormValue("default_tag")),
	}

	if rawFM := strings.TrimSpace(r.FormValue("fetch_metrics")); rawFM != "" {
		v, err := strconv.ParseBool(rawFM)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid boolean form field \"fetch_metrics\"")
			return keywords.ImportKeywordsInput{}, false
		}
		in.FetchMetrics = v
	}
	if rawEO := strings.TrimSpace(r.FormValue("estimate_only")); rawEO != "" {
		v, err := strconv.ParseBool(rawEO)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid boolean form field \"estimate_only\"")
			return keywords.ImportKeywordsInput{}, false
		}
		in.EstimateOnly = v
	}
	if rawLoc := strings.TrimSpace(r.FormValue("location_code")); rawLoc != "" {
		v, err := strconv.Atoi(rawLoc)
		if err != nil || v <= 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid integer form field \"location_code\": must be positive")
			return keywords.ImportKeywordsInput{}, false
		}
		in.LocationCode = &v
	}
	if rawLang := strings.TrimSpace(r.FormValue("language_code")); rawLang != "" {
		in.LanguageCode = &rawLang
	}
	if rawMaxCost := strings.TrimSpace(r.FormValue("max_cost_usd")); rawMaxCost != "" {
		v, err := strconv.ParseFloat(rawMaxCost, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid numeric form field \"max_cost_usd\"")
			return keywords.ImportKeywordsInput{}, false
		}
		in.MaxCostUSD = &v
	}

	return in, true
}

func parseJSONImportInput(w http.ResponseWriter, r *http.Request, projectID uuid.UUID) (keywords.ImportKeywordsInput, bool) {
	if r.Body == nil {
		writeJSONError(w, http.StatusBadRequest, "request body must not be empty")
		return keywords.ImportKeywordsInput{}, false
	}

	limited := http.MaxBytesReader(w, r.Body, keywords.MaxCSVImportBytes)
	defer func() {
		_ = limited.Close()
	}()

	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds 5 MiB limit")
			return keywords.ImportKeywordsInput{}, false
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return keywords.ImportKeywordsInput{}, false
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		writeJSONError(w, http.StatusBadRequest, "request body must not be empty")
		return keywords.ImportKeywordsInput{}, false
	}
	if trimmed[0] != '{' {
		writeJSONError(w, http.StatusBadRequest, "request body must be a JSON object")
		return keywords.ImportKeywordsInput{}, false
	}

	var req importSavedKeywordsHTTPRequest
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, domain.ErrValidation) {
			writeDomainError(w, err)
			return keywords.ImportKeywordsInput{}, false
		}
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return keywords.ImportKeywordsInput{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "unexpected trailing JSON content")
		return keywords.ImportKeywordsInput{}, false
	}

	if req.LocationCode != nil && *req.LocationCode <= 0 {
		writeJSONError(w, http.StatusBadRequest, "location_code must be a positive integer")
		return keywords.ImportKeywordsInput{}, false
	}
	if !validateOptionalMaxCostUSD(w, req.MaxCostUSD) {
		return keywords.ImportKeywordsInput{}, false
	}

	return keywords.ImportKeywordsInput{
		ProjectID:    projectID,
		RawCSV:       []byte(req.CSVText),
		DefaultTag:   strings.TrimSpace(req.DefaultTag),
		LocationCode: req.LocationCode,
		LanguageCode: req.LanguageCode,
		FetchMetrics: req.FetchMetrics,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	}, true
}
