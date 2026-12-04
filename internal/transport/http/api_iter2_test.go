package httpserver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func openIter2TestBundle(t *testing.T, backend string) *db.Bundle {
	t.Helper()
	switch backend {
	case config.DBProviderPostgres:
		pool := openIter2TestPool(t)
		return &db.Bundle{
			Provider: config.DBProviderPostgres,
			Projects: postgres.NewProjectRepository(pool),
			Claims:   postgres.NewClaimStore(pool),
			Context:  postgres.NewContextStore(pool),
			Jobs:     postgres.NewJobsStore(pool),
			Audits:   postgres.NewAuditRepository(pool),
			Ping:     pool.Ping,
			Close:    func() {}, // pool cleanup registered by openIter2TestPool
		}
	case config.DBProviderSQLite:
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = testutil.NewTempSQLitePath(t)
		bundle, err := db.Open(ctx, cfg, 0)
		if err != nil {
			t.Fatalf("db.Open sqlite: %v", err)
		}
		t.Cleanup(bundle.Close)
		return bundle
	default:
		t.Fatalf("unsupported backend %q", backend)
		return nil
	}
}

func openIter2TestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	// Acquire the shared test DB advisory lock FIRST so LIFO t.Cleanup executes
	// row cleanups -> pool.Close() -> pg_advisory_unlock + lock conn close LAST.
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp failed: %v", err)
	}

	pool, err := postgres.OpenPool(ctx, dsn, 6)
	if err != nil {
		t.Fatalf("postgres.OpenPool failed: %v", err)
	}
	// Register pool.Close FIRST so LIFO executes row cleanups before closing pool.
	t.Cleanup(pool.Close)

	cleanIter2Tables(t, pool)
	t.Cleanup(func() { cleanIter2Tables(t, pool) })
	return pool
}

func cleanIter2Tables(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stmts := []string{
		`DELETE FROM public.jobs`,
		`DELETE FROM public.schedules WHERE project_id IS NOT NULL`,
		`DELETE FROM public.projects`,
		`UPDATE public.schedules SET last_run_at = NULL, last_job_id = NULL, last_skip_reason = NULL WHERE project_id IS NULL`,
	}
	for _, stmt := range stmts {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("cleanup %q failed: %v", stmt, err)
		}
	}
}

type apiErrorEnvelope struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func exchangeSessionCookie(t *testing.T, h http.Handler, token string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/auth/exchange", strings.NewReader(`{"token":"`+token+`"}`))
	req.Host = "127.0.0.1:7810"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth exchange status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	return findCookie(t, rec.Result().Cookies(), httpserver.SessionCookieName)
}

func doJSONRequest(t *testing.T, h http.Handler, method, target string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+target, bodyReader)
	req.Host = "127.0.0.1:7810"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) apiErrorEnvelope {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%q)", rec.Code, wantStatus, rec.Body.String())
	}
	var env apiErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error envelope: %v (body=%q)", err, rec.Body.String())
	}
	if env.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body=%q)", env.Code, wantCode, rec.Body.String())
	}
	if strings.TrimSpace(env.Error) == "" {
		t.Fatalf("error message should not be empty (body=%q)", rec.Body.String())
	}
	return env
}

func TestEventBroker_NonBlockingDropAndCleanClose(t *testing.T) {
	t.Parallel()

	broker := httpserver.NewEventBroker()
	fastCh, unsubFast := broker.Subscribe()
	defer unsubFast()
	slowCh, unsubSlow := broker.Subscribe()
	defer unsubSlow()

	// Phase 1: publish 64 events to fill slowCh's buffer while fastCh drains all 64 deterministically.
	const firstBatch = 64
	const secondBatch = 16
	const totalEvents = firstBatch + secondBatch

	for i := 1; i <= firstBatch; i++ {
		broker.Publish("job.progress", map[string]int{"step": i})
	}

	var received []httpserver.SSEEvent
	drainFast := func(wantTotal int) {
		deadline := time.After(2 * time.Second)
		for len(received) < wantTotal {
			select {
			case ev, ok := <-fastCh:
				if !ok {
					t.Fatalf("fastCh closed early after %d events", len(received))
				}
				received = append(received, ev)
			case <-deadline:
				t.Fatalf("timed out waiting for fastCh events (got %d/%d)", len(received), wantTotal)
			}
		}
	}
	drainFast(firstBatch)

	// slowCh is now completely full at capacity 64; publishing 16 more must drop on slowCh without blocking.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := firstBatch + 1; i <= totalEvents; i++ {
			broker.Publish("job.progress", map[string]int{"step": i})
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Publish blocked on slow subscriber")
	}

	drainFast(totalEvents)

	for i, ev := range received {
		wantID := uint64(i + 1)
		if ev.ID != wantID {
			t.Fatalf("event[%d].ID = %d, want %d", i, ev.ID, wantID)
		}
		if ev.Event != "job.progress" {
			t.Fatalf("event[%d].Event = %q, want job.progress", i, ev.Event)
		}
	}

	// Slow subscriber retained the first 64 buffered events without blocking Publish.
	if got := len(slowCh); got != 64 {
		t.Fatalf("slowCh buffered len = %d, want 64", got)
	}

	// Close broker cleanly closes active subscriber channels and is idempotent.
	broker.Close()
	broker.Close()
	broker.Publish("job.completed", map[string]string{"status": "completed"})

	// Drain slowCh and verify channel is closed.
	for range slowCh {
	}
	if _, ok := <-fastCh; ok {
		t.Fatal("expected fastCh to be closed after broker.Close()")
	}
}

func TestREST_ProjectsContextOnboardingAndRetiredSettings(t *testing.T) {
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			runRESTProjectsContextOnboardingTest(t, backend)
		})
	}
}

func runRESTProjectsContextOnboardingTest(t *testing.T, backend string) {
	bundle := openIter2TestBundle(t, backend)

	reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	var srv *httpserver.Server
	projSvc := projects.NewService(bundle.Projects)
	ctxSvc := projctx.NewService(bundle.Context, projSvc)
	jobsStore := bundle.Jobs
	jobsRepo := jobs.NewRepository(jobsStore)
	broker := httpserver.NewEventBroker()
	jobsEng := jobs.NewEngine(jobsStore, broker, jobs.EngineConfig{})
	ngClient := netguard.NewTestClientAllowLoopback()
	scraperSvc := scrape.New(ngClient, func() domain.PageRenderer {
		if srv == nil {
			return nil
		}
		if cur := srv.CurrentRegistry(); cur != nil {
			return cur.PageRenderer()
		}
		return nil
	})

	srv, err = httpserver.New(httpserver.Options{
		Version:        "0.2.0-test",
		Registry:       reg,
		DBPing:         bundle.Ping,
		EventBroker:    broker,
		Projects:       projSvc,
		JobsEngine:     jobsEng,
		JobsRepo:       jobsRepo,
		Scraper:        scraperSvc,
		ProjectContext: ctxSvc,
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}
	h := srv.Handler()

	// 1. Unauthenticated requests return 401 {"error":"unauthorized","code":"UNAUTHORIZED"}.
	unauthCases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/projects", ""},
		{http.MethodGet, "/api/v1/jobs", ""},
		{http.MethodPost, "/api/v1/scrape/onboarding", `{"target":"https://example.com"}`},
	}
	for _, tc := range unauthCases {
		rec := doJSONRequest(t, h, tc.method, tc.path, nil, tc.body)
		env := assertErrorEnvelope(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
		if env.Error != "unauthorized" {
			t.Fatalf("%s %s error = %q, want %q", tc.method, tc.path, env.Error, "unauthorized")
		}
	}

	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	// 2. GET /api/v1/projects auto-creates "Default" (200).
	rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/projects", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/projects status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Projects []projects.Project `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list projects: %v", err)
	}
	if len(listResp.Projects) != 1 || listResp.Projects[0].Name != "Default" || listResp.Projects[0].Domain != nil {
		t.Fatalf("unexpected auto-default projects: %+v", listResp.Projects)
	}
	defaultProjID := listResp.Projects[0].ID

	// 3. Unknown JSON field in request body returns 400 VALIDATION_ERROR.
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects", cookie, `{"name":"Bad","extra_field":true}`)
	assertErrorEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	// 4. POST /api/v1/projects creates "Acme" (201).
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects", cookie, `{"name":"Acme","brand_name":"Acme Labs","domain":"https://www.acme.com/","default_country":"GB"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects status = %d, want 201 (body=%q)", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("unmarshal create project: %v", err)
	}
	acmeID := createResp.Project.ID
	if createResp.Project.Name != "Acme" || createResp.Project.Domain == nil || *createResp.Project.Domain != "acme.com" || createResp.Project.DefaultCountry != "GB" {
		t.Fatalf("unexpected created project: %+v", createResp.Project)
	}

	// 5. GET /api/v1/projects/{projectId} and invalid UUID -> 400.
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/projects/not-a-uuid", cookie, "")
	assertErrorEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/projects/"+acmeID.String(), cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/projects/{id} status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	// 6. PATCH /api/v1/projects/{projectId}: verify tri-state omitted vs null vs value.
	rec = doJSONRequest(t, h, http.MethodPatch, "/api/v1/projects/"+acmeID.String(), cookie, `{"name":"Acme Renamed"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH project name status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var patchResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &patchResp); err != nil {
		t.Fatalf("unmarshal patch project: %v", err)
	}
	if patchResp.Project.Name != "Acme Renamed" || patchResp.Project.BrandName == nil || *patchResp.Project.BrandName != "Acme Labs" || patchResp.Project.Domain == nil || *patchResp.Project.Domain != "acme.com" {
		t.Fatalf("omitted nullable fields were unexpectedly altered: %+v", patchResp.Project)
	}

	rec = doJSONRequest(t, h, http.MethodPatch, "/api/v1/projects/"+acmeID.String(), cookie, `{"brand_name":null,"domain":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH project clear null status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	patchResp = struct {
		Project projects.Project `json:"project"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &patchResp); err != nil {
		t.Fatalf("unmarshal clear patch project: %v", err)
	}
	if patchResp.Project.BrandName != nil || patchResp.Project.Domain != nil {
		t.Fatalf("explicit null did not clear brand_name/domain: %+v", patchResp.Project)
	}

	// 7. POST /api/v1/projects/{id}/onboarding/save: self-domain competitor -> 400 VALIDATION_ERROR.
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects/"+acmeID.String()+"/onboarding/save", cookie, `{
		"name": "Acme",
		"domain": "acme.com",
		"competitors": [{"domain": "https://www.acme.com/pricing"}]
	}`)
	env := assertErrorEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	if !strings.Contains(env.Error, "Project domain cannot be listed as a competitor") {
		t.Fatalf("unexpected self-competitor error message: %q", env.Error)
	}

	// Valid onboarding save -> 200 {project, context}.
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects/"+acmeID.String()+"/onboarding/save", cookie, `{
		"name": "Acme",
		"brand_name": "Acme Inc",
		"domain": "acme.com",
		"default_country": "US",
		"business_overview": "B2B developer analytics platform.",
		"competitors": [{"domain": "rival.io", "name": "Rival"}],
		"key_pages": [{"url": "https://acme.com/pricing", "role": "money", "topic": "Pricing"}]
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("onboarding/save status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var onboardResp struct {
		Project projects.Project       `json:"project"`
		Context projctx.ProjectContext `json:"context"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &onboardResp); err != nil {
		t.Fatalf("unmarshal onboarding/save: %v", err)
	}
	if onboardResp.Project.Domain == nil || *onboardResp.Project.Domain != "acme.com" {
		t.Fatalf("onboarding project domain = %v, want acme.com", onboardResp.Project.Domain)
	}
	if len(onboardResp.Context.Sections) != 1 || len(onboardResp.Context.Competitors) != 1 || len(onboardResp.Context.KeyPages) != 1 {
		t.Fatalf("unexpected onboarding context: %+v", onboardResp.Context)
	}

	// 8. PATCH /api/v1/projects/{id}/context updates sections & GET ?include_markdown=true returns {context, markdown}.
	rec = doJSONRequest(t, h, http.MethodPatch, "/api/v1/projects/"+acmeID.String()+"/context", cookie, `{
		"updates": [
			{"op": "set_section", "section": "current_goal", "content": "Grow organic signups by 40%."},
			{"op": "append_research_log", "summary": "Completed initial keyword gap audit."}
		]
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH context status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	// GET without include_markdown omits markdown field.
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/projects/"+acmeID.String()+"/context", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET context status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var rawCtx map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rawCtx); err != nil {
		t.Fatalf("unmarshal raw context: %v", err)
	}
	if _, hasMD := rawCtx["markdown"]; hasMD {
		t.Fatalf("markdown key should be omitted when include_markdown=false, got: %s", rec.Body.String())
	}

	// GET with include_markdown=true returns {context, markdown}.
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/projects/"+acmeID.String()+"/context?include_markdown=true", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET context?include_markdown=true status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var ctxMDResp struct {
		Context  projctx.ProjectContext `json:"context"`
		Markdown string                 `json:"markdown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ctxMDResp); err != nil {
		t.Fatalf("unmarshal context+markdown: %v", err)
	}
	if len(ctxMDResp.Context.Sections) != 2 || len(ctxMDResp.Context.ResearchLog) != 1 {
		t.Fatalf("unexpected context sections/log: %+v", ctxMDResp.Context)
	}
	if !strings.Contains(ctxMDResp.Markdown, "# Project context") || !strings.Contains(ctxMDResp.Markdown, "Grow organic signups by 40%.") {
		t.Fatalf("unexpected markdown digest: %q", ctxMDResp.Markdown)
	}

	// 9. Archive, Restore, Delete "Default", then archive last active project -> 409 CONFLICT.
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects/"+defaultProjID.String()+"/archive", cookie, `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST archive status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects/"+defaultProjID.String()+"/restore", cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST restore status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, h, http.MethodDelete, "/api/v1/projects/"+defaultProjID.String(), cookie, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE Default status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var delResp struct {
		Deleted bool   `json:"deleted"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil || !delResp.Deleted || delResp.ID != defaultProjID.String() {
		t.Fatalf("unexpected delete response: err=%v resp=%+v", err, delResp)
	}

	// Archiving last active project returns 409 CONFLICT.
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects/"+acmeID.String()+"/archive", cookie, `{}`)
	assertErrorEnvelope(t, rec, http.StatusConflict, "CONFLICT")

	// 10. Retired /api/v1/settings endpoints return 404 Not Found (both GET and PATCH).
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/settings", cookie, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/settings status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
	rec = doJSONRequest(t, h, http.MethodPatch, "/api/v1/settings", cookie, `{
		"values": {
			"api_swap.api_key": "super-secret-swap-token-xyz"
		}
	}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("PATCH /api/v1/settings status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "super-secret-swap-token-xyz") {
		t.Fatal("PATCH /api/v1/settings leaked raw secret in 404 response body")
	}

	// Unauthenticated requests to retired /api/v1/settings also return 404 Not Found.
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/settings", nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unauthenticated GET /api/v1/settings status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}

	// 11. Oversized body (> 1 MiB) rejected cleanly.
	hugeBody := `{"name":"` + strings.Repeat("a", (1<<20)+1024) + `"}`
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/projects", cookie, hugeBody)
	if rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d, want 413 or 400 (body=%q)", rec.Code, rec.Body.String())
	}
	var hugeEnv apiErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &hugeEnv); err != nil || hugeEnv.Code == "" || hugeEnv.Error == "" {
		t.Fatalf("oversized body missing error envelope: %q", rec.Body.String())
	}
}

type sseTestJobHandler struct {
	jobType string
	fail    bool
}

func (h sseTestJobHandler) Type() string { return h.jobType }

func (h sseTestJobHandler) Execute(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
	if err := exec.PublishProgress(ctx, jobs.ProgressUpdate{
		Phase:     "work",
		Completed: 1,
		Total:     2,
		Message:   "halfway",
	}); err != nil {
		return jobs.Outcome{}, err
	}
	if _, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:  "step-1",
		Kind: jobs.StepKindGeneral,
	}, func(context.Context) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	}); err != nil {
		return jobs.Outcome{}, err
	}
	if h.fail {
		return jobs.Outcome{}, jobs.NonRetryable(errors.New("forced terminal failure"))
	}
	return jobs.Outcome{
		Status:  jobs.StatusCompleted,
		Summary: json.RawMessage(`{"done":true}`),
	}, nil
}

func TestREST_ScrapeJobsSchedulesAndLiveSSEEvents(t *testing.T) {
	for _, backend := range []string{config.DBProviderPostgres, config.DBProviderSQLite} {
		t.Run(backend, func(t *testing.T) {
			runRESTScrapeJobsSchedulesSSETest(t, backend)
		})
	}
}

func runRESTScrapeJobsSchedulesSSETest(t *testing.T, backend string) {
	bundle := openIter2TestBundle(t, backend)

	// Loopback HTML site for scraper endpoints.
	var siteServer *httptest.Server
	siteServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><urlset><url><loc>%s/about</loc></url></urlset>`, siteServer.URL)
		case "/about":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>About Acme</title></head><body><main>About page copy.</main></body></html>`))
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Acme Home</title></head><body><main>Welcome to Acme.</main></body></html>`))
		}
	}))
	defer siteServer.Close()

	reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	broker := httpserver.NewEventBroker()
	projSvc := projects.NewService(bundle.Projects)
	jobsStore := bundle.Jobs
	jobsRepo := jobs.NewRepository(jobsStore)
	jobsEng := jobs.NewEngine(jobsStore, broker, jobs.EngineConfig{
		Concurrency:          2,
		PollInterval:         50 * time.Millisecond,
		WatchdogInterval:     time.Hour,
		ScheduleTickInterval: time.Hour,
	})
	if err := jobsEng.Register(sseTestJobHandler{jobType: "test_sse_ok"}); err != nil {
		t.Fatalf("register ok handler: %v", err)
	}
	if err := jobsEng.Register(sseTestJobHandler{jobType: "test_sse_fail", fail: true}); err != nil {
		t.Fatalf("register fail handler: %v", err)
	}

	ngClient := netguard.NewTestClientAllowLoopback(
		netguard.WithTimeout(5*time.Second),
		netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
	)
	scraperSvc := scrape.New(ngClient, nil)

	srv, err := httpserver.New(httpserver.Options{
		Version:           "0.2.0-test",
		WriteTimeout:      500 * time.Millisecond,
		HeartbeatInterval: 50 * time.Millisecond,
		Registry:          reg,
		DBPing:            bundle.Ping,
		EventBroker:       broker,
		Projects:          projSvc,
		JobsEngine:        jobsEng,
		JobsRepo:          jobsRepo,
		Scraper:           scraperSvc,
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	srvCtx, cancelSrv := context.WithCancel(context.Background())
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- srv.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancelSrv()
		select {
		case err := <-srvErrCh:
			if err != nil {
				t.Errorf("Server.Serve returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("Server.Serve did not exit within 3s")
		}
	})

	engCtx, cancelEng := context.WithCancel(context.Background())
	if err := jobsEng.Start(engCtx); err != nil {
		t.Fatalf("jobsEng.Start: %v", err)
	}
	t.Cleanup(func() {
		cancelEng()
		shutCtx, cancelShut := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShut()
		if err := jobsEng.Shutdown(shutCtx); err != nil {
			t.Errorf("jobsEng.Shutdown: %v", err)
		}
	})

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}

	// Authenticate over real TCP server.
	exchReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+srv.BootstrapToken()+`"}`))
	exchReq.Header.Set("Content-Type", "application/json")
	exchResp, err := client.Do(exchReq)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	_ = exchResp.Body.Close()
	if exchResp.StatusCode != http.StatusOK {
		t.Fatalf("auth exchange status = %d, want 200", exchResp.StatusCode)
	}
	sessCookie := findCookie(t, exchResp.Cookies(), httpserver.SessionCookieName)

	httpDo := func(method, path, body string) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, baseURL+path, r)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, path, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(sessCookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll %s %s: %v", method, path, err)
		}
		return resp.StatusCode, data
	}

	// 1. Scrape endpoints: onboarding, map-links, read-pages + SSRF 422 TARGET_BLOCKED.
	status, data := httpDo(http.MethodPost, "/api/v1/scrape/onboarding", fmt.Sprintf(`{"target":%q,"max_pages":5}`, siteServer.URL))
	if status != http.StatusOK {
		t.Fatalf("scrape/onboarding status = %d, want 200 (body=%q)", status, string(data))
	}
	var scrapeResp struct {
		RootURL        string               `json:"root_url"`
		Blocked        bool                 `json:"blocked"`
		DiscoveredURLs []string             `json:"discovered_urls"`
		Pages          []scrape.ScrapedPage `json:"pages"`
	}
	if err := json.Unmarshal(data, &scrapeResp); err != nil {
		t.Fatalf("unmarshal scrape/onboarding: %v", err)
	}
	if scrapeResp.Blocked || len(scrapeResp.Pages) != 2 || len(scrapeResp.DiscoveredURLs) != 2 {
		t.Fatalf("unexpected scrape/onboarding response: %+v", scrapeResp)
	}

	status, data = httpDo(http.MethodPost, "/api/v1/scrape/onboarding", `{"target":"http://169.254.169.254/latest/meta-data/"}`)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("SSRF scrape/onboarding status = %d, want 422 (body=%q)", status, string(data))
	}
	var ssrfEnv apiErrorEnvelope
	if err := json.Unmarshal(data, &ssrfEnv); err != nil || ssrfEnv.Code != "TARGET_BLOCKED" {
		t.Fatalf("SSRF error envelope = %+v (body=%q), want TARGET_BLOCKED", ssrfEnv, string(data))
	}

	status, data = httpDo(http.MethodPost, "/api/v1/scrape/map-links", fmt.Sprintf(`{"target":%q,"limit":10}`, siteServer.URL))
	if status != http.StatusOK {
		t.Fatalf("scrape/map-links status = %d, want 200 (body=%q)", status, string(data))
	}
	var mapResp struct {
		RootURL string   `json:"root_url"`
		Blocked bool     `json:"blocked"`
		URLs    []string `json:"urls"`
	}
	if err := json.Unmarshal(data, &mapResp); err != nil || mapResp.Blocked || len(mapResp.URLs) != 2 {
		t.Fatalf("unexpected scrape/map-links: err=%v resp=%+v", err, mapResp)
	}

	status, data = httpDo(http.MethodPost, "/api/v1/scrape/read-pages", fmt.Sprintf(`{"urls":[%q]}`, siteServer.URL+"/about"))
	if status != http.StatusOK {
		t.Fatalf("scrape/read-pages status = %d, want 200 (body=%q)", status, string(data))
	}
	var readPagesResp struct {
		Blocked bool                 `json:"blocked"`
		Pages   []scrape.ScrapedPage `json:"pages"`
	}
	if err := json.Unmarshal(data, &readPagesResp); err != nil || readPagesResp.Blocked || len(readPagesResp.Pages) != 1 {
		t.Fatalf("unexpected scrape/read-pages: err=%v resp=%+v", err, readPagesResp)
	}

	// 2. Open live SSE stream BEFORE creating/triggering schedule.
	// Keep streamCtx (10s) well above setup + waitDeadline (4s) so waitDeadline always cancels cleanly before DeadlineExceeded.
	streamCtx, cancelStream := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStream()
	sseClient := &http.Client{}
	sseReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.AddCookie(sessCookie)
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events status = %d, want 200", sseResp.StatusCode)
	}

	type parsedFrame struct {
		ID    uint64
		Event string
		Data  string
	}
	var (
		sseMu       sync.Mutex
		connectedCh = make(chan struct{})
		frames      []parsedFrame
		pingCount   int
		sseReadErr  error
		sseDone     = make(chan struct{})
	)
	go func() {
		defer close(sseDone)
		reader := bufio.NewReader(sseResp.Body)
		var curID uint64
		var curEvent, curData string
		connectedOnce := false
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				sseMu.Lock()
				sseReadErr = err
				sseMu.Unlock()
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == ": connected":
				if !connectedOnce {
					connectedOnce = true
					close(connectedCh)
				}
			case trimmed == ": ping":
				sseMu.Lock()
				pingCount++
				sseMu.Unlock()
			case strings.HasPrefix(trimmed, "id: "):
				idVal, _ := strconv.ParseUint(strings.TrimPrefix(trimmed, "id: "), 10, 64)
				curID = idVal
			case strings.HasPrefix(trimmed, "event: "):
				curEvent = strings.TrimPrefix(trimmed, "event: ")
			case strings.HasPrefix(trimmed, "data: "):
				curData = strings.TrimPrefix(trimmed, "data: ")
			case trimmed == "":
				if curEvent != "" {
					sseMu.Lock()
					frames = append(frames, parsedFrame{ID: curID, Event: curEvent, Data: curData})
					sseMu.Unlock()
					curID, curEvent, curData = 0, "", ""
				}
			}
		}
	}()

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive ': connected' on SSE stream")
	}

	// 3. Create project, create schedule (201), patch schedule (200), trigger schedule (201).
	status, data = httpDo(http.MethodPost, "/api/v1/projects", `{"name":"SSE Project"}`)
	if status != http.StatusCreated {
		t.Fatalf("create project status = %d, want 201 (body=%q)", status, string(data))
	}
	var projResp struct {
		Project projects.Project `json:"project"`
	}
	if err := json.Unmarshal(data, &projResp); err != nil {
		t.Fatalf("unmarshal project: %v", err)
	}
	projID := projResp.Project.ID

	status, data = httpDo(http.MethodPost, "/api/v1/schedules", fmt.Sprintf(`{
		"project_id": %q,
		"name": "Hourly Test",
		"job_type": "test_sse_ok",
		"schedule_kind": "interval",
		"interval_seconds": 3600
	}`, projID.String()))
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v1/schedules status = %d, want 201 (body=%q)", status, string(data))
	}
	var schedResp struct {
		Schedule jobs.Schedule `json:"schedule"`
	}
	if err := json.Unmarshal(data, &schedResp); err != nil {
		t.Fatalf("unmarshal schedule: %v", err)
	}
	customSchedID := schedResp.Schedule.ID

	// PATCH schedule (200).
	status, data = httpDo(http.MethodPatch, "/api/v1/schedules/"+customSchedID.String(), `{"name":"Hourly Test Updated"}`)
	if status != http.StatusOK {
		t.Fatalf("PATCH /api/v1/schedules/{id} status = %d, want 200 (body=%q)", status, string(data))
	}

	// Trigger schedule (201).
	sseStart := time.Now()
	status, data = httpDo(http.MethodPost, "/api/v1/schedules/"+customSchedID.String()+"/trigger", `{}`)
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v1/schedules/{id}/trigger status = %d, want 201 (body=%q)", status, string(data))
	}
	var trigResp struct {
		Job jobs.Job `json:"job"`
	}
	if err := json.Unmarshal(data, &trigResp); err != nil {
		t.Fatalf("unmarshal trigger job: %v", err)
	}
	triggeredJobID := trigResp.Job.ID

	// Wait for SSE events (job.updated, job.progress, job.completed) and >= 3 pings past WriteTimeout (500ms).
	waitDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(waitDeadline) {
		sseMu.Lock()
		sawUpdated, sawProgress, sawCompleted := false, false, false
		for _, f := range frames {
			switch f.Event {
			case jobs.EventJobUpdated:
				sawUpdated = true
			case jobs.EventJobProgress:
				sawProgress = true
			case jobs.EventJobCompleted:
				sawCompleted = true
			}
		}
		pings := pingCount
		sseMu.Unlock()

		if sawUpdated && sawProgress && sawCompleted && pings >= 3 && time.Since(sseStart) > 650*time.Millisecond {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	cancelStream()
	<-sseDone

	sseMu.Lock()
	gotFrames := append([]parsedFrame(nil), frames...)
	gotPings := pingCount
	gotErr := sseReadErr
	sseMu.Unlock()

	if gotErr != nil && !errors.Is(gotErr, context.Canceled) {
		// Expected context.Canceled when cancelStream fires; ignore EOF on cancel.
		if !strings.Contains(gotErr.Error(), "context canceled") {
			t.Fatalf("unexpected SSE stream error: %v", gotErr)
		}
	}
	if gotPings < 3 {
		t.Fatalf("received %d ': ping' heartbeats, want >= 3", gotPings)
	}

	var prevID uint64
	seenEvents := map[string]bool{}
	for _, f := range gotFrames {
		if f.ID == 0 || f.ID <= prevID {
			t.Fatalf("SSE event IDs not strictly monotonic: prev=%d cur=%d (frames=%+v)", prevID, f.ID, gotFrames)
		}
		prevID = f.ID
		var payload jobs.JobEventPayload
		if err := json.Unmarshal([]byte(f.Data), &payload); err != nil {
			t.Fatalf("SSE event %q invalid JSON data %q: %v", f.Event, f.Data, err)
		}
		if payload.JobID == triggeredJobID {
			seenEvents[f.Event] = true
		}
	}
	for _, wantEv := range []string{jobs.EventJobUpdated, jobs.EventJobProgress, jobs.EventJobCompleted} {
		if !seenEvents[wantEv] {
			t.Fatalf("missing SSE event %q for job %s (received=%+v)", wantEv, triggeredJobID, gotFrames)
		}
	}

	// 4. GET /api/v1/jobs & GET /api/v1/jobs/{jobId} (with steps).
	status, data = httpDo(http.MethodGet, "/api/v1/jobs?project_id="+projID.String()+"&status=completed", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs status = %d, want 200 (body=%q)", status, string(data))
	}
	var listJobsResp struct {
		Jobs  []jobs.Job `json:"jobs"`
		Total int        `json:"total"`
	}
	if err := json.Unmarshal(data, &listJobsResp); err != nil || listJobsResp.Total != 1 || len(listJobsResp.Jobs) != 1 {
		t.Fatalf("unexpected GET /api/v1/jobs: err=%v resp=%+v", err, listJobsResp)
	}

	status, data = httpDo(http.MethodGet, "/api/v1/jobs/"+triggeredJobID.String(), "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs/{id} status = %d, want 200 (body=%q)", status, string(data))
	}
	var jobDetailResp struct {
		Job   jobs.Job       `json:"job"`
		Steps []jobs.JobStep `json:"steps"`
	}
	if err := json.Unmarshal(data, &jobDetailResp); err != nil || jobDetailResp.Job.Status != jobs.StatusCompleted || len(jobDetailResp.Steps) != 1 {
		t.Fatalf("unexpected GET /api/v1/jobs/{id}: err=%v resp=%+v", err, jobDetailResp)
	}

	// 5. POST /api/v1/jobs/{id}/cancel on completed job -> 409 CONFLICT.
	status, data = httpDo(http.MethodPost, "/api/v1/jobs/"+triggeredJobID.String()+"/cancel", `{}`)
	if status != http.StatusConflict {
		t.Fatalf("cancel completed job status = %d, want 409 (body=%q)", status, string(data))
	}
	var cancelEnv apiErrorEnvelope
	if err := json.Unmarshal(data, &cancelEnv); err != nil || cancelEnv.Code != "CONFLICT" {
		t.Fatalf("cancel completed job error envelope = %+v, want CONFLICT", cancelEnv)
	}

	// 6. Enqueue a failing job, wait until status == failed, then POST /api/v1/jobs/{failedId}/retry -> 201.
	failedJob, err := jobsEng.Enqueue(context.Background(), jobs.EnqueueRequest{
		ProjectID:   &projID,
		JobType:     "test_sse_fail",
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("Enqueue failing job: %v", err)
	}
	failDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(failDeadline) {
		j, err := jobsRepo.GetJob(context.Background(), failedJob.ID)
		if err == nil && j.Status == jobs.StatusFailed {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	status, data = httpDo(http.MethodPost, "/api/v1/jobs/"+failedJob.ID.String()+"/retry", "")
	if status != http.StatusCreated {
		t.Fatalf("POST /api/v1/jobs/{failedId}/retry status = %d, want 201 (body=%q)", status, string(data))
	}
	var retryResp struct {
		Job jobs.Job `json:"job"`
	}
	if err := json.Unmarshal(data, &retryResp); err != nil || retryResp.Job.ID == uuid.Nil || retryResp.Job.ID == failedJob.ID {
		t.Fatalf("unexpected retry response: err=%v resp=%+v", err, retryResp)
	}

	// 7. GET /api/v1/schedules finds system_daily_maintenance; DELETE on it returns 409 CONFLICT; DELETE on custom returns 200.
	status, data = httpDo(http.MethodGet, "/api/v1/schedules", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/schedules status = %d, want 200 (body=%q)", status, string(data))
	}
	var schedListResp struct {
		Schedules []jobs.Schedule `json:"schedules"`
	}
	if err := json.Unmarshal(data, &schedListResp); err != nil {
		t.Fatalf("unmarshal schedules: %v", err)
	}
	var systemSchedID uuid.UUID
	for _, s := range schedListResp.Schedules {
		if s.Name == "system_daily_maintenance" && s.ProjectID == nil {
			systemSchedID = s.ID
		}
	}
	if systemSchedID == uuid.Nil {
		t.Fatalf("system_daily_maintenance schedule not found in %+v", schedListResp.Schedules)
	}

	status, data = httpDo(http.MethodDelete, "/api/v1/schedules/"+systemSchedID.String(), "")
	if status != http.StatusConflict {
		t.Fatalf("DELETE system schedule status = %d, want 409 (body=%q)", status, string(data))
	}
	var delSysEnv apiErrorEnvelope
	if err := json.Unmarshal(data, &delSysEnv); err != nil || delSysEnv.Code != "CONFLICT" {
		t.Fatalf("DELETE system schedule envelope = %+v, want CONFLICT", delSysEnv)
	}

	status, data = httpDo(http.MethodDelete, "/api/v1/schedules/"+customSchedID.String(), "")
	if status != http.StatusOK {
		t.Fatalf("DELETE custom schedule status = %d, want 200 (body=%q)", status, string(data))
	}

	// 8. POST /api/v1/cron/tick rejects unknown body fields (400) and succeeds on empty/{} (200).
	status, data = httpDo(http.MethodPost, "/api/v1/cron/tick", `{"unknown":true}`)
	if status != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/cron/tick unknown field status = %d, want 400 (body=%q)", status, string(data))
	}
	var badTickEnv apiErrorEnvelope
	if err := json.Unmarshal(data, &badTickEnv); err != nil || badTickEnv.Code != "VALIDATION_ERROR" {
		t.Fatalf("bad cron/tick envelope = %+v, want VALIDATION_ERROR", badTickEnv)
	}

	// Invalid job filter query param -> 400 VALIDATION_ERROR.
	status, data = httpDo(http.MethodGet, "/api/v1/jobs?status=bogus_status", "")
	if status != http.StatusBadRequest {
		t.Fatalf("GET /api/v1/jobs invalid status = %d, want 400 (body=%q)", status, string(data))
	}

	status, data = httpDo(http.MethodPost, "/api/v1/cron/tick", `{}`)
	if status != http.StatusOK {
		t.Fatalf("POST /api/v1/cron/tick status = %d, want 200 (body=%q)", status, string(data))
	}
	var tickResp struct {
		Watchdog  jobs.WatchdogReport      `json:"watchdog"`
		Scheduler jobs.SchedulerTickReport `json:"scheduler"`
	}
	if err := json.Unmarshal(data, &tickResp); err != nil || !tickResp.Watchdog.LockAcquired || !tickResp.Scheduler.LockAcquired {
		t.Fatalf("unexpected POST /api/v1/cron/tick response: err=%v resp=%+v", err, tickResp)
	}
}

func TestAPI_ScrapeHandlersExtendWriteDeadlinePastDefaultWriteTimeout(t *testing.T) {
	// Loopback scrape target that sleeps 150ms per request — well past the server's 80ms WriteTimeout.
	slowTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sitemap.xml":
			http.NotFound(w, r)
		case "/", "/about":
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>Slow Target</title></head><body><h1>Slow Target Content</h1><p>Loaded past 80ms write timeout.</p></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer slowTarget.Close()

	ngClient := netguard.NewTestClientAllowLoopback(
		netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
		netguard.WithTimeout(5*time.Second),
	)
	scraper := scrape.New(ngClient, nil)

	srv, err := httpserver.New(httpserver.Options{
		Version:      "0.1.0-test",
		WriteTimeout: 80 * time.Millisecond,
		Scraper:      scraper,
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	srvCtx, cancelSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancelSrv()
		<-srvDone
	})

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}

	// Exchange bootstrap token for session cookie.
	authReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+srv.BootstrapToken()+`"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Origin", baseURL)
	authResp, err := client.Do(authReq)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/exchange: %v", err)
	}
	sessionCookie := findCookie(t, authResp.Cookies(), httpserver.SessionCookieName)
	_ = authResp.Body.Close()

	postScrape := func(path, payload string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", baseURL)
		req.AddCookie(sessionCookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed (likely killed by WriteTimeout): %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s response: %v", path, err)
		}
		return resp.StatusCode, body
	}

	// 1. POST /api/v1/scrape/onboarding succeeds past 80ms WriteTimeout.
	start := time.Now()
	status, body := postScrape("/api/v1/scrape/onboarding", fmt.Sprintf(`{"target":%q,"max_pages":1}`, slowTarget.URL))
	if status != http.StatusOK {
		t.Fatalf("POST /api/v1/scrape/onboarding status = %d, want 200 (body=%q)", status, string(body))
	}
	if time.Since(start) < 120*time.Millisecond {
		t.Fatalf("expected slow onboarding scrape >= 120ms, took %s", time.Since(start))
	}
	var onboardResp struct {
		Blocked bool                 `json:"blocked"`
		Pages   []scrape.ScrapedPage `json:"pages"`
	}
	if err := json.Unmarshal(body, &onboardResp); err != nil || onboardResp.Blocked || len(onboardResp.Pages) != 1 || onboardResp.Pages[0].Title == nil || *onboardResp.Pages[0].Title != "Slow Target" {
		t.Fatalf("unexpected onboarding response: err=%v resp=%+v", err, onboardResp)
	}

	// 2. POST /api/v1/scrape/read-pages succeeds past 80ms WriteTimeout.
	status, body = postScrape("/api/v1/scrape/read-pages", fmt.Sprintf(`{"urls":[%q],"max_pages":1}`, slowTarget.URL+"/about"))
	if status != http.StatusOK {
		t.Fatalf("POST /api/v1/scrape/read-pages status = %d, want 200 (body=%q)", status, string(body))
	}
	var readResp struct {
		Blocked bool                 `json:"blocked"`
		Pages   []scrape.ScrapedPage `json:"pages"`
	}
	if err := json.Unmarshal(body, &readResp); err != nil || readResp.Blocked || len(readResp.Pages) != 1 || readResp.Pages[0].Title == nil || *readResp.Pages[0].Title != "Slow Target" {
		t.Fatalf("unexpected read-pages response: err=%v resp=%+v", err, readResp)
	}
}
