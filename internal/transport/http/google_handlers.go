package httpserver

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// googleCallbackRoute is the default web OAuth callback on the root router.
	googleCallbackRoute = "/api/v1/oauth/google/callback"

	// D23 write deadlines.
	googleCallbackWriteDeadline   = 25 * time.Second
	googleDisconnectWriteDeadline = 25 * time.Second

	// loopbackCallbackHost is used whenever a request Host cannot be trusted.
	loopbackCallbackHost = "127.0.0.1"
)

type googleOAuthStartRequest struct {
	Provider             string `json:"provider"`
	ReturnPath           string `json:"return_path,omitempty"`
	UseDedicatedCallback bool   `json:"use_dedicated_callback,omitempty"`
}

type googleOAuthStartResponse struct {
	AuthorizationURL string    `json:"authorization_url"`
	RedirectURI      string    `json:"redirect_uri"`
	StateExpiresAt   time.Time `json:"state_expires_at"`
}

// handleGoogleCallback redeems the OAuth state and redirects with 303 to the
// sanitized same-origin return path. It needs no session (Spec 3.4.1). Only GET
// is served: any other method (HEAD included) gets 405 with Allow: GET and never
// redeems the single-use state.
func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.extendWriteDeadline(w, r, googleCallbackWriteDeadline)
	q := r.URL.Query()
	out := s.google.HandleCallback(r.Context(), google.CallbackQuery{
		State: q.Get("state"),
		Code:  q.Get("code"),
		Error: q.Get("error"),
	})
	location := out.RedirectLocation
	if !strings.HasPrefix(location, "/") || strings.HasPrefix(location, "//") {
		location = "/"
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Server) handleGoogleStatus(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	status, err := s.google.Status(r.Context(), projectID)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleGoogleOAuthStart(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req googleOAuthStartRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	provider := strings.TrimSpace(req.Provider)
	switch provider {
	case google.ProviderGSC, google.ProviderGA4, google.ProviderBoth:
	default:
		writeJSONError(w, http.StatusBadRequest, "provider must be one of gsc, ga4 or both")
		return
	}
	if !s.google.OAuthConfigured() {
		s.writeFirstPartyError(w, r, domain.ErrAuthConfigMissing)
		return
	}

	redirectURI := s.googleCallbackRedirectURI(r)
	var dedicated *GoogleCallbackListener
	if req.UseDedicatedCallback {
		var err error
		if dedicated, err = s.startDedicatedCallback(); err != nil {
			s.writeFirstPartyError(w, r, err)
			return
		}
		redirectURI = dedicated.RedirectURI()
	}

	start, err := s.google.StartAuth(r.Context(), google.StartAuthRequest{
		ProjectID:   projectID,
		Provider:    provider,
		RedirectURI: redirectURI,
		ReturnPath:  req.ReturnPath,
	})
	if err != nil {
		if dedicated != nil {
			_ = dedicated.Close()
		}
		s.writeFirstPartyError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, googleOAuthStartResponse{
		AuthorizationURL: start.AuthorizationURL,
		RedirectURI:      start.RedirectURI,
		StateExpiresAt:   start.StateExpiresAt,
	})
}

func (s *Server) handleGoogleDisconnect(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	provider := strings.TrimSpace(chi.URLParam(r, "provider"))
	if provider != google.ProviderGSC && provider != google.ProviderGA4 {
		writeJSONError(w, http.StatusBadRequest, "provider must be gsc or ga4")
		return
	}
	s.extendWriteDeadline(w, r, googleDisconnectWriteDeadline)
	res, err := s.google.Disconnect(r.Context(), provider, projectID)
	if err != nil {
		s.writeFirstPartyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// googleCallbackRedirectURI derives the default web callback URL (D5, Spec 3.4.1).
// The host comes from the HostOriginGuard-validated r.Host, so it is always
// 127.0.0.1 or localhost; a Host that fails that check is replaced with 127.0.0.1,
// so a non-loopback redirect_uri is never produced. The port is the Host's own
// port, then the bound listen address. Without either the portless loopback host
// is used, which is where the request came in.
func (s *Server) googleCallbackRedirectURI(r *http.Request) string {
	host, port := loopbackCallbackHost, ""
	if isAllowedHost(r.Host) {
		if h, p, err := net.SplitHostPort(r.Host); err == nil {
			host, port = h, p
		} else {
			host = r.Host
		}
		host = strings.ToLower(host)
	}
	if port == "" {
		port = s.listenPort()
	}
	authority := host
	if port != "" {
		authority = net.JoinHostPort(host, port)
	}
	return "http://" + authority + googleCallbackRoute
}

// listenPort returns the port of the bound listen address (Options.ListenAddr,
// replaced by Serve with the real listener address), or "" when none is known.
// It never falls back to the configured Server.Port, which may be 0 (D5).
func (s *Server) listenPort() string {
	if addr := s.listenAddr.Load(); addr != nil {
		if _, p, err := net.SplitHostPort(*addr); err == nil && isValidPort(p) {
			return p
		}
	}
	return ""
}

// startDedicatedCallback starts the use_dedicated_callback listener on the
// configured OAuth callback port with the default 5-minute timeout. A previous
// dedicated listener is closed first so the port can be rebound; its pending
// state simply expires. The listener also stops when the server shuts down.
func (s *Server) startDedicatedCallback() (*GoogleCallbackListener, error) {
	s.dedicatedMu.Lock()
	defer s.dedicatedMu.Unlock()
	if prev := s.dedicatedCallback; prev != nil {
		_ = prev.Close()
		s.dedicatedCallback = nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	l, err := StartGoogleCallbackListener(ctx, s.google, s.oauthCallbackPort, DefaultGoogleCallbackTimeout)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: the OAuth callback port %d is not available", domain.ErrConflict, s.oauthCallbackPort)
	}
	go func() {
		defer cancel()
		select {
		case <-s.closing:
		case <-l.Done():
		}
	}()
	s.dedicatedCallback = l
	return l, nil
}
