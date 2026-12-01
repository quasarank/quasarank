package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	defaultCLILedgerLimit = 50
	maxCLILedgerLimit     = 200
)

// CostControlFlags binds reusable --estimate-only and --max-cost-usd flags for paid CLI commands.
type CostControlFlags struct {
	EstimateOnly bool
	MaxCostUSD   float64
}

// AddCostControlFlags attaches --estimate-only and --max-cost-usd flags onto cmd.
func AddCostControlFlags(cmd *cobra.Command) *CostControlFlags {
	f := &CostControlFlags{}
	flags := cmd.Flags()
	flags.BoolVar(&f.EstimateOnly, "estimate-only", false, "Estimate USD cost and budget headroom without making outbound paid calls")
	flags.Float64Var(&f.MaxCostUSD, "max-cost-usd", 0, "Per-invocation USD ceiling tightening the configured single-call limit")
	return f
}

// Apply attaches the parsed cost-control flags onto ctx as external.CallOptions.
func (f *CostControlFlags) Apply(ctx context.Context, cmd *cobra.Command) (context.Context, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if f == nil {
		return ctx, nil
	}

	opts := external.CallOptionsFromContext(ctx)
	if f.EstimateOnly {
		opts.EstimateOnly = true
	}

	maxCostSet := cmd != nil && cmd.Flags().Changed("max-cost-usd")
	if maxCostSet || f.MaxCostUSD < 0 || math.IsNaN(f.MaxCostUSD) || math.IsInf(f.MaxCostUSD, 0) {
		if math.IsNaN(f.MaxCostUSD) || math.IsInf(f.MaxCostUSD, 0) || f.MaxCostUSD < 0 {
			return nil, fmt.Errorf("%w: --max-cost-usd must be a non-negative finite USD amount", domain.ErrValidation)
		}
		if maxCostSet {
			v := f.MaxCostUSD
			opts.MaxCostUSD = &v
		}
	}

	return external.WithCallOptions(ctx, opts), nil
}

// HandleCostControlResult handles ErrEstimateOnly (printing a standardized dry-run summary
// with zero docs footers and returning nil for exit 0) and ErrBudgetExceeded (returning the
// budget error so ExitCode maps it to exit 4).
func HandleCostControlResult(cmd *cobra.Command, format string, err error) (handled bool, outErr error) {
	if err == nil {
		return false, nil
	}

	var out io.Writer = io.Discard
	if cmd != nil {
		out = cmd.OutOrStdout()
	}

	var estErr *external.EstimateOnlyError
	if errors.As(err, &estErr) {
		normFmt := strings.ToLower(strings.TrimSpace(format))
		if normFmt == "" {
			normFmt = config.FormatText
		}
		if normFmt == config.FormatJSON {
			return true, writeIndentedJSON(out, estErr.Estimate)
		}
		return true, writeCostEstimateText(out, estErr.Estimate)
	}
	if errors.Is(err, domain.ErrEstimateOnly) {
		normFmt := strings.ToLower(strings.TrimSpace(format))
		if normFmt == config.FormatJSON {
			return true, writeIndentedJSON(out, map[string]any{
				"estimate_only": true,
				"message":       domain.UserMessage(err),
			})
		}
		_, writeErr := fmt.Fprintf(out, "ESTIMATE_ONLY:\ttrue\nMESSAGE:\t%s\n", domain.UserMessage(err))
		return true, writeErr
	}
	if errors.Is(err, domain.ErrBudgetExceeded) {
		return true, err
	}
	return false, err
}

func writeCostEstimateText(w io.Writer, rep external.CostEstimateReport) error {
	tw := newTabWriter(w)
	rows := [][2]string{
		{"ESTIMATE_ONLY", "true"},
		{"OPERATION", rep.Operation},
	}
	if rep.Provider != "" {
		rows = append(rows, [2]string{"PROVIDER", rep.Provider})
	}
	if rep.Endpoint != "" {
		rows = append(rows, [2]string{"ENDPOINT", rep.Endpoint})
	}
	rows = append(rows,
		[2]string{"ESTIMATED_USD", fmt.Sprintf("$%.6f", rep.EstimatedUSD)},
		[2]string{"SINGLE_CALL_LIMIT_USD", fmt.Sprintf("$%.6f", rep.SingleCallLimitUSD)},
		[2]string{"DAILY_LIMIT_USD", fmt.Sprintf("$%.6f", rep.DailyLimitUSD)},
		[2]string{"TODAY_SPEND_USD", fmt.Sprintf("$%.6f", rep.TodaySpendUSD)},
		[2]string{"REMAINING_DAILY_USD", fmt.Sprintf("$%.6f", rep.RemainingDailyUSD)},
		[2]string{"WOULD_EXCEED_SINGLE_CALL", strconv.FormatBool(rep.WouldExceedSingleCall)},
		[2]string{"WOULD_EXCEED_DAILY", strconv.FormatBool(rep.WouldExceedDaily)},
	)
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s:\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func newBudgetCmd(deps Deps, gf *globalFlags) *cobra.Command {
	budgetCmd := &cobra.Command{
		Use:   "budget",
		Short: "Inspect local USD budget caps and spend ledger history",
	}

	budgetCmd.AddCommand(
		newBudgetStatusCmd(deps, gf),
		newBudgetLedgerCmd(deps, gf),
	)
	return budgetCmd
}

func newBudgetStatusCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectFlag string

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Print UTC-day spend, remaining headroom, and 30-day provider totals",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var projectID *uuid.UUID
			if strings.TrimSpace(projectFlag) != "" {
				parsed, err := parseUUIDArg(projectFlag, "project")
				if err != nil {
					return err
				}
				projectID = &parsed
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			summary, err := svcs.external.budgetGuard.Summary(ctx, external.BudgetSummaryQuery{
				ProjectID: projectID,
				Limit:     0,
				Offset:    0,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, summary)
			}
			return writeBudgetStatusText(out, summary)
		},
	}

	cmd.Flags().StringVar(&projectFlag, "project", "", "Filter spend totals to a specific project UUID")
	return cmd
}

func writeBudgetStatusText(w io.Writer, s external.BudgetSummary) error {
	tw := newTabWriter(w)
	byProvider := "none"
	if len(s.ByProvider30d) > 0 {
		parts := make([]string, 0, len(s.ByProvider30d))
		for _, row := range s.ByProvider30d {
			parts = append(parts, fmt.Sprintf("%s=$%.6f (%d calls)", row.Provider, row.SpendUSD, row.CallCount))
		}
		byProvider = strings.Join(parts, ", ")
	}
	rows := [][2]string{
		{"UTC_DAY", s.UTCDay},
		{"TODAY_SPEND_USD", fmt.Sprintf("$%.6f", s.TodaySpendUSD)},
		{"SETTLED_USD", fmt.Sprintf("$%.6f", s.TodaySettledUSD)},
		{"RESERVED_USD", fmt.Sprintf("$%.6f", s.TodayReservedUSD)},
		{"DAILY_LIMIT_USD", fmt.Sprintf("$%.6f", s.DailyUSDLimit)},
		{"REMAINING_DAILY_USD", fmt.Sprintf("$%.6f", s.RemainingDailyUSD)},
		{"SINGLE_CALL_LIMIT_USD", fmt.Sprintf("$%.6f", s.SingleCallUSDLimit)},
		{"ROLLING_30D_USD", fmt.Sprintf("$%.6f", s.Rolling30dSpendUSD)},
		{"BY_PROVIDER_30D", byProvider},
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", row[0], row[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func newBudgetLedgerCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectFlag  string
		providerFlag string
		channelFlag  string
		limitFlag    int
		offsetFlag   int
	)

	cmd := &cobra.Command{
		Use:   "ledger",
		Short: "List recorded paid and free external API calls from spend_ledger",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var projectID *uuid.UUID
			if strings.TrimSpace(projectFlag) != "" {
				parsed, err := parseUUIDArg(projectFlag, "project")
				if err != nil {
					return err
				}
				projectID = &parsed
			}

			provider := strings.ToLower(strings.TrimSpace(providerFlag))
			switch provider {
			case "", "all":
				provider = ""
			case "dataforseo", "openrouter":
			default:
				return fmt.Errorf("%w: invalid --provider %q: must be dataforseo or openrouter", domain.ErrValidation, providerFlag)
			}

			channel := strings.ToLower(strings.TrimSpace(channelFlag))
			switch channel {
			case "", "all":
				channel = ""
			case "paid", "free":
			default:
				return fmt.Errorf("%w: invalid --channel %q: must be paid or free", domain.ErrValidation, channelFlag)
			}

			if limitFlag < 0 || limitFlag > maxCLILedgerLimit {
				return fmt.Errorf("%w: --limit must be between 0 and %d", domain.ErrValidation, maxCLILedgerLimit)
			}
			if offsetFlag < 0 {
				return fmt.Errorf("%w: --offset must be >= 0", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			page, err := svcs.external.budgetGuard.ListLedger(ctx, external.LedgerListQuery{
				ProjectID: projectID,
				Provider:  provider,
				Channel:   channel,
				Limit:     limitFlag,
				Offset:    offsetFlag,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, page)
			}
			return writeBudgetLedgerText(out, page)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectFlag, "project", "", "Filter ledger rows to a specific project UUID")
	flags.StringVar(&providerFlag, "provider", "", "Filter by provider: dataforseo or openrouter")
	flags.StringVar(&channelFlag, "channel", "", "Filter by channel: paid or free")
	flags.IntVar(&limitFlag, "limit", defaultCLILedgerLimit, "Maximum number of rows to return (0..200)")
	flags.IntVar(&offsetFlag, "offset", 0, "Row offset for pagination")
	return cmd
}

func writeBudgetLedgerText(w io.Writer, page external.LedgerListPage) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "CREATED_AT\tPROVIDER\tCHANNEL\tOPERATION\tEST_USD\tACT_USD\tPARSE_ERR\tHTTP\tUPSTREAM\tREQUEST_ID"); err != nil {
		return err
	}
	for _, entry := range page.Entries {
		actUSD := "-"
		if entry.ActualUSD != nil {
			actUSD = fmt.Sprintf("$%.6f", *entry.ActualUSD)
		}
		httpStr := "-"
		if entry.HTTPStatus != nil {
			httpStr = strconv.Itoa(*entry.HTTPStatus)
		}
		upStr := "-"
		if entry.UpstreamStatusCode != nil {
			upStr = strconv.Itoa(*entry.UpstreamStatusCode)
		}
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t$%.6f\t%s\t%t\t%s\t%s\t%s\n",
			entry.CreatedAt.UTC().Format(time.RFC3339),
			entry.Provider,
			entry.Channel,
			entry.Operation,
			entry.EstimatedUSD,
			actUSD,
			entry.ChargedOnParseError,
			httpStr,
			upStr,
			entry.RequestID,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}
