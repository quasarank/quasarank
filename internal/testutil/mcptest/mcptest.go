// Package mcptest holds Model Context Protocol (MCP) client harnesses shared by test packages.
//
// It imports only the standard library and the official MCP Go SDK, so any test package (the
// cli tests and the mcptransport parity tests alike) can use it without an import cycle. The
// command under test is supplied as a closure, which keeps this package free of any dependency
// on internal/transport/cli.
package mcptest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LockedBuffer is a goroutine-safe bytes.Buffer for output captured while a command runs in a
// background goroutine.
type LockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *LockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the buffered bytes as a string.
func (b *LockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Len returns the number of buffered bytes.
func (b *LockedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// StdioRun runs an MCP stdio server reading JSON-RPC frames from stdin and writing them to
// stdout until stdin reaches EOF or the server stops. It returns the server's exit error.
type StdioRun func(stdin io.Reader, stdout io.Writer) error

// StdioServer is a stdio MCP server running in a background goroutine, connected over pipes.
type StdioServer struct {
	// Stdout records every byte the server wrote to its stdout.
	Stdout *LockedBuffer

	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	errCh   chan error
}

// StartStdio starts run in a background goroutine with piped stdin and stdout. The server's
// stdout pipe is closed when run returns, so a connected client observes EOF.
func StartStdio(run StdioRun) *StdioServer {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	s := &StdioServer{Stdout: &LockedBuffer{}, stdinW: stdinW, stdoutR: stdoutR, errCh: make(chan error, 1)}
	go func() {
		err := run(stdinR, stdoutW)
		_ = stdoutW.Close()
		s.errCh <- err
	}()
	return s
}

// Transport returns a client transport over the server's pipes. Every server stdout byte the
// client reads is also recorded in s.Stdout.
func (s *StdioServer) Transport() mcp.Transport {
	return &mcp.IOTransport{
		Reader: teeReadCloser{Reader: io.TeeReader(s.stdoutR, s.Stdout), Closer: s.stdoutR},
		Writer: s.stdinW,
	}
}

// Connect initializes client over the server's pipes.
func (s *StdioServer) Connect(ctx context.Context, client *mcp.Client) (*mcp.ClientSession, error) {
	return client.Connect(ctx, s.Transport(), nil)
}

// CloseStdin closes the server's stdin, which a stdio server treats as EOF.
func (s *StdioServer) CloseStdin() {
	_ = s.stdinW.Close()
}

// ErrStillRunning is returned by Wait when the server did not exit within the timeout.
var ErrStillRunning = errors.New("mcptest: stdio server still running after timeout")

// Wait returns the server's exit error, or ErrStillRunning when it did not exit within timeout.
func (s *StdioServer) Wait(timeout time.Duration) error {
	select {
	case err := <-s.errCh:
		return err
	case <-time.After(timeout):
		return ErrStillRunning
	}
}

type teeReadCloser struct {
	io.Reader
	io.Closer
}
