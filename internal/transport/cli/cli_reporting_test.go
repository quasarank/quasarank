package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// reportingHTTP is a session-authenticated client for one running web root.
type reportingHTTP struct {
	t       *testing.T
	baseURL string
	client  *http.Client
	cookie  *http.Cookie
}

func newReportingHTTP(t *testing.T, webSrv *runningWebServer) *reportingHTTP {
	t.Helper()
	client := &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &reportingHTTP{t: t, baseURL: webSrv.baseURL, client: client, cookie: exchangeBootstrapCookie(t, client, webSrv.launchURL)}
}

// do sends method path with an optional JSON body; withSession attaches the
// session cookie.
func (h *reportingHTTP) do(method, path string, body any, withSession bool) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal %s %s body: %v", method, path, err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.baseURL+path, rdr)
	if err != nil {
		h.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withSession {
		req.AddCookie(h.cookie)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// createEmbed creates an embed through the REST plane and returns its raw token.
func (h *reportingHTTP) createEmbed(projectID, widgetType string, config map[string]any) string {
	h.t.Helper()
	status, raw := h.do(http.MethodPost, "/api/v1/projects/"+projectID+"/embeds",
		map[string]any{"widget_type": widgetType, "title": "Embed " + widgetType, "config_json": config}, true)
	if status != http.StatusCreated {
		h.t.Fatalf("create %s embed status = %d (body=%s)", widgetType, status, raw)
	}
	var res struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Token == "" {
		h.t.Fatalf("decode embed create: %v (body=%s)", err, raw)
	}
	return res.Token
}

// canonicalJSON re-encodes raw with sorted keys and exact numbers.
func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	return string(out)
}

// callMCPStructured calls tool over session and returns its structured content
// as canonical JSON, failing on a tool error.
func callMCPStructured(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("%s: marshal structured content: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("%s isError=true: %s", tool, raw)
	}
	return canonicalJSON(t, raw)
}

func createRankConfig(t *testing.T, env *fpcEnv, projectID, domainName string) string {
	t.Helper()
	stdout, stderr, err := env.run(t, "rank", "config", "create", "--project", projectID, "--domain", domainName,
		"--country", "DE", "--language", "en", "--schedule", "weekly", "--timezone", "UTC")
	if err != nil {
		t.Fatalf("rank config create: %v (stderr=%s)", err, stderr)
	}
	m := rankMCPCreatedRe.FindStringSubmatch(stdout)
	if m == nil {
		t.Fatalf("rank config create output = %q", stdout)
	}
	return m[1]
}

// TestReportingRuntime_BothRootsShareOneWidgetStore proves A50-8 and m21 on
// both composition roots: `quasarank mcp` and `quasarank web` each build one
// WidgetStore that the MCP tool deps, the reporting runtime and the embed
// snapshot resolver share, and each wires non-nil dashboard, reports,
// templates and embeds services (web also hands exactly those to HTTP).
func TestReportingRuntime_BothRootsShareOneWidgetStore(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "Reporting wiring", "example.com")

	var mu sync.Mutex
	reports := map[string]cli.WiringReport{}
	deps := cli.WithWiringObserver(env.deps, func(r cli.WiringReport) {
		mu.Lock()
		defer mu.Unlock()
		reports[r.Root] = r
	})

	// 1. quasarank mcp --stdio.
	var stdioErr mcptest.LockedBuffer
	stdioSrv := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
		d := deps
		d.Version = "dev"
		d.In = stdin
		d.Out = stdout
		d.ErrOut = &stdioErr
		cmd := cli.NewRootCmd(d)
		cmd.SetArgs(append([]string{"mcp", "--stdio"}, env.flags...))
		return cmd.ExecuteContext(context.Background())
	})
	stdioCtx, stdioCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer stdioCancel()
	session, err := stdioSrv.Connect(stdioCtx, mcp.NewClient(&mcp.Implementation{Name: "stdio-reporting-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("stdio mcp initialize: %v (stderr=%s)", err, stdioErr.String())
	}
	_ = session.Close()
	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); runErr != nil {
		t.Fatalf("mcp --stdio exit: %v (stderr=%s)", runErr, stdioErr.String())
	}

	// 2. quasarank web: the reporting routes answer, so the services are mounted.
	webSrv := startWebServerWithDeps(t, deps, env.flags...)
	h := newReportingHTTP(t, webSrv)
	for _, path := range []string{"/dashboard", "/reports", "/templates", "/embeds"} {
		if status, raw := h.do(http.MethodGet, "/api/v1/projects/"+projectID+path, nil, true); status != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%s)", path, status, raw)
		}
	}
	webSrv.stop()

	mu.Lock()
	defer mu.Unlock()
	for _, root := range []string{"mcp", "web"} {
		r, ok := reports[root]
		if !ok {
			t.Fatalf("root %q reported no wiring (got %v)", root, reports)
		}
		if !r.SharedWidgetStore {
			t.Errorf("root %q: the MCP tools, the reporting runtime and the snapshot resolver do not share one WidgetStore", root)
		}
		if !r.Dashboard || !r.Reports || !r.Templates || !r.Embeds {
			t.Errorf("root %q reporting services = %+v, want all four non-nil", root, r)
		}
	}
	if !reports["web"].HTTPWired {
		t.Error("web root does not hand the reporting runtime's services to the HTTP options")
	}
}

// TestEmbedPayloads_MatchMCPOutput proves A50-6 through the real web root: for
// the same connected fixtures, /e/<token>/data is byte-equal (canonical JSON)
// to the get_search_console_performance and get_rank_tracker structured
// content. It also covers a disconnected project's 200 ok:false payload
// without connectUrl (ruling 13) and the cross-project tracker_id 404.
func TestEmbedPayloads_MatchMCPOutput(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projA := env.createProject(t, "Embeds connected", "example.com")
	env.authorize(t, "--project", projA)
	if _, stderr, err := env.run(t, "gsc", "sites", "--project", projA, "--bind", fpcSite); err != nil {
		t.Fatalf("gsc sites --bind: %v (stderr=%s)", err, stderr)
	}
	projB := env.createProject(t, "Embeds disconnected", "other.example.org")
	trackerA := createRankConfig(t, env, projA, "example.com")
	trackerB := createRankConfig(t, env, projB, "other.example.org")
	for _, kw := range []string{"crm software", "erp suite"} {
		if _, stderr, err := env.run(t, "rank", "keywords", "add", "--project", projA, "--config", trackerA, "--keywords", kw); err != nil {
			t.Fatalf("rank keywords add: %v (stderr=%s)", err, stderr)
		}
	}
	if _, stderr, err := env.run(t, "rank", "keywords", "add", "--project", projB, "--config", trackerB, "--keywords", "foreign secret keyword"); err != nil {
		t.Fatalf("rank keywords add B: %v (stderr=%s)", err, stderr)
	}

	webSrv := startWebServerWithDeps(t, env.deps, env.flags...)
	h := newReportingHTTP(t, webSrv)
	gscToken := h.createEmbed(projA, "search_console_performance", map[string]any{})
	rankToken := h.createEmbed(projA, "rank_overview", map[string]any{"tracker_id": trackerA})
	rankListToken := h.createEmbed(projA, "rank_overview", map[string]any{})
	disconnectedToken := h.createEmbed(projB, "search_console_performance", map[string]any{})

	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer mcpCancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "web-embed-payload-test", Version: "1"}, nil).Connect(mcpCtx, &mcp.StreamableClientTransport{
		Endpoint:   webSrv.baseURL + httpserver.MCPPath,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	defer func() { _ = session.Close() }()

	embedData := func(token, query string) (int, []byte) {
		t.Helper()
		return h.do(http.MethodGet, "/e/"+token+"/data"+query, nil, false)
	}

	// Search Console: the embed default query (type web, limit 100) equals the
	// tool call with the same arguments.
	wantGSC := callMCPStructured(t, session, "get_search_console_performance", map[string]any{"projectId": projA, "type": "web", "rowLimit": 100})
	status, raw := embedData(gscToken, "")
	if status != http.StatusOK {
		t.Fatalf("GSC embed data status = %d (body=%s)", status, raw)
	}
	if got := canonicalJSON(t, raw); got != wantGSC {
		t.Fatalf("GSC embed payload differs from get_search_console_performance:\nembed: %s\nmcp:   %s", got, wantGSC)
	}
	if !strings.Contains(wantGSC, `"ok":true`) || !strings.Contains(wantGSC, `"rows":[{`) {
		t.Fatalf("GSC fixture is not connected with rows: %s", wantGSC)
	}
	wantPaged := callMCPStructured(t, session, "get_search_console_performance", map[string]any{
		"projectId": projA, "type": "web", "rowLimit": 2, "startRow": 1, "dimensions": []string{"query", "page"},
	})
	if _, raw := embedData(gscToken, "?dimensions=query,page&limit=2&startRow=1"); canonicalJSON(t, raw) != wantPaged {
		t.Fatalf("paged GSC embed payload differs:\nembed: %s\nmcp:   %s", canonicalJSON(t, raw), wantPaged)
	}

	// Rank: the pinned tracker's default page equals get_rank_tracker.
	wantRank := callMCPStructured(t, session, "get_rank_tracker", map[string]any{"projectId": projA, "trackerId": trackerA})
	status, raw = embedData(rankToken, "")
	if status != http.StatusOK {
		t.Fatalf("rank embed data status = %d (body=%s)", status, raw)
	}
	if got := canonicalJSON(t, raw); got != wantRank {
		t.Fatalf("rank embed payload differs from get_rank_tracker:\nembed: %s\nmcp:   %s", got, wantRank)
	}
	if !strings.Contains(wantRank, "crm software") {
		t.Fatalf("rank fixture has no rows: %s", wantRank)
	}
	wantList := callMCPStructured(t, session, "get_rank_tracker", map[string]any{"projectId": projA})
	if _, raw := embedData(rankListToken, ""); canonicalJSON(t, raw) != wantList {
		t.Fatalf("rank list embed differs from get_rank_tracker list form:\nembed: %s\nmcp:   %s", canonicalJSON(t, raw), wantList)
	}

	// Cross-project tracker_id (Task 7 MUST): project A's embed never serves B.
	status, raw = embedData(rankListToken, "?tracker_id="+trackerB)
	if status != http.StatusNotFound || strings.Contains(string(raw), "foreign secret keyword") || strings.Contains(string(raw), "other.example.org") {
		t.Fatalf("cross-project tracker = %d %s, want 404 with no project B data", status, raw)
	}

	// Disconnected Search Console (ruling 13): 200 ok:false, never connectUrl.
	status, raw = embedData(disconnectedToken, "")
	if status != http.StatusOK {
		t.Fatalf("disconnected GSC embed status = %d (body=%s), want 200", status, raw)
	}
	if got := canonicalJSON(t, raw); got != `{"connected":false,"ok":false,"reason":"not_connected","rows":[]}` {
		t.Fatalf("disconnected GSC embed payload = %s", got)
	}
	if strings.Contains(string(raw), "connectUrl") || strings.Contains(string(raw), "127.0.0.1") {
		t.Fatalf("public embed leaked a connect URL: %s", raw)
	}
	webSrv.stop()
}
