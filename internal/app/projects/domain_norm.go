package projects

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/quasarank/quasarank/internal/domain"
)

var rejectedPrivateSuffixes = []string{
	".localhost",
	".local",
	".internal",
	".localdomain",
	".home.arpa",
}

// NormalizeDomain canonicalizes a raw domain or URL input into a bare lowercase hostname
// with leading "www." and trailing "." stripped, rejecting IP literals, private suffixes,
// embedded credentials, invalid hostname syntax, and unmanaged fake TLDs.
func NormalizeDomain(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n\t") {
		return "", fmt.Errorf("%w: domain contains invalid control characters", domain.ErrValidation)
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: domain must not be empty", domain.ErrValidation)
	}

	candidate := trimmed
	if strings.Contains(trimmed, "://") {
		parsedScheme, _, _ := strings.Cut(trimmed, "://")
		lowerScheme := strings.ToLower(parsedScheme)
		if lowerScheme != "http" && lowerScheme != "https" {
			return "", fmt.Errorf("%w: unsupported URL scheme %q", domain.ErrValidation, parsedScheme)
		}
	} else {
		candidate = "https://" + trimmed
	}

	u, err := url.Parse(candidate)
	if err != nil {
		return "", fmt.Errorf("%w: invalid domain %q", domain.ErrValidation, raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: domain must not contain userinfo credentials", domain.ErrValidation)
	}
	if strings.ContainsAny(u.Host, " \t\r\n") {
		return "", fmt.Errorf("%w: domain must not contain whitespace", domain.ErrValidation)
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	host = strings.TrimSuffix(host, ".")
	host = strings.TrimPrefix(host, "www.")

	if host == "" || len(host) > 253 {
		return "", fmt.Errorf("%w: domain host is empty or exceeds 253 characters", domain.ErrValidation)
	}
	if strings.ContainsAny(host, " \t\r\n/\\@") {
		return "", fmt.Errorf("%w: domain host contains invalid characters", domain.ErrValidation)
	}

	// Reject IPv4 and IPv6 literals.
	if _, err := netip.ParseAddr(host); err == nil {
		return "", fmt.Errorf("%w: IP addresses are not valid domains", domain.ErrValidation)
	}

	// Reject localhost and reserved private suffixes.
	if host == "localhost" {
		return "", fmt.Errorf("%w: localhost is not a valid domain", domain.ErrValidation)
	}
	for _, suffix := range rejectedPrivateSuffixes {
		if strings.HasSuffix(host, suffix) {
			return "", fmt.Errorf("%w: private suffix %q is not a valid domain", domain.ErrValidation, suffix)
		}
	}

	// Validate RFC 1123 ASCII hostname labels (rejects underscores, empty labels, leading/trailing hyphens).
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", fmt.Errorf("%w: domain must include a valid public suffix", domain.ErrValidation)
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return "", fmt.Errorf("%w: invalid domain label length", domain.ErrValidation)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("%w: domain label must not start or end with hyphen", domain.ErrValidation)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", fmt.Errorf("%w: domain contains invalid character %q", domain.ErrValidation, c)
			}
		}
	}

	// Verify real registrable domain via the Mozilla Public Suffix List:
	// reject unmanaged fake TLDs (e.g. example.por where icann == false)
	// and bare public suffixes (e.g. co.uk where EffectiveTLDPlusOne fails).
	suffix, icann := publicsuffix.PublicSuffix(host)
	if !icann {
		// Allow managed private PSL suffixes (e.g. github.io) only when the PSL matched a
		// multi-label private entry whose rightmost TLD is ICANN-managed.
		if !strings.Contains(suffix, ".") {
			return "", fmt.Errorf("%w: domain %q does not have an ICANN-managed public suffix", domain.ErrValidation, host)
		}
		tld := suffix[strings.LastIndexByte(suffix, '.')+1:]
		if _, tldICANN := publicsuffix.PublicSuffix(tld); !tldICANN {
			return "", fmt.Errorf("%w: domain %q does not have an ICANN-managed public suffix", domain.ErrValidation, host)
		}
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(host); err != nil {
		return "", fmt.Errorf("%w: domain %q is not a registrable domain", domain.ErrValidation, host)
	}

	return host, nil
}
