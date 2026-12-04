package ga4_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

const testAccount = "998877665544"

// fakeRepo is an in-memory ga4.ConnectionRepository over at most one
// ga4_connections row. A nil conn means no row.
type fakeRepo struct {
	mu        sync.Mutex
	conn      *google.Connection
	getCalls  int
	bindCalls int
	binds     []google.GA4PropertyBinding
	// domain is the project's projects.domain; nil is a NULL domain.
	domain      *string
	domainCalls int
}

var _ ga4.ConnectionRepository = (*fakeRepo)(nil)

func (r *fakeRepo) GetConnection(_ context.Context, provider string, projectID uuid.UUID) (google.Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getCalls++
	if provider != google.ProviderGA4 {
		return google.Connection{}, errors.New("fakeRepo: unexpected provider " + provider)
	}
	if r.conn == nil || r.conn.ProjectID != projectID {
		return google.Connection{}, domain.ErrNotFound
	}
	return *r.conn, nil
}

func (r *fakeRepo) BindGA4Property(_ context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bindCalls++
	r.binds = append(r.binds, in)
	if r.conn == nil || r.conn.ProjectID != projectID {
		return google.Connection{}, domain.ErrNotFound
	}
	id, name, tz, cur := in.PropertyID, in.DisplayName, in.TimeZone, in.CurrencyCode
	r.conn.PropertyID, r.conn.PropertyDisplayName, r.conn.PropertyTimeZone, r.conn.PropertyCurrencyCode = &id, &name, &tz, &cur
	// Mirror the google.ConnectionStore contract: a bind bumps updated_at to
	// max(now, previous + 1 microsecond), so it advances even under a frozen clock.
	next := in.Now.UTC()
	if floor := r.conn.UpdatedAt.Add(time.Microsecond); next.Before(floor) {
		next = floor
	}
	r.conn.UpdatedAt = next
	return *r.conn, nil
}

func (r *fakeRepo) GetProjectDomain(_ context.Context, projectID uuid.UUID) (*string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.domainCalls++
	if r.conn == nil || r.conn.ProjectID != projectID {
		return nil, domain.ErrNotFound
	}
	if r.domain == nil {
		return nil, nil
	}
	d := *r.domain
	return &d, nil
}

func (r *fakeRepo) setProperty(id *string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.conn.PropertyID = id
}

func (r *fakeRepo) counts() (gets, binds int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getCalls, r.bindCalls
}

// fakeProjects resolves one project and honors includeArchived like
// projects.Service: an archived project is ErrNotFound unless included.
type fakeProjects struct {
	mu       sync.Mutex
	id       uuid.UUID
	archived bool
	calls    []bool
}

func (p *fakeProjects) Get(_ context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, includeArchived)
	if id != p.id || (p.archived && !includeArchived) {
		return projects.Project{}, domain.ErrNotFound
	}
	return projects.Project{ID: id}, nil
}

type svcHarness struct {
	ctx       context.Context
	srv       *dummyvendor.Server
	access    *fakeAccess
	repo      *fakeRepo
	projects  *fakeProjects
	cache     *filecache.Store
	clk       *fakeclock.Clock
	svc       *ga4.Service
	projectID uuid.UUID
}

// newSvcHarness wires a Service over a GA4 row for testAccount, bound to
// boundProperty unless it is empty.
func newSvcHarness(t *testing.T, boundProperty string) *svcHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	clk := fakeclock.New(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC))
	srv := dummyvendor.New(t)
	pid := uuid.New()
	email := "owner@example.com"
	conn := &google.Connection{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGA4, GoogleAccountID: testAccount,
		AccountEmail: &email, AuthStatus: google.AuthStatusActive, UpdatedAt: clk.Now().Add(-time.Hour),
	}
	if boundProperty != "" {
		id, name, tz, cur := boundProperty, "Bound Site", "Europe/Berlin", "EUR"
		conn.PropertyID, conn.PropertyDisplayName, conn.PropertyTimeZone, conn.PropertyCurrencyCode = &id, &name, &tz, &cur
	}
	h := &svcHarness{
		ctx:       ctx,
		srv:       srv,
		access:    &fakeAccess{},
		repo:      &fakeRepo{conn: conn},
		projects:  &fakeProjects{id: pid},
		cache:     filecache.New(t.TempDir(), filecache.WithClock(clk.Now)),
		clk:       clk,
		projectID: pid,
	}
	h.svc = ga4.NewService(ga4.ServiceOptions{
		Repo:     h.repo,
		Google:   h.access,
		Projects: h.projects,
		HTTP:     netguard.NewTestClientAllowLoopback(),
		Cache:    h.cache,
		Endpoints: ga4.Endpoints{
			AdminV1Beta:  srv.URL() + "/v1beta",
			AdminV1Alpha: srv.URL() + "/v1alpha",
			Data:         srv.URL() + "/v1beta",
		},
		Now:             clk.Now,
		UpstreamTimeout: 5 * time.Second,
	})
	return h
}

func (h *svcHarness) propertiesKey() string {
	return google.GA4PropertiesCacheKey(h.projectID, testAccount)
}

// summary is one propertySummaries entry of an accountSummaries page.
type summary struct{ account, property, name string }

// summariesPage builds an accountSummaries page cassette. A non-empty next
// sets nextPageToken.
func summariesPage(next string, items ...summary) dummyvendor.Cassette {
	type propSummary struct {
		Property    string `json:"property"`
		DisplayName string `json:"displayName"`
	}
	type accountSummary struct {
		DisplayName       string        `json:"displayName"`
		PropertySummaries []propSummary `json:"propertySummaries"`
	}
	var accounts []accountSummary
	for _, it := range items {
		if len(accounts) == 0 || accounts[len(accounts)-1].DisplayName != it.account {
			accounts = append(accounts, accountSummary{DisplayName: it.account})
		}
		last := &accounts[len(accounts)-1]
		last.PropertySummaries = append(last.PropertySummaries, propSummary{Property: it.property, DisplayName: it.name})
	}
	body := map[string]any{"accountSummaries": accounts}
	if next != "" {
		body["nextPageToken"] = next
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return adminCassette("accountSummaries", http.StatusOK, string(raw), "pageSize")
}

// adminCassette builds an inline Admin v1beta GET cassette for path.
func adminCassette(path string, status int, body string, query ...string) dummyvendor.Cassette {
	return dummyvendor.Cassette{
		Vendor:     ga4Vendor,
		Name:       "inline-" + path + "-" + strconv.Itoa(status),
		Provenance: "inline test response; synthetic",
		Request: dummyvendor.RequestSpec{
			Method:  http.MethodGet,
			Path:    "/v1beta/" + path,
			Query:   query,
			Headers: map[string]string{"Authorization": "Bearer " + testAccessToken},
		},
		Response: dummyvendor.ResponseSpec{Status: status, Body: json.RawMessage(body)},
	}
}

// propertyCassette answers GET /v1beta/{propertyID} with the given fields.
func propertyCassette(propertyID, displayName, timeZone, currency string) dummyvendor.Cassette {
	raw, err := json.Marshal(map[string]string{
		"name": propertyID, "displayName": displayName, "timeZone": timeZone, "currencyCode": currency,
	})
	if err != nil {
		panic(err)
	}
	return adminCassette(propertyID, http.StatusOK, string(raw))
}

func requireErrIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func (h *svcHarness) requireCalls(t *testing.T, want int) []dummyvendor.Call {
	t.Helper()
	calls := h.srv.Calls()
	if len(calls) != want {
		t.Fatalf("upstream calls = %d, want %d", len(calls), want)
	}
	return calls
}

func (h *svcHarness) cachedKeys(t *testing.T, keys map[string]string) map[string]bool {
	t.Helper()
	out := make(map[string]bool, len(keys))
	for key, namespace := range keys {
		var v any
		hit, err := h.cache.Get(namespace, key, ga4.CacheSchemaVersion, &v)
		if err != nil {
			t.Fatalf("cache get %s: %v", key, err)
		}
		out[key] = hit
	}
	return out
}

func TestListProperties_PaginationSelectionAndCache(t *testing.T) {
	t.Run("two pages, selection, cache and refresh", func(t *testing.T) {
		h := newSvcHarness(t, "properties/2")
		h.srv.Enqueue(summariesPage("tok-2",
			summary{"Acme Analytics", "properties/1", "Acme Marketing"},
			summary{"Acme Analytics", "properties/2", "Acme Docs"}))
		h.srv.Enqueue(summariesPage("", summary{"Acme Agency", "properties/3", "Client App"}))

		got, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		if err != nil {
			t.Fatalf("ListProperties: %v", err)
		}
		want := []ga4.Property{
			{PropertyID: "properties/1", DisplayName: "Acme Marketing", AccountDisplayName: "Acme Analytics"},
			{PropertyID: "properties/2", DisplayName: "Acme Docs", AccountDisplayName: "Acme Analytics", IsSelected: true},
			{PropertyID: "properties/3", DisplayName: "Client App", AccountDisplayName: "Acme Agency"},
		}
		if got.Cached || fmt.Sprint(got.Properties) != fmt.Sprint(want) {
			t.Fatalf("ListProperties = %+v, want uncached %+v", got, want)
		}
		calls := h.requireCalls(t, 2)
		for i, wantToken := range []string{"", "tok-2"} {
			q, _ := url.ParseQuery(calls[i].RawQuery)
			if q.Get("pageSize") != "200" || q.Get("pageToken") != wantToken || q.Has("pageToken") != (wantToken != "") {
				t.Fatalf("call %d query = %q, want pageSize=200 pageToken=%q", i, calls[i].RawQuery, wantToken)
			}
		}

		// The cache holds the raw list; is_selected is computed per read.
		var raw []ga4.Property
		if hit, err := h.cache.Get(google.GA4PropertiesCacheNamespace, h.propertiesKey(), ga4.CacheSchemaVersion, &raw); err != nil || !hit {
			t.Fatalf("ga4_properties entry: hit=%v err=%v", hit, err)
		}
		for _, p := range raw {
			if p.IsSelected {
				t.Fatalf("cached entry carries is_selected: %+v", raw)
			}
		}

		again, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		if err != nil || !again.Cached || fmt.Sprint(again.Properties) != fmt.Sprint(want) {
			t.Fatalf("repeat = %+v, %v; want cached %+v", again, err, want)
		}
		h.requireCalls(t, 2)

		third := "properties/3"
		h.repo.setProperty(&third)
		moved, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		if err != nil || !moved.Cached || moved.Properties[1].IsSelected || !moved.Properties[2].IsSelected {
			t.Fatalf("after rebind = %+v, %v; want properties/3 selected from cache", moved, err)
		}

		h.srv.Enqueue(summariesPage("", summary{"Acme Analytics", "properties/1", "Acme Marketing"}))
		fresh, err := h.svc.ListProperties(h.ctx, h.projectID, true)
		if err != nil || fresh.Cached || len(fresh.Properties) != 1 {
			t.Fatalf("refresh = %+v, %v; want one uncached property", fresh, err)
		}
		h.requireCalls(t, 3)
	})

	t.Run("an empty account list is an empty non-nil slice", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(summariesPage(""))
		got, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		if err != nil || got.Properties == nil || len(got.Properties) != 0 {
			t.Fatalf("ListProperties = %#v, %v; want an empty non-nil list", got, err)
		}
		if raw, _ := json.Marshal(got); string(raw) != `{"properties":[],"cached":false}` {
			t.Fatalf("JSON = %s", raw)
		}
	})

	t.Run("101 pages are malformed after exactly 100 calls", func(t *testing.T) {
		h := newSvcHarness(t, "")
		for i := 0; i <= ga4.MaxAdminPages; i++ {
			h.srv.Enqueue(summariesPage("tok-"+strconv.Itoa(i+1), summary{"Acme", "properties/" + strconv.Itoa(i+1), "Site"}))
		}
		_, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrMalformedResponse)
		h.requireCalls(t, ga4.MaxAdminPages)
		if hit := h.cachedKeys(t, map[string]string{h.propertiesKey(): google.GA4PropertiesCacheNamespace}); hit[h.propertiesKey()] {
			t.Fatal("a failed listing was cached")
		}
	})

	t.Run("a repeated page token is malformed", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(summariesPage("tok-a", summary{"Acme", "properties/1", "Site"}))
		h.srv.Enqueue(summariesPage("tok-a", summary{"Acme", "properties/2", "Site"}))
		_, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrMalformedResponse)
		h.requireCalls(t, 2)
	})

	t.Run("a summary with an invalid property name is malformed", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(summariesPage("", summary{"Acme", "properties/x1", "Site"}))
		_, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrMalformedResponse)
	})

	t.Run("no row is not connected with zero calls", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.repo.conn = nil
		_, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrNotConnected)
		h.requireCalls(t, 0)
		if h.access.tokenCalls != 0 {
			t.Fatalf("token calls = %d, want 0", h.access.tokenCalls)
		}
	})

	t.Run("an archived project is not found before the port is read", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.projects.archived = true
		_, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrNotFound)
		if gets, _ := h.repo.counts(); gets != 0 {
			t.Fatalf("repo reads = %d, want 0", gets)
		}
		if len(h.projects.calls) != 1 || h.projects.calls[0] {
			t.Fatalf("project lookups = %v, want one with includeArchived=false", h.projects.calls)
		}
		h.requireCalls(t, 0)
	})
}

// TestGA4Service_ReachedFailureRecordsOneOutcome pins A20-2 at the service
// level: every reached upstream response is reported exactly once through
// RecordAPIOutcome("ga4", pid, ...), and a reached failure carries the
// classified error.
func TestGA4Service_ReachedFailureRecordsOneOutcome(t *testing.T) {
	t.Run("list 401 records one requires-reconnect outcome", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(adminCassette("accountSummaries", http.StatusUnauthorized, bodyUnauthenticated, "pageSize"))
		_, err := h.svc.ListProperties(h.ctx, h.projectID, false)
		requireErrIs(t, err, domain.ErrRequiresReconnect)
		got := h.access.recorded()
		if len(got) != 1 || got[0].provider != google.ProviderGA4 || got[0].projectID != h.projectID ||
			!errors.Is(got[0].err, domain.ErrRequiresReconnect) {
			t.Fatalf("outcomes = %+v, want one (ga4, %s, ErrRequiresReconnect)", got, h.projectID)
		}
	})

	t.Run("bind property-get service disabled records nil then the classified error", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(summariesPage("", summary{"Acme", "properties/7", "Site"}))
		h.srv.Enqueue(adminCassette("properties/7", http.StatusForbidden, bodyAdminDisabled))
		_, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/7")
		requireErrIs(t, err, domain.ErrAPIDisabled)
		got := h.access.recorded()
		if len(got) != 2 || got[0].err != nil || !errors.Is(got[1].err, domain.ErrAPIDisabled) {
			t.Fatalf("outcomes = %+v, want [nil, ErrAPIDisabled]", got)
		}
		var apiErr *google.APIError
		if !errors.As(got[1].err, &apiErr) || apiErr.API != string(ga4.APIAdmin) {
			t.Fatalf("recorded = %#v, want an Admin API *google.APIError", got[1].err)
		}
		if _, binds := h.repo.counts(); binds != 0 {
			t.Fatalf("binds = %d, want 0", binds)
		}
	})
}

func TestBindProperty_ValidationMembershipAndAtomicBind(t *testing.T) {
	t.Run("invalid ids are validation errors with zero calls", func(t *testing.T) {
		for _, id := range []string{"properties/abc", "123", "", "properties/", " properties/1", "properties/1/dataStreams/2", "properties/1\n"} {
			h := newSvcHarness(t, "")
			_, err := h.svc.BindProperty(h.ctx, h.projectID, id)
			requireErrIs(t, err, domain.ErrValidation)
			h.requireCalls(t, 0)
			if gets, binds := h.repo.counts(); gets != 0 || binds != 0 || h.access.tokenCalls != 0 {
				t.Fatalf("%q: repo gets=%d binds=%d tokens=%d, want 0", id, gets, binds, h.access.tokenCalls)
			}
		}
	})

	t.Run("a property only in the cached list is not found without a property get", func(t *testing.T) {
		h := newSvcHarness(t, "")
		seeded := []ga4.Property{{PropertyID: "properties/999", DisplayName: "Stale", AccountDisplayName: "Acme"}}
		if err := h.cache.Set(google.GA4PropertiesCacheNamespace, h.propertiesKey(), ga4.CacheSchemaVersion, ga4.PropertiesTTL, seeded); err != nil {
			t.Fatalf("seed cache: %v", err)
		}
		h.srv.Enqueue(summariesPage("", summary{"Acme", "properties/1", "Site"}))
		_, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/999")
		requireErrIs(t, err, domain.ErrNotFound)
		calls := h.requireCalls(t, 1)
		if calls[0].Path != "/v1beta/accountSummaries" {
			t.Fatalf("call = %s, want only the fresh accountSummaries list", calls[0].Path)
		}
		if _, binds := h.repo.counts(); binds != 0 {
			t.Fatalf("binds = %d, want 0", binds)
		}
	})

	t.Run("golden property binds verbatim", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(dummyvendor.Load(t, ga4Vendor, "account-summaries-200"))
		h.srv.Enqueue(dummyvendor.Load(t, ga4Vendor, "property-get-200"))
		got, err := h.svc.BindProperty(h.ctx, h.projectID, testPropertyPath)
		if err != nil {
			t.Fatalf("BindProperty: %v", err)
		}
		want := ga4.BoundProperty{PropertyID: testPropertyPath, PropertyDisplayName: "Acme Marketing Site", PropertyTimeZone: "America/New_York", PropertyCurrencyCode: "USD"}
		if got != want {
			t.Fatalf("BindProperty = %+v, want %+v", got, want)
		}
		raw, _ := json.Marshal(got)
		if string(raw) != `{"property_id":"properties/123456","property_display_name":"Acme Marketing Site","property_time_zone":"America/New_York","property_currency_code":"USD"}` {
			t.Fatalf("JSON = %s", raw)
		}
	})

	t.Run("defaults, sanitization, one atomic bind and fixed-key deletes", func(t *testing.T) {
		h := newSvcHarness(t, "properties/1")
		keys := map[string]string{
			h.propertiesKey(): google.GA4PropertiesCacheNamespace,
			google.GA4HealthCacheKey(h.projectID, "properties/1"): google.GA4HealthCacheNamespace,
			google.GA4HealthCacheKey(h.projectID, "properties/2"): google.GA4HealthCacheNamespace,
		}
		for key, namespace := range keys {
			if err := h.cache.Set(namespace, key, ga4.CacheSchemaVersion, time.Hour, []string{"seed"}); err != nil {
				t.Fatalf("seed %s: %v", key, err)
			}
		}
		h.srv.Enqueue(summariesPage("", summary{"Acme", "properties/1", "Old"}, summary{"Acme", "properties/2", "New"}))
		h.srv.Enqueue(propertyCassette("properties/2", " Acme\x00 Prod ", "", ""))

		got, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/2")
		if err != nil {
			t.Fatalf("BindProperty: %v", err)
		}
		want := ga4.BoundProperty{PropertyID: "properties/2", PropertyDisplayName: "Acme Prod", PropertyTimeZone: "UTC", PropertyCurrencyCode: "USD"}
		if got != want {
			t.Fatalf("BindProperty = %+v, want %+v", got, want)
		}
		if _, binds := h.repo.counts(); binds != 1 {
			t.Fatalf("Repo.BindGA4Property calls = %d, want 1", binds)
		}
		wantBind := google.GA4PropertyBinding{PropertyID: "properties/2", DisplayName: "Acme Prod", TimeZone: "UTC", CurrencyCode: "USD", Now: h.clk.Now()}
		if h.repo.binds[0] != wantBind {
			t.Fatalf("binding = %+v, want %+v", h.repo.binds[0], wantBind)
		}
		calls := h.requireCalls(t, 2)
		if calls[1].Path != "/v1beta/properties/2" {
			t.Fatalf("second call = %s, want the property get", calls[1].Path)
		}
		for key, hit := range h.cachedKeys(t, keys) {
			if hit {
				t.Fatalf("fixed key %s survived the bind", key)
			}
		}
	})

	t.Run("explicit time zone and currency are kept", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.srv.Enqueue(summariesPage("", summary{"Acme", "properties/5", "Site"}))
		h.srv.Enqueue(propertyCassette("properties/5", "Acme", "Pacific/Kiritimati", "EUR"))
		got, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/5")
		if err != nil || got.PropertyTimeZone != "Pacific/Kiritimati" || got.PropertyCurrencyCode != "EUR" {
			t.Fatalf("BindProperty = %+v, %v", got, err)
		}
	})

	malformed := []struct {
		name, displayName, timeZone, propertyName string
	}{
		{name: "unknown time zone", displayName: "Acme", timeZone: "Mars/Base"},
		{name: "Local time zone", displayName: "Acme", timeZone: "Local"},
		{name: "blank display name", displayName: "  ", timeZone: "UTC"},
		{name: "NUL-only display name", displayName: "\x00", timeZone: "UTC"},
		{name: "empty display name", displayName: "", timeZone: "UTC"},
		{name: "mismatched property name", displayName: "Acme", timeZone: "UTC", propertyName: "properties/6"},
	}
	for _, tc := range malformed {
		t.Run(tc.name+" is malformed and never binds", func(t *testing.T) {
			h := newSvcHarness(t, "")
			h.srv.Enqueue(summariesPage("", summary{"Acme", "properties/5", "Site"}))
			c := propertyCassette("properties/5", tc.displayName, tc.timeZone, "USD")
			if tc.propertyName != "" {
				c.Response.Body = json.RawMessage(`{"name":"` + tc.propertyName + `","displayName":"Acme","timeZone":"UTC","currencyCode":"USD"}`)
			}
			h.srv.Enqueue(c)
			_, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/5")
			requireErrIs(t, err, domain.ErrMalformedResponse)
			if _, binds := h.repo.counts(); binds != 0 {
				t.Fatalf("binds = %d, want 0", binds)
			}
		})
	}

	t.Run("no row is not connected with zero calls", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.repo.conn = nil
		_, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/1")
		requireErrIs(t, err, domain.ErrNotConnected)
		h.requireCalls(t, 0)
	})

	t.Run("an archived project is not found with zero calls", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.projects.archived = true
		_, err := h.svc.BindProperty(h.ctx, h.projectID, "properties/1")
		requireErrIs(t, err, domain.ErrNotFound)
		h.requireCalls(t, 0)
		if gets, _ := h.repo.counts(); gets != 0 {
			t.Fatalf("repo reads = %d, want 0", gets)
		}
	})
}

// TestGetConnectionSummary_NoRowAndBoundRow pins m2.
func TestGetConnectionSummary_NoRowAndBoundRow(t *testing.T) {
	t.Run("no row is not connected with a nil error", func(t *testing.T) {
		h := newSvcHarness(t, "")
		h.repo.conn = nil
		got, err := h.svc.GetConnectionSummary(h.ctx, h.projectID)
		if err != nil || got != (ga4.ConnectionSummary{}) {
			t.Fatalf("GetConnectionSummary = %+v, %v; want the zero summary and nil", got, err)
		}
		h.requireCalls(t, 0)
		// The zero UpdatedAt is not a real timestamp: the wire omits it.
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(raw), "updated_at") || strings.Contains(string(raw), "0001-01-01") {
			t.Fatalf("no-row summary JSON = %s, want no updated_at", raw)
		}
	})

	t.Run("a bound row fills every field", func(t *testing.T) {
		h := newSvcHarness(t, "properties/42")
		got, err := h.svc.GetConnectionSummary(h.ctx, h.projectID)
		if err != nil {
			t.Fatalf("GetConnectionSummary: %v", err)
		}
		deref := func(p *string) string {
			if p == nil {
				return "<nil>"
			}
			return *p
		}
		if !got.Connected || got.GoogleAccountID != testAccount || got.AuthStatus != google.AuthStatusActive ||
			deref(got.AccountEmail) != "owner@example.com" || deref(got.PropertyID) != "properties/42" ||
			deref(got.PropertyDisplayName) != "Bound Site" || deref(got.PropertyTimeZone) != "Europe/Berlin" ||
			deref(got.PropertyCurrencyCode) != "EUR" || !got.UpdatedAt.Equal(h.clk.Now().Add(-time.Hour)) {
			t.Fatalf("GetConnectionSummary = %+v", got)
		}
		h.requireCalls(t, 0)
		raw, _ := json.Marshal(got)
		var keys map[string]any
		_ = json.Unmarshal(raw, &keys)
		for _, k := range []string{"connected", "google_account_id", "auth_status", "account_email", "property_id",
			"property_display_name", "property_time_zone", "property_currency_code", "updated_at"} {
			if _, ok := keys[k]; !ok {
				t.Fatalf("JSON %s lacks %q", raw, k)
			}
		}
	})

	t.Run("an archived project is not found", func(t *testing.T) {
		h := newSvcHarness(t, "properties/42")
		h.projects.archived = true
		_, err := h.svc.GetConnectionSummary(h.ctx, h.projectID)
		requireErrIs(t, err, domain.ErrNotFound)
	})
}

func TestCacheKeys_SpecFormats(t *testing.T) {
	pid := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	ver := time.Date(2026, 12, 2, 9, 30, 0, 123, time.FixedZone("x", 3600))
	nano := strconv.FormatInt(ver.UTC().UnixNano(), 10)
	req := []byte(`{"limit":10}`)
	if got, want := ga4.ReportsCacheKey(pid, "properties/7", ver, "key_events", req),
		"v1:project:"+pid.String()+":prop:properties/7:ver:"+nano+":kind:key_events:req:"+string(req); got != want {
		t.Fatalf("ReportsCacheKey = %q, want %q", got, want)
	}
	if got, want := ga4.OverviewCacheKey(pid, "properties/7", ver, req),
		"v1:project:"+pid.String()+":prop:properties/7:ver:"+nano+":overview:req:"+string(req); got != want {
		t.Fatalf("OverviewCacheKey = %q, want %q", got, want)
	}
	if ga4.NamespaceReports != "ga4_reports" || ga4.NamespaceOverview != "ga4_overview" || ga4.CacheSchemaVersion != 1 {
		t.Fatalf("namespaces = %q %q v%d", ga4.NamespaceReports, ga4.NamespaceOverview, ga4.CacheSchemaVersion)
	}
	if ga4.PropertiesTTL != 15*time.Minute || ga4.ReportsTTL != time.Hour || ga4.HealthTTL != 6*time.Hour {
		t.Fatalf("TTLs = %v %v %v", ga4.PropertiesTTL, ga4.ReportsTTL, ga4.HealthTTL)
	}
}
