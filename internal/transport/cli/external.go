package cli

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

const (
	externalDFSClientTimeout = 180 * time.Second
	externalLLMClientTimeout = 120 * time.Second
)

// externalRuntime holds the Wave 10 external commercial data & LLM gateway collaborators
// shared by `quasarank web` and all DB-backed CLI commands.
type externalRuntime struct {
	settings     external.SettingsProvider
	budgetGuard  *external.BudgetGuard
	dfs          *external.DataForSEOClient
	llm          *external.LLMClient
	serpEnricher *external.LocalSearchDataEnricher
}

func newExternalRuntime(cfg config.Config, bundle *db.Bundle, cache *filecache.Store, deps Deps) externalRuntime {
	settings := external.NewConfigSettingsProvider(cfg)
	budgetGuard := external.NewBudgetGuard(bundle.SpendLedger, settings)

	dfsGeneralNG, _ := buildOutboundNetGuard(cfg, deps.ExternalNetGuard,
		netguard.WithTimeout(externalDFSClientTimeout),
		netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
	)
	dfsLargeNG, _ := buildOutboundNetGuard(cfg, deps.ExternalNetGuard,
		netguard.WithTimeout(externalDFSClientTimeout),
		netguard.WithMaxBodyBytes(external.MaxLargeResponseBytes),
	)
	llmNG, _ := buildOutboundNetGuard(cfg, deps.ExternalNetGuard,
		netguard.WithTimeout(externalLLMClientTimeout),
		netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
	)

	dfs := external.NewDataForSEOClient(settings, budgetGuard, cache,
		external.WithDataForSEONetGuard(dfsGeneralNG),
		external.WithDataForSEOLargeNetGuard(dfsLargeNG),
	)
	llm := external.NewLLMClient(settings, budgetGuard,
		external.WithLLMNetGuard(llmNG),
	)
	serpEnricher := external.NewLocalSearchDataEnricher(dfs, budgetGuard)

	return externalRuntime{
		settings:     settings,
		budgetGuard:  budgetGuard,
		dfs:          dfs,
		llm:          llm,
		serpEnricher: serpEnricher,
	}
}

func collectCLISecrets(cfg config.Config) []string {
	seen := make(map[string]struct{}, 18)
	secrets := make([]string, 0, 18)
	add := func(v string) {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return
		}
		for _, candidate := range []string{
			trimmed,
			url.QueryEscape(trimmed),
			url.PathEscape(trimmed),
		} {
			if candidate == "" {
				continue
			}
			if _, ok := seen[candidate]; ok {
				continue
			}
			seen[candidate] = struct{}{}
			secrets = append(secrets, candidate)
		}
	}
	login := strings.TrimSpace(cfg.External.DataForSEO.Login)
	password := strings.TrimSpace(cfg.External.DataForSEO.Password)
	if login != "" && password != "" {
		pair := []byte(login + ":" + password)
		add(base64.StdEncoding.EncodeToString(pair))
		add(base64.RawStdEncoding.EncodeToString(pair))
	}
	add(login)
	add(password)
	add(cfg.External.OpenRouter.APIKey)

	slices.SortFunc(secrets, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return secrets
}

func sanitizeCLISecrets(cfg config.Config, raw string) string {
	clean := domain.SanitizeNUL(raw)
	if clean == "" {
		return clean
	}
	for _, secret := range collectCLISecrets(cfg) {
		if secret != "" && strings.Contains(clean, secret) {
			clean = strings.ReplaceAll(clean, secret, config.RedactedValue)
		}
	}
	return clean
}

func sanitizeExternalCLIError(cfg config.Config, err error) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	clean := sanitizeCLISecrets(cfg, raw)
	if clean == raw {
		return err
	}
	sentinels := []error{
		domain.ErrValidation,
		domain.ErrExternalNotConfigured,
		domain.ErrExternalAuth,
		domain.ErrExternalBalance,
		domain.ErrExternalRateLimited,
		domain.ErrExternalUnavailable,
		domain.ErrExternalUnsupportedEndpoint,
		domain.ErrInvalidModelName,
		domain.ErrBudgetExceeded,
		domain.ErrEstimateOnly,
		domain.ErrBlockedTarget,
		domain.ErrInvalidResponse,
	}
	for _, s := range sentinels {
		if errors.Is(err, s) {
			return fmt.Errorf("%w: %s", s, sanitizeCLISecrets(cfg, domain.UserMessage(err)))
		}
	}
	return errors.New(clean)
}

func newExternalCmd(deps Deps, gf *globalFlags) *cobra.Command {
	extCmd := &cobra.Command{
		Use:   "external",
		Short: "Inspect external commercial data provider balance and run zero-cost connectivity checks",
	}

	extCmd.AddCommand(
		newExternalBalanceCmd(deps, gf),
		newExternalCheckCmd(deps, gf),
	)
	return extCmd
}

func newExternalBalanceCmd(deps Deps, gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "balance",
		Short: "Fetch live DataForSEO account balance via free /v3/appendix/user_data",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			snap, err := svcs.external.dfs.FetchUserData(ctx)
			if err != nil {
				return sanitizeExternalCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, snap)
			}
			return writeExternalBalanceText(out, snap)
		},
	}
}

func writeExternalBalanceText(w io.Writer, snap external.UserDataSnapshot) error {
	tw := newTabWriter(w)
	rows := [][2]string{
		{"PROVIDER", snap.Provider},
		{"LOGIN", snap.Login},
		{"TIMEZONE", snap.Timezone},
		{"BALANCE_USD", fmt.Sprintf("$%.6f", snap.MoneyBalance)},
		{"TOTAL_DEPOSITED_USD", fmt.Sprintf("$%.6f", snap.MoneyTotal)},
		{"CHECKED_AT", snap.CheckedAt.UTC().Format(time.RFC3339)},
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func newExternalCheckCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var providerFlag string

	cmd := &cobra.Command{
		Use:   "check",
		Short: "Run zero-cost connectivity self-checks for configured external providers",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			provider := strings.ToLower(strings.TrimSpace(providerFlag))
			if provider == "" {
				provider = "all"
			}
			switch provider {
			case "all", "dataforseo", "openrouter":
			default:
				return fmt.Errorf("%w: invalid --provider %q: must be dataforseo, openrouter, or all", domain.ErrValidation, providerFlag)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			checks := make([]external.ConnectivityCheckResult, 0, 2)
			if provider == "all" || provider == "dataforseo" {
				res, err := svcs.external.dfs.CheckConnectivity(ctx)
				if err != nil {
					return sanitizeExternalCLIError(svcs.cfg, err)
				}
				res.Message = sanitizeCLISecrets(svcs.cfg, res.Message)
				checks = append(checks, res)
			}
			if provider == "all" || provider == "openrouter" {
				res, err := svcs.external.llm.CheckConnectivity(ctx)
				if err != nil {
					return sanitizeExternalCLIError(svcs.cfg, err)
				}
				res.Message = sanitizeCLISecrets(svcs.cfg, res.Message)
				checks = append(checks, res)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				if err := writeIndentedJSON(out, map[string]any{"checks": checks}); err != nil {
					return err
				}
			} else {
				if err := writeExternalChecksText(out, checks); err != nil {
					return err
				}
			}

			return sanitizeExternalCLIError(svcs.cfg, evaluateConnectivityChecks(checks))
		},
	}

	cmd.Flags().StringVar(&providerFlag, "provider", "all", "Provider to check: dataforseo, openrouter, or all")
	return cmd
}

func evaluateConnectivityChecks(checks []external.ConnectivityCheckResult) error {
	configuredCount := 0
	var validationErr error
	var connectivityErr error

	for _, c := range checks {
		if !c.Configured {
			continue
		}
		configuredCount++
		if c.OK {
			continue
		}
		switch c.Code {
		case "VALIDATION_ERROR":
			if validationErr == nil {
				validationErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrValidation, c.Provider, c.Message)
			}
		case "EXTERNAL_NOT_CONFIGURED":
			if validationErr == nil {
				validationErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrExternalNotConfigured, c.Provider, c.Message)
			}
		case "EXTERNAL_AUTH_FAILED":
			if connectivityErr == nil {
				connectivityErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrExternalAuth, c.Provider, c.Message)
			}
		case "EXTERNAL_BALANCE_DEPLETED":
			if connectivityErr == nil {
				connectivityErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrExternalBalance, c.Provider, c.Message)
			}
		case "RATE_LIMITED":
			if connectivityErr == nil {
				connectivityErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrExternalRateLimited, c.Provider, c.Message)
			}
		case "ENDPOINT_UNSUPPORTED":
			if connectivityErr == nil {
				connectivityErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrExternalUnsupportedEndpoint, c.Provider, c.Message)
			}
		default:
			if connectivityErr == nil {
				connectivityErr = fmt.Errorf("%w: %s check failed: %s", domain.ErrExternalUnavailable, c.Provider, c.Message)
			}
		}
	}

	if configuredCount == 0 {
		return fmt.Errorf("%w: no requested external providers are configured", domain.ErrExternalNotConfigured)
	}
	if validationErr != nil {
		return validationErr
	}
	return connectivityErr
}

func writeExternalChecksText(w io.Writer, checks []external.ConnectivityCheckResult) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "PROVIDER\tCONFIGURED\tSTATUS\tLATENCY_MS\tDETAIL"); err != nil {
		return err
	}
	for _, c := range checks {
		status := "failed"
		if c.OK {
			status = "ok"
		} else if !c.Configured {
			status = "unconfigured"
		}
		detail := formatConnectivityDetail(c)
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
			c.Provider,
			strconv.FormatBool(c.Configured),
			status,
			c.LatencyMS,
			detail,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func formatConnectivityDetail(c external.ConnectivityCheckResult) string {
	if !c.OK {
		if c.Code != "" && c.Message != "" {
			return c.Code + ": " + c.Message
		}
		if c.Message != "" {
			return c.Message
		}
		if c.Code != "" {
			return c.Code
		}
		return "-"
	}
	if len(c.Detail) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(c.Detail))
	for k := range c.Detail {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, c.Detail[k]))
	}
	return strings.Join(parts, " ")
}
