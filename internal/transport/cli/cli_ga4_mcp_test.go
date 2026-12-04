package cli_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// ga4CLICallMCPTools calls two ga4 tools on session and returns each tool's
// error flag and structured content as normalized JSON.
func ga4CLICallMCPTools(t *testing.T, label string, session *mcp.ClientSession, projectID string) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := map[string]string{}
	for _, name := range []string{"get_google_analytics_measurement_health", "get_search_opportunities"} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"projectId": projectID}})
		if err != nil {
			t.Fatalf("%s %s: %v", label, name, err)
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("%s %s: marshal structured content: %v", label, name, err)
		}
		out[name] = fmt.Sprintf("isError=%v %s", res.IsError, fpcLoopbackOrigin.ReplaceAllString(string(raw), "http://127.0.0.1:PORT"))
	}
	return out
}

// TestCLIWebAndMCPStdio_GA4ToolsWired proves both MCP composition roots wire
// the GA4 and opportunity services into the ga4 group: an unwired service
// answers internal_error, a wired one the direct not_connected output with an
// absolute Integrations actionUrl.
func TestCLIWebAndMCPStdio_GA4ToolsWired(t *testing.T) {
	env, fake := newFPCGA4Env(t)
	projectID := env.createProject(t, "GA4 MCP wiring", "example.com")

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
	stdioSession, err := stdioSrv.Connect(stdioCtx, mcp.NewClient(&mcp.Implementation{Name: "stdio-ga4-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("stdio mcp initialize: %v (stderr=%s)", err, stdioErr.String())
	}
	stdioOut := ga4CLICallMCPTools(t, "stdio", stdioSession, projectID)
	_ = stdioSession.Close()
	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); runErr != nil {
		t.Fatalf("mcp --stdio exit: %v (stderr=%s)", runErr, stdioErr.String())
	}

	// 2. quasarank web, /mcp over Streamable HTTP.
	webSrv := startWebServerWithDeps(t, env.deps, env.flags...)
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer httpCancel()
	httpSession, err := mcp.NewClient(&mcp.Implementation{Name: "web-ga4-test", Version: "1"}, nil).Connect(httpCtx, &mcp.StreamableClientTransport{
		Endpoint:   webSrv.baseURL + httpserver.MCPPath,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	httpOut := ga4CLICallMCPTools(t, "/mcp", httpSession, projectID)
	_ = httpSession.Close()
	webSrv.stop()

	actionURL := "http://127.0.0.1:PORT/projects/" + projectID + "/integrations"
	for name, got := range stdioOut {
		if !strings.HasPrefix(got, "isError=true ") || !strings.Contains(got, `"code":"not_connected"`) ||
			!strings.Contains(got, `"status":"error"`) || !strings.Contains(got, `"actionUrl":"`+actionURL+`"`) {
			t.Fatalf("stdio %s = %s, want the not_connected output with actionUrl %s", name, got, actionURL)
		}
		if httpOut[name] != got {
			t.Fatalf("%s differs across transports:\nstdio: %s\n/mcp:  %s", name, got, httpOut[name])
		}
	}
	wantNoGA4Calls(t, "ga4 MCP wiring", fake, 0)
}
