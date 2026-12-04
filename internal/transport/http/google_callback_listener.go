package httpserver

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quasarank/quasarank/internal/app/google"
)

const (
	// GoogleCallbackListenerPath is the callback route of the dedicated loopback listener.
	GoogleCallbackListenerPath = "/oauth/google/callback"
	// DefaultGoogleCallbackTimeout bounds how long an unused dedicated listener stays up.
	DefaultGoogleCallbackTimeout = 5 * time.Minute

	// googleCallbackWriteTimeout covers the code exchange and userinfo round trips
	// (10s each) plus the encrypted upsert.
	googleCallbackWriteTimeout = 30 * time.Second
	googleCallbackShutdownWait = 5 * time.Second
	googleCallbackPageSuccess  = "Google account connected. You can close this tab and return to Quasarank."
	googleCallbackPageFailure  = "Google sign-in did not complete (%s). Close this tab and try again from Quasarank."
	googleCallbackPageReplayed = "This sign-in link was already used. Close this tab and try again from Quasarank."
)

// GoogleCallbackListener is a temporary loopback HTTP listener that serves one
// Google OAuth callback (Spec 3.4.2). It binds 127.0.0.1 only, sits behind
// HostOriginGuard, answers the first callback with a static, script-free page
// (200 on success, 400 on error) and then shuts down. Context cancellation,
// the timeout and Close also shut it down.
type GoogleCallbackListener struct {
	redirectURI string
	srv         *http.Server
	handled     atomic.Bool
	stop        chan struct{}
	stopOnce    sync.Once
	done        chan struct{}
	shutdownErr error
}

// StartGoogleCallbackListener binds 127.0.0.1:port (0 picks a free port), derives
// the redirect URI from the bound address and serves GET /oauth/google/callback
// through svc.HandleCallback. A non-positive timeout means DefaultGoogleCallbackTimeout.
func StartGoogleCallbackListener(ctx context.Context, svc *google.Service, port int, timeout time.Duration) (*GoogleCallbackListener, error) {
	if svc == nil {
		return nil, errors.New("httpserver: google service must not be nil")
	}
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("httpserver: invalid oauth callback port %d", port)
	}
	if timeout <= 0 {
		timeout = DefaultGoogleCallbackTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("httpserver: listen for oauth callback on port %d: %w", port, err)
	}

	l := &GoogleCallbackListener{
		redirectURI: "http://" + ln.Addr().String() + GoogleCallbackListenerPath,
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(GoogleCallbackListenerPath, func(w http.ResponseWriter, r *http.Request) {
		l.serveCallback(w, r, svc)
	})
	l.srv = &http.Server{
		Handler:           HostOriginGuard(mux),
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		WriteTimeout:      googleCallbackWriteTimeout,
		IdleTimeout:       DefaultIdleTimeout,
		ErrorLog:          slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
	}

	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = l.srv.Serve(ln)
	}()
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-l.stop:
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), googleCallbackShutdownWait)
		defer cancel()
		err := l.srv.Shutdown(shutdownCtx)
		if err != nil {
			_ = l.srv.Close()
		}
		<-served
		l.shutdownErr = err
		close(l.done)
	}()
	return l, nil
}

// RedirectURI is http://127.0.0.1:<bound port>/oauth/google/callback.
func (l *GoogleCallbackListener) RedirectURI() string {
	return l.redirectURI
}

// Done is closed once the listener has shut down and its port is released.
func (l *GoogleCallbackListener) Done() <-chan struct{} {
	return l.done
}

// Close shuts the listener down and waits until it has. It is idempotent.
func (l *GoogleCallbackListener) Close() error {
	l.requestStop()
	<-l.done
	return l.shutdownErr
}

func (l *GoogleCallbackListener) requestStop() {
	l.stopOnce.Do(func() { close(l.stop) })
}

// serveCallback runs the callback once, writes the static page and asks the
// listener to shut down. The query string (code and state) is never logged.
func (l *GoogleCallbackListener) serveCallback(w http.ResponseWriter, r *http.Request, svc *google.Service) {
	// GET only (Spec 3.4.2): HEAD or any other method never redeems the state
	// and never stops the listener.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeCallbackPage(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	if !l.handled.CompareAndSwap(false, true) {
		writeCallbackPage(w, http.StatusBadRequest, googleCallbackPageReplayed)
		return
	}
	defer l.requestStop()

	q := r.URL.Query()
	out := svc.HandleCallback(r.Context(), google.CallbackQuery{
		State: q.Get("state"),
		Code:  q.Get("code"),
		Error: q.Get("error"),
	})
	if out.Status == google.CallbackStatusConnected {
		writeCallbackPage(w, http.StatusOK, googleCallbackPageSuccess)
		return
	}
	writeCallbackPage(w, http.StatusBadRequest, fmt.Sprintf(googleCallbackPageFailure, out.ErrorCode))
}

// writeCallbackPage writes a minimal static HTML page with no scripts.
func writeCallbackPage(w http.ResponseWriter, status int, message string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!DOCTYPE html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><title>Quasarank</title></head>"+
		"<body><p>%s</p></body></html>\n", html.EscapeString(message))
}
