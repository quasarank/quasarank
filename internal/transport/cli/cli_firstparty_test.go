package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	fpcClientID     = "fpcli-client-id"
	fpcClientSecret = "fpcli-oauth-secret-4417"
	fpcAccess       = "fpcli-access-token-9931"
	fpcRefresh      = "fpcli-refresh-token-6620"
	fpcAuthCode     = "fpcli-auth-code-2208"
	fpcAccount      = "fpcli-account"
	fpcEmail        = "owner@example.com"
	fpcSite         = "sc-domain:example.com"
	fpcAuthURL      = "https://accounts.example.com/o/oauth2/v2/auth"
)

var fpcHexKey = regexp.MustCompile(`\b[0-9a-f]{32}\b`)

// fpcGoogleFake stands in for the Google OAuth, Search Console and URL
// Inspection endpoints on one loopback server.
type fpcGoogleFake struct {
	srv     *httptest.Server
	revokes atomic.Int32
}

func newFPCGoogleFake(t *testing.T) *fpcGoogleFake {
	t.Helper()
	f := &fpcGoogleFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fpcGoogleFake) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/token":
		_ = r.ParseForm()
		if r.PostForm.Get("code") != fpcAuthCode && r.PostForm.Get("grant_type") == "authorization_code" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"refresh_token":%q,"token_type":"Bearer"}`, fpcAccess, fpcRefresh)
	case r.URL.Path == "/v1/userinfo":
		_, _ = fmt.Fprintf(w, `{"sub":%q,"email":%q}`, fpcAccount, fpcEmail)
	case r.URL.Path == "/revoke":
		f.revokes.Add(1)
		_, _ = io.WriteString(w, `{}`)
	case r.URL.Path == "/webmasters/v3/sites":
		_, _ = fmt.Fprintf(w, `{"siteEntry":[{"siteUrl":%q,"permissionLevel":"siteOwner"}]}`, fpcSite)
	case strings.HasSuffix(r.URL.Path, "/searchAnalytics/query"):
		fpcAnalyticsRows(w, r)
	case r.URL.Path == "/v1/urlInspection/index:inspect":
		var body struct {
			InspectionURL string `json:"inspectionUrl"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = fmt.Fprintf(w, `{"inspectionResult":{"inspectionResultLink":"https://search.example.com/inspect","indexStatusResult":{"verdict":"PASS","coverageState":"Submitted and indexed","googleCanonical":%q}}}`, body.InspectionURL)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found"}}`)
	}
}

// fpcAnalyticsRows answers a Search Analytics query with three rows at ranks 6,
// 9 and 14, keyed by the requested dimensions.
func fpcAnalyticsRows(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dimensions []string `json:"dimensions"`
		StartDate  string   `json:"startDate"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	type row struct {
		Keys        []string `json:"keys"`
		Clicks      int64    `json:"clicks"`
		Impressions int64    `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    float64  `json:"position"`
	}
	positions := []float64{5.5, 9.2, 14.0}
	rows := make([]row, 0, len(positions))
	for i, pos := range positions {
		keys := make([]string, 0, len(body.Dimensions))
		for _, dim := range body.Dimensions {
			switch dim {
			case "date":
				keys = append(keys, body.StartDate)
			case "page":
				keys = append(keys, fmt.Sprintf("https://example.com/p%d", i))
			default:
				keys = append(keys, fmt.Sprintf("example query %d", i))
			}
		}
		rows = append(rows, row{Keys: keys, Clicks: int64(10 - 3*i), Impressions: int64(1000 / (i + 1)), CTR: 0.01, Position: pos})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
}

// newFPCIndexNowFake serves key files echoing the key in the path and accepts
// every engine submission.
func newFPCIndexNowFake(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".txt") {
			_, _ = io.WriteString(w, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".txt"))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type fpcEnv struct {
	flags  []string
	deps   cli.Deps
	google *fpcGoogleFake
}

// newFPCEnv isolates the environment, sets the OAuth client from clientID and
// wires every first-party endpoint at loopback fakes. The returned flags carry
// --data-dir, --cache-dir, --env-file, --db-provider and --sqlite-path.
func newFPCEnv(t *testing.T, clientID string) *fpcEnv {
	t.Helper()
	dataDir := isolateEnv(t)
	t.Setenv("QUASARANK_GOOGLE_OAUTH_CLIENT_ID", clientID)
	t.Setenv("QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET", fpcClientSecret)
	envFile := filepath.Join(t.TempDir(), "quasarank.env")
	if err := os.WriteFile(envFile, []byte("# first-party CLI test\n"), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}
	googleFake := newFPCGoogleFake(t)
	indexFake := newFPCIndexNowFake(t)
	return &fpcEnv{
		flags: []string{
			"--data-dir", dataDir,
			"--cache-dir", t.TempDir(),
			"--env-file", envFile,
			"--db-provider", "sqlite",
			"--sqlite-path", testutil.NewTempSQLitePath(t),
		},
		deps: cli.Deps{
			ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
			AuditNetGuard:    netguard.NewTestClientAllowLoopback(),
			ScraperNetGuard:  netguard.NewTestClientAllowLoopback(),
			FirstPartyEndpoints: &cli.FirstPartyEndpoints{
				GoogleOAuth: &google.ClientOptions{
					AuthURL:     fpcAuthURL,
					TokenURL:    googleFake.srv.URL + "/token",
					RevokeURL:   googleFake.srv.URL + "/revoke",
					UserinfoURL: googleFake.srv.URL + "/v1/userinfo",
					Timeout:     5 * time.Second,
				},
				GSC: &gsc.Endpoints{
					WebmastersBaseURL: googleFake.srv.URL + "/webmasters/v3",
					InspectionBaseURL: googleFake.srv.URL + "/v1",
					Timeout:           5 * time.Second,
				},
				IndexNowEngines:       []indexnow.Engine{{Name: "bing", Endpoint: indexFake.URL + "/indexnow"}},
				IndexNowKeyFileOrigin: func(string) string { return indexFake.URL },
			},
		},
		google: googleFake,
	}
}

func (e *fpcEnv) run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	return runCLI(t, e.deps, append(append([]string{}, args...), e.flags...)...)
}

func (e *fpcEnv) runStdin(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	deps := e.deps
	deps.In = strings.NewReader(stdin)
	return runCLI(t, deps, append(append([]string{}, args...), e.flags...)...)
}

// createProject creates a project through the CLI and returns its id.
func (e *fpcEnv) createProject(t *testing.T, name, domainName string) string {
	t.Helper()
	stdout, stderr, err := e.run(t, "project", "create", "--name", name, "--domain", domainName, "--format", "json")
	if err != nil {
		t.Fatalf("project create: %v (stderr=%s)", err, stderr)
	}
	var resp struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil || resp.Project.ID == "" {
		t.Fatalf("decode project create: %v (stdout=%q)", err, stdout)
	}
	return resp.Project.ID
}

// syncBuffer is a goroutine-safe writer the test can read while a command runs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var fpcAuthURLPattern = regexp.MustCompile(regexp.QuoteMeta(fpcAuthURL) + `\?\S+`)

// authorize runs `google auth --service gsc` in the background, reads the
// printed consent URL, answers the dedicated callback with the fake code and
// returns the command's stdout and stderr.
func (e *fpcEnv) authorize(t *testing.T, projectArgs ...string) (string, string) {
	t.Helper()
	return e.authorizeService(t, google.ProviderGSC, projectArgs...)
}

// authorizeService is authorize for `google auth --service <service>` (gsc,
// ga4 or both).
func (e *fpcEnv) authorizeService(t *testing.T, service string, projectArgs ...string) (string, string) {
	t.Helper()
	var out, errOut syncBuffer
	deps := e.deps
	deps.Version = "dev"
	deps.Out = &out
	deps.ErrOut = &errOut
	deps.OpenBrowser = func(string) error {
		t.Error("google auth --no-open must not open a browser")
		return nil
	}
	args := append([]string{"google", "auth", "--service", service, "--callback-port", "0", "--no-open", "--timeout", "30s"}, projectArgs...)
	args = append(args, e.flags...)
	cmd := cli.NewRootCmd(deps)
	cmd.SetArgs(args)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	var authURL string
	deadline := time.Now().Add(15 * time.Second)
	for authURL == "" {
		select {
		case err := <-done:
			t.Fatalf("google auth exited before printing a URL: %v (stdout=%q stderr=%q)", err, out.String(), errOut.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("google auth printed no consent URL (stdout=%q stderr=%q)", out.String(), errOut.String())
		}
		authURL = fpcAuthURLPattern.FindString(out.String())
		if authURL == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse consent URL: %v", err)
	}
	redirectURI := parsed.Query().Get("redirect_uri")
	state := parsed.Query().Get("state")
	if !strings.HasPrefix(redirectURI, "http://127.0.0.1:") || !strings.HasSuffix(redirectURI, "/oauth/google/callback") || state == "" {
		t.Fatalf("consent URL redirect_uri=%q state=%q, want a dedicated 127.0.0.1 callback and a state", redirectURI, state)
	}

	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(redirectURI + "?" + url.Values{"state": {state}, "code": {fpcAuthCode}}.Encode())
	if err != nil {
		t.Fatalf("call dedicated callback: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dedicated callback status = %d, want 200", resp.StatusCode)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("google auth: %v (exit %d, stdout=%q stderr=%q)", err, cli.ExitCode(err), out.String(), errOut.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("google auth did not exit after the callback (stdout=%q)", out.String())
	}
	return out.String(), errOut.String()
}

func assertNoFirstPartySecrets(t *testing.T, label string, outputs ...string) {
	t.Helper()
	for _, o := range outputs {
		for _, secret := range []string{fpcAccess, fpcRefresh, fpcClientSecret, fpcAuthCode} {
			if strings.Contains(o, secret) {
				t.Fatalf("%s output leaks a secret value: %q", label, o)
			}
		}
	}
}

func assertNoDocsFooter(t *testing.T, label string, outputs ...string) {
	t.Helper()
	site := "quasarank" + ".com"
	for _, o := range outputs {
		if strings.Contains(o, site) {
			t.Fatalf("%s output must not contain the docs footer: %q", label, o)
		}
	}
}

func wantExit(t *testing.T, label string, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected exit %d, got success", label, want)
	}
	if got := cli.ExitCode(err); got != want {
		t.Fatalf("%s: exit = %d, want %d (err=%v)", label, got, want, err)
	}
	if strings.Contains(err.Error(), "unknown flag") || strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("%s: err = %v, want a domain validation error, not a usage error", label, err)
	}
}

func TestCLIConfigCheck_OpportunityScorerLocal(t *testing.T) {
	isolateEnv(t)
	stdout, stderr, err := runCLI(t, cli.Deps{}, "config", "check", "--format", "json")
	if err != nil {
		t.Fatalf("config check: %v (stderr=%s)", err, stderr)
	}
	var summary struct {
		EffectiveSlots map[string]string `json:"effective_slots"`
	}
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("decode config check: %v (stdout=%q)", err, stdout)
	}
	if got := summary.EffectiveSlots[domain.CapSearchOpportunityScorer]; got != config.ModeLocal {
		t.Fatalf("effective_slots[%s] = %q, want %q", domain.CapSearchOpportunityScorer, got, config.ModeLocal)
	}

	stdout, _, err = runCLI(t, cli.Deps{}, "config", "check", "--format", "text")
	if err != nil {
		t.Fatalf("config check text: %v", err)
	}
	if want := "slot." + domain.CapSearchOpportunityScorer + ": local"; !strings.Contains(stdout, want) {
		t.Fatalf("config check text lacks %q:\n%s", want, stdout)
	}

	// The web root wires the same local scorer and reports it on /api/v1/health.
	if got := webHealthSlots(t)[domain.CapSearchOpportunityScorer]; got != config.ModeLocal {
		t.Fatalf("web /api/v1/health slots[%s] = %q, want %q", domain.CapSearchOpportunityScorer, got, config.ModeLocal)
	}

	// remote_api at a loopback endpoint is reported alike by config check and
	// by the web root (D19: the scorer slot is wired at every registry site).
	scorer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer scorer.Close()
	t.Setenv("QUASARANK_API_BASE_URL", scorer.URL)
	t.Setenv("QUASARANK_API_KEY", "fpcli-swap-key")
	t.Setenv("QUASARANK_API_CAP_SEARCH_OPPORTUNITY_SCORER_MODE", config.ModeRemoteAPI)
	stdout, stderr, err = runCLI(t, cli.Deps{}, "config", "check", "--format", "json")
	if err != nil {
		t.Fatalf("config check remote_api: %v (stderr=%s)", err, stderr)
	}
	summary.EffectiveSlots = nil
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("decode config check remote_api: %v (stdout=%q)", err, stdout)
	}
	if got := summary.EffectiveSlots[domain.CapSearchOpportunityScorer]; got != config.ModeRemoteAPI {
		t.Fatalf("remote_api effective_slots[%s] = %q, want %q", domain.CapSearchOpportunityScorer, got, config.ModeRemoteAPI)
	}
	if strings.Contains(stdout, "fpcli-swap-key") {
		t.Fatalf("config check leaks the API key: %s", stdout)
	}
	if got := webHealthSlots(t)[domain.CapSearchOpportunityScorer]; got != config.ModeRemoteAPI {
		t.Fatalf("remote_api web /api/v1/health slots[%s] = %q, want %q", domain.CapSearchOpportunityScorer, got, config.ModeRemoteAPI)
	}
}

// webHealthSlots starts `quasarank web` on an isolated SQLite file, reads the
// unauthenticated /api/v1/health and returns its slots map.
func webHealthSlots(t *testing.T) map[string]string {
	t.Helper()
	srv := startWebServerWithDeps(t, cli.Deps{Version: "dev", ExternalNetGuard: netguard.NewTestClientAllowLoopback()},
		"--cache-dir", t.TempDir(), "--db-provider", "sqlite", "--sqlite-path", testutil.NewTempSQLitePath(t))
	defer srv.stop()
	client := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)).HTTPClient()
	resp, err := client.Get(srv.baseURL + "/api/v1/health")
	if err != nil {
		t.Fatalf("GET /api/v1/health: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health status = %d", resp.StatusCode)
	}
	var health struct {
		Slots map[string]string `json:"slots"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode /api/v1/health: %v", err)
	}
	return health.Slots
}

func TestCLIGoogle_AuthDedicatedCallbackStatusDisconnect(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "Google CLI", "example.com")

	authOut, authErr := env.authorize(t, "--project", projectID)
	if !strings.Contains(authOut, fpcAuthURL) {
		t.Fatalf("google auth stdout lacks the consent URL: %q", authOut)
	}
	if !strings.Contains(authOut, "connected") {
		t.Fatalf("google auth stdout lacks the connected outcome: %q", authOut)
	}

	statusText, statusErr, err := env.run(t, "google", "status", "--project", projectID)
	if err != nil {
		t.Fatalf("google status: %v (stderr=%s)", err, statusErr)
	}
	for _, want := range []string{"oauth_configured: true", "gsc.connected: true", "gsc.account_email: " + fpcEmail, "ga4.connected: false"} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("google status text lacks %q:\n%s", want, statusText)
		}
	}
	statusJSON, _, err := env.run(t, "google", "status", "--project", projectID, "--format", "json")
	if err != nil {
		t.Fatalf("google status json: %v", err)
	}
	var status struct {
		OAuthConfigured bool `json:"oauth_configured"`
		GSC             struct {
			Connected bool `json:"connected"`
		} `json:"gsc"`
	}
	if err := json.Unmarshal([]byte(statusJSON), &status); err != nil {
		t.Fatalf("decode google status: %v (stdout=%q)", err, statusJSON)
	}
	if !status.OAuthConfigured || !status.GSC.Connected {
		t.Fatalf("google status json = %+v, want oauth_configured and gsc.connected", status)
	}

	_, _, err = env.run(t, "google", "disconnect", "--project", projectID, "--service", "both")
	wantExit(t, "google disconnect --service both", err, 2)

	discOut, discErr, err := env.run(t, "google", "disconnect", "--project", projectID, "--service", "gsc")
	if err != nil {
		t.Fatalf("google disconnect: %v (stderr=%s)", err, discErr)
	}
	if !strings.Contains(discOut, "disconnected: true") || !strings.Contains(discOut, "token_revoked: true") {
		t.Fatalf("google disconnect output = %q, want disconnected and token_revoked true", discOut)
	}
	if got := env.google.revokes.Load(); got != 1 {
		t.Fatalf("revoke calls = %d, want 1", got)
	}
	afterOut, _, err := env.run(t, "google", "status", "--project", projectID)
	if err != nil {
		t.Fatalf("google status after disconnect: %v", err)
	}
	if !strings.Contains(afterOut, "gsc.connected: false") {
		t.Fatalf("google status after disconnect lacks gsc.connected: false:\n%s", afterOut)
	}

	assertNoFirstPartySecrets(t, "google", authOut, authErr, statusText, statusErr, statusJSON, discOut, discErr, afterOut)

	t.Run("missing client id exits 2 with AUTH_CONFIG_MISSING", func(t *testing.T) {
		noClient := newFPCEnv(t, "")
		pid := noClient.createProject(t, "No Client", "example.com")
		stdout, stderr, err := noClient.run(t, "google", "auth", "--project", pid, "--service", "gsc", "--callback-port", "0", "--no-open", "--timeout", "5s")
		wantExit(t, "google auth without client id", err, 2)
		if !strings.Contains(err.Error(), "AUTH_CONFIG_MISSING") {
			t.Fatalf("google auth error = %q, want an AUTH_CONFIG_MISSING hint", err)
		}
		if strings.Contains(stdout, fpcAuthURL) {
			t.Fatalf("google auth without client id printed a consent URL: %q", stdout)
		}
		assertNoFirstPartySecrets(t, "google auth config missing", stdout, stderr, err.Error())

		statusOut, _, err := noClient.run(t, "google", "status", "--project", pid)
		if err != nil {
			t.Fatalf("google status without client id: %v", err)
		}
		if !strings.Contains(statusOut, "oauth_configured: false") {
			t.Fatalf("google status without client id lacks oauth_configured: false:\n%s", statusOut)
		}
	})
}

func TestCLIGSC_SitesPerfInspectSeedsOpportunities(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "GSC CLI", "example.com")
	env.authorize(t, "--project", projectID)

	// A remote opportunity scorer that always fails, under fallback_local.
	var scorerCalls atomic.Int32
	scorer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scorerCalls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer scorer.Close()
	t.Setenv("QUASARANK_API_BASE_URL", scorer.URL)
	t.Setenv("QUASARANK_API_KEY", "fpcli-swap-key")
	t.Setenv("QUASARANK_API_FALLBACK_POLICY", config.FallbackPolicyFallbackLocal)
	t.Setenv("QUASARANK_API_CAP_SEARCH_OPPORTUNITY_SCORER_MODE", config.ModeRemoteAPI)

	var outputs []string
	keep := func(s ...string) { outputs = append(outputs, s...) }

	// sites --bind binds verbatim; the list marks it selected.
	stdout, stderr, err := env.run(t, "gsc", "sites", "--project", projectID, "--bind", fpcSite)
	if err != nil {
		t.Fatalf("gsc sites --bind: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, fpcSite) {
		t.Fatalf("gsc sites --bind output lacks %q: %q", fpcSite, stdout)
	}
	keep(stdout, stderr)
	stdout, stderr, err = env.run(t, "gsc", "sites", "--project", projectID, "--format", "json")
	if err != nil {
		t.Fatalf("gsc sites json: %v (stderr=%s)", err, stderr)
	}
	var sites gsc.SitesResult
	if err := json.Unmarshal([]byte(stdout), &sites); err != nil {
		t.Fatalf("decode gsc sites: %v (stdout=%q)", err, stdout)
	}
	if sites.SelectedSiteURL == nil || *sites.SelectedSiteURL != fpcSite || len(sites.Sites) != 1 || !sites.Sites[0].IsSelected {
		t.Fatalf("gsc sites json = %+v, want %q selected", sites, fpcSite)
	}
	keep(stdout, stderr)

	// perf validation errors exit 2 before any upstream call.
	_, _, err = env.run(t, "gsc", "perf", "--project", projectID, "--limit", "1001")
	wantExit(t, "gsc perf --limit 1001", err, 2)
	_, _, err = env.run(t, "gsc", "perf", "--project", projectID, "--start", "2026-11-01")
	wantExit(t, "gsc perf half --start", err, 2)
	_, _, err = env.run(t, "gsc", "perf", "--project", projectID, "--filter", "query-only")
	wantExit(t, "gsc perf malformed --filter", err, 2)

	stdout, stderr, err = env.run(t, "gsc", "perf", "--project", projectID, "--dimensions", "query,page", "--limit", "2", "--format", "json")
	if err != nil {
		t.Fatalf("gsc perf json: %v (stderr=%s)", err, stderr)
	}
	var perf gsc.PerformanceResult
	if err := json.Unmarshal([]byte(stdout), &perf); err != nil {
		t.Fatalf("decode gsc perf: %v (stdout=%q)", err, stdout)
	}
	if perf.SiteURL != fpcSite || len(perf.Rows) != 2 || !perf.HasMore {
		t.Fatalf("gsc perf json = %+v, want 2 rows of %q with has_more", perf, fpcSite)
	}
	keep(stdout, stderr)
	stdout, stderr, err = env.run(t, "gsc", "perf", "--project", projectID, "--brand-filter", "NON_BRANDED", "--dimensions", "page", "--filter", "page:contains:https://example.com/p")
	if err != nil {
		t.Fatalf("gsc perf text: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "PAGE") || !strings.Contains(stdout, "https://example.com/p0") {
		t.Fatalf("gsc perf text output = %q, want a PAGE table", stdout)
	}
	keep(stdout, stderr)

	// inspect accepts 1..10 URLs.
	eleven := make([]string, 0, 11)
	for i := range 11 {
		eleven = append(eleven, fmt.Sprintf("https://example.com/u%d", i))
	}
	_, _, err = env.run(t, append([]string{"gsc", "inspect", "--project", projectID}, eleven...)...)
	wantExit(t, "gsc inspect 11 urls", err, 2)
	stdout, stderr, err = env.run(t, "gsc", "inspect", "--project", projectID, "https://example.com/a", "https://example.com/b")
	if err != nil {
		t.Fatalf("gsc inspect: %v (stderr=%s)", err, stderr)
	}
	if strings.Count(stdout, "PASS") != 2 {
		t.Fatalf("gsc inspect output = %q, want two PASS verdicts", stdout)
	}
	keep(stdout, stderr)

	// seeds lists the close_to_top_three band.
	stdout, stderr, err = env.run(t, "gsc", "seeds", "--project", projectID, "--format", "json")
	if err != nil {
		t.Fatalf("gsc seeds: %v (stderr=%s)", err, stderr)
	}
	var seeds gsc.SeedsResult
	if err := json.Unmarshal([]byte(stdout), &seeds); err != nil {
		t.Fatalf("decode gsc seeds: %v (stdout=%q)", err, stdout)
	}
	foundTopThree := false
	for _, s := range seeds.Seeds {
		if s.Reason == "close_to_top_three" {
			foundTopThree = true
		}
	}
	if !foundTopThree {
		t.Fatalf("gsc seeds = %+v, want a close_to_top_three seed", seeds)
	}
	keep(stdout, stderr)

	// opportunities under a failing remote scorer with fallback_local is degraded.
	stdout, stderr, err = env.run(t, "gsc", "opportunities", "--project", projectID)
	if err != nil {
		t.Fatalf("gsc opportunities: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "[degraded: local fallback]") {
		t.Fatalf("gsc opportunities output lacks the degraded flag: %q", stdout)
	}
	if scorerCalls.Load() == 0 {
		t.Fatal("remote opportunity scorer was never called before fallback_local")
	}
	keep(stdout, stderr)
	stdout, stderr, err = env.run(t, "gsc", "opportunities", "--project", projectID, "--limit", "2", "--format", "json")
	if err != nil {
		t.Fatalf("gsc opportunities json: %v (stderr=%s)", err, stderr)
	}
	var opp struct {
		Rows []json.RawMessage `json:"rows"`
		Meta struct {
			Degraded bool `json:"degraded"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(stdout), &opp); err != nil {
		t.Fatalf("decode gsc opportunities: %v (stdout=%q)", err, stdout)
	}
	if !opp.Meta.Degraded || len(opp.Rows) != 2 {
		t.Fatalf("gsc opportunities json degraded=%v rows=%d, want degraded with 2 rows", opp.Meta.Degraded, len(opp.Rows))
	}
	assertNoDocsFooter(t, "gsc opportunities json", stdout, stderr)
	keep(stdout, stderr)
	_, _, err = env.run(t, "gsc", "opportunities", "--project", projectID, "--limit", "101")
	wantExit(t, "gsc opportunities --limit 101", err, 2)

	assertNoDocsFooter(t, "gsc", outputs...)
	assertNoFirstPartySecrets(t, "gsc", outputs...)
}

func TestCLIIndexNow_KeyVerifySubmitStdin(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "IndexNow CLI", "example.com")

	stdout, stderr, err := env.run(t, "indexnow", "key", "--project", projectID)
	if err != nil {
		t.Fatalf("indexnow key: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "key: none") || fpcHexKey.MatchString(stdout) {
		t.Fatalf("indexnow key without a key = %q, want key: none", stdout)
	}

	_, _, err = env.run(t, "indexnow", "verify", "--project", projectID)
	wantExit(t, "indexnow verify without a key", err, 2)

	stdout, stderr, err = env.run(t, "indexnow", "key", "--project", projectID, "--ensure")
	if err != nil {
		t.Fatalf("indexnow key --ensure: %v (stderr=%s)", err, stderr)
	}
	key := fpcHexKey.FindString(stdout)
	if key == "" {
		t.Fatalf("indexnow key --ensure output = %q, want a 32-hex key", stdout)
	}
	stdout, _, err = env.run(t, "indexnow", "key", "--project", projectID, "--ensure", "--format", "json")
	if err != nil {
		t.Fatalf("indexnow key --ensure json: %v", err)
	}
	var info indexnow.KeyInfo
	if err := json.Unmarshal([]byte(stdout), &info); err != nil {
		t.Fatalf("decode indexnow key: %v (stdout=%q)", err, stdout)
	}
	if info.Key == nil || *info.Key != key || info.Created {
		t.Fatalf("indexnow key --ensure again = %+v, want the same key with created false", info)
	}

	stdout, stderr, err = env.run(t, "indexnow", "verify", "--project", projectID)
	if err != nil {
		t.Fatalf("indexnow verify: %v (stderr=%s)", err, stderr)
	}
	for _, host := range []string{"example.com", "www.example.com"} {
		if !regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(host) + `\s+found\b`).MatchString(stdout) {
			t.Fatalf("indexnow verify output lacks %q found:\n%s", host, stdout)
		}
	}

	stdin := "https://example.com/a\n\nhttps://www.example.com/b\nhttps://other.example.org/c\n"
	stdout, stderr, err = env.runStdin(t, stdin, "indexnow", "submit", "--project", projectID, "-")
	if err != nil {
		t.Fatalf("indexnow submit -: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"example.com", "www.example.com", "submitted", "https://other.example.org/c", indexnow.SkipOffDomain} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("indexnow submit output lacks %q:\n%s", want, stdout)
		}
	}

	urlFile := filepath.Join(t.TempDir(), "urls.txt")
	if err := os.WriteFile(urlFile, []byte("https://example.com/from-file\n"), 0o600); err != nil {
		t.Fatalf("write url file: %v", err)
	}
	stdout, _, err = env.run(t, "indexnow", "submit", "--project", projectID, "--file", urlFile, "https://example.com/positional", "--format", "json")
	if err != nil {
		t.Fatalf("indexnow submit --file: %v", err)
	}
	var sub indexnow.SubmitResult
	if err := json.Unmarshal([]byte(stdout), &sub); err != nil {
		t.Fatalf("decode indexnow submit: %v (stdout=%q)", err, stdout)
	}
	if len(sub.Hosts) != 1 || sub.Hosts[0].URLCount != 2 || sub.Hosts[0].Status != indexnow.SubmitStatusSubmitted {
		t.Fatalf("indexnow submit --file hosts = %+v, want one submitted host with 2 urls", sub.Hosts)
	}
	assertNoDocsFooter(t, "indexnow submit json", stdout)

	_, _, err = env.runStdin(t, "\n\n", "indexnow", "submit", "--project", projectID, "-")
	wantExit(t, "indexnow submit with no urls", err, 2)
}

func TestCLIFirstParty_ProjectAutoResolve(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	env.createProject(t, "Only Project", "example.com")

	stdout, stderr, err := env.run(t, "indexnow", "key")
	if err != nil {
		t.Fatalf("indexnow key with one project and no --project: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "key: none") {
		t.Fatalf("indexnow key output = %q", stdout)
	}
	if _, stderr, err := env.run(t, "google", "status"); err != nil {
		t.Fatalf("google status with one project and no --project: %v (stderr=%s)", err, stderr)
	}

	secondID := env.createProject(t, "Second Project", "second.example.com")
	for _, args := range [][]string{
		{"indexnow", "key"},
		{"google", "status"},
		{"gsc", "seeds"},
	} {
		_, _, err := env.run(t, args...)
		wantExit(t, strings.Join(args, " ")+" with two projects", err, 2)
		if !strings.Contains(err.Error(), "--project") {
			t.Fatalf("%v error = %q, want it to name --project", args, err)
		}
	}
	if _, stderr, err := env.run(t, "indexnow", "key", "--project", secondID); err != nil {
		t.Fatalf("indexnow key --project with two projects: %v (stderr=%s)", err, stderr)
	}

	// Every new subcommand accepts the seven global flags.
	globals := []string{
		"--format", "json",
		"--data-dir", t.TempDir(),
		"--cache-dir", t.TempDir(),
		"--env-file", filepath.Join(t.TempDir(), "absent.env"),
		"--db-provider", "sqlite",
		"--sqlite-path", testutil.NewTempSQLitePath(t),
		"--database-url", "postgres://quasarank@127.0.0.1:1/quasarank_test",
	}
	for _, sub := range [][]string{
		{"google", "auth"}, {"google", "status"}, {"google", "disconnect"},
		{"gsc", "sites"}, {"gsc", "perf"}, {"gsc", "inspect"}, {"gsc", "seeds"}, {"gsc", "opportunities"},
		{"ga4", "properties"}, {"ga4", "report"}, {"ga4", "opportunities"},
		{"indexnow", "key"}, {"indexnow", "verify"}, {"indexnow", "submit"},
	} {
		args := append(append(append([]string{}, sub...), globals...), "--help")
		stdout, stderr, err := runCLI(t, cli.Deps{}, args...)
		if err != nil {
			t.Fatalf("%v rejected the global flags: %v (stderr=%s)", sub, err, stderr)
		}
		if !strings.Contains(stdout, "--project") {
			t.Fatalf("%v help lacks --project:\n%s", sub, stdout)
		}
	}
}

// fpcLoopbackOrigin matches the per-process loopback origin each transport
// advertises in connectUrl, so stdio and HTTP structured content compare equal.
var fpcLoopbackOrigin = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)

// fpcCallFirstPartyTools calls the four gsc tools and submit_indexnow_urls on
// session and returns each tool's structured content as normalized JSON.
func fpcCallFirstPartyTools(t *testing.T, label string, session *mcp.ClientSession, projectID string) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	calls := []struct {
		name string
		args map[string]any
	}{
		{"list_search_console_sites", map[string]any{"projectId": projectID}},
		{"set_search_console_site", map[string]any{"projectId": projectID, "siteUrl": fpcSite}},
		{"get_search_console_performance", map[string]any{"projectId": projectID, "dimensions": []string{"query", "page"}, "rowLimit": 2}},
		{"inspect_urls", map[string]any{"projectId": projectID, "urls": []string{"https://example.com/p0"}}},
		{"submit_indexnow_urls", map[string]any{"projectId": projectID, "urls": []string{"https://example.com/p0", "https://www.example.com/p1"}}},
	}
	out := make(map[string]string, len(calls))
	for _, call := range calls {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.name, Arguments: call.args})
		if err != nil {
			t.Fatalf("%s %s: %v", label, call.name, err)
		}
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("%s %s: marshal structured content: %v", label, call.name, err)
		}
		if res.IsError {
			t.Fatalf("%s %s returned IsError: %s", label, call.name, raw)
		}
		out[call.name] = fpcLoopbackOrigin.ReplaceAllString(string(raw), "http://127.0.0.1:PORT")
	}
	return out
}

func TestCLIWebAndMCPStdio_GSCAndIndexNowParity(t *testing.T) {
	env := newFPCEnv(t, fpcClientID)
	projectID := env.createProject(t, "First-party parity", "example.com")
	env.authorize(t, "--project", projectID)
	// Bind the site and mint the IndexNow key up front so both transports start
	// from the same state (site selected, keyCreated false).
	if _, stderr, err := env.run(t, "gsc", "sites", "--project", projectID, "--bind", fpcSite); err != nil {
		t.Fatalf("gsc sites --bind: %v (stderr=%s)", err, stderr)
	}
	if _, stderr, err := env.run(t, "indexnow", "key", "--project", projectID, "--ensure"); err != nil {
		t.Fatalf("indexnow key --ensure: %v (stderr=%s)", err, stderr)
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
	stdioSession, err := stdioSrv.Connect(stdioCtx, mcp.NewClient(&mcp.Implementation{Name: "stdio-firstparty-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("stdio mcp initialize: %v (stderr=%s)", err, stdioErr.String())
	}
	stdioOut := fpcCallFirstPartyTools(t, "stdio", stdioSession, projectID)
	_ = stdioSession.Close()
	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); runErr != nil {
		t.Fatalf("mcp --stdio exit: %v (stderr=%s)", runErr, stdioErr.String())
	}

	// 2. quasarank web, /mcp over Streamable HTTP.
	webSrv := startWebServerWithDeps(t, env.deps, env.flags...)
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer httpCancel()
	httpSession, err := mcp.NewClient(&mcp.Implementation{Name: "web-firstparty-test", Version: "1"}, nil).Connect(httpCtx, &mcp.StreamableClientTransport{
		Endpoint:   webSrv.baseURL + httpserver.MCPPath,
		HTTPClient: &http.Client{Timeout: 20 * time.Second},
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	httpOut := fpcCallFirstPartyTools(t, "/mcp", httpSession, projectID)
	_ = httpSession.Close()
	webSrv.stop()

	for name, want := range stdioOut {
		if got := httpOut[name]; got != want {
			t.Fatalf("%s structured content differs across transports:\nstdio: %s\n/mcp:  %s", name, want, got)
		}
	}
	if !strings.Contains(stdioOut["list_search_console_sites"], "http://127.0.0.1:PORT/projects/"+projectID+"/integrations") {
		t.Fatalf("list_search_console_sites connectUrl is not an absolute loopback integrations URL: %s", stdioOut["list_search_console_sites"])
	}
	if !strings.Contains(stdioOut["submit_indexnow_urls"], `"keyCreated":false`) {
		t.Fatalf("submit_indexnow_urls keyCreated = true after key --ensure: %s", stdioOut["submit_indexnow_urls"])
	}
	assertNoFirstPartySecrets(t, "first-party MCP parity", stdioOut["list_search_console_sites"], stdioOut["get_search_console_performance"], httpOut["inspect_urls"], httpOut["submit_indexnow_urls"])
}
