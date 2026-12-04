package gsc_test

import (
	"errors"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/domain"
)

func day(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func ymd(t time.Time) string { return t.Format(time.DateOnly) }

func TestResolveDateRange_PresetsFloorAndHalfRanges(t *testing.T) {
	today := day(2026, 12, 2)
	if gsc.DataLagDays != 3 || gsc.MaxHistoryMonths != 16 {
		t.Fatalf("DataLagDays/MaxHistoryMonths = %d/%d, want 3/16", gsc.DataLagDays, gsc.MaxHistoryMonths)
	}

	t.Run("SubtractUTCMonths clamps the day of month", func(t *testing.T) {
		cases := []struct {
			in     time.Time
			months int
			want   string
		}{
			{day(2026, 3, 31), 1, "2026-02-28"},
			{day(2024, 3, 31), 1, "2024-02-29"},
			{day(2026, 1, 15), 2, "2025-11-15"},
			{day(2026, 12, 2), 16, "2025-08-02"},
			{day(2026, 11, 29), 16, "2025-07-29"},
			{time.Date(2026, 5, 31, 13, 0, 0, 0, time.FixedZone("x", 3*3600)), 3, "2026-02-28"},
		}
		for _, c := range cases {
			got := gsc.SubtractUTCMonths(c.in, c.months)
			if ymd(got) != c.want || got.Location() != time.UTC {
				t.Errorf("SubtractUTCMonths(%s, %d) = %v, want %s UTC", c.in, c.months, got, c.want)
			}
		}
	})

	t.Run("presets end three days before today and clamp to the floor", func(t *testing.T) {
		cases := []struct {
			preset, wantPreset, start, end string
		}{
			{"last_28_days", "last_28_days", "2026-11-02", "2026-11-29"},
			{"", "last_28_days", "2026-11-02", "2026-11-29"},
			{"last_7_days", "last_7_days", "2026-11-23", "2026-11-29"},
			{"last_3_months", "last_3_months", "2026-08-29", "2026-11-29"},
			{"last_6_months", "last_6_months", "2026-05-29", "2026-11-29"},
			{"last_12_months", "last_12_months", "2025-11-29", "2026-11-29"},
			{"last_16_months", "last_16_months", "2025-08-02", "2026-11-29"},
		}
		for _, c := range cases {
			w, err := gsc.ResolveDateRange(today, c.preset, "", "")
			if err != nil {
				t.Fatalf("preset %q: %v", c.preset, err)
			}
			if ymd(w.StartDate) != c.start || ymd(w.EndDate) != c.end || w.Preset != c.wantPreset {
				t.Errorf("preset %q = %s..%s (%s), want %s..%s (%s)", c.preset, ymd(w.StartDate), ymd(w.EndDate), w.Preset, c.start, c.end, c.wantPreset)
			}
			if ymd(w.Floor) != "2025-08-02" {
				t.Errorf("preset %q floor = %s, want 2025-08-02", c.preset, ymd(w.Floor))
			}
		}
	})

	t.Run("today is taken as a UTC calendar day", func(t *testing.T) {
		// 22:00 at UTC-5 on Dec 1 is already Dec 2 in UTC.
		w, err := gsc.ResolveDateRange(time.Date(2026, 12, 1, 22, 0, 0, 0, time.FixedZone("x", -5*3600)), "last_7_days", "", "")
		if err != nil || ymd(w.EndDate) != "2026-11-29" || w.EndDate.Location() != time.UTC {
			t.Fatalf("window = %+v, %v; want end 2026-11-29 UTC", w, err)
		}
	})

	t.Run("explicit ranges", func(t *testing.T) {
		w, err := gsc.ResolveDateRange(today, "", "2026-10-01", "2026-10-31")
		if err != nil || ymd(w.StartDate) != "2026-10-01" || ymd(w.EndDate) != "2026-10-31" || w.Preset != gsc.PresetCustom {
			t.Fatalf("explicit window = %+v, %v", w, err)
		}
		w, err = gsc.ResolveDateRange(today, "", "2025-01-01", "2025-09-30")
		if err != nil || ymd(w.StartDate) != "2025-08-02" || ymd(w.EndDate) != "2025-09-30" {
			t.Fatalf("pre-floor start not clamped: %+v, %v", w, err)
		}
		w, err = gsc.ResolveDateRange(today, "last_7_days", "2026-10-01", "2026-10-31")
		if err != nil || ymd(w.StartDate) != "2026-10-01" || w.Preset != gsc.PresetCustom {
			t.Fatalf("explicit dates must win over a preset: %+v, %v", w, err)
		}
	})

	t.Run("invalid ranges are validation errors", func(t *testing.T) {
		cases := []struct{ name, preset, start, end string }{
			{"start only", "", "2026-11-01", ""},
			{"end only", "", "", "2026-11-01"},
			{"start after end", "", "2026-11-10", "2026-11-01"},
			{"end before floor", "", "2025-01-01", "2025-08-01"},
			{"slashed date", "", "2026/11/01", "2026-11-20"},
			{"bad end format", "", "2026-11-01", "20261120"},
			{"unknown preset", "last_2_days", "", ""},
		}
		for _, c := range cases {
			if _, err := gsc.ResolveDateRange(today, c.preset, c.start, c.end); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("%s: error = %v, want ErrValidation", c.name, err)
			}
		}
	})
}

func TestPreviousPeriod_EqualLengthWindowBoundedByFloor(t *testing.T) {
	floor := day(2025, 8, 2)
	start, end, ok := gsc.PreviousPeriod(day(2026, 11, 2), day(2026, 11, 29), floor)
	if !ok || ymd(start) != "2026-10-05" || ymd(end) != "2026-11-01" {
		t.Fatalf("previous = %s..%s %v, want 2026-10-05..2026-11-01 true", ymd(start), ymd(end), ok)
	}
	if _, _, ok := gsc.PreviousPeriod(floor, day(2026, 11, 29), floor); ok {
		t.Fatal("a window starting at the floor must have no previous period")
	}
	start, end, ok = gsc.PreviousPeriod(day(2025, 9, 1), day(2025, 10, 31), floor)
	if !ok || ymd(start) != "2025-08-02" || ymd(end) != "2025-08-31" || start.After(end) {
		t.Fatalf("partially pre-floor previous = %s..%s %v, want 2025-08-02..2025-08-31 true", ymd(start), ymd(end), ok)
	}
}
