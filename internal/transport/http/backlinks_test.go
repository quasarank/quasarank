package httpserver_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	blTestDFSLogin    = "bl-canary-user@example.com"
	blTestDFSPassword = "bl-canary-pass-554433"
)

type backlinksHTTPTestEnv struct {
	srv       *httpserver.Server
	handler   http.Handler
	cookie    *http.Cookie
	vendor    *dummyvendor.Server
	clk       *fakeclock.Clock
	bundle    *db.Bundle
	projectID uuid.UUID
	logBuf    *syncBuffer
}

func newBacklinksHTTPTestEnv(
	t *testing.T,
	cfgMut func(*config.Config),
	optsMut func(*httpserver.Options),
) *backlinksHTTPTestEnv {
	t.Helper()

	bundle := openExternalTestSQLiteBundle(t)
	ctx := context.Background()

	projSvc := projects.NewService(bundle.Projects)
	dom := "example.com"
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "B2B SaaS Backlinks HTTP Project",
		Domain: &dom,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	vendor := dummyvendor.New(t)
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	cfg := config.DefaultConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = 0
	cfg.External.DataForSEO.Login = blTestDFSLogin
	cfg.External.DataForSEO.Password = blTestDFSPassword
	cfg.External.DataForSEO.BaseURL = vendor.URL()
	cfg.Budget.SingleCallUSDLimit = 2.00
	cfg.Budget.DailyUSDLimit = 10.00
	if cfgMut != nil {
		cfgMut(&cfg)
	}

	var logBuf syncBuffer
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	})))

	settings := external.NewConfigSettingsProvider(cfg)
	guard := external.NewBudgetGuard(bundle.SpendLedger, settings, external.WithBudgetClock(clk.Now))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	ng := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(15 * time.Second))
	dfs := external.NewDataForSEOClient(
		settings,
		guard,
		cache,
		external.WithDataForSEONetGuard(ng),
		external.WithDataForSEOLargeNetGuard(ng),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	)

	blSvc := backlinks.NewService(backlinks.ServiceOptions{
		DFS:         dfs,
		BudgetGuard: guard,
		Cache:       cache,
		Snapshots:   bundle.BacklinkSnapshots,
		Projects:    projSvc,
		Logger:      logger,
		Now:         clk.Now,
	})

	opts := httpserver.Options{
		Config:      cfg,
		Logger:      logger,
		Projects:    projSvc,
		BudgetGuard: guard,
		DataForSEO:  dfs,
		Backlinks:   blSvc,
	}
	if optsMut != nil {
		optsMut(&opts)
	}

	srv := newTestServer(t, opts)
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	return &backlinksHTTPTestEnv{
		srv:       srv,
		handler:   h,
		cookie:    cookie,
		vendor:    vendor,
		clk:       clk,
		bundle:    bundle,
		projectID: proj.ID,
		logBuf:    &logBuf,
	}
}

func (e *backlinksHTTPTestEnv) do(method, path, body string, withAuth bool) *httptest.ResponseRecorder {
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+path, bodyReader)
	req.Host = "127.0.0.1:7810"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth {
		req.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *backlinksHTTPTestEnv) ledgerCount(t *testing.T) int {
	t.Helper()
	_, total, err := e.bundle.SpendLedger.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 100})
	if err != nil {
		t.Fatalf("spend ledger ListEntries: %v", err)
	}
	return total
}

func mustBacklinksInlineCassette(t *testing.T, name, method, path string, status int, body any) dummyvendor.Cassette {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal inline cassette body: %v", err)
		}
		rawBody = b
	}
	return dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       name,
		Provenance: "inline http backlinks test fixture",
		Request: dummyvendor.RequestSpec{
			Method: method,
			Path:   path,
			Headers: map[string]string{
				"Authorization": "Basic *",
				"Content-Type":  "application/json",
				"Accept":        "application/json",
			},
		},
		Response: dummyvendor.ResponseSpec{
			Status:  status,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    rawBody,
		},
	}
}

func TestHTTPBacklinks_AuthAndMethodGuards(t *testing.T) {
	t.Parallel()

	env := newBacklinksHTTPTestEnv(t, nil, nil)
	base := "/api/v1/projects/" + env.projectID.String() + "/backlinks"

	t.Run("unauthenticated_all_seven_routes_return_401", func(t *testing.T) {
		routes := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, base + "/summary", `{"target":"example.com"}`},
			{http.MethodPost, base + "/list", `{"target":"example.com"}`},
			{http.MethodPost, base + "/referring-domains", `{"target":"example.com"}`},
			{http.MethodPost, base + "/pages", `{"target":"example.com"}`},
			{http.MethodPost, base + "/history", `{"target":"example.com"}`},
			{http.MethodGet, base + "/snapshots", ""},
			{http.MethodPost, base + "/snapshots", `{"target":"example.com"}`},
		}
		for _, tc := range routes {
			rec := env.do(tc.method, tc.path, tc.body, false)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s status = %d, want 401 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "UNAUTHORIZED" {
				t.Fatalf("%s %s envelope = %+v (err=%v), want UNAUTHORIZED", tc.method, tc.path, errEnv, err)
			}
		}
	})

	t.Run("disallowed_methods_return_405", func(t *testing.T) {
		cases := []struct {
			method string
			path   string
		}{
			{http.MethodGet, base + "/summary"},
			{http.MethodGet, base + "/list"},
			{http.MethodGet, base + "/referring-domains"},
			{http.MethodGet, base + "/pages"},
			{http.MethodGet, base + "/history"},
			{http.MethodDelete, base + "/snapshots"},
		}
		for _, tc := range cases {
			rec := env.do(tc.method, tc.path, "", true)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s status = %d, want 405 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "METHOD_NOT_ALLOWED" {
				t.Fatalf("%s %s envelope = %+v (err=%v), want METHOD_NOT_ALLOWED", tc.method, tc.path, errEnv, err)
			}
		}
	})

	t.Run("unknown_json_fields_return_400_validation_error", func(t *testing.T) {
		paths := []struct {
			path string
			body string
		}{
			{base + "/summary", `{"target":"example.com","unknown_field":true}`},
			{base + "/list", `{"target":"example.com","filters":{"bogus_filter":1}}`},
			{base + "/referring-domains", `{"target":"example.com","extra":123}`},
			{base + "/pages", `{"target":"example.com","extra":"bad"}`},
			{base + "/history", `{"target":"example.com","unexpected":true}`},
			{base + "/snapshots", `{"target":"example.com","unexpected":1}`},
		}
		for _, tc := range paths {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s status = %d, want 400 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("POST %s Cache-Control = %q, want no-store", tc.path, cc)
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("POST %s envelope = %+v (err=%v), want VALIDATION_ERROR", tc.path, errEnv, err)
			}
		}
	})

	t.Run("oversized_body_over_1mib_returns_413_payload_too_large", func(t *testing.T) {
		oversized := `{"target":"example.com","scope":"` + strings.Repeat("a", (1<<20)+64) + `"}`
		rec := env.do(http.MethodPost, base+"/summary", oversized, true)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("oversized Cache-Control = %q, want no-store", cc)
		}
		var errEnv apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "PAYLOAD_TOO_LARGE" {
			t.Fatalf("oversized envelope = %+v (err=%v), want PAYLOAD_TOO_LARGE", errEnv, err)
		}
	})

	t.Run("invalid_project_uuid_and_max_cost_and_pagination_return_400", func(t *testing.T) {
		badCases := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/v1/projects/not-a-uuid/backlinks/summary", `{"target":"example.com"}`},
			{http.MethodGet, "/api/v1/projects/not-a-uuid/backlinks/snapshots", ""},
			{http.MethodPost, base + "/summary", `{"target":"example.com","max_cost_usd":-0.01}`},
			{http.MethodPost, base + "/list", `{"target":"example.com","max_cost_usd":1e20}`},
			{http.MethodPost, base + "/list", `{"target":"example.com","page":0}`},
			{http.MethodPost, base + "/list", `{"target":"example.com","page_size":0}`},
			{http.MethodPost, base + "/referring-domains", `{"target":"example.com","page":-1}`},
			{http.MethodPost, base + "/pages", `{"target":"example.com","page_size":25}`},
		}
		for _, tc := range badCases {
			rec := env.do(tc.method, tc.path, tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s %s body=%s status = %d, want 400 (resp=%s)", tc.method, tc.path, tc.body, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("%s %s envelope = %+v, want VALIDATION_ERROR", tc.method, tc.path, errEnv)
			}
		}
	})

	env.vendor.AssertPositiveCallBudget(t, 0)
}

func TestHTTPBacklinks_AllSevenEndpointsHappyAndErrorPaths(t *testing.T) {
	t.Parallel()

	t.Run("all_seven_endpoints_happy_aliases_and_validation_bounds", func(t *testing.T) {
		env := newBacklinksHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/backlinks"

		// 1. POST /summary (default subdomains, save_snapshot=false) -> 200 OK, snapshot_id omitted.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))

		recSum := env.do(http.MethodPost, base+"/summary", `{"target":"https://www.Example.com/"}`, true)
		if recSum.Code != http.StatusOK {
			t.Fatalf("POST /summary status = %d, want 200 (body=%s)", recSum.Code, recSum.Body.String())
		}
		if cc := recSum.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /summary Cache-Control = %q, want no-store", cc)
		}
		var rawSum map[string]any
		if err := json.Unmarshal(recSum.Body.Bytes(), &rawSum); err != nil {
			t.Fatalf("unmarshal raw summary: %v", err)
		}
		if _, hasSnapID := rawSum["snapshot_id"]; hasSnapID {
			t.Fatalf("POST /summary without save_snapshot must omit snapshot_id, got %s", recSum.Body.String())
		}
		var sumResp struct {
			Overview   backlinks.BacklinksOverviewResult `json:"overview"`
			SnapshotID *string                           `json:"snapshot_id,omitempty"`
			CacheHit   bool                              `json:"cache_hit"`
		}
		if err := json.Unmarshal(recSum.Body.Bytes(), &sumResp); err != nil {
			t.Fatalf("unmarshal summary response: %v", err)
		}
		if sumResp.CacheHit || sumResp.Overview.CacheHit {
			t.Fatalf("first summary should not be a cache hit: %+v", sumResp)
		}
		if sumResp.Overview.Target != "example.com" || sumResp.Overview.Scope != backlinks.ScopeSubdomains {
			t.Fatalf("summary target/scope = %q/%q, want example.com/subdomains", sumResp.Overview.Target, sumResp.Overview.Scope)
		}
		if sumResp.Overview.Summary.Rank == nil || *sumResp.Overview.Summary.Rank != 68 {
			t.Fatalf("summary rank = %v, want 68", sumResp.Overview.Summary.Rank)
		}
		if sumResp.Overview.Summary.NewReferringDomains == nil || *sumResp.Overview.Summary.NewReferringDomains != 24 {
			t.Fatalf("summary new_referring_domains = %v, want 24", sumResp.Overview.Summary.NewReferringDomains)
		}

		// 1b. POST /summary with save_snapshot=true hits 6h cache and saves snapshot, returning snapshot_id.
		recSumSave := env.do(http.MethodPost, base+"/summary", `{"target":"example.com","save_snapshot":true}`, true)
		if recSumSave.Code != http.StatusOK {
			t.Fatalf("POST /summary save_snapshot status = %d, want 200 (body=%s)", recSumSave.Code, recSumSave.Body.String())
		}
		var sumSaveResp struct {
			Overview   backlinks.BacklinksOverviewResult `json:"overview"`
			SnapshotID *string                           `json:"snapshot_id,omitempty"`
			CacheHit   bool                              `json:"cache_hit"`
		}
		if err := json.Unmarshal(recSumSave.Body.Bytes(), &sumSaveResp); err != nil {
			t.Fatalf("unmarshal summary save_snapshot: %v", err)
		}
		if !sumSaveResp.CacheHit {
			t.Fatalf("second summary expected cache_hit=true")
		}
		if sumSaveResp.SnapshotID == nil || *sumSaveResp.SnapshotID == "" {
			t.Fatalf("POST /summary save_snapshot=true missing snapshot_id (body=%s)", recSumSave.Body.String())
		}
		if _, err := uuid.Parse(*sumSaveResp.SnapshotID); err != nil {
			t.Fatalf("snapshot_id %q is not a valid UUID: %v", *sumSaveResp.SnapshotID, err)
		}

		// 1c. Scope aliases on POST /summary: "host" -> "domain", "subpath" -> "subfolder", "page" & "url" -> "exact_url".
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		recHost := env.do(http.MethodPost, base+"/summary", `{"target":"example.com","scope":"host"}`, true)
		if recHost.Code != http.StatusOK {
			t.Fatalf("scope=host status = %d, want 200 (body=%s)", recHost.Code, recHost.Body.String())
		}
		var hostResp struct {
			Overview backlinks.BacklinksOverviewResult `json:"overview"`
		}
		if err := json.Unmarshal(recHost.Body.Bytes(), &hostResp); err != nil {
			t.Fatalf("unmarshal host alias resp: %v", err)
		}
		if hostResp.Overview.Scope != backlinks.ScopeDomain || hostResp.Overview.IncludeSubdomains {
			t.Fatalf("host alias scope=%q include_subdomains=%v, want domain/false", hostResp.Overview.Scope, hostResp.Overview.IncludeSubdomains)
		}

		// "subpath" -> "subfolder" (2 parallel backlinks/live reads).
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		recSubpath := env.do(http.MethodPost, base+"/summary", `{"target":"https://example.com/docs/api","scope":"subpath"}`, true)
		if recSubpath.Code != http.StatusOK {
			t.Fatalf("scope=subpath status = %d, want 200 (body=%s)", recSubpath.Code, recSubpath.Body.String())
		}
		var subpathResp struct {
			Overview backlinks.BacklinksOverviewResult `json:"overview"`
		}
		if err := json.Unmarshal(recSubpath.Body.Bytes(), &subpathResp); err != nil {
			t.Fatalf("unmarshal subpath alias resp: %v", err)
		}
		if subpathResp.Overview.Scope != backlinks.ScopeSubfolder || subpathResp.Overview.Path != "/docs/api" {
			t.Fatalf("subpath alias scope=%q path=%q, want subfolder /docs/api", subpathResp.Overview.Scope, subpathResp.Overview.Path)
		}

		// "page" and "url" -> "exact_url".
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		recPage := env.do(http.MethodPost, base+"/summary", `{"target":"https://example.com/pricing","scope":"page"}`, true)
		if recPage.Code != http.StatusOK {
			t.Fatalf("scope=page status = %d, want 200 (body=%s)", recPage.Code, recPage.Body.String())
		}
		var pageAliasResp struct {
			Overview backlinks.BacklinksOverviewResult `json:"overview"`
		}
		if err := json.Unmarshal(recPage.Body.Bytes(), &pageAliasResp); err != nil {
			t.Fatalf("unmarshal page alias resp: %v", err)
		}
		if pageAliasResp.Overview.Scope != backlinks.ScopeExactURL || pageAliasResp.Overview.Target != "https://example.com/pricing" {
			t.Fatalf("page alias scope=%q target=%q, want exact_url https://example.com/pricing", pageAliasResp.Overview.Scope, pageAliasResp.Overview.Target)
		}

		// "url" hits cache for the exact same normalized exact_url target!
		recURLAlias := env.do(http.MethodPost, base+"/summary", `{"target":"https://example.com/pricing","scope":"url"}`, true)
		if recURLAlias.Code != http.StatusOK {
			t.Fatalf("scope=url status = %d, want 200 (body=%s)", recURLAlias.Code, recURLAlias.Body.String())
		}
		var urlAliasResp struct {
			Overview backlinks.BacklinksOverviewResult `json:"overview"`
			CacheHit bool                              `json:"cache_hit"`
		}
		if err := json.Unmarshal(recURLAlias.Body.Bytes(), &urlAliasResp); err != nil {
			t.Fatalf("unmarshal url alias resp: %v", err)
		}
		if urlAliasResp.Overview.Scope != backlinks.ScopeExactURL || !urlAliasResp.CacheHit {
			t.Fatalf("url alias scope=%q cache_hit=%v, want exact_url/true", urlAliasResp.Overview.Scope, urlAliasResp.CacheHit)
		}

		// 2. POST /list -> 200 OK.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		recList := env.do(http.MethodPost, base+"/list", `{
			"target": "example.com",
			"page": 1,
			"page_size": 50,
			"sort_field": "first_seen",
			"sort_order": "desc",
			"mode": "one_per_domain",
			"status": "live",
			"hide_spam": true,
			"filters": {"link_type": "dofollow", "hide_lost": true}
		}`, true)
		if recList.Code != http.StatusOK {
			t.Fatalf("POST /list status = %d, want 200 (body=%s)", recList.Code, recList.Body.String())
		}
		if cc := recList.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /list Cache-Control = %q, want no-store", cc)
		}
		var listResp backlinks.BacklinksRowsPage
		if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
			t.Fatalf("unmarshal /list resp: %v", err)
		}
		if len(listResp.Rows) != 3 || listResp.TotalCount == nil || *listResp.TotalCount != 125 || !listResp.HasMore || listResp.Page != 1 || listResp.PageSize != 50 || listResp.FetchedAt.IsZero() || listResp.CacheHit {
			t.Fatalf("unexpected /list resp: %+v", listResp)
		}

		// 3. POST /referring-domains -> 200 OK; subfolder -> 400 VALIDATION_ERROR.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
		recRD := env.do(http.MethodPost, base+"/referring-domains", `{
			"target": "example.com",
			"scope": "subdomains",
			"page": 1,
			"page_size": 50,
			"sort_field": "backlinks",
			"sort_order": "desc",
			"hide_spam": true,
			"filters": {"min_rank": 50}
		}`, true)
		if recRD.Code != http.StatusOK {
			t.Fatalf("POST /referring-domains status = %d, want 200 (body=%s)", recRD.Code, recRD.Body.String())
		}
		if cc := recRD.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /referring-domains Cache-Control = %q, want no-store", cc)
		}
		var rdResp backlinks.ReferringDomainsPage
		if err := json.Unmarshal(recRD.Body.Bytes(), &rdResp); err != nil {
			t.Fatalf("unmarshal /referring-domains resp: %v", err)
		}
		if len(rdResp.Rows) != 2 || rdResp.TotalCount == nil || *rdResp.TotalCount != 2 || rdResp.HasMore || rdResp.Page != 1 || rdResp.PageSize != 50 || rdResp.FetchedAt.IsZero() {
			t.Fatalf("unexpected /referring-domains resp: %+v", rdResp)
		}

		recRDSub := env.do(http.MethodPost, base+"/referring-domains", `{"target":"https://example.com/docs","scope":"subfolder"}`, true)
		if recRDSub.Code != http.StatusBadRequest {
			t.Fatalf("POST /referring-domains subfolder status = %d, want 400 (body=%s)", recRDSub.Code, recRDSub.Body.String())
		}
		var rdSubErr apiErrorEnvelope
		if err := json.Unmarshal(recRDSub.Body.Bytes(), &rdSubErr); err != nil || rdSubErr.Code != "VALIDATION_ERROR" {
			t.Fatalf("POST /referring-domains subfolder envelope = %+v, want VALIDATION_ERROR", rdSubErr)
		}

		// 4. POST /pages -> 200 OK.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-domain-pages-200"))
		recPages := env.do(http.MethodPost, base+"/pages", `{
			"target": "example.com/docs",
			"scope": "subfolder",
			"page": 1,
			"page_size": 50,
			"sort_field": "backlinks",
			"sort_order": "desc",
			"filters": {"min_backlinks": 10}
		}`, true)
		if recPages.Code != http.StatusOK {
			t.Fatalf("POST /pages status = %d, want 200 (body=%s)", recPages.Code, recPages.Body.String())
		}
		if cc := recPages.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /pages Cache-Control = %q, want no-store", cc)
		}
		var pagesResp backlinks.TopPagesPage
		if err := json.Unmarshal(recPages.Body.Bytes(), &pagesResp); err != nil {
			t.Fatalf("unmarshal /pages resp: %v", err)
		}
		if len(pagesResp.Rows) != 2 || pagesResp.TotalCount == nil || *pagesResp.TotalCount != 2 || pagesResp.Page != 1 || pagesResp.PageSize != 50 || pagesResp.FetchedAt.IsZero() {
			t.Fatalf("unexpected /pages resp: %+v", pagesResp)
		}

		// 5. POST /history -> 200 OK; exact_url -> 400 VALIDATION_ERROR.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		recHist := env.do(http.MethodPost, base+"/history", `{
			"target": "example.com",
			"scope": "subdomains",
			"date_from": "2026-01-01",
			"date_to": "2026-11-28"
		}`, true)
		if recHist.Code != http.StatusOK {
			t.Fatalf("POST /history status = %d, want 200 (body=%s)", recHist.Code, recHist.Body.String())
		}
		if cc := recHist.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /history Cache-Control = %q, want no-store", cc)
		}
		var histResp backlinks.BacklinksHistoryResult
		if err := json.Unmarshal(recHist.Body.Bytes(), &histResp); err != nil {
			t.Fatalf("unmarshal /history resp: %v", err)
		}
		if histResp.Target != "example.com" || histResp.Scope != backlinks.ScopeSubdomains || len(histResp.Rows) != 2 || histResp.CacheHit {
			t.Fatalf("unexpected /history resp: %+v", histResp)
		}

		recHistExact := env.do(http.MethodPost, base+"/history", `{"target":"https://example.com/pricing","scope":"exact_url"}`, true)
		if recHistExact.Code != http.StatusBadRequest {
			t.Fatalf("POST /history exact_url status = %d, want 400 (body=%s)", recHistExact.Code, recHistExact.Body.String())
		}
		var histExactErr apiErrorEnvelope
		if err := json.Unmarshal(recHistExact.Body.Bytes(), &histExactErr); err != nil || histExactErr.Code != "VALIDATION_ERROR" {
			t.Fatalf("POST /history exact_url envelope = %+v, want VALIDATION_ERROR", histExactErr)
		}

		// 6. POST /snapshots -> 201 Created; invalid scopes rejected with 400 VALIDATION_ERROR.
		for _, badSnapBody := range []string{
			`{"target":"https://example.com/docs","scope":"subfolder"}`,
			`{"target":"https://example.com/pricing","scope":"exact_url"}`,
		} {
			recBadSnap := env.do(http.MethodPost, base+"/snapshots", badSnapBody, true)
			if recBadSnap.Code != http.StatusBadRequest {
				t.Fatalf("POST /snapshots body=%s status = %d, want 400 (resp=%s)", badSnapBody, recBadSnap.Code, recBadSnap.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(recBadSnap.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("POST /snapshots bad scope envelope = %+v, want VALIDATION_ERROR", errEnv)
			}
		}

		// POST /summary with save_snapshot=true on subfolder is rejected with 400 VALIDATION_ERROR.
		recSumSubSnap := env.do(http.MethodPost, base+"/summary", `{"target":"https://example.com/docs","scope":"subfolder","save_snapshot":true}`, true)
		if recSumSubSnap.Code != http.StatusBadRequest {
			t.Fatalf("POST /summary save_snapshot subfolder status = %d, want 400 (body=%s)", recSumSubSnap.Code, recSumSubSnap.Body.String())
		}

		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		recSnapCreate := env.do(http.MethodPost, base+"/snapshots", `{"target":"other.example.org","scope":"domain"}`, true)
		if recSnapCreate.Code != http.StatusCreated {
			t.Fatalf("POST /snapshots status = %d, want 201 (body=%s)", recSnapCreate.Code, recSnapCreate.Body.String())
		}
		if cc := recSnapCreate.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /snapshots Cache-Control = %q, want no-store", cc)
		}
		var snapCreateResp struct {
			Snapshot backlinks.BacklinkSnapshot `json:"snapshot"`
		}
		if err := json.Unmarshal(recSnapCreate.Body.Bytes(), &snapCreateResp); err != nil {
			t.Fatalf("unmarshal POST /snapshots resp: %v", err)
		}
		if snapCreateResp.Snapshot.ID == uuid.Nil || snapCreateResp.Snapshot.Domain != "other.example.org" || snapCreateResp.Snapshot.Rank == nil || *snapCreateResp.Snapshot.Rank != 68 {
			t.Fatalf("unexpected created snapshot: %+v", snapCreateResp.Snapshot)
		}

		// 7. GET /snapshots (domain filter, limit bounds 1..500, 400 on limit=0/501/negative/non-int).
		recSnapsAll := env.do(http.MethodGet, base+"/snapshots", "", true)
		if recSnapsAll.Code != http.StatusOK {
			t.Fatalf("GET /snapshots status = %d, want 200 (body=%s)", recSnapsAll.Code, recSnapsAll.Body.String())
		}
		if cc := recSnapsAll.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET /snapshots Cache-Control = %q, want no-store", cc)
		}
		var snapsResp struct {
			Snapshots []backlinks.BacklinkSnapshot `json:"snapshots"`
		}
		if err := json.Unmarshal(recSnapsAll.Body.Bytes(), &snapsResp); err != nil {
			t.Fatalf("unmarshal GET /snapshots resp: %v", err)
		}
		if len(snapsResp.Snapshots) != 2 {
			t.Fatalf("GET /snapshots len = %d, want 2 (%+v)", len(snapsResp.Snapshots), snapsResp.Snapshots)
		}

		// Domain filter returns only matching domain.
		recSnapsDom := env.do(http.MethodGet, base+"/snapshots?domain=other.example.org&limit=500", "", true)
		if recSnapsDom.Code != http.StatusOK {
			t.Fatalf("GET /snapshots?domain=...&limit=500 status = %d, want 200 (body=%s)", recSnapsDom.Code, recSnapsDom.Body.String())
		}
		var snapsDomResp struct {
			Snapshots []backlinks.BacklinkSnapshot `json:"snapshots"`
		}
		if err := json.Unmarshal(recSnapsDom.Body.Bytes(), &snapsDomResp); err != nil {
			t.Fatalf("unmarshal filtered snapshots: %v", err)
		}
		if len(snapsDomResp.Snapshots) != 1 || snapsDomResp.Snapshots[0].Domain != "other.example.org" {
			t.Fatalf("filtered snapshots = %+v, want 1 row for other.example.org", snapsDomResp.Snapshots)
		}

		// Boundary limit=1 returns 1 snapshot.
		recSnapsOne := env.do(http.MethodGet, base+"/snapshots?limit=1", "", true)
		if recSnapsOne.Code != http.StatusOK {
			t.Fatalf("GET /snapshots?limit=1 status = %d, want 200 (body=%s)", recSnapsOne.Code, recSnapsOne.Body.String())
		}
		var snapsOneResp struct {
			Snapshots []backlinks.BacklinkSnapshot `json:"snapshots"`
		}
		if err := json.Unmarshal(recSnapsOne.Body.Bytes(), &snapsOneResp); err != nil {
			t.Fatalf("unmarshal limit=1 snapshots: %v", err)
		}
		if len(snapsOneResp.Snapshots) != 1 {
			t.Fatalf("limit=1 len = %d, want 1", len(snapsOneResp.Snapshots))
		}

		// Invalid limits and invalid domain filter MUST be rejected with 400 VALIDATION_ERROR.
		for _, badQuery := range []string{"limit=0", "limit=-1", "limit=501", "limit=notanint", "domain=127.0.0.1"} {
			recBad := env.do(http.MethodGet, base+"/snapshots?"+badQuery, "", true)
			if recBad.Code != http.StatusBadRequest {
				t.Fatalf("GET /snapshots?%s status = %d, want 400 (body=%s)", badQuery, recBad.Code, recBad.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(recBad.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("GET /snapshots?%s envelope = %+v, want VALIDATION_ERROR", badQuery, errEnv)
			}
		}

		// Assert positive upstream call budget matches the scripted calls (max 4 per route).
		env.vendor.AssertPositiveCallBudget(t, 4)
	})

	t.Run("404_not_found_on_unknown_project_id_makes_zero_upstream_calls", func(t *testing.T) {
		env := newBacklinksHTTPTestEnv(t, nil, nil)
		unknownBase := "/api/v1/projects/" + uuid.New().String() + "/backlinks"

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, unknownBase + "/summary", `{"target":"example.com"}`},
			{http.MethodPost, unknownBase + "/list", `{"target":"example.com"}`},
			{http.MethodPost, unknownBase + "/referring-domains", `{"target":"example.com"}`},
			{http.MethodPost, unknownBase + "/pages", `{"target":"example.com"}`},
			{http.MethodPost, unknownBase + "/history", `{"target":"example.com"}`},
			{http.MethodGet, unknownBase + "/snapshots", ""},
			{http.MethodPost, unknownBase + "/snapshots", `{"target":"example.com"}`},
		} {
			rec := env.do(tc.method, tc.path, tc.body, true)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s status = %d, want 404 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "NOT_FOUND" {
				t.Fatalf("%s %s envelope = %+v, want NOT_FOUND", tc.method, tc.path, errEnv)
			}
		}
		if got := len(env.vendor.Calls()); got != 0 {
			t.Fatalf("unknown projectId made %d upstream calls, want 0", got)
		}
		if got := env.ledgerCount(t); got != 0 {
			t.Fatalf("unknown projectId wrote %d ledger entries, want 0", got)
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("402_budget_exceeded_when_max_cost_usd_below_estimate", func(t *testing.T) {
		env := newBacklinksHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/backlinks"

		for _, body := range []string{
			`{"target":"example.com","max_cost_usd":0.001}`,
			`{"target":"example.com","max_cost_usd":0}`,
		} {
			rec := env.do(http.MethodPost, base+"/summary", body, true)
			if rec.Code != http.StatusPaymentRequired {
				t.Fatalf("body=%s status = %d, want 402 (resp=%s)", body, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "BUDGET_EXCEEDED" {
				t.Fatalf("body=%s envelope = %+v, want BUDGET_EXCEEDED", body, errEnv)
			}
		}
		if got := len(env.vendor.Calls()); got != 0 {
			t.Fatalf("budget exceeded made %d upstream calls, want 0", got)
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("412_external_not_configured_when_credentials_absent", func(t *testing.T) {
		env := newBacklinksHTTPTestEnv(t, func(cfg *config.Config) {
			cfg.External.DataForSEO.Login = ""
			cfg.External.DataForSEO.Password = ""
		}, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/backlinks"

		rec := env.do(http.MethodPost, base+"/list", `{"target":"example.com"}`, true)
		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("status = %d, want 412 (body=%s)", rec.Code, rec.Body.String())
		}
		var errEnv apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "EXTERNAL_NOT_CONFIGURED" {
			t.Fatalf("envelope = %+v, want EXTERNAL_NOT_CONFIGURED", errEnv)
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("503_upstream_unavailable_with_zero_secret_echo_in_body_or_logs", func(t *testing.T) {
		env := newBacklinksHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/backlinks"

		basicCred := base64.StdEncoding.EncodeToString([]byte(blTestDFSLogin + ":" + blTestDFSPassword))
		rawBasicCred := base64.RawStdEncoding.EncodeToString([]byte(blTestDFSLogin + ":" + blTestDFSPassword))

		// Script 3 attempts (initial + 2 transient retries) returning DataForSEO 50000 containing canary secrets.
		for range 3 {
			env.vendor.Enqueue(mustBacklinksInlineCassette(
				t,
				"backlinks-rows-50000-secret",
				http.MethodPost,
				"/v3/backlinks/backlinks/live",
				http.StatusOK,
				map[string]any{
					"status_code":    50000,
					"status_message": "backend overload login=" + blTestDFSLogin + " pass=" + blTestDFSPassword + " b64=" + basicCred + " raw=" + rawBasicCred,
					"cost":           0,
					"tasks_count":    0,
					"tasks_error":    0,
					"tasks":          []any{},
				},
			))
		}

		rec := env.do(http.MethodPost, base+"/list", `{"target":"example.com"}`, true)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		var errEnv apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "UPSTREAM_UNAVAILABLE" {
			t.Fatalf("envelope = %+v, want UPSTREAM_UNAVAILABLE", errEnv)
		}

		// Also verify raw HTTP 503 with embedded credentials returns 503 UPSTREAM_UNAVAILABLE with zero secret echo.
		for range 3 {
			env.vendor.Enqueue(mustBacklinksInlineCassette(
				t,
				"backlinks-pages-http-503-secret",
				http.MethodPost,
				"/v3/backlinks/domain_pages_summary/live",
				http.StatusServiceUnavailable,
				map[string]any{
					"error": "upstream down " + blTestDFSLogin + ":" + blTestDFSPassword + " " + basicCred,
				},
			))
		}
		recHTTP503 := env.do(http.MethodPost, base+"/pages", `{"target":"example.com"}`, true)
		if recHTTP503.Code != http.StatusServiceUnavailable {
			t.Fatalf("raw HTTP 503 status = %d, want 503 (body=%s)", recHTTP503.Code, recHTTP503.Body.String())
		}
		var errEnvHTTP503 apiErrorEnvelope
		if err := json.Unmarshal(recHTTP503.Body.Bytes(), &errEnvHTTP503); err != nil || errEnvHTTP503.Code != "UPSTREAM_UNAVAILABLE" {
			t.Fatalf("raw HTTP 503 envelope = %+v, want UPSTREAM_UNAVAILABLE", errEnvHTTP503)
		}

		secrets := []string{blTestDFSLogin, blTestDFSPassword, basicCred, rawBasicCred}
		assertNoSecretLeak(t, "503 response body", rec.Body.String(), secrets...)
		assertNoSecretLeak(t, "raw HTTP 503 response body", recHTTP503.Body.String(), secrets...)
		assertNoSecretLeak(t, "503 captured logs", env.logBuf.String(), secrets...)
		env.vendor.AssertPositiveCallBudget(t, 3)
	})
}

func TestHTTPBacklinks_EstimateOnlyAndSaveSnapshotNoSideEffects(t *testing.T) {
	t.Parallel()

	env := newBacklinksHTTPTestEnv(t, nil, nil)
	base := "/api/v1/projects/" + env.projectID.String() + "/backlinks"

	cases := []struct {
		name string
		path string
		body string
	}{
		{
			name: "summary_with_save_snapshot_and_estimate_only",
			path: base + "/summary",
			body: `{"target":"example.com","save_snapshot":true,"estimate_only":true}`,
		},
		{
			name: "snapshots_capture_with_estimate_only",
			path: base + "/snapshots",
			body: `{"target":"example.com","estimate_only":true}`,
		},
		{
			name: "list_with_estimate_only",
			path: base + "/list",
			body: `{"target":"example.com","estimate_only":true}`,
		},
		{
			name: "referring_domains_with_estimate_only",
			path: base + "/referring-domains",
			body: `{"target":"example.com","estimate_only":true}`,
		},
		{
			name: "pages_with_estimate_only",
			path: base + "/pages",
			body: `{"target":"example.com","estimate_only":true}`,
		},
		{
			name: "history_with_estimate_only",
			path: base + "/history",
			body: `{"target":"example.com","estimate_only":true}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST %s status = %d, want 200 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("POST %s Cache-Control = %q, want no-store", tc.path, cc)
			}
			var resp struct {
				EstimateOnly bool                        `json:"estimate_only"`
				Estimate     external.CostEstimateReport `json:"estimate"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal estimate response: %v (body=%s)", err, rec.Body.String())
			}
			if !resp.EstimateOnly {
				t.Fatalf("expected estimate_only=true, got false (body=%s)", rec.Body.String())
			}
			if resp.Estimate.EstimatedUSD <= 0 {
				t.Fatalf("expected estimate.estimated_usd > 0, got %v (%+v)", resp.Estimate.EstimatedUSD, resp.Estimate)
			}
		})
	}

	if got := len(env.vendor.Calls()); got != 0 {
		t.Fatalf("estimate_only made %d upstream calls, want 0", got)
	}
	if got := env.ledgerCount(t); got != 0 {
		t.Fatalf("estimate_only wrote %d ledger rows, want 0", got)
	}
	env.vendor.AssertPositiveCallBudget(t, 0)

	// Verify GET /snapshots returns empty [] (no snapshot saved).
	recSnaps := env.do(http.MethodGet, base+"/snapshots", "", true)
	if recSnaps.Code != http.StatusOK {
		t.Fatalf("GET /snapshots status = %d, want 200 (body=%s)", recSnaps.Code, recSnaps.Body.String())
	}
	if strings.Contains(recSnaps.Body.String(), `"snapshots":null`) {
		t.Fatalf("GET /snapshots returned null instead of []: %s", recSnaps.Body.String())
	}
	var snapsResp struct {
		Snapshots []backlinks.BacklinkSnapshot `json:"snapshots"`
	}
	if err := json.Unmarshal(recSnaps.Body.Bytes(), &snapsResp); err != nil {
		t.Fatalf("unmarshal snapshots: %v", err)
	}
	if len(snapsResp.Snapshots) != 0 {
		t.Fatalf("GET /snapshots len = %d, want 0", len(snapsResp.Snapshots))
	}
}

func TestHTTPBacklinks_WriteDeadlineExtension(t *testing.T) {
	t.Parallel()

	summaryCassette := dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200")
	historyCassette := dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200")
	rowsCassette := dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200")
	rdCassette := dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200")
	pagesCassette := dummyvendor.Load(t, "dataforseo_v3", "backlinks-domain-pages-200")

	var hits atomic.Int32
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/backlinks/summary/live":
			_, _ = w.Write(summaryCassette.Response.Body)
		case "/v3/backlinks/history/live":
			_, _ = w.Write(historyCassette.Response.Body)
		case "/v3/backlinks/backlinks/live":
			_, _ = w.Write(rowsCassette.Response.Body)
		case "/v3/backlinks/referring_domains/live":
			_, _ = w.Write(rdCassette.Response.Body)
		case "/v3/backlinks/domain_pages_summary/live":
			_, _ = w.Write(pagesCassette.Response.Body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer slowUpstream.Close()

	env := newBacklinksHTTPTestEnv(t, func(cfg *config.Config) {
		cfg.External.DataForSEO.BaseURL = slowUpstream.URL
	}, func(opts *httpserver.Options) {
		opts.WriteTimeout = 150 * time.Millisecond
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- env.srv.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		<-serveErrCh
	})

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}

	exReq, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+env.srv.BootstrapToken()+`"}`))
	if err != nil {
		t.Fatalf("build auth request: %v", err)
	}
	exReq.Header.Set("Content-Type", "application/json")
	exResp, err := client.Do(exReq)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	var sessionCookie *http.Cookie
	for _, c := range exResp.Cookies() {
		if c.Name == httpserver.SessionCookieName {
			sessionCookie = c
		}
	}
	_ = exResp.Body.Close()
	if sessionCookie == nil {
		t.Fatal("missing session cookie from auth exchange")
	}

	// Verify all 6 synchronous paid POST endpoints extend their write deadline past WriteTimeout=150ms.
	basePath := "/api/v1/projects/" + env.projectID.String() + "/backlinks"
	type slowPostCase struct {
		name       string
		path       string
		body       string
		wantStatus int
	}
	postCalls := []slowPostCase{
		{"summary", basePath + "/summary", `{"target":"example.com"}`, http.StatusOK},
		{"list", basePath + "/list", `{"target":"example.com"}`, http.StatusOK},
		{"referring_domains", basePath + "/referring-domains", `{"target":"example.com"}`, http.StatusOK},
		{"pages", basePath + "/pages", `{"target":"example.com"}`, http.StatusOK},
		{"history", basePath + "/history", `{"target":"example.org","date_from":"2026-01-01","date_to":"2026-11-28"}`, http.StatusOK},
		{"snapshots", basePath + "/snapshots", `{"target":"other.example.net","scope":"domain"}`, http.StatusCreated},
	}

	var wg sync.WaitGroup
	errs := make(chan string, len(postCalls))
	for _, tc := range postCalls {
		wg.Add(1)
		go func(tc slowPostCase) {
			defer wg.Done()
			req, reqErr := http.NewRequest(http.MethodPost, baseURL+tc.path, strings.NewReader(tc.body))
			if reqErr != nil {
				errs <- tc.name + ": build request: " + reqErr.Error()
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(sessionCookie)

			resp, doErr := client.Do(req)
			if doErr != nil {
				errs <- tc.name + ": failed (possible premature WriteTimeout): " + doErr.Error()
				return
			}
			defer resp.Body.Close()
			rawBody, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				errs <- tc.name + ": read body: " + readErr.Error()
				return
			}
			if resp.StatusCode != tc.wantStatus {
				errs <- tc.name + ": status=" + http.StatusText(resp.StatusCode) + " body=" + string(rawBody)
				return
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
				errs <- tc.name + ": Cache-Control=" + cc
				return
			}
		}(tc)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
	if hits.Load() < 6 {
		t.Fatalf("expected slow upstream to serve all 6 POST endpoints, got %d hits", hits.Load())
	}
}
