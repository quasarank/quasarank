package audit

import (
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// trackingParams lists click and campaign query parameters stripped by
// NormalizeURL when keepTrackingParams is false (Spec §4.4.1).
var trackingParams = map[string]struct{}{
	"_pos":    {},
	"_sid":    {},
	"_ss":     {},
	"_kx":     {},
	"srsltid": {},
	"fbclid":  {},
	"gclid":   {},
	"gbraid":  {},
	"wbraid":  {},
	"dclid":   {},
	"msclkid": {},
	"mc_cid":  {},
	"mc_eid":  {},
}

var (
	uuidSegmentRE = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	dateSegmentRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

	// nonDocumentExtensionsRE matches asset file extensions skipped by IsAuditablePageURL (Spec §4.4.1).
	nonDocumentExtensionsRE = regexp.MustCompile(
		`(?i)\.(?:jpe?g|png|gif|webp|avif|svg|ico|bmp|tiff?|heic|woff2?|ttf|otf|eot|mp4|webm|m4v|mov|avi|mp3|wav|ogg|m4a|flac|css|js|mjs|json|xml|txt|map|zip|gz|tgz|tar|rar|7z|dmg|exe)$`,
	)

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

	// RFC 2544 benchmarking address block (non-public).
	benchmarkIPv4Prefix = netip.MustParsePrefix("198.18.0.0/15")
)

// NormalizeURL resolves raw (optionally against base), enforces http/https,
// lowercases the hostname, strips default ports and fragments, preserves
// trailing slashes verbatim, sorts query parameters lexicographically, and
// strips utm_* plus the 13 known tracking parameters unless keepTrackingParams is true.
func NormalizeURL(raw, base string, keepTrackingParams bool) (string, bool) {
	trimmedRaw := strings.TrimSpace(raw)
	trimmedBase := strings.TrimSpace(base)
	if trimmedRaw == "" && trimmedBase == "" {
		return "", false
	}

	var (
		parsed *url.URL
		err    error
	)
	if trimmedBase != "" {
		baseURL, baseErr := url.Parse(trimmedBase)
		if baseErr != nil {
			return "", false
		}
		relURL, relErr := url.Parse(trimmedRaw)
		if relErr != nil {
			return "", false
		}
		parsed = baseURL.ResolveReference(relURL)
	} else {
		parsed, err = url.Parse(trimmedRaw)
		if err != nil {
			return "", false
		}
	}

	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false
	}

	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", false
	}
	port := parsed.Port()
	if port != "" {
		if !isValidPort(port) {
			return "", false
		}
		if (parsed.Scheme == "http" && port == "80") || (parsed.Scheme == "https" && port == "443") {
			port = ""
		}
	}
	parsed.Host = formatHostPort(host, port)

	if parsed.Path == "" {
		parsed.Path = "/"
	} else if trimmedBase == "" && strings.Contains(parsed.Path, "/.") {
		parsed = (&url.URL{}).ResolveReference(parsed)
		if parsed.Path == "" {
			parsed.Path = "/"
		}
	}
	parsed.Fragment = ""
	parsed.RawFragment = ""
	parsed.ForceQuery = false

	if parsed.RawQuery != "" {
		q := parseQueryValues(parsed.RawQuery)
		if !keepTrackingParams {
			for key := range q {
				if _, isTracking := trackingParams[key]; isTracking || strings.HasPrefix(key, "utm_") {
					delete(q, key)
				}
			}
		}
		parsed.RawQuery = q.Encode()
	}

	return parsed.String(), true
}

// CanonicalURLKey returns a comparison key that normalizes http->https, strips
// a leading www., lowercases the hostname, removes fragments, and sorts query
// parameters while keeping trailing slashes intact.
func CanonicalURLKey(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return strings.ToLower(raw)
	}

	origScheme := strings.ToLower(parsed.Scheme)
	parsed.Scheme = "https"

	host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
	port := parsed.Port()
	if (origScheme == "http" && port == "80") || port == "443" {
		port = ""
	}
	parsed.Host = formatHostPort(host, port)

	if parsed.Path == "" {
		parsed.Path = "/"
	} else if strings.Contains(parsed.Path, "/.") {
		parsed = (&url.URL{}).ResolveReference(parsed)
		if parsed.Path == "" {
			parsed.Path = "/"
		}
	}
	parsed.Fragment = ""
	parsed.RawFragment = ""
	parsed.ForceQuery = false

	if parsed.RawQuery != "" {
		parsed.RawQuery = parseQueryValues(parsed.RawQuery).Encode()
	}

	return parsed.String()
}

// IsSameOrigin reports whether target stays inside the crawl origin boundary:
// identical or single-www equivalent hostname, and either matching scheme plus
// effective port or an http:80 -> https:443 upgrade.
func IsSameOrigin(target, origin string) bool {
	parsedTarget, err := url.Parse(strings.TrimSpace(target))
	if err != nil {
		return false
	}
	parsedOrigin, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return false
	}

	targetScheme := strings.ToLower(parsedTarget.Scheme)
	originScheme := strings.ToLower(parsedOrigin.Scheme)
	if (targetScheme != "http" && targetScheme != "https") || (originScheme != "http" && originScheme != "https") {
		return false
	}

	targetHost := strings.ToLower(parsedTarget.Hostname())
	originHost := strings.ToLower(parsedOrigin.Hostname())
	if targetHost == "" || originHost == "" {
		return false
	}
	if !areEquivalentHostnames(targetHost, originHost) {
		return false
	}

	targetPort := effectivePort(targetScheme, parsedTarget.Port())
	originPort := effectivePort(originScheme, parsedOrigin.Port())
	if originScheme == targetScheme {
		return originPort == targetPort
	}

	return originScheme == "http" && targetScheme == "https" && originPort == "80" && targetPort == "443"
}

// DetectURLTemplate replaces dynamic path segments (numeric IDs, UUIDs, ISO
// dates, and >2-part hyphenated slugs) with :id, :uuid, :date, or :slug.
func DetectURLTemplate(pathname string) string {
	rawSegments := strings.Split(pathname, "/")
	normalized := make([]string, 0, len(rawSegments))
	for _, seg := range rawSegments {
		if seg == "" {
			continue
		}
		switch {
		case isAllDigits(seg):
			normalized = append(normalized, ":id")
		case uuidSegmentRE.MatchString(seg):
			normalized = append(normalized, ":uuid")
		case dateSegmentRE.MatchString(seg):
			normalized = append(normalized, ":date")
		case strings.Count(seg, "-") >= 2:
			normalized = append(normalized, ":slug")
		default:
			normalized = append(normalized, seg)
		}
	}
	return "/" + strings.Join(normalized, "/")
}

// IsAuditablePageURL reports whether rawURL is a page worth fetching during a
// site audit (rejecting non-http(s) schemes, non-document asset extensions, and
// /cdn-cgi/ paths).
func IsAuditablePageURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Hostname() == "" {
		return false
	}

	pathname := parsed.Path
	if pathname == "" {
		pathname = "/"
	}
	if nonDocumentExtensionsRE.MatchString(pathname) {
		return false
	}
	if strings.HasPrefix(pathname, "/cdn-cgi/") {
		return false
	}
	return true
}

// IsCrawlableURL performs a synchronous SSRF policy check on a discovered URL,
// rejecting non-http(s) schemes, internal/metadata hostnames, and private or
// reserved IP literals via netguard.ValidateAddr. Plain loopback hosts and IPs
// are permitted only when allowLoopback is true (offline tests).
func IsCrawlableURL(rawURL string, allowLoopback bool) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if port := parsed.Port(); port != "" && !isValidPort(port) {
		return false
	}

	cleanHost := strings.TrimRight(strings.ToLower(strings.TrimSpace(parsed.Hostname())), ".")
	if cleanHost == "" {
		return false
	}
	if _, blocked := blockedExactHosts[cleanHost]; blocked {
		return false
	}
	for _, suffix := range blockedHostSuffixes {
		if strings.HasSuffix(cleanHost, suffix) {
			return false
		}
	}
	if cleanHost == "localhost" || strings.HasSuffix(cleanHost, ".localhost") {
		return allowLoopback
	}

	if addr, parseErr := netip.ParseAddr(cleanHost); parseErr == nil {
		if allowLoopback && addr.IsValid() && addr.Zone() == "" && !addr.Is4In6() && addr.IsLoopback() {
			return true
		}
		if netguard.ValidateAddr(addr) != nil {
			return false
		}
		if benchmarkIPv4Prefix.Contains(addr.Unmap()) {
			return false
		}
		return true
	}

	if strings.ContainsAny(cleanHost, "%:") {
		return false
	}
	return true
}

// ParseLinkHeaderCanonical extracts the first <url>; rel="canonical" directive
// from an HTTP Link header (including comma-joined multi-directive headers) and
// normalizes it against pageURL with keepTrackingParams = true.
func ParseLinkHeaderCanonical(linkHeader, pageURL string) *string {
	if strings.TrimSpace(linkHeader) == "" {
		return nil
	}

	for _, entry := range splitLinkHeaderEntries(linkHeader) {
		lt := strings.IndexByte(entry, '<')
		if lt < 0 {
			continue
		}
		gt := strings.IndexByte(entry[lt+1:], '>')
		if gt < 0 {
			continue
		}
		rawTarget := strings.TrimSpace(entry[lt+1 : lt+1+gt])
		rest := entry[lt+1+gt+1:]
		semi := strings.IndexByte(rest, ';')
		if semi < 0 {
			continue
		}
		if linkParamsHaveRelCanonical(rest[semi+1:]) {
			normalized, ok := NormalizeURL(rawTarget, pageURL, true)
			if !ok {
				return nil
			}
			return &normalized
		}
	}
	return nil
}

func splitLinkHeaderEntries(header string) []string {
	var entries []string
	start := 0
	inAngles := false
	inQuotes := false
	escaped := false

	for i := 0; i < len(header); i++ {
		ch := header[i]
		if inQuotes {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inQuotes = false
			}
			continue
		}
		if inAngles {
			if ch == '>' {
				inAngles = false
			}
			continue
		}
		switch ch {
		case '<':
			inAngles = true
		case '"':
			inQuotes = true
		case ',':
			entries = append(entries, header[start:i])
			start = i + 1
		}
	}
	if start < len(header) {
		entries = append(entries, header[start:])
	}
	return entries
}

func linkParamsHaveRelCanonical(params string) bool {
	start := 0
	inQuotes := false
	escaped := false

	checkParam := func(raw string) bool {
		k, v, ok := strings.Cut(raw, "=")
		if !ok {
			return false
		}
		if !strings.EqualFold(strings.TrimSpace(k), "rel") {
			return false
		}
		val := strings.TrimSpace(v)
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		for _, tok := range strings.Fields(val) {
			if strings.EqualFold(tok, "canonical") {
				return true
			}
		}
		return false
	}

	for i := 0; i < len(params); i++ {
		ch := params[i]
		if inQuotes {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inQuotes = false
			}
			continue
		}
		switch ch {
		case '"':
			inQuotes = true
		case ';':
			if checkParam(params[start:i]) {
				return true
			}
			start = i + 1
		}
	}
	if start < len(params) && checkParam(params[start:]) {
		return true
	}
	return false
}

func parseQueryValues(rawQuery string) url.Values {
	q := make(url.Values)
	for rawQuery != "" {
		var part string
		part, rawQuery, _ = strings.Cut(rawQuery, "&")
		if part == "" {
			continue
		}
		rawKey, rawVal, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			key = rawKey
		}
		val, err := url.QueryUnescape(rawVal)
		if err != nil {
			val = rawVal
		}
		q.Add(key, val)
	}
	return q
}

func areEquivalentHostnames(a, b string) bool {
	if a == b {
		return true
	}
	if !strings.HasPrefix(a, "www.") && b == "www."+a {
		return true
	}
	if !strings.HasPrefix(b, "www.") && a == "www."+b {
		return true
	}
	return false
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	if scheme == "https" {
		return "443"
	}
	return "80"
}

func formatHostPort(host, port string) string {
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

func isValidPort(port string) bool {
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= 65535
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
