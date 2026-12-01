package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
)

const wantMCPTokenRestartNote = "note: restart any running quasarank web process to pick up the updated .env token"

// startStdioMCP runs `quasarank mcp --stdio --database-url dsn` in the background over pipes
// through the shared mcptest harness. deps.In, deps.Out and deps.ErrOut are replaced by the
// pipes and stderr.
func startStdioMCP(deps cli.Deps, dsn string, stderr io.Writer) *mcptest.StdioServer {
	return mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
		deps.In, deps.Out, deps.ErrOut = stdin, stdout, stderr
		cmd := cli.NewRootCmd(deps)
		cmd.SetArgs([]string{"mcp", "--stdio", "--database-url", dsn})
		return cmd.ExecuteContext(context.Background())
	})
}

func TestMCPCLI_StdioServesOnlyJSONRPCOnStdout(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)

	var stderrBuf mcptest.LockedBuffer
	srv := startStdioMCP(cli.Deps{
		Version:            "1.2.3-test",
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		LighthouseLookPath: noLighthouseLookPath,
	}, dsn, &stderrBuf)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := srv.Connect(ctx, client)
	if err != nil {
		t.Fatalf("initialize over stdio failed: %v (stderr=%s)", err, stderrBuf.String())
	}
	if got := session.InitializeResult(); got == nil || got.ServerInfo == nil || got.ServerInfo.Version != "1.2.3-test" {
		t.Fatalf("initialize result = %+v, want server version 1.2.3-test", got)
	}

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	toolNames := make(map[string]bool, len(tools.Tools))
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		toolNames[tool.Name] = true
		names = append(names, tool.Name)
	}
	if len(tools.Tools) < 11 {
		t.Fatalf("tools/list returned %d tools, want at least 11: %v", len(tools.Tools), names)
	}
	for _, want := range []string{
		"list_projects", "create_project", "get_project_context", "update_project_context",
		"run_site_audit", "list_site_audits", "delete_site_audit", "get_audit_status",
		"get_audit_issues", "get_audit_pages", "get_audit_lighthouse",
		"save_project_website_setup", "get_suggested_keywords", "list_saved_keywords",
		"get_backlinks_overview", "get_backlinks_profile",
		"get_ai_visibility_tracker",
	} {
		if !toolNames[want] {
			t.Fatalf("tools/list missing expected tool %q: %v", want, names)
		}
	}

	created, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "create_project",
		Arguments: map[string]any{"name": "Stdio Project", "domain": "stdio.example.com"},
	})
	if err != nil {
		t.Fatalf("create_project: %v", err)
	}
	if created.IsError {
		t.Fatalf("create_project returned IsError: %+v", created.StructuredContent)
	}
	var createdOut struct {
		Project struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"project"`
	}
	remarshalInto(t, created.StructuredContent, &createdOut)
	if createdOut.Project.ID == "" {
		t.Fatalf("create_project structuredContent missing project.id: %+v", created.StructuredContent)
	}

	listed, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_projects", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("list_projects: %v", err)
	}
	if listed.IsError {
		t.Fatalf("list_projects returned IsError: %+v", listed.StructuredContent)
	}
	var listOut struct {
		Projects []struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"projects"`
	}
	remarshalInto(t, listed.StructuredContent, &listOut)
	found := false
	for _, p := range listOut.Projects {
		if p.ID == createdOut.Project.ID {
			found = true
			if !strings.HasPrefix(p.URL, "http://127.0.0.1:") {
				t.Fatalf("list_projects url = %q, want prefix http://127.0.0.1:", p.URL)
			}
		}
	}
	if !found {
		t.Fatalf("list_projects did not return created project %s: %+v", createdOut.Project.ID, listOut.Projects)
	}

	trackerRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_ai_visibility_tracker",
		Arguments: map[string]any{"projectId": createdOut.Project.ID},
	})
	if err != nil {
		t.Fatalf("get_ai_visibility_tracker: %v", err)
	}
	if trackerRes.IsError {
		t.Fatalf("get_ai_visibility_tracker returned IsError: %+v", trackerRes.StructuredContent)
	}
	var trackerEnv struct {
		Status string `json:"status"`
		Data   struct {
			Configured bool `json:"configured"`
		} `json:"data"`
	}
	remarshalInto(t, trackerRes.StructuredContent, &trackerEnv)
	if trackerEnv.Status != "success" || trackerEnv.Data.Configured {
		t.Fatalf("get_ai_visibility_tracker = %+v, want status=success configured=false", trackerEnv)
	}

	// Verify newly wired Group 1 (website setup) and Group 2 (keywords) services respond live over stdio.
	setupRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "save_project_website_setup",
		Arguments: map[string]any{
			"projectId":         createdOut.Project.ID,
			"name":              "Stdio Brand",
			"domain":            "stdio.example.com",
			"overview":          "Stdio wired B2B SaaS overview.",
			"competitors":       []map[string]any{},
			"suggestedKeywords": []string{"b2b saas analytics"},
		},
	})
	if err != nil || setupRes.IsError {
		t.Fatalf("save_project_website_setup over stdio failed: err=%v isError=%v sc=%+v", err, setupRes != nil && setupRes.IsError, setupRes)
	}
	suggRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_suggested_keywords",
		Arguments: map[string]any{"projectId": createdOut.Project.ID},
	})
	if err != nil || suggRes.IsError {
		t.Fatalf("get_suggested_keywords over stdio failed: err=%v isError=%v sc=%+v", err, suggRes != nil && suggRes.IsError, suggRes)
	}
	savedListRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_saved_keywords",
		Arguments: map[string]any{"projectId": createdOut.Project.ID},
	})
	if err != nil || savedListRes.IsError {
		t.Fatalf("list_saved_keywords over stdio failed: err=%v isError=%v sc=%+v", err, savedListRes != nil && savedListRes.IsError, savedListRes)
	}

	// stdin EOF ends the server and the command.
	srv.CloseStdin()
	if runErr := srv.Wait(5 * time.Second); errors.Is(runErr, mcptest.ErrStillRunning) {
		t.Fatal("mcp --stdio did not return within 5s of stdin EOF")
	} else if runErr != nil {
		t.Fatalf("mcp --stdio after stdin EOF returned %v, want nil (stderr=%s)", runErr, stderrBuf.String())
	}
	_ = session.Close()

	raw := srv.Stdout.String()
	if strings.TrimSpace(raw) == "" {
		t.Fatal("recorded stdout is empty")
	}
	for i, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("stdout line %d is not a JSON object: %q (%v)", i, line, err)
		}
		if frame["jsonrpc"] != "2.0" {
			t.Fatalf("stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
	}
	if stderr := stderrBuf.String(); strings.Contains(stderr, `"jsonrpc"`) || strings.Contains(stderr, "session_id") {
		t.Fatalf("stderr carries a JSON-RPC frame or SDK Info log: %s", stderr)
	}
}

// TestMCPCLI_StdioServiceLogsGoToRedactedStderr triggers a deterministic audit.Service Warn
// (a stored crawler credential for the loopback fixture host whose ciphertext cannot be
// decrypted) and proves the line lands on the command's stderr through the CLI logger, never
// on stdout and never on the process-global slog default.
func TestMCPCLI_StdioServiceLogsGoToRedactedStderr(t *testing.T) {
	isolateEnv(t)
	pool, dsn := openCLITestPool(t)
	site := newCLIAuditFixtureServer(t)

	const cookieCanary = "STDIO_LOG_COOKIE_CANARY"
	stdout, stderr, err := runCLI(t, cli.Deps{},
		"project", "create", "--name", "Stdio Log Project", "--domain", "stdio-log.example.com",
		"--database-url", dsn, "--format", "json",
	)
	if err != nil {
		t.Fatalf("project create: %v (stderr=%s)", err, stderr)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	remarshalInto(t, json.RawMessage(stdout), &projResp)
	projectID := projResp.Project.ID.String()
	// The CLI rejects IP hosts, so the undecryptable row is seeded directly; it cascades away
	// with the project in cleanCLITables.
	seedCtx, seedCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer seedCancel()
	if _, err := pool.Exec(seedCtx, `
		INSERT INTO public.crawler_credentials (project_id, host, provider, secret_payload_enc)
		VALUES ($1, '127.0.0.1', 'cookie', $2)`, projResp.Project.ID, "enc:v1:"+cookieCanary); err != nil {
		t.Fatalf("seed crawler credential: %v", err)
	}

	var stderrBuf mcptest.LockedBuffer
	srv := startStdioMCP(cli.Deps{
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
	}, dsn, &stderrBuf)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := srv.Connect(ctx, client)
	if err != nil {
		t.Fatalf("initialize over stdio failed: %v (stderr=%s)", err, stderrBuf.String())
	}
	started, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_site_audit",
		Arguments: map[string]any{
			"projectId": projectID, "url": site.URL + "/", "maxPages": 10, "runLighthouse": false,
		},
	})
	if err != nil {
		t.Fatalf("run_site_audit: %v", err)
	}
	if started.IsError {
		t.Fatalf("run_site_audit returned IsError: %+v", started.StructuredContent)
	}

	const wantLine = `level=WARN msg="audit: resolve crawler credential failed"`
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(stderrBuf.String(), wantLine) {
		if time.Now().After(deadline) {
			t.Fatalf("audit.Service warning never reached the command stderr; stderr=%q", stderrBuf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	srv.CloseStdin()
	if runErr := srv.Wait(15 * time.Second); errors.Is(runErr, mcptest.ErrStillRunning) {
		t.Fatal("mcp --stdio did not return after stdin EOF")
	} else if runErr != nil {
		t.Fatalf("mcp --stdio after stdin EOF returned %v (stderr=%s)", runErr, stderrBuf.String())
	}
	_ = session.Close()

	errText, outText := stderrBuf.String(), srv.Stdout.String()
	if strings.Contains(outText, "resolve crawler credential") {
		t.Fatal("service log line reached stdout")
	}
	if strings.Contains(errText+outText, "STDIO_LOG_COOKIE_CANARY") {
		t.Fatal("credential secret leaked into stdio output")
	}
	for i, line := range strings.Split(strings.TrimSuffix(outText, "\n"), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
			t.Fatalf("stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
	}
}

func TestMCPCLI_StdioSIGTERMShutsDownCleanly(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)

	var stderrBuf mcptest.LockedBuffer
	srv := startStdioMCP(cli.Deps{
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		LighthouseLookPath: noLighthouseLookPath,
	}, dsn, &stderrBuf)
	defer srv.CloseStdin()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := srv.Connect(ctx, client)
	if err != nil {
		t.Fatalf("initialize over stdio failed: %v (stderr=%s)", err, stderrBuf.String())
	}
	defer session.Close()

	// The signal handler is installed before the DB bootstrap, so it is active once
	// initialize has been answered.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	if runErr := srv.Wait(10 * time.Second); errors.Is(runErr, mcptest.ErrStillRunning) {
		t.Fatal("mcp --stdio did not return within 10s of SIGTERM")
	} else if runErr != nil {
		t.Fatalf("mcp --stdio after SIGTERM returned %v, want nil (stderr=%s)", runErr, stderrBuf.String())
	}
}

func TestMCPCLI_StdioStartupFailureKeepsStdoutEmpty(t *testing.T) {
	isolateEnv(t)

	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantMsg  string
	}{
		{
			name:     "unreachable database",
			args:     []string{"mcp", "--stdio", "--database-url", "postgres://127.0.0.1:1/x_test?connect_timeout=1"},
			wantCode: 1,
		},
		{
			name:     "unknown flag",
			args:     []string{"mcp", "--stdio", "--bogus"},
			wantCode: 2,
			wantMsg:  "unknown flag: --bogus",
		},
		{
			name:     "missing --stdio",
			args:     []string{"mcp"},
			wantCode: 2,
			wantMsg:  "quasarank mcp requires --stdio; the HTTP transport is served by quasarank web at /mcp",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr mcptest.LockedBuffer
			cmd := cli.NewRootCmd(cli.Deps{
				In:                 strings.NewReader(""),
				Out:                &stdout,
				ErrOut:             &stderr,
				AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
				LighthouseLookPath: noLighthouseLookPath,
			})
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(context.Background())
			if err == nil {
				t.Fatal("expected a startup error")
			}
			if got := cli.ExitCode(err); got != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (err=%v)", got, tc.wantCode, err)
			}
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error = %q, want it to contain %q", err.Error(), tc.wantMsg)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout carried %d bytes on startup failure: %q", stdout.Len(), stdout.String())
			}
		})
	}
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}\n$`)

func TestMCPCLI_TokenLifecycle_RevealSetClearAndEnvLock(t *testing.T) {
	isolateEnv(t)
	// Point database_url to an unreachable endpoint to prove mcp token commands never touch PostgreSQL.
	t.Setenv("QUASARANK_DATABASE_URL", "postgres://127.0.0.1:1/unreachable_test?connect_timeout=1")

	envFile := filepath.Join(t.TempDir(), "quasarank", ".env")
	const initialComments = "# Quasarank test dotenv\nQUASARANK_PORT=7820\n"
	if err := os.MkdirAll(filepath.Dir(envFile), 0o700); err != nil {
		t.Fatalf("mkdir env dir: %v", err)
	}
	if err := os.WriteFile(envFile, []byte(initialComments), 0o600); err != nil {
		t.Fatalf("seed env file: %v", err)
	}

	run := func(stdin string, args ...string) (string, string, error) {
		t.Helper()
		deps := cli.Deps{}
		if stdin != "" {
			deps.In = strings.NewReader(stdin)
		}
		return runCLI(t, deps, append(args, "--env-file", envFile)...)
	}
	assertExit := func(t *testing.T, err error, want int) {
		t.Helper()
		if got := cli.ExitCode(err); got != want {
			t.Fatalf("exit code = %d, want %d (err=%v)", got, want, err)
		}
	}
	assertEnvFileModeAndComments := func(t *testing.T) string {
		t.Helper()
		info, err := os.Stat(envFile)
		if err != nil {
			t.Fatalf("stat env file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("env file mode = %04o, want 0600", perm)
		}
		raw, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatalf("read env file: %v", err)
		}
		text := string(raw)
		if !strings.Contains(text, "# Quasarank test dotenv") || !strings.Contains(text, "QUASARANK_PORT=7820") {
			t.Fatalf("env file lost comments or unrelated keys:\n%s", text)
		}
		return text
	}
	storedToken := func(t *testing.T) (string, bool) {
		t.Helper()
		vals, exists, err := config.LoadDotEnvFile(envFile)
		if err != nil {
			t.Fatalf("LoadDotEnvFile: %v", err)
		}
		if !exists {
			return "", false
		}
		v, set := config.LookupDotEnv(vals, "QUASARANK_MCP_BEARER_TOKEN")
		return v, set && v != ""
	}
	resolvedToken := func(t *testing.T) string {
		t.Helper()
		cfg, err := config.Load(config.FlagOverrides{EnvFile: &envFile})
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		return cfg.MCP.BearerToken
	}

	// generate without --reveal refuses and stores nothing.
	stdout, _, err := run("", "mcp", "token", "generate")
	assertExit(t, err, 2)
	if !strings.Contains(err.Error(), "pass --reveal to print the new token once; it cannot be shown again") {
		t.Fatalf("generate without --reveal error = %q", err)
	}
	if stdout != "" {
		t.Fatalf("generate without --reveal wrote stdout %q", stdout)
	}
	if _, ok := storedToken(t); ok {
		t.Fatal("generate without --reveal stored a token")
	}
	stdout, _, err = run("", "mcp", "token", "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if stdout != "configured: false\nsource: default\n" {
		t.Fatalf("status before generate = %q", stdout)
	}

	// generate --reveal prints exactly one 64-hex line and stores it in .env with mode 0600.
	stdout, stderr, err := run("", "mcp", "token", "generate", "--reveal")
	if err != nil {
		t.Fatalf("generate --reveal: %v (stderr=%s)", err, stderr)
	}
	if !hex64.MatchString(stdout) {
		t.Fatalf("generate --reveal stdout = %q, want one 64-hex line", stdout)
	}
	generated := strings.TrimSuffix(stdout, "\n")
	if !strings.Contains(stderr, wantMCPTokenRestartNote) {
		t.Fatalf("generate --reveal stderr = %q, want restart note %q", stderr, wantMCPTokenRestartNote)
	}
	if strings.Contains(stderr, generated) {
		t.Fatal("generate --reveal echoed the token on stderr")
	}
	assertEnvFileModeAndComments(t)
	tok, ok := storedToken(t)
	if !ok || tok != generated {
		t.Fatalf("stored .env token ok=%v match=%v, want exact match", ok, tok == generated)
	}
	if got := resolvedToken(t); got != generated {
		t.Fatal("resolved bearer token does not match the generated token")
	}

	stdout, stderr, err = run("", "mcp", "token", "status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if stdout != "configured: true\nsource: dotenv\n" {
		t.Fatalf("status after generate = %q", stdout)
	}
	if strings.Contains(stdout+stderr, generated) {
		t.Fatal("status printed the token")
	}
	stdout, _, err = run("", "mcp", "token", "status", "--format", "json")
	if err != nil {
		t.Fatalf("status --format json: %v", err)
	}
	if stdout != `{"configured":true,"source":"dotenv"}`+"\n" {
		t.Fatalf("status --format json = %q", stdout)
	}

	// set --stdin: invalid values exit 2 and are never echoed.
	const canary = "SHORTTOKENCANARY"
	short := canary + strings.Repeat("a", 31-len(canary))
	invalid := map[string]string{
		"31 chars":        short + "\n",
		"space":           canary + strings.Repeat("b", 20) + " " + strings.Repeat("c", 20) + "\n",
		"whitespace only": "   \n",
		"empty":           "\n",
		"oversized":       canary + strings.Repeat("d", 9000),
	}
	for name, in := range invalid {
		stdout, stderr, err = run(in, "mcp", "token", "set", "--stdin")
		if cli.ExitCode(err) != 2 {
			t.Fatalf("set --stdin (%s) exit = %d, want 2 (err=%v)", name, cli.ExitCode(err), err)
		}
		if strings.Contains(stdout+stderr+err.Error(), canary) {
			t.Fatalf("set --stdin (%s) echoed the rejected value", name)
		}
		if stdout != "" {
			t.Fatalf("set --stdin (%s) wrote stdout %q", name, stdout)
		}
	}
	if got := resolvedToken(t); got != generated {
		t.Fatal("rejected set --stdin changed the stored token")
	}
	_, _, err = run("", "mcp", "token", "set")
	assertExit(t, err, 2)

	valid := strings.Repeat("Ab0._~+/=-", 4)
	stdout, stderr, err = run(valid+"\r\n", "mcp", "token", "set", "--stdin")
	if err != nil {
		t.Fatalf("set --stdin valid: %v (stderr=%s)", err, stderr)
	}
	if stdout != "configured: true\nsource: dotenv\n" {
		t.Fatalf("set --stdin stdout = %q", stdout)
	}
	if !strings.Contains(stderr, wantMCPTokenRestartNote) {
		t.Fatalf("set --stdin stderr = %q, want restart note", stderr)
	}
	if strings.Contains(stdout+stderr, valid) {
		t.Fatal("set --stdin echoed the token")
	}
	assertEnvFileModeAndComments(t)
	if got := resolvedToken(t); got != valid {
		t.Fatal("set --stdin did not store the trimmed token")
	}

	// clear removes QUASARANK_MCP_BEARER_TOKEN (and preserves comments and mode 0600).
	stdout, stderr, err = run("", "mcp", "token", "clear")
	if err != nil {
		t.Fatalf("clear: %v (stderr=%s)", err, stderr)
	}
	if stdout != "configured: false\nsource: default\n" {
		t.Fatalf("clear stdout = %q", stdout)
	}
	if !strings.Contains(stderr, wantMCPTokenRestartNote) {
		t.Fatalf("clear stderr = %q, want restart note", stderr)
	}
	assertEnvFileModeAndComments(t)
	if _, ok := storedToken(t); ok {
		t.Fatal("clear left the token in .env")
	}

	// QUASARANK_MCP_BEARER_TOKEN locks every mutating subcommand.
	envToken := strings.Repeat("e1", 32)
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", envToken)
	const lockMsg = "QUASARANK_MCP_BEARER_TOKEN is set in the environment and overrides stored tokens; unset it first"
	for _, args := range [][]string{
		{"mcp", "token", "generate", "--reveal"},
		{"mcp", "token", "set", "--stdin"},
		{"mcp", "token", "clear"},
	} {
		stdout, stderr, err = run(valid+"\n", args...)
		if cli.ExitCode(err) != 2 {
			t.Fatalf("%v under env lock exit = %d, want 2 (err=%v)", args, cli.ExitCode(err), err)
		}
		if !strings.Contains(err.Error(), lockMsg) {
			t.Fatalf("%v under env lock error = %q", args, err)
		}
		if stdout != "" || strings.Contains(stderr+err.Error(), envToken) {
			t.Fatalf("%v under env lock leaked output: stdout=%q", args, stdout)
		}
	}
	if _, ok := storedToken(t); ok {
		t.Fatal("env-locked subcommand stored a token in .env")
	}
	stdout, stderr, err = run("", "mcp", "token", "status")
	if err != nil {
		t.Fatalf("status under env: %v", err)
	}
	if stdout != "configured: true\nsource: env\n" {
		t.Fatalf("status under env = %q", stdout)
	}
	if strings.Contains(stdout+stderr, envToken) {
		t.Fatal("status under env printed the token")
	}

	// Retired LAB_MCP_BEARER_TOKEN does NOT lock mcp token set/generate/clear or set status to env.
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", "")
	t.Setenv("LAB_MCP_BEARER_TOKEN", envToken)
	stdout, stderr, err = run("", "mcp", "token", "status")
	if err != nil {
		t.Fatalf("status under retired LAB_MCP_BEARER_TOKEN: %v (stderr=%s)", err, stderr)
	}
	if stdout != "configured: false\nsource: default\n" {
		t.Fatalf("status under retired LAB_MCP_BEARER_TOKEN = %q, want configured: false / source: default", stdout)
	}
	stdout, stderr, err = run(valid+"\n", "mcp", "token", "set", "--stdin")
	if err != nil {
		t.Fatalf("set --stdin under retired LAB_MCP_BEARER_TOKEN failed: %v (stderr=%s)", err, stderr)
	}
	if stdout != "configured: true\nsource: dotenv\n" {
		t.Fatalf("set --stdin under retired LAB_MCP_BEARER_TOKEN stdout = %q", stdout)
	}
	stdout, stderr, err = run("", "mcp", "token", "generate", "--reveal")
	if err != nil {
		t.Fatalf("generate --reveal under retired LAB_MCP_BEARER_TOKEN failed: %v (stderr=%s)", err, stderr)
	}
	if !hex64.MatchString(stdout) {
		t.Fatalf("generate --reveal under retired LAB_MCP_BEARER_TOKEN stdout = %q", stdout)
	}
	stdout, stderr, err = run("", "mcp", "token", "clear")
	if err != nil {
		t.Fatalf("clear under retired LAB_MCP_BEARER_TOKEN failed: %v (stderr=%s)", err, stderr)
	}
	if stdout != "configured: false\nsource: default\n" {
		t.Fatalf("clear under retired LAB_MCP_BEARER_TOKEN stdout = %q", stdout)
	}

	// Creating a brand-new .env file from scratch with mcp token generate --reveal works without DB.
	t.Setenv("LAB_MCP_BEARER_TOKEN", "")
	freshEnv := filepath.Join(t.TempDir(), "fresh", ".env")
	stdout, stderr, err = runCLI(t, cli.Deps{}, "mcp", "token", "generate", "--reveal", "--env-file", freshEnv)
	if err != nil {
		t.Fatalf("generate --reveal on fresh --env-file: %v (stderr=%s)", err, stderr)
	}
	if !hex64.MatchString(stdout) {
		t.Fatalf("fresh generate stdout = %q", stdout)
	}
	if info, statErr := os.Stat(freshEnv); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("fresh .env stat err=%v perm=%04o, want 0600", statErr, info.Mode().Perm())
	}
}

func TestMCPCLI_TokenEnvLock_QuasarankAliasNamesTheAlias(t *testing.T) {
	isolateEnv(t)
	envFile := filepath.Join(t.TempDir(), "quasarank.env")
	if err := os.WriteFile(envFile, []byte("# comment\n"), 0o600); err != nil {
		t.Fatalf("write envFile: %v", err)
	}

	envToken := strings.Repeat("f2", 32)
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", envToken)
	const lockMsg = "QUASARANK_MCP_BEARER_TOKEN is set in the environment and overrides stored tokens; unset it first"
	valid := strings.Repeat("Ab0._~+/=-", 4)
	for _, args := range [][]string{
		{"mcp", "token", "generate", "--reveal"},
		{"mcp", "token", "set", "--stdin"},
		{"mcp", "token", "clear"},
	} {
		stdout, stderr, err := runCLI(t, cli.Deps{In: strings.NewReader(valid + "\n")}, append(args, "--env-file", envFile)...)
		if cli.ExitCode(err) != 2 {
			t.Fatalf("%v under QUASARANK_ env lock exit = %d, want 2 (err=%v)", args, cli.ExitCode(err), err)
		}
		if !strings.Contains(err.Error(), lockMsg) {
			t.Fatalf("%v under QUASARANK_ env lock error = %q, want it to contain %q", args, err, lockMsg)
		}
		if strings.Contains(err.Error(), "LAB_MCP_BEARER_TOKEN") {
			t.Fatalf("%v under QUASARANK_ env lock error names LAB_MCP_BEARER_TOKEN, which is not set: %q", args, err)
		}
		if stdout != "" || strings.Contains(stderr+err.Error(), envToken) {
			t.Fatalf("%v under QUASARANK_ env lock leaked output: stdout=%q", args, stdout)
		}
	}

	vals, exists, err := config.LoadDotEnvFile(envFile)
	if err != nil || !exists {
		t.Fatalf("LoadDotEnvFile: exists=%v err=%v", exists, err)
	}
	if v, set := config.LookupDotEnv(vals, "QUASARANK_MCP_BEARER_TOKEN"); set && v != "" {
		t.Fatal("env-locked subcommands wrote an MCP token into .env")
	}
}

func TestMCPCLI_TokenBrokenDotEnvInvalidEnvLockAndTestIsolation(t *testing.T) {
	t.Run("broken .env does not wedge clear, set, generate, or status on unrelated invalid port", func(t *testing.T) {
		isolateEnv(t)
		envFile := filepath.Join(t.TempDir(), "broken.env")
		seedBroken := func(t *testing.T) {
			t.Helper()
			content := "# keep comment\nQUASARANK_PORT=99999\nQUASARANK_MCP_BEARER_TOKEN=too-short\n"
			if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
				t.Fatalf("seed broken .env: %v", err)
			}
		}

		// 1. status on bad .env token fails with exit 2 without echoing the bad value,
		// while clear recovers from both bad token and invalid port in .env.
		seedBroken(t)
		stdout, stderr, err := runCLI(t, cli.Deps{}, "mcp", "token", "status", "--env-file", envFile)
		if !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
			t.Fatalf("mcp token status on bad .env token: err=%v exit=%d, want ErrValidation exit 2", err, cli.ExitCode(err))
		}
		if strings.Contains(stdout+stderr+err.Error(), "too-short") {
			t.Fatalf("mcp token status echoed bad token value")
		}

		stdout, stderr, err = runCLI(t, cli.Deps{}, "mcp", "token", "clear", "--env-file", envFile)
		if err != nil {
			t.Fatalf("mcp token clear on broken .env failed: %v (stderr=%s)", err, stderr)
		}
		if stdout != "configured: false\nsource: default\n" {
			t.Fatalf("clear stdout = %q, want configured: false / source: default", stdout)
		}
		// status now succeeds even though QUASARANK_PORT=99999 remains in .env.
		stdout, stderr, err = runCLI(t, cli.Deps{}, "mcp", "token", "status", "--env-file", envFile)
		if err != nil {
			t.Fatalf("mcp token status with unrelated invalid port failed: %v (stderr=%s)", err, stderr)
		}
		if stdout != "configured: false\nsource: default\n" {
			t.Fatalf("status stdout = %q, want configured: false / source: default", stdout)
		}

		// 2. set --stdin recovers from bad token and invalid port in .env.
		seedBroken(t)
		validToken := strings.Repeat("Ab0._~+/=-", 4)
		stdout, stderr, err = runCLI(t, cli.Deps{In: strings.NewReader(validToken + "\n")}, "mcp", "token", "set", "--stdin", "--env-file", envFile)
		if err != nil {
			t.Fatalf("mcp token set --stdin on broken .env failed: %v (stderr=%s)", err, stderr)
		}
		if stdout != "configured: true\nsource: dotenv\n" {
			t.Fatalf("set stdout = %q, want configured: true / source: dotenv", stdout)
		}
		vals, exists, err := config.LoadDotEnvFile(envFile)
		if err != nil || !exists || vals["QUASARANK_MCP_BEARER_TOKEN"] != validToken {
			t.Fatalf("after set, dotenv = (%v, %v, %v), want stored validToken", exists, err, vals["QUASARANK_MCP_BEARER_TOKEN"] == validToken)
		}

		// 3. generate --reveal recovers from bad token and invalid port in .env.
		seedBroken(t)
		stdout, stderr, err = runCLI(t, cli.Deps{}, "mcp", "token", "generate", "--reveal", "--env-file", envFile)
		if err != nil {
			t.Fatalf("mcp token generate --reveal on broken .env failed: %v (stderr=%s)", err, stderr)
		}
		if !hex64.MatchString(stdout) {
			t.Fatalf("generate stdout = %q, want 64-hex token line", stdout)
		}
		generated := strings.TrimSuffix(stdout, "\n")
		vals, exists, err = config.LoadDotEnvFile(envFile)
		if err != nil || !exists || vals["QUASARANK_MCP_BEARER_TOKEN"] != generated {
			t.Fatalf("after generate, dotenv did not store generated token (exists=%v err=%v)", exists, err)
		}
	})

	t.Run("invalid Process ENV token triggers env-lock exit 2 on generate, set, clear", func(t *testing.T) {
		isolateEnv(t)
		envFile := filepath.Join(t.TempDir(), "envlock.env")
		if err := os.WriteFile(envFile, []byte("QUASARANK_PORT=7810\n"), 0o600); err != nil {
			t.Fatalf("write envFile: %v", err)
		}

		t.Setenv("QUASARANK_MCP_BEARER_TOKEN", "short")
		const lockMsg = "QUASARANK_MCP_BEARER_TOKEN is set in the environment and overrides stored tokens; unset it first"
		validToken := strings.Repeat("Ab0._~+/=-", 4)
		for _, args := range [][]string{
			{"mcp", "token", "generate", "--reveal"},
			{"mcp", "token", "set", "--stdin"},
			{"mcp", "token", "clear"},
		} {
			stdout, _, err := runCLI(t, cli.Deps{In: strings.NewReader(validToken + "\n")}, append(args, "--env-file", envFile)...)
			if !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
				t.Fatalf("%v under invalid Process ENV token: err=%v exit=%d, want ErrValidation exit 2", args, err, cli.ExitCode(err))
			}
			if !strings.Contains(err.Error(), lockMsg) {
				t.Fatalf("%v under invalid Process ENV token error = %q, want lock message %q", args, err, lockMsg)
			}
			if stdout != "" {
				t.Fatalf("%v under invalid Process ENV token wrote stdout %q", args, stdout)
			}
		}
	})

	t.Run("status ignores implicit host XDG .env under testing.Testing()", func(t *testing.T) {
		isolateEnv(t)
		xdgCfg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdgCfg)
		hostEnvDir := filepath.Join(xdgCfg, "quasarank")
		if err := os.MkdirAll(hostEnvDir, 0o700); err != nil {
			t.Fatalf("mkdir host config dir: %v", err)
		}
		hostEnvFile := filepath.Join(hostEnvDir, ".env")
		hostToken := strings.Repeat("c3", 32)
		if err := os.WriteFile(hostEnvFile, []byte("QUASARANK_MCP_BEARER_TOKEN="+hostToken+"\n"), 0o600); err != nil {
			t.Fatalf("write host .env: %v", err)
		}

		// Without --env-file or QUASARANK_ENV_FILE, testing.Testing() skips host .env.
		stdout, stderr, err := runCLI(t, cli.Deps{}, "mcp", "token", "status")
		if err != nil {
			t.Fatalf("mcp token status (implicit during test) failed: %v (stderr=%s)", err, stderr)
		}
		if stdout != "configured: false\nsource: default\n" {
			t.Fatalf("implicit host .env leaked into mcp token status during go test: stdout=%q, want configured: false / source: default", stdout)
		}

		// Explicit --env-file reads the host file and reports dotenv.
		stdout, stderr, err = runCLI(t, cli.Deps{}, "mcp", "token", "status", "--env-file", hostEnvFile)
		if err != nil {
			t.Fatalf("mcp token status (explicit --env-file) failed: %v (stderr=%s)", err, stderr)
		}
		if stdout != "configured: true\nsource: dotenv\n" {
			t.Fatalf("explicit mcp token status stdout = %q, want configured: true / source: dotenv", stdout)
		}
	})
}

func remarshalInto(t *testing.T, v any, dst any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
}
