package httpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// embedTestSecret is a configured vendor secret that a fake upstream echoes.
const embedTestSecret = "embed-oauth-client-secret-4410"

// embedPageCSPPattern is the exact GET /e/{token} CSP with a 22-character nonce.
var embedPageCSPPattern = regexp.MustCompile(`^default-src 'none'; script-src 'nonce-([A-Za-z0-9_-]{22})'; style-src 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; object-src 'none'; frame-ancestors \*$`)

// scriptNonceAttrPattern matches a nonce attribute on a script tag. It ignores
// "nonce=" inside an inlined bundle (a minified build carries "t.nonce="), so
// the count holds both on the placeholder and after `make build`.
var scriptNonceAttrPattern = regexp.MustCompile(`<script[^>]*\snonce="`)

// embedUnavailableHeaders is the exact header set of the uniform 404.
var embedUnavailableHeaders = map[string]string{
	"Content-Type":            "text/plain; charset=utf-8",
	"Cache-Control":           "private, no-store",
	"Referrer-Policy":         "no-referrer",
	"X-Content-Type-Options":  "nosniff",
	"X-Robots-Tag":            "noindex, nofollow",
	"Content-Security-Policy": "default-src 'none'; frame-ancestors *",
}

// embedDataOKHeaders is the exact header set of a 200 /e/{token}/data answer.
var embedDataOKHeaders = map[string]string{
	"Content-Type":           "application/json; charset=utf-8",
	"Cache-Control":          "private, no-store",
	"Referrer-Policy":        "no-referrer",
	"X-Content-Type-Options": "nosniff",
	"X-Robots-Tag":           "noindex, nofollow",
}

// fakeEmbedRank records the project and query of every rank read.
type fakeEmbedRank struct {
	mu       sync.Mutex
	projects []uuid.UUID
	queries  []embeds.RankOverviewQuery
}

func (f *fakeEmbedRank) ReadRankOverview(_ context.Context, projectID uuid.UUID, q embeds.RankOverviewQuery) (embeds.RankOverviewSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.projects = append(f.projects, projectID)
	f.queries = append(f.queries, q)
	return embeds.RankOverviewSnapshot{"ok": true, "configs": []any{}}, nil
}

func (f *fakeEmbedRank) last() (uuid.UUID, embeds.RankOverviewQuery, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.projects) == 0 {
		return uuid.Nil, embeds.RankOverviewQuery{}, 0
	}
	return f.projects[len(f.projects)-1], f.queries[len(f.queries)-1], len(f.projects)
}

// fakeEmbedGSC answers Search Console reads with a fixed error or snapshot.
type fakeEmbedGSC struct {
	mu       sync.Mutex
	err      error
	projects []uuid.UUID
	queries  []embeds.SearchConsoleQuery
}

func (f *fakeEmbedGSC) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeEmbedGSC) ReadSearchConsolePerformance(_ context.Context, projectID uuid.UUID, q embeds.SearchConsoleQuery) (embeds.SearchConsoleSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.projects = append(f.projects, projectID)
	f.queries = append(f.queries, q)
	if f.err != nil {
		return nil, f.err
	}
	return embeds.SearchConsoleSnapshot{"ok": true, "connected": true, "rows": []any{}}, nil
}

func (f *fakeEmbedGSC) last() (uuid.UUID, embeds.SearchConsoleQuery) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.projects[len(f.projects)-1], f.queries[len(f.queries)-1]
}

type embedsHTTPEnv struct {
	ctx     context.Context
	bundle  *db.Bundle
	projSvc *projects.Service
	embeds  *embeds.Service
	clk     *fakeclock.Clock
	rank    *fakeEmbedRank
	gsc     *fakeEmbedGSC
	srv     *httpserver.Server
	handler http.Handler
	cookie  *http.Cookie
	logs    *g6LogBuffer
	project projects.Project
}

// newEmbedsHTTPEnv wires a SQLite bundle, the real embeds service (fakeclock
// limiter) and the real ui.WidgetFS() placeholder. withGSC false leaves the
// Search Console source unset, so it reads as not configured.
func newEmbedsHTTPEnv(t *testing.T, withGSC bool) *embedsHTTPEnv {
	t.Helper()
	ctx := context.Background()
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = testutil.NewTempSQLitePath(t)
	cfg.External.GoogleOAuth.ClientSecret = embedTestSecret
	bundle, err := db.Open(openCtx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open sqlite: %v", err)
	}
	t.Cleanup(bundle.Close)

	clk := fakeclock.New(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	projSvc := projects.NewService(bundle.Projects)
	rank := &fakeEmbedRank{}
	gscFake := &fakeEmbedGSC{}
	var gscSource embeds.SearchConsoleSource
	if withGSC {
		gscSource = gscFake
	}
	svc := embeds.NewService(embeds.ServiceDeps{
		Repo:     bundle.Embeds,
		Projects: projSvc,
		Data:     embeds.NewDataReader(rank, gscSource),
		Limiter:  embeds.NewRateLimiter(embeds.DefaultRateLimit, embeds.DefaultRateWindow, clk.Now),
		Now:      clk.Now,
	})

	logs := &g6LogBuffer{}
	srv := newTestServer(t, httpserver.Options{
		Config:   cfg,
		Logger:   slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Projects: projSvc,
		Embeds:   svc,
	})
	env := &embedsHTTPEnv{
		ctx:     ctx,
		bundle:  bundle,
		projSvc: projSvc,
		embeds:  svc,
		clk:     clk,
		rank:    rank,
		gsc:     gscFake,
		srv:     srv,
		handler: srv.Handler(),
		logs:    logs,
		cookie:  exchangeSessionCookie(t, srv.Handler(), srv.BootstrapToken()),
	}
	env.project = env.newProject(t, "Embeds A")
	return env
}

func (e *embedsHTTPEnv) newProject(t *testing.T, name string) projects.Project {
	t.Helper()
	dom, country, lang, loc := "example.com", "US", "en", 2840
	proj, err := e.projSvc.Create(e.ctx, projects.CreateProjectInput{
		Name: name, Domain: &dom, DefaultCountry: &country, LocationCode: &loc, DefaultLanguage: &lang,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return proj
}

// createEmbed mints an embed through the service and returns its id and raw token.
func (e *embedsHTTPEnv) createEmbed(t *testing.T, projectID uuid.UUID, w embeds.WidgetType, title string) (uuid.UUID, string) {
	t.Helper()
	res, err := e.embeds.Create(e.ctx, embeds.CreateInput{ProjectID: projectID, WidgetType: w, Title: title})
	if err != nil {
		t.Fatalf("create embed: %v", err)
	}
	return res.Embed.ID, res.Token
}

// send issues a request on the loopback Host; mutate may change anything.
func (e *embedsHTTPEnv) send(t *testing.T, method, path string, cookie *http.Cookie, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, "http://127.0.0.1:7810"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, "http://127.0.0.1:7810"+path, nil)
	}
	req.Host = "127.0.0.1:7810"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *embedsHTTPEnv) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	return e.send(t, http.MethodGet, path, nil, "", nil)
}

func withOrigin(origin string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Origin", origin) }
}

// assertExactHeaders fails unless the response carries exactly want, one value each.
func assertExactHeaders(t *testing.T, what string, rec *httptest.ResponseRecorder, want map[string]string) {
	t.Helper()
	got := rec.Result().Header
	if len(got) != len(want) {
		t.Fatalf("%s header set = %v, want exactly %v", what, got, want)
	}
	for k, v := range want {
		if vals := got.Values(k); len(vals) != 1 || vals[0] != v {
			t.Fatalf("%s header %s = %q, want %q (all=%v)", what, k, vals, v, got)
		}
	}
}

func assertUnavailable(t *testing.T, what string, rec *httptest.ResponseRecorder, method string) {
	t.Helper()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("%s status = %d, want 404 (body=%q)", what, rec.Code, truncateForLog(rec.Body.String()))
	}
	assertExactHeaders(t, what, rec, embedUnavailableHeaders)
	wantBody := embeds.UnavailableBody
	if method == http.MethodHead {
		wantBody = ""
	}
	if rec.Body.String() != wantBody {
		t.Fatalf("%s body = %q, want %q", what, rec.Body.String(), wantBody)
	}
}

func decodeEmbedObject(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) map[string]json.RawMessage {
	t.Helper()
	return decodeReportObject(t, rec, wantStatus)
}

func TestEmbedPage_PlaceholderNonceAndHeaders(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, false)
	embedID, token := env.createEmbed(t, env.project.ID, embeds.WidgetRankOverview, `Client </script> Rank & Overview`)

	nonces := map[string]bool{}
	for i, mutate := range []func(*http.Request){
		nil,
		withOrigin("null"),
		withOrigin("https://dashboard.example"),
		func(r *http.Request) { r.AddCookie(env.cookie) },
	} {
		rec := env.send(t, http.MethodGet, "/e/"+token+"?token="+env.srv.BootstrapToken(), nil, "", mutate)
		what := fmt.Sprintf("GET /e #%d", i)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200 (body=%q)", what, rec.Code, truncateForLog(rec.Body.String()))
		}
		csp := rec.Header().Get("Content-Security-Policy")
		m := embedPageCSPPattern.FindStringSubmatch(csp)
		if m == nil {
			t.Fatalf("%s CSP = %q, want the exact embed page policy", what, csp)
		}
		nonce := m[1]
		if nonces[nonce] {
			t.Fatalf("%s nonce %q repeated across requests", what, nonce)
		}
		nonces[nonce] = true
		assertExactHeaders(t, what, rec, map[string]string{
			"Content-Type":            "text/html; charset=utf-8",
			"Content-Security-Policy": csp,
			"Referrer-Policy":         "no-referrer",
			"X-Content-Type-Options":  "nosniff",
			"X-Robots-Tag":            "noindex, nofollow",
			"Cache-Control":           "private, no-store",
		})
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("%s set cookies %v", what, rec.Result().Cookies())
		}

		body := rec.Body.String()
		if n := strings.Count(body, nonce); n != 1 {
			t.Fatalf("%s nonce occurs %d times in body, want 1", what, n)
		}
		if n := len(scriptNonceAttrPattern.FindAllStringIndex(body, -1)); n != 1 {
			t.Fatalf("%s body has %d nonce attributes, want 1", what, n)
		}
		moduleTag := `<script type="module" nonce="` + nonce + `">`
		if !strings.Contains(body, moduleTag) {
			t.Fatalf("%s body lacks %q:\n%s", what, moduleTag, body)
		}
		if strings.Contains(body, "LAB_") || strings.Contains(body, "</script> Rank") {
			t.Fatalf("%s body carries a legacy global or an unescaped title:\n%s", what, body)
		}
		start := strings.Index(body, embeds.DataScriptOpen)
		end := strings.Index(body, "</script>"+moduleTag)
		if start < 0 || end < start {
			t.Fatalf("%s data block missing or not directly before the module tag:\n%s", what, body)
		}
		var host map[string]any
		if err := json.Unmarshal([]byte(body[start+len(embeds.DataScriptOpen):end]), &host); err != nil {
			t.Fatalf("%s decode data block: %v", what, err)
		}
		for k, v := range map[string]any{
			"mode": "embed", "read_only": true, "token": token, "embed_id": embedID.String(),
			"widget_type": "rank_overview", "title": `Client </script> Rank & Overview`, "data_url": "/e/" + token + "/data",
		} {
			if host[k] != v {
				t.Fatalf("%s data block %s = %v, want %v", what, k, host[k], v)
			}
		}
	}

	head := env.send(t, http.MethodHead, "/e/"+token, nil, "", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD /e = %d with %d body bytes, want 200 and empty", head.Code, head.Body.Len())
	}
	if !embedPageCSPPattern.MatchString(head.Header().Get("Content-Security-Policy")) || len(head.Result().Header) != 6 {
		t.Fatalf("HEAD /e headers = %v", head.Result().Header)
	}
	if strings.Contains(env.logs.String(), token) {
		t.Fatalf("logs leaked the embed token:\n%s", env.logs.String())
	}
}

func TestEmbedRoutes_Uniform404AllMethods(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, true)
	revokedID, revoked := env.createEmbed(t, env.project.ID, embeds.WidgetRankOverview, "Revoked")
	if _, err := env.embeds.Revoke(env.ctx, env.project.ID, revokedID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	other := env.newProject(t, "Embeds archived")
	_, archived := env.createEmbed(t, other.ID, embeds.WidgetRankOverview, "Archived")
	if _, err := env.projSvc.Archive(env.ctx, other.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}

	tokens := map[string]string{
		"short":            "abc",
		"unknown":          strings.Repeat("Zz", 16),
		"bad charset":      strings.Repeat("a", 31) + "!",
		"33 chars":         strings.Repeat("a", 33),
		"revoked":          revoked,
		"archived project": archived,
	}
	methods := []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}
	origins := map[string]func(*http.Request){
		"no origin":   nil,
		"evil origin": withOrigin("https://evil.example"),
		"null origin": withOrigin("null"),
	}
	for name, tok := range tokens {
		for _, suffix := range []string{"", "/data"} {
			for _, method := range methods {
				for oname, mutate := range origins {
					what := fmt.Sprintf("%s %s /e/<%s>%s", oname, method, name, suffix)
					rec := env.send(t, method, "/e/"+tok+suffix+"?action=save_keywords&project_id="+env.project.ID.String(), env.cookie, `{"x":1}`, mutate)
					assertUnavailable(t, what, rec, method)
				}
			}
		}
	}
	if _, _, n := env.rank.last(); n != 0 {
		t.Fatalf("rank source read %d times for unusable tokens", n)
	}
	logs := env.logs.String()
	for _, tok := range []string{revoked, archived, strings.Repeat("Zz", 16)} {
		if strings.Contains(logs, tok) {
			t.Fatalf("logs leaked an embed token:\n%s", logs)
		}
	}
}

func TestEmbedsHTTP_ArchivedProjectAndRevokedTokenUniform404(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, true)
	env.newProject(t, "Keeper") // the only active project cannot be archived
	embedID, token := env.createEmbed(t, env.project.ID, embeds.WidgetRankOverview, "Lifecycle")

	expect := func(step string, want int) {
		t.Helper()
		for _, p := range []string{"/e/" + token, "/e/" + token + "/data"} {
			rec := env.get(t, p)
			if want == http.StatusNotFound {
				assertUnavailable(t, step+" "+p, rec, http.MethodGet)
				continue
			}
			if rec.Code != want {
				t.Fatalf("%s %s = %d, want %d (body=%q)", step, p, rec.Code, want, truncateForLog(rec.Body.String()))
			}
		}
	}
	expect("valid", http.StatusOK)
	if _, err := env.projSvc.Archive(env.ctx, env.project.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	expect("archived", http.StatusNotFound)
	if _, err := env.projSvc.Restore(env.ctx, env.project.ID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	expect("restored", http.StatusOK)
	if _, err := env.embeds.Revoke(env.ctx, env.project.ID, embedID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	expect("revoked", http.StatusNotFound)
	if _, err := env.projSvc.Archive(env.ctx, env.project.ID); err != nil {
		t.Fatalf("archive again: %v", err)
	}
	if _, err := env.projSvc.Restore(env.ctx, env.project.ID); err != nil {
		t.Fatalf("restore again: %v", err)
	}
	expect("revoked after restore", http.StatusNotFound)
}

func TestEmbedData_ReadOnlyGateOrder(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, true)
	_, token := env.createEmbed(t, env.project.ID, embeds.WidgetRankOverview, "Gates")
	data := "/e/" + token + "/data"

	// Host check first: a non-loopback Host is 403 for valid and invalid tokens alike.
	for _, p := range []string{data, "/e/" + token, "/e/abc/data", "/e/abc"} {
		rec := env.send(t, http.MethodGet, p, nil, "", func(r *http.Request) { r.Host = "evil.example" })
		if rec.Code != http.StatusForbidden {
			t.Fatalf("evil Host %s = %d, want 403", p, rec.Code)
		}
	}

	// Origin: null on the loopback Host is allowed.
	rec := env.send(t, http.MethodGet, data, nil, "", withOrigin("null"))
	if rec.Code != http.StatusOK {
		t.Fatalf("Origin null GET = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	assertExactHeaders(t, "data 200", rec, embedDataOKHeaders)
	if len(rec.Result().Cookies()) != 0 {
		t.Fatalf("data 200 set cookies")
	}

	// Method gate: writes are 403 EMBED_WRITE_FORBIDDEN on /data and on the page (D15).
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		got := env.send(t, method, data, env.cookie, `{"keywords":["x"]}`, withOrigin("https://evil.example"))
		envelope := assertErrorEnvelope(t, got, http.StatusForbidden, "EMBED_WRITE_FORBIDDEN")
		if envelope.Error != "embed data endpoint is strictly read-only" {
			t.Fatalf("%s /data error = %q", method, envelope.Error)
		}
		if got.Header().Get("Cache-Control") != "private, no-store" || got.Header().Get("Set-Cookie") != "" {
			t.Fatalf("%s /data headers = %v", method, got.Header())
		}
	}
	assertErrorEnvelope(t, env.send(t, http.MethodPost, "/e/"+token, nil, "", nil), http.StatusForbidden, "EMBED_WRITE_FORBIDDEN")

	// Action allowlist.
	assertErrorEnvelope(t, env.get(t, data+"?action=save_keywords"), http.StatusForbidden, "EMBED_ACTION_FORBIDDEN")
	assertErrorEnvelope(t, env.get(t, data+"?action=delete_project"), http.StatusForbidden, "EMBED_ACTION_FORBIDDEN")
	assertErrorEnvelope(t, env.get(t, data+"?action=serp_results"), http.StatusForbidden, "EMBED_WIDGET_MISMATCH")
	assertErrorEnvelope(t, env.get(t, data+"?action=search_console_performance"), http.StatusForbidden, "EMBED_WIDGET_MISMATCH")
	assertErrorEnvelope(t, env.get(t, data+"?action=get_report"), http.StatusNotFound, "EMBED_ACTION_NOT_FOUND")
	assertErrorEnvelope(t, env.get(t, data+"?limit=0"), http.StatusBadRequest, "VALIDATION_ERROR")

	// project_id is never trusted.
	other := env.newProject(t, "Other")
	rec = env.get(t, data+"?action=rank_overview&project_id="+other.ID.String()+"&device=mobile&limit=7")
	if rec.Code != http.StatusOK {
		t.Fatalf("pinned read = %d (body=%q)", rec.Code, rec.Body.String())
	}
	pid, q, _ := env.rank.last()
	if pid != env.project.ID || q.Device != "mobile" || q.Limit != 7 {
		t.Fatalf("rank read project=%s query=%+v, want project %s mobile 7", pid, q, env.project.ID)
	}

	// The limiter counts GET/HEAD reads per token hash: 60 per 60s, then 429.
	_, limited := env.createEmbed(t, env.project.ID, embeds.WidgetRankOverview, "Limited")
	ldata := "/e/" + limited + "/data"
	for i := 0; i < embeds.DefaultRateLimit; i++ {
		method := http.MethodGet
		if i%2 == 1 {
			method = http.MethodHead
		}
		if got := env.send(t, method, ldata, nil, "", nil); got.Code != http.StatusOK {
			t.Fatalf("read %d = %d, want 200", i+1, got.Code)
		}
	}
	got := env.get(t, ldata)
	if e := assertErrorEnvelope(t, got, http.StatusTooManyRequests, "RATE_LIMITED"); e.Error != "rate limit exceeded" {
		t.Fatalf("429 error = %q", e.Error)
	}
	// Gate order: the method gate runs before the limiter and the limiter before the action gate.
	assertErrorEnvelope(t, env.send(t, http.MethodPost, ldata, nil, "", nil), http.StatusForbidden, "EMBED_WRITE_FORBIDDEN")
	assertErrorEnvelope(t, env.get(t, ldata+"?action=save_keywords"), http.StatusTooManyRequests, "RATE_LIMITED")
	// The page is not rate limited (D15), and other tokens keep their own budget.
	if got := env.get(t, "/e/"+limited); got.Code != http.StatusOK {
		t.Fatalf("page while data is limited = %d, want 200", got.Code)
	}
	if got := env.get(t, data); got.Code != http.StatusOK {
		t.Fatalf("other token while one is limited = %d, want 200", got.Code)
	}
	// An unknown token is still the uniform 404, never 429.
	assertUnavailable(t, "unknown while limited", env.get(t, "/e/"+strings.Repeat("Q", 32)+"/data"), http.MethodGet)
	env.clk.Advance(embeds.DefaultRateWindow)
	if got := env.get(t, ldata); got.Code != http.StatusOK {
		t.Fatalf("read after the window = %d, want 200", got.Code)
	}

	// Search Console queries reach the GSC source parsed and pinned.
	_, gscToken := env.createEmbed(t, env.project.ID, embeds.WidgetSearchConsole, "GSC")
	rec = env.get(t, "/e/"+gscToken+"/data?project_id="+other.ID.String()+"&dimensions=query,page&type=web&date_range=last_28_days&brandedClassification=non_branded&minImpressions=10&startRow=20&limit=50")
	if rec.Code != http.StatusOK {
		t.Fatalf("gsc read = %d (body=%q)", rec.Code, rec.Body.String())
	}
	gpid, gq := env.gsc.last()
	if gpid != env.project.ID || strings.Join(gq.Dimensions, ",") != "query,page" || gq.Type != "web" ||
		gq.DateRange != "last_28_days" || gq.BrandedClassification != "non_branded" || gq.StartRow != 20 || gq.Limit != 50 ||
		gq.MinImpressions == nil || *gq.MinImpressions != 10 {
		t.Fatalf("gsc read project=%s query=%+v", gpid, gq)
	}
	if strings.Contains(env.logs.String(), token) || strings.Contains(env.logs.String(), limited) {
		t.Fatalf("logs leaked an embed token:\n%s", env.logs.String())
	}
}

func TestEmbedData_GSCDisconnectedReturnsOkFalse(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, false)
	_, token := env.createEmbed(t, env.project.ID, embeds.WidgetSearchConsole, "GSC disconnected")
	rec := env.get(t, "/e/"+token+"/data")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	assertExactHeaders(t, "gsc disconnected", rec, embedDataOKHeaders)
	got := decodeEmbedObject(t, rec, http.StatusOK)
	if string(got["ok"]) != "false" || string(got["connected"]) != "false" || string(got["rows"]) != "[]" {
		t.Fatalf("not-connected body = %s", rec.Body.String())
	}
	if _, has := got["connectUrl"]; has || strings.Contains(rec.Body.String(), "connect_url") {
		t.Fatalf("public embed exposed a connect URL: %s", rec.Body.String())
	}
}

func TestEmbedData_UpstreamErrorsSanitized(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, true)
	_, token := env.createEmbed(t, env.project.ID, embeds.WidgetSearchConsole, "GSC errors")
	data := "/e/" + token + "/data"
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"quota", &google.APIError{Sentinel: domain.ErrQuotaExhausted, RetryAfterSeconds: 30, Message: "quota for client " + embedTestSecret}, http.StatusTooManyRequests, "QUOTA_EXHAUSTED"},
		{"5xx", &google.APIError{Sentinel: domain.ErrTransientUpstream, HTTPStatus: 503, Message: "backend " + embedTestSecret}, http.StatusBadGateway, "TRANSIENT_ERROR"},
		{"other", fmt.Errorf("upstream exploded for %s", embedTestSecret), http.StatusInternalServerError, "INTERNAL_ERROR"},
		{"wrapped db", fmt.Errorf("%w: lookup %s", domain.ErrDatabase, embedTestSecret), http.StatusInternalServerError, "INTERNAL_ERROR"},
	} {
		env.gsc.setErr(tc.err)
		rec := env.get(t, data)
		assertErrorEnvelope(t, rec, tc.status, tc.code)
		if strings.Contains(rec.Body.String(), embedTestSecret) || strings.Contains(rec.Body.String(), token) {
			t.Fatalf("%s: body leaked a secret or the token: %s", tc.name, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "private, no-store" || rec.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
			t.Fatalf("%s: error headers = %v", tc.name, rec.Header())
		}
	}
	logs := env.logs.String()
	if !strings.Contains(logs, "/e/[redacted]/data") {
		t.Fatalf("expected a redacted error log:\n%s", logs)
	}
	if strings.Contains(logs, embedTestSecret) || strings.Contains(logs, token) {
		t.Fatalf("logs leaked a secret or the token:\n%s", logs)
	}
}

func TestEmbedsAPI_ManagementPlane(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, true)
	base := "/api/v1/projects/" + env.project.ID.String() + "/embeds"

	rec := env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"rank_overview","title":"Client rank","config_json":{"device":"mobile"}}`, nil)
	created := decodeEmbedObject(t, rec, http.StatusCreated)
	assertKeys(t, "create", created, "embed", "token", "embed_url")
	token := jsonString(t, created["token"])
	if len(token) != 32 || jsonString(t, created["embed_url"]) != "/e/"+token {
		t.Fatalf("create token/url = %q / %s", token, created["embed_url"])
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	view := subObject(t, created, "embed")
	assertKeys(t, "embed view", view, "id", "project_id", "widget_type", "title", "config_json", "status", "revoked_at", "created_at")
	embedID := jsonString(t, view["id"])
	if jsonString(t, view["status"]) != "active" {
		t.Fatalf("created status = %s", view["status"])
	}
	if got := env.get(t, "/e/"+token); got.Code != http.StatusOK {
		t.Fatalf("created embed page = %d", got.Code)
	}

	created2 := decodeEmbedObject(t, env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"search_console_performance","title":"GSC"}`, nil), http.StatusCreated)
	token2 := jsonString(t, created2["token"])
	embedID2 := jsonString(t, subObject(t, created2, "embed")["id"])

	listEmbeds := func(query string) []map[string]json.RawMessage {
		t.Helper()
		rec := env.send(t, http.MethodGet, base+query, env.cookie, "", nil)
		obj := decodeEmbedObject(t, rec, http.StatusOK)
		assertKeys(t, "list", obj, "embeds")
		for _, secret := range []string{token, token2} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatalf("list leaked a raw token: %s", rec.Body.String())
			}
		}
		var out []map[string]json.RawMessage
		if err := json.Unmarshal(obj["embeds"], &out); err != nil {
			t.Fatalf("decode embeds: %v", err)
		}
		return out
	}
	if got := listEmbeds(""); len(got) != 2 {
		t.Fatalf("list = %d embeds, want 2", len(got))
	}

	revoked := decodeEmbedObject(t, env.send(t, http.MethodPost, base+"/"+embedID+"/revoke", env.cookie, `{}`, nil), http.StatusOK)
	assertKeys(t, "revoke", revoked, "embed", "revoked")
	if !jsonBool(t, revoked["revoked"]) || jsonString(t, subObject(t, revoked, "embed")["status"]) != "revoked" {
		t.Fatalf("revoke body = %v", revoked)
	}
	if strings.Contains(string(revoked["embed"]), token) {
		t.Fatalf("revoke leaked the token")
	}
	assertUnavailable(t, "revoked page", env.get(t, "/e/"+token), http.MethodGet)
	// Revoke is idempotent, with or without a body.
	decodeEmbedObject(t, env.send(t, http.MethodPost, base+"/"+embedID+"/revoke", env.cookie, "", nil), http.StatusOK)

	deleted := decodeEmbedObject(t, env.send(t, http.MethodDelete, base+"/"+embedID2, env.cookie, "", nil), http.StatusOK)
	if !jsonBool(t, deleted["revoked"]) || jsonString(t, subObject(t, deleted, "embed")["status"]) != "revoked" {
		t.Fatalf("delete body = %v", deleted)
	}
	assertUnavailable(t, "deleted data", env.get(t, "/e/"+token2+"/data"), http.MethodGet)

	if got := listEmbeds(""); len(got) != 0 {
		t.Fatalf("active list = %d embeds, want 0", len(got))
	}
	all := listEmbeds("?include_revoked=true")
	if len(all) != 2 {
		t.Fatalf("include_revoked list = %d, want 2", len(all))
	}
	ids := []string{jsonString(t, all[0]["id"]), jsonString(t, all[1]["id"])}
	sort.Strings(ids)
	want := []string{embedID, embedID2}
	sort.Strings(want)
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("include_revoked ids = %v, want %v", ids, want)
	}

	// Validation, auth and guard failures.
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"map_tiles","title":"x"}`, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"rank_overview","title":""}`, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"rank_overview","title":"x","config_json":{"date_range":"last_7_days"}}`, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"rank_overview","title":"x","config_json":[1]}`, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base, env.cookie, `{"widget_type":"rank_overview","title":"x","token":"y"}`, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base+"/"+embedID+"/revoke", env.cookie, `{"why":"x"}`, nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodGet, base+"?include_revoked=maybe", env.cookie, "", nil), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.send(t, http.MethodPost, base+"/"+uuid.NewString()+"/revoke", env.cookie, "", nil), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.send(t, http.MethodGet, "/api/v1/projects/"+uuid.NewString()+"/embeds", env.cookie, "", nil), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.send(t, http.MethodGet, "/api/v1/projects/not-a-uuid/embeds", env.cookie, "", nil), http.StatusBadRequest, "VALIDATION_ERROR")
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, base, ""},
		{http.MethodPost, base, `{"widget_type":"rank_overview","title":"x"}`},
		{http.MethodPost, base + "/" + embedID + "/revoke", ""},
		{http.MethodDelete, base + "/" + embedID, ""},
	} {
		assertErrorEnvelope(t, env.send(t, tc.method, tc.path, nil, tc.body, nil), http.StatusUnauthorized, "UNAUTHORIZED")
		assertErrorEnvelope(t, env.send(t, tc.method, tc.path, env.cookie, tc.body, withOrigin("null")), http.StatusForbidden, "FORBIDDEN")
	}
	if strings.Contains(env.logs.String(), token) || strings.Contains(env.logs.String(), token2) {
		t.Fatalf("logs leaked an embed token:\n%s", env.logs.String())
	}
}

func TestNewServer_FailsFastWithoutWidgetModuleScript(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = testutil.NewTempSQLitePath(t)
	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open sqlite: %v", err)
	}
	t.Cleanup(bundle.Close)
	projSvc := projects.NewService(bundle.Projects)
	svc := embeds.NewService(embeds.ServiceDeps{Repo: bundle.Embeds, Projects: projSvc, Now: time.Now})

	noModule := fstest.MapFS{"index.html": {Data: []byte(`<!doctype html><html><body><div id="widget-root"></div><script>1</script></body></html>`)}}
	missing := fstest.MapFS{}

	_, err = httpserver.New(httpserver.WithWidgetFSForTest(httpserver.Options{Embeds: svc}, noModule))
	if !errors.Is(err, embeds.ErrModuleScriptMissing) {
		t.Fatalf("New with a module-less widget = %v, want ErrModuleScriptMissing", err)
	}
	if _, err := httpserver.New(httpserver.WithWidgetFSForTest(httpserver.Options{Embeds: svc}, missing)); err == nil {
		t.Fatalf("New with no widget index.html succeeded, want an error")
	}
	// Without Embeds the widget is never read or validated.
	for name, fsys := range map[string]fstest.MapFS{"no module": noModule, "missing": missing} {
		if _, err := httpserver.New(httpserver.WithWidgetFSForTest(httpserver.Options{}, fsys)); err != nil {
			t.Fatalf("New without Embeds (%s widget) = %v, want success", name, err)
		}
	}
	// The real embedded placeholder carries the module tag.
	if _, err := httpserver.New(httpserver.Options{Embeds: svc}); err != nil {
		t.Fatalf("New with the embedded placeholder = %v", err)
	}
}

func TestEmbedRoutes_UnmountedWhenServiceNil(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, httpserver.Options{})
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())
	pid := uuid.NewString()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/projects/" + pid + "/embeds"},
		{http.MethodPost, "/api/v1/projects/" + pid + "/embeds"},
		{http.MethodPost, "/api/v1/projects/" + pid + "/embeds/" + uuid.NewString() + "/revoke"},
		{http.MethodDelete, "/api/v1/projects/" + pid + "/embeds/" + uuid.NewString()},
	} {
		assertErrorEnvelope(t, doJSONRequest(t, h, tc.method, tc.path, cookie, ""), http.StatusNotFound, "NOT_FOUND")
	}
	// Without the service the Origin carve-out is off: /e falls back to the strict guard.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/e/"+strings.Repeat("a", 32), nil)
	req.Host = "127.0.0.1:7810"
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unmounted /e with a hostile Origin = %d, want 403", rec.Code)
	}
}

func TestHandleDomainError_RedactsCapabilityPath(t *testing.T) {
	t.Parallel()
	logs := &g6LogBuffer{}
	srv := newTestServer(t, httpserver.Options{
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	token := "DomainErrTokenAbcdefghijklmnopq"
	shareToken := "ShareErrTokenAbcdefghijklmnopqr"
	for _, p := range []string{"/e/" + token, "/e/" + token + "/data", "/r/share/" + shareToken + "/.."} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810"+p, nil)
		rec := httptest.NewRecorder()
		srv.HandleDomainErrorForTest(rec, req, fmt.Errorf("%w: boom", domain.ErrDatabase))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
	}
	got := logs.String()
	if !strings.Contains(got, "http handler error") || !strings.Contains(got, "/e/[redacted]/data") || !strings.Contains(got, "/r/share/[redacted]") {
		t.Fatalf("expected redacted handler error logs:\n%s", got)
	}
	if strings.Contains(got, token) || strings.Contains(got, shareToken) {
		t.Fatalf("handleDomainError leaked a capability token:\n%s", got)
	}
}

func TestRedactCapabilityPath_RobustShapes(t *testing.T) {
	t.Parallel()
	tok := "CapTokenAbcdefghijklmnopqrstuvw1"
	reportID := uuid.NewString()
	cases := map[string]string{
		// /r/share/<token> in every shape.
		"/r/share/" + tok:                "/r/share/[redacted]",
		"/r/share/" + tok + "/":          "/r/share/[redacted]",
		"/r/share/" + tok + "/..":        "/r/share/[redacted]",
		"/r/share/" + tok + "/../..":     "/r/share/[redacted]",
		"/r/share/" + tok + "/.":         "/r/share/[redacted]",
		"/r/share/" + tok + "/x/y":       "/r/share/[redacted]",
		"/r/share/" + tok + "%2F..":      "/r/share/[redacted]",
		"/r/share/" + tok + "%2f..%2f..": "/r/share/[redacted]",
		"/r/share%2F" + tok:              "/r/share/[redacted]",
		"//r//share//" + tok + "//":      "/r/share/[redacted]",
		"/r/./share/./" + tok:            "/r/share/[redacted]",
		"/x/../r/share/" + tok:           "/x/../r/share/[redacted]",
		"/R/SHARE/" + tok + "/..":        "/r/share/[redacted]",
		// /e/<token> in every shape.
		"/e/" + tok:              "/e/[redacted]",
		"/e/" + tok + "/":        "/e/[redacted]",
		"/e/" + tok + "/..":      "/e/[redacted]",
		"/e/" + tok + "/.":       "/e/[redacted]",
		"/e/" + tok + "/a/b":     "/e/[redacted]",
		"/e/" + tok + "%2F..":    "/e/[redacted]",
		"/e%2F" + tok:            "/e/[redacted]",
		"//e//" + tok:            "/e/[redacted]",
		"/./e/./" + tok + "/../": "/e/[redacted]",
		// /e/<token>/data in every shape.
		"/e/" + tok + "/data":          "/e/[redacted]/data",
		"/e/" + tok + "/data/":         "/e/[redacted]/data",
		"/e/" + tok + "//data":         "/e/[redacted]/data",
		"/e/" + tok + "/./data":        "/e/[redacted]/data",
		"/e/" + tok + "%2Fdata":        "/e/[redacted]/data",
		"/e/" + tok + "%2fdata%2f":     "/e/[redacted]/data",
		"//e//" + tok + "//data//":     "/e/[redacted]/data",
		"/E/" + tok + "/Data":          "/e/[redacted]/data",
		"/e/" + tok + "/data/..":       "/e/[redacted]",
		"/e/" + tok + "/data/../..":    "/e/[redacted]",
		"/e/" + tok + "/data/x":        "/e/[redacted]",
		"/e/" + tok + "/data%2F..%2F.": "/e/[redacted]",
		// Encoded dot segments before the token (routed by chi on RawPath).
		"/e/..%2F" + tok:                "/e/[redacted]",
		"/e/%2e%2e%2F" + tok:            "/e/[redacted]",
		"/e/%2E%2E%2f" + tok + "/data":  "/e/[redacted]",
		"/e/../" + tok:                  "/e/[redacted]",
		"/r/share/..%2F" + tok:          "/r/share/[redacted]",
		"/r/share/../" + tok:            "/r/share/[redacted]",
		"/r/share/%2e%2e/" + tok + "/x": "/r/share/[redacted]",
		// Unrouted shapes fail closed: a prefix at any depth, multi-encoding, backslashes.
		"/x/e/" + tok:                       "/x/e/[redacted]",
		"/x/E/" + tok + "/data":             "/x/e/[redacted]/data",
		"/x/%252e%252e/e/" + tok:            "/x/../e/[redacted]",
		"/x/%25252e%25252e/e/" + tok:        "/x/../e/[redacted]",
		"/e\\" + tok:                        "/e/[redacted]",
		"/e%5C" + tok:                       "/e/[redacted]",
		"/e%255c" + tok + "%255Cdata":       "/e/[redacted]/data",
		"\\e\\" + tok:                       "/e/[redacted]",
		"/e%25252F" + tok:                   "/e/[redacted]",
		"/api/v1/projects/p/r/share/" + tok: "/api/v1/projects/p/r/share/[redacted]",
		"/r/x/../share/" + tok:              "/r/share/[redacted]",
		"/e" + "%" + strings.Repeat("25", 12) + "2F" + tok: "/[redacted]",
		// Negative cases: no capability prefix, so the path is logged as is.
		"/r/" + reportID + "/print":                               "/r/" + reportID + "/print",
		"/api/v1/projects/" + reportID + "/reports/" + reportID:   "/api/v1/projects/" + reportID + "/reports/" + reportID,
		"/api/v1/projects/" + reportID + "/keywords/research":     "/api/v1/projects/" + reportID + "/keywords/research",
		"/api/v1/projects/" + reportID + "/saved-keywords/export": "/api/v1/projects/" + reportID + "/saved-keywords/export",
		"/api/v1/projects/a%2Fb/reports":                          "/api/v1/projects/a%2Fb/reports",
		"/assets/index-abc.js":                                    "/assets/index-abc.js",
		"/r/shared/x":                                             "/r/shared/x",
		"/er/x":                                                   "/er/x",
		"/share/e2/x":                                             "/share/e2/x",
		"/x/e":                                                    "/x/e",
		// Paths without a capability token stay unchanged.
		"/r/" + reportID:            "/r/" + reportID,
		"/r/share":                  "/r/share",
		"/r/share/":                 "/r/share/",
		"/e":                        "/e",
		"/e/":                       "/e/",
		"/embeds":                   "/embeds",
		"/api/v1/projects/x/embeds": "/api/v1/projects/x/embeds",
		"/report-widgets/v1.js":     "/report-widgets/v1.js",
		"/":                         "/",
	}
	for in, want := range cases {
		got := httpserver.RedactCapabilityPathForTest(in)
		if got != want {
			t.Errorf("redactCapabilityPath(%q) = %q, want %q", in, got, want)
		}
		if want != in && strings.Contains(got, tok) {
			t.Errorf("redactCapabilityPath(%q) leaked the token: %q", in, got)
		}
	}
}

// TestRequestLogger_RedactsEncodedCapabilityPaths drives real requests whose
// RawPath differs from Path (chi routes on RawPath) and unrouted shapes, and
// proves a live embed token never reaches the access log.
func TestRequestLogger_RedactsEncodedCapabilityPaths(t *testing.T) {
	t.Parallel()
	env := newEmbedsHTTPEnv(t, true)
	_, token := env.createEmbed(t, env.project.ID, embeds.WidgetRankOverview, "Encoded")

	routed := []string{
		"/e/..%2F" + token,
		"/e/%2e%2e%2F" + token,
		"/e/%2e%2e%2F" + token + "/data",
		"/e/" + token + "%2Fdata",
	}
	for _, target := range routed {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810"+target, nil)
		req.Host = "127.0.0.1:7810"
		if req.URL.RawPath == "" {
			t.Fatalf("%s: RawPath not populated (Path=%q)", target, req.URL.Path)
		}
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		// chi routes these to the embed handlers, whose token-first gate answers the uniform 404.
		assertUnavailable(t, "routed encoded "+target, rec, http.MethodGet)
	}

	unrouted := []string{
		"/r/share/..%2F" + token,
		"/x/e/" + token,
		"/x/%252e%252e/e/" + token,
		"/e%5C" + token,
	}
	for _, target := range unrouted {
		env.send(t, http.MethodGet, target, nil, "", nil)
	}
	// A backslash cannot be sent through httptest.NewRequest, so set it on the parsed URL.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/", nil)
	req.Host = "127.0.0.1:7810"
	req.URL.Path = "/e\\" + token
	env.handler.ServeHTTP(httptest.NewRecorder(), req)

	logs := env.logs.String()
	if strings.Contains(logs, token) {
		t.Fatalf("access log leaked the embed token:\n%s", logs)
	}
	if n := strings.Count(logs, "[redacted]"); n < len(routed)+len(unrouted)+1 {
		t.Fatalf("access log has %d redactions, want at least %d:\n%s", n, len(routed)+len(unrouted)+1, logs)
	}
}
