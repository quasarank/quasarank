package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
)

// TestDatabaseURLKey is the canonical variable naming the test database.
const TestDatabaseURLKey = "QUASARANK_TEST_DATABASE_URL"

// ResolveTestDatabaseURL returns the trimmed test DSN, taking the process
// environment before envFile. A selected value that is set but blank fails closed.
// The DSN is not validated here, and no error carries a value.
func ResolveTestDatabaseURL(envFile string) (string, error) {
	if v, set := config.LookupProcessEnv(TestDatabaseURLKey); set {
		v = strings.TrimSpace(v)
		if v == "" {
			return "", fmt.Errorf("testutil: %s is set but blank in the environment", TestDatabaseURLKey)
		}
		return v, nil
	}
	return resolveTestDatabaseURLFromFile(envFile)
}

func resolveTestDatabaseURLFromFile(envFile string) (string, error) {
	m, _, err := config.LoadDotEnvFile(envFile)
	if err != nil {
		return "", err
	}
	if v, set := config.LookupDotEnv(m, TestDatabaseURLKey); set {
		v = strings.TrimSpace(v)
		if v == "" {
			return "", fmt.Errorf("testutil: %s is set but blank in %s", TestDatabaseURLKey, envFile)
		}
		return v, nil
	}
	return "", fmt.Errorf("testutil: %s not found in the environment or %s", TestDatabaseURLKey, envFile)
}

// EnvLocalPath returns <nearest ancestor of the working directory containing go.mod>/.env.local.
func EnvLocalPath() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("testutil: getwd: %w", err)
	}
	dir := cwd
	for {
		if info, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !info.IsDir() {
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
	if v, set := config.LookupProcessEnv(TestDatabaseURLKey); set {
		v = strings.TrimSpace(v)
		if v == "" {
			tb.Fatalf("testutil: %s is set but blank in the environment", TestDatabaseURLKey)
		}
		return RequireTestDatabaseURL(v)
	}
	path, err := EnvLocalPath()
	if err != nil {
		tb.Fatalf("%v", err)
	}
	dsn, err := resolveTestDatabaseURLFromFile(path)
	if err != nil {
		tb.Fatalf("%v", err)
	}
	return RequireTestDatabaseURL(dsn)
}
