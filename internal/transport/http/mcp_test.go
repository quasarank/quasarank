package httpserver_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const (
	// Both tokens are valid RFC 6750 token68 values of at least 32 characters.
	mcpTestTokenA = "G4-TOKEN-A-CANARY-0123456789abcdefghijklmnop"
	mcpTestTokenB = "G4-TOKEN-B-CANARY-qrstuvwxyz9876543210ABCDEF"

	mcpTestInitializeBody   = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"g4-test","version":"1"}}}`
	mcpTestInitializedBody  = `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`
	mcpTestSessionHeader    = "Mcp-Session-Id"
	mcpTestUnauthorizedBody = `{"error":"unauthorized"}`
)

// mcpHTTPHarness serves a full httpserver (with Options.MCP) on a loopback listener.
type mcpHTTPHarness struct {
	srv    *httpserver.Server
	base   string
	host   string
	logs   *g6LogBuffer
	cookie *http.Cookie
	client *http.Client

	mu     sync.Mutex
	bodies strings.Builder
}

type mcpHTTPHarnessOptions struct {
	token    func() string
	projects *projects.Service
	context  *projctx.Service
	write    time.Duration
	// registry overrides the default Loop 1 registry.
	registry mcptransport.ToolRegistry
	// shutdown overrides the graceful shutdown budget (serve mode only).
	shutdown time.Duration
	// serve runs srv.Serve on a listener whose context the test cancels; otherwise the
	// handler is served through httptest.NewServer.
	serve bool
}

type mcpHTTPResponse struct {
	status int
	header http.Header
	body   string
}

// mcpReq mutates an outgoing request (auth headers, Host, Origin, session id).
type mcpReq func(*http.Request)

func withBearer(tok string) mcpReq {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func withHeader(k, v string) mcpReq {
	return func(r *http.Request) { r.Header.Set(k, v) }
}

func withHost(host string) mcpReq {
	return func(r *http.Request) { r.Host = host }
}

func withCookie(c *http.Cookie) mcpReq {
	return func(r *http.Request) { r.AddCookie(c) }
}

func withSession(id string) mcpReq {
	return withHeader(mcpTestSessionHeader, id)
}

func newMCPHTTPHarness(t *testing.T, o mcpHTTPHarnessOptions) (*mcpHTTPHarness, func()) {
	t.Helper()
	logs := &g6LogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var reg mcptransport.ToolRegistry = o.registry
	if reg == nil {
		defaultReg, err := mcptransport.NewDefaultRegistry(mcptransport.ToolDeps{
			ProjectToolDeps: mcptransport.ProjectToolDeps{Projects: o.projects, Context: o.context},
			Logger:          logger,
		})
		if err != nil {
			t.Fatalf("NewDefaultRegistry: %v", err)
		}
		reg = defaultReg
	}
	providerReg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{})
	if err != nil {
		t.Fatalf("provider.NewRegistry: %v", err)
	}
	srv, err := httpserver.New(httpserver.Options{
		Config:       config.DefaultConfig(),
		Version:      "0.7.0-test",
		Registry:     providerReg,
		WriteTimeout: o.write,
		Logger:       logger,
		Projects:     o.projects,
		MCP:          &httpserver.MCPOptions{Registry: reg, BearerToken: o.token},
	})
	if err != nil {
		t.Fatalf("httpserver.New: %v", err)
	}

	h := &mcpHTTPHarness{srv: srv, logs: logs, client: &http.Client{Timeout: 30 * time.Second}}
	var stop func()
	if o.shutdown > 0 {
		srv.SetShutdownTimeoutForTest(o.shutdown)
	}
	if o.serve {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- srv.Serve(ctx, ln) }()
		h.host = ln.Addr().String()
		var once sync.Once
		stop = func() {
			once.Do(func() {
				cancel()
				select {
				case err := <-errCh:
					if err != nil {
						t.Errorf("Serve returned %v on shutdown", err)
					}
				case <-time.After(3 * time.Second):
					t.Errorf("Serve did not return within 3s of context cancel")
				}
			})
		}
	} else {
		ts := httptest.NewServer(srv.Handler())
		h.host = strings.TrimPrefix(ts.URL, "http://")
		stop = ts.Close
	}
	h.base = "http://" + h.host
	t.Cleanup(stop)

	h.cookie = h.exchangeCookie(t)
	return h, stop
}

func (h *mcpHTTPHarness) exchangeCookie(t *testing.T) *http.Cookie {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.base+"/api/v1/auth/exchange", strings.NewReader(`{"token":"`+h.srv.BootstrapToken()+`"}`))
	if err != nil {
		t.Fatalf("new exchange request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("auth exchange: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth exchange status = %d", resp.StatusCode)
	}
	return findCookie(t, resp.Cookies(), httpserver.SessionCookieName)
}

func (h *mcpHTTPHarness) do(t *testing.T, method, path, body string, mut ...mcpReq) mcpHTTPResponse {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.base+path, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	for _, m := range mut {
		m(req)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s body: %v", method, path, err)
	}
	h.mu.Lock()
	h.bodies.Write(data)
	h.bodies.WriteString("\n")
	h.mu.Unlock()
	return mcpHTTPResponse{status: resp.StatusCode, header: resp.Header, body: string(data)}
}

func (h *mcpHTTPHarness) post(t *testing.T, body string, mut ...mcpReq) mcpHTTPResponse {
	t.Helper()
	return h.do(t, http.MethodPost, httpserver.MCPPath, body, mut...)
}

// initialize asserts a successful stateful initialize and returns the session id.
func (h *mcpHTTPHarness) initialize(t *testing.T, label string, mut ...mcpReq) string {
	t.Helper()
	resp := h.post(t, mcpTestInitializeBody, mut...)
	if resp.status != http.StatusOK {
		t.Fatalf("%s: initialize status = %d, want 200 (body=%q)", label, resp.status, resp.body)
	}
	if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s: initialize Content-Type = %q, want application/json", label, ct)
	}
	var msg struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(resp.body), &msg); err != nil || msg.Result.ProtocolVersion == "" {
		t.Fatalf("%s: initialize body = %q (err=%v)", label, resp.body, err)
	}
	if msg.Result.ServerInfo.Name != mcptransport.ServerName || msg.Result.ServerInfo.Version != "0.7.0-test" {
		t.Fatalf("%s: serverInfo = %+v", label, msg.Result.ServerInfo)
	}
	id := resp.header.Get(mcpTestSessionHeader)
	if id == "" {
		t.Fatalf("%s: initialize returned no %s header", label, mcpTestSessionHeader)
	}
	return id
}

// initializeAndClose runs initialize and then DELETEs the session with the same credentials,
// so no server session outlives the assertion.
func (h *mcpHTTPHarness) initializeAndClose(t *testing.T, label string, mut ...mcpReq) {
	t.Helper()
	id := h.initialize(t, label, mut...)
	del := h.do(t, http.MethodDelete, httpserver.MCPPath, "", append(mut, withSession(id))...)
	if del.status < 200 || del.status > 299 {
		t.Fatalf("%s: DELETE session status = %d (body=%q)", label, del.status, del.body)
	}
}

func assertMCPUnauthorized(t *testing.T, label string, resp mcpHTTPResponse) {
	t.Helper()
	if resp.status != http.StatusUnauthorized {
		t.Fatalf("%s: status = %d, want 401 (body=%q)", label, resp.status, resp.body)
	}
	if got := resp.header.Get("WWW-Authenticate"); got != httpserver.MCPWWWAuthenticate {
		t.Fatalf("%s: WWW-Authenticate = %q, want %q", label, got, httpserver.MCPWWWAuthenticate)
	}
	if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s: Content-Type = %q, want application/json", label, ct)
	}
	if strings.TrimSpace(resp.body) != mcpTestUnauthorizedBody {
		t.Fatalf("%s: body = %q, want %s", label, resp.body, mcpTestUnauthorizedBody)
	}
}

func assertMCPStatus(t *testing.T, label string, resp mcpHTTPResponse, want int) {
	t.Helper()
	if resp.status != want {
		t.Fatalf("%s: status = %d, want %d (body=%q)", label, resp.status, want, resp.body)
	}
}

func TestMCPHTTP_UnmountedWhenOptionsMCPNil(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, httpserver.Options{})
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions} {
		req := httptest.NewRequest(method, "http://127.0.0.1:7810"+httpserver.MCPPath, strings.NewReader(mcpTestInitializeBody))
		req.Host = "127.0.0.1:7810"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s /mcp without Options.MCP = %d, want 404 (body=%q)", method, rec.Code, rec.Body.String())
		}
	}
}

func TestMCPHTTP_AuthMatrix(t *testing.T) {
	pool := openIter2TestPool(t)
	projSvc := projects.NewService(postgres.NewProjectRepository(pool))

	var token atomic.Value
	token.Store("")
	h, _ := newMCPHTTPHarness(t, mcpHTTPHarnessOptions{
		token:    func() string { return token.Load().(string) },
		projects: projSvc,
		context:  projctx.NewService(postgres.NewContextStore(pool), projSvc),
	})
	sameOrigin := withHeader("Origin", h.base)
	evilHost := withHost("evil.example.com")
	evilOrigin := withHeader("Origin", "http://evil.example.com")

	if httpserver.MCPPath != "/mcp" {
		t.Fatalf("MCPPath = %q", httpserver.MCPPath)
	}
	if httpserver.MCPWWWAuthenticate != `Bearer realm="quasarank-local", error="invalid_token"` {
		t.Fatalf("MCPWWWAuthenticate = %q", httpserver.MCPWWWAuthenticate)
	}

	// Token unset: loopback-open, HostOriginGuard still first.
	h.initializeAndClose(t, "unset, no Origin")
	h.initializeAndClose(t, "unset, same-origin Origin", sameOrigin)
	assertMCPStatus(t, "unset, evil Host", h.post(t, mcpTestInitializeBody, evilHost), http.StatusForbidden)
	assertMCPStatus(t, "unset, evil Origin", h.post(t, mcpTestInitializeBody, evilOrigin), http.StatusForbidden)

	// Token set.
	token.Store(mcpTestTokenA)
	basic := base64.StdEncoding.EncodeToString([]byte("user:" + mcpTestTokenA))
	assertMCPUnauthorized(t, "set, no auth", h.post(t, mcpTestInitializeBody))
	assertMCPUnauthorized(t, "set, wrong bearer", h.post(t, mcpTestInitializeBody, withBearer(mcpTestTokenB)))
	assertMCPUnauthorized(t, "set, token prefix", h.post(t, mcpTestInitializeBody, withBearer(mcpTestTokenA[:32])))
	assertMCPUnauthorized(t, "set, Basic scheme", h.post(t, mcpTestInitializeBody, withHeader("Authorization", "Basic "+basic)))
	assertMCPUnauthorized(t, "set, raw token without scheme", h.post(t, mcpTestInitializeBody, withHeader("Authorization", mcpTestTokenA)))
	assertMCPUnauthorized(t, "set, empty bearer", h.post(t, mcpTestInitializeBody, withHeader("Authorization", "Bearer ")))
	assertMCPUnauthorized(t, "set, forged cookie", h.post(t, mcpTestInitializeBody, withCookie(&http.Cookie{Name: httpserver.SessionCookieName, Value: mcpTestTokenA})))
	assertMCPUnauthorized(t, "set, GET without auth", h.do(t, http.MethodGet, httpserver.MCPPath, "", withHeader("Accept", "text/event-stream"), withSession("abc")))
	assertMCPUnauthorized(t, "set, DELETE without auth", h.do(t, http.MethodDelete, httpserver.MCPPath, "", withSession("abc")))

	h.initializeAndClose(t, "set, correct bearer", withBearer(mcpTestTokenA))
	h.initializeAndClose(t, "set, bearer scheme is case-insensitive", withHeader("Authorization", "bearer "+mcpTestTokenA))
	h.initializeAndClose(t, "set, valid lab_session cookie", withCookie(h.cookie))
	h.initializeAndClose(t, "set, cookie with wrong bearer", withCookie(h.cookie), withBearer(mcpTestTokenB))
	assertMCPStatus(t, "set, correct bearer but evil Host", h.post(t, mcpTestInitializeBody, withBearer(mcpTestTokenA), evilHost), http.StatusForbidden)
	assertMCPStatus(t, "set, correct bearer but evil Origin", h.post(t, mcpTestInitializeBody, withBearer(mcpTestTokenA), evilOrigin), http.StatusForbidden)

	// The MCP bearer token is scoped to /mcp; it never unlocks the session-protected REST API.
	assertMCPStatus(t, "bearer on /api/v1/session", h.do(t, http.MethodGet, "/api/v1/session", "", withBearer(mcpTestTokenA)), http.StatusUnauthorized)
	assertMCPStatus(t, "cookie on /api/v1/session", h.do(t, http.MethodGet, "/api/v1/session", "", withCookie(h.cookie)), http.StatusOK)

	// OPTIONS: same-origin 204 with Allow (even without auth); foreign Origin 403.
	opts := h.do(t, http.MethodOptions, httpserver.MCPPath, "", sameOrigin)
	assertMCPStatus(t, "OPTIONS same-origin", opts, http.StatusNoContent)
	if got := opts.header.Get("Allow"); got != "GET, POST, DELETE, OPTIONS" {
		t.Fatalf("OPTIONS Allow = %q", got)
	}
	assertMCPStatus(t, "OPTIONS foreign Origin", h.do(t, http.MethodOptions, httpserver.MCPPath, "", evilOrigin), http.StatusForbidden)

	// A body over MaxHTTPMCPBodyBytes is rejected before any session is created.
	before := len(h.srv.MCPServerSessionsForTest())
	pad := strings.Repeat("a", mcptransport.MaxHTTPMCPBodyBytes)
	big := h.post(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"pad":"`+pad+`"}}`, withBearer(mcpTestTokenA))
	if big.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413 (body=%q)", big.status, big.body)
	}
	if big.header.Get(mcpTestSessionHeader) != "" || len(h.srv.MCPServerSessionsForTest()) != before {
		t.Fatalf("oversized body created a session")
	}

	// The token never appears in request logs, SafeSummary or any response body.
	cfg := config.DefaultConfig()
	cfg.MCP.BearerToken = mcpTestTokenA
	summary, err := json.Marshal(cfg.SafeSummary())
	if err != nil {
		t.Fatalf("marshal SafeSummary: %v", err)
	}
	logs := h.logs.String()
	h.mu.Lock()
	bodies := h.bodies.String()
	h.mu.Unlock()
	for label, text := range map[string]string{"request logs": logs, "SafeSummary": string(summary), "response bodies": bodies} {
		if strings.Contains(text, mcpTestTokenA) || strings.Contains(text, mcpTestTokenA[:24]) {
			t.Fatalf("%s leak the MCP bearer token", label)
		}
	}
	if !strings.Contains(logs, "path=/mcp") {
		t.Fatalf("RequestLogger did not log /mcp requests: %s", logs)
	}
	if strings.Contains(logs, "session_id") || strings.Contains(logs, "Authorization") || strings.Contains(logs, "lab_session") {
		t.Fatalf("logs carry SDK session ids or credentials: %s", logs)
	}
	if len(h.srv.MCPServerSessionsForTest()) != 0 {
		t.Fatalf("server sessions leaked after the matrix: %d", len(h.srv.MCPServerSessionsForTest()))
	}
}

func TestMCPHTTP_TokenProviderRotationAndSessionInvalidation(t *testing.T) {
	pool := openIter2TestPool(t)
	projSvc := projects.NewService(postgres.NewProjectRepository(pool))

	var currentToken atomic.Value
	currentToken.Store("")
	h, _ := newMCPHTTPHarness(t, mcpHTTPHarnessOptions{
		token:    func() string { return currentToken.Load().(string) },
		projects: projSvc,
		context:  projctx.NewService(postgres.NewContextStore(pool), projSvc),
	})

	// Retired /api/v1/settings must return 404.
	retired := h.do(t, http.MethodPatch, "/api/v1/settings", `{"values":{"mcp.bearer_token":"`+mcpTestTokenA+`"}}`,
		withHeader("Content-Type", "application/json"), withCookie(h.cookie))
	assertMCPStatus(t, "retired PATCH /api/v1/settings", retired, http.StatusNotFound)

	h.initializeAndClose(t, "default: loopback-open")

	currentToken.Store(mcpTestTokenA)
	assertMCPUnauthorized(t, "A set: no auth", h.post(t, mcpTestInitializeBody))
	sessionA := h.initialize(t, "A set: bearer A", withBearer(mcpTestTokenA))

	currentToken.Store(mcpTestTokenB)
	assertMCPUnauthorized(t, "B set: bearer A", h.post(t, mcpTestInitializeBody, withBearer(mcpTestTokenA)))
	// An established session does not outlive the rotation for the old token.
	assertMCPUnauthorized(t, "B set: bearer A on existing session", h.post(t, mcpTestInitializedBody, withBearer(mcpTestTokenA), withSession(sessionA)))
	h.initializeAndClose(t, "B set: bearer B", withBearer(mcpTestTokenB))
	del := h.do(t, http.MethodDelete, httpserver.MCPPath, "", withBearer(mcpTestTokenB), withSession(sessionA))
	assertMCPStatus(t, "B set: DELETE session A with bearer B", del, http.StatusNoContent)

	currentToken.Store("")
	h.initializeAndClose(t, "cleared: loopback-open again")

	h.mu.Lock()
	bodies := h.bodies.String()
	h.mu.Unlock()
	for _, tok := range []string{mcpTestTokenA, mcpTestTokenB} {
		if strings.Contains(h.logs.String(), tok) || strings.Contains(bodies, tok) {
			t.Fatalf("a rotated token leaked into logs or response bodies")
		}
	}
}

func TestMCPHTTP_SessionLifecycleAndGracefulShutdown(t *testing.T) {
	if mcptransport.MaxHTTPMCPBodyBytes != 10<<20 {
		t.Fatalf("MaxHTTPMCPBodyBytes = %d", mcptransport.MaxHTTPMCPBodyBytes)
	}
	if httpserver.MCPSessionIdleTimeout != 30*time.Minute {
		t.Fatalf("MCPSessionIdleTimeout = %v, want 30m", httpserver.MCPSessionIdleTimeout)
	}
	h, stop := newMCPHTTPHarness(t, mcpHTTPHarnessOptions{write: 200 * time.Millisecond, serve: true})

	// DELETE terminates a session; repeating it, or a random id, is 404.
	idA := h.initialize(t, "session A")
	assertMCPStatus(t, "DELETE session A", h.do(t, http.MethodDelete, httpserver.MCPPath, "", withSession(idA)), http.StatusNoContent)
	assertMCPStatus(t, "DELETE session A again", h.do(t, http.MethodDelete, httpserver.MCPPath, "", withSession(idA)), http.StatusNotFound)
	assertMCPStatus(t, "DELETE random session", h.do(t, http.MethodDelete, httpserver.MCPPath, "", withSession("NOPE7QKZ3XG2WJ4YV5")), http.StatusNotFound)
	assertMCPStatus(t, "GET random session", h.do(t, http.MethodGet, httpserver.MCPPath, "", withHeader("Accept", "text/event-stream"), withSession("NOPE7QKZ3XG2WJ4YV5")), http.StatusNotFound)

	// Session B opens the standalone SSE stream.
	idB := h.initialize(t, "session B")
	assertMCPStatus(t, "notifications/initialized", h.post(t, mcpTestInitializedBody, withSession(idB)), http.StatusAccepted)

	streamCtx, cancelStream := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStream()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, h.base+httpserver.MCPPath, nil)
	if err != nil {
		t.Fatalf("new GET request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(mcpTestSessionHeader, idB)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("GET /mcp = %d %q, want 200 text/event-stream", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	opened := time.Now()

	lines := make(chan string, 64)
	streamDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		streamDone <- sc.Err()
		close(lines)
	}()

	// Push a server-to-client ping well past the 200ms WriteTimeout and answer it over POST.
	time.Sleep(600 * time.Millisecond)
	var ss *mcp.ServerSession
	for _, cand := range h.srv.MCPServerSessionsForTest() {
		if cand.ID() == idB {
			ss = cand
		}
	}
	if ss == nil {
		t.Fatalf("server session %s not found", idB)
	}
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelPing()
	pingErr := make(chan error, 1)
	go func() { pingErr <- ss.Ping(pingCtx, nil) }()

	var pingID json.RawMessage
	for pingID == nil {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("SSE stream closed before the ping arrived (%v after open)", time.Since(opened))
			}
			data, isData := strings.CutPrefix(line, "data: ")
			if !isData {
				continue
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal([]byte(data), &msg) == nil && msg.Method == "ping" {
				pingID = msg.ID
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no ping event on the SSE stream")
		}
	}
	if elapsed := time.Since(opened); elapsed < 500*time.Millisecond {
		t.Fatalf("ping arrived after %v, want > 500ms to prove the write deadline is cleared", elapsed)
	}
	reply := h.post(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, pingID), withSession(idB))
	if reply.status != http.StatusAccepted && reply.status != http.StatusOK {
		t.Fatalf("ping reply POST status = %d (body=%q)", reply.status, reply.body)
	}
	if err := <-pingErr; err != nil {
		t.Fatalf("server ping over the SSE stream: %v", err)
	}

	// Graceful shutdown with the stream still open: Serve returns within 3s and the stream ends.
	shutdownStart := time.Now()
	stop()
	if elapsed := time.Since(shutdownStart); elapsed > 3*time.Second {
		t.Fatalf("Serve took %v to return with an open GET stream", elapsed)
	}
	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE stream still open 3s after shutdown")
	}
	if n := len(h.srv.MCPServerSessionsForTest()); n != 0 {
		t.Fatalf("%d MCP sessions survived shutdown", n)
	}
}

// blockingToolRegistry serves one tool whose handler ignores its context and blocks until
// release is closed, like a handler stuck on an exhausted pool.
func blockingToolRegistry(t *testing.T, started chan<- struct{}, release <-chan struct{}) mcptransport.ToolRegistry {
	t.Helper()
	var once sync.Once
	reg, err := mcptransport.NewRegistry(mcptransport.RegistryOptions{Logger: slog.New(slog.DiscardHandler)}, mcptransport.ToolDefinition{
		Name:         "block_until_released",
		Title:        "Block Until Released",
		Description:  "Test tool that blocks until the test releases it.",
		InputSchema:  mcptransport.ObjectSchema(map[string]any{}),
		OutputSchema: mcptransport.OpenObjectSchema(map[string]any{"ok": map[string]any{"type": "boolean"}}),
		Group:        "projects",
		Annotations:  &mcptransport.ToolAnnotations{ReadOnlyHint: true},
		Handler: func(context.Context, json.RawMessage) (mcptransport.ToolOutput, error) {
			once.Do(func() { close(started) })
			<-release
			return mcptransport.ToolOutput{Text: "released", StructuredContent: map[string]any{"ok": true}}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

// mcpEndpointGoroutines returns the stacks of goroutines running httpserver MCP endpoint code.
// Stack frames name the import path, not the package name, so the filter is
// ".../transport/http.(*mcpEndpoint)".
func mcpEndpointGoroutines() []string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	var out []string
	for _, g := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(g, "transport/http.(*mcpEndpoint)") {
			out = append(out, g)
		}
	}
	return out
}

func TestMCPHTTP_ShutdownBoundedWithInFlightToolCall(t *testing.T) {
	const budget = 500 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseHandler)

	h, stop := newMCPHTTPHarness(t, mcpHTTPHarnessOptions{
		registry: blockingToolRegistry(t, started, release),
		shutdown: budget,
		serve:    true,
	})

	// Session A runs the stuck tool call; session B holds an idle standalone SSE stream.
	idA := h.initialize(t, "session A")
	assertMCPStatus(t, "A initialized", h.post(t, mcpTestInitializedBody, withSession(idA)), http.StatusAccepted)
	idB := h.initialize(t, "session B")
	assertMCPStatus(t, "B initialized", h.post(t, mcpTestInitializedBody, withSession(idB)), http.StatusAccepted)

	callDone := make(chan struct{})
	go func() {
		defer close(callDone)
		req, err := http.NewRequest(http.MethodPost, h.base+httpserver.MCPPath,
			strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"block_until_released","arguments":{}}}`))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(mcpTestSessionHeader, idA)
		if resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tool handler never started")
	}

	streamCtx, cancelStream := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStream()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, h.base+httpserver.MCPPath, nil)
	if err != nil {
		t.Fatalf("new GET request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(mcpTestSessionHeader, idB)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp status = %d", resp.StatusCode)
	}
	streamDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		close(streamDone)
	}()

	// Serve must return within the shutdown budget although the handler is still blocked.
	shutdownStart := time.Now()
	stop()
	if elapsed := time.Since(shutdownStart); elapsed > budget+time.Second {
		t.Fatalf("Serve took %v to return with a blocked tool call, budget %v", elapsed, budget)
	}
	select {
	case <-streamDone:
	case <-time.After(time.Second):
		t.Fatal("idle SSE stream still open 1s after shutdown")
	}
	select {
	case <-callDone:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight tools/call request still open 3s after shutdown")
	}

	// The probe must see the close goroutines still waiting on the stuck handler;
	// otherwise the zero-count check below would pass vacuously.
	if n := len(mcpEndpointGoroutines()); n == 0 {
		t.Fatal("goroutine probe sees no mcpEndpoint goroutines while the tool handler is still blocked")
	}

	// Releasing the handler lets the stuck session close; nothing stays blocked.
	releaseHandler()
	deadline := time.Now().Add(3 * time.Second)
	for len(h.srv.MCPServerSessionsForTest()) != 0 || len(mcpEndpointGoroutines()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("after release: %d sessions open, endpoint goroutines:\n%s",
				len(h.srv.MCPServerSessionsForTest()), strings.Join(mcpEndpointGoroutines(), "\n\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
