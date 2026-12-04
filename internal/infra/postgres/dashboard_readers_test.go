package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/migrations"
)

var dashT0PG = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

func dashNowPG() time.Time { return dashT0PG }

func dashProjectPG(id uuid.UUID, dom string) dashboard.ProjectMeta {
	p := dashboard.ProjectMeta{ID: id, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"}
	if dom != "" {
		p.Domain = &dom
	}
	return p
}

func dashMarshalPG(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// ---- audit fixtures ----

func insertDashAuditPG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID, startURL string, startedAt time.Time, pagesCrawled, pagesTotal int, completed bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	status, phase := "running", "crawling"
	var completedAt any
	if completed {
		status, phase = "completed", "completed"
		completedAt = startedAt.Add(20 * time.Minute)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.audits (id, project_id, start_url, status, pages_crawled, pages_total, current_phase, started_at, completed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
	`, id, projectID, startURL, status, pagesCrawled, pagesTotal, phase, startedAt, completedAt); err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	return id
}

func insertDashIssuePG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, auditID uuid.UUID, pageURL, issueType, severity string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.audit_issues (id, audit_id, page_url, issue_type, severity)
		VALUES ($1, $2, $3, $4, $5)
	`, uuid.NewString(), auditID, pageURL, issueType, severity); err != nil {
		t.Fatalf("insert audit issue: %v", err)
	}
}

func insertDashLighthousePG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, auditID uuid.UUID, pageURL, strategy string, perf, a11y, bp, seo *int) {
	t.Helper()
	pageID := uuid.NewString()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.audit_pages (id, audit_id, url) VALUES ($1, $2, $3)
	`, pageID, auditID, pageURL); err != nil {
		t.Fatalf("insert audit page: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.audit_lighthouse_results (id, audit_id, page_id, strategy, performance_score, accessibility_score, best_practices_score, seo_score)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, uuid.NewString(), auditID, pageID, strategy, perf, a11y, bp, seo); err != nil {
		t.Fatalf("insert lighthouse result: %v", err)
	}
}

func dashFloatEq(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) < 1e-6
}

func TestDashboardAuditReader_LatestAuditHostMatchAndHealth(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	reader := postgres.NewDashboardAuditReader(pool)

	proj := insertGoogleTestProjectPG(t, ctx, pool, "acme.io", false)
	acme := insertDashAuditPG(t, ctx, pool, proj, "https://www.acme.io/", dashT0PG.Add(-2*time.Hour), 10, 12, true)
	other := insertDashAuditPG(t, ctx, pool, proj, "https://other.io/", dashT0PG.Add(-time.Hour), 0, 0, false)

	insertDashIssuePG(t, ctx, pool, acme, "https://www.acme.io/a", "missing_title", "critical")
	insertDashIssuePG(t, ctx, pool, acme, "https://www.acme.io/a", "thin_content", "warning")
	insertDashIssuePG(t, ctx, pool, acme, "https://www.acme.io/b", "thin_content", "warning")
	insertDashIssuePG(t, ctx, pool, acme, "https://www.acme.io/c", "missing_alt", "info")
	insertDashLighthousePG(t, ctx, pool, acme, "https://www.acme.io/a", "mobile", rankPtrPG(80), rankPtrPG(90), nil, rankPtrPG(100))
	insertDashLighthousePG(t, ctx, pool, acme, "https://www.acme.io/b", "mobile", rankPtrPG(60), nil, nil, rankPtrPG(90))

	// The newer other.io audit ranks by severity, then affected pages DESC,
	// then issue type ASC, capped at 3 (z_info on 5 pages is dropped).
	for i, page := range []string{"p1", "p2", "p3"} {
		insertDashIssuePG(t, ctx, pool, other, "https://other.io/"+page, "c_warn", "warning")
		if i < 2 {
			insertDashIssuePG(t, ctx, pool, other, "https://other.io/"+page, "b_warn", "warning")
			insertDashIssuePG(t, ctx, pool, other, "https://other.io/"+page, "a_warn", "warning")
		}
	}
	for _, page := range []string{"p1", "p2", "p3", "p4", "p5"} {
		insertDashIssuePG(t, ctx, pool, other, "https://other.io/"+page, "z_info", "info")
	}

	status, got, err := reader.ReadAuditSummary(ctx, dashProjectPG(proj, "acme.io"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("ReadAuditSummary(acme.io) = (%q, %v, %v), want ok", status, got, err)
	}
	if got.AuditID != acme {
		t.Fatalf("audit_id = %s, want the older www.acme.io audit %s", got.AuditID, acme)
	}
	if got.Status != "completed" || got.StartURL != "https://www.acme.io/" || got.CurrentPhase != "completed" {
		t.Fatalf("status/start_url/phase = %q/%q/%q", got.Status, got.StartURL, got.CurrentPhase)
	}
	if got.PagesCrawled != 10 || got.PagesTotal != 12 {
		t.Fatalf("pages = %d/%d, want 10/12", got.PagesCrawled, got.PagesTotal)
	}
	if got.CriticalCount != 1 || got.WarningCount != 2 || got.InfoCount != 1 {
		t.Fatalf("counts = %d/%d/%d, want 1/2/1", got.CriticalCount, got.WarningCount, got.InfoCount)
	}
	if got.HealthScore == nil || *got.HealthScore != 87 {
		t.Fatalf("health_score = %s, want 87", dashMarshalPG(t, got.HealthScore))
	}
	if !got.StartedAt.Equal(dashT0PG.Add(-2*time.Hour)) || got.CompletedAt == nil || !got.CompletedAt.Equal(dashT0PG.Add(-100*time.Minute)) {
		t.Fatalf("started_at/completed_at = %v/%v", got.StartedAt, got.CompletedAt)
	}
	lh := got.LighthouseAvg
	if lh == nil || !dashFloatEq(lh.Performance, 70) || !dashFloatEq(lh.Accessibility, 90) || lh.BestPractices != nil || !dashFloatEq(lh.SEO, 95) {
		t.Fatalf("lighthouse_avg = %s, want perf 70, a11y 90, best_practices null, seo 95", dashMarshalPG(t, lh))
	}
	wantTop := []dashboard.TopIssue{
		{IssueType: "missing_title", Severity: "critical", AffectedPages: 1},
		{IssueType: "thin_content", Severity: "warning", AffectedPages: 2},
		{IssueType: "missing_alt", Severity: "info", AffectedPages: 1},
	}
	if !reflect.DeepEqual(got.TopIssues, wantTop) {
		t.Fatalf("top_issues = %+v, want %+v", got.TopIssues, wantTop)
	}

	status, got, err = reader.ReadAuditSummary(ctx, dashProjectPG(proj, ""))
	if err != nil || status != dashboard.CardStatusOK || got == nil || got.AuditID != other {
		t.Fatalf("nil domain = (%q, %+v, %v), want the newest audit %s", status, got, err, other)
	}
	wantOtherTop := []dashboard.TopIssue{
		{IssueType: "c_warn", Severity: "warning", AffectedPages: 3},
		{IssueType: "a_warn", Severity: "warning", AffectedPages: 2},
		{IssueType: "b_warn", Severity: "warning", AffectedPages: 2},
	}
	if !reflect.DeepEqual(got.TopIssues, wantOtherTop) {
		t.Fatalf("top_issues (nil domain) = %+v, want %+v", got.TopIssues, wantOtherTop)
	}
	if got.HealthScore != nil || got.LighthouseAvg != nil || got.CompletedAt != nil {
		t.Fatalf("zero-page audit: health=%v lighthouse=%v completed=%v, want all nil", got.HealthScore, got.LighthouseAvg, got.CompletedAt)
	}

	if status, got, err := reader.ReadAuditSummary(ctx, dashProjectPG(proj, "nomatch.io")); err != nil || status != dashboard.CardStatusEmpty || got != nil {
		t.Fatalf("unmatched domain = (%q, %v, %v), want (empty, nil, nil)", status, got, err)
	}

	bare := insertGoogleTestProjectPG(t, ctx, pool, "bare.io", false)
	if status, got, err := reader.ReadAuditSummary(ctx, dashProjectPG(bare, "bare.io")); err != nil || status != dashboard.CardStatusEmpty || got != nil {
		t.Fatalf("no audits = (%q, %v, %v), want (empty, nil, nil)", status, got, err)
	}

	clean := insertGoogleTestProjectPG(t, ctx, pool, "clean.io", false)
	insertDashAuditPG(t, ctx, pool, clean, "https://clean.io/", dashT0PG, 4, 4, true)
	status, got, err = reader.ReadAuditSummary(ctx, dashProjectPG(clean, "clean.io"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("clean audit = (%q, %v, %v), want ok", status, got, err)
	}
	if js := dashMarshalPG(t, got); !strings.Contains(js, `"top_issues":[]`) || !strings.Contains(js, `"health_score":100`) {
		t.Fatalf("clean audit JSON = %s, want top_issues [] and health_score 100", js)
	}
}

// ---- rank fixtures ----

func dashRankRunPG(t *testing.T, ctx context.Context, repo rank.Repository, cfg rank.Config, startedAt time.Time, status string, snaps func(rank.Run) []rank.Snapshot) {
	t.Helper()
	run := mustCreateRankRunPG(t, ctx, repo, cfg, startedAt, false)
	list := snaps(run)
	if _, err := repo.InsertSnapshots(ctx, list); err != nil {
		t.Fatalf("InsertSnapshots: %v", err)
	}
	if status != rank.RunRunning {
		mustFinishRankRunPG(t, ctx, repo, run, status, len(list))
	}
}

func dashRankKeywordsPG(t *testing.T, ctx context.Context, repo rank.Repository, cfg rank.Config, names ...string) map[string]rank.Keyword {
	t.Helper()
	in := make([]rank.NewKeyword, 0, len(names))
	for _, n := range names {
		in = append(in, rank.NewKeyword{Keyword: n, CreatedAt: rankT0PG})
	}
	kws, err := repo.InsertKeywords(ctx, cfg.ProjectID, cfg.ID, in)
	if err != nil {
		t.Fatalf("InsertKeywords: %v", err)
	}
	out := make(map[string]rank.Keyword, len(kws))
	for _, k := range kws {
		out[k.Keyword] = k
	}
	return out
}

func TestDashboardRankReader_BucketsDeltasAndMovers(t *testing.T) {
	ctx, pool, repo, proj := openRankTestPG(t)
	reader := db.NewDashboardRankReader(repo, postgres.NewTableProber(pool), dashNowPG)

	if status, got, err := reader.ReadRankSummary(ctx, dashProjectPG(proj, "example.com")); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("no tracker = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}

	cfg := mustInsertRankConfigPG(t, ctx, repo, newRankConfigPG(proj, "example.com", nil))
	kw := dashRankKeywordsPG(t, ctx, repo, cfg, "kw1", "kw2", "kw3", "kw4", "kw5")

	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-8*24*time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapPG(r, kw["kw2"], rank.DeviceDesktop, rankPtrPG(15))}
	})
	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-2*24*time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapPG(r, kw["kw4"], rank.DeviceDesktop, rankPtrPG(12))}
	})
	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{
			rankSnapPG(r, kw["kw1"], rank.DeviceDesktop, rankPtrPG(2)),
			rankSnapPG(r, kw["kw1"], rank.DeviceMobile, rankPtrPG(5)),
			rankSnapPG(r, kw["kw2"], rank.DeviceDesktop, rankPtrPG(8)),
			rankSnapPG(r, kw["kw3"], rank.DeviceDesktop, nil),
			rankSnapPG(r, kw["kw4"], rank.DeviceDesktop, rankPtrPG(18)),
			rankSnapPG(r, kw["kw5"], rank.DeviceDesktop, rankPtrPG(1)),
		}
	})
	// A removed keyword keeps its snapshots but no longer counts.
	if _, err := repo.DeleteKeywords(ctx, cfg.ID, []uuid.UUID{kw["kw5"].ID}); err != nil {
		t.Fatalf("DeleteKeywords: %v", err)
	}
	successAt := dashT0PG.Add(-30 * time.Minute)
	if err := repo.MarkConfigSucceeded(ctx, cfg.ID, successAt); err != nil {
		t.Fatalf("MarkConfigSucceeded: %v", err)
	}

	status, got, err := reader.ReadRankSummary(ctx, dashProjectPG(proj, "example.com"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("ReadRankSummary = (%q, %v, %v), want ok", status, got, err)
	}
	if got.TrackersCount != 1 || got.TrackedKeywordsCount != 4 {
		t.Fatalf("trackers/keywords = %d/%d, want 1/4", got.TrackersCount, got.TrackedKeywordsCount)
	}
	if got.Top3 != 1 || got.Top10 != 2 || got.Top20 != 3 || got.NotRanked != 1 {
		t.Fatalf("buckets = top3 %d top10 %d top20 %d not_ranked %d, want 1/2/3/1", got.Top3, got.Top10, got.Top20, got.NotRanked)
	}
	if got.AvgPosition == nil || math.Abs(*got.AvgPosition-28.0/3.0) > 1e-3 {
		t.Fatalf("avg_position = %v, want ~9.333", got.AvgPosition)
	}
	if got.LastSuccessfulRunAt == nil || !got.LastSuccessfulRunAt.Equal(successAt) {
		t.Fatalf("last_successful_run_at = %v, want %v", got.LastSuccessfulRunAt, successAt)
	}
	wantGainers := []dashboard.RankMover{{Keyword: "kw2", Previous: 15, Current: 8, Delta: 7}}
	wantLosers := []dashboard.RankMover{{Keyword: "kw4", Previous: 12, Current: 18, Delta: -6}}
	if !reflect.DeepEqual(got.TopGainers, wantGainers) || !reflect.DeepEqual(got.TopLosers, wantLosers) {
		t.Fatalf("movers = gainers %+v losers %+v, want %+v / %+v", got.TopGainers, got.TopLosers, wantGainers, wantLosers)
	}

	// A tracker with keywords but no finished snapshot marshals empty arrays.
	emptyProj := insertGoogleTestProjectPG(t, ctx, pool, "empty.io", false)
	emptyCfg := mustInsertRankConfigPG(t, ctx, repo, newRankConfigPG(emptyProj, "empty.io", nil))
	dashRankKeywordsPG(t, ctx, repo, emptyCfg, "solo")
	status, got, err = reader.ReadRankSummary(ctx, dashProjectPG(emptyProj, "empty.io"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("no snapshots = (%q, %v, %v), want ok", status, got, err)
	}
	js := dashMarshalPG(t, got)
	for _, want := range []string{`"top_gainers":[]`, `"top_losers":[]`, `"avg_position":null`, `"tracked_keywords_count":1`} {
		if !strings.Contains(js, want) {
			t.Fatalf("no-snapshot JSON = %s, want %s", js, want)
		}
	}
}

func TestDashboardRankReader_IgnoresInFlightRunSnapshots(t *testing.T) {
	ctx, pool, repo, proj := openRankTestPG(t)
	reader := db.NewDashboardRankReader(repo, postgres.NewTableProber(pool), dashNowPG)

	cfg := mustInsertRankConfigPG(t, ctx, repo, newRankConfigPG(proj, "example.com", nil))
	kw := dashRankKeywordsPG(t, ctx, repo, cfg, "kw1", "kw2")

	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-3*time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapPG(r, kw["kw1"], rank.DeviceDesktop, rankPtrPG(4))}
	})
	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-2*time.Hour), rank.RunFailed, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{
			rankSnapPG(r, kw["kw1"], rank.DeviceDesktop, rankPtrPG(1)),
			rankSnapPG(r, kw["kw2"], rank.DeviceDesktop, rankPtrPG(1)),
		}
	})
	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-90*time.Minute), rank.RunPartial, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapPG(r, kw["kw2"], rank.DeviceDesktop, rankPtrPG(9))}
	})
	dashRankRunPG(t, ctx, repo, cfg, dashT0PG.Add(-time.Hour), rank.RunRunning, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{
			rankSnapPG(r, kw["kw1"], rank.DeviceDesktop, rankPtrPG(1)),
			rankSnapPG(r, kw["kw2"], rank.DeviceDesktop, rankPtrPG(2)),
		}
	})

	status, got, err := reader.ReadRankSummary(ctx, dashProjectPG(proj, "example.com"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("ReadRankSummary = (%q, %v, %v), want ok", status, got, err)
	}
	// Only the completed (kw1 #4) and partial (kw2 #9) snapshots count; the
	// failed and the in-flight running runs never do.
	if got.Top3 != 0 || got.Top10 != 2 || got.Top20 != 2 || got.NotRanked != 0 {
		t.Fatalf("buckets = top3 %d top10 %d top20 %d not_ranked %d, want 0/2/2/0", got.Top3, got.Top10, got.Top20, got.NotRanked)
	}
	if got.AvgPosition == nil || math.Abs(*got.AvgPosition-6.5) > 1e-9 {
		t.Fatalf("avg_position = %v, want 6.5", got.AvgPosition)
	}
	if len(got.TopGainers) != 0 || len(got.TopLosers) != 0 {
		t.Fatalf("movers = %+v / %+v, want none (in-flight positions never form a delta)", got.TopGainers, got.TopLosers)
	}
}

// ---- AI visibility ----

type dashAIVisRepoPG struct {
	aivis.Repository
	tracker    *aivis.Tracker
	latest     []aivis.Run
	trendRuns  []aivis.Run
	rows       []aivis.TrendObservationRow
	gotSince   time.Time
	gotMaxRuns int
	gotBranded string
	gotLimit   int
}

func (f *dashAIVisRepoPG) GetTrackerByProject(context.Context, uuid.UUID) (*aivis.Tracker, error) {
	return f.tracker, nil
}

func (f *dashAIVisRepoPG) ListRuns(_ context.Context, _ uuid.UUID, limit int) ([]aivis.Run, error) {
	f.gotLimit = limit
	return f.latest, nil
}

func (f *dashAIVisRepoPG) ListTrendObservations(_ context.Context, _ uuid.UUID, since time.Time, maxRuns int, branded string) ([]aivis.Run, []aivis.TrendObservationRow, error) {
	f.gotSince, f.gotMaxRuns, f.gotBranded = since, maxRuns, branded
	return f.trendRuns, f.rows, nil
}

// dashAIVisTrendPG builds one previous-period run (10 answered, 5 mentioned,
// 2 cited) and one current-period run with curAnswered answered observations
// (the rest failed), 8 mentioned and 4 cited, all in one matched cell.
func dashAIVisTrendPG(now time.Time, curAnswered int) ([]aivis.Run, []aivis.TrendObservationRow) {
	prompt := uuid.New()
	prev := aivis.Run{ID: uuid.New(), Status: aivis.RunStatusCompleted, LocationCode: 2840, LanguageCode: "en", CreatedAt: now.Add(-10 * 24 * time.Hour)}
	cur := aivis.Run{ID: uuid.New(), Status: aivis.RunStatusCompleted, LocationCode: 2840, LanguageCode: "en", CreatedAt: now.Add(-2 * 24 * time.Hour)}
	answered := aivis.OutcomeStatusAnswered
	failed := aivis.OutcomeStatusFailed
	var rows []aivis.TrendObservationRow
	add := func(run aivis.Run, outcome *string, mentioned, cited bool) {
		rows = append(rows, aivis.TrendObservationRow{
			RunID: run.ID, RunCreatedAt: run.CreatedAt, ObservationID: uuid.New(), PromptID: prompt,
			Engine: aivis.EngineChatGPT, CountryCode: "US", LocationCode: 2840, LanguageCode: "en",
			CollectionStatus: aivis.CollectionStatusCompleted, OutcomeStatus: outcome,
			TargetMentioned: mentioned, TargetCited: cited,
		})
	}
	for i := 0; i < 10; i++ {
		add(prev, &answered, i < 5, i < 2)
	}
	for i := 0; i < 10; i++ {
		if i < curAnswered {
			add(cur, &answered, i < 8, i < 4)
		} else {
			add(cur, &failed, false, false)
		}
	}
	return []aivis.Run{prev, cur}, rows
}

func TestDashboardAIVisReader_ComparableGate(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	probe := postgres.NewTableProber(pool)
	proj := dashProjectPG(uuid.New(), "acme.io")
	latestStatus := aivis.RunStatusCompleted

	none := &dashAIVisRepoPG{}
	if status, got, err := db.NewDashboardAIVisReader(none, probe, dashNowPG).ReadAIVisSummary(ctx, proj); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("no tracker = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}

	tracker := &aivis.Tracker{ID: uuid.New(), Enabled: true, ActiveEngines: []aivis.Engine{aivis.EngineChatGPT}}

	runs, rows := dashAIVisTrendPG(dashT0PG, 8)
	incomplete := &dashAIVisRepoPG{tracker: tracker, latest: []aivis.Run{{Status: latestStatus}}, trendRuns: runs, rows: rows}
	status, got, err := db.NewDashboardAIVisReader(incomplete, probe, dashNowPG).ReadAIVisSummary(ctx, proj)
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("incomplete = (%q, %v, %v), want ok", status, got, err)
	}
	if got.Comparison != aivis.ComparisonIncomplete || got.MentionChange != nil || got.CitationChange != nil {
		t.Fatalf("incomplete: comparison %q mention_change %v citation_change %v, want incomplete with nil changes", got.Comparison, got.MentionChange, got.CitationChange)
	}
	if math.Abs(got.CoveragePct-80) > 1e-9 {
		t.Fatalf("coverage_pct = %v, want 80", got.CoveragePct)
	}
	if !incomplete.gotSince.Equal(dashT0PG.Add(-14*24*time.Hour)) || incomplete.gotMaxRuns != aivis.MaxTrendRuns || incomplete.gotBranded != "neutral" {
		t.Fatalf("ListTrendObservations(since %v, maxRuns %d, branded %q), want (now-14d, %d, neutral)", incomplete.gotSince, incomplete.gotMaxRuns, incomplete.gotBranded, aivis.MaxTrendRuns)
	}
	if incomplete.gotLimit != 1 {
		t.Fatalf("ListRuns limit = %d, want 1", incomplete.gotLimit)
	}

	runs, rows = dashAIVisTrendPG(dashT0PG, 10)
	comparable := &dashAIVisRepoPG{tracker: tracker, latest: []aivis.Run{{Status: latestStatus}}, trendRuns: runs, rows: rows}
	status, got, err = db.NewDashboardAIVisReader(comparable, probe, dashNowPG).ReadAIVisSummary(ctx, proj)
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("comparable = (%q, %v, %v), want ok", status, got, err)
	}
	if got.Comparison != aivis.ComparisonComparable || !dashFloatEq(got.MentionChange, 30) || !dashFloatEq(got.CitationChange, 20) {
		t.Fatalf("comparable: comparison %q mention_change %v citation_change %v, want comparable +30/+20", got.Comparison, got.MentionChange, got.CitationChange)
	}
	if !dashFloatEq(got.MentionRate, 80) || !dashFloatEq(got.CitationRate, 40) || math.Abs(got.CoveragePct-100) > 1e-9 {
		t.Fatalf("comparable: mention_rate %v citation_rate %v coverage_pct %v", got.MentionRate, got.CitationRate, got.CoveragePct)
	}
	if !got.TrackerEnabled || !reflect.DeepEqual(got.ActiveEngines, []string{"chatgpt"}) || got.Days != 7 || got.LatestRunStatus == nil || *got.LatestRunStatus != latestStatus {
		t.Fatalf("comparable: tracker fields = %s", dashMarshalPG(t, got))
	}

	bare := &dashAIVisRepoPG{tracker: &aivis.Tracker{ID: uuid.New()}}
	status, got, err = db.NewDashboardAIVisReader(bare, probe, dashNowPG).ReadAIVisSummary(ctx, proj)
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("bare tracker = (%q, %v, %v), want ok", status, got, err)
	}
	js := dashMarshalPG(t, got)
	for _, want := range []string{`"active_engines":[]`, `"comparison":"no_data"`, `"latest_run_status":null`, `"mention_change":null`} {
		if !strings.Contains(js, want) {
			t.Fatalf("bare tracker JSON = %s, want %s", js, want)
		}
	}
}

// ---- search connections ----

func insertDashGSCPG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID, siteURL *string, authStatus string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.gsc_connections (project_id, google_account_id, site_url, access_token_enc, refresh_token_enc, token_expires_at, granted_scopes, auth_status)
		VALUES ($1, 'acct-1', $2, 'enc:a', 'enc:r', $3, 'scope', $4)
	`, projectID, siteURL, dashT0PG.Add(time.Hour), authStatus); err != nil {
		t.Fatalf("insert gsc connection: %v", err)
	}
}

func insertDashGA4PG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID, propertyID, displayName *string, authStatus string) {
	t.Helper()
	var tz, currency any
	if propertyID != nil {
		tz, currency = "UTC", "USD"
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.ga4_connections (project_id, google_account_id, property_id, property_display_name, property_time_zone, property_currency_code,
			access_token_enc, refresh_token_enc, token_expires_at, granted_scopes, auth_status)
		VALUES ($1, 'acct-1', $2, $3, $4, $5, 'enc:a', 'enc:r', $6, 'scope', $7)
	`, projectID, propertyID, displayName, tz, currency, dashT0PG.Add(time.Hour), authStatus); err != nil {
		t.Fatalf("insert ga4 connection: %v", err)
	}
}

func TestDashboardSearchConnectionReader_ConnectionRules(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	reader := postgres.NewDashboardSearchConnectionReader(pool)
	site := "sc-domain:acme.io"
	prop := "properties/123"
	name := "Acme GA4"

	none := insertGoogleTestProjectPG(t, ctx, pool, "none.io", false)
	got, status, err := reader.ReadSearchConnections(ctx, none)
	if err != nil || status != dashboard.CardStatusOK || !reflect.DeepEqual(got, dashboard.SearchConnections{}) {
		t.Fatalf("no rows = (%+v, %q, %v), want zero connections and ok", got, status, err)
	}

	gscOnly := insertGoogleTestProjectPG(t, ctx, pool, "gsc.io", false)
	insertDashGSCPG(t, ctx, pool, gscOnly, &site, "active")
	insertDashGA4PG(t, ctx, pool, gscOnly, nil, nil, "active")
	got, status, err = reader.ReadSearchConnections(ctx, gscOnly)
	if err != nil || status != dashboard.CardStatusOK || !got.GSCConnected || got.GSCSiteURL == nil || *got.GSCSiteURL != site || got.GA4Connected || got.GA4PropertyDisplayName != nil {
		t.Fatalf("gsc only = (%+v, %q, %v), want GSC connected with site and GA4 unbound", got, status, err)
	}

	ga4Only := insertGoogleTestProjectPG(t, ctx, pool, "ga4.io", false)
	insertDashGSCPG(t, ctx, pool, ga4Only, &site, "requires_reconnect")
	insertDashGSCPG(t, ctx, pool, insertGoogleTestProjectPG(t, ctx, pool, "unbound.io", false), nil, "active")
	insertDashGA4PG(t, ctx, pool, ga4Only, &prop, &name, "active")
	got, status, err = reader.ReadSearchConnections(ctx, ga4Only)
	if err != nil || status != dashboard.CardStatusOK || got.GSCConnected || !got.GA4Connected || got.GA4PropertyDisplayName == nil || *got.GA4PropertyDisplayName != name {
		t.Fatalf("ga4 only = (%+v, %q, %v), want GSC disconnected and GA4 connected", got, status, err)
	}

	// The row versions feed the dashboard search card cache key: a rebind
	// bumps updated_at and must change the version.
	before := got
	if before.GSCVersion == "" || before.GA4Version == "" || before.GA4PropertyID == nil || *before.GA4PropertyID != prop {
		t.Fatalf("versions = (%q, %q, %v), want both set and the bound property id", before.GSCVersion, before.GA4Version, before.GA4PropertyID)
	}
	if _, err := pool.Exec(ctx, `UPDATE public.ga4_connections SET property_id = 'properties/456', updated_at = updated_at + interval '1 second' WHERE project_id = $1`,
		ga4Only); err != nil {
		t.Fatalf("rebind ga4: %v", err)
	}
	after, _, err := reader.ReadSearchConnections(ctx, ga4Only)
	if err != nil || after.GA4Version == before.GA4Version || after.GA4PropertyID == nil || *after.GA4PropertyID != "properties/456" {
		t.Fatalf("after rebind = (%+v, %v), want a new GA4 version and the new property id", after, err)
	}
	if after.GSCVersion != before.GSCVersion {
		t.Fatalf("untouched GSC version changed: %q -> %q", before.GSCVersion, after.GSCVersion)
	}
}

// ---- G6(d) standalone schema ----

type dashProjectsPG struct{ meta dashboard.ProjectMeta }

func (f dashProjectsPG) GetActiveProject(context.Context, uuid.UUID) (dashboard.ProjectMeta, error) {
	return f.meta, nil
}

// TestDashboardReaders_StandaloneSchemaNotConfigured follows D28: under the
// shared test-DB lock it rolls the full chain to 0, applies only 00001, 00002
// and 00010, asserts, rolls back, and always restores the full chain.
func TestDashboardReaders_StandaloneSchemaNotConfigured(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	fsys := standaloneFS(t, migrations.FS)
	standaloneApplied := false
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer recoverCancel()
		if standaloneApplied {
			if err := postgres.MigrateDownToFSForTest(recoverCtx, dsn, fsys, 0); err != nil {
				t.Errorf("recovery standalone MigrateDownToFSForTest(0) failed: %v", err)
			}
		}
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	if err := postgres.MigrateDownTo(ctx, dsn, 0); err != nil {
		t.Fatalf("MigrateDownTo(0) failed: %v", err)
	}
	standaloneApplied = true
	if err := postgres.MigrateUpFSForTest(ctx, dsn, fsys); err != nil {
		t.Fatalf("MigrateUpFSForTest(standalone) failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, tbl := range []string{"audits", "gsc_connections", "rank_snapshots", "ai_trackers"} {
		if pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("standalone schema unexpectedly has %s", tbl)
		}
	}

	projID := insertGoogleTestProjectPG(t, ctx, pool, "acme.io", false)
	proj := dashProjectPG(projID, "acme.io")
	probe := postgres.NewTableProber(pool)
	audit := postgres.NewDashboardAuditReader(pool)
	conns := postgres.NewDashboardSearchConnectionReader(pool)
	rankReader := db.NewDashboardRankReader(postgres.NewRankRepository(pool), probe, dashNowPG)
	aivisReader := db.NewDashboardAIVisReader(postgres.NewAIVisRepository(pool), probe, dashNowPG)

	if status, got, err := audit.ReadAuditSummary(ctx, proj); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("audit = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}
	if got, status, err := conns.ReadSearchConnections(ctx, projID); err != nil || status != dashboard.CardStatusNotConfigured || got != (dashboard.SearchConnections{}) {
		t.Fatalf("search connections = (%+v, %q, %v), want (zero, not_configured, nil)", got, status, err)
	}
	if status, got, err := rankReader.ReadRankSummary(ctx, proj); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("rank = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}
	if status, got, err := aivisReader.ReadAIVisSummary(ctx, proj); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("ai_vis = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}

	svc := dashboard.NewService(dashboard.Deps{
		Projects: dashProjectsPG{meta: proj},
		Claims:   postgres.NewClaimStore(pool),
		Cache:    filecache.New(t.TempDir()),
		Audit:    audit,
		Search:   dashboard.NewSearchSummaryReader(conns, nil, nil),
		Rank:     rankReader,
		AIVis:    aivisReader,
		Now:      dashNowPG,
	})
	resp, err := svc.GetOverview(ctx, projID, dashboard.Options{})
	if err != nil {
		t.Fatalf("GetOverview: %v", err)
	}
	statuses := []dashboard.CardStatus{resp.Cards.Audit.Status, resp.Cards.Search.Status, resp.Cards.Rank.Status, resp.Cards.AIVis.Status}
	for i, s := range statuses {
		if s != dashboard.CardStatusNotConfigured {
			t.Fatalf("card %d status = %q, want not_configured (all: %v)", i, s, statuses)
		}
	}
	if js := dashMarshalPG(t, resp.Cards); strings.Count(js, `"status":"not_configured"`) != 4 || strings.Contains(js, "refresh_error") {
		t.Fatalf("cards JSON = %s, want 4 not_configured cards without refresh_error", js)
	}
}

// ---- G6(a) real-claim deduplication ----

type dashCallerKey struct{}

type dashCountingReaders struct {
	mu      sync.Mutex
	loads   map[dashboard.Section]int
	winners map[int]bool
	events  chan struct{}
	release chan struct{}
}

func newDashCountingReaders() *dashCountingReaders {
	return &dashCountingReaders{
		loads:   map[dashboard.Section]int{},
		winners: map[int]bool{},
		events:  make(chan struct{}, 64),
		release: make(chan struct{}),
	}
}

func (c *dashCountingReaders) enter(ctx context.Context, sec dashboard.Section) error {
	c.mu.Lock()
	c.loads[sec]++
	if id, ok := ctx.Value(dashCallerKey{}).(int); ok {
		c.winners[id] = true
	}
	c.mu.Unlock()
	c.events <- struct{}{}
	select {
	case <-c.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *dashCountingReaders) snapshot() (map[dashboard.Section]int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[dashboard.Section]int, len(c.loads))
	for k, v := range c.loads {
		out[k] = v
	}
	return out, len(c.winners)
}

func (c *dashCountingReaders) ReadAuditSummary(ctx context.Context, _ dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AuditSummary, error) {
	if err := c.enter(ctx, dashboard.SectionAudit); err != nil {
		return "", nil, err
	}
	return dashboard.CardStatusOK, &dashboard.AuditSummary{TopIssues: []dashboard.TopIssue{}}, nil
}

func (c *dashCountingReaders) ReadSearchSummary(ctx context.Context, _ dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.SearchSummary, error) {
	if err := c.enter(ctx, dashboard.SectionSearch); err != nil {
		return "", nil, err
	}
	return dashboard.CardStatusOK, &dashboard.SearchSummary{GSC: dashboard.GSCSummary{Connected: true, StrikingDistance: []dashboard.OpportunityItem{}, EmergingQueries: []dashboard.EmergingQuery{}}}, nil
}

func (c *dashCountingReaders) ReadRankSummary(ctx context.Context, _ dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.RankSummary, error) {
	if err := c.enter(ctx, dashboard.SectionRank); err != nil {
		return "", nil, err
	}
	return dashboard.CardStatusOK, &dashboard.RankSummary{TopGainers: []dashboard.RankMover{}, TopLosers: []dashboard.RankMover{}}, nil
}

func (c *dashCountingReaders) ReadAIVisSummary(ctx context.Context, _ dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AIVisSummary, error) {
	if err := c.enter(ctx, dashboard.SectionAIVis); err != nil {
		return "", nil, err
	}
	return dashboard.CardStatusOK, &dashboard.AIVisSummary{ActiveEngines: []string{}}, nil
}

type dashCardView struct {
	status     dashboard.CardStatus
	inProgress bool
	stale      bool
	hasData    bool
}

func dashCardViews(resp dashboard.DashboardResponse) map[dashboard.Section]dashCardView {
	c := resp.Cards
	return map[dashboard.Section]dashCardView{
		dashboard.SectionAudit:  {c.Audit.Status, c.Audit.RefreshInProgress, c.Audit.Stale, c.Audit.Data != nil},
		dashboard.SectionSearch: {c.Search.Status, c.Search.RefreshInProgress, c.Search.Stale, c.Search.Data != nil},
		dashboard.SectionRank:   {c.Rank.Status, c.Rank.RefreshInProgress, c.Rank.Stale, c.Rank.Data != nil},
		dashboard.SectionAIVis:  {c.AIVis.Status, c.AIVis.RefreshInProgress, c.AIVis.Stale, c.AIVis.Data != nil},
	}
}

func TestDashboardService_SixteenConcurrentCallersOneLoaderPerSection(t *testing.T) {
	const callers = 16
	ctx, pool := openGoogleTestPool(t)

	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderPostgres
	cfg.DatabaseURL = testutil.LoadTestDatabaseURL(t)
	bundle, err := db.Open(ctx, cfg, 8)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(bundle.Close)
	if bundle.DashboardAudit == nil || bundle.DashboardRank == nil || bundle.DashboardAIVis == nil || bundle.DashboardSearchConnections == nil {
		t.Fatal("bundle dashboard readers not wired")
	}

	projID := insertGoogleTestProjectPG(t, ctx, pool, "acme.io", false)

	readers := newDashCountingReaders()
	svc := dashboard.NewService(dashboard.Deps{
		Projects:    dashProjectsPG{meta: dashProjectPG(projID, "acme.io")},
		Claims:      bundle.Claims,
		Cache:       filecache.New(t.TempDir()),
		Audit:       readers,
		Search:      readers,
		Rank:        readers,
		AIVis:       readers,
		CardTimeout: 60 * time.Second,
	})

	results := make([]dashboard.DashboardResponse, callers)
	errs := make([]error, callers)
	returned := make(chan int, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		go func(i int) {
			<-start
			callCtx := context.WithValue(ctx, dashCallerKey{}, i)
			results[i], errs[i] = svc.GetOverview(callCtx, projID, dashboard.Options{})
			returned <- i
		}(i)
	}
	close(start)

	// Release the loaders only once every section has a loader and every
	// caller that owns no loader has returned (15 when one caller wins all).
	done := 0
	for {
		loads, winners := readers.snapshot()
		total := 0
		for _, n := range loads {
			total += n
		}
		if total >= len(dashboard.AllSections) && done >= callers-winners {
			break
		}
		select {
		case <-readers.events:
		case <-returned:
			done++
		case <-ctx.Done():
			t.Fatalf("timed out: loads=%v winners=%d returned=%d", loads, winners, done)
		}
	}
	close(readers.release)
	for done < callers {
		select {
		case <-returned:
			done++
		case <-ctx.Done():
			t.Fatalf("timed out waiting for loader owners: returned=%d", done)
		}
	}

	loads, _ := readers.snapshot()
	for _, sec := range dashboard.AllSections {
		if loads[sec] != 1 {
			t.Fatalf("loads = %v, want exactly 1 per section", loads)
		}
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	for _, sec := range dashboard.AllSections {
		winners, contended := 0, 0
		for i := range results {
			v := dashCardViews(results[i])[sec]
			switch {
			case v.status == dashboard.CardStatusOK && !v.inProgress && v.hasData:
				winners++
			case v.status == dashboard.CardStatusEmpty && v.inProgress && !v.hasData:
				contended++
			default:
				t.Fatalf("caller %d %s card = %+v, want ok winner or empty in-progress", i, sec, v)
			}
		}
		if winners != 1 || contended != callers-1 {
			t.Fatalf("%s: %d winners and %d contended, want 1 and %d", sec, winners, contended, callers-1)
		}
	}
	if n := pgCount(t, ctx, pool, `SELECT COUNT(*) FROM public.data_refresh_claims WHERE project_id = $1 AND claim_key LIKE 'dashboard:v1:%'`, projID); n != len(dashboard.AllSections) {
		t.Fatalf("data_refresh_claims rows = %d, want %d", n, len(dashboard.AllSections))
	}

	follow, err := svc.GetOverview(ctx, projID, dashboard.Options{})
	if err != nil {
		t.Fatalf("follow-up GetOverview: %v", err)
	}
	for sec, v := range dashCardViews(follow) {
		if v.status != dashboard.CardStatusOK || v.inProgress || v.stale || !v.hasData {
			t.Fatalf("follow-up %s card = %+v, want fresh ok", sec, v)
		}
	}
	if after, _ := readers.snapshot(); !reflect.DeepEqual(after, loads) {
		t.Fatalf("follow-up loads = %v, want unchanged %v", after, loads)
	}
}

// ---- isUndefinedTable ----

func TestIsUndefinedTable(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)

	var one int
	missing := pool.QueryRow(ctx, `SELECT 1 FROM no_such_table_x`).Scan(&one)
	if missing == nil || !postgres.IsUndefinedTableForTest(missing) {
		t.Fatalf("IsUndefinedTable(%v) = false, want true", missing)
	}
	if !postgres.IsUndefinedTableForTest(fmt.Errorf("wrapped: %w", missing)) {
		t.Fatal("IsUndefinedTable(wrapped) = false, want true")
	}
	syntax := pool.QueryRow(ctx, `SELEC 1`).Scan(&one)
	if syntax == nil || postgres.IsUndefinedTableForTest(syntax) {
		t.Fatalf("IsUndefinedTable(syntax error %v) = true, want false", syntax)
	}
	if postgres.IsUndefinedTableForTest(nil) || postgres.IsUndefinedTableForTest(errors.New("relation does not exist (42P01)")) {
		t.Fatal("IsUndefinedTable(nil or non-driver error) = true, want false")
	}
}
