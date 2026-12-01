package backlinks

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"

	"github.com/quasarank/quasarank/internal/domain"
)

// Scope identifies one of the four canonical backlink research scopes.
type Scope string

const (
	ScopeSubdomains Scope = "subdomains"
	ScopeDomain     Scope = "domain"
	ScopeSubfolder  Scope = "subfolder"
	ScopeExactURL   Scope = "exact_url"

	maxTargetRunes             = 2048
	errExactURLQueryOrFragment = "Remove the query string or fragment (? or #) to look up an exact page"
)

var rejectedPrivateSuffixes = []string{
	".localhost",
	".local",
	".internal",
	".localdomain",
	".home.arpa",
}

// NormalizedTarget holds the canonicalized 4-scope target fields shared by
// DataForSEO Backlinks requests, filecache keys, UI displays, and snapshots.
type NormalizedTarget struct {
	APITarget         string `json:"api_target"`
	DisplayTarget     string `json:"display_target"`
	Host              string `json:"host"`
	URLHost           string `json:"url_host"`
	Scope             Scope  `json:"scope"`
	IncludeSubdomains bool   `json:"include_subdomains"`
	Path              string `json:"path"`
}

// ParseScope parses a canonical backlinks scope or an unambiguous input alias
// ("host" -> "domain", "subpath" -> "subfolder", "page"|"url" -> "exact_url").
// An empty or space-only string returns ("", false, nil).
func ParseScope(raw string) (Scope, bool, error) {
	if hasControlChar(raw) {
		return "", false, fmt.Errorf("%w: scope contains invalid control characters", domain.ErrValidation)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, nil
	}
	switch strings.ToLower(trimmed) {
	case string(ScopeSubdomains):
		return ScopeSubdomains, true, nil
	case string(ScopeDomain), "host":
		return ScopeDomain, true, nil
	case string(ScopeSubfolder), "subpath":
		return ScopeSubfolder, true, nil
	case string(ScopeExactURL), "page", "url":
		return ScopeExactURL, true, nil
	default:
		return "", false, fmt.Errorf("%w: unsupported scope %q (allowed: subdomains, domain, subfolder, exact_url)", domain.ErrValidation, trimmed)
	}
}

// NormalizeTarget validates and canonicalizes a raw domain or URL input into one
// of the four canonical backlinks scopes.
func NormalizeTarget(raw string, requestedScope string) (NormalizedTarget, error) {
	parsedScope, hasScope, err := ParseScope(requestedScope)
	if err != nil {
		return NormalizedTarget{}, err
	}

	if hasControlChar(raw) {
		return NormalizedTarget{}, fmt.Errorf("%w: target contains invalid control characters", domain.ErrValidation)
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return NormalizedTarget{}, fmt.Errorf("%w: target must not be empty", domain.ErrValidation)
	}
	if utf8.RuneCountInString(raw) > maxTargetRunes {
		return NormalizedTarget{}, fmt.Errorf("%w: target exceeds maximum length of %d characters", domain.ErrValidation, maxTargetRunes)
	}

	explicitHTTP := len(trimmed) >= 7 && strings.EqualFold(trimmed[:7], "http://")

	candidate := trimmed
	if idx := strings.Index(trimmed, "://"); idx >= 0 {
		prefix := trimmed[:idx]
		if !strings.ContainsAny(prefix, "/?#") {
			lowerScheme := strings.ToLower(prefix)
			if lowerScheme != "http" && lowerScheme != "https" {
				return NormalizedTarget{}, fmt.Errorf("%w: unsupported URL scheme %q", domain.ErrValidation, prefix)
			}
		} else {
			candidate = "https://" + trimmed
		}
	} else {
		candidate = "https://" + trimmed
	}

	u, err := url.Parse(candidate)
	if err != nil {
		return NormalizedTarget{}, fmt.Errorf("%w: invalid target %q", domain.ErrValidation, raw)
	}
	if u.User != nil {
		return NormalizedTarget{}, fmt.Errorf("%w: target must not contain userinfo credentials", domain.ErrValidation)
	}
	if strings.ContainsAny(u.Host, " \t\r\n") {
		return NormalizedTarget{}, fmt.Errorf("%w: target host must not contain whitespace", domain.ErrValidation)
	}
	if u.Port() != "" || strings.Contains(u.Host, ":") {
		return NormalizedTarget{}, fmt.Errorf("%w: target must not specify a port or IPv6 literal", domain.ErrValidation)
	}

	urlHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
	urlHost = strings.TrimSuffix(urlHost, ".")
	if err := validateHostSyntax(urlHost); err != nil {
		return NormalizedTarget{}, err
	}

	host := strings.TrimPrefix(urlHost, "www.")
	if err := validateHostSyntax(host); err != nil {
		return NormalizedTarget{}, err
	}
	if err := validatePublicSuffix(host); err != nil {
		return NormalizedTarget{}, err
	}

	escapedPath := u.EscapedPath()
	normPath := strings.TrimRight(escapedPath, "/")
	if normPath != "" && !strings.HasPrefix(normPath, "/") {
		normPath = "/" + normPath
	}

	scope := parsedScope
	if !hasScope {
		if normPath == "" {
			scope = ScopeSubdomains
		} else {
			scope = ScopeSubfolder
		}
	}

	switch scope {
	case ScopeSubdomains:
		return NormalizedTarget{
			APITarget:         host,
			DisplayTarget:     host,
			Host:              host,
			URLHost:           urlHost,
			Scope:             ScopeSubdomains,
			IncludeSubdomains: true,
			Path:              "",
		}, nil
	case ScopeDomain:
		return NormalizedTarget{
			APITarget:         host,
			DisplayTarget:     host,
			Host:              host,
			URLHost:           urlHost,
			Scope:             ScopeDomain,
			IncludeSubdomains: false,
			Path:              "",
		}, nil
	case ScopeSubfolder:
		if normPath == "" {
			return NormalizedTarget{}, fmt.Errorf("%w: subfolder scope requires a non-root path", domain.ErrValidation)
		}
		return NormalizedTarget{
			APITarget:         host,
			DisplayTarget:     host + normPath,
			Host:              host,
			URLHost:           urlHost,
			Scope:             ScopeSubfolder,
			IncludeSubdomains: false,
			Path:              normPath,
		}, nil
	case ScopeExactURL:
		if strings.ContainsAny(trimmed, "?#") {
			return NormalizedTarget{}, fmt.Errorf("%w: %s", domain.ErrValidation, errExactURLQueryOrFragment)
		}
		scheme := "https"
		if explicitHTTP {
			scheme = "http"
		}
		exactPath := "/"
		if normPath != "" {
			exactPath = normPath
			if strings.HasSuffix(trimmed, "/") {
				exactPath += "/"
			}
		}
		fullURL := scheme + "://" + urlHost + exactPath
		return NormalizedTarget{
			APITarget:         fullURL,
			DisplayTarget:     fullURL,
			Host:              host,
			URLHost:           urlHost,
			Scope:             ScopeExactURL,
			IncludeSubdomains: true,
			Path:              "",
		}, nil
	default:
		return NormalizedTarget{}, fmt.Errorf("%w: unsupported scope %q", domain.ErrValidation, scope)
	}
}

// IsSubdomain reports whether host is a strict subdomain of its effective TLD+1.
func IsSubdomain(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return false
	}
	etld1, err := publicsuffix.EffectiveTLDPlusOne(h)
	return err == nil && h != etld1
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validateHostSyntax(host string) error {
	if host == "" || len(host) > 253 {
		return fmt.Errorf("%w: target host is empty or exceeds 253 characters", domain.ErrValidation)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return fmt.Errorf("%w: IP addresses are not valid targets", domain.ErrValidation)
	}
	if host == "localhost" {
		return fmt.Errorf("%w: localhost is not a valid target", domain.ErrValidation)
	}
	for _, suffix := range rejectedPrivateSuffixes {
		if strings.HasSuffix(host, suffix) {
			return fmt.Errorf("%w: private suffix %q is not a valid target", domain.ErrValidation, suffix)
		}
	}

	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%w: target host must include a valid public suffix", domain.ErrValidation)
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("%w: invalid host label length", domain.ErrValidation)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("%w: host label must not start or end with hyphen", domain.ErrValidation)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return fmt.Errorf("%w: target host contains invalid character %q", domain.ErrValidation, c)
			}
		}
	}
	return nil
}

func validatePublicSuffix(host string) error {
	suffix, icann := publicsuffix.PublicSuffix(host)
	if !icann {
		if !strings.Contains(suffix, ".") {
			return fmt.Errorf("%w: target host %q does not have an ICANN-managed public suffix", domain.ErrValidation, host)
		}
		tld := suffix[strings.LastIndexByte(suffix, '.')+1:]
		if _, tldICANN := publicsuffix.PublicSuffix(tld); !tldICANN {
			return fmt.Errorf("%w: target host %q does not have an ICANN-managed public suffix", domain.ErrValidation, host)
		}
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(host); err != nil {
		return fmt.Errorf("%w: target host %q is not a registrable domain", domain.ErrValidation, host)
	}
	return nil
}
