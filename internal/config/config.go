package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	appDirName = "quasarank"

	DefaultHost                    = "127.0.0.1"
	DefaultPort                    = 7810
	DefaultOAuthCallbackPort       = 7812
	DefaultDBMaxConns        int32 = 10
	MaxDBMaxConns            int32 = 10
	DBProviderSQLite               = "sqlite"
	DBProviderPostgres             = "postgres"
	DefaultSQLiteFilename          = "quasarank.db"
	FormatText                     = "text"
	FormatJSON                     = "json"
	DefaultFormat                  = FormatText
	DefaultAPITimeoutMS            = 15000

	configTierDefault = 0
	configTierDotEnv  = 1
	configTierEnv     = 2
	configTierFlag    = 3

	DefaultOpenRouterBaseURL        = "https://openrouter.ai/api/v1"
	DefaultBudgetSingleCallUSDLimit = 2.0
	DefaultBudgetDailyUSDLimit      = 10.0

	FallbackPolicyFailClosed    = "fail_closed"
	FallbackPolicyFallbackLocal = "fallback_local"

	ModeLocal     = "local"
	ModeStub      = "stub"
	ModeRemoteAPI = "remote_api"

	OutboundEgressStrict       = "strict"
	OutboundEgressLoopbackOnly = "loopback_only"
)

// Config holds the fully resolved runtime configuration.
type Config struct {
	ConfigDir      string
	EnvFile        string
	EnvFileExists  bool
	DataDir        string
	CacheDir       string
	DBProvider     string
	SQLitePath     string
	DatabaseURL    string `json:"-"`
	dbProviderTier int
	dbURLTier      int
	MasterKey      string `json:"-"`
	DBMaxConns     int32
	Format         string
	// OutboundEgressMode selects the outbound network policy: strict or loopback_only.
	OutboundEgressMode string
	Server             ServerConfig
	APISwap            APISwapConfig
	External           ExternalConfig
	Budget             BudgetConfig
	Crawler            CrawlerConfig
	MCP                MCPConfig
}

// MCPConfig holds Model Context Protocol (MCP) server settings.
// An empty BearerToken leaves the loopback-only /mcp endpoint unauthenticated.
type MCPConfig struct {
	BearerToken string `json:"-"`
}

// MCP bearer token length bounds (inclusive) for a non-empty mcp.bearer_token.
const (
	MinMCPBearerTokenLen = 32
	MaxMCPBearerTokenLen = 512
)

// ErrInvalidMCPBearerToken reports a non-empty mcp.bearer_token outside the allowed length or
// RFC 6750 token68 character set. Its message is static and never echoes the token.
var ErrInvalidMCPBearerToken = errors.New("mcp.bearer_token must be 32-512 characters from [A-Za-z0-9._~+/=-]")

// ValidateMCPBearerToken accepts "" (unset) or a token of MinMCPBearerTokenLen..MaxMCPBearerTokenLen
// bytes drawn from the RFC 6750 token68 alphabet. Errors never echo the input.
func ValidateMCPBearerToken(token string) error {
	if token == "" {
		return nil
	}
	if len(token) < MinMCPBearerTokenLen || len(token) > MaxMCPBearerTokenLen {
		return ErrInvalidMCPBearerToken
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		case c == '.', c == '_', c == '~', c == '+', c == '/', c == '=', c == '-':
		default:
			return ErrInvalidMCPBearerToken
		}
	}
	return nil
}

// CrawlerConfig holds site-audit crawler identity and Lighthouse runtime settings.
// SignatureAgentOrigin defaults to "" and is never hardcoded to any vendor domain.
type CrawlerConfig struct {
	WebBotAuthJWK        string `json:"-"`
	SignatureAgentOrigin string
	LighthouseChromePath string
}

// ServerConfig configures local loopback HTTP listeners.
type ServerConfig struct {
	Host              string
	Port              int
	OAuthCallbackPort int
}

// APISwapConfig configures placeholder API slot routing and external endpoints.
type APISwapConfig struct {
	BaseURL        string
	APIKey         string `json:"-"`
	TimeoutMS      int
	FallbackPolicy string
	Capabilities   map[string]CapabilitySlotConfig
}

// CapabilitySlotConfig selects the mode and optional endpoint override for one capability slot.
type CapabilitySlotConfig struct {
	Mode     string
	Endpoint string
}

// ExternalConfig holds optional external provider credentials and endpoints configured via .env or env.
type ExternalConfig struct {
	DataForSEO  DataForSEOConfig
	Treg        TregConfig
	OpenRouter  OpenRouterConfig
	Context     ContextAPIConfig
	GoogleOAuth GoogleOAuthConfig
	PageSpeed   PageSpeedConfig
}

// PageSpeedConfig holds Google PageSpeed Insights API credentials.
type PageSpeedConfig struct {
	APIKey string `json:"-"`
	// Endpoint overrides the runPagespeed URL; empty selects the public default.
	Endpoint string
}

// DataForSEOConfig holds DataForSEO API credentials.
type DataForSEOConfig struct {
	Login    string `json:"-"`
	Password string `json:"-"`
	// BaseURL overrides the API root; empty selects the public default.
	BaseURL string
}

// TregConfig holds treg.to API credentials.
type TregConfig struct {
	Token string `json:"-"`
	// BaseURL overrides the relay root; empty selects the public default.
	BaseURL string
}

// OpenRouterConfig holds OpenRouter LLM gateway configuration.
type OpenRouterConfig struct {
	APIKey  string `json:"-"`
	BaseURL string
	Model   string
}

// ContextAPIConfig holds Context.dev API credentials.
type ContextAPIConfig struct {
	APIKey string `json:"-"`
}

// GoogleOAuthConfig holds Google OAuth client credentials.
type GoogleOAuthConfig struct {
	ClientID     string
	ClientSecret string `json:"-"`
}

// BudgetConfig holds local USD spend guardrails.
type BudgetConfig struct {
	SingleCallUSDLimit float64
	DailyUSDLimit      float64
}

// FlagOverrides carries explicit CLI flag overrides (highest precedence).
type FlagOverrides struct {
	DataDir           *string
	CacheDir          *string
	EnvFile           *string
	DBProvider        *string
	SQLitePath        *string
	DatabaseURL       *string
	DBMaxConns        *int32
	Format            *string
	Host              *string
	Port              *int
	OAuthCallbackPort *int
	APIBaseURL        *string
	APIKey            *string
	APITimeoutMS      *int
	APIFallbackPolicy *string
}

// EffectiveDBProvider returns the resolved database backend ("sqlite" or "postgres")
// according to the tier-aware precedence between DBProvider and DatabaseURL.
func (c Config) EffectiveDBProvider() string {
	provider := strings.ToLower(strings.TrimSpace(c.DBProvider))
	hasURL := strings.TrimSpace(c.DatabaseURL) != ""
	switch provider {
	case DBProviderPostgres:
		return DBProviderPostgres
	case DBProviderSQLite:
		if hasURL && c.dbURLTier > c.dbProviderTier {
			return DBProviderPostgres
		}
		return DBProviderSQLite
	default:
		if hasURL {
			return DBProviderPostgres
		}
		return DBProviderSQLite
	}
}

// EffectiveSQLitePath returns the resolved SQLite database file path.
// When SQLitePath is non-empty, it returns the trimmed, home-expanded override;
// otherwise it returns filepath.Join(c.DataDir, DefaultSQLiteFilename).
func (c Config) EffectiveSQLitePath() string {
	if trimmed := strings.TrimSpace(c.SQLitePath); trimmed != "" {
		return expandHome(trimmed)
	}
	return filepath.Join(c.DataDir, DefaultSQLiteFilename)
}

// DefaultConfigDir returns the XDG configuration directory for Quasarank:
// $XDG_CONFIG_HOME/quasarank when XDG_CONFIG_HOME is non-empty, else os.UserConfigDir()/quasarank.
func DefaultConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" {
		return filepath.Join(expandHome(v), appDirName)
	}
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, appDirName)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".config", appDirName)
	}
	return filepath.Join(".config", appDirName)
}

// DefaultDataDir returns the XDG runtime data directory for Quasarank:
// $XDG_DATA_HOME/quasarank when XDG_DATA_HOME is non-empty, else ~/.local/share/quasarank on Unix
// (or os.UserConfigDir()/quasarank/data on Windows).
func DefaultDataDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" {
		return filepath.Join(expandHome(v), appDirName)
	}
	if runtime.GOOS == "windows" {
		if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
			return filepath.Join(dir, appDirName, "data")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".local", "share", appDirName)
	}
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, appDirName, "data")
	}
	return filepath.Join(".local", "share", appDirName)
}

// DefaultCacheDir returns the XDG cache directory for Quasarank:
// $XDG_CACHE_HOME/quasarank when XDG_CACHE_HOME is non-empty, else os.UserCacheDir()/quasarank.
func DefaultCacheDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); v != "" {
		return filepath.Join(expandHome(v), appDirName)
	}
	if dir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, appDirName)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".cache", appDirName)
	}
	return filepath.Join(".cache", appDirName)
}

// DefaultEnvFile returns the canonical XDG .env path (~/.config/quasarank/.env on Linux).
func DefaultEnvFile() string {
	return filepath.Join(DefaultConfigDir(), ".env")
}

// DefaultConfig returns the baseline standalone configuration.
func DefaultConfig() Config {
	configDir := DefaultConfigDir()
	return Config{
		ConfigDir:  configDir,
		EnvFile:    filepath.Join(configDir, ".env"),
		DataDir:    DefaultDataDir(),
		CacheDir:   DefaultCacheDir(),
		DBMaxConns: DefaultDBMaxConns,
		Format:     DefaultFormat,

		OutboundEgressMode: OutboundEgressStrict,
		Server: ServerConfig{
			Host:              DefaultHost,
			Port:              DefaultPort,
			OAuthCallbackPort: DefaultOAuthCallbackPort,
		},
		APISwap: APISwapConfig{
			TimeoutMS:      DefaultAPITimeoutMS,
			FallbackPolicy: FallbackPolicyFailClosed,
			Capabilities:   defaultCapabilities(),
		},
		External: ExternalConfig{
			OpenRouter: OpenRouterConfig{
				BaseURL: DefaultOpenRouterBaseURL,
			},
		},
		Budget: BudgetConfig{
			SingleCallUSDLimit: DefaultBudgetSingleCallUSDLimit,
			DailyUSDLimit:      DefaultBudgetDailyUSDLimit,
		},
	}
}

// DefaultCapabilities returns a fresh copy of the default 6-slot placeholder capability modes.
func DefaultCapabilities() map[string]CapabilitySlotConfig {
	return defaultCapabilities()
}

func defaultCapabilities() map[string]CapabilitySlotConfig {
	return map[string]CapabilitySlotConfig{
		"audit.page_analyzer_ext":    {Mode: ModeStub},
		"search.opportunity_scorer":  {Mode: ModeLocal},
		"ai_visibility.evaluator":    {Mode: ModeLocal},
		"content.semantic_processor": {Mode: ModeStub},
		"data.serp_enrichment":       {Mode: ModeLocal},
		"data.js_renderer":           {Mode: ModeLocal},
	}
}

// ResolveEnvFile resolves the target .env file path and whether it was explicitly selected via
// CLI flags or process environment variables (CLI flag > Process ENV > XDG default).
// An explicit flag or non-empty process env value that trims to empty fails closed with
// domain.ErrValidation.
func ResolveEnvFile(flags FlagOverrides) (path string, explicit bool, err error) {
	if flags.EnvFile != nil {
		trimmed := strings.TrimSpace(*flags.EnvFile)
		if trimmed == "" {
			return "", false, fmt.Errorf("%w: env_file flag must not be blank", domain.ErrValidation)
		}
		return expandHome(trimmed), true, nil
	}
	if v, set := LookupProcessEnv("QUASARANK_ENV_FILE"); set && v != "" {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return "", false, fmt.Errorf("%w: QUASARANK_ENV_FILE must not be blank", domain.ErrValidation)
		}
		return expandHome(trimmed), true, nil
	}
	return DefaultEnvFile(), false, nil
}

// Load resolves configuration with strict precedence:
// CLI Flags > Process ENV > .env file > Defaults.
// During go test (testing.Testing() == true), the implicit host DefaultEnvFile() is skipped
// unless an explicit env file is passed via FlagOverrides.EnvFile or QUASARANK_ENV_FILE.
func Load(flags FlagOverrides) (Config, error) {
	cfg := DefaultConfig()

	envFile, explicitEnvFile, err := ResolveEnvFile(flags)
	if err != nil {
		return Config{}, err
	}
	cfg.EnvFile = envFile

	var dotEnv map[string]string
	if explicitEnvFile || !testing.Testing() {
		values, exists, err := LoadDotEnvFile(envFile)
		if err != nil {
			return Config{}, err
		}
		if !exists && explicitEnvFile {
			return Config{}, fmt.Errorf("%w: read env file %s: %w", domain.ErrValidation, envFile, os.ErrNotExist)
		}
		cfg.EnvFileExists = exists
		dotEnv = values
	}

	if err := applyTieredEnv(&cfg, dotEnv, flags); err != nil {
		return Config{}, err
	}

	applyFlagOverrides(&cfg, flags)

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// resolveTieredWithTier enforces tier precedence (Process ENV > .env),
// returning the winning tier alongside the non-empty value.
func resolveTieredWithTier(dotEnv map[string]string, key string) (value string, tier int) {
	if v, set := LookupProcessEnv(key); set && v != "" {
		return v, configTierEnv
	}
	if v, set := LookupDotEnv(dotEnv, key); set && v != "" {
		return v, configTierDotEnv
	}
	return "", configTierDefault
}

// resolveTiered enforces tier precedence (Process ENV > .env).
func resolveTiered(dotEnv map[string]string, key string) string {
	v, _ := resolveTieredWithTier(dotEnv, key)
	return v
}

func resolveDirOption(flagVal *string, flagLabel string, dotEnv map[string]string, key string) (string, bool, error) {
	if flagVal != nil {
		trimmed := strings.TrimSpace(*flagVal)
		if trimmed == "" {
			return "", false, fmt.Errorf("%w: %s flag must not be blank", domain.ErrValidation, flagLabel)
		}
		return expandHome(trimmed), true, nil
	}
	if v := resolveTiered(dotEnv, key); v != "" {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return "", false, fmt.Errorf("%w: %s must not be blank", domain.ErrValidation, key)
		}
		return expandHome(trimmed), true, nil
	}
	return "", false, nil
}

func applyTieredEnv(cfg *Config, dotEnv map[string]string, flags FlagOverrides) error {
	dataDir, dataDirExplicit, err := resolveDirOption(flags.DataDir, "data_dir", dotEnv, "QUASARANK_DATA_DIR")
	if err != nil {
		return err
	}
	if dataDirExplicit {
		cfg.DataDir = dataDir
	}

	cacheDir, cacheDirExplicit, err := resolveDirOption(flags.CacheDir, "cache_dir", dotEnv, "QUASARANK_CACHE_DIR")
	if err != nil {
		return err
	}
	if cacheDirExplicit {
		cfg.CacheDir = cacheDir
	} else if dataDirExplicit {
		cfg.CacheDir = filepath.Join(cfg.DataDir, "cache")
	}

	sqlitePath, sqlitePathExplicit, err := resolveDirOption(flags.SQLitePath, "sqlite_path", dotEnv, "QUASARANK_SQLITE_PATH")
	if err != nil {
		return err
	}
	if sqlitePathExplicit {
		cfg.SQLitePath = sqlitePath
	}

	if v := resolveTiered(dotEnv, "QUASARANK_HOST"); v != "" {
		cfg.Server.Host = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_PORT"); v != "" {
		port, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid QUASARANK_PORT %q: %w", v, err)
		}
		cfg.Server.Port = port
	}
	if v := resolveTiered(dotEnv, "QUASARANK_OAUTH_CALLBACK_PORT"); v != "" {
		port, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid QUASARANK_OAUTH_CALLBACK_PORT %q: %w", v, err)
		}
		cfg.Server.OAuthCallbackPort = port
	}
	if v, tier := resolveTieredWithTier(dotEnv, "QUASARANK_DB_PROVIDER"); v != "" {
		if strings.TrimSpace(v) == "" && flags.DBProvider == nil {
			return fmt.Errorf("%w: QUASARANK_DB_PROVIDER must not be blank", domain.ErrValidation)
		}
		cfg.DBProvider = v
		cfg.dbProviderTier = tier
	}
	if v, tier := resolveTieredWithTier(dotEnv, "QUASARANK_DATABASE_URL"); v != "" {
		cfg.DatabaseURL = v
		cfg.dbURLTier = tier
	}
	if v := resolveTiered(dotEnv, "QUASARANK_MASTER_KEY"); v != "" {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return errors.New("invalid QUASARANK_MASTER_KEY: must not be blank")
		}
		if _, err := parseMasterKey(trimmed); err != nil {
			return fmt.Errorf("invalid QUASARANK_MASTER_KEY: %w", err)
		}
		cfg.MasterKey = trimmed
	}
	if v := resolveTiered(dotEnv, "QUASARANK_DB_MAX_CONNS"); v != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 32)
		if err != nil {
			return fmt.Errorf("invalid QUASARANK_DB_MAX_CONNS %q: %w", v, err)
		}
		cfg.DBMaxConns = int32(n)
	}
	if v := resolveTiered(dotEnv, "QUASARANK_FORMAT"); v != "" {
		cfg.Format = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_OUTBOUND_EGRESS_MODE"); v != "" {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: QUASARANK_OUTBOUND_EGRESS_MODE must not be blank", domain.ErrValidation)
		}
		cfg.OutboundEgressMode = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_PAGESPEED_ENDPOINT"); v != "" {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: QUASARANK_PAGESPEED_ENDPOINT must not be blank", domain.ErrValidation)
		}
		cfg.External.PageSpeed.Endpoint = strings.TrimSpace(v)
	}
	if v := resolveTiered(dotEnv, "QUASARANK_DATAFORSEO_BASE_URL"); v != "" {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: QUASARANK_DATAFORSEO_BASE_URL must not be blank", domain.ErrValidation)
		}
		cfg.External.DataForSEO.BaseURL = strings.TrimSpace(v)
	}
	if v := resolveTiered(dotEnv, "QUASARANK_TREG_BASE_URL"); v != "" {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: QUASARANK_TREG_BASE_URL must not be blank", domain.ErrValidation)
		}
		cfg.External.Treg.BaseURL = strings.TrimSpace(v)
	}
	if v := resolveTiered(dotEnv, "QUASARANK_API_BASE_URL"); v != "" {
		cfg.APISwap.BaseURL = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_API_KEY"); v != "" {
		cfg.APISwap.APIKey = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_API_TIMEOUT_MS"); v != "" {
		ms, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid QUASARANK_API_TIMEOUT_MS %q: %w", v, err)
		}
		cfg.APISwap.TimeoutMS = ms
	}
	if v := resolveTiered(dotEnv, "QUASARANK_API_FALLBACK_POLICY"); v != "" {
		cfg.APISwap.FallbackPolicy = v
	}

	if v := resolveTiered(dotEnv, "QUASARANK_DATAFORSEO_LOGIN"); v != "" {
		cfg.External.DataForSEO.Login = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_DATAFORSEO_PASSWORD"); v != "" {
		cfg.External.DataForSEO.Password = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_TREG_TOKEN"); v != "" {
		cfg.External.Treg.Token = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_OPENROUTER_API_KEY"); v != "" {
		cfg.External.OpenRouter.APIKey = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_OPENROUTER_BASE_URL"); v != "" {
		cfg.External.OpenRouter.BaseURL = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_OPENROUTER_MODEL"); v != "" {
		cfg.External.OpenRouter.Model = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_CONTEXT_API_KEY"); v != "" {
		cfg.External.Context.APIKey = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_GOOGLE_OAUTH_CLIENT_ID"); v != "" {
		cfg.External.GoogleOAuth.ClientID = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_GOOGLE_OAUTH_CLIENT_SECRET"); v != "" {
		cfg.External.GoogleOAuth.ClientSecret = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_PAGESPEED_API_KEY"); v != "" {
		cfg.External.PageSpeed.APIKey = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_WEB_BOT_AUTH_JWK"); v != "" {
		cfg.Crawler.WebBotAuthJWK = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_WEB_BOT_AUTH_ORIGIN"); v != "" {
		cfg.Crawler.SignatureAgentOrigin = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_LIGHTHOUSE_CHROME_PATH"); v != "" {
		cfg.Crawler.LighthouseChromePath = v
	}
	if v := resolveTiered(dotEnv, "QUASARANK_MCP_BEARER_TOKEN"); v != "" {
		token := strings.TrimSpace(v)
		if token == "" {
			// A set-but-blank variable must fail closed instead of silently disabling MCP auth.
			return fmt.Errorf("invalid QUASARANK_MCP_BEARER_TOKEN: %w", ErrInvalidMCPBearerToken)
		}
		cfg.MCP.BearerToken = token
	}
	if v := resolveTiered(dotEnv, "QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT"); v != "" {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Errorf("invalid QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT %q: %w", v, err)
		}
		cfg.Budget.SingleCallUSDLimit = f
	}
	if v := resolveTiered(dotEnv, "QUASARANK_BUDGET_DAILY_USD_LIMIT"); v != "" {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Errorf("invalid QUASARANK_BUDGET_DAILY_USD_LIMIT %q: %w", v, err)
		}
		cfg.Budget.DailyUSDLimit = f
	}

	slotNames := make([]string, 0, len(cfg.APISwap.Capabilities))
	for name := range cfg.APISwap.Capabilities {
		slotNames = append(slotNames, name)
	}
	slices.Sort(slotNames)

	for _, slotName := range slotNames {
		prefix := "QUASARANK_API_CAP_" + slotToEnvToken(slotName)
		slot := cfg.APISwap.Capabilities[slotName]
		if v := resolveTiered(dotEnv, prefix+"_MODE"); v != "" {
			slot.Mode = v
		}
		if v := resolveTiered(dotEnv, prefix+"_ENDPOINT"); v != "" {
			slot.Endpoint = v
		}
		cfg.APISwap.Capabilities[slotName] = slot
	}
	return nil
}

func applyFlagOverrides(cfg *Config, flags FlagOverrides) {
	if flags.DBProvider != nil {
		cfg.DBProvider = *flags.DBProvider
		cfg.dbProviderTier = configTierFlag
	}
	if flags.DatabaseURL != nil {
		cfg.DatabaseURL = *flags.DatabaseURL
		if *flags.DatabaseURL == "" {
			cfg.dbURLTier = configTierDefault
		} else {
			cfg.dbURLTier = configTierFlag
		}
	}
	if flags.DBMaxConns != nil {
		cfg.DBMaxConns = *flags.DBMaxConns
	}
	if flags.Format != nil {
		cfg.Format = *flags.Format
	}
	if flags.Host != nil {
		cfg.Server.Host = *flags.Host
	}
	if flags.Port != nil {
		cfg.Server.Port = *flags.Port
	}
	if flags.OAuthCallbackPort != nil {
		cfg.Server.OAuthCallbackPort = *flags.OAuthCallbackPort
	}
	if flags.APIBaseURL != nil {
		cfg.APISwap.BaseURL = *flags.APIBaseURL
	}
	if flags.APIKey != nil {
		cfg.APISwap.APIKey = *flags.APIKey
	}
	if flags.APITimeoutMS != nil {
		cfg.APISwap.TimeoutMS = *flags.APITimeoutMS
	}
	if flags.APIFallbackPolicy != nil {
		cfg.APISwap.FallbackPolicy = *flags.APIFallbackPolicy
	}
}

// Validate enforces runtime invariants and normalizes canonical fields on the resolved configuration.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config must not be nil")
	}
	if c.DBProvider != "" || c.dbProviderTier > configTierDefault {
		normalizedProvider := strings.ToLower(strings.TrimSpace(c.DBProvider))
		switch normalizedProvider {
		case DBProviderSQLite, DBProviderPostgres:
			c.DBProvider = normalizedProvider
		case "":
			return fmt.Errorf("%w: db_provider must not be blank", domain.ErrValidation)
		default:
			return fmt.Errorf("%w: db_provider must be %q or %q, got %q", domain.ErrValidation, DBProviderSQLite, DBProviderPostgres, c.DBProvider)
		}
	}
	if c.SQLitePath != "" {
		trimmedPath := strings.TrimSpace(c.SQLitePath)
		if trimmedPath == "" {
			return fmt.Errorf("%w: sqlite_path must not be blank", domain.ErrValidation)
		}
		c.SQLitePath = expandHome(trimmedPath)
	}
	if c.DatabaseURL != "" {
		trimmedURL := strings.TrimSpace(c.DatabaseURL)
		if trimmedURL == "" {
			return fmt.Errorf("%w: database_url must not be blank", domain.ErrValidation)
		}
		c.DatabaseURL = trimmedURL
	}
	if c.DBProvider == DBProviderSQLite && c.DatabaseURL != "" && c.dbProviderTier == c.dbURLTier {
		return fmt.Errorf("%w: db_provider %q conflicts with database_url at the same configuration tier", domain.ErrValidation, DBProviderSQLite)
	}
	if c.EffectiveDBProvider() == DBProviderPostgres {
		if c.DatabaseURL == "" {
			return fmt.Errorf("%w: db_provider %q requires a postgres:// or postgresql:// database_url", domain.ErrValidation, DBProviderPostgres)
		}
		if !isPostgresURL(c.DatabaseURL) {
			return fmt.Errorf("%w: database_url must use a postgres:// or postgresql:// scheme (for SQLite, use QUASARANK_SQLITE_PATH)", domain.ErrValidation)
		}
	}
	if c.DBMaxConns < 1 || c.DBMaxConns > MaxDBMaxConns {
		return fmt.Errorf("db_max_conns must be between 1 and %d, got %d", MaxDBMaxConns, c.DBMaxConns)
	}
	normalizedFormat := strings.ToLower(strings.TrimSpace(c.Format))
	switch normalizedFormat {
	case FormatText, FormatJSON:
		c.Format = normalizedFormat
	default:
		return fmt.Errorf("format must be %q or %q, got %q", FormatText, FormatJSON, c.Format)
	}
	normalizedMode := strings.ToLower(strings.TrimSpace(c.OutboundEgressMode))
	switch normalizedMode {
	case OutboundEgressStrict, OutboundEgressLoopbackOnly:
		c.OutboundEgressMode = normalizedMode
	default:
		return fmt.Errorf("%w: outbound_egress_mode must be %q or %q, got %q", domain.ErrValidation, OutboundEgressStrict, OutboundEgressLoopbackOnly, c.OutboundEgressMode)
	}
	endpoints := []struct {
		field string
		dst   *string
	}{
		{"external.pagespeed.endpoint", &c.External.PageSpeed.Endpoint},
		{"external.dataforseo.base_url", &c.External.DataForSEO.BaseURL},
		{"external.treg.base_url", &c.External.Treg.BaseURL},
	}
	for _, e := range endpoints {
		normalized, err := normalizeEndpointOverride(e.field, *e.dst)
		if err != nil {
			return err
		}
		*e.dst = normalized
	}
	if strings.TrimSpace(c.Server.Host) == "" {
		return errors.New("server.host must not be empty")
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}
	if c.Server.OAuthCallbackPort < 1 || c.Server.OAuthCallbackPort > 65535 {
		return fmt.Errorf("server.oauth_callback_port must be between 1 and 65535, got %d", c.Server.OAuthCallbackPort)
	}
	if c.APISwap.TimeoutMS < 1 {
		return fmt.Errorf("api_swap.timeout_ms must be positive, got %d", c.APISwap.TimeoutMS)
	}
	switch c.APISwap.FallbackPolicy {
	case FallbackPolicyFailClosed, FallbackPolicyFallbackLocal:
	default:
		return fmt.Errorf("api_swap.fallback_policy must be %q or %q, got %q", FallbackPolicyFailClosed, FallbackPolicyFallbackLocal, c.APISwap.FallbackPolicy)
	}

	slotNames := make([]string, 0, len(c.APISwap.Capabilities))
	for name := range c.APISwap.Capabilities {
		slotNames = append(slotNames, name)
	}
	slices.Sort(slotNames)

	for _, name := range slotNames {
		mode := c.APISwap.Capabilities[name].Mode
		switch mode {
		case ModeLocal, ModeStub, ModeRemoteAPI:
		default:
			return fmt.Errorf("api_swap.capabilities.%s.mode must be %q, %q, or %q, got %q", name, ModeLocal, ModeStub, ModeRemoteAPI, mode)
		}
	}
	if math.IsNaN(c.Budget.SingleCallUSDLimit) || math.IsInf(c.Budget.SingleCallUSDLimit, 0) || c.Budget.SingleCallUSDLimit < 0 {
		return fmt.Errorf("budget.single_call_usd_limit must be >= 0, got %v", c.Budget.SingleCallUSDLimit)
	}
	if math.IsNaN(c.Budget.DailyUSDLimit) || math.IsInf(c.Budget.DailyUSDLimit, 0) || c.Budget.DailyUSDLimit < 0 {
		return fmt.Errorf("budget.daily_usd_limit must be >= 0, got %v", c.Budget.DailyUSDLimit)
	}
	if c.MasterKey != "" {
		trimmed := strings.TrimSpace(c.MasterKey)
		if trimmed == "" {
			return errors.New("master_key must not be blank")
		}
		if _, err := parseMasterKey(trimmed); err != nil {
			return fmt.Errorf("master_key: %w", err)
		}
		c.MasterKey = trimmed
	}
	// crawler.web_bot_auth_jwk is intentionally not validated here: a malformed JWK must never
	// crash startup; the Web Bot Auth signer logs a redacted warning and crawls unsigned instead.
	origin, err := NormalizeHTTPSOrigin(c.Crawler.SignatureAgentOrigin)
	if err != nil {
		return fmt.Errorf("crawler.signature_agent_origin %w", err)
	}
	c.Crawler.SignatureAgentOrigin = origin
	// Unlike the crawler JWK, an invalid MCP bearer token fails startup closed.
	return ValidateMCPBearerToken(c.MCP.BearerToken)
}

// ErrInvalidHTTPSOrigin reports a crawler.signature_agent_origin that is not a bare HTTPS origin.
// Its message never echoes the raw input, which may carry userinfo credentials.
var ErrInvalidHTTPSOrigin = errors.New("must be an https origin of the form https://<host>[:port] without userinfo, path, query, or fragment")

// NormalizeHTTPSOrigin canonicalizes an optional HTTPS origin. Empty input yields "".
// Non-empty input must be https://<host>[:port] with an empty or "/" path, no query,
// no fragment, and no userinfo; the result is lowercased without a trailing slash.
func NormalizeHTTPSOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "?#") {
		return "", ErrInvalidHTTPSOrigin
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil {
		return "", ErrInvalidHTTPSOrigin
	}
	if (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return "", ErrInvalidHTTPSOrigin
	}
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", ErrInvalidHTTPSOrigin
	}
	// The origin is emitted inside an RFC 8941 sf-string (Signature-Agent), which admits
	// only printable ASCII; IDN hosts must be configured in punycode (xn--) form.
	for i := 0; i < len(u.Host); i++ {
		if c := u.Host[i]; c < 0x21 || c > 0x7e {
			return "", ErrInvalidHTTPSOrigin
		}
	}
	if port := u.Port(); port != "" {
		n, convErr := strconv.Atoi(port)
		if convErr != nil || n < 1 || n > 65535 {
			return "", ErrInvalidHTTPSOrigin
		}
	}
	return "https://" + strings.ToLower(u.Host), nil
}

func slotToEnvToken(slot string) string {
	r := strings.NewReplacer(".", "_", "-", "_")
	return strings.ToUpper(r.Replace(slot))
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return path
		}
		if path == "~" {
			return home
		}
		return filepath.Join(home, path[2:])
	}
	return path
}

// ErrInvalidEndpointURL reports a vendor endpoint override that is not a plain http or https URL.
// Its message never echoes the raw input, which may carry credentials.
var ErrInvalidEndpointURL = errors.New("must be an http or https URL with a host and without userinfo, query, or fragment")

// normalizeEndpointOverride trims an optional vendor endpoint override. Empty input yields "".
func normalizeEndpointOverride(field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	invalid := fmt.Errorf("%w: %s %w", domain.ErrValidation, field, ErrInvalidEndpointURL)
	if strings.ContainsAny(trimmed, "?#") || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", invalid
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", invalid
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", invalid
	}
	if u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return "", invalid
	}
	return trimmed, nil
}

func isPostgresURL(raw string) bool {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "postgres://") && !strings.HasPrefix(lower, "postgresql://") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return false
	}
	return u.Host != "" || u.Path != "" || u.RawQuery != ""
}
