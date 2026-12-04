package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

var rankMCPCreatedRe = regexp.MustCompile(`^Created rank config ([0-9a-f-]{36}) `)

// rankMCPTrackerList calls get_rank_tracker without a trackerId on session and
// returns the configs list form, failing on a tool error or any other shape.
func rankMCPTrackerList(t *testing.T, label string, session *mcp.ClientSession, projectID string) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_rank_tracker", Arguments: map[string]any{"projectId": projectID}})
	if err != nil {
		t.Fatalf("%s get_rank_tracker: %v", label, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("%s get_rank_tracker: marshal structured content: %v", label, err)
	}
	if res.IsError {
		t.Fatalf("%s get_rank_tracker isError=true: %s", label, raw)
	}
	var sc struct {
		Configs []map[string]any `json:"configs"`
	}
	if err := json.Unmarshal(raw, &sc); err != nil || sc.Configs == nil {
		t.Fatalf("%s get_rank_tracker structured content = %s (err=%v), want the configs list form", label, raw, err)
	}
	return sc.Configs
}

// TestCLIWebAndMCPStdio_RankToolsWired proves both MCP composition roots wire
// the rank service into the rank_tracking group: an unwired service lists the
// tools but answers every call with an error, a wired one the configs list.
func TestCLIWebAndMCPStdio_RankToolsWired(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "Rank MCP wiring", "example.com")
	stdout, stderr, err := env.run(t, "rank", "config", "create", "--project", projectID, "--domain", "example.com",
		"--country", "DE", "--language", "en", "--schedule", "weekly", "--timezone", "UTC")
	if err != nil {
		t.Fatalf("rank config create: %v (stderr=%s)", err, stderr)
	}
	m := rankMCPCreatedRe.FindStringSubmatch(stdout)
	if m == nil {
		t.Fatalf("rank config create output = %q, want %s", stdout, rankMCPCreatedRe)
	}
	configID := m[1]

	wantOneConfig := func(label string, configs []map[string]any) {
		t.Helper()
		if len(configs) != 1 || configs[0]["id"] != configID {
			t.Fatalf("%s get_rank_tracker configs = %v, want the one tracker %s", label, configs, configID)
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
	stdioSession, err := stdioSrv.Connect(stdioCtx, mcp.NewClient(&mcp.Implementation{Name: "stdio-rank-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("stdio mcp initialize: %v (stderr=%s)", err, stdioErr.String())
	}
	wantOneConfig("stdio", rankMCPTrackerList(t, "stdio", stdioSession, projectID))
	_ = stdioSession.Close()
	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); runErr != nil {
		t.Fatalf("mcp --stdio exit: %v (stderr=%s)", runErr, stdioErr.String())
	}

	// 2. quasarank web, /mcp over Streamable HTTP.
	webSrv := startWebServerWithDeps(t, env.deps, env.flags...)
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer httpCancel()
	httpSession, err := mcp.NewClient(&mcp.Implementation{Name: "web-rank-test", Version: "1"}, nil).Connect(httpCtx, &mcp.StreamableClientTransport{
		Endpoint:   webSrv.baseURL + httpserver.MCPPath,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	wantOneConfig("/mcp", rankMCPTrackerList(t, "/mcp", httpSession, projectID))
	_ = httpSession.Close()
	webSrv.stop()
}
