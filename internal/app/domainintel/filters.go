package domainintel

import (
	"fmt"
	"math"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

// MaxDataForSEOFilterConditions is the hard DataForSEO Labs v3 leaf condition ceiling.
const MaxDataForSEOFilterConditions = 8

const (
	fieldSerpDomain       = "ranked_serp_element.serp_item.domain"
	fieldSerpRelativeURL  = "ranked_serp_element.serp_item.relative_url"
	fieldSerpURL          = "ranked_serp_element.serp_item.url"
	fieldSerpETV          = "ranked_serp_element.serp_item.etv"
	fieldSerpRankAbsolute = "ranked_serp_element.serp_item.rank_absolute"
	fieldKeyword          = "keyword_data.keyword"
	fieldSearchVolume     = "keyword_data.keyword_info.search_volume"
	fieldCPC              = "keyword_data.keyword_info.cpc"
	fieldKD               = "keyword_data.keyword_properties.keyword_difficulty"

	fieldPageAddress      = "page_address"
	fieldPageOrganicETV   = "metrics.organic.etv"
	fieldPageOrganicCount = "metrics.organic.count"
)

var likeEscaper = strings.NewReplacer(
	`\`, `\\`,
	`%`, `\%`,
	`_`, `\_`,
)

// RankedKeywordsFilter captures user-supplied filters for DataForSEO Labs ranked_keywords/live.
type RankedKeywordsFilter struct {
	Include           string   `json:"include,omitempty"`
	Exclude           string   `json:"exclude,omitempty"`
	MinVol            *int     `json:"min_vol,omitempty"`
	MaxVol            *int     `json:"max_vol,omitempty"`
	MinTraffic        *float64 `json:"min_traffic,omitempty"`
	MaxTraffic        *float64 `json:"max_traffic,omitempty"`
	MinCPC            *float64 `json:"min_cpc,omitempty"`
	MaxCPC            *float64 `json:"max_cpc,omitempty"`
	MinKD             *int     `json:"min_kd,omitempty"`
	MaxKD             *int     `json:"max_kd,omitempty"`
	MinRank           *int     `json:"min_rank,omitempty"`
	MaxRank           *int     `json:"max_rank,omitempty"`
	ExcludeBrandTerms []string `json:"exclude_brand_terms,omitempty"`
}

// RelevantPagesFilter captures user-supplied filters for DataForSEO Labs relevant_pages/live.
type RelevantPagesFilter struct {
	Include    string   `json:"include,omitempty"`
	Exclude    string   `json:"exclude,omitempty"`
	MinTraffic *float64 `json:"min_traffic,omitempty"`
	MaxTraffic *float64 `json:"max_traffic,omitempty"`
	MinVol     *int     `json:"min_vol,omitempty"`
	MaxVol     *int     `json:"max_vol,omitempty"`
}

// CountFilterConditions recursively counts DataForSEO 3-element leaf conditions
// [field, op, value] while skipping logical operator strings ("and", "or").
func CountFilterConditions(expr any) int {
	if expr == nil {
		return 0
	}
	items, ok := expr.([]any)
	if !ok || len(items) == 0 {
		return 0
	}
	if isLeafCondition(items) {
		return 1
	}
	total := 0
	for _, item := range items {
		if s, ok := item.(string); ok {
			lower := strings.ToLower(s)
			if lower == "and" || lower == "or" {
				continue
			}
		}
		total += CountFilterConditions(item)
	}
	return total
}

// BuildRankedKeywordsScopeFilter returns the DataForSEO Labs ranked_keywords/live
// scope pushdown AST for target. Slot counts by scope: subdomains=0, domain=1,
// subfolder=4, exact_url=4.
func BuildRankedKeywordsScopeFilter(target ResearchTarget) []any {
	if target.Scope == ScopeSubdomains {
		return nil
	}
	cleanHost := resolveFilterHost(target)
	if cleanHost == "" {
		return nil
	}

	hostPin := []any{fieldSerpDomain, "in", []string{cleanHost, "www." + cleanHost}}

	switch target.Scope {
	case ScopeDomain:
		return hostPin
	case ScopeSubfolder:
		cleanPath := normalizeScopePath(target.Path)
		if cleanPath == "" {
			return nil
		}
		escapedPath := escapeLike(cleanPath)
		return []any{
			hostPin,
			"and",
			[]any{
				[]any{fieldSerpRelativeURL, "=", cleanPath},
				"or",
				[]any{fieldSerpRelativeURL, "like", escapedPath + "/%"},
				"or",
				[]any{fieldSerpRelativeURL, "like", escapedPath + "?%"},
			},
		}
	case ScopeExactURL:
		cleanPath := normalizeScopePath(target.Path)
		if cleanPath == "" {
			return []any{
				hostPin,
				"and",
				[]any{
					[]any{fieldSerpRelativeURL, "in", []string{"/"}},
					"or",
					[]any{fieldSerpRelativeURL, "=", ""},
					"or",
					[]any{fieldSerpRelativeURL, "like", "/?%"},
				},
			}
		}
		escapedPath := escapeLike(cleanPath)
		return []any{
			hostPin,
			"and",
			[]any{
				[]any{fieldSerpRelativeURL, "in", []string{cleanPath, cleanPath + "/"}},
				"or",
				[]any{fieldSerpRelativeURL, "like", escapedPath + "?%"},
				"or",
				[]any{fieldSerpRelativeURL, "like", escapedPath + "/?%"},
			},
		}
	default:
		return nil
	}
}

// BuildRelevantPagesScopeFilter returns the DataForSEO Labs relevant_pages/live
// scope pushdown AST for target using SQL LIKE clauses only (never regex).
// Slot counts by scope: subdomains=0, domain=2, subfolder=4, exact_url=4.
func BuildRelevantPagesScopeFilter(target ResearchTarget) []any {
	if target.Scope == ScopeSubdomains {
		return nil
	}
	cleanHost := resolveFilterHost(target)
	if cleanHost == "" {
		return nil
	}

	escapedHosts := []string{
		escapeLike(cleanHost),
		escapeLike("www." + cleanHost),
	}

	switch target.Scope {
	case ScopeDomain:
		return []any{
			[]any{fieldPageAddress, "like", "%://" + escapedHosts[0] + "/%"},
			"or",
			[]any{fieldPageAddress, "like", "%://" + escapedHosts[1] + "/%"},
		}
	case ScopeSubfolder:
		cleanPath := normalizeScopePath(target.Path)
		if cleanPath == "" {
			return nil
		}
		escapedPath := escapeLike(cleanPath)
		clauses := make([]any, 0, 4)
		for _, h := range escapedHosts {
			prefix := "%://" + h + escapedPath
			clauses = append(clauses,
				[]any{fieldPageAddress, "like", prefix},
				[]any{fieldPageAddress, "like", prefix + "/%"},
			)
		}
		return joinSlice("or", clauses)
	case ScopeExactURL:
		cleanPath := normalizeScopePath(target.Path)
		escapedPath := escapeLike(cleanPath)
		clauses := make([]any, 0, 4)
		for _, h := range escapedHosts {
			prefix := "%://" + h + escapedPath
			clauses = append(clauses,
				[]any{fieldPageAddress, "like", prefix},
				[]any{fieldPageAddress, "like", prefix + "/"},
			)
		}
		return joinSlice("or", clauses)
	default:
		return nil
	}
}

// BuildRankedKeywordsFilter builds the complete DataForSEO Labs ranked_keywords/live
// filter AST combining scope pushdown, user filters, brand exclusions, and search,
// failing closed with domain.ErrValidation if total leaf conditions exceed 8.
func BuildRankedKeywordsFilter(target ResearchTarget, f RankedKeywordsFilter, search string) (any, int, error) {
	scopeFilter := BuildRankedKeywordsScopeFilter(target)
	if err := validateScopeForFilter(target, scopeFilter); err != nil {
		return nil, 0, err
	}

	var clauses []any
	if len(scopeFilter) > 0 {
		clauses = append(clauses, scopeFilter)
	}

	clauses = appendIncludeExpr(clauses, fieldKeyword, f.Include)
	clauses = appendExcludeExpr(clauses, fieldKeyword, f.Exclude)

	for _, rawBrand := range f.ExcludeBrandTerms {
		term := strings.TrimSpace(domain.SanitizeNUL(rawBrand))
		if term == "" {
			continue
		}
		clauses = append(clauses, []any{fieldKeyword, "not_ilike", "%" + escapeLike(term) + "%"})
	}

	var err error
	clauses, err = appendIntMinRange(clauses, fieldSearchVolume, "vol", f.MinVol, f.MaxVol, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendFloatMinRange(clauses, fieldSerpETV, "traffic", f.MinTraffic, f.MaxTraffic, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendFloatMinRange(clauses, fieldCPC, "cpc", f.MinCPC, f.MaxCPC, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntBoundedRange(clauses, fieldKD, "kd", f.MinKD, f.MaxKD, 0, 100)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntMinRange(clauses, fieldSerpRankAbsolute, "rank", f.MinRank, f.MaxRank, 1)
	if err != nil {
		return nil, 0, err
	}

	if cleanSearch := strings.TrimSpace(domain.SanitizeNUL(search)); cleanSearch != "" {
		pat := "%" + escapeLike(cleanSearch) + "%"
		clauses = append(clauses, []any{
			[]any{fieldKeyword, "ilike", pat},
			"or",
			[]any{fieldSerpURL, "ilike", pat},
		})
	}

	return finalizeFilter(clauses)
}

// BuildRelevantPagesFilter builds the complete DataForSEO Labs relevant_pages/live
// filter AST combining scope pushdown, user filters, and search, failing closed
// with domain.ErrValidation if total leaf conditions exceed 8.
func BuildRelevantPagesFilter(target ResearchTarget, f RelevantPagesFilter, search string) (any, int, error) {
	scopeFilter := BuildRelevantPagesScopeFilter(target)
	if err := validateScopeForFilter(target, scopeFilter); err != nil {
		return nil, 0, err
	}

	var clauses []any
	if len(scopeFilter) > 0 {
		clauses = append(clauses, scopeFilter)
	}

	clauses = appendIncludeExpr(clauses, fieldPageAddress, f.Include)
	clauses = appendExcludeExpr(clauses, fieldPageAddress, f.Exclude)

	var err error
	clauses, err = appendFloatMinRange(clauses, fieldPageOrganicETV, "traffic", f.MinTraffic, f.MaxTraffic, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntMinRange(clauses, fieldPageOrganicCount, "vol", f.MinVol, f.MaxVol, 0)
	if err != nil {
		return nil, 0, err
	}

	if cleanSearch := strings.TrimSpace(domain.SanitizeNUL(search)); cleanSearch != "" {
		clauses = append(clauses, []any{fieldPageAddress, "ilike", "%" + escapeLike(cleanSearch) + "%"})
	}

	return finalizeFilter(clauses)
}

func validateScopeForFilter(target ResearchTarget, scopeFilter []any) error {
	switch target.Scope {
	case ScopeSubdomains:
		return nil
	case ScopeSubfolder:
		if normalizeScopePath(target.Path) == "" {
			return fmt.Errorf("%w: %s", domain.ErrValidation, errSubfolderRequiresPath)
		}
		if len(scopeFilter) == 0 {
			return fmt.Errorf("%w: subfolder target requires non-empty host and path", domain.ErrValidation)
		}
		return nil
	case ScopeDomain, ScopeExactURL:
		if len(scopeFilter) == 0 {
			return fmt.Errorf("%w: %s target requires non-empty host", domain.ErrValidation, target.Scope)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported scope %q", domain.ErrValidation, target.Scope)
	}
}

func resolveFilterHost(target ResearchTarget) string {
	if h := normalizeMatchHost(target.Hostname); h != "" {
		return h
	}
	return normalizeMatchHost(target.URLHostname)
}

func normalizeScopePath(raw string) string {
	clean := strings.TrimRight(strings.TrimSpace(domain.SanitizeNUL(raw)), "/")
	if clean == "" {
		return ""
	}
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}
	return clean
}

func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}

// appendIncludeExpr parses comma-separated OR groups where each group may contain
// plus-separated AND terms (e.g. "crm, sales+automation" -> OR(ilike "%crm%", AND(ilike "%sales%", ilike "%automation%"))).
func appendIncludeExpr(clauses []any, field, raw string) []any {
	sanitized := domain.SanitizeNUL(raw)
	if strings.TrimSpace(sanitized) == "" {
		return clauses
	}

	orGroups := strings.Split(sanitized, ",")
	var groupClauses []any
	for _, grp := range orGroups {
		parts := strings.Split(grp, "+")
		var andClauses []any
		for _, p := range parts {
			term := strings.TrimSpace(p)
			if term == "" {
				continue
			}
			andClauses = append(andClauses, []any{field, "ilike", "%" + escapeLike(term) + "%"})
		}
		if len(andClauses) > 0 {
			groupClauses = append(groupClauses, joinClauses("and", andClauses))
		}
	}
	if len(groupClauses) > 0 {
		clauses = append(clauses, joinClauses("or", groupClauses))
	}
	return clauses
}

// appendExcludeExpr splits comma- and plus-separated terms into individual not_ilike clauses.
func appendExcludeExpr(clauses []any, field, raw string) []any {
	sanitized := domain.SanitizeNUL(raw)
	if strings.TrimSpace(sanitized) == "" {
		return clauses
	}
	parts := strings.FieldsFunc(sanitized, func(r rune) bool {
		return r == ',' || r == '+'
	})
	for _, p := range parts {
		term := strings.TrimSpace(p)
		if term == "" {
			continue
		}
		clauses = append(clauses, []any{field, "not_ilike", "%" + escapeLike(term) + "%"})
	}
	return clauses
}

func appendIntMinRange(clauses []any, field, label string, minVal, maxVal *int, minBound int) ([]any, error) {
	if minVal != nil && *minVal < minBound {
		return nil, fmt.Errorf("%w: min_%s (%d) must be >= %d", domain.ErrValidation, label, *minVal, minBound)
	}
	if maxVal != nil && *maxVal < minBound {
		return nil, fmt.Errorf("%w: max_%s (%d) must be >= %d", domain.ErrValidation, label, *maxVal, minBound)
	}
	if minVal != nil && maxVal != nil && *minVal > *maxVal {
		return nil, fmt.Errorf("%w: min_%s (%d) must not exceed max_%s (%d)", domain.ErrValidation, label, *minVal, label, *maxVal)
	}
	if minVal != nil {
		clauses = append(clauses, []any{field, ">=", *minVal})
	}
	if maxVal != nil {
		clauses = append(clauses, []any{field, "<=", *maxVal})
	}
	return clauses, nil
}

func appendIntBoundedRange(clauses []any, field, label string, minVal, maxVal *int, minBound, maxBound int) ([]any, error) {
	if minVal != nil && (*minVal < minBound || *minVal > maxBound) {
		return nil, fmt.Errorf("%w: min_%s (%d) must be between %d and %d", domain.ErrValidation, label, *minVal, minBound, maxBound)
	}
	if maxVal != nil && (*maxVal < minBound || *maxVal > maxBound) {
		return nil, fmt.Errorf("%w: max_%s (%d) must be between %d and %d", domain.ErrValidation, label, *maxVal, minBound, maxBound)
	}
	if minVal != nil && maxVal != nil && *minVal > *maxVal {
		return nil, fmt.Errorf("%w: min_%s (%d) must not exceed max_%s (%d)", domain.ErrValidation, label, *minVal, label, *maxVal)
	}
	if minVal != nil {
		clauses = append(clauses, []any{field, ">=", *minVal})
	}
	if maxVal != nil {
		clauses = append(clauses, []any{field, "<=", *maxVal})
	}
	return clauses, nil
}

func appendFloatMinRange(clauses []any, field, label string, minVal, maxVal *float64, minBound float64) ([]any, error) {
	if minVal != nil && (math.IsNaN(*minVal) || math.IsInf(*minVal, 0) || *minVal < minBound) {
		return nil, fmt.Errorf("%w: min_%s must be a finite number >= %g", domain.ErrValidation, label, minBound)
	}
	if maxVal != nil && (math.IsNaN(*maxVal) || math.IsInf(*maxVal, 0) || *maxVal < minBound) {
		return nil, fmt.Errorf("%w: max_%s must be a finite number >= %g", domain.ErrValidation, label, minBound)
	}
	if minVal != nil && maxVal != nil && *minVal > *maxVal {
		return nil, fmt.Errorf("%w: min_%s (%g) must not exceed max_%s (%g)", domain.ErrValidation, label, *minVal, label, *maxVal)
	}
	if minVal != nil {
		clauses = append(clauses, []any{field, ">=", *minVal})
	}
	if maxVal != nil {
		clauses = append(clauses, []any{field, "<=", *maxVal})
	}
	return clauses, nil
}

func joinSlice(op string, clauses []any) []any {
	if len(clauses) == 0 {
		return nil
	}
	out := make([]any, 0, len(clauses)*2-1)
	for i, c := range clauses {
		if i > 0 {
			out = append(out, op)
		}
		out = append(out, c)
	}
	return out
}

func joinClauses(op string, clauses []any) any {
	switch len(clauses) {
	case 0:
		return nil
	case 1:
		return clauses[0]
	default:
		return joinSlice(op, clauses)
	}
}

func finalizeFilter(clauses []any) (any, int, error) {
	expr := joinClauses("and", clauses)
	count := CountFilterConditions(expr)
	if count > MaxDataForSEOFilterConditions {
		return nil, count, fmt.Errorf("%w: filter has %d conditions, exceeding maximum of %d", domain.ErrValidation, count, MaxDataForSEOFilterConditions)
	}
	return expr, count, nil
}

func isLeafCondition(items []any) bool {
	if len(items) != 3 {
		return false
	}
	field, ok0 := items[0].(string)
	op, ok1 := items[1].(string)
	if !ok0 || !ok1 || field == "" || op == "" {
		return false
	}
	lowerOp := strings.ToLower(op)
	return lowerOp != "and" && lowerOp != "or"
}
