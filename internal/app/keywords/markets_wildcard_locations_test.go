package keywords_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// Compile-time check that *external.DataForSEOClient satisfies keywords.SERPLocationsFetcher.
var _ keywords.SERPLocationsFetcher = (*external.DataForSEOClient)(nil)

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

type staticSettingsProvider struct {
	settings external.RuntimeSettings
}

func (s staticSettingsProvider) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return s.settings, nil
}

type fakeLocationsFetcher struct {
	calls atomic.Int32
	fn    func(ctx context.Context, isoCountry string) ([]external.SERPLocationRow, error)
}

func (f *fakeLocationsFetcher) FetchSERPLocations(ctx context.Context, isoCountry string) ([]external.SERPLocationRow, error) {
	f.calls.Add(1)
	return f.fn(ctx, isoCountry)
}

// matchSQLLike evaluates standard SQL LIKE with '\' as the escape character
// ('%' matches any sequence of runes, '_' matches any single rune, '\x' matches literal 'x').
func matchSQLLike(text, pattern string) bool {
	type patToken struct {
		kind byte // 'L' literal, '%' any-seq, '_' any-one
		ch   rune
	}
	var toks []patToken
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '\\':
			if i+1 < len(runes) {
				i++
				toks = append(toks, patToken{kind: 'L', ch: runes[i]})
			} else {
				toks = append(toks, patToken{kind: 'L', ch: '\\'})
			}
		case '%':
			toks = append(toks, patToken{kind: '%'})
		case '_':
			toks = append(toks, patToken{kind: '_'})
		default:
			toks = append(toks, patToken{kind: 'L', ch: runes[i]})
		}
	}

	s := []rune(text)
	n, m := len(s), len(toks)
	dp := make([]bool, n+1)
	dp[0] = true
	for j := 0; j < m; j++ {
		next := make([]bool, n+1)
		switch toks[j].kind {
		case '%':
			seen := false
			for i := 0; i <= n; i++ {
				if dp[i] {
					seen = true
				}
				next[i] = seen
			}
		case '_':
			for i := 1; i <= n; i++ {
				next[i] = dp[i-1]
			}
		case 'L':
			for i := 1; i <= n; i++ {
				if dp[i-1] && s[i-1] == toks[j].ch {
					next[i] = true
				}
			}
		}
		dp = next
	}
	return dp[n]
}

func matchWildcardFilterOR(candidate string, filters []any) bool {
	for i := 0; i < len(filters); i += 2 {
		clause, ok := filters[i].([]string)
		if !ok || len(clause) != 3 {
			continue
		}
		if clause[0] == "keyword" && clause[1] == "like" && matchSQLLike(candidate, clause[2]) {
			return true
		}
	}
	return false
}

func TestMarkets_211CatalogRoutingAndLanguages(t *testing.T) {
	t.Run("211 countries split into 94 Labs and 117 Google Ads with defensive copies and snake_case JSON", func(t *testing.T) {
		markets := keywords.Markets()
		if len(markets) != 211 {
			t.Fatalf("len(Markets()) = %d, want 211", len(markets))
		}

		projMarkets := projects.AllMarkets()
		if len(projMarkets) != len(markets) {
			t.Fatalf("Markets() length %d != projects.AllMarkets() length %d", len(markets), len(projMarkets))
		}

		labsCount := 0
		adsCount := 0
		var ukEntry *keywords.CountryInfo
		for i := range markets {
			m := markets[i]
			switch m.Provider {
			case keywords.ProviderLabs:
				labsCount++
			case keywords.ProviderGoogleAds:
				adsCount++
			default:
				t.Fatalf("market %d (%s) has unexpected provider %q", m.Code, m.Label, m.Provider)
			}
			if got := keywords.GetKeywordDataProvider(m.Code); got != m.Provider {
				t.Fatalf("GetKeywordDataProvider(%d) = %q, want %q", m.Code, got, m.Provider)
			}
			if gotISO := keywords.GetISOCountryCode(m.Code); gotISO != m.ISOCountry {
				t.Fatalf("GetISOCountryCode(%d) = %q, want CountryInfo.ISOCountry %q", m.Code, gotISO, m.ISOCountry)
			}
			if len(m.ISOCountry) != 2 || m.ISOCountry != strings.ToLower(m.ISOCountry) {
				t.Fatalf("market %d (%s) has non-lowercase-alpha2 ISOCountry %q", m.Code, m.Label, m.ISOCountry)
			}
			if m.Code == 2826 {
				cp := m
				ukEntry = &cp
			}
		}

		if labsCount != 94 {
			t.Fatalf("labs country count = %d, want 94", labsCount)
		}
		if adsCount != 117 {
			t.Fatalf("google_ads country count = %d, want 117", adsCount)
		}
		if ukEntry == nil || ukEntry.ISOCountry != "gb" || ukEntry.ShortLabel != "UK" {
			t.Fatalf("UK market entry = %+v, want ISOCountry=gb ShortLabel=UK", ukEntry)
		}

		// Verify JSON wire tags match Spec §6.1 GET .../keywords/countries.
		raw, err := json.Marshal(ukEntry)
		if err != nil {
			t.Fatalf("marshal CountryInfo: %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("unmarshal CountryInfo wire map: %v", err)
		}
		for _, field := range []string{"code", "label", "short_label", "iso_country", "default_language", "provider", "languages"} {
			if _, ok := wire[field]; !ok {
				t.Fatalf("CountryInfo JSON missing snake_case key %q: %s", field, string(raw))
			}
		}

		// Defensive copy: mutating returned slice must not corrupt catalog.
		markets[0].Label = "MUTATED"
		markets[0].Languages[0] = "MUTATED"
		fresh := keywords.Markets()
		if fresh[0].Label == "MUTATED" || fresh[0].Languages[0] == "MUTATED" {
			t.Fatal("Markets() did not return a defensive copy")
		}
	})

	t.Run("provider selection, ISO codes, and default languages", func(t *testing.T) {
		adsCodes := []int{2352, 2096, 2442, 2634} // Iceland, Brunei, Luxembourg, Qatar
		for _, code := range adsCodes {
			if got := keywords.GetKeywordDataProvider(code); got != keywords.ProviderGoogleAds {
				t.Errorf("GetKeywordDataProvider(%d) = %q, want %q", code, got, keywords.ProviderGoogleAds)
			}
		}
		labsCodes := []int{2840, 2826, 2702, 2704, 2360, 2276, 2392} // US, UK, SG, VN, ID, DE, JP
		for _, code := range labsCodes {
			if got := keywords.GetKeywordDataProvider(code); got != keywords.ProviderLabs {
				t.Errorf("GetKeywordDataProvider(%d) = %q, want %q", code, got, keywords.ProviderLabs)
			}
		}
		// Unknown codes route to Labs so upstream rejects unsupported codes cleanly.
		for _, unknown := range []int{999999, 0, -1} {
			if got := keywords.GetKeywordDataProvider(unknown); got != keywords.ProviderLabs {
				t.Errorf("GetKeywordDataProvider(%d) = %q, want %q", unknown, got, keywords.ProviderLabs)
			}
		}

		if got := keywords.GetISOCountryCode(2826); got != "gb" {
			t.Errorf("GetISOCountryCode(2826) = %q, want %q", got, "gb")
		}
		if got := keywords.GetISOCountryCode(2840); got != "us" {
			t.Errorf("GetISOCountryCode(2840) = %q, want %q", got, "us")
		}
		if got := keywords.GetISOCountryCode(2276); got != "de" {
			t.Errorf("GetISOCountryCode(2276) = %q, want %q", got, "de")
		}
		if got := keywords.GetISOCountryCode(999999); got != "us" {
			t.Errorf("GetISOCountryCode(999999) = %q, want %q", got, "us")
		}

		if got := keywords.GetDefaultLanguageCode(2276); got != "de" {
			t.Errorf("GetDefaultLanguageCode(2276) = %q, want %q", got, "de")
		}
		if got := keywords.GetDefaultLanguageCode(2704); got != "vi" {
			t.Errorf("GetDefaultLanguageCode(2704) = %q, want %q", got, "vi")
		}
		if got := keywords.GetDefaultLanguageCode(999999); got != "en" {
			t.Errorf("GetDefaultLanguageCode(999999) = %q, want %q", got, "en")
		}
	})

	t.Run("ResolveMarket and ResolveLabsMarket", func(t *testing.T) {
		vnProject := projects.Project{LocationCode: 2704, DefaultLanguage: "vi"}
		icelandProject := projects.Project{LocationCode: 2352, DefaultLanguage: "is"}
		usSpanishProject := projects.Project{LocationCode: 2840, DefaultLanguage: "es"}
		deProject := projects.Project{LocationCode: 2276, DefaultLanguage: "de"}
		emptyProject := projects.Project{}

		// Overriding Vietnam project to Germany snaps language from "vi" to "de".
		if loc, lang := keywords.ResolveMarket(intPtr(2276), nil, vnProject); loc != 2276 || lang != "de" {
			t.Errorf("ResolveMarket(2276, nil, vnProject) = (%d, %q), want (2276, \"de\")", loc, lang)
		}
		// Unchanged market keeps project language.
		if loc, lang := keywords.ResolveMarket(nil, nil, vnProject); loc != 2704 || lang != "vi" {
			t.Errorf("ResolveMarket(nil, nil, vnProject) = (%d, %q), want (2704, \"vi\")", loc, lang)
		}
		if loc, lang := keywords.ResolveMarket(intPtr(2840), nil, usSpanishProject); loc != 2840 || lang != "es" {
			t.Errorf("ResolveMarket(2840, nil, usSpanishProject) = (%d, %q), want (2840, \"es\")", loc, lang)
		}
		// Explicit request language is preserved.
		if loc, lang := keywords.ResolveMarket(intPtr(2276), strPtr("en"), vnProject); loc != 2276 || lang != "en" {
			t.Errorf("ResolveMarket(2276, \"en\", vnProject) = (%d, %q), want (2276, \"en\")", loc, lang)
		}
		// Zero-value project falls back to US English.
		if loc, lang := keywords.ResolveMarket(nil, nil, emptyProject); loc != 2840 || lang != "en" {
			t.Errorf("ResolveMarket(nil, nil, emptyProject) = (%d, %q), want (2840, \"en\")", loc, lang)
		}

		// ResolveLabsMarket substitutes (2840, "en") when project default is non-Labs,
		// while keeping explicit reqLoc untouched so invalid countries fail loudly.
		if loc, lang := keywords.ResolveLabsMarket(nil, nil, icelandProject); loc != 2840 || lang != "en" {
			t.Errorf("ResolveLabsMarket(nil, nil, icelandProject) = (%d, %q), want (2840, \"en\")", loc, lang)
		}
		if loc, lang := keywords.ResolveLabsMarket(intPtr(2352), nil, icelandProject); loc != 2352 || lang != "is" {
			t.Errorf("ResolveLabsMarket(2352, nil, icelandProject) = (%d, %q), want (2352, \"is\")", loc, lang)
		}
		if loc, lang := keywords.ResolveLabsMarket(intPtr(2352), strPtr("en"), icelandProject); loc != 2352 || lang != "en" {
			t.Errorf("ResolveLabsMarket(2352, \"en\", icelandProject) = (%d, %q), want (2352, \"en\")", loc, lang)
		}
		if loc, lang := keywords.ResolveLabsMarket(nil, nil, deProject); loc != 2276 || lang != "de" {
			t.Errorf("ResolveLabsMarket(nil, nil, deProject) = (%d, %q), want (2276, \"de\")", loc, lang)
		}
	})

	t.Run("AssertLabsLocationCode rejects non-Labs with exact copy", func(t *testing.T) {
		const wantMsg = "Domain analytics is not available for this country. Keyword research and rank tracking work; domain-level data is limited to DataForSEO Labs locations."

		for _, labsCode := range []int{2840, 2826, 2276, 2704, 2392} {
			if err := keywords.AssertLabsLocationCode(labsCode); err != nil {
				t.Errorf("AssertLabsLocationCode(%d) unexpected error: %v", labsCode, err)
			}
		}
		for _, nonLabsCode := range []int{2352, 2096, 2442, 2634, 999999, 0} {
			err := keywords.AssertLabsLocationCode(nonLabsCode)
			if !errors.Is(err, domain.ErrValidation) {
				t.Errorf("AssertLabsLocationCode(%d) err = %v, want domain.ErrValidation", nonLabsCode, err)
				continue
			}
			if gotMsg := domain.UserMessage(err); gotMsg != wantMsg {
				t.Errorf("AssertLabsLocationCode(%d) message = %q, want %q", nonLabsCode, gotMsg, wantMsg)
			}
		}
	})

	t.Run("ResolveKeywordDataCountryCode resolves sub-country names and ISO fallbacks", func(t *testing.T) {
		cases := []struct {
			code int
			name string
			want int
		}{
			{1001634, "Curitiba,State of Parana,Brazil", 2076},
			{1014221, "San Francisco, California, united states", 2840},
			{2840, "", 2840},
			{2840, "City,Brazil", 2840}, // known country code returns immediately
			{1000000, "City,US", 2840},  // ISO alpha-2 fallback
			{1000001, "London,UK", 2826},
			{1000002, "London,gb", 2826},
			{1000003, "Unknown,Atlantis", 1000003},
			{1000004, "", 1000004},
			{1000005, "Broken,", 1000005},
		}
		for _, tc := range cases {
			if got := keywords.ResolveKeywordDataCountryCode(tc.code, tc.name); got != tc.want {
				t.Errorf("ResolveKeywordDataCountryCode(%d, %q) = %d, want %d", tc.code, tc.name, got, tc.want)
			}
		}
	})

	t.Run("ResolveKeywordDataLanguage and AssertLanguageForLocation across all 20 multi-language Labs countries", func(t *testing.T) {
		if got := keywords.ResolveKeywordDataLanguage(2840, "pt"); got != "en" {
			t.Errorf("ResolveKeywordDataLanguage(2840, \"pt\") = %q, want \"en\"", got)
		}
		if got := keywords.ResolveKeywordDataLanguage(2840, "es"); got != "es" {
			t.Errorf("ResolveKeywordDataLanguage(2840, \"es\") = %q, want \"es\"", got)
		}
		if got := keywords.ResolveKeywordDataLanguage(2276, "en"); got != "de" {
			t.Errorf("ResolveKeywordDataLanguage(2276, \"en\") = %q, want \"de\"", got)
		}
		if got := keywords.ResolveKeywordDataLanguage(2352, "en"); got != "en" {
			t.Errorf("ResolveKeywordDataLanguage(2352, \"en\") = %q, want \"en\"", got)
		}
		if got := keywords.ResolveKeywordDataLanguage(2352, ""); got != "is" {
			t.Errorf("ResolveKeywordDataLanguage(2352, \"\") = %q, want \"is\"", got)
		}

		if err := keywords.AssertLanguageForLocation(2840, "es"); err != nil {
			t.Errorf("AssertLanguageForLocation(2840, \"es\") unexpected err: %v", err)
		}
		for _, bad := range []struct {
			loc  int
			lang string
		}{
			{2840, "ru"},
			{2840, "EN"},
			{2840, ""},
			{2840, "zz"},
			{2276, "en"},
			{2352, "zz"},
			{0, "en"},
			{999999, "en"},
		} {
			if err := keywords.AssertLanguageForLocation(bad.loc, bad.lang); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("AssertLanguageForLocation(%d, %q) err = %v, want domain.ErrValidation", bad.loc, bad.lang, err)
			}
		}
		// Google Ads countries accept any valid SERP language.
		if err := keywords.AssertLanguageForLocation(2352, "en"); err != nil {
			t.Errorf("AssertLanguageForLocation(2352, \"en\") unexpected err: %v", err)
		}

		// All 20 multi-language Labs countries from Spec §4.1.3 verbatim.
		multiLangCountries := map[int][]string{
			2012: {"ar", "fr"},
			2056: {"de", "fr", "nl"},
			2124: {"en", "fr"},
			2196: {"el", "en"},
			2300: {"el", "en"},
			2344: {"en", "zh-TW"},
			2356: {"en", "hi"},
			2360: {"en", "id"},
			2376: {"ar", "he"},
			2458: {"en", "ms"},
			2504: {"ar", "fr"},
			2586: {"en", "ur"},
			2608: {"en", "tl"},
			2702: {"en", "zh-CN"},
			2756: {"de", "fr", "it"},
			2784: {"ar", "en"},
			2804: {"ru", "uk"},
			2818: {"ar", "en"},
			2840: {"en", "es"},
			2704: {"en", "vi"},
		}
		if len(multiLangCountries) != 20 {
			t.Fatalf("expected 20 multi-language Labs countries, got %d", len(multiLangCountries))
		}
		for loc, allowed := range multiLangCountries {
			for _, lang := range allowed {
				if err := keywords.AssertLanguageForLocation(loc, lang); err != nil {
					t.Errorf("AssertLanguageForLocation(%d, %q) unexpected err: %v", loc, lang, err)
				}
			}
			// "ja" is valid in SERP_LANGUAGE_OPTIONS but not served in any of the 20 multi-language countries.
			if err := keywords.AssertLanguageForLocation(loc, "ja"); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("AssertLanguageForLocation(%d, \"ja\") err = %v, want domain.ErrValidation", loc, err)
			}
		}
	})

	t.Run("AdsLanguageCode maps aliases, 46 allowlist codes, and returns nil when unsupported", func(t *testing.T) {
		aliases := map[string]string{
			"nb":    "no",
			"he":    "iw",
			"zh-CN": "zh_CN",
			"zh-TW": "zh_TW",
			" nb ":  "no",
		}
		for in, want := range aliases {
			got := keywords.AdsLanguageCode(in)
			if got == nil || *got != want {
				t.Errorf("AdsLanguageCode(%q) = %v, want %q", in, got, want)
			}
		}

		allowlist := []string{
			"ar", "bn", "bg", "ca", "zh_CN", "zh_TW", "hr", "cs", "da", "nl",
			"en", "et", "fa", "fi", "fr", "de", "el", "iw", "hi", "hu",
			"is", "id", "it", "ja", "ko", "lv", "lt", "ms", "no", "pl",
			"pt", "ro", "ru", "sr", "sk", "sl", "es", "sv", "tl", "ta",
			"te", "th", "tr", "uk", "ur", "vi",
		}
		if len(allowlist) != 46 {
			t.Fatalf("allowlist count = %d, want 46", len(allowlist))
		}
		for _, code := range allowlist {
			got := keywords.AdsLanguageCode(code)
			if got == nil || *got != code {
				t.Errorf("AdsLanguageCode(%q) = %v, want %q", code, got, code)
			}
		}

		for _, unsupported := range []string{"sq", "hy", "az", "bs", "mk", "", "   ", "EN", "zz"} {
			if got := keywords.AdsLanguageCode(unsupported); got != nil {
				t.Errorf("AdsLanguageCode(%q) = %q, want nil", unsupported, *got)
			}
		}
	})

	t.Run("NormalizeKeyword trims and lowercases", func(t *testing.T) {
		if got := keywords.NormalizeKeyword("  Best B2B CRM \t\n"); got != "best b2b crm" {
			t.Errorf("NormalizeKeyword = %q, want %q", got, "best b2b crm")
		}
		if got := keywords.NormalizeKeyword("   "); got != "" {
			t.Errorf("NormalizeKeyword whitespace = %q, want empty", got)
		}
	})
}

func TestWildcard_AnchorValidationAndWordBoundedFilters(t *testing.T) {
	t.Run("HasKeywordWildcard and WildcardAnchor", func(t *testing.T) {
		if !keywords.HasKeywordWildcard("best * for crm") {
			t.Fatal("HasKeywordWildcard should be true")
		}
		if keywords.HasKeywordWildcard("best crm") {
			t.Fatal("HasKeywordWildcard should be false without *")
		}

		if got := keywords.WildcardAnchor("best * for crm"); got != "for crm" {
			t.Errorf("WildcardAnchor(\"best * for crm\") = %q, want \"for crm\"", got)
		}
		// Tie returns first longest segment.
		if got := keywords.WildcardAnchor("alpha * bravo"); got != "alpha" {
			t.Errorf("WildcardAnchor tie = %q, want \"alpha\"", got)
		}
		if got := keywords.WildcardAnchor("  top  ***  b2b   saas  *  crm  "); got != "b2b saas" {
			t.Errorf("WildcardAnchor collapse whitespace = %q, want \"b2b saas\"", got)
		}
		if got := keywords.WildcardAnchor("***"); got != "" {
			t.Errorf("WildcardAnchor(\"***\") = %q, want empty", got)
		}
		if got := keywords.WildcardAnchor("  *   * "); got != "" {
			t.Errorf("WildcardAnchor spaces+stars = %q, want empty", got)
		}
	})

	t.Run("ValidateWildcard enforces anchor and Labs-only country with exact copy", func(t *testing.T) {
		if err := keywords.ValidateWildcard("best * for crm", 2840); err != nil {
			t.Fatalf("ValidateWildcard valid US Labs failed: %v", err)
		}
		// Non-wildcard seed is not rejected even on a Google Ads country.
		if err := keywords.ValidateWildcard("best crm", 2352); err != nil {
			t.Fatalf("ValidateWildcard non-wildcard on Ads country failed: %v", err)
		}

		err := keywords.ValidateWildcard("***", 2840)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ValidateWildcard(\"***\", 2840) err = %v, want domain.ErrValidation", err)
		}
		if got := domain.UserMessage(err); got != "Add at least one word besides *, like best * for dogs." {
			t.Fatalf("empty anchor copy = %q", got)
		}

		err = keywords.ValidateWildcard("best * crm", 2352)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ValidateWildcard(Iceland) err = %v, want domain.ErrValidation", err)
		}
		if got := domain.UserMessage(err); got != "Wildcard search isn't available for this country." {
			t.Fatalf("non-Labs copy = %q", got)
		}

		err = keywords.ValidateWildcard("best * crm", 999999)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ValidateWildcard(unknown country) err = %v, want domain.ErrValidation", err)
		}
	})

	t.Run("EscapeLikeTerm escapes backslash, percent, and underscore atomically", func(t *testing.T) {
		in := `100% b2b_crm\v2`
		want := `100\% b2b\_crm\\v2`
		if got := keywords.EscapeLikeTerm(in); got != want {
			t.Errorf("EscapeLikeTerm(%q) = %q, want %q", in, got, want)
		}
	})

	t.Run("BuildWildcardFilters emits exact 4-clause word-bounded OR filter and escapes literals", func(t *testing.T) {
		anchor, filters, err := keywords.BuildWildcardFilters("Best * for crm")
		if err != nil {
			t.Fatalf("BuildWildcardFilters failed: %v", err)
		}
		if anchor != "for crm" {
			t.Fatalf("anchor = %q, want \"for crm\"", anchor)
		}

		raw, err := json.Marshal(filters)
		if err != nil {
			t.Fatalf("marshal filters: %v", err)
		}
		wantJSON := `[["keyword","like","best % for crm"],"or",["keyword","like","best % for crm %"],"or",["keyword","like","% best % for crm"],"or",["keyword","like","% best % for crm %"]]`
		if string(raw) != wantJSON {
			t.Fatalf("filters JSON =\n  %s\nwant:\n  %s", string(raw), wantJSON)
		}

		// Consecutive stars and whitespace collapse identically.
		anchor2, filters2, err := keywords.BuildWildcardFilters("  Best  ***  for   crm  ")
		if err != nil {
			t.Fatalf("BuildWildcardFilters collapsed failed: %v", err)
		}
		raw2, _ := json.Marshal(filters2)
		if anchor2 != "for crm" || string(raw2) != wantJSON {
			t.Fatalf("collapsed wildcard = (%q, %s), want (\"for crm\", %s)", anchor2, string(raw2), wantJSON)
		}

		// Verify SQL LIKE word boundary semantics: "seo *" matches "seo tools" but NOT "seoul tools".
		seoAnchor, seoFilters, err := keywords.BuildWildcardFilters("seo *")
		if err != nil {
			t.Fatalf("BuildWildcardFilters(\"seo *\") failed: %v", err)
		}
		if seoAnchor != "seo" {
			t.Fatalf("seo anchor = %q, want \"seo\"", seoAnchor)
		}
		for _, shouldMatch := range []string{"seo tools", "best seo tools", "seo tools for b2b", "best seo tools for b2b"} {
			if !matchWildcardFilterOR(shouldMatch, seoFilters) {
				t.Errorf("expected \"seo *\" filter to match %q", shouldMatch)
			}
		}
		for _, shouldReject := range []string{"seoul tools", "best seoul", "myseo tools", "seoul"} {
			if matchWildcardFilterOR(shouldReject, seoFilters) {
				t.Errorf("expected \"seo *\" filter NOT to match %q", shouldReject)
			}
		}

		// Verify literal %, _, \ escaping under SQL LIKE semantics.
		_, litFilters, err := keywords.BuildWildcardFilters(`100% * b2b_crm\v1`)
		if err != nil {
			t.Fatalf("BuildWildcardFilters with LIKE specials failed: %v", err)
		}
		if !matchWildcardFilterOR(`100% free b2b_crm\v1`, litFilters) {
			t.Fatal("escaped filter failed to match exact literal characters")
		}
		if matchWildcardFilterOR(`1000 free b2bXcrm\v1`, litFilters) {
			t.Fatal("escaped filter treated literal % or _ as SQL wildcards")
		}

		// Boundary rejections.
		for _, bad := range []string{"***", "  *  ", "", "no wildcard"} {
			if _, _, err := keywords.BuildWildcardFilters(bad); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("BuildWildcardFilters(%q) err = %v, want domain.ErrValidation", bad, err)
			}
		}
	})
}

func TestLocationCatalog_CacheSingleflightAssertAndRanking(t *testing.T) {
	t.Run("dummyvendor serp-locations-us-200 integration, 30d filecache, and exact assertion", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))

		sp := staticSettingsProvider{settings: external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
		}}
		dfs := external.NewDataForSEOClient(
			sp,
			nil,
			nil,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
				netguard.WithTimeout(5*time.Second),
				netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
			)),
			external.WithDataForSEOLargeNetGuard(netguard.NewTestClientAllowLoopback(
				netguard.WithTimeout(5*time.Second),
				netguard.WithMaxBodyBytes(external.MaxLargeResponseBytes),
			)),
			external.WithDataForSEOClock(clk.Now, clk.Sleep),
		)

		cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
		catalog := keywords.NewLocationCatalog(dfs, cache)

		ctx := context.Background()
		entries, err := catalog.ListLocationsForCountry(ctx, 2840)
		if err != nil {
			t.Fatalf("ListLocationsForCountry(2840) failed: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("len(entries) = %d, want 1 (Country row must be dropped): %+v", len(entries), entries)
		}
		if entries[0].LocationCode != 1014221 ||
			entries[0].LocationName != "San Francisco,California,United States" ||
			entries[0].LocationType != "City" ||
			entries[0].DisplayLabel != "San Francisco, California, United States" {
			t.Fatalf("unexpected entry: %+v", entries[0])
		}

		// Verify JSON wire tags match Spec §6.1 GET .../keywords/locations.
		raw, err := json.Marshal(entries[0])
		if err != nil {
			t.Fatalf("marshal SerpLocationEntry: %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("unmarshal SerpLocationEntry wire: %v", err)
		}
		for _, field := range []string{"location_code", "location_name", "location_type", "display_label"} {
			if _, ok := wire[field]; !ok {
				t.Fatalf("SerpLocationEntry JSON missing snake_case key %q: %s", field, string(raw))
			}
		}

		// 2nd call hits 30d filecache with 0 additional upstream calls.
		cachedEntries, err := catalog.ListLocationsForCountry(ctx, 2840)
		if err != nil {
			t.Fatalf("2nd ListLocationsForCountry(2840) failed: %v", err)
		}
		if len(cachedEntries) != 1 || cachedEntries[0] != entries[0] {
			t.Fatalf("cached entries mismatch: %+v", cachedEntries)
		}

		// Exact match succeeds; abbreviations, display labels, and wrong case fail with ErrUnknownLocation.
		got, err := catalog.AssertLocalResearchLocation(ctx, 2840, "San Francisco,California,United States")
		if err != nil {
			t.Fatalf("AssertLocalResearchLocation exact match failed: %v", err)
		}
		if got.LocationCode != 1014221 {
			t.Fatalf("matched LocationCode = %d, want 1014221", got.LocationCode)
		}

		for _, badName := range []string{
			"Austin, TX",
			"San Francisco, California, United States",
			"san francisco,california,united states",
			"",
		} {
			if _, err := catalog.AssertLocalResearchLocation(ctx, 2840, badName); !errors.Is(err, domain.ErrUnknownLocation) {
				t.Errorf("AssertLocalResearchLocation(%q) err = %v, want domain.ErrUnknownLocation", badName, err)
			}
		}

		// Still only 1 upstream call across list + cached list + assertions.
		srv.AssertPositiveCallBudget(t, 1)
		if calls := len(srv.Calls()); calls != 1 {
			t.Fatalf("upstream calls = %d, want 1", calls)
		}

		// Advancing clock past 30d TTL expires cache and fetches again.
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "serp-locations-us-200"))
		clk.Advance(keywords.SerpLocationsCacheTTL + time.Second)
		refreshed, err := catalog.ListLocationsForCountry(ctx, 2840)
		if err != nil {
			t.Fatalf("post-expiry ListLocationsForCountry failed: %v", err)
		}
		if len(refreshed) != 1 {
			t.Fatalf("post-expiry len(entries) = %d, want 1", len(refreshed))
		}
		if calls := len(srv.Calls()); calls != 2 {
			t.Fatalf("upstream calls after TTL expiry = %d, want 2", calls)
		}
	})

	t.Run("type allowlist filtering, error non-caching, validation boundaries, and UK->gb ISO", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		var seenISO string
		failFirst := true
		fetcher := &fakeLocationsFetcher{
			fn: func(_ context.Context, isoCountry string) ([]external.SERPLocationRow, error) {
				seenISO = isoCountry
				if failFirst {
					failFirst = false
					return nil, fmt.Errorf("%w: temporary upstream outage", domain.ErrExternalUnavailable)
				}
				return []external.SERPLocationRow{
					{LocationCode: 2840, LocationName: "United States", LocationType: "Country"},
					{LocationCode: 21176, LocationName: "Texas,United States", LocationType: "State"},
					{LocationCode: 9028279, LocationName: "78701,Texas,United States", LocationType: "Postal Code"},
					{LocationCode: 9058761, LocationName: "Austin-Bergstrom International Airport,Texas,United States", LocationType: "Airport"},
					{LocationCode: 9073452, LocationName: "University of Texas at Austin,Texas,United States", LocationType: "University"},
					{LocationCode: 9073453, LocationName: "Downtown Austin,Texas,United States", LocationType: "Neighborhood"},
					{LocationCode: 1026201, LocationName: "Austin,Texas,United States", LocationType: "City"},
					{LocationCode: 1026202, LocationName: "Austin Municipality,Texas,United States", LocationType: "Municipality"},
					{LocationCode: 1026203, LocationName: "Travis County,Texas,United States", LocationType: "County"},
					{LocationCode: 1026204, LocationName: "Central Texas,Texas,United States", LocationType: "Region"},
					{LocationCode: 1026205, LocationName: "Austin TX,Texas,United States", LocationType: "DMA Region"},
				}, nil
			},
		}
		cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
		catalog := keywords.NewLocationCatalog(fetcher, cache)

		ctx := context.Background()
		// Transient upstream failure must propagate and MUST NOT be cached.
		if _, err := catalog.ListLocationsForCountry(ctx, 2826); !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("first call err = %v, want domain.ErrExternalUnavailable", err)
		}
		if seenISO != "gb" {
			t.Fatalf("UK (2826) sent isoCountry = %q, want \"gb\"", seenISO)
		}

		// Retry succeeds and keeps ONLY the 5 allowed location types.
		entries, err := catalog.ListLocationsForCountry(ctx, 2826)
		if err != nil {
			t.Fatalf("retry ListLocationsForCountry failed: %v", err)
		}
		wantTypes := []string{"City", "Municipality", "County", "Region", "DMA Region"}
		if len(entries) != len(wantTypes) {
			t.Fatalf("len(entries) = %d, want %d: %+v", len(entries), len(wantTypes), entries)
		}
		for i, wantType := range wantTypes {
			if entries[i].LocationType != wantType {
				t.Errorf("entries[%d].LocationType = %q, want %q", i, entries[i].LocationType, wantType)
			}
		}
		if fetcher.calls.Load() != 2 {
			t.Fatalf("fetcher calls = %d, want 2 (1 failed + 1 succeeded)", fetcher.calls.Load())
		}

		// Invalid locationCode and SearchLocations query boundaries fail with 0 upstream calls.
		callsBefore := fetcher.calls.Load()
		for _, badCode := range []int{0, -5} {
			if _, err := catalog.ListLocationsForCountry(ctx, badCode); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("ListLocationsForCountry(%d) err = %v, want domain.ErrValidation", badCode, err)
			}
		}
		for _, badQuery := range []string{"", "   ", strings.Repeat("a", 121)} {
			if _, err := catalog.SearchLocations(ctx, 2826, badQuery); !errors.Is(err, domain.ErrValidation) {
				t.Errorf("SearchLocations(%q) err = %v, want domain.ErrValidation", badQuery, err)
			}
		}
		if fetcher.calls.Load() != callsBefore {
			t.Fatalf("validation failures triggered upstream calls: before=%d after=%d", callsBefore, fetcher.calls.Load())
		}

		// SearchLocations boundary: 1-char and 120-char queries are valid.
		res, err := catalog.SearchLocations(ctx, 2826, "a")
		if err != nil || len(res) == 0 {
			t.Fatalf("SearchLocations(1 char) = (%v, %v), want matches", res, err)
		}
		res120, err := catalog.SearchLocations(ctx, 2826, strings.Repeat("x", 120))
		if err != nil || res120 == nil || len(res120) != 0 {
			t.Fatalf("SearchLocations(120 chars) = (%#v, %v), want empty non-nil slice", res120, err)
		}

		// Nil fetcher returns ErrExternalNotConfigured on cache miss.
		unconfigured := keywords.NewLocationCatalog(nil, filecache.New(t.TempDir(), filecache.WithClock(clk.Now)))
		if _, err := unconfigured.ListLocationsForCountry(ctx, 2840); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("nil fetcher err = %v, want domain.ErrExternalNotConfigured", err)
		}

		// Canceled context fails cleanly before invoking fetcher.
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		cancelCallsBefore := fetcher.calls.Load()
		if _, err := catalog.ListLocationsForCountry(canceledCtx, 2276); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
		}
		if fetcher.calls.Load() != cancelCallsBefore {
			t.Fatalf("canceled ctx still invoked fetcher")
		}
	})

	t.Run("singleflight coalesces concurrent cache misses into one upstream fetch", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		fetcher := &fakeLocationsFetcher{
			fn: func(_ context.Context, _ string) ([]external.SERPLocationRow, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
				return []external.SERPLocationRow{
					{LocationCode: 1026201, LocationName: "Austin,Texas,United States", LocationType: "City"},
				}, nil
			},
		}

		cache := filecache.New(t.TempDir())
		catalog := keywords.NewLocationCatalog(fetcher, cache)

		const workers = 12
		var ready sync.WaitGroup
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		results := make([][]keywords.SerpLocationEntry, workers)

		ready.Add(workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ready.Done()
				rows, err := catalog.ListLocationsForCountry(context.Background(), 2840)
				if err != nil {
					errs <- err
					return
				}
				results[idx] = rows
			}(i)
		}

		ready.Wait()
		<-started
		// Waiter with a canceled context unblocks immediately without aborting the leader flight.
		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		waiterDone := make(chan error, 1)
		go func() {
			_, err := catalog.ListLocationsForCountry(waiterCtx, 2840)
			waiterDone <- err
		}()
		cancelWaiter()
		if err := <-waiterDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter err = %v, want context.Canceled", err)
		}

		close(release)
		wg.Wait()
		close(errs)

		for err := range errs {
			t.Fatalf("concurrent ListLocationsForCountry error: %v", err)
		}
		if got := fetcher.calls.Load(); got != 1 {
			t.Fatalf("concurrent upstream calls = %d, want 1", got)
		}
		// Defensive clone check across coalesced callers.
		results[0][0].LocationName = "MUTATED"
		if results[1][0].LocationName == "MUTATED" {
			t.Fatal("singleflight returned shared slice without cloning per caller")
		}
	})

	t.Run("singleflight leader cancellation does not abort shared fetch or poison healthy waiters", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var observedHasDeadline atomic.Bool

		fetcher := &fakeLocationsFetcher{
			fn: func(fetchCtx context.Context, _ string) ([]external.SERPLocationRow, error) {
				if _, ok := fetchCtx.Deadline(); ok {
					observedHasDeadline.Store(true)
				}
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-fetchCtx.Done():
					return nil, fmt.Errorf("%w: %w", domain.ErrExternalUnavailable, fetchCtx.Err())
				case <-release:
					return []external.SERPLocationRow{
						{LocationCode: 1026201, LocationName: "Austin,Texas,United States", LocationType: "City"},
					}, nil
				}
			},
		}

		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))
		catalog := keywords.NewLocationCatalog(fetcher, cache)

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leaderDone := make(chan error, 1)
		go func() {
			_, err := catalog.ListLocationsForCountry(leaderCtx, 2840)
			leaderDone <- err
		}()

		// Wait until the leader is inside FetchSERPLocations.
		<-started

		// Launch a healthy waiter that coalesces onto the leader's flight.
		waiterStarted := make(chan struct{})
		type waiterResult struct {
			rows []keywords.SerpLocationEntry
			err  error
		}
		waiterDone := make(chan waiterResult, 1)
		go func() {
			close(waiterStarted)
			rows, err := catalog.ListLocationsForCountry(context.Background(), 2840)
			waiterDone <- waiterResult{rows: rows, err: err}
		}()
		<-waiterStarted

		// Cancel the leader while the upstream fetch is still blocked on release.
		cancelLeader()
		if err := <-leaderDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v, want context.Canceled", err)
		}

		// Release the shared upstream fetch; healthy waiter must succeed and cache must be populated.
		close(release)
		wRes := <-waiterDone
		if wRes.err != nil {
			t.Fatalf("healthy waiter failed after leader cancellation: %v", wRes.err)
		}
		if len(wRes.rows) != 1 || wRes.rows[0].LocationCode != 1026201 {
			t.Fatalf("healthy waiter rows = %+v, want Austin (1026201)", wRes.rows)
		}
		if !observedHasDeadline.Load() {
			t.Fatal("detached singleflight fetchCtx must carry a bounded timeout deadline")
		}
		if got := fetcher.calls.Load(); got != 1 {
			t.Fatalf("upstream fetch calls = %d, want 1", got)
		}

		// Follow-up read must hit the 30-day filecache populated by the detached shared fetch.
		cachedRows, err := catalog.ListLocationsForCountry(context.Background(), 2840)
		if err != nil {
			t.Fatalf("post-completion cached ListLocationsForCountry failed: %v", err)
		}
		if len(cachedRows) != 1 || cachedRows[0].LocationCode != 1026201 {
			t.Fatalf("cached rows = %+v, want Austin (1026201)", cachedRows)
		}
		if got := fetcher.calls.Load(); got != 1 {
			t.Fatalf("upstream fetch calls after cache check = %d, want 1", got)
		}
	})

	t.Run("RankSerpLocations: NFD folding, index>0 abbreviations (US 51, CA 13, AU 8), score tiers, typeRank, and top-50 cap", func(t *testing.T) {
		usFixtures := []keywords.SerpLocationEntry{
			{LocationCode: 1, LocationName: "La Crosse,Wisconsin,United States", LocationType: "City", DisplayLabel: "La Crosse, Wisconsin, United States"},
			{LocationCode: 2, LocationName: "New Orleans,Louisiana,United States", LocationType: "City", DisplayLabel: "New Orleans, Louisiana, United States"},
			{LocationCode: 3, LocationName: "Austin,Texas,United States", LocationType: "City", DisplayLabel: "Austin, Texas, United States"},
			{LocationCode: 4, LocationName: "Austin,Minnesota,United States", LocationType: "City", DisplayLabel: "Austin, Minnesota, United States"},
			{LocationCode: 5, LocationName: "San Jos\u00e9,California,United States", LocationType: "City", DisplayLabel: "San Jos\u00e9, California, United States"},
			{LocationCode: 6, LocationName: "San Jose del Cabo,California,United States", LocationType: "City", DisplayLabel: "San Jose del Cabo, California, United States"},
			{LocationCode: 7, LocationName: "Washington,District of Columbia,United States", LocationType: "City", DisplayLabel: "Washington, District of Columbia, United States"},
		}

		// "La Crosse" must NOT expand leading token index 0 "la" to Louisiana.
		laCrosse := keywords.RankSerpLocations("La Crosse", usFixtures, "us")
		if len(laCrosse) != 1 || laCrosse[0].LocationCode != 1 {
			t.Fatalf("RankSerpLocations(\"La Crosse\") = %+v, want La Crosse (1)", laCrosse)
		}

		// Token index > 0 expands "wi" -> "wisconsin" while leaving index 0 "la" unexpanded.
		laCrosseWI := keywords.RankSerpLocations("la crosse wi", usFixtures, "us")
		if len(laCrosseWI) != 1 || laCrosseWI[0].LocationCode != 1 {
			t.Fatalf("RankSerpLocations(\"la crosse wi\") = %+v, want La Crosse (1)", laCrosseWI)
		}

		// Token index 2 "la" expands to "louisiana".
		nola := keywords.RankSerpLocations("new orleans la", usFixtures, "us")
		if len(nola) != 1 || nola[0].LocationCode != 2 {
			t.Fatalf("RankSerpLocations(\"new orleans la\") = %+v, want New Orleans (2)", nola)
		}

		// "austin tx" and "austin, tx" expand token index 1 "tx" -> "texas" and filter out Austin, MN.
		for _, q := range []string{"austin tx", "austin, tx"} {
			got := keywords.RankSerpLocations(q, usFixtures, "us")
			if len(got) != 1 || got[0].LocationCode != 3 {
				t.Fatalf("RankSerpLocations(%q) = %+v, want Austin TX (3)", q, got)
			}
		}

		// Non-US/CA/AU country must NOT expand "tx".
		if got := keywords.RankSerpLocations("austin tx", usFixtures, "gb"); len(got) != 0 {
			t.Fatalf("RankSerpLocations(\"austin tx\", gb) = %+v, want empty", got)
		}

		// "washington dc" expands "dc" -> "district of columbia".
		dc := keywords.RankSerpLocations("washington dc", usFixtures, "us")
		if len(dc) != 1 || dc[0].LocationCode != 7 {
			t.Fatalf("RankSerpLocations(\"washington dc\") = %+v, want Washington DC (7)", dc)
		}

		// NFD diacritic stripping: ASCII "san jose" matches accented "San Jos\u00e9" at score 0 ahead of "San Jose del Cabo" (score 2).
		sj := keywords.RankSerpLocations("san jose", usFixtures, "us")
		if len(sj) != 2 || sj[0].LocationCode != 5 || sj[1].LocationCode != 6 {
			t.Fatalf("RankSerpLocations(\"san jose\") = %+v, want [5, 6]", sj)
		}
		// Accented query also folds cleanly.
		sjAccented := keywords.RankSerpLocations("San Jos\u00e9", usFixtures, "us")
		if len(sjAccented) != 2 || sjAccented[0].LocationCode != 5 {
			t.Fatalf("RankSerpLocations(\"San Jos\\u00e9\") = %+v, want [5, 6]", sjAccented)
		}

		// Canada: "montreal qc" expands "qc" -> "quebec" and matches NFD-folded "Montr\u00e9al".
		caFixtures := []keywords.SerpLocationEntry{
			{LocationCode: 101, LocationName: "Montr\u00e9al,Quebec,Canada", LocationType: "City"},
			{LocationCode: 102, LocationName: "Toronto,Ontario,Canada", LocationType: "City"},
		}
		mtl := keywords.RankSerpLocations("montreal qc", caFixtures, "ca")
		if len(mtl) != 1 || mtl[0].LocationCode != 101 {
			t.Fatalf("RankSerpLocations(\"montreal qc\", ca) = %+v, want Montreal (101)", mtl)
		}

		// Australia: "sydney nsw" expands "nsw" -> "new south wales".
		auFixtures := []keywords.SerpLocationEntry{
			{LocationCode: 201, LocationName: "Sydney,New South Wales,Australia", LocationType: "City"},
			{LocationCode: 202, LocationName: "Melbourne,Victoria,Australia", LocationType: "City"},
		}
		syd := keywords.RankSerpLocations("sydney nsw", auFixtures, "au")
		if len(syd) != 1 || syd[0].LocationCode != 201 {
			t.Fatalf("RankSerpLocations(\"sydney nsw\", au) = %+v, want Sydney (201)", syd)
		}

		// Complete US (51), CA (13), and AU (8) abbreviation coverage on token index 1.
		abbrevSuites := []struct {
			iso   string
			wantN int
			pairs map[string]string
		}{
			{
				iso:   "us",
				wantN: 51,
				pairs: map[string]string{
					"al": "Alabama", "ak": "Alaska", "az": "Arizona", "ar": "Arkansas",
					"ca": "California", "co": "Colorado", "ct": "Connecticut", "de": "Delaware",
					"dc": "District of Columbia", "fl": "Florida", "ga": "Georgia", "hi": "Hawaii",
					"id": "Idaho", "il": "Illinois", "in": "Indiana", "ia": "Iowa",
					"ks": "Kansas", "ky": "Kentucky", "la": "Louisiana", "me": "Maine",
					"md": "Maryland", "ma": "Massachusetts", "mi": "Michigan", "mn": "Minnesota",
					"ms": "Mississippi", "mo": "Missouri", "mt": "Montana", "ne": "Nebraska",
					"nv": "Nevada", "nh": "New Hampshire", "nj": "New Jersey", "nm": "New Mexico",
					"ny": "New York", "nc": "North Carolina", "nd": "North Dakota", "oh": "Ohio",
					"ok": "Oklahoma", "or": "Oregon", "pa": "Pennsylvania", "ri": "Rhode Island",
					"sc": "South Carolina", "sd": "South Dakota", "tn": "Tennessee", "tx": "Texas",
					"ut": "Utah", "vt": "Vermont", "va": "Virginia", "wa": "Washington",
					"wv": "West Virginia", "wi": "Wisconsin", "wy": "Wyoming",
				},
			},
			{
				iso:   "ca",
				wantN: 13,
				pairs: map[string]string{
					"ab": "Alberta", "bc": "British Columbia", "mb": "Manitoba", "nb": "New Brunswick",
					"nl": "Newfoundland and Labrador", "ns": "Nova Scotia", "nt": "Northwest Territories",
					"nu": "Nunavut", "on": "Ontario", "pe": "Prince Edward Island",
					"qc": "Quebec", "sk": "Saskatchewan", "yt": "Yukon",
				},
			},
			{
				iso:   "au",
				wantN: 8,
				pairs: map[string]string{
					"act": "Australian Capital Territory", "nsw": "New South Wales",
					"nt": "Northern Territory", "qld": "Queensland", "sa": "South Australia",
					"tas": "Tasmania", "vic": "Victoria", "wa": "Western Australia",
				},
			},
		}
		for _, suite := range abbrevSuites {
			if len(suite.pairs) != suite.wantN {
				t.Fatalf("%s pairs count = %d, want %d", suite.iso, len(suite.pairs), suite.wantN)
			}
			for abbr, fullName := range suite.pairs {
				loc := []keywords.SerpLocationEntry{
					{LocationCode: 1, LocationName: "Springfield," + fullName + ",Country", LocationType: "City"},
				}
				got := keywords.RankSerpLocations("springfield "+abbr, loc, suite.iso)
				if len(got) != 1 {
					t.Errorf("iso=%s abbr=%q failed to expand to %q", suite.iso, abbr, fullName)
				}
			}
		}

		// Tie-break order: (score ASC, locationTypeRank ASC, folded ASC).
		// Using query "metro" to compare score 0 vs 2 vs 3 and typeRank City(0) < Municipality(1) < County(3) < Region(4) < DMA Region(6).
		rankFixtures := []keywords.SerpLocationEntry{
			{LocationCode: 10, LocationName: "North Metro,Texas,United States", LocationType: "City"},   // score 3
			{LocationCode: 11, LocationName: "Metropolis,Illinois,United States", LocationType: "City"}, // score 2 (prefix)
			{LocationCode: 12, LocationName: "Metro,Zeta,United States", LocationType: "DMA Region"},    // score 0, typeRank 6
			{LocationCode: 13, LocationName: "Metro,Alpha,United States", LocationType: "Region"},       // score 0, typeRank 4
			{LocationCode: 14, LocationName: "Metro,Alpha,United States", LocationType: "County"},       // score 0, typeRank 3
			{LocationCode: 15, LocationName: "Metro,Alpha,United States", LocationType: "Municipality"}, // score 0, typeRank 1
			{LocationCode: 16, LocationName: "Metro,Beta,United States", LocationType: "City"},          // score 0, typeRank 0, folded beta
			{LocationCode: 17, LocationName: "Metro,Alpha,United States", LocationType: "City"},         // score 0, typeRank 0, folded alpha
		}
		ranked := keywords.RankSerpLocations("metro", rankFixtures, "us")
		gotIDs := make([]int, len(ranked))
		for i, r := range ranked {
			gotIDs[i] = r.LocationCode
		}
		wantIDs := []int{17, 16, 15, 14, 13, 12, 11, 10}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("RankSerpLocations tie-break order = %v, want %v", gotIDs, wantIDs)
		}

		// Score 1 (place == tokens[0]) outranks score 2 (prefix) and score 3 (substring).
		score1Fixtures := []keywords.SerpLocationEntry{
			{LocationCode: 20, LocationName: "Port Austin,Texas,United States", LocationType: "City"}, // score 3
			{LocationCode: 21, LocationName: "Austinville,Texas,United States", LocationType: "City"}, // score 2
			{LocationCode: 22, LocationName: "Austin,Texas,United States", LocationType: "City"},      // score 1
		}
		s1 := keywords.RankSerpLocations("austin tx", score1Fixtures, "us")
		gotS1 := []int{s1[0].LocationCode, s1[1].LocationCode, s1[2].LocationCode}
		if !slices.Equal(gotS1, []int{22, 21, 20}) {
			t.Fatalf("score 1/2/3 order = %v, want [22 21 20]", gotS1)
		}

		// Top-50 cap.
		many := make([]keywords.SerpLocationEntry, 75)
		for i := range many {
			many[i] = keywords.SerpLocationEntry{
				LocationCode: 1000 + i,
				LocationName: fmt.Sprintf("City%03d,Texas,United States", 75-i),
				LocationType: "City",
			}
		}
		capped := keywords.RankSerpLocations("city", many, "us")
		if len(capped) != 50 {
			t.Fatalf("len(capped) = %d, want 50", len(capped))
		}
		if capped[0].LocationName != "City001,Texas,United States" {
			t.Fatalf("capped[0] = %q, want City001,Texas,United States", capped[0].LocationName)
		}

		// Empty / punctuation-only query returns non-nil empty slice.
		empty := keywords.RankSerpLocations(" , , ", usFixtures, "us")
		if empty == nil || len(empty) != 0 {
			t.Fatalf("RankSerpLocations punctuation-only = %#v, want empty non-nil slice", empty)
		}
	})

	t.Run("Service.SearchLocations rejects unknown positive location_code instead of falling back to US", func(t *testing.T) {
		ctx := context.Background()
		srv := dummyvendor.New(t)
		h := newTestKeywordsHarness(t, srv.URL(), nil, 25.0, 5.0)
		fetcher := &fakeLocationsFetcher{
			fn: func(_ context.Context, _ string) ([]external.SERPLocationRow, error) {
				return []external.SERPLocationRow{
					{LocationCode: 1026201, LocationName: "Austin,Texas,United States", LocationType: "City", CountryISOCode: "US"},
				}, nil
			},
		}
		svc := keywords.NewService(keywords.ServiceOptions{
			Repo:      h.repo,
			Projects:  h.projSvc,
			Cache:     h.cache,
			Locations: keywords.NewLocationCatalog(fetcher, h.cache),
			Clock:     h.clock.Now,
		})

		_, err := svc.SearchLocations(ctx, h.project.ID, intPtr(999999), "austin")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("SearchLocations(location_code=999999) err = %v, want domain.ErrValidation", err)
		}
		if got := fetcher.calls.Load(); got != 0 {
			t.Fatalf("unknown location_code triggered %d upstream catalog fetches, want 0", got)
		}
	})
}
