package httpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

type backlinksSummaryRequest struct {
	Target       string   `json:"target"`
	Scope        string   `json:"scope"`
	SaveSnapshot bool     `json:"save_snapshot"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type backlinksSummaryResponse struct {
	Overview   backlinks.BacklinksOverviewResult `json:"overview"`
	SnapshotID *string                           `json:"snapshot_id,omitempty"`
	CacheHit   bool                              `json:"cache_hit"`
}

type backlinksListRequest struct {
	Target       string                         `json:"target"`
	Scope        string                         `json:"scope"`
	Page         *int                           `json:"page"`
	PageSize     *int                           `json:"page_size"`
	SortField    string                         `json:"sort_field"`
	SortOrder    string                         `json:"sort_order"`
	Mode         string                         `json:"mode"`
	Status       string                         `json:"status"`
	HideSpam     *bool                          `json:"hide_spam"`
	Filters      *backlinks.BacklinksListFilter `json:"filters"`
	EstimateOnly bool                           `json:"estimate_only"`
	MaxCostUSD   *float64                       `json:"max_cost_usd"`
}

type backlinksReferringDomainsRequest struct {
	Target       string                            `json:"target"`
	Scope        string                            `json:"scope"`
	Page         *int                              `json:"page"`
	PageSize     *int                              `json:"page_size"`
	SortField    string                            `json:"sort_field"`
	SortOrder    string                            `json:"sort_order"`
	HideSpam     *bool                             `json:"hide_spam"`
	Filters      *backlinks.ReferringDomainsFilter `json:"filters"`
	EstimateOnly bool                              `json:"estimate_only"`
	MaxCostUSD   *float64                          `json:"max_cost_usd"`
}

type backlinksPagesRequest struct {
	Target       string                    `json:"target"`
	Scope        string                    `json:"scope"`
	Page         *int                      `json:"page"`
	PageSize     *int                      `json:"page_size"`
	SortField    string                    `json:"sort_field"`
	SortOrder    string                    `json:"sort_order"`
	Filters      *backlinks.TopPagesFilter `json:"filters"`
	EstimateOnly bool                      `json:"estimate_only"`
	MaxCostUSD   *float64                  `json:"max_cost_usd"`
}

type backlinksHistoryRequest struct {
	Target       string   `json:"target"`
	Scope        string   `json:"scope"`
	DateFrom     string   `json:"date_from"`
	DateTo       string   `json:"date_to"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type backlinksCaptureSnapshotRequest struct {
	Target       string   `json:"target"`
	Scope        string   `json:"scope"`
	EstimateOnly bool     `json:"estimate_only"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

type backlinksCaptureSnapshotResponse struct {
	Snapshot backlinks.BacklinkSnapshot `json:"snapshot"`
}

type backlinkSnapshotsListResponse struct {
	Snapshots []backlinks.BacklinkSnapshot `json:"snapshots"`
}

type backlinksEstimateResponse struct {
	EstimateOnly bool                        `json:"estimate_only"`
	Estimate     external.CostEstimateReport `json:"estimate"`
}

func applyHTTPBudgetControls(ctx context.Context, estimateOnly bool, maxCostUSD *float64) (context.Context, error) {
	opts := external.CallOptionsFromContext(ctx)
	opts.EstimateOnly = estimateOnly
	if maxCostUSD != nil {
		v := *maxCostUSD
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return ctx, fmt.Errorf("%w: max_cost_usd must be a finite number >= 0", domain.ErrValidation)
		}
		if _, err := external.USDToMicro(v); err != nil {
			return ctx, fmt.Errorf("%w: max_cost_usd exceeds supported precision", domain.ErrValidation)
		}
		opts.MaxCostUSD = &v
	}
	return external.WithCallOptions(ctx, opts), nil
}

func validateOptionalBacklinksPagination(pagePtr, pageSizePtr *int) (int, int, error) {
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

func (s *Server) writeBacklinksErrorOrEstimate(w http.ResponseWriter, r *http.Request, err error) {
	var estErr *external.EstimateOnlyError
	if errors.As(err, &estErr) {
		writeJSON(w, http.StatusOK, backlinksEstimateResponse{
			EstimateOnly: true,
			Estimate:     estErr.Estimate,
		})
		return
	}
	s.writeExternalDomainError(w, r, err)
}

func (s *Server) handleBacklinksSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req backlinksSummaryRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.backlinks.GetSummary(ctx, backlinks.SummaryInput{
		ProjectID:    projectID,
		Target:       req.Target,
		Scope:        req.Scope,
		SaveSnapshot: req.SaveSnapshot,
	})
	if err != nil {
		s.writeBacklinksErrorOrEstimate(w, r, err)
		return
	}

	resp := backlinksSummaryResponse{
		Overview: res,
		CacheHit: res.CacheHit,
	}
	if req.SaveSnapshot && res.SnapshotID != nil {
		id := res.SnapshotID.String()
		resp.SnapshotID = &id
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBacklinksList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req backlinksListRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	page, pageSize, err := validateOptionalBacklinksPagination(req.Page, req.PageSize)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	var filters backlinks.BacklinksListFilter
	if req.Filters != nil {
		filters = *req.Filters
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.backlinks.ListBacklinks(ctx, backlinks.ListBacklinksInput{
		ProjectID: projectID,
		Target:    req.Target,
		Scope:     req.Scope,
		Page:      page,
		PageSize:  pageSize,
		SortField: req.SortField,
		SortOrder: req.SortOrder,
		Mode:      req.Mode,
		Status:    req.Status,
		HideSpam:  req.HideSpam,
		Filters:   filters,
	})
	if err != nil {
		s.writeBacklinksErrorOrEstimate(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBacklinksReferringDomains(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req backlinksReferringDomainsRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	page, pageSize, err := validateOptionalBacklinksPagination(req.Page, req.PageSize)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	var filters backlinks.ReferringDomainsFilter
	if req.Filters != nil {
		filters = *req.Filters
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.backlinks.ListReferringDomains(ctx, backlinks.ListReferringDomainsInput{
		ProjectID: projectID,
		Target:    req.Target,
		Scope:     req.Scope,
		Page:      page,
		PageSize:  pageSize,
		SortField: req.SortField,
		SortOrder: req.SortOrder,
		HideSpam:  req.HideSpam,
		Filters:   filters,
	})
	if err != nil {
		s.writeBacklinksErrorOrEstimate(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBacklinksPages(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req backlinksPagesRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	page, pageSize, err := validateOptionalBacklinksPagination(req.Page, req.PageSize)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	var filters backlinks.TopPagesFilter
	if req.Filters != nil {
		filters = *req.Filters
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.backlinks.ListTopPages(ctx, backlinks.ListTopPagesInput{
		ProjectID: projectID,
		Target:    req.Target,
		Scope:     req.Scope,
		Page:      page,
		PageSize:  pageSize,
		SortField: req.SortField,
		SortOrder: req.SortOrder,
		Filters:   filters,
	})
	if err != nil {
		s.writeBacklinksErrorOrEstimate(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBacklinksHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req backlinksHistoryRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	s.extendExternalWriteDeadline(w, r)

	res, err := s.backlinks.GetHistory(ctx, backlinks.HistoryInput{
		ProjectID: projectID,
		Target:    req.Target,
		Scope:     req.Scope,
		DateFrom:  req.DateFrom,
		DateTo:    req.DateTo,
	})
	if err != nil {
		s.writeBacklinksErrorOrEstimate(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListBacklinkSnapshots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	limit, hasLimit, ok := parseOptionalIntQuery(w, r, "limit")
	if !ok {
		return
	}
	if !hasLimit {
		limit = backlinks.DefaultSnapshotsLimit
	} else if limit < 1 || limit > backlinks.MaxSnapshotsLimit {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %d: must be between 1 and %d", limit, backlinks.MaxSnapshotsLimit))
		return
	}

	domainFilter := r.URL.Query().Get("domain")
	snaps, err := s.backlinks.ListSnapshots(r.Context(), projectID, domainFilter, limit)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}
	if snaps == nil {
		snaps = []backlinks.BacklinkSnapshot{}
	}

	writeJSON(w, http.StatusOK, backlinkSnapshotsListResponse{
		Snapshots: snaps,
	})
}

func (s *Server) handleCaptureBacklinkSnapshot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}

	var req backlinksCaptureSnapshotRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}

	ctx, err := applyHTTPBudgetControls(r.Context(), req.EstimateOnly, req.MaxCostUSD)
	if err != nil {
		s.writeExternalDomainError(w, r, err)
		return
	}

	s.extendExternalWriteDeadline(w, r)

	snap, err := s.backlinks.CaptureSnapshot(ctx, backlinks.CaptureSnapshotInput{
		ProjectID: projectID,
		Target:    req.Target,
		Scope:     req.Scope,
	})
	if err != nil {
		s.writeBacklinksErrorOrEstimate(w, r, err)
		return
	}

	writeJSON(w, http.StatusCreated, backlinksCaptureSnapshotResponse{
		Snapshot: snap,
	})
}
