package badseotest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// FixtureMode selects which deterministic site audit test topology Server serves.
type FixtureMode string

const (
	// ModeCatalog serves the full 33-defect main catalog (rules 1-28, /kitchen-sink,
	// blocked-target matrix, headless redirect cycle, trailing-slash control, 429 recovery,
	// and all 6 spaceless-script i18n controls).
	ModeCatalog FixtureMode = "catalog"
	// ModeJSShell serves Sub-Suite A: an unrendered SPA shell (/render/js-shell) alongside
	// an unlinked sitemap page (/structure/orphan) to verify rule 29 + orphan suppression.
	ModeJSShell FixtureMode = "js_shell"
	// ModeSustained429 serves Sub-Suite B: 3+ consecutive always-429 URLs and a separate
	// long Retry-After flow (/long-retry-root) verifying rule 30 + sleeping job handoff.
	ModeSustained429 FixtureMode = "sustained_429"
	// ModeRenderedTimeLimit serves Sub-Suite C: multi-page site for 22h rendered crawl cap (rule 31).
	ModeRenderedTimeLimit FixtureMode = "rendered_time_limit"
	// ModeRenderedCreditCap serves Sub-Suite D: multi-page site for remote quota stop (rule 32).
	ModeRenderedCreditCap FixtureMode = "rendered_credit_cap"
	// ModeSitemapTrap serves Sub-Suite E: 200 /tag/<i> trap links from / plus 10 sitemap URLs
	// verifying rule 33 and FRONTIER_CLAIM_SQL sitemap budget protection.
	ModeSitemapTrap FixtureMode = "sitemap_trap"

	// DefaultSlowResponseDelay is the default server-side delay for /perf/slow-response
	// and /kitchen-sink (> 1,500ms slow-response threshold).
	DefaultSlowResponseDelay = 1600 * time.Millisecond
)

// Options configures a deterministic local badseotest httptest.Server instance.
type Options struct {
	SlowResponseDelay time.Duration
	Mode              FixtureMode
}

// Server wraps an embedded loopback httptest.Server implementing Spec §8.1 routes.
type Server struct {
	srv                *httptest.Server
	mode               FixtureMode
	slowDelay          time.Duration
	rateLimitedHits    atomic.Int32
	longRetryFirstHits atomic.Int32
}

// NewServer starts a deterministic badseotest fixture server configured by opts.
func NewServer(opts Options) *Server {
	mode := opts.Mode
	if mode == "" {
		mode = ModeCatalog
	}
	slowDelay := opts.SlowResponseDelay
	if slowDelay <= 0 {
		slowDelay = DefaultSlowResponseDelay
	}

	s := &Server{
		mode:      mode,
		slowDelay: slowDelay,
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

// URL returns the base origin URL of the running loopback server without trailing slash.
func (s *Server) URL() string {
	return s.srv.URL
}

// Close shuts down the underlying httptest.Server.
func (s *Server) Close() {
	if s.srv != nil {
		s.srv.Close()
	}
}

// ExpectedCatalogIssues returns the exact map of pageURL -> expected issue_type codes
// for a complete ModeCatalog crawl against origin (Spec §8.1 rules 1-28 + /kitchen-sink).
// Healthy control pages and non-head redirect hops are absent (zero expected issues).
func ExpectedCatalogIssues(origin string) map[string][]string {
	base := strings.TrimRight(strings.TrimSpace(origin), "/")
	return map[string][]string{
		base + "/head/missing-title":              {"missing-title"},
		base + "/head/title-too-long":             {"title-too-long"},
		base + "/head/title-too-short":            {"title-too-short"},
		base + "/head/missing-meta-description":   {"missing-meta-description"},
		base + "/head/meta-description-too-long":  {"meta-description-too-long"},
		base + "/head/meta-description-too-short": {"meta-description-too-short"},
		base + "/head/missing-h1":                 {"missing-h1"},
		base + "/head/empty-h1":                   {"missing-h1"},
		base + "/head/multiple-h1":                {"multiple-h1"},
		base + "/head/heading-order-skip":         {"heading-order-skip"},

		base + "/content/thin-content":       {"thin-content"},
		base + "/content/images-missing-alt": {"images-missing-alt"},
		base + "/content/duplicate-a":        {"duplicate-content", "duplicate-meta-description", "duplicate-title"},
		base + "/content/duplicate-b":        {"duplicate-content", "duplicate-meta-description", "duplicate-title"},
		base + "/content/duplicate-title-a":  {"duplicate-title"},
		base + "/content/duplicate-title-b":  {"duplicate-title"},
		base + "/content/duplicate-meta-a":   {"duplicate-meta-description"},
		base + "/content/duplicate-meta-b":   {"duplicate-meta-description"},

		base + "/index/noindex-meta":       {"noindex-page"},
		base + "/index/noindex-header":     {"noindex-page"},
		base + "/index/canonicalized":      {"canonicalized-page"},
		base + "/index/canonical-conflict": {"canonical-conflict", "canonicalized-page"},

		base + "/status/not-found":             {"broken-page"},
		base + "/status/server-error":          {"server-error"},
		base + "/status/blocked":               {"blocked-page"},
		base + "/status/blocked-401":           {"blocked-page"},
		base + "/status/blocked-202":           {"blocked-page"},
		base + "/status/blocked-cf-mitigated":  {"blocked-page"},
		base + "/status/blocked-200-cf":        {"blocked-page"},
		base + "/status/blocked-200-imunify":   {"blocked-page"},
		base + "/status/blocked-200-sgcaptcha": {"blocked-page"},
		base + "/status/blocked-503-challenge": {"blocked-page"},
		base + "/status/rate-limited-always":   {"rate-limited-page"},

		base + "/links/broken-internal-link": {"broken-internal-link"},

		base + "/redirect/chain-1": {"redirect-chain"},
		base + "/redirect/loop":    {"redirect-loop"},
		base + "/redirect/cycle-a": {"redirect-loop"},

		base + "/perf/slow-response": {"slow-response"},

		base + "/structure/orphan":            {"orphan-page"},
		base + "/structure/no-outgoing-links": {"no-outgoing-links"},
		base + "/structure/deep/treasure":     {"deep-page"},

		base + "/kitchen-sink": {
			"heading-order-skip",
			"images-missing-alt",
			"missing-meta-description",
			"multiple-h1",
			"slow-response",
			"title-too-long",
		},
	}
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch s.mode {
	case ModeJSShell:
		s.serveJSShell(w, r)
	case ModeSustained429:
		s.serveSustained429(w, r)
	case ModeRenderedTimeLimit:
		s.serveRenderedCap(w, r, "time-limit")
	case ModeRenderedCreditCap:
		s.serveRenderedCap(w, r, "credit-cap")
	case ModeSitemapTrap:
		s.serveSitemapTrap(w, r)
	default:
		s.serveCatalog(w, r)
	}
}

func requestOrigin(r *http.Request) string {
	return "http://" + r.Host
}

func writeHTML(w http.ResponseWriter, r *http.Request, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(body))
}

func writeXML(w http.ResponseWriter, r *http.Request, body string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(body))
}

func writeRobotsAllowAll(w http.ResponseWriter, r *http.Request, includeSitemap bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	var b strings.Builder
	b.WriteString("User-agent: *\nAllow: /\n")
	if includeSitemap {
		fmt.Fprintf(&b, "Sitemap: %s/sitemap.xml\n", requestOrigin(r))
	}
	_, _ = w.Write([]byte(b.String()))
}

func writeSitemap(w http.ResponseWriter, r *http.Request, paths []string) {
	origin := requestOrigin(r)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	for _, p := range paths {
		fmt.Fprintf(&b, `<url><loc>%s%s</loc></url>`, origin, p)
	}
	b.WriteString(`</urlset>`)
	writeXML(w, r, b.String())
}

func (s *Server) sleepDelay(ctx interface{ Done() <-chan struct{} }) bool {
	if s.slowDelay <= 0 {
		return true
	}
	timer := time.NewTimer(s.slowDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

type pageSpec struct {
	origin      string
	path        string
	slug        string
	title       string
	omitTitle   bool
	metaDesc    string
	omitMeta    bool
	canonical   string
	robotsMeta  string
	bodyHead    string
	bodyCopy    string
	extraBody   string
	links       []string
	omitNavLink bool
}

func renderPage(spec pageSpec) string {
	title := spec.title
	if title == "" && !spec.omitTitle {
		title = fmt.Sprintf("BadSEO Fixture %s Page", spec.slug)
	}
	metaDesc := spec.metaDesc
	if metaDesc == "" && !spec.omitMeta {
		metaDesc = fmt.Sprintf("Deterministic local technical SEO audit fixture page for route %s verifying exact rule parity and clean metadata.", spec.path)
	}
	canonical := spec.canonical
	if canonical == "" {
		canonical = spec.origin + spec.path
	}
	bodyHead := spec.bodyHead
	if bodyHead == "" {
		bodyHead = fmt.Sprintf("<h1>Fixture %s Overview</h1>", spec.slug)
	}
	bodyCopy := spec.bodyCopy
	if bodyCopy == "" {
		bodyCopy = uniqueLongParagraph(spec.slug)
	}

	var b strings.Builder
	b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\">")
	if !spec.omitTitle {
		b.WriteString("<title>")
		b.WriteString(title)
		b.WriteString("</title>")
	}
	if !spec.omitMeta {
		b.WriteString(`<meta name="description" content="`)
		b.WriteString(metaDesc)
		b.WriteString(`">`)
	}
	if spec.robotsMeta != "" {
		b.WriteString(`<meta name="robots" content="`)
		b.WriteString(spec.robotsMeta)
		b.WriteString(`">`)
	}
	if canonical != "" {
		b.WriteString(`<link rel="canonical" href="`)
		b.WriteString(canonical)
		b.WriteString(`">`)
	}
	b.WriteString("</head><body>")
	b.WriteString(bodyHead)
	b.WriteString("<p>")
	b.WriteString(bodyCopy)
	b.WriteString("</p>")
	if spec.extraBody != "" {
		b.WriteString(spec.extraBody)
	}
	if !spec.omitNavLink {
		links := spec.links
		if len(links) == 0 {
			links = []string{"/"}
		}
		b.WriteString("<nav>")
		for _, href := range links {
			fmt.Fprintf(&b, `<a href="%s">Route %s</a> `, href, href)
		}
		b.WriteString("</nav>")
	}
	b.WriteString("</body></html>")
	return b.String()
}

func uniqueLongParagraph(slug string) string {
	var b strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&b, "Section %d for fixture %s documents crawlable technical search architecture metadata normalization canonical signals heading outline and link integrity. ", i, slug)
	}
	return b.String()
}

// --- ModeCatalog ---

var catalogHomeLinks = []string{
	"/privacy",
	"/redirect/trailing-slash",
	"/status/rate-limited",
	"/i18n/han",
	"/i18n/ja",
	"/i18n/thai",
	"/i18n/lao",
	"/i18n/khmer",
	"/i18n/myanmar",
	"/head/missing-title",
	"/head/title-too-long",
	"/head/title-too-short",
	"/head/missing-meta-description",
	"/head/meta-description-too-long",
	"/head/meta-description-too-short",
	"/head/missing-h1",
	"/head/empty-h1",
	"/head/multiple-h1",
	"/head/heading-order-skip",
	"/content/thin-content",
	"/content/images-missing-alt",
	"/content/duplicate-a",
	"/content/duplicate-b",
	"/content/duplicate-title-a",
	"/content/duplicate-title-b",
	"/content/duplicate-meta-a",
	"/content/duplicate-meta-b",
	"/index/noindex-meta",
	"/index/noindex-header",
	"/index/canonicalized",
	"/index/canonical-conflict",
	"/status/blocked",
	"/status/blocked-401",
	"/status/blocked-202",
	"/status/blocked-cf-mitigated",
	"/status/blocked-200-cf",
	"/status/blocked-200-imunify",
	"/status/blocked-200-sgcaptcha",
	"/status/blocked-503-challenge",
	"/status/rate-limited-always",
	"/links/broken-internal-link",
	"/redirect/chain-1",
	"/redirect/loop",
	"/perf/slow-response",
	"/structure/no-outgoing-links",
	"/structure/deep/1",
	"/kitchen-sink",
}

func (s *Server) serveCatalog(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	path := r.URL.Path

	switch path {
	case "/robots.txt":
		writeRobotsAllowAll(w, r, true)
		return
	case "/sitemap.xml":
		writeSitemap(w, r, []string{
			"/",
			"/structure/orphan",
			"/status/not-found",
			"/status/server-error",
			"/redirect/cycle-a",
			"/redirect/cycle-b",
		})
		return

	// Healthy controls
	case "/":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     "/",
			slug:     "catalog-home",
			title:    "BadSEO Deterministic Test Site Catalog Home",
			metaDesc: "Deterministic local technical SEO fixture catalog covering all thirty-three audit rules and healthy control pages for automated parity verification.",
			links:    catalogHomeLinks,
		}))
		return
	case "/privacy":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/privacy",
			slug:   "privacy-control",
		}))
		return
	case "/redirect/trailing-slash":
		w.Header().Set("Location", "/redirect/trailing-slash/")
		w.WriteHeader(http.StatusMovedPermanently)
		return
	case "/redirect/trailing-slash/":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/redirect/trailing-slash/",
			slug:   "trailing-slash-target",
		}))
		return
	case "/status/rate-limited":
		if s.rateLimitedHits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("temporary rate limit"))
			return
		}
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/status/rate-limited",
			slug:   "rate-limit-recovered",
		}))
		return

	// 6 spaceless-script i18n controls (>= 150 segmented words, < 5 ASCII spaces)
	case "/i18n/han":
		writeHTML(w, r, http.StatusOK, renderI18nPage(
			origin,
			"/i18n/han",
			"\u4e2d\u6587\u6280\u672f\u641c\u7d22\u4f18\u5316\u5ba1\u8ba1\u793a\u4f8b\u9875\u9762",
			"Deterministic Chinese Han spaceless script technical SEO control page validating pure Go word segmentation without false thin content.",
			"\u4e2d\u6587\u6280\u672f\u5ba1\u8ba1\u9875\u9762",
			strings.Repeat("\u6280\u672f\u641c\u7d22\u5f15\u64ce\u4f18\u5316\u5ba1\u8ba1\u68c0\u67e5\u7f51\u7ad9\u7ed3\u6784\u6807\u9898\u6807\u7b7e\u89c4\u8303\u94fe\u63a5\u4e0e\u5185\u5bb9\u8d28\u91cf\u3002", 14),
			"\u8fd4\u56de\u9996\u9875",
		))
		return
	case "/i18n/ja":
		writeHTML(w, r, http.StatusOK, renderI18nPage(
			origin,
			"/i18n/ja",
			"\u65e5\u672c\u8a9e\u6280\u8853\u691c\u7d22\u6700\u9069\u5316\u76e3\u67fb\u30b5\u30f3\u30d7\u30eb",
			"Deterministic Japanese Han Hiragana Katakana spaceless script SEO control page validating pure Go word segmentation cleanly.",
			"\u65e5\u672c\u8a9e\u6280\u8853\u76e3\u67fb\u30da\u30fc\u30b8",
			strings.Repeat("\u6771\u4eac\u306e\u691c\u7d22\u30a8\u30f3\u30b8\u30f3\u6700\u9069\u5316\u30c4\u30fc\u30eb\u306f\u30af\u30ed\u30fc\u30e9\u30fc\u306e\u5de1\u56de\u52b9\u7387\u3068\u30e1\u30bf\u30c7\u30fc\u30bf\u54c1\u8cea\u3092\u691c\u8a3c\u3057\u307e\u3059\u3002", 14),
			"\u30db\u30fc\u30e0\u3078",
		))
		return
	case "/i18n/thai":
		writeHTML(w, r, http.StatusOK, renderI18nPage(
			origin,
			"/i18n/thai",
			"Thai Spaceless Script Audit Control Page",
			"Deterministic Thai spaceless script technical SEO control page validating base-letter segmentation with combining marks.",
			"\u0e01\u0e32\u0e23\u0e15\u0e23\u0e27\u0e08\u0e2a\u0e2d\u0e1a\u0e40\u0e27\u0e47\u0e1a\u0e44\u0e0b\u0e15\u0e4c",
			strings.Repeat("\u0e01\u0e32\u0e23\u0e15\u0e23\u0e27\u0e08\u0e2a\u0e2d\u0e1a\u0e40\u0e27\u0e47\u0e1a\u0e44\u0e0b\u0e15\u0e4c\u0e40\u0e1e\u0e37\u0e48\u0e2d\u0e1b\u0e23\u0e30\u0e2a\u0e34\u0e17\u0e18\u0e34\u0e20\u0e32\u0e1e\u0e01\u0e32\u0e23\u0e04\u0e49\u0e19\u0e2b\u0e32\u0e41\u0e25\u0e30\u0e42\u0e04\u0e23\u0e07\u0e2a\u0e23\u0e49\u0e32\u0e07\u0e40\u0e19\u0e37\u0e49\u0e2d\u0e2b\u0e32\u0e17\u0e35\u0e48\u0e16\u0e39\u0e01\u0e15\u0e49\u0e2d\u0e07", 18),
			"\u0e2b\u0e19\u0e49\u0e32\u0e41\u0e23\u0e01",
		))
		return
	case "/i18n/lao":
		writeHTML(w, r, http.StatusOK, renderI18nPage(
			origin,
			"/i18n/lao",
			"Lao Spaceless Script Audit Control Page",
			"Deterministic Lao spaceless script technical SEO control page validating base-letter segmentation with combining marks.",
			"\u0e81\u0eb2\u0e99\u0e81\u0ea7\u0e94\u0eaa\u0ead\u0e9a\u0ec0\u0ea7\u0eb1\u0e9a\u0ec4\u0e8a\u0e97",
			strings.Repeat("\u0e81\u0eb2\u0e99\u0e81\u0ea7\u0e94\u0eaa\u0ead\u0e9a\u0ec0\u0ea7\u0eb1\u0e9a\u0ec4\u0e8a\u0e97\u0ec0\u0e9e\u0eb7\u0ec8\u0ead\u0e9b\u0eb0\u0eaa\u0eb4\u0e94\u0e97\u0eb4\u0e9e\u0eb2\u0e9a\u0e81\u0eb2\u0e99\u0e84\u0ebb\u0ec9\u0e99\u0eab\u0eb2\u0ec1\u0ea5\u0eb0\u0ec2\u0e84\u0e87\u0eaa\u0ec9\u0eb2\u0e87\u0ec0\u0e99\u0eb7\u0ec9\u0ead\u0eab\u0eb2\u0e97\u0eb5\u0ec8\u0e96\u0eb7\u0e81\u0e95\u0ec9\u0ead\u0e87", 18),
			"\u0edc\u0ec9\u0eb2\u0eab\u0ebc\u0eb1\u0e81",
		))
		return
	case "/i18n/khmer":
		writeHTML(w, r, http.StatusOK, renderI18nPage(
			origin,
			"/i18n/khmer",
			"Khmer Spaceless Script Audit Control Page",
			"Deterministic Khmer spaceless script technical SEO control page validating base-letter segmentation with combining marks.",
			"\u1780\u17b6\u179a\u1796\u17b7\u1793\u17b7\u178f\u17d2\u1799\u1782\u17c1\u17a0\u1791\u17c6\u1796\u17d0\u179a",
			strings.Repeat("\u1780\u17b6\u179a\u1796\u17b7\u1793\u17b7\u178f\u17d2\u1799\u1782\u17c1\u17a0\u1791\u17c6\u1796\u17d0\u179a\u178a\u17be\u1798\u17d2\u1794\u17b8\u1794\u17d2\u179a\u179f\u17b7\u1791\u17d2\u1792\u1797\u17b6\u1796\u179f\u17d2\u179c\u17c2\u1784\u179a\u1780\u1793\u17b7\u1784\u179a\u1785\u1793\u17b6\u179f\u1798\u17d2\u1796\u17d0\u1793\u17d2\u1792\u1781\u17d2\u179b\u17b9\u1798\u179f\u17b6\u179a\u179b\u17d2\u17a2", 26),
			"\u1791\u17c6\u1796\u17d0\u179a\u178a\u17be\u1798",
		))
		return
	case "/i18n/myanmar":
		writeHTML(w, r, http.StatusOK, renderI18nPage(
			origin,
			"/i18n/myanmar",
			"Myanmar Spaceless Script Audit Control Page",
			"Deterministic Myanmar spaceless script technical SEO control page validating base-letter segmentation with combining marks.",
			"\u101d\u1000\u103a\u1018\u103a\u1006\u102d\u102f\u1000\u103a\u1005\u1005\u103a\u1006\u1031\u1038\u1001\u103c\u1004\u103a\u1038",
			strings.Repeat("\u101d\u1000\u103a\u1018\u103a\u1006\u102d\u102f\u1000\u103a\u1005\u1005\u103a\u1006\u1031\u1038\u1001\u103c\u1004\u103a\u1038\u1014\u103e\u1004\u1037\u103a\u101b\u103e\u102c\u1016\u103d\u1031\u101b\u1031\u1038\u1021\u1000\u103c\u1036\u1015\u103c\u102f\u1001\u103b\u1000\u103a\u1019\u103b\u102c\u1038\u1016\u103c\u1005\u103a\u1015\u102b\u101e\u100a\u103a", 28),
			"\u1015\u1004\u103a\u1019\u1005\u102c\u1019\u103b\u1000\u103a\u1014\u103e\u102c",
		))
		return

	// Head & Heading rules (1-9)
	case "/head/missing-title":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:    origin,
			path:      path,
			slug:      "missing-title",
			omitTitle: true,
		}))
		return
	case "/head/title-too-long":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "title-too-long",
			title:  "Technical Search Engine Optimization Comprehensive Audit Title Exceeding", // 72 runes
		}))
		return
	case "/head/title-too-short":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "title-too-short",
			title:  "Short", // 5 runes
		}))
		return
	case "/head/missing-meta-description":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "missing-meta-description",
			omitMeta: true,
		}))
		return
	case "/head/meta-description-too-long":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "meta-description-too-long",
			metaDesc: "This intentionally verbose meta description for the deterministic technical SEO audit fixture exceeds the one hundred sixty character search snippet threshold to reliably trigger the limit rule.", // 195 runes
		}))
		return
	case "/head/meta-description-too-short":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "meta-description-too-short",
			metaDesc: "Too short meta description fixture page.", // 40 runes
		}))
		return
	case "/head/missing-h1":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "missing-h1",
			bodyHead: "<h2>Only Secondary Heading Present</h2>",
		}))
		return
	case "/head/empty-h1":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "empty-h1",
			bodyHead: "<h1>   </h1><h2>Section Below Whitespace H1</h2>",
		}))
		return
	case "/head/multiple-h1":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "multiple-h1",
			bodyHead: "<h1>Primary Heading First</h1><h1>Primary Heading Second</h1>",
		}))
		return
	case "/head/heading-order-skip":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "heading-order-skip",
			bodyHead: "<h1>Heading Outline Start</h1><h2>Subheading Level Two</h2><h4>Skipped Directly To Level Four</h4>",
		}))
		return

	// Content & Duplicate rules (10-14)
	case "/content/thin-content":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "thin-content",
			bodyCopy: "This intentionally short indexable thin content fixture page contains well under one hundred fifty words to trigger the thin content warning reliably.",
		}))
		return
	case "/content/images-missing-alt":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "images-missing-alt",
			extraBody: `<figure>` +
				`<img src="/img/missing-alt.png">` +
				`<img src="/img/decorative.png" alt="">` +
				`<img src="/img/diagram.png" alt="Architecture diagram">` +
				`</figure>`,
		}))
		return
	case "/content/duplicate-a", "/content/duplicate-b":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "duplicate-full",
			title:    "Shared Duplicate Full Page Title Fixture",
			metaDesc: "Shared identical meta description across duplicate full pages A and B verifying duplicate title meta description and body content detection.",
			bodyHead: "<h1>Shared Duplicate Full Page Heading</h1>",
			bodyCopy: uniqueLongParagraph("shared-duplicate-full-body"),
		}))
		return
	case "/content/duplicate-title-a":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "duplicate-title-a",
			title:  "Shared Duplicate Title Only Fixture Page",
		}))
		return
	case "/content/duplicate-title-b":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "duplicate-title-b",
			title:  "Shared Duplicate Title Only Fixture Page",
		}))
		return
	case "/content/duplicate-meta-a":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "duplicate-meta-a",
			metaDesc: "Shared identical meta description across duplicate meta pages A and B with distinct page titles and distinct normalized body text.",
		}))
		return
	case "/content/duplicate-meta-b":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:   origin,
			path:     path,
			slug:     "duplicate-meta-b",
			metaDesc: "Shared identical meta description across duplicate meta pages A and B with distinct page titles and distinct normalized body text.",
		}))
		return

	// Indexability & Canonical rules (15-17)
	case "/index/noindex-meta":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:     origin,
			path:       path,
			slug:       "noindex-meta",
			robotsMeta: "noindex",
		}))
		return
	case "/index/noindex-header":
		w.Header().Set("X-Robots-Tag", "noindex")
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "noindex-header",
		}))
		return
	case "/index/canonicalized":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:    origin,
			path:      path,
			slug:      "canonicalized",
			canonical: origin + "/",
		}))
		return
	case "/index/canonical-conflict":
		w.Header().Set("Link", fmt.Sprintf(`<%s/?via=header>; rel="canonical"`, origin))
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:    origin,
			path:      path,
			slug:      "canonical-conflict",
			canonical: origin + "/?via=html",
		}))
		return

	// HTTP Status, Blocked Matrix & Rate Limit rules (18-21)
	case "/status/not-found":
		writeHTML(w, r, http.StatusNotFound, "<!doctype html><html><head></head><body>Not Found</body></html>")
		return
	case "/status/server-error":
		writeHTML(w, r, http.StatusInternalServerError, "<!doctype html><html><head></head><body>Internal Server Error</body></html>")
		return
	case "/status/blocked":
		writeHTML(w, r, http.StatusForbidden, "<!doctype html><html><head></head><body>Access Denied</body></html>")
		return
	case "/status/blocked-401":
		writeHTML(w, r, http.StatusUnauthorized, "<!doctype html><html><head></head><body>Unauthorized</body></html>")
		return
	case "/status/blocked-202":
		writeHTML(w, r, http.StatusAccepted, "<!doctype html><html><head></head><body>Accepted Challenge</body></html>")
		return
	case "/status/blocked-cf-mitigated":
		w.Header().Set("Cf-Mitigated", "challenge")
		writeHTML(w, r, http.StatusOK, "<!doctype html><html><head></head><body>Cloudflare Mitigated</body></html>")
		return
	case "/status/blocked-200-cf":
		writeHTML(w, r, http.StatusOK, "<!doctype html><html><head><title>Just a moment...</title></head><body>Checking browser</body></html>")
		return
	case "/status/blocked-200-imunify":
		writeHTML(w, r, http.StatusOK, "<!doctype html><html><head><title>One moment, please...</title></head><body>Imunify360</body></html>")
		return
	case "/status/blocked-200-sgcaptcha":
		writeHTML(w, r, http.StatusOK, `<!doctype html><html><head></head><body><script src="/.well-known/sgcaptcha/challenge.js"></script></body></html>`)
		return
	case "/status/blocked-503-challenge":
		writeHTML(w, r, http.StatusServiceUnavailable, `<!doctype html><html><head><title>Just a moment...</title></head><body><div class="cf-browser-verification">Verifying you are human</div></body></html>`)
		return
	case "/status/rate-limited-always":
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("always rate limited"))
		return

	// Links, Redirects, Performance, Structure & Kitchen Sink rules (22-28 + KS)
	case "/links/broken-internal-link":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "broken-internal-link",
			links:  []string{"/", "/status/not-found", "/status/blocked"},
		}))
		return
	case "/redirect/chain-1":
		w.Header().Set("Location", "/redirect/chain-2")
		w.WriteHeader(http.StatusMovedPermanently)
		return
	case "/redirect/chain-2":
		w.Header().Set("Location", "/")
		w.WriteHeader(http.StatusMovedPermanently)
		return
	case "/redirect/loop":
		w.Header().Set("Location", "/redirect/loop")
		w.WriteHeader(http.StatusFound)
		return
	case "/redirect/cycle-a":
		w.Header().Set("Location", "/redirect/cycle-b")
		w.WriteHeader(http.StatusFound)
		return
	case "/redirect/cycle-b":
		w.Header().Set("Location", "/redirect/cycle-a")
		w.WriteHeader(http.StatusFound)
		return
	case "/perf/slow-response":
		if !s.sleepDelay(r.Context()) {
			return
		}
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "slow-response",
		}))
		return
	case "/structure/orphan":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "orphan-page",
		}))
		return
	case "/structure/no-outgoing-links":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:      origin,
			path:        path,
			slug:        "no-outgoing-links",
			omitNavLink: true,
		}))
		return
	case "/structure/deep/1":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "deep-level-1",
			links:  []string{"/", "/structure/deep/2"},
		}))
		return
	case "/structure/deep/2":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "deep-level-2",
			links:  []string{"/", "/structure/deep/3"},
		}))
		return
	case "/structure/deep/3":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "deep-level-3",
			links:  []string{"/", "/structure/deep/4"},
		}))
		return
	case "/structure/deep/4":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "deep-level-4",
			links:  []string{"/", "/structure/deep/treasure"},
		}))
		return
	case "/structure/deep/treasure":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   path,
			slug:   "deep-level-5-treasure",
		}))
		return
	case "/kitchen-sink":
		if !s.sleepDelay(r.Context()) {
			return
		}
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin:    origin,
			path:      path,
			slug:      "kitchen-sink",
			title:     "Kitchen Sink Combined Technical SEO Audit Defect Page With Extended Head", // 72 runes, unique
			omitMeta:  true,
			bodyHead:  "<h1>Kitchen Sink Primary One</h1><h1>Kitchen Sink Primary Two</h1><h2>Level Two</h2><h4>Skipped To Four</h4>",
			extraBody: `<img src="/img/kitchen-sink.png">`,
		}))
		return
	default:
		http.NotFound(w, r)
	}
}

func renderI18nPage(origin, path, title, metaDesc, h1, paragraph, anchorText string) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><meta charset="utf-8"><title>`)
	b.WriteString(title)
	b.WriteString(`</title><meta name="description" content="`)
	b.WriteString(metaDesc)
	b.WriteString(`"><link rel="canonical" href="`)
	b.WriteString(origin + path)
	b.WriteString(`"></head><body><h1>`)
	b.WriteString(h1)
	b.WriteString(`</h1><p>`)
	b.WriteString(paragraph)
	b.WriteString(`</p><a href="/">`)
	b.WriteString(anchorText)
	b.WriteString(`</a></body></html>`)
	return b.String()
}

// --- Sub-Suite A: ModeJSShell ---

func (s *Server) serveJSShell(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	switch r.URL.Path {
	case "/robots.txt":
		writeRobotsAllowAll(w, r, true)
	case "/sitemap.xml":
		writeSitemap(w, r, []string{"/", "/render/js-shell", "/structure/orphan"})
	case "/":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/",
			slug:   "js-shell-home",
			links:  []string{"/render/js-shell"},
		}))
	case "/render/js-shell":
		writeHTML(w, r, http.StatusOK, `<!doctype html><html><head></head><body><div id="root">Loading...</div><script src="/app.js"></script></body></html>`)
	case "/structure/orphan":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/structure/orphan",
			slug:   "js-shell-orphan",
		}))
	default:
		http.NotFound(w, r)
	}
}

// --- Sub-Suite B: ModeSustained429 ---

func (s *Server) serveSustained429(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	switch r.URL.Path {
	case "/robots.txt", "/sitemap.xml":
		w.WriteHeader(http.StatusNotFound)
	case "/":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/",
			slug:   "sustained-429-home",
			links:  []string{"/rl/1", "/rl/2", "/rl/3", "/rl/4", "/rl/5"},
		}))
	case "/rl/1", "/rl/2", "/rl/3", "/rl/4", "/rl/5":
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("sustained rate limit"))
	case "/long-retry-root":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/long-retry-root",
			slug:   "long-retry-home",
			links:  []string{"/long-retry/1", "/long-retry/2"},
		}))
	case "/long-retry/1":
		if s.longRetryFirstHits.Add(1) == 1 {
			w.Header().Set("Retry-After", "4000")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("long cooldown first"))
			return
		}
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/long-retry/1",
			slug:   "long-retry-recovered-1",
			links:  []string{"/long-retry-root"},
		}))
	case "/long-retry/2":
		w.Header().Set("Retry-After", "4000")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("long cooldown second exceeds 2h"))
	default:
		http.NotFound(w, r)
	}
}

// --- Sub-Suites C & D: ModeRenderedTimeLimit & ModeRenderedCreditCap ---

func (s *Server) serveRenderedCap(w http.ResponseWriter, r *http.Request, label string) {
	origin := requestOrigin(r)
	switch {
	case r.URL.Path == "/robots.txt" || r.URL.Path == "/sitemap.xml":
		w.WriteHeader(http.StatusNotFound)
	case r.URL.Path == "/":
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/",
			slug:   label + "-home",
			links:  []string{"/p/1", "/p/2", "/p/3"},
		}))
	case strings.HasPrefix(r.URL.Path, "/p/"):
		id := strings.TrimPrefix(r.URL.Path, "/p/")
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   r.URL.Path,
			slug:   label + "-page-" + id,
		}))
	default:
		http.NotFound(w, r)
	}
}

// --- Sub-Suite E: ModeSitemapTrap ---

func (s *Server) serveSitemapTrap(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	switch {
	case r.URL.Path == "/robots.txt":
		writeRobotsAllowAll(w, r, true)
	case r.URL.Path == "/sitemap.xml":
		paths := make([]string, 0, 10)
		for i := 1; i <= 10; i++ {
			paths = append(paths, "/sitemap-page/"+strconv.Itoa(i))
		}
		writeSitemap(w, r, paths)
	case r.URL.Path == "/":
		links := make([]string, 0, 200)
		for i := 1; i <= 200; i++ {
			links = append(links, "/tag/"+strconv.Itoa(i))
		}
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   "/",
			slug:   "sitemap-trap-home",
			links:  links,
		}))
	case strings.HasPrefix(r.URL.Path, "/sitemap-page/"):
		id := strings.TrimPrefix(r.URL.Path, "/sitemap-page/")
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   r.URL.Path,
			slug:   "sitemap-priority-" + id,
		}))
	case strings.HasPrefix(r.URL.Path, "/tag/"):
		id := strings.TrimPrefix(r.URL.Path, "/tag/")
		writeHTML(w, r, http.StatusOK, renderPage(pageSpec{
			origin: origin,
			path:   r.URL.Path,
			slug:   "tag-trap-" + id,
		}))
	default:
		http.NotFound(w, r)
	}
}
