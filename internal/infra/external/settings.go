package external

import (
	"context"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/config"
)

// DefaultOpenRouterModel is the fallback model slug when QUASARANK_OPENROUTER_MODEL is empty.
const DefaultOpenRouterModel = "openai/gpt-5.6-luna"

// RuntimeSettings holds resolved external commercial provider credentials,
// endpoint overrides, and local USD budget guardrails.
// Secret fields must never be logged, persisted in spend_ledger, or echoed in errors.
type RuntimeSettings struct {
	DataForSEOLogin    string  // QUASARANK_DATAFORSEO_LOGIN (plain API login / email — never Base64)
	DataForSEOPassword string  // QUASARANK_DATAFORSEO_PASSWORD (plain API password)
	DataForSEOBaseURL  string  // QUASARANK_DATAFORSEO_BASE_URL ("" -> public DataForSEO API root)
	OpenRouterAPIKey   string  // QUASARANK_OPENROUTER_API_KEY
	OpenRouterBaseURL  string  // QUASARANK_OPENROUTER_BASE_URL (default config.DefaultOpenRouterBaseURL)
	OpenRouterModel    string  // QUASARANK_OPENROUTER_MODEL ("" -> DefaultOpenRouterModel)
	SingleCallUSDLimit float64 // QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT (default 2.00)
	DailyUSDLimit      float64 // QUASARANK_BUDGET_DAILY_USD_LIMIT (default 10.00)
}

// SettingsProvider resolves read-only runtime external settings from configuration.
type SettingsProvider interface {
	ResolveExternalSettings(ctx context.Context) (RuntimeSettings, error)
}

type configSettingsProvider struct {
	settings RuntimeSettings
}

// NewConfigSettingsProvider adapts config.Config into a read-only SettingsProvider.
func NewConfigSettingsProvider(cfg config.Config) SettingsProvider {
	openRouterBaseURL := strings.TrimSpace(cfg.External.OpenRouter.BaseURL)
	if openRouterBaseURL == "" {
		openRouterBaseURL = config.DefaultOpenRouterBaseURL
	}
	openRouterModel := strings.TrimSpace(cfg.External.OpenRouter.Model)
	if openRouterModel == "" {
		openRouterModel = DefaultOpenRouterModel
	}
	return &configSettingsProvider{
		settings: RuntimeSettings{
			DataForSEOLogin:    strings.TrimSpace(cfg.External.DataForSEO.Login),
			DataForSEOPassword: strings.TrimSpace(cfg.External.DataForSEO.Password),
			DataForSEOBaseURL:  strings.TrimSpace(cfg.External.DataForSEO.BaseURL),
			OpenRouterAPIKey:   strings.TrimSpace(cfg.External.OpenRouter.APIKey),
			OpenRouterBaseURL:  openRouterBaseURL,
			OpenRouterModel:    openRouterModel,
			SingleCallUSDLimit: cfg.Budget.SingleCallUSDLimit,
			DailyUSDLimit:      cfg.Budget.DailyUSDLimit,
		},
	}
}

func (p *configSettingsProvider) ResolveExternalSettings(_ context.Context) (RuntimeSettings, error) {
	return p.settings, nil
}

// ValidateDataForSEOLogin enforces that QUASARANK_DATAFORSEO_LOGIN contains a plain API login
// rather than an Authorization header or pre-encoded Base64("login:password") token.
func ValidateDataForSEOLogin(raw string) error {
	return config.ValidateDataForSEOLogin(raw)
}

// ConnectivityCheckResult reports the outcome of a zero-cost external provider self-check.
type ConnectivityCheckResult struct {
	Provider   string         `json:"provider"`
	Configured bool           `json:"configured"`
	OK         bool           `json:"ok"`
	Code       string         `json:"code,omitempty"`
	Message    string         `json:"message,omitempty"`
	LatencyMS  int64          `json:"latency_ms"`
	Detail     map[string]any `json:"detail,omitempty"`
	CheckedAt  time.Time      `json:"checked_at"`
}

// MaskLogin redacts a login or email address for safe UI/API display (for example, "ac***@example.com").
func MaskLogin(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if at := strings.LastIndexByte(trimmed, '@'); at >= 0 {
		local := []rune(trimmed[:at])
		domainPart := trimmed[at+1:]
		switch {
		case len(local) == 0:
			return "***@" + domainPart
		case len(local) <= 2:
			return string(local[:1]) + "***@" + domainPart
		default:
			return string(local[:2]) + "***@" + domainPart
		}
	}
	runes := []rune(trimmed)
	if len(runes) <= 2 {
		return "***"
	}
	return string(runes[:2]) + "***"
}
