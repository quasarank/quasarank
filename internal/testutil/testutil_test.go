package testutil_test

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/ui"
)

var scrubbedVendorTestEnvKeys = []string{
	"DATAFORSEO_LOGIN",
	"TREG_API_KEY",
	"OPENROUTER_API_KEY",
	"OPENAI_API_KEY",
	"CONTEXT_API_KEY",
	"LAB_API_KEY",
	"GOOGLE_CLIENT_SECRET",
	"LAB_DATAFORSEO_LOGIN",
	"LAB_TREG_TOKEN",
	"LAB_OPENROUTER_API_KEY",
	"LAB_CONTEXT_API_KEY",
	"LAB_GOOGLE_OAUTH_CLIENT_SECRET",
	"PAGESPEED_API_KEY",
	"LAB_PAGESPEED_API_KEY",
	"LAB_WEB_BOT_AUTH_JWK",
	"LAB_WEB_BOT_AUTH_ORIGIN",
	"LAB_LIGHTHOUSE_CHROME_PATH",
	"LAB_MCP_BEARER_TOKEN",
	"DEEPSEEK_API_KEY",
	"LAB_DEEPSEEK_API_KEY",
	"ANTHROPIC_API_KEY",
	"INDEXNOW_KEY",
	"LAB_INDEXNOW_KEY",
	"QUASARANK_API_KEY",
	"QUASARANK_DATAFORSEO_LOGIN",
	"DATABASE_URL",
	"LAB_DATABASE_URL",
	"LAB_DATA_DIR",
	"LAB_CONFIG",
	"LAB_FORMAT",
	"LAB_MASTER_KEY",
	"LAB_BOOTSTRAP_TOKEN",
	"lab_openrouter_api_key",
	"Quasarank_Api_Key",
	"QUASARANK_TEST_DATABASE_URL_OLD",
	"LAB_TEST_DATABASE_URL_OLD",
}

const (
	preservedTestDSN      = "postgres://u:p@127.0.0.1:5432/keep_me_test"
	preservedCanonicalDSN = "postgres://u:p@127.0.0.1:5432/keep_canonical_test"
)

func TestMain(m *testing.M) {
	for _, k := range scrubbedVendorTestEnvKeys {
		_ = os.Setenv(k, "must-be-scrubbed")
	}
	_ = os.Setenv("LAB_TEST_DATABASE_URL", preservedTestDSN)
	_ = os.Setenv("QUASARANK_TEST_DATABASE_URL", preservedCanonicalDSN)
	os.Exit(testutil.RunMain(m))
}

func TestRunMain_BlocksNonLoopbackEgressAndAllowsLoopback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatalf("expected loopback request to succeed, got %v", err)
	}
	_ = resp.Body.Close()

	_, err = http.Get("https://example.com/blocked")
	if !errors.Is(err, testutil.ErrEgressBlocked) {
		t.Fatalf("expected ErrEgressBlocked for public host, got %v", err)
	}
}

func TestRunMain_ScrubsPaidVendorEnvVars(t *testing.T) {
	for _, k := range scrubbedVendorTestEnvKeys {
		if v := os.Getenv(k); v != "" {
			t.Fatalf("expected %s to be scrubbed, got %q", k, v)
		}
	}
}

func TestRunMain_PreservesOnlyTheTestDatabaseURLs(t *testing.T) {
	if got := os.Getenv("LAB_TEST_DATABASE_URL"); got != preservedTestDSN {
		t.Fatalf("LAB_TEST_DATABASE_URL = %q, want %q preserved", got, preservedTestDSN)
	}
	if got := os.Getenv("QUASARANK_TEST_DATABASE_URL"); got != preservedCanonicalDSN {
		t.Fatalf("QUASARANK_TEST_DATABASE_URL = %q, want %q preserved", got, preservedCanonicalDSN)
	}
}

func TestRequireTestDatabaseURL_PanicsUnlessSuffixTest(t *testing.T) {
	valid := []string{
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?sslmode=disable",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?sslmode=disable&dbname=alt_test",
	}
	for _, dsn := range valid {
		if got := testutil.RequireTestDatabaseURL(dsn); got != dsn {
			t.Fatalf("expected valid DSN unchanged, got %q", got)
		}
	}

	invalid := []string{
		"",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank?sslmode=disable",
		"postgres://quasarank:pw@127.0.0.1:5432/postgres",
		"not-a-url://[::1",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?dbname=quasarank",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?database=quasarank",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?dbname=_test",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?dbname=foo/bar_test",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?database=",
		"postgres://quasarank:pw@127.0.0.1:5432/quasarank_test?bad=%ZZ",
	}
	for _, dsn := range invalid {
		func(target string) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for non-test DSN %q", target)
				}
			}()
			_ = testutil.RequireTestDatabaseURL(target)
		}(dsn)
	}
}

func TestEmbeddedUIPlaceholdersPresent(t *testing.T) {
	for name, fsys := range map[string]struct {
		fs   fs.FS
		file string
	}{
		"dist":           {ui.DistFS(), "index.html"},
		"widget":         {ui.WidgetFS(), "index.html"},
		"report-widgets": {ui.ReportWidgetsFS(), "v1.js"},
	} {
		if _, err := fs.Stat(fsys.fs, fsys.file); err != nil {
			t.Fatalf("embedded %s missing %s: %v", name, fsys.file, err)
		}
	}
}
