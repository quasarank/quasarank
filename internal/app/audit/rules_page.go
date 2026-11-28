package audit

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// TitleMaxChars is the upper rune threshold before title-too-long fires.
	TitleMaxChars = 60
	// TitleMinChars is the lower rune threshold below which title-too-short fires.
	TitleMinChars = 10
	// MetaDescriptionMaxChars is the upper rune threshold before meta-description-too-long fires.
	MetaDescriptionMaxChars = 160
	// MetaDescriptionMinChars is the lower rune threshold below which meta-description-too-short fires.
	MetaDescriptionMinChars = 70
	// ThinContentWords is the minimum segmented word count for indexable HTML pages.
	ThinContentWords = 150
	// SlowResponseMs is the response time threshold above which slow-response fires.
	SlowResponseMs = 1500
	// DeepPageDepth is the minimum click depth at which deep-page fires.
	DeepPageDepth = 5
	// MaxFlaggedTextChars caps offending title/description excerpts stored in issue details.
	MaxFlaggedTextChars = 100
)

// DetectedIssue represents a rule violation emitted by either per-page reporters
// (Phase 2) or cross-page/extended analyzers (Phase 4).
type DetectedIssue struct {
	IssueType string
	Severity  domain.IssueSeverity
	PageID    *string
	PageURL   string
	DedupeKey string
	Details   map[string]any
}

// RunPageReporters evaluates all per-page SEO rules in the exact 11-step
// short-circuit sequence specified by Spec §6.1 and §6.2.
func RunPageReporters(page CrawledPageResult) []DetectedIssue {
	issues := make([]DetectedIssue, 0)
	report := func(issueType string, details map[string]any) {
		sev := ruleSeverity(issueType)
		var pageIDPtr *string
		if page.ID != "" {
			id := page.ID
			pageIDPtr = &id
		}
		issues = append(issues, DetectedIssue{
			IssueType: issueType,
			Severity:  sev,
			PageID:    pageIDPtr,
			PageURL:   page.URL,
			Details:   details,
		})
	}

	// Step 1: blocked short-circuits all other checks.
	if page.FetchClass == domain.FetchClassBlocked {
		report("blocked-page", map[string]any{"statusCode": page.StatusCode})
		return issues
	}
	// Step 2: rate_limited short-circuits all other checks.
	if page.FetchClass == domain.FetchClassRateLimited {
		report("rate-limited-page", map[string]any{"statusCode": page.StatusCode})
		return issues
	}
	// Step 3: transport/network error emits nothing.
	if page.FetchClass == domain.FetchClassError {
		return issues
	}

	// Step 4: 5xx server error short-circuits content rules.
	if page.StatusCode >= 500 {
		report("server-error", map[string]any{"statusCode": page.StatusCode})
		return issues
	}
	// Step 5: 4xx client error short-circuits content rules.
	if page.StatusCode >= 400 {
		report("broken-page", map[string]any{"statusCode": page.StatusCode})
		return issues
	}
	// Step 6: 3xx redirects are evaluated for chains/loops in Phase 4.
	if page.StatusCode >= 300 {
		return issues
	}

	// Step 7: slow response runs even for non-HTML 2xx resources.
	if page.ResponseTimeMs > SlowResponseMs {
		report("slow-response", map[string]any{"responseTimeMs": page.ResponseTimeMs})
	}

	// Step 8: non-HTML 2xx resources skip all HTML metadata and content checks.
	if !page.IsHTML {
		return issues
	}

	// Step 9: indexability, canonical signals, and click depth.
	if !page.IsIndexable {
		report("noindex-page", map[string]any{
			"robotsMeta": page.RobotsMeta,
			"xRobotsTag": page.XRobotsTag,
		})
	}

	htmlCanon := derefString(page.CanonicalURL)
	headerCanon := derefString(page.HeaderCanonicalURL)
	if htmlCanon != "" && headerCanon != "" && htmlCanon != headerCanon {
		report("canonical-conflict", map[string]any{
			"htmlCanonical":   htmlCanon,
			"headerCanonical": headerCanon,
		})
	}
	effectiveCanonical := htmlCanon
	if effectiveCanonical == "" {
		effectiveCanonical = headerCanon
	}
	if effectiveCanonical != "" && effectiveCanonical != page.URL {
		report("canonicalized-page", map[string]any{
			"canonicalUrl": effectiveCanonical,
		})
	}

	if page.CrawlDepth != nil && *page.CrawlDepth >= DeepPageDepth {
		report("deep-page", map[string]any{
			"crawlDepth": *page.CrawlDepth,
		})
	}

	// Step 10: unrendered JS app shell short-circuits all 12 head/content/link rules.
	if page.JavascriptShell {
		report("javascript-rendering-suspected", map[string]any{
			"wordCount": page.WordCount,
		})
		return issues
	}

	// Step 11: titles, meta descriptions, headings, content quality, and structure.
	titleLen := utf8.RuneCountInString(page.Title)
	switch {
	case titleLen == 0:
		report("missing-title", nil)
	case titleLen > TitleMaxChars:
		report("title-too-long", map[string]any{
			"length": titleLen,
			"max":    TitleMaxChars,
			"title":  truncateFlaggedText(page.Title),
		})
	case titleLen < TitleMinChars:
		report("title-too-short", map[string]any{
			"length": titleLen,
			"min":    TitleMinChars,
			"title":  page.Title,
		})
	}

	descLen := utf8.RuneCountInString(page.MetaDescription)
	switch {
	case descLen == 0:
		report("missing-meta-description", nil)
	case descLen > MetaDescriptionMaxChars:
		report("meta-description-too-long", map[string]any{
			"length":      descLen,
			"max":         MetaDescriptionMaxChars,
			"description": truncateFlaggedText(page.MetaDescription),
		})
	case descLen < MetaDescriptionMinChars:
		report("meta-description-too-short", map[string]any{
			"length":      descLen,
			"min":         MetaDescriptionMinChars,
			"description": page.MetaDescription,
		})
	}

	switch {
	case page.H1Count == 0:
		report("missing-h1", nil)
	case page.H1Count > 1:
		report("multiple-h1", map[string]any{"h1Count": page.H1Count})
	}
	if hasHeadingLevelSkip(page.HeadingOrder) {
		report("heading-order-skip", nil)
	}

	if page.IsIndexable && page.WordCount < ThinContentWords {
		report("thin-content", map[string]any{"wordCount": page.WordCount})
	}
	if page.ImagesMissingAlt > 0 {
		report("images-missing-alt", map[string]any{
			"imagesMissingAlt": page.ImagesMissingAlt,
			"imagesTotal":      page.ImagesTotal,
		})
	}

	if page.IsIndexable && len(page.Links) == 0 {
		report("no-outgoing-links", nil)
	}

	return issues
}

// ToAuditIssue converts one DetectedIssue into an idempotent persisted domain.AuditIssue
// with deterministic SHA-256 primary key ID.
func ToAuditIssue(auditID uuid.UUID, iss DetectedIssue) (domain.AuditIssue, error) {
	cleanURL := postgres.SanitizeNUL(iss.PageURL)
	cleanType := postgres.SanitizeNUL(iss.IssueType)
	cleanDedupe := postgres.SanitizeNUL(iss.DedupeKey)

	sev := iss.Severity
	if !sev.IsValid() {
		sev = ruleSeverity(cleanType)
	}

	var detailsJSON json.RawMessage
	if iss.Details != nil {
		raw, err := json.Marshal(iss.Details)
		if err != nil {
			return domain.AuditIssue{}, fmt.Errorf("audit rules: marshal details for %s: %w", cleanType, err)
		}
		detailsJSON = json.RawMessage(postgres.SanitizeNULJSON(raw))
	}

	return domain.AuditIssue{
		ID:          domain.DeterministicAuditRowID(auditID.String(), cleanURL, cleanType, cleanDedupe),
		AuditID:     auditID,
		PageID:      sanitizeOptionalPtr(iss.PageID),
		PageURL:     cleanURL,
		IssueType:   cleanType,
		Severity:    sev,
		DetailsJSON: detailsJSON,
	}, nil
}

// ToAuditIssues converts a slice of DetectedIssues into domain.AuditIssues.
func ToAuditIssues(auditID uuid.UUID, issues []DetectedIssue) ([]domain.AuditIssue, error) {
	out := make([]domain.AuditIssue, 0, len(issues))
	for _, iss := range issues {
		converted, err := ToAuditIssue(auditID, iss)
		if err != nil {
			return nil, err
		}
		out = append(out, converted)
	}
	return out, nil
}

func truncateFlaggedText(text string) string {
	runes := []rune(text)
	if len(runes) <= MaxFlaggedTextChars {
		return text
	}
	return string(runes[:MaxFlaggedTextChars]) + "\u2026"
}

func hasHeadingLevelSkip(headingOrder []int) bool {
	for i := 1; i < len(headingOrder); i++ {
		if headingOrder[i] > headingOrder[i-1]+1 {
			return true
		}
	}
	return false
}

func ruleSeverity(issueType string) domain.IssueSeverity {
	if spec, ok := domain.LookupAuditRule(issueType); ok {
		return spec.Severity
	}
	return domain.IssueSeverityInfo
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
