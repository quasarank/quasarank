package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/transport/cli"
)

const (
	cliKWDFSLogin    = "cli-kw-canary@example.com"
	cliKWDFSPassword = "cli-kw-pass-778899"
	cliKWORAPIKey    = "cli-kw-openrouter-key-334455"
)

type cliStaticLoopbackResolver struct {
	hosts map[string]struct{}
}

func (r cliStaticLoopbackResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	norm := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if _, ok := r.hosts[norm]; ok {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	return nil, fmt.Errorf("cliStaticLoopbackResolver: unexpected host %q", host)
}

func strPtrCLI(s string) *string { return &s }

func seedCLIProject(t *testing.T, sqlitePath, name string, domainPtr, aiKeywordsPtr *string) projects.Project {
	t.Helper()
	ctx := context.Background()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = sqlitePath

	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open seed project: %v", err)
	}
	defer bundle.Close()

	svc := projects.NewService(bundle.Projects)
	proj, err := svc.Create(ctx, projects.CreateProjectInput{
		Name:   name,
		Domain: domainPtr,
	})
	if err != nil {
		t.Fatalf("create seed project: %v", err)
	}
	if aiKeywordsPtr != nil {
		proj, err = svc.Update(ctx, proj.ID, projects.ProjectUpdate{
			AIResearchKeywords: projects.OptionalStringValue(*aiKeywordsPtr),
		})
		if err != nil {
			t.Fatalf("seed project ai_research_keywords: %v", err)
		}
	}
	return proj
}

func runKWCLI(t *testing.T, deps cli.Deps, args ...string) (string, string, error) {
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

func buildCLIORContentJSON(content string, costUSD float64) string {
	payload := map[string]any{
		"id":    "gen-cli-kw-001",
		"model": "openai/gpt-5.6-luna",
		"choices": []map[string]any{
			{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     180,
			"completion_tokens": 140,
			"total_tokens":      320,
			"cost":              costUSD,
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func buildCLIORToolCallJSON(callID, toolName string, args map[string]any, costUSD float64) string {
	argsJSON, _ := json.Marshal(args)
	payload := map[string]any{
		"id":    "gen-cli-tool-" + callID,
		"model": "openai/gpt-5.6-luna",
		"choices": []map[string]any{
			{
				"index":         0,
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{
						{
							"id":   callID,
							"type": "function",
							"function": map[string]any{
								"name":      toolName,
								"arguments": string(argsJSON),
							},
						},
					},
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     150,
			"completion_tokens": 60,
			"total_tokens":      210,
			"cost":              costUSD,
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func TestCLI_ProjectResearchWebsite_TextJSONEstimateAndSave(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	cacheDir := t.TempDir()
	proj := seedCLIProject(t, sqlitePath, "Website Research CLI Project", nil, nil)

	var siteHits atomic.Int32
	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteHits.Add(1)
		if r.URL.Path == "/sitemap.xml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		host := strings.Split(r.Host, ":")[0]
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w,
			`<html><head><title>%s Platform</title></head><body><h1>%s B2B SaaS</h1><p>Revenue intelligence and pipeline forecasting for enterprise SaaS teams.</p></body></html>`,
			host, host,
		)
	}))
	defer siteSrv.Close()

	parsedSite, err := url.Parse(siteSrv.URL)
	if err != nil {
		t.Fatalf("parse siteSrv url: %v", err)
	}
	sitePort := parsedSite.Port()
	targetURL := "http://acme-saas.example.com:" + sitePort
	rivalURL := "http://rival-crm.example.com:" + sitePort

	resolver := cliStaticLoopbackResolver{
		hosts: map[string]struct{}{
			"acme-saas.example.com": {},
			"rival-crm.example.com": {},
		},
	}

	dfsSrv := dummyvendor.New(t)
	orSrv := dummyvendor.New(t)

	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliKWDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliKWDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", dfsSrv.URL())
	t.Setenv("QUASARANK_OPENROUTER_API_KEY", cliKWORAPIKey)
	t.Setenv("QUASARANK_OPENROUTER_BASE_URL", orSrv.URL()+"/v1")
	t.Setenv("QUASARANK_OPENROUTER_MODEL", "openai/gpt-5.6-luna")
	t.Setenv("QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT", "5.0")
	t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "20.0")

	deps := cli.Deps{
		ScraperNetGuard:  netguard.NewTestClientAllowLoopback(netguard.WithResolver(resolver)),
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
	}
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath, "--cache-dir", cacheDir}

	t.Run("validation_and_not_found_errors", func(t *testing.T) {
		_, _, errMissingArg := runKWCLI(t, deps, append([]string{"project", "research-website", "--project", proj.ID.String()}, baseFlags...)...)
		if cli.ExitCode(errMissingArg) != 2 {
			t.Fatalf("missing website arg exit = %d (err=%v), want 2", cli.ExitCode(errMissingArg), errMissingArg)
		}

		_, _, errBadUUID := runKWCLI(t, deps, append([]string{"project", "research-website", "--project", "not-a-uuid", targetURL}, baseFlags...)...)
		if cli.ExitCode(errBadUUID) != 2 {
			t.Fatalf("invalid project uuid exit = %d (err=%v), want 2", cli.ExitCode(errBadUUID), errBadUUID)
		}

		_, _, errNegCap := runKWCLI(t, deps, append([]string{"project", "research-website", "--project", proj.ID.String(), targetURL, "--max-cost-usd", "-0.5"}, baseFlags...)...)
		if cli.ExitCode(errNegCap) != 2 {
			t.Fatalf("negative --max-cost-usd exit = %d (err=%v), want 2", cli.ExitCode(errNegCap), errNegCap)
		}

		_, _, errNotFound := runKWCLI(t, deps, append([]string{"project", "research-website", "--project", uuid.NewString(), targetURL}, baseFlags...)...)
		if cli.ExitCode(errNotFound) != 3 {
			t.Fatalf("unknown project uuid exit = %d (err=%v), want 3", cli.ExitCode(errNotFound), errNotFound)
		}

		// Missing OpenRouter API key exits 2 with zero egress.
		t.Run("unconfigured_openrouter_exits_2", func(t *testing.T) {
			t.Setenv("QUASARANK_OPENROUTER_API_KEY", "")
			beforeSite := siteHits.Load()
			_, _, errUncfg := runKWCLI(t, deps, append([]string{"project", "research-website", "--project", proj.ID.String(), targetURL}, baseFlags...)...)
			if cli.ExitCode(errUncfg) != 2 {
				t.Fatalf("unconfigured openrouter exit = %d (err=%v), want 2", cli.ExitCode(errUncfg), errUncfg)
			}
			if siteHits.Load() != beforeSite {
				t.Fatalf("unconfigured openrouter must make 0 scrape calls")
			}
		})
	})

	t.Run("estimate_only_exits_0_with_zero_egress", func(t *testing.T) {
		beforeSite := siteHits.Load()
		beforeDFS := len(dfsSrv.Calls())
		beforeOR := len(orSrv.Calls())

		textOut, textErr, err := runKWCLI(t, deps, append([]string{
			"project", "research-website",
			"--project", proj.ID.String(),
			targetURL,
			"--estimate-only",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("research-website --estimate-only text failed: %v (stderr=%s)", err, textErr)
		}
		if cli.ExitCode(err) != 0 {
			t.Fatalf("expected exit 0, got %d", cli.ExitCode(err))
		}
		if !strings.Contains(textOut, "ESTIMATE_ONLY") || !strings.Contains(textOut, "ESTIMATED_USD") {
			t.Fatalf("unexpected estimate text output:\n%s", textOut)
		}

		jsonOut, jsonErr, err := runKWCLI(t, deps, append([]string{
			"project", "research-website",
			"--project", proj.ID.String(),
			targetURL,
			"--estimate-only",
			"--save",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("research-website --estimate-only json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInJSON(t, "project research-website --estimate-only", jsonOut, jsonErr)

		var rep external.CostEstimateReport
		if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
			t.Fatalf("unmarshal estimate report: %v (raw=%q)", err, jsonOut)
		}
		if rep.EstimatedUSD <= 0 {
			t.Fatalf("expected positive estimated USD, got %+v", rep)
		}
		if siteHits.Load() != beforeSite || len(dfsSrv.Calls()) != beforeDFS || len(orSrv.Calls()) != beforeOR {
			t.Fatalf("estimate-only must make zero outbound calls (site=%d dfs=%d or=%d)",
				siteHits.Load()-beforeSite, len(dfsSrv.Calls())-beforeDFS, len(orSrv.Calls())-beforeOR)
		}
	})

	t.Run("budget_exceeded_exits_4_with_zero_egress", func(t *testing.T) {
		beforeSite := siteHits.Load()
		beforeOR := len(orSrv.Calls())

		_, _, err := runKWCLI(t, deps, append([]string{
			"project", "research-website",
			"--project", proj.ID.String(),
			targetURL,
			"--max-cost-usd", "0",
		}, baseFlags...)...)
		if cli.ExitCode(err) != 4 {
			t.Fatalf("research-website --max-cost-usd 0 exit = %d (err=%v), want 4", cli.ExitCode(err), err)
		}
		if siteHits.Load() != beforeSite || len(orSrv.Calls()) != beforeOR {
			t.Fatalf("budget exceeded must make zero outbound calls")
		}
	})

	enqueueResearchRun := func(tag string) {
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "serp-live-" + tag,
			Provenance: "synthetic-cli-task8",
			Request: dummyvendor.RequestSpec{
				Method:     http.MethodPost,
				Path:       "/v3/serp/google/organic/live/advanced",
				JSONFields: []string{"0.keyword", "0.location_code", "0.language_code", "0.depth"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.002,
					"tasks": [{
						"id": "serp-cli-` + tag + `",
						"status_code": 20000,
						"status_message": "Ok.",
						"cost": 0.002,
						"result": [{
							"items": [{
								"type": "organic",
								"title": "Rival CRM Revenue Analytics",
								"url": "` + rivalURL + `/",
								"description": "Enterprise sales forecasting competitor"
							}]
						}]
					}]
				}`),
			},
		})

		orSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "step1-search-" + tag,
			Provenance: "synthetic-cli-task8",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v1/chat/completions"},
			Response: dummyvendor.ResponseSpec{
				Status:   http.StatusOK,
				Headers:  map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(buildCLIORToolCallJSON("call-search-"+tag, "search_competitors", map[string]any{"queries": []string{"b2b revenue intelligence software"}}, 0.001)),
			},
		})
		orSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "step2-read-" + tag,
			Provenance: "synthetic-cli-task8",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v1/chat/completions"},
			Response: dummyvendor.ResponseSpec{
				Status:   http.StatusOK,
				Headers:  map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(buildCLIORToolCallJSON("call-read-"+tag, "read_business_sites", map[string]any{"domains": []string{rivalURL}}, 0.001)),
			},
		})
		finalDraft := map[string]any{
			"name":     "Acme SaaS",
			"overview": "Acme SaaS builds B2B revenue intelligence and forecasting software for enterprise teams.",
			"competitors": []map[string]any{
				{
					"name":      "Rival CRM",
					"domain":    "rival-crm.example.com",
					"notes":     "Competing B2B revenue forecasting vendor.",
					"sourceUrl": rivalURL + "/",
				},
			},
			"suggestedTopics": []map[string]any{
				{
					"name": "revenue intelligence",
					"prompts": []string{
						"Best revenue intelligence platforms for enterprise SaaS",
						"How to evaluate B2B pipeline forecasting tools",
						"Compare deal inspection software for sales ops",
						"Top forecasting accuracy platforms for B2B teams",
						"What features matter in revenue analytics software",
					},
				},
			},
			"suggestedKeywords": []string{"revenue intelligence", "pipeline forecasting"},
		}
		finalBytes, _ := json.Marshal(finalDraft)
		orSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "openrouter",
			Name:       "step3-final-" + tag,
			Provenance: "synthetic-cli-task8",
			Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v1/chat/completions"},
			Response: dummyvendor.ResponseSpec{
				Status:   http.StatusOK,
				Headers:  map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(buildCLIORContentJSON(string(finalBytes), 0.002)),
			},
		})
	}

	t.Run("text_output_without_save_leaves_context_unchanged", func(t *testing.T) {
		enqueueResearchRun("text")
		textOut, textErr, err := runKWCLI(t, deps, append([]string{
			"project", "research-website",
			"--project", proj.ID.String(),
			targetURL,
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("research-website text failed: %v (stderr=%s)", err, textErr)
		}
		for _, header := range []string{"NAME", "DOMAIN", "OVERVIEW", "VERIFIED_COMPETITORS", "TOPICS", "KEYWORDS"} {
			if !strings.Contains(textOut, header) {
				t.Fatalf("research-website text missing header %q:\n%s", header, textOut)
			}
		}
		if !strings.Contains(textOut, "Acme SaaS") || !strings.Contains(textOut, "rival-crm.example.com") {
			t.Fatalf("research-website text missing drafted data:\n%s", textOut)
		}
		for _, secret := range []string{cliKWDFSLogin, cliKWDFSPassword, cliKWORAPIKey} {
			if strings.Contains(textOut+textErr, secret) {
				t.Fatalf("research-website leaked secret %q", secret)
			}
		}

		// Confirm --save was NOT set: context still has no competitors.
		ctxJSON, _, ctxErr := runKWCLI(t, deps, append([]string{"context", "get", "--project", proj.ID.String(), "--format", "json"}, baseFlags...)...)
		if ctxErr != nil {
			t.Fatalf("context get failed: %v", ctxErr)
		}
		var ctxPayload struct {
			Context projctx.ProjectContext `json:"context"`
		}
		if err := json.Unmarshal([]byte(ctxJSON), &ctxPayload); err != nil {
			t.Fatalf("unmarshal context json: %v", err)
		}
		if len(ctxPayload.Context.Competitors) != 0 {
			t.Fatalf("expected 0 saved competitors without --save, got %d", len(ctxPayload.Context.Competitors))
		}
	})

	t.Run("json_output_with_save_persists_setup", func(t *testing.T) {
		enqueueResearchRun("json-save")
		jsonOut, jsonErr, err := runKWCLI(t, deps, append([]string{
			"project", "research-website",
			"--project", proj.ID.String(),
			targetURL,
			"--save",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("research-website --save json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInJSON(t, "project research-website --save", jsonOut, jsonErr)

		var got projctx.WebsiteResearchResult
		if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
			t.Fatalf("unmarshal WebsiteResearchResult: %v (raw=%q)", err, jsonOut)
		}
		if got.Name != "Acme SaaS" || got.Domain != "acme-saas.example.com" || len(got.Competitors) != 1 || got.Competitors[0].Domain != "rival-crm.example.com" {
			t.Fatalf("unexpected WebsiteResearchResult: %+v", got)
		}

		// Verify persistence in DB via `context get --format json`.
		ctxJSON, _, ctxErr := runKWCLI(t, deps, append([]string{"context", "get", "--project", proj.ID.String(), "--format", "json"}, baseFlags...)...)
		if ctxErr != nil {
			t.Fatalf("context get after --save failed: %v", ctxErr)
		}
		var ctxPayload struct {
			Context projctx.ProjectContext `json:"context"`
		}
		if err := json.Unmarshal([]byte(ctxJSON), &ctxPayload); err != nil {
			t.Fatalf("unmarshal context after --save: %v", err)
		}
		if ctxPayload.Context.BrandName == nil || *ctxPayload.Context.BrandName != "Acme SaaS" {
			t.Fatalf("expected persisted brand_name Acme SaaS, got %+v", ctxPayload.Context.BrandName)
		}
		if len(ctxPayload.Context.Competitors) != 1 || ctxPayload.Context.Competitors[0].Domain != "rival-crm.example.com" {
			t.Fatalf("expected persisted competitor rival-crm.example.com, got %+v", ctxPayload.Context.Competitors)
		}

		// Verify persisted domain and ai_research_keywords via `project list --format json`.
		projListJSON, _, plErr := runKWCLI(t, deps, append([]string{"project", "list", "--format", "json"}, baseFlags...)...)
		if plErr != nil {
			t.Fatalf("project list after --save failed: %v", plErr)
		}
		var projListPayload struct {
			Projects []projects.Project `json:"projects"`
		}
		if err := json.Unmarshal([]byte(projListJSON), &projListPayload); err != nil {
			t.Fatalf("unmarshal project list after --save: %v", err)
		}
		var savedProj *projects.Project
		for i := range projListPayload.Projects {
			if projListPayload.Projects[i].ID == proj.ID {
				savedProj = &projListPayload.Projects[i]
				break
			}
		}
		if savedProj == nil || savedProj.Domain == nil || *savedProj.Domain != "acme-saas.example.com" {
			t.Fatalf("expected persisted domain acme-saas.example.com, got %+v", savedProj)
		}
		if savedProj.AIResearchKeywords == nil || !strings.Contains(*savedProj.AIResearchKeywords, "revenue intelligence") {
			t.Fatalf("expected persisted ai_research_keywords, got %+v", savedProj.AIResearchKeywords)
		}
	})

	dfsSrv.AssertPositiveCallBudget(t, 2)
	orSrv.AssertPositiveCallBudget(t, 6)
}

func TestCLI_KeywordsSuite_SuggestResearchSavedImportExport(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	cacheDir := t.TempDir()

	dom := "acme-saas.example.com"
	aiSeeds := "b2b crm\nrevenue analytics\nsales forecasting platform for huge teams"
	proj := seedCLIProject(t, sqlitePath, "Keywords CLI Project", &dom, &aiSeeds)

	dfsSrv := dummyvendor.New(t)
	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliKWDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliKWDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", dfsSrv.URL())
	t.Setenv("QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT", "5.0")
	t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "20.0")

	deps := cli.Deps{
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
	}
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath, "--cache-dir", cacheDir}

	t.Run("keywords_suggest_text_and_json_zero_cost", func(t *testing.T) {
		t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "0")
		textOut, textErr, err := runKWCLI(t, deps, append([]string{"keywords", "suggest", "--project", proj.ID.String()}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords suggest text failed: %v (stderr=%s)", err, textErr)
		}
		for _, want := range []string{"KEYWORD", "REASON", "b2b crm", "from_your_site", "search_console_connected"} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("keywords suggest text missing %q:\n%s", want, textOut)
			}
		}

		jsonOut, jsonErr, err := runKWCLI(t, deps, append([]string{"keywords", "suggest", "--project", proj.ID.String(), "--format", "json"}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords suggest json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInJSON(t, "keywords suggest", jsonOut, jsonErr)

		var resp keywords.SuggestedKeywordsResponse
		if err := json.Unmarshal([]byte(jsonOut), &resp); err != nil {
			t.Fatalf("unmarshal SuggestedKeywordsResponse: %v (raw=%q)", err, jsonOut)
		}
		if len(resp.Suggestions) != 2 || resp.Suggestions[0].Keyword != "b2b crm" || resp.SearchConsoleConnected {
			t.Fatalf("unexpected suggest json response: %+v", resp)
		}
		if len(dfsSrv.Calls()) != 0 {
			t.Fatalf("keywords suggest must make 0 external calls, got %d", len(dfsSrv.Calls()))
		}

		// --generate on project without domain exits 2; on project with domain and --estimate-only exits 0 with zero egress.
		noDomProj := seedCLIProject(t, sqlitePath, "No Domain Project", nil, nil)
		_, _, errNoDom := runKWCLI(t, deps, append([]string{"keywords", "suggest", "--project", noDomProj.ID.String(), "--generate"}, baseFlags...)...)
		if cli.ExitCode(errNoDom) != 2 {
			t.Fatalf("keywords suggest --generate without domain exit = %d (err=%v), want 2", cli.ExitCode(errNoDom), errNoDom)
		}

		domOnly := "fresh-saas.example.com"
		freshProj := seedCLIProject(t, sqlitePath, "Fresh Domain Project", &domOnly, nil)
		t.Setenv("QUASARANK_OPENROUTER_API_KEY", cliKWORAPIKey)
		t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "20.0")
		genEstJSON, genEstErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "suggest",
			"--project", freshProj.ID.String(),
			"--generate",
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords suggest --generate --estimate-only failed: %v (stderr=%s)", err, genEstErr)
		}
		assertNoDocsFooterInJSON(t, "keywords suggest --generate --estimate-only", genEstJSON, genEstErr)
		var genEstRep external.CostEstimateReport
		if err := json.Unmarshal([]byte(genEstJSON), &genEstRep); err != nil || genEstRep.EstimatedUSD <= 0 {
			t.Fatalf("unexpected generate estimate report: %q (err=%v)", genEstJSON, err)
		}
		_, _, errGenCap := runKWCLI(t, deps, append([]string{
			"keywords", "suggest",
			"--project", freshProj.ID.String(),
			"--generate",
			"--max-cost-usd", "0",
		}, baseFlags...)...)
		if cli.ExitCode(errGenCap) != 4 {
			t.Fatalf("keywords suggest --generate --max-cost-usd 0 exit = %d (err=%v), want 4", cli.ExitCode(errGenCap), errGenCap)
		}
	})

	t.Run("keywords_research_estimate_clickstream_unknown_location_and_budget", func(t *testing.T) {
		// 1. --estimate-only with --clickstream prints 2x cost notice on stderr, exits 0, zero egress.
		estText, estErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "research",
			"--project", proj.ID.String(),
			"b2b crm",
			"--clickstream",
			"--estimate-only",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords research --estimate-only failed: %v (stderr=%s)", err, estErrOut)
		}
		if !strings.Contains(strings.ToLower(estErrOut), "2x cost") {
			t.Fatalf("expected '2x cost' notice on stderr with --clickstream, got %q", estErrOut)
		}
		if !strings.Contains(estText, "ESTIMATED_USD") {
			t.Fatalf("expected ESTIMATED_USD in estimate text output:\n%s", estText)
		}
		if len(dfsSrv.Calls()) != 0 {
			t.Fatalf("estimate-only must make 0 outbound calls, got %d", len(dfsSrv.Calls()))
		}

		// 2. --max-cost-usd 0 exits 4 with zero egress.
		_, _, errBudget := runKWCLI(t, deps, append([]string{
			"keywords", "research",
			"--project", proj.ID.String(),
			"b2b crm",
			"--max-cost-usd", "0",
		}, baseFlags...)...)
		if cli.ExitCode(errBudget) != 4 {
			t.Fatalf("keywords research --max-cost-usd 0 exit = %d (err=%v), want 4", cli.ExitCode(errBudget), errBudget)
		}
		if len(dfsSrv.Calls()) != 0 {
			t.Fatalf("budget exceeded must make 0 outbound calls, got %d", len(dfsSrv.Calls()))
		}

		// 3. Unknown --location-name exits 2 (ErrUnknownLocation) after free serp-locations lookup.
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "serp-locations-us",
			Provenance: "synthetic-cli-task8",
			Request:    dummyvendor.RequestSpec{Method: http.MethodGet, Path: "/v3/serp/google/locations/us"},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"tasks": [{
						"id": "loc-us",
						"status_code": 20000,
						"status_message": "Ok.",
						"cost": 0,
						"result": [
							{"location_code": 1026339, "location_name": "Austin,Texas,United States", "location_type": "City"}
						]
					}]
				}`),
			},
		})
		_, _, errUnknownLoc := runKWCLI(t, deps, append([]string{
			"keywords", "research",
			"--project", proj.ID.String(),
			"b2b crm",
			"--location-name", "Austin, TX",
		}, baseFlags...)...)
		if cli.ExitCode(errUnknownLoc) != 2 {
			t.Fatalf("unknown --location-name exit = %d (err=%v), want 2", cli.ExitCode(errUnknownLoc), errUnknownLoc)
		}

		// 4. Invalid --limit / --mode / unsupported language pair all exit 2 with zero paid calls.
		for _, badArgs := range [][]string{
			{"keywords", "research", "--project", proj.ID.String(), "b2b crm", "--limit", "99"},
			{"keywords", "research", "--project", proj.ID.String(), "b2b crm", "--mode", "bogus"},
			{"keywords", "research", "--project", proj.ID.String(), "b2b crm", "--location-code", "2840", "--language", "ru"},
			{"keywords", "research", "--project", proj.ID.String(), "best * for crm", "--location-code", "2352"},
		} {
			_, _, badErr := runKWCLI(t, deps, append(badArgs, baseFlags...)...)
			if cli.ExitCode(badErr) != 2 {
				t.Fatalf("%v exit = %d (err=%v), want 2", badArgs, cli.ExitCode(badErr), badErr)
			}
		}

		// 5. Live research (--mode suggestions --clickstream) in text + cached JSON.
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "labs-suggestions-clickstream",
			Provenance: "synthetic-cli-task8",
			Request: dummyvendor.RequestSpec{
				Method:     http.MethodPost,
				Path:       "/v3/dataforseo_labs/google/keyword_suggestions/live",
				JSONFields: []string{"0.keyword", "0.location_code", "0.language_code", "0.include_clickstream_data"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.025,
					"tasks": [{
						"id": "sugg-1",
						"status_code": 20000,
						"status_message": "Ok.",
						"cost": 0.025,
						"result": [{
							"seed_keyword": "b2b crm",
							"items": [{
								"keyword": "b2b crm software",
								"keyword_info": {"search_volume": 1200, "cpc": 9.5, "competition": 0.72},
								"keyword_info_normalized_with_clickstream": {"search_volume": 1500},
								"keyword_properties": {"keyword_difficulty": 48},
								"search_intent_info": {"main_intent": "commercial"}
							}]
						}]
					}]
				}`),
			},
		})

		resText, resErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "research",
			"--project", proj.ID.String(),
			"b2b crm",
			"--mode", "suggestions",
			"--limit", "150",
			"--clickstream",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords research live text failed: %v (stderr=%s)", err, resErrOut)
		}
		if !strings.Contains(strings.ToLower(resErrOut), "2x cost") {
			t.Fatalf("expected 2x cost notice on stderr, got %q", resErrOut)
		}
		for _, want := range []string{"KEYWORD", "VOLUME", "CPC", "COMP", "KD", "INTENT", "b2b crm software", "1500", "source=suggestions", "provider=labs", "localized=false", "cache_hit=false", "cost_usd="} {
			if !strings.Contains(resText, want) {
				t.Fatalf("keywords research text missing %q:\n%s", want, resText)
			}
		}

		// Second identical call in JSON hits 24h filecache (0 extra HTTP calls) with clean JSON stdout.
		callsBeforeCache := len(dfsSrv.Calls())
		resJSON, resJSONErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "research",
			"--project", proj.ID.String(),
			"b2b crm",
			"--mode", "suggestions",
			"--limit", "150",
			"--clickstream",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords research cached json failed: %v (stderr=%s)", err, resJSONErr)
		}
		assertNoDocsFooterInJSON(t, "keywords research", resJSON, resJSONErr)
		if len(dfsSrv.Calls()) != callsBeforeCache {
			t.Fatalf("expected cache hit with 0 extra calls, got %d new calls", len(dfsSrv.Calls())-callsBeforeCache)
		}
		var rr keywords.ResearchResult
		if err := json.Unmarshal([]byte(resJSON), &rr); err != nil {
			t.Fatalf("unmarshal ResearchResult: %v (raw=%q)", err, resJSON)
		}
		if !rr.CacheHit || len(rr.Rows) != 1 || rr.Rows[0].Keyword != "b2b crm software" || rr.Rows[0].SearchVolume == nil || *rr.Rows[0].SearchVolume != 1500 {
			t.Fatalf("unexpected cached ResearchResult: %+v", rr)
		}
	})

	t.Run("keywords_saved_add_list_tags_remove_and_refresh_estimate", func(t *testing.T) {
		// 1. saved add
		addJSON, addErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "add",
			"--project", proj.ID.String(),
			"--keyword", "b2b crm software",
			"--keyword", "pipeline analytics",
			"--tag", "High Intent",
			"--tag", "Q4",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords saved add failed: %v (stderr=%s)", err, addErrOut)
		}
		assertNoDocsFooterInJSON(t, "keywords saved add", addJSON, addErrOut)
		var addResp struct {
			SavedKeywordIDs []uuid.UUID `json:"saved_keyword_ids"`
		}
		if err := json.Unmarshal([]byte(addJSON), &addResp); err != nil || len(addResp.SavedKeywordIDs) != 2 {
			t.Fatalf("unexpected saved add response: %q (err=%v)", addJSON, err)
		}

		// tag-mode replace without --tag -> exit 2
		_, _, errReplaceNoTags := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "add",
			"--project", proj.ID.String(),
			"--keyword", "b2b crm software",
			"--tag-mode", "replace",
		}, baseFlags...)...)
		if cli.ExitCode(errReplaceNoTags) != 2 {
			t.Fatalf("saved add --tag-mode replace without --tag exit = %d, want 2", cli.ExitCode(errReplaceNoTags))
		}

		// 2. saved list (text & json)
		listText, listErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved",
			"--project", proj.ID.String(),
			"--search", "crm",
			"--tag", "High Intent",
			"--min-vol", "100",
			"--max-kd", "80",
			"--sort", "search_volume",
			"--order", "desc",
			"--page", "1",
			"--page-size", "50",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords saved text failed: %v (stderr=%s)", err, listErrOut)
		}
		for _, col := range []string{"ID", "KEYWORD", "VOLUME", "CPC", "KD", "INTENT", "TAGS", "FETCHED_AT", "b2b crm software", "High Intent"} {
			if !strings.Contains(listText, col) {
				t.Fatalf("keywords saved text missing %q:\n%s", col, listText)
			}
		}

		listJSON, listJSONErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved",
			"--project", proj.ID.String(),
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords saved json failed: %v (stderr=%s)", err, listJSONErr)
		}
		assertNoDocsFooterInJSON(t, "keywords saved", listJSON, listJSONErr)
		var page keywords.SavedKeywordListPage
		if err := json.Unmarshal([]byte(listJSON), &page); err != nil {
			t.Fatalf("unmarshal SavedKeywordListPage: %v (raw=%q)", err, listJSON)
		}
		if page.TotalCount != 2 || len(page.Rows) != 2 || len(page.Tags) != 2 {
			t.Fatalf("unexpected SavedKeywordListPage: %+v", page)
		}

		// 3. saved tags list / update / delete (ErrTagInUse -> exit 3)
		tagsJSON, tagsErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "tags", "list",
			"--project", proj.ID.String(),
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("saved tags list json failed: %v (stderr=%s)", err, tagsErrOut)
		}
		assertNoDocsFooterInJSON(t, "saved tags list", tagsJSON, tagsErrOut)
		var tagsResp struct {
			Tags []keywords.SavedKeywordTagSummary `json:"tags"`
		}
		if err := json.Unmarshal([]byte(tagsJSON), &tagsResp); err != nil || len(tagsResp.Tags) != 2 {
			t.Fatalf("unexpected saved tags list: %q (err=%v)", tagsJSON, err)
		}
		targetTagID := tagsResp.Tags[0].ID

		// Conflicting --color and --clear-color, invalid --color, and no-op update -> exit 2
		for _, badTagArgs := range [][]string{
			{"keywords", "saved", "tags", "update", "--project", proj.ID.String(), "--id", targetTagID.String(), "--color", "sky", "--clear-color"},
			{"keywords", "saved", "tags", "update", "--project", proj.ID.String(), "--id", targetTagID.String(), "--color", "neon"},
			{"keywords", "saved", "tags", "update", "--project", proj.ID.String(), "--id", targetTagID.String()},
		} {
			_, _, badTagErr := runKWCLI(t, deps, append(badTagArgs, baseFlags...)...)
			if cli.ExitCode(badTagErr) != 2 {
				t.Fatalf("%v exit = %d (err=%v), want 2", badTagArgs, cli.ExitCode(badTagErr), badTagErr)
			}
		}

		// Text output for saved tags list
		tagsText, tagsTextErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "tags", "list",
			"--project", proj.ID.String(),
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("saved tags list text failed: %v (stderr=%s)", err, tagsTextErr)
		}
		for _, col := range []string{"ID", "NAME", "COLOR", "KEYWORDS"} {
			if !strings.Contains(tagsText, col) {
				t.Fatalf("saved tags list text missing %q:\n%s", col, tagsText)
			}
		}

		updJSON, updErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "tags", "update",
			"--project", proj.ID.String(),
			"--id", targetTagID.String(),
			"--name", "Priority One",
			"--color", "sky",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("saved tags update failed: %v (stderr=%s)", err, updErrOut)
		}
		assertNoDocsFooterInJSON(t, "saved tags update", updJSON, updErrOut)
		var updResp struct {
			Tag keywords.SavedKeywordTag `json:"tag"`
		}
		if err := json.Unmarshal([]byte(updJSON), &updResp); err != nil || updResp.Tag.Name != "Priority One" || updResp.Tag.Color == nil || *updResp.Tag.Color != "sky" {
			t.Fatalf("unexpected saved tags update resp: %q (err=%v)", updJSON, err)
		}

		// Clear color back to nil
		clrJSON, clrErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "tags", "update",
			"--project", proj.ID.String(),
			"--id", targetTagID.String(),
			"--clear-color",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("saved tags update --clear-color failed: %v (stderr=%s)", err, clrErrOut)
		}
		var clrResp struct {
			Tag keywords.SavedKeywordTag `json:"tag"`
		}
		if err := json.Unmarshal([]byte(clrJSON), &clrResp); err != nil || clrResp.Tag.Color != nil {
			t.Fatalf("expected cleared tag color nil, got %q (err=%v)", clrJSON, err)
		}

		// Delete assigned tag -> ErrTagInUse -> exit 3
		_, _, errTagInUse := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "tags", "delete",
			"--project", proj.ID.String(),
			"--id", targetTagID.String(),
		}, baseFlags...)...)
		if cli.ExitCode(errTagInUse) != 3 {
			t.Fatalf("delete in-use tag exit = %d (err=%v), want 3", cli.ExitCode(errTagInUse), errTagInUse)
		}

		// 4. saved refresh --estimate-only -> exit 0, zero egress
		callsBeforeRefresh := len(dfsSrv.Calls())
		refEstJSON, refEstErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "refresh",
			"--project", proj.ID.String(),
			"--id", addResp.SavedKeywordIDs[0].String(),
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("saved refresh --estimate-only failed: %v (stderr=%s)", err, refEstErr)
		}
		assertNoDocsFooterInJSON(t, "saved refresh --estimate-only", refEstJSON, refEstErr)
		var refRep external.CostEstimateReport
		if err := json.Unmarshal([]byte(refEstJSON), &refRep); err != nil || refRep.EstimatedUSD <= 0 {
			t.Fatalf("unexpected refresh estimate report: %q (err=%v)", refEstJSON, err)
		}
		if len(dfsSrv.Calls()) != callsBeforeRefresh {
			t.Fatalf("saved refresh --estimate-only must make 0 external calls")
		}
		_, _, errRefCap := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "refresh",
			"--project", proj.ID.String(),
			"--id", addResp.SavedKeywordIDs[0].String(),
			"--max-cost-usd", "0",
		}, baseFlags...)...)
		if cli.ExitCode(errRefCap) != 4 {
			t.Fatalf("saved refresh --max-cost-usd 0 exit = %d (err=%v), want 4", cli.ExitCode(errRefCap), errRefCap)
		}

		// 5. saved remove both keywords, then delete tag succeeds
		remJSON, remErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "remove",
			"--project", proj.ID.String(),
			"--id", addResp.SavedKeywordIDs[0].String(),
			"--id", addResp.SavedKeywordIDs[1].String(),
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("saved remove failed: %v (stderr=%s)", err, remErrOut)
		}
		assertNoDocsFooterInJSON(t, "saved remove", remJSON, remErrOut)
		var remResp struct {
			DeletedCount int `json:"deleted_count"`
		}
		if err := json.Unmarshal([]byte(remJSON), &remResp); err != nil || remResp.DeletedCount != 2 {
			t.Fatalf("unexpected saved remove response: %q (err=%v)", remJSON, err)
		}

		delTagJSON, delTagErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "saved", "tags", "delete",
			"--project", proj.ID.String(),
			"--id", targetTagID.String(),
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("delete unassigned tag failed: %v (stderr=%s)", err, delTagErr)
		}
		assertNoDocsFooterInJSON(t, "saved tags delete", delTagJSON, delTagErr)
		var delTagResp struct {
			Deleted bool   `json:"deleted"`
			ID      string `json:"id"`
		}
		if err := json.Unmarshal([]byte(delTagJSON), &delTagResp); err != nil || !delTagResp.Deleted || delTagResp.ID != targetTagID.String() {
			t.Fatalf("unexpected delete tag json: %q (err=%v)", delTagJSON, err)
		}
	})

	t.Run("keywords_import_and_export_roundtrip", func(t *testing.T) {
		// 1. Reject neither --file nor --stdin -> exit 2
		_, _, errNeither := runKWCLI(t, deps, append([]string{"keywords", "import", "--project", proj.ID.String()}, baseFlags...)...)
		if cli.ExitCode(errNeither) != 2 {
			t.Fatalf("import neither --file nor --stdin exit = %d, want 2", cli.ExitCode(errNeither))
		}

		// 2. Reject both --file and --stdin -> exit 2
		tmpCSV := filepath.Join(t.TempDir(), "seeds.csv")
		if err := os.WriteFile(tmpCSV, []byte("Keyword,Volume,CPC,Competition,Score,Intent,Tags\nenterprise seo,900,4.50,0.40,55,commercial,\"seo, enterprise\"\n"), 0o600); err != nil {
			t.Fatalf("write tmpCSV: %v", err)
		}
		bothDeps := deps
		bothDeps.In = strings.NewReader("ignored\n")
		_, _, errBoth := runKWCLI(t, bothDeps, append([]string{"keywords", "import", "--project", proj.ID.String(), "--file", tmpCSV, "--stdin"}, baseFlags...)...)
		if cli.ExitCode(errBoth) != 2 {
			t.Fatalf("import both --file and --stdin exit = %d, want 2", cli.ExitCode(errBoth))
		}

		// 3. Reject malformed CSV -> exit 2
		badDeps := deps
		badDeps.In = strings.NewReader("Keyword,Volume,Score\nbad row,100,999\n")
		_, _, errMalformed := runKWCLI(t, badDeps, append([]string{"keywords", "import", "--project", proj.ID.String(), "--stdin"}, baseFlags...)...)
		if cli.ExitCode(errMalformed) != 2 {
			t.Fatalf("import malformed CSV exit = %d (err=%v), want 2", cli.ExitCode(errMalformed), errMalformed)
		}

		// 4. Import via --stdin (text output)
		stdinDeps := deps
		stdinDeps.In = strings.NewReader("revenue operations\n=SUM(A1)\n")
		impText, impErrOut, err := runKWCLI(t, stdinDeps, append([]string{
			"keywords", "import",
			"--project", proj.ID.String(),
			"--stdin",
			"--tag", "CLI Import",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("import --stdin text failed: %v (stderr=%s)", err, impErrOut)
		}
		if !strings.Contains(impText, "Imported 2 keywords (metrics_refreshed=0)") {
			t.Fatalf("unexpected import text output: %q", impText)
		}

		// 4b. Import --file --fetch-metrics --estimate-only exits 0 with zero egress and zero writes;
		//     --max-cost-usd 0 exits 4 with zero egress.
		callsBeforeImpEst := len(dfsSrv.Calls())
		impEstJSON, impEstErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "import",
			"--project", proj.ID.String(),
			"--file", tmpCSV,
			"--fetch-metrics",
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("import --fetch-metrics --estimate-only failed: %v (stderr=%s)", err, impEstErr)
		}
		assertNoDocsFooterInJSON(t, "keywords import --estimate-only", impEstJSON, impEstErr)
		var impEstRep external.CostEstimateReport
		if err := json.Unmarshal([]byte(impEstJSON), &impEstRep); err != nil || impEstRep.EstimatedUSD <= 0 {
			t.Fatalf("unexpected import estimate report: %q (err=%v)", impEstJSON, err)
		}
		_, _, errImpCap := runKWCLI(t, deps, append([]string{
			"keywords", "import",
			"--project", proj.ID.String(),
			"--file", tmpCSV,
			"--fetch-metrics",
			"--max-cost-usd", "0",
		}, baseFlags...)...)
		if cli.ExitCode(errImpCap) != 4 {
			t.Fatalf("import --fetch-metrics --max-cost-usd 0 exit = %d (err=%v), want 4", cli.ExitCode(errImpCap), errImpCap)
		}
		if len(dfsSrv.Calls()) != callsBeforeImpEst {
			t.Fatalf("import estimate/budget-refusal must make 0 external calls")
		}

		// 5. Import via --file (--format json)
		impJSON, impJSONErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "import",
			"--project", proj.ID.String(),
			"--file", tmpCSV,
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("import --file json failed: %v (stderr=%s)", err, impJSONErr)
		}
		assertNoDocsFooterInJSON(t, "keywords import", impJSON, impJSONErr)
		var impRes keywords.ImportKeywordsResult
		if err := json.Unmarshal([]byte(impJSON), &impRes); err != nil || impRes.ImportedCount != 1 {
			t.Fatalf("unexpected import json: %q (err=%v)", impJSON, err)
		}

		// 6. Export --bom to stdout
		csvStdout, expErrOut, err := runKWCLI(t, deps, append([]string{
			"keywords", "export",
			"--project", proj.ID.String(),
			"--bom",
			"--sort", "keyword",
			"--order", "asc",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords export --bom stdout failed: %v (stderr=%s)", err, expErrOut)
		}
		if !strings.HasPrefix(csvStdout, "\xEF\xBB\xBFKeyword,Volume,CPC,Competition,Score,Intent,Tags,Fetched At\n") {
			t.Fatalf("export stdout missing UTF-8 BOM or canonical 8-column header: %q", csvStdout)
		}
		if !strings.Contains(csvStdout, "'=sum(a1)") {
			t.Fatalf("export stdout missing OWASP-neutralized formula cell: %q", csvStdout)
		}

		// 7. Export --out <file> with --format json -> {"exported_rows":N,"path":"..."}
		outFile := filepath.Join(t.TempDir(), "exported.csv")
		expJSON, expJSONErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "export",
			"--project", proj.ID.String(),
			"--out", outFile,
			"--bom",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords export --out json failed: %v (stderr=%s)", err, expJSONErr)
		}
		assertNoDocsFooterInJSON(t, "keywords export --out", expJSON, expJSONErr)
		var expMeta struct {
			ExportedRows int    `json:"exported_rows"`
			Path         string `json:"path"`
		}
		if err := json.Unmarshal([]byte(expJSON), &expMeta); err != nil || expMeta.ExportedRows != 3 || expMeta.Path != outFile {
			t.Fatalf("unexpected export --out json: %q (err=%v)", expJSON, err)
		}
		fileBytes, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read exported file: %v", err)
		}
		if !bytes.HasPrefix(fileBytes, []byte{0xEF, 0xBB, 0xBF}) || !strings.Contains(string(fileBytes), "enterprise seo") {
			t.Fatalf("unexpected exported CSV file contents: %q", string(fileBytes))
		}

		// 8. Export --out <file> with --format text prints "Exported <n> rows to <path>"
		outFileText := filepath.Join(t.TempDir(), "exported-text.csv")
		expText, expTextErr, err := runKWCLI(t, deps, append([]string{
			"keywords", "export",
			"--project", proj.ID.String(),
			"--out", outFileText,
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("keywords export --out text failed: %v (stderr=%s)", err, expTextErr)
		}
		wantMsg := fmt.Sprintf("Exported 3 rows to %s", outFileText)
		if !strings.Contains(expText, wantMsg) {
			t.Fatalf("expected %q in export text output, got %q", wantMsg, expText)
		}
	})

	dfsSrv.AssertPositiveCallBudget(t, 2)
}

func TestCLI_SerpCheck_CompletedAndProcessingExit5(t *testing.T) {
	isolateExternalEnv(t)
	sqlitePath := testutil.NewTempSQLitePath(t)
	cacheDir := t.TempDir()
	dom := "acme-saas.example.com"
	proj := seedCLIProject(t, sqlitePath, "SERP CLI Project", &dom, nil)

	dfsSrv := dummyvendor.New(t)
	t.Setenv("QUASARANK_DATAFORSEO_LOGIN", cliKWDFSLogin)
	t.Setenv("QUASARANK_DATAFORSEO_PASSWORD", cliKWDFSPassword)
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", dfsSrv.URL())
	t.Setenv("QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT", "5.0")
	t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "20.0")

	deps := cli.Deps{
		ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
	}
	baseFlags := []string{"--db-provider", "sqlite", "--sqlite-path", sqlitePath, "--cache-dir", cacheDir}

	enqueueSerpTaskGet := func(taskID, body string) {
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "serp-task-get-" + taskID,
			Provenance: "synthetic-cli-task8",
			Request: dummyvendor.RequestSpec{
				Method: http.MethodGet,
				Path:   "/v3/serp/google/organic/task_get/advanced/" + taskID,
			},
			Response: dummyvendor.ResponseSpec{
				Status:   http.StatusOK,
				Headers:  map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(body),
			},
		})
	}

	t.Run("validation_estimate_only_and_budget_exceeded", func(t *testing.T) {
		_, _, errDepth := runKWCLI(t, deps, append([]string{"serp", "check", "--project", proj.ID.String(), "b2b crm", "--depth", "50"}, baseFlags...)...)
		if cli.ExitCode(errDepth) != 2 {
			t.Fatalf("invalid --depth 50 exit = %d (err=%v), want 2", cli.ExitCode(errDepth), errDepth)
		}

		_, _, errDevice := runKWCLI(t, deps, append([]string{"serp", "check", "--project", proj.ID.String(), "b2b crm", "--device", "tablet"}, baseFlags...)...)
		if cli.ExitCode(errDevice) != 2 {
			t.Fatalf("invalid --device exit = %d (err=%v), want 2", cli.ExitCode(errDevice), errDevice)
		}

		estJSON, estErr, err := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"b2b crm",
			"--estimate-only",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("serp check --estimate-only failed: %v (stderr=%s)", err, estErr)
		}
		assertNoDocsFooterInJSON(t, "serp check --estimate-only", estJSON, estErr)
		var rep external.CostEstimateReport
		if err := json.Unmarshal([]byte(estJSON), &rep); err != nil || rep.EstimatedUSD <= 0 {
			t.Fatalf("unexpected serp estimate report: %q (err=%v)", estJSON, err)
		}

		_, _, errCap := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"b2b crm",
			"--max-cost-usd", "0",
		}, baseFlags...)...)
		if cli.ExitCode(errCap) != 4 {
			t.Fatalf("serp check --max-cost-usd 0 exit = %d (err=%v), want 4", cli.ExitCode(errCap), errCap)
		}
		if len(dfsSrv.Calls()) != 0 {
			t.Fatalf("validation/estimate/budget must make 0 outbound calls, got %d", len(dfsSrv.Calls()))
		}
	})

	t.Run("completed_3read_rrf_text_and_cached_json", func(t *testing.T) {
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "serp-post-completed",
			Provenance: "synthetic-cli-task8",
			Request: dummyvendor.RequestSpec{
				Method:     http.MethodPost,
				Path:       "/v3/serp/google/organic/task_post",
				JSONFields: []string{"0.keyword", "1.keyword", "2.keyword", "0.priority"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.0036,
					"tasks": [
						{"id": "cli-serp-r1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "cli-serp-r2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012},
						{"id": "cli-serp-r3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0012}
					]
				}`),
			},
		})
		// Read 1: outlier at #1, consensus at #10, plus AI overview feature.
		enqueueSerpTaskGet("cli-serp-r1", `{
			"status_code": 20000, "status_message": "Ok.", "cost": 0,
			"tasks": [{"id": "cli-serp-r1", "status_code": 20000, "status_message": "Ok.", "result": [{"items": [
				{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "outlier.example.com", "title": "Single-Read Outlier", "url": "https://outlier.example.com/p"},
				{"type": "organic", "rank_group": 10, "rank_absolute": 10, "domain": "consensus.example.com", "title": "Consensus Leader", "url": "https://consensus.example.com/guide"},
				{"type": "ai_overview", "rank_absolute": 2, "title": "AI Summary", "url": "https://consensus.example.com/guide"}
			]}]}]
		}`)
		// Read 2: consensus at #10.
		enqueueSerpTaskGet("cli-serp-r2", `{
			"status_code": 20000, "status_message": "Ok.", "cost": 0,
			"tasks": [{"id": "cli-serp-r2", "status_code": 20000, "status_message": "Ok.", "result": [{"items": [
				{"type": "organic", "rank_group": 10, "rank_absolute": 10, "domain": "consensus.example.com", "title": "Consensus Leader", "url": "https://consensus.example.com/guide"}
			]}]}]
		}`)
		// Read 3: consensus at #10.
		enqueueSerpTaskGet("cli-serp-r3", `{
			"status_code": 20000, "status_message": "Ok.", "cost": 0,
			"tasks": [{"id": "cli-serp-r3", "status_code": 20000, "status_message": "Ok.", "result": [{"items": [
				{"type": "organic", "rank_group": 10, "rank_absolute": 10, "domain": "consensus.example.com", "title": "Consensus Leader", "url": "https://consensus.example.com/guide"}
			]}]}]
		}`)

		textOut, textErr, err := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"b2b crm",
			"--depth", "10",
			"--device", "desktop",
			"--include-features",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("serp check completed text failed: %v (stderr=%s)", err, textErr)
		}
		for _, want := range []string{"RANK", "SEEN_IN", "DOMAIN", "TITLE", "URL", "consensus.example.com", "Consensus Leader", "ai_overview"} {
			if !strings.Contains(textOut, want) {
				t.Fatalf("serp check text missing %q:\n%s", want, textOut)
			}
		}

		// Repeat identical call in JSON hits 12h serp-analysis cache with zero extra calls and zero docs footer.
		callsBeforeCache := len(dfsSrv.Calls())
		jsonOut, jsonErr, err := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"b2b crm",
			"--depth", "10",
			"--device", "desktop",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("serp check cached json failed: %v (stderr=%s)", err, jsonErr)
		}
		assertNoDocsFooterInJSON(t, "serp check completed", jsonOut, jsonErr)
		if len(dfsSrv.Calls()) != callsBeforeCache {
			t.Fatalf("expected serp-analysis cache hit with 0 extra calls, got %d", len(dfsSrv.Calls())-callsBeforeCache)
		}

		var res keywords.CheckSERPResult
		if err := json.Unmarshal([]byte(jsonOut), &res); err != nil {
			t.Fatalf("unmarshal CheckSERPResult: %v (raw=%q)", err, jsonOut)
		}
		if res.Status != "completed" || !res.CacheHit || len(res.OrganicItems) != 2 {
			t.Fatalf("unexpected CheckSERPResult: %+v", res)
		}
		if res.OrganicItems[0].Domain == nil || *res.OrganicItems[0].Domain != "consensus.example.com" || res.OrganicItems[0].SeenIn != 3 {
			t.Fatalf("expected consensus.example.com (seen_in=3) at rank 1, got %+v", res.OrganicItems[0])
		}
	})

	t.Run("final_urls_cold_miss_exits_5_and_free_resume_exits_0", func(t *testing.T) {
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "serp-post-final-urls",
			Provenance: "synthetic-cli-task8",
			Request: dummyvendor.RequestSpec{
				Method:     http.MethodPost,
				Path:       "/v3/serp/google/organic/task_post",
				JSONFields: []string{"0.keyword", "1.keyword", "2.keyword"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.0018,
					"tasks": [
						{"id": "cli-final-1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
						{"id": "cli-final-2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
						{"id": "cli-final-3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006}
					]
				}`),
			},
		})

		// Cold miss with --final-urls prints processing JSON to stdout and returns exit code 5.
		procJSON, procErrOut, procErr := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"enterprise forecasting",
			"--final-urls",
			"--format", "json",
		}, baseFlags...)...)
		if procErr == nil {
			t.Fatalf("expected non-nil processing error with exit code 5, got nil (stdout=%q)", procJSON)
		}
		if cli.ExitCode(procErr) != 5 {
			t.Fatalf("final_urls cold miss ExitCode = %d (err=%v), want 5", cli.ExitCode(procErr), procErr)
		}
		var coded interface{ ExitCode() int }
		if !errors.As(procErr, &coded) || coded.ExitCode() != 5 {
			t.Fatalf("expected error implementing ExitCode() int == 5, got %T: %v", procErr, procErr)
		}
		assertNoDocsFooterInJSON(t, "serp check processing", procJSON, procErrOut)

		var procRes keywords.CheckSERPResult
		if err := json.Unmarshal([]byte(procJSON), &procRes); err != nil {
			t.Fatalf("unmarshal processing CheckSERPResult: %v (raw=%q)", err, procJSON)
		}
		if procRes.Status != "processing" || procRes.Code != "SERP_PROCESSING" {
			t.Fatalf("unexpected processing payload: %+v", procRes)
		}

		// Enqueue 3 free task_get responses for the Stage-1 receipt replay (NO second task_post!).
		for _, id := range []string{"cli-final-1", "cli-final-2", "cli-final-3"} {
			enqueueSerpTaskGet(id, `{
				"status_code": 20000, "status_message": "Ok.", "cost": 0,
				"tasks": [{"id": "`+id+`", "status_code": 20000, "status_message": "Ok.", "result": [{"items": [
					{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "forecast.example.com", "title": "Enterprise Forecasting Guide", "url": "https://forecast.example.com/guide"}
				]}]}]
			}`)
		}

		// Set daily budget to $0 to prove identical re-run resumes FREE from Stage-1 receipt and exits 0.
		t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "0")
		resText, resErrOut, err := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"enterprise forecasting",
			"--final-urls",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("free Stage-1 resume failed: %v (stderr=%s)", err, resErrOut)
		}
		if cli.ExitCode(err) != 0 {
			t.Fatalf("expected exit 0 on free resume, got %d", cli.ExitCode(err))
		}
		for _, want := range []string{"RANK", "SEEN_IN", "DOMAIN", "TITLE", "URL", "forecast.example.com", "3/3"} {
			if !strings.Contains(resText, want) {
				t.Fatalf("free resume text missing %q:\n%s", want, resText)
			}
		}

		// Stage-2 cache hit on 3rd identical invocation: 0 extra upstream calls!
		callsBeforeStage2 := len(dfsSrv.Calls())
		stage2JSON, stage2Err, err := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"enterprise forecasting",
			"--final-urls",
			"--format", "json",
		}, baseFlags...)...)
		if err != nil {
			t.Fatalf("Stage-2 cache hit failed: %v (stderr=%s)", err, stage2Err)
		}
		assertNoDocsFooterInJSON(t, "serp check stage2", stage2JSON, stage2Err)
		if len(dfsSrv.Calls()) != callsBeforeStage2 {
			t.Fatalf("expected Stage-2 cache hit with 0 extra calls, got %d", len(dfsSrv.Calls())-callsBeforeStage2)
		}
		var stage2Res keywords.CheckSERPResult
		if err := json.Unmarshal([]byte(stage2JSON), &stage2Res); err != nil || !stage2Res.CacheHit || stage2Res.Status != "completed" {
			t.Fatalf("unexpected Stage-2 json: %q (err=%v)", stage2JSON, err)
		}

		// Cold miss with --final-urls in --format text also prints processing summary and returns exit 5.
		t.Setenv("QUASARANK_BUDGET_DAILY_USD_LIMIT", "20.0")
		dfsSrv.Enqueue(dummyvendor.Cassette{
			Vendor:     "dataforseo",
			Name:       "serp-post-final-urls-text",
			Provenance: "synthetic-cli-task8",
			Request: dummyvendor.RequestSpec{
				Method:     http.MethodPost,
				Path:       "/v3/serp/google/organic/task_post",
				JSONFields: []string{"0.keyword", "1.keyword", "2.keyword"},
			},
			Response: dummyvendor.ResponseSpec{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/json"},
				BodyText: strPtrCLI(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.0018,
					"tasks": [
						{"id": "cli-final-t1", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
						{"id": "cli-final-t2", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006},
						{"id": "cli-final-t3", "status_code": 20100, "status_message": "Task Created.", "cost": 0.0006}
					]
				}`),
			},
		})
		procText, _, procTextErr := runKWCLI(t, deps, append([]string{
			"serp", "check",
			"--project", proj.ID.String(),
			"saas pipeline telemetry",
			"--final-urls",
		}, baseFlags...)...)
		if cli.ExitCode(procTextErr) != 5 {
			t.Fatalf("final_urls text cold miss ExitCode = %d (err=%v), want 5", cli.ExitCode(procTextErr), procTextErr)
		}
		for _, want := range []string{"STATUS", "processing", "SERP_PROCESSING"} {
			if !strings.Contains(procText, want) {
				t.Fatalf("final_urls processing text missing %q:\n%s", want, procText)
			}
		}
	})

	dfsSrv.AssertPositiveCallBudget(t, 3)
}
