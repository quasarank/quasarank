package dashboard_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type svcHarness struct {
	clk      *fakeclock.Clock
	claims   *fakeClaims
	cache    *fakeCache
	projects *fakeProjects
	audit    *fakeAudit
	search   *fakeSearch
	rank     *fakeRank
	aivis    *fakeAIVis
}

func newSvcHarness() *svcHarness {
	return &svcHarness{
		clk:      fakeclock.New(t0),
		claims:   newFakeClaims(),
		cache:    newFakeCache(),
		projects: &fakeProjects{project: testProject("acme.io")},
		audit:    okAudit(),
		search:   okSearch(),
		rank:     okRank(),
		aivis:    okAIVis(),
	}
}

func (h *svcHarness) deps() dashboard.Deps {
	return dashboard.Deps{
		Projects: h.projects,
		Claims:   h.claims,
		Cache:    h.cache,
		Audit:    h.audit,
		Search:   h.search,
		Rank:     h.rank,
		AIVis:    h.aivis,
		Now:      h.clk.Now,
	}
}

func (h *svcHarness) key(s dashboard.Section) string {
	return dashboard.CacheKey(s, testProject("acme.io"))
}

func TestDashboardService_FanOutFaultIsolationAndTimeout(t *testing.T) {
	ctx := context.Background()

	t.Run("rank error is sanitized and isolated", func(t *testing.T) {
		h := newSvcHarness()
		h.rank.status, h.rank.value, h.rank.err = "", nil, errors.New(rawSecretErr)
		resp, err := dashboard.NewService(h.deps()).GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatal(err)
		}
		r := resp.Cards.Rank
		if r.Status != dashboard.CardStatusError || r.Data != nil || r.RefreshError == nil || *r.RefreshError != dashboard.MsgRefreshFailed {
			t.Fatalf("rank card = %+v", r)
		}
		raw, _ := json.Marshal(resp)
		if strings.Contains(string(raw), "hunter2") {
			t.Fatalf("raw upstream error leaked into response: %s", raw)
		}
		if resp.Cards.Audit.Status != dashboard.CardStatusOK || resp.Cards.Search.Status != dashboard.CardStatusOK || resp.Cards.AIVis.Status != dashboard.CardStatusOK {
			t.Fatalf("siblings = %q %q %q, want ok", resp.Cards.Audit.Status, resp.Cards.Search.Status, resp.Cards.AIVis.Status)
		}
		if fin := h.claims.finishesFor(dashboard.ClaimKey(h.key(dashboard.SectionRank))); len(fin) != 1 || fin[0].Cooldown != dashboard.FailureBackoff {
			t.Fatalf("rank finishes = %+v", fin)
		}
	})

	t.Run("per-card deadline is a loader error with backoff", func(t *testing.T) {
		h := newSvcHarness()
		h.audit.block = true
		d := h.deps()
		d.CardTimeout = 10 * time.Millisecond
		resp, err := dashboard.NewService(d).GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatal(err)
		}
		a := resp.Cards.Audit
		if a.Status != dashboard.CardStatusError || a.RefreshError == nil || *a.RefreshError != dashboard.MsgRefreshTimedOut {
			t.Fatalf("audit card = %+v, want error timed out", a)
		}
		if resp.Cards.Search.Status != dashboard.CardStatusOK || resp.Cards.Rank.Status != dashboard.CardStatusOK || resp.Cards.AIVis.Status != dashboard.CardStatusOK {
			t.Fatalf("siblings = %q %q %q, want ok", resp.Cards.Search.Status, resp.Cards.Rank.Status, resp.Cards.AIVis.Status)
		}
		ck := dashboard.ClaimKey(h.key(dashboard.SectionAudit))
		fin := h.claims.finishesFor(ck)
		if len(fin) != 1 || fin[0].Cooldown != dashboard.FailureBackoff || fin[0].CtxErr != nil {
			t.Fatalf("audit finishes = %+v, want one FailureBackoff on a detached ctx", fin)
		}
		if rel := h.claims.releasesFor(ck); len(rel) != 0 {
			t.Fatalf("audit releases = %+v, want none", rel)
		}
	})

	t.Run("per-card deadline with a hit returns stale", func(t *testing.T) {
		h := newSvcHarness()
		h.cache.seed(h.key(dashboard.SectionAudit), dashboard.CacheEntry[dashboard.AuditSummary]{
			Status: dashboard.CardStatusOK, Value: &dashboard.AuditSummary{Status: "completed", PagesCrawled: 7}, FetchedAt: t0.Add(-time.Hour),
		})
		h.audit.block = true
		d := h.deps()
		d.CardTimeout = 10 * time.Millisecond
		resp, err := dashboard.NewService(d).GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatal(err)
		}
		a := resp.Cards.Audit
		if a.Status != dashboard.CardStatusStale || !a.Stale || a.Data == nil || a.Data.PagesCrawled != 7 || a.RefreshError == nil || *a.RefreshError != dashboard.MsgRefreshTimedOut {
			t.Fatalf("audit card = %+v, want stale cached with timeout message", a)
		}
	})

	t.Run("parent cancellation releases and never finishes", func(t *testing.T) {
		h := newSvcHarness()
		h.audit.block = true
		h.audit.entered = make(chan struct{})
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			<-h.audit.entered
			cancel()
		}()
		if _, err := dashboard.NewService(h.deps()).GetOverview(cctx, projectID, dashboard.Options{}); err != nil {
			t.Fatal(err)
		}
		ck := dashboard.ClaimKey(h.key(dashboard.SectionAudit))
		rel := h.claims.releasesFor(ck)
		if len(rel) != 1 || rel[0].Token != fixedTok || rel[0].CtxErr != nil {
			t.Fatalf("audit releases = %+v, want one on a detached ctx", rel)
		}
		if fin := h.claims.finishesFor(ck); len(fin) != 0 {
			t.Fatalf("audit finishes = %+v, want none", fin)
		}
	})

	t.Run("nil reader is not configured with zero writes", func(t *testing.T) {
		h := newSvcHarness()
		d := h.deps()
		d.AIVis = nil
		resp, err := dashboard.NewService(d).GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatal(err)
		}
		c := resp.Cards.AIVis
		if c.Status != dashboard.CardStatusNotConfigured || c.Data != nil || c.RefreshError != nil || c.Stale || c.RefreshInProgress {
			t.Fatalf("ai_vis card = %+v", c)
		}
		k := h.key(dashboard.SectionAIVis)
		if len(h.cache.setsFor(k)) != 0 || len(h.claims.claimsFor(dashboard.ClaimKey(k))) != 0 {
			t.Fatal("nil reader produced cache writes or claims")
		}
		raw, _ := json.Marshal(resp.Cards.AIVis)
		if !strings.Contains(string(raw), `"data":null`) {
			t.Fatalf("ai_vis json = %s, want data null", raw)
		}
	})

	t.Run("missing project is not found", func(t *testing.T) {
		h := newSvcHarness()
		h.projects.err = domain.ErrNotFound
		_, err := dashboard.NewService(h.deps()).GetOverview(ctx, projectID, dashboard.Options{})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if h.claims.totalClaims() != 0 || h.audit.count() != 0 {
			t.Fatal("missing project still ran card loaders")
		}
	})

	t.Run("generated at and project come from the service", func(t *testing.T) {
		h := newSvcHarness()
		resp, err := dashboard.NewService(h.deps()).GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if !resp.GeneratedAt.Equal(t0) {
			t.Fatalf("generated_at = %v, want %v", resp.GeneratedAt, t0)
		}
		if resp.Project.ID != projectID || resp.Project.Domain == nil || *resp.Project.Domain != "acme.io" {
			t.Fatalf("project = %+v", resp.Project)
		}
	})

	t.Run("ai_vis changes are gated on comparison", func(t *testing.T) {
		h := newSvcHarness()
		change := 0.2
		h.aivis.value = &dashboard.AIVisSummary{Comparison: "incomplete", MentionChange: &change, CitationChange: &change}
		resp, err := dashboard.NewService(h.deps()).GetOverview(ctx, projectID, dashboard.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if d := resp.Cards.AIVis.Data; d == nil || d.MentionChange != nil || d.CitationChange != nil {
			t.Fatalf("ai_vis data = %+v, want gated changes", d)
		}
	})
}

func TestDashboardService_RefreshSectionsValidation(t *testing.T) {
	ctx := context.Background()
	h := newSvcHarness()
	svc := dashboard.NewService(h.deps())
	if _, err := svc.GetOverview(ctx, projectID, dashboard.Options{}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Refresh(ctx, projectID, []string{"audit", "bogus"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("Refresh(bogus) err = %v, want ErrValidation", err)
	}
	if h.audit.count() != 1 {
		t.Fatalf("invalid refresh loaded audit: %d", h.audit.count())
	}

	resp, err := svc.Refresh(ctx, projectID, []string{"search"})
	if err != nil {
		t.Fatal(err)
	}
	if got := []int{h.audit.count(), h.search.count(), h.rank.count(), h.aivis.count()}; got[0] != 1 || got[1] != 2 || got[2] != 1 || got[3] != 1 {
		t.Fatalf("loads audit/search/rank/ai_vis = %v, want [1 2 1 1]", got)
	}
	for name, st := range map[string]dashboard.CardStatus{
		"audit": resp.Cards.Audit.Status, "search": resp.Cards.Search.Status, "rank": resp.Cards.Rank.Status, "ai_vis": resp.Cards.AIVis.Status,
	} {
		if st != dashboard.CardStatusOK {
			t.Fatalf("%s status = %q, want ok", name, st)
		}
	}

	if _, err := svc.Refresh(ctx, projectID, nil); err != nil {
		t.Fatal(err)
	}
	if got := []int{h.audit.count(), h.search.count(), h.rank.count(), h.aivis.count()}; got[0] != 2 || got[1] != 3 || got[2] != 2 || got[3] != 2 {
		t.Fatalf("loads after full refresh = %v, want [2 3 2 2]", got)
	}

	secs, err := dashboard.ParseSections([]string{" ai_vis ", "audit", "audit"})
	if err != nil {
		t.Fatal(err)
	}
	if len(secs) != 2 || secs[0] != dashboard.SectionAudit || secs[1] != dashboard.SectionAIVis {
		t.Fatalf("ParseSections = %v, want [audit ai_vis]", secs)
	}
}

func TestDashboardResponse_JSONKeys(t *testing.T) {
	h := newSvcHarness()
	resp, err := dashboard.NewService(h.deps()).GetOverview(context.Background(), projectID, dashboard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"project", "cards", "generated_at"} {
		if _, ok := top[k]; !ok {
			t.Fatalf("missing top-level key %q in %s", k, raw)
		}
	}
	var project, cards map[string]json.RawMessage
	_ = json.Unmarshal(top["project"], &project)
	_ = json.Unmarshal(top["cards"], &cards)
	for _, k := range []string{"id", "name", "brand_name", "domain", "default_country", "location_code", "default_language"} {
		if _, ok := project[k]; !ok {
			t.Fatalf("missing project key %q", k)
		}
	}
	for _, k := range []string{"audit", "search", "rank", "ai_vis"} {
		if _, ok := cards[k]; !ok {
			t.Fatalf("missing card key %q", k)
		}
	}
	var env map[string]json.RawMessage
	_ = json.Unmarshal(cards["audit"], &env)
	for _, k := range []string{"status", "fetched_at", "stale", "refresh_in_progress", "data"} {
		if _, ok := env[k]; !ok {
			t.Fatalf("missing envelope key %q", k)
		}
	}
}
