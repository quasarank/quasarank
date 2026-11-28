package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
)

const (
	// TestDatabaseURLKey is the canonical variable naming the test database.
	TestDatabaseURLKey = "QUASARANK_TEST_DATABASE_URL"
	// LegacyTestDatabaseURLKey is the legacy fallback for TestDatabaseURLKey.
	LegacyTestDatabaseURLKey = "LAB_TEST_DATABASE_URL"
)

// ResolveTestDatabaseURL returns the trimmed test DSN, taking the process
// environment before envFile and QUASARANK_TEST_DATABASE_URL before
// LAB_TEST_DATABASE_URL. A selected value that is set but blank fails closed.
// The DSN is not validated here, and no error carries a value.
func ResolveTestDatabaseURL(envFile string) (string, error) {
	if v, name, set := config.LookupProcessEnv(LegacyTestDatabaseURLKey); set {
		v = strings.TrimSpace(v)
		if v == "" {
			return "", fmt.Errorf("testutil: %s is set but blank in the environment", name)
		}
		return v, nil
	}
	m, _, err := config.LoadDotEnvFile(envFile)
	if err != nil {
		return "", err
	}
	if v, name, set := config.LookupDotEnv(m, LegacyTestDatabaseURLKey); set {
		v = strings.TrimSpace(v)
		if v == "" {
			return "", fmt.Errorf("testutil: %s is set but blank in %s", name, envFile)
		}
		return v, nil
	}
	return "", fmt.Errorf("testutil: %s (or legacy %s) not found in the environment or %s",
		TestDatabaseURLKey, LegacyTestDatabaseURLKey, envFile)
}

// EnvLocalPath returns <nearest ancestor of the working directory containing go.mod>/.env.local.
func EnvLocalPath() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("testutil: getwd: %w", err)
	}
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, ".env.local"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("testutil: go.mod not found above %s", cwd)
		}
		dir = parent
	}
}

// LoadTestDatabaseURL resolves the test DSN from the environment or the module's
// .env.local and passes it through RequireTestDatabaseURL.
func LoadTestDatabaseURL(tb testing.TB) string {
	tb.Helper()
	path := ""
	if _, _, set := config.LookupProcessEnv(LegacyTestDatabaseURLKey); !set {
		var err error
		if path, err = EnvLocalPath(); err != nil {
			tb.Fatalf("%v", err)
		}
	}
	dsn, err := ResolveTestDatabaseURL(path)
	if err != nil {
		tb.Fatalf("%v", err)
	}
	return RequireTestDatabaseURL(dsn)
}
