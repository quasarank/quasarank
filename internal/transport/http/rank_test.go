package httpserver_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	rankDFSLogin        = "acct@example.com"
	rankDFSPassword     = "test-dfs-password"
	rankVendorProbePath = "/v3/serp/google/organic/live/advanced"
	rankVendorPostPath  = "/v3/serp/google/organic/task_post"
	rankAustin          = "Austin,Texas,United States"
)

// rankHTTPVendor is a loopback DataForSEO fake: the sandbox location probe answers
// 20000 and task_post accepts every task. Any other call fails the test.
type rankHTTPVendor struct {
	t       testing.TB
	srv     *httptest.Server
	postTpl dummyvendor.Cassette

	mu     sync.Mutex
	calls  int
	probes int
	posts  int
	nextID int
}

func newRankHTTPVendor(t testing.TB) *rankHTTPVendor {
	t.Helper()
	v := &rankHTTPVendor{t: t, postTpl: dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-post-200")}
	v.srv = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *rankHTTPVendor) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	v.calls++
	v.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == rankVendorProbePath:
		v.mu.Lock()
		v.probes++
		v.mu.Unlock()
		writeRankVendorJSON(w, map[string]any{
			"status_code": 20000, "status_message": "Ok.", "cost": 0, "tasks_count": 1,
			"tasks": []any{map[string]any{"id": "0f0f0f0f-0000-4000-8000-0000000000aa", "status_code": 20000, "status_message": "Ok.", "cost": 0}},
		})
	case r.Method == http.MethodPost && r.URL.Path == rankVendorPostPath:
		v.servePost(w, r)
	default:
		v.t.Errorf("rankHTTPVendor: unexpected %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected call", http.StatusNotImplemented)
	}
}

func (v *rankHTTPVendor) servePost(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var tasks []map[string]any
	if err := json.Unmarshal(raw, &tasks); err != nil {
		v.t.Errorf("rankHTTPVendor: task_post body: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var body map[string]any
	if err := json.Unmarshal(v.postTpl.Response.Body, &body); err != nil {
		v.t.Errorf("rankHTTPVendor: decode cassette: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	v.mu.Lock()
	v.posts++
	entries := make([]map[string]any, 0, len(tasks))
	for _, task := range tasks {
		v.nextID++
		entries = append(entries, map[string]any{
			"id":             fmt.Sprintf("0f0f0f0f-0000-4000-8000-%012d", v.nextID),
			"status_code":    20100,
			"status_message": "Task Created.",
			"cost":           0.00165,
			"path":           []string{"v3", "serp", "google", "organic", "task_post"},
			"result_count":   0,
			"data":           task,
			"result":         nil,
		})
	}
	v.mu.Unlock()
	body["cost"] = 0.00165 * float64(len(entries))
	body["tasks_count"] = len(entries)
	body["tasks_error"] = 0
	body["tasks"] = entries
	writeRankVendorJSON(w, body)
}

func (v *rankHTTPVendor) totalCalls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

func (v *rankHTTPVendor) probeCalls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.probes
}

func writeRankVendorJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

// rankHTTPSettings is a SettingsProvider whose credentials and limits tests can change.
type rankHTTPSettings struct {
	mu       sync.Mutex
	settings external.RuntimeSettings
}

func (s *rankHTTPSettings) ResolveExternalSettings(context.Context) (external.RuntimeSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings, nil
}

func (s *rankHTTPSettings) update(fn func(*external.RuntimeSettings)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.settings)
}

// rankHTTPMetrics delegates to the real keywords service unless a test overrides it.
type rankHTTPMetrics struct {
	inner    rank.MetricsRefresher
	mu       sync.Mutex
	override func(keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error)
}

func (m *rankHTTPMetrics) GetKeywordMetrics(ctx context.Context, in keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error) {
	m.mu.Lock()
	fn := m.override
	m.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return m.inner.GetKeywordMetrics(ctx, in)
}

func (m *rankHTTPMetrics) set(fn func(keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.override = fn
}

// rankHTTPEnv is a real SQLite rank service (real repo, jobs engine with the
// RankCheckJob registered, BudgetGuard and DataForSEO client over the loopback fake)
// behind the HTTP server, with a session cookie and two projects.
type rankHTTPEnv struct {
	ctx      context.Context
	bundle   *db.Bundle
	clk      *fakeclock.Clock
	vendor   *rankHTTPVendor
	settings *rankHTTPSettings
	metrics  *rankHTTPMetrics
	broker   *httpserver.EventBroker
	engine   *jobs.Engine
	jobsRepo *jobs.Repository
	svc      rank.Service
	srv      *httpserver.Server
	handler  http.Handler
	logs     *g6LogBuffer
	cookie   *http.Cookie
	projectA projects.Project
	projectB projects.Project
}

func newRankHTTPEnv(t *testing.T) *rankHTTPEnv {
	t.Helper()
	ctx := context.Background()
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = testutil.NewTempSQLitePath(t)
	bundle, err := db.Open(openCtx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open sqlite: %v", err)
	}
	t.Cleanup(bundle.Close)

	clk := fakeclock.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	vendor := newRankHTTPVendor(t)
	settings := &rankHTTPSettings{settings: external.RuntimeSettings{
		DataForSEOLogin:    rankDFSLogin,
		DataForSEOPassword: rankDFSPassword,
		DataForSEOBaseURL:  vendor.srv.URL,
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      10.00,
	}}
	noopSleep := func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	guard := external.NewBudgetGuard(bundle.SpendLedger, settings, external.WithBudgetClock(clk.Now))
	dfs := external.NewDataForSEOClient(settings, guard, nil,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
			netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
		)),
		external.WithSandboxBaseURL(vendor.srv.URL),
		external.WithDataForSEOClock(clk.Now, noopSleep),
	)
	discard := slog.New(slog.DiscardHandler)

	projSvc := projects.NewService(bundle.Projects)
	broker := httpserver.NewEventBroker()
	jobsRepo := jobs.NewRepository(bundle.Jobs)
	engine := jobs.NewEngine(bundle.Jobs, broker, jobs.EngineConfig{Clock: clk.Now})
	if err := engine.Register(rank.NewRankCheckJob(rank.JobOptions{
		Repo:   bundle.RankRepo,
		SERP:   dfs,
		Budget: guard,
		Events: broker,
		Clock:  clk.Now,
		Sleep:  clk.Sleep,
		Logger: discard,
	})); err != nil {
		t.Fatalf("Register rank_check: %v", err)
	}
	kwSvc := keywords.NewService(keywords.ServiceOptions{
		Repo:        bundle.KeywordsRepo,
		Projects:    projSvc,
		Cache:       filecache.New(t.TempDir(), filecache.WithClock(clk.Now)),
		DataForSEO:  dfs,
		BudgetGuard: guard,
		Clock:       clk.Now,
		Sleep:       noopSleep,
		Logger:      discard,
	})
	metrics := &rankHTTPMetrics{inner: kwSvc}
	svc := rank.NewService(rank.ServiceOptions{
		Repo:         bundle.RankRepo,
		Projects:     projSvc,
		MetricsCache: bundle.KeywordsRepo,
		Metrics:      metrics,
		SERP:         dfs,
		Budget:       guard,
		Jobs:         engine,
		Schedules:    jobsRepo,
		Clock:        clk.Now,
		RandIntn:     func(int) int { return 0 },
		Logger:       discard,
	})

	// The server config carries the same DataForSEO credentials, so the external-error
	// sanitizer knows them; logs land in a buffer tests can scan for secrets.
	srvCfg := config.DefaultConfig()
	srvCfg.External.DataForSEO.Login = rankDFSLogin
	srvCfg.External.DataForSEO.Password = rankDFSPassword
	logs := &g6LogBuffer{}
	srv := newTestServer(t, httpserver.Options{
		Config:      srvCfg,
		Logger:      slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Projects:    projSvc,
		EventBroker: broker,
		JobsRepo:    jobsRepo,
		Rank:        svc,
	})
	env := &rankHTTPEnv{
		ctx:      ctx,
		bundle:   bundle,
		clk:      clk,
		vendor:   vendor,
		settings: settings,
		metrics:  metrics,
		broker:   broker,
		engine:   engine,
		jobsRepo: jobsRepo,
		svc:      svc,
		srv:      srv,
		handler:  srv.Handler(),
		logs:     logs,
		cookie:   exchangeSessionCookie(t, srv.Handler(), srv.BootstrapToken()),
	}
	env.projectA = env.newProject(t, projSvc, "Rank A")
	env.projectB = env.newProject(t, projSvc, "Rank B")
	return env
}

func (e *rankHTTPEnv) newProject(t *testing.T, svc *projects.Service, name string) projects.Project {
	t.Helper()
	dom, country, lang, loc := "example.com", "US", "en", 2840
	proj, err := svc.Create(e.ctx, projects.CreateProjectInput{
		Name: name, Domain: &dom, DefaultCountry: &country, LocationCode: &loc, DefaultLanguage: &lang,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return proj
}

func (e *rankHTTPEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, e.handler, method, path, e.cookie, body)
}

// rankPath builds /api/v1/projects/{projectID}/rank<suffix>.
func rankPath(projectID uuid.UUID, suffix string) string {
	return "/api/v1/projects/" + projectID.String() + "/rank" + suffix
}

func rankConfigPath(projectID, configID uuid.UUID, suffix string) string {
	return rankPath(projectID, "/configs/"+configID.String()+suffix)
}

// requireRankOK asserts the status and decodes the JSON object body.
func requireRankOK(t *testing.T, rec *httptest.ResponseRecorder, status int, what string) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("%s: status = %d, want %d (body=%s)", what, rec.Code, status, rec.Body.String())
	}
	return decodeObject(t, rec.Body.Bytes())
}

func (e *rankHTTPEnv) jobCount(t *testing.T, projectID uuid.UUID) int {
	t.Helper()
	_, total, err := e.jobsRepo.ListJobs(e.ctx, jobs.ListJobsFilter{ProjectID: &projectID})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	return total
}

// createConfig creates a config over REST and returns its id.
func (e *rankHTTPEnv) createConfig(t *testing.T, projectID uuid.UUID, body string) uuid.UUID {
	t.Helper()
	out := requireRankOK(t, e.do(t, http.MethodPost, rankPath(projectID, "/configs"), body), http.StatusCreated, "create config")
	cfg := asObject(t, "config", out["config"])
	id, err := uuid.Parse(cfg["id"].(string))
	if err != nil {
		t.Fatalf("config id: %v", err)
	}
	return id
}

// addKeywords adds keywords over REST and returns the added ids.
func (e *rankHTTPEnv) addKeywords(t *testing.T, projectID, configID uuid.UUID, kws ...string) []string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"keywords": kws})
	out := requireRankOK(t, e.do(t, http.MethodPost, rankConfigPath(projectID, configID, "/keywords"), string(raw)), http.StatusOK, "add keywords")
	ids := asArray(t, "added_ids", out["added_ids"])
	strs := make([]string, len(ids))
	for i, id := range ids {
		strs[i] = id.(string)
	}
	return strs
}

func numberedRankKeywords(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s %04d", prefix, i)
	}
	return out
}

// TestHTTPRank_ContractAllRoutes pins the 17 Spec 4.1 routes: methods, paths, wrappers,
// success codes and the error envelope (G9).
func TestHTTPRank_ContractAllRoutes(t *testing.T) {
	env := newRankHTTPEnv(t)
	pid := env.projectA.ID
	fakeID := uuid.New()

	t.Run("no cookie gives 401 on every route", func(t *testing.T) {
		routes := [][2]string{
			{http.MethodGet, rankPath(pid, "/configs")},
			{http.MethodPost, rankPath(pid, "/configs")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "")},
			{http.MethodPatch, rankConfigPath(pid, fakeID, "")},
			{http.MethodDelete, rankConfigPath(pid, fakeID, "")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "/keywords")},
			{http.MethodPost, rankConfigPath(pid, fakeID, "/keywords")},
			{http.MethodDelete, rankConfigPath(pid, fakeID, "/keywords")},
			{http.MethodPatch, rankConfigPath(pid, fakeID, "/keywords/pin")},
			{http.MethodPost, rankConfigPath(pid, fakeID, "/refresh-metrics")},
			{http.MethodPost, rankConfigPath(pid, fakeID, "/estimate")},
			{http.MethodPost, rankConfigPath(pid, fakeID, "/runs")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "/runs")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "/results")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "/trend?device=desktop")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "/matrix?device=desktop")},
			{http.MethodGet, rankConfigPath(pid, fakeID, "/keywords/"+fakeID.String()+"/history")},
		}
		for _, rt := range routes {
			rec := doJSONRequest(t, env.handler, rt[0], rt[1], nil, "{}")
			assertErrorEnvelope(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
		}
	})

	// --- configs ---
	out := requireRankOK(t, env.do(t, http.MethodGet, rankPath(pid, "/configs"), ""), http.StatusOK, "list empty")
	requireKeys(t, "list configs", out, "configs")
	if got := asArray(t, "configs", out["configs"]); len(got) != 0 {
		t.Fatalf("configs = %v, want []", got)
	}

	rec := env.do(t, http.MethodPost, rankPath(pid, "/configs"), `{"domain":"example.com"}`)
	out = requireRankOK(t, rec, http.StatusCreated, "create config")
	requireKeys(t, "create config", out, "config")
	cfg1 := asObject(t, "config", out["config"])
	if cfg1["devices"] != "both" || cfg1["serp_depth"] != float64(20) || cfg1["schedule_interval"] != "weekly" {
		t.Fatalf("UI defaults = %v/%v/%v, want both/20/weekly", cfg1["devices"], cfg1["serp_depth"], cfg1["schedule_interval"])
	}
	cfg1ID := uuid.MustParse(cfg1["id"].(string))

	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankPath(pid, "/configs"), `{"domain":"example.com"}`), http.StatusConflict, "CONFLICT")

	for name, body := range map[string]string{
		"unknown field":     `{"domain":"example.net","bogus":1}`,
		"serp_depth 15":     `{"domain":"example.net","serp_depth":15}`,
		"time on manual":    `{"domain":"example.net","schedule_interval":"manual","schedule_time":{"hour":6,"minute":0,"timezone":"UTC"}}`,
		"weekly no weekday": `{"domain":"example.net","schedule_interval":"weekly","schedule_time":{"hour":6,"minute":0,"timezone":"UTC"}}`,
		"project_id body":   `{"domain":"example.net","project_id":"` + pid.String() + `"}`,
	} {
		t.Run("create 400 "+name, func(t *testing.T) {
			assertErrorEnvelope(t, env.do(t, http.MethodPost, rankPath(pid, "/configs"), body), http.StatusBadRequest, "VALIDATION_ERROR")
		})
	}

	cfg2ID := env.createConfig(t, pid, `{"domain":"example.org","devices":"desktop","schedule_interval":"manual"}`)

	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, ""), ""), http.StatusOK, "get config")
	requireKeys(t, "get config", out, "config", "latest_run")
	if out["latest_run"] != nil {
		t.Fatalf("latest_run = %v, want null", out["latest_run"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, rankPath(pid, "/configs/not-a-uuid"), ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, rankConfigPath(pid, uuid.New(), ""), ""), http.StatusNotFound, "NOT_FOUND")

	assertErrorEnvelope(t, env.do(t, http.MethodPatch, rankConfigPath(pid, cfg2ID, ""), `{"domain":"example.com"}`), http.StatusConflict, "CONFLICT")
	assertErrorEnvelope(t, env.do(t, http.MethodPatch, rankConfigPath(pid, cfg2ID, ""), `{"serp_depth":15}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPatch, rankConfigPath(pid, cfg2ID, ""), `{"config_id":"`+cfg2ID.String()+`"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	out = requireRankOK(t, env.do(t, http.MethodPatch, rankConfigPath(pid, cfg2ID, ""), `{"serp_depth":30}`), http.StatusOK, "patch config")
	requireKeys(t, "patch config", out, "config")
	if got := asObject(t, "config", out["config"])["serp_depth"]; got != float64(30) {
		t.Fatalf("patched serp_depth = %v, want 30", got)
	}

	out = requireRankOK(t, env.do(t, http.MethodGet, rankPath(pid, "/configs"), ""), http.StatusOK, "list configs")
	configs := asArray(t, "configs", out["configs"])
	if len(configs) != 2 || asObject(t, "configs[0]", configs[0])["id"] != cfg1ID.String() {
		t.Fatalf("configs = %v, want 2 with %s (own domain) first", configs, cfg1ID)
	}

	// --- keywords ---
	kwIDs := env.addKeywords(t, pid, cfg1ID, numberedRankKeywords("seo tool", 10)...)
	if len(kwIDs) != 10 {
		t.Fatalf("added_ids = %d, want 10", len(kwIDs))
	}
	rec = env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/keywords"), `{"keywords":["seo tool 0000"]}`)
	out = requireRankOK(t, rec, http.StatusOK, "re-add keyword")
	requireKeys(t, "add keywords", out, "added", "added_ids")
	if out["added"] != float64(0) || len(asArray(t, "added_ids", out["added_ids"])) != 0 {
		t.Fatalf("duplicate add = %v, want added 0 and added_ids []", out)
	}
	if _, ok := out["over_limit"]; ok {
		t.Fatalf("over_limit present below the cap: %v", out)
	}
	if n := env.jobCount(t, pid); n != 0 {
		t.Fatalf("adding keywords enqueued %d jobs, want 0", n)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/keywords"),
		`{"keywords":["x"],"max_estimated_scheduled_check_credits":1}`), http.StatusBadRequest, "VALIDATION_ERROR")

	t.Run("over limit", func(t *testing.T) {
		cfgID := env.createConfig(t, pid, `{"domain":"example.net","schedule_interval":"manual"}`)
		raw, _ := json.Marshal(map[string]any{"keywords": numberedRankKeywords("bulk", rank.MaxKeywordsPerConfig+1)})
		out := requireRankOK(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfgID, "/keywords"), string(raw)), http.StatusOK, "bulk add")
		if out["added"] != float64(rank.MaxKeywordsPerConfig) || len(asArray(t, "added_ids", out["added_ids"])) != rank.MaxKeywordsPerConfig {
			t.Fatalf("bulk added = %v, want %d", out["added"], rank.MaxKeywordsPerConfig)
		}
		requireKeys(t, "bulk add", out, "added", "added_ids", "over_limit")
		over := asObject(t, "over_limit", out["over_limit"])
		requireKeys(t, "over_limit", over, "limit", "not_added")
		if over["limit"] != float64(5000) || over["not_added"] != float64(1) {
			t.Fatalf("over_limit = %v, want limit 5000 not_added 1", over)
		}
		if n := env.jobCount(t, pid); n != 0 {
			t.Fatalf("bulk add enqueued %d jobs, want 0", n)
		}
	})

	t.Run("body over 1 MiB", func(t *testing.T) {
		huge := `{"keywords":["` + strings.Repeat("a", 1<<20) + `"]}`
		assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/keywords"), huge), http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
	})

	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/keywords"), ""), http.StatusOK, "list keywords")
	requireKeys(t, "list keywords", out, "keywords")
	if got := asArray(t, "keywords", out["keywords"]); len(got) != 10 {
		t.Fatalf("keywords = %d, want 10", len(got))
	}

	out = requireRankOK(t, env.do(t, http.MethodPatch, rankConfigPath(pid, cfg1ID, "/keywords/pin"),
		`{"keyword_ids":["`+kwIDs[0]+`"],"pinned":true}`), http.StatusOK, "pin")
	requireKeys(t, "pin", out, "updated")
	if out["updated"] != float64(1) {
		t.Fatalf("pin updated = %v, want 1", out["updated"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodPatch, rankConfigPath(pid, cfg1ID, "/keywords/pin"),
		`{"keyword_ids":["`+kwIDs[0]+`"]}`), http.StatusBadRequest, "VALIDATION_ERROR")

	// --- estimate ---
	out = requireRankOK(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/estimate"), `{}`), http.StatusOK, "estimate")
	requireKeys(t, "estimate", out, "estimated_cost_usd", "estimated_cost_credits", "keyword_count", "devices_count", "total_tasks", "max_reads", "monthly_projection_usd")
	want := map[string]float64{
		"estimated_cost_usd": 0.066, "estimated_cost_credits": 66, "keyword_count": 10, "devices_count": 2,
		"total_tasks": 20, "max_reads": 2, "monthly_projection_usd": 0.264,
	}
	for k, v := range want {
		if out[k] != v {
			t.Fatalf("estimate %s = %v, want %v", k, out[k], v)
		}
	}
	requireRankOK(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/estimate"), ""), http.StatusOK, "estimate empty body")

	// --- refresh-metrics ---
	env.settings.update(func(s *external.RuntimeSettings) { s.DataForSEOLogin, s.DataForSEOPassword = "", "" })
	callsBefore := env.vendor.totalCalls()
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/refresh-metrics"), ""), http.StatusPreconditionFailed, "EXTERNAL_NOT_CONFIGURED")
	if got := env.vendor.totalCalls(); got != callsBefore {
		t.Fatalf("unconfigured refresh-metrics made %d vendor calls", got-callsBefore)
	}
	env.settings.update(func(s *external.RuntimeSettings) {
		s.DataForSEOLogin, s.DataForSEOPassword = rankDFSLogin, rankDFSPassword
	})
	env.metrics.set(func(keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error) {
		return keywords.GetKeywordMetricsResult{}, fmt.Errorf("%w: vendor down", domain.ErrExternalUnavailable)
	})
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/refresh-metrics"), `{}`), http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE")
	env.metrics.set(func(in keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error) {
		return keywords.GetKeywordMetricsResult{}, nil
	})
	out = requireRankOK(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/refresh-metrics"),
		`{"keyword_ids":["`+kwIDs[1]+`"],"max_cost_usd":0.25}`), http.StatusOK, "refresh-metrics")
	requireKeys(t, "refresh-metrics", out, "updated", "missing", "degraded")
	if out["updated"] != float64(0) || out["missing"] != float64(1) || out["degraded"] != false {
		t.Fatalf("refresh-metrics = %v, want updated 0 missing 1 degraded false", out)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/refresh-metrics"), `{"max_cost_usd":-1}`), http.StatusBadRequest, "VALIDATION_ERROR")
	env.metrics.set(nil)

	// --- runs ---
	env.settings.update(func(s *external.RuntimeSettings) { s.DailyUSDLimit = 0.01 })
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/runs"), `{}`), http.StatusPaymentRequired, "BUDGET_EXCEEDED")
	env.settings.update(func(s *external.RuntimeSettings) { s.DailyUSDLimit = 10 })
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/runs"), `{"config_id":"`+cfg1ID.String()+`"}`), http.StatusBadRequest, "VALIDATION_ERROR")

	out = requireRankOK(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/runs"), ""), http.StatusAccepted, "trigger run")
	requireKeys(t, "trigger run", out, "ok", "run_id", "job_id", "estimated_cost_usd")
	if out["ok"] != true || out["estimated_cost_usd"] != 0.066 {
		t.Fatalf("trigger run = %v, want ok true and estimated_cost_usd 0.066", out)
	}
	runID := out["run_id"].(string)
	assertErrorEnvelope(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfg1ID, "/runs"), `{}`), http.StatusConflict, "CONFLICT")

	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/runs"), ""), http.StatusOK, "list runs")
	requireKeys(t, "list runs", out, "runs")
	runs := asArray(t, "runs", out["runs"])
	if len(runs) != 1 || asObject(t, "runs[0]", runs[0])["id"] != runID {
		t.Fatalf("runs = %v, want the triggered run %s", runs, runID)
	}
	requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/runs?limit=100"), ""), http.StatusOK, "runs limit 100")
	for _, q := range []string{"limit=101", "limit=-1", "limit=0", "limit=abc"} {
		assertErrorEnvelope(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/runs?"+q), ""), http.StatusBadRequest, "VALIDATION_ERROR")
	}
	// The service owns the 1..100 range; the handler's explicit-0 rejection uses its wording.
	for q, want := range map[string]string{
		"limit=101": "limit must be 1..100, got 101",
		"limit=-1":  "limit must be 1..100, got -1",
		"limit=0":   "limit must be 1..100, got 0",
	} {
		got := assertErrorEnvelope(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/runs?"+q), ""), http.StatusBadRequest, "VALIDATION_ERROR")
		if got.Error != want {
			t.Fatalf("runs %s error = %q, want %q", q, got.Error, want)
		}
	}

	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, ""), ""), http.StatusOK, "get config with run")
	if asObject(t, "latest_run", out["latest_run"])["id"] != runID {
		t.Fatalf("latest_run = %v, want run %s", out["latest_run"], runID)
	}

	// --- reads ---
	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/results"), ""), http.StatusOK, "results")
	requireKeys(t, "results", out, "config", "compare_period", "run", "rows")
	if out["compare_period"] != "7d" {
		t.Fatalf("compare_period = %v, want 7d", out["compare_period"])
	}
	rows := asArray(t, "rows", out["rows"])
	if len(rows) == 0 {
		t.Fatalf("rows = [], want one per tracked keyword and device")
	}
	if _, ok := asObject(t, "rows[0]", rows[0])["google_serp_url"]; !ok {
		t.Fatalf("rows[0] lacks google_serp_url: %v", rows[0])
	}
	run := asObject(t, "run", out["run"])
	for _, k := range []string{"is_delayed", "maybe_stale", "stale_reason", "keyword_count", "last_run_completed_at", "last_run_incomplete"} {
		if _, ok := run[k]; !ok {
			t.Fatalf("results run lacks %q: %v", k, run)
		}
	}
	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/results?compare=30d"), ""), http.StatusOK, "results 30d")
	if out["compare_period"] != "30d" {
		t.Fatalf("compare_period = %v, want 30d", out["compare_period"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/results?compare=2d"), ""), http.StatusBadRequest, "VALIDATION_ERROR")

	t.Run("defaults apply when the query is absent", func(t *testing.T) {
		out := requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/trend?device=desktop"), ""), http.StatusOK, "trend")
		requireKeys(t, "trend", out, "points")
		asArray(t, "points", out["points"])
		out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/matrix?device=mobile"), ""), http.StatusOK, "matrix")
		requireKeys(t, "matrix", out, "device", "runs", "keywords", "cells")
		if out["device"] != "mobile" {
			t.Fatalf("matrix device = %v, want mobile", out["device"])
		}
		if got := asArray(t, "matrix keywords", out["keywords"]); len(got) != 10 {
			t.Fatalf("matrix keywords = %d, want 10", len(got))
		}
		asArray(t, "matrix runs", out["runs"])
		asArray(t, "matrix cells", out["cells"])
		out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/keywords/"+kwIDs[0]+"/history"), ""), http.StatusOK, "history")
		requireKeys(t, "history", out, "keyword_id", "points")
		if out["keyword_id"] != kwIDs[0] {
			t.Fatalf("history keyword_id = %v, want %s", out["keyword_id"], kwIDs[0])
		}
		asArray(t, "history points", out["points"])
	})

	for name, path := range map[string]string{
		"trend since_days=0":    "/trend?device=desktop&since_days=0",
		"trend since_days=731":  "/trend?device=desktop&since_days=731",
		"trend no device":       "/trend",
		"matrix run_limit=27":   "/matrix?device=desktop&run_limit=27",
		"matrix run_limit=0":    "/matrix?device=desktop&run_limit=0",
		"history since_days=0":  "/keywords/" + kwIDs[0] + "/history?since_days=0",
		"history bad keywordId": "/keywords/nope/history",
	} {
		t.Run("400 "+name, func(t *testing.T) {
			assertErrorEnvelope(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, path), ""), http.StatusBadRequest, "VALIDATION_ERROR")
		})
	}
	requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/trend?device=desktop&since_days=30"), ""), http.StatusOK, "trend 30")
	requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg1ID, "/matrix?device=desktop&run_limit=26"), ""), http.StatusOK, "matrix 26")

	// --- remove keywords ---
	out = requireRankOK(t, env.do(t, http.MethodDelete, rankConfigPath(pid, cfg1ID, "/keywords"), `{"keyword_ids":["`+kwIDs[9]+`"]}`), http.StatusOK, "remove keywords")
	requireKeys(t, "remove keywords", out, "removed", "removed_ids")
	if out["removed"] != float64(1) || asArray(t, "removed_ids", out["removed_ids"])[0] != kwIDs[9] {
		t.Fatalf("remove = %v, want removed 1 [%s]", out, kwIDs[9])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodDelete, rankConfigPath(pid, cfg1ID, "/keywords"), `{"keyword_ids":[]}`), http.StatusBadRequest, "VALIDATION_ERROR")

	// --- delete config ---
	out = requireRankOK(t, env.do(t, http.MethodDelete, rankConfigPath(pid, cfg2ID, ""), ""), http.StatusOK, "archive config")
	requireKeys(t, "archive config", out, "archived", "deleted", "id")
	if out["archived"] != true || out["deleted"] != false || out["id"] != cfg2ID.String() {
		t.Fatalf("archive = %v, want archived true deleted false id %s", out, cfg2ID)
	}
	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg2ID, ""), ""), http.StatusOK, "get archived")
	if asObject(t, "config", out["config"])["is_active"] != false {
		t.Fatalf("archived config is_active = %v, want false", out["config"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodDelete, rankConfigPath(pid, cfg2ID, "?permanent=maybe"), ""), http.StatusBadRequest, "VALIDATION_ERROR")
	out = requireRankOK(t, env.do(t, http.MethodDelete, rankConfigPath(pid, cfg2ID, "?permanent=true"), ""), http.StatusOK, "delete config")
	if out["archived"] != false || out["deleted"] != true || out["id"] != cfg2ID.String() {
		t.Fatalf("delete = %v, want archived false deleted true id %s", out, cfg2ID)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, rankConfigPath(pid, cfg2ID, ""), ""), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, rankPath(uuid.New(), "/configs"), ""), http.StatusNotFound, "NOT_FOUND")
}

// TestHTTPRank_CrossProjectIsolation proves that project B's config and keyword ids used
// under project A give 404 NOT_FOUND on every route, with zero vendor calls, zero jobs
// and zero mutations (Review Focus 3).
func TestHTTPRank_CrossProjectIsolation(t *testing.T) {
	env := newRankHTTPEnv(t)
	pa, pb := env.projectA.ID, env.projectB.ID
	cfgA := env.createConfig(t, pa, `{"domain":"example.com","schedule_interval":"manual"}`)
	kwA := env.addKeywords(t, pa, cfgA, "alpha keyword")[0]
	cfgB := env.createConfig(t, pb, `{"domain":"example.com","schedule_interval":"manual"}`)
	kwB := env.addKeywords(t, pb, cfgB, "beta keyword")[0]
	callsBefore := env.vendor.totalCalls()

	foreignKW := `{"keyword_ids":["` + kwB + `"]}`
	cases := []struct{ method, path, body string }{
		// B's config under A.
		{http.MethodGet, rankConfigPath(pa, cfgB, ""), ""},
		{http.MethodPatch, rankConfigPath(pa, cfgB, ""), `{"location_name":"` + rankAustin + `"}`},
		{http.MethodDelete, rankConfigPath(pa, cfgB, ""), ""},
		{http.MethodDelete, rankConfigPath(pa, cfgB, "?permanent=true"), ""},
		{http.MethodGet, rankConfigPath(pa, cfgB, "/keywords"), ""},
		{http.MethodPost, rankConfigPath(pa, cfgB, "/keywords"), `{"keywords":["gamma"]}`},
		{http.MethodDelete, rankConfigPath(pa, cfgB, "/keywords"), foreignKW},
		{http.MethodPatch, rankConfigPath(pa, cfgB, "/keywords/pin"), `{"keyword_ids":["` + kwB + `"],"pinned":true}`},
		{http.MethodPost, rankConfigPath(pa, cfgB, "/refresh-metrics"), ""},
		{http.MethodPost, rankConfigPath(pa, cfgB, "/estimate"), ""},
		{http.MethodPost, rankConfigPath(pa, cfgB, "/runs"), ""},
		{http.MethodGet, rankConfigPath(pa, cfgB, "/runs"), ""},
		{http.MethodGet, rankConfigPath(pa, cfgB, "/results"), ""},
		{http.MethodGet, rankConfigPath(pa, cfgB, "/trend?device=desktop"), ""},
		{http.MethodGet, rankConfigPath(pa, cfgB, "/matrix?device=desktop"), ""},
		{http.MethodGet, rankConfigPath(pa, cfgB, "/keywords/"+kwB+"/history"), ""},
		// A's config with B's keyword.
		{http.MethodDelete, rankConfigPath(pa, cfgA, "/keywords"), foreignKW},
		{http.MethodPatch, rankConfigPath(pa, cfgA, "/keywords/pin"), `{"keyword_ids":["` + kwB + `"],"pinned":true}`},
		{http.MethodPost, rankConfigPath(pa, cfgA, "/refresh-metrics"), foreignKW},
		{http.MethodPost, rankConfigPath(pa, cfgA, "/estimate"), foreignKW},
		{http.MethodPost, rankConfigPath(pa, cfgA, "/runs"), foreignKW},
		{http.MethodGet, rankConfigPath(pa, cfgA, "/keywords/"+kwB+"/history"), ""},
	}
	for _, tc := range cases {
		rec := env.do(t, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		assertErrorEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")
	}

	if got := env.vendor.totalCalls() - callsBefore; got != 0 {
		t.Fatalf("cross-project requests made %d vendor calls, want 0", got)
	}
	if n := env.jobCount(t, pa) + env.jobCount(t, pb); n != 0 {
		t.Fatalf("cross-project requests enqueued %d jobs, want 0", n)
	}
	out := requireRankOK(t, env.do(t, http.MethodGet, rankPath(pa, "/configs"), ""), http.StatusOK, "list A")
	if got := asArray(t, "configs", out["configs"]); len(got) != 1 || asObject(t, "configs[0]", got[0])["id"] != cfgA.String() {
		t.Fatalf("project A configs = %v, want only %s", got, cfgA)
	}
	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pb, cfgB, ""), ""), http.StatusOK, "get B")
	cfg := asObject(t, "config", out["config"])
	if cfg["is_active"] != true || cfg["location_name"] != nil {
		t.Fatalf("project B config mutated: %v", cfg)
	}
	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pb, cfgB, "/keywords"), ""), http.StatusOK, "keywords B")
	kws := asArray(t, "keywords", out["keywords"])
	if len(kws) != 1 || asObject(t, "keywords[0]", kws[0])["pinned_at"] != nil {
		t.Fatalf("project B keywords mutated: %v", kws)
	}
	out = requireRankOK(t, env.do(t, http.MethodGet, rankConfigPath(pa, cfgA, "/keywords"), ""), http.StatusOK, "keywords A")
	if kws := asArray(t, "keywords", out["keywords"]); len(kws) != 1 || asObject(t, "keywords[0]", kws[0])["id"] != kwA {
		t.Fatalf("project A keywords mutated: %v", kws)
	}
}

// TestHTTPRank_WriteDeadlineExtension pins the write deadlines of the routes that block
// on a vendor call: refresh-metrics gets the 65s keywords upstream deadline, and create
// and PATCH (sub-national location_name probe, 10s) get 15s.
func TestHTTPRank_WriteDeadlineExtension(t *testing.T) {
	env := newRankHTTPEnv(t)
	pid := env.projectA.ID
	cfgID := env.createConfig(t, pid, `{"domain":"example.com","schedule_interval":"manual"}`)
	env.addKeywords(t, pid, cfgID, "deadline keyword")
	env.metrics.set(func(keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error) {
		return keywords.GetKeywordMetricsResult{}, nil
	})

	routes := []struct {
		method, path, body string
		status             int
		lo, hi             time.Duration
	}{
		{http.MethodPost, rankConfigPath(pid, cfgID, "/refresh-metrics"), `{}`, http.StatusOK, 64 * time.Second, 66 * time.Second},
		{http.MethodPost, rankPath(pid, "/configs"), `{"domain":"example.org","schedule_interval":"manual","location_name":"` + rankAustin + `"}`, http.StatusCreated, 14 * time.Second, 16 * time.Second},
		{http.MethodPatch, rankConfigPath(pid, cfgID, ""), `{"location_name":"` + rankAustin + `"}`, http.StatusOK, 14 * time.Second, 16 * time.Second},
	}
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, "http://127.0.0.1:7810"+rt.path, strings.NewReader(rt.body))
		req.Header.Set("Content-Type", "application/json")
		req.Host = "127.0.0.1:7810"
		req.AddCookie(env.cookie)
		rec := &deadlineRecordingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != rt.status {
			t.Fatalf("%s %s = %d, want %d (body=%s)", rt.method, rt.path, rec.Code, rt.status, rec.Body.String())
		}
		deadlines := rec.recordedDeadlines()
		if len(deadlines) != 1 {
			t.Fatalf("%s %s set %d write deadlines %v, want exactly 1", rt.method, rt.path, len(deadlines), deadlines)
		}
		if delta := deadlines[0].Sub(before); delta < rt.lo || delta > rt.hi {
			t.Fatalf("%s %s deadline = now+%s, want within [%s, %s]", rt.method, rt.path, delta, rt.lo, rt.hi)
		}
	}
	if got := env.vendor.probeCalls(); got != 2 {
		t.Fatalf("location probes = %d, want 2 (create and PATCH)", got)
	}
}

// TestHTTPRank_SSEProgressDelivered drives a run's prepare phase with the RankCheckJob
// publishing to the server's EventBroker and reads rank.progress off /api/v1/events (G9).
func TestHTTPRank_SSEProgressDelivered(t *testing.T) {
	env := newRankHTTPEnv(t)
	pid := env.projectA.ID
	cfgID := env.createConfig(t, pid, `{"domain":"example.com","devices":"desktop","schedule_interval":"manual"}`)
	env.addKeywords(t, pid, cfgID, "sse keyword one", "sse keyword two")

	ts := httptest.NewServer(env.handler)
	t.Cleanup(ts.Close)
	streamCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	req.AddCookie(env.cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events = %d, want 200", resp.StatusCode)
	}

	connected := make(chan struct{})
	progress := make(chan rank.RankProgressEvent, 16)
	go func() {
		defer close(progress)
		reader := bufio.NewReader(resp.Body)
		var event string
		once := sync.Once{}
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == ": connected":
				once.Do(func() { close(connected) })
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: ") && event == rank.EventRankProgress:
				var ev rank.RankProgressEvent
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err == nil {
					select {
					case progress <- ev:
					case <-streamCtx.Done():
						return
					}
				}
			case line == "":
				event = ""
			}
		}
	}()
	select {
	case <-connected:
	case <-streamCtx.Done():
		t.Fatalf("SSE stream never connected")
	}

	out := requireRankOK(t, env.do(t, http.MethodPost, rankConfigPath(pid, cfgID, "/runs"), `{}`), http.StatusAccepted, "trigger run")
	runID, jobID := out["run_id"].(string), out["job_id"].(string)
	if n, err := env.engine.DrainOnce(env.ctx, 0); err != nil || n != 1 {
		t.Fatalf("DrainOnce = %d, %v; want 1 job run", n, err)
	}

	for {
		select {
		case ev, ok := <-progress:
			if !ok {
				t.Fatalf("SSE stream ended before rank.progress prepare")
			}
			if ev.Phase != "prepare" {
				continue
			}
			if ev.ConfigID.String() != cfgID.String() || ev.RunID.String() != runID || ev.JobID.String() != jobID || ev.ProjectID != pid {
				t.Fatalf("rank.progress prepare = %+v, want config %s run %s job %s project %s", ev, cfgID, runID, jobID, pid)
			}
			if ev.KeywordsTotal != 2 {
				t.Fatalf("rank.progress keywords_total = %d, want 2", ev.KeywordsTotal)
			}
			return
		case <-streamCtx.Done():
			t.Fatalf("no rank.progress prepare event within the stream deadline")
		}
	}
}

// TestHTTPRank_VendorErrorsSanitized proves that a vendor error echoing the configured
// DataForSEO login, password or base64 login:password pair reaches neither the response
// body nor the server log, on a 4xx (429, 402) and on a 5xx (502, 503).
func TestHTTPRank_VendorErrorsSanitized(t *testing.T) {
	env := newRankHTTPEnv(t)
	pid := env.projectA.ID
	cfgID := env.createConfig(t, pid, `{"domain":"example.com","schedule_interval":"manual"}`)
	env.addKeywords(t, pid, cfgID, "secret keyword")
	pair := base64.StdEncoding.EncodeToString([]byte(rankDFSLogin + ":" + rankDFSPassword))
	leak := fmt.Sprintf("vendor echoed login %s password %s auth Basic %s", rankDFSLogin, rankDFSPassword, pair)

	cases := []struct {
		sentinel error
		status   int
		code     string
	}{
		{domain.ErrExternalRateLimited, http.StatusTooManyRequests, "RATE_LIMITED"},
		{domain.ErrExternalBalance, http.StatusPaymentRequired, "EXTERNAL_BALANCE_DEPLETED"},
		{domain.ErrExternalAuth, http.StatusBadGateway, "EXTERNAL_AUTH_FAILED"},
		{domain.ErrExternalUnavailable, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
	}
	for _, tc := range cases {
		env.metrics.set(func(keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error) {
			return keywords.GetKeywordMetricsResult{}, fmt.Errorf("%w: %s", tc.sentinel, leak)
		})
		rec := env.do(t, http.MethodPost, rankConfigPath(pid, cfgID, "/refresh-metrics"), `{}`)
		assertErrorEnvelope(t, rec, tc.status, tc.code)
		for _, secret := range []string{rankDFSLogin, rankDFSPassword, pair} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Errorf("%s response leaked a DataForSEO secret: %s", tc.code, rec.Body.String())
				break
			}
		}
		if !strings.Contains(rec.Body.String(), config.RedactedValue) {
			t.Errorf("%s response lost the redacted vendor detail: %s", tc.code, rec.Body.String())
		}
	}
	logs := env.logs.String()
	// The sanitized 5xx error lines must exist; the request-log lines alone do not count.
	for _, want := range []string{"code=EXTERNAL_AUTH_FAILED", "code=UPSTREAM_UNAVAILABLE"} {
		found := false
		for line := range strings.SplitSeq(logs, "\n") {
			if strings.Contains(line, `msg="external http handler error"`) && strings.Contains(line, want) && strings.Contains(line, config.RedactedValue) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no sanitized external http handler error line with %s:\n%s", want, logs)
		}
	}
	for _, secret := range []string{rankDFSLogin, rankDFSPassword, pair} {
		if strings.Contains(logs, secret) {
			t.Fatalf("server log leaked a DataForSEO secret %q:\n%s", secret, logs)
		}
	}
}
