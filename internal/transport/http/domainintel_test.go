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

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/keywords"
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
	diTestDFSLogin    = "di-canary-user@example.com"
	diTestDFSPassword = "di-canary-pass-776655"
)

type domainIntelHTTPTestEnv struct {
	srv       *httpserver.Server
	handler   http.Handler
	cookie    *http.Cookie
	vendor    *dummyvendor.Server
	clk       *fakeclock.Clock
	bundle    *db.Bundle
	projectID uuid.UUID
	logBuf    *syncBuffer
}

func newDomainIntelHTTPTestEnv(
	t *testing.T,
	cfgMut func(*config.Config),
	optsMut func(*httpserver.Options),
) *domainIntelHTTPTestEnv {
	t.Helper()

	bundle := openExternalTestSQLiteBundle(t)
	ctx := context.Background()

	projSvc := projects.NewService(bundle.Projects)
	dom := "example.com"
	proj, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "B2B SaaS Domain Intel HTTP Project",
		Domain: &dom,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	vendor := dummyvendor.New(t)
	clk := fakeclock.New(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))

	cfg := config.DefaultConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = 0
	cfg.External.DataForSEO.Login = diTestDFSLogin
	cfg.External.DataForSEO.Password = diTestDFSPassword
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
	locations := keywords.NewLocationCatalog(dfs, cache)

	diSvc := domainintel.NewService(domainintel.ServiceOptions{
		DFS:         dfs,
		BudgetGuard: guard,
		Cache:       cache,
		Projects:    projSvc,
		Locations:   locations,
		Logger:      logger,
		Now:         clk.Now,
	})

	opts := httpserver.Options{
		Config:      cfg,
		Logger:      logger,
		Projects:    projSvc,
		BudgetGuard: guard,
		DataForSEO:  dfs,
		DomainIntel: diSvc,
	}
	if optsMut != nil {
		optsMut(&opts)
	}

	srv := newTestServer(t, opts)
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	return &domainIntelHTTPTestEnv{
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

func (e *domainIntelHTTPTestEnv) do(method, path, body string, withAuth bool) *httptest.ResponseRecorder {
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

func (e *domainIntelHTTPTestEnv) ledgerCount(t *testing.T) int {
	t.Helper()
	_, total, err := e.bundle.SpendLedger.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 100})
	if err != nil {
		t.Fatalf("spend ledger ListEntries: %v", err)
	}
	return total
}

func mustDomainIntelInlineCassette(t *testing.T, name, method, path string, status int, body any) dummyvendor.Cassette {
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
		Provenance: "inline http domainintel test fixture",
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

func TestHTTPDomainIntel_AllFiveEndpoints(t *testing.T) {
	t.Parallel()

	t.Run("unauthenticated_and_method_and_body_guards", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/domain"

		routes := []struct {
			path string
			body string
		}{
			{base + "/overview", `{"domain":"example.com"}`},
			{base + "/ranked-keywords", `{"domain":"example.com"}`},
			{base + "/relevant-pages", `{"domain":"example.com"}`},
			{base + "/serp-competitors", `{"keywords":["b2b saas analytics"]}`},
			{base + "/suggested-keywords", `{"domain":"example.com"}`},
		}

		// 1. Unauthenticated requests -> 401 UNAUTHORIZED.
		for _, tc := range routes {
			rec := env.do(http.MethodPost, tc.path, tc.body, false)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("POST %s unauth status = %d, want 401 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "UNAUTHORIZED" {
				t.Fatalf("POST %s unauth envelope = %+v (err=%v), want UNAUTHORIZED", tc.path, errEnv, err)
			}
		}

		// 2. Disallowed GET method -> 405 METHOD_NOT_ALLOWED.
		for _, tc := range routes {
			rec := env.do(http.MethodGet, tc.path, "", true)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("GET %s status = %d, want 405 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "METHOD_NOT_ALLOWED" {
				t.Fatalf("GET %s envelope = %+v (err=%v), want METHOD_NOT_ALLOWED", tc.path, errEnv, err)
			}
		}

		// 3. Unknown JSON fields -> 400 VALIDATION_ERROR (DisallowUnknownFields).
		unknownFieldCases := []struct {
			path string
			body string
		}{
			{base + "/overview", `{"domain":"example.com","unknown_field":true}`},
			{base + "/ranked-keywords", `{"domain":"example.com","filters":{"bogus_filter":1}}`},
			{base + "/relevant-pages", `{"domain":"example.com","extra_field":"bad"}`},
			{base + "/serp-competitors", `{"keywords":["b2b crm"],"unexpected":123}`},
			{base + "/suggested-keywords", `{"domain":"example.com","unknown":1}`},
		}
		for _, tc := range unknownFieldCases {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s unknown field status = %d, want 400 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("POST %s Cache-Control = %q, want no-store", tc.path, cc)
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("POST %s unknown field envelope = %+v (err=%v), want VALIDATION_ERROR", tc.path, errEnv, err)
			}
		}

		// 4. Oversized body (> 1 MiB) -> 413 PAYLOAD_TOO_LARGE.
		oversized := `{"domain":"example.com","scope":"` + strings.Repeat("a", (1<<20)+64) + `"}`
		recOver := env.do(http.MethodPost, base+"/overview", oversized, true)
		if recOver.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized status = %d, want 413 (body=%s)", recOver.Code, recOver.Body.String())
		}
		if cc := recOver.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("oversized Cache-Control = %q, want no-store", cc)
		}

		// 5. Invalid project UUID, pagination bounds, scope, and max_cost_usd -> 400 VALIDATION_ERROR.
		badCases := []struct {
			path string
			body string
		}{
			{"/api/v1/projects/not-a-uuid/domain/overview", `{"domain":"example.com"}`},
			{base + "/overview", `{"domain":"example.com","scope":"bogus"}`},
			{base + "/overview", `{"domain":"example.com","max_cost_usd":-0.01}`},
			{base + "/ranked-keywords", `{"domain":"example.com","page":0}`},
			{base + "/ranked-keywords", `{"domain":"example.com","page":-1}`},
			{base + "/ranked-keywords", `{"domain":"example.com","page_size":0}`},
			{base + "/ranked-keywords", `{"domain":"example.com","page_size":25}`},
			{base + "/relevant-pages", `{"domain":"example.com","page":0}`},
			{base + "/relevant-pages", `{"domain":"example.com","page_size":75}`},
			{base + "/serp-competitors", `{"keywords":["b2b crm"],"limit":0}`},
			{base + "/serp-competitors", `{"keywords":["b2b crm"],"limit":101}`},
			{base + "/serp-competitors", `{"keywords":["b2b crm"],"offset":-1}`},
			{base + "/suggested-keywords", `{"domain":"example.com","max_cost_usd":1e20}`},
		}
		for _, tc := range badCases {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s body=%s status = %d, want 400 (resp=%s)", tc.path, tc.body, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("POST %s body=%s envelope = %+v, want VALIDATION_ERROR", tc.path, tc.body, errEnv)
			}
		}

		env.vendor.AssertPositiveCallBudget(t, 0)
		if len(env.vendor.Calls()) != 0 {
			t.Fatalf("guard cases made %d upstream calls, want 0", len(env.vendor.Calls()))
		}
	})

	t.Run("unknown_project_id_returns_404_not_found_at_zero_calls", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		unknownBase := "/api/v1/projects/" + uuid.New().String() + "/domain"

		for _, tc := range []struct {
			path string
			body string
		}{
			{unknownBase + "/overview", `{"domain":"example.com"}`},
			{unknownBase + "/ranked-keywords", `{"domain":"example.com"}`},
			{unknownBase + "/relevant-pages", `{"domain":"example.com"}`},
			{unknownBase + "/serp-competitors", `{"keywords":["b2b crm"]}`},
			{unknownBase + "/suggested-keywords", `{"domain":"example.com"}`},
		} {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("POST %s status = %d, want 404 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "NOT_FOUND" {
				t.Fatalf("POST %s envelope = %+v, want NOT_FOUND", tc.path, errEnv)
			}
		}
		if len(env.vendor.Calls()) != 0 || env.ledgerCount(t) != 0 {
			t.Fatalf("unknown project caused calls=%d ledger=%d, want 0/0", len(env.vendor.Calls()), env.ledgerCount(t))
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("iceland_location_code_2352_returns_400_at_zero_calls", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/domain"

		for _, tc := range []struct {
			path string
			body string
		}{
			{base + "/overview", `{"domain":"example.com","location_code":2352}`},
			{base + "/ranked-keywords", `{"domain":"example.com","location_code":2352}`},
			{base + "/relevant-pages", `{"domain":"example.com","location_code":2352}`},
			{base + "/serp-competitors", `{"keywords":["b2b crm"],"location_code":2352}`},
			{base + "/suggested-keywords", `{"domain":"example.com","location_code":2352}`},
		} {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s Iceland status = %d, want 400 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "VALIDATION_ERROR" {
				t.Fatalf("POST %s Iceland envelope = %+v, want VALIDATION_ERROR", tc.path, errEnv)
			}
			if !strings.Contains(errEnv.Error, "Domain analytics is not available for this country") {
				t.Fatalf("POST %s Iceland error = %q, want Labs country message", tc.path, errEnv.Error)
			}
		}
		if len(env.vendor.Calls()) != 0 || env.ledgerCount(t) != 0 {
			t.Fatalf("Iceland guard caused calls=%d ledger=%d, want 0/0", len(env.vendor.Calls()), env.ledgerCount(t))
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("max_cost_usd_0_0001_returns_402_budget_exceeded_at_zero_calls", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/domain"

		for _, tc := range []struct {
			path string
			body string
		}{
			{base + "/overview", `{"domain":"example.com","max_cost_usd":0.0001}`},
			{base + "/ranked-keywords", `{"domain":"example.com","max_cost_usd":0.0001}`},
			{base + "/relevant-pages", `{"domain":"example.com","max_cost_usd":0.0001}`},
			{base + "/serp-competitors", `{"keywords":["b2b crm"],"max_cost_usd":0.0001}`},
			{base + "/suggested-keywords", `{"domain":"example.com","max_cost_usd":0.0001}`},
		} {
			rec := env.do(http.MethodPost, tc.path, tc.body, true)
			if rec.Code != http.StatusPaymentRequired {
				t.Fatalf("POST %s budget status = %d, want 402 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			var errEnv apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "BUDGET_EXCEEDED" {
				t.Fatalf("POST %s budget envelope = %+v, want BUDGET_EXCEEDED", tc.path, errEnv)
			}
		}
		if len(env.vendor.Calls()) != 0 || env.ledgerCount(t) != 0 {
			t.Fatalf("budget exceeded caused calls=%d ledger=%d, want 0/0", len(env.vendor.Calls()), env.ledgerCount(t))
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("upstream_502_load_balancer_returns_503_upstream_unavailable_without_secret_echo", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/domain"

		// DataForSEOClient retries transient 5xx twice (3 total attempts).
		for range 3 {
			env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "load-balancer-502"))
		}

		rec := env.do(http.MethodPost, base+"/overview", `{"domain":"example.com"}`, true)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST /overview 502 status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /overview 502 Cache-Control = %q, want no-store", cc)
		}
		var errEnv apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil || errEnv.Code != "UPSTREAM_UNAVAILABLE" {
			t.Fatalf("POST /overview 502 envelope = %+v, want UPSTREAM_UNAVAILABLE", errEnv)
		}

		// Also verify raw 503 with embedded canary credentials does not echo secrets in body or logs.
		basicCred := base64.StdEncoding.EncodeToString([]byte(diTestDFSLogin + ":" + diTestDFSPassword))
		rawBasicCred := base64.RawStdEncoding.EncodeToString([]byte(diTestDFSLogin + ":" + diTestDFSPassword))
		for range 3 {
			env.vendor.Enqueue(mustDomainIntelInlineCassette(
				t,
				"labs-pages-503-secret",
				http.MethodPost,
				"/v3/dataforseo_labs/google/relevant_pages/live",
				http.StatusServiceUnavailable,
				map[string]any{
					"status_code":    50300,
					"status_message": "backend down login=" + diTestDFSLogin + " pass=" + diTestDFSPassword + " b64=" + basicCred + " raw=" + rawBasicCred,
				},
			))
		}
		rec503 := env.do(http.MethodPost, base+"/relevant-pages", `{"domain":"example.com"}`, true)
		if rec503.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST /relevant-pages 503 status = %d, want 503 (body=%s)", rec503.Code, rec503.Body.String())
		}
		secrets := []string{diTestDFSLogin, diTestDFSPassword, basicCred, rawBasicCred}
		assertNoSecretLeak(t, "502 response body", rec.Body.String(), secrets...)
		assertNoSecretLeak(t, "503 response body", rec503.Body.String(), secrets...)
		assertNoSecretLeak(t, "502/503 logs", env.logBuf.String(), secrets...)
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("estimate_only_true_returns_200_envelope_at_zero_calls", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/domain"

		for _, tc := range []struct {
			name string
			path string
			body string
		}{
			{"overview", base + "/overview", `{"domain":"example.com","estimate_only":true}`},
			{"ranked_keywords", base + "/ranked-keywords", `{"domain":"example.com","estimate_only":true}`},
			{"relevant_pages", base + "/relevant-pages", `{"domain":"example.com","estimate_only":true}`},
			{"serp_competitors", base + "/serp-competitors", `{"keywords":["b2b saas analytics"],"estimate_only":true}`},
			{"suggested_keywords", base + "/suggested-keywords", `{"domain":"example.com","estimate_only":true}`},
		} {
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
					t.Fatalf("expected estimate_only=true (body=%s)", rec.Body.String())
				}
				if resp.Estimate.EstimatedUSD <= 0 {
					t.Fatalf("expected estimate.estimated_usd > 0, got %+v", resp.Estimate)
				}
			})
		}

		if len(env.vendor.Calls()) != 0 || env.ledgerCount(t) != 0 {
			t.Fatalf("estimate_only caused calls=%d ledger=%d, want 0/0", len(env.vendor.Calls()), env.ledgerCount(t))
		}
		env.vendor.AssertPositiveCallBudget(t, 0)
	})

	t.Run("happy_path_all_five_endpoints_and_spec_4_1_shapes", func(t *testing.T) {
		env := newDomainIntelHTTPTestEnv(t, nil, nil)
		base := "/api/v1/projects/" + env.projectID.String() + "/domain"

		// 1. POST /domain/overview (narrow subfolder scope sets domain_wide=true).
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))
		recOv := env.do(http.MethodPost, base+"/overview", `{"domain":"example.com/blog","scope":"subfolder","location_code":2840,"language_code":"en"}`, true)
		if recOv.Code != http.StatusOK {
			t.Fatalf("POST /overview status = %d, want 200 (body=%s)", recOv.Code, recOv.Body.String())
		}
		if cc := recOv.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /overview Cache-Control = %q, want no-store", cc)
		}
		var ovResp domainintel.DomainOverviewResult
		if err := json.Unmarshal(recOv.Body.Bytes(), &ovResp); err != nil {
			t.Fatalf("unmarshal /overview: %v (body=%s)", err, recOv.Body.String())
		}
		if ovResp.Domain != "example.com" || ovResp.DisplayTarget != "example.com/blog" || ovResp.Scope != domainintel.ScopeSubfolder || !ovResp.DomainWide {
			t.Fatalf("unexpected /overview target/scope/domain_wide: %+v", ovResp)
		}
		if ovResp.OrganicTraffic == nil || *ovResp.OrganicTraffic != 28501 || ovResp.OrganicKeywords == nil || *ovResp.OrganicKeywords != 1420 || !ovResp.HasData || ovResp.FetchedAt.IsZero() || ovResp.CacheHit {
			t.Fatalf("unexpected /overview metrics: %+v", ovResp)
		}

		// Cross-scope cache hit on subdomains sets domain_wide=false and cache_hit=true at 0 calls.
		recOvCached := env.do(http.MethodPost, base+"/overview", `{"domain":"example.com","scope":"subdomains"}`, true)
		if recOvCached.Code != http.StatusOK {
			t.Fatalf("POST /overview cached status = %d, want 200 (body=%s)", recOvCached.Code, recOvCached.Body.String())
		}
		var ovCached domainintel.DomainOverviewResult
		if err := json.Unmarshal(recOvCached.Body.Bytes(), &ovCached); err != nil {
			t.Fatalf("unmarshal /overview cached: %v", err)
		}
		if ovCached.DomainWide || !ovCached.CacheHit || ovCached.Scope != domainintel.ScopeSubdomains {
			t.Fatalf("expected domain_wide=false cache_hit=true, got %+v", ovCached)
		}

		// 2. POST /domain/ranked-keywords (omitted page/page_size defaults to 1/50).
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))
		recRK := env.do(http.MethodPost, base+"/ranked-keywords", `{
			"domain": "example.com",
			"scope": "subdomains",
			"item_types": ["organic", "featured_snippet"],
			"sort_mode": "rank",
			"sort_order": "asc",
			"filters": {"include": "saas", "min_vol": 100, "max_rank": 20},
			"search": "b2b"
		}`, true)
		if recRK.Code != http.StatusOK {
			t.Fatalf("POST /ranked-keywords status = %d, want 200 (body=%s)", recRK.Code, recRK.Body.String())
		}
		if cc := recRK.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /ranked-keywords Cache-Control = %q, want no-store", cc)
		}
		var rkResp domainintel.RankedKeywordsPage
		if err := json.Unmarshal(recRK.Body.Bytes(), &rkResp); err != nil {
			t.Fatalf("unmarshal /ranked-keywords: %v (body=%s)", err, recRK.Body.String())
		}
		if rkResp.Domain != "example.com" || rkResp.Page != 1 || rkResp.PageSize != 50 || rkResp.TotalCount == nil || *rkResp.TotalCount != 2 || rkResp.HasMore || len(rkResp.Keywords) != 2 || rkResp.FetchedAt.IsZero() || rkResp.CacheHit {
			t.Fatalf("unexpected /ranked-keywords response: %+v", rkResp)
		}

		// 3. POST /domain/relevant-pages.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-relevant-pages-200"))
		recRP := env.do(http.MethodPost, base+"/relevant-pages", `{
			"domain": "example.com",
			"scope": "domain",
			"page": 1,
			"page_size": 50,
			"sort_mode": "traffic",
			"sort_order": "desc",
			"filters": {"min_traffic": 10}
		}`, true)
		if recRP.Code != http.StatusOK {
			t.Fatalf("POST /relevant-pages status = %d, want 200 (body=%s)", recRP.Code, recRP.Body.String())
		}
		if cc := recRP.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /relevant-pages Cache-Control = %q, want no-store", cc)
		}
		var rpResp domainintel.RelevantPagesPage
		if err := json.Unmarshal(recRP.Body.Bytes(), &rpResp); err != nil {
			t.Fatalf("unmarshal /relevant-pages: %v (body=%s)", err, recRP.Body.String())
		}
		if rpResp.Domain != "example.com" || rpResp.Page != 1 || rpResp.PageSize != 50 || rpResp.TotalCount == nil || *rpResp.TotalCount != 2 || len(rpResp.Pages) != 2 || rpResp.FetchedAt.IsZero() || rpResp.CacheHit {
			t.Fatalf("unexpected /relevant-pages response: %+v", rpResp)
		}

		// 4. POST /domain/serp-competitors (exclude_domains filters docs.example.com).
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-serp-competitors-200"))
		recComp := env.do(http.MethodPost, base+"/serp-competitors", `{
			"keywords": ["b2b saas analytics platform", "b2b seo strategy guide"],
			"item_types": ["organic", "local_pack"],
			"include_subdomains": false,
			"exclude_domains": ["example.com"],
			"sort_by": "visibility",
			"limit": 50,
			"offset": 0
		}`, true)
		if recComp.Code != http.StatusOK {
			t.Fatalf("POST /serp-competitors status = %d, want 200 (body=%s)", recComp.Code, recComp.Body.String())
		}
		if cc := recComp.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /serp-competitors Cache-Control = %q, want no-store", cc)
		}
		var compResp domainintel.SerpCompetitorsResult
		if err := json.Unmarshal(recComp.Body.Bytes(), &compResp); err != nil {
			t.Fatalf("unmarshal /serp-competitors: %v (body=%s)", err, recComp.Body.String())
		}
		if compResp.CacheHit || len(compResp.Competitors) != 2 || compResp.Competitors[0].Domain != "alpha.example.org" || compResp.Competitors[1].Domain != "beta.example.net" {
			t.Fatalf("unexpected /serp-competitors response: %+v", compResp)
		}

		// 5. POST /domain/suggested-keywords.
		env.vendor.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))
		recSug := env.do(http.MethodPost, base+"/suggested-keywords", `{"domain":"example.com","scope":"subdomains"}`, true)
		if recSug.Code != http.StatusOK {
			t.Fatalf("POST /suggested-keywords status = %d, want 200 (body=%s)", recSug.Code, recSug.Body.String())
		}
		if cc := recSug.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("POST /suggested-keywords Cache-Control = %q, want no-store", cc)
		}
		var sugResp domainintel.SuggestedKeywordsResult
		if err := json.Unmarshal(recSug.Body.Bytes(), &sugResp); err != nil {
			t.Fatalf("unmarshal /suggested-keywords: %v (body=%s)", err, recSug.Body.String())
		}
		if sugResp.Domain != "example.com" || len(sugResp.Keywords) != 2 || sugResp.FetchedAt.IsZero() || sugResp.CacheHit {
			t.Fatalf("unexpected /suggested-keywords response: %+v", sugResp)
		}

		// ranked_keywords/live is hit twice (ranked-keywords + suggested-keywords); every other route once.
		env.vendor.AssertPositiveCallBudget(t, 2)
	})
}

func TestHTTPDomainIntel_WriteDeadlineExtension(t *testing.T) {
	t.Parallel()

	overviewCassette := dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200")
	rankedCassette := dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200")
	pagesCassette := dummyvendor.Load(t, "dataforseo_v3", "labs-relevant-pages-200")
	compCassette := dummyvendor.Load(t, "dataforseo_v3", "labs-serp-competitors-200")

	var hits atomic.Int32
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/dataforseo_labs/google/domain_rank_overview/live":
			_, _ = w.Write(overviewCassette.Response.Body)
		case "/v3/dataforseo_labs/google/ranked_keywords/live":
			_, _ = w.Write(rankedCassette.Response.Body)
		case "/v3/dataforseo_labs/google/relevant_pages/live":
			_, _ = w.Write(pagesCassette.Response.Body)
		case "/v3/dataforseo_labs/google/serp_competitors/live":
			_, _ = w.Write(compCassette.Response.Body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer slowUpstream.Close()

	env := newDomainIntelHTTPTestEnv(t, func(cfg *config.Config) {
		cfg.External.DataForSEO.BaseURL = slowUpstream.URL
	}, func(opts *httpserver.Options) {
		opts.WriteTimeout = 120 * time.Millisecond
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
	client := netguard.NewTestClientAllowLoopback(netguard.WithTimeout(10 * time.Second)).HTTPClient()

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

	basePath := "/api/v1/projects/" + env.projectID.String() + "/domain"
	type slowCase struct {
		name string
		path string
		body string
	}
	cases := []slowCase{
		{"overview", basePath + "/overview", `{"domain":"example.com"}`},
		{"ranked_keywords", basePath + "/ranked-keywords", `{"domain":"example.com"}`},
		{"relevant_pages", basePath + "/relevant-pages", `{"domain":"example.com"}`},
		{"serp_competitors", basePath + "/serp-competitors", `{"keywords":["b2b saas analytics"]}`},
		{"suggested_keywords", basePath + "/suggested-keywords", `{"domain":"example.org"}`},
	}

	var wg sync.WaitGroup
	errs := make(chan string, len(cases))
	for _, tc := range cases {
		wg.Add(1)
		go func(tc slowCase) {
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
			if resp.StatusCode != http.StatusOK {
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
	if hits.Load() != 5 {
		t.Fatalf("expected slow upstream to serve all 5 POST endpoints, got %d hits", hits.Load())
	}
}
