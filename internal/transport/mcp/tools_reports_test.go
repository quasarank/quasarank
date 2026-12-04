package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const reportToolsBaseURL = "http://127.0.0.1:7810"

var (
	reportToolsKeyA = bytes.Repeat([]byte{0x42}, 32)
	reportToolsKeyB = bytes.Repeat([]byte{0x17}, 32)

	reportShareURLPattern = regexp.MustCompile(`^http://127\.0\.0\.1:7810/r/share/[A-Za-z0-9_-]{32}$`)
)

var reportToolNames = []string{
	"save_report", "list_reports", "get_report", "set_report_sharing", "delete_report",
	"list_report_templates", "save_report_template", "delete_report_template",
}

// reportToolsFixture wires the reports group over real services on a temp
// SQLite database.
type reportToolsFixture struct {
	bundle    *db.Bundle
	projects  *projects.Service
	templates *reports.TemplateService
	reports   *reports.Service
	clock     *fakeclock.Clock
	reg       *Registry
}

func newReportToolsFixture(t *testing.T) *reportToolsFixture {
	t.Helper()
	bundle, _ := openMCPSQLiteBundle(t)
	f := &reportToolsFixture{
		bundle:   bundle,
		projects: projects.NewService(bundle.Projects),
		clock:    fakeclock.New(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)),
	}
	f.templates = reports.NewTemplateService(bundle.ReportTemplates, f.projects, f.clock.Now)
	f.reg = f.registryWithKey(t, reportToolsKeyA)
	return f
}

// registryWithKey builds a registry whose report service uses masterKey and
// sets f.reports to that service.
func (f *reportToolsFixture) registryWithKey(t *testing.T, masterKey []byte) *Registry {
	t.Helper()
	f.reports = reports.NewService(reports.ServiceDeps{
		Repo:      f.bundle.Reports,
		Templates: f.bundle.ReportTemplates,
		Projects:  f.projects,
		MasterKey: masterKey,
		Now:       f.clock.Now,
	})
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: f.projects},
		ReportsToolDeps: ReportsToolDeps{Reports: f.reports, Templates: f.templates},
		Logger:          discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	return reg
}

func (f *reportToolsFixture) newProject(t *testing.T) uuid.UUID {
	t.Helper()
	p, err := f.projects.Create(context.Background(), projects.CreateProjectInput{Name: "Reports tools " + uuid.NewString()[:8]})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return p.ID
}

func reportCallerCtx(source string) context.Context {
	return WithCaller(context.Background(), CallerInfo{Source: source, BaseURL: reportToolsBaseURL})
}

func invokeReportTool(t *testing.T, reg *Registry, ctx context.Context, tool string, args map[string]any) ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := reg.Invoke(ctx, tool, raw)
	if err != nil {
		t.Fatalf("Invoke(%s): %v", tool, err)
	}
	return out
}

func (f *reportToolsFixture) ok(t *testing.T, ctx context.Context, tool string, args map[string]any) map[string]any {
	t.Helper()
	out := invokeReportTool(t, f.reg, ctx, tool, args)
	if out.IsError {
		t.Fatalf("%s IsError: %q", tool, out.Text)
	}
	return genericMap(t, out.StructuredContent)
}

func (f *reportToolsFixture) code(t *testing.T, ctx context.Context, tool string, args map[string]any) (string, ToolOutput) {
	t.Helper()
	out := invokeReportTool(t, f.reg, ctx, tool, args)
	return errorCode(t, out), out
}

const reportToolsHTML = "<!doctype html><html><head><title>Q4</title></head><body><pre>echo `date` ${HOME}</pre></body></html>"

func saveReportToolArgs(pid uuid.UUID, title string) map[string]any {
	return map[string]any{
		"projectId": pid.String(),
		"title":     title,
		"summary":   "Quarterly organic search summary.",
		"html":      reportToolsHTML,
	}
}

func TestCallerInfo_IsSAM(t *testing.T) {
	if !(CallerInfo{Source: SourceSAM}).IsSAM() {
		t.Fatal("SourceSAM caller: IsSAM = false, want true")
	}
	if got := (CallerInfo{Source: SourceSAM}).Author(); got != projctx.AuthorSAM {
		t.Fatalf("SourceSAM Author = %q, want %q", got, projctx.AuthorSAM)
	}
	for _, src := range []string{SourceStdio, SourceHTTP, "", "SAM"} {
		c := CallerInfo{Source: src}
		if c.IsSAM() {
			t.Fatalf("%q caller: IsSAM = true, want false", src)
		}
		if got := c.Author(); got != projctx.AuthorMCP {
			t.Fatalf("%q Author = %q, want %q", src, got, projctx.AuthorMCP)
		}
	}
}

func TestReportsTools_SaveListGetShareDelete(t *testing.T) {
	f := newReportToolsFixture(t)
	ctx := reportCallerCtx(SourceStdio)
	pid := f.newProject(t)

	t.Run("save validation", func(t *testing.T) {
		args := saveReportToolArgs(pid, "Truncated")
		args["html"] = "<!doctype html><html><body><p>cut short"
		code, out := f.code(t, ctx, "save_report", args)
		if code != "validation_error" || !strings.Contains(out.Text, "template literal") {
			t.Fatalf("missing </html>: code %q text %q, want validation_error with a template literal hint", code, out.Text)
		}

		if code, out := f.code(t, ctx, "save_report", saveReportToolArgs(pid, strings.Repeat("t", 161))); code != "input_validation" {
			t.Fatalf("161-rune title: code %q (%q), want input_validation", code, out.Text)
		}
		long := saveReportToolArgs(pid, "Long summary")
		long["summary"] = strings.Repeat("s", 2001)
		if code, out := f.code(t, ctx, "save_report", long); code != "input_validation" {
			t.Fatalf("2,001-rune summary: code %q (%q), want input_validation", code, out.Text)
		}
		empty := saveReportToolArgs(pid, "Empty summary")
		empty["summary"] = "  "
		if code, _ := f.code(t, ctx, "save_report", empty); code != "input_validation" {
			t.Fatalf("blank summary: code %q, want input_validation", code)
		}
		badID := saveReportToolArgs(pid, "Bad id")
		badID["reportId"] = "not-a-uuid"
		if code, _ := f.code(t, ctx, "save_report", badID); code != "input_validation" {
			t.Fatalf("malformed reportId: code %q, want input_validation", code)
		}
		big := saveReportToolArgs(pid, "Too big")
		big["html"] = "<html><body>" + strings.Repeat("a", reports.MaxReportHTMLBytes) + "</body></html>"
		if code, out := f.code(t, ctx, "save_report", big); code != "validation_error" || !strings.Contains(out.Text, "500 KiB") {
			t.Fatalf("oversized html: code %q text %q, want validation_error naming 500 KiB", code, out.Text)
		}
		if code, _ := f.code(t, ctx, "save_report", saveReportToolArgs(uuid.New(), "Unknown project")); code != "not_found" {
			t.Fatalf("unknown project: code %q, want not_found", code)
		}
	})

	title160 := strings.Repeat("t", 160)
	out := invokeReportTool(t, f.reg, ctx, "save_report", saveReportToolArgs(pid, title160))
	if out.IsError {
		t.Fatalf("160-rune title: %q", out.Text)
	}
	if out.Meta["projectId"] != pid.String() {
		t.Fatalf("Meta projectId = %v, want %s", out.Meta["projectId"], pid)
	}
	sc := genericMap(t, out.StructuredContent)
	if _, has := sc["projectId"]; has {
		t.Fatalf("save_report structured content carries projectId: %v", sc)
	}
	rid, _ := sc["reportId"].(string)
	if _, err := uuid.Parse(rid); err != nil {
		t.Fatalf("reportId = %q, want a UUID", rid)
	}
	wantSave := map[string]any{
		"reportId":   rid,
		"created":    true,
		"title":      title160,
		"htmlBytes":  float64(len(reportToolsHTML)),
		"createdBy":  "mcp",
		"viewerUrl":  reportToolsBaseURL + "/projects/" + pid.String() + "/reports/" + rid,
		"sandboxUrl": reportToolsBaseURL + "/r/" + rid,
	}
	if !jsonEqual(t, sc, wantSave) {
		t.Fatalf("save_report = %v, want %v", sc, wantSave)
	}
	if out.Meta["url"] != wantSave["viewerUrl"] {
		t.Fatalf("Meta url = %v, want the viewer URL", out.Meta["url"])
	}
	if !strings.Contains(out.Text, rid) || !strings.Contains(out.Text, wantSave["viewerUrl"].(string)) {
		t.Fatalf("save text %q lacks the report id or viewer URL", out.Text)
	}

	t.Run("agent author for SAM callers", func(t *testing.T) {
		sam := f.ok(t, reportCallerCtx(SourceSAM), "save_report", saveReportToolArgs(pid, "Agent report"))
		if sam["createdBy"] != "agent" {
			t.Fatalf("SAM createdBy = %v, want agent", sam["createdBy"])
		}
	})

	t.Run("overwrite keeps the id and author", func(t *testing.T) {
		args := saveReportToolArgs(pid, title160)
		args["reportId"] = rid
		args["skill"] = "seo-report"
		again := f.ok(t, reportCallerCtx(SourceSAM), "save_report", args)
		if again["created"] != false || again["reportId"] != rid || again["createdBy"] != "mcp" {
			t.Fatalf("overwrite = %v, want created false, same id, createdBy mcp", again)
		}
	})

	longSummary := strings.Repeat("Pipeline", 60) // 480 runes, no space at the cut
	longArgs := saveReportToolArgs(pid, "Long preview")
	longArgs["summary"] = longSummary
	f.ok(t, ctx, "save_report", longArgs)

	t.Run("list", func(t *testing.T) {
		out := invokeReportTool(t, f.reg, ctx, "list_reports", map[string]any{"projectId": pid.String()})
		if out.IsError {
			t.Fatalf("list_reports: %q", out.Text)
		}
		list := genericMap(t, out.StructuredContent)
		if list["totalCount"] != float64(3) || list["limit"] != float64(20) || list["offset"] != float64(0) {
			t.Fatalf("list paging = %v, want totalCount 3, limit 20, offset 0", list)
		}
		items, _ := list["reports"].([]any)
		if len(items) != 3 {
			t.Fatalf("reports = %d items, want 3", len(items))
		}
		wantKeys := []string{"createdAt", "createdBy", "htmlBytes", "reportId", "shared", "sharedAt", "skill", "summary", "templateId", "title", "updatedAt"}
		sawPreview := false
		for _, it := range items {
			m := it.(map[string]any)
			if got := sortedKeys(m); !slices.Equal(got, wantKeys) {
				t.Fatalf("report keys = %v, want %v", got, wantKeys)
			}
			summary := m["summary"].(string)
			if m["title"] == "Long preview" {
				sawPreview = true
				want := TruncatePreview(longSummary)
				if summary != want || utf8.RuneCountInString(summary) != PreviewCharLimit+1 || !strings.HasSuffix(summary, "…") {
					t.Fatalf("preview = %q (%d runes), want TruncatePreview output %q", summary, utf8.RuneCountInString(summary), want)
				}
			}
		}
		if !sawPreview {
			t.Fatal("list_reports lacks the long-summary report")
		}
		if strings.Contains(string(mustJSON(t, out.StructuredContent)), reportToolsHTML) {
			t.Fatal("list_reports leaked report HTML")
		}

		page := f.ok(t, ctx, "list_reports", map[string]any{"projectId": pid.String(), "limit": 1, "offset": 1})
		if n := len(page["reports"].([]any)); n != 1 || page["totalCount"] != float64(3) {
			t.Fatalf("page = %v, want 1 report of 3", page)
		}
		for _, bad := range []map[string]any{
			{"projectId": pid.String(), "limit": 101},
			{"projectId": pid.String(), "limit": 0},
			{"projectId": pid.String(), "offset": -1},
		} {
			if code, out := f.code(t, ctx, "list_reports", bad); code != "input_validation" {
				t.Fatalf("list_reports %v: code %q (%q), want input_validation", bad, code, out.Text)
			}
		}
	})

	t.Run("get", func(t *testing.T) {
		got := f.ok(t, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": rid})
		if _, has := got["html"]; has {
			t.Fatal("get_report without includeHtml returned html")
		}
		if _, has := got["shareUrl"]; has || got["shared"] != false {
			t.Fatalf("unshared get_report = %v, want shared false and no shareUrl", got)
		}
		if got["sandboxUrl"] != reportToolsBaseURL+"/r/"+rid || got["htmlBytes"] != float64(len(reportToolsHTML)) || got["skill"] != "seo-report" {
			t.Fatalf("get_report = %v", got)
		}
		withHTML := invokeReportTool(t, f.reg, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": rid, "includeHtml": true})
		if withHTML.IsError {
			t.Fatalf("get_report includeHtml: %q", withHTML.Text)
		}
		if genericMap(t, withHTML.StructuredContent)["html"] != reportToolsHTML {
			t.Fatal("get_report includeHtml did not return the stored HTML")
		}
		if idx := strings.Index(withHTML.Text, "<!doctype html>"); idx < 0 || idx < strings.Index(withHTML.Text, rid) {
			t.Fatalf("includeHtml text %q must put the summary before the HTML", withHTML.Text)
		}
	})

	t.Run("get with a large document keeps hints in the text budget", func(t *testing.T) {
		args := saveReportToolArgs(pid, "Large report")
		args["html"] = "<html><body>" + strings.Repeat("x", 300_000) + "</body></html>"
		big := f.ok(t, ctx, "save_report", args)
		out := invokeReportTool(t, f.reg, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": big["reportId"], "includeHtml": true})
		if out.IsError {
			t.Fatalf("large get_report: %q", out.Text)
		}
		if utf8.RuneCountInString(out.Text) > MCPTextCharBudget || strings.Contains(out.Text, strings.Repeat("x", 1000)) {
			t.Fatalf("large get_report text has %d runes, want a summary without the HTML", utf8.RuneCountInString(out.Text))
		}
		if !strings.Contains(out.Text, "structuredContent.html") {
			t.Fatalf("large get_report text %q does not point at structuredContent.html", out.Text)
		}
		if len(genericMap(t, out.StructuredContent)["html"].(string)) != len(args["html"].(string)) {
			t.Fatal("large get_report structured html is incomplete")
		}
	})

	t.Run("share", func(t *testing.T) {
		first := invokeReportTool(t, f.reg, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": true})
		if first.IsError {
			t.Fatalf("share: %q", first.Text)
		}
		s1 := genericMap(t, first.StructuredContent)
		url1, _ := s1["shareUrl"].(string)
		if s1["shared"] != true || s1["alreadyShared"] != false || !reportShareURLPattern.MatchString(url1) || s1["reportId"] != rid {
			t.Fatalf("first share = %v", s1)
		}
		if !strings.Contains(first.Text, "local loopback revocable link") || !strings.Contains(first.Text, "quasarank report export-html "+rid+" --project "+pid.String()) {
			t.Fatalf("share text %q lacks the loopback framing or the export hint", first.Text)
		}
		s2 := f.ok(t, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": true})
		if s2["alreadyShared"] != true || s2["shareUrl"] != url1 {
			t.Fatalf("second share = %v, want alreadyShared true and the same URL %s", s2, url1)
		}
		got := f.ok(t, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": rid})
		if got["shared"] != true || got["shareUrl"] != url1 {
			t.Fatalf("shared get_report = %v, want shareUrl %s", got, url1)
		}
		off := f.ok(t, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": false})
		if _, has := off["shareUrl"]; has || off["shared"] != false {
			t.Fatalf("unshare = %v, want shared false and no shareUrl", off)
		}
		got = f.ok(t, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": rid})
		if _, has := got["shareUrl"]; has || got["shared"] != false {
			t.Fatalf("get_report after unshare = %v", got)
		}
		if code, _ := f.code(t, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid}); code != "input_validation" {
			t.Fatalf("missing public: code %q, want input_validation", code)
		}
	})

	t.Run("delete", func(t *testing.T) {
		del := f.ok(t, ctx, "delete_report", map[string]any{"projectId": pid.String(), "reportId": rid})
		if !jsonEqual(t, del, map[string]any{"deleted": true, "reportId": rid}) {
			t.Fatalf("delete_report = %v", del)
		}
		if code, _ := f.code(t, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": rid}); code != "not_found" {
			t.Fatalf("get after delete: code %q, want not_found", code)
		}
		if code, _ := f.code(t, ctx, "delete_report", map[string]any{"projectId": pid.String(), "reportId": rid}); code != "not_found" {
			t.Fatalf("second delete: code %q, want not_found", code)
		}
	})
}

// TestReportsTools_UnreadableShareTokenIsCleanError covers a share token that
// no longer decrypts (a master key change): get_report and set_report_sharing
// answer a clean share_link_unreadable code with the recovery path, and
// turning sharing off then on mints a new link.
func TestReportsTools_UnreadableShareTokenIsCleanError(t *testing.T) {
	f := newReportToolsFixture(t)
	ctx := reportCallerCtx(SourceHTTP)
	pid := f.newProject(t)
	rid := f.ok(t, ctx, "save_report", saveReportToolArgs(pid, "Key change"))["reportId"]
	oldURL := f.ok(t, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": true})["shareUrl"]

	f.reg = f.registryWithKey(t, reportToolsKeyB)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"get_report", map[string]any{"projectId": pid.String(), "reportId": rid}},
		{"set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": true}},
	} {
		code, out := f.code(t, ctx, tc.tool, tc.args)
		if code != "share_link_unreadable" {
			t.Fatalf("%s: code %q (%q), want share_link_unreadable", tc.tool, code, out.Text)
		}
		lower := strings.ToLower(out.Text)
		for _, leak := range []string{"cipher", "decrypt secret", "authentication", "gcm"} {
			if strings.Contains(lower, leak) {
				t.Fatalf("%s text %q leaks crypto detail %q", tc.tool, out.Text, leak)
			}
		}
		if !strings.Contains(out.Text, "public:false") || !strings.Contains(out.Text, "public:true") {
			t.Fatalf("%s text %q lacks the recovery path", tc.tool, out.Text)
		}
	}

	f.ok(t, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": false})
	fresh := f.ok(t, ctx, "set_report_sharing", map[string]any{"projectId": pid.String(), "reportId": rid, "public": true})
	if fresh["alreadyShared"] != false || fresh["shareUrl"] == oldURL || !reportShareURLPattern.MatchString(fresh["shareUrl"].(string)) {
		t.Fatalf("re-share after key change = %v, want a new link", fresh)
	}
	if got := f.ok(t, ctx, "get_report", map[string]any{"projectId": pid.String(), "reportId": rid}); got["shareUrl"] != fresh["shareUrl"] {
		t.Fatalf("get_report after re-share = %v", got)
	}
}

func TestReportTemplateTools_ListSaveDelete(t *testing.T) {
	f := newReportToolsFixture(t)
	ctx := reportCallerCtx(SourceStdio)
	pid := f.newProject(t)

	list := f.ok(t, ctx, "list_report_templates", map[string]any{"projectId": pid.String()})
	templates, _ := list["templates"].([]any)
	if len(templates) != 3 || list["remaining"] != float64(10) {
		t.Fatalf("list_report_templates = %d templates, remaining %v; want 3 built-ins and 10", len(templates), list["remaining"])
	}
	wantKeys := []string{"description", "instructions", "isBuiltin", "name", "templateId"}
	for _, it := range templates {
		m := it.(map[string]any)
		if got := sortedKeys(m); !slices.Equal(got, wantKeys) || m["isBuiltin"] != true {
			t.Fatalf("built-in template = %v, want keys %v and isBuiltin true", m, wantKeys)
		}
	}
	if templates[0].(map[string]any)["templateId"] != reports.BuiltinExecutiveTemplateID {
		t.Fatalf("first template = %v, want %s", templates[0], reports.BuiltinExecutiveTemplateID)
	}

	args := func(name string) map[string]any {
		return map[string]any{
			"projectId":    pid.String(),
			"name":         name,
			"description":  "Monthly B2B SaaS pipeline report.",
			"instructions": "Lead with pipeline-sourced organic sessions.",
		}
	}
	if code, out := f.code(t, ctx, "save_report_template", args(strings.Repeat("n", 121))); code != "input_validation" {
		t.Fatalf("121-rune name: code %q (%q), want input_validation", code, out.Text)
	}
	noInstr := args("No instructions")
	delete(noInstr, "instructions")
	if code, _ := f.code(t, ctx, "save_report_template", noInstr); code != "input_validation" {
		t.Fatalf("missing instructions: code %q, want input_validation", code)
	}
	longDesc := args("Long description")
	longDesc["description"] = strings.Repeat("d", 301)
	if code, _ := f.code(t, ctx, "save_report_template", longDesc); code != "input_validation" {
		t.Fatalf("301-rune description: code %q, want input_validation", code)
	}

	name120 := strings.Repeat("n", 120)
	saved := f.ok(t, ctx, "save_report_template", args(name120))
	tid, _ := saved["templateId"].(string)
	if saved["created"] != true || saved["name"] != name120 {
		t.Fatalf("save_report_template = %v", saved)
	}
	stored, err := f.templates.Resolve(context.Background(), pid, uuid.MustParse(tid))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	starter, err := f.templates.Resolve(context.Background(), pid, uuid.MustParse(reports.BuiltinExecutiveTemplateID))
	if err != nil {
		t.Fatalf("Resolve built-in: %v", err)
	}
	if stored.HTMLTemplate != starter.HTMLTemplate || stored.CreatedBy != reports.CreatedByMCP {
		t.Fatalf("stored template created_by %q, starter HTML copied %v; want mcp and true", stored.CreatedBy, stored.HTMLTemplate == starter.HTMLTemplate)
	}
	if code, _ := f.code(t, ctx, "save_report_template", args(name120)); code != "conflict" {
		t.Fatalf("duplicate name: code %q, want conflict", code)
	}

	over := args("Renamed template")
	over["templateId"] = tid
	over["htmlTemplate"] = "<html><body>{{content}}</body></html>"
	if again := f.ok(t, reportCallerCtx(SourceSAM), "save_report_template", over); again["created"] != false || again["templateId"] != tid {
		t.Fatalf("overwrite = %v", again)
	}

	agent := f.ok(t, reportCallerCtx(SourceSAM), "save_report_template", args("Agent template"))
	if tmpl, err := f.templates.Resolve(context.Background(), pid, uuid.MustParse(agent["templateId"].(string))); err != nil || tmpl.CreatedBy != reports.CreatedByAgent {
		t.Fatalf("SAM template created_by = %q (%v), want agent", tmpl.CreatedBy, err)
	}

	if after := f.ok(t, ctx, "list_report_templates", map[string]any{"projectId": pid.String()}); after["remaining"] != float64(8) || len(after["templates"].([]any)) != 5 {
		t.Fatalf("list after two saves = %v templates, remaining %v", len(after["templates"].([]any)), after["remaining"])
	}

	if code, _ := f.code(t, ctx, "delete_report_template", map[string]any{"projectId": pid.String(), "templateId": reports.BuiltinExecutiveTemplateID}); code != "conflict" {
		t.Fatalf("delete built-in: code %q, want conflict", code)
	}
	del := f.ok(t, ctx, "delete_report_template", map[string]any{"projectId": pid.String(), "templateId": tid})
	if !jsonEqual(t, del, map[string]any{"deleted": true, "templateId": tid}) {
		t.Fatalf("delete_report_template = %v", del)
	}
	if code, _ := f.code(t, ctx, "delete_report_template", map[string]any{"projectId": pid.String(), "templateId": tid}); code != "not_found" {
		t.Fatalf("second delete: code %q, want not_found", code)
	}
}

func TestReportsTools_AnnotationsAndDescriptions(t *testing.T) {
	if got := defNames(ReportTools(ReportsToolDeps{}, nil)); !slices.Equal(got, reportToolNames) {
		t.Fatalf("ReportTools order = %v, want %v", got, reportToolNames)
	}
	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	listed := reg.List(ListOptions{Groups: []string{"reports"}})
	if len(listed) != len(reportToolNames) {
		t.Fatalf("reports group lists %v, want %v", defNames(listed), reportToolNames)
	}
	type row struct {
		ann   ToolAnnotations
		write bool
	}
	want := map[string]row{
		"save_report":            {ToolAnnotations{DestructiveHint: true, OpenWorldHint: true}, true},
		"list_reports":           {ToolAnnotations{ReadOnlyHint: true}, false},
		"get_report":             {ToolAnnotations{ReadOnlyHint: true}, false},
		"set_report_sharing":     {ToolAnnotations{DestructiveHint: true, OpenWorldHint: true}, true},
		"delete_report":          {ToolAnnotations{DestructiveHint: true, OpenWorldHint: true}, true},
		"list_report_templates":  {ToolAnnotations{ReadOnlyHint: true}, false},
		"save_report_template":   {ToolAnnotations{DestructiveHint: true}, true},
		"delete_report_template": {ToolAnnotations{DestructiveHint: true}, true},
	}
	for _, def := range listed {
		w, ok := want[def.Name]
		if !ok {
			t.Errorf("unexpected reports tool %q", def.Name)
			continue
		}
		if def.Annotations == nil || *def.Annotations != w.ann {
			t.Errorf("%s: annotations = %+v, want %+v", def.Name, def.Annotations, w.ann)
		}
		if def.IsWrite != w.write || !def.RequiresProjectID || def.IsWidget || def.WidgetSource {
			t.Errorf("%s: IsWrite %v RequiresProjectID %v IsWidget %v WidgetSource %v", def.Name, def.IsWrite, def.RequiresProjectID, def.IsWidget, def.WidgetSource)
		}
		input := schemaObject(t, def.InputSchema)
		required, _ := input["required"].([]any)
		if !slices.Contains(required, any("projectId")) {
			t.Errorf("%s: input schema does not require projectId: %v", def.Name, required)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", def.Name)
		}
		if strings.TrimSpace(def.Title) == "" {
			t.Errorf("%s: empty title", def.Name)
		}
	}
	byName := func(name string) ToolDefinition { return findDef(t, listed, name) }
	saveDesc := byName("save_report").Description
	for _, s := range []string{"backtick", "${", "</html>", "512,000"} {
		if !strings.Contains(saveDesc, s) {
			t.Errorf("save_report description lacks %q", s)
		}
	}
	shareDesc := byName("set_report_sharing").Description
	for _, s := range []string{"local loopback revocable link", "quasarank report export-html <report-id> --project <project-id>"} {
		if !strings.Contains(shareDesc, s) {
			t.Errorf("set_report_sharing description lacks %q", s)
		}
	}
	wantRequired := map[string][]string{
		"save_report":            {"projectId", "title", "summary", "html"},
		"list_reports":           {"projectId"},
		"get_report":             {"projectId", "reportId"},
		"set_report_sharing":     {"projectId", "reportId", "public"},
		"delete_report":          {"projectId", "reportId"},
		"list_report_templates":  {"projectId"},
		"save_report_template":   {"projectId", "name", "description", "instructions"},
		"delete_report_template": {"projectId", "templateId"},
	}
	for name, req := range wantRequired {
		got, _ := schemaObject(t, byName(name).InputSchema)["required"].([]any)
		gotNames := make([]string, 0, len(got))
		for _, r := range got {
			gotNames = append(gotNames, r.(string))
		}
		slices.Sort(gotNames)
		wantSorted := slices.Clone(req)
		slices.Sort(wantSorted)
		if !slices.Equal(gotNames, wantSorted) {
			t.Errorf("%s: required = %v, want %v", name, gotNames, wantSorted)
		}
	}
}

// TestProjectContextTool_ReportTemplatesIDs covers spec 4.1 touchpoint 4 (G8c):
// get_project_context returns {id, name, description} per report template,
// and the output schema declares those item properties.
func TestProjectContextTool_ReportTemplatesIDs(t *testing.T) {
	bundle, _ := openMCPSQLiteBundle(t)
	projSvc := projects.NewService(bundle.Projects)
	templates := reports.NewTemplateService(bundle.ReportTemplates, projSvc, time.Now)
	ctxSvc := projctx.NewService(bundle.Context, projSvc, projctx.WithReportTemplates(templates))
	reg, err := NewRegistry(RegistryOptions{Logger: discardLogger()}, ProjectTools(ProjectToolDeps{Projects: projSvc, Context: ctxSvc})...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	p, err := projSvc.Create(context.Background(), projects.CreateProjectInput{Name: "Context templates"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	out := invokeReportTool(t, reg, mcpCallerCtx(), "get_project_context", map[string]any{"projectId": p.ID.String()})
	if out.IsError {
		t.Fatalf("get_project_context: %q", out.Text)
	}
	items, _ := genericMap(t, out.StructuredContent)["reportTemplates"].([]any)
	if len(items) != 3 {
		t.Fatalf("reportTemplates = %v, want the 3 built-ins", items)
	}
	first := items[0].(map[string]any)
	if first["id"] != reports.BuiltinExecutiveTemplateID || first["name"] == "" || first["description"] == "" || len(first) != 3 {
		t.Fatalf("reportTemplates[0] = %v, want {id: %s, name, description}", first, reports.BuiltinExecutiveTemplateID)
	}

	def := findDef(t, reg.List(ListOptions{}), "get_project_context")
	props := schemaObject(t, def.OutputSchema)["properties"].(map[string]any)
	itemProps, _ := props["reportTemplates"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	for _, k := range []string{"id", "name", "description"} {
		if _, ok := itemProps[k]; !ok {
			t.Errorf("reportTemplates item schema lacks %q: %v", k, itemProps)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// jsonEqual compares two values by their JSON encoding.
func jsonEqual(t *testing.T, got, want any) bool {
	t.Helper()
	return bytes.Equal(mustJSON(t, generic(t, got)), mustJSON(t, generic(t, want)))
}
