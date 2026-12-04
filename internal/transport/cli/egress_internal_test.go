package cli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

func modeCfg(mode string) config.Config {
	return config.Config{OutboundEgressMode: mode}
}

func okServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func getReq(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	return req
}

func TestBuildOutboundNetGuard_InjectedClientWinsInEveryMode(t *testing.T) {
	injected := netguard.NewTestClientAllowLoopback()
	for _, mode := range []string{"", config.OutboundEgressStrict, config.OutboundEgressLoopbackOnly} {
		got, allow := buildOutboundNetGuard(modeCfg(mode), injected)
		if got != injected || !allow {
			t.Fatalf("mode %q: got injected=%v allow=%v, want injected client and allow=true", mode, got == injected, allow)
		}
	}
}

func TestBuildOutboundNetGuard_LoopbackOnlyReachesLoopbackAndBlocksPublic(t *testing.T) {
	srv := okServer(t)
	client, allow := buildOutboundNetGuard(modeCfg(config.OutboundEgressLoopbackOnly), nil)
	if !allow {
		t.Fatal("allowLoopback = false, want true")
	}
	resp, _, err := client.DoLimited(getReq(t, srv.URL))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback GET: resp=%v err=%v", resp, err)
	}
	_, _, err = client.DoLimited(getReq(t, "https://example.com/"))
	if !errors.Is(err, netguard.ErrBlockedHost) {
		t.Fatalf("public GET err = %v, want ErrBlockedHost", err)
	}
}

func TestBuildOutboundNetGuard_StrictAndUnsetModesBlockLoopback(t *testing.T) {
	srv := okServer(t)
	for _, mode := range []string{"", config.OutboundEgressStrict} {
		client, allow := buildOutboundNetGuard(modeCfg(mode), nil)
		if allow {
			t.Fatalf("mode %q: allowLoopback = true, want false", mode)
		}
		_, _, err := client.DoLimited(getReq(t, srv.URL))
		if !errors.Is(err, netguard.ErrBlockedIP) {
			t.Fatalf("mode %q: err = %v, want ErrBlockedIP", mode, err)
		}
	}
}

func TestOutboundLookupHostIPs_OnlyForUninjectedLoopbackOnly(t *testing.T) {
	ctx := context.Background()
	f := outboundLookupHostIPs(modeCfg(config.OutboundEgressLoopbackOnly), nil)
	if f == nil {
		t.Fatal("loopback_only without injection returned nil lookup")
	}
	if _, err := f(ctx, "example.com"); !errors.Is(err, netguard.ErrBlockedHost) {
		t.Fatalf("example.com err = %v, want ErrBlockedHost", err)
	}
	ips, err := f(ctx, "127.0.0.1")
	if err != nil || len(ips) != 1 || ips[0] != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("127.0.0.1 = %v, %v", ips, err)
	}
	if outboundLookupHostIPs(modeCfg(config.OutboundEgressLoopbackOnly), netguard.NewTestClientAllowLoopback()) != nil {
		t.Fatal("injected client must disable the loopback lookup")
	}
	if outboundLookupHostIPs(modeCfg(config.OutboundEgressStrict), nil) != nil {
		t.Fatal("strict mode must not install a loopback lookup")
	}
}

func TestNewProviderRegistry_RemoteSlotFollowsEgressMode(t *testing.T) {
	var hits atomic.Int64
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer stub.Close()

	caps := config.DefaultConfig().APISwap.Capabilities
	caps[domain.CapSearchOpportunityScorer] = config.CapabilitySlotConfig{Mode: config.ModeRemoteAPI}
	score := func(mode string) error {
		cfg := modeCfg(mode)
		cfg.APISwap = config.APISwapConfig{
			BaseURL:        stub.URL,
			APIKey:         "k",
			TimeoutMS:      2000,
			FallbackPolicy: config.FallbackPolicyFailClosed,
			Capabilities:   caps,
		}
		reg, err := newProviderRegistry(cfg, nil, provider.LocalImplementations{})
		if err != nil {
			t.Fatalf("newProviderRegistry(%q): %v", mode, err)
		}
		_, err = reg.OpportunityScorer().Score(context.Background(), domain.OpportunityScoreRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com", Locale: "en-US"},
			Payload: domain.OpportunityScorePayload{
				Candidates: []domain.OpportunityCandidate{{URL: "https://example.com/pricing", Impressions: 1200}},
			},
		})
		return err
	}

	if err := score(config.OutboundEgressLoopbackOnly); !errors.Is(err, domain.ErrRemoteUnavailable) || hits.Load() != 1 {
		t.Fatalf("loopback_only: err=%v hits=%d, want ErrRemoteUnavailable and 1 hit", err, hits.Load())
	}
	hits.Store(0)
	if err := score(config.OutboundEgressStrict); !errors.Is(err, netguard.ErrBlockedIP) || hits.Load() != 0 {
		t.Fatalf("strict: err=%v hits=%d, want ErrBlockedIP and 0 hits", err, hits.Load())
	}
}
