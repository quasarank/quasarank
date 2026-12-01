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
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

type domainSerpStaticSettings struct {
	settings external.RuntimeSettings
}

func (s domainSerpStaticSettings) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return s.settings, nil
}

type domainSerpNopWriteCloser struct {
	io.Writer
}

func (domainSerpNopWriteCloser) Close() error { return nil }

type domainSerpToolsFixture struct {
	srv         *dummyvendor.Server
	clk         *fakeclock.Clock
	ledger      domain.SpendLedgerStore
	cache       *filecache.Store
	projects    *projects.Service
	keywords    *keywords.Service
	locations   *keywords.LocationCatalog
	domainIntel *domainintel.Service
	widgets     *WidgetStore
	reg         *Registry
	logs        *bytes.Buffer
	project     projects.Project
}

func newDomainSerpToolsFixture(t *testing.T, mutateSettings func(*external.RuntimeSettings)) *domainSerpToolsFixture {
	t.Helper()
	srv := dummyvendor.New(t)
	return newDomainSerpToolsFixtureWithVendor(t, srv, mutateSettings)
}

func newDomainSerpToolsFixtureWithVendor(t *testing.T, srv *dummyvendor.Server, mutateSettings func(*external.RuntimeSettings)) *domainSerpToolsFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	bundle, _ := openMCPSQLiteBundle(t)
	projSvc := projects.NewService(bundle.Projects)

	dom := "example.com"
	usCountry := "US"
	usLoc := 2840
	usLang := "en"
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:            "Domain SERP MCP Project",
		Domain:          &dom,
		DefaultCountry:  &usCountry,
		LocationCode:    &usLoc,
		DefaultLanguage: &usLang,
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
	sp := domainSerpStaticSettings{settings: settings}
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
	locations := keywords.NewLocationCatalog(dfsClient, cache)
	kwSvc := keywords.NewService(keywords.ServiceOptions{
		Repo:        bundle.KeywordsRepo,
		Projects:    projSvc,
		Cache:       cache,
		DataForSEO:  dfsClient,
		BudgetGuard: guard,
		Locations:   locations,
		Clock:       clk.Now,
		Sleep:       clk.Sleep,
		Logger:      slog.New(slog.DiscardHandler),
	})
	diSvc := domainintel.NewService(domainintel.ServiceOptions{
		DFS:         dfsClient,
		BudgetGuard: guard,
		Cache:       cache,
		Projects:    projSvc,
		Keywords:    kwSvc,
		Locations:   locations,
		Logger:      slog.New(slog.DiscardHandler),
		Now:         clk.Now,
	})

	logs := &bytes.Buffer{}
	logger := newCapturingLogger(logs)
	widgets := NewWidgetStore(cache, projSvc, logger)
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: projSvc},
		DomainSerpToolDeps: DomainSerpToolDeps{
			DomainIntel: diSvc,
			Locations:   locations,
		},
		Widgets: widgets,
		Logger:  logger,
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}

	return &domainSerpToolsFixture{
		srv:         srv,
		clk:         clk,
		ledger:      bundle.SpendLedger,
		cache:       cache,
		projects:    projSvc,
		keywords:    kwSvc,
		locations:   locations,
		domainIntel: diSvc,
		widgets:     widgets,
		reg:         reg,
		logs:        logs,
		project:     proj,
	}
}

func (f *domainSerpToolsFixture) invoke(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out, err := f.reg.Invoke(ctx, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Invoke(%s): protocol error %v", tool, err)
	}
	return out
}

func (f *domainSerpToolsFixture) invokeOK(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out := f.invoke(t, ctx, tool, args)
	if out.IsError {
		t.Fatalf("Invoke(%s, %s) IsError: %s", tool, args, out.Text)
	}
	return out
}

func (f *domainSerpToolsFixture) paidLedgerCount(t *testing.T) (paidCalls int, effectiveMicroUSD int64) {
	t.Helper()
	now := f.clk.Now().UTC()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	totals, err := f.ledger.TodaySpend(context.Background(), dayStart, nil)
	if err != nil {
		t.Fatalf("ledger.TodaySpend: %v", err)
	}
	return totals.PaidCallCount, totals.EffectiveMicroUSD
}

func domainSerpInlineCassette(t *testing.T, name, method, path string, status int, body any) dummyvendor.Cassette {
	t.Helper()
	var raw json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal inline cassette %s body: %v", name, err)
		}
		raw = b
	}
	headers := map[string]string{
		"Authorization": "Basic *",
		"Accept":        "application/json",
	}
	if method == http.MethodPost {
		headers["Content-Type"] = "application/json"
	}
	return dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       name,
		Provenance: "inline mcp domain_serp test fixture",
		Request: dummyvendor.RequestSpec{
			Method:  method,
			Path:    path,
			Headers: headers,
		},
		Response: dummyvendor.ResponseSpec{
			Status:  status,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    raw,
		},
	}
}

func cloneSerpTaskGetCassette(t *testing.T, taskID string) dummyvendor.Cassette {
	t.Helper()
	base := dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-get-200")
	base.Name = "serp-task-get-" + taskID
	base.Request.Path = "/v3/serp/google/organic/task_get/advanced/" + taskID
	var env map[string]any
	if err := json.Unmarshal(base.Response.Body, &env); err != nil {
		t.Fatalf("unmarshal golden task_get body: %v", err)
	}
	tasks := env["tasks"].([]any)
	task0 := tasks[0].(map[string]any)
	task0["id"] = taskID
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal task_get body: %v", err)
	}
	base.Response.Body = b
	return base
}

func TestDomainSerpTools_Group3Complete7of7SchemasAnnotationsAndSAMStripping(t *testing.T) {
	defs := DomainSerpTools(DomainSerpToolDeps{})
	if len(defs) != 5 {
		t.Fatalf("DomainSerpTools returned %d defs, want 5", len(defs))
	}

	reg, err := NewDefaultRegistry(ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry(nil services): %v", err)
	}

	// Wave-safe assertion: exact 7/7 tools in domain_serp without hardcoding a global tool count.
	group3 := reg.List(ListOptions{Groups: []string{"domain_serp"}, IncludeWidgets: true})
	wantGroup3 := []string{
		"find_serp_competitors",
		"get_backlinks_overview",
		"get_backlinks_profile",
		"get_domain_keyword_suggestions",
		"get_domain_overview",
		"get_serp_results",
		"search_serp_locations",
	}
	if got := defNames(group3); !slices.Equal(got, wantGroup3) {
		t.Fatalf("domain_serp tools = %v, want exact 7/7 %v", got, wantGroup3)
	}

	type expectSpec struct {
		proj, write  bool
		ro, d, ow    bool
		freeNoCredit bool
	}
	specs := map[string]expectSpec{
		"get_domain_overview":            {proj: true, write: true, ro: false, d: false, ow: true, freeNoCredit: false},
		"get_domain_keyword_suggestions": {proj: true, write: true, ro: false, d: false, ow: true, freeNoCredit: false},
		"get_serp_results":               {proj: true, write: true, ro: false, d: false, ow: true, freeNoCredit: false},
		"search_serp_locations":          {proj: false, write: false, ro: true, d: false, ow: false, freeNoCredit: true},
		"find_serp_competitors":          {proj: true, write: true, ro: false, d: false, ow: true, freeNoCredit: false},
		"get_backlinks_overview":         {proj: true, write: true, ro: false, d: false, ow: true, freeNoCredit: false},
		"get_backlinks_profile":          {proj: true, write: true, ro: false, d: false, ow: true, freeNoCredit: false},
	}

	for _, def := range group3 {
		want, ok := specs[def.Name]
		if !ok {
			t.Fatalf("unexpected tool in domain_serp: %q", def.Name)
		}
		if def.Group != "domain_serp" {
			t.Errorf("%s: Group = %q, want domain_serp", def.Name, def.Group)
		}
		if def.RequiresProjectID != want.proj || def.IsWrite != want.write || def.IsWidget || def.WidgetSource {
			t.Errorf("%s: flags = {RequiresProjectID:%v IsWrite:%v IsWidget:%v WidgetSource:%v}, want {RequiresProjectID:%v IsWrite:%v IsWidget:false WidgetSource:false}",
				def.Name, def.RequiresProjectID, def.IsWrite, def.IsWidget, def.WidgetSource, want.proj, want.write)
		}
		wantAnn := ToolAnnotations{ReadOnlyHint: want.ro, DestructiveHint: want.d, OpenWorldHint: want.ow}
		if def.Annotations == nil || *def.Annotations != wantAnn {
			t.Errorf("%s: Annotations = %+v, want %+v", def.Name, def.Annotations, wantAnn)
		}
		if strings.TrimSpace(def.Title) == "" || strings.TrimSpace(def.Description) == "" {
			t.Errorf("%s: title or description is empty", def.Name)
		}
		if want.freeNoCredit && !strings.Contains(def.Description, "Uses no credits.") {
			t.Errorf("%s: free tool description missing 'Uses no credits.': %q", def.Name, def.Description)
		}
		if !want.freeNoCredit && strings.Contains(def.Description, "Uses no credits.") {
			t.Errorf("%s: paid tool description must not claim 'Uses no credits.': %q", def.Name, def.Description)
		}

		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: AssertOpenOutputSchema: %v", def.Name, err)
		}

		inObj := schemaObject(t, def.InputSchema)
		if inObj["additionalProperties"] != false {
			t.Errorf("%s: input schema additionalProperties = %v, want false", def.Name, inObj["additionalProperties"])
		}
		assertNoSnakeCaseKeys(t, def.Name+" input schema properties", inObj["properties"])
		assertNoSnakeCaseKeys(t, def.Name+" output schema properties", schemaObject(t, def.OutputSchema)["properties"])
	}

	// Verify get_serp_results specifically keeps WidgetSource == false, omits resultId,
	// and declares additionalProperties: false on nested queries.items.
	serpDef := findDef(t, group3, "get_serp_results")
	if serpDef.WidgetSource {
		t.Fatal("get_serp_results must keep WidgetSource == false in Closed Loop 2")
	}
	if strings.Contains(string(serpDef.OutputSchema), "resultId") {
		t.Fatalf("get_serp_results OutputSchema must omit resultId in Closed Loop 2: %s", serpDef.OutputSchema)
	}
	serpProps := schemaObject(t, serpDef.InputSchema)["properties"].(map[string]any)
	queriesSchema, ok := serpProps["queries"].(map[string]any)
	if !ok {
		t.Fatalf("get_serp_results missing queries property: %v", serpProps)
	}
	queryItemSchema, ok := queriesSchema["items"].(map[string]any)
	if !ok || queryItemSchema["additionalProperties"] != false {
		t.Fatalf("get_serp_results queries.items must declare additionalProperties: false, got %v", queriesSchema["items"])
	}
	assertNoSnakeCaseKeys(t, "get_serp_results queries.items properties", queryItemSchema["properties"])

	// Verify SAM StripProjectID strips projectId from the 4 new project-scoped tools (and backlinks tools)
	// while leaving search_serp_locations untouched.
	samGroup3 := reg.List(ListOptions{Groups: []string{"domain_serp"}, StripProjectID: true})
	for _, name := range []string{
		"get_domain_overview",
		"get_domain_keyword_suggestions",
		"get_serp_results",
		"find_serp_competitors",
	} {
		def := findDef(t, samGroup3, name)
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

	locNormal := findDef(t, group3, "search_serp_locations")
	locSAM := findDef(t, samGroup3, "search_serp_locations")
	if !bytes.Equal(locNormal.InputSchema, locSAM.InputSchema) {
		t.Fatalf("search_serp_locations SAM InputSchema changed:\nnormal: %s\nsam:    %s", locNormal.InputSchema, locSAM.InputSchema)
	}
	locRequired := anyStrings(schemaObject(t, locSAM.InputSchema)["required"])
	if !slices.Contains(locRequired, "query") || !slices.Contains(locRequired, "countryCode") {
		t.Fatalf("search_serp_locations SAM required = %v, want query & countryCode", locRequired)
	}
}

func TestDomainSerpTools_SchemaAgreement(t *testing.T) {
	reg, err := NewDefaultRegistry(ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}

	pid := uuid.NewString()

	// 1. get_domain_overview & 2. get_domain_keyword_suggestions (identical wire input contract).
	for _, tool := range []string{"get_domain_overview", "get_domain_keyword_suggestions"} {
		dom := func(extra string) string {
			return fmt.Sprintf(`{"projectId":%q,"domain":"example.com"%s}`, pid, extra)
		}
		assertSchemaAgreement(t, reg, tool, []schemaCase{
			{Name: "minimal", Args: dom(""), Valid: true},
			{Name: "full", Args: dom(`,"scope":"subdomains","includeSubdomains":true,"locationCode":2840,"languageCode":"en"`), Valid: true},
			{Name: "scope domain", Args: dom(`,"scope":"domain"`), Valid: true},
			{Name: "scope subfolder", Args: dom(`,"scope":"subfolder"`), Valid: true},
			{Name: "scope exact_url", Args: dom(`,"scope":"exact_url"`), Valid: true},
			{Name: "scope url alias", Args: dom(`,"scope":"url"`), Valid: true},
			{Name: "scope invalid", Args: dom(`,"scope":"host"`), Valid: false},
			{Name: "scope empty", Args: dom(`,"scope":""`), Valid: false},
			{Name: "includeSubdomains false", Args: dom(`,"includeSubdomains":false`), Valid: true},
			{Name: "includeSubdomains wrong type", Args: dom(`,"includeSubdomains":"false"`), Valid: false},
			{Name: "locationCode 1", Args: dom(`,"locationCode":1`), Valid: true},
			{Name: "locationCode 0", Args: dom(`,"locationCode":0`), Valid: false},
			{Name: "locationCode negative", Args: dom(`,"locationCode":-5`), Valid: false},
			{Name: "locationCode wrong type", Args: dom(`,"locationCode":"2840"`), Valid: false},
			{Name: "languageCode 2 chars", Args: dom(`,"languageCode":"en"`), Valid: true},
			{Name: "languageCode 10 chars", Args: dom(`,"languageCode":"abcdefghij"`), Valid: true},
			{Name: "languageCode 1 char", Args: dom(`,"languageCode":"e"`), Valid: false},
			{Name: "languageCode 11 chars", Args: dom(`,"languageCode":"abcdefghijk"`), Valid: false},
			{Name: "missing projectId", Args: `{"domain":"example.com"}`, Valid: false},
			{Name: "bad projectId", Args: `{"projectId":"not-a-uuid","domain":"example.com"}`, Valid: false},
			{Name: "missing domain", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
			{Name: "empty domain", Args: fmt.Sprintf(`{"projectId":%q,"domain":""}`, pid), Valid: false},
			{Name: "domain 2048 runes", Args: fmt.Sprintf(`{"projectId":%q,"domain":%q}`, pid, "https://example.com/"+strings.Repeat("a", 2028)), Valid: true},
			{Name: "domain 2049 runes", Args: fmt.Sprintf(`{"projectId":%q,"domain":%q}`, pid, "https://example.com/"+strings.Repeat("a", 2029)), Valid: false},
			{Name: "unknown key", Args: dom(`,"extra":1`), Valid: false},
			{Name: "snake_case key", Args: dom(`,"include_subdomains":false`), Valid: false},
			{Name: "case-variant key", Args: dom(`,"LocationCode":2840`), Valid: false},
		})
	}

	// 3. get_serp_results
	serpArgs := func(extra string) string {
		return fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"b2b crm software"}]%s}`, pid, extra)
	}
	tenQueries := make([]string, 10)
	for i := range tenQueries {
		tenQueries[i] = fmt.Sprintf(`{"keyword":"kw %d"}`, i+1)
	}
	elevenQueries := append(slices.Clone(tenQueries), `{"keyword":"kw 11"}`)
	assertSchemaAgreement(t, reg, "get_serp_results", []schemaCase{
		{Name: "minimal", Args: serpArgs(""), Valid: true},
		{Name: "full", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"b2b crm","locationCode":2840,"locationName":"San Francisco,California,United States","languageCode":"en","device":"mobile"}],"depth":100,"finalUrls":true}`, pid), Valid: true},
		{Name: "device desktop", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"b2b crm","device":"desktop"}]}`, pid), Valid: true},
		{Name: "device tablet invalid", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"b2b crm","device":"tablet"}]}`, pid), Valid: false},
		{Name: "depth 10", Args: serpArgs(`,"depth":10`), Valid: true},
		{Name: "depth 50", Args: serpArgs(`,"depth":50`), Valid: true},
		{Name: "depth 100", Args: serpArgs(`,"depth":100`), Valid: true},
		{Name: "depth 0 invalid", Args: serpArgs(`,"depth":0`), Valid: false},
		{Name: "depth 15 invalid", Args: serpArgs(`,"depth":15`), Valid: false},
		{Name: "depth 110 invalid", Args: serpArgs(`,"depth":110`), Valid: false},
		{Name: "depth wrong type", Args: serpArgs(`,"depth":"10"`), Valid: false},
		{Name: "finalUrls false", Args: serpArgs(`,"finalUrls":false`), Valid: true},
		{Name: "finalUrls wrong type", Args: serpArgs(`,"finalUrls":"true"`), Valid: false},
		{Name: "10 queries max", Args: fmt.Sprintf(`{"projectId":%q,"queries":[%s]}`, pid, strings.Join(tenQueries, ",")), Valid: true},
		{Name: "11 queries over max", Args: fmt.Sprintf(`{"projectId":%q,"queries":[%s]}`, pid, strings.Join(elevenQueries, ",")), Valid: false},
		{Name: "0 queries", Args: fmt.Sprintf(`{"projectId":%q,"queries":[]}`, pid), Valid: false},
		{Name: "missing queries", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "missing keyword in query", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{}]}`, pid), Valid: false},
		{Name: "empty keyword", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":""}]}`, pid), Valid: false},
		{Name: "keyword 255 runes", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":%q}]}`, pid, strings.Repeat("k", 255)), Valid: true},
		{Name: "keyword 256 runes", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":%q}]}`, pid, strings.Repeat("k", 256)), Valid: false},
		{Name: "locationCode 0 in query", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","locationCode":0}]}`, pid), Valid: false},
		{Name: "locationName empty", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","locationName":""}]}`, pid), Valid: false},
		{Name: "locationName 200 runes", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","locationName":%q}]}`, pid, strings.Repeat("a", 200)), Valid: true},
		{Name: "locationName 201 runes", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","locationName":%q}]}`, pid, strings.Repeat("a", 201)), Valid: false},
		{Name: "languageCode 1 char in query", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","languageCode":"e"}]}`, pid), Valid: false},
		{Name: "languageCode 11 chars in query", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","languageCode":"abcdefghijk"}]}`, pid), Valid: false},
		{Name: "nested unknown key", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"crm","extra":1}]}`, pid), Valid: false},
		{Name: "nested case-variant key", Args: fmt.Sprintf(`{"projectId":%q,"queries":[{"Keyword":"crm"}]}`, pid), Valid: false},
		{Name: "top-level unknown key", Args: serpArgs(`,"extra":1`), Valid: false},
		{Name: "top-level snake_case key", Args: serpArgs(`,"final_urls":true`), Valid: false},
		{Name: "missing projectId", Args: `{"queries":[{"keyword":"crm"}]}`, Valid: false},
	})

	// 4. search_serp_locations
	assertSchemaAgreement(t, reg, "search_serp_locations", []schemaCase{
		{Name: "minimal US", Args: `{"query":"San Francisco","countryCode":"US"}`, Valid: true},
		{Name: "lowercase uk", Args: `{"query":"London","countryCode":"uk"}`, Valid: true},
		{Name: "unassigned 2-letter ZZ passes schema", Args: `{"query":"City","countryCode":"ZZ"}`, Valid: true},
		{Name: "query 1 rune", Args: `{"query":"a","countryCode":"US"}`, Valid: true},
		{Name: "query 100 runes", Args: fmt.Sprintf(`{"query":%q,"countryCode":"US"}`, strings.Repeat("a", 100)), Valid: true},
		{Name: "query 101 runes", Args: fmt.Sprintf(`{"query":%q,"countryCode":"US"}`, strings.Repeat("a", 101)), Valid: false},
		{Name: "empty query", Args: `{"query":"","countryCode":"US"}`, Valid: false},
		{Name: "missing query", Args: `{"countryCode":"US"}`, Valid: false},
		{Name: "missing countryCode", Args: `{"query":"Austin"}`, Valid: false},
		{Name: "empty countryCode", Args: `{"query":"Austin","countryCode":""}`, Valid: false},
		{Name: "1-letter countryCode", Args: `{"query":"Austin","countryCode":"U"}`, Valid: false},
		{Name: "3-letter countryCode", Args: `{"query":"Austin","countryCode":"USA"}`, Valid: false},
		{Name: "numeric countryCode", Args: `{"query":"Austin","countryCode":"12"}`, Valid: false},
		{Name: "query wrong type", Args: `{"query":123,"countryCode":"US"}`, Valid: false},
		{Name: "unknown key", Args: `{"query":"Austin","countryCode":"US","extra":1}`, Valid: false},
		{Name: "snake_case key", Args: `{"query":"Austin","country_code":"US"}`, Valid: false},
		{Name: "case-variant key", Args: `{"query":"Austin","CountryCode":"US"}`, Valid: false},
		{Name: "unexpected projectId", Args: fmt.Sprintf(`{"projectId":%q,"query":"Austin","countryCode":"US"}`, pid), Valid: false},
	})

	// 5. find_serp_competitors
	comp := func(extra string) string {
		return fmt.Sprintf(`{"projectId":%q,"keywords":["b2b crm software"]%s}`, pid, extra)
	}
	hundredKws := make([]string, 100)
	for i := range hundredKws {
		hundredKws[i] = fmt.Sprintf(`"kw %d"`, i+1)
	}
	hundredOneKws := append(slices.Clone(hundredKws), `"kw 101"`)
	fiftyExcl := make([]string, 50)
	for i := range fiftyExcl {
		fiftyExcl[i] = fmt.Sprintf(`"d%d.example.com"`, i+1)
	}
	fiftyOneExcl := append(slices.Clone(fiftyExcl), `"d51.example.com"`)

	assertSchemaAgreement(t, reg, "find_serp_competitors", []schemaCase{
		{Name: "minimal", Args: comp(""), Valid: true},
		{Name: "full", Args: comp(`,"market":"US","locationCode":2840,"languageCode":"en","resultTypes":["organic","paid","featured_snippet","local_pack"],"excludeDomains":["example.com"],"includeSubdomains":false,"sortBy":"avg_position","limit":100,"offset":1000`), Valid: true},
		{Name: "100 keywords max", Args: fmt.Sprintf(`{"projectId":%q,"keywords":[%s]}`, pid, strings.Join(hundredKws, ",")), Valid: true},
		{Name: "101 keywords over max", Args: fmt.Sprintf(`{"projectId":%q,"keywords":[%s]}`, pid, strings.Join(hundredOneKws, ",")), Valid: false},
		{Name: "0 keywords", Args: fmt.Sprintf(`{"projectId":%q,"keywords":[]}`, pid), Valid: false},
		{Name: "missing keywords", Args: fmt.Sprintf(`{"projectId":%q}`, pid), Valid: false},
		{Name: "empty keyword item", Args: fmt.Sprintf(`{"projectId":%q,"keywords":[""]}`, pid), Valid: false},
		{Name: "keyword 120 runes", Args: fmt.Sprintf(`{"projectId":%q,"keywords":[%q]}`, pid, strings.Repeat("k", 120)), Valid: true},
		{Name: "keyword 121 runes", Args: fmt.Sprintf(`{"projectId":%q,"keywords":[%q]}`, pid, strings.Repeat("k", 121)), Valid: false},
		{Name: "market lowercase uk", Args: comp(`,"market":"uk"`), Valid: true},
		{Name: "market empty", Args: comp(`,"market":""`), Valid: false},
		{Name: "market 3 chars", Args: comp(`,"market":"USA"`), Valid: false},
		{Name: "market numeric", Args: comp(`,"market":"12"`), Valid: false},
		{Name: "locationCode 0", Args: comp(`,"locationCode":0`), Valid: false},
		{Name: "languageCode 1 char", Args: comp(`,"languageCode":"e"`), Valid: false},
		{Name: "languageCode 11 chars", Args: comp(`,"languageCode":"abcdefghijk"`), Valid: false},
		{Name: "resultTypes empty", Args: comp(`,"resultTypes":[]`), Valid: false},
		{Name: "resultTypes 5 items", Args: comp(`,"resultTypes":["organic","paid","featured_snippet","local_pack","organic"]`), Valid: false},
		{Name: "resultTypes ai_overview_reference invalid", Args: comp(`,"resultTypes":["ai_overview_reference"]`), Valid: false},
		{Name: "excludeDomains empty", Args: comp(`,"excludeDomains":[]`), Valid: false},
		{Name: "excludeDomains 50 items", Args: comp(fmt.Sprintf(`,"excludeDomains":[%s]`, strings.Join(fiftyExcl, ","))), Valid: true},
		{Name: "excludeDomains 51 items", Args: comp(fmt.Sprintf(`,"excludeDomains":[%s]`, strings.Join(fiftyOneExcl, ","))), Valid: false},
		{Name: "excludeDomains empty item", Args: comp(`,"excludeDomains":[""]`), Valid: false},
		{Name: "excludeDomains 256 runes", Args: comp(fmt.Sprintf(`,"excludeDomains":[%q]`, strings.Repeat("a", 256))), Valid: false},
		{Name: "sortBy visibility", Args: comp(`,"sortBy":"visibility"`), Valid: true},
		{Name: "sortBy traffic_estimate", Args: comp(`,"sortBy":"traffic_estimate"`), Valid: true},
		{Name: "sortBy keyword_count", Args: comp(`,"sortBy":"keyword_count"`), Valid: true},
		{Name: "sortBy invalid", Args: comp(`,"sortBy":"rank"`), Valid: false},
		{Name: "limit 1", Args: comp(`,"limit":1`), Valid: true},
		{Name: "limit 0", Args: comp(`,"limit":0`), Valid: false},
		{Name: "limit 101", Args: comp(`,"limit":101`), Valid: false},
		{Name: "offset 0", Args: comp(`,"offset":0`), Valid: true},
		{Name: "offset -1", Args: comp(`,"offset":-1`), Valid: false},
		{Name: "offset 1001", Args: comp(`,"offset":1001`), Valid: false},
		{Name: "unknown key", Args: comp(`,"extra":1`), Valid: false},
		{Name: "snake_case key", Args: comp(`,"exclude_domains":["example.com"]`), Valid: false},
		{Name: "case-variant key", Args: comp(`,"SortBy":"visibility"`), Valid: false},
		{Name: "missing projectId", Args: `{"keywords":["b2b crm"]}`, Valid: false},
	})
}

func TestDomainSerpTools_ExecutionAndErrorMapping(t *testing.T) {
	t.Run("get_domain_overview url alias, includeSubdomains fallback, domainWide notice, and Iceland 0-call reject", func(t *testing.T) {
		f := newDomainSerpToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))

		pid := f.project.ID.String()
		out := f.invokeOK(t, mcpCallerCtx(), "get_domain_overview",
			fmt.Sprintf(`{"projectId":%q,"domain":"https://www.Example.com/blog/post","scope":"url"}`, pid))

		sc := wireMap(t, out.StructuredContent)
		assertNoSnakeCaseKeys(t, "get_domain_overview output", sc)

		def := findDef(t, f.reg.List(ListOptions{}), "get_domain_overview")
		if err := resolveDraft202012(t, "get_domain_overview output", def.OutputSchema).Validate(sc); err != nil {
			t.Fatalf("structuredContent failed OutputSchema validation: %v", err)
		}

		if sc["domain"] != "example.com" || sc["displayTarget"] != "example.com/blog/post" ||
			sc["scope"] != "exact_url" || sc["domainWide"] != true ||
			sc["organicTraffic"] != float64(28501) || sc["organicKeywords"] != float64(1420) ||
			sc["hasData"] != true || sc["cacheHit"] != false {
			t.Fatalf("get_domain_overview structuredContent mismatch: %v", sc)
		}
		if !strings.Contains(strings.ToLower(out.Text), "domain-wide") && !strings.Contains(out.Text, "domainWide") {
			t.Fatalf("get_domain_overview Text missing domainWide notice: %q", out.Text)
		}
		wantURL := projectToolsBaseURL + "/projects/" + pid + "/domain"
		if out.Meta["projectId"] != pid || out.Meta["url"] != wantURL {
			t.Fatalf("Meta = %v, want projectId=%s url=%s", out.Meta, pid, wantURL)
		}

		// Repeat with deprecated includeSubdomains: false -> hits 12h shared cache at 0 additional upstream calls.
		cachedOut := f.invokeOK(t, mcpCallerCtx(), "get_domain_overview",
			fmt.Sprintf(`{"projectId":%q,"domain":"example.com","includeSubdomains":false}`, pid))
		cachedSC := wireMap(t, cachedOut.StructuredContent)
		if cachedSC["scope"] != "domain" || cachedSC["domainWide"] != true || cachedSC["cacheHit"] != true {
			t.Fatalf("includeSubdomains=false cached overview mismatch: %v", cachedSC)
		}
		if len(f.srv.Calls()) != 1 {
			t.Fatalf("cached cross-scope overview triggered %d upstream calls, want 1", len(f.srv.Calls()))
		}

		// Iceland locationCode 2352 (Google-Ads-only) fails with validation_error at 0 additional upstream calls.
		isOut := f.invoke(t, mcpCallerCtx(), "get_domain_overview",
			fmt.Sprintf(`{"projectId":%q,"domain":"example.com","locationCode":2352}`, pid))
		if code := errorCode(t, isOut); code != "validation_error" {
			t.Fatalf("Iceland locationCode code = %q, want validation_error (text=%q)", code, isOut.Text)
		}
		if len(f.srv.Calls()) != 1 {
			t.Fatalf("Iceland rejection triggered upstream call: total calls = %d, want 1", len(f.srv.Calls()))
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("get_domain_keyword_suggestions camelCase rows and 12h cache hit", func(t *testing.T) {
		f := newDomainSerpToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))

		pid := f.project.ID.String()
		out := f.invokeOK(t, mcpCallerCtx(), "get_domain_keyword_suggestions",
			fmt.Sprintf(`{"projectId":%q,"domain":"example.com","scope":"subdomains"}`, pid))

		sc := wireMap(t, out.StructuredContent)
		assertNoSnakeCaseKeys(t, "get_domain_keyword_suggestions output", sc)

		def := findDef(t, f.reg.List(ListOptions{}), "get_domain_keyword_suggestions")
		if err := resolveDraft202012(t, "get_domain_keyword_suggestions output", def.OutputSchema).Validate(sc); err != nil {
			t.Fatalf("structuredContent failed OutputSchema validation: %v", err)
		}

		if sc["domain"] != "example.com" || sc["scope"] != "subdomains" || sc["cacheHit"] != false {
			t.Fatalf("suggestions envelope mismatch: %v", sc)
		}
		kws, ok := sc["keywords"].([]any)
		if !ok || len(kws) != 2 {
			t.Fatalf("keywords = %T (%v), want 2 items", sc["keywords"], sc["keywords"])
		}
		row0, _ := kws[0].(map[string]any)
		if row0["keyword"] != "b2b saas analytics platform" ||
			row0["searchVolume"] != float64(4400) ||
			row0["keywordDifficulty"] != float64(58) ||
			row0["relativeUrl"] != "/pricing" ||
			row0["rank"] != float64(2) {
			t.Fatalf("row0 camelCase DTO mismatch: %v", row0)
		}
		if !strings.Contains(out.Text, "b2b saas analytics platform") || !strings.Contains(out.Text, " | ") {
			t.Fatalf("Text missing formatted table: %q", out.Text)
		}

		// Repeat within 12h hits filecache cleanly at 0 additional upstream calls.
		hitOut := f.invokeOK(t, mcpCallerCtx(), "get_domain_keyword_suggestions",
			fmt.Sprintf(`{"projectId":%q,"domain":"example.com","scope":"subdomains"}`, pid))
		hitSC := wireMap(t, hitOut.StructuredContent)
		if hitSC["cacheHit"] != true {
			t.Fatalf("expected cacheHit=true on repeat, got %v", hitSC["cacheHit"])
		}
		if len(f.srv.Calls()) != 1 {
			t.Fatalf("cache hit triggered upstream call: total calls = %d, want 1", len(f.srv.Calls()))
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("search_serp_locations US and uk->2826 at zero paid cost and invalid ZZ validation_error", func(t *testing.T) {
		f := newDomainSerpToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))
		f.srv.Enqueue(domainSerpInlineCassette(t, "serp-locations-gb-200", http.MethodGet, "/v3/serp/google/locations/gb", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{
				{
					"id":             "01010101-0000-0000-0000-000000000031",
					"status_code":    20000,
					"status_message": "Ok.",
					"cost":           0,
					"path":           []string{"v3", "serp", "google", "locations", "gb"},
					"result_count":   2,
					"result": []map[string]any{
						{
							"location_code":        2826,
							"location_name":        "United Kingdom",
							"location_code_parent": nil,
							"country_iso_code":     "GB",
							"location_type":        "Country",
						},
						{
							"location_code":        1006886,
							"location_name":        "London,England,United Kingdom",
							"location_code_parent": 20339,
							"country_iso_code":     "GB",
							"location_type":        "City",
						},
					},
				},
			},
		}))

		// US lookup from golden serp-locations-us-200.
		usOut := f.invokeOK(t, mcpCallerCtx(), "search_serp_locations", `{"query":"San Francisco, CA","countryCode":"US"}`)
		usSC := wireMap(t, usOut.StructuredContent)
		assertNoSnakeCaseKeys(t, "search_serp_locations US output", usSC)

		def := findDef(t, f.reg.List(ListOptions{}), "search_serp_locations")
		if err := resolveDraft202012(t, "search_serp_locations output", def.OutputSchema).Validate(usSC); err != nil {
			t.Fatalf("US structuredContent failed OutputSchema validation: %v", err)
		}
		if usSC["countryCode"] != "US" || usSC["locationCode"] != float64(2840) {
			t.Fatalf("US country/locationCode mismatch: %v", usSC)
		}
		usLocs, ok := usSC["locations"].([]any)
		if !ok || len(usLocs) != 1 {
			t.Fatalf("US locations = %v, want 1 city match", usSC["locations"])
		}
		sf, _ := usLocs[0].(map[string]any)
		if sf["locationCode"] != float64(1014221) ||
			sf["locationName"] != "San Francisco,California,United States" ||
			sf["locationType"] != "City" ||
			sf["displayLabel"] != "San Francisco, California, United States" {
			t.Fatalf("San Francisco DTO mismatch: %v", sf)
		}

		// Lowercase "uk" resolves via projects.ResolveMarket -> GB (2826).
		ukOut := f.invokeOK(t, mcpCallerCtx(), "search_serp_locations", `{"query":"London","countryCode":"uk"}`)
		ukSC := wireMap(t, ukOut.StructuredContent)
		assertNoSnakeCaseKeys(t, "search_serp_locations UK output", ukSC)
		if ukSC["countryCode"] != "GB" || ukSC["locationCode"] != float64(2826) {
			t.Fatalf("uk resolution mismatch: %v", ukSC)
		}
		ukLocs, ok := ukSC["locations"].([]any)
		if !ok || len(ukLocs) != 1 {
			t.Fatalf("UK locations = %v, want 1 city match", ukSC["locations"])
		}
		london, _ := ukLocs[0].(map[string]any)
		if london["locationCode"] != float64(1006886) || london["locationName"] != "London,England,United Kingdom" {
			t.Fatalf("London DTO mismatch: %v", london)
		}

		// Free channel: spend_ledger paid count and effective micro-USD MUST remain 0.
		if paidCount, effectiveMicro := f.paidLedgerCount(t); paidCount != 0 || effectiveMicro != 0 {
			t.Fatalf("search_serp_locations recorded paidCount=%d effectiveMicroUSD=%d, want 0/0", paidCount, effectiveMicro)
		}

		// Invalid ISO code "ZZ" returns validation_error at 0 additional calls.
		callsBeforeZZ := len(f.srv.Calls())
		zzOut := f.invoke(t, mcpCallerCtx(), "search_serp_locations", `{"query":"Atlantis","countryCode":"ZZ"}`)
		if code := errorCode(t, zzOut); code != "validation_error" {
			t.Fatalf("ZZ countryCode code = %q, want validation_error (text=%q)", code, zzOut.Text)
		}
		if len(f.srv.Calls()) != callsBeforeZZ {
			t.Fatalf("invalid ZZ triggered unexpected upstream call")
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("find_serp_competitors market resolution, camelCase output, and conflict/Labs rejection", func(t *testing.T) {
		f := newDomainSerpToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-serp-competitors-200"))

		pid := f.project.ID.String()
		out := f.invokeOK(t, mcpCallerCtx(), "find_serp_competitors", fmt.Sprintf(`{
			"projectId": %q,
			"keywords": ["b2b saas analytics platform", "b2b seo strategy guide"],
			"market": "US",
			"resultTypes": ["organic", "local_pack"],
			"excludeDomains": ["example.com"],
			"includeSubdomains": true,
			"sortBy": "avg_position",
			"limit": 20,
			"offset": 0
		}`, pid))

		sc := wireMap(t, out.StructuredContent)
		assertNoSnakeCaseKeys(t, "find_serp_competitors output", sc)

		def := findDef(t, f.reg.List(ListOptions{}), "find_serp_competitors")
		if err := resolveDraft202012(t, "find_serp_competitors output", def.OutputSchema).Validate(sc); err != nil {
			t.Fatalf("structuredContent failed OutputSchema validation: %v", err)
		}

		comps, ok := sc["competitors"].([]any)
		if !ok || len(comps) != 2 {
			t.Fatalf("competitors = %v, want 2 (docs.example.com excluded)", sc["competitors"])
		}
		first, _ := comps[0].(map[string]any)
		second, _ := comps[1].(map[string]any)
		if first["domain"] != "alpha.example.org" ||
			first["keywordsCount"] != float64(2) ||
			first["avgPosition"] != float64(2.4) ||
			first["medianPosition"] != float64(2.0) ||
			first["visibility"] != float64(0.64) ||
			first["etv"] != float64(19450.5) ||
			first["relevantSerpItems"] != float64(4) ||
			second["domain"] != "beta.example.net" {
			t.Fatalf("competitor camelCase DTOs mismatch: first=%v second=%v", first, second)
		}

		// Conflicting market ("US") + locationCode (2826 = GB) -> validation_error at 0 additional calls.
		conflictOut := f.invoke(t, mcpCallerCtx(), "find_serp_competitors", fmt.Sprintf(
			`{"projectId":%q,"keywords":["b2b crm"],"market":"US","locationCode":2826}`, pid))
		if code := errorCode(t, conflictOut); code != "validation_error" {
			t.Fatalf("conflicting market+locationCode code = %q, want validation_error (text=%q)", code, conflictOut.Text)
		}

		// Google-Ads-only market "IS" (Iceland) -> validation_error at 0 additional calls.
		isOut := f.invoke(t, mcpCallerCtx(), "find_serp_competitors", fmt.Sprintf(
			`{"projectId":%q,"keywords":["b2b crm"],"market":"IS"}`, pid))
		if code := errorCode(t, isOut); code != "validation_error" {
			t.Fatalf("Iceland market code = %q, want validation_error (text=%q)", code, isOut.Text)
		}

		if len(f.srv.Calls()) != 1 {
			t.Fatalf("validation rejections triggered unexpected calls: total = %d, want 1", len(f.srv.Calls()))
		}
		f.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("unknown projectId returns not_found and nil services return external_not_configured", func(t *testing.T) {
		f := newDomainSerpToolsFixture(t, nil)
		badIDs := []string{uuid.NewString(), uuid.Nil.String()}
		projectScopedCases := []struct {
			tool string
			args func(string) string
		}{
			{"get_domain_overview", func(id string) string { return fmt.Sprintf(`{"projectId":%q,"domain":"example.com"}`, id) }},
			{"get_domain_keyword_suggestions", func(id string) string { return fmt.Sprintf(`{"projectId":%q,"domain":"example.com"}`, id) }},
			{"get_serp_results", func(id string) string { return fmt.Sprintf(`{"projectId":%q,"queries":[{"keyword":"b2b crm"}]}`, id) }},
			{"find_serp_competitors", func(id string) string { return fmt.Sprintf(`{"projectId":%q,"keywords":["b2b crm"]}`, id) }},
		}
		for _, tc := range projectScopedCases {
			for _, badID := range badIDs {
				out := f.invoke(t, mcpCallerCtx(), tc.tool, tc.args(badID))
				if code := errorCode(t, out); code != "not_found" {
					t.Errorf("%s(%s): code = %q, want not_found (text=%q)", tc.tool, badID, code, out.Text)
				}
			}
		}
		if len(f.srv.Calls()) != 0 {
			t.Fatalf("unknown projectId triggered %d upstream calls, want 0", len(f.srv.Calls()))
		}

		// Nil services return external_not_configured without panicking.
		nilReg, err := NewDefaultRegistry(ToolDeps{
			ProjectToolDeps: ProjectToolDeps{Projects: f.projects},
			Logger:          slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatalf("NewDefaultRegistry(nil domain_serp services): %v", err)
		}
		pid := f.project.ID.String()
		for _, tc := range projectScopedCases {
			out, invokeErr := nilReg.Invoke(mcpCallerCtx(), tc.tool, json.RawMessage(tc.args(pid)))
			if invokeErr != nil {
				t.Fatalf("%s protocol error: %v", tc.tool, invokeErr)
			}
			if code := errorCode(t, out); code != "external_not_configured" {
				t.Errorf("%s nil-service code = %q, want external_not_configured (text=%q)", tc.tool, code, out.Text)
			}
		}
		locOut, invokeErr := nilReg.Invoke(mcpCallerCtx(), "search_serp_locations", json.RawMessage(`{"query":"Austin","countryCode":"US"}`))
		if invokeErr != nil {
			t.Fatalf("search_serp_locations protocol error: %v", invokeErr)
		}
		if code := errorCode(t, locOut); code != "external_not_configured" {
			t.Errorf("search_serp_locations nil-service code = %q, want external_not_configured (text=%q)", code, locOut.Text)
		}
	})

	t.Run("injected projectId isolation, budget_exceeded, and DoS guard", func(t *testing.T) {
		f := newDomainSerpToolsFixture(t, nil)
		f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))

		validPID := f.project.ID.String()
		forgedPID := uuid.NewString()
		ctx := WithInjectedProjectID(mcpCallerCtx(), validPID)
		out := f.invokeOK(t, ctx, "get_domain_overview", fmt.Sprintf(`{"projectId":%q,"domain":"example.com"}`, forgedPID))
		wantURL := projectToolsBaseURL + "/projects/" + validPID + "/domain"
		if out.Meta["projectId"] != validPID || out.Meta["url"] != wantURL {
			t.Fatalf("Meta = %v, want injected projectId=%s url=%s", out.Meta, validPID, wantURL)
		}

		// DoS guard rejects oversized JSON before handler or upstream.
		tooBig := `{"x":[` + strings.TrimSuffix(strings.Repeat("1,", MaxToolInputElements), ",") + `]}`
		dosOut := f.invoke(t, mcpCallerCtx(), "get_domain_overview", tooBig)
		if code := errorCode(t, dosOut); code != "input_too_large" {
			t.Fatalf("DoS guard code = %q, want input_too_large (text=%q)", code, dosOut.Text)
		}
		f.srv.AssertPositiveCallBudget(t, 1)

		// Budget exceeded maps cleanly to budget_exceeded at 0 upstream calls.
		tight := newDomainSerpToolsFixture(t, func(s *external.RuntimeSettings) {
			s.SingleCallUSDLimit = 0.001
			s.DailyUSDLimit = 0.001
		})
		budgetOut := tight.invoke(t, mcpCallerCtx(), "get_domain_overview",
			fmt.Sprintf(`{"projectId":%q,"domain":"example.com"}`, tight.project.ID))
		if code := errorCode(t, budgetOut); code != "budget_exceeded" {
			t.Fatalf("budget error code = %q, want budget_exceeded (text=%q)", code, budgetOut.Text)
		}
		if len(tight.srv.Calls()) != 0 {
			t.Fatalf("budget_exceeded triggered %d upstream calls, want 0", len(tight.srv.Calls()))
		}
		tight.srv.AssertPositiveCallBudget(t, 0)
	})
}

func TestDomainSerpTools_GetSerpResults_NoResultIDAndFaultIsolation(t *testing.T) {
	f := newDomainSerpToolsFixture(t, nil)

	// Enqueue golden 3-read task_post + 3 task_get for Query 1 ("b2b crm software", desktop).
	f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-post-200"))
	for _, id := range []string{
		"01010101-0000-0000-0000-000000000201",
		"01010101-0000-0000-0000-000000000202",
		"01010101-0000-0000-0000-000000000203",
	} {
		f.srv.Enqueue(cloneSerpTaskGetCassette(t, id))
	}

	// Caller advertises MCP Apps UI capability AND Registry has a non-nil WidgetStore.
	appsCtx := WithCaller(context.Background(), CallerInfo{
		Source:       SourceHTTP,
		BaseURL:      projectToolsBaseURL,
		SupportsApps: true,
	})
	pid := f.project.ID.String()

	// Step 1: Cold single-query call warms Query 1 in serp-reads and proves no resultId is emitted.
	warmOut := f.invokeOK(t, appsCtx, "get_serp_results", fmt.Sprintf(
		`{"projectId":%q,"queries":[{"keyword":"b2b crm software","device":"desktop"}],"depth":10}`, pid))
	warmSC := wireMap(t, warmOut.StructuredContent)
	assertNoSnakeCaseKeys(t, "get_serp_results single output", warmSC)
	if _, hasResultID := warmSC["resultId"]; hasResultID {
		t.Fatalf("get_serp_results StructuredContent must NOT contain resultId: %v", warmSC)
	}
	if strings.Contains(warmOut.Text, "resultId") {
		t.Fatalf("get_serp_results Text must NOT mention resultId: %q", warmOut.Text)
	}

	// Step 2: 2-query heterogeneous batch — Query 1 (warm desktop) completes, Query 2 (cold mobile) fails with 502.
	f.srv.Enqueue(domainSerpInlineCassette(t, "serp-post-fail-502", http.MethodPost, "/v3/serp/google/organic/task_post", http.StatusBadGateway, map[string]any{
		"status_code":    50000,
		"status_message": "Upstream bad gateway",
	}))
	out := f.invokeOK(t, appsCtx, "get_serp_results", fmt.Sprintf(`{
		"projectId": %q,
		"queries": [
			{"keyword": "b2b crm software", "device": "desktop"},
			{"keyword": "failing b2b query", "device": "mobile"}
		],
		"depth": 10
	}`, pid))

	sc := wireMap(t, out.StructuredContent)
	assertNoSnakeCaseKeys(t, "get_serp_results batch output", sc)

	def := findDef(t, f.reg.List(ListOptions{IncludeWidgets: true}), "get_serp_results")
	if err := resolveDraft202012(t, "get_serp_results output", def.OutputSchema).Validate(sc); err != nil {
		t.Fatalf("structuredContent failed OutputSchema validation: %v", err)
	}

	// WidgetSource == false: never emit resultId in StructuredContent (at any depth) or Text.
	allKeys := map[string]bool{}
	wireKeys(sc, allKeys)
	if allKeys["resultId"] {
		t.Fatalf("get_serp_results StructuredContent unexpectedly contained resultId: %v", sc)
	}
	if strings.Contains(out.Text, "resultId") {
		t.Fatalf("get_serp_results Text unexpectedly mentioned resultId: %q", out.Text)
	}

	results, ok := sc["results"].([]any)
	if !ok || len(results) != 2 {
		t.Fatalf("results = %v, want 2 items", sc["results"])
	}

	// Result 0: completed with both organic and SERP feature rows.
	q0, _ := results[0].(map[string]any)
	if q0["status"] != "completed" || q0["ok"] != true || q0["keyword"] != "b2b crm software" ||
		q0["device"] != "desktop" || q0["depth"] != float64(10) {
		t.Fatalf("results[0] mismatch: %v", q0)
	}
	items0, ok := q0["items"].([]any)
	if !ok || len(items0) != 5 {
		t.Fatalf("results[0].items = %v, want 5 items (3 organic + 2 SERP features)", q0["items"])
	}
	var organicCount, featureCount int
	for _, rawItem := range items0 {
		it, _ := rawItem.(map[string]any)
		for _, reqKey := range []string{"type", "rank", "bestPosition", "seenIn", "title", "url", "domain", "description"} {
			if _, present := it[reqKey]; !present {
				t.Fatalf("SERP item missing key %q: %v", reqKey, it)
			}
		}
		if it["type"] == "organic" {
			organicCount++
			if it["rank"] != float64(organicCount) {
				t.Fatalf("organic item %d rank = %v, want %d", organicCount, it["rank"], organicCount)
			}
		} else {
			featureCount++
			if it["rank"] != nil {
				t.Fatalf("feature item %q rank = %v, want nil", it["type"], it["rank"])
			}
		}
	}
	if organicCount != 3 || featureCount != 2 {
		t.Fatalf("results[0] mix = (%d organic, %d features), want (3, 2)", organicCount, featureCount)
	}

	// Result 1: fault-isolated failure with non-nil empty items slice.
	q1, _ := results[1].(map[string]any)
	if q1["status"] != "failed" || q1["ok"] != false || q1["keyword"] != "failing b2b query" || q1["device"] != "mobile" {
		t.Fatalf("results[1] mismatch: %v", q1)
	}
	if errMsg, _ := q1["error"].(string); strings.TrimSpace(errMsg) == "" {
		t.Fatalf("results[1].error must be non-empty: %v", q1)
	}
	if items1, ok := q1["items"].([]any); !ok || len(items1) != 0 {
		t.Fatalf("results[1].items = %T (%v), want non-nil empty []", q1["items"], q1["items"])
	}

	f.srv.AssertPositiveCallBudget(t, 1)
}

func TestDomainSerpTools_StdioAndHTTPTransportParity(t *testing.T) {
	srv := dummyvendor.New(t)
	// Enqueue 3 identical cassette sets (one per transport: in-memory, stdio, streamable HTTP).
	for range 3 {
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))
	}

	type transportSnapshot struct {
		tools     map[string]any
		overview  any
		locations any
	}

	runSession := func(t *testing.T, label string, cs *mcp.ClientSession, pid string) transportSnapshot {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		listed, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("%s: ListTools: %v", label, err)
		}
		toolMeta := map[string]any{}
		wantNames := []string{
			"find_serp_competitors",
			"get_domain_keyword_suggestions",
			"get_domain_overview",
			"get_serp_results",
			"search_serp_locations",
		}
		for _, tool := range listed.Tools {
			if slices.Contains(wantNames, tool.Name) {
				raw, err := json.Marshal(tool)
				if err != nil {
					t.Fatalf("%s: marshal tool %s: %v", label, tool.Name, err)
				}
				var decoded any
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("%s: unmarshal tool %s: %v", label, tool.Name, err)
				}
				toolMeta[tool.Name] = decoded
			}
		}
		if len(toolMeta) != len(wantNames) {
			t.Fatalf("%s: listed %d of 5 new domain_serp tools: %v", label, len(toolMeta), toolMeta)
		}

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

		ov := callStructured("get_domain_overview", map[string]any{
			"projectId": pid,
			"domain":    "https://example.com/blog",
			"scope":     "subfolder",
		})
		locs := callStructured("search_serp_locations", map[string]any{
			"query":       "San Francisco",
			"countryCode": "US",
		})
		return transportSnapshot{tools: toolMeta, overview: ov, locations: locs}
	}

	clientInfo := &mcp.Implementation{Name: "domain-serp-parity-client", Version: "1"}
	results := map[string]transportSnapshot{}

	// 1. In-memory transport.
	{
		f := newDomainSerpToolsFixtureWithVendor(t, srv, nil)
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
	func() {
		f := newDomainSerpToolsFixtureWithVendor(t, srv, nil)
		mcpSrv := NewServer(f.reg, ServerOptions{
			Version: "0.7.0-parity",
			Source:  SourceStdio,
			BaseURL: projectToolsBaseURL,
			Logger:  discardLogger(),
		})
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return mcpSrv.Run(context.Background(), &mcp.IOTransport{
				Reader: io.NopCloser(stdin),
				Writer: domainSerpNopWriteCloser{stdout},
			})
		})
		waited := false
		defer func() {
			stdio.CloseStdin()
			if !waited {
				_ = stdio.Wait(5 * time.Second)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			t.Fatalf("stdio connect: %v", err)
		}
		closed := false
		defer func() {
			if !closed {
				closed = true
				_ = cs.Close()
			}
		}()

		results["stdio"] = runSession(t, "stdio", cs, f.project.ID.String())
		stdio.CloseStdin()
		waited = true
		if err := stdio.Wait(10 * time.Second); err != nil {
			t.Fatalf("stdio wait: %v", err)
		}
		closed = true
		_ = cs.Close()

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
	}()

	// 3. Streamable HTTP transport (/mcp).
	func() {
		f := newDomainSerpToolsFixtureWithVendor(t, srv, nil)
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
		defer cancel()

		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:   ts.URL + "/mcp",
			HTTPClient: ts.Client(),
		}, nil)
		if err != nil {
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		closed := false
		defer func() {
			if !closed {
				closed = true
				_ = cs.Close()
			}
		}()

		results["http"] = runSession(t, "http", cs, f.project.ID.String())
		closed = true
		if err := cs.Close(); err != nil {
			t.Fatalf("streamable HTTP close: %v", err)
		}
	}()

	want := results["inmem"]
	for _, label := range []string{"stdio", "http"} {
		got := results[label]
		if !reflect.DeepEqual(want.tools, got.tools) {
			w, _ := json.MarshalIndent(want.tools, "", "  ")
			g, _ := json.MarshalIndent(got.tools, "", "  ")
			t.Fatalf("tools/list metadata differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
		if !reflect.DeepEqual(want.overview, got.overview) {
			w, _ := json.MarshalIndent(want.overview, "", "  ")
			g, _ := json.MarshalIndent(got.overview, "", "  ")
			t.Fatalf("get_domain_overview structuredContent differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
		if !reflect.DeepEqual(want.locations, got.locations) {
			w, _ := json.MarshalIndent(want.locations, "", "  ")
			g, _ := json.MarshalIndent(got.locations, "", "  ")
			t.Fatalf("search_serp_locations structuredContent differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
	}

	srv.AssertPositiveCallBudget(t, 3)
}

func TestStagedLoop2SEOSkills_CompleteAndClean(t *testing.T) {
	root := pluginsRoot(t)
	reg, err := NewDefaultRegistry(ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	registered := make(map[string]bool)
	for _, def := range reg.List(ListOptions{IncludeWidgets: true}) {
		registered[def.Name] = true
	}

	allLoop2Skills := []string{
		"seo-audit",
		"seo-project-setup",
		"seo-coach",
		"keyword-research",
		"keyword-clustering",
		"competitive-landscape",
		"competitor-analysis",
		"link-prospecting",
	}

	for _, slug := range allLoop2Skills {
		path := filepath.Join(root, "skills", slug, "SKILL.md")
		info, err := os.Lstat(path)
		if err != nil {
			t.Errorf("skills/%s/SKILL.md missing: %v", slug, err)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Errorf("skills/%s/SKILL.md must be a regular non-symlink file, got mode %v", slug, info.Mode())
		}
	}

	readSkill := func(t *testing.T, slug string) (string, bool) {
		t.Helper()
		path := filepath.Join(root, "skills", slug, "SKILL.md")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read skills/%s/SKILL.md: %v", slug, err)
			return "", false
		}
		return string(data), true
	}

	forbiddenLoop3 := []string{
		"seo-report",
		"save_report",
		"get_search_console_performance",
		"get_ranked_keywords",
	}
	forbiddenURLs := []string{
		"http" + "://",
		"https" + "://",
		"quasarank" + ".com",
		"quasarank" + ".cn",
	}
	forbiddenRoot := "/opt/" + "01-prod/"
	aeoWordPattern := regexp.MustCompile(`(?i)\baeo\b`)

	// Verify seo-project-setup references find_serp_competitors and stays clean.
	t.Run("seo-project-setup", func(t *testing.T) {
		text, ok := readSkill(t, "seo-project-setup")
		if !ok {
			return
		}
		fm, err := parseSkillFrontmatter(text)
		if err != nil {
			t.Errorf("seo-project-setup frontmatter: %v", err)
		} else {
			if fm.Name != "seo-project-setup" {
				t.Errorf("seo-project-setup frontmatter name = %q, want %q", fm.Name, "seo-project-setup")
			}
			if strings.TrimSpace(fm.Description) == "" {
				t.Error("seo-project-setup frontmatter description is empty")
			}
		}
		tools := extractToolIdentifiers(text)
		for _, tool := range tools {
			if !registered[tool] {
				t.Errorf("seo-project-setup references unregistered tool %q", tool)
			}
		}
		if !slices.Contains(tools, "find_serp_competitors") {
			t.Errorf("seo-project-setup/SKILL.md must reference `find_serp_competitors` (found tools: %v)", tools)
		}
		lower := strings.ToLower(text)
		for _, bad := range forbiddenLoop3 {
			if strings.Contains(lower, bad) {
				t.Errorf("seo-project-setup/SKILL.md must not reference Loop 3 token %q", bad)
			}
		}
		for _, badURL := range forbiddenURLs {
			if strings.Contains(lower, badURL) {
				t.Errorf("seo-project-setup/SKILL.md must not contain URL or cloud domain %q", badURL)
			}
		}
		for _, host := range hostedDomains {
			if strings.Contains(lower, host) {
				t.Errorf("seo-project-setup/SKILL.md must not reference hosted domain %q", host)
			}
		}
		for _, phrase := range bannedB2CPhrases {
			if strings.Contains(lower, phrase) {
				t.Errorf("seo-project-setup/SKILL.md must not contain banned B2C phrase %q", phrase)
			}
		}
		if aeoWordPattern.MatchString(text) {
			t.Error("seo-project-setup/SKILL.md must use GEO, never AEO")
		}
		if strings.ContainsFunc(text, isEmojiRune) {
			t.Error("seo-project-setup/SKILL.md must not contain emoji")
		}
		if strings.Contains(text, forbiddenRoot) {
			t.Error("seo-project-setup/SKILL.md must not contain internal host path")
		}
	})

	canonicalHeadings := []string{
		"**Verdict**",
		"**The moves**",
		"**Facts**",
		"**Do this**",
		"**Why**",
		"**How this report was made**",
	}

	requiredToolsBySkill := map[string][]string{
		"keyword-research": {
			"list_projects",
			"get_project_context",
			"update_project_context",
			"get_suggested_keywords",
			"list_saved_keywords",
			"research_keywords",
			"get_keyword_metrics",
			"get_serp_results",
			"search_serp_locations",
			"save_keywords",
		},
		"keyword-clustering": {
			"list_projects",
			"get_project_context",
			"update_project_context",
			"list_saved_keywords",
			"research_keywords",
			"get_serp_results",
			"save_keywords",
		},
		"competitive-landscape": {
			"list_projects",
			"get_project_context",
			"update_project_context",
			"find_serp_competitors",
			"get_domain_overview",
			"get_domain_keyword_suggestions",
			"get_backlinks_overview",
			"get_serp_results",
			"get_keyword_metrics",
			"research_keywords",
		},
		"competitor-analysis": {
			"list_projects",
			"get_project_context",
			"update_project_context",
			"get_domain_overview",
			"get_domain_keyword_suggestions",
			"get_backlinks_overview",
			"get_backlinks_profile",
			"find_serp_competitors",
			"get_serp_results",
			"research_keywords",
		},
		"link-prospecting": {
			"list_projects",
			"get_project_context",
			"update_project_context",
			"get_domain_overview",
			"get_backlinks_overview",
			"get_backlinks_profile",
			"find_serp_competitors",
			"get_serp_results",
			"research_keywords",
		},
	}

	stagedLoop2NewSkills := []string{
		"keyword-research",
		"keyword-clustering",
		"competitive-landscape",
		"competitor-analysis",
		"link-prospecting",
	}

	for _, slug := range stagedLoop2NewSkills {
		t.Run(slug, func(t *testing.T) {
			text, ok := readSkill(t, slug)
			if !ok {
				return
			}
			fm, err := parseSkillFrontmatter(text)
			if err != nil {
				t.Errorf("%s frontmatter: %v", slug, err)
			} else {
				if fm.Name != slug {
					t.Errorf("%s frontmatter name = %q, want %q", slug, fm.Name, slug)
				}
				if strings.TrimSpace(fm.Description) == "" {
					t.Errorf("%s frontmatter description is empty", slug)
				}
			}

			for _, heading := range canonicalHeadings {
				if !strings.Contains(text, heading) {
					t.Errorf("skills/%s/SKILL.md missing canonical report label %q", slug, heading)
				}
			}
			if !strings.Contains(text, "`pick`") {
				t.Errorf("skills/%s/SKILL.md must document marking `pick` rows first in supporting data tables", slug)
			}

			lower := strings.ToLower(text)
			for _, bad := range forbiddenLoop3 {
				if strings.Contains(lower, bad) {
					t.Errorf("skills/%s/SKILL.md must not reference Loop 3 token %q", slug, bad)
				}
			}
			for _, badURL := range forbiddenURLs {
				if strings.Contains(lower, badURL) {
					t.Errorf("skills/%s/SKILL.md must not contain URL or cloud domain %q", slug, badURL)
				}
			}
			for _, host := range hostedDomains {
				if strings.Contains(lower, host) {
					t.Errorf("skills/%s/SKILL.md must not reference hosted domain %q", slug, host)
				}
			}
			for _, phrase := range bannedB2CPhrases {
				if strings.Contains(lower, phrase) {
					t.Errorf("skills/%s/SKILL.md must not contain banned B2C phrase %q", slug, phrase)
				}
			}
			if aeoWordPattern.MatchString(text) {
				t.Errorf("skills/%s/SKILL.md must use GEO, never AEO", slug)
			}
			if strings.ContainsFunc(text, isEmojiRune) {
				t.Errorf("skills/%s/SKILL.md must not contain emoji", slug)
			}
			if strings.Contains(text, forbiddenRoot) {
				t.Errorf("skills/%s/SKILL.md must not contain internal host path", slug)
			}

			extracted := extractToolIdentifiers(text)
			for _, name := range extracted {
				if !registered[name] {
					t.Errorf("skills/%s/SKILL.md references unregistered tool %q", slug, name)
				}
			}
			for _, reqTool := range requiredToolsBySkill[slug] {
				if !slices.Contains(extracted, reqTool) {
					t.Errorf("skills/%s/SKILL.md missing required tool `%s` (found: %v)", slug, reqTool, extracted)
				}
			}
		})
	}
}
