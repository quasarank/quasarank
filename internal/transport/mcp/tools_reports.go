package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/config"
)

// ReportsToolDeps are the services behind the Group 11 reports tools. Nil
// services are allowed for listing; the handlers require them.
type ReportsToolDeps struct {
	Reports   *reports.Service
	Templates *reports.TemplateService
	// fallbackBaseURL is ToolDeps.FallbackBaseURL, copied in by
	// NewDefaultRegistry. Report links use it when the caller has no base URL.
	fallbackBaseURL string
}

const (
	reportsGroup = "reports"

	defaultReportListLimit = 20
	// reportListCellRunes caps the title and summary cells of the list tables.
	reportListCellRunes = 80
)

var (
	errReportsUnavailable         = errors.New("mcptransport: reports service is not configured")
	errReportTemplatesUnavailable = errors.New("mcptransport: report templates service is not configured")

	// reportSkillPattern is the optional skill slug recorded on a report.
	reportSkillPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
)

// ReportTools returns the Group 11 reports tool definitions. Constructing
// and listing them never dereferences deps or projects.
func ReportTools(deps ReportsToolDeps, projectsSvc *projects.Service) []ToolDefinition {
	h := reportHandlers{deps: deps, projects: projectsSvc}
	return []ToolDefinition{
		h.saveReportTool(),
		h.listReportsTool(),
		h.getReportTool(),
		h.setReportSharingTool(),
		h.deleteReportTool(),
		h.listReportTemplatesTool(),
		h.saveReportTemplateTool(),
		h.deleteReportTemplateTool(),
	}
}

type reportHandlers struct {
	deps     ReportsToolDeps
	projects *projects.Service
}

// reportsService checks the project and returns the report service.
func (h reportHandlers) reportsService(ctx context.Context, pid uuid.UUID) (*reports.Service, error) {
	if err := requireKnownProject(ctx, h.projects, pid); err != nil {
		return nil, err
	}
	if h.deps.Reports == nil {
		return nil, errReportsUnavailable
	}
	return h.deps.Reports, nil
}

// templateService checks the project and returns the template service.
func (h reportHandlers) templateService(ctx context.Context, pid uuid.UUID) (*reports.TemplateService, error) {
	if err := requireKnownProject(ctx, h.projects, pid); err != nil {
		return nil, err
	}
	if h.deps.Templates == nil {
		return nil, errReportTemplatesUnavailable
	}
	return h.deps.Templates, nil
}

// base is the absolute loopback base for report links: the caller's base
// URL, else the root's fallback, else the default port.
func (h reportHandlers) base(ctx context.Context) string {
	if b := strings.TrimRight(CallerFrom(ctx).BaseURL, "/"); b != "" {
		return b
	}
	if b := strings.TrimRight(h.deps.fallbackBaseURL, "/"); b != "" {
		return b
	}
	return "http://127.0.0.1:" + strconv.Itoa(config.DefaultPort)
}

func (h reportHandlers) reportsPageURL(ctx context.Context, pid string) string {
	return h.base(ctx) + "/projects/" + pid + "/reports"
}

func (h reportHandlers) viewerURL(ctx context.Context, pid, rid string) string {
	return h.reportsPageURL(ctx, pid) + "/" + rid
}

func (h reportHandlers) sandboxURL(ctx context.Context, rid string) string {
	return h.base(ctx) + "/r/" + rid
}

func (h reportHandlers) shareURL(ctx context.Context, token string) string {
	return h.base(ctx) + reports.ShareResult{ShareToken: token}.ShareURL()
}

// reportAuthor stamps created_by server-side (D10): agent for SAM, mcp for
// every external MCP client. The model never supplies it.
func reportAuthor(ctx context.Context) reports.CreatedBy {
	if CallerFrom(ctx).IsSAM() {
		return reports.CreatedByAgent
	}
	return reports.CreatedByMCP
}

// checkTrimmedRunes checks the trimmed value, which is what the services store.
func checkTrimmedRunes(issues *InputIssues, path, value string, minRunes, maxRunes int) {
	checkRunes(issues, path, strings.TrimSpace(value), minRunes, maxRunes)
}

func reportIDProperty(description string) map[string]any {
	return map[string]any{"type": "string", "pattern": UUIDPattern, "description": description}
}

func reportMeta(pid, url string) map[string]any {
	m := map[string]any{"projectId": pid}
	if url != "" {
		m["url"] = url
	}
	return m
}

// ---------------------------------------------------------------------------
// Wire shapes.

type saveReportOutput struct {
	ReportID   string `json:"reportId"`
	Created    bool   `json:"created"`
	Title      string `json:"title"`
	HTMLBytes  int    `json:"htmlBytes"`
	CreatedBy  string `json:"createdBy"`
	ViewerURL  string `json:"viewerUrl"`
	SandboxURL string `json:"sandboxUrl"`
}

type reportSummaryDTO struct {
	ReportID   string  `json:"reportId"`
	Title      string  `json:"title"`
	Summary    string  `json:"summary"`
	HTMLBytes  int     `json:"htmlBytes"`
	Skill      *string `json:"skill"`
	TemplateID *string `json:"templateId"`
	CreatedBy  string  `json:"createdBy"`
	Shared     bool    `json:"shared"`
	SharedAt   *string `json:"sharedAt"`
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
}

type listReportsOutput struct {
	Reports    []reportSummaryDTO `json:"reports"`
	TotalCount int                `json:"totalCount"`
	Limit      int                `json:"limit"`
	Offset     int                `json:"offset"`
}

type getReportOutput struct {
	reportSummaryDTO
	HTML       *string `json:"html,omitempty"`
	ShareURL   *string `json:"shareUrl,omitempty"`
	SandboxURL string  `json:"sandboxUrl"`
}

type reportSharingOutput struct {
	ReportID      string  `json:"reportId"`
	Shared        bool    `json:"shared"`
	ShareURL      *string `json:"shareUrl,omitempty"`
	AlreadyShared bool    `json:"alreadyShared"`
}

type deleteReportOutput struct {
	Deleted  bool   `json:"deleted"`
	ReportID string `json:"reportId"`
}

type reportTemplateDTO struct {
	TemplateID   string `json:"templateId"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Instructions string `json:"instructions"`
	IsBuiltin    bool   `json:"isBuiltin"`
}

type listReportTemplatesOutput struct {
	Templates []reportTemplateDTO `json:"templates"`
	Remaining int                 `json:"remaining"`
}

type saveReportTemplateOutput struct {
	TemplateID string `json:"templateId"`
	Created    bool   `json:"created"`
	Name       string `json:"name"`
}

type deleteReportTemplateOutput struct {
	Deleted    bool   `json:"deleted"`
	TemplateID string `json:"templateId"`
}

// toReportSummary maps report metadata onto the list wire shape; summary is
// the stored description, previewed by the caller when needed.
func toReportSummary(m reports.ReportMetadata, summary string) reportSummaryDTO {
	dto := reportSummaryDTO{
		ReportID:  m.ID.String(),
		Title:     m.Title,
		Summary:   summary,
		HTMLBytes: m.SizeBytes,
		Skill:     m.Skill,
		CreatedBy: string(m.CreatedBy),
		Shared:    m.Shared,
		SharedAt:  formatOptionalTime(m.SharedAt),
		CreatedAt: formatTime(m.CreatedAt),
		UpdatedAt: formatTime(m.UpdatedAt),
	}
	if m.TemplateID != nil {
		id := m.TemplateID.String()
		dto.TemplateID = &id
	}
	return dto
}

func reportSummarySchemaProperties() map[string]any {
	return map[string]any{
		"reportId":   map[string]any{"type": "string"},
		"title":      map[string]any{"type": "string"},
		"summary":    map[string]any{"type": "string"},
		"htmlBytes":  map[string]any{"type": "integer", "description": "Stored HTML size in UTF-8 bytes."},
		"skill":      nullableString(),
		"templateId": nullableString(),
		"createdBy":  enumSchema([]string{string(reports.CreatedByUser), string(reports.CreatedByAgent), string(reports.CreatedByMCP)}, "Who saved the report."),
		"shared":     map[string]any{"type": "boolean"},
		"sharedAt":   nullableString(),
		"createdAt":  map[string]any{"type": "string"},
		"updatedAt":  map[string]any{"type": "string"},
	}
}

// ---------------------------------------------------------------------------
// save_report

type saveReportArgs struct {
	ProjectID  string  `json:"projectId"`
	Title      string  `json:"title"`
	Summary    string  `json:"summary"`
	HTML       string  `json:"html"`
	ReportID   *string `json:"reportId"`
	Skill      *string `json:"skill"`
	TemplateID *string `json:"templateId"`
}

func (h reportHandlers) saveReportTool() ToolDefinition {
	return ToolDefinition{
		Name:  "save_report",
		Title: "Save HTML report",
		Description: "Save a complete, self-contained HTML report to the project so the user can open it in the local Quasarank workbench. " +
			"Pass title (1 to 160 characters, unique per project), summary (1 to 2,000 characters of Markdown shown in report lists) and html: one complete document that contains <html and ends with </html>, at most 512,000 UTF-8 bytes (500 KiB). " +
			"Inline all CSS; scripts and external resources are blocked when the report is viewed. " +
			"Write the HTML as plain text, never inside a JavaScript template literal: an unescaped backtick or ${ cuts the output short, and a document that does not end with </html> is rejected. Literal backticks and ${ inside code samples are fine. " +
			"Omit reportId to create a report; pass an existing reportId to overwrite it in place (omitting skill or templateId keeps the stored values). " +
			"Returns the workbench viewerUrl and the session-authenticated sandboxUrl; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"title": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxReportTitleRunesMCP,
				"description": "Required. Report title, 1 to 160 characters, unique per project (case-insensitive).",
			},
			"summary": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxMCPSummaryRunes,
				"description": "Required. 1 to 2,000 characters of Markdown summarizing the findings; shown in report lists.",
			},
			"html": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxReportHTMLBytes,
				"description": "Required. The complete HTML document: contains <html and ends with </html>, at most 512,000 UTF-8 bytes.",
			},
			"reportId":   reportIDProperty("Optional. An existing report ID from list_reports to overwrite in place; omit to create a new report."),
			"skill":      map[string]any{"type": "string", "maxLength": reports.MaxSkillRunes, "pattern": reportSkillPattern.String(), "description": "Optional. Slug of the skill that produced the report, for example seo-report."},
			"templateId": reportIDProperty("Optional. ID of the report template the report follows, from list_report_templates."),
		}, "projectId", "title", "summary", "html"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"reportId":   map[string]any{"type": "string"},
			"created":    map[string]any{"type": "boolean", "description": "True for a new report, false for an overwrite."},
			"title":      map[string]any{"type": "string"},
			"htmlBytes":  map[string]any{"type": "integer"},
			"createdBy":  map[string]any{"type": "string"},
			"viewerUrl":  map[string]any{"type": "string", "description": "Local workbench page for the report."},
			"sandboxUrl": map[string]any{"type": "string", "description": "Session-authenticated sandboxed document URL."},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true, OpenWorldHint: true},
		Handler:           h.saveReport,
	}
}

func (h reportHandlers) saveReport(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in saveReportArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	checkTrimmedRunes(&issues, "title", in.Title, 1, reports.MaxReportTitleRunesMCP)
	checkTrimmedRunes(&issues, "summary", in.Summary, 1, reports.MaxMCPSummaryRunes)
	if strings.TrimSpace(in.HTML) == "" {
		issues.Add("html", "required")
	}
	reportID := parseOptionalUUIDArg(&issues, "reportId", in.ReportID)
	templateID := parseOptionalUUIDArg(&issues, "templateId", in.TemplateID)
	if in.Skill != nil && (utf8.RuneCountInString(*in.Skill) > reports.MaxSkillRunes || !reportSkillPattern.MatchString(*in.Skill)) {
		issues.Add("skill", "must be a lowercase slug of at most 64 characters")
	}
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.reportsService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	save := reports.SaveReportInput{
		ProjectID:   pid,
		ReportID:    reportID,
		Title:       in.Title,
		Description: in.Summary,
		HTML:        in.HTML,
		CreatedBy:   reportAuthor(ctx),
	}
	if in.Skill != nil {
		save.Skill = reports.Patch[string]{Set: true, Value: in.Skill}
	}
	if templateID != nil {
		save.TemplateID = reports.Patch[uuid.UUID]{Set: true, Value: templateID}
	}
	meta, created, err := svc.Save(ctx, save)
	if err != nil {
		return ToolOutput{}, err
	}
	p, rid := pid.String(), meta.ID.String()
	out := saveReportOutput{
		ReportID:   rid,
		Created:    created,
		Title:      meta.Title,
		HTMLBytes:  meta.SizeBytes,
		CreatedBy:  string(meta.CreatedBy),
		ViewerURL:  h.viewerURL(ctx, p, rid),
		SandboxURL: h.sandboxURL(ctx, rid),
	}
	verb := "Updated"
	if created {
		verb = "Saved new"
	}
	text := fmt.Sprintf("%s report %q (%s, %s bytes, created by %s).\nOpen it in the workbench: %s\nSandboxed document (local session only): %s",
		verb, out.Title, rid, groupThousands(out.HTMLBytes), out.CreatedBy, out.ViewerURL, out.SandboxURL)
	return ToolOutput{Text: text, StructuredContent: out, Meta: reportMeta(p, out.ViewerURL)}, nil
}

// ---------------------------------------------------------------------------
// list_reports

type listReportsArgs struct {
	ProjectID string `json:"projectId"`
	Limit     *int   `json:"limit"`
	Offset    *int   `json:"offset"`
}

func (h reportHandlers) listReportsTool() ToolDefinition {
	return ToolDefinition{
		Name:  "list_reports",
		Title: "List saved reports",
		Description: "List the project's saved HTML reports, most recently updated first: metadata and a 300-character summary preview only, never the HTML. " +
			"Pages with limit (1 to 100, default 20) and offset (default 0). Use get_report to read one report; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"limit":     intSchema("Optional. Page size, 1 to 100; default 20.", 1, reports.MaxListLimit),
			"offset":    intSchema("Optional. Reports to skip; default 0.", 0),
		}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"reports": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "object", "properties": reportSummarySchemaProperties()},
			},
			"totalCount": map[string]any{"type": "integer"},
			"limit":      map[string]any{"type": "integer"},
			"offset":     map[string]any{"type": "integer"},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler:           h.listReports,
	}
}

func (h reportHandlers) listReports(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in listReportsArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	checkIntRange(&issues, "limit", in.Limit, 1, reports.MaxListLimit)
	if in.Offset != nil && *in.Offset < 0 {
		issues.Add("offset", "must be 0 or greater")
	}
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.reportsService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	limit, offset := intOr(in.Limit, defaultReportListLimit), intOr(in.Offset, 0)
	items, total, err := svc.List(ctx, pid, limit, offset)
	if err != nil {
		return ToolOutput{}, err
	}
	out := listReportsOutput{Reports: make([]reportSummaryDTO, 0, len(items)), TotalCount: total, Limit: limit, Offset: offset}
	for _, m := range items {
		out.Reports = append(out.Reports, toReportSummary(m, TruncatePreview(m.Description)))
	}
	p := pid.String()
	return ToolOutput{Text: formatListReportsText(out), StructuredContent: out, Meta: reportMeta(p, h.reportsPageURL(ctx, p))}, nil
}

func formatListReportsText(out listReportsOutput) string {
	if out.TotalCount == 0 {
		return "No reports are saved in this project yet. Use save_report to store a complete HTML report."
	}
	if len(out.Reports) == 0 {
		return fmt.Sprintf("Reports: none at offset %d; the project has %d. Lower the offset.", out.Offset, out.TotalCount)
	}
	first, last := out.Offset+1, out.Offset+len(out.Reports)
	lines := []string{fmt.Sprintf("Reports %d-%d of %d. Summaries are 300-character previews; use get_report for one report.", first, last, out.TotalCount)}
	if last < out.TotalCount {
		lines = append(lines, fmt.Sprintf("More reports exist: pass offset=%d for the next page.", last))
	}
	rows := make([][]string, 0, len(out.Reports))
	for _, r := range out.Reports {
		rows = append(rows, []string{
			r.ReportID, TruncateCell(r.Title, reportListCellRunes), FormatCell(r.HTMLBytes), FormatCell(r.Shared),
			r.UpdatedAt, TruncateCell(r.Summary, reportListCellRunes),
		})
	}
	lines = append(lines, FormatTable([]string{"reportId", "title", "htmlBytes", "shared", "updatedAt", "summary"}, rows))
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// get_report

type getReportArgs struct {
	ProjectID   string `json:"projectId"`
	ReportID    string `json:"reportId"`
	IncludeHTML *bool  `json:"includeHtml"`
}

func (h reportHandlers) getReportTool() ToolDefinition {
	props := reportSummarySchemaProperties()
	props["html"] = map[string]any{"type": "string", "description": "The complete HTML document; present only with includeHtml:true."}
	props["shareUrl"] = map[string]any{"type": "string", "description": "Active local loopback revocable link; present only while the report is shared."}
	props["sandboxUrl"] = map[string]any{"type": "string", "description": "Session-authenticated sandboxed document URL."}
	return ToolDefinition{
		Name:  "get_report",
		Title: "Get saved report",
		Description: "Get one saved report's metadata, full summary, sharing state and links. The HTML document (up to 512,000 bytes) is included only with includeHtml:true. " +
			"While the report is shared, shareUrl is its active local loopback revocable link; sandboxUrl opens the report in the sandboxed local viewer; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":   ProjectIDProperty(),
			"reportId":    reportIDProperty("Required. Report ID from list_reports or save_report."),
			"includeHtml": map[string]any{"type": "boolean", "description": "Optional. Include the full HTML document; default false."},
		}, "projectId", "reportId"),
		OutputSchema:      OpenObjectSchema(props),
		Group:             reportsGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler:           h.getReport,
	}
}

func (h reportHandlers) getReport(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in getReportArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	rid := ParseUUIDArg(&issues, "reportId", in.ReportID)
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.reportsService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	includeHTML := in.IncludeHTML != nil && *in.IncludeHTML
	detail, err := svc.GetDetail(ctx, pid, rid, includeHTML)
	if err != nil {
		return ToolOutput{}, err
	}
	p, r := pid.String(), detail.Report.ID.String()
	out := getReportOutput{
		reportSummaryDTO: toReportSummary(detail.Report, detail.Report.Description),
		SandboxURL:       h.sandboxURL(ctx, r),
	}
	if includeHTML {
		html := ""
		if detail.HTML != nil {
			html = *detail.HTML
		}
		out.HTML = &html
	}
	if detail.ShareToken != nil {
		u := h.shareURL(ctx, *detail.ShareToken)
		out.ShareURL = &u
	}
	viewer := h.viewerURL(ctx, p, r)
	return ToolOutput{Text: formatGetReportText(out, viewer), StructuredContent: out, Meta: reportMeta(p, viewer)}, nil
}

// formatGetReportText puts the short summary and links first. The HTML is
// appended only when the whole text fits MCPTextCharBudget; otherwise the
// text points at structuredContent.html, which always holds the document.
func formatGetReportText(out getReportOutput, viewer string) string {
	lines := []string{
		fmt.Sprintf("Report %q (%s): %s bytes, created by %s, updated %s.", out.Title, out.ReportID, groupThousands(out.HTMLBytes), out.CreatedBy, out.UpdatedAt),
	}
	if out.ShareURL != nil {
		lines = append(lines, "Shared: yes. Local loopback revocable link: "+*out.ShareURL)
	} else {
		lines = append(lines, "Shared: no.")
	}
	lines = append(lines, "Workbench: "+viewer, "Sandboxed document (local session only): "+out.SandboxURL)
	if out.Summary != "" {
		lines = append(lines, "Summary:\n"+out.Summary)
	}
	if out.HTML == nil {
		lines = append(lines, "Pass includeHtml:true to fetch the HTML document.")
		return strings.Join(lines, "\n")
	}
	head := strings.Join(lines, "\n")
	intro := fmt.Sprintf("\nHTML document (%s bytes), also in structuredContent.html:\n", groupThousands(out.HTMLBytes))
	if utf8.RuneCountInString(head)+utf8.RuneCountInString(intro)+utf8.RuneCountInString(*out.HTML) <= MCPTextCharBudget {
		return head + intro + *out.HTML
	}
	return head + fmt.Sprintf("\nThe HTML document (%s bytes) is too long for this text output; read the complete document from structuredContent.html.", groupThousands(out.HTMLBytes))
}

// ---------------------------------------------------------------------------
// set_report_sharing

type setReportSharingArgs struct {
	ProjectID string `json:"projectId"`
	ReportID  string `json:"reportId"`
	Public    *bool  `json:"public"`
}

func (h reportHandlers) setReportSharingTool() ToolDefinition {
	return ToolDefinition{
		Name:  "set_report_sharing",
		Title: "Set report sharing",
		Description: "Turn a report's local loopback revocable link on (public:true) or off (public:false). " +
			"The link (http://127.0.0.1:<port>/r/share/<token>) opens without signing in, but only on this machine while Quasarank runs; it is not a public internet URL. " +
			"Turning sharing on while it is already on returns the same active link (alreadyShared:true) without breaking it; turning it off revokes the link at once, and turning it on again later mints a new one. " +
			"To share a report outside this machine, tell the user to export a standalone HTML file with `quasarank report export-html <report-id> --project <project-id> --output report.html`; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"reportId":  reportIDProperty("Required. Report ID from list_reports or save_report."),
			"public":    map[string]any{"type": "boolean", "description": "Required. true turns the local loopback link on; false revokes it."},
		}, "projectId", "reportId", "public"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"reportId":      map[string]any{"type": "string"},
			"shared":        map[string]any{"type": "boolean"},
			"shareUrl":      map[string]any{"type": "string", "description": "Active local loopback revocable link; present only while shared."},
			"alreadyShared": map[string]any{"type": "boolean", "description": "True when the link was already active and is returned unchanged."},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true, OpenWorldHint: true},
		Handler:           h.setReportSharing,
	}
}

func (h reportHandlers) setReportSharing(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in setReportSharingArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	rid := ParseUUIDArg(&issues, "reportId", in.ReportID)
	if in.Public == nil {
		issues.Add("public", "required")
	}
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.reportsService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	p, r := pid.String(), rid.String()
	meta := reportMeta(p, h.viewerURL(ctx, p, r))
	if !*in.Public {
		if _, err := svc.UnshareReport(ctx, pid, rid); err != nil {
			return ToolOutput{}, err
		}
		out := reportSharingOutput{ReportID: r}
		text := fmt.Sprintf("Sharing is off for report %s; any previous local loopback link now returns 404. Calling set_report_sharing with public:true later mints a new link.", r)
		return ToolOutput{Text: text, StructuredContent: out, Meta: meta}, nil
	}
	res, err := svc.ShareReport(ctx, pid, rid, false)
	if err != nil {
		return ToolOutput{}, err
	}
	u := h.shareURL(ctx, res.ShareToken)
	out := reportSharingOutput{ReportID: r, Shared: true, ShareURL: &u, AlreadyShared: res.AlreadyShared}
	state := "Sharing is on"
	if res.AlreadyShared {
		state = "Sharing was already on; the link is unchanged"
	}
	text := fmt.Sprintf("%s for report %s: %s\n"+
		"This is a local loopback revocable link: it opens only on this machine while Quasarank runs, and set_report_sharing with public:false revokes it. "+
		"To share the report outside this machine, export a standalone HTML file with `quasarank report export-html %s --project %s --output report.html`.", state, r, u, r, p)
	return ToolOutput{Text: text, StructuredContent: out, Meta: meta}, nil
}

// ---------------------------------------------------------------------------
// delete_report

type deleteReportArgs struct {
	ProjectID string `json:"projectId"`
	ReportID  string `json:"reportId"`
}

func (h reportHandlers) deleteReportTool() ToolDefinition {
	return ToolDefinition{
		Name:        "delete_report",
		Title:       "Delete saved report",
		Description: "Permanently delete a saved report from the project, including its share link. This cannot be undone; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"reportId":  reportIDProperty("Required. Report ID from list_reports."),
		}, "projectId", "reportId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"deleted":  map[string]any{"type": "boolean"},
			"reportId": map[string]any{"type": "string"},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true, OpenWorldHint: true},
		Handler:           h.deleteReport,
	}
}

func (h reportHandlers) deleteReport(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in deleteReportArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	rid := ParseUUIDArg(&issues, "reportId", in.ReportID)
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.reportsService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	if err := svc.Delete(ctx, pid, rid); err != nil {
		return ToolOutput{}, err
	}
	out := deleteReportOutput{Deleted: true, ReportID: rid.String()}
	return ToolOutput{Text: "Deleted report " + out.ReportID + ".", StructuredContent: out, Meta: reportMeta(pid.String(), "")}, nil
}

// ---------------------------------------------------------------------------
// list_report_templates

type listReportTemplatesArgs struct {
	ProjectID string `json:"projectId"`
}

func (h reportHandlers) listReportTemplatesTool() ToolDefinition {
	return ToolDefinition{
		Name:  "list_report_templates",
		Title: "List report templates",
		Description: "List the report templates available to the project: the built-in starter templates plus up to 10 templates saved for this project, each with its writing instructions, and the number of project template slots remaining. " +
			"Follow a template's instructions when writing a report, and pass its templateId to save_report; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
		}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"templates": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"templateId":   map[string]any{"type": "string"},
						"name":         map[string]any{"type": "string"},
						"description":  map[string]any{"type": "string"},
						"instructions": map[string]any{"type": "string"},
						"isBuiltin":    map[string]any{"type": "boolean", "description": "Built-in templates are read-only."},
					},
				},
			},
			"remaining": map[string]any{"type": "integer", "description": "Project template slots left (10 minus saved project templates)."},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler:           h.listReportTemplates,
	}
}

func (h reportHandlers) listReportTemplates(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in listReportTemplatesArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.templateService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	list, remaining, err := svc.List(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	out := listReportTemplatesOutput{Templates: make([]reportTemplateDTO, 0, len(list)), Remaining: remaining}
	builtins := 0
	rows := make([][]string, 0, len(list))
	for _, tmpl := range list {
		dto := reportTemplateDTO{
			TemplateID:   tmpl.ID.String(),
			Name:         tmpl.Name,
			Description:  tmpl.Description,
			Instructions: tmpl.Instructions,
			IsBuiltin:    tmpl.IsBuiltin,
		}
		if dto.IsBuiltin {
			builtins++
		}
		out.Templates = append(out.Templates, dto)
		rows = append(rows, []string{dto.TemplateID, TruncateCell(dto.Name, reportListCellRunes), FormatCell(dto.IsBuiltin), TruncateCell(dto.Description, reportListCellRunes)})
	}
	text := fmt.Sprintf("Report templates: %d (%d built-in, %d saved in this project); %d of %d project template slots remaining.\n"+
		"Full instructions are in structuredContent.templates[].instructions. Pass a templateId to save_report to record which template a report follows.\n%s",
		len(out.Templates), builtins, len(out.Templates)-builtins, remaining, reports.MaxTemplatesPerProject,
		FormatTable([]string{"templateId", "name", "builtin", "description"}, rows))
	return ToolOutput{Text: text, StructuredContent: out, Meta: reportMeta(pid.String(), "")}, nil
}

// ---------------------------------------------------------------------------
// save_report_template

type saveReportTemplateArgs struct {
	ProjectID    string  `json:"projectId"`
	TemplateID   *string `json:"templateId"`
	Name         string  `json:"name"`
	Description  string  `json:"description"`
	Instructions string  `json:"instructions"`
	HTMLTemplate *string `json:"htmlTemplate"`
}

func (h reportHandlers) saveReportTemplateTool() ToolDefinition {
	return ToolDefinition{
		Name:  "save_report_template",
		Title: "Save report template",
		Description: "Create or overwrite a reusable report template (a brief) for this project: name (1 to 120 characters, unique per project), description (1 to 300 characters), instructions (1 to 10,000 characters) " +
			"and an optional htmlTemplate starter document (up to 65,536 characters; when omitted on create, the built-in executive starter HTML is stored). " +
			"Omit templateId to create one (at most 10 per project); pass a project templateId to overwrite it. Built-in templates are read-only; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":  ProjectIDProperty(),
			"templateId": reportIDProperty("Optional. ID of a template saved for this project to overwrite; omit to create a new template."),
			"name": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxTemplateNameRunesMCP,
				"description": "Required. Template name, 1 to 120 characters, unique per project (case-insensitive).",
			},
			"description": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxTemplateDescriptionRunesMCP,
				"description": "Required. What the template is for, 1 to 300 characters.",
			},
			"instructions": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxTemplateInstructionsRunes,
				"description": "Required. Writing instructions for reports that follow the template, 1 to 10,000 characters.",
			},
			"htmlTemplate": map[string]any{
				"type": "string", "minLength": 1, "maxLength": reports.MaxTemplateHTMLRunes,
				"description": "Optional. Starter HTML document, up to 65,536 characters. Omit on create to store the built-in executive starter; omit on overwrite to keep the stored HTML.",
			},
		}, "projectId", "name", "description", "instructions"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"templateId": map[string]any{"type": "string"},
			"created":    map[string]any{"type": "boolean", "description": "True for a new template, false for an overwrite."},
			"name":       map[string]any{"type": "string"},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler:           h.saveReportTemplate,
	}
}

func (h reportHandlers) saveReportTemplate(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in saveReportTemplateArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	templateID := parseOptionalUUIDArg(&issues, "templateId", in.TemplateID)
	checkTrimmedRunes(&issues, "name", in.Name, 1, reports.MaxTemplateNameRunesMCP)
	checkTrimmedRunes(&issues, "description", in.Description, 1, reports.MaxTemplateDescriptionRunesMCP)
	checkTrimmedRunes(&issues, "instructions", in.Instructions, 1, reports.MaxTemplateInstructionsRunes)
	if in.HTMLTemplate != nil {
		if strings.TrimSpace(*in.HTMLTemplate) == "" {
			issues.Add("htmlTemplate", "must not be blank")
		} else {
			checkRunes(&issues, "htmlTemplate", *in.HTMLTemplate, 1, reports.MaxTemplateHTMLRunes)
		}
	}
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.templateService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	instructions := in.Instructions
	tmpl, created, err := svc.Save(ctx, reports.SaveTemplateInput{
		ProjectID:    pid,
		TemplateID:   templateID,
		Name:         in.Name,
		Description:  in.Description,
		Instructions: &instructions,
		HTMLTemplate: in.HTMLTemplate,
		CreatedBy:    reportAuthor(ctx),
	})
	if err != nil {
		return ToolOutput{}, err
	}
	out := saveReportTemplateOutput{TemplateID: tmpl.ID.String(), Created: created, Name: tmpl.Name}
	verb := "Updated"
	if created {
		verb = "Saved new"
	}
	text := fmt.Sprintf("%s report template %q (%s).", verb, out.Name, out.TemplateID)
	if created && in.HTMLTemplate == nil {
		text += " No htmlTemplate was given, so the built-in executive starter HTML was stored."
	}
	return ToolOutput{Text: text, StructuredContent: out, Meta: reportMeta(pid.String(), "")}, nil
}

// ---------------------------------------------------------------------------
// delete_report_template

type deleteReportTemplateArgs struct {
	ProjectID  string `json:"projectId"`
	TemplateID string `json:"templateId"`
}

func (h reportHandlers) deleteReportTemplateTool() ToolDefinition {
	return ToolDefinition{
		Name:  "delete_report_template",
		Title: "Delete report template",
		Description: "Permanently delete a report template saved for this project. Built-in templates cannot be deleted. " +
			"Reports that used the template keep their content and no longer reference it; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":  ProjectIDProperty(),
			"templateId": reportIDProperty("Required. ID of a template saved for this project, from list_report_templates."),
		}, "projectId", "templateId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"deleted":    map[string]any{"type": "boolean"},
			"templateId": map[string]any{"type": "string"},
		}),
		Group:             reportsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler:           h.deleteReportTemplate,
	}
}

func (h reportHandlers) deleteReportTemplate(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
	var in deleteReportTemplateArgs
	if err := DecodeArgs(args, &in); err != nil {
		return ToolOutput{}, err
	}
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	tid := ParseUUIDArg(&issues, "templateId", in.TemplateID)
	if err := issues.Err(); err != nil {
		return ToolOutput{}, err
	}
	svc, err := h.templateService(ctx, pid)
	if err != nil {
		return ToolOutput{}, err
	}
	if err := svc.Delete(ctx, pid, tid); err != nil {
		return ToolOutput{}, err
	}
	out := deleteReportTemplateOutput{Deleted: true, TemplateID: tid.String()}
	text := "Deleted report template " + out.TemplateID + ". Reports that used it keep their content and no longer reference a template."
	return ToolOutput{Text: text, StructuredContent: out, Meta: reportMeta(pid.String(), "")}, nil
}
