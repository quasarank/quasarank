package cli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestNewCLIWarnLogger_RedactsAndDropsInfo pins the properties of the logger that
// openDBServicesWithOptions wires into every DB-backed service: redacting, Warn+ only.
func TestNewCLIWarnLogger_RedactsAndDropsInfo(t *testing.T) {
	var buf bytes.Buffer
	logger := newCLIWarnLogger(&buf)
	const secret = "CLI_WARN_LOGGER_SECRET_CANARY"
	logger.Info("info dropped", "session_id", "abc")
	logger.Warn("warn kept", slog.String("bearer_token", secret), slog.String("api_key", secret))
	out := buf.String()
	if strings.Contains(out, "info dropped") || strings.Contains(out, "session_id") {
		t.Fatalf("Info line was not dropped: %q", out)
	}
	if !strings.Contains(out, `level=WARN msg="warn kept"`) {
		t.Fatalf("Warn line missing: %q", out)
	}
	if strings.Contains(out, secret) || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("secret attributes were not redacted: %q", out)
	}
}

func TestCappedMaxConns(t *testing.T) {
	cases := []struct{ configured, maxConnsCap, want int32 }{
		{configured: 10, maxConnsCap: 0, want: 10},
		{configured: 4, maxConnsCap: mcpStdioMaxDBConns, want: 4},
		{configured: 10, maxConnsCap: mcpStdioMaxDBConns, want: 10},
		{configured: 12, maxConnsCap: mcpStdioMaxDBConns, want: 10},
		{configured: 6, maxConnsCap: 2, want: 2},
	}
	for _, tc := range cases {
		if got := cappedMaxConns(tc.configured, tc.maxConnsCap); got != tc.want {
			t.Fatalf("cappedMaxConns(%d, %d) = %d, want %d", tc.configured, tc.maxConnsCap, got, tc.want)
		}
	}
}

func TestNopWriteCloserNeverClosesUnderlyingWriter(t *testing.T) {
	w := &closeSpy{}
	if err := (nopWriteCloser{w}).Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	if w.closed {
		t.Fatal("nopWriteCloser closed the underlying writer")
	}
}

type closeSpy struct{ closed bool }

func (c *closeSpy) Write(p []byte) (int, error) { return len(p), nil }
func (c *closeSpy) Close() error                { c.closed = true; return nil }
