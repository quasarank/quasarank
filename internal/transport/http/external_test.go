package httpserver_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

const (
	extTestDFSLogin    = "canary-dfs-user@example.com"
	extTestDFSPassword = "canary-dfs-password-998877"
	extTestORAPIKey    = "canary-openrouter-key-332211"
)

func openExternalTestSQLiteBundle(t *testing.T) *db.Bundle {
	t.Helper()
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
}

type failingLedgerStore struct {
	domain.SpendLedgerStore
	err error
}

func (f failingLedgerStore) TodaySpend(context.Context, time.Time, *uuid.UUID) (domain.TodaySpendTotals, error) {
	return domain.TodaySpendTotals{}, f.err
}

func assertNoSecretLeak(t *testing.T, label, payload string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(payload, secret) {
			t.Fatalf("%s leaked secret %q in payload: %s", label, secret, payload)
		}
	}
}

func newExternalTestServer(
	t *testing.T,
	cfg config.Config,
	store domain.SpendLedgerStore,
	optsMut func(*httpserver.Options),
) (*httpserver.Server, *external.BudgetGuard) {
	t.Helper()
	settings := external.NewConfigSettingsProvider(cfg)
	guard := external.NewBudgetGuard(store, settings)
	cache := filecache.New(t.TempDir())
	ng := netguard.NewTestClientAllowLoopback()
	dfs := external.NewDataForSEOClient(settings, guard, cache,
		external.WithDataForSEONetGuard(ng),
		external.WithDataForSEOLargeNetGuard(ng),
	)
	llm := external.NewLLMClient(settings, guard, external.WithLLMNetGuard(ng))

	opts := httpserver.Options{
		Config:      cfg,
		BudgetGuard: guard,
		DataForSEO:  dfs,
		LLMClient:   llm,
	}
	if optsMut != nil {
		optsMut(&opts)
	}
	return newTestServer(t, opts), guard
}

func TestHTTPExternal_UnauthenticatedReturns401(t *testing.T) {
	t.Parallel()

	bundle := openExternalTestSQLiteBundle(t)
	cfg := config.DefaultConfig()
	srv, _ := newExternalTestServer(t, cfg, bundle.SpendLedger, nil)
	h := srv.Handler()

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/budget/summary", ""},
		{http.MethodGet, "/api/v1/external/balance", ""},
		{http.MethodPost, "/api/v1/external/check", `{"provider":"all"}`},
	}

	for _, tc := range cases {
		t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:7810"+tc.path, strings.NewReader(tc.body))
			req.Host = "127.0.0.1:7810"
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s status = %d, want 401 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHTTPExternal_BudgetSummaryAndFilters(t *testing.T) {
	t.Parallel()

	bundle := openExternalTestSQLiteBundle(t)
	ctx := context.Background()

	projSvc := projects.NewService(bundle.Projects)
	d1 := "alpha.example.com"
	proj1, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "Alpha",
		Domain: &d1,
	})
	if err != nil {
		t.Fatalf("create project 1: %v", err)
	}
	d2 := "beta.example.com"
	proj2, err := projSvc.Create(ctx, projects.CreateProjectInput{
		Name:   "Beta",
		Domain: &d2,
	})
	if err != nil {
		t.Fatalf("create project 2: %v", err)
	}

	cfg := config.DefaultConfig()
	cfg.External.DataForSEO.Login = extTestDFSLogin
	cfg.External.DataForSEO.Password = extTestDFSPassword
	cfg.External.OpenRouter.APIKey = extTestORAPIKey
	cfg.External.OpenRouter.BaseURL = "https://openrouter.ai/api/v1"
	cfg.External.OpenRouter.Model = "openai/gpt-5.6-luna"
	cfg.Budget.SingleCallUSDLimit = 2.0
	cfg.Budget.DailyUSDLimit = 10.0

	srv, guard := newExternalTestServer(t, cfg, bundle.SpendLedger, nil)
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	http200 := http.StatusOK
	up20000 := 20000

	res1, err := guard.Reserve(ctx, external.ReserveRequest{
		ProjectID:    &proj1.ID,
		Provider:     "dataforseo",
		Endpoint:     "/v3/dataforseo_labs/google/keyword_overview/live",
		Operation:    string(external.OperationLabsKeywordOverview),
		EstimatedUSD: 0.02,
	})
	if err != nil {
		t.Fatalf("reserve 1: %v", err)
	}
	if err := guard.Settle(ctx, res1, external.Settlement{
		ActualUSD:          0.015,
		HTTPStatus:         &http200,
		UpstreamStatusCode: &up20000,
	}); err != nil {
		t.Fatalf("settle 1: %v", err)
	}

	res2, err := guard.Reserve(ctx, external.ReserveRequest{
		ProjectID:    &proj2.ID,
		Provider:     "openrouter",
		Endpoint:     "/chat/completions",
		Operation:    string(external.OperationLLMChatCompletions),
		EstimatedUSD: 0.03,
	})
	if err != nil {
		t.Fatalf("reserve 2: %v", err)
	}
	// Leave res2 unsettled (in-flight reserved) to verify today_reserved_usd accounting.
	_ = res2

	if err := guard.RecordFree(ctx, external.FreeLedgerEntry{
		ProjectID:          &proj1.ID,
		Provider:           "dataforseo",
		Endpoint:           "/v3/appendix/user_data",
		Operation:          "free.user_data",
		HTTPStatus:         &http200,
		UpstreamStatusCode: &up20000,
	}); err != nil {
		t.Fatalf("record free: %v", err)
	}

	doGet := func(rawURL string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810"+rawURL, nil)
		req.Host = "127.0.0.1:7810"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	t.Run("summary_200_redacted_providers_and_no_store", func(t *testing.T) {
		rec := doGet("/api/v1/budget/summary")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		assertNoSecretLeak(t, "budget summary", rec.Body.String(),
			extTestDFSLogin, extTestDFSPassword, extTestORAPIKey)

		var got external.BudgetSummary
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		if !got.Providers.DataForSEO.Configured || got.Providers.DataForSEO.Mode != "direct" {
			t.Fatalf("dataforseo readiness = %+v, want configured/direct", got.Providers.DataForSEO)
		}
		if !got.Providers.OpenRouter.Configured || got.Providers.OpenRouter.Model != "openai/gpt-5.6-luna" {
			t.Fatalf("openrouter readiness = %+v, want configured/gpt-5.6-luna", got.Providers.OpenRouter)
		}
		if got.TodayPaidCallCount != 2 || got.TodayFreeCallCount != 1 {
			t.Fatalf("counts paid=%d free=%d, want 2/1", got.TodayPaidCallCount, got.TodayFreeCallCount)
		}
		if got.TotalEntries != 3 || len(got.RecentEntries) != 3 {
			t.Fatalf("entries total=%d len=%d, want 3/3", got.TotalEntries, len(got.RecentEntries))
		}
		if got.TodaySettledUSD != 0.015 || got.TodayReservedUSD != 0.03 || got.TodaySpendUSD != 0.045 {
			t.Fatalf("today spend settled=%v reserved=%v total=%v, want 0.015/0.03/0.045",
				got.TodaySettledUSD, got.TodayReservedUSD, got.TodaySpendUSD)
		}
	})

	t.Run("filters_project_provider_channel_limit_offset", func(t *testing.T) {
		rec := doGet("/api/v1/budget/summary?project_id=" + proj1.ID.String() + "&provider=dataforseo&channel=free&limit=1&offset=0")
		if rec.Code != http.StatusOK {
			t.Fatalf("filtered status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var got external.BudgetSummary
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal filtered summary: %v", err)
		}
		if got.TotalEntries != 1 || len(got.RecentEntries) != 1 || got.RecentEntries[0].Channel != "free" {
			t.Fatalf("filtered entries = %+v (total=%d), want 1 free entry", got.RecentEntries, got.TotalEntries)
		}

		// limit=0 returns 0 recent entries while preserving total_entries.
		recZero := doGet("/api/v1/budget/summary?limit=0")
		if recZero.Code != http.StatusOK {
			t.Fatalf("limit=0 status = %d, want 200 (body=%s)", recZero.Code, recZero.Body.String())
		}
		var gotZero external.BudgetSummary
		if err := json.Unmarshal(recZero.Body.Bytes(), &gotZero); err != nil {
			t.Fatalf("unmarshal limit=0 summary: %v", err)
		}
		if gotZero.TotalEntries != 3 || len(gotZero.RecentEntries) != 0 {
			t.Fatalf("limit=0 total=%d len=%d, want 3/0", gotZero.TotalEntries, len(gotZero.RecentEntries))
		}
	})

	t.Run("invalid_query_params_return_400", func(t *testing.T) {
		badQueries := []string{
			"/api/v1/budget/summary?project_id=not-a-uuid",
			"/api/v1/budget/summary?provider=unknown",
			"/api/v1/budget/summary?provider=" + "tr" + "eg",
			"/api/v1/budget/summary?channel=unknown",
			"/api/v1/budget/summary?limit=-1",
			"/api/v1/budget/summary?limit=201",
			"/api/v1/budget/summary?limit=abc",
			"/api/v1/budget/summary?offset=-1",
			"/api/v1/budget/summary?offset=xyz",
		}
		for _, q := range badQueries {
			rec := doGet(q)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET %s status = %d, want 400 (body=%s)", q, rec.Code, rec.Body.String())
			}
			var env apiErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Code != "VALIDATION_ERROR" {
				t.Fatalf("GET %s error envelope = %+v (err=%v), want VALIDATION_ERROR", q, env, err)
			}
		}
	})
}

func TestHTTPExternal_Balance(t *testing.T) {
	t.Parallel()

	t.Run("200_direct_under_zero_daily_budget_with_masked_login", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/appendix/user_data" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0,
				"tasks_count": 1,
				"tasks_error": 0,
				"tasks": [{
					"id": "task-1",
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"result": [{
						"login": "` + extTestDFSLogin + `",
						"timezone": "UTC",
						"money": {
							"total": 100.0,
							"balance": 42.75,
							"statistics": {"day": {"total": 1.25}, "minute": {"total": 0}}
						}
					}]
				}]
			}`))
		}))
		defer upstream.Close()

		bundle := openExternalTestSQLiteBundle(t)
		cfg := config.DefaultConfig()
		cfg.External.DataForSEO.Login = extTestDFSLogin
		cfg.External.DataForSEO.Password = extTestDFSPassword
		cfg.External.DataForSEO.BaseURL = upstream.URL
		cfg.Budget.DailyUSDLimit = 0 // Free auxiliary channel MUST bypass zero daily cap.

		srv, _ := newExternalTestServer(t, cfg, bundle.SpendLedger, nil)
		h := srv.Handler()
		cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/external/balance", nil)
		req.Host = "127.0.0.1:7810"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		assertNoSecretLeak(t, "external balance", rec.Body.String(), extTestDFSLogin, extTestDFSPassword)

		var got external.UserDataSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal balance: %v", err)
		}
		if got.Provider != "dataforseo" || got.Login != "ca***@example.com" || got.MoneyBalance != 42.75 || got.MoneyTotal != 100.0 {
			t.Fatalf("unexpected balance payload: %+v", got)
		}
	})

	t.Run("412_when_unconfigured", func(t *testing.T) {
		bundle := openExternalTestSQLiteBundle(t)
		cfg := config.DefaultConfig()
		srv, _ := newExternalTestServer(t, cfg, bundle.SpendLedger, nil)
		h := srv.Handler()
		cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/external/balance", nil)
		req.Host = "127.0.0.1:7810"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("status = %d, want 412 (body=%s)", rec.Code, rec.Body.String())
		}
		var env apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Code != "EXTERNAL_NOT_CONFIGURED" {
			t.Fatalf("error envelope = %+v, want EXTERNAL_NOT_CONFIGURED", env)
		}
	})

	t.Run("502_auth_failure_sanitized", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status_code":40100,"status_message":"unauthorized ` + extTestDFSLogin + `:` + extTestDFSPassword + `"}`))
		}))
		defer upstream.Close()

		bundle := openExternalTestSQLiteBundle(t)
		cfg := config.DefaultConfig()
		cfg.External.DataForSEO.Login = extTestDFSLogin
		cfg.External.DataForSEO.Password = extTestDFSPassword
		cfg.External.DataForSEO.BaseURL = upstream.URL

		srv, _ := newExternalTestServer(t, cfg, bundle.SpendLedger, nil)
		h := srv.Handler()
		cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/external/balance", nil)
		req.Host = "127.0.0.1:7810"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body=%s)", rec.Code, rec.Body.String())
		}
		assertNoSecretLeak(t, "502 auth response", rec.Body.String(), extTestDFSLogin, extTestDFSPassword)
		var env apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Code != "EXTERNAL_AUTH_FAILED" {
			t.Fatalf("error envelope = %+v, want EXTERNAL_AUTH_FAILED", env)
		}
		if env.Error == "" || strings.EqualFold(env.Error, "internal server error") {
			t.Fatalf("502 error message must preserve sanitized diagnostic text, got %q", env.Error)
		}
	})
}

func TestHTTPExternal_Check(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v3/appendix/user_data":
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks":[{"id":"t1","status_code":20000,"status_message":"Ok.","cost":0,"result":[{"login":"` + extTestDFSLogin + `","timezone":"UTC","money":{"total":50,"balance":25}}]}]}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5.6-luna"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	bundle := openExternalTestSQLiteBundle(t)
	cfg := config.DefaultConfig()
	cfg.External.DataForSEO.Login = extTestDFSLogin
	cfg.External.DataForSEO.Password = extTestDFSPassword
	cfg.External.DataForSEO.BaseURL = upstream.URL
	cfg.External.OpenRouter.APIKey = extTestORAPIKey
	cfg.External.OpenRouter.BaseURL = upstream.URL + "/v1"
	cfg.Budget.DailyUSDLimit = 0 // Must work at zero daily budget.

	srv, _ := newExternalTestServer(t, cfg, bundle.SpendLedger, nil)
	h := srv.Handler()
	cookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	doPost := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/external/check", strings.NewReader(body))
		req.Host = "127.0.0.1:7810"
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		name      string
		body      string
		wantCount int
	}{
		{"all_explicit", `{"provider":"all"}`, 2},
		{"empty_body_defaults_all", ``, 2},
		{"empty_object_defaults_all", `{}`, 2},
		{"dataforseo_only", `{"provider":"dataforseo"}`, 1},
		{"openrouter_only", `{"provider":"openrouter"}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doPost(tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cc)
			}
			assertNoSecretLeak(t, tc.name, rec.Body.String(), extTestDFSLogin, extTestDFSPassword, extTestORAPIKey)

			var payload struct {
				Checks []external.ConnectivityCheckResult `json:"checks"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal checks: %v", err)
			}
			if len(payload.Checks) != tc.wantCount {
				t.Fatalf("checks len = %d, want %d (%+v)", len(payload.Checks), tc.wantCount, payload.Checks)
			}
			for _, c := range payload.Checks {
				if !c.Configured || !c.OK {
					t.Fatalf("check failed unexpectedly: %+v", c)
				}
			}
		})
	}

	t.Run("invalid_provider_and_unknown_field_return_400", func(t *testing.T) {
		for _, body := range []string{`{"provider":"bogus"}`, `{"provider":"all","unknown":true}`, `[]`} {
			rec := doPost(body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("body=%s status = %d, want 400 (resp=%s)", body, rec.Code, rec.Body.String())
			}
		}
	})
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestHTTPExternal_WriteDeadlineExtensionAndZeroSecretEcho verifies Review Focus #4:
// (1) real loopback server with WriteTimeout=150ms completes 300ms upstream balance & check calls via SetWriteDeadline;
// (2) 502/503 responses preserve sanitized diagnostics while 500 masks internal error;
// (3) neither responses nor captured slog logs ever leak DataForSEOLogin, DataForSEOPassword, or OpenRouterAPIKey.
func TestHTTPExternal_WriteDeadlineExtensionAndZeroSecretEcho(t *testing.T) {
	t.Parallel()

	var mode atomic.Int32 // 0=slow200, 1=502auth, 2=503unavail
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			time.Sleep(300 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v3/appendix/user_data" {
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks":[{"id":"t1","status_code":20000,"status_message":"Ok.","cost":0,"result":[{"login":"` + extTestDFSLogin + `","timezone":"UTC","money":{"total":10,"balance":5}}]}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5.6-luna"}]}`))
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad creds ` + extTestDFSLogin + ` ` + extTestDFSPassword + ` ` + extTestORAPIKey + `"}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"down ` + extTestDFSLogin + ` ` + extTestDFSPassword + ` ` + extTestORAPIKey + `"}`))
		}
	}))
	defer slowUpstream.Close()

	var logBuf syncBuffer
	logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	bundle := openExternalTestSQLiteBundle(t)
	cfg := config.DefaultConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = 0
	cfg.External.DataForSEO.Login = extTestDFSLogin
	cfg.External.DataForSEO.Password = extTestDFSPassword
	cfg.External.DataForSEO.BaseURL = slowUpstream.URL
	cfg.External.OpenRouter.APIKey = extTestORAPIKey
	cfg.External.OpenRouter.BaseURL = slowUpstream.URL + "/v1"

	srv, _ := newExternalTestServer(t, cfg, bundle.SpendLedger, func(o *httpserver.Options) {
		o.WriteTimeout = 150 * time.Millisecond
		o.Logger = logger
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.Serve(srvCtx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		<-serveErrCh
	})

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}

	// Exchange bootstrap token for session cookie.
	exReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+srv.BootstrapToken()+`"}`))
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

	doLive := func(method, path, body string) (int, string) {
		req, err := http.NewRequest(method, baseURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(sessionCookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed (possible premature WriteTimeout): %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	// 1. Both slow (300ms > WriteTimeout 150ms) endpoints succeed with 200 OK.
	balStatus, balBody := doLive(http.MethodGet, "/api/v1/external/balance", "")
	if balStatus != http.StatusOK {
		t.Fatalf("slow balance status = %d, want 200 (body=%s)", balStatus, balBody)
	}
	chkStatus, chkBody := doLive(http.MethodPost, "/api/v1/external/check", `{"provider":"all"}`)
	if chkStatus != http.StatusOK {
		t.Fatalf("slow check status = %d, want 200 (body=%s)", chkStatus, chkBody)
	}

	// 2. 502 auth error and 503 unavailable error preserve sanitized diagnostics without secret echo.
	mode.Store(1)
	s502, b502 := doLive(http.MethodGet, "/api/v1/external/balance", "")
	if s502 != http.StatusBadGateway {
		t.Fatalf("auth failure status = %d, want 502 (body=%s)", s502, b502)
	}
	if strings.Contains(strings.ToLower(b502), "internal server error") {
		t.Fatalf("502 must preserve sanitized diagnostic text, got %s", b502)
	}

	mode.Store(2)
	s503, b503 := doLive(http.MethodGet, "/api/v1/external/balance", "")
	if s503 != http.StatusServiceUnavailable {
		t.Fatalf("unavailable status = %d, want 503 (body=%s)", s503, b503)
	}
	if strings.Contains(strings.ToLower(b503), "internal server error") {
		t.Fatalf("503 must preserve sanitized diagnostic text, got %s", b503)
	}

	// 3. Unexpected 500 from store MUST be masked as "internal server error".
	failSrv, _ := newExternalTestServer(t, cfg, failingLedgerStore{
		SpendLedgerStore: bundle.SpendLedger,
		err:              errors.New("db boom containing " + extTestDFSPassword),
	}, func(o *httpserver.Options) {
		o.Logger = logger
	})
	failCookie := exchangeSessionCookie(t, failSrv.Handler(), failSrv.BootstrapToken())
	req500 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/budget/summary", nil)
	req500.Host = "127.0.0.1:7810"
	req500.AddCookie(failCookie)
	rec500 := httptest.NewRecorder()
	failSrv.Handler().ServeHTTP(rec500, req500)
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected error status = %d, want 500 (body=%s)", rec500.Code, rec500.Body.String())
	}
	var env500 apiErrorEnvelope
	if err := json.Unmarshal(rec500.Body.Bytes(), &env500); err != nil || env500.Code != "INTERNAL_ERROR" || env500.Error != "internal server error" {
		t.Fatalf("unexpected 500 envelope = %+v, want masked internal server error", env500)
	}

	basicCred := base64.StdEncoding.EncodeToString([]byte(extTestDFSLogin + ":" + extTestDFSPassword))
	allSecrets := []string{extTestDFSLogin, extTestDFSPassword, basicCred, extTestORAPIKey}
	assertNoSecretLeak(t, "balance 200", balBody, allSecrets...)
	assertNoSecretLeak(t, "check 200", chkBody, allSecrets...)
	assertNoSecretLeak(t, "balance 502", b502, allSecrets...)
	assertNoSecretLeak(t, "balance 503", b503, allSecrets...)
	assertNoSecretLeak(t, "summary 500", rec500.Body.String(), allSecrets...)
	assertNoSecretLeak(t, "captured slog", logBuf.String(), allSecrets...)

	// 4. Regression: preserved 502 (DataForSEO HTTP 200 status_code 40100) and 503 (DataForSEO HTTP 200 status_code 50000)
	// diagnostics must scrub overlapping substring secrets, URL-encoded forms, and unpadded Base64.
	t.Run("502_and_503_diagnostics_scrub_overlapping_and_encoded_secrets", func(t *testing.T) {
		var diagLogBuf syncBuffer
		diagLogger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(&diagLogBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))

		const (
			overlapLogin = "ops@example.com"
			overlapTail  = "-secret+999/val"
			overlapPass  = overlapLogin + overlapTail
		)
		rawPair := []byte(overlapLogin + ":" + overlapPass)
		b64Std := base64.StdEncoding.EncodeToString(rawPair)
		b64Raw := base64.RawStdEncoding.EncodeToString(rawPair)
		loginQ := url.QueryEscape(overlapLogin)
		passP := url.PathEscape(overlapPass)

		var diagStatus atomic.Int32
		diagStatus.Store(401)
		dfsDiagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			code := diagStatus.Load()
			if code == 401 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"status_code":40100,"status_message":"auth rejected pass=` + overlapPass + ` qlogin=` + loginQ + ` ppass=` + passP + ` b64raw=` + b64Raw + ` b64std=` + b64Std + `"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status_code":50000,"status_message":"backend overload pass=` + overlapPass + ` qlogin=` + loginQ + ` ppass=` + passP + ` b64raw=` + b64Raw + ` b64std=` + b64Std + `"}`))
		}))
		defer dfsDiagSrv.Close()

		dfsDiagCfg := config.DefaultConfig()
		dfsDiagCfg.External.DataForSEO.Login = overlapLogin
		dfsDiagCfg.External.DataForSEO.Password = overlapPass
		dfsDiagCfg.External.DataForSEO.BaseURL = dfsDiagSrv.URL
		dfsDiagServer, _ := newExternalTestServer(t, dfsDiagCfg, bundle.SpendLedger, func(o *httpserver.Options) {
			o.Logger = diagLogger
		})
		dfsDiagCookie := exchangeSessionCookie(t, dfsDiagServer.Handler(), dfsDiagServer.BootstrapToken())

		// 4a. DataForSEO HTTP 401 -> 502 EXTERNAL_AUTH_FAILED
		req502 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/external/balance", nil)
		req502.Host = "127.0.0.1:7810"
		req502.AddCookie(dfsDiagCookie)
		rec502 := httptest.NewRecorder()
		dfsDiagServer.Handler().ServeHTTP(rec502, req502)
		if rec502.Code != http.StatusBadGateway {
			t.Fatalf("dfs 401 balance status = %d, want 502 (body=%s)", rec502.Code, rec502.Body.String())
		}
		var env502 apiErrorEnvelope
		if err := json.Unmarshal(rec502.Body.Bytes(), &env502); err != nil || env502.Code != "EXTERNAL_AUTH_FAILED" {
			t.Fatalf("dfs 401 envelope = %+v, want EXTERNAL_AUTH_FAILED", env502)
		}
		if !strings.Contains(env502.Error, "HTTP 401") {
			t.Fatalf("dfs 401 diagnostic lost actionable text: %q", env502.Error)
		}

		reqChk502 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/external/check", strings.NewReader(`{"provider":"dataforseo"}`))
		reqChk502.Host = "127.0.0.1:7810"
		reqChk502.Header.Set("Content-Type", "application/json")
		reqChk502.AddCookie(dfsDiagCookie)
		recChk502 := httptest.NewRecorder()
		dfsDiagServer.Handler().ServeHTTP(recChk502, reqChk502)
		if recChk502.Code != http.StatusOK {
			t.Fatalf("dfs 40100 check status = %d, want 200 (body=%s)", recChk502.Code, recChk502.Body.String())
		}

		// 4b. DataForSEO 50000 -> 503 UPSTREAM_UNAVAILABLE
		diagStatus.Store(50000)
		req503 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/external/balance", nil)
		req503.Host = "127.0.0.1:7810"
		req503.AddCookie(dfsDiagCookie)
		rec503 := httptest.NewRecorder()
		dfsDiagServer.Handler().ServeHTTP(rec503, req503)
		if rec503.Code != http.StatusServiceUnavailable {
			t.Fatalf("dfs 50000 balance status = %d, want 503 (body=%s)", rec503.Code, rec503.Body.String())
		}
		var env503 apiErrorEnvelope
		if err := json.Unmarshal(rec503.Body.Bytes(), &env503); err != nil || env503.Code != "UPSTREAM_UNAVAILABLE" {
			t.Fatalf("dfs 50000 envelope = %+v, want UPSTREAM_UNAVAILABLE", env503)
		}
		if !strings.Contains(env503.Error, "backend overload") {
			t.Fatalf("dfs 50000 diagnostic lost actionable text: %q", env503.Error)
		}

		dfsVariants := []string{
			overlapLogin,
			overlapPass,
			overlapTail,
			loginQ,
			url.PathEscape(overlapLogin),
			url.QueryEscape(overlapPass),
			passP,
			b64Std,
			b64Raw,
		}
		assertNoSecretLeak(t, "dfs 502 balance", rec502.Body.String(), dfsVariants...)
		assertNoSecretLeak(t, "dfs 502 check", recChk502.Body.String(), dfsVariants...)
		assertNoSecretLeak(t, "dfs 503 balance", rec503.Body.String(), dfsVariants...)
		assertNoSecretLeak(t, "dfs diag slog", diagLogBuf.String(), dfsVariants...)
	})
}
