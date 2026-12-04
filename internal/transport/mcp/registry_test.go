package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// newCapturingLogger returns a logger that writes JSON records through the
// production redacting handler into buf.
func newCapturingLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(config.NewRedactingHandler(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
}

func okHandler(context.Context, json.RawMessage) (ToolOutput, error) {
	return ToolOutput{Text: "ok", StructuredContent: map[string]any{"ok": true}}, nil
}

// fakeDef returns a definition that passes every NewRegistry rule.
func fakeDef(name, group string) ToolDefinition {
	return ToolDefinition{
		Name:         name,
		Title:        "Fake " + name,
		Description:  "Fake tool for registry tests.",
		InputSchema:  ObjectSchema(map[string]any{"x": map[string]any{"type": "integer"}}),
		OutputSchema: OpenObjectSchema(map[string]any{"ok": map[string]any{"type": "boolean"}}),
		Group:        group,
		Annotations:  &ToolAnnotations{ReadOnlyHint: true},
		Handler:      okHandler,
	}
}

// mustRegistry builds a registry; a nil logger discards output so test runs stay quiet.
func mustRegistry(t *testing.T, logger *slog.Logger, defs ...ToolDefinition) *Registry {
	t.Helper()
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	reg, err := NewRegistry(RegistryOptions{Logger: logger}, defs...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

func structured(t *testing.T, out ToolOutput) map[string]any {
	t.Helper()
	m, ok := out.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent = %T (%v), want map[string]any", out.StructuredContent, out.StructuredContent)
	}
	return m
}

func errorCode(t *testing.T, out ToolOutput) string {
	t.Helper()
	if !out.IsError {
		t.Fatalf("IsError = false, want true (text %q)", out.Text)
	}
	code, _ := structured(t, out)["code"].(string)
	return code
}

func schemaObject(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal schema %s: %v", raw, err)
	}
	return m
}

func findDef(t *testing.T, defs []ToolDefinition, name string) ToolDefinition {
	t.Helper()
	for _, d := range defs {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("tool %q not listed", name)
	return ToolDefinition{}
}

func defNames(defs []ToolDefinition) []string {
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return names
}

func TestRegistry_RejectsInvalidDefinitions(t *testing.T) {
	mutate := func(fn func(*ToolDefinition)) ToolDefinition {
		d := fakeDef("list_site_audits", "site_audit")
		fn(&d)
		return d
	}
	cases := []struct {
		name string
		defs []ToolDefinition
	}{
		{"empty name", []ToolDefinition{mutate(func(d *ToolDefinition) { d.Name = "" })}},
		{"duplicate name", []ToolDefinition{fakeDef("list_site_audits", "site_audit"), fakeDef("list_site_audits", "site_audit")}},
		{"unknown group", []ToolDefinition{mutate(func(d *ToolDefinition) { d.Group = "billing" })}},
		{"retired local_seo group", []ToolDefinition{mutate(func(d *ToolDefinition) { d.Group = "local_seo" })}},
		{"nil handler", []ToolDefinition{mutate(func(d *ToolDefinition) { d.Handler = nil })}},
		{"input schema not an object", []ToolDefinition{mutate(func(d *ToolDefinition) { d.InputSchema = json.RawMessage(`[]`) })}},
		{"input schema type not object", []ToolDefinition{mutate(func(d *ToolDefinition) { d.InputSchema = json.RawMessage(`{"type":"string"}`) })}},
		{"input schema missing type", []ToolDefinition{mutate(func(d *ToolDefinition) { d.InputSchema = json.RawMessage(`{"properties":{}}`) })}},
		{"input schema malformed", []ToolDefinition{mutate(func(d *ToolDefinition) { d.InputSchema = json.RawMessage(`{"type":`) })}},
		{"output schema closed", []ToolDefinition{mutate(func(d *ToolDefinition) {
			d.OutputSchema = json.RawMessage(`{"type":"object","additionalProperties":false}`)
		})}},
		{"output schema nested closed", []ToolDefinition{mutate(func(d *ToolDefinition) {
			d.OutputSchema = json.RawMessage(`{"type":"object","properties":{"rows":{"type":"array","items":{"type":"object","unevaluatedProperties":false}}}}`)
		})}},
		{"output schema missing", []ToolDefinition{mutate(func(d *ToolDefinition) { d.OutputSchema = nil })}},
		{"widget flag on non-widget tool", []ToolDefinition{mutate(func(d *ToolDefinition) { d.IsWidget = true })}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewRegistry(RegistryOptions{}, tc.defs...); err == nil {
				t.Fatal("NewRegistry error = nil, want rejection")
			}
		})
	}

	t.Run("widget flag allowed on the two widget tools", func(t *testing.T) {
		serp := fakeDef("show_serp_results", "widgets")
		serp.IsWidget = true
		gsc := fakeDef("show_search_console_performance", "widgets")
		gsc.IsWidget = true
		if _, err := NewRegistry(RegistryOptions{}, serp, gsc); err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
	})
	t.Run("canonical groups are the 11 slugs without local_seo", func(t *testing.T) {
		want := []string{"projects", "keywords", "domain_serp", "ai_visibility", "rank_tracking",
			"gsc", "ga4", "site_audit", "indexnow", "reports", "widgets"}
		if !slices.Equal(CanonicalGroups, want) {
			t.Fatalf("CanonicalGroups = %v, want %v", CanonicalGroups, want)
		}
	})
	t.Run("every canonical group accepted", func(t *testing.T) {
		defs := make([]ToolDefinition, 0, len(CanonicalGroups))
		for _, g := range CanonicalGroups {
			defs = append(defs, fakeDef("tool_"+g, g))
		}
		if _, err := NewRegistry(RegistryOptions{}, defs...); err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
	})
}

func TestRegistry_ListFilteringAndSAMProjectIDStripping(t *testing.T) {
	ctxTool := fakeDef("get_project_context", "projects")
	ctxTool.RequiresProjectID = true
	ctxTool.InputSchema = ObjectSchema(map[string]any{
		"projectId": ProjectIDProperty(),
		"x":         map[string]any{"type": "integer"},
	}, "projectId", "x")

	auditTool := fakeDef("list_site_audits", "site_audit")

	serpSource := fakeDef("get_serp_results", "domain_serp")
	serpSource.WidgetSource = true
	serpSource.OutputSchema = OpenObjectSchema(map[string]any{
		"rows":     map[string]any{"type": "array"},
		"resultId": map[string]any{"type": "string"},
	})

	widget := fakeDef("show_serp_results", "widgets")
	widget.IsWidget = true

	reg := mustRegistry(t, nil, widget, serpSource, auditTool, ctxTool)

	t.Run("default list is sorted and hides widgets", func(t *testing.T) {
		got := defNames(reg.List(ListOptions{}))
		want := []string{"get_project_context", "get_serp_results", "list_site_audits"}
		if !slices.Equal(got, want) {
			t.Fatalf("List() names = %v, want %v", got, want)
		}
	})
	t.Run("IncludeWidgets lists widget tools", func(t *testing.T) {
		got := defNames(reg.List(ListOptions{IncludeWidgets: true}))
		want := []string{"get_project_context", "get_serp_results", "list_site_audits", "show_serp_results"}
		if !slices.Equal(got, want) {
			t.Fatalf("List(IncludeWidgets) names = %v, want %v", got, want)
		}
	})
	t.Run("Groups then ExcludeNames", func(t *testing.T) {
		got := defNames(reg.List(ListOptions{Groups: []string{"site_audit", "projects"}}))
		if want := []string{"get_project_context", "list_site_audits"}; !slices.Equal(got, want) {
			t.Fatalf("List(Groups) names = %v, want %v", got, want)
		}
		got = defNames(reg.List(ListOptions{Groups: []string{"site_audit", "projects"}, ExcludeNames: []string{"get_project_context"}}))
		if want := []string{"list_site_audits"}; !slices.Equal(got, want) {
			t.Fatalf("List(Groups, ExcludeNames) names = %v, want %v", got, want)
		}
	})
	t.Run("StripProjectID removes projectId from properties and required", func(t *testing.T) {
		sam := findDef(t, reg.List(ListOptions{StripProjectID: true}), "get_project_context")
		schema := schemaObject(t, sam.InputSchema)
		props := schema["properties"].(map[string]any)
		if _, ok := props["projectId"]; ok {
			t.Fatalf("SAM schema still has projectId property: %s", sam.InputSchema)
		}
		if _, ok := props["x"]; !ok {
			t.Fatalf("SAM schema lost unrelated property x: %s", sam.InputSchema)
		}
		required, _ := schema["required"].([]any)
		if !reflect.DeepEqual(required, []any{"x"}) {
			t.Fatalf("SAM required = %v, want [x]", required)
		}
		if strings.Contains(string(sam.InputSchema), "projectId") {
			t.Fatalf("SAM schema mentions projectId: %s", sam.InputSchema)
		}

		canonical := findDef(t, reg.List(ListOptions{}), "get_project_context")
		if !strings.Contains(string(canonical.InputSchema), `"projectId"`) {
			t.Fatalf("canonical schema lost projectId: %s", canonical.InputSchema)
		}
		creq, _ := schemaObject(t, canonical.InputSchema)["required"].([]any)
		if !slices.Contains(creq, any("projectId")) {
			t.Fatalf("canonical required = %v, want projectId present", creq)
		}

		// Tools without RequiresProjectID keep their schema unchanged.
		samAudit := findDef(t, reg.List(ListOptions{StripProjectID: true}), "list_site_audits")
		if !bytes.Equal(samAudit.InputSchema, auditTool.InputSchema) {
			t.Fatalf("non-project tool SAM schema changed: %s", samAudit.InputSchema)
		}
	})
	t.Run("resultId only on the Apps output schema", func(t *testing.T) {
		nonApps := findDef(t, reg.List(ListOptions{}), "get_serp_results")
		if strings.Contains(string(nonApps.OutputSchema), "resultId") {
			t.Fatalf("non-Apps output schema has resultId: %s", nonApps.OutputSchema)
		}
		if !strings.Contains(string(nonApps.OutputSchema), `"rows"`) {
			t.Fatalf("non-Apps output schema lost rows: %s", nonApps.OutputSchema)
		}
		apps := findDef(t, reg.List(ListOptions{IncludeWidgets: true}), "get_serp_results")
		if !strings.Contains(string(apps.OutputSchema), `"resultId"`) {
			t.Fatalf("Apps output schema lacks resultId: %s", apps.OutputSchema)
		}
	})
	t.Run("returned bytes are fresh copies", func(t *testing.T) {
		first := reg.List(ListOptions{IncludeWidgets: true, StripProjectID: true})
		for i := range first {
			for j := range first[i].InputSchema {
				first[i].InputSchema[j] = 'X'
			}
			for j := range first[i].OutputSchema {
				first[i].OutputSchema[j] = 'X'
			}
			first[i].Annotations.ReadOnlyHint = false
		}
		for _, opts := range []ListOptions{{}, {IncludeWidgets: true}, {StripProjectID: true}, {IncludeWidgets: true, StripProjectID: true}} {
			for _, d := range reg.List(opts) {
				if !json.Valid(d.InputSchema) || !json.Valid(d.OutputSchema) {
					t.Fatalf("List(%+v) %s returned mutated schema bytes", opts, d.Name)
				}
				if !d.Annotations.ReadOnlyHint {
					t.Fatalf("List(%+v) %s returned mutated annotations", opts, d.Name)
				}
			}
		}
	})
}

func TestRegistry_InjectedProjectIDOverridesCallerValues(t *testing.T) {
	const injected = "6f1c2a8e-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	var calls atomic.Int32
	var received atomic.Value
	recorder := func(_ context.Context, args json.RawMessage) (ToolOutput, error) {
		calls.Add(1)
		received.Store(string(args))
		return ToolOutput{Text: "ok"}, nil
	}
	scoped := fakeDef("get_project_context", "projects")
	scoped.RequiresProjectID = true
	scoped.Handler = recorder
	unscoped := fakeDef("list_projects", "projects")
	unscoped.Handler = recorder
	reg := mustRegistry(t, nil, scoped, unscoped)
	ctx := WithInjectedProjectID(context.Background(), injected)

	if got := InjectedProjectID(ctx); got != injected {
		t.Fatalf("InjectedProjectID = %q, want %q", got, injected)
	}
	if got := InjectedProjectID(context.Background()); got != "" {
		t.Fatalf("InjectedProjectID(empty ctx) = %q, want empty", got)
	}

	out, err := reg.Invoke(ctx, "get_project_context", json.RawMessage(`{"projectId":"evil","project_id":"evil2","x":1}`))
	if err != nil || out.IsError {
		t.Fatalf("Invoke = (%+v, %v), want success", out, err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(received.Load().(string)), &got); err != nil {
		t.Fatalf("handler args not JSON: %v", err)
	}
	if want := map[string]any{"projectId": injected, "x": float64(1)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("handler args = %v, want %v", got, want)
	}

	t.Run("case-variant aliases cannot override the injected value", func(t *testing.T) {
		variants := []string{"projectid", "ProjectId", "projectiD", "PROJECTID", "PROJECT_ID", "Project_Id", "project_ID"}
		for _, key := range variants {
			raw := `{"` + key + `":"evil","x":1}`
			if _, err := reg.Invoke(ctx, "get_project_context", json.RawMessage(raw)); err != nil {
				t.Fatalf("Invoke(%s): %v", raw, err)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(received.Load().(string)), &m); err != nil {
				t.Fatalf("handler args not JSON: %v", err)
			}
			if want := map[string]any{"projectId": injected, "x": float64(1)}; !reflect.DeepEqual(m, want) {
				t.Fatalf("Invoke(%s) handler args = %v, want %v", raw, m, want)
			}
		}
		combined := `{"projectid":"a","projectId":"b","PROJECT_ID":"c","Project_Id":"d","x":1}`
		if _, err := reg.Invoke(ctx, "get_project_context", json.RawMessage(combined)); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if got, want := received.Load().(string), `{"projectId":"`+injected+`","x":1}`; got != want {
			t.Fatalf("handler args = %s, want %s", got, want)
		}
		// A strict decoder bound to the projectId tag sees only the injected value.
		var in struct {
			ProjectID string `json:"projectId"`
			X         int    `json:"x"`
		}
		if err := DecodeArgs(json.RawMessage(received.Load().(string)), &in); err != nil || in.ProjectID != injected {
			t.Fatalf("DecodeArgs = (%+v, %v), want projectId %q", in, err, injected)
		}
	})

	t.Run("empty args become the injected object", func(t *testing.T) {
		if _, err := reg.Invoke(ctx, "get_project_context", nil); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(received.Load().(string)), &m)
		if want := map[string]any{"projectId": injected}; !reflect.DeepEqual(m, want) {
			t.Fatalf("handler args = %v, want %v", m, want)
		}
	})

	t.Run("tools without RequiresProjectID are untouched", func(t *testing.T) {
		raw := `{"projectId":"keep","x":2}`
		if _, err := reg.Invoke(ctx, "list_projects", json.RawMessage(raw)); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if got := received.Load().(string); got != raw {
			t.Fatalf("handler args = %s, want unchanged %s", got, raw)
		}
	})

	t.Run("non-object root is rejected before the handler", func(t *testing.T) {
		before := calls.Load()
		for _, raw := range []string{`[]`, `"x"`, `null`, `7`} {
			out, err := reg.Invoke(ctx, "get_project_context", json.RawMessage(raw))
			if err != nil {
				t.Fatalf("Invoke(%s) err = %v", raw, err)
			}
			if code := errorCode(t, out); code != "input_validation" {
				t.Fatalf("Invoke(%s) code = %q, want input_validation", raw, code)
			}
			if fields := structured(t, out)["fields"]; !reflect.DeepEqual(fields, []string{"root"}) {
				t.Fatalf("Invoke(%s) fields = %v, want [root]", raw, fields)
			}
		}
		if calls.Load() != before {
			t.Fatalf("handler called %d times for rejected roots", calls.Load()-before)
		}
	})
}

func TestRegistry_UnknownToolReturnsErrUnknownTool(t *testing.T) {
	reg := mustRegistry(t, nil, fakeDef("list_site_audits", "site_audit"))
	out, err := reg.Invoke(context.Background(), "nope", json.RawMessage(`{}`))
	if !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("Invoke(nope) err = %v, want ErrUnknownTool", err)
	}
	if !reflect.DeepEqual(out, ToolOutput{}) {
		t.Fatalf("Invoke(nope) out = %+v, want zero", out)
	}
}

func TestRegistry_DoSGuardRejectsBeforeHandler(t *testing.T) {
	var calls atomic.Int32
	def := fakeDef("list_site_audits", "site_audit")
	def.Handler = func(context.Context, json.RawMessage) (ToolOutput, error) {
		calls.Add(1)
		return ToolOutput{Text: "ok"}, nil
	}
	reg := mustRegistry(t, nil, def)

	// {"x":[n1..n19999]} = 1 object + 1 array + 19,999 numbers = 20,001 elements.
	tooMany := `{"x":[` + strings.TrimSuffix(strings.Repeat("1,", 19_999), ",") + `]}`
	out, err := reg.Invoke(context.Background(), "list_site_audits", json.RawMessage(tooMany))
	if err != nil {
		t.Fatalf("Invoke err = %v", err)
	}
	if code := errorCode(t, out); code != "input_too_large" {
		t.Fatalf("code = %q, want input_too_large", code)
	}
	sc := structured(t, out)
	if sc["limit"] != 20000 {
		t.Fatalf("limit = %v (%T), want 20000", sc["limit"], sc["limit"])
	}
	if sc["message"] != "Tool input exceeds the maximum allowed 20,000 JSON elements." {
		t.Fatalf("message = %q", sc["message"])
	}
	if want := "Tool input exceeds the maximum allowed 20,000 JSON elements (code: input_too_large)."; out.Text != want {
		t.Fatalf("Text = %q, want %q", out.Text, want)
	}

	tooDeep := `{"x":` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `}`
	out, err = reg.Invoke(context.Background(), "list_site_audits", json.RawMessage(tooDeep))
	if err != nil {
		t.Fatalf("Invoke err = %v", err)
	}
	if code := errorCode(t, out); code != "input_too_large" {
		t.Fatalf("depth code = %q, want input_too_large", code)
	}
	sc = structured(t, out)
	if sc["maxDepth"] != 64 || sc["message"] != "Tool input exceeds the maximum allowed JSON nesting depth of 64." {
		t.Fatalf("depth structured = %v", sc)
	}

	out, err = reg.Invoke(context.Background(), "list_site_audits", json.RawMessage(`{"x":`))
	if err != nil {
		t.Fatalf("Invoke err = %v", err)
	}
	if code := errorCode(t, out); code != "input_validation" {
		t.Fatalf("malformed code = %q, want input_validation", code)
	}
	if fields := structured(t, out)["fields"]; !reflect.DeepEqual(fields, []string{"root"}) {
		t.Fatalf("malformed fields = %v, want [root]", fields)
	}

	if n := calls.Load(); n != 0 {
		t.Fatalf("handler called %d times, want 0", n)
	}

	// Exactly at the limit passes through to the handler.
	atLimit := `{"x":[` + strings.TrimSuffix(strings.Repeat("1,", 19_998), ",") + `]}`
	if out, err := reg.Invoke(context.Background(), "list_site_audits", json.RawMessage(atLimit)); err != nil || out.IsError {
		t.Fatalf("at-limit Invoke = (%+v, %v), want success", out.Text, err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler called %d times, want 1", n)
	}
}

func TestCallerInfo_AuthorAndContext(t *testing.T) {
	if got := (CallerInfo{Source: "sam"}).Author(); got != projctx.AuthorSAM {
		t.Fatalf("sam Author = %q, want %q", got, projctx.AuthorSAM)
	}
	for _, src := range []string{"mcp_stdio", "mcp_http", ""} {
		if got := (CallerInfo{Source: src}).Author(); got != projctx.AuthorMCP {
			t.Fatalf("%q Author = %q, want %q", src, got, projctx.AuthorMCP)
		}
	}
	if got := CallerFrom(context.Background()); got != (CallerInfo{}) {
		t.Fatalf("CallerFrom(empty) = %+v, want zero", got)
	}
	want := CallerInfo{Source: "mcp_http", ClientLabel: "Cursor", BaseURL: "http://127.0.0.1:7810", SupportsApps: true}
	if got := CallerFrom(WithCaller(context.Background(), want)); got != want {
		t.Fatalf("CallerFrom = %+v, want %+v", got, want)
	}

	var seen CallerInfo
	def := fakeDef("list_site_audits", "site_audit")
	def.Handler = func(ctx context.Context, _ json.RawMessage) (ToolOutput, error) {
		seen = CallerFrom(ctx)
		return ToolOutput{}, nil
	}
	reg := mustRegistry(t, nil, def)
	if _, err := reg.Invoke(WithCaller(context.Background(), want), "list_site_audits", nil); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if seen != want {
		t.Fatalf("handler CallerFrom = %+v, want %+v", seen, want)
	}
}

func TestRegistry_Catalog_ToolsAndSchemaInvariants(t *testing.T) {
	reg, err := NewDefaultRegistry(ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry(nil services): %v", err)
	}
	allListed := reg.List(ListOptions{IncludeWidgets: true})
	const (
		wantTotalTools    = 77
		wantStandardTools = 75
	)
	if len(allListed) != wantTotalTools {
		t.Fatalf("tool catalog has %d tools, want exact %d: %v", len(allListed), wantTotalTools, defNames(allListed))
	}

	wantGroupCounts := map[string]int{
		"projects":      6,
		"keywords":      6,
		"domain_serp":   8,
		"ai_visibility": 16,
		"rank_tracking": 8,
		"gsc":           4,
		"ga4":           11,
		"site_audit":    7,
		"indexnow":      1,
		"reports":       8,
		"widgets":       2,
	}
	wantAllTools := map[string]string{
		// Group 1: projects (6)
		"list_projects":              "projects",
		"create_project":             "projects",
		"get_project_context":        "projects",
		"update_project_context":     "projects",
		"research_project_website":   "projects",
		"save_project_website_setup": "projects",
		// Group 2: keywords (6)
		"list_saved_keywords":    "keywords",
		"remove_saved_keywords":  "keywords",
		"get_suggested_keywords": "keywords",
		"research_keywords":      "keywords",
		"save_keywords":          "keywords",
		"get_keyword_metrics":    "keywords",
		// Group 3: domain_serp (8)
		"get_backlinks_overview":         "domain_serp",
		"get_backlinks_profile":          "domain_serp",
		"get_domain_overview":            "domain_serp",
		"get_domain_keyword_suggestions": "domain_serp",
		"get_serp_results":               "domain_serp",
		"search_serp_locations":          "domain_serp",
		"find_serp_competitors":          "domain_serp",
		"get_ranked_keywords":            "domain_serp",
		// Group 4: ai_visibility (16)
		"get_ai_visibility_tracker":      "ai_visibility",
		"generate_ai_visibility_prompts": "ai_visibility",
		"save_ai_visibility_tracker":     "ai_visibility",
		"estimate_ai_visibility_cost":    "ai_visibility",
		"set_ai_visibility_schedule":     "ai_visibility",
		"run_ai_visibility_check":        "ai_visibility",
		"get_ai_visibility_run":          "ai_visibility",
		"get_ai_visibility_results":      "ai_visibility",
		"get_ai_visibility_answer":       "ai_visibility",
		"get_ai_visibility_sources":      "ai_visibility",
		"get_ai_visibility_trend":        "ai_visibility",
		"export_ai_visibility_data":      "ai_visibility",
		"explore_prompt":                 "ai_visibility",
		"research_ai_visibility_prompts": "ai_visibility",
		"complete_ai_research_setup":     "ai_visibility",
		"update_ai_research_keywords":    "ai_visibility",
		// Group 5: rank_tracking (8)
		"create_rank_tracker":           "rank_tracking",
		"get_rank_tracker":              "rank_tracking",
		"get_rank_history":              "rank_tracking",
		"add_rank_tracking_keywords":    "rank_tracking",
		"remove_rank_tracking_keywords": "rank_tracking",
		"pin_rank_tracking_keywords":    "rank_tracking",
		"estimate_rank_tracker_cost":    "rank_tracking",
		"run_rank_tracker":              "rank_tracking",
		// Group 7: gsc (4)
		"list_search_console_sites":      "gsc",
		"set_search_console_site":        "gsc",
		"get_search_console_performance": "gsc",
		"inspect_urls":                   "gsc",
		// ga4 (11)
		"list_google_analytics_properties":           "ga4",
		"set_google_analytics_property":              "ga4",
		"get_google_analytics_organic_landing_pages": "ga4",
		"get_google_analytics_page_performance":      "ga4",
		"get_google_analytics_key_events":            "ga4",
		"get_search_opportunities":                   "ga4",
		"get_google_analytics_organic_overview":      "ga4",
		"get_google_analytics_traffic_acquisition":   "ga4",
		"get_google_analytics_measurement_health":    "ga4",
		"get_google_analytics_site_search":           "ga4",
		"get_google_analytics_audience_breakdown":    "ga4",
		// Group 8: site_audit (7)
		"run_site_audit":       "site_audit",
		"list_site_audits":     "site_audit",
		"delete_site_audit":    "site_audit",
		"get_audit_status":     "site_audit",
		"get_audit_issues":     "site_audit",
		"get_audit_pages":      "site_audit",
		"get_audit_lighthouse": "site_audit",
		// Group 10: indexnow (1)
		"submit_indexnow_urls": "indexnow",
		// Group 11: reports (8)
		"save_report":            "reports",
		"list_reports":           "reports",
		"get_report":             "reports",
		"set_report_sharing":     "reports",
		"delete_report":          "reports",
		"list_report_templates":  "reports",
		"save_report_template":   "reports",
		"delete_report_template": "reports",
		// Group 12: widgets (2, MCP Apps only)
		"show_serp_results":               "widgets",
		"show_search_console_performance": "widgets",
	}
	if len(allListed) != len(wantAllTools) {
		t.Fatalf("tool catalog has %d tools, want exactly the %d named tools", len(allListed), len(wantAllTools))
	}

	gotGroupCounts := make(map[string]int, len(wantGroupCounts))
	byName := make(map[string]ToolDefinition, len(allListed))
	widgetCount := 0
	for _, def := range allListed {
		byName[def.Name] = def
		gotGroupCounts[def.Group]++
		if def.IsWidget {
			widgetCount++
			if !slices.Contains(widgetToolNames, def.Name) || def.Group != "widgets" {
				t.Errorf("%s: unexpected widget tool in group %q", def.Name, def.Group)
			}
		}
		if wantSource := slices.Contains([]string{"get_serp_results", "get_search_console_performance"}, def.Name); def.WidgetSource != wantSource {
			t.Errorf("%s: WidgetSource = %v, want %v", def.Name, def.WidgetSource, wantSource)
		}
		// Explicit zero-projectId OutputSchema scan across all 77 tools.
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", def.Name)
		}
		if !slices.Contains(CanonicalGroups, def.Group) {
			t.Errorf("%s: group %q is not a canonical group", def.Name, def.Group)
		}
		if strings.Contains(strings.ToLower(def.Name), "whoami") {
			t.Errorf("whoami must not be registered")
		}
		if wantGroup, ok := wantAllTools[def.Name]; !ok {
			t.Errorf("unexpected tool %q (group %q) in tool catalog", def.Name, def.Group)
		} else if def.Group != wantGroup {
			t.Errorf("%s: group = %q, want %q", def.Name, def.Group, wantGroup)
		}
		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: %v", def.Name, err)
		}
		if def.Annotations == nil {
			t.Errorf("%s: annotations must not be nil", def.Name)
		}
	}
	if widgetCount != 2 {
		t.Errorf("widget tool count = %d, want 2", widgetCount)
	}
	if !reflect.DeepEqual(gotGroupCounts, wantGroupCounts) {
		t.Errorf("tool catalog group counts = %v, want %v", gotGroupCounts, wantGroupCounts)
	}
	for name, group := range wantAllTools {
		if _, ok := byName[name]; !ok {
			t.Errorf("catalog tool %q (group %q) is missing", name, group)
		}
	}

	type ann struct{ ro, destructive, openWorld, proj bool }
	wantLoop1Ann := map[string]ann{
		"list_projects":          {ro: true},
		"create_project":         {},
		"get_project_context":    {ro: true, proj: true},
		"update_project_context": {destructive: true, proj: true},
		"run_site_audit":         {openWorld: true, proj: true},
		"list_site_audits":       {ro: true, proj: true},
		"delete_site_audit":      {destructive: true, proj: true},
		"get_audit_status":       {proj: true},
		"get_audit_issues":       {ro: true, proj: true},
		"get_audit_pages":        {ro: true, proj: true},
		"get_audit_lighthouse":   {ro: true, proj: true},
	}
	for name, w := range wantLoop1Ann {
		def, ok := byName[name]
		if !ok {
			t.Errorf("Loop 1 baseline tool %q is missing", name)
			continue
		}
		wantA := ToolAnnotations{ReadOnlyHint: w.ro, DestructiveHint: w.destructive, OpenWorldHint: w.openWorld}
		if def.Annotations == nil || *def.Annotations != wantA {
			t.Errorf("%s: annotations = %+v, want %+v", name, def.Annotations, wantA)
		}
		if def.RequiresProjectID != w.proj {
			t.Errorf("%s: RequiresProjectID = %v, want %v", name, def.RequiresProjectID, w.proj)
		}
	}
	status := findDef(t, allListed, "get_audit_status").Annotations
	del := findDef(t, allListed, "delete_site_audit").Annotations
	run := findDef(t, allListed, "run_site_audit").Annotations
	if status.ReadOnlyHint || !del.DestructiveHint || !run.OpenWorldHint {
		t.Errorf("annotations: status %+v delete %+v run %+v", status, del, run)
	}

	wantFirstPartyAnn := map[string]ToolAnnotations{
		"list_search_console_sites":                  {ReadOnlyHint: true, OpenWorldHint: true},
		"set_search_console_site":                    {IdempotentHint: true, OpenWorldHint: true},
		"get_search_console_performance":             {ReadOnlyHint: true, OpenWorldHint: true},
		"inspect_urls":                               {ReadOnlyHint: true, OpenWorldHint: true},
		"submit_indexnow_urls":                       {OpenWorldHint: true},
		"list_google_analytics_properties":           {ReadOnlyHint: true, OpenWorldHint: true},
		"set_google_analytics_property":              {DestructiveHint: true, IdempotentHint: true, OpenWorldHint: true},
		"get_google_analytics_organic_landing_pages": {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_page_performance":      {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_key_events":            {ReadOnlyHint: true, OpenWorldHint: true},
		"get_search_opportunities":                   {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_organic_overview":      {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_traffic_acquisition":   {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_measurement_health":    {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_site_search":           {ReadOnlyHint: true, OpenWorldHint: true},
		"get_google_analytics_audience_breakdown":    {ReadOnlyHint: true, OpenWorldHint: true},
	}
	for name, wantA := range wantFirstPartyAnn {
		def := byName[name]
		if def.Annotations == nil || *def.Annotations != wantA || !def.RequiresProjectID {
			t.Errorf("%s: annotations = %+v RequiresProjectID = %v, want %+v and true", name, def.Annotations, def.RequiresProjectID, wantA)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", name)
		}
	}
	// The rank_tracking tools are not first-party (they price DataForSEO SERP
	// checks), so they follow their own spec 4.4 annotation table.
	wantRankAnn := map[string]ToolAnnotations{
		"create_rank_tracker":           {},
		"get_rank_tracker":              {ReadOnlyHint: true},
		"get_rank_history":              {ReadOnlyHint: true},
		"add_rank_tracking_keywords":    {},
		"remove_rank_tracking_keywords": {DestructiveHint: true},
		"pin_rank_tracking_keywords":    {},
		"estimate_rank_tracker_cost":    {ReadOnlyHint: true},
		"run_rank_tracker":              {OpenWorldHint: true},
		"get_ranked_keywords":           {OpenWorldHint: true},
	}
	for name, wantA := range wantRankAnn {
		def := byName[name]
		if def.Annotations == nil || *def.Annotations != wantA || !def.RequiresProjectID {
			t.Errorf("%s: annotations = %+v RequiresProjectID = %v, want %+v and true", name, def.Annotations, def.RequiresProjectID, wantA)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", name)
		}
	}
	for _, name := range widgetToolNames {
		def := byName[name]
		wantA := ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false}
		if def.Annotations == nil || *def.Annotations != wantA || !def.RequiresProjectID || def.IsWrite {
			t.Errorf("%s: annotations = %+v RequiresProjectID = %v IsWrite = %v", name, def.Annotations, def.RequiresProjectID, def.IsWrite)
		}
		if !reflect.DeepEqual(def.Meta, WidgetToolMeta()) {
			t.Errorf("%s: Meta = %v, want WidgetToolMeta()", name, def.Meta)
		}
	}

	nonWidgets := reg.List(ListOptions{})
	if len(nonWidgets) != wantStandardTools {
		t.Fatalf("non-widget listing has %d tools, want exact %d", len(nonWidgets), wantStandardTools)
	}
	for _, def := range nonWidgets {
		if def.IsWidget || strings.Contains(string(def.OutputSchema), "resultId") {
			t.Errorf("%s: non-widget listing has a widget tool or a resultId schema", def.Name)
		}
	}
	excluded := []string{"list_projects", "create_project", "get_project_context"}
	sam := reg.List(ListOptions{StripProjectID: true, ExcludeNames: excluded})
	const wantSAMTools = 72
	if len(sam) != wantSAMTools {
		t.Fatalf("SAM listing has %d tools, want exact %d: %v", len(sam), wantSAMTools, defNames(sam))
	}
	for _, def := range sam {
		if slices.Contains(excluded, def.Name) {
			t.Errorf("%s: excluded tool appeared in SAM listing", def.Name)
		}
		if strings.Contains(string(def.InputSchema), "projectId") || strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: SAM schema still mentions projectId", def.Name)
		}
	}
}

// panicCanary is a tool argument value that must never reach any log record.
const panicCanary = "PANIC_ARG_CANARY_7f3e"

// panickingDef returns a tool whose handler panics at run time, as a nil
// dereference inside a real tool would.
func panickingDef(name string) ToolDefinition {
	def := fakeDef(name, "site_audit")
	def.InputSchema = ObjectSchema(map[string]any{"note": map[string]any{"type": "string"}})
	def.Handler = func(context.Context, json.RawMessage) (ToolOutput, error) {
		var m map[string]int
		m["boom"]++ // assignment to entry in nil map
		return ToolOutput{}, nil
	}
	return def
}

func TestRegistry_InvokeContainsHandlerPanic(t *testing.T) {
	var buf bytes.Buffer
	reg := mustRegistry(t, newCapturingLogger(&buf), panickingDef("explode_tool"))
	out, err := reg.Invoke(context.Background(), "explode_tool", json.RawMessage(`{"note":"`+panicCanary+`"}`))
	if err != nil {
		t.Fatalf("Invoke error = %v, want nil", err)
	}
	if code := errorCode(t, out); code != "internal_error" {
		t.Fatalf("code = %q, want internal_error", code)
	}
	const msg = "Internal error while running explode_tool."
	if got := structured(t, out)["message"]; got != msg {
		t.Fatalf("message = %q, want %q", got, msg)
	}
	if want := msg + " (code: internal_error)"; out.Text != want {
		t.Fatalf("Text = %q, want %q", out.Text, want)
	}
	logged := buf.String()
	if !strings.Contains(logged, `"msg":"mcp tool panicked"`) || !strings.Contains(logged, `"tool":"explode_tool"`) {
		t.Fatalf("panic not logged with the tool name: %s", logged)
	}
	if !strings.Contains(logged, "nil map") {
		t.Fatalf("panic value not logged: %s", logged)
	}
	if strings.Contains(logged, panicCanary) || strings.Contains(out.Text, panicCanary) {
		t.Fatalf("argument value leaked: log %s text %q", logged, out.Text)
	}
}

// countingProjectRepo is a projects.Repository with zero projects that counts
// GetByID calls. Every other method panics through the nil embedded interface,
// so an unexpected repository call fails the test loudly.
type countingProjectRepo struct {
	projects.Repository
	getByID atomic.Int64
}

func (r *countingProjectRepo) GetByID(context.Context, uuid.UUID, bool) (projects.Project, error) {
	r.getByID.Add(1)
	return projects.Project{}, fmt.Errorf("%w: project not found", domain.ErrNotFound)
}

// TestNewDefaultRegistry_UnknownProjectNotFoundAcrossGroups pins that every
// group with a project check rejects an unknown projectId with not_found
// through ProjectToolDeps.Projects alone, with no other service configured.
func TestNewDefaultRegistry_UnknownProjectNotFoundAcrossGroups(t *testing.T) {
	repo := &countingProjectRepo{}
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps: ProjectToolDeps{Projects: projects.NewService(repo)},
		Logger:          slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	unknown := uuid.NewString()
	cases := []struct {
		tool string
		args string
	}{
		{"research_project_website", fmt.Sprintf(`{"projectId":%q,"website":"https://example.com"}`, unknown)},
		{"get_keyword_metrics", fmt.Sprintf(`{"projectId":%q,"keywords":["b2b crm"]}`, unknown)},
		{"list_site_audits", fmt.Sprintf(`{"projectId":%q}`, unknown)},
		{"get_backlinks_overview", fmt.Sprintf(`{"projectId":%q,"target":"example.com"}`, unknown)},
		{"get_domain_overview", fmt.Sprintf(`{"projectId":%q,"domain":"example.com"}`, unknown)},
		{"get_search_console_performance", fmt.Sprintf(`{"projectId":%q}`, unknown)},
		{"submit_indexnow_urls", fmt.Sprintf(`{"projectId":%q,"urls":["https://example.com/a"]}`, unknown)},
		{"list_google_analytics_properties", fmt.Sprintf(`{"projectId":%q}`, unknown)},
		{"get_rank_tracker", fmt.Sprintf(`{"projectId":%q}`, unknown)},
		{"list_reports", fmt.Sprintf(`{"projectId":%q}`, unknown)},
	}
	for _, tc := range cases {
		before := repo.getByID.Load()
		out, err := reg.Invoke(mcpCallerCtx(), tc.tool, json.RawMessage(tc.args))
		if err != nil {
			t.Fatalf("%s: protocol error %v", tc.tool, err)
		}
		if code := errorCode(t, out); code != "not_found" {
			t.Errorf("%s: code = %q, want not_found (text=%q)", tc.tool, code, out.Text)
		}
		if calls := repo.getByID.Load() - before; calls < 1 {
			t.Errorf("%s: project GetByID calls = %d, want at least 1", tc.tool, calls)
		}
	}
}
