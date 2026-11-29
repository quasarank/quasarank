package config

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
)

// RedactedValue is the canonical replacement string for scrubbed secrets.
const RedactedValue = "[REDACTED]"

var sensitiveKeyFragments = []string{
	"secret",
	"token",
	"password",
	"api_key",
	"apikey",
	"authorization",
	"master_key",
	"credential",
	"cookie",
	"database_url",
	"jwk",
}

type redactingHandler struct {
	next           slog.Handler
	groupSensitive bool
}

// NewRedactingHandler wraps next so that any log attribute whose key indicates
// a secret (recursively across nested groups and WithAttrs) is replaced with "[REDACTED]".
func NewRedactingHandler(next slog.Handler) slog.Handler {
	if next == nil {
		next = slog.DiscardHandler
	}
	return &redactingHandler{next: next}
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	scrubbed := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		scrubbed.AddAttrs(h.redactAttr(a, h.groupSensitive))
		return true
	})
	return h.next.Handle(ctx, scrubbed)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	scrubbed := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		scrubbed[i] = h.redactAttr(a, h.groupSensitive)
	}
	return &redactingHandler{
		next:           h.next.WithAttrs(scrubbed),
		groupSensitive: h.groupSensitive,
	}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &redactingHandler{
		next:           h.next.WithGroup(name),
		groupSensitive: h.groupSensitive || isSensitiveKey(name),
	}
}

func (h *redactingHandler) redactAttr(a slog.Attr, forceRedact bool) slog.Attr {
	if a.Equal(slog.Attr{}) {
		return a
	}
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return a
	}
	keySensitive := isSensitiveKey(a.Key)

	if a.Value.Kind() == slog.KindGroup {
		if (forceRedact || keySensitive) && a.Key != "" {
			return slog.String(a.Key, RedactedValue)
		}
		children := a.Value.Group()
		scrubbed := make([]slog.Attr, len(children))
		for i, child := range children {
			scrubbed[i] = h.redactAttr(child, forceRedact || keySensitive)
		}
		return slog.Attr{
			Key:   a.Key,
			Value: slog.GroupValue(scrubbed...),
		}
	}

	if forceRedact || keySensitive {
		return slog.String(a.Key, RedactedValue)
	}
	return a
}

func isSensitiveKey(key string) bool {
	if key == "" {
		return false
	}
	normalized := strings.ReplaceAll(strings.ToLower(key), "-", "_")
	for _, frag := range sensitiveKeyFragments {
		if strings.Contains(normalized, frag) {
			return true
		}
	}
	return false
}

// SafeSummary returns a secret-free metadata map suitable for diagnostics and status APIs.
func (c Config) SafeSummary() map[string]any {
	caps := make(map[string]map[string]string, len(c.APISwap.Capabilities))
	for name, slot := range c.APISwap.Capabilities {
		entry := map[string]string{
			"mode": slot.Mode,
		}
		if slot.Endpoint != "" {
			entry["endpoint"] = redactURL(slot.Endpoint)
		}
		caps[name] = entry
	}

	return map[string]any{
		"config_dir":           c.ConfigDir,
		"env_file":             c.EnvFile,
		"env_file_exists":      c.EnvFileExists,
		"data_dir":             c.DataDir,
		"cache_dir":            c.CacheDir,
		"db_provider":          c.EffectiveDBProvider(),
		"sqlite_path":          c.EffectiveSQLitePath(),
		"database_url":         redactURL(c.DatabaseURL),
		"master_key_set":       c.MasterKey != "",
		"db_max_conns":         c.DBMaxConns,
		"format":               c.Format,
		"outbound_egress_mode": c.OutboundEgressMode,
		"server": map[string]any{
			"host":                c.Server.Host,
			"port":                c.Server.Port,
			"oauth_callback_port": c.Server.OAuthCallbackPort,
		},
		"api_swap": map[string]any{
			"base_url":        redactURL(c.APISwap.BaseURL),
			"api_key_set":     c.APISwap.APIKey != "",
			"timeout_ms":      c.APISwap.TimeoutMS,
			"fallback_policy": c.APISwap.FallbackPolicy,
			"capabilities":    caps,
		},
		"external": map[string]any{
			"dataforseo": map[string]any{
				"login_set":    c.External.DataForSEO.Login != "",
				"password_set": c.External.DataForSEO.Password != "",
				"base_url":     redactURL(c.External.DataForSEO.BaseURL),
			},
			"treg": map[string]any{
				"token_set": c.External.Treg.Token != "",
				"base_url":  redactURL(c.External.Treg.BaseURL),
			},
			"openrouter": map[string]any{
				"api_key_set": c.External.OpenRouter.APIKey != "",
				"base_url":    redactURL(c.External.OpenRouter.BaseURL),
				"model":       c.External.OpenRouter.Model,
			},
			"context": map[string]any{
				"api_key_set": c.External.Context.APIKey != "",
			},
			"google_oauth": map[string]any{
				"client_id":         c.External.GoogleOAuth.ClientID,
				"client_secret_set": c.External.GoogleOAuth.ClientSecret != "",
			},
			"pagespeed": map[string]any{
				"api_key_set": c.External.PageSpeed.APIKey != "",
				"endpoint":    redactURL(c.External.PageSpeed.Endpoint),
			},
		},
		"crawler": map[string]any{
			"web_bot_auth_jwk_set":   c.Crawler.WebBotAuthJWK != "",
			"signature_agent_origin": redactURL(c.Crawler.SignatureAgentOrigin),
			"lighthouse_chrome_path": c.Crawler.LighthouseChromePath,
		},
		"mcp": map[string]any{
			"bearer_token_set": c.MCP.BearerToken != "",
		},
		"budget": map[string]any{
			"single_call_usd_limit": c.Budget.SingleCallUSDLimit,
			"daily_usd_limit":       c.Budget.DailyUSDLimit,
		},
	}
}

func redactURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return RedactedValue
	}
	scrubSensitiveQuery(u)
	return u.Redacted()
}

func scrubSensitiveQuery(u *url.URL) {
	if u.RawQuery == "" {
		return
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		u.RawQuery = RedactedValue
		return
	}
	changed := false
	for k := range q {
		if isSensitiveKey(k) {
			q.Set(k, RedactedValue)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
}
