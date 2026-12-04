package rank_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	capitalDottedI   = "\u0130"  // LATIN CAPITAL LETTER I WITH DOT ABOVE
	dotlessI         = "\u0131"  // LATIN SMALL LETTER DOTLESS I
	combiningDottedI = "i\u0307" // i + COMBINING DOT ABOVE
	istanbulTitle    = capitalDottedI + "stanbul"
	istanbulDecomp   = combiningDottedI + "stanbul"
	istanbulDotless  = dotlessI + "stanbul"
	kirmiziTurkish   = "k" + dotlessI + "rm" + dotlessI + "z" + dotlessI
)

func TestNormalizeTrackedKeyword_TurkishFoldAndMatchCase(t *testing.T) {
	t.Run("turkish capital dotted I", func(t *testing.T) {
		stored, twins, err := rank.FoldKeyword(istanbulTitle, "tr", false)
		if err != nil {
			t.Fatalf("FoldKeyword: %v", err)
		}
		if stored != "istanbul" {
			t.Fatalf("stored = %q, want %q", stored, "istanbul")
		}
		if !slices.Contains(twins, strings.ToLower(istanbulTitle)) {
			t.Fatalf("twins = %q, want to contain %q", twins, strings.ToLower(istanbulTitle))
		}
		if !slices.IsSorted(twins) {
			t.Fatalf("twins = %q, want sorted", twins)
		}
	})

	t.Run("turkish dotless fold", func(t *testing.T) {
		stored, twins, err := rank.FoldKeyword("KIRMIZI", "tr", false)
		if err != nil {
			t.Fatalf("FoldKeyword: %v", err)
		}
		if stored != kirmiziTurkish {
			t.Fatalf("stored = %q, want %q", stored, kirmiziTurkish)
		}
		if want := []string{"kirmizi", kirmiziTurkish}; !slices.Equal(twins, want) {
			t.Fatalf("twins = %q, want %q", twins, want)
		}
	})

	t.Run("match case stores verbatim trimmed and has no twins", func(t *testing.T) {
		stored, twins, err := rank.FoldKeyword("  Nodex ", "en", true)
		if err != nil {
			t.Fatalf("FoldKeyword: %v", err)
		}
		if stored != "Nodex" || twins != nil {
			t.Fatalf("got (%q, %q), want (\"Nodex\", nil)", stored, twins)
		}
	})

	t.Run("NUL sanitized", func(t *testing.T) {
		stored, _, err := rank.FoldKeyword("SEO\x00 Tool", "en", false)
		if err != nil {
			t.Fatalf("FoldKeyword: %v", err)
		}
		if stored != "seo tool" {
			t.Fatalf("stored = %q, want %q", stored, "seo tool")
		}
	})

	t.Run("length bounds", func(t *testing.T) {
		if _, _, err := rank.FoldKeyword(strings.Repeat("\u00e9", 200), "fr", false); err != nil {
			t.Fatalf("200 runes rejected: %v", err)
		}
		for name, raw := range map[string]string{
			"empty":      "",
			"whitespace": " \t\n ",
			"only NUL":   "\x00",
			"201 runes":  strings.Repeat("\u00e9", 201),
		} {
			for _, matchCase := range []bool{false, true} {
				if _, _, err := rank.FoldKeyword(raw, "en", matchCase); !errors.Is(err, domain.ErrValidation) {
					t.Errorf("%s (matchCase=%v): err = %v, want ErrValidation", name, matchCase, err)
				}
			}
		}
	})
}

func TestFoldTwins_TurkishDedupeKeys(t *testing.T) {
	set := rank.FoldTwins(istanbulDecomp, "tr")
	if _, ok := set["istanbul"]; !ok {
		t.Fatalf("foldTwins(%q, tr) = %q, want to contain %q", istanbulDecomp, keys(set), "istanbul")
	}

	got := keys(rank.FoldTwins("ISTANBUL", "tr"))
	if want := []string{"istanbul", istanbulDotless}; !slices.Equal(got, want) {
		t.Fatalf("foldTwins(ISTANBUL, tr) = %q, want %q", got, want)
	}

	// The capital dotted I folds to plain "istanbul" under every lowering.
	if got := keys(rank.FoldTwins(istanbulTitle, "tr")); !slices.Equal(got, []string{"istanbul"}) {
		t.Fatalf("foldTwins(%q, tr) = %q, want [istanbul]", istanbulTitle, got)
	}
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestValidateSERPDepth(t *testing.T) {
	for d := 10; d <= 100; d += 10 {
		if err := rank.ValidateSERPDepth(d); err != nil {
			t.Errorf("depth %d rejected: %v", d, err)
		}
	}
	for _, d := range []int{0, 5, 15, 99, 110, -10} {
		if err := rank.ValidateSERPDepth(d); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("depth %d: err = %v, want ErrValidation", d, err)
		}
	}
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestBuildCronExpr_DailyWeeklyMonthlyDay28(t *testing.T) {
	st := rank.ScheduleTime{Hour: 6, Minute: 5, Timezone: "UTC"}
	weekly := st
	weekly.Weekday = intPtr(1)
	for _, tc := range []struct {
		interval string
		st       rank.ScheduleTime
		want     string
	}{
		{rank.IntervalDaily, st, "5 6 * * *"},
		{rank.IntervalWeekly, weekly, "5 6 * * 1"},
		{rank.IntervalMonthly, st, "5 6 28 * *"},
		{rank.IntervalMonthly, weekly, "5 6 28 * *"},
	} {
		got, err := rank.BuildCronExpr(tc.interval, tc.st)
		if err != nil {
			t.Fatalf("BuildCronExpr(%s): %v", tc.interval, err)
		}
		if got != tc.want {
			t.Fatalf("BuildCronExpr(%s) = %q, want %q", tc.interval, got, tc.want)
		}
		if err := jobs.ValidateCronExpr(got); err != nil {
			t.Fatalf("ValidateCronExpr(%q): %v", got, err)
		}
	}

	for _, tc := range []struct {
		interval string
		st       rank.ScheduleTime
	}{
		{rank.IntervalManual, st},
		{rank.IntervalWeekly, st},
		{"hourly", st},
		{rank.IntervalDaily, rank.ScheduleTime{Hour: 24}},
	} {
		if _, err := rank.BuildCronExpr(tc.interval, tc.st); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("BuildCronExpr(%s, %+v): err = %v, want ErrValidation", tc.interval, tc.st, err)
		}
	}
}

func TestValidateScheduleTime(t *testing.T) {
	ok := rank.ScheduleTime{Weekday: intPtr(1), Hour: 6, Minute: 0, Timezone: "Europe/Berlin"}
	for _, tc := range []struct {
		name     string
		interval string
		st       *rank.ScheduleTime
	}{
		{"weekly nil", rank.IntervalWeekly, nil},
		{"manual nil", rank.IntervalManual, nil},
		{"weekly full", rank.IntervalWeekly, &ok},
		{"daily without weekday", rank.IntervalDaily, &rank.ScheduleTime{Hour: 23, Minute: 59, Timezone: "UTC"}},
		{"monthly empty timezone", rank.IntervalMonthly, &rank.ScheduleTime{Hour: 0, Minute: 0}},
		{"weekday 0", rank.IntervalWeekly, &rank.ScheduleTime{Weekday: intPtr(0), Timezone: "America/New_York"}},
	} {
		if err := rank.ValidateScheduleTime(tc.interval, tc.st); err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
		}
	}

	for _, tc := range []struct {
		name     string
		interval string
		st       *rank.ScheduleTime
	}{
		{"any time on manual", rank.IntervalManual, &rank.ScheduleTime{Hour: 6, Timezone: "UTC"}},
		{"weekly without weekday", rank.IntervalWeekly, &rank.ScheduleTime{Hour: 6, Timezone: "UTC"}},
		{"weekday 7", rank.IntervalWeekly, &rank.ScheduleTime{Weekday: intPtr(7), Hour: 6, Timezone: "UTC"}},
		{"weekday -1", rank.IntervalWeekly, &rank.ScheduleTime{Weekday: intPtr(-1), Hour: 6, Timezone: "UTC"}},
		{"hour 24", rank.IntervalDaily, &rank.ScheduleTime{Hour: 24, Timezone: "UTC"}},
		{"minute 60", rank.IntervalDaily, &rank.ScheduleTime{Minute: 60, Timezone: "UTC"}},
		{"negative minute", rank.IntervalDaily, &rank.ScheduleTime{Minute: -1, Timezone: "UTC"}},
		{"unknown timezone", rank.IntervalDaily, &rank.ScheduleTime{Hour: 6, Timezone: "Mars/Base"}},
		{"Local timezone", rank.IntervalDaily, &rank.ScheduleTime{Hour: 6, Timezone: "Local"}},
		{"padded timezone", rank.IntervalDaily, &rank.ScheduleTime{Hour: 6, Timezone: " UTC "}},
		{"padded Local timezone", rank.IntervalDaily, &rank.ScheduleTime{Hour: 6, Timezone: " Local"}},
		{"unknown interval", "hourly", nil},
	} {
		if err := rank.ValidateScheduleTime(tc.interval, tc.st); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("%s: err = %v, want ErrValidation", tc.name, err)
		}
	}
}

func TestRandomScheduleTime_WindowAndUTC(t *testing.T) {
	high := rank.RandomScheduleTime(func(n int) int { return n - 1 })
	if high.Hour != 9 || high.Minute != 59 || high.Timezone != "UTC" {
		t.Fatalf("n-1 stub = %+v, want {9, 59, UTC}", high)
	}
	if high.Weekday == nil || *high.Weekday != 6 {
		t.Fatalf("n-1 stub weekday = %v, want 6", high.Weekday)
	}

	low := rank.RandomScheduleTime(func(int) int { return 0 })
	if low.Hour != 4 || low.Minute != 0 || low.Timezone != "UTC" {
		t.Fatalf("0 stub = %+v, want {4, 0, UTC}", low)
	}
	if low.Weekday == nil || *low.Weekday != 0 {
		t.Fatalf("0 stub weekday = %v, want 0", low.Weekday)
	}

	for _, interval := range []string{rank.IntervalDaily, rank.IntervalWeekly, rank.IntervalMonthly} {
		for _, st := range []rank.ScheduleTime{high, low} {
			if err := rank.ValidateScheduleTime(interval, &st); err != nil {
				t.Fatalf("random time %+v invalid for %s: %v", st, interval, err)
			}
		}
	}
}

func TestResolveConfigMarket_MultiLanguage(t *testing.T) {
	project := projects.Project{DefaultCountry: "US", LocationCode: 2840, DefaultLanguage: "en"}

	type want struct {
		country  string
		location int
		language string
	}
	for _, tc := range []struct {
		name     string
		country  *string
		location *int
		language *string
		want     want
	}{
		{"en in DE", strPtr("DE"), nil, strPtr("en"), want{"DE", 2276, "en"}},
		{"UK alias", strPtr("UK"), nil, nil, want{"GB", 2826, "en"}},
		{"country default language", strPtr("DE"), nil, nil, want{"DE", 2276, "de"}},
		{"country with matching location", strPtr("de"), intPtr(2276), strPtr("en"), want{"DE", 2276, "en"}},
		{"location only", nil, intPtr(2276), nil, want{"DE", 2276, "de"}},
		{"empty request uses project defaults", nil, nil, nil, want{"US", 2840, "en"}},
		{"language only", nil, nil, strPtr("es"), want{"US", 2840, "es"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc, loc, lang, err := rank.ResolveConfigMarket(project, tc.country, tc.location, tc.language)
			if err != nil {
				t.Fatalf("ResolveConfigMarket: %v", err)
			}
			if got := (want{cc, loc, lang}); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		country  *string
		location *int
		language *string
	}{
		{"country conflicts with location", strPtr("DE"), intPtr(2840), nil},
		{"unsupported language", strPtr("DE"), nil, strPtr("xx")},
		{"unsupported language without country", nil, nil, strPtr("xx")},
		{"unknown country", strPtr("ZZ"), nil, nil},
		{"unknown location", nil, intPtr(999999), nil},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			if _, _, _, err := rank.ResolveConfigMarket(project, tc.country, tc.location, tc.language); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("err = %v, want ErrValidation", err)
			}
		})
	}
}
