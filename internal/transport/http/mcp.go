package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const (
	// MCPPath is the exact Streamable HTTP MCP endpoint.
	MCPPath = "/mcp"
	// MCPSessionIdleTimeout closes stateful MCP sessions that receive no request for this long.
	MCPSessionIdleTimeout = 30 * time.Minute
	// MCPWWWAuthenticate is the challenge sent with every 401 from /mcp.
	MCPWWWAuthenticate = `Bearer realm="quasarank-local", error="invalid_token"`

	mcpAllowedMethods    = "GET, POST, DELETE, OPTIONS"
	mcpUnauthorizedBody  = `{"error":"unauthorized"}`
	mcpBearerScheme      = "bearer"
	mcpServerCacheLimit  = 16
	mcpSDKMinLogLevel    = slog.LevelWarn
	mcpServerBaseURLHead = "http://"

	// mcpAppsPeekLimit bounds how much of a POST body peekSupportsApps reads to
	// find MCP Apps support. A body whose capabilities sit past it counts as plain.
	mcpAppsPeekLimit = 64 << 10
	// mcpAppsKeySuffix and mcpPlainKeySuffix split the per-Host server cache by
	// MCP Apps support, so each client gets the matching initialize handshake.
	mcpAppsKeySuffix  = "|apps"
	mcpPlainKeySuffix = "|plain"
)

// MCPOptions mounts the Streamable HTTP MCP endpoint at MCPPath.
type MCPOptions struct {
	// Registry supplies the tools every per-Host MCP server exposes.
	Registry mcptransport.ToolRegistry
	// BearerToken returns the current mcp.bearer_token on every request. A nil func or an empty
	// result leaves /mcp open to loopback clients (HostOriginGuard still applies).
	BearerToken func() string
}

// mcpEndpoint is the mounted /mcp handler plus the per-Host server cache it serves from.
type mcpEndpoint struct {
	registry mcptransport.ToolRegistry
	version  string
	logger   *slog.Logger // Warn-level, redacting: the SDK logs session ids at Info.
	closing  <-chan struct{}

	servers sync.Map // lower-cased validated loopback r.Host + "|apps" or "|plain" -> *mcp.Server
	cached  atomic.Int32
	handler http.Handler
}

func newMCPEndpoint(opts *MCPOptions, version string, logger *slog.Logger, auth *BootstrapAuth, closing <-chan struct{}) *mcpEndpoint {
	e := &mcpEndpoint{
		registry: opts.Registry,
		version:  version,
		logger:   slog.New(&minLevelHandler{min: mcpSDKMinLogLevel, inner: logger.Handler()}),
		closing:  closing,
	}
	sdk := mcp.NewStreamableHTTPHandler(e.server, &mcp.StreamableHTTPOptions{
		Stateless:           false,
		JSONResponse:        true,
		SessionTimeout:      MCPSessionIdleTimeout,
		MaxRequestBodyBytes: mcptransport.MaxHTTPMCPBodyBytes,
		Logger:              e.logger,
	})
	authed := MCPAuthMiddleware(opts.BearerToken, auth)(e.streamPrep(sdk))
	e.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cross-origin preflights already received 403 from HostOriginGuard.
		if r.Method == http.MethodOptions {
			w.Header().Set("Allow", mcpAllowedMethods)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		authed.ServeHTTP(w, r)
	})
	return e
}

// streamPrep bounds POST bodies, exempts GET/POST from the server WriteTimeout (SSE streams and
// long tool calls), and ties the request context to server shutdown so open streams end.
func (e *mcpEndpoint) streamPrep(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, mcptransport.MaxHTTPMCPBodyBytes)
		}
		if r.Method == http.MethodGet || r.Method == http.MethodPost {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
			ctx, cancel := context.WithCancel(withMCPApps(r.Context(), peekSupportsApps(r)))
			defer cancel()
			go func() {
				select {
				case <-e.closing:
					cancel()
				case <-ctx.Done():
				}
			}()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// server returns the cached *mcp.Server for r.Host and the request's MCP Apps support, so
// CallerInfo.BaseURL matches the address the client used and an Apps client's initialize gets
// the resources capability while a plain client's does not. HostOriginGuard has already
// restricted r.Host to 127.0.0.1 or localhost with a valid port; the cache is bounded, and keys
// past the bound get an uncached server. The SDK calls server for every request but uses the
// result only to open new sessions: a request with a session id stays on its session's
// server, whose negotiation middleware still honors per-request _meta.
func (e *mcpEndpoint) server(r *http.Request) *mcp.Server {
	host := strings.ToLower(r.Host)
	apps := mcpAppsFrom(r.Context())
	key := host + mcpPlainKeySuffix
	if apps {
		key = host + mcpAppsKeySuffix
	}
	if cached, ok := e.servers.Load(key); ok {
		return cached.(*mcp.Server)
	}
	srv := mcptransport.NewServer(e.registry, mcptransport.ServerOptions{
		Version:      e.version,
		Source:       mcptransport.SourceHTTP,
		BaseURL:      mcpServerBaseURLHead + host,
		SupportsApps: apps,
		Logger:       e.logger,
	})
	if e.cached.Load() >= mcpServerCacheLimit {
		return srv
	}
	actual, loaded := e.servers.LoadOrStore(key, srv)
	if !loaded {
		e.cached.Add(1)
	}
	return actual.(*mcp.Server)
}

type mcpAppsKey struct{}

// withMCPApps records the request's peeked MCP Apps support in ctx.
func withMCPApps(ctx context.Context, apps bool) context.Context {
	return context.WithValue(ctx, mcpAppsKey{}, apps)
}

// mcpAppsFrom returns the MCP Apps support recorded by withMCPApps; false when absent.
func mcpAppsFrom(ctx context.Context) bool {
	apps, _ := ctx.Value(mcpAppsKey{}).(bool)
	return apps
}

// mcpPeekMessage is the part of one JSON-RPC message that carries MCP Apps support.
type mcpPeekMessage struct {
	Method string `json:"method"`
	Params struct {
		Capabilities *mcp.ClientCapabilities `json:"capabilities"`
		Meta         map[string]any          `json:"_meta"`
	} `json:"params"`
}

// peekSupportsApps reports whether a POST body advertises MCP Apps support, through initialize
// params.capabilities.extensions or a per-request _meta clientCapabilities. It reads at most
// mcpAppsPeekLimit bytes and always restores the complete body for the SDK, so it never fails
// the request: a read or decode error, a batch, or capabilities past the limit mean plain (the
// plain server's negotiation middleware still reads the session capabilities). The body is
// never logged.
func peekSupportsApps(r *http.Request) bool {
	if r.Method != http.MethodPost || r.Body == nil || r.Body == http.NoBody {
		return false
	}
	peeked, _ := io.ReadAll(io.LimitReader(r.Body, mcpAppsPeekLimit))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peeked), r.Body), r.Body}
	var msg mcpPeekMessage
	if err := json.Unmarshal(peeked, &msg); err != nil {
		return false
	}
	if msg.Method == "initialize" && mcptransport.SupportsAppsFromCapabilities(msg.Params.Capabilities) {
		return true
	}
	return mcptransport.SupportsAppsFromMeta(msg.Params.Meta)
}

// liveSessions returns every open session across the cached per-Host servers.
func (e *mcpEndpoint) liveSessions() []*mcp.ServerSession {
	var out []*mcp.ServerSession
	e.servers.Range(func(_, v any) bool {
		for ss := range v.(*mcp.Server).Sessions() {
			out = append(out, ss)
		}
		return true
	})
	return out
}

// closeSessions starts closing every open session concurrently and returns a channel that is
// closed once all of them have closed, releasing their goroutines and idle timers. It never
// blocks: ServerSession.Close waits for in-flight tool handlers, which run on the detached
// connection context and may be stuck, so Serve bounds the wait by the shutdown budget.
func (e *mcpEndpoint) closeSessions() <-chan struct{} {
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, ss := range e.liveSessions() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ss.Close()
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return done
}

// MCPAuthMiddleware guards /mcp. When token is nil or returns "", requests pass (loopback-open;
// HostOriginGuard has already run). Otherwise a request passes with a matching
// "Authorization: Bearer <token>" (constant-time) or a valid lab_session cookie; anything else
// receives 401 with MCPWWWAuthenticate and {"error":"unauthorized"}. The token is read on every
// request, so a rotation through PATCH /api/v1/settings applies to the very next request.
func MCPAuthMiddleware(token func() string, auth *BootstrapAuth) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want := ""
			if token != nil {
				want = token()
			}
			if want == "" || bearerMatches(r, want) || sessionCookieValid(r, auth) {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", MCPWWWAuthenticate)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(mcpUnauthorizedBody))
		})
	}
}

// bearerMatches reports whether r carries exactly one "Authorization: Bearer <want>" header.
// The scheme is case-insensitive (RFC 9110 section 11.1). Both values are hashed before the
// constant-time compare, so neither the token bytes nor its length leak through timing.
func bearerMatches(r *http.Request, want string) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	scheme, candidate, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, mcpBearerScheme) || candidate == "" {
		return false
	}
	got := sha256.Sum256([]byte(candidate))
	exp := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(got[:], exp[:]) == 1
}

func sessionCookieValid(r *http.Request, auth *BootstrapAuth) bool {
	if auth == nil {
		return false
	}
	cookie, err := r.Cookie(SessionCookieName)
	return err == nil && auth.VerifySession(cookie.Value)
}

// minLevelHandler drops records below min before they reach inner.
type minLevelHandler struct {
	min   slog.Level
	inner slog.Handler
}

func (h *minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.inner.Enabled(ctx, level)
}

func (h *minLevelHandler) Handle(ctx context.Context, rec slog.Record) error {
	if rec.Level < h.min {
		return nil
	}
	return h.inner.Handle(ctx, rec)
}

func (h *minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &minLevelHandler{min: h.min, inner: h.inner.WithAttrs(attrs)}
}

func (h *minLevelHandler) WithGroup(name string) slog.Handler {
	return &minLevelHandler{min: h.min, inner: h.inner.WithGroup(name)}
}
