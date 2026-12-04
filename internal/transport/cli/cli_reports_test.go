package cli_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/transport/cli"
)

const reportsCLIDocsLine = "Docs & deployment guide: https://" + "quasarank" + ".com/docs"

var (
	reportsCLISavedRe    = regexp.MustCompile(`^Saved report ([0-9a-f-]{36}) \((.+), (\d+) B\)\n$`)
	reportsCLIShareRe    = regexp.MustCompile(`^Local share URL: /r/share/([A-Za-z0-9_-]{32}) \(use 'quasarank report export-html' for external sharing\)\n$`)
	reportsCLIExportRe   = regexp.MustCompile(`^Exported (\d+) B to (.+)\n$`)
	reportsCLITemplateRe = regexp.MustCompile(`^Saved template ([0-9a-f-]{36}) \((.+)\)\n$`)
	reportsCLIEmbedRe    = regexp.MustCompile(`^Created embed ([0-9a-f-]{36}) \(rank_overview\) -> /e/([A-Za-z0-9_-]{32})\n$`)
)

// headerFields returns the whitespace-separated fields of the first line.
func headerFields(out string) []string {
	first, _, _ := strings.Cut(out, "\n")
	return strings.Fields(first)
}

// TestCLI_DashboardReportTemplateEmbedCommands is the CLI half of Gate G7:
// dashboard, report list|save|get|export-html|delete|share, template
// list|save|delete and embed create|list|revoke in text and JSON, sole-project
// resolution, tokens only where the contract prints them, and the docs footer
// exactly once in help and never in JSON.
func TestCLI_DashboardReportTemplateEmbedCommands(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "Reports CLI", "example.com")
	var jsonOutputs []string

	mustRun := func(args ...string) (string, string) {
		t.Helper()
		stdout, stderr, err := env.run(t, args...)
		if err != nil {
			t.Fatalf("%v: %v (stderr=%s)", args, err, stderr)
		}
		if slices.Contains(args, "json") {
			jsonOutputs = append(jsonOutputs, stdout, stderr)
		}
		return stdout, stderr
	}
	mustJSON := func(out string, v any) {
		t.Helper()
		if err := json.Unmarshal([]byte(out), v); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
	}
	wantExit := func(code int, args ...string) string {
		t.Helper()
		_, stderr, err := env.run(t, args...)
		if got := cli.ExitCode(err); got != code {
			t.Fatalf("%v exit = %d (err=%v, stderr=%s), want %d", args, got, err, stderr, code)
		}
		return err.Error()
	}

	// dashboard: the sole project resolves without --project.
	text, _ := mustRun("dashboard")
	for _, want := range []string{"Audit", "Search", "Rank", "AI Visibility", "NOT CONFIGURED"} {
		if !strings.Contains(text, want) {
			t.Fatalf("dashboard text lacks %q:\n%s", want, text)
		}
	}
	out, _ := mustRun("dashboard", "--refresh", "--format", "json")
	var dash struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		Cards map[string]json.RawMessage `json:"cards"`
	}
	mustJSON(out, &dash)
	if dash.Project.ID != projectID || len(dash.Cards) != 4 {
		t.Fatalf("dashboard json = project %s, %d cards", dash.Project.ID, len(dash.Cards))
	}
	for _, k := range []string{"audit", "search", "rank", "ai_vis"} {
		if _, ok := dash.Cards[k]; !ok {
			t.Fatalf("dashboard json lacks card %q: %s", k, out)
		}
	}

	// report save: --file, JSON, --stdin and an overwrite through --id.
	dir := t.TempDir()
	html := "<!doctype html><html><body><h1>Q4 SEO review</h1></body></html>"
	reportPath := filepath.Join(dir, "r.html")
	if err := os.WriteFile(reportPath, []byte(html), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	out, _ = mustRun("report", "save", "--project", projectID, "--file", reportPath, "--title", "T")
	m := reportsCLISavedRe.FindStringSubmatch(out)
	if m == nil || m[2] != "T" || m[3] != strconv.Itoa(len(html)) {
		t.Fatalf("report save output = %q, want Saved report <uuid> (T, %d B)", out, len(html))
	}
	reportID := m[1]
	out, _ = mustRun("report", "save", "--file", reportPath, "--title", "Second", "--description", "D", "--format", "json")
	var saved struct {
		Report  reports.ReportMetadata `json:"report"`
		Created bool                   `json:"created"`
	}
	mustJSON(out, &saved)
	if !saved.Created || saved.Report.CreatedBy != reports.CreatedByUser || saved.Report.Description != "D" {
		t.Fatalf("report save json = %+v", saved)
	}
	secondID := saved.Report.ID.String()
	stdout, stderr, err := env.runStdin(t, "<html><body>stdin</body></html>", "report", "save", "--stdin", "--title", "From stdin")
	if err != nil || reportsCLISavedRe.FindStringSubmatch(stdout) == nil {
		t.Fatalf("report save --stdin = %q, %v (stderr=%s)", stdout, err, stderr)
	}
	out, _ = mustRun("report", "save", "--id", secondID, "--file", reportPath, "--title", "Second renamed", "--format", "json")
	mustJSON(out, &saved)
	if saved.Created || saved.Report.ID.String() != secondID || saved.Report.Title != "Second renamed" {
		t.Fatalf("report overwrite json = %+v", saved)
	}
	wantExit(2, "report", "save", "--title", "No body")
	wantExit(2, "report", "save", "--title", "Both", "--file", reportPath, "--stdin")

	// report list.
	out, _ = mustRun("report", "list")
	if got := headerFields(out); !slices.Equal(got, []string{"ID", "TITLE", "SIZE_BYTES", "SHARED", "UPDATED_AT"}) {
		t.Fatalf("report list header = %v:\n%s", got, out)
	}
	if !strings.Contains(out, reportID) || !strings.Contains(out, "Second renamed") {
		t.Fatalf("report list text lacks the reports:\n%s", out)
	}
	out, _ = mustRun("report", "list", "--limit", "2", "--format", "json")
	var list struct {
		Reports    []map[string]any `json:"reports"`
		TotalCount int              `json:"total_count"`
		Remaining  int              `json:"remaining"`
	}
	mustJSON(out, &list)
	if len(list.Reports) != 2 || list.TotalCount != 3 || list.Remaining != reports.MaxReportsPerProject-3 {
		t.Fatalf("report list json = %d reports, total %d, remaining %d", len(list.Reports), list.TotalCount, list.Remaining)
	}
	if _, ok := list.Reports[0]["html"]; ok {
		t.Fatalf("report list json carries html: %s", out)
	}

	// report get.
	out, _ = mustRun("report", "get", reportID, "--include-html")
	if !strings.Contains(out, "<h1>Q4 SEO review</h1>") || !strings.Contains(out, reportID) {
		t.Fatalf("report get --include-html text:\n%s", out)
	}
	out, _ = mustRun("report", "get", reportID, "--format", "json")
	var detail map[string]any
	mustJSON(out, &detail)
	if _, ok := detail["report"]; !ok {
		t.Fatalf("report get json = %s", out)
	}
	if _, ok := detail["html"]; ok {
		t.Fatalf("report get json without --include-html carries html: %s", out)
	}
	assertUnshared := func(when string) {
		t.Helper()
		var d map[string]any
		out, _ := mustRun("report", "get", reportID, "--format", "json")
		mustJSON(out, &d)
		if _, ok := d["share_url"]; ok {
			t.Fatalf("report get json %s carries share_url: %s", when, out)
		}
		text, _ := mustRun("report", "get", reportID)
		if strings.Contains(text, "share_url") || !strings.Contains(text, "shared: no\n") {
			t.Fatalf("report get text %s shows a share link:\n%s", when, text)
		}
	}
	assertUnshared("before sharing")

	// report export-html.
	exportPath := filepath.Join(dir, "out.html")
	out, stderr = mustRun("report", "export-html", reportID, "--print", "--output", exportPath)
	exported, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	if !strings.Contains(string(exported), reports.PrintScript) {
		t.Fatalf("export --print lacks the print script: %s", exported)
	}
	em := reportsCLIExportRe.FindStringSubmatch(stderr)
	if out != "" || em == nil || em[1] != strconv.Itoa(len(exported)) || em[2] != exportPath {
		t.Fatalf("export --output stdout=%q stderr=%q, want Exported %d B to %s on stderr", out, stderr, len(exported), exportPath)
	}
	jsonPath := filepath.Join(dir, "plain.html")
	out, _ = mustRun("report", "export-html", reportID, "--output", jsonPath, "--format", "json")
	var exp map[string]any
	mustJSON(out, &exp)
	if exp["id"] != reportID || exp["bytes"] != float64(len(html)) || exp["output"] != jsonPath || len(exp) != 3 {
		t.Fatalf("export json = %s", out)
	}
	if out, _ = mustRun("report", "export-html", reportID); out != html {
		t.Fatalf("export to stdout = %q, want the stored HTML", out)
	}

	// report share: mint, idempotent JSON, revoke, and the --revoke --rotate refusal.
	out, _ = mustRun("report", "share", reportID)
	sm := reportsCLIShareRe.FindStringSubmatch(out)
	if sm == nil {
		t.Fatalf("report share output = %q", out)
	}
	token := sm[1]
	out, _ = mustRun("report", "share", reportID, "--format", "json")
	var share map[string]any
	mustJSON(out, &share)
	if share["share_token"] != token || share["share_url"] != "/r/share/"+token || share["already_shared"] != true {
		t.Fatalf("report share json = %s, want the same token, already shared", out)
	}
	// report get shows the active decrypted share URL when shared (spec 6.3).
	out, _ = mustRun("report", "get", reportID, "--format", "json")
	var sharedDetail map[string]any
	mustJSON(out, &sharedDetail)
	if sharedDetail["share_url"] != "/r/share/"+token {
		t.Fatalf("report get json when shared = %s, want share_url /r/share/<token>", out)
	}
	out, _ = mustRun("report", "get", reportID)
	if !strings.Contains(out, "shared: yes\nshare_url: /r/share/"+token+"\n") {
		t.Fatalf("report get text when shared lacks the share URL line:\n%s", out)
	}
	if got, _ := mustRun("report", "list", "--format", "json"); strings.Contains(got, token) {
		t.Fatalf("report list leaked the share token: %s", got)
	}
	if out, _ = mustRun("report", "share", reportID, "--revoke"); out != "Revoked share link for "+reportID+"\n" {
		t.Fatalf("report share --revoke = %q", out)
	}
	assertUnshared("after revoke")
	wantExit(2, "report", "share", reportID, "--revoke", "--rotate")

	// report delete.
	if out, _ = mustRun("report", "delete", secondID); out != "Deleted report "+secondID+"\n" {
		t.Fatalf("report delete = %q", out)
	}
	out, _ = mustRun("report", "delete", reportID, "--format", "json")
	var del map[string]any
	mustJSON(out, &del)
	if del["deleted"] != true || del["id"] != reportID {
		t.Fatalf("report delete json = %s", out)
	}
	wantExit(3, "report", "get", reportID)

	// template list | save | delete.
	out, _ = mustRun("template", "list")
	if got := headerFields(out); !slices.Equal(got, []string{"ID", "NAME", "BUILTIN", "DESCRIPTION", "UPDATED_AT"}) {
		t.Fatalf("template list header = %v:\n%s", got, out)
	}
	if !strings.Contains(out, reports.BuiltinExecutiveTemplateID) {
		t.Fatalf("template list lacks the built-ins:\n%s", out)
	}
	// A user-authored create needs its HTML starter (same rule as REST).
	wantExit(2, "template", "save", "--name", "No HTML", "--description", "Missing starter")
	stdout, stderr, err = env.runStdin(t, "<html><body>{{title}}</body></html>", "template", "save", "--name", "N", "--description", "Quarterly board pack", "--stdin")
	tm := reportsCLITemplateRe.FindStringSubmatch(stdout)
	if err != nil || tm == nil || tm[2] != "N" {
		t.Fatalf("template save = %q, %v (stderr=%s), want Saved template <id> (N)", stdout, err, stderr)
	}
	out, _ = mustRun("template", "save", "--id", tm[1], "--name", "N", "--description", "Updated description")
	if again := reportsCLITemplateRe.FindStringSubmatch(out); again == nil || again[1] != tm[1] {
		t.Fatalf("template update without HTML = %q, want the same id kept", out)
	}
	out, _ = mustRun("template", "save", "--name", "Board", "--description", "Board", "--instructions", "Lead with pipeline.", "--file", reportPath, "--format", "json")
	var tmpl struct {
		Template reports.ReportTemplate `json:"template"`
		Created  bool                   `json:"created"`
	}
	mustJSON(out, &tmpl)
	if !tmpl.Created || tmpl.Template.CreatedBy != reports.CreatedByUser || tmpl.Template.Instructions != "Lead with pipeline." || tmpl.Template.HTMLTemplate != html {
		t.Fatalf("template save json = %+v", tmpl)
	}
	out, _ = mustRun("template", "list", "--format", "json")
	var tlist struct {
		Templates []map[string]any `json:"templates"`
		Remaining int              `json:"remaining"`
	}
	mustJSON(out, &tlist)
	if len(tlist.Templates) != 5 || tlist.Remaining != reports.MaxTemplatesPerProject-2 {
		t.Fatalf("template list json = %d templates, remaining %d", len(tlist.Templates), tlist.Remaining)
	}
	wantExit(3, "template", "delete", reports.BuiltinExecutiveTemplateID)
	if out, _ = mustRun("template", "delete", tm[1]); out != "Deleted template "+tm[1]+"\n" {
		t.Fatalf("template delete = %q", out)
	}
	out, _ = mustRun("template", "delete", tmpl.Template.ID.String(), "--format", "json")
	mustJSON(out, &del)
	if del["deleted"] != true || del["id"] != tmpl.Template.ID.String() {
		t.Fatalf("template delete json = %s", out)
	}

	// embed create | list | revoke.
	out, _ = mustRun("embed", "create", "--widget-type", "rank_overview", "--title", "X")
	emb := reportsCLIEmbedRe.FindStringSubmatch(out)
	if emb == nil {
		t.Fatalf("embed create = %q", out)
	}
	embedID, embedToken := emb[1], emb[2]
	out, _ = mustRun("embed", "create", "--widget-type", "search_console_performance", "--title", "GSC", "--config", `{"date_range":"last_7_days"}`, "--format", "json")
	var created struct {
		Embed struct {
			ID     string         `json:"id"`
			Config map[string]any `json:"config_json"`
		} `json:"embed"`
		Token    string `json:"token"`
		EmbedURL string `json:"embed_url"`
	}
	mustJSON(out, &created)
	if created.Token == "" || created.EmbedURL != "/e/"+created.Token || created.Embed.Config["date_range"] != "last_7_days" {
		t.Fatalf("embed create json = %s", out)
	}
	wantExit(2, "embed", "create", "--widget-type", "map_tiles", "--title", "Bad")
	wantExit(2, "embed", "create", "--widget-type", "rank_overview", "--title", "Bad", "--config", "{not json")
	out, _ = mustRun("embed", "list")
	if got := headerFields(out); !slices.Equal(got, []string{"ID", "TITLE", "WIDGET_TYPE", "STATUS", "CREATED_AT"}) {
		t.Fatalf("embed list header = %v:\n%s", got, out)
	}
	if !strings.Contains(out, embedID) || strings.Contains(out, embedToken) || strings.Contains(out, created.Token) {
		t.Fatalf("embed list text = %s", out)
	}
	if out, _ = mustRun("embed", "revoke", embedID); out != "Revoked embed "+embedID+"\n" {
		t.Fatalf("embed revoke = %q", out)
	}
	out, _ = mustRun("embed", "list", "--format", "json")
	var elist struct {
		Embeds []map[string]any `json:"embeds"`
	}
	mustJSON(out, &elist)
	if len(elist.Embeds) != 1 || strings.Contains(out, embedToken) {
		t.Fatalf("embed list json after revoke = %s", out)
	}
	out, _ = mustRun("embed", "list", "--include-revoked", "--format", "json")
	mustJSON(out, &elist)
	if len(elist.Embeds) != 2 {
		t.Fatalf("embed list --include-revoked = %s", out)
	}
	out, _ = mustRun("embed", "revoke", embedID, "--format", "json")
	var rev map[string]any
	mustJSON(out, &rev)
	if rev["revoked"] != true || rev["embed"].(map[string]any)["status"] != "revoked" {
		t.Fatalf("embed revoke json = %s", out)
	}

	// Project resolution: two active projects need --project (exit 2).
	env.createProject(t, "Second project", "example.org")
	for _, args := range [][]string{{"dashboard"}, {"report", "list"}, {"template", "list"}, {"embed", "list"}} {
		if msg := wantExit(2, args...); !strings.Contains(msg, "--project is required") {
			t.Fatalf("%v with two projects = %q, want --project is required", args, msg)
		}
	}
	if out, _ = mustRun("report", "list", "--project", projectID); !strings.Contains(out, "From stdin") {
		t.Fatalf("explicit --project report list:\n%s", out)
	}

	// The docs footer: exactly once in help, never in JSON output.
	for _, args := range [][]string{{"dashboard", "--help"}, {"report", "--help"}, {"report", "save", "--help"}, {"template", "--help"}, {"embed", "create", "--help"}} {
		help, _, err := env.run(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if n := strings.Count(help, reportsCLIDocsLine); n != 1 {
			t.Fatalf("%v docs line count = %d, want 1:\n%s", args, n, help)
		}
	}
	if len(jsonOutputs) < 10 {
		t.Fatalf("collected %d JSON outputs, want the JSON command outputs", len(jsonOutputs))
	}
	for _, o := range jsonOutputs {
		if strings.Contains(o, "Docs & deployment guide") || strings.Contains(o, "quasarank"+".com/docs") {
			t.Fatalf("JSON output carries the docs footer: %s", o)
		}
	}
}

// saveCLIReport saves one report through the CLI and returns its id.
func saveCLIReport(t *testing.T, env *fpcEnv, html string) string {
	t.Helper()
	stdout, stderr, err := env.runStdin(t, html, "report", "save", "--stdin", "--title", "Mode")
	m := reportsCLISavedRe.FindStringSubmatch(stdout)
	if err != nil || m == nil {
		t.Fatalf("report save = %q, %v (stderr=%s)", stdout, err, stderr)
	}
	return m[1]
}

// TestCLI_ReportExportHTMLOverwriteForces0600 pins that export-html narrows an
// existing --output file to 0600 instead of keeping its wider mode.
func TestCLI_ReportExportHTMLOverwriteForces0600(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	env.createProject(t, "Reports export mode", "example.com")
	html := "<html><body>private export</body></html>"
	reportID := saveCLIReport(t, env, html)

	out := filepath.Join(t.TempDir(), "existing.html")
	if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
		t.Fatalf("pre-create output: %v", err)
	}
	if err := os.Chmod(out, 0o644); err != nil {
		t.Fatalf("chmod output: %v", err)
	}
	if _, stderr, err := env.run(t, "report", "export-html", reportID, "--output", out); err != nil {
		t.Fatalf("export-html: %v (stderr=%s)", err, stderr)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat output: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("overwritten export mode = %o, want 600", got)
	}
	if body, _ := os.ReadFile(out); string(body) != html {
		t.Fatalf("overwritten export = %q, want the stored HTML", body)
	}
}

// TestCLI_ReportExportHTMLDirectoryOutputKeepsMode pins that a directory
// --output (direct or through a symlink) is refused with a clean validation
// error and its mode is never changed.
func TestCLI_ReportExportHTMLDirectoryOutputKeepsMode(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	env.createProject(t, "Reports export directory", "example.com")
	reportID := saveCLIReport(t, env, "<html><body>dir</body></html>")

	base := t.TempDir()
	dir := filepath.Join(base, "out-dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	link := filepath.Join(base, "dir-link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for _, target := range []string{dir, link} {
		_, stderr, err := env.run(t, "report", "export-html", reportID, "--output", target)
		if code := cli.ExitCode(err); code != 2 {
			t.Fatalf("export-html --output %s exit = %d (err=%v, stderr=%s), want 2", target, code, err, stderr)
		}
		if !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("export-html --output %s err = %q, want the directory message", target, err)
		}
		info, statErr := os.Stat(dir)
		if statErr != nil {
			t.Fatalf("stat dir: %v", statErr)
		}
		if got := info.Mode().Perm(); got != 0o755 {
			t.Fatalf("directory mode after export-html --output %s = %o, want 755", target, got)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("export-html --output %s left files in the directory: %v", target, entries)
		}
	}
}

// TestCLI_ReportGetUndecryptableShareTokenIsSanitized pins that a share token
// sealed under another master key fails `report get` with one clean message
// and never prints the crypto error text.
func TestCLI_ReportGetUndecryptableShareTokenIsSanitized(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	env.createProject(t, "Reports unreadable share", "example.com")
	reportID := saveCLIReport(t, env, "<html><body>shared</body></html>")
	if _, stderr, err := env.run(t, "report", "share", reportID); err != nil {
		t.Fatalf("report share: %v (stderr=%s)", err, stderr)
	}

	// A different master key makes the stored ciphertext undecryptable.
	t.Setenv("QUASARANK_MASTER_KEY", strings.Repeat("ab", 32))
	for _, args := range [][]string{{"report", "get", reportID}, {"report", "get", reportID, "--format", "json"}} {
		stdout, stderr, err := env.run(t, args...)
		if err == nil {
			t.Fatalf("%v succeeded with an undecryptable share token: %s", args, stdout)
		}
		if !errors.Is(err, reports.ErrShareTokenUnreadable) || cli.ExitCode(err) != 1 {
			t.Fatalf("%v err = %v (exit %d), want ErrShareTokenUnreadable, exit 1", args, err, cli.ExitCode(err))
		}
		msg := err.Error()
		for _, banned := range []string{"decrypt secret", "cipher", "message authentication"} {
			if strings.Contains(msg, banned) || strings.Contains(stderr, banned) {
				t.Fatalf("%v leaked crypto error text %q: %s (stderr=%s)", args, banned, msg, stderr)
			}
		}
		if !strings.Contains(msg, "--rotate") {
			t.Fatalf("%v err = %q, want the rotate hint", args, msg)
		}
	}
	// Rotating mints a fresh link under the current key, and get works again.
	if _, stderr, err := env.run(t, "report", "share", reportID, "--rotate"); err != nil {
		t.Fatalf("report share --rotate: %v (stderr=%s)", err, stderr)
	}
	if stdout, stderr, err := env.run(t, "report", "get", reportID); err != nil || !strings.Contains(stdout, "share_url: /r/share/") {
		t.Fatalf("report get after rotate = %q, %v (stderr=%s)", stdout, err, stderr)
	}
}
