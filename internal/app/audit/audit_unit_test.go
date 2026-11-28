package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func TestNormalizeURL(t *testing.T) {
	tests := []struct {
		name               string
		raw                string
		base               string
		keepTrackingParams bool
		want               string
		wantOK             bool
	}{
		{
			name:   "lowercases host sorts query strips fragment preserves trailing slash",
			raw:    "https://Example.COM/path/?b=2&a=1#section",
			base:   "https://fallback.com",
			want:   "https://example.com/path/?a=1&b=2",
			wantOK: true,
		},
		{
			name:   "preserves trailing slash distinct from non-slash",
			raw:    "https://example.com/docs/",
			want:   "https://example.com/docs/",
			wantOK: true,
		},
		{
			name:   "preserves absence of trailing slash",
			raw:    "https://example.com/docs",
			want:   "https://example.com/docs",
			wantOK: true,
		},
		{
			name:   "adds root slash when path is empty",
			raw:    "https://EXAMPLE.COM",
			want:   "https://example.com/",
			wantOK: true,
		},
		{
			name:   "strips default https port",
			raw:    "https://example.com:443/pricing",
			want:   "https://example.com/pricing",
			wantOK: true,
		},
		{
			name:   "strips default http port",
			raw:    "http://example.com:80/pricing",
			want:   "http://example.com/pricing",
			wantOK: true,
		},
		{
			name:   "preserves non-default port",
			raw:    "http://127.0.0.1:7810/page/",
			want:   "http://127.0.0.1:7810/page/",
			wantOK: true,
		},
		{
			name:   "resolves relative path against base",
			raw:    "../about/?z=9&a=1#top",
			base:   "https://example.com/blog/post",
			want:   "https://example.com/about/?a=1&z=9",
			wantOK: true,
		},
		{
			name:   "strips all 13 tracking params and utm prefix when keepTrackingParams is false",
			raw:    "https://shop.example.com/products/skis?keep=1&_pos=3&_sid=abc&_ss=r&_kx=def&srsltid=ghi&fbclid=jkl&gclid=mno&gbraid=pqr&wbraid=stu&dclid=vwx&msclkid=yz&mc_cid=11&mc_eid=22&utm_source=mail&utm_medium=cpc&utm_campaign=spring&alpha=0",
			want:   "https://shop.example.com/products/skis?alpha=0&keep=1",
			wantOK: true,
		},
		{
			name:   "drops dangling question mark when only tracking params existed",
			raw:    "https://x.com/products/skis?_pos=3&_sid=6744e5c60&_ss=r&utm_source=mail&srsltid=abc",
			want:   "https://x.com/products/skis",
			wantOK: true,
		},
		{
			name:               "keeps tracking params when keepTrackingParams is true",
			raw:                "https://x.com/p?utm_source=mail&_pos=2&a=1",
			keepTrackingParams: true,
			want:               "https://x.com/p?_pos=2&a=1&utm_source=mail",
			wantOK:             true,
		},
		{
			name:   "rejects mailto scheme",
			raw:    "mailto:test@example.com",
			base:   "https://example.com/",
			wantOK: false,
		},
		{
			name:   "rejects javascript scheme",
			raw:    "javascript:void(0)",
			base:   "https://example.com/",
			wantOK: false,
		},
		{
			name:   "rejects empty relative without base",
			raw:    "/relative",
			wantOK: false,
		},
		{
			name:   "cleans dot segments without base",
			raw:    "https://example.com/a/b/../c/",
			want:   "https://example.com/a/c/",
			wantOK: true,
		},
		{
			name:   "rejects ftp scheme",
			raw:    "ftp://example.com/archive.tar",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NormalizeURL(tc.raw, tc.base, tc.keepTrackingParams)
			if ok != tc.wantOK {
				t.Fatalf("NormalizeURL(%q, %q, %v) ok = %v, want %v (got=%q)", tc.raw, tc.base, tc.keepTrackingParams, ok, tc.wantOK, got)
			}
			if got != tc.want {
				t.Fatalf("NormalizeURL(%q, %q, %v) = %q, want %q", tc.raw, tc.base, tc.keepTrackingParams, got, tc.want)
			}
		})
	}

	// Explicitly assert /docs and /docs/ normalize to distinct keys.
	noSlash, ok1 := NormalizeURL("https://example.com/docs", "", false)
	withSlash, ok2 := NormalizeURL("https://example.com/docs/", "", false)
	if !ok1 || !ok2 || noSlash == withSlash {
		t.Fatalf("expected /docs (%q) and /docs/ (%q) to stay distinct", noSlash, withSlash)
	}
}

func TestCanonicalURLKey(t *testing.T) {
	base := CanonicalURLKey("https://example.com/")
	for _, variant := range []string{
		"https://www.example.com/",
		"http://example.com/",
		"http://WWW.EXAMPLE.COM:80/#hero",
		"https://example.com:443",
	} {
		if got := CanonicalURLKey(variant); got != base {
			t.Errorf("CanonicalURLKey(%q) = %q, want %q", variant, got, base)
		}
	}

	if CanonicalURLKey("https://example.com/docs") == CanonicalURLKey("https://example.com/docs/") {
		t.Fatalf("CanonicalURLKey must preserve trailing slash distinction")
	}

	if got := CanonicalURLKey("http://www.example.com/p?b=2&a=1#frag"); got != "https://example.com/p?a=1&b=2" {
		t.Fatalf("CanonicalURLKey query/fragment = %q, want https://example.com/p?a=1&b=2", got)
	}
}

func TestIsSameOrigin(t *testing.T) {
	tests := []struct {
		target string
		origin string
		want   bool
	}{
		{"https://www.example.com/products", "https://example.com", true},
		{"https://example.com/products", "https://www.example.com", true},
		{"https://www.www.example.com/products", "https://www.example.com", false},
		{"https://example.com/page", "http://example.com", true},
		{"http://example.com/page", "https://example.com", false},
		{"https://example.com:443/page", "http://example.com:80", true},
		{"https://example.com/page", "http://example.com:8080", false},
		{"http://127.0.0.1:7810/a", "http://127.0.0.1:7810/b", true},
		{"http://127.0.0.1:7811/a", "http://127.0.0.1:7810/b", false},
		{"https://example.org", "https://example.com", false},
		{"https://sub.example.com", "https://example.com", false},
		{"not-a-url", "https://example.com", false},
	}

	for _, tc := range tests {
		if got := IsSameOrigin(tc.target, tc.origin); got != tc.want {
			t.Errorf("IsSameOrigin(%q, %q) = %v, want %v", tc.target, tc.origin, got, tc.want)
		}
	}
}

func TestDetectURLTemplate(t *testing.T) {
	tests := []struct {
		pathname string
		want     string
	}{
		{"/", "/"},
		{"", "/"},
		{"/blog/my-great-post", "/blog/:slug"},
		{"/my-account", "/my-account"},
		{"/products/12345", "/products/:id"},
		{"/events/2026-11-25", "/events/:date"},
		{"/items/550e8400-e29b-41d4-a716-446655440000", "/items/:uuid"},
		{"/items/550E8400-E29B-41D4-A716-446655440000/edit", "/items/:uuid/edit"},
		{"/blog/2026-03-01/my-great-post", "/blog/:date/:slug"},
		{"/users/john-doe-smith/settings", "/users/:slug/settings"},
	}

	for _, tc := range tests {
		if got := DetectURLTemplate(tc.pathname); got != tc.want {
			t.Errorf("DetectURLTemplate(%q) = %q, want %q", tc.pathname, got, tc.want)
		}
	}
}

func TestIsAuditablePageURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"normal html page", "https://example.com/docs/getting-started", true},
		{"jpg image with query", "https://example.com/assets/files/hero.jpg?v=1&width=1000", false},
		{"uppercase PNG", "https://example.com/HERO.PNG", false},
		{"xml sitemap", "https://example.com/sitemap.xml", false},
		{"gz archive", "https://example.com/sitemap.xml.gz", false},
		{"json endpoint", "https://example.com/api/plans.json", false},
		{"woff2 font", "https://example.com/fonts/inter.woff2", false},
		{"exe binary", "https://example.com/downloads/setup.exe", false},
		// Per Spec §4.4.1 & OpenSEO url-utils.test.ts:87, .pdf is NOT in NON_DOCUMENT_EXTENSIONS.
		{"pdf document allowed per spec 4.4.1", "https://example.com/report.pdf", true},
		{"cloudflare email protection", "https://example.com/cdn-cgi/l/email-protection", false},
		{"localized login path allowed", "https://example.com/en/account/login", true},
		{"password path allowed", "https://example.com/password", true},
		{"discount path allowed", "https://example.com/discount/SAVE10?redirect=%2F", true},
		{"non-http scheme", "ftp://example.com/docs", false},
		{"missing host", "https:///docs", false},
		{"invalid url", "://bad", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAuditablePageURL(tc.url); got != tc.want {
				t.Errorf("IsAuditablePageURL(%q) = %v, want %v", tc.url, got, tc.want)
			}
		})
	}
}

func TestIsCrawlableURL(t *testing.T) {
	tests := []struct {
		name          string
		url           string
		allowLoopback bool
		want          bool
	}{
		{"public domain", "https://example.com/docs", false, true},
		{"public ip literal", "https://93.184.216.34/", false, true},
		{"loopback ipv4 blocked in prod", "http://127.0.0.1:7810/page", false, false},
		{"loopback ipv4 allowed in test", "http://127.0.0.1:7810/page", true, true},
		{"localhost blocked in prod", "http://localhost:7810/page", false, false},
		{"localhost allowed in test", "http://localhost:7810/page", true, true},
		{"subdomain localhost blocked in prod", "http://app.localhost:7810/", false, false},
		{"subdomain localhost allowed in test", "http://app.localhost:7810/", true, true},
		{"loopback ipv6 blocked in prod", "http://[::1]:7810/page", false, false},
		{"loopback ipv6 allowed in test", "http://[::1]:7810/page", true, true},
		{"4in6 mapped loopback always blocked", "http://[::ffff:127.0.0.1]/page", true, false},
		{"cloud metadata ip always blocked", "http://169.254.169.254/latest/meta-data", true, false},
		{"metadata hostname always blocked", "http://metadata.google.internal/", true, false},
		{"rfc1918 private ip always blocked", "http://192.168.1.10/", true, false},
		{"rfc1918 10/8 always blocked", "http://10.0.0.1/", true, false},
		{"cgnat always blocked", "http://100.64.0.1/", true, false},
		{"benchmark 198.18 always blocked", "http://198.18.0.1/", true, false},
		{"internal suffix always blocked", "http://service.internal/", true, false},
		{"local suffix always blocked", "http://printer.local/", true, false},
		{"ftp scheme blocked", "ftp://example.com/file", false, false},
		{"invalid syntax", "not a url", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCrawlableURL(tc.url, tc.allowLoopback); got != tc.want {
				t.Errorf("IsCrawlableURL(%q, %v) = %v, want %v", tc.url, tc.allowLoopback, got, tc.want)
			}
		})
	}
}

func TestParseLinkHeaderCanonical(t *testing.T) {
	tests := []struct {
		name       string
		linkHeader string
		pageURL    string
		want       string
		wantNil    bool
	}{
		{
			name:       "review focus 3 comma-joined preload and canonical keeping tracking params",
			linkHeader: `</app.css>; rel=preload; as=style, <https://Example.com/canon?utm_source=nl&b=1&a=2>; rel="canonical"`,
			pageURL:    "https://example.com/page",
			want:       "https://example.com/canon?a=2&b=1&utm_source=nl",
		},
		{
			name:       "unquoted rel canonical with relative target",
			linkHeader: `</preferred/path/?z=1&a=2>; rel=canonical`,
			pageURL:    "https://example.com/old/path",
			want:       "https://example.com/preferred/path/?a=2&z=1",
		},
		{
			name:       "space-separated multi-rel token",
			linkHeader: `<https://example.com/multi>; rel="alternate canonical"`,
			pageURL:    "https://example.com/page",
			want:       "https://example.com/multi",
		},
		{
			name:       "url containing comma inside angle brackets",
			linkHeader: `<https://example.com/a,b>; rel="canonical"`,
			pageURL:    "https://example.com/page",
			want:       "https://example.com/a,b",
		},
		{
			name:       "ignores non-canonical rels",
			linkHeader: `</app.css>; rel=preload; as=style, </next>; rel="next"`,
			pageURL:    "https://example.com/page",
			wantNil:    true,
		},
		{
			name:       "ignores similar rel prefix",
			linkHeader: `<https://example.com/other>; rel="canonical-ish"`,
			pageURL:    "https://example.com/page",
			wantNil:    true,
		},
		{
			name:       "ignores rel=canonical inside quoted title parameter",
			linkHeader: `<https://example.com/fake>; title="foo; rel=canonical"; rel="preload"`,
			pageURL:    "https://example.com/page",
			wantNil:    true,
		},
		{
			name:       "empty header",
			linkHeader: "",
			pageURL:    "https://example.com/page",
			wantNil:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseLinkHeaderCanonical(tc.linkHeader, tc.pageURL)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("ParseLinkHeaderCanonical() = %q, want nil", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ParseLinkHeaderCanonical() = nil, want %q", tc.want)
			}
			if *got != tc.want {
				t.Fatalf("ParseLinkHeaderCanonical() = %q, want %q", *got, tc.want)
			}
		})
	}
}

func TestExcludePaths(t *testing.T) {
	split := SplitExcludePathsInput("  /admin/\n\n/*?sort=\r\n  /*.pdf$  \n")
	wantSplit := []string{"/admin/", "/*?sort=", "/*.pdf$"}
	if len(split) != len(wantSplit) {
		t.Fatalf("SplitExcludePathsInput len = %d, want %d (%v)", len(split), len(wantSplit), split)
	}
	for i := range wantSplit {
		if split[i] != wantSplit[i] {
			t.Fatalf("SplitExcludePathsInput[%d] = %q, want %q", i, split[i], wantSplit[i])
		}
	}

	validated, err := ValidateExcludePaths([]string{" /blog/ ", "/*?page=*", "/exact$"})
	if err != nil {
		t.Fatalf("ValidateExcludePaths valid patterns returned err: %v", err)
	}
	if len(validated) != 3 || validated[0] != "/blog/" || validated[1] != "/*?page=*" || validated[2] != "/exact$" {
		t.Fatalf("ValidateExcludePaths normalized = %v", validated)
	}

	// Exceeding MaxExcludePaths (20).
	tooMany := make([]string, MaxExcludePaths+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("/p%d", i)
	}
	if _, err := ValidateExcludePaths(tooMany); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for >%d exclude paths, got %v", MaxExcludePaths, err)
	}

	// Exceeding MaxExcludePathLength (200).
	tooLong := "/" + strings.Repeat("a", MaxExcludePathLength)
	if _, err := ValidateExcludePaths([]string{tooLong}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("expected ErrValidation for >%d length pattern, got %v", MaxExcludePathLength, err)
	}

	// Invalid syntax (must match ^[/*]\S*$).
	for _, bad := range []string{"", "   ", "blog/", "/has space", "/has\ttab", "https://example.com/a"} {
		if _, err := ValidateExcludePaths([]string{bad}); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("ValidateExcludePaths(%q) err = %v, want domain.ErrValidation", bad, err)
		}
	}

	// Matching rules.
	patterns := []string{"/admin/", "/exact$", "/*.pdf$", "/*?sort=*", "*utm_source="}
	matchTests := []struct {
		url      string
		wantPat  string
		wantBool bool
	}{
		{"https://example.com/admin/users", "/admin/", true},
		{"https://example.com/administrator", "", false},
		{"https://example.com/exact", "/exact$", true},
		{"https://example.com/exact/", "", false},
		{"https://example.com/files/a.pdf", "/*.pdf$", true},
		{"https://example.com/files/a.pdf.html", "", false},
		{"https://example.com/shop?sort=price&page=2", "/*?sort=*", true},
		{"https://example.com/shop?page=2&utm_source=nl", "*utm_source=", true},
		{"https://example.com/blog/post", "", false},
	}
	for _, tc := range matchTests {
		pat, ok := FindExcludingPath(patterns, tc.url)
		if ok != tc.wantBool || pat != tc.wantPat {
			t.Errorf("FindExcludingPath(%q) = (%q, %v), want (%q, %v)", tc.url, pat, ok, tc.wantPat, tc.wantBool)
		}
	}

	// Adversarial backtracking test: must finish in linear time (well under 50ms).
	adversarialPattern := "/" + strings.Repeat("*a", 40) + "*b$"
	adversarialURL := "https://example.com/" + strings.Repeat("a", 20_000)
	start := time.Now()
	if _, ok := FindExcludingPath([]string{adversarialPattern}, adversarialURL); ok {
		t.Fatalf("adversarial pattern unexpectedly matched")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("FindExcludingPath took %v on adversarial input (possible quadratic/exponential backtracking)", elapsed)
	}
}

func TestClassifyFetch(t *testing.T) {
	tests := []struct {
		name        string
		statusCode  int
		cfMitigated bool
		body        string
		want        domain.FetchClass
	}{
		{"priority 1: transport error status 0", 0, true, "", domain.FetchClassError},
		{"priority 2: 429 beats cfMitigated and challenge body", 429, true, "<title>Just a moment...</title>", domain.FetchClassRateLimited},
		{"priority 3: cfMitigated on 200", 200, true, "<html>ok</html>", domain.FetchClassBlocked},
		{"priority 4: 401 unauthorized", 401, false, "Unauthorized", domain.FetchClassBlocked},
		{"priority 4: 403 forbidden", 403, false, "Forbidden", domain.FetchClassBlocked},
		{"priority 5: 202 accepted challenge", 202, false, "", domain.FetchClassBlocked},
		{"priority 6: 200 cloudflare just a moment", 200, false, "<html><head><title>Just a moment...</title></head></html>", domain.FetchClassBlocked},
		{"priority 6: 200 cloudflare attention required", 200, false, "<TITLE> Attention Required! | Cloudflare </TITLE>", domain.FetchClassBlocked},
		{"priority 6: 200 imunify360 one moment please", 200, false, "<title>One moment, please...</title>", domain.FetchClassBlocked},
		{"priority 6: 200 brilliant directories checking browser", 200, false, "<title>Checking your browser</title>", domain.FetchClassBlocked},
		{"priority 6: 200 siteground sgcaptcha", 200, false, `<meta http-equiv="refresh" content="0;url=/.well-known/sgcaptcha/?r=1">`, domain.FetchClassBlocked},
		{"priority 7: 503 just a moment", 503, false, "Please wait - Just a moment...", domain.FetchClassBlocked},
		{"priority 7: 503 challenge-platform", 503, false, `<script src="/cdn-cgi/challenge-platform/h/b/"></script>`, domain.FetchClassBlocked},
		{"priority 7: 503 cf-browser-verification", 503, false, `<div class="cf-browser-verification"></div>`, domain.FetchClassBlocked},
		{"priority 7: 503 attention required", 503, false, "Attention Required! | Cloudflare", domain.FetchClassBlocked},
		{"priority 7: 503 verifying you are human", 503, false, "Verifying you are human. This may take a few seconds.", domain.FetchClassBlocked},
		{"priority 8: plain 503 service unavailable is ok", 503, false, "<html><body>503 Service Unavailable</body></html>", domain.FetchClassOK},
		{"priority 8: 200 normal html is ok", 200, false, "<html><title>Welcome</title></html>", domain.FetchClassOK},
		{"priority 8: 404 not found is ok", 404, false, "<html><title>Not Found</title></html>", domain.FetchClassOK},
		{"priority 8: 500 server error is ok", 500, false, "Internal Server Error", domain.FetchClassOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyFetch(tc.statusCode, tc.cfMitigated, tc.body); got != tc.want {
				t.Errorf("ClassifyFetch(%d, %v, %q) = %q, want %q", tc.statusCode, tc.cfMitigated, tc.body, got, tc.want)
			}
		})
	}
}

func TestCrawlWindow(t *testing.T) {
	// Verify Spec §4.4.2 constants verbatim.
	if DesktopCrawlWindow != (CrawlWindowLimits{Initial: 4, Min: 1, Max: 8, BudgetBytes: 32 * 1024 * 1024}) {
		t.Fatalf("DesktopCrawlWindow = %+v, mismatch with Spec §4.4.2", DesktopCrawlWindow)
	}
	if RetryCrawlWindow != (CrawlWindowLimits{Initial: 1, Min: 1, Max: 2, BudgetBytes: 8 * 1024 * 1024}) {
		t.Fatalf("RetryCrawlWindow = %+v, mismatch with Spec §4.4.2", RetryCrawlWindow)
	}

	if got := ClampCrawlWindow(0, DesktopCrawlWindow); got != 1 {
		t.Fatalf("ClampCrawlWindow(0) = %d, want 1", got)
	}
	if got := ClampCrawlWindow(99, DesktopCrawlWindow); got != 8 {
		t.Fatalf("ClampCrawlWindow(99) = %d, want 8", got)
	}
	if got := ClampCrawlWindow(5, DesktopCrawlWindow); got != 5 {
		t.Fatalf("ClampCrawlWindow(5) = %d, want 5", got)
	}

	// Empty batch leaves window unchanged.
	if got := AdjustCrawlWindow(4, nil, DesktopCrawlWindow); got != 4 {
		t.Fatalf("AdjustCrawlWindow empty = %d, want 4", got)
	}

	// Shrinks by windowSize/2 when troubled*3 >= len(batch).
	troubledBatch := []CrawlBatchSample{
		{FetchClass: domain.FetchClassError, ResponseTimeMs: 200, HTMLBytes: 10_000},
		{FetchClass: domain.FetchClassOK, RateLimited: true, ResponseTimeMs: 200, HTMLBytes: 10_000},
		{FetchClass: domain.FetchClassOK, ResponseTimeMs: 200, HTMLBytes: 10_000},
		{FetchClass: domain.FetchClassOK, ResponseTimeMs: 200, HTMLBytes: 10_000},
		{FetchClass: domain.FetchClassOK, ResponseTimeMs: 200, HTMLBytes: 10_000},
		{FetchClass: domain.FetchClassOK, ResponseTimeMs: 200, HTMLBytes: 10_000},
	}
	if got := AdjustCrawlWindow(6, troubledBatch, DesktopCrawlWindow); got != 3 {
		t.Fatalf("AdjustCrawlWindow troubled (2/6) = %d, want 3", got)
	}

	// Never shrinks below Min (1).
	slowOnly := []CrawlBatchSample{{FetchClass: domain.FetchClassOK, ResponseTimeMs: 10_000, HTMLBytes: 10_000}}
	if got := AdjustCrawlWindow(1, slowOnly, DesktopCrawlWindow); got != 1 {
		t.Fatalf("AdjustCrawlWindow min floor = %d, want 1", got)
	}

	// Small fast probe batch (<25) does NOT grow window.
	smallFast := make([]CrawlBatchSample, 5)
	for i := range smallFast {
		smallFast[i] = CrawlBatchSample{FetchClass: domain.FetchClassOK, ResponseTimeMs: 300, HTMLBytes: 10_000}
	}
	if got := AdjustCrawlWindow(4, smallFast, DesktopCrawlWindow); got != 4 {
		t.Fatalf("AdjustCrawlWindow small fast batch = %d, want 4", got)
	}

	// Full clean fast batch (>=25, troubled==0, fast*2>=len) grows by +2 up to Max.
	fullFast := make([]CrawlBatchSample, 25)
	for i := range fullFast {
		rt := 400
		if i >= 13 {
			rt = 2_000 // 13/25 fast => 13*2 = 26 >= 25
		}
		fullFast[i] = CrawlBatchSample{FetchClass: domain.FetchClassOK, ResponseTimeMs: rt, HTMLBytes: 10_000}
	}
	if got := AdjustCrawlWindow(4, fullFast, DesktopCrawlWindow); got != 6 {
		t.Fatalf("AdjustCrawlWindow full fast grow = %d, want 6", got)
	}
	if got := AdjustCrawlWindow(7, fullFast, DesktopCrawlWindow); got != 8 {
		t.Fatalf("AdjustCrawlWindow cap at max = %d, want 8", got)
	}
	if got := AdjustCrawlWindow(1, fullFast, RetryCrawlWindow); got != 2 {
		t.Fatalf("AdjustCrawlWindow retry cap at max = %d, want 2", got)
	}

	// Byte budget cap: 32 MiB budget / 10 MiB average = 3.
	heavyFast := make([]CrawlBatchSample, 25)
	for i := range heavyFast {
		heavyFast[i] = CrawlBatchSample{FetchClass: domain.FetchClassOK, ResponseTimeMs: 300, HTMLBytes: 10 * 1024 * 1024}
	}
	if got := AdjustCrawlWindow(4, heavyFast, DesktopCrawlWindow); got != 3 {
		t.Fatalf("AdjustCrawlWindow byte bound = %d, want 3", got)
	}

	// Retry byte budget cap: 8 MiB / 5 MiB = 1.
	retryHeavy := make([]CrawlBatchSample, 25)
	for i := range retryHeavy {
		retryHeavy[i] = CrawlBatchSample{FetchClass: domain.FetchClassOK, ResponseTimeMs: 300, HTMLBytes: 5 * 1024 * 1024}
	}
	if got := AdjustCrawlWindow(2, retryHeavy, RetryCrawlWindow); got != 1 {
		t.Fatalf("AdjustCrawlWindow retry byte bound = %d, want 1", got)
	}
}

func TestParseRetryAfterMs(t *testing.T) {
	base := time.UnixMilli(0).UTC()
	tests := []struct {
		name   string
		header string
		wantMs int64
		wantOK bool
	}{
		{"empty", "", 0, false},
		{"zero seconds", "0", 0, true},
		{"integer seconds", "60", 60_000, true},
		{"trimmed seconds", "  15 ", 15_000, true},
		{"exactly max cooldown", "7200", 7_200_000, true},
		{"oversized integer capped finite", strings.Repeat("9", 310), 7_200_001, true},
		{"http date imf-fixdate", "Thu, 01 Jan 1970 00:01:00 GMT", 60_000, true},
		{"http date in past clamps to zero", "Wed, 31 Dec 1969 23:59:00 GMT", 0, true},
		{"negative invalid", "-10", 0, false},
		{"garbage invalid", "soon", 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseRetryAfterMs(tc.header, base)
			if ok != tc.wantOK || got != tc.wantMs {
				t.Errorf("ParseRetryAfterMs(%q) = (%d, %v), want (%d, %v)", tc.header, got, ok, tc.wantMs, tc.wantOK)
			}
		})
	}
}

func TestCrawlThrottleStateMachine(t *testing.T) {
	const (
		urlA = "https://example.com/a"
		urlB = "https://example.com/b"
		urlC = "https://example.com/c"
		urlD = "https://example.com/d"
	)

	t.Run("one retry per URL across chunks and served pages then gives up", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		th := NewCrawlThrottle(clk.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk.Now, clk.Sleep))

		retry, err := th.Backoff(urlA, "60")
		if err != nil || !retry {
			t.Fatalf("first Backoff(urlA) = (%v, %v), want (true, nil)", retry, err)
		}
		if got := th.State().IntervalMs; got != 2_000 {
			t.Fatalf("intervalMs after first 429 = %d, want 2000", got)
		}

		clk.Advance(60 * time.Second)
		prev := th.State()
		th = NewCrawlThrottle(clk.Now().Add(90*time.Second), &prev, nil, WithThrottleClock(clk.Now, clk.Sleep))

		if err := th.Recovered(urlB); err != nil {
			t.Fatalf("Recovered(urlB) err: %v", err)
		}
		retry, err = th.Backoff(urlA, "60")
		if err != nil || retry {
			t.Fatalf("second Backoff(urlA) = (%v, %v), want (false, nil)", retry, err)
		}
		if th.Stopped() {
			t.Fatalf("expected Stopped() == false after 1 given-up URL")
		}
		if got := th.State().GivenUpRun; got != 1 {
			t.Fatalf("GivenUpRun = %d, want 1", got)
		}
		if _, exists := th.State().Refusals[urlA]; exists {
			t.Fatalf("expected urlA removed from Refusals after give-up")
		}
	})

	t.Run("doubles intervalMs up to 10000ms and resets to 1000ms after 20 recovered pages", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		th := NewCrawlThrottle(clk.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk.Now, clk.Sleep))

		for _, u := range []string{urlA, urlB, urlC, urlD} {
			if _, err := th.Backoff(u, "1"); err != nil {
				t.Fatalf("Backoff(%s) err: %v", u, err)
			}
			clk.Advance(time.Second)
		}
		if got := th.State().IntervalMs; got != 10_000 {
			t.Fatalf("intervalMs after 4 unique URL 429s = %d, want 10000", got)
		}

		for i := 0; i < 9; i++ {
			if err := th.Recovered(urlA); err != nil {
				t.Fatalf("Recovered err: %v", err)
			}
		}
		prev := th.State()
		th = NewCrawlThrottle(clk.Now().Add(90*time.Second), &prev, nil, WithThrottleClock(clk.Now, clk.Sleep))
		for i := 0; i < 10; i++ {
			if err := th.Recovered(urlA); err != nil {
				t.Fatalf("Recovered err: %v", err)
			}
		}
		if got := th.State().IntervalMs; got != 10_000 {
			t.Fatalf("after 19 recoveries intervalMs = %d, want 10000", got)
		}
		if err := th.Recovered(urlA); err != nil {
			t.Fatalf("20th Recovered err: %v", err)
		}
		if got := th.State().IntervalMs; got != 1_000 {
			t.Fatalf("after 20 recoveries intervalMs = %d, want 1000", got)
		}
	})

	t.Run("stops at 3 consecutive refused URLs without recovery between them", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		th := NewCrawlThrottle(clk.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk.Now, clk.Sleep))

		for _, u := range []string{urlA, urlB} {
			if err := th.Refuse(u, "1"); err != nil {
				t.Fatalf("Refuse err: %v", err)
			}
			clk.Advance(time.Second)
		}
		if err := th.Recovered(urlC); err != nil {
			t.Fatalf("Recovered err: %v", err)
		}
		for _, u := range []string{urlC, urlD} {
			if err := th.Refuse(u, "1"); err != nil {
				t.Fatalf("Refuse err: %v", err)
			}
			clk.Advance(time.Second)
		}
		if th.Stopped() {
			t.Fatalf("expected Stopped() == false after 2 refused URLs post-recovery")
		}
		if err := th.Refuse(urlA, "1"); err != nil {
			t.Fatalf("3rd Refuse err: %v", err)
		}
		if !th.Stopped() {
			t.Fatalf("expected Stopped() == true at givenUpRun >= 3")
		}
		if th.Ready(context.Background()) {
			t.Fatalf("expected Ready() == false once stopped")
		}
	})

	t.Run("stops once cumulative cooldown exceeds 2 hours even with recoveries between", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		th := NewCrawlThrottle(clk.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk.Now, clk.Sleep))

		retry, err := th.Backoff(urlA, "4000")
		if err != nil || !retry {
			t.Fatalf("first 4000s Backoff = (%v, %v), want (true, nil)", retry, err)
		}
		clk.Advance(4000 * time.Second)
		if err := th.Recovered(urlA); err != nil {
			t.Fatalf("Recovered err: %v", err)
		}
		prev := th.State()
		th = NewCrawlThrottle(clk.Now().Add(90*time.Second), &prev, nil, WithThrottleClock(clk.Now, clk.Sleep))

		retry, err = th.Backoff(urlB, "4000")
		if err != nil || retry {
			t.Fatalf("second 4000s Backoff = (%v, %v), want (false, nil)", retry, err)
		}
		if !th.Stopped() {
			t.Fatalf("expected Stopped() == true when cooldownMs > 7200000 (got %d)", th.State().CooldownMs)
		}
		if th.Ready(context.Background()) {
			t.Fatalf("expected Ready() == false after 2h cooldown exceeded")
		}
		if clk.SleepCalls() != 0 {
			t.Fatalf("expected zero sleeps when stopped, got %d", clk.SleepCalls())
		}
	})

	t.Run("Ready returns false immediately when readyAt >= deadlineAt without sleeping", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		th := NewCrawlThrottle(clk.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk.Now, clk.Sleep))

		retry, err := th.Backoff(urlA, "600")
		if err != nil || !retry {
			t.Fatalf("600s Backoff = (%v, %v), want (true, nil)", retry, err)
		}
		if th.Ready(context.Background()) {
			t.Fatalf("expected Ready() == false when pausedUntil >= deadlineAt")
		}
		if th.Stopped() {
			t.Fatalf("deferring past chunk deadline must not mark throttle Stopped")
		}
		if clk.SleepCalls() != 0 {
			t.Fatalf("expected Ready() to return immediately with 0 sleep calls, got %d", clk.SleepCalls())
		}
	})

	t.Run("Ready waits for in-flight persist checkpoint and fails closed on persist error", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		startedPersist := make(chan struct{})
		releasePersist := make(chan error, 1)

		th := NewCrawlThrottle(
			clk.Now().Add(90*time.Second),
			nil,
			func(_ domain.CrawlThrottleState) error {
				close(startedPersist)
				return <-releasePersist
			},
			WithThrottleClock(clk.Now, clk.Sleep),
		)

		backoffDone := make(chan error, 1)
		go func() {
			_, err := th.Backoff(urlA, "1")
			backoffDone <- err
		}()
		<-startedPersist

		readyResult := make(chan bool, 1)
		go func() {
			readyResult <- th.Ready(context.Background())
		}()

		select {
		case got := <-readyResult:
			t.Fatalf("Ready() returned (%v) before persist completed", got)
		case <-time.After(15 * time.Millisecond):
		}

		releasePersist <- errors.New("postgres write failed")
		if err := <-backoffDone; err == nil {
			t.Fatalf("expected Backoff to return persist error")
		}
		if got := <-readyResult; got {
			t.Fatalf("expected Ready() == false after persist failure")
		}
		if !th.CheckpointFailed() || !th.Stopped() {
			t.Fatalf("expected CheckpointFailed && Stopped after persist failure")
		}
	})

	t.Run("concurrent 8 workers are race-free and serialize persist snapshots", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		var (
			activePersists atomic.Int32
			maxConcurrent  atomic.Int32
			persistCalls   atomic.Int32
		)
		th := NewCrawlThrottle(
			clk.Now().Add(10*time.Minute),
			nil,
			func(_ domain.CrawlThrottleState) error {
				cur := activePersists.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				persistCalls.Add(1)
				activePersists.Add(-1)
				return nil
			},
			WithThrottleClock(clk.Now, clk.Sleep),
		)

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				u := fmt.Sprintf("https://example.com/p/%d", id)
				_ = th.Ready(context.Background())
				if id%2 == 0 {
					_, _ = th.Backoff(u, "1")
				} else {
					_ = th.Recovered(u)
				}
				_ = th.State()
				_ = th.Stopped()
			}(i)
		}
		wg.Wait()

		if maxConcurrent.Load() > 1 {
			t.Fatalf("persist callback executed concurrently (%d overlap), expected strictly serialized", maxConcurrent.Load())
		}
		if persistCalls.Load() == 0 {
			t.Fatalf("expected at least one persist call")
		}
	})

	t.Run("spaces sequential starts, pauses 30s without Retry-After, and honors HTTP-date", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		th := NewCrawlThrottle(clk.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk.Now, clk.Sleep))

		starts := make([]int64, 0, 3)
		for i := 0; i < 3; i++ {
			if !th.Ready(context.Background()) {
				t.Fatalf("Ready #%d returned false", i)
			}
			starts = append(starts, clk.Now().UnixMilli())
		}
		if starts[0] != 0 || starts[1] != 1_000 || starts[2] != 2_000 {
			t.Fatalf("sequential starts = %v, want [0 1000 2000]", starts)
		}

		// First 429 without Retry-After pauses 30s and doubles intervalMs to 2000ms.
		retry, err := th.Backoff(urlA, "")
		if err != nil || !retry {
			t.Fatalf("Backoff(urlA, empty) = (%v, %v), want (true, nil)", retry, err)
		}
		if got := th.State().PausedUntil; got != 32_000 {
			t.Fatalf("PausedUntil = %d, want 32000", got)
		}
		if !th.Ready(context.Background()) {
			t.Fatalf("Ready after 30s pause returned false")
		}
		if got := clk.Now().UnixMilli(); got != 32_000 {
			t.Fatalf("resumed at %dms, want 32000ms", got)
		}

		// Preserves request spacing across chunk boundary.
		prev := th.State()
		nextChunk := NewCrawlThrottle(clk.Now().Add(90*time.Second), &prev, nil, WithThrottleClock(clk.Now, clk.Sleep))
		if !nextChunk.Ready(context.Background()) {
			t.Fatalf("nextChunk.Ready returned false")
		}
		if got := clk.Now().UnixMilli(); got != 34_000 {
			t.Fatalf("nextChunk resumed at %dms, want 34000ms (2000ms interval)", got)
		}

		// Honors RFC 9110 HTTP-date Retry-After.
		clk2 := fakeclock.New(time.UnixMilli(0).UTC())
		th2 := NewCrawlThrottle(clk2.Now().Add(90*time.Second), nil, nil, WithThrottleClock(clk2.Now, clk2.Sleep))
		if _, err := th2.Backoff(urlA, "Thu, 01 Jan 1970 00:01:00 GMT"); err != nil {
			t.Fatalf("Backoff HTTP-date err: %v", err)
		}
		if !th2.Ready(context.Background()) {
			t.Fatalf("Ready after HTTP-date returned false")
		}
		if got := clk2.Now().UnixMilli(); got != 60_000 {
			t.Fatalf("resumed after HTTP-date at %dms, want 60000ms", got)
		}
	})

	t.Run("Ready stops cleanly on context cancellation while sleeping", func(t *testing.T) {
		clk := fakeclock.New(time.UnixMilli(0).UTC())
		ctx, cancel := context.WithCancel(context.Background())
		th := NewCrawlThrottle(
			clk.Now().Add(90*time.Second),
			nil,
			nil,
			WithThrottleClock(clk.Now, func(c context.Context, _ time.Duration) error {
				cancel()
				return c.Err()
			}),
		)
		if _, err := th.Backoff(urlA, "5"); err != nil {
			t.Fatalf("Backoff err: %v", err)
		}
		if th.Ready(ctx) {
			t.Fatalf("expected Ready(ctx) == false when context is cancelled during sleep")
		}
	})
}

func TestDiscoveryRateLimitWait(t *testing.T) {
	clk := fakeclock.New(time.UnixMilli(0).UTC())
	wait := NewDiscoveryRateLimitWait(WithThrottleClock(clk.Now, clk.Sleep))

	// First wait: 50s (within 120s budget).
	if !wait(context.Background(), "50") {
		t.Fatalf("expected first 50s discovery wait to succeed")
	}
	if clk.TotalSlept() != 50*time.Second {
		t.Fatalf("totalSlept = %v, want 50s", clk.TotalSlept())
	}

	// Second wait: 90s header capped at 60s DiscoveryWaitMs -> total 110s <= 120s.
	if !wait(context.Background(), "90") {
		t.Fatalf("expected second capped 60s discovery wait to succeed")
	}
	if clk.TotalSlept() != 110*time.Second {
		t.Fatalf("totalSlept = %v, want 110s", clk.TotalSlept())
	}

	// Third wait: 20s -> 110s + 20s = 130s > 120s budget -> returns false without sleeping.
	if wait(context.Background(), "20") {
		t.Fatalf("expected third discovery wait exceeding 120s budget to return false")
	}
	if clk.TotalSlept() != 110*time.Second {
		t.Fatalf("over-budget call slept unexpectedly: totalSlept = %v", clk.TotalSlept())
	}

	// Concurrent calls share the same pause window safely under -race.
	// The clock stays frozen across these sleeps so that all five callers observe
	// the same pause window.
	clk2 := fakeclock.New(time.UnixMilli(0).UTC())
	frozenSleep := func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	sharedWait := NewDiscoveryRateLimitWait(WithThrottleClock(clk2.Now, frozenSleep))
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sharedWait(context.Background(), "45") {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 5 {
		t.Fatalf("all 5 simultaneous 429s sharing one 45s pause should fit in 120s budget; got %d", okCount.Load())
	}
}

func TestCountWords_SevenSpacelessScripts(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
	}{
		{
			name: "empty and whitespace",
			text: "   \t\n  ",
			want: 0,
		},
		{
			name: "space separated latin and southeast asian latin scripts",
			text: "Selamat datang ke Kuala Lumpur 2026",
			want: 6,
		},
		{
			name: "16-rune Han equals 8 words",
			text: "\u5409\u9686\u5761\u662f\u4e1c\u5357\u4e9a\u589e\u957f\u6700\u5feb\u7684\u79d1\u6280\u4e2d\u5fc3",
			want: 8,
		},
		{
			name: "single Han rune equals 1 word",
			text: "\u9053",
			want: 1,
		},
		{
			name: "mixed JP 2-Han + 1-Hiragana + 4-Han + 3-Katakana with prolonged mark equals 5",
			text: "\u6771\u4eac\u306e\u691c\u7d22\u6700\u9069\u30c4\u30fc\u30eb",
			want: 5,
		},
		{
			name: "longer hiragana and katakana runs",
			text: "\u3042\u3044\u3046\u3048\u304a\u304b\u304d \u30a2\u30a4\u30a6\u30a8\u30aa\u30fc\u30ab",
			want: 5, // 7 Hiragana -> ceil(7/3)=3, 7 Katakana -> ceil(7/4)=2
		},
		{
			name: "mixed Latin Han digits with spaces",
			text: "KLCC \u4f01\u4e1a\u670d\u52a1 2026",
			want: 4,
		},
		{
			name: "mixed Latin Han digits without spaces",
			text: "KLCC\u4f01\u4e1a\u670d\u52a12026",
			want: 4,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CountWords(tc.text); got != tc.want {
				t.Fatalf("CountWords(%q) = %d, want %d", tc.text, got, tc.want)
			}
		})
	}

	// 600-base-letter Thai, Lao, Khmer, and Myanmar strings with Mn/Mc combining marks
	// interspersed: must yield >= 150 words and combining marks must NOT inflate base count.
	seaScripts := []struct {
		name     string
		baseText string
		marked   string
	}{
		{
			name:     "Thai with Mn marks",
			baseText: strings.Repeat("\u0e01\u0e02\u0e04\u0e07", 150),                         // 600 base letters
			marked:   strings.Repeat("\u0e01\u0e34\u0e02\u0e49\u0e04\u0e38\u0e07\u0e48", 150), // +600 Mn marks
		},
		{
			name:     "Lao with Mn marks",
			baseText: strings.Repeat("\u0e81\u0e82\u0e84\u0e87", 150),
			marked:   strings.Repeat("\u0e81\u0eb4\u0e82\u0ec9\u0e84\u0eb8\u0e87\u0ec8", 150),
		},
		{
			name:     "Khmer with Mn and Mc marks",
			baseText: strings.Repeat("\u1780\u1781\u1782\u1784", 150),
			marked:   strings.Repeat("\u1780\u17b6\u1781\u17b7\u1782\u17d2\u1784\u17c1", 150), // Mc (17B6,17C1) + Mn (17B7,17D2)
		},
		{
			name:     "Myanmar with Mn and Mc marks",
			baseText: strings.Repeat("\u1000\u1001\u1002\u1004", 150),
			marked:   strings.Repeat("\u1000\u102c\u1001\u102d\u1002\u1031\u1004\u103a", 150), // Mc (102C,1031) + Mn (102D,103A)
		},
	}

	for _, sc := range seaScripts {
		t.Run(sc.name, func(t *testing.T) {
			baseCount := CountWords(sc.baseText)
			markedCount := CountWords(sc.marked)
			if baseCount < 150 {
				t.Fatalf("%s base word count = %d, want >= 150", sc.name, baseCount)
			}
			if markedCount != baseCount {
				t.Fatalf("%s combining marks inflated count: marked=%d, base=%d", sc.name, markedCount, baseCount)
			}
		})
	}
}

func TestAnalyzeHTML_BoundsSvgTitleNestedAnchorsAndAppShell(t *testing.T) {
	const pageURL = "https://example.com/blog/post"
	auditID := uuid.New()

	t.Run("svg title is ignored and triggers missing-title", func(t *testing.T) {
		raw := `<!doctype html><html><head><meta name="Description" content="  Good meta description with enough characters to avoid short warnings here.  "></head><body><svg><title>Icon</title><text>Hidden SVG</text></svg><h1>Heading</h1><p>Body text.</p></body></html>`
		analysis, bytesRead, err := AnalyzeHTML(strings.NewReader(raw), pageURL, 200, 120, nil)
		if err != nil {
			t.Fatalf("AnalyzeHTML err: %v", err)
		}
		if bytesRead != len(raw) {
			t.Fatalf("bytesRead = %d, want %d", bytesRead, len(raw))
		}
		if analysis.Title != "" {
			t.Fatalf("Title = %q, want empty (SVG title must be ignored)", analysis.Title)
		}
		if analysis.MetaDescription != "Good meta description with enough characters to avoid short warnings here." {
			t.Fatalf("MetaDescription = %q", analysis.MetaDescription)
		}
		if strings.Contains(analysis.BodyText, "Hidden SVG") {
			t.Fatalf("BodyText unexpectedly included SVG text: %q", analysis.BodyText)
		}

		res := BuildCrawledPageResult(auditID, pageURL, 200, domain.FetchClassOK, nil, 120, "", nil, nil, false, true, []byte(raw), false)
		issues := RunPageReporters(res)
		foundMissingTitle := false
		for _, iss := range issues {
			if iss.IssueType == "missing-title" {
				foundMissingTitle = true
			}
		}
		if !foundMissingTitle {
			t.Fatalf("expected missing-title issue when only <svg><title> exists; got %+v", issues)
		}
	})

	t.Run("nested anchors implicitly close outer anchor and preserve both anchors", func(t *testing.T) {
		raw := `<html><body><a href="/outer">Card <a href="/inner" rel="NoFollow">CTA</a></a><a href="javascript:void(0)">JS</a><a href="mailto:hi@example.com">Mail</a><a href="tel:123">Tel</a><a href="#sec">Hash</a></body></html>`
		analysis, _, err := AnalyzeHTML(strings.NewReader(raw), pageURL, 200, 50, nil)
		if err != nil {
			t.Fatalf("AnalyzeHTML err: %v", err)
		}
		if len(analysis.Links) != 2 {
			t.Fatalf("len(Links) = %d, want 2 (%+v)", len(analysis.Links), analysis.Links)
		}
		if analysis.Links[0].TargetURL != "https://example.com/outer" || analysis.Links[0].Anchor == nil || *analysis.Links[0].Anchor != "Card" {
			t.Fatalf("Links[0] = %+v, want target https://example.com/outer anchor Card", analysis.Links[0])
		}
		if analysis.Links[1].TargetURL != "https://example.com/inner" || analysis.Links[1].Anchor == nil || *analysis.Links[1].Anchor != "CTA" || !analysis.Links[1].IsNofollow {
			t.Fatalf("Links[1] = %+v, want target https://example.com/inner anchor CTA nofollow=true", analysis.Links[1])
		}
	})

	t.Run("empty H1 yields h1Count 0 and decorative empty alt does not count as missing", func(t *testing.T) {
		raw := `<html><head><title>Valid Page Title For Testing</title></head><body><h1>   </h1><img src="/a.png" alt=""><img src="/b.png"><img src="/c.png" alt="Photo"/><noscript><img src="/ignored.png"><a href="/ignored">Ignored</a></noscript></body></html>`
		res := BuildCrawledPageResult(auditID, pageURL, 200, domain.FetchClassOK, nil, 80, "", nil, nil, false, true, []byte(raw), false)
		if res.H1Count != 0 {
			t.Fatalf("H1Count = %d, want 0", res.H1Count)
		}
		if res.ImagesTotal != 3 {
			t.Fatalf("ImagesTotal = %d, want 3 (noscript img must be ignored)", res.ImagesTotal)
		}
		if res.ImagesMissingAlt != 1 {
			t.Fatalf("ImagesMissingAlt = %d, want 1", res.ImagesMissingAlt)
		}
		if len(res.Links) != 0 {
			t.Fatalf("len(Links) = %d, want 0 (noscript link must be ignored)", len(res.Links))
		}
		issues := RunPageReporters(res)
		hasMissingH1 := false
		hasMissingAlt := false
		for _, iss := range issues {
			if iss.IssueType == "missing-h1" {
				hasMissingH1 = true
			}
			if iss.IssueType == "images-missing-alt" {
				hasMissingAlt = true
			}
		}
		if !hasMissingH1 || !hasMissingAlt {
			t.Fatalf("expected missing-h1 and images-missing-alt, got %+v", issues)
		}
	})

	t.Run("app shell detection sets JavascriptShell true and ContentHash nil", func(t *testing.T) {
		raw := `<div id="__next">Loading...</div><script type="module" src="/m.js"></script>`
		analysis, _, err := AnalyzeHTML(strings.NewReader(raw), pageURL, 200, 90, nil)
		if err != nil {
			t.Fatalf("AnalyzeHTML err: %v", err)
		}
		if !analysis.JavascriptShell {
			t.Fatalf("expected JavascriptShell == true")
		}

		res := BuildCrawledPageResult(auditID, pageURL, 200, domain.FetchClassOK, nil, 90, "", nil, nil, false, true, []byte(raw), false)
		if !res.JavascriptShell {
			t.Fatalf("expected CrawledPageResult.JavascriptShell == true")
		}
		if res.ContentHash != nil {
			t.Fatalf("expected CrawledPageResult.ContentHash == nil for JS shell, got %q", *res.ContentHash)
		}

		// Counterexample: ld+json script only is not executable, so not a JS shell.
		nonShell := `<div id="__next">Loading...</div><script type="application/ld+json">{"@type":"WebPage"}</script>`
		resNonShell := BuildCrawledPageResult(auditID, pageURL, 200, domain.FetchClassOK, nil, 90, "", nil, nil, false, true, []byte(nonShell), false)
		if resNonShell.JavascriptShell {
			t.Fatalf("expected ld+json only page NOT to be classified as JavascriptShell")
		}
		if !resNonShell.HasStructuredData {
			t.Fatalf("expected HasStructuredData == true")
		}
		if resNonShell.ContentHash == nil {
			t.Fatalf("expected non-nil ContentHash for non-shell page with body text")
		}
	})

	t.Run("app shell detection works when optional closing </head> tag is omitted before <body>", func(t *testing.T) {
		raw := `<!doctype html><html><head><title>SPA</title><meta name="viewport" content="width=device-width"><body><div id="__next">Loading...</div><script type="module" src="/m.js"></script></body></html>`
		analysis, _, err := AnalyzeHTML(strings.NewReader(raw), pageURL, 200, 90, nil)
		if err != nil {
			t.Fatalf("AnalyzeHTML err: %v", err)
		}
		if !analysis.JavascriptShell {
			t.Fatalf("expected JavascriptShell == true when </head> is omitted before <body>")
		}
		if analysis.Title != "SPA" {
			t.Fatalf("Title = %q, want SPA", analysis.Title)
		}

		res := BuildCrawledPageResult(auditID, pageURL, 200, domain.FetchClassOK, nil, 90, "", nil, nil, false, true, []byte(raw), false)
		if !res.JavascriptShell || res.ContentHash != nil {
			t.Fatalf("expected JavascriptShell=true and ContentHash=nil, got shell=%v hash=%v", res.JavascriptShell, res.ContentHash)
		}
	})

	t.Run("caps HTML bytes, extracted links, extracted images, anchor runes, and strips NULs", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("<html><head><title>First\x00Title</title><title>Second</title>")
		sb.WriteString(`<link rel="canonical" href="/canon?utm_source=nl&b=2&a=1">`)
		sb.WriteString(`<link rel="alternate" hreflang="en" href="/en">`)
		sb.WriteString("</head><body>")
		longAnchor := strings.Repeat("\u4e2d", 250)
		sb.WriteString(fmt.Sprintf(`<a href="/long-anchor">%s</a>`, longAnchor))
		for i := 0; i < 1050; i++ {
			sb.WriteString(fmt.Sprintf(`<a href="/p/%d">L%d</a>`, i, i))
		}
		for i := 0; i < 1050; i++ {
			sb.WriteString(fmt.Sprintf(`<img src="/i/%d.png" alt="a">`, i))
		}
		sb.WriteString("</body></html>")

		analysis, _, err := AnalyzeHTML(strings.NewReader(sb.String()), pageURL, 200, 100, nil)
		if err != nil {
			t.Fatalf("AnalyzeHTML err: %v", err)
		}
		if analysis.Title != "FirstTitle" {
			t.Fatalf("Title = %q, want FirstTitle (NUL stripped, first wins)", analysis.Title)
		}
		if analysis.Canonical == nil || *analysis.Canonical != "https://example.com/canon?a=1&b=2&utm_source=nl" {
			t.Fatalf("Canonical = %v, want canonical with tracking params kept", analysis.Canonical)
		}
		if len(analysis.HreflangTags) != 1 || analysis.HreflangTags[0] != "en" {
			t.Fatalf("HreflangTags = %v, want [en]", analysis.HreflangTags)
		}
		if len(analysis.Links) != MaxExtractedLinks {
			t.Fatalf("len(Links) = %d, want %d", len(analysis.Links), MaxExtractedLinks)
		}
		if analysis.Links[0].Anchor == nil || utf8.RuneCountInString(*analysis.Links[0].Anchor) != MaxAnchorChars {
			t.Fatalf("anchor rune count = %d, want %d", utf8.RuneCountInString(*analysis.Links[0].Anchor), MaxAnchorChars)
		}
		if len(analysis.Images) != MaxExtractedImages {
			t.Fatalf("len(Images) = %d, want %d", len(analysis.Images), MaxExtractedImages)
		}

		oversized := strings.Repeat("a ", MaxHTMLBytes) // > 2 MiB
		_, bytesRead, err := AnalyzeHTML(strings.NewReader(oversized), pageURL, 200, 100, nil)
		if err != nil {
			t.Fatalf("AnalyzeHTML oversized err: %v", err)
		}
		if bytesRead != MaxHTMLBytes {
			t.Fatalf("bytesRead = %d, want capped %d", bytesRead, MaxHTMLBytes)
		}
	})
}

func TestRunPageReporters_ShortCircuitsAndTruncation(t *testing.T) {
	healthyLink := PageLink{
		TargetURL:  "https://example.com/catalog",
		IsInternal: true,
	}
	basePage := func() CrawledPageResult {
		depth := 1
		hash := "deadbeef"
		return CrawledPageResult{
			ID:              "page-1",
			URL:             "https://example.com/a",
			StatusCode:      200,
			FetchClass:      domain.FetchClassOK,
			Title:           "A perfectly reasonable page title",
			MetaDescription: "A reasonable meta description that says something useful about this page.",
			H1Count:         1,
			HeadingOrder:    []int{1, 2, 3},
			WordCount:       500,
			ContentHash:     &hash,
			IsHTML:          true,
			HTMLBytes:       4096,
			Links:           []PageLink{healthyLink},
			IsIndexable:     true,
			ResponseTimeMs:  200,
			CrawlDepth:      &depth,
			InSitemap:       true,
		}
	}

	issueCodes := func(issues []DetectedIssue) []string {
		out := make([]string, len(issues))
		for i, iss := range issues {
			out[i] = iss.IssueType
		}
		return out
	}

	if got := issueCodes(RunPageReporters(basePage())); len(got) != 0 {
		t.Fatalf("healthy page issues = %v, want empty", got)
	}

	// Short-circuit matrix.
	shortCircuits := []struct {
		name   string
		mutate func(*CrawledPageResult)
		want   []string
	}{
		{
			name: "blocked short-circuits",
			mutate: func(p *CrawledPageResult) {
				p.FetchClass = domain.FetchClassBlocked
				p.StatusCode = 403
				p.Title = ""
				p.ResponseTimeMs = 3000
			},
			want: []string{"blocked-page"},
		},
		{
			name: "rate_limited short-circuits",
			mutate: func(p *CrawledPageResult) {
				p.FetchClass = domain.FetchClassRateLimited
				p.StatusCode = 429
				p.Title = ""
				p.ResponseTimeMs = 3000
			},
			want: []string{"rate-limited-page"},
		},
		{
			name: "error emits nothing",
			mutate: func(p *CrawledPageResult) {
				p.FetchClass = domain.FetchClassError
				p.StatusCode = 0
				p.Title = ""
			},
			want: []string{},
		},
		{
			name: "500 server error short-circuits",
			mutate: func(p *CrawledPageResult) {
				p.StatusCode = 500
				p.Title = ""
			},
			want: []string{"server-error"},
		},
		{
			name: "404 broken page short-circuits",
			mutate: func(p *CrawledPageResult) {
				p.StatusCode = 404
				p.Title = ""
			},
			want: []string{"broken-page"},
		},
		{
			name: "301 redirect emits nothing",
			mutate: func(p *CrawledPageResult) {
				p.StatusCode = 301
				target := "https://example.com/b"
				p.RedirectURL = &target
				p.Title = ""
			},
			want: []string{},
		},
		{
			name: "non-HTML 200 slow emits ONLY slow-response",
			mutate: func(p *CrawledPageResult) {
				p.IsHTML = false
				p.ResponseTimeMs = 1800
				p.Title = ""
				p.MetaDescription = ""
				p.H1Count = 0
				p.WordCount = 0
				p.Links = nil
			},
			want: []string{"slow-response"},
		},
		{
			name: "javascriptShell emits ONLY javascript-rendering-suspected and skips 12 content rules",
			mutate: func(p *CrawledPageResult) {
				p.JavascriptShell = true
				p.WordCount = 2
				p.Title = ""
				p.MetaDescription = ""
				p.H1Count = 0
				p.ImagesTotal = 2
				p.ImagesMissingAlt = 2
				p.Links = nil
			},
			want: []string{"javascript-rendering-suspected"},
		},
	}

	for _, tc := range shortCircuits {
		t.Run(tc.name, func(t *testing.T) {
			p := basePage()
			tc.mutate(&p)
			got := issueCodes(RunPageReporters(p))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("RunPageReporters() = %v, want %v", got, tc.want)
			}
		})
	}

	// Title and meta description rune-length truncation at 100 runes + "\u2026".
	t.Run("title-too-long and meta-description-too-long truncation", func(t *testing.T) {
		p72 := basePage()
		p72.Title = strings.Repeat("a", 72)
		issues72 := RunPageReporters(p72)
		if len(issues72) != 1 || issues72[0].IssueType != "title-too-long" {
			t.Fatalf("72-rune title issues = %+v", issues72)
		}
		if issues72[0].Details["length"] != 72 || issues72[0].Details["max"] != 60 || issues72[0].Details["title"] != p72.Title {
			t.Fatalf("72-rune title details = %+v", issues72[0].Details)
		}

		p110 := basePage()
		p110.Title = strings.Repeat("\u6d4b", 110)
		p110.MetaDescription = strings.Repeat("d", 195)
		issues110 := RunPageReporters(p110)
		if len(issues110) != 2 {
			t.Fatalf("expected 2 issues (title-too-long, meta-description-too-long), got %+v", issues110)
		}
		wantTruncTitle := strings.Repeat("\u6d4b", 100) + "\u2026"
		if issues110[0].Details["title"] != wantTruncTitle || issues110[0].Details["length"] != 110 {
			t.Fatalf("110-rune title details = %+v, want truncated title len 100+ellipsis", issues110[0].Details)
		}
		wantTruncDesc := strings.Repeat("d", 100) + "\u2026"
		if issues110[1].Details["description"] != wantTruncDesc || issues110[1].Details["length"] != 195 || issues110[1].Details["max"] != 160 {
			t.Fatalf("195-rune meta desc details = %+v", issues110[1].Details)
		}
	})

	// Canonical conflict, canonicalized, noindex, deep page, and deterministic ID.
	t.Run("indexability canonical depth and deterministic AuditIssue ID", func(t *testing.T) {
		p := basePage()
		p.IsIndexable = false
		rm := "noindex"
		p.RobotsMeta = &rm
		hc := "https://example.com/html-canon"
		hdrc := "https://example.com/header-canon"
		p.CanonicalURL = &hc
		p.HeaderCanonicalURL = &hdrc
		d := 5
		p.CrawlDepth = &d
		p.WordCount = 10 // noindex gates thin-content
		p.Links = nil    // noindex gates no-outgoing-links

		issues := RunPageReporters(p)
		want := []string{"noindex-page", "canonical-conflict", "canonicalized-page", "deep-page"}
		if got := issueCodes(issues); !reflect.DeepEqual(got, want) {
			t.Fatalf("issues = %v, want %v", got, want)
		}
		auditID := uuid.New()
		converted, err := ToAuditIssue(auditID, issues[0])
		if err != nil {
			t.Fatalf("ToAuditIssue err: %v", err)
		}
		wantID := domain.DeterministicAuditRowID(auditID.String(), p.URL, "noindex-page", "")
		if converted.ID != wantID {
			t.Fatalf("AuditIssue.ID = %q, want %q", converted.ID, wantID)
		}
	})
}

type fakeFinalizeRepo struct {
	domain.AuditRepository
	mu             sync.Mutex
	audit          domain.Audit
	hasAudit       bool
	pages          []domain.SlimPage
	links          []domain.AuditPageLinkRow
	shellPageIDs   map[string]bool
	insertedIssues []domain.AuditIssue
	phaseUpdates   []domain.AuditPhase
	failedCode     domain.AuditErrorCode
	failedPhase    string
	failedDetail   string
	failCalled     bool
	completeCalled bool
	completePages  int
	completeReturn bool
}

func (f *fakeFinalizeRepo) GetAudit(_ context.Context, _, _ uuid.UUID) (domain.Audit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.hasAudit {
		return domain.Audit{}, domain.ErrNotFound
	}
	return f.audit, nil
}

func (f *fakeFinalizeRepo) UpdatePhaseAndProgress(_ context.Context, _ uuid.UUID, phase domain.AuditPhase, _, _, _, _, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phaseUpdates = append(f.phaseUpdates, phase)
	return nil
}

func (f *fakeFinalizeRepo) LoadFinalizeInputs(_ context.Context, _ uuid.UUID) ([]domain.SlimPage, []domain.AuditPageLinkRow, map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pages, f.links, f.shellPageIDs, nil
}

func (f *fakeFinalizeRepo) InsertIssuesBatch(_ context.Context, issues []domain.AuditIssue) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insertedIssues = append(f.insertedIssues, issues...)
	return nil
}

func (f *fakeFinalizeRepo) CompleteAuditAndPurgeTemp(_ context.Context, _ uuid.UUID, pagesCrawled int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalled = true
	f.completePages = pagesCrawled
	return f.completeReturn, nil
}

func (f *fakeFinalizeRepo) FailAudit(_ context.Context, _ uuid.UUID, errCode domain.AuditErrorCode, detail, failedPhase string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCalled = true
	f.failedCode = errCode
	f.failedDetail = detail
	f.failedPhase = failedPhase
	return nil
}

type fakeEventPublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

type publishedEvent struct {
	name    string
	payload any
}

func (p *fakeEventPublisher) Publish(event string, payload any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, publishedEvent{name: event, payload: payload})
}

func TestFinalizeChecks_DuplicatesRedirectsBrokenLinksOrphansAndExtSlot(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	strPtr := func(v string) *string { return &v }

	t.Run("FindDuplicates excludes noindex, shells, and canonicalized pages", func(t *testing.T) {
		pages := []domain.SlimPage{
			{ID: "p1", URL: "https://example.com/a", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, Title: strPtr("Same Title"), MetaDescription: strPtr("Same Desc"), ContentHash: strPtr("hash1"), WordCount: 200, IsIndexable: true},
			{ID: "p2", URL: "https://example.com/b", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, Title: strPtr("Same Title"), MetaDescription: strPtr("Same Desc"), ContentHash: strPtr("hash1"), WordCount: 200, IsIndexable: true},
			{ID: "p3", URL: "https://example.com/noindex", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, Title: strPtr("Same Title"), MetaDescription: strPtr("Same Desc"), ContentHash: strPtr("hash1"), WordCount: 200, IsIndexable: false},
			{ID: "p4", URL: "https://example.com/shell", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, Title: strPtr("Same Title"), MetaDescription: strPtr("Same Desc"), ContentHash: strPtr("hash1"), WordCount: 200, IsIndexable: true},
			{ID: "p5", URL: "https://example.com/canon", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, Title: strPtr("Same Title"), CanonicalURL: strPtr("https://example.com/a"), WordCount: 200, IsIndexable: true},
			{ID: "p6", URL: "https://example.com/empty1", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, ContentHash: strPtr("emptyhash"), WordCount: 0, IsIndexable: true},
			{ID: "p7", URL: "https://example.com/empty2", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, ContentHash: strPtr("emptyhash"), WordCount: 0, IsIndexable: true},
		}

		issues := FindDuplicates(pages, map[string]bool{"p4": true})
		// Expect 2 duplicate-title + 2 duplicate-meta-description + 2 duplicate-content = 6 issues (only p1 & p2).
		if len(issues) != 6 {
			t.Fatalf("FindDuplicates count = %d, want 6 (%+v)", len(issues), issues)
		}
		for _, iss := range issues {
			if iss.PageID == nil || (*iss.PageID != "p1" && *iss.PageID != "p2") {
				t.Fatalf("unexpected duplicate issue for excluded page: %+v", iss)
			}
			if iss.Details["groupSize"] != 2 {
				t.Fatalf("groupSize = %v, want 2", iss.Details["groupSize"])
			}
		}
	})

	t.Run("FindRedirectChainsAndLoops emits chain on head only and headless cycle once", func(t *testing.T) {
		pages := []domain.SlimPage{
			{ID: "a", URL: "https://example.com/a", StatusCode: intPtr(301), FetchClass: domain.FetchClassOK, RedirectURL: strPtr("https://example.com/b")},
			{ID: "b", URL: "https://example.com/b", StatusCode: intPtr(301), FetchClass: domain.FetchClassOK, RedirectURL: strPtr("https://example.com/c")},
			{ID: "c", URL: "https://example.com/c", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK},
			{ID: "x", URL: "https://example.com/x", StatusCode: intPtr(302), FetchClass: domain.FetchClassOK, RedirectURL: strPtr("https://example.com/y")},
			{ID: "y", URL: "https://example.com/y", StatusCode: intPtr(302), FetchClass: domain.FetchClassOK, RedirectURL: strPtr("https://example.com/x")},
		}

		issues := FindRedirectChainsAndLoops(pages)
		if len(issues) != 2 {
			t.Fatalf("FindRedirectChainsAndLoops count = %d, want 2 (%+v)", len(issues), issues)
		}
		if issues[0].IssueType != "redirect-chain" || issues[0].PageURL != "https://example.com/a" {
			t.Fatalf("issues[0] = %+v, want redirect-chain on /a", issues[0])
		}
		wantChainHops := []string{"https://example.com/a", "https://example.com/b", "https://example.com/c"}
		if !reflect.DeepEqual(issues[0].Details["hops"], wantChainHops) || issues[0].Details["finalUrl"] != "https://example.com/c" {
			t.Fatalf("redirect-chain details = %+v", issues[0].Details)
		}
		if issues[1].IssueType != "redirect-loop" || issues[1].PageURL != "https://example.com/x" {
			t.Fatalf("issues[1] = %+v, want redirect-loop on /x", issues[1])
		}
		wantLoopHops := []string{"https://example.com/x", "https://example.com/y", "https://example.com/x"}
		if !reflect.DeepEqual(issues[1].Details["hops"], wantLoopHops) {
			t.Fatalf("redirect-loop details = %+v, want hops %v", issues[1].Details, wantLoopHops)
		}
	})

	t.Run("FindBrokenInternalLinks flags 404 ok and ignores 403 blocked", func(t *testing.T) {
		pages := []domain.SlimPage{
			{ID: "src", URL: "https://example.com/", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK},
			{ID: "nf", URL: "https://example.com/missing", StatusCode: intPtr(404), FetchClass: domain.FetchClassOK},
			{ID: "blk", URL: "https://example.com/waf", StatusCode: intPtr(403), FetchClass: domain.FetchClassBlocked},
		}
		links := []domain.AuditPageLinkRow{
			{
				PageID:  "src",
				URL:     "https://example.com/",
				Targets: []string{"https://example.com/missing", "https://example.com/waf", "https://example.com/uncrawled", "https://example.com/missing"},
			},
		}
		issues := FindBrokenInternalLinks(pages, links)
		if len(issues) != 1 {
			t.Fatalf("FindBrokenInternalLinks count = %d, want 1 (%+v)", len(issues), issues)
		}
		if issues[0].IssueType != "broken-internal-link" || issues[0].DedupeKey != "https://example.com/missing" || issues[0].Details["targetStatus"] != 404 {
			t.Fatalf("broken link issue = %+v", issues[0])
		}
	})

	t.Run("FindOrphanPages ignores self-links and rescues redirect targets", func(t *testing.T) {
		pages := []domain.SlimPage{
			{ID: "home", URL: "https://example.com/", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK},
			{ID: "self", URL: "https://example.com/self-only", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK},
			{ID: "redir", URL: "https://example.com/old", StatusCode: intPtr(301), FetchClass: domain.FetchClassOK, RedirectURL: strPtr("https://example.com/rescued")},
			{ID: "rescued", URL: "https://example.com/rescued", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK},
			{ID: "linked", URL: "https://example.com/linked", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK},
		}
		links := []domain.AuditPageLinkRow{
			{PageID: "home", URL: "https://example.com/", Targets: []string{"https://example.com/linked"}},
			{PageID: "self", URL: "https://example.com/self-only", Targets: []string{"https://example.com/self-only"}},
		}

		issues := FindOrphanPages(pages, links, "https://example.com/")
		if len(issues) != 1 || issues[0].IssueType != "orphan-page" || issues[0].PageURL != "https://example.com/self-only" {
			t.Fatalf("FindOrphanPages = %+v, want only /self-only", issues)
		}
	})

	t.Run("RunFinalizePhase integrity guard fails audit when pagesCrawled > 0 and 0 persisted rows", func(t *testing.T) {
		repo := &fakeFinalizeRepo{completeReturn: true}
		broker := &fakeEventPublisher{}
		err := RunFinalizePhase(context.Background(), FinalizeInput{
			AuditID:        uuid.New(),
			ProjectID:      uuid.New(),
			StartURL:       "https://example.com/",
			PagesCrawled:   3,
			CrawlCompleted: true,
			Repo:           repo,
			Broker:         broker,
		})
		if err == nil {
			t.Fatalf("expected error from integrity guard, got nil")
		}
		if !repo.failCalled || repo.failedCode != domain.AuditErrorDBError {
			t.Fatalf("expected FailAudit with db_error, got called=%v code=%q", repo.failCalled, repo.failedCode)
		}
		if repo.completeCalled {
			t.Fatalf("CompleteAuditAndPurgeTemp must not be called when integrity guard fails")
		}
		if len(broker.events) != 0 {
			t.Fatalf("expected 0 broker events on integrity failure, got %d", len(broker.events))
		}
	})

	t.Run("RunFinalizePhase merges remote_api audit.page_analyzer_ext issues and writes audit_links cache", func(t *testing.T) {
		auditID := uuid.New()
		projectID := uuid.New()
		jobID := uuid.New()

		var receivedSnippet string
		var receivedHeaders map[string]string
		extServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var wire struct {
				Payload domain.AuditExtPayload `json:"payload"`
			}
			if decErr := json.NewDecoder(r.Body).Decode(&wire); decErr == nil {
				if wire.Payload.URL == "https://example.com/" && wire.Payload.HTMLSnippet != "" {
					receivedSnippet = wire.Payload.HTMLSnippet
					receivedHeaders = wire.Payload.Headers
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":         domain.StatusOK,
				"capability":     domain.CapAuditPageAnalyzerExt,
				"schema_version": domain.SchemaVersionV1,
				"result": map[string]any{
					"issues": []map[string]any{
						{
							"code":     "ext-structured-schema-gap",
							"severity": "warning",
							"message":  "Missing FAQPage schema",
						},
						{
							"code":     "ext-unknown-severity",
							"severity": "bogus-level",
							"message":  "Fallback severity check",
						},
					},
				},
				"meta": map[string]any{
					"provider_version": "ext-v1.2",
					"degraded":         false,
				},
			})
		}))
		defer extServer.Close()

		reg, err := provider.NewRegistry(
			config.APISwapConfig{
				BaseURL:        extServer.URL,
				APIKey:         "test-key",
				TimeoutMS:      5000,
				FallbackPolicy: config.FallbackPolicyFailClosed,
				Capabilities: map[string]config.CapabilitySlotConfig{
					domain.CapAuditPageAnalyzerExt: {Mode: config.ModeRemoteAPI},
				},
			},
			provider.LocalImplementations{},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback(netguard.WithTimeout(5*time.Second))),
		)
		if err != nil {
			t.Fatalf("provider.NewRegistry err: %v", err)
		}

		cacheStore := filecache.New(t.TempDir())
		snippetKey := fmt.Sprintf("%s/%s", auditID.String(), "p1")
		if err := cacheStore.Set("audit_snippets", snippetKey, 1, time.Hour, AuditHTMLSnippet{
			HTMLSnippet: "<html><body>Hello Ext</body></html>",
			Headers:     map[string]string{"content-type": "text/html"},
		}); err != nil {
			t.Fatalf("seed snippet err: %v", err)
		}
		oversizedKey := fmt.Sprintf("%s/%s", auditID.String(), "p2")
		if err := cacheStore.Set("audit_snippets", oversizedKey, 1, time.Hour, strings.Repeat("\u4e2d", 15000)); err != nil {
			t.Fatalf("seed oversized snippet err: %v", err)
		}

		repo := &fakeFinalizeRepo{
			pages: []domain.SlimPage{
				{ID: "p1", URL: "https://example.com/", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true, WordCount: 200},
				{ID: "p2", URL: "https://example.com/orphan", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true, WordCount: 200},
			},
			links: []domain.AuditPageLinkRow{
				{AuditID: auditID, PageID: "p1", URL: "https://example.com/", Targets: []string{"https://example.com/target"}},
			},
			shellPageIDs:   map[string]bool{},
			completeReturn: true,
		}
		broker := &fakeEventPublisher{}

		err = RunFinalizePhase(context.Background(), FinalizeInput{
			AuditID:        auditID,
			ProjectID:      projectID,
			JobID:          &jobID,
			StartURL:       "https://example.com/",
			Config:         domain.AuditConfig{MaxPages: 50},
			PagesCrawled:   2,
			CrawlCompleted: true,
			Repo:           repo,
			Cache:          cacheStore,
			Registry:       reg,
			Broker:         broker,
			ProjectDomain:  "example.com",
			ProjectLocale:  "en-US",
		})
		if err != nil {
			t.Fatalf("RunFinalizePhase err: %v", err)
		}

		if receivedSnippet != "<html><body>Hello Ext</body></html>" {
			t.Fatalf("ext analyzer received snippet = %q, want cached HTML snippet", receivedSnippet)
		}
		if receivedHeaders["content-type"] != "text/html" {
			t.Fatalf("ext analyzer received headers = %+v, want content-type=text/html", receivedHeaders)
		}
		bounded, _ := readCachedHTMLSnippet(cacheStore, auditID, "p2")
		if len(bounded) > MaxExtHTMLSnippetBytes || !utf8.ValidString(bounded) {
			t.Fatalf("oversized cached snippet len=%d validUTF8=%v, want <= %d and valid UTF-8", len(bounded), utf8.ValidString(bounded), MaxExtHTMLSnippetBytes)
		}

		foundExt := false
		foundFallbackSev := false
		foundOrphan := false
		for _, iss := range repo.insertedIssues {
			if iss.IssueType == "ext-structured-schema-gap" && iss.Severity == domain.IssueSeverityWarning {
				foundExt = true
				var det map[string]any
				if uErr := json.Unmarshal(iss.DetailsJSON, &det); uErr != nil {
					t.Fatalf("unmarshal ext issue details: %v", uErr)
				}
				if det["message"] != "Missing FAQPage schema" || det["provider_version"] != "ext-v1.2" || det["degraded"] != false {
					t.Fatalf("unexpected ext details: %+v", det)
				}
			}
			if iss.IssueType == "ext-unknown-severity" && iss.Severity == domain.IssueSeverityInfo {
				foundFallbackSev = true
			}
			if iss.IssueType == "orphan-page" && iss.PageURL == "https://example.com/orphan" {
				foundOrphan = true
			}
		}
		if !foundExt || !foundFallbackSev {
			t.Fatalf("expected ext-structured-schema-gap and info-fallback ext-unknown-severity merged into audit_issues; got %+v", repo.insertedIssues)
		}
		if !foundOrphan {
			t.Fatalf("expected orphan-page detected for /orphan; got %+v", repo.insertedIssues)
		}

		var snap domain.AuditLinksSnapshot
		ok, err := cacheStore.Get("audit_links", auditID.String(), 1, &snap)
		if err != nil || !ok {
			t.Fatalf("expected audit_links snapshot in filecache; ok=%v err=%v", ok, err)
		}
		if snap.AuditID != auditID {
			t.Fatalf("snapshot.AuditID = %v, want %v", snap.AuditID, auditID)
		}
		if gotOut := snap.Pages["p1"].Outlinks; !reflect.DeepEqual(gotOut, []string{"https://example.com/target"}) {
			t.Fatalf("p1 outlinks = %v, want [https://example.com/target]", gotOut)
		}
		if !repo.completeCalled || repo.completePages != 2 {
			t.Fatalf("expected CompleteAuditAndPurgeTemp(2), got called=%v pages=%d", repo.completeCalled, repo.completePages)
		}
		if len(broker.events) != 1 || broker.events[0].name != "audit.progress" {
			t.Fatalf("expected 1 terminal audit.progress event, got %+v", broker.events)
		}
	})

	t.Run("RunFinalizePhase stub mode, stop issue, orphan suppression, invalid ext severity fallback, and cancelled complete=false", func(t *testing.T) {
		auditID := uuid.New()
		projectID := uuid.New()

		// Stub registry (default) must perform zero ext calls and succeed.
		stubReg, err := provider.NewRegistry(config.APISwapConfig{
			TimeoutMS:      5000,
			FallbackPolicy: config.FallbackPolicyFailClosed,
		}, provider.LocalImplementations{})
		if err != nil {
			t.Fatalf("NewRegistry stub err: %v", err)
		}

		repo := &fakeFinalizeRepo{
			pages: []domain.SlimPage{
				{ID: "p1", URL: "https://example.com/", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true, WordCount: 200},
				{ID: "p2", URL: "https://example.com/orphan", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true, WordCount: 200},
			},
			links:          nil,
			shellPageIDs:   map[string]bool{},
			completeReturn: false, // simulates already-cancelled audit
		}
		broker := &fakeEventPublisher{}

		err = RunFinalizePhase(context.Background(), FinalizeInput{
			AuditID:        auditID,
			ProjectID:      projectID,
			StartURL:       "https://example.com/",
			Config:         domain.AuditConfig{MaxPages: 50, ExcludePaths: []string{"/admin/"}},
			PagesCrawled:   2,
			CrawlCompleted: true,
			StopIssueType:  "crawl-page-limit",
			StopDetails:    map[string]any{"pagesCrawled": 2, "urlsNotCrawled": 5},
			Repo:           repo,
			Registry:       stubReg,
			Broker:         broker,
		})
		if err != nil {
			t.Fatalf("RunFinalizePhase stub err: %v", err)
		}
		if len(broker.events) != 0 {
			t.Fatalf("expected 0 broker events when CompleteAuditAndPurgeTemp returns completed=false, got %d", len(broker.events))
		}
		foundStop := false
		for _, iss := range repo.insertedIssues {
			if iss.IssueType == "orphan-page" {
				t.Fatalf("orphan-page must be suppressed when ExcludePaths is non-empty")
			}
			if iss.IssueType == "crawl-page-limit" && iss.PageID == nil && iss.PageURL == "https://example.com/" {
				foundStop = true
			}
		}
		if !foundStop {
			t.Fatalf("expected crawl-page-limit stop issue with page_id=nil; got %+v", repo.insertedIssues)
		}

		// Suppress orphan-page on any early stop even when CrawlCompleted=true and ExcludePaths is empty (Spec §6.2 #23).
		earlyStopRepo := &fakeFinalizeRepo{
			pages: []domain.SlimPage{
				{ID: "p1", URL: "https://example.com/", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true, WordCount: 200},
				{ID: "p2", URL: "https://example.com/orphan", StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true, WordCount: 200},
			},
			links:          nil,
			shellPageIDs:   map[string]bool{},
			completeReturn: true,
		}
		err = RunFinalizePhase(context.Background(), FinalizeInput{
			AuditID:        auditID,
			ProjectID:      projectID,
			StartURL:       "https://example.com/",
			Config:         domain.AuditConfig{MaxPages: 50, ExcludePaths: nil},
			PagesCrawled:   2,
			CrawlCompleted: true,
			StopIssueType:  "crawl-page-limit",
			StopDetails:    map[string]any{"pagesCrawled": 2, "urlsNotCrawled": 5},
			Repo:           earlyStopRepo,
			Registry:       stubReg,
		})
		if err != nil {
			t.Fatalf("RunFinalizePhase early-stop err: %v", err)
		}
		foundEarlyStopIssue := false
		for _, iss := range earlyStopRepo.insertedIssues {
			if iss.IssueType == "orphan-page" {
				t.Fatalf("orphan-page must be suppressed when StopIssueType is non-empty even if CrawlCompleted=true and ExcludePaths is nil")
			}
			if iss.IssueType == "crawl-page-limit" {
				foundEarlyStopIssue = true
			}
		}
		if !foundEarlyStopIssue {
			t.Fatalf("expected crawl-page-limit issue; got %+v", earlyStopRepo.insertedIssues)
		}

		// Verify BuildLinkInspectorSnapshot caps at 50 inlinks/outlinks and excludes self-inlinks.
		manyPages := make([]domain.SlimPage, 60)
		manyLinks := make([]domain.AuditPageLinkRow, 60)
		allTargets := make([]string, 60)
		for i := 0; i < 60; i++ {
			u := fmt.Sprintf("https://example.com/p/%02d", i)
			id := fmt.Sprintf("id-%02d", i)
			manyPages[i] = domain.SlimPage{ID: id, URL: u, StatusCode: intPtr(200), FetchClass: domain.FetchClassOK}
			allTargets[i] = u
		}
		for i := 0; i < 60; i++ {
			manyLinks[i] = domain.AuditPageLinkRow{
				AuditID: auditID,
				PageID:  manyPages[i].ID,
				URL:     manyPages[i].URL,
				Targets: allTargets,
			}
		}
		snap := BuildLinkInspectorSnapshot(manyPages, manyLinks, 50)
		entry0 := snap.Pages["id-00"]
		if len(entry0.Outlinks) != 50 {
			t.Fatalf("len(Outlinks) = %d, want capped 50", len(entry0.Outlinks))
		}
		if len(entry0.Inlinks) != 50 {
			t.Fatalf("len(Inlinks) = %d, want capped 50", len(entry0.Inlinks))
		}
		for _, src := range entry0.Inlinks {
			if src == "https://example.com/p/00" {
				t.Fatalf("self-link must be excluded from inlinks")
			}
		}
	})
}
