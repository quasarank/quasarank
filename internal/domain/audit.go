package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// MinAuditPages is the lower bound for maxPages on a site audit.
	MinAuditPages = 10
	// DefaultAuditPages is the default maxPages cap for a site audit.
	DefaultAuditPages = 50
	// MaxAuditPages is the upper bound for maxPages on a site audit.
	MaxAuditPages = 10000
	// RenderedCrawlTimeLimitHours caps rendered JS crawls before stopping cleanly.
	RenderedCrawlTimeLimitHours = 22
	// AuditUserAgent is the canonical outbound crawler User-Agent header.
	AuditUserAgent = "Quasarank-Audit/1.0"
)

// ErrLighthouseCacheExpired indicates the raw Lighthouse report for a result row
// has been evicted from the filecache (90-day TTL) while the summary row remains.
var ErrLighthouseCacheExpired = errors.New("lighthouse report cache expired")

// AuditStatus represents the lifecycle state of a site audit run.
type AuditStatus string

const (
	AuditStatusRunning   AuditStatus = "running"
	AuditStatusCompleted AuditStatus = "completed"
	AuditStatusFailed    AuditStatus = "failed"
	AuditStatusCancelled AuditStatus = "cancelled"
)

// IsValid reports whether s is a valid public.audits.status value.
func (s AuditStatus) IsValid() bool {
	switch s {
	case AuditStatusRunning, AuditStatusCompleted, AuditStatusFailed, AuditStatusCancelled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal audit status.
func (s AuditStatus) IsTerminal() bool {
	switch s {
	case AuditStatusCompleted, AuditStatusFailed, AuditStatusCancelled:
		return true
	default:
		return false
	}
}

// AuditPhase represents the current execution phase of a site audit run.
type AuditPhase string

const (
	AuditPhaseStartProbe AuditPhase = "start_probe"
	AuditPhaseDiscovery  AuditPhase = "discovery"
	AuditPhaseCrawling   AuditPhase = "crawling"
	AuditPhaseLighthouse AuditPhase = "lighthouse"
	AuditPhaseFinalizing AuditPhase = "finalizing"
	AuditPhaseCompleted  AuditPhase = "completed"
	AuditPhaseFailed     AuditPhase = "failed"
	AuditPhaseCancelled  AuditPhase = "cancelled"
)

// AuditErrorCode is the closed failure diagnostic vocabulary persisted in public.audits.error_code.
type AuditErrorCode string

const (
	AuditErrorStepTimeout        AuditErrorCode = "step_timeout"
	AuditErrorOOM                AuditErrorCode = "oom"
	AuditErrorCPULimit           AuditErrorCode = "cpu_limit"
	AuditErrorDBError            AuditErrorCode = "db_error"
	AuditErrorStepOutputTooLarge AuditErrorCode = "step_output_too_large"
	AuditErrorWorkflowInternal   AuditErrorCode = "workflow_internal"
	AuditErrorInstanceLost       AuditErrorCode = "instance_lost"
	AuditErrorCancelled          AuditErrorCode = "cancelled"
	AuditErrorUnknown            AuditErrorCode = "unknown"
)

// FetchClass classifies the outcome of fetching a crawled URL.
type FetchClass string

const (
	FetchClassOK          FetchClass = "ok"
	FetchClassBlocked     FetchClass = "blocked"
	FetchClassRateLimited FetchClass = "rate_limited"
	FetchClassError       FetchClass = "error"
)

// IsValid reports whether f is a valid public.audit_pages.fetch_class value.
func (f FetchClass) IsValid() bool {
	switch f {
	case FetchClassOK, FetchClassBlocked, FetchClassRateLimited, FetchClassError:
		return true
	default:
		return false
	}
}

// IssueSeverity classifies an audit issue's priority tier.
type IssueSeverity string

const (
	IssueSeverityCritical IssueSeverity = "critical"
	IssueSeverityWarning  IssueSeverity = "warning"
	IssueSeverityInfo     IssueSeverity = "info"
)

// IsValid reports whether s is a canonical issue severity.
func (s IssueSeverity) IsValid() bool {
	switch s {
	case IssueSeverityCritical, IssueSeverityWarning, IssueSeverityInfo:
		return true
	default:
		return false
	}
}

// LighthouseStrategy selects whether Phase 3 Lighthouse sampling runs.
type LighthouseStrategy string

const (
	LighthouseStrategyAuto LighthouseStrategy = "auto"
	LighthouseStrategyNone LighthouseStrategy = "none"
)

// DeterministicAuditRowID returns the lowercase 36-character hex prefix of
// SHA-256(strings.Join(parts, "|")), providing idempotent primary keys for
// child rows written inside resumable audit steps.
func DeterministicAuditRowID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])[:36]
}

// AuditRuleSpec describes one canonical technical SEO site audit rule.
type AuditRuleSpec struct {
	Code        string        `json:"code"`
	Severity    IssueSeverity `json:"severity"`
	Category    string        `json:"category"`
	Phase       string        `json:"phase"`
	Title       string        `json:"title"`
	Explanation string        `json:"explanation"`
	HowToFix    string        `json:"howToFix"`
}

var auditRuleCatalog = []AuditRuleSpec{
	// Critical (4)
	{
		Code:        "blocked-page",
		Severity:    IssueSeverityCritical,
		Category:    "Access & Crawl",
		Phase:       "P2",
		Title:       "Crawler was blocked",
		Explanation: "The site returned a bot challenge or access denial (for example, a WAF challenge or HTTP 403) instead of the page. This page could not be audited, and other crawlers such as search engines may face similar friction.",
		HowToFix:    "If you own this site, allowlist the \"Quasarank-Audit\" user agent in your WAF or bot-protection settings, then re-run the audit.",
	},
	{
		Code:        "server-error",
		Severity:    IssueSeverityCritical,
		Category:    "HTTP Status",
		Phase:       "P2",
		Title:       "Server error (5xx)",
		Explanation: "The page returned a 5xx server error. Search engines that repeatedly see server errors crawl the site less frequently and may drop the page from the index.",
		HowToFix:    "Check the server logs for this URL and fix the underlying error. If the page is gone, return a 404 or 410 or redirect it to a relevant live page instead of returning a 5xx error.",
	},
	{
		Code:        "broken-internal-link",
		Severity:    IssueSeverityCritical,
		Category:    "Links",
		Phase:       "P4",
		Title:       "Broken internal link",
		Explanation: "This page links to an internal URL that returns an error status (4xx or 5xx). Broken links waste crawl budget, leak link equity, and frustrate users.",
		HowToFix:    "Update the link to point at the correct live URL, or remove it. If the target was moved, prefer linking directly to the new URL rather than relying on a redirect.",
	},
	{
		Code:        "missing-title",
		Severity:    IssueSeverityCritical,
		Category:    "Head Tags",
		Phase:       "P2",
		Title:       "Missing title tag",
		Explanation: "The page has no <title>. The title is a primary on-page relevance signal and the headline shown in search results; without it search engines generate one automatically.",
		HowToFix:    "Add a unique, descriptive <title> of roughly 50-60 characters that includes the page's primary topic.",
	},

	// Warning (20)
	{
		Code:        "javascript-rendering-suspected",
		Severity:    IssueSeverityWarning,
		Category:    "Rendering",
		Phase:       "P2",
		Title:       "Content may require JavaScript",
		Explanation: "The page's HTML contains a JavaScript app container with very little readable content and no headings, links, or images. The page may load its content in the browser, so HTML content checks were skipped.",
		HowToFix:    "If this audit did not render JavaScript, start a new audit with \"Render JavaScript\" enabled to inspect loaded content. For reliable crawling, serve important content and navigation in the initial HTML via server-side rendering or prerendering.",
	},
	{
		Code:        "rate-limited-page",
		Severity:    IssueSeverityWarning,
		Category:    "Access & Crawl",
		Phase:       "P2",
		Title:       "Rate limited (429)",
		Explanation: "The server answered 429 Too Many Requests, so this page could not be audited. The crawler paused for the server's Retry-After interval and tried the page once more before moving on.",
		HowToFix:    "Raise the rate limit for crawlers or allowlist the \"Quasarank-Audit\" user agent in your rate-limiting rules, then re-run the audit. Re-running with fewer pages also helps when limits are strict.",
	},
	{
		Code:        "crawl-rate-limited",
		Severity:    IssueSeverityWarning,
		Category:    "Crawl Stop",
		Phase:       "P4",
		Title:       "Crawl stopped early: rate limit",
		Explanation: "The site refused several pages in a row with 429 Too Many Requests, or kept the crawler waiting for too long, so the audit stopped requesting pages. This report is incomplete; unvisited URLs are not recorded as broken or rate limited.",
		HowToFix:    "Re-run the audit after the site's rate limit resets, or allowlist the \"Quasarank-Audit\" crawler in your origin or WAF rate-limiting policy.",
	},
	{
		Code:        "crawl-time-limit",
		Severity:    IssueSeverityWarning,
		Category:    "Crawl Stop",
		Phase:       "P4",
		Title:       "Crawl stopped early: time limit",
		Explanation: "Audits that render JavaScript stop crawling after 22 hours, and this one reached that limit. This report is incomplete; URLs not fetched are not recorded as broken.",
		HowToFix:    "Re-run the audit with a lower page limit, or without Render JavaScript if the site's content and links are already present in its initial HTML.",
	},
	{
		Code:        "crawl-credits-exhausted",
		Severity:    IssueSeverityWarning,
		Category:    "Crawl Stop",
		Phase:       "P4",
		Title:       "Crawl stopped early: cost limit reached",
		Explanation: "Many pages on this site used the JavaScript renderer, so the audit reached its configured render credit or quota limit and stopped.",
		HowToFix:    "If the site does not require JavaScript to render its core content, re-run with Render JavaScript disabled or increase the configured render budget.",
	},
	{
		Code:        "crawl-page-limit",
		Severity:    IssueSeverityWarning,
		Category:    "Crawl Stop",
		Phase:       "P4",
		Title:       "Crawl stopped early: page limit",
		Explanation: "The audit reached its page limit before visiting every discovered URL, so this report covers only part of the site. Orphan pages are not checked on a partial crawl.",
		HowToFix:    "Re-run the audit with a higher page limit. If it is already at the maximum, add exclude paths or a robots.txt group for the \"Quasarank-Audit\" user agent disallowing low-value sections such as tag archives or filtered listings.",
	},
	{
		Code:        "broken-page",
		Severity:    IssueSeverityWarning,
		Category:    "HTTP Status",
		Phase:       "P2",
		Title:       "Page returns an error (4xx)",
		Explanation: "This crawled URL returned a client error (such as 404). If it is referenced from your sitemap or internal links, crawlers keep wasting requests on it.",
		HowToFix:    "If the page should exist, restore it. If it is intentionally gone, remove it from the sitemap and internal links, and consider a 301 redirect to the closest live page.",
	},
	{
		Code:        "duplicate-title",
		Severity:    IssueSeverityWarning,
		Category:    "Duplicates",
		Phase:       "P4",
		Title:       "Duplicate title",
		Explanation: "Multiple pages share the same title tag. Search engines use titles to differentiate pages; duplicates make pages compete with each other and depress click-through rates.",
		HowToFix:    "Write a unique title for each page describing its specific content. For templated pages, include the distinguishing attribute (name, category, or location) in the template.",
	},
	{
		Code:        "duplicate-meta-description",
		Severity:    IssueSeverityWarning,
		Category:    "Duplicates",
		Phase:       "P4",
		Title:       "Duplicate meta description",
		Explanation: "Multiple pages share the same meta description, so search results show identical snippets and users cannot tell the pages apart.",
		HowToFix:    "Write a unique meta description per page, or remove the duplicated description so search engines generate a snippet from the page's actual content.",
	},
	{
		Code:        "duplicate-content",
		Severity:    IssueSeverityWarning,
		Category:    "Duplicates",
		Phase:       "P4",
		Title:       "Duplicate page content",
		Explanation: "Two or more URLs serve identical normalized visible text. Search engines pick one version to index and ignore the rest, splitting ranking signals across duplicates.",
		HowToFix:    "Consolidate duplicates by picking a canonical URL, adding rel=canonical from variants, and applying 301 redirects where appropriate (trailing-slash, query parameter, http/https, or www variants).",
	},
	{
		Code:        "missing-meta-description",
		Severity:    IssueSeverityWarning,
		Category:    "Head Tags",
		Phase:       "P2",
		Title:       "Missing meta description",
		Explanation: "The page has no meta description. Search engines assemble a snippet from body text, which is often less compelling and can reduce click-through rate.",
		HowToFix:    "Add a meta description of roughly 70-160 characters that summarizes the page and gives searchers a clear reason to click.",
	},
	{
		Code:        "missing-h1",
		Severity:    IssueSeverityWarning,
		Category:    "Headings",
		Phase:       "P2",
		Title:       "Missing H1 heading",
		Explanation: "The page has no non-empty H1 heading. The H1 signals the page's primary topic to users and search engines.",
		HowToFix:    "Add a single non-empty H1 that states the page's main topic, aligned with the title tag.",
	},
	{
		Code:        "multiple-h1",
		Severity:    IssueSeverityWarning,
		Category:    "Headings",
		Phase:       "P2",
		Title:       "Multiple H1 headings",
		Explanation: "The page has more than one H1, which dilutes the primary heading hierarchy and often reflects a templating mistake (such as marking both a logo and a headline as H1).",
		HowToFix:    "Keep one H1 for the page's main heading and demote secondary headings to H2/H3 (or non-heading elements for logos).",
	},
	{
		Code:        "redirect-chain",
		Severity:    IssueSeverityWarning,
		Category:    "Redirects",
		Phase:       "P4",
		Title:       "Redirect chain",
		Explanation: "Reaching the final page requires two or more consecutive redirects. Each hop adds latency, leaks link equity, and burns crawl budget.",
		HowToFix:    "Point the initial URL and any internal links directly at the final destination so there is at most one redirect hop.",
	},
	{
		Code:        "redirect-loop",
		Severity:    IssueSeverityWarning,
		Category:    "Redirects",
		Phase:       "P4",
		Title:       "Redirect loop",
		Explanation: "This redirect eventually points back to an earlier URL in the chain, so the page never resolves and browsers and crawlers abort with an error.",
		HowToFix:    "Trace the redirect rules for this URL and break the cycle so the chain terminates cleanly at a live 200 page.",
	},
	{
		Code:        "canonical-conflict",
		Severity:    IssueSeverityWarning,
		Category:    "Indexability",
		Phase:       "P2",
		Title:       "Conflicting canonical signals",
		Explanation: "The page declares different canonical URLs in its HTML <link rel=canonical> and its HTTP Link header. When canonical signals conflict, search engines may ignore both.",
		HowToFix:    "Pick one canonical URL and declare it consistently in a single place (typically the HTML head), removing or aligning the conflicting header or tag.",
	},
	{
		Code:        "thin-content",
		Severity:    IssueSeverityWarning,
		Category:    "Content",
		Phase:       "P2",
		Title:       "Thin content",
		Explanation: "The page has very little visible text (under 150 words). Thin pages rarely rank well and may also indicate client-side content invisible to plain-HTML crawlers.",
		HowToFix:    "Expand the page with genuinely useful content, mark it noindex, or consolidate it into a stronger page. If content is rendered by JavaScript, ensure it is server-rendered or pre-rendered.",
	},
	{
		Code:        "images-missing-alt",
		Severity:    IssueSeverityWarning,
		Category:    "Content",
		Phase:       "P2",
		Title:       "Images missing alt text",
		Explanation: "One or more images on the page lack alt attributes. Alt text is required for accessibility and helps search engines understand image content.",
		HowToFix:    "Add descriptive alt text to meaningful images; use an empty alt attribute (alt=\"\") only for purely decorative images.",
	},
	{
		Code:        "orphan-page",
		Severity:    IssueSeverityWarning,
		Category:    "Structure",
		Phase:       "P4",
		Title:       "Orphan page",
		Explanation: "No crawled page links or redirects to this URL; it was only discoverable via the sitemap. Orphan pages receive weak crawl attention and no internal link equity.",
		HowToFix:    "Link to this page from relevant navigation, category, or hub pages, or remove it from the sitemap if it should not be indexed.",
	},
	{
		Code:        "no-outgoing-links",
		Severity:    IssueSeverityWarning,
		Category:    "Structure",
		Phase:       "P2",
		Title:       "Page has no outgoing links",
		Explanation: "The page contains no links at all, creating a dead end where link equity stops and crawlers have no paths to follow.",
		HowToFix:    "Add links to related pages, the parent category, or the homepage. If navigation is rendered by JavaScript, ensure links also exist in the server-rendered HTML.",
	},

	// Info (9)
	{
		Code:        "title-too-long",
		Severity:    IssueSeverityInfo,
		Category:    "Head Tags",
		Phase:       "P2",
		Title:       "Title too long",
		Explanation: "The title exceeds 60 characters, so search results may truncate the ending mid-phrase.",
		HowToFix:    "Shorten the title to roughly 50-60 characters, front-loading the most important words.",
	},
	{
		Code:        "title-too-short",
		Severity:    IssueSeverityInfo,
		Category:    "Head Tags",
		Phase:       "P2",
		Title:       "Title too short",
		Explanation: "The title is under 10 characters, which is usually too generic to describe the page or attract clicks.",
		HowToFix:    "Expand the title into a descriptive phrase of roughly 30-60 characters that states what the page offers.",
	},
	{
		Code:        "meta-description-too-long",
		Severity:    IssueSeverityInfo,
		Category:    "Head Tags",
		Phase:       "P2",
		Title:       "Meta description too long",
		Explanation: "The meta description exceeds 160 characters, so search engines are likely to truncate the snippet.",
		HowToFix:    "Trim the description to roughly 70-160 characters while preserving the core message and call to action.",
	},
	{
		Code:        "meta-description-too-short",
		Severity:    IssueSeverityInfo,
		Category:    "Head Tags",
		Phase:       "P2",
		Title:       "Meta description too short",
		Explanation: "The meta description is under 70 characters. Short descriptions underuse snippet space and are often replaced by search engines with body text.",
		HowToFix:    "Expand the description to roughly 70-160 characters summarizing the page and why a user should click.",
	},
	{
		Code:        "heading-order-skip",
		Severity:    IssueSeverityInfo,
		Category:    "Headings",
		Phase:       "P2",
		Title:       "Heading levels skip",
		Explanation: "The heading hierarchy skips levels (for example, an H4 directly following an H2). This weakens document outline clarity for accessibility tools and parsers.",
		HowToFix:    "Adjust heading levels so they descend one step at a time (H1 -> H2 -> H3) without skipping levels.",
	},
	{
		Code:        "slow-response",
		Severity:    IssueSeverityInfo,
		Category:    "Performance",
		Phase:       "P2",
		Title:       "Slow server response",
		Explanation: "The response took over 1.5 seconds. Slow time-to-first-byte degrades downstream performance metrics and slows crawling on large sites.",
		HowToFix:    "Investigate server and database latency and caching for this route; serving cached or statically generated HTML typically resolves slow responses.",
	},
	{
		Code:        "noindex-page",
		Severity:    IssueSeverityInfo,
		Category:    "Indexability",
		Phase:       "P2",
		Title:       "Page is noindex",
		Explanation: "The page instructs search engines not to index it via a robots meta tag or X-Robots-Tag header. This is informational when intentional.",
		HowToFix:    "If this page should rank, remove the noindex directive. If it is intentionally excluded (admin, thank-you, or filter views), no action is needed.",
	},
	{
		Code:        "canonicalized-page",
		Severity:    IssueSeverityInfo,
		Category:    "Indexability",
		Phase:       "P2",
		Title:       "Canonicalized to another URL",
		Explanation: "The page declares a different URL as its canonical, asking search engines to index that target URL instead.",
		HowToFix:    "If this page should rank on its own, set its canonical URL to itself. Otherwise, no action is needed.",
	},
	{
		Code:        "deep-page",
		Severity:    IssueSeverityInfo,
		Category:    "Structure",
		Phase:       "P2",
		Title:       "Page is deep in the site structure",
		Explanation: "The page is 5 or more clicks from the start URL. Deep pages are crawled less often and receive less internal link equity.",
		HowToFix:    "Add internal links from higher-level pages (hubs, category pages, or navigation) to flatten the path to this page.",
	},
}

var auditRuleByCode = func() map[string]AuditRuleSpec {
	m := make(map[string]AuditRuleSpec, len(auditRuleCatalog))
	for _, spec := range auditRuleCatalog {
		m[spec.Code] = spec
	}
	return m
}()

// AllAuditRules returns a copy of all 33 canonical technical SEO audit rules
// (4 critical, 20 warning, 9 info).
func AllAuditRules() []AuditRuleSpec {
	out := make([]AuditRuleSpec, len(auditRuleCatalog))
	copy(out, auditRuleCatalog)
	return out
}

// LookupAuditRule resolves one audit rule specification by its canonical code.
func LookupAuditRule(code string) (AuditRuleSpec, bool) {
	spec, ok := auditRuleByCode[code]
	return spec, ok
}

// --- Clean-skip extension ports reserved for 10/20 ---

// ResolvedCrawlerCredential holds decrypted host-scoped crawler credentials in
// process memory only. All fields are tagged json:"-" so secrets can never be
// marshaled to JSON or persisted in database/log payloads.
type ResolvedCrawlerCredential struct {
	CredentialID   uuid.UUID                    `json:"-"`
	Host           string                       `json:"-"`
	Provider       string                       `json:"-"`
	ApplyToRequest func(req *http.Request) bool `json:"-"`
}

// CredentialResolver resolves in-memory-only host credentials during Phase 0.
// Nil in 10/10; implemented by CrawlerCredentialService in 10/20. host may be a
// bare hostname or a full URL; only its lowercase hostname selects the credential.
type CredentialResolver interface {
	ResolveForHost(ctx context.Context, projectID uuid.UUID, host string) (*ResolvedCrawlerCredential, error)
	CanStoreCredentials() bool
}

// CrawlerCredentialSummary is the secret-free API/CLI projection of one
// public.crawler_credentials row.
type CrawlerCredentialSummary struct {
	ID        uuid.UUID  `json:"id"`
	ProjectID uuid.UUID  `json:"projectId"`
	Host      string     `json:"host"`
	Provider  string     `json:"provider"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

// StoredCrawlerCredential is one public.crawler_credentials row holding only
// AAD-bound "enc:v1:" ciphertexts; the encrypted fields never marshal to JSON.
type StoredCrawlerCredential struct {
	ID               uuid.UUID
	ProjectID        uuid.UUID
	Host             string
	Provider         string
	SecretPayloadEnc *string `json:"-"`
	ExpiresAt        *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// CrawlerCredentialProblem describes why a credential save was rejected (HTTP 422).
// Reason is "expired".
type CrawlerCredentialProblem struct {
	Reason string `json:"reason"`
	Host   string `json:"host"`
}

// RequestSigner signs outbound crawler HTTP requests (RFC 9421 Web Bot Auth) when configured.
// Nil in 10/10; implemented by WebBotAuthSigner in 10/20.
type RequestSigner interface {
	Enabled() bool
	SignRequest(req *http.Request) error
}

// LighthouseCandidatePage is one crawled 2xx "ok" page eligible for Phase 3 sampling.
type LighthouseCandidatePage struct {
	ID         string
	URL        string
	StatusCode int
	FetchClass FetchClass
	CrawlDepth *int
}

// LighthouseStepRecorder durably fences one Phase 3 Lighthouse run as an idempotent
// job step, returning (output, replayed, err).
type LighthouseStepRecorder func(ctx context.Context, stepKey string, isPaid bool, fn func(stepCtx context.Context) (json.RawMessage, error)) (json.RawMessage, bool, error)

// LighthouseProgressCallback reports Phase 3 Lighthouse progress counters.
type LighthouseProgressCallback func(lhTotal, lhCompleted, lhFailed int)

// LighthousePhaseInput carries audit scope for a Phase 3 LighthouseRunner invocation.
type LighthousePhaseInput struct {
	AuditID      uuid.UUID
	ProjectID    uuid.UUID
	JobID        *uuid.UUID
	StartURL     string
	Config       AuditConfig
	PagesCrawled int
	StepRecorder LighthouseStepRecorder
	OnProgress   LighthouseProgressCallback
}

// LighthouseRunner executes Phase 3 template-sampled audits when available.
// Nil or Available() == false in 10/10 triggers a clean skip (lighthouse_total = 0).
type LighthouseRunner interface {
	ProviderName() string // "local_chrome" | "pagespeed" | "dataforseo" | "none"
	Available() bool
	RunPhase(ctx context.Context, in LighthousePhaseInput) error
}

// --- Core Audit Domain Structs ---

// AuditConfig stores per-audit crawl configuration persisted in public.audits.config_json.
type AuditConfig struct {
	MaxPages            int      `json:"maxPages"`
	LighthouseStrategy  string   `json:"lighthouseStrategy"` // "auto" | "none"
	RenderJavaScript    bool     `json:"renderJavaScript"`
	ExcludePaths        []string `json:"excludePaths,omitempty"`
	CrawlerCredentialID string   `json:"crawlerCredentialId,omitempty"`
	RenderCreditCap     int      `json:"renderCreditCap,omitempty"`
}

// CrawlThrottleState stores per-host 429 cooldown state persisted in public.audits.throttle_state_json.
type CrawlThrottleState struct {
	IntervalMs    int64          `json:"intervalMs"`
	NextRequestAt int64          `json:"nextRequestAt"`
	PausedUntil   int64          `json:"pausedUntil"`
	Refusals      map[string]int `json:"refusals,omitempty"`
	GivenUpRun    int            `json:"givenUpRun"`
	Served        int            `json:"served"`
	CooldownMs    int64          `json:"cooldownMs"`
}

// Audit represents one site audit run row in public.audits.
type Audit struct {
	ID                  uuid.UUID           `json:"id"`
	ProjectID           uuid.UUID           `json:"projectId"`
	JobID               *uuid.UUID          `json:"jobId"`
	StartURL            string              `json:"startUrl"`
	Status              AuditStatus         `json:"status"`
	Config              AuditConfig         `json:"config"`
	RobotsTxt           *string             `json:"robotsTxt,omitempty"`
	ThrottleState       *CrawlThrottleState `json:"throttleState,omitempty"`
	PagesCrawled        int                 `json:"pagesCrawled"`
	PagesTotal          int                 `json:"pagesTotal"`
	LighthouseTotal     int                 `json:"lighthouseTotal"`
	LighthouseCompleted int                 `json:"lighthouseCompleted"`
	LighthouseFailed    int                 `json:"lighthouseFailed"`
	CurrentPhase        AuditPhase          `json:"currentPhase"`
	ErrorCode           *AuditErrorCode     `json:"errorCode"`
	ErrorDetail         *string             `json:"errorDetail"`
	FailedPhase         *string             `json:"failedPhase"`
	StartedAt           time.Time           `json:"startedAt"`
	CompletedAt         *time.Time          `json:"completedAt"`
}

// AuditPage represents one crawled page row in public.audit_pages (all 32 columns).
type AuditPage struct {
	ID                 string     `json:"id"`
	AuditID            uuid.UUID  `json:"auditId"`
	URL                string     `json:"url"`
	StatusCode         *int       `json:"statusCode"`
	RedirectURL        *string    `json:"redirectUrl"`
	Title              *string    `json:"title"`
	MetaDescription    *string    `json:"metaDescription"`
	CanonicalURL       *string    `json:"canonicalUrl"`
	RobotsMeta         *string    `json:"robotsMeta"`
	OGTitle            *string    `json:"ogTitle"`
	OGDescription      *string    `json:"ogDescription"`
	OGImage            *string    `json:"ogImage"`
	H1Count            int        `json:"h1Count"`
	H2Count            int        `json:"h2Count"`
	H3Count            int        `json:"h3Count"`
	H4Count            int        `json:"h4Count"`
	H5Count            int        `json:"h5Count"`
	H6Count            int        `json:"h6Count"`
	WordCount          int        `json:"wordCount"`
	ImagesTotal        int        `json:"imagesTotal"`
	ImagesMissingAlt   int        `json:"imagesMissingAlt"`
	InternalLinkCount  int        `json:"internalLinkCount"`
	ExternalLinkCount  int        `json:"externalLinkCount"`
	HasStructuredData  bool       `json:"hasStructuredData"`
	IsIndexable        bool       `json:"isIndexable"`
	XRobotsTag         *string    `json:"xRobotsTag"`
	HeaderCanonicalURL *string    `json:"headerCanonicalUrl"`
	CrawlDepth         *int       `json:"crawlDepth"`
	InSitemap          bool       `json:"inSitemap"`
	ContentHash        *string    `json:"contentHash"`
	FetchClass         FetchClass `json:"fetchClass"`
	ResponseTimeMs     *int       `json:"responseTimeMs"`
}

// AuditPageLinkRow stores one crawled page's compressed same-origin outlinks in public.audit_page_links.
type AuditPageLinkRow struct {
	AuditID uuid.UUID `json:"auditId"`
	PageID  string    `json:"pageId"`
	URL     string    `json:"url"`
	Targets []string  `json:"targets"`
}

// AuditIssue represents one issue row in public.audit_issues.
type AuditIssue struct {
	ID          string          `json:"id"`
	AuditID     uuid.UUID       `json:"auditId"`
	PageID      *string         `json:"pageId"`
	PageURL     string          `json:"pageUrl"`
	IssueType   string          `json:"issueType"`
	Severity    IssueSeverity   `json:"severity"`
	DetailsJSON json.RawMessage `json:"detailsJson"`
}

// AuditLighthouseResult represents one Lighthouse score row in public.audit_lighthouse_results.
type AuditLighthouseResult struct {
	ID                 string    `json:"id"`
	AuditID            uuid.UUID `json:"auditId"`
	PageID             string    `json:"pageId"`
	PageURL            string    `json:"pageUrl,omitempty"`
	Strategy           string    `json:"strategy"` // "mobile" | "desktop"
	PerformanceScore   *int      `json:"performanceScore"`
	AccessibilityScore *int      `json:"accessibilityScore"`
	BestPracticesScore *int      `json:"bestPracticesScore"`
	SEOScore           *int      `json:"seoScore"`
	LCPMs              *float64  `json:"lcpMs"`
	CLS                *float64  `json:"cls"`
	INPMs              *float64  `json:"inpMs"`
	TTFBMs             *float64  `json:"ttfbMs"`
	ErrorMessage       *string   `json:"errorMessage"`
	CacheKey           *string   `json:"cacheKey"`
	PayloadSizeBytes   *int      `json:"payloadSizeBytes"`
}

// ClaimedURL represents one URL leased from public.audit_frontier for a crawl chunk.
type ClaimedURL struct {
	URL       string `json:"url"`
	Depth     *int   `json:"depth"`
	InSitemap bool   `json:"inSitemap"`
}

// ClaimedChunk is returned by AuditRepository.ClaimChunk.
type ClaimedChunk struct {
	URLs    []ClaimedURL `json:"urls"`
	IsRetry bool         `json:"isRetry"`
}

// FrontierStats summarizes crawl frontier counts for an audit.
type FrontierStats struct {
	Attempted int `json:"attempted"`
	Pending   int `json:"pending"`
	Leased    int `json:"leased"`
	Seen      int `json:"seen"`
}

// DiscoveredURL represents one newly discovered same-origin URL queued from crawled pages.
type DiscoveredURL struct {
	URL   string
	Depth *int
}

// RecordBatchInput holds one crawled persistence batch written atomically to PostgreSQL.
type RecordBatchInput struct {
	CrawledURLs []string
	Pages       []AuditPage
	Issues      []AuditIssue
	Links       []AuditPageLinkRow
	Discovered  []DiscoveredURL
}

// CreateAuditRecordInput carries attributes to atomically create public.jobs and public.audits rows.
type CreateAuditRecordInput struct {
	AuditID    uuid.UUID
	JobID      uuid.UUID
	ProjectID  uuid.UUID
	StartURL   string
	Config     AuditConfig
	PagesTotal int
}

// SeedFrontierInput carries Phase 1 discovery outputs to persist robots.txt and bulk-seed audit_frontier.
type SeedFrontierInput struct {
	AuditID     uuid.UUID
	RobotsTxt   *string
	StartURL    *string
	SitemapURLs []string
	MaxPages    int
	NextPhase   AuditPhase
}

// SlimPage holds the compact per-page projection loaded during Phase 4 graph finalization.
type SlimPage struct {
	ID                 string
	URL                string
	StatusCode         *int
	FetchClass         FetchClass
	RedirectURL        *string
	Title              *string
	MetaDescription    *string
	CanonicalURL       *string
	HeaderCanonicalURL *string
	ContentHash        *string
	WordCount          int
	IsIndexable        bool
	CrawlDepth         *int
	InSitemap          bool
	InternalLinkCount  int
	ResponseTimeMs     *int
}

// AuditListItem summarizes one audit run in project audit history listings.
type AuditListItem struct {
	ID                  uuid.UUID       `json:"id"`
	ProjectID           uuid.UUID       `json:"projectId"`
	JobID               *uuid.UUID      `json:"jobId"`
	StartURL            string          `json:"startUrl"`
	Status              AuditStatus     `json:"status"`
	CurrentPhase        AuditPhase      `json:"currentPhase"`
	PagesCrawled        int             `json:"pagesCrawled"`
	PagesTotal          int             `json:"pagesTotal"`
	LighthouseTotal     int             `json:"lighthouseTotal"`
	LighthouseCompleted int             `json:"lighthouseCompleted"`
	LighthouseFailed    int             `json:"lighthouseFailed"`
	IssueCount          int             `json:"issueCount"`
	CriticalCount       int             `json:"criticalCount"`
	WarningCount        int             `json:"warningCount"`
	InfoCount           int             `json:"infoCount"`
	ErrorCode           *AuditErrorCode `json:"errorCode"`
	StartedAt           time.Time       `json:"startedAt"`
	CompletedAt         *time.Time      `json:"completedAt"`
}

// IssueGroupCount aggregates audit issue rows by issue_type and severity.
type IssueGroupCount struct {
	IssueType string        `json:"issueType"`
	Severity  IssueSeverity `json:"severity"`
	Count     int           `json:"count"`
}

// FetchClassCounts breaks down crawled pages by fetch_class.
type FetchClassCounts struct {
	OK          int `json:"ok"`
	Blocked     int `json:"blocked"`
	RateLimited int `json:"rate_limited"`
	Error       int `json:"error"`
}

// AuditSummary carries aggregated overview data for GET /api/v1/projects/{projectId}/audits/{auditId}.
type AuditSummary struct {
	Audit             Audit                   `json:"audit"`
	PageCount         int                     `json:"pageCount"`
	IssueCount        int                     `json:"issueCount"`
	IssueGroups       []IssueGroupCount       `json:"issueGroups"`
	FetchClassCounts  FetchClassCounts        `json:"fetchClassCounts"`
	AverageResponseMs int                     `json:"averageResponseMs"`
	CanonicalHost     string                  `json:"canonicalHost"`
	Lighthouse        []AuditLighthouseResult `json:"lighthouse"`
}

// PageFilter controls filtering, sorting, and pagination for AuditRepository.ListPages.
type PageFilter struct {
	Page          int
	PageSize      int
	Sort          string
	Order         string
	Query         string
	URLContains   string
	Status        string
	StatusCode    *int
	FetchClass    string
	MinWords      *int
	MaxWords      *int
	MinResponseMs *int
	MaxResponseMs *int
	MissingAlt    string
}

// AuditPageRow represents one table row returned by AuditRepository.ListPages.
type AuditPageRow struct {
	ID                string     `json:"id"`
	URL               string     `json:"url"`
	StatusCode        *int       `json:"statusCode"`
	RedirectURL       *string    `json:"redirectUrl"`
	Title             *string    `json:"title"`
	MetaDescription   *string    `json:"metaDescription"`
	H1Count           int        `json:"h1Count"`
	WordCount         int        `json:"wordCount"`
	ImagesTotal       int        `json:"imagesTotal"`
	ImagesMissingAlt  int        `json:"imagesMissingAlt"`
	FetchClass        FetchClass `json:"fetchClass"`
	ResponseTimeMs    *int       `json:"responseTimeMs"`
	IsIndexable       bool       `json:"isIndexable"`
	CrawlDepth        *int       `json:"crawlDepth"`
	InSitemap         bool       `json:"inSitemap"`
	InternalLinkCount int        `json:"internalLinkCount"`
	MissingTitle      bool       `json:"missingTitle"`
}

// AuditPageDetail holds full page metadata, issues, Lighthouse scores, and bounded inlinks/outlinks.
type AuditPageDetail struct {
	Page        AuditPage               `json:"page"`
	Issues      []AuditIssue            `json:"issues"`
	Lighthouse  []AuditLighthouseResult `json:"lighthouse"`
	Inlinks     []string                `json:"inlinks"`
	Outlinks    []string                `json:"outlinks"`
	LinksSource string                  `json:"linksSource"` // "live" | "cache" | "counts_only"
}

// IssueFilter controls filtering and pagination for AuditRepository.ListIssues.
type IssueFilter struct {
	IssueType string
	Severity  IssueSeverity
	Page      int
	PageSize  int
}

// LighthouseFilter controls optional filtering for AuditRepository.GetLighthouse.
type LighthouseFilter struct {
	PageID   string
	Strategy string // "" | "mobile" | "desktop"
}

// PageLinksEntry stores bounded inlinks and outlinks for one page in filecache.
type PageLinksEntry struct {
	Inlinks  []string `json:"inlinks"`
	Outlinks []string `json:"outlinks"`
}

// AuditLinksSnapshot is persisted to filecache ("audit_links" namespace, 30-day TTL)
// before purging transient public.audit_page_links rows on completion.
type AuditLinksSnapshot struct {
	AuditID uuid.UUID                 `json:"auditId"`
	Pages   map[string]PageLinksEntry `json:"pages"`
}

// AuditRepository defines PostgreSQL persistence contracts for technical site audits.
type AuditRepository interface {
	CreateAuditWithJob(ctx context.Context, in CreateAuditRecordInput) (Audit, error)
	GetAudit(ctx context.Context, projectID, auditID uuid.UUID) (Audit, error)
	ResolveAuditProjectID(ctx context.Context, auditID uuid.UUID) (uuid.UUID, error)
	UpdateProbeResult(ctx context.Context, auditID uuid.UUID, startURL string, cfg AuditConfig, nextPhase AuditPhase) error
	SaveDiscoveryAndSeedFrontier(ctx context.Context, in SeedFrontierInput) (int, error)
	SaveThrottleState(ctx context.Context, auditID uuid.UUID, state CrawlThrottleState) error
	UpdatePhaseAndProgress(ctx context.Context, auditID uuid.UUID, phase AuditPhase, pagesCrawled, pagesTotal, lhTotal, lhCompleted, lhFailed int) error
	ClaimChunk(ctx context.Context, auditID uuid.UUID, chunkNo, limit, pagesLeft int) (ClaimedChunk, error)
	RecordBatch(ctx context.Context, auditID uuid.UUID, in RecordBatchInput) (FrontierStats, error)
	ReleaseLeasedURLs(ctx context.Context, auditID uuid.UUID, urls []string) error
	GetFrontierStats(ctx context.Context, auditID uuid.UUID) (FrontierStats, error)
	LoadFinalizeInputs(ctx context.Context, auditID uuid.UUID) ([]SlimPage, []AuditPageLinkRow, map[string]bool, error)
	InsertIssuesBatch(ctx context.Context, issues []AuditIssue) error
	CompleteAuditAndPurgeTemp(ctx context.Context, auditID uuid.UUID, pagesCrawled int) (bool, error)
	FailAudit(ctx context.Context, auditID uuid.UUID, errCode AuditErrorCode, detail, failedPhase string) error
	CancelAuditAndPurgeTemp(ctx context.Context, projectID, auditID uuid.UUID) (Audit, error)
	DeleteAudit(ctx context.Context, projectID, auditID uuid.UUID) ([]string, error)
	ListAudits(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]AuditListItem, int, error)
	GetSummary(ctx context.Context, projectID, auditID uuid.UUID) (AuditSummary, error)
	ListPages(ctx context.Context, projectID, auditID uuid.UUID, filter PageFilter) ([]AuditPageRow, int, error)
	GetPageByID(ctx context.Context, projectID, auditID uuid.UUID, pageID string) (AuditPage, []AuditIssue, []AuditLighthouseResult, error)
	QueryLivePageLinks(ctx context.Context, auditID uuid.UUID, pageID, pageURL string, limit int) (inlinks []string, outlinks []string, hasRows bool, err error)
	ListIssues(ctx context.Context, projectID, auditID uuid.UUID, filter IssueFilter) ([]AuditIssue, int, error)
	GetLighthouse(ctx context.Context, projectID, auditID uuid.UUID, filter LighthouseFilter) ([]AuditLighthouseResult, error)

	// Crawler credentials (public.crawler_credentials; ciphertext only).
	UpsertCrawlerCredential(ctx context.Context, cred StoredCrawlerCredential) (StoredCrawlerCredential, error)
	ListCrawlerCredentials(ctx context.Context, projectID uuid.UUID) ([]CrawlerCredentialSummary, error)
	GetCrawlerCredentialByHost(ctx context.Context, projectID uuid.UUID, host string) (StoredCrawlerCredential, error)
	DeleteCrawlerCredential(ctx context.Context, projectID, credentialID uuid.UUID) error

	// Phase 3 Lighthouse persistence (writes are no-ops once the audit leaves "running").
	ListLighthouseCandidates(ctx context.Context, auditID uuid.UUID) ([]LighthouseCandidatePage, error)
	UpsertLighthouseResult(ctx context.Context, res AuditLighthouseResult) error
	UpdateLighthouseProgress(ctx context.Context, auditID uuid.UUID, lhTotal, lhCompleted, lhFailed int) error
	GetLighthouseResultByID(ctx context.Context, projectID, auditID uuid.UUID, resultID string) (AuditLighthouseResult, error)
}
