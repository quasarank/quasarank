package rank_test

import (
	"testing"

	"github.com/quasarank/quasarank/internal/app/rank"
)

func TestIsTerminalRunStatus(t *testing.T) {
	for status, want := range map[string]bool{
		rank.RunPending: false, rank.RunRunning: false, "": false, "queued": false,
		rank.RunCompleted: true, rank.RunPartial: true, rank.RunFailed: true, rank.RunCancelled: true,
	} {
		if got := rank.IsTerminalRunStatus(status); got != want {
			t.Errorf("IsTerminalRunStatus(%q) = %v, want %v", status, got, want)
		}
	}
}

func TestRoundCostUSD(t *testing.T) {
	perTask := 0.00165
	for _, tc := range []struct{ in, want float64 }{
		{0, 0},
		{perTask * 150, 0.2475}, // float accumulation noise is rounded away
		{0.0000004, 0},
		{0.0000006, 0.000001},
		{1.23456789, 1.234568},
	} {
		if got := rank.RoundCostUSD(tc.in); got != tc.want {
			t.Errorf("RoundCostUSD(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
