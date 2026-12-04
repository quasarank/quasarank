package rank_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

func mustAddKeywords(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, cfg rank.Config, req rank.AddKeywordsRequest) rank.AddKeywordsResult {
	t.Helper()
	res, err := svc.AddKeywords(f.ctx, cfg.ProjectID, cfg.ID, req)
	if err != nil {
		t.Fatalf("AddKeywords(%v): %v", req.Keywords, err)
	}
	return res
}

func storedKeywords(t *testing.T, f *rankFixture, cfg rank.Config) map[string]rank.Keyword {
	t.Helper()
	kws, err := f.repo.ListKeywords(f.ctx, cfg.ID)
	if err != nil {
		t.Fatalf("ListKeywords: %v", err)
	}
	out := make(map[string]rank.Keyword, len(kws))
	for _, k := range kws {
		out[k.Keyword] = k
	}
	return out
}

func seedNationalMetric(t *testing.T, f *rankFixture, projectID uuid.UUID, kw string, volume, kd int, cpc float64, at time.Time) {
	t.Helper()
	if _, err := f.bundle.KeywordsRepo.UpsertKeywordMetrics(f.ctx, projectID, []keywords.KeywordMetricUpsert{{
		Keyword: kw, LocationCode: 2840, LanguageCode: "en",
		SearchVolume: &volume, KeywordDifficulty: &kd, CPC: &cpc, FetchedAt: at,
	}}); err != nil {
		t.Fatalf("UpsertKeywordMetrics: %v", err)
	}
}

func manualConfig(dom string) rank.CreateConfigRequest {
	return rank.CreateConfigRequest{Domain: dom, ScheduleInterval: rankStrPtr(rank.IntervalManual)}
}

func TestService_AddKeywords_FoldDedupeCapacityAndCachedMetrics(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID

		// Turkish locale fold: the in-batch twin is skipped, then dotted and dotless twins
		// of stored keywords are skipped.
		tr := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{
			Domain: "example.com", CountryCode: rankStrPtr("TR"), LanguageCode: rankStrPtr("tr"), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		res := mustAddKeywords(t, f, svc, tr, rank.AddKeywordsRequest{Keywords: []string{"İstanbul", "KIRMIZI", "İstanbul"}})
		if res.Added != 2 || res.Skipped != 1 || len(res.AddedIDs) != 2 || res.OverLimit != nil {
			t.Fatalf("tr add = %+v, want Added 2 Skipped 1", res)
		}
		stored := storedKeywords(t, f, tr)
		if _, ok := stored["istanbul"]; !ok || len(stored) != 2 {
			t.Fatalf("stored = %v, want istanbul and kırmızı", stored)
		}
		if _, ok := stored["kırmızı"]; !ok {
			t.Fatalf("stored = %v, want kırmızı", stored)
		}
		res = mustAddKeywords(t, f, svc, tr, rank.AddKeywordsRequest{Keywords: []string{"i̇stanbul", "ISTANBUL"}})
		if res.Added != 0 || res.Skipped != 2 {
			t.Fatalf("tr twins add = %+v, want Added 0 Skipped 2", res)
		}

		// match_case keeps case variants apart.
		mc := mustCreateConfig(t, f, svc, pid, manualConfig("case.example.com"))
		res = mustAddKeywords(t, f, svc, mc, rank.AddKeywordsRequest{Keywords: []string{"Nodex", "nodex"}, MatchCase: true})
		if res.Added != 2 || res.Skipped != 0 {
			t.Fatalf("match_case add = %+v, want Added 2", res)
		}
		if k := storedKeywords(t, f, mc)["Nodex"]; !k.MatchCase {
			t.Fatalf("Nodex match_case = %v, want true", k.MatchCase)
		}

		// Capacity: 4,999 stored plus 3 more adds 1 and reports 2 over the limit.
		capCfg := mustCreateConfig(t, f, svc, pid, manualConfig("cap.example.com"))
		seed := make([]rank.NewKeyword, rank.MaxKeywordsPerConfig-1)
		for i := range seed {
			seed[i] = rank.NewKeyword{Keyword: fmt.Sprintf("seed keyword %04d", i), CreatedAt: f.clk.Now()}
		}
		if _, err := f.repo.InsertKeywords(f.ctx, pid, capCfg.ID, seed); err != nil {
			t.Fatalf("seed keywords: %v", err)
		}
		res = mustAddKeywords(t, f, svc, capCfg, rank.AddKeywordsRequest{Keywords: []string{"one", "two", "three"}})
		if res.Added != 1 || res.OverLimit == nil || *res.OverLimit != (rank.OverLimit{Limit: rank.MaxKeywordsPerConfig, NotAdded: 2}) {
			t.Fatalf("capacity add = %+v (over_limit %+v), want Added 1 OverLimit{5000 2}", res, res.OverLimit)
		}

		// A national config hydrates cached metrics at $0.
		fetched := rankFixtureStart.Add(-48 * time.Hour)
		seedNationalMetric(t, f, pid, "crm software", 1200, 45, 3.5, fetched)
		nat := mustCreateConfig(t, f, svc, pid, manualConfig("metrics.example.com"))
		mustAddKeywords(t, f, svc, nat, rank.AddKeywordsRequest{Keywords: []string{"CRM Software", "unseen phrase"}})
		got := storedKeywords(t, f, nat)
		crm := got["crm software"]
		if crm.SearchVolume == nil || *crm.SearchVolume != 1200 || crm.KeywordDifficulty == nil || *crm.KeywordDifficulty != 45 ||
			crm.CPC == nil || *crm.CPC != 3.5 || crm.MetricsFetchedAt == nil || !crm.MetricsFetchedAt.Equal(fetched) {
			t.Fatalf("hydrated crm software = %+v, want 1200/45/3.5 at %v", crm, fetched)
		}
		if !crm.CreatedAt.Equal(f.clk.Now()) {
			t.Fatalf("created_at = %v, want the service clock %v", crm.CreatedAt, f.clk.Now())
		}
		if miss := got["unseen phrase"]; miss.SearchVolume != nil || miss.MetricsFetchedAt != nil {
			t.Fatalf("uncached keyword metrics = %+v, want NULL", miss)
		}

		if n := f.fake.TotalCalls(); n != 0 {
			t.Fatalf("fake calls = %d, want 0", n)
		}
		if n := f.jobCount(t, pid); n != 0 {
			t.Fatalf("jobs rows = %d, want 0 (no auto-check)", n)
		}
	})
}

func TestRankService_CityScopeSkipsCachedMetrics(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		cache := &countingMetricsCache{MetricsCache: f.bundle.KeywordsRepo}
		svc := f.service(func(o *rank.ServiceOptions) { o.MetricsCache = cache })
		pid := f.project.ID
		seedNationalMetric(t, f, pid, "crm software", 1200, 45, 3.5, rankFixtureStart)

		city := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{
			Domain: "example.com", LocationName: rankStrPtr(austin), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		probes := f.fake.TotalCalls()
		mustAddKeywords(t, f, svc, city, rank.AddKeywordsRequest{Keywords: []string{"crm software"}})
		if n := cache.calls.Load(); n != 0 {
			t.Fatalf("MetricsCache calls for a city config = %d, want 0", n)
		}
		if k := storedKeywords(t, f, city)["crm software"]; k.SearchVolume != nil || k.MetricsFetchedAt != nil {
			t.Fatalf("city keyword metrics = %+v, want NULL", k)
		}
		if n := f.fake.TotalCalls(); n != probes {
			t.Fatalf("fake calls during city add = %d, want 0", n-probes)
		}

		// The national control reads the cache exactly once.
		nat := mustCreateConfig(t, f, svc, pid, manualConfig("national.example.com"))
		mustAddKeywords(t, f, svc, nat, rank.AddKeywordsRequest{Keywords: []string{"crm software"}})
		if n := cache.calls.Load(); n != 1 {
			t.Fatalf("MetricsCache calls for a national config = %d, want 1", n)
		}
	})
}

// racingRepo inserts extra keywords right before each InsertKeywords, simulating a
// concurrent add that lands between the pre-insert estimate and the insert.
type racingRepo struct {
	rank.Repository
	extras []string
	once   sync.Once
}

func (r *racingRepo) InsertKeywords(ctx context.Context, projectID, configID uuid.UUID, kws []rank.NewKeyword) ([]rank.Keyword, error) {
	var err error
	r.once.Do(func() {
		extra := make([]rank.NewKeyword, len(r.extras))
		for i, e := range r.extras {
			extra[i] = rank.NewKeyword{Keyword: e}
		}
		_, err = r.Repository.InsertKeywords(ctx, projectID, configID, extra)
	})
	if err != nil {
		return nil, err
	}
	return r.Repository.InsertKeywords(ctx, projectID, configID, kws)
}

func numberedKeywords(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s %02d", prefix, i+1)
	}
	return out
}

func TestService_AddKeywords_ScheduledCeilingRaceRollback(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		weekly := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com"})
		mustAddKeywords(t, f, svc, weekly, rank.AddKeywordsRequest{Keywords: numberedKeywords("tracked", 10)}) // 66 credits

		// 11 keywords (73 credits) exceed a 70-credit ceiling before any insert.
		_, err := svc.AddKeywords(f.ctx, pid, weekly.ID, rank.AddKeywordsRequest{Keywords: []string{"extra"}, MaxEstimatedScheduledCheckCredits: rankPtr(70)})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("pre-insert ceiling err = %v, want ErrValidation", err)
		}
		if n, _ := f.repo.CountKeywords(f.ctx, weekly.ID); n != 10 {
			t.Fatalf("keywords after refused add = %d, want 10", n)
		}

		// A concurrent add pushes the re-estimate to 139 credits: only our rows roll back.
		racing := &racingRepo{Repository: f.repo, extras: numberedKeywords("racer", 10)}
		raceSvc := f.service(func(o *rank.ServiceOptions) { o.Repo = racing })
		_, err = raceSvc.AddKeywords(f.ctx, pid, weekly.ID, rank.AddKeywordsRequest{Keywords: []string{"extra"}, MaxEstimatedScheduledCheckCredits: rankPtr(100)})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("post-insert ceiling err = %v, want ErrValidation", err)
		}
		stored := storedKeywords(t, f, weekly)
		if _, ok := stored["extra"]; ok || len(stored) != 20 {
			t.Fatalf("after rollback: %d keywords, extra present %v; want 20 without extra", len(stored), ok)
		}
		if _, ok := stored["racer 01"]; !ok {
			t.Fatal("the concurrent rows were rolled back too")
		}

		// The UI path (nil ceiling) is exempt.
		res := mustAddKeywords(t, f, svc, weekly, rank.AddKeywordsRequest{Keywords: []string{"extra"}})
		if res.Added != 1 {
			t.Fatalf("UI add = %+v, want Added 1", res)
		}
	})
}

func TestService_RemoveKeywords_SnapshotsSurvive(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		cfg := mustCreateConfig(t, f, svc, pid, manualConfig("example.com"))
		res := mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{"keyword a", "keyword b"}})
		kwA := storedKeywords(t, f, cfg)["keyword a"].ID

		for i := range 3 {
			started := f.clk.Now().Add(time.Duration(i-3) * 24 * time.Hour)
			run, err := f.repo.TryCreateRun(f.ctx, rank.Run{
				ConfigID: cfg.ID, ProjectID: pid, Trigger: rank.TriggerManual, Status: rank.RunRunning, StartedAt: started,
			})
			if err != nil {
				t.Fatalf("TryCreateRun %d: %v", i, err)
			}
			if _, err := f.repo.InsertSnapshots(f.ctx, []rank.Snapshot{{
				RunID: run.ID, ConfigID: cfg.ID, ProjectID: pid, KeywordID: kwA, Keyword: "keyword a",
				Device: rank.DeviceDesktop, Position: rankPtr(i + 1), CheckedAt: started.Add(time.Minute),
			}}); err != nil {
				t.Fatalf("InsertSnapshots %d: %v", i, err)
			}
			done := started.Add(2 * time.Minute)
			if ok, err := f.repo.TransitionRun(f.ctx, run.ID, rank.RunUpdate{Status: rank.RunCompleted, KeywordsTotal: rankPtr(2), CompletedAt: &done}); err != nil || !ok {
				t.Fatalf("TransitionRun %d: %v %v", i, ok, err)
			}
		}

		removed, err := svc.RemoveKeywords(f.ctx, pid, cfg.ID, []uuid.UUID{kwA})
		if err != nil || removed.Removed != 1 || !reflect.DeepEqual(removed.RemovedIDs, []uuid.UUID{kwA}) {
			t.Fatalf("RemoveKeywords = %+v, %v; want Removed 1 [%s]", removed, err, kwA)
		}
		left := storedKeywords(t, f, cfg)
		if _, ok := left["keyword a"]; ok || len(left) != len(res.AddedIDs)-1 {
			t.Fatalf("keywords after remove = %v", left)
		}

		// The snapshots survive at the repository level.
		history, err := f.repo.GetKeywordHistory(f.ctx, cfg.ID, kwA, f.clk.Now().AddDate(0, 0, -rank.DefaultHistoryDays))
		if err != nil || len(history) != 3 {
			t.Fatalf("GetKeywordHistory = %d points, %v; want 3", len(history), err)
		}
		matrix, err := f.repo.GetPositionMatrix(f.ctx, cfg.ID, rank.DeviceDesktop, rank.DefaultMatrixRuns, &kwA)
		if err != nil {
			t.Fatalf("GetPositionMatrix: %v", err)
		}
		if len(matrix.Runs) != 3 || len(matrix.Snapshots) != 3 || !matrix.Removed[kwA] {
			t.Fatalf("matrix = %d runs, %d snapshots, removed %v; want 3, 3, true", len(matrix.Runs), len(matrix.Snapshots), matrix.Removed[kwA])
		}

		// And at the service level (R30-F4).
		points, err := svc.GetKeywordHistory(f.ctx, pid, cfg.ID, kwA, rank.DefaultHistoryDays)
		if err != nil || len(points) != 3 {
			t.Fatalf("service GetKeywordHistory = %d points, %v; want 3", len(points), err)
		}
		pm, err := svc.GetPositionMatrix(f.ctx, pid, cfg.ID, rank.DeviceDesktop, rank.DefaultMatrixRuns, &kwA)
		if err != nil {
			t.Fatalf("service GetPositionMatrix: %v", err)
		}
		checked := 0
		for _, c := range pm.Cells {
			if c.Checked && c.KeywordID == kwA {
				checked++
			}
		}
		if len(pm.Keywords) != 1 || !pm.Keywords[0].Removed || len(pm.Cells) != 3 || checked != 3 {
			t.Fatalf("service matrix = %d keywords (removed %v), %d cells, %d checked; want 1 removed, 3 checked cells",
				len(pm.Keywords), len(pm.Keywords) == 1 && pm.Keywords[0].Removed, len(pm.Cells), checked)
		}
	})
}

// stubRefresher records GetKeywordMetrics inputs and replies with fixed rows or an error.
type stubRefresher struct {
	mu        sync.Mutex
	calls     []keywords.GetKeywordMetricsInput
	projectID []*uuid.UUID
	rows      []keywords.KeywordResearchRow
	err       error
}

func (s *stubRefresher) GetKeywordMetrics(ctx context.Context, in keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, in)
	s.projectID = append(s.projectID, external.CallOptionsFromContext(ctx).ProjectID)
	if s.err != nil {
		return keywords.GetKeywordMetricsResult{}, s.err
	}
	return keywords.GetKeywordMetricsResult{Rows: s.rows}, nil
}

func TestService_PinAndRefreshMetrics(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		stub := &stubRefresher{rows: []keywords.KeywordResearchRow{{
			Keyword: "crm software", SearchVolume: rankPtr(90), KeywordDifficulty: rankPtr(30), CPC: rankPtr(2.0),
		}}}
		svc := f.service(func(o *rank.ServiceOptions) { o.Metrics = stub })
		pid := f.project.ID

		cfg := mustCreateConfig(t, f, svc, pid, manualConfig("example.com"))
		for _, kw := range []string{"alpha", "beta", "gamma"} {
			mustAddKeywords(t, f, svc, cfg, rank.AddKeywordsRequest{Keywords: []string{kw}})
			f.clk.Advance(time.Minute)
		}
		byText := storedKeywords(t, f, cfg)
		pinIDs := []uuid.UUID{byText["beta"].ID, byText["gamma"].ID}

		n, err := svc.SetKeywordsPinned(f.ctx, pid, cfg.ID, pinIDs, true)
		if err != nil || n != 2 {
			t.Fatalf("pin = %d, %v; want 2", n, err)
		}
		listed, err := svc.ListKeywords(f.ctx, pid, cfg.ID)
		if err != nil || len(listed) != 3 {
			t.Fatalf("ListKeywords = %d, %v", len(listed), err)
		}
		if listed[2].Keyword != "alpha" || listed[0].PinnedAt == nil || !listed[0].PinnedAt.Equal(f.clk.Now()) || listed[1].PinnedAt == nil {
			t.Fatalf("pin order = %s(%v), %s, %s; want pinned first at the clock, alpha last", listed[0].Keyword, listed[0].PinnedAt, listed[1].Keyword, listed[2].Keyword)
		}
		if n, err := svc.SetKeywordsPinned(f.ctx, pid, cfg.ID, pinIDs, false); err != nil || n != 2 {
			t.Fatalf("unpin = %d, %v; want 2", n, err)
		}
		for _, k := range storedKeywords(t, f, cfg) {
			if k.PinnedAt != nil {
				t.Fatalf("%s still pinned after unpin", k.Keyword)
			}
		}

		// A city config refreshes through the metrics service with its location name and
		// the caller's ceiling, under the project's budget context.
		city := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{
			Domain: "example.com", LocationName: rankStrPtr(austin), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		mustAddKeywords(t, f, svc, city, rank.AddKeywordsRequest{Keywords: []string{"crm software", "rare phrase"}})
		f.clk.Advance(time.Hour)
		out, err := svc.RefreshMetrics(f.ctx, pid, city.ID, rank.RefreshMetricsRequest{MaxCostUSD: rankPtr(0.25)})
		if err != nil || out.Updated != 1 || out.Missing != 1 {
			t.Fatalf("RefreshMetrics = %+v, %v; want Updated 1 Missing 1", out, err)
		}
		if len(stub.calls) != 1 {
			t.Fatalf("refresher calls = %d, want 1", len(stub.calls))
		}
		in := stub.calls[0]
		if in.ProjectID != pid || in.LocationName != austin || in.MaxCostUSD == nil || *in.MaxCostUSD != 0.25 ||
			in.LocationCode == nil || *in.LocationCode != 2840 || in.LanguageCode == nil || *in.LanguageCode != "en" {
			t.Fatalf("refresher input = %+v", in)
		}
		if gotKW := slices.Sorted(slices.Values(in.Keywords)); !reflect.DeepEqual(gotKW, []string{"crm software", "rare phrase"}) {
			t.Fatalf("refresher keywords = %v", in.Keywords)
		}
		if p := stub.projectID[0]; p == nil || *p != pid {
			t.Fatalf("refresh budget project = %v, want %s", p, pid)
		}
		crm := storedKeywords(t, f, city)["crm software"]
		if crm.SearchVolume == nil || *crm.SearchVolume != 90 || crm.MetricsFetchedAt == nil || !crm.MetricsFetchedAt.Equal(f.clk.Now()) {
			t.Fatalf("refreshed crm software = %+v, want volume 90 at %v", crm, f.clk.Now())
		}

		stub.err = fmt.Errorf("%w: DataForSEO credentials are missing", domain.ErrExternalNotConfigured)
		if _, err := svc.RefreshMetrics(f.ctx, pid, city.ID, rank.RefreshMetricsRequest{}); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("RefreshMetrics err = %v, want ErrExternalNotConfigured", err)
		}
	})
}

func TestService_CrossProjectIsolation(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		stub := &stubRefresher{}
		svc := f.service(func(o *rank.ServiceOptions) { o.Metrics = stub })
		projA := f.project.ID
		projB := f.newProject(t, rankStrPtr("other.example.org")).ID

		cfgA := mustCreateConfig(t, f, svc, projA, rank.CreateConfigRequest{Domain: "example.com"})
		mustAddKeywords(t, f, svc, cfgA, rank.AddKeywordsRequest{Keywords: []string{"alpha"}})
		cfgB := mustCreateConfig(t, f, svc, projB, manualConfig("other.example.org"))
		mustAddKeywords(t, f, svc, cfgB, rank.AddKeywordsRequest{Keywords: []string{"beta"}})
		kwA := storedKeywords(t, f, cfgA)["alpha"].ID
		kwB := storedKeywords(t, f, cfgB)["beta"].ID
		callsBefore := f.fake.TotalCalls()

		ctx := f.ctx
		calls := map[string]func() error{
			"GetConfig": func() error { _, err := svc.GetConfig(ctx, projB, cfgA.ID); return err },
			"UpdateConfig": func() error {
				_, err := svc.UpdateConfig(ctx, projB, cfgA.ID, rank.UpdateConfigRequest{Devices: rankStrPtr(rank.DeviceDesktop), LocationName: rankStrPtr(austin)})
				return err
			},
			"ArchiveConfig": func() error { return svc.ArchiveConfig(ctx, projB, cfgA.ID) },
			"DeleteConfig":  func() error { return svc.DeleteConfig(ctx, projB, cfgA.ID) },
			"ListKeywords":  func() error { _, err := svc.ListKeywords(ctx, projB, cfgA.ID); return err },
			"AddKeywords": func() error {
				_, err := svc.AddKeywords(ctx, projB, cfgA.ID, rank.AddKeywordsRequest{Keywords: []string{"intruder"}})
				return err
			},
			"RemoveKeywords": func() error { _, err := svc.RemoveKeywords(ctx, projB, cfgA.ID, []uuid.UUID{kwA}); return err },
			"SetKeywordsPinned": func() error {
				_, err := svc.SetKeywordsPinned(ctx, projB, cfgA.ID, []uuid.UUID{kwA}, true)
				return err
			},
			"RefreshMetrics": func() error {
				_, err := svc.RefreshMetrics(ctx, projB, cfgA.ID, rank.RefreshMetricsRequest{})
				return err
			},
			"RemoveKeywords(foreign id)": func() error { _, err := svc.RemoveKeywords(ctx, projA, cfgA.ID, []uuid.UUID{kwA, kwB}); return err },
			"SetKeywordsPinned(foreign id)": func() error {
				_, err := svc.SetKeywordsPinned(ctx, projA, cfgA.ID, []uuid.UUID{kwA, kwB}, true)
				return err
			},
			"RefreshMetrics(foreign id)": func() error {
				_, err := svc.RefreshMetrics(ctx, projA, cfgA.ID, rank.RefreshMetricsRequest{KeywordIDs: []uuid.UUID{kwB}})
				return err
			},
			"EstimateCost": func() error {
				_, err := svc.EstimateCost(ctx, projB, cfgA.ID, rank.EstimateRequest{AdditionalKeywordCount: 1})
				return err
			},
			"TriggerRun":   func() error { _, err := svc.TriggerRun(ctx, projB, cfgA.ID, rank.TriggerRunRequest{}); return err },
			"GetLatestRun": func() error { _, err := svc.GetLatestRun(ctx, projB, cfgA.ID); return err },
			"ListRuns":     func() error { _, err := svc.ListRuns(ctx, projB, cfgA.ID, 20); return err },
			"GetLatestResults": func() error {
				_, err := svc.GetLatestResults(ctx, projB, cfgA.ID, rank.DefaultComparePeriod)
				return err
			},
			"GetKeywordHistory": func() error {
				_, err := svc.GetKeywordHistory(ctx, projB, cfgA.ID, kwA, rank.DefaultHistoryDays)
				return err
			},
			"GetConfigTrend": func() error {
				_, err := svc.GetConfigTrend(ctx, projB, cfgA.ID, rank.DeviceDesktop, rank.DefaultHistoryDays)
				return err
			},
			"GetPositionMatrix": func() error {
				_, err := svc.GetPositionMatrix(ctx, projB, cfgA.ID, rank.DeviceDesktop, rank.DefaultMatrixRuns, nil)
				return err
			},
		}
		for name, call := range calls {
			if err := call(); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s err = %v, want ErrNotFound", name, err)
			}
		}

		// Nothing changed and nothing reached the vendor.
		after, err := svc.GetConfig(ctx, projA, cfgA.ID)
		if err != nil || !after.IsActive || after.Devices != rank.DevicesBoth || after.LocationName != nil {
			t.Fatalf("cfgA after = %+v, %v; want unchanged", after, err)
		}
		if !f.schedule(t, after).Enabled {
			t.Fatal("cfgA schedule disabled")
		}
		for _, c := range []rank.Config{cfgA, cfgB} {
			kws := storedKeywords(t, f, c)
			if len(kws) != 1 {
				t.Fatalf("config %s keywords = %v, want 1", c.Domain, kws)
			}
			for _, k := range kws {
				if k.PinnedAt != nil {
					t.Fatalf("keyword %s was pinned", k.Keyword)
				}
			}
		}
		if n := f.fake.TotalCalls(); n != callsBefore {
			t.Fatalf("fake calls = %d, want 0", n-callsBefore)
		}
		if len(stub.calls) != 0 {
			t.Fatalf("refresher calls = %d, want 0", len(stub.calls))
		}
		if n := f.jobCount(t, projA) + f.jobCount(t, projB); n != 0 {
			t.Fatalf("jobs rows = %d, want 0", n)
		}
	})
}
