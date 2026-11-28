package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/transport/cli"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func TestMainRunExitCodes(t *testing.T) {
	t.Setenv("LAB_DATA_DIR", t.TempDir())
	t.Setenv("LAB_CONFIG", "")
	t.Setenv("LAB_FORMAT", "")

	t.Run("success returns 0", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := run(context.Background(), []string{"version"}, cli.Deps{
			Version: "1.0.0-test",
			Commit:  "deadbeef",
			Out:     &out,
			ErrOut:  &errOut,
		})
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errOut.String())
		}
		if !strings.Contains(out.String(), "quasarank version 1.0.0-test") {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
	})

	t.Run("unknown flag returns 2", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := run(context.Background(), []string{"version", "--no-such-flag"}, cli.Deps{
			Out:    &out,
			ErrOut: &errOut,
		})
		if code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr=%q)", code, errOut.String())
		}
	})

	t.Run("mcp --stdio startup failures keep stdout empty and report on stderr", func(t *testing.T) {
		t.Setenv("LAB_DATABASE_URL", "")
		for _, tc := range []struct {
			args []string
			want int
		}{
			{[]string{"mcp", "--stdio", "--database-url", "postgres://127.0.0.1:1/x_test?connect_timeout=1"}, 1},
			{[]string{"mcp", "--stdio", "--bogus"}, 2},
			{[]string{"mcp"}, 2},
		} {
			var out, errOut bytes.Buffer
			code := run(context.Background(), tc.args, cli.Deps{
				In:     strings.NewReader(""),
				Out:    &out,
				ErrOut: &errOut,
			})
			if code != tc.want {
				t.Fatalf("%v exit code = %d, want %d (stderr=%q)", tc.args, code, tc.want, errOut.String())
			}
			if out.Len() != 0 {
				t.Fatalf("%v wrote %d stdout bytes: %q", tc.args, out.Len(), out.String())
			}
			if !strings.HasPrefix(errOut.String(), "error: ") {
				t.Fatalf("%v stderr = %q, want the error", tc.args, errOut.String())
			}
		}
	})

	t.Run("blocked scrape target returns 3", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := run(context.Background(), []string{"scrape", "http://169.254.169.254/latest/meta-data"}, cli.Deps{
			Out:    &out,
			ErrOut: &errOut,
		})
		if code != 3 {
			t.Fatalf("exit code = %d, want 3 (stderr=%q)", code, errOut.String())
		}
	})
}
