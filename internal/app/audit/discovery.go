package audit

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// MaxRobotsTxtBytes caps /robots.txt body reads per RFC 9309 (500 KiB).
	MaxRobotsTxtBytes = 500 * 1024
	// MaxSitemapDepth caps recursive <sitemapindex> nesting depth.
	MaxSitemapDepth = 3
	// MaxSitemapDocs caps total sitemap XML documents fetched during Phase 1.
	MaxSitemapDocs = 300
	// SitemapConcurrency bounds concurrent sitemap document fetches.
	SitemapConcurrency = 5
	// SitemapFetchTimeout bounds each sitemap fetch attempt.
	SitemapFetchTimeout = 15 * time.Second
	// SitemapRetries bounds retries per sitemap document on timeout or 429.
	SitemapRetries = 1
	// MaxSitemapBytes is the hard per-sitemap document size cap (10 MiB).
	MaxSitemapBytes = 10 * 1024 * 1024
	// MaxDiscoveryRedirectHops bounds manual redirect hops for robots.txt and sitemaps.
	MaxDiscoveryRedirectHops = 5
	// RobotsFetchTimeout bounds overall /robots.txt fetch including redirects.
	RobotsFetchTimeout = 10 * time.Second

	maxDiscoveredURLsMultiplier = 20
	maxDiscoveredURLsFloor      = 500
	maxDiscoveredURLsCap        = 50_000
)

type robotsRule struct {
	pattern string
	allow   bool
}

type robotsGroup struct {
	agents []string
	rules  []robotsRule
}

// RobotsResult holds parsed RFC 9309 robots.txt rules for Quasarank-Audit
// combined with audit-level excludePaths patterns and discovered Sitemap URLs.
type RobotsResult struct {
	origin       string
	rules        []robotsRule
	excludePaths []string
	SitemapURLs  []string
}

// IsAllowed reports whether rawURL is allowed by both excludePaths and the
// matched RFC 9309 robots.txt user-agent group (longest pattern wins; Allow wins ties).
func (r *RobotsResult) IsAllowed(rawURL string) bool {
	if r == nil {
		return true
	}
	if _, excluded := FindExcludingPath(r.excludePaths, rawURL); excluded {
		return false
	}
	if len(r.rules) == 0 {
		return true
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return true
	}
	target := parsed.Path
	if target == "" {
		target = "/"
	}
	if parsed.RawQuery != "" {
		target += "?" + parsed.RawQuery
	}

	bestLen := -1
	bestAllow := true
	for _, rule := range r.rules {
		if matchesExcludePattern(rule.pattern, target) {
			patLen := len(rule.pattern)
			if patLen > bestLen || (patLen == bestLen && rule.allow) {
				bestLen = patLen
				bestAllow = rule.allow
			}
		}
	}
	if bestLen >= 0 {
		return bestAllow
	}
	return true
}

// ParseRobotsTxt parses robots.txt deterministically per RFC 9309:
//   - extracts Sitemap: directives across the entire file;
//   - selects the most specific User-Agent group matching Quasarank-Audit over *;
//   - folds excludePaths into IsAllowed.
func ParseRobotsTxt(origin string, text *string, excludePaths []string) *RobotsResult {
	res := &RobotsResult{
		origin:       origin,
		excludePaths: append([]string(nil), excludePaths...),
		SitemapURLs:  make([]string, 0),
	}
	if text == nil || *text == "" {
		return res
	}

	content := strings.TrimPrefix(*text, "\uFEFF")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")

	var (
		groups       []robotsGroup
		currentIdx   = -1
		inRules      = false
		seenSitemaps = make(map[string]struct{})
	)

	for _, rawLine := range strings.Split(content, "\n") {
		line, _, _ := strings.Cut(rawLine, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		field = strings.ToLower(strings.TrimSpace(field))
		value = strings.TrimSpace(value)

		switch field {
		case "sitemap":
			if value != "" {
				if _, dup := seenSitemaps[value]; !dup {
					seenSitemaps[value] = struct{}{}
					res.SitemapURLs = append(res.SitemapURLs, value)
				}
			}
		case "user-agent":
			if value == "" {
				continue
			}
			agent := normalizeRobotsAgentToken(value)
			if agent == "" {
				continue
			}
			if currentIdx < 0 || inRules {
				groups = append(groups, robotsGroup{agents: []string{agent}})
				currentIdx = len(groups) - 1
				inRules = false
			} else {
				groups[currentIdx].agents = append(groups[currentIdx].agents, agent)
			}
		case "allow", "disallow":
			if currentIdx < 0 {
				continue
			}
			inRules = true
			if value == "" {
				// Empty Disallow or Allow matches nothing per RFC 9309.
				continue
			}
			pat := value
			if pat[0] != '/' && pat[0] != '*' {
				pat = "/" + pat
			}
			groups[currentIdx].rules = append(groups[currentIdx].rules, robotsRule{
				pattern: pat,
				allow:   field == "allow",
			})
		}
	}

	productToken := normalizeRobotsAgentToken(domain.AuditUserAgent)
	bestSpecificity := 0
	var matchedSpecific []robotsRule
	var matchedWildcard []robotsRule

	for _, grp := range groups {
		grpBest := 0
		hasWildcard := false
		for _, ag := range grp.agents {
			if ag == "*" {
				hasWildcard = true
				continue
			}
			if strings.HasPrefix(productToken, ag) && len(ag) > grpBest {
				grpBest = len(ag)
			}
		}
		if grpBest > 0 {
			if grpBest > bestSpecificity {
				bestSpecificity = grpBest
				matchedSpecific = append([]robotsRule(nil), grp.rules...)
			} else if grpBest == bestSpecificity {
				matchedSpecific = append(matchedSpecific, grp.rules...)
			}
		} else if hasWildcard {
			matchedWildcard = append(matchedWildcard, grp.rules...)
		}
	}

	if bestSpecificity > 0 {
		res.rules = matchedSpecific
	} else {
		res.rules = matchedWildcard
	}
	return res
}

func normalizeRobotsAgentToken(raw string) string {
	token := strings.ToLower(strings.TrimSpace(raw))
	if token == "*" {
		return "*"
	}
	if idx := strings.IndexAny(token, "/ \t"); idx >= 0 {
		token = token[:idx]
	}
	return strings.TrimSpace(token)
}

// DiscoveryInput configures Phase 1 robots.txt and recursive sitemap discovery.
type DiscoveryInput struct {
	Origin        string
	MaxPages      int
	Client        *netguard.Client
	AllowLoopback bool
	Credential    *domain.ResolvedCrawlerCredential
	Signer        domain.RequestSigner
	ThrottleOpts  []ThrottleOption
}

// DiscoveryResult carries the verbatim robots.txt body (nil if unreachable/non-2xx)
// and deduplicated same-origin URLs discovered across sitemaps.
type DiscoveryResult struct {
	RobotsTxt *string
	URLs      []string
}

type sitemapQueueItem struct {
	url   string
	depth int
}

type sitemapFetchOutcome struct {
	nestedSitemaps []string
	pageURLs       []string
}

// DiscoverURLs fetches /robots.txt and recursively expands same-origin sitemaps
// within Spec §4.3 bounds (depth <= 3, <= 300 docs, <= 10 MiB/doc, concurrency 5).
func DiscoverURLs(ctx context.Context, in DiscoveryInput) (DiscoveryResult, error) {
	client := in.Client
	if client == nil {
		client = netguard.New()
	}
	waitForRateLimit := NewDiscoveryRateLimitWait(in.ThrottleOpts...)

	robotsTxt := fetchRobotsTxtText(ctx, client, in.Origin, in.AllowLoopback, in.Credential, in.Signer, waitForRateLimit)
	if err := ctx.Err(); err != nil {
		return DiscoveryResult{}, err
	}

	robots := ParseRobotsTxt(in.Origin, robotsTxt, nil)

	maxPages := in.MaxPages
	if maxPages <= 0 {
		maxPages = domain.DefaultAuditPages
	}
	maxDiscovered := maxPages * maxDiscoveredURLsMultiplier
	if maxDiscovered < maxDiscoveredURLsFloor {
		maxDiscovered = maxDiscoveredURLsFloor
	}
	if maxDiscovered > maxDiscoveredURLsCap {
		maxDiscovered = maxDiscoveredURLsCap
	}

	rawSources := make([]string, 0, len(robots.SitemapURLs)+1)
	rawSources = append(rawSources, robots.SitemapURLs...)
	rawSources = append(rawSources, in.Origin+"/sitemap.xml")

	queue := make([]sitemapQueueItem, 0, len(rawSources))
	queuedSet := make(map[string]struct{}, len(rawSources))
	for _, src := range rawSources {
		norm, ok := NormalizeURL(src, in.Origin, false)
		if !ok || !IsSameOrigin(norm, in.Origin) || !IsCrawlableURL(norm, in.AllowLoopback) {
			continue
		}
		if _, dup := queuedSet[norm]; dup {
			continue
		}
		queuedSet[norm] = struct{}{}
		queue = append(queue, sitemapQueueItem{url: norm, depth: MaxSitemapDepth})
	}

	seenDocs := make(map[string]struct{})
	allURLs := make([]string, 0)
	seenPageURLs := make(map[string]struct{})
	fetchedDocs := 0

	for len(queue) > 0 && len(allURLs) < maxDiscovered && fetchedDocs < MaxSitemapDocs {
		if err := ctx.Err(); err != nil {
			return DiscoveryResult{}, err
		}

		batch := make([]sitemapQueueItem, 0, SitemapConcurrency)
		for len(queue) > 0 && len(batch) < SitemapConcurrency && fetchedDocs+len(batch) < MaxSitemapDocs {
			item := queue[0]
			queue = queue[1:]
			if item.depth <= 0 {
				continue
			}
			norm, ok := NormalizeURL(item.url, "", false)
			if !ok || !IsSameOrigin(norm, in.Origin) || !IsCrawlableURL(norm, in.AllowLoopback) {
				continue
			}
			if _, seen := seenDocs[norm]; seen {
				continue
			}
			seenDocs[norm] = struct{}{}
			item.url = norm
			batch = append(batch, item)
		}
		if len(batch) == 0 {
			break
		}
		fetchedDocs += len(batch)

		outcomes := make([]sitemapFetchOutcome, len(batch))
		var wg sync.WaitGroup
		for i, item := range batch {
			wg.Add(1)
			go func(idx int, it sitemapQueueItem) {
				defer wg.Done()
				outcomes[idx] = fetchSitemapDocumentWithRetry(
					ctx,
					client,
					it.url,
					in.AllowLoopback,
					in.Credential,
					in.Signer,
					waitForRateLimit,
				)
			}(i, item)
		}
		wg.Wait()

		if err := ctx.Err(); err != nil {
			return DiscoveryResult{}, err
		}

		for i, out := range outcomes {
			for _, pageURL := range out.pageURLs {
				if len(allURLs) >= maxDiscovered {
					break
				}
				if !IsSameOrigin(pageURL, in.Origin) {
					continue
				}
				if _, dup := seenPageURLs[pageURL]; dup {
					continue
				}
				seenPageURLs[pageURL] = struct{}{}
				allURLs = append(allURLs, pageURL)
			}

			if batch[i].depth <= 1 {
				continue
			}
			for _, nestedURL := range out.nestedSitemaps {
				if !IsSameOrigin(nestedURL, in.Origin) {
					continue
				}
				if _, seen := seenDocs[nestedURL]; seen {
					continue
				}
				if _, queued := queuedSet[nestedURL]; queued {
					continue
				}
				queuedSet[nestedURL] = struct{}{}
				queue = append(queue, sitemapQueueItem{url: nestedURL, depth: batch[i].depth - 1})
			}
		}
	}

	return DiscoveryResult{
		RobotsTxt: robotsTxt,
		URLs:      allURLs,
	}, nil
}

func fetchRobotsTxtText(
	ctx context.Context,
	client *netguard.Client,
	origin string,
	allowLoopback bool,
	cred *domain.ResolvedCrawlerCredential,
	signer domain.RequestSigner,
	waitForRateLimit func(context.Context, string) bool,
) *string {
	target := origin + "/robots.txt"
	fetchOnce := func() (*http.Response, string, error) {
		return fetchDiscoveryWithRedirects(ctx, client, target, RobotsFetchTimeout, allowLoopback, cred, signer)
	}

	resp, _, err := fetchOnce()
	if err != nil || resp == nil {
		return nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := resp.Header.Get("Retry-After")
		closeResponseBody(resp)
		if !waitForRateLimit(ctx, retryAfter) {
			return nil
		}
		resp, _, err = fetchOnce()
		if err != nil || resp == nil {
			return nil
		}
	}
	defer closeResponseBody(resp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxRobotsTxtBytes))
	if readErr != nil {
		return nil
	}
	clean := postgres.SanitizeNUL(string(raw))
	return &clean
}

func fetchDiscoveryWithRedirects(
	ctx context.Context,
	client *netguard.Client,
	startURL string,
	timeout time.Duration,
	allowLoopback bool,
	cred *domain.ResolvedCrawlerCredential,
	signer domain.RequestSigner,
) (*http.Response, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	transferred := false
	defer func() {
		if !transferred {
			cancel()
		}
	}()

	httpClient := client.HTTPClient()
	current := startURL

	for hop := 0; hop <= MaxDiscoveryRedirectHops; hop++ {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, current, nil)
		if err != nil {
			return nil, "", err
		}
		if err := prepareAuditRequest(req, cred, signer, ""); err != nil {
			return nil, "", err
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, "", err
		}

		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
			transferred = true
			return resp, current, nil
		}

		location := strings.TrimSpace(resp.Header.Get("Location"))
		closeResponseBody(resp)
		if location == "" {
			return nil, "", nil
		}
		baseURL, parseErr := url.Parse(current)
		if parseErr != nil {
			return nil, "", nil
		}
		relURL, relErr := url.Parse(location)
		if relErr != nil {
			return nil, "", nil
		}
		next := baseURL.ResolveReference(relURL).String()
		if !IsCrawlableURL(next, allowLoopback) {
			return nil, "", nil
		}
		current = next
	}
	return nil, "", nil
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	var err error
	if c.ReadCloser != nil {
		err = c.ReadCloser.Close()
	}
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

func fetchSitemapDocumentWithRetry(
	ctx context.Context,
	client *netguard.Client,
	sitemapURL string,
	allowLoopback bool,
	cred *domain.ResolvedCrawlerCredential,
	signer domain.RequestSigner,
	waitForRateLimit func(context.Context, string) bool,
) sitemapFetchOutcome {
	normSitemap, ok := NormalizeURL(sitemapURL, "", false)
	if !ok {
		return sitemapFetchOutcome{}
	}

	for attempt := 0; attempt <= SitemapRetries; attempt++ {
		if ctx.Err() != nil {
			return sitemapFetchOutcome{}
		}
		resp, finalRaw, err := fetchDiscoveryWithRedirects(ctx, client, normSitemap, SitemapFetchTimeout, allowLoopback, cred, signer)
		if err != nil {
			if ctx.Err() != nil {
				return sitemapFetchOutcome{}
			}
			if isTimeoutError(err) && attempt < SitemapRetries {
				continue
			}
			return sitemapFetchOutcome{}
		}
		if resp == nil {
			return sitemapFetchOutcome{}
		}

		finalURL, okFinal := NormalizeURL(finalRaw, normSitemap, false)
		if !okFinal || !IsSameOrigin(finalURL, normSitemap) {
			closeResponseBody(resp)
			return sitemapFetchOutcome{}
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt < SitemapRetries {
			retryAfter := resp.Header.Get("Retry-After")
			closeResponseBody(resp)
			if waitForRateLimit(ctx, retryAfter) {
				continue
			}
			return sitemapFetchOutcome{}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			closeResponseBody(resp)
			return sitemapFetchOutcome{}
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxSitemapBytes+1))
		contentType := resp.Header.Get("Content-Type")
		closeResponseBody(resp)
		if readErr != nil {
			if ctx.Err() == nil && isTimeoutError(readErr) && attempt < SitemapRetries {
				continue
			}
			return sitemapFetchOutcome{}
		}
		if len(body) > MaxSitemapBytes {
			// Skip oversized sitemap shard whole per Spec §4.3.3.
			return sitemapFetchOutcome{}
		}
		if !isProbablySitemapXML(contentType, body) {
			return sitemapFetchOutcome{}
		}

		nested, pages := parseSitemapXML(body, finalURL)
		return sitemapFetchOutcome{
			nestedSitemaps: nested,
			pageURLs:       pages,
		}
	}

	return sitemapFetchOutcome{}
}

func isProbablySitemapXML(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "xml") {
		return true
	}
	trimmed := bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) > 32 {
		trimmed = trimmed[:32]
	}
	lower := strings.ToLower(string(trimmed))
	return strings.HasPrefix(lower, "<?xml") ||
		strings.HasPrefix(lower, "<urlset") ||
		strings.HasPrefix(lower, "<sitemapindex")
}

func parseSitemapXML(body []byte, finalURL string) (nestedSitemaps []string, pageURLs []string) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false

	var stack []string
	var inLoc bool
	var locBuf strings.Builder

	parentTag := func() string {
		if len(stack) < 2 {
			return ""
		}
		return stack[len(stack)-2]
	}
	grandparentTag := func() string {
		if len(stack) < 3 {
			return ""
		}
		return stack[len(stack)-3]
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			stack = append(stack, name)
			if name == "loc" {
				inLoc = true
				locBuf.Reset()
			}
		case xml.CharData:
			if inLoc {
				locBuf.Write(t)
			}
		case xml.EndElement:
			name := strings.ToLower(t.Name.Local)
			if name == "loc" && inLoc {
				rawLoc := strings.TrimSpace(postgres.SanitizeNUL(locBuf.String()))
				if rawLoc != "" {
					if norm, ok := NormalizeURL(rawLoc, finalURL, false); ok {
						parent := parentTag()
						grand := grandparentTag()
						switch {
						case parent == "sitemap" && (grand == "sitemapindex" || grand == ""):
							nestedSitemaps = append(nestedSitemaps, norm)
						case parent == "url" && (grand == "urlset" || grand == ""):
							pageURLs = append(pageURLs, norm)
						}
					}
				}
				inLoc = false
				locBuf.Reset()
			}
			for len(stack) > 0 {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if top == name {
					break
				}
			}
		}
	}
	return nestedSitemaps, pageURLs
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func closeResponseBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}
