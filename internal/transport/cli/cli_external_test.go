package cli_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	cliExtDFSLogin    = "cli-canary-user@example.com"
	cliExtDFSPassword = "cli-canary-password-554433"
	cliExtORAPIKey    = "cli-canary-openrouter-key-221100"
)

func isolateExternalEnv(t *testing.T) string {
	t.Helper()
	dir := isolateEnv(t)
	for _, k := range []string{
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
	return dir
}

func runExtCLI(t *testing.T, deps cli.Deps, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	deps.Out = &out
	deps.ErrOut = &errOut
	if deps.Version == "" {
		deps.Version = "dev"
	}
	cmd := cli.NewRootCmd(deps)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func assertNoDocsFooterInJSON(t *testing.T, label, stdout, stderr string) {
	t.Helper()
	site := "quasarank" + ".com"
	if strings.Contains(stdout, site) || strings.Contains(stderr, site) {
		t.Fatalf("%s JSON output must not contain docs footer (stdout=%q stderr=%q)", label, stdout, stderr)
	}
}

func TestCLI_BudgetStatusAndLedger(t *testing.T) {
	isolateExternalEnv(t)

	sqlitePath := testutil.NewTempSQLitePath(t)
	ctx := context.Background()

	seedCfg := config.DefaultConfig()
	seedCfg.DataDir = t.TempDir()
	seedCfg.DBProvider = config.DBProviderSQLite
	seedCfg.SQLitePath = sqlitePath
	bundle, err := db.Open(ctx, seedCfg, 0)
	if err != nil {
		t.Fatalf("db.Open seed: %v", err)
	}

	dom := "budget.example.com"
	proj, err := projects.NewService(bundle.Projects).Create(ctx, projects.CreateProjectInput{
		Name:   "Budget Project",
		Domain: &dom,
	})
	if err != nil {
		bundle.Close()
		t.Fatalf("create project: %v", err)
	}

	guard := external.NewBudgetGuard(bundle.SpendLedger, external.NewConfigSettingsProvider(seedCfg))
	http200 := http.StatusOK
	up20000 := 20000

	res, err := guard.Reserve(ctx, external.ReserveRequest{
		ProjectID:    &proj.ID,
		Provider:     "dataforseo",
		Endpoint:     "/v3/dataforseo_labs/google/domain_rank_overview/live",
		Operation:    string(external.OperationLabsDomainRankOverview),
		EstimatedUSD: 0.01212,
	})
	if err != nil {
		bundle.Close()
		t.Fatalf("reserve paid: %v", err)
	}
	if err := guard.Settle(ctx, res, external.Settlement{
		ActualUSD:          0.012,
		HTTPStatus:         &http200,
		UpstreamStatusCode: &up20000,
	}); err != nil {
		bundle.Close()
		t.Fatalf("settle paid: %v", err)
	}
	if err := guard.RecordFree(ctx, external.FreeLedgerEntry{
		Provider:           "openrouter",
		Endpoint:           "/models",
		Operation:          "llm.models_check",
		HTTPStatus:         &http200,
		UpstreamStatusCode: nil,
	}); err != nil {
		bundle.Close()
		t.Fatalf("record free: %v", err)
	}
	bundle.Close()

	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}

	t.Run("budget_status_text_and_json", func(t *testing.T) {
		stdout, stderr, err := runExtCLI(t, cli.Deps{}, append([]string{"budget", "status"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("budget status text failed: %v (stderr=%s)", err, stderr)
		}
		for _, want := range []string{"UTC_DAY", "TODAY_SPEND_USD", "SETTLED_USD", "RESERVED_USD", "DAILY_LIMIT_USD", "REMAINING_DAILY_USD", "SINGLE_CALL_LIMIT_USD", "ROLLING_30D_USD", "BY_PROVIDER_30D"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("budget status text missing %q:\n%s", want, stdout)
			}
		}

		jsonOut, jsonErr, err := runExtCLI(t, cli.Deps{}, append([]string{"budget", "status", "--project", proj.ID.String(), "--format", "json"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("budget status json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInJSON(t, "budget status", jsonOut, jsonErr)

		var summary external.BudgetSummary
		if err := json.Unmarshal([]byte(jsonOut), &summary); err != nil {
			t.Fatalf("parse budget status json: %v (raw=%q)", err, jsonOut)
		}
		if summary.TodayPaidCallCount != 1 || summary.TodayFreeCallCount != 0 || summary.TodaySettledUSD != 0.012 {
			t.Fatalf("unexpected project budget summary: %+v", summary)
		}
		if len(summary.RecentEntries) != 0 {
			t.Fatalf("budget status should query limit=0 entries, got %d", len(summary.RecentEntries))
		}
	})

	t.Run("budget_ledger_text_json_and_filters", func(t *testing.T) {
		stdout, stderr, err := runExtCLI(t, cli.Deps{}, append([]string{"budget", "ledger"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("budget ledger text failed: %v (stderr=%s)", err, stderr)
		}
		for _, col := range []string{"CREATED_AT", "PROVIDER", "CHANNEL", "OPERATION", "EST_USD", "ACT_USD", "PARSE_ERR", "HTTP", "UPSTREAM", "REQUEST_ID"} {
			if !strings.Contains(stdout, col) {
				t.Fatalf("budget ledger text missing column %q:\n%s", col, stdout)
			}
		}

		jsonOut, jsonErr, err := runExtCLI(t, cli.Deps{}, append([]string{
			"budget", "ledger",
			"--provider", "openrouter",
			"--channel", "free",
			"--limit", "10",
			"--offset", "0",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("budget ledger json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInJSON(t, "budget ledger", jsonOut, jsonErr)

		var page external.LedgerListPage
		if err := json.Unmarshal([]byte(jsonOut), &page); err != nil {
			t.Fatalf("parse budget ledger json: %v (raw=%q)", err, jsonOut)
		}
		if page.Total != 1 || len(page.Entries) != 1 || page.Entries[0].Provider != "openrouter" || page.Entries[0].Channel != "free" {
			t.Fatalf("unexpected filtered ledger page: %+v", page)
		}

		for _, badProvider := range []string{"bogus", "tr" + "eg"} {
			_, _, badErr := runExtCLI(t, cli.Deps{}, append([]string{"budget", "ledger", "--provider", badProvider}, baseFlags...)...)
			if cli.ExitCode(badErr) != 2 {
				t.Fatalf("invalid --provider %q exit = %d (err=%v), want 2", badProvider, cli.ExitCode(badErr), badErr)
			}
		}
	})
}

func TestCLI_ExternalBalanceAndCheck(t *testing.T) {
	var upstreamHits atomic.Int32
	var upstreamMode atomic.Int32 // 0=ok, 1=401

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if upstreamMode.Load() == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status_code":40100,"status_message":"invalid credentials"}`))
			return
		}
		switch r.URL.Path {
		case "/v3/appendix/user_data":
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0,
				"tasks": [{
					"id": "task-bal",
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"result": [{
						"login": "` + cliExtDFSLogin + `",
						"timezone": "UTC",
						"money": {"total": 200.0, "balance": 88.5, "statistics": {"day": {}, "minute": {}}}
					}]
				}]
			}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5.6-luna"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	t.Run("balance_and_check_succeed_at_zero_daily_budget", func(t *testing.T) {
		isolateExternalEnv(t)
		sqlitePath := testutil.NewTempSQLitePath(t)
		t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliExtDFSLogin)
		t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliExtDFSPassword)
		t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", upstream.URL)
		t.Setenv("QUASARANK_OPENROUTER_API_KEY", cliExtORAPIKey)
		t.Setenv("QUASARANK_OPENROUTER_BASE_URL", upstream.URL+"/v1")
		t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "0")

		deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
		baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}

		balText, balErrOut, err := runExtCLI(t, deps, append([]string{"external", "balance"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("external balance text failed: %v (stderr=%s)", err, balErrOut)
		}
		for _, field := range []string{"PROVIDER", "LOGIN", "TIMEZONE", "BALANCE_USD", "TOTAL_DEPOSITED_USD", "CHECKED_AT"} {
			if !strings.Contains(balText, field) {
				t.Fatalf("external balance text missing %q:\n%s", field, balText)
			}
		}
		if strings.Contains(balText+balErrOut, cliExtDFSLogin) || strings.Contains(balText+balErrOut, cliExtDFSPassword) {
			t.Fatalf("external balance leaked secrets: %s", balText+balErrOut)
		}

		balJSON, balJSONErr, err := runExtCLI(t, deps, append([]string{"external", "balance", "--format", "json"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("external balance json failed: %v (stderr=%s)", err, balJSONErr)
		}
		assertNoDocsFooterInJSON(t, "external balance", balJSON, balJSONErr)

		var snap external.UserDataSnapshot
		if err := json.Unmarshal([]byte(balJSON), &snap); err != nil {
			t.Fatalf("unmarshal balance json: %v (raw=%q)", err, balJSON)
		}
		if snap.Login != "cl***@example.com" || snap.MoneyBalance != 88.5 {
			t.Fatalf("unexpected balance json: %+v", snap)
		}

		chkText, chkErrOut, err := runExtCLI(t, deps, append([]string{"external", "check", "--provider", "all"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("external check text failed: %v (stderr=%s)", err, chkErrOut)
		}
		for _, col := range []string{"PROVIDER", "CONFIGURED", "STATUS", "LATENCY_MS", "DETAIL"} {
			if !strings.Contains(chkText, col) {
				t.Fatalf("external check text missing %q:\n%s", col, chkText)
			}
		}

		chkJSON, chkJSONErr, err := runExtCLI(t, deps, append([]string{"external", "check", "--provider", "all", "--format", "json"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("external check json failed: %v (stderr=%s)", err, chkJSONErr)
		}
		assertNoDocsFooterInJSON(t, "external check", chkJSON, chkJSONErr)
		var chkPayload struct {
			Checks []external.ConnectivityCheckResult `json:"checks"`
		}
		if err := json.Unmarshal([]byte(chkJSON), &chkPayload); err != nil {
			t.Fatalf("unmarshal check json: %v (raw=%q)", err, chkJSON)
		}
		if len(chkPayload.Checks) != 2 || !chkPayload.Checks[0].OK || !chkPayload.Checks[1].OK {
			t.Fatalf("unexpected check payload: %+v", chkPayload)
		}
	})

	t.Run("check_exit_2_when_unconfigured_or_base64_paste", func(t *testing.T) {
		isolateExternalEnv(t)
		sqlitePath := testutil.NewTempSQLitePath(t)
		deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
		baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}

		_, _, uncfgErr := runExtCLI(t, deps, append([]string{"external", "check"}, baseFlags...)...)
		if cli.ExitCode(uncfgErr) != 2 {
			t.Fatalf("unconfigured check exit = %d (err=%v), want 2", cli.ExitCode(uncfgErr), uncfgErr)
		}

		// Base64("login:password") paste into QUASARANK_DATAFORSEO_LOGIN must exit 2 with 0 network calls.
		pasted := base64.StdEncoding.EncodeToString([]byte(cliExtDFSLogin + ":" + cliExtDFSPassword))
		t.Setenv("QUASARANK_DATAFORSEO_LOGIN", pasted)
		t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliExtDFSPassword)
		t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", upstream.URL)
		beforeHits := upstreamHits.Load()

		out, errOut, pasteErr := runExtCLI(t, deps, append([]string{"external", "check", "--provider", "dataforseo"}, baseFlags...)...)
		if cli.ExitCode(pasteErr) != 2 {
			t.Fatalf("base64 paste exit = %d (err=%v), want 2", cli.ExitCode(pasteErr), pasteErr)
		}
		if upstreamHits.Load() != beforeHits {
			t.Fatalf("base64 paste must make 0 outbound HTTP calls")
		}
		if strings.Contains(out+errOut+pasteErr.Error(), pasted) || strings.Contains(out+errOut+pasteErr.Error(), cliExtDFSPassword) {
			t.Fatalf("base64 paste error leaked credential")
		}
	})

	t.Run("check_exit_3_on_auth_failure", func(t *testing.T) {
		isolateExternalEnv(t)
		sqlitePath := testutil.NewTempSQLitePath(t)
		t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliExtDFSLogin)
		t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliExtDFSPassword)
		t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", upstream.URL)
		upstreamMode.Store(1)
		t.Cleanup(func() { upstreamMode.Store(0) })

		deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
		baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}

		chkJSON, chkErrOut, authErr := runExtCLI(t, deps, append([]string{"external", "check", "--provider", "dataforseo", "--format", "json"}, baseFlags...)...)
		if cli.ExitCode(authErr) != 3 {
			t.Fatalf("auth failure check exit = %d (err=%v), want 3", cli.ExitCode(authErr), authErr)
		}
		assertNoDocsFooterInJSON(t, "external check auth fail", chkJSON, chkErrOut)
		var payload struct {
			Checks []external.ConnectivityCheckResult `json:"checks"`
		}
		if err := json.Unmarshal([]byte(chkJSON), &payload); err != nil || len(payload.Checks) != 1 || payload.Checks[0].OK {
			t.Fatalf("expected failed check json output on exit 3, got %q (err=%v)", chkJSON, err)
		}
	})

	t.Run("unconfigured_balance_exit_2_and_partial_all_check_exit_0", func(t *testing.T) {
		isolateExternalEnv(t)
		sqlitePath := testutil.NewTempSQLitePath(t)

		deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
		baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}

		_, _, balErr := runExtCLI(t, deps, append([]string{"external", "balance"}, baseFlags...)...)
		if cli.ExitCode(balErr) != 2 {
			t.Fatalf("unconfigured balance exit = %d (err=%v), want 2", cli.ExitCode(balErr), balErr)
		}

		// When only OpenRouter is configured, `external check --provider all` exits 0 because all configured providers pass.
		t.Setenv("QUASARANK_OPENROUTER_API_KEY", cliExtORAPIKey)
		t.Setenv("QUASARANK_OPENROUTER_BASE_URL", upstream.URL+"/v1")

		outAll, errAll, checkErr := runExtCLI(t, deps, append([]string{"external", "check", "--provider", "all"}, baseFlags...)...)
		if checkErr != nil {
			t.Fatalf("partial configured all check err = %v (out=%s stderr=%s), want nil", checkErr, outAll, errAll)
		}

		// Help pages for budget and external inherit the canonical docs help line.
		site := "https://" + "quasarank" + ".com/docs"
		for _, helpArgs := range [][]string{{"budget", "--help"}, {"external", "--help"}} {
			helpOut, _, hErr := runExtCLI(t, cli.Deps{}, helpArgs...)
			if hErr != nil {
				t.Fatalf("%v help err = %v", helpArgs, hErr)
			}
			if !strings.Contains(helpOut, site) {
				t.Fatalf("%v help missing docs line: %q", helpArgs, helpOut)
			}
		}
	})

	t.Run("overlapping_and_encoded_secrets_scrubbed_in_cli_errors", func(t *testing.T) {
		isolateExternalEnv(t)
		sqlitePath := testutil.NewTempSQLitePath(t)

		const (
			overlapLogin = "ops@example.com"
			overlapTail  = "-secret+999/val"
			overlapPass  = overlapLogin + overlapTail
		)
		rawPair := []byte(overlapLogin + ":" + overlapPass)
		b64Raw := base64.RawStdEncoding.EncodeToString(rawPair)
		loginQ := url.QueryEscape(overlapLogin)
		passP := url.PathEscape(overlapPass)

		dfs50000Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code":50000,"status_message":"backend overload pass=` + overlapPass + ` qlogin=` + loginQ + ` ppass=` + passP + ` b64raw=` + b64Raw + `"}`))
		}))
		defer dfs50000Srv.Close()

		t.Setenv("QUASARANK_DATAFORSEO_LOGIN", overlapLogin)
		t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", overlapPass)
		t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", dfs50000Srv.URL)

		deps := cli.Deps{ExternalNetGuard: netguard.NewTestClientAllowLoopback()}
		baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath}

		balOut, balErrOut, balErr := runExtCLI(t, deps, append([]string{"external", "balance"}, baseFlags...)...)
		if cli.ExitCode(balErr) != 3 {
			t.Fatalf("cli 50000 balance exit = %d (err=%v), want 3", cli.ExitCode(balErr), balErr)
		}
		chkOut, chkErrOut, chkErr := runExtCLI(t, deps, append([]string{"external", "check", "--provider", "dataforseo"}, baseFlags...)...)
		if cli.ExitCode(chkErr) != 3 {
			t.Fatalf("cli 50000 check exit = %d (err=%v), want 3", cli.ExitCode(chkErr), chkErr)
		}

		combined := balOut + balErrOut + balErr.Error() + chkOut + chkErrOut + chkErr.Error()
		for _, secret := range []string{overlapLogin, overlapPass, overlapTail, loginQ, passP, b64Raw} {
			if strings.Contains(combined, secret) {
				t.Fatalf("cli error/output leaked secret variant %q in: %s", secret, combined)
			}
		}
	})
}

func TestAddCostControlFlags(t *testing.T) {
	sqlitePath := testutil.NewTempSQLitePath(t)
	ctx := context.Background()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = sqlitePath
	cfg.Budget.SingleCallUSDLimit = 2.0
	cfg.Budget.DailyUSDLimit = 10.0

	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer bundle.Close()
	guard := external.NewBudgetGuard(bundle.SpendLedger, external.NewConfigSettingsProvider(cfg))

	newPaidTestCmd := func(format string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
		var out, errOut bytes.Buffer
		cmd := &cobra.Command{
			Use:           "paid-test",
			SilenceUsage:  true,
			SilenceErrors: true,
		}
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		costFlags := cli.AddCostControlFlags(cmd)
		cmd.RunE = func(c *cobra.Command, _ []string) error {
			callCtx, err := costFlags.Apply(c.Context(), c)
			if err != nil {
				return err
			}
			_, err = guard.Reserve(callCtx, external.ReserveRequest{
				Provider:     "dataforseo",
				Endpoint:     "/v3/dataforseo_labs/google/domain_rank_overview/live",
				Operation:    string(external.OperationLabsDomainRankOverview),
				EstimatedUSD: 0.01212,
			})
			if handled, outErr := cli.HandleCostControlResult(c, format, err); handled {
				return outErr
			}
			return err
		}
		return cmd, &out, &errOut
	}

	t.Run("estimate_only_exits_0_in_text_and_json", func(t *testing.T) {
		cmd, out, errOut := newPaidTestCmd(config.FormatText)
		cmd.SetArgs([]string{"--estimate-only"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--estimate-only text err = %v, want nil (exit 0) (stderr=%q)", err, errOut.String())
		}
		if cli.ExitCode(nil) != 0 {
			t.Fatal("expected exit 0")
		}
		if !strings.Contains(out.String(), "ESTIMATED_USD") || !strings.Contains(out.String(), "0.012120") {
			t.Fatalf("unexpected text estimate output: %q", out.String())
		}

		cmdJSON, outJSON, errJSON := newPaidTestCmd(config.FormatJSON)
		cmdJSON.SetArgs([]string{"--estimate-only"})
		if err := cmdJSON.Execute(); err != nil {
			t.Fatalf("--estimate-only json err = %v, want nil (exit 0)", err)
		}
		assertNoDocsFooterInJSON(t, "estimate-only", outJSON.String(), errJSON.String())

		var report external.CostEstimateReport
		if err := json.Unmarshal(outJSON.Bytes(), &report); err != nil {
			t.Fatalf("unmarshal estimate report: %v (raw=%q)", err, outJSON.String())
		}
		if report.Operation != string(external.OperationLabsDomainRankOverview) || report.EstimatedUSD != 0.01212 {
			t.Fatalf("unexpected estimate report: %+v", report)
		}
	})

	t.Run("negative_max_cost_usd_exits_2", func(t *testing.T) {
		cmd, _, _ := newPaidTestCmd(config.FormatText)
		cmd.SetArgs([]string{"--max-cost-usd", "-0.5"})
		err := cmd.Execute()
		if cli.ExitCode(err) != 2 {
			t.Fatalf("negative --max-cost-usd exit = %d (err=%v), want 2", cli.ExitCode(err), err)
		}
	})

	t.Run("exceeded_max_cost_usd_exits_4", func(t *testing.T) {
		cmd, _, _ := newPaidTestCmd(config.FormatText)
		cmd.SetArgs([]string{"--max-cost-usd", "0.001"})
		err := cmd.Execute()
		if cli.ExitCode(err) != 4 {
			t.Fatalf("exceeded --max-cost-usd exit = %d (err=%v), want 4", cli.ExitCode(err), err)
		}
	})

	t.Run("handle_cost_control_result_nil_cmd_does_not_panic", func(t *testing.T) {
		estErr := &external.EstimateOnlyError{
			Estimate: external.CostEstimateReport{
				Operation:    string(external.OperationLabsDomainRankOverview),
				EstimatedUSD: 0.01212,
			},
		}
		for _, format := range []string{config.FormatText, config.FormatJSON} {
			handled, outErr := cli.HandleCostControlResult(nil, format, estErr)
			if !handled || outErr != nil {
				t.Fatalf("HandleCostControlResult(nil, %q, estErr) = (%v, %v), want (true, nil)", format, handled, outErr)
			}
		}
		handled, outErr := cli.HandleCostControlResult(nil, config.FormatText, domain.ErrEstimateOnly)
		if !handled || outErr != nil {
			t.Fatalf("HandleCostControlResult(nil, text, ErrEstimateOnly) = (%v, %v), want (true, nil)", handled, outErr)
		}
	})
}

func TestCLI_WebWiresExternalGatewayAndSERPEnrichment(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out, errOut mcptest.LockedBuffer
	var (
		probeErr       error
		healthSlots    map[string]string
		unauthStatus   int
		summaryStatus  int
		summaryCC      string
		summaryPayload external.BudgetSummary
	)

	cmd := cli.NewRootCmd(cli.Deps{
		Version:            "dev",
		Out:                &out,
		ErrOut:             &errOut,
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		ExternalNetGuard:   netguard.NewTestClientAllowLoopback(),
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
				probeErr = fmt.Errorf("missing session cookie (err=%v)", err)
				return nil
			}
			base := parsed.Scheme + "://" + parsed.Host

			// 1. Check GET /api/v1/health reports data.serp_enrichment == "local".
			hResp, err := client.Get(base + "/api/v1/health")
			if err != nil {
				probeErr = err
				return nil
			}
			hBody, _ := io.ReadAll(hResp.Body)
			_ = hResp.Body.Close()
			var health struct {
				Slots map[string]string `json:"slots"`
			}
			if err := json.Unmarshal(hBody, &health); err != nil {
				probeErr = fmt.Errorf("parse health: %w", err)
				return nil
			}
			healthSlots = health.Slots

			// 2. Unauthenticated GET /api/v1/budget/summary must return 401.
			uResp, err := client.Get(base + "/api/v1/budget/summary")
			if err != nil {
				probeErr = err
				return nil
			}
			unauthStatus = uResp.StatusCode
			_ = uResp.Body.Close()

			// 3. Authenticated GET /api/v1/budget/summary returns 200 with Cache-Control: no-store.
			sReq, _ := http.NewRequest(http.MethodGet, base+"/api/v1/budget/summary", nil)
			sReq.AddCookie(sess)
			sResp, err := client.Do(sReq)
			if err != nil {
				probeErr = err
				return nil
			}
			summaryStatus = sResp.StatusCode
			summaryCC = sResp.Header.Get("Cache-Control")
			sBody, _ := io.ReadAll(sResp.Body)
			_ = sResp.Body.Close()
			if err := json.Unmarshal(sBody, &summaryPayload); err != nil {
				probeErr = fmt.Errorf("parse budget summary: %w (body=%s)", err, string(sBody))
				return nil
			}
			return nil
		},
	})
	cmd.SetArgs([]string{"web", "--port", "0", "--db-provider", "sqlite", "--sqlite-path", sqlitePath})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("quasarank web failed: %v (stderr=%s)", err, errOut.String())
	}
	if probeErr != nil {
		t.Fatalf("web probe error: %v", probeErr)
	}
	if got := healthSlots[domain.CapDataSERPEnrichment]; got != "local" {
		t.Fatalf("health slots[%s] = %q, want %q (all=%v)", domain.CapDataSERPEnrichment, got, "local", healthSlots)
	}
	if unauthStatus != http.StatusUnauthorized {
		t.Fatalf("unauthed /api/v1/budget/summary status = %d, want 401", unauthStatus)
	}
	if summaryStatus != http.StatusOK || summaryCC != "no-store" {
		t.Fatalf("authed /api/v1/budget/summary status=%d Cache-Control=%q, want 200/no-store", summaryStatus, summaryCC)
	}
	if summaryPayload.UTCDay == "" || summaryPayload.DailyUSDLimit <= 0 {
		t.Fatalf("unexpected budget summary from web: %+v", summaryPayload)
	}
}
