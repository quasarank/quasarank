package gsc

import (
	"cmp"
	"slices"
	"time"
)

// Shaping defaults (Spec 4.3).
const (
	// StrikingDistanceMinPosition and StrikingDistanceMaxPosition bound the
	// inclusive striking-distance band.
	StrikingDistanceMinPosition = 5.0
	StrikingDistanceMaxPosition = 20.0
	// DefaultStrikingDistanceLimit applies when BuildStrikingDistanceRows gets a
	// non-positive limit.
	DefaultStrikingDistanceLimit = 100
	// DefaultClickChangeLimit is the upstream row limit BuildClickChanges
	// assumes when it gets a non-positive limit.
	DefaultClickChangeLimit = 1000
	// ClickChangeTopN is how many gained and lost entries BuildClickChanges keeps.
	ClickChangeTopN = 5
)

// Totals aggregates search metrics. Position is the impression-weighted mean
// over positioned rows, and nil (never 0) when no row has a rank.
type Totals struct {
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position"`
}

// TrendPoint is one UTC calendar day of a daily trend.
type TrendPoint struct {
	Date        string   `json:"date"`
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position"`
}

// QueryPageRow is the best-ranking page of one query.
type QueryPageRow struct {
	Query       string  `json:"query"`
	Page        string  `json:"page"`
	Clicks      int64   `json:"clicks"`
	Impressions int64   `json:"impressions"`
	CTR         float64 `json:"ctr"`
	Position    float64 `json:"position"`
}

// ClickChange is one key's click movement between two periods.
type ClickChange struct {
	Key            string `json:"key"`
	CurrentClicks  int64  `json:"current_clicks"`
	PreviousClicks int64  `json:"previous_clicks"`
	Delta          int64  `json:"delta"`
}

// CountryRow is one country of the overview breakdown.
type CountryRow struct {
	Country     string `json:"country"`
	Clicks      int64  `json:"clicks"`
	Impressions int64  `json:"impressions"`
}

// DateRangeInfo is the resolved current window and, when one exists, the
// floor-clamped previous window.
type DateRangeInfo struct {
	Preset        string  `json:"preset"`
	StartDate     string  `json:"start_date"`
	EndDate       string  `json:"end_date"`
	PrevStartDate *string `json:"prev_start_date"`
	PrevEndDate   *string `json:"prev_end_date"`
}

// SumSearchTotals sums clicks and impressions, derives CTR as clicks over
// impressions (0 without impressions), and weights each positioned row's
// position by its impressions (Spec 4.3.1).
func SumSearchTotals(rows []Row) Totals {
	var t Totals
	var weighted float64
	var positioned int64
	for _, r := range rows {
		t.Clicks += r.Clicks
		t.Impressions += r.Impressions
		if r.Position != nil && r.Impressions > 0 {
			weighted += *r.Position * float64(r.Impressions)
			positioned += r.Impressions
		}
	}
	if t.Impressions > 0 {
		t.CTR = float64(t.Clicks) / float64(t.Impressions)
	}
	if positioned > 0 {
		p := weighted / float64(positioned)
		t.Position = &p
	}
	return t
}

// BuildDailyTrend emits one point per UTC calendar day of [startDate, endDate]
// from rows keyed by date first (Spec 4.3.3). Missing days are zero with a nil
// position. An inverted window gives an empty slice.
func BuildDailyTrend(rows []Row, startDate, endDate time.Time) []TrendPoint {
	byDay := make(map[string][]Row, len(rows))
	for _, r := range rows {
		if len(r.Keys) == 0 {
			continue
		}
		byDay[r.Keys[0]] = append(byDay[r.Keys[0]], r)
	}
	start, end := utcDay(startDate), utcDay(endDate)
	points := []TrendPoint{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		date := d.Format(dateLayout)
		t := SumSearchTotals(byDay[date])
		points = append(points, TrendPoint{Date: date, Clicks: t.Clicks, Impressions: t.Impressions, CTR: t.CTR, Position: t.Position})
	}
	return points
}

// BestPagePerQuery collapses ["query", "page"] rows to one row per query: the
// lowest position, tie-broken by higher impressions, then the earlier row
// (Spec 4.3.4). Rows without a position are ignored. Queries keep their
// first-seen order.
func BestPagePerQuery(rows []Row) []QueryPageRow {
	best := map[string]int{}
	out := []QueryPageRow{}
	for _, r := range rows {
		if r.Position == nil || len(r.Keys) < 2 {
			continue
		}
		cand := QueryPageRow{Query: r.Keys[0], Page: r.Keys[1], Clicks: r.Clicks, Impressions: r.Impressions, CTR: r.CTR, Position: *r.Position}
		i, seen := best[cand.Query]
		if !seen {
			best[cand.Query] = len(out)
			out = append(out, cand)
			continue
		}
		cur := out[i]
		if cand.Position < cur.Position || (cand.Position == cur.Position && cand.Impressions > cur.Impressions) {
			out[i] = cand
		}
	}
	return out
}

// BuildStrikingDistanceRows keeps BestPagePerQuery rows ranked within
// [StrikingDistanceMinPosition, StrikingDistanceMaxPosition], sorted by
// impressions descending (query ascending on ties) and truncated to limit
// (DefaultStrikingDistanceLimit when limit <= 0) (Spec 4.3.5).
func BuildStrikingDistanceRows(rows []Row, limit int) []QueryPageRow {
	if limit <= 0 {
		limit = DefaultStrikingDistanceLimit
	}
	out := []QueryPageRow{}
	for _, r := range BestPagePerQuery(rows) {
		if r.Position >= StrikingDistanceMinPosition && r.Position <= StrikingDistanceMaxPosition {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b QueryPageRow) int {
		if c := cmp.Compare(b.Impressions, a.Impressions); c != 0 {
			return c
		}
		return cmp.Compare(a.Query, b.Query)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// periodClicks indexes one period's clicks by first key. missingIsZero is true
// when an absent key provably had zero clicks: the period returned fewer than
// limit rows, or it already reached zero-click rows (Spec 4.3.6).
type periodClicks struct {
	clicks        map[string]int64
	missingIsZero bool
}

func indexClicks(rows []Row, limit int) periodClicks {
	p := periodClicks{clicks: make(map[string]int64, len(rows)), missingIsZero: len(rows) < limit}
	for _, r := range rows {
		if r.Clicks == 0 {
			p.missingIsZero = true
		}
		if len(r.Keys) == 0 {
			continue
		}
		p.clicks[r.Keys[0]] += r.Clicks
	}
	return p
}

// lookup returns the key's clicks and whether that count is known.
func (p periodClicks) lookup(key string) (int64, bool) {
	if v, ok := p.clicks[key]; ok {
		return v, true
	}
	return 0, p.missingIsZero
}

// BuildClickChanges compares single-dimension rows of two periods, each
// fetched with limit rows (DefaultClickChangeLimit when limit <= 0). Keys whose
// count is unknown in either period are excluded. It returns the top
// ClickChangeTopN gained keys (delta descending) and lost keys (delta
// ascending), key ascending on ties (Spec 4.3.6).
func BuildClickChanges(currentRows, previousRows []Row, limit int) (gained, lost []ClickChange) {
	if limit <= 0 {
		limit = DefaultClickChangeLimit
	}
	cur, prev := indexClicks(currentRows, limit), indexClicks(previousRows, limit)
	keys := make(map[string]struct{}, len(cur.clicks)+len(prev.clicks))
	for k := range cur.clicks {
		keys[k] = struct{}{}
	}
	for k := range prev.clicks {
		keys[k] = struct{}{}
	}
	gained, lost = []ClickChange{}, []ClickChange{}
	for k := range keys {
		c, okCur := cur.lookup(k)
		p, okPrev := prev.lookup(k)
		if !okCur || !okPrev {
			continue
		}
		change := ClickChange{Key: k, CurrentClicks: c, PreviousClicks: p, Delta: c - p}
		switch {
		case change.Delta > 0:
			gained = append(gained, change)
		case change.Delta < 0:
			lost = append(lost, change)
		}
	}
	slices.SortFunc(gained, func(a, b ClickChange) int {
		if c := cmp.Compare(b.Delta, a.Delta); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	slices.SortFunc(lost, func(a, b ClickChange) int {
		if c := cmp.Compare(a.Delta, b.Delta); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	if len(gained) > ClickChangeTopN {
		gained = gained[:ClickChangeTopN]
	}
	if len(lost) > ClickChangeTopN {
		lost = lost[:ClickChangeTopN]
	}
	return gained, lost
}
