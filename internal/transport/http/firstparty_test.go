package httpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const (
	fpClientID       = "fp-client-id"
	fpClientSecret   = "fp-oauth-client-secret-7781"
	fpAccount        = "fp-account-1"
	fpEmail          = "owner@example.com"
	fpSite           = "sc-domain:example.com"
	fpUnverifiedSite = "https://unverified.example.com/"
	fpAuthCode       = "fp-auth-code-5521"
	fpCallbackPath   = "/api/v1/oauth/google/callback"
)

var fpMasterKey = bytes.Repeat([]byte{0x24}, 32)

// fpGoogleFake is one loopback server standing in for the Google OAuth,
// Search Console and URL Inspection endpoints.
type fpGoogleFake struct {
	srv *httptest.Server

	mu        sync.Mutex
	analytics func(w http.ResponseWriter, r *http.Request)
	refresh   func(w http.ResponseWriter)
	redirects []string
}

func newFPGoogleFake(t *testing.T) *fpGoogleFake {
	t.Helper()
	f := &fpGoogleFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fpGoogleFake) setAnalytics(h func(w http.ResponseWriter, r *http.Request)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.analytics = h
}

func (f *fpGoogleFake) setRefresh(h func(w http.ResponseWriter)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refresh = h
}

func (f *fpGoogleFake) exchangedRedirectURIs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.redirects...)
}

func (f *fpGoogleFake) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/token":
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") == "refresh_token" {
			f.mu.Lock()
			refresh := f.refresh
			f.mu.Unlock()
			if refresh != nil {
				refresh(w)
				return
			}
		} else {
			f.mu.Lock()
			f.redirects = append(f.redirects, r.PostForm.Get("redirect_uri"))
			f.mu.Unlock()
		}
		_, _ = io.WriteString(w, `{"access_token":"fp-access-token","expires_in":3600,"refresh_token":"fp-refresh-token","token_type":"Bearer"}`)
	case r.URL.Path == "/v1/userinfo":
		_, _ = fmt.Fprintf(w, `{"sub":%q,"email":%q}`, fpAccount, fpEmail)
	case r.URL.Path == "/revoke":
		_, _ = io.WriteString(w, `{}`)
	case r.URL.Path == "/webmasters/v3/sites":
		_, _ = fmt.Fprintf(w, `{"siteEntry":[{"siteUrl":%q,"permissionLevel":"siteOwner"},{"siteUrl":%q,"permissionLevel":"siteUnverifiedUser"}]}`,
			fpSite, fpUnverifiedSite)
	case strings.HasSuffix(r.URL.Path, "/searchAnalytics/query"):
		f.mu.Lock()
		analytics := f.analytics
		f.mu.Unlock()
		if analytics != nil {
			analytics(w, r)
			return
		}
		fpAnalyticsRows(w, r)
	case r.URL.Path == "/v1/urlInspection/index:inspect":
		var body struct {
			InspectionURL string `json:"inspectionUrl"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(body.InspectionURL, "scope-denied") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"inspectionResult":{"inspectionResultLink":"https://search.example.com/inspect","indexStatusResult":{"verdict":"PASS","coverageState":"Submitted and indexed","googleCanonical":%q}}}`, body.InspectionURL)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found"}}`)
	}
}

// fpAnalyticsRows answers a Search Analytics query with three rows in the
// opportunity position band, keyed by the requested dimensions.
func fpAnalyticsRows(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dimensions []string `json:"dimensions"`
		StartDate  string   `json:"startDate"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	type row struct {
		Keys        []string `json:"keys"`
		Clicks      int64    `json:"clicks"`
		Impressions int64    `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    float64  `json:"position"`
	}
	positions := []float64{5.5, 9.2, 14.0}
	rows := make([]row, 0, len(positions))
	for i, pos := range positions {
		keys := make([]string, 0, len(body.Dimensions))
		for _, dim := range body.Dimensions {
			switch dim {
			case "date":
				keys = append(keys, body.StartDate)
			case "page":
				keys = append(keys, fmt.Sprintf("https://example.com/p%d", i))
			case "country":
				keys = append(keys, "usa")
			case "device":
				keys = append(keys, "MOBILE")
			default:
				keys = append(keys, fmt.Sprintf("example query %d", i))
			}
		}
		rows = append(rows, row{Keys: keys, Clicks: int64(10 - 3*i), Impressions: int64(1000 / (i + 1)), CTR: 0.01, Position: pos})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
}

// fpIndexNowFake serves key files (echoing the key in the path) and accepts
// every engine submission after an optional delay.
type fpIndexNowFake struct {
	srv *httptest.Server

	mu    sync.Mutex
	delay time.Duration
}

func newFPIndexNowFake(t *testing.T) *fpIndexNowFake {
	t.Helper()
	f := &fpIndexNowFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ".txt") {
			_, _ = io.WriteString(w, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".txt"))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		delay := f.delay
		f.mu.Unlock()
		time.Sleep(delay)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fpIndexNowFake) setDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = d
}

// fpScorerRegistry routes opportunity scoring to the local scorer unless an
// error is injected, standing in for a fail_closed remote slot.
type fpScorerRegistry struct {
	mu  sync.Mutex
	err error
}

func (r *fpScorerRegistry) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *fpScorerRegistry) OpportunityScorer() domain.OpportunityScorer { return fpScorer{reg: r} }

func (r *fpScorerRegistry) StatusSnapshot() map[string]string {
	return map[string]string{domain.CapSearchOpportunityScorer: config.ModeRemoteAPI}
}

type fpScorer struct{ reg *fpScorerRegistry }

func (s fpScorer) Score(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	s.reg.mu.Lock()
	err := s.reg.err
	s.reg.mu.Unlock()
	if err != nil {
		return domain.OpportunityScoreResponse{}, err
	}
	return opportunities.NewLocalScorer().Score(ctx, req)
}

type fpEnvOptions struct {
	clientID     string
	clientSecret string
	listenAddr   string
	gscTimeout   time.Duration
	writeTimeout time.Duration
	// ga4Timeout is the GA4 upstream budget; zero means 5s.
	ga4Timeout time.Duration
	// registry, when set, replaces the injectable fake scorer registry.
	registry opportunities.ScorerRegistry
}

type fpEnv struct {
	ctx       context.Context
	clk       *fakeclock.Clock
	bundle    *db.Bundle
	projects  *projects.Service
	googleSvc *google.Service
	server    *httpserver.Server
	handler   http.Handler
	cookie    *http.Cookie
	logs      *g6LogBuffer
	google    *fpGoogleFake
	indexNow  *fpIndexNowFake
	// ga4 is the loopback GA4 Admin and Data API. With no GA4 row the
	// opportunity service runs Mode B without calling it.
	ga4       *dummyvendor.Server
	scorers   *fpScorerRegistry
	projectID uuid.UUID
}

func newFPEnv(t *testing.T, o fpEnvOptions) *fpEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	bundle := openIter2TestBundle(t, config.DBProviderSQLite)
	clk := fakeclock.New(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC))
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	logs := &g6LogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	googleFake := newFPGoogleFake(t)
	indexFake := newFPIndexNowFake(t)
	scorers := &fpScorerRegistry{}

	gscTimeout := o.gscTimeout
	if gscTimeout <= 0 {
		gscTimeout = 5 * time.Second
	}
	oauth := config.GoogleOAuthConfig{ClientID: o.clientID, ClientSecret: o.clientSecret}
	projectsSvc := projects.NewService(bundle.Projects)
	googleSvc := google.NewService(google.ServiceOptions{
		OAuth:     oauth,
		MasterKey: fpMasterKey,
		Store:     bundle.GoogleConnections,
		Projects:  projectsSvc,
		Cache:     cache,
		HTTP:      netguard.NewTestClientAllowLoopback(),
		Endpoints: google.ClientOptions{
			AuthURL:     "https://accounts.example.com/o/oauth2/v2/auth",
			TokenURL:    googleFake.srv.URL + "/token",
			RevokeURL:   googleFake.srv.URL + "/revoke",
			UserinfoURL: googleFake.srv.URL + "/v1/userinfo",
			Timeout:     5 * time.Second,
		},
		Now:    clk.Now,
		Logger: logger,
	})
	gscSvc := gsc.NewService(gsc.ServiceOptions{
		Google: googleSvc,
		Cache:  cache,
		HTTP:   netguard.NewTestClientAllowLoopback(),
		Endpoints: gsc.Endpoints{
			WebmastersBaseURL: googleFake.srv.URL + "/webmasters/v3",
			InspectionBaseURL: googleFake.srv.URL + "/v1",
			Timeout:           gscTimeout,
		},
		Now:    clk.Now,
		Logger: logger,
	})
	ga4Timeout := o.ga4Timeout
	if ga4Timeout <= 0 {
		ga4Timeout = 5 * time.Second
	}
	ga4Fake := dummyvendor.New(t)
	ga4Svc := ga4.NewService(ga4.ServiceOptions{
		Repo:     bundle.GA4Connections,
		Google:   googleSvc,
		Projects: projectsSvc,
		HTTP:     netguard.NewTestClientAllowLoopback(),
		Cache:    cache,
		Endpoints: ga4.Endpoints{
			AdminV1Beta:  ga4Fake.URL() + "/v1beta",
			AdminV1Alpha: ga4Fake.URL() + "/v1alpha",
			Data:         ga4Fake.URL() + "/v1beta",
		},
		Now:             clk.Now,
		UpstreamTimeout: ga4Timeout,
		Logger:          logger,
	})
	var registry opportunities.ScorerRegistry = scorers
	if o.registry != nil {
		registry = o.registry
	}
	oppSvc, err := opportunities.NewService(gscSvc, ga4Svc, registry, cache, opportunities.WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opportunities.NewService: %v", err)
	}
	indexSvc := indexnow.NewService(indexnow.ServiceOptions{
		Keys:          bundle.IndexNowKeys,
		HTTP:          netguard.NewTestClientAllowLoopback(),
		Engines:       []indexnow.Engine{{Name: "bing", Endpoint: indexFake.srv.URL + "/indexnow"}},
		KeyFileOrigin: func(string) string { return indexFake.srv.URL },
		Now:           clk.Now,
		Logger:        logger,
		VerifyTimeout: 5 * time.Second,
		EngineTimeout: 5 * time.Second,
	})

	cfg := config.DefaultConfig()
	cfg.External.GoogleOAuth = oauth
	cfg.Server.OAuthCallbackPort = 0
	srv, err := httpserver.New(httpserver.Options{
		Config:        cfg,
		Version:       "0.3.0-test",
		WriteTimeout:  o.writeTimeout,
		Logger:        logger,
		Projects:      projectsSvc,
		Google:        googleSvc,
		GSC:           gscSvc,
		GA4:           ga4Svc,
		Opportunities: oppSvc,
		IndexNow:      indexSvc,
		ListenAddr:    o.listenAddr,
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}
	domainName := "example.com"
	p, err := projectsSvc.Create(ctx, projects.CreateProjectInput{Name: "First party " + uuid.NewString()[:8], Domain: &domainName})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return &fpEnv{
		ctx: ctx, clk: clk, bundle: bundle, projects: projectsSvc, googleSvc: googleSvc,
		server: srv, handler: srv.Handler(), cookie: exchangeSessionCookie(t, srv.Handler(), srv.BootstrapToken()),
		logs: logs, google: googleFake, indexNow: indexFake, ga4: ga4Fake, scorers: scorers, projectID: p.ID,
	}
}

func (e *fpEnv) path(suffix string) string {
	return "/api/v1/projects/" + e.projectID.String() + suffix
}

// do sends a request with an explicit Host; a nil cookie sends none.
func (e *fpEnv) do(t *testing.T, method, host, target string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:7810"+target, rdr)
	req.Host = host
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *fpEnv) api(t *testing.T, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, e.handler, method, target, e.cookie, body)
}

// connectGSC seeds a gsc connection for projectID; bound binds fpSite and
// expired makes the access token stale so the next call refreshes it.
func (e *fpEnv) connectGSC(t *testing.T, projectID uuid.UUID, bound, expired bool) {
	t.Helper()
	e.seedConnection(t, projectID, google.ProviderGSC, google.ScopeWebmastersReadonly, expired)
	if bound {
		if _, err := e.bundle.GoogleConnections.BindGSCSite(e.ctx, projectID, fpSite, "siteOwner", e.clk.Now()); err != nil {
			t.Fatalf("bind site: %v", err)
		}
	}
}

// seedConnection upserts a provider connection for projectID with sealed
// tokens; expired makes the access token stale so the next call refreshes it.
func (e *fpEnv) seedConnection(t *testing.T, projectID uuid.UUID, provider, scope string, expired bool) {
	t.Helper()
	access, err := config.EncryptSecretWithAAD(fpMasterKey, "fp-seeded-access", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal access: %v", err)
	}
	refresh, err := config.EncryptSecretWithAAD(fpMasterKey, "fp-seeded-refresh", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal refresh: %v", err)
	}
	expiresAt := e.clk.Now().Add(24 * time.Hour)
	if expired {
		expiresAt = e.clk.Now().Add(-time.Hour)
	}
	email := fpEmail
	if _, err := e.bundle.GoogleConnections.UpsertConnection(e.ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: projectID, Provider: provider, GoogleAccountID: fpAccount,
		AccountEmail: &email, AccessTokenEnc: access, RefreshTokenEnc: refresh,
		TokenExpiresAt: expiresAt, GrantedScopes: scope, Now: e.clk.Now(),
	}); err != nil {
		t.Fatalf("seed %s connection: %v", provider, err)
	}
}

type fpStartResponse struct {
	AuthorizationURL string    `json:"authorization_url"`
	RedirectURI      string    `json:"redirect_uri"`
	StateExpiresAt   time.Time `json:"state_expires_at"`
}

func (e *fpEnv) startAuth(t *testing.T, host, body string) (fpStartResponse, string) {
	t.Helper()
	rec := e.do(t, http.MethodPost, host, e.path("/google/oauth/start"), e.cookie, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("oauth/start status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("oauth/start Cache-Control = %q, want no-store", cc)
	}
	var out fpStartResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode oauth/start: %v (body=%q)", err, rec.Body.String())
	}
	authURL, err := url.Parse(out.AuthorizationURL)
	if err != nil {
		t.Fatalf("parse authorization_url: %v", err)
	}
	if got := authURL.Query().Get("redirect_uri"); got != out.RedirectURI {
		t.Fatalf("authorization_url redirect_uri = %q, want %q", got, out.RedirectURI)
	}
	state := authURL.Query().Get("state")
	if state == "" {
		t.Fatalf("authorization_url has no state: %q", out.AuthorizationURL)
	}
	return out, state
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode body: %v (body=%q)", err, rec.Body.String())
	}
}

// fpEnvelope is the flat first-party error envelope.
type fpEnvelope struct {
	Error             string `json:"error"`
	Code              string `json:"code"`
	Retryable         *bool  `json:"retryable"`
	RetryAfterSeconds *int   `json:"retry_after_seconds"`
}

func assertFPEnvelope(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) fpEnvelope {
	t.Helper()
	assertErrorEnvelope(t, rec, wantStatus, wantCode)
	var env fpEnvelope
	decodeBody(t, rec, &env)
	if strings.TrimSpace(env.Error) == "" {
		t.Fatalf("%s envelope has an empty error message (body=%q)", wantCode, rec.Body.String())
	}
	return env
}

func TestGoogleHTTP_CallbackSessionExemptAndGSCRequiresSession(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	returnPath := "/projects/" + env.projectID.String() + "/integrations"
	_, state := env.startAuth(t, "127.0.0.1:7810", `{"provider":"gsc","return_path":"`+returnPath+`"}`)

	// A valid callback carries no lab_session cookie (SameSite=Strict) and still connects.
	callback := fpCallbackPath + "?state=" + url.QueryEscape(state) + "&code=" + fpAuthCode
	rec := env.do(t, http.MethodGet, "127.0.0.1:7810", callback, nil, "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("callback status = %d, want 303 (body=%q)", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Location"), returnPath+"?google_link=gsc&status=connected"; got != want {
		t.Fatalf("callback Location = %q, want %q", got, want)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("callback Cache-Control = %q, want no-store", cc)
	}
	conn, err := env.bundle.GoogleConnections.GetConnection(env.ctx, google.ProviderGSC, env.projectID)
	if err != nil || conn.GoogleAccountID != fpAccount {
		t.Fatalf("connection after callback = %+v, %v", conn, err)
	}

	// Replaying the burned state and presenting an unknown state both redirect to state_mismatch.
	for _, target := range []string{callback, fpCallbackPath + "?state=unknown-state&code=x"} {
		rec = env.do(t, http.MethodGet, "127.0.0.1:7810", target, nil, "")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("callback %q status = %d, want 303", target, rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "/?google_link_error=google&error=state_mismatch" {
			t.Fatalf("callback %q Location = %q", target, got)
		}
	}

	// The status probe reflects the new connection.
	rec = env.api(t, http.MethodGet, env.path("/google/status"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	var status google.Status
	decodeBody(t, rec, &status)
	if !status.OAuthConfigured || !status.GSC.Connected || status.GSC.AuthStatus == nil || *status.GSC.AuthStatus != google.AuthStatusActive || status.GA4.Connected {
		t.Fatalf("status = %+v", status)
	}

	// Every project route still needs the session cookie.
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, env.path("/gsc/sites")},
		{http.MethodGet, env.path("/google/status")},
		{http.MethodPost, env.path("/google/oauth/start")},
		{http.MethodGet, env.path("/search-opportunities")},
		{http.MethodPost, env.path("/indexnow/submit")},
	} {
		rec = env.do(t, tc.method, "127.0.0.1:7810", tc.target, nil, "")
		assertErrorEnvelope(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
	}

	// A foreign Host is rejected on the session-exempt callback and on session routes.
	rec = env.do(t, http.MethodGet, "evil.example", fpCallbackPath+"?state=x&code=y", nil, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil host callback status = %d, want 403", rec.Code)
	}
	rec = env.do(t, http.MethodGet, "evil.example", env.path("/gsc/sites"), env.cookie, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil host gsc/sites status = %d, want 403", rec.Code)
	}

	// Neither the state nor the authorization code reaches the log.
	logs := env.logs.String()
	for _, secret := range []string{state, fpAuthCode, "fp-access-token", "fp-refresh-token"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log leaked %q:\n%s", secret, logs)
		}
	}
}

func TestGoogleHTTP_StatusAlways200AndStartAuthConfigMissing(t *testing.T) {
	t.Setenv("QUASARANK_GOOGLE_OAUTH_CLIENT_ID", "")
	t.Setenv("QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET", "")
	env := newFPEnv(t, fpEnvOptions{})

	rec := env.api(t, http.MethodGet, env.path("/google/status"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	decodeBody(t, rec, &raw)
	if raw["oauth_configured"] != false {
		t.Fatalf("oauth_configured = %v, want false (body=%s)", raw["oauth_configured"], rec.Body.String())
	}
	gscStatus, _ := raw["gsc"].(map[string]any)
	ga4Status, _ := raw["ga4"].(map[string]any)
	if gscStatus["connected"] != false || ga4Status["connected"] != false {
		t.Fatalf("unconnected status = %s", rec.Body.String())
	}
	if v, ok := gscStatus["auth_status"]; !ok || v != nil {
		t.Fatalf("gsc.auth_status = %v (present=%v), want null", v, ok)
	}

	// An unknown project is a 404, never a 5xx; a malformed id is a 400.
	rec = env.api(t, http.MethodGet, "/api/v1/projects/"+uuid.NewString()+"/google/status", "")
	assertFPEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")
	rec = env.api(t, http.MethodGet, "/api/v1/projects/not-a-uuid/google/status", "")
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.api(t, http.MethodPost, env.path("/google/oauth/start"), `{"provider":"gsc"}`)
	envl := assertFPEnvelope(t, rec, http.StatusServiceUnavailable, "AUTH_CONFIG_MISSING")
	if envl.Error == "internal server error" || !strings.Contains(envl.Error, "QUASARANK_GOOGLE_OAUTH_CLIENT_ID") {
		t.Fatalf("AUTH_CONFIG_MISSING message = %q, want actionable guidance", envl.Error)
	}
	if envl.Retryable != nil || envl.RetryAfterSeconds != nil {
		t.Fatalf("AUTH_CONFIG_MISSING carries retry metadata: %s", rec.Body.String())
	}

	for _, body := range []string{`{"provider":"webmasters"}`, `{}`, `{"provider":"gsc","unknown":true}`, `[]`} {
		rec = env.api(t, http.MethodPost, env.path("/google/oauth/start"), body)
		assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	}

	for _, provider := range []string{"webmasters", "both"} {
		rec = env.api(t, http.MethodDelete, env.path("/google/"+provider), "")
		assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	}
	rec = env.api(t, http.MethodDelete, env.path("/google/gsc"), "")
	assertFPEnvelope(t, rec, http.StatusNotFound, "NOT_CONNECTED")

	// Disconnect of a real connection reports the revocation of the last grant.
	env.connectGSC(t, env.projectID, true, false)
	rec = env.api(t, http.MethodDelete, env.path("/google/gsc"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("disconnect status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	var disc google.DisconnectResult
	decodeBody(t, rec, &disc)
	if !disc.Disconnected || !disc.TokenRevoked {
		t.Fatalf("disconnect = %+v, want disconnected and revoked", disc)
	}
}

func TestGoogleHTTP_StartRedirectURIFromHostAndReturnQueryMerge(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID, listenAddr: "127.0.0.1:41234"})
	returnPath := "/projects/" + env.projectID.String() + "/search-performance?tab=gsc"

	// Behind Vite the proxy keeps Host: 127.0.0.1:7811.
	start, state := env.startAuth(t, "127.0.0.1:7811", `{"provider":"gsc","return_path":"`+returnPath+`"}`)
	if want := "http://127.0.0.1:7811" + fpCallbackPath; start.RedirectURI != want {
		t.Fatalf("redirect_uri = %q, want %q", start.RedirectURI, want)
	}
	if want := env.clk.Now().Add(google.StateTTL); !start.StateExpiresAt.Equal(want) {
		t.Fatalf("state_expires_at = %s, want %s", start.StateExpiresAt, want)
	}

	// A portless Host falls back to the bound listen address, never to Server.Port 0.
	fallback, _ := env.startAuth(t, "127.0.0.1", `{"provider":"gsc"}`)
	if want := "http://127.0.0.1:41234" + fpCallbackPath; fallback.RedirectURI != want {
		t.Fatalf("portless redirect_uri = %q, want %q", fallback.RedirectURI, want)
	}
	localhost, _ := env.startAuth(t, "localhost:7811", `{"provider":"ga4"}`)
	if want := "http://localhost:7811" + fpCallbackPath; localhost.RedirectURI != want {
		t.Fatalf("localhost redirect_uri = %q, want %q", localhost.RedirectURI, want)
	}

	// D5: a non-loopback Host never produces a non-loopback redirect_uri. The guard
	// rejects it first, and the derivation itself pins loopback behind the guard.
	rec := env.do(t, http.MethodPost, "evil.example:7811", env.path("/google/oauth/start"), env.cookie, `{"provider":"gsc"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil host oauth/start status = %d, want 403", rec.Code)
	}
	for _, host := range []string{"evil.example:7811", "evil.example", "10.0.0.8:7810", ""} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7810/", nil)
		req.Host = host
		got := env.server.GoogleCallbackRedirectURIForTest(req)
		if want := "http://127.0.0.1:41234" + fpCallbackPath; got != want {
			t.Fatalf("Host %q derived redirect_uri %q, want %q", host, got, want)
		}
	}

	// The callback keeps the return path's own query first.
	rec = env.do(t, http.MethodGet, "127.0.0.1:7811", fpCallbackPath+"?state="+url.QueryEscape(state)+"&code="+fpAuthCode, nil, "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("callback status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Location"), returnPath+"&google_link=gsc&status=connected"; got != want {
		t.Fatalf("callback Location = %q, want %q", got, want)
	}
	if got := env.google.exchangedRedirectURIs(); len(got) != 1 || got[0] != start.RedirectURI {
		t.Fatalf("code exchange redirect_uri = %v, want [%q]", got, start.RedirectURI)
	}

	// use_dedicated_callback binds the loopback callback listener instead.
	dedicated, dstate := env.startAuth(t, "127.0.0.1:7811", `{"provider":"gsc","use_dedicated_callback":true}`)
	m := regexp.MustCompile(`^http://127\.0\.0\.1:(\d+)/oauth/google/callback$`).FindStringSubmatch(dedicated.RedirectURI)
	if m == nil || m[1] == "0" {
		t.Fatalf("dedicated redirect_uri = %q", dedicated.RedirectURI)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(dedicated.RedirectURI + "?state=" + url.QueryEscape(dstate) + "&code=" + fpAuthCode)
	if err != nil {
		t.Fatalf("dedicated callback: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dedicated callback status = %d, want 200", resp.StatusCode)
	}
	waitPortClosed(t, strings.TrimSuffix(strings.TrimPrefix(dedicated.RedirectURI, "http://"), "/oauth/google/callback"))
}

func TestFirstPartyHTTP_ErrorEnvelopeMapping(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID, clientSecret: fpClientSecret, gscTimeout: 200 * time.Millisecond})
	env.connectGSC(t, env.projectID, true, false)
	perf := env.path("/gsc/performance")
	query := `{"dimensions":["query"],"refresh":true}`

	type analyticsCase struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request)
		status    int
		code      string
		retryable bool
		retryIn   int
		contains  string
	}
	cases := []analyticsCase{
		{
			name: "quota",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)
			},
			status: http.StatusTooManyRequests, code: "QUOTA_EXHAUSTED", retryable: true, retryIn: 120,
		},
		{
			name: "timeout",
			handler: func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(600 * time.Millisecond):
				}
				fpAnalyticsRows(w, r)
			},
			status: http.StatusGatewayTimeout, code: "TRANSIENT_ERROR", retryable: true,
		},
		{
			name: "server error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"code":500,"message":"backend error"}}`)
			},
			status: http.StatusBadGateway, code: "TRANSIENT_ERROR", retryable: true,
		},
		{
			name: "api disabled",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":403,"message":"Search Console API has not been used in project 123","status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`)
			},
			status: http.StatusServiceUnavailable, code: "API_DISABLED", contains: "Search Console API",
		},
		{
			name: "malformed",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"rows":"nope"}`)
			},
			status: http.StatusBadGateway, code: "MALFORMED_RESPONSE",
		},
		{
			name: "reconnect",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`)
			},
			status: http.StatusFailedDependency, code: "REQUIRES_RECONNECT",
		},
	}
	for _, tc := range cases {
		env.google.setAnalytics(tc.handler)
		rec := env.api(t, http.MethodPost, perf, query)
		got := assertFPEnvelope(t, rec, tc.status, tc.code)
		if tc.retryable {
			if got.Retryable == nil || !*got.Retryable {
				t.Fatalf("%s: retryable = %v, want true (body=%s)", tc.name, got.Retryable, rec.Body.String())
			}
		} else if got.Retryable != nil {
			t.Fatalf("%s: unexpected retryable (body=%s)", tc.name, rec.Body.String())
		}
		if tc.retryIn != 0 {
			if got.RetryAfterSeconds == nil || *got.RetryAfterSeconds != tc.retryIn {
				t.Fatalf("%s: retry_after_seconds = %v, want %d", tc.name, got.RetryAfterSeconds, tc.retryIn)
			}
		} else if got.RetryAfterSeconds != nil {
			t.Fatalf("%s: unexpected retry_after_seconds (body=%s)", tc.name, rec.Body.String())
		}
		if tc.contains != "" && !strings.Contains(got.Error, tc.contains) {
			t.Fatalf("%s: message %q does not name %q", tc.name, got.Error, tc.contains)
		}
	}

	// The grant is now marked requires_reconnect: the status probe stays 200, and the
	// next call short-circuits with 424, never the 401 reserved for lab_session.
	rec := env.api(t, http.MethodGet, env.path("/google/status"), "")
	var status google.Status
	decodeBody(t, rec, &status)
	if rec.Code != http.StatusOK || status.GSC.AuthStatus == nil || *status.GSC.AuthStatus != google.AuthStatusRequiresReconnect {
		t.Fatalf("status after 401 = %d %s", rec.Code, rec.Body.String())
	}
	env.google.setAnalytics(nil)
	rec = env.api(t, http.MethodPost, perf, query)
	assertFPEnvelope(t, rec, http.StatusFailedDependency, "REQUIRES_RECONNECT")

	// D24: remote scorer failures under fail_closed map to SCORER_* codes.
	env.connectGSC(t, env.projectID, true, false)
	opp := env.path("/search-opportunities?refresh=true")
	rec = env.api(t, http.MethodGet, opp, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search-opportunities status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: capability returned HTTP 401", domain.ErrRemoteAuth), http.StatusBadGateway, "SCORER_UPSTREAM_ERROR"},
		{fmt.Errorf("%w: capability returned HTTP 429", domain.ErrRemoteQuota), http.StatusBadGateway, "SCORER_UPSTREAM_ERROR"},
		{fmt.Errorf("%w: malformed JSON", domain.ErrInvalidResponse), http.StatusBadGateway, "SCORER_UPSTREAM_ERROR"},
		{fmt.Errorf("%w: capability returned HTTP 503", domain.ErrRemoteUnavailable), http.StatusServiceUnavailable, "SCORER_UNAVAILABLE"},
		{fmt.Errorf("%w: no local implementation", domain.ErrLocalFallbackUnavailable), http.StatusServiceUnavailable, "SCORER_UNAVAILABLE"},
		{domain.ErrNotConfigured, http.StatusServiceUnavailable, "SCORER_UNAVAILABLE"},
		{fmt.Errorf("%w: capability: %w", domain.ErrRemoteUnavailable, context.DeadlineExceeded), http.StatusGatewayTimeout, "SCORER_TIMEOUT"},
	} {
		env.scorers.setErr(tc.err)
		rec = env.api(t, http.MethodGet, opp, "")
		got := assertFPEnvelope(t, rec, tc.status, tc.code)
		if strings.Contains(got.Error, "capability") || strings.Contains(got.Error, "domain:") {
			t.Fatalf("%s message leaks internals: %q", tc.code, got.Error)
		}
	}
	env.scorers.setErr(nil)

	// A token-endpoint error echoing the client secret reaches neither body nor log.
	other, err := env.projects.Create(env.ctx, projects.CreateProjectInput{Name: "Secret echo"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	env.connectGSC(t, other.ID, true, true)
	env.google.setRefresh(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"client %s is not allowed"}`, fpClientSecret)
	})
	rec = env.api(t, http.MethodPost, "/api/v1/projects/"+other.ID.String()+"/gsc/performance", query)
	assertFPEnvelope(t, rec, http.StatusFailedDependency, "REQUIRES_RECONNECT")
	if strings.Contains(rec.Body.String(), fpClientSecret) {
		t.Fatalf("body leaked the client secret: %s", rec.Body.String())
	}
	if strings.Contains(env.logs.String(), fpClientSecret) {
		t.Fatalf("log leaked the client secret:\n%s", env.logs.String())
	}

	// Errors handed straight to writeFirstPartyError.
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
		msg    string
	}{
		{"timeout flag", &google.APIError{Sentinel: domain.ErrTransientUpstream, Timeout: true, Message: "Google request timed out"}, http.StatusGatewayTimeout, "TRANSIENT_ERROR", ""},
		{"secret in message", &google.APIError{Sentinel: domain.ErrRequiresReconnect, Message: "echo " + fpClientSecret}, http.StatusFailedDependency, "REQUIRES_RECONNECT", ""},
		{"unexpected", fmt.Errorf("db exploded with %s", fpClientSecret), http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error"},
		{"malformed", &google.APIError{Sentinel: domain.ErrMalformedResponse, Message: "rows is not an array"}, http.StatusBadGateway, "MALFORMED_RESPONSE", ""},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/x", nil)
		env.server.WriteFirstPartyErrorForTest(rec, req, tc.err)
		got := assertFPEnvelope(t, rec, tc.status, tc.code)
		if tc.msg != "" && got.Error != tc.msg {
			t.Fatalf("%s: message = %q, want %q", tc.name, got.Error, tc.msg)
		}
		if strings.Contains(rec.Body.String(), fpClientSecret) {
			t.Fatalf("%s: body leaked the client secret: %s", tc.name, rec.Body.String())
		}
	}
	if strings.Contains(env.logs.String(), fpClientSecret) {
		t.Fatalf("log leaked the client secret:\n%s", env.logs.String())
	}
}

func TestWriteFirstPartyError_APIDisabledNamesAPI(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	body := []byte(`{"error":{"code":403,"message":"Google Analytics Data API has not been used","status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`)
	for _, tc := range []struct {
		res     google.Resource
		want    string
		notWant string
	}{
		{google.ResourceGA4Data, "Google Analytics Data API", "Search Console API"},
		{google.ResourceGA4Property, "Google Analytics Admin API", "Search Console API"},
		{google.ResourceGSCSite, "Search Console API", "Google Analytics"},
	} {
		err := google.ClassifyAPIResponse(http.StatusForbidden, http.Header{}, body, tc.res, env.clk.Now())
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7810/api/v1/x", nil)
		env.server.WriteFirstPartyErrorForTest(rec, req, err)
		got := assertFPEnvelope(t, rec, http.StatusServiceUnavailable, "API_DISABLED")
		if !strings.Contains(got.Error, tc.want) || strings.Contains(got.Error, tc.notWant) {
			t.Fatalf("resource %v: API_DISABLED message = %q, want %q and not %q", tc.res, got.Error, tc.want, tc.notWant)
		}
	}
}

func TestGSCHTTP_BindSiteAndPerformanceValidation(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})

	// Unconnected dashboard reads are 200 connected:false shapes; sites is NOT_CONNECTED.
	for _, p := range []string{"/gsc/overview", "/gsc/table", "/gsc/changes", "/gsc/detail?key=x"} {
		rec := env.api(t, http.MethodGet, env.path(p), "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"connected":false`) {
			t.Fatalf("GET %s unconnected = %d %s", p, rec.Code, rec.Body.String())
		}
	}
	rec := env.api(t, http.MethodGet, env.path("/gsc/sites"), "")
	assertFPEnvelope(t, rec, http.StatusNotFound, "NOT_CONNECTED")

	env.connectGSC(t, env.projectID, false, false)
	rec = env.api(t, http.MethodPost, env.path("/gsc/performance"), `{}`)
	assertFPEnvelope(t, rec, http.StatusConflict, "PROPERTY_NOT_SELECTED")

	rec = env.api(t, http.MethodGet, env.path("/gsc/sites?refresh=true"), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("gsc/sites = %d %s", rec.Code, rec.Body.String())
	}
	var sites gsc.SitesResult
	decodeBody(t, rec, &sites)
	if len(sites.Sites) != 2 || sites.SelectedSiteURL != nil || sites.Cached {
		t.Fatalf("sites = %+v", sites)
	}
	rec = env.api(t, http.MethodGet, env.path("/gsc/sites?refresh=maybe"), "")
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.api(t, http.MethodPut, env.path("/gsc/site"), `{"site_url":"https://missing.example.com/"}`)
	assertFPEnvelope(t, rec, http.StatusNotFound, "NOT_FOUND")
	rec = env.api(t, http.MethodPut, env.path("/gsc/site"), `{"site_url":"`+fpUnverifiedSite+`"}`)
	assertFPEnvelope(t, rec, http.StatusForbidden, "FORBIDDEN")
	rec = env.api(t, http.MethodPut, env.path("/gsc/site"), `{"site_url":""}`)
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	rec = env.api(t, http.MethodPut, env.path("/gsc/site"), `{"site_url":"`+fpSite+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("bind = %d %s", rec.Code, rec.Body.String())
	}
	var bound map[string]any
	decodeBody(t, rec, &bound)
	if len(bound) != 3 || bound["site_url"] != fpSite || bound["permission_level"] != "siteOwner" || bound["account_email"] != fpEmail {
		t.Fatalf("bound site = %s", rec.Body.String())
	}

	rec = env.api(t, http.MethodPost, env.path("/gsc/performance"), `{"dimensions":["page"],"row_limit":1000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("performance = %d %s", rec.Code, rec.Body.String())
	}
	var perf map[string]any
	decodeBody(t, rec, &perf)
	if perf["site_url"] != fpSite || perf["row_count"] != float64(3) || perf["has_more"] != false {
		t.Fatalf("performance = %s", rec.Body.String())
	}

	for name, body := range map[string]string{
		"half range":         `{"start_date":"2026-11-01"}`,
		"row limit":          `{"row_limit":1001}`,
		"appearance combo":   `{"dimensions":["searchAppearance","query"]}`,
		"unknown field":      `{"rowLimit":10}`,
		"bad type":           `{"type":"shopping"}`,
		"trailing content":   `{} {}`,
		"not an object":      `["query"]`,
		"negative start row": `{"start_row":-1}`,
	} {
		rec = env.api(t, http.MethodPost, env.path("/gsc/performance"), body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400 (body=%s)", name, rec.Code, rec.Body.String())
		}
	}
	rec = env.api(t, http.MethodPost, "/api/v1/projects/not-a-uuid/gsc/performance", `{}`)
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	// A plain upstream 403 on the bound site is SITE_INACCESSIBLE, distinct from the bind 403.
	env.google.setAnalytics(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"User does not have sufficient permission for site","status":"PERMISSION_DENIED"}}`)
	})
	rec = env.api(t, http.MethodPost, env.path("/gsc/performance"), `{"refresh":true}`)
	assertFPEnvelope(t, rec, http.StatusForbidden, "SITE_INACCESSIBLE")
	env.google.setAnalytics(nil)

	// Dashboard reads, with query parameter validation.
	for _, p := range []string{
		"/gsc/overview?type=web&range=last_28_days&device=mobile&refresh=true",
		"/gsc/table?dimension=page&page=1&size=10",
		"/gsc/changes?dimension=query",
		"/gsc/detail?dimension=query&key=example",
		"/gsc/seeds?refresh=true",
	} {
		rec = env.api(t, http.MethodGet, env.path(p), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", p, rec.Code, rec.Body.String())
		}
	}
	for _, p := range []string{"/gsc/table?page=abc", "/gsc/table?size=x", "/gsc/overview?refresh=nope", "/gsc/overview?type=shopping"} {
		rec = env.api(t, http.MethodGet, env.path(p), "")
		assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
	}

	// URL Inspection keeps per-URL failures, including an inline reconnect, in a 200 batch.
	rec = env.api(t, http.MethodPost, env.path("/gsc/inspect"), `{"urls":["https://example.com/ok","https://example.com/scope-denied"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("inspect = %d %s", rec.Code, rec.Body.String())
	}
	var inspected gsc.InspectResult
	decodeBody(t, rec, &inspected)
	if len(inspected.Results) != 2 || inspected.Results[0].Result == nil || inspected.Results[1].Error == nil ||
		inspected.Results[1].Error.Code != "requires_reconnect" {
		t.Fatalf("inspect = %s", rec.Body.String())
	}
	rec = env.api(t, http.MethodPost, env.path("/gsc/inspect"), `{"urls":[]}`)
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")
}

func TestIndexNowHTTP_SubmitTenMiBDecoder(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})

	rec := env.api(t, http.MethodGet, env.path("/indexnow"), "")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"domain":"example.com","key":null}`+"\n" {
		t.Fatalf("GET indexnow = %d %q", rec.Code, rec.Body.String())
	}
	rec = env.api(t, http.MethodGet, env.path("/indexnow/verify"), "")
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	rec = env.api(t, http.MethodPost, env.path("/indexnow/key"), "")
	var created indexnow.KeyInfo
	decodeBody(t, rec, &created)
	if rec.Code != http.StatusOK || !created.Created || created.Key == nil || !indexnow.ValidKey(*created.Key) {
		t.Fatalf("POST indexnow/key = %d %s", rec.Code, rec.Body.String())
	}
	rec = env.api(t, http.MethodPost, env.path("/indexnow/key"), `{}`)
	var again indexnow.KeyInfo
	decodeBody(t, rec, &again)
	if rec.Code != http.StatusOK || again.Created || again.Key == nil || *again.Key != *created.Key {
		t.Fatalf("second POST indexnow/key = %d %s", rec.Code, rec.Body.String())
	}
	rec = env.api(t, http.MethodGet, env.path("/indexnow/verify"), "")
	var verified indexnow.VerifyResult
	decodeBody(t, rec, &verified)
	if rec.Code != http.StatusOK || len(verified.Hosts) != 2 || verified.Hosts[0].Status != indexnow.StateFound {
		t.Fatalf("verify = %d %s", rec.Code, rec.Body.String())
	}

	// 10,000 URLs (about 1.5 MiB) pass the dedicated 10 MiB decoder.
	urls := make([]string, indexnow.MaxSubmitURLs)
	pad := strings.Repeat("p", 120)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://example.com/%s-%05d", pad, i)
	}
	payload, err := json.Marshal(map[string][]string{"urls": urls})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(payload) <= 1<<20 || len(payload) >= mcptransport.MaxHTTPMCPBodyBytes {
		t.Fatalf("payload size %d is not between 1 MiB and 10 MiB", len(payload))
	}
	rec = env.api(t, http.MethodPost, env.path("/indexnow/submit"), string(payload))
	if rec.Code != http.StatusOK {
		t.Fatalf("submit = %d %.300s", rec.Code, rec.Body.String())
	}
	var submitted indexnow.SubmitResult
	decodeBody(t, rec, &submitted)
	if submitted.Key != *created.Key || len(submitted.Hosts) != 1 || submitted.Hosts[0].URLCount != indexnow.MaxSubmitURLs ||
		submitted.Hosts[0].Status != indexnow.SubmitStatusSubmitted {
		t.Fatalf("submit result = %+v", submitted.Hosts)
	}

	// One byte over 10 MiB is a 413.
	prefix, suffix := `{"urls":["`, `"]}`
	over := prefix + strings.Repeat("a", mcptransport.MaxHTTPMCPBodyBytes+1-len(prefix)-len(suffix)) + suffix
	if len(over) != 10<<20+1 {
		t.Fatalf("oversized body is %d bytes", len(over))
	}
	rec = env.api(t, http.MethodPost, env.path("/indexnow/submit"), over)
	got := assertFPEnvelope(t, rec, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
	if got.Error != "request body exceeds 10 MiB limit" {
		t.Fatalf("413 message = %q", got.Error)
	}
	rec = env.api(t, http.MethodPost, env.path("/indexnow/submit"), `{"urls":[]}`)
	assertFPEnvelope(t, rec, http.StatusBadRequest, "VALIDATION_ERROR")

	// gsc/inspect keeps the 1 MiB default decoder.
	rec = env.api(t, http.MethodPost, env.path("/gsc/inspect"), string(payload))
	got = assertFPEnvelope(t, rec, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
	if got.Error != "request body exceeds 1 MiB limit" {
		t.Fatalf("inspect 413 message = %q", got.Error)
	}

	// The key never reaches the log.
	if strings.Contains(env.logs.String(), *created.Key) {
		t.Fatalf("log leaked the IndexNow key")
	}
}

func TestFirstPartyHTTP_WriteDeadlineExtension(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID, writeTimeout: 80 * time.Millisecond})
	env.connectGSC(t, env.projectID, true, false)
	slow := func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		fpAnalyticsRows(w, r)
	}
	env.google.setAnalytics(slow)
	env.indexNow.setDelay(150 * time.Millisecond)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() { srvDone <- env.server.Serve(srvCtx, ln) }()
	t.Cleanup(func() {
		cancelSrv()
		<-srvDone
	})
	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}

	call := func(method, path, body string) (int, string, time.Duration) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, baseURL+path, rdr)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", baseURL)
		req.AddCookie(env.cookie)
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed (likely killed by WriteTimeout): %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw), time.Since(start)
	}

	routes := []struct {
		method, path, body string
		deadline           time.Duration
	}{
		{http.MethodPost, env.path("/gsc/performance"), `{"refresh":true}`, 65 * time.Second},
		{http.MethodGet, env.path("/search-opportunities?refresh=true"), "", 65 * time.Second},
		{http.MethodPost, env.path("/indexnow/submit"), `{"urls":["https://example.com/a"]}`, 95 * time.Second},
	}
	for _, rt := range routes {
		status, body, took := call(rt.method, rt.path, rt.body)
		if status != http.StatusOK {
			t.Fatalf("%s %s = %d %.300s", rt.method, rt.path, status, body)
		}
		if took < 120*time.Millisecond {
			t.Fatalf("%s %s took %s, want a slow upstream past the 80ms WriteTimeout", rt.method, rt.path, took)
		}
	}

	// The deadline set before upstream I/O matches D23.
	env.google.setAnalytics(nil)
	env.indexNow.setDelay(0)
	for _, rt := range routes {
		var rdr io.Reader
		if rt.body != "" {
			rdr = strings.NewReader(rt.body)
		}
		req := httptest.NewRequest(rt.method, "http://127.0.0.1:7810"+rt.path, rdr)
		req.Host = "127.0.0.1:7810"
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(env.cookie)
		rec := &deadlineRecordingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		env.handler.ServeHTTP(rec, req)
		after := time.Now()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %.300s", rt.method, rt.path, rec.Code, rec.Body.String())
		}
		deadlines := rec.recordedDeadlines()
		if len(deadlines) == 0 {
			t.Fatalf("%s %s set no write deadline", rt.method, rt.path)
		}
		if d := deadlines[0]; d.Before(before.Add(rt.deadline)) || d.After(after.Add(rt.deadline)) {
			t.Fatalf("%s %s deadline = now+%s, want now+%s", rt.method, rt.path, d.Sub(before), rt.deadline)
		}
	}
}

func TestFirstPartyHTTP_StubScorerIsScorerUnavailable(t *testing.T) {
	reg, err := provider.NewRegistry(config.APISwapConfig{Capabilities: map[string]config.CapabilitySlotConfig{
		domain.CapSearchOpportunityScorer: {Mode: config.ModeStub},
	}}, provider.LocalImplementations{OpportunityScorer: opportunities.NewLocalScorer()})
	if err != nil {
		t.Fatalf("NewRegistry(stub): %v", err)
	}
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID, registry: reg})
	env.connectGSC(t, env.projectID, true, false)

	// Twice: a stub result must never be cached and served as an empty property.
	for i := range 2 {
		rec := env.api(t, http.MethodGet, env.path("/search-opportunities"), "")
		assertFPEnvelope(t, rec, http.StatusServiceUnavailable, "SCORER_UNAVAILABLE")
		if i == 1 && strings.Contains(rec.Body.String(), `"cached":true`) {
			t.Fatalf("stub result served from cache: %s", rec.Body.String())
		}
	}
}

func TestGoogleHTTP_CallbackRejectsHEADWithoutConsumingState(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	returnPath := "/projects/" + env.projectID.String() + "/integrations"
	_, state := env.startAuth(t, "127.0.0.1:7810", `{"provider":"gsc","return_path":"`+returnPath+`"}`)
	callback := fpCallbackPath + "?state=" + url.QueryEscape(state) + "&code=" + fpAuthCode

	for _, method := range []string{http.MethodHead, http.MethodPost} {
		rec := env.do(t, method, "127.0.0.1:7810", callback, nil, "")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s callback status = %d, want 405", method, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != http.MethodGet {
			t.Fatalf("%s callback Allow = %q, want GET", method, allow)
		}
	}
	if got := env.google.exchangedRedirectURIs(); len(got) != 0 {
		t.Fatalf("rejected methods exchanged the code: %v", got)
	}

	rec := env.do(t, http.MethodGet, "127.0.0.1:7810", callback, nil, "")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("GET after HEAD status = %d (body=%q)", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Location"), returnPath+"?google_link=gsc&status=connected"; got != want {
		t.Fatalf("GET after HEAD Location = %q, want %q", got, want)
	}
}

// waitPortClosed waits until nothing accepts connections on addr.
func waitPortClosed(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("%s still accepts connections", addr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
