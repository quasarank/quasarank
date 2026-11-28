package audit

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// MaxExcludePaths is the maximum number of excludePaths patterns allowed per audit.
	MaxExcludePaths = 20
	// MaxExcludePathLength is the maximum character length of a single excludePaths pattern.
	MaxExcludePathLength = 200
)

// SplitExcludePathsInput splits multi-line user input into trimmed non-empty exclude patterns.
func SplitExcludePathsInput(raw string) []string {
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ValidateExcludePaths trims and validates excludePaths patterns against Spec §4.3.2
// bounds (<= 20 entries, each 1..200 characters matching ^[/*]\S*$).
func ValidateExcludePaths(patterns []string) ([]string, error) {
	if len(patterns) > MaxExcludePaths {
		return nil, fmt.Errorf("%w: you can exclude up to %d paths", domain.ErrValidation, MaxExcludePaths)
	}

	out := make([]string, 0, len(patterns))
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, fmt.Errorf("%w: excluded path cannot be empty", domain.ErrValidation)
		}
		if utf8.RuneCountInString(p) > MaxExcludePathLength {
			return nil, fmt.Errorf("%w: each excluded path can be at most %d characters", domain.ErrValidation, MaxExcludePathLength)
		}
		if !isValidExcludePattern(p) {
			return nil, fmt.Errorf("%w: %q is not a valid path to exclude; start with / or * and leave out spaces", domain.ErrValidation, p)
		}
		out = append(out, p)
	}
	return out, nil
}

// FindExcludingPath returns the first pattern that excludes rawURL, matching in
// linear time against parsed.Path + "?" + parsed.RawQuery (omitting "?" when
// the query string is empty).
func FindExcludingPath(patterns []string, rawURL string) (string, bool) {
	if len(patterns) == 0 {
		return "", false
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", false
	}

	target := parsed.Path
	if target == "" {
		target = "/"
	}
	if parsed.RawQuery != "" {
		target += "?" + parsed.RawQuery
	}

	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		if matchesExcludePattern(pattern, target) {
			return pattern, true
		}
	}
	return "", false
}

func isValidExcludePattern(pattern string) bool {
	if pattern == "" {
		return false
	}
	if pattern[0] != '/' && pattern[0] != '*' {
		return false
	}
	for _, r := range pattern {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// matchesExcludePattern matches pattern against target in O(|pattern| + |target|)
// time without regex backtracking: * matches any substring, trailing $ pins the
// end of target, and unanchored patterns match a prefix.
func matchesExcludePattern(pattern, target string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	body := pattern
	if anchored {
		body = pattern[:len(pattern)-1]
	}

	parts := strings.Split(body, "*")
	if !strings.HasPrefix(target, parts[0]) {
		return false
	}

	position := len(parts[0])
	for i := 1; i < len(parts); i++ {
		seg := parts[i]
		if anchored && i == len(parts)-1 {
			return len(target)-len(seg) >= position && strings.HasSuffix(target, seg)
		}
		idx := strings.Index(target[position:], seg)
		if idx < 0 {
			return false
		}
		position += idx + len(seg)
	}

	return !anchored || position == len(target)
}
