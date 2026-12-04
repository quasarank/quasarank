package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const widgetMetaSecret = "WIDGET_META_SECRET_CANARY"

// metaSourceDef is a fake WidgetSource get_serp_results tool whose output
// Meta carries projectId, a page url and an extra key that must not be kept.
func metaSourceDef() ToolDefinition {
	def := fakeDef("get_serp_results", "domain_serp")
	def.InputSchema = ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId")
	def.OutputSchema = OpenObjectSchema(map[string]any{
		"keyword":  map[string]any{"type": "string"},
		"resultId": map[string]any{"type": "string"},
	})
	def.RequiresProjectID = true
	def.WidgetSource = true
	def.Handler = func(_ context.Context, args json.RawMessage) (ToolOutput, error) {
		var in struct {
			ProjectID string `json:"projectId"`
		}
		if err := DecodeArgs(args, &in); err != nil {
			return ToolOutput{}, err
		}
		return ToolOutput{
			Text:              "SERP",
			StructuredContent: map[string]any{"keyword": "crm"},
			Meta: map[string]any{
				"projectId": in.ProjectID,
				"url":       "http://127.0.0.1:7810/projects/" + in.ProjectID + "/domain",
				"secret":    widgetMetaSecret,
			},
		}, nil
	}
	return def
}

func TestWidgetStore_MetaForwardingAndNotConnectedSnapshot(t *testing.T) {
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend+"/meta forwarding", func(t *testing.T) {
			runWidgetMetaForwardingTest(t, backend)
		})
	}

	t.Run("sqlite/not connected prompt is cached and displayable", func(t *testing.T) {
		f := newGSCToolsFixture(t, "gsc-tools-client")
		var logs bytes.Buffer
		store := NewWidgetStore(filecache.New(t.TempDir()), f.projects, newCapturingLogger(&logs))
		reg, err := NewDefaultRegistry(ToolDeps{
			ProjectToolDeps: ProjectToolDeps{Projects: f.projects},
			GSCToolDeps:     GSCToolDeps{GSC: f.gsc},
			Widgets:         store,
			Logger:          discardLogger(),
		})
		if err != nil {
			t.Fatalf("NewDefaultRegistry: %v", err)
		}
		pid := f.newProject(t, "")
		args := json.RawMessage(fmt.Sprintf(`{"projectId":%q}`, pid))
		appsCtx := WithCaller(context.Background(), CallerInfo{Source: SourceHTTP, BaseURL: "http://127.0.0.1:7810", SupportsApps: true})
		plainCtx := WithCaller(context.Background(), CallerInfo{Source: SourceHTTP, BaseURL: "http://127.0.0.1:7810"})

		plain, err := reg.Invoke(plainCtx, "get_search_console_performance", args)
		if err != nil || plain.IsError {
			t.Fatalf("plain Invoke = %+v, %v; want a non-error prompt", plain, err)
		}
		if _, has := structured(t, plain)["resultId"]; has {
			t.Errorf("plain caller got a resultId: %v", plain.StructuredContent)
		}

		out, err := reg.Invoke(appsCtx, "get_search_console_performance", args)
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		// D21: the not-connected prompt is never IsError, so Invoke remembers it.
		if out.IsError {
			t.Fatalf("not-connected prompt IsError = true (%q)", out.Text)
		}
		sc := genericMap(t, out.StructuredContent)
		rid, _ := sc["resultId"].(string)
		if _, err := uuid.Parse(rid); err != nil {
			t.Fatalf("resultId = %v, want a UUID", sc["resultId"])
		}
		delete(sc, "resultId")
		want := map[string]any{
			"ok": false, "reason": "not_connected", "connectionRequired": true,
			"connectUrl": "http://127.0.0.1:7810/projects/" + pid.String() + "/integrations",
		}
		if !reflect.DeepEqual(sc, want) {
			t.Fatalf("prompt = %v, want %v", sc, want)
		}
		// m13: the GSC tool sets no Meta url, so nothing is forwarded.
		if out.Meta != nil {
			t.Errorf("GSC output Meta = %v, want nil", out.Meta)
		}

		shown, err := reg.Invoke(appsCtx, "show_search_console_performance", json.RawMessage(fmt.Sprintf(`{"projectId":%q,"resultId":%q}`, pid, rid)))
		if err != nil || shown.IsError {
			t.Fatalf("show_search_console_performance = %+v, %v", shown, err)
		}
		if !reflect.DeepEqual(shown.StructuredContent, map[string]any{"displayed": true, "resultId": rid}) {
			t.Errorf("show structured = %v", shown.StructuredContent)
		}
		if got := sortedKeys(shown.Meta); !slices.Equal(got, []string{"projectId", "quasarankWidget"}) {
			t.Errorf("show Meta keys = %v, want [projectId quasarankWidget]", got)
		}
		widget := genericMap(t, json.RawMessage(reMarshal(t, shown.Meta["quasarankWidget"])))
		data, _ := widget["data"].(map[string]any)
		if data["reason"] != "not_connected" || data["connectionRequired"] != true || data["connectUrl"] != want["connectUrl"] {
			t.Errorf("snapshot data = %v, want the not-connected prompt", data)
		}
		if _, has := widget["meta"]; has {
			t.Errorf("snapshot keeps meta without a source url: %v", widget)
		}
	})
}

func runWidgetMetaForwardingTest(t *testing.T, backend string) {
	var (
		pool    *pgxpool.Pool
		projSvc *projects.Service
	)
	if backend == config.DBProviderSQLite {
		bundle, _ := openMCPSQLiteBundle(t)
		projSvc = projects.NewService(bundle.Projects)
	} else {
		pool = openMCPTestPool(t)
		projSvc = projects.NewService(postgres.NewProjectRepository(pool))
	}
	pidA := createMCPTestProject(t, pool, projSvc, "MCP Widget Meta A").ID.String()
	pidB := createMCPTestProject(t, pool, projSvc, "MCP Widget Meta B").ID.String()

	clock := fakeclock.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clock.Now))
	var logs bytes.Buffer
	logger := newCapturingLogger(&logs)
	store := NewWidgetStore(cache, projSvc, logger)
	reg, err := NewRegistry(RegistryOptions{Logger: logger, Widgets: store}, metaSourceDef())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ctx := context.Background()
	appsCtx := WithCaller(ctx, CallerInfo{Source: SourceHTTP, SupportsApps: true})
	plainCtx := WithCaller(ctx, CallerInfo{Source: SourceHTTP})
	args := json.RawMessage(`{"projectId":"` + pidA + `"}`)
	wantURL := "http://127.0.0.1:7810/projects/" + pidA + "/domain"

	out, err := reg.Invoke(appsCtx, "get_serp_results", args)
	if err != nil || out.IsError {
		t.Fatalf("Invoke = %+v, %v", out, err)
	}
	rid, _ := structured(t, out)["resultId"].(string)
	if _, err := uuid.Parse(rid); err != nil {
		t.Fatalf("resultId = %q, want a UUID", rid)
	}

	var snap WidgetSnapshot
	hit, err := cache.Get(WidgetCacheNamespace, widgetKey("get_serp_results", pidA, rid), WidgetCacheSchemaVersion, &snap)
	if err != nil || !hit {
		t.Fatalf("cache.Get = %v, %v", hit, err)
	}
	if !reflect.DeepEqual(snap.Meta, map[string]any{"url": wantURL}) {
		t.Errorf("snapshot Meta = %v, want only url", snap.Meta)
	}

	shown, err := store.Display(ctx, "get_serp_results", pidA, rid)
	if err != nil {
		t.Fatalf("Display: %v", err)
	}
	if got := sortedKeys(shown.Meta); !slices.Equal(got, []string{"projectId", "quasarankWidget", "url"}) {
		t.Errorf("Display Meta keys = %v, want [projectId quasarankWidget url]", got)
	}
	if shown.Meta["url"] != wantURL || shown.Meta["projectId"] != pidA {
		t.Errorf("Display Meta = %v", shown.Meta)
	}
	if raw := reMarshal(t, shown.Meta); strings.Contains(raw, widgetMetaSecret) {
		t.Errorf("Display Meta leaks the unforwarded key: %s", raw)
	}

	_, err = store.Display(ctx, "get_serp_results", pidB, rid)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project Display = %v, want domain.ErrNotFound", err)
	}
	if code := errorCode(t, MapToolError("show_serp_results", err, discardLogger())); code != "not_found" {
		t.Errorf("cross-project code = %q, want not_found", code)
	}

	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	failReg, err := NewRegistry(RegistryOptions{Logger: discardLogger(), Widgets: NewWidgetStore(filecache.New(blocker), projSvc, discardLogger())}, metaSourceDef())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	wantPlain, err := failReg.Invoke(plainCtx, "get_serp_results", args)
	if err != nil {
		t.Fatalf("plain Invoke: %v", err)
	}
	failed, err := failReg.Invoke(appsCtx, "get_serp_results", args)
	if err != nil || failed.IsError || !reflect.DeepEqual(failed, wantPlain) {
		t.Errorf("fail-open Invoke = %+v, %v; want the unmodified output %+v", failed, err, wantPlain)
	}
	if strings.Contains(logs.String(), widgetMetaSecret) {
		t.Errorf("logs leak meta values: %s", logs.String())
	}
}

func TestWidgetTools_ShowSerpAndSearchConsole(t *testing.T) {
	f := newDomainSerpToolsFixture(t, nil)
	f.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-post-200"))
	for _, id := range []string{
		"01010101-0000-0000-0000-000000000201",
		"01010101-0000-0000-0000-000000000202",
		"01010101-0000-0000-0000-000000000203",
	} {
		f.srv.Enqueue(cloneSerpTaskGetCassette(t, id))
	}
	appsCtx := WithCaller(context.Background(), CallerInfo{Source: SourceHTTP, BaseURL: projectToolsBaseURL, SupportsApps: true})
	pid := f.project.ID.String()

	out := f.invokeOK(t, appsCtx, "get_serp_results", fmt.Sprintf(
		`{"projectId":%q,"queries":[{"keyword":"b2b crm software","device":"desktop"}],"depth":10}`, pid))
	rid, _ := wireMap(t, out.StructuredContent)["resultId"].(string)
	if _, err := uuid.Parse(rid); err != nil {
		t.Fatalf("get_serp_results resultId = %q, want a UUID", rid)
	}
	wantURL := projectToolsBaseURL + "/projects/" + pid + "/domain"

	shown := f.invokeOK(t, appsCtx, "show_serp_results", fmt.Sprintf(`{"projectId":%q,"resultId":%q}`, pid, rid))
	if !reflect.DeepEqual(shown.StructuredContent, map[string]any{"displayed": true, "resultId": rid}) {
		t.Errorf("show_serp_results structured = %v", shown.StructuredContent)
	}
	if shown.WidgetResourceURI != MCPWidgetURI {
		t.Errorf("WidgetResourceURI = %q, want %q", shown.WidgetResourceURI, MCPWidgetURI)
	}
	if shown.Meta["url"] != wantURL || shown.Meta["projectId"] != pid {
		t.Errorf("show_serp_results Meta = %v, want forwarded url %s", shown.Meta, wantURL)
	}
	if got := sortedKeys(shown.Meta); !slices.Equal(got, []string{"projectId", "quasarankWidget", "url"}) {
		t.Errorf("show_serp_results Meta keys = %v", got)
	}

	for _, tc := range []struct {
		name, tool, args, code string
	}{
		{"cross-tool resultId", "show_search_console_performance", fmt.Sprintf(`{"projectId":%q,"resultId":%q}`, pid, rid), "not_found"},
		{"unknown resultId", "show_serp_results", fmt.Sprintf(`{"projectId":%q,"resultId":%q}`, pid, uuid.NewString()), "not_found"},
		{"unknown project", "show_serp_results", fmt.Sprintf(`{"projectId":%q,"resultId":%q}`, uuid.NewString(), rid), "not_found"},
		{"malformed resultId", "show_serp_results", fmt.Sprintf(`{"projectId":%q,"resultId":"nope"}`, pid), "input_validation"},
		{"missing resultId", "show_serp_results", fmt.Sprintf(`{"projectId":%q}`, pid), "input_validation"},
	} {
		if code := errorCode(t, f.invoke(t, appsCtx, tc.tool, tc.args)); code != tc.code {
			t.Errorf("%s: code = %q, want %q", tc.name, code, tc.code)
		}
	}

	all := f.reg.List(ListOptions{IncludeWidgets: true})
	for _, name := range widgetSourceNames {
		if def := findDef(t, all, name); !def.WidgetSource || def.IsWidget {
			t.Errorf("%s: WidgetSource=%v IsWidget=%v, want true/false", name, def.WidgetSource, def.IsWidget)
		}
	}
	wantAnn := ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false}
	for _, name := range widgetToolNames {
		def := findDef(t, all, name)
		if def.Group != "widgets" || !def.IsWidget || !def.RequiresProjectID || def.IsWrite || def.WidgetSource {
			t.Errorf("%s: flags = %+v", name, def)
		}
		if def.Annotations == nil || *def.Annotations != wantAnn {
			t.Errorf("%s: annotations = %+v, want %+v", name, def.Annotations, wantAnn)
		}
		if !reflect.DeepEqual(def.Meta, WidgetToolMeta()) {
			t.Errorf("%s: Meta = %v, want %v", name, def.Meta, WidgetToolMeta())
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId", name)
		}
		in := schemaObject(t, def.InputSchema)
		req, _ := in["required"].([]any)
		if !slices.Equal(req, []any{"projectId", "resultId"}) || in["additionalProperties"] != false {
			t.Errorf("%s: input schema = %v", name, in)
		}
		resolveDraft202012(t, name+" input", def.InputSchema)
		resolveDraft202012(t, name+" output", def.OutputSchema)
	}
	if !reflect.DeepEqual(WidgetToolMeta(), map[string]any{"ui": map[string]any{"resourceUri": "ui://quasarank/research-v1.html"}}) {
		t.Errorf("WidgetToolMeta() = %v", WidgetToolMeta())
	}
	for _, def := range f.reg.List(ListOptions{}) {
		if def.IsWidget {
			t.Errorf("plain listing has widget tool %s", def.Name)
		}
	}
}
