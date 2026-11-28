package audit

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quasarank/quasarank/internal/config"
)

// RFC 9421 Web Bot Auth constants (Spec §3.2).
const (
	webBotAuthRequestLabel   = "sig1"
	webBotAuthRequestTag     = "web-bot-auth"
	webBotAuthRequestTTL     = 60 * time.Second
	webBotAuthDirectoryLabel = "binding0"
	webBotAuthDirectoryTag   = "http-message-signatures-directory"
	webBotAuthDirectoryTTL   = time.Hour

	signaturesDirectoryContentType  = "application/http-message-signatures-directory+json"
	signaturesDirectoryCacheControl = "public, max-age=300"
)

var errWebBotAuthNilRequest = errors.New("web bot auth: cannot sign a request without a URL")

// WebBotAuthOptions configures a WebBotAuthSigner. When ConfigProvider is non-nil it is
// consulted on every call; otherwise the static Config value is used.
type WebBotAuthOptions struct {
	Config         config.Config
	ConfigProvider func() config.Config
	Clock          func() time.Time
	Logger         *slog.Logger
}

// WebBotAuthSigner signs outbound crawler requests with RFC 9421 Ed25519 HTTP Message
// Signatures (Web Bot Auth) and serves the signed public key directory. It is active only
// when configuration provides both a valid private Ed25519 JWK and an https Signature-Agent origin.
type WebBotAuthSigner struct {
	cfgProvider func() config.Config
	clock       func() time.Time
	logger      *slog.Logger

	mu    sync.Mutex
	state *webBotAuthState
}

// webBotAuthState is an immutable snapshot derived from one (rawJWK, rawOrigin) pair, so a
// configuration change swaps key, keyid and origin together.
type webBotAuthState struct {
	rawJWK    string
	rawOrigin string

	origin          string // normalized https origin, "" when absent or invalid
	originAuthority string // origin authority without the default :443 port
	priv            ed25519.PrivateKey
	keyID           string
	directoryBody   []byte
}

func (s *webBotAuthState) enabled() bool {
	return s.priv != nil && s.origin != ""
}

// isOriginHost reports whether rawHost is the configured origin authority. The public
// directory is published at the https origin, so https default-port rules apply.
func (s *webBotAuthState) isOriginHost(rawHost string) bool {
	return s.originAuthority != "" && normalizeAuthority("https", rawHost) == s.originAuthority
}

// NewWebBotAuthSigner returns a signer backed by opts.ConfigProvider when non-nil or opts.Config otherwise.
func NewWebBotAuthSigner(opts WebBotAuthOptions) *WebBotAuthSigner {
	cfgProvider := opts.ConfigProvider
	if cfgProvider == nil {
		staticCfg := opts.Config
		cfgProvider = func() config.Config { return staticCfg }
	}
	s := &WebBotAuthSigner{cfgProvider: cfgProvider, clock: opts.Clock, logger: opts.Logger}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	return s
}

// current returns the cached state for the provider's current configuration, re-parsing (and
// warning about malformed input) only when the raw JWK or origin changed. The provider is
// read under the mutex so a caller holding a pre-swap snapshot cannot re-cache stale state
// after a newer caller cached the swapped one.
func (s *WebBotAuthSigner) current() *webBotAuthState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var crawler config.CrawlerConfig
	if s.cfgProvider != nil {
		crawler = s.cfgProvider().Crawler
	}
	if s.state != nil && s.state.rawJWK == crawler.WebBotAuthJWK && s.state.rawOrigin == crawler.SignatureAgentOrigin {
		return s.state
	}
	s.state = s.buildState(crawler.WebBotAuthJWK, crawler.SignatureAgentOrigin)
	return s.state
}

func (s *WebBotAuthSigner) buildState(rawJWK, rawOrigin string) *webBotAuthState {
	st := &webBotAuthState{rawJWK: rawJWK, rawOrigin: rawOrigin}
	if origin, err := config.NormalizeHTTPSOrigin(rawOrigin); err != nil {
		s.logger.Warn("web bot auth disabled: invalid crawler.signature_agent_origin; crawling unsigned", "error", err)
	} else if origin != "" {
		st.origin = origin
		st.originAuthority = normalizeAuthority("https", strings.TrimPrefix(origin, "https://"))
	}
	if strings.TrimSpace(rawJWK) == "" {
		return st
	}
	pubX, priv, err := config.ValidateEd25519PrivateJWK(rawJWK)
	if err != nil {
		// err is a static, secret-free validation error; the raw JWK is never logged.
		s.logger.Warn("web bot auth disabled: invalid crawler.web_bot_auth_jwk; crawling unsigned", "error", err)
		return st
	}
	st.priv = priv
	st.keyID = ComputeEd25519JWKThumbprint(pubX)
	// pubX is canonical base64url, so it needs no JSON escaping; "d" is never emitted.
	st.directoryBody = []byte(`{"keys":[{"kty":"OKP","crv":"Ed25519","x":"` + pubX + `"}]}`)
	return st
}

// Enabled reports whether both a valid JWK and an https Signature-Agent origin are configured.
func (s *WebBotAuthSigner) Enabled() bool {
	return s.current().enabled()
}

// SignatureAgentOrigin returns the advertised Signature-Agent origin, or "" when disabled.
func (s *WebBotAuthSigner) SignatureAgentOrigin() string {
	st := s.current()
	if !st.enabled() {
		return ""
	}
	return st.origin
}

// IsAllowedDirectoryHost reports whether a directory request's Host header is loopback
// (127.0.0.1 or localhost, any valid port) or exactly the configured Signature-Agent origin
// authority. The origin match does not depend on the JWK, so a reverse-proxied verifier sees
// 404 rather than a host rejection while signing is disabled.
func (s *WebBotAuthSigner) IsAllowedDirectoryHost(rawHost string) bool {
	host, port, ok := splitRequestHost(rawHost)
	if !ok {
		return false
	}
	if host == "127.0.0.1" || host == "localhost" {
		return true
	}
	return s.current().isOriginHost(formatHostPort(host, port))
}

// SignRequest adds Signature-Agent, Signature-Input and Signature (label sig1) covering
// ("@authority" "signature-agent"). It is a no-op when the signer is disabled.
func (s *WebBotAuthSigner) SignRequest(req *http.Request) error {
	if req == nil || req.URL == nil {
		return errWebBotAuthNilRequest
	}
	st := s.current()
	if !st.enabled() {
		return nil
	}
	rawAuthority := req.Host
	if rawAuthority == "" {
		rawAuthority = req.URL.Host
	}
	agent := strconv.Quote(st.origin)
	params := signatureParams(`"@authority" "signature-agent"`, s.clock(), webBotAuthRequestTTL, st.keyID, webBotAuthRequestTag)
	base := `"@authority": ` + normalizeAuthority(req.URL.Scheme, rawAuthority) + "\n" +
		`"signature-agent": ` + agent + "\n" +
		`"@signature-params": ` + params
	req.Header.Set("Signature-Agent", agent)
	req.Header.Set("Signature-Input", webBotAuthRequestLabel+"="+params)
	req.Header.Set("Signature", webBotAuthRequestLabel+"=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(st.priv, []byte(base)))+":")
	return nil
}

// ServeSignaturesDirectory serves GET/HEAD /.well-known/http-message-signatures-directory:
// 404 when disabled, otherwise the public JWK set (never "d") with a binding0 response
// signature covering ("@authority";req). Host admission is the caller's responsibility.
func (s *WebBotAuthSigner) ServeSignaturesDirectory(w http.ResponseWriter, r *http.Request) {
	st := s.current()
	if !st.enabled() {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	scheme := "http"
	if r.TLS != nil || st.isOriginHost(r.Host) {
		scheme = "https"
	}
	params := signatureParams(`"@authority";req`, s.clock(), webBotAuthDirectoryTTL, st.keyID, webBotAuthDirectoryTag)
	base := `"@authority";req: ` + normalizeAuthority(scheme, r.Host) + "\n" +
		`"@signature-params": ` + params

	h := w.Header()
	h.Set("Content-Type", signaturesDirectoryContentType)
	h.Set("Cache-Control", signaturesDirectoryCacheControl)
	h.Set("Content-Length", strconv.Itoa(len(st.directoryBody)))
	h.Set("Signature-Input", webBotAuthDirectoryLabel+"="+params)
	h.Set("Signature", webBotAuthDirectoryLabel+"=:"+base64.StdEncoding.EncodeToString(ed25519.Sign(st.priv, []byte(base)))+":")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(st.directoryBody)
	}
}

// ComputeEd25519JWKThumbprint returns the RFC 7638 SHA-256 JWK thumbprint (base64url,
// unpadded) of an Ed25519 public key given as its base64url "x" member.
func ComputeEd25519JWKThumbprint(pubBase64URL string) string {
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + pubBase64URL + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func signatureParams(components string, now time.Time, ttl time.Duration, keyID, tag string) string {
	created := now.Unix()
	return "(" + components + ")" +
		";created=" + strconv.FormatInt(created, 10) +
		";expires=" + strconv.FormatInt(created+int64(ttl/time.Second), 10) +
		`;keyid="` + keyID + `"` +
		`;alg="ed25519"` +
		`;tag="` + tag + `"`
}

// normalizeAuthority applies RFC 9421 §2.2.3: lowercase the host and drop the scheme's
// default port (:80 for http, :443 for https).
func normalizeAuthority(scheme, rawAuthority string) string {
	authority := strings.ToLower(strings.TrimSpace(rawAuthority))
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return authority
	}
	scheme = strings.ToLower(scheme)
	if port == "" || (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	return formatHostPort(host, port)
}

// splitRequestHost parses a Host header into a lowercase host and optional valid port,
// rejecting anything that is not a plain host[:port] authority.
func splitRequestHost(rawHost string) (host, port string, ok bool) {
	if rawHost == "" || strings.ContainsAny(rawHost, "/@?# \t\r\n") {
		return "", "", false
	}
	host, port, err := net.SplitHostPort(rawHost)
	if err != nil {
		if strings.Contains(rawHost, ":") {
			return "", "", false
		}
		host, port = rawHost, ""
	} else if !isValidPort(port) || host == "" {
		return "", "", false
	}
	return strings.ToLower(host), port, true
}
