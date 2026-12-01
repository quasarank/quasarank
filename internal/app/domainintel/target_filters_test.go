package domainintel

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
)

func boolPtr(v bool) *bool          { return &v }
func intPtr(v int) *int             { return &v }
func float64Ptr(v float64) *float64 { return &v }
func scopePtr(s Scope) *Scope       { return &s }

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

// matchSQLLike evaluates a SQL LIKE/ILIKE pattern using backslash ('\') escape semantics.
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

// evalFilter evaluates a DataForSEO filter AST against a string field map.
func evalFilter(t *testing.T, expr any, row map[string]string) bool {
	t.Helper()

	items, ok := expr.([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("unexpected filter expression type/empty: %#v", expr)
	}
	if len(items) == 3 {
		if field, ok0 := items[0].(string); ok0 {
			if op, ok1 := items[1].(string); ok1 {
				lowerOp := strings.ToLower(op)
				if lowerOp != "and" && lowerOp != "or" {
					val := row[field]
					switch lowerOp {
					case "=":
						want, ok2 := items[2].(string)
						if !ok2 {
							t.Fatalf("leaf '=' value is not string: %#v", items[2])
						}
						return val == want
					case "in":
						list, ok2 := items[2].([]string)
						if !ok2 {
							t.Fatalf("leaf 'in' value is not []string: %#v", items[2])
						}
						for _, candidate := range list {
							if val == candidate {
								return true
							}
						}
						return false
					case "like":
						pat, ok2 := items[2].(string)
						if !ok2 {
							t.Fatalf("leaf 'like' pattern is not string: %#v", items[2])
						}
						return matchSQLLike(val, pat, false)
					case "ilike":
						pat, ok2 := items[2].(string)
						if !ok2 {
							t.Fatalf("leaf 'ilike' pattern is not string: %#v", items[2])
						}
						return matchSQLLike(val, pat, true)
					case "not_ilike":
						pat, ok2 := items[2].(string)
						if !ok2 {
							t.Fatalf("leaf 'not_ilike' pattern is not string: %#v", items[2])
						}
						return !matchSQLLike(val, pat, true)
					default:
						t.Fatalf("unsupported operator in evalFilter: %q", op)
					}
				}
			}
		}
	}

	result := evalFilter(t, items[0], row)
	for i := 1; i < len(items); i += 2 {
		op, ok := items[i].(string)
		if !ok || i+1 >= len(items) {
			t.Fatalf("malformed compound expression at index %d: %#v", i, items)
		}
		rhs := evalFilter(t, items[i+1], row)
		switch strings.ToLower(op) {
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

func TestParseScope(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		raw       string
		wantScope Scope
		wantOK    bool
		wantErr   bool
	}{
		{name: "empty", raw: "", wantScope: "", wantOK: false},
		{name: "whitespace only", raw: "   ", wantScope: "", wantOK: false},
		{name: "canonical subdomains", raw: "subdomains", wantScope: ScopeSubdomains, wantOK: true},
		{name: "canonical domain", raw: "domain", wantScope: ScopeDomain, wantOK: true},
		{name: "canonical subfolder", raw: "subfolder", wantScope: ScopeSubfolder, wantOK: true},
		{name: "canonical exact_url", raw: "exact_url", wantScope: ScopeExactURL, wantOK: true},
		{name: "wire alias url", raw: "url", wantScope: ScopeExactURL, wantOK: true},
		{name: "case insensitive trimmed url alias", raw: "  URL  ", wantScope: ScopeExactURL, wantOK: true},
		{name: "case insensitive SubFolder", raw: "SubFolder", wantScope: ScopeSubfolder, wantOK: true},
		{name: "case insensitive SUBDOMAINS", raw: "SUBDOMAINS", wantScope: ScopeSubdomains, wantOK: true},
		{name: "case insensitive Domain", raw: "Domain", wantScope: ScopeDomain, wantOK: true},
		{name: "case insensitive Exact_URL", raw: "Exact_URL", wantScope: ScopeExactURL, wantOK: true},
		{name: "unknown scope", raw: "apex", wantErr: true},
		{name: "unsupported alias host", raw: "host", wantErr: true},
		{name: "unsupported alias page", raw: "page", wantErr: true},
		{name: "control char NUL in scope", raw: "domain\x00", wantErr: true},
		{name: "control char newline in scope", raw: "url\n", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok, err := ParseScope(tc.raw)
			if tc.wantErr {
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("ParseScope(%q) err = %v, want domain.ErrValidation", tc.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseScope(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.wantScope || ok != tc.wantOK {
				t.Fatalf("ParseScope(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.wantScope, tc.wantOK)
			}
		})
	}
}

func TestParseResearchTarget_ScopesAliasesAndValidation(t *testing.T) {
	t.Parallel()

	const wantSubfolderMsg = "Add a path to use Subfolder (e.g. example.com/blog)"

	validCases := []struct {
		name                      string
		raw                       string
		requestedScope            *Scope
		includeSubdomainsFallback *bool
		want                      ResearchTarget
	}{
		{
			name: "root host defaults to subdomains",
			raw:  "Example.com",
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "example.com",
				Path:          "",
				Scope:         ScopeSubdomains,
				DisplayTarget: "example.com",
			},
		},
		{
			name: "root URL with www and trailing slash defaults to subdomains",
			raw:  "https://www.Example.com/",
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "",
				Scope:         ScopeSubdomains,
				DisplayTarget: "example.com",
			},
		},
		{
			name:                      "root host with includeSubdomainsFallback=false resolves to domain",
			raw:                       "https://www.Example.com/",
			includeSubdomainsFallback: boolPtr(false),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "",
				Scope:         ScopeDomain,
				DisplayTarget: "example.com",
			},
		},
		{
			name:                      "root host with includeSubdomainsFallback=true resolves to subdomains",
			raw:                       "example.com",
			includeSubdomainsFallback: boolPtr(true),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "example.com",
				Path:          "",
				Scope:         ScopeSubdomains,
				DisplayTarget: "example.com",
			},
		},
		{
			name:                      "non-root path defaults to subfolder even when includeSubdomainsFallback=false",
			raw:                       "https://www.example.com/blog/?utm=1#top",
			includeSubdomainsFallback: boolPtr(false),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "/blog",
				Scope:         ScopeSubfolder,
				DisplayTarget: "example.com/blog",
			},
		},
		{
			name:           "wire alias url resolves to exact_url and strips query fragment and trailing slash",
			raw:            "https://www.example.com/blog/?utm=1#top",
			requestedScope: scopePtr(Scope("url")),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "/blog",
				Scope:         ScopeExactURL,
				DisplayTarget: "example.com/blog",
			},
		},
		{
			name:           "root URL with exact_url keeps empty Path and renders slash in DisplayTarget",
			raw:            "https://www.example.com/?utm=1#top",
			requestedScope: scopePtr(ScopeExactURL),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "",
				Scope:         ScopeExactURL,
				DisplayTarget: "example.com/",
			},
		},
		{
			name:           "non-root path with explicit subdomains clears Path",
			raw:            "https://www.example.com/pricing?plan=pro#faq",
			requestedScope: scopePtr(ScopeSubdomains),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "",
				Scope:         ScopeSubdomains,
				DisplayTarget: "example.com",
			},
		},
		{
			name:           "non-root path with explicit domain clears Path",
			raw:            "https://example.com/docs/v1/",
			requestedScope: scopePtr(ScopeDomain),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "example.com",
				Path:          "",
				Scope:         ScopeDomain,
				DisplayTarget: "example.com",
			},
		},
		{
			name:           "percent-encoded subfolder path preserves casing and metacharacters",
			raw:            "https://www.example.com/docs/v1_0/100%25-guide/",
			requestedScope: scopePtr(ScopeSubfolder),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "www.example.com",
				Path:          "/docs/v1_0/100%25-guide",
				Scope:         ScopeSubfolder,
				DisplayTarget: "example.com/docs/v1_0/100%25-guide",
			},
		},
		{
			name: "managed private PSL domain accepted",
			raw:  "  https://acme.github.io/docs/  ",
			want: ResearchTarget{
				Hostname:      "acme.github.io",
				URLHostname:   "acme.github.io",
				Path:          "/docs",
				Scope:         ScopeSubfolder,
				DisplayTarget: "acme.github.io/docs",
			},
		},
		{
			name:           "max 2048 runes accepted",
			raw:            "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/")),
			requestedScope: scopePtr(ScopeExactURL),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "example.com",
				Path:          "/" + strings.Repeat("a", 2048-len("https://example.com/")),
				Scope:         ScopeExactURL,
				DisplayTarget: "example.com/" + strings.Repeat("a", 2048-len("https://example.com/")),
			},
		},
		{
			name:           "blank requestedScope pointer falls back to default scope",
			raw:            "example.com",
			requestedScope: scopePtr(Scope("")),
			want: ResearchTarget{
				Hostname:      "example.com",
				URLHostname:   "example.com",
				Path:          "",
				Scope:         ScopeSubdomains,
				DisplayTarget: "example.com",
			},
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseResearchTarget(tc.raw, tc.requestedScope, tc.includeSubdomainsFallback)
			if err != nil {
				t.Fatalf("ParseResearchTarget(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("ParseResearchTarget(%q) =\n  %+v\nwant:\n  %+v", tc.raw, got, tc.want)
			}
		})
	}

	errorCases := []struct {
		name           string
		raw            string
		requestedScope *Scope
		wantUserMsg    string
	}{
		{
			name:           "subfolder on bare domain rejected with exact message",
			raw:            "example.com",
			requestedScope: scopePtr(ScopeSubfolder),
			wantUserMsg:    wantSubfolderMsg,
		},
		{
			name:           "subfolder on root slash URL rejected with exact message",
			raw:            "https://example.com/",
			requestedScope: scopePtr(ScopeSubfolder),
			wantUserMsg:    wantSubfolderMsg,
		},
		{
			name:           "subfolder on root URL with query and fragment rejected with exact message",
			raw:            "https://example.com/?utm=1#top",
			requestedScope: scopePtr(ScopeSubfolder),
			wantUserMsg:    wantSubfolderMsg,
		},
		{
			name:           "invalid requestedScope rejected",
			raw:            "example.com",
			requestedScope: scopePtr(Scope("invalid")),
		},
		{
			name: "embedded userinfo with scheme rejected",
			raw:  "https://user:pass@example.com",
		},
		{
			name: "embedded userinfo without scheme rejected",
			raw:  "user:pass@example.com/docs",
		},
		{
			name: "IPv4 literal rejected",
			raw:  "127.0.0.1",
		},
		{
			name: "IPv4 URL rejected",
			raw:  "https://192.0.2.1/docs",
		},
		{
			name: "IPv6 literal rejected",
			raw:  "https://[::1]/docs",
		},
		{
			name: "localhost rejected",
			raw:  "localhost",
		},
		{
			name: "private suffix .local rejected",
			raw:  "app.local",
		},
		{
			name: "private suffix .internal rejected",
			raw:  "api.internal",
		},
		{
			name: "private suffix .localdomain rejected",
			raw:  "svc.localdomain",
		},
		{
			name: "private suffix .home.arpa rejected",
			raw:  "gw.home.arpa",
		},
		{
			name: "port rejected",
			raw:  "https://example.com:8443/docs",
		},
		{
			name: "bare host with port rejected",
			raw:  "example.com:8443",
		},
		{
			name: "non-http scheme ftp rejected",
			raw:  "ftp://example.com/docs",
		},
		{
			name: "non-http scheme javascript rejected",
			raw:  "javascript:alert(1)",
		},
		{
			name: "fake TLD example.por rejected",
			raw:  "example.por",
		},
		{
			name: "bare public suffix co.uk rejected",
			raw:  "co.uk",
		},
		{
			name: "NUL control char rejected",
			raw:  "example\x00.com",
		},
		{
			name: "newline control char rejected",
			raw:  "example.com\n",
		},
		{
			name: "tab control char rejected",
			raw:  "example.com\t",
		},
		{
			name: "DEL control char rejected",
			raw:  "example.com/blog\x7f",
		},
		{
			name: "empty input rejected",
			raw:  "",
		},
		{
			name: "whitespace only rejected",
			raw:  "   ",
		},
		{
			name: "over 2048 runes rejected",
			raw:  "https://example.com/" + strings.Repeat("a", 2049-len("https://example.com/")),
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseResearchTarget(tc.raw, tc.requestedScope, nil)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("ParseResearchTarget(%q) = (%+v, %v), want domain.ErrValidation", tc.raw, got, err)
			}
			if tc.wantUserMsg != "" {
				if msg := domain.UserMessage(err); msg != tc.wantUserMsg {
					t.Fatalf("UserMessage(err) = %q, want %q", msg, tc.wantUserMsg)
				}
			}
		})
	}
}

func TestHostMatchesDomain_ApexAndSubdomainBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		candidate string
		excluded  string
		want      bool
	}{
		{candidate: "example.com", excluded: "example.com", want: true},
		{candidate: "www.example.com", excluded: "example.com", want: true},
		{candidate: "docs.example.com", excluded: "www.example.com", want: true},
		{candidate: "example.com", excluded: "www.example.com", want: true},
		{candidate: "A.B.EXAMPLE.COM.", excluded: "Example.Com.", want: true},
		{candidate: "notexample.com", excluded: "example.com", want: false},
		{candidate: "example.com.evil.org", excluded: "example.com", want: false},
		{candidate: "example.com", excluded: "docs.example.com", want: false},
		{candidate: "", excluded: "example.com", want: false},
		{candidate: "example.com", excluded: "", want: false},
	}

	for _, tc := range cases {
		if got := HostMatchesDomain(tc.candidate, tc.excluded); got != tc.want {
			t.Errorf("HostMatchesDomain(%q, %q) = %v, want %v", tc.candidate, tc.excluded, got, tc.want)
		}
	}
}

func TestFilters_ScopeSlotCountsAndNoRegex(t *testing.T) {
	t.Parallel()

	if MaxDataForSEOFilterConditions != 8 {
		t.Fatalf("MaxDataForSEOFilterConditions = %d, want 8", MaxDataForSEOFilterConditions)
	}

	subdomainsTarget, err := ParseResearchTarget("https://example.com/", scopePtr(ScopeSubdomains), nil)
	if err != nil {
		t.Fatalf("ParseResearchTarget subdomains: %v", err)
	}
	domainTarget, err := ParseResearchTarget("https://example.com/", scopePtr(ScopeDomain), nil)
	if err != nil {
		t.Fatalf("ParseResearchTarget domain: %v", err)
	}
	subfolderTarget, err := ParseResearchTarget("https://example.com/blog/", scopePtr(ScopeSubfolder), nil)
	if err != nil {
		t.Fatalf("ParseResearchTarget subfolder: %v", err)
	}
	exactRootTarget, err := ParseResearchTarget("https://example.com/", scopePtr(ScopeExactURL), nil)
	if err != nil {
		t.Fatalf("ParseResearchTarget exact root: %v", err)
	}
	exactPathTarget, err := ParseResearchTarget("https://example.com/pricing/", scopePtr(ScopeExactURL), nil)
	if err != nil {
		t.Fatalf("ParseResearchTarget exact path: %v", err)
	}

	cases := []struct {
		name               string
		target             ResearchTarget
		wantRankedSlots    int
		wantRelevantSlots  int
		wantRelevantNonNil bool
	}{
		{name: "subdomains", target: subdomainsTarget, wantRankedSlots: 0, wantRelevantSlots: 0, wantRelevantNonNil: false},
		{name: "domain", target: domainTarget, wantRankedSlots: 1, wantRelevantSlots: 2, wantRelevantNonNil: true},
		{name: "subfolder", target: subfolderTarget, wantRankedSlots: 4, wantRelevantSlots: 4, wantRelevantNonNil: true},
		{name: "exact_url root", target: exactRootTarget, wantRankedSlots: 4, wantRelevantSlots: 4, wantRelevantNonNil: true},
		{name: "exact_url path", target: exactPathTarget, wantRankedSlots: 4, wantRelevantSlots: 4, wantRelevantNonNil: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rkScope := BuildRankedKeywordsScopeFilter(tc.target)
			if got := CountFilterConditions(rkScope); got != tc.wantRankedSlots {
				t.Errorf("RankedKeywords scope slots = %d, want %d (expr=%#v)", got, tc.wantRankedSlots, rkScope)
			}

			rpScope := BuildRelevantPagesScopeFilter(tc.target)
			if got := CountFilterConditions(rpScope); got != tc.wantRelevantSlots {
				t.Errorf("RelevantPages scope slots = %d, want %d (expr=%#v)", got, tc.wantRelevantSlots, rpScope)
			}

			encoded := marshalJSONNoEscape(t, rpScope)
			if strings.Contains(strings.ToLower(encoded), "regex") {
				t.Errorf("RelevantPages scope filter MUST NEVER contain regex, got: %s", encoded)
			}
			if tc.wantRelevantNonNil {
				if !strings.Contains(encoded, `"like"`) {
					t.Errorf("RelevantPages scope filter must contain \"like\", got: %s", encoded)
				}
			} else if len(rpScope) != 0 {
				t.Errorf("expected nil/empty RelevantPages scope filter for %s, got: %#v", tc.name, rpScope)
			}
		})
	}

	t.Run("CountFilterConditions skips and/or recursively across nested groups", func(t *testing.T) {
		t.Parallel()

		if got := CountFilterConditions(nil); got != 0 {
			t.Fatalf("CountFilterConditions(nil) = %d, want 0", got)
		}
		if got := CountFilterConditions([]any{}); got != 0 {
			t.Fatalf("CountFilterConditions(empty) = %d, want 0", got)
		}

		nested := []any{
			[]any{"ranked_serp_element.serp_item.domain", "in", []string{"example.com", "www.example.com"}},
			"AND",
			[]any{
				[]any{"keyword_data.keyword", "ilike", "%crm%"},
				"OR",
				[]any{
					[]any{"keyword_data.keyword", "ilike", "%b2b%"},
					"and",
					[]any{"keyword_data.keyword", "ilike", "%saas%"},
				},
			},
			"and",
			[]any{"keyword_data.keyword_info.search_volume", ">=", 100},
		}
		if got := CountFilterConditions(nested); got != 5 {
			t.Fatalf("CountFilterConditions(nested) = %d, want 5", got)
		}
	})

	t.Run("filter structs serialize with exact snake_case JSON tags", func(t *testing.T) {
		t.Parallel()

		rk := RankedKeywordsFilter{
			Include:           "crm",
			Exclude:           "free",
			MinVol:            intPtr(10),
			MaxVol:            intPtr(500),
			MinTraffic:        float64Ptr(1.5),
			MaxTraffic:        float64Ptr(99.5),
			MinCPC:            float64Ptr(0.5),
			MaxCPC:            float64Ptr(25.0),
			MinKD:             intPtr(5),
			MaxKD:             intPtr(80),
			MinRank:           intPtr(1),
			MaxRank:           intPtr(20),
			ExcludeBrandTerms: []string{"acme"},
		}
		var rkMap map[string]any
		if err := json.Unmarshal([]byte(marshalJSONNoEscape(t, rk)), &rkMap); err != nil {
			t.Fatalf("unmarshal RankedKeywordsFilter: %v", err)
		}
		wantRKKeys := []string{
			"include", "exclude", "min_vol", "max_vol", "min_traffic", "max_traffic",
			"min_cpc", "max_cpc", "min_kd", "max_kd", "min_rank", "max_rank", "exclude_brand_terms",
		}
		for _, k := range wantRKKeys {
			if _, ok := rkMap[k]; !ok {
				t.Errorf("RankedKeywordsFilter JSON missing key %q: %v", k, rkMap)
			}
		}

		rp := RelevantPagesFilter{
			Include:    "blog",
			Exclude:    "old",
			MinTraffic: float64Ptr(5),
			MaxTraffic: float64Ptr(500),
			MinVol:     intPtr(1),
			MaxVol:     intPtr(50),
		}
		var rpMap map[string]any
		if err := json.Unmarshal([]byte(marshalJSONNoEscape(t, rp)), &rpMap); err != nil {
			t.Fatalf("unmarshal RelevantPagesFilter: %v", err)
		}
		wantRPKeys := []string{"include", "exclude", "min_traffic", "max_traffic", "min_vol", "max_vol"}
		for _, k := range wantRPKeys {
			if _, ok := rpMap[k]; !ok {
				t.Errorf("RelevantPagesFilter JSON missing key %q: %v", k, rpMap)
			}
		}
	})
}

func TestFilters_WildcardEscapingSiblingExclusionRootExactURLAndCap(t *testing.T) {
	t.Parallel()

	const (
		fieldDomain      = "ranked_serp_element.serp_item.domain"
		fieldRelativeURL = "ranked_serp_element.serp_item.relative_url"
		fieldSerpURL     = "ranked_serp_element.serp_item.url"
		fieldETV         = "ranked_serp_element.serp_item.etv"
		fieldRank        = "ranked_serp_element.serp_item.rank_absolute"
		fieldKeyword     = "keyword_data.keyword"
		fieldSearchVol   = "keyword_data.keyword_info.search_volume"
		fieldCPC         = "keyword_data.keyword_info.cpc"
		fieldKD          = "keyword_data.keyword_properties.keyword_difficulty"
		fieldPageAddress = "page_address"
		fieldPageETV     = "metrics.organic.etv"
		fieldPageCount   = "metrics.organic.count"
	)

	t.Run("domain scope pins bare and www hosts without matching subdomains or lookalike hosts", func(t *testing.T) {
		t.Parallel()

		target, err := ParseResearchTarget("https://www.example.com/ignored", scopePtr(ScopeDomain), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}

		rkScope := BuildRankedKeywordsScopeFilter(target)
		wantRK := []any{fieldDomain, "in", []string{"example.com", "www.example.com"}}
		if !reflect.DeepEqual(rkScope, wantRK) {
			t.Fatalf("BuildRankedKeywordsScopeFilter(domain) = %#v, want %#v", rkScope, wantRK)
		}
		if !evalFilter(t, rkScope, map[string]string{fieldDomain: "example.com"}) ||
			!evalFilter(t, rkScope, map[string]string{fieldDomain: "www.example.com"}) {
			t.Errorf("expected bare and www hosts to match domain scope")
		}
		if evalFilter(t, rkScope, map[string]string{fieldDomain: "docs.example.com"}) {
			t.Errorf("expected subdomain NOT to match domain scope")
		}

		rpScope := BuildRelevantPagesScopeFilter(target)
		wantRP := []any{
			[]any{fieldPageAddress, "like", "%://example.com/%"},
			"or",
			[]any{fieldPageAddress, "like", "%://www.example.com/%"},
		}
		if !reflect.DeepEqual(rpScope, wantRP) {
			t.Fatalf("BuildRelevantPagesScopeFilter(domain) = %#v, want %#v", rpScope, wantRP)
		}
		for _, u := range []string{"https://example.com/", "https://example.com/pricing", "http://www.example.com/blog/post"} {
			if !evalFilter(t, rpScope, map[string]string{fieldPageAddress: u}) {
				t.Errorf("expected %q to match relevant_pages domain scope", u)
			}
		}
		for _, u := range []string{"https://docs.example.com/pricing", "https://example.com.evil.org/pricing", "https://notexample.com/"} {
			if evalFilter(t, rpScope, map[string]string{fieldPageAddress: u}) {
				t.Errorf("expected %q NOT to match relevant_pages domain scope", u)
			}
		}
	})

	t.Run("subfolder escapes wildcards and excludes siblings on both ranked_keywords and relevant_pages", func(t *testing.T) {
		t.Parallel()

		target, err := ParseResearchTarget("https://www.example.com/docs/v1_0/100%25-guide/", scopePtr(ScopeSubfolder), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}

		rkScope := BuildRankedKeywordsScopeFilter(target)
		wantRK := []any{
			[]any{fieldDomain, "in", []string{"example.com", "www.example.com"}},
			"and",
			[]any{
				[]any{fieldRelativeURL, "=", "/docs/v1_0/100%25-guide"},
				"or",
				[]any{fieldRelativeURL, "like", `/docs/v1\_0/100\%25-guide/%`},
				"or",
				[]any{fieldRelativeURL, "like", `/docs/v1\_0/100\%25-guide?%`},
			},
		}
		if !reflect.DeepEqual(rkScope, wantRK) {
			t.Fatalf("BuildRankedKeywordsScopeFilter(subfolder) =\n  %#v\nwant:\n  %#v", rkScope, wantRK)
		}
		if CountFilterConditions(rkScope) != 4 {
			t.Fatalf("ranked_keywords subfolder slots = %d, want 4", CountFilterConditions(rkScope))
		}

		// Behavioral evaluation on ranked_keywords scope
		rkMatches := []map[string]string{
			{fieldDomain: "example.com", fieldRelativeURL: "/docs/v1_0/100%25-guide"},
			{fieldDomain: "www.example.com", fieldRelativeURL: "/docs/v1_0/100%25-guide/"},
			{fieldDomain: "example.com", fieldRelativeURL: "/docs/v1_0/100%25-guide/intro"},
			{fieldDomain: "www.example.com", fieldRelativeURL: "/docs/v1_0/100%25-guide?utm=1"},
		}
		for _, row := range rkMatches {
			if !evalFilter(t, rkScope, row) {
				t.Errorf("expected ranked_keywords row %v to MATCH", row)
			}
		}
		rkNonMatches := []map[string]string{
			{fieldDomain: "example.com", fieldRelativeURL: "/docs/v1_0/100%25-guide-extra"},
			{fieldDomain: "example.com", fieldRelativeURL: "/docs/v1X0/100%25-guide/intro"},
			{fieldDomain: "example.com", fieldRelativeURL: "/docs/v1_0/100XYZ25-guide/intro"},
			{fieldDomain: "blog.example.com", fieldRelativeURL: "/docs/v1_0/100%25-guide"},
		}
		for _, row := range rkNonMatches {
			if evalFilter(t, rkScope, row) {
				t.Errorf("expected ranked_keywords row %v NOT to match", row)
			}
		}

		rpScope := BuildRelevantPagesScopeFilter(target)
		wantRP := []any{
			[]any{fieldPageAddress, "like", `%://example.com/docs/v1\_0/100\%25-guide`},
			"or",
			[]any{fieldPageAddress, "like", `%://example.com/docs/v1\_0/100\%25-guide/%`},
			"or",
			[]any{fieldPageAddress, "like", `%://www.example.com/docs/v1\_0/100\%25-guide`},
			"or",
			[]any{fieldPageAddress, "like", `%://www.example.com/docs/v1\_0/100\%25-guide/%`},
		}
		if !reflect.DeepEqual(rpScope, wantRP) {
			t.Fatalf("BuildRelevantPagesScopeFilter(subfolder) =\n  %#v\nwant:\n  %#v", rpScope, wantRP)
		}
		if CountFilterConditions(rpScope) != 4 {
			t.Fatalf("relevant_pages subfolder slots = %d, want 4", CountFilterConditions(rpScope))
		}

		for _, u := range []string{
			"https://example.com/docs/v1_0/100%25-guide",
			"https://example.com/docs/v1_0/100%25-guide/",
			"http://www.example.com/docs/v1_0/100%25-guide/chapter-1",
		} {
			if !evalFilter(t, rpScope, map[string]string{fieldPageAddress: u}) {
				t.Errorf("expected relevant_pages URL %q to MATCH", u)
			}
		}
		for _, u := range []string{
			"https://example.com/docs/v1_0/100%25-guide-extra",
			"https://example.com/docs/v1X0/100%25-guide/chapter-1",
			"https://example.com/docs/v1_0/100XYZ25-guide/chapter-1",
			"https://docs.example.com/docs/v1_0/100%25-guide",
		} {
			if evalFilter(t, rpScope, map[string]string{fieldPageAddress: u}) {
				t.Errorf("expected relevant_pages URL %q NOT to match", u)
			}
		}
	})

	t.Run("root exact_url avoids double-slash and uses 4 slots on both endpoints", func(t *testing.T) {
		t.Parallel()

		target, err := ParseResearchTarget("https://example.com/", scopePtr(ScopeExactURL), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}

		rkScope := BuildRankedKeywordsScopeFilter(target)
		wantRK := []any{
			[]any{fieldDomain, "in", []string{"example.com", "www.example.com"}},
			"and",
			[]any{
				[]any{fieldRelativeURL, "in", []string{"/"}},
				"or",
				[]any{fieldRelativeURL, "=", ""},
				"or",
				[]any{fieldRelativeURL, "like", "/?%"},
			},
		}
		if !reflect.DeepEqual(rkScope, wantRK) {
			t.Fatalf("BuildRankedKeywordsScopeFilter(root exact_url) =\n  %#v\nwant:\n  %#v", rkScope, wantRK)
		}
		if CountFilterConditions(rkScope) != 4 {
			t.Fatalf("ranked_keywords root exact_url slots = %d, want 4", CountFilterConditions(rkScope))
		}
		rkJSON := marshalJSONNoEscape(t, rkScope)
		if strings.Contains(rkJSON, `"//"`) || strings.Contains(rkJSON, "//?%") {
			t.Fatalf("ranked_keywords root exact_url must not emit double-slash: %s", rkJSON)
		}
		for _, rel := range []string{"/", "", "/?utm=1"} {
			if !evalFilter(t, rkScope, map[string]string{fieldDomain: "example.com", fieldRelativeURL: rel}) {
				t.Errorf("expected root exact_url relative_url %q to MATCH", rel)
			}
		}
		if evalFilter(t, rkScope, map[string]string{fieldDomain: "example.com", fieldRelativeURL: "/pricing"}) {
			t.Errorf("expected /pricing NOT to match root exact_url")
		}

		rpScope := BuildRelevantPagesScopeFilter(target)
		wantRP := []any{
			[]any{fieldPageAddress, "like", "%://example.com"},
			"or",
			[]any{fieldPageAddress, "like", "%://example.com/"},
			"or",
			[]any{fieldPageAddress, "like", "%://www.example.com"},
			"or",
			[]any{fieldPageAddress, "like", "%://www.example.com/"},
		}
		if !reflect.DeepEqual(rpScope, wantRP) {
			t.Fatalf("BuildRelevantPagesScopeFilter(root exact_url) =\n  %#v\nwant:\n  %#v", rpScope, wantRP)
		}
		if CountFilterConditions(rpScope) != 4 {
			t.Fatalf("relevant_pages root exact_url slots = %d, want 4", CountFilterConditions(rpScope))
		}
		rpJSON := marshalJSONNoEscape(t, rpScope)
		if strings.Contains(rpJSON, "example.com//") {
			t.Fatalf("relevant_pages root exact_url must not emit path double-slash: %s", rpJSON)
		}
		for _, u := range []string{"https://example.com", "https://example.com/", "http://www.example.com", "https://www.example.com/"} {
			if !evalFilter(t, rpScope, map[string]string{fieldPageAddress: u}) {
				t.Errorf("expected root exact_url page_address %q to MATCH", u)
			}
		}
		for _, u := range []string{"https://example.com/pricing", "https://docs.example.com/"} {
			if evalFilter(t, rpScope, map[string]string{fieldPageAddress: u}) {
				t.Errorf("expected %q NOT to match root exact_url", u)
			}
		}
	})

	t.Run("non-root exact_url emits 4 slots and excludes children and siblings", func(t *testing.T) {
		t.Parallel()

		target, err := ParseResearchTarget("https://www.example.com/pricing_v1/", scopePtr(ScopeExactURL), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}

		rkScope := BuildRankedKeywordsScopeFilter(target)
		wantRK := []any{
			[]any{fieldDomain, "in", []string{"example.com", "www.example.com"}},
			"and",
			[]any{
				[]any{fieldRelativeURL, "in", []string{"/pricing_v1", "/pricing_v1/"}},
				"or",
				[]any{fieldRelativeURL, "like", `/pricing\_v1?%`},
				"or",
				[]any{fieldRelativeURL, "like", `/pricing\_v1/?%`},
			},
		}
		if !reflect.DeepEqual(rkScope, wantRK) {
			t.Fatalf("BuildRankedKeywordsScopeFilter(path exact_url) =\n  %#v\nwant:\n  %#v", rkScope, wantRK)
		}
		if !evalFilter(t, rkScope, map[string]string{fieldDomain: "example.com", fieldRelativeURL: "/pricing_v1"}) {
			t.Errorf("expected /pricing_v1 to match")
		}
		if !evalFilter(t, rkScope, map[string]string{fieldDomain: "www.example.com", fieldRelativeURL: "/pricing_v1/?plan=pro"}) {
			t.Errorf("expected /pricing_v1/?plan=pro to match")
		}
		if evalFilter(t, rkScope, map[string]string{fieldDomain: "example.com", fieldRelativeURL: "/pricing_v1/enterprise"}) {
			t.Errorf("expected child /pricing_v1/enterprise NOT to match exact_url")
		}
		if evalFilter(t, rkScope, map[string]string{fieldDomain: "example.com", fieldRelativeURL: "/pricingXv1?plan=pro"}) {
			t.Errorf("expected underscore wildcard spoof NOT to match exact_url")
		}

		rpScope := BuildRelevantPagesScopeFilter(target)
		wantRP := []any{
			[]any{fieldPageAddress, "like", `%://example.com/pricing\_v1`},
			"or",
			[]any{fieldPageAddress, "like", `%://example.com/pricing\_v1/`},
			"or",
			[]any{fieldPageAddress, "like", `%://www.example.com/pricing\_v1`},
			"or",
			[]any{fieldPageAddress, "like", `%://www.example.com/pricing\_v1/`},
		}
		if !reflect.DeepEqual(rpScope, wantRP) {
			t.Fatalf("BuildRelevantPagesScopeFilter(path exact_url) =\n  %#v\nwant:\n  %#v", rpScope, wantRP)
		}
		if evalFilter(t, rpScope, map[string]string{fieldPageAddress: "https://example.com/pricing_v1/enterprise"}) {
			t.Errorf("expected child URL NOT to match relevant_pages exact_url")
		}
	})

	t.Run("ranked_keywords user filters: include comma/plus, exclude, brand terms, search, numerics, and 8-slot cap", func(t *testing.T) {
		t.Parallel()

		subdomainsTarget, err := ParseResearchTarget("example.com", scopePtr(ScopeSubdomains), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}
		subfolderTarget, err := ParseResearchTarget("https://example.com/blog", scopePtr(ScopeSubfolder), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget subfolder: %v", err)
		}

		// include "crm, b2b+saas" = 3 slots
		incExpr, incCount, err := BuildRankedKeywordsFilter(subdomainsTarget, RankedKeywordsFilter{
			Include: "crm, b2b+saas",
		}, "")
		if err != nil {
			t.Fatalf("include filter unexpected error: %v", err)
		}
		wantInc := []any{
			[]any{fieldKeyword, "ilike", "%crm%"},
			"or",
			[]any{
				[]any{fieldKeyword, "ilike", "%b2b%"},
				"and",
				[]any{fieldKeyword, "ilike", "%saas%"},
			},
		}
		if incCount != 3 || !reflect.DeepEqual(incExpr, wantInc) {
			t.Fatalf("include = (%#v, %d), want (%#v, 3)", incExpr, incCount, wantInc)
		}
		if !evalFilter(t, incExpr, map[string]string{fieldKeyword: "enterprise crm"}) {
			t.Errorf("expected 'enterprise crm' to match include")
		}
		if !evalFilter(t, incExpr, map[string]string{fieldKeyword: "best b2b saas tools"}) {
			t.Errorf("expected 'best b2b saas tools' to match include")
		}
		if evalFilter(t, incExpr, map[string]string{fieldKeyword: "b2b marketing"}) {
			t.Errorf("expected 'b2b marketing' (missing saas) NOT to match include")
		}

		// exclude "free, trial+demo" (3 slots) + exclude_brand_terms ["acme", "acme_io"] (2 slots) + search "pricing_v2" (2 slots) = 7 slots
		exExpr, exCount, err := BuildRankedKeywordsFilter(subdomainsTarget, RankedKeywordsFilter{
			Exclude:           "free, trial+demo",
			ExcludeBrandTerms: []string{"acme", "acme_io"},
		}, "pricing_v2")
		if err != nil {
			t.Fatalf("exclude+brand+search unexpected error: %v", err)
		}
		wantEx := []any{
			[]any{fieldKeyword, "not_ilike", "%free%"},
			"and",
			[]any{fieldKeyword, "not_ilike", "%trial%"},
			"and",
			[]any{fieldKeyword, "not_ilike", "%demo%"},
			"and",
			[]any{fieldKeyword, "not_ilike", "%acme%"},
			"and",
			[]any{fieldKeyword, "not_ilike", `%acme\_io%`},
			"and",
			[]any{
				[]any{fieldKeyword, "ilike", `%pricing\_v2%`},
				"or",
				[]any{fieldSerpURL, "ilike", `%pricing\_v2%`},
			},
		}
		if exCount != 7 || !reflect.DeepEqual(exExpr, wantEx) {
			t.Fatalf("exclude+brand+search =\n  (%#v, %d)\nwant:\n  (%#v, 7)", exExpr, exCount, wantEx)
		}

		// Numeric ranges (two batches so each stays <= 8)
		num1, c1, err := BuildRankedKeywordsFilter(subdomainsTarget, RankedKeywordsFilter{
			MinVol:     intPtr(100),
			MaxVol:     intPtr(5000),
			MinTraffic: float64Ptr(10.5),
			MaxTraffic: float64Ptr(900.25),
			MinCPC:     float64Ptr(1.25),
			MaxCPC:     float64Ptr(40.0),
		}, "")
		if err != nil {
			t.Fatalf("numeric batch 1 unexpected error: %v", err)
		}
		wantNum1 := []any{
			[]any{fieldSearchVol, ">=", 100},
			"and",
			[]any{fieldSearchVol, "<=", 5000},
			"and",
			[]any{fieldETV, ">=", 10.5},
			"and",
			[]any{fieldETV, "<=", 900.25},
			"and",
			[]any{fieldCPC, ">=", 1.25},
			"and",
			[]any{fieldCPC, "<=", 40.0},
		}
		if c1 != 6 || !reflect.DeepEqual(num1, wantNum1) {
			t.Fatalf("numeric batch 1 = (%#v, %d), want (%#v, 6)", num1, c1, wantNum1)
		}

		num2, c2, err := BuildRankedKeywordsFilter(subdomainsTarget, RankedKeywordsFilter{
			MinKD:   intPtr(0),
			MaxKD:   intPtr(100),
			MinRank: intPtr(1),
			MaxRank: intPtr(20),
		}, "")
		if err != nil {
			t.Fatalf("numeric batch 2 unexpected error: %v", err)
		}
		wantNum2 := []any{
			[]any{fieldKD, ">=", 0},
			"and",
			[]any{fieldKD, "<=", 100},
			"and",
			[]any{fieldRank, ">=", 1},
			"and",
			[]any{fieldRank, "<=", 20},
		}
		if c2 != 4 || !reflect.DeepEqual(num2, wantNum2) {
			t.Fatalf("numeric batch 2 = (%#v, %d), want (%#v, 4)", num2, c2, wantNum2)
		}

		// 8 total conditions pass: subfolder (4) + search (2) + include (2) = 8
		expr8, count8, err := BuildRankedKeywordsFilter(subfolderTarget, RankedKeywordsFilter{
			Include: "crm, saas",
		}, "pricing")
		if err != nil {
			t.Fatalf("expected 8 ranked_keywords conditions to pass, got %v", err)
		}
		if count8 != 8 || CountFilterConditions(expr8) != 8 {
			t.Fatalf("count8 = %d (recount %d), want 8", count8, CountFilterConditions(expr8))
		}

		// 9 total conditions fail: subfolder (4) + search (2) + include (3) = 9
		_, count9, err := BuildRankedKeywordsFilter(subfolderTarget, RankedKeywordsFilter{
			Include: "crm, b2b+saas",
		}, "pricing")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected domain.ErrValidation for 9 conditions, got %v", err)
		}
		if count9 != 9 {
			t.Fatalf("count9 = %d, want 9", count9)
		}

		// Numeric validation failures
		invalidRK := []struct {
			name   string
			filter RankedKeywordsFilter
		}{
			{name: "min_vol > max_vol", filter: RankedKeywordsFilter{MinVol: intPtr(500), MaxVol: intPtr(100)}},
			{name: "negative min_vol", filter: RankedKeywordsFilter{MinVol: intPtr(-1)}},
			{name: "negative max_vol", filter: RankedKeywordsFilter{MaxVol: intPtr(-1)}},
			{name: "min_traffic > max_traffic", filter: RankedKeywordsFilter{MinTraffic: float64Ptr(50), MaxTraffic: float64Ptr(10)}},
			{name: "negative min_traffic", filter: RankedKeywordsFilter{MinTraffic: float64Ptr(-0.1)}},
			{name: "NaN traffic", filter: RankedKeywordsFilter{MinTraffic: float64Ptr(math.NaN())}},
			{name: "Inf traffic", filter: RankedKeywordsFilter{MaxTraffic: float64Ptr(math.Inf(1))}},
			{name: "min_cpc > max_cpc", filter: RankedKeywordsFilter{MinCPC: float64Ptr(10), MaxCPC: float64Ptr(2)}},
			{name: "negative min_cpc", filter: RankedKeywordsFilter{MinCPC: float64Ptr(-1)}},
			{name: "NaN cpc", filter: RankedKeywordsFilter{MaxCPC: float64Ptr(math.NaN())}},
			{name: "min_kd > max_kd", filter: RankedKeywordsFilter{MinKD: intPtr(60), MaxKD: intPtr(20)}},
			{name: "negative min_kd", filter: RankedKeywordsFilter{MinKD: intPtr(-1)}},
			{name: "max_kd > 100", filter: RankedKeywordsFilter{MaxKD: intPtr(101)}},
			{name: "min_kd > 100", filter: RankedKeywordsFilter{MinKD: intPtr(101)}},
			{name: "min_rank < 1", filter: RankedKeywordsFilter{MinRank: intPtr(0)}},
			{name: "max_rank < 1", filter: RankedKeywordsFilter{MaxRank: intPtr(0)}},
			{name: "min_rank > max_rank", filter: RankedKeywordsFilter{MinRank: intPtr(10), MaxRank: intPtr(3)}},
		}
		for _, tc := range invalidRK {
			t.Run("invalid "+tc.name, func(t *testing.T) {
				t.Parallel()
				if _, _, err := BuildRankedKeywordsFilter(subdomainsTarget, tc.filter, ""); !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected domain.ErrValidation for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("relevant_pages user filters and 8-slot cap", func(t *testing.T) {
		t.Parallel()

		subdomainsTarget, err := ParseResearchTarget("example.com", scopePtr(ScopeSubdomains), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}
		subfolderTarget, err := ParseResearchTarget("https://example.com/blog", scopePtr(ScopeSubfolder), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget subfolder: %v", err)
		}

		// subfolder (4) + min/max_traffic (2) + min_vol (1) + search (1) = 8 passes
		expr8, count8, err := BuildRelevantPagesFilter(subfolderTarget, RelevantPagesFilter{
			MinTraffic: float64Ptr(10.0),
			MaxTraffic: float64Ptr(5000.0),
			MinVol:     intPtr(5),
		}, "seo_guide")
		if err != nil {
			t.Fatalf("expected 8 relevant_pages conditions to pass, got %v", err)
		}
		if count8 != 8 || CountFilterConditions(expr8) != 8 {
			t.Fatalf("count8 = %d (recount %d), want 8", count8, CountFilterConditions(expr8))
		}
		encoded := marshalJSONNoEscape(t, expr8)
		if strings.Contains(strings.ToLower(encoded), "regex") {
			t.Fatalf("BuildRelevantPagesFilter must never contain regex: %s", encoded)
		}
		if !strings.Contains(encoded, fieldPageETV) || !strings.Contains(encoded, fieldPageCount) || !strings.Contains(encoded, `seo\\_guide`) {
			t.Fatalf("BuildRelevantPagesFilter missing expected fields or escaping: %s", encoded)
		}
		wantExpr8 := []any{
			BuildRelevantPagesScopeFilter(subfolderTarget),
			"and",
			[]any{fieldPageETV, ">=", 10.0},
			"and",
			[]any{fieldPageETV, "<=", 5000.0},
			"and",
			[]any{fieldPageCount, ">=", 5},
			"and",
			[]any{fieldPageAddress, "ilike", `%seo\_guide%`},
		}
		if !reflect.DeepEqual(expr8, wantExpr8) {
			t.Fatalf("expr8 =\n  %#v\nwant:\n  %#v", expr8, wantExpr8)
		}

		// Adding exclude (1) -> 9 fails with domain.ErrValidation
		_, count9, err := BuildRelevantPagesFilter(subfolderTarget, RelevantPagesFilter{
			Exclude:    "archive",
			MinTraffic: float64Ptr(10.0),
			MaxTraffic: float64Ptr(5000.0),
			MinVol:     intPtr(5),
		}, "seo_guide")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected domain.ErrValidation for 9 relevant_pages conditions, got %v", err)
		}
		if count9 != 9 {
			t.Fatalf("count9 = %d, want 9", count9)
		}

		// RelevantPages include comma/plus, exclude comma/plus, and backslash/%/_ escaping
		rpIncEx, rpCount, err := BuildRelevantPagesFilter(subdomainsTarget, RelevantPagesFilter{
			Include: `pricing, b2b+100%_a\b`,
			Exclude: `old, draft+test\1`,
		}, "")
		if err != nil {
			t.Fatalf("relevant_pages include/exclude unexpected error: %v", err)
		}
		wantRPIncEx := []any{
			[]any{
				[]any{fieldPageAddress, "ilike", "%pricing%"},
				"or",
				[]any{
					[]any{fieldPageAddress, "ilike", "%b2b%"},
					"and",
					[]any{fieldPageAddress, "ilike", `%100\%\_a\\b%`},
				},
			},
			"and",
			[]any{fieldPageAddress, "not_ilike", "%old%"},
			"and",
			[]any{fieldPageAddress, "not_ilike", "%draft%"},
			"and",
			[]any{fieldPageAddress, "not_ilike", `%test\\1%`},
		}
		if rpCount != 6 || !reflect.DeepEqual(rpIncEx, wantRPIncEx) {
			t.Fatalf("relevant_pages include/exclude =\n  (%#v, %d)\nwant:\n  (%#v, 6)", rpIncEx, rpCount, wantRPIncEx)
		}
		if !evalFilter(t, rpIncEx, map[string]string{fieldPageAddress: `https://example.com/b2b/100%_a\b/guide`}) {
			t.Errorf("expected literal metacharacter URL to match relevant_pages include/exclude")
		}
		if evalFilter(t, rpIncEx, map[string]string{fieldPageAddress: `https://example.com/b2b/100XYa\b/guide`}) {
			t.Errorf("expected wildcard-spoofed URL NOT to match relevant_pages include")
		}
		if evalFilter(t, rpIncEx, map[string]string{fieldPageAddress: `https://example.com/pricing/test\1`}) {
			t.Errorf("expected excluded backslash URL NOT to match relevant_pages exclude")
		}

		// RelevantPages MinVol + MaxVol numeric range
		rpVol, rpVolCount, err := BuildRelevantPagesFilter(subdomainsTarget, RelevantPagesFilter{
			MinVol: intPtr(1),
			MaxVol: intPtr(50),
		}, "")
		if err != nil {
			t.Fatalf("relevant_pages vol range unexpected error: %v", err)
		}
		wantRPVol := []any{
			[]any{fieldPageCount, ">=", 1},
			"and",
			[]any{fieldPageCount, "<=", 50},
		}
		if rpVolCount != 2 || !reflect.DeepEqual(rpVol, wantRPVol) {
			t.Fatalf("relevant_pages vol range = (%#v, %d), want (%#v, 2)", rpVol, rpVolCount, wantRPVol)
		}

		// Numeric validation failures for RelevantPagesFilter
		invalidRP := []struct {
			name   string
			filter RelevantPagesFilter
		}{
			{name: "min_traffic > max_traffic", filter: RelevantPagesFilter{MinTraffic: float64Ptr(100), MaxTraffic: float64Ptr(20)}},
			{name: "negative min_traffic", filter: RelevantPagesFilter{MinTraffic: float64Ptr(-1)}},
			{name: "NaN max_traffic", filter: RelevantPagesFilter{MaxTraffic: float64Ptr(math.NaN())}},
			{name: "min_vol > max_vol", filter: RelevantPagesFilter{MinVol: intPtr(50), MaxVol: intPtr(10)}},
			{name: "negative min_vol", filter: RelevantPagesFilter{MinVol: intPtr(-1)}},
		}
		for _, tc := range invalidRP {
			t.Run("invalid "+tc.name, func(t *testing.T) {
				t.Parallel()
				if _, _, err := BuildRelevantPagesFilter(subdomainsTarget, tc.filter, ""); !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("expected domain.ErrValidation for %s, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("empty filters on subdomains return nil and count 0", func(t *testing.T) {
		t.Parallel()

		target, err := ParseResearchTarget("example.com", scopePtr(ScopeSubdomains), nil)
		if err != nil {
			t.Fatalf("ParseResearchTarget: %v", err)
		}
		if expr, count, err := BuildRankedKeywordsFilter(target, RankedKeywordsFilter{}, ""); err != nil || expr != nil || count != 0 {
			t.Fatalf("BuildRankedKeywordsFilter(empty) = (%#v, %d, %v), want (nil, 0, nil)", expr, count, err)
		}
		if expr, count, err := BuildRelevantPagesFilter(target, RelevantPagesFilter{}, ""); err != nil || expr != nil || count != 0 {
			t.Fatalf("BuildRelevantPagesFilter(empty) = (%#v, %d, %v), want (nil, 0, nil)", expr, count, err)
		}
	})

	t.Run("defensive rejection of invalid ResearchTarget passed directly to filter builders", func(t *testing.T) {
		t.Parallel()

		badSubfolder := ResearchTarget{Hostname: "example.com", Scope: ScopeSubfolder, Path: ""}
		if _, _, err := BuildRankedKeywordsFilter(badSubfolder, RankedKeywordsFilter{}, ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for subfolder without path in BuildRankedKeywordsFilter, got %v", err)
		}
		if _, _, err := BuildRelevantPagesFilter(badSubfolder, RelevantPagesFilter{}, ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for subfolder without path in BuildRelevantPagesFilter, got %v", err)
		}

		badScope := ResearchTarget{Hostname: "example.com", Scope: Scope("bogus")}
		if _, _, err := BuildRankedKeywordsFilter(badScope, RankedKeywordsFilter{}, ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for bogus scope in BuildRankedKeywordsFilter, got %v", err)
		}
		if _, _, err := BuildRelevantPagesFilter(badScope, RelevantPagesFilter{}, ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for bogus scope in BuildRelevantPagesFilter, got %v", err)
		}
	})
}
