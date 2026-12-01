package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const projectToolsBaseURL = "http://127.0.0.1:7810"

// projectToolsFixture wires the projects group over the real test database.
type projectToolsFixture struct {
	pool     *pgxpool.Pool
	projects *projects.Service
	context  *projctx.Service
	reg      *Registry
	logs     *bytes.Buffer
}

func newProjectToolsFixture(t *testing.T) *projectToolsFixture {
	t.Helper()
	return newProjectToolsFixtureWithBackend(t, config.DBProviderPostgres)
}

func newProjectToolsFixtureWithBackend(t *testing.T, backend string) *projectToolsFixture {
	t.Helper()
	var (
		pool    *pgxpool.Pool
		projSvc *projects.Service
		ctxSvc  *projctx.Service
	)
	if backend == config.DBProviderSQLite {
		bundle, _ := openMCPSQLiteBundle(t)
		projSvc = projects.NewService(bundle.Projects)
		ctxSvc = projctx.NewService(bundle.Context, projSvc)
	} else {
		pool = openMCPTestPool(t)
		projSvc = projects.NewService(postgres.NewProjectRepository(pool))
		ctxSvc = projctx.NewService(postgres.NewContextStore(pool), projSvc)
	}
	logs := &bytes.Buffer{}
	reg, err := NewRegistry(RegistryOptions{Logger: newCapturingLogger(logs)},
		ProjectTools(ProjectToolDeps{Projects: projSvc, Context: ctxSvc})...)
	if err != nil {
		t.Fatalf("NewRegistry(ProjectTools): %v", err)
	}
	return &projectToolsFixture{pool: pool, projects: projSvc, context: ctxSvc, reg: reg, logs: logs}
}

// cleanupProject deletes a project row (and its cascaded context) at test end on PostgreSQL.
func (f *projectToolsFixture) cleanupProject(t *testing.T, id string) {
	t.Helper()
	if f.pool == nil {
		return
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = f.pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, id)
	})
}

func mcpCallerCtx() context.Context {
	return WithCaller(context.Background(), CallerInfo{Source: SourceStdio, BaseURL: projectToolsBaseURL})
}

func (f *projectToolsFixture) invoke(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out, err := f.reg.Invoke(ctx, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("Invoke(%s): protocol error %v", tool, err)
	}
	return out
}

func (f *projectToolsFixture) invokeOK(t *testing.T, ctx context.Context, tool, args string) ToolOutput {
	t.Helper()
	out := f.invoke(t, ctx, tool, args)
	if out.IsError {
		t.Fatalf("Invoke(%s) IsError: %s", tool, out.Text)
	}
	return out
}

// wireMap returns the JSON wire form of a structured payload.
func wireMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("structured content is not a JSON object: %s", b)
	}
	return m
}

// wireKeys collects every object key at any depth of a decoded JSON value.
func wireKeys(v any, into map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			into[k] = true
			wireKeys(child, into)
		}
	case []any:
		for _, child := range x {
			wireKeys(child, into)
		}
	}
}

// assertNoSnakeCaseKeys fails if any wire key at any depth is snake_case.
func assertNoSnakeCaseKeys(t *testing.T, label string, v any) {
	t.Helper()
	keys := map[string]bool{}
	wireKeys(v, keys)
	for k := range keys {
		if strings.Contains(k, "_") {
			t.Errorf("%s: snake_case key %q leaked onto the wire", label, k)
		}
	}
	for _, banned := range []string{"brand_name", "default_language", "location_code", "default_country",
		"updated_at", "updated_by", "missing_sections", "custom_sections", "key_pages", "research_log",
		"entry_date", "created_by", "created_at"} {
		if keys[banned] {
			t.Errorf("%s: banned key %q present", label, banned)
		}
	}
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func inputFields(t *testing.T, out ToolOutput) []string {
	t.Helper()
	if code := errorCode(t, out); code != "input_validation" {
		t.Fatalf("code = %q, want input_validation (text %q)", code, out.Text)
	}
	fields, ok := structured(t, out)["fields"].([]string)
	if !ok {
		t.Fatalf("fields = %T, want []string", structured(t, out)["fields"])
	}
	return fields
}

func TestProjectTools_DefinitionsListWithNilServices(t *testing.T) {
	defs := ProjectTools(ProjectToolDeps{})
	if len(defs) != 6 {
		t.Fatalf("ProjectTools returned %d defs, want 6", len(defs))
	}
	reg := mustRegistry(t, nil, defs...)
	listed := reg.List(ListOptions{})
	wantNames := []string{
		"create_project",
		"get_project_context",
		"list_projects",
		"research_project_website",
		"save_project_website_setup",
		"update_project_context",
	}
	if got := defNames(listed); !slices.Equal(got, wantNames) {
		t.Fatalf("listed = %v, want %v", got, wantNames)
	}
	type expect struct {
		title           string
		proj, write     bool
		ro, destructive bool
		openWorld       bool
		free            bool
	}
	want := map[string]expect{
		"list_projects":              {title: "List projects", ro: true, free: true},
		"create_project":             {title: "Create project", write: true, free: true},
		"get_project_context":        {title: "Get project context", proj: true, ro: true, free: true},
		"update_project_context":     {title: "Update project context", proj: true, write: true, destructive: true, free: true},
		"research_project_website":   {title: "Research project website", proj: true, write: true, openWorld: true, free: false},
		"save_project_website_setup": {title: "Save project website setup", proj: true, write: true, destructive: true, free: true},
	}
	for _, def := range listed {
		w := want[def.Name]
		if def.Group != "projects" || def.Title != w.title || def.RequiresProjectID != w.proj || def.IsWrite != w.write ||
			def.IsWidget || def.WidgetSource {
			t.Errorf("%s: def = {group %q title %q proj %v write %v widget %v source %v}", def.Name, def.Group, def.Title,
				def.RequiresProjectID, def.IsWrite, def.IsWidget, def.WidgetSource)
		}
		wantAnn := ToolAnnotations{ReadOnlyHint: w.ro, DestructiveHint: w.destructive, OpenWorldHint: w.openWorld}
		if def.Annotations == nil || *def.Annotations != wantAnn {
			t.Errorf("%s: annotations = %+v, want %+v", def.Name, def.Annotations, wantAnn)
		}
		if w.free && !strings.Contains(def.Description, "Uses no credits.") {
			t.Errorf("%s: free tool description missing 'Uses no credits.': %q", def.Name, def.Description)
		}
		if !w.free && strings.Contains(def.Description, "Uses no credits.") {
			t.Errorf("%s: paid tool description must not claim 'Uses no credits.': %q", def.Name, def.Description)
		}
		if strings.Contains(def.Description, "Open"+"SEO") {
			t.Errorf("%s: description leaks legacy brand: %q", def.Name, def.Description)
		}
		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: %v", def.Name, err)
		}
		if schemaObject(t, def.InputSchema)["additionalProperties"] != false {
			t.Errorf("%s: input schema must be closed", def.Name)
		}
		assertNoSnakeCaseKeys(t, def.Name+" input schema properties", schemaObject(t, def.InputSchema)["properties"])
	}
	for _, def := range reg.List(ListOptions{StripProjectID: true}) {
		props := schemaObject(t, def.InputSchema)["properties"].(map[string]any)
		if _, has := props["projectId"]; has {
			t.Errorf("%s: SAM input schema still has projectId", def.Name)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: SAM output schema must not mention projectId", def.Name)
		}
	}
}

func TestProjectTools_ListAndCreate_WireShapeAndText(t *testing.T) {
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			runProjectToolsListAndCreateTest(t, backend)
		})
	}
}

func runProjectToolsListAndCreateTest(t *testing.T, backend string) {
	f := newProjectToolsFixtureWithBackend(t, backend)
	ctx := mcpCallerCtx()

	out := f.invokeOK(t, ctx, "create_project",
		`{"name":" Acme ","domain":"https://www.Acme.com/x","locationCode":2826,"languageCode":"en"}`)
	sc := wireMap(t, out.StructuredContent)
	if got := sortedKeys(sc); !slices.Equal(got, []string{"project"}) {
		t.Fatalf("create structured keys = %v, want [project]", got)
	}
	row := sc["project"].(map[string]any)
	id, _ := row["id"].(string)
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("project.id = %q is not a UUID", id)
	}
	f.cleanupProject(t, id)
	wantRowKeys := []string{"brandName", "defaultCountry", "domain", "id", "languageCode", "locationCode", "name", "url"}
	if got := sortedKeys(row); !slices.Equal(got, wantRowKeys) {
		t.Fatalf("project keys = %v, want %v", got, wantRowKeys)
	}
	wantURL := projectToolsBaseURL + "/projects/" + id + "/context"
	if row["name"] != "Acme" || row["domain"] != "acme.com" || row["locationCode"] != float64(2826) ||
		row["languageCode"] != "en" || row["defaultCountry"] != "GB" || row["brandName"] != nil || row["url"] != wantURL {
		t.Fatalf("project row = %v", row)
	}
	if want := "Created project " + id + "  Acme (acme.com)  market:2826/en"; out.Text != want {
		t.Fatalf("create text = %q, want %q", out.Text, want)
	}
	assertNoSnakeCaseKeys(t, "create_project", sc)

	plain := f.invokeOK(t, ctx, "create_project", `{"name":"Plain Market"}`)
	plainRow := wireMap(t, plain.StructuredContent)["project"].(map[string]any)
	plainID := plainRow["id"].(string)
	f.cleanupProject(t, plainID)
	if plainRow["locationCode"] != float64(2840) || plainRow["languageCode"] != "en" || plainRow["domain"] != nil {
		t.Fatalf("default market row = %v", plainRow)
	}
	if want := "Created project " + plainID + "  Plain Market  market:2840/en"; plain.Text != want {
		t.Fatalf("create text = %q, want %q", plain.Text, want)
	}

	list := f.invokeOK(t, ctx, "list_projects", `{}`)
	lsc := wireMap(t, list.StructuredContent)
	if got := sortedKeys(lsc); !slices.Equal(got, []string{"projects"}) {
		t.Fatalf("list structured keys = %v", got)
	}
	assertNoSnakeCaseKeys(t, "list_projects", lsc)
	rows := lsc["projects"].([]any)
	var found map[string]any
	for _, r := range rows {
		m := r.(map[string]any)
		if got := sortedKeys(m); !slices.Equal(got, wantRowKeys) {
			t.Fatalf("list row keys = %v, want %v", got, wantRowKeys)
		}
		if m["id"] == id {
			found = m
		}
	}
	if found == nil || found["url"] != wantURL || found["domain"] != "acme.com" || found["name"] != "Acme" {
		t.Fatalf("created project not listed correctly: %v", found)
	}
	lines := strings.Split(list.Text, "\n")
	if want := fmt.Sprintf("Projects (%d):", len(rows)); lines[0] != want {
		t.Fatalf("list header = %q, want %q", lines[0], want)
	}
	if len(lines) != len(rows)+1 {
		t.Fatalf("list text has %d lines for %d projects", len(lines), len(rows))
	}
	if !slices.Contains(lines, "- "+id+"  Acme (acme.com)  market:2826/en") ||
		!slices.Contains(lines, "- "+plainID+"  Plain Market  market:2840/en") {
		t.Fatalf("list text missing exact lines:\n%s", list.Text)
	}

	// The base URL trailing slash is trimmed.
	slashCtx := WithCaller(context.Background(), CallerInfo{Source: SourceHTTP, BaseURL: projectToolsBaseURL + "/"})
	slashList := wireMap(t, f.invokeOK(t, slashCtx, "list_projects", ``).StructuredContent)
	for _, r := range slashList["projects"].([]any) {
		m := r.(map[string]any)
		if m["id"] == id && m["url"] != wantURL {
			t.Fatalf("url with trailing-slash base = %v, want %s", m["url"], wantURL)
		}
	}
}

func TestProjectTools_ListText_NoProjects(t *testing.T) {
	want := "Projects (0):\nNo projects yet. Ask the user for their website, then call create_project with its domain. Creating a project uses no credits."
	if got := formatProjectListText(nil); got != want {
		t.Fatalf("empty list text = %q, want %q", got, want)
	}
}

func TestProjectTools_CreateValidation(t *testing.T) {
	f := newProjectToolsFixture(t)
	ctx := mcpCallerCtx()
	start := time.Now().Add(-time.Minute)
	long120 := strings.Repeat("n", 120)
	long121 := strings.Repeat("n", 121)
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = f.pool.Exec(cctx, `DELETE FROM public.projects WHERE name = ANY($1) AND created_at >= $2`,
			[]string{"a", long120}, start)
	})

	for _, tc := range []struct{ name, args, field string }{
		{"empty name", `{"name":""}`, "name"},
		{"blank name", `{"name":"   "}`, "name"},
		{"missing name", `{}`, "name"},
		{"121-rune name", `{"name":"` + long121 + `"}`, "name"},
		{"language without location", `{"name":"x","languageCode":"en"}`, "languageCode"},
		{"long domain", `{"name":"x","domain":"` + strings.Repeat("d", 256) + `"}`, "domain"},
		{"unknown key", `{"nam":"x"}`, "root"},
		{"case-variant key", `{"Name":"x"}`, "root"},
	} {
		out := f.invoke(t, ctx, "create_project", tc.args)
		if fields := inputFields(t, out); !slices.Contains(fields, tc.field) {
			t.Errorf("%s: fields = %v, want %q", tc.name, fields, tc.field)
		}
	}
	langOut := f.invoke(t, ctx, "create_project", `{"name":"x","languageCode":"en"}`)
	if !strings.Contains(langOut.Text, "languageCode: A language requires a location.") {
		t.Errorf("language text = %q", langOut.Text)
	}

	bad := f.invoke(t, ctx, "create_project", `{"name":"x","locationCode":99999}`)
	if code := errorCode(t, bad); code != "validation_error" {
		t.Fatalf("locationCode 99999 code = %q (text %q)", code, bad.Text)
	}

	assertSchemaAgreement(t, f.reg, "create_project", []schemaCase{
		{Name: "minimal", Args: `{"name":"a"}`, Valid: true},
		{Name: "empty name", Args: `{"name":""}`, Valid: false},
		{Name: "string locationCode", Args: `{"name":"a","locationCode":"x"}`, Valid: false},
		{Name: "120-rune name", Args: `{"name":"` + long120 + `"}`, Valid: true},
		{Name: "121-rune name", Args: `{"name":"` + long121 + `"}`, Valid: false},
		{Name: "language without location", Args: `{"name":"a","languageCode":"en"}`, Valid: false},
		{Name: "unknown key", Args: `{"name":"a","nam":"x"}`, Valid: false},
		{Name: "missing name", Args: `{}`, Valid: false},
	})
	if strings.Contains(f.logs.String(), long121) {
		t.Fatal("log contains an argument value")
	}
}

// tenOpBatch returns one op of every supported patch-op shape. It deletes the seeded
// custom section, competitor, key page, and research log entry.
func tenOpBatch(seedLogID string) string {
	return `[
		{"brandName":"  Acme Brand "},
		{"section":"business_overview","content":"We sell anvils."},
		{"customSection":"launch-plan","title":" Launch plan ","content":"Ship in Q1."},
		{"deleteCustomSection":"old-plan"},
		{"addCompetitors":[{"domain":"https://www.Rival.com","name":"Rival","notes":"Main rival"},{"domain":"keep.com"}]},
		{"removeCompetitors":["gone.com"]},
		{"addKeyPages":[{"url":"https://acme.com/pricing","role":"money","topic":"Pricing","notes":"Top page"}]},
		{"removeKeyPages":["https://acme.com/old"]},
		{"removeResearchLog":["` + seedLogID + `"]},
		{"appendResearchLog":{"summary":"Bought keyword research for anvils."}}
	]`
}

func TestProjectTools_GetAndUpdateContext_OpTranslationAuthorAndDigest(t *testing.T) {
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			runProjectToolsGetAndUpdateContextTest(t, backend)
		})
	}
}

func runProjectToolsGetAndUpdateContextTest(t *testing.T, backend string) {
	f := newProjectToolsFixtureWithBackend(t, backend)
	p := createMCPTestProject(t, f.pool, f.projects, "ctx-tools")
	pid := p.ID.String()
	ctx := mcpCallerCtx()

	seed := f.invokeOK(t, ctx, "update_project_context", `{"projectId":"`+pid+`","updates":[
		{"customSection":"old-plan","content":"Old."},
		{"addCompetitors":[{"domain":"gone.com"}]},
		{"addKeyPages":[{"url":"https://acme.com/old"}]},
		{"appendResearchLog":{"summary":"Seed entry."}}
	]}`)
	seedLog := wireMap(t, seed.StructuredContent)["researchLog"].([]any)
	if len(seedLog) != 1 {
		t.Fatalf("seed research log = %v", seedLog)
	}
	seedLogID := seedLog[0].(map[string]any)["id"].(string)

	todayBefore := time.Now().UTC().Format("2006-01-02")
	upd := f.invokeOK(t, ctx, "update_project_context", `{"projectId":"`+pid+`","updates":`+tenOpBatch(seedLogID)+`}`)
	todayAfter := time.Now().UTC().Format("2006-01-02")

	got := f.invokeOK(t, ctx, "get_project_context", `{"projectId":"`+pid+`"}`)
	sc := wireMap(t, got.StructuredContent)
	assertNoSnakeCaseKeys(t, "get_project_context", sc)
	assertNoSnakeCaseKeys(t, "update_project_context", wireMap(t, upd.StructuredContent))
	wantKeys := []string{"brandName", "competitors", "customSections", "keyPages", "missingSections", "reportTemplates", "researchLog", "sections"}
	if keys := sortedKeys(sc); !slices.Equal(keys, wantKeys) {
		t.Fatalf("context keys = %v, want %v", keys, wantKeys)
	}
	if !reflect.DeepEqual(wireMap(t, upd.StructuredContent), sc) {
		t.Fatalf("update echo differs from get:\nupdate %v\nget    %v", wireMap(t, upd.StructuredContent), sc)
	}

	if sc["brandName"] != "Acme Brand" {
		t.Errorf("brandName = %v", sc["brandName"])
	}
	sections := sc["sections"].([]any)
	if len(sections) != 1 {
		t.Fatalf("sections = %v", sections)
	}
	sec := sections[0].(map[string]any)
	if sec["key"] != "business_overview" || sec["content"] != "We sell anvils." || sec["updatedBy"] != "mcp" {
		t.Errorf("section = %v", sec)
	}
	if _, err := time.Parse(time.RFC3339Nano, sec["updatedAt"].(string)); err != nil {
		t.Errorf("section updatedAt %v: %v", sec["updatedAt"], err)
	}
	if got, want := sortedKeys(sec), []string{"content", "key", "updatedAt", "updatedBy"}; !slices.Equal(got, want) {
		t.Errorf("section keys = %v", got)
	}
	if !reflect.DeepEqual(sc["missingSections"], []any{"current_goal", "positioning", "writing_preferences"}) {
		t.Errorf("missingSections = %v", sc["missingSections"])
	}
	customs := sc["customSections"].([]any)
	if len(customs) != 1 {
		t.Fatalf("customSections = %v (old-plan must be deleted)", customs)
	}
	cs := customs[0].(map[string]any)
	if cs["slug"] != "launch-plan" || cs["title"] != "Launch plan" || cs["content"] != "Ship in Q1." || cs["updatedBy"] != "mcp" {
		t.Errorf("custom section = %v", cs)
	}
	if got, want := sortedKeys(cs), []string{"content", "slug", "title", "updatedAt", "updatedBy"}; !slices.Equal(got, want) {
		t.Errorf("custom section keys = %v", got)
	}
	comps := sc["competitors"].([]any)
	if len(comps) != 2 {
		t.Fatalf("competitors = %v (gone.com must be removed)", comps)
	}
	c0, c1 := comps[0].(map[string]any), comps[1].(map[string]any)
	if c0["domain"] != "keep.com" || c0["name"] != nil || c0["notes"] != nil ||
		c1["domain"] != "rival.com" || c1["name"] != "Rival" || c1["notes"] != "Main rival" || c1["updatedBy"] != "mcp" {
		t.Errorf("competitors = %v", comps)
	}
	if got, want := sortedKeys(c1), []string{"domain", "id", "name", "notes", "updatedAt", "updatedBy"}; !slices.Equal(got, want) {
		t.Errorf("competitor keys = %v", got)
	}
	pages := sc["keyPages"].([]any)
	if len(pages) != 1 {
		t.Fatalf("keyPages = %v (the old page must be removed)", pages)
	}
	kp := pages[0].(map[string]any)
	if kp["url"] != "https://acme.com/pricing" || kp["role"] != "money" || kp["topic"] != "Pricing" || kp["notes"] != "Top page" || kp["updatedBy"] != "mcp" {
		t.Errorf("key page = %v", kp)
	}
	if got, want := sortedKeys(kp), []string{"id", "notes", "role", "topic", "updatedAt", "updatedBy", "url"}; !slices.Equal(got, want) {
		t.Errorf("key page keys = %v", got)
	}
	logs := sc["researchLog"].([]any)
	if len(logs) != 1 {
		t.Fatalf("researchLog = %v (the seed entry must be removed)", logs)
	}
	entry := logs[0].(map[string]any)
	if entry["summary"] != "Bought keyword research for anvils." || entry["createdBy"] != "mcp" ||
		(entry["entryDate"] != todayBefore && entry["entryDate"] != todayAfter) {
		t.Errorf("research log entry = %v (today %s)", entry, todayAfter)
	}
	if got, want := sortedKeys(entry), []string{"createdBy", "entryDate", "id", "summary"}; !slices.Equal(got, want) {
		t.Errorf("research log keys = %v", got)
	}
	if rt, ok := sc["reportTemplates"].([]any); !ok || len(rt) != 0 {
		t.Errorf("reportTemplates = %#v, want []", sc["reportTemplates"])
	}

	svcCtx, err := f.context.GetContext(context.Background(), p.ID)
	if err != nil {
		t.Fatalf("GetContext: %v", err)
	}
	digest := projctx.RenderMarkdownDigest(svcCtx)
	if got.Text != digest {
		t.Fatalf("get text != digest:\n%s\n---\n%s", got.Text, digest)
	}
	if want := "Updated project context (10 change(s)).\n\n" + digest; upd.Text != want {
		t.Fatalf("update text = %q, want %q", upd.Text, want)
	}
	if !strings.HasPrefix(upd.Text, "Updated project context (10 change(s)).\n\n# Project context") {
		t.Fatalf("update text prefix = %q", upd.Text[:60])
	}
	wantMeta := map[string]any{"projectId": pid, "url": projectToolsBaseURL + "/projects/" + pid + "/context"}
	if !reflect.DeepEqual(got.Meta, wantMeta) || !reflect.DeepEqual(upd.Meta, wantMeta) {
		t.Errorf("meta get %v update %v, want %v", got.Meta, upd.Meta, wantMeta)
	}

	samCtx := WithCaller(context.Background(), CallerInfo{Source: "sam"})
	sam := f.invokeOK(t, samCtx, "update_project_context",
		`{"projectId":"`+pid+`","updates":[{"section":"current_goal","content":"Rank for anvils."}]}`)
	if !strings.HasPrefix(sam.Text, "Updated project context (1 change(s)).\n\n# Project context") {
		t.Fatalf("sam text = %q", sam.Text)
	}
	for _, s := range wireMap(t, sam.StructuredContent)["sections"].([]any) {
		m := s.(map[string]any)
		want := "mcp"
		if m["key"] == "current_goal" {
			want = "sam"
		}
		if m["updatedBy"] != want {
			t.Errorf("section %v updatedBy = %v, want %s", m["key"], m["updatedBy"], want)
		}
	}
}

func TestProjectTools_EmptyContextSlicesAreNonNil(t *testing.T) {
	f := newProjectToolsFixture(t)
	p := createMCPTestProject(t, f.pool, f.projects, "ctx-empty")
	out := f.invokeOK(t, mcpCallerCtx(), "get_project_context", `{"projectId":"`+p.ID.String()+`"}`)
	b, err := json.Marshal(out.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"sections", "customSections", "competitors", "keyPages", "researchLog", "reportTemplates"} {
		if !bytes.Contains(b, []byte(`"`+k+`":[]`)) {
			t.Errorf("%s is not an empty array in %s", k, b)
		}
	}
	if !bytes.Contains(b, []byte(`"brandName":null`)) {
		t.Errorf("brandName is not null in %s", b)
	}
}

func TestProjectTools_UpdateRejections_AtomicAndSecretFree(t *testing.T) {
	f := newProjectToolsFixture(t)
	p := createMCPTestProject(t, f.pool, f.projects, "ctx-reject")
	pid := p.ID.String()
	ctx := mcpCallerCtx()
	call := func(updates string) ToolOutput {
		return f.invoke(t, ctx, "update_project_context", `{"projectId":"`+pid+`","updates":`+updates+`}`)
	}

	canary := call(`[{"secret-key":"SECRET_CANARY"}]`)
	if fields := inputFields(t, canary); !slices.Equal(fields, []string{"updates.*"}) {
		t.Fatalf("canary fields = %v, want [updates.*]", fields)
	}
	if strings.Contains(canary.Text, "SECRET_CANARY") || strings.Contains(canary.Text, "secret-key") {
		t.Fatalf("canary echoed in text %q", canary.Text)
	}
	if !strings.Contains(f.logs.String(), "mcp tool input rejected") {
		t.Fatalf("rejection was not logged: %s", f.logs.String())
	}
	if strings.Contains(f.logs.String(), "SECRET_CANARY") || strings.Contains(f.logs.String(), "secret-key") {
		t.Fatalf("log leaks the canary: %s", f.logs.String())
	}

	for _, tc := range []struct{ name, updates, field string }{
		{"bad section", `[{"section":"nope","content":"x"}]`, "updates.*.section"},
		{"section without content", `[{"section":"positioning"}]`, "updates.*.content"},
		{"mixed shapes", `[{"brandName":"a","section":"positioning","content":"x"}]`, "updates.*"},
		{"content alone", `[{"content":"x"}]`, "updates.*"},
		{"empty op", `[{}]`, "updates.*"},
		{"null op", `[null]`, "updates.*"},
		{"string op", `["brandName"]`, "updates.*"},
		{"case-variant op key", `[{"BrandName":"a"}]`, "updates.*"},
		{"wrong type", `[{"brandName":1}]`, "updates.*"},
		{"nested unknown key", `[{"addCompetitors":[{"domain":"a.com","extra":1}]}]`, "updates.*"},
		{"long brand", `[{"brandName":"` + strings.Repeat("b", 121) + `"}]`, "updates.*.brandName"},
		{"bad slug", `[{"customSection":"Launch Plan","content":"x"}]`, "updates.*.customSection"},
		{"long slug", `[{"deleteCustomSection":"` + strings.Repeat("a", 61) + `"}]`, "updates.*.deleteCustomSection"},
		{"empty title", `[{"customSection":"a","title":"  ","content":"x"}]`, "updates.*.title"},
		{"empty competitors", `[{"addCompetitors":[]}]`, "updates.*.addCompetitors"},
		{"empty competitor domain", `[{"addCompetitors":[{"domain":" "}]}]`, "updates.*.addCompetitors.*.domain"},
		{"long competitor notes", `[{"addCompetitors":[{"domain":"a.com","notes":"` + strings.Repeat("n", 501) + `"}]}]`, "updates.*.addCompetitors.*.notes"},
		{"bad role", `[{"addKeyPages":[{"url":"https://a.com/x","role":"boss"}]}]`, "updates.*.addKeyPages.*.role"},
		{"empty remove url", `[{"removeKeyPages":[""]}]`, "updates.*.removeKeyPages.*"},
		{"bad research log id", `[{"removeResearchLog":["not-a-uuid"]}]`, "updates.*.removeResearchLog.*"},
		{"empty summary", `[{"appendResearchLog":{"summary":" "}}]`, "updates.*.appendResearchLog.summary"},
		{"empty updates", `[]`, "updates"},
		{"updates not array", `{"brandName":"a"}`, "updates"},
	} {
		if fields := inputFields(t, call(tc.updates)); !slices.Contains(fields, tc.field) {
			t.Errorf("%s: fields = %v, want %q", tc.name, fields, tc.field)
		}
	}

	many := make([]string, 51)
	for i := range many {
		many[i] = `{"section":"positioning","content":"x"}`
	}
	if fields := inputFields(t, call("["+strings.Join(many, ",")+"]")); !slices.Equal(fields, []string{"updates"}) {
		t.Fatalf("51 updates fields = %v, want [updates]", fields)
	}

	tooLong := strings.Repeat("x", 4001)
	rejected := call(`[{"section":"current_goal","content":"first"},{"section":"positioning","content":"` + tooLong + `"}]`)
	if code := errorCode(t, rejected); code != "validation_error" {
		t.Fatalf("4001-rune content code = %q (text %q)", code, rejected.Text)
	}
	msg, _ := structured(t, rejected)["message"].(string)
	if !strings.HasPrefix(msg, "updates[1] was rejected (nothing in this batch was applied):") {
		t.Fatalf("message = %q", msg)
	}
	after, err := f.context.GetContext(context.Background(), p.ID)
	if err != nil {
		t.Fatalf("GetContext: %v", err)
	}
	if len(after.Sections) != 0 {
		t.Fatalf("first op was applied despite batch rejection: %+v", after.Sections)
	}

	assertSchemaAgreement(t, f.reg, "update_project_context", []schemaCase{
		{Name: "brand op", Args: `{"projectId":"` + uuid.NewString() + `","updates":[{"brandName":"a"}]}`, Valid: true},
		{Name: "every op", Args: `{"projectId":"` + uuid.NewString() + `","updates":` + tenOpBatch(uuid.NewString()) + `}`, Valid: true},
		{Name: "unknown op key", Args: `{"projectId":"` + uuid.NewString() + `","updates":[{"secret-key":"x"}]}`, Valid: false},
		{Name: "bad section", Args: `{"projectId":"` + uuid.NewString() + `","updates":[{"section":"nope","content":"x"}]}`, Valid: false},
		{Name: "mixed shapes", Args: `{"projectId":"` + uuid.NewString() + `","updates":[{"brandName":"a","deleteCustomSection":"b"}]}`, Valid: false},
		{Name: "empty updates", Args: `{"projectId":"` + uuid.NewString() + `","updates":[]}`, Valid: false},
		{Name: "missing updates", Args: `{"projectId":"` + uuid.NewString() + `"}`, Valid: false},
		{Name: "bad project id", Args: `{"projectId":"x","updates":[{"brandName":"a"}]}`, Valid: false},
		{Name: "bad log id", Args: `{"projectId":"` + uuid.NewString() + `","updates":[{"removeResearchLog":["x"]}]}`, Valid: false},
		{Name: "bad role", Args: `{"projectId":"` + uuid.NewString() + `","updates":[{"addKeyPages":[{"url":"u","role":"boss"}]}]}`, Valid: false},
	})
}

func TestProjectTools_UnknownProject_NotFound(t *testing.T) {
	f := newProjectToolsFixture(t)
	ctx := mcpCallerCtx()
	missing := uuid.NewString()

	for _, tc := range []struct{ tool, args string }{
		{"get_project_context", `{"projectId":"` + missing + `"}`},
		{"update_project_context", `{"projectId":"` + missing + `","updates":[{"brandName":"x"}]}`},
	} {
		out := f.invoke(t, ctx, tc.tool, tc.args)
		if code := errorCode(t, out); code != "not_found" {
			t.Errorf("%s: code = %q (text %q)", tc.tool, code, out.Text)
		}
		if !strings.Contains(out.Text, "list_projects") {
			t.Errorf("%s: not_found text lacks guidance: %q", tc.tool, out.Text)
		}
	}
	for _, tc := range []struct{ tool, args string }{
		{"get_project_context", `{"projectId":"not-a-uuid"}`},
		{"get_project_context", `{}`},
		{"update_project_context", `{"projectId":"not-a-uuid","updates":[{"brandName":"x"}]}`},
	} {
		if fields := inputFields(t, f.invoke(t, ctx, tc.tool, tc.args)); !slices.Equal(fields, []string{"projectId"}) {
			t.Errorf("%s %s: fields = %v, want [projectId]", tc.tool, tc.args, fields)
		}
	}

	// SAM injection scopes get/update to the session project.
	p := createMCPTestProject(t, f.pool, f.projects, "ctx-inject")
	samCtx := WithInjectedProjectID(WithCaller(context.Background(), CallerInfo{Source: "sam"}), p.ID.String())
	out := f.invokeOK(t, samCtx, "update_project_context", `{"projectId":"`+missing+`","updates":[{"brandName":"Injected"}]}`)
	if wireMap(t, out.StructuredContent)["brandName"] != "Injected" {
		t.Fatalf("injected update did not target the session project: %v", out.StructuredContent)
	}
}
