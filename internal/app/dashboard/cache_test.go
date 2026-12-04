package dashboard_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type val struct {
	N int `json:"n"`
}

const rawSecretErr = "upstream said: password=hunter2 at db.internal"

type rtHarness struct {
	clk    *fakeclock.Clock
	claims *fakeClaims
	cache  *fakeCache
	key    string
	loads  int
}

func newRT() *rtHarness {
	return &rtHarness{
		clk:    fakeclock.New(t0),
		claims: newFakeClaims(),
		cache:  newFakeCache(),
		key:    dashboard.CacheKey(dashboard.SectionAudit, testProject("acme.io")),
	}
}

func (h *rtHarness) seed(n int, fetchedAt time.Time) {
	h.cache.seed(h.key, dashboard.CacheEntry[val]{Status: dashboard.CardStatusOK, Value: &val{N: n}, FetchedAt: fetchedAt})
}

func (h *rtHarness) opts(load func(context.Context) (dashboard.CardStatus, *val, error)) dashboard.ReadThroughOptions[val] {
	return dashboard.ReadThroughOptions[val]{
		Key:       h.key,
		ProjectID: projectID,
		MaxAge:    dashboard.LocalMaxAge,
		Load: func(ctx context.Context) (dashboard.CardStatus, *val, error) {
			h.loads++
			return load(ctx)
		},
	}
}

func (h *rtHarness) run(ctx context.Context, o dashboard.ReadThroughOptions[val]) dashboard.CardEnvelope[val] {
	return dashboard.ReadThrough(ctx, h.claims, h.cache, h.clk.Now, o)
}

func loadOK(n int) func(context.Context) (dashboard.CardStatus, *val, error) {
	return func(context.Context) (dashboard.CardStatus, *val, error) {
		return dashboard.CardStatusOK, &val{N: n}, nil
	}
}

func loadErr(context.Context) (dashboard.CardStatus, *val, error) {
	return "", nil, errors.New(rawSecretErr)
}

func TestReadThrough_StateMachine(t *testing.T) {
	ctx := context.Background()

	t.Run("fresh hit makes zero claims", func(t *testing.T) {
		h := newRT()
		h.seed(1, t0.Add(-time.Minute))
		env := h.run(ctx, h.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusOK || env.Stale || env.RefreshInProgress || env.RefreshError != nil {
			t.Fatalf("envelope = %+v, want fresh ok", env)
		}
		if env.Data == nil || env.Data.N != 1 {
			t.Fatalf("data = %+v, want cached 1", env.Data)
		}
		if env.FetchedAt == nil || !env.FetchedAt.Equal(t0.Add(-time.Minute)) {
			t.Fatalf("fetched_at = %v", env.FetchedAt)
		}
		if n := h.claims.totalClaims(); n != 0 {
			t.Fatalf("claims = %d, want 0", n)
		}
		if h.loads != 0 {
			t.Fatalf("loads = %d, want 0", h.loads)
		}
	})

	t.Run("expired entry claims loads sets and finishes", func(t *testing.T) {
		h := newRT()
		h.seed(1, t0.Add(-10*time.Minute))
		env := h.run(ctx, h.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusOK || env.Stale || env.Data == nil || env.Data.N != 2 {
			t.Fatalf("envelope = %+v, want fresh loaded 2", env)
		}
		if env.FetchedAt == nil || !env.FetchedAt.Equal(t0) {
			t.Fatalf("fetched_at = %v, want %v", env.FetchedAt, t0)
		}
		claimKey := dashboard.ClaimKey(h.key)
		cl := h.claims.claimsFor(claimKey)
		if len(cl) != 1 || cl[0].Lease != dashboard.DefaultClaimLease || cl[0].ProjectID == nil || *cl[0].ProjectID != projectID {
			t.Fatalf("claims = %+v", cl)
		}
		if h.loads != 1 {
			t.Fatalf("loads = %d, want 1", h.loads)
		}
		sets := h.cache.setsFor(h.key)
		if len(sets) != 1 || sets[0].Namespace != dashboard.CacheNamespace || sets[0].Version != dashboard.CacheSchemaVersion || sets[0].TTL != dashboard.DiskTTL {
			t.Fatalf("sets = %+v", sets)
		}
		fin := h.claims.finishesFor(claimKey)
		if len(fin) != 1 || fin[0].Cooldown != 0 || fin[0].Token != fixedTok {
			t.Fatalf("finishes = %+v", fin)
		}
		var stored dashboard.CacheEntry[val]
		if ok, _ := h.cache.Get(dashboard.CacheNamespace, h.key, dashboard.CacheSchemaVersion, &stored); !ok || stored.Value == nil || stored.Value.N != 2 || !stored.FetchedAt.Equal(t0) || stored.Status != dashboard.CardStatusOK {
			t.Fatalf("stored entry = %+v (ok=%v)", stored, ok)
		}
	})

	t.Run("contention with hit returns stale in progress", func(t *testing.T) {
		h := newRT()
		h.seed(1, t0.Add(-10*time.Minute))
		h.claims.denyAll = true
		env := h.run(ctx, h.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusStale || !env.Stale || !env.RefreshInProgress {
			t.Fatalf("envelope = %+v, want stale in progress", env)
		}
		if env.RefreshError == nil || *env.RefreshError != dashboard.MsgContendedStale {
			t.Fatalf("refresh_error = %v", env.RefreshError)
		}
		if env.Data == nil || env.Data.N != 1 {
			t.Fatalf("data = %+v", env.Data)
		}
		if h.loads != 0 || len(h.claims.finishes) != 0 || len(h.claims.releases) != 0 {
			t.Fatalf("loads=%d finishes=%d releases=%d, want 0", h.loads, len(h.claims.finishes), len(h.claims.releases))
		}
	})

	t.Run("contention without hit returns empty in progress", func(t *testing.T) {
		h := newRT()
		h.claims.denyAll = true
		env := h.run(ctx, h.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusEmpty || !env.RefreshInProgress || env.Data != nil || env.FetchedAt != nil {
			t.Fatalf("envelope = %+v, want empty in progress", env)
		}
		if env.RefreshError == nil || *env.RefreshError != dashboard.MsgContendedEmpty {
			t.Fatalf("refresh_error = %v", env.RefreshError)
		}
		if h.loads != 0 {
			t.Fatalf("loads = %d, want 0", h.loads)
		}
	})

	t.Run("fresh double check finishes without loading", func(t *testing.T) {
		h := newRT()
		h.seed(1, t0.Add(-10*time.Minute))
		h.claims.onClaim = func(string) { h.seed(3, t0.Add(-time.Second)) }
		env := h.run(ctx, h.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusOK || env.Stale || env.Data == nil || env.Data.N != 3 {
			t.Fatalf("envelope = %+v, want double-checked fresh 3", env)
		}
		if h.loads != 0 {
			t.Fatalf("loads = %d, want 0", h.loads)
		}
		fin := h.claims.finishesFor(dashboard.ClaimKey(h.key))
		if len(fin) != 1 || fin[0].Cooldown != 0 {
			t.Fatalf("finishes = %+v", fin)
		}
		if n := h.cache.totalSets(); n != 0 {
			t.Fatalf("sets = %d, want 0", n)
		}
	})

	t.Run("load error with hit returns stale and backs off", func(t *testing.T) {
		h := newRT()
		h.seed(1, t0.Add(-10*time.Minute))
		env := h.run(ctx, h.opts(loadErr))
		if env.Status != dashboard.CardStatusStale || !env.Stale || env.RefreshInProgress {
			t.Fatalf("envelope = %+v, want stale", env)
		}
		if env.RefreshError == nil || *env.RefreshError != dashboard.MsgRefreshFailed || strings.Contains(*env.RefreshError, "hunter2") {
			t.Fatalf("refresh_error = %v, want sanitized %q", env.RefreshError, dashboard.MsgRefreshFailed)
		}
		if env.Data == nil || env.Data.N != 1 {
			t.Fatalf("data = %+v", env.Data)
		}
		fin := h.claims.finishesFor(dashboard.ClaimKey(h.key))
		if len(fin) != 1 || fin[0].Cooldown != dashboard.FailureBackoff || fin[0].CtxErr != nil {
			t.Fatalf("finishes = %+v, want one FailureBackoff on a live ctx", fin)
		}
		if n := h.cache.totalSets(); n != 0 {
			t.Fatalf("sets = %d, want 0", n)
		}
		if len(h.claims.releases) != 0 {
			t.Fatalf("releases = %+v, want none", h.claims.releases)
		}
	})

	t.Run("load error without hit returns error", func(t *testing.T) {
		h := newRT()
		env := h.run(ctx, h.opts(loadErr))
		if env.Status != dashboard.CardStatusError || env.Stale || env.Data != nil {
			t.Fatalf("envelope = %+v, want error", env)
		}
		if env.RefreshError == nil || *env.RefreshError != dashboard.MsgRefreshFailed {
			t.Fatalf("refresh_error = %v", env.RefreshError)
		}
		fin := h.claims.finishesFor(dashboard.ClaimKey(h.key))
		if len(fin) != 1 || fin[0].Cooldown != dashboard.FailureBackoff {
			t.Fatalf("finishes = %+v", fin)
		}
	})

	t.Run("cancelled ctx releases instead of finishing", func(t *testing.T) {
		h := newRT()
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		env := h.run(cctx, h.opts(func(c context.Context) (dashboard.CardStatus, *val, error) {
			cancel()
			<-c.Done()
			return "", nil, c.Err()
		}))
		if env.Status != dashboard.CardStatusError {
			t.Fatalf("status = %q, want error", env.Status)
		}
		claimKey := dashboard.ClaimKey(h.key)
		rel := h.claims.releasesFor(claimKey)
		if len(rel) != 1 || rel[0].Token != fixedTok || rel[0].CtxErr != nil {
			t.Fatalf("releases = %+v, want one on a detached ctx", rel)
		}
		if fin := h.claims.finishesFor(claimKey); len(fin) != 0 {
			t.Fatalf("finishes = %+v, want none", fin)
		}
		if n := h.cache.totalSets(); n != 0 {
			t.Fatalf("sets = %d, want 0", n)
		}
	})

	t.Run("claim store error degrades without loading", func(t *testing.T) {
		h := newRT()
		h.claims.claimErr = errors.New(rawSecretErr)
		env := h.run(ctx, h.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusError || env.RefreshError == nil || *env.RefreshError != dashboard.MsgRefreshFailed {
			t.Fatalf("envelope = %+v", env)
		}
		if h.loads != 0 {
			t.Fatalf("loads = %d, want 0", h.loads)
		}
		h2 := newRT()
		h2.seed(1, t0.Add(-10*time.Minute))
		h2.claims.claimErr = errors.New(rawSecretErr)
		env = h2.run(ctx, h2.opts(loadOK(2)))
		if env.Status != dashboard.CardStatusStale || !env.Stale || env.Data == nil || env.Data.N != 1 {
			t.Fatalf("envelope = %+v, want stale cached 1", env)
		}
	})

	t.Run("force refresh bypasses a fresh hit and the double check", func(t *testing.T) {
		h := newRT()
		h.seed(1, t0.Add(-time.Minute))
		o := h.opts(loadOK(2))
		o.ForceRefresh = true
		env := h.run(ctx, o)
		if env.Status != dashboard.CardStatusOK || env.Data == nil || env.Data.N != 2 {
			t.Fatalf("envelope = %+v, want loaded 2", env)
		}
		if h.loads != 1 || h.claims.totalClaims() != 1 {
			t.Fatalf("loads=%d claims=%d, want 1/1", h.loads, h.claims.totalClaims())
		}
	})

	t.Run("should cache false skips the write but still finishes", func(t *testing.T) {
		h := newRT()
		o := h.opts(loadOK(2))
		o.ShouldCache = func(dashboard.CardStatus, *val) bool { return false }
		env := h.run(ctx, o)
		if env.Status != dashboard.CardStatusOK || env.Data == nil || env.Data.N != 2 {
			t.Fatalf("envelope = %+v", env)
		}
		if n := h.cache.totalSets(); n != 0 {
			t.Fatalf("sets = %d, want 0", n)
		}
		if fin := h.claims.finishesFor(dashboard.ClaimKey(h.key)); len(fin) != 1 || fin[0].Cooldown != 0 {
			t.Fatalf("finishes = %+v", fin)
		}
	})
}

func TestReadThrough_ShouldCacheSkipsDisconnectedSearch(t *testing.T) {
	ctx := context.Background()
	clk := fakeclock.New(t0)
	claims := newFakeClaims()
	cache := newFakeCache()
	conns := &fakeConns{status: dashboard.CardStatusOK}
	gsc := &fakeGSC{kpis: dashboard.GSCKPIs{Clicks: 5, Impressions: 50}}
	svc := dashboard.NewService(dashboard.Deps{
		Projects: &fakeProjects{project: testProject("acme.io")},
		Claims:   claims,
		Cache:    cache,
		Search:   dashboard.NewSearchSummaryReader(conns, gsc, &fakeGA4{}),
		Now:      clk.Now,
	})
	searchKey := dashboard.SearchCacheKey(testProject("acme.io"), dashboard.SearchConnections{})

	for i := 1; i <= 2; i++ {
		resp, err := svc.GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatalf("GetOverview #%d: %v", i, err)
		}
		if resp.Cards.Search.Status != dashboard.CardStatusNotConfigured || resp.Cards.Search.Data == nil {
			t.Fatalf("search card #%d = %+v, want not_configured with data", i, resp.Cards.Search)
		}
		if n := len(cache.setsFor(searchKey)); n != 0 {
			t.Fatalf("search sets after #%d = %d, want 0", i, n)
		}
		// One read for the cache key plus one for the uncached load.
		if n := conns.count(); n != 2*i {
			t.Fatalf("connection reads after #%d = %d, want %d (reload every call)", i, n, 2*i)
		}
	}

	connected := dashboard.SearchConnections{GSCConnected: true, GSCSiteURL: strPtr("sc-domain:acme.io")}
	conns.set(connected)
	searchKey = dashboard.SearchCacheKey(testProject("acme.io"), connected)
	resp, err := svc.GetOverview(ctx, projectID, dashboard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Cards.Search.Status != dashboard.CardStatusOK || !resp.Cards.Search.Data.GSC.Connected {
		t.Fatalf("search card = %+v, want ok connected", resp.Cards.Search)
	}
	sets := cache.setsFor(searchKey)
	if len(sets) != 1 || sets[0].TTL != dashboard.DiskTTL {
		t.Fatalf("search sets = %+v, want 1 with DiskTTL", sets)
	}
	// The connected state is now cached for SearchMaxAge.
	clk.Advance(dashboard.SearchMaxAge - time.Minute)
	if _, err := svc.GetOverview(ctx, projectID, dashboard.Options{}); err != nil {
		t.Fatal(err)
	}
	// The cache hit reads only the connection rows for the key.
	if n := conns.count(); n != 7 {
		t.Fatalf("connection reads = %d, want 7 (served from cache)", n)
	}
	gsc.mu.Lock()
	kpiCalls := gsc.kpiCalls
	gsc.mu.Unlock()
	if kpiCalls != 1 {
		t.Fatalf("kpi calls = %d, want 1 (served from cache)", kpiCalls)
	}
}

// TestSearchCard_ConnectionChangeMissesCache pins the search card key to the
// connection identity: a rebind, a reconnect-required state or a disconnect
// never serves the previous connection's cached metrics.
func TestSearchCard_ConnectionChangeMissesCache(t *testing.T) {
	ctx := context.Background()
	clk := fakeclock.New(t0)
	siteA, siteB := "sc-domain:acme.io", "sc-domain:other.io"
	conns := &fakeConns{status: dashboard.CardStatusOK, conns: dashboard.SearchConnections{
		GSCConnected: true, GSCSiteURL: &siteA, GSCVersion: "conn-1@v1",
	}}
	gsc := &fakeGSC{kpis: dashboard.GSCKPIs{Clicks: 5, Impressions: 50}}
	svc := dashboard.NewService(dashboard.Deps{
		Projects: &fakeProjects{project: testProject("acme.io")},
		Claims:   newFakeClaims(),
		Cache:    newFakeCache(),
		Search:   dashboard.NewSearchSummaryReader(conns, gsc, nil),
		Now:      clk.Now,
	})
	kpiCalls := func() int {
		gsc.mu.Lock()
		defer gsc.mu.Unlock()
		return gsc.kpiCalls
	}
	overview := func(step string) dashboard.CardEnvelope[dashboard.SearchSummary] {
		t.Helper()
		resp, err := svc.GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatalf("%s: GetOverview: %v", step, err)
		}
		return resp.Cards.Search
	}

	if card := overview("first"); card.Status != dashboard.CardStatusOK || kpiCalls() != 1 {
		t.Fatalf("first: card = %+v, kpi calls = %d, want ok and 1", card, kpiCalls())
	}
	clk.Advance(time.Minute)
	if overview("cached"); kpiCalls() != 1 {
		t.Fatalf("cached: kpi calls = %d, want 1 (served from cache)", kpiCalls())
	}

	// Rebind to site B: the row's updated_at moves, so the version changes.
	conns.set(dashboard.SearchConnections{GSCConnected: true, GSCSiteURL: &siteB, GSCVersion: "conn-1@v2"})
	card := overview("rebind")
	if kpiCalls() != 2 || card.Data == nil || card.Data.GSC.SiteURL == nil || *card.Data.GSC.SiteURL != siteB {
		t.Fatalf("rebind: card = %+v, kpi calls = %d, want a miss labelled with site B", card, kpiCalls())
	}

	// Reconnect required: auth_status changes without bumping updated_at.
	conns.set(dashboard.SearchConnections{GSCConnected: false, GSCSiteURL: &siteB, GSCVersion: "conn-1@v2"})
	if card := overview("reconnect"); card.Status != dashboard.CardStatusNotConfigured || card.Data == nil || card.Data.GSC.Connected {
		t.Fatalf("reconnect required: card = %+v, want not_configured and disconnected", card)
	}

	// Disconnect: the row is gone.
	conns.set(dashboard.SearchConnections{})
	if card := overview("disconnect"); card.Status != dashboard.CardStatusNotConfigured || card.Data == nil || card.Data.GSC.Connected {
		t.Fatalf("disconnect: card = %+v, want not_configured and disconnected", card)
	}

	// A new connection row with the same site is a different identity.
	conns.set(dashboard.SearchConnections{GSCConnected: true, GSCSiteURL: &siteB, GSCVersion: "conn-2@v1"})
	if overview("reconnect new row"); kpiCalls() != 3 {
		t.Fatalf("new connection row: kpi calls = %d, want 3 (a miss)", kpiCalls())
	}
}

func TestSearchCacheKey_FoldsConnectionIdentity(t *testing.T) {
	p := testProject("acme.io")
	site := "sc-domain:acme.io"
	prop := "properties/1"
	base := dashboard.SearchConnections{GSCConnected: true, GSCSiteURL: &site, GSCVersion: "g@1", GA4Connected: true, GA4PropertyID: &prop, GA4Version: "a@1"}
	key := dashboard.SearchCacheKey(p, base)
	if !strings.HasPrefix(key, dashboard.CacheKey(dashboard.SectionSearch, p)+":conn:") {
		t.Fatalf("SearchCacheKey = %q, want the section key plus a :conn: segment", key)
	}
	otherProp := "properties/2"
	for name, mutate := range map[string]func(*dashboard.SearchConnections){
		"gsc version":  func(c *dashboard.SearchConnections) { c.GSCVersion = "g@2" },
		"gsc state":    func(c *dashboard.SearchConnections) { c.GSCConnected = false },
		"gsc site":     func(c *dashboard.SearchConnections) { c.GSCSiteURL = nil },
		"ga4 version":  func(c *dashboard.SearchConnections) { c.GA4Version = "a@2" },
		"ga4 state":    func(c *dashboard.SearchConnections) { c.GA4Connected = false },
		"ga4 property": func(c *dashboard.SearchConnections) { c.GA4PropertyID = &otherProp },
	} {
		c := base
		mutate(&c)
		if got := dashboard.SearchCacheKey(p, c); got == key {
			t.Errorf("%s: key unchanged (%q)", name, got)
		}
	}
	if same := dashboard.SearchCacheKey(p, base); same != key {
		t.Fatalf("SearchCacheKey is not deterministic: %q vs %q", same, key)
	}
}

func TestReadThrough_ClaimKeyHashingAndDomainChange(t *testing.T) {
	const want = "dashboard:v1:audit:project:11111111-1111-4111-8111-111111111111:domain:acme.io:loc:2840:lang:en"
	if got := dashboard.CacheKey(dashboard.SectionAudit, testProject("Acme.IO")); got != want {
		t.Fatalf("CacheKey = %q, want %q", got, want)
	}
	if got := dashboard.ClaimKey(want); got != want {
		t.Fatalf("short ClaimKey = %q, want the cache key unchanged", got)
	}
	noDomain := dashboard.CacheKey(dashboard.SectionAudit, testProject(""))
	if !strings.Contains(noDomain, ":domain:none:") {
		t.Fatalf("nil-domain key = %q, want :domain:none:", noDomain)
	}

	long := strings.Repeat("a", 296) + ".io"
	longKey := dashboard.CacheKey(dashboard.SectionAudit, testProject(long))
	claimKey := dashboard.ClaimKey(longKey)
	if n := utf8.RuneCountInString(claimKey); n > 255 {
		t.Fatalf("ClaimKey runes = %d, want <= 255", n)
	}
	const prefix = "dashboard:v1:audit:project:11111111-1111-4111-8111-111111111111:h:"
	sum := sha256.Sum256([]byte(longKey))
	if claimKey != prefix+hex.EncodeToString(sum[:]) {
		t.Fatalf("ClaimKey = %q, want %s<sha256 of cache key>", claimKey, prefix)
	}
	otherLong := dashboard.ClaimKey(dashboard.CacheKey(dashboard.SectionAudit, testProject(strings.Repeat("b", 296)+".io")))
	if otherLong == claimKey {
		t.Fatal("different long domains produced the same claim key")
	}

	// Domain edit: a fresh entry under the old key is never served.
	ctx := context.Background()
	clk := fakeclock.New(t0)
	claims := newFakeClaims()
	cache := newFakeCache()
	projects := &fakeProjects{project: testProject("acme.io")}
	audit := okAudit()
	svc := dashboard.NewService(dashboard.Deps{Projects: projects, Claims: claims, Cache: cache, Audit: audit, Now: clk.Now})
	if _, err := svc.GetOverview(ctx, projectID, dashboard.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetOverview(ctx, projectID, dashboard.Options{}); err != nil {
		t.Fatal(err)
	}
	if n := audit.count(); n != 1 {
		t.Fatalf("audit loads = %d, want 1 (second call fresh)", n)
	}
	projects.setDomain("acme.dev")
	resp, err := svc.GetOverview(ctx, projectID, dashboard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if n := audit.count(); n != 2 {
		t.Fatalf("audit loads after domain change = %d, want 2", n)
	}
	newKey := dashboard.CacheKey(dashboard.SectionAudit, resp.Project)
	if newKey == want || !strings.Contains(newKey, ":domain:acme.dev:") {
		t.Fatalf("new key = %q", newKey)
	}
	if len(claims.claimsFor(dashboard.ClaimKey(newKey))) != 1 {
		t.Fatalf("expected one claim under the new key")
	}
}
