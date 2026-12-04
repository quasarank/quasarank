package cli_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	cliBacklinksDFSLogin    = "cli-bl-user@example.com"
	cliBacklinksDFSPassword = "cli-bl-secret-password-998877"
)

func seedCLIBacklinksProject(t *testing.T, baseFlags []string) uuid.UUID {
	t.Helper()
	args := append([]string{
		"project", "create",
		"--name", "Backlinks CLI Project",
		"--domain", "example.com",
		"--format", "json",
	}, baseFlags...)
	stdout, stderr, err := runExtCLI(t, cli.Deps{}, args...)
	if err != nil {
		t.Fatalf("project create failed: %v (stderr=%s)", err, stderr)
	}
	var resp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		t.Fatalf("unmarshal project create output: %v (raw=%q)", err, stdout)
	}
	if resp.Project.ID == uuid.Nil {
		t.Fatalf("project create returned empty UUID: %+v", resp.Project)
	}
	return resp.Project.ID
}

func countSQLiteSpendLedger(t *testing.T, sqlitePath string) int {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = sqlitePath
	bundle, err := db.Open(context.Background(), cfg, 0)
	if err != nil {
		t.Fatalf("db.Open spend ledger check: %v", err)
	}
	defer bundle.Close()
	_, total, err := bundle.SpendLedger.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 100})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	return total
}

func marshalJSONNoHTML(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("encode json: %v", err)
	}
	return strings.TrimSpace(buf.String())
}

func decodeVendorTaskReq(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var tasks []map[string]any
	if err := json.Unmarshal(body, &tasks); err != nil {
		t.Fatalf("unmarshal vendor task body: %v (raw=%s)", err, string(body))
	}
	if len(tasks) != 1 {
		t.Fatalf("vendor task count = %d, want 1 (raw=%s)", len(tasks), string(body))
	}
	return tasks[0]
}

func lastVendorCallForPath(t *testing.T, vendor *dummyvendor.Server, path string) dummyvendor.Call {
	t.Helper()
	calls := vendor.Calls()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Path == path {
			return calls[i]
		}
	}
	t.Fatalf("no vendor call recorded for path %q (all=%+v)", path, calls)
	return dummyvendor.Call{}
}

func assertNoDocsFooterInOutput(t *testing.T, label, stdout, stderr string) {
	t.Helper()
	site := "quasarank" + ".com"
	if strings.Contains(stdout, site) || strings.Contains(stderr, site) {
		t.Fatalf("%s output must not contain docs footer (stdout=%q stderr=%q)", label, stdout, stderr)
	}
}

func mustCLIInlineCassette(t *testing.T, name, path string, status int, body any) dummyvendor.Cassette {
	t.Helper()
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal inline cassette body: %v", err)
		}
		raw = b
	}
	return dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       name,
		Provenance: "inline cli backlinks test fixture",
		Request: dummyvendor.RequestSpec{
			Method: http.MethodPost,
			Path:   path,
			Headers: map[string]string{
				"Authorization": "Basic *",
				"Content-Type":  "application/json",
				"Accept":        "application/json",
			},
		},
		Response: dummyvendor.ResponseSpec{
			Status:  status,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		},
	}
}

type launchURLCaptureWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	pending  string
	prefix   string
	launchCh chan string
	once     sync.Once
}

func newLaunchURLCaptureWriter(prefix string) *launchURLCaptureWriter {
	return &launchURLCaptureWriter{
		prefix:   prefix,
		launchCh: make(chan string, 1),
	}
}

func (w *launchURLCaptureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	w.pending += string(p)
	for {
		idx := strings.IndexByte(w.pending, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(w.pending[:idx], "\r")
		w.pending = w.pending[idx+1:]
		if rest, ok := strings.CutPrefix(line, w.prefix); ok {
			if trimmed := strings.TrimSpace(rest); trimmed != "" {
				w.once.Do(func() {
					w.launchCh <- trimmed
				})
			}
		}
	}
	return n, err
}

func (w *launchURLCaptureWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func startBacklinksWebServer(t *testing.T, extraArgs ...string) *runningWebServer {
	t.Helper()
	return startWebServerWithDeps(t, cli.Deps{
		Version:            "dev",
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		ExternalNetGuard:   netguard.NewTestClientAllowLoopback(),
		LighthouseLookPath: noLighthouseLookPath,
	}, extraArgs...)
}

// startWebServerWithDeps runs `quasarank web --port 0 --no-open` with deps in
// the background; deps.Out and deps.ErrOut are replaced by capture buffers.
func startWebServerWithDeps(t *testing.T, deps cli.Deps, extraArgs ...string) *runningWebServer {
	t.Helper()
	const prefix = "Authenticated URL (per-process bootstrap token): "
	ctx, cancel := context.WithCancel(context.Background())
	outCapture := newLaunchURLCaptureWriter(prefix)
	var errBuf mcptest.LockedBuffer
	doneCh := make(chan error, 1)

	go func() {
		deps.Out = outCapture
		deps.ErrOut = &errBuf
		cmd := cli.NewRootCmd(deps)
		args := append([]string{"web", "--port", "0", "--no-open"}, extraArgs...)
		cmd.SetArgs(args)
		doneCh <- cmd.ExecuteContext(ctx)
	}()

	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()

	var launchURL string
	select {
	case launchURL = <-outCapture.launchCh:
	case err := <-doneCh:
		cancel()
		t.Fatalf("quasarank web exited early: err=%v (stdout=%q stderr=%q)", err, outCapture.String(), errBuf.String())
	case <-timer.C:
		cancel()
		t.Fatalf("timed out waiting for quasarank web launch URL (stdout=%q stderr=%q)", outCapture.String(), errBuf.String())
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
			stopTimer := time.NewTimer(10 * time.Second)
			defer stopTimer.Stop()
			select {
			case err := <-doneCh:
				if err != nil {
					t.Errorf("quasarank web shutdown returned error: %v (stderr=%s)", err, errBuf.String())
				}
			case <-stopTimer.C:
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

func TestCLIBacklinks_AllFiveSubcommandsTextAndJSON(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	vendor := dummyvendor.New(t)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliBacklinksDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliBacklinksDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", vendor.URL())

	deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}
	projectID := seedCLIBacklinksProject(t, baseFlags)

	t.Run("summary_text_and_json_with_save_snapshot", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))

		textOut, textErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "summary",
			"--project", projectID.String(),
			"example.com",
			"--save-snapshot",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks summary text failed: %v (stderr=%s)", err, textErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks summary text", textOut, textErr)
		for _, want := range []string{
			"TARGET", "SCOPE", "RANK", "BACKLINKS", "REFERRING_DOMAINS", "BROKEN", "SPAM_SCORE", "NEW/LOST",
			"example.com", "subdomains", "68", "14820", "612", "42", "12",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("backlinks summary text missing %q:\n%s", want, textOut)
			}
		}

		// Second call hits 6h cache and still persists a snapshot row.
		jsonOut, jsonErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "summary",
			"--project", projectID.String(),
			"example.com",
			"--save-snapshot",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks summary json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks summary json", jsonOut, jsonErr)

		var overview backlinks.BacklinksOverviewResult
		if err := json.Unmarshal([]byte(jsonOut), &overview); err != nil {
			t.Fatalf("unmarshal backlinks summary json: %v (raw=%q)", err, jsonOut)
		}
		if overview.Target != "example.com" || overview.Scope != backlinks.ScopeSubdomains {
			t.Fatalf("overview target/scope = %q/%q, want example.com/subdomains", overview.Target, overview.Scope)
		}
		if !overview.CacheHit {
			t.Fatalf("second summary expected cache_hit=true: %+v", overview)
		}
		if overview.SnapshotID == nil || *overview.SnapshotID == uuid.Nil {
			t.Fatalf("summary --save-snapshot missing snapshot_id: %+v", overview)
		}
		if overview.Summary.Rank == nil || *overview.Summary.Rank != 68 ||
			overview.Summary.Backlinks == nil || *overview.Summary.Backlinks != 14820 ||
			overview.Summary.ReferringDomains == nil || *overview.Summary.ReferringDomains != 612 ||
			overview.Summary.NewReferringDomains == nil || *overview.Summary.NewReferringDomains != 24 {
			t.Fatalf("unexpected overview summary metrics: %+v", overview.Summary)
		}
	})

	t.Run("list_text_json_filters_and_default_spam_pushdown", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

		listArgs := []string{
			"backlinks", "list",
			"--project", projectID.String(),
			"example.com",
			"--mode", "as_is",
			"--status", "live",
			"--include-spam",
			"--link-type", "dofollow",
			"--hide-lost",
			"--hide-broken",
			"--domain-from", "partner.example.org",
			"--sort", "domain_rank",
			"--order", "desc",
			"--page", "1",
			"--page-size", "50",
		}
		textOut, textErr, err := runExtCLI(t, deps, append(listArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks list text failed: %v (stderr=%s)", err, textErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks list text", textOut, textErr)
		for _, want := range []string{
			"DOMAIN_FROM", "DR", "RANK", "SPAM", "DOFOLLOW", "ANCHOR", "URL_FROM", "URL_TO",
			"docs.example.org", "enterprise analytics platform", "https://example.com/platform",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("backlinks list text missing %q:\n%s", want, textOut)
			}
		}

		// Verify wire request reflects flags accurately and omitted spam pushdown due to --include-spam.
		call := lastVendorCallForPath(t, vendor, "/v3/backlinks/backlinks/live")
		taskReq := decodeVendorTaskReq(t, call.Body)
		if taskReq["mode"] != "as_is" || taskReq["backlinks_status_type"] != "live" {
			t.Fatalf("unexpected mode/status in backlinks/live request: %+v", taskReq)
		}
		orderBy, _ := taskReq["order_by"].([]any)
		if len(orderBy) != 1 || orderBy[0] != "domain_from_rank,desc" {
			t.Fatalf("order_by = %v, want [domain_from_rank,desc]", taskReq["order_by"])
		}
		rawFilters, _ := json.Marshal(taskReq["filters"])
		filtersStr := string(rawFilters)
		for _, wantClause := range []string{
			`["dofollow","=",true]`,
			`["is_lost","=",false]`,
			`["is_broken","=",false]`,
			`["domain_from","=","partner.example.org"]`,
		} {
			if !strings.Contains(filtersStr, wantClause) {
				t.Fatalf("backlinks/live filters missing %s: %s", wantClause, filtersStr)
			}
		}
		if strings.Contains(filtersStr, "backlink_spam_score") {
			t.Fatalf("--include-spam must disable backlink_spam_score pushdown, got: %s", filtersStr)
		}

		// JSON call with identical args hits 6h cache.
		jsonOut, jsonErr, err := runExtCLI(t, deps, append(append(listArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks list json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks list json", jsonOut, jsonErr)

		var page backlinks.BacklinksRowsPage
		if err := json.Unmarshal([]byte(jsonOut), &page); err != nil {
			t.Fatalf("unmarshal backlinks list json: %v (raw=%q)", err, jsonOut)
		}
		if page.Mode != "as_is" || page.Status != "live" || page.HideSpam || !page.CacheHit || len(page.Rows) != 3 {
			t.Fatalf("unexpected BacklinksRowsPage: %+v", page)
		}

		// Default list without --include-spam MUST push backlink_spam_score < 40 OR null.
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		defOut, defErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "list",
			"--project", projectID.String(),
			"example.com",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("default backlinks list failed: %v (stderr=%s)", err, defErr)
		}
		assertNoDocsFooterInOutput(t, "default backlinks list json", defOut, defErr)
		defCall := lastVendorCallForPath(t, vendor, "/v3/backlinks/backlinks/live")
		defTask := decodeVendorTaskReq(t, defCall.Body)
		defFilters, _ := json.Marshal(defTask["filters"])
		if !strings.Contains(string(defFilters), "backlink_spam_score") {
			t.Fatalf("default list must push backlink_spam_score anti-spam filter, got: %s", string(defFilters))
		}
	})

	t.Run("domains_text_json_changed_flags_and_subfolder_rejection", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))

		domArgs := []string{
			"backlinks", "domains",
			"--project", projectID.String(),
			"example.com",
			"--min-rank", "20",
			"--min-backlinks", "5",
			"--sort", "backlinks",
			"--order", "desc",
		}
		textOut, textErr, err := runExtCLI(t, deps, append(domArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks domains text failed: %v (stderr=%s)", err, textErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks domains text", textOut, textErr)
		for _, want := range []string{
			"DOMAIN", "RANK", "BACKLINKS", "REFERRING_PAGES", "SPAM", "BROKEN", "FIRST_SEEN",
			"docs.example.org", "news.example.net",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("backlinks domains text missing %q:\n%s", want, textOut)
			}
		}

		call := lastVendorCallForPath(t, vendor, "/v3/backlinks/referring_domains/live")
		taskReq := decodeVendorTaskReq(t, call.Body)
		filtersStr := marshalJSONNoHTML(t, taskReq["filters"])
		for _, wantClause := range []string{
			`["backlinks_spam_score","<=",40]`,
			`["rank",">=",20]`,
			`["backlinks",">=",5]`,
		} {
			if !strings.Contains(filtersStr, wantClause) {
				t.Fatalf("referring_domains/live filters missing %s: %s", wantClause, filtersStr)
			}
		}

		jsonOut, jsonErr, err := runExtCLI(t, deps, append(append(domArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks domains json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks domains json", jsonOut, jsonErr)

		var page backlinks.ReferringDomainsPage
		if err := json.Unmarshal([]byte(jsonOut), &page); err != nil {
			t.Fatalf("unmarshal referring domains json: %v (raw=%q)", err, jsonOut)
		}
		if !page.HideSpam || !page.CacheHit || len(page.Rows) != 2 {
			t.Fatalf("unexpected ReferringDomainsPage: %+v", page)
		}

		// Unset --min-rank / --min-backlinks with --include-spam MUST emit nil filters (0 condition slots consumed).
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
		_, noFilterErrOut, err := runExtCLI(t, deps, append([]string{
			"backlinks", "domains",
			"--project", projectID.String(),
			"example.com",
			"--include-spam",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("unfiltered backlinks domains failed: %v (stderr=%s)", err, noFilterErrOut)
		}
		unfilteredCall := lastVendorCallForPath(t, vendor, "/v3/backlinks/referring_domains/live")
		unfilteredTask := decodeVendorTaskReq(t, unfilteredCall.Body)
		if _, hasFilters := unfilteredTask["filters"]; hasFilters {
			t.Fatalf("unset --min-rank/--min-backlinks must not emit filters, got: %+v", unfilteredTask["filters"])
		}

		// Subfolder scope on domains MUST exit 2 with zero upstream calls.
		callsBefore := len(vendor.Calls())
		_, _, sfErr := runExtCLI(t, deps, append([]string{
			"backlinks", "domains",
			"--project", projectID.String(),
			"https://example.com/docs",
			"--scope", "subfolder",
		}, baseFlags...)...)
		if cli.ExitCode(sfErr) != 2 || !errors.Is(sfErr, domain.ErrValidation) {
			t.Fatalf("domains --scope subfolder exit = %d (err=%v), want 2 / ErrValidation", cli.ExitCode(sfErr), sfErr)
		}
		if len(vendor.Calls()) != callsBefore {
			t.Fatalf("domains --scope subfolder made %d upstream calls, want 0", len(vendor.Calls())-callsBefore)
		}
	})

	t.Run("pages_text_json_and_changed_flags", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-domain-pages-200"))

		pagesArgs := []string{
			"backlinks", "pages",
			"--project", projectID.String(),
			"example.com",
			"--min-backlinks", "2",
			"--sort", "backlinks",
		}
		textOut, textErr, err := runExtCLI(t, deps, append(pagesArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks pages text failed: %v (stderr=%s)", err, textErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks pages text", textOut, textErr)
		for _, want := range []string{
			"PAGE", "RANK", "BACKLINKS", "REFERRING_DOMAINS", "BROKEN",
			"https://example.com/docs/api", "520", "88",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("backlinks pages text missing %q:\n%s", want, textOut)
			}
		}

		call := lastVendorCallForPath(t, vendor, "/v3/backlinks/domain_pages_summary/live")
		taskReq := decodeVendorTaskReq(t, call.Body)
		filtersStr := marshalJSONNoHTML(t, taskReq["filters"])
		if !strings.Contains(filtersStr, `["backlinks",">=",2]`) {
			t.Fatalf("domain_pages_summary filters = %s, want [\"backlinks\",\">=\",2]", filtersStr)
		}

		jsonOut, jsonErr, err := runExtCLI(t, deps, append(append(pagesArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks pages json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks pages json", jsonOut, jsonErr)

		var page backlinks.TopPagesPage
		if err := json.Unmarshal([]byte(jsonOut), &page); err != nil {
			t.Fatalf("unmarshal backlinks pages json: %v (raw=%q)", err, jsonOut)
		}
		if !page.CacheHit || len(page.Rows) != 2 || page.Rows[0].URL != "https://example.com/docs/api" {
			t.Fatalf("unexpected TopPagesPage: %+v", page)
		}

		// Unset --min-backlinks MUST NOT emit any filter condition.
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-domain-pages-200"))
		_, noFilterErrOut, err := runExtCLI(t, deps, append([]string{
			"backlinks", "pages",
			"--project", projectID.String(),
			"example.com",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("unfiltered backlinks pages failed: %v (stderr=%s)", err, noFilterErrOut)
		}
		unfilteredCall := lastVendorCallForPath(t, vendor, "/v3/backlinks/domain_pages_summary/live")
		unfilteredTask := decodeVendorTaskReq(t, unfilteredCall.Body)
		if _, hasFilters := unfilteredTask["filters"]; hasFilters {
			t.Fatalf("unset --min-backlinks on pages must not emit filters, got: %+v", unfilteredTask["filters"])
		}
	})

	t.Run("history_upstream_and_zero_cost_snapshots_only_without_credentials", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))

		histArgs := []string{
			"backlinks", "history",
			"--project", projectID.String(),
			"example.com",
			"--from", "2026-01-01",
			"--to", "2026-01-31",
		}
		textOut, textErr, err := runExtCLI(t, deps, append(histArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks history text failed: %v (stderr=%s)", err, textErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks history text", textOut, textErr)
		for _, want := range []string{
			"DATE", "RANK", "BACKLINKS", "REFERRING_DOMAINS", "NEW_BL", "LOST_BL", "NEW_RD", "LOST_RD",
			"2026-10-01", "2026-11-01", "14550", "605",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("backlinks history text missing %q:\n%s", want, textOut)
			}
		}

		jsonOut, jsonErr, err := runExtCLI(t, deps, append(append(histArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks history json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks history json", jsonOut, jsonErr)

		var hist backlinks.BacklinksHistoryResult
		if err := json.Unmarshal([]byte(jsonOut), &hist); err != nil {
			t.Fatalf("unmarshal backlinks history json: %v (raw=%q)", err, jsonOut)
		}
		if hist.Target != "example.com" || hist.DateFrom != "2026-01-01" || hist.DateTo != "2026-01-31" || !hist.CacheHit || len(hist.Rows) != 2 {
			t.Fatalf("unexpected BacklinksHistoryResult: %+v", hist)
		}

		// --snapshots-only MUST succeed at $0 even when DataForSEO credentials are completely unset and daily budget is 0.
		t.Setenv("QUASARANK_DATAFORSEO_LOGIN", "")
		t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", "")
		t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", "")
		t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "0")

		callsBefore := len(vendor.Calls())
		ledgerBefore := countSQLiteSpendLedger(t, sqlitePath)

		snapTextOut, snapTextErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "history",
			"--project", projectID.String(),
			"example.com",
			"--snapshots-only",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks history --snapshots-only text failed: %v (stderr=%s)", err, snapTextErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks history --snapshots-only text", snapTextOut, snapTextErr)
		for _, want := range []string{
			"DATE", "RANK", "BACKLINKS", "REFERRING_DOMAINS", "NEW_BL", "LOST_BL", "NEW_RD", "LOST_RD",
			"68", "14820", "612", "310", "85", "24", "7",
		} {
			if !strings.Contains(snapTextOut, want) {
				t.Fatalf("backlinks history --snapshots-only text missing %q:\n%s", want, snapTextOut)
			}
		}

		snapJSONOut, snapJSONErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "history",
			"--project", projectID.String(),
			"example.com",
			"--snapshots-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("backlinks history --snapshots-only json failed: %v (stderr=%s)", err, snapJSONErr)
		}
		assertNoDocsFooterInOutput(t, "backlinks history --snapshots-only json", snapJSONOut, snapJSONErr)

		var snapHist backlinks.BacklinksHistoryResult
		if err := json.Unmarshal([]byte(snapJSONOut), &snapHist); err != nil {
			t.Fatalf("unmarshal snapshots-only json: %v (raw=%q)", err, snapJSONOut)
		}
		if snapHist.Target != "example.com" || snapHist.Scope != backlinks.ScopeSubdomains || len(snapHist.Rows) < 2 {
			t.Fatalf("unexpected snapshots-only history result: %+v", snapHist)
		}
		if len(vendor.Calls()) != callsBefore {
			t.Fatalf("--snapshots-only made %d upstream calls, want 0", len(vendor.Calls())-callsBefore)
		}
		if ledgerAfter := countSQLiteSpendLedger(t, sqlitePath); ledgerAfter != ledgerBefore {
			t.Fatalf("--snapshots-only wrote %d spend ledger rows, want 0", ledgerAfter-ledgerBefore)
		}
	})

	t.Run("help_pages_carry_docs_footer", func(t *testing.T) {
		docsHub := "https://" + "quasarank" + ".com/docs"
		for _, helpArgs := range [][]string{
			{"backlinks", "--help"},
			{"backlinks", "summary", "--help"},
			{"backlinks", "list", "--help"},
			{"backlinks", "domains", "--help"},
			{"backlinks", "pages", "--help"},
			{"backlinks", "history", "--help"},
		} {
			helpOut, _, hErr := runExtCLI(t, cli.Deps{}, helpArgs...)
			if hErr != nil {
				t.Fatalf("%v failed: %v", helpArgs, hErr)
			}
			if !strings.Contains(helpOut, docsHub) {
				t.Fatalf("%v missing docs footer %q:\n%s", helpArgs, docsHub, helpOut)
			}
		}
	})

	vendor.AssertPositiveCallBudget(t, 2)
}

func TestCLIBacklinks_SnapshotsOnlyAscendingOrderAndDateFilter(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}
	projectID := seedCLIBacklinksProject(t, baseFlags)

	// Seed 3 multi-day snapshots directly into SQLite (DataForSEO credentials remain unset).
	seedCfg := config.DefaultConfig()
	seedCfg.DataDir = t.TempDir()
	seedCfg.DBProvider = config.DBProviderSQLite
	seedCfg.SQLitePath = sqlitePath
	bundle, err := db.Open(context.Background(), seedCfg, 0)
	if err != nil {
		t.Fatalf("db.Open seed snapshots: %v", err)
	}
	intPtr := func(v int) *int { return &v }
	int64Ptr := func(v int64) *int64 { return &v }
	seeds := []backlinks.BacklinkSnapshot{
		{
			ID:                   uuid.New(),
			ProjectID:            projectID,
			Domain:               "example.com",
			Rank:                 intPtr(60),
			Backlinks:            int64Ptr(2000),
			ReferringDomains:     int64Ptr(200),
			BrokenBacklinks:      int64Ptr(5),
			NewBacklinks:         int64Ptr(40),
			LostBacklinks:        int64Ptr(10),
			NewReferringDomains:  int64Ptr(6),
			LostReferringDomains: int64Ptr(2),
			CapturedAt:           time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC),
		},
		{
			ID:                   uuid.New(),
			ProjectID:            projectID,
			Domain:               "example.com",
			Rank:                 intPtr(70),
			Backlinks:            int64Ptr(3000),
			ReferringDomains:     int64Ptr(300),
			BrokenBacklinks:      int64Ptr(7),
			NewBacklinks:         int64Ptr(50),
			LostBacklinks:        int64Ptr(12),
			NewReferringDomains:  int64Ptr(8),
			LostReferringDomains: int64Ptr(3),
			CapturedAt:           time.Date(2026, 1, 30, 12, 0, 0, 0, time.UTC),
		},
		{
			ID:                   uuid.New(),
			ProjectID:            projectID,
			Domain:               "example.com",
			Rank:                 intPtr(50),
			Backlinks:            int64Ptr(1000),
			ReferringDomains:     int64Ptr(100),
			BrokenBacklinks:      int64Ptr(3),
			NewBacklinks:         int64Ptr(30),
			LostBacklinks:        int64Ptr(8),
			NewReferringDomains:  int64Ptr(4),
			LostReferringDomains: int64Ptr(1),
			CapturedAt:           time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC),
		},
	}
	for _, snap := range seeds {
		if _, err := bundle.BacklinkSnapshots.Insert(context.Background(), snap); err != nil {
			bundle.Close()
			t.Fatalf("insert snapshot %s: %v", snap.CapturedAt, err)
		}
	}
	bundle.Close()

	// 1. Unfiltered --snapshots-only JSON must be sorted ascending by date (matching GetHistory).
	jsonOut, jsonErr, err := runExtCLI(t, cli.Deps{}, append([]string{
		"backlinks", "history",
		"--project", projectID.String(),
		"example.com",
		"--snapshots-only",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("snapshots-only json failed: %v (stderr=%s)", err, jsonErr)
	}
	assertNoDocsFooterInOutput(t, "snapshots-only ascending json", jsonOut, jsonErr)

	var hist backlinks.BacklinksHistoryResult
	if err := json.Unmarshal([]byte(jsonOut), &hist); err != nil {
		t.Fatalf("unmarshal snapshots-only json: %v (raw=%q)", err, jsonOut)
	}
	if len(hist.Rows) != 3 {
		t.Fatalf("snapshots-only row count = %d, want 3 (rows=%+v)", len(hist.Rows), hist.Rows)
	}
	wantDates := []string{"2026-01-10", "2026-01-20", "2026-01-30"}
	wantRanks := []int{50, 60, 70}
	for i := range wantDates {
		if hist.Rows[i].Date != wantDates[i] || hist.Rows[i].Rank == nil || *hist.Rows[i].Rank != wantRanks[i] {
			t.Fatalf("row[%d] = {date:%q rank:%v}, want {date:%q rank:%d} (all=%+v)",
				i, hist.Rows[i].Date, hist.Rows[i].Rank, wantDates[i], wantRanks[i], hist.Rows)
		}
	}

	// 2. Text output must render dates in ascending chronological order as well.
	textOut, textErr, err := runExtCLI(t, cli.Deps{}, append([]string{
		"backlinks", "history",
		"--project", projectID.String(),
		"example.com",
		"--snapshots-only",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("snapshots-only text failed: %v (stderr=%s)", err, textErr)
	}
	assertNoDocsFooterInOutput(t, "snapshots-only ascending text", textOut, textErr)
	idx10 := strings.Index(textOut, "2026-01-10")
	idx20 := strings.Index(textOut, "2026-01-20")
	idx30 := strings.Index(textOut, "2026-01-30")
	if idx10 < 0 || idx20 < 0 || idx30 < 0 || !(idx10 < idx20 && idx20 < idx30) {
		t.Fatalf("snapshots-only text dates not in ascending order (idx10=%d idx20=%d idx30=%d):\n%s", idx10, idx20, idx30, textOut)
	}

	// 3. --from and --to filter inclusively while preserving ascending order.
	boundedOut, boundedErr, err := runExtCLI(t, cli.Deps{}, append([]string{
		"backlinks", "history",
		"--project", projectID.String(),
		"example.com",
		"--snapshots-only",
		"--from", "2026-01-15",
		"--to", "2026-01-30",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("snapshots-only bounded json failed: %v (stderr=%s)", err, boundedErr)
	}
	var bounded backlinks.BacklinksHistoryResult
	if err := json.Unmarshal([]byte(boundedOut), &bounded); err != nil {
		t.Fatalf("unmarshal bounded snapshots-only json: %v (raw=%q)", err, boundedOut)
	}
	if bounded.DateFrom != "2026-01-15" || bounded.DateTo != "2026-01-30" || len(bounded.Rows) != 2 {
		t.Fatalf("unexpected bounded snapshots-only result: %+v", bounded)
	}
	if bounded.Rows[0].Date != "2026-01-20" || bounded.Rows[1].Date != "2026-01-30" {
		t.Fatalf("bounded rows = %+v, want [2026-01-20, 2026-01-30]", bounded.Rows)
	}

	// 4. Inverted --from > --to exits 2.
	_, _, invErr := runExtCLI(t, cli.Deps{}, append([]string{
		"backlinks", "history",
		"--project", projectID.String(),
		"example.com",
		"--snapshots-only",
		"--from", "2026-01-30",
		"--to", "2026-01-10",
	}, baseFlags...)...)
	if cli.ExitCode(invErr) != 2 || !errors.Is(invErr, domain.ErrValidation) {
		t.Fatalf("inverted --from/--to exit=%d err=%v, want 2 / ErrValidation", cli.ExitCode(invErr), invErr)
	}
}

func TestCLIBacklinks_CostControlsAndExitCodes(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	vendor := dummyvendor.New(t)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliBacklinksDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliBacklinksDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", vendor.URL())

	deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}
	projectID := seedCLIBacklinksProject(t, baseFlags)

	t.Run("estimate_only_exits_0_with_zero_calls_and_zero_spend", func(t *testing.T) {
		textOut, textErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "summary",
			"--project", projectID.String(),
			"example.com",
			"--estimate-only",
		}, baseFlags...)...)
		if err != nil || cli.ExitCode(err) != 0 {
			t.Fatalf("summary --estimate-only text err=%v exit=%d (stderr=%s), want exit 0", err, cli.ExitCode(err), textErr)
		}
		assertNoDocsFooterInOutput(t, "summary --estimate-only text", textOut, textErr)
		if !strings.Contains(textOut, "ESTIMATE_ONLY:") || !strings.Contains(textOut, "ESTIMATED_USD:") {
			t.Fatalf("unexpected text estimate output:\n%s", textOut)
		}

		jsonOut, jsonErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "list",
			"--project", projectID.String(),
			"example.com",
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil || cli.ExitCode(err) != 0 {
			t.Fatalf("list --estimate-only json err=%v exit=%d (stderr=%s), want exit 0", err, cli.ExitCode(err), jsonErr)
		}
		assertNoDocsFooterInOutput(t, "list --estimate-only json", jsonOut, jsonErr)

		var est external.CostEstimateReport
		if err := json.Unmarshal([]byte(jsonOut), &est); err != nil {
			t.Fatalf("unmarshal estimate json: %v (raw=%q)", err, jsonOut)
		}
		if est.Operation != string(external.OperationBacklinksRows) || est.EstimatedUSD <= 0 {
			t.Fatalf("unexpected estimate report: %+v", est)
		}
		if len(vendor.Calls()) != 0 {
			t.Fatalf("--estimate-only made %d upstream calls, want 0", len(vendor.Calls()))
		}
		if countSQLiteSpendLedger(t, sqlitePath) != 0 {
			t.Fatalf("--estimate-only wrote spend ledger rows, want 0")
		}
	})

	t.Run("max_cost_usd_exceeded_exits_4", func(t *testing.T) {
		_, _, err := runExtCLI(t, deps, append([]string{
			"backlinks", "summary",
			"--project", projectID.String(),
			"example.com",
			"--max-cost-usd", "0.001",
		}, baseFlags...)...)
		if cli.ExitCode(err) != 4 || !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("--max-cost-usd 0.001 exit=%d err=%v, want 4 / ErrBudgetExceeded", cli.ExitCode(err), err)
		}
		if len(vendor.Calls()) != 0 {
			t.Fatalf("budget-rejected command made %d upstream calls, want 0", len(vendor.Calls()))
		}
		if countSQLiteSpendLedger(t, sqlitePath) != 0 {
			t.Fatalf("budget-rejected command wrote spend ledger rows, want 0")
		}
	})

	t.Run("validation_errors_exit_2", func(t *testing.T) {
		cases := []struct {
			name       string
			args       []string
			wantSubstr string
		}{
			{"missing project flag", []string{"backlinks", "summary", "example.com"}, `required flag(s) "project"`},
			{"invalid project uuid", []string{"backlinks", "summary", "--project", "not-a-uuid", "example.com"}, "invalid project"},
			{"invalid scope", []string{"backlinks", "summary", "--project", projectID.String(), "example.com", "--scope", "invalid_scope"}, "unsupported scope"},
			{"exact_url with query", []string{"backlinks", "summary", "--project", projectID.String(), "https://example.com/pricing?utm=1", "--scope", "exact_url"}, "query string"},
			{"exact_url with fragment", []string{"backlinks", "list", "--project", projectID.String(), "https://example.com/pricing#faq", "--scope", "exact_url"}, "query string"},
			{"domains subfolder rejected", []string{"backlinks", "domains", "--project", projectID.String(), "https://example.com/docs", "--scope", "subfolder"}, "subfolder"},
			{"history exact_url rejected", []string{"backlinks", "history", "--project", projectID.String(), "https://example.com/docs", "--scope", "exact_url"}, "subdomains and domain"},
			{"history snapshots-only subfolder rejected", []string{"backlinks", "history", "--project", projectID.String(), "https://example.com/docs", "--scope", "subfolder", "--snapshots-only"}, "subdomains and domain"},
			{"list page 0 rejected", []string{"backlinks", "list", "--project", projectID.String(), "example.com", "--page", "0"}, "--page"},
			{"list invalid page-size rejected", []string{"backlinks", "list", "--project", projectID.String(), "example.com", "--page-size", "25"}, "--page-size"},
			{"negative max-cost-usd rejected", []string{"backlinks", "pages", "--project", projectID.String(), "example.com", "--max-cost-usd", "-0.5"}, "--max-cost-usd"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := runExtCLI(t, deps, append(tc.args, baseFlags...)...)
				if err == nil || cli.ExitCode(err) != 2 {
					t.Fatalf("%s exit = %d (err=%v), want 2", tc.name, cli.ExitCode(err), err)
				}
				if strings.Contains(err.Error(), "unknown command") || !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("%s error = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
				}
			})
		}
		if len(vendor.Calls()) != 0 {
			t.Fatalf("validation errors made %d upstream calls, want 0", len(vendor.Calls()))
		}
	})

	t.Run("snapshots_only_estimate_only_validates_project_and_estimates_zero", func(t *testing.T) {
		// Valid active project exits 0 with a $0 estimate and zero upstream/ledger activity.
		jsonOut, jsonErr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "history",
			"--project", projectID.String(),
			"example.com",
			"--snapshots-only",
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil || cli.ExitCode(err) != 0 {
			t.Fatalf("snapshots-only --estimate-only valid project err=%v exit=%d (stderr=%s), want exit 0", err, cli.ExitCode(err), jsonErr)
		}
		assertNoDocsFooterInOutput(t, "snapshots-only --estimate-only json", jsonOut, jsonErr)

		var est external.CostEstimateReport
		if err := json.Unmarshal([]byte(jsonOut), &est); err != nil {
			t.Fatalf("unmarshal snapshots-only estimate json: %v (raw=%q)", err, jsonOut)
		}
		if est.Operation != "backlinks.snapshots" || est.EstimatedUSD != 0 {
			t.Fatalf("snapshots-only estimate = %+v, want operation=backlinks.snapshots estimated_usd=0", est)
		}

		// Unknown project UUID MUST exit 3 (domain.ErrNotFound), never 0.
		unknownID := uuid.New().String()
		_, _, unknownErr := runExtCLI(t, deps, append([]string{
			"backlinks", "history",
			"--project", unknownID,
			"example.com",
			"--snapshots-only",
			"--estimate-only",
		}, baseFlags...)...)
		if cli.ExitCode(unknownErr) != 3 || !errors.Is(unknownErr, domain.ErrNotFound) {
			t.Fatalf("snapshots-only --estimate-only unknown project exit=%d err=%v, want 3 / ErrNotFound", cli.ExitCode(unknownErr), unknownErr)
		}

		if len(vendor.Calls()) != 0 {
			t.Fatalf("snapshots-only --estimate-only made %d upstream calls, want 0", len(vendor.Calls()))
		}
		if countSQLiteSpendLedger(t, sqlitePath) != 0 {
			t.Fatalf("snapshots-only --estimate-only wrote spend ledger rows, want 0")
		}
	})

	t.Run("unknown_project_uuid_exits_3", func(t *testing.T) {
		unknownID := uuid.New().String()
		_, _, err := runExtCLI(t, deps, append([]string{
			"backlinks", "summary",
			"--project", unknownID,
			"example.com",
		}, baseFlags...)...)
		if cli.ExitCode(err) != 3 || !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown project exit = %d (err=%v), want 3 / ErrNotFound", cli.ExitCode(err), err)
		}
		if len(vendor.Calls()) != 0 {
			t.Fatalf("unknown project made %d upstream calls, want 0", len(vendor.Calls()))
		}
	})

	t.Run("upstream_503_exits_3_without_leaking_credentials", func(t *testing.T) {
		b64Pair := base64.StdEncoding.EncodeToString([]byte(cliBacklinksDFSLogin + ":" + cliBacklinksDFSPassword))
		// DataForSEOClient retries 5xx up to 2 times (3 total attempts).
		for i := range 3 {
			vendor.Enqueue(mustCLIInlineCassette(
				t,
				fmt.Sprintf("backlinks-domains-503-%d", i),
				"/v3/backlinks/referring_domains/live",
				http.StatusServiceUnavailable,
				map[string]any{
					"status_code":    50300,
					"status_message": "backend down login=" + cliBacklinksDFSLogin + " pass=" + cliBacklinksDFSPassword + " b64=" + b64Pair,
				},
			))
		}

		stdout, stderr, err := runExtCLI(t, deps, append([]string{
			"backlinks", "domains",
			"--project", projectID.String(),
			"example.com",
		}, baseFlags...)...)
		if cli.ExitCode(err) != 3 || !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("upstream 503 exit = %d (err=%v), want 3 / ErrExternalUnavailable", cli.ExitCode(err), err)
		}
		combined := stdout + stderr + err.Error()
		for _, secret := range []string{cliBacklinksDFSLogin, cliBacklinksDFSPassword, b64Pair} {
			if strings.Contains(combined, secret) {
				t.Fatalf("upstream 503 leaked credential %q in output/error: %s", secret, combined)
			}
		}
	})

	vendor.AssertPositiveCallBudget(t, 0)
}

func TestCLIWebAndMCPStdio_BacklinksWiredEndToEnd(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	vendor := dummyvendor.New(t)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliBacklinksDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliBacklinksDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", vendor.URL())

	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}
	projectID := seedCLIBacklinksProject(t, baseFlags)

	// 1. Start `quasarank web --port 0 --no-open` with loopback ExternalNetGuard.
	webSrv := startBacklinksWebServer(t, baseFlags...)
	httpClient := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	sess := exchangeBootstrapCookie(t, httpClient, webSrv.launchURL)

	// Confirm GET /api/v1/projects/{id}/backlinks/snapshots returns 200.
	snapReq, err := http.NewRequest(http.MethodGet, webSrv.baseURL+"/api/v1/projects/"+projectID.String()+"/backlinks/snapshots", nil)
	if err != nil {
		t.Fatalf("new snapshots request: %v", err)
	}
	snapReq.AddCookie(sess)
	snapResp, err := httpClient.Do(snapReq)
	if err != nil {
		t.Fatalf("GET snapshots: %v", err)
	}
	snapBody, _ := io.ReadAll(snapResp.Body)
	_ = snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/projects/%s/backlinks/snapshots status = %d, want 200 (body=%s)", projectID, snapResp.StatusCode, string(snapBody))
	}
	var snapList struct {
		Snapshots []backlinks.BacklinkSnapshot `json:"snapshots"`
	}
	if err := json.Unmarshal(snapBody, &snapList); err != nil {
		t.Fatalf("unmarshal snapshots response: %v (raw=%s)", err, string(snapBody))
	}

	// Confirm /mcp advertises get_backlinks_overview & get_backlinks_profile and executes get_backlinks_profile live.
	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer mcpCancel()
	httpMCPClient := mcp.NewClient(&mcp.Implementation{Name: "web-backlinks-test", Version: "1"}, nil)
	httpMCPSession, err := httpMCPClient.Connect(mcpCtx, &mcp.StreamableClientTransport{
		Endpoint:   webSrv.baseURL + httpserver.MCPPath,
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("connect /mcp: %v", err)
	}
	httpTools, err := httpMCPSession.ListTools(mcpCtx, nil)
	if err != nil {
		t.Fatalf("/mcp tools/list: %v", err)
	}
	httpToolNames := make(map[string]bool, len(httpTools.Tools))
	for _, tool := range httpTools.Tools {
		httpToolNames[tool.Name] = true
	}
	for _, want := range []string{"get_backlinks_overview", "get_backlinks_profile"} {
		if !httpToolNames[want] {
			t.Fatalf("/mcp tools/list missing %q (got %v)", want, httpToolNames)
		}
	}

	vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
	profRes, err := httpMCPSession.CallTool(mcpCtx, &mcp.CallToolParams{
		Name: "get_backlinks_profile",
		Arguments: map[string]any{
			"projectId": projectID.String(),
			"target":    "example.com",
		},
	})
	if err != nil {
		t.Fatalf("/mcp get_backlinks_profile: %v", err)
	}
	if profRes.IsError {
		t.Fatalf("/mcp get_backlinks_profile returned IsError: %+v", profRes.StructuredContent)
	}
	_ = httpMCPSession.Close()
	webSrv.stop()

	// 2. Verify `quasarank mcp --stdio` wires backlinksSvc and executes get_backlinks_overview live.
	var stdioErr mcptest.LockedBuffer
	stdioSrv := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
		cmd := cli.NewRootCmd(cli.Deps{
			Version:            "dev",
			In:                 stdin,
			Out:                stdout,
			ErrOut:             &stdioErr,
			AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
			ExternalNetGuard:   netguard.NewTestClientAllowLoopback(),
			LighthouseLookPath: noLighthouseLookPath,
		})
		cmd.SetArgs(append([]string{"mcp", "--stdio"}, baseFlags...))
		return cmd.ExecuteContext(context.Background())
	})

	stdioCtx, stdioCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer stdioCancel()
	stdioSession, err := stdioSrv.Connect(stdioCtx, mcp.NewClient(&mcp.Implementation{Name: "stdio-backlinks-test", Version: "1"}, nil))
	if err != nil {
		stdioSrv.CloseStdin()
		t.Fatalf("stdio mcp initialize: %v (stderr=%s)", err, stdioErr.String())
	}

	stdioTools, err := stdioSession.ListTools(stdioCtx, nil)
	if err != nil {
		t.Fatalf("stdio tools/list: %v", err)
	}
	stdioToolNames := make(map[string]bool, len(stdioTools.Tools))
	for _, tool := range stdioTools.Tools {
		stdioToolNames[tool.Name] = true
	}
	for _, want := range []string{"create_project", "list_projects", "get_backlinks_overview", "get_backlinks_profile"} {
		if !stdioToolNames[want] {
			t.Fatalf("stdio tools/list missing %q (got %v)", want, stdioToolNames)
		}
	}

	vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
	vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
	vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
	ovRes, err := stdioSession.CallTool(stdioCtx, &mcp.CallToolParams{
		Name: "get_backlinks_overview",
		Arguments: map[string]any{
			"projectId": projectID.String(),
			"target":    "example.com",
		},
	})
	if err != nil {
		t.Fatalf("stdio get_backlinks_overview: %v", err)
	}
	if ovRes.IsError {
		t.Fatalf("stdio get_backlinks_overview returned IsError: %+v", ovRes.StructuredContent)
	}
	var ovOut struct {
		Target           string `json:"target"`
		Scope            string `json:"scope"`
		ReferringDomains *struct {
			Rows []map[string]any `json:"rows"`
		} `json:"referringDomains"`
	}
	remarshalInto(t, ovRes.StructuredContent, &ovOut)
	if ovOut.Target != "example.com" || ovOut.Scope != "subdomains" || ovOut.ReferringDomains == nil || len(ovOut.ReferringDomains.Rows) != 2 {
		t.Fatalf("unexpected stdio get_backlinks_overview structuredContent: %+v", ovOut)
	}

	stdioSrv.CloseStdin()
	if runErr := stdioSrv.Wait(10 * time.Second); errors.Is(runErr, mcptest.ErrStillRunning) {
		t.Fatal("mcp --stdio did not exit after stdin EOF")
	} else if runErr != nil {
		t.Fatalf("mcp --stdio exited with error: %v (stderr=%s)", runErr, stdioErr.String())
	}
	_ = stdioSession.Close()

	for i, line := range strings.Split(strings.TrimSuffix(stdioSrv.Stdout.String(), "\n"), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
			t.Fatalf("stdio stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
		}
	}

	vendor.AssertPositiveCallBudget(t, 1)
}
