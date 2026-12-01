package backlinks

import (
	"errors"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
)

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
		{name: "alias host", raw: "host", wantScope: ScopeDomain, wantOK: true},
		{name: "canonical subfolder", raw: "subfolder", wantScope: ScopeSubfolder, wantOK: true},
		{name: "alias subpath", raw: "subpath", wantScope: ScopeSubfolder, wantOK: true},
		{name: "canonical exact_url", raw: "exact_url", wantScope: ScopeExactURL, wantOK: true},
		{name: "alias page", raw: "page", wantScope: ScopeExactURL, wantOK: true},
		{name: "alias url", raw: "url", wantScope: ScopeExactURL, wantOK: true},
		{name: "case insensitive and trimmed", raw: "  HOST  ", wantScope: ScopeDomain, wantOK: true},
		{name: "case insensitive subpath", raw: "SubPath", wantScope: ScopeSubfolder, wantOK: true},
		{name: "unknown scope", raw: "apex", wantErr: true},
		{name: "unknown scope site", raw: "site", wantErr: true},
		{name: "control char in scope", raw: "domain\x00", wantErr: true},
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

func TestNormalizeTarget_VectorsV1ToV12(t *testing.T) {
	t.Parallel()

	const exactURLQueryMsg = "Remove the query string or fragment (? or #) to look up an exact page"

	validCases := []struct {
		name           string
		raw            string
		requestedScope string
		want           NormalizedTarget
	}{
		{
			name:           "V1 bare domain omitted scope",
			raw:            "Example.com",
			requestedScope: "",
			want: NormalizedTarget{
				APITarget:         "example.com",
				DisplayTarget:     "example.com",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeSubdomains,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "V2 root URL with www omitted scope",
			raw:            "https://www.Example.com/",
			requestedScope: "",
			want: NormalizedTarget{
				APITarget:         "example.com",
				DisplayTarget:     "example.com",
				Host:              "example.com",
				URLHost:           "www.example.com",
				Scope:             ScopeSubdomains,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "V3 explicit domain scope",
			raw:            "Example.com",
			requestedScope: "domain",
			want: NormalizedTarget{
				APITarget:         "example.com",
				DisplayTarget:     "example.com",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeDomain,
				IncludeSubdomains: false,
				Path:              "",
			},
		},
		{
			name:           "V3 alias host",
			raw:            "Example.com",
			requestedScope: "host",
			want: NormalizedTarget{
				APITarget:         "example.com",
				DisplayTarget:     "example.com",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeDomain,
				IncludeSubdomains: false,
				Path:              "",
			},
		},
		{
			name:           "V4 non-root path omitted scope infers subfolder",
			raw:            "https://acme.io/docs/api/",
			requestedScope: "",
			want: NormalizedTarget{
				APITarget:         "acme.io",
				DisplayTarget:     "acme.io/docs/api",
				Host:              "acme.io",
				URLHost:           "acme.io",
				Scope:             ScopeSubfolder,
				IncludeSubdomains: false,
				Path:              "/docs/api",
			},
		},
		{
			name:           "V4 alias subpath with www",
			raw:            "https://www.acme.io/docs/api/",
			requestedScope: "subpath",
			want: NormalizedTarget{
				APITarget:         "acme.io",
				DisplayTarget:     "acme.io/docs/api",
				Host:              "acme.io",
				URLHost:           "www.acme.io",
				Scope:             ScopeSubfolder,
				IncludeSubdomains: false,
				Path:              "/docs/api",
			},
		},
		{
			name:           "V5 non-root path with explicit subdomains strips path",
			raw:            "https://Example.com/pricing",
			requestedScope: "subdomains",
			want: NormalizedTarget{
				APITarget:         "example.com",
				DisplayTarget:     "example.com",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeSubdomains,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "V6 bare domain exact_url becomes https root",
			raw:            "Example.com",
			requestedScope: "exact_url",
			want: NormalizedTarget{
				APITarget:         "https://example.com/",
				DisplayTarget:     "https://example.com/",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeExactURL,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "V7 exact_url preserves http www casing and trailing slash",
			raw:            "http://www.Example.com/Blog/Post/",
			requestedScope: "exact_url",
			want: NormalizedTarget{
				APITarget:         "http://www.example.com/Blog/Post/",
				DisplayTarget:     "http://www.example.com/Blog/Post/",
				Host:              "example.com",
				URLHost:           "www.example.com",
				Scope:             ScopeExactURL,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "V8 exact_url preserves http and no trailing slash",
			raw:            "http://example.com/blog/post",
			requestedScope: "exact_url",
			want: NormalizedTarget{
				APITarget:         "http://example.com/blog/post",
				DisplayTarget:     "http://example.com/blog/post",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeExactURL,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "exact_url alias page with uppercase HTTP and percent-encoding",
			raw:            "HTTP://www.Example.com/Docs/v1_0/100%25-Guide/",
			requestedScope: "page",
			want: NormalizedTarget{
				APITarget:         "http://www.example.com/Docs/v1_0/100%25-Guide/",
				DisplayTarget:     "http://www.example.com/Docs/v1_0/100%25-Guide/",
				Host:              "example.com",
				URLHost:           "www.example.com",
				Scope:             ScopeExactURL,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "exact_url alias url with percent-encoding and no trailing slash",
			raw:            "https://Example.com/Blog/Post%20Title/a%2Fb",
			requestedScope: "url",
			want: NormalizedTarget{
				APITarget:         "https://example.com/Blog/Post%20Title/a%2Fb",
				DisplayTarget:     "https://example.com/Blog/Post%20Title/a%2Fb",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeExactURL,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
		{
			name:           "subfolder preserves percent-encoding and metacharacters",
			raw:            "https://example.com/docs/v1_0/100%25-guide/",
			requestedScope: "subfolder",
			want: NormalizedTarget{
				APITarget:         "example.com",
				DisplayTarget:     "example.com/docs/v1_0/100%25-guide",
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeSubfolder,
				IncludeSubdomains: false,
				Path:              "/docs/v1_0/100%25-guide",
			},
		},
		{
			name:           "trimmed whitespace and managed private PSL domain",
			raw:            "  https://acme.github.io/docs/  ",
			requestedScope: "",
			want: NormalizedTarget{
				APITarget:         "acme.github.io",
				DisplayTarget:     "acme.github.io/docs",
				Host:              "acme.github.io",
				URLHost:           "acme.github.io",
				Scope:             ScopeSubfolder,
				IncludeSubdomains: false,
				Path:              "/docs",
			},
		},
		{
			name:           "max 2048 runes accepted",
			raw:            "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/")),
			requestedScope: "exact_url",
			want: NormalizedTarget{
				APITarget:         "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/")),
				DisplayTarget:     "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/")),
				Host:              "example.com",
				URLHost:           "example.com",
				Scope:             ScopeExactURL,
				IncludeSubdomains: true,
				Path:              "",
			},
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := NormalizeTarget(tc.raw, tc.requestedScope)
			if err != nil {
				t.Fatalf("NormalizeTarget(%q, %q) unexpected error: %v", tc.raw, tc.requestedScope, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeTarget(%q, %q) =\n  %+v\nwant:\n  %+v", tc.raw, tc.requestedScope, got, tc.want)
			}
		})
	}

	errorCases := []struct {
		name           string
		raw            string
		requestedScope string
		wantUserMsg    string
	}{
		{
			name:           "V9 exact_url rejects query string",
			raw:            "https://example.com/pricing?utm=1",
			requestedScope: "exact_url",
			wantUserMsg:    exactURLQueryMsg,
		},
		{
			name:           "V9 exact_url alias page rejects bare question mark",
			raw:            "https://example.com/pricing?",
			requestedScope: "page",
			wantUserMsg:    exactURLQueryMsg,
		},
		{
			name:           "V9 exact_url rejects query string containing scheme",
			raw:            "example.com/pricing?next=https://other.example.org",
			requestedScope: "exact_url",
			wantUserMsg:    exactURLQueryMsg,
		},
		{
			name:           "V10 exact_url rejects fragment",
			raw:            "https://example.com/pricing#faq",
			requestedScope: "exact_url",
			wantUserMsg:    exactURLQueryMsg,
		},
		{
			name:           "V10 exact_url alias url rejects bare hash",
			raw:            "https://example.com/pricing#",
			requestedScope: "url",
			wantUserMsg:    exactURLQueryMsg,
		},
		{
			name:           "V11 subfolder rejects bare domain without path",
			raw:            "example.com",
			requestedScope: "subfolder",
		},
		{
			name:           "V11 subfolder rejects root slash only",
			raw:            "https://example.com/",
			requestedScope: "subpath",
		},
		{
			name:           "V12 fake TLD omitted scope",
			raw:            "example.por",
			requestedScope: "",
		},
		{
			name:           "V12 fake TLD exact_url scope",
			raw:            "https://example.por/docs",
			requestedScope: "exact_url",
		},
		{
			name:           "V12 IPv4 literal",
			raw:            "127.0.0.1",
			requestedScope: "domain",
		},
		{
			name:           "V12 IPv6 literal",
			raw:            "https://[::1]/docs",
			requestedScope: "subfolder",
		},
		{
			name:           "V12 embedded credentials",
			raw:            "u:p@example.com",
			requestedScope: "subdomains",
		},
		{
			name:           "V12 embedded credentials with scheme",
			raw:            "https://user:pass@example.com/docs",
			requestedScope: "exact_url",
		},
		{
			name:           "unknown scope rejected",
			raw:            "example.com",
			requestedScope: "unknown_scope",
		},
		{
			name:           "explicit port rejected bare",
			raw:            "example.com:8080",
			requestedScope: "",
		},
		{
			name:           "explicit port rejected with scheme",
			raw:            "https://example.com:443/docs",
			requestedScope: "exact_url",
		},
		{
			name:           "empty trailing port colon rejected",
			raw:            "https://example.com:/docs",
			requestedScope: "subfolder",
		},
		{
			name:           "NUL byte rejected",
			raw:            "example\x00.com",
			requestedScope: "",
		},
		{
			name:           "newline control character rejected",
			raw:            "example.com\n",
			requestedScope: "",
		},
		{
			name:           "tab control character rejected",
			raw:            "example.com\t",
			requestedScope: "",
		},
		{
			name:           "DEL control character rejected",
			raw:            "example.com/docs\x7f",
			requestedScope: "",
		},
		{
			name:           "empty input rejected",
			raw:            "",
			requestedScope: "",
		},
		{
			name:           "whitespace only rejected",
			raw:            "   ",
			requestedScope: "",
		},
		{
			name:           "over 2048 runes rejected",
			raw:            "https://example.com/" + strings.Repeat("a", 2049-len("https://example.com/")),
			requestedScope: "exact_url",
		},
		{
			name:           "bare public suffix co.uk rejected",
			raw:            "co.uk",
			requestedScope: "",
		},
		{
			name:           "bare managed private public suffix github.io rejected",
			raw:            "github.io",
			requestedScope: "",
		},
		{
			name:           "localhost rejected",
			raw:            "localhost",
			requestedScope: "",
		},
		{
			name:           "private suffix .local rejected",
			raw:            "app.local",
			requestedScope: "",
		},
		{
			name:           "private suffix .internal rejected",
			raw:            "api.internal",
			requestedScope: "",
		},
		{
			name:           "private suffix .home.arpa rejected",
			raw:            "gw.home.arpa",
			requestedScope: "",
		},
		{
			name:           "unsupported scheme ftp rejected",
			raw:            "ftp://example.com/docs",
			requestedScope: "",
		},
		{
			name:           "invalid underscore in host rejected",
			raw:            "https://ex_ample.com/docs",
			requestedScope: "",
		},
		{
			name:           "leading hyphen label rejected",
			raw:            "-example.com",
			requestedScope: "",
		},
		{
			name:           "empty label double dot rejected",
			raw:            "example..com",
			requestedScope: "",
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := NormalizeTarget(tc.raw, tc.requestedScope)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("NormalizeTarget(%q, %q) = (%+v, %v), want domain.ErrValidation", tc.raw, tc.requestedScope, got, err)
			}
			if tc.wantUserMsg != "" {
				if msg := domain.UserMessage(err); msg != tc.wantUserMsg {
					t.Fatalf("NormalizeTarget(%q, %q) UserMessage = %q, want %q", tc.raw, tc.requestedScope, msg, tc.wantUserMsg)
				}
			}
		})
	}
}

func TestIsSubdomain(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		want bool
	}{
		{host: "blog.example.com", want: true},
		{host: "a.b.example.co.uk", want: true},
		{host: "docs.acme.github.io", want: true},
		{host: "example.com", want: false},
		{host: "example.co.uk", want: false},
		{host: "acme.github.io", want: false},
		{host: "co.uk", want: false},
		{host: "", want: false},
	}

	for _, tc := range cases {
		if got := IsSubdomain(tc.host); got != tc.want {
			t.Errorf("IsSubdomain(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}
