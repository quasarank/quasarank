package netguard

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// loopbackOnlySuffix is appended to every loopback-only rejection message.
const loopbackOnlySuffix = " (outbound egress mode loopback_only)"

// NewLoopbackOnly constructs the production-safe hermetic client behind
// QUASARANK_OUTBOUND_EGRESS_MODE=loopback_only. It admits only plain loopback
// targets (127.0.0.0/8, ::1, localhost and *.localhost), rejects zoned and
// IPv4-mapped loopback, never sends a DNS query, and refuses non-loopback
// dials even when options inject a resolver or dialer. Every rejection wraps
// ErrBlockedHost or ErrBlockedIP and mentions loopback_only.
func NewLoopbackOnly(opts ...Option) *Client {
	return newClient(policyLoopbackOnly, opts...)
}

func isPlainLoopback(addr netip.Addr) bool {
	return addr.IsValid() && addr.Zone() == "" && !addr.Is4In6() && addr.IsLoopback()
}

func cleanHost(host string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
}

// loopbackOnlyResolver answers localhost and *.localhost without DNS and
// refuses every other name with ErrBlockedHost.
type loopbackOnlyResolver struct{}

func (loopbackOnlyResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	clean := cleanHost(host)
	if !isLocalhostName(clean) {
		return nil, fmt.Errorf("%w: lookup %s%s", ErrBlockedHost, host, loopbackOnlySuffix)
	}
	return localhostOnlyResolver{}.LookupNetIP(ctx, network, clean)
}

// LoopbackOnlyLookupHostIPs resolves host under the loopback_only policy without DNS. It has
// the same shape as audit.ServiceOptions.LookupHostIPs.
func LoopbackOnlyLookupHostIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	clean := cleanHost(host)
	if addr, err := netip.ParseAddr(clean); err == nil {
		if !isPlainLoopback(addr) {
			return nil, fmt.Errorf("%w: %s%s", ErrBlockedIP, addr, loopbackOnlySuffix)
		}
		return []netip.Addr{addr}, nil
	}
	return loopbackOnlyResolver{}.LookupNetIP(ctx, "ip", clean)
}

// loopbackOnlyModeDial wraps dial so it refuses every address that is not a
// plain loopback IP literal.
func loopbackOnlyModeDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: %s%s", ErrBlockedHost, addr, loopbackOnlySuffix)
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !isPlainLoopback(ip) {
			return nil, fmt.Errorf("%w: %s%s", ErrBlockedIP, addr, loopbackOnlySuffix)
		}
		return dial(ctx, network, addr)
	}
}
