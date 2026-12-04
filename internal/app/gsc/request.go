package gsc

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

// Search types (Spec 4.2). Only discover and googleNews suppress the query and
// brandedClassification dimensions and report no position; news is the Google
// Search News tab and supports both.
const (
	TypeWeb        = "web"
	TypeImage      = "image"
	TypeVideo      = "video"
	TypeNews       = "news"
	TypeDiscover   = "discover"
	TypeGoogleNews = "googleNews"
)

// Dimensions.
const (
	DimensionQuery                 = "query"
	DimensionPage                  = "page"
	DimensionCountry               = "country"
	DimensionDevice                = "device"
	DimensionDate                  = "date"
	DimensionSearchAppearance      = "searchAppearance"
	DimensionBrandedClassification = "brandedClassification"
)

// Filter operators.
const (
	OperatorEquals      = "equals"
	OperatorNotEquals   = "notEquals"
	OperatorContains    = "contains"
	OperatorNotContains = "notContains"
)

// brandedClassification filter values.
const (
	BrandBranded    = "BRANDED"
	BrandNonBranded = "NON_BRANDED"
)

// Data states.
const (
	DataStateAll   = "all"
	DataStateFinal = "final"
)

var (
	validTypes = []string{TypeWeb, TypeImage, TypeVideo, TypeNews, TypeDiscover, TypeGoogleNews}
	validDims  = []string{DimensionQuery, DimensionPage, DimensionCountry, DimensionDevice, DimensionDate, DimensionSearchAppearance, DimensionBrandedClassification}
	// Google filters every dimension except date.
	validFilterDims = []string{DimensionQuery, DimensionPage, DimensionCountry, DimensionDevice, DimensionSearchAppearance, DimensionBrandedClassification}
	validOperators  = []string{OperatorEquals, OperatorNotEquals, OperatorContains, OperatorNotContains}
)

// suppressesQuery reports whether a search type forbids the query and
// brandedClassification dimensions and filters and reports no position.
func suppressesQuery(searchType string) bool {
	return searchType == TypeDiscover || searchType == TypeGoogleNews
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{domain.ErrValidation}, args...)...)
}

// ValidatePerformanceRequest validates req and returns its normalized copy
// (Spec 4.2). Defaults: type web, dimensions [query] ([page] for discover and
// googleNews), row limit DefaultRowLimit when zero, data state all, and
// DefaultDatePreset when neither a preset nor dates are given; explicit dates
// clear the preset. maxRowLimit is MaxRowLimit for the transports and
// HardRowLimit internally. Violations return domain.ErrValidation; the
// 16-month floor is checked later by ResolveDateRange, which needs a clock.
func ValidatePerformanceRequest(req PerformanceRequest, maxRowLimit int) (PerformanceRequest, error) {
	out := req
	out.Dimensions = nil
	out.Filters = nil

	out.Type = strings.TrimSpace(req.Type)
	if out.Type == "" {
		out.Type = TypeWeb
	}
	if !slices.Contains(validTypes, out.Type) {
		return PerformanceRequest{}, invalid("type must be one of %s", strings.Join(validTypes, ", "))
	}
	suppressed := suppressesQuery(out.Type)

	// Dates.
	out.DateRange = strings.TrimSpace(req.DateRange)
	out.StartDate = strings.TrimSpace(req.StartDate)
	out.EndDate = strings.TrimSpace(req.EndDate)
	if out.StartDate != "" || out.EndDate != "" {
		if _, _, err := checkExplicitDates(out.StartDate, out.EndDate); err != nil {
			return PerformanceRequest{}, err
		}
		out.DateRange = ""
	} else {
		if out.DateRange == "" {
			out.DateRange = DefaultDatePreset
		}
		if !validPreset(out.DateRange) {
			return PerformanceRequest{}, invalid("unknown date_range %q", out.DateRange)
		}
	}

	// Dimensions.
	for _, raw := range req.Dimensions {
		dim := strings.TrimSpace(raw)
		if !slices.Contains(validDims, dim) {
			return PerformanceRequest{}, invalid("dimension %q is not one of %s", dim, strings.Join(validDims, ", "))
		}
		if slices.Contains(out.Dimensions, dim) {
			return PerformanceRequest{}, invalid("dimension %q is repeated", dim)
		}
		out.Dimensions = append(out.Dimensions, dim)
	}
	if len(out.Dimensions) == 0 {
		if suppressed {
			out.Dimensions = []string{DimensionPage}
		} else {
			out.Dimensions = []string{DimensionQuery}
		}
	}
	if slices.Contains(out.Dimensions, DimensionSearchAppearance) && len(out.Dimensions) > 1 {
		return PerformanceRequest{}, invalid("searchAppearance cannot be combined with other dimensions")
	}
	if suppressed && (slices.Contains(out.Dimensions, DimensionQuery) || slices.Contains(out.Dimensions, DimensionBrandedClassification)) {
		return PerformanceRequest{}, invalid("type %s does not support the query or brandedClassification dimensions", out.Type)
	}

	// Filters.
	hasQueryFilter, hasBrandFilter := false, false
	for _, f := range req.Filters {
		nf := Filter{
			Dimension:  strings.TrimSpace(f.Dimension),
			Operator:   strings.TrimSpace(f.Operator),
			Expression: domain.SanitizeNUL(f.Expression),
		}
		if !slices.Contains(validFilterDims, nf.Dimension) {
			return PerformanceRequest{}, invalid("filter dimension %q is not one of %s", nf.Dimension, strings.Join(validFilterDims, ", "))
		}
		if !slices.Contains(validOperators, nf.Operator) {
			return PerformanceRequest{}, invalid("filter operator %q is not one of %s", nf.Operator, strings.Join(validOperators, ", "))
		}
		if strings.TrimSpace(nf.Expression) == "" {
			return PerformanceRequest{}, invalid("filter expression for %s must not be blank", nf.Dimension)
		}
		switch nf.Dimension {
		case DimensionQuery:
			hasQueryFilter = true
		case DimensionBrandedClassification:
			hasBrandFilter = true
			if nf.Operator != OperatorEquals || (nf.Expression != BrandBranded && nf.Expression != BrandNonBranded) {
				return PerformanceRequest{}, invalid("brandedClassification filters must use equals with BRANDED or NON_BRANDED")
			}
		case DimensionDevice:
			if out.Type == TypeDiscover {
				return PerformanceRequest{}, invalid("type discover does not support device filters")
			}
		}
		out.Filters = append(out.Filters, nf)
	}
	if hasBrandFilter && hasQueryFilter {
		return PerformanceRequest{}, invalid("a brandedClassification filter cannot be combined with a query filter")
	}
	if suppressed && (hasQueryFilter || hasBrandFilter) {
		return PerformanceRequest{}, invalid("type %s does not support query or brandedClassification filters", out.Type)
	}

	// Paging.
	switch {
	case req.RowLimit == 0:
		out.RowLimit = DefaultRowLimit
	case req.RowLimit < 1 || req.RowLimit > maxRowLimit:
		return PerformanceRequest{}, invalid("row_limit must be between 1 and %d", maxRowLimit)
	}
	if req.StartRow < 0 {
		return PerformanceRequest{}, invalid("start_row must not be negative")
	}

	// Metric filters.
	if p := req.MinPosition; p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0) || *p < 1) {
		return PerformanceRequest{}, invalid("min_position must be at least 1")
	}
	if p := req.MaxPosition; p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0) || *p < 1) {
		return PerformanceRequest{}, invalid("max_position must be at least 1")
	}
	if req.MinPosition != nil && req.MaxPosition != nil && *req.MinPosition > *req.MaxPosition {
		return PerformanceRequest{}, invalid("min_position must not exceed max_position")
	}
	if req.MinImpressions != nil && *req.MinImpressions < 0 {
		return PerformanceRequest{}, invalid("min_impressions must not be negative")
	}
	out.MinPosition = cloneFloat(req.MinPosition)
	out.MaxPosition = cloneFloat(req.MaxPosition)
	out.MinImpressions = cloneInt(req.MinImpressions)

	out.DataState = strings.TrimSpace(req.DataState)
	if out.DataState == "" {
		out.DataState = DataStateAll
	}
	if out.DataState != DataStateAll && out.DataState != DataStateFinal {
		return PerformanceRequest{}, invalid("data_state must be all or final")
	}
	return out, nil
}

// hasMetricFilters reports whether any post-query metric filter is set.
func (r PerformanceRequest) hasMetricFilters() bool {
	return r.MinPosition != nil || r.MaxPosition != nil || r.MinImpressions != nil
}

// matchesMetrics applies the metric filters to one row. A nil position never
// satisfies a position bound.
func (r PerformanceRequest) matchesMetrics(row Row) bool {
	if r.MinPosition != nil || r.MaxPosition != nil {
		if row.Position == nil {
			return false
		}
		if r.MinPosition != nil && *row.Position < *r.MinPosition {
			return false
		}
		if r.MaxPosition != nil && *row.Position > *r.MaxPosition {
			return false
		}
	}
	return r.MinImpressions == nil || row.Impressions >= *r.MinImpressions
}

func cloneFloat(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
