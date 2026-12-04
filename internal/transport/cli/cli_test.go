package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/transport/cli"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func isolateEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir isolated dataDir: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "xdg-cache"))
	t.Setenv("QUASARANK_DATA_DIR", dataDir)
	for _, k := range []string{
		"LAB_DATA_DIR",
		"QUASARANK_CACHE_DIR",
		"LAB_CACHE_DIR",
		"QUASARANK_ENV_FILE",
		"LAB_ENV_FILE",
		"QUASARANK_DB_PROVIDER",
		"LAB_DB_PROVIDER",
		"QUASARANK_SQLITE_PATH",
		"LAB_SQLITE_PATH",
		"QUASARANK_DATABASE_URL",
		"LAB_DATABASE_URL",
		"QUASARANK_MASTER_KEY",
		"LAB_MASTER_KEY",
		"QUASARANK_HOST",
		"LAB_HOST",
		"QUASARANK_PORT",
		"LAB_PORT",
		"QUASARANK_FORMAT",
		"LAB_FORMAT",
		"QUASARANK_BOOTSTRAP_TOKEN",
		"LAB_BOOTSTRAP_TOKEN",
		"QUASARANK_MCP_BEARER_TOKEN",
		"LAB_MCP_BEARER_TOKEN",
		"QUASARANK_OUTBOUND_EGRESS_MODE",
		"LAB_OUTBOUND_EGRESS_MODE",
		"QUASARANK_WEB_BOT_AUTH_JWK",
		"LAB_WEB_BOT_AUTH_JWK",
		"QUASARANK_WEB_BOT_AUTH_ORIGIN",
		"LAB_WEB_BOT_AUTH_ORIGIN",
		"QUASARANK_PAGESPEED_API_KEY",
		"LAB_PAGESPEED_API_KEY",
		"QUASARANK_API_BASE_URL",
		"LAB_API_BASE_URL",
		"QUASARANK_API_KEY",
		"LAB_API_KEY",
		"QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE",
		"LAB_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE",
	} {
		t.Setenv(k, "")
	}
	return dataDir
}

func TestCLI_RootDescriptionUsesWorkbenchPositioning(t *testing.T) {
	cmd := cli.NewRootCmd(cli.Deps{Version: "dev"})
	if want := "Quasarank local-first SEO & GEO workbench CLI"; cmd.Short != want {
		t.Fatalf("root Short = %q, want %q", cmd.Short, want)
	}
	lower := strings.ToLower(cmd.Short)
	for _, banned := range []string{"local seo", "b2b", "saas"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("root Short = %q, must not contain %q", cmd.Short, banned)
		}
	}
}

func TestCLI_VersionAndConfigCheckRedactsSecrets(t *testing.T) {
	dir := isolateEnv(t)

	t.Run("version json", func(t *testing.T) {
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "1.2.3-test",
			Commit:  "abc1234",
			Out:     &out,
			ErrOut:  &errOut,
		})
		if cmd.Use != "quasarank" {
			t.Fatalf("expected root cmd.Use %q, got %q", "quasarank", cmd.Use)
		}
		cmd.SetArgs([]string{"version", "--format", "json"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("version --format json failed: %v (stderr=%s)", err, errOut.String())
		}

		var got map[string]any
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("parse version json: %v (raw=%q)", err, out.String())
		}
		if got["service"] != "quasarank" {
			t.Fatalf("expected service %q, got %v", "quasarank", got["service"])
		}
		if got["version"] != "1.2.3-test" {
			t.Fatalf("expected version %q, got %v", "1.2.3-test", got["version"])
		}
		if got["commit"] != "abc1234" {
			t.Fatalf("expected commit %q, got %v", "abc1234", got["commit"])
		}
	})

	t.Run("config check redacts secrets via --env-file", func(t *testing.T) {
		envPath := filepath.Join(dir, "test.env")
		rawEnv := strings.Join([]string{
			`QUASARANK_DATABASE_URL=postgres://labuser:db-secret-pass@127.0.0.1:5432/quasarank_test?sslmode=disable`,
			`QUASARANK_API_KEY=super-secret-999`,
			`QUASARANK_API_FALLBACK_POLICY=fail_closed`,
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(rawEnv), 0o600); err != nil {
			t.Fatalf("write temp .env: %v", err)
		}

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			Out:     &out,
			ErrOut:  &errOut,
		})
		cmd.SetArgs([]string{"config", "check", "--env-file", envPath, "--format", "json"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("config check failed: %v (stderr=%s)", err, errOut.String())
		}

		stdout := out.String()
		if !strings.Contains(stdout, `"api_key_set": true`) {
			t.Fatalf("expected stdout to contain %q, got:\n%s", `"api_key_set": true`, stdout)
		}
		if strings.Contains(stdout, "super-secret-999") {
			t.Fatalf("secret api_key leaked into stdout:\n%s", stdout)
		}
		if strings.Contains(stdout, "db-secret-pass") {
			t.Fatalf("database password leaked into stdout:\n%s", stdout)
		}

		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("parse config check json: %v (raw=%q)", err, stdout)
		}
		if parsed["env_file"] != envPath || parsed["env_file_exists"] != true {
			t.Fatalf("expected env_file=%q env_file_exists=true, got env_file=%v exists=%v", envPath, parsed["env_file"], parsed["env_file_exists"])
		}
		if _, hasLegacy := parsed["config_path"]; hasLegacy {
			t.Fatalf("config check JSON must not include removed config_path key: %v", parsed)
		}
		apiSwap, ok := parsed["api_swap"].(map[string]any)
		if !ok {
			t.Fatalf("expected api_swap object in output, got %T", parsed["api_swap"])
		}
		if apiSwap["api_key_set"] != true {
			t.Fatalf("expected api_swap.api_key_set == true, got %v", apiSwap["api_key_set"])
		}

		// Verify text format also redacts secrets and prints XDG/env_file lines.
		var textOut, textErr bytes.Buffer
		textCmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			Out:     &textOut,
			ErrOut:  &textErr,
		})
		textCmd.SetArgs([]string{"config", "check", "--env-file", envPath, "--format", "text"})
		if err := textCmd.Execute(); err != nil {
			t.Fatalf("config check --format text failed: %v", err)
		}
		if strings.Contains(textOut.String(), "super-secret-999") || strings.Contains(textOut.String(), "db-secret-pass") {
			t.Fatalf("secret leaked into text output:\n%s", textOut.String())
		}
		if !strings.Contains(textOut.String(), "api_key_set=true") {
			t.Fatalf("expected api_key_set=true in text output, got:\n%s", textOut.String())
		}
		if !strings.Contains(textOut.String(), "env_file: "+envPath) || !strings.Contains(textOut.String(), "cache_dir:") {
			t.Fatalf("expected env_file and cache_dir in text output, got:\n%s", textOut.String())
		}
		if !strings.Contains(textOut.String(), "db_provider: postgres\n") || strings.Contains(textOut.String(), "sqlite_path:") {
			t.Fatalf("expected db_provider: postgres and omitted sqlite_path in postgres text output, got:\n%s", textOut.String())
		}
		if strings.Contains(textOut.String(), "config_path:") {
			t.Fatalf("text output must not print removed config_path:\n%s", textOut.String())
		}
	})

	t.Run("removed --config flag fails with exit 2", func(t *testing.T) {
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cmd.SetArgs([]string{"config", "check", "--config", filepath.Join(dir, "legacy.yaml")})
		err := cmd.Execute()
		if err == nil || cli.ExitCode(err) != 2 {
			t.Fatalf("removed --config flag: err=%v exit=%d, want exit 2", err, cli.ExitCode(err))
		}
	})

	t.Run("config check rejects invalid remote_api without key", func(t *testing.T) {
		envPath := filepath.Join(dir, "bad.env")
		rawEnv := strings.Join([]string{
			`QUASARANK_API_BASE_URL=https://api.example.com`,
			`QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE=remote_api`,
		}, "\n") + "\n"
		if err := os.WriteFile(envPath, []byte(rawEnv), 0o600); err != nil {
			t.Fatalf("write bad .env: %v", err)
		}

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			Out:     &out,
			ErrOut:  &errOut,
		})
		cmd.SetArgs([]string{"config", "check", "--env-file", envPath, "--format", "json"})

		if err := cmd.Execute(); err == nil {
			t.Fatalf("expected error for remote_api without api_key, got nil (stdout=%s)", out.String())
		}
	})

	t.Run("config check rejects invalid QUASARANK_FORMAT", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("QUASARANK_FORMAT", "bogus")

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			Out:     &out,
			ErrOut:  &errOut,
		})
		cmd.SetArgs([]string{"config", "check"})

		err := cmd.Execute()
		if err == nil {
			t.Fatalf("expected error for QUASARANK_FORMAT=bogus, got nil (stdout=%s)", out.String())
		}
		if !strings.Contains(strings.ToLower(err.Error()), "format") {
			t.Fatalf("expected format validation error, got: %v", err)
		}
	})

	t.Run("config check normalizes QUASARANK_FORMAT case-insensitively", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("QUASARANK_FORMAT", "JSON")

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			Out:     &out,
			ErrOut:  &errOut,
		})
		cmd.SetArgs([]string{"config", "check"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("config check with QUASARANK_FORMAT=JSON failed: %v", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("expected valid JSON output when QUASARANK_FORMAT=JSON, got error %v (raw=%q)", err, out.String())
		}
		if parsed["format"] != "json" {
			t.Fatalf("expected normalized format %q, got %v", "json", parsed["format"])
		}
	})
}

func TestCLI_ConfigPath(t *testing.T) {
	t.Run("default XDG paths in text and json", func(t *testing.T) {
		isolateEnv(t)
		base := t.TempDir()
		xdgCfg := filepath.Join(base, "cfg")
		xdgData := filepath.Join(base, "data")
		xdgCache := filepath.Join(base, "cache")
		t.Setenv("XDG_CONFIG_HOME", xdgCfg)
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("XDG_CACHE_HOME", xdgCache)
		t.Setenv("QUASARANK_DATA_DIR", "")

		wantCfgDir := filepath.Join(xdgCfg, "quasarank")
		wantEnvFile := filepath.Join(wantCfgDir, ".env")
		wantDataDir := filepath.Join(xdgData, "quasarank")
		wantCacheDir := filepath.Join(xdgCache, "quasarank")

		var textOut, textErr bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &textOut, ErrOut: &textErr})
		cmd.SetArgs([]string{"config", "path"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("config path text failed: %v (stderr=%s)", err, textErr.String())
		}
		wantText := fmt.Sprintf("config_dir: %s\nenv_file: %s\ndata_dir: %s\ncache_dir: %s\n",
			wantCfgDir, wantEnvFile, wantDataDir, wantCacheDir)
		if textOut.String() != wantText {
			t.Fatalf("config path text =\n%q\nwant:\n%q", textOut.String(), wantText)
		}

		var jsonOut, jsonErr bytes.Buffer
		jsonCmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &jsonOut, ErrOut: &jsonErr})
		jsonCmd.SetArgs([]string{"config", "path", "--format", "json"})
		if err := jsonCmd.Execute(); err != nil {
			t.Fatalf("config path json failed: %v (stderr=%s)", err, jsonErr.String())
		}
		var got map[string]string
		if err := json.Unmarshal(jsonOut.Bytes(), &got); err != nil {
			t.Fatalf("parse config path json: %v (raw=%q)", err, jsonOut.String())
		}
		if got["config_dir"] != wantCfgDir || got["env_file"] != wantEnvFile || got["data_dir"] != wantDataDir || got["cache_dir"] != wantCacheDir {
			t.Fatalf("config path json = %+v, want cfg=%s env=%s data=%s cache=%s",
				got, wantCfgDir, wantEnvFile, wantDataDir, wantCacheDir)
		}
	})

	t.Run("respects --data-dir --cache-dir --env-file even when env file does not exist yet", func(t *testing.T) {
		isolateEnv(t)
		base := t.TempDir()
		customData := filepath.Join(base, "my-data")
		customCache := filepath.Join(base, "my-cache")
		customEnv := filepath.Join(base, "nested", "custom.env")

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cmd.SetArgs([]string{
			"config", "path",
			"--data-dir", customData,
			"--cache-dir", customCache,
			"--env-file", customEnv,
			"--format", "json",
		})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("config path with flags failed: %v (stderr=%s)", err, errOut.String())
		}
		var got map[string]string
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("parse json: %v (raw=%q)", err, out.String())
		}
		if got["env_file"] != customEnv || got["data_dir"] != customData || got["cache_dir"] != customCache {
			t.Fatalf("config path with flags = %+v", got)
		}

		// When only --data-dir is overridden, cache_dir derives as <data_dir>/cache.
		var derivedOut, derivedErr bytes.Buffer
		derivedCmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &derivedOut, ErrOut: &derivedErr})
		derivedCmd.SetArgs([]string{"config", "path", "--data-dir", customData, "--format", "json"})
		if err := derivedCmd.Execute(); err != nil {
			t.Fatalf("config path --data-dir failed: %v (stderr=%s)", err, derivedErr.String())
		}
		var derived map[string]string
		if err := json.Unmarshal(derivedOut.Bytes(), &derived); err != nil {
			t.Fatalf("parse derived json: %v", err)
		}
		if derived["data_dir"] != customData || derived["cache_dir"] != filepath.Join(customData, "cache") {
			t.Fatalf("derived paths = %+v, want cache_dir=%s", derived, filepath.Join(customData, "cache"))
		}
	})

	t.Run("succeeds when --env-file has syntax error or unrelated invalid port", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("QUASARANK_DATA_DIR", "")
		base := t.TempDir()
		xdgData := filepath.Join(base, "xdg-data")
		xdgCache := filepath.Join(base, "xdg-cache")
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("XDG_CACHE_HOME", xdgCache)

		syntaxErrEnv := filepath.Join(base, "syntax-err.env")
		if err := os.WriteFile(syntaxErrEnv, []byte("QUASARANK_OPENROUTER_API_KEY=\"unterminated\n"), 0o600); err != nil {
			t.Fatalf("write syntax-err.env: %v", err)
		}
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cmd.SetArgs([]string{"config", "path", "--env-file", syntaxErrEnv, "--format", "json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("config path on syntax-error .env failed: %v (stderr=%s)", err, errOut.String())
		}
		var gotSyntax map[string]string
		if err := json.Unmarshal(out.Bytes(), &gotSyntax); err != nil {
			t.Fatalf("parse json: %v (raw=%q)", err, out.String())
		}
		if gotSyntax["env_file"] != syntaxErrEnv || gotSyntax["data_dir"] != filepath.Join(xdgData, "quasarank") || gotSyntax["cache_dir"] != filepath.Join(xdgCache, "quasarank") {
			t.Fatalf("config path on syntax-error .env = %+v", gotSyntax)
		}

		badPortEnv := filepath.Join(base, "bad-port.env")
		dotEnvData := filepath.Join(base, "dotenv-data")
		badPortContent := fmt.Sprintf("QUASARANK_PORT=99999\nQUASARANK_DATA_DIR=%s\nQUASARANK_FORMAT=json\n", dotEnvData)
		if err := os.WriteFile(badPortEnv, []byte(badPortContent), 0o600); err != nil {
			t.Fatalf("write bad-port.env: %v", err)
		}
		out.Reset()
		errOut.Reset()
		cmd2 := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cmd2.SetArgs([]string{"config", "path", "--env-file", badPortEnv})
		if err := cmd2.Execute(); err != nil {
			t.Fatalf("config path on invalid-port .env failed: %v (stderr=%s)", err, errOut.String())
		}
		var gotBadPort map[string]string
		if err := json.Unmarshal(out.Bytes(), &gotBadPort); err != nil {
			t.Fatalf("expected JSON output honored from .env QUASARANK_FORMAT=json, err=%v raw=%q", err, out.String())
		}
		if gotBadPort["env_file"] != badPortEnv || gotBadPort["data_dir"] != dotEnvData || gotBadPort["cache_dir"] != filepath.Join(dotEnvData, "cache") {
			t.Fatalf("config path on invalid-port .env = %+v", gotBadPort)
		}
	})

	t.Run("flag precedence and fail-closed blank flag/env validation", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("QUASARANK_DATA_DIR", "")
		base := t.TempDir()
		validEnv := filepath.Join(base, "valid.env")
		if err := os.WriteFile(validEnv, []byte("QUASARANK_PORT=7810\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// --env-file /valid/path overrides blank QUASARANK_ENV_FILE="   ".
		t.Setenv("QUASARANK_ENV_FILE", "   ")
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cmd.SetArgs([]string{"config", "path", "--env-file", validEnv, "--format", "json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("config path --env-file over blank QUASARANK_ENV_FILE failed: %v", err)
		}
		var got map[string]string
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("parse json: %v", err)
		}
		if got["env_file"] != validEnv {
			t.Fatalf("env_file = %q, want %q", got["env_file"], validEnv)
		}
		t.Setenv("QUASARANK_ENV_FILE", "")

		// Explicit --env-file "" and blank --data-dir / --cache-dir fail closed with exit 2.
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"config path empty env-file", []string{"config", "path", "--env-file", ""}},
			{"config check empty env-file", []string{"config", "check", "--env-file", ""}},
			{"config path blank data-dir", []string{"config", "path", "--data-dir", "   "}},
			{"config path blank cache-dir", []string{"config", "path", "--cache-dir", "   "}},
		} {
			out.Reset()
			errOut.Reset()
			c := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
			c.SetArgs(tc.args)
			err := c.Execute()
			if !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
				t.Fatalf("%s: err=%v exit=%d, want ErrValidation exit 2", tc.name, err, cli.ExitCode(err))
			}
		}

		// Whitespace-only QUASARANK_DATA_DIR / QUASARANK_CACHE_DIR fail closed with exit 2.
		t.Setenv("QUASARANK_DATA_DIR", "   ")
		out.Reset()
		errOut.Reset()
		cData := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cData.SetArgs([]string{"config", "path"})
		if err := cData.Execute(); !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
			t.Fatalf("config path with blank QUASARANK_DATA_DIR: err=%v exit=%d, want ErrValidation exit 2", err, cli.ExitCode(err))
		}
		t.Setenv("QUASARANK_DATA_DIR", "")

		t.Setenv("QUASARANK_CACHE_DIR", "   ")
		out.Reset()
		errOut.Reset()
		cCache := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
		cCache.SetArgs([]string{"config", "path"})
		if err := cCache.Execute(); !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
			t.Fatalf("config path with blank QUASARANK_CACHE_DIR: err=%v exit=%d, want ErrValidation exit 2", err, cli.ExitCode(err))
		}
		t.Setenv("QUASARANK_CACHE_DIR", "")
	})
}

func TestCLI_ConfigInit(t *testing.T) {
	isolateEnv(t)
	base := t.TempDir()
	xdgCfg := filepath.Join(base, "xdg-cfg")
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)

	wantEnvFile := filepath.Join(xdgCfg, "quasarank", ".env")
	wantDir := filepath.Dir(wantEnvFile)

	// 1. Fresh init creates 0700 parent dir and 0600 .env matching EnvTemplate.
	var out, errOut bytes.Buffer
	cmd := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
	cmd.SetArgs([]string{"config", "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("config init failed: %v (stderr=%s)", err, errOut.String())
	}
	dirInfo, err := os.Stat(wantDir)
	if err != nil {
		t.Fatalf("stat config dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir mode = %04o, want 0700", perm)
	}
	fileInfo, err := os.Stat(wantEnvFile)
	if err != nil {
		t.Fatalf("stat initialized .env: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".env mode = %04o, want 0600", perm)
	}
	gotContent, err := os.ReadFile(wantEnvFile)
	if err != nil {
		t.Fatalf("read initialized .env: %v", err)
	}
	if string(gotContent) != config.EnvTemplate() {
		t.Fatalf("initialized .env content does not match config.EnvTemplate()")
	}
	if _, err := os.Stat(wantEnvFile + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh init must not create .env.bak, stat err=%v", err)
	}

	// 2. Customizing the file and re-running without --force refuses overwrite with ErrConflict (exit 3).
	const customBody = "# custom broken or user content\nQUASARANK_PORT=7899\nNOT_VALID_SYNTAX\n"
	if err := os.WriteFile(wantEnvFile, []byte(customBody), 0o600); err != nil {
		t.Fatalf("write custom .env: %v", err)
	}
	out.Reset()
	errOut.Reset()
	cmd2 := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
	cmd2.SetArgs([]string{"config", "init"})
	err = cmd2.Execute()
	if err == nil || !errors.Is(err, domain.ErrConflict) || cli.ExitCode(err) != 3 {
		t.Fatalf("config init on existing file without --force: err=%v exit=%d, want ErrConflict exit 3", err, cli.ExitCode(err))
	}
	stillCustom, err := os.ReadFile(wantEnvFile)
	if err != nil || string(stillCustom) != customBody {
		t.Fatalf("refused config init modified existing .env: %q (err=%v)", string(stillCustom), err)
	}

	// 3. Running with --force atomically backs up existing content to .env.bak (0600) and writes fresh template (0600).
	out.Reset()
	errOut.Reset()
	cmd3 := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
	cmd3.SetArgs([]string{"config", "init", "--force", "--format", "json"})
	if err := cmd3.Execute(); err != nil {
		t.Fatalf("config init --force failed: %v (stderr=%s)", err, errOut.String())
	}
	var initResp struct {
		EnvFile    string `json:"env_file"`
		BackupFile string `json:"backup_file"`
	}
	if err := json.Unmarshal(out.Bytes(), &initResp); err != nil {
		t.Fatalf("parse config init --force json: %v (raw=%q)", err, out.String())
	}
	wantBak := wantEnvFile + ".bak"
	if initResp.EnvFile != wantEnvFile || initResp.BackupFile != wantBak {
		t.Fatalf("config init --force json = %+v, want env=%s bak=%s", initResp, wantEnvFile, wantBak)
	}
	bakInfo, err := os.Stat(wantBak)
	if err != nil {
		t.Fatalf("stat .env.bak: %v", err)
	}
	if perm := bakInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".env.bak mode = %04o, want 0600", perm)
	}
	bakContent, err := os.ReadFile(wantBak)
	if err != nil || string(bakContent) != customBody {
		t.Fatalf(".env.bak content = %q (err=%v), want original custom body", string(bakContent), err)
	}
	overwritten, err := os.ReadFile(wantEnvFile)
	if err != nil || string(overwritten) != config.EnvTemplate() {
		t.Fatalf("overwritten .env does not match config.EnvTemplate()")
	}
	newInfo, err := os.Stat(wantEnvFile)
	if err != nil || newInfo.Mode().Perm() != 0o600 {
		t.Fatalf("overwritten .env mode = %04o (err=%v), want 0600", newInfo.Mode().Perm(), err)
	}

	// 4. Explicit --env-file target works independently of XDG_CONFIG_HOME.
	explicitPath := filepath.Join(base, "custom-dir", "my.env")
	out.Reset()
	errOut.Reset()
	cmd4 := cli.NewRootCmd(cli.Deps{Version: "dev", Out: &out, ErrOut: &errOut})
	cmd4.SetArgs([]string{"config", "init", "--env-file", explicitPath})
	if err := cmd4.Execute(); err != nil {
		t.Fatalf("config init --env-file failed: %v (stderr=%s)", err, errOut.String())
	}
	if info, err := os.Stat(explicitPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("explicit env file stat err=%v perm=%04o, want 0600", err, info.Mode().Perm())
	}
}

func TestCLI_WebPortConflictReusesExistingLabInstance(t *testing.T) {
	isolateEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"quasarank","version":"dev"}`))
	}))
	defer srv.Close()

	tcpAddr, ok := srv.Listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected *net.TCPAddr, got %T", srv.Listener.Addr())
	}
	port := tcpAddr.Port
	expectedURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	t.Run("reuse with --no-open", func(t *testing.T) {
		var out, errOut bytes.Buffer
		opened := ""
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			OpenBrowser: func(u string) error {
				opened = u
				return nil
			},
			HTTPClient: srv.Client(),
			Out:        &out,
			ErrOut:     &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", strconv.Itoa(port), "--no-open"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected reuse exit 0, got error: %v", err)
		}
		if opened != "" {
			t.Fatalf("expected browser not to be opened with --no-open, got %q", opened)
		}
		expectedMsg := fmt.Sprintf("Existing quasarank instance detected at %s; reusing.", expectedURL)
		if !strings.Contains(out.String(), expectedMsg) {
			t.Fatalf("expected stdout to contain %q, got %q", expectedMsg, out.String())
		}
	})

	t.Run("reuse opens existing URL without port drift", func(t *testing.T) {
		var out, errOut bytes.Buffer
		opened := ""
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			OpenBrowser: func(u string) error {
				opened = u
				return nil
			},
			HTTPClient: srv.Client(),
			Out:        &out,
			ErrOut:     &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", strconv.Itoa(port)})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected reuse exit 0, got error: %v", err)
		}
		if opened != expectedURL {
			t.Fatalf("expected browser opened at %q, got %q", expectedURL, opened)
		}
	})

	t.Run("reuse degraded quasarank instance returning 503", func(t *testing.T) {
		degradedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/health" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"degraded","service":"quasarank","version":"dev","db":"error"}`))
		}))
		defer degradedSrv.Close()

		degradedPort := degradedSrv.Listener.Addr().(*net.TCPAddr).Port
		degradedURL := fmt.Sprintf("http://127.0.0.1:%d", degradedPort)

		var out, errOut bytes.Buffer
		opened := ""
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			OpenBrowser: func(u string) error {
				opened = u
				return nil
			},
			HTTPClient: degradedSrv.Client(),
			Out:        &out,
			ErrOut:     &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", strconv.Itoa(degradedPort)})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected reuse exit 0 for degraded 503 quasarank instance, got error: %v", err)
		}
		if opened != degradedURL {
			t.Fatalf("expected browser opened at %q, got %q", degradedURL, opened)
		}
		expectedMsg := fmt.Sprintf("Existing quasarank instance detected at %s; reusing.", degradedURL)
		if !strings.Contains(out.String(), expectedMsg) {
			t.Fatalf("expected stdout to contain %q, got %q", expectedMsg, out.String())
		}
	})

	t.Run("reuse live httpserver instance proves CLI and HTTP serviceName parity", func(t *testing.T) {
		liveSrv, err := httpserver.New(httpserver.Options{Version: "test"})
		if err != nil {
			t.Fatalf("httpserver.New: %v", err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		livePort := ln.Addr().(*net.TCPAddr).Port
		liveURL := fmt.Sprintf("http://127.0.0.1:%d", livePort)

		srvCtx, cancelSrv := context.WithCancel(context.Background())
		serveErrCh := make(chan error, 1)
		go func() {
			serveErrCh <- liveSrv.Serve(srvCtx, ln)
		}()
		t.Cleanup(func() {
			cancelSrv()
			select {
			case serveErr := <-serveErrCh:
				if serveErr != nil {
					t.Errorf("liveSrv.Serve returned error on shutdown: %v", serveErr)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("liveSrv.Serve did not exit within 2s on shutdown")
			}
		})

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "test",
			Out:     &out,
			ErrOut:  &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", strconv.Itoa(livePort), "--no-open"})

		if err := cmd.Execute(); err != nil {
			t.Fatalf("expected reuse exit 0 for live httpserver instance at %s, got error: %v (stderr=%s)", liveURL, err, errOut.String())
		}
		expectedMsg := fmt.Sprintf("Existing quasarank instance detected at %s; reusing.", liveURL)
		if !strings.Contains(out.String(), expectedMsg) {
			t.Fatalf("expected stdout to contain %q, got %q", expectedMsg, out.String())
		}
	})
}

func TestCLI_WebPortConflictFailsClosedOnUnrelatedProcess(t *testing.T) {
	isolateEnv(t)

	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "http 404",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			},
		},
		{
			name: "other service json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"service":"other-app"}`))
			},
		},
		{
			name: "non-json response",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><body>hello</body></html>`))
			},
		},
		{
			name: "http 503 unrelated service",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"service":"other-app","status":"degraded"}`))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			port := srv.Listener.Addr().(*net.TCPAddr).Port
			var out, errOut bytes.Buffer
			browserCalled := false
			cmd := cli.NewRootCmd(cli.Deps{
				Version: "dev",
				OpenBrowser: func(string) error {
					browserCalled = true
					return nil
				},
				HTTPClient: srv.Client(),
				Out:        &out,
				ErrOut:     &errOut,
			})
			cmd.SetArgs([]string{"web", "--port", strconv.Itoa(port), "--no-open"})

			err := cmd.Execute()
			if err == nil {
				t.Fatalf("expected fail-closed error for occupied port %d, got nil (stdout=%q)", port, out.String())
			}
			if browserCalled {
				t.Fatalf("browser must not open on port conflict failure")
			}
			msg := err.Error()
			if !strings.Contains(msg, strconv.Itoa(port)) {
				t.Fatalf("error %q must mention occupied port %d", msg, port)
			}
			if !strings.Contains(msg, "--port") {
				t.Fatalf("error %q must mention --port flag", msg)
			}
		})
	}

	t.Run("unresponsive tcp listener times out and fails closed", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen dummy tcp: %v", err)
		}
		defer ln.Close()

		done := make(chan struct{})
		defer close(done)
		go func() {
			for {
				conn, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					<-done
				}(conn)
			}
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			Out:     &out,
			ErrOut:  &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", strconv.Itoa(port), "--no-open"})

		start := time.Now()
		execErr := cmd.Execute()
		elapsed := time.Since(start)
		if execErr == nil {
			t.Fatalf("expected error on unresponsive occupied port %d, got nil", port)
		}
		if elapsed > 4*time.Second {
			t.Fatalf("expected probe timeout around 1.5s, took %s", elapsed)
		}
		if !strings.Contains(execErr.Error(), strconv.Itoa(port)) || !strings.Contains(execErr.Error(), "--port") {
			t.Fatalf("error %q must mention port %d and --port", execErr.Error(), port)
		}
	})
}

func TestCLI_WebOpensBrowserWithBootstrapToken(t *testing.T) {
	isolateEnv(t)
	t.Setenv("QUASARANK_BOOTSTRAP_TOKEN", "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var openedURL string
	var probeStatus int
	var probeErr error

	var out, errOut bytes.Buffer
	cmd := cli.NewRootCmd(cli.Deps{
		Version: "dev",
		OpenBrowser: func(u string) error {
			openedURL = u
			// Verify the single bound listener is live and accepts the bootstrap token.
			client := &http.Client{
				Timeout: 2 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			resp, err := client.Get(u)
			if err != nil {
				probeErr = err
			} else {
				probeStatus = resp.StatusCode
				_ = resp.Body.Close()
			}
			cancel()
			return nil
		},
		Out:    &out,
		ErrOut: &errOut,
	})
	cmd.SetArgs([]string{"web", "--port", "0"})

	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("lab web --port 0 failed: %v (stderr=%s)", err, errOut.String())
	}

	re := regexp.MustCompile(`^http://127\.0\.0\.1:\d+/\?token=[0-9a-f]{64}$`)
	if !re.MatchString(openedURL) {
		t.Fatalf("opened URL %q does not match %s", openedURL, re.String())
	}
	if probeErr != nil {
		t.Fatalf("live bootstrap URL probe failed: %v", probeErr)
	}
	if probeStatus != http.StatusFound {
		t.Fatalf("expected 302 redirect on valid bootstrap token URL, got %d", probeStatus)
	}
	if !strings.Contains(out.String(), "Quasarank local workbench listening at ") {
		t.Fatalf("expected stdout to contain %q, got %q", "Quasarank local workbench listening at ", out.String())
	}
}

func TestCLI_WebOpenBrowserErrorSynchronizedAndRedacted(t *testing.T) {
	isolateEnv(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		out, errOut bytes.Buffer
		token       string
		wg          sync.WaitGroup
	)

	cmd := cli.NewRootCmd(cli.Deps{
		Version: "dev",
		OpenBrowser: func(u string) error {
			parsed, err := url.Parse(u)
			if err != nil {
				cancel()
				return err
			}
			token = parsed.Query().Get("token")
			healthURL := parsed.Scheme + "://" + parsed.Host + "/api/v1/health"

			// Drive concurrent live HTTP requests so srv logs to errOut at the same
			// time lab web logs the OpenBrowser failure.
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer cancel()
				client := &http.Client{Timeout: 2 * time.Second}
				for range 5 {
					resp, reqErr := client.Get(healthURL)
					if reqErr == nil {
						_ = resp.Body.Close()
					}
				}
			}()

			// Echo the full launchURL (including bootstrap token) in the error.
			return fmt.Errorf("xdg-open %s: exit status 1", u)
		},
		Out:    &out,
		ErrOut: &errOut,
	})
	cmd.SetArgs([]string{"web", "--port", "0"})

	execErr := cmd.ExecuteContext(ctx)
	wg.Wait()
	if execErr != nil {
		t.Fatalf("lab web --port 0 failed: %v", execErr)
	}
	if len(token) != 64 {
		t.Fatalf("expected 64-char bootstrap token, got %q", token)
	}

	stderrLog := errOut.String()
	if !strings.Contains(stderrLog, "failed to open browser") {
		t.Fatalf("expected browser warning in slog output, got:\n%s", stderrLog)
	}
	if !strings.Contains(stderrLog, "/api/v1/health") {
		t.Fatalf("expected concurrent HTTP request logs in slog output, got:\n%s", stderrLog)
	}
	if !strings.Contains(stderrLog, "[REDACTED]") {
		t.Fatalf("expected redacted token marker in slog output, got:\n%s", stderrLog)
	}
	if strings.Contains(stderrLog, token) {
		t.Fatalf("bootstrap token leaked into stderr log:\n%s", stderrLog)
	}
}

func TestCLI_WebBootstrapTokenEnv(t *testing.T) {
	t.Run("valid 64-hex QUASARANK_BOOTSTRAP_TOKEN is honored", func(t *testing.T) {
		isolateEnv(t)
		wantToken := strings.Repeat("a1", 32)
		t.Setenv("QUASARANK_BOOTSTRAP_TOKEN", wantToken)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var openedURL string
		var probeStatus int
		var probeErr error

		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			OpenBrowser: func(u string) error {
				openedURL = u
				client := &http.Client{
					Timeout: 2 * time.Second,
					CheckRedirect: func(*http.Request, []*http.Request) error {
						return http.ErrUseLastResponse
					},
				}
				resp, err := client.Get(u)
				if err != nil {
					probeErr = err
				} else {
					probeStatus = resp.StatusCode
					_ = resp.Body.Close()
				}
				cancel()
				return nil
			},
			Out:    &out,
			ErrOut: &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", "0"})

		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("quasarank web --port 0 failed: %v (stderr=%s)", err, errOut.String())
		}

		parsed, err := url.Parse(openedURL)
		if err != nil {
			t.Fatalf("parse opened URL %q: %v", openedURL, err)
		}
		if got := parsed.Query().Get("token"); got != wantToken {
			t.Fatalf("expected bootstrap token %q, got %q", wantToken, got)
		}
		if probeErr != nil {
			t.Fatalf("live bootstrap URL probe failed: %v", probeErr)
		}
		if probeStatus != http.StatusFound {
			t.Fatalf("expected 302 redirect on configured bootstrap token URL, got %d", probeStatus)
		}
	})

	t.Run("short QUASARANK_BOOTSTRAP_TOKEN fails closed", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("QUASARANK_BOOTSTRAP_TOKEN", "short")

		var out, errOut bytes.Buffer
		browserCalled := false
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			OpenBrowser: func(string) error {
				browserCalled = true
				return nil
			},
			Out:    &out,
			ErrOut: &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", "0", "--no-open"})

		err := cmd.Execute()
		if err == nil {
			t.Fatalf("expected error for short QUASARANK_BOOTSTRAP_TOKEN, got nil (stdout=%q)", out.String())
		}
		if browserCalled {
			t.Fatalf("browser must not open when QUASARANK_BOOTSTRAP_TOKEN is invalid")
		}
		if !strings.Contains(err.Error(), "QUASARANK_BOOTSTRAP_TOKEN") || !strings.Contains(err.Error(), "32") {
			t.Fatalf("expected QUASARANK_BOOTSTRAP_TOKEN length validation error, got: %v", err)
		}
	})
}

func TestWebCmd_BootstrapTokenIgnoresLegacyLabEnv(t *testing.T) {
	reHex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)

	for _, tc := range []struct {
		name     string
		labValue string
	}{
		{name: "short legacy LAB_BOOTSTRAP_TOKEN is ignored", labValue: "short"},
		{name: "64-hex legacy LAB_BOOTSTRAP_TOKEN is ignored", labValue: strings.Repeat("b2", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			t.Setenv("LAB_BOOTSTRAP_TOKEN", tc.labValue)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var openedURL string
			var out, errOut bytes.Buffer
			cmd := cli.NewRootCmd(cli.Deps{
				Version: "dev",
				OpenBrowser: func(u string) error {
					openedURL = u
					cancel()
					return nil
				},
				Out:    &out,
				ErrOut: &errOut,
			})
			cmd.SetArgs([]string{"web", "--port", "0"})

			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Fatalf("quasarank web --port 0 failed with LAB_BOOTSTRAP_TOKEN=%q: %v (stderr=%s)", tc.labValue, err, errOut.String())
			}
			parsed, err := url.Parse(openedURL)
			if err != nil {
				t.Fatalf("parse opened URL %q: %v", openedURL, err)
			}
			gotToken := parsed.Query().Get("token")
			if !reHex64.MatchString(gotToken) {
				t.Fatalf("expected generated 64-hex bootstrap token, got %q", gotToken)
			}
			if gotToken == tc.labValue {
				t.Fatalf("quasarank web honored retired LAB_BOOTSTRAP_TOKEN %q", tc.labValue)
			}
		})
	}
}

func TestCLI_IgnoresLegacyLabEnvVars(t *testing.T) {
	t.Run("config check ignores LAB_FORMAT=bogus", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("LAB_FORMAT", "bogus")

		out, stderr, err := runCLI(t, cli.Deps{}, "config", "check")
		if err != nil {
			t.Fatalf("config check failed under retired LAB_FORMAT=bogus: %v (stderr=%s)", err, stderr)
		}
		if !strings.Contains(out, "config: ok\n") {
			t.Fatalf("config check output = %q, want default text summary", out)
		}
	})

	t.Run("config path ignores LAB_DATA_DIR, LAB_CACHE_DIR, and LAB_FORMAT", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("QUASARANK_DATA_DIR", "")
		base := t.TempDir()
		xdgCfg := filepath.Join(base, "cfg")
		xdgData := filepath.Join(base, "data")
		xdgCache := filepath.Join(base, "cache")
		t.Setenv("XDG_CONFIG_HOME", xdgCfg)
		t.Setenv("XDG_DATA_HOME", xdgData)
		t.Setenv("XDG_CACHE_HOME", xdgCache)
		t.Setenv("LAB_DATA_DIR", filepath.Join(base, "legacy-data"))
		t.Setenv("LAB_CACHE_DIR", filepath.Join(base, "legacy-cache"))
		t.Setenv("LAB_FORMAT", "bogus")

		out, stderr, err := runCLI(t, cli.Deps{}, "config", "path")
		if err != nil {
			t.Fatalf("config path failed under retired LAB_* vars: %v (stderr=%s)", err, stderr)
		}
		want := fmt.Sprintf("config_dir: %s\nenv_file: %s\ndata_dir: %s\ncache_dir: %s\n",
			filepath.Join(xdgCfg, "quasarank"),
			filepath.Join(xdgCfg, "quasarank", ".env"),
			filepath.Join(xdgData, "quasarank"),
			filepath.Join(xdgCache, "quasarank"),
		)
		if out != want {
			t.Fatalf("config path =\n%q\nwant:\n%q", out, want)
		}
	})

	t.Run("web ignores LAB_BOOTSTRAP_TOKEN=short", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("LAB_BOOTSTRAP_TOKEN", "short")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var openedURL string
		var out, errOut bytes.Buffer
		cmd := cli.NewRootCmd(cli.Deps{
			Version: "dev",
			OpenBrowser: func(u string) error {
				openedURL = u
				cancel()
				return nil
			},
			Out:    &out,
			ErrOut: &errOut,
		})
		cmd.SetArgs([]string{"web", "--port", "0"})

		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("web failed under retired LAB_BOOTSTRAP_TOKEN=short: %v (stderr=%s)", err, errOut.String())
		}
		if openedURL == "" {
			t.Fatal("web did not reach OpenBrowser under retired LAB_BOOTSTRAP_TOKEN=short")
		}
	})

	t.Run("mcp token set ignores LAB_MCP_BEARER_TOKEN=short", func(t *testing.T) {
		isolateEnv(t)
		t.Setenv("LAB_MCP_BEARER_TOKEN", "short")

		envFile := filepath.Join(t.TempDir(), "quasarank.env")
		validToken := strings.Repeat("Ab0._~+/=-", 4)
		out, stderr, err := runCLI(t, cli.Deps{In: strings.NewReader(validToken + "\n")},
			"mcp", "token", "set", "--stdin", "--env-file", envFile)
		if err != nil {
			t.Fatalf("mcp token set failed under retired LAB_MCP_BEARER_TOKEN=short: %v (stderr=%s)", err, stderr)
		}
		if out != "configured: true\nsource: dotenv\n" {
			t.Fatalf("mcp token set stdout = %q, want configured: true / source: dotenv", out)
		}
		statusOut, statusErr, err := runCLI(t, cli.Deps{}, "mcp", "token", "status", "--env-file", envFile)
		if err != nil {
			t.Fatalf("mcp token status failed under retired LAB_MCP_BEARER_TOKEN=short: %v (stderr=%s)", err, statusErr)
		}
		if statusOut != "configured: true\nsource: dotenv\n" {
			t.Fatalf("mcp token status stdout = %q, want configured: true / source: dotenv", statusOut)
		}
	})
}

func TestConfigCheck_ReportsOutboundEgressModeAndFailsClosedOnUnknown(t *testing.T) {
	isolateEnv(t)
	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "loopback_only")

	out, _, err := runCLI(t, cli.Deps{}, "config", "check", "--format", "json")
	if err != nil {
		t.Fatalf("config check json: %v", err)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("decode json: %v\n%s", err, out)
	}
	if summary["outbound_egress_mode"] != "loopback_only" {
		t.Errorf("outbound_egress_mode = %v, want loopback_only", summary["outbound_egress_mode"])
	}

	out, _, err = runCLI(t, cli.Deps{}, "config", "check", "--format", "text")
	if err != nil {
		t.Fatalf("config check text: %v", err)
	}
	if !strings.Contains(out, "\noutbound_egress_mode: loopback_only\n") {
		t.Errorf("text output missing outbound_egress_mode line:\n%s", out)
	}

	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "open")
	_, _, err = runCLI(t, cli.Deps{}, "config", "check")
	if err == nil || cli.ExitCode(err) != 2 {
		t.Fatalf("config check with unknown mode: err=%v exit=%d, want exit 2", err, cli.ExitCode(err))
	}
}

func TestCLI_HelpEndsWithCanonicalDocsLine(t *testing.T) {
	isolateEnv(t)
	want := "Docs & deployment guide: https://" + "quasarank" + ".com/docs"

	var paths [][]string
	var walk func(c interface {
		Commands() []*cobra.Command
	}, prefix []string)
	walk = func(c interface {
		Commands() []*cobra.Command
	}, prefix []string) {
		for _, sub := range c.Commands() {
			if !sub.IsAvailableCommand() {
				continue
			}
			p := append(append([]string{}, prefix...), sub.Name())
			paths = append(paths, p)
			walk(sub, p)
		}
	}
	walk(cli.NewRootCmd(cli.Deps{Version: "dev"}), nil)
	if len(paths) < 10 {
		t.Fatalf("expected at least 10 command paths, got %d", len(paths))
	}

	cases := [][]string{{"--help"}, {"help"}, {"help", "audit", "run"}}
	for _, p := range paths {
		cases = append(cases, append(append([]string{}, p...), "--help"))
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, err := runCLI(t, cli.Deps{}, args...)
			if err != nil {
				t.Fatalf("help failed: %v", err)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want empty", stderr)
			}
			if n := strings.Count(stdout, want); n != 1 {
				t.Errorf("docs line count = %d, want 1:\n%s", n, stdout)
			}
			lines := strings.Split(strings.TrimRight(stdout, "\n \t"), "\n")
			if last := strings.TrimSpace(lines[len(lines)-1]); last != want {
				t.Errorf("last line = %q, want %q", last, want)
			}
			if strings.Contains(stdout, "free-visibility-report") {
				t.Errorf("help must not carry the free report link")
			}
		})
	}
}

func TestCLI_DBProviderFlagsAndConflictFailClosed(t *testing.T) {
	dir := isolateEnv(t)

	// Verify root help documents --db-provider, --sqlite-path, and updated --database-url
	// without adding new top-level subcommands.
	helpOut, _, err := runCLI(t, cli.Deps{}, "--help")
	if err != nil {
		t.Fatalf("root --help failed: %v", err)
	}
	for _, want := range []string{
		"--db-provider",
		"Database backend: sqlite (default) or postgres",
		"--sqlite-path",
		"Path to local SQLite database file (defaults to <data-dir>/quasarank.db)",
		"--database-url",
		"PostgreSQL connection URL (selects postgres when --db-provider is unset)",
	} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("root --help missing %q:\n%s", want, helpOut)
		}
	}

	rootCmd := cli.NewRootCmd(cli.Deps{Version: "dev"})
	var subNames []string
	for _, c := range rootCmd.Commands() {
		if c.IsAvailableCommand() {
			subNames = append(subNames, c.Name())
		}
	}
	subSet := make(map[string]bool, len(subNames))
	for _, name := range subNames {
		subSet[name] = true
	}
	wantSubs := []string{"aivis", "audit", "backlinks", "budget", "config", "context", "cron", "external", "jobs", "keywords", "mcp", "project", "scrape", "serp", "version", "web"}
	for _, want := range wantSubs {
		if !subSet[want] {
			t.Fatalf("root subcommands = %v, missing %q", subNames, want)
		}
	}
	for _, forbidden := range []string{"db", "sqlite", "postgres"} {
		if subSet[forbidden] {
			t.Fatalf("root subcommands = %v, must not add database-provider subcommand %q", subNames, forbidden)
		}
	}

	// 1. --db-provider postgres with no URL exits 2 on config check, project list, and web.
	for _, args := range [][]string{
		{"config", "check", "--db-provider", "postgres"},
		{"project", "list", "--db-provider", "postgres"},
		{"web", "--port", "0", "--no-open", "--db-provider", "postgres"},
	} {
		_, _, err := runCLI(t, cli.Deps{}, args...)
		if !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
			t.Fatalf("%v: err=%v exit=%d, want ErrValidation exit 2", args, err, cli.ExitCode(err))
		}
	}

	// 2. --db-provider sqlite --database-url postgres://... conflicts at flag tier and exits 2 without echoing password.
	const canaryPass = "CONFLICT_CANARY_PASS_5511"
	conflictDSN := "postgres://user:" + canaryPass + "@127.0.0.1:5432/quasarank_test"
	for _, args := range [][]string{
		{"config", "check", "--db-provider", "sqlite", "--database-url", conflictDSN},
		{"project", "list", "--db-provider", "sqlite", "--database-url", conflictDSN},
	} {
		stdout, stderr, err := runCLI(t, cli.Deps{}, args...)
		if !errors.Is(err, domain.ErrValidation) || cli.ExitCode(err) != 2 {
			t.Fatalf("%v: err=%v exit=%d, want ErrValidation exit 2", args, err, cli.ExitCode(err))
		}
		if strings.Contains(stdout+stderr+err.Error(), canaryPass) {
			t.Fatalf("%v leaked database password", args)
		}
	}

	// 3. --db-provider sqlite overrides .env QUASARANK_DATABASE_URL=postgres://... (unreachable).
	envPath := filepath.Join(dir, "pg.env")
	if err := os.WriteFile(envPath, []byte("QUASARANK_DATABASE_URL=postgres://user:secret@127.0.0.1:1/unreachable_test?connect_timeout=1\n"), 0o600); err != nil {
		t.Fatalf("write pg.env: %v", err)
	}
	customSQLite := filepath.Join(t.TempDir(), "override.db")

	out, stderr, err := runCLI(t, cli.Deps{},
		"config", "check",
		"--env-file", envPath,
		"--db-provider", "sqlite",
		"--sqlite-path", customSQLite,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("config check with --db-provider sqlite over .env failed: %v (stderr=%s)", err, stderr)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("unmarshal config check json: %v (raw=%q)", err, out)
	}
	if summary["db_provider"] != config.DBProviderSQLite || summary["sqlite_path"] != customSQLite {
		t.Fatalf("config check summary db_provider=%v sqlite_path=%v, want sqlite/%s", summary["db_provider"], summary["sqlite_path"], customSQLite)
	}

	// Executing a DB-backed CLI command with the same override succeeds against customSQLite without touching Postgres.
	out, stderr, err = runCLI(t, cli.Deps{},
		"project", "list",
		"--env-file", envPath,
		"--db-provider", "sqlite",
		"--sqlite-path", customSQLite,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("project list with --db-provider sqlite over .env failed: %v (stderr=%s)", err, stderr)
	}
	if _, statErr := os.Stat(customSQLite); statErr != nil {
		t.Fatalf("expected custom sqlite db at %s: %v", customSQLite, statErr)
	}
	var listResp map[string]any
	if err := json.Unmarshal([]byte(out), &listResp); err != nil {
		t.Fatalf("parse project list json: %v (raw=%q)", err, out)
	}
	if _, ok := listResp["projects"]; !ok {
		t.Fatalf("project list json missing projects key: %s", out)
	}
}
