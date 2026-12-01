package keywords

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	wildcardEmptyAnchorMsg        = "Add at least one word besides *, like best * for dogs."
	wildcardUnsupportedCountryMsg = "Wildcard search isn't available for this country."
)

var (
	whitespaceRunRe = regexp.MustCompile(`\s+`)
	starRunRe       = regexp.MustCompile(`\*+`)
	likeTermEscaper = strings.NewReplacer(
		`\`, `\\`,
		`%`, `\%`,
		`_`, `\_`,
	)
)

// HasKeywordWildcard reports whether seed contains a wildcard token (*).
func HasKeywordWildcard(seed string) bool {
	return strings.Contains(seed, "*")
}

// WildcardAnchor splits seed on "*", trims and collapses whitespace on each part,
// and returns the longest normalized segment (first tie wins).
func WildcardAnchor(seed string) string {
	parts := strings.Split(seed, "*")
	best := ""
	bestRunes := 0
	for _, part := range parts {
		collapsed := strings.ToLower(strings.Join(strings.Fields(part), " "))
		n := utf8.RuneCountInString(collapsed)
		if n > bestRunes {
			best = collapsed
			bestRunes = n
		}
	}
	return best
}

// ValidateWildcard verifies wildcard syntax and Labs-country availability before any paid call.
// Non-wildcard seeds pass through untouched.
func ValidateWildcard(seed string, locationCode int) error {
	if !HasKeywordWildcard(seed) {
		return nil
	}
	if WildcardAnchor(seed) == "" {
		return fmt.Errorf("%w: %s", domain.ErrValidation, wildcardEmptyAnchorMsg)
	}
	if !isLabsLocation(locationCode) {
		return fmt.Errorf("%w: %s", domain.ErrValidation, wildcardUnsupportedCountryMsg)
	}
	return nil
}

// EscapeLikeTerm escapes SQL LIKE metacharacters (\, %, _) in a literal segment.
func EscapeLikeTerm(s string) string {
	return likeTermEscaper.Replace(s)
}

// BuildWildcardFilters computes the wildcard anchor and the exact 4-clause word-bounded
// DataForSEO Labs OR filter for seed (Spec §4.2.C.4).
func BuildWildcardFilters(seed string) (anchor string, filters []any, err error) {
	normalized := NormalizeKeyword(seed)
	if !HasKeywordWildcard(normalized) {
		return "", nil, fmt.Errorf("%w: wildcard query must contain *", domain.ErrValidation)
	}

	anchor = WildcardAnchor(normalized)
	if anchor == "" {
		return "", nil, fmt.Errorf("%w: %s", domain.ErrValidation, wildcardEmptyAnchorMsg)
	}

	collapsed := whitespaceRunRe.ReplaceAllString(normalized, " ")
	collapsed = starRunRe.ReplaceAllString(collapsed, "*")

	segments := strings.Split(collapsed, "*")
	for i, seg := range segments {
		segments[i] = EscapeLikeTerm(seg)
	}
	pattern := strings.Join(segments, "%")

	filters = []any{
		[]string{"keyword", "like", pattern},
		"or",
		[]string{"keyword", "like", pattern + " %"},
		"or",
		[]string{"keyword", "like", "% " + pattern},
		"or",
		[]string{"keyword", "like", "% " + pattern + " %"},
	}
	return anchor, filters, nil
}
