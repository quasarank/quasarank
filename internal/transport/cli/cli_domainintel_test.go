package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	cliDomainDFSLogin    = "cli-di-user@example.com"
	cliDomainDFSPassword = "cli-di-secret-password-887766"
)

func isolateDomainCLIEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir isolated dataDir: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "xdg-cache"))
	t.Setenv("QUASARANK_DATA_DIR", dataDir)
	for _, k := range []string{
		"QUASARANK_CACHE_DIR",
		"QUASARANK_ENV_FILE",
		"QUASARANK_DB_PROVIDER",
		"QUASARANK_SQLITE_PATH",
		"QUASARANK_DATABASE_URL",
		"QUASARANK_MASTER_KEY",
		"QUASARANK_HOST",
		"QUASARANK_PORT",
		"QUASARANK_FORMAT",
		"QUASARANK_BOOTSTRAP_TOKEN",
		"QUASARANK_MCP_BEARER_TOKEN",
		"QUASARANK_OUTBOUND_EGRESS_MODE",
		"QUASARANK_DATAFORSEO_LOGIN",
		"QUASARANK_DATAFORSEO_PASSWORD",
		"QUASARANK_DATAFORSEO_BASE_URL",
		"QUASARANK_OPENROUTER_API_KEY",
		"QUASARANK_OPENROUTER_BASE_URL",
		"QUASARANK_OPENROUTER_MODEL",
		"QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT",
		"QUASARANK_BUDGET_DAILY_USD_LIMIT",
	} {
		t.Setenv(k, "")
	}
	return dataDir
}

func runDomainCLI(t *testing.T, deps Deps, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	deps.Out = &out
	deps.ErrOut = &errOut
	if deps.Version == "" {
		deps.Version = "dev"
	}
	cmd := NewRootCmd(deps)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func seedDomainCLIProject(t *testing.T, baseFlags []string) uuid.UUID {
	t.Helper()
	args := append([]string{
		"project", "create",
		"--name", "Domain Intel CLI Project",
		"--domain", "example.com",
		"--format", "json",
	}, baseFlags...)
	stdout, stderr, err := runDomainCLI(t, Deps{}, args...)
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

func countDomainSQLiteSpendLedger(t *testing.T, sqlitePath string) int {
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

func decodeDomainVendorTaskReq(t *testing.T, body []byte) map[string]any {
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

func lastDomainVendorCallForPath(t *testing.T, vendor *dummyvendor.Server, path string) dummyvendor.Call {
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

func assertDomainNoDocsFooter(t *testing.T, label, stdout, stderr string) {
	t.Helper()
	site := "quasarank" + ".com"
	if strings.Contains(stdout, site) || strings.Contains(stderr, site) {
		t.Fatalf("%s output must not contain docs footer (stdout=%q stderr=%q)", label, stdout, stderr)
	}
}

func TestCLIDomain_AllFourSubcommands_TextJSONAndCostControls(t *testing.T) {
	isolateDomainCLIEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	cacheDir := t.TempDir()
	vendor := dummyvendor.New(t)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliDomainDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliDomainDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", vendor.URL())

	deps := Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath, "--cache-dir", cacheDir}
	projectID := seedDomainCLIProject(t, baseFlags)

	t.Run("overview_text_domain_wide_label_and_json", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))

		textOut, textErr, err := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", projectID.String(),
			"example.com/blog",
			"--scope", "subfolder",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("domain overview text failed: %v (stderr=%s)", err, textErr)
		}
		assertDomainNoDocsFooter(t, "domain overview text", textOut, textErr)
		for _, want := range []string{
			"[domain-wide]",
			"DOMAIN", "SCOPE", "DOMAIN_WIDE", "ORGANIC_TRAFFIC", "ORGANIC_KEYWORDS", "FETCHED_AT",
			"example.com", "subfolder", "28501", "1420",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("domain overview text missing %q:\n%s", want, textOut)
			}
		}

		// Second call with --format json hits the 12h cache at 0 upstream calls.
		jsonOut, jsonErr, err := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", projectID.String(),
			"example.com/blog",
			"--scope", "subfolder",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("domain overview json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertDomainNoDocsFooter(t, "domain overview json", jsonOut, jsonErr)

		var ov domainintel.DomainOverviewResult
		if err := json.Unmarshal([]byte(jsonOut), &ov); err != nil {
			t.Fatalf("unmarshal domain overview json: %v (raw=%q)", err, jsonOut)
		}
		if ov.Domain != "example.com" || ov.DisplayTarget != "example.com/blog" || ov.Scope != domainintel.ScopeSubfolder || !ov.DomainWide || !ov.CacheHit {
			t.Fatalf("unexpected overview json: %+v", ov)
		}
		if ov.OrganicTraffic == nil || *ov.OrganicTraffic != 28501 || ov.OrganicKeywords == nil || *ov.OrganicKeywords != 1420 {
			t.Fatalf("unexpected overview metrics: %+v", ov)
		}

		// Subdomains scope shares the cache and omits the [domain-wide] label.
		subOut, subErr, err := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", projectID.String(),
			"example.com",
			"--scope", "subdomains",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("domain overview subdomains text failed: %v (stderr=%s)", err, subErr)
		}
		if strings.Contains(subOut, "[domain-wide]") {
			t.Fatalf("subdomains scope overview text must not print [domain-wide]:\n%s", subOut)
		}
	})

	t.Run("ranked_text_json_filters_and_wire_payload", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))

		rankedArgs := []string{
			"domain", "ranked",
			"--project", projectID.String(),
			"example.com",
			"--item-type", "organic",
			"--item-type", "featured_snippet",
			"--include", "saas",
			"--min-vol", "100",
			"--max-rank", "20",
			"--sort", "rank",
			"--order", "asc",
			"--page", "1",
			"--page-size", "50",
		}
		textOut, textErr, err := runDomainCLI(t, deps, append(rankedArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("domain ranked text failed: %v (stderr=%s)", err, textErr)
		}
		assertDomainNoDocsFooter(t, "domain ranked text", textOut, textErr)
		for _, want := range []string{
			"RANK", "KEYWORD", "VOLUME", "KD", "CPC", "TRAFFIC", "URL",
			"b2b saas analytics platform", "4400", "58", "14.50", "https://example.com/pricing",
			"b2b seo strategy guide", "https://example.com/blog/b2b-seo",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("domain ranked text missing %q:\n%s", want, textOut)
			}
		}

		call := lastDomainVendorCallForPath(t, vendor, "/v3/dataforseo_labs/google/ranked_keywords/live")
		taskReq := decodeDomainVendorTaskReq(t, call.Body)
		itemTypes, _ := taskReq["item_types"].([]any)
		if len(itemTypes) != 2 || itemTypes[0] != "organic" || itemTypes[1] != "featured_snippet" {
			t.Fatalf("ranked_keywords item_types = %v, want [organic featured_snippet]", taskReq["item_types"])
		}
		orderBy, _ := taskReq["order_by"].([]any)
		if len(orderBy) != 1 || orderBy[0] != "ranked_serp_element.serp_item.rank_absolute,asc" {
			t.Fatalf("ranked_keywords order_by = %v, want rank_absolute,asc", taskReq["order_by"])
		}
		var filterBuf bytes.Buffer
		enc := json.NewEncoder(&filterBuf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(taskReq["filters"])
		filtersStr := filterBuf.String()
		for _, wantClause := range []string{
			`["keyword_data.keyword","ilike","%saas%"]`,
			`["keyword_data.keyword_info.search_volume",">=",100]`,
			`["ranked_serp_element.serp_item.rank_absolute","<=",20]`,
		} {
			if !strings.Contains(filtersStr, wantClause) {
				t.Fatalf("ranked_keywords filters missing %s: %s", wantClause, filtersStr)
			}
		}

		jsonOut, jsonErr, err := runDomainCLI(t, deps, append(append(rankedArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("domain ranked json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertDomainNoDocsFooter(t, "domain ranked json", jsonOut, jsonErr)

		var page domainintel.RankedKeywordsPage
		if err := json.Unmarshal([]byte(jsonOut), &page); err != nil {
			t.Fatalf("unmarshal domain ranked json: %v (raw=%q)", err, jsonOut)
		}
		if page.Domain != "example.com" || page.Page != 1 || page.PageSize != 50 || !page.CacheHit || len(page.Keywords) != 2 {
			t.Fatalf("unexpected RankedKeywordsPage: %+v", page)
		}
	})

	t.Run("pages_text_json_and_filters", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-relevant-pages-200"))

		pagesArgs := []string{
			"domain", "pages",
			"--project", projectID.String(),
			"example.com",
			"--min-traffic", "10",
			"--sort", "traffic",
			"--order", "desc",
		}
		textOut, textErr, err := runDomainCLI(t, deps, append(pagesArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("domain pages text failed: %v (stderr=%s)", err, textErr)
		}
		assertDomainNoDocsFooter(t, "domain pages text", textOut, textErr)
		for _, want := range []string{
			"PAGE", "TRAFFIC", "KEYWORDS",
			"https://example.com/pricing", "2451", "43",
			"https://example.com/blog/b2b-seo", "1180", "30",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("domain pages text missing %q:\n%s", want, textOut)
			}
		}

		jsonOut, jsonErr, err := runDomainCLI(t, deps, append(append(pagesArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("domain pages json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertDomainNoDocsFooter(t, "domain pages json", jsonOut, jsonErr)

		var page domainintel.RelevantPagesPage
		if err := json.Unmarshal([]byte(jsonOut), &page); err != nil {
			t.Fatalf("unmarshal domain pages json: %v (raw=%q)", err, jsonOut)
		}
		if page.Domain != "example.com" || page.Page != 1 || page.PageSize != 50 || !page.CacheHit || len(page.Pages) != 2 {
			t.Fatalf("unexpected RelevantPagesPage: %+v", page)
		}
	})

	t.Run("competitors_text_json_and_exclude_domains", func(t *testing.T) {
		vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-serp-competitors-200"))

		compArgs := []string{
			"domain", "competitors",
			"--project", projectID.String(),
			"b2b crm", "saas analytics",
			"--exclude-domain", "example.com",
			"--no-subdomains",
			"--sort", "visibility",
			"--limit", "50",
			"--offset", "0",
		}
		textOut, textErr, err := runDomainCLI(t, deps, append(compArgs, baseFlags...)...)
		if err != nil {
			t.Fatalf("domain competitors text failed: %v (stderr=%s)", err, textErr)
		}
		assertDomainNoDocsFooter(t, "domain competitors text", textOut, textErr)
		for _, want := range []string{
			"DOMAIN", "KEYWORDS", "AVG_POS", "MEDIAN_POS", "VISIBILITY", "ETV",
			"alpha.example.org", "beta.example.net", "2.40", "0.64",
		} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("domain competitors text missing %q:\n%s", want, textOut)
			}
		}
		if strings.Contains(textOut, "docs.example.com") {
			t.Fatalf("domain competitors text must exclude docs.example.com:\n%s", textOut)
		}

		call := lastDomainVendorCallForPath(t, vendor, "/v3/dataforseo_labs/google/serp_competitors/live")
		taskReq := decodeDomainVendorTaskReq(t, call.Body)
		if incSub, ok := taskReq["include_subdomains"].(bool); !ok || incSub {
			t.Fatalf("--no-subdomains must send include_subdomains=false, got %v", taskReq["include_subdomains"])
		}

		jsonOut, jsonErr, err := runDomainCLI(t, deps, append(append(compArgs, "--format", "json"), baseFlags...)...)
		if err != nil {
			t.Fatalf("domain competitors json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertDomainNoDocsFooter(t, "domain competitors json", jsonOut, jsonErr)

		var res domainintel.SerpCompetitorsResult
		if err := json.Unmarshal([]byte(jsonOut), &res); err != nil {
			t.Fatalf("unmarshal domain competitors json: %v (raw=%q)", err, jsonOut)
		}
		if !res.CacheHit || len(res.Competitors) != 2 || res.Competitors[0].Domain != "alpha.example.org" {
			t.Fatalf("unexpected SerpCompetitorsResult: %+v", res)
		}
	})

	t.Run("cost_controls_exit_codes_and_help_footers", func(t *testing.T) {
		callsBefore := len(vendor.Calls())
		ledgerBefore := countDomainSQLiteSpendLedger(t, sqlitePath)

		// 1. --estimate-only exits 0 with 0 upstream calls and 0 ledger writes.
		estText, estTextErr, err := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", projectID.String(),
			"fresh.example.org",
			"--estimate-only",
		}, baseFlags...)...)
		if err != nil || ExitCode(err) != 0 {
			t.Fatalf("overview --estimate-only text err=%v exit=%d (stderr=%s), want 0", err, ExitCode(err), estTextErr)
		}
		if !strings.Contains(estText, "ESTIMATE_ONLY:") || !strings.Contains(estText, "ESTIMATED_USD:") {
			t.Fatalf("unexpected estimate text output:\n%s", estText)
		}

		estJSON, estJSONErr, err := runDomainCLI(t, deps, append([]string{
			"domain", "ranked",
			"--project", projectID.String(),
			"fresh.example.org",
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil || ExitCode(err) != 0 {
			t.Fatalf("ranked --estimate-only json err=%v exit=%d (stderr=%s), want 0", err, ExitCode(err), estJSONErr)
		}
		var est external.CostEstimateReport
		if err := json.Unmarshal([]byte(estJSON), &est); err != nil {
			t.Fatalf("unmarshal estimate json: %v (raw=%q)", err, estJSON)
		}
		if est.Operation != string(external.OperationLabsRankedKeywords) || est.EstimatedUSD <= 0 {
			t.Fatalf("unexpected estimate report: %+v", est)
		}

		// 2. --max-cost-usd 0.0001 exits 4 (domain.ErrBudgetExceeded).
		_, _, budErr := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", projectID.String(),
			"fresh.example.org",
			"--max-cost-usd", "0.0001",
		}, baseFlags...)...)
		if ExitCode(budErr) != 4 || !errors.Is(budErr, domain.ErrBudgetExceeded) {
			t.Fatalf("--max-cost-usd 0.0001 exit=%d err=%v, want 4 / ErrBudgetExceeded", ExitCode(budErr), budErr)
		}

		// 3. Iceland --location-code 2352 exits 2 (domain.ErrValidation).
		_, _, iceErr := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", projectID.String(),
			"fresh.example.org",
			"--location-code", "2352",
		}, baseFlags...)...)
		if ExitCode(iceErr) != 2 || !errors.Is(iceErr, domain.ErrValidation) {
			t.Fatalf("Iceland --location-code 2352 exit=%d err=%v, want 2 / ErrValidation", ExitCode(iceErr), iceErr)
		}

		// 4. Explicit invalid pagination, scope, limit, and negative max-cost-usd exit 2.
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"ranked_page_0", []string{"domain", "ranked", "--project", projectID.String(), "example.com", "--page", "0"}},
			{"ranked_page_size_25", []string{"domain", "ranked", "--project", projectID.String(), "example.com", "--page-size", "25"}},
			{"pages_page_0", []string{"domain", "pages", "--project", projectID.String(), "example.com", "--page", "0"}},
			{"pages_page_size_75", []string{"domain", "pages", "--project", projectID.String(), "example.com", "--page-size", "75"}},
			{"competitors_limit_0", []string{"domain", "competitors", "--project", projectID.String(), "b2b crm", "--limit", "0"}},
			{"competitors_offset_neg", []string{"domain", "competitors", "--project", projectID.String(), "b2b crm", "--offset", "-1"}},
			{"invalid_scope", []string{"domain", "overview", "--project", projectID.String(), "example.com", "--scope", "bogus"}},
			{"negative_max_cost", []string{"domain", "pages", "--project", projectID.String(), "example.com", "--max-cost-usd", "-1"}},
			{"missing_project", []string{"domain", "overview", "example.com"}},
		} {
			_, _, vErr := runDomainCLI(t, deps, append(tc.args, baseFlags...)...)
			if vErr == nil || ExitCode(vErr) != 2 {
				t.Fatalf("%s exit=%d err=%v, want 2", tc.name, ExitCode(vErr), vErr)
			}
		}

		// Verify unset --min-vol / --max-rank / --min-traffic consume 0 filter slots (exact 8 passes, 9 fails).
		for _, okArgs := range [][]string{
			{"domain", "ranked", "--project", projectID.String(), "example.com/blog", "--scope", "subfolder", "--include", "a,b,c", "--exclude", "d", "--estimate-only"},
			{"domain", "pages", "--project", projectID.String(), "example.com/blog", "--scope", "subfolder", "--include", "a,b,c", "--exclude", "d", "--estimate-only"},
		} {
			_, stderrOut, err := runDomainCLI(t, deps, append(okArgs, baseFlags...)...)
			if err != nil || ExitCode(err) != 0 {
				t.Fatalf("exact 8-slot filter %v failed: err=%v exit=%d stderr=%s", okArgs, err, ExitCode(err), stderrOut)
			}
		}
		_, _, nineErr := runDomainCLI(t, deps, append([]string{
			"domain", "ranked",
			"--project", projectID.String(),
			"example.com/blog",
			"--scope", "subfolder",
			"--include", "a,b,c,e",
			"--exclude", "d",
			"--estimate-only",
		}, baseFlags...)...)
		if ExitCode(nineErr) != 2 || !errors.Is(nineErr, domain.ErrValidation) {
			t.Fatalf("9-slot filter exit=%d err=%v, want 2 / ErrValidation", ExitCode(nineErr), nineErr)
		}

		// 5. Unknown project UUID exits 3 (domain.ErrNotFound).
		_, _, nfErr := runDomainCLI(t, deps, append([]string{
			"domain", "overview",
			"--project", uuid.New().String(),
			"fresh.example.org",
		}, baseFlags...)...)
		if ExitCode(nfErr) != 3 || !errors.Is(nfErr, domain.ErrNotFound) {
			t.Fatalf("unknown project exit=%d err=%v, want 3 / ErrNotFound", ExitCode(nfErr), nfErr)
		}

		if len(vendor.Calls()) != callsBefore {
			t.Fatalf("cost/validation/not-found cases made %d upstream calls, want 0", len(vendor.Calls())-callsBefore)
		}
		if countDomainSQLiteSpendLedger(t, sqlitePath) != ledgerBefore {
			t.Fatalf("cost/validation/not-found cases wrote spend ledger rows, want 0")
		}

		// 6. Help pages carry the canonical docs footer.
		docsHub := "https://" + "quasarank" + ".com/docs"
		for _, helpArgs := range [][]string{
			{"domain", "--help"},
			{"domain", "overview", "--help"},
			{"domain", "ranked", "--help"},
			{"domain", "pages", "--help"},
			{"domain", "competitors", "--help"},
		} {
			helpOut, _, hErr := runDomainCLI(t, Deps{}, helpArgs...)
			if hErr != nil {
				t.Fatalf("%v failed: %v", helpArgs, hErr)
			}
			if !strings.Contains(helpOut, docsHub) {
				t.Fatalf("%v missing docs footer %q:\n%s", helpArgs, docsHub, helpOut)
			}
		}
	})

	vendor.AssertPositiveCallBudget(t, 1)
}

// TestDualCompositionRoot_WiresDomainIntelAndLocationCatalog mirrors web_keywords_wiring_test.go:
// pins that openDBServicesWithOptions populates dbServices.{domainIntel, locations} and that
// quasarank web --port 0 mounts the live /api/v1/projects/{projectId}/domain/* REST endpoints.
func TestDualCompositionRoot_WiresDomainIntelAndLocationCatalog(t *testing.T) {
	isolateDomainCLIEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	dataDir := t.TempDir()
	cacheDir := t.TempDir()

	// 1. Composition root A: openDBServicesWithOptions (cli/root.go).
	var errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&errOut)
	gf := &globalFlags{
		dataDir:    dataDir,
		cacheDir:   cacheDir,
		dbProvider: "sqlite",
		sqlitePath: sqlitePath,
		format:     "json",
	}
	cmd.Flags().StringVar(&gf.dataDir, "data-dir", dataDir, "")
	cmd.Flags().StringVar(&gf.cacheDir, "cache-dir", cacheDir, "")
	cmd.Flags().StringVar(&gf.dbProvider, "db-provider", "sqlite", "")
	cmd.Flags().StringVar(&gf.sqlitePath, "sqlite-path", sqlitePath, "")
	cmd.Flags().StringVar(&gf.format, "format", "json", "")
	_ = cmd.Flags().Set("data-dir", dataDir)
	_ = cmd.Flags().Set("cache-dir", cacheDir)
	_ = cmd.Flags().Set("db-provider", "sqlite")
	_ = cmd.Flags().Set("sqlite-path", sqlitePath)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	svcs, err := openDBServicesWithOptions(ctx, cmd, gf, dbServiceOptions{
		deps: Deps{
			ScraperNetGuard:  netguard.NewTestClientAllowLoopback(),
			AuditNetGuard:    netguard.NewTestClientAllowLoopback(),
			ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
		},
	})
	if err != nil {
		t.Fatalf("openDBServicesWithOptions: %v", err)
	}
	if svcs.locations == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.locations nil")
	}
	if svcs.domainIntel == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.domainIntel nil")
	}

	dom := "wiring.example.com"
	proj, err := svcs.projects.Create(ctx, projects.CreateProjectInput{
		Name:   "Domain Intel Wiring Project",
		Domain: &dom,
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("create project: %v", err)
	}

	_, estErr := svcs.domainIntel.GetOverview(ctx, domainintel.OverviewInput{
		ProjectID:    proj.ID,
		Domain:       "wiring.example.com",
		EstimateOnly: true,
	})
	var estOnly *external.EstimateOnlyError
	if !errors.As(estErr, &estOnly) || estOnly.Estimate.EstimatedUSD <= 0 {
		svcs.Close()
		t.Fatalf("svcs.domainIntel.GetOverview(EstimateOnly) = %v, want EstimateOnlyError with >0 USD", estErr)
	}
	svcs.Close()

	// 2. Composition root B: quasarank web --port 0 (cli/web.go) mounts /domain/* live.
	webCtx, webCancel := context.WithCancel(context.Background())
	defer webCancel()

	var webOut, webErr bytes.Buffer
	var probeErr error
	root := NewRootCmd(Deps{
		Version:            "dev",
		Out:                &webOut,
		ErrOut:             &webErr,
		ScraperNetGuard:    netguard.NewTestClientAllowLoopback(),
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		ExternalNetGuard:   netguard.NewTestClientAllowLoopback(),
		LighthouseLookPath: func(string) (string, error) { return "", io.EOF },
		OpenBrowser: func(launchURL string) error {
			defer webCancel()
			client := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)).HTTPClient()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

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
				probeErr = fmt.Errorf("missing session cookie (err=%v)", err)
				return nil
			}
			base := parsed.Scheme + "://" + parsed.Host

			// Probe all 5 mounted /domain/* endpoints with unconfigured DataForSEO -> 412 EXTERNAL_NOT_CONFIGURED (not 404).
			probes := []struct {
				path string
				body string
			}{
				{"/api/v1/projects/" + proj.ID.String() + "/domain/overview", `{"domain":"wiring.example.com"}`},
				{"/api/v1/projects/" + proj.ID.String() + "/domain/ranked-keywords", `{"domain":"wiring.example.com"}`},
				{"/api/v1/projects/" + proj.ID.String() + "/domain/relevant-pages", `{"domain":"wiring.example.com"}`},
				{"/api/v1/projects/" + proj.ID.String() + "/domain/serp-competitors", `{"keywords":["b2b saas analytics"]}`},
				{"/api/v1/projects/" + proj.ID.String() + "/domain/suggested-keywords", `{"domain":"wiring.example.com"}`},
			}
			for _, p := range probes {
				req, err := http.NewRequest(http.MethodPost, base+p.path, strings.NewReader(p.body))
				if err != nil {
					probeErr = err
					return nil
				}
				req.Header.Set("Content-Type", "application/json")
				req.AddCookie(sess)
				r, err := client.Do(req)
				if err != nil {
					probeErr = err
					return nil
				}
				raw, _ := io.ReadAll(r.Body)
				_ = r.Body.Close()
				if r.StatusCode != http.StatusPreconditionFailed {
					probeErr = fmt.Errorf("POST %s status = %d, want 412 (body=%s)", p.path, r.StatusCode, string(raw))
					return nil
				}
				var errEnv struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(raw, &errEnv); err != nil || errEnv.Code != "EXTERNAL_NOT_CONFIGURED" {
					probeErr = fmt.Errorf("POST %s code = %q (err=%v), want EXTERNAL_NOT_CONFIGURED (body=%s)", p.path, errEnv.Code, err, string(raw))
					return nil
				}
			}
			return nil
		},
	})
	root.SetArgs([]string{
		"web",
		"--port", "0",
		"--data-dir", dataDir,
		"--cache-dir", cacheDir,
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	})
	if err := root.ExecuteContext(webCtx); err != nil {
		t.Fatalf("quasarank web failed: %v (stderr=%s)", err, webErr.String())
	}
	if probeErr != nil {
		t.Fatalf("quasarank web probe failed: %v", probeErr)
	}
}
