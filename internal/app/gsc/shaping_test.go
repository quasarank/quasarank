package gsc_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/quasarank/quasarank/internal/app/gsc"
)

func row(keys []string, clicks, impressions int64, pos *float64) gsc.Row {
	ctr := 0.0
	if impressions > 0 {
		ctr = float64(clicks) / float64(impressions)
	}
	return gsc.Row{Keys: keys, Clicks: clicks, Impressions: impressions, CTR: ctr, Position: pos}
}

func TestShaping_TotalsTrendBestPageStrikingAndChanges(t *testing.T) {
	t.Run("totals", func(t *testing.T) {
		got := gsc.SumSearchTotals([]gsc.Row{
			row([]string{"a"}, 10, 100, f64(2.0)),
			row([]string{"b"}, 5, 300, f64(6.0)),
			row([]string{"c"}, 0, 0, nil),
		})
		if got.Clicks != 15 || got.Impressions != 400 || math.Abs(got.CTR-0.0375) > 1e-12 || got.Position == nil || math.Abs(*got.Position-5.0) > 1e-12 {
			t.Fatalf("totals = %+v (position %v), want 15/400/0.0375/5.0", got, got.Position)
		}
		allNil := gsc.SumSearchTotals([]gsc.Row{row([]string{"a"}, 3, 30, nil), row([]string{"b"}, 1, 10, nil)})
		if allNil.Position != nil || allNil.Clicks != 4 || allNil.Impressions != 40 {
			t.Fatalf("all-nil totals = %+v, want a nil position", allNil)
		}
		// A positioned row without impressions carries no weight.
		zeroImpr := gsc.SumSearchTotals([]gsc.Row{row([]string{"a"}, 0, 0, f64(3))})
		if zeroImpr.CTR != 0 || zeroImpr.Position != nil || math.IsNaN(zeroImpr.CTR) {
			t.Fatalf("zero-impression totals = %+v, want CTR 0 and nil position", zeroImpr)
		}
		if empty := gsc.SumSearchTotals(nil); empty != (gsc.Totals{}) {
			t.Fatalf("empty totals = %+v", empty)
		}
	})

	t.Run("daily trend zero-fills", func(t *testing.T) {
		trend := gsc.BuildDailyTrend([]gsc.Row{row([]string{"2026-11-02"}, 4, 40, f64(3.5))}, day(2026, 11, 1), day(2026, 11, 3))
		if len(trend) != 3 {
			t.Fatalf("trend has %d points, want 3", len(trend))
		}
		want := []string{"2026-11-01", "2026-11-02", "2026-11-03"}
		for i, p := range trend {
			if p.Date != want[i] {
				t.Fatalf("point %d date = %q, want %q", i, p.Date, want[i])
			}
		}
		if trend[0].Clicks != 0 || trend[0].Impressions != 0 || trend[0].CTR != 0 || trend[0].Position != nil ||
			trend[2].Clicks != 0 || trend[2].Position != nil {
			t.Fatalf("missing days not zero-filled with nil position: %+v", trend)
		}
		if trend[1].Clicks != 4 || trend[1].Impressions != 40 || trend[1].CTR != 0.1 || trend[1].Position == nil || *trend[1].Position != 3.5 {
			t.Fatalf("middle day = %+v", trend[1])
		}
		if inverted := gsc.BuildDailyTrend(nil, day(2026, 11, 3), day(2026, 11, 1)); inverted == nil || len(inverted) != 0 {
			t.Fatalf("inverted window trend = %#v, want an empty non-nil slice", inverted)
		}
	})

	t.Run("best page per query", func(t *testing.T) {
		best := gsc.BestPagePerQuery([]gsc.Row{
			row([]string{"crm api", "https://www.example.com/a"}, 1, 50, f64(9)),
			row([]string{"crm api", "https://www.example.com/b"}, 2, 80, f64(4)),
			row([]string{"crm api", "https://www.example.com/c"}, 3, 200, f64(4)),
			row([]string{"crm api", "https://www.example.com/d"}, 9, 900, nil),
			row([]string{"soc2 tool", "https://www.example.com/e"}, 0, 10, nil),
			row([]string{"sso pricing", "https://www.example.com/f"}, 1, 30, f64(12)),
		})
		if len(best) != 2 {
			t.Fatalf("best = %+v, want 2 queries (nil-only query dropped)", best)
		}
		if best[0].Query != "crm api" || best[0].Page != "https://www.example.com/c" || best[0].Position != 4 || best[0].Impressions != 200 {
			t.Fatalf("crm api best = %+v, want page c (lowest position, tie by impressions)", best[0])
		}
		if best[1].Query != "sso pricing" || best[1].Page != "https://www.example.com/f" {
			t.Fatalf("sso pricing best = %+v", best[1])
		}
	})

	t.Run("striking distance", func(t *testing.T) {
		rows := []gsc.Row{
			row([]string{"q4", "p"}, 1, 900, f64(4.9)),
			row([]string{"q5", "p"}, 1, 100, f64(5)),
			row([]string{"q12", "p"}, 1, 700, f64(12)),
			row([]string{"q20", "p"}, 1, 300, f64(20)),
			row([]string{"q21", "p"}, 1, 800, f64(20.1)),
			row([]string{"qnil", "p"}, 1, 999, nil),
		}
		got := gsc.BuildStrikingDistanceRows(rows, 0)
		if len(got) != 3 || got[0].Query != "q12" || got[1].Query != "q20" || got[2].Query != "q5" {
			t.Fatalf("striking = %+v, want q12, q20, q5", got)
		}
		if capped := gsc.BuildStrikingDistanceRows(rows, 2); len(capped) != 2 || capped[1].Query != "q20" {
			t.Fatalf("limit 2 = %+v", capped)
		}
		var many []gsc.Row
		for i := range 150 {
			many = append(many, row([]string{fmt.Sprintf("m%d", i), "p"}, 1, int64(1000-i), f64(10)))
		}
		if def := gsc.BuildStrikingDistanceRows(many, 0); len(def) != 100 || def[0].Query != "m0" {
			t.Fatalf("default limit gave %d rows, want 100", len(def))
		}
		if empty := gsc.BuildStrikingDistanceRows(nil, 0); empty == nil || len(empty) != 0 {
			t.Fatalf("empty striking = %#v, want an empty non-nil slice", empty)
		}
	})

	t.Run("click changes", func(t *testing.T) {
		cur := []gsc.Row{
			row([]string{"g1"}, 50, 500, nil), row([]string{"g2"}, 40, 500, nil), row([]string{"g3"}, 30, 500, nil),
			row([]string{"g4"}, 20, 500, nil), row([]string{"g5"}, 15, 500, nil), row([]string{"g6"}, 12, 500, nil),
			row([]string{"l1"}, 1, 500, nil), row([]string{"l2"}, 2, 500, nil), row([]string{"same"}, 5, 500, nil),
			row([]string{"new"}, 9, 500, nil),
		}
		prev := []gsc.Row{
			row([]string{"g1"}, 10, 500, nil), row([]string{"g2"}, 10, 500, nil), row([]string{"g3"}, 10, 500, nil),
			row([]string{"g4"}, 10, 500, nil), row([]string{"g5"}, 10, 500, nil), row([]string{"g6"}, 10, 500, nil),
			row([]string{"l1"}, 41, 500, nil), row([]string{"l2"}, 22, 500, nil), row([]string{"same"}, 5, 500, nil),
			row([]string{"gone"}, 8, 500, nil),
		}
		gained, lost := gsc.BuildClickChanges(cur, prev, 0)
		wantGained := []string{"g1", "g2", "g3", "g4", "new"}
		if len(gained) != 5 {
			t.Fatalf("gained = %+v, want 5", gained)
		}
		for i, k := range wantGained {
			if gained[i].Key != k {
				t.Fatalf("gained[%d] = %+v, want %s (descending)", i, gained[i], k)
			}
		}
		if gained[0].CurrentClicks != 50 || gained[0].PreviousClicks != 10 || gained[0].Delta != 40 {
			t.Fatalf("gained[0] = %+v", gained[0])
		}
		if gained[4].PreviousClicks != 0 || gained[4].Delta != 9 {
			t.Fatalf("new key below the limit must count as zero: %+v", gained[4])
		}
		wantLost := []string{"l1", "l2", "gone"}
		if len(lost) != 3 {
			t.Fatalf("lost = %+v, want 3", lost)
		}
		for i, k := range wantLost {
			if lost[i].Key != k {
				t.Fatalf("lost[%d] = %+v, want %s (ascending)", i, lost[i], k)
			}
		}
		if lost[0].Delta != -40 || lost[2].CurrentClicks != 0 || lost[2].Delta != -8 {
			t.Fatalf("lost = %+v", lost)
		}

		// The current period hit the limit with no zero-click rows, so a key
		// missing from it has an unknown count and is excluded.
		full := []gsc.Row{row([]string{"a"}, 9, 90, nil), row([]string{"b"}, 7, 70, nil)}
		prevFull := []gsc.Row{row([]string{"a"}, 3, 30, nil), row([]string{"c"}, 6, 60, nil)}
		gained, lost = gsc.BuildClickChanges(full, prevFull, 2)
		if len(gained) != 1 || gained[0].Key != "a" || len(lost) != 0 {
			t.Fatalf("truncated period: gained %+v lost %+v, want only a gained and c excluded", gained, lost)
		}
		// The same truncated period with a zero-click row proves missing keys are zero.
		withZero := []gsc.Row{row([]string{"a"}, 9, 90, nil), row([]string{"z"}, 0, 70, nil)}
		_, lost = gsc.BuildClickChanges(withZero, prevFull, 2)
		if len(lost) != 1 || lost[0].Key != "c" || lost[0].Delta != -6 {
			t.Fatalf("zero-click period: lost %+v, want c", lost)
		}
		g, l := gsc.BuildClickChanges(nil, nil, 0)
		if g == nil || l == nil || len(g) != 0 || len(l) != 0 {
			t.Fatalf("empty changes = %#v %#v, want empty non-nil slices", g, l)
		}
	})
}

func TestPreviousPeriod_FloorSkipAndClamp(t *testing.T) {
	floor := day(2025, 8, 2)
	if s, e, ok := gsc.PreviousPeriod(day(2025, 8, 2), day(2026, 11, 29), floor); ok {
		t.Fatalf("2025-08-02..2026-11-29 previous = %s..%s, want none", ymd(s), ymd(e))
	}
	start, end, ok := gsc.PreviousPeriod(day(2025, 9, 1), day(2025, 10, 31), floor)
	if !ok || start.After(end) || ymd(start) != "2025-08-02" || ymd(end) != "2025-08-31" {
		t.Fatalf("partially pre-floor previous = %s..%s %v, want 2025-08-02..2025-08-31 clamped", ymd(start), ymd(end), ok)
	}
	// The previous window ending exactly on the floor is a single clamped day.
	start, end, ok = gsc.PreviousPeriod(day(2025, 8, 3), day(2025, 9, 30), floor)
	if !ok || ymd(start) != "2025-08-02" || ymd(end) != "2025-08-02" {
		t.Fatalf("floor-day previous = %s..%s %v", ymd(start), ymd(end), ok)
	}
}
