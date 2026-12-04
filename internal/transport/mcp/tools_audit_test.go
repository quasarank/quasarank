package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/audit"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
)

// auditToolsFixture wires the default registry over the real test database.
type auditToolsFixture struct {
	pool     *pgxpool.Pool
	projects *projects.Service
	repo     *postgres.AuditRepository
	audits   *audit.Service
	reg      *Registry
	logs     *bytes.Buffer
	lookups  *atomic.Int32 // start-URL host lookups; the hook never touches DNS
}

func newAuditToolsFixture(t *testing.T, allowLoopback bool) *auditToolsFixture {
	t.Helper()
	pool := openMCPTestPool(t)
	projSvc := projects.NewService(postgres.NewProjectRepository(pool))
	ctxSvc := projctx.NewService(postgres.NewContextStore(pool), projSvc)
	repo := postgres.NewAuditRepository(pool)
	guard := netguard.New()
	if allowLoopback {
		guard = netguard.NewTestClientAllowLoopback()
	}
	lookups := &atomic.Int32{}
	auditSvc := audit.NewService(audit.ServiceOptions{
		Repo:          repo,
		Projects:      projSvc,
		NetGuard:      guard,
		AllowLoopback: allowLoopback,
		// Counts start-URL resolutions and fails them, so no test reaches DNS.
		LookupHostIPs: func(context.Context, string) ([]netip.Addr, error) {
			lookups.Add(1)
			return nil, errors.New("host lookup disabled in tests")
		},
		Logger: slog.New(slog.DiscardHandler),
	})
	logs := &bytes.Buffer{}
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: projSvc, Context: ctxSvc},
		AuditToolDeps:   AuditToolDeps{Audits: auditSvc},
		Logger:          newCapturingLogger(logs),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	return &auditToolsFixture{pool: pool, projects: projSvc, repo: repo, audits: auditSvc, reg: reg, logs: logs, lookups: lookups}
}

func (f *auditToolsFixture) invoke(t *testing.T, tool, args string) ToolOutput {
	t.Helper()
	out, err := f.reg.Invoke(mcpCallerCtx(), tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Invoke(%s): protocol error %v", tool, err)
	}
	return out
}

func (f *auditToolsFixture) invokeOK(t *testing.T, tool, args string) ToolOutput {
	t.Helper()
	out := f.invoke(t, tool, args)
	if out.IsError {
		t.Fatalf("Invoke(%s, %s) IsError: %s", tool, args, out.Text)
	}
	return out
}

func (f *auditToolsFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// seedAudit inserts a running audit with its queued job through the repository.
func (f *auditToolsFixture) seedAudit(t *testing.T, projectID uuid.UUID, startURL string, cfg domain.AuditConfig) domain.Audit {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := f.repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{ProjectID: projectID, StartURL: startURL, Config: cfg})
	if err != nil {
		t.Fatalf("CreateAuditWithJob: %v", err)
	}
	return a
}

func (f *auditToolsFixture) seedPage(t *testing.T, auditID uuid.UUID, url string, status, words, imagesTotal, missingAlt, responseMs int, title string) string {
	t.Helper()
	id := uuid.NewString()
	f.exec(t, `INSERT INTO public.audit_pages (id, audit_id, url, status_code, title, meta_description, h1_count,
		word_count, images_total, images_missing_alt, fetch_class, response_time_ms, is_indexable, crawl_depth,
		in_sitemap, internal_link_count)
		VALUES ($1, $2, $3, $4, $5, 'A description', 1, $6, $7, $8, 'ok', $9, TRUE, 1, TRUE, 4)`,
		id, auditID, url, status, title, words, imagesTotal, missingAlt, responseMs)
	return id
}

func (f *auditToolsFixture) seedIssue(t *testing.T, auditID uuid.UUID, pageID *string, pageURL, issueType string, details *string) {
	t.Helper()
	rule, ok := domain.LookupAuditRule(issueType)
	if !ok {
		t.Fatalf("unknown rule %q", issueType)
	}
	f.exec(t, `INSERT INTO public.audit_issues (id, audit_id, page_id, page_url, issue_type, severity, details_json)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)`,
		uuid.NewString(), auditID, pageID, pageURL, issueType, string(rule.Severity), details)
}

func (f *auditToolsFixture) seedLighthouse(t *testing.T, auditID uuid.UUID, pageID, strategy string, perf int, errMsg *string) {
	t.Helper()
	f.exec(t, `INSERT INTO public.audit_lighthouse_results (id, audit_id, page_id, strategy, performance_score,
		accessibility_score, best_practices_score, seo_score, lcp_ms, cls, inp_ms, ttfb_ms, error_message)
		VALUES ($1, $2, $3, $4, $5, 90, 80, 70, 2500.4, 0.1234, 180.6, 400, $6)`,
		uuid.NewString(), auditID, pageID, strategy, perf, errMsg)
}

func strRef(s string) *string { return &s }

// auditToolNames are the 7 Group 9 tools.
var auditToolNames = []string{"delete_site_audit", "get_audit_issues", "get_audit_lighthouse", "get_audit_pages",
	"get_audit_status", "list_site_audits", "run_site_audit"}

func TestAuditTools_DefinitionsListWithNilServices(t *testing.T) {
	defs := AuditTools(AuditToolDeps{}, nil)
	if len(defs) != 7 {
		t.Fatalf("AuditTools returned %d defs, want 7", len(defs))
	}
	reg := mustRegistry(t, nil, defs...)
	listed := reg.List(ListOptions{})
	if got := defNames(listed); !slices.Equal(got, auditToolNames) {
		t.Fatalf("listed = %v, want %v", got, auditToolNames)
	}
	titles := map[string]string{
		"run_site_audit":       "Run site audit",
		"list_site_audits":     "List site audits",
		"delete_site_audit":    "Delete site audit",
		"get_audit_status":     "Get site audit status",
		"get_audit_issues":     "Get site audit issues",
		"get_audit_pages":      "Get site audit pages",
		"get_audit_lighthouse": "Get site audit Lighthouse results",
	}
	for _, def := range listed {
		if def.Group != "site_audit" || def.Title != titles[def.Name] || !def.RequiresProjectID || def.IsWidget || def.WidgetSource {
			t.Errorf("%s: def = {group %q title %q proj %v}", def.Name, def.Group, def.Title, def.RequiresProjectID)
		}
		for _, banned := range []string{"Open" + "SEO", "credit", "plan", "capacity", "hosted", "Omit auditId", "most recent audit"} {
			if strings.Contains(def.Description, banned) && !(banned == "credit" && strings.Contains(def.Description, "Uses no credits.")) {
				t.Errorf("%s: description contains %q: %q", def.Name, banned, def.Description)
			}
		}
		if schemaObject(t, def.InputSchema)["additionalProperties"] != false {
			t.Errorf("%s: input schema must be closed", def.Name)
		}
		assertNoSnakeCaseKeys(t, def.Name+" input schema properties", schemaObject(t, def.InputSchema)["properties"])
	}
	run := schemaObject(t, findDef(t, listed, "run_site_audit").InputSchema)
	props := run["properties"].(map[string]any)
	if d := props["runLighthouse"].(map[string]any)["description"].(string); !strings.Contains(d, "default true") {
		t.Errorf("runLighthouse description %q must state default true", d)
	}
	if !slices.Equal(anyStrings(run["required"]), []string{"projectId", "url"}) {
		t.Errorf("run_site_audit required = %v", run["required"])
	}
	issues := schemaObject(t, findDef(t, listed, "get_audit_issues").InputSchema)
	issueProps := issues["properties"].(map[string]any)
	if d := issueProps["limit"].(map[string]any)["description"].(string); !strings.Contains(d, "default 100") {
		t.Errorf("limit description %q must state default 100", d)
	}
	enum := anyStrings(issueProps["issueType"].(map[string]any)["enum"])
	if len(enum) != 33 {
		t.Errorf("issueType enum has %d codes, want 33", len(enum))
	}
	for _, name := range []string{"get_audit_status", "get_audit_issues", "get_audit_pages", "get_audit_lighthouse", "delete_site_audit"} {
		req := anyStrings(schemaObject(t, findDef(t, listed, name).InputSchema)["required"])
		if !slices.Equal(req, []string{"projectId", "auditId"}) {
			t.Errorf("%s required = %v, want [projectId auditId]", name, req)
		}
	}
}

func anyStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func TestAuditTools_RunAndList_DefaultsAndWireShape(t *testing.T) {
	f := newAuditToolsFixture(t, true)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html><body>ok</body></html>"))
	}))
	t.Cleanup(target.Close)
	p := createMCPTestProject(t, f.pool, f.projects, "Audit Run")
	pid := p.ID.String()

	out := f.invokeOK(t, "run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q,"excludePaths":["/private/"," /tmp/ "]}`, pid, target.URL))
	sc := wireMap(t, out.StructuredContent)
	if got := sortedKeys(sc); !slices.Equal(got, []string{"auditId", "auditUrl", "currentPhase", "jobId", "status"}) {
		t.Fatalf("run keys = %v", got)
	}
	aid, _ := sc["auditId"].(string)
	auditID, err := uuid.Parse(aid)
	if err != nil {
		t.Fatalf("auditId %q: %v", aid, err)
	}
	if _, err := uuid.Parse(fmt.Sprint(sc["jobId"])); err != nil {
		t.Fatalf("jobId %v is not a UUID", sc["jobId"])
	}
	wantURL := projectToolsBaseURL + "/projects/" + pid + "/audits/" + aid
	if sc["status"] != "running" || sc["currentPhase"] != string(domain.AuditPhaseStartProbe) || sc["auditUrl"] != wantURL {
		t.Fatalf("run structured = %v", sc)
	}
	wantText := "Audit " + aid + " started for " + target.URL + ". Skipping URLs that match: /private/, /tmp/. " +
		"Poll get_audit_status until it finishes, then call get_audit_issues for the prioritized issue report (even a failed audit keeps results for every page it crawled)."
	if out.Text != wantText {
		t.Fatalf("run text = %q, want %q", out.Text, wantText)
	}
	if out.Meta["projectId"] != pid || out.Meta["url"] != wantURL {
		t.Fatalf("run meta = %v", out.Meta)
	}
	stored, err := f.audits.GetAudit(context.Background(), p.ID, auditID)
	if err != nil {
		t.Fatalf("GetAudit: %v", err)
	}
	if stored.Config.MaxPages != domain.DefaultAuditPages || stored.Config.LighthouseStrategy != string(domain.LighthouseStrategyAuto) ||
		stored.Config.RenderJavaScript || !slices.Equal(stored.Config.ExcludePaths, []string{"/private/", "/tmp/"}) {
		t.Fatalf("stored config = %+v", stored.Config)
	}

	noLH := f.invokeOK(t, "run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q,"runLighthouse":false,"maxPages":10}`, pid, target.URL))
	noLHID := uuid.MustParse(wireMap(t, noLH.StructuredContent)["auditId"].(string))
	if !strings.HasPrefix(noLH.Text, "Audit "+noLHID.String()+" started for "+target.URL+". Poll get_audit_status") {
		t.Fatalf("run text without excludes = %q", noLH.Text)
	}
	storedNoLH, err := f.audits.GetAudit(context.Background(), p.ID, noLHID)
	if err != nil {
		t.Fatalf("GetAudit: %v", err)
	}
	if storedNoLH.Config.LighthouseStrategy != string(domain.LighthouseStrategyNone) || storedNoLH.Config.MaxPages != 10 {
		t.Fatalf("runLighthouse:false config = %+v", storedNoLH.Config)
	}

	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("/p%d/", i)
	}
	manyJSON, _ := json.Marshal(many)
	tooMany := f.invoke(t, "run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q,"excludePaths":%s}`, pid, target.URL, manyJSON))
	if got := inputFields(t, tooMany); !slices.Equal(got, []string{"excludePaths"}) {
		t.Fatalf("21 excludePaths fields = %v", got)
	}
	badPattern := f.invoke(t, "run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q,"excludePaths":["no-slash"]}`, pid, target.URL))
	if code := errorCode(t, badPattern); code != "validation_error" {
		t.Fatalf("bad pattern code = %q (%s)", code, badPattern.Text)
	}

	// One critical issue on the first audit feeds issueCounts.
	f.seedIssue(t, auditID, nil, target.URL+"/", "missing-title", nil)

	list := f.invokeOK(t, "list_site_audits", fmt.Sprintf(`{"projectId":%q}`, pid))
	lsc := wireMap(t, list.StructuredContent)
	if got := sortedKeys(lsc); !slices.Equal(got, []string{"audits", "totalCount"}) {
		t.Fatalf("list keys = %v", got)
	}
	if lsc["totalCount"] != float64(2) {
		t.Fatalf("totalCount = %v", lsc["totalCount"])
	}
	rows := lsc["audits"].([]any)
	if len(rows) != 2 {
		t.Fatalf("audits = %v", rows)
	}
	newest := rows[0].(map[string]any)
	wantRowKeys := []string{"auditId", "completedAt", "currentPhase", "issueCounts", "pagesCrawled", "pagesTotal", "startUrl", "startedAt", "status"}
	if got := sortedKeys(newest); !slices.Equal(got, wantRowKeys) {
		t.Fatalf("audit row keys = %v, want %v", got, wantRowKeys)
	}
	if newest["auditId"] != noLHID.String() || rows[1].(map[string]any)["auditId"] != aid {
		t.Fatalf("list order = %v, %v", newest["auditId"], rows[1].(map[string]any)["auditId"])
	}
	counts := rows[1].(map[string]any)["issueCounts"].(map[string]any)
	if counts["critical"] != float64(1) || counts["warning"] != float64(0) || counts["info"] != float64(0) {
		t.Fatalf("issueCounts = %v", counts)
	}
	if newest["completedAt"] != nil || newest["status"] != "running" || newest["currentPhase"] != "start_probe" {
		t.Fatalf("newest row = %v", newest)
	}
	assertNoSnakeCaseKeys(t, "list_site_audits", lsc)
	line := func(a domain.Audit, c string) string {
		return a.ID.String() + "  " + a.StartURL + "  running  0 pages  " + c + " issues  " + a.StartedAt.UTC().Format(time.RFC3339)
	}
	if want := line(storedNoLH, "0/0/0") + "\n" + line(stored, "1/0/0"); list.Text != want {
		t.Fatalf("list text = %q, want %q", list.Text, want)
	}
	if list.Meta["url"] != projectToolsBaseURL+"/projects/"+pid+"/audits" {
		t.Fatalf("list meta = %v", list.Meta)
	}

	empty := createMCPTestProject(t, f.pool, f.projects, "Audit Empty")
	if out := f.invokeOK(t, "list_site_audits", fmt.Sprintf(`{"projectId":%q}`, empty.ID)); out.Text != "No site audits in this project." {
		t.Fatalf("empty list text = %q", out.Text)
	}
}

func TestAuditTools_ListText_TruncationNote(t *testing.T) {
	started := time.Date(2026, 11, 26, 9, 30, 0, 0, time.UTC)
	items := []domain.AuditListItem{{ID: uuid.MustParse("11111111-1111-4111-8111-111111111111"), StartURL: "https://a.test/",
		Status: domain.AuditStatusCompleted, PagesCrawled: 12, CriticalCount: 1, WarningCount: 2, InfoCount: 3, StartedAt: started}}
	want := "11111111-1111-4111-8111-111111111111  https://a.test/  completed  12 pages  1/2/3 issues  2026-11-26T09:30:00Z"
	if got := formatAuditListText(items, 1); got != want {
		t.Fatalf("formatAuditListText = %q, want %q", got, want)
	}
	for len(items) < 100 {
		items = append(items, items[0])
	}
	got := formatAuditListText(items, 150)
	lines := strings.Split(got, "\n")
	if len(lines) != 101 || lines[0] != want || lines[100] != "(showing the newest 100 of 150)" {
		t.Fatalf("truncated list: %d lines, last %q", len(lines), lines[len(lines)-1])
	}
}

// seededAudit is a completed audit with pages, issues, and Lighthouse rows.
type seededAudit struct {
	project  projects.Project
	audit    domain.Audit
	pages    []string // page IDs: home, about, blog
	failed   domain.Audit
	cooldown int64
}

const siteRoot = "https://site.test/"

func seedCompletedAudit(t *testing.T, f *auditToolsFixture) seededAudit {
	t.Helper()
	p := createMCPTestProject(t, f.pool, f.projects, "Audit Read")
	a := f.seedAudit(t, p.ID, siteRoot, domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "auto", ExcludePaths: []string{"/private/"}})
	cooldown := time.Now().Add(time.Hour).UnixMilli()
	f.exec(t, `UPDATE public.audits SET status = 'completed', current_phase = 'completed', pages_crawled = 3, pages_total = 3,
		lighthouse_total = 3, lighthouse_completed = 2, lighthouse_failed = 1, completed_at = NOW(),
		throttle_state_json = jsonb_build_object('pausedUntil', $2::bigint) WHERE id = $1`, a.ID, cooldown)
	home := f.seedPage(t, a.ID, siteRoot, 200, 900, 0, 0, 120, "Home")
	about := f.seedPage(t, a.ID, siteRoot+"about", 200, 40, 0, 0, 300, "About us")
	blog := f.seedPage(t, a.ID, siteRoot+"blog", 404, 300, 4, 2, 80, "")
	f.seedIssue(t, a.ID, &blog, siteRoot+"blog", "missing-title", strRef(`{"statusCode":404,"chain":["a","b"]}`))
	f.seedIssue(t, a.ID, &about, siteRoot+"about", "missing-title", nil)
	f.seedIssue(t, a.ID, &home, siteRoot, "missing-meta-description", nil)
	f.seedIssue(t, a.ID, &about, siteRoot+"about", "missing-meta-description", nil)
	f.seedIssue(t, a.ID, &about, siteRoot+"about", "thin-content", nil)
	f.exec(t, `INSERT INTO public.audit_issues (id, audit_id, page_id, page_url, issue_type, severity, details_json)
		SELECT gen_random_uuid()::text, $1, NULL, $2 || 'slow/' || lpad(g::text, 3, '0'), 'slow-response', 'info', NULL
		FROM generate_series(1, 100) AS g`, a.ID, siteRoot)
	f.seedLighthouse(t, a.ID, home, "mobile", 55, nil)
	f.seedLighthouse(t, a.ID, home, "desktop", 95, nil)
	f.seedLighthouse(t, a.ID, about, "mobile", 0, strRef("Lighthouse timed out"))

	failed := f.seedAudit(t, p.ID, siteRoot, domain.AuditConfig{MaxPages: 10, LighthouseStrategy: "none"})
	f.exec(t, `UPDATE public.audits SET status = 'failed', current_phase = 'failed', pages_crawled = 2, pages_total = 10,
		error_code = 'db_error', error_detail = 'write failed', failed_phase = 'crawling', completed_at = NOW(),
		throttle_state_json = jsonb_build_object('pausedUntil', $2::bigint) WHERE id = $1`, failed.ID, time.Now().Add(-time.Hour).UnixMilli())

	ctx := context.Background()
	stored, err := f.audits.GetAudit(ctx, p.ID, a.ID)
	if err != nil {
		t.Fatalf("GetAudit: %v", err)
	}
	storedFailed, err := f.audits.GetAudit(ctx, p.ID, failed.ID)
	if err != nil {
		t.Fatalf("GetAudit failed: %v", err)
	}
	return seededAudit{project: p, audit: stored, pages: []string{home, about, blog}, failed: storedFailed, cooldown: cooldown}
}

func auditArgs(s seededAudit, extra string) string {
	args := fmt.Sprintf(`"projectId":%q,"auditId":%q`, s.project.ID, s.audit.ID)
	if extra != "" {
		args += "," + extra
	}
	return "{" + args + "}"
}

func TestAuditTools_StatusIssuesPagesLighthouse_ReadContracts(t *testing.T) {
	f := newAuditToolsFixture(t, true)
	s := seedCompletedAudit(t, f)
	aid := s.audit.ID.String()
	auditURL := projectToolsBaseURL + "/projects/" + s.project.ID.String() + "/audits/" + aid

	t.Run("get_audit_status", func(t *testing.T) {
		out := f.invokeOK(t, "get_audit_status", auditArgs(s, ""))
		sc := wireMap(t, out.StructuredContent)
		want := []string{"auditId", "completedAt", "cooldownUntil", "currentPhase", "errorCode", "errorDetail", "excludePaths",
			"failedPhase", "fetchClassCounts", "issueGroups", "lighthouseCompleted", "lighthouseFailed", "lighthouseTotal",
			"pagesCrawled", "pagesTotal", "startUrl", "startedAt", "status"}
		if got := sortedKeys(sc); !slices.Equal(got, want) {
			t.Fatalf("status keys = %v, want %v", got, want)
		}
		assertNoSnakeCaseKeys(t, "get_audit_status", sc)
		if sc["auditId"] != aid || sc["status"] != "completed" || sc["currentPhase"] != "completed" || sc["pagesCrawled"] != float64(3) ||
			sc["lighthouseTotal"] != float64(3) || sc["lighthouseCompleted"] != float64(2) || sc["lighthouseFailed"] != float64(1) ||
			sc["errorCode"] != nil || sc["completedAt"] == nil {
			t.Fatalf("status = %v", sc)
		}
		if want := time.UnixMilli(s.cooldown).UTC().Format(time.RFC3339Nano); sc["cooldownUntil"] != want {
			t.Fatalf("cooldownUntil = %v, want %v", sc["cooldownUntil"], want)
		}
		fc := sc["fetchClassCounts"].(map[string]any)
		if got := sortedKeys(fc); !slices.Equal(got, []string{"blocked", "error", "ok", "rateLimited"}) || fc["ok"] != float64(3) {
			t.Fatalf("fetchClassCounts = %v", fc)
		}
		groups := sc["issueGroups"].([]any)
		first := groups[0].(map[string]any)
		if got := sortedKeys(first); !slices.Equal(got, []string{"count", "issueType", "severity"}) || first["issueType"] != "missing-title" {
			t.Fatalf("issueGroups[0] = %v", first)
		}
		if !slices.Equal(anyStrings(sc["excludePaths"]), []string{"/private/"}) {
			t.Fatalf("excludePaths = %v", sc["excludePaths"])
		}
		wantText := "Audit " + aid + " (" + siteRoot + "): completed — phase completed, 3/3 pages, lighthouse 3/3. Excluded paths: /private/. " +
			"Call get_audit_issues for the issue report and get_audit_lighthouse for the Lighthouse results."
		if out.Text != wantText {
			t.Fatalf("status text = %q, want %q", out.Text, wantText)
		}
		if out.Meta["url"] != auditURL {
			t.Fatalf("status meta = %v", out.Meta)
		}

		failed := f.invokeOK(t, "get_audit_status", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, s.project.ID, s.failed.ID))
		fsc := wireMap(t, failed.StructuredContent)
		if fsc["cooldownUntil"] != nil || fsc["errorCode"] != "db_error" || fsc["errorDetail"] != "write failed" ||
			fsc["failedPhase"] != "crawling" || len(fsc["excludePaths"].([]any)) != 0 || len(fsc["issueGroups"].([]any)) != 0 {
			t.Fatalf("failed status = %v", fsc)
		}
		wantFailed := "Audit " + s.failed.ID.String() + " (" + siteRoot + "): failed (db_error) — phase failed, 2/10 pages. " +
			"The audit stopped early but kept results for the 2 pages it crawled — call get_audit_issues for the partial issue report."
		if failed.Text != wantFailed {
			t.Fatalf("failed status text = %q, want %q", failed.Text, wantFailed)
		}
	})

	t.Run("get_audit_issues", func(t *testing.T) {
		out := f.invokeOK(t, "get_audit_issues", auditArgs(s, ""))
		sc := wireMap(t, out.StructuredContent)
		if got := sortedKeys(sc); !slices.Equal(got, []string{"auditId", "breakdown", "page", "rows", "totalCount"}) {
			t.Fatalf("issues keys = %v", got)
		}
		if sc["totalCount"] != float64(105) || sc["page"] != float64(1) || len(sc["rows"].([]any)) != 100 {
			t.Fatalf("issues page 1: total %v page %v rows %d", sc["totalCount"], sc["page"], len(sc["rows"].([]any)))
		}
		var order []string
		for _, b := range sc["breakdown"].([]any) {
			entry := b.(map[string]any)
			if got := sortedKeys(entry); !slices.Equal(got, []string{"count", "howToFix", "issueType", "severity", "title"}) {
				t.Fatalf("breakdown keys = %v", got)
			}
			rule, _ := domain.LookupAuditRule(entry["issueType"].(string))
			if entry["howToFix"] != rule.HowToFix || entry["title"] != rule.Title || entry["severity"] != string(rule.Severity) {
				t.Fatalf("breakdown entry = %v", entry)
			}
			order = append(order, fmt.Sprintf("%s:%v", entry["issueType"], entry["count"]))
		}
		if want := []string{"missing-title:2", "missing-meta-description:2", "thin-content:1", "slow-response:100"}; !slices.Equal(order, want) {
			t.Fatalf("breakdown order = %v, want %v", order, want)
		}
		row := sc["rows"].([]any)[0].(map[string]any)
		if got := sortedKeys(row); !slices.Equal(got, []string{"details", "id", "issueType", "pageId", "pageUrl", "severity"}) {
			t.Fatalf("issue row keys = %v", got)
		}
		if row["issueType"] != "missing-title" || row["pageUrl"] != siteRoot+"about" || row["details"] != nil || row["pageId"] != s.pages[1] {
			t.Fatalf("first issue row = %v", row)
		}
		withDetails := sc["rows"].([]any)[1].(map[string]any)
		if d, ok := withDetails["details"].(map[string]any); !ok || d["statusCode"] != float64(404) {
			t.Fatalf("details = %v", withDetails["details"])
		}
		for _, frag := range []string{
			"Audit " + aid + " (" + siteRoot + "): 105 issues across 4 issue types.",
			"[critical] Missing title tag (missing-title): 2 affected pages",
			"  - " + siteRoot + "blog (chain: a → b, statusCode: 404)",
			"[info] ",
			"  …and 95 more affected URLs in this issue.",
			"Up to 5 affected URLs are listed per issue type — open the audit in the dashboard for the full list.",
			"Structured issue rows 1–100 of 105 are returned, critical first; call again with page 2 for the next 100.",
		} {
			if !strings.Contains(out.Text, frag) {
				t.Errorf("issues text missing %q:\n%s", frag, out.Text)
			}
		}
		thin, _ := domain.LookupAuditRule("thin-content")
		if want := "[warning] " + thin.Title + " (thin-content): 1 affected page\n  Fix: " + thin.HowToFix + "\n  - " + siteRoot + "about"; !strings.Contains(out.Text, want) {
			t.Errorf("issues text missing thin-content block %q:\n%s", want, out.Text)
		}

		page2 := wireMap(t, f.invokeOK(t, "get_audit_issues", auditArgs(s, `"page":2`)).StructuredContent)
		if page2["page"] != float64(2) || len(page2["rows"].([]any)) != 5 {
			t.Fatalf("page 2 = page %v rows %d", page2["page"], len(page2["rows"].([]any)))
		}

		filtered := f.invokeOK(t, "get_audit_issues", auditArgs(s, `"severity":"warning","limit":1`))
		fsc := wireMap(t, filtered.StructuredContent)
		if fsc["totalCount"] != float64(3) || len(fsc["breakdown"].([]any)) != 2 || len(fsc["rows"].([]any)) != 1 {
			t.Fatalf("warning filter = %v", fsc)
		}
		if !strings.Contains(filtered.Text, "  (no sample URLs on this page of issue rows — filter by issueType or request another page)") {
			t.Errorf("filtered text lacks the no-sample line:\n%s", filtered.Text)
		}

		byType := wireMap(t, f.invokeOK(t, "get_audit_issues", auditArgs(s, `"issueType":"thin-content"`)).StructuredContent)
		if byType["totalCount"] != float64(1) || len(byType["breakdown"].([]any)) != 1 {
			t.Fatalf("issueType filter = %v", byType)
		}
		none := f.invokeOK(t, "get_audit_issues", auditArgs(s, `"issueType":"deep-page"`))
		if want := "No issues found for audit " + aid + " matching the given filters."; none.Text != want {
			t.Fatalf("no-match text = %q", none.Text)
		}
		clean := f.invokeOK(t, "get_audit_issues", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, s.project.ID, s.failed.ID))
		if want := "Audit " + s.failed.ID.String() + " found no issues across 2 crawled pages."; clean.Text != want {
			t.Fatalf("no-issue text = %q", clean.Text)
		}
		past := f.invokeOK(t, "get_audit_issues", auditArgs(s, `"page":9`))
		if !strings.HasSuffix(past.Text, "Page 9 has no issue rows; there are 105 in total.") {
			t.Fatalf("past-end text = %q", past.Text)
		}

		bad := f.invoke(t, "get_audit_issues", auditArgs(s, `"issueType":"not-a-rule"`))
		if got := inputFields(t, bad); !slices.Equal(got, []string{"issueType"}) {
			t.Fatalf("issueType fields = %v", got)
		}
	})

	t.Run("get_audit_pages", func(t *testing.T) {
		out := f.invokeOK(t, "get_audit_pages", auditArgs(s, ""))
		sc := wireMap(t, out.StructuredContent)
		if got := sortedKeys(sc); !slices.Equal(got, []string{"auditId", "page", "rows", "totalCount"}) {
			t.Fatalf("pages keys = %v", got)
		}
		rows := sc["rows"].([]any)
		if sc["totalCount"] != float64(3) || sc["page"] != float64(1) || len(rows) != 3 {
			t.Fatalf("pages = %v", sc)
		}
		wantRowKeys := []string{"crawlDepth", "fetchClass", "h1Count", "id", "imagesMissingAlt", "imagesTotal", "inSitemap",
			"internalLinkCount", "isIndexable", "metaDescription", "missingTitle", "redirectUrl", "responseTimeMs", "statusCode",
			"title", "url", "wordCount"}
		if got := sortedKeys(rows[0].(map[string]any)); !slices.Equal(got, wantRowKeys) {
			t.Fatalf("page row keys = %v, want %v", got, wantRowKeys)
		}
		if rows[0].(map[string]any)["url"] != siteRoot {
			t.Fatalf("default sort url asc: first = %v", rows[0])
		}
		lines := strings.Split(out.Text, "\n")
		if lines[0] != "Audit "+aid+": 3 pages." ||
			lines[1] != "url | status | fetch | title | description | words | indexable | depth | in sitemap | internal links | ms | redirect" ||
			lines[2] != siteRoot+" | 200 | ok | Home | A description | 900 | yes | 1 | yes | 4 | 120 | —" {
			t.Fatalf("pages text = %q", out.Text)
		}

		alt := wireMap(t, f.invokeOK(t, "get_audit_pages", auditArgs(s, `"missingAlt":true`)).StructuredContent)
		if altRows := alt["rows"].([]any); len(altRows) != 1 || altRows[0].(map[string]any)["url"] != siteRoot+"blog" {
			t.Fatalf("missingAlt:true rows = %v", alt["rows"])
		}
		noAlt := wireMap(t, f.invokeOK(t, "get_audit_pages", auditArgs(s, `"missingAlt":false`)).StructuredContent)
		if noAlt["totalCount"] != float64(2) {
			t.Fatalf("missingAlt:false total = %v", noAlt["totalCount"])
		}
		sorted := wireMap(t, f.invokeOK(t, "get_audit_pages", auditArgs(s, `"sort":"wordCount","order":"desc","limit":2`)).StructuredContent)
		if r := sorted["rows"].([]any); len(r) != 2 || r[0].(map[string]any)["wordCount"] != float64(900) || r[1].(map[string]any)["wordCount"] != float64(300) {
			t.Fatalf("wordCount desc rows = %v", sorted["rows"])
		}
		paged := f.invokeOK(t, "get_audit_pages", auditArgs(s, `"limit":2`))
		if !strings.HasPrefix(paged.Text, "Audit "+aid+": 3 pages (showing 1–2; call again with page 2 for more, or narrow with filters).\n") {
			t.Fatalf("paged text = %q", paged.Text)
		}
		last := f.invokeOK(t, "get_audit_pages", auditArgs(s, `"limit":2,"page":2`))
		if !strings.HasPrefix(last.Text, "Audit "+aid+": 3 pages (showing 3–3).\n") {
			t.Fatalf("last page text = %q", last.Text)
		}
		filtered := wireMap(t, f.invokeOK(t, "get_audit_pages", auditArgs(s, `"statusCode":404,"urlContains":"BLOG","minWords":0,"maxResponseMs":100`)).StructuredContent)
		if filtered["totalCount"] != float64(1) {
			t.Fatalf("combined filter total = %v", filtered["totalCount"])
		}
		if out := f.invokeOK(t, "get_audit_pages", auditArgs(s, `"fetchClass":"blocked"`)); out.Text != "Audit "+aid+": 0 pages.\nNo crawled pages match these filters." {
			t.Fatalf("empty pages text = %q", out.Text)
		}
		if out := f.invokeOK(t, "get_audit_pages", auditArgs(s, `"page":5`)); out.Text != "Audit "+aid+": 3 pages.\nPage 5 is past the last page." {
			t.Fatalf("past-end pages text = %q", out.Text)
		}
		for args, field := range map[string]string{`"sort":"bogus"`: "sort", `"order":"up"`: "order", `"fetchClass":"all"`: "fetchClass"} {
			if got := inputFields(t, f.invoke(t, "get_audit_pages", auditArgs(s, args))); !slices.Equal(got, []string{field}) {
				t.Errorf("%s fields = %v", args, got)
			}
		}
	})

	t.Run("get_audit_lighthouse", func(t *testing.T) {
		out := f.invokeOK(t, "get_audit_lighthouse", auditArgs(s, ""))
		sc := wireMap(t, out.StructuredContent)
		if got := sortedKeys(sc); !slices.Equal(got, []string{"auditId", "rows"}) {
			t.Fatalf("lighthouse keys = %v", got)
		}
		rows := sc["rows"].([]any)
		if len(rows) != 3 {
			t.Fatalf("lighthouse rows = %v", rows)
		}
		wantKeys := []string{"accessibility", "bestPractices", "cls", "device", "errorMessage", "id", "inpMs", "lcpMs", "performance", "seo", "ttfbMs", "url"}
		if got := sortedKeys(rows[0].(map[string]any)); !slices.Equal(got, wantKeys) {
			t.Fatalf("lighthouse row keys = %v, want %v", got, wantKeys)
		}
		lines := strings.Split(out.Text, "\n")
		if lines[0] != "Audit "+aid+" ("+siteRoot+"): 3 Lighthouse results. Scores are 0–100." ||
			lines[1] != "url | device | performance | accessibility | best practices | seo | lcp ms | cls | inp ms | ttfb ms | error" ||
			lines[2] != siteRoot+" | desktop | 95 | 90 | 80 | 70 | 2500 | 0.123 | 181 | 400 | —" ||
			!strings.HasSuffix(lines[4], "| Lighthouse timed out") {
			t.Fatalf("lighthouse text = %q", out.Text)
		}

		mobile := f.invokeOK(t, "get_audit_lighthouse", auditArgs(s, `"url":"http://www.site.test"`))
		mrows := wireMap(t, mobile.StructuredContent)["rows"].([]any)
		if len(mrows) != 1 || mrows[0].(map[string]any)["device"] != "mobile" || mrows[0].(map[string]any)["performance"] != float64(55) {
			t.Fatalf("url-only rows = %v", mrows)
		}
		if !strings.HasPrefix(mobile.Text, "Audit "+aid+" ("+siteRoot+"): Lighthouse on "+siteRoot+", mobile. Scores are 0–100.\n") ||
			!strings.HasSuffix(mobile.Text, "\nPass device: \"desktop\" for the other run of this page.") {
			t.Fatalf("url text = %q", mobile.Text)
		}
		desktop := wireMap(t, f.invokeOK(t, "get_audit_lighthouse", auditArgs(s, fmt.Sprintf(`"url":%q,"device":"desktop"`, siteRoot))).StructuredContent)
		if d := desktop["rows"].([]any); len(d) != 1 || d[0].(map[string]any)["device"] != "desktop" {
			t.Fatalf("desktop rows = %v", d)
		}
		failedRow := f.invokeOK(t, "get_audit_lighthouse", auditArgs(s, fmt.Sprintf(`"url":%q`, siteRoot+"about")))
		if !strings.Contains(failedRow.Text, "\nLighthouse failed on this page: Lighthouse timed out\n") {
			t.Fatalf("failed row text = %q", failedRow.Text)
		}
		if r := wireMap(t, failedRow.StructuredContent)["rows"].([]any)[0].(map[string]any); r["errorMessage"] != "Lighthouse timed out" {
			t.Fatalf("errorMessage = %v", r["errorMessage"])
		}
		devOnly := wireMap(t, f.invokeOK(t, "get_audit_lighthouse", auditArgs(s, `"device":"desktop"`)).StructuredContent)
		if len(devOnly["rows"].([]any)) != 1 {
			t.Fatalf("device-only rows = %v", devOnly["rows"])
		}

		miss := f.invoke(t, "get_audit_lighthouse", auditArgs(s, `"url":"https://site.test/blog"`))
		if code := errorCode(t, miss); code != "not_found" {
			t.Fatalf("miss code = %q", code)
		}
		wantMiss := "Lighthouse has no mobile result for https://site.test/blog in audit " + aid + ". It tested: " + siteRoot + ", " + siteRoot + "about."
		if !strings.HasPrefix(miss.Text, wantMiss) {
			t.Fatalf("miss text = %q, want prefix %q", miss.Text, wantMiss)
		}
		noDesktop := f.invoke(t, "get_audit_lighthouse", auditArgs(s, fmt.Sprintf(`"url":%q,"device":"desktop"`, siteRoot+"about")))
		if code := errorCode(t, noDesktop); code != "not_found" || !strings.Contains(noDesktop.Text, "no desktop result") {
			t.Fatalf("desktop miss = %q", noDesktop.Text)
		}

		skipped := f.invokeOK(t, "get_audit_lighthouse", fmt.Sprintf(`{"projectId":%q,"auditId":%q,"url":%q}`, s.project.ID, s.failed.ID, siteRoot))
		ssc := wireMap(t, skipped.StructuredContent)
		note := "Audit " + s.failed.ID.String() + " ran without Lighthouse, so it has no results. Call list_site_audits to find an audit that ran it, or start one with run_site_audit and runLighthouse: true."
		if rows, ok := ssc["rows"].([]any); !ok || len(rows) != 0 || ssc["note"] != note || skipped.Text != note {
			t.Fatalf("skipped lighthouse = %v text %q", ssc, skipped.Text)
		}
	})
}

func TestAuditTools_SchemaAgreement(t *testing.T) {
	f := newAuditToolsFixture(t, true)
	ids := fmt.Sprintf(`"projectId":%q,"auditId":%q`, uuid.NewString(), uuid.NewString())
	with := func(extra string) string { return "{" + ids + "," + extra + "}" }
	assertSchemaAgreement(t, f.reg, "get_audit_issues", []schemaCase{
		{Name: "ids only", Args: "{" + ids + "}", Valid: true},
		{Name: "limit 0", Args: with(`"limit":0`), Valid: false},
		{Name: "limit 1", Args: with(`"limit":1`), Valid: true},
		{Name: "limit 1000", Args: with(`"limit":1000`), Valid: true},
		{Name: "limit 1001", Args: with(`"limit":1001`), Valid: false},
		{Name: "page 0", Args: with(`"page":0`), Valid: false},
		{Name: "page 1", Args: with(`"page":1`), Valid: true},
		{Name: "severity bad", Args: with(`"severity":"bad"`), Valid: false},
		{Name: "severity critical", Args: with(`"severity":"critical"`), Valid: true},
		{Name: "issueType unknown", Args: with(`"issueType":"not-a-rule"`), Valid: false},
		{Name: "issueType known", Args: with(`"issueType":"missing-title"`), Valid: true},
		{Name: "auditId missing", Args: fmt.Sprintf(`{"projectId":%q}`, uuid.NewString()), Valid: false},
		{Name: "auditId not uuid", Args: fmt.Sprintf(`{"projectId":%q,"auditId":"latest"}`, uuid.NewString()), Valid: false},
		{Name: "unknown key", Args: with(`"offset":1`), Valid: false},
	})
	pid := uuid.NewString()
	run := func(extra string) string {
		return fmt.Sprintf(`{"projectId":%q,"url":"http://127.0.0.1:1/"%s}`, pid, extra)
	}
	assertSchemaAgreement(t, f.reg, "run_site_audit", []schemaCase{
		{Name: "minimal", Args: run(""), Valid: true},
		{Name: "maxPages 9", Args: run(`,"maxPages":9`), Valid: false},
		{Name: "maxPages 10", Args: run(`,"maxPages":10`), Valid: true},
		{Name: "maxPages 10000", Args: run(`,"maxPages":10000`), Valid: true},
		{Name: "maxPages 10001", Args: run(`,"maxPages":10001`), Valid: false},
		{Name: "url empty", Args: fmt.Sprintf(`{"projectId":%q,"url":""}`, pid), Valid: false},
		{Name: "url missing", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "url too long", Args: fmt.Sprintf(`{"projectId":%q,"url":%q}`, pid, "http://a.test/"+strings.Repeat("x", 2035)), Valid: false},
		{Name: "exclude item empty", Args: run(`,"excludePaths":[""]`), Valid: false},
		{Name: "exclude item 201", Args: run(`,"excludePaths":["/` + strings.Repeat("x", 200) + `"]`), Valid: false},
		{Name: "exclude item 200", Args: run(`,"excludePaths":["/` + strings.Repeat("x", 199) + `"]`), Valid: true},
		{Name: "runLighthouse string", Args: run(`,"runLighthouse":"yes"`), Valid: false},
	})
	assertSchemaAgreement(t, f.reg, "get_audit_pages", []schemaCase{
		{Name: "sort wordCount", Args: with(`"sort":"wordCount","order":"desc"`), Valid: true},
		{Name: "sort bogus", Args: with(`"sort":"bogus"`), Valid: false},
		{Name: "order up", Args: with(`"order":"up"`), Valid: false},
		{Name: "minWords -1", Args: with(`"minWords":-1`), Valid: false},
		{Name: "maxResponseMs 0", Args: with(`"maxResponseMs":0`), Valid: true},
		{Name: "urlContains 201", Args: with(fmt.Sprintf(`"urlContains":%q`, strings.Repeat("x", 201))), Valid: false},
		{Name: "limit 1001", Args: with(`"limit":1001`), Valid: false},
		{Name: "missingAlt string", Args: with(`"missingAlt":"yes"`), Valid: false},
	})
	assertSchemaAgreement(t, f.reg, "get_audit_lighthouse", []schemaCase{
		{Name: "device mobile", Args: with(`"device":"mobile"`), Valid: true},
		{Name: "device tablet", Args: with(`"device":"tablet"`), Valid: false},
		{Name: "url too long", Args: with(fmt.Sprintf(`"url":%q`, strings.Repeat("x", 2049))), Valid: false},
	})
}

func TestAuditTools_DeleteAndCrossProjectIsolation(t *testing.T) {
	f := newAuditToolsFixture(t, true)
	projectA := createMCPTestProject(t, f.pool, f.projects, "Audit Owner A")
	projectB := createMCPTestProject(t, f.pool, f.projects, "Audit Other B")
	const secretURL = "https://owner-a-secret.test/"
	auditA := f.seedAudit(t, projectA.ID, secretURL, domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "auto"})
	pageA := f.seedPage(t, auditA.ID, secretURL, 200, 10, 0, 0, 50, "Secret")
	f.seedIssue(t, auditA.ID, &pageA, secretURL, "missing-title", nil)
	f.seedLighthouse(t, auditA.ID, pageA, "mobile", 50, nil)

	crossArgs := fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, projectB.ID, auditA.ID)
	for _, tool := range []string{"get_audit_status", "get_audit_issues", "get_audit_pages", "get_audit_lighthouse", "delete_site_audit"} {
		out := f.invoke(t, tool, crossArgs)
		if code := errorCode(t, out); code != "not_found" {
			t.Fatalf("%s cross-project code = %q (%s)", tool, code, out.Text)
		}
		raw, _ := json.Marshal(out.StructuredContent)
		if strings.Contains(out.Text, "owner-a-secret") || strings.Contains(string(raw), "owner-a-secret") {
			t.Fatalf("%s leaked project A data: %s / %s", tool, out.Text, raw)
		}
		if !strings.Contains(out.Text, "Audit "+auditA.ID.String()+" not found in this project.") {
			t.Fatalf("%s not_found text = %q", tool, out.Text)
		}
	}
	lighthouseCross := f.invoke(t, "get_audit_lighthouse", fmt.Sprintf(`{"projectId":%q,"auditId":%q,"url":%q}`, projectB.ID, auditA.ID, secretURL))
	if code := errorCode(t, lighthouseCross); code != "not_found" || strings.Contains(lighthouseCross.Text, "It tested") {
		t.Fatalf("lighthouse url cross-project = %q", lighthouseCross.Text)
	}
	listB := f.invokeOK(t, "list_site_audits", fmt.Sprintf(`{"projectId":%q}`, projectB.ID))
	if listB.Text != "No site audits in this project." {
		t.Fatalf("project B list = %q", listB.Text)
	}
	if _, err := f.audits.GetAudit(context.Background(), projectA.ID, auditA.ID); err != nil {
		t.Fatalf("cross-project delete removed audit A: %v", err)
	}

	missingProject := uuid.NewString()
	for _, tool := range []string{"list_site_audits", "get_audit_status"} {
		args := fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, missingProject, auditA.ID)
		if tool == "list_site_audits" {
			args = fmt.Sprintf(`{"projectId":%q}`, missingProject)
		}
		if code := errorCode(t, f.invoke(t, tool, args)); code != "not_found" {
			t.Fatalf("%s unknown project code = %q", tool, code)
		}
	}

	// The all-zero UUID passes UUIDPattern but never names a project or audit.
	const nilID = "00000000-0000-0000-0000-000000000000"
	assertNotFound := func(label string, out ToolOutput, wantText string) {
		t.Helper()
		if code := errorCode(t, out); code != "not_found" {
			t.Errorf("%s: code = %q, want not_found (%s)", label, code, out.Text)
		}
		if strings.Contains(out.Text, "required") || !strings.Contains(out.Text, wantText) {
			t.Errorf("%s: text = %q, want it to contain %q and not \"required\"", label, out.Text, wantText)
		}
	}
	for _, tool := range []string{"get_audit_status", "get_audit_issues", "get_audit_pages", "get_audit_lighthouse", "delete_site_audit"} {
		assertNotFound(tool+" nil auditId", f.invoke(t, tool, fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, projectA.ID, nilID)),
			"Audit "+nilID+" not found in this project.")
		assertNotFound(tool+" nil projectId", f.invoke(t, tool, fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, nilID, auditA.ID)),
			"Audit "+auditA.ID.String()+" not found in this project.")
	}
	assertNotFound("list_site_audits nil projectId", f.invoke(t, "list_site_audits", fmt.Sprintf(`{"projectId":%q}`, nilID)), "project not found")

	// run_site_audit checks the project before resolving or validating the target.
	before := f.lookups.Load()
	for _, pid := range []string{nilID, uuid.NewString()} {
		for _, target := range []string{"https://public-site.test/", "http://127.0.0.1:1/"} {
			out := f.invoke(t, "run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q}`, pid, target))
			assertNotFound("run_site_audit "+pid+" "+target, out, "project not found")
		}
	}
	if n := f.lookups.Load() - before; n != 0 {
		t.Errorf("run_site_audit for unknown projects resolved the target %d times, want 0", n)
	}

	deleteArgs := fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, projectA.ID, auditA.ID)
	deleted := f.invokeOK(t, "delete_site_audit", deleteArgs)
	dsc := wireMap(t, deleted.StructuredContent)
	if got := sortedKeys(dsc); !slices.Equal(got, []string{"auditId", "deleted"}) || dsc["deleted"] != true || dsc["auditId"] != auditA.ID.String() {
		t.Fatalf("delete structured = %v", dsc)
	}
	if want := "Deleted site audit " + auditA.ID.String() + ". Project context is kept."; deleted.Text != want {
		t.Fatalf("delete text = %q", deleted.Text)
	}
	if code := errorCode(t, f.invoke(t, "delete_site_audit", deleteArgs)); code != "not_found" {
		t.Fatalf("repeat delete code = %q", code)
	}
}

func TestAuditTools_RunSiteAudit_SSRFTargetsBlocked(t *testing.T) {
	f := newAuditToolsFixture(t, false)
	p := createMCPTestProject(t, f.pool, f.projects, "Audit SSRF")
	const blockedText = "The target URL is not allowed: it is not a public http(s) address. (code: target_blocked)"
	for _, tc := range []struct{ target, code string }{
		{"http://127.0.0.1:1/", "target_blocked"},
		{"http://169.254.169.254/", "target_blocked"},
		{"http://10.0.0.1/", "target_blocked"},
		{"http://[::1]/", "target_blocked"},
		{"ftp://example.com/", "validation_error"},
		{"file:///etc/passwd", "validation_error"},
	} {
		target := tc.target
		out := f.invoke(t, "run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q}`, p.ID, target))
		code := errorCode(t, out)
		if code != tc.code {
			t.Errorf("%s: code = %q, want %q (%s)", target, code, tc.code, out.Text)
		}
		switch code {
		case "target_blocked":
			if out.Text != blockedText {
				t.Errorf("%s: target_blocked text = %q", target, out.Text)
			}
			raw, _ := json.Marshal(out.StructuredContent)
			for _, leak := range []string{"127.0.0.1", "169.254", "10.0.0.1", "::1", "resolved"} {
				if strings.Contains(string(raw), leak) {
					t.Errorf("%s: structured content leaks %q: %s", target, leak, raw)
				}
			}
		case "validation_error":
			for _, leak := range []string{"resolved", "127.0.0.1", "169.254"} {
				if strings.Contains(out.Text, leak) {
					t.Errorf("%s: validation text leaks %q: %q", target, leak, out.Text)
				}
			}
		default:
			t.Errorf("%s: code = %q, want target_blocked or validation_error (%s)", target, code, out.Text)
		}
	}
	list := f.invokeOK(t, "list_site_audits", fmt.Sprintf(`{"projectId":%q}`, p.ID))
	if list.Text != "No site audits in this project." {
		t.Fatalf("blocked runs created audits: %q", list.Text)
	}
}

func TestAuditTools_SQLiteEndToEndLifecycleAndParity(t *testing.T) {
	bundle, _ := openMCPSQLiteBundle(t)

	body := strings.Repeat("SQLite MCP site audit fixture content for B2B SaaS SEO verification. ", 15)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>SQLite Home</title></head><body><h1>SQLite Home</h1><p>%s</p><a href="/no-title">No Title</a></body></html>`, body)
		case "/no-title":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta name="description" content="Missing title page."></head><body><p>%s</p><a href="/">Home</a></body></html>`, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)

	projSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projSvc)
	engine := jobs.NewEngine(bundle.Jobs, nil, jobs.EngineConfig{
		Concurrency:          2,
		PollInterval:         25 * time.Millisecond,
		WatchdogInterval:     time.Hour,
		ScheduleTickInterval: time.Hour,
	})
	providerReg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	cache := filecache.New(t.TempDir())
	auditSvc := audit.NewService(audit.ServiceOptions{
		Repo:             bundle.Audits,
		Projects:         projSvc,
		JobsEngine:       engine,
		Cache:            cache,
		NetGuard:         netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		RegistryProvider: func() *provider.Registry { return providerReg },
		AllowLoopback:    true,
		Logger:           slog.New(slog.DiscardHandler),
	})
	if err := engine.Register(audit.NewSiteAuditJob(auditSvc)); err != nil {
		t.Fatalf("register site_audit: %v", err)
	}
	engCtx, cancelEng := context.WithCancel(context.Background())
	if err := engine.Start(engCtx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	t.Cleanup(func() {
		cancelEng()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := engine.Shutdown(shutCtx); err != nil {
			t.Errorf("engine.Shutdown: %v", err)
		}
	})

	logs := &bytes.Buffer{}
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: projSvc, Context: ctxSvc},
		AuditToolDeps:   AuditToolDeps{Audits: auditSvc},
		Logger:          newCapturingLogger(logs),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	invoke := func(tool, args string) ToolOutput {
		t.Helper()
		out, err := reg.Invoke(mcpCallerCtx(), tool, json.RawMessage(args))
		if err != nil {
			t.Fatalf("Invoke(%s): protocol error %v", tool, err)
		}
		return out
	}
	invokeOK := func(tool, args string) ToolOutput {
		t.Helper()
		out := invoke(tool, args)
		if out.IsError {
			t.Fatalf("Invoke(%s) IsError: %s", tool, out.Text)
		}
		return out
	}

	projA := createMCPTestProject(t, nil, projSvc, "SQLite Audit A")
	projB := createMCPTestProject(t, nil, projSvc, "SQLite Audit B")
	pidA, pidB := projA.ID.String(), projB.ID.String()

	// 1. run_site_audit -> poll get_audit_status until completed.
	started := invokeOK("run_site_audit", fmt.Sprintf(`{"projectId":%q,"url":%q,"maxPages":10,"runLighthouse":false}`, pidA, site.URL+"/"))
	startSC := wireMap(t, started.StructuredContent)
	aid, _ := startSC["auditId"].(string)
	if aid == "" {
		t.Fatalf("run_site_audit missing auditId: %v", startSC)
	}

	deadline := time.Now().Add(30 * time.Second)
	var finalStatus map[string]any
	for {
		st := invokeOK("get_audit_status", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, pidA, aid))
		finalStatus = wireMap(t, st.StructuredContent)
		if finalStatus["status"] != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SQLite audit %s did not finish in 30s: %v", aid, finalStatus)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if finalStatus["status"] != "completed" {
		t.Fatalf("SQLite audit status = %v, want completed", finalStatus)
	}

	// 2. list_site_audits, get_audit_pages, get_audit_issues.
	listed := wireMap(t, invokeOK("list_site_audits", fmt.Sprintf(`{"projectId":%q}`, pidA)).StructuredContent)
	if listed["totalCount"] != float64(1) {
		t.Fatalf("list_site_audits totalCount = %v, want 1", listed["totalCount"])
	}
	pages := wireMap(t, invokeOK("get_audit_pages", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, pidA, aid)).StructuredContent)
	if pages["totalCount"] != float64(2) {
		t.Fatalf("get_audit_pages totalCount = %v, want 2", pages["totalCount"])
	}
	issues := wireMap(t, invokeOK("get_audit_issues", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, pidA, aid)).StructuredContent)
	if int(issues["totalCount"].(float64)) < 1 {
		t.Fatalf("get_audit_issues totalCount = %v, want >= 1", issues["totalCount"])
	}

	// 3. Cross-project isolation returns not_found.
	cross := invoke("get_audit_status", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, pidB, aid))
	if code := errorCode(t, cross); code != "not_found" {
		t.Fatalf("cross-project get_audit_status code = %q, want not_found", code)
	}

	// 4. delete_site_audit removes audit and subsequent read returns not_found.
	del := wireMap(t, invokeOK("delete_site_audit", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, pidA, aid)).StructuredContent)
	if del["deleted"] != true || del["auditId"] != aid {
		t.Fatalf("delete_site_audit = %v", del)
	}
	if code := errorCode(t, invoke("get_audit_status", fmt.Sprintf(`{"projectId":%q,"auditId":%q}`, pidA, aid))); code != "not_found" {
		t.Fatalf("post-delete get_audit_status code = %q, want not_found", code)
	}
}
