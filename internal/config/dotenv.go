package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	dotEnvMaxLineBytes = 1024 * 1024
	dotEnvDirPerm      = 0o700
	dotEnvFilePerm     = 0o600
)

const envTemplate = `# Quasarank configuration template (.env)
# Copy to ~/.config/quasarank/.env (or run ` + "`quasarank config init`" + `) with mode 0600.
# Precedence: CLI Flags > Process ENV > .env file > Defaults.

# --- Storage & Database ---
# Database backend: sqlite (default when QUASARANK_DATABASE_URL is empty) or postgres.
# QUASARANK_DB_PROVIDER=sqlite
# Optional SQLite file path override (defaults to <QUASARANK_DATA_DIR>/quasarank.db).
# QUASARANK_SQLITE_PATH=
# PostgreSQL 16+ connection URL (selects postgres when set and QUASARANK_DB_PROVIDER is unset).
QUASARANK_DATABASE_URL=
# Isolated *_test PostgreSQL DSN read by Go integration tests from .env.local.
# QUASARANK_TEST_DATABASE_URL=
# QUASARANK_DB_MAX_CONNS=10
# QUASARANK_MASTER_KEY=
# QUASARANK_DATA_DIR=
# QUASARANK_CACHE_DIR=
# QUASARANK_FORMAT=text

# --- Local Loopback Server ---
QUASARANK_HOST=127.0.0.1
QUASARANK_PORT=7810
QUASARANK_OAUTH_CALLBACK_PORT=7812

# --- Outbound Egress Policy ---
# strict (default): public hosts allowed; loopback, private, link-local and metadata targets blocked.
# loopback_only: only 127.0.0.0/8, ::1, localhost and *.localhost allowed; all other hosts,
# addresses and DNS lookups blocked (black-box QA against loopback fixtures and vendor stubs).
# QUASARANK_OUTBOUND_EGRESS_MODE=strict

# --- MCP HTTP Bearer Auth ---
# Optional 32-512 character RFC 6750 token protecting /mcp on quasarank web.
# Manage with ` + "`quasarank mcp token {status,generate,set,clear}`" + `.
QUASARANK_MCP_BEARER_TOKEN=

# --- External SEO & GEO Providers ---
QUASARANK_DATAFORSEO_LOGIN=
QUASARANK_DATAFORSEO_PASSWORD=
QUASARANK_TREG_TOKEN=
QUASARANK_OPENROUTER_API_KEY=
QUASARANK_OPENROUTER_BASE_URL=https://openrouter.ai/api/v1
QUASARANK_OPENROUTER_MODEL=
QUASARANK_CONTEXT_API_KEY=
QUASARANK_GOOGLE_OAUTH_CLIENT_ID=
QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET=
QUASARANK_PAGESPEED_API_KEY=
# Optional vendor endpoint overrides (http/https with a host; no userinfo, query, or fragment).
# Empty or commented selects the public vendor default:
#   PageSpeed:  https://www.googleapis.com/pagespeedonline/v5/runPagespeed
#   DataForSEO: https://api.dataforseo.com
#   Treg:       https://treg.to/call/dataforseo
# QUASARANK_PAGESPEED_ENDPOINT=
# QUASARANK_DATAFORSEO_BASE_URL=
# QUASARANK_TREG_BASE_URL=

# --- Technical Site Audit Crawler & Lighthouse ---
QUASARANK_WEB_BOT_AUTH_JWK=
QUASARANK_WEB_BOT_AUTH_ORIGIN=
QUASARANK_LIGHTHOUSE_CHROME_PATH=

# --- Paid External Call USD Spend Guardrails ---
QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT=2.0
QUASARANK_BUDGET_DAILY_USD_LIMIT=10.0

# --- Placeholder API Swap Slots ---
QUASARANK_API_BASE_URL=
QUASARANK_API_KEY=
QUASARANK_API_TIMEOUT_MS=15000
QUASARANK_API_FALLBACK_POLICY=fail_closed

QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_MODE=stub
QUASARANK_API_CAP_AUDIT_PAGE_ANALYZER_EXT_ENDPOINT=
QUASARANK_API_CAP_SEARCH_OPPORTUNITY_SCORER_MODE=local
QUASARANK_API_CAP_SEARCH_OPPORTUNITY_SCORER_ENDPOINT=
QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_MODE=local
QUASARANK_API_CAP_AI_VISIBILITY_EVALUATOR_ENDPOINT=
QUASARANK_API_CAP_CONTENT_SEMANTIC_PROCESSOR_MODE=stub
QUASARANK_API_CAP_CONTENT_SEMANTIC_PROCESSOR_ENDPOINT=
QUASARANK_API_CAP_DATA_SERP_ENRICHMENT_MODE=local
QUASARANK_API_CAP_DATA_SERP_ENRICHMENT_ENDPOINT=
QUASARANK_API_CAP_DATA_JS_RENDERER_MODE=local
QUASARANK_API_CAP_DATA_JS_RENDERER_ENDPOINT=
`

// EnvTemplate returns the canonical .env.example template content.
func EnvTemplate() string {
	return envTemplate
}

// ParseDotEnv parses a .env stream into a key-value map using standard library scanning.
// Supported grammar: blank lines, '#' comments, optional 'export ' prefix, KEY=VALUE,
// unquoted values (trimmed with inline ' #' comments stripped), single-quoted raw literals,
// and double-quoted strings with \n, \r, \t, \", and \\ escapes. Unrecognized keys are
// accepted silently; syntax errors fail closed with domain.ErrValidation naming only
// <sourcePath>:<line> and the syntax reason without echoing raw line text or secrets.
func ParseDotEnv(r io.Reader, sourcePath string) (map[string]string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), dotEnvMaxLineBytes)

	out := make(map[string]string)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if lineNo == 1 {
			line = strings.TrimPrefix(line, "\uFEFF")
		}

		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		work := stripExportPrefix(trimmed)
		rawKey, rawVal, hasEq := strings.Cut(work, "=")
		if !hasEq {
			return nil, dotEnvSyntaxError(sourcePath, lineNo, "missing '=' assignment")
		}

		key := strings.TrimSpace(rawKey)
		if !isValidEnvKey(key) {
			return nil, dotEnvSyntaxError(sourcePath, lineNo, "invalid variable name")
		}

		val, reason := parseDotEnvValue(rawVal)
		if reason != "" {
			return nil, dotEnvSyntaxError(sourcePath, lineNo, reason)
		}
		out[key] = val
	}

	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, dotEnvSyntaxError(sourcePath, lineNo+1, "line exceeds maximum length")
		}
		return nil, fmt.Errorf("read %s: %w", displaySourcePath(sourcePath), err)
	}
	return out, nil
}

// LoadDotEnvFile reads and parses a .env file on disk.
// A missing file returns (nil, false, nil); a parse error returns (nil, true, err).
func LoadDotEnvFile(path string) (map[string]string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("open env file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	values, err := ParseDotEnv(f, path)
	if err != nil {
		return nil, true, err
	}
	return values, true, nil
}

// UpsertDotEnvKey atomically inserts, updates, or deletes key in envFile with mode 0600,
// preserving existing comments, blank lines, and unrelated keys in their original order.
// When value is nil, key is deleted.
func UpsertDotEnvKey(envFile, key string, value *string) error {
	if strings.TrimSpace(envFile) == "" {
		return fmt.Errorf("%w: env file path must not be empty", domain.ErrValidation)
	}
	if !isValidEnvKey(key) {
		return fmt.Errorf("%w: invalid env variable name", domain.ErrValidation)
	}

	var existingLines []string
	raw, err := os.ReadFile(envFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read env file %s: %w", envFile, err)
		}
		if value == nil {
			return nil
		}
	} else {
		content := strings.ReplaceAll(string(raw), "\r\n", "\n")
		content = strings.TrimSuffix(content, "\n")
		if content != "" {
			existingLines = strings.Split(content, "\n")
		}
	}

	outLines := make([]string, 0, len(existingLines)+1)
	replaced := false
	for _, line := range existingLines {
		lineKey, isAssign := extractDotEnvLineKey(line)
		if value == nil {
			if isAssign && lineKey == key {
				continue
			}
			outLines = append(outLines, line)
			continue
		}

		if isAssign && lineKey == key {
			if !replaced {
				outLines = append(outLines, formatDotEnvAssignment(key, *value))
				replaced = true
			}
			continue
		}
		outLines = append(outLines, line)
	}

	if value != nil && !replaced {
		outLines = append(outLines, formatDotEnvAssignment(key, *value))
	}

	var rendered string
	if len(outLines) > 0 {
		rendered = strings.Join(outLines, "\n") + "\n"
	}
	return writeFileAtomically0600(envFile, rendered)
}

func writeFileAtomically0600(targetPath, content string) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, dotEnvDirPerm); err != nil {
		return fmt.Errorf("create env directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".env.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp env file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(dotEnvFilePerm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp env file: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp env file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp env file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp env file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("install env file %s: %w", targetPath, err)
	}
	cleanup = false
	if err := os.Chmod(targetPath, dotEnvFilePerm); err != nil {
		return fmt.Errorf("enforce env file permissions: %w", err)
	}
	return nil
}

func stripExportPrefix(trimmed string) string {
	if len(trimmed) > len("export") && strings.HasPrefix(trimmed, "export") && (trimmed[6] == ' ' || trimmed[6] == '\t') {
		return strings.TrimLeft(trimmed[6:], " \t")
	}
	return trimmed
}

func extractDotEnvLineKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	work := stripExportPrefix(trimmed)
	rawKey, _, hasEq := strings.Cut(work, "=")
	if !hasEq {
		return "", false
	}
	key := strings.TrimSpace(rawKey)
	if !isValidEnvKey(key) {
		return "", false
	}
	return key, true
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isLetter := ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || c == '_'
		isDigit := '0' <= c && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if i > 0 && !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func parseDotEnvValue(raw string) (string, string) {
	val := strings.TrimLeft(raw, " \t")
	if val == "" {
		return "", ""
	}

	switch val[0] {
	case '\'':
		end := strings.IndexByte(val[1:], '\'')
		if end < 0 {
			return "", "unterminated single-quoted value"
		}
		parsed := val[1 : 1+end]
		rest := strings.TrimLeft(val[1+end+1:], " \t")
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", "unexpected characters after single-quoted value"
		}
		return parsed, ""

	case '"':
		var b strings.Builder
		closed := false
		closeIdx := 0
		for i := 1; i < len(val); i++ {
			c := val[i]
			if c == '\\' {
				if i+1 >= len(val) {
					return "", "unterminated double-quoted value"
				}
				i++
				switch val[i] {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"':
					b.WriteByte('"')
				case '\\':
					b.WriteByte('\\')
				default:
					b.WriteByte('\\')
					b.WriteByte(val[i])
				}
				continue
			}
			if c == '"' {
				closed = true
				closeIdx = i
				break
			}
			b.WriteByte(c)
		}
		if !closed {
			return "", "unterminated double-quoted value"
		}
		rest := strings.TrimLeft(val[closeIdx+1:], " \t")
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", "unexpected characters after double-quoted value"
		}
		return b.String(), ""

	default:
		if val[0] == '#' {
			return "", ""
		}
		for i := 1; i < len(val); i++ {
			if val[i] == '#' && (val[i-1] == ' ' || val[i-1] == '\t') {
				val = val[:i]
				break
			}
		}
		return strings.TrimRight(val, " \t"), ""
	}
}

func formatDotEnvAssignment(key, val string) string {
	return key + "=" + formatDotEnvValue(val)
}

func formatDotEnvValue(val string) string {
	if val == "" {
		return ""
	}
	if !needsDotEnvQuoting(val) {
		return val
	}
	var b strings.Builder
	b.Grow(len(val) + 2)
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func needsDotEnvQuoting(val string) bool {
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c <= 0x20 || c >= 0x7f {
			return true
		}
		switch c {
		case '#', '\'', '"', '\\', '$', '`':
			return true
		}
	}
	return false
}

func displaySourcePath(sourcePath string) string {
	if strings.TrimSpace(sourcePath) == "" {
		return ".env"
	}
	return sourcePath
}

func dotEnvSyntaxError(sourcePath string, lineNo int, reason string) error {
	return fmt.Errorf("%w: %s:%d: %s", domain.ErrValidation, displaySourcePath(sourcePath), lineNo, reason)
}
