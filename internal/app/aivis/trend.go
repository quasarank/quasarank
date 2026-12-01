package aivis

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// MinCoverage is the minimum answered-observation ratio (90%) required in both
	// periods before trend deltas are published.
	MinCoverage = 0.90

	// MaxTrendRuns caps the number of newest finished runs considered by ComputeTrend.
	MaxTrendRuns = 400

	// ComparisonComparable indicates both periods meet MinCoverage with >= 1 matched cell.
	ComparisonComparable = "comparable"
	// ComparisonIncomplete indicates >= 1 matched cell exists but at least one period is below MinCoverage.
	ComparisonIncomplete = "incomplete"
	// ComparisonScopeChanged indicates both periods have finished runs but share zero matched 6-tuple cells.
	ComparisonScopeChanged = "scope_changed"
	// ComparisonNoPrevious indicates the current period has finished runs while the previous period has none.
	ComparisonNoPrevious = "no_previous"
	// ComparisonNoData indicates the current period has zero finished runs.
	ComparisonNoData = "no_data"

	defaultTrendDays = 7
)

// BrandSummary aggregates answered-only visibility metrics and 1-based mention position
// for one target or competitor brand across observations in scope.
type BrandSummary struct {
	BrandName     string   `json:"brand_name"`
	BrandDomain   string   `json:"brand_domain"`
	IsTargetBrand bool     `json:"is_target_brand"`
	Answers       int      `json:"answers"`
	Mentions      int      `json:"mentions"`
	Citations     int      `json:"citations"`
	MentionRate   *float64 `json:"mention_rate"`
	CitationRate  *float64 `json:"citation_rate"`
	AvgPosition   *float64 `json:"avg_position"`
	PositionTotal int      `json:"position_total"`
	PositionCount int      `json:"position_count"`
}

// CoverageView reports 3-state + pending observation counts and answered-only coverage.
type CoverageView struct {
	Expected     int     `json:"expected"`
	Answered     int     `json:"answered"`
	NoAnswer     int     `json:"no_answer"`
	Failed       int     `json:"failed"`
	Pending      int     `json:"pending"`
	CoverageRate float64 `json:"coverage_rate"`
}

// TrendPeriod summarizes run, outcome, cell, and coverage totals for one comparison window.
type TrendPeriod struct {
	Runs         int       `json:"runs"`
	Expected     int       `json:"expected"`
	Answered     int       `json:"answered"`
	NoAnswer     int       `json:"no_answer"`
	Failed       int       `json:"failed"`
	Cells        int       `json:"cells"`
	MatchedCells int       `json:"matched_cells"`
	Coverage     float64   `json:"coverage"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
}

// TrendMetric carries current, previous, and suppressed-or-published delta percentages.
type TrendMetric struct {
	Current  *float64 `json:"current"`
	Previous *float64 `json:"previous"`
	Change   *float64 `json:"change"`
}

// EngineTrend reports per-engine coverage, matched-cell counts, and mention/citation metrics.
type EngineTrend struct {
	Engine           Engine      `json:"engine"`
	Comparison       string      `json:"comparison"`
	CurrentCoverage  float64     `json:"current_coverage"`
	PreviousCoverage float64     `json:"previous_coverage"`
	MatchedCells     int         `json:"matched_cells"`
	Mentions         TrendMetric `json:"mentions"`
	Citations        TrendMetric `json:"citations"`
}

// TrendRunPoint holds one chronological run point for longitudinal trend charting.
type TrendRunPoint struct {
	RunID        uuid.UUID `json:"run_id"`
	CreatedAt    time.Time `json:"created_at"`
	Status       string    `json:"status"`
	Answered     int       `json:"answered"`
	Expected     int       `json:"expected"`
	MentionRate  *float64  `json:"mention_rate"`
	CitationRate *float64  `json:"citation_rate"`
}

// TrendResult is the full 90%-gated 6-tuple matched-cells trend response.
type TrendResult struct {
	Days       int                   `json:"days"`
	Branded    string                `json:"branded"`
	Comparison string                `json:"comparison"`
	Current    TrendPeriod           `json:"current"`
	Previous   TrendPeriod           `json:"previous"`
	Mentions   TrendMetric           `json:"mentions"`
	Citations  TrendMetric           `json:"citations"`
	Engines    []EngineTrend         `json:"engines"`
	Runs       []TrendRunPoint       `json:"runs"`
	Meta       domain.CapabilityMeta `json:"meta"`
}

// ComputeCoverage computes 3-state + pending counts and answered-only coverage (answered / expected).
func ComputeCoverage(rows []ObservationWithDetails) CoverageView {
	view := CoverageView{
		Expected: len(rows),
	}
	for _, row := range rows {
		switch classifyOutcome(row.Observation.CollectionStatus, row.Observation.OutcomeStatus) {
		case OutcomeStatusAnswered:
			view.Answered++
		case OutcomeStatusNoAnswer:
			view.NoAnswer++
		case OutcomeStatusFailed:
			view.Failed++
		default:
			view.Pending++
		}
	}
	view.CoverageRate = ratio(view.Answered, view.Expected)
	return view
}

type brandAgg struct {
	key           string
	brandName     string
	brandDomain   string
	isTarget      bool
	mentions      int
	citations     int
	positionTotal int
	positionCount int
	latestRunAt   time.Time
	hasRunAt      bool
}

type obsBrandMatch struct {
	key         string
	brandName   string
	brandDomain string
	isTarget    bool
	mentioned   bool
	cited       bool
	hasOffset   bool
	firstOffset int
}

// SummarizeBrands aggregates brand visibility strictly across answered observations,
// excluding no_answer, failed, and pending rows from rates and 1-based position rankings.
func SummarizeBrands(rows []ObservationWithDetails) []BrandSummary {
	answeredCount := 0
	byBrand := make(map[string]*brandAgg)

	for _, row := range rows {
		if classifyOutcome(row.Observation.CollectionStatus, row.Observation.OutcomeStatus) != OutcomeStatusAnswered {
			continue
		}
		answeredCount++

		if len(row.Matches) == 0 {
			continue
		}

		// Deduplicate by brand key within one observation so duplicate rows never inflate counts.
		perObs := make(map[string]*obsBrandMatch, len(row.Matches))
		for _, m := range row.Matches {
			dom := strings.ToLower(strings.TrimSpace(m.BrandDomain))
			name := strings.TrimSpace(m.BrandName)
			key := dom
			if key == "" {
				key = "name:" + strings.ToLower(name)
			}
			if key == "name:" {
				continue
			}

			cur, ok := perObs[key]
			if !ok {
				cur = &obsBrandMatch{
					key:         key,
					brandName:   name,
					brandDomain: dom,
					isTarget:    m.IsTargetBrand,
				}
				perObs[key] = cur
			}
			if cur.brandName == "" && name != "" {
				cur.brandName = name
			}
			cur.isTarget = cur.isTarget || m.IsTargetBrand
			cur.mentioned = cur.mentioned || m.Mentioned
			cur.cited = cur.cited || m.Cited
			if m.Mentioned && m.FirstMentionOffset != nil && *m.FirstMentionOffset >= 0 {
				off := *m.FirstMentionOffset
				if !cur.hasOffset || off < cur.firstOffset {
					cur.hasOffset = true
					cur.firstOffset = off
				}
			}
		}

		ranked := make([]*obsBrandMatch, 0, len(perObs))
		for _, ob := range perObs {
			agg, ok := byBrand[ob.key]
			if !ok {
				displayName := ob.brandName
				if displayName == "" {
					displayName = ob.brandDomain
				}
				agg = &brandAgg{
					key:         ob.key,
					brandName:   displayName,
					brandDomain: ob.brandDomain,
					isTarget:    ob.isTarget,
					latestRunAt: row.RunCreatedAt,
					hasRunAt:    !row.RunCreatedAt.IsZero(),
				}
				byBrand[ob.key] = agg
			} else {
				agg.isTarget = agg.isTarget || ob.isTarget
				if ob.brandName != "" {
					if !row.RunCreatedAt.IsZero() && (!agg.hasRunAt || row.RunCreatedAt.After(agg.latestRunAt)) {
						agg.brandName = ob.brandName
						agg.latestRunAt = row.RunCreatedAt
						agg.hasRunAt = true
					} else if !agg.hasRunAt && agg.brandName == agg.brandDomain {
						agg.brandName = ob.brandName
					}
				}
			}

			if ob.mentioned {
				agg.mentions++
				if ob.hasOffset {
					ranked = append(ranked, ob)
				}
			}
			if ob.cited {
				agg.citations++
			}
		}

		if len(ranked) > 0 {
			// Sort mentioned brands by first_mention_offset ASC (with deterministic tie-break),
			// then assign 1-based standard competition ranks so equal offsets share the same rank.
			slices.SortFunc(ranked, func(a, b *obsBrandMatch) int {
				if c := cmp.Compare(a.firstOffset, b.firstOffset); c != 0 {
					return c
				}
				return cmp.Compare(a.key, b.key)
			})
			prevRank := 0
			for i, ob := range ranked {
				rank := i + 1
				if i > 0 && ob.firstOffset == ranked[i-1].firstOffset {
					rank = prevRank
				}
				prevRank = rank
				agg := byBrand[ob.key]
				agg.positionTotal += rank
				agg.positionCount++
			}
		}
	}

	if len(byBrand) == 0 {
		return []BrandSummary{}
	}

	out := make([]BrandSummary, 0, len(byBrand))
	for _, agg := range byBrand {
		var mentionRate, citationRate, avgPosition *float64
		if answeredCount > 0 {
			mr := round1(float64(agg.mentions) / float64(answeredCount) * 100.0)
			cr := round1(float64(agg.citations) / float64(answeredCount) * 100.0)
			mentionRate = &mr
			citationRate = &cr
		}
		if agg.positionCount > 0 {
			ap := round1(float64(agg.positionTotal) / float64(agg.positionCount))
			avgPosition = &ap
		}
		out = append(out, BrandSummary{
			BrandName:     agg.brandName,
			BrandDomain:   agg.brandDomain,
			IsTargetBrand: agg.isTarget,
			Answers:       answeredCount,
			Mentions:      agg.mentions,
			Citations:     agg.citations,
			MentionRate:   mentionRate,
			CitationRate:  citationRate,
			AvgPosition:   avgPosition,
			PositionTotal: agg.positionTotal,
			PositionCount: agg.positionCount,
		})
	}

	slices.SortFunc(out, func(a, b BrandSummary) int {
		if a.IsTargetBrand != b.IsTargetBrand {
			if a.IsTargetBrand {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.Mentions, a.Mentions); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Citations, a.Citations); c != 0 {
			return c
		}
		if c := cmp.Compare(strings.ToLower(a.BrandName), strings.ToLower(b.BrandName)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.BrandName, b.BrandName); c != 0 {
			return c
		}
		return cmp.Compare(a.BrandDomain, b.BrandDomain)
	})

	return out
}

type trendPeriodKind int

const (
	periodCurrent trendPeriodKind = iota + 1
	periodPrevious
)

type trendCellKey struct {
	promptID     uuid.UUID
	engine       Engine
	locationCode int
	languageCode string
	brandName    string
	brandDomain  string
}

type cellAccum struct {
	answered  int
	mentions  int
	citations int
}

type runWindowEntry struct {
	run    Run
	period trendPeriodKind
}

type engineAccum struct {
	curRuns   map[uuid.UUID]struct{}
	prevRuns  map[uuid.UUID]struct{}
	curExp    int
	curAns    int
	prevExp   int
	prevAns   int
	curCells  map[trendCellKey]*cellAccum
	prevCells map[trendCellKey]*cellAccum
}

type runObsAccum struct {
	expected int
	answered int
	allCells map[trendCellKey]*cellAccum
}

// ComputeTrend computes a 90%-coverage-gated 6-tuple matched-cells trend comparing
// current = (now - days, now] against previous = (now - 2*days, now - days].
func ComputeTrend(now time.Time, days int, branded string, runs []Run, rows []TrendObservationRow) TrendResult {
	if days <= 0 {
		days = defaultTrendDays
	}
	normBranded := normalizeBrandedFilter(branded)

	nowUTC := now.UTC()
	window := time.Duration(days) * 24 * time.Hour
	cutoff1 := nowUTC.Add(-window)
	cutoff2 := nowUTC.Add(-2 * window)

	res := TrendResult{
		Days:       days,
		Branded:    normBranded,
		Comparison: ComparisonNoData,
		Current: TrendPeriod{
			From: cutoff1,
			To:   nowUTC,
		},
		Previous: TrendPeriod{
			From: cutoff2,
			To:   cutoff1,
		},
		Engines: []EngineTrend{},
		Runs:    []TrendRunPoint{},
	}

	// Step 1: Exclude active runs (queued/running) and runs outside (cutoff2, nowUTC],
	// deduplicate by ID, sort newest first, and cap to MaxTrendRuns.
	eligible := make([]Run, 0, len(runs))
	seenRunIDs := make(map[uuid.UUID]struct{}, len(runs))
	for _, r := range runs {
		if r.Status == RunStatusQueued || r.Status == RunStatusRunning {
			continue
		}
		if _, dup := seenRunIDs[r.ID]; dup {
			continue
		}
		createdUTC := r.CreatedAt.UTC()
		if !createdUTC.After(cutoff2) || createdUTC.After(nowUTC) {
			continue
		}
		seenRunIDs[r.ID] = struct{}{}
		r.CreatedAt = createdUTC
		eligible = append(eligible, r)
	}

	slices.SortFunc(eligible, func(a, b Run) int {
		if a.CreatedAt.After(b.CreatedAt) {
			return -1
		}
		if a.CreatedAt.Before(b.CreatedAt) {
			return 1
		}
		return cmp.Compare(b.ID.String(), a.ID.String())
	})
	if len(eligible) > MaxTrendRuns {
		eligible = eligible[:MaxTrendRuns]
	}

	runMap := make(map[uuid.UUID]runWindowEntry, len(eligible))
	for _, r := range eligible {
		p := periodPrevious
		if r.CreatedAt.After(cutoff1) {
			p = periodCurrent
			res.Current.Runs++
		} else {
			res.Previous.Runs++
		}
		if r.EvaluatorDegraded {
			res.Meta.Degraded = true
		}
		runMap[r.ID] = runWindowEntry{run: r, period: p}
	}

	// Step 2: Partition filtered observations into periods, 6-tuple cells, per-engine accumulators, and per-run accumulators.
	curCells := make(map[trendCellKey]*cellAccum)
	prevCells := make(map[trendCellKey]*cellAccum)
	byEngine := make(map[Engine]*engineAccum)
	byRun := make(map[uuid.UUID]*runObsAccum, len(eligible))

	for _, row := range rows {
		if !matchesBrandedFilter(row.Branded, normBranded) {
			continue
		}
		entry, ok := runMap[row.RunID]
		if !ok {
			continue
		}

		engAcc := getOrCreateEngineAccum(byEngine, row.Engine)
		runAcc := getOrCreateRunAccum(byRun, row.RunID)
		runAcc.expected++

		outcome := classifyOutcome(row.CollectionStatus, row.OutcomeStatus)
		if entry.period == periodCurrent {
			res.Current.Expected++
			engAcc.curRuns[row.RunID] = struct{}{}
			engAcc.curExp++
			switch outcome {
			case OutcomeStatusAnswered:
				res.Current.Answered++
				engAcc.curAns++
			case OutcomeStatusNoAnswer:
				res.Current.NoAnswer++
			case OutcomeStatusFailed:
				res.Current.Failed++
			}
		} else {
			res.Previous.Expected++
			engAcc.prevRuns[row.RunID] = struct{}{}
			engAcc.prevExp++
			switch outcome {
			case OutcomeStatusAnswered:
				res.Previous.Answered++
				engAcc.prevAns++
			case OutcomeStatusNoAnswer:
				res.Previous.NoAnswer++
			case OutcomeStatusFailed:
				res.Previous.Failed++
			}
		}

		if outcome != OutcomeStatusAnswered {
			continue
		}

		runAcc.answered++
		key := buildCellKey(row, entry.run)
		addCellObservation(runAcc.allCells, key, row.TargetMentioned, row.TargetCited)
		if entry.period == periodCurrent {
			addCellObservation(curCells, key, row.TargetMentioned, row.TargetCited)
			addCellObservation(engAcc.curCells, key, row.TargetMentioned, row.TargetCited)
		} else {
			addCellObservation(prevCells, key, row.TargetMentioned, row.TargetCited)
			addCellObservation(engAcc.prevCells, key, row.TargetMentioned, row.TargetCited)
		}
	}

	// Step 3: Compute overall matched cells, period coverage, comparison state, and top-level metrics.
	curKeys := sortedCellKeys(curCells)
	matchedKeys := sortedMatchedCellKeys(curCells, prevCells)
	matchedSet := make(map[trendCellKey]struct{}, len(matchedKeys))
	for _, k := range matchedKeys {
		matchedSet[k] = struct{}{}
	}

	res.Current.Cells = len(curCells)
	res.Current.MatchedCells = len(matchedKeys)
	res.Current.Coverage = ratio(res.Current.Answered, res.Current.Expected)

	res.Previous.Cells = len(prevCells)
	res.Previous.MatchedCells = len(matchedKeys)
	res.Previous.Coverage = ratio(res.Previous.Answered, res.Previous.Expected)

	res.Comparison = determineComparison(
		res.Current.Runs,
		res.Previous.Runs,
		len(matchedKeys),
		res.Current.Answered,
		res.Current.Expected,
		res.Previous.Answered,
		res.Previous.Expected,
	)

	allowOverallChange := res.Comparison == ComparisonComparable
	res.Mentions, res.Citations = buildTrendMetrics(matchedKeys, curKeys, curCells, prevCells, allowOverallChange)

	// Step 4: Build per-engine breakdown sorted in canonical AllEngines() order.
	if len(byEngine) > 0 {
		engines := make([]Engine, 0, len(byEngine))
		for e := range byEngine {
			engines = append(engines, e)
		}
		slices.SortFunc(engines, func(a, b Engine) int {
			if c := cmp.Compare(engineOrderIndex(a), engineOrderIndex(b)); c != 0 {
				return c
			}
			return cmp.Compare(string(a), string(b))
		})

		res.Engines = make([]EngineTrend, 0, len(engines))
		for _, e := range engines {
			acc := byEngine[e]
			engCurKeys := sortedCellKeys(acc.curCells)
			engMatchedKeys := sortedMatchedCellKeys(acc.curCells, acc.prevCells)
			engComp := determineComparison(
				len(acc.curRuns),
				len(acc.prevRuns),
				len(engMatchedKeys),
				acc.curAns,
				acc.curExp,
				acc.prevAns,
				acc.prevExp,
			)
			// Hard suppression: publish per-engine Change ONLY when BOTH overall and per-engine are comparable.
			allowEngChange := allowOverallChange && engComp == ComparisonComparable
			engMentions, engCitations := buildTrendMetrics(engMatchedKeys, engCurKeys, acc.curCells, acc.prevCells, allowEngChange)

			res.Engines = append(res.Engines, EngineTrend{
				Engine:           e,
				Comparison:       engComp,
				CurrentCoverage:  ratio(acc.curAns, acc.curExp),
				PreviousCoverage: ratio(acc.prevAns, acc.prevExp),
				MatchedCells:     len(engMatchedKeys),
				Mentions:         engMentions,
				Citations:        engCitations,
			})
		}
	}

	// Step 5: Build chronological per-run chart points using matched cells (or all answered cells when none match).
	if len(eligible) > 0 {
		chrono := slices.Clone(eligible)
		slices.SortFunc(chrono, func(a, b Run) int {
			if a.CreatedAt.Before(b.CreatedAt) {
				return -1
			}
			if a.CreatedAt.After(b.CreatedAt) {
				return 1
			}
			return cmp.Compare(a.ID.String(), b.ID.String())
		})

		res.Runs = make([]TrendRunPoint, 0, len(chrono))
		for _, r := range chrono {
			pt := TrendRunPoint{
				RunID:     r.ID,
				CreatedAt: r.CreatedAt,
				Status:    r.Status,
			}
			if acc, ok := byRun[r.ID]; ok {
				pt.Expected = acc.expected
				pt.Answered = acc.answered

				var keys []trendCellKey
				if len(matchedSet) > 0 {
					keys = make([]trendCellKey, 0, len(acc.allCells))
					for k := range acc.allCells {
						if _, matched := matchedSet[k]; matched {
							keys = append(keys, k)
						}
					}
					sortCellKeySlice(keys)
				} else {
					keys = sortedCellKeys(acc.allCells)
				}
				if len(keys) > 0 {
					mr, cr := meanCellRates(keys, acc.allCells)
					mRounded := round1(mr)
					cRounded := round1(cr)
					pt.MentionRate = &mRounded
					pt.CitationRate = &cRounded
				}
			}
			res.Runs = append(res.Runs, pt)
		}
	}

	return res
}

func classifyOutcome(collectionStatus string, outcomeStatus *string) string {
	if outcomeStatus != nil {
		switch *outcomeStatus {
		case OutcomeStatusAnswered:
			return OutcomeStatusAnswered
		case OutcomeStatusNoAnswer:
			return OutcomeStatusNoAnswer
		case OutcomeStatusFailed:
			return OutcomeStatusFailed
		}
	}
	if collectionStatus == CollectionStatusFailed {
		return OutcomeStatusFailed
	}
	return CollectionStatusPending
}

func normalizeBrandedFilter(branded string) string {
	switch strings.ToLower(strings.TrimSpace(branded)) {
	case "branded":
		return "branded"
	case "all":
		return "all"
	default:
		return "neutral"
	}
}

func matchesBrandedFilter(isBranded bool, filter string) bool {
	switch filter {
	case "branded":
		return isBranded
	case "all":
		return true
	default:
		return !isBranded
	}
}

func buildCellKey(row TrendObservationRow, run Run) trendCellKey {
	loc := row.LocationCode
	if loc == 0 {
		loc = run.LocationCode
	}
	lang := row.LanguageCode
	if lang == "" {
		lang = run.LanguageCode
	}
	var brandName, brandDomain string
	if row.TargetBrandName != nil {
		brandName = *row.TargetBrandName
	}
	if row.TargetBrandDomain != nil {
		brandDomain = *row.TargetBrandDomain
	}
	return trendCellKey{
		promptID:     row.PromptID,
		engine:       row.Engine,
		locationCode: loc,
		languageCode: lang,
		brandName:    brandName,
		brandDomain:  brandDomain,
	}
}

func addCellObservation(cells map[trendCellKey]*cellAccum, key trendCellKey, mentioned, cited bool) {
	acc, ok := cells[key]
	if !ok {
		acc = &cellAccum{}
		cells[key] = acc
	}
	acc.answered++
	if mentioned {
		acc.mentions++
	}
	if cited {
		acc.citations++
	}
}

func getOrCreateEngineAccum(m map[Engine]*engineAccum, e Engine) *engineAccum {
	acc, ok := m[e]
	if !ok {
		acc = &engineAccum{
			curRuns:   make(map[uuid.UUID]struct{}),
			prevRuns:  make(map[uuid.UUID]struct{}),
			curCells:  make(map[trendCellKey]*cellAccum),
			prevCells: make(map[trendCellKey]*cellAccum),
		}
		m[e] = acc
	}
	return acc
}

func getOrCreateRunAccum(m map[uuid.UUID]*runObsAccum, runID uuid.UUID) *runObsAccum {
	acc, ok := m[runID]
	if !ok {
		acc = &runObsAccum{
			allCells: make(map[trendCellKey]*cellAccum),
		}
		m[runID] = acc
	}
	return acc
}

func sortedCellKeys(cells map[trendCellKey]*cellAccum) []trendCellKey {
	if len(cells) == 0 {
		return nil
	}
	keys := make([]trendCellKey, 0, len(cells))
	for k := range cells {
		keys = append(keys, k)
	}
	sortCellKeySlice(keys)
	return keys
}

func sortedMatchedCellKeys(curCells, prevCells map[trendCellKey]*cellAccum) []trendCellKey {
	if len(curCells) == 0 || len(prevCells) == 0 {
		return nil
	}
	keys := make([]trendCellKey, 0)
	for k := range curCells {
		if _, ok := prevCells[k]; ok {
			keys = append(keys, k)
		}
	}
	sortCellKeySlice(keys)
	return keys
}

func sortCellKeySlice(keys []trendCellKey) {
	slices.SortFunc(keys, func(a, b trendCellKey) int {
		if c := cmp.Compare(a.promptID.String(), b.promptID.String()); c != 0 {
			return c
		}
		if c := cmp.Compare(string(a.engine), string(b.engine)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.locationCode, b.locationCode); c != 0 {
			return c
		}
		if c := cmp.Compare(a.languageCode, b.languageCode); c != 0 {
			return c
		}
		if c := cmp.Compare(a.brandName, b.brandName); c != 0 {
			return c
		}
		return cmp.Compare(a.brandDomain, b.brandDomain)
	})
}

func meanCellRates(keys []trendCellKey, cells map[trendCellKey]*cellAccum) (float64, float64) {
	var mentionSum, citationSum float64
	for _, k := range keys {
		acc := cells[k]
		if acc == nil || acc.answered == 0 {
			continue
		}
		mentionSum += float64(acc.mentions) / float64(acc.answered) * 100.0
		citationSum += float64(acc.citations) / float64(acc.answered) * 100.0
	}
	n := float64(len(keys))
	return mentionSum / n, citationSum / n
}

func buildTrendMetrics(
	matchedKeys, curKeys []trendCellKey,
	curCells, prevCells map[trendCellKey]*cellAccum,
	allowChange bool,
) (TrendMetric, TrendMetric) {
	if len(matchedKeys) > 0 {
		curMR, curCR := meanCellRates(matchedKeys, curCells)
		prevMR, prevCR := meanCellRates(matchedKeys, prevCells)
		curM := round1(curMR)
		curC := round1(curCR)
		prevM := round1(prevMR)
		prevC := round1(prevCR)

		mentions := TrendMetric{Current: &curM, Previous: &prevM}
		citations := TrendMetric{Current: &curC, Previous: &prevC}
		if allowChange {
			chgM := round1(curM - prevM)
			chgC := round1(curC - prevC)
			mentions.Change = &chgM
			citations.Change = &chgC
		}
		return mentions, citations
	}

	if len(curKeys) > 0 {
		curMR, curCR := meanCellRates(curKeys, curCells)
		curM := round1(curMR)
		curC := round1(curCR)
		return TrendMetric{Current: &curM}, TrendMetric{Current: &curC}
	}

	return TrendMetric{}, TrendMetric{}
}

func determineComparison(currentRuns, previousRuns, matchedCells, curAnswered, curExpected, prevAnswered, prevExpected int) string {
	switch {
	case currentRuns == 0:
		return ComparisonNoData
	case previousRuns == 0:
		return ComparisonNoPrevious
	case matchedCells == 0:
		return ComparisonScopeChanged
	case meetsMinCoverage(curAnswered, curExpected) && meetsMinCoverage(prevAnswered, prevExpected):
		return ComparisonComparable
	default:
		return ComparisonIncomplete
	}
}

func meetsMinCoverage(answered, expected int) bool {
	if expected <= 0 {
		return false
	}
	// Exact integer comparison for MinCoverage == 0.90 (9/10) avoids floating-point drift.
	if MinCoverage == 0.90 {
		return int64(answered)*10 >= int64(expected)*9
	}
	return float64(answered)/float64(expected) >= MinCoverage
}

func ratio(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func round1(v float64) float64 {
	r := math.Round(v*10) / 10
	if r == 0 {
		return 0
	}
	return r
}

func engineOrderIndex(e Engine) int {
	switch e {
	case EngineChatGPT:
		return 0
	case EngineGemini:
		return 1
	case EngineGoogleAIOverview:
		return 2
	case EngineGoogleAIMode:
		return 3
	case EngineClaude:
		return 4
	case EnginePerplexity:
		return 5
	default:
		return 6
	}
}
