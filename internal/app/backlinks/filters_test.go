package backlinks

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

func marshalJSONNoEscape(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("json encode failed: %v", err)
	}
	return strings.TrimSpace(buf.String())
}

// matchSQLLike evaluates a SQL LIKE/ILIKE pattern with backslash ('\') escape semantics.
func matchSQLLike(value, pattern string, caseInsensitive bool) bool {
	if caseInsensitive {
		value = strings.ToLower(value)
		pattern = strings.ToLower(pattern)
	}
	valRunes := []rune(value)

	type token struct {
		kind byte // 'L' literal, '%' any sequence, '_' any single rune
		ch   rune
	}
	var tokens []token
	patRunes := []rune(pattern)
	for i := 0; i < len(patRunes); i++ {
		switch patRunes[i] {
		case '\\':
			if i+1 < len(patRunes) {
				i++
				tokens = append(tokens, token{kind: 'L', ch: patRunes[i]})
			} else {
				tokens = append(tokens, token{kind: 'L', ch: '\\'})
			}
		case '%':
			tokens = append(tokens, token{kind: '%'})
		case '_':
			tokens = append(tokens, token{kind: '_'})
		default:
			tokens = append(tokens, token{kind: 'L', ch: patRunes[i]})
		}
	}

	// DP over (token index, value index).
	m, n := len(tokens), len(valRunes)
	dp := make([][]bool, m+1)
	for i := range dp {
		dp[i] = make([]bool, n+1)
	}
	dp[0][0] = true
	for i := 1; i <= m; i++ {
		if tokens[i-1].kind == '%' {
			dp[i][0] = dp[i-1][0]
		}
		for j := 1; j <= n; j++ {
			switch tokens[i-1].kind {
			case '%':
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
			case '_':
				dp[i][j] = dp[i-1][j-1]
			case 'L':
				dp[i][j] = dp[i-1][j-1] && tokens[i-1].ch == valRunes[j-1]
			}
		}
	}
	return dp[m][n]
}

// evalLikeFilter evaluates a DataForSEO filter expression consisting of like/ilike/not_ilike
// clauses joined by "and"/"or" against a single string field value.
func evalLikeFilter(t *testing.T, expr any, wantField, value string) bool {
	t.Helper()

	items, ok := expr.([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("unexpected filter expression type/empty: %#v", expr)
	}
	if len(items) == 3 {
		if field, ok0 := items[0].(string); ok0 {
			if op, ok1 := items[1].(string); ok1 && op != "and" && op != "or" {
				if field != wantField {
					t.Fatalf("leaf field = %q, want %q", field, wantField)
				}
				pattern, ok2 := items[2].(string)
				if !ok2 {
					t.Fatalf("leaf pattern is not string: %#v", items[2])
				}
				switch op {
				case "like":
					return matchSQLLike(value, pattern, false)
				case "ilike":
					return matchSQLLike(value, pattern, true)
				case "not_ilike":
					return !matchSQLLike(value, pattern, true)
				default:
					t.Fatalf("unsupported operator in evalLikeFilter: %q", op)
				}
			}
		}
	}

	result := evalLikeFilter(t, items[0], wantField, value)
	for i := 1; i < len(items); i += 2 {
		op, ok := items[i].(string)
		if !ok || i+1 >= len(items) {
			t.Fatalf("malformed compound expression at index %d: %#v", i, items)
		}
		rhs := evalLikeFilter(t, items[i+1], wantField, value)
		switch op {
		case "and":
			result = result && rhs
		case "or":
			result = result || rhs
		default:
			t.Fatalf("unexpected logical operator %q", op)
		}
	}
	return result
}

func TestCountFilterConditions(t *testing.T) {
	t.Parallel()

	if got := CountFilterConditions(nil); got != 0 {
		t.Fatalf("CountFilterConditions(nil) = %d, want 0", got)
	}
	if got := CountFilterConditions([]any{}); got != 0 {
		t.Fatalf("CountFilterConditions(empty) = %d, want 0", got)
	}

	single := []any{"backlinks_spam_score", "<=", 40}
	if got := CountFilterConditions(single); got != 1 {
		t.Fatalf("CountFilterConditions(single) = %d, want 1", got)
	}

	spamOr := []any{
		[]any{"backlink_spam_score", "<", 40},
		"or",
		[]any{"backlink_spam_score", "=", nil},
	}
	if got := CountFilterConditions(spamOr); got != 2 {
		t.Fatalf("CountFilterConditions(spamOr) = %d, want 2", got)
	}

	nested := []any{
		BuildSubfolderFilter("url_to", "example.com", "/blog"),
		"and",
		spamOr,
		"and",
		[]any{"dofollow", "=", true},
	}
	if got := CountFilterConditions(nested); got != 7 {
		t.Fatalf("CountFilterConditions(nested) = %d, want 7", got)
	}
}

func TestBuildBacklinksFilter_SpamPushdownAnd8ConditionCap(t *testing.T) {
	t.Parallel()

	subdomainsTarget, err := NormalizeTarget("example.com", "subdomains")
	if err != nil {
		t.Fatalf("NormalizeTarget failed: %v", err)
	}
	subfolderTarget, err := NormalizeTarget("https://example.com/blog", "subfolder")
	if err != nil {
		t.Fatalf("NormalizeTarget subfolder failed: %v", err)
	}

	t.Run("hideSpam true emits exact 2-condition OR pushdown", func(t *testing.T) {
		t.Parallel()

		expr, count, err := BuildBacklinksFilter(subdomainsTarget, true, BacklinksListFilter{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []any{
			[]any{"backlink_spam_score", "<", DefaultSpamThreshold},
			"or",
			[]any{"backlink_spam_score", "=", nil},
		}
		if count != 2 || !reflect.DeepEqual(expr, want) {
			t.Fatalf("BuildBacklinksFilter(hideSpam=true) = (%#v, %d), want (%#v, 2)", expr, count, want)
		}
		const wantJSON = `[["backlink_spam_score","<",40],"or",["backlink_spam_score","=",null]]`
		if gotJSON := marshalJSONNoEscape(t, expr); gotJSON != wantJSON {
			t.Fatalf("backlinks spam filter JSON = %s, want %s", gotJSON, wantJSON)
		}
	})

	t.Run("hideSpam false with no filters emits nil count 0", func(t *testing.T) {
		t.Parallel()

		expr, count, err := BuildBacklinksFilter(subdomainsTarget, false, BacklinksListFilter{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if expr != nil || count != 0 {
			t.Fatalf("BuildBacklinksFilter(hideSpam=false) = (%#v, %d), want (nil, 0)", expr, count)
		}
	})

	t.Run("exact 8 conditions accepted and 9 conditions rejected", func(t *testing.T) {
		t.Parallel()

		// subfolder (4) + hideSpam (2) + minDomainRank (1) + linkType (1) = 8
		f8 := BacklinksListFilter{
			MinDomainRank: intPtr(25),
			LinkType:      "dofollow",
		}
		expr, count, err := BuildBacklinksFilter(subfolderTarget, true, f8)
		if err != nil {
			t.Fatalf("expected 8 conditions to succeed, got error: %v", err)
		}
		if count != MaxFilterConditions || CountFilterConditions(expr) != MaxFilterConditions {
			t.Fatalf("count = %d (recount %d), want %d", count, CountFilterConditions(expr), MaxFilterConditions)
		}

		// Adding hideBroken => 9 conditions => rejected
		f9 := f8
		f9.HideBroken = true
		_, _, err = BuildBacklinksFilter(subfolderTarget, true, f9)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected domain.ErrValidation for 9 conditions, got %v", err)
		}
	})

	t.Run("all BacklinksListFilter fields emit exact DataForSEO clauses", func(t *testing.T) {
		t.Parallel()

		// Batch 1 (7 conditions): include (2), exclude (1), min/max domain rank (2), min/max link authority (2)
		expr1, count1, err := BuildBacklinksFilter(subdomainsTarget, false, BacklinksListFilter{
			Include:          "docs, blog",
			Exclude:          "directory",
			MinDomainRank:    intPtr(10),
			MaxDomainRank:    intPtr(90),
			MinLinkAuthority: intPtr(5),
			MaxLinkAuthority: intPtr(80),
		})
		if err != nil {
			t.Fatalf("batch 1 unexpected error: %v", err)
		}
		want1 := []any{
			[]any{
				[]any{"url_from", "ilike", "%docs%"},
				"or",
				[]any{"url_from", "ilike", "%blog%"},
			},
			"and",
			[]any{"url_from", "not_ilike", "%directory%"},
			"and",
			[]any{"domain_from_rank", ">=", 10},
			"and",
			[]any{"domain_from_rank", "<=", 90},
			"and",
			[]any{"rank", ">=", 5},
			"and",
			[]any{"rank", "<=", 80},
		}
		if count1 != 7 || !reflect.DeepEqual(expr1, want1) {
			t.Fatalf("batch 1 =\n  (%#v, %d)\nwant:\n  (%#v, 7)", expr1, count1, want1)
		}

		// Batch 2 (6 conditions): min/max spam score (2), link_type nofollow (1), hide_lost (1), hide_broken (1), domain_from (1)
		expr2, count2, err := BuildBacklinksFilter(subdomainsTarget, false, BacklinksListFilter{
			MinSpamScore: intPtr(0),
			MaxSpamScore: intPtr(30),
			LinkType:     "nofollow",
			HideLost:     true,
			HideBroken:   true,
			DomainFrom:   "https://www.Partner.Example.ORG/article",
		})
		if err != nil {
			t.Fatalf("batch 2 unexpected error: %v", err)
		}
		want2 := []any{
			[]any{"backlink_spam_score", ">=", 0},
			"and",
			[]any{"backlink_spam_score", "<=", 30},
			"and",
			[]any{"dofollow", "=", false},
			"and",
			[]any{"is_lost", "=", false},
			"and",
			[]any{"is_broken", "=", false},
			"and",
			[]any{"domain_from", "=", "partner.example.org"},
		}
		if count2 != 6 || !reflect.DeepEqual(expr2, want2) {
			t.Fatalf("batch 2 =\n  (%#v, %d)\nwant:\n  (%#v, 6)", expr2, count2, want2)
		}

		// Dofollow emits true
		expr3, count3, err := BuildBacklinksFilter(subdomainsTarget, false, BacklinksListFilter{
			LinkType: "dofollow",
		})
		if err != nil {
			t.Fatalf("dofollow unexpected error: %v", err)
		}
		if count3 != 1 || !reflect.DeepEqual(expr3, []any{"dofollow", "=", true}) {
			t.Fatalf("dofollow = (%#v, %d), want ([\"dofollow\", \"=\", true], 1)", expr3, count3)
		}
	})

	t.Run("validation rejects invalid link_type, domain_from, inverted ranges, and out-of-range bounds", func(t *testing.T) {
		t.Parallel()

		invalidFilters := []struct {
			name   string
			target NormalizedTarget
			filter BacklinksListFilter
		}{
			{name: "invalid link_type", target: subdomainsTarget, filter: BacklinksListFilter{LinkType: "sponsored"}},
			{name: "inverted domain rank", target: subdomainsTarget, filter: BacklinksListFilter{MinDomainRank: intPtr(60), MaxDomainRank: intPtr(20)}},
			{name: "inverted link authority", target: subdomainsTarget, filter: BacklinksListFilter{MinLinkAuthority: intPtr(50), MaxLinkAuthority: intPtr(10)}},
			{name: "inverted spam score", target: subdomainsTarget, filter: BacklinksListFilter{MinSpamScore: intPtr(40), MaxSpamScore: intPtr(10)}},
			{name: "negative domain rank", target: subdomainsTarget, filter: BacklinksListFilter{MinDomainRank: intPtr(-1)}},
			{name: "domain rank over 100", target: subdomainsTarget, filter: BacklinksListFilter{MaxDomainRank: intPtr(101)}},
			{name: "negative link authority", target: subdomainsTarget, filter: BacklinksListFilter{MinLinkAuthority: intPtr(-1)}},
			{name: "link authority over 100", target: subdomainsTarget, filter: BacklinksListFilter{MaxLinkAuthority: intPtr(101)}},
			{name: "negative spam score", target: subdomainsTarget, filter: BacklinksListFilter{MinSpamScore: intPtr(-1)}},
			{name: "spam score over 100", target: subdomainsTarget, filter: BacklinksListFilter{MaxSpamScore: intPtr(101)}},
			{name: "invalid domain_from IP", target: subdomainsTarget, filter: BacklinksListFilter{DomainFrom: "127.0.0.1"}},
			{name: "invalid domain_from fake TLD", target: subdomainsTarget, filter: BacklinksListFilter{DomainFrom: "bad.por"}},
			{name: "subfolder missing path", target: NormalizedTarget{Scope: ScopeSubfolder, Host: "example.com", Path: ""}, filter: BacklinksListFilter{}},
		}

		for _, tc := range invalidFilters {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, _, err := BuildBacklinksFilter(tc.target, false, tc.filter)
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected domain.ErrValidation for %s, got %v", tc.name, err)
				}
			})
		}
	})
}

func TestBuildReferringDomainsFilter_SpamPushdownAndCap(t *testing.T) {
	t.Parallel()

	t.Run("hideSpam true emits exact 1-condition plural pushdown", func(t *testing.T) {
		t.Parallel()

		expr, count, err := BuildReferringDomainsFilter(true, ReferringDomainsFilter{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []any{"backlinks_spam_score", "<=", DefaultSpamThreshold}
		if count != 1 || !reflect.DeepEqual(expr, want) {
			t.Fatalf("BuildReferringDomainsFilter(hideSpam=true) = (%#v, %d), want (%#v, 1)", expr, count, want)
		}
		const wantJSON = `["backlinks_spam_score","<=",40]`
		if gotJSON := marshalJSONNoEscape(t, expr); gotJSON != wantJSON {
			t.Fatalf("referring domains spam filter JSON = %s, want %s", gotJSON, wantJSON)
		}
	})

	t.Run("hideSpam false with empty filters emits nil count 0", func(t *testing.T) {
		t.Parallel()

		expr, count, err := BuildReferringDomainsFilter(false, ReferringDomainsFilter{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if expr != nil || count != 0 {
			t.Fatalf("got (%#v, %d), want (nil, 0)", expr, count)
		}
	})

	t.Run("all ReferringDomainsFilter fields emit exact clauses up to 8 conditions", func(t *testing.T) {
		t.Parallel()

		// hideSpam (1) + include (1) + exclude (1) + min/max backlinks (2) + min/max rank (2) + max spam (1) = 8
		expr, count, err := BuildReferringDomainsFilter(true, ReferringDomainsFilter{
			Include:      "partner",
			Exclude:      "spam",
			MinBacklinks: int64Ptr(5),
			MaxBacklinks: int64Ptr(500),
			MinRank:      intPtr(10),
			MaxRank:      intPtr(95),
			MaxSpamScore: intPtr(25),
		})
		if err != nil {
			t.Fatalf("unexpected error for 8 conditions: %v", err)
		}
		want := []any{
			[]any{"backlinks_spam_score", "<=", DefaultSpamThreshold},
			"and",
			[]any{"domain", "ilike", "%partner%"},
			"and",
			[]any{"domain", "not_ilike", "%spam%"},
			"and",
			[]any{"backlinks", ">=", int64(5)},
			"and",
			[]any{"backlinks", "<=", int64(500)},
			"and",
			[]any{"rank", ">=", 10},
			"and",
			[]any{"rank", "<=", 95},
			"and",
			[]any{"backlinks_spam_score", "<=", 25},
		}
		if count != 8 || !reflect.DeepEqual(expr, want) {
			t.Fatalf("got (%#v, %d), want (%#v, 8)", expr, count, want)
		}

		// Adding MinSpamScore pushes count to 9 => rejected
		_, _, err = BuildReferringDomainsFilter(true, ReferringDomainsFilter{
			Include:      "partner",
			Exclude:      "spam",
			MinBacklinks: int64Ptr(5),
			MaxBacklinks: int64Ptr(500),
			MinRank:      intPtr(10),
			MaxRank:      intPtr(95),
			MinSpamScore: intPtr(0),
			MaxSpamScore: intPtr(25),
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected domain.ErrValidation for 9 conditions, got %v", err)
		}
	})

	t.Run("rejects inverted ranges and invalid bounds", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name   string
			filter ReferringDomainsFilter
		}{
			{name: "inverted backlinks", filter: ReferringDomainsFilter{MinBacklinks: int64Ptr(100), MaxBacklinks: int64Ptr(10)}},
			{name: "negative backlinks", filter: ReferringDomainsFilter{MinBacklinks: int64Ptr(-1)}},
			{name: "inverted rank", filter: ReferringDomainsFilter{MinRank: intPtr(80), MaxRank: intPtr(20)}},
			{name: "rank over 100", filter: ReferringDomainsFilter{MaxRank: intPtr(101)}},
			{name: "inverted spam score", filter: ReferringDomainsFilter{MinSpamScore: intPtr(30), MaxSpamScore: intPtr(10)}},
			{name: "negative spam score", filter: ReferringDomainsFilter{MinSpamScore: intPtr(-5)}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, _, err := BuildReferringDomainsFilter(false, tc.filter)
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected domain.ErrValidation for %s, got %v", tc.name, err)
				}
			})
		}
	})
}

func TestBuildSubfolderFilter_WildcardEscapingAndSiblingExclusion(t *testing.T) {
	t.Parallel()

	t.Run("blog prefix emits 4 like clauses and excludes sibling /blogging", func(t *testing.T) {
		t.Parallel()

		got := BuildSubfolderFilter("url_to", "example.com", "/blog")
		want := []any{
			[]any{"url_to", "like", "%://example.com/blog"},
			"or",
			[]any{"url_to", "like", "%://example.com/blog/%"},
			"or",
			[]any{"url_to", "like", "%://www.example.com/blog"},
			"or",
			[]any{"url_to", "like", "%://www.example.com/blog/%"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("BuildSubfolderFilter =\n  %#v\nwant:\n  %#v", got, want)
		}
		if count := CountFilterConditions(got); count != 4 {
			t.Fatalf("CountFilterConditions = %d, want 4", count)
		}

		matches := []string{
			"http://example.com/blog",
			"https://example.com/blog",
			"http://example.com/blog/",
			"https://example.com/blog/post",
			"http://www.example.com/blog",
			"https://www.example.com/blog/post",
			"https://www.example.com/blog/2026/release",
		}
		for _, u := range matches {
			if !evalLikeFilter(t, got, "url_to", u) {
				t.Errorf("expected %q to MATCH /blog subfolder filter", u)
			}
		}

		nonMatches := []string{
			"https://example.com/blogging",
			"http://www.example.com/blogging/post",
			"https://example.com/blog-2",
			"https://example.com/docs/blog",
			"https://blog.example.com/blog",
		}
		for _, u := range nonMatches {
			if evalLikeFilter(t, got, "url_to", u) {
				t.Errorf("expected %q NOT to match /blog subfolder filter", u)
			}
		}
	})

	t.Run("escapes %, _, and backslash in subfolder paths", func(t *testing.T) {
		t.Parallel()

		got := BuildSubfolderFilter("url_to", "example.com", "/docs/v1_0/100%25-guide/")
		want := []any{
			[]any{"url_to", "like", `%://example.com/docs/v1\_0/100\%25-guide`},
			"or",
			[]any{"url_to", "like", `%://example.com/docs/v1\_0/100\%25-guide/%`},
			"or",
			[]any{"url_to", "like", `%://www.example.com/docs/v1\_0/100\%25-guide`},
			"or",
			[]any{"url_to", "like", `%://www.example.com/docs/v1\_0/100\%25-guide/%`},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("BuildSubfolderFilter escaped =\n  %#v\nwant:\n  %#v", got, want)
		}

		if !evalLikeFilter(t, got, "url_to", "https://example.com/docs/v1_0/100%25-guide") {
			t.Errorf("expected exact escaped path to match")
		}
		if !evalLikeFilter(t, got, "url_to", "https://www.example.com/docs/v1_0/100%25-guide/intro") {
			t.Errorf("expected child under escaped path to match")
		}
		if evalLikeFilter(t, got, "url_to", "https://example.com/docs/v1X0/100%25-guide") {
			t.Errorf("expected unescaped underscore wildcard spoof NOT to match")
		}
		if evalLikeFilter(t, got, "url_to", "https://example.com/docs/v1_0/100XYZ25-guide") {
			t.Errorf("expected unescaped percent wildcard spoof NOT to match")
		}
		if evalLikeFilter(t, got, "url_to", "https://example.com/docs/v1_0/100%25-guides") {
			t.Errorf("expected sibling suffix NOT to match")
		}

		// Backslash in path escapes to \\
		bs := BuildSubfolderFilter("url", "example.com", `/a\b`)
		wantBS := `%://example.com/a\\b`
		if bs[0].([]any)[2] != wantBS {
			t.Fatalf("backslash escaped pattern = %q, want %q", bs[0].([]any)[2], wantBS)
		}
		if !evalLikeFilter(t, bs, "url", `https://example.com/a\b/page`) {
			t.Errorf("expected literal backslash path to match")
		}
		if evalLikeFilter(t, bs, "url", `https://example.com/ab/page`) {
			t.Errorf("expected missing backslash NOT to match")
		}
	})

	t.Run("escapes %, _, and backslash and sanitizes NUL in include and exclude terms", func(t *testing.T) {
		t.Parallel()

		target, err := NormalizeTarget("example.com", "subdomains")
		if err != nil {
			t.Fatalf("NormalizeTarget failed: %v", err)
		}

		expr, count, err := BuildBacklinksFilter(target, false, BacklinksListFilter{
			Include: "100%_test\\dir,  \x00 , guide\x00s",
			Exclude: "bad_100%\\spam",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []any{
			[]any{
				[]any{"url_from", "ilike", `%100\%\_test\\dir%`},
				"or",
				[]any{"url_from", "ilike", `%guides%`},
			},
			"and",
			[]any{"url_from", "not_ilike", `%bad\_100\%\\spam%`},
		}
		if count != 3 || !reflect.DeepEqual(expr, want) {
			t.Fatalf("escaped include/exclude =\n  (%#v, %d)\nwant:\n  (%#v, 3)", expr, count, want)
		}

		if !evalLikeFilter(t, expr, "url_from", `https://partner.example.org/100%_test\dir/post`) {
			t.Errorf("expected literal metacharacter URL to match")
		}
		if evalLikeFilter(t, expr, "url_from", `https://partner.example.org/100XYtest\dir/post`) {
			t.Errorf("expected wildcard-spoofed URL NOT to match")
		}
		if evalLikeFilter(t, expr, "url_from", `https://partner.example.org/guides/bad_100%\spam`) {
			t.Errorf("expected excluded literal metacharacter URL NOT to match")
		}
	})
}

func TestBuildTopPagesFilter_SubfolderAndUserFilters(t *testing.T) {
	t.Parallel()

	subdomainsTarget, err := NormalizeTarget("example.com", "subdomains")
	if err != nil {
		t.Fatalf("NormalizeTarget failed: %v", err)
	}
	subfolderTarget, err := NormalizeTarget("https://example.com/docs", "subfolder")
	if err != nil {
		t.Fatalf("NormalizeTarget subfolder failed: %v", err)
	}

	t.Run("subdomains empty filter returns nil count 0", func(t *testing.T) {
		t.Parallel()

		expr, count, err := BuildTopPagesFilter(subdomainsTarget, TopPagesFilter{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if expr != nil || count != 0 {
			t.Fatalf("got (%#v, %d), want (nil, 0)", expr, count)
		}
	})

	t.Run("subfolder prepends 4-clause url prefix filter and enforces 8-condition cap", func(t *testing.T) {
		t.Parallel()

		// subfolder (4) + include (1) + exclude (1) + min_backlinks (1) + min_rank (1) = 8
		expr, count, err := BuildTopPagesFilter(subfolderTarget, TopPagesFilter{
			Include:      "api_v1",
			Exclude:      "legacy%old",
			MinBacklinks: int64Ptr(10),
			MinRank:      intPtr(15),
		})
		if err != nil {
			t.Fatalf("expected 8 conditions to succeed, got %v", err)
		}
		want := []any{
			BuildSubfolderFilter("url", "example.com", "/docs"),
			"and",
			[]any{"url", "ilike", `%api\_v1%`},
			"and",
			[]any{"url", "not_ilike", `%legacy\%old%`},
			"and",
			[]any{"backlinks", ">=", int64(10)},
			"and",
			[]any{"rank", ">=", 15},
		}
		if count != 8 || !reflect.DeepEqual(expr, want) {
			t.Fatalf("got (%#v, %d), want (%#v, 8)", expr, count, want)
		}

		// Adding MinReferringDomains pushes count to 9 => rejected
		_, _, err = BuildTopPagesFilter(subfolderTarget, TopPagesFilter{
			Include:             "api_v1",
			Exclude:             "legacy%old",
			MinBacklinks:        int64Ptr(10),
			MinReferringDomains: int64Ptr(3),
			MinRank:             intPtr(15),
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected domain.ErrValidation for 9 conditions, got %v", err)
		}
	})

	t.Run("all TopPagesFilter numeric fields and validation errors", func(t *testing.T) {
		t.Parallel()

		expr, count, err := BuildTopPagesFilter(subdomainsTarget, TopPagesFilter{
			MinBacklinks:        int64Ptr(1),
			MaxBacklinks:        int64Ptr(1000),
			MinReferringDomains: int64Ptr(2),
			MaxReferringDomains: int64Ptr(200),
			MinRank:             intPtr(0),
			MaxRank:             intPtr(100),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []any{
			[]any{"backlinks", ">=", int64(1)},
			"and",
			[]any{"backlinks", "<=", int64(1000)},
			"and",
			[]any{"referring_domains", ">=", int64(2)},
			"and",
			[]any{"referring_domains", "<=", int64(200)},
			"and",
			[]any{"rank", ">=", 0},
			"and",
			[]any{"rank", "<=", 100},
		}
		if count != 6 || !reflect.DeepEqual(expr, want) {
			t.Fatalf("got (%#v, %d), want (%#v, 6)", expr, count, want)
		}

		invalidCases := []struct {
			name   string
			filter TopPagesFilter
		}{
			{name: "inverted backlinks", filter: TopPagesFilter{MinBacklinks: int64Ptr(50), MaxBacklinks: int64Ptr(10)}},
			{name: "negative backlinks", filter: TopPagesFilter{MinBacklinks: int64Ptr(-1)}},
			{name: "inverted referring domains", filter: TopPagesFilter{MinReferringDomains: int64Ptr(20), MaxReferringDomains: int64Ptr(5)}},
			{name: "negative referring domains", filter: TopPagesFilter{MinReferringDomains: int64Ptr(-1)}},
			{name: "inverted rank", filter: TopPagesFilter{MinRank: intPtr(60), MaxRank: intPtr(30)}},
			{name: "rank over 100", filter: TopPagesFilter{MaxRank: intPtr(101)}},
			{name: "negative rank", filter: TopPagesFilter{MinRank: intPtr(-1)}},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				_, _, err := BuildTopPagesFilter(subdomainsTarget, tc.filter)
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected domain.ErrValidation for %s, got %v", tc.name, err)
				}
			})
		}

		// Subfolder missing path rejected
		if _, _, err := BuildTopPagesFilter(NormalizedTarget{Scope: ScopeSubfolder, Host: "example.com"}, TopPagesFilter{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected domain.ErrValidation for subfolder with empty path, got %v", err)
		}
	})
}
