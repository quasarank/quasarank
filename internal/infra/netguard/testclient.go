package netguard

import (
	"crypto/tls"
	"testing"
)

// NewTestClientAllowLoopback constructs a Client that permits loopback targets
// (127.0.0.0/8, ::1, localhost) exclusively for automated tests against local
// httptest servers. It panics when invoked outside of go test and continues to
// block non-HTTP schemes, non-loopback internal/metadata/CGNAT ranges,
// IPv4-mapped IPv6 addresses, automatic redirects, and oversized response bodies.
func NewTestClientAllowLoopback(opts ...Option) *Client {
	if !testing.Testing() {
		panic("netguard.NewTestClientAllowLoopback is test-only")
	}
	return newClient(policyTestLoopback, opts...)
}

// WithTestTLSConfig installs a cloned TLS client configuration (for example the
// trust roots of an httptest.NewTLSServer) on the guarded transport so tests can
// exercise real https:// hostnames over loopback. It panics outside of go test.
func WithTestTLSConfig(tlsCfg *tls.Config) Option {
	if !testing.Testing() {
		panic("netguard.WithTestTLSConfig is test-only")
	}
	return func(c *Client) {
		if tlsCfg != nil {
			c.tlsConfig = tlsCfg
		}
	}
}
