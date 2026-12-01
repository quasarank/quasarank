package scrape_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

type fakePageRenderer struct {
	mu      sync.Mutex
	calls   []domain.PageRenderRequest
	handler func(ctx context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error)
}

func (f *fakePageRenderer) Render(ctx context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, req)
	}
	return domain.PageRenderResponse{
		Status: domain.StatusNotConfigured,
	}, nil
}

func (f *fakePageRenderer) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type staticResolver struct {
	records map[string][]netip.Addr
}

func (r *staticResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	if addrs, ok := r.records[strings.ToLower(host)]; ok {
		out := make([]netip.Addr, len(addrs))
		copy(out, addrs)
		return out, nil
	}
	return nil, fmt.Errorf("resolver: unknown host %s", host)
}

func TestNormalizeAndValidateURL(t *testing.T) {
	t.Parallel()

	t.Run("valid_normalization", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			raw  string
			want string
		}{
			{raw: "example.com", want: "https://example.com/"},
			{raw: "  HTTP://Example.COM/About?x=1#team  ", want: "http://example.com/About?x=1"},
			{raw: "https://example.com:443/pricing#top", want: "https://example.com/pricing"},
			{raw: "http://127.0.0.1:8080/test#frag", want: "http://127.0.0.1:8080/test"},
		}
		for _, tc := range cases {
			got, err := scrape.NormalizeAndValidateURL(tc.raw)
			if err != nil {
				t.Fatalf("NormalizeAndValidateURL(%q) unexpected error: %v", tc.raw, err)
			}
			if got.String() != tc.want {
				t.Fatalf("NormalizeAndValidateURL(%q) = %q, want %q", tc.raw, got.String(), tc.want)
			}
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		t.Parallel()
		invalid := []string{
			"",
			"   ",
			"://missing-scheme",
			"http://",
			"//evil.example/page",
			"http://user:pass@example.com/",
			"http://bad host.example/",
			"http://example.com/bad\x00path",
		}
		for _, raw := range invalid {
			_, err := scrape.NormalizeAndValidateURL(raw)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("NormalizeAndValidateURL(%q) err = %v, want domain.ErrValidation", raw, err)
			}
		}
	})

	t.Run("blocked_targets", func(t *testing.T) {
		t.Parallel()
		blocked := []string{
			"file:///etc/passwd",
			"ftp://example.com/file",
			"gopher://127.0.0.1/",
			"javascript:alert(1)",
			"http://metadata/computeMetadata/v1/",
			"http://metadata.google.internal/",
			"http://printer.local/",
			"http://service.internal/",
			"http://host.localdomain/",
			"http://router.home.arpa/",
			"http://169.254.169.254/latest/meta-data/",
			"http://100.100.100.200/latest/meta-data/",
			"http://10.0.0.1/admin",
			"http://192.168.1.1/",
			"http://[::ffff:127.0.0.1]/",
		}
		for _, raw := range blocked {
			_, err := scrape.NormalizeAndValidateURL(raw)
			if !errors.Is(err, domain.ErrBlockedTarget) {
				t.Fatalf("NormalizeAndValidateURL(%q) err = %v, want domain.ErrBlockedTarget", raw, err)
			}
		}
	})
}

func TestScraper_OnboardingCapsAndExtraction(t *testing.T) {
	t.Parallel()

	var seenUA atomic.Value
	var seenAccept atomic.Value
	var pageFetches atomic.Int32

	cjkTail := strings.Repeat("語", 5000)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA.Store(r.Header.Get("User-Agent"))
		seenAccept.Store(r.Header.Get("Accept"))

		switch r.URL.Path {
		case "/sitemap.xml":
			var sb strings.Builder
			sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:image="http://www.google.com/schemas/sitemap-image/1.1" xmlns:video="http://www.google.com/schemas/sitemap-video/1.1">`)
			// Duplicate root URL with embedded foreign-namespace <image:loc> and <video:loc> assets.
			sb.WriteString(fmt.Sprintf("<url><loc>%s/</loc><image:image><image:loc>%s/assets/hero.jpg</image:loc></image:image><video:video><video:loc>%s/assets/demo.mp4</video:loc></video:video></url>", srv.URL, srv.URL, srv.URL))
			// 2 nested XML sitemaps (including uppercase .XML with query string) must be skipped.
			sb.WriteString(fmt.Sprintf("<url><loc>%s/nested-sitemap.xml</loc></url>", srv.URL))
			sb.WriteString(fmt.Sprintf("<url><loc>%s/posts.XML?v=1</loc></url>", srv.URL))
			// Cross-origin protocol-relative and prefix-confusion URLs must be skipped.
			sb.WriteString("<url><loc>//evil.example/page</loc></url>")
			sb.WriteString(fmt.Sprintf("<url><loc>%s.evil.example/spoof</loc></url>", srv.URL))
			// 12 valid same-origin HTML URLs.
			for i := 1; i <= 12; i++ {
				sb.WriteString(fmt.Sprintf("<url><loc>%s/page-%d</loc></url>", srv.URL, i))
			}
			sb.WriteString("</urlset>")
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(sb.String()))
		case "/":
			pageFetches.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(
				`<script>evil()</script><style>.x{}</style><noscript>nojs</noscript>` +
					`<svg><title>SVG Icon</title><text>hidden-svg</text></svg>` +
					`<template>hidden-template</template><!-- hidden-comment -->` +
					`<title>  Hello &amp; Co  </title><p>First` + "\x00" + `</p><div>Second</div>` + cjkTail,
			))
		default:
			if strings.HasPrefix(r.URL.Path, "/page-") {
				pageFetches.Add(1)
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = fmt.Fprintf(w, "<html><head><title>Page %s</title></head><body><main>Content for %s</main></body></html>", r.URL.Path, r.URL.Path)
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
	scraper := scrape.New(ng, nil)

	// 1. MapLinks returns root + 12 same-origin HTML URLs (skipping .xml, .XML?v=1, //evil.example/page, prefix spoof).
	mapRes, err := scraper.MapLinks(context.Background(), srv.URL, scrape.DefaultMapLinksMax)
	if err != nil {
		t.Fatalf("MapLinks failed: %v", err)
	}
	if mapRes.Blocked {
		t.Fatalf("MapLinks blocked = true, want false")
	}
	if wantCount := 13; len(mapRes.URLs) != wantCount {
		t.Fatalf("MapLinks len(URLs) = %d, want %d; urls=%v", len(mapRes.URLs), wantCount, mapRes.URLs)
	}
	if mapRes.RootURL != srv.URL+"/" {
		t.Fatalf("MapLinks RootURL = %q, want %q", mapRes.RootURL, srv.URL+"/")
	}
	if mapRes.URLs[0] != srv.URL+"/" {
		t.Fatalf("MapLinks URLs[0] = %q, want %q", mapRes.URLs[0], srv.URL+"/")
	}
	for _, u := range mapRes.URLs {
		if strings.Contains(u, "evil.example") {
			t.Fatalf("MapLinks leaked cross-origin URL %q", u)
		}
		if strings.Contains(strings.ToLower(u), ".xml") {
			t.Fatalf("MapLinks leaked nested XML URL %q", u)
		}
		if strings.Contains(u, "/assets/") {
			t.Fatalf("MapLinks leaked foreign-namespace asset URL %q", u)
		}
	}

	// Verify headers sent.
	if gotUA, _ := seenUA.Load().(string); gotUA != scrape.DefaultUserAgent {
		t.Fatalf("User-Agent = %q, want %q", gotUA, scrape.DefaultUserAgent)
	}
	if gotAccept, _ := seenAccept.Load().(string); gotAccept == "" {
		t.Fatalf("Accept header was empty")
	}

	// 2. MapLinks respects smaller limit.
	cappedMap, err := scraper.MapLinks(context.Background(), srv.URL, 4)
	if err != nil {
		t.Fatalf("MapLinks(limit=4) failed: %v", err)
	}
	if len(cappedMap.URLs) != 4 {
		t.Fatalf("MapLinks(limit=4) len = %d, want 4", len(cappedMap.URLs))
	}

	// 3. ScrapeOnboarding reads at most 5 pages even when MaxPages exceeds DefaultOnboardingMaxPages.
	pageFetches.Store(0)
	siteRes, err := scraper.ScrapeOnboarding(context.Background(), srv.URL, scrape.OnboardingOptions{
		MaxPages: 12,
	})
	if err != nil {
		t.Fatalf("ScrapeOnboarding failed: %v", err)
	}
	if siteRes.Blocked {
		t.Fatalf("ScrapeOnboarding blocked = true, want false")
	}
	if len(siteRes.Pages) != scrape.DefaultOnboardingMaxPages {
		t.Fatalf("ScrapeOnboarding len(Pages) = %d, want %d", len(siteRes.Pages), scrape.DefaultOnboardingMaxPages)
	}
	if gotFetches := pageFetches.Load(); gotFetches != scrape.DefaultOnboardingMaxPages {
		t.Fatalf("page fetches = %d, want %d", gotFetches, scrape.DefaultOnboardingMaxPages)
	}

	// Verify JSON serialization emits root_url on ScrapeOnboarding.
	rawJSON, err := json.Marshal(siteRes)
	if err != nil {
		t.Fatalf("json.Marshal(siteRes) failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if decoded["root_url"] != srv.URL+"/" {
		t.Fatalf("ScrapeOnboarding JSON root_url = %v, want %q", decoded["root_url"], srv.URL+"/")
	}

	// 4. Verify streaming HTML extraction, NUL stripping, block-space boundary, and clean 4000-rune UTF-8 truncation.
	home := siteRes.Pages[0]
	if home.Title == nil || *home.Title != "Hello & Co" {
		t.Fatalf("home.Title = %v, want %q", home.Title, "Hello & Co")
	}
	if !strings.HasPrefix(home.Text, "First Second ") {
		t.Fatalf("home.Text prefix = %q, want prefix %q", home.Text[:min(40, len(home.Text))], "First Second ")
	}
	for _, forbidden := range []string{"evil()", ".x{}", "nojs", "SVG Icon", "hidden-svg", "hidden-template", "hidden-comment", "\x00"} {
		if strings.Contains(home.Text, forbidden) {
			t.Fatalf("home.Text leaked forbidden fragment %q", forbidden)
		}
	}
	if gotRunes := utf8.RuneCountInString(home.Text); gotRunes != scrape.PerPageCharLimit {
		t.Fatalf("RuneCountInString(home.Text) = %d, want %d", gotRunes, scrape.PerPageCharLimit)
	}
	if !utf8.ValidString(home.Text) {
		t.Fatalf("home.Text is not valid UTF-8")
	}
	if strings.ContainsRune(home.Text, '\ufffd') {
		t.Fatalf("home.Text contains replacement character U+FFFD")
	}

	// 5. Verify MapLinks clamps at DefaultMapLinksMax (60) and custom WithUserAgent works.
	t.Run("map_links_60_cap_and_custom_ua_and_malformed_xml_fallback", func(t *testing.T) {
		t.Parallel()
		var customUA atomic.Value
		var bigSrv *httptest.Server
		bigSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			customUA.Store(r.Header.Get("User-Agent"))
			if r.URL.Path == "/sitemap.xml" {
				// Intentionally include an unescaped '&' to exercise fallback <loc> scanner,
				// plus a same-origin <image:loc> that must be ignored.
				var sb strings.Builder
				sb.WriteString(`<urlset xmlns:image="http://www.google.com/schemas/sitemap-image/1.1"><url><loc>`)
				sb.WriteString(bigSrv.URL)
				sb.WriteString(`/search?a=1&b=2</loc><image:image><image:loc>`)
				sb.WriteString(bigSrv.URL)
				sb.WriteString(`/assets/hero-fallback.jpg</image:loc></image:image></url>`)
				for i := 1; i <= 75; i++ {
					sb.WriteString(fmt.Sprintf("<url><loc>%s/item-%d</loc></url>", bigSrv.URL, i))
				}
				sb.WriteString("</urlset>")
				_, _ = w.Write([]byte(sb.String()))
				return
			}
			http.NotFound(w, r)
		}))
		defer bigSrv.Close()

		customScraper := scrape.New(
			netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes)),
			nil,
			scrape.WithUserAgent("CustomBot/2.0"),
		)
		res, err := customScraper.MapLinks(context.Background(), bigSrv.URL, 100)
		if err != nil {
			t.Fatalf("MapLinks(100) failed: %v", err)
		}
		if len(res.URLs) != scrape.DefaultMapLinksMax {
			t.Fatalf("MapLinks(100) len = %d, want %d", len(res.URLs), scrape.DefaultMapLinksMax)
		}
		if res.URLs[1] != bigSrv.URL+"/search?a=1&b=2" {
			t.Fatalf("MapLinks fallback URLs[1] = %q, want %q", res.URLs[1], bigSrv.URL+"/search?a=1&b=2")
		}
		for _, u := range res.URLs {
			if strings.Contains(u, "hero-fallback.jpg") {
				t.Fatalf("MapLinks fallback scanner leaked foreign-namespace <image:loc> URL %q", u)
			}
		}
		if gotUA, _ := customUA.Load().(string); gotUA != "CustomBot/2.0" {
			t.Fatalf("custom User-Agent = %q, want %q", gotUA, "CustomBot/2.0")
		}
	})
}

func TestScraper_RedirectsOversizeTimeoutAndSSRF(t *testing.T) {
	t.Parallel()

	var hitR4 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/r3-0":
			http.Redirect(w, r, "/r3-1", http.StatusFound)
		case "/r3-1":
			http.Redirect(w, r, "/r3-2", http.StatusFound)
		case "/r3-2":
			http.Redirect(w, r, "/r3-3", http.StatusFound)
		case "/r3-3":
			_, _ = w.Write([]byte("<html><title>Three Hops</title><body><p>Reached after 3 redirects</p></body></html>"))
		case "/r4-0":
			http.Redirect(w, r, "/r4-1", http.StatusFound)
		case "/r4-1":
			http.Redirect(w, r, "/r4-2", http.StatusFound)
		case "/r4-2":
			http.Redirect(w, r, "/r4-3", http.StatusFound)
		case "/r4-3":
			http.Redirect(w, r, "/r4-4", http.StatusFound)
		case "/r4-4":
			hitR4.Add(1)
			_, _ = w.Write([]byte("<html><body>Should never be reached</body></html>"))
		case "/oversize":
			w.WriteHeader(http.StatusOK)
			chunk := strings.Repeat("a", 64*1024)
			for written := 0; written <= scrape.MaxResponseBytes+64*1024; written += len(chunk) {
				if _, err := w.Write([]byte(chunk)); err != nil {
					return
				}
			}
		case "/slow":
			select {
			case <-time.After(400 * time.Millisecond):
				_, _ = w.Write([]byte("<html><body>Too slow</body></html>"))
			case <-r.Context().Done():
			}
		case "/redir-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/redir-loopback":
			http.Redirect(w, r, "http://127.0.0.1:7810/secret", http.StatusFound)
		case "/ok":
			_, _ = w.Write([]byte("<html><title>OK</title><body><p>Readable page</p></body></html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	t.Run("3_redirects_succeed_and_4_redirects_stop", func(t *testing.T) {
		t.Parallel()
		renderer := &fakePageRenderer{
			handler: func(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{HTML: "<html><body>Fallback</body></html>"},
				}, nil
			},
		}
		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, func() domain.PageRenderer { return renderer })

		res3, err := s.ReadPages(context.Background(), []string{srv.URL + "/r3-0"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(3 redirects) err = %v", err)
		}
		if res3.Blocked || len(res3.Pages) != 1 {
			t.Fatalf("ReadPages(3 redirects) = %+v, want 1 page", res3)
		}
		if res3.Pages[0].Text != "Reached after 3 redirects" {
			t.Fatalf("3-redirect text = %q, want %q", res3.Pages[0].Text, "Reached after 3 redirects")
		}

		res4, err := s.ReadPages(context.Background(), []string{srv.URL + "/r4-0"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(4 redirects) err = %v", err)
		}
		if !res4.Blocked || len(res4.Pages) != 0 {
			t.Fatalf("ReadPages(4 redirects) = %+v, want blocked with 0 pages", res4)
		}
		if hitR4.Load() != 0 {
			t.Fatalf("4th redirect target /r4-4 was fetched %d times, want 0", hitR4.Load())
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on redirect cap, want 0", renderer.CallCount())
		}
	})

	t.Run("oversize_body_aborted_without_fallback", func(t *testing.T) {
		t.Parallel()
		renderer := &fakePageRenderer{
			handler: func(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{HTML: "<html><body>Should not run</body></html>"},
				}, nil
			},
		}
		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, func() domain.PageRenderer { return renderer })

		res, err := s.ReadPages(context.Background(), []string{srv.URL + "/oversize"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(oversize) err = %v", err)
		}
		if !res.Blocked || len(res.Pages) != 0 {
			t.Fatalf("ReadPages(oversize) = %+v, want blocked with 0 pages", res)
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on oversize response, want 0", renderer.CallCount())
		}
	})

	t.Run("slow_handler_times_out_cleanly", func(t *testing.T) {
		t.Parallel()
		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, nil, scrape.WithFetchTimeout(80*time.Millisecond))

		start := time.Now()
		res, err := s.ReadPages(context.Background(), []string{srv.URL + "/slow"}, scrape.ReadPagesOptions{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ReadPages(slow) err = %v", err)
		}
		if !res.Blocked || len(res.Pages) != 0 {
			t.Fatalf("ReadPages(slow) = %+v, want blocked with 0 pages", res)
		}
		if elapsed > 350*time.Millisecond {
			t.Fatalf("ReadPages(slow) took %v, expected clean timeout near 80ms", elapsed)
		}

		// Caller context cancellation must not invoke PageRenderer fallback.
		renderer := &fakePageRenderer{
			handler: func(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{HTML: "<html><body>Should not run</body></html>"},
				}, nil
			},
		}
		sWithRenderer := scrape.New(ng, func() domain.PageRenderer { return renderer }, scrape.WithFetchTimeout(2*time.Second))
		cancelCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if _, err := sWithRenderer.ReadPages(cancelCtx, []string{srv.URL + "/slow"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReadPages(caller canceled) err = %v, want context.DeadlineExceeded", err)
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on caller context cancellation, want 0", renderer.CallCount())
		}
	})

	t.Run("redirect_to_metadata_aborts_without_calling_renderer", func(t *testing.T) {
		t.Parallel()
		renderer := &fakePageRenderer{
			handler: func(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{HTML: "<html><body>Should never render</body></html>"},
				}, nil
			},
		}
		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, func() domain.PageRenderer { return renderer })

		res, err := s.ReadPages(context.Background(), []string{srv.URL + "/redir-metadata"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(redir-metadata) err = %v", err)
		}
		if !res.Blocked || len(res.Pages) != 0 {
			t.Fatalf("ReadPages(redir-metadata) = %+v, want blocked with 0 pages", res)
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on SSRF redirect, want 0", renderer.CallCount())
		}
	})

	t.Run("production_netguard_blocks_direct_loopback_and_redirect_to_loopback", func(t *testing.T) {
		t.Parallel()
		renderer := &fakePageRenderer{
			handler: func(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{HTML: "<html><body>Should never render</body></html>"},
				}, nil
			},
		}

		// Direct target http://127.0.0.1:7810 against production netguard.New() and default nil client.
		prodNG := netguard.New(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		prodScraper := scrape.New(prodNG, func() domain.PageRenderer { return renderer })
		defaultScraper := scrape.New(nil, func() domain.PageRenderer { return renderer })

		if _, err := prodScraper.ScrapeOnboarding(context.Background(), "http://127.0.0.1:7810", scrape.OnboardingOptions{AllowJSRenderFallback: true}); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("ScrapeOnboarding(127.0.0.1) err = %v, want domain.ErrBlockedTarget", err)
		}
		if _, err := defaultScraper.ScrapeOnboarding(context.Background(), "http://127.0.0.1:7810", scrape.OnboardingOptions{AllowJSRenderFallback: true}); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("defaultScraper.ScrapeOnboarding(127.0.0.1) err = %v, want domain.ErrBlockedTarget", err)
		}
		if _, err := prodScraper.MapLinks(context.Background(), "http://127.0.0.1:7810", 60); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("MapLinks(127.0.0.1) err = %v, want domain.ErrBlockedTarget", err)
		}
		if _, err := prodScraper.ReadPages(context.Background(), []string{"http://127.0.0.1:7810"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true}); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("ReadPages([127.0.0.1]) err = %v, want domain.ErrBlockedTarget", err)
		}
		if _, err := prodScraper.ScrapeOnboarding(context.Background(), "", scrape.OnboardingOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ScrapeOnboarding(empty) err = %v, want domain.ErrValidation", err)
		}
		if _, err := prodScraper.MapLinks(context.Background(), "://bad", 60); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("MapLinks(malformed) err = %v, want domain.ErrValidation", err)
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on blocked/invalid direct targets, want 0", renderer.CallCount())
		}

		// Redirect hop to http://127.0.0.1:7810/secret against production netguard.New().
		baseDialer := &net.Dialer{Timeout: 5 * time.Second}
		var dialedLoopback7810 atomic.Int32
		prodRedirectNG := netguard.New(
			netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
			netguard.WithResolver(&staticResolver{
				records: map[string][]netip.Addr{
					"redir-origin.example": {netip.MustParseAddr("93.184.216.34")},
				},
			}),
			netguard.WithDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
				if strings.HasPrefix(addr, "127.0.0.1:7810") {
					dialedLoopback7810.Add(1)
				}
				return baseDialer.DialContext(ctx, network, srv.Listener.Addr().String())
			}),
		)
		prodRedirectScraper := scrape.New(prodRedirectNG, func() domain.PageRenderer { return renderer })
		res, err := prodRedirectScraper.ReadPages(context.Background(), []string{"http://redir-origin.example/redir-loopback"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(redir-loopback) err = %v", err)
		}
		if !res.Blocked || len(res.Pages) != 0 {
			t.Fatalf("ReadPages(redir-loopback) = %+v, want blocked with 0 pages", res)
		}
		if dialedLoopback7810.Load() != 0 {
			t.Fatalf("dialed 127.0.0.1:7810 %d times, want 0", dialedLoopback7810.Load())
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on loopback redirect, want 0", renderer.CallCount())
		}
	})

	t.Run("read_pages_validation_mixed_ssrf_and_json_omits_root_url", func(t *testing.T) {
		t.Parallel()
		renderer := &fakePageRenderer{
			handler: func(_ context.Context, _ domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{HTML: "<html><body>Should never render</body></html>"},
				}, nil
			},
		}
		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, func() domain.PageRenderer { return renderer })

		if _, err := s.ReadPages(context.Background(), nil, scrape.ReadPagesOptions{}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ReadPages(nil) err = %v, want domain.ErrValidation", err)
		}
		if _, err := s.ReadPages(context.Background(), []string{"http://169.254.169.254/latest/meta-data/", "file:///etc/passwd"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true}); !errors.Is(err, domain.ErrBlockedTarget) {
			t.Fatalf("ReadPages(all blocked) err = %v, want domain.ErrBlockedTarget", err)
		}

		mixedRes, err := s.ReadPages(context.Background(), []string{
			"http://169.254.169.254/latest/meta-data/",
			srv.URL + "/ok",
		}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(mixed) err = %v", err)
		}
		if mixedRes.Blocked || len(mixedRes.Pages) != 1 || mixedRes.Pages[0].Text != "Readable page" {
			t.Fatalf("ReadPages(mixed) = %+v, want 1 readable page", mixedRes)
		}
		if renderer.CallCount() != 0 {
			t.Fatalf("PageRenderer called %d times on blocked entry in mixed batch, want 0", renderer.CallCount())
		}

		rawJSON, err := json.Marshal(mixedRes)
		if err != nil {
			t.Fatalf("json.Marshal(mixedRes) failed: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(rawJSON, &decoded); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if _, exists := decoded["root_url"]; exists {
			t.Fatalf("ReadPages JSON unexpectedly included root_url: %s", string(rawJSON))
		}
	})
}

func TestScraper_WAFJSFallbackAndApexToWWWRetry(t *testing.T) {
	t.Parallel()

	t.Run("waf_and_empty_shell_fallback_and_no_fallback_on_404_410", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/waf-403":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("Access denied"))
			case "/waf-429":
				w.WriteHeader(http.StatusTooManyRequests)
			case "/waf-503":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/waf-522":
				w.WriteHeader(522)
			case "/empty-shell":
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><head><title>SPA</title></head><body><div id="app"></div><script>boot()</script></body></html>`))
			case "/missing-404":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("Not found"))
			case "/gone-410":
				w.WriteHeader(http.StatusGone)
				_, _ = w.Write([]byte("Gone"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		renderer := &fakePageRenderer{
			handler: func(_ context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
				return domain.PageRenderResponse{
					Status: domain.StatusOK,
					Result: domain.PageRenderResult{
						FinalURL:   req.Payload.URL,
						StatusCode: http.StatusOK,
						HTML:       "<html><head><title>JS Title</title></head><body><p>Rendered by JS</p></body></html>",
					},
				}, nil
			},
		}

		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, func() domain.PageRenderer { return renderer })

		for _, path := range []string{"/waf-403", "/waf-429", "/waf-503", "/waf-522", "/empty-shell"} {
			res, err := s.ReadPages(context.Background(), []string{srv.URL + path}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
			if err != nil {
				t.Fatalf("ReadPages(%s) err = %v", path, err)
			}
			if res.Blocked || len(res.Pages) != 1 {
				t.Fatalf("ReadPages(%s) = %+v, want 1 JS-rendered page", path, res)
			}
			if !res.Pages[0].RenderedViaJS {
				t.Fatalf("ReadPages(%s) RenderedViaJS = false, want true", path)
			}
			if res.Pages[0].Text != "Rendered by JS" {
				t.Fatalf("ReadPages(%s) text = %q, want %q", path, res.Pages[0].Text, "Rendered by JS")
			}
		}

		beforeMissing := renderer.CallCount()
		for _, path := range []string{"/missing-404", "/gone-410"} {
			res, err := s.ReadPages(context.Background(), []string{srv.URL + path}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
			if err != nil {
				t.Fatalf("ReadPages(%s) err = %v", path, err)
			}
			if !res.Blocked || len(res.Pages) != 0 {
				t.Fatalf("ReadPages(%s) = %+v, want blocked with 0 pages", path, res)
			}
		}
		if got := renderer.CallCount(); got != beforeMissing {
			t.Fatalf("PageRenderer called %d times on 404/410, want 0", got-beforeMissing)
		}

		// When AllowJSRenderFallback is false, 403 does not call PageRenderer.
		resNoFallback, err := s.ReadPages(context.Background(), []string{srv.URL + "/waf-403"}, scrape.ReadPagesOptions{AllowJSRenderFallback: false})
		if err != nil {
			t.Fatalf("ReadPages(403, no fallback) err = %v", err)
		}
		if !resNoFallback.Blocked || len(resNoFallback.Pages) != 0 {
			t.Fatalf("ReadPages(403, no fallback) = %+v, want blocked", resNoFallback)
		}
		if got := renderer.CallCount(); got != beforeMissing {
			t.Fatalf("PageRenderer called when AllowJSRenderFallback=false")
		}

		// When PageRenderer returns StatusNotConfigured, skip cleanly.
		unconfigured := &fakePageRenderer{}
		sUnconf := scrape.New(ng, func() domain.PageRenderer { return unconfigured })
		resUnconf, err := sUnconf.ReadPages(context.Background(), []string{srv.URL + "/waf-403"}, scrape.ReadPagesOptions{AllowJSRenderFallback: true})
		if err != nil {
			t.Fatalf("ReadPages(unconfigured renderer) err = %v", err)
		}
		if !resUnconf.Blocked || len(resUnconf.Pages) != 0 {
			t.Fatalf("ReadPages(unconfigured renderer) = %+v, want blocked", resUnconf)
		}
	})

	t.Run("apex_to_www_retry", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := strings.ToLower(r.Host)
			if strings.HasPrefix(host, "www.example.com") {
				if r.URL.Path == "/sitemap.xml" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html><head><title>WWW Home</title></head><body><p>Welcome to www.example.com</p></body></html>"))
				return
			}
			// Bare apex example.com returns 503.
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		baseDialer := &net.Dialer{Timeout: 5 * time.Second}
		ng := netguard.NewTestClientAllowLoopback(
			netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
			netguard.WithResolver(&staticResolver{
				records: map[string][]netip.Addr{
					"example.com":     {netip.MustParseAddr("127.0.0.1")},
					"www.example.com": {netip.MustParseAddr("127.0.0.1")},
				},
			}),
			netguard.WithDialContext(func(ctx context.Context, network, _ string) (net.Conn, error) {
				return baseDialer.DialContext(ctx, network, srv.Listener.Addr().String())
			}),
		)

		s := scrape.New(ng, nil)
		res, err := s.ScrapeOnboarding(context.Background(), "http://example.com", scrape.OnboardingOptions{})
		if err != nil {
			t.Fatalf("ScrapeOnboarding(apex->www) err = %v", err)
		}
		if res.Blocked || len(res.Pages) != 1 {
			t.Fatalf("ScrapeOnboarding(apex->www) = %+v, want 1 page from www.example.com", res)
		}
		if res.RootURL != "http://www.example.com/" {
			t.Fatalf("RootURL = %q, want %q", res.RootURL, "http://www.example.com/")
		}
		if res.Pages[0].Title == nil || *res.Pages[0].Title != "WWW Home" {
			t.Fatalf("Title = %v, want %q", res.Pages[0].Title, "WWW Home")
		}
		if res.Pages[0].Text != "Welcome to www.example.com" {
			t.Fatalf("Text = %q, want %q", res.Pages[0].Text, "Welcome to www.example.com")
		}
	})

	t.Run("read_pages_clamps_max_pages_to_10", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprintf(w, "<html><body><p>Page %s</p></body></html>", r.URL.Path)
		}))
		defer srv.Close()

		urls := make([]string, 15)
		for i := range urls {
			urls[i] = fmt.Sprintf("%s/p-%d", srv.URL, i+1)
		}

		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, nil)

		res, err := s.ReadPages(context.Background(), urls, scrape.ReadPagesOptions{MaxPages: 25})
		if err != nil {
			t.Fatalf("ReadPages(MaxPages=25) err = %v", err)
		}
		if res.Blocked || len(res.Pages) != scrape.DefaultReadPagesMax {
			t.Fatalf("ReadPages(MaxPages=25) len(Pages) = %d, want %d", len(res.Pages), scrape.DefaultReadPagesMax)
		}
	})
}

func TestDefaultUserAgentBranding(t *testing.T) {
	t.Parallel()

	const want = "Quasarank/1.0 (+local-workbench)"
	if scrape.DefaultUserAgent != want {
		t.Fatalf("scrape.DefaultUserAgent = %q, want %q", scrape.DefaultUserAgent, want)
	}
	lowerUA := strings.ToLower(scrape.DefaultUserAgent)
	if strings.Contains(lowerUA, "open"+"seo") {
		t.Fatalf("scrape.DefaultUserAgent %q must not contain legacy upstream branding", scrape.DefaultUserAgent)
	}
	if strings.Contains(lowerUA, "openquasar") {
		t.Fatalf("scrape.DefaultUserAgent %q must not contain legacy openquasar branding", scrape.DefaultUserAgent)
	}
}

func TestMapLinks_SitemapIndexOneLevelAndSkipsGzipAndGrandchildren(t *testing.T) {
	t.Parallel()

	if scrape.MaxChildSitemaps != 3 {
		t.Fatalf("scrape.MaxChildSitemaps = %d, want 3", scrape.MaxChildSitemaps)
	}

	t.Run("expands_up_to_3_non_gz_children_and_skips_grandchildren", func(t *testing.T) {
		t.Parallel()

		var s0GzHits atomic.Int32
		var nestedHits atomic.Int32
		var grandchildIdxHits atomic.Int32
		var s4Hits atomic.Int32

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			switch r.URL.Path {
			case "/sitemap.xml":
				_, _ = fmt.Fprintf(w,
					`<?xml version="1.0" encoding="UTF-8"?>`+
						`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<sitemap><loc>%s/s0.xml.gz</loc></sitemap>`+
						`<sitemap><loc>%s/S0B.XML.GZ?v=2</loc></sitemap>`+
						`<sitemap><loc>%s/s1.xml</loc></sitemap>`+
						`<sitemap><loc>%s/s2.xml</loc></sitemap>`+
						`<sitemap><loc>%s/s3.xml</loc></sitemap>`+
						`<sitemap><loc>%s/s4.xml</loc></sitemap>`+
						`</sitemapindex>`,
					srv.URL, srv.URL, srv.URL, srv.URL, srv.URL, srv.URL,
				)
			case "/s0.xml.gz", "/S0B.XML.GZ":
				s0GzHits.Add(1)
				http.NotFound(w, r)
			case "/s1.xml":
				_, _ = fmt.Fprintf(w,
					`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<url><loc>%s/p1</loc></url>`+
						`<url><loc>%s/nested.xml</loc></url>`+
						`</urlset>`,
					srv.URL, srv.URL,
				)
			case "/s2.xml":
				_, _ = fmt.Fprintf(w,
					`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<url><loc>%s/p2</loc></url>`+
						`</urlset>`,
					srv.URL,
				)
			case "/s3.xml":
				_, _ = fmt.Fprintf(w,
					`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<sitemap><loc>%s/grandchild-idx.xml</loc></sitemap>`+
						`</sitemapindex>`,
					srv.URL,
				)
			case "/s4.xml":
				s4Hits.Add(1)
				_, _ = fmt.Fprintf(w,
					`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<url><loc>%s/p4</loc></url>`+
						`</urlset>`,
					srv.URL,
				)
			case "/nested.xml":
				nestedHits.Add(1)
				_, _ = fmt.Fprintf(w, `<urlset><url><loc>%s/from-nested</loc></url></urlset>`, srv.URL)
			case "/grandchild-idx.xml":
				grandchildIdxHits.Add(1)
				_, _ = fmt.Fprintf(w, `<urlset><url><loc>%s/from-grandchild</loc></url></urlset>`, srv.URL)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, nil)

		res, err := s.MapLinks(context.Background(), srv.URL, scrape.DefaultMapLinksMax)
		if err != nil {
			t.Fatalf("MapLinks failed: %v", err)
		}
		if res.Blocked {
			t.Fatalf("MapLinks blocked = true, want false")
		}

		wantURLs := []string{srv.URL + "/", srv.URL + "/p1", srv.URL + "/p2"}
		if len(res.URLs) != len(wantURLs) {
			t.Fatalf("MapLinks URLs = %v, want %v", res.URLs, wantURLs)
		}
		for i, want := range wantURLs {
			if res.URLs[i] != want {
				t.Fatalf("MapLinks URLs[%d] = %q, want %q (all=%v)", i, res.URLs[i], want, res.URLs)
			}
		}
		if got := s0GzHits.Load(); got != 0 {
			t.Fatalf(".xml.gz child sitemap fetched %d times, want 0", got)
		}
		if got := nestedHits.Load(); got != 0 {
			t.Fatalf("/nested.xml fetched %d times, want 0", got)
		}
		if got := grandchildIdxHits.Load(); got != 0 {
			t.Fatalf("/grandchild-idx.xml fetched %d times, want 0", got)
		}
		if got := s4Hits.Load(); got != 0 {
			t.Fatalf("/s4.xml (4th child beyond MaxChildSitemaps=3) fetched %d times, want 0", got)
		}
	})

	t.Run("returns_root_p1_p2_p3_when_all_3_children_yield_pages", func(t *testing.T) {
		t.Parallel()

		var s0GzHits, nestedHits, s4Hits atomic.Int32
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			switch r.URL.Path {
			case "/sitemap.xml":
				_, _ = fmt.Fprintf(w,
					`<?xml version="1.0" encoding="UTF-8"?>`+
						`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<sitemap><loc>%s/s0.xml.gz</loc></sitemap>`+
						`<sitemap><loc>%s/s1.xml</loc></sitemap>`+
						`<sitemap><loc>%s/s2.xml</loc></sitemap>`+
						`<sitemap><loc>%s/s3.xml</loc></sitemap>`+
						`<sitemap><loc>%s/s4.xml</loc></sitemap>`+
						`</sitemapindex>`,
					srv.URL, srv.URL, srv.URL, srv.URL, srv.URL,
				)
			case "/s0.xml.gz":
				s0GzHits.Add(1)
				http.NotFound(w, r)
			case "/s1.xml":
				_, _ = fmt.Fprintf(w,
					`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`+
						`<url><loc>%s/p1</loc></url>`+
						`<url><loc>%s/nested.xml</loc></url>`+
						`</urlset>`,
					srv.URL, srv.URL,
				)
			case "/s2.xml":
				_, _ = fmt.Fprintf(w, `<urlset><url><loc>%s/p2</loc></url></urlset>`, srv.URL)
			case "/s3.xml":
				_, _ = fmt.Fprintf(w, `<urlset><url><loc>%s/p3</loc></url></urlset>`, srv.URL)
			case "/s4.xml":
				s4Hits.Add(1)
				_, _ = fmt.Fprintf(w, `<urlset><url><loc>%s/p4</loc></url></urlset>`, srv.URL)
			case "/nested.xml":
				nestedHits.Add(1)
				_, _ = fmt.Fprintf(w, `<urlset><url><loc>%s/should-not-appear</loc></url></urlset>`, srv.URL)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, nil)

		res, err := s.MapLinks(context.Background(), srv.URL, scrape.DefaultMapLinksMax)
		if err != nil {
			t.Fatalf("MapLinks failed: %v", err)
		}
		wantURLs := []string{srv.URL + "/", srv.URL + "/p1", srv.URL + "/p2", srv.URL + "/p3"}
		if len(res.URLs) != len(wantURLs) {
			t.Fatalf("MapLinks URLs = %v, want %v", res.URLs, wantURLs)
		}
		for i, want := range wantURLs {
			if res.URLs[i] != want {
				t.Fatalf("MapLinks URLs[%d] = %q, want %q", i, res.URLs[i], want)
			}
		}
		if s0GzHits.Load() != 0 || nestedHits.Load() != 0 || s4Hits.Load() != 0 {
			t.Fatalf("unexpected fetches: s0.xml.gz=%d nested.xml=%d s4.xml=%d", s0GzHits.Load(), nestedHits.Load(), s4Hits.Load())
		}
	})
}

func TestScrapeOnboarding_HomepageLinkFallbackWithoutDoubleFetch(t *testing.T) {
	t.Parallel()

	t.Run("onboarding_fetches_root_once_and_filters_non_document_links", func(t *testing.T) {
		t.Parallel()

		var rootHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/sitemap.xml":
				http.NotFound(w, r)
			case "/":
				rootHits.Add(1)
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<html><head><title>Home</title></head><body>` +
					`<a href="/pricing">Pricing</a>` +
					`<a href="/pricing#annual">Pricing Annual</a>` +
					`<a href="/docs">Docs</a>` +
					`<a href="mailto:hi@x.test">Email</a>` +
					`<a href="tel:+15551234">Call</a>` +
					`<a href="javascript:void(0)">JS</a>` +
					`<a href="data:text/html,hi">Data</a>` +
					`<a href="#top">Top</a>` +
					`<a href="/logo.png">Logo</a>` +
					`<a href="/photo.JPEG?v=1">Photo</a>` +
					`<a href="/app.mjs">Module</a>` +
					`<a href="/font.woff2">Font</a>` +
					`<a href="/guide.pdf">PDF</a>` +
					`<a href="https://other.test/x">External</a>` +
					`<p>Homepage body copy.</p></body></html>`))
			case "/pricing":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<html><head><title>Pricing</title></head><body><p>Transparent plans.</p></body></html>`))
			case "/docs":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<html><head><title>Docs</title></head><body><p>Developer documentation.</p></body></html>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, nil)

		res, err := s.ScrapeOnboarding(context.Background(), srv.URL, scrape.OnboardingOptions{MaxPages: 5})
		if err != nil {
			t.Fatalf("ScrapeOnboarding failed: %v", err)
		}
		if res.Blocked {
			t.Fatalf("ScrapeOnboarding blocked = true, want false")
		}
		if got := rootHits.Load(); got != 1 {
			t.Fatalf("GET / hit count = %d, want 1 (must never double-fetch homepage)", got)
		}

		wantPages := []string{srv.URL + "/", srv.URL + "/pricing", srv.URL + "/docs"}
		if len(res.Pages) != len(wantPages) {
			t.Fatalf("len(res.Pages) = %d, want %d; pages=%+v", len(res.Pages), len(wantPages), res.Pages)
		}
		for i, want := range wantPages {
			if res.Pages[i].URL != want {
				t.Fatalf("res.Pages[%d].URL = %q, want %q", i, res.Pages[i].URL, want)
			}
		}
	})

	t.Run("map_links_fallback_supports_www_twin_and_rejects_all_asset_extensions", func(t *testing.T) {
		t.Parallel()

		assetExts := []string{
			".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".svg", ".ico",
			".css", ".js", ".mjs", ".json", ".xml", ".txt",
			".pdf", ".zip", ".gz", ".mp4", ".mp3",
			".woff", ".woff2", ".ttf",
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sitemap.xml" {
				http.NotFound(w, r)
				return
			}
			var sb strings.Builder
			sb.WriteString(`<html><body>`)
			sb.WriteString(`<a href="http://www.example.com/features">Features</a>`)
			sb.WriteString(`<a href="/about">About</a>`)
			sb.WriteString(`<a href="http://sub.example.com/nope">Sub</a>`)
			for i, ext := range assetExts {
				sb.WriteString(fmt.Sprintf(`<a href="/asset-%d%s">Asset %d</a>`, i, ext, i))
			}
			sb.WriteString(`</body></html>`)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(sb.String()))
		}))
		defer srv.Close()

		baseDialer := &net.Dialer{Timeout: 5 * time.Second}
		ng := netguard.NewTestClientAllowLoopback(
			netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
			netguard.WithResolver(&staticResolver{
				records: map[string][]netip.Addr{
					"example.com":     {netip.MustParseAddr("127.0.0.1")},
					"www.example.com": {netip.MustParseAddr("127.0.0.1")},
				},
			}),
			netguard.WithDialContext(func(ctx context.Context, network, _ string) (net.Conn, error) {
				return baseDialer.DialContext(ctx, network, srv.Listener.Addr().String())
			}),
		)
		s := scrape.New(ng, nil)

		res, err := s.MapLinks(context.Background(), "http://example.com", 10)
		if err != nil {
			t.Fatalf("MapLinks failed: %v", err)
		}
		want := []string{
			"http://example.com/",
			"http://www.example.com/features",
			"http://example.com/about",
		}
		if len(res.URLs) != len(want) {
			t.Fatalf("MapLinks URLs = %v, want %v", res.URLs, want)
		}
		for i, u := range want {
			if res.URLs[i] != u {
				t.Fatalf("MapLinks URLs[%d] = %q, want %q", i, res.URLs[i], u)
			}
		}
	})

	t.Run("preserves_single_unescaped_html_entities_in_anchor_href", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sitemap.xml" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>` +
				`<a href="/search?a=1&amp;b=2">Normal Amp</a>` +
				`<a href="/search?a=1&amp;amp;b=2">Literal Amp Entity</a>` +
				`<a href="/p?q=&amp;lt;x&amp;gt;">Literal Lt Gt</a>` +
				`</body></html>`))
		}))
		defer srv.Close()

		ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
		s := scrape.New(ng, nil)

		res, err := s.MapLinks(context.Background(), srv.URL, 10)
		if err != nil {
			t.Fatalf("MapLinks failed: %v", err)
		}
		want := []string{
			srv.URL + "/",
			srv.URL + "/search?a=1&b=2",
			srv.URL + "/search?a=1&amp;b=2",
			srv.URL + "/p?q=&lt;x&gt;",
		}
		if len(res.URLs) != len(want) {
			t.Fatalf("MapLinks URLs = %v, want %v", res.URLs, want)
		}
		for i, u := range want {
			if res.URLs[i] != u {
				t.Fatalf("MapLinks URLs[%d] = %q, want %q", i, res.URLs[i], u)
			}
		}
	})

	t.Run("homepage_redirect_to_alternate_origin_on_www_twin_discovers_relative_links_and_blocks_third_party_redirect", func(t *testing.T) {
		t.Parallel()

		var targetRootHits atomic.Int32
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			switch r.URL.Path {
			case "/":
				targetRootHits.Add(1)
				_, _ = w.Write([]byte(`<html><head><title>WWW Home</title></head><body>` +
					`<a href="/">Home</a>` +
					`<a href="/pricing">Pricing</a>` +
					`<a href="/docs">Docs</a>` +
					`<a href="http://other.test/leak">External</a>` +
					`<p>Redirected homepage copy.</p></body></html>`))
			case "/pricing":
				_, _ = w.Write([]byte(`<html><head><title>Pricing</title></head><body><p>Redirected pricing.</p></body></html>`))
			case "/docs":
				_, _ = w.Write([]byte(`<html><head><title>Docs</title></head><body><p>Redirected docs.</p></body></html>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer targetSrv.Close()

		targetPort := targetSrv.Listener.Addr().(*net.TCPAddr).Port
		redirectTargetOrigin := fmt.Sprintf("http://www.example.com:%d", targetPort)

		var apexRootHits atomic.Int32
		apexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sitemap.xml" {
				http.NotFound(w, r)
				return
			}
			apexRootHits.Add(1)
			http.Redirect(w, r, redirectTargetOrigin+"/", http.StatusMovedPermanently)
		}))
		defer apexSrv.Close()

		apexPort := apexSrv.Listener.Addr().(*net.TCPAddr).Port
		apexURL := fmt.Sprintf("http://example.com:%d", apexPort)

		baseDialer := &net.Dialer{Timeout: 5 * time.Second}
		ng := netguard.NewTestClientAllowLoopback(
			netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
			netguard.WithResolver(&staticResolver{
				records: map[string][]netip.Addr{
					"example.com":     {netip.MustParseAddr("127.0.0.1")},
					"www.example.com": {netip.MustParseAddr("127.0.0.1")},
					"other.test":      {netip.MustParseAddr("127.0.0.1")},
				},
			}),
			netguard.WithDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
				return baseDialer.DialContext(ctx, network, addr)
			}),
		)
		s := scrape.New(ng, nil)

		res, err := s.ScrapeOnboarding(context.Background(), apexURL, scrape.OnboardingOptions{MaxPages: 5})
		if err != nil {
			t.Fatalf("ScrapeOnboarding failed: %v", err)
		}
		if res.Blocked {
			t.Fatalf("ScrapeOnboarding blocked = true, want false")
		}
		if got := apexRootHits.Load(); got != 1 {
			t.Fatalf("apex root hits = %d, want 1", got)
		}
		if got := targetRootHits.Load(); got != 1 {
			t.Fatalf("redirected target root hits = %d, want 1", got)
		}
		wantPages := []string{
			redirectTargetOrigin + "/",
			redirectTargetOrigin + "/pricing",
			redirectTargetOrigin + "/docs",
		}
		if len(res.Pages) != len(wantPages) {
			t.Fatalf("len(res.Pages) = %d, want %d; discovered=%v pages=%+v", len(res.Pages), len(wantPages), res.DiscoveredURLs, res.Pages)
		}
		for i, want := range wantPages {
			if res.Pages[i].URL != want {
				t.Fatalf("res.Pages[%d].URL = %q, want %q", i, res.Pages[i].URL, want)
			}
		}

		// Cross-domain redirect must NOT harvest relative links from the unrelated host.
		thirdPartyOrigin := fmt.Sprintf("http://other.test:%d", targetPort)
		crossRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sitemap.xml" {
				http.NotFound(w, r)
				return
			}
			http.Redirect(w, r, thirdPartyOrigin+"/", http.StatusFound)
		}))
		defer crossRedirSrv.Close()

		crossPort := crossRedirSrv.Listener.Addr().(*net.TCPAddr).Port
		crossRes, err := s.MapLinks(context.Background(), fmt.Sprintf("http://example.com:%d", crossPort), 5)
		if err != nil {
			t.Fatalf("MapLinks(cross-domain redirect) failed: %v", err)
		}
		if len(crossRes.URLs) != 1 || crossRes.URLs[0] != fmt.Sprintf("http://example.com:%d/", crossPort) {
			t.Fatalf("MapLinks(cross-domain redirect) leaked links: %v", crossRes.URLs)
		}
	})
}

func TestExtractHTML_InlineTagSpaces_BoilerplateDemotion_AndWordBoundaryTruncation(t *testing.T) {
	t.Parallel()

	if scrape.MinPrimaryBodyRunes != 200 {
		t.Fatalf("scrape.MinPrimaryBodyRunes = %d, want 200", scrape.MinPrimaryBodyRunes)
	}

	longPrimaryBody := strings.Repeat("Search engine optimization architecture delivers clean indexable content. ", 4)
	if utf8.RuneCountInString(longPrimaryBody) < scrape.MinPrimaryBodyRunes+20 {
		t.Fatalf("test fixture bug: longPrimaryBody runes = %d, want >= %d", utf8.RuneCountInString(longPrimaryBody), scrape.MinPrimaryBodyRunes+20)
	}

	// 4,050+ runes of multi-word prose so the 4,000-rune cut lands mid-word ("architecture" spans index 4000).
	proseWord := "architecture "                                      // 13 runes
	multiWordProse := strings.Repeat(proseWord, 315)                  // 4,095 runes
	danglingCommaProse := strings.Repeat("alpha, ", 572) + "tailword" // "alpha, " is 7 runes; 571*7=3997 -> r[3995]=',' r[3996]=' ' r[3997..4001]="alpha"
	unbrokenRun := strings.Repeat("a", 4050)
	cjkWithBoundary := strings.Repeat("测", 3980) + "。后面是不完整的长句子内容测试截断逻辑" + strings.Repeat("字", 40)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/inline":
			_, _ = w.Write([]byte(`<html><body><span>Fast</span><span>SEO</span><a href='/a'>Pricing</a><a href='/b'>Docs</a></body></html>`))
		case "/boilerplate-demoted":
			_, _ = fmt.Fprintf(w, `<html><body><nav>Mega Menu Noise</nav><main><p>%s</p></main><footer>Legal Noise</footer></body></html>`, longPrimaryBody)
		case "/boilerplate-retained":
			_, _ = w.Write([]byte(`<html><body><header><nav>Only Short Copy Here</nav></header><main>Tiny</main></body></html>`))
		case "/prose-truncate":
			_, _ = fmt.Fprintf(w, `<html><body><p>%s</p></body></html>`, multiWordProse)
		case "/comma-truncate":
			_, _ = fmt.Fprintf(w, `<html><body><p>%s</p></body></html>`, danglingCommaProse)
		case "/unbroken-truncate":
			_, _ = fmt.Fprintf(w, `<html><body><p>%s</p></body></html>`, unbrokenRun)
		case "/cjk-truncate":
			_, _ = fmt.Fprintf(w, `<html><body><p>%s</p></body></html>`, cjkWithBoundary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ng := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(scrape.MaxResponseBytes))
	s := scrape.New(ng, nil)

	readOne := func(t *testing.T, path string) string {
		t.Helper()
		res, err := s.ReadPages(context.Background(), []string{srv.URL + path}, scrape.ReadPagesOptions{MaxPages: 1})
		if err != nil {
			t.Fatalf("ReadPages(%s) err = %v", path, err)
		}
		if res.Blocked || len(res.Pages) != 1 {
			t.Fatalf("ReadPages(%s) = %+v, want 1 page", path, res)
		}
		return res.Pages[0].Text
	}

	t.Run("inline_tag_boundaries_inject_spaces", func(t *testing.T) {
		got := readOne(t, "/inline")
		want := "Fast SEO Pricing Docs"
		if got != want {
			t.Fatalf("inline text = %q, want %q", got, want)
		}
	})

	t.Run("boilerplate_demoted_when_primary_ge_200_runes", func(t *testing.T) {
		got := readOne(t, "/boilerplate-demoted")
		if strings.Contains(got, "Mega Menu Noise") {
			t.Fatalf("boilerplate <nav> leaked into text: %q", got)
		}
		if strings.Contains(got, "Legal Noise") {
			t.Fatalf("boilerplate <footer> leaked into text: %q", got)
		}
		if !strings.Contains(got, "Search engine optimization architecture") {
			t.Fatalf("primary body missing from text: %q", got)
		}
	})

	t.Run("boilerplate_retained_when_primary_lt_200_runes", func(t *testing.T) {
		got := readOne(t, "/boilerplate-retained")
		if !strings.Contains(got, "Only Short Copy Here") || !strings.Contains(got, "Tiny") {
			t.Fatalf("short primary page text = %q, want both 'Only Short Copy Here' and 'Tiny'", got)
		}
	})

	t.Run("word_boundary_truncation_for_prose_unbroken_and_cjk", func(t *testing.T) {
		prose := readOne(t, "/prose-truncate")
		proseRunes := utf8.RuneCountInString(prose)
		if proseRunes > scrape.PerPageCharLimit {
			t.Fatalf("prose rune count = %d, exceeds %d", proseRunes, scrape.PerPageCharLimit)
		}
		if strings.HasSuffix(prose, " ") {
			t.Fatalf("prose ended with trailing space")
		}
		if !strings.HasSuffix(prose, "architecture") {
			tail := prose
			if len(tail) > 30 {
				tail = tail[len(tail)-30:]
			}
			t.Fatalf("prose cut mid-word, tail = %q, want clean 'architecture' ending", tail)
		}

		comma := readOne(t, "/comma-truncate")
		if gotRunes := utf8.RuneCountInString(comma); gotRunes > scrape.PerPageCharLimit {
			t.Fatalf("comma rune count = %d, exceeds %d", gotRunes, scrape.PerPageCharLimit)
		}
		if strings.HasSuffix(comma, ",") || strings.HasSuffix(comma, " ") {
			t.Fatalf("comma text left trailing comma or space: tail = %q", comma[max(0, len(comma)-20):])
		}
		if !strings.HasSuffix(comma, "alpha") {
			t.Fatalf("comma text did not trim cleanly to 'alpha', tail = %q", comma[max(0, len(comma)-20):])
		}

		unbroken := readOne(t, "/unbroken-truncate")
		if gotRunes := utf8.RuneCountInString(unbroken); gotRunes != scrape.PerPageCharLimit {
			t.Fatalf("unbroken rune count = %d, want exact %d", gotRunes, scrape.PerPageCharLimit)
		}
		if unbroken != strings.Repeat("a", scrape.PerPageCharLimit) {
			t.Fatalf("unbroken text corrupted")
		}

		cjk := readOne(t, "/cjk-truncate")
		if gotRunes := utf8.RuneCountInString(cjk); gotRunes > scrape.PerPageCharLimit {
			t.Fatalf("cjk rune count = %d, exceeds %d", gotRunes, scrape.PerPageCharLimit)
		}
		if !strings.HasSuffix(cjk, "。") {
			runes := []rune(cjk)
			tail := string(runes[max(0, len(runes)-20):])
			t.Fatalf("cjk text did not cut on CJK sentence boundary '。', tail = %q", tail)
		}
	})
}

func TestScraper_LoopbackOnlyClientSkipsRedirectsOffLoopbackWithoutDialing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/about":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>About Acme</title></head><body><p>Founded to automate SEO workflows.</p></body></html>`))
		case "/leak":
			http.Redirect(w, r, "http://93.184.216.34/", http.StatusFound)
		case "/leak-name":
			http.Redirect(w, r, "https://example.com/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	var dialed []string
	rec := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	s := scrape.New(netguard.NewLoopbackOnly(netguard.WithDialContext(rec)), nil)

	res, err := s.ReadPages(context.Background(),
		[]string{srv.URL + "/about", srv.URL + "/leak", srv.URL + "/leak-name"},
		scrape.ReadPagesOptions{MaxPages: 3})
	if err != nil {
		t.Fatalf("ReadPages err = %v", err)
	}
	if len(res.Pages) != 1 || res.Pages[0].URL != srv.URL+"/about" {
		t.Fatalf("ReadPages pages = %+v, want only /about", res.Pages)
	}
	mu.Lock()
	before := len(dialed)
	for _, addr := range dialed {
		host, _, splitErr := net.SplitHostPort(addr)
		if splitErr != nil || host != "127.0.0.1" {
			t.Fatalf("dialed %q, want only 127.0.0.1", addr)
		}
	}
	mu.Unlock()

	res, err = s.ReadPages(context.Background(),
		[]string{"http://93.184.216.34/", "https://example.com/"}, scrape.ReadPagesOptions{MaxPages: 2})
	if !errors.Is(err, domain.ErrBlockedTarget) || !res.Blocked {
		t.Fatalf("public ReadPages err=%v blocked=%v, want ErrBlockedTarget and blocked", err, res.Blocked)
	}
	if !strings.Contains(err.Error(), "loopback_only") {
		t.Fatalf("public ReadPages err = %q, want it to name loopback_only", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != before {
		t.Fatalf("public targets triggered dials: %v", dialed[before:])
	}
}
