package httpserver

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

type domainOverviewRequest struct {
	Domain       string   `json:"domain"`
	Scope        string   `json:"scope"`
	LocationCode *int     `json:"location_code"`
	LanguageCode *string  `json:"language_code"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type domainRankedKeywordsRequest struct {
	Domain       string                            `json:"domain"`
	Scope        string                            `json:"scope"`
	LocationCode *int                              `json:"location_code"`
	LanguageCode *string                           `json:"language_code"`
	ItemTypes    []string                          `json:"item_types"`
	Page         *int                              `json:"page"`
	PageSize     *int                              `json:"page_size"`
	SortMode     string                            `json:"sort_mode"`
	SortOrder    string                            `json:"sort_order"`
	Filters      *domainintel.RankedKeywordsFilter `json:"filters"`
	Search       string                            `json:"search"`
	EstimateOnly bool                              `json:"estimate_only"`
	MaxCostUSD   *float64                          `json:"max_cost_usd"`
}

type domainRelevantPagesRequest struct {
	Domain       string                           `json:"domain"`
	Scope        string                           `json:"scope"`
	LocationCode *int                             `json:"location_code"`
	LanguageCode *string                          `json:"language_code"`
	Page         *int                             `json:"page"`
	PageSize     *int                             `json:"page_size"`
	SortMode     string                           `json:"sort_mode"`
	SortOrder    string                           `json:"sort_order"`
	Filters      *domainintel.RelevantPagesFilter `json:"filters"`
	Search       string                           `json:"search"`
	EstimateOnly bool                             `json:"estimate_only"`
	MaxCostUSD   *float64                         `json:"max_cost_usd"`
}

type domainSerpCompetitorsRequest struct {
	Keywords          []string `json:"keywords"`
	LocationCode      *int     `json:"location_code"`
	LanguageCode      *string  `json:"language_code"`
	ItemTypes         []string `json:"item_types"`
	IncludeSubdomains *bool    `json:"include_subdomains"`
	ExcludeDomains    []string `json:"exclude_domains"`
	SortBy            string   `json:"sort_by"`
	Limit             *int     `json:"limit"`
	Offset            *int     `json:"offset"`
	EstimateOnly      bool     `json:"estimate_only"`
	MaxCostUSD        *float64 `json:"max_cost_usd"`
}

type domainSuggestedKeywordsRequest struct {
	Domain       string   `json:"domain"`
	Scope        string   `json:"scope"`
	LocationCode *int     `json:"location_code"`
	LanguageCode *string  `json:"language_code"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type domainEstimateResponse struct {
	EstimateOnly bool                        `json:"estimate_only"`
	Estimate     external.CostEstimateReport `json:"estimate"`
}

func parseOptionalDomainScope(raw string) (*domainintel.Scope, error) {
	scope, ok, err := domainintel.ParseScope(raw)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return &scope, nil
}

func validateOptionalDomainPagination(pagePtr, pageSizePtr *int) (int, int, error) {
	var page, pageSize int
	if pagePtr != nil {
		if *pagePtr < 1 {
			return 0, 0, fmt.Errorf("%w: page must be >= 1", domain.ErrValidation)
		}
		page = *pagePtr
	}
	if pageSizePtr != nil {
		switch *pageSizePtr {
		case 50, 100, 200:
			pageSize = *pageSizePtr
		default:
			return 0, 0, fmt.Errorf("%w: page_size must be one of 50, 100, 200 (got %d)", domain.ErrValidation, *pageSizePtr)
		}
	}
	return page, pageSize, nil
}

func validateOptionalDomainCompetitorsPagination(limitPtr, offsetPtr *int) (int, int, error) {
	var limit, offset int
	if limitPtr != nil {
		if *limitPtr < 1 || *limitPtr > 100 {
			return 0, 0, fmt.Errorf("%w: limit must be between 1 and 100", domain.ErrValidation)
		}
		limit = *limitPtr
	}
	if offsetPtr != nil {
		if *offsetPtr < 0 || *offsetPtr > 1000 {
			return 0, 0, fmt.Errorf("%w: offset must be between 0 and 1000", domain.ErrValidation)
		}
		offset = *offsetPtr
	}
	return limit, offset, nil
}

func (s *Server) writeDomainIntelErrorOrEstimate(w http.ResponseWriter, r *http.Request, err error) {
	var estErr *external.EstimateOnlyError
	if errors.As(err, &estErr) {
		writeJSON(w, http.StatusOK, domainEstimateResponse{
			EstimateOnly: true,
			Estimate:     estErr.Estimate,
		})
		return
	}
	s.writeExternalDomainError(w, r, err)
}

func (s *Server) handleDomainOverview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req domainOverviewRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	scopePtr, err := parseOptionalDomainScope(req.Scope)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.domainIntel.GetOverview(ctx, domainintel.OverviewInput{
		ProjectID:    projectID,
		Domain:       req.Domain,
		Scope:        scopePtr,
		LocationCode: req.LocationCode,
		LanguageCode: req.LanguageCode,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writeDomainIntelErrorOrEstimate(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDomainRankedKeywords(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req domainRankedKeywordsRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	scopePtr, err := parseOptionalDomainScope(req.Scope)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	page, pageSize, err := validateOptionalDomainPagination(req.Page, req.PageSize)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	var filters domainintel.RankedKeywordsFilter
	if req.Filters != nil {
		filters = *req.Filters
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.domainIntel.GetRankedKeywords(ctx, domainintel.RankedKeywordsInput{
		ProjectID:    projectID,
		Domain:       req.Domain,
		Scope:        scopePtr,
		LocationCode: req.LocationCode,
		LanguageCode: req.LanguageCode,
		ItemTypes:    req.ItemTypes,
		Page:         page,
		PageSize:     pageSize,
		SortMode:     req.SortMode,
		SortOrder:    req.SortOrder,
		Filters:      filters,
		Search:       req.Search,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writeDomainIntelErrorOrEstimate(w, r, err)
		return
	}
	if res.Keywords == nil {
		res.Keywords = []domainintel.RankedKeywordRow{}
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDomainRelevantPages(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req domainRelevantPagesRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	scopePtr, err := parseOptionalDomainScope(req.Scope)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	page, pageSize, err := validateOptionalDomainPagination(req.Page, req.PageSize)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	var filters domainintel.RelevantPagesFilter
	if req.Filters != nil {
		filters = *req.Filters
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.domainIntel.GetRelevantPages(ctx, domainintel.RelevantPagesInput{
		ProjectID:    projectID,
		Domain:       req.Domain,
		Scope:        scopePtr,
		LocationCode: req.LocationCode,
		LanguageCode: req.LanguageCode,
		Page:         page,
		PageSize:     pageSize,
		SortMode:     req.SortMode,
		SortOrder:    req.SortOrder,
		Filters:      filters,
		Search:       req.Search,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writeDomainIntelErrorOrEstimate(w, r, err)
		return
	}
	if res.Pages == nil {
		res.Pages = []domainintel.RelevantPageRow{}
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDomainSerpCompetitors(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req domainSerpCompetitorsRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	limit, offset, err := validateOptionalDomainCompetitorsPagination(req.Limit, req.Offset)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.domainIntel.FindSerpCompetitors(ctx, domainintel.FindSerpCompetitorsInput{
		ProjectID:         projectID,
		Keywords:          req.Keywords,
		LocationCode:      req.LocationCode,
		LanguageCode:      req.LanguageCode,
		ItemTypes:         req.ItemTypes,
		IncludeSubdomains: req.IncludeSubdomains,
		ExcludeDomains:    req.ExcludeDomains,
		SortBy:            req.SortBy,
		Limit:             limit,
		Offset:            offset,
		EstimateOnly:      req.EstimateOnly,
		MaxCostUSD:        req.MaxCostUSD,
	})
	if err != nil {
		s.writeDomainIntelErrorOrEstimate(w, r, err)
		return
	}
	if res.Competitors == nil {
		res.Competitors = []domainintel.SerpCompetitorRow{}
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDomainSuggestedKeywords(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req domainSuggestedKeywordsRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	scopePtr, err := parseOptionalDomainScope(req.Scope)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.domainIntel.GetSuggestedKeywords(ctx, domainintel.SuggestedKeywordsInput{
		ProjectID:    projectID,
		Domain:       req.Domain,
		Scope:        scopePtr,
		LocationCode: req.LocationCode,
		LanguageCode: req.LanguageCode,
		EstimateOnly: req.EstimateOnly,
		MaxCostUSD:   req.MaxCostUSD,
	})
	if err != nil {
		s.writeDomainIntelErrorOrEstimate(w, r, err)
		return
	}
	if res.Keywords == nil {
		res.Keywords = []domainintel.SuggestedKeywordRow{}
	}

	writeJSON(w, http.StatusOK, res)
}
