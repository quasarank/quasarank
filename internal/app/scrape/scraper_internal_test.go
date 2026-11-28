package scrape

import (
	"net/url"
	"testing"
)

func TestExtractHomepageLinks_HTTPToHTTPSRedirectAndWWWTwin(t *testing.T) {
	t.Parallel()

	rootHTTP, err := url.Parse("http://example.com/")
	if err != nil {
		t.Fatalf("url.Parse(rootHTTP): %v", err)
	}
	httpsSameHost, err := url.Parse("https://example.com/")
	if err != nil {
		t.Fatalf("url.Parse(httpsSameHost): %v", err)
	}
	httpsWWWTwin, err := url.Parse("https://www.example.com/en/")
	if err != nil {
		t.Fatalf("url.Parse(httpsWWWTwin): %v", err)
	}
	thirdPartyHTTPS, err := url.Parse("https://other.test/")
	if err != nil {
		t.Fatalf("url.Parse(thirdPartyHTTPS): %v", err)
	}

	body := `<html><body>` +
		`<a href="/pricing">Pricing</a>` +
		`<a href="docs">Docs</a>` +
		`<a href="https://www.example.com/blog">Blog</a>` +
		`<a href="https://example.com/about">About</a>` +
		`<a href="https://other.test/external">External</a>` +
		`<a href="https://sub.example.com/sub">Subdomain</a>` +
		`</body></html>`

	t.Run("http_root_redirected_to_https_same_host", func(t *testing.T) {
		t.Parallel()
		got := extractHomepageLinks(body, httpsSameHost, rootHTTP)
		want := []string{
			"https://example.com/pricing",
			"https://example.com/docs",
			"https://www.example.com/blog",
			"https://example.com/about",
		}
		if len(got) != len(want) {
			t.Fatalf("extractHomepageLinks(http->https) = %v, want %v", got, want)
		}
		for i, u := range want {
			if got[i] != u {
				t.Fatalf("extractHomepageLinks[%d] = %q, want %q", i, got[i], u)
			}
		}
	})

	t.Run("http_root_redirected_to_https_www_twin", func(t *testing.T) {
		t.Parallel()
		got := extractHomepageLinks(body, httpsWWWTwin, rootHTTP)
		want := []string{
			"https://www.example.com/pricing",
			"https://www.example.com/en/docs",
			"https://www.example.com/blog",
			"https://example.com/about",
		}
		if len(got) != len(want) {
			t.Fatalf("extractHomepageLinks(http->https www) = %v, want %v", got, want)
		}
		for i, u := range want {
			if got[i] != u {
				t.Fatalf("extractHomepageLinks[%d] = %q, want %q", i, got[i], u)
			}
		}
	})

	t.Run("http_root_redirected_to_third_party_rejects_relative_links", func(t *testing.T) {
		t.Parallel()
		got := extractHomepageLinks(`<a href="/pricing">Pricing</a><a href="https://other.test/a">A</a>`, thirdPartyHTTPS, rootHTTP)
		if len(got) != 0 {
			t.Fatalf("extractHomepageLinks(third-party redirect) = %v, want empty", got)
		}
	})
}
