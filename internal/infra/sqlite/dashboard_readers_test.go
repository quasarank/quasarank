package sqlite_test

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

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/migrations"
)

var dashT0SQ = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

func dashNowSQ() time.Time { return dashT0SQ }

func dashProjectSQ(id uuid.UUID, dom string) dashboard.ProjectMeta {
	p := dashboard.ProjectMeta{ID: id, Name: "Acme", DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"}
	if dom != "" {
		p.Domain = &dom
	}
	return p
}

func dashMarshalSQ(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// ---- audit fixtures ----

func insertDashAuditSQ(t *testing.T, ctx context.Context, sdb *sqlite.DB, projectID uuid.UUID, startURL string, startedAt time.Time, pagesCrawled, pagesTotal int, completed bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	status, phase := "running", "crawling"
	var completedAt any
	if completed {
		status, phase = "completed", "completed"
		completedAt = sqlite.FormatTime(startedAt.Add(20 * time.Minute))
	}
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO audits (id, project_id, start_url, status, pages_crawled, pages_total, current_phase, started_at, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id.String(), projectID.String(), startURL, status, pagesCrawled, pagesTotal, phase, sqlite.FormatTime(startedAt), completedAt); err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	return id
}

func insertDashIssueSQ(t *testing.T, ctx context.Context, sdb *sqlite.DB, auditID uuid.UUID, pageURL, issueType, severity string) {
	t.Helper()
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO audit_issues (id, audit_id, page_url, issue_type, severity)
		VALUES (?, ?, ?, ?, ?)
	`, uuid.NewString(), auditID.String(), pageURL, issueType, severity); err != nil {
		t.Fatalf("insert audit issue: %v", err)
	}
}

func insertDashLighthouseSQ(t *testing.T, ctx context.Context, sdb *sqlite.DB, auditID uuid.UUID, pageURL, strategy string, perf, a11y, bp, seo *int) {
	t.Helper()
	pageID := uuid.NewString()
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO audit_pages (id, audit_id, url) VALUES (?, ?, ?)
	`, pageID, auditID.String(), pageURL); err != nil {
		t.Fatalf("insert audit page: %v", err)
	}
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO audit_lighthouse_results (id, audit_id, page_id, strategy, performance_score, accessibility_score, best_practices_score, seo_score)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, uuid.NewString(), auditID.String(), pageID, strategy, perf, a11y, bp, seo); err != nil {
		t.Fatalf("insert lighthouse result: %v", err)
	}
}

func dashFloatEq(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) < 1e-6
}

func TestDashboardAuditReader_LatestAuditHostMatchAndHealth(t *testing.T) {
	ctx, sdb, _ := openGoogleTestSQLite(t)
	reader := sqlite.NewDashboardAuditReader(sdb)

	proj := insertGoogleTestProjectSQ(t, ctx, sdb, "acme.io", false)
	acme := insertDashAuditSQ(t, ctx, sdb, proj, "https://www.acme.io/", dashT0SQ.Add(-2*time.Hour), 10, 12, true)
	other := insertDashAuditSQ(t, ctx, sdb, proj, "https://other.io/", dashT0SQ.Add(-time.Hour), 0, 0, false)

	insertDashIssueSQ(t, ctx, sdb, acme, "https://www.acme.io/a", "missing_title", "critical")
	insertDashIssueSQ(t, ctx, sdb, acme, "https://www.acme.io/a", "thin_content", "warning")
	insertDashIssueSQ(t, ctx, sdb, acme, "https://www.acme.io/b", "thin_content", "warning")
	insertDashIssueSQ(t, ctx, sdb, acme, "https://www.acme.io/c", "missing_alt", "info")
	insertDashLighthouseSQ(t, ctx, sdb, acme, "https://www.acme.io/a", "mobile", rankPtr(80), rankPtr(90), nil, rankPtr(100))
	insertDashLighthouseSQ(t, ctx, sdb, acme, "https://www.acme.io/b", "mobile", rankPtr(60), nil, nil, rankPtr(90))

	// The newer other.io audit ranks by severity, then affected pages DESC,
	// then issue type ASC, capped at 3 (z_info on 5 pages is dropped).
	for i, page := range []string{"p1", "p2", "p3"} {
		insertDashIssueSQ(t, ctx, sdb, other, "https://other.io/"+page, "c_warn", "warning")
		if i < 2 {
			insertDashIssueSQ(t, ctx, sdb, other, "https://other.io/"+page, "b_warn", "warning")
			insertDashIssueSQ(t, ctx, sdb, other, "https://other.io/"+page, "a_warn", "warning")
		}
	}
	for _, page := range []string{"p1", "p2", "p3", "p4", "p5"} {
		insertDashIssueSQ(t, ctx, sdb, other, "https://other.io/"+page, "z_info", "info")
	}

	status, got, err := reader.ReadAuditSummary(ctx, dashProjectSQ(proj, "acme.io"))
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
		t.Fatalf("health_score = %s, want 87", dashMarshalSQ(t, got.HealthScore))
	}
	if !got.StartedAt.Equal(dashT0SQ.Add(-2*time.Hour)) || got.CompletedAt == nil || !got.CompletedAt.Equal(dashT0SQ.Add(-100*time.Minute)) {
		t.Fatalf("started_at/completed_at = %v/%v", got.StartedAt, got.CompletedAt)
	}
	lh := got.LighthouseAvg
	if lh == nil || !dashFloatEq(lh.Performance, 70) || !dashFloatEq(lh.Accessibility, 90) || lh.BestPractices != nil || !dashFloatEq(lh.SEO, 95) {
		t.Fatalf("lighthouse_avg = %s, want perf 70, a11y 90, best_practices null, seo 95", dashMarshalSQ(t, lh))
	}
	wantTop := []dashboard.TopIssue{
		{IssueType: "missing_title", Severity: "critical", AffectedPages: 1},
		{IssueType: "thin_content", Severity: "warning", AffectedPages: 2},
		{IssueType: "missing_alt", Severity: "info", AffectedPages: 1},
	}
	if !reflect.DeepEqual(got.TopIssues, wantTop) {
		t.Fatalf("top_issues = %+v, want %+v", got.TopIssues, wantTop)
	}

	status, got, err = reader.ReadAuditSummary(ctx, dashProjectSQ(proj, ""))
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

	if status, got, err := reader.ReadAuditSummary(ctx, dashProjectSQ(proj, "nomatch.io")); err != nil || status != dashboard.CardStatusEmpty || got != nil {
		t.Fatalf("unmatched domain = (%q, %v, %v), want (empty, nil, nil)", status, got, err)
	}

	bare := insertGoogleTestProjectSQ(t, ctx, sdb, "bare.io", false)
	if status, got, err := reader.ReadAuditSummary(ctx, dashProjectSQ(bare, "bare.io")); err != nil || status != dashboard.CardStatusEmpty || got != nil {
		t.Fatalf("no audits = (%q, %v, %v), want (empty, nil, nil)", status, got, err)
	}

	clean := insertGoogleTestProjectSQ(t, ctx, sdb, "clean.io", false)
	insertDashAuditSQ(t, ctx, sdb, clean, "https://clean.io/", dashT0SQ, 4, 4, true)
	status, got, err = reader.ReadAuditSummary(ctx, dashProjectSQ(clean, "clean.io"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("clean audit = (%q, %v, %v), want ok", status, got, err)
	}
	if js := dashMarshalSQ(t, got); !strings.Contains(js, `"top_issues":[]`) || !strings.Contains(js, `"health_score":100`) {
		t.Fatalf("clean audit JSON = %s, want top_issues [] and health_score 100", js)
	}
}

// ---- rank fixtures ----

func dashRankRunSQ(t *testing.T, ctx context.Context, repo rank.Repository, cfg rank.Config, startedAt time.Time, status string, snaps func(rank.Run) []rank.Snapshot) {
	t.Helper()
	run := mustCreateRankRunSQ(t, ctx, repo, cfg, startedAt, false)
	list := snaps(run)
	if _, err := repo.InsertSnapshots(ctx, list); err != nil {
		t.Fatalf("InsertSnapshots: %v", err)
	}
	if status != rank.RunRunning {
		mustFinishRankRunSQ(t, ctx, repo, run, status, len(list))
	}
}

func dashRankKeywordsSQ(t *testing.T, ctx context.Context, repo rank.Repository, cfg rank.Config, names ...string) map[string]rank.Keyword {
	t.Helper()
	in := make([]rank.NewKeyword, 0, len(names))
	for _, n := range names {
		in = append(in, rank.NewKeyword{Keyword: n, CreatedAt: rankT0})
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
	ctx, sdb, repo, proj := openRankTestSQLite(t)
	reader := db.NewDashboardRankReader(repo, sqlite.NewTableProber(sdb), dashNowSQ)

	if status, got, err := reader.ReadRankSummary(ctx, dashProjectSQ(proj, "example.com")); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("no tracker = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}

	cfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))
	kw := dashRankKeywordsSQ(t, ctx, repo, cfg, "kw1", "kw2", "kw3", "kw4", "kw5")

	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-8*24*time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapSQ(r, kw["kw2"], rank.DeviceDesktop, rankPtr(15))}
	})
	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-2*24*time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapSQ(r, kw["kw4"], rank.DeviceDesktop, rankPtr(12))}
	})
	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{
			rankSnapSQ(r, kw["kw1"], rank.DeviceDesktop, rankPtr(2)),
			rankSnapSQ(r, kw["kw1"], rank.DeviceMobile, rankPtr(5)),
			rankSnapSQ(r, kw["kw2"], rank.DeviceDesktop, rankPtr(8)),
			rankSnapSQ(r, kw["kw3"], rank.DeviceDesktop, nil),
			rankSnapSQ(r, kw["kw4"], rank.DeviceDesktop, rankPtr(18)),
			rankSnapSQ(r, kw["kw5"], rank.DeviceDesktop, rankPtr(1)),
		}
	})
	// A removed keyword keeps its snapshots but no longer counts.
	if _, err := repo.DeleteKeywords(ctx, cfg.ID, []uuid.UUID{kw["kw5"].ID}); err != nil {
		t.Fatalf("DeleteKeywords: %v", err)
	}
	successAt := dashT0SQ.Add(-30 * time.Minute)
	if err := repo.MarkConfigSucceeded(ctx, cfg.ID, successAt); err != nil {
		t.Fatalf("MarkConfigSucceeded: %v", err)
	}

	status, got, err := reader.ReadRankSummary(ctx, dashProjectSQ(proj, "example.com"))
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
	emptyProj := insertGoogleTestProjectSQ(t, ctx, sdb, "empty.io", false)
	emptyCfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(emptyProj, "empty.io", nil))
	dashRankKeywordsSQ(t, ctx, repo, emptyCfg, "solo")
	status, got, err = reader.ReadRankSummary(ctx, dashProjectSQ(emptyProj, "empty.io"))
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("no snapshots = (%q, %v, %v), want ok", status, got, err)
	}
	js := dashMarshalSQ(t, got)
	for _, want := range []string{`"top_gainers":[]`, `"top_losers":[]`, `"avg_position":null`, `"tracked_keywords_count":1`} {
		if !strings.Contains(js, want) {
			t.Fatalf("no-snapshot JSON = %s, want %s", js, want)
		}
	}
}

func TestDashboardRankReader_IgnoresInFlightRunSnapshots(t *testing.T) {
	ctx, sdb, repo, proj := openRankTestSQLite(t)
	reader := db.NewDashboardRankReader(repo, sqlite.NewTableProber(sdb), dashNowSQ)

	cfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))
	kw := dashRankKeywordsSQ(t, ctx, repo, cfg, "kw1", "kw2")

	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-3*time.Hour), rank.RunCompleted, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapSQ(r, kw["kw1"], rank.DeviceDesktop, rankPtr(4))}
	})
	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-2*time.Hour), rank.RunFailed, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{
			rankSnapSQ(r, kw["kw1"], rank.DeviceDesktop, rankPtr(1)),
			rankSnapSQ(r, kw["kw2"], rank.DeviceDesktop, rankPtr(1)),
		}
	})
	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-90*time.Minute), rank.RunPartial, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{rankSnapSQ(r, kw["kw2"], rank.DeviceDesktop, rankPtr(9))}
	})
	dashRankRunSQ(t, ctx, repo, cfg, dashT0SQ.Add(-time.Hour), rank.RunRunning, func(r rank.Run) []rank.Snapshot {
		return []rank.Snapshot{
			rankSnapSQ(r, kw["kw1"], rank.DeviceDesktop, rankPtr(1)),
			rankSnapSQ(r, kw["kw2"], rank.DeviceDesktop, rankPtr(2)),
		}
	})

	status, got, err := reader.ReadRankSummary(ctx, dashProjectSQ(proj, "example.com"))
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

type dashAIVisRepoSQ struct {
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

func (f *dashAIVisRepoSQ) GetTrackerByProject(context.Context, uuid.UUID) (*aivis.Tracker, error) {
	return f.tracker, nil
}

func (f *dashAIVisRepoSQ) ListRuns(_ context.Context, _ uuid.UUID, limit int) ([]aivis.Run, error) {
	f.gotLimit = limit
	return f.latest, nil
}

func (f *dashAIVisRepoSQ) ListTrendObservations(_ context.Context, _ uuid.UUID, since time.Time, maxRuns int, branded string) ([]aivis.Run, []aivis.TrendObservationRow, error) {
	f.gotSince, f.gotMaxRuns, f.gotBranded = since, maxRuns, branded
	return f.trendRuns, f.rows, nil
}

// dashAIVisTrendSQ builds one previous-period run (10 answered, 5 mentioned,
// 2 cited) and one current-period run with curAnswered answered observations
// (the rest failed), 8 mentioned and 4 cited, all in one matched cell.
func dashAIVisTrendSQ(now time.Time, curAnswered int) ([]aivis.Run, []aivis.TrendObservationRow) {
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
	ctx, sdb, _ := openGoogleTestSQLite(t)
	probe := sqlite.NewTableProber(sdb)
	proj := dashProjectSQ(uuid.New(), "acme.io")
	latestStatus := aivis.RunStatusCompleted

	none := &dashAIVisRepoSQ{}
	if status, got, err := db.NewDashboardAIVisReader(none, probe, dashNowSQ).ReadAIVisSummary(ctx, proj); err != nil || status != dashboard.CardStatusNotConfigured || got != nil {
		t.Fatalf("no tracker = (%q, %v, %v), want (not_configured, nil, nil)", status, got, err)
	}

	tracker := &aivis.Tracker{ID: uuid.New(), Enabled: true, ActiveEngines: []aivis.Engine{aivis.EngineChatGPT}}

	runs, rows := dashAIVisTrendSQ(dashT0SQ, 8)
	incomplete := &dashAIVisRepoSQ{tracker: tracker, latest: []aivis.Run{{Status: latestStatus}}, trendRuns: runs, rows: rows}
	status, got, err := db.NewDashboardAIVisReader(incomplete, probe, dashNowSQ).ReadAIVisSummary(ctx, proj)
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("incomplete = (%q, %v, %v), want ok", status, got, err)
	}
	if got.Comparison != aivis.ComparisonIncomplete || got.MentionChange != nil || got.CitationChange != nil {
		t.Fatalf("incomplete: comparison %q mention_change %v citation_change %v, want incomplete with nil changes", got.Comparison, got.MentionChange, got.CitationChange)
	}
	if math.Abs(got.CoveragePct-80) > 1e-9 {
		t.Fatalf("coverage_pct = %v, want 80", got.CoveragePct)
	}
	if !incomplete.gotSince.Equal(dashT0SQ.Add(-14*24*time.Hour)) || incomplete.gotMaxRuns != aivis.MaxTrendRuns || incomplete.gotBranded != "neutral" {
		t.Fatalf("ListTrendObservations(since %v, maxRuns %d, branded %q), want (now-14d, %d, neutral)", incomplete.gotSince, incomplete.gotMaxRuns, incomplete.gotBranded, aivis.MaxTrendRuns)
	}
	if incomplete.gotLimit != 1 {
		t.Fatalf("ListRuns limit = %d, want 1", incomplete.gotLimit)
	}

	runs, rows = dashAIVisTrendSQ(dashT0SQ, 10)
	comparable := &dashAIVisRepoSQ{tracker: tracker, latest: []aivis.Run{{Status: latestStatus}}, trendRuns: runs, rows: rows}
	status, got, err = db.NewDashboardAIVisReader(comparable, probe, dashNowSQ).ReadAIVisSummary(ctx, proj)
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
		t.Fatalf("comparable: tracker fields = %s", dashMarshalSQ(t, got))
	}

	bare := &dashAIVisRepoSQ{tracker: &aivis.Tracker{ID: uuid.New()}}
	status, got, err = db.NewDashboardAIVisReader(bare, probe, dashNowSQ).ReadAIVisSummary(ctx, proj)
	if err != nil || status != dashboard.CardStatusOK || got == nil {
		t.Fatalf("bare tracker = (%q, %v, %v), want ok", status, got, err)
	}
	js := dashMarshalSQ(t, got)
	for _, want := range []string{`"active_engines":[]`, `"comparison":"no_data"`, `"latest_run_status":null`, `"mention_change":null`} {
		if !strings.Contains(js, want) {
			t.Fatalf("bare tracker JSON = %s, want %s", js, want)
		}
	}
}

// ---- search connections ----

func insertDashGSCSQ(t *testing.T, ctx context.Context, sdb *sqlite.DB, projectID uuid.UUID, siteURL *string, authStatus string) {
	t.Helper()
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO gsc_connections (id, project_id, google_account_id, site_url, access_token_enc, refresh_token_enc, token_expires_at, granted_scopes, auth_status)
		VALUES (?, ?, 'acct-1', ?, 'enc:a', 'enc:r', ?, 'scope', ?)
	`, uuid.NewString(), projectID.String(), siteURL, sqlite.FormatTime(dashT0SQ.Add(time.Hour)), authStatus); err != nil {
		t.Fatalf("insert gsc connection: %v", err)
	}
}

func insertDashGA4SQ(t *testing.T, ctx context.Context, sdb *sqlite.DB, projectID uuid.UUID, propertyID, displayName *string, authStatus string) {
	t.Helper()
	var tz, currency any
	if propertyID != nil {
		tz, currency = "UTC", "USD"
	}
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO ga4_connections (id, project_id, google_account_id, property_id, property_display_name, property_time_zone, property_currency_code,
			access_token_enc, refresh_token_enc, token_expires_at, granted_scopes, auth_status)
		VALUES (?, ?, 'acct-1', ?, ?, ?, ?, 'enc:a', 'enc:r', ?, 'scope', ?)
	`, uuid.NewString(), projectID.String(), propertyID, displayName, tz, currency, sqlite.FormatTime(dashT0SQ.Add(time.Hour)), authStatus); err != nil {
		t.Fatalf("insert ga4 connection: %v", err)
	}
}

func TestDashboardSearchConnectionReader_ConnectionRules(t *testing.T) {
	ctx, sdb, _ := openGoogleTestSQLite(t)
	reader := sqlite.NewDashboardSearchConnectionReader(sdb)
	site := "sc-domain:acme.io"
	prop := "properties/123"
	name := "Acme GA4"

	none := insertGoogleTestProjectSQ(t, ctx, sdb, "none.io", false)
	got, status, err := reader.ReadSearchConnections(ctx, none)
	if err != nil || status != dashboard.CardStatusOK || !reflect.DeepEqual(got, dashboard.SearchConnections{}) {
		t.Fatalf("no rows = (%+v, %q, %v), want zero connections and ok", got, status, err)
	}

	gscOnly := insertGoogleTestProjectSQ(t, ctx, sdb, "gsc.io", false)
	insertDashGSCSQ(t, ctx, sdb, gscOnly, &site, "active")
	insertDashGA4SQ(t, ctx, sdb, gscOnly, nil, nil, "active")
	got, status, err = reader.ReadSearchConnections(ctx, gscOnly)
	if err != nil || status != dashboard.CardStatusOK || !got.GSCConnected || got.GSCSiteURL == nil || *got.GSCSiteURL != site || got.GA4Connected || got.GA4PropertyDisplayName != nil {
		t.Fatalf("gsc only = (%+v, %q, %v), want GSC connected with site and GA4 unbound", got, status, err)
	}

	ga4Only := insertGoogleTestProjectSQ(t, ctx, sdb, "ga4.io", false)
	insertDashGSCSQ(t, ctx, sdb, ga4Only, &site, "requires_reconnect")
	insertDashGSCSQ(t, ctx, sdb, insertGoogleTestProjectSQ(t, ctx, sdb, "unbound.io", false), nil, "active")
	insertDashGA4SQ(t, ctx, sdb, ga4Only, &prop, &name, "active")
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
	if _, err := sdb.WriteDB().ExecContext(ctx, `UPDATE ga4_connections SET property_id = 'properties/456', updated_at = ? WHERE project_id = ?`,
		sqlite.FormatTime(dashT0SQ.Add(2*time.Hour)), ga4Only.String()); err != nil {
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

type dashProjectsSQ struct{ meta dashboard.ProjectMeta }

func (f dashProjectsSQ) GetActiveProject(context.Context, uuid.UUID) (dashboard.ProjectMeta, error) {
	return f.meta, nil
}

func TestDashboardReaders_StandaloneSchemaNotConfigured(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUpFSForTest(ctx, dbPath, standaloneFS(t, migrations.SQLiteFS)); err != nil {
		t.Fatalf("MigrateUpFSForTest(standalone) failed: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB failed: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	for _, tbl := range []string{"audits", "gsc_connections", "rank_snapshots", "ai_trackers"} {
		if sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("standalone schema unexpectedly has %s", tbl)
		}
	}

	projID := insertGoogleTestProjectSQ(t, ctx, sdb, "acme.io", false)
	proj := dashProjectSQ(projID, "acme.io")
	probe := sqlite.NewTableProber(sdb)
	audit := sqlite.NewDashboardAuditReader(sdb)
	conns := sqlite.NewDashboardSearchConnectionReader(sdb)
	rankReader := db.NewDashboardRankReader(sqlite.NewRankRepository(sdb), probe, dashNowSQ)
	aivisReader := db.NewDashboardAIVisReader(sqlite.NewAIVisRepository(sdb), probe, dashNowSQ)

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
		Projects: dashProjectsSQ{meta: proj},
		Claims:   sqlite.NewClaimStore(sdb),
		Cache:    filecache.New(t.TempDir()),
		Audit:    audit,
		Search:   dashboard.NewSearchSummaryReader(conns, nil, nil),
		Rank:     rankReader,
		AIVis:    aivisReader,
		Now:      dashNowSQ,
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
	if js := dashMarshalSQ(t, resp.Cards); strings.Count(js, `"status":"not_configured"`) != 4 || strings.Contains(js, "refresh_error") {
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
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	dbPath := testutil.NewTempSQLitePath(t)
	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = config.DBProviderSQLite
	cfg.SQLitePath = dbPath
	cfg.DatabaseURL = ""
	bundle, err := db.Open(ctx, cfg, 8)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(bundle.Close)
	if bundle.DashboardAudit == nil || bundle.DashboardRank == nil || bundle.DashboardAIVis == nil || bundle.DashboardSearchConnections == nil {
		t.Fatal("bundle dashboard readers not wired")
	}

	sdb, err := sqlite.OpenDB(ctx, dbPath, 2)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	projID := insertGoogleTestProjectSQ(t, ctx, sdb, "acme.io", false)

	readers := newDashCountingReaders()
	svc := dashboard.NewService(dashboard.Deps{
		Projects:    dashProjectsSQ{meta: dashProjectSQ(projID, "acme.io")},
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
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM data_refresh_claims WHERE project_id = ? AND claim_key LIKE 'dashboard:v1:%'`, projID.String()); n != len(dashboard.AllSections) {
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
	ctx, sdb, _ := openGoogleTestSQLite(t)

	var one int
	missing := sdb.ReadDB().QueryRowContext(ctx, `SELECT 1 FROM no_such_table_x`).Scan(&one)
	if missing == nil || !sqlite.IsUndefinedTableForTest(missing) {
		t.Fatalf("IsUndefinedTable(%v) = false, want true", missing)
	}
	if !sqlite.IsUndefinedTableForTest(fmt.Errorf("wrapped: %w", missing)) {
		t.Fatal("IsUndefinedTable(wrapped) = false, want true")
	}
	syntax := sdb.ReadDB().QueryRowContext(ctx, `SELEC 1`).Scan(&one)
	if syntax == nil || sqlite.IsUndefinedTableForTest(syntax) {
		t.Fatalf("IsUndefinedTable(syntax error %v) = true, want false", syntax)
	}
	if sqlite.IsUndefinedTableForTest(nil) || sqlite.IsUndefinedTableForTest(errors.New("no such table: plain text")) {
		t.Fatal("IsUndefinedTable(nil or non-driver error) = true, want false")
	}
}
