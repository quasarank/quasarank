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

// RequestLogger logs sanitized HTTP request metadata (never query parameters, tokens, or
// cookies). The path passes through redactCapabilityPath, so share and embed capability
// tokens never reach the access log.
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
					slog.String("path", redactedRequestPath(r)),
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
	writeJSONErrorEnvelope(w, status, code, msg, nil, nil)
}

// jsonErrorEnvelope is the flat HTTP error envelope. retryable and
// retry_after_seconds are omitted when absent.
type jsonErrorEnvelope struct {
	Error             string `json:"error"`
	Code              string `json:"code"`
	Retryable         *bool  `json:"retryable,omitempty"`
	RetryAfterSeconds *int   `json:"retry_after_seconds,omitempty"`
}

// writeJSONErrorEnvelope is the single encoder of the flat error envelope
// {"error","code","retryable"?,"retry_after_seconds"?}.
func writeJSONErrorEnvelope(w http.ResponseWriter, status int, code, msg string, retryable *bool, retryAfterSeconds *int) {
	writeJSON(w, status, jsonErrorEnvelope{
		Error:             msg,
		Code:              code,
		Retryable:         retryable,
		RetryAfterSeconds: retryAfterSeconds,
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
	return decodeJSONBodyWithLimit(w, r, dst, maxRequestBodyBytes)
}

// decodeJSONBodyWithLimit is decodeJSONBody with an explicit body limit in bytes; a body
// over limit is a 413 PAYLOAD_TOO_LARGE naming the limit in whole MiB.
func decodeJSONBodyWithLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	if r.Body == nil {
		if dst == nil {
			return nil
		}
		writeJSONError(w, http.StatusBadRequest, "request body must not be empty")
		return io.EOF
	}

	limited := http.MaxBytesReader(w, r.Body, limit)
	defer limited.Close()

	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d MiB limit", limit>>20))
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

// decodeOptionalJSONBody is decodeJSONBody for actions whose body is optional: an absent
// or whitespace-only body leaves dst untouched. A non-empty body gets the same 1 MiB
// limit, object check and DisallowUnknownFields() decoding, and every failure has already
// been written to w.
func decodeOptionalJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	limited := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer limited.Close()
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d MiB limit", int64(maxRequestBodyBytes)>>20))
			return err
		}
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return decodeJSONBody(w, r, dst)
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

// redactedSegment replaces a capability token in a logged path.
const redactedSegment = "[redacted]"

// maxPathDecodeRounds bounds the repeated percent-decoding in redactCapabilityPath.
const maxPathDecodeRounds = 8

// redactedRequestPath is the only form of a request path that may be logged.
// It checks the path chi routes on (RawPath, when set) first and then the
// decoded Path, and returns the redacted form whenever either carries a
// capability token, so a token can never reach a log through either form.
func redactedRequestPath(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	if raw := r.URL.RawPath; raw != "" {
		if red := redactCapabilityPath(raw); red != raw {
			return red
		}
	}
	return redactCapabilityPath(r.URL.Path)
}

// redactCapabilityPath hides capability tokens in a path before it is logged:
// /r/share/<token> becomes /r/share/[redacted], /e/<token> becomes
// /e/[redacted] and /e/<token>/data becomes /e/[redacted]/data.
//
// It fails closed:
//   - The path is percent-decoded repeatedly (lenient: invalid escapes stay as
//     they are) until it is stable, and "\" is treated as "/". A path still
//     changing after maxPathDecodeRounds rounds is logged as /[redacted].
//   - A capability prefix is an "e" segment, or an "r" segment followed by a
//     "share" segment, at any depth and in any ASCII case. Empty and "."
//     segments are skipped. The prefix is checked BEFORE ".." is resolved, so
//     /e/..%2F<token> is still redacted.
//   - Everything after the prefix is replaced: the segments before the prefix
//     are kept, the prefix is written in lower case, and /data is kept only
//     when the rest is exactly <token>/data.
//   - If the literal segments carry no prefix, a second pass resolves ".." and
//     redacts a prefix that only appears after resolution (/r/x/../share/<t>).
//
// A path without a capability prefix, including the session-only /r/<reportId>
// and every /api route, is returned unchanged.
func redactCapabilityPath(p string) string {
	norm, stable := normalizeLoggedPath(p)
	if !stable {
		return "/" + redactedSegment
	}
	segs := strings.Split(norm, "/")
	if out, ok := redactLiteralSegments(segs); ok {
		return out
	}
	if out, ok := redactResolvedSegments(segs); ok {
		return out
	}
	return p
}

// normalizeLoggedPath percent-decodes p until it is stable and turns "\" into
// "/". stable is false when it still changes after maxPathDecodeRounds rounds.
func normalizeLoggedPath(p string) (string, bool) {
	cur := strings.ReplaceAll(p, `\`, "/")
	for range maxPathDecodeRounds {
		next := strings.ReplaceAll(percentDecodeLenient(cur), `\`, "/")
		if next == cur {
			return cur, true
		}
		cur = next
	}
	return cur, false
}

// percentDecodeLenient decodes every valid %XX escape and keeps any other "%".
func percentDecodeLenient(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if hi, lo := unhex(s[i+1]), unhex(s[i+2]); hi >= 0 && lo >= 0 {
				b.WriteByte(byte(hi<<4 | lo))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c && c <= 'f':
		return int(c-'a') + 10
	case 'A' <= c && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func isSkippedSegment(seg string) bool { return seg == "" || seg == "." }

// hasPathContent reports whether any segment is neither empty nor ".".
func hasPathContent(segs []string) bool {
	for _, seg := range segs {
		if !isSkippedSegment(seg) {
			return true
		}
	}
	return false
}

// nextContentIndex returns the index of the first non-skipped segment at or
// after from, or -1.
func nextContentIndex(segs []string, from int) int {
	for j := from; j < len(segs); j++ {
		if !isSkippedSegment(segs[j]) {
			return j
		}
	}
	return -1
}

// redactLiteralSegments finds the first capability prefix in the literal
// segments (".." is not resolved) that is followed by any content.
func redactLiteralSegments(segs []string) (string, bool) {
	var prefix []string
	for i, seg := range segs {
		if isSkippedSegment(seg) {
			continue
		}
		switch {
		case strings.EqualFold(seg, "e") && hasPathContent(segs[i+1:]):
			return capabilityLogPath(prefix, "e", segs[i+1:]), true
		case strings.EqualFold(seg, "r"):
			if j := nextContentIndex(segs, i+1); j >= 0 && strings.EqualFold(segs[j], "share") && hasPathContent(segs[j+1:]) {
				return capabilityLogPath(prefix, "r/share", segs[j+1:]), true
			}
		}
		prefix = append(prefix, seg)
	}
	return "", false
}

// redactResolvedSegments resolves ".." and redacts a capability prefix that
// only appears after resolution.
func redactResolvedSegments(segs []string) (string, bool) {
	var stack []string
	for i, seg := range segs {
		switch {
		case isSkippedSegment(seg):
			continue
		case seg == "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		n := len(stack)
		switch {
		case n >= 1 && strings.EqualFold(stack[n-1], "e"):
			return capabilityLogPath(stack[:n-1], "e", segs[i:]), true
		case n >= 2 && strings.EqualFold(stack[n-2], "r") && strings.EqualFold(stack[n-1], "share"):
			return capabilityLogPath(stack[:n-2], "r/share", segs[i:]), true
		}
		stack = append(stack, seg)
	}
	return "", false
}

// capabilityLogPath writes prefix segments, the lower-case capability prefix
// and [redacted], plus /data when rest is exactly <token>/data on an embed.
func capabilityLogPath(prefix []string, kind string, rest []string) string {
	var b strings.Builder
	for _, seg := range prefix {
		b.WriteString("/")
		b.WriteString(seg)
	}
	b.WriteString("/" + kind + "/" + redactedSegment)
	if kind == "e" && isTokenDataSuffix(rest) {
		b.WriteString("/data")
	}
	return b.String()
}

// isTokenDataSuffix reports whether the non-skipped segments are exactly a
// token (not "..") followed by "data".
func isTokenDataSuffix(rest []string) bool {
	var content []string
	for _, seg := range rest {
		if !isSkippedSegment(seg) {
			content = append(content, seg)
		}
	}
	return len(content) == 2 && content[0] != ".." && strings.EqualFold(content[1], "data")
}
