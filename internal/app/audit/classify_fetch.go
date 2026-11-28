package audit

import (
	"regexp"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

var (
	// challenge2xxRE matches WAF / bot-challenge interstitials served with HTTP 2xx (Spec §4.4.5).
	challenge2xxRE = regexp.MustCompile(
		`(?i)<title>\s*(?:just a moment\.\.\.|attention required! \| cloudflare|one moment, please\.\.\.|checking your browser)\s*</title>|/\.well-known/sgcaptcha/`,
	)

	// challenge503Markers lists lowercase body markers identifying HTTP 503 bot challenges (Spec §4.4.5).
	challenge503Markers = []string{
		"just a moment...",
		"challenge-platform",
		"cf-browser-verification",
		"attention required! | cloudflare",
		"verifying you are human",
	}
)

// ClassifyFetch classifies an HTTP crawl response strictly following the 8-priority
// WAF/challenge/rate-limit rules in Spec §4.4.5.
func ClassifyFetch(statusCode int, cfMitigated bool, bodySnippet string) domain.FetchClass {
	if statusCode == 0 {
		return domain.FetchClassError
	}
	// Priority 2 precedes cfMitigated because Cloudflare rate-limiting rules also set Cf-Mitigated.
	if statusCode == 429 {
		return domain.FetchClassRateLimited
	}
	if cfMitigated {
		return domain.FetchClassBlocked
	}
	if statusCode == 401 || statusCode == 403 {
		return domain.FetchClassBlocked
	}
	if statusCode == 202 {
		return domain.FetchClassBlocked
	}
	if statusCode >= 200 && statusCode < 300 && challenge2xxRE.MatchString(bodySnippet) {
		return domain.FetchClassBlocked
	}
	if statusCode == 503 {
		lower := strings.ToLower(bodySnippet)
		for _, marker := range challenge503Markers {
			if strings.Contains(lower, marker) {
				return domain.FetchClassBlocked
			}
		}
	}
	return domain.FetchClassOK
}
