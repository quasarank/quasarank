package testutil_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/testutil"
)

func setEnv(t *testing.T, key string, v *string) {
	t.Helper()
	if v == nil {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
		return
	}
	t.Setenv(key, *v)
}

func sp(s string) *string { return &s }

func TestResolveTestDatabaseURL_PrecedenceAndFailClosed(t *testing.T) {
	const (
		a = "postgres://u:p@127.0.0.1:5432/a_test"
		b = "postgres://u:p@127.0.0.1:5432/b_test"
		c = "postgres://u:p@127.0.0.1:5432/c_test"
		d = "postgres://u:p@127.0.0.1:5432/d_test"
	)
	const (
		q = testutil.TestDatabaseURLKey
		l = "LAB_TEST_DATABASE_URL"
	)
	rows := []struct {
		name    string
		envQ    *string
		envL    *string
		file    *string
		want    string
		wantErr string // substring; "{path}" expands to the file path
	}{
		{"env canonical", sp(a), nil, nil, a, ""},
		{"env canonical ignores legacy", sp(a), sp(b), nil, a, ""},
		{"env canonical is trimmed", sp("  " + a + "\n"), nil, nil, a, ""},
		{"env whitespace canonical fails closed", sp("   "), sp(b), nil, "", "testutil: QUASARANK_TEST_DATABASE_URL is set but blank in the environment"},
		{"env blank does not fall through", sp(""), nil, sp(q + "=" + c), "", "testutil: QUASARANK_TEST_DATABASE_URL is set but blank in the environment"},
		{"env tier beats file tier", sp(a), nil, sp(q + "=" + c), a, ""},
		{"file canonical ignores legacy", nil, sp(b), sp(l + "=" + d + "\n" + q + "=" + c), c, ""},
		{"file grammar goes through ParseDotEnv", nil, nil, sp(`export ` + q + `="` + c + `" # note`), c, ""},
		{"file quoted whitespace fails closed", nil, nil, sp(q + `="  "`), "", "testutil: QUASARANK_TEST_DATABASE_URL is set but blank in {path}"},
		{"file empty fails closed", nil, nil, sp(q + "="), "", "testutil: QUASARANK_TEST_DATABASE_URL is set but blank in {path}"},
		{"ignores LAB_TEST_DATABASE_URL in env and file", nil, sp(b), sp(l + "=" + d), "", "testutil: QUASARANK_TEST_DATABASE_URL not found"},
		{"file missing", nil, nil, nil, "", "testutil: QUASARANK_TEST_DATABASE_URL not found in the environment or {path}"},
		{"file without the key", nil, nil, sp("QUASARANK_OPENROUTER_API_KEY=canary-secret-0451"), "", "testutil: QUASARANK_TEST_DATABASE_URL not found in the environment or {path}"},
		{"file syntax error", nil, nil, sp(q + `="canary-unterminated-0451`), "", ".env.local:1"},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			setEnv(t, q, r.envQ)
			setEnv(t, l, r.envL)
			path := filepath.Join(t.TempDir(), ".env.local")
			if r.file != nil {
				if err := os.WriteFile(path, []byte(*r.file+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := testutil.ResolveTestDatabaseURL(path)
			if r.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != r.want {
					t.Fatalf("got %q, want %q", got, r.want)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error containing %q, got value", r.wantErr)
				}
				want := strings.ReplaceAll(r.wantErr, "{path}", path)
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err.Error(), want)
				}
				if strings.Contains(err.Error(), "LAB_TEST_DATABASE_URL") {
					t.Fatalf("error mentions legacy LAB_TEST_DATABASE_URL: %q", err.Error())
				}
				if strings.Contains(err.Error(), "canary-") || strings.Contains(err.Error(), "postgres://") {
					t.Fatalf("error leaks a value: %q", err.Error())
				}
			}
			if r.envQ == nil && r.envL == nil {
				for _, k := range []string{q, l} {
					if _, ok := os.LookupEnv(k); ok {
						t.Fatalf("resolver mutated the process env: %s is set", k)
					}
				}
			}
		})
	}
}

func TestLoadTestDatabaseURL_ReturnsValidatedEnvValue(t *testing.T) {
	const dsn = "postgres://u:p@127.0.0.1:5432/x_test"
	t.Setenv(testutil.TestDatabaseURLKey, dsn)
	if got := testutil.LoadTestDatabaseURL(t); got != dsn {
		t.Fatalf("got %q, want %q", got, dsn)
	}
}

func TestLoadTestDatabaseURL_RefusesNonTestDatabaseWithoutEchoingSecret(t *testing.T) {
	t.Setenv(testutil.TestDatabaseURLKey, "postgres://u:canary-pw-0451@127.0.0.1:5432/quasarank?sslmode=disable")
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected a panic for a non-test database")
		}
		msg := fmt.Sprint(r)
		if !strings.Contains(msg, "_test") {
			t.Fatalf("panic %q does not mention _test", msg)
		}
		if strings.Contains(msg, "canary-pw-0451") {
			t.Fatal("panic echoes the password")
		}
	}()
	_ = testutil.LoadTestDatabaseURL(t)
}

func TestEnvLocalPath_IsModuleRootEnvLocal(t *testing.T) {
	p, err := testutil.EnvLocalPath()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(p) != ".env.local" {
		t.Fatalf("base = %q", filepath.Base(p))
	}
	mod, err := os.ReadFile(filepath.Join(filepath.Dir(p), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(mod), "module github.com/quasarank/quasarank\n") {
		t.Fatal("go.mod beside .env.local is not the quasarank module")
	}
}

func TestLoadTestDatabaseURL_EnvWinsOutsideModule(t *testing.T) {
	const dsn = "postgres://u:p@127.0.0.1:5432/x_test"
	t.Chdir(t.TempDir())
	t.Setenv(testutil.TestDatabaseURLKey, "  "+dsn+"\n")
	if got := testutil.LoadTestDatabaseURL(t); got != dsn {
		t.Fatalf("LoadTestDatabaseURL = %q, want %q", got, dsn)
	}
}

func TestLoadTestDatabaseURL_FallsBackToModuleEnvLocal(t *testing.T) {
	const dsn = "postgres://u:p@127.0.0.1:5432/file_test"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env.local"), []byte(testutil.TestDatabaseURLKey+"="+dsn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	setEnv(t, testutil.TestDatabaseURLKey, nil)
	if got := testutil.LoadTestDatabaseURL(t); got != dsn {
		t.Fatalf("LoadTestDatabaseURL = %q, want %q", got, dsn)
	}
}

func TestEnvLocalPath_FailsOutsideGoModule(t *testing.T) {
	t.Chdir(t.TempDir())
	got, err := testutil.EnvLocalPath()
	if err == nil {
		t.Fatalf("EnvLocalPath() = %q, want error outside go module", got)
	}
	if !strings.Contains(err.Error(), "go.mod not found above") {
		t.Fatalf("EnvLocalPath() error = %q, want substring %q", err.Error(), "go.mod not found above")
	}
}

func TestEnvLocalPath_SkipsDirectoryNamedGoMod(t *testing.T) {
	root := t.TempDir()
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = realRoot
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(filepath.Join(sub, "go.mod"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	got, err := testutil.EnvLocalPath()
	if err != nil {
		t.Fatalf("EnvLocalPath() returned unexpected error: %v", err)
	}
	want := filepath.Join(root, ".env.local")
	if got != want {
		t.Fatalf("EnvLocalPath() = %q, want %q", got, want)
	}
}
