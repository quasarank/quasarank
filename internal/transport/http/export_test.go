package httpserver

import (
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

// SetShutdownTimeoutForTest shortens the graceful shutdown budget; call it before Serve.
func (s *Server) SetShutdownTimeoutForTest(d time.Duration) {
	s.shutdownTimeout = d
}
