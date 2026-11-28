package netguard_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

type fakeResolver struct {
	mu      sync.Mutex
	records map[string][]netip.Addr
	queries []string
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, host)
	if addrs, ok := r.records[host]; ok {
		out := make([]netip.Addr, len(addrs))
		copy(out, addrs)
		return out, nil
	}
	return nil, fmt.Errorf("fake resolver: host not found: %s", host)
}

func (r *fakeResolver) Queries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.queries))
	copy(out, r.queries)
	return out
}

func TestValidateAddr_BlocksAllInternalRanges(t *testing.T) {
	t.Parallel()

	blocked := []struct {
		name string
		raw  string
	}{
		{name: "unspecified_v4", raw: "0.0.0.0"},
		{name: "this_network_v4", raw: "0.1.2.3"},
		{name: "loopback_v4", raw: "127.0.0.1"},
		{name: "private_10", raw: "10.0.0.1"},
		{name: "private_172", raw: "172.16.5.4"},
		{name: "private_192", raw: "192.168.1.1"},
		{name: "cgnat_rfc6598", raw: "100.64.0.1"},
		{name: "cloud_metadata", raw: "169.254.169.254"},
		{name: "loopback_v6", raw: "::1"},
		{name: "link_local_v6", raw: "fe80::1"},
		{name: "link_local_v6_zoned", raw: "fe80::1%eth0"},
		{name: "unique_local_v6", raw: "fc00::1"},
		{name: "mapped_loopback", raw: "::ffff:127.0.0.1"},
		{name: "mapped_metadata", raw: "::ffff:169.254.169.254"},
		{name: "mapped_private_10", raw: "::ffff:10.0.0.5"},
		{name: "mapped_cgnat", raw: "::ffff:100.64.0.1"},
		{name: "mapped_this_network", raw: "::ffff:0.1.2.3"},
		{name: "unspecified_v6", raw: "::"},
		{name: "multicast_v4", raw: "224.0.0.1"},
		{name: "multicast_v6", raw: "ff02::1"},
		{name: "limited_broadcast", raw: "255.255.255.255"},
	}

	for _, tc := range blocked {
		tc := tc
		t.Run("block_"+tc.name, func(t *testing.T) {
			t.Parallel()
			addr := netip.MustParseAddr(tc.raw)
			err := netguard.ValidateAddr(addr)
			if !errors.Is(err, netguard.ErrBlockedIP) {
				t.Fatalf("ValidateAddr(%s) = %v, want ErrBlockedIP", tc.raw, err)
			}
		})
	}

	t.Run("block_invalid_zero_addr", func(t *testing.T) {
		t.Parallel()
		err := netguard.ValidateAddr(netip.Addr{})
		if !errors.Is(err, netguard.ErrBlockedIP) {
			t.Fatalf("ValidateAddr(invalid) = %v, want ErrBlockedIP", err)
		}
	})

	allowed := []struct {
		name string
		raw  string
	}{
		{name: "public_v4", raw: "93.184.216.34"},
		{name: "public_v6", raw: "2606:2800:220:1:248:1893:25c8:1946"},
	}

	for _, tc := range allowed {
		tc := tc
		t.Run("allow_"+tc.name, func(t *testing.T) {
			t.Parallel()
			addr := netip.MustParseAddr(tc.raw)
			if err := netguard.ValidateAddr(addr); err != nil {
				t.Fatalf("ValidateAddr(%s) = %v, want nil", tc.raw, err)
			}
		})
	}
}

func TestGuard_RejectsNonHTTPSchemesAndLocalhost(t *testing.T) {
	t.Parallel()

	var dialCalls atomic.Int32
	client := netguard.New(
		netguard.WithDialContext(func(_ context.Context, _, addr string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, fmt.Errorf("unexpected dial attempt to %s", addr)
		}),
	)

	cases := []struct {
		name    string
		rawURL  string
		wantErr error
	}{
		{name: "file_scheme", rawURL: "file:///etc/passwd", wantErr: netguard.ErrBlockedScheme},
		{name: "gopher_scheme", rawURL: "gopher://127.0.0.1/", wantErr: netguard.ErrBlockedScheme},
		{name: "ftp_scheme", rawURL: "ftp://example.com/", wantErr: netguard.ErrBlockedScheme},
		{name: "localhost", rawURL: "http://localhost/x", wantErr: netguard.ErrBlockedHost},
		{name: "sub_localhost", rawURL: "http://api.localhost/x", wantErr: netguard.ErrBlockedHost},
		{name: "localhost_trailing_dot", rawURL: "http://LOCALHOST./x", wantErr: netguard.ErrBlockedHost},
		{name: "loopback_ipv4", rawURL: "http://127.0.0.1/x", wantErr: netguard.ErrBlockedIP},
		{name: "loopback_ipv6", rawURL: "http://[::1]/x", wantErr: netguard.ErrBlockedIP},
		{name: "metadata_ip", rawURL: "http://169.254.169.254/latest/meta-data/", wantErr: netguard.ErrBlockedIP},
	}

	for _, tc := range cases {
		tc := tc
		t.Run("DoLimited_"+tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, tc.rawURL, nil)
			if err != nil {
				t.Fatalf("NewRequest(%q) failed: %v", tc.rawURL, err)
			}
			resp, body, err := client.DoLimited(req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("DoLimited(%q) err = %v, want %v (resp=%v body=%q)", tc.rawURL, err, tc.wantErr, resp, string(body))
			}
			if resp != nil {
				t.Fatalf("DoLimited(%q) returned non-nil resp on blocked request", tc.rawURL)
			}
		})

		t.Run("HTTPClient_"+tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, tc.rawURL, nil)
			if err != nil {
				t.Fatalf("NewRequest(%q) failed: %v", tc.rawURL, err)
			}
			resp, err := client.HTTPClient().Do(req)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("HTTPClient().Do(%q) err = %v, want %v", tc.rawURL, err, tc.wantErr)
			}
		})
	}

	if got := dialCalls.Load(); got != 0 {
		t.Fatalf("dial was called %d times for blocked requests, want 0", got)
	}
}

func TestGuard_MultiRecordDNSSplitBlocksEntireRequest(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		host  string
		addrs []netip.Addr
	}{
		{
			name: "public_and_cloud_metadata",
			host: "split-meta.example",
			addrs: []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("169.254.169.254"),
			},
		},
		{
			name: "public_and_ipv4_mapped_loopback",
			host: "split-mapped.example",
			addrs: []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("::ffff:127.0.0.1"),
			},
		},
		{
			name: "metadata_first_then_public",
			host: "split-reverse.example",
			addrs: []netip.Addr{
				netip.MustParseAddr("169.254.169.254"),
				netip.MustParseAddr("93.184.216.34"),
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var dialCalled atomic.Bool
			resolver := &fakeResolver{
				records: map[string][]netip.Addr{
					tc.host: tc.addrs,
				},
			}
			client := netguard.New(
				netguard.WithResolver(resolver),
				netguard.WithDialContext(func(_ context.Context, _, addr string) (net.Conn, error) {
					dialCalled.Store(true)
					return nil, fmt.Errorf("dial should never be invoked, got %s", addr)
				}),
			)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+tc.host+"/probe", nil)
			if err != nil {
				t.Fatalf("NewRequest failed: %v", err)
			}

			resp, body, err := client.DoLimited(req)
			if !errors.Is(err, netguard.ErrBlockedIP) {
				t.Fatalf("DoLimited err = %v, want ErrBlockedIP (resp=%v body=%q)", err, resp, string(body))
			}
			if dialCalled.Load() {
				t.Fatalf("dial was invoked despite blocked IP in multi-record DNS response")
			}
		})
	}
}

func TestGuard_IPPinningDialsResolvedIPAndDisablesRedirects(t *testing.T) {
	t.Parallel()

	t.Run("disables_file_redirect", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		}))
		defer srv.Close()

		client := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(128))
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/redir-file", nil)
		if err != nil {
			t.Fatalf("NewRequest failed: %v", err)
		}

		resp, _, err := client.DoLimited(req)
		if err != nil {
			t.Fatalf("DoLimited returned unexpected error: %v", err)
		}
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusFound)
		}
		if got := resp.Header.Get("Location"); got != "file:///etc/passwd" {
			t.Fatalf("Location = %q, want %q", got, "file:///etc/passwd")
		}
	})

	t.Run("disables_internal_http_redirect", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:7810/secret", http.StatusFound)
		}))
		defer srv.Close()

		client := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(128))
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/redir-internal", nil)
		if err != nil {
			t.Fatalf("NewRequest failed: %v", err)
		}

		resp, _, err := client.DoLimited(req)
		if err != nil {
			t.Fatalf("DoLimited returned unexpected error: %v", err)
		}
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusFound)
		}
		if got := resp.Header.Get("Location"); got != "http://127.0.0.1:7810/secret" {
			t.Fatalf("Location = %q, want %q", got, "http://127.0.0.1:7810/secret")
		}
	})

	t.Run("ip_pinning_dials_literal_ip_never_hostname", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("pinned-ok"))
		}))
		defer srv.Close()

		parsed, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", srv.URL, err)
		}
		_, port, err := net.SplitHostPort(parsed.Host)
		if err != nil {
			t.Fatalf("SplitHostPort(%q) failed: %v", parsed.Host, err)
		}

		resolver := &fakeResolver{
			records: map[string][]netip.Addr{
				"pin-test.example": {netip.MustParseAddr("127.0.0.1")},
			},
		}

		var mu sync.Mutex
		var dialedAddr string
		baseDialer := &net.Dialer{Timeout: 5 * time.Second}

		client := netguard.NewTestClientAllowLoopback(
			netguard.WithResolver(resolver),
			netguard.WithDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
				mu.Lock()
				dialedAddr = addr
				mu.Unlock()
				return baseDialer.DialContext(ctx, network, addr)
			}),
		)

		targetURL := fmt.Sprintf("http://pin-test.example:%s/ping", port)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetURL, nil)
		if err != nil {
			t.Fatalf("NewRequest failed: %v", err)
		}

		resp, body, err := client.DoLimited(req)
		if err != nil {
			t.Fatalf("DoLimited failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, http.StatusOK)
		}
		if string(body) != "pinned-ok" {
			t.Fatalf("body = %q, want %q", string(body), "pinned-ok")
		}

		wantDialed := net.JoinHostPort("127.0.0.1", port)
		mu.Lock()
		gotDialed := dialedAddr
		mu.Unlock()
		if gotDialed != wantDialed {
			t.Fatalf("dialedAddr = %q, want %q (must dial literal resolved IP, never hostname)", gotDialed, wantDialed)
		}
	})

	t.Run("test_client_still_blocks_non_loopback_internal_and_non_http", func(t *testing.T) {
		t.Parallel()
		var dialCalls atomic.Int32
		client := netguard.NewTestClientAllowLoopback(
			netguard.WithDialContext(func(_ context.Context, _, addr string) (net.Conn, error) {
				dialCalls.Add(1)
				return nil, fmt.Errorf("unexpected dial to %s", addr)
			}),
		)

		blocked := []struct {
			rawURL  string
			wantErr error
		}{
			{rawURL: "http://169.254.169.254/latest/meta-data/", wantErr: netguard.ErrBlockedIP},
			{rawURL: "http://10.0.0.1/internal", wantErr: netguard.ErrBlockedIP},
			{rawURL: "http://100.64.0.1/cgnat", wantErr: netguard.ErrBlockedIP},
			{rawURL: "http://[::ffff:127.0.0.1]/mapped", wantErr: netguard.ErrBlockedIP},
			{rawURL: "file:///etc/passwd", wantErr: netguard.ErrBlockedScheme},
		}

		for _, tc := range blocked {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, tc.rawURL, nil)
			if err != nil {
				t.Fatalf("NewRequest(%q) failed: %v", tc.rawURL, err)
			}
			_, _, err = client.DoLimited(req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewTestClientAllowLoopback.DoLimited(%q) err = %v, want %v", tc.rawURL, err, tc.wantErr)
			}
		}

		if got := dialCalls.Load(); got != 0 {
			t.Fatalf("dialCalls = %d, want 0", got)
		}
	})
}

func TestGuard_EnforcesMaxBodyBytesCap(t *testing.T) {
	t.Parallel()

	t.Run("rejects_512_byte_stream_at_64_byte_cap_and_stops_after_65_bytes", func(t *testing.T) {
		t.Parallel()

		payload := bytes.Repeat([]byte("x"), 512)
		var serverBytesWritten atomic.Int64
		var serverTimedOut atomic.Bool
		handlerDone := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(handlerDone)
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "flusher unavailable", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)

			// Send exactly 64 + 1 bytes and flush; if DoLimited tries to read byte 66,
			// it would block until the fallback timer fires.
			n, err := w.Write(payload[:65])
			serverBytesWritten.Add(int64(n))
			if err != nil {
				return
			}
			flusher.Flush()

			select {
			case <-r.Context().Done():
				// Client closed connection after reading 64 + 1 bytes.
			case <-time.After(2 * time.Second):
				serverTimedOut.Store(true)
				n2, _ := w.Write(payload[65:])
				serverBytesWritten.Add(int64(n2))
				flusher.Flush()
			}
		}))
		defer srv.Close()

		client := netguard.NewTestClientAllowLoopback(
			netguard.WithMaxBodyBytes(64),
			netguard.WithTimeout(5*time.Second),
		)

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/stream", nil)
		if err != nil {
			t.Fatalf("NewRequest failed: %v", err)
		}

		resp, body, err := client.DoLimited(req)
		if !errors.Is(err, netguard.ErrBodyTooLarge) {
			t.Fatalf("DoLimited err = %v, want ErrBodyTooLarge", err)
		}
		if resp == nil {
			t.Fatalf("DoLimited returned nil resp on ErrBodyTooLarge, want non-nil resp")
		}
		if body != nil {
			t.Fatalf("DoLimited returned non-nil body (%d bytes) on ErrBodyTooLarge, want nil", len(body))
		}

		select {
		case <-handlerDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("server handler did not observe client disconnect")
		}

		if serverTimedOut.Load() {
			t.Fatalf("client attempted to read past 64 + 1 bytes (server fallback timer fired)")
		}
		if got := serverBytesWritten.Load(); got != 65 {
			t.Fatalf("serverBytesWritten = %d, want 65 (64 + 1)", got)
		}
	})

	t.Run("rejects_full_512_byte_response", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 512))
		}))
		defer srv.Close()

		client := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(64))
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/full", nil)
		if err != nil {
			t.Fatalf("NewRequest failed: %v", err)
		}

		resp, body, err := client.DoLimited(req)
		if !errors.Is(err, netguard.ErrBodyTooLarge) {
			t.Fatalf("DoLimited err = %v, want ErrBodyTooLarge", err)
		}
		if resp == nil || body != nil {
			t.Fatalf("DoLimited got resp=%v body=%v, want non-nil resp and nil body", resp, body)
		}
	})

	t.Run("allows_exact_64_byte_response", func(t *testing.T) {
		t.Parallel()
		want := bytes.Repeat([]byte("b"), 64)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(want)
		}))
		defer srv.Close()

		client := netguard.NewTestClientAllowLoopback(netguard.WithMaxBodyBytes(64))
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/exact", nil)
		if err != nil {
			t.Fatalf("NewRequest failed: %v", err)
		}

		resp, body, err := client.DoLimited(req)
		if err != nil {
			t.Fatalf("DoLimited failed for exact limit body: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("StatusCode = %d, want 200", resp.StatusCode)
		}
		if !bytes.Equal(body, want) {
			t.Fatalf("body len=%d mismatch", len(body))
		}
	})
}

func TestWithTestTLSConfig_TrustsTestServerForMappedHostname(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("host=" + r.Host))
	}))
	// The untrusted-client handshake below is expected to fail; keep test output clean.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener addr: %v", err)
	}
	resolver := &fakeResolver{records: map[string][]netip.Addr{
		"example.com": {netip.MustParseAddr("127.0.0.1")},
	}}
	target := "https://example.com:" + port + "/"

	// Without the injected trust root the TLS handshake fails (unknown authority).
	plain := netguard.NewTestClientAllowLoopback(netguard.WithResolver(resolver))
	req, _ := http.NewRequest(http.MethodGet, target, nil)
	if _, _, err := plain.DoLimited(req); err == nil {
		t.Fatal("expected TLS verification failure without WithTestTLSConfig")
	}

	tlsCfg := srv.Client().Transport.(*http.Transport).TLSClientConfig
	trusted := netguard.NewTestClientAllowLoopback(
		netguard.WithResolver(resolver),
		netguard.WithTestTLSConfig(tlsCfg),
	)
	req, _ = http.NewRequest(http.MethodGet, target, nil)
	resp, body, err := trusted.DoLimited(req)
	if err != nil {
		t.Fatalf("DoLimited with WithTestTLSConfig failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "host=example.com:"+port {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, body)
	}
}

func TestNewClient_DefaultDialerRefusesNonLoopbackUnderGoTest(t *testing.T) {
	t.Parallel()
	resolver := &fakeResolver{records: map[string][]netip.Addr{
		"public.example": {netip.MustParseAddr("93.184.216.34")},
		"mapped.example": {netip.MustParseAddr("::ffff:93.184.216.34")},
	}}
	clients := map[string]*netguard.Client{
		"production New":       netguard.New(netguard.WithResolver(resolver)),
		"loopback test client": netguard.NewTestClientAllowLoopback(netguard.WithResolver(resolver)),
	}
	for name, client := range clients {
		for _, host := range []string{"public.example", "mapped.example"} {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+host+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := client.DoLimited(req); !errors.Is(err, netguard.ErrTestEgressBlocked) {
				t.Fatalf("%s %s: err = %v, want ErrTestEgressBlocked", name, host, err)
			}
		}
	}
}

func TestNewClient_DefaultResolverRefusesPublicNamesUnderGoTest(t *testing.T) {
	t.Parallel()
	// No WithResolver: the default resolver must refuse before any DNS query.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://public.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := netguard.New().DoLimited(req); !errors.Is(err, netguard.ErrTestEgressBlocked) {
		t.Fatalf("err = %v, want ErrTestEgressBlocked (no real DNS lookup)", err)
	}
}

// failOnRealDNS returns ctx carrying an httptrace hook that fails t as soon as
// a real net.Resolver starts a lookup. The hook runs synchronously on the
// calling goroutine before any query is sent, so t.Fatalf stops the lookup.
func failOnRealDNS(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			t.Fatalf("real DNS lookup started for %q", info.Host)
		},
	})
}

func TestDefaultResolver_RefusesPublicNamesUnderGoTest(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t, context.Background())
	for _, host := range []string{"public.example", "example.com", "localhost.example"} {
		addrs, err := netguard.DefaultResolver().LookupNetIP(ctx, "ip", host)
		if !errors.Is(err, netguard.ErrTestEgressBlocked) {
			t.Fatalf("DefaultResolver().LookupNetIP(%q) = %v, %v; want ErrTestEgressBlocked", host, addrs, err)
		}
	}
}

func TestDefaultResolver_AnswersLocalhostNamesWithoutDNSUnderGoTest(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t, context.Background())
	v4 := netip.MustParseAddr("127.0.0.1")
	v6 := netip.MustParseAddr("::1")
	cases := []struct {
		host, network string
		want          []netip.Addr
	}{
		{"localhost", "ip", []netip.Addr{v4, v6}},
		{"app.localhost", "ip", []netip.Addr{v4, v6}},
		{"LOCALHOST.", "ip", []netip.Addr{v4, v6}},
		{"app.localhost", "ip4", []netip.Addr{v4}},
		{"localhost", "ip6", []netip.Addr{v6}},
	}
	for _, tc := range cases {
		got, err := netguard.DefaultResolver().LookupNetIP(ctx, tc.network, tc.host)
		if err != nil {
			t.Fatalf("DefaultResolver().LookupNetIP(%q, %q) error: %v", tc.network, tc.host, err)
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Fatalf("DefaultResolver().LookupNetIP(%q, %q) = %v, want %v", tc.network, tc.host, got, tc.want)
		}
	}
}

func TestNewTestClientAllowLoopback_DefaultResolverReachesLocalhostNames(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// No WithResolver: the default resolver must answer localhost names itself.
	client := netguard.NewTestClientAllowLoopback()
	for _, host := range []string{"localhost", "app.localhost"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+host+":"+port+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, body, err := client.DoLimited(req)
		if err != nil {
			t.Fatalf("GET %s: %v", req.URL, err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("GET %s: status=%d body=%q", req.URL, resp.StatusCode, body)
		}
	}
}
