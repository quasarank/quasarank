package gsc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const (
	gscVendor    = "google_search_console"
	accountA     = "998877665544"
	accountEmail = "owner@example.com"
	domainSite   = "sc-domain:example.com"
	prefixSite   = "https://www.example.com/"
	searchAPI    = "Search Console API"
)

var testMasterKey = bytes.Repeat([]byte{0x42}, 32)

// harness wires a real google.Service over a temporary SQLite database to a
// gsc.Service whose endpoints point at a loopback fake.
type harness struct {
	ctx       context.Context
	clk       *fakeclock.Clock
	store     google.ConnectionStore
	google    *google.Service
	cache     *filecache.Store
	svc       *gsc.Service
	projects  *projects.Service
	projectID uuid.UUID
}

func newHarness(t *testing.T, baseURL string, mutate func(*gsc.ServiceOptions)) *harness {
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
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
	store := sqlite.NewGoogleConnectionStore(sdb)
	projectsSvc := projects.NewService(sqlite.NewProjectRepository(sdb))
	googleSvc := google.NewService(google.ServiceOptions{
		OAuth:     config.GoogleOAuthConfig{ClientID: "gsc-test-client"},
		MasterKey: testMasterKey,
		Store:     store,
		Projects:  projectsSvc,
		Cache:     cache,
		HTTP:      netguard.NewTestClientAllowLoopback(),
		Endpoints: google.ClientOptions{
			AuthURL:     "https://accounts.example.com/o/oauth2/v2/auth",
			TokenURL:    baseURL + "/token",
			RevokeURL:   baseURL + "/revoke",
			UserinfoURL: baseURL + "/v1/userinfo",
			Timeout:     5 * time.Second,
		},
		Now: clk.Now,
	})
	opts := gsc.ServiceOptions{
		Google: googleSvc,
		Cache:  cache,
		HTTP:   netguard.NewTestClientAllowLoopback(),
		Endpoints: gsc.Endpoints{
			WebmastersBaseURL: baseURL + "/webmasters/v3",
			InspectionBaseURL: baseURL + "/v1",
			Timeout:           5 * time.Second,
		},
		Now: clk.Now,
	}
	if mutate != nil {
		mutate(&opts)
	}
	h := &harness{
		ctx: ctx, clk: clk, store: store, google: googleSvc, cache: cache,
		svc: gsc.NewService(opts), projects: projectsSvc,
	}
	h.projectID = h.newProject(t)
	return h
}

func (h *harness) newProject(t *testing.T) uuid.UUID {
	t.Helper()
	p, err := h.projects.Create(h.ctx, projects.CreateProjectInput{Name: "GSC " + uuid.NewString()[:8]})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return p.ID
}

// connect stores a gsc connection for account with an access token valid for a day.
func (h *harness) connect(t *testing.T, projectID uuid.UUID, account string) google.Connection {
	t.Helper()
	access, err := config.EncryptSecretWithAAD(testMasterKey, "gsc-access-token", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal access: %v", err)
	}
	refresh, err := config.EncryptSecretWithAAD(testMasterKey, "gsc-refresh-token", []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("seal refresh: %v", err)
	}
	email := accountEmail
	conn, err := h.store.UpsertConnection(h.ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: projectID, Provider: google.ProviderGSC, GoogleAccountID: account,
		AccountEmail: &email, AccessTokenEnc: access, RefreshTokenEnc: refresh,
		TokenExpiresAt: h.clk.Now().Add(24 * time.Hour), GrantedScopes: "webmasters.readonly", Now: h.clk.Now(),
	})
	if err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return conn
}

// connectBound stores a connection for the harness project bound to site.
func (h *harness) connectBound(t *testing.T, site string) google.Connection {
	t.Helper()
	h.connect(t, h.projectID, accountA)
	conn, err := h.store.BindGSCSite(h.ctx, h.projectID, site, "siteOwner", h.clk.Now())
	if err != nil {
		t.Fatalf("bind site: %v", err)
	}
	return conn
}

func (h *harness) conn(t *testing.T) google.Connection {
	t.Helper()
	conn, err := h.store.GetConnection(h.ctx, google.ProviderGSC, h.projectID)
	if err != nil {
		t.Fatalf("get connection: %v", err)
	}
	return conn
}

// saFilter, saGroup and saBody mirror the Search Analytics wire request.
type saFilter struct {
	Dimension  string `json:"dimension"`
	Operator   string `json:"operator"`
	Expression string `json:"expression"`
}

type saGroup struct {
	GroupType string     `json:"groupType"`
	Filters   []saFilter `json:"filters"`
}

type saBody struct {
	StartDate             string    `json:"startDate"`
	EndDate               string    `json:"endDate"`
	Dimensions            []string  `json:"dimensions"`
	Type                  string    `json:"type"`
	DimensionFilterGroups []saGroup `json:"dimensionFilterGroups"`
	RowLimit              int       `json:"rowLimit"`
	StartRow              int       `json:"startRow"`
	DataState             string    `json:"dataState"`
}

// fakeGSC is an inline Search Analytics server that serves a synthetic
// row space of total rows and records every request.
type fakeGSC struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	total int
	// respond, when set, replaces the synthetic row space.
	respond func(body saBody) (int, string)
	bodies  []saBody
	paths   []string
	auth    []string
}

func newFakeGSC(t *testing.T, total int) *fakeGSC {
	t.Helper()
	return newFakeGSCWith(t, total, nil)
}

// newFakeGSCWith serves respond's status and body instead of the row space.
func newFakeGSCWith(t *testing.T, total int, respond func(body saBody) (int, string)) *fakeGSC {
	t.Helper()
	f := &fakeGSC{t: t, total: total, respond: respond}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGSC) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body saBody
	if err := json.Unmarshal(raw, &body); err != nil {
		f.t.Errorf("decode search analytics body %q: %v", raw, err)
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.paths = append(f.paths, r.URL.EscapedPath())
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	respond, total := f.respond, f.total
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if respond != nil {
		status, text := respond(body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, text)
		return
	}
	type row struct {
		Keys        []string `json:"keys"`
		Clicks      int64    `json:"clicks"`
		Impressions int64    `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    *float64 `json:"position,omitempty"`
	}
	rows := []row{}
	for i := body.StartRow; i < total && len(rows) < body.RowLimit; i++ {
		rows = append(rows, row{Keys: []string{fmt.Sprintf("q-%d", i)}, Clicks: 1, Impressions: 100, CTR: 0.01, Position: syntheticPosition(i)})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
}

// syntheticPosition is nil for every seventh row and 1..25 otherwise.
func syntheticPosition(i int) *float64 {
	if i%7 == 0 {
		return nil
	}
	p := float64(i%25) + 1
	return &p
}

func (f *fakeGSC) calls() []saBody {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]saBody(nil), f.bodies...)
}

func (f *fakeGSC) authAt(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.auth) {
		return ""
	}
	return f.auth[i]
}

func (f *fakeGSC) lastPath() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		return ""
	}
	return f.paths[len(f.paths)-1]
}

func requireAPIError(t *testing.T, err error, sentinel error) *google.APIError {
	t.Helper()
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	var apiErr *google.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error %T is not a *google.APIError", err)
	}
	if apiErr.API != searchAPI {
		t.Fatalf("APIError.API = %q, want %q", apiErr.API, searchAPI)
	}
	return apiErr
}

func requireAuthStatus(t *testing.T, conn google.Connection, status string, code *string) {
	t.Helper()
	if conn.AuthStatus != status {
		t.Fatalf("auth_status = %q, want %q", conn.AuthStatus, status)
	}
	switch {
	case code == nil && conn.LastErrorCode != nil:
		t.Fatalf("last_error_code = %q, want NULL", *conn.LastErrorCode)
	case code != nil && (conn.LastErrorCode == nil || *conn.LastErrorCode != *code):
		t.Fatalf("last_error_code = %v, want %q", conn.LastErrorCode, *code)
	}
}

func strPtr(s string) *string { return &s }

func TestQueryPerformance_MetricFilterGoogleRowSpacePagination(t *testing.T) {
	pageFilter := []gsc.Filter{{Dimension: "page", Operator: "contains", Expression: "/blog"}}

	// expectedMatches walks the synthetic row space like the service must.
	expectedMatches := func(startRow, total, limit int, match func(int) bool) []int {
		var idx []int
		for i := startRow; i < total && i < startRow+gsc.MetricFilterFetchSize && len(idx) < limit; i++ {
			if match(i) {
				idx = append(idx, i)
			}
		}
		return idx
	}
	minPos := func(min float64) func(int) bool {
		return func(i int) bool { p := syntheticPosition(i); return p != nil && *p >= min }
	}

	t.Run("MinPosition 11 RowLimit 10 fetches 1000 and pages in Google row space", func(t *testing.T) {
		fake := newFakeGSC(t, 1000)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{Filters: pageFilter, MinPosition: f64(11), RowLimit: 10})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		calls := fake.calls()
		if len(calls) != 1 {
			t.Fatalf("upstream calls = %d, want 1", len(calls))
		}
		got := calls[0]
		if got.RowLimit != 1000 || got.StartRow != 0 {
			t.Fatalf("upstream rowLimit/startRow = %d/%d, want 1000/0", got.RowLimit, got.StartRow)
		}
		if len(got.DimensionFilterGroups) != 1 || got.DimensionFilterGroups[0].GroupType != "and" ||
			len(got.DimensionFilterGroups[0].Filters) != 1 || got.DimensionFilterGroups[0].Filters[0] != (saFilter{"page", "contains", "/blog"}) {
			t.Fatalf("dimensionFilterGroups = %+v", got.DimensionFilterGroups)
		}
		if got.Type != "web" || got.DataState != "all" || got.StartDate != "2026-11-02" || got.EndDate != "2026-11-29" || len(got.Dimensions) != 1 || got.Dimensions[0] != "query" {
			t.Fatalf("upstream body = %+v", got)
		}

		want := expectedMatches(0, 1000, 10, minPos(11))
		if len(res.Rows) != 10 || res.RowCount != 10 {
			t.Fatalf("rows = %d (row_count %d), want 10", len(res.Rows), res.RowCount)
		}
		for i, row := range res.Rows {
			if row.Position == nil || *row.Position < 11 {
				t.Fatalf("row %d position = %v, want >= 11", i, row.Position)
			}
			if row.Dimensions["query"] != fmt.Sprintf("q-%d", want[i]) {
				t.Fatalf("row %d query = %q, want q-%d", i, row.Dimensions["query"], want[i])
			}
		}
		if !res.HasMore || res.NextStartRow == nil || *res.NextStartRow != want[9]+1 {
			t.Fatalf("has_more/next = %v/%v, want true/%d", res.HasMore, res.NextStartRow, want[9]+1)
		}
		if res.SiteURL != domainSite || res.StartDate != "2026-11-02" || res.EndDate != "2026-11-29" || res.Request.RowLimit != 10 {
			t.Fatalf("result header = %+v", res)
		}
	})

	t.Run("next page starts in Google row space", func(t *testing.T) {
		fake := newFakeGSC(t, 2000)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinPosition: f64(11), RowLimit: 10, StartRow: 1000})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		if c := fake.calls()[0]; c.StartRow != 1000 || c.RowLimit != 1000 || len(c.DimensionFilterGroups) != 0 {
			t.Fatalf("upstream = %+v, want startRow 1000, rowLimit 1000, no filter groups", c)
		}
		want := expectedMatches(1000, 2000, 10, minPos(11))
		if res.Rows[0].Dimensions["query"] != fmt.Sprintf("q-%d", want[0]) || *res.NextStartRow != want[9]+1 {
			t.Fatalf("first/next = %q/%d, want q-%d/%d", res.Rows[0].Dimensions["query"], *res.NextStartRow, want[0], want[9]+1)
		}
	})

	t.Run("scanning all 1000 rows without filling the page", func(t *testing.T) {
		fake := newFakeGSC(t, 5000)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinPosition: f64(25), RowLimit: 1000})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		want := expectedMatches(0, 5000, 1000, minPos(25))
		if len(res.Rows) != len(want) || len(want) == 0 || len(want) >= 1000 {
			t.Fatalf("rows = %d, want %d (a partial page)", len(res.Rows), len(want))
		}
		if !res.HasMore || res.NextStartRow == nil || *res.NextStartRow != 1000 {
			t.Fatalf("has_more/next = %v/%v, want true/1000", res.HasMore, res.NextStartRow)
		}
	})

	t.Run("a short upstream page ends pagination", func(t *testing.T) {
		fake := newFakeGSC(t, 40)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinPosition: f64(11), RowLimit: 100})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		if want := expectedMatches(0, 40, 100, minPos(11)); len(res.Rows) != len(want) {
			t.Fatalf("rows = %d, want %d", len(res.Rows), len(want))
		}
		if res.HasMore || res.NextStartRow != nil {
			t.Fatalf("has_more/next = %v/%v, want false/nil", res.HasMore, res.NextStartRow)
		}
	})

	t.Run("a filled page with no further match in a short upstream page ends pagination", func(t *testing.T) {
		fake := newFakeGSC(t, 40)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		all := expectedMatches(0, 40, 1000, minPos(11))
		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinPosition: f64(11), RowLimit: len(all)})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		if len(res.Rows) != len(all) || res.HasMore || res.NextStartRow != nil {
			t.Fatalf("rows/has_more/next = %d/%v/%v, want %d/false/nil", len(res.Rows), res.HasMore, res.NextStartRow, len(all))
		}
	})

	t.Run("a nil position never matches position bounds", func(t *testing.T) {
		fake := newFakeGSC(t, 1000)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MaxPosition: f64(25), RowLimit: 1000})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		nonNil := 0
		for i := 0; i < 1000; i++ {
			if syntheticPosition(i) != nil {
				nonNil++
			}
		}
		if len(res.Rows) != nonNil {
			t.Fatalf("rows = %d, want %d (every non-nil position)", len(res.Rows), nonNil)
		}
		for _, row := range res.Rows {
			if row.Position == nil {
				t.Fatal("a nil-position row matched MaxPosition")
			}
		}
	})

	t.Run("an impressions-only filter keeps nil positions", func(t *testing.T) {
		fake := newFakeGSC(t, 1000)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinImpressions: i64(100), RowLimit: 10})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		if fake.calls()[0].RowLimit != 1000 {
			t.Fatalf("upstream rowLimit = %d, want 1000", fake.calls()[0].RowLimit)
		}
		if len(res.Rows) != 10 || res.Rows[0].Position != nil || res.Rows[0].Dimensions["query"] != "q-0" {
			t.Fatalf("rows = %+v, want q-0 (nil position) first of 10", res.Rows)
		}
		if !res.HasMore || *res.NextStartRow != 10 {
			t.Fatalf("has_more/next = %v/%v, want true/10", res.HasMore, res.NextStartRow)
		}
	})

	t.Run("plain queries probe rowLimit+1 for has_more", func(t *testing.T) {
		fake := newFakeGSC(t, 1000)
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{RowLimit: 10, StartRow: 20})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		if c := fake.calls()[0]; c.RowLimit != 11 || c.StartRow != 20 {
			t.Fatalf("upstream rowLimit/startRow = %d/%d, want 11/20", c.RowLimit, c.StartRow)
		}
		if len(res.Rows) != 10 || !res.HasMore || res.NextStartRow == nil || *res.NextStartRow != 30 {
			t.Fatalf("rows/has_more/next = %d/%v/%v, want 10/true/30", len(res.Rows), res.HasMore, res.NextStartRow)
		}

		short := newFakeGSC(t, 5)
		h2 := newHarness(t, short.srv.URL, nil)
		h2.connectBound(t, domainSite)
		res, err = h2.svc.QueryPerformance(h2.ctx, h2.projectID, gsc.PerformanceRequest{RowLimit: 10})
		if err != nil {
			t.Fatalf("QueryPerformance: %v", err)
		}
		if len(res.Rows) != 5 || res.HasMore || res.NextStartRow != nil {
			t.Fatalf("rows/has_more/next = %d/%v/%v, want 5/false/nil", len(res.Rows), res.HasMore, res.NextStartRow)
		}
	})
}

func TestGSCClient_SiteURLPathEscaping(t *testing.T) {
	fake := newFakeGSC(t, 3)
	h := newHarness(t, fake.srv.URL, nil)
	h.connectBound(t, prefixSite)

	if _, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{}); err != nil {
		t.Fatalf("QueryPerformance: %v", err)
	}
	if got, want := fake.lastPath(), "/webmasters/v3/sites/https:%2F%2Fwww.example.com%2F/searchAnalytics/query"; got != want {
		t.Fatalf("EscapedPath = %q, want %q", got, want)
	}
	if got := fake.authAt(0); got != "Bearer gsc-access-token" {
		t.Fatalf("Authorization = %q, want the minted bearer token", got)
	}
}

func TestSites_ListBindVerbatimAndErrors(t *testing.T) {
	srv := dummyvendor.New(t)
	h := newHarness(t, srv.URL(), nil)
	h.connect(t, h.projectID, accountA)
	sitesCalls := func() int {
		n := 0
		for _, c := range srv.Calls() {
			if c.Path == "/webmasters/v3/sites" {
				n++
			}
		}
		return n
	}
	enqueueSites := func() { srv.Enqueue(dummyvendor.Load(t, gscVendor, "sites-list-200")) }

	enqueueSites()
	res, err := h.svc.ListSites(h.ctx, h.projectID, false)
	if err != nil {
		t.Fatalf("ListSites: %v", err)
	}
	if res.Cached || len(res.Sites) != 3 || res.SelectedSiteURL != nil {
		t.Fatalf("first list = %+v, want 3 uncached sites and no selection", res)
	}
	if res.Sites[0] != (gsc.Site{SiteURL: domainSite, PermissionLevel: "siteOwner"}) ||
		res.Sites[1] != (gsc.Site{SiteURL: prefixSite, PermissionLevel: "siteFullUser"}) ||
		res.Sites[2] != (gsc.Site{SiteURL: "https://unverified.example.com/", PermissionLevel: "siteUnverifiedUser"}) {
		t.Fatalf("sites = %+v", res.Sites)
	}

	h.clk.Advance(14 * time.Minute)
	res, err = h.svc.ListSites(h.ctx, h.projectID, false)
	if err != nil || !res.Cached || len(res.Sites) != 3 || sitesCalls() != 1 {
		t.Fatalf("cached list = %+v, %v, calls %d; want cached with zero upstream calls", res, err, sitesCalls())
	}

	h.clk.Advance(2 * time.Minute)
	enqueueSites()
	res, err = h.svc.ListSites(h.ctx, h.projectID, false)
	if err != nil || res.Cached || sitesCalls() != 2 {
		t.Fatalf("list after 16m = cached %v, %v, calls %d; want a fresh fetch", res.Cached, err, sitesCalls())
	}

	enqueueSites()
	res, err = h.svc.ListSites(h.ctx, h.projectID, true)
	if err != nil || res.Cached || sitesCalls() != 3 {
		t.Fatalf("refresh list = cached %v, %v, calls %d; want a bypass", res.Cached, err, sitesCalls())
	}

	// Bind always fetches a fresh list, even with a warm cache.
	enqueueSites()
	bound, err := h.svc.BindSite(h.ctx, h.projectID, domainSite)
	if err != nil {
		t.Fatalf("BindSite(domain): %v", err)
	}
	if sitesCalls() != 4 {
		t.Fatalf("sites calls after bind = %d, want 4", sitesCalls())
	}
	if bound.SiteURL != domainSite || bound.PermissionLevel != "siteOwner" || bound.AccountEmail == nil || *bound.AccountEmail != accountEmail {
		t.Fatalf("bound = %+v", bound)
	}
	if got := h.conn(t); got.SiteURL == nil || *got.SiteURL != domainSite || got.PermissionLevel == nil || *got.PermissionLevel != "siteOwner" {
		t.Fatalf("stored binding = %v/%v", got.SiteURL, got.PermissionLevel)
	}
	raw, _ := json.Marshal(bound)
	if string(raw) != `{"site_url":"sc-domain:example.com","permission_level":"siteOwner","account_email":"owner@example.com"}` {
		t.Fatalf("BoundSite JSON = %s", raw)
	}

	// The bind dropped the gsc_sites entry, so the next list is fresh and marks the selection.
	enqueueSites()
	res, err = h.svc.ListSites(h.ctx, h.projectID, false)
	if err != nil || res.Cached {
		t.Fatalf("list after bind = %+v, %v; want a fresh list", res, err)
	}
	if res.SelectedSiteURL == nil || *res.SelectedSiteURL != domainSite || !res.Sites[0].IsSelected || res.Sites[1].IsSelected || res.Sites[2].IsSelected {
		t.Fatalf("selection = %v / %+v", res.SelectedSiteURL, res.Sites)
	}

	// The URL-prefix form is stored byte-for-byte, trailing slash included.
	enqueueSites()
	if bound, err = h.svc.BindSite(h.ctx, h.projectID, prefixSite); err != nil || bound.SiteURL != prefixSite || bound.PermissionLevel != "siteFullUser" {
		t.Fatalf("BindSite(prefix) = %+v, %v", bound, err)
	}
	if got := h.conn(t); *got.SiteURL != prefixSite {
		t.Fatalf("stored site = %q, want %q", *got.SiteURL, prefixSite)
	}
	before := h.conn(t)

	enqueueSites()
	if _, err := h.svc.BindSite(h.ctx, h.projectID, "https://www.example.com"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unlisted (no trailing slash) bind error = %v, want ErrNotFound", err)
	}
	enqueueSites()
	if _, err := h.svc.BindSite(h.ctx, h.projectID, "https://unverified.example.com/"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("unverified bind error = %v, want ErrForbidden", err)
	}
	callsBefore := sitesCalls()
	if _, err := h.svc.BindSite(h.ctx, h.projectID, domainSite, gsc.WithExpectedAccountID("other")); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("mismatched account bind error = %v, want ErrValidation", err)
	}
	if sitesCalls() != callsBefore {
		t.Fatal("a mismatched account id must not reach upstream")
	}
	if _, err := h.svc.BindSite(h.ctx, h.projectID, "  "); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("blank bind error = %v, want ErrValidation", err)
	}
	after := h.conn(t)
	if *after.SiteURL != prefixSite || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("failed binds mutated the row: site %q updated_at %v -> %v", *after.SiteURL, before.UpdatedAt, after.UpdatedAt)
	}

	enqueueSites()
	if bound, err = h.svc.BindSite(h.ctx, h.projectID, domainSite, gsc.WithExpectedAccountID(accountA)); err != nil || bound.SiteURL != domainSite {
		t.Fatalf("matching account bind = %+v, %v", bound, err)
	}

	other := h.newProject(t)
	if _, err := h.svc.ListSites(h.ctx, other, false); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("unconnected list error = %v, want ErrNotConnected", err)
	}
	if _, err := h.svc.BindSite(h.ctx, other, domainSite); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("unconnected bind error = %v, want ErrNotConnected", err)
	}
}

func TestQueryPerformance_ErrorTaxonomyAndAuthStatus(t *testing.T) {
	setup := func(t *testing.T, cassettes ...string) (*harness, *dummyvendor.Server) {
		t.Helper()
		srv := dummyvendor.New(t)
		for _, name := range cassettes {
			srv.Enqueue(dummyvendor.Load(t, gscVendor, name))
		}
		h := newHarness(t, srv.URL(), nil)
		h.connectBound(t, domainSite)
		return h, srv
	}

	t.Run("401 requires reconnect and marks the row", func(t *testing.T) {
		h, srv := setup(t, "search-analytics-unauthorized-401")
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		apiErr := requireAPIError(t, err, domain.ErrRequiresReconnect)
		if apiErr.Reason != google.ReasonInvalidAccessToken {
			t.Fatalf("Reason = %q, want %q", apiErr.Reason, google.ReasonInvalidAccessToken)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInvalidAccessToken))

		if _, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{}); !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Fatalf("second call error = %v, want ErrRequiresReconnect", err)
		}
		if n := len(srv.Calls()); n != 1 {
			t.Fatalf("upstream calls = %d, want 1 (a reconnect row is never retried upstream)", n)
		}
	})

	t.Run("scope insufficient requires reconnect", func(t *testing.T) {
		h, _ := setup(t, "search-analytics-scope-insufficient-403")
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		if apiErr := requireAPIError(t, err, domain.ErrRequiresReconnect); apiErr.Reason != google.ReasonInsufficientScope {
			t.Fatalf("Reason = %q, want %q", apiErr.Reason, google.ReasonInsufficientScope)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInsufficientScope))
	})

	t.Run("service disabled marks api_disabled and a later 200 resets it", func(t *testing.T) {
		h, _ := setup(t, "search-analytics-service-disabled-403", "search-analytics-query-200")
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		requireAPIError(t, err, domain.ErrAPIDisabled)
		requireAuthStatus(t, h.conn(t), google.AuthStatusAPIDisabled, strPtr(google.ReasonServiceDisabled))

		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		if err != nil || len(res.Rows) != 3 {
			t.Fatalf("recovery query = %d rows, %v", len(res.Rows), err)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})

	t.Run("forbidden is site inaccessible and leaves the status alone", func(t *testing.T) {
		h, _ := setup(t, "search-analytics-forbidden-403")
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		requireAPIError(t, err, domain.ErrSiteInaccessible)
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})

	t.Run("quota carries Retry-After 120", func(t *testing.T) {
		h, _ := setup(t, "search-analytics-quota-429")
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		if apiErr := requireAPIError(t, err, domain.ErrQuotaExhausted); apiErr.RetryAfterSeconds != 120 {
			t.Fatalf("RetryAfterSeconds = %d, want 120", apiErr.RetryAfterSeconds)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})

	t.Run("malformed rows are a malformed response", func(t *testing.T) {
		h, _ := setup(t, "search-analytics-malformed-200")
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		requireAPIError(t, err, domain.ErrMalformedResponse)
	})

	t.Run("a timeout is transient and names the API", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.EnqueueFault(http.MethodPost, "/webmasters/v3/sites/sc-domain:example.com/searchAnalytics/query", dummyvendor.FaultHang)
		h := newHarness(t, srv.URL(), func(o *gsc.ServiceOptions) { o.Endpoints.Timeout = 200 * time.Millisecond })
		h.connectBound(t, domainSite)
		_, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		if apiErr := requireAPIError(t, err, domain.ErrTransientUpstream); !apiErr.Timeout {
			t.Fatalf("Timeout = false, want true")
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})

	t.Run("no connection row is not connected", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, srv.URL(), nil)
		if _, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{}); !errors.Is(err, domain.ErrNotConnected) {
			t.Fatalf("error = %v, want ErrNotConnected", err)
		}
	})

	t.Run("no bound site is property not selected", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, srv.URL(), nil)
		h.connect(t, h.projectID, accountA)
		if _, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{}); !errors.Is(err, domain.ErrPropertyNotSelected) {
			t.Fatalf("error = %v, want ErrPropertyNotSelected", err)
		}
		if n := len(srv.Calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})

	t.Run("an invalid request is rejected before any upstream call", func(t *testing.T) {
		h, srv := setup(t)
		if _, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{RowLimit: gsc.HardRowLimit + 1}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("error = %v, want ErrValidation", err)
		}
		if _, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{StartDate: "2025-01-01", EndDate: "2025-02-01"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("pre-floor window error = %v, want ErrValidation", err)
		}
		if n := len(srv.Calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})
}

func TestQueryPerformance_MalformedBodiesAndPositionSuppression(t *testing.T) {
	cases := []struct {
		name string
		req  gsc.PerformanceRequest
		body string
	}{
		{"not JSON", gsc.PerformanceRequest{}, `<html>oops</html>`},
		{"rows not an array", gsc.PerformanceRequest{}, `{"rows":{"keys":["a"]}}`},
		{"keys shorter than dimensions", gsc.PerformanceRequest{Dimensions: []string{"query", "page"}}, `{"rows":[{"keys":["a"],"clicks":1,"impressions":2,"ctr":0.5,"position":3}]}`},
		{"keys longer than dimensions", gsc.PerformanceRequest{}, `{"rows":[{"keys":["a","b"],"clicks":1,"impressions":2,"ctr":0.5,"position":3}]}`},
		{"negative impressions", gsc.PerformanceRequest{}, `{"rows":[{"keys":["a"],"clicks":1,"impressions":-2,"ctr":0.5,"position":3}]}`},
		{"negative ctr", gsc.PerformanceRequest{}, `{"rows":[{"keys":["a"],"clicks":1,"impressions":2,"ctr":-0.5,"position":3}]}`},
		{"negative position", gsc.PerformanceRequest{}, `{"rows":[{"keys":["a"],"clicks":1,"impressions":2,"ctr":0.5,"position":-3}]}`},
		{"out of range number", gsc.PerformanceRequest{}, `{"rows":[{"keys":["a"],"clicks":1e400,"impressions":2,"ctr":0.5,"position":3}]}`},
		{"string count", gsc.PerformanceRequest{}, `{"rows":[{"keys":["a"],"clicks":"1","impressions":2,"ctr":0.5,"position":3}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, c.body })
			h := newHarness(t, fake.srv.URL, nil)
			h.connectBound(t, domainSite)
			_, err := h.svc.QueryPerformance(h.ctx, h.projectID, c.req)
			requireAPIError(t, err, domain.ErrMalformedResponse)
		})
	}

	t.Run("empty property answers zero rows", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, `{"responseAggregationType":"auto"}` })
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{})
		if err != nil || res.RowCount != 0 || res.Rows == nil || res.HasMore {
			t.Fatalf("empty result = %+v, %v; want zero non-nil rows", res, err)
		}
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), `"rows":[]`) || !strings.Contains(string(raw), `"next_start_row":null`) {
			t.Fatalf("empty result JSON = %s", raw)
		}
	})

	t.Run("discover and googleNews never carry a position", func(t *testing.T) {
		for _, typ := range []string{"discover", "googleNews"} {
			fake := newFakeGSCWith(t, 0, func(saBody) (int, string) {
				return http.StatusOK, `{"rows":[{"keys":["https://www.example.com/a"],"clicks":3,"impressions":40,"ctr":0.075,"position":2.5}]}`
			})
			h := newHarness(t, fake.srv.URL, nil)
			h.connectBound(t, domainSite)
			res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{Type: typ, Dimensions: []string{"page"}})
			if err != nil || len(res.Rows) != 1 || res.Rows[0].Position != nil {
				t.Fatalf("%s rows = %+v, %v; want one row with a nil position", typ, res.Rows, err)
			}
			if got := fake.calls()[0].Type; got != typ {
				t.Fatalf("upstream type = %q, want %q", got, typ)
			}
		}
	})

	t.Run("news keeps queries and positions", func(t *testing.T) {
		fake := newFakeGSCWith(t, 0, func(saBody) (int, string) {
			return http.StatusOK, `{"rows":[{"keys":["b2b saas news"],"clicks":3,"impressions":40,"ctr":0.075,"position":2.5}]}`
		})
		h := newHarness(t, fake.srv.URL, nil)
		h.connectBound(t, domainSite)
		res, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{Type: "news"})
		if err != nil || len(res.Rows) != 1 || res.Rows[0].Position == nil || *res.Rows[0].Position != 2.5 || res.Rows[0].Dimensions["query"] != "b2b saas news" {
			t.Fatalf("news rows = %+v, %v", res.Rows, err)
		}
	})
}

func TestPerformanceRow_FlatJSON(t *testing.T) {
	row := gsc.PerformanceRow{
		Dimensions: map[string]string{"query": "b2b saas seo", "page": "https://www.example.com/"},
		Clicks:     3, Impressions: 40, CTR: 0.075,
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"page":"https://www.example.com/","query":"b2b saas seo","clicks":3,"impressions":40,"ctr":0.075,"position":null}`; string(raw) != want {
		t.Fatalf("JSON = %s, want %s", raw, want)
	}
	row.Position = f64(4.25)
	raw, _ = json.Marshal(row)
	var back gsc.PerformanceRow
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	if back.Dimensions["query"] != "b2b saas seo" || back.Dimensions["page"] != "https://www.example.com/" || len(back.Dimensions) != 2 ||
		back.Clicks != 3 || back.Impressions != 40 || back.CTR != 0.075 || back.Position == nil || *back.Position != 4.25 {
		t.Fatalf("round trip = %+v", back)
	}
}

func TestGSCCache_VersionedKeysAndRefresh(t *testing.T) {
	fake := newFakeGSC(t, 50)
	h := newHarness(t, fake.srv.URL, nil)
	conn := h.connectBound(t, domainSite)
	req := gsc.PerformanceRequest{RowLimit: 10}

	res, err := h.svc.QueryPerformance(h.ctx, h.projectID, req)
	if err != nil || res.Cached || len(fake.calls()) != 1 {
		t.Fatalf("first query = cached %v, %v, calls %d", res.Cached, err, len(fake.calls()))
	}

	canonical, err := json.Marshal(gsc.PerformanceRequest{
		Type: "web", StartDate: "2026-11-02", EndDate: "2026-11-29", Dimensions: []string{"query"}, RowLimit: 11, DataState: "all",
	})
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("v1:project:%s:conn:%s:v:%d:site:%s:req:%s", h.projectID, conn.ID, conn.UpdatedAt.UTC().UnixNano(), domainSite, canonical)
	if strings.Contains(key, "refresh") {
		t.Fatalf("key %q carries the refresh flag", key)
	}
	if _, err := os.Stat(h.cache.PathFor(gsc.NamespaceAnalytics, key)); err != nil {
		t.Fatalf("no gsc_analytics entry under %q: %v", key, err)
	}
	if gsc.NamespaceAnalytics != "gsc_analytics" || gsc.NamespaceInspect != "gsc_inspect" || gsc.NamespaceSeeds != "gsc_seeds" || gsc.CacheSchemaVersion != 1 {
		t.Fatal("cache namespace constants drifted")
	}

	again, err := h.svc.QueryPerformance(h.ctx, h.projectID, req)
	if err != nil || !again.Cached || len(fake.calls()) != 1 {
		t.Fatalf("second query = cached %v, %v, calls %d; want a hit", again.Cached, err, len(fake.calls()))
	}
	if len(again.Rows) != len(res.Rows) || again.Rows[1].Dimensions["query"] != res.Rows[1].Dimensions["query"] || again.HasMore != res.HasMore || *again.NextStartRow != *res.NextStartRow {
		t.Fatalf("cached result differs: %+v vs %+v", again, res)
	}

	refreshed, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{RowLimit: 10, Refresh: true})
	if err != nil || refreshed.Cached || len(fake.calls()) != 2 {
		t.Fatalf("refresh query = cached %v, %v, calls %d; want a bypass", refreshed.Cached, err, len(fake.calls()))
	}

	// Metric filters run after the fetch, so they share the upstream page.
	if r, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinPosition: f64(11), RowLimit: 10}); err != nil || r.Cached || len(fake.calls()) != 3 {
		t.Fatalf("first metric query = cached %v, %v, calls %d", r.Cached, err, len(fake.calls()))
	}
	if r, err := h.svc.QueryPerformance(h.ctx, h.projectID, gsc.PerformanceRequest{MinPosition: f64(15), RowLimit: 5}); err != nil || !r.Cached || len(fake.calls()) != 3 {
		t.Fatalf("second metric query = cached %v, %v, calls %d; want a hit on the shared page", r.Cached, err, len(fake.calls()))
	}

	// A rebind bumps updated_at, which versions every key.
	rebound, err := h.google.BindGSCSite(h.ctx, h.projectID, domainSite, "siteOwner")
	if err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if rebound.UpdatedAt.Equal(conn.UpdatedAt) {
		t.Fatal("rebind did not bump updated_at")
	}
	if r, err := h.svc.QueryPerformance(h.ctx, h.projectID, req); err != nil || r.Cached || len(fake.calls()) != 4 {
		t.Fatalf("query after rebind = cached %v, %v, calls %d; want a miss", r.Cached, err, len(fake.calls()))
	}

	// Entries expire after one hour.
	h.clk.Advance(61 * time.Minute)
	if r, err := h.svc.QueryPerformance(h.ctx, h.projectID, req); err != nil || r.Cached || len(fake.calls()) != 5 {
		t.Fatalf("query after 61m = cached %v, %v, calls %d; want a miss", r.Cached, err, len(fake.calls()))
	}
}

func TestGetConnectionSummary_ConnectedAndUnconnected(t *testing.T) {
	srv := dummyvendor.New(t)
	h := newHarness(t, srv.URL(), nil)

	sum, err := h.svc.GetConnectionSummary(h.ctx, h.projectID)
	if err != nil || sum.Connected {
		t.Fatalf("unconnected summary = %+v, %v; want Connected false and nil error", sum, err)
	}

	conn := h.connectBound(t, prefixSite)
	sum, err = h.svc.GetConnectionSummary(h.ctx, h.projectID)
	if err != nil {
		t.Fatalf("GetConnectionSummary: %v", err)
	}
	if !sum.Connected || sum.ConnectionID != conn.ID || !sum.UpdatedAt.Equal(conn.UpdatedAt) || sum.AuthStatus != google.AuthStatusActive ||
		sum.SiteURL == nil || *sum.SiteURL != prefixSite || sum.AccountEmail == nil || *sum.AccountEmail != accountEmail ||
		sum.PermissionLevel == nil || *sum.PermissionLevel != "siteOwner" || sum.LastErrorCode != nil {
		t.Fatalf("summary = %+v", sum)
	}
	if n := len(srv.Calls()); n != 0 {
		t.Fatalf("upstream calls = %d, want 0", n)
	}
}
