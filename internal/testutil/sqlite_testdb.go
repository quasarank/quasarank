package testutil

import (
	"path/filepath"
	"testing"
)

// NewTempSQLitePath returns a fresh file-backed SQLite database path inside tb.TempDir().
func NewTempSQLitePath(tb testing.TB) string {
	tb.Helper()
	return filepath.Join(tb.TempDir(), "quasarank_test.db")
}
