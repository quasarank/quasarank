package config_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func ptr[T any](v T) *T {
	return &v
}

func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv %s: %v", key, err)
	}
}

func clearLabEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "LAB_") || strings.HasPrefix(upper, "QUASARANK_") {
			unsetEnv(t, key)
		}
	}
}

func TestXDGDefaults_RespectsEnvOverridesAndDataDirCacheFallback(t *testing.T) {
	clearLabEnv(t)

	root := t.TempDir()
	xdgCfg := filepath.Join(root, "xdg-cfg")
	xdgData := filepath.Join(root, "xdg-data")
	xdgCache := filepath.Join(root, "xdg-cache")

	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CACHE_HOME", xdgCache)

	if got, want := config.DefaultConfigDir(), filepath.Join(xdgCfg, "quasarank"); got != want {
		t.Errorf("DefaultConfigDir() = %q, want %q", got, want)
	}
	if got, want := config.DefaultDataDir(), filepath.Join(xdgData, "quasarank"); got != want {
		t.Errorf("DefaultDataDir() = %q, want %q", got, want)
	}
	if got, want := config.DefaultCacheDir(), filepath.Join(xdgCache, "quasarank"); got != want {
		t.Errorf("DefaultCacheDir() = %q, want %q", got, want)
	}
	if got, want := config.DefaultEnvFile(), filepath.Join(xdgCfg, "quasarank", ".env"); got != want {
		t.Errorf("DefaultEnvFile() = %q, want %q", got, want)
	}

	def := config.DefaultConfig()
	if def.ConfigDir != filepath.Join(xdgCfg, "quasarank") {
		t.Errorf("DefaultConfig.ConfigDir = %q, want %q", def.ConfigDir, filepath.Join(xdgCfg, "quasarank"))
	}
	if def.EnvFile != filepath.Join(xdgCfg, "quasarank", ".env") {
		t.Errorf("DefaultConfig.EnvFile = %q, want %q", def.EnvFile, filepath.Join(xdgCfg, "quasarank", ".env"))
	}
	if def.DataDir != filepath.Join(xdgData, "quasarank") {
		t.Errorf("DefaultConfig.DataDir = %q, want %q", def.DataDir, filepath.Join(xdgData, "quasarank"))
	}
	if def.CacheDir != filepath.Join(xdgCache, "quasarank") {
		t.Errorf("DefaultConfig.CacheDir = %q, want %q", def.CacheDir, filepath.Join(xdgCache, "quasarank"))
	}

	// Setting FlagOverrides.DataDir without CacheDir places CacheDir at <DataDir>/cache.
	customData := filepath.Join(root, "isolated-data")
	cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(customData)})
	if err != nil {
		t.Fatalf("config.Load(DataDir only): %v", err)
	}
	if cfg.DataDir != customData {
		t.Errorf("cfg.DataDir = %q, want %q", cfg.DataDir, customData)
	}
	if want := filepath.Join(customData, "cache"); cfg.CacheDir != want {
		t.Errorf("cfg.CacheDir = %q, want %q (<DataDir>/cache fallback)", cfg.CacheDir, want)
	}

	// Explicit FlagOverrides.CacheDir wins over <DataDir>/cache fallback.
	customCache := filepath.Join(root, "explicit-cache")
	cfg2, err := config.Load(config.FlagOverrides{
		DataDir:  ptr(customData),
		CacheDir: ptr(customCache),
	})
	if err != nil {
		t.Fatalf("config.Load(DataDir + CacheDir): %v", err)
	}
	if cfg2.CacheDir != customCache {
		t.Errorf("cfg2.CacheDir = %q, want %q", cfg2.CacheDir, customCache)
	}

	// QUASARANK_DATA_DIR env without CacheDir also falls back to <DataDir>/cache.
	envData := filepath.Join(root, "env-data")
	t.Setenv("QUASARANK_DATA_DIR", envData)
	cfg3, err := config.Load(config.FlagOverrides{})
	if err != nil {
		t.Fatalf("config.Load(QUASARANK_DATA_DIR): %v", err)
	}
	if cfg3.DataDir != envData || cfg3.CacheDir != filepath.Join(envData, "cache") {
		t.Errorf("env data/cache = (%q, %q), want (%q, %q)", cfg3.DataDir, cfg3.CacheDir, envData, filepath.Join(envData, "cache"))
	}

	// Unset XDG_* falls back under HOME.
	unsetEnv(t, "XDG_CONFIG_HOME")
	unsetEnv(t, "XDG_DATA_HOME")
	unsetEnv(t, "XDG_CACHE_HOME")
	if got := config.DefaultConfigDir(); !strings.HasSuffix(got, string(filepath.Separator)+"quasarank") {
		t.Errorf("fallback DefaultConfigDir() = %q, want .../quasarank", got)
	}
	if got := config.DefaultDataDir(); !strings.HasSuffix(got, string(filepath.Separator)+"quasarank") {
		t.Errorf("fallback DefaultDataDir() = %q, want .../quasarank", got)
	}
	if got := config.DefaultCacheDir(); !strings.HasSuffix(got, string(filepath.Separator)+"quasarank") {
		t.Errorf("fallback DefaultCacheDir() = %q, want .../quasarank", got)
	}
}

func TestParseDotEnv_QuotesCommentsExportsAndUnknownKeys(t *testing.T) {
	input := strings.Join([]string{
		"# full line comment",
		"   # indented comment",
		"",
		"PLAIN_KEY=hello",
		"SPACED_KEY =   world  ",
		"export EXPORTED_KEY=exported-value",
		"INLINE_COMMENT=alpha # trailing comment should be stripped",
		"URL_WITH_FRAG=https://example.com/path#section",
		"SINGLE_QUOTED='value # keeps hash and \\n literal'",
		`DOUBLE_QUOTED="line1\nline2\t\"quoted\"\\slash # keeps hash"`,
		`SINGLE_WITH_TRAIL='single-ok' # trailing comment`,
		`DOUBLE_WITH_TRAIL="double-ok" # trailing comment`,
		`EMPTY_SINGLE=''`,
		`EMPTY_DOUBLE=""`,
		`WHITESPACE_DOUBLE="   "`,
		"EMPTY_KEY=",
		"EMPTY_WITH_COMMENT= # only comment",
		"UNKNOWN_FUTURE_KEY=silently-accepted",
		"PLAIN_KEY=overridden-later",
		"",
	}, "\n")

	got, err := config.ParseDotEnv(strings.NewReader(input), "/tmp/test.env")
	if err != nil {
		t.Fatalf("ParseDotEnv returned unexpected error: %v", err)
	}

	want := map[string]string{
		"PLAIN_KEY":          "overridden-later",
		"SPACED_KEY":         "world",
		"EXPORTED_KEY":       "exported-value",
		"INLINE_COMMENT":     "alpha",
		"URL_WITH_FRAG":      "https://example.com/path#section",
		"SINGLE_QUOTED":      `value # keeps hash and \n literal`,
		"DOUBLE_QUOTED":      "line1\nline2\t\"quoted\"\\slash # keeps hash",
		"SINGLE_WITH_TRAIL":  "single-ok",
		"DOUBLE_WITH_TRAIL":  "double-ok",
		"EMPTY_SINGLE":       "",
		"EMPTY_DOUBLE":       "",
		"WHITESPACE_DOUBLE":  "   ",
		"EMPTY_KEY":          "",
		"EMPTY_WITH_COMMENT": "",
		"UNKNOWN_FUTURE_KEY": "silently-accepted",
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseDotEnv mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestParseDotEnv_SyntaxErrorRedactsSecretLine(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantLine string
	}{
		{
			name:     "unterminated_double_quote",
			input:    "QUASARANK_OPENROUTER_API_KEY=\"sk-" + "secret-leak-test\n",
			wantLine: ":1:",
		},
		{
			name:     "unterminated_single_quote",
			input:    "# header\nQUASARANK_OPENROUTER_API_KEY='sk-" + "secret-single\n",
			wantLine: ":2:",
		},
		{
			name:     "missing_equals",
			input:    "sk-" + "bare-secret-line\n",
			wantLine: ":1:",
		},
		{
			name:     "invalid_key_with_secret",
			input:    "123-sk-" + "bad-key=sk-" + "secret-value\n",
			wantLine: ":1:",
		},
		{
			name:     "trailing_garbage_after_quote",
			input:    "QUASARANK_OPENROUTER_API_KEY=\"sk-" + "secret-val\" sk-" + "trailing\n",
			wantLine: ":1:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ParseDotEnv(strings.NewReader(tc.input), "/tmp/secret.env")
			if err == nil {
				t.Fatalf("expected syntax error for %s, got nil", tc.name)
			}
			if !errors.Is(err, domain.ErrValidation) {
				t.Errorf("error = %v, want errors.Is(err, domain.ErrValidation)", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantLine) {
				t.Errorf("error %q missing line marker %q", msg, tc.wantLine)
			}
			if strings.Contains(msg, "sk-") {
				t.Fatalf("error leaked secret substring: %q", msg)
			}
		})
	}
}

func TestLoad_TierPrecedence_FlagsBeatProcessEnvBeatDotEnvBeatDefaults(t *testing.T) {
	clearLabEnv(t)

	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, ".env")
	dotEnvContent := strings.Join([]string{
		"QUASARANK_PORT=7810",
		"QUASARANK_DATABASE_URL=postgres://dotenv/db",
		"QUASARANK_API_BASE_URL=http://dotenv.local",
		"QUASARANK_API_KEY=dotenv-pub-key",
		"QUASARANK_OPENROUTER_MODEL=dotenv-model",
		"",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(dotEnvContent), 0o600); err != nil {
		t.Fatalf("write temp .env: %v", err)
	}

	// Process ENV QUASARANK_PORT=7900 must beat .env QUASARANK_PORT=7810.
	t.Setenv("QUASARANK_PORT", "7900")
	t.Setenv("QUASARANK_DATABASE_URL", "postgres://env/db")

	// First check without port flag: QUASARANK_PORT in Process ENV beats QUASARANK_PORT in .env.
	cfgEnvWins, err := config.Load(config.FlagOverrides{
		DataDir: ptr(tmpDir),
		EnvFile: ptr(envPath),
	})
	if err != nil {
		t.Fatalf("config.Load (env beats dotenv) failed: %v", err)
	}
	if cfgEnvWins.Server.Port != 7900 {
		t.Errorf("cfgEnvWins.Server.Port = %d, want 7900 (Process ENV QUASARANK_PORT beats .env QUASARANK_PORT)", cfgEnvWins.Server.Port)
	}
	if !cfgEnvWins.EnvFileExists {
		t.Errorf("cfgEnvWins.EnvFileExists = false, want true")
	}
	if cfgEnvWins.EnvFile != envPath {
		t.Errorf("cfgEnvWins.EnvFile = %q, want %q", cfgEnvWins.EnvFile, envPath)
	}
	if cfgEnvWins.APISwap.APIKey != "dotenv-pub-key" {
		t.Errorf("cfgEnvWins.APISwap.APIKey = %q, want dotenv-pub-key", cfgEnvWins.APISwap.APIKey)
	}
	if cfgEnvWins.External.OpenRouter.Model != "dotenv-model" {
		t.Errorf("cfgEnvWins.External.OpenRouter.Model = %q, want dotenv-model", cfgEnvWins.External.OpenRouter.Model)
	}

	// Now check with flag override: FlagOverrides.Port beats Process ENV and .env.
	cfg, err := config.Load(config.FlagOverrides{
		DataDir: ptr(tmpDir),
		EnvFile: ptr(envPath),
		Port:    ptr(7817),
	})
	if err != nil {
		t.Fatalf("config.Load returned unexpected error: %v", err)
	}

	if cfg.Server.Port != 7817 {
		t.Errorf("cfg.Server.Port = %d, want 7817 (flag over env/dotenv)", cfg.Server.Port)
	}
	if cfg.DatabaseURL != "postgres://env/db" {
		t.Errorf("cfg.DatabaseURL = %q, want %q (env over dotenv)", cfg.DatabaseURL, "postgres://env/db")
	}
	if cfg.APISwap.BaseURL != "http://dotenv.local" {
		t.Errorf("cfg.APISwap.BaseURL = %q, want %q (dotenv over default)", cfg.APISwap.BaseURL, "http://dotenv.local")
	}
	if cfg.DBMaxConns != int32(10) {
		t.Errorf("cfg.DBMaxConns = %d, want 10 (default)", cfg.DBMaxConns)
	}
	if cfg.Format != "text" {
		t.Errorf("cfg.Format = %q, want %q (default)", cfg.Format, "text")
	}
	if cfg.Server.Host != "127.0.0.1" {
		t.Errorf("cfg.Server.Host = %q, want 127.0.0.1", cfg.Server.Host)
	}
	if cfg.Server.OAuthCallbackPort != 7812 {
		t.Errorf("cfg.Server.OAuthCallbackPort = %d, want 7812", cfg.Server.OAuthCallbackPort)
	}
	if cfg.APISwap.TimeoutMS != 15000 {
		t.Errorf("cfg.APISwap.TimeoutMS = %d, want 15000", cfg.APISwap.TimeoutMS)
	}
	if cfg.APISwap.FallbackPolicy != "fail_closed" {
		t.Errorf("cfg.APISwap.FallbackPolicy = %q, want fail_closed", cfg.APISwap.FallbackPolicy)
	}

	wantCaps := map[string]string{
		"audit.page_analyzer_ext":    "stub",
		"search.opportunity_scorer":  "local",
		"ai_visibility.evaluator":    "local",
		"content.semantic_processor": "stub",
		"data.serp_enrichment":       "local",
		"data.js_renderer":           "local",
	}
	for slot, wantMode := range wantCaps {
		got, ok := cfg.APISwap.Capabilities[slot]
		if !ok {
			t.Errorf("missing default capability slot %q", slot)
			continue
		}
		if got.Mode != wantMode {
			t.Errorf("capability %q mode = %q, want %q", slot, got.Mode, wantMode)
		}
	}
}

func TestLoad_TestingSkipsImplicitHostDotEnvUnlessExplicit(t *testing.T) {
	clearLabEnv(t)

	xdgCfg := t.TempDir()
	hostDir := filepath.Join(xdgCfg, "quasarank")
	if err := os.MkdirAll(hostDir, 0o700); err != nil {
		t.Fatalf("mkdir host config dir: %v", err)
	}
	hostEnvFile := filepath.Join(hostDir, ".env")
	if err := os.WriteFile(hostEnvFile, []byte("QUASARANK_PORT=7999\n"), 0o600); err != nil {
		t.Fatalf("write host .env: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)

	// Implicit host .env must be skipped under go test (testing.Testing() == true).
	cfg, err := config.Load(config.FlagOverrides{})
	if err != nil {
		t.Fatalf("config.Load implicit during test failed: %v", err)
	}
	if cfg.Server.Port != 7810 {
		t.Errorf("cfg.Server.Port = %d, want 7810 (host .env must be ignored during go test)", cfg.Server.Port)
	}
	if cfg.EnvFileExists {
		t.Errorf("cfg.EnvFileExists = true, want false when implicit host .env is skipped")
	}
	if cfg.EnvFile != hostEnvFile {
		t.Errorf("cfg.EnvFile = %q, want %q", cfg.EnvFile, hostEnvFile)
	}

	// Explicit FlagOverrides.EnvFile loads 7999.
	cfgExplicit, err := config.Load(config.FlagOverrides{EnvFile: ptr(hostEnvFile)})
	if err != nil {
		t.Fatalf("config.Load explicit EnvFile failed: %v", err)
	}
	if cfgExplicit.Server.Port != 7999 {
		t.Errorf("cfgExplicit.Server.Port = %d, want 7999", cfgExplicit.Server.Port)
	}
	if !cfgExplicit.EnvFileExists {
		t.Errorf("cfgExplicit.EnvFileExists = false, want true")
	}

	// Explicit QUASARANK_ENV_FILE loads 7999.
	t.Setenv("QUASARANK_ENV_FILE", hostEnvFile)
	cfgEnvVar, err := config.Load(config.FlagOverrides{})
	if err != nil {
		t.Fatalf("config.Load via QUASARANK_ENV_FILE failed: %v", err)
	}
	if cfgEnvVar.Server.Port != 7999 || !cfgEnvVar.EnvFileExists {
		t.Errorf("QUASARANK_ENV_FILE resolved port=%d exists=%v, want 7999 true", cfgEnvVar.Server.Port, cfgEnvVar.EnvFileExists)
	}
	unsetEnv(t, "QUASARANK_ENV_FILE")

	// Missing explicit EnvFile fails closed.
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.env")
	if _, err := config.Load(config.FlagOverrides{EnvFile: ptr(missingPath)}); err == nil {
		t.Fatalf("expected error for missing explicit EnvFile, got nil")
	}
}

func TestUpsertDotEnvKey_Atomic0600PreservesCommentsAndDeletesNil(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested-cfg")
	envFile := filepath.Join(dir, ".env")

	// Seed initial file with comments, blank lines, and sibling keys (including legacy LAB_ key).
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initial := strings.Join([]string{
		"# Quasarank local config",
		"QUASARANK_PORT=7810",
		"",
		"# Legacy key kept alongside unrelated keys",
		"LAB_MCP_BEARER_TOKEN=legacy-token-placeholder",
		"QUASARANK_OPENROUTER_MODEL=anthropic/claude-sonnet",
		"",
	}, "\n")
	if err := os.WriteFile(envFile, []byte(initial), 0o644); err != nil {
		t.Fatalf("write initial .env: %v", err)
	}

	// Insert new key.
	tok1 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := config.UpsertDotEnvKey(envFile, "QUASARANK_MCP_BEARER_TOKEN", &tok1); err != nil {
		t.Fatalf("UpsertDotEnvKey insert: %v", err)
	}
	fi, err := os.Stat(envFile)
	if err != nil {
		t.Fatalf("stat .env: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".env perm after insert = %#o, want 0600", perm)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read .env: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"# Quasarank local config",
		"QUASARANK_PORT=7810",
		"# Legacy key kept alongside unrelated keys",
		"QUASARANK_OPENROUTER_MODEL=anthropic/claude-sonnet",
		"QUASARANK_MCP_BEARER_TOKEN=" + tok1,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("after insert, .env missing %q:\n%s", want, text)
		}
	}

	// Update existing key in place (with characters requiring quoting and escapes to verify round-trip).
	tok2 := "line1\nline2\tvalue with # hash, \\slash and \"quotes\""
	if err := config.UpsertDotEnvKey(envFile, "QUASARANK_MCP_BEARER_TOKEN", &tok2); err != nil {
		t.Fatalf("UpsertDotEnvKey update: %v", err)
	}
	parsed, exists, err := config.LoadDotEnvFile(envFile)
	if err != nil || !exists {
		t.Fatalf("LoadDotEnvFile after update: exists=%v err=%v", exists, err)
	}
	if parsed["QUASARANK_MCP_BEARER_TOKEN"] != tok2 {
		t.Errorf("round-tripped value = %q, want %q", parsed["QUASARANK_MCP_BEARER_TOKEN"], tok2)
	}
	if parsed["QUASARANK_PORT"] != "7810" || parsed["QUASARANK_OPENROUTER_MODEL"] != "anthropic/claude-sonnet" {
		t.Errorf("unrelated keys corrupted: %#v", parsed)
	}

	// Delete with nil removes only the target QUASARANK_MCP_BEARER_TOKEN key and leaves unrelated lines intact.
	if err := config.UpsertDotEnvKey(envFile, "QUASARANK_MCP_BEARER_TOKEN", nil); err != nil {
		t.Fatalf("UpsertDotEnvKey delete: %v", err)
	}
	fi, err = os.Stat(envFile)
	if err != nil {
		t.Fatalf("stat .env after delete: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf(".env perm after delete = %#o, want 0600", perm)
	}
	rawAfterDelete, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read .env after delete: %v", err)
	}
	textAfterDelete := string(rawAfterDelete)
	if strings.Contains(textAfterDelete, "QUASARANK_MCP_BEARER_TOKEN") {
		t.Errorf("deleted key still present:\n%s", textAfterDelete)
	}
	for _, want := range []string{
		"# Quasarank local config",
		"QUASARANK_PORT=7810",
		"LAB_MCP_BEARER_TOKEN=legacy-token-placeholder",
		"QUASARANK_OPENROUTER_MODEL=anthropic/claude-sonnet",
	} {
		if !strings.Contains(textAfterDelete, want) {
			t.Errorf("after delete, .env lost %q:\n%s", want, textAfterDelete)
		}
	}

	// Inserting into a non-existent nested file creates parent dir 0700 and file 0600.
	freshFile := filepath.Join(t.TempDir(), "fresh", "sub", ".env")
	if err := config.UpsertDotEnvKey(freshFile, "QUASARANK_PORT", ptr("7820")); err != nil {
		t.Fatalf("UpsertDotEnvKey fresh create: %v", err)
	}
	freshInfo, err := os.Stat(freshFile)
	if err != nil {
		t.Fatalf("stat fresh .env: %v", err)
	}
	if freshInfo.Mode().Perm() != 0o600 {
		t.Errorf("fresh .env perm = %#o, want 0600", freshInfo.Mode().Perm())
	}
	freshDirInfo, err := os.Stat(filepath.Dir(freshFile))
	if err != nil {
		t.Fatalf("stat fresh dir: %v", err)
	}
	if freshDirInfo.Mode().Perm() != 0o700 {
		t.Errorf("fresh parent dir perm = %#o, want 0700", freshDirInfo.Mode().Perm())
	}

	// Deleting from a non-existent file is a clean no-op.
	missingFile := filepath.Join(t.TempDir(), "missing", ".env")
	if err := config.UpsertDotEnvKey(missingFile, "QUASARANK_MCP_BEARER_TOKEN", nil); err != nil {
		t.Fatalf("UpsertDotEnvKey nil on missing file: %v", err)
	}
	if _, err := os.Stat(missingFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file should not be created on nil delete, stat err = %v", err)
	}
}

func TestEnvTemplate_MatchesDotEnvExampleAndLoadsCleanly(t *testing.T) {
	clearLabEnv(t)

	examplePath := filepath.Join("..", "..", ".env.example")
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("read %s: %v", examplePath, err)
	}
	tmpl := config.EnvTemplate()
	if tmpl != string(raw) {
		t.Fatalf("config.EnvTemplate() is out of sync with quasarank/.env.example")
	}

	parsed, err := config.ParseDotEnv(strings.NewReader(tmpl), examplePath)
	if err != nil {
		t.Fatalf("ParseDotEnv(.env.example) failed: %v", err)
	}
	requiredKeys := []string{
		"QUASARANK_DATABASE_URL",
		"QUASARANK_HOST",
		"QUASARANK_PORT",
		"QUASARANK_OAUTH_CALLBACK_PORT",
		"QUASARANK_DATAFORSEO_LOGIN",
		"QUASARANK_DATAFORSEO_PASSWORD",
		"QUASARANK_OPENROUTER_API_KEY",
		"QUASARANK_OPENROUTER_BASE_URL",
		"QUASARANK_OPENROUTER_MODEL",
		"QUASARANK_CONTEXT_API_KEY",
		"QUASARANK_GOOGLE_OAUTH_CLIENT_ID",
		"QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET",
		"QUASARANK_PAGESPEED_API_KEY",
		"QUASARANK_WEB_BOT_AUTH_JWK",
		"QUASARANK_WEB_BOT_AUTH_ORIGIN",
		"QUASARANK_LIGHTHOUSE_CHROME_PATH",
		"QUASARANK_MCP_BEARER_TOKEN",
		"QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT",
		"QUASARANK_BUDGET_DAILY_USD_LIMIT",
		"QUASARANK_API_BASE_URL",
		"QUASARANK_API_KEY",
		"QUASARANK_API_TIMEOUT_MS",
		"QUASARANK_API_FALLBACK_POLICY",
		"QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE",
		"QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_ENDPOINT",
		"QUASARANK_API_CAP_SEARCH_OPPORTUNITY_SCORER_MODE",
		"QUASARANK_API_CAP_SEARCH_OPPORTUNITY_SCORER_ENDPOINT",
		"QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_MODE",
		"QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_ENDPOINT",
		"QUASARANK_API_CAP_CONTENT_SEMANTIC_PROCESSOR_MODE",
		"QUASARANK_API_CAP_CONTENT_SEMANTIC_PROCESSOR_ENDPOINT",
		"QUASARANK_API_CAP_DATA_SERP_ENRICHMENT_MODE",
		"QUASARANK_API_CAP_DATA_SERP_ENRICHMENT_ENDPOINT",
		"QUASARANK_API_CAP_DATA_JS_RENDERER_MODE",
		"QUASARANK_API_CAP_DATA_JS_RENDERER_ENDPOINT",
	}
	for _, k := range requiredKeys {
		if _, ok := parsed[k]; !ok {
			t.Errorf(".env.example missing required key %s", k)
		}
	}

	for _, line := range []string{
		"# QUASARANK_DB_PROVIDER=sqlite",
		"# QUASARANK_SQLITE_PATH=",
		"# QUASARANK_TEST_DATABASE_URL=",
		"# QUASARANK_OUTBOUND_EGRESS_MODE=strict",
		"# QUASARANK_PAGESPEED_ENDPOINT=",
		"# QUASARANK_DATAFORSEO_BASE_URL=",
	} {
		if !slices.Contains(strings.Split(tmpl, "\n"), line) {
			t.Errorf("template missing line %q", line)
		}
	}
	if strings.Contains(strings.ToUpper(tmpl), "TR"+"EG") {
		t.Errorf("template still contains removed proxy marker")
	}

	keyLine := regexp.MustCompile(`^#?\s*(?:export\s+)?([A-Z][A-Z0-9_]*)=`)
	for _, line := range strings.Split(tmpl, "\n") {
		if m := keyLine.FindStringSubmatch(line); m != nil && !strings.HasPrefix(m[1], "QUASARANK_") {
			t.Errorf("template declares non-canonical key %s", m[1])
		}
	}

	absExample, err := filepath.Abs(examplePath)
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}
	cfg, err := config.Load(config.FlagOverrides{EnvFile: ptr(absExample)})
	if err != nil {
		t.Fatalf("config.Load(.env.example) failed: %v", err)
	}
	if cfg.OutboundEgressMode != config.OutboundEgressStrict {
		t.Errorf("loaded .env.example OutboundEgressMode = %q, want strict", cfg.OutboundEgressMode)
	}
	if cfg.EffectiveDBProvider() != config.DBProviderSQLite {
		t.Errorf("loaded .env.example EffectiveDBProvider() = %q, want %q", cfg.EffectiveDBProvider(), config.DBProviderSQLite)
	}
	if cfg.Server.Port != config.DefaultPort || cfg.Server.Host != config.DefaultHost {
		t.Errorf("loaded .env.example server = %s:%d, want %s:%d", cfg.Server.Host, cfg.Server.Port, config.DefaultHost, config.DefaultPort)
	}
}

func TestLoadDotEnvFile_MissingExistsAndSyntaxError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.env")
	vals, exists, err := config.LoadDotEnvFile(missing)
	if err != nil || exists || vals != nil {
		t.Fatalf("LoadDotEnvFile(missing) = (%v, %v, %v), want (nil, false, nil)", vals, exists, err)
	}

	valid := filepath.Join(t.TempDir(), "valid.env")
	if err := os.WriteFile(valid, []byte("QUASARANK_PORT=7822\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vals, exists, err = config.LoadDotEnvFile(valid)
	if err != nil || !exists || vals["QUASARANK_PORT"] != "7822" {
		t.Fatalf("LoadDotEnvFile(valid) = (%v, %v, %v), want (port=7822, true, nil)", vals, exists, err)
	}

	bad := filepath.Join(t.TempDir(), "bad.env")
	if err := os.WriteFile(bad, []byte("QUASARANK_API_KEY=\"sk-"+"unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vals, exists, err = config.LoadDotEnvFile(bad)
	if vals != nil || !exists || !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("LoadDotEnvFile(bad) = (%v, %v, %v), want (nil, true, ErrValidation)", vals, exists, err)
	}
	if strings.Contains(err.Error(), "sk-"+"unterminated") {
		t.Fatalf("LoadDotEnvFile error leaked secret: %q", err.Error())
	}
}

func TestLookupEnv_RequiresQuasarankPrefixAndIgnoresLegacyLab(t *testing.T) {
	clearLabEnv(t)

	if config.PublicEnvPrefix != "QUASARANK_" {
		t.Fatalf("PublicEnvPrefix = %q, want QUASARANK_", config.PublicEnvPrefix)
	}

	// Unset in process env and map.
	if val := config.LookupEnv("QUASARANK_API_KEY"); val != "" {
		t.Fatalf("LookupEnv(unset) = %q, want empty", val)
	}
	if val, set := config.LookupProcessEnv("QUASARANK_API_KEY"); val != "" || set {
		t.Fatalf("LookupProcessEnv(unset) = (%q, %v), want (\"\", false)", val, set)
	}
	if val, set := config.LookupDotEnv(nil, "QUASARANK_API_KEY"); val != "" || set {
		t.Fatalf("LookupDotEnv(nil) = (%q, %v), want (\"\", false)", val, set)
	}
	if val := config.LookupEnvInMap(nil, "QUASARANK_API_KEY"); val != "" {
		t.Fatalf("LookupEnvInMap(nil) = %q, want empty", val)
	}

	// Legacy LAB_API_KEY alone is ignored across all four helpers.
	t.Setenv("LAB_API_KEY", "legacy-val")
	if val := config.LookupEnv("QUASARANK_API_KEY"); val != "" {
		t.Fatalf("LookupEnv with only LAB_API_KEY = %q, want empty", val)
	}
	if val, set := config.LookupProcessEnv("QUASARANK_API_KEY"); val != "" || set {
		t.Fatalf("LookupProcessEnv with only LAB_API_KEY = (%q, %v), want (\"\", false)", val, set)
	}
	labOnlyMap := map[string]string{"LAB_API_KEY": "legacy-map-val"}
	if val, set := config.LookupDotEnv(labOnlyMap, "QUASARANK_API_KEY"); val != "" || set {
		t.Fatalf("LookupDotEnv with only LAB_API_KEY = (%q, %v), want (\"\", false)", val, set)
	}
	if val := config.LookupEnvInMap(labOnlyMap, "QUASARANK_API_KEY"); val != "" {
		t.Fatalf("LookupEnvInMap with only LAB_API_KEY = %q, want empty", val)
	}

	// Set-but-empty QUASARANK_API_KEY is distinguishable from unset in LookupProcessEnv and LookupDotEnv.
	t.Setenv("QUASARANK_API_KEY", "")
	if val := config.LookupEnv("QUASARANK_API_KEY"); val != "" {
		t.Fatalf("LookupEnv(empty) = %q, want empty", val)
	}
	if val, set := config.LookupProcessEnv("QUASARANK_API_KEY"); val != "" || !set {
		t.Fatalf("LookupProcessEnv(empty) = (%q, %v), want (\"\", true)", val, set)
	}
	emptyMap := map[string]string{"QUASARANK_API_KEY": "", "LAB_API_KEY": "legacy-map-val"}
	if val, set := config.LookupDotEnv(emptyMap, "QUASARANK_API_KEY"); val != "" || !set {
		t.Fatalf("LookupDotEnv(empty) = (%q, %v), want (\"\", true)", val, set)
	}
	if val := config.LookupEnvInMap(emptyMap, "QUASARANK_API_KEY"); val != "" {
		t.Fatalf("LookupEnvInMap(empty) = %q, want empty", val)
	}

	// Non-empty QUASARANK_API_KEY resolves cleanly.
	t.Setenv("QUASARANK_API_KEY", "pub-val")
	if val := config.LookupEnv("QUASARANK_API_KEY"); val != "pub-val" {
		t.Fatalf("LookupEnv(set) = %q, want pub-val", val)
	}
	if val, set := config.LookupProcessEnv("QUASARANK_API_KEY"); val != "pub-val" || !set {
		t.Fatalf("LookupProcessEnv(set) = (%q, %v), want (\"pub-val\", true)", val, set)
	}
	pubMap := map[string]string{"QUASARANK_API_KEY": "map-pub", "LAB_API_KEY": "legacy-map-val"}
	if val, set := config.LookupDotEnv(pubMap, "QUASARANK_API_KEY"); val != "map-pub" || !set {
		t.Fatalf("LookupDotEnv(set) = (%q, %v), want (\"map-pub\", true)", val, set)
	}
	if val := config.LookupEnvInMap(pubMap, "QUASARANK_API_KEY"); val != "map-pub" {
		t.Fatalf("LookupEnvInMap(set) = %q, want map-pub", val)
	}

	// All four lookup functions panic when called without the QUASARANK_ prefix.
	assertPanics := func(t *testing.T, label string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", label)
			}
		}()
		fn()
	}
	for _, badKey := range []string{"LAB_API_KEY", "HOME"} {
		assertPanics(t, "LookupEnv("+badKey+")", func() { _ = config.LookupEnv(badKey) })
		assertPanics(t, "LookupProcessEnv("+badKey+")", func() { _, _ = config.LookupProcessEnv(badKey) })
		assertPanics(t, "LookupDotEnv("+badKey+")", func() { _, _ = config.LookupDotEnv(pubMap, badKey) })
		assertPanics(t, "LookupEnvInMap("+badKey+")", func() { _ = config.LookupEnvInMap(pubMap, badKey) })
	}
}

func TestResolveMasterKey_PrecedenceEnvDotEnvAndFile(t *testing.T) {
	clearLabEnv(t)

	dotEnvHex := "101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f"
	procEnvHex := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	wantDotEnvKey, _ := hex.DecodeString(dotEnvHex)
	wantProcEnvKey, _ := hex.DecodeString(procEnvHex)

	dataDir := filepath.Join(t.TempDir(), "state")
	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("QUASARANK_MASTER_KEY="+dotEnvHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// .env supplies master key without touching master.key on disk.
	cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(dataDir), EnvFile: ptr(envFile)})
	if err != nil {
		t.Fatalf("config.Load with .env master key: %v", err)
	}
	key, err := config.ResolveMasterKey(cfg)
	if err != nil {
		t.Fatalf("ResolveMasterKey(.env): %v", err)
	}
	if !bytes.Equal(key, wantDotEnvKey) {
		t.Fatalf("ResolveMasterKey(.env) = %x, want %x", key, wantDotEnvKey)
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "master.key")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("master.key should not be created when .env sets QUASARANK_MASTER_KEY")
	}

	// Direct JSON marshal and SafeSummary must never leak MasterKey.
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCfg), dotEnvHex) {
		t.Fatalf("Config JSON leaked MasterKey")
	}
	rawSummary, err := json.Marshal(cfg.SafeSummary())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawSummary), dotEnvHex) {
		t.Fatalf("SafeSummary leaked MasterKey")
	}

	// Process ENV QUASARANK_MASTER_KEY beats .env QUASARANK_MASTER_KEY.
	t.Setenv("QUASARANK_MASTER_KEY", procEnvHex)
	cfg2, err := config.Load(config.FlagOverrides{DataDir: ptr(dataDir), EnvFile: ptr(envFile)})
	if err != nil {
		t.Fatalf("config.Load with process env master key: %v", err)
	}
	key2, err := config.ResolveMasterKey(cfg2)
	if err != nil {
		t.Fatalf("ResolveMasterKey(process env): %v", err)
	}
	if !bytes.Equal(key2, wantProcEnvKey) {
		t.Fatalf("ResolveMasterKey(process env) = %x, want %x", key2, wantProcEnvKey)
	}

	// Whitespace-only master key fails closed in Load and in ResolveMasterKey.
	t.Setenv("QUASARANK_MASTER_KEY", "   ")
	if _, err := config.Load(config.FlagOverrides{DataDir: ptr(dataDir), EnvFile: ptr(envFile)}); err == nil || !strings.Contains(err.Error(), "QUASARANK_MASTER_KEY") {
		t.Fatalf("Load with blank QUASARANK_MASTER_KEY = %v, want error naming QUASARANK_MASTER_KEY", err)
	}
	unsetEnv(t, "QUASARANK_MASTER_KEY")

	blankCfg := config.DefaultConfig()
	blankCfg.DataDir = dataDir
	blankCfg.MasterKey = "   "
	if _, err := config.ResolveMasterKey(blankCfg); err == nil {
		t.Fatalf("ResolveMasterKey with blank cfg.MasterKey must fail closed")
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "master.key")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("master.key must not be created when cfg.MasterKey is blank")
	}

	// Unset master key falls back to creating <DataDir>/master.key (0600).
	cfgFile, err := config.Load(config.FlagOverrides{DataDir: ptr(dataDir)})
	if err != nil {
		t.Fatalf("config.Load default master key: %v", err)
	}
	keyFile, err := config.ResolveMasterKey(cfgFile)
	if err != nil {
		t.Fatalf("ResolveMasterKey(file fallback): %v", err)
	}
	if len(keyFile) != 32 {
		t.Fatalf("len(keyFile) = %d, want 32", len(keyFile))
	}
	fi, err := os.Stat(filepath.Join(dataDir, "master.key"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("master.key stat = (%v, %v), want 0600", fi, err)
	}
}

func TestLoad_RejectsDBMaxConnsOverTen(t *testing.T) {
	clearLabEnv(t)

	cases := []struct {
		name   string
		dotenv string
	}{
		{name: "over_ten", dotenv: "QUASARANK_DB_MAX_CONNS=25\n"},
		{name: "zero", dotenv: "QUASARANK_DB_MAX_CONNS=0\n"},
		{name: "negative", dotenv: "QUASARANK_DB_MAX_CONNS=-1\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			envPath := filepath.Join(tmpDir, ".env")
			if err := os.WriteFile(envPath, []byte(tc.dotenv), 0o600); err != nil {
				t.Fatalf("write .env: %v", err)
			}

			_, err := config.Load(config.FlagOverrides{
				DataDir: ptr(tmpDir),
				EnvFile: ptr(envPath),
			})
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "db_max_conns must be between 1 and 10") {
				t.Fatalf("error %q does not contain expected message %q", err.Error(), "db_max_conns must be between 1 and 10")
			}
		})
	}

	t.Run("flag_override_over_ten", func(t *testing.T) {
		tmpDir := t.TempDir()
		_, err := config.Load(config.FlagOverrides{
			DataDir:    ptr(tmpDir),
			DBMaxConns: ptr(int32(11)),
		})
		if err == nil {
			t.Fatalf("expected validation error for flag DBMaxConns=11, got nil")
		}
		if !strings.Contains(err.Error(), "db_max_conns must be between 1 and 10") {
			t.Fatalf("error %q does not contain expected message", err.Error())
		}
	})
}

func TestLoad_ValidationAndEnvCapabilities(t *testing.T) {
	clearLabEnv(t)

	t.Run("missing_default_dotenv_uses_defaults", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "cfg"))
		cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(tmpDir)})
		if err != nil {
			t.Fatalf("expected defaults when default .env is absent, got %v", err)
		}
		if cfg.Server.Port != 7810 {
			t.Errorf("default port = %d, want 7810", cfg.Server.Port)
		}
		if cfg.Format != "text" {
			t.Errorf("default format = %q, want text", cfg.Format)
		}
		if cfg.EnvFile != filepath.Join(tmpDir, "cfg", "quasarank", ".env") {
			t.Errorf("EnvFile = %q, want %q", cfg.EnvFile, filepath.Join(tmpDir, "cfg", "quasarank", ".env"))
		}
		if cfg.EnvFileExists {
			t.Errorf("EnvFileExists = true, want false")
		}
	})

	t.Run("explicit_missing_dotenv_returns_error", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "does-not-exist.env")
		if _, err := config.Load(config.FlagOverrides{EnvFile: ptr(missingPath)}); err == nil {
			t.Fatalf("expected error for missing explicit env file path, got nil")
		}
	})

	t.Run("per_slot_env_overrides", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE", "remote_api")
		t.Setenv("QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_ENDPOINT", "http://127.0.0.1:17810/v1/ext")
		t.Setenv("QUASARANK_API_FALLBACK_POLICY", "fallback_local")
		t.Setenv("QUASARANK_API_TIMEOUT_MS", "9000")

		cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(tmpDir)})
		if err != nil {
			t.Fatalf("config.Load failed: %v", err)
		}
		slot := cfg.APISwap.Capabilities["audit.page_analyzer_ext"]
		if slot.Mode != "remote_api" {
			t.Errorf("slot mode = %q, want remote_api", slot.Mode)
		}
		if slot.Endpoint != "http://127.0.0.1:17810/v1/ext" {
			t.Errorf("slot endpoint = %q, want http://127.0.0.1:17810/v1/ext", slot.Endpoint)
		}
		if cfg.APISwap.FallbackPolicy != "fallback_local" {
			t.Errorf("FallbackPolicy = %q, want fallback_local", cfg.APISwap.FallbackPolicy)
		}
		if cfg.APISwap.TimeoutMS != 9000 {
			t.Errorf("TimeoutMS = %d, want 9000", cfg.APISwap.TimeoutMS)
		}
	})

	t.Run("rejects_invalid_fallback_policy_and_mode_and_port", func(t *testing.T) {
		tmpDir := t.TempDir()
		if _, err := config.Load(config.FlagOverrides{
			DataDir:           ptr(tmpDir),
			APIFallbackPolicy: ptr("best_effort"),
		}); err == nil {
			t.Errorf("expected error for invalid fallback_policy")
		}

		if _, err := config.Load(config.FlagOverrides{
			DataDir: ptr(tmpDir),
			Port:    ptr(70000),
		}); err == nil {
			t.Errorf("expected error for port > 65535")
		}

		envPath := filepath.Join(tmpDir, "bad-mode.env")
		if err := os.WriteFile(envPath, []byte("QUASARANK_API_CAP_DATA_JS_RENDERER_MODE=cloud_magic\n"), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}
		if _, err := config.Load(config.FlagOverrides{EnvFile: ptr(envPath)}); err == nil {
			t.Errorf("expected error for invalid capability mode")
		}
	})

	t.Run("format_normalization_and_validation", func(t *testing.T) {
		tmpDir := t.TempDir()

		t.Run("normalizes_env_case_insensitively", func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_FORMAT", "  JSON  ")
			cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(tmpDir)})
			if err != nil {
				t.Fatalf("config.Load with QUASARANK_FORMAT='  JSON  ' failed: %v", err)
			}
			if cfg.Format != "json" {
				t.Errorf("cfg.Format = %q, want json", cfg.Format)
			}
		})

		t.Run("normalizes_dotenv_case_insensitively", func(t *testing.T) {
			clearLabEnv(t)
			envPath := filepath.Join(tmpDir, "text-upper.env")
			if err := os.WriteFile(envPath, []byte("QUASARANK_FORMAT=TeXt\n"), 0o600); err != nil {
				t.Fatalf("write .env: %v", err)
			}
			cfg, err := config.Load(config.FlagOverrides{EnvFile: ptr(envPath)})
			if err != nil {
				t.Fatalf("config.Load with .env format TeXt failed: %v", err)
			}
			if cfg.Format != "text" {
				t.Errorf("cfg.Format = %q, want text", cfg.Format)
			}
		})

		t.Run("rejects_invalid_QUASARANK_FORMAT", func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_FORMAT", "bogus")
			_, err := config.Load(config.FlagOverrides{DataDir: ptr(tmpDir)})
			if err == nil {
				t.Fatalf("expected error for QUASARANK_FORMAT=bogus, got nil")
			}
			if !strings.Contains(strings.ToLower(err.Error()), "format") {
				t.Fatalf("error %q should mention format", err.Error())
			}
		})

		t.Run("rejects_dotenv_table_format", func(t *testing.T) {
			clearLabEnv(t)
			envPath := filepath.Join(tmpDir, "table-format.env")
			if err := os.WriteFile(envPath, []byte("QUASARANK_FORMAT=table\n"), 0o600); err != nil {
				t.Fatalf("write .env: %v", err)
			}
			_, err := config.Load(config.FlagOverrides{EnvFile: ptr(envPath)})
			if err == nil {
				t.Fatalf("expected error for .env format=table, got nil")
			}
			if !strings.Contains(strings.ToLower(err.Error()), "format") {
				t.Fatalf("error %q should mention format", err.Error())
			}
		})

		t.Run("rejects_invalid_flag_format", func(t *testing.T) {
			clearLabEnv(t)
			_, err := config.Load(config.FlagOverrides{
				DataDir: ptr(tmpDir),
				Format:  ptr("xml"),
			})
			if err == nil {
				t.Fatalf("expected error for flag format=xml, got nil")
			}
			if !strings.Contains(strings.ToLower(err.Error()), "format") {
				t.Fatalf("error %q should mention format", err.Error())
			}
		})
	})
}

func TestMasterKey_Creates0600AndEnvOverrides(t *testing.T) {
	clearLabEnv(t)

	dataDir := filepath.Join(t.TempDir(), "lab-state")
	key1, err := config.LoadOrCreateMasterKey(dataDir)
	if err != nil {
		t.Fatalf("first LoadOrCreateMasterKey failed: %v", err)
	}
	if len(key1) != 32 {
		t.Fatalf("len(key1) = %d, want 32", len(key1))
	}

	keyPath := filepath.Join(dataDir, "master.key")
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat master.key: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("master.key perm = %#o, want 0600", perm)
	}

	key2, err := config.LoadOrCreateMasterKey(dataDir)
	if err != nil {
		t.Fatalf("second LoadOrCreateMasterKey failed: %v", err)
	}
	if !bytes.Equal(key1, key2) {
		t.Fatalf("second LoadOrCreateMasterKey returned a different key")
	}

	envHex := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	wantEnvKey, err := hex.DecodeString(envHex)
	if err != nil {
		t.Fatalf("decode test hex: %v", err)
	}
	t.Setenv("QUASARANK_MASTER_KEY", envHex)

	key3, err := config.LoadOrCreateMasterKey(dataDir)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey with hex QUASARANK_MASTER_KEY failed: %v", err)
	}
	if !bytes.Equal(key3, wantEnvKey) {
		t.Fatalf("env override key mismatch: got %x, want %x", key3, wantEnvKey)
	}

	envB64 := base64.StdEncoding.EncodeToString(wantEnvKey)
	t.Setenv("QUASARANK_MASTER_KEY", envB64)
	key4, err := config.LoadOrCreateMasterKey(dataDir)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey with base64 QUASARANK_MASTER_KEY failed: %v", err)
	}
	if !bytes.Equal(key4, wantEnvKey) {
		t.Fatalf("base64 env override key mismatch")
	}

	t.Setenv("QUASARANK_MASTER_KEY", "not-a-valid-key")
	if _, err := config.LoadOrCreateMasterKey(dataDir); err == nil {
		t.Fatalf("expected error for malformed QUASARANK_MASTER_KEY, got nil")
	}
}

func TestSecretCrypto_AESGCMRoundTripAndTamperReject(t *testing.T) {
	key, err := hex.DecodeString("0f1e2d3c4b5a69788796a5b4c3d2e1f000112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}

	const plaintext = "sk-" + "secret-value"

	enc1, err := config.EncryptSecret(key, plaintext)
	if err != nil {
		t.Fatalf("EncryptSecret #1 failed: %v", err)
	}
	if !strings.HasPrefix(enc1, "enc:v1:") {
		t.Fatalf("encoded secret %q missing prefix %q", enc1, "enc:v1:")
	}

	enc2, err := config.EncryptSecret(key, plaintext)
	if err != nil {
		t.Fatalf("EncryptSecret #2 failed: %v", err)
	}
	if enc1 == enc2 {
		t.Fatalf("two encryptions of same plaintext produced identical output; expected fresh random nonce")
	}

	got, err := config.DecryptSecret(key, enc1)
	if err != nil {
		t.Fatalf("DecryptSecret failed: %v", err)
	}
	if got != plaintext {
		t.Fatalf("DecryptSecret = %q, want %q", got, plaintext)
	}

	// Flip one byte in the ciphertext payload and verify authentication failure.
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(enc1, "enc:v1:"))
	if err != nil {
		t.Fatalf("decode enc1 base64: %v", err)
	}
	raw[len(raw)-1] ^= 0x01
	tampered := "enc:v1:" + base64.StdEncoding.EncodeToString(raw)

	if _, err := config.DecryptSecret(key, tampered); err == nil {
		t.Fatalf("expected DecryptSecret to reject tampered ciphertext, got nil error")
	}

	if _, err := config.EncryptSecret([]byte("too-short"), plaintext); err == nil {
		t.Fatalf("expected EncryptSecret to reject short key")
	}
	if _, err := config.DecryptSecret(key, "plain-not-prefixed"); err == nil {
		t.Fatalf("expected DecryptSecret to reject missing enc:v1: prefix")
	}
}

func TestRedactingHandler_NeverLogsSecrets(t *testing.T) {
	var buf bytes.Buffer
	base := slog.NewJSONHandler(&buf, nil)
	logger := slog.New(config.NewRedactingHandler(base))

	secrets := map[string]string{
		"api_key":       "sk-" + "live-secret-999",
		"database_url":  "postgres://lab_user:superSecretPass123@127.0.0.1:5432/quasarank_test?sslmode=disable",
		"token":         "tok-bootstrap-xyz",
		"password":      "hunter2-password",
		"authorization": "Bearer eyJ-secret-jwt",
		"master_key":    "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		"refresh_token": "1//0g-google-refresh-secret",
	}

	logger.Info("config loaded",
		slog.String("host", "127.0.0.1"),
		slog.String("api_key", secrets["api_key"]),
		slog.String("database_url", secrets["database_url"]),
		slog.String("token", secrets["token"]),
		slog.String("password", secrets["password"]),
		slog.String("authorization", secrets["authorization"]),
		slog.String("master_key", secrets["master_key"]),
		slog.Group("oauth",
			slog.String("provider", "google"),
			slog.String("refresh_token", secrets["refresh_token"]),
		),
	)

	logged := buf.String()
	for field, secretVal := range secrets {
		if strings.Contains(logged, secretVal) {
			t.Errorf("log output leaked secret for %s: %s", field, logged)
		}
	}

	var parsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal logged JSON: %v (raw=%s)", err, logged)
	}

	if parsed["host"] != "127.0.0.1" {
		t.Errorf("non-secret host attr = %v, want 127.0.0.1", parsed["host"])
	}
	for _, key := range []string{"api_key", "database_url", "token", "password", "authorization", "master_key"} {
		if parsed[key] != "[REDACTED]" {
			t.Errorf("logged attr %q = %v, want [REDACTED]", key, parsed[key])
		}
	}
	oauthGroup, ok := parsed["oauth"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested oauth group map, got %T", parsed["oauth"])
	}
	if oauthGroup["provider"] != "google" {
		t.Errorf("oauth.provider = %v, want google", oauthGroup["provider"])
	}
	if oauthGroup["refresh_token"] != "[REDACTED]" {
		t.Errorf("oauth.refresh_token = %v, want [REDACTED]", oauthGroup["refresh_token"])
	}

	// Verify WithAttrs also scrubs secrets.
	buf.Reset()
	logger.With(slog.String("client_secret", "with-attr-secret-val")).Info("with check")
	if strings.Contains(buf.String(), "with-attr-secret-val") {
		t.Errorf("WithAttrs leaked secret: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "[REDACTED]") {
		t.Errorf("WithAttrs did not redact secret: %s", buf.String())
	}

	// Verify SafeSummary emits XDG fields (not config_path) and redacts secrets.
	cfg := config.DefaultConfig()
	cfg.DatabaseURL = "postgres://lab_user:verySecretDBPass@127.0.0.1:5432/quasarank_test?sslmode=disable"
	cfg.APISwap.APIKey = "sk-" + "swap-secret-key"

	summary := cfg.SafeSummary()
	if _, hasLegacy := summary["config_path"]; hasLegacy {
		t.Errorf("SafeSummary must not emit removed config_path key")
	}
	for _, wantKey := range []string{"config_dir", "env_file", "env_file_exists", "data_dir", "cache_dir"} {
		if _, ok := summary[wantKey]; !ok {
			t.Errorf("SafeSummary missing expected XDG key %q", wantKey)
		}
	}
	summaryBytes, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal SafeSummary: %v", err)
	}
	summaryJSON := string(summaryBytes)
	if strings.Contains(summaryJSON, "verySecretDBPass") {
		t.Errorf("SafeSummary leaked DatabaseURL password: %s", summaryJSON)
	}
	if strings.Contains(summaryJSON, "sk-"+"swap-secret-key") {
		t.Errorf("SafeSummary leaked APISwap.APIKey: %s", summaryJSON)
	}
	if gotDSN, _ := summary["database_url"].(string); !strings.Contains(gotDSN, "127.0.0.1:5432/quasarank_test") {
		t.Errorf("SafeSummary database_url = %q, expected redacted DSN preserving host/db", gotDSN)
	}
	apiSwap, ok := summary["api_swap"].(map[string]any)
	if !ok {
		t.Fatalf("SafeSummary api_swap has unexpected type %T", summary["api_swap"])
	}
	if apiSwap["api_key_set"] != true {
		t.Errorf("SafeSummary api_swap.api_key_set = %v, want true", apiSwap["api_key_set"])
	}

	// Verify malformed query string in URL fails closed to [REDACTED].
	cfg.APISwap.BaseURL = "https://api.example.invalid/v1?api_key=sk-" + "malformed-secret&bad=%ZZ"
	malformedSummary := cfg.SafeSummary()
	malformedBytes, err := json.Marshal(malformedSummary)
	if err != nil {
		t.Fatalf("marshal malformed SafeSummary: %v", err)
	}
	if strings.Contains(string(malformedBytes), "sk-"+"malformed-secret") {
		t.Errorf("SafeSummary leaked secret from malformed query: %s", string(malformedBytes))
	}
	malformedSwap, _ := malformedSummary["api_swap"].(map[string]any)
	if gotBase, _ := malformedSwap["base_url"].(string); gotBase != "https://api.example.invalid/v1?[REDACTED]" {
		t.Errorf("SafeSummary malformed base_url = %q, want %q", gotBase, "https://api.example.invalid/v1?[REDACTED]")
	}

	// Verify empty slog.Attr{} inside a sensitive group is preserved as empty.
	buf.Reset()
	logger.WithGroup("credentials").Info("empty attr check", slog.Attr{}, slog.String("field", "secret-val"))
	if strings.Contains(buf.String(), "secret-val") {
		t.Errorf("sensitive group leaked secret: %s", buf.String())
	}
	var groupParsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &groupParsed); err != nil {
		t.Fatalf("unmarshal sensitive group JSON: %v (raw=%s)", err, buf.String())
	}
	credGroup, ok := groupParsed["credentials"].(map[string]any)
	if !ok {
		t.Fatalf("expected credentials group map, got %T (raw=%s)", groupParsed["credentials"], buf.String())
	}
	if _, hasEmptyKey := credGroup[""]; hasEmptyKey {
		t.Errorf("empty slog.Attr{} was materialized as empty key in credentials group: %s", buf.String())
	}
	if credGroup["field"] != "[REDACTED]" {
		t.Errorf("credentials.field = %v, want [REDACTED]", credGroup["field"])
	}
}

func TestLoad_ExternalAndBudgetDotEnvAndSafeSummaryRedaction(t *testing.T) {
	clearLabEnv(t)

	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, ".env")
	dotEnvContent := strings.Join([]string{
		"QUASARANK_DATAFORSEO_LOGIN=dfs-login-secret",
		"QUASARANK_DATAFORSEO_PASSWORD=dfs-password-secret",
		"QUASARANK_OPENROUTER_API_KEY=or-api-key-secret",
		"QUASARANK_OPENROUTER_BASE_URL=https://openrouter.example/api/v1",
		"QUASARANK_OPENROUTER_MODEL=anthropic/claude-sonnet",
		"QUASARANK_CONTEXT_API_KEY=ctx-api-key-secret",
		"QUASARANK_GOOGLE_OAUTH_CLIENT_ID=google-client-id-public",
		"QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET=google-client-secret-val",
		"QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT=3.5",
		"QUASARANK_BUDGET_DAILY_USD_LIMIT=18.25",
		"",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(dotEnvContent), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	cfg, err := config.Load(config.FlagOverrides{
		DataDir: ptr(tmpDir),
		EnvFile: ptr(envPath),
	})
	if err != nil {
		t.Fatalf("config.Load with external & budget keys failed: %v", err)
	}

	if cfg.External.DataForSEO.Login != "dfs-login-secret" {
		t.Errorf("DataForSEO.Login = %q, want dfs-login-secret", cfg.External.DataForSEO.Login)
	}
	if cfg.External.OpenRouter.BaseURL != "https://openrouter.example/api/v1" {
		t.Errorf("OpenRouter.BaseURL = %q, want https://openrouter.example/api/v1", cfg.External.OpenRouter.BaseURL)
	}
	if cfg.Budget.SingleCallUSDLimit != 3.5 {
		t.Errorf("Budget.SingleCallUSDLimit = %v, want 3.5", cfg.Budget.SingleCallUSDLimit)
	}
	if cfg.Budget.DailyUSDLimit != 18.25 {
		t.Errorf("Budget.DailyUSDLimit = %v, want 18.25", cfg.Budget.DailyUSDLimit)
	}

	// Verify defaults when external/budget are omitted.
	defCfg := config.DefaultConfig()
	if defCfg.External.OpenRouter.BaseURL != "https://openrouter.ai/api/v1" {
		t.Errorf("default OpenRouter.BaseURL = %q, want https://openrouter.ai/api/v1", defCfg.External.OpenRouter.BaseURL)
	}
	if defCfg.Budget.SingleCallUSDLimit != 2.0 {
		t.Errorf("default SingleCallUSDLimit = %v, want 2.0", defCfg.Budget.SingleCallUSDLimit)
	}
	if defCfg.Budget.DailyUSDLimit != 10.0 {
		t.Errorf("default DailyUSDLimit = %v, want 10.0", defCfg.Budget.DailyUSDLimit)
	}

	// Verify SafeSummary redacts every secret value in external.*.
	summaryBytes, err := json.Marshal(cfg.SafeSummary())
	if err != nil {
		t.Fatalf("marshal SafeSummary: %v", err)
	}
	summaryJSON := string(summaryBytes)
	for _, secret := range []string{
		"dfs-login-secret",
		"dfs-password-secret",
		"or-api-key-secret",
		"ctx-api-key-secret",
		"google-client-secret-val",
	} {
		if strings.Contains(summaryJSON, secret) {
			t.Errorf("SafeSummary leaked secret %q: %s", secret, summaryJSON)
		}
	}
}

func TestDefaultCapabilities_ReturnsIsolatedCopy(t *testing.T) {
	caps := config.DefaultCapabilities()
	if len(caps) != 6 {
		t.Fatalf("len(DefaultCapabilities()) = %d, want 6", len(caps))
	}
	if caps["data.js_renderer"].Mode != config.ModeLocal {
		t.Errorf("data.js_renderer default mode = %q, want %q", caps["data.js_renderer"].Mode, config.ModeLocal)
	}
	caps["data.js_renderer"] = config.CapabilitySlotConfig{Mode: config.ModeRemoteAPI}
	if got := config.DefaultCapabilities()["data.js_renderer"].Mode; got != config.ModeLocal {
		t.Errorf("DefaultCapabilities returned aliased map; got %q, want %q", got, config.ModeLocal)
	}
}

func testEd25519JWK(t *testing.T, seedByte, xSeedByte byte) (string, ed25519.PublicKey) {
	t.Helper()
	seed := bytes.Repeat([]byte{seedByte}, ed25519.SeedSize)
	xSeed := bytes.Repeat([]byte{xSeedByte}, ed25519.SeedSize)
	pub := ed25519.NewKeyFromSeed(xSeed).Public().(ed25519.PublicKey)
	raw, err := json.Marshal(map[string]string{
		"kty": "OKP",
		"crv": "Ed25519",
		"x":   base64.RawURLEncoding.EncodeToString(pub),
		"d":   base64.RawURLEncoding.EncodeToString(seed),
	})
	if err != nil {
		t.Fatalf("marshal test JWK: %v", err)
	}
	return string(raw), pub
}

func TestEncryptDecryptSecretWithAAD_DomainSeparation(t *testing.T) {
	key, err := hex.DecodeString("0f1e2d3c4b5a69788796a5b4c3d2e1f000112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	if config.CrawlerAccessAAD != "quasarank:crawler_access:v1" {
		t.Fatalf("CrawlerAccessAAD = %q, want quasarank:crawler_access:v1", config.CrawlerAccessAAD)
	}
	crawlerAAD := []byte(config.CrawlerAccessAAD)

	ctAAD, err := config.EncryptSecretWithAAD(key, "secret", crawlerAAD)
	if err != nil {
		t.Fatalf("EncryptSecretWithAAD failed: %v", err)
	}
	if !strings.HasPrefix(ctAAD, "enc:v1:") {
		t.Fatalf("AAD ciphertext missing enc:v1: prefix")
	}
	got, err := config.DecryptSecretWithAAD(key, ctAAD, crawlerAAD)
	if err != nil || got != "secret" {
		t.Fatalf("DecryptSecretWithAAD(crawler AAD) = (%q, %v), want (secret, nil)", got, err)
	}

	// Legacy nil-AAD ciphertext from EncryptSecret stays readable with an explicit nil AAD.
	ctNil, err := config.EncryptSecret(key, "s")
	if err != nil {
		t.Fatalf("EncryptSecret failed: %v", err)
	}
	if got, err := config.DecryptSecretWithAAD(key, ctNil, nil); err != nil || got != "s" {
		t.Fatalf("DecryptSecretWithAAD(nil AAD) = (%q, %v), want (s, nil)", got, err)
	}
	if got, err := config.DecryptSecret(key, ctNil); err != nil || got != "s" {
		t.Fatalf("DecryptSecret(legacy) = (%q, %v), want (s, nil)", got, err)
	}

	// Cross-domain transplant fails AES-GCM tag authentication in both directions.
	if _, err := config.DecryptSecretWithAAD(key, ctNil, crawlerAAD); err == nil {
		t.Fatalf("expected nil-AAD ciphertext to fail authentication under CrawlerAccessAAD")
	}
	if _, err := config.DecryptSecret(key, ctAAD); err == nil {
		t.Fatalf("expected CrawlerAccessAAD ciphertext to fail authentication under nil AAD")
	}
	if _, err := config.DecryptSecretWithAAD(key, ctAAD, []byte("quasarank:other:v1")); err == nil {
		t.Fatalf("expected CrawlerAccessAAD ciphertext to fail authentication under a different AAD")
	}
}

func TestValidateEd25519PrivateJWK_AndNormalizeHTTPSOrigin(t *testing.T) {
	valid, pub := testEd25519JWK(t, 0x11, 0x11)
	gotPub, priv, err := config.ValidateEd25519PrivateJWK(valid)
	if err != nil {
		t.Fatalf("ValidateEd25519PrivateJWK(valid) failed: %v", err)
	}
	if gotPub != base64.RawURLEncoding.EncodeToString(pub) {
		t.Errorf("pubBase64URL = %q, want %q", gotPub, base64.RawURLEncoding.EncodeToString(pub))
	}
	if !priv.Public().(ed25519.PublicKey).Equal(pub) {
		t.Errorf("derived private key does not match public key")
	}
	msg := []byte("signature base")
	if !ed25519.Verify(pub, msg, ed25519.Sign(priv, msg)) {
		t.Errorf("derived private key signature failed verification")
	}
	// RFC 7517 section 4: unrecognized members (kid, alg, use) are ignored.
	withKid := strings.TrimSuffix(valid, "}") + `,"kid":"k1","alg":"EdDSA"}`
	if _, _, err := config.ValidateEd25519PrivateJWK(withKid); err != nil {
		t.Errorf("ValidateEd25519PrivateJWK(with kid/alg) failed: %v", err)
	}

	mismatched, _ := testEd25519JWK(t, 0x11, 0x22)
	canarySeed := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("LEAK_CANARY_SEED"), 2))
	invalid := map[string]string{
		"empty":            "",
		"not_json":         "LEAK_CANARY_SEED",
		"missing_x":        `{"kty":"OKP","d":"LEAK_CANARY_SEED"}`,
		"wrong_kty":        `{"kty":"EC","crv":"Ed25519","x":"AAAA","d":"LEAK_CANARY_SEED"}`,
		"wrong_crv":        `{"kty":"OKP","crv":"X25519","x":"AAAA","d":"LEAK_CANARY_SEED"}`,
		"bad_base64_d":     `{"kty":"OKP","crv":"Ed25519","x":"` + gotPub + `","d":"LEAK_CANARY_SEED!!"}`,
		"canary_seed_32b":  `{"kty":"OKP","crv":"Ed25519","x":"` + gotPub + `","d":"` + canarySeed + `"}`,
		"mismatched_x_d":   mismatched,
		"trailing_data":    valid + `{"d":"LEAK_CANARY_SEED"}`,
		"non_string_field": `{"kty":"OKP","crv":"Ed25519","x":1,"d":"LEAK_CANARY_SEED"}`,
	}
	for name, raw := range invalid {
		t.Run("jwk_"+name, func(t *testing.T) {
			_, priv, err := config.ValidateEd25519PrivateJWK(raw)
			if err == nil {
				t.Fatalf("expected error for %s", name)
			}
			if priv != nil {
				t.Errorf("expected nil private key on error")
			}
			msg := err.Error()
			if strings.Contains(msg, "LEAK_CANARY_SEED") || strings.Contains(msg, canarySeed) || strings.Contains(msg, gotPub) {
				t.Fatalf("JWK validation error echoed key material: %q", msg)
			}
		})
	}

	okOrigins := map[string]string{
		"":                              "",
		"https://bot.example.com":       "https://bot.example.com",
		"https://bot.example.com/":      "https://bot.example.com",
		"https://Bot.Example.com:8443":  "https://bot.example.com:8443",
		"  https://bot.example.com/  ":  "https://bot.example.com",
		"https://xn--bcher-kva.example": "https://xn--bcher-kva.example",
	}
	for in, want := range okOrigins {
		got, err := config.NormalizeHTTPSOrigin(in)
		if err != nil || got != want {
			t.Errorf("NormalizeHTTPSOrigin(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	for _, in := range []string{
		"http://bot.example.com",
		"https://bot.example.com/path?a=1",
		"https://bot.example.com/path",
		"https://bot.example.com?",
		"https://bot.example.com#frag",
		"https://user:LEAK_CANARY_SEED@bot.example.com",
		"https://",
		"https://:8443",
		"https://bot.example.com:",
		"https://bot.example.com:0",
		"https://bot.example.com:70000",
		"bot.example.com",
		"ftp://bot.example.com",
		"https://bücher.example",
		"https://b%C3%BCcher.example",
		"https://テスト.example:8443",
	} {
		got, err := config.NormalizeHTTPSOrigin(in)
		if err == nil {
			t.Errorf("NormalizeHTTPSOrigin(%q) = %q, want error", in, got)
			continue
		}
		if !errors.Is(err, config.ErrInvalidHTTPSOrigin) {
			t.Errorf("NormalizeHTTPSOrigin(%q) error = %v, want static ErrInvalidHTTPSOrigin", in, err)
		}
		if strings.Contains(err.Error(), "LEAK_CANARY_SEED") {
			t.Errorf("NormalizeHTTPSOrigin error echoed userinfo: %q", err.Error())
		}
	}
}

func TestConfig_FourCrawlerAndPageSpeedKeys_AndRedaction(t *testing.T) {
	clearLabEnv(t)
	rawJWK, _ := testEd25519JWK(t, 0x33, 0x33)
	rawSeed := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x33}, ed25519.SeedSize))

	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, ".env")
	dotEnvContent := strings.Join([]string{
		"QUASARANK_WEB_BOT_AUTH_JWK='dotenv-jwk-secret'",
		"QUASARANK_WEB_BOT_AUTH_ORIGIN=https://dotenv-bot.example.com/",
		"QUASARANK_LIGHTHOUSE_CHROME_PATH=/usr/bin/dotenv-chrome",
		"QUASARANK_PAGESPEED_API_KEY=dotenv-psi-secret",
		"",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(dotEnvContent), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	flags := config.FlagOverrides{DataDir: ptr(tmpDir), EnvFile: ptr(envPath)}

	// .env tier (a malformed JWK never fails Load; the signer validates it later).
	cfg, err := config.Load(flags)
	if err != nil {
		t.Fatalf("config.Load(dotenv) failed: %v", err)
	}
	if cfg.Crawler.WebBotAuthJWK != "dotenv-jwk-secret" {
		t.Errorf("Crawler.WebBotAuthJWK mismatch from .env")
	}
	if cfg.Crawler.SignatureAgentOrigin != "https://dotenv-bot.example.com" {
		t.Errorf("Crawler.SignatureAgentOrigin = %q, want normalized https://dotenv-bot.example.com", cfg.Crawler.SignatureAgentOrigin)
	}
	if cfg.Crawler.LighthouseChromePath != "/usr/bin/dotenv-chrome" {
		t.Errorf("Crawler.LighthouseChromePath = %q, want /usr/bin/dotenv-chrome", cfg.Crawler.LighthouseChromePath)
	}
	if cfg.External.PageSpeed.APIKey != "dotenv-psi-secret" {
		t.Errorf("External.PageSpeed.APIKey mismatch from .env")
	}

	// QUASARANK_* process env tier overrides .env QUASARANK_*.
	t.Setenv("QUASARANK_WEB_BOT_AUTH_JWK", rawJWK)
	t.Setenv("QUASARANK_WEB_BOT_AUTH_ORIGIN", "https://env-bot.example.com")
	t.Setenv("QUASARANK_PAGESPEED_API_KEY", "AIza"+"EnvPageSpeedSecret")
	chromePath := filepath.Join(t.TempDir(), "env-chrome")
	t.Setenv("QUASARANK_LIGHTHOUSE_CHROME_PATH", chromePath)

	cfg, err = config.Load(flags)
	if err != nil {
		t.Fatalf("config.Load(env) failed: %v", err)
	}
	if cfg.Crawler.WebBotAuthJWK != rawJWK {
		t.Errorf("Crawler.WebBotAuthJWK not overridden by QUASARANK_WEB_BOT_AUTH_JWK")
	}
	if cfg.Crawler.SignatureAgentOrigin != "https://env-bot.example.com" {
		t.Errorf("Crawler.SignatureAgentOrigin = %q, want https://env-bot.example.com", cfg.Crawler.SignatureAgentOrigin)
	}
	if cfg.Crawler.LighthouseChromePath != chromePath {
		t.Errorf("Crawler.LighthouseChromePath = %q, want %q", cfg.Crawler.LighthouseChromePath, chromePath)
	}
	if cfg.External.PageSpeed.APIKey != "AIza"+"EnvPageSpeedSecret" {
		t.Errorf("External.PageSpeed.APIKey not overridden by QUASARANK_PAGESPEED_API_KEY")
	}

	// Malformed env JWK never fails startup config resolution.
	t.Setenv("QUASARANK_WEB_BOT_AUTH_JWK", `{"kty":"OKP","d":"LEAK_CANARY_SEED"}`)
	if _, err := config.Load(flags); err != nil {
		t.Fatalf("config.Load with malformed QUASARANK_WEB_BOT_AUTH_JWK must not fail: %v", err)
	}
	t.Setenv("QUASARANK_WEB_BOT_AUTH_JWK", rawJWK)

	// Non-HTTPS origin is rejected by Config.Validate.
	t.Setenv("QUASARANK_WEB_BOT_AUTH_ORIGIN", "http://bot.example.com")
	if _, err := config.Load(flags); err == nil {
		t.Fatalf("config.Load with http:// QUASARANK_WEB_BOT_AUTH_ORIGIN must fail")
	}
	t.Setenv("QUASARANK_WEB_BOT_AUTH_ORIGIN", "https://env-bot.example.com")

	// slog redaction for both secret attribute names.
	var buf bytes.Buffer
	logger := slog.New(config.NewRedactingHandler(slog.NewJSONHandler(&buf, nil)))
	logger.Info("crawler secrets",
		slog.String("web_bot_auth_jwk", rawJWK),
		slog.String("pagespeed_api_key", "AIza"+"SyLogLeakCanary"),
		slog.String("signature_agent_origin", "https://env-bot.example.com"),
	)
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if entry["web_bot_auth_jwk"] != config.RedactedValue {
		t.Errorf("web_bot_auth_jwk = %v, want [REDACTED]", entry["web_bot_auth_jwk"])
	}
	if entry["pagespeed_api_key"] != config.RedactedValue {
		t.Errorf("pagespeed_api_key = %v, want [REDACTED]", entry["pagespeed_api_key"])
	}
	if entry["signature_agent_origin"] != "https://env-bot.example.com" {
		t.Errorf("signature_agent_origin = %v, want unredacted origin", entry["signature_agent_origin"])
	}
	if strings.Contains(buf.String(), rawSeed) || strings.Contains(buf.String(), "AIza"+"SyLogLeakCanary") {
		t.Fatalf("slog output leaked crawler/pagespeed secret: %s", buf.String())
	}

	// SafeSummary exposes *_set booleans only.
	summary := cfg.SafeSummary()
	summaryBytes, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal SafeSummary: %v", err)
	}
	if strings.Contains(string(summaryBytes), "AIza"+"EnvPageSpeedSecret") || strings.Contains(string(summaryBytes), rawSeed) {
		t.Fatalf("SafeSummary leaked crawler/pagespeed secret: %s", summaryBytes)
	}
	external, _ := summary["external"].(map[string]any)
	pagespeed, _ := external["pagespeed"].(map[string]any)
	if pagespeed["api_key_set"] != true {
		t.Errorf("SafeSummary external.pagespeed.api_key_set = %v, want true", pagespeed["api_key_set"])
	}
	crawler, _ := summary["crawler"].(map[string]any)
	if crawler["web_bot_auth_jwk_set"] != true {
		t.Errorf("SafeSummary crawler.web_bot_auth_jwk_set = %v, want true", crawler["web_bot_auth_jwk_set"])
	}
	if crawler["signature_agent_origin"] != "https://env-bot.example.com" {
		t.Errorf("SafeSummary crawler.signature_agent_origin = %v", crawler["signature_agent_origin"])
	}
	if crawler["lighthouse_chrome_path"] != chromePath {
		t.Errorf("SafeSummary crawler.lighthouse_chrome_path = %v", crawler["lighthouse_chrome_path"])
	}

	// json:"-" keeps secrets out of any direct Config marshal.
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal Config: %v", err)
	}
	if strings.Contains(string(cfgJSON), "AIza"+"EnvPageSpeedSecret") || strings.Contains(string(cfgJSON), rawSeed) {
		t.Fatalf("Config JSON leaked crawler/pagespeed secret: %s", cfgJSON)
	}

	// Defaults are empty and never hardcode a vendor origin.
	def := config.DefaultConfig()
	if def.Crawler != (config.CrawlerConfig{}) || def.External.PageSpeed != (config.PageSpeedConfig{}) {
		t.Errorf("default crawler/pagespeed config must be empty, got %+v / %+v", def.Crawler, def.External.PageSpeed)
	}
}

func TestConfig_MCPBearerToken_BindingValidationAndRedaction(t *testing.T) {
	clearLabEnv(t)
	if config.MinMCPBearerTokenLen != 32 || config.MaxMCPBearerTokenLen != 512 {
		t.Fatalf("MCP bearer token bounds = %d..%d, want 32..512", config.MinMCPBearerTokenLen, config.MaxMCPBearerTokenLen)
	}
	const wantMsg = "mcp.bearer_token must be 32-512 characters from [A-Za-z0-9._~+/=-]"
	if got := config.ErrInvalidMCPBearerToken.Error(); got != wantMsg {
		t.Fatalf("ErrInvalidMCPBearerToken = %q, want %q", got, wantMsg)
	}

	const canary = "SHORT_TOKEN_CANARY"
	for name, tc := range map[string]struct {
		token string
		valid bool
	}{
		"unset":           {"", true},
		"min_32":          {strings.Repeat("a", 32), true},
		"max_512":         {strings.Repeat("Z", 512), true},
		"token68_charset": {"AZaz09._~+/-" + strings.Repeat("x", 18) + "==", true},
		"short_31":        {canary + strings.Repeat("0", 13), false},
		"long_513":        {canary + strings.Repeat("0", 513-len(canary)), false},
		"space":           {canary + " " + strings.Repeat("0", 32), false},
		"colon":           {canary + ":" + strings.Repeat("0", 32), false},
		"non_ascii":       {canary + "é" + strings.Repeat("0", 32), false},
		"nul":             {canary + "\x00" + strings.Repeat("0", 32), false},
	} {
		err := config.ValidateMCPBearerToken(tc.token)
		if tc.valid && err != nil {
			t.Errorf("ValidateMCPBearerToken(%s) = %v, want nil", name, err)
		}
		if !tc.valid {
			if !errors.Is(err, config.ErrInvalidMCPBearerToken) {
				t.Errorf("ValidateMCPBearerToken(%s) = %v, want ErrInvalidMCPBearerToken", name, err)
			} else if strings.Contains(err.Error(), canary) {
				t.Errorf("ValidateMCPBearerToken(%s) error echoed the token: %q", name, err.Error())
			}
		}
	}

	dotEnvToken := hex.EncodeToString(bytes.Repeat([]byte{0x1a}, 32))
	envToken := hex.EncodeToString(bytes.Repeat([]byte{0x2b}, 32))

	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, ".env")
	writeDotEnv := func(t *testing.T, token string) {
		t.Helper()
		content := "QUASARANK_MCP_BEARER_TOKEN='" + token + "'\n"
		if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}
	}
	writeDotEnv(t, dotEnvToken)
	flags := config.FlagOverrides{DataDir: ptr(tmpDir), EnvFile: ptr(envPath)}

	// Default tier: unset.
	if def := config.DefaultConfig(); def.MCP != (config.MCPConfig{}) {
		t.Errorf("default MCP config must be empty")
	}

	// .env tier.
	cfg, err := config.Load(flags)
	if err != nil {
		t.Fatalf("config.Load(dotenv) failed: %v", err)
	}
	if cfg.MCP.BearerToken != dotEnvToken {
		t.Errorf("MCP.BearerToken not bound from .env")
	}

	// QUASARANK_MCP_BEARER_TOKEN overrides .env and is trimmed.
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", "  "+envToken+"\n")
	cfg, err = config.Load(flags)
	if err != nil {
		t.Fatalf("config.Load(env) failed: %v", err)
	}
	if cfg.MCP.BearerToken != envToken {
		t.Errorf("MCP.BearerToken not overridden (trimmed) by QUASARANK_MCP_BEARER_TOKEN")
	}

	// Invalid env and .env values fail closed without echoing the token.
	assertRejected := func(t *testing.T, label string) {
		t.Helper()
		_, err := config.Load(flags)
		if !errors.Is(err, config.ErrInvalidMCPBearerToken) {
			t.Fatalf("config.Load(%s) err = %v, want ErrInvalidMCPBearerToken", label, err)
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("config.Load(%s) error echoed the token: %q", label, err.Error())
		}
	}
	for label, bad := range map[string]string{
		"env_short_31": canary + strings.Repeat("0", 13),
		"env_space":    canary + " " + strings.Repeat("0", 32),
	} {
		t.Setenv("QUASARANK_MCP_BEARER_TOKEN", bad)
		assertRejected(t, label)
	}
	// A set-but-blank variable must never silently disable MCP authentication.
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", "   ")
	assertRejected(t, "env_blank")
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", "")
	writeDotEnv(t, "   ")
	assertRejected(t, "dotenv_blank")
	writeDotEnv(t, canary+strings.Repeat("0", 13))
	assertRejected(t, "dotenv_short_31")
	writeDotEnv(t, dotEnvToken)
	t.Setenv("QUASARANK_MCP_BEARER_TOKEN", envToken)
	cfg, err = config.Load(flags)
	if err != nil {
		t.Fatalf("config.Load(env restored) failed: %v", err)
	}

	// SafeSummary exposes only the *_set boolean.
	summary := cfg.SafeSummary()
	if got, want := summary["mcp"], (map[string]any{"bearer_token_set": true}); !reflect.DeepEqual(got, want) {
		t.Errorf("SafeSummary()[mcp] = %#v, want %#v", got, want)
	}
	for label, v := range map[string]any{"SafeSummary": summary, "Config": cfg} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %s: %v", label, err)
		}
		if strings.Contains(string(raw), envToken) || strings.Contains(string(raw), dotEnvToken) {
			t.Fatalf("%s JSON leaked the MCP bearer token", label)
		}
	}

	// slog redaction of bearer_token attributes.
	var buf bytes.Buffer
	logger := slog.New(config.NewRedactingHandler(slog.NewJSONHandler(&buf, nil)))
	logger.Info("mcp auth", slog.String("bearer_token", envToken))
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if entry["bearer_token"] != config.RedactedValue {
		t.Errorf("bearer_token = %v, want [REDACTED]", entry["bearer_token"])
	}
	if strings.Contains(buf.String(), envToken) {
		t.Fatalf("slog output leaked the MCP bearer token")
	}
}

func TestLoad_IgnoresAllLegacyLabVariables(t *testing.T) {
	clearLabEnv(t)

	root := t.TempDir()
	xdgCfg := filepath.Join(root, "xdg-cfg")
	xdgData := filepath.Join(root, "xdg-data")
	xdgCache := filepath.Join(root, "xdg-cache")
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CACHE_HOME", xdgCache)

	legacyVars := map[string]string{
		"LAB_DATABASE_URL":           "postgres://u:p@127.0.0.1:7813/legacy",
		"LAB_DB_PROVIDER":            "postgres",
		"LAB_SQLITE_PATH":            "~/legacy.db",
		"LAB_PORT":                   "9999",
		"LAB_API_KEY":                "legacy",
		"LAB_OPENROUTER_API_KEY":     "legacy",
		"LAB_MCP_BEARER_TOKEN":       "short",
		"LAB_MASTER_KEY":             "   ",
		"LAB_OUTBOUND_EGRESS_MODE":   "bogus",
		"LAB_ENV_FILE":               "/nonexistent/legacy.env",
		"LAB_DATA_DIR":               "/nonexistent/legacy-data",
		"LAB_CACHE_DIR":              "/nonexistent/legacy-cache",
		"LAB_PAGESPEED_ENDPOINT":     "ftp://bad.example/legacy",
		"LAB_DATAFORSEO_BASE_URL":    "ftp://bad.example/legacy",
		"LAB_BUDGET_DAILY_USD_LIMIT": "not-a-number",
	}

	var dotEnvLines []string
	for k, v := range legacyVars {
		t.Setenv(k, v)
		dotEnvLines = append(dotEnvLines, k+`="`+v+`"`)
	}
	dotEnvPath := writeTestEnvFile(t, strings.Join(dotEnvLines, "\n")+"\n")

	// LAB_ENV_FILE in process env must not count as an explicit env file.
	resolvedEnv, explicit, err := config.ResolveEnvFile(config.FlagOverrides{})
	if err != nil || explicit || resolvedEnv != config.DefaultEnvFile() {
		t.Fatalf("ResolveEnvFile with LAB_ENV_FILE = (%q, %v, %v), want (%q, false, nil)", resolvedEnv, explicit, err, config.DefaultEnvFile())
	}

	// Omit FlagOverrides.DataDir / CacheDir so LAB_DATA_DIR and LAB_CACHE_DIR are unmasked.
	cfg, err := config.Load(config.FlagOverrides{
		EnvFile: ptr(dotEnvPath),
	})
	if err != nil {
		t.Fatalf("config.Load with legacy LAB_* vars failed: %v", err)
	}
	wantDataDir := filepath.Join(xdgData, "quasarank")
	wantCacheDir := filepath.Join(xdgCache, "quasarank")
	if cfg.DataDir != wantDataDir || cfg.DataDir != config.DefaultDataDir() {
		t.Errorf("DataDir = %q, want isolated default %q (DefaultDataDir=%q)", cfg.DataDir, wantDataDir, config.DefaultDataDir())
	}
	if cfg.CacheDir != wantCacheDir || cfg.CacheDir != config.DefaultCacheDir() {
		t.Errorf("CacheDir = %q, want isolated default %q (DefaultCacheDir=%q)", cfg.CacheDir, wantCacheDir, config.DefaultCacheDir())
	}
	if cfg.EffectiveDBProvider() != config.DBProviderSQLite {
		t.Errorf("EffectiveDBProvider() = %q, want sqlite", cfg.EffectiveDBProvider())
	}
	if cfg.DBProvider != "" || cfg.DatabaseURL != "" || cfg.SQLitePath != "" {
		t.Errorf("legacy DB vars leaked into config: provider=%q url=%q sqlite=%q", cfg.DBProvider, cfg.DatabaseURL, cfg.SQLitePath)
	}
	if cfg.Server.Port != 7810 {
		t.Errorf("Server.Port = %d, want 7810", cfg.Server.Port)
	}
	if cfg.APISwap.APIKey != "" {
		t.Errorf("APISwap.APIKey = %q, want empty", cfg.APISwap.APIKey)
	}
	if cfg.External.OpenRouter.APIKey != "" {
		t.Errorf("External.OpenRouter.APIKey = %q, want empty", cfg.External.OpenRouter.APIKey)
	}
	if cfg.MCP.BearerToken != "" {
		t.Errorf("MCP.BearerToken = %q, want empty", cfg.MCP.BearerToken)
	}
	if cfg.MasterKey != "" {
		t.Errorf("MasterKey = %q, want empty", cfg.MasterKey)
	}
	if cfg.OutboundEgressMode != config.OutboundEgressStrict {
		t.Errorf("OutboundEgressMode = %q, want strict", cfg.OutboundEgressMode)
	}

	// Empty QUASARANK_PORT="" in process env falls through to .env, while whitespace fails closed.
	portEnvFile := writeTestEnvFile(t, "QUASARANK_PORT=7821\n")
	t.Setenv("QUASARANK_PORT", "")
	cfgFallthrough, err := config.Load(config.FlagOverrides{
		EnvFile: ptr(portEnvFile),
	})
	if err != nil {
		t.Fatalf("Load with empty QUASARANK_PORT fell through failed: %v", err)
	}
	if cfgFallthrough.Server.Port != 7821 {
		t.Errorf("Server.Port with empty process QUASARANK_PORT = %d, want 7821 from .env", cfgFallthrough.Server.Port)
	}
	t.Setenv("QUASARANK_PORT", "   ")
	if _, err := config.Load(config.FlagOverrides{
		EnvFile: ptr(portEnvFile),
	}); err == nil || !strings.Contains(err.Error(), "QUASARANK_PORT") {
		t.Fatalf("Load with whitespace QUASARANK_PORT err = %v, want error naming QUASARANK_PORT", err)
	}
}

func TestLoadOrCreateMasterKey_AcceptsQuasarankAlias(t *testing.T) {
	clearLabEnv(t)
	dataDir := filepath.Join(t.TempDir(), "lab-state")
	t.Setenv("QUASARANK_MASTER_KEY", "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	key, err := config.LoadOrCreateMasterKey(dataDir)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey with hex QUASARANK_MASTER_KEY: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("len(key) = %d, want 32", len(key))
	}
	if _, err := os.Stat(filepath.Join(dataDir, "master.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("master.key must not be created when QUASARANK_MASTER_KEY is set (stat err = %v)", err)
	}

	t.Setenv("QUASARANK_MASTER_KEY", "zz")
	if _, err := config.LoadOrCreateMasterKey(dataDir); err == nil || !strings.Contains(err.Error(), "QUASARANK_MASTER_KEY") {
		t.Fatalf("LoadOrCreateMasterKey with QUASARANK_MASTER_KEY=zz: err = %v, want one naming QUASARANK_MASTER_KEY", err)
	}
}

func TestLoadOrCreateMasterKey_WhitespaceQuasarankFailsClosedAndIgnoresLab(t *testing.T) {
	clearLabEnv(t)
	const validLabHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	validLabKey, err := hex.DecodeString(validLabHex)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}

	// Whitespace QUASARANK_MASTER_KEY fails closed naming QUASARANK_MASTER_KEY even with valid LAB_MASTER_KEY.
	blankDir := filepath.Join(t.TempDir(), "blank-state")
	t.Setenv("LAB_MASTER_KEY", validLabHex)
	t.Setenv("QUASARANK_MASTER_KEY", "   ")
	if _, err := config.LoadOrCreateMasterKey(blankDir); err == nil || !strings.Contains(err.Error(), "QUASARANK_MASTER_KEY") {
		t.Fatalf("LoadOrCreateMasterKey with blank QUASARANK_MASTER_KEY: err = %v, want one naming QUASARANK_MASTER_KEY", err)
	}
	if _, statErr := os.Stat(filepath.Join(blankDir, "master.key")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("master.key must not be created when QUASARANK_MASTER_KEY is blank (stat err = %v)", statErr)
	}

	// Whitespace LAB_MASTER_KEY is ignored; creates <dataDir>/master.key instead.
	unsetEnv(t, "QUASARANK_MASTER_KEY")
	t.Setenv("LAB_MASTER_KEY", "   ")
	fileDir := filepath.Join(t.TempDir(), "file-state")
	createdKey, err := config.LoadOrCreateMasterKey(fileDir)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey with blank LAB_MASTER_KEY failed: %v", err)
	}
	if len(createdKey) != 32 {
		t.Fatalf("len(createdKey) = %d, want 32", len(createdKey))
	}
	if _, statErr := os.Stat(filepath.Join(fileDir, "master.key")); statErr != nil {
		t.Fatalf("expected master.key to be created when only LAB_MASTER_KEY is set: %v", statErr)
	}

	// Valid hex LAB_MASTER_KEY is ignored; reads existing <dataDir>/master.key instead.
	t.Setenv("LAB_MASTER_KEY", validLabHex)
	readKey, err := config.LoadOrCreateMasterKey(fileDir)
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey with valid LAB_MASTER_KEY failed: %v", err)
	}
	if !bytes.Equal(readKey, createdKey) || bytes.Equal(readKey, validLabKey) {
		t.Fatalf("LoadOrCreateMasterKey used LAB_MASTER_KEY instead of <dataDir>/master.key")
	}

	// Empty dataDir with QUASARANK_MASTER_KEY unset fails naming QUASARANK_MASTER_KEY (not LAB_MASTER_KEY).
	_, err = config.LoadOrCreateMasterKey("")
	if err == nil || !strings.Contains(err.Error(), "QUASARANK_MASTER_KEY") || strings.Contains(err.Error(), "LAB_MASTER_KEY") {
		t.Fatalf("LoadOrCreateMasterKey(\"\") err = %v, want error naming only QUASARANK_MASTER_KEY", err)
	}
}

func TestConfig_PreservesQASeamMarkers(t *testing.T) {
	exampleBytes, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	exampleText := string(exampleBytes)
	if strings.Contains(exampleText, "LAB_") {
		t.Errorf(".env.example still contains legacy LAB_ marker")
	}
	for _, want := range []string{
		"QUASARANK_OUTBOUND_EGRESS_MODE",
		"QUASARANK_PAGESPEED_ENDPOINT",
		"QUASARANK_DATAFORSEO_BASE_URL",
	} {
		if !strings.Contains(exampleText, want) {
			t.Errorf(".env.example missing QA seam marker %q", want)
		}
	}

	configBytes, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatalf("read config.go: %v", err)
	}
	configText := string(configBytes)
	for _, want := range []string{
		"OUTBOUND_EGRESS_MODE",
		`"loopback_only"`,
		"PAGESPEED_ENDPOINT",
		"DATAFORSEO_BASE_URL",
	} {
		if !strings.Contains(configText, want) {
			t.Errorf("config.go missing QA seam marker %q", want)
		}
	}
}

func TestConfigLoad_GoogleOAuthLoadsAndUnknownRetiredKeysIgnored(t *testing.T) {
	clearLabEnv(t)

	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	gmapsSecret := "env-gmaps-secret-ignored"
	content := strings.Join([]string{
		"QUASARANK_GOOGLE_OAUTH_CLIENT_ID=oauth-client-id-public",
		"QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET=oauth-client-secret-val",
		"QUASARANK_GOOGLE_MAPS_API_KEY=" + gmapsSecret,
		"UNKNOWN_RETIRED_OPTION=ignored-silently",
		"",
	}, "\n")
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUASARANK_GOOGLE_MAPS_API_KEY", gmapsSecret)

	cfg, err := config.Load(config.FlagOverrides{EnvFile: &envPath})
	if err != nil {
		t.Fatalf("Load with google_oauth and unknown keys failed: %v", err)
	}
	if cfg.External.GoogleOAuth.ClientID != "oauth-client-id-public" {
		t.Errorf("GoogleOAuth.ClientID = %q, want oauth-client-id-public", cfg.External.GoogleOAuth.ClientID)
	}
	if cfg.External.GoogleOAuth.ClientSecret != "oauth-client-secret-val" {
		t.Errorf("GoogleOAuth.ClientSecret not loaded from .env")
	}

	summaryBytes, err := json.Marshal(cfg.SafeSummary())
	if err != nil {
		t.Fatalf("marshal SafeSummary: %v", err)
	}
	summary := string(summaryBytes)
	if strings.Contains(summary, "google_maps") {
		t.Errorf("SafeSummary still reports removed google_maps group: %s", summary)
	}
	if strings.Contains(summary, gmapsSecret) || strings.Contains(summary, "oauth-client-secret-val") {
		t.Errorf("SafeSummary leaked a secret: %s", summary)
	}
}

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) {
	return 0, f.err
}

func TestParseDotEnv_ReaderIOErrorPreservesWrappedCauseWithoutErrValidation(t *testing.T) {
	ioErr := errors.New("simulated disk read failure")
	_, err := config.ParseDotEnv(failingReader{err: ioErr}, "/tmp/io-fail.env")
	if err == nil {
		t.Fatal("ParseDotEnv with failing reader: expected error, got nil")
	}
	if !errors.Is(err, ioErr) {
		t.Fatalf("ParseDotEnv IO error = %v, want errors.Is(err, ioErr)", err)
	}
	if errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ParseDotEnv IO error = %v, must not be misclassified as domain.ErrValidation", err)
	}
}

func TestLoad_EnvFileFlagPrecedenceAndBlankRejection(t *testing.T) {
	clearLabEnv(t)

	dir := t.TempDir()
	validEnv := filepath.Join(dir, "valid.env")
	if err := os.WriteFile(validEnv, []byte("QUASARANK_PORT=7825\n"), 0o600); err != nil {
		t.Fatalf("write valid .env: %v", err)
	}

	// Explicit --env-file flag must override a blank QUASARANK_ENV_FILE in Process ENV.
	t.Setenv("QUASARANK_ENV_FILE", "   ")
	resolvedPath, explicit, err := config.ResolveEnvFile(config.FlagOverrides{EnvFile: ptr("  " + validEnv + "  ")})
	if err != nil || !explicit || resolvedPath != validEnv {
		t.Fatalf("ResolveEnvFile(flag over blank env) = (%q, %v, %v), want (%q, true, nil)", resolvedPath, explicit, err, validEnv)
	}
	cfg, err := config.Load(config.FlagOverrides{EnvFile: ptr("  " + validEnv + "  ")})
	if err != nil {
		t.Fatalf("Load with explicit EnvFile over blank QUASARANK_ENV_FILE failed: %v", err)
	}
	if cfg.EnvFile != validEnv || cfg.Server.Port != 7825 || !cfg.EnvFileExists {
		t.Fatalf("loaded cfg = (env=%q port=%d exists=%v), want (%q, 7825, true)", cfg.EnvFile, cfg.Server.Port, cfg.EnvFileExists, validEnv)
	}
	unsetEnv(t, "QUASARANK_ENV_FILE")

	// Default resolution returns (DefaultEnvFile(), false, nil).
	defaultPath, explicit, err := config.ResolveEnvFile(config.FlagOverrides{})
	if err != nil || explicit || defaultPath != config.DefaultEnvFile() {
		t.Fatalf("ResolveEnvFile(default) = (%q, %v, %v), want (%q, false, nil)", defaultPath, explicit, err, config.DefaultEnvFile())
	}

	// Explicit empty or whitespace-only --env-file flag must fail closed with ErrValidation.
	for _, raw := range []string{"", "   ", "\t\n"} {
		_, err := config.Load(config.FlagOverrides{EnvFile: ptr(raw)})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Load(EnvFile=%q) err = %v, want domain.ErrValidation", raw, err)
		}
	}

	// Blank QUASARANK_ENV_FILE without --env-file flag fails closed with ErrValidation.
	t.Setenv("QUASARANK_ENV_FILE", "   ")
	_, err = config.Load(config.FlagOverrides{})
	if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "QUASARANK_ENV_FILE") {
		t.Fatalf("Load with blank QUASARANK_ENV_FILE err = %v, want ErrValidation naming QUASARANK_ENV_FILE", err)
	}
}

func TestLoad_DataDirAndCacheDirTrimAndRejectBlank(t *testing.T) {
	clearLabEnv(t)

	dir := t.TempDir()
	validData := filepath.Join(dir, "data")
	validCache := filepath.Join(dir, "cache")

	// Explicit empty or whitespace-only --data-dir / --cache-dir flags fail closed with ErrValidation.
	for _, raw := range []string{"", "   ", "\t"} {
		if _, err := config.Load(config.FlagOverrides{DataDir: ptr(raw)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Load(DataDir=%q) err = %v, want domain.ErrValidation", raw, err)
		}
		if _, err := config.Load(config.FlagOverrides{CacheDir: ptr(raw)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Load(CacheDir=%q) err = %v, want domain.ErrValidation", raw, err)
		}
	}

	// Whitespace-only QUASARANK_DATA_DIR / QUASARANK_CACHE_DIR in Process ENV fails closed.
	t.Setenv("QUASARANK_DATA_DIR", "   ")
	if _, err := config.Load(config.FlagOverrides{}); !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "QUASARANK_DATA_DIR") {
		t.Fatalf("Load(QUASARANK_DATA_DIR=blank) err = %v, want ErrValidation naming QUASARANK_DATA_DIR", err)
	}
	// CLI flag --data-dir overrides blank QUASARANK_DATA_DIR and trims whitespace.
	cfg, err := config.Load(config.FlagOverrides{DataDir: ptr("  " + validData + "  ")})
	if err != nil {
		t.Fatalf("Load(DataDir flag over blank Process ENV): %v", err)
	}
	if cfg.DataDir != validData || cfg.CacheDir != filepath.Join(validData, "cache") {
		t.Fatalf("resolved dirs = (%q, %q), want (%q, %q)", cfg.DataDir, cfg.CacheDir, validData, filepath.Join(validData, "cache"))
	}
	unsetEnv(t, "QUASARANK_DATA_DIR")

	t.Setenv("QUASARANK_CACHE_DIR", "   ")
	if _, err := config.Load(config.FlagOverrides{}); !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "QUASARANK_CACHE_DIR") {
		t.Fatalf("Load(QUASARANK_CACHE_DIR=blank) err = %v, want ErrValidation naming QUASARANK_CACHE_DIR", err)
	}
	// CLI flag --cache-dir overrides blank QUASARANK_CACHE_DIR and trims whitespace.
	cfg2, err := config.Load(config.FlagOverrides{CacheDir: ptr("  " + validCache + "  ")})
	if err != nil {
		t.Fatalf("Load(CacheDir flag over blank Process ENV): %v", err)
	}
	if cfg2.CacheDir != validCache {
		t.Fatalf("resolved CacheDir = %q, want %q", cfg2.CacheDir, validCache)
	}
	unsetEnv(t, "QUASARANK_CACHE_DIR")

	// Whitespace-only QUASARANK_DATA_DIR / QUASARANK_CACHE_DIR in .env fails closed.
	blankDataEnv := filepath.Join(dir, "blank-data.env")
	if err := os.WriteFile(blankDataEnv, []byte("QUASARANK_DATA_DIR=\"   \"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.FlagOverrides{EnvFile: ptr(blankDataEnv)}); !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "QUASARANK_DATA_DIR") {
		t.Fatalf("Load(.env blank QUASARANK_DATA_DIR) err = %v, want ErrValidation naming QUASARANK_DATA_DIR", err)
	}

	blankCacheEnv := filepath.Join(dir, "blank-cache.env")
	if err := os.WriteFile(blankCacheEnv, []byte("QUASARANK_CACHE_DIR=\"   \"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.FlagOverrides{EnvFile: ptr(blankCacheEnv)}); !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "QUASARANK_CACHE_DIR") {
		t.Fatalf("Load(.env blank QUASARANK_CACHE_DIR) err = %v, want ErrValidation naming QUASARANK_CACHE_DIR", err)
	}
}

func writeTestEnvFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}
	return path
}

func TestLoad_OutboundEgressMode_DefaultAliasTierAndNormalization(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		dotEnv string
		want   string
	}{
		{name: "unset defaults to strict", want: config.OutboundEgressStrict},
		{name: "public key", env: map[string]string{"QUASARANK_OUTBOUND_EGRESS_MODE": "loopback_only"}, want: config.OutboundEgressLoopbackOnly},
		{name: "ignores legacy lab key", env: map[string]string{"LAB_OUTBOUND_EGRESS_MODE": "loopback_only"}, want: config.OutboundEgressStrict},
		{name: "normalized", env: map[string]string{"QUASARANK_OUTBOUND_EGRESS_MODE": " Loopback_ONLY "}, want: config.OutboundEgressLoopbackOnly},
		{name: "dotenv tier", dotEnv: "QUASARANK_OUTBOUND_EGRESS_MODE=loopback_only\n", want: config.OutboundEgressLoopbackOnly},
		{name: "process beats dotenv", env: map[string]string{"QUASARANK_OUTBOUND_EGRESS_MODE": "strict"}, dotEnv: "QUASARANK_OUTBOUND_EGRESS_MODE=loopback_only\n", want: config.OutboundEgressStrict},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			flags := config.FlagOverrides{}
			if tc.dotEnv != "" {
				flags.EnvFile = ptr(writeTestEnvFile(t, tc.dotEnv))
			}
			cfg, err := config.Load(flags)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.OutboundEgressMode != tc.want {
				t.Fatalf("OutboundEgressMode = %q, want %q", cfg.OutboundEgressMode, tc.want)
			}
		})
	}
}

func TestLoad_OutboundEgressMode_RejectsUnknownAndBlankValues(t *testing.T) {
	for _, bad := range []string{"open", "permissive", "loopback-only", "loopback", "STRICTER"} {
		t.Run(bad, func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
			t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", bad)
			_, err := config.Load(config.FlagOverrides{})
			if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "outbound_egress_mode") {
				t.Fatalf("Load err = %v, want ErrValidation naming outbound_egress_mode", err)
			}
		})
	}
	t.Run("blank QUASARANK_OUTBOUND_EGRESS_MODE", func(t *testing.T) {
		clearLabEnv(t)
		t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
		t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "\t ")
		_, err := config.Load(config.FlagOverrides{})
		if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "QUASARANK_OUTBOUND_EGRESS_MODE") {
			t.Fatalf("Load err = %v, want ErrValidation naming QUASARANK_OUTBOUND_EGRESS_MODE", err)
		}
	})
}

func TestLoad_ProviderEndpointOverrides_BlankFailsClosed(t *testing.T) {
	keys := []string{"QUASARANK_PAGESPEED_ENDPOINT", "QUASARANK_DATAFORSEO_BASE_URL"}
	for _, name := range keys {
		t.Run("env "+name, func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
			t.Setenv(name, " \t ")
			_, err := config.Load(config.FlagOverrides{})
			if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load err = %v, want ErrValidation naming %s", err, name)
			}
		})
		t.Run("dotenv "+name, func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
			envFile := writeTestEnvFile(t, name+"=\"  \"\n")
			_, err := config.Load(config.FlagOverrides{EnvFile: ptr(envFile)})
			if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), name) {
				t.Fatalf("Load err = %v, want ErrValidation naming %s", err, name)
			}
		})
	}
}

func TestLoad_ProviderEndpointOverrides_TierAndAliasPrecedence(t *testing.T) {
	clearLabEnv(t)
	t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
	cfg, err := config.Load(config.FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.External.PageSpeed.Endpoint != "" || cfg.External.DataForSEO.BaseURL != "" {
		t.Fatalf("defaults not empty: %+v", cfg.External)
	}

	envFile := writeTestEnvFile(t, "QUASARANK_PAGESPEED_ENDPOINT=http://127.0.0.1:7819/pagespeedonline/v5/runPagespeed\n"+
		"QUASARANK_DATAFORSEO_BASE_URL=http://127.0.0.1:7819\n")
	cfg, err = config.Load(config.FlagOverrides{EnvFile: ptr(envFile)})
	if err != nil {
		t.Fatalf("Load(.env): %v", err)
	}
	if cfg.External.PageSpeed.Endpoint != "http://127.0.0.1:7819/pagespeedonline/v5/runPagespeed" ||
		cfg.External.DataForSEO.BaseURL != "http://127.0.0.1:7819" {
		t.Fatalf(".env tier = %+v", cfg.External)
	}

	t.Setenv("QUASARANK_PAGESPEED_ENDPOINT", "https://psi.dev.example/run")
	t.Setenv("QUASARANK_DATAFORSEO_BASE_URL", " https://dfs-pub.example ")
	cfg, err = config.Load(config.FlagOverrides{EnvFile: ptr(envFile)})
	if err != nil {
		t.Fatalf("Load(process): %v", err)
	}
	if cfg.External.PageSpeed.Endpoint != "https://psi.dev.example/run" {
		t.Errorf("pagespeed endpoint = %q", cfg.External.PageSpeed.Endpoint)
	}
	if cfg.External.DataForSEO.BaseURL != "https://dfs-pub.example" {
		t.Errorf("dataforseo base_url = %q", cfg.External.DataForSEO.BaseURL)
	}
}

func TestLoad_ProviderEndpointOverrides_RejectMalformedWithoutEcho(t *testing.T) {
	keys := map[string]string{
		"QUASARANK_PAGESPEED_ENDPOINT":  "external.pagespeed.endpoint",
		"QUASARANK_DATAFORSEO_BASE_URL": "external.dataforseo.base_url",
	}
	raws := []string{
		"ftp://SECRETHOST.example/x", "https:///SECRETPATH", "https://user:SECRETPW@h.example",
		"https://h.example/run?key=SECRETQ", "https://h.example/run?", "https://h.example/run#SECRETF",
		"h.example/SECRETNOSCHEME", "http://h.example/a b",
	}
	for key, field := range keys {
		for _, raw := range raws {
			t.Run(key+" "+raw, func(t *testing.T) {
				clearLabEnv(t)
				t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
				t.Setenv(key, raw)
				_, err := config.Load(config.FlagOverrides{})
				if !errors.Is(err, domain.ErrValidation) || !errors.Is(err, config.ErrInvalidEndpointURL) ||
					!strings.Contains(err.Error(), field) || strings.Contains(err.Error(), "SECRET") {
					t.Fatalf("Load err = %v, want ErrValidation+ErrInvalidEndpointURL naming %s without echo", err, field)
				}
			})
		}
	}
}

func TestConfig_SafeSummary_ReportsEgressModeAndEndpoints(t *testing.T) {
	clearLabEnv(t)
	t.Setenv("QUASARANK_DATA_DIR", t.TempDir())
	t.Setenv("QUASARANK_OUTBOUND_EGRESS_MODE", "loopback_only")
	t.Setenv("QUASARANK_PAGESPEED_ENDPOINT", "http://127.0.0.1:7819/run")
	cfg, err := config.Load(config.FlagOverrides{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	summary := cfg.SafeSummary()
	if summary["outbound_egress_mode"] != "loopback_only" {
		t.Errorf("outbound_egress_mode = %v", summary["outbound_egress_mode"])
	}
	ext, _ := summary["external"].(map[string]any)
	field := func(group, key string) any {
		g, _ := ext[group].(map[string]any)
		return g[key]
	}
	if got := field("pagespeed", "endpoint"); got != "http://127.0.0.1:7819/run" {
		t.Errorf("pagespeed endpoint = %v", got)
	}
	if got := field("dataforseo", "base_url"); got != "" {
		t.Errorf("dataforseo base_url = %v", got)
	}
	if _, hasProxy := ext["tr"+"eg"]; hasProxy {
		t.Errorf("SafeSummary.external still contains removed proxy key")
	}
}

func TestLoad_DBProviderResolutionMatrix(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil || homeDir == "" {
		t.Fatalf("resolve user home dir: %v", err)
	}

	t.Run("matrix", func(t *testing.T) {
		type testCase struct {
			name             string
			dotEnv           string
			env              map[string]string
			flags            config.FlagOverrides
			wantProvider     string
			wantExplicitProv string
			wantSQLitePath   func(cfg config.Config) string
			wantErr          bool
			wantErrSubstr    string
			forbidErrSubstr  string
		}

		cases := []testCase{
			{
				name:         "01_empty_defaults_to_sqlite",
				wantProvider: config.DBProviderSQLite,
				wantSQLitePath: func(cfg config.Config) string {
					return filepath.Join(cfg.DataDir, config.DefaultSQLiteFilename)
				},
			},
			{
				name:         "02_dotenv_postgres_url_auto_selects_postgres",
				dotEnv:       "QUASARANK_DATABASE_URL=postgres://u:canary-pw@127.0.0.1:7813/q\n",
				wantProvider: config.DBProviderPostgres,
			},
			{
				name:         "03_env_postgresql_url_auto_selects_postgres",
				env:          map[string]string{"QUASARANK_DATABASE_URL": "postgresql://u:canary-pw@127.0.0.1:7813/q"},
				wantProvider: config.DBProviderPostgres,
			},
			{
				name:         "03b_unix_socket_postgres_triple_slash_url_passes",
				env:          map[string]string{"QUASARANK_DATABASE_URL": "postgres:///quasarank"},
				wantProvider: config.DBProviderPostgres,
			},
			{
				name: "04_env_sqlite_uppercase_and_tilde_path",
				env: map[string]string{
					"QUASARANK_DB_PROVIDER": "SQLITE",
					"QUASARANK_SQLITE_PATH": "~/seo.db",
				},
				wantProvider:     config.DBProviderSQLite,
				wantExplicitProv: config.DBProviderSQLite,
				wantSQLitePath: func(config.Config) string {
					return filepath.Join(homeDir, "seo.db")
				},
			},
			{
				name: "05_legacy_lab_db_vars_ignored_leaves_default_sqlite",
				env: map[string]string{
					"LAB_DB_PROVIDER":  "postgres",
					"LAB_DATABASE_URL": "postgres://u:canary-pw@127.0.0.1:7813/q",
					"LAB_SQLITE_PATH":  "~/ignored-lab.db",
				},
				wantProvider: config.DBProviderSQLite,
				wantSQLitePath: func(cfg config.Config) string {
					return filepath.Join(cfg.DataDir, config.DefaultSQLiteFilename)
				},
			},
			{
				name:             "06_flag_sqlite_overrides_dotenv_postgres_url",
				dotEnv:           "QUASARANK_DATABASE_URL=postgres://u:canary-pw@127.0.0.1:7813/q\n",
				flags:            config.FlagOverrides{DBProvider: ptr("sqlite")},
				wantProvider:     config.DBProviderSQLite,
				wantExplicitProv: config.DBProviderSQLite,
			},
			{
				name:             "06b_env_sqlite_overrides_dotenv_postgres_url",
				dotEnv:           "QUASARANK_DATABASE_URL=postgres://u:canary-pw@127.0.0.1:7813/q\n",
				env:              map[string]string{"QUASARANK_DB_PROVIDER": "sqlite"},
				wantProvider:     config.DBProviderSQLite,
				wantExplicitProv: config.DBProviderSQLite,
			},
			{
				name:             "07_flag_postgres_url_overrides_dotenv_sqlite",
				dotEnv:           "QUASARANK_DB_PROVIDER=sqlite\n",
				flags:            config.FlagOverrides{DatabaseURL: ptr("postgres://u:canary-pw@127.0.0.1:7813/q")},
				wantProvider:     config.DBProviderPostgres,
				wantExplicitProv: config.DBProviderSQLite,
			},
			{
				name:             "07b_env_postgres_url_overrides_dotenv_sqlite",
				dotEnv:           "QUASARANK_DB_PROVIDER=sqlite\n",
				env:              map[string]string{"QUASARANK_DATABASE_URL": "postgres://u:canary-pw@127.0.0.1:7813/q"},
				wantProvider:     config.DBProviderPostgres,
				wantExplicitProv: config.DBProviderSQLite,
			},
			{
				name: "08_same_tier_conflict_dotenv_fails_closed_no_secret_echo",
				dotEnv: "QUASARANK_DB_PROVIDER=sqlite\n" +
					"QUASARANK_DATABASE_URL=postgres://u:canary-secret-99@h/db\n",
				wantErr:         true,
				forbidErrSubstr: "canary-secret-99",
			},
			{
				name: "08b_same_tier_conflict_env_fails_closed_no_secret_echo",
				env: map[string]string{
					"QUASARANK_DB_PROVIDER":  "sqlite",
					"QUASARANK_DATABASE_URL": "postgres://u:canary-secret-99@h/db",
				},
				wantErr:         true,
				forbidErrSubstr: "canary-secret-99",
			},
			{
				name: "09_same_tier_conflict_flags_fails_closed_no_secret_echo",
				flags: config.FlagOverrides{
					DBProvider:  ptr("sqlite"),
					DatabaseURL: ptr("postgres://u:canary-secret-99@h/db"),
				},
				wantErr:         true,
				forbidErrSubstr: "canary-secret-99",
			},
			{
				name:    "10_postgres_provider_without_url_fails",
				env:     map[string]string{"QUASARANK_DB_PROVIDER": "postgres"},
				wantErr: true,
			},
			{
				name: "11_postgres_provider_with_non_postgres_url_fails_no_secret_echo",
				env: map[string]string{
					"QUASARANK_DB_PROVIDER":  "postgres",
					"QUASARANK_DATABASE_URL": "mysql://u:canary-secret-99@h/db",
				},
				wantErr:         true,
				forbidErrSubstr: "canary-secret-99",
			},
			{
				name:    "11b_single_slash_postgres_url_fails_validation",
				env:     map[string]string{"QUASARANK_DATABASE_URL": "postgres:/foo"},
				wantErr: true,
			},
			{
				name:    "11c_single_slash_postgresql_url_fails_validation",
				env:     map[string]string{"QUASARANK_DATABASE_URL": "postgresql:/foo"},
				wantErr: true,
			},
			{
				name: "11d_single_slash_postgres_url_with_explicit_provider_fails_validation",
				env: map[string]string{
					"QUASARANK_DB_PROVIDER":  "postgres",
					"QUASARANK_DATABASE_URL": "postgres:/foo",
				},
				wantErr: true,
			},
			{
				name:            "12_unset_provider_with_sqlite_url_hints_sqlite_path",
				env:             map[string]string{"QUASARANK_DATABASE_URL": "sqlite:///tmp/a.db"},
				wantErr:         true,
				wantErrSubstr:   "QUASARANK_SQLITE_PATH",
				forbidErrSubstr: "/tmp/a.db",
			},
			{
				name:    "13_unknown_provider_fails",
				env:     map[string]string{"QUASARANK_DB_PROVIDER": "mysql"},
				wantErr: true,
			},
			{
				name:    "14a_blank_env_sqlite_path_fails",
				env:     map[string]string{"QUASARANK_SQLITE_PATH": "   "},
				wantErr: true,
			},
			{
				name:    "14b_blank_flag_sqlite_path_fails",
				flags:   config.FlagOverrides{SQLitePath: ptr("  ")},
				wantErr: true,
			},
			{
				name:    "14c_empty_flag_sqlite_path_fails",
				flags:   config.FlagOverrides{SQLitePath: ptr("")},
				wantErr: true,
			},
			{
				name:    "14d_blank_env_db_provider_fails",
				env:     map[string]string{"QUASARANK_DB_PROVIDER": "   "},
				wantErr: true,
			},
			{
				name:    "14e_blank_flag_db_provider_fails",
				flags:   config.FlagOverrides{DBProvider: ptr("   ")},
				wantErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearLabEnv(t)
				dataDir := t.TempDir()
				flags := tc.flags
				if flags.DataDir == nil {
					flags.DataDir = ptr(dataDir)
				}
				if tc.dotEnv != "" {
					flags.EnvFile = ptr(writeTestEnvFile(t, tc.dotEnv))
				}
				for k, v := range tc.env {
					t.Setenv(k, v)
				}

				cfg, err := config.Load(flags)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("Load() succeeded (provider=%q), want ErrValidation", cfg.EffectiveDBProvider())
					}
					if !errors.Is(err, domain.ErrValidation) {
						t.Fatalf("Load() err = %v, want errors.Is(..., domain.ErrValidation)", err)
					}
					if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
						t.Errorf("Load() err = %q, want substring %q", err.Error(), tc.wantErrSubstr)
					}
					if tc.forbidErrSubstr != "" && strings.Contains(err.Error(), tc.forbidErrSubstr) {
						t.Fatalf("Load() err leaked sensitive substring %q: %q", tc.forbidErrSubstr, err.Error())
					}
					return
				}

				if err != nil {
					t.Fatalf("Load() unexpected error: %v", err)
				}
				if got := cfg.EffectiveDBProvider(); got != tc.wantProvider {
					t.Errorf("EffectiveDBProvider() = %q, want %q", got, tc.wantProvider)
				}
				if tc.wantExplicitProv != "" && cfg.DBProvider != tc.wantExplicitProv {
					t.Errorf("cfg.DBProvider = %q, want %q", cfg.DBProvider, tc.wantExplicitProv)
				}
				if tc.wantSQLitePath != nil {
					wantPath := tc.wantSQLitePath(cfg)
					if got := cfg.EffectiveSQLitePath(); got != wantPath {
						t.Errorf("EffectiveSQLitePath() = %q, want %q", got, wantPath)
					}
				}
			})
		}
	})

	t.Run("15_safe_summary_reports_db_provider_and_sqlite_path_without_leaking_password", func(t *testing.T) {
		clearLabEnv(t)
		dataDir := t.TempDir()
		customSQLite := filepath.Join(dataDir, "custom.db")
		t.Setenv("QUASARANK_DATABASE_URL", "postgres://u:canary-db-pass-99@127.0.0.1:7813/quasarank")
		t.Setenv("QUASARANK_SQLITE_PATH", customSQLite)

		cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(dataDir)})
		if err != nil {
			t.Fatalf("Load() failed: %v", err)
		}
		summary := cfg.SafeSummary()
		if summary["db_provider"] != config.DBProviderPostgres {
			t.Errorf("SafeSummary()[db_provider] = %v, want %q", summary["db_provider"], config.DBProviderPostgres)
		}
		if summary["sqlite_path"] != customSQLite {
			t.Errorf("SafeSummary()[sqlite_path] = %v, want %q", summary["sqlite_path"], customSQLite)
		}
		raw, err := json.Marshal(summary)
		if err != nil {
			t.Fatalf("marshal SafeSummary: %v", err)
		}
		if strings.Contains(string(raw), "canary-db-pass-99") {
			t.Fatalf("SafeSummary leaked DatabaseURL password: %s", string(raw))
		}
	})
}

func TestValidateDataForSEOLogin_RejectsBase64AndHeaderWithoutEcho(t *testing.T) {
	const wantMsg = "Enter your plain DataForSEO API login (email) and API password separately in QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD — do not paste a Base64-encoded 'login:password' token or 'Basic ...' header."

	validCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace_only", "   "},
		{"plain_email", "user@example.com"},
		{"trimmed_email", "  user@example.com  "},
		{"plain_non_email", "dfs-plain-user"},
		{"base64_without_colon", base64.StdEncoding.EncodeToString([]byte("plain-no-colon"))},
		{"base64_empty_left", base64.StdEncoding.EncodeToString([]byte(":onlypass"))},
		{"base64_empty_right", base64.StdEncoding.EncodeToString([]byte("onlyuser:"))},
		{"base64_non_printable", base64.StdEncoding.EncodeToString([]byte{0x01, ':', 0x02})},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := config.ValidateDataForSEOLogin(tc.raw); err != nil {
				t.Fatalf("ValidateDataForSEOLogin(%q) = %v, want nil", tc.raw, err)
			}
			clearLabEnv(t)
			t.Setenv("QUASARANK_DATAFORSEO_LOGIN", tc.raw)
			cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(t.TempDir())})
			if err != nil {
				t.Fatalf("config.Load with login %q failed: %v", tc.raw, err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("cfg.Validate() with login %q failed: %v", tc.raw, err)
			}
		})
	}

	stdB64 := base64.StdEncoding.EncodeToString([]byte("user@example.com:super-secret-pass"))
	rawB64 := base64.RawStdEncoding.EncodeToString([]byte("user@example.com:super-secret-pass"))

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"std_base64_login_pass", stdB64},
		{"raw_unpadded_base64_login_pass", rawB64},
		{"basic_header_titlecase", "Basic dXNlcjpwYXNz"},
		{"basic_header_lowercase", "basic dXNlcjpwYXNz"},
		{"basic_header_uppercase", "BASIC dXNlcjpwYXNz"},
		{"raw_colon_login_pass", "user@example.com:super-secret-pass"},
		{"newline_injected_lf", "user@example.com\nX-Injected: super-secret-pass"},
		{"newline_injected_crlf", "user@example.com\r\nsuper-secret-pass"},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			checkErr := func(label string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s accepted invalid login %q, want ErrValidation", label, tc.raw)
				}
				if !errors.Is(err, domain.ErrValidation) {
					t.Fatalf("%s err = %v, want errors.Is(..., domain.ErrValidation)", label, err)
				}
				msg := err.Error()
				if !strings.Contains(msg, wantMsg) {
					t.Fatalf("%s err = %q, want exact Spec 4.2 message %q", label, msg, wantMsg)
				}
				for _, secret := range []string{tc.raw, "super-secret-pass", "dXNlcjpwYXNz", "user@example.com"} {
					if secret != "" && strings.Contains(msg, secret) {
						t.Fatalf("%s err leaked secret %q: %q", label, secret, msg)
					}
				}
			}

			checkErr("ValidateDataForSEOLogin", config.ValidateDataForSEOLogin(tc.raw))

			clearLabEnv(t)
			t.Setenv("QUASARANK_DATAFORSEO_LOGIN", tc.raw)
			_, loadErr := config.Load(config.FlagOverrides{DataDir: ptr(t.TempDir())})
			checkErr("config.Load", loadErr)

			cfg := config.DefaultConfig()
			cfg.External.DataForSEO.Login = tc.raw
			checkErr("cfg.Validate", cfg.Validate())
		})
	}
}

func TestConfigValidate_OpenRouterBaseURL(t *testing.T) {
	validCases := []struct {
		name    string
		envVal  string
		setEnv  bool
		wantURL string
	}{
		{"default", "", false, config.DefaultOpenRouterBaseURL},
		{"explicit_default", "https://openrouter.ai/api/v1", true, "https://openrouter.ai/api/v1"},
		{"loopback_http", "http://127.0.0.1:17819/v1", true, "http://127.0.0.1:17819/v1"},
		{"trimmed_loopback", "  http://127.0.0.1:17819/v1  ", true, "http://127.0.0.1:17819/v1"},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			clearLabEnv(t)
			if tc.setEnv {
				t.Setenv("QUASARANK_OPENROUTER_BASE_URL", tc.envVal)
			}
			cfg, err := config.Load(config.FlagOverrides{DataDir: ptr(t.TempDir())})
			if err != nil {
				t.Fatalf("config.Load(%q) failed: %v", tc.envVal, err)
			}
			if cfg.External.OpenRouter.BaseURL != tc.wantURL {
				t.Fatalf("External.OpenRouter.BaseURL = %q, want %q", cfg.External.OpenRouter.BaseURL, tc.wantURL)
			}
		})
	}

	invalidCases := []struct {
		name            string
		raw             string
		forbidErrSubstr string
	}{
		{"bad_scheme_ftp", "ftp://bad", "ftp://bad"},
		{"userinfo_credentials", "https://user:canary-or-pass@openrouter.ai/api/v1", "canary-or-pass"},
		{"query_string", "https://openrouter.ai/api/v1?x=1", "x=1"},
		{"fragment", "https://openrouter.ai/api/v1#canary-frag-token", "canary-frag-token"},
		{"missing_host", "https:///api/v1", "/api/v1"},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			clearLabEnv(t)
			t.Setenv("QUASARANK_OPENROUTER_BASE_URL", tc.raw)
			_, err := config.Load(config.FlagOverrides{DataDir: ptr(t.TempDir())})
			if err == nil {
				t.Fatalf("config.Load(%q) succeeded, want ErrValidation", tc.raw)
			}
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("config.Load(%q) err = %v, want errors.Is(..., domain.ErrValidation)", tc.raw, err)
			}
			if tc.forbidErrSubstr != "" && strings.Contains(err.Error(), tc.forbidErrSubstr) {
				t.Fatalf("config.Load(%q) leaked %q in error: %q", tc.raw, tc.forbidErrSubstr, err.Error())
			}

			cfg := config.DefaultConfig()
			cfg.External.OpenRouter.BaseURL = tc.raw
			valErr := cfg.Validate()
			if valErr == nil || !errors.Is(valErr, domain.ErrValidation) {
				t.Fatalf("cfg.Validate(%q) err = %v, want ErrValidation", tc.raw, valErr)
			}
			if tc.forbidErrSubstr != "" && strings.Contains(valErr.Error(), tc.forbidErrSubstr) {
				t.Fatalf("cfg.Validate(%q) leaked %q in error: %q", tc.raw, tc.forbidErrSubstr, valErr.Error())
			}
		})
	}
}
