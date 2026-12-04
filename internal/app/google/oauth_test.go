package google_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const (
	testClientID     = "quasarank-test-client"
	testClientSecret = "test-client-secret-value"
	testCode         = "4/synthetic-auth-code"
	testRedirectURI  = "http://127.0.0.1:7810/api/v1/oauth/google/callback"
	testAuthURL      = "https://accounts.example.com/o/oauth2/v2/auth"
	testAccessToken  = "ya29-synthetic-access"
	testRefreshToken = "synthetic-refresh"
	accountA         = "998877665544"
	accountB         = "112233445566"
	accountBEmail    = "owner@example.com"
)

var testMasterKey = bytes.Repeat([]byte{0x42}, 32)

// fakeGoogle is a loopback stand-in for the Google token and userinfo endpoints
// whose responses each test can reshape.
type fakeGoogle struct {
	mu          sync.Mutex
	tokenStatus int
	tokenBody   string
	userStatus  int
	userBody    string
	tokenForms  []url.Values
	userAuth    []string
	srv         *httptest.Server
}

func tokenJSON(access, refresh, scope string) string {
	body := map[string]any{"access_token": access, "expires_in": 3599, "token_type": "Bearer"}
	if refresh != "" {
		body["refresh_token"] = refresh
	}
	if scope != "" {
		body["scope"] = scope
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	f := &fakeGoogle{
		tokenStatus: http.StatusOK,
		tokenBody:   tokenJSON(testAccessToken, testRefreshToken, ""),
		userStatus:  http.StatusOK,
		userBody:    `{"sub":"` + accountB + `","email":"` + accountBEmail + `"}`,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		f.mu.Lock()
		f.tokenForms = append(f.tokenForms, form)
		status, body := f.tokenStatus, f.tokenBody
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	mux.HandleFunc("GET /v1/userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.userAuth = append(f.userAuth, r.Header.Get("Authorization"))
		status, body := f.userStatus, f.userBody
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGoogle) setToken(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenStatus, f.tokenBody = status, body
}

func (f *fakeGoogle) setUserinfo(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userStatus, f.userBody = status, body
}

func (f *fakeGoogle) forms() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.tokenForms...)
}

func (f *fakeGoogle) userinfoAuth() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.userAuth...)
}

// recordingStore wraps the real SQLite store, records every call and can fail upserts per provider.
type recordingStore struct {
	google.ConnectionStore
	mu        sync.Mutex
	calls     []string
	upsertErr map[string]error
}

func (r *recordingStore) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *recordingStore) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recordingStore) writes() []string {
	var out []string
	for _, c := range r.all() {
		if !strings.HasPrefix(c, "get:") {
			out = append(out, c)
		}
	}
	return out
}

func (r *recordingStore) GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (google.Connection, error) {
	r.record("get:" + provider)
	return r.ConnectionStore.GetConnection(ctx, provider, projectID)
}

func (r *recordingStore) UpsertConnection(ctx context.Context, in google.UpsertConnectionInput) (google.Connection, error) {
	r.record("upsert:" + in.Provider)
	r.mu.Lock()
	err := r.upsertErr[in.Provider]
	r.mu.Unlock()
	if err != nil {
		return google.Connection{}, err
	}
	return r.ConnectionStore.UpsertConnection(ctx, in)
}

func (r *recordingStore) UpdateTokens(ctx context.Context, provider string, projectID uuid.UUID, in google.TokenUpdate) error {
	r.record("update_tokens:" + provider)
	return r.ConnectionStore.UpdateTokens(ctx, provider, projectID, in)
}

func (r *recordingStore) UpdateAuthStatus(ctx context.Context, provider string, projectID uuid.UUID, status string, lastErrorCode *string, now time.Time) error {
	r.record("update_auth_status:" + provider)
	return r.ConnectionStore.UpdateAuthStatus(ctx, provider, projectID, status, lastErrorCode, now)
}

func (r *recordingStore) BindGSCSite(ctx context.Context, projectID uuid.UUID, siteURL, permissionLevel string, now time.Time) (google.Connection, error) {
	r.record("bind_gsc_site")
	return r.ConnectionStore.BindGSCSite(ctx, projectID, siteURL, permissionLevel, now)
}

func (r *recordingStore) BindGA4Property(ctx context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error) {
	r.record("bind_ga4_property")
	return r.ConnectionStore.BindGA4Property(ctx, projectID, in)
}

func (r *recordingStore) DeleteConnection(ctx context.Context, provider string, projectID uuid.UUID) error {
	r.record("delete:" + provider)
	return r.ConnectionStore.DeleteConnection(ctx, provider, projectID)
}

// syncBuffer is a log sink safe for concurrent writers.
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

type harness struct {
	ctx        context.Context
	svc        *google.Service
	store      *recordingStore
	states     *google.StateStore
	clk        *fakeclock.Clock
	cache      *filecache.Store
	logs       *syncBuffer
	google     *fakeGoogle
	projectID  uuid.UUID
	archivedID uuid.UUID
}

func insertProject(t *testing.T, ctx context.Context, sdb *sqlite.DB, archived bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var archivedAt any
	if archived {
		archivedAt = sqlite.FormatTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	}
	if _, err := sdb.WriteDB().ExecContext(ctx,
		`INSERT INTO projects (id, name, domain, archived_at) VALUES (?, ?, ?, ?)`,
		id.String(), "OAuth "+id.String()[:8], "example.com", archivedAt); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return id
}

func newHarness(t *testing.T, mutate func(*google.ServiceOptions)) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })

	clk := fakeclock.New(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC))
	fg := newFakeGoogle(t)
	logs := &syncBuffer{}
	h := &harness{
		ctx:        ctx,
		store:      &recordingStore{ConnectionStore: sqlite.NewGoogleConnectionStore(sdb), upsertErr: map[string]error{}},
		states:     google.NewStateStore(clk.Now),
		clk:        clk,
		cache:      filecache.New(t.TempDir(), filecache.WithClock(clk.Now)),
		logs:       logs,
		google:     fg,
		projectID:  insertProject(t, ctx, sdb, false),
		archivedID: insertProject(t, ctx, sdb, true),
	}
	opts := google.ServiceOptions{
		OAuth:     config.GoogleOAuthConfig{ClientID: testClientID, ClientSecret: testClientSecret},
		MasterKey: testMasterKey,
		Store:     h.store,
		Projects:  projects.NewService(sqlite.NewProjectRepository(sdb)),
		Cache:     h.cache,
		HTTP:      netguard.NewTestClientAllowLoopback(),
		Endpoints: google.ClientOptions{
			AuthURL:     testAuthURL,
			TokenURL:    fg.srv.URL + "/token",
			RevokeURL:   fg.srv.URL + "/revoke",
			UserinfoURL: fg.srv.URL + "/v1/userinfo",
			Timeout:     5 * time.Second,
		},
		States: h.states,
		Now:    clk.Now,
		Logger: slog.New(config.NewRedactingHandler(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
	}
	if mutate != nil {
		mutate(&opts)
	}
	h.svc = google.NewService(opts)
	return h
}

func (h *harness) integrationsPath() string {
	return "/projects/" + h.projectID.String() + "/integrations"
}

func (h *harness) startAuth(t *testing.T, provider, returnPath string, wait bool) google.AuthStart {
	t.Helper()
	res, err := h.svc.StartAuth(h.ctx, google.StartAuthRequest{
		ProjectID: h.projectID, Provider: provider, RedirectURI: testRedirectURI, ReturnPath: returnPath, WaitForResult: wait,
	})
	if err != nil {
		t.Fatalf("StartAuth(%s): %v", provider, err)
	}
	return res
}

func (h *harness) start(t *testing.T, provider, returnPath string) string {
	t.Helper()
	return h.startAuth(t, provider, returnPath, false).State
}

func (h *harness) callback(state, code, googleErr string) google.CallbackOutcome {
	return h.svc.HandleCallback(h.ctx, google.CallbackQuery{State: state, Code: code, Error: googleErr})
}

func (h *harness) seed(t *testing.T, provider, account, refreshPlain string) google.Connection {
	t.Helper()
	access, err := config.EncryptSecretWithAAD(testMasterKey, "seeded-access-"+account, []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("encrypt seed access: %v", err)
	}
	refresh := ""
	if refreshPlain != "" {
		if refresh, err = config.EncryptSecretWithAAD(testMasterKey, refreshPlain, []byte(config.GoogleOAuthTokensAAD)); err != nil {
			t.Fatalf("encrypt seed refresh: %v", err)
		}
	}
	conn, err := h.store.ConnectionStore.UpsertConnection(h.ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: h.projectID, Provider: provider, GoogleAccountID: account,
		AccessTokenEnc: access, RefreshTokenEnc: refresh, TokenExpiresAt: h.clk.Now().Add(time.Hour),
		GrantedScopes: "seeded", Now: h.clk.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("seed %s connection: %v", provider, err)
	}
	return conn
}

func (h *harness) get(t *testing.T, provider string) google.Connection {
	t.Helper()
	conn, err := h.store.ConnectionStore.GetConnection(h.ctx, provider, h.projectID)
	if err != nil {
		t.Fatalf("GetConnection(%s): %v", provider, err)
	}
	return conn
}

func decryptToken(t *testing.T, enc string) string {
	t.Helper()
	plain, err := config.DecryptSecretWithAAD(testMasterKey, enc, []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("DecryptSecretWithAAD(GoogleOAuthTokensAAD): %v", err)
	}
	return plain
}

func requireOutcome(t *testing.T, got google.CallbackOutcome, status, errorCode, location string) {
	t.Helper()
	if got.Status != status || got.ErrorCode != errorCode || got.RedirectLocation != location {
		t.Fatalf("outcome = {Status:%q ErrorCode:%q RedirectLocation:%q}, want {%q %q %q}",
			got.Status, got.ErrorCode, got.RedirectLocation, status, errorCode, location)
	}
}

func TestStartAuth_URLParamsAndConfigMissing(t *testing.T) {
	t.Run("authorization url carries exactly the PKCE consent parameters", func(t *testing.T) {
		h := newHarness(t, nil)
		if !h.svc.OAuthConfigured() {
			t.Fatal("OAuthConfigured() = false with a client id")
		}
		res := h.startAuth(t, google.ProviderGSC, h.integrationsPath(), false)

		u, err := url.Parse(res.AuthorizationURL)
		if err != nil {
			t.Fatalf("parse authorization url: %v", err)
		}
		if got := u.Scheme + "://" + u.Host + u.Path; got != testAuthURL {
			t.Fatalf("authorization endpoint = %q, want %q", got, testAuthURL)
		}
		q := u.Query()
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		wantKeys := []string{"access_type", "client_id", "code_challenge", "code_challenge_method", "prompt", "redirect_uri", "response_type", "scope", "state"}
		if !slices.Equal(keys, wantKeys) {
			t.Fatalf("query keys = %v, want exactly %v", keys, wantKeys)
		}
		for k, v := range q {
			if len(v) != 1 {
				t.Fatalf("query key %s has %d values, want 1", k, len(v))
			}
		}
		requested, _, _ := google.ScopesFor(google.ProviderGSC)
		want := map[string]string{
			"client_id":             testClientID,
			"redirect_uri":          testRedirectURI,
			"response_type":         "code",
			"scope":                 requested,
			"access_type":           "offline",
			"prompt":                "select_account consent",
			"state":                 res.State,
			"code_challenge_method": "S256",
		}
		for k, v := range want {
			if q.Get(k) != v {
				t.Fatalf("query %s = %q, want %q", k, q.Get(k), v)
			}
		}
		if !urlSafe43.MatchString(res.State) || !urlSafe43.MatchString(q.Get("code_challenge")) {
			t.Fatalf("state %q / code_challenge %q are not 43 URL-safe characters", res.State, q.Get("code_challenge"))
		}
		if res.RedirectURI != testRedirectURI {
			t.Fatalf("RedirectURI = %q, want %q", res.RedirectURI, testRedirectURI)
		}
		if !res.StateExpiresAt.Equal(h.clk.Now().Add(google.StateTTL)) {
			t.Fatalf("StateExpiresAt = %v, want now+10m", res.StateExpiresAt)
		}
		if res.Result != nil {
			t.Fatal("Result channel is set without WaitForResult")
		}
		if n := h.states.LenForTest(); n != 1 {
			t.Fatalf("state store holds %d states, want 1", n)
		}

		// The callback exchanges the verifier whose S256 challenge was sent.
		out := h.callback(res.State, testCode, "")
		if out.Status != "connected" {
			t.Fatalf("callback outcome = %+v, want connected", out)
		}
		forms := h.google.forms()
		if len(forms) != 1 {
			t.Fatalf("token calls = %d, want 1", len(forms))
		}
		if got := google.CodeChallengeS256(forms[0].Get("code_verifier")); got != q.Get("code_challenge") {
			t.Fatalf("S256(code_verifier) = %q, want the sent code_challenge %q", got, q.Get("code_challenge"))
		}
	})

	t.Run("missing client id fails before building a url and stores no state", func(t *testing.T) {
		for _, id := range []string{"", "   "} {
			h := newHarness(t, func(o *google.ServiceOptions) { o.OAuth.ClientID = id })
			if h.svc.OAuthConfigured() {
				t.Fatalf("OAuthConfigured() = true with client id %q", id)
			}
			res, err := h.svc.StartAuth(h.ctx, google.StartAuthRequest{
				ProjectID: h.projectID, Provider: google.ProviderGSC, RedirectURI: testRedirectURI,
			})
			if !errors.Is(err, domain.ErrAuthConfigMissing) {
				t.Fatalf("StartAuth error = %v, want ErrAuthConfigMissing", err)
			}
			if res.AuthorizationURL != "" || res.State != "" {
				t.Fatalf("StartAuth returned %+v alongside the error", res)
			}
			if n := h.states.LenForTest(); n != 0 {
				t.Fatalf("state store holds %d states, want 0", n)
			}
		}
	})

	t.Run("unknown or archived project is not found", func(t *testing.T) {
		h := newHarness(t, nil)
		for _, pid := range []uuid.UUID{uuid.New(), h.archivedID} {
			_, err := h.svc.StartAuth(h.ctx, google.StartAuthRequest{ProjectID: pid, Provider: google.ProviderGSC, RedirectURI: testRedirectURI})
			if !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("StartAuth(%s) error = %v, want ErrNotFound", pid, err)
			}
		}
		if n := h.states.LenForTest(); n != 0 {
			t.Fatalf("state store holds %d states, want 0", n)
		}
	})

	t.Run("unknown provider and bad redirect uri are validation errors", func(t *testing.T) {
		h := newHarness(t, nil)
		for _, req := range []google.StartAuthRequest{
			{ProjectID: h.projectID, Provider: "webmasters", RedirectURI: testRedirectURI},
			{ProjectID: h.projectID, Provider: google.ProviderGSC, RedirectURI: ""},
			{ProjectID: h.projectID, Provider: google.ProviderGSC, RedirectURI: "/api/v1/oauth/google/callback"},
		} {
			if _, err := h.svc.StartAuth(h.ctx, req); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("StartAuth(%+v) error = %v, want ErrValidation", req, err)
			}
		}
		if n := h.states.LenForTest(); n != 0 {
			t.Fatalf("state store holds %d states, want 0", n)
		}
	})
}

func TestHandleCallback_GuardsAndRedirects(t *testing.T) {
	const stateMismatch = "/?google_link_error=google&error=state_mismatch"

	t.Run("unknown state", func(t *testing.T) {
		h := newHarness(t, nil)
		requireOutcome(t, h.callback("never-issued", testCode, ""), "error", google.CallbackErrStateMismatch, stateMismatch)
		requireOutcome(t, h.callback("", testCode, ""), "error", google.CallbackErrStateMismatch, stateMismatch)
		if len(h.google.forms()) != 0 || len(h.store.all()) != 0 {
			t.Fatal("an unknown state reached the token endpoint or the store")
		}
	})

	t.Run("replayed state", func(t *testing.T) {
		h := newHarness(t, nil)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		if out := h.callback(state, testCode, ""); out.Status != "connected" {
			t.Fatalf("first callback = %+v, want connected", out)
		}
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrStateMismatch, stateMismatch)
		if n := len(h.google.forms()); n != 1 {
			t.Fatalf("token calls = %d, want 1 (the replay must not exchange)", n)
		}
	})

	t.Run("expired state", func(t *testing.T) {
		h := newHarness(t, nil)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		h.clk.Advance(10*time.Minute + time.Second)
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrStateMismatch, stateMismatch)
		if len(h.google.forms()) != 0 {
			t.Fatal("an expired state reached the token endpoint")
		}
	})

	t.Run("access denied", func(t *testing.T) {
		h := newHarness(t, nil)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		out := h.callback(state, "", "access_denied")
		requireOutcome(t, out, "error", "access_denied", h.integrationsPath()+"?google_link_error=gsc&error=access_denied")
		if out.ProjectID != h.projectID || out.Provider != google.ProviderGSC {
			t.Fatalf("outcome project/provider = %s/%s", out.ProjectID, out.Provider)
		}
		if len(h.google.forms()) != 0 {
			t.Fatal("a denied consent reached the token endpoint")
		}
	})

	t.Run("empty code", func(t *testing.T) {
		h := newHarness(t, nil)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, "", ""), "error", google.CallbackErrMissingCode,
			h.integrationsPath()+"?google_link_error=gsc&error=missing_code")
	})

	t.Run("token endpoint 503", func(t *testing.T) {
		h := newHarness(t, nil)
		h.google.setToken(http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrCodeVerificationFailed,
			h.integrationsPath()+"?google_link_error=gsc&error=oauth_code_verification_failed")
		if len(h.store.all()) != 0 {
			t.Fatalf("store calls = %v, want none", h.store.all())
		}
	})

	t.Run("userinfo without sub", func(t *testing.T) {
		h := newHarness(t, nil)
		h.google.setUserinfo(http.StatusOK, `{"email":"owner@example.com"}`)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrCodeVerificationFailed,
			h.integrationsPath()+"?google_link_error=gsc&error=oauth_code_verification_failed")
		if len(h.store.all()) != 0 {
			t.Fatalf("store calls = %v, want none", h.store.all())
		}
	})

	t.Run("granted scope lacks the mandatory data scope", func(t *testing.T) {
		h := newHarness(t, nil)
		h.google.setToken(http.StatusOK, tokenJSON(testAccessToken, testRefreshToken, "openid email"))
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrScopeNotGranted,
			h.integrationsPath()+"?google_link_error=gsc&error=scope_not_granted")
		if len(h.store.all()) != 0 {
			t.Fatalf("store calls = %v, want none (store untouched)", h.store.all())
		}
		if len(h.google.userinfoAuth()) != 0 {
			t.Fatal("userinfo was called after the scope guard failed")
		}
	})

	t.Run("both with only one data scope granted", func(t *testing.T) {
		h := newHarness(t, nil)
		h.google.setToken(http.StatusOK, tokenJSON(testAccessToken, testRefreshToken, "openid email "+google.ScopeWebmastersReadonly))
		state := h.start(t, google.ProviderBoth, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrScopeNotGranted,
			h.integrationsPath()+"?google_link_error=both&error=scope_not_granted")
		if len(h.store.all()) != 0 {
			t.Fatalf("store calls = %v, want none", h.store.all())
		}
	})

	noRefreshFailure := func(t *testing.T, h *harness, before *google.Connection) {
		t.Helper()
		h.google.setToken(http.StatusOK, tokenJSON(testAccessToken, "", ""))
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrCodeVerificationFailed,
			h.integrationsPath()+"?google_link_error=gsc&error=oauth_code_verification_failed")
		if w := h.store.writes(); len(w) != 0 {
			t.Fatalf("store writes = %v, want none before the guard fails", w)
		}
		if before == nil {
			if _, err := h.store.ConnectionStore.GetConnection(h.ctx, google.ProviderGSC, h.projectID); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("GetConnection after failed guard = %v, want ErrNotFound", err)
			}
			return
		}
		after := h.get(t, google.ProviderGSC)
		if after.GoogleAccountID != before.GoogleAccountID || after.RefreshTokenEnc != before.RefreshTokenEnc ||
			after.AccessTokenEnc != before.AccessTokenEnc || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("row changed after a failed guard:\nbefore %+v\nafter  %+v", *before, after)
		}
	}

	t.Run("no refresh token and no row", func(t *testing.T) {
		h := newHarness(t, nil)
		noRefreshFailure(t, h, nil)
	})

	t.Run("no refresh token and a different account never inherits its refresh token", func(t *testing.T) {
		h := newHarness(t, nil)
		before := h.seed(t, google.ProviderGSC, accountA, "refresh-of-account-a")
		noRefreshFailure(t, h, &before)
		if got := decryptToken(t, h.get(t, google.ProviderGSC).RefreshTokenEnc); got != "refresh-of-account-a" {
			t.Fatalf("account A refresh token = %q", got)
		}
	})

	t.Run("no refresh token and a stored empty refresh token", func(t *testing.T) {
		h := newHarness(t, nil)
		before := h.seed(t, google.ProviderGSC, accountB, "")
		noRefreshFailure(t, h, &before)
	})

	t.Run("same account re-consent without refresh token keeps the stored one", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(t, google.ProviderGSC, accountB, "refresh-of-account-b")
		h.google.setToken(http.StatusOK, tokenJSON(testAccessToken, "", ""))
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "connected", "", h.integrationsPath()+"?google_link=gsc&status=connected")
		conn := h.get(t, google.ProviderGSC)
		if got := decryptToken(t, conn.RefreshTokenEnc); got != "refresh-of-account-b" {
			t.Fatalf("refresh token = %q, want the preserved same-account token", got)
		}
		if got := decryptToken(t, conn.AccessTokenEnc); got != testAccessToken {
			t.Fatalf("access token = %q, want the new one", got)
		}
	})

	t.Run("success", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(t, google.ProviderGSC, accountA, "refresh-of-account-a")
		prevKey := google.GSCSitesCacheKey(h.projectID, accountA)
		if err := h.cache.Set(google.GSCSitesCacheNamespace, prevKey, 1, time.Hour, map[string]string{"site": "sc-domain:example.com"}); err != nil {
			t.Fatalf("seed gsc_sites cache: %v", err)
		}
		if google.GSCSitesCacheNamespace != "gsc_sites" || prevKey != "v1:project:"+h.projectID.String()+":acct:"+accountA+":sites" {
			t.Fatalf("gsc_sites cache namespace/key drifted: %q %q", google.GSCSitesCacheNamespace, prevKey)
		}

		returnPath := h.integrationsPath() + "?tab=x"
		res := h.startAuth(t, google.ProviderGSC, returnPath, false)
		verifierChallenge := mustQuery(t, res.AuthorizationURL).Get("code_challenge")
		out := h.callback(res.State, testCode, "")
		requireOutcome(t, out, "connected", "", returnPath+"&google_link=gsc&status=connected")
		if out.ProjectID != h.projectID || out.Provider != google.ProviderGSC {
			t.Fatalf("outcome project/provider = %s/%s", out.ProjectID, out.Provider)
		}

		conn := h.get(t, google.ProviderGSC)
		if conn.GoogleAccountID != accountB || conn.AccountEmail == nil || *conn.AccountEmail != accountBEmail {
			t.Fatalf("account = %q / %v, want %q / %q", conn.GoogleAccountID, conn.AccountEmail, accountB, accountBEmail)
		}
		if !strings.HasPrefix(conn.AccessTokenEnc, "enc:v1:") || !strings.HasPrefix(conn.RefreshTokenEnc, "enc:v1:") {
			t.Fatalf("tokens are not enc:v1: ciphertexts: %q %q", conn.AccessTokenEnc, conn.RefreshTokenEnc)
		}
		if got := decryptToken(t, conn.AccessTokenEnc); got != testAccessToken {
			t.Fatalf("access token = %q", got)
		}
		if got := decryptToken(t, conn.RefreshTokenEnc); got != testRefreshToken {
			t.Fatalf("refresh token = %q", got)
		}
		for name, aad := range map[string][]byte{"nil": nil, "crawler": []byte(config.CrawlerAccessAAD)} {
			if _, err := config.DecryptSecretWithAAD(testMasterKey, conn.AccessTokenEnc, aad); err == nil {
				t.Fatalf("access token decrypted with the %s AAD", name)
			}
		}
		if want := h.clk.Now().Add(3599 * time.Second); !conn.TokenExpiresAt.Equal(want) {
			t.Fatalf("TokenExpiresAt = %v, want %v", conn.TokenExpiresAt, want)
		}
		requested, _, _ := google.ScopesFor(google.ProviderGSC)
		if conn.GrantedScopes != requested {
			t.Fatalf("GrantedScopes = %q, want the requested scope %q when Google returns none", conn.GrantedScopes, requested)
		}
		if conn.AuthStatus != google.AuthStatusActive || conn.SiteURL != nil {
			t.Fatalf("auth status / site = %q / %v, want active / cleared binding", conn.AuthStatus, conn.SiteURL)
		}
		var cached map[string]string
		if ok, err := h.cache.Get(google.GSCSitesCacheNamespace, prevKey, 1, &cached); err != nil || ok {
			t.Fatalf("previous account gsc_sites key still cached (ok=%v err=%v)", ok, err)
		}

		forms := h.google.forms()
		if len(forms) != 1 {
			t.Fatalf("token calls = %d, want 1", len(forms))
		}
		f := forms[0]
		wantForm := map[string]string{
			"grant_type": "authorization_code", "code": testCode, "redirect_uri": testRedirectURI,
			"client_id": testClientID, "client_secret": testClientSecret,
		}
		for k, v := range wantForm {
			if f.Get(k) != v {
				t.Fatalf("token form %s = %q, want %q", k, f.Get(k), v)
			}
		}
		if google.CodeChallengeS256(f.Get("code_verifier")) != verifierChallenge {
			t.Fatal("token form code_verifier does not match the sent code_challenge")
		}
		if auth := h.google.userinfoAuth(); len(auth) != 1 || auth[0] != "Bearer "+testAccessToken {
			t.Fatalf("userinfo Authorization = %q", auth)
		}

		logs := h.logs.String()
		if !strings.Contains(logs, "google oauth callback") {
			t.Fatalf("expected a callback log line, got %q", logs)
		}
		for _, secret := range []string{testAccessToken, testRefreshToken, testCode, f.Get("code_verifier"), testClientSecret, res.State} {
			if strings.Contains(logs, secret) {
				t.Fatalf("log capture leaked %q:\n%s", secret, logs)
			}
		}
	})

	t.Run("success without client secret omits it from the form", func(t *testing.T) {
		h := newHarness(t, func(o *google.ServiceOptions) { o.OAuth.ClientSecret = "" })
		state := h.start(t, google.ProviderGSC, "")
		requireOutcome(t, h.callback(state, testCode, ""), "connected", "",
			"/projects/"+h.projectID.String()+"/search-performance?google_link=gsc&status=connected")
		if _, ok := h.google.forms()[0]["client_secret"]; ok {
			t.Fatal("client_secret was sent although it is empty")
		}
	})

	t.Run("granted scope from google is stored sanitized", func(t *testing.T) {
		h := newHarness(t, nil)
		granted := "openid " + google.ScopeWebmastersReadonly + " email"
		h.google.setToken(http.StatusOK, tokenJSON(testAccessToken, testRefreshToken, granted+"\x00"))
		h.google.setUserinfo(http.StatusOK, `{"sub":"`+accountB+`","email":"own\u0000er@example.com"}`)
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		if out := h.callback(state, testCode, ""); out.Status != "connected" {
			t.Fatalf("outcome = %+v, want connected", out)
		}
		conn := h.get(t, google.ProviderGSC)
		if conn.GrantedScopes != granted {
			t.Fatalf("GrantedScopes = %q, want %q", conn.GrantedScopes, granted)
		}
		if conn.AccountEmail == nil || *conn.AccountEmail != accountBEmail {
			t.Fatalf("AccountEmail = %v, want NUL-free %q", conn.AccountEmail, accountBEmail)
		}
	})

	t.Run("both writes both tables", func(t *testing.T) {
		h := newHarness(t, nil)
		state := h.start(t, google.ProviderBoth, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "connected", "", h.integrationsPath()+"?google_link=both&status=connected")
		requested, _, _ := google.ScopesFor(google.ProviderBoth)
		for _, p := range []string{google.ProviderGSC, google.ProviderGA4} {
			conn := h.get(t, p)
			if conn.GoogleAccountID != accountB || decryptToken(t, conn.AccessTokenEnc) != testAccessToken ||
				decryptToken(t, conn.RefreshTokenEnc) != testRefreshToken || conn.GrantedScopes != requested {
				t.Fatalf("%s row = %+v", p, conn)
			}
		}
	})

	t.Run("both runs the refresh-token guard for both tables before any write", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(t, google.ProviderGSC, accountB, "refresh-of-account-b")
		h.google.setToken(http.StatusOK, tokenJSON(testAccessToken, "", ""))
		state := h.start(t, google.ProviderBoth, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrCodeVerificationFailed,
			h.integrationsPath()+"?google_link_error=both&error=oauth_code_verification_failed")
		if w := h.store.writes(); len(w) != 0 {
			t.Fatalf("store writes = %v, want none (D9)", w)
		}
	})

	t.Run("store error", func(t *testing.T) {
		h := newHarness(t, nil)
		h.store.upsertErr[google.ProviderGSC] = errors.New("disk full")
		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrConnectionSaveFailed,
			h.integrationsPath()+"?google_link_error=gsc&error=connection_save_failed")
	})

	t.Run("both second upsert fails", func(t *testing.T) {
		h := newHarness(t, nil)
		h.store.upsertErr[google.ProviderGA4] = errors.New("disk full")
		state := h.start(t, google.ProviderBoth, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "error", google.CallbackErrConnectionSaveFailed,
			h.integrationsPath()+"?google_link_error=both&error=connection_save_failed")
		if got := h.store.writes(); !slices.Equal(got, []string{"upsert:gsc", "upsert:ga4"}) {
			t.Fatalf("store writes = %v, want gsc then ga4", got)
		}
	})

	t.Run("waiter receives the outcome without blocking", func(t *testing.T) {
		h := newHarness(t, nil)
		res := h.startAuth(t, google.ProviderGSC, h.integrationsPath(), true)
		if res.Result == nil {
			t.Fatal("Result channel is nil with WaitForResult")
		}
		out := h.callback(res.State, testCode, "")
		select {
		case got := <-res.Result:
			if got != out {
				t.Fatalf("channel outcome = %+v, want %+v", got, out)
			}
		default:
			t.Fatal("no outcome was delivered on the result channel")
		}
	})
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u.Query()
}
