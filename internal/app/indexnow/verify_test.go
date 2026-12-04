package indexnow_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

const testKey = "0123456789abcdef0123456789abcdef"

// probe is one request a key-file server received.
type probe struct {
	Method, Path, UserAgent string
}

// keyFileServer is a TLS httptest server standing in for a site root.
type keyFileServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	probes []probe
}

func newKeyFileServer(t *testing.T, h http.HandlerFunc) *keyFileServer {
	t.Helper()
	k := &keyFileServer{}
	k.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.mu.Lock()
		k.probes = append(k.probes, probe{Method: r.Method, Path: r.URL.Path, UserAgent: r.Header.Get("User-Agent")})
		k.mu.Unlock()
		h(w, r)
	}))
	// The untrusted-TLS case makes the server log a handshake error; keep test output clean.
	k.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	k.srv.StartTLS()
	t.Cleanup(k.srv.Close)
	return k
}

func (k *keyFileServer) URL() string { return k.srv.URL }

func (k *keyFileServer) Probes() []probe {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]probe(nil), k.probes...)
}

// echoKeyHandler serves the key named in the request path, as a correctly
// uploaded key file does.
func echoKeyHandler(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".txt")
	_, _ = io.WriteString(w, key+"\n")
}

func statusHandler(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// testTLSConfig returns trust roots that accept every httptest TLS server
// (they share one built-in certificate).
func testTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	tr, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("httptest TLS client transport is not *http.Transport")
	}
	return tr.TLSClientConfig.Clone()
}

func loopbackTLSClient(t *testing.T) *netguard.Client {
	t.Helper()
	return netguard.NewTestClientAllowLoopback(netguard.WithTestTLSConfig(testTLSConfig(t)))
}

func fixedOrigin(origin string) func(string) string {
	return func(string) string { return origin }
}

// closedPortOrigin returns an https origin on a loopback port nothing listens on.
func closedPortOrigin(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return "https://" + addr
}

var wantRemediation = map[string]string{
	indexnow.StateFound:        "",
	indexnow.StateMissing:      "No key file at the root of https://example.com. Upload it there, then try again.",
	indexnow.StateWrongContent: "The key file on https://example.com should contain only the key.",
	indexnow.StateMoved:        "The key file on https://example.com redirects. Upload it to https://example.com itself.",
	indexnow.StateRedirects:    "The key file on https://example.com redirects. Upload it to https://example.com itself.",
	indexnow.StateUnreachable:  "Could not reach https://example.com to verify the key file. Check DNS, TLS, and host availability, then try again.",
	indexnow.StateUnknown:      "Key file check inconclusive (WAF, timeout, or server error); submission proceeds.",
}

func TestVerifyHost_StateConstants(t *testing.T) {
	got := []string{
		indexnow.StateFound, indexnow.StateMissing, indexnow.StateWrongContent, indexnow.StateMoved,
		indexnow.StateRedirects, indexnow.StateUnreachable, indexnow.StateUnknown,
	}
	want := []string{"found", "missing", "wrong_content", "moved", "redirects", "unreachable", "unknown"}
	if !slices.Equal(got, want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	if !slices.Equal(indexnow.VerificationStates(), want) {
		t.Fatalf("VerificationStates() = %v, want %v", indexnow.VerificationStates(), want)
	}
	for _, s := range want {
		allowed := s == "found" || s == "unknown"
		if indexnow.SubmitAllowed(s) != allowed {
			t.Errorf("SubmitAllowed(%q) = %v, want %v", s, !allowed, allowed)
		}
	}
}

func TestVerifyHost_SevenStates(t *testing.T) {
	keyPath := "/" + testKey + ".txt"
	other := newKeyFileServer(t, echoKeyHandler) // a different host:port

	type tc struct {
		name    string
		handler http.HandlerFunc
		// origin overrides the probed origin; client overrides the HTTP client.
		origin  func(t *testing.T) string
		client  func(t *testing.T) *netguard.Client
		timeout time.Duration
		want    string
	}
	cases := []tc{
		{name: "found", handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, testKey+"\n") }, want: indexnow.StateFound},
		{name: "found trims whitespace", handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "  "+testKey+" \r\n") }, want: indexnow.StateFound},
		{name: "missing 404", handler: statusHandler(http.StatusNotFound), want: indexnow.StateMissing},
		{name: "missing 410", handler: statusHandler(http.StatusGone), want: indexnow.StateMissing},
		{name: "wrong content", handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>soft 404</html>") }, want: indexnow.StateWrongContent},
		{name: "wrong content empty body", handler: statusHandler(http.StatusOK), want: indexnow.StateWrongContent},
		{name: "moved 301 to another host:port", handler: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL()+keyPath, http.StatusMovedPermanently)
		}, want: indexnow.StateMoved},
		{name: "redirects same-origin 302", handler: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://"+r.Host+"/keys"+keyPath, http.StatusFound)
		}, want: indexnow.StateRedirects},
		{name: "redirects same-origin relative 302 to the same path", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", keyPath)
			w.WriteHeader(http.StatusFound)
		}, want: indexnow.StateRedirects},
		{name: "redirects without Location", handler: statusHandler(http.StatusFound), want: indexnow.StateRedirects},
		{name: "redirects to another host with another path", handler: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL()+"/other.txt", http.StatusMovedPermanently)
		}, want: indexnow.StateRedirects},
		{name: "unreachable closed port", origin: closedPortOrigin, want: indexnow.StateUnreachable},
		{name: "unreachable strict netguard client", handler: echoKeyHandler, client: func(*testing.T) *netguard.Client { return netguard.New() }, want: indexnow.StateUnreachable},
		{name: "unreachable untrusted TLS", handler: echoKeyHandler, client: func(*testing.T) *netguard.Client { return netguard.NewTestClientAllowLoopback() }, want: indexnow.StateUnreachable},
		{name: "unknown 401", handler: statusHandler(http.StatusUnauthorized), want: indexnow.StateUnknown},
		{name: "unknown 403", handler: statusHandler(http.StatusForbidden), want: indexnow.StateUnknown},
		{name: "unknown 429", handler: statusHandler(http.StatusTooManyRequests), want: indexnow.StateUnknown},
		{name: "unknown 500", handler: statusHandler(http.StatusInternalServerError), want: indexnow.StateUnknown},
		{name: "unknown timeout", timeout: 100 * time.Millisecond, handler: func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, want: indexnow.StateUnknown},
		{name: "unknown 3 MiB body", handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(testKey))
			_, _ = w.Write(make([]byte, 3<<20))
		}, want: indexnow.StateUnknown},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var srv *keyFileServer
			origin := ""
			if c.handler != nil {
				srv = newKeyFileServer(t, c.handler)
				origin = srv.URL()
			}
			if c.origin != nil {
				origin = c.origin(t)
			}
			client := loopbackTLSClient(t)
			if c.client != nil {
				client = c.client(t)
			}
			otherBefore := len(other.Probes())
			svc := indexnow.NewService(indexnow.ServiceOptions{
				Keys:          &fakeKeyStore{domain: "example.com", key: testKey},
				HTTP:          client,
				KeyFileOrigin: fixedOrigin(origin),
				VerifyTimeout: c.timeout,
			})

			start := time.Now()
			got := svc.VerifyHost(context.Background(), "example.com", testKey)
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("VerifyHost took %v; the injected timeout must bound it", elapsed)
			}
			if got.Status != c.want {
				t.Fatalf("Status = %q, want %q (%+v)", got.Status, c.want, got)
			}
			if got.Host != "example.com" || got.URL != "https://example.com"+keyPath {
				t.Fatalf("Host/URL = %q/%q, want example.com and https://example.com%s", got.Host, got.URL, keyPath)
			}
			if got.Remediation != wantRemediation[c.want] {
				t.Fatalf("Remediation = %q, want %q", got.Remediation, wantRemediation[c.want])
			}
			if n := len(other.Probes()) - otherBefore; n != 0 {
				t.Fatalf("the redirect target received %d requests; the probe must not follow redirects", n)
			}
			if srv != nil && c.client == nil {
				probes := srv.Probes()
				if len(probes) != 1 {
					t.Fatalf("probes = %+v, want exactly one", probes)
				}
				p := probes[0]
				if p.Method != http.MethodGet || p.Path != keyPath || p.UserAgent != indexnow.UserAgent {
					t.Fatalf("probe = %+v, want GET %s with User-Agent %q", p, keyPath, indexnow.UserAgent)
				}
			}
		})
	}
}

func TestVerifyProject_BareAndWWW(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()

	t.Run("bare domain probes itself and www concurrently", func(t *testing.T) {
		var (
			mu      sync.Mutex
			arrived int
			release = make(chan struct{})
		)
		srv := newKeyFileServer(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			arrived++
			if arrived == 2 {
				close(release)
			}
			mu.Unlock()
			select {
			case <-release:
				echoKeyHandler(w, r)
			case <-time.After(3 * time.Second):
				w.WriteHeader(http.StatusInternalServerError) // the probes were not concurrent
			}
		})
		var (
			hostsMu sync.Mutex
			hosts   []string
		)
		origin := func(host string) string {
			hostsMu.Lock()
			hosts = append(hosts, host)
			hostsMu.Unlock()
			return srv.URL()
		}
		svc := indexnow.NewService(indexnow.ServiceOptions{
			Keys:          &fakeKeyStore{domain: "example.com", key: testKey},
			HTTP:          loopbackTLSClient(t),
			KeyFileOrigin: origin,
		})
		res, err := svc.VerifyProject(ctx, pid)
		if err != nil {
			t.Fatalf("VerifyProject: %v", err)
		}
		if res.Domain != "example.com" || res.Key != testKey {
			t.Fatalf("result = %+v, want domain example.com and the stored key", res)
		}
		if len(res.Hosts) != 2 || res.Hosts[0].Host != "example.com" || res.Hosts[1].Host != "www.example.com" {
			t.Fatalf("hosts = %+v, want example.com then www.example.com", res.Hosts)
		}
		for _, h := range res.Hosts {
			if h.Status != indexnow.StateFound {
				t.Fatalf("host %s status = %q, want found (concurrent probes)", h.Host, h.Status)
			}
		}
		slices.Sort(hosts)
		if !slices.Equal(hosts, []string{"example.com", "www.example.com"}) {
			t.Fatalf("KeyFileOrigin hosts = %v", hosts)
		}
	})

	t.Run("www domain probes only itself", func(t *testing.T) {
		srv := newKeyFileServer(t, echoKeyHandler)
		var hosts []string
		svc := indexnow.NewService(indexnow.ServiceOptions{
			Keys:          &fakeKeyStore{domain: "www.example.com", key: testKey},
			HTTP:          loopbackTLSClient(t),
			KeyFileOrigin: func(host string) string { hosts = append(hosts, host); return srv.URL() },
		})
		res, err := svc.VerifyProject(ctx, pid)
		if err != nil {
			t.Fatalf("VerifyProject: %v", err)
		}
		if len(res.Hosts) != 1 || res.Hosts[0].Host != "www.example.com" || res.Hosts[0].Status != indexnow.StateFound {
			t.Fatalf("hosts = %+v, want only www.example.com found", res.Hosts)
		}
		if !slices.Equal(hosts, []string{"www.example.com"}) {
			t.Fatalf("KeyFileOrigin hosts = %v, want only www.example.com", hosts)
		}
	})

	t.Run("no key yet is a validation error without probes", func(t *testing.T) {
		srv := newKeyFileServer(t, echoKeyHandler)
		svc := indexnow.NewService(indexnow.ServiceOptions{
			Keys:          &fakeKeyStore{domain: "example.com"},
			HTTP:          loopbackTLSClient(t),
			KeyFileOrigin: fixedOrigin(srv.URL()),
		})
		_, err := svc.VerifyProject(ctx, pid)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want ErrValidation", err)
		}
		if len(srv.Probes()) != 0 {
			t.Fatal("VerifyProject probed without a key")
		}
	})

	t.Run("empty domain is a validation error", func(t *testing.T) {
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: &fakeKeyStore{key: testKey}})
		_, err := svc.VerifyProject(ctx, pid)
		if !errors.Is(err, domain.ErrValidation) || domain.UserMessage(err) != "Add the project's website before using IndexNow." {
			t.Fatalf("err = %v, want the domain-required validation error", err)
		}
	})
}
