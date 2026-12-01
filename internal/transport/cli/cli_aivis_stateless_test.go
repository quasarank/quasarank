package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/aivis"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func TestCLIAIVisStateless_ExploreResearchBrandTextJSONAndEstimateOnly(t *testing.T) {
	dataDir := isolateAIVisEnv(t)
	cacheDir := t.TempDir()
	sqlitePath := testutil.NewTempSQLitePath(t)
	baseFlags := []string{
		"--data-dir", dataDir,
		"--cache-dir", cacheDir,
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	}

	var (
		dfsPaidCalls atomic.Int32
		llmCalls     atomic.Int32
	)
	vendorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/ai_optimization/chat_gpt/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"m1","status_code":20000,"status_message":"Ok.","cost":0,"result":[{"model_name":"gpt-5.4","web_search_supported":true}]}]}`))
		case "/v3/ai_optimization/gemini/llm_responses/models":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"m2","status_code":20000,"status_message":"Ok.","cost":0,"result":[{"model_name":"gemini-3.5-flash","web_search_supported":true}]}]}`))
		case "/v3/ai_optimization/chat_gpt/llm_responses/live":
			dfsPaidCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.06,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"cg-1","status_code":20000,"status_message":"Ok.","cost":0.06,"result":[{"model_name":"gpt-5.4","output_tokens":160,"web_search":true,"fan_out_queries":["best b2b saas crm"],"items":[{"type":"message","sections":[{"text":"Acme is a leading B2B SaaS CRM platform for revenue teams.","annotations":[{"url":"https://acme.io/platform","title":"Acme Platform"}]}]}]}]}]}`))
		case "/v3/ai_optimization/gemini/llm_responses/live":
			dfsPaidCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.05,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"gm-1","status_code":20000,"status_message":"Ok.","cost":0.05,"result":[{"model_name":"gemini-3.5-flash","output_tokens":145,"web_search":true,"fan_out_queries":["enterprise b2b crm comparison"],"items":[{"type":"message","sections":[{"text":"Acme and Rival are widely evaluated B2B SaaS CRMs.","annotations":[{"url":"https://acme.io/docs","title":"Acme Docs"}]}]}]}]}]}`))
		case "/v3/ai_optimization/llm_mentions/search/live":
			dfsPaidCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.20,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ms-1","status_code":20000,"status_message":"Ok.","cost":0.20,"result":[{"items":[{"platform":"chat_gpt","question":"best B2B SaaS CRM in 2025","answer":"Acme helps B2B SaaS teams manage pipelines.","ai_search_volume":920,"sources":[{"url":"https://acme.io/crm","title":"Acme CRM"}],"brand_entities":[{"title":"Acme"},{"title":"Rival"}]},{"platform":"chat_gpt","question":"the best B2B SaaS CRMs for 2026","answer":"Acme is strong for B2B RevOps.","ai_search_volume":410,"sources":[{"url":"https://rival.io/crm","title":"Rival CRM"}],"brand_entities":[{"title":"Acme"},{"title":"Rival"}]}]}]}]}`))
		case "/v3/ai_optimization/llm_mentions/aggregated_metrics/live":
			dfsPaidCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.101,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"agg-1","status_code":20000,"status_message":"Ok.","cost":0.101,"result":[{"total":{"mentions":20,"impressions":1100}}]}]}`))
		case "/v3/ai_optimization/llm_mentions/top_pages/live":
			dfsPaidCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.101,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"tp-1","status_code":20000,"status_message":"Ok.","cost":0.101,"result":[{"items":[{"url":"https://acme.io/crm","domain":"acme.io","title":"Acme CRM","mentions":14,"sample_prompts":["best b2b saas crm"]}]}]}]}`))
		case "/v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live":
			dfsPaidCalls.Add(1)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.101,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"ca-1","status_code":20000,"status_message":"Ok.","cost":0.101,"result":[{"items":{"acme.io":{"mentions":20},"rival.io":{"mentions":5}}}]}]}`))
		case "/llm/chat/completions":
			llmCalls.Add(1)
			var reqBody struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			content := `{"relevant":[0,1]}`
			if len(reqBody.Messages) > 0 && strings.Contains(strings.ToLower(reqBody.Messages[0].Content), "suggestedtopics") {
				content = `{"suggestedTopics":[{"name":"B2B CRM","prompts":["best b2b crm for saas","enterprise crm comparison"]}]}`
			}
			payload := map[string]any{
				"id":    "chatcmpl-stateless-1",
				"model": "openai/gpt-5.6-luna",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": content,
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 120, "completion_tokens": 45, "total_tokens": 165, "cost": 0.004},
			}
			_ = json.NewEncoder(w).Encode(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unexpected path: ` + r.URL.Path + `"}`))
		}
	}))
	t.Cleanup(vendorSrv.Close)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", "cli-stateless-user@example.com")
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", "cli-stateless-pass-secret")
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", vendorSrv.URL)
	t.Setenv("QUASARANK_OPENROUTER_API_KEY", "cli-stateless-or-key")
	t.Setenv("QUASARANK_OPENROUTER_BASE_URL", vendorSrv.URL+"/llm")
	t.Setenv("QUASARANK_OPENROUTER_MODEL", "openai/gpt-5.6-luna")
	t.Setenv("QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT", "5.0")
	t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "50.0")

	deps := Deps{
		ScraperNetGuard:  netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)),
	}

	proj := createAIVisCLIProject(t, baseFlags, "Acme Cloud", "acme.io")

	// 1. Help pages end with canonical docs footer.
	for _, helpArgs := range [][]string{
		{"aivis", "explore", "--help"},
		{"aivis", "research", "--help"},
		{"aivis", "brand", "--help"},
	} {
		stdout, _, err := runAIVisCLI(t, deps, helpArgs...)
		if err != nil {
			t.Fatalf("%v failed: %v", helpArgs, err)
		}
		if !strings.HasSuffix(stdout, "\n"+docsHelpLine+"\n") {
			t.Fatalf("%v help output missing docs footer:\n%s", helpArgs, stdout)
		}
	}

	// 2. `aivis explore --estimate-only --format json` -> 0 upstream calls, exit 0.
	stdout, stderr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "explore",
		"--project", proj.ID.String(),
		"--prompt", "best b2b saas crm",
		"--models", "chat_gpt,gemini",
		"--web-search=true",
		"--country", "US",
		"--highlight-brand", "Acme",
		"--estimate-only",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis explore --estimate-only failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis explore --estimate-only", stdout, stderr)
	if dfsPaidCalls.Load() != 0 || llmCalls.Load() != 0 {
		t.Fatalf("aivis explore --estimate-only made outbound calls: dfs=%d llm=%d", dfsPaidCalls.Load(), llmCalls.Load())
	}
	var expEst aivis.PromptExplorerResult
	if err := json.Unmarshal([]byte(stdout), &expEst); err != nil {
		t.Fatalf("decode explore estimate json: %v (raw=%q)", err, stdout)
	}
	if expEst.EstimatedCostUSD != 0.20 {
		t.Fatalf("explore estimated_cost_usd = %.4f, want 0.20 (0.09 + 0.11)", expEst.EstimatedCostUSD)
	}

	// 3. `aivis explore` live in --format json, then warm-cache in --format text (0 new paid calls).
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "explore",
		"--project", proj.ID.String(),
		"--prompt", "best b2b saas crm",
		"--models", "chat_gpt,gemini",
		"--web-search=true",
		"--country", "US",
		"--highlight-brand", "Acme",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis explore json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis explore json", stdout, stderr)
	var expRes aivis.PromptExplorerResult
	if err := json.Unmarshal([]byte(stdout), &expRes); err != nil {
		t.Fatalf("decode explore json: %v (raw=%q)", err, stdout)
	}
	if len(expRes.Results) != 2 || expRes.Results[0].Status != "ok" || expRes.Results[1].Status != "ok" || !expRes.Results[0].BrandMentioned {
		t.Fatalf("unexpected explore json result: %+v", expRes)
	}
	callsAfterExplore := dfsPaidCalls.Load()
	if callsAfterExplore != 2 {
		t.Fatalf("expected 2 paid DFS calls for chat_gpt+gemini explore, got %d", callsAfterExplore)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "explore",
		"--project", proj.ID.String(),
		"--prompt", "best b2b saas crm",
		"--models", "chat_gpt,gemini",
		"--web-search=true",
		"--country", "US",
		"--highlight-brand", "Acme",
		"--format", "text",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis explore text failed: %v (stderr=%s)", err, stderr)
	}
	if dfsPaidCalls.Load() != callsAfterExplore {
		t.Fatalf("cached explore text should make 0 new paid calls, got %d vs %d", dfsPaidCalls.Load(), callsAfterExplore)
	}
	for _, needle := range []string{"chat_gpt", "gemini", "Acme is a leading B2B SaaS CRM platform", "best b2b saas crm", "https://acme.io/platform"} {
		if !strings.Contains(stdout, needle) {
			t.Fatalf("aivis explore text missing %q:\n%s", needle, stdout)
		}
	}

	// 4. `aivis research` mutual-exclusion validation -> exit code 2.
	for _, badArgs := range [][]string{
		{"aivis", "research", "--project", proj.ID.String()},
		{"aivis", "research", "--project", proj.ID.String(), "--keyword", "b2b crm", "--setup"},
		{"aivis", "research", "--project", proj.ID.String(), "--list-keywords", "--add-keyword", "b2b crm"},
		{"aivis", "research", "--project", proj.ID.String(), "--add-keyword", "b2b crm", "--remove-keyword", "revops"},
	} {
		_, _, err := runAIVisCLI(t, deps, append(badArgs, baseFlags...)...)
		if err == nil || ExitCode(err) != 2 {
			t.Fatalf("%v: err=%v exit=%d, want exit 2", badArgs, err, ExitCode(err))
		}
	}

	// 5. `aivis research --list-keywords`, `--add-keyword`, `--remove-keyword`.
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--add-keyword", "B2B CRM",
		"--add-keyword", "RevOps",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --add-keyword failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis research --add-keyword", stdout, stderr)
	var kwRes aivis.ResearchKeywordsResult
	if err := json.Unmarshal([]byte(stdout), &kwRes); err != nil {
		t.Fatalf("decode add-keyword json: %v", err)
	}
	if !slices.Equal(kwRes.Keywords, []string{"b2b crm", "revops"}) {
		t.Fatalf("add-keyword result = %v, want [b2b crm revops]", kwRes.Keywords)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--remove-keyword", "revops",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --remove-keyword failed: %v (stderr=%s)", err, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &kwRes); err != nil {
		t.Fatalf("decode remove-keyword json: %v", err)
	}
	if !slices.Equal(kwRes.Keywords, []string{"b2b crm"}) {
		t.Fatalf("remove-keyword result = %v, want [b2b crm]", kwRes.Keywords)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--list-keywords",
		"--format", "text",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --list-keywords text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "b2b crm") {
		t.Fatalf("list-keywords text missing 'b2b crm':\n%s", stdout)
	}

	// 6. `aivis research --setup --estimate-only` (json & text) -> exit 0, 0 outbound calls.
	dfsBeforeSetupEst := dfsPaidCalls.Load()
	llmBeforeSetupEst := llmCalls.Load()
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--setup", "--estimate-only",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --setup --estimate-only json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis research --setup --estimate-only", stdout, stderr)
	if !strings.Contains(stdout, `"estimated_usd"`) {
		t.Fatalf("--setup --estimate-only json missing estimated_usd: %s", stdout)
	}
	stdoutTextEst, stderr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--setup", "--estimate-only",
		"--format", "text",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --setup --estimate-only text failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdoutTextEst, "ESTIMATE_ONLY") || !strings.Contains(stdoutTextEst, "ESTIMATED_USD") {
		t.Fatalf("--setup --estimate-only text unexpected output:\n%s", stdoutTextEst)
	}
	if dfsPaidCalls.Load() != dfsBeforeSetupEst || llmCalls.Load() != llmBeforeSetupEst {
		t.Fatalf("--setup --estimate-only made outbound calls")
	}

	// Domainless project `--setup` -> status=none, exit 0.
	noDomProj := createAIVisCLIProject(t, baseFlags, "Domainless CLI SaaS", "")
	stdoutNoDom, stderr, err := runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", noDomProj.ID.String(),
		"--setup",
		"--format", "text",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --setup domainless failed: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdoutNoDom, "status: none") {
		t.Fatalf("domainless --setup text unexpected output:\n%s", stdoutNoDom)
	}

	// Seed a tracker so `--setup` completes cleanly in ready mode at $0 (also verified end-to-end below).
	_, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "tracker", "save",
		"--project", proj.ID.String(),
		"--engines", "chatgpt",
		"--brand-name", "Acme",
		"--brand-domain", "acme.io",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis tracker save failed: %v (stderr=%s)", err, stderr)
	}
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--setup",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --setup failed: %v (stderr=%s)", err, stderr)
	}
	var setupRes aivis.StartResearchSetupResult
	if err := json.Unmarshal([]byte(stdout), &setupRes); err != nil || setupRes.Status != "ready" {
		t.Fatalf("unexpected --setup json = %q (err=%v)", stdout, err)
	}

	// 7. `aivis research --keyword` --estimate-only (0 calls), then live JSON + cached text (never prints "AI search volume").
	dfsBeforeRes := dfsPaidCalls.Load()
	llmBeforeRes := llmCalls.Load()
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--keyword", "b2b crm",
		"--estimate-only",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --keyword --estimate-only failed: %v (stderr=%s)", err, stderr)
	}
	if dfsPaidCalls.Load() != dfsBeforeRes || llmCalls.Load() != llmBeforeRes {
		t.Fatalf("aivis research --keyword --estimate-only made outbound calls")
	}
	var resEst aivis.PromptResearchResult
	if err := json.Unmarshal([]byte(stdout), &resEst); err != nil || resEst.EstimatedCostUSD != 0.22 {
		t.Fatalf("research estimate json = %q (err=%v), want 0.22", stdout, err)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--keyword", "b2b crm",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --keyword json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis research --keyword json", stdout, stderr)
	lowerJSON := strings.ToLower(stdout)
	if strings.Contains(lowerJSON, "ai_search_volume") || strings.Contains(lowerJSON, "monthly_volume") {
		t.Fatalf("research json leaked fabricated volume:\n%s", stdout)
	}
	var researchRes aivis.PromptResearchResult
	if err := json.Unmarshal([]byte(stdout), &researchRes); err != nil {
		t.Fatalf("decode research json: %v (raw=%q)", err, stdout)
	}
	if len(researchRes.Prompts) != 1 || len(researchRes.Prompts[0].Variants) != 1 {
		t.Fatalf("unexpected research json result: %+v", researchRes)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research", "--project", proj.ID.String(),
		"--keyword", "b2b crm",
		"--format", "text",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis research --keyword text failed: %v (stderr=%s)", err, stderr)
	}
	if strings.Contains(strings.ToLower(stdout), "ai search volume") || strings.Contains(strings.ToLower(stdout), "ai_search_volume") {
		t.Fatalf("research text must never print AI search volume:\n%s", stdout)
	}
	for _, needle := range []string{"OWN_CITED", "MENTIONED", "TRACKED", "Best B2B SaaS CRM in 2025"} {
		if !strings.Contains(stdout, needle) {
			t.Fatalf("research text missing %q:\n%s", needle, stdout)
		}
	}

	// 8. `aivis brand` --estimate-only (0 calls), then live JSON + cached text (KPI + SOV + top pages + top queries; zero volume).
	dfsBeforeBrand := dfsPaidCalls.Load()
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "brand",
		"--project", proj.ID.String(),
		"--query", "acme.io",
		"--competitors", "rival.io",
		"--scope", "subdomains",
		"--estimate-only",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis brand --estimate-only failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis brand --estimate-only", stdout, stderr)
	if dfsPaidCalls.Load() != dfsBeforeBrand {
		t.Fatalf("aivis brand --estimate-only made outbound calls")
	}
	var blEst aivis.BrandLookupResponse
	if err := json.Unmarshal([]byte(stdout), &blEst); err != nil || blEst.EstimatedCostUSD != 1.006 {
		t.Fatalf("brand estimate json = %q (err=%v), want 1.006", stdout, err)
	}

	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "brand",
		"--project", proj.ID.String(),
		"--query", "acme.io",
		"--competitors", "rival.io",
		"--scope", "subdomains",
		"--format", "json",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis brand json failed: %v (stderr=%s)", err, stderr)
	}
	assertNoAIVisDocsFooterInJSON(t, "aivis brand json", stdout, stderr)
	lowerBrandJSON := strings.ToLower(stdout)
	if strings.Contains(lowerBrandJSON, "ai_search_volume") || strings.Contains(lowerBrandJSON, "monthly_volume") {
		t.Fatalf("brand json leaked fabricated volume:\n%s", stdout)
	}
	var blRes aivis.BrandLookupResponse
	if err := json.Unmarshal([]byte(stdout), &blRes); err != nil {
		t.Fatalf("decode brand json: %v (raw=%q)", err, stdout)
	}
	if blRes.Result.TotalMentions == nil || *blRes.Result.TotalMentions != 40 || len(blRes.Result.ShareOfVoice) != 2 {
		t.Fatalf("unexpected brand json result: %+v", blRes)
	}

	callsAfterBrand := dfsPaidCalls.Load()
	stdout, stderr, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "brand",
		"--project", proj.ID.String(),
		"--query", "acme.io",
		"--competitors", "rival.io",
		"--scope", "subdomains",
		"--format", "text",
	}, baseFlags...)...)
	if err != nil {
		t.Fatalf("aivis brand text failed: %v (stderr=%s)", err, stderr)
	}
	if dfsPaidCalls.Load() != callsAfterBrand {
		t.Fatalf("cached brand text should make 0 new paid calls")
	}
	if strings.Contains(strings.ToLower(stdout), "ai search volume") || strings.Contains(strings.ToLower(stdout), "ai_search_volume") || strings.Contains(strings.ToLower(stdout), "monthly_volume") {
		t.Fatalf("brand text leaked fabricated volume:\n%s", stdout)
	}
	for _, needle := range []string{"Share of Voice", "Top Cited Pages", "Top Queries", "acme.io", "rival.io", "https://acme.io/crm", "best B2B SaaS CRM in 2025"} {
		if !strings.Contains(stdout, needle) {
			t.Fatalf("brand text missing %q:\n%s", needle, stdout)
		}
	}

	// Invalid scope on bare domain -> exit code 2; exceeded --max-cost-usd -> exit code 4; negative --max-cost-usd -> exit code 2.
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "brand",
		"--project", proj.ID.String(),
		"--query", "acme.io",
		"--scope", "subfolder",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("brand subfolder on bare domain: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "brand",
		"--project", proj.ID.String(),
		"--query", "newbrand.io",
		"--max-cost-usd", "0.01",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 4 {
		t.Fatalf("brand exceeded max-cost-usd: err=%v exit=%d, want exit 4", err, ExitCode(err))
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "explore",
		"--project", proj.ID.String(),
		"--prompt", "uncached b2b prompt",
		"--max-cost-usd", "0.01",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 4 {
		t.Fatalf("explore exceeded max-cost-usd: err=%v exit=%d, want exit 4", err, ExitCode(err))
	}
	_, _, err = runAIVisCLI(t, deps, append([]string{
		"aivis", "research",
		"--project", proj.ID.String(),
		"--keyword", "uncached topic",
		"--max-cost-usd", "-1",
	}, baseFlags...)...)
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("research negative max-cost-usd: err=%v exit=%d, want exit 2", err, ExitCode(err))
	}
}

func TestDualCompositionRoot_WiresCrossVerticalAIVisAndStatelessRoutes(t *testing.T) {
	dataDir := isolateAIVisEnv(t)
	cacheDir := t.TempDir()
	sqlitePath := testutil.NewTempSQLitePath(t)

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

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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
	if svcs.aivisResearch == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.aivisResearch nil")
	}
	if svcs.aivisExplorer == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.aivisExplorer nil")
	}
	if svcs.aivisBrandLookup == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.aivisBrandLookup nil")
	}

	dom := "wiring-aivis.example.com"
	proj, err := svcs.projects.Create(ctx, projects.CreateProjectInput{
		Name:   "Wiring AIVis SaaS",
		Domain: &dom,
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("create project: %v", err)
	}

	// Cross-vertical check 1: website.Save with SuggestedTopics -> seeds AI tracker via wired WebsiteTrackingSeeder.
	saveRes, err := svcs.website.Save(ctx, projctx.SaveWebsiteSetupInput{
		ProjectID: proj.ID,
		Name:      "Wiring AIVis",
		Domain:    dom,
		Overview:  "B2B SaaS observability platform for cloud engineering teams.",
		SuggestedTopics: []projctx.SuggestedTopicDraft{
			{
				Name: "Cloud Observability",
				Prompts: []string{
					"best b2b cloud observability platform",
					"enterprise distributed tracing tools",
				},
			},
		},
	}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{
		RunSeededTracking: false,
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("svcs.website.Save: %v", err)
	}
	if !saveRes.SeededTracking {
		svcs.Close()
		t.Fatal("expected svcs.website.Save to seed AI visibility tracker via wired WebsiteTrackingSeeder")
	}
	trackerState, err := svcs.aivisConfig.GetTracker(ctx, proj.ID)
	if err != nil || !trackerState.Configured || len(trackerState.Topics) != 1 || trackerState.Topics[0] != "Cloud Observability" {
		svcs.Close()
		t.Fatalf("unexpected seeded tracker state: %+v (err=%v)", trackerState, err)
	}

	// Cross-vertical check 2: clear ai_research_keywords and call svcs.keywords.GetSuggested -> merges active tracker topic at $0.
	if _, err := svcs.projects.Update(ctx, proj.ID, projects.ProjectUpdate{
		AIResearchKeywords: projects.OptionalStringNull(),
	}); err != nil {
		svcs.Close()
		t.Fatalf("clear ai_research_keywords: %v", err)
	}
	suggested, err := svcs.keywords.GetSuggested(ctx, proj.ID)
	if err != nil {
		svcs.Close()
		t.Fatalf("svcs.keywords.GetSuggested: %v", err)
	}
	foundTopic := false
	for _, s := range suggested.Suggestions {
		if s.Keyword == "cloud observability" {
			foundTopic = true
			break
		}
	}
	if !foundTopic {
		svcs.Close()
		t.Fatalf("expected active tracker topic 'cloud observability' merged into keywords.GetSuggested, got %+v", suggested.Suggestions)
	}
	svcs.Close()

	// 2. Composition root B: quasarank web (--port 0) mounts all 6 stateless AI visibility routes + wired keywords suggestions live.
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
			prefix := base + "/api/v1/projects/" + proj.ID.String() + "/ai-visibility"

			doProbe := func(method, targetURL, body string) (int, string, error) {
				var rdr io.Reader
				if body != "" {
					rdr = strings.NewReader(body)
				}
				req, err := http.NewRequest(method, targetURL, rdr)
				if err != nil {
					return 0, "", err
				}
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				req.AddCookie(sess)
				r, err := client.Do(req)
				if err != nil {
					return 0, "", err
				}
				defer r.Body.Close()
				b, _ := io.ReadAll(r.Body)
				return r.StatusCode, string(b), nil
			}

			// Route 1: GET /ai-visibility/research/keywords -> 200 OK with seeded tracker topic.
			if st, body, err := doProbe(http.MethodGet, prefix+"/research/keywords", ""); err != nil || st != http.StatusOK || !strings.Contains(body, "cloud observability") {
				probeErr = fmt.Errorf("GET /research/keywords = (%d, %s, err=%v), want 200 with cloud observability", st, body, err)
				return nil
			}

			// Route 2: PATCH /ai-visibility/research/keywords -> 200 OK.
			if st, body, err := doProbe(http.MethodPatch, prefix+"/research/keywords", `{"add":["api security"]}`); err != nil || st != http.StatusOK || !strings.Contains(body, "api security") {
				probeErr = fmt.Errorf("PATCH /research/keywords = (%d, %s, err=%v), want 200 with api security", st, body, err)
				return nil
			}

			// Route 3: POST /ai-visibility/research/setup -> 200 OK (short-circuits to ready because tracker exists).
			if st, body, err := doProbe(http.MethodPost, prefix+"/research/setup", `{}`); err != nil || st != http.StatusOK || !strings.Contains(body, `"ready"`) {
				probeErr = fmt.Errorf("POST /research/setup = (%d, %s, err=%v), want 200 ready", st, body, err)
				return nil
			}

			// Route 4: POST /ai-visibility/research -> 412 (mounted, provider unconfigured).
			if st, body, err := doProbe(http.MethodPost, prefix+"/research", `{"keyword":"api security"}`); err != nil || st != http.StatusPreconditionFailed {
				probeErr = fmt.Errorf("POST /research = (%d, %s, err=%v), want 412", st, body, err)
				return nil
			}

			// Route 5: POST /ai-visibility/explore -> 412 (mounted, provider unconfigured).
			if st, body, err := doProbe(http.MethodPost, prefix+"/explore", `{"prompt":"best api security"}`); err != nil || st != http.StatusPreconditionFailed {
				probeErr = fmt.Errorf("POST /explore = (%d, %s, err=%v), want 412", st, body, err)
				return nil
			}

			// Route 6: POST /ai-visibility/brand-lookup -> 412 (mounted, provider unconfigured).
			if st, body, err := doProbe(http.MethodPost, prefix+"/brand-lookup", `{"query":"wiring-aivis.example.com"}`); err != nil || st != http.StatusPreconditionFailed {
				probeErr = fmt.Errorf("POST /brand-lookup = (%d, %s, err=%v), want 412", st, body, err)
				return nil
			}

			// Cross-vertical check on web server: GET /keywords/suggestions includes active tracker topic.
			if st, body, err := doProbe(http.MethodGet, base+"/api/v1/projects/"+proj.ID.String()+"/keywords/suggestions", ""); err != nil || st != http.StatusOK || !strings.Contains(body, "cloud observability") {
				probeErr = fmt.Errorf("GET /keywords/suggestions = (%d, %s, err=%v), want 200 with cloud observability", st, body, err)
				return nil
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
