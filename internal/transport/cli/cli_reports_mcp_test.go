package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// reportMCPCall calls tool on session and returns its structured content,
// failing on a transport error or a tool error.
func reportMCPCall(t *testing.T, label string, session *mcp.ClientSession, tool string, args map[string]any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s %s: %v", label, tool, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("%s %s: marshal structured content: %v", label, tool, err)
	}
	if res.IsError {
		t.Fatalf("%s %s isError=true: %s", label, tool, raw)
	}
	var sc map[string]any
	if err := json.Unmarshal(raw, &sc); err != nil {
		t.Fatalf("%s %s structured content = %s: %v", label, tool, raw, err)
	}
	return sc
}

// TestCLIWebAndMCPStdio_ReportToolsWired proves both MCP composition roots wire
// the reporting runtime's report and template services into the reports
// group: an unwired service lists the tools but answers every call with an
// error. A report saved over stdio is read back over /mcp.
func TestCLIWebAndMCPStdio_ReportToolsWired(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "Reports MCP wiring", "example.com")

	wantBuiltins := func(label string, sc map[string]any) {
		t.Helper()
		if templates, _ := sc["templates"].([]any); len(templates) != 3 || sc["remaining"] != float64(10) {
			t.Fatalf("%s list_report_templates = %v, want 3 built-ins and 10 remaining", label, sc)
		}
	}

	// 1. quasarank mcp --stdio.
	var stdioErr mcptest.LockedBuffer
	stdioSrv := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
		deps := env.deps
		deps.Version = "dev"
		deps.In = stdin
		deps.Out = stdout
		deps.ErrOut = &stdioErr
		cmd := cli.NewRootCmd(deps)
		cmd.SetArgs(append([]string{"mcp", "--stdio"}, env.flags...))
		return cmd.ExecuteContext(context.Background())
	})
	stdioCtx, stdioCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer stdioCancel()
	stdioSession, err := stdioSrv.Connect(stdioCtx, mcp.NewClient(&mcp.Implementation{Name: "stdio-reports-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("stdio mcp initialize: %v (stderr=%s)", err, stdioErr.String())
	}
	wantBuiltins("stdio", reportMCPCall(t, "stdio", stdioSession, "list_report_templates", map[string]any{"projectId": projectID}))
	saved := reportMCPCall(t, "stdio", stdioSession, "save_report", map[string]any{
		"projectId": projectID,
		"title":     "Wiring report",
		"summary":   "Saved over stdio.",
		"html":      "<!doctype html><html><body><p>Wiring</p></body></html>",
	})
	reportID, _ := saved["reportId"].(string)
	if saved["created"] != true || saved["createdBy"] != "mcp" || reportID == "" {
		t.Fatalf("stdio save_report = %v, want a created mcp report", saved)
	}
	_ = stdioSession.Close()
	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); runErr != nil {
		t.Fatalf("mcp --stdio exit: %v (stderr=%s)", runErr, stdioErr.String())
	}

	// 2. quasarank web, /mcp over Streamable HTTP.
	webSrv := startWebServerWithDeps(t, env.deps, env.flags...)
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer httpCancel()
	httpSession, err := mcp.NewClient(&mcp.Implementation{Name: "web-reports-test", Version: "1"}, nil).Connect(httpCtx, &mcp.StreamableClientTransport{
		Endpoint:   webSrv.baseURL + httpserver.MCPPath,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	wantBuiltins("/mcp", reportMCPCall(t, "/mcp", httpSession, "list_report_templates", map[string]any{"projectId": projectID}))
	got := reportMCPCall(t, "/mcp", httpSession, "get_report", map[string]any{"projectId": projectID, "reportId": reportID})
	if got["title"] != "Wiring report" || got["sandboxUrl"] != webSrv.baseURL+"/r/"+reportID {
		t.Fatalf("/mcp get_report = %v, want the stdio report with a sandboxUrl on %s", got, webSrv.baseURL)
	}
	_ = httpSession.Close()
	webSrv.stop()
}
