package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// reportMetadataWireKeys and reportTemplateWireKeys pin the exact snake_case
// REST keys of reports.ReportMetadata and reports.ReportTemplate.
var (
	reportMetadataWireKeys = []string{
		"created_at", "created_by", "description", "id", "project_id", "shared",
		"shared_at", "size_bytes", "skill", "template_id", "title", "updated_at",
	}
	reportTemplateWireKeys = []string{
		"created_at", "created_by", "description", "html_template", "id", "instructions",
		"is_builtin", "name", "project_id", "updated_at",
	}
)

const testReportHTML = `<!doctype html><html><head><title>Q4</title></head><body><h1>Pipeline SEO</h1><details><summary>More</summary>x</details></body></html>`

// dashProjectReader adapts projects.Service to dashboard.ProjectReader for the
// HTTP tests (the production adapter belongs to the composition root).
type dashProjectReader struct{ svc *projects.Service }

func (d dashProjectReader) GetActiveProject(ctx context.Context, id uuid.UUID) (dashboard.ProjectMeta, error) {
	p, err := d.svc.Get(ctx, id, false)
	if err != nil {
		return dashboard.ProjectMeta{}, err
	}
	return dashboard.ProjectMeta{
		ID: p.ID, Name: p.Name, BrandName: p.BrandName, Domain: p.Domain,
		DefaultCountry: p.DefaultCountry, LocationCode: p.LocationCode, DefaultLanguage: p.DefaultLanguage,
	}, nil
}

type countingAuditReader struct{ calls atomic.Int32 }

func (c *countingAuditReader) ReadAuditSummary(context.Context, dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AuditSummary, error) {
	c.calls.Add(1)
	return dashboard.CardStatusOK, &dashboard.AuditSummary{Status: "completed", PagesCrawled: 3}, nil
}

type countingRankReader struct{ calls atomic.Int32 }

func (c *countingRankReader) ReadRankSummary(context.Context, dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.RankSummary, error) {
	c.calls.Add(1)
	return dashboard.CardStatusOK, &dashboard.RankSummary{TrackersCount: 1}, nil
}

type reportsHTTPEnv struct {
	ctx       context.Context
	bundle    *db.Bundle
	projSvc   *projects.Service
	reports   *reports.Service
	templates *reports.TemplateService
	audit     *countingAuditReader
	rank      *countingRankReader
	srv       *httpserver.Server
	handler   http.Handler
	cookie    *http.Cookie
	logs      *g6LogBuffer
	project   projects.Project
}

func newReportsHTTPEnv(t *testing.T) *reportsHTTPEnv {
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
	projSvc := projects.NewService(bundle.Projects)
	reportSvc := reports.NewService(reports.ServiceDeps{
		Repo:      bundle.Reports,
		Templates: bundle.ReportTemplates,
		Projects:  projSvc,
		MasterKey: bytes.Repeat([]byte{0x42}, 32),
		Now:       clk.Now,
	})
	templateSvc := reports.NewTemplateService(bundle.ReportTemplates, projSvc, clk.Now)
	audit := &countingAuditReader{}
	rank := &countingRankReader{}
	dashSvc := dashboard.NewService(dashboard.Deps{
		Projects: dashProjectReader{svc: projSvc},
		Claims:   bundle.Claims,
		Cache:    filecache.New(t.TempDir(), filecache.WithClock(clk.Now)),
		Audit:    audit,
		Rank:     rank,
		Now:      clk.Now,
	})

	logs := &g6LogBuffer{}
	srv := newTestServer(t, httpserver.Options{
		Logger:          slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Projects:        projSvc,
		Dashboard:       dashSvc,
		Reports:         reportSvc,
		ReportTemplates: templateSvc,
	})
	env := &reportsHTTPEnv{
		ctx:       ctx,
		bundle:    bundle,
		projSvc:   projSvc,
		reports:   reportSvc,
		templates: templateSvc,
		audit:     audit,
		rank:      rank,
		srv:       srv,
		handler:   srv.Handler(),
		logs:      logs,
		cookie:    exchangeSessionCookie(t, srv.Handler(), srv.BootstrapToken()),
	}
	env.project = env.newProject(t, "Reports A")
	return env
}

func (e *reportsHTTPEnv) newProject(t *testing.T, name string) projects.Project {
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

func (e *reportsHTTPEnv) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, e.handler, method, path, e.cookie, body)
}

// raw sends a request with full control over cookie, Host and Origin.
func (e *reportsHTTPEnv) raw(t *testing.T, method, path string, cookie *http.Cookie, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+path, nil)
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

func (e *reportsHTTPEnv) projectPath(projectID uuid.UUID, suffix string) string {
	return "/api/v1/projects/" + projectID.String() + suffix
}

func decodeReportObject(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) map[string]json.RawMessage {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%q)", rec.Code, wantStatus, truncateForLog(rec.Body.String()))
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode JSON object: %v (body=%q)", err, truncateForLog(rec.Body.String()))
	}
	return out
}

func truncateForLog(s string) string {
	if len(s) > 600 {
		return s[:600] + "..."
	}
	return s
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func assertKeys(t *testing.T, what string, m map[string]json.RawMessage, want ...string) {
	t.Helper()
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	got := sortedKeys(m)
	if strings.Join(got, ",") != strings.Join(sorted, ",") {
		t.Fatalf("%s keys = %v, want %v", what, got, sorted)
	}
}

func subObject(t *testing.T, m map[string]json.RawMessage, key string) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal(m[key], &out); err != nil {
		t.Fatalf("decode %q: %v (raw=%s)", key, err, m[key])
	}
	return out
}

func jsonString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode string: %v (raw=%s)", err, raw)
	}
	return s
}

func jsonInt(t *testing.T, raw json.RawMessage) int {
	t.Helper()
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatalf("decode int: %v (raw=%s)", err, raw)
	}
	return n
}

func jsonBool(t *testing.T, raw json.RawMessage) bool {
	t.Helper()
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("decode bool: %v (raw=%s)", err, raw)
	}
	return b
}

// reportBody builds a report JSON body without HTML escaping, so the wire size
// is predictable.
func reportBody(t *testing.T, fields map[string]any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		t.Fatalf("encode body: %v", err)
	}
	return buf.String()
}

func (e *reportsHTTPEnv) createReport(t *testing.T, title, html string) uuid.UUID {
	t.Helper()
	rec := e.do(t, http.MethodPost, e.projectPath(e.project.ID, "/reports"), reportBody(t, map[string]any{"title": title, "html": html}))
	out := decodeReportObject(t, rec, http.StatusCreated)
	id, err := uuid.Parse(jsonString(t, subObject(t, out, "report")["id"]))
	if err != nil {
		t.Fatalf("parse report id: %v", err)
	}
	return id
}

func (e *reportsHTTPEnv) shareReport(t *testing.T, id uuid.UUID, body string) (token string, already bool) {
	t.Helper()
	rec := e.do(t, http.MethodPost, e.projectPath(e.project.ID, "/reports/"+id.String()+"/share"), body)
	out := decodeReportObject(t, rec, http.StatusOK)
	assertKeys(t, "share response", out, "report", "share_token", "share_url", "already_shared")
	token = jsonString(t, out["share_token"])
	if len(token) != 32 {
		t.Fatalf("share_token length = %d, want 32", len(token))
	}
	if got := jsonString(t, out["share_url"]); got != "/r/share/"+token {
		t.Fatalf("share_url = %q, want /r/share/<token>", got)
	}
	assertKeys(t, "share report", subObject(t, out, "report"), reportMetadataWireKeys...)
	if !jsonBool(t, subObject(t, out, "report")["shared"]) {
		t.Fatal("shared report metadata must carry shared=true")
	}
	return token, jsonBool(t, out["already_shared"])
}

func TestDashboardAPI_GetRefreshAndValidation(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	dashPath := env.projectPath(env.project.ID, "/dashboard")

	assertErrorEnvelope(t, env.raw(t, http.MethodGet, dashPath, nil, nil), http.StatusUnauthorized, "UNAUTHORIZED")
	assertErrorEnvelope(t, env.raw(t, http.MethodPost, dashPath+"/refresh", nil, nil), http.StatusUnauthorized, "UNAUTHORIZED")

	out := decodeReportObject(t, env.do(t, http.MethodGet, dashPath, ""), http.StatusOK)
	assertKeys(t, "dashboard", out, "project", "cards", "generated_at")
	assertKeys(t, "cards", subObject(t, out, "cards"), "audit", "search", "rank", "ai_vis")
	if got := jsonString(t, subObject(t, out, "project")["id"]); got != env.project.ID.String() {
		t.Fatalf("project.id = %q, want %s", got, env.project.ID)
	}
	if got := jsonString(t, subObject(t, subObject(t, out, "cards"), "audit")["status"]); got != "ok" {
		t.Fatalf("audit card status = %q, want ok", got)
	}
	if env.audit.calls.Load() != 1 || env.rank.calls.Load() != 1 {
		t.Fatalf("cold load calls audit=%d rank=%d, want 1/1", env.audit.calls.Load(), env.rank.calls.Load())
	}

	// A fresh cache answers without loading again.
	decodeReportObject(t, env.do(t, http.MethodGet, dashPath, ""), http.StatusOK)
	if env.audit.calls.Load() != 1 {
		t.Fatalf("fresh cache reloaded audit: calls=%d", env.audit.calls.Load())
	}

	// force_refresh=true reaches the service and reloads every card.
	decodeReportObject(t, env.do(t, http.MethodGet, dashPath+"?force_refresh=true", ""), http.StatusOK)
	if env.audit.calls.Load() != 2 || env.rank.calls.Load() != 2 {
		t.Fatalf("force_refresh calls audit=%d rank=%d, want 2/2", env.audit.calls.Load(), env.rank.calls.Load())
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, dashPath+"?force_refresh=maybe", ""), http.StatusBadRequest, "VALIDATION_ERROR")

	// Unknown sections and unknown fields are 400 and load nothing.
	assertErrorEnvelope(t, env.do(t, http.MethodPost, dashPath+"/refresh", `{"sections":["audit","bogus"]}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, dashPath+"/refresh", `{"sections":["audit"],"extra":1}`), http.StatusBadRequest, "VALIDATION_ERROR")
	if env.audit.calls.Load() != 2 {
		t.Fatalf("rejected refresh loaded audit: calls=%d", env.audit.calls.Load())
	}

	// A named section refreshes only that card.
	refreshed := decodeReportObject(t, env.do(t, http.MethodPost, dashPath+"/refresh", `{"sections":["audit"]}`), http.StatusOK)
	assertKeys(t, "refresh", refreshed, "project", "cards", "generated_at")
	if env.audit.calls.Load() != 3 || env.rank.calls.Load() != 2 {
		t.Fatalf("section refresh calls audit=%d rank=%d, want 3/2", env.audit.calls.Load(), env.rank.calls.Load())
	}

	// An empty body (and an empty object) refreshes every card.
	decodeReportObject(t, env.do(t, http.MethodPost, dashPath+"/refresh", ""), http.StatusOK)
	if env.audit.calls.Load() != 4 || env.rank.calls.Load() != 3 {
		t.Fatalf("empty-body refresh calls audit=%d rank=%d, want 4/3", env.audit.calls.Load(), env.rank.calls.Load())
	}
	decodeReportObject(t, env.do(t, http.MethodPost, dashPath+"/refresh", `{}`), http.StatusOK)
	if env.audit.calls.Load() != 5 || env.rank.calls.Load() != 4 {
		t.Fatalf("empty-object refresh calls audit=%d rank=%d, want 5/4", env.audit.calls.Load(), env.rank.calls.Load())
	}

	unknown := env.projectPath(uuid.New(), "/dashboard")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, unknown, ""), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, unknown+"/refresh", ""), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, "/api/v1/projects/not-a-uuid/dashboard", ""), http.StatusBadRequest, "VALIDATION_ERROR")

	archived := env.newProject(t, "Archived dashboard")
	if _, err := env.projSvc.Archive(env.ctx, archived.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, env.projectPath(archived.ID, "/dashboard"), ""), http.StatusNotFound, "NOT_FOUND")

	nullOrigin := env.raw(t, http.MethodGet, dashPath, env.cookie, func(r *http.Request) { r.Header.Set("Origin", "null") })
	assertErrorEnvelope(t, nullOrigin, http.StatusForbidden, "FORBIDDEN")
	nullOriginPost := env.raw(t, http.MethodPost, dashPath+"/refresh", env.cookie, func(r *http.Request) { r.Header.Set("Origin", "null") })
	assertErrorEnvelope(t, nullOriginPost, http.StatusForbidden, "FORBIDDEN")
}

func TestReportsAPI_CRUDShareAndTemplates(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	base := env.projectPath(env.project.ID, "/reports")

	assertErrorEnvelope(t, env.raw(t, http.MethodGet, base, nil, nil), http.StatusUnauthorized, "UNAUTHORIZED")
	assertErrorEnvelope(t, env.raw(t, http.MethodGet, env.projectPath(env.project.ID, "/templates"), nil, nil), http.StatusUnauthorized, "UNAUTHORIZED")

	// Create.
	created := decodeReportObject(t, env.do(t, http.MethodPost, base, reportBody(t, map[string]any{
		"title":       "Q4 pipeline audit",
		"description": "Board summary",
		"html":        testReportHTML,
		"skill":       "seo-report",
		"template_id": reports.BuiltinExecutiveTemplateID,
	})), http.StatusCreated)
	assertKeys(t, "create", created, "report", "created")
	if !jsonBool(t, created["created"]) {
		t.Fatal("create must answer created=true")
	}
	report := subObject(t, created, "report")
	assertKeys(t, "created report", report, reportMetadataWireKeys...)
	if got := jsonString(t, report["created_by"]); got != string(reports.CreatedByUser) {
		t.Fatalf("created_by = %q, want user", got)
	}
	if got := jsonString(t, report["template_id"]); got != reports.BuiltinExecutiveTemplateID {
		t.Fatalf("template_id = %q", got)
	}
	if got := jsonInt(t, report["size_bytes"]); got != len(testReportHTML) {
		t.Fatalf("size_bytes = %d, want %d", got, len(testReportHTML))
	}
	reportID := jsonString(t, report["id"])
	reportPath := base + "/" + reportID

	// List: metadata only.
	listRec := env.do(t, http.MethodGet, base, "")
	list := decodeReportObject(t, listRec, http.StatusOK)
	assertKeys(t, "list", list, "reports", "total_count", "remaining")
	if jsonInt(t, list["total_count"]) != 1 || jsonInt(t, list["remaining"]) != 9999 {
		t.Fatalf("list total/remaining = %s/%s, want 1/9999", list["total_count"], list["remaining"])
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(list["reports"], &items); err != nil || len(items) != 1 {
		t.Fatalf("list reports = %s (err=%v)", list["reports"], err)
	}
	assertKeys(t, "listed report", items[0], reportMetadataWireKeys...)
	for _, banned := range []string{`"html"`, "share_token", "share_url", "Pipeline SEO"} {
		if strings.Contains(listRec.Body.String(), banned) {
			t.Fatalf("list body leaked %s: %s", banned, listRec.Body.String())
		}
	}

	// Detail: no html unless include_html=true.
	detailRec := env.do(t, http.MethodGet, reportPath, "")
	detail := decodeReportObject(t, detailRec, http.StatusOK)
	assertKeys(t, "detail", detail, "report")
	assertKeys(t, "detail report", subObject(t, detail, "report"), reportMetadataWireKeys...)
	withHTML := decodeReportObject(t, env.do(t, http.MethodGet, reportPath+"?include_html=true", ""), http.StatusOK)
	assertKeys(t, "detail with html", withHTML, "report", "html")
	if got := jsonString(t, withHTML["html"]); got != testReportHTML {
		t.Fatalf("include_html html = %q", got)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, reportPath+"?include_html=yes-please", ""), http.StatusBadRequest, "VALIDATION_ERROR")

	// Overwrite through POST with id: 200, created=false, omitted skill/template preserved.
	over := decodeReportObject(t, env.do(t, http.MethodPost, base, reportBody(t, map[string]any{
		"id": reportID, "title": "Q4 pipeline audit v2", "html": testReportHTML,
	})), http.StatusOK)
	assertKeys(t, "overwrite", over, "report", "created")
	if jsonBool(t, over["created"]) {
		t.Fatal("overwrite must answer created=false")
	}
	overReport := subObject(t, over, "report")
	if jsonString(t, overReport["skill"]) != "seo-report" || jsonString(t, overReport["template_id"]) != reports.BuiltinExecutiveTemplateID {
		t.Fatalf("POST overwrite lost skill/template: %s", over["report"])
	}

	// PUT without template_id preserves it; null clears it.
	put := decodeReportObject(t, env.do(t, http.MethodPut, reportPath, reportBody(t, map[string]any{
		"title": "Q4 pipeline audit v3", "html": testReportHTML,
	})), http.StatusOK)
	assertKeys(t, "put", put, "report")
	putReport := subObject(t, put, "report")
	assertKeys(t, "put report", putReport, reportMetadataWireKeys...)
	if jsonString(t, putReport["template_id"]) != reports.BuiltinExecutiveTemplateID || jsonString(t, putReport["skill"]) != "seo-report" {
		t.Fatalf("PUT without template_id/skill must preserve them: %s", put["report"])
	}
	cleared := decodeReportObject(t, env.do(t, http.MethodPut, reportPath, `{"title":"Q4 pipeline audit v3","html":"<html><body>v3</body></html>","template_id":null}`), http.StatusOK)
	clearedReport := subObject(t, cleared, "report")
	if string(clearedReport["template_id"]) != "null" {
		t.Fatalf("PUT template_id:null must clear it, got %s", clearedReport["template_id"])
	}
	if jsonString(t, clearedReport["skill"]) != "seo-report" {
		t.Fatalf("PUT without skill must preserve it: %s", clearedReport["skill"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodPut, reportPath, `{"title":"x","html":"<html></html>","template_id":"not-a-uuid"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPut, base+"/"+uuid.NewString(), `{"title":"ghost","html":"<html></html>"}`), http.StatusNotFound, "NOT_FOUND")

	// Duplicate titles conflict on create and on PUT.
	otherID := env.createReport(t, "Competitor gap", "<html><body>gap</body></html>")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, base, `{"title":"q4 pipeline audit V3","html":"<html></html>"}`), http.StatusConflict, "CONFLICT")
	dup := assertErrorEnvelope(t, env.do(t, http.MethodPut, base+"/"+otherID.String(), `{"title":"Q4 pipeline audit v3","html":"<html></html>"}`), http.StatusConflict, "CONFLICT")
	if !strings.Contains(dup.Error, reportID) {
		t.Fatalf("conflict should name the existing report id: %q", dup.Error)
	}

	// Share: idempotent, rotate, revoke.
	sharePath := reportPath + "/share"
	token1, already := env.shareReport(t, uuid.MustParse(reportID), "")
	if already {
		t.Fatal("first share must answer already_shared=false")
	}
	token1b, already := env.shareReport(t, uuid.MustParse(reportID), `{}`)
	if !already || token1b != token1 {
		t.Fatalf("repeat share = (%v, same token %v), want already_shared=true with the same token", already, token1b == token1)
	}
	sharedDetail := decodeReportObject(t, env.do(t, http.MethodGet, reportPath, ""), http.StatusOK)
	assertKeys(t, "shared detail", sharedDetail, "report", "share_url")
	if jsonString(t, sharedDetail["share_url"]) != "/r/share/"+token1 {
		t.Fatal("detail share_url must be the active link")
	}
	sharedList := env.do(t, http.MethodGet, base, "")
	if strings.Contains(sharedList.Body.String(), token1) || strings.Contains(sharedList.Body.String(), "share_token") {
		t.Fatal("list must never carry the share token")
	}
	token2, already := env.shareReport(t, uuid.MustParse(reportID), `{"rotate":true}`)
	if already || token2 == token1 {
		t.Fatalf("rotate = (already %v, same token %v), want a fresh token", already, token2 == token1)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodPost, sharePath, `{"rotate":"yes"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	revoked := decodeReportObject(t, env.do(t, http.MethodDelete, sharePath, ""), http.StatusOK)
	assertKeys(t, "revoke", revoked, "report", "revoked")
	if !jsonBool(t, revoked["revoked"]) || jsonBool(t, subObject(t, revoked, "report")["shared"]) {
		t.Fatalf("revoke response = %s", revoked["report"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodPost, base+"/"+uuid.NewString()+"/share", ""), http.StatusNotFound, "NOT_FOUND")
	for _, rec := range []*httptest.ResponseRecorder{env.do(t, http.MethodGet, base, ""), env.do(t, http.MethodGet, reportPath, "")} {
		if strings.Contains(rec.Body.String(), "share_token_enc") || strings.Contains(rec.Body.String(), "enc:v1:") {
			t.Fatalf("response leaked the share ciphertext: %s", rec.Body.String())
		}
	}

	// Delete.
	deleted := decodeReportObject(t, env.do(t, http.MethodDelete, reportPath, ""), http.StatusOK)
	assertKeys(t, "delete", deleted, "deleted", "id")
	if !jsonBool(t, deleted["deleted"]) || jsonString(t, deleted["id"]) != reportID {
		t.Fatalf("delete response = %v", deleted)
	}
	assertErrorEnvelope(t, env.do(t, http.MethodGet, reportPath, ""), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.do(t, http.MethodDelete, reportPath, ""), http.StatusNotFound, "NOT_FOUND")

	// Templates.
	tplBase := env.projectPath(env.project.ID, "/templates")
	tplList := decodeReportObject(t, env.do(t, http.MethodGet, tplBase, ""), http.StatusOK)
	assertKeys(t, "templates", tplList, "templates", "remaining")
	var tpls []map[string]json.RawMessage
	if err := json.Unmarshal(tplList["templates"], &tpls); err != nil || len(tpls) != 3 {
		t.Fatalf("templates = %s (err=%v), want the 3 built-ins", tplList["templates"], err)
	}
	for _, tpl := range tpls {
		assertKeys(t, "builtin template", tpl, reportTemplateWireKeys...)
		if !jsonBool(t, tpl["is_builtin"]) {
			t.Fatalf("expected built-in template: %v", tpl)
		}
	}
	if jsonInt(t, tplList["remaining"]) != 10 {
		t.Fatalf("templates remaining = %s, want 10", tplList["remaining"])
	}
	tplCreated := decodeReportObject(t, env.do(t, http.MethodPost, tplBase, `{"name":"Board pack","description":"Quarterly board pack","instructions":"Lead with pipeline","html_template":"<html><body>{{body}}</body></html>"}`), http.StatusCreated)
	assertKeys(t, "template create", tplCreated, "template", "created")
	if !jsonBool(t, tplCreated["created"]) {
		t.Fatal("template create must answer created=true")
	}
	tpl := subObject(t, tplCreated, "template")
	assertKeys(t, "created template", tpl, reportTemplateWireKeys...)
	if jsonString(t, tpl["created_by"]) != string(reports.CreatedByUser) {
		t.Fatalf("template created_by = %s", tpl["created_by"])
	}
	tplID := jsonString(t, tpl["id"])
	if got := jsonInt(t, decodeReportObject(t, env.do(t, http.MethodGet, tplBase, ""), http.StatusOK)["remaining"]); got != 9 {
		t.Fatalf("remaining after one project template = %d, want 9", got)
	}
	tplPut := decodeReportObject(t, env.do(t, http.MethodPut, tplBase+"/"+tplID, `{"name":"Board pack v2","description":"Quarterly board pack","html_template":"<html><body>v2</body></html>"}`), http.StatusOK)
	assertKeys(t, "template put", tplPut, "template")
	if jsonString(t, subObject(t, tplPut, "template")["instructions"]) != "Lead with pipeline" {
		t.Fatal("template PUT without instructions must preserve them")
	}
	tplOver := decodeReportObject(t, env.do(t, http.MethodPost, tplBase, `{"id":"`+tplID+`","name":"Board pack v3","description":"Quarterly board pack","html_template":"<html><body>v3</body></html>"}`), http.StatusOK)
	if jsonBool(t, tplOver["created"]) {
		t.Fatal("template overwrite must answer created=false")
	}
	builtin := tplBase + "/" + reports.BuiltinExecutiveTemplateID
	assertErrorEnvelope(t, env.do(t, http.MethodPut, builtin, `{"name":"Mine now","description":"x","html_template":"<html></html>"}`), http.StatusConflict, "CONFLICT")
	assertErrorEnvelope(t, env.do(t, http.MethodDelete, builtin, ""), http.StatusConflict, "CONFLICT")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, tplBase, `{"name":"board PACK v3","description":"dup","html_template":"<html></html>"}`), http.StatusConflict, "CONFLICT")
	tplDeleted := decodeReportObject(t, env.do(t, http.MethodDelete, tplBase+"/"+tplID, ""), http.StatusOK)
	assertKeys(t, "template delete", tplDeleted, "deleted", "id")
	if jsonString(t, tplDeleted["id"]) != tplID {
		t.Fatalf("template delete id = %s", tplDeleted["id"])
	}
	assertErrorEnvelope(t, env.do(t, http.MethodDelete, tplBase+"/"+tplID, ""), http.StatusNotFound, "NOT_FOUND")

	// Validation.
	assertErrorEnvelope(t, env.do(t, http.MethodGet, base+"?limit=101", ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, base+"?limit=0", ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, base+"?offset=-1", ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, base+"?limit=ten", ""), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, base, `{"title":"x","html":"<html></html>","created_by":"agent"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPut, base+"/"+otherID.String(), `{"title":"x","html":"<html></html>","id":"`+otherID.String()+`"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, tplBase, `{"name":"x","description":"y","html_template":"<html></html>","is_builtin":true}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodPost, base, `{"title":"Truncated","html":"<html><body>cut"}`), http.StatusBadRequest, "VALIDATION_ERROR")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, env.projectPath(uuid.New(), "/reports"), ""), http.StatusNotFound, "NOT_FOUND")
	assertErrorEnvelope(t, env.do(t, http.MethodGet, env.projectPath(uuid.New(), "/templates"), ""), http.StatusNotFound, "NOT_FOUND")
	nullOrigin := env.raw(t, http.MethodGet, base, env.cookie, func(r *http.Request) { r.Header.Set("Origin", "null") })
	assertErrorEnvelope(t, nullOrigin, http.StatusForbidden, "FORBIDDEN")
}

// TestReportsAPI_ShareTokenUnreadableIsConflict pins the REST mapping of
// reports.ErrShareTokenUnreadable: after a master-key change, report detail and
// share without rotate answer 409 CONFLICT with the rotate/revoke hint (as the
// CLI and MCP do), not a masked 500. Rotate and revoke still recover.
func TestReportsAPI_ShareTokenUnreadableIsConflict(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	reportID := env.createReport(t, "Key rotation", testReportHTML)
	env.shareReport(t, reportID, "")

	// Same database, different master key.
	projSvc := projects.NewService(env.bundle.Projects)
	otherKey := reports.NewService(reports.ServiceDeps{
		Repo:      env.bundle.Reports,
		Templates: env.bundle.ReportTemplates,
		Projects:  projSvc,
		MasterKey: bytes.Repeat([]byte{0x43}, 32),
		Now:       time.Now,
	})
	srv := newTestServer(t, httpserver.Options{
		Logger:          slog.New(slog.DiscardHandler),
		Projects:        projSvc,
		Reports:         otherKey,
		ReportTemplates: env.templates,
	})
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())
	reportPath := env.projectPath(env.project.ID, "/reports/"+reportID.String())
	const hint = "the stored share link cannot be read with the current master key; rotate or revoke it"

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"detail":          doJSONRequest(t, h, http.MethodGet, reportPath, cookie, ""),
		"share no rotate": doJSONRequest(t, h, http.MethodPost, reportPath+"/share", cookie, ""),
	} {
		got := assertErrorEnvelope(t, rec, http.StatusConflict, "CONFLICT")
		if got.Error != hint {
			t.Fatalf("%s error = %q, want %q", name, got.Error, hint)
		}
	}

	rotated := decodeReportObject(t, doJSONRequest(t, h, http.MethodPost, reportPath+"/share", cookie, `{"rotate":true}`), http.StatusOK)
	if len(jsonString(t, rotated["share_token"])) != 32 {
		t.Fatalf("rotate after key change = %v, want a new token", rotated)
	}
	decodeReportObject(t, doJSONRequest(t, h, http.MethodGet, reportPath, cookie, ""), http.StatusOK)
}

func TestReportsAPI_NearCapEscapedBodyAccepted(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	base := env.projectPath(env.project.ID, "/reports")

	nearCap := func(total, quotes int) string {
		head, tail := "<html><body>", "</body></html>"
		filler := strings.Repeat(`"`, quotes) + strings.Repeat("a", total-len(head)-len(tail)-quotes)
		html := head + filler + tail
		if len(html) != total {
			t.Fatalf("fixture size = %d, want %d", len(html), total)
		}
		return html
	}

	atCap := reportBody(t, map[string]any{"title": "Near cap", "html": nearCap(reports.MaxReportHTMLBytes, 100_000)})
	if len(atCap) < 600_000 || len(atCap) > 1<<20 {
		t.Fatalf("escaped body = %d bytes, want about 612 KB and under 1 MiB", len(atCap))
	}
	rec := env.do(t, http.MethodPost, base, atCap)
	out := decodeReportObject(t, rec, http.StatusCreated)
	if got := jsonInt(t, subObject(t, out, "report")["size_bytes"]); got != reports.MaxReportHTMLBytes {
		t.Fatalf("size_bytes = %d, want %d", got, reports.MaxReportHTMLBytes)
	}

	overCap := reportBody(t, map[string]any{"title": "Over cap", "html": nearCap(reports.MaxReportHTMLBytes+1, 100_000)})
	overCapEnv := assertErrorEnvelope(t, env.do(t, http.MethodPost, base, overCap), http.StatusBadRequest, "VALIDATION_ERROR")
	if !strings.Contains(overCapEnv.Error, "501 KiB") {
		t.Fatalf("over-cap message = %q, want 501 KiB", overCapEnv.Error)
	}

	huge := reportBody(t, map[string]any{"title": "Huge", "html": nearCap((1<<20)+1024, 0)})
	assertErrorEnvelope(t, env.do(t, http.MethodPost, base, huge), http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
	id := jsonString(t, subObject(t, out, "report")["id"])
	assertErrorEnvelope(t, env.do(t, http.MethodPut, base+"/"+id, huge), http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
}

// documentResponse captures everything a client can observe about a response.
type documentResponse struct {
	status int
	header http.Header
	body   string
}

func captureResponse(rec *httptest.ResponseRecorder) documentResponse {
	return documentResponse{status: rec.Code, header: rec.Result().Header, body: rec.Body.String()}
}

func assertSameResponse(t *testing.T, what string, got, want documentResponse) {
	t.Helper()
	if got.status != want.status {
		t.Fatalf("%s status = %d, want %d", what, got.status, want.status)
	}
	if len(got.header) != len(want.header) {
		t.Fatalf("%s headers = %v, want %v", what, got.header, want.header)
	}
	for k, v := range want.header {
		if strings.Join(got.header.Values(k), "\x00") != strings.Join(v, "\x00") {
			t.Fatalf("%s header %s = %q, want %q", what, k, got.header.Values(k), v)
		}
	}
	if got.body != want.body {
		t.Fatalf("%s body differs:\n got=%q\nwant=%q", what, truncateForLog(got.body), truncateForLog(want.body))
	}
}

func assertDocumentHeaders(t *testing.T, what string, rec *httptest.ResponseRecorder, html string, printMode bool) {
	t.Helper()
	want := reports.BuildDocumentResponse(html, printMode)
	got := rec.Result().Header
	if len(got) != len(want.Headers) {
		t.Fatalf("%s header set = %v, want exactly %v", what, got, want.Headers)
	}
	for k, v := range want.Headers {
		if vals := got.Values(k); len(vals) != 1 || vals[0] != v {
			t.Fatalf("%s header %s = %q, want %q", what, k, vals, v)
		}
	}
	if got.Get("Set-Cookie") != "" {
		t.Fatalf("%s must never set a cookie", what)
	}
	if got.Get("Content-Security-Policy") != reports.ReportCSP(printMode) {
		t.Fatalf("%s CSP = %q", what, got.Get("Content-Security-Policy"))
	}
}

func TestReportRoutes_SessionShareHeadersAndPrint(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	html := testReportHTML
	reportID := env.createReport(t, "Sandboxed", html)
	token, _ := env.shareReport(t, reportID, "")
	docPath := "/r/" + reportID.String()
	sharePath := "/r/share/" + token

	// Session route: 401 without a cookie, 200 with one.
	assertErrorEnvelope(t, env.raw(t, http.MethodGet, docPath, nil, nil), http.StatusUnauthorized, "UNAUTHORIZED")
	assertErrorEnvelope(t, env.raw(t, http.MethodHead, docPath, nil, nil), http.StatusUnauthorized, "UNAUTHORIZED")
	plain := env.raw(t, http.MethodGet, docPath, env.cookie, nil)
	if plain.Code != http.StatusOK {
		t.Fatalf("GET /r/{id} = %d (body=%q)", plain.Code, plain.Body.String())
	}
	assertDocumentHeaders(t, "/r/{id}", plain, html, false)
	if plain.Body.String() != html {
		t.Fatalf("non-print body must be byte-identical to the stored HTML: %q", plain.Body.String())
	}

	printed := env.raw(t, http.MethodGet, docPath+"?print=1", env.cookie, nil)
	if printed.Code != http.StatusOK {
		t.Fatalf("GET /r/{id}?print=1 = %d", printed.Code)
	}
	assertDocumentHeaders(t, "/r/{id}?print=1", printed, html, true)
	if !strings.Contains(printed.Body.String(), "<script>"+reports.PrintScript+"</script>") {
		t.Fatal("print body must contain the attribute-free print script")
	}
	if printed.Body.String() != string(reports.BuildDocumentResponse(html, true).Body) {
		t.Fatal("print body must equal the shared renderer output")
	}
	if strings.Contains(printed.Body.String(), "nonce") {
		t.Fatal("print body must carry no nonce")
	}

	// Share route: cookie-exempt and byte-identical to the session route in both modes.
	assertSameResponse(t, "share vs session", captureResponse(env.raw(t, http.MethodGet, sharePath, nil, nil)), captureResponse(plain))
	assertSameResponse(t, "share vs session print", captureResponse(env.raw(t, http.MethodGet, sharePath+"?print=1", nil, nil)), captureResponse(printed))
	assertSameResponse(t, "share with cookie", captureResponse(env.raw(t, http.MethodGet, sharePath, env.cookie, nil)), captureResponse(plain))

	// HEAD: 200, same headers, empty body.
	for _, p := range []struct {
		path   string
		cookie *http.Cookie
	}{{docPath, env.cookie}, {sharePath, nil}} {
		head := env.raw(t, http.MethodHead, p.path, p.cookie, nil)
		if head.Code != http.StatusOK || head.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d with %d body bytes, want 200 and empty", p.path, head.Code, head.Body.Len())
		}
		assertDocumentHeaders(t, "HEAD "+p.path, head, html, false)
	}
	if rec := env.raw(t, http.MethodPost, sharePath, nil, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /r/share/{token} = %d, want 405", rec.Code)
	}

	// Uniform 404s for malformed, unknown, rotated-away and revoked tokens.
	baseline := captureResponse(env.raw(t, http.MethodGet, "/r/share/"+strings.Repeat("A", 32), nil, nil))
	if baseline.status != http.StatusNotFound {
		t.Fatalf("unknown token = %d, want 404", baseline.status)
	}
	if baseline.header.Get("Set-Cookie") != "" {
		t.Fatal("404 must not set a cookie")
	}
	rotated, _ := env.shareReport(t, reportID, `{"rotate":true}`)
	cases := map[string]string{
		"malformed short":   "abc",
		"malformed charset": strings.Repeat("!", 32),
		"malformed long":    strings.Repeat("A", 33),
		"unknown print":     strings.Repeat("B", 32) + "?print=1",
		"rotated away":      token,
	}
	for name, tok := range cases {
		assertSameResponse(t, name, captureResponse(env.raw(t, http.MethodGet, "/r/share/"+tok, nil, nil)), baseline)
	}
	if rec := env.raw(t, http.MethodGet, "/r/share/"+rotated, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("rotated token = %d, want 200", rec.Code)
	}
	if rec := env.do(t, http.MethodDelete, env.projectPath(env.project.ID, "/reports/"+reportID.String()+"/share"), ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d", rec.Code)
	}
	assertSameResponse(t, "revoked", captureResponse(env.raw(t, http.MethodGet, "/r/share/"+rotated, nil, nil)), baseline)

	// Unknown or malformed report ids on the session route are 404.
	for _, p := range []string{"/r/" + uuid.NewString(), "/r/not-a-uuid"} {
		if rec := env.raw(t, http.MethodGet, p, env.cookie, nil); rec.Code != http.StatusNotFound || rec.Header().Get("Set-Cookie") != "" {
			t.Fatalf("GET %s = %d, want 404 without cookies", p, rec.Code)
		}
	}

	// Archived project: 404 on both routes.
	liveToken, _ := env.shareReport(t, reportID, "")
	env.newProject(t, "Keeper") // the only active project cannot be archived
	if _, err := env.projSvc.Archive(env.ctx, env.project.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if rec := env.raw(t, http.MethodGet, docPath, env.cookie, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("archived /r/{id} = %d, want 404", rec.Code)
	}
	assertSameResponse(t, "archived share", captureResponse(env.raw(t, http.MethodGet, "/r/share/"+liveToken, nil, nil)), baseline)

	// Non-loopback Host is refused before routing.
	if _, err := env.projSvc.Restore(env.ctx, env.project.ID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	evil := func(r *http.Request) { r.Host = "evil.example" }
	assertErrorEnvelope(t, env.raw(t, http.MethodGet, docPath, env.cookie, evil), http.StatusForbidden, "FORBIDDEN")
	assertErrorEnvelope(t, env.raw(t, http.MethodGet, "/r/share/"+liveToken, nil, evil), http.StatusForbidden, "FORBIDDEN")
}

func TestRequestLogger_RedactsCapabilityTokens(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	reportID := env.createReport(t, "Logged", testReportHTML)
	shareToken, _ := env.shareReport(t, reportID, "")
	embedToken := "EmbedTokenAbcdefghijklmnopqrstuv"
	queryToken := "bootstrapQuerySecretValue0123456789"

	if rec := env.raw(t, http.MethodGet, "/r/share/"+shareToken, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("share GET = %d", rec.Code)
	}
	env.raw(t, http.MethodGet, "/r/share/"+shareToken+"?print=1", nil, nil)
	env.raw(t, http.MethodGet, "/e/"+embedToken, nil, nil)
	env.raw(t, http.MethodGet, "/e/"+embedToken+"/data?action=x", nil, nil)
	env.raw(t, http.MethodGet, "/r/"+reportID.String(), env.cookie, nil)
	env.raw(t, http.MethodGet, "/?token="+queryToken, nil, nil)

	logs := env.logs.String()
	for _, want := range []string{"/r/share/[redacted]", "/e/[redacted]", "/e/[redacted]/data", "/r/" + reportID.String()} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs missing %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{shareToken, embedToken, queryToken, env.srv.BootstrapToken(), env.cookie.Value} {
		if strings.Contains(logs, secret) {
			t.Fatalf("logs leaked a capability token or secret:\n%s", logs)
		}
	}

	cases := map[string]string{
		"/r/share/" + shareToken:            "/r/share/[redacted]",
		"/r/share/a/b":                      "/r/share/[redacted]",
		"/R/Share/" + shareToken:            "/r/share/[redacted]",
		"//r//share/" + shareToken:          "/r/share/[redacted]",
		"/e/" + embedToken:                  "/e/[redacted]",
		"/e/" + embedToken + "/":            "/e/[redacted]",
		"/e/" + embedToken + "/data":        "/e/[redacted]/data",
		"/E/" + embedToken + "/DATA":        "/e/[redacted]/data",
		"/e/" + embedToken + "/other/thing": "/e/[redacted]",
		"/r/" + reportID.String():           "/r/" + reportID.String(),
		"/r/share":                          "/r/share",
		"/e":                                "/e",
		"/embeds":                           "/embeds",
		"/report-widgets/v1.js":             "/report-widgets/v1.js",
		"/api/v1/projects/x/embeds":         "/api/v1/projects/x/embeds",
		"/":                                 "/",
	}
	for in, want := range cases {
		if got := httpserver.RedactCapabilityPathForTest(in); got != want {
			t.Errorf("redactCapabilityPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReportMapRouteAbsent(t *testing.T) {
	t.Parallel()
	env := newReportsHTTPEnv(t)
	for _, cookie := range []*http.Cookie{nil, env.cookie} {
		rec := env.raw(t, http.MethodGet, "/report-map/tile/1/2/3.png", cookie, nil)
		if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "image/png") {
			t.Fatalf("/report-map tile route served %q", ct)
		}
	}
	rec := env.raw(t, http.MethodGet, "/report-widgets/v1.js", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/report-widgets/v1.js = %d, want 200", rec.Code)
	}
}

func TestDashboardReportsRoutes_UnmountedWhenServicesNil(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, httpserver.Options{})
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())
	pid := uuid.NewString()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/projects/" + pid + "/dashboard"},
		{http.MethodPost, "/api/v1/projects/" + pid + "/dashboard/refresh"},
		{http.MethodGet, "/api/v1/projects/" + pid + "/reports"},
		{http.MethodPost, "/api/v1/projects/" + pid + "/reports"},
		{http.MethodGet, "/api/v1/projects/" + pid + "/reports/" + uuid.NewString()},
		{http.MethodPost, "/api/v1/projects/" + pid + "/reports/" + uuid.NewString() + "/share"},
		{http.MethodGet, "/api/v1/projects/" + pid + "/templates"},
		{http.MethodDelete, "/api/v1/projects/" + pid + "/templates/" + uuid.NewString()},
	} {
		rec := doJSONRequest(t, h, tc.method, tc.path, cookie, "")
		assertErrorEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")
	}
	// Unmounted /r routes fall through to the SPA shell: never a report document.
	for _, p := range []string{"/r/" + uuid.NewString(), "/r/share/" + strings.Repeat("A", 32)} {
		rec := doJSONRequest(t, h, http.MethodGet, p, cookie, "")
		if csp := rec.Header().Get("Content-Security-Policy"); csp == reports.ReportCSP(false) {
			t.Fatalf("unmounted %s served a report document", p)
		}
	}
}
