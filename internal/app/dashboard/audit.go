package dashboard

import (
	"net/url"
	"strings"
)

// MaxTopIssues caps AuditSummary.TopIssues (spec 3.2).
const MaxTopIssues = 3

// auditSeverityNames maps the SQL severity rank (0 critical, 1 warning,
// 2 info) used to order top issues back to its name.
var auditSeverityNames = [...]string{"critical", "warning", "info"}

// AuditSeverityName returns the severity name of a top-issue severity rank
// (0 critical, 1 warning, 2 info). Unknown ranks map to info.
func AuditSeverityName(rank int) string {
	if rank < 0 || rank >= len(auditSeverityNames) {
		return auditSeverityNames[len(auditSeverityNames)-1]
	}
	return auditSeverityNames[rank]
}

// AuditHostKey normalizes a host for the audit match (D6): it trims, lowercases,
// strips a trailing dot and one leading "www." label.
func AuditHostKey(raw string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	return strings.TrimPrefix(h, "www.")
}

// ProjectAuditHost returns the normalized host of the project domain, which may
// be a bare host or a URL. A nil or blank domain gives "", meaning "match the
// newest audit".
func ProjectAuditHost(domain *string) string {
	if domain == nil {
		return ""
	}
	raw := strings.TrimSpace(*domain)
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			raw = u.Hostname()
		}
	}
	return AuditHostKey(raw)
}

// AuditHostMatches reports whether an audit's start URL belongs to projectHost
// (from ProjectAuditHost). An empty projectHost matches every audit; an
// unparsable start URL matches no project host.
func AuditHostMatches(startURL, projectHost string) bool {
	if projectHost == "" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(startURL))
	if err != nil {
		return false
	}
	return AuditHostKey(u.Hostname()) == projectHost
}

// NewLighthouseAverages builds the card's Lighthouse averages from the
// per-category means (nil when a category has no score). It returns nil when
// every category is nil, so an audit without Lighthouse data reports null.
func NewLighthouseAverages(performance, accessibility, bestPractices, seo *float64) *LighthouseAverages {
	if performance == nil && accessibility == nil && bestPractices == nil && seo == nil {
		return nil
	}
	return &LighthouseAverages{Performance: performance, Accessibility: accessibility, BestPractices: bestPractices, SEO: seo}
}
