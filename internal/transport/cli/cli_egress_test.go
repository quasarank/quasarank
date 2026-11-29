package cli_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/transport/cli"
)

const cliLoopbackPSIKey = "psi-loopback-canary-0000"

func TestCLI_ScrapeFollowsOutboundEgressMode(t *testing.T) {
	isolateEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Home Page</title></head><body><p>Analytics platform for SaaS teams.</p></body></html>`))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse srv url: %v", err)
	}
	localhostURL := "http://localhost:" + u.Port() + "/"

	run := func(target string) (scrape.SiteReadResult, error) {
		stdout, _, err := runCLI(t, cli.Deps{}, "scrape", target, "--mode", "read-pages", "--format", "json")
		var res scrape.SiteReadResult
		if err == nil {
			if jerr := json.Unmarshal([]byte(stdout), &res); jerr != nil {
				t.Fatalf("parse json: %v (raw=%q)", jerr, stdout)
			}
		}
		return res, err
	}
	wantExit := func(err error, want int) {
		t.Helper()
		if got := cli.ExitCode(err); got != want {
			t.Fatalf("exit code = %d, want %d (err=%v)", got, want, err)
		}
	}

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "loopback_only")
	for _, target := range []string{srv.URL, localhostURL} {
		res, err := run(target)
		if err != nil || res.Blocked || len(res.Pages) != 1 {
			t.Fatalf("loopback_only %s: res=%+v err=%v", target, res, err)
		}
	}
	for _, target := range []string{"http://93.184.216.34/", "https://example.com/"} {
		_, err := run(target)
		wantExit(err, 3)
		if !strings.Contains(err.Error(), "loopback_only") {
			t.Fatalf("loopback_only %s error %q does not name loopback_only", target, err)
		}
	}

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "strict")
	_, err = run(srv.URL)
	wantExit(err, 3)

	// Retired LAB_OUTBOUND_EGRESS_MODE is ignored even when QUASARANK_OUTBOUND_EGRESS_MODE is unset.
	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "")
	t.Setenv("LAB_OUTBOUND_EGRESS_MODE", "loopback_only")
	_, err = run(srv.URL)
	wantExit(err, 3)
	t.Setenv("LAB_OUTBOUND_EGRESS_MODE", "")

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "open")
	_, err = run(srv.URL)
	wantExit(err, 2)
}

func TestAuditCLI_LoopbackOnlyRunCrawlsLoopbackSiteAndRoutesPageSpeedToStub(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Loopback QA Home</title></head>` +
			`<body><p>Hermetic loopback-only audit fixture for B2B SaaS growth teams.</p></body></html>`))
	}))
	defer site.Close()

	psiBody := dummyvendor.Load(t, "pagespeed", "ok-200").Response.Body
	var (
		psiHits  atomic.Int32
		psiMu    sync.Mutex
		psiPaths []string
		psiURLs  []string
	)
	psi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		psiHits.Add(1)
		psiMu.Lock()
		psiPaths = append(psiPaths, r.URL.Path)
		psiURLs = append(psiURLs, r.URL.Query().Get("url"))
		psiMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(psiBody)
	}))
	defer psi.Close()

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "loopback_only")
	t.Setenv("QUASARANK_PAGESPEED_API_KEY", cliLoopbackPSIKey)
	t.Setenv("QUASARANK_PAGESPEED_ENDPOINT", psi.URL+"/pagespeedonline/v5/runPagespeed")

	projID := createCLICredentialProject(t, dsn, "Loopback QA", "loopback-qa.example.com")

	stdout, stderr, err := runCLI(t, cli.Deps{LighthouseLookPath: noLighthouseLookPath},
		"audit", "run", site.URL+"/",
		"--project", projID,
		"--wait",
		"--database-url", dsn,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("loopback_only audit run failed: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	var summary domain.AuditSummary
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("unmarshal audit summary: %v (raw=%q)", err, stdout)
	}
	a := summary.Audit
	if a.Status != domain.AuditStatusCompleted || summary.PageCount != 1 {
		t.Fatalf("audit status=%s pages=%d, want completed/1", a.Status, summary.PageCount)
	}
	// One crawled page sampled under both the mobile and desktop strategies.
	if a.LighthouseTotal != 2 || a.LighthouseCompleted != 2 || a.LighthouseFailed != 0 {
		t.Fatalf("lighthouse total=%d completed=%d failed=%d, want 2/2/0", a.LighthouseTotal, a.LighthouseCompleted, a.LighthouseFailed)
	}
	if got := psiHits.Load(); got != 2 {
		t.Fatalf("PageSpeed stub hits = %d, want 2 (positive-call budget 3)", got)
	}
	psiMu.Lock()
	defer psiMu.Unlock()
	for i, p := range psiPaths {
		if p != "/pagespeedonline/v5/runPagespeed" {
			t.Fatalf("PageSpeed stub path[%d] = %q, want the configured endpoint path", i, p)
		}
		if !strings.HasPrefix(psiURLs[i], site.URL) {
			t.Fatalf("PageSpeed stub url[%d] = %q, want prefix %q", i, psiURLs[i], site.URL)
		}
	}
	assertNoCLISecrets(t, "loopback audit", stdout+stderr, cliLoopbackPSIKey)
}

func TestAuditCLI_LoopbackOnlyRunRejectsNonLoopbackStartURLs(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)
	var siteHits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		siteHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Never Crawled</title></head><body><p>Blocked.</p></body></html>`))
	}))
	defer site.Close()
	projID := createCLICredentialProject(t, dsn, "Loopback Reject QA", "loopback-reject.example.com")

	run := func(start string) error {
		_, _, err := runCLI(t, cli.Deps{LighthouseLookPath: noLighthouseLookPath},
			"audit", "run", start, "--project", projID, "--database-url", dsn,
		)
		return err
	}

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "loopback_only")
	for _, tc := range []struct {
		start       string
		wantMention bool
	}{
		{"https://example.com/", true},
		{"http://93.184.216.34/", true},
		{"http://localhost.example.com/", true},
	} {
		err := run(tc.start)
		if got := cli.ExitCode(err); got != 3 {
			t.Fatalf("loopback_only %s exit code = %d, want 3 (err=%v)", tc.start, got, err)
		}
		if tc.wantMention && !strings.Contains(err.Error(), "loopback_only") {
			t.Fatalf("loopback_only %s error %q does not name loopback_only", tc.start, err)
		}
	}

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "strict")
	if got := cli.ExitCode(run(site.URL + "/")); got != 3 {
		t.Fatalf("strict loopback start exit code = %d, want 3", got)
	}
	if got := siteHits.Load(); got != 0 {
		t.Fatalf("rejected start URLs reached the loopback site %d times, want 0", got)
	}
}

func TestWebCLI_LoopbackOnlyWiresAuditGuardAndSuppressesLocalChrome(t *testing.T) {
	isolateEnv(t)
	_, dsn := openCLITestPool(t)
	createCLICredentialProject(t, dsn, "Loopback Web QA", "loopback-web.example.com")
	deps := cli.Deps{LighthouseLookPath: func(n string) (string, error) { return "/fake/bin/" + n, nil }}

	writeEnv := func(lines ...string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}
		return p
	}
	provider := func(do webDoFunc, sess *http.Cookie, projBase string) (string, error) {
		_, data, err := do(http.MethodGet, "", projBase+"/audits/capabilities", sess, "")
		if err != nil {
			return "", err
		}
		var caps map[string]any
		if err := json.Unmarshal(data, &caps); err != nil {
			return "", fmt.Errorf("capabilities %s: %w", data, err)
		}
		p, _ := caps["lighthouseProvider"].(string)
		return p, nil
	}

	strictEnv := writeEnv("QUASARANK_PAGESPEED_API_KEY=" + cliLoopbackPSIKey)
	var strictProvider string
	out1, err := runWebProbe(t, deps, dsn, []string{"--env-file", strictEnv}, func(do webDoFunc, sess *http.Cookie, projBase string) error {
		var perr error
		strictProvider, perr = provider(do, sess, projBase)
		return perr
	})
	if err != nil {
		t.Fatalf("strict web probe: %v", err)
	}
	if strictProvider != "local_chrome" {
		t.Fatalf("strict lighthouseProvider = %q, want local_chrome", strictProvider)
	}

	loopbackEnv := writeEnv("QUASARANK_PAGESPEED_API_KEY="+cliLoopbackPSIKey, "QUASARANK_OUTBOUND_EGRESS_MODE=loopback_only")
	var (
		loopbackProvider string
		postStatus       int
		postBody         string
	)
	out2, err := runWebProbe(t, deps, dsn, []string{"--env-file", loopbackEnv}, func(do webDoFunc, sess *http.Cookie, projBase string) error {
		var perr error
		if loopbackProvider, perr = provider(do, sess, projBase); perr != nil {
			return perr
		}
		var body []byte
		postStatus, body, perr = do(http.MethodPost, "", projBase+"/audits", sess, `{"startUrl":"https://example.com/"}`)
		postBody = string(body)
		return perr
	})
	if err != nil {
		t.Fatalf("loopback_only web probe: %v", err)
	}
	if loopbackProvider != "pagespeed" {
		t.Fatalf("loopback_only lighthouseProvider = %q, want pagespeed", loopbackProvider)
	}
	if postStatus != http.StatusUnprocessableEntity || !strings.Contains(postBody, "TARGET_BLOCKED") {
		t.Fatalf("loopback_only POST /audits = %d %s, want 422 TARGET_BLOCKED", postStatus, postBody)
	}
	assertNoCLISecrets(t, "loopback web output", out1+out2, cliLoopbackPSIKey)
}
