package ga4

import (
	"fmt"
	"time"

	// Static builds may ship without system zoneinfo; property time zones must
	// still resolve.
	_ "time/tzdata"

	"github.com/quasarank/quasarank/internal/domain"
)

// Report warnings carried in a GA4 report's warnings[] (Spec 3.2).
const (
	// WarnEndDateClamped: the requested end_date was after the property's last
	// complete day and was clamped onto it.
	WarnEndDateClamped = "end_date_clamped"
	// WarnComparisonIncomplete: the current or previous period of a comparison
	// hit the fetch cap, so the key union may be partial.
	WarnComparisonIncomplete = "comparison_incomplete"
	// WarnTrendTruncated: the overview trend series hit its row cap.
	WarnTrendTruncated = "trend_truncated"
)

// defaultRangeDays is the length of the default range: 28 complete days.
const defaultRangeDays = 28

// DateRange is an inclusive range of YYYY-MM-DD dates in the property's calendar.
type DateRange struct {
	StartDate string `json:"start_date"`
	EndDate   string `json:"end_date"`
}

// ResolveGA4DateRange resolves a report's date range in the property's time zone
// (Spec 3.2). The last complete day is the calendar date of now in propertyTZ
// minus one day. With both dates omitted the range is the 28 complete days
// ending on it. Both dates must be given together as valid YYYY-MM-DD with
// start <= end; an end after the last complete day is clamped onto it with
// WarnEndDateClamped, and a start after the clamped end is rejected. An empty
// propertyTZ is UTC, matching the bind-time fallback; "Local" and unknown zones
// are rejected. Every rejection wraps domain.ErrValidation.
func ResolveGA4DateRange(now time.Time, propertyTZ, startDate, endDate string) (DateRange, []string, error) {
	if propertyTZ == "Local" {
		return DateRange{}, nil, fmt.Errorf("%w: unknown property time zone %q", domain.ErrValidation, propertyTZ)
	}
	loc, err := time.LoadLocation(propertyTZ)
	if err != nil {
		return DateRange{}, nil, fmt.Errorf("%w: unknown property time zone %q", domain.ErrValidation, propertyTZ)
	}
	y, m, d := now.In(loc).Date()
	lastComplete := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)

	if startDate == "" && endDate == "" {
		return DateRange{
			StartDate: formatDay(lastComplete.AddDate(0, 0, -(defaultRangeDays - 1))),
			EndDate:   formatDay(lastComplete),
		}, nil, nil
	}
	if startDate == "" || endDate == "" {
		return DateRange{}, nil, fmt.Errorf("%w: start_date and end_date must be given together", domain.ErrValidation)
	}
	start, err := parseDay(startDate)
	if err != nil {
		return DateRange{}, nil, fmt.Errorf("%w: start_date must be YYYY-MM-DD", domain.ErrValidation)
	}
	end, err := parseDay(endDate)
	if err != nil {
		return DateRange{}, nil, fmt.Errorf("%w: end_date must be YYYY-MM-DD", domain.ErrValidation)
	}
	if start.After(end) {
		return DateRange{}, nil, fmt.Errorf("%w: start_date must not be after end_date", domain.ErrValidation)
	}
	var warnings []string
	if end.After(lastComplete) {
		end = lastComplete
		warnings = append(warnings, WarnEndDateClamped)
	}
	if start.After(end) {
		return DateRange{}, nil, fmt.Errorf("%w: start_date is after the property's last complete day %s", domain.ErrValidation, formatDay(lastComplete))
	}
	return DateRange{StartDate: formatDay(start), EndDate: formatDay(end)}, warnings, nil
}

// PreviousPeriod returns the window of equal length that ends the day before
// r starts. r must hold valid dates, as ResolveGA4DateRange returns them; an
// invalid r gives the zero DateRange.
func PreviousPeriod(r DateRange) DateRange {
	start, err := parseDay(r.StartDate)
	if err != nil {
		return DateRange{}
	}
	end, err := parseDay(r.EndDate)
	if err != nil || start.After(end) {
		return DateRange{}
	}
	prevEnd := start.AddDate(0, 0, -1)
	prevStart := prevEnd.Add(start.Sub(end))
	return DateRange{StartDate: formatDay(prevStart), EndDate: formatDay(prevEnd)}
}

// parseDay parses a strict YYYY-MM-DD date as UTC midnight, so day arithmetic
// never crosses a DST transition.
func parseDay(s string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, err
	}
	if t.Format(time.DateOnly) != s {
		return time.Time{}, fmt.Errorf("non-canonical date %q", s)
	}
	return t, nil
}

func formatDay(t time.Time) string { return t.Format(time.DateOnly) }
