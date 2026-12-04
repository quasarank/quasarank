package db

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/rank"
)

// TableProber reports whether a table exists in the backend's application
// schema. postgres.TableProber and sqlite.TableProber implement it.
type TableProber interface {
	TableExists(ctx context.Context, name string) (bool, error)
}

const (
	// dashboardRankMoverWindowDays is the look-back of the rank movers (D5).
	dashboardRankMoverWindowDays = 7
	// dashboardMaxRankMovers caps the gainers and the losers.
	dashboardMaxRankMovers = 5
	// dashboardAIVisDays is the AI visibility comparison window (spec 3.2).
	dashboardAIVisDays = 7
	// dashboardAIVisBranded is the prompt scope of the AI visibility card.
	dashboardAIVisBranded = "neutral"
)

var (
	dashboardRankTables  = []string{"rank_tracking_configs", "rank_tracking_keywords", "rank_check_runs", "rank_snapshots"}
	dashboardAIVisTables = []string{"ai_trackers", "ai_runs", "ai_observations", "ai_matches"}
)

// probeTables reports whether every listed table exists. A missing table is
// reported as (false, nil) so the reader degrades to not_configured without
// depending on driver error chains (R50-F4).
func probeTables(ctx context.Context, probe TableProber, tables []string) (bool, error) {
	for _, name := range tables {
		ok, err := probe.TableExists(ctx, name)
		if err != nil {
			return false, fmt.Errorf("dashboard: probe table %s: %w", name, err)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func defaultNow(now func() time.Time) func() time.Time {
	if now == nil {
		return time.Now
	}
	return now
}

// ---- rank ----

type dashboardRankReader struct {
	repo  rank.Repository
	probe TableProber
	now   func() time.Time
}

// NewDashboardRankReader builds the backend-neutral rank card reader over the
// Wave 30 repository reads plus rank.ComputeDelta (A50-5). Snapshot reads only
// see finished runs (status IN ('completed','partial')), so in-flight snapshots
// never count.
func NewDashboardRankReader(repo rank.Repository, probe TableProber, now func() time.Time) dashboard.RankSummaryReader {
	return &dashboardRankReader{repo: repo, probe: probe, now: defaultNow(now)}
}

type rankLatestPick struct {
	keyword string
	snap    rank.Snapshot
}

// ReadRankSummary implements dashboard.RankSummaryReader (D5):
//   - missing rank tables or no active tracker give (not_configured, nil, nil);
//   - each tracked keyword's latest position is its newest finished snapshot,
//     preferring desktop on ties;
//   - buckets are cumulative, not_ranked counts NULL latest positions and
//     avg_position is the mean of the non-NULL latest positions;
//   - the 7-day delta is baseline - current, where the baseline is the newest
//     snapshot at or before now-7d, else the earliest one.
func (r *dashboardRankReader) ReadRankSummary(ctx context.Context, project dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.RankSummary, error) {
	ok, err := probeTables(ctx, r.probe, dashboardRankTables)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return dashboard.CardStatusNotConfigured, nil, nil
	}

	configs, err := r.repo.ListActiveConfigs(ctx, project.ID)
	if err != nil {
		return "", nil, fmt.Errorf("dashboard: list rank trackers: %w", err)
	}
	if len(configs) == 0 {
		return dashboard.CardStatusNotConfigured, nil, nil
	}

	sum := &dashboard.RankSummary{
		TrackersCount: len(configs),
		TopGainers:    []dashboard.RankMover{},
		TopLosers:     []dashboard.RankMover{},
	}
	compareAt := r.now().AddDate(0, 0, -dashboardRankMoverWindowDays)
	var positionSum, positioned int
	var movers []dashboard.RankMover

	for _, cfg := range configs {
		sum.TrackedKeywordsCount += cfg.KeywordCount
		if cfg.LastSuccessfulRunAt != nil && (sum.LastSuccessfulRunAt == nil || cfg.LastSuccessfulRunAt.After(*sum.LastSuccessfulRunAt)) {
			at := *cfg.LastSuccessfulRunAt
			sum.LastSuccessfulRunAt = &at
		}

		picks, baseline, err := r.readConfig(ctx, cfg.ID, compareAt)
		if err != nil {
			return "", nil, err
		}
		for _, pick := range picks {
			pos := pick.snap.Position
			if pos == nil {
				sum.NotRanked++
				continue
			}
			positionSum += *pos
			positioned++
			if *pos <= 3 {
				sum.Top3++
			}
			if *pos <= 10 {
				sum.Top10++
			}
			if *pos <= 20 {
				sum.Top20++
			}
			base, ok := baseline[rank.PairKey{KeywordID: pick.snap.KeywordID, Device: pick.snap.Device}]
			if !ok {
				continue
			}
			if delta := rank.ComputeDelta(pos, base.Position); delta != nil && *delta != 0 {
				movers = append(movers, dashboard.RankMover{
					Keyword:  pick.keyword,
					Previous: *base.Position,
					Current:  *pos,
					Delta:    *delta,
				})
			}
		}
	}
	if positioned > 0 {
		avg := float64(positionSum) / float64(positioned)
		sum.AvgPosition = &avg
	}
	sum.TopGainers, sum.TopLosers = splitRankMovers(movers)
	return dashboard.CardStatusOK, sum, nil
}

// readConfig returns one latest pick per tracked keyword that has a finished
// snapshot, plus the 7-day baseline of every picked (keyword, device) pair.
func (r *dashboardRankReader) readConfig(ctx context.Context, configID uuid.UUID, compareAt time.Time) ([]rankLatestPick, map[rank.PairKey]rank.Snapshot, error) {
	kws, err := r.repo.ListKeywords(ctx, configID)
	if err != nil {
		return nil, nil, fmt.Errorf("dashboard: list rank keywords: %w", err)
	}
	tracked := make(map[uuid.UUID]string, len(kws))
	for _, k := range kws {
		tracked[k.ID] = k.Keyword
	}

	latest, err := r.repo.GetLatestSnapshots(ctx, configID)
	if err != nil {
		return nil, nil, fmt.Errorf("dashboard: read latest rank snapshots: %w", err)
	}
	byKeyword := make(map[uuid.UUID]rank.Snapshot, len(tracked))
	for _, snap := range latest {
		if _, ok := tracked[snap.KeywordID]; !ok {
			continue
		}
		cur, seen := byKeyword[snap.KeywordID]
		if !seen || newerRankSnapshot(snap, cur) {
			byKeyword[snap.KeywordID] = snap
		}
	}
	if len(byKeyword) == 0 {
		return nil, map[rank.PairKey]rank.Snapshot{}, nil
	}

	compare, err := r.repo.GetComparisonSnapshots(ctx, configID, compareAt)
	if err != nil {
		return nil, nil, fmt.Errorf("dashboard: read comparison rank snapshots: %w", err)
	}
	baseline := make(map[rank.PairKey]rank.Snapshot, len(byKeyword))
	wanted := make(map[rank.PairKey]bool, len(byKeyword))
	for _, snap := range byKeyword {
		wanted[rank.PairKey{KeywordID: snap.KeywordID, Device: snap.Device}] = true
	}
	for _, snap := range compare {
		key := rank.PairKey{KeywordID: snap.KeywordID, Device: snap.Device}
		if wanted[key] {
			baseline[key] = snap
		}
	}

	var missing []uuid.UUID
	for key := range wanted {
		if _, ok := baseline[key]; !ok {
			missing = append(missing, key.KeywordID)
		}
	}
	if len(missing) > 0 {
		sort.Slice(missing, func(i, j int) bool { return missing[i].String() < missing[j].String() })
		earliest, err := r.repo.GetEarliestSnapshotsForKeywords(ctx, configID, missing)
		if err != nil {
			return nil, nil, fmt.Errorf("dashboard: read earliest rank snapshots: %w", err)
		}
		for _, snap := range earliest {
			key := rank.PairKey{KeywordID: snap.KeywordID, Device: snap.Device}
			if _, ok := baseline[key]; !ok && wanted[key] {
				baseline[key] = snap
			}
		}
	}

	picks := make([]rankLatestPick, 0, len(byKeyword))
	for id, snap := range byKeyword {
		picks = append(picks, rankLatestPick{keyword: tracked[id], snap: snap})
	}
	return picks, baseline, nil
}

// newerRankSnapshot reports whether a should replace b as a keyword's latest
// snapshot: newer checked_at wins, then desktop, then device name order.
func newerRankSnapshot(a, b rank.Snapshot) bool {
	if !a.CheckedAt.Equal(b.CheckedAt) {
		return a.CheckedAt.After(b.CheckedAt)
	}
	if (a.Device == rank.DeviceDesktop) != (b.Device == rank.DeviceDesktop) {
		return a.Device == rank.DeviceDesktop
	}
	return a.Device < b.Device
}

// splitRankMovers returns gainers (delta > 0, largest first) and losers
// (delta < 0, largest drop first), each tie-broken by keyword and capped.
func splitRankMovers(movers []dashboard.RankMover) ([]dashboard.RankMover, []dashboard.RankMover) {
	gainers := []dashboard.RankMover{}
	losers := []dashboard.RankMover{}
	for _, m := range movers {
		if m.Delta > 0 {
			gainers = append(gainers, m)
		} else if m.Delta < 0 {
			losers = append(losers, m)
		}
	}
	sort.Slice(gainers, func(i, j int) bool {
		if gainers[i].Delta != gainers[j].Delta {
			return gainers[i].Delta > gainers[j].Delta
		}
		return rankMoverTiebreak(gainers[i], gainers[j])
	})
	sort.Slice(losers, func(i, j int) bool {
		if losers[i].Delta != losers[j].Delta {
			return losers[i].Delta < losers[j].Delta
		}
		return rankMoverTiebreak(losers[i], losers[j])
	})
	if len(gainers) > dashboardMaxRankMovers {
		gainers = gainers[:dashboardMaxRankMovers]
	}
	if len(losers) > dashboardMaxRankMovers {
		losers = losers[:dashboardMaxRankMovers]
	}
	return gainers, losers
}

// rankMoverTiebreak orders equal-delta movers by keyword, then current and
// previous position, so the same keyword tracked in two markets sorts
// deterministically.
func rankMoverTiebreak(a, b dashboard.RankMover) bool {
	if a.Keyword != b.Keyword {
		return a.Keyword < b.Keyword
	}
	if a.Current != b.Current {
		return a.Current < b.Current
	}
	return a.Previous < b.Previous
}

// ---- AI visibility ----

type dashboardAIVisReader struct {
	repo  aivis.Repository
	probe TableProber
	now   func() time.Time
}

// NewDashboardAIVisReader builds the backend-neutral AI visibility card reader
// (D3). It reuses aivis.ComputeTrend and its 90% coverage gate instead of
// re-deriving the comparison in SQL.
func NewDashboardAIVisReader(repo aivis.Repository, probe TableProber, now func() time.Time) dashboard.AIVisSummaryReader {
	return &dashboardAIVisReader{repo: repo, probe: probe, now: defaultNow(now)}
}

// ReadAIVisSummary implements dashboard.AIVisSummaryReader. Missing AI
// visibility tables or no tracker give (not_configured, nil, nil).
func (r *dashboardAIVisReader) ReadAIVisSummary(ctx context.Context, project dashboard.ProjectMeta) (dashboard.CardStatus, *dashboard.AIVisSummary, error) {
	ok, err := probeTables(ctx, r.probe, dashboardAIVisTables)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return dashboard.CardStatusNotConfigured, nil, nil
	}

	tracker, err := r.repo.GetTrackerByProject(ctx, project.ID)
	if err != nil {
		return "", nil, fmt.Errorf("dashboard: read ai visibility tracker: %w", err)
	}
	if tracker == nil {
		return dashboard.CardStatusNotConfigured, nil, nil
	}

	runs, err := r.repo.ListRuns(ctx, project.ID, 1)
	if err != nil {
		return "", nil, fmt.Errorf("dashboard: list ai visibility runs: %w", err)
	}

	now := r.now().UTC()
	since := now.Add(-time.Duration(2*dashboardAIVisDays) * 24 * time.Hour)
	trendRuns, rows, err := r.repo.ListTrendObservations(ctx, project.ID, since, aivis.MaxTrendRuns, dashboardAIVisBranded)
	if err != nil {
		return "", nil, fmt.Errorf("dashboard: read ai visibility trend: %w", err)
	}
	trend := aivis.ComputeTrend(now, dashboardAIVisDays, dashboardAIVisBranded, trendRuns, rows)

	engines := make([]string, 0, len(tracker.ActiveEngines))
	for _, e := range tracker.ActiveEngines {
		engines = append(engines, string(e))
	}
	sum := &dashboard.AIVisSummary{
		TrackerEnabled:    tracker.Enabled,
		ActiveEngines:     engines,
		Days:              trend.Days,
		Comparison:        trend.Comparison,
		CoveragePct:       math.Round(trend.Current.Coverage*1000) / 10,
		MentionRate:       trend.Mentions.Current,
		CitationRate:      trend.Citations.Current,
		MentionChange:     trend.Mentions.Change,
		CitationChange:    trend.Citations.Change,
		EvaluatorDegraded: trend.Meta.Degraded,
	}
	if len(runs) > 0 {
		status := runs[0].Status
		sum.LatestRunStatus = &status
	}
	dashboard.GateAIVisChanges(sum)
	return dashboard.CardStatusOK, sum, nil
}
