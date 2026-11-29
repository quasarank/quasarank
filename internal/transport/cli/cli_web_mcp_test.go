package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	webMCPTokenDotEnv = "WEB-MCP-DOTENV-TOKEN-CANARY-0123456789abcdef"
	webMCPTokenEnv    = "WEB-MCP-ENV-TOKEN-CANARY-9876543210zyxwvutsr"
	webMCPInitBody    = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"web-wiring","version":"1"}}}`
)

// webDo issues one request against a running quasarank web; /api paths carry the session cookie.
type webDo func(method, path, body string, hdr map[string]string) (int, http.Header, error)

// runWebMCPProbe starts `quasarank web --port 0` on dsn with optional extraArgs, runs probe once the
// server is listening (from the OpenBrowser hook), then shuts the server down. It returns
// everything the command wrote plus every response body, so callers can assert no secret leaked.
func runWebMCPProbe(t *testing.T, dsn string, extraArgs []string, probe func(do webDo) error) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut, bodies mcptest.LockedBuffer
	var probeErr error
	cmd := cli.NewRootCmd(cli.Deps{
		Version:            "dev",
		Out:                &out,
		ErrOut:             &errOut,
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		LighthouseLookPath: noLighthouseLookPath,
		OpenBrowser: func(launchURL string) error {
			defer cancel()
			client := &http.Client{
				Timeout:       10 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			resp, err := client.Get(launchURL)
			if err != nil {
				probeErr = err
				return nil
			}
			_ = resp.Body.Close()
			var sess *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == httpserver.SessionCookieName {
					sess = c
				}
			}
			parsed, err := url.Parse(launchURL)
			if err != nil || sess == nil {
				probeErr = fmt.Errorf("no session cookie (err=%v)", err)
				return nil
			}
			base := parsed.Scheme + "://" + parsed.Host
			probeErr = probe(func(method, path, body string, hdr map[string]string) (int, http.Header, error) {
				req, err := http.NewRequest(method, base+path, strings.NewReader(body))
				if err != nil {
					return 0, nil, err
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				if strings.HasPrefix(path, "/api/") {
					req.AddCookie(sess)
				}
				for k, v := range hdr {
					req.Header.Set(k, v)
				}
				resp, err := client.Do(req)
				if err != nil {
					return 0, nil, err
				}
				defer resp.Body.Close()
				data, _ := io.ReadAll(resp.Body)
				_, _ = bodies.Write(data)
				return resp.StatusCode, resp.Header, nil
			})
			return nil
		},
	})
	args := append([]string{"web", "--port", "0", "--database-url", dsn}, extraArgs...)
	cmd.SetArgs(args)
	if err := cmd.ExecuteContext(ctx); err != nil {
		return "", fmt.Errorf("quasarank web: %w (stderr=%s)", err, errOut.String())
	}
	return out.String() + errOut.String() + bodies.String(), probeErr
}

// webInitClose POSTs an initialize to /mcp and, when it succeeds, DELETEs the session it opened
// with the same headers. It returns the initialize status and headers.
func webInitClose(do webDo, hdr map[string]string) (int, http.Header, error) {
	status, h, err := do(http.MethodPost, httpserver.MCPPath, webMCPInitBody, hdr)
	if err != nil || status != http.StatusOK {
		return status, h, err
	}
	delHdr := map[string]string{"Mcp-Session-Id": h.Get("Mcp-Session-Id")}
	for k, v := range hdr {
		delHdr[k] = v
	}
	if delStatus, _, err := do(http.MethodDelete, httpserver.MCPPath, "", delHdr); err != nil || delStatus != http.StatusNoContent {
		return delStatus, h, fmt.Errorf("DELETE session = %d (err=%v)", delStatus, err)
	}
	return status, h, nil
}

// TestMCPCLI_WebMountsMCPWithBearerTokenFromDotEnvAndEnv proves quasarank web mounts /mcp over
// its DB services and enforces QUASARANK_MCP_BEARER_TOKEN from .env and Process ENV (with Process
// ENV overriding .env), while retired /api/v1/settings returns 404.
func TestMCPCLI_WebMountsMCPWithBearerTokenFromDotEnvAndEnv(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)

	// 1. No token configured: /mcp is loopback-open and retired /api/v1/settings returns 404.
	var openInit, retiredSettings int
	openOutput, err := runWebMCPProbe(t, dsn, nil, func(do webDo) error {
		var err error
		if openInit, _, err = webInitClose(do, nil); err != nil {
			return err
		}
		retiredSettings, _, err = do(http.MethodPatch, "/api/v1/settings", `{"values":{"mcp.bearer_token":"`+webMCPTokenDotEnv+`"}}`, nil)
		return err
	})
	if err != nil {
		t.Fatalf("web /mcp open probe: %v", err)
	}
	if openInit != http.StatusOK || retiredSettings != http.StatusNotFound {
		t.Fatalf("web /mcp open=%d retired-settings=%d, want 200/404", openInit, retiredSettings)
	}

	// 2. Token configured in .env via --env-file.
	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("QUASARANK_MCP_BEARER_TOKEN="+webMCPTokenDotEnv+"\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	var dotEnvNoAuth, dotEnvBearer int
	var wwwAuth string
	dotEnvOutput, err := runWebMCPProbe(t, dsn, []string{"--env-file", envFile}, func(do webDo) error {
		var h http.Header
		var err error
		if dotEnvNoAuth, h, err = webInitClose(do, nil); err != nil {
			return err
		}
		wwwAuth = h.Get("WWW-Authenticate")
		dotEnvBearer, _, err = webInitClose(do, map[string]string{"Authorization": "Bearer " + webMCPTokenDotEnv})
		return err
	})
	if err != nil {
		t.Fatalf("web /mcp dotenv probe: %v", err)
	}
	if dotEnvNoAuth != http.StatusUnauthorized || dotEnvBearer != http.StatusOK {
		t.Fatalf("web /mcp dotenv statuses no-auth=%d bearer=%d, want 401/200", dotEnvNoAuth, dotEnvBearer)
	}
	if wwwAuth != httpserver.MCPWWWAuthenticate {
		t.Fatalf("web /mcp WWW-Authenticate = %q", wwwAuth)
	}

	// 3. Process ENV token overrides .env token.
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", webMCPTokenEnv)
	var envNoAuth, envStaleDotEnv, envBearer int
	envOutput, err := runWebMCPProbe(t, dsn, []string{"--env-file", envFile}, func(do webDo) error {
		var err error
		if envNoAuth, _, err = webInitClose(do, nil); err != nil {
			return err
		}
		if envStaleDotEnv, _, err = webInitClose(do, map[string]string{"Authorization": "Bearer " + webMCPTokenDotEnv}); err != nil {
			return err
		}
		envBearer, _, err = webInitClose(do, map[string]string{"Authorization": "Bearer " + webMCPTokenEnv})
		return err
	})
	if err != nil {
		t.Fatalf("web /mcp env-token probe: %v", err)
	}
	if envNoAuth != http.StatusUnauthorized || envStaleDotEnv != http.StatusUnauthorized || envBearer != http.StatusOK {
		t.Fatalf("web /mcp env token statuses no-auth=%d stale-dotenv=%d bearer=%d, want 401/401/200",
			envNoAuth, envStaleDotEnv, envBearer)
	}

	for _, text := range []string{openOutput, dotEnvOutput, envOutput} {
		if strings.Contains(text, webMCPTokenDotEnv) || strings.Contains(text, webMCPTokenEnv) {
			t.Fatal("quasarank web output or /mcp response bodies leaked an MCP bearer token")
		}
		if strings.Contains(text, "session_id") {
			t.Fatalf("quasarank web stderr carries SDK session logs: %s", text)
		}
	}
}

type runningWebServer struct {
	baseURL   string
	launchURL string
	stop      func()
}

func startBackgroundWebNoOpen(t *testing.T, extraArgs ...string) *runningWebServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var outBuf, errBuf mcptest.LockedBuffer
	doneCh := make(chan error, 1)

	go func() {
		cmd := cli.NewRootCmd(cli.Deps{
			Version:            "dev",
			Out:                &outBuf,
			ErrOut:             &errBuf,
			AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
			LighthouseLookPath: noLighthouseLookPath,
		})
		args := append([]string{"web", "--port", "0", "--no-open"}, extraArgs...)
		cmd.SetArgs(args)
		doneCh <- cmd.ExecuteContext(ctx)
	}()

	const prefix = "Authenticated URL (per-process bootstrap token): "
	deadline := time.Now().Add(15 * time.Second)
	var launchURL string
	for time.Now().Before(deadline) {
		select {
		case err := <-doneCh:
			cancel()
			t.Fatalf("quasarank web exited early: err=%v (stdout=%q stderr=%q)", err, outBuf.String(), errBuf.String())
		default:
		}
		for _, line := range strings.Split(outBuf.String(), "\n") {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				if trimmed := strings.TrimSpace(rest); trimmed != "" {
					launchURL = trimmed
					break
				}
			}
		}
		if launchURL != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if launchURL == "" {
		cancel()
		t.Fatalf("timed out waiting for quasarank web launch URL (stdout=%q stderr=%q)", outBuf.String(), errBuf.String())
	}

	parsed, err := url.Parse(launchURL)
	if err != nil {
		cancel()
		t.Fatalf("parse launch URL %q: %v", launchURL, err)
	}
	baseURL := parsed.Scheme + "://" + parsed.Host

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case err := <-doneCh:
				if err != nil {
					t.Errorf("quasarank web shutdown returned error: %v (stderr=%s)", err, errBuf.String())
				}
			case <-time.After(10 * time.Second):
				t.Errorf("quasarank web did not shut down within 10s (stderr=%s)", errBuf.String())
			}
		})
	}
	t.Cleanup(stop)

	return &runningWebServer{
		baseURL:   baseURL,
		launchURL: launchURL,
		stop:      stop,
	}
}

func exchangeBootstrapCookie(t *testing.T, client *http.Client, launchURL string) *http.Cookie {
	t.Helper()
	resp, err := client.Get(launchURL)
	if err != nil {
		t.Fatalf("bootstrap GET %s: %v", launchURL, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("bootstrap status = %d, want 302", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == httpserver.SessionCookieName {
			return c
		}
	}
	t.Fatalf("bootstrap response missing %s cookie", httpserver.SessionCookieName)
	return nil
}

func TestCLI_ZeroConfigDefaultSQLiteWorksWithoutDatabaseURL(t *testing.T) {
	isolateEnv(t)
	base := t.TempDir()
	xdgData := filepath.Join(base, "xdg-data")
	xdgCfg := filepath.Join(base, "xdg-config")
	xdgCache := filepath.Join(base, "xdg-cache")
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_CACHE_HOME", xdgCache)
	t.Setenv("QUASARANK_DATA_DIR", "")
	t.Chdir(base)

	wantSQLitePath := filepath.Join(xdgData, "quasarank", config.DefaultSQLiteFilename)

	// 1. config check --format json reports sqlite under XDG_DATA_HOME.
	out, stderr, err := runCLI(t, cli.Deps{}, "config", "check", "--format", "json")
	if err != nil {
		t.Fatalf("config check --format json failed: %v (stderr=%s)", err, stderr)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("parse config check json: %v (raw=%q)", err, out)
	}
	if summary["db_provider"] != config.DBProviderSQLite {
		t.Fatalf("db_provider = %v, want sqlite", summary["db_provider"])
	}
	if summary["sqlite_path"] != wantSQLitePath {
		t.Fatalf("sqlite_path = %v, want %s", summary["sqlite_path"], wantSQLitePath)
	}

	textOut, textErr, err := runCLI(t, cli.Deps{}, "config", "check", "--format", "text")
	if err != nil {
		t.Fatalf("config check --format text failed: %v (stderr=%s)", err, textErr)
	}
	if !strings.Contains(textOut, "db_provider: sqlite\n") || !strings.Contains(textOut, "sqlite_path: "+wantSQLitePath+"\n") {
		t.Fatalf("config check text missing sqlite lines:\n%s", textOut)
	}

	// 2. project list --format json succeeds (exit 0) and creates <DataDir>/quasarank.db (mode 0600).
	out, stderr, err = runCLI(t, cli.Deps{}, "project", "list", "--format", "json")
	if err != nil {
		t.Fatalf("zero-config project list failed: %v (stderr=%s)", err, stderr)
	}
	info, statErr := os.Stat(wantSQLitePath)
	if statErr != nil {
		t.Fatalf("expected default SQLite DB at %s: %v", wantSQLitePath, statErr)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("default SQLite DB mode = %04o, want 0600", info.Mode().Perm())
	}
	var projList struct {
		Projects []projects.Project `json:"projects"`
	}
	if err := json.Unmarshal([]byte(out), &projList); err != nil {
		t.Fatalf("parse project list json: %v (raw=%q)", err, out)
	}

	// 3. quasarank web --port 0 --no-open starts cleanly on default SQLite,
	// serves exact 5-key /api/v1/health with db:ok, and auto-creates Default on GET /api/v1/projects.
	webSrv := startBackgroundWebNoOpen(t)
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	healthResp, err := client.Get(webSrv.baseURL + "/api/v1/health")
	if err != nil {
		t.Fatalf("GET /api/v1/health: %v", err)
	}
	healthBody, _ := io.ReadAll(healthResp.Body)
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health status = %d, want 200 (body=%q)", healthResp.StatusCode, string(healthBody))
	}
	var healthMap map[string]any
	if err := json.Unmarshal(healthBody, &healthMap); err != nil {
		t.Fatalf("parse health json: %v (raw=%q)", err, string(healthBody))
	}
	healthKeys := make([]string, 0, len(healthMap))
	for k := range healthMap {
		healthKeys = append(healthKeys, k)
	}
	sort.Strings(healthKeys)
	if wantKeys := []string{"db", "service", "slots", "status", "version"}; !slices.Equal(healthKeys, wantKeys) {
		t.Fatalf("health JSON keys = %v, want exact %v (body=%s)", healthKeys, wantKeys, string(healthBody))
	}
	if healthMap["status"] != "ok" || healthMap["service"] != "quasarank" || healthMap["db"] != "ok" {
		t.Fatalf("unexpected health payload: %+v", healthMap)
	}

	sess := exchangeBootstrapCookie(t, client, webSrv.launchURL)
	projReq, _ := http.NewRequest(http.MethodGet, webSrv.baseURL+"/api/v1/projects", nil)
	projReq.AddCookie(sess)
	projResp, err := client.Do(projReq)
	if err != nil {
		t.Fatalf("GET /api/v1/projects: %v", err)
	}
	projBody, _ := io.ReadAll(projResp.Body)
	_ = projResp.Body.Close()
	if projResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/projects status = %d, want 200 (body=%q)", projResp.StatusCode, string(projBody))
	}
	if err := json.Unmarshal(projBody, &projList); err != nil {
		t.Fatalf("parse GET /api/v1/projects: %v (raw=%q)", err, string(projBody))
	}
	if len(projList.Projects) != 1 || projList.Projects[0].Name != "Default" {
		t.Fatalf("GET /api/v1/projects = %+v, want single Default project", projList.Projects)
	}
	defaultID := projList.Projects[0].ID.String()

	// Shut down web cleanly, then verify project list CLI sees the persisted Default project.
	webSrv.stop()

	out, stderr, err = runCLI(t, cli.Deps{}, "project", "list", "--format", "json")
	if err != nil {
		t.Fatalf("project list after web failed: %v (stderr=%s)", err, stderr)
	}
	projList.Projects = nil
	if err := json.Unmarshal([]byte(out), &projList); err != nil {
		t.Fatalf("parse project list after web: %v", err)
	}
	if len(projList.Projects) != 1 || projList.Projects[0].ID.String() != defaultID || projList.Projects[0].Name != "Default" {
		t.Fatalf("project list after web = %+v, want persisted Default (%s)", projList.Projects, defaultID)
	}

	// 4. quasarank mcp --stdio initializes and serves list_projects on default SQLite with zero stdout noise.
	var mcpStderr mcptest.LockedBuffer
	stdioSrv := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
		cmd := cli.NewRootCmd(cli.Deps{
			Version:            "dev",
			In:                 stdin,
			Out:                stdout,
			ErrOut:             &mcpStderr,
			AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
			LighthouseLookPath: noLighthouseLookPath,
		})
		cmd.SetArgs([]string{"mcp", "--stdio"})
		return cmd.ExecuteContext(context.Background())
	})

	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer mcpCancel()
	session, err := stdioSrv.Connect(mcpCtx, mcp.NewClient(&mcp.Implementation{Name: "zero-cfg-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("zero-config mcp --stdio initialize failed: %v (stderr=%s)", err, mcpStderr.String())
	}

	listed, err := session.CallTool(mcpCtx, &mcp.CallToolParams{Name: "list_projects", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("zero-config list_projects failed: %v", err)
	}
	if listed.IsError {
		t.Fatalf("zero-config list_projects returned IsError: %+v", listed.StructuredContent)
	}
	var mcpList struct {
		Projects []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"projects"`
	}
	remarshalInto(t, listed.StructuredContent, &mcpList)
	if len(mcpList.Projects) != 1 || mcpList.Projects[0].ID != defaultID || mcpList.Projects[0].Name != "Default" {
		t.Fatalf("mcp list_projects = %+v, want Default (%s)", mcpList.Projects, defaultID)
	}

	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); errors.Is(runErr, mcptest.ErrStillRunning) {
		t.Fatal("zero-config mcp --stdio did not return after stdin EOF")
	} else if runErr != nil {
		t.Fatalf("zero-config mcp --stdio returned error: %v (stderr=%s)", runErr, mcpStderr.String())
	}
	_ = session.Close()

	rawStdout := stdioSrv.Stdout.String()
	if strings.TrimSpace(rawStdout) == "" {
		t.Fatal("zero-config mcp --stdio stdout is empty")
	}
	for i, line := range strings.Split(strings.TrimSuffix(rawStdout, "\n"), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
			t.Fatalf("mcp stdout line %d is not a JSON-RPC 2.0 frame: %q (err=%v)", i, line, err)
		}
	}
	if errText := mcpStderr.String(); strings.Contains(errText, `"jsonrpc"`) || strings.Contains(errText, "session_id") {
		t.Fatalf("mcp stderr contains JSON-RPC or SDK session logs: %s", errText)
	}
}

func TestCLI_SQLiteConcurrentWebAndCLI(t *testing.T) {
	isolateEnv(t)
	t.Setenv("QUASARANK_DATA_DIR", "")
	dataDir := filepath.Join(t.TempDir(), "concurrent-data")

	webSrv := startBackgroundWebNoOpen(t, "--data-dir", dataDir)
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	sess := exchangeBootstrapCookie(t, client, webSrv.launchURL)

	const numWriters = 3
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		createdIDs = make([]string, 0, numWriters)
		errs       []error
	)
	recordErr := func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}

	for i := range numWriters {
		idx := i + 1
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("Concurrent-%d", idx)
			dom := fmt.Sprintf("concurrent-%d.example.com", idx)
			out, stderr, err := runCLI(t, cli.Deps{},
				"project", "create",
				"--name", name,
				"--domain", dom,
				"--data-dir", dataDir,
				"--format", "json",
			)
			if err != nil {
				recordErr(fmt.Errorf("project create %d: %w (stderr=%s)", idx, err, stderr))
				return
			}
			var resp struct {
				Project projects.Project `json:"project"`
			}
			if err := json.Unmarshal([]byte(out), &resp); err != nil {
				recordErr(fmt.Errorf("parse project create %d: %w (raw=%q)", idx, err, out))
				return
			}
			mu.Lock()
			createdIDs = append(createdIDs, resp.Project.ID.String())
			mu.Unlock()
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			out, stderr, err := runCLI(t, cli.Deps{},
				"jobs", "list",
				"--data-dir", dataDir,
				"--format", "json",
			)
			if err != nil {
				recordErr(fmt.Errorf("jobs list %d: %w (stderr=%s)", idx, err, stderr))
				return
			}
			var jobsResp map[string]any
			if err := json.Unmarshal([]byte(out), &jobsResp); err != nil {
				recordErr(fmt.Errorf("parse jobs list %d: %w (raw=%q)", idx, err, out))
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, webSrv.baseURL+"/api/v1/jobs", nil)
			req.AddCookie(sess)
			resp, err := client.Do(req)
			if err != nil {
				recordErr(fmt.Errorf("HTTP GET /api/v1/jobs %d: %w", idx, err))
				return
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				recordErr(fmt.Errorf("HTTP GET /api/v1/jobs %d status=%d body=%q", idx, resp.StatusCode, string(body)))
			}
		}()
	}

	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent web + CLI SQLite operations failed: %v", errs)
	}
	if len(createdIDs) != numWriters {
		t.Fatalf("created %d projects, want %d", len(createdIDs), numWriters)
	}

	// Verify every CLI-created project is visible over HTTP from the running web instance.
	req, _ := http.NewRequest(http.MethodGet, webSrv.baseURL+"/api/v1/projects", nil)
	req.AddCookie(sess)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/projects: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/projects status = %d, want 200 (body=%q)", resp.StatusCode, string(body))
	}
	var listResp struct {
		Projects []projects.Project `json:"projects"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("parse HTTP projects list: %v (raw=%q)", err, string(body))
	}
	seen := make(map[string]bool, len(listResp.Projects))
	for _, p := range listResp.Projects {
		seen[p.ID.String()] = true
	}
	for _, id := range createdIDs {
		if !seen[id] {
			t.Fatalf("CLI-created project %s not visible over HTTP (got %+v)", id, listResp.Projects)
		}
	}

	webSrv.stop()
}
