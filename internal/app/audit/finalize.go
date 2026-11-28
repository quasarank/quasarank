package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	// BrokenLinkIssueCap bounds broken-internal-link issues persisted per audit.
	BrokenLinkIssueCap = 2000
	// DefaultMaxLinksPerPage bounds inlinks and outlinks cached per page for Page Inspector.
	DefaultMaxLinksPerPage = 50
	// AuditLinksCacheNamespace is the filecache namespace storing post-finalize page links.
	AuditLinksCacheNamespace = "audit_links"
	// AuditLinksCacheSchemaVersion is the filecache envelope schema version for audit_links.
	AuditLinksCacheSchemaVersion = 1
	// AuditLinksCacheTTL is the 30-day retention window for cached audit_links snapshots.
	AuditLinksCacheTTL = 30 * 24 * time.Hour
	// AuditSnippetsCacheNamespace stores optional <=32 KiB HTML snippets for audit.page_analyzer_ext.
	AuditSnippetsCacheNamespace = "audit_snippets"
	// AuditSnippetsCacheSchemaVersion is the filecache schema version for audit_snippets.
	AuditSnippetsCacheSchemaVersion = 1
	// EventAuditProgress is the canonical SSE event name for live site audit progress.
	EventAuditProgress = "audit.progress"

	duplicateGroupSample = 3
)

// AuditHTMLSnippet carries an optional bounded (<= 32 KiB) HTML snippet and
// HTTP headers cached during Phase 2 when audit.page_analyzer_ext is enabled.
type AuditHTMLSnippet struct {
	HTMLSnippet string            `json:"html_snippet"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// AuditRecentPage summarizes one recently crawled page inside an audit.progress SSE payload.
type AuditRecentPage struct {
	URL        string            `json:"url"`
	StatusCode *int              `json:"statusCode"`
	Title      *string           `json:"title"`
	FetchClass domain.FetchClass `json:"fetchClass"`
	CrawledAt  time.Time         `json:"crawledAt"`
}

// AuditProgressEvent is the canonical SSE payload published as "audit.progress" (Spec §7.2).
type AuditProgressEvent struct {
	AuditID             uuid.UUID              `json:"auditId"`
	ProjectID           uuid.UUID              `json:"projectId"`
	JobID               *uuid.UUID             `json:"jobId"`
	Status              domain.AuditStatus     `json:"status"`
	CurrentPhase        domain.AuditPhase      `json:"currentPhase"`
	PagesCrawled        int                    `json:"pagesCrawled"`
	PagesTotal          int                    `json:"pagesTotal"`
	LighthouseCompleted int                    `json:"lighthouseCompleted"`
	LighthouseFailed    int                    `json:"lighthouseFailed"`
	LighthouseTotal     int                    `json:"lighthouseTotal"`
	RecentPages         []AuditRecentPage      `json:"recentPages"`
	CooldownUntil       *time.Time             `json:"cooldownUntil"`
	ErrorCode           *domain.AuditErrorCode `json:"errorCode"`
	Timestamp           time.Time              `json:"timestamp"`
}

// FinalizeInput holds all dependencies and crawl context needed by Phase 4 finalization.
type FinalizeInput struct {
	AuditID        uuid.UUID
	ProjectID      uuid.UUID
	JobID          *uuid.UUID
	StartURL       string
	Config         domain.AuditConfig
	PagesCrawled   int
	CrawlCompleted bool
	StopIssueType  string
	StopDetails    map[string]any
	Repo           domain.AuditRepository
	Cache          *filecache.Store
	Registry       *provider.Registry
	Broker         jobs.EventPublisher
	ProjectDomain  string
	ProjectLocale  string
	Logger         *slog.Logger
}

// FindDuplicates detects duplicate titles, meta descriptions, and normalized body
// content across eligible 2xx OK indexable non-canonicalized non-shell pages.
func FindDuplicates(pages []domain.SlimPage, shellPageIDs map[string]bool) []DetectedIssue {
	candidates := make([]domain.SlimPage, 0, len(pages))
	for _, p := range pages {
		if shellPageIDs[p.ID] {
			continue
		}
		if !isDuplicateCandidate(p) {
			continue
		}
		candidates = append(candidates, p)
	}

	issues := make([]DetectedIssue, 0)
	emitGroups := func(issueType string, keyOf func(domain.SlimPage) string) {
		groups := make(map[string][]domain.SlimPage)
		order := make([]string, 0)
		for _, p := range candidates {
			key := keyOf(p)
			if key == "" {
				continue
			}
			if _, exists := groups[key]; !exists {
				order = append(order, key)
			}
			groups[key] = append(groups[key], p)
		}
		sev := ruleSeverity(issueType)
		for _, key := range order {
			group := groups[key]
			if len(group) < 2 {
				continue
			}
			for _, p := range group {
				otherURLs := make([]string, 0, min(len(group)-1, duplicateGroupSample))
				for _, other := range group {
					if other.ID == p.ID {
						continue
					}
					otherURLs = append(otherURLs, other.URL)
					if len(otherURLs) >= duplicateGroupSample {
						break
					}
				}
				pageID := p.ID
				issues = append(issues, DetectedIssue{
					IssueType: issueType,
					Severity:  sev,
					PageID:    &pageID,
					PageURL:   p.URL,
					Details: map[string]any{
						"groupSize": len(group),
						"otherUrls": otherURLs,
					},
				})
			}
		}
	}

	emitGroups("duplicate-title", func(p domain.SlimPage) string {
		return derefString(p.Title)
	})
	emitGroups("duplicate-meta-description", func(p domain.SlimPage) string {
		return derefString(p.MetaDescription)
	})
	emitGroups("duplicate-content", func(p domain.SlimPage) string {
		if p.WordCount <= 0 {
			return ""
		}
		return derefString(p.ContentHash)
	})

	return issues
}

func isOK2xxPage(p domain.SlimPage) bool {
	return p.FetchClass == domain.FetchClassOK &&
		p.StatusCode != nil &&
		*p.StatusCode >= 200 &&
		*p.StatusCode < 300
}

func isDuplicateCandidate(p domain.SlimPage) bool {
	if !isOK2xxPage(p) || !p.IsIndexable {
		return false
	}
	effectiveCanonical := derefString(p.CanonicalURL)
	if effectiveCanonical == "" {
		effectiveCanonical = derefString(p.HeaderCanonicalURL)
	}
	return effectiveCanonical == "" || effectiveCanonical == p.URL
}

// FindRedirectChainsAndLoops detects multi-hop redirect chains (2+ consecutive 3xx hops)
// and redirect loops (both tailed and headless cycles).
func FindRedirectChainsAndLoops(pages []domain.SlimPage) []DetectedIssue {
	redirects := make(map[string]domain.SlimPage)
	redirectOrder := make([]string, 0)
	redirectTargets := make(map[string]bool)

	for _, p := range pages {
		target := derefString(p.RedirectURL)
		if p.StatusCode != nil && *p.StatusCode >= 300 && *p.StatusCode < 400 && target != "" {
			if _, exists := redirects[p.URL]; !exists {
				redirectOrder = append(redirectOrder, p.URL)
			}
			redirects[p.URL] = p
			redirectTargets[target] = true
		}
	}

	issues := make([]DetectedIssue, 0)
	walked := make(map[string]bool, len(redirects))

	// Walk from chain heads (redirects nothing else redirects to) so a chain emits once.
	for _, u := range redirectOrder {
		if redirectTargets[u] {
			continue
		}
		head := redirects[u]
		hops := []string{u}
		seen := map[string]bool{u: true}
		walked[u] = true
		current := derefString(head.RedirectURL)
		isLoop := false

		for current != "" {
			if seen[current] {
				isLoop = true
				hops = append(hops, current)
				break
			}
			hops = append(hops, current)
			seen[current] = true
			if nextPage, ok := redirects[current]; ok {
				walked[current] = true
				current = derefString(nextPage.RedirectURL)
			} else {
				current = ""
			}
		}

		headID := head.ID
		if isLoop {
			issues = append(issues, DetectedIssue{
				IssueType: "redirect-loop",
				Severity:  ruleSeverity("redirect-loop"),
				PageID:    &headID,
				PageURL:   u,
				Details:   map[string]any{"hops": hops},
			})
		} else if len(hops) > 2 {
			issues = append(issues, DetectedIssue{
				IssueType: "redirect-chain",
				Severity:  ruleSeverity("redirect-chain"),
				PageID:    &headID,
				PageURL:   u,
				Details: map[string]any{
					"hops":     hops,
					"finalUrl": hops[len(hops)-1],
				},
			})
		}
	}

	// Walk unvisited headless cycles (e.g. A <-> B or A -> A); emit one loop per cycle.
	for _, u := range redirectOrder {
		if walked[u] {
			continue
		}
		page := redirects[u]
		cycle := make([]string, 0)
		current := u
		for current != "" && !walked[current] {
			walked[current] = true
			cycle = append(cycle, current)
			if nextPage, ok := redirects[current]; ok {
				current = derefString(nextPage.RedirectURL)
			} else {
				current = ""
			}
		}
		hops := append(cycle, u)
		pageID := page.ID
		issues = append(issues, DetectedIssue{
			IssueType: "redirect-loop",
			Severity:  ruleSeverity("redirect-loop"),
			PageID:    &pageID,
			PageURL:   u,
			Details:   map[string]any{"hops": hops},
		})
	}

	return issues
}

type brokenLinkCandidate struct {
	sourcePageID string
	sourceURL    string
	targetURL    string
	targetStatus int
}

// FindBrokenInternalLinks flags crawled internal link targets whose persisted
// fetch_class == "ok" and status_code >= 400 (excluding WAF-blocked and uncrawled targets),
// deduplicated by (sourcePageID, targetURL), sorted deterministically, and capped at 2,000.
func FindBrokenInternalLinks(pages []domain.SlimPage, links []domain.AuditPageLinkRow) []DetectedIssue {
	pagesByURL := make(map[string]domain.SlimPage, len(pages))
	for _, p := range pages {
		pagesByURL[p.URL] = p
	}

	type edgeKey struct {
		sourcePageID string
		targetURL    string
	}
	seen := make(map[edgeKey]struct{})
	candidates := make([]brokenLinkCandidate, 0)

	for _, row := range links {
		for _, targetURL := range row.Targets {
			target, ok := pagesByURL[targetURL]
			if !ok {
				continue
			}
			if target.FetchClass != domain.FetchClassOK || target.StatusCode == nil || *target.StatusCode < 400 {
				continue
			}
			key := edgeKey{sourcePageID: row.PageID, targetURL: targetURL}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			candidates = append(candidates, brokenLinkCandidate{
				sourcePageID: row.PageID,
				sourceURL:    row.URL,
				targetURL:    targetURL,
				targetStatus: *target.StatusCode,
			})
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].sourcePageID != candidates[j].sourcePageID {
			return candidates[i].sourcePageID < candidates[j].sourcePageID
		}
		return candidates[i].targetURL < candidates[j].targetURL
	})

	if len(candidates) > BrokenLinkIssueCap {
		candidates = candidates[:BrokenLinkIssueCap]
	}

	sev := ruleSeverity("broken-internal-link")
	issues := make([]DetectedIssue, 0, len(candidates))
	for _, c := range candidates {
		srcID := c.sourcePageID
		issues = append(issues, DetectedIssue{
			IssueType: "broken-internal-link",
			Severity:  sev,
			PageID:    &srcID,
			PageURL:   c.sourceURL,
			DedupeKey: c.targetURL,
			Details: map[string]any{
				"targetUrl":    c.targetURL,
				"targetStatus": c.targetStatus,
			},
		})
	}
	return issues
}

// FindOrphanPages detects live 2xx OK pages (excluding normalizedStartURL) with
// zero non-self inbound links and zero inbound redirects.
func FindOrphanPages(pages []domain.SlimPage, links []domain.AuditPageLinkRow, normalizedStartURL string) []DetectedIssue {
	inbound := make(map[string]bool)
	for _, row := range links {
		for _, targetURL := range row.Targets {
			if targetURL != "" && targetURL != row.URL {
				inbound[targetURL] = true
			}
		}
	}

	redirectTargets := make(map[string]bool)
	for _, p := range pages {
		if target := derefString(p.RedirectURL); target != "" {
			redirectTargets[target] = true
		}
	}

	sev := ruleSeverity("orphan-page")
	issues := make([]DetectedIssue, 0)
	for _, p := range pages {
		if !isOK2xxPage(p) {
			continue
		}
		if p.URL == normalizedStartURL {
			continue
		}
		if inbound[p.URL] || redirectTargets[p.URL] {
			continue
		}
		pageID := p.ID
		issues = append(issues, DetectedIssue{
			IssueType: "orphan-page",
			Severity:  sev,
			PageID:    &pageID,
			PageURL:   p.URL,
		})
	}
	return issues
}

// BuildLinkInspectorSnapshot builds a bounded per-page inlink/outlink snapshot
// (maxPerPage each) suitable for 30-day filecache persistence before purging audit_page_links.
func BuildLinkInspectorSnapshot(pages []domain.SlimPage, links []domain.AuditPageLinkRow, maxPerPage int) domain.AuditLinksSnapshot {
	if maxPerPage <= 0 {
		maxPerPage = DefaultMaxLinksPerPage
	}

	var auditID uuid.UUID
	if len(links) > 0 {
		auditID = links[0].AuditID
	}

	pageIDByURL := make(map[string]string, len(pages))
	outlinksByID := make(map[string][]string, len(pages))
	inlinkSetsByID := make(map[string]map[string]struct{}, len(pages))
	for _, p := range pages {
		pageIDByURL[p.URL] = p.ID
	}

	for _, row := range links {
		if row.PageID == "" {
			continue
		}
		seenTarget := make(map[string]struct{}, len(row.Targets))
		out := make([]string, 0, min(len(row.Targets), maxPerPage))
		for _, targetURL := range row.Targets {
			if targetURL == "" {
				continue
			}
			if _, dup := seenTarget[targetURL]; dup {
				continue
			}
			seenTarget[targetURL] = struct{}{}
			if len(out) < maxPerPage {
				out = append(out, targetURL)
			}
			if targetURL != row.URL && row.URL != "" {
				if targetPageID, ok := pageIDByURL[targetURL]; ok {
					set := inlinkSetsByID[targetPageID]
					if set == nil {
						set = make(map[string]struct{})
						inlinkSetsByID[targetPageID] = set
					}
					set[row.URL] = struct{}{}
				}
			}
		}
		outlinksByID[row.PageID] = out
	}

	snapPages := make(map[string]domain.PageLinksEntry, len(pages))
	for _, p := range pages {
		out := outlinksByID[p.ID]
		if out == nil {
			out = []string{}
		}
		inSet := inlinkSetsByID[p.ID]
		in := make([]string, 0, min(len(inSet), maxPerPage))
		if len(inSet) > 0 {
			sorted := make([]string, 0, len(inSet))
			for srcURL := range inSet {
				sorted = append(sorted, srcURL)
			}
			sort.Strings(sorted)
			if len(sorted) > maxPerPage {
				sorted = sorted[:maxPerPage]
			}
			in = sorted
		}
		snapPages[p.ID] = domain.PageLinksEntry{
			Inlinks:  in,
			Outlinks: out,
		}
	}

	// Preserve link rows whose page ID may not be in slim pages defensively.
	for pageID, out := range outlinksByID {
		if _, exists := snapPages[pageID]; !exists {
			snapPages[pageID] = domain.PageLinksEntry{
				Inlinks:  []string{},
				Outlinks: out,
			}
		}
	}

	return domain.AuditLinksSnapshot{
		AuditID: auditID,
		Pages:   snapPages,
	}
}

// RunFinalizePhase executes Phase 4: sets current_phase='finalizing', enforces
// the integrity guard, runs all cross-page graph checks, optionally invokes
// audit.page_analyzer_ext, caches bounded audit_links, batch-inserts issues,
// atomically completes the audit while purging transient tables, and emits the
// terminal audit.progress SSE event when completion succeeds.
func RunFinalizePhase(ctx context.Context, in FinalizeInput) error {
	if in.Repo == nil {
		return errors.New("audit finalize: repository is required")
	}
	logger := in.Logger
	if logger == nil {
		logger = slog.Default()
	}

	pagesTotal := in.PagesCrawled
	lhTotal, lhCompleted, lhFailed := 0, 0, 0
	if in.ProjectID != uuid.Nil {
		if cur, err := in.Repo.GetAudit(ctx, in.ProjectID, in.AuditID); err == nil {
			if cur.Status.IsTerminal() {
				return nil
			}
			lhTotal = cur.LighthouseTotal
			lhCompleted = cur.LighthouseCompleted
			lhFailed = cur.LighthouseFailed
			if cur.PagesTotal > pagesTotal {
				pagesTotal = cur.PagesTotal
			}
		}
	}

	if err := in.Repo.UpdatePhaseAndProgress(
		ctx,
		in.AuditID,
		domain.AuditPhaseFinalizing,
		in.PagesCrawled,
		pagesTotal,
		lhTotal,
		lhCompleted,
		lhFailed,
	); err != nil {
		return fmt.Errorf("audit finalize: update phase to finalizing: %w", err)
	}

	pages, links, shellPageIDs, err := in.Repo.LoadFinalizeInputs(ctx, in.AuditID)
	if err != nil {
		return fmt.Errorf("audit finalize: load finalize inputs: %w", err)
	}

	// Spec §4.6.1 integrity guard: fail audit when pagesCrawled > 0 but 0 rows persisted.
	if in.PagesCrawled > 0 && len(pages) == 0 {
		detail := fmt.Sprintf("integrity guard: pages_crawled=%d but 0 audit_pages rows persisted", in.PagesCrawled)
		if failErr := in.Repo.FailAudit(ctx, in.AuditID, domain.AuditErrorDBError, detail, string(domain.AuditPhaseFinalizing)); failErr != nil {
			logger.Error("audit finalize: FailAudit failed after integrity guard violation", "audit_id", in.AuditID, "err", failErr)
		}
		return fmt.Errorf("audit finalize: %s", detail)
	}

	normalizedStartURL, ok := NormalizeURL(in.StartURL, "", false)
	if !ok {
		normalizedStartURL = in.StartURL
	}

	issues := make([]DetectedIssue, 0)
	issues = append(issues, FindDuplicates(pages, shellPageIDs)...)
	issues = append(issues, FindRedirectChainsAndLoops(pages)...)
	issues = append(issues, FindBrokenInternalLinks(pages, links)...)

	stopType := strings.TrimSpace(in.StopIssueType)
	if in.CrawlCompleted && stopType == "" && len(shellPageIDs) == 0 && len(in.Config.ExcludePaths) == 0 {
		issues = append(issues, FindOrphanPages(pages, links, normalizedStartURL)...)
	}

	if stopType != "" {
		issues = append(issues, DetectedIssue{
			IssueType: stopType,
			Severity:  ruleSeverity(stopType),
			PageID:    nil,
			PageURL:   normalizedStartURL,
			Details:   in.StopDetails,
		})
	}

	// Spec §4.6.4: optional audit.page_analyzer_ext slot invocation.
	if in.Registry != nil && in.Registry.StatusSnapshot()[domain.CapAuditPageAnalyzerExt] != config.ModeStub {
		extIssues, extErr := runExtPageAnalyzer(ctx, in, pages, logger)
		if extErr != nil {
			return extErr
		}
		issues = append(issues, extIssues...)
	}

	// Spec §4.6.5: cache bounded Link Inspector snapshot before purging audit_page_links.
	if in.Cache != nil {
		snapshot := BuildLinkInspectorSnapshot(pages, links, DefaultMaxLinksPerPage)
		snapshot.AuditID = in.AuditID
		if err := in.Cache.Set(
			AuditLinksCacheNamespace,
			in.AuditID.String(),
			AuditLinksCacheSchemaVersion,
			AuditLinksCacheTTL,
			snapshot,
		); err != nil {
			return fmt.Errorf("audit finalize: store audit_links cache snapshot: %w", err)
		}
	}

	auditIssues, err := ToAuditIssues(in.AuditID, issues)
	if err != nil {
		return fmt.Errorf("audit finalize: convert issues: %w", err)
	}
	if len(auditIssues) > 0 {
		if err := in.Repo.InsertIssuesBatch(ctx, auditIssues); err != nil {
			return fmt.Errorf("audit finalize: insert issues batch: %w", err)
		}
	}

	finalPagesCrawled := in.PagesCrawled
	if finalPagesCrawled <= 0 && len(pages) > 0 {
		finalPagesCrawled = len(pages)
	}

	completed, err := in.Repo.CompleteAuditAndPurgeTemp(ctx, in.AuditID, finalPagesCrawled)
	if err != nil {
		return fmt.Errorf("audit finalize: complete audit and purge temp tables: %w", err)
	}

	if completed && in.Broker != nil {
		in.Broker.Publish(EventAuditProgress, AuditProgressEvent{
			AuditID:             in.AuditID,
			ProjectID:           in.ProjectID,
			JobID:               in.JobID,
			Status:              domain.AuditStatusCompleted,
			CurrentPhase:        domain.AuditPhaseCompleted,
			PagesCrawled:        finalPagesCrawled,
			PagesTotal:          finalPagesCrawled,
			LighthouseCompleted: lhCompleted,
			LighthouseFailed:    lhFailed,
			LighthouseTotal:     lhTotal,
			RecentPages:         []AuditRecentPage{},
			CooldownUntil:       nil,
			ErrorCode:           nil,
			Timestamp:           time.Now().UTC(),
		})
	}

	return nil
}

func runExtPageAnalyzer(
	ctx context.Context,
	in FinalizeInput,
	pages []domain.SlimPage,
	logger *slog.Logger,
) ([]DetectedIssue, error) {
	analyzer := in.Registry.AuditExtAnalyzer()
	if analyzer == nil {
		return nil, nil
	}

	issues := make([]DetectedIssue, 0)
	for _, p := range pages {
		if !isOK2xxPage(p) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		snippet, headers := readCachedHTMLSnippet(in.Cache, in.AuditID, p.ID)
		req := domain.AuditExtAnalyzeRequest{
			ProjectContext: domain.ProjectContextMeta{
				Domain: in.ProjectDomain,
				Locale: in.ProjectLocale,
			},
			Payload: domain.AuditExtPayload{
				URL:         p.URL,
				StatusCode:  *p.StatusCode,
				HTMLSnippet: snippet,
				Headers:     headers,
			},
		}

		resp, err := analyzer.Analyze(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			logger.Warn("audit finalize: audit.page_analyzer_ext failed for page", "audit_id", in.AuditID, "url", p.URL, "err", err)
			continue
		}
		if resp.Status == domain.StatusNotConfigured {
			continue
		}
		if resp.Status != "" && resp.Status != domain.StatusOK {
			logger.Warn("audit finalize: audit.page_analyzer_ext returned non-ok status", "audit_id", in.AuditID, "url", p.URL, "status", resp.Status)
			continue
		}

		for _, extIss := range resp.Result.Issues {
			code := strings.TrimSpace(postgres.SanitizeNUL(extIss.Code))
			if code == "" {
				continue
			}
			sev := domain.IssueSeverity(strings.ToLower(strings.TrimSpace(extIss.Severity)))
			if !sev.IsValid() {
				sev = domain.IssueSeverityInfo
			}
			msg := postgres.SanitizeNUL(extIss.Message)
			pageID := p.ID
			issues = append(issues, DetectedIssue{
				IssueType: code,
				Severity:  sev,
				PageID:    &pageID,
				PageURL:   p.URL,
				DedupeKey: msg,
				Details: map[string]any{
					"message":          msg,
					"provider_version": resp.Meta.ProviderVersion,
					"degraded":         resp.Meta.Degraded,
				},
			})
		}
	}

	return issues, nil
}

func readCachedHTMLSnippet(cache *filecache.Store, auditID uuid.UUID, pageID string) (string, map[string]string) {
	if cache == nil || pageID == "" {
		return "", nil
	}
	key := fmt.Sprintf("%s/%s", auditID.String(), pageID)
	var raw json.RawMessage
	ok, err := cache.Get(AuditSnippetsCacheNamespace, key, AuditSnippetsCacheSchemaVersion, &raw)
	if err != nil || !ok {
		return "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}

	var (
		snippet string
		headers map[string]string
	)
	if trimmed[0] == '"' {
		if err := json.Unmarshal(trimmed, &snippet); err != nil {
			return "", nil
		}
	} else {
		var obj AuditHTMLSnippet
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return "", nil
		}
		snippet = obj.HTMLSnippet
		headers = obj.Headers
	}

	snippet = boundUTF8Bytes(postgres.SanitizeNUL(snippet), MaxExtHTMLSnippetBytes)
	return snippet, headers
}

func boundUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
