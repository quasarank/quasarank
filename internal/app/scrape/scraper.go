package scrape

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// DefaultOnboardingMaxPages is the hard page ceiling for ScrapeOnboarding.
	DefaultOnboardingMaxPages = 5
	// DefaultReadPagesMax is the hard page ceiling for ReadPages.
	DefaultReadPagesMax = 10
	// DefaultMapLinksMax is the hard URL ceiling for MapLinks.
	DefaultMapLinksMax = 60
	// MaxChildSitemaps is the maximum number of 1-level child sitemaps expanded from a sitemap index.
	MaxChildSitemaps = 3
	// MaxResponseBytes is the maximum response body size read per HTTP request (2 MiB).
	MaxResponseBytes = 2 << 20
	// PerPageCharLimit is the maximum Unicode rune length extracted per page.
	PerPageCharLimit = 4000
	// FetchTimeout is the default timeout applied per page fetch.
	FetchTimeout = 10 * time.Second
	// MaxRedirects is the maximum number of HTTP redirect hops followed per request.
	MaxRedirects = 3
	// DefaultUserAgent is the default User-Agent header sent by Scraper.
	DefaultUserAgent = "Quasarank/1.0 (+local-workbench)"

	defaultAcceptHeader = "text/html,application/xhtml+xml,*/*;q=0.8"
)

var (
	blockedExactHosts = map[string]struct{}{
		"metadata":                 {},
		"metadata.google.internal": {},
		"169.254.169.254":          {},
		"100.100.100.200":          {},
	}

	blockedHostSuffixes = []string{
		".local",
		".localdomain",
		".internal",
		".home.arpa",
	}

	nonDocumentExtensions = map[string]struct{}{
		".jpg":   {},
		".jpeg":  {},
		".png":   {},
		".gif":   {},
		".webp":  {},
		".avif":  {},
		".svg":   {},
		".ico":   {},
		".css":   {},
		".js":    {},
		".mjs":   {},
		".json":  {},
		".xml":   {},
		".txt":   {},
		".pdf":   {},
		".zip":   {},
		".gz":    {},
		".mp4":   {},
		".mp3":   {},
		".woff":  {},
		".woff2": {},
		".ttf":   {},
	}

	locTagFallbackRE = regexp.MustCompile(`(?is)<loc(?:\s[^>]*)?>\s*([^<\s]+)\s*</loc>`)
)

// ScrapedPage holds the extracted title and bounded plain text of a single fetched page.
type ScrapedPage struct {
	URL           string  `json:"url"`
	Title         *string `json:"title"`
	Text          string  `json:"text"`
	RenderedViaJS bool    `json:"rendered_via_js"`
}

// SiteReadResult holds the pages extracted by ScrapeOnboarding or ReadPages.
type SiteReadResult struct {
	RootURL        string        `json:"root_url,omitempty"`
	Pages          []ScrapedPage `json:"pages"`
	DiscoveredURLs []string      `json:"discovered_urls,omitempty"`
	Blocked        bool          `json:"blocked"`
}

// MapLinksResult holds same-origin URLs discovered for a site from its root and sitemap.
type MapLinksResult struct {
	RootURL string   `json:"root_url"`
	URLs    []string `json:"urls"`
	Blocked bool     `json:"blocked"`
}

// OnboardingOptions configures ScrapeOnboarding execution bounds and JS fallback behavior.
type OnboardingOptions struct {
	MaxPages              int  // Default 5, clamped to [1, 5]
	AllowJSRenderFallback bool // Optional data.js_renderer fallback on WAF/block
}

// ReadPagesOptions configures ReadPages execution bounds and JS fallback behavior.
type ReadPagesOptions struct {
	MaxPages              int // Default 10, clamped to [1, 10]
	AllowJSRenderFallback bool
}

// Option configures a Scraper during construction.
type Option func(*Scraper)

// WithFetchTimeout overrides the per-fetch timeout. Non-positive values are ignored.
func WithFetchTimeout(d time.Duration) Option {
	return func(s *Scraper) {
		if d > 0 {
			s.fetchTimeout = d
		}
	}
}

// WithUserAgent overrides the outbound User-Agent header. Empty values are ignored.
func WithUserAgent(ua string) Option {
	return func(s *Scraper) {
		if trimmed := strings.TrimSpace(ua); trimmed != "" {
			s.userAgent = trimmed
		}
	}
}

// Scraper implements SSRF-hardened lightweight site reading, sitemap URL discovery,
// and optional data.js_renderer fallback on WAF blocks or empty SPA shells.
type Scraper struct {
	ng               *netguard.Client
	rendererProvider func() domain.PageRenderer
	userAgent        string
	fetchTimeout     time.Duration
}

// New constructs a Scraper using ng for all outbound HTTP fetches and rendererProvider
// for optional JavaScript rendering fallback.
func New(ng *netguard.Client, rendererProvider func() domain.PageRenderer, opts ...Option) *Scraper {
	s := &Scraper{
		ng:               ng,
		rendererProvider: rendererProvider,
		userAgent:        DefaultUserAgent,
		fetchTimeout:     FetchTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.ng == nil {
		s.ng = netguard.New(
			netguard.WithTimeout(s.fetchTimeout),
			netguard.WithMaxBodyBytes(MaxResponseBytes),
		)
	}
	return s
}

// NormalizeAndValidateURL normalizes raw into a canonical http(s) URL, rejecting empty or
// malformed syntax with domain.ErrValidation and non-http(s) schemes, metadata/internal
// hostnames/suffixes, and non-loopback blocked IP literals with domain.ErrBlockedTarget.
// Loopback targets (localhost, 127.0.0.1, ::1) are delegated to netguard.Client so
// production clients reject them while loopback test clients can hit httptest servers.
func NormalizeAndValidateURL(raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, "\x00\r\n\t") {
		return nil, fmt.Errorf("%w: URL contains invalid control characters", domain.ErrValidation)
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: URL must not be empty", domain.ErrValidation)
	}
	if strings.HasPrefix(trimmed, "//") {
		return nil, fmt.Errorf("%w: protocol-relative URL is not a valid target", domain.ErrValidation)
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return nil, fmt.Errorf("%w: URL must not contain whitespace", domain.ErrValidation)
	}

	candidate, err := normalizeScheme(trimmed)
	if err != nil {
		return nil, err
	}

	u, err := url.Parse(candidate)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL syntax: %v", domain.ErrValidation, err)
	}

	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", domain.ErrBlockedTarget, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URL must not contain userinfo credentials", domain.ErrValidation)
	}
	if u.Host == "" || strings.ContainsAny(u.Host, " \t\r\n\\@") {
		return nil, fmt.Errorf("%w: URL host is missing or invalid", domain.ErrValidation)
	}

	rawHost := u.Hostname()
	if rawHost == "" {
		return nil, fmt.Errorf("%w: URL hostname is empty", domain.ErrValidation)
	}
	port := u.Port()
	if port != "" {
		p, convErr := strconv.Atoi(port)
		if convErr != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("%w: invalid port %q", domain.ErrValidation, port)
		}
	}

	cleanHost := strings.TrimRight(strings.ToLower(rawHost), ".")
	if cleanHost == "" {
		return nil, fmt.Errorf("%w: URL hostname is empty", domain.ErrValidation)
	}

	if _, blocked := blockedExactHosts[cleanHost]; blocked {
		return nil, fmt.Errorf("%w: host %q is blocked", domain.ErrBlockedTarget, cleanHost)
	}
	for _, suffix := range blockedHostSuffixes {
		if strings.HasSuffix(cleanHost, suffix) {
			return nil, fmt.Errorf("%w: host %q matches blocked suffix %q", domain.ErrBlockedTarget, cleanHost, suffix)
		}
	}

	if addr, parseErr := netip.ParseAddr(cleanHost); parseErr == nil {
		// Permit plain loopback literals (127.0.0.0/8, ::1) here so netguard.Client
		// enforces loopback policy (production rejects; NewTestClientAllowLoopback allows).
		isPlainLoopback := addr.IsValid() && addr.Zone() == "" && !addr.Is4In6() && addr.IsLoopback()
		if !isPlainLoopback {
			if addrErr := netguard.ValidateAddr(addr); addrErr != nil {
				return nil, fmt.Errorf("%w: %v", domain.ErrBlockedTarget, addrErr)
			}
		}
	} else if strings.ContainsAny(cleanHost, "%:") {
		// Reject malformed or zoned IPv6 literals that did not parse as valid hosts.
		return nil, fmt.Errorf("%w: invalid host literal %q", domain.ErrValidation, rawHost)
	}

	u.Host = formatCanonicalHost(u.Scheme, cleanHost, port)
	u.Fragment = ""
	u.RawFragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}

// MapLinks discovers same-origin HTML page URLs for rawTarget by prepending the normalized
// root URL, streaming <loc> entries from {origin}/sitemap.xml (expanding up to MaxChildSitemaps
// 1-level child sitemaps while skipping .xml.gz archives and grandchildren), and falling back
// to homepage same-origin <a href> extraction when no sitemap page URLs are found, capped at
// limit (clamped to [1, DefaultMapLinksMax]).
func (s *Scraper) MapLinks(ctx context.Context, rawTarget string, limit int) (MapLinksResult, error) {
	rootURL, err := NormalizeAndValidateURL(rawTarget)
	if err != nil {
		return MapLinksResult{
			URLs:    []string{},
			Blocked: errors.Is(err, domain.ErrBlockedTarget),
		}, err
	}
	return s.mapLinksFromURL(ctx, rootURL, clampLimit(limit, DefaultMapLinksMax))
}

// ReadPages reads up to opts.MaxPages (clamped to [1, DefaultReadPagesMax]) specific URLs.
// Empty rawURLs returns domain.ErrValidation. If all supplied URLs fail SSRF validation,
// it returns domain.ErrBlockedTarget; mixed batches skip blocked or unreadable URLs without
// invoking PageRenderer on blocked entries.
func (s *Scraper) ReadPages(ctx context.Context, rawURLs []string, opts ReadPagesOptions) (SiteReadResult, error) {
	return s.readPages(ctx, rawURLs, opts, "", nil)
}

func (s *Scraper) readPages(
	ctx context.Context,
	rawURLs []string,
	opts ReadPagesOptions,
	cachedRootURL string,
	cachedRoot *fetchOutcome,
) (SiteReadResult, error) {
	if len(rawURLs) == 0 {
		return SiteReadResult{
			Pages:   []ScrapedPage{},
			Blocked: true,
		}, fmt.Errorf("%w: at least one URL is required", domain.ErrValidation)
	}

	maxPages := clampLimit(opts.MaxPages, DefaultReadPagesMax)
	targets := rawURLs
	if len(targets) > maxPages {
		targets = targets[:maxPages]
	}

	pages := make([]ScrapedPage, 0, len(targets))
	ssrfBlockedCount := 0
	validationErrCount := 0
	var firstBlockedErr error

	for _, raw := range targets {
		if ctx.Err() != nil {
			return SiteReadResult{
				Pages:   pages,
				Blocked: len(pages) == 0,
			}, ctx.Err()
		}

		targetURL, err := NormalizeAndValidateURL(raw)
		if err != nil {
			if errors.Is(err, domain.ErrBlockedTarget) {
				ssrfBlockedCount++
				if firstBlockedErr == nil {
					firstBlockedErr = err
				}
			} else {
				validationErrCount++
			}
			continue
		}

		var page *ScrapedPage
		if cachedRoot != nil && targetURL.String() == cachedRootURL {
			page, err = s.scrapePageFromOutcome(ctx, *cachedRoot, opts.AllowJSRenderFallback)
		} else {
			page, err = s.scrapePage(ctx, targetURL, opts.AllowJSRenderFallback)
		}
		if err != nil {
			if errors.Is(err, domain.ErrBlockedTarget) {
				ssrfBlockedCount++
				if firstBlockedErr == nil {
					firstBlockedErr = err
				}
				continue
			}
			if ctx.Err() != nil {
				return SiteReadResult{
					Pages:   pages,
					Blocked: len(pages) == 0,
				}, ctx.Err()
			}
			continue
		}
		if page != nil {
			pages = append(pages, *page)
		}
	}

	if len(pages) == 0 {
		if ssrfBlockedCount == len(targets) {
			return SiteReadResult{
				Pages:   []ScrapedPage{},
				Blocked: true,
			}, fmt.Errorf("%w: all requested URLs were blocked by SSRF policy: %v", domain.ErrBlockedTarget, firstBlockedErr)
		}
		if validationErrCount == len(targets) {
			return SiteReadResult{
				Pages:   []ScrapedPage{},
				Blocked: true,
			}, fmt.Errorf("%w: all requested URLs are invalid", domain.ErrValidation)
		}
	}

	return SiteReadResult{
		Pages:   pages,
		Blocked: len(pages) == 0,
	}, nil
}

// ScrapeOnboarding discovers up to opts.MaxPages (clamped to [1, DefaultOnboardingMaxPages])
// representative URLs for rawTarget and reads their text. If no pages can be read from a
// bare apex domain, it retries once against www.<host> before returning Blocked: true.
func (s *Scraper) ScrapeOnboarding(ctx context.Context, rawTarget string, opts OnboardingOptions) (SiteReadResult, error) {
	rootURL, err := NormalizeAndValidateURL(rawTarget)
	if err != nil {
		return SiteReadResult{
			Pages:   []ScrapedPage{},
			Blocked: errors.Is(err, domain.ErrBlockedTarget),
		}, err
	}

	maxPages := clampLimit(opts.MaxPages, DefaultOnboardingMaxPages)
	res, err := s.scrapeSite(ctx, rootURL, maxPages, opts.AllowJSRenderFallback)
	if err != nil {
		return res, err
	}

	if !res.Blocked || len(res.Pages) > 0 || ctx.Err() != nil {
		return res, nil
	}

	wwwURL, ok := apexToWWWURL(rootURL)
	if !ok {
		return res, nil
	}

	wwwRes, wwwErr := s.scrapeSite(ctx, wwwURL, maxPages, opts.AllowJSRenderFallback)
	if wwwErr != nil {
		if ctx.Err() != nil {
			return wwwRes, ctx.Err()
		}
		return res, nil
	}
	if !wwwRes.Blocked && len(wwwRes.Pages) > 0 {
		return wwwRes, nil
	}
	return res, nil
}

func (s *Scraper) scrapeSite(ctx context.Context, rootURL *url.URL, maxPages int, allowJS bool) (SiteReadResult, error) {
	mapRes, cachedRoot, err := s.discoverLinksAndCachedRoot(ctx, rootURL, maxPages)
	if err != nil {
		return SiteReadResult{
			RootURL: rootURL.String(),
			Pages:   []ScrapedPage{},
			Blocked: true,
		}, err
	}

	readRes, err := s.readPages(ctx, mapRes.URLs, ReadPagesOptions{
		MaxPages:              maxPages,
		AllowJSRenderFallback: allowJS,
	}, rootURL.String(), cachedRoot)
	if err != nil {
		return SiteReadResult{
			RootURL:        rootURL.String(),
			Pages:          []ScrapedPage{},
			DiscoveredURLs: mapRes.URLs,
			Blocked:        true,
		}, err
	}

	readRes.RootURL = rootURL.String()
	readRes.DiscoveredURLs = mapRes.URLs
	return readRes, nil
}

func (s *Scraper) mapLinksFromURL(ctx context.Context, rootURL *url.URL, limit int) (MapLinksResult, error) {
	res, _, err := s.discoverLinksAndCachedRoot(ctx, rootURL, limit)
	return res, err
}

func (s *Scraper) discoverLinksAndCachedRoot(ctx context.Context, rootURL *url.URL, limit int) (MapLinksResult, *fetchOutcome, error) {
	rootStr := rootURL.String()
	origin := canonicalOrigin(rootURL)
	sitemapURL := &url.URL{
		Scheme: rootURL.Scheme,
		Host:   rootURL.Host,
		Path:   "/sitemap.xml",
	}

	outcome := s.fetchResource(ctx, sitemapURL)
	if outcome.kind == fetchDirectSSRFBlocked {
		return MapLinksResult{
			RootURL: rootStr,
			URLs:    []string{},
			Blocked: true,
		}, nil, outcome.err
	}
	if outcome.kind == fetchContextCanceled {
		return MapLinksResult{
			RootURL: rootStr,
			URLs:    []string{},
			Blocked: false,
		}, nil, outcome.err
	}

	urls := make([]string, 0, min(limit, DefaultMapLinksMax))
	seen := make(map[string]struct{}, limit)
	urls = append(urls, rootStr)
	seen[rootStr] = struct{}{}

	if outcome.kind == fetchOK && len(outcome.body) > 0 && len(urls) < limit {
		baseURL := outcome.finalURL
		if baseURL == nil {
			baseURL = sitemapURL
		}
		pageURLs, childSitemaps := parseSitemapDocument(string(outcome.body), baseURL, origin)
		appendUniqueURLs(&urls, seen, pageURLs, limit)

		if len(urls) < limit && len(childSitemaps) > 0 {
			seenSitemaps := map[string]struct{}{
				sitemapURL.String(): {},
			}
			if outcome.finalURL != nil {
				seenSitemaps[outcome.finalURL.String()] = struct{}{}
			}
			fetchedChildren := 0
			for _, rawChild := range childSitemaps {
				if len(urls) >= limit || fetchedChildren >= MaxChildSitemaps {
					break
				}
				if _, dup := seenSitemaps[rawChild]; dup {
					continue
				}
				seenSitemaps[rawChild] = struct{}{}

				childURL, parseErr := NormalizeAndValidateURL(rawChild)
				if parseErr != nil {
					continue
				}
				fetchedChildren++
				childOutcome := s.fetchResource(ctx, childURL)
				if childOutcome.kind == fetchContextCanceled {
					return MapLinksResult{
						RootURL: rootStr,
						URLs:    []string{},
						Blocked: false,
					}, nil, childOutcome.err
				}
				if childOutcome.kind != fetchOK || len(childOutcome.body) == 0 {
					continue
				}
				childBase := childOutcome.finalURL
				if childBase == nil {
					childBase = childURL
				}
				childPages, _ := parseSitemapDocument(string(childOutcome.body), childBase, origin)
				appendUniqueURLs(&urls, seen, childPages, limit)
			}
		}
	}

	var cachedRoot *fetchOutcome
	if len(urls) == 1 && limit > 1 {
		rootOutcome := s.fetchResource(ctx, rootURL)
		if rootOutcome.kind == fetchDirectSSRFBlocked {
			return MapLinksResult{
				RootURL: rootStr,
				URLs:    []string{},
				Blocked: true,
			}, nil, rootOutcome.err
		}
		if rootOutcome.kind == fetchContextCanceled {
			return MapLinksResult{
				RootURL: rootStr,
				URLs:    []string{},
				Blocked: false,
			}, nil, rootOutcome.err
		}
		cachedRoot = &rootOutcome
		if rootOutcome.kind == fetchOK && len(rootOutcome.body) > 0 {
			linkBase := rootOutcome.finalURL
			if linkBase == nil {
				linkBase = rootURL
			} else {
				seen[linkBase.String()] = struct{}{}
			}
			homeLinks := extractHomepageLinks(string(rootOutcome.body), linkBase, rootURL)
			appendUniqueURLs(&urls, seen, homeLinks, limit)
		}
	}

	return MapLinksResult{
		RootURL: rootStr,
		URLs:    urls,
		Blocked: false,
	}, cachedRoot, nil
}

func appendUniqueURLs(dst *[]string, seen map[string]struct{}, candidates []string, limit int) {
	for _, candidate := range candidates {
		if len(*dst) >= limit {
			break
		}
		if _, dup := seen[candidate]; dup {
			continue
		}
		seen[candidate] = struct{}{}
		*dst = append(*dst, candidate)
	}
}

type fetchKind int

const (
	fetchOK fetchKind = iota
	fetchDirectSSRFBlocked
	fetchRedirectSSRFBlocked
	fetchNotFoundOrGone
	fetchWAFOrTimeout
	fetchUnreadable
	fetchContextCanceled
)

type fetchOutcome struct {
	kind     fetchKind
	finalURL *url.URL
	body     []byte
	err      error
}

func (s *Scraper) fetchResource(ctx context.Context, startURL *url.URL) fetchOutcome {
	reqCtx, cancel := context.WithTimeout(ctx, s.fetchTimeout)
	defer cancel()

	current := cloneURL(startURL)
	for hop := 0; hop <= MaxRedirects; hop++ {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, current.String(), nil)
		if err != nil {
			return fetchOutcome{kind: fetchUnreadable, finalURL: current, err: err}
		}
		req.Header.Set("User-Agent", s.userAgent)
		req.Header.Set("Accept", defaultAcceptHeader)

		resp, body, err := s.ng.DoLimited(req)
		if err != nil {
			if isNetguardSSRFError(err) {
				wrapped := fmt.Errorf("%w: %v", domain.ErrBlockedTarget, err)
				if hop == 0 {
					return fetchOutcome{kind: fetchDirectSSRFBlocked, finalURL: current, err: wrapped}
				}
				return fetchOutcome{kind: fetchRedirectSSRFBlocked, finalURL: current, err: wrapped}
			}
			if ctx.Err() != nil {
				return fetchOutcome{kind: fetchContextCanceled, finalURL: current, err: ctx.Err()}
			}
			if errors.Is(err, netguard.ErrBodyTooLarge) {
				return fetchOutcome{kind: fetchUnreadable, finalURL: current, err: err}
			}
			return fetchOutcome{kind: fetchWAFOrTimeout, finalURL: current, err: err}
		}

		status := resp.StatusCode
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			if len(body) > MaxResponseBytes {
				return fetchOutcome{kind: fetchUnreadable, finalURL: current, err: netguard.ErrBodyTooLarge}
			}
			return fetchOutcome{kind: fetchOK, finalURL: current, body: body}
		}

		if status == http.StatusNotFound || status == http.StatusGone {
			return fetchOutcome{kind: fetchNotFoundOrGone, finalURL: current}
		}

		if status >= http.StatusMultipleChoices && status < http.StatusBadRequest {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" || hop == MaxRedirects {
				return fetchOutcome{kind: fetchUnreadable, finalURL: current}
			}
			locURL, parseErr := url.Parse(loc)
			if parseErr != nil {
				return fetchOutcome{kind: fetchUnreadable, finalURL: current, err: parseErr}
			}
			resolved := current.ResolveReference(locURL)
			validated, valErr := NormalizeAndValidateURL(resolved.String())
			if valErr != nil {
				if errors.Is(valErr, domain.ErrBlockedTarget) {
					return fetchOutcome{kind: fetchRedirectSSRFBlocked, finalURL: current, err: valErr}
				}
				return fetchOutcome{kind: fetchUnreadable, finalURL: current, err: valErr}
			}
			current = validated
			continue
		}

		if isWAFOrBlockStatus(status) {
			return fetchOutcome{kind: fetchWAFOrTimeout, finalURL: current}
		}

		return fetchOutcome{kind: fetchUnreadable, finalURL: current}
	}

	return fetchOutcome{kind: fetchUnreadable, finalURL: current}
}

func (s *Scraper) scrapePage(ctx context.Context, targetURL *url.URL, allowJS bool) (*ScrapedPage, error) {
	outcome := s.fetchResource(ctx, targetURL)
	return s.scrapePageFromOutcome(ctx, outcome, allowJS)
}

func (s *Scraper) scrapePageFromOutcome(ctx context.Context, outcome fetchOutcome, allowJS bool) (*ScrapedPage, error) {
	switch outcome.kind {
	case fetchDirectSSRFBlocked:
		return nil, outcome.err
	case fetchRedirectSSRFBlocked, fetchNotFoundOrGone, fetchUnreadable:
		return nil, nil
	case fetchContextCanceled:
		return nil, outcome.err
	case fetchOK:
		title, text := extractHTML(string(outcome.body))
		if text != "" {
			return &ScrapedPage{
				URL:           outcome.finalURL.String(),
				Title:         title,
				Text:          text,
				RenderedViaJS: false,
			}, nil
		}
		if !allowJS {
			return nil, nil
		}
		return s.renderViaJS(ctx, outcome.finalURL)
	case fetchWAFOrTimeout:
		if !allowJS {
			return nil, nil
		}
		return s.renderViaJS(ctx, outcome.finalURL)
	default:
		return nil, nil
	}
}

func (s *Scraper) renderViaJS(ctx context.Context, targetURL *url.URL) (*ScrapedPage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.rendererProvider == nil {
		return nil, nil
	}
	renderer := s.rendererProvider()
	if renderer == nil {
		return nil, nil
	}

	renderCtx, cancel := context.WithTimeout(ctx, s.fetchTimeout)
	defer cancel()

	resp, err := renderer.Render(renderCtx, domain.PageRenderRequest{
		ProjectContext: domain.ProjectContextMeta{
			Domain: targetURL.Hostname(),
		},
		Payload: domain.PageRenderPayload{
			URL: targetURL.String(),
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if resp.Status != domain.StatusOK || strings.TrimSpace(resp.Result.HTML) == "" {
		return nil, nil
	}

	title, text := extractHTML(resp.Result.HTML)
	if text == "" {
		return nil, nil
	}
	return &ScrapedPage{
		URL:           targetURL.String(),
		Title:         title,
		Text:          text,
		RenderedViaJS: true,
	}, nil
}

type sitemapEntryKind int

const (
	sitemapEntryAuto sitemapEntryKind = iota
	sitemapEntryPage
	sitemapEntryChild
)

type rawSitemapEntry struct {
	loc  string
	kind sitemapEntryKind
}

func parseSitemapDocument(xmlBody string, baseURL *url.URL, expectedOrigin string) (pageURLs []string, childSitemaps []string) {
	clean := postgres.SanitizeNUL(xmlBody)
	entries, xmlOK := extractSitemapEntriesXML(clean)
	if !xmlOK {
		rawLocs := extractSitemapLocsFallback(clean)
		entries = make([]rawSitemapEntry, 0, len(rawLocs))
		for _, loc := range rawLocs {
			entries = append(entries, rawSitemapEntry{loc: loc, kind: sitemapEntryAuto})
		}
	}

	pageURLs = make([]string, 0, len(entries))
	childSitemaps = make([]string, 0)
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry.loc)
		if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n\x00") {
			continue
		}
		locURL, err := url.Parse(trimmed)
		if err != nil {
			continue
		}
		resolved := baseURL.ResolveReference(locURL)
		if resolved.User != nil {
			continue
		}
		resolved.Scheme = strings.ToLower(resolved.Scheme)
		if resolved.Scheme != "http" && resolved.Scheme != "https" {
			continue
		}
		host := strings.TrimRight(strings.ToLower(resolved.Hostname()), ".")
		if host == "" {
			continue
		}
		resolved.Host = formatCanonicalHost(resolved.Scheme, host, resolved.Port())
		if canonicalOrigin(resolved) != expectedOrigin {
			continue
		}
		resolved.Fragment = ""
		resolved.RawFragment = ""
		if resolved.Path == "" {
			resolved.Path = "/"
		}

		lowerPath := strings.ToLower(resolved.Path)
		if isGzipSitemapPath(lowerPath) {
			continue
		}
		isXML := strings.HasSuffix(lowerPath, ".xml")
		switch entry.kind {
		case sitemapEntryChild:
			childSitemaps = append(childSitemaps, resolved.String())
		case sitemapEntryPage:
			if isXML {
				continue
			}
			pageURLs = append(pageURLs, resolved.String())
		default:
			if isXML {
				childSitemaps = append(childSitemaps, resolved.String())
			} else {
				pageURLs = append(pageURLs, resolved.String())
			}
		}
	}
	return pageURLs, childSitemaps
}

func extractSitemapEntriesXML(xmlBody string) ([]rawSitemapEntry, bool) {
	dec := xml.NewDecoder(strings.NewReader(xmlBody))
	var entries []rawSitemapEntry
	var stack []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return entries, true
		}
		if err != nil {
			return nil, false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if local == "loc" && isSitemapLocNamespace(t.Name.Space) {
				kind := classifySitemapLocStack(stack)
				var text string
				if err := dec.DecodeElement(&text, &t); err != nil {
					return nil, false
				}
				entries = append(entries, rawSitemapEntry{loc: text, kind: kind})
				continue
			}
			stack = append(stack, local)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
}

func classifySitemapLocStack(stack []string) sitemapEntryKind {
	if len(stack) == 0 {
		return sitemapEntryAuto
	}
	parent := stack[len(stack)-1]
	if parent == "sitemap" {
		return sitemapEntryChild
	}
	if parent == "url" {
		return sitemapEntryPage
	}
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == "sitemapindex" {
			return sitemapEntryChild
		}
		if stack[i] == "urlset" {
			return sitemapEntryPage
		}
	}
	return sitemapEntryAuto
}

func isGzipSitemapPath(lowerPath string) bool {
	return strings.HasSuffix(lowerPath, ".xml.gz") || strings.HasSuffix(lowerPath, ".gz")
}

func isSitemapLocNamespace(space string) bool {
	switch strings.ToLower(strings.TrimSpace(space)) {
	case "",
		"http://www.sitemaps.org/schemas/sitemap/0.9",
		"https://www.sitemaps.org/schemas/sitemap/0.9",
		"http://www.google.com/schemas/sitemap/0.84":
		return true
	default:
		return false
	}
}

func extractSitemapLocsFallback(xmlBody string) []string {
	matches := locTagFallbackRE.FindAllStringSubmatch(xmlBody, -1)
	locs := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) >= 2 {
			locs = append(locs, stdhtml.UnescapeString(strings.TrimSpace(m[1])))
		}
	}
	return locs
}

func extractHomepageLinks(rawHTML string, baseURL *url.URL, rootURL *url.URL) []string {
	cleanHTML := postgres.SanitizeNUL(rawHTML)
	if cleanHTML == "" {
		return nil
	}
	if baseURL == nil {
		baseURL = rootURL
	}
	originRef := rootURL
	if isSameHostOrWWWTwin(baseURL, rootURL) {
		originRef = baseURL
	}

	z := html.NewTokenizer(strings.NewReader(cleanHTML))
	ignoredDepth := 0
	var out []string

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return out

		case html.StartTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := string(nameBytes)
			if isIgnoredTag(tag) {
				ignoredDepth++
				continue
			}
			if ignoredDepth > 0 || tag != "a" || !hasAttr {
				continue
			}
			if normalized, ok := extractNormalizedAnchorHref(z, baseURL, originRef, rootURL); ok {
				out = append(out, normalized)
			}

		case html.EndTagToken:
			nameBytes, _ := z.TagName()
			if isIgnoredTag(string(nameBytes)) && ignoredDepth > 0 {
				ignoredDepth--
			}

		case html.SelfClosingTagToken:
			if ignoredDepth > 0 {
				continue
			}
			nameBytes, hasAttr := z.TagName()
			if string(nameBytes) != "a" || !hasAttr {
				continue
			}
			if normalized, ok := extractNormalizedAnchorHref(z, baseURL, originRef, rootURL); ok {
				out = append(out, normalized)
			}
		}
	}
}

func extractNormalizedAnchorHref(z *html.Tokenizer, baseURL *url.URL, originRef *url.URL, rootURL *url.URL) (string, bool) {
	var rawHref string
	more := true
	for more {
		var key, val []byte
		key, val, more = z.TagAttr()
		if string(key) == "href" {
			rawHref = strings.TrimSpace(string(val))
			break
		}
	}
	if rawHref == "" || strings.HasPrefix(rawHref, "#") || strings.ContainsAny(rawHref, "\x00\r\n\t") {
		return "", false
	}

	lowerHref := strings.ToLower(rawHref)
	if strings.HasPrefix(lowerHref, "mailto:") ||
		strings.HasPrefix(lowerHref, "tel:") ||
		strings.HasPrefix(lowerHref, "javascript:") ||
		strings.HasPrefix(lowerHref, "data:") {
		return "", false
	}

	ref, err := url.Parse(rawHref)
	if err != nil {
		return "", false
	}
	resolved := baseURL.ResolveReference(ref)
	if resolved.User != nil {
		return "", false
	}
	resolved.Scheme = strings.ToLower(resolved.Scheme)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", false
	}
	host := strings.TrimRight(strings.ToLower(resolved.Hostname()), ".")
	if host == "" {
		return "", false
	}
	resolved.Host = formatCanonicalHost(resolved.Scheme, host, resolved.Port())
	if !isSameOriginOrWWWTwin(resolved, originRef) && !isSameOriginOrWWWTwin(resolved, rootURL) {
		return "", false
	}
	if isNonDocumentAssetPath(resolved.Path) {
		return "", false
	}

	resolved.Fragment = ""
	resolved.RawFragment = ""
	if resolved.Path == "" {
		resolved.Path = "/"
	}
	return resolved.String(), true
}

func isSameOriginOrWWWTwin(candidate, ref *url.URL) bool {
	if candidate == nil || ref == nil {
		return false
	}
	if canonicalOrigin(candidate) == canonicalOrigin(ref) {
		return true
	}
	if !strings.EqualFold(candidate.Scheme, ref.Scheme) {
		return false
	}
	if canonicalPort(candidate) != canonicalPort(ref) {
		return false
	}
	return isSameHostOrWWWTwin(candidate, ref)
}

func isSameHostOrWWWTwin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	aHost := strings.TrimRight(strings.ToLower(a.Hostname()), ".")
	bHost := strings.TrimRight(strings.ToLower(b.Hostname()), ".")
	if aHost == "" || bHost == "" {
		return false
	}
	if aHost == bHost {
		return true
	}
	if _, err := netip.ParseAddr(aHost); err == nil {
		return false
	}
	if _, err := netip.ParseAddr(bHost); err == nil {
		return false
	}
	if aHost == "localhost" || bHost == "localhost" ||
		strings.HasSuffix(aHost, ".localhost") || strings.HasSuffix(bHost, ".localhost") {
		return false
	}
	return aHost == "www."+bHost || bHost == "www."+aHost
}

func canonicalPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func isNonDocumentAssetPath(rawPath string) bool {
	ext := path.Ext(strings.ToLower(rawPath))
	if ext == "" {
		return false
	}
	_, blocked := nonDocumentExtensions[ext]
	return blocked
}

func normalizeScheme(trimmed string) (string, error) {
	if idx := strings.Index(trimmed, "://"); idx >= 0 {
		schemePart := trimmed[:idx]
		if !isValidSchemeSyntax(schemePart) {
			return "", fmt.Errorf("%w: invalid URL scheme %q", domain.ErrValidation, schemePart)
		}
		lowerScheme := strings.ToLower(schemePart)
		if lowerScheme != "http" && lowerScheme != "https" {
			return "", fmt.Errorf("%w: unsupported URL scheme %q", domain.ErrBlockedTarget, schemePart)
		}
		return trimmed, nil
	}

	// Detect non-hierarchical schemes such as javascript:, data:, file:, mailto:
	// while preserving bare host:port inputs like example.com:8080/path.
	delim := strings.IndexAny(trimmed, ":/?#")
	if delim > 0 && trimmed[delim] == ':' {
		prefix := trimmed[:delim]
		rest := trimmed[delim+1:]
		if isValidSchemeSyntax(prefix) && !startsWithPortDigits(rest) {
			lowerScheme := strings.ToLower(prefix)
			if lowerScheme != "http" && lowerScheme != "https" {
				return "", fmt.Errorf("%w: unsupported URL scheme %q", domain.ErrBlockedTarget, prefix)
			}
			return "", fmt.Errorf("%w: malformed URL %q", domain.ErrValidation, trimmed)
		}
	}

	return "https://" + trimmed, nil
}

func isValidSchemeSyntax(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if i == 0 {
			if !isAlpha {
				return false
			}
			continue
		}
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func startsWithPortDigits(rest string) bool {
	end := strings.IndexAny(rest, "/?#")
	seg := rest
	if end >= 0 {
		seg = rest[:end]
	}
	if len(seg) == 0 || len(seg) > 5 {
		return false
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func formatCanonicalHost(scheme, cleanHost, port string) string {
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		return net.JoinHostPort(cleanHost, port)
	}
	if strings.Contains(cleanHost, ":") {
		return "[" + cleanHost + "]"
	}
	return cleanHost
}

func canonicalOrigin(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func apexToWWWURL(rootURL *url.URL) (*url.URL, bool) {
	host := strings.TrimRight(strings.ToLower(rootURL.Hostname()), ".")
	if host == "" || strings.HasPrefix(host, "www.") {
		return nil, false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, false
	}
	cp := cloneURL(rootURL)
	cp.Host = formatCanonicalHost(cp.Scheme, "www."+host, cp.Port())
	return cp, true
}

func cloneURL(u *url.URL) *url.URL {
	cp := *u
	return &cp
}

func clampLimit(requested, maxCap int) int {
	if requested <= 0 || requested > maxCap {
		return maxCap
	}
	return requested
}

func isNetguardSSRFError(err error) bool {
	return errors.Is(err, netguard.ErrBlockedScheme) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrBlockedIP)
}

func isWAFOrBlockStatus(status int) bool {
	return status == http.StatusForbidden ||
		status == http.StatusTooManyRequests ||
		status == http.StatusServiceUnavailable ||
		(status >= 520 && status <= 526)
}
