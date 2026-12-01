package backlinks

import (
	"fmt"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// DefaultSpamThreshold is the server-side anti-spam score cutoff pushed to DataForSEO.
	DefaultSpamThreshold = 40
	// MaxFilterConditions is the hard DataForSEO Backlinks v3 leaf condition ceiling.
	MaxFilterConditions = 8
)

var likeEscaper = strings.NewReplacer(
	`\`, `\\`,
	`%`, `\%`,
	`_`, `\_`,
)

// BacklinksListFilter captures user-supplied filters for DataForSEO backlinks/live.
type BacklinksListFilter struct {
	Include          string `json:"include,omitempty"`
	Exclude          string `json:"exclude,omitempty"`
	MinDomainRank    *int   `json:"min_domain_rank,omitempty"`
	MaxDomainRank    *int   `json:"max_domain_rank,omitempty"`
	MinLinkAuthority *int   `json:"min_link_authority,omitempty"`
	MaxLinkAuthority *int   `json:"max_link_authority,omitempty"`
	MinSpamScore     *int   `json:"min_spam_score,omitempty"`
	MaxSpamScore     *int   `json:"max_spam_score,omitempty"`
	LinkType         string `json:"link_type,omitempty"`
	HideLost         bool   `json:"hide_lost,omitempty"`
	HideBroken       bool   `json:"hide_broken,omitempty"`
	DomainFrom       string `json:"domain_from,omitempty"`
}

// ReferringDomainsFilter captures user-supplied filters for DataForSEO referring_domains/live.
type ReferringDomainsFilter struct {
	Include      string `json:"include,omitempty"`
	Exclude      string `json:"exclude,omitempty"`
	MinBacklinks *int64 `json:"min_backlinks,omitempty"`
	MaxBacklinks *int64 `json:"max_backlinks,omitempty"`
	MinRank      *int   `json:"min_rank,omitempty"`
	MaxRank      *int   `json:"max_rank,omitempty"`
	MinSpamScore *int   `json:"min_spam_score,omitempty"`
	MaxSpamScore *int   `json:"max_spam_score,omitempty"`
}

// TopPagesFilter captures user-supplied filters for DataForSEO domain_pages_summary/live.
type TopPagesFilter struct {
	Include             string `json:"include,omitempty"`
	Exclude             string `json:"exclude,omitempty"`
	MinBacklinks        *int64 `json:"min_backlinks,omitempty"`
	MaxBacklinks        *int64 `json:"max_backlinks,omitempty"`
	MinReferringDomains *int64 `json:"min_referring_domains,omitempty"`
	MaxReferringDomains *int64 `json:"max_referring_domains,omitempty"`
	MinRank             *int   `json:"min_rank,omitempty"`
	MaxRank             *int   `json:"max_rank,omitempty"`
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

// BuildSubfolderFilter emits a 4-clause OR-group of SQL LIKE conditions matching
// exact path and child paths across both bare host and www.host over http/https,
// escaping SQL LIKE metacharacters (%, _, \) and excluding sibling prefixes.
func BuildSubfolderFilter(field, host, path string) []any {
	cleanHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(host))), ".")
	cleanHost = strings.TrimPrefix(cleanHost, "www.")
	cleanPath := strings.TrimRight(strings.TrimSpace(domain.SanitizeNUL(path)), "/")
	if field == "" || cleanHost == "" || cleanPath == "" {
		return nil
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}

	escapedPath := escapeLike(cleanPath)
	hosts := []string{
		escapeLike(cleanHost),
		escapeLike("www." + cleanHost),
	}

	clauses := make([]any, 0, 4)
	for _, h := range hosts {
		prefix := "%://" + h + escapedPath
		clauses = append(clauses,
			[]any{field, "like", prefix},
			[]any{field, "like", prefix + "/%"},
		)
	}

	out := make([]any, 0, len(clauses)*2-1)
	for i, c := range clauses {
		if i > 0 {
			out = append(out, "or")
		}
		out = append(out, c)
	}
	return out
}

// BuildBacklinksFilter builds the DataForSEO backlinks/live filter AST combining
// subfolder prefix pushdown (4 conditions), anti-spam pushdown (2 conditions), and
// user filters, failing closed with domain.ErrValidation if the total exceeds 8.
func BuildBacklinksFilter(target NormalizedTarget, hideSpam bool, f BacklinksListFilter) (any, int, error) {
	var clauses []any

	if target.Scope == ScopeSubfolder {
		sf := BuildSubfolderFilter("url_to", target.Host, target.Path)
		if len(sf) == 0 {
			return nil, 0, fmt.Errorf("%w: subfolder target requires non-empty host and path", domain.ErrValidation)
		}
		clauses = append(clauses, sf)
	}

	if hideSpam {
		clauses = append(clauses, []any{
			[]any{"backlink_spam_score", "<", DefaultSpamThreshold},
			"or",
			[]any{"backlink_spam_score", "=", nil},
		})
	}

	clauses = appendIncludeExclude(clauses, "url_from", f.Include, f.Exclude)

	var err error
	clauses, err = appendIntRange(clauses, "domain_from_rank", "domain_rank", f.MinDomainRank, f.MaxDomainRank, 0, 100)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntRange(clauses, "rank", "link_authority", f.MinLinkAuthority, f.MaxLinkAuthority, 0, 100)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntRange(clauses, "backlink_spam_score", "spam_score", f.MinSpamScore, f.MaxSpamScore, 0, 100)
	if err != nil {
		return nil, 0, err
	}

	if trimmedLinkType := strings.TrimSpace(f.LinkType); trimmedLinkType != "" {
		switch strings.ToLower(trimmedLinkType) {
		case "dofollow":
			clauses = append(clauses, []any{"dofollow", "=", true})
		case "nofollow":
			clauses = append(clauses, []any{"dofollow", "=", false})
		default:
			return nil, 0, fmt.Errorf("%w: unsupported link_type %q (allowed: dofollow, nofollow)", domain.ErrValidation, trimmedLinkType)
		}
	}

	if f.HideLost {
		clauses = append(clauses, []any{"is_lost", "=", false})
	}
	if f.HideBroken {
		clauses = append(clauses, []any{"is_broken", "=", false})
	}

	if f.DomainFrom != "" {
		if hasControlChar(f.DomainFrom) {
			return nil, 0, fmt.Errorf("%w: domain_from contains invalid control characters", domain.ErrValidation)
		}
		if trimmedFrom := strings.TrimSpace(f.DomainFrom); trimmedFrom != "" {
			normFrom, err := NormalizeTarget(trimmedFrom, string(ScopeDomain))
			if err != nil {
				return nil, 0, fmt.Errorf("%w: invalid domain_from %q", domain.ErrValidation, trimmedFrom)
			}
			clauses = append(clauses, []any{"domain_from", "=", normFrom.Host})
		}
	}

	return finalizeFilter(clauses)
}

// BuildReferringDomainsFilter builds the DataForSEO referring_domains/live filter AST
// combining plural anti-spam pushdown (1 condition) and user filters, failing closed
// with domain.ErrValidation if total leaf conditions exceed 8.
func BuildReferringDomainsFilter(hideSpam bool, f ReferringDomainsFilter) (any, int, error) {
	var clauses []any

	if hideSpam {
		clauses = append(clauses, []any{"backlinks_spam_score", "<=", DefaultSpamThreshold})
	}

	clauses = appendIncludeExclude(clauses, "domain", f.Include, f.Exclude)

	var err error
	clauses, err = appendInt64Range(clauses, "backlinks", "backlinks", f.MinBacklinks, f.MaxBacklinks, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntRange(clauses, "rank", "rank", f.MinRank, f.MaxRank, 0, 100)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntRange(clauses, "backlinks_spam_score", "spam_score", f.MinSpamScore, f.MaxSpamScore, 0, 100)
	if err != nil {
		return nil, 0, err
	}

	return finalizeFilter(clauses)
}

// BuildTopPagesFilter builds the DataForSEO domain_pages_summary/live filter AST
// combining subfolder prefix pushdown (4 conditions on "url") and user filters,
// failing closed with domain.ErrValidation if total leaf conditions exceed 8.
func BuildTopPagesFilter(target NormalizedTarget, f TopPagesFilter) (any, int, error) {
	var clauses []any

	if target.Scope == ScopeSubfolder {
		sf := BuildSubfolderFilter("url", target.Host, target.Path)
		if len(sf) == 0 {
			return nil, 0, fmt.Errorf("%w: subfolder target requires non-empty host and path", domain.ErrValidation)
		}
		clauses = append(clauses, sf)
	}

	clauses = appendIncludeExclude(clauses, "url", f.Include, f.Exclude)

	var err error
	clauses, err = appendInt64Range(clauses, "backlinks", "backlinks", f.MinBacklinks, f.MaxBacklinks, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendInt64Range(clauses, "referring_domains", "referring_domains", f.MinReferringDomains, f.MaxReferringDomains, 0)
	if err != nil {
		return nil, 0, err
	}
	clauses, err = appendIntRange(clauses, "rank", "rank", f.MinRank, f.MaxRank, 0, 100)
	if err != nil {
		return nil, 0, err
	}

	return finalizeFilter(clauses)
}

func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}

func splitFilterTerms(raw string) []string {
	sanitized := domain.SanitizeNUL(raw)
	if strings.TrimSpace(sanitized) == "" {
		return nil
	}
	parts := strings.Split(sanitized, ",")
	terms := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		terms = append(terms, trimmed)
	}
	return terms
}

func appendIncludeExclude(clauses []any, field, include, exclude string) []any {
	if incTerms := splitFilterTerms(include); len(incTerms) > 0 {
		incClauses := make([]any, 0, len(incTerms))
		for _, term := range incTerms {
			incClauses = append(incClauses, []any{field, "ilike", "%" + escapeLike(term) + "%"})
		}
		clauses = append(clauses, joinClauses("or", incClauses))
	}
	for _, term := range splitFilterTerms(exclude) {
		clauses = append(clauses, []any{field, "not_ilike", "%" + escapeLike(term) + "%"})
	}
	return clauses
}

func appendIntRange(clauses []any, field, label string, minVal, maxVal *int, minBound, maxBound int) ([]any, error) {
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

func appendInt64Range(clauses []any, field, label string, minVal, maxVal *int64, minBound int64) ([]any, error) {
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

func joinClauses(op string, clauses []any) any {
	switch len(clauses) {
	case 0:
		return nil
	case 1:
		return clauses[0]
	default:
		out := make([]any, 0, len(clauses)*2-1)
		for i, c := range clauses {
			if i > 0 {
				out = append(out, op)
			}
			out = append(out, c)
		}
		return out
	}
}

func finalizeFilter(clauses []any) (any, int, error) {
	expr := joinClauses("and", clauses)
	count := CountFilterConditions(expr)
	if count > MaxFilterConditions {
		return nil, count, fmt.Errorf("%w: filter has %d conditions, exceeding maximum of %d", domain.ErrValidation, count, MaxFilterConditions)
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
