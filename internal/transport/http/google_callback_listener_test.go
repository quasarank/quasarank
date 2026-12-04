package httpserver_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/google"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

var callbackListenerURI = regexp.MustCompile(`^http://(127\.0\.0\.1:(\d+))/oauth/google/callback$`)

func startCallbackListener(t *testing.T, ctx context.Context, svc *google.Service, timeout time.Duration) (*httpserver.GoogleCallbackListener, string) {
	t.Helper()
	l, err := httpserver.StartGoogleCallbackListener(ctx, svc, 0, timeout)
	if err != nil {
		t.Fatalf("StartGoogleCallbackListener: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	m := callbackListenerURI.FindStringSubmatch(l.RedirectURI())
	if m == nil || m[2] == "0" {
		t.Fatalf("RedirectURI = %q", l.RedirectURI())
	}
	return l, m[1]
}

func waitDone(t *testing.T, l *httpserver.GoogleCallbackListener, what string) {
	t.Helper()
	select {
	case <-l.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: listener did not shut down", what)
	}
}

func getCallback(t *testing.T, rawURL, host string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("GET callback: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func assertStaticHTML(t *testing.T, resp *http.Response, body string, wantStatus int) {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d (body=%q)", resp.StatusCode, wantStatus, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	if strings.Contains(strings.ToLower(body), "<script") {
		t.Fatalf("callback page contains a script: %q", body)
	}
}

func TestGoogleCallbackListener_NonGETRejectedWithoutConsumingState(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	ctx := context.Background()
	l, _ := startCallbackListener(t, ctx, env.googleSvc, time.Minute)
	start, err := env.googleSvc.StartAuth(ctx, google.StartAuthRequest{
		ProjectID: env.projectID, Provider: google.ProviderGSC, RedirectURI: l.RedirectURI(), WaitForResult: true,
	})
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	target := l.RedirectURI() + "?state=" + url.QueryEscape(start.State) + "&code=" + fpAuthCode

	client := &http.Client{Timeout: 10 * time.Second}
	for _, method := range []string{http.MethodHead, http.MethodPost} {
		req, err := http.NewRequest(method, target, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s callback: %v", method, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s callback status = %d, want 405", method, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != http.MethodGet {
			t.Fatalf("%s callback Allow = %q, want GET", method, allow)
		}
		select {
		case <-l.Done():
			t.Fatalf("%s shut the listener down", method)
		case out := <-start.Result:
			t.Fatalf("%s consumed the state: %+v", method, out)
		default:
		}
	}

	resp, body := getCallback(t, target, "")
	assertStaticHTML(t, resp, body, http.StatusOK)
	select {
	case out := <-start.Result:
		if out.Status != google.CallbackStatusConnected {
			t.Fatalf("outcome after HEAD = %+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no callback outcome delivered")
	}
	waitDone(t, l, "get after head")
}

func TestGoogleCallbackListener_ServesOnceAndShutsDown(t *testing.T) {
	env := newFPEnv(t, fpEnvOptions{clientID: fpClientID})
	ctx := context.Background()

	// Success: 200 static page, the waiter gets the outcome, then the port closes.
	l, addr := startCallbackListener(t, ctx, env.googleSvc, time.Minute)
	start, err := env.googleSvc.StartAuth(ctx, google.StartAuthRequest{
		ProjectID: env.projectID, Provider: google.ProviderGSC, RedirectURI: l.RedirectURI(), WaitForResult: true,
	})
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	resp, body := getCallback(t, l.RedirectURI()+"?state="+url.QueryEscape(start.State)+"&code="+fpAuthCode, "")
	assertStaticHTML(t, resp, body, http.StatusOK)
	select {
	case out := <-start.Result:
		if out.Status != google.CallbackStatusConnected {
			t.Fatalf("outcome = %+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no callback outcome delivered")
	}
	waitDone(t, l, "success")
	waitPortClosed(t, addr)
	if err := l.Close(); err != nil {
		t.Fatalf("Close after shutdown: %v", err)
	}
	if got := env.google.exchangedRedirectURIs(); len(got) != 1 || got[0] != l.RedirectURI() {
		t.Fatalf("code exchange redirect_uri = %v", got)
	}

	// Error: an unknown state answers 400 and still shuts the listener down.
	l2, addr2 := startCallbackListener(t, ctx, env.googleSvc, time.Minute)
	resp, body = getCallback(t, l2.RedirectURI()+"?state=unknown&code=x", "")
	assertStaticHTML(t, resp, body, http.StatusBadRequest)
	waitDone(t, l2, "error")
	waitPortClosed(t, addr2)

	// A consent error reported by Google is a 400 too, and reaches the waiter.
	l3, _ := startCallbackListener(t, ctx, env.googleSvc, time.Minute)
	start3, err := env.googleSvc.StartAuth(ctx, google.StartAuthRequest{
		ProjectID: env.projectID, Provider: google.ProviderGSC, RedirectURI: l3.RedirectURI(), WaitForResult: true,
	})
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	resp, body = getCallback(t, l3.RedirectURI()+"?state="+url.QueryEscape(start3.State)+"&error=access_denied", "")
	assertStaticHTML(t, resp, body, http.StatusBadRequest)
	if out := <-start3.Result; out.Status != google.CallbackStatusError || out.ErrorCode != "access_denied" {
		t.Fatalf("consent error outcome = %+v", out)
	}
	waitDone(t, l3, "consent error")

	// HostOriginGuard: a foreign Host is refused and does not consume the listener.
	l4, addr4 := startCallbackListener(t, ctx, env.googleSvc, time.Minute)
	resp, _ = getCallback(t, l4.RedirectURI()+"?state=x&code=y", "evil.example")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil host status = %d, want 403", resp.StatusCode)
	}
	resp, _ = getCallback(t, "http://"+addr4+"/other", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", resp.StatusCode)
	}
	select {
	case <-l4.Done():
		t.Fatal("listener shut down on a rejected request")
	default:
	}
	if err := l4.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitDone(t, l4, "close")
	waitPortClosed(t, addr4)

	// Context cancellation closes the listener.
	cctx, cancel := context.WithCancel(ctx)
	l5, addr5 := startCallbackListener(t, cctx, env.googleSvc, time.Minute)
	cancel()
	waitDone(t, l5, "cancel")
	waitPortClosed(t, addr5)

	// The timeout closes an abandoned listener.
	l6, addr6 := startCallbackListener(t, ctx, env.googleSvc, 50*time.Millisecond)
	waitDone(t, l6, "timeout")
	waitPortClosed(t, addr6)

	// An out-of-range port is rejected before binding.
	if _, err := httpserver.StartGoogleCallbackListener(ctx, env.googleSvc, 70000, time.Minute); err == nil {
		t.Fatal("port 70000 accepted")
	}

	if strings.Contains(env.logs.String(), fpAuthCode) || strings.Contains(env.logs.String(), start.State) {
		t.Fatalf("log leaked the code or state")
	}
}
