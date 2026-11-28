package netguard_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quasarank/quasarank/internal/infra/netguard"
)

func newOKServer(t *testing.T, body string) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return srv, u.Port()
}

func TestNewLoopbackOnly_ReachesLoopbackTargets(t *testing.T) {
	t.Parallel()
	_, port := newOKServer(t, "ok")
	client := netguard.NewLoopbackOnly()
	for _, host := range []string{"127.0.0.1", "localhost", "app.localhost", "LOCALHOST."} {
		req, err := http.NewRequest(http.MethodGet, "http://"+host+":"+port+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, body, err := client.DoLimited(req)
		if err != nil {
			t.Fatalf("DoLimited(%s): %v", host, err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("DoLimited(%s) = %d %q", host, resp.StatusCode, body)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+port+"/", nil)
	resp, err := client.HTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPClient status = %d", resp.StatusCode)
	}
}

func TestNewLoopbackOnly_BlocksNonLoopbackBeforeResolveOrDial(t *testing.T) {
	t.Parallel()
	resolver := &fakeResolver{}
	var dials atomic.Int32
	client := netguard.NewLoopbackOnly(
		netguard.WithResolver(resolver),
		netguard.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("dial attempted")
		}),
	)
	cases := []struct {
		url  string
		want error
	}{
		{"http://93.184.216.34/", netguard.ErrBlockedIP}, {"http://10.0.0.1/", netguard.ErrBlockedIP},
		{"http://172.16.0.1/", netguard.ErrBlockedIP}, {"http://192.168.1.1/", netguard.ErrBlockedIP},
		{"http://169.254.169.254/latest/meta-data", netguard.ErrBlockedIP}, {"http://100.64.0.1/", netguard.ErrBlockedIP},
		{"http://224.0.0.1/", netguard.ErrBlockedIP}, {"http://0.0.0.0:8080/", netguard.ErrBlockedIP},
		{"http://[::]/", netguard.ErrBlockedIP}, {"http://[::ffff:127.0.0.1]/", netguard.ErrBlockedIP},
		{"http://[fe80::1%25eth0]/", netguard.ErrBlockedIP},
		{"https://example.com/", netguard.ErrBlockedHost}, {"http://localhost.example.com/", netguard.ErrBlockedHost},
		{"http://127.0.0.1.nip.io/", netguard.ErrBlockedHost}, {"http://127.1/", netguard.ErrBlockedHost},
		{"http://2130706433/", netguard.ErrBlockedHost}, {"http://0x7f.0.0.1/", netguard.ErrBlockedHost},
		{"ftp://127.0.0.1/", netguard.ErrBlockedScheme},
	}
	check := func(t *testing.T, how, target string, want, err error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("%s %s: err = %v, want %v", how, target, err, want)
		}
		if want != netguard.ErrBlockedScheme && !strings.Contains(err.Error(), "loopback_only") {
			t.Fatalf("%s %s: error %q lacks loopback_only", how, target, err)
		}
	}
	for _, tc := range cases {
		req, err := http.NewRequest(http.MethodGet, tc.url, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		_, _, err = client.DoLimited(req)
		check(t, "DoLimited", tc.url, tc.want, err)

		resp, err := client.HTTPClient().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		check(t, "HTTPClient.Do", tc.url, tc.want, err)
	}
	if q := resolver.Queries(); len(q) != 0 {
		t.Fatalf("resolver queried: %v", q)
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("dials = %d, want 0", n)
	}
}

func TestNewLoopbackOnly_InjectedResolverCannotSmuggleNonLoopbackAnswers(t *testing.T) {
	t.Parallel()
	resolver := &fakeResolver{records: map[string][]netip.Addr{
		"app.localhost":    {netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.0.0.5")},
		"mapped.localhost": {netip.MustParseAddr("::ffff:127.0.0.1")},
	}}
	var dials atomic.Int32
	client := netguard.NewLoopbackOnly(
		netguard.WithResolver(resolver),
		netguard.WithDialContext(func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("dial attempted")
		}),
	)
	for _, target := range []string{"http://app.localhost:9/", "http://mapped.localhost:9/"} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		_, _, err := client.DoLimited(req)
		if !errors.Is(err, netguard.ErrBlockedIP) {
			t.Fatalf("%s: err = %v, want ErrBlockedIP", target, err)
		}
		if !strings.Contains(err.Error(), "loopback_only") {
			t.Fatalf("%s: error %q lacks loopback_only", target, err)
		}
	}
	if n := dials.Load(); n != 0 {
		t.Fatalf("dials = %d, want 0", n)
	}
}

func TestNewLoopbackOnly_DialsOnlyPinnedLoopbackLiterals(t *testing.T) {
	t.Parallel()
	errSentinel := errors.New("sentinel dial")
	var mu sync.Mutex
	var recorded []string
	client := netguard.NewLoopbackOnly(netguard.WithDialContext(func(_ context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		recorded = append(recorded, addr)
		return nil, errSentinel
	}))

	req, _ := http.NewRequest(http.MethodGet, "http://[::1]:9/", nil)
	if _, _, err := client.DoLimited(req); !errors.Is(err, errSentinel) {
		t.Fatalf("[::1]: err = %v, want sentinel", err)
	}
	if !reflect.DeepEqual(recorded, []string{"[::1]:9"}) {
		t.Fatalf("recorded = %v", recorded)
	}

	recorded = nil
	req, _ = http.NewRequest(http.MethodGet, "http://localhost:9/", nil)
	if _, _, err := client.DoLimited(req); !errors.Is(err, errSentinel) {
		t.Fatalf("localhost: err = %v, want sentinel", err)
	}
	if len(recorded) == 0 || recorded[0] != "127.0.0.1:9" {
		t.Fatalf("recorded = %v, want first 127.0.0.1:9", recorded)
	}
}

func TestNewLoopbackOnly_HonorsBodyCapOption(t *testing.T) {
	t.Parallel()
	_, port := newOKServer(t, strings.Repeat("x", 512))
	client := netguard.NewLoopbackOnly(netguard.WithMaxBodyBytes(64))
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+port+"/", nil)
	if _, _, err := client.DoLimited(req); !errors.Is(err, netguard.ErrBodyTooLarge) {
		t.Fatalf("err = %v, want ErrBodyTooLarge", err)
	}
}

func TestLoopbackOnlyLookupHostIPs_AnswersLoopbackWithoutDNS(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t, context.Background())
	v4, v6 := netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")
	cases := map[string][]netip.Addr{
		"localhost":     {v4, v6},
		"app.localhost": {v4, v6},
		"LOCALHOST.":    {v4, v6},
		"127.0.0.1":     {v4},
		"127.8.9.10":    {netip.MustParseAddr("127.8.9.10")},
		"::1":           {v6},
	}
	for host, want := range cases {
		got, err := netguard.LoopbackOnlyLookupHostIPs(ctx, host)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("lookup %q = %v, %v; want %v", host, got, err, want)
		}
	}
}

func TestLoopbackOnlyLookupHostIPs_RejectsEverythingElse(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t, context.Background())
	cases := []struct {
		host string
		want error
	}{
		{"", netguard.ErrBlockedHost}, {"example.com", netguard.ErrBlockedHost},
		{"localhost.example.com", netguard.ErrBlockedHost}, {"127.0.0.1.nip.io", netguard.ErrBlockedHost},
		{"93.184.216.34", netguard.ErrBlockedIP}, {"10.0.0.1", netguard.ErrBlockedIP},
		{"169.254.169.254", netguard.ErrBlockedIP}, {"::ffff:127.0.0.1", netguard.ErrBlockedIP},
		{"0.0.0.0", netguard.ErrBlockedIP}, {"::", netguard.ErrBlockedIP},
	}
	for _, tc := range cases {
		got, err := netguard.LoopbackOnlyLookupHostIPs(ctx, tc.host)
		if !errors.Is(err, tc.want) || got != nil {
			t.Fatalf("lookup %q = %v, %v; want %v", tc.host, got, err, tc.want)
		}
		if !strings.Contains(err.Error(), "loopback_only") {
			t.Fatalf("lookup %q: error %q lacks loopback_only", tc.host, err)
		}
	}
}
