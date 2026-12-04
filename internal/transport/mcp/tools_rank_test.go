package mcptransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	"github.com/quasarank/quasarank/internal/testutil/mcptest"
)

const (
	rankToolsLogin    = "rank-mcp@example.com"
	rankToolsPassword = "rank-mcp-secret-pw-31d7"
	rankToolsProbe    = "/v3/serp/google/organic/live/advanced"
	rankToolsRanked   = "/v3/dataforseo_labs/google/ranked_keywords/live"
)

// rankToolNames lists the 8 rank_tracking tools in RankTools catalog order.
var rankToolNames = []string{
	"create_rank_tracker",
	"get_rank_tracker",
	"get_rank_history",
	"add_rank_tracking_keywords",
	"remove_rank_tracking_keywords",
	"pin_rank_tracking_keywords",
	"estimate_rank_tracker_cost",
	"run_rank_tracker",
}

// rankToolsFixture wires the rank_tracking and domain_serp groups through
// NewDefaultRegistry over a temporary SQLite database, the real rank,
// keywords and domain intelligence services, and a loopback DataForSEO fake.
// The jobs engine is never started, so a triggered run stays pending and no
// rank check reaches the vendor.
type rankToolsFixture struct {
	ctx      context.Context
	clk      *fakeclock.Clock
	bundle   *db.Bundle
	projects *projects.Service
	rank     rank.Service
	jobsRepo *jobs.Repository
	vendor   *dummyvendor.Server
	reg      *Registry
}

func newRankToolsFixture(t *testing.T) *rankToolsFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	bundle, _ := openMCPSQLiteBundle(t)
	clk := fakeclock.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	vendor := dummyvendor.New(t)
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	settings := domainSerpStaticSettings{settings: external.RuntimeSettings{
		DataForSEOLogin:    rankToolsLogin,
		DataForSEOPassword: rankToolsPassword,
		DataForSEOBaseURL:  vendor.URL(),
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      10.00,
	}}
	guard := external.NewBudgetGuard(bundle.SpendLedger, settings, external.WithBudgetClock(clk.Now))
	dfs := external.NewDataForSEOClient(settings, guard, cache,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(netguard.WithTimeout(15*time.Second))),
		external.WithSandboxBaseURL(vendor.URL()),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	)
	discard := slog.New(slog.DiscardHandler)
	projSvc := projects.NewService(bundle.Projects)
	jobsRepo := jobs.NewRepository(bundle.Jobs)
	engine := jobs.NewEngine(bundle.Jobs, nil, jobs.EngineConfig{Clock: clk.Now})
	if err := engine.Register(rank.NewRankCheckJob(rank.JobOptions{
		Repo: bundle.RankRepo, SERP: dfs, Budget: guard, Clock: clk.Now, Sleep: clk.Sleep, Logger: discard,
	})); err != nil {
		t.Fatalf("register rank_check: %v", err)
	}
	locations := keywords.NewLocationCatalog(dfs, cache)
	kwSvc := keywords.NewService(keywords.ServiceOptions{
		Repo: bundle.KeywordsRepo, Projects: projSvc, Cache: cache, DataForSEO: dfs, BudgetGuard: guard,
		Locations: locations, Clock: clk.Now, Sleep: clk.Sleep, Logger: discard,
	})
	diSvc := domainintel.NewService(domainintel.ServiceOptions{
		DFS: dfs, BudgetGuard: guard, Cache: cache, Projects: projSvc, Keywords: kwSvc,
		Locations: locations, Logger: discard, Now: clk.Now,
	})
	rankSvc := rank.NewService(rank.ServiceOptions{
		Repo:         bundle.RankRepo,
		Projects:     projSvc,
		MetricsCache: bundle.KeywordsRepo,
		Metrics:      kwSvc,
		SERP:         dfs,
		Budget:       guard,
		Jobs:         engine,
		Schedules:    jobsRepo,
		Clock:        clk.Now,
		RandIntn:     func(int) int { return 0 },
		Logger:       discard,
	})
	reg, err := NewDefaultRegistry(ToolDeps{
		ProjectToolDeps:    ProjectToolDeps{Projects: projSvc},
		DomainSerpToolDeps: DomainSerpToolDeps{DomainIntel: diSvc, Locations: locations},
		RankToolDeps:       RankToolDeps{Rank: rankSvc},
		Logger:             discard,
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	return &rankToolsFixture{
		ctx: ctx, clk: clk, bundle: bundle, projects: projSvc, rank: rankSvc,
		jobsRepo: jobsRepo, vendor: vendor, reg: reg,
	}
}

func (f *rankToolsFixture) newProject(t *testing.T, name string) uuid.UUID {
	t.Helper()
	dom, country, lang, loc := "example.com", "US", "en", 2840
	p, err := f.projects.Create(f.ctx, projects.CreateProjectInput{
		Name: name + " " + uuid.NewString()[:8], Domain: &dom, DefaultCountry: &country, LocationCode: &loc, DefaultLanguage: &lang,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return p.ID
}

func (f *rankToolsFixture) invoke(t *testing.T, tool string, args map[string]any) ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	out, err := f.reg.Invoke(f.ctx, tool, raw)
	if err != nil {
		t.Fatalf("Invoke(%s): %v", tool, err)
	}
	return out
}

// ok invokes tool, requires a non-error result and returns its structured content.
func (f *rankToolsFixture) ok(t *testing.T, tool string, args map[string]any) map[string]any {
	t.Helper()
	out := f.invoke(t, tool, args)
	if out.IsError {
		t.Fatalf("%s(%v) IsError: %s", tool, args, out.Text)
	}
	return genericMap(t, out.StructuredContent)
}

// wantToolError invokes tool and requires an IsError result with code.
func (f *rankToolsFixture) wantToolError(t *testing.T, tool string, args map[string]any, code string) map[string]any {
	t.Helper()
	out := f.invoke(t, tool, args)
	if !out.IsError {
		t.Fatalf("%s(%v) succeeded, want %s: %v", tool, args, code, out.StructuredContent)
	}
	sc := genericMap(t, out.StructuredContent)
	if sc["code"] != code {
		t.Fatalf("%s(%v) code = %v, want %s (message %v)", tool, args, sc["code"], code, sc["message"])
	}
	return sc
}

// createTracker creates a tracker over MCP and returns its id.
func (f *rankToolsFixture) createTracker(t *testing.T, pid uuid.UUID, extra map[string]any) string {
	t.Helper()
	args := map[string]any{"projectId": pid.String()}
	for k, v := range extra {
		args[k] = v
	}
	tracker := objectAt(t, "tracker", f.ok(t, "create_rank_tracker", args)["tracker"])
	id, _ := tracker["id"].(string)
	if id == "" {
		t.Fatalf("create_rank_tracker returned no tracker.id: %v", tracker)
	}
	return id
}

// addKeywords adds keywords over MCP and returns the added ids.
func (f *rankToolsFixture) addKeywords(t *testing.T, pid uuid.UUID, tid string, ceiling int, kws ...string) []string {
	t.Helper()
	args := map[string]any{"projectId": pid.String(), "trackerId": tid, "keywords": kws}
	if ceiling > 0 {
		args["maxEstimatedScheduledCheckCredits"] = ceiling
	}
	ids := arrayAt(t, "addedIds", f.ok(t, "add_rank_tracking_keywords", args)["addedIds"])
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.(string)
	}
	return out
}

// seedFinishedRun stores a completed run of the tracker with one snapshot per
// (keyword, device), at position base+i for the i-th keyword.
func (f *rankToolsFixture) seedFinishedRun(t *testing.T, pid uuid.UUID, tid string, base int) uuid.UUID {
	t.Helper()
	cid := uuid.MustParse(tid)
	cfg, err := f.bundle.RankRepo.GetConfig(f.ctx, pid, cid)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	kws, err := f.bundle.RankRepo.ListKeywords(f.ctx, cid)
	if err != nil {
		t.Fatalf("ListKeywords: %v", err)
	}
	f.clk.Advance(time.Minute)
	started := f.clk.Now().UTC()
	run, err := f.bundle.RankRepo.TryCreateRun(f.ctx, rank.Run{
		ConfigID: cid, ProjectID: pid, Trigger: rank.TriggerManual, Status: rank.RunRunning,
		KeywordsTotal: len(kws), StartedAt: started,
	})
	if err != nil {
		t.Fatalf("TryCreateRun: %v", err)
	}
	var snaps []rank.Snapshot
	for i, k := range kws {
		for _, dev := range rank.DevicesFor(cfg.Devices) {
			pos := base + i
			u := fmt.Sprintf("https://example.com/page-%d", i)
			snaps = append(snaps, rank.Snapshot{
				ID: uuid.New(), RunID: run.ID, ConfigID: cid, ProjectID: pid, KeywordID: k.ID, Keyword: k.Keyword,
				Device: dev, Position: &pos, URL: &u, SERPFeatures: []string{}, CheckedAt: started.Add(time.Second),
			})
		}
	}
	if _, err := f.bundle.RankRepo.InsertSnapshots(f.ctx, snaps); err != nil {
		t.Fatalf("InsertSnapshots: %v", err)
	}
	done := started.Add(2 * time.Second)
	checked := len(kws)
	if _, err := f.bundle.RankRepo.TransitionRun(f.ctx, run.ID, rank.RunUpdate{
		Status: rank.RunCompleted, KeywordsChecked: &checked, CompletedAt: &done,
	}); err != nil {
		t.Fatalf("TransitionRun: %v", err)
	}
	f.clk.Advance(time.Minute)
	return run.ID
}

func (f *rankToolsFixture) jobCount(t *testing.T, pid uuid.UUID) int {
	t.Helper()
	_, total, err := f.jobsRepo.ListJobs(f.ctx, jobs.ListJobsFilter{ProjectID: &pid})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	return total
}

func (f *rankToolsFixture) requireVendorCalls(t *testing.T, want int) {
	t.Helper()
	if got := len(f.vendor.Calls()); got != want {
		t.Fatalf("vendor calls = %d, want %d: %+v", got, want, f.vendor.Calls())
	}
}

func numberedKeywords(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s %02d", prefix, i)
	}
	return out
}

func schemaProp(t *testing.T, def ToolDefinition, path ...string) map[string]any {
	t.Helper()
	props, _ := inputProps(t, def)
	node := objectAt(t, def.Name+"."+path[0], props[path[0]])
	for _, p := range path[1:] {
		inner := objectAt(t, def.Name+" properties", node["properties"])
		node = objectAt(t, def.Name+"."+p, inner[p])
	}
	return node
}

func wantBounds(t *testing.T, label string, node map[string]any, minKey string, minV any, maxKey string, maxV any) {
	t.Helper()
	if minKey != "" && node[minKey] != minV {
		t.Errorf("%s: %s = %v, want %v (%v)", label, minKey, node[minKey], minV, node)
	}
	if maxKey != "" && node[maxKey] != maxV {
		t.Errorf("%s: %s = %v, want %v (%v)", label, maxKey, node[maxKey], maxV, node)
	}
}

// ---------------------------------------------------------------------------
// Tests.

func TestMCPRank_EightToolsMetadataAndSchemas(t *testing.T) {
	slice := RankTools(RankToolDeps{}, nil)
	if got := defNames(slice); !slices.Equal(got, rankToolNames) {
		t.Fatalf("RankTools order = %v, want %v", got, rankToolNames)
	}
	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	group := reg.List(ListOptions{Groups: []string{"rank_tracking"}, IncludeWidgets: true})
	sorted := slices.Clone(rankToolNames)
	slices.Sort(sorted)
	if got := defNames(group); !slices.Equal(got, sorted) {
		t.Fatalf("rank_tracking group = %v, want exactly %v", got, sorted)
	}

	type spec struct{ proj, write, ro, d, ow bool }
	specs := map[string]spec{
		"create_rank_tracker":           {proj: true, write: true},
		"get_rank_tracker":              {proj: true, ro: true},
		"get_rank_history":              {proj: true, ro: true},
		"add_rank_tracking_keywords":    {proj: true, write: true},
		"remove_rank_tracking_keywords": {proj: true, write: true, d: true},
		"pin_rank_tracking_keywords":    {proj: true, write: true},
		"estimate_rank_tracker_cost":    {proj: true, ro: true},
		"run_rank_tracker":              {proj: true, write: true, ow: true},
	}
	samGroup := reg.List(ListOptions{Groups: []string{"rank_tracking"}, StripProjectID: true})
	for _, def := range group {
		want := specs[def.Name]
		if def.Group != "rank_tracking" || def.RequiresProjectID != want.proj || def.IsWrite != want.write || def.IsWidget || def.WidgetSource {
			t.Errorf("%s: flags = {Group:%s Proj:%v W:%v Widget:%v Source:%v}, want {rank_tracking %v %v false false}",
				def.Name, def.Group, def.RequiresProjectID, def.IsWrite, def.IsWidget, def.WidgetSource, want.proj, want.write)
		}
		wantAnn := ToolAnnotations{ReadOnlyHint: want.ro, DestructiveHint: want.d, OpenWorldHint: want.ow}
		if def.Annotations == nil || *def.Annotations != wantAnn {
			t.Errorf("%s: annotations = %+v, want %+v", def.Name, def.Annotations, wantAnn)
		}
		if strings.TrimSpace(def.Title) == "" || strings.TrimSpace(def.Description) == "" {
			t.Errorf("%s: title or description is empty", def.Name)
		}
		if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
			t.Errorf("%s: %v", def.Name, err)
		}
		if strings.Contains(string(def.OutputSchema), "projectId") {
			t.Errorf("%s: output schema mentions projectId: %s", def.Name, def.OutputSchema)
		}
		resolveDraft202012(t, def.Name+" input", def.InputSchema)
		resolveDraft202012(t, def.Name+" output", def.OutputSchema)
		in := schemaObject(t, def.InputSchema)
		if in["additionalProperties"] != false {
			t.Errorf("%s: input additionalProperties = %v, want false", def.Name, in["additionalProperties"])
		}
		assertNoSnakeCaseKeys(t, def.Name+" input", in["properties"])
		assertNoSnakeCaseKeys(t, def.Name+" output", schemaObject(t, def.OutputSchema)["properties"])
		if !slices.Contains(anyStrings(in["required"]), "projectId") {
			t.Errorf("%s: projectId is not required", def.Name)
		}
		sam := findDef(t, samGroup, def.Name)
		if strings.Contains(string(sam.InputSchema), "projectId") {
			t.Errorf("%s: SAM input schema still mentions projectId", def.Name)
		}
	}

	byName := func(name string) ToolDefinition { return findDef(t, group, name) }
	create := byName("create_rank_tracker")
	depth := schemaProp(t, create, "serpDepth")
	wantBounds(t, "serpDepth", depth, "minimum", float64(10), "maximum", float64(100))
	if depth["multipleOf"] != float64(10) {
		t.Errorf("serpDepth multipleOf = %v, want 10", depth["multipleOf"])
	}
	wantBounds(t, "locationName", schemaProp(t, create, "locationName"), "minLength", float64(1), "maxLength", float64(200))
	if got := anyStrings(schemaProp(t, create, "devices")["enum"]); !slices.Equal(got, []string{"desktop", "mobile", "both"}) {
		t.Errorf("devices enum = %v", got)
	}
	if got := anyStrings(schemaProp(t, create, "scheduleInterval")["enum"]); !slices.Equal(got, []string{"manual", "daily", "weekly", "monthly"}) {
		t.Errorf("scheduleInterval enum = %v", got)
	}
	st := schemaProp(t, create, "scheduleTime")
	if st["additionalProperties"] != false {
		t.Errorf("scheduleTime additionalProperties = %v, want false", st["additionalProperties"])
	}
	if got := propKeys(objectAt(t, "scheduleTime.properties", st["properties"])); !slices.Equal(got, []string{"hour", "minute", "timeZone", "weekday"}) {
		t.Errorf("scheduleTime properties = %v", got)
	}
	if props, _ := inputProps(t, create); props["domain"] == nil || props["locationCode"] == nil || props["languageCode"] == nil {
		t.Errorf("create_rank_tracker lacks domain/locationCode/languageCode: %v", propKeys(props))
	}

	tracker := byName("get_rank_tracker")
	wantBounds(t, "get_rank_tracker.limit", schemaProp(t, tracker, "limit"), "minimum", float64(1), "maximum", float64(1000))
	wantBounds(t, "get_rank_tracker.offset", schemaProp(t, tracker, "offset"), "minimum", float64(0), "", nil)
	if _, req := inputProps(t, tracker); slices.Contains(anyStrings(req), "trackerId") {
		t.Errorf("get_rank_tracker: trackerId must be optional")
	}
	history := byName("get_rank_history")
	wantBounds(t, "get_rank_history.limit", schemaProp(t, history, "limit"), "minimum", float64(1), "maximum", float64(500))
	wantBounds(t, "get_rank_history.runs", schemaProp(t, history, "runs"), "minimum", float64(1), "maximum", float64(26))
	if got := anyStrings(schemaProp(t, history, "device")["enum"]); !slices.Equal(got, []string{"desktop", "mobile"}) {
		t.Errorf("get_rank_history device enum = %v", got)
	}
	wantBounds(t, "add.ceiling", schemaProp(t, byName("add_rank_tracking_keywords"), "maxEstimatedScheduledCheckCredits"), "minimum", float64(1), "", nil)
	wantBounds(t, "add.keywords", schemaProp(t, byName("add_rank_tracking_keywords"), "keywords"), "minItems", float64(1), "", nil)
	wantBounds(t, "remove.keywordIds", schemaProp(t, byName("remove_rank_tracking_keywords"), "keywordIds"), "minItems", float64(1), "", nil)
	wantBounds(t, "pin.keywordIds", schemaProp(t, byName("pin_rank_tracking_keywords"), "keywordIds"), "minItems", float64(1), "", nil)
	wantBounds(t, "estimate.additionalKeywordCount", schemaProp(t, byName("estimate_rank_tracker_cost"), "additionalKeywordCount"), "minimum", float64(0), "", nil)
	wantBounds(t, "run.maxCostCredits", schemaProp(t, byName("run_rank_tracker"), "maxCostCredits"), "minimum", float64(1), "", nil)
	for name, required := range map[string][]string{
		"get_rank_history":              {"projectId", "trackerId"},
		"add_rank_tracking_keywords":    {"projectId", "trackerId", "keywords"},
		"remove_rank_tracking_keywords": {"projectId", "trackerId", "keywordIds"},
		"pin_rank_tracking_keywords":    {"projectId", "trackerId", "keywordIds", "pinned"},
		"estimate_rank_tracker_cost":    {"projectId", "trackerId"},
		"run_rank_tracker":              {"projectId", "trackerId", "maxCostCredits"},
	} {
		_, req := inputProps(t, byName(name))
		got := anyStrings(req)
		slices.Sort(got)
		slices.Sort(required)
		if !slices.Equal(got, required) {
			t.Errorf("%s: required = %v, want %v", name, got, required)
		}
	}

	ranked := findDef(t, reg.List(ListOptions{Groups: []string{"domain_serp"}}), "get_ranked_keywords")
	wantBounds(t, "resultTypes", schemaProp(t, ranked, "resultTypes"), "minItems", float64(1), "maxItems", float64(5))
	brand := schemaProp(t, ranked, "excludeBrandTerms")
	wantBounds(t, "excludeBrandTerms", brand, "minItems", float64(1), "maxItems", float64(10))
	wantBounds(t, "excludeBrandTerms.items", objectAt(t, "items", brand["items"]), "", nil, "maxLength", float64(80))
	wantBounds(t, "maxRank", schemaProp(t, ranked, "maxRank"), "minimum", float64(1), "maximum", float64(100))
	wantBounds(t, "minSearchVolume", schemaProp(t, ranked, "minSearchVolume"), "minimum", float64(0), "", nil)
	wantBounds(t, "ranked.limit", schemaProp(t, ranked, "limit"), "minimum", float64(1), "maximum", float64(100))
	wantBounds(t, "ranked.offset", schemaProp(t, ranked, "offset"), "minimum", float64(0), "maximum", float64(1000))
	if got := schemaProp(t, ranked, "market")["pattern"]; got != "^[A-Za-z]{2}$" {
		t.Errorf("market pattern = %v", got)
	}
	if got := anyStrings(schemaProp(t, ranked, "sortBy")["enum"]); !slices.Equal(got, []string{"rank", "search_volume", "traffic_estimate", "cpc"}) {
		t.Errorf("sortBy enum = %v", got)
	}
	if _, req := inputProps(t, ranked); !slices.Equal(anyStrings(req), []string{"projectId", "target"}) {
		t.Errorf("get_ranked_keywords required = %v", req)
	}
	if strings.Contains(string(ranked.OutputSchema), "projectId") {
		t.Errorf("get_ranked_keywords output schema mentions projectId")
	}
}

func TestMCPRank_CreateDefaultsAndScheduleTimeCasing(t *testing.T) {
	f := newRankToolsFixture(t)
	pid := f.newProject(t, "Rank create")

	sc := f.ok(t, "create_rank_tracker", map[string]any{"projectId": pid.String()})
	tracker := objectAt(t, "tracker", sc["tracker"])
	if tracker["domain"] != "example.com" || tracker["devices"] != "mobile" || tracker["serpDepth"] != float64(40) ||
		tracker["scheduleInterval"] != "manual" || tracker["countryCode"] != "US" || tracker["locationCode"] != float64(2840) ||
		tracker["languageCode"] != "en" || tracker["isActive"] != true {
		t.Fatalf("MCP defaults tracker = %v", tracker)
	}
	if tracker["locationName"] != nil || tracker["cronExpr"] != nil {
		t.Fatalf("manual tracker has a location or cron: %v", tracker)
	}
	for _, key := range []string{"projectId", "project_id", "schedule_id"} {
		if _, ok := tracker[key]; ok {
			t.Errorf("tracker carries %s", key)
		}
	}

	weekly := f.ok(t, "create_rank_tracker", map[string]any{
		"projectId": pid.String(), "domain": "docs.example.com", "scheduleInterval": "weekly",
		"scheduleTime": map[string]any{"hour": 6, "minute": 0, "weekday": 1, "timeZone": "Europe/Berlin"},
	})
	wt := objectAt(t, "tracker", weekly["tracker"])
	if wt["scheduleTimezone"] != "Europe/Berlin" || wt["scheduleInterval"] != "weekly" || wt["cronExpr"] != "0 6 * * 1" {
		t.Fatalf("weekly tracker = %v", wt)
	}
	if wt["nextCheckAt"] == nil {
		t.Fatalf("weekly tracker has no nextCheckAt: %v", wt)
	}

	f.wantToolError(t, "create_rank_tracker", map[string]any{
		"projectId": pid.String(), "domain": "app.example.com",
		"scheduleTime": map[string]any{"hour": 6, "minute": 0},
	}, "validation_error")
	f.wantToolError(t, "create_rank_tracker", map[string]any{
		"projectId": pid.String(), "domain": "app.example.com", "scheduleInterval": "manual",
		"scheduleTime": map[string]any{"hour": 6, "minute": 0, "timeZone": "UTC"},
	}, "validation_error")
	f.wantToolError(t, "create_rank_tracker", map[string]any{
		"projectId": pid.String(), "domain": "app.example.com", "serpDepth": 25,
	}, "input_validation")
	f.wantToolError(t, "create_rank_tracker", map[string]any{
		"projectId": pid.String(), "scheduleTime": map[string]any{"hour": 6, "minute": 0, "timezone": "UTC"},
	}, "input_validation")
	f.wantToolError(t, "create_rank_tracker", map[string]any{"projectId": uuid.NewString()}, "not_found")
	f.requireVendorCalls(t, 0)
}

func TestMCPRank_TrackerAndHistoryShapes(t *testing.T) {
	f := newRankToolsFixture(t)
	pid := f.newProject(t, "Rank shapes")

	empty := f.ok(t, "get_rank_tracker", map[string]any{"projectId": pid.String()})
	if got := propKeys(empty); !slices.Equal(got, []string{"configs"}) || len(arrayAt(t, "configs", empty["configs"])) != 0 {
		t.Fatalf("get_rank_tracker on an empty project = %v", empty)
	}

	tid := f.createTracker(t, pid, map[string]any{"devices": "both", "serpDepth": 20})
	ids := f.addKeywords(t, pid, tid, 0, "crm software", "sales pipeline", "deal desk")
	f.ok(t, "pin_rank_tracking_keywords", map[string]any{"projectId": pid.String(), "trackerId": tid, "keywordIds": []string{ids[2]}, "pinned": true})
	runID := f.seedFinishedRun(t, pid, tid, 3)

	list := f.ok(t, "get_rank_tracker", map[string]any{"projectId": pid.String()})
	configs := arrayAt(t, "configs", list["configs"])
	if len(configs) != 1 {
		t.Fatalf("configs = %v", configs)
	}
	cfg0 := objectAt(t, "configs[0]", configs[0])
	if cfg0["id"] != tid || cfg0["keywordCount"] != float64(3) || cfg0["devices"] != "both" {
		t.Fatalf("configs[0] = %v", cfg0)
	}

	one := f.invoke(t, "get_rank_tracker", map[string]any{"projectId": pid.String(), "trackerId": tid})
	if one.IsError {
		t.Fatalf("get_rank_tracker: %s", one.Text)
	}
	full := genericMap(t, one.StructuredContent)
	if got := propKeys(full); !slices.Equal(got, []string{"comparePeriod", "limit", "offset", "rows", "run", "total", "tracker"}) {
		t.Fatalf("single tracker keys = %v", got)
	}
	if full["offset"] != float64(0) || full["limit"] != float64(100) || full["total"] != float64(6) || full["comparePeriod"] != "7d" {
		t.Fatalf("single tracker paging = %v", full)
	}
	if tr := objectAt(t, "tracker", full["tracker"]); tr["id"] != tid || tr["devices"] != "both" || tr["keywordCount"] != float64(3) {
		t.Fatalf("tracker = %v", tr)
	}
	run := objectAt(t, "run", full["run"])
	if run["id"] != runID.String() || run["status"] != "completed" {
		t.Fatalf("run = %v", run)
	}
	for _, key := range []string{"isDelayed", "maybeStale", "staleReason", "keywordCount", "lastRunCompletedAt", "lastRunIncomplete", "estimatedCostUsd"} {
		if _, ok := run[key]; !ok {
			t.Errorf("run lacks %s: %v", key, run)
		}
	}
	rows := arrayAt(t, "rows", full["rows"])
	if len(rows) != 6 {
		t.Fatalf("rows = %d, want 6", len(rows))
	}
	first := objectAt(t, "rows[0]", rows[0])
	if first["keywordId"] != ids[2] || first["keyword"] != "deal desk" || first["pinned"] != true {
		t.Fatalf("first row is not the pinned keyword: %v", first)
	}
	for i, r := range rows {
		row := objectAt(t, "row", r)
		if u, _ := row["googleSerpUrl"].(string); !strings.Contains(u, "google.") || !strings.Contains(u, "q=") {
			t.Errorf("row %d googleSerpUrl = %v", i, row["googleSerpUrl"])
		}
		for _, key := range []string{"position", "previousPosition", "delta", "url", "device", "serpFeatures", "checkedAt"} {
			if _, ok := row[key]; !ok {
				t.Errorf("row %d lacks %s: %v", i, key, row)
			}
		}
	}
	if !strings.Contains(one.Text, "googleSerpUrl") {
		t.Errorf("get_rank_tracker text lacks the verification hint: %s", one.Text)
	}
	if hint, table := strings.Index(one.Text, "googleSerpUrl"), strings.Index(one.Text, "deal desk"); hint < 0 || table < 0 || hint > table {
		t.Errorf("hint must come before the table: %s", one.Text)
	}

	page := f.ok(t, "get_rank_tracker", map[string]any{"projectId": pid.String(), "trackerId": tid, "offset": 2, "limit": 3})
	if page["offset"] != float64(2) || page["limit"] != float64(3) || page["total"] != float64(6) || len(arrayAt(t, "rows", page["rows"])) != 3 {
		t.Fatalf("paged tracker = %v", page)
	}
	past := f.ok(t, "get_rank_tracker", map[string]any{"projectId": pid.String(), "trackerId": tid, "offset": 50})
	if len(arrayAt(t, "rows", past["rows"])) != 0 || past["total"] != float64(6) {
		t.Fatalf("offset past the end = %v", past)
	}

	historyKeys := []string{"device", "limit", "offset", "rows", "runs", "total", "trackerId"}
	hist := f.ok(t, "get_rank_history", map[string]any{"projectId": pid.String(), "trackerId": tid})
	if got := propKeys(hist); !slices.Equal(got, historyKeys) {
		t.Fatalf("history keys = %v", got)
	}
	if hist["device"] != "mobile" || hist["total"] != float64(3) || hist["offset"] != float64(0) || hist["limit"] != float64(100) {
		t.Fatalf("history = %v", hist)
	}
	runs := arrayAt(t, "runs", hist["runs"])
	if len(runs) != 1 || !slices.Equal(propKeys(objectAt(t, "runs[0]", runs[0])), []string{"checkedAt", "runId"}) ||
		objectAt(t, "runs[0]", runs[0])["runId"] != runID.String() {
		t.Fatalf("history runs = %v", runs)
	}
	hrows := arrayAt(t, "rows", hist["rows"])
	if len(hrows) != 3 {
		t.Fatalf("history rows = %v", hrows)
	}
	hrow := objectAt(t, "history row", hrows[0])
	if got := propKeys(hrow); !slices.Equal(got, []string{"history", "keyword", "keywordId", "removed"}) {
		t.Fatalf("history row keys = %v", got)
	}
	points := arrayAt(t, "history", hrow["history"])
	if len(points) != 1 {
		t.Fatalf("history points = %v", points)
	}
	point := objectAt(t, "point", points[0])
	if got := propKeys(point); !slices.Equal(got, []string{"checked", "checkedAt", "position", "runId"}) || point["runId"] != runID.String() || point["checked"] != true {
		t.Fatalf("history point = %v", point)
	}

	single := f.ok(t, "get_rank_history", map[string]any{"projectId": pid.String(), "trackerId": tid, "trackingKeywordId": ids[0], "device": "desktop"})
	if got := propKeys(single); !slices.Equal(got, historyKeys) {
		t.Fatalf("single-keyword history keys = %v", got)
	}
	srows := arrayAt(t, "rows", single["rows"])
	if len(srows) != 1 || objectAt(t, "row", srows[0])["keywordId"] != ids[0] || single["device"] != "desktop" || single["total"] != float64(1) {
		t.Fatalf("single-keyword history = %v", single)
	}

	removed := f.ok(t, "remove_rank_tracking_keywords", map[string]any{"projectId": pid.String(), "trackerId": tid, "keywordIds": []string{ids[0]}})
	if removed["removed"] != float64(1) || !slices.Equal(anyStrings(removed["removedIds"]), []string{ids[0]}) {
		t.Fatalf("remove = %v", removed)
	}
	gone := f.ok(t, "get_rank_history", map[string]any{"projectId": pid.String(), "trackerId": tid, "trackingKeywordId": ids[0]})
	grows := arrayAt(t, "rows", gone["rows"])
	if len(grows) != 1 {
		t.Fatalf("removed keyword history rows = %v", grows)
	}
	if g := objectAt(t, "row", grows[0]); g["removed"] != true || g["keyword"] != "crm software" || len(arrayAt(t, "history", g["history"])) != 1 {
		t.Fatalf("removed keyword row = %v", g)
	}

	f.wantToolError(t, "get_rank_history", map[string]any{"projectId": pid.String(), "trackerId": tid, "runs": 27}, "input_validation")
	f.wantToolError(t, "get_rank_history", map[string]any{"projectId": pid.String(), "trackerId": tid, "limit": 501}, "input_validation")
	f.wantToolError(t, "get_rank_tracker", map[string]any{"projectId": pid.String(), "trackerId": tid, "limit": 1001}, "input_validation")
	f.wantToolError(t, "get_rank_tracker", map[string]any{"projectId": pid.String(), "trackerId": uuid.NewString()}, "not_found")
	f.requireVendorCalls(t, 0)
}

func TestMCPRank_AddEstimateRunCredits(t *testing.T) {
	f := newRankToolsFixture(t)
	pid := f.newProject(t, "Rank credits")

	weekly := f.createTracker(t, pid, map[string]any{
		"devices": "both", "serpDepth": 20, "scheduleInterval": "weekly",
		"scheduleTime": map[string]any{"hour": 6, "minute": 0, "weekday": 1},
	})
	addArgs := func(ceiling int, kws ...string) map[string]any {
		args := map[string]any{"projectId": pid.String(), "trackerId": weekly, "keywords": kws}
		if ceiling > 0 {
			args["maxEstimatedScheduledCheckCredits"] = ceiling
		}
		return args
	}
	f.wantToolError(t, "add_rank_tracking_keywords", addArgs(0, numberedKeywords("kw", 10)...), "validation_error")
	if got := f.addKeywords(t, pid, weekly, 100, numberedKeywords("kw", 10)...); len(got) != 10 {
		t.Fatalf("added %d keywords, want 10", len(got))
	}
	est := f.ok(t, "estimate_rank_tracker_cost", map[string]any{"projectId": pid.String(), "trackerId": weekly})
	if est["estimatedCostCredits"] != float64(66) || est["estimatedCostUsd"] != 0.066 || est["keywordCount"] != float64(10) ||
		est["devicesCount"] != float64(2) || est["totalTasks"] != float64(20) || est["maxReads"] != float64(2) || est["monthlyProjectionUsd"] != 0.264 {
		t.Fatalf("estimate = %v", est)
	}
	over := f.wantToolError(t, "add_rank_tracking_keywords", addArgs(70, "kw extra"), "validation_error")
	if msg, _ := over["message"].(string); !strings.Contains(msg, "73") || !strings.Contains(msg, "70") {
		t.Fatalf("ceiling message = %q", msg)
	}
	added := f.ok(t, "add_rank_tracking_keywords", addArgs(100, "kw extra", "KW EXTRA"))
	if added["added"] != float64(1) || added["skipped"] != float64(1) || len(arrayAt(t, "addedIds", added["addedIds"])) != 1 {
		t.Fatalf("add with ceiling 100 = %v", added)
	}
	if _, ok := added["overLimit"]; ok {
		t.Fatalf("overLimit present without a cap breach: %v", added)
	}

	credits := func(extra map[string]any) float64 {
		args := map[string]any{"projectId": pid.String(), "trackerId": weekly}
		for k, v := range extra {
			args[k] = v
		}
		return f.ok(t, "estimate_rank_tracker_cost", args)["estimatedCostCredits"].(float64)
	}
	if got := credits(nil); got != 73 {
		t.Fatalf("11-keyword estimate = %v credits, want 73", got)
	}
	if got := credits(map[string]any{"additionalKeywords": []string{"crm"}}); got != 80 {
		t.Fatalf("plain additional keyword = %v credits, want 80", got)
	}
	if got := credits(map[string]any{"additionalKeywords": []string{"site:example.com"}}); got != 106 {
		t.Fatalf("site: operator additional keyword = %v credits, want 106 (5x)", got)
	}
	if got := credits(map[string]any{"additionalKeywordCount": 2}); got != 86 {
		t.Fatalf("additionalKeywordCount 2 = %v credits, want 86", got)
	}
	if got := credits(map[string]any{"additionalKeywordCount": 5, "additionalKeywords": []string{"crm"}}); got != 80 {
		t.Fatalf("additionalKeywords must override the count: %v credits, want 80", got)
	}

	manual := f.createTracker(t, pid, map[string]any{"domain": "docs.example.com", "devices": "both", "serpDepth": 20})
	f.addKeywords(t, pid, manual, 0, numberedKeywords("run", 10)...)
	runArgs := func(credits int) map[string]any {
		return map[string]any{"projectId": pid.String(), "trackerId": manual, "maxCostCredits": credits}
	}
	refused := f.wantToolError(t, "run_rank_tracker", runArgs(65), "validation_error")
	if msg, _ := refused["message"].(string); !strings.Contains(msg, "66") || !strings.Contains(msg, "65") {
		t.Fatalf("refusal message = %q", msg)
	}
	if n := f.jobCount(t, pid); n != 0 {
		t.Fatalf("jobs after refusal = %d, want 0", n)
	}
	started := f.ok(t, "run_rank_tracker", runArgs(66))
	if started["ok"] != true || started["estimatedCostCredits"] != float64(66) || started["estimatedCostUsd"] != 0.066 {
		t.Fatalf("run = %v", started)
	}
	runID, _ := started["runId"].(string)
	if _, err := uuid.Parse(runID); err != nil {
		t.Fatalf("runId = %v", started["runId"])
	}
	if _, err := uuid.Parse(fmt.Sprint(started["jobId"])); err != nil {
		t.Fatalf("jobId = %v", started["jobId"])
	}
	again := f.invoke(t, "run_rank_tracker", runArgs(66))
	if again.IsError {
		t.Fatalf("repeat run IsError: %s", again.Text)
	}
	blocked := genericMap(t, again.StructuredContent)
	if blocked["ok"] != false || blocked["blockingRunId"] != runID {
		t.Fatalf("repeat run = %v, want ok false and blockingRunId %s", blocked, runID)
	}
	if !strings.Contains(again.Text, runID) {
		t.Errorf("repeat run text does not name the blocking run: %s", again.Text)
	}
	if n := f.jobCount(t, pid); n != 1 {
		t.Fatalf("jobs = %d, want 1", n)
	}
	f.wantToolError(t, "run_rank_tracker", runArgs(0), "input_validation")
	f.wantToolError(t, "add_rank_tracking_keywords", addArgs(0), "input_validation")
	f.requireVendorCalls(t, 0)
}

func TestMCPRank_CrossProjectIsolation(t *testing.T) {
	f := newRankToolsFixture(t)
	pa := f.newProject(t, "Rank A")
	pb := f.newProject(t, "Rank B")
	ta := f.createTracker(t, pa, map[string]any{"devices": "both", "serpDepth": 20})
	tb := f.createTracker(t, pb, map[string]any{"devices": "both", "serpDepth": 20})
	f.addKeywords(t, pa, ta, 0, "alpha one")
	kb := f.addKeywords(t, pb, tb, 0, "bravo one", "bravo two")

	a := pa.String()
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"get_rank_tracker", map[string]any{"projectId": a, "trackerId": tb}},
		{"get_rank_history", map[string]any{"projectId": a, "trackerId": tb}},
		{"get_rank_history", map[string]any{"projectId": a, "trackerId": ta, "trackingKeywordId": kb[0]}},
		{"add_rank_tracking_keywords", map[string]any{"projectId": a, "trackerId": tb, "keywords": []string{"x"}}},
		{"remove_rank_tracking_keywords", map[string]any{"projectId": a, "trackerId": tb, "keywordIds": kb}},
		{"remove_rank_tracking_keywords", map[string]any{"projectId": a, "trackerId": ta, "keywordIds": kb}},
		{"pin_rank_tracking_keywords", map[string]any{"projectId": a, "trackerId": tb, "keywordIds": kb, "pinned": true}},
		{"pin_rank_tracking_keywords", map[string]any{"projectId": a, "trackerId": ta, "keywordIds": kb[:1], "pinned": true}},
		{"estimate_rank_tracker_cost", map[string]any{"projectId": a, "trackerId": tb}},
		{"run_rank_tracker", map[string]any{"projectId": a, "trackerId": tb, "maxCostCredits": 1000}},
	} {
		f.wantToolError(t, c.tool, c.args, "not_found")
	}
	kws, err := f.rank.ListKeywords(f.ctx, pb, uuid.MustParse(tb))
	if err != nil {
		t.Fatalf("ListKeywords: %v", err)
	}
	if len(kws) != 2 || kws[0].PinnedAt != nil || kws[1].PinnedAt != nil {
		t.Fatalf("project B keywords changed: %+v", kws)
	}
	if f.jobCount(t, pa)+f.jobCount(t, pb) != 0 {
		t.Fatal("cross-project calls created jobs")
	}
	f.requireVendorCalls(t, 0)
}

func TestMCPRank_VendorErrorTextIsSanitized(t *testing.T) {
	f := newRankToolsFixture(t)
	pid := f.newProject(t, "Rank secrets")
	basic := base64.StdEncoding.EncodeToString([]byte(rankToolsLogin + ":" + rankToolsPassword))
	echo := fmt.Sprintf("Invalid Field: 'location_name'. auth %s user %s pass %s", basic, rankToolsLogin, rankToolsPassword)
	f.vendor.Enqueue(domainSerpInlineCassette(t, "probe-40501-echo", http.MethodPost, rankToolsProbe, http.StatusOK, map[string]any{
		"status_code": 20000, "status_message": "Ok.", "cost": 0, "tasks_count": 1, "tasks_error": 1,
		"tasks": []any{map[string]any{
			"id": "0f0f0f0f-0000-4000-8000-0000000000aa", "status_code": 40501, "status_message": echo, "cost": 0,
			"data": map[string]any{"location_name": "Nowhere"}, "result": nil,
		}},
	}))
	rankedEcho := fmt.Sprintf("Invalid Field: 'target'. %s %s", rankToolsPassword, basic)
	f.vendor.Enqueue(domainSerpInlineCassette(t, "ranked-40501-echo", http.MethodPost, rankToolsRanked, http.StatusOK, map[string]any{
		"status_code": 20000, "status_message": "Ok.", "cost": 0, "tasks_count": 1, "tasks_error": 1,
		"tasks": []any{map[string]any{
			"id": "0f0f0f0f-0000-4000-8000-0000000000ab", "status_code": 40501, "status_message": rankedEcho, "cost": 0,
			"data": map[string]any{"target": "example.com"}, "result": nil,
		}},
	}))
	f.vendor.Enqueue(domainSerpInlineCassette(t, "ranked-401-echo", http.MethodPost, rankToolsRanked, http.StatusUnauthorized, map[string]any{
		"status_code": 40100, "status_message": "Unauthorized " + rankToolsLogin + " " + rankToolsPassword,
	}))

	outs := []ToolOutput{
		f.invoke(t, "create_rank_tracker", map[string]any{"projectId": pid.String(), "locationName": "Nowhere"}),
		f.invoke(t, "get_ranked_keywords", map[string]any{"projectId": pid.String(), "target": "example.com"}),
		f.invoke(t, "get_ranked_keywords", map[string]any{"projectId": pid.String(), "target": "example.com", "sortBy": "cpc"}),
	}
	wantCodes := []string{"validation_error", "validation_error", "external_auth_failed"}
	for i, out := range outs {
		if !out.IsError {
			t.Fatalf("call %d succeeded: %v", i, out.StructuredContent)
		}
		raw, err := json.Marshal(out.StructuredContent)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, secret := range []string{rankToolsPassword, rankToolsLogin, basic} {
			if strings.Contains(string(raw), secret) || strings.Contains(out.Text, secret) {
				t.Errorf("call %d leaks a configured secret: text=%q structured=%s", i, out.Text, raw)
			}
		}
		if sc := genericMap(t, out.StructuredContent); sc["code"] != wantCodes[i] {
			t.Errorf("call %d code = %v, want %s (%v)", i, sc["code"], wantCodes[i], sc["message"])
		}
	}
	if len(f.vendor.Calls()) != 3 {
		t.Fatalf("vendor calls = %d, want 3", len(f.vendor.Calls()))
	}
}

func TestRankTrackerStructuredContent_Shape(t *testing.T) {
	created := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	cid := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	cfg := rank.Config{
		ID: cid, ProjectID: uuid.MustParse("22222222-2222-4222-8222-222222222222"), Domain: "example.com",
		CountryCode: "US", LocationCode: 2840, LanguageCode: "en", Devices: "both", SERPDepth: 20,
		ScheduleInterval: "manual", ScheduleTimezone: "UTC", IsActive: true, CreatedAt: created, UpdatedAt: created,
	}

	listForm := generic(t, RankTrackerStructuredContentPage([]rank.ConfigSummary{{Config: cfg, KeywordCount: 2}}, nil, 0, defaultRankReadLimit)).(map[string]any)
	if got := propKeys(listForm); !slices.Equal(got, []string{"configs"}) {
		t.Fatalf("list form keys = %v", got)
	}
	c0 := objectAt(t, "configs[0]", arrayAt(t, "configs", listForm["configs"])[0])
	if c0["id"] != cid.String() || c0["keywordCount"] != float64(2) || c0["serpDepth"] != float64(20) {
		t.Fatalf("configs[0] = %v", c0)
	}
	if _, ok := c0["projectId"]; ok {
		t.Fatal("tracker carries projectId")
	}
	if nilList := generic(t, RankTrackerStructuredContentPage(nil, nil, 0, defaultRankReadLimit)).(map[string]any); len(arrayAt(t, "configs", nilList["configs"])) != 0 {
		t.Fatalf("nil configs = %v", nilList)
	}

	k1, k2 := uuid.MustParse("33333333-3333-4333-8333-333333333333"), uuid.MustParse("44444444-4444-4444-8444-444444444444")
	pos := 4
	latest := &rank.LatestResultsResponse{
		Config:        cfg,
		ComparePeriod: "7d",
		Rows: []rank.RankResultRow{
			{KeywordID: k1, Keyword: "crm", Device: "desktop", Position: &pos, SERPFeatures: []string{}, GoogleSERPURL: "https://www.google.com/search?q=crm"},
			{KeywordID: k1, Keyword: "crm", Device: "mobile", SERPFeatures: []string{}, GoogleSERPURL: "https://www.google.com/search?q=crm"},
			{KeywordID: k2, Keyword: "erp", Device: "desktop", SERPFeatures: nil, GoogleSERPURL: "https://www.google.com/search?q=erp"},
		},
	}
	def := RankTrackerStructuredContentPage(nil, latest, 0, defaultRankReadLimit)
	full := generic(t, def).(map[string]any)
	if got := propKeys(full); !slices.Equal(got, []string{"comparePeriod", "limit", "offset", "rows", "run", "total", "tracker"}) {
		t.Fatalf("tracker form keys = %v", got)
	}
	if full["offset"] != float64(0) || full["limit"] != float64(100) || full["total"] != float64(3) || full["run"] != nil {
		t.Fatalf("default page = %v", full)
	}
	if objectAt(t, "tracker", full["tracker"])["keywordCount"] != float64(2) {
		t.Fatalf("tracker keywordCount = %v", full["tracker"])
	}
	rows := arrayAt(t, "rows", full["rows"])
	if len(rows) != 3 {
		t.Fatalf("rows = %v", rows)
	}
	r0 := objectAt(t, "row", rows[0])
	if r0["position"] != float64(4) || r0["googleSerpUrl"] != "https://www.google.com/search?q=crm" || r0["pinned"] != false {
		t.Fatalf("row 0 = %v", r0)
	}
	if feats := objectAt(t, "row", rows[2])["serpFeatures"]; feats == nil {
		t.Fatalf("nil serpFeatures must marshal as []: %v", rows[2])
	}
	a, _ := json.Marshal(def)
	b, _ := json.Marshal(rankTrackerContent(nil, latest, 0, 100))
	if string(a) != string(b) {
		t.Fatalf("default page differs from rankTrackerContent(0, 100):\n%s\n%s", a, b)
	}

	paged := generic(t, rankTrackerContent(nil, latest, 1, 1)).(map[string]any)
	prows := arrayAt(t, "rows", paged["rows"])
	if paged["offset"] != float64(1) || paged["limit"] != float64(1) || paged["total"] != float64(3) || len(prows) != 1 ||
		objectAt(t, "row", prows[0])["device"] != "mobile" {
		t.Fatalf("paged = %v", paged)
	}
	if beyond := generic(t, rankTrackerContent(nil, latest, 9, 5)).(map[string]any); len(arrayAt(t, "rows", beyond["rows"])) != 0 {
		t.Fatalf("offset beyond total = %v", beyond)
	}
}

// rankParityMask masks per-run identifiers and timestamps.
var (
	rankParityUUID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	rankParityTime = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
)

func rankParityNormalize(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := rankParityUUID.ReplaceAllString(string(raw), "<uuid>")
	s = rankParityTime.ReplaceAllString(s, "<time>")
	var out any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

// rankParityScenario calls all 9 new tools over one session for project pid.
// Keywords are added one per call with a clock tick in between: a batch shares
// one created_at, and the repository then orders it by random keyword id.
func rankParityScenario(t *testing.T, label string, cs *mcp.ClientSession, pid string, tick func()) []any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out []any
	call := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		args["projectId"] = pid
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: CallTool(%s): %v", label, tool, err)
		}
		if res.IsError {
			t.Fatalf("%s: CallTool(%s) IsError: %v", label, tool, res.StructuredContent)
		}
		sc := genericMap(t, res.StructuredContent)
		out = append(out, map[string]any{"tool": tool, "structured": rankParityNormalize(t, sc)})
		return sc
	}
	tid := objectAt(t, "tracker", call("create_rank_tracker", map[string]any{"devices": "both", "serpDepth": 20})["tracker"])["id"].(string)
	var added []string
	for _, kw := range []string{"crm", "erp", "hris"} {
		tick()
		added = append(added, anyStrings(call("add_rank_tracking_keywords", map[string]any{"trackerId": tid, "keywords": []string{kw}})["addedIds"])...)
	}
	call("pin_rank_tracking_keywords", map[string]any{"trackerId": tid, "keywordIds": []string{added[2]}, "pinned": true})
	call("estimate_rank_tracker_cost", map[string]any{"trackerId": tid, "additionalKeywords": []string{"site:example.com"}})
	call("get_rank_tracker", map[string]any{})
	call("get_rank_tracker", map[string]any{"trackerId": tid})
	call("get_rank_history", map[string]any{"trackerId": tid})
	call("run_rank_tracker", map[string]any{"trackerId": tid, "maxCostCredits": 100})
	call("remove_rank_tracking_keywords", map[string]any{"trackerId": tid, "keywordIds": []string{added[0]}})
	call("get_ranked_keywords", map[string]any{"target": "example.com"})
	return out
}

func TestMCPRank_TransportParity(t *testing.T) {
	f := newRankToolsFixture(t)
	clientInfo := &mcp.Implementation{Name: "rank-parity-client", Version: "1"}
	newServer := func(source string) *mcp.Server {
		return NewServer(f.reg, ServerOptions{Version: "0.7.0-parity", Source: source, BaseURL: "http://127.0.0.1:7810", Logger: discardLogger()})
	}
	ranked := func() { f.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200")) }
	tick := func() { f.clk.Advance(time.Second) }
	runs := map[string][]any{}

	ranked()
	runs["inmem"] = rankParityScenario(t, "inmem", connectInMemory(t, newServer(SourceStdio), mcp.NewClient(clientInfo, nil)), f.newProject(t, "Parity inmem").String(), tick)

	{
		ranked()
		pid := f.newProject(t, "Parity stdio").String()
		srv := newServer(SourceStdio)
		stdio := mcptest.StartStdio(func(stdin io.Reader, stdout io.Writer) error {
			return srv.Run(context.Background(), &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: gscNopWriteCloser{stdout}})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cs, err := stdio.Connect(ctx, mcp.NewClient(clientInfo, nil))
		if err != nil {
			stdio.CloseStdin()
			cancel()
			t.Fatalf("stdio connect: %v", err)
		}
		runs["stdio"] = rankParityScenario(t, "stdio", cs, pid, tick)
		stdio.CloseStdin()
		if err := stdio.Wait(10 * time.Second); err != nil {
			cancel()
			t.Fatalf("stdio wait: %v", err)
		}
		_ = cs.Close()
		cancel()
	}

	{
		ranked()
		pid := f.newProject(t, "Parity http").String()
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newServer(SourceHTTP) },
			&mcp.StreamableHTTPOptions{JSONResponse: true, Logger: discardLogger()})
		mux := http.NewServeMux()
		mux.Handle("/mcp", handler)
		ts := httptest.NewServer(mux)
		defer ts.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cs, err := mcp.NewClient(clientInfo, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: ts.Client()}, nil)
		if err != nil {
			t.Fatalf("streamable HTTP connect: %v", err)
		}
		runs["http"] = rankParityScenario(t, "http", cs, pid, tick)
		_ = cs.Close()
	}

	want := runs["inmem"]
	if len(want) != 12 {
		t.Fatalf("scenario recorded %d calls, want 12", len(want))
	}
	seen := map[string]bool{}
	for _, c := range want {
		seen[c.(map[string]any)["tool"].(string)] = true
	}
	for _, name := range append(slices.Clone(rankToolNames), "get_ranked_keywords") {
		if !seen[name] {
			t.Errorf("parity scenario never called %s", name)
		}
	}
	for _, label := range []string{"stdio", "http"} {
		if !reflect.DeepEqual(want, runs[label]) {
			w, _ := json.MarshalIndent(want, "", "  ")
			g, _ := json.MarshalIndent(runs[label], "", "  ")
			t.Fatalf("structured content differs between inmem and %s:\ninmem: %s\n%s: %s", label, w, label, g)
		}
	}
}
