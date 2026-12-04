package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

type backlinksStaticSettings struct {
	settings external.RuntimeSettings
}

func (s backlinksStaticSettings) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return s.settings, nil
}

type backlinksNopWriteCloser struct {
	io.Writer
}

func (backlinksNopWriteCloser) Close() error { return nil }

type backlinksToolsFixture struct {
	srv       *dummyvendor.Server
	clk       *fakeclock.Clock
	projects  *projects.Service
	backlinks *backlinks.Service
	reg       *Registry
	logs      *bytes.Buffer
	project   projects.Project
}

func newBacklinksToolsFixture(t *testing.T, mutateSettings func(*external.RuntimeSettings)) *backlinksToolsFixture {
	t.Helper()
	srv := dummyvendor.New(t)
	return newBacklinksToolsFixtureWithVendor(t, srv, mutateSettings)
}

func newBacklinksToolsFixtureWithVendor(t *testing.T, srv *dummyvendor.Server, mutateSettings func(*external.RuntimeSettings)) *backlinksToolsFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	bundle, _ := openMCPSQLiteBundle(t)
	projSvc := projects.NewService(bundle.Projects)

	dom := "example.com"
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "Backlinks MCP Project",
		Domain: &dom,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	settings := external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "test-dfs-password",
		DataForSEOBaseURL:  srv.URL(),
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      10.00,
	}
	if mutateSettings != nil {
		mutateSettings(&settings)
	}
	sp := backlinksStaticSettings{settings: settings}
	guard := external.NewBudgetGuard(bundle.SpendLedger, sp, external.WithBudgetClock(clk.Now))
	dfsClient := external.NewDataForSEOClient(
		sp,
		guard,
		cache,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
		)),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	)
	blSvc := backlinks.NewService(backlinks.ServiceOptions{
		DFS:         dfsClient,
		BudgetGuard: guard,
		Cache:       cache,
		Snapshots:   bundle.BacklinkSnapshots,
		Projects:    projSvc,
		Logger:      slog.New(slog.DiscardHandler),
		Now:         clk.Now,
	})

	logs := &bytes.Buffer{}
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps:   ProjectToolDeps{Projects: projSvc},
		BacklinksToolDeps: BacklinksToolDeps{Backlinks: blSvc},
		Logger:            newCapturingLogger(logs),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}

	return &backlinksToolsFixture{
		srv:       srv,
		clk:       clk,
		projects:  projSvc,
		backlinks: blSvc,
		reg:       reg,
		logs:      logs,
		project:   proj,
	}
}

func (f *backlinksToolsFixture) invoke(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out, err := f.reg.Invoke(ctx, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Invoke(%s): protocol error %v", tool, err)
	}
	return out
}

func (f *backlinksToolsFixture) invokeOK(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out := f.invoke(t, ctx, tool, args)
	if out.IsError {
		t.Fatalf("Invoke(%s, %s) IsError: %s", tool, args, out.Text)
	}
	return out
}

func backlinksInlineCassette(t *testing.T, name, path string, status int, body any) dummyvendor.Cassette {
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
		Provenance: "inline mcp backlinks test fixture",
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

func decodeBacklinksTaskReq(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var tasks []map[string]any
	if err := json.Unmarshal(body, &tasks); err != nil {
		t.Fatalf("decode task body: %v (raw=%s)", err, body)
	}
	if len(tasks) != 1 {
		t.Fatalf("task count = %d, want 1", len(tasks))
	}
	return tasks[0]
}

func TestBacklinksTools_SliceRegistrationSchemasAndSAMStripping(t *testing.T) {
	defs := BacklinksTools(BacklinksToolDeps{}, nil)
	if len(defs) != 2 {
		t.Fatalf("BacklinksTools returned %d defs, want 2", len(defs))
	}

	reg, err := NewDefaultRegistry(ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry(nil services): %v", err)
	}

	// Wave-safe slice assertion: verify both backlinks tools exist without asserting a global count.
	listed := reg.List(ListOptions{IncludeWidgets: true})
	wantAnn := ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true}
	for _, name := range []string{"get_backlinks_overview", "get_backlinks_profile"} {
		def := findDef(t, listed, name)
		if def.Group != "domain_serp" {
			t.Errorf("%s: Group = %q, want domain_serp", name, def.Group)
		}
		if !def.RequiresProjectID || !def.IsWrite || def.IsWidget || def.WidgetSource {
			t.Errorf("%s: flags = {RequiresProjectID:%v IsWrite:%v IsWidget:%v WidgetSource:%v}",
				name, def.RequiresProjectID, def.IsWrite, def.IsWidget, def.WidgetSource)
		}
		if def.Annotations == nil || *def.Annotations != wantAnn {
			t.Errorf("%s: Annotations = %+v, want %+v", name, def.Annotations, wantAnn)
		}
		if strings.TrimSpace(def.Title) == "" || strings.TrimSpace(def.Description) == "" {
			t.Errorf("%s: title or description is empty", name)
		}
		resolveDraft202012(t, name+" input", def.InputSchema)
		resolveDraft202012(t, name+" output", def.OutputSchema)
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: AssertOpenOutputSchema: %v", name, err)
		}
		inObj := schemaObject(t, def.InputSchema)
		if inObj["additionalProperties"] != false {
			t.Errorf("%s: input schema additionalProperties = %v, want false", name, inObj["additionalProperties"])
		}
		assertNoSnakeCaseKeys(t, name+" input schema properties", inObj["properties"])
		assertNoSnakeCaseKeys(t, name+" output schema properties", schemaObject(t, def.OutputSchema)["properties"])
	}

	// Verify nested filters object on get_backlinks_profile is also closed (additionalProperties: false).
	profileDef := findDef(t, listed, "get_backlinks_profile")
	profileProps := schemaObject(t, profileDef.InputSchema)["properties"].(map[string]any)
	filtersSchema, ok := profileProps["filters"].(map[string]any)
	if !ok || filtersSchema["additionalProperties"] != false {
		t.Fatalf("get_backlinks_profile filters schema must declare additionalProperties: false, got %v", profileProps["filters"])
	}

	// Verify SAM StripProjectID removes projectId from both properties and required.
	samListed := reg.List(ListOptions{StripProjectID: true})
	for _, name := range []string{"get_backlinks_overview", "get_backlinks_profile"} {
		def := findDef(t, samListed, name)
		inObj := schemaObject(t, def.InputSchema)
		props, _ := inObj["properties"].(map[string]any)
		if _, present := props["projectId"]; present {
			t.Errorf("%s: SAM InputSchema properties still contains projectId", name)
		}
		if slices.Contains(anyStrings(inObj["required"]), "projectId") {
			t.Errorf("%s: SAM InputSchema required still contains projectId", name)
		}
		if strings.Contains(string(def.InputSchema), "projectId") || strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: SAM schema still mentions projectId", name)
		}
	}

	// Verify 1:1 agreement between JSON Schema Draft 2020-12 and Go InputIssues validation.
	pid := uuid.NewString()
	ov := func(extra string) string {
		return fmt.Sprintf(`{"projectId":%q,"target":"example.com"%s}`, pid, extra)
	}
	assertSchemaAgreement(t, reg, "get_backlinks_overview", []schemaCase{
		{Name: "minimal", Args: ov(""), Valid: true},
		{Name: "full", Args: ov(`,"scope":"subdomains","hideSpam":false`), Valid: true},
		{Name: "scope domain", Args: ov(`,"scope":"domain"`), Valid: true},
		{Name: "scope subfolder", Args: ov(`,"scope":"subfolder"`), Valid: true},
		{Name: "scope exact_url", Args: ov(`,"scope":"exact_url"`), Valid: true},
		{Name: "alias host", Args: ov(`,"scope":"host"`), Valid: true},
		{Name: "alias subpath", Args: ov(`,"scope":"subpath"`), Valid: true},
		{Name: "alias page", Args: ov(`,"scope":"page"`), Valid: true},
		{Name: "alias url", Args: ov(`,"scope":"url"`), Valid: true},
		{Name: "invalid scope", Args: ov(`,"scope":"wildcard"`), Valid: false},
		{Name: "empty scope", Args: ov(`,"scope":""`), Valid: false},
		{Name: "hideSpam wrong type", Args: ov(`,"hideSpam":"yes"`), Valid: false},
		{Name: "missing projectId", Args: `{"target":"example.com"}`, Valid: false},
		{Name: "bad projectId", Args: `{"projectId":"not-a-uuid","target":"example.com"}`, Valid: false},
		{Name: "missing target", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "empty target", Args: fmt.Sprintf(`{"projectId":%q,"target":""}`, pid), Valid: false},
		{Name: "target 2048 runes", Args: fmt.Sprintf(`{"projectId":%q,"target":%q}`, pid, "https://example.com/"+strings.Repeat("a", 2028)), Valid: true},
		{Name: "target 2049 runes", Args: fmt.Sprintf(`{"projectId":%q,"target":%q}`, pid, "https://example.com/"+strings.Repeat("a", 2029)), Valid: false},
		{Name: "unknown key", Args: ov(`,"extra":1`), Valid: false},
		{Name: "snake_case key", Args: ov(`,"hide_spam":true`), Valid: false},
		{Name: "case-variant key", Args: ov(`,"HideSpam":true`), Valid: false},
	})

	prof := func(extra string) string {
		return fmt.Sprintf(`{"projectId":%q,"target":"example.com"%s}`, pid, extra)
	}
	assertSchemaAgreement(t, reg, "get_backlinks_profile", []schemaCase{
		{Name: "minimal", Args: prof(""), Valid: true},
		{Name: "full camelCase", Args: prof(`,"scope":"subdomains","page":2,"pageSize":100,"sortField":"domainRank","sortOrder":"desc","mode":"as_is","hideSpam":true,"filters":{"include":"news","exclude":"spam","minDomainRank":0,"maxDomainRank":100,"minLinkAuthority":10,"maxLinkAuthority":90,"minSpamScore":0,"maxSpamScore":40,"linkType":"dofollow","hideLost":true,"hideBroken":true,"domainFrom":"partner.example.org"}`), Valid: true},
		{Name: "alias host", Args: prof(`,"scope":"host"`), Valid: true},
		{Name: "alias subpath", Args: prof(`,"scope":"subpath"`), Valid: true},
		{Name: "alias page", Args: prof(`,"scope":"page"`), Valid: true},
		{Name: "alias url", Args: prof(`,"scope":"url"`), Valid: true},
		{Name: "pageSize 50", Args: prof(`,"pageSize":50`), Valid: true},
		{Name: "pageSize 200", Args: prof(`,"pageSize":200`), Valid: true},
		{Name: "pageSize 25 invalid", Args: prof(`,"pageSize":25`), Valid: false},
		{Name: "page 0 invalid", Args: prof(`,"page":0`), Valid: false},
		{Name: "page -1 invalid", Args: prof(`,"page":-1`), Valid: false},
		{Name: "sortField rank", Args: prof(`,"sortField":"rank"`), Valid: true},
		{Name: "sortField spamScore", Args: prof(`,"sortField":"spamScore"`), Valid: true},
		{Name: "sortField firstSeen", Args: prof(`,"sortField":"firstSeen"`), Valid: true},
		{Name: "sortField snake_case invalid", Args: prof(`,"sortField":"domain_rank"`), Valid: false},
		{Name: "sortOrder asc", Args: prof(`,"sortOrder":"asc"`), Valid: true},
		{Name: "sortOrder bogus", Args: prof(`,"sortOrder":"up"`), Valid: false},
		{Name: "mode one_per_domain", Args: prof(`,"mode":"one_per_domain"`), Valid: true},
		{Name: "mode bogus", Args: prof(`,"mode":"all"`), Valid: false},
		{Name: "empty filters", Args: prof(`,"filters":{}`), Valid: true},
		{Name: "filters linkType nofollow", Args: prof(`,"filters":{"linkType":"nofollow"}`), Valid: true},
		{Name: "filters linkType bogus", Args: prof(`,"filters":{"linkType":"all"}`), Valid: false},
		{Name: "filters minDomainRank -1", Args: prof(`,"filters":{"minDomainRank":-1}`), Valid: false},
		{Name: "filters maxDomainRank 101", Args: prof(`,"filters":{"maxDomainRank":101}`), Valid: false},
		{Name: "filters minLinkAuthority -1", Args: prof(`,"filters":{"minLinkAuthority":-1}`), Valid: false},
		{Name: "filters maxLinkAuthority 101", Args: prof(`,"filters":{"maxLinkAuthority":101}`), Valid: false},
		{Name: "filters minSpamScore -1", Args: prof(`,"filters":{"minSpamScore":-1}`), Valid: false},
		{Name: "filters maxSpamScore 101", Args: prof(`,"filters":{"maxSpamScore":101}`), Valid: false},
		{Name: "filters domainFrom empty", Args: prof(`,"filters":{"domainFrom":""}`), Valid: false},
		{Name: "filters domainFrom 255", Args: prof(fmt.Sprintf(`,"filters":{"domainFrom":%q}`, strings.Repeat("a", 243)+".example.org")), Valid: true},
		{Name: "filters domainFrom 256", Args: prof(fmt.Sprintf(`,"filters":{"domainFrom":%q}`, strings.Repeat("a", 244)+".example.org")), Valid: false},
		{Name: "filters include 500", Args: prof(fmt.Sprintf(`,"filters":{"include":%q}`, strings.Repeat("a", 500))), Valid: true},
		{Name: "filters include 501", Args: prof(fmt.Sprintf(`,"filters":{"include":%q}`, strings.Repeat("a", 501))), Valid: false},
		{Name: "filters exclude 501", Args: prof(fmt.Sprintf(`,"filters":{"exclude":%q}`, strings.Repeat("b", 501))), Valid: false},
		{Name: "filters unknown key", Args: prof(`,"filters":{"min_domain_rank":20}`), Valid: false},
		{Name: "filters case-variant key", Args: prof(`,"filters":{"MinDomainRank":20}`), Valid: false},
		{Name: "unknown top-level key", Args: prof(`,"status":"live"`), Valid: false},
		{Name: "case-variant top-level key", Args: prof(`,"SortField":"rank"`), Valid: false},
		{Name: "empty target", Args: fmt.Sprintf(`{"projectId":%q,"target":""}`, pid), Valid: false},
		{Name: "target 2049 runes", Args: fmt.Sprintf(`{"projectId":%q,"target":%q}`, pid, "https://example.com/"+strings.Repeat("b", 2029)), Valid: false},
	})
}

func TestBacklinksTools_OverviewParallelAndSubfolderScopeNote(t *testing.T) {
	t.Run("subdomains parallel summary and top-100 referring domains", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))

		pid := f.project.ID.String()
		out := f.invokeOK(t, mcpCallerCtx(), "get_backlinks_overview",
			fmt.Sprintf(`{"projectId":%q,"target":"https://www.Example.com/"}`, pid))

		sc := wireMap(t, out.StructuredContent)
		assertNoSnakeCaseKeys(t, "get_backlinks_overview output", sc)

		// Validate runtime StructuredContent against published OutputSchema.
		def := findDef(t, f.reg.List(ListOptions{}), "get_backlinks_overview")
		if err := resolveDraft202012(t, "overview output", def.OutputSchema).Validate(sc); err != nil {
			t.Fatalf("structuredContent failed OutputSchema validation: %v", err)
		}

		if sc["target"] != "example.com" || sc["scope"] != "subdomains" {
			t.Fatalf("target/scope = %v/%v, want example.com/subdomains", sc["target"], sc["scope"])
		}
		if _, hasNote := sc["scopeNote"]; hasNote {
			t.Fatalf("expected no scopeNote for subdomains, got %v", sc["scopeNote"])
		}

		ov, ok := sc["overview"].(map[string]any)
		if !ok {
			t.Fatalf("overview = %T, want object", sc["overview"])
		}
		if ov["displayTarget"] != "example.com" || ov["includeSubdomains"] != true || ov["hasData"] != true {
			t.Fatalf("overview metadata = %v", ov)
		}
		summary, ok := ov["summary"].(map[string]any)
		if !ok {
			t.Fatalf("overview.summary = %T, want object", ov["summary"])
		}
		if summary["rank"] != float64(68) || summary["backlinks"] != float64(14820) ||
			summary["referringDomains"] != float64(612) || summary["newReferringDomains"] != float64(24) ||
			summary["lostReferringDomains"] != float64(7) {
			t.Fatalf("overview.summary = %v", summary)
		}
		if trends, ok := ov["trends"].([]any); !ok || len(trends) != 3 {
			t.Fatalf("overview.trends = %v, want 3 items", ov["trends"])
		}

		rd, ok := sc["referringDomains"].(map[string]any)
		if !ok || rd == nil {
			t.Fatalf("referringDomains = %T (%v), want non-nil object", sc["referringDomains"], sc["referringDomains"])
		}
		if rd["page"] != float64(1) || rd["pageSize"] != float64(100) || rd["hideSpam"] != true ||
			rd["totalCount"] != float64(2) || rd["hasMore"] != false {
			t.Fatalf("referringDomains envelope = %v", rd)
		}
		rows, ok := rd["rows"].([]any)
		if !ok || len(rows) != 2 {
			t.Fatalf("referringDomains.rows = %v, want 2 rows", rd["rows"])
		}
		firstRD, _ := rows[0].(map[string]any)
		if firstRD["domain"] != "docs.example.org" || firstRD["referringPages"] != float64(19) ||
			firstRD["spamScore"] != float64(8) || firstRD["brokenBacklinks"] != float64(1) {
			t.Fatalf("first referring domain row = %v", firstRD)
		}

		// Verify outgoing referring_domains/live call used limit: 100 and anti-spam pushdown.
		var sawRD bool
		for _, c := range f.srv.Calls() {
			if c.Path == "/v3/backlinks/referring_domains/live" {
				sawRD = true
				task := decodeBacklinksTaskReq(t, c.Body)
				if task["limit"] != float64(100) {
					t.Errorf("referring_domains limit = %v, want 100", task["limit"])
				}
				if task["filters"] == nil {
					t.Errorf("referring_domains missing anti-spam filter pushdown")
				}
			}
		}
		if !sawRD {
			t.Fatal("expected /v3/backlinks/referring_domains/live call")
		}

		wantURL := projectToolsBaseURL + "/projects/" + pid + "/backlinks"
		if out.Meta["projectId"] != pid || out.Meta["url"] != wantURL {
			t.Fatalf("Meta = %v, want projectId=%s url=%s", out.Meta, pid, wantURL)
		}
		if !strings.Contains(out.Text, "example.com") || !strings.Contains(out.Text, "docs.example.org") {
			t.Fatalf("Text missing expected summary/table rows: %q", out.Text)
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("subfolder returns referringDomains null and non-empty scopeNote", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, nil)
		// Subfolder overview runs 2 parallel backlinks/live reads (as_is and one_per_domain), zero referring_domains calls.
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

		pid := f.project.ID.String()
		out := f.invokeOK(t, mcpCallerCtx(), "get_backlinks_overview",
			fmt.Sprintf(`{"projectId":%q,"target":"https://example.com/blog/"}`, pid))

		sc := wireMap(t, out.StructuredContent)
		assertNoSnakeCaseKeys(t, "subfolder overview output", sc)

		def := findDef(t, f.reg.List(ListOptions{}), "get_backlinks_overview")
		if err := resolveDraft202012(t, "subfolder overview output", def.OutputSchema).Validate(sc); err != nil {
			t.Fatalf("subfolder structuredContent failed OutputSchema validation: %v", err)
		}

		if sc["scope"] != "subfolder" {
			t.Fatalf("scope = %v, want subfolder", sc["scope"])
		}
		rdVal, present := sc["referringDomains"]
		if !present || rdVal != nil {
			t.Fatalf("referringDomains present=%v val=%v, want explicit JSON null", present, rdVal)
		}
		note, _ := sc["scopeNote"].(string)
		if strings.TrimSpace(note) == "" {
			t.Fatalf("scopeNote = %q, want non-empty explanation", note)
		}
		if !strings.Contains(out.Text, note) {
			t.Fatalf("Text does not include scopeNote %q: %q", note, out.Text)
		}
		for _, c := range f.srv.Calls() {
			if c.Path == "/v3/backlinks/referring_domains/live" {
				t.Fatal("subfolder overview must not call referring_domains/live")
			}
		}
		f.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("parallel hard error propagation is race-free", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		// DataForSEOClient retries 502 up to 3 attempts; enqueue enough 502s to exhaust retries deterministically.
		for range 4 {
			f.srv.Enqueue(backlinksInlineCassette(t, "rd-502", "/v3/backlinks/referring_domains/live", http.StatusBadGateway, map[string]any{
				"status_code": 50000, "status_message": "Upstream bad gateway",
			}))
		}

		out := f.invoke(t, mcpCallerCtx(), "get_backlinks_overview",
			fmt.Sprintf(`{"projectId":%q,"target":"example.com","scope":"subdomains"}`, f.project.ID))
		if code := errorCode(t, out); code != "upstream_unavailable" {
			t.Fatalf("parallel error code = %q, want upstream_unavailable (text=%q)", code, out.Text)
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})
}

func TestBacklinksTools_ProfileCamelCaseFiltersAndDoSGuard(t *testing.T) {
	f := newBacklinksToolsFixture(t, nil)
	f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

	pid := f.project.ID.String()
	args := fmt.Sprintf(`{
		"projectId": %q,
		"target": "example.com",
		"scope": "subdomains",
		"page": 1,
		"pageSize": 50,
		"sortField": "domainRank",
		"sortOrder": "desc",
		"mode": "as_is",
		"hideSpam": true,
		"filters": {
			"include": "news",
			"minDomainRank": 20,
			"linkType": "dofollow",
			"hideLost": true,
			"hideBroken": true,
			"domainFrom": "partner.example.org"
		}
	}`, pid)
	out := f.invokeOK(t, mcpCallerCtx(), "get_backlinks_profile", args)

	sc := wireMap(t, out.StructuredContent)
	assertNoSnakeCaseKeys(t, "get_backlinks_profile output", sc)

	def := findDef(t, f.reg.List(ListOptions{}), "get_backlinks_profile")
	if err := resolveDraft202012(t, "profile output", def.OutputSchema).Validate(sc); err != nil {
		t.Fatalf("profile structuredContent failed OutputSchema validation: %v", err)
	}

	if sc["target"] != "example.com" || sc["scope"] != "subdomains" || sc["mode"] != "as_is" ||
		sc["hideSpam"] != true || sc["page"] != float64(1) || sc["pageSize"] != float64(50) ||
		sc["totalCount"] != float64(125) || sc["hasMore"] != true {
		t.Fatalf("profile envelope = %v", sc)
	}

	rows, ok := sc["rows"].([]any)
	if !ok || len(rows) != 3 {
		t.Fatalf("profile rows = %v, want 3 rows", sc["rows"])
	}
	row0 := rows[0].(map[string]any)
	if row0["urlFrom"] != "https://docs.example.org/guides/b2b-analytics" ||
		row0["domainFrom"] != "docs.example.org" ||
		row0["urlTo"] != "https://example.com/platform" ||
		row0["domainFromRank"] != float64(74) ||
		row0["spamScore"] != float64(8) ||
		row0["firstSeen"] != "2025-04-12 09:30:00 +00:00" ||
		row0["lastSeen"] != "2026-11-28 06:00:00 +00:00" ||
		row0["isLost"] != false ||
		row0["isBroken"] != false ||
		!slices.Equal(anyStrings(row0["relAttributes"]), []string{"noopener"}) {
		t.Fatalf("row0 camelCase DTO mismatch: %v", row0)
	}
	// Row 2 has null rel_attributes and is_broken: true upstream -> must emit [] (never null) and isBroken: true.
	row2 := rows[2].(map[string]any)
	if rel, ok := row2["relAttributes"].([]any); !ok || len(rel) != 0 {
		t.Fatalf("row2 relAttributes = %T (%v), want empty []", row2["relAttributes"], row2["relAttributes"])
	}
	if row2["isBroken"] != true || row2["isLost"] != false {
		t.Fatalf("row2 status flags = %v", row2)
	}

	// Verify exact DataForSEO payload sent upstream.
	calls := f.srv.Calls()
	if len(calls) != 1 || calls[0].Path != "/v3/backlinks/backlinks/live" {
		t.Fatalf("unexpected upstream calls: %d", len(calls))
	}
	task := decodeBacklinksTaskReq(t, calls[0].Body)
	if task["mode"] != "as_is" {
		t.Errorf("upstream mode = %v, want as_is", task["mode"])
	}
	if !slices.Equal(anyStrings(task["order_by"]), []string{"domain_from_rank,desc"}) {
		t.Errorf("upstream order_by = %v, want [domain_from_rank,desc]", task["order_by"])
	}
	var filterBuf bytes.Buffer
	filterEnc := json.NewEncoder(&filterBuf)
	filterEnc.SetEscapeHTML(false)
	if err := filterEnc.Encode(task["filters"]); err != nil {
		t.Fatalf("encode filters: %v", err)
	}
	rawFilter := filterBuf.String()
	for _, wantFrag := range []string{
		`"backlink_spam_score","<",40`,
		`"backlink_spam_score","=",null`,
		`"url_from","ilike","%news%"`,
		`"domain_from_rank",">=",20`,
		`"dofollow","=",true`,
		`"is_lost","=",false`,
		`"is_broken","=",false`,
		`"domain_from","=","partner.example.org"`,
	} {
		if !strings.Contains(rawFilter, wantFrag) {
			t.Errorf("upstream filters missing %s: %s", wantFrag, rawFilter)
		}
	}

	wantURL := projectToolsBaseURL + "/projects/" + pid + "/backlinks"
	if out.Meta["projectId"] != pid || out.Meta["url"] != wantURL {
		t.Fatalf("Meta = %v, want projectId=%s url=%s", out.Meta, pid, wantURL)
	}
	if !strings.Contains(out.Text, "docs.example.org") || !strings.Contains(out.Text, " | ") {
		t.Fatalf("Text missing formatted table output: %q", out.Text)
	}

	// DoS guard: >20,000 JSON elements returns input_too_large before reaching handler or upstream.
	tooBig := `{"x":[` + strings.TrimSuffix(strings.Repeat("1,", MaxToolInputElements), ",") + `]}`
	dosOut := f.invoke(t, mcpCallerCtx(), "get_backlinks_profile", tooBig)
	if code := errorCode(t, dosOut); code != "input_too_large" {
		t.Fatalf("DoS guard code = %q, want input_too_large (text=%q)", code, dosOut.Text)
	}
	if len(f.srv.Calls()) != 1 {
		t.Fatalf("DoS guard allowed upstream call: total calls = %d, want 1", len(f.srv.Calls()))
	}
	f.srv.AssertPositiveCallBudget(t, 1)
}

func TestBacklinksTools_ProjectIsolationAndUnknownProject(t *testing.T) {
	t.Run("WithInjectedProjectID overrides forged caller projectId", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

		validPID := f.project.ID.String()
		forgedPID := uuid.NewString()
		ctx := WithInjectedProjectID(mcpCallerCtx(), validPID)

		out := f.invokeOK(t, ctx, "get_backlinks_profile",
			fmt.Sprintf(`{"projectId":%q,"target":"example.com"}`, forgedPID))
		wantURL := projectToolsBaseURL + "/projects/" + validPID + "/backlinks"
		if out.Meta["projectId"] != validPID || out.Meta["url"] != wantURL {
			t.Fatalf("Meta = %v, want injected projectId=%s url=%s", out.Meta, validPID, wantURL)
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("unknown and all-zero projectId return not_found with zero upstream calls", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, nil)
		badIDs := []string{uuid.NewString(), uuid.Nil.String()}
		for _, tool := range []string{"get_backlinks_overview", "get_backlinks_profile"} {
			for _, badID := range badIDs {
				out := f.invoke(t, mcpCallerCtx(), tool,
					fmt.Sprintf(`{"projectId":%q,"target":"example.com"}`, badID))
				if code := errorCode(t, out); code != "not_found" {
					t.Errorf("%s(%s): code = %q, want not_found (text=%q)", tool, badID, code, out.Text)
				}
			}
		}
		if n := len(f.srv.Calls()); n != 0 {
			t.Fatalf("unknown/nil projectId triggered %d upstream calls, want 0", n)
		}
		f.srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("budget exceeded maps to code budget_exceeded with zero upstream calls", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, func(s *external.RuntimeSettings) {
			s.SingleCallUSDLimit = 0.001
			s.DailyUSDLimit = 0.001
		})
		pid := f.project.ID.String()
		for _, tool := range []string{"get_backlinks_overview", "get_backlinks_profile"} {
			out := f.invoke(t, mcpCallerCtx(), tool,
				fmt.Sprintf(`{"projectId":%q,"target":"example.com"}`, pid))
			if code := errorCode(t, out); code != "budget_exceeded" {
				t.Errorf("%s budget error code = %q, want budget_exceeded (text=%q)", tool, code, out.Text)
			}
		}
		if n := len(f.srv.Calls()); n != 0 {
			t.Fatalf("budget-exceeded calls triggered %d upstream calls, want 0", n)
		}
		f.srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("nil backlinks service returns external_not_configured without panicking", func(t *testing.T) {
		f := newBacklinksToolsFixture(t, nil)
		reg, err := NewDefaultRegistry(ToolDeps{
			ProjectToolDeps: ProjectToolDeps{Projects: f.projects},
			Logger:          slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatalf("NewDefaultRegistry: %v", err)
		}
		pid := f.project.ID.String()
		for _, tool := range []string{"get_backlinks_overview", "get_backlinks_profile"} {
			out, invokeErr := reg.Invoke(mcpCallerCtx(), tool, json.RawMessage(fmt.Sprintf(`{"projectId":%q,"target":"example.com"}`, pid)))
			if invokeErr != nil {
				t.Fatalf("%s protocol error: %v", tool, invokeErr)
			}
			if code := errorCode(t, out); code != "external_not_configured" {
				t.Errorf("%s nil-service code = %q, want external_not_configured (text=%q)", tool, code, out.Text)
			}
		}
	})
}

func TestBacklinksTools_StdioAndHTTPTransportParity(t *testing.T) {
	srv := dummyvendor.New(t)
	// Enqueue 3 identical cassette sets (one per transport: in-memory, stdio, streamable HTTP).
	for range 3 {
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
	}

	type transportResult struct {
		overview any
		profile  any
	}

	runSession := func(t *testing.T, label string, cs *mcp.ClientSession, pid string) transportResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		callStructured := func(tool string, args map[string]any) any {
			t.Helper()
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil {
				t.Fatalf("%s: CallTool(%s): %v", label, tool, err)
			}
			if res.IsError {
				t.Fatalf("%s: CallTool(%s) IsError: %+v", label, tool, res.StructuredContent)
			}
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatalf("%s: marshal %s: %v", label, tool, err)
			}
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("%s: unmarshal %s: %v", label, tool, err)
			}
			return decoded
		}

		ov := callStructured("get_backlinks_overview", map[string]any{
			"projectId": pid,
			"target":    "https://www.Example.com/",
			"scope":     "subdomains",
			"hideSpam":  true,
		})
		prof := callStructured("get_backlinks_profile", map[string]any{
			"projectId": pid,
			"target":    "example.com",
			"scope":     "subdomains",
			"page":      1,
			"pageSize":  50,
			"sortField": "domainRank",
			"sortOrder": "desc",
			"mode":      "one_per_domain",
			"hideSpam":  true,
		})
		return transportResult{overview: ov, profile: prof}
	}

	clientInfo := &mcp.Implementation{Name: "backlinks-parity-client", Version: "1"}
	results := map[string]transportResult{}

	// 1. In-memory transport.
	{
		f := newBacklinksToolsFixtureWithVendor(t, srv, nil)
		mcpSrv := NewServer(f.reg, ServerOptions{
			Version: "0.7.0-parity",
			Source:  SourceStdio,
			BaseURL: projectToolsBaseURL,
			Logger:  discardLogger(),
		})
		cs := connectInMemory(t, mcpSrv, mcp.NewClient(clientInfo, nil))
		results["inmem"] = runSession(t, "inmem", cs, f.project.ID.String())
	}

	// 2. Stdio transport (mcp.IOTransport over pipes).
	{
		f := newBacklinksToolsFixtureWithVendor(t, srv, nil)
		mcpSrv := NewServer(f.reg, ServerOptions{
			Version: "0.7.0-parity",
			Source:  SourceStdio,
			BaseURL: projectToolsBaseURL,
			Logger:  discardLogger(),
		})
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return mcpSrv.Run(context.Background(), &mcp.IOTransport{
				Reader: io.NopCloser(stdin),
				Writer: backlinksNopWriteCloser{stdout},
			})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			stdio.CloseStdin()
			cancel()
			t.Fatalf("stdio connect: %v", err)
		}
		results["stdio"] = runSession(t, "stdio", cs, f.project.ID.String())
		stdio.CloseStdin()
		if err := stdio.Wait(10 * time.Second); err != nil {
			cancel()
			t.Fatalf("stdio wait: %v", err)
		}
		_ = cs.Close()
		cancel()

		// Verify stdio stdout emitted strictly JSON-RPC 2.0 frames.
		rawOut := strings.TrimSpace(stdio.Stdout.String())
		if rawOut == "" {
			t.Fatal("stdio stdout was empty")
		}
		for i, line := range strings.Split(rawOut, "\n") {
			var frame map[string]any
			if err := json.Unmarshal([]byte(line), &frame); err != nil || frame["jsonrpc"] != "2.0" {
				t.Fatalf("stdio stdout line %d is not a JSON-RPC 2.0 frame: %q", i, line)
			}
		}
	}

	// 3. Streamable HTTP transport (/mcp).
	{
		f := newBacklinksToolsFixtureWithVendor(t, srv, nil)
		sdkHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return NewServer(f.reg, ServerOptions{
				Version: "0.7.0-parity",
				Source:  SourceHTTP,
				BaseURL: projectToolsBaseURL,
				Logger:  discardLogger(),
			})
		}, &mcp.StreamableHTTPOptions{
			Stateless:    false,
			JSONResponse: true,
			Logger:       discardLogger(),
		})
		mux := http.NewServeMux()
		mux.Handle("/mcp", sdkHandler)
		ts := httptest.NewServer(mux)
		defer ts.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			HTTPClient: ts.Client(),
		}, nil)
		if err != nil {
			cancel()
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		results["http"] = runSession(t, "http", cs, f.project.ID.String())
		if err := cs.Close(); err != nil {
			cancel()
			t.Fatalf("streamable HTTP close: %v", err)
		}
		cancel()
	}

	want := results["inmem"]
	for _, label := range []string{"stdio", "http"} {
		got := results[label]
		if !reflect.DeepEqual(want.overview, got.overview) {
			w, _ := json.MarshalIndent(want.overview, "", "  ")
			g, _ := json.MarshalIndent(got.overview, "", "  ")
			t.Fatalf("get_backlinks_overview structuredContent differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
		if !reflect.DeepEqual(want.profile, got.profile) {
			w, _ := json.MarshalIndent(want.profile, "", "  ")
			g, _ := json.MarshalIndent(got.profile, "", "  ")
			t.Fatalf("get_backlinks_profile structuredContent differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
	}

	srv.AssertPositiveCallBudget(t, 3)
}
