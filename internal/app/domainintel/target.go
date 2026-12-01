package domainintel

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"

	"github.com/quasarank/quasarank/internal/domain"
)

// Scope identifies one of the four canonical domain intelligence research scopes.
type Scope string

const (
	ScopeSubdomains Scope = "subdomains"
	ScopeDomain     Scope = "domain"
	ScopeSubfolder  Scope = "subfolder"
	ScopeExactURL   Scope = "exact_url"

	maxTargetRunes           = 2048
	errSubfolderRequiresPath = "Add a path to use Subfolder (e.g. example.com/blog)"
)

var rejectedPrivateSuffixes = []string{
	".localhost",
	".local",
	".internal",
	".localdomain",
	".home.arpa",
}

// ResearchTarget holds the canonicalized 4-scope target fields shared by
// DataForSEO Labs requests, cache keys, UI displays, and saved snapshots.
type ResearchTarget struct {
	Hostname      string `json:"hostname"`
	URLHostname   string `json:"url_hostname"`
	Path          string `json:"path"`
	Scope         Scope  `json:"scope"`
	DisplayTarget string `json:"display_target"`
}

// ParseScope parses a canonical research scope ("subdomains", "domain",
// "subfolder", "exact_url") or the wire alias "url" (-> ScopeExactURL),
// case-insensitively. A blank or whitespace-only string returns ("", false, nil).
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
	case string(ScopeDomain):
		return ScopeDomain, true, nil
	case string(ScopeSubfolder):
		return ScopeSubfolder, true, nil
	case string(ScopeExactURL), "url":
		return ScopeExactURL, true, nil
	default:
		return "", false, fmt.Errorf("%w: unsupported scope %q (allowed: subdomains, domain, subfolder, exact_url)", domain.ErrValidation, trimmed)
	}
}

// ParseResearchTarget validates and canonicalizes a raw domain or URL input
// into one of the four canonical research scopes.
func ParseResearchTarget(raw string, requestedScope *Scope, includeSubdomainsFallback *bool) (ResearchTarget, error) {
	var (
		parsedScope Scope
		hasScope    bool
		err         error
	)
	if requestedScope != nil {
		parsedScope, hasScope, err = ParseScope(string(*requestedScope))
		if err != nil {
			return ResearchTarget{}, err
		}
	}

	if hasControlChar(raw) {
		return ResearchTarget{}, fmt.Errorf("%w: target contains invalid control characters", domain.ErrValidation)
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ResearchTarget{}, fmt.Errorf("%w: target must not be empty", domain.ErrValidation)
	}
	if utf8.RuneCountInString(raw) > maxTargetRunes {
		return ResearchTarget{}, fmt.Errorf("%w: target exceeds maximum length of %d characters", domain.ErrValidation, maxTargetRunes)
	}

	candidate := trimmed
	if idx := strings.Index(trimmed, "://"); idx >= 0 {
		prefix := trimmed[:idx]
		if !strings.ContainsAny(prefix, "/?#") {
			lowerScheme := strings.ToLower(prefix)
			if lowerScheme != "http" && lowerScheme != "https" {
				return ResearchTarget{}, fmt.Errorf("%w: unsupported URL scheme %q", domain.ErrValidation, prefix)
			}
		} else {
			candidate = "https://" + trimmed
		}
	} else {
		candidate = "https://" + trimmed
	}

	u, err := url.Parse(candidate)
	if err != nil {
		return ResearchTarget{}, fmt.Errorf("%w: invalid target %q", domain.ErrValidation, raw)
	}
	if u.User != nil {
		return ResearchTarget{}, fmt.Errorf("%w: target must not contain userinfo credentials", domain.ErrValidation)
	}
	if strings.ContainsAny(u.Host, " \t\r\n") {
		return ResearchTarget{}, fmt.Errorf("%w: target host must not contain whitespace", domain.ErrValidation)
	}
	if u.Port() != "" || strings.Contains(u.Host, ":") {
		return ResearchTarget{}, fmt.Errorf("%w: target must not specify a port or IPv6 literal", domain.ErrValidation)
	}

	urlHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
	urlHost = strings.TrimSuffix(urlHost, ".")
	if err := validateHostSyntax(urlHost); err != nil {
		return ResearchTarget{}, err
	}

	host := strings.TrimPrefix(urlHost, "www.")
	if err := validateHostSyntax(host); err != nil {
		return ResearchTarget{}, err
	}
	if err := validatePublicSuffix(host); err != nil {
		return ResearchTarget{}, err
	}

	normPath := strings.TrimRight(u.EscapedPath(), "/")
	if normPath != "" && !strings.HasPrefix(normPath, "/") {
		normPath = "/" + normPath
	}

	scope := parsedScope
	if !hasScope {
		if normPath != "" {
			scope = ScopeSubfolder
		} else if includeSubdomainsFallback != nil && !*includeSubdomainsFallback {
			scope = ScopeDomain
		} else {
			scope = ScopeSubdomains
		}
	}

	switch scope {
	case ScopeSubdomains:
		return ResearchTarget{
			Hostname:      host,
			URLHostname:   urlHost,
			Path:          "",
			Scope:         ScopeSubdomains,
			DisplayTarget: host,
		}, nil
	case ScopeDomain:
		return ResearchTarget{
			Hostname:      host,
			URLHostname:   urlHost,
			Path:          "",
			Scope:         ScopeDomain,
			DisplayTarget: host,
		}, nil
	case ScopeSubfolder:
		if normPath == "" {
			return ResearchTarget{}, fmt.Errorf("%w: %s", domain.ErrValidation, errSubfolderRequiresPath)
		}
		return ResearchTarget{
			Hostname:      host,
			URLHostname:   urlHost,
			Path:          normPath,
			Scope:         ScopeSubfolder,
			DisplayTarget: host + normPath,
		}, nil
	case ScopeExactURL:
		exactPath := normPath
		if exactPath == "" {
			exactPath = "/"
		}
		return ResearchTarget{
			Hostname:      host,
			URLHostname:   urlHost,
			Path:          normPath,
			Scope:         ScopeExactURL,
			DisplayTarget: host + exactPath,
		}, nil
	default:
		return ResearchTarget{}, fmt.Errorf("%w: unsupported scope %q", domain.ErrValidation, scope)
	}
}

// HostMatchesDomain reports whether candidateHost is the same host as
// excludedDomain or a subdomain of it, ignoring case, trailing dots, and a
// leading "www." prefix.
func HostMatchesDomain(candidateHost, excludedDomain string) bool {
	cand := normalizeMatchHost(candidateHost)
	excl := normalizeMatchHost(excludedDomain)
	if cand == "" || excl == "" {
		return false
	}
	return cand == excl || strings.HasSuffix(cand, "."+excl)
}

func normalizeMatchHost(raw string) string {
	h := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	h = strings.TrimSuffix(h, ".")
	h = strings.TrimPrefix(h, "www.")
	return h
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
