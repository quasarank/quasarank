package testutil

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
)

// ErrEgressBlocked is returned when a test attempts outbound HTTP to a non-loopback host.
var ErrEgressBlocked = errors.New("testutil: outbound non-loopback HTTP egress blocked")

// scrubbedEnvPrefixes lists the environment variable families (matched on the
// upper-cased key) that RunMain unsets before any test runs: every first-party
// LAB_/QUASARANK_ setting plus every paid vendor credential family.
var scrubbedEnvPrefixes = []string{
	"LAB_", "QUASARANK_",
	"DATAFORSEO_", "TREG_", "OPENROUTER_", "DEEPSEEK_", "OPENAI_", "ANTHROPIC_",
	"CONTEXT_", "GOOGLE_", "PAGESPEED_", "INDEXNOW_",
}

// scrubbedEnvKeys lists exact keys (matched on the upper-cased key) that
// RunMain unsets in addition to the prefix families.
var scrubbedEnvKeys = []string{"DATABASE_URL"}

// preservedEnvKeys lists exact keys (matched on the upper-cased key) that
// survive the scrub even though they match a scrubbed family.
var preservedEnvKeys = []string{"QUASARANK_TEST_DATABASE_URL", "LAB_TEST_DATABASE_URL"}

// RunMain enforces fail-closed test isolation before executing m.Run().
func RunMain(m *testing.M) int {
	scrubEnv()
	installLoopbackOnlyTransport()
	return m.Run()
}

func scrubEnv() {
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if shouldScrubEnvKey(strings.ToUpper(key)) {
			_ = os.Unsetenv(key)
		}
	}
}

func shouldScrubEnvKey(upper string) bool {
	if slices.Contains(preservedEnvKeys, upper) {
		return false
	}
	if slices.Contains(scrubbedEnvKeys, upper) {
		return true
	}
	for _, prefix := range scrubbedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func installLoopbackOnlyTransport() {
	switch t := http.DefaultTransport.(type) {
	case *loopbackOnlyRoundTripper:
		return
	case *http.Transport:
		http.DefaultTransport = &loopbackOnlyRoundTripper{inner: t.Clone()}
	case nil:
		http.DefaultTransport = &loopbackOnlyRoundTripper{inner: &http.Transport{}}
	default:
		http.DefaultTransport = &loopbackOnlyRoundTripper{inner: t}
	}
}

type loopbackOnlyRoundTripper struct {
	inner http.RoundTripper
}

func (rt *loopbackOnlyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: missing request URL", ErrEgressBlocked)
	}
	host := req.URL.Hostname()
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("%w: %s", ErrEgressBlocked, req.URL.Host)
	}
	return rt.inner.RoundTrip(req)
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
