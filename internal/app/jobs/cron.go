package jobs

import (
	"fmt"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
)

const cronSearchHorizonYears = 5

type cronBitset uint64

func (b *cronBitset) set(v int) {
	*b |= 1 << uint(v)
}

func (b cronBitset) has(v int) bool {
	return (b & (1 << uint(v))) != 0
}

type parsedCron struct {
	minutes cronBitset // 0..59
	hours   cronBitset // 0..23
	dom     cronBitset // 1..31
	months  cronBitset // 1..12
	dow     cronBitset // 0..6 (Sunday=0; 7 mapped to 0)
	domWild bool
	dowWild bool
}

// ValidateCronExpr validates a standard 5-field cron expression
// (minute hour day-of-month month day-of-week), rejecting malformed fields
// and impossible calendar combinations such as Feb 30/31 or Apr/Jun/Sep/Nov 31.
func ValidateCronExpr(expr string) error {
	_, err := parseCronExpr(expr)
	return err
}

// NextCronTime computes the earliest valid local wall-clock instant strictly after
// `after` matching the 5-field cron expression in IANA timezone `tz`.
// Nonexistent DST spring-forward wall times are skipped cleanly without looping.
func NextCronTime(expr string, tz string, after time.Time) (time.Time, error) {
	spec, err := parseCronExpr(expr)
	if err != nil {
		return time.Time{}, err
	}

	tzTrimmed := strings.TrimSpace(tz)
	if tzTrimmed == "" || strings.ContainsRune(tzTrimmed, '\x00') {
		return time.Time{}, fmt.Errorf("%w: timezone must not be empty", domain.ErrValidation)
	}
	loc, err := time.LoadLocation(tzTrimmed)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid timezone %q: %v", domain.ErrValidation, tz, err)
	}

	// Advance to the next whole minute strictly after `after`.
	start := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	startYear := start.Year()
	maxYear := startYear + cronSearchHorizonYears

	for y := startYear; y <= maxYear; y++ {
		mStart := 1
		if y == startYear {
			mStart = int(start.Month())
		}
		for m := mStart; m <= 12; m++ {
			if !spec.months.has(m) {
				continue
			}

			dStart := 1
			if y == startYear && m == int(start.Month()) {
				dStart = start.Day()
			}
			maxDay := daysInMonth(y, m)
			for d := dStart; d <= maxDay; d++ {
				if !spec.matchesDay(y, m, d) {
					continue
				}

				hStart := 0
				if y == startYear && m == int(start.Month()) && d == start.Day() {
					hStart = start.Hour()
				}
				for h := hStart; h <= 23; h++ {
					if !spec.hours.has(h) {
						continue
					}

					minStart := 0
					if y == startYear && m == int(start.Month()) && d == start.Day() && h == start.Hour() {
						minStart = start.Minute()
					}
					for min := minStart; min <= 59; min++ {
						if !spec.minutes.has(min) {
							continue
						}
						cand := time.Date(y, time.Month(m), d, h, min, 0, 0, loc)
						// Verify reconstructed local wall time matches exactly so
						// nonexistent DST spring-forward wall times are skipped cleanly.
						if cand.Year() == y &&
							int(cand.Month()) == m &&
							cand.Day() == d &&
							cand.Hour() == h &&
							cand.Minute() == min &&
							cand.After(after) {
							return cand, nil
						}
					}
				}
			}
		}
	}

	return time.Time{}, fmt.Errorf("%w: cron expression %q has no matching time within %d years", domain.ErrValidation, expr, cronSearchHorizonYears)
}

func (c parsedCron) matchesDay(y, m, d int) bool {
	// Weekday is purely a Gregorian calendar property of (y, m, d); use UTC noon
	// so midnight DST transitions never perturb the weekday calculation.
	dow := int(time.Date(y, time.Month(m), d, 12, 0, 0, 0, time.UTC).Weekday())
	domMatch := c.dom.has(d)
	dowMatch := c.dow.has(dow)

	if c.domWild && c.dowWild {
		return true
	}
	if c.domWild {
		return dowMatch
	}
	if c.dowWild {
		return domMatch
	}
	// Standard Vixie cron semantics: when both dom and dow are restricted, match either.
	return domMatch || dowMatch
}

func parseCronExpr(expr string) (parsedCron, error) {
	if strings.ContainsRune(expr, '\x00') {
		return parsedCron{}, fmt.Errorf("%w: cron expression must not contain NUL bytes", domain.ErrValidation)
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return parsedCron{}, fmt.Errorf("%w: cron expression must have exactly 5 fields, got %d", domain.ErrValidation, len(fields))
	}

	minutes, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return parsedCron{}, fmt.Errorf("%w: invalid minute field %q: %v", domain.ErrValidation, fields[0], err)
	}
	hours, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return parsedCron{}, fmt.Errorf("%w: invalid hour field %q: %v", domain.ErrValidation, fields[1], err)
	}
	dom, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return parsedCron{}, fmt.Errorf("%w: invalid day-of-month field %q: %v", domain.ErrValidation, fields[2], err)
	}
	months, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return parsedCron{}, fmt.Errorf("%w: invalid month field %q: %v", domain.ErrValidation, fields[3], err)
	}
	dow, err := parseCronField(fields[4], 0, 7, true)
	if err != nil {
		return parsedCron{}, fmt.Errorf("%w: invalid day-of-week field %q: %v", domain.ErrValidation, fields[4], err)
	}

	spec := parsedCron{
		minutes: minutes,
		hours:   hours,
		dom:     dom,
		months:  months,
		dow:     dow,
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
	}

	if !hasValidCalendarDate(spec.months, spec.dom) {
		return parsedCron{}, fmt.Errorf("%w: cron expression %q specifies an impossible month/day combination", domain.ErrValidation, expr)
	}

	return spec, nil
}

func parseCronField(field string, minVal, maxVal int, mapSevenToZero bool) (cronBitset, error) {
	if field == "" {
		return 0, fmt.Errorf("empty field")
	}

	var bits cronBitset
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return 0, fmt.Errorf("empty list entry")
		}

		rangePart := part
		step := 1
		hasStep := false
		if strings.Contains(part, "/") {
			slashParts := strings.Split(part, "/")
			if len(slashParts) != 2 || slashParts[0] == "" || slashParts[1] == "" {
				return 0, fmt.Errorf("malformed step %q", part)
			}
			rangePart = slashParts[0]
			parsedStep, err := parseCronUint(slashParts[1])
			if err != nil || parsedStep <= 0 {
				return 0, fmt.Errorf("step must be a positive integer in %q", part)
			}
			step = parsedStep
			hasStep = true
		}

		var start, end int
		switch {
		case rangePart == "*":
			start = minVal
			end = maxVal
			if mapSevenToZero {
				// Wildcard * covers 0..6 (Sunday..Saturday).
				end = 6
			}
		case strings.Contains(rangePart, "-"):
			dashParts := strings.Split(rangePart, "-")
			if len(dashParts) != 2 || dashParts[0] == "" || dashParts[1] == "" {
				return 0, fmt.Errorf("malformed range %q", rangePart)
			}
			var err error
			start, err = parseCronUint(dashParts[0])
			if err != nil {
				return 0, fmt.Errorf("invalid range start %q", dashParts[0])
			}
			end, err = parseCronUint(dashParts[1])
			if err != nil {
				return 0, fmt.Errorf("invalid range end %q", dashParts[1])
			}
			if start < minVal || start > maxVal || end < minVal || end > maxVal {
				return 0, fmt.Errorf("range %d-%d out of bounds [%d,%d]", start, end, minVal, maxVal)
			}
			if start > end {
				return 0, fmt.Errorf("range start %d exceeds end %d", start, end)
			}
		default:
			v, err := parseCronUint(rangePart)
			if err != nil {
				return 0, fmt.Errorf("invalid number %q", rangePart)
			}
			if v < minVal || v > maxVal {
				return 0, fmt.Errorf("value %d out of bounds [%d,%d]", v, minVal, maxVal)
			}
			start = v
			if hasStep {
				end = maxVal
				if mapSevenToZero && start <= 6 {
					end = 6
				}
			} else {
				end = v
			}
		}

		for v := start; v <= end; v += step {
			bit := v
			if mapSevenToZero && bit == 7 {
				bit = 0
			}
			bits.set(bit)
		}
	}

	if bits == 0 {
		return 0, fmt.Errorf("field selects no values")
	}
	return bits, nil
}

func parseCronUint(s string) (int, error) {
	if s == "" || len(s) > 4 {
		return 0, fmt.Errorf("invalid integer %q", s)
	}
	val := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("non-digit in %q", s)
		}
		val = val*10 + int(c-'0')
	}
	return val, nil
}

func hasValidCalendarDate(months, dom cronBitset) bool {
	for m := 1; m <= 12; m++ {
		if !months.has(m) {
			continue
		}
		maxDay := maxDaysForMonth(m)
		for d := 1; d <= maxDay; d++ {
			if dom.has(d) {
				return true
			}
		}
	}
	return false
}

func maxDaysForMonth(m int) int {
	switch m {
	case 2:
		return 29
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}

func daysInMonth(year, month int) int {
	return time.Date(year, time.Month(month+1), 0, 12, 0, 0, 0, time.UTC).Day()
}
