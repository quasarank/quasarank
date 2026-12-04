package mcptransport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// AuditToolDeps are the services behind the Group 9 site_audit tools. Nil
// services are allowed for listing; handlers require a non-nil Audits.
type AuditToolDeps struct {
	Audits *audit.Service
}

const auditGroup = "site_audit"

// Bounds from spec 3.2 for the site-audit MCP tool schemas.
const (
	maxAuditURLRunes       = 2048
	maxURLContainsRunes    = 200
	maxAuditRowsPerPage    = 1000
	defaultAuditRowsLimit  = 100
	listSiteAuditsLimit    = 100
	issueSampleSize        = 5
	lighthouseDeviceMobile = "mobile"
)

var (
	issueSeverities   = []string{string(domain.IssueSeverityCritical), string(domain.IssueSeverityWarning), string(domain.IssueSeverityInfo)}
	pageFetchClasses  = []string{string(domain.FetchClassOK), string(domain.FetchClassBlocked), string(domain.FetchClassRateLimited), string(domain.FetchClassError)}
	pageSortFields    = []string{"url", "statusCode", "title", "h1Count", "wordCount", "images", "responseTimeMs"}
	sortOrders        = []string{"asc", "desc"}
	lighthouseDevices = []string{"mobile", "desktop"}
	severityRank      = map[string]int{"critical": 0, "warning": 1, "info": 2}
)

// auditRuleCodes returns the 33 canonical rule codes in catalog order.
func auditRuleCodes() []string {
	rules := domain.AllAuditRules()
	codes := make([]string, 0, len(rules))
	for _, r := range rules {
		codes = append(codes, r.Code)
	}
	return codes
}

// AuditTools returns the Group 9 site_audit tool definitions. Constructing
// and listing them never dereferences deps or projects.
func AuditTools(deps AuditToolDeps, projects *projects.Service) []ToolDefinition {
	lookup := projectLookup(projects)
	return []ToolDefinition{
		runSiteAuditTool(deps, lookup),
		listSiteAuditsTool(deps, lookup),
		deleteSiteAuditTool(deps),
		getAuditStatusTool(deps),
		getAuditIssuesTool(deps),
		getAuditPagesTool(deps),
		getAuditLighthouseTool(deps),
	}
}

// ---------------------------------------------------------------------------
// Shared helpers.

func baseURL(ctx context.Context) string { return strings.TrimRight(CallerFrom(ctx).BaseURL, "/") }

func auditListURL(ctx context.Context, pid string) string {
	return baseURL(ctx) + "/projects/" + pid + "/audits"
}

func auditPageURL(ctx context.Context, pid, aid string) string {
	return auditListURL(ctx, pid) + "/" + aid
}

func auditMeta(pid, url string) map[string]any { return map[string]any{"projectId": pid, "url": url} }

// auditNotFound replaces a bare not-found from an audit-scoped call with the
// canonical audit-scoped not-found message. It names only the caller's own auditId.
func auditNotFound(err error, aid uuid.UUID) error {
	if errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("%w: Audit %s not found in this project.", domain.ErrNotFound, aid)
	}
	return err
}

// requireAuditRef reports not_found for the all-zero UUID, which passes
// UUIDPattern but never names an audit or project. The services would
// otherwise reject it as a missing field.
func requireAuditRef(pid, aid uuid.UUID) error {
	if pid == uuid.Nil || aid == uuid.Nil {
		return auditNotFound(domain.ErrNotFound, aid)
	}
	return nil
}

// requireProject reports not_found for an unknown or all-zero projectId
// before any other work, such as resolving a start URL.
func requireProject(ctx context.Context, lookup ProjectGetter, pid uuid.UUID) error {
	if pid == uuid.Nil {
		return fmt.Errorf("%w: project not found", domain.ErrNotFound)
	}
	if lookup != nil {
		if _, err := lookup.Get(ctx, pid, false); err != nil {
			return err
		}
	}
	return nil
}

// projectLookup adapts an optional projects service for requireProject. A nil
// service stays a nil interface, so the project check is skipped rather than
// dereferencing a typed nil.
func projectLookup(svc *projects.Service) ProjectGetter {
	if svc == nil {
		return nil
	}
	return svc
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func formatOptionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

func checkEnum(issues *InputIssues, path string, value *string, allowed []string) {
	if value != nil && !slices.Contains(allowed, *value) {
		issues.Add(path, "must be one of "+strings.Join(allowed, ", "))
	}
}

func checkMinInt(issues *InputIssues, path string, value *int, minValue int) {
	if value != nil && *value < minValue {
		issues.Add(path, "must be at least "+strconv.Itoa(minValue))
	}
}

func checkIntRange(issues *InputIssues, path string, value *int, minValue, maxValue int) {
	if value != nil && (*value < minValue || *value > maxValue) {
		issues.Add(path, "must be "+strconv.Itoa(minValue)+" to "+strconv.Itoa(maxValue))
	}
}

func checkOptionalRunes(issues *InputIssues, path string, value *string, maxRunes int) {
	if value != nil {
		checkRunes(issues, path, *value, 0, maxRunes)
	}
}

func intOr(v *int, def int) int {
	if v == nil {
		return def
	}
	return *v
}

func strOr(v *string, def string) string {
	if v == nil {
		return def
	}
	return *v
}

// auditRefArgs is the projectId + auditId pair of the audit-scoped tools.
type auditRefArgs struct {
	ProjectID string `json:"projectId"`
	AuditID   string `json:"auditId"`
}

func (a auditRefArgs) parse(issues *InputIssues) (uuid.UUID, uuid.UUID) {
	return ParseUUIDArg(issues, "projectId", a.ProjectID), ParseUUIDArg(issues, "auditId", a.AuditID)
}

func auditRefProperties(extra map[string]any) map[string]any {
	props := map[string]any{"projectId": ProjectIDProperty(), "auditId": AuditIDProperty()}
	for k, v := range extra {
		props[k] = v
	}
	return props
}

func intSchema(description string, bounds ...int) map[string]any {
	s := map[string]any{"type": "integer", "description": description}
	if len(bounds) > 0 {
		s["minimum"] = bounds[0]
	}
	if len(bounds) > 1 {
		s["maximum"] = bounds[1]
	}
	return s
}

func enumSchema(values []string, description string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": description}
}

func nullableInt() map[string]any  { return map[string]any{"type": []any{"integer", "null"}} }
func objectSchema() map[string]any { return map[string]any{"type": "object"} }

// ---------------------------------------------------------------------------
// run_site_audit

type runSiteAuditArgs struct {
	ProjectID        string   `json:"projectId"`
	URL              string   `json:"url"`
	MaxPages         *int     `json:"maxPages"`
	RenderJavaScript *bool    `json:"renderJavaScript"`
	ExcludePaths     []string `json:"excludePaths"`
	RunLighthouse    *bool    `json:"runLighthouse"`
}

type runSiteAuditOutput struct {
	AuditID      string  `json:"auditId"`
	JobID        *string `json:"jobId"`
	Status       string  `json:"status"`
	CurrentPhase string  `json:"currentPhase"`
	AuditURL     string  `json:"auditUrl"`
}

const excludePathsDescription = `Paths to leave out of the audit, up to 20. Each is matched against the URL's path and query string from the start, like a robots.txt Disallow rule: "/blog/" skips everything under /blog/, "*" matches any characters ("/*/print", "/*?sort="), and a trailing "$" pins the end ("/*.pdf$"). No regex. Excluded URLs are not fetched, do not count against maxPages, and are left out of pages and issues; links to them are not checked, and the orphan-page check is skipped because links from excluded pages are unknown. The start URL must not match.`

func runSiteAuditTool(deps AuditToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "run_site_audit",
		Title: "Run site audit",
		Description: "Start a site audit: crawls the site (robots.txt-aware, same-origin) and checks every page for SEO issues such as broken links, duplicate or missing titles and descriptions, redirect chains, orphan pages, canonical problems, and thin content. " +
			"Runs Lighthouse on a sample of pages unless runLighthouse is false. Pass excludePaths to leave sections of the site out. " +
			"If the site rate limits the crawler it slows down and retries; pages it still cannot read are flagged as blocked or rate-limited. " +
			"The audit runs in the background: poll get_audit_status, then read the findings with get_audit_issues.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"url":       map[string]any{"type": "string", "minLength": 1, "maxLength": maxAuditURLRunes, "description": "Start URL to crawl."},
			"maxPages": intSchema(fmt.Sprintf("Page budget for the crawl (default %d).", domain.DefaultAuditPages),
				domain.MinAuditPages, domain.MaxAuditPages),
			"renderJavaScript": map[string]any{"type": "boolean",
				"description": "Render JavaScript before auditing, for sites whose content or links load client-side or whose bot protection blocks the plain crawler. Slower. Default false."},
			"excludePaths": map[string]any{
				"type":        "array",
				"maxItems":    audit.MaxExcludePaths,
				"items":       map[string]any{"type": "string", "minLength": 1, "maxLength": audit.MaxExcludePathLength},
				"description": excludePathsDescription,
			},
			"runLighthouse": map[string]any{"type": "boolean",
				"description": "Run Lighthouse on a sample of up to 10 representative pages (default true; it adds several minutes of wall-clock time). Pass false when the user does not need performance/Core Web Vitals detail."},
		}, "projectId", "url"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"auditId":      map[string]any{"type": "string"},
			"jobId":        nullableString(),
			"status":       map[string]any{"type": "string"},
			"currentPhase": map[string]any{"type": "string"},
			"auditUrl":     map[string]any{"type": "string"},
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in runSiteAuditArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if in.URL == "" {
				issues.Add("url", reasonRequired)
			} else {
				checkRunes(&issues, "url", in.URL, 1, maxAuditURLRunes)
			}
			checkIntRange(&issues, "maxPages", in.MaxPages, domain.MinAuditPages, domain.MaxAuditPages)
			if len(in.ExcludePaths) > audit.MaxExcludePaths {
				issues.Add("excludePaths", "must contain at most "+strconv.Itoa(audit.MaxExcludePaths)+" items")
			} else {
				for i, p := range in.ExcludePaths {
					checkRunes(&issues, "excludePaths."+strconv.Itoa(i), p, 1, audit.MaxExcludePathLength)
				}
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			strategy := domain.LighthouseStrategyAuto
			if in.RunLighthouse != nil && !*in.RunLighthouse {
				strategy = domain.LighthouseStrategyNone
			}
			created, err := deps.Audits.StartAudit(ctx, audit.StartAuditInput{
				ProjectID:          pid,
				StartURL:           in.URL,
				MaxPages:           intOr(in.MaxPages, domain.DefaultAuditPages),
				LighthouseStrategy: string(strategy),
				RenderJavaScript:   in.RenderJavaScript != nil && *in.RenderJavaScript,
				ExcludePaths:       in.ExcludePaths,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			aid, pidStr := created.ID.String(), pid.String()
			url := auditPageURL(ctx, pidStr, aid)
			var jobID *string
			if created.JobID != nil {
				s := created.JobID.String()
				jobID = &s
			}
			excludeNote := ""
			if len(created.Config.ExcludePaths) > 0 {
				excludeNote = " Skipping URLs that match: " + strings.Join(created.Config.ExcludePaths, ", ") + "."
			}
			return ToolOutput{
				Text: "Audit " + aid + " started for " + in.URL + "." + excludeNote +
					" Poll get_audit_status until it finishes, then call get_audit_issues for the prioritized issue report (even a failed audit keeps results for every page it crawled).",
				StructuredContent: runSiteAuditOutput{
					AuditID: aid, JobID: jobID, Status: string(created.Status), CurrentPhase: string(created.CurrentPhase), AuditURL: url,
				},
				Meta: auditMeta(pidStr, url),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// list_site_audits

type issueCountsDTO struct {
	Critical int `json:"critical"`
	Warning  int `json:"warning"`
	Info     int `json:"info"`
}

type auditListRowDTO struct {
	AuditID      string         `json:"auditId"`
	StartURL     string         `json:"startUrl"`
	Status       string         `json:"status"`
	CurrentPhase string         `json:"currentPhase"`
	PagesCrawled int            `json:"pagesCrawled"`
	PagesTotal   int            `json:"pagesTotal"`
	IssueCounts  issueCountsDTO `json:"issueCounts"`
	StartedAt    string         `json:"startedAt"`
	CompletedAt  *string        `json:"completedAt"`
}

type listSiteAuditsOutput struct {
	Audits     []auditListRowDTO `json:"audits"`
	TotalCount int               `json:"totalCount"`
}

// formatAuditListText renders one line per audit, newest first, and notes
// when more audits exist than were listed.
func formatAuditListText(items []domain.AuditListItem, total int) string {
	if len(items) == 0 {
		return "No site audits in this project."
	}
	lines := make([]string, 0, len(items)+1)
	for _, a := range items {
		lines = append(lines, fmt.Sprintf("%s  %s  %s  %d pages  %d/%d/%d issues  %s",
			a.ID, a.StartURL, a.Status, a.PagesCrawled, a.CriticalCount, a.WarningCount, a.InfoCount,
			a.StartedAt.UTC().Format(time.RFC3339)))
	}
	if total > len(items) {
		lines = append(lines, fmt.Sprintf("(showing the newest %d of %d)", len(items), total))
	}
	return strings.Join(lines, "\n")
}

func listSiteAuditsTool(deps AuditToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "list_site_audits",
		Title: "List site audits",
		Description: "List a project's site audits with their IDs, URLs, status, page counts, and dates, newest first. " +
			"Use it to find an audit to read or delete; get_audit_status, get_audit_issues, get_audit_pages, and get_audit_lighthouse require its auditId. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"audits":     looseObjectArray(),
			"totalCount": map[string]any{"type": "integer"},
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string `json:"projectId"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			items, total, err := deps.Audits.ListAudits(ctx, pid, listSiteAuditsLimit, 0)
			if err != nil {
				return ToolOutput{}, err
			}
			rows := make([]auditListRowDTO, 0, len(items))
			for _, a := range items {
				rows = append(rows, auditListRowDTO{
					AuditID: a.ID.String(), StartURL: a.StartURL, Status: string(a.Status), CurrentPhase: string(a.CurrentPhase),
					PagesCrawled: a.PagesCrawled, PagesTotal: a.PagesTotal,
					IssueCounts: issueCountsDTO{Critical: a.CriticalCount, Warning: a.WarningCount, Info: a.InfoCount},
					StartedAt:   formatTime(a.StartedAt), CompletedAt: formatOptionalTime(a.CompletedAt),
				})
			}
			return ToolOutput{
				Text:              formatAuditListText(items, total),
				StructuredContent: listSiteAuditsOutput{Audits: rows, TotalCount: total},
				Meta:              auditMeta(pid.String(), auditListURL(ctx, pid.String())),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// delete_site_audit

type deleteSiteAuditOutput struct {
	AuditID string `json:"auditId"`
	Deleted bool   `json:"deleted"`
}

func deleteSiteAuditTool(deps AuditToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "delete_site_audit",
		Title: "Delete site audit",
		Description: "Permanently delete one site audit with its crawled pages, issues, and Lighthouse results. A running audit is stopped first. " +
			"Project context is kept. Uses no credits. Call list_site_audits to find the auditId.",
		InputSchema: ObjectSchema(auditRefProperties(nil), "projectId", "auditId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"auditId": map[string]any{"type": "string"},
			"deleted": map[string]any{"const": true},
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in auditRefArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid, aid := in.parse(&issues)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireAuditRef(pid, aid); err != nil {
				return ToolOutput{}, err
			}
			if err := deps.Audits.DeleteAudit(ctx, pid, aid); err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			return ToolOutput{
				Text:              "Deleted site audit " + aid.String() + ". Project context is kept.",
				StructuredContent: deleteSiteAuditOutput{AuditID: aid.String(), Deleted: true},
				Meta:              auditMeta(pid.String(), auditListURL(ctx, pid.String())),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_audit_status

type fetchClassCountsDTO struct {
	OK          int `json:"ok"`
	Blocked     int `json:"blocked"`
	RateLimited int `json:"rateLimited"`
	Error       int `json:"error"`
}

type issueGroupDTO struct {
	IssueType string `json:"issueType"`
	Severity  string `json:"severity"`
	Count     int    `json:"count"`
}

type auditStatusOutput struct {
	AuditID             string              `json:"auditId"`
	StartURL            string              `json:"startUrl"`
	Status              string              `json:"status"`
	CurrentPhase        string              `json:"currentPhase"`
	PagesCrawled        int                 `json:"pagesCrawled"`
	PagesTotal          int                 `json:"pagesTotal"`
	LighthouseCompleted int                 `json:"lighthouseCompleted"`
	LighthouseFailed    int                 `json:"lighthouseFailed"`
	LighthouseTotal     int                 `json:"lighthouseTotal"`
	FetchClassCounts    fetchClassCountsDTO `json:"fetchClassCounts"`
	IssueGroups         []issueGroupDTO     `json:"issueGroups"`
	CooldownUntil       *string             `json:"cooldownUntil"`
	ErrorCode           *string             `json:"errorCode"`
	ErrorDetail         *string             `json:"errorDetail"`
	FailedPhase         *string             `json:"failedPhase"`
	ExcludePaths        []string            `json:"excludePaths"`
	StartedAt           string              `json:"startedAt"`
	CompletedAt         *string             `json:"completedAt"`
}

// cooldownUntil reports the 429 pause end (Unix ms, as crawl.go stores it)
// while it is still in the future.
func cooldownUntil(ts *domain.CrawlThrottleState, now time.Time) *string {
	if ts == nil || ts.PausedUntil <= now.UnixMilli() {
		return nil
	}
	s := formatTime(time.UnixMilli(ts.PausedUntil))
	return &s
}

func formatAuditStatusText(a domain.Audit) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Audit %s (%s): %s", a.ID, a.StartURL, a.Status)
	if a.ErrorCode != nil {
		fmt.Fprintf(&b, " (%s)", *a.ErrorCode)
	}
	fmt.Fprintf(&b, " — phase %s, %d/%d pages", a.CurrentPhase, a.PagesCrawled, a.PagesTotal)
	if a.LighthouseTotal > 0 {
		fmt.Fprintf(&b, ", lighthouse %d/%d", a.LighthouseCompleted+a.LighthouseFailed, a.LighthouseTotal)
	}
	b.WriteString(".")
	if len(a.Config.ExcludePaths) > 0 {
		b.WriteString(" Excluded paths: " + strings.Join(a.Config.ExcludePaths, ", ") + ".")
	}
	switch {
	case a.Status == domain.AuditStatusCompleted:
		b.WriteString(" Call get_audit_issues for the issue report")
		if a.LighthouseTotal > 0 {
			b.WriteString(" and get_audit_lighthouse for the Lighthouse results")
		}
		b.WriteString(".")
	case a.Status == domain.AuditStatusFailed && a.PagesCrawled > 0:
		fmt.Fprintf(&b, " The audit stopped early but kept results for the %d pages it crawled — call get_audit_issues for the partial issue report.", a.PagesCrawled)
	}
	return b.String()
}

func getAuditStatusTool(deps AuditToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_audit_status",
		Title: "Get site audit status",
		Description: "Check the progress of a site audit: phase, pages crawled, and Lighthouse progress. An audit whose run has died is marked failed. " +
			"Uses no credits. When the audit has finished, read it with get_audit_issues and get_audit_pages.",
		InputSchema: ObjectSchema(auditRefProperties(nil), "projectId", "auditId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"auditId":             map[string]any{"type": "string"},
			"startUrl":            map[string]any{"type": "string"},
			"status":              map[string]any{"type": "string"},
			"currentPhase":        map[string]any{"type": "string"},
			"pagesCrawled":        map[string]any{"type": "integer"},
			"pagesTotal":          map[string]any{"type": "integer"},
			"lighthouseCompleted": map[string]any{"type": "integer"},
			"lighthouseFailed":    map[string]any{"type": "integer"},
			"lighthouseTotal":     map[string]any{"type": "integer"},
			"fetchClassCounts":    objectSchema(),
			"issueGroups":         looseObjectArray(),
			"cooldownUntil":       nullableString(),
			"errorCode":           nullableString(),
			"errorDetail":         nullableString(),
			"failedPhase":         nullableString(),
			"excludePaths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"startedAt":           map[string]any{"type": "string"},
			"completedAt":         nullableString(),
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in auditRefArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid, aid := in.parse(&issues)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireAuditRef(pid, aid); err != nil {
				return ToolOutput{}, err
			}
			sum, err := deps.Audits.GetSummary(ctx, pid, aid)
			if err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			a := sum.Audit
			groups := make([]issueGroupDTO, 0, len(sum.IssueGroups))
			for _, g := range sum.IssueGroups {
				groups = append(groups, issueGroupDTO{IssueType: g.IssueType, Severity: string(g.Severity), Count: g.Count})
			}
			var errCode *string
			if a.ErrorCode != nil {
				s := string(*a.ErrorCode)
				errCode = &s
			}
			out := auditStatusOutput{
				AuditID: a.ID.String(), StartURL: a.StartURL, Status: string(a.Status), CurrentPhase: string(a.CurrentPhase),
				PagesCrawled: a.PagesCrawled, PagesTotal: a.PagesTotal,
				LighthouseCompleted: a.LighthouseCompleted, LighthouseFailed: a.LighthouseFailed, LighthouseTotal: a.LighthouseTotal,
				FetchClassCounts: fetchClassCountsDTO{
					OK: sum.FetchClassCounts.OK, Blocked: sum.FetchClassCounts.Blocked,
					RateLimited: sum.FetchClassCounts.RateLimited, Error: sum.FetchClassCounts.Error,
				},
				IssueGroups:   groups,
				CooldownUntil: cooldownUntil(a.ThrottleState, time.Now()),
				ErrorCode:     errCode, ErrorDetail: a.ErrorDetail, FailedPhase: a.FailedPhase,
				ExcludePaths: append(make([]string, 0, len(a.Config.ExcludePaths)), a.Config.ExcludePaths...),
				StartedAt:    formatTime(a.StartedAt), CompletedAt: formatOptionalTime(a.CompletedAt),
			}
			return ToolOutput{
				Text:              formatAuditStatusText(a),
				StructuredContent: out,
				Meta:              auditMeta(pid.String(), auditPageURL(ctx, pid.String(), aid.String())),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_audit_issues

type getAuditIssuesArgs struct {
	auditRefArgs
	Severity  *string `json:"severity"`
	IssueType *string `json:"issueType"`
	Page      *int    `json:"page"`
	Limit     *int    `json:"limit"`
}

type issueBreakdownDTO struct {
	IssueType string  `json:"issueType"`
	Severity  string  `json:"severity"`
	Title     string  `json:"title"`
	Count     int     `json:"count"`
	HowToFix  *string `json:"howToFix"`
}

type issueRowDTO struct {
	ID        string          `json:"id"`
	IssueType string          `json:"issueType"`
	Severity  string          `json:"severity"`
	PageID    *string         `json:"pageId"`
	PageURL   string          `json:"pageUrl"`
	Details   json.RawMessage `json:"details"` // parsed JSON; nil marshals as null
}

type auditIssuesOutput struct {
	AuditID    string              `json:"auditId"`
	Breakdown  []issueBreakdownDTO `json:"breakdown"`
	TotalCount int                 `json:"totalCount"`
	Page       int                 `json:"page"`
	Rows       []issueRowDTO       `json:"rows"`
}

// buildIssueBreakdown merges the summary's issue groups by type under the
// request's filters, ordered critical > warning > info, then count desc.
func buildIssueBreakdown(groups []domain.IssueGroupCount, severity, issueType string) []issueBreakdownDTO {
	counts := map[string]int{}
	groupSeverity := map[string]string{}
	var order []string
	for _, g := range groups {
		if (severity != "" && string(g.Severity) != severity) || (issueType != "" && g.IssueType != issueType) {
			continue
		}
		if _, seen := counts[g.IssueType]; !seen {
			order = append(order, g.IssueType)
			groupSeverity[g.IssueType] = string(g.Severity)
		}
		counts[g.IssueType] += g.Count
	}
	out := make([]issueBreakdownDTO, 0, len(order))
	for _, code := range order {
		entry := issueBreakdownDTO{IssueType: code, Severity: groupSeverity[code], Title: code, Count: counts[code]}
		if rule, ok := domain.LookupAuditRule(code); ok {
			fix := rule.HowToFix
			entry.Severity, entry.Title, entry.HowToFix = string(rule.Severity), rule.Title, &fix
		}
		out = append(out, entry)
	}
	slices.SortStableFunc(out, func(a, b issueBreakdownDTO) int {
		return cmp.Or(cmp.Compare(rankOf(a.Severity), rankOf(b.Severity)), cmp.Compare(b.Count, a.Count), cmp.Compare(a.IssueType, b.IssueType))
	})
	return out
}

func rankOf(severity string) int {
	if r, ok := severityRank[severity]; ok {
		return r
	}
	return len(severityRank)
}

// formatIssueDetails renders a details object as " (key: value, ...)" in the
// stored key order, skipping nulls and joining arrays with " → ".
func formatIssueDetails(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return ""
	}
	var parts []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ""
		}
		key, _ := keyTok.(string)
		var value any
		if err := dec.Decode(&value); err != nil {
			return ""
		}
		if value == nil {
			continue
		}
		cell := FormatCell(value)
		if list, ok := value.([]any); ok {
			cells := make([]string, len(list))
			for i, v := range list {
				cells[i] = FormatCell(v)
			}
			cell = strings.Join(cells, " → ")
		}
		parts = append(parts, key+": "+cell)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func formatAuditIssuesText(a domain.Audit, filtered bool, breakdown []issueBreakdownDTO, rows []issueRowDTO, page, limit int) string {
	total := 0
	for _, b := range breakdown {
		total += b.Count
	}
	id := a.ID.String()
	if total == 0 {
		switch {
		case filtered:
			return "No issues found for audit " + id + " matching the given filters."
		case a.Status == domain.AuditStatusRunning:
			return "Audit " + id + " is still running; issues are recorded when it finishes. Poll get_audit_status."
		case a.Status == domain.AuditStatusFailed && a.PagesCrawled == 0:
			return "Audit " + id + " failed before crawling any pages, so it has no results. get_audit_status shows the error; call run_site_audit to try again."
		default:
			return fmt.Sprintf("Audit %s found no issues across %d crawled %s.", id, a.PagesCrawled, plural(a.PagesCrawled, "page"))
		}
	}
	samples := map[string][]issueRowDTO{}
	for _, r := range rows {
		if len(samples[r.IssueType]) < issueSampleSize {
			samples[r.IssueType] = append(samples[r.IssueType], r)
		}
	}
	sampled := false
	blocks := []string{fmt.Sprintf("Audit %s (%s): %d issues across %d issue %s.", id, a.StartURL, total, len(breakdown), plural(len(breakdown), "type"))}
	for _, entry := range breakdown {
		shown := samples[entry.IssueType]
		remaining := entry.Count - len(shown)
		if remaining > 0 {
			sampled = true
		}
		lines := []string{fmt.Sprintf("[%s] %s (%s): %d affected %s", entry.Severity, entry.Title, entry.IssueType, entry.Count, plural(entry.Count, "page"))}
		if entry.HowToFix != nil {
			lines = append(lines, "  Fix: "+*entry.HowToFix)
		}
		for _, r := range shown {
			lines = append(lines, "  - "+r.PageURL+formatIssueDetails(r.Details))
		}
		switch {
		case len(shown) == 0:
			lines = append(lines, "  (no sample URLs on this page of issue rows — filter by issueType or request another page)")
		case remaining > 0:
			lines = append(lines, fmt.Sprintf("  …and %d more affected %s in this issue.", remaining, plural(remaining, "URL")))
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if sampled {
		blocks = append(blocks, fmt.Sprintf("Up to %d affected URLs are listed per issue type — open the audit in the dashboard for the full list.", issueSampleSize))
	}
	firstRow := (page-1)*limit + 1
	lastRow := firstRow + len(rows) - 1
	switch {
	case len(rows) == 0:
		blocks = append(blocks, fmt.Sprintf("Page %d has no issue rows; there are %d in total.", page, total))
	case lastRow < total:
		blocks = append(blocks, fmt.Sprintf("Structured issue rows %d–%d of %d are returned, critical first; call again with page %d for the next %d.", firstRow, lastRow, total, page+1, limit))
	}
	return strings.Join(blocks, "\n\n")
}

func getAuditIssuesTool(deps AuditToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_audit_issues",
		Title: "Get site audit issues",
		Description: "Read the prioritized issue report from a completed site audit. Every issue carries a howToFix with concrete remediation steps an agent can act on. " +
			"Filter by severity or issueType. Uses no credits. For per-page data on every crawled page, use get_audit_pages.",
		InputSchema: ObjectSchema(auditRefProperties(map[string]any{
			"severity":  enumSchema(issueSeverities, "Only return issues of this severity."),
			"issueType": enumSchema(auditRuleCodes(), "Only return issues of this type. One of: "+strings.Join(auditRuleCodes(), ", ")),
			"page":      intSchema("Page of issue rows, 1-based (default 1). Rows are ordered critical first.", 1),
			"limit":     intSchema(fmt.Sprintf("Issue rows per page (default %d).", defaultAuditRowsLimit), 1, maxAuditRowsPerPage),
		}), "projectId", "auditId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"auditId":    map[string]any{"type": "string"},
			"breakdown":  looseObjectArray(),
			"totalCount": map[string]any{"type": "integer"},
			"page":       map[string]any{"type": "integer"},
			"rows":       looseObjectArray(),
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getAuditIssuesArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid, aid := in.parse(&issues)
			checkEnum(&issues, "severity", in.Severity, issueSeverities)
			checkEnum(&issues, "issueType", in.IssueType, auditRuleCodes())
			checkMinInt(&issues, "page", in.Page, 1)
			checkIntRange(&issues, "limit", in.Limit, 1, maxAuditRowsPerPage)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireAuditRef(pid, aid); err != nil {
				return ToolOutput{}, err
			}
			page, limit := intOr(in.Page, 1), intOr(in.Limit, defaultAuditRowsLimit)
			severity, issueType := strOr(in.Severity, ""), strOr(in.IssueType, "")
			sum, err := deps.Audits.GetSummary(ctx, pid, aid)
			if err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			list, total, err := deps.Audits.ListIssues(ctx, pid, aid, domain.IssueFilter{
				IssueType: issueType, Severity: domain.IssueSeverity(severity), Page: page, PageSize: limit,
			})
			if err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			rows := make([]issueRowDTO, 0, len(list))
			for _, iss := range list {
				var details json.RawMessage
				if trimmed := bytes.TrimSpace(iss.DetailsJSON); len(trimmed) > 0 && json.Valid(trimmed) && !bytes.Equal(trimmed, []byte("null")) {
					details = trimmed
				}
				rows = append(rows, issueRowDTO{
					ID: iss.ID, IssueType: iss.IssueType, Severity: string(iss.Severity), PageID: iss.PageID, PageURL: iss.PageURL, Details: details,
				})
			}
			breakdown := buildIssueBreakdown(sum.IssueGroups, severity, issueType)
			return ToolOutput{
				Text:              formatAuditIssuesText(sum.Audit, severity != "" || issueType != "", breakdown, rows, page, limit),
				StructuredContent: auditIssuesOutput{AuditID: aid.String(), Breakdown: breakdown, TotalCount: total, Page: page, Rows: rows},
				Meta:              auditMeta(pid.String(), auditPageURL(ctx, pid.String(), aid.String())),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_audit_pages

type getAuditPagesArgs struct {
	auditRefArgs
	FetchClass    *string `json:"fetchClass"`
	StatusCode    *int    `json:"statusCode"`
	URLContains   *string `json:"urlContains"`
	MinWords      *int    `json:"minWords"`
	MaxWords      *int    `json:"maxWords"`
	MinResponseMs *int    `json:"minResponseMs"`
	MaxResponseMs *int    `json:"maxResponseMs"`
	MissingAlt    *bool   `json:"missingAlt"`
	Sort          *string `json:"sort"`
	Order         *string `json:"order"`
	Page          *int    `json:"page"`
	Limit         *int    `json:"limit"`
}

type auditPagesOutput struct {
	AuditID    string                `json:"auditId"`
	Rows       []domain.AuditPageRow `json:"rows"`
	TotalCount int                   `json:"totalCount"`
	Page       int                   `json:"page"`
}

var auditPageHeaders = []string{"url", "status", "fetch", "title", "description", "words", "indexable", "depth", "in sitemap", "internal links", "ms", "redirect"}

func auditPageCells(p domain.AuditPageRow) []string {
	return []string{
		FormatCell(p.URL), FormatCell(p.StatusCode), FormatCell(string(p.FetchClass)),
		TruncateCell(strOr(p.Title, ""), 70), TruncateCell(strOr(p.MetaDescription, ""), 90),
		FormatCell(p.WordCount), FormatCell(p.IsIndexable), FormatCell(p.CrawlDepth), FormatCell(p.InSitemap),
		FormatCell(p.InternalLinkCount), FormatCell(p.ResponseTimeMs), FormatCell(p.RedirectURL),
	}
}

func formatAuditPagesText(aid string, rows []domain.AuditPageRow, total, page, limit int) string {
	firstRow := (page-1)*limit + 1
	lastRow := firstRow + len(rows) - 1
	header := fmt.Sprintf("Audit %s: %d %s", aid, total, plural(total, "page"))
	if len(rows) > 0 && (page > 1 || lastRow < total) {
		header += fmt.Sprintf(" (showing %d–%d", firstRow, lastRow)
		if lastRow < total {
			header += fmt.Sprintf("; call again with page %d for more, or narrow with filters", page+1)
		}
		header += ")"
	}
	header += "."
	if len(rows) == 0 {
		if total > 0 {
			return fmt.Sprintf("%s\nPage %d is past the last page.", header, page)
		}
		return header + "\nNo crawled pages match these filters."
	}
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = auditPageCells(r)
	}
	return header + "\n" + FormatTable(auditPageHeaders, cells)
}

func getAuditPagesTool(deps AuditToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_audit_pages",
		Title: "Get site audit pages",
		Description: "List the pages a site audit crawled, with per-page SEO data: status, title, description, word count, indexability, crawl depth, and link counts. " +
			"Filter and sort the rows. Uses no credits. For the prioritized problems and how to fix them, use get_audit_issues.",
		InputSchema: ObjectSchema(auditRefProperties(map[string]any{
			"fetchClass": enumSchema(pageFetchClasses,
				`Filter by fetch outcome ("blocked" = the site's bot protection challenged the crawler; "rate_limited" = a 429 prevented the crawler from reading the page).`),
			"statusCode":    intSchema("Filter by exact HTTP status code."),
			"urlContains":   map[string]any{"type": "string", "maxLength": maxURLContainsRunes, "description": "Filter to URLs containing this text (case-insensitive)."},
			"minWords":      intSchema("Minimum word count.", 0),
			"maxWords":      intSchema("Maximum word count.", 0),
			"minResponseMs": intSchema("Minimum response time in ms.", 0),
			"maxResponseMs": intSchema("Maximum response time in ms.", 0),
			"missingAlt":    map[string]any{"type": "boolean", "description": "true: only pages with images missing alt text; false: only pages without."},
			"sort": enumSchema(pageSortFields,
				`Sort column (default "url"; "images" sorts by images missing alt text). Blank values sort last.`),
			"order": enumSchema(sortOrders, `Default "asc".`),
			"page":  intSchema("Page of results, 1-based (default 1).", 1),
			"limit": intSchema(fmt.Sprintf("Pages per result page (default %d).", defaultAuditRowsLimit), 1, maxAuditRowsPerPage),
		}), "projectId", "auditId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"auditId":    map[string]any{"type": "string"},
			"rows":       looseObjectArray(),
			"totalCount": map[string]any{"type": "integer"},
			"page":       map[string]any{"type": "integer"},
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getAuditPagesArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid, aid := in.parse(&issues)
			checkEnum(&issues, "fetchClass", in.FetchClass, pageFetchClasses)
			checkOptionalRunes(&issues, "urlContains", in.URLContains, maxURLContainsRunes)
			checkMinInt(&issues, "minWords", in.MinWords, 0)
			checkMinInt(&issues, "maxWords", in.MaxWords, 0)
			checkMinInt(&issues, "minResponseMs", in.MinResponseMs, 0)
			checkMinInt(&issues, "maxResponseMs", in.MaxResponseMs, 0)
			checkEnum(&issues, "sort", in.Sort, pageSortFields)
			checkEnum(&issues, "order", in.Order, sortOrders)
			checkMinInt(&issues, "page", in.Page, 1)
			checkIntRange(&issues, "limit", in.Limit, 1, maxAuditRowsPerPage)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireAuditRef(pid, aid); err != nil {
				return ToolOutput{}, err
			}
			page, limit := intOr(in.Page, 1), intOr(in.Limit, defaultAuditRowsLimit)
			missingAlt := ""
			if in.MissingAlt != nil {
				missingAlt = "no"
				if *in.MissingAlt {
					missingAlt = "yes"
				}
			}
			rows, total, err := deps.Audits.ListPages(ctx, pid, aid, domain.PageFilter{
				Page: page, PageSize: limit, Sort: strOr(in.Sort, "url"), Order: strOr(in.Order, "asc"),
				URLContains: strOr(in.URLContains, ""), StatusCode: in.StatusCode, FetchClass: strOr(in.FetchClass, ""),
				MinWords: in.MinWords, MaxWords: in.MaxWords, MinResponseMs: in.MinResponseMs, MaxResponseMs: in.MaxResponseMs,
				MissingAlt: missingAlt,
			})
			if err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			if rows == nil {
				rows = []domain.AuditPageRow{}
			}
			return ToolOutput{
				Text:              formatAuditPagesText(aid.String(), rows, total, page, limit),
				StructuredContent: auditPagesOutput{AuditID: aid.String(), Rows: rows, TotalCount: total, Page: page},
				Meta:              auditMeta(pid.String(), auditPageURL(ctx, pid.String(), aid.String())),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_audit_lighthouse

type getAuditLighthouseArgs struct {
	auditRefArgs
	URL    *string `json:"url"`
	Device *string `json:"device"`
}

type lighthouseRowDTO struct {
	ID            string   `json:"id"`
	URL           string   `json:"url"`
	Device        string   `json:"device"`
	Performance   *int     `json:"performance"`
	Accessibility *int     `json:"accessibility"`
	BestPractices *int     `json:"bestPractices"`
	SEO           *int     `json:"seo"`
	LCPMs         *float64 `json:"lcpMs"`
	CLS           *float64 `json:"cls"`
	INPMs         *float64 `json:"inpMs"`
	TTFBMs        *float64 `json:"ttfbMs"`
	ErrorMessage  *string  `json:"errorMessage"`
}

type auditLighthouseOutput struct {
	AuditID string             `json:"auditId"`
	Rows    []lighthouseRowDTO `json:"rows"`
	Note    string             `json:"note,omitempty"`
}

var lighthouseHeaders = []string{"url", "device", "performance", "accessibility", "best practices", "seo", "lcp ms", "cls", "inp ms", "ttfb ms", "error"}

func toLighthouseRow(r domain.AuditLighthouseResult) lighthouseRowDTO {
	return lighthouseRowDTO{
		ID: r.ID, URL: r.PageURL, Device: r.Strategy,
		Performance: r.PerformanceScore, Accessibility: r.AccessibilityScore, BestPractices: r.BestPracticesScore, SEO: r.SEOScore,
		LCPMs: r.LCPMs, CLS: r.CLS, INPMs: r.INPMs, TTFBMs: r.TTFBMs, ErrorMessage: r.ErrorMessage,
	}
}

func roundedCell(v *float64) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return emptyCell
	}
	return strconv.FormatFloat(math.Round(*v), 'f', 0, 64)
}

func clsCell(v *float64) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return emptyCell
	}
	return strconv.FormatFloat(*v, 'f', 3, 64)
}

func lighthouseTable(rows []lighthouseRowDTO) string {
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = []string{
			FormatCell(r.URL), FormatCell(r.Device), FormatCell(r.Performance), FormatCell(r.Accessibility),
			FormatCell(r.BestPractices), FormatCell(r.SEO), roundedCell(r.LCPMs), clsCell(r.CLS),
			roundedCell(r.INPMs), roundedCell(r.TTFBMs), FormatCell(r.ErrorMessage),
		}
	}
	return FormatTable(lighthouseHeaders, cells)
}

// lighthouseEmptyNote explains an audit without Lighthouse rows.
func lighthouseEmptyNote(a domain.Audit) string {
	if a.Config.LighthouseStrategy == string(domain.LighthouseStrategyNone) || (a.Status.IsTerminal() && a.LighthouseTotal == 0) {
		return "Audit " + a.ID.String() + " ran without Lighthouse, so it has no results. Call list_site_audits to find an audit that ran it, or start one with run_site_audit and runLighthouse: true."
	}
	return "Audit " + a.ID.String() + " has no Lighthouse results yet. get_audit_status shows its progress."
}

func getAuditLighthouseTool(deps AuditToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_audit_lighthouse",
		Title: "Get site audit Lighthouse results",
		Description: "Get the Lighthouse results from a site audit: performance, accessibility, best practices and SEO scores (0–100) plus LCP, CLS, INP and TTFB for each tested page, on mobile and desktop. " +
			"Pass url for one page's result on one device. An audit has results only when it ran with Lighthouse on. Uses no credits. " +
			"For crawl issues such as broken links and missing titles, use get_audit_issues.",
		InputSchema: ObjectSchema(auditRefProperties(map[string]any{
			"url": map[string]any{"type": "string", "maxLength": maxAuditURLRunes,
				"description": "A tested page's URL, exactly as the results list it. Returns that page's result for one device."},
			"device": enumSchema(lighthouseDevices, "Only return this device's results. With url, defaults to mobile."),
		}), "projectId", "auditId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"auditId": map[string]any{"type": "string"},
			"rows":    looseObjectArray(),
			"note":    map[string]any{"type": "string"},
		}),
		Group:             auditGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getAuditLighthouseArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid, aid := in.parse(&issues)
			checkOptionalRunes(&issues, "url", in.URL, maxAuditURLRunes)
			checkEnum(&issues, "device", in.Device, lighthouseDevices)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireAuditRef(pid, aid); err != nil {
				return ToolOutput{}, err
			}
			a, err := deps.Audits.GetAudit(ctx, pid, aid)
			if err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			// All rows are read so the empty note and the tested-URL list see
			// every device; the device filter applies below.
			results, err := deps.Audits.GetLighthouse(ctx, pid, aid, domain.LighthouseFilter{})
			if err != nil {
				return ToolOutput{}, auditNotFound(err, aid)
			}
			meta := auditMeta(pid.String(), auditPageURL(ctx, pid.String(), aid.String()))
			if len(results) == 0 {
				note := lighthouseEmptyNote(a)
				return ToolOutput{
					Text:              note,
					StructuredContent: auditLighthouseOutput{AuditID: aid.String(), Rows: []lighthouseRowDTO{}, Note: note},
					Meta:              meta,
				}, nil
			}
			head := fmt.Sprintf("Audit %s (%s): ", aid, a.StartURL)
			if in.URL == nil {
				rows := make([]lighthouseRowDTO, 0, len(results))
				for _, r := range results {
					if in.Device == nil || r.Strategy == *in.Device {
						rows = append(rows, toLighthouseRow(r))
					}
				}
				running := ""
				if a.Status == domain.AuditStatusRunning {
					running = " The audit is still running, so more results may follow."
				}
				return ToolOutput{
					Text: fmt.Sprintf("%s%d Lighthouse %s. Scores are 0–100.%s\n%s\nPass url for one page's result on one device.",
						head, len(rows), plural(len(rows), "result"), running, lighthouseTable(rows)),
					StructuredContent: auditLighthouseOutput{AuditID: aid.String(), Rows: rows},
					Meta:              meta,
				}, nil
			}
			device := strOr(in.Device, lighthouseDeviceMobile)
			want := audit.CanonicalURLKey(*in.URL)
			var tested []string
			for _, r := range results {
				if !slices.Contains(tested, r.PageURL) {
					tested = append(tested, r.PageURL)
				}
				if r.Strategy == device && audit.CanonicalURLKey(r.PageURL) == want {
					row := toLighthouseRow(r)
					lines := []string{head + "Lighthouse on " + r.PageURL + ", " + device + ". Scores are 0–100.", lighthouseTable([]lighthouseRowDTO{row})}
					if row.ErrorMessage != nil {
						lines = append(lines, "Lighthouse failed on this page: "+*row.ErrorMessage)
					}
					other := "mobile"
					if device == "mobile" {
						other = "desktop"
					}
					lines = append(lines, `Pass device: "`+other+`" for the other run of this page.`)
					return ToolOutput{
						Text:              strings.Join(lines, "\n"),
						StructuredContent: auditLighthouseOutput{AuditID: aid.String(), Rows: []lighthouseRowDTO{row}},
						Meta:              meta,
					}, nil
				}
			}
			return ToolOutput{}, fmt.Errorf("%w: Lighthouse has no %s result for %s in audit %s. It tested: %s.",
				domain.ErrNotFound, device, *in.URL, aid, strings.Join(tested, ", "))
		},
	}
}
