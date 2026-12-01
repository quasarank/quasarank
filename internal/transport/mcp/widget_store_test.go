package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// openMCPTestPool takes the shared test-DB advisory lock, migrates, and opens
// a pool. LIFO cleanup closes row cleanups, then the pool, then the lock.
func openMCPTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 6)
	if err != nil {
		t.Fatalf("postgres.OpenPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// openMCPSQLiteBundle creates a fresh temp SQLite database via db.Open and registers Close cleanup.
func openMCPSQLiteBundle(t *testing.T) (*db.Bundle, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path := testutil.NewTempSQLitePath(t)
	cfg := config.DefaultConfig()
	cfg.DataDir = filepath.Dir(path)
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = path
	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open sqlite: %v", err)
	}
	t.Cleanup(bundle.Close)
	return bundle, path
}

// createMCPTestProject inserts a project through projects.Service and deletes
// it on cleanup when pool is non-nil (PostgreSQL shared DB).
func createMCPTestProject(t *testing.T, pool *pgxpool.Pool, svc *projects.Service, name string) projects.Project {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := svc.Create(ctx, projects.CreateProjectInput{Name: name + " " + uuid.NewString()[:8]})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if pool != nil {
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cleanCancel()
			_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, p.ID)
		})
	}
	return p
}

const widgetCanary = "WIDGET_ARG_CANARY_VALUE"

// serpSourceDef is a fake WidgetSource get_serp_results tool whose handler
// counts calls.
func serpSourceDef(calls *atomic.Int32) ToolDefinition {
	return ToolDefinition{
		Name:        "get_serp_results",
		Title:       "Get SERP Results",
		Description: "Fake widget source for widget store tests.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"keyword":   map[string]any{"type": "string"},
		}, "projectId", "keyword"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"keyword":  map[string]any{"type": "string"},
			"resultId": map[string]any{"type": "string"},
		}),
		Group:             "domain_serp",
		RequiresProjectID: true,
		IsWrite:           true,
		WidgetSource:      true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(_ context.Context, args json.RawMessage) (ToolOutput, error) {
			calls.Add(1)
			var in struct {
				ProjectID string `json:"projectId"`
				Keyword   string `json:"keyword"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{
				Text: "SERP for " + in.Keyword,
				StructuredContent: map[string]any{
					"keyword": in.Keyword,
					"volume":  json.Number("9007199254740993"),
					"items":   []any{map[string]any{"rank": 1, "url": "https://example.com/"}},
				},
				Meta: map[string]any{"projectId": in.ProjectID},
			}, nil
		},
	}
}

// rawJSON marshals v without a generic round trip, so json.Number and
// json.RawMessage values keep their exact digits.
func rawJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return string(raw)
}

func widgetKey(tool, pid, rid string) string { return tool + ":" + pid + ":" + rid }

func TestWidgetStore_RememberDisplayAndFailOpen(t *testing.T) {
	if WidgetCacheNamespace != "mcp-widget" || WidgetCacheSchemaVersion != 1 || WidgetSnapshotTTL != time.Hour {
		t.Fatalf("widget cache constants drifted")
	}
	if !reflect.DeepEqual(WidgetShowTools, map[string]string{
		"get_serp_results":               "show_serp_results",
		"get_search_console_performance": "show_search_console_performance",
	}) {
		t.Fatalf("WidgetShowTools = %v", WidgetShowTools)
	}

	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			runWidgetStoreRememberDisplayTest(t, backend)
		})
	}
}

func runWidgetStoreRememberDisplayTest(t *testing.T, backend string) {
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
	projA := createMCPTestProject(t, pool, projSvc, "MCP Widget A")
	projB := createMCPTestProject(t, pool, projSvc, "MCP Widget B")
	pidA, pidB := projA.ID.String(), projB.ID.String()

	clock := fakeclock.New(time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clock.Now))
	var logBuf bytes.Buffer
	logger := newCapturingLogger(&logBuf)
	store := NewWidgetStore(cache, projSvc, logger)
	var calls atomic.Int32
	reg, err := NewRegistry(RegistryOptions{Logger: logger, Widgets: store}, serpSourceDef(&calls))
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ctx := context.Background()
	appsCtx := WithCaller(ctx, CallerInfo{Source: SourceHTTP, SupportsApps: true})
	plainCtx := WithCaller(ctx, CallerInfo{Source: SourceHTTP, SupportsApps: false})
	argsA := json.RawMessage(`{"projectId":"` + pidA + `","keyword":"` + widgetCanary + `"}`)

	t.Run("no apps support means no snapshot", func(t *testing.T) {
		out, err := reg.Invoke(plainCtx, "get_serp_results", argsA)
		if err != nil || out.IsError {
			t.Fatalf("Invoke = %+v, %v", out, err)
		}
		if _, has := structured(t, out)["resultId"]; has {
			t.Errorf("structured content has resultId without apps support")
		}
		if out.Text != "SERP for "+widgetCanary {
			t.Errorf("Text = %q, want unchanged handler text", out.Text)
		}
		if _, err := os.Stat(filepath.Dir(cache.PathFor(WidgetCacheNamespace, "x"))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("widget namespace exists after a non-apps call (stat err %v)", err)
		}
	})

	var ridA string
	t.Run("apps support stores a snapshot and advertises resultId", func(t *testing.T) {
		out, err := reg.Invoke(appsCtx, "get_serp_results", argsA)
		if err != nil || out.IsError {
			t.Fatalf("Invoke = %+v, %v", out, err)
		}
		sc := structured(t, out)
		ridA, _ = sc["resultId"].(string)
		if _, err := uuid.Parse(ridA); err != nil {
			t.Fatalf("resultId = %q, want a UUID", ridA)
		}
		if sc["keyword"] != widgetCanary {
			t.Errorf("structured keyword = %v, want preserved", sc["keyword"])
		}
		wantText := "SERP for " + widgetCanary + "\nresultId: " + ridA +
			" (optional: pass it to show_serp_results for an interactive view; valid for one hour)"
		if out.Text != wantText {
			t.Errorf("Text = %q\nwant  %q", out.Text, wantText)
		}
		if out.Meta["projectId"] != pidA {
			t.Errorf("Meta = %v, want handler meta preserved", out.Meta)
		}
		if g := rawJSON(t, out.StructuredContent); !strings.Contains(g, `"volume":9007199254740993`) {
			t.Errorf("structured content lost integer precision: %s", g)
		}

		var snap WidgetSnapshot
		hit, err := cache.Get(WidgetCacheNamespace, widgetKey("get_serp_results", pidA, ridA), WidgetCacheSchemaVersion, &snap)
		if err != nil || !hit {
			t.Fatalf("cache.Get = %v, %v; want stored snapshot", hit, err)
		}
		if snap.Context.Tool != "get_serp_results" || string(snap.Context.Arguments) != string(argsA) {
			t.Errorf("snapshot context = %s / %s", snap.Context.Tool, snap.Context.Arguments)
		}
		if snap.Text != "SERP for "+widgetCanary {
			t.Errorf("snapshot text = %q, want handler text", snap.Text)
		}
		data, _ := snap.Data.(map[string]any)
		if data["resultId"] != ridA || data["keyword"] != widgetCanary {
			t.Errorf("snapshot data = %v, want structured content plus resultId", snap.Data)
		}
	})

	t.Run("display hit never calls the handler", func(t *testing.T) {
		before := calls.Load()
		out, err := store.Display(ctx, "get_serp_results", pidA, ridA)
		if err != nil {
			t.Fatalf("Display: %v", err)
		}
		if calls.Load() != before {
			t.Errorf("handler called %d times during Display, want 0", calls.Load()-before)
		}
		if out.Text != "Showing the saved Quasarank results." || out.IsError {
			t.Errorf("Display text = %q (IsError %v)", out.Text, out.IsError)
		}
		if !reflect.DeepEqual(out.StructuredContent, map[string]any{"displayed": true, "resultId": ridA}) {
			t.Errorf("Display structured = %v", out.StructuredContent)
		}
		if out.WidgetResourceURI != MCPWidgetURI {
			t.Errorf("WidgetResourceURI = %q, want %q", out.WidgetResourceURI, MCPWidgetURI)
		}
		if out.Meta["projectId"] != pidA {
			t.Errorf("Display Meta projectId = %v, want %s", out.Meta["projectId"], pidA)
		}
		widget, ok := out.Meta["quasarankWidget"]
		if !ok {
			t.Fatalf("Display Meta = %v, want quasarankWidget", out.Meta)
		}
		if _, stale := out.Meta["open"+"SeoWidget"]; stale {
			t.Fatalf("Display Meta must not contain retired widget key: %v", out.Meta)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(reMarshal(t, widget)), &got); err != nil {
			t.Fatalf("decode quasarankWidget: %v", err)
		}
		gotCtx, _ := got["context"].(map[string]any)
		gotData, _ := got["data"].(map[string]any)
		if gotCtx["tool"] != "get_serp_results" || gotData["resultId"] != ridA || got["text"] != "SERP for "+widgetCanary {
			t.Errorf("quasarankWidget = %v", got)
		}
		if raw := rawJSON(t, widget); !strings.Contains(raw, `"volume":9007199254740993`) {
			t.Errorf("quasarankWidget lost integer precision: %s", raw)
		}
		args, _ := gotCtx["arguments"].(map[string]any)
		if args["projectId"] != pidA || args["keyword"] != widgetCanary {
			t.Errorf("quasarankWidget arguments = %v", gotCtx["arguments"])
		}
	})

	missText := "domain: not found: This saved result is unavailable or expired. Run get_serp_results for this project again, then show its new resultId. Displaying results never runs research automatically."
	t.Run("display fails closed across projects, tools, and ids", func(t *testing.T) {
		before := calls.Load()
		for _, tc := range []struct {
			name, tool, pid, rid string
			wantMiss             bool
		}{
			{"other project", "get_serp_results", pidB, ridA, true},
			{"other tool", "get_search_console_performance", pidA, ridA, false},
			{"unknown result", "get_serp_results", pidA, uuid.NewString(), true},
			{"empty result", "get_serp_results", pidA, "", true},
			{"unparseable project", "get_serp_results", "not-a-uuid", ridA, false},
			{"empty project", "get_serp_results", "", ridA, false},
			{"missing project", "get_serp_results", uuid.NewString(), ridA, false},
		} {
			out, err := store.Display(ctx, tc.tool, tc.pid, tc.rid)
			if !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: Display = %+v, %v; want domain.ErrNotFound", tc.name, out, err)
				continue
			}
			if tc.wantMiss && err.Error() != missText {
				t.Errorf("%s: error = %q\nwant  %q", tc.name, err.Error(), missText)
			}
			if code := errorCode(t, MapToolError("show_serp_results", err, discardLogger())); code != "not_found" {
				t.Errorf("%s: mapped code = %q, want not_found", tc.name, code)
			}
			if out.Meta != nil || out.StructuredContent != nil {
				t.Errorf("%s: failed Display leaked output %+v", tc.name, out)
			}
		}
		if calls.Load() != before {
			t.Errorf("handler called during failed Displays")
		}
		gscMiss := "domain: not found: This saved result is unavailable or expired. Run get_search_console_performance for this project again, then show its new resultId. Displaying results never runs research automatically."
		if _, err := store.Display(ctx, "get_search_console_performance", pidA, ridA); err == nil || err.Error() != gscMiss {
			t.Errorf("other tool miss = %v, want %q", err, gscMiss)
		}
	})

	t.Run("upper-case project id addresses the same snapshot", func(t *testing.T) {
		if _, err := store.Display(ctx, "get_serp_results", strings.ToUpper(pidA), ridA); err != nil {
			t.Errorf("Display with upper-case project id: %v", err)
		}
	})

	t.Run("archived project fails closed", func(t *testing.T) {
		argsB := json.RawMessage(`{"projectId":"` + pidB + `","keyword":"b"}`)
		out, err := reg.Invoke(appsCtx, "get_serp_results", argsB)
		if err != nil || out.IsError {
			t.Fatalf("Invoke B = %+v, %v", out, err)
		}
		ridB, _ := structured(t, out)["resultId"].(string)
		if _, err := store.Display(ctx, "get_serp_results", pidB, ridB); err != nil {
			t.Fatalf("Display B before archive: %v", err)
		}
		if _, err := projSvc.Archive(ctx, projB.ID); err != nil {
			t.Fatalf("Archive B: %v", err)
		}
		if _, err := store.Display(ctx, "get_serp_results", pidB, ridB); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("Display archived project = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("snapshot expires after one hour", func(t *testing.T) {
		clock.Advance(59 * time.Minute)
		if _, err := store.Display(ctx, "get_serp_results", pidA, ridA); err != nil {
			t.Fatalf("Display at 59m: %v", err)
		}
		clock.Advance(time.Minute + time.Second)
		_, err := store.Display(ctx, "get_serp_results", pidA, ridA)
		if !errors.Is(err, domain.ErrNotFound) || err.Error() != missText {
			t.Errorf("Display after 1h = %v, want miss", err)
		}
	})

	t.Run("remember passes through outputs it cannot snapshot", func(t *testing.T) {
		base := ToolOutput{Text: "t", StructuredContent: map[string]any{"a": 1}, Meta: map[string]any{"m": 1}}
		for _, tc := range []struct {
			name string
			tool string
			args string
			out  ToolOutput
		}{
			{"missing projectId", "get_serp_results", `{"keyword":"x"}`, base},
			{"non-string projectId", "get_serp_results", `{"projectId":7}`, base},
			{"case-variant projectId", "get_serp_results", `{"projectid":"` + pidA + `"}`, base},
			{"unparseable projectId", "get_serp_results", `{"projectId":"nope"}`, base},
			{"malformed args", "get_serp_results", `{`, base},
			{"error output", "get_serp_results", string(argsA), ToolOutput{Text: "e", StructuredContent: map[string]any{"code": "x"}, IsError: true}},
			{"nil structured content", "get_serp_results", string(argsA), ToolOutput{Text: "t"}},
			{"non-object structured content", "get_serp_results", string(argsA), ToolOutput{Text: "t", StructuredContent: []any{1, 2}}},
			{"tool without show tool", "get_other", string(argsA), base},
		} {
			got := store.Remember(appsCtx, tc.tool, json.RawMessage(tc.args), tc.out)
			if !reflect.DeepEqual(got, tc.out) {
				t.Errorf("%s: Remember = %+v, want unchanged %+v", tc.name, got, tc.out)
			}
		}
	})

	t.Run("nil store is inert", func(t *testing.T) {
		var nilStore *WidgetStore
		base := ToolOutput{Text: "t", StructuredContent: map[string]any{"a": 1}}
		if got := nilStore.Remember(ctx, "get_serp_results", argsA, base); !reflect.DeepEqual(got, base) {
			t.Errorf("nil Remember = %+v", got)
		}
		if _, err := nilStore.Display(ctx, "get_serp_results", pidA, ridA); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("nil Display = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("cache write failure fails open", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		var failBuf bytes.Buffer
		failLogger := newCapturingLogger(&failBuf)
		failStore := NewWidgetStore(filecache.New(blocker), projSvc, failLogger)
		failReg, err := NewRegistry(RegistryOptions{Logger: failLogger, Widgets: failStore}, serpSourceDef(&calls))
		if err != nil {
			t.Fatalf("NewRegistry: %v", err)
		}
		plain, err := failReg.Invoke(plainCtx, "get_serp_results", argsA)
		if err != nil {
			t.Fatalf("plain Invoke: %v", err)
		}
		out, err := failReg.Invoke(appsCtx, "get_serp_results", argsA)
		if err != nil || out.IsError {
			t.Fatalf("Invoke = %+v, %v", out, err)
		}
		if !reflect.DeepEqual(out, plain) {
			t.Errorf("fail-open output = %+v, want the unmodified output %+v", out, plain)
		}
		if strings.Contains(out.Text, "resultId") {
			t.Errorf("fail-open text advertises a resultId: %q", out.Text)
		}
		logs := failBuf.String()
		if !strings.Contains(logs, `"msg":"mcp widget snapshot not stored"`) ||
			!strings.Contains(logs, `"level":"WARN"`) || !strings.Contains(logs, `"tool":"get_serp_results"`) {
			t.Errorf("logs = %s, want one warning naming the tool", logs)
		}
		if strings.Count(logs, "\n") != 1 {
			t.Errorf("logs = %s, want exactly one record", logs)
		}
		for _, leak := range []string{widgetCanary, pidA, blocker} {
			if strings.Contains(logs, leak) {
				t.Errorf("logs leak %q: %s", leak, logs)
			}
		}
	})

	t.Run("concurrent remembers get distinct snapshots", func(t *testing.T) {
		clock.Set(time.Now().UTC())
		var wg sync.WaitGroup
		ids := make([]string, 8)
		for i := range ids {
			wg.Go(func() {
				out, err := reg.Invoke(appsCtx, "get_serp_results", argsA)
				if err == nil {
					ids[i], _ = out.StructuredContent.(map[string]any)["resultId"].(string)
				}
			})
		}
		wg.Wait()
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || seen[id] {
				t.Fatalf("resultIds = %v, want 8 distinct ids", ids)
			}
			seen[id] = true
			if _, err := store.Display(ctx, "get_serp_results", pidA, id); err != nil {
				t.Errorf("Display %s: %v", id, err)
			}
		}
	})

	if strings.Contains(logBuf.String(), widgetCanary) {
		t.Errorf("logs leak argument values: %s", logBuf.String())
	}
}
