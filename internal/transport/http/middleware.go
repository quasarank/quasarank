package httpserver

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// SessionCookieName is the HttpOnly session cookie issued after exchanging the bootstrap token.
const SessionCookieName = "lab_session"

const (
	sessionHMACContext  = "lab-session"
	maxRequestBodyBytes = 1 << 20 // 1 MiB
)

// HostOriginGuard restricts incoming requests to local loopback Host headers
// ("127.0.0.1" or "localhost") and, when an Origin header is present, enforces
// an exact same-host HTTP origin to prevent DNS rebinding and cross-origin CSRF.
func HostOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAllowedHost(r.Host) {
			writeJSONError(w, http.StatusForbidden, "forbidden host")
			return
		}
		if !isAllowedOrigin(r) {
			writeJSONError(w, http.StatusForbidden, "forbidden origin")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAllowedHost(rawHost string) bool {
	if rawHost == "" {
		return false
	}
	host, port, err := net.SplitHostPort(rawHost)
	if err == nil {
		if !isValidPort(port) {
			return false
		}
	} else {
		host = rawHost
	}
	return host == "127.0.0.1" || strings.EqualFold(host, "localhost")
}

func isValidPort(port string) bool {
	if port == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func isAllowedOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	origin := origins[0]
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// BootstrapAuth manages the per-process bootstrap token and its derived session cookie MAC.
type BootstrapAuth struct {
	token        string
	sessionValue string
}

// NewBootstrapAuth initializes bootstrap authentication. When token is empty, a fresh
// 256-bit cryptographically random hex token is generated for the process lifetime.
func NewBootstrapAuth(token string) (*BootstrapAuth, error) {
	if token == "" {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, fmt.Errorf("httpserver: generate bootstrap token: %w", err)
		}
		token = hex.EncodeToString(buf[:])
	}
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(sessionHMACContext))
	sessionVal := hex.EncodeToString(mac.Sum(nil))
	return &BootstrapAuth{
		token:        token,
		sessionValue: sessionVal,
	}, nil
}

// Token returns the process bootstrap token.
func (a *BootstrapAuth) Token() string {
	return a.token
}

// VerifyToken checks candidate against the bootstrap token in constant time.
func (a *BootstrapAuth) VerifyToken(candidate string) bool {
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.token)) == 1
}

// VerifySession checks candidate against the derived HMAC-SHA256 session cookie value in constant time.
func (a *BootstrapAuth) VerifySession(candidate string) bool {
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.sessionValue)) == 1
}

// SetSessionCookie writes the HttpOnly, SameSite=Strict session cookie to w.
func (a *BootstrapAuth) SetSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    a.sessionValue,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

// RequireSession rejects requests without a valid lab_session cookie with 401 Unauthorized.
func (a *BootstrapAuth) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(SessionCookieName)
		if err != nil || !a.VerifySession(cookie.Value) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequestLogger logs sanitized HTTP request metadata (never query parameters, tokens, or cookies).
func RequestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{
				ResponseWriter: w,
				status:         http.StatusOK,
			}
			next.ServeHTTP(rec, r)
			if logger != nil {
				logger.InfoContext(r.Context(), "http request",
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Int("status", rec.status),
					slog.Int64("duration_ms", time.Since(start).Milliseconds()),
				)
			}
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(p)
}

// Unwrap exposes the underlying ResponseWriter so http.NewResponseController
// can reach SetWriteDeadline and Flush for long-lived SSE streams.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func httpErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "VALIDATION_ERROR"
	case http.StatusUnauthorized:
		return "UNAUTHORIZED"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusMethodNotAllowed:
		return "METHOD_NOT_ALLOWED"
	case http.StatusConflict:
		return "CONFLICT"
	case http.StatusRequestEntityTooLarge:
		return "PAYLOAD_TOO_LARGE"
	case http.StatusUnprocessableEntity:
		return "TARGET_BLOCKED"
	default:
		return "INTERNAL_ERROR"
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSONErrorWithCode(w, status, httpErrorCode(status), msg)
}

func writeJSONErrorWithCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{
		"error": msg,
		"code":  code,
	})
}

func writeDomainError(w http.ResponseWriter, err error) {
	status, code := domain.ErrorStatusAndCode(err)
	if status >= http.StatusInternalServerError {
		writeJSONErrorWithCode(w, status, code, "internal server error")
		return
	}
	writeJSONErrorWithCode(w, status, code, domain.UserMessage(err))
}

// decodeJSONBody enforces the 1 MiB body limit and DisallowUnknownFields() on JSON object
// request bodies. Passing dst == nil accepts an empty body (EOF) or empty JSON object ({})
// for empty-body POST actions while still rejecting unknown fields or non-object payloads.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		if dst == nil {
			return nil
		}
		writeJSONError(w, http.StatusBadRequest, "request body must not be empty")
		return io.EOF
	}

	limited := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer limited.Close()

	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return err
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return err
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if dst == nil {
			return nil
		}
		writeJSONError(w, http.StatusBadRequest, "request body must not be empty")
		return io.EOF
	}
	if trimmed[0] != '{' {
		writeJSONError(w, http.StatusBadRequest, "request body must be a JSON object")
		return errors.New("request body must be a JSON object")
	}

	target := dst
	if target == nil {
		target = &struct{}{}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		if errors.Is(err, domain.ErrValidation) {
			writeDomainError(w, err)
			return err
		}
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return err
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "unexpected trailing JSON content")
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func parseUUIDParam(w http.ResponseWriter, r *http.Request, param string) (uuid.UUID, bool) {
	raw := strings.TrimSpace(chi.URLParam(r, param))
	id, err := uuid.Parse(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid %s: expected UUID", param))
		return uuid.Nil, false
	}
	return id, true
}

func parseBoolQuery(w http.ResponseWriter, r *http.Request, key string, defaultVal bool) (bool, bool) {
	q := r.URL.Query()
	if !q.Has(key) {
		return defaultVal, true
	}
	v, err := strconv.ParseBool(strings.TrimSpace(q.Get(key)))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid boolean query parameter %q", key))
		return false, false
	}
	return v, true
}

func parseOptionalBoolQuery(w http.ResponseWriter, r *http.Request, key string) (*bool, bool) {
	q := r.URL.Query()
	if !q.Has(key) {
		return nil, true
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return nil, true
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid boolean query parameter %q", key))
		return nil, false
	}
	return &v, true
}

func parseOptionalUUIDQuery(w http.ResponseWriter, r *http.Request, key string) (*uuid.UUID, bool) {
	q := r.URL.Query()
	if !q.Has(key) {
		return nil, true
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid UUID query parameter %q", key))
		return nil, false
	}
	return &id, true
}

func parseOptionalIntQuery(w http.ResponseWriter, r *http.Request, key string) (int, bool, bool) {
	q := r.URL.Query()
	if !q.Has(key) {
		return 0, false, true
	}
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return 0, false, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid integer query parameter %q", key))
		return 0, false, false
	}
	return n, true, true
}
