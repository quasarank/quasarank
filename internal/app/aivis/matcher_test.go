package aivis_test

import (
	"slices"
	"testing"
	"unicode/utf16"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
)

func utf16Slice(s string, start, end int) string {
	units := utf16.Encode([]rune(s))
	if start < 0 || end < start || end > len(units) {
		return ""
	}
	return string(utf16.Decode(units[start:end]))
}

func TestMatcher_UTF16SurrogateNFDAndMasking(t *testing.T) {
	t.Parallel()

	t.Run("url_and_email_masking_preserves_utf16_offsets", func(t *testing.T) {
		t.Parallel()

		input := "Visit https://acme.io/Acme or www.acme.io/Acme or help@acme.io; Acme works."
		masked := aivis.MaskURLsAndEmails(input)
		if got, want := len(utf16.Encode([]rune(masked))), len(utf16.Encode([]rune(input))); got != want {
			t.Fatalf("MaskURLsAndEmails UTF-16 len = %d, want %d", got, want)
		}

		spans := aivis.MentionSpans(input, []string{"Acme"})
		if len(spans) != 1 {
			t.Fatalf("MentionSpans(%q) returned %d spans %+v, want 1", input, len(spans), spans)
		}
		if got := utf16Slice(input, spans[0].Start, spans[0].End); got != "Acme" {
			t.Fatalf("utf16Slice(input, %d, %d) = %q, want %q", spans[0].Start, spans[0].End, got, "Acme")
		}
		const wantStart = 64
		if spans[0].Start != wantStart || spans[0].End != wantStart+4 {
			t.Fatalf("span = %+v, want {Start:%d End:%d}", spans[0], wantStart, wantStart+4)
		}

		// Supplementary-plane rune inside a masked URL must still keep exact UTF-16 offset after it.
		suppInput := "See https://acme.io/\U0001F50E/Acme then Acme!"
		suppMasked := aivis.MaskURLsAndEmails(suppInput)
		if got, want := len(utf16.Encode([]rune(suppMasked))), len(utf16.Encode([]rune(suppInput))); got != want {
			t.Fatalf("supplementary URL mask UTF-16 len = %d, want %d", got, want)
		}
		suppSpans := aivis.MentionSpans(suppInput, []string{"Acme"})
		if len(suppSpans) != 1 {
			t.Fatalf("MentionSpans(%q) returned %d spans %+v, want 1", suppInput, len(suppSpans), suppSpans)
		}
		if got := utf16Slice(suppInput, suppSpans[0].Start, suppSpans[0].End); got != "Acme" {
			t.Fatalf("utf16Slice(suppInput, %d, %d) = %q, want %q", suppSpans[0].Start, suppSpans[0].End, got, "Acme")
		}
	})

	t.Run("supplementary_plane_and_nfd_composed_decomposed", func(t *testing.T) {
		t.Parallel()

		composed := "\U0001F50E Caf\u00e9 is great"
		decomposed := "\U0001F50E Cafe\u0301 is great"

		for _, term := range []string{"Caf\u00e9", "Cafe\u0301", "CAF\u00c9"} {
			cSpans := aivis.MentionSpans(composed, []string{term})
			if len(cSpans) != 1 {
				t.Fatalf("composed term %q: got %d spans %+v, want 1", term, len(cSpans), cSpans)
			}
			wantComposed := domain.AIVisibilityTextSpan{Start: 3, End: 7}
			if cSpans[0] != wantComposed {
				t.Fatalf("composed term %q: span = %+v, want %+v", term, cSpans[0], wantComposed)
			}
			if got := utf16Slice(composed, cSpans[0].Start, cSpans[0].End); got != "Caf\u00e9" {
				t.Fatalf("composed utf16Slice = %q, want %q", got, "Caf\u00e9")
			}

			dSpans := aivis.MentionSpans(decomposed, []string{term})
			if len(dSpans) != 1 {
				t.Fatalf("decomposed term %q: got %d spans %+v, want 1", term, len(dSpans), dSpans)
			}
			wantDecomposed := domain.AIVisibilityTextSpan{Start: 3, End: 8}
			if dSpans[0] != wantDecomposed {
				t.Fatalf("decomposed term %q: span = %+v, want %+v", term, dSpans[0], wantDecomposed)
			}
			if got := utf16Slice(decomposed, dSpans[0].Start, dSpans[0].End); got != "Cafe\u0301" {
				t.Fatalf("decomposed utf16Slice = %q, want %q", got, "Cafe\u0301")
			}
		}

		// Unaccented "Cafe" must NOT falsely match accented "Caf\u00e9" / "Cafe\u0301"
		// because the combining acute accent (\u0301) is a Unicode mark (word rune).
		if got := aivis.MentionSpans(composed, []string{"Cafe"}); len(got) != 0 {
			t.Fatalf("unaccented term matched composed text: %+v", got)
		}
		if got := aivis.MentionSpans(decomposed, []string{"Cafe"}); len(got) != 0 {
			t.Fatalf("unaccented term matched decomposed text: %+v", got)
		}
	})

	t.Run("word_boundaries_special_chars_and_enclosing_spans", func(t *testing.T) {
		t.Parallel()

		// Reject substring matches inside larger words.
		for _, text := range []string{"AcmeSomething", "MyAcme", "Acme_Labs", "2Acme", "Acme9"} {
			if spans := aivis.MentionSpans(text, []string{"Acme"}); len(spans) != 0 {
				t.Errorf("MentionSpans(%q, [Acme]) = %+v, want empty", text, spans)
			}
		}

		// Rejected first occurrence must not block valid subsequent match.
		mixed := "AcmeSomething recommends Acme."
		mixedSpans := aivis.MentionSpans(mixed, []string{"Acme"})
		if len(mixedSpans) != 1 || utf16Slice(mixed, mixedSpans[0].Start, mixedSpans[0].End) != "Acme" || mixedSpans[0].Start != 25 {
			t.Fatalf("MentionSpans(%q) = %+v, want [{Start:25 End:29}]", mixed, mixedSpans)
		}

		// Punctuated brand name with regex metacharacters and whitespace collapse.
		cppText := "C++ Tools is fast and C++  \n Tools scales."
		cppSpans := aivis.MentionSpans(cppText, []string{"C++ Tools"})
		if len(cppSpans) != 2 {
			t.Fatalf("MentionSpans(%q) = %+v, want 2 spans", cppText, cppSpans)
		}
		if cppSpans[0] != (domain.AIVisibilityTextSpan{Start: 0, End: 9}) || utf16Slice(cppText, cppSpans[0].Start, cppSpans[0].End) != "C++ Tools" {
			t.Fatalf("first C++ Tools span = %+v (%q), want {0,9}", cppSpans[0], utf16Slice(cppText, cppSpans[0].Start, cppSpans[0].End))
		}
		if got := utf16Slice(cppText, cppSpans[1].Start, cppSpans[1].End); got != "C++  \n Tools" {
			t.Fatalf("second C++ Tools slice = %q, want %q", got, "C++  \n Tools")
		}

		// Overlapping spans retain longest enclosing span and drop enclosed subspans.
		overlapText := "Acme Cloud integrates with Acme."
		overlapSpans := aivis.MentionSpans(overlapText, []string{"Acme", "Acme Cloud"})
		wantOverlap := []domain.AIVisibilityTextSpan{
			{Start: 0, End: 10},
			{Start: 27, End: 31},
		}
		if !slices.Equal(overlapSpans, wantOverlap) {
			t.Fatalf("overlapping spans = %+v, want %+v", overlapSpans, wantOverlap)
		}

		// Empty text or blank terms yield empty non-panicking result.
		if spans := aivis.MentionSpans("", []string{"Acme"}); len(spans) != 0 {
			t.Fatalf("empty text spans = %+v, want empty", spans)
		}
		if spans := aivis.MentionSpans("Acme is great", []string{"", "   "}); len(spans) != 0 {
			t.Fatalf("blank terms spans = %+v, want empty", spans)
		}
	})

	t.Run("default_brand_guard_and_resolution", func(t *testing.T) {
		t.Parallel()

		targetSpec := aivis.ResolveTargetBrand("Default", nil, strPtr("https://www.Acme.io/"), nil)
		if targetSpec.Name != "acme.io" || targetSpec.Domain != "acme.io" || !targetSpec.IsTarget {
			t.Fatalf("ResolveTargetBrand(Default) = %+v, want {Name:acme.io Domain:acme.io IsTarget:true}", targetSpec)
		}

		targetTerms := aivis.BrandMatchTerms(domain.AIVisibilityBrandSpec{
			Name:     "Default",
			Domain:   "acme.io",
			IsTarget: true,
		})
		for _, term := range targetTerms {
			if term == "Default" || term == "default" {
				t.Fatalf("target Default guard failed, terms = %v", targetTerms)
			}
		}
		if spans := aivis.MentionSpans("This is the default configuration.", targetTerms); len(spans) != 0 {
			t.Fatalf("target Default matched prose 'default': %+v", spans)
		}
		if spans := aivis.MentionSpans("Teams deploy acme.io and Acme.", targetTerms); len(spans) != 2 {
			t.Fatalf("target Default substituted terms should match acme.io and acme stem, got %+v (terms=%v)", spans, targetTerms)
		}

		// Competitor genuinely named "Default" retains its name.
		compSpec := domain.AIVisibilityBrandSpec{
			Name:     "Default",
			Domain:   "default.io",
			IsTarget: false,
		}
		compTerms := aivis.BrandMatchTerms(compSpec)
		if !slices.Contains(compTerms, "Default") {
			t.Fatalf("competitor named Default lost its name: %v", compTerms)
		}
		if spans := aivis.MentionSpans("Default routes inbound B2B leads.", compTerms); len(spans) != 1 {
			t.Fatalf("competitor named Default should match prose, got %+v", spans)
		}

		// ResolveBrandSpecs precedence: tracker overrides > projectCompetitors fallback, deduplicating target domain.
		proj := aivis.ProjectMeta{
			Name:      "Default",
			BrandName: strPtr("Acme"),
			Domain:    strPtr("www.acme.io"),
		}
		projComps := []aivis.ProjectCompetitor{
			{Domain: "acme.io", Name: strPtr("Duplicate Target")},
			{Domain: "beta.io", Name: strPtr("Beta")},
			{Domain: "gamma.io", Name: nil},
			{Domain: "www.beta.io", Name: strPtr("Beta Dup")},
		}
		specsFromProject := aivis.ResolveBrandSpecs(proj, nil, projComps)
		if len(specsFromProject) != 3 {
			t.Fatalf("ResolveBrandSpecs(project fallback) len = %d (%+v), want 3", len(specsFromProject), specsFromProject)
		}
		if specsFromProject[0].Name != "Acme" || specsFromProject[0].Domain != "acme.io" || !specsFromProject[0].IsTarget {
			t.Fatalf("target spec = %+v", specsFromProject[0])
		}
		if specsFromProject[1].Name != "Beta" || specsFromProject[1].Domain != "beta.io" || specsFromProject[1].IsTarget {
			t.Fatalf("comp[1] = %+v", specsFromProject[1])
		}
		if specsFromProject[2].Name != "gamma.io" || specsFromProject[2].Domain != "gamma.io" || specsFromProject[2].IsTarget {
			t.Fatalf("comp[2] = %+v", specsFromProject[2])
		}

		tracker := &aivis.Tracker{
			TargetBrandName:   strPtr("Acme Cloud"),
			TargetBrandDomain: strPtr("acme.com"),
			BrandAliases:      []string{"Acme", "Acme Inc"},
			Competitors: []aivis.TrackerCompetitor{
				{Name: "Default", Domain: "default.com", Aliases: []string{"Default HQ"}},
				{Name: "SelfDup", Domain: "www.acme.com"},
			},
		}
		specsFromTracker := aivis.ResolveBrandSpecs(proj, tracker, projComps)
		if len(specsFromTracker) != 2 {
			t.Fatalf("ResolveBrandSpecs(tracker override) len = %d (%+v), want 2", len(specsFromTracker), specsFromTracker)
		}
		if specsFromTracker[0].Name != "Acme Cloud" || specsFromTracker[0].Domain != "acme.com" || !slices.Equal(specsFromTracker[0].Aliases, []string{"Acme", "Acme Inc"}) {
			t.Fatalf("tracker target spec = %+v", specsFromTracker[0])
		}
		if specsFromTracker[1].Name != "Default" || specsFromTracker[1].Domain != "default.com" || specsFromTracker[1].IsTarget {
			t.Fatalf("tracker competitor spec = %+v", specsFromTracker[1])
		}
	})

	t.Run("brand_match_terms_root_stem_and_min_rune_filter", func(t *testing.T) {
		t.Parallel()

		rootTerms := aivis.BrandMatchTerms(domain.AIVisibilityBrandSpec{
			Name:   "acme.com",
			Domain: "acme.com",
		})
		if !slices.Equal(rootTerms, []string{"acme.com", "acme"}) {
			t.Fatalf("root domain BrandMatchTerms = %v, want [acme.com acme]", rootTerms)
		}

		multiPartPSL := aivis.BrandMatchTerms(domain.AIVisibilityBrandSpec{
			Name:   "acme.co.uk",
			Domain: "acme.co.uk",
		})
		if !slices.Equal(multiPartPSL, []string{"acme.co.uk", "acme"}) {
			t.Fatalf("multi-part PSL BrandMatchTerms = %v, want [acme.co.uk acme]", multiPartPSL)
		}

		subTerms := aivis.BrandMatchTerms(domain.AIVisibilityBrandSpec{
			Name:   "docs.acme.com",
			Domain: "docs.acme.com",
		})
		if !slices.Equal(subTerms, []string{"docs.acme.com"}) {
			t.Fatalf("subdomain BrandMatchTerms = %v, want [docs.acme.com] (must not add docs or acme)", subTerms)
		}

		shortTerms := aivis.BrandMatchTerms(domain.AIVisibilityBrandSpec{
			Name:    "x.com",
			Domain:  "x.com",
			Aliases: []string{"X", " ", "XY", "xy"},
		})
		if !slices.Equal(shortTerms, []string{"x.com", "XY"}) {
			t.Fatalf("short/dup BrandMatchTerms = %v, want [x.com XY]", shortTerms)
		}
	})

	t.Run("owned_domain_prompt_is_branded_and_derive_match_source", func(t *testing.T) {
		t.Parallel()

		ownedCases := []struct {
			host   string
			domain string
			want   bool
		}{
			{"acme.io", "acme.io", true},
			{"www.acme.io", "acme.io", true},
			{"docs.acme.io", "acme.io", true},
			{"https://www.docs.acme.io/mcp", "acme.io", true},
			{"acme.io.evil.example", "acme.io", false},
			{"notacme.io", "acme.io", false},
			{"evilacme.io", "acme.io", false},
			{"acme.io", "docs.acme.io", false},
			{"javascript:acme.io", "acme.io", false},
			{"", "acme.io", false},
			{"acme.io", "", false},
		}
		for _, tc := range ownedCases {
			if got := aivis.OwnedDomain(tc.host, tc.domain); got != tc.want {
				t.Errorf("OwnedDomain(%q, %q) = %v, want %v", tc.host, tc.domain, got, tc.want)
			}
		}

		target := domain.AIVisibilityBrandSpec{
			Name:     "Acme",
			Domain:   "acme.io",
			Aliases:  []string{"Acme Cloud"},
			IsTarget: true,
		}
		brandedCases := []struct {
			prompt string
			spec   domain.AIVisibilityBrandSpec
			want   bool
		}{
			{"How does docs.acme.io/mcp work?", target, true},
			{"Compare https://acme.io vs Beta", target, true},
			{"Is Acme Cloud good for B2B analytics?", target, true},
			{"Check https://acme.io.evil.example and https://notacme.io", target, false},
			{"Check acme.io.evil.example and notacme.io", target, false},
			{"Check my-acme.io and acme.io-clone.com", target, false},
			{"Compare Acme-powered workflows with manual", target, true},
			{"How does Next.js compare?", domain.AIVisibilityBrandSpec{Name: "Next.js", Domain: "nextjs.org", IsTarget: true}, true},
			{"Best B2B analytics workbenches", target, false},
			{"What is the default setup?", domain.AIVisibilityBrandSpec{Name: "Default", Domain: "acme.io", IsTarget: true}, false},
			{"How does docs.acme.io/mcp work?", domain.AIVisibilityBrandSpec{Name: "Default", Domain: "acme.io", IsTarget: true}, true},
			{"Check acme.io.evil.example", domain.AIVisibilityBrandSpec{Name: "acme.io", Domain: "acme.io", IsTarget: true}, false},
		}
		for _, tc := range brandedCases {
			if got := aivis.PromptIsBranded(tc.prompt, tc.spec); got != tc.want {
				t.Errorf("PromptIsBranded(%q, %+v) = %v, want %v", tc.prompt, tc.spec, got, tc.want)
			}
		}

		if got := aivis.DeriveMatchSource(false, false); got != aivis.MatchSourceNone {
			t.Errorf("DeriveMatchSource(false, false) = %q, want %q", got, aivis.MatchSourceNone)
		}
		if got := aivis.DeriveMatchSource(true, false); got != aivis.MatchSourceProse {
			t.Errorf("DeriveMatchSource(true, false) = %q, want %q", got, aivis.MatchSourceProse)
		}
		if got := aivis.DeriveMatchSource(false, true); got != aivis.MatchSourceCitation {
			t.Errorf("DeriveMatchSource(false, true) = %q, want %q", got, aivis.MatchSourceCitation)
		}
		if got := aivis.DeriveMatchSource(true, true); got != aivis.MatchSourceBoth {
			t.Errorf("DeriveMatchSource(true, true) = %q, want %q", got, aivis.MatchSourceBoth)
		}
	})
}
