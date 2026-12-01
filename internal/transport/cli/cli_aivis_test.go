package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
)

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

func isolateAIVisEnv(t *testing.T) string {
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
		"QUASARANK_API_BASE_URL",
		"QUASARANK_API_KEY",
		"QUASARANK_API_FALLBACK_POLICY",
		"QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_MODE",
		"QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_ENDPOINT",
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

func runAIVisCLI(t *testing.T, deps Deps, args ...string) (string, string, error) {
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

func assertNoAIVisDocsFooterInJSON(t *testing.T, label, stdout, stderr string) {
	t.Helper()
	site := "quasarank" + ".com"
	if strings.Contains(stdout, site) || strings.Contains(stderr, site) {
		t.Fatalf("%s JSON output must never include docs/free-report footer (stdout=%q stderr=%q)", label, stdout, stderr)
	}
}

func createAIVisCLIProject(t *testing.T, baseFlags []string, name, dom string) projects.Project {
	t.Helper()
	args := []string{"project", "create", "--name", name, "--format", "json"}
	if dom != "" {
		args = append(args, "--domain", dom)
	}
	args = append(args, baseFlags...)
	stdout, stderr, err := runAIVisCLI(t, Deps{}, args...)
	if err != nil {
		t.Fatalf("project create %q failed: %v (stderr=%s)", name, err, stderr)
	}
	var resp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil {
		t.Fatalf("decode project create json: %v (raw=%q)", err, stdout)
	}
	return resp.Project
}

func TestCLIAIVis_TrackerPromptsEstimateAndExitCodes(t *testing.T) {
	dataDir := isolateAIVisEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	baseFlags := []string{
		"--data-dir", dataDir,
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	}

	proj := createAIVisCLIProject(t, baseFlags, "Acme Cloud", "acme.io")
	noDomProj := createAIVisCLIProject(t, baseFlags, "No Domain SaaS", "")

	var paidCalls atomic.Int32
	var llmCalls atomic.Int32
	vendorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/llm/chat/completions":
			llmCalls.Add(1)
			payload := map[string]any{
				"id":    "chatcmpl-cli-1",
				"model": "openai/gpt-5.6-luna",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": `{"name":"Security","prompts":["Which B2B SaaS observability tools support SOC2?","Best enterprise audit log analytics platforms"]}`,
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 80, "completion_tokens": 40, "total_tokens": 120, "cost": 0.002},
			}
			_ = json.NewEncoder(w).Encode(payload)
		default:
			paidCalls.Add(1)
			http.Error(w, "unexpected outbound paid call: "+r.URL.Path, http.StatusInternalServerError)
		}
	}))
	t.Cleanup(vendorSrv.Close)

	deps := Deps{
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
	}

	// 1. Help pages end with canonical docs line from links.go.
	for _, helpArgs := range [][]string{
		{"aivis", "--help"},
		{"aivis", "run", "--help"},
		{"aivis", "tracker", "--help"},
		{"aivis", "prompts", "--help"},
	} {
		stdout, _, err := runAIVisCLI(t, deps, helpArgs...)
		if err != nil {
			t.Fatalf("%v failed: %v", helpArgs, err)
		}
		if !strings.HasSuffix(stdout, "\n"+docsHelpLine+"\n") {
			t.Fatalf("%v help output does not end with docs line:\n%s", helpArgs, stdout)
		}
	}

	// 2. Pre-tracker errors: TRACKER_REQUIRED (exit 2), BRAND_REQUIRED (exit 2), unknown project (exit 3).
	_, _, err := runAIVisCLI(t, deps, append([]string{"aivis", "estimate", "--project", proj.ID.String()}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("estimate before tracker: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{"aivis", "tracker", "save", "--project", noDomProj.ID.String()}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("tracker save without brand domain: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{"aivis", "tracker", "get", "--project", uuid.New().String()}, baseFlags...)...)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("tracker get unknown project: err=%v exit=%d, want exit 3", err, ExitCode(err))
	}

	// 3. tracker get (unconfigured) text & JSON.
	stdout, stderr, err := runAIVisCLI(t, deps, append([]string{"aivis", "tracker", "get", "--project", proj.ID.String(), "--format", "json"}, baseFlags...)...)
	if err != nil {
		t.Fatalf("tracker get unconfigured json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "tracker get", stdout, stderr)
	var uncfgState aivis.TrackerState
	if err := json.Unmarshal([]byte(stdout), &uncfgState); err != nil {
		t.Fatalf("decode tracker get json: %v (raw=%q)", err, stdout)
	}
	if uncfgState.Configured {
		t.Fatalf("expected configured=false before save")
	}

	// 4. tracker save validation (unsupported market -> exit 2) then valid save in text & JSON.
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "save",
		"--project", proj.ID.String(),
		"--engines", "chatgpt",
		"--location-code", "2016",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("tracker save unsupported market: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "save",
		"--project", proj.ID.String(),
		"--engines", "chatgpt,gemini",
		"--brand-name", "Acme Cloud",
		"--brand-domain", "acme.io",
		"--aliases", "Acme,Acme Platform",
		"--location-code", "2840",
		"--language", "en",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("tracker save text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "Saved tracker ") || !strings.Contains(stdout, "engines=chatgpt,gemini") || !strings.Contains(stdout, "market=US/en") {
		t.Fatalf("unexpected tracker save text output: %q", stdout)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "get",
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("tracker get text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "configured: true") || !strings.Contains(stdout, "chatgpt,gemini") {
		t.Fatalf("unexpected tracker get text output:\n%s", stdout)
	}

	// 5. tracker schedule (pause then cron enable).
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "schedule",
		"--project", proj.ID.String(),
		"--enabled=false",
		"--interval", "weekly",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("tracker schedule pause failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "Schedule paused (weekly") {
		t.Fatalf("unexpected schedule pause text: %q", stdout)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "schedule",
		"--project", proj.ID.String(),
		"--enabled=true",
		"--interval", "daily",
		"--hour", "8",
		"--minute", "30",
		"--timezone", "UTC",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("tracker schedule enable json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "tracker schedule", stdout, stderr)
	var schedRes aivis.SetScheduleResult
	if err := json.Unmarshal([]byte(stdout), &schedRes); err != nil {
		t.Fatalf("decode tracker schedule json: %v (raw=%q)", err, stdout)
	}
	if schedRes.State.Tracker == nil || !schedRes.State.Tracker.Enabled || schedRes.State.Tracker.ScheduleInterval != aivis.ScheduleIntervalDaily {
		t.Fatalf("unexpected schedule result: %+v", schedRes.State.Tracker)
	}

	// 6. prompts add, list, edit (immutable versioning + DUPLICATE_PROMPT exit 3), archive (and NOT_FOUND exit 3).
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "add",
		"--project", proj.ID.String(),
		"--text", "Best B2B SaaS observability platforms",
		"--topic", "Observability",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts add 1 failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "prompts add", stdout, stderr)
	var addRes1 aivis.SaveTrackerResult
	if err := json.Unmarshal([]byte(stdout), &addRes1); err != nil {
		t.Fatalf("decode prompts add json: %v", err)
	}
	if addRes1.Created != 1 || len(addRes1.State.Prompts) != 1 {
		t.Fatalf("expected 1 created prompt, got created=%d len=%d", addRes1.Created, len(addRes1.State.Prompts))
	}
	prompt1ID := addRes1.State.Prompts[0].ID

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "add",
		"--project", proj.ID.String(),
		"--text", "Compare Acme Cloud enterprise features",
		"--topic", "Comparisons",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts add 2 text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "created=1") {
		t.Fatalf("unexpected prompts add text output: %q", stdout)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "list",
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts list text failed: %v (stderr=%s)", err, stderr)
	}
	for _, col := range []string{"ID", "TOPIC", "STATUS", "BRANDED", "TEXT"} {
		if !strings.Contains(stdout, col) {
			t.Fatalf("prompts list text missing column %q:\n%s", col, stdout)
		}
	}

	// Edit prompt 1 text -> archives old row & creates replacement.
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "edit", prompt1ID.String(),
		"--project", proj.ID.String(),
		"--text", "Which enterprise observability platforms scale best?",
		"--topic", "Observability",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts edit failed: %v (stderr=%s)", err, stderr)
	}
	var editRes aivis.SaveTrackerResult
	if err := json.Unmarshal([]byte(stdout), &editRes); err != nil {
		t.Fatalf("decode prompts edit json: %v", err)
	}
	var replacedPromptID uuid.UUID
	var archivedFound bool
	for _, p := range editRes.State.Prompts {
		if p.ID == prompt1ID && p.ArchivedAt != nil {
			archivedFound = true
		}
		if p.ReplacesPromptID != nil && *p.ReplacesPromptID == prompt1ID {
			replacedPromptID = p.ID
		}
	}
	if !archivedFound || replacedPromptID == uuid.Nil {
		t.Fatalf("expected immutable prompt replacement linking back to %s, got %+v", prompt1ID, editRes.State.Prompts)
	}

	// In-place metadata edit (--paused=true without --text) updates without creating a replacement.
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "edit", replacedPromptID.String(),
		"--project", proj.ID.String(),
		"--paused=true",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts edit --paused failed: %v (stderr=%s)", err, stderr)
	}
	var pauseEditRes aivis.SaveTrackerResult
	if err := json.Unmarshal([]byte(stdout), &pauseEditRes); err != nil {
		t.Fatalf("decode prompts edit --paused json: %v", err)
	}
	if pauseEditRes.Updated != 1 || pauseEditRes.Created != 0 {
		t.Fatalf("expected in-place pause update (updated=1 created=0), got %+v", pauseEditRes)
	}

	// Duplicate text conflict on edit -> exit 3 (DUPLICATE_PROMPT).
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "edit", replacedPromptID.String(),
		"--project", proj.ID.String(),
		"--text", "Compare Acme Cloud enterprise features",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("prompts edit duplicate: err=%v exit=%d, want exit 3", err, ExitCode(err))
	}

	// Archive prompt and check --include-archived vs default list.
	_, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "archive", replacedPromptID.String(),
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts archive failed: %v (stderr=%s)", err, stderr)
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "archive", uuid.New().String(),
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("prompts archive unknown id: err=%v exit=%d, want exit 3", err, ExitCode(err))
	}

	stdout, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "list",
		"--project", proj.ID.String(),
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts list active json failed: %v", err)
	}
	var listActive struct {
		Prompts []aivis.PromptView `json:"prompts"`
	}
	if err := json.Unmarshal([]byte(stdout), &listActive); err != nil {
		t.Fatalf("decode prompts list active: %v", err)
	}
	if len(listActive.Prompts) != 1 {
		t.Fatalf("expected 1 active prompt after archiving, got %d", len(listActive.Prompts))
	}

	stdout, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "list",
		"--project", proj.ID.String(),
		"--include-archived",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts list include-archived json failed: %v", err)
	}
	var listAll struct {
		Prompts []aivis.PromptView `json:"prompts"`
	}
	if err := json.Unmarshal([]byte(stdout), &listAll); err != nil {
		t.Fatalf("decode prompts list include-archived: %v", err)
	}
	if len(listAll.Prompts) != 3 {
		t.Fatalf("expected 3 total prompts with --include-archived, got %d", len(listAll.Prompts))
	}

	// 7. prompts import & export (formula neutralization + --output file).
	csvImportPath := filepath.Join(t.TempDir(), "prompts.csv")
	csvBody := "prompt,topic,paused\n\"Top enterprise GEO monitoring tools\",\"GEO\",false\n\"=SUM(A1) B2B analytics comparison\",\"FormulaTest\",false\n"
	if err := os.WriteFile(csvImportPath, []byte(csvBody), 0o600); err != nil {
		t.Fatalf("write prompts.csv: %v", err)
	}
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "import",
		"--project", proj.ID.String(),
		"--file", csvImportPath,
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts import failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "prompts import", stdout, stderr)
	var impRes aivis.ImportPromptsResult
	if err := json.Unmarshal([]byte(stdout), &impRes); err != nil {
		t.Fatalf("decode prompts import: %v", err)
	}
	if impRes.Created != 2 {
		t.Fatalf("expected 2 imported prompts, got %+v", impRes)
	}

	// Invalid CSV import -> exit 2 (validation).
	badCSVPath := filepath.Join(t.TempDir(), "bad.csv")
	if err := os.WriteFile(badCSVPath, []byte("wrong_header\nhello\n"), 0o600); err != nil {
		t.Fatalf("write bad.csv: %v", err)
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "import",
		"--project", proj.ID.String(),
		"--file", badCSVPath,
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("invalid prompts CSV import: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}

	csvStdout, stderr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "export",
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts export stdout failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(csvStdout, "prompt,topic,paused,branded,has_results") || !strings.Contains(csvStdout, "'=SUM(A1) B2B analytics comparison") {
		t.Fatalf("prompts export stdout missing header or neutralized formula:\n%s", csvStdout)
	}

	promptsOutFile := filepath.Join(t.TempDir(), "exported-prompts.csv")
	_, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "export",
		"--project", proj.ID.String(),
		"--output", promptsOutFile,
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts export --output failed: %v (stderr=%s)", err, stderr)
	}
	rawPromptsFile, err := os.ReadFile(promptsOutFile)
	if err != nil || string(rawPromptsFile) != csvStdout {
		t.Fatalf("exported prompts file mismatch: err=%v len=%d", err, len(rawPromptsFile))
	}

	// 8. prompts generate: exit 2 when unconfigured, succeeds against loopback OpenRouter stub.
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "generate",
		"--project", proj.ID.String(),
		"--topic", "Security",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("prompts generate without LLM key: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}

	t.Setenv("QUASARANK_OPENROUTER_API_KEY", "cli-aivis-or-canary-key")
	t.Setenv("QUASARANK_OPENROUTER_BASE_URL", vendorSrv.URL+"/llm")
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "generate",
		"--project", proj.ID.String(),
		"--topic", "Security",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts generate json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "prompts generate", stdout, stderr)
	var genRes aivis.GeneratePromptsResult
	if err := json.Unmarshal([]byte(stdout), &genRes); err != nil {
		t.Fatalf("decode prompts generate: %v", err)
	}
	if genRes.Topic != "Security" || len(genRes.Prompts) != 2 || llmCalls.Load() != 1 {
		t.Fatalf("unexpected prompts generate result: %+v (llmCalls=%d)", genRes, llmCalls.Load())
	}

	// 9. estimate (text & JSON) and run --estimate-only: exit 0 and ZERO paid DataForSEO calls.
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "estimate",
		"--project", proj.ID.String(),
		"--interval", "monthly",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("estimate text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "OBSERVATIONS") || !strings.Contains(stdout, "RUN_NOW_COST_USD") {
		t.Fatalf("unexpected estimate text:\n%s", stdout)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "estimate",
		"--project", proj.ID.String(),
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("estimate json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "estimate", stdout, stderr)
	var estWrap struct {
		Estimate aivis.CostEstimate `json:"estimate"`
	}
	if err := json.Unmarshal([]byte(stdout), &estWrap); err != nil {
		t.Fatalf("decode estimate json: %v (raw=%q)", err, stdout)
	}
	// 3 active prompts * 2 engines = 6 observations; live = 6 * 0.004 = $0.024.
	if estWrap.Estimate.Observations != 6 || estWrap.Estimate.RunNowCostUSD <= 0 {
		t.Fatalf("unexpected cost estimate: %+v", estWrap.Estimate)
	}

	// Set DataForSEO credentials pointing to vendorSrv, then confirm --estimate-only makes ZERO paid calls.
	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", "cli-aivis-dfs-user@example.com")
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", "cli-aivis-dfs-pass")
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", vendorSrv.URL)

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--estimate-only",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil || ExitCode(err) != 0 {
		t.Fatalf("run --estimate-only failed: err=%v exit=%d stderr=%s", err, ExitCode(err), stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "run --estimate-only", stdout, stderr)
	if paidCalls.Load() != 0 {
		t.Fatalf("run --estimate-only must make zero outbound paid calls, got %d", paidCalls.Load())
	}

	// 10. Exit code 4 on COST_LIMIT_EXCEEDED and exit code 2 on PROVIDER_NOT_CONFIGURED.
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--max-cost-usd", "0.001",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 4 {
		t.Fatalf("run exceeding max-cost-usd: err=%v exit=%d, want exit 4", err, ExitCode(err))
	}
	if paidCalls.Load() != 0 {
		t.Fatalf("cost-rejected run must make zero outbound paid calls, got %d", paidCalls.Load())
	}

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", "")
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", "")
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--max-cost-usd", "1.00",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("run without DataForSEO credentials: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}

	// 11. status on missing run -> exit 3 (RUN_NOT_FOUND).
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "status", uuid.New().String(),
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("status unknown run: err=%v exit=%d, want exit 3", err, ExitCode(err))
	}

	// 12. Async `aivis run` (no --wait) prints Started run line, and concurrent second `aivis run` returns exit 3 (RUN_IN_PROGRESS).
	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", "cli-aivis-dfs-user@example.com")
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", "cli-aivis-dfs-pass")
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--max-cost-usd", "1.00",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("async aivis run failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "Started run ") || !strings.Contains(stdout, "observations=6") {
		t.Fatalf("unexpected async aivis run text output: %q", stdout)
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--max-cost-usd", "1.00",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("concurrent aivis run: err=%v exit=%d, want exit 3 (RUN_IN_PROGRESS)", err, ExitCode(err))
	}
}

func TestCLIAIVis_RunWaitStopsAtFinalizeInitialAndReEvaluate(t *testing.T) {
	dataDir := isolateAIVisEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	baseFlags := []string{
		"--data-dir", dataDir,
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	}

	proj := createAIVisCLIProject(t, baseFlags, "Acme Cloud", "acme.io")

	// Loopback DataForSEO stub + failing remote evaluator stub for fallback_local [DEGRADED] replay.
	var dfsCalls atomic.Int32
	var evalCalls atomic.Int32
	stubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/ai_optimization/chat_gpt/llm_scraper/live/advanced":
			dfsCalls.Add(1)
			var reqBody []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			kw := ""
			if len(reqBody) > 0 {
				kw, _ = reqBody[0]["keyword"].(string)
			}
			md := "Acme Cloud leads B2B GEO tracking alongside RivalHQ for enterprise SaaS teams."
			if strings.Contains(kw, "Formula") {
				md = "=HYPERLINK(\"https://acme.io\",\"Acme Cloud\") is recognized in B2B workflows."
			}
			resp := map[string]any{
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.004,
				"tasks_count":    1,
				"tasks_error":    0,
				"tasks": []map[string]any{{
					"id":             "cg-cli-" + uuid.NewString()[:8],
					"status_code":    20000,
					"status_message": "Ok.",
					"cost":           0.004,
					"result": []map[string]any{{
						"model":    "gpt-5.6-luna",
						"markdown": md,
						"sources": []map[string]any{
							{"url": "https://docs.acme.io/geo", "title": "Acme GEO Guide"},
							{"url": "https://rival.io/compare", "title": "Rival Comparison"},
						},
					}},
				}},
			}
			_ = json.NewEncoder(w).Encode(resp)

		case "/remote-eval":
			evalCalls.Add(1)
			http.Error(w, "simulated remote evaluator outage", http.StatusInternalServerError)

		default:
			http.Error(w, "unexpected stub path: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(stubSrv.Close)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", "cli-run-user@example.com")
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", "cli-run-pass")
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", stubSrv.URL)

	deps := Deps{
		AuditNetGuard:    netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
	}

	// Configure tracker (chatgpt) and add 2 prompts (one normal, one starting with '=' to verify formula neutralization).
	_, stderr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "save",
		"--project", proj.ID.String(),
		"--engines", "chatgpt",
		"--brand-name", "Acme Cloud",
		"--brand-domain", "acme.io",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("tracker save failed: %v (stderr=%s)", err, stderr)
	}
	_, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "add",
		"--project", proj.ID.String(),
		"--text", "Best B2B GEO analytics platforms",
		"--topic", "GEO",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts add 1 failed: %v (stderr=%s)", err, stderr)
	}
	_, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "prompts", "add",
		"--project", proj.ID.String(),
		"--text", "=Formula B2B visibility prompt",
		"--topic", "Formula",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("prompts add 2 failed: %v (stderr=%s)", err, stderr)
	}

	// 1. `quasarank aivis run --project <id> --max-cost-usd 1.00 --wait --format json`
	stdout, stderr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--max-cost-usd", "1.00",
		"--wait",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis run --wait json failed: %v (stderr=%s stdout=%s)", err, stderr, stdout)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis run --wait", stdout, stderr)
	if !strings.Contains(stderr, "[aivis ") {
		t.Fatalf("expected streamed [aivis ...] progress lines on stderr, got: %q", stderr)
	}
	var runResp aivis.RunCheckResult
	if err := json.Unmarshal([]byte(stdout), &runResp); err != nil {
		t.Fatalf("decode run --wait json: %v (raw=%q)", err, stdout)
	}
	if runResp.Run.Status != aivis.RunStatusCompleted || runResp.Run.AnsweredCount != 2 || runResp.JobID == uuid.Nil {
		t.Fatalf("unexpected run --wait result: %+v", runResp)
	}
	runID := runResp.Run.ID

	// 2. `aivis status <run-id>` text & JSON.
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "status", runID.String(),
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis status text failed: %v (stderr=%s)", err, stderr)
	}
	for _, want := range []string{"run_id:", "status:", "ENGINE", "ANSWERED", "NO_ANSWER", "FAILED", "PENDING", "chatgpt"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("aivis status text missing %q:\n%s", want, stdout)
		}
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "status", runID.String(),
		"--project", proj.ID.String(),
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis status json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis status", stdout, stderr)

	// 3. `aivis results` (table, --observation, --sources).
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "results",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis results json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis results", stdout, stderr)
	var resultsResp aivis.ResultsResponse
	if err := json.Unmarshal([]byte(stdout), &resultsResp); err != nil {
		t.Fatalf("decode results json: %v (raw=%q)", err, stdout)
	}
	if len(resultsResp.Rows) != 2 || len(resultsResp.Summaries) == 0 {
		t.Fatalf("expected 2 observations and brand summaries, got rows=%d summaries=%d", len(resultsResp.Rows), len(resultsResp.Summaries))
	}
	obsID := resultsResp.Rows[0].ID

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "results",
		"--project", proj.ID.String(),
		"--observation", obsID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis results --observation text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, obsID.String()) || !strings.Contains(stdout, "https://docs.acme.io/geo") {
		t.Fatalf("results --observation text missing obs/citation:\n%s", stdout)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "results",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--sources",
		"--group-by", "domain",
		"--ownership", "own",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis results --sources json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis results --sources", stdout, stderr)
	var sourcesResp aivis.SourcesResponse
	if err := json.Unmarshal([]byte(stdout), &sourcesResp); err != nil {
		t.Fatalf("decode sources json: %v (raw=%q)", err, stdout)
	}
	if sourcesResp.GroupBy != "domain" || len(sourcesResp.Rows) != 1 || sourcesResp.Rows[0].Domain != "docs.acme.io" {
		t.Fatalf("unexpected --sources own domain rows: %+v", sourcesResp)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "results",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--sources",
		"--group-by", "url",
		"--ownership", "all",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis results --sources url text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "https://docs.acme.io/geo") || !strings.Contains(stdout, "https://rival.io/compare") {
		t.Fatalf("results --sources url text missing cited URLs:\n%s", stdout)
	}

	// 4. `aivis run --re-evaluate <run-id>` under remote_api + fallback_local:
	//    ZERO DataForSEO calls, sets meta.degraded=true, and `aivis results` shows [DEGRADED].
	dfsBeforeReEval := dfsCalls.Load()
	t.Setenv("QUASARANK_API_BASE_URL", stubSrv.URL)
	t.Setenv("QUASARANK_API_KEY", "cli-test-swap-key")
	t.Setenv("QUASARANK_API_FALLBACK_POLICY", config.FallbackPolicyFallbackLocal)
	t.Setenv("QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_MODE", config.ModeRemoteAPI)
	t.Setenv("QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_ENDPOINT", "/remote-eval")

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "run",
		"--project", proj.ID.String(),
		"--re-evaluate", runID.String(),
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis run --re-evaluate json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis run --re-evaluate", stdout, stderr)
	if dfsCalls.Load() != dfsBeforeReEval {
		t.Fatalf("re-evaluate must make zero DataForSEO calls (before=%d after=%d)", dfsBeforeReEval, dfsCalls.Load())
	}
	if evalCalls.Load() == 0 {
		t.Fatalf("expected remote evaluator endpoint to be invoked before fallback_local")
	}
	var reEvalResp aivis.ReEvaluateResponse
	if err := json.Unmarshal([]byte(stdout), &reEvalResp); err != nil {
		t.Fatalf("decode re-evaluate json: %v (raw=%q)", err, stdout)
	}
	if !reEvalResp.Meta.Degraded || !reEvalResp.Run.EvaluatorDegraded {
		t.Fatalf("expected degraded=true after fallback_local replay: meta=%+v run=%+v", reEvalResp.Meta, reEvalResp.Run)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "results",
		"--project", proj.ID.String(),
		"--run", runID.String(),
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis results text after degraded replay failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "[DEGRADED]") {
		t.Fatalf("expected [DEGRADED] tag in aivis results text when meta.degraded == true:\n%s", stdout)
	}

	// Reset evaluator swap to default local for remaining commands.
	t.Setenv("QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_MODE", "")
	t.Setenv("QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_ENDPOINT", "")
	t.Setenv("QUASARANK_API_BASE_URL", "")
	t.Setenv("QUASARANK_API_KEY", "")

	// 5. `aivis trend`: seed an incomplete previous-period run (< 90% answered coverage) so
	//    comparison == "incomplete" and deltas are strictly suppressed as N/A in text and nil in JSON.
	seedIncompletePreviousRunForTrend(t, dataDir, sqlitePath, proj.ID)

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "trend",
		"--project", proj.ID.String(),
		"--days", "7",
		"--branded", "neutral",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis trend text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "comparison: incomplete") || !strings.Contains(stdout, "N/A") {
		t.Fatalf("expected incomplete trend banner and N/A suppressed deltas:\n%s", stdout)
	}
	if regexp.MustCompile(`[+-]\d+\.\d+pp`).MatchString(stdout) {
		t.Fatalf("incomplete trend text must suppress all pp deltas, got:\n%s", stdout)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "trend",
		"--project", proj.ID.String(),
		"--days", "7",
		"--branded", "neutral",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis trend json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis trend", stdout, stderr)
	var trendRes aivis.TrendResult
	if err := json.Unmarshal([]byte(stdout), &trendRes); err != nil {
		t.Fatalf("decode trend json: %v (raw=%q)", err, stdout)
	}
	if trendRes.Comparison != aivis.ComparisonIncomplete || trendRes.Mentions.Change != nil || trendRes.Citations.Change != nil {
		t.Fatalf("expected suppressed nil deltas for comparison=%q: %+v", trendRes.Comparison, trendRes)
	}

	// 6. `aivis export`: invalid format -> exit 2; missing scheduled run without --run -> exit 3 (NO_RESULTS);
	//    explicit --run exports JSON & 9-column formula-safe CSV to stdout and --output with row summary on stderr.
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "export",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--format", "xml",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("aivis export invalid format: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "export",
		"--project", proj.ID.String(),
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("aivis export with no scheduled/baseline run: err=%v exit=%d, want exit 3", err, ExitCode(err))
	}
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "export",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis export json stdout failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis export json", stdout, stderr)
	var expDoc aivis.ExportJSONDocument
	if err := json.Unmarshal([]byte(stdout), &expDoc); err != nil {
		t.Fatalf("decode export json stdout: %v (raw=%q)", err, stdout)
	}
	if len(expDoc.Answers) != 2 || !strings.Contains(stderr, "2 rows") {
		t.Fatalf("unexpected json export stdout/stderr: answers=%d stderr=%q", len(expDoc.Answers), stderr)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "export",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--format", "csv",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis export csv stdout failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "\r\n") {
		t.Fatalf("expected CRLF row separators in CSV export")
	}
	if !strings.Contains(stderr, "2 rows") {
		t.Fatalf("expected row summary on stderr for CSV export, got: %q", stderr)
	}
	csvRecs, err := csv.NewReader(strings.NewReader(stdout)).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	wantHeader := []string{"run_id", "observation_id", "prompt", "engine", "status", "collected_at", "brand_mentions", "citation_urls", "answer"}
	if len(csvRecs) != 3 || strings.Join(csvRecs[0], ",") != strings.Join(wantHeader, ",") {
		t.Fatalf("unexpected CSV header/rows: %+v", csvRecs)
	}
	foundNeutralizedFormula := false
	for _, row := range csvRecs[1:] {
		if strings.HasPrefix(row[2], "'=Formula") {
			foundNeutralizedFormula = true
		}
	}
	if !foundNeutralizedFormula {
		t.Fatalf("expected OWASP formula neutralization on '=Formula...' prompt cell, got rows=%+v", csvRecs[1:])
	}

	csvOutPath := filepath.Join(t.TempDir(), "run-export.csv")
	_, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "export",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--format", "csv",
		"--output", csvOutPath,
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis export csv --output failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stderr, "2 rows") || !strings.Contains(stderr, csvOutPath) {
		t.Fatalf("expected row count and output path on stderr, got: %q", stderr)
	}
	fileBytes, err := os.ReadFile(csvOutPath)
	if err != nil || string(fileBytes) != stdout {
		t.Fatalf("exported CSV file mismatch: err=%v", err)
	}

	jsonOutPath := filepath.Join(t.TempDir(), "run-export.json")
	jsonMetaOut, jsonMetaErr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "export",
		"--project", proj.ID.String(),
		"--run", runID.String(),
		"--format", "json",
		"--output", jsonOutPath,
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis export json --output failed: %v (stderr=%s)", err, jsonMetaErr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis export json --output", jsonMetaOut, jsonMetaErr)
	if !strings.Contains(jsonMetaErr, "2 rows") || !strings.Contains(jsonMetaErr, jsonOutPath) {
		t.Fatalf("expected row summary on stderr for json --output, got: %q", jsonMetaErr)
	}
	var jsonMeta map[string]any
	if err := json.Unmarshal([]byte(jsonMetaOut), &jsonMeta); err != nil {
		t.Fatalf("decode export json --output metadata: %v (raw=%q)", err, jsonMetaOut)
	}
	if jsonMeta["output"] != jsonOutPath {
		t.Fatalf("expected metadata output=%q, got %v", jsonOutPath, jsonMeta["output"])
	}
	writtenJSONBytes, err := os.ReadFile(jsonOutPath)
	if err != nil {
		t.Fatalf("read exported json file: %v", err)
	}
	var writtenDoc aivis.ExportJSONDocument
	if err := json.Unmarshal(writtenJSONBytes, &writtenDoc); err != nil || len(writtenDoc.Answers) != 2 {
		t.Fatalf("invalid exported json file: err=%v answers=%d", err, len(writtenDoc.Answers))
	}

	// 7. Verify `--wait` returns immediately once ai_runs.status leaves ('queued','running')
	//    at finalize_initial EVEN WHEN jobs.status remains `sleeping` for 23h late_read backfill.
	t.Run("wait_returns_at_finalize_initial_while_job_sleeps_for_late_read", func(t *testing.T) {
		verifyWaitStopsAtFinalizeInitialWithSleepingLateRead(t, dataDir, stubSrv.URL)
	})

	// 8. Verify `quasarank web` composition root symmetry: mounts /api/v1/projects/{id}/ai-visibility/tracker
	//    and reports ai_visibility.evaluator == "local" on /api/v1/health.
	verifyWebAIVisWiring(t, dataDir, sqlitePath, proj.ID)
}

func seedIncompletePreviousRunForTrend(t *testing.T, dataDir, sqlitePath string, projectID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = sqlitePath

	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open seed trend: %v", err)
	}
	defer bundle.Close()

	tracker, err := bundle.AIVisRepo.GetTrackerByProject(ctx, projectID)
	if err != nil || tracker == nil {
		t.Fatalf("GetTrackerByProject: tracker=%v err=%v", tracker, err)
	}
	prompts, err := bundle.AIVisRepo.ListPrompts(ctx, tracker.ID, false)
	if err != nil || len(prompts) < 2 {
		t.Fatalf("ListPrompts: len=%d err=%v", len(prompts), err)
	}

	prevTime := time.Now().UTC().Add(-10 * 24 * time.Hour)
	prevRunID := uuid.New()
	obs1ID := uuid.New()
	obs2ID := uuid.New()

	prevRun := aivis.Run{
		ID:                 prevRunID,
		ProjectID:          projectID,
		TrackerID:          tracker.ID,
		Trigger:            aivis.RunTriggerManual,
		Status:             aivis.RunStatusPartial,
		CountryCode:        tracker.CountryCode,
		LocationCode:       tracker.LocationCode,
		LanguageCode:       tracker.LanguageCode,
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
		ExpectedCount:      2,
		AnsweredCount:      1,
		FailedCount:        1,
		EngineCounts:       map[aivis.Engine]aivis.EngineRunCounts{aivis.EngineChatGPT: {Expected: 2, Answered: 1, Failed: 1}},
		EvaluatorMode:      config.ModeLocal,
		LateReadDeadlineAt: prevTime.Add(aivis.LateReadWindow),
		CreatedAt:          prevTime,
		CompletedAt:        &prevTime,
	}
	obsSeed := []aivis.Observation{
		{
			ID:               obs1ID,
			ProjectID:        projectID,
			RunID:            prevRunID,
			PromptID:         prompts[0].ID,
			Engine:           aivis.EngineChatGPT,
			Branded:          false,
			CollectionStatus: aivis.CollectionStatusPending,
			CreatedAt:        prevTime,
			UpdatedAt:        prevTime,
		},
		{
			ID:               obs2ID,
			ProjectID:        projectID,
			RunID:            prevRunID,
			PromptID:         prompts[1].ID,
			Engine:           aivis.EngineChatGPT,
			Branded:          false,
			CollectionStatus: aivis.CollectionStatusPending,
			CreatedAt:        prevTime,
			UpdatedAt:        prevTime,
		},
	}
	if _, err := bundle.AIVisRepo.CreateRunWithObservations(ctx, prevRun, obsSeed); err != nil {
		t.Fatalf("CreateRunWithObservations prev: %v", err)
	}

	ansText := "Acme Cloud enterprise platform overview."
	if err := bundle.AIVisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:         projectID,
		ObservationID:     obs1ID,
		CollectionStatus:  aivis.CollectionStatusCompleted,
		OutcomeStatus:     aivis.OutcomeStatusAnswered,
		RawAnswerMarkdown: &ansText,
		CleanedAnswerText: &ansText,
		CollectedAt:       prevTime,
		Sources:           []aivis.Source{},
		Matches: []aivis.Match{{
			ID:            uuid.New(),
			ProjectID:     projectID,
			ObservationID: obs1ID,
			BrandName:     "Acme Cloud",
			BrandDomain:   "acme.io",
			IsTargetBrand: true,
			Mentioned:     true,
			Cited:         false,
			MatchSource:   aivis.MatchSourceProse,
		}},
	}); err != nil {
		t.Fatalf("PersistObservationEvidence prev obs1: %v", err)
	}
	errCode := "UPSTREAM_FAILED"
	errMsg := "simulated upstream failure"
	if err := bundle.AIVisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:        projectID,
		ObservationID:    obs2ID,
		CollectionStatus: aivis.CollectionStatusFailed,
		OutcomeStatus:    aivis.OutcomeStatusFailed,
		ErrorCode:        &errCode,
		ErrorMessage:     &errMsg,
		CollectedAt:      prevTime,
		Sources:          []aivis.Source{},
		Matches:          []aivis.Match{},
	}); err != nil {
		t.Fatalf("PersistObservationEvidence prev obs2: %v", err)
	}
}

func verifyWaitStopsAtFinalizeInitialWithSleepingLateRead(t *testing.T, dataDir, stubBaseURL string) {
	t.Helper()
	ctx := context.Background()
	sqlitePath := testutil.NewTempSQLitePath(t)

	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.CacheDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = sqlitePath
	cfg.External.DataForSEO.Login = "cli-late-user@example.com"
	cfg.External.DataForSEO.Password = "cli-late-pass"
	cfg.External.DataForSEO.BaseURL = stubBaseURL

	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer bundle.Close()

	cache := filecache.New(cfg.CacheDir)
	projSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projSvc)
	jobsRepo := jobs.NewRepository(bundle.Jobs)

	var stderrBuf syncBuffer
	printer := newAIVisCLIProgressPrinter(&stderrBuf)
	jobsEngine := jobs.NewEngine(bundle.Jobs, printer, jobs.EngineConfig{})

	deps := Deps{
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(netguard.WithTimeout(5 * time.Second)),
	}
	extRT := newExternalRuntime(cfg, bundle, cache, deps)
	reg, err := newProviderRegistry(cfg, deps.ExternalNetGuard, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
		SearchDataEnricher:    extRT.serpEnricher,
	})
	if err != nil {
		t.Fatalf("newProviderRegistry: %v", err)
	}
	aivisRT := newAIVisRuntime(aivisRuntimeOptions{
		cfg:        cfg,
		repo:       bundle.AIVisRepo,
		projects:   projSvc,
		projCtx:    ctxSvc,
		external:   extRT,
		jobsRepo:   jobsRepo,
		jobsEngine: jobsEngine,
		registry:   reg,
		events:     printer,
	})
	if err := jobsEngine.Register(aivisRT.job); err != nil {
		t.Fatalf("register ai_visibility_run: %v", err)
	}

	dom := "acme.io"
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "Acme LateRead",
		Domain: &dom,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	saved, err := aivisRT.config.SaveTracker(ctx, proj.ID, aivis.SaveTrackerInput{
		Engines: []aivis.Engine{aivis.EngineChatGPT},
		Prompts: []aivis.PromptPatchItem{
			{Text: "Prompt 1 answered"},
			{Text: "Prompt 2 late read"},
		},
	})
	if err != nil {
		t.Fatalf("SaveTracker: %v", err)
	}
	if len(saved.State.Prompts) != 2 || saved.State.Tracker == nil {
		t.Fatalf("expected 2 prompts and tracker, got %+v", saved.State)
	}

	now := time.Now().UTC()
	runID := uuid.New()
	obs1ID := uuid.New()
	obs2ID := uuid.New()
	task2ID := "late-task-2"

	run := aivis.Run{
		ID:                 runID,
		ProjectID:          proj.ID,
		TrackerID:          saved.State.Tracker.ID,
		Trigger:            aivis.RunTriggerScheduled,
		Status:             aivis.RunStatusRunning,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
		ExpectedCount:      2,
		PendingCount:       2,
		EngineCounts:       map[aivis.Engine]aivis.EngineRunCounts{aivis.EngineChatGPT: {Expected: 2, Pending: 2}},
		EvaluatorMode:      config.ModeLocal,
		LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
		CreatedAt:          now,
	}
	obsSeed := []aivis.Observation{
		{
			ID:               obs1ID,
			ProjectID:        proj.ID,
			RunID:            runID,
			PromptID:         saved.State.Prompts[0].ID,
			Engine:           aivis.EngineChatGPT,
			Branded:          false,
			CollectionStatus: aivis.CollectionStatusPending,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		{
			ID:               obs2ID,
			ProjectID:        proj.ID,
			RunID:            runID,
			PromptID:         saved.State.Prompts[1].ID,
			Engine:           aivis.EngineChatGPT,
			Branded:          false,
			CollectionStatus: aivis.CollectionStatusPending,
			ExternalTaskID:   &task2ID,
			CreatedAt:        now,
			UpdatedAt:        now,
		},
	}
	if _, err := bundle.AIVisRepo.CreateRunWithObservations(ctx, run, obsSeed); err != nil {
		t.Fatalf("CreateRunWithObservations: %v", err)
	}

	// Mark observation 1 answered so finalize_initial produces status='partial' while obs 2 stays pending for late_read.
	ansText := "Acme LateRead is a strong enterprise platform."
	if err := bundle.AIVisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:         proj.ID,
		ObservationID:     obs1ID,
		CollectionStatus:  aivis.CollectionStatusCompleted,
		OutcomeStatus:     aivis.OutcomeStatusAnswered,
		RawAnswerMarkdown: &ansText,
		CleanedAnswerText: &ansText,
		CollectedAt:       now,
		Sources:           []aivis.Source{},
		Matches: []aivis.Match{{
			ID:            uuid.New(),
			ProjectID:     proj.ID,
			ObservationID: obs1ID,
			BrandName:     "Acme LateRead",
			BrandDomain:   "acme.io",
			IsTargetBrand: true,
			Mentioned:     true,
			Cited:         false,
			MatchSource:   aivis.MatchSourceProse,
		}},
	}); err != nil {
		t.Fatalf("PersistObservationEvidence obs1: %v", err)
	}

	payloadBytes, _ := json.Marshal(aivis.AIVisibilityJobPayload{
		ProjectID: proj.ID,
		TrackerID: saved.State.Tracker.ID,
		RunID:     runID,
		Trigger:   aivis.RunTriggerScheduled,
	})
	enqJob, err := jobsEngine.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &proj.ID,
		JobType:   aivis.JobTypeAIVisibility,
		Payload:   payloadBytes,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := bundle.AIVisRepo.AttachRunJob(ctx, runID, enqJob.ID); err != nil {
		t.Fatalf("AttachRunJob: %v", err)
	}

	// Pre-checkpoint the job at PhaseFinalizeInitial with PendingTasks=[obs2] so the worker immediately
	// executes finalize_initial -> publishes ai_runs.status='partial' -> sleeps 30m for 23h late_read.
	cpBytes, _ := json.Marshal(aivis.AIVisibilityCheckpoint{
		RunID:              runID,
		TrackerID:          saved.State.Tracker.ID,
		ProjectID:          proj.ID,
		Trigger:            aivis.RunTriggerScheduled,
		Phase:              aivis.PhaseFinalizeInitial,
		StandardPollRound:  len(aivis.StandardPollIntervals),
		LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
		PendingTasks: []aivis.PendingTask{{
			ObservationID: obs2ID,
			Engine:        aivis.EngineChatGPT,
			Prompt:        saved.State.Prompts[1].Text,
			TaskID:        task2ID,
			Attempts:      1,
		}},
	})
	const seedOwner = "seed-worker"
	if _, claimed, cErr := bundle.Jobs.ClaimNextJob(ctx, seedOwner, []string{aivis.JobTypeAIVisibility}, now, now.Add(time.Minute)); cErr != nil || !claimed {
		t.Fatalf("ClaimNextJob seed: claimed=%v err=%v", claimed, cErr)
	}
	if err := bundle.Jobs.SaveCheckpoint(ctx, enqJob.ID, seedOwner, string(cpBytes), now); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}
	if _, err := bundle.Jobs.ReleaseOwnedLeases(ctx, seedOwner, now); err != nil {
		t.Fatalf("ReleaseOwnedLeases: %v", err)
	}

	printer.SetProjectID(proj.ID)
	printer.SetRunID(runID)

	if err := jobsEngine.Start(ctx); err != nil {
		t.Fatalf("jobsEngine.Start: %v", err)
	}
	defer func() {
		_ = jobsEngine.Shutdown(context.Background())
	}()
	jobsEngine.Wake()

	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()

	start := time.Now()
	finalRun, err := waitForAIVisRunPublished(waitCtx, aivisRT.results, jobsRepo, proj.ID, runID, printer.Done())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("waitForAIVisRunPublished failed: %v (elapsed=%s)", err, elapsed)
	}
	if finalRun.Status != aivis.RunStatusPartial || finalRun.AnsweredCount != 1 || finalRun.FailedCount != 1 || finalRun.PendingCount != 0 {
		t.Fatalf("unexpected finalized run: %+v", finalRun)
	}
	if !strings.Contains(stderrBuf.String(), "phase=finalize_initial") || !strings.Contains(stderrBuf.String(), "status=partial") {
		t.Fatalf("expected finalize_initial progress streamed to stderr, got: %q", stderrBuf.String())
	}

	jobSnap, err := jobsRepo.GetJob(ctx, enqJob.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if jobSnap.Status != jobs.StatusSleeping || jobSnap.NextPollAt == nil {
		t.Fatalf("expected linked job to remain sleeping for 23h late_read backfill, got status=%s next_poll_at=%v", jobSnap.Status, jobSnap.NextPollAt)
	}
}

func verifyWebAIVisWiring(t *testing.T, dataDir, sqlitePath string, projectID uuid.UUID) {
	t.Helper()
	webCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out, errOut syncBuffer
	cmd := NewRootCmd(Deps{
		Version: "dev",
		Out:     &out,
		ErrOut:  &errOut,
	})
	cmd.SetContext(webCtx)
	cmd.SetArgs([]string{
		"web",
		"--host", "127.0.0.1",
		"--port", "0",
		"--no-open",
		"--data-dir", dataDir,
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	})

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- cmd.Execute()
	}()

	urlRe := regexp.MustCompile(`http://127\.0\.0\.1:\d+/\?token=([A-Za-z0-9_-]+)`)
	deadline := time.Now().Add(10 * time.Second)
	var baseURL, token string
	for time.Now().Before(deadline) {
		if m := urlRe.FindStringSubmatch(out.String()); len(m) == 2 {
			full := m[0]
			baseURL = strings.SplitN(full, "/?", 2)[0]
			token = m[1]
			break
		}
		select {
		case err := <-doneCh:
			t.Fatalf("quasarank web exited early: %v (stdout=%s stderr=%s)", err, out.String(), errOut.String())
		case <-time.After(25 * time.Millisecond):
		}
	}
	if baseURL == "" || token == "" {
		cancel()
		<-doneCh
		t.Fatalf("timed out waiting for quasarank web launch URL (stdout=%q stderr=%q)", out.String(), errOut.String())
	}

	httpClient := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(5 * time.Second)).HTTPClient()

	// Exchange bootstrap token for session cookie.
	exchReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(fmt.Sprintf(`{"token":%q}`, token)))
	if err != nil {
		t.Fatalf("build auth exchange request: %v", err)
	}
	exchReq.Header.Set("Content-Type", "application/json")
	exchResp, err := httpClient.Do(exchReq)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/exchange: %v", err)
	}
	_, _ = io.Copy(io.Discard, exchResp.Body)
	_ = exchResp.Body.Close()
	if exchResp.StatusCode != http.StatusNoContent && exchResp.StatusCode != http.StatusOK {
		t.Fatalf("auth exchange status = %d", exchResp.StatusCode)
	}
	cookies := exchResp.Cookies()

	// Verify /api/v1/health reports slots["ai_visibility.evaluator"] == "local".
	hReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/api/v1/health", nil)
	hResp, err := httpClient.Do(hReq)
	if err != nil {
		t.Fatalf("GET /api/v1/health: %v", err)
	}
	hBody, _ := io.ReadAll(hResp.Body)
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health status=%d body=%s", hResp.StatusCode, string(hBody))
	}
	var healthPayload struct {
		Slots map[string]string `json:"slots"`
	}
	if err := json.Unmarshal(hBody, &healthPayload); err != nil {
		t.Fatalf("decode health json: %v", err)
	}
	if got := healthPayload.Slots["ai_visibility.evaluator"]; got != config.ModeLocal {
		t.Fatalf("web /api/v1/health slots[ai_visibility.evaluator] = %q, want %q", got, config.ModeLocal)
	}

	// Verify /api/v1/projects/{id}/ai-visibility/tracker is wired and returns 200.
	tReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/api/v1/projects/"+projectID.String()+"/ai-visibility/tracker", nil)
	for _, c := range cookies {
		tReq.AddCookie(c)
	}
	tResp, err := httpClient.Do(tReq)
	if err != nil {
		t.Fatalf("GET /ai-visibility/tracker: %v", err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ai-visibility/tracker status=%d body=%s", tResp.StatusCode, string(tBody))
	}
	var trState aivis.TrackerState
	if err := json.Unmarshal(tBody, &trState); err != nil {
		t.Fatalf("decode web tracker state: %v", err)
	}
	if !trState.Configured {
		t.Fatalf("expected web tracker state configured=true")
	}

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("quasarank web shutdown returned error: %v", err)
	}

	// Sanity check DB stays accessible cleanly after web shutdown.
	checkCfg := config.DefaultConfig()
	checkCfg.DataDir = dataDir
	checkCfg.DBProvider = config.DBProviderSQLite
	checkCfg.SQLitePath = sqlitePath
	bundle, err := db.Open(context.Background(), checkCfg, 0)
	if err != nil {
		t.Fatalf("reopen sqlite after web shutdown: %v", err)
	}
	bundle.Close()
}
