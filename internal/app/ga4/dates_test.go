package ga4_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func TestResolveGA4DateRange_DefaultsClampAndValidation(t *testing.T) {
	if ga4.WarnEndDateClamped != "end_date_clamped" ||
		ga4.WarnComparisonIncomplete != "comparison_incomplete" ||
		ga4.WarnTrendTruncated != "trend_truncated" {
		t.Fatalf("warning constants = %q/%q/%q", ga4.WarnEndDateClamped, ga4.WarnComparisonIncomplete, ga4.WarnTrendTruncated)
	}
	clock := fakeclock.New(time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC))
	const tz = "America/New_York"

	t.Run("default is the last 28 complete property days", func(t *testing.T) {
		got, warnings, err := ga4.ResolveGA4DateRange(clock.Now(), tz, "", "")
		if err != nil {
			t.Fatalf("ResolveGA4DateRange: %v", err)
		}
		want := ga4.DateRange{StartDate: "2026-11-04", EndDate: "2026-12-01"}
		if got != want || len(warnings) != 0 {
			t.Fatalf("got %+v %v, want %+v and no warnings", got, warnings, want)
		}
	})

	t.Run("end after the last complete day is clamped with a warning", func(t *testing.T) {
		got, warnings, err := ga4.ResolveGA4DateRange(clock.Now(), tz, "2026-11-20", "2026-12-05")
		if err != nil {
			t.Fatalf("ResolveGA4DateRange: %v", err)
		}
		want := ga4.DateRange{StartDate: "2026-11-20", EndDate: "2026-12-01"}
		if got != want || !slices.Equal(warnings, []string{"end_date_clamped"}) {
			t.Fatalf("got %+v %v, want %+v [end_date_clamped]", got, warnings, want)
		}
	})

	t.Run("explicit in-range dates pass through unchanged", func(t *testing.T) {
		got, warnings, err := ga4.ResolveGA4DateRange(clock.Now(), tz, "2026-12-01", "2026-12-01")
		if err != nil {
			t.Fatalf("ResolveGA4DateRange: %v", err)
		}
		if want := (ga4.DateRange{StartDate: "2026-12-01", EndDate: "2026-12-01"}); got != want || len(warnings) != 0 {
			t.Fatalf("got %+v %v, want %+v and no warnings", got, warnings, want)
		}
	})

	invalid := []struct {
		name, tz, start, end string
	}{
		{"start only", tz, "2026-11-01", ""},
		{"end only", tz, "", "2026-11-30"},
		{"invalid month", tz, "2026-13-01", "2026-11-30"},
		{"invalid end", tz, "2026-11-01", "2026-11-31"},
		{"not a date", tz, "yesterday", "2026-11-30"},
		{"start after end", tz, "2026-11-20", "2026-11-10"},
		{"start after end after the clamp", tz, "2026-12-02", "2026-12-03"},
		{"unknown time zone", "Mars/Base", "", ""},
		{"server-local time zone", "Local", "", ""},
	}
	for _, c := range invalid {
		t.Run("rejects "+c.name, func(t *testing.T) {
			_, _, err := ga4.ResolveGA4DateRange(clock.Now(), c.tz, c.start, c.end)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("err = %v, want domain.ErrValidation", err)
			}
		})
	}

	t.Run("previous period is the equal-length window before start", func(t *testing.T) {
		cases := []struct{ in, want ga4.DateRange }{
			{ga4.DateRange{StartDate: "2026-11-04", EndDate: "2026-12-01"}, ga4.DateRange{StartDate: "2026-10-07", EndDate: "2026-11-03"}},
			{ga4.DateRange{StartDate: "2026-03-01", EndDate: "2026-03-01"}, ga4.DateRange{StartDate: "2026-02-28", EndDate: "2026-02-28"}},
			{ga4.DateRange{StartDate: "2026-03-01", EndDate: "2026-03-31"}, ga4.DateRange{StartDate: "2026-01-29", EndDate: "2026-02-28"}},
		}
		for _, c := range cases {
			if got := ga4.PreviousPeriod(c.in); got != c.want {
				t.Errorf("PreviousPeriod(%+v) = %+v, want %+v", c.in, got, c.want)
			}
		}
	})
}

// Review Focus 2: lastCompleteDay follows the property's calendar (UTC+14,
// UTC-11, and the US DST start day), never the server's, and the default range
// stays 28 calendar days.
func TestResolveGA4DateRange_PropertyTimeZoneEdges(t *testing.T) {
	clock := fakeclock.New(time.Date(2026, 3, 8, 10, 30, 0, 0, time.UTC))
	cases := []struct {
		tz, lastCompleteDay, defaultStart string
	}{
		{"Pacific/Kiritimati", "2026-03-08", "2026-02-09"},
		{"Pacific/Pago_Pago", "2026-03-06", "2026-02-07"},
		{"America/Los_Angeles", "2026-03-07", "2026-02-08"},
		{"UTC", "2026-03-07", "2026-02-08"},
	}
	for _, c := range cases {
		t.Run(c.tz, func(t *testing.T) {
			got, warnings, err := ga4.ResolveGA4DateRange(clock.Now(), c.tz, "", "")
			if err != nil {
				t.Fatalf("ResolveGA4DateRange: %v", err)
			}
			want := ga4.DateRange{StartDate: c.defaultStart, EndDate: c.lastCompleteDay}
			if got != want || len(warnings) != 0 {
				t.Fatalf("default = %+v %v, want %+v and no warnings", got, warnings, want)
			}
			if n := inclusiveDays(t, got); n != 28 {
				t.Fatalf("default range spans %d days, want 28", n)
			}

			// The last complete day is the clamp boundary: it is kept, and the
			// day after it is clamped back onto it.
			kept, warnings, err := ga4.ResolveGA4DateRange(clock.Now(), c.tz, c.lastCompleteDay, c.lastCompleteDay)
			if err != nil || kept.EndDate != c.lastCompleteDay || len(warnings) != 0 {
				t.Fatalf("end = lastCompleteDay: got %+v %v %v", kept, warnings, err)
			}
			next := addDays(t, c.lastCompleteDay, 1)
			clamped, warnings, err := ga4.ResolveGA4DateRange(clock.Now(), c.tz, c.defaultStart, next)
			if err != nil || clamped.EndDate != c.lastCompleteDay || !slices.Equal(warnings, []string{ga4.WarnEndDateClamped}) {
				t.Fatalf("end = lastCompleteDay+1: got %+v %v %v", clamped, warnings, err)
			}
		})
	}
}

func parseDay(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return d
}

func addDays(t *testing.T, s string, n int) string {
	t.Helper()
	return parseDay(t, s).AddDate(0, 0, n).Format(time.DateOnly)
}

func inclusiveDays(t *testing.T, r ga4.DateRange) int {
	t.Helper()
	return int(parseDay(t, r.EndDate).Sub(parseDay(t, r.StartDate)).Hours()/24) + 1
}
