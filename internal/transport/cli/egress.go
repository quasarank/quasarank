package cli

import (
	"context"
	"net/netip"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

// loopbackOnlyMode reports whether outbound egress is restricted to loopback targets.
func loopbackOnlyMode(cfg config.Config) bool {
	return cfg.OutboundEgressMode == config.OutboundEgressLoopbackOnly
}

// buildOutboundNetGuard returns the guard for outbound HTTP and whether loopback targets are
// admitted. An injected client always wins; otherwise the egress mode selects the policy.
func buildOutboundNetGuard(cfg config.Config, injected *netguard.Client, opts ...netguard.Option) (client *netguard.Client, allowLoopback bool) {
	if injected != nil {
		return injected, true
	}
	if loopbackOnlyMode(cfg) {
		return netguard.NewLoopbackOnly(opts...), true
	}
	return netguard.New(opts...), false
}

// outboundLookupHostIPs returns the DNS-free host resolver for loopback_only mode, or nil when
// the default resolver applies (strict mode or an injected client).
func outboundLookupHostIPs(cfg config.Config, injected *netguard.Client) func(context.Context, string) ([]netip.Addr, error) {
	if injected == nil && loopbackOnlyMode(cfg) {
		return netguard.LoopbackOnlyLookupHostIPs
	}
	return nil
}

// newProviderRegistry builds the provider registry with the outbound guard selected by egress mode.
func newProviderRegistry(cfg config.Config, injected *netguard.Client, locals provider.LocalImplementations) (*provider.Registry, error) {
	ng, _ := buildOutboundNetGuard(cfg, injected, netguard.WithTimeout(time.Duration(cfg.APISwap.TimeoutMS)*time.Millisecond))
	return provider.NewRegistry(cfg.APISwap, locals, provider.WithNetGuardClient(ng))
}
