package opportunities

import (
	"net/url"
	"strings"
)

// NormalizePageKey reduces a GSC page URL or a GA4 host+landing page to the
// scheme-less join key "host[:port]/path".
//
// The host is lowercased and loses a default port (http:80, https:443); the
// query string and fragment are dropped; a non-root path loses trailing slashes.
// Path case and subdomains are preserved. Empty input, "(not set)", unparsable
// input and input without a host return ("", false).
func NormalizePageKey(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "(not set)" {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	if port := u.Port(); port != "" && !isDefaultPort(strings.ToLower(u.Scheme), port) {
		host += ":" + port
	}

	path := u.Path
	if path == "" {
		path = "/"
	}
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
		if path == "" {
			path = "/"
		}
	}
	return host + path, true
}

func isDefaultPort(scheme, port string) bool {
	return (scheme == "http" && port == "80") || (scheme == "https" && port == "443")
}
