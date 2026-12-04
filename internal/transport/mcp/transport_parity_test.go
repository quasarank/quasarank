package mcptransport_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/audit"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const parityVersion = "0.7.0-parity"

var (
	parityUUID      = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	parityTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	parityLoopback  = regexp.MustCompile(`http://(127\.0\.0\.1|localhost):\d+`)
	// parityShareToken masks the random 32-character report share token.
	parityShareToken = regexp.MustCompile(`/r/share/[A-Za-z0-9_-]{32}`)
)

// parityMasterKey encrypts report share tokens in the in-process registries.
var parityMasterKey = []byte(strings.Repeat("p", 32))

// parityCall is one step's normalized result.
type parityCall struct {
	Tool       string `json:"tool"`
	IsError    bool   `json:"isError"`
	Structured any    `json:"structuredContent"`
}

// parityRun is everything one transport observed.
type parityRun struct {
	Tools     []any        `json:"tools"`
	Resources any          `json:"resources"`
	Calls     []parityCall `json:"calls"`
}

// parityAppsClient returns an MCP Apps capable client, so every transport
// negotiates the 77-tool catalog and the research widget resource.
func parityAppsClient(info *mcp.Implementation) *mcp.Client {
	return mcp.NewClient(info, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{Extensions: map[string]any{
		mcptransport.MCPAppsExtensionID: map[string]any{"mimeTypes": []any{mcptransport.MCPAppsResourceMIMEType}},
	}}})
}

// parityIDKeys are object keys whose string values are per-run identifiers (UUIDs or the
// audit pipeline's hex ids); they are masked wherever they appear.
var parityIDKeys = map[string]bool{"id": true, "pageId": true, "auditId": true, "jobId": true, "projectId": true}

func parityMaskIDs(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if _, isString := val.(string); isString && parityIDKeys[k] {
				x[k] = "<id>"
				continue
			}
			x[k] = parityMaskIDs(val)
		}
	case []any:
		for i := range x {
			x[i] = parityMaskIDs(x[i])
		}
	}
	return v
}

// parityNormalize masks per-run values (id fields, UUIDs, timestamps, loopback host:port and
// the transport label) and returns a JSON-decoded value for deep comparison.
func parityNormalize(t *testing.T, label string, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := parityUUID.ReplaceAllString(string(raw), "<uuid>")
	s = parityTimestamp.ReplaceAllString(s, "<time>")
	s = parityLoopback.ReplaceAllString(s, "http://<loopback>")
	s = parityShareToken.ReplaceAllString(s, "/r/share/<token>")
	s = strings.ReplaceAll(s, label, "<transport>")
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("unmarshal normalized: %v", err)
	}
	return parityMaskIDs(out)
}

func parityFixtureSite(t *testing.T) *httptest.Server {
	t.Helper()
	body := strings.Repeat("Parity fixture body copy for a deterministic technical audit across every transport. ", 12)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Parity Home</title></head><body><h1>Parity Home</h1><p>%s</p><a href="/about">About</a></body></html>`, body)
		case "/about":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta name="description" content="About page without a title."></head><body><p>%s</p><img src="/x.png"><a href="/">Home</a></body></html>`, body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.Close)
	return site
}

func parityClean(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, stmt := range []string{`DELETE FROM public.jobs`, `DELETE FROM public.projects`} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("cleanup %q: %v", stmt, err)
		}
	}
}

func parityNoLighthouse(string) (string, error) { return "", exec.ErrNotFound }

// runParityScenario drives the Loop 1 tool sequence over one connected session. label is a
// distinctive lowercase token (zqinmem, zqstdio, zqhttp) used in the project name and domain
// and masked by parityNormalize, so it never collides with ordinary text such as "http://".
func runParityScenario(t *testing.T, label string, cs *mcp.ClientSession, siteURL string) parityRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var run parityRun
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("%s: tools/list: %v", label, err)
	}
	sort.Slice(tools.Tools, func(i, j int) bool { return tools.Tools[i].Name < tools.Tools[j].Name })
	toolNames := make(map[string]bool, len(tools.Tools))
	for _, tool := range tools.Tools {
		toolNames[tool.Name] = true
		run.Tools = append(run.Tools, parityNormalize(t, label, tool))
	}
	if len(run.Tools) != 77 {
		t.Fatalf("%s: tools/list returned %d tools, want the 77-tool MCP Apps catalog", label, len(run.Tools))
	}
	resources, err := cs.ListResources(ctx, nil)
	if err != nil || len(resources.Resources) != 1 || resources.Resources[0].URI != mcptransport.MCPWidgetURI {
		t.Fatalf("%s: resources/list = %+v, %v; want the research widget", label, resources, err)
	}
	read, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcptransport.MCPWidgetURI})
	if err != nil || len(read.Contents) != 1 || !strings.Contains(read.Contents[0].Text, "<html") {
		t.Fatalf("%s: resources/read = %+v, %v; want the widget HTML", label, read, err)
	}
	run.Resources = parityNormalize(t, label, map[string]any{"list": resources.Resources, "read": read.Contents})
	for _, core := range []string{
		"list_projects", "create_project", "get_project_context", "update_project_context",
		"run_site_audit", "list_site_audits", "delete_site_audit", "get_audit_status",
		"get_audit_issues", "get_audit_pages", "get_audit_lighthouse",
	} {
		if !toolNames[core] {
			t.Fatalf("%s: tools/list missing Loop 1 core tool %q", label, core)
		}
	}

	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %s: %v", label, tool, err)
		}
		if res.IsError {
			t.Fatalf("%s: %s returned IsError: %+v", label, tool, res.StructuredContent)
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("%s: marshal %s structuredContent: %v", label, tool, err)
		}
		var sc map[string]any
		if err := json.Unmarshal(raw, &sc); err != nil {
			t.Fatalf("%s: %s structuredContent is not an object: %s", label, tool, raw)
		}
		run.Calls = append(run.Calls, parityCall{Tool: tool, IsError: res.IsError, Structured: parityNormalize(t, label, sc)})
		return sc
	}

	call("list_projects", map[string]any{})
	created := call("create_project", map[string]any{"name": "Parity " + label, "domain": label + ".parity.example.com"})
	project, _ := created["project"].(map[string]any)
	pid, _ := project["id"].(string)
	if pid == "" {
		t.Fatalf("%s: create_project returned no project.id: %v", label, created)
	}
	call("list_projects", map[string]any{})
	call("get_project_context", map[string]any{"projectId": pid})
	call("update_project_context", map[string]any{"projectId": pid, "updates": []any{
		map[string]any{"brandName": "Parity Brand"},
		map[string]any{"section": "business_overview", "content": "We audit parity."},
		map[string]any{"addCompetitors": []any{map[string]any{"domain": "rival.example.com", "name": "Rival"}}},
		map[string]any{"appendResearchLog": map[string]any{"summary": "Parity research entry."}},
	}})
	call("get_project_context", map[string]any{"projectId": pid})

	started := call("run_site_audit", map[string]any{"projectId": pid, "url": siteURL + "/", "maxPages": 10, "runLighthouse": false})
	aid, _ := started["auditId"].(string)
	if aid == "" {
		t.Fatalf("%s: run_site_audit returned no auditId: %v", label, started)
	}

	// Poll (without recording) until the audit finishes, then record the final status.
	deadline := time.Now().Add(45 * time.Second)
	for {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_audit_status", Arguments: map[string]any{"projectId": pid, "auditId": aid}})
		if err != nil {
			t.Fatalf("%s: poll get_audit_status: %v", label, err)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var st struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(raw, &st)
		if st.Status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: audit %s still running after 45s", label, aid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	status := call("get_audit_status", map[string]any{"projectId": pid, "auditId": aid})
	if status["status"] != "completed" {
		t.Fatalf("%s: audit finished with %v", label, status)
	}
	call("get_audit_issues", map[string]any{"projectId": pid, "auditId": aid})

	// Group 11: reports and report templates.
	call("list_report_templates", map[string]any{"projectId": pid})
	tmpl := call("save_report_template", map[string]any{
		"projectId": pid, "name": "Parity brief", "description": "Parity template.", "instructions": "Summarize the audit.",
	})
	tid, _ := tmpl["templateId"].(string)
	saved := call("save_report", map[string]any{
		"projectId": pid, "title": "Parity report", "summary": "Parity summary.", "skill": "seo-report", "templateId": tid,
		"html": "<!doctype html><html><body><h1>Parity</h1><pre>`x` ${y}</pre></body></html>",
	})
	rid, _ := saved["reportId"].(string)
	if tid == "" || rid == "" {
		t.Fatalf("%s: save_report_template/save_report returned no id: %v %v", label, tmpl, saved)
	}
	call("list_reports", map[string]any{"projectId": pid})
	call("get_report", map[string]any{"projectId": pid, "reportId": rid, "includeHtml": true})
	call("set_report_sharing", map[string]any{"projectId": pid, "reportId": rid, "public": true})
	call("set_report_sharing", map[string]any{"projectId": pid, "reportId": rid, "public": true})
	call("get_report", map[string]any{"projectId": pid, "reportId": rid})
	call("set_report_sharing", map[string]any{"projectId": pid, "reportId": rid, "public": false})
	call("delete_report", map[string]any{"projectId": pid, "reportId": rid})
	call("delete_report_template", map[string]any{"projectId": pid, "templateId": tid})

	// Group 12: MCP Apps widgets. The project has no Search Console
	// connection, so the source returns the cached not-connected prompt.
	prompt := call("get_search_console_performance", map[string]any{"projectId": pid})
	resultID, _ := prompt["resultId"].(string)
	if resultID == "" || prompt["reason"] != "not_connected" {
		t.Fatalf("%s: get_search_console_performance = %v, want a not-connected prompt with a resultId", label, prompt)
	}
	call("show_search_console_performance", map[string]any{"projectId": pid, "resultId": resultID})
	missing, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "show_serp_results", Arguments: map[string]any{"projectId": pid, "resultId": resultID}})
	if err != nil || !missing.IsError {
		t.Fatalf("%s: show_serp_results with a GSC resultId = %+v, %v; want a not_found tool error", label, missing, err)
	}
	run.Calls = append(run.Calls, parityCall{Tool: "show_serp_results", IsError: true, Structured: parityNormalize(t, label, missing.StructuredContent)})
	return run
}

func assertJSONRPCOnly(t *testing.T, raw string) {
	t.Helper()
	if strings.TrimSpace(raw) == "" {
		t.Fatal("stdio stdout is empty")
	}
	for i, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
			t.Fatalf("stdio stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
	}
}

func buildParityRegistry(t *testing.T, bundle *db.Bundle, logger *slog.Logger) (*mcptransport.Registry, *provider.Registry) {
	t.Helper()
	projSvc := projects.NewService(bundle.Projects)
	templateSvc := reports.NewTemplateService(bundle.ReportTemplates, projSvc, time.Now)
	ctxSvc := projctx.NewService(bundle.Context, projSvc, projctx.WithReportTemplates(templateSvc))
	parityCache := filecache.New(t.TempDir())
	googleSvc := google.NewService(google.ServiceOptions{
		MasterKey: parityMasterKey,
		Store:     bundle.GoogleConnections,
		Projects:  projSvc,
		Cache:     parityCache,
		HTTP:      netguard.NewTestClientAllowLoopback(),
	})
	gscSvc := gsc.NewService(gsc.ServiceOptions{Google: googleSvc, Cache: parityCache, HTTP: netguard.NewTestClientAllowLoopback()})
	reportSvc := reports.NewService(reports.ServiceDeps{
		Repo:      bundle.Reports,
		Templates: bundle.ReportTemplates,
		Projects:  projSvc,
		MasterKey: parityMasterKey,
		Now:       time.Now,
	})
	engine := jobs.NewEngine(bundle.Jobs, nil, jobs.EngineConfig{
		Concurrency: 2, PollInterval: 25 * time.Millisecond, WatchdogInterval: time.Hour, ScheduleTickInterval: time.Hour,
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
		Logger:           logger,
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
	reg, err := mcptransport.NewDefaultRegistry(mcptransport.ToolDeps{
		ProjectToolDeps: mcptransport.ProjectToolDeps{Projects: projSvc, Context: ctxSvc},
		AuditToolDeps:   mcptransport.AuditToolDeps{Audits: auditSvc},
		ReportsToolDeps: mcptransport.ReportsToolDeps{Reports: reportSvc, Templates: templateSvc},
		GSCToolDeps:     mcptransport.GSCToolDeps{GSC: gscSvc},
		Widgets:         mcptransport.NewWidgetStore(cache, projSvc, logger),
		Logger:          logger,
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	return reg, providerReg
}

func TestTransportParity_InMemoryStdioHTTP(t *testing.T) {
	// The in-process stdio command reads layered config; isolate it from the developer's.
	t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
	for _, k := range []string{
		"QUASARANK_CACHE_DIR",
		"QUASARANK_DATABASE_URL",
		"QUASARANK_DB_PROVIDER",
		"QUASARANK_SQLITE_PATH",
		"QUASARANK_ENV_FILE",
		"QUASARANK_HOST",
		"QUASARANK_PORT",
		"QUASARANK_FORMAT",
		"QUASARANK_BOOTSTRAP_TOKEN",
	} {
		t.Setenv(k, "")
	}

	backendRuns := map[string]parityRun{}
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			backendRuns[backend] = runTransportParityForBackend(t, backend)
		})
	}

	if len(backendRuns) == 2 {
		pgRun := backendRuns[config.DBProviderPostgres]
		sqRun := backendRuns[config.DBProviderSQLite]
		if !reflect.DeepEqual(pgRun.Tools, sqRun.Tools) {
			t.Fatalf("tools/list differs between postgres and sqlite")
		}
		if !reflect.DeepEqual(pgRun.Calls, sqRun.Calls) {
			w, _ := json.MarshalIndent(pgRun.Calls, "", "  ")
			g, _ := json.MarshalIndent(sqRun.Calls, "", "  ")
			t.Fatalf("normalized MCP parity scenario differs between postgres and sqlite:\npostgres: %s\nsqlite: %s", w, g)
		}
	}
}

func runTransportParityForBackend(t *testing.T, backend string) parityRun {
	t.Helper()
	site := parityFixtureSite(t)
	logger := slog.New(slog.DiscardHandler)

	var (
		pool         *pgxpool.Pool
		stdioArgs    []string
		inmemReg     *mcptransport.Registry
		httpReg      *mcptransport.Registry
		httpProvReg  *provider.Registry
		resetBetween func()
	)

	if backend == config.DBProviderPostgres {
		var dsn string
		pool, dsn = mcptransport.OpenMCPTestDBForTest(t)
		parityClean(t, pool)
		t.Cleanup(func() { parityClean(t, pool) })
		bundle := &db.Bundle{
			Provider:          config.DBProviderPostgres,
			Projects:          postgres.NewProjectRepository(pool),
			Claims:            postgres.NewClaimStore(pool),
			Context:           postgres.NewContextStore(pool),
			Jobs:              postgres.NewJobsStore(pool),
			Audits:            postgres.NewAuditRepository(pool),
			Reports:           postgres.NewReportRepository(pool),
			ReportTemplates:   postgres.NewReportTemplateRepository(pool),
			GoogleConnections: postgres.NewGoogleConnectionStore(pool),
			Ping:              pool.Ping,
			Close:             func() {},
		}
		inmemReg, httpProvReg = buildParityRegistry(t, bundle, logger)
		httpReg = inmemReg
		stdioArgs = []string{"mcp", "--stdio", "--database-url", dsn}
		resetBetween = func() { parityClean(t, pool) }
	} else {
		inmemBundle, _ := mcptransport.OpenMCPSQLiteBundleForTest(t)
		httpBundle, _ := mcptransport.OpenMCPSQLiteBundleForTest(t)
		inmemReg, _ = buildParityRegistry(t, inmemBundle, logger)
		httpReg, httpProvReg = buildParityRegistry(t, httpBundle, logger)
		stdioPath := testutil.NewTempSQLitePath(t)
		stdioArgs = []string{"mcp", "--stdio", "--sqlite-path", stdioPath}
		resetBetween = func() {}
	}

	clientInfo := &mcp.Implementation{Name: "parity-client", Version: "1"}
	runs := map[string]parityRun{}

	// 1. In-memory.
	{
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		server := mcptransport.NewServer(inmemReg, mcptransport.ServerOptions{
			Version: parityVersion, Source: mcptransport.SourceStdio, BaseURL: "http://127.0.0.1:7810", Logger: logger,
		})
		clientT, serverT := mcp.NewInMemoryTransports()
		ss, err := server.Connect(ctx, serverT, nil)
		if err != nil {
			t.Fatalf("in-memory server connect: %v", err)
		}
		cs, err := parityAppsClient(clientInfo).Connect(ctx, clientT, nil)
		if err != nil {
			t.Fatalf("in-memory client connect: %v", err)
		}
		runs["zqinmem"] = runParityScenario(t, "zqinmem", cs, site.URL)
		_ = cs.Close()
		_ = ss.Wait()
		cancel()
		resetBetween()
	}

	// 2. quasarank mcp --stdio over pipes, through the shared mcptest harness.
	{
		var stderr mcptest.LockedBuffer
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			cmd := cli.NewRootCmd(cli.Deps{
				Version:            parityVersion,
				In:                 stdin,
				Out:                stdout,
				ErrOut:             &stderr,
				AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
				LighthouseLookPath: parityNoLighthouse,
			})
			cmd.SetArgs(stdioArgs)
			return cmd.ExecuteContext(context.Background())
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cs, err := stdio.Connect(ctx, parityAppsClient(clientInfo))
		if err != nil {
			stdio.CloseStdin()
			t.Fatalf("stdio connect: %v (stderr=%s)", err, stderr.String())
		}
		runs["zqstdio"] = runParityScenario(t, "zqstdio", cs, site.URL)
		stdio.CloseStdin()
		if err := stdio.Wait(15 * time.Second); err != nil {
			t.Fatalf("mcp --stdio exit: %v (stderr=%s)", err, stderr.String())
		}
		_ = cs.Close()
		cancel()
		assertJSONRPCOnly(t, stdio.Stdout.String())
		if errText := stderr.String(); strings.Contains(errText, `"jsonrpc"`) || strings.Contains(errText, "session_id") {
			t.Fatalf("stdio stderr carries JSON-RPC frames or SDK session logs: %s", errText)
		}
		resetBetween()
	}

	// 3. Streamable HTTP against a full httpserver.
	{
		httpSrv, err := httpserver.New(httpserver.Options{
			Config:   config.DefaultConfig(),
			Version:  parityVersion,
			Registry: httpProvReg,
			Logger:   logger,
			MCP:      &httpserver.MCPOptions{Registry: httpReg},
		})
		if err != nil {
			t.Fatalf("httpserver.New: %v", err)
		}
		ts := httptest.NewServer(httpSrv.Handler())
		defer ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cs, err := parityAppsClient(clientInfo).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: ts.URL + httpserver.MCPPath, HTTPClient: &http.Client{},
		}, nil)
		if err != nil {
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		runs["zqhttp"] = runParityScenario(t, "zqhttp", cs, site.URL)
		if err := cs.Close(); err != nil {
			t.Fatalf("streamable HTTP close: %v", err)
		}
		cancel()

		for name, mut := range map[string]func(*http.Request){
			"non-loopback Host": func(r *http.Request) { r.Host = "evil.example.com" },
			"foreign Origin":    func(r *http.Request) { r.Header.Set("Origin", "http://evil.example.com") },
		} {
			req, err := http.NewRequest(http.MethodPost, ts.URL+httpserver.MCPPath,
				strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			mut(req)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s: status = %d, want 403", name, resp.StatusCode)
			}
		}
	}

	want := runs["zqinmem"]
	for _, label := range []string{"zqstdio", "zqhttp"} {
		got := runs[label]
		if !reflect.DeepEqual(want.Resources, got.Resources) {
			t.Fatalf("resources differ between inmemory and %s", label)
		}
		if !reflect.DeepEqual(want.Tools, got.Tools) {
			w, _ := json.MarshalIndent(want.Tools, "", "  ")
			g, _ := json.MarshalIndent(got.Tools, "", "  ")
			t.Fatalf("tools/list differs between inmemory and %s:\ninmemory: %s\n%s: %s", label, w, label, g)
		}
		if len(want.Calls) != len(got.Calls) {
			t.Fatalf("%s made %d calls, inmemory %d", label, len(got.Calls), len(want.Calls))
		}
		for i := range want.Calls {
			if !reflect.DeepEqual(want.Calls[i], got.Calls[i]) {
				w, _ := json.MarshalIndent(want.Calls[i], "", "  ")
				g, _ := json.MarshalIndent(got.Calls[i], "", "  ")
				t.Fatalf("call %d (%s) differs between inmemory and %s:\ninmemory: %s\n%s: %s", i, want.Calls[i].Tool, label, w, label, g)
			}
		}
	}
	return want
}

func TestLoop2Closure_SchemaVersionFrozenAtTwo(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		sqlitePath := testutil.NewTempSQLitePath(t)
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = sqlitePath
		cfg.DatabaseURL = ""

		bundle, err := db.Open(ctx, cfg, 2)
		if err != nil {
			t.Fatalf("db.Open(sqlite): %v", err)
		}
		t.Cleanup(bundle.Close)

		sdb, err := sqlite.OpenDB(ctx, sqlitePath, 2)
		if err != nil {
			t.Fatalf("sqlite.OpenDB: %v", err)
		}
		t.Cleanup(func() { _ = sdb.Close() })

		var schemaVersion int
		if err := sdb.ReadDB().QueryRowContext(ctx, `SELECT schema_version FROM lab_schema_meta`).Scan(&schemaVersion); err != nil {
			t.Fatalf("sqlite query lab_schema_meta: %v", err)
		}
		if schemaVersion != 2 {
			t.Fatalf("sqlite lab_schema_meta.schema_version = %d, want 2", schemaVersion)
		}
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderPostgres
		cfg.DatabaseURL = dsn

		bundle, err := db.Open(ctx, cfg, 2)
		if err != nil {
			t.Fatalf("db.Open(postgres): %v", err)
		}
		t.Cleanup(bundle.Close)

		pool, err := postgres.OpenPool(ctx, dsn, 2)
		if err != nil {
			t.Fatalf("postgres.OpenPool: %v", err)
		}
		t.Cleanup(pool.Close)

		var schemaVersion int
		if err := pool.QueryRow(ctx, `SELECT schema_version FROM lab_schema_meta`).Scan(&schemaVersion); err != nil {
			t.Fatalf("postgres query lab_schema_meta: %v", err)
		}
		if schemaVersion != 2 {
			t.Fatalf("postgres lab_schema_meta.schema_version = %d, want 2", schemaVersion)
		}
	})
}
