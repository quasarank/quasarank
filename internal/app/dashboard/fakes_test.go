package dashboard_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

// Compile-time port checks: the real filecache store and the fakes satisfy
// the dashboard ports without adapters.
var (
	_ dashboard.CacheStore     = (*filecache.Store)(nil)
	_ dashboard.CacheStore     = (*fakeCache)(nil)
	_ dashboard.RefreshClaimer = (*fakeClaims)(nil)
)

var (
	t0        = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	projectID = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	fixedTok  = uuid.MustParse("22222222-2222-4222-8222-222222222222")
)

func strPtr(s string) *string { return &s }

func testProject(domainName string) dashboard.ProjectMeta {
	p := dashboard.ProjectMeta{
		ID:              projectID,
		Name:            "Acme",
		DefaultCountry:  "US",
		LocationCode:    2840,
		DefaultLanguage: "en",
	}
	if domainName != "" {
		p.Domain = strPtr(domainName)
	}
	return p
}

// ---- claims ----

type claimCall struct {
	Key       string
	ProjectID *uuid.UUID
	Lease     time.Duration
}

type finishCall struct {
	Key      string
	Token    uuid.UUID
	Cooldown time.Duration
	CtxErr   error
}

type releaseCall struct {
	Key    string
	Token  uuid.UUID
	CtxErr error
}

type fakeClaims struct {
	mu       sync.Mutex
	deny     map[string]bool // claim key -> contended
	denyAll  bool
	claimErr error
	onClaim  func(key string)
	claims   []claimCall
	finishes []finishCall
	releases []releaseCall
}

func newFakeClaims() *fakeClaims { return &fakeClaims{deny: map[string]bool{}} }

func (f *fakeClaims) Claim(_ context.Context, key string, pid *uuid.UUID, lease time.Duration) (uuid.UUID, bool, error) {
	f.mu.Lock()
	f.claims = append(f.claims, claimCall{Key: key, ProjectID: pid, Lease: lease})
	hook := f.onClaim
	denied := f.denyAll || f.deny[key]
	err := f.claimErr
	f.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	if denied {
		return uuid.Nil, false, nil
	}
	return fixedTok, true, nil
}

func (f *fakeClaims) Finish(ctx context.Context, key string, token uuid.UUID, cooldown time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finishes = append(f.finishes, finishCall{Key: key, Token: token, Cooldown: cooldown, CtxErr: ctx.Err()})
	return nil
}

func (f *fakeClaims) Release(ctx context.Context, key string, token uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, releaseCall{Key: key, Token: token, CtxErr: ctx.Err()})
	return nil
}

func (f *fakeClaims) claimsFor(key string) []claimCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []claimCall
	for _, c := range f.claims {
		if c.Key == key {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeClaims) finishesFor(key string) []finishCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []finishCall
	for _, c := range f.finishes {
		if c.Key == key {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeClaims) releasesFor(key string) []releaseCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []releaseCall
	for _, c := range f.releases {
		if c.Key == key {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeClaims) totalClaims() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.claims)
}

// ---- cache ----

type setCall struct {
	Namespace string
	Key       string
	Version   int
	TTL       time.Duration
}

type cacheItem struct {
	version int
	raw     []byte
}

// fakeCache stores JSON payloads in memory, mirroring filecache's
// schema-version matching. TTL is recorded but not enforced.
type fakeCache struct {
	mu    sync.Mutex
	items map[string]cacheItem
	sets  []setCall
	gets  int
}

func newFakeCache() *fakeCache { return &fakeCache{items: map[string]cacheItem{}} }

func (c *fakeCache) Get(ns, key string, ver int, out any) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets++
	it, ok := c.items[ns+"|"+key]
	if !ok || it.version != ver {
		return false, nil
	}
	if err := json.Unmarshal(it.raw, out); err != nil {
		return false, nil
	}
	return true, nil
}

func (c *fakeCache) Set(ns, key string, ver int, ttl time.Duration, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sets = append(c.sets, setCall{Namespace: ns, Key: key, Version: ver, TTL: ttl})
	c.items[ns+"|"+key] = cacheItem{version: ver, raw: raw}
	return nil
}

// seed writes an entry directly without recording a Set call.
func (c *fakeCache) seed(key string, entry any) {
	raw, err := json.Marshal(entry)
	if err != nil {
		panic(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[dashboard.CacheNamespace+"|"+key] = cacheItem{version: dashboard.CacheSchemaVersion, raw: raw}
}

func (c *fakeCache) setsFor(key string) []setCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []setCall
	for _, s := range c.sets {
		if s.Key == key {
			out = append(out, s)
		}
	}
	return out
}

func (c *fakeCache) totalSets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sets)
}

// ---- project reader ----

type fakeProjects struct {
	mu      sync.Mutex
	project dashboard.ProjectMeta
	err     error
}

func (f *fakeProjects) GetActiveProject(_ context.Context, id uuid.UUID) (dashboard.ProjectMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return dashboard.ProjectMeta{}, f.err
	}
	if id != f.project.ID {
		return dashboard.ProjectMeta{}, fmt.Errorf("%w: project", domain.ErrNotFound)
	}
	return f.project, nil
}

func (f *fakeProjects) setDomain(d string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.project.Domain = strPtr(d)
}

// ---- card readers ----

// cardFake is a counting card reader. When block is set it waits until its
// context is done (after signalling entered) and returns the context error.
type cardFake[T any] struct {
	mu      sync.Mutex
	calls   int
	status  dashboard.CardStatus
	value   *T
	err     error
	block   bool
	entered chan struct{}
}

func (f *cardFake[T]) read(ctx context.Context, _ dashboard.ProjectMeta) (dashboard.CardStatus, *T, error) {
	f.mu.Lock()
	f.calls++
	block, entered := f.block, f.entered
	st, v, err := f.status, f.value, f.err
	f.mu.Unlock()
	if block {
		if entered != nil {
			close(entered)
		}
		<-ctx.Done()
		return "", nil, ctx.Err()
	}
	return st, v, err
}

func (f *cardFake[T]) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeAudit struct {
	cardFake[dashboard.AuditSummary]
}

func (f *fakeAudit) ReadAuditSummary(ctx context.Context, p dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AuditSummary, error) {
	return f.read(ctx, p)
}

type fakeSearch struct {
	cardFake[dashboard.SearchSummary]
}

func (f *fakeSearch) ReadSearchSummary(ctx context.Context, p dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.SearchSummary, error) {
	return f.read(ctx, p)
}

type fakeRank struct {
	cardFake[dashboard.RankSummary]
}

func (f *fakeRank) ReadRankSummary(ctx context.Context, p dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.RankSummary, error) {
	return f.read(ctx, p)
}

type fakeAIVis struct {
	cardFake[dashboard.AIVisSummary]
}

func (f *fakeAIVis) ReadAIVisSummary(ctx context.Context, p dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AIVisSummary, error) {
	return f.read(ctx, p)
}

func okAudit() *fakeAudit {
	f := &fakeAudit{}
	f.status, f.value = dashboard.CardStatusOK, &dashboard.AuditSummary{Status: "completed", PagesCrawled: 10}
	return f
}

func okSearch() *fakeSearch {
	f := &fakeSearch{}
	f.status, f.value = dashboard.CardStatusOK, &dashboard.SearchSummary{GSC: dashboard.GSCSummary{Connected: true, WindowDays: 28}}
	return f
}

func okRank() *fakeRank {
	f := &fakeRank{}
	f.status, f.value = dashboard.CardStatusOK, &dashboard.RankSummary{TrackersCount: 1}
	return f
}

func okAIVis() *fakeAIVis {
	f := &fakeAIVis{}
	f.status, f.value = dashboard.CardStatusOK, &dashboard.AIVisSummary{TrackerEnabled: true, Days: 7, Comparison: "comparable"}
	return f
}

// ---- search composite ports ----

type fakeConns struct {
	mu     sync.Mutex
	calls  int
	conns  dashboard.SearchConnections
	status dashboard.CardStatus
	err    error
}

func (f *fakeConns) ReadSearchConnections(_ context.Context, id uuid.UUID) (dashboard.SearchConnections, dashboard.CardStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if id != projectID {
		return dashboard.SearchConnections{}, "", errors.New("unexpected project id")
	}
	return f.conns, f.status, f.err
}

func (f *fakeConns) set(c dashboard.SearchConnections) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.conns = c
}

func (f *fakeConns) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeGSC struct {
	mu          sync.Mutex
	kpiCalls    int
	queryCalls  int
	rowLimits   []int
	kpis        dashboard.GSCKPIs
	kpiErr      error
	recent      []dashboard.EmergingQuery
	baseline    []dashboard.EmergingQuery
	queryErr    error
	gotProjects []uuid.UUID
}

func (f *fakeGSC) ReadKPIs(_ context.Context, id uuid.UUID) (dashboard.GSCKPIs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kpiCalls++
	f.gotProjects = append(f.gotProjects, id)
	return f.kpis, f.kpiErr
}

func (f *fakeGSC) ReadQueryImpressions(_ context.Context, id uuid.UUID, rowLimit int) ([]dashboard.EmergingQuery, []dashboard.EmergingQuery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls++
	f.rowLimits = append(f.rowLimits, rowLimit)
	f.gotProjects = append(f.gotProjects, id)
	if f.queryErr != nil {
		return nil, nil, f.queryErr
	}
	return f.recent, f.baseline, nil
}

type fakeGA4 struct {
	mu        sync.Mutex
	calls     int
	sessions  *int64
	keyEvents *int64
	err       error
}

func (f *fakeGA4) ReadOrganic(_ context.Context, _ uuid.UUID) (*int64, *int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.sessions, f.keyEvents, f.err
}
