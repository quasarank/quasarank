package gsc

import (
	"fmt"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
)

// Date range presets (Spec 4.2). PresetCustom marks an explicit start/end window.
const (
	PresetLast7Days    = "last_7_days"
	PresetLast28Days   = "last_28_days"
	PresetLast3Months  = "last_3_months"
	PresetLast6Months  = "last_6_months"
	PresetLast12Months = "last_12_months"
	PresetLast16Months = "last_16_months"
	PresetCustom       = "custom"
	// DefaultDatePreset applies when a request names neither a preset nor dates.
	DefaultDatePreset = PresetLast28Days
)

// dateLayout is the YYYY-MM-DD wire format of every date.
const dateLayout = time.DateOnly

// DateWindow is an inclusive UTC calendar-day window. Floor is the oldest day
// Search Console still serves; StartDate is never before it.
type DateWindow struct {
	StartDate time.Time
	EndDate   time.Time
	Floor     time.Time
	Preset    string
}

// utcDay truncates t to midnight of its UTC calendar day.
func utcDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// SubtractUTCMonths moves t back by months calendar months in UTC, clamping the
// day of month to the target month's length (2026-03-31 minus 1 is 2026-02-28).
// The UTC time of day is kept.
func SubtractUTCMonths(t time.Time, months int) time.Time {
	u := t.UTC()
	y, m, d := u.Date()
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, -months, 0)
	lastDay := first.AddDate(0, 1, -1).Day()
	if d > lastDay {
		d = lastDay
	}
	return time.Date(first.Year(), first.Month(), d, u.Hour(), u.Minute(), u.Second(), u.Nanosecond(), time.UTC)
}

// validPreset reports whether preset names a supported date range.
func validPreset(preset string) bool {
	switch preset {
	case PresetLast7Days, PresetLast28Days, PresetLast3Months, PresetLast6Months, PresetLast12Months, PresetLast16Months:
		return true
	default:
		return false
	}
}

// parseDate parses a strict YYYY-MM-DD date.
func parseDate(field, value string) (time.Time, error) {
	t, err := time.Parse(dateLayout, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s must be YYYY-MM-DD", domain.ErrValidation, field)
	}
	return t, nil
}

// checkExplicitDates validates an explicit start/end pair without a clock:
// both or neither, strict YYYY-MM-DD, and start <= end.
func checkExplicitDates(startDate, endDate string) (time.Time, time.Time, error) {
	if (startDate == "") != (endDate == "") {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: start_date and end_date must be given together", domain.ErrValidation)
	}
	start, err := parseDate("start_date", startDate)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, err := parseDate("end_date", endDate)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if start.After(end) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: start_date must not be after end_date", domain.ErrValidation)
	}
	return start, end, nil
}

// ResolveDateRange resolves a preset or an explicit start/end pair against the
// UTC calendar day of todayUTC (Spec 4.2). Presets end DataLagDays before today;
// explicit dates take precedence over a preset; an empty preset without dates
// means DefaultDatePreset. Both forms clamp the start to the 16-month floor.
// Half ranges, malformed dates, start > end, end before the floor and unknown
// presets return domain.ErrValidation.
func ResolveDateRange(todayUTC time.Time, preset, startDate, endDate string) (DateWindow, error) {
	today := utcDay(todayUTC)
	floor := SubtractUTCMonths(today, MaxHistoryMonths)

	if startDate != "" || endDate != "" {
		start, end, err := checkExplicitDates(startDate, endDate)
		if err != nil {
			return DateWindow{}, err
		}
		if end.Before(floor) {
			return DateWindow{}, fmt.Errorf("%w: end_date must not be before %s (Search Console keeps %d months)",
				domain.ErrValidation, floor.Format(dateLayout), MaxHistoryMonths)
		}
		if start.Before(floor) {
			start = floor
		}
		return DateWindow{StartDate: start, EndDate: end, Floor: floor, Preset: PresetCustom}, nil
	}

	if preset == "" {
		preset = DefaultDatePreset
	}
	end := today.AddDate(0, 0, -DataLagDays)
	var start time.Time
	switch preset {
	case PresetLast7Days:
		start = end.AddDate(0, 0, -6)
	case PresetLast28Days:
		start = end.AddDate(0, 0, -27)
	case PresetLast3Months:
		start = SubtractUTCMonths(end, 3)
	case PresetLast6Months:
		start = SubtractUTCMonths(end, 6)
	case PresetLast12Months:
		start = SubtractUTCMonths(end, 12)
	case PresetLast16Months:
		start = SubtractUTCMonths(end, 16)
	default:
		return DateWindow{}, fmt.Errorf("%w: unknown date_range %q", domain.ErrValidation, preset)
	}
	if start.Before(floor) {
		start = floor
	}
	return DateWindow{StartDate: start, EndDate: end, Floor: floor, Preset: preset}, nil
}

// PreviousPeriod returns the equal-length UTC window that ends the day before
// startDate (Spec 4.3.2). hasPrevious is false when that window ends before
// floor; otherwise a start before floor is clamped to it, so prevStart <= prevEnd.
func PreviousPeriod(startDate, endDate, floor time.Time) (prevStart, prevEnd time.Time, hasPrevious bool) {
	start, end, fl := utcDay(startDate), utcDay(endDate), utcDay(floor)
	days := int(end.Sub(start).Hours()/24) + 1
	prevEnd = start.AddDate(0, 0, -1)
	if prevEnd.Before(fl) {
		return time.Time{}, time.Time{}, false
	}
	prevStart = prevEnd.AddDate(0, 0, -(days - 1))
	if prevStart.Before(fl) {
		prevStart = fl
	}
	return prevStart, prevEnd, true
}
