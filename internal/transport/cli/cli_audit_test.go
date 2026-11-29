package cli_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func newCLIAuditFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()

	longBody := strings.Repeat("Quasarank site audit CLI integration verification paragraph text with enough words for healthy pages. ", 25)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := srv.URL
		switch r.URL.Path {
		case "/robots.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprintf(w, "User-agent: *\nAllow: /\nSitemap: %s/sitemap.xml\n", origin)
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s/</loc></url>
  <url><loc>%s/about</loc></url>
  <url><loc>%s/missing-title</loc></url>
  <url><loc>%s/private/hidden</loc></url>
</urlset>`, origin, origin, origin, origin)
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>CLI Audit Fixture Home</title>
<meta name="description" content="Home page for testing standalone quasarank audit CLI commands in JSON and text output formats.">
</head><body>
<h1>CLI Audit Home</h1>
<p>%s</p>
<a href="/about">About</a>
<a href="/missing-title">Missing Title</a>
<a href="/private/hidden">Private Hidden</a>
</body></html>`, longBody)
		case "/about":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>CLI Audit About Page</title>
<meta name="description" content="Healthy about page crawled during standalone CLI site audit verification.">
</head><body>
<h1>About</h1>
<p>%s</p>
<a href="/">Home</a>
</body></html>`, longBody)
		case "/missing-title":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<meta name="description" content="Intentionally untitled page producing a critical missing-title issue for CLI issue filter testing.">
</head><body>
<h1>No Title Here</h1>
<p>%s</p>
<a href="/">Home</a>
</body></html>`, longBody)
		case "/private/hidden":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head>
<title>Private Excluded Page</title>
</head><body><h1>Private</h1><p>%s</p></body></html>`, longBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAuditCLI_RunWaitListStatusIssuesPagesCancelAndExitCodes(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)
	siteSrv := newCLIAuditFixtureServer(t)

	// Create a project whose name kebab-slugifies to "acme-growth-lab" and domain is "acme.example.com".
	stdout, stderr, err := runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "Acme Growth Lab",
		"--domain", "acme.example.com",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("project create failed: %v (stderr=%s)", err, stderr)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("unmarshal project create: %v", err)
	}
	projID := projResp.Project.ID

	loopbackDeps := cli.Deps{
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
	}

	// 1. Standalone `quasarank audit run --wait --format json` using kebab-slugified project name
	//    completes without any separate `quasarank web` daemon, streams progress to stderr, and exits 0.
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "run", siteSrv.URL,
		"--project", "acme-growth-lab",
		"--max-pages", "15",
		"--exclude", "/private/*",
		"--wait",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit run --wait json failed: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	if strings.TrimSpace(stderr) == "" {
		t.Fatalf("expected live progress lines written to stderr during --wait")
	}
	var summary domain.AuditSummary
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("unmarshal audit run --wait summary JSON: %v (raw=%q)", err, stdout)
	}
	if summary.Audit.Status != domain.AuditStatusCompleted || summary.Audit.ProjectID != projID {
		t.Fatalf("unexpected completed audit summary: status=%s project=%s want=%s", summary.Audit.Status, summary.Audit.ProjectID, projID)
	}
	if summary.PageCount != 3 {
		t.Fatalf("expected 3 crawled pages (excluding /private/hidden), got %d", summary.PageCount)
	}
	auditID := summary.Audit.ID.String()
	if strings.Contains(stdout+stderr, "deployment guide") || strings.Contains(stdout+stderr, "free-visibility-report") {
		t.Fatalf("audit run --wait json must not carry docs or free report links: stdout=%q stderr=%q", stdout, stderr)
	}

	// 2. `quasarank audit list` resolving project via domain in both json and text formats.
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "list",
		"--project", "https://www.acme.example.com/",
		"--limit", "10",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit list json failed: %v (stderr=%s)", err, stderr)
	}
	var listResp struct {
		Audits     []domain.AuditListItem `json:"audits"`
		TotalCount int                    `json:"totalCount"`
	}
	if err := json.Unmarshal([]byte(stdout), &listResp); err != nil {
		t.Fatalf("unmarshal audit list json: %v (raw=%q)", err, stdout)
	}
	if listResp.TotalCount != 1 || len(listResp.Audits) != 1 || listResp.Audits[0].ID.String() != auditID {
		t.Fatalf("unexpected audit list json: %+v", listResp)
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "list",
		"--project", projID.String(),
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("audit list text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, auditID) || !strings.Contains(stdout, "completed") {
		t.Fatalf("expected audit ID and status in list text output:\n%s", stdout)
	}

	// 3. `quasarank audit status <audit-id>` omitting --project resolves automatically via ResolveAuditProjectID.
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "status", auditID,
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit status json failed: %v (stderr=%s)", err, stderr)
	}
	var statusSummary domain.AuditSummary
	if err := json.Unmarshal([]byte(stdout), &statusSummary); err != nil {
		t.Fatalf("unmarshal audit status json: %v (raw=%q)", err, stdout)
	}
	if statusSummary.Audit.ID.String() != auditID || statusSummary.Audit.Status != domain.AuditStatusCompleted {
		t.Fatalf("unexpected audit status json: %+v", statusSummary.Audit)
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "status", auditID,
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("audit status text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, auditID) || !strings.Contains(stdout, "completed") {
		t.Fatalf("unexpected audit status text output:\n%s", stdout)
	}
	if strings.Contains(stdout+stderr, "deployment guide") || strings.Contains(stdout+stderr, "free-visibility-report") {
		t.Fatalf("audit status text must not carry docs or free report links: stdout=%q stderr=%q", stdout, stderr)
	}

	// 4. `quasarank audit issues <audit-id> --severity critical` in json and text formats.
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "issues", auditID,
		"--severity", "critical",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit issues json failed: %v (stderr=%s)", err, stderr)
	}
	var issuesResp struct {
		Rows       []domain.AuditIssue `json:"rows"`
		TotalCount int                 `json:"totalCount"`
	}
	if err := json.Unmarshal([]byte(stdout), &issuesResp); err != nil {
		t.Fatalf("unmarshal audit issues json: %v (raw=%q)", err, stdout)
	}
	if issuesResp.TotalCount != 1 || len(issuesResp.Rows) != 1 || issuesResp.Rows[0].IssueType != "missing-title" {
		t.Fatalf("unexpected critical issues json: %+v", issuesResp)
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "issues", auditID,
		"--severity", "critical",
		"--rule", "missing-title",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("audit issues text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "missing-title") || !strings.Contains(stdout, "critical") {
		t.Fatalf("unexpected audit issues text output:\n%s", stdout)
	}

	// 5. `quasarank audit pages <audit-id> --status ok` in json and text formats.
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "pages", auditID,
		"--status", "ok",
		"--sort", "url",
		"--order", "asc",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit pages json failed: %v (stderr=%s)", err, stderr)
	}
	var pagesResp struct {
		Rows       []domain.AuditPageRow `json:"rows"`
		TotalCount int                   `json:"totalCount"`
	}
	if err := json.Unmarshal([]byte(stdout), &pagesResp); err != nil {
		t.Fatalf("unmarshal audit pages json: %v (raw=%q)", err, stdout)
	}
	if pagesResp.TotalCount != 3 || len(pagesResp.Rows) != 3 {
		t.Fatalf("unexpected audit pages json: total=%d len=%d", pagesResp.TotalCount, len(pagesResp.Rows))
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "pages", auditID,
		"--status", "ok",
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("audit pages text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "/about") || !strings.Contains(stdout, "200") {
		t.Fatalf("unexpected audit pages text output:\n%s", stdout)
	}

	// 6. `quasarank audit run` without --wait queues and prints auditId/jobId; then `quasarank audit cancel <audit-id>` cancels it.
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "run", siteSrv.URL,
		"--project", "Acme Growth Lab",
		"--max-pages", "10",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit run (no wait) failed: %v (stderr=%s)", err, stderr)
	}
	var queuedResp struct {
		AuditID      string             `json:"auditId"`
		JobID        string             `json:"jobId"`
		Status       domain.AuditStatus `json:"status"`
		CurrentPhase domain.AuditPhase  `json:"currentPhase"`
	}
	if err := json.Unmarshal([]byte(stdout), &queuedResp); err != nil {
		t.Fatalf("unmarshal audit run no-wait json: %v (raw=%q)", err, stdout)
	}
	if _, err := uuid.Parse(queuedResp.AuditID); err != nil || queuedResp.Status != domain.AuditStatusRunning {
		t.Fatalf("unexpected queued audit response: %+v", queuedResp)
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "cancel", queuedResp.AuditID,
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit cancel json failed: %v (stderr=%s)", err, stderr)
	}
	var cancelResp struct {
		AuditID string             `json:"auditId"`
		Status  domain.AuditStatus `json:"status"`
	}
	if err := json.Unmarshal([]byte(stdout), &cancelResp); err != nil {
		t.Fatalf("unmarshal audit cancel json: %v (raw=%q)", err, stdout)
	}
	if cancelResp.AuditID != queuedResp.AuditID || cancelResp.Status != domain.AuditStatusCancelled {
		t.Fatalf("unexpected audit cancel response: %+v", cancelResp)
	}

	// Also verify text cancel on another queued run.
	stdout, _, err = runCLI(t, loopbackDeps,
		"audit", "run", siteSrv.URL,
		"--project", projID.String(),
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("second audit run failed: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &queuedResp); err != nil {
		t.Fatalf("unmarshal second queued run: %v", err)
	}
	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "cancel", queuedResp.AuditID,
		"--database-url", dsn,
		"--format", "text",
	)
	if err != nil {
		t.Fatalf("audit cancel text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, queuedResp.AuditID) || !strings.Contains(stdout, "cancelled") {
		t.Fatalf("unexpected audit cancel text output: %q", stdout)
	}

	// 7. Exit code checks: 2 (validation), 3 (not found / SSRF blocked).
	_, _, err = runCLI(t, loopbackDeps,
		"audit", "run", siteSrv.URL,
		"--project", projID.String(),
		"--max-pages", "5",
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("maxPages=5 exit code = %d, want 2 (err=%v)", got, err)
	}

	_, _, err = runCLI(t, loopbackDeps,
		"audit", "run", siteSrv.URL,
		"--project", projID.String(),
		"--unknown-flag",
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("unknown flag exit code = %d, want 2 (err=%v)", got, err)
	}

	_, _, err = runCLI(t, loopbackDeps,
		"audit", "status", uuid.New().String(),
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("missing audit exit code = %d, want 3 (err=%v)", got, err)
	}

	_, _, err = runCLI(t, loopbackDeps,
		"audit", "run", "http://169.254.169.254/latest/meta-data/",
		"--project", projID.String(),
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("SSRF metadata IP exit code = %d, want 3 (err=%v)", got, err)
	}

	// Without AuditNetGuard injection, loopback URL must be blocked (exit 3).
	_, _, err = runCLI(t, cli.Deps{},
		"audit", "run", siteSrv.URL,
		"--project", projID.String(),
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("loopback without test netguard exit code = %d, want 3 (err=%v)", got, err)
	}

	// Missing project slug -> exit 3; ambiguous project slug -> exit 2.
	_, _, err = runCLI(t, loopbackDeps,
		"audit", "list",
		"--project", "no-such-project",
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("missing project slug exit code = %d, want 3 (err=%v)", got, err)
	}

	_, _, err = runCLI(t, cli.Deps{}, "project", "create", "--name", "Dup Slug", "--database-url", dsn)
	if err != nil {
		t.Fatalf("create Dup Slug: %v", err)
	}
	_, _, err = runCLI(t, cli.Deps{}, "project", "create", "--name", "Dup-Slug", "--database-url", dsn)
	if err != nil {
		t.Fatalf("create Dup-Slug: %v", err)
	}
	_, _, err = runCLI(t, loopbackDeps,
		"audit", "list",
		"--project", "dup-slug",
		"--database-url", dsn,
	)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("ambiguous project slug exit code = %d, want 2 (err=%v)", got, err)
	}
}

func TestAuditCLI_RunWaitCancelledReturnsExit1AndWebWiresAudits(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)
	siteSrv := newCLIAuditFixtureServer(t)

	// 1. Verify `quasarank web` wires audit routes + site_audit job handler using AuditNetGuard.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		probeErr  error
		capStatus int
		capBody   []byte
	)
	var out, errOut bytes.Buffer
	webCmd := cli.NewRootCmd(cli.Deps{
		Version:            "dev",
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
		OpenBrowser: func(launchURL string) error {
			defer cancel()
			client := &http.Client{
				Timeout: 5 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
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
					break
				}
			}
			if sess == nil {
				probeErr = fmt.Errorf("missing session cookie")
				return nil
			}
			parsed, err := url.Parse(launchURL)
			if err != nil {
				probeErr = err
				return nil
			}
			base := parsed.Scheme + "://" + parsed.Host

			// Auto-create default project via GET /api/v1/projects.
			pReq, _ := http.NewRequest(http.MethodGet, base+"/api/v1/projects", nil)
			pReq.AddCookie(sess)
			pResp, err := client.Do(pReq)
			if err != nil {
				probeErr = err
				return nil
			}
			var pList struct {
				Projects []projects.Project `json:"projects"`
			}
			_ = json.NewDecoder(pResp.Body).Decode(&pList)
			_ = pResp.Body.Close()
			if len(pList.Projects) == 0 {
				probeErr = fmt.Errorf("no projects returned")
				return nil
			}
			projID := pList.Projects[0].ID

			cReq, _ := http.NewRequest(http.MethodGet, base+"/api/v1/projects/"+projID.String()+"/audits/capabilities", nil)
			cReq.AddCookie(sess)
			cResp, err := client.Do(cReq)
			if err != nil {
				probeErr = err
				return nil
			}
			capStatus = cResp.StatusCode
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(cResp.Body)
			capBody = buf.Bytes()
			_ = cResp.Body.Close()
			return nil
		},
		Out:    &out,
		ErrOut: &errOut,
	})
	webCmd.SetArgs([]string{"web", "--port", "0", "--database-url", dsn})
	if err := webCmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("quasarank web failed: %v (stderr=%s)", err, errOut.String())
	}
	if probeErr != nil {
		t.Fatalf("web audit capabilities probe failed: %v", probeErr)
	}
	if capStatus != http.StatusOK || !strings.Contains(string(capBody), `"lighthouseProvider":"none"`) {
		t.Fatalf("unexpected web capabilities response: status=%d body=%q", capStatus, string(capBody))
	}

	// 2. Verify `quasarank audit run --wait` returns exit code 1 when cancelled mid-flight.
	gateHit := make(chan struct{})
	var once sync.Once
	blockingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(gateHit) })
		<-r.Context().Done()
	}))
	defer blockingSrv.Close()

	loopbackDeps := cli.Deps{
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
	}

	// Fetch default project UUID created above.
	stdout, _, err := runCLI(t, cli.Deps{}, "project", "list", "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("project list failed: %v", err)
	}
	var pList struct {
		Projects []projects.Project `json:"projects"`
	}
	if err := json.Unmarshal([]byte(stdout), &pList); err != nil || len(pList.Projects) == 0 {
		t.Fatalf("parse projects: err=%v count=%d", err, len(pList.Projects))
	}
	projID := pList.Projects[0].ID.String()

	// Also verify siteSrv is unused warning-free by checking non-nil.
	if siteSrv.URL == "" {
		t.Fatal("siteSrv URL empty")
	}

	runErrCh := make(chan error, 1)
	go func() {
		_, _, runErr := runCLI(t, loopbackDeps,
			"audit", "run", blockingSrv.URL,
			"--project", projID,
			"--max-pages", "10",
			"--wait",
			"--database-url", dsn,
			"--format", "json",
		)
		runErrCh <- runErr
	}()

	select {
	case <-gateHit:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocking audit request")
	}

	// Find the running audit and cancel it via CLI.
	listOut, _, err := runCLI(t, loopbackDeps, "audit", "list", "--project", projID, "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("audit list failed: %v", err)
	}
	var aList struct {
		Audits []domain.AuditListItem `json:"audits"`
	}
	if err := json.Unmarshal([]byte(listOut), &aList); err != nil || len(aList.Audits) == 0 {
		t.Fatalf("expected running audit in list: err=%v out=%q", err, listOut)
	}
	_, _, err = runCLI(t, loopbackDeps, "audit", "cancel", aList.Audits[0].ID.String(), "--database-url", dsn)
	if err != nil {
		t.Fatalf("audit cancel failed: %v", err)
	}

	select {
	case runErr := <-runErrCh:
		if got := cli.ExitCode(runErr); got != 1 {
			t.Fatalf("cancelled audit run --wait exit code = %d, want 1 (err=%v)", got, runErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cancelled audit run --wait to return")
	}
}

func TestAuditCLI_RunWaitTrapsSignalAndReleasesLease(t *testing.T) {
	isolateEnv(t)
	pool, dsn := openCLITestPool(t)

	stdout, stderr, err := runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "Signal Lease Project",
		"--domain", "signal.example.com",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("project create failed: %v (stderr=%s)", err, stderr)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("unmarshal project create: %v", err)
	}

	gateHit := make(chan struct{})
	var once sync.Once
	blockingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(gateHit) })
		<-r.Context().Done()
	}))
	defer blockingSrv.Close()

	var out, errOut bytes.Buffer
	cmd := cli.NewRootCmd(cli.Deps{
		Version:            "dev",
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
		Out:                &out,
		ErrOut:             &errOut,
	})
	cmd.SetArgs([]string{
		"audit", "run", blockingSrv.URL,
		"--project", projResp.Project.ID.String(),
		"--max-pages", "10",
		"--wait",
		"--database-url", dsn,
		"--format", "json",
	})

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- cmd.ExecuteContext(context.Background())
	}()

	select {
	case <-gateHit:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocking audit crawl request")
	}

	// Send SIGINT to verify `quasarank audit run --wait` traps it and releases the job lease cleanly.
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}

	select {
	case runErr := <-runErrCh:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("audit run --wait after SIGINT err = %v, want context.Canceled", runErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for audit run --wait to unwind after SIGINT")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var jobStatus string
	var leaseOwner *string
	if err := pool.QueryRow(ctx, `
		SELECT status, lease_owner
		FROM public.jobs
		WHERE job_type = 'site_audit'
		ORDER BY created_at DESC
		LIMIT 1
	`).Scan(&jobStatus, &leaseOwner); err != nil {
		t.Fatalf("query site_audit job after SIGINT: %v", err)
	}
	if jobStatus != string(jobs.StatusQueued) {
		t.Fatalf("job.status after SIGINT = %q, want queued (lease cleanly released)", jobStatus)
	}
	if leaseOwner != nil {
		t.Fatalf("job.lease_owner after SIGINT = %q, want NULL", *leaseOwner)
	}

	var auditStatus string
	if err := pool.QueryRow(ctx, `
		SELECT status
		FROM public.audits
		WHERE project_id = $1
		ORDER BY started_at DESC
		LIMIT 1
	`, projResp.Project.ID).Scan(&auditStatus); err != nil {
		t.Fatalf("query audit status after SIGINT: %v", err)
	}
	if auditStatus != string(domain.AuditStatusRunning) {
		t.Fatalf("audit.status after SIGINT = %q, want running", auditStatus)
	}
}

func TestAuditCLI_RunWaitHonorsDotEnvAPISwapSettings(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)
	siteSrv := newCLIAuditFixtureServer(t)

	var (
		extHits  atomic.Int32
		authMu   sync.Mutex
		seenAuth string
	)
	capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extHits.Add(1)
		authMu.Lock()
		seenAuth = r.Header.Get("Authorization")
		authMu.Unlock()

		resRaw, _ := json.Marshal(domain.AuditExtResult{
			Issues: []domain.AuditExtIssue{
				{
					Code:     "ext-dotenv-setting-active",
					Severity: "warning",
					Message:  "Detected via .env api_swap settings",
				},
			},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(domain.CapabilityResult{
			Status:        domain.StatusOK,
			Capability:    domain.CapAuditPageAnalyzerExt,
			SchemaVersion: domain.SchemaVersionV1,
			Result:        resRaw,
		})
	}))
	defer capSrv.Close()

	envFile := filepath.Join(t.TempDir(), ".env")
	rawEnv := strings.Join([]string{
		"QUASARANK_API_KEY=dotenv-persisted-api-key",
		"QUASARANK_API_BASE_URL=" + capSrv.URL,
		"QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE=remote_api",
	}, "\n") + "\n"
	if err := os.WriteFile(envFile, []byte(rawEnv), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	loopbackNG := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second))

	stdout, stderr, err := runCLI(t, cli.Deps{},
		"project", "create",
		"--name", "DotEnv Settings Audit Project",
		"--domain", "dotenvsettings.example.com",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("project create failed: %v (stderr=%s)", err, stderr)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("unmarshal project create: %v", err)
	}

	loopbackDeps := cli.Deps{
		AuditNetGuard:      loopbackNG,
		LighthouseLookPath: noLighthouseLookPath,
	}

	stdout, stderr, err = runCLI(t, loopbackDeps,
		"audit", "run", siteSrv.URL,
		"--project", projResp.Project.ID.String(),
		"--max-pages", "10",
		"--exclude", "/private/*",
		"--wait",
		"--env-file", envFile,
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("audit run --wait with .env api_swap settings failed: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}

	if hits := extHits.Load(); hits == 0 {
		t.Fatalf("expected .env-configured audit.page_analyzer_ext remote server to be called, got 0 hits")
	}
	authMu.Lock()
	gotAuth := seenAuth
	authMu.Unlock()
	if gotAuth != "Bearer dotenv-persisted-api-key" {
		t.Fatalf("remote capability Authorization header = %q, want %q", gotAuth, "Bearer dotenv-persisted-api-key")
	}

	var summary domain.AuditSummary
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	foundExtGroup := false
	for _, g := range summary.IssueGroups {
		if g.IssueType == "ext-dotenv-setting-active" && g.Count > 0 {
			foundExtGroup = true
			break
		}
	}
	if !foundExtGroup {
		t.Fatalf("expected ext-dotenv-setting-active issue group from .env api_swap capability, got %+v", summary.IssueGroups)
	}
}

// --- 10/20 Gate G6: `quasarank audit credentials` CLI and `quasarank web` live-reload wiring ---

const (
	cliG6CookieSecret       = "session=CLI_G6_COOKIE_SECRET_a81f"
	cliG6SecondCookieSecret = "sid=CLI_G6_SECOND_COOKIE_SECRET_c27e"
	cliG6PSIKey             = "CLI_G6_PSI_SECRET_KEY_44b9"
)

// noLighthouseLookPath keeps Lighthouse capabilities hermetic: no Chrome or lighthouse CLI is
// ever found, regardless of what is installed on the developer machine.
func noLighthouseLookPath(string) (string, error) { return "", exec.ErrNotFound }

func assertNoCLISecrets(t *testing.T, label, s string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(s, secret) {
			t.Fatalf("%s leaks secret %q: %s", label, secret, s)
		}
	}
}

// createCLICredentialProject creates one project through the CLI and returns its UUID.
func createCLICredentialProject(t *testing.T, dsn, name, domainName string) string {
	t.Helper()
	stdout, stderr, err := runCLI(t, cli.Deps{},
		"project", "create", "--name", name, "--domain", domainName,
		"--database-url", dsn, "--format", "json",
	)
	if err != nil {
		t.Fatalf("project create failed: %v (stderr=%s)", err, stderr)
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &projResp); err != nil {
		t.Fatalf("unmarshal project create: %v", err)
	}
	return projResp.Project.ID.String()
}

func TestAuditCLI_CredentialsListSetDelete_SecretFileAndStdin(t *testing.T) {
	dataDir := isolateEnv(t)
	pool, dsn := openCLITestPool(t)

	deps := cli.Deps{
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
	}
	projID := createCLICredentialProject(t, dsn, "Credential CLI Project", "credcli.example.com")
	allSecrets := []string{cliG6CookieSecret, cliG6SecondCookieSecret}

	type credOut struct {
		Credential map[string]any `json:"credential"`
	}
	decodeCred := func(label, raw string) map[string]any {
		t.Helper()
		var out credOut
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("%s: unmarshal %q: %v", label, raw, err)
		}
		if len(out.Credential) != 6 || out.Credential["id"] == nil || out.Credential["projectId"] != projID {
			t.Fatalf("%s: credential = %v, want the six public summary fields", label, out.Credential)
		}
		return out.Credential
	}

	// 1. cookie via `--secret-file -` read from stdin (single trailing newline trimmed).
	stdinDeps := deps
	stdinDeps.In = strings.NewReader(cliG6CookieSecret + "\n")
	stdout, stderr, err := runCLI(t, stdinDeps,
		"audit", "credentials", "set", "--project", projID, "--host", "https://App.Example.com/",
		"--provider", "cookie", "--secret-file", "-", "--database-url", dsn, "--format", "json",
	)
	if err != nil {
		t.Fatalf("credentials set cookie (stdin) failed: %v (stderr=%s)", err, stderr)
	}
	assertNoCLISecrets(t, "set cookie output", stdout+stderr, allSecrets...)
	cookieCred := decodeCred("set cookie", stdout)
	if cookieCred["host"] != "app.example.com" || cookieCred["provider"] != "cookie" || cookieCred["expiresAt"] != nil {
		t.Fatalf("cookie credential = %v", cookieCred)
	}

	// 2. cookie via `--secret-file <tmpfile>` (CRLF trimmed) with --provider omitted (defaults
	// to cookie), text output.
	secretPath := filepath.Join(t.TempDir(), "cookie.txt")
	if err := os.WriteFile(secretPath, []byte(cliG6SecondCookieSecret+"\r\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	stdout, stderr, err = runCLI(t, deps,
		"audit", "credentials", "set", "--project", "credential-cli-project", "--host", "portal.example.com",
		"--secret-file", secretPath, "--database-url", dsn,
	)
	if err != nil {
		t.Fatalf("credentials set default provider (file) failed: %v (stderr=%s)", err, stderr)
	}
	assertNoCLISecrets(t, "set default provider output", stdout+stderr, allSecrets...)
	if !strings.Contains(stdout, "host=portal.example.com") || !strings.Contains(stdout, "provider=cookie") {
		t.Fatalf("set default provider text output = %q", stdout)
	}

	// The stored ciphertexts decrypt to the exact trimmed secrets (AAD-bound).
	masterKey, err := config.LoadOrCreateMasterKey(dataDir)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for host, want := range map[string]string{"app.example.com": cliG6CookieSecret, "portal.example.com": cliG6SecondCookieSecret} {
		var enc, provider string
		if err := pool.QueryRow(ctx, `SELECT secret_payload_enc, provider FROM public.crawler_credentials WHERE host = $1 AND project_id = $2`, host, projID).Scan(&enc, &provider); err != nil {
			t.Fatalf("query %s ciphertext: %v", host, err)
		}
		if provider != "cookie" {
			t.Fatalf("%s stored provider = %q, want cookie", host, provider)
		}
		if strings.Contains(enc, want) {
			t.Fatalf("%s secret stored in plaintext", host)
		}
		got, err := config.DecryptSecretWithAAD(masterKey, enc, []byte(config.CrawlerAccessAAD))
		if err != nil || got != want {
			t.Fatalf("%s decrypted secret mismatch (err=%v, trimmed=%v)", host, err, got == want)
		}
	}

	// 3. list --format json and text never expose secret material.
	stdout, stderr, err = runCLI(t, deps, "audit", "credentials", "list", "--project", projID, "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("credentials list json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoCLISecrets(t, "list json", stdout+stderr, allSecrets...)
	var listOut struct {
		Credentials []domain.CrawlerCredentialSummary `json:"credentials"`
	}
	if err := json.Unmarshal([]byte(stdout), &listOut); err != nil || len(listOut.Credentials) != 2 {
		t.Fatalf("credentials list json = %q (err=%v), want 2", stdout, err)
	}
	stdout, stderr, err = runCLI(t, deps, "audit", "credentials", "list", "--project", projID, "--database-url", dsn)
	if err != nil {
		t.Fatalf("credentials list text failed: %v (stderr=%s)", err, stderr)
	}
	assertNoCLISecrets(t, "list text", stdout+stderr, allSecrets...)
	for _, want := range []string{"ID", "HOST", "PROVIDER", "EXPIRES_AT", "app.example.com", "portal.example.com"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("credentials list text missing %q:\n%s", want, stdout)
		}
	}

	// 4. Raw secret flags, missing or oversized secret files, and bad providers all exit 2.
	bigPath := filepath.Join(t.TempDir(), "big.txt")
	if err := os.WriteFile(bigPath, []byte(strings.Repeat("a", 8193)), 0o600); err != nil {
		t.Fatalf("write big secret file: %v", err)
	}
	emptyPath := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(emptyPath, []byte("\n"), 0o600); err != nil {
		t.Fatalf("write empty secret file: %v", err)
	}
	base := []string{"audit", "credentials", "set", "--project", projID, "--host", "app.example.com", "--database-url", dsn}
	exit2Cases := map[string][]string{
		"raw --password flag":           {"--provider", "cookie", "--password", cliG6SecondCookieSecret},
		"raw --password= flag":          {"--provider", "cookie", "--password=" + cliG6SecondCookieSecret},
		"raw --cookie flag":             {"--provider", "cookie", "--cookie", cliG6CookieSecret},
		"cookie without --secret-file":  {"--provider", "cookie"},
		"default provider without file": {},
		"blank --secret-file":           {"--secret-file", "  "},
		"unknown provider":              {"--provider", "basic", "--secret-file", secretPath},
		"oversized secret file":         {"--provider", "cookie", "--secret-file", bigPath},
		"empty secret file":             {"--provider", "cookie", "--secret-file", emptyPath},
		"missing secret file":           {"--provider", "cookie", "--secret-file", filepath.Join(t.TempDir(), "absent.txt")},
		"header injection via stdin":    {"--provider", "cookie", "--secret-file", "-"},
		"positional secret is rejected": {"--provider", "cookie", "--secret-file", secretPath, cliG6CookieSecret},
	}
	for name, extra := range exit2Cases {
		caseDeps := deps
		caseDeps.In = strings.NewReader(cliG6CookieSecret + "\r\nX-Evil: 1\n")
		stdout, stderr, err := runCLI(t, caseDeps, append(append([]string{}, base...), extra...)...)
		if got := cli.ExitCode(err); got != 2 {
			t.Fatalf("[%s] exit = %d (err=%v), want 2", name, got, err)
		}
		assertNoCLISecrets(t, "["+name+"] output", err.Error()+stdout+stderr, allSecrets...)
	}

	// 5. delete removes the row; a repeat is exit 3 (not found); a malformed id is exit 2.
	cookieID := cookieCred["id"].(string)
	stdout, stderr, err = runCLI(t, deps, "audit", "credentials", "delete", cookieID, "--project", projID, "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("credentials delete failed: %v (stderr=%s)", err, stderr)
	}
	var delOut struct {
		Deleted bool   `json:"deleted"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal([]byte(stdout), &delOut); err != nil || !delOut.Deleted || delOut.ID != cookieID {
		t.Fatalf("credentials delete output = %q (err=%v)", stdout, err)
	}
	_, _, err = runCLI(t, deps, "audit", "credentials", "delete", cookieID, "--project", projID, "--database-url", dsn)
	if got := cli.ExitCode(err); got != 3 {
		t.Fatalf("repeat delete exit = %d (err=%v), want 3", got, err)
	}
	_, _, err = runCLI(t, deps, "audit", "credentials", "delete", "not-a-uuid", "--project", projID, "--database-url", dsn)
	if got := cli.ExitCode(err); got != 2 {
		t.Fatalf("malformed id delete exit = %d (err=%v), want 2", got, err)
	}
	stdout, _, err = runCLI(t, deps, "audit", "credentials", "list", "--project", projID, "--database-url", dsn, "--format", "json")
	if err != nil {
		t.Fatalf("credentials list after delete failed: %v", err)
	}
	if err := json.Unmarshal([]byte(stdout), &listOut); err != nil || len(listOut.Credentials) != 1 {
		t.Fatalf("credentials list after delete = %q (err=%v), want 1", stdout, err)
	}
}

// Review Focus #1: the removed Shopify flags and providers are rejected with exit 2 (cobra
// reports removed flags as "unknown flag"; unsupported providers as domain.ErrValidation),
// echo no secret bytes, and write zero rows.
func TestCLI_AuditCredentialsSet_RejectsRemovedShopifyFlags(t *testing.T) {
	isolateEnv(t)
	pool, dsn := openCLITestPool(t)
	projID := createCLICredentialProject(t, dsn, "Removed Flags CLI Project", "removedflags.example.com")

	const secret = "CLI-SHOPIFY-SECRET-DO-NOT-ECHO-731"
	secretPath := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secretPath, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	base := []string{"audit", "credentials", "set", "--project", projID, "--host", "app.example.com", "--database-url", dsn}
	cases := []struct {
		name    string
		extra   []string
		wantMsg string
	}{
		{"--signature-input flag", []string{"--signature-input", "sig1=(" + secret + ")", "--secret-file", secretPath}, "unknown flag: --signature-input"},
		{"--signature flag", []string{"--signature", "sig1=:" + secret + ":", "--secret-file", secretPath}, "unknown flag: --signature"},
		{"--signature= flag", []string{"--signature=sig1=:" + secret + ":", "--secret-file", secretPath}, "unknown flag: --signature"},
		{"--provider shopify", []string{"--provider", "shopify", "--secret-file", secretPath}, "--provider must be cookie"},
		{"--provider shopify_password", []string{"--provider", "shopify_password", "--secret-file", secretPath}, "--provider must be cookie"},
	}
	for _, tc := range cases {
		stdout, stderr, err := runCLI(t, cli.Deps{LighthouseLookPath: noLighthouseLookPath}, append(append([]string{}, base...), tc.extra...)...)
		if got := cli.ExitCode(err); got != 2 || err == nil {
			t.Fatalf("[%s] exit = %d (err=%v), want 2", tc.name, got, err)
		}
		if !strings.Contains(err.Error(), tc.wantMsg) {
			t.Fatalf("[%s] err = %v, want it to contain %q", tc.name, err, tc.wantMsg)
		}
		if strings.HasPrefix(tc.name, "--provider") && !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("[%s] err = %v, want domain.ErrValidation", tc.name, err)
		}
		assertNoCLISecrets(t, "["+tc.name+"] output", err.Error()+stdout+stderr, secret)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var rows int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.crawler_credentials WHERE project_id = $1`, projID).Scan(&rows); err != nil {
		t.Fatalf("count crawler_credentials: %v", err)
	}
	if rows != 0 {
		t.Fatalf("crawler_credentials rows after rejected sets = %d, want 0", rows)
	}
}

// webDoFunc issues one request against the running `quasarank web` server. A non-empty host
// overrides the Host header; a non-empty body is sent as JSON.
type webDoFunc func(method, host, path string, cookie *http.Cookie, body string) (int, []byte, error)

// webProbeFunc runs assertions against a started `quasarank web` server for the first project.
type webProbeFunc func(do webDoFunc, sess *http.Cookie, projBase string) error

// runWebProbe starts `quasarank web --port 0 --database-url dsn` with deps (setting Version,
// OpenBrowser, Out and ErrOut), exchanges the launch URL for a session cookie, runs fn against
// the first project, then shuts the server down. It returns the combined output and fn's error.
func runWebProbe(t *testing.T, deps cli.Deps, dsn string, extraArgs []string, fn webProbeFunc) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut bytes.Buffer
	var probeErr error
	deps.Version = "dev"
	deps.Out = &out
	deps.ErrOut = &errOut
	deps.OpenBrowser = func(launchURL string) error {
		defer cancel()
		probeErr = func() error {
			client := &http.Client{
				Timeout:       5 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			resp, err := client.Get(launchURL)
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			var sess *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == httpserver.SessionCookieName {
					sess = c
				}
			}
			if sess == nil {
				return fmt.Errorf("missing session cookie")
			}
			parsed, err := url.Parse(launchURL)
			if err != nil {
				return err
			}
			base := parsed.Scheme + "://" + parsed.Host

			do := func(method, host, path string, cookie *http.Cookie, body string) (int, []byte, error) {
				var r io.Reader
				if body != "" {
					r = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, base+path, r)
				if err != nil {
					return 0, nil, err
				}
				if host != "" {
					req.Host = host
				}
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				if cookie != nil {
					req.AddCookie(cookie)
				}
				resp, err := client.Do(req)
				if err != nil {
					return 0, nil, err
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				return resp.StatusCode, data, err
			}

			_, data, err := do(http.MethodGet, "", "/api/v1/projects", sess, "")
			if err != nil {
				return err
			}
			var pList struct {
				Projects []projects.Project `json:"projects"`
			}
			if err := json.Unmarshal(data, &pList); err != nil || len(pList.Projects) == 0 {
				return fmt.Errorf("no projects: %s", data)
			}
			projBase := "/api/v1/projects/" + pList.Projects[0].ID.String()
			return fn(do, sess, projBase)
		}()
		return nil
	}
	webCmd := cli.NewRootCmd(deps)
	args := append([]string{"web", "--port", "0", "--database-url", dsn}, extraArgs...)
	webCmd.SetArgs(args)
	if err := webCmd.ExecuteContext(ctx); err != nil {
		return out.String() + errOut.String(), fmt.Errorf("quasarank web failed: %w (stderr=%s)", err, errOut.String())
	}
	return out.String() + errOut.String(), probeErr
}

func TestAuditCLI_WebWiresCrawlerAccessSignerAndLighthouseFromDotEnv(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	x := base64.RawURLEncoding.EncodeToString(pub)
	d := base64.RawURLEncoding.EncodeToString(priv.Seed())
	jwk := fmt.Sprintf(`{"kty":"OKP","crv":"Ed25519","x":"%s","d":"%s"}`, x, d)
	probeDeps := cli.Deps{
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		LighthouseLookPath: noLighthouseLookPath,
	}

	// 1. Unconfigured startup: Lighthouse disabled, directory 404, retired PATCH /api/v1/settings 404.
	var capsBefore map[string]any
	var dirBefore, retiredSettings int
	out1, err := runWebProbe(t, probeDeps, dsn, nil, func(do webDoFunc, sess *http.Cookie, projBase string) error {
		_, data, err := do(http.MethodGet, "", projBase+"/audits/capabilities", sess, "")
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &capsBefore); err != nil {
			return err
		}
		if dirBefore, _, err = do(http.MethodGet, "", "/.well-known/http-message-signatures-directory", nil, ""); err != nil {
			return err
		}
		retiredSettings, _, err = do(http.MethodPatch, "", "/api/v1/settings", sess, `{"values":{}}`)
		return err
	})
	if err != nil {
		t.Fatalf("unconfigured web probe failed: %v", err)
	}
	if capsBefore["canStoreCrawlerAccess"] != true || capsBefore["canRunLighthouse"] != false || capsBefore["lighthouseProvider"] != "none" {
		t.Fatalf("unconfigured web capabilities = %v", capsBefore)
	}
	if dirBefore != http.StatusNotFound {
		t.Fatalf("unconfigured web directory = %d, want 404", dirBefore)
	}
	if retiredSettings != http.StatusNotFound {
		t.Fatalf("retired PATCH /api/v1/settings = %d, want 404", retiredSettings)
	}

	// 2. Configured via --env-file: PSI Lighthouse enabled, Web Bot Auth directory active, Host guard enforced.
	envFile := filepath.Join(t.TempDir(), ".env")
	rawEnv := strings.Join([]string{
		"QUASARANK_PAGESPEED_API_KEY=" + cliG6PSIKey,
		"QUASARANK_WEB_BOT_AUTH_JWK='" + jwk + "'",
		"QUASARANK_WEB_BOT_AUTH_ORIGIN=https://bot.example.com",
	}, "\n") + "\n"
	if err := os.WriteFile(envFile, []byte(rawEnv), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	var (
		capsAfter               map[string]any
		dirOrigin, dirAttacker  int
		healthOrigin, putCookie int
		dirBody, putBody        string
	)
	out2, err := runWebProbe(t, probeDeps, dsn, []string{"--env-file", envFile}, func(do webDoFunc, sess *http.Cookie, projBase string) error {
		_, data, err := do(http.MethodGet, "", projBase+"/audits/capabilities", sess, "")
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &capsAfter); err != nil {
			return err
		}
		var body []byte
		if dirOrigin, body, err = do(http.MethodGet, "bot.example.com", "/.well-known/http-message-signatures-directory", nil, ""); err != nil {
			return err
		}
		dirBody = string(body)
		if dirAttacker, _, err = do(http.MethodGet, "attacker.example.com", "/.well-known/http-message-signatures-directory", nil, ""); err != nil {
			return err
		}
		if healthOrigin, _, err = do(http.MethodGet, "bot.example.com", "/api/v1/health", nil, ""); err != nil {
			return err
		}
		putPayload := fmt.Sprintf(`{"host":"app.example.com","provider":"cookie","secretPayload":%q}`, cliG6CookieSecret)
		if putCookie, body, err = do(http.MethodPut, "", projBase+"/crawler-credentials", sess, putPayload); err != nil {
			return err
		}
		putBody = string(body)
		return nil
	})
	if err != nil {
		t.Fatalf("configured web probe failed: %v", err)
	}

	if capsAfter["canStoreCrawlerAccess"] != true || capsAfter["canRunLighthouse"] != true || capsAfter["lighthouseProvider"] != "pagespeed" {
		t.Fatalf("configured web capabilities = %v, want pagespeed", capsAfter)
	}
	if dirOrigin != http.StatusOK || !strings.Contains(dirBody, x) || strings.Contains(dirBody, d) {
		t.Fatalf("web directory via origin host = %d %s, want 200 public key only", dirOrigin, dirBody)
	}
	if dirAttacker != http.StatusForbidden || healthOrigin != http.StatusForbidden {
		t.Fatalf("web host guard: attacker directory = %d, origin-host /api/v1/health = %d, want 403/403", dirAttacker, healthOrigin)
	}
	if putCookie != http.StatusOK || strings.Contains(putBody, cliG6CookieSecret) {
		t.Fatalf("web PUT cookie credential = %d %s, want masked 200", putCookie, putBody)
	}
	assertNoCLISecrets(t, "web output", out1+out2, cliG6PSIKey, d, cliG6CookieSecret)
}

func TestAuditCLI_WebMalformedEnvJWKWarnsOnceAndStartsUnsigned(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)
	const marker = "MALFORMED_JWK_SECRET_MARKER_0x51"
	t.Setenv("QUASARANK_WEB_BOT_AUTH_JWK", `{"kty":"OKP","crv":"Ed25519","x":"short","d":"`+marker+`"}`)
	t.Setenv("QUASARANK_WEB_BOT_AUTH_ORIGIN", "https://bot.example.com")

	var dirStatus int
	var probeErr error
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut bytes.Buffer
	webCmd := cli.NewRootCmd(cli.Deps{
		Version:            "dev",
		LighthouseLookPath: noLighthouseLookPath,
		OpenBrowser: func(launchURL string) error {
			defer cancel()
			parsed, err := url.Parse(launchURL)
			if err != nil {
				probeErr = err
				return nil
			}
			req, _ := http.NewRequest(http.MethodGet, parsed.Scheme+"://"+parsed.Host+"/.well-known/http-message-signatures-directory", nil)
			req.Host = "bot.example.com"
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			if err != nil {
				probeErr = err
				return nil
			}
			_ = resp.Body.Close()
			dirStatus = resp.StatusCode
			return nil
		},
		Out:    &out,
		ErrOut: &errOut,
	})
	webCmd.SetArgs([]string{"web", "--port", "0", "--database-url", dsn})
	if err := webCmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("quasarank web with malformed env JWK failed: %v (stderr=%s)", err, errOut.String())
	}
	if probeErr != nil {
		t.Fatalf("probe failed: %v", probeErr)
	}
	if dirStatus != http.StatusNotFound {
		t.Fatalf("directory with malformed JWK = %d, want 404 (signing disabled)", dirStatus)
	}
	logs := errOut.String()
	if n := strings.Count(logs, "web bot auth disabled"); n != 1 {
		t.Fatalf("malformed JWK warnings = %d, want exactly 1:\n%s", n, logs)
	}
	assertNoCLISecrets(t, "web logs", logs+out.String(), marker)
}
