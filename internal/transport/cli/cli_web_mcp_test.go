package cli_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	t.Setenv("LAB_MCP_BEARER_TOKEN", webMCPTokenEnv)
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
