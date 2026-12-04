package httpserver

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/ui"
)

// Embed error codes and fixed messages (spec 5.2 B.2-B.3).
const (
	codeEmbedWriteForbidden  = "EMBED_WRITE_FORBIDDEN"
	codeEmbedActionForbidden = "EMBED_ACTION_FORBIDDEN"
	codeEmbedWidgetMismatch  = "EMBED_WIDGET_MISMATCH"
	codeEmbedActionNotFound  = "EMBED_ACTION_NOT_FOUND"
	codeEmbedRateLimited     = "RATE_LIMITED"

	msgEmbedWriteForbidden  = "embed data endpoint is strictly read-only"
	msgEmbedActionForbidden = "this action is not allowed on a read-only embed"
	msgEmbedWidgetMismatch  = "this action does not match the embed widget"
	msgEmbedActionNotFound  = "unknown embed action"
	msgEmbedRateLimited     = "rate limit exceeded"
)

// newEmbedRenderer builds the embed page renderer once from the widget
// index.html (A50-9). A nil fsys means ui.WidgetFS(). It probes one render so a
// template without <script type="module"> fails server construction with
// embeds.ErrModuleScriptMissing instead of failing every page view.
func newEmbedRenderer(fsys fs.FS) (*embeds.Renderer, error) {
	if fsys == nil {
		fsys = ui.WidgetFS()
	}
	tpl, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		return nil, fmt.Errorf("httpserver: read embedded widget index.html: %w", err)
	}
	r := embeds.NewRenderer(tpl, nil)
	if _, _, err := r.Render(embeds.EmbedHostConfig{}); err != nil {
		return nil, fmt.Errorf("httpserver: embed widget template: %w", err)
	}
	return r, nil
}

// isEmbedPath reports whether p is exactly one of the two public embed route
// shapes, /e/{token} or /e/{token}/data, with a non-empty token segment.
func isEmbedPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/e/")
	if !ok {
		return false
	}
	token, tail, hasTail := strings.Cut(rest, "/")
	if token == "" {
		return false
	}
	return !hasTail || tail == "data"
}

// isEmbedRequest applies isEmbedPath to the path chi routes on (RawPath when
// set, else Path), so the guard carve-out and the router always agree.
func isEmbedRequest(r *http.Request) bool {
	if r.URL == nil {
		return false
	}
	p := r.URL.RawPath
	if p == "" {
		p = r.URL.Path
	}
	return isEmbedPath(p)
}

// embedHostGuard is the hostGuard carve-out for /e/{token} and /e/{token}/data
// (spec 5.2 B.1 and 6.1): it still rejects every non-loopback Host with 403,
// but it skips the Origin check, so Origin: null and cross-origin framing reach
// the handler, whose token-first gate answers the uniform 404 or
// EMBED_WRITE_FORBIDDEN.
func embedHostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowedHost(r.Host) {
			writeJSONError(w, http.StatusForbidden, "forbidden host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setEmbedBaseHeaders sets the headers every /e response carries.
func setEmbedBaseHeaders(h http.Header) {
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Robots-Tag", "noindex, nofollow")
}

// headBodyDiscarder drops the body of a HEAD response while keeping status and
// headers. Unwrap keeps http.NewResponseController working.
type headBodyDiscarder struct{ http.ResponseWriter }

func (h headBodyDiscarder) Write(p []byte) (int, error) { return len(p), nil }

func (h headBodyDiscarder) Unwrap() http.ResponseWriter { return h.ResponseWriter }

func embedResponseWriter(w http.ResponseWriter, r *http.Request) http.ResponseWriter {
	if r.Method == http.MethodHead {
		return headBodyDiscarder{w}
	}
	return w
}

func isEmbedReadMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

// writeEmbedUnavailable writes the uniform 404 (spec 5.2 A.1) with its exact
// header set. The body is identical for every unusable token and method.
func writeEmbedUnavailable(w http.ResponseWriter) {
	h := w.Header()
	setEmbedBaseHeaders(h)
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Security-Policy", embeds.UnavailableCSP)
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, embeds.UnavailableBody)
}

// writeEmbedInternalError logs the failure with the redacted path and answers a
// masked 500. It never echoes the token or the cause.
func (s *Server) writeEmbedInternalError(w http.ResponseWriter, r *http.Request, err error) {
	s.logFirstPartyError(r, "INTERNAL_ERROR", err)
	writeJSONErrorWithCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "internal server error")
}

// resolveEmbed is gate 1: token shape and active lookup. Malformed, unknown,
// revoked and archived tokens all get the uniform 404 for every method.
func (s *Server) resolveEmbed(w http.ResponseWriter, r *http.Request) (embeds.Embed, string, string, bool) {
	raw := chi.URLParam(r, "token")
	e, hash, err := s.embeds.ResolveActiveToken(r.Context(), raw)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeEmbedUnavailable(w)
			return embeds.Embed{}, "", "", false
		}
		setEmbedBaseHeaders(w.Header())
		s.writeEmbedInternalError(w, r, err)
		return embeds.Embed{}, "", "", false
	}
	setEmbedBaseHeaders(w.Header())
	return e, hash, raw, true
}

// handleEmbedPage serves GET/HEAD /e/{token}: the widget host page with the
// non-executable JSON data block and a fresh per-response nonce. Gate order:
// token (uniform 404), then method (403, D15). The page is not rate limited.
func (s *Server) handleEmbedPage(w http.ResponseWriter, r *http.Request) {
	w = embedResponseWriter(w, r)
	e, _, raw, ok := s.resolveEmbed(w, r)
	if !ok {
		return
	}
	if !isEmbedReadMethod(r.Method) {
		writeJSONErrorWithCode(w, http.StatusForbidden, codeEmbedWriteForbidden, msgEmbedWriteForbidden)
		return
	}
	body, nonce, err := s.embedRenderer.Render(s.embeds.HostConfig(e, raw))
	if err != nil {
		s.writeEmbedInternalError(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", embeds.EmbedPageCSP(nonce))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// handleEmbedData serves the strictly read-only /e/{token}/data endpoint. Gate
// order (spec 5.2 B.2-B.3): 1. token shape and active lookup (uniform 404);
// 2. method (403 EMBED_WRITE_FORBIDDEN); 3. per-token-hash limiter (429);
// 4. ClassifyAction (403/404 EMBED_*); 5. dispatch pinned to the embed's
// project. Upstream failures go through writeFirstPartyError, which sanitizes
// vendor text (R50-F7).
func (s *Server) handleEmbedData(w http.ResponseWriter, r *http.Request) {
	w = embedResponseWriter(w, r)
	e, hash, _, ok := s.resolveEmbed(w, r)
	if !ok {
		return
	}
	if !isEmbedReadMethod(r.Method) {
		writeJSONErrorWithCode(w, http.StatusForbidden, codeEmbedWriteForbidden, msgEmbedWriteForbidden)
		return
	}
	if !s.embeds.AllowData(hash) {
		writeJSONErrorWithCode(w, http.StatusTooManyRequests, codeEmbedRateLimited, msgEmbedRateLimited)
		return
	}
	q := r.URL.Query()
	action := strings.TrimSpace(q.Get("action"))
	if action == "" {
		action = string(e.WidgetType)
	}
	if err := embeds.ClassifyAction(action, e.WidgetType); err != nil {
		s.writeEmbedDataError(w, r, err)
		return
	}
	s.extendWriteDeadline(w, r, gscUpstreamWriteDeadline)
	out, err := s.embeds.ReadOnlyDispatch(r.Context(), e, action, q)
	if err != nil {
		s.writeEmbedDataError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// writeEmbedDataError maps the standalone embed action sentinels before any
// generic mapping, so EMBED_ACTION_NOT_FOUND never collapses into the uniform
// 404. Everything else goes through the sanitizing first-party writer.
func (s *Server) writeEmbedDataError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, embeds.ErrActionForbidden):
		writeJSONErrorWithCode(w, http.StatusForbidden, codeEmbedActionForbidden, msgEmbedActionForbidden)
	case errors.Is(err, embeds.ErrWidgetMismatch):
		writeJSONErrorWithCode(w, http.StatusForbidden, codeEmbedWidgetMismatch, msgEmbedWidgetMismatch)
	case errors.Is(err, embeds.ErrActionNotFound):
		writeJSONErrorWithCode(w, http.StatusNotFound, codeEmbedActionNotFound, msgEmbedActionNotFound)
	default:
		s.writeFirstPartyError(w, r, err)
	}
}

// createEmbedRequest is the POST /embeds body (spec 6.2).
type createEmbedRequest struct {
	WidgetType string         `json:"widget_type"`
	Title      string         `json:"title"`
	ConfigJSON map[string]any `json:"config_json"`
}

func (s *Server) handleListEmbeds(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	includeRevoked, ok := parseBoolQuery(w, r, "include_revoked", false)
	if !ok {
		return
	}
	views, err := s.embeds.List(r.Context(), projectID, includeRevoked)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	if views == nil {
		views = []embeds.EmbedView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"embeds": views})
}

// handleCreateEmbed answers 201 with the one-time raw token and embed URL. The
// body carries the token, so the response is never cached.
func (s *Server) handleCreateEmbed(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	var req createEmbedRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	widget, err := embeds.ParseWidgetType(req.WidgetType)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	res, err := s.embeds.Create(r.Context(), embeds.CreateInput{
		ProjectID:  projectID,
		WidgetType: widget,
		Title:      req.Title,
		Config:     req.ConfigJSON,
	})
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, res)
}

// handleRevokeEmbed serves POST .../embeds/{embedId}/revoke (optional empty
// object body) and its DELETE alias. Revocation is idempotent.
func (s *Server) handleRevokeEmbed(w http.ResponseWriter, r *http.Request) {
	projectID, ok := parseUUIDParam(w, r, "projectId")
	if !ok {
		return
	}
	embedID, ok := parseUUIDParam(w, r, "embedId")
	if !ok {
		return
	}
	if r.Method == http.MethodPost {
		if err := decodeOptionalJSONBody(w, r, nil); err != nil {
			return
		}
	}
	view, err := s.embeds.Revoke(r.Context(), projectID, embedID)
	if err != nil {
		s.handleDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"embed": view, "revoked": true})
}
