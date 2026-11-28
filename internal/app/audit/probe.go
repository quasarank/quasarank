package audit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// StartURLRedirectHops caps manual HEAD redirect hops followed in Phase 0.
	StartURLRedirectHops = 5
	// StartURLProbeTimeout bounds each HEAD probe hop in Phase 0.
	StartURLProbeTimeout = 10 * time.Second

	dnsLookupTimeout = 2500 * time.Millisecond
)

// StartProbeResult holds the anchored start URL observed during Phase 0 manual
// redirect resolution.
type StartProbeResult struct {
	URL string
}

// NormalizeAndValidateStartURL validates and normalizes a caller-supplied start URL
// according to Spec §4.2:
//   - empty/whitespace, malformed syntax, userinfo, invalid port, or non-http(s) scheme -> domain.ErrValidation (400)
//   - blocked hostnames, private/metadata/reserved IPs, or DNS resolving to blocked IPs -> domain.ErrBlockedTarget (422)
//   - a lookup error wrapping netguard.ErrBlockedHost or netguard.ErrBlockedIP (loopback_only egress) -> domain.ErrBlockedTarget (422);
//     every other lookup error is ignored
//   - strips #fragment, normalizes host/default ports/query, preserves trailing slashes verbatim.
func NormalizeAndValidateStartURL(
	ctx context.Context,
	raw string,
	allowLoopback bool,
	lookupHostIPs func(ctx context.Context, host string) ([]netip.Addr, error),
) (string, error) {
	trimmed := strings.TrimSpace(postgres.SanitizeNUL(raw))
	if trimmed == "" {
		return "", fmt.Errorf("%w: startUrl is required", domain.ErrValidation)
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: startUrl must not contain spaces or control characters", domain.ErrValidation)
		}
	}

	candidate, err := applyDefaultStartScheme(trimmed)
	if err != nil {
		return "", err
	}

	parsed, err := url.Parse(candidate)
	if err != nil {
		return "", fmt.Errorf("%w: invalid startUrl: %v", domain.ErrValidation, err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: startUrl must use http or https scheme", domain.ErrValidation)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%w: startUrl must not contain userinfo", domain.ErrValidation)
	}

	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return "", fmt.Errorf("%w: startUrl must include a hostname", domain.ErrValidation)
	}
	if port := parsed.Port(); port != "" && !isValidPort(port) {
		return "", fmt.Errorf("%w: startUrl has invalid port %q", domain.ErrValidation, port)
	}

	parsed.Scheme = scheme
	parsed.Fragment = ""
	parsed.RawFragment = ""

	if !IsCrawlableURL(parsed.String(), allowLoopback) {
		return "", fmt.Errorf("%w: host %q is not allowed", domain.ErrBlockedTarget, host)
	}

	// Validate resolved DNS addresses for non-IP hostnames (or whenever a custom resolver is injected).
	cleanHost := strings.TrimRight(host, ".")
	_, parseIPErr := netip.ParseAddr(cleanHost)
	isIPLiteral := parseIPErr == nil
	isLocalhost := cleanHost == "localhost" || strings.HasSuffix(cleanHost, ".localhost")
	if !isLocalhost && (!isIPLiteral || lookupHostIPs != nil) {
		var addrs []netip.Addr
		var lookupErr error
		if lookupHostIPs != nil {
			addrs, lookupErr = lookupHostIPs(ctx, cleanHost)
		} else if !isIPLiteral {
			lookupCtx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
			addrs, lookupErr = netguard.DefaultResolver().LookupNetIP(lookupCtx, "ip", cleanHost)
			cancel()
		}
		if errors.Is(lookupErr, netguard.ErrBlockedHost) || errors.Is(lookupErr, netguard.ErrBlockedIP) {
			return "", fmt.Errorf("%w: host %q: %v", domain.ErrBlockedTarget, host, lookupErr)
		}
		if lookupErr == nil {
			for _, addr := range addrs {
				if err := validateResolvedAddr(addr, allowLoopback); err != nil {
					return "", fmt.Errorf("%w: host %q resolved to blocked address %s", domain.ErrBlockedTarget, host, addr)
				}
			}
		}
	}

	normalized, ok := NormalizeURL(parsed.String(), "", false)
	if !ok {
		return "", fmt.Errorf("%w: unable to normalize startUrl", domain.ErrValidation)
	}
	return normalized, nil
}

func applyDefaultStartScheme(trimmed string) (string, error) {
	if strings.Contains(trimmed, "://") {
		return trimmed, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		return "https://" + trimmed, nil
	}
	// Inspect before the first path/query/fragment delimiter for a colon.
	head := trimmed
	if idx := strings.IndexAny(head, "/?#"); idx >= 0 {
		head = head[:idx]
	}
	if prefix, rest, hasColon := strings.Cut(head, ":"); hasColon {
		if prefix == "" {
			return "", fmt.Errorf("%w: startUrl is missing hostname", domain.ErrValidation)
		}
		// Only treat "host:port" as scheme-less; anything else (javascript:, mailto:, data:, file:, ftp:) is a non-HTTP scheme.
		if isAllDigits(rest) {
			return "https://" + trimmed, nil
		}
		return "", fmt.Errorf("%w: startUrl must use http or https scheme", domain.ErrValidation)
	}
	return "https://" + trimmed, nil
}

func validateResolvedAddr(addr netip.Addr, allowLoopback bool) error {
	if allowLoopback && addr.IsValid() && addr.Zone() == "" && !addr.Is4In6() && addr.IsLoopback() {
		return nil
	}
	if err := netguard.ValidateAddr(addr); err != nil {
		return err
	}
	if benchmarkIPv4Prefix.Contains(addr.Unmap()) {
		return netguard.ErrBlockedIP
	}
	return nil
}

// ResolveStartURLRedirects executes up to StartURLRedirectHops (5) manual HEAD hops
// using client (automatic redirects disabled), validating every Location hop against
// SSRF policy. Transport errors fall back to the last validated URL; SSRF violations
// abort immediately with domain.ErrBlockedTarget.
func ResolveStartURLRedirects(
	ctx context.Context,
	client *netguard.Client,
	startURL string,
	allowLoopback bool,
	lookupHostIPs func(ctx context.Context, host string) ([]netip.Addr, error),
	cred *domain.ResolvedCrawlerCredential,
	signer domain.RequestSigner,
) (StartProbeResult, error) {
	if client == nil {
		client = netguard.New()
	}
	httpClient := client.HTTPClient()
	current := startURL

	for hop := 0; hop < StartURLRedirectHops; hop++ {
		if err := ctx.Err(); err != nil {
			return StartProbeResult{}, err
		}

		hopCtx, cancel := context.WithTimeout(ctx, StartURLProbeTimeout)
		req, reqErr := http.NewRequestWithContext(hopCtx, http.MethodHead, current, nil)
		if reqErr != nil {
			cancel()
			return StartProbeResult{URL: current}, nil
		}
		if err := prepareAuditRequest(req, cred, signer, ""); err != nil {
			cancel()
			return StartProbeResult{}, fmt.Errorf("audit probe: prepare request: %w", err)
		}

		resp, doErr := httpClient.Do(req)
		if doErr != nil {
			cancel()
			if ctx.Err() != nil {
				return StartProbeResult{}, ctx.Err()
			}
			if isNetguardBlockedErr(doErr) {
				return StartProbeResult{}, fmt.Errorf("%w: %v", domain.ErrBlockedTarget, doErr)
			}
			// Network timeout, HEAD rejection, or transport failure anchors to last validated URL.
			return StartProbeResult{URL: current}, nil
		}

		status := resp.StatusCode
		location := strings.TrimSpace(resp.Header.Get("Location"))
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}
		cancel()

		if status < 300 || status >= 400 || location == "" {
			return StartProbeResult{URL: current}, nil
		}

		baseURL, parseErr := url.Parse(current)
		if parseErr != nil {
			return StartProbeResult{URL: current}, nil
		}
		relURL, relErr := url.Parse(location)
		if relErr != nil {
			return StartProbeResult{URL: current}, nil
		}
		nextRaw := baseURL.ResolveReference(relURL).String()

		validatedNext, valErr := NormalizeAndValidateStartURL(ctx, nextRaw, allowLoopback, lookupHostIPs)
		if valErr != nil {
			if errors.Is(valErr, domain.ErrBlockedTarget) {
				return StartProbeResult{}, valErr
			}
			return StartProbeResult{}, fmt.Errorf("%w: redirect target rejected: %v", domain.ErrBlockedTarget, valErr)
		}
		current = validatedNext
	}

	return StartProbeResult{URL: current}, nil
}

// prepareAuditRequest applies canonical User-Agent, optional Accept header,
// host-scoped crawler credentials, and RFC 9421 signing whenever the signer is
// enabled; a credential and the signature coexist on the same request (Spec §4.2.4).
func prepareAuditRequest(
	req *http.Request,
	cred *domain.ResolvedCrawlerCredential,
	signer domain.RequestSigner,
	accept string,
) error {
	req.Header.Set("User-Agent", domain.AuditUserAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}

	if cred != nil && cred.ApplyToRequest != nil && req.URL != nil {
		if cred.Host == "" || strings.EqualFold(req.URL.Hostname(), cred.Host) {
			cred.ApplyToRequest(req)
		}
	}

	if signer != nil && signer.Enabled() {
		if err := signer.SignRequest(req); err != nil {
			return err
		}
	}
	return nil
}

func isNetguardBlockedErr(err error) bool {
	return errors.Is(err, netguard.ErrBlockedIP) ||
		errors.Is(err, netguard.ErrBlockedHost) ||
		errors.Is(err, netguard.ErrBlockedScheme)
}

func originOf(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	return scheme + "://" + formatHostPort(host, port)
}

func hostnameOfURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(parsed.Hostname()))
}
