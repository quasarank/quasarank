package indexnow

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// errKeyRequired rejects verification before a key exists.
var errKeyRequired = fmt.Errorf("%w: Create the IndexNow key before verifying the key file.", domain.ErrValidation)

// VerifyHost probes https://{host}/{key}.txt (fetched from KeyFileOrigin(host))
// once, without following redirects, and classifies the answer into one of
// the seven Spec 6.2 states. It never returns an error: transport failures
// are states too.
func (s *Service) VerifyHost(ctx context.Context, host, key string) HostVerification {
	keyPath := "/" + url.PathEscape(key) + ".txt"
	res := HostVerification{Host: host, URL: "https://" + host + keyPath}
	res.Status = s.probeKeyFile(ctx, host, keyPath, key)
	res.Remediation = remediation(res.Status, host)
	return res
}

func (s *Service) probeKeyFile(ctx context.Context, host, keyPath, key string) string {
	origin := strings.TrimRight(s.keyFileOrigin(host), "/")
	target, err := url.Parse(origin + keyPath)
	if err != nil || target.Host == "" {
		return StateUnreachable
	}

	ctx, cancel := context.WithTimeout(ctx, s.verifyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return StateUnreachable
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "text/plain, */*")

	resp, body, err := s.http.DoLimited(req)
	if resp == nil {
		// No response: a timeout is inconclusive; everything else (netguard
		// SSRF rejection, DNS, refused connection, TLS) means the host could
		// not be reached.
		if err == nil || isTimeout(err) {
			return StateUnknown
		}
		return StateUnreachable
	}

	code := resp.StatusCode
	switch {
	case code >= 200 && code <= 299:
		// A stalled or oversized body read (netguard.ErrBodyTooLarge, or more
		// than KeyFileMaxBytes under a larger client cap) is inconclusive.
		// Only a 2xx needs the body; other statuses are classified alone.
		if err != nil || len(body) > KeyFileMaxBytes {
			return StateUnknown
		}
		if strings.TrimSpace(string(body)) == key {
			return StateFound
		}
		return StateWrongContent
	case code == http.StatusNotFound || code == http.StatusGone:
		return StateMissing
	case code >= 300 && code <= 399:
		return classifyRedirect(target, resp.Header.Get("Location"), keyPath)
	default:
		return StateUnknown
	}
}

// classifyRedirect separates "moved" (the exact key path on another
// host:port, D21) from every other redirect.
func classifyRedirect(requested *url.URL, location, keyPath string) string {
	if strings.TrimSpace(location) == "" {
		return StateRedirects
	}
	loc, err := url.Parse(location)
	if err != nil {
		return StateRedirects
	}
	dest := requested.ResolveReference(loc)
	if dest.Host == "" || dest.Path != keyPath {
		return StateRedirects
	}
	if strings.EqualFold(canonicalHostPort(dest), canonicalHostPort(requested)) {
		return StateRedirects
	}
	return StateMoved
}

// canonicalHostPort returns host:port with the scheme's default port filled in.
func canonicalHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		default:
			port = "443"
		}
	}
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), port)
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// remediation is the user-facing Spec 6.2 message for state on host; found
// carries none.
func remediation(state, host string) string {
	origin := "https://" + host
	switch state {
	case StateMissing:
		return "No key file at the root of " + origin + ". Upload it there, then try again."
	case StateWrongContent:
		return "The key file on " + origin + " should contain only the key."
	case StateMoved, StateRedirects:
		return "The key file on " + origin + " redirects. Upload it to " + origin + " itself."
	case StateUnreachable:
		return "Could not reach " + origin + " to verify the key file. Check DNS, TLS, and host availability, then try again."
	case StateUnknown:
		return "Key file check inconclusive (WAF, timeout, or server error); submission proceeds."
	default:
		return ""
	}
}

// VerifyProject checks the key file on the project's domain and, unless the
// domain already starts with "www.", on "www." + domain, concurrently. The
// project needs a domain and an existing key; verification never creates one.
func (s *Service) VerifyProject(ctx context.Context, projectID uuid.UUID) (VerifyResult, error) {
	pk, err := s.keys.GetProjectKey(ctx, projectID)
	if err != nil {
		return VerifyResult{}, err
	}
	projectDomain := normalizeDomain(pk.Domain)
	if projectDomain == "" {
		return VerifyResult{}, errDomainRequired
	}
	if pk.Key == "" {
		return VerifyResult{}, errKeyRequired
	}

	hosts := projectHosts(projectDomain)
	out := make([]HostVerification, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() {
			out[i] = s.VerifyHost(ctx, host, pk.Key)
		})
	}
	wg.Wait()
	return VerifyResult{Domain: pk.Domain, Key: pk.Key, Hosts: out}, nil
}

// projectHosts is [domain, "www."+domain], or just [domain] when it already
// starts with "www.".
func projectHosts(projectDomain string) []string {
	if strings.HasPrefix(projectDomain, "www.") {
		return []string{projectDomain}
	}
	return []string{projectDomain, "www." + projectDomain}
}
