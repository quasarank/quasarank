package rank

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// FoldKeyword normalizes a tracked keyword (Spec 3.1.3). It strips NUL bytes and
// surrounding whitespace and requires 1..MaxTrackedKeywordRunes runes in the stored
// value. Without matchCase the stored value is the locale-aware lowercase for
// languageCode, and twins is the sorted foldTwins dedupe key set. With matchCase the
// keyword is stored verbatim and twins is nil.
func FoldKeyword(raw, languageCode string, matchCase bool) (stored string, twins []string, err error) {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
	if trimmed == "" {
		return "", nil, fmt.Errorf("%w: keyword must not be empty", domain.ErrValidation)
	}
	stored = trimmed
	if !matchCase {
		stored = cases.Lower(language.Make(languageCode)).String(trimmed)
	}
	if n := utf8.RuneCountInString(stored); n > MaxTrackedKeywordRunes {
		return "", nil, fmt.Errorf("%w: keyword must be at most %d characters, got %d", domain.ErrValidation, MaxTrackedKeywordRunes, n)
	}
	if matchCase {
		return stored, nil, nil
	}
	set := foldTwins(trimmed, languageCode)
	twins = make([]string, 0, len(set))
	for k := range set {
		twins = append(twins, k)
	}
	slices.Sort(twins)
	return stored, twins, nil
}

// combiningDottedI is "i" followed by U+0307 COMBINING DOT ABOVE, the non-Turkish
// full lowercase of U+0130.
const combiningDottedI = "i\u0307"

// foldTwins returns the dedupe key set for a case-insensitive keyword: the distinct
// locale-aware, simple (strings.ToLower) and root-locale lowercases of s, each with
// "i" + U+0307 collapsed to "i". Two keywords are twins when their sets intersect.
func foldTwins(s, lang string) map[string]struct{} {
	lowers := []string{
		cases.Lower(language.Make(lang)).String(s),
		strings.ToLower(s),
		cases.Lower(language.Und).String(s),
	}
	set := make(map[string]struct{}, len(lowers))
	for _, l := range lowers {
		set[strings.ReplaceAll(l, combiningDottedI, "i")] = struct{}{}
	}
	return set
}

// ValidateSERPDepth requires 10 <= depth <= 100 in steps of 10.
func ValidateSERPDepth(depth int) error {
	if depth < 10 || depth > 100 || depth%10 != 0 {
		return fmt.Errorf("%w: serp_depth must be 10..100 in steps of 10, got %d", domain.ErrValidation, depth)
	}
	return nil
}

// ScheduleTime is the wall-clock time of a scheduled check in Timezone (IANA).
// Weekday (0 = Sunday .. 6) is required for weekly schedules and ignored otherwise.
type ScheduleTime struct {
	Weekday  *int   `json:"weekday,omitempty"`
	Hour     int    `json:"hour"`
	Minute   int    `json:"minute"`
	Timezone string `json:"timezone"`
}

func validInterval(interval string) bool {
	switch interval {
	case IntervalManual, IntervalDaily, IntervalWeekly, IntervalMonthly:
		return true
	}
	return false
}

// ValidateScheduleTime checks a schedule time against its interval: none on manual,
// a weekday on weekly, weekday 0..6, hour 0..23, minute 0..59 and a loadable IANA
// timezone, checked verbatim because it is persisted as given. An empty timezone means
// UTC; "Local" and surrounding whitespace are rejected. A nil time is valid on
// every interval (the caller picks a random time for scheduled intervals).
func ValidateScheduleTime(interval string, st *ScheduleTime) error {
	if !validInterval(interval) {
		return fmt.Errorf("%w: schedule_interval must be one of manual, daily, weekly or monthly, got %q", domain.ErrValidation, interval)
	}
	if st == nil {
		return nil
	}
	if interval == IntervalManual {
		return fmt.Errorf("%w: schedule_time is not allowed on a manual schedule", domain.ErrValidation)
	}
	if interval == IntervalWeekly && st.Weekday == nil {
		return fmt.Errorf("%w: schedule_time.weekday is required on a weekly schedule", domain.ErrValidation)
	}
	if st.Weekday != nil && (*st.Weekday < 0 || *st.Weekday > 6) {
		return fmt.Errorf("%w: schedule_time.weekday must be 0..6, got %d", domain.ErrValidation, *st.Weekday)
	}
	if st.Hour < 0 || st.Hour > 23 {
		return fmt.Errorf("%w: schedule_time.hour must be 0..23, got %d", domain.ErrValidation, st.Hour)
	}
	if st.Minute < 0 || st.Minute > 59 {
		return fmt.Errorf("%w: schedule_time.minute must be 0..59, got %d", domain.ErrValidation, st.Minute)
	}
	tz := st.Timezone
	if tz != strings.TrimSpace(tz) || tz == "Local" {
		return fmt.Errorf("%w: schedule_time.timezone must be an IANA timezone, got %q", domain.ErrValidation, st.Timezone)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("%w: schedule_time.timezone must be an IANA timezone, got %q", domain.ErrValidation, st.Timezone)
	}
	return nil
}

// BuildCronExpr returns the 5-field cron expression for a scheduled interval: daily
// "<m> <h> * * *", weekly "<m> <h> * * <weekday>", and monthly "<m> <h> 28 * *"
// (day 28 fires in every month). Manual has no cron expression.
func BuildCronExpr(interval string, st ScheduleTime) (string, error) {
	if interval == IntervalManual {
		return "", fmt.Errorf("%w: a manual schedule has no cron expression", domain.ErrValidation)
	}
	if err := ValidateScheduleTime(interval, &st); err != nil {
		return "", err
	}
	switch interval {
	case IntervalDaily:
		return fmt.Sprintf("%d %d * * *", st.Minute, st.Hour), nil
	case IntervalWeekly:
		return fmt.Sprintf("%d %d * * %d", st.Minute, st.Hour, *st.Weekday), nil
	default: // IntervalMonthly
		return fmt.Sprintf("%d %d 28 * *", st.Minute, st.Hour), nil
	}
}

// RandomScheduleTime picks a UTC time in 04:00..09:59 and a weekday 0..6 to avoid
// herd-synchronized checks. randIntn(n) must return a value in [0, n).
func RandomScheduleTime(randIntn func(int) int) ScheduleTime {
	hour := 4 + randIntn(6)
	minute := randIntn(60)
	weekday := randIntn(7)
	return ScheduleTime{Weekday: ptr(weekday), Hour: hour, Minute: minute, Timezone: "UTC"}
}

// ResolveConfigMarket resolves a tracker's (country_code, location_code, language_code).
// A country code resolves alias-aware through projects.ResolveMarket (and must agree
// with locationCode); otherwise the location comes from keywords.ResolveMarket and the
// country from the market catalog. The language may differ from the market default
// (en in DE) but must be a supported SERP language.
func ResolveConfigMarket(project projects.Project, countryCode *string, locationCode *int, languageCode *string) (string, int, string, error) {
	var (
		country  string
		location int
		lang     string
	)
	if countryCode != nil {
		cc, loc, _, err := projects.ResolveMarket(countryCode, locationCode, nil, nil)
		if err != nil {
			return "", 0, "", err
		}
		country, location = cc, loc
		_, lang = keywords.ResolveMarket(&location, languageCode, project)
	} else {
		location, lang = keywords.ResolveMarket(locationCode, languageCode, project)
		markets := projects.AllMarkets()
		idx := slices.IndexFunc(markets, func(m projects.MarketOption) bool { return m.LocationCode == location })
		if idx < 0 {
			return "", 0, "", fmt.Errorf("%w: unsupported location_code %d", domain.ErrValidation, location)
		}
		country = markets[idx].Country
	}
	if !projects.IsSupportedLanguageCode(lang) {
		return "", 0, "", fmt.Errorf("%w: unsupported language_code %q", domain.ErrValidation, lang)
	}
	return country, location, lang, nil
}
