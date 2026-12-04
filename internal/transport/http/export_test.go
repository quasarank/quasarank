package httpserver

import (
	"io/fs"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPServerSessionsForTest returns every live MCP server session across the per-Host servers,
// so external tests can push server-to-client messages and assert session cleanup.
func (s *Server) MCPServerSessionsForTest() []*mcp.ServerSession {
	if s.mcp == nil {
		return nil
	}
	return s.mcp.liveSessions()
}

// WriteFirstPartyErrorForTest exposes writeFirstPartyError so tests can drive
// errors that no loopback fake produces.
func (s *Server) WriteFirstPartyErrorForTest(w http.ResponseWriter, r *http.Request, err error) {
	s.writeFirstPartyError(w, r, err)
}

// GoogleCallbackRedirectURIForTest exposes the default web callback derivation,
// so tests can prove it stays loopback even behind a Host the guard would reject.
func (s *Server) GoogleCallbackRedirectURIForTest(r *http.Request) string {
	return s.googleCallbackRedirectURI(r)
}

// SetShutdownTimeoutForTest shortens the graceful shutdown budget; call it before Serve.
func (s *Server) SetShutdownTimeoutForTest(d time.Duration) {
	s.shutdownTimeout = d
}

// RedactCapabilityPathForTest exposes redactCapabilityPath.
func RedactCapabilityPathForTest(p string) string {
	return redactCapabilityPath(p)
}

// WithWidgetFSForTest returns opts with the embed widget filesystem replaced, so
// tests can prove server construction fails fast on a module-less template.
func WithWidgetFSForTest(opts Options, fsys fs.FS) Options {
	opts.widgetFS = fsys
	return opts
}

// HandleDomainErrorForTest exposes handleDomainError so tests can assert its
// log redacts capability tokens.
func (s *Server) HandleDomainErrorForTest(w http.ResponseWriter, r *http.Request, err error) {
	s.handleDomainError(w, r, err)
}
