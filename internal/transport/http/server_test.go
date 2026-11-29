package httpserver_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/audit"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func newTestServer(t *testing.T, opts httpserver.Options) *httpserver.Server {
	t.Helper()
	if opts.Version == "" {
		opts.Version = "0.1.0-test"
	}
	if opts.Registry == nil {
		reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
		if err != nil {
			t.Fatalf("NewRegistry error = %v", err)
		}
		opts.Registry = reg
	}
	srv, err := httpserver.New(opts)
	if err != nil {
		t.Fatalf("httpserver.New error = %v", err)
	}
	return srv
}

func TestHostOriginGuard_RejectsSpoofedHostAndCrossOrigin(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, httpserver.Options{})
	h := srv.Handler()

	rejectedHosts := []string{
		"evil.com:7810",
		"localhost.evil.com:7810",
		"[::1]:7810",
		"::1",
		"127.0.0.1.evil.com:7810",
		"127.0.0.1:notaport",
	}
	for _, host := range rejectedHosts {
		t.Run("reject_host_"+host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/health", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("Host=%q status = %d, want 403 (body=%q)", host, rec.Code, rec.Body.String())
			}
		})
	}

	allowedHosts := []string{
		"127.0.0.1:7810",
		"localhost:7810",
		"LOCALHOST:7810",
	}
	for _, host := range allowedHosts {
		t.Run("allow_host_"+host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/health", nil)
			req.Host = host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("Host=%q status = %d, want 200 (body=%q)", host, rec.Code, rec.Body.String())
			}
			var payload struct {
				Status  string            `json:"status"`
				Service string            `json:"service"`
				Version string            `json:"version"`
				DB      string            `json:"db"`
				Slots   map[string]string `json:"slots"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal health response: %v", err)
			}
			if payload.Status != "ok" || payload.Service != "quasarank" || payload.Version != "0.1.0-test" || payload.DB != "disabled" {
				t.Fatalf("unexpected health payload: %+v", payload)
			}
			if len(payload.Slots) != 6 {
				t.Fatalf("health slots len = %d, want 6 (%v)", len(payload.Slots), payload.Slots)
			}
		})
	}

	t.Run("reject_cross_origin_exchange", func(t *testing.T) {
		body := `{"token":"` + srv.BootstrapToken() + `"}`
		for _, origin := range []string{"http://evil.example", "https://127.0.0.1:7810", "null"} {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/auth/exchange", strings.NewReader(body))
			req.Host = "127.0.0.1:7810"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("Origin=%q status = %d, want 403", origin, rec.Code)
			}
		}
	})

	t.Run("allow_vite_proxy_same_host_origin", func(t *testing.T) {
		body := `{"token":"` + srv.BootstrapToken() + `"}`
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7811/api/v1/auth/exchange", strings.NewReader(body))
		req.Host = "127.0.0.1:7811"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:7811")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Vite proxy origin status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
	})
}

func TestBootstrapToken_QueryAndPostCookieExchangeAnd401(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, httpserver.Options{})
	h := srv.Handler()
	token := srv.BootstrapToken()

	if len(token) != 64 {
		t.Fatalf("auto-generated BootstrapToken length = %d, want 64 hex chars (256 bits)", len(token))
	}
	if _, err := hex.DecodeString(token); err != nil {
		t.Fatalf("BootstrapToken is not valid hex: %v", err)
	}

	// Unauthenticated /api/v1/session and /api/v1/events -> 401
	for _, ep := range []string{"/api/v1/session", "/api/v1/events"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810"+ep, nil)
		req.Host = "127.0.0.1:7810"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s without cookie = %d, want 401", ep, rec.Code)
		}
	}

	// Wrong query token -> 401 and no cookie
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/?token=wrong-token", nil)
	req.Host = "127.0.0.1:7810"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /?token=wrong status = %d, want 401", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatalf("GET /?token=wrong unexpectedly set cookies: %v", rec.Result().Cookies())
	}

	// Valid query token -> 302 Location: / + HttpOnly SameSite=Strict lab_session cookie
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/?token="+token, nil)
	req.Host = "127.0.0.1:7810"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /?token=valid status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("Location = %q, want %q", loc, "/")
	}
	setCookieHeader := rec.Header().Get("Set-Cookie")
	for _, want := range []string{"lab_session=", "HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(setCookieHeader, want) {
			t.Fatalf("Set-Cookie %q missing %q", setCookieHeader, want)
		}
	}
	queryCookie := findCookie(t, rec.Result().Cookies(), "lab_session")
	if queryCookie.Value == token {
		t.Fatal("lab_session cookie must not expose raw bootstrap token")
	}
	if !queryCookie.HttpOnly || queryCookie.SameSite != http.SameSiteStrictMode || queryCookie.Path != "/" {
		t.Fatalf("unexpected cookie attributes: %+v", queryCookie)
	}

	// Authenticated /api/v1/session with query-issued cookie -> 200
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/session", nil)
	req.Host = "127.0.0.1:7810"
	req.AddCookie(queryCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/session with cookie = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var sessResp struct {
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sessResp); err != nil || !sessResp.Authenticated {
		t.Fatalf("unexpected session response: err=%v body=%q", err, rec.Body.String())
	}

	// Forged raw-token cookie -> 401
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/session", nil)
	req.Host = "127.0.0.1:7810"
	req.AddCookie(&http.Cookie{Name: "lab_session", Value: token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/session with raw-token cookie = %d, want 401", rec.Code)
	}

	// POST /api/v1/auth/exchange with wrong token -> 401
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/auth/exchange", strings.NewReader(`{"token":"wrong"}`))
	req.Host = "127.0.0.1:7810"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/auth/exchange wrong token = %d, want 401", rec.Code)
	}

	// POST /api/v1/auth/exchange with valid token -> 200 + HttpOnly SameSite=Strict cookie
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/auth/exchange", strings.NewReader(`{"token":"`+token+`"}`))
	req.Host = "127.0.0.1:7810"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/exchange valid token = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	postCookie := findCookie(t, rec.Result().Cookies(), "lab_session")
	if !postCookie.HttpOnly || postCookie.SameSite != http.SameSiteStrictMode || postCookie.Path != "/" {
		t.Fatalf("unexpected POST cookie attributes: %+v", postCookie)
	}
	if postCookie.Value != queryCookie.Value {
		t.Fatal("POST and query exchanges should derive the same deterministic session cookie value")
	}
}

func TestSSE_ExemptsWriteTimeoutAndEmitsHeartbeats(t *testing.T) {
	t.Parallel()

	// Assert default HeartbeatInterval == 15 * time.Second
	defaultSrv := newTestServer(t, httpserver.Options{})
	if got := defaultSrv.HeartbeatInterval(); got != 15*time.Second {
		t.Fatalf("default HeartbeatInterval = %v, want 15s", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen error = %v", err)
	}

	srv := newTestServer(t, httpserver.Options{
		WriteTimeout:      120 * time.Millisecond,
		HeartbeatInterval: 40 * time.Millisecond,
	})

	srvCtx, cancelSrv := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(srvCtx, ln)
	}()
	defer func() {
		cancelSrv()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Serve returned error on shutdown: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("Serve did not exit within 2s on shutdown")
		}
	}()

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{}

	// Exchange bootstrap token for session cookie
	exchReq, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+srv.BootstrapToken()+`"}`))
	if err != nil {
		t.Fatalf("new exchange request: %v", err)
	}
	exchReq.Header.Set("Content-Type", "application/json")
	exchResp, err := client.Do(exchReq)
	if err != nil {
		t.Fatalf("exchange request failed: %v", err)
	}
	_ = exchResp.Body.Close()
	if exchResp.StatusCode != http.StatusOK {
		t.Fatalf("exchange status = %d, want 200", exchResp.StatusCode)
	}
	sessCookie := findCookie(t, exchResp.Cookies(), "lab_session")

	// Open SSE stream and read for > 320ms (> 2.5x WriteTimeout)
	streamCtx, cancelStream := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelStream()
	sseReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, baseURL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.AddCookie(sessCookie)

	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events failed: %v", err)
	}
	defer sseResp.Body.Close()

	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events status = %d, want 200", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(sseResp.Body)
	start := time.Now()
	pings := 0
	connected := false

	for time.Since(start) < 340*time.Millisecond || pings < 3 {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("unexpected SSE read error after %v (pings=%d): %v", time.Since(start), pings, readErr)
		}
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case ": connected":
			connected = true
		case ": ping":
			pings++
		}
		if time.Since(start) >= 340*time.Millisecond && pings >= 3 {
			break
		}
	}

	if !connected {
		t.Fatal("expected initial ': connected' SSE comment")
	}
	if pings < 3 {
		t.Fatalf("received %d ': ping' heartbeats, want >= 3", pings)
	}
	if elapsed := time.Since(start); elapsed < 320*time.Millisecond {
		t.Fatalf("SSE loop finished too early (%v), did not verify survival past WriteTimeout", elapsed)
	}
}

func TestGracefulShutdown_CancelsAndClosesCleanly(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = 0

	srv := newTestServer(t, httpserver.Options{
		Config: cfg,
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start(ctx)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start(ctx) returned error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start(ctx) did not shut down within 2 seconds")
	}
}

func TestStaticMounts_ReportWidgetsAndSPAFallback(t *testing.T) {
	t.Parallel()

	srv := newTestServer(t, httpserver.Options{})
	h := srv.Handler()

	// /report-widgets/v1.js
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/report-widgets/v1.js", nil)
	req.Host = "127.0.0.1:7810"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /report-widgets/v1.js status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "LabReportWidgets") {
		t.Fatalf("unexpected v1.js body: %q", rec.Body.String())
	}

	// SPA root /
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/", nil)
	req.Host = "127.0.0.1:7810"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `<div id="root">`) {
		t.Fatalf("unexpected SPA root body: %q", rec.Body.String())
	}

	// SPA client-side route fallback
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/projects/demo/audit", nil)
	req.Host = "127.0.0.1:7810"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /projects/demo/audit status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `<div id="root">`) {
		t.Fatalf("unexpected SPA fallback body: %q", rec.Body.String())
	}

	// Unknown /api/* returns 404 JSON, never SPA HTML
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/nonexistent", nil)
	req.Host = "127.0.0.1:7810"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/nonexistent status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("unknown /api route leaked SPA HTML: %q", rec.Body.String())
	}
}

func TestHealthDBPingAndLogRedaction(t *testing.T) {
	t.Parallel()

	t.Run("db_ping_ok", func(t *testing.T) {
		srv := newTestServer(t, httpserver.Options{
			DBPing: func(context.Context) error { return nil },
		})
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/health", nil)
		req.Host = "127.0.0.1:7810"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if payload["db"] != "ok" || payload["status"] != "ok" {
			t.Fatalf("unexpected health payload: %v", payload)
		}
	})

	t.Run("db_ping_error", func(t *testing.T) {
		srv := newTestServer(t, httpserver.Options{
			DBPing: func(context.Context) error { return errors.New("db unreachable") },
		})
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/health", nil)
		req.Host = "127.0.0.1:7810"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if payload["db"] != "error" || payload["status"] != "degraded" {
			t.Fatalf("unexpected degraded health payload: %v", payload)
		}
	})

	t.Run("never_logs_raw_token_or_cookie", func(t *testing.T) {
		var logBuf bytes.Buffer
		rawLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		srv := newTestServer(t, httpserver.Options{
			BootstrapToken: "super-secret-bootstrap-token-0123456789abcdef",
			Logger:         rawLogger,
		})
		h := srv.Handler()

		// Hit /?token=...
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/?token="+srv.BootstrapToken(), nil)
		req.Host = "127.0.0.1:7810"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		sessCookie := findCookie(t, rec.Result().Cookies(), "lab_session")

		// Hit /api/v1/session with cookie
		req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/session", nil)
		req2.Host = "127.0.0.1:7810"
		req2.AddCookie(sessCookie)
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec2.Code)
		}

		logged := logBuf.String()
		if logged == "" {
			t.Fatal("expected request logs to be written")
		}
		if strings.Contains(logged, srv.BootstrapToken()) {
			t.Fatalf("raw bootstrap token leaked into request logs: %s", logged)
		}
		if strings.Contains(logged, sessCookie.Value) {
			t.Fatalf("raw lab_session cookie leaked into request logs: %s", logged)
		}
	})
}

func findCookie(t *testing.T, cookies []*http.Cookie, name string) *http.Cookie {
	t.Helper()
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("cookie %q not found in %v", name, cookies)
	return nil
}

func TestMethodNotAllowed_RegisteredRoutesAndFallbackBoundaries(t *testing.T) {
	t.Parallel()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	jwk := fmt.Sprintf(
		`{"kty":"OKP","crv":"Ed25519","x":"%s","d":"%s"}`,
		base64.RawURLEncoding.EncodeToString(pub),
		base64.RawURLEncoding.EncodeToString(priv.Seed()),
	)
	botCfg := config.DefaultConfig()
	botCfg.Crawler.WebBotAuthJWK = jwk
	botCfg.Crawler.SignatureAgentOrigin = "https://bot.example.com"

	var logBuf bytes.Buffer
	rawLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	projSvc := projects.NewService(nil)
	srv := newTestServer(t, httpserver.Options{
		Logger:         rawLogger,
		Projects:       projSvc,
		ProjectContext: projctx.NewService(nil, projSvc),
		Scraper:        scrape.New(nil, nil),
		JobsRepo:       jobs.NewRepository(nil),
		JobsEngine:     jobs.NewEngine(nil, nil, jobs.EngineConfig{}),
		Audits:         audit.NewService(audit.ServiceOptions{}),
		WebBotAuth:     audit.NewWebBotAuthSigner(audit.WebBotAuthOptions{Config: botCfg}),
	})
	h := srv.Handler()
	sessCookie := exchangeSessionCookie(t, h, srv.BootstrapToken())

	assert405 := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		env := assertErrorEnvelope(t, rec, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
		if env.Error != "method not allowed" {
			t.Fatalf("error = %q, want %q", env.Error, "method not allowed")
		}
	}

	assert404 := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if strings.Contains(rec.Body.String(), "<html") {
			t.Fatalf("404 response leaked SPA HTML: %q", rec.Body.String())
		}
		env := assertErrorEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")
		if env.Error != "not found" {
			t.Fatalf("error = %q, want %q", env.Error, "not found")
		}
	}

	const sampleID = "00000000-0000-0000-0000-000000000001"

	t.Run("registered_routes_wrong_method_return_405", func(t *testing.T) {
		cases := []struct {
			name   string
			method string
			path   string
			cookie *http.Cookie
			body   string
		}{
			{name: "put_projects_authed", method: http.MethodPut, path: "/api/v1/projects", cookie: sessCookie, body: `{"name":"Probe"}`},
			{name: "put_projects_unauthed", method: http.MethodPut, path: "/api/v1/projects", body: `{"name":"Probe"}`},
			{name: "delete_projects_collection", method: http.MethodDelete, path: "/api/v1/projects", cookie: sessCookie},
			{name: "post_project_by_id", method: http.MethodPost, path: "/api/v1/projects/" + sampleID, cookie: sessCookie},
			{name: "put_project_by_id", method: http.MethodPut, path: "/api/v1/projects/" + sampleID, cookie: sessCookie},
			{name: "get_project_archive", method: http.MethodGet, path: "/api/v1/projects/" + sampleID + "/archive", cookie: sessCookie},
			{name: "delete_project_context", method: http.MethodDelete, path: "/api/v1/projects/" + sampleID + "/context", cookie: sessCookie},
			{name: "get_scrape_read_pages", method: http.MethodGet, path: "/api/v1/scrape/read-pages", cookie: sessCookie},
			{name: "put_jobs", method: http.MethodPut, path: "/api/v1/jobs", cookie: sessCookie},
			{name: "get_cron_tick", method: http.MethodGet, path: "/api/v1/cron/tick", cookie: sessCookie},
			{name: "put_project_audits", method: http.MethodPut, path: "/api/v1/projects/" + sampleID + "/audits", cookie: sessCookie},
			{name: "post_crawler_credentials", method: http.MethodPost, path: "/api/v1/projects/" + sampleID + "/crawler-credentials", cookie: sessCookie},
			{name: "post_session", method: http.MethodPost, path: "/api/v1/session", cookie: sessCookie},
			{name: "post_events", method: http.MethodPost, path: "/api/v1/events", cookie: sessCookie},
			{name: "post_health", method: http.MethodPost, path: "/api/v1/health"},
			{name: "delete_health", method: http.MethodDelete, path: "/api/v1/health"},
			{name: "get_auth_exchange", method: http.MethodGet, path: "/api/v1/auth/exchange"},
			{name: "delete_auth_exchange", method: http.MethodDelete, path: "/api/v1/auth/exchange"},
			{name: "post_signatures_directory", method: http.MethodPost, path: httpserver.SignaturesDirectoryPath},
			{name: "delete_signatures_directory", method: http.MethodDelete, path: httpserver.SignaturesDirectoryPath},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := doJSONRequest(t, h, tc.method, tc.path, tc.cookie, tc.body)
				assert405(t, rec)
			})
		}
	})

	t.Run("unmounted_and_unknown_api_paths_return_404_json", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/api"},
			{http.MethodPut, "/api"},
			{http.MethodGet, "/api/v1"},
			{http.MethodPost, "/api/v1"},
			{http.MethodGet, "/api/v1/nonexistent"},
			{http.MethodPost, "/api/v1/nonexistent"},
			{http.MethodPut, "/api/v1/nonexistent"},
			{http.MethodPatch, "/api/v1/settings"},
			{http.MethodGet, "/api/v1/projects/" + sampleID + "/nonexistent"},
			{http.MethodPut, "/api/v1/projects/" + sampleID + "/nonexistent"},
		} {
			assert404(t, doJSONRequest(t, h, tc.method, tc.path, sessCookie, ""))
		}

		// DB-less server leaves service routes unmounted (404), while mounted health still returns 405 on POST.
		dbLess := newTestServer(t, httpserver.Options{})
		dbLessH := dbLess.Handler()
		dbLessCookie := exchangeSessionCookie(t, dbLessH, dbLess.BootstrapToken())
		assert404(t, doJSONRequest(t, dbLessH, http.MethodGet, "/api/v1/projects", dbLessCookie, ""))
		assert404(t, doJSONRequest(t, dbLessH, http.MethodPut, "/api/v1/projects", dbLessCookie, `{"name":"x"}`))
		assert405(t, doJSONRequest(t, dbLessH, http.MethodPost, "/api/v1/health", nil, ""))
	})

	t.Run("spa_fallback_head_and_mutating_methods", func(t *testing.T) {
		for _, p := range []string{"/", "/projects/demo/audit"} {
			rec := doJSONRequest(t, h, http.MethodHead, p, nil, "")
			if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
				t.Fatalf("HEAD %s status=%d bodyLen=%d, want 200 and 0", p, rec.Code, rec.Body.Len())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Fatalf("HEAD %s Content-Type = %q, want text/html", p, ct)
			}
		}

		for _, tc := range []struct{ method, path string }{
			{http.MethodPost, "/"},
			{http.MethodPut, "/projects/demo/audit"},
			{http.MethodOptions, "/"},
			{http.MethodPost, "/?token=" + srv.BootstrapToken()},
		} {
			rec := doJSONRequest(t, h, tc.method, tc.path, nil, "")
			assert405(t, rec)
			if len(rec.Result().Cookies()) != 0 {
				t.Fatalf("%s %s unexpectedly issued cookies: %v", tc.method, tc.path, rec.Result().Cookies())
			}
		}
	})

	t.Run("host_origin_guard_and_logger_wrap_405", func(t *testing.T) {
		crossOrigin := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7810/api/v1/projects", strings.NewReader(`{}`))
		crossOrigin.Host = "127.0.0.1:7810"
		crossOrigin.Header.Set("Origin", "http://evil.example")
		crossRec := httptest.NewRecorder()
		h.ServeHTTP(crossRec, crossOrigin)
		env := assertErrorEnvelope(t, crossRec, http.StatusForbidden, "FORBIDDEN")
		if env.Error != "forbidden origin" {
			t.Fatalf("error = %q, want forbidden origin", env.Error)
		}

		spoofedAPI := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/api/v1/health", nil)
		spoofedAPI.Host = "evil.com:7810"
		spoofedAPIRec := httptest.NewRecorder()
		h.ServeHTTP(spoofedAPIRec, spoofedAPI)
		assertErrorEnvelope(t, spoofedAPIRec, http.StatusForbidden, "FORBIDDEN")

		// Configured WebBotAuth admits Host: bot.example.com on GET, but non-GET/HEAD must hit strict HostOriginGuard (403, not 405).
		dirGet := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810"+httpserver.SignaturesDirectoryPath, nil)
		dirGet.Host = "bot.example.com"
		dirGetRec := httptest.NewRecorder()
		h.ServeHTTP(dirGetRec, dirGet)
		if dirGetRec.Code != http.StatusOK {
			t.Fatalf("GET directory with configured agent origin = %d, want 200", dirGetRec.Code)
		}

		dirDel := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:7810"+httpserver.SignaturesDirectoryPath, nil)
		dirDel.Host = "bot.example.com"
		dirDelRec := httptest.NewRecorder()
		h.ServeHTTP(dirDelRec, dirDel)
		assertErrorEnvelope(t, dirDelRec, http.StatusForbidden, "FORBIDDEN")

		logged := logBuf.String()
		if !strings.Contains(logged, "status=405") {
			t.Fatalf("expected RequestLogger to record status=405, got logs: %s", logged)
		}
		if strings.Contains(logged, srv.BootstrapToken()) || strings.Contains(logged, sessCookie.Value) {
			t.Fatalf("RequestLogger leaked bootstrap token or session cookie")
		}
	})

	t.Run("valid_methods_preserve_401_and_unmounted_mcp_404", func(t *testing.T) {
		forged := &http.Cookie{Name: httpserver.SessionCookieName, Value: "forged-cookie-value"}
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/projects"},
			{http.MethodPost, "/api/v1/projects"},
			{http.MethodGet, "/api/v1/session"},
		} {
			assertErrorEnvelope(t, doJSONRequest(t, h, tc.method, tc.path, nil, ""), http.StatusUnauthorized, "UNAUTHORIZED")
			assertErrorEnvelope(t, doJSONRequest(t, h, tc.method, tc.path, forged, ""), http.StatusUnauthorized, "UNAUTHORIZED")
		}
		assert404(t, doJSONRequest(t, h, http.MethodPut, httpserver.MCPPath, sessCookie, ""))
	})
}
