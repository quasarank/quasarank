package audit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

func TestNormalizeAndValidateStartURL_LoopbackOnlyLookupAcceptsLoopbackTargets(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t)
	for _, raw := range []string{
		"http://127.0.0.1:7819/",
		"http://localhost:7819/docs",
		"http://[::1]:7819/",
		"http://app.localhost/",
	} {
		if _, err := NormalizeAndValidateStartURL(ctx, raw, true, netguard.LoopbackOnlyLookupHostIPs); err != nil {
			t.Errorf("%s: unexpected error %v", raw, err)
		}
	}
}

func TestNormalizeAndValidateStartURL_LoopbackOnlyLookupBlocksNonLoopbackTargets(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t)
	cases := []struct {
		raw       string
		wantLabel bool
	}{
		{"http://93.184.216.34/", true},
		{"https://example.com/", true},
		{"http://localhost.example.com/", true},
		{"http://10.0.0.1/", false},
		{"http://169.254.169.254/", false},
		{"http://[::ffff:127.0.0.1]/", false},
	}
	for _, tc := range cases {
		_, err := NormalizeAndValidateStartURL(ctx, tc.raw, true, netguard.LoopbackOnlyLookupHostIPs)
		if !errors.Is(err, domain.ErrBlockedTarget) {
			t.Errorf("%s: err = %v, want ErrBlockedTarget", tc.raw, err)
			continue
		}
		if tc.wantLabel && !strings.Contains(err.Error(), "loopback_only") {
			t.Errorf("%s: error %q lacks loopback_only", tc.raw, err)
		}
	}
}

func TestNormalizeAndValidateStartURL_GenericLookupErrorsStayIgnored(t *testing.T) {
	t.Parallel()
	lookup := func(_ context.Context, _ string) ([]netip.Addr, error) { return nil, errors.New("dns timeout") }
	got, err := NormalizeAndValidateStartURL(t.Context(), "https://public.example/x", false, lookup)
	if err != nil || got != "https://public.example/x" {
		t.Fatalf("got %q, %v; want accepted", got, err)
	}
}

func TestResolveStartURLRedirects_LoopbackOnlyBlocksRedirectOffLoopback(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/to-ip", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://93.184.216.34/", http.StatusFound)
	})
	mux.HandleFunc("/to-name", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, path := range []string{"/to-ip", "/to-name"} {
		_, err := ResolveStartURLRedirects(ctx, netguard.NewLoopbackOnly(), srv.URL+path, true,
			netguard.LoopbackOnlyLookupHostIPs, nil, nil)
		if !errors.Is(err, domain.ErrBlockedTarget) {
			t.Errorf("%s: err = %v, want ErrBlockedTarget", path, err)
		}
	}
}

func loopbackProviderRunner(srv *dummyvendor.Server, loopbackOnly bool) *DefaultLighthouseRunner {
	return NewLighthouseRunner(LighthouseRunnerOptions{
		LoopbackOnly:      loopbackOnly,
		PageSpeedEndpoint: srv.URL() + "/pagespeedonline/v5/runPagespeed",
		DataForSEOBaseURL: srv.URL(),
		TregBaseURL:       srv.URL() + "/call/dataforseo",
	})
}

func TestLighthouseRunner_LoopbackOnlyDefaultClientReachesLoopbackProviders(t *testing.T) {
	t.Parallel()
	srv := dummyvendor.New(t)
	srv.Enqueue(dummyvendor.Load(t, "pagespeed", "ok-200"))
	srv.Enqueue(dummyvendor.Load(t, "dataforseo", "ok-200"))
	srv.Enqueue(dummyvendor.Load(t, "treg", "ok-200"))
	runner := loopbackProviderRunner(srv, true)
	ctx := t.Context()

	psi := &lighthousePhaseRun{r: runner, cfg: config.Config{External: config.ExternalConfig{
		PageSpeed: config.PageSpeedConfig{APIKey: goldenPSIKey}}}}
	if raw, err := psi.runPageSpeed(ctx, "http://127.0.0.1:7819/", "mobile"); err != nil || len(raw) == 0 {
		t.Fatalf("runPageSpeed: raw=%d err=%v", len(raw), err)
	}
	dfs := &lighthousePhaseRun{r: runner, cfg: config.Config{External: config.ExternalConfig{
		DataForSEO: config.DataForSEOConfig{Login: goldenDFSLogin, Password: goldenDFSPass}}}}
	if _, err := dfs.runDataForSEO(ctx, "http://127.0.0.1:7819/", "desktop"); err != nil {
		t.Fatalf("runDataForSEO direct: %v", err)
	}
	treg := &lighthousePhaseRun{r: runner, cfg: config.Config{External: config.ExternalConfig{
		Treg: config.TregConfig{Token: goldenTregToken}}}}
	if _, err := treg.runDataForSEO(ctx, "http://127.0.0.1:7819/", "desktop"); err != nil {
		t.Fatalf("runDataForSEO treg: %v", err)
	}
	srv.AssertPositiveCallBudget(t, 1)
}

func TestLighthouseRunner_StrictDefaultClientRejectsLoopbackProviders(t *testing.T) {
	t.Parallel()
	srv := dummyvendor.New(t)
	srv.Enqueue(dummyvendor.Load(t, "pagespeed", "ok-200"))
	runner := loopbackProviderRunner(srv, false)
	p := &lighthousePhaseRun{r: runner, cfg: config.Config{External: config.ExternalConfig{
		PageSpeed: config.PageSpeedConfig{APIKey: goldenPSIKey}}}}
	_, err := p.runPageSpeed(t.Context(), "http://127.0.0.1:7819/", "mobile")
	if !errors.Is(err, netguard.ErrBlockedIP) {
		t.Fatalf("err = %v, want ErrBlockedIP", err)
	}
	if n := len(srv.Calls()); n != 0 {
		t.Fatalf("vendor calls = %d, want 0", n)
	}
}

func TestLighthouseRunner_LoopbackOnlyBlocksPublicVendorDefaults(t *testing.T) {
	t.Parallel()
	runner := NewLighthouseRunner(LighthouseRunnerOptions{LoopbackOnly: true})
	p := &lighthousePhaseRun{r: runner, cfg: config.Config{External: config.ExternalConfig{
		PageSpeed:  config.PageSpeedConfig{APIKey: goldenPSIKey},
		DataForSEO: config.DataForSEOConfig{Login: goldenDFSLogin, Password: goldenDFSPass},
	}}}
	ctx := failOnRealDNS(t)
	_, errPSI := p.runPageSpeed(ctx, "http://127.0.0.1:7819/", "mobile")
	_, errDFS := p.runDataForSEO(ctx, "http://127.0.0.1:7819/", "desktop")
	for name, err := range map[string]error{"pagespeed": errPSI, "dataforseo": errDFS} {
		if !errors.Is(err, netguard.ErrBlockedHost) {
			t.Errorf("%s: err = %v, want ErrBlockedHost", name, err)
			continue
		}
		if !strings.Contains(err.Error(), "loopback_only") {
			t.Errorf("%s: error %q lacks loopback_only", name, err)
		}
		for _, secret := range []string{goldenPSIKey, goldenDFSPass} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error leaks credential", name)
			}
		}
	}
}

func TestLighthouseRunner_LoopbackOnlyNeverSelectsLocalChrome(t *testing.T) {
	t.Parallel()
	lookPath := func(name string) (string, error) { return "/fake/bin/" + name, nil }
	withKey := config.Config{External: config.ExternalConfig{PageSpeed: config.PageSpeedConfig{APIKey: goldenPSIKey}}}

	open := NewLighthouseRunner(LighthouseRunnerOptions{Config: withKey, LookPath: lookPath})
	if got := open.ProviderName(); got != "local_chrome" {
		t.Fatalf("strict ProviderName = %q, want local_chrome", got)
	}
	lo := NewLighthouseRunner(LighthouseRunnerOptions{Config: withKey, LookPath: lookPath, LoopbackOnly: true})
	if got := lo.ProviderName(); got != "pagespeed" {
		t.Fatalf("loopback ProviderName = %q, want pagespeed", got)
	}
	empty := NewLighthouseRunner(LighthouseRunnerOptions{LookPath: lookPath, LoopbackOnly: true})
	if got := empty.ProviderName(); got != "none" || empty.Available() {
		t.Fatalf("empty cfg: ProviderName=%q Available=%v, want none/false", got, empty.Available())
	}
}
