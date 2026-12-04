package keywords_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/keywords"
)

func TestCachedMetricLookupKeys_NormalizeDedupeAndDropUnmatchable(t *testing.T) {
	max255 := strings.Repeat("k", 255)
	over255 := strings.Repeat("k", 256)

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil", in: nil, want: []string{}},
		{name: "trim lower dedupe first-seen order", in: []string{" SEO Tool ", "crm", "seo tool", "CRM\t"}, want: []string{"seo tool", "crm"}},
		// The writers store ToLower(TrimSpace(SanitizeNUL(raw))), so NUL bytes are stripped before the trim.
		{name: "blank dropped and NUL stripped like the writer", in: []string{"", "   ", "\x00", "seo\x00tool", "\x00SEO tool", "seo tool", "ok"}, want: []string{"seotool", "seo tool", "ok"}},
		{name: "255 runes kept, 256 dropped", in: []string{over255, max255}, want: []string{max255}},
		// m17: keyword_metrics keys use strings.ToLower with no tr twin folding, so a tr-folded dotless form stays a
		// distinct key (an accepted $0 miss) instead of collapsing onto "istanbul".
		{name: "strings.ToLower folding without tr twins", in: []string{"ISTANBUL", "ıstanbul", "İstanbul"}, want: []string{"istanbul", "ıstanbul"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keywords.CachedMetricLookupKeys(tc.in)
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("CachedMetricLookupKeys(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}
