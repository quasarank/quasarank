package cli

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// rankWaitPollInterval is how often `rank run --wait` re-reads the run (D19). Tests
// override it.
var rankWaitPollInterval = 2 * time.Second

const (
	// rankJobSettleDeadline bounds the wait for the local worker to persist the job's
	// terminal status after the run closed, before the engine shuts down.
	rankJobSettleDeadline = 2 * time.Second
	rankJobSettleTick     = 15 * time.Millisecond

	// rankKeywordsFileMaxBytes caps a --file keyword list (5,000 keywords of 200 runes).
	rankKeywordsFileMaxBytes = 4 << 20
)

// rankRuntimeOptions carries the collaborators of the rank tracking vertical.
type rankRuntimeOptions struct {
	repo         rank.Repository
	projects     *projects.Service
	keywordsRepo keywords.Repository
	keywords     *keywords.Service
	external     externalRuntime
	jobsRepo     *jobs.Repository
	jobsEngine   *jobs.Engine
	// events receives rank.progress: the web root's EventBroker, or the CLI root's
	// publisher (nil for one-shot commands).
	events jobs.EventPublisher
	logger *slog.Logger
}

// rankRuntime holds the rank tracking service and its rank_check job handler, built
// once per composition root (cli/root.go and cli/web.go).
type rankRuntime struct {
	service rank.Service
	job     *rank.RankCheckJob
}

func newRankRuntime(o rankRuntimeOptions) rankRuntime {
	svc := rank.NewService(rank.ServiceOptions{
		Repo:         o.repo,
		Projects:     o.projects,
		MetricsCache: o.keywordsRepo,
		Metrics:      o.keywords,
		SERP:         o.external.dfs,
		Budget:       o.external.budgetGuard,
		Jobs:         o.jobsEngine,
		Schedules:    o.jobsRepo,
		Clock:        time.Now,
		RandIntn:     rand.IntN,
		Logger:       o.logger,
	})
	job := rank.NewRankCheckJob(rank.JobOptions{
		Repo:   o.repo,
		SERP:   o.external.dfs,
		Budget: o.external.budgetGuard,
		Events: o.events,
		Clock:  time.Now,
		Logger: o.logger,
	})
	return rankRuntime{service: svc, job: job}
}

// ---------------------------------------------------------------------------
// quasarank rank
// ---------------------------------------------------------------------------

func newRankCmd(deps Deps, gf *globalFlags) *cobra.Command {
	rankCmd := &cobra.Command{
		Use:   "rank",
		Short: "Track organic Google rankings per market and device for tracked keywords",
	}
	configCmd := &cobra.Command{
		Use:   "config",
		Short: "List, create, update or archive rank trackers",
	}
	configCmd.AddCommand(
		newRankConfigListCmd(deps, gf),
		newRankConfigCreateCmd(deps, gf),
		newRankConfigUpdateCmd(deps, gf),
	)
	keywordsCmd := &cobra.Command{
		Use:   "keywords",
		Short: "List, add, remove, pin or unpin tracked keywords",
	}
	keywordsCmd.AddCommand(
		newRankKeywordsListCmd(deps, gf),
		newRankKeywordsAddCmd(deps, gf),
		newRankKeywordsRemoveCmd(deps, gf),
		newRankKeywordsPinCmd(deps, gf),
	)
	rankCmd.AddCommand(
		configCmd,
		keywordsCmd,
		newRankEstimateCmd(deps, gf),
		newRankRunCmd(deps, gf),
		newRankHistoryCmd(deps, gf),
	)
	return rankCmd
}

const (
	rankProjectFlagUsage = "Project UUID, domain, name, or slug (defaults to the sole active project)"
	rankConfigFlagUsage  = "Rank tracker (config) UUID (required)"
)

// rankScope is an opened service set with the resolved project and, when the
// command addresses one tracker, its config id.
type rankScope struct {
	svcs      *dbServices
	projectID uuid.UUID
	configID  uuid.UUID
}

// openRankScope validates the config id before touching the database, then opens the
// services and resolves --project (UUID, domain, name or slug; the sole active
// project when omitted). The caller closes scope.svcs.
func openRankScope(ctx context.Context, cmd *cobra.Command, gf *globalFlags, deps Deps, broker jobs.EventPublisher, projectRef, configRef string, needConfig bool) (*rankScope, error) {
	scope := &rankScope{}
	if needConfig {
		if strings.TrimSpace(configRef) == "" {
			return nil, fmt.Errorf("%w: --config is required", domain.ErrValidation)
		}
		id, err := parseUUIDArg(configRef, "config")
		if err != nil {
			return nil, err
		}
		scope.configID = id
	}
	svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, broker)
	if err != nil {
		return nil, err
	}
	projectID, err := resolveProjectRefOrSole(ctx, svcs.projects, projectRef)
	if err != nil {
		svcs.Close()
		return nil, err
	}
	scope.svcs = svcs
	scope.projectID = projectID
	return scope, nil
}

// rankCLIError routes a rank service error through the CLI vendor-text sanitizer, so
// configured DataForSEO credentials never reach the terminal.
func rankCLIError(cfg config.Config, err error) error {
	return sanitizeExternalCLIError(cfg, err)
}

func isRankJSON(svcs *dbServices) bool {
	return svcs.cfg.Format == config.FormatJSON
}

// ---------------------------------------------------------------------------
// config list | create | update
// ---------------------------------------------------------------------------

func newRankConfigListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List active rank trackers, the project's own domain first",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, "", false)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			configs, err := scope.svcs.rank.ListConfigs(ctx, scope.projectID)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			if configs == nil {
				configs = []rank.ConfigSummary{}
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, map[string]any{"configs": configs})
			}
			return writeRankConfigsText(out, configs)
		},
	}
	cmd.Flags().StringVar(&projectRef, "project", "", rankProjectFlagUsage)
	return cmd
}

func newRankConfigCreateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		domainFlag   string
		country      string
		locationCode int
		language     string
		locationName string
		devices      string
		depth        int
		schedule     string
		timezone     string
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create (or reactivate) a rank tracker and sync its schedule",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			req := rank.CreateConfigRequest{Domain: domainFlag, Surface: rank.SurfaceUI}
			if flags.Changed("country") {
				req.CountryCode = &country
			}
			if flags.Changed("location-code") {
				req.LocationCode = &locationCode
			}
			if flags.Changed("language") {
				req.LanguageCode = &language
			}
			if flags.Changed("location-name") {
				req.LocationName = &locationName
			}
			if flags.Changed("devices") {
				req.Devices = &devices
			}
			if flags.Changed("depth") {
				req.SERPDepth = &depth
			}
			if flags.Changed("schedule") {
				req.ScheduleInterval = &schedule
			}
			if flags.Changed("timezone") {
				// The CLI has no time-of-day flags: keep the herd-avoiding random
				// time and weekday the service would draw, in the requested zone.
				st := rank.RandomScheduleTime(rand.IntN)
				st.Timezone = strings.TrimSpace(timezone)
				req.ScheduleTime = &st
			}

			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, "", false)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			cfg, err := scope.svcs.rank.CreateConfig(ctx, scope.projectID, req)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, map[string]any{"config": cfg})
			}
			_, err = fmt.Fprintf(out, "Created rank config %s (%s, %s/%s, depth=%d, schedule=%s)\n",
				cfg.ID, cfg.Domain, cfg.CountryCode, cfg.LanguageCode, cfg.SERPDepth, cfg.ScheduleInterval)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", rankProjectFlagUsage)
	flags.StringVar(&domainFlag, "domain", "", "Domain whose organic positions are tracked (required)")
	flags.StringVar(&country, "country", "", "ISO 3166-1 alpha-2 market country (default: the project market)")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO market location code (default: the project market)")
	flags.StringVar(&language, "language", "", "ISO 639-1 SERP language (default: the market language)")
	flags.StringVar(&locationName, "location-name", "", "Sub-national SERP target, validated with a free location probe")
	flags.StringVar(&devices, "devices", rank.DevicesBoth, "Devices to check: both, desktop or mobile")
	flags.IntVar(&depth, "depth", 20, "SERP depth to scan (10..100, multiple of 10)")
	flags.StringVar(&schedule, "schedule", rank.IntervalWeekly, "Check cadence: manual, daily, weekly or monthly")
	flags.StringVar(&timezone, "timezone", "", "IANA timezone of the scheduled check time (default UTC)")
	_ = cmd.MarkFlagRequired("domain")
	return cmd
}

func newRankConfigUpdateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		domainFlag   string
		country      string
		locationCode int
		language     string
		locationName string
		devices      string
		depth        int
		schedule     string
		archive      bool
	)
	cmd := &cobra.Command{
		Use:   "update <config-id>",
		Short: "Update rank tracker settings (re-probing a changed location) or archive it",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			var req rank.UpdateConfigRequest
			changed := false
			setString := func(name string, v string, dst **string) {
				if flags.Changed(name) {
					s := v
					*dst = &s
					changed = true
				}
			}
			setString("domain", domainFlag, &req.Domain)
			setString("country", country, &req.CountryCode)
			setString("language", language, &req.LanguageCode)
			setString("location-name", locationName, &req.LocationName)
			setString("devices", devices, &req.Devices)
			setString("schedule", schedule, &req.ScheduleInterval)
			if flags.Changed("location-code") {
				req.LocationCode = &locationCode
				changed = true
			}
			if flags.Changed("depth") {
				req.SERPDepth = &depth
				changed = true
			}
			if archive {
				inactive := false
				req.IsActive = &inactive
				changed = true
			}
			if !changed {
				return fmt.Errorf("%w: nothing to update: pass at least one setting flag or --archive", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, args[0], true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			cfg, err := scope.svcs.rank.UpdateConfig(ctx, scope.projectID, scope.configID, req)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, map[string]any{"config": cfg})
			}
			_, err = fmt.Fprintf(out, "Updated rank config %s\n", cfg.ID)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", rankProjectFlagUsage)
	flags.StringVar(&domainFlag, "domain", "", "New tracked domain")
	flags.StringVar(&country, "country", "", "New ISO 3166-1 alpha-2 market country")
	flags.IntVar(&locationCode, "location-code", 0, "New DataForSEO market location code")
	flags.StringVar(&language, "language", "", "New ISO 639-1 SERP language")
	flags.StringVar(&locationName, "location-name", "", "New sub-national SERP target (empty clears it)")
	flags.StringVar(&devices, "devices", "", "Devices to check: both, desktop or mobile")
	flags.IntVar(&depth, "depth", 0, "SERP depth to scan (10..100, multiple of 10)")
	flags.StringVar(&schedule, "schedule", "", "Check cadence: manual, daily, weekly or monthly")
	flags.BoolVar(&archive, "archive", false, "Archive the tracker and disable its schedule (keywords and snapshots are kept)")
	return cmd
}

func writeRankConfigsText(w io.Writer, configs []rank.ConfigSummary) error {
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "ID\tDOMAIN\tMARKET\tDEVICES\tDEPTH\tSCHEDULE\tKEYWORDS\tLAST_OK")
	for _, c := range configs {
		market := c.CountryCode + "/" + c.LanguageCode
		if c.LocationName != nil && strings.TrimSpace(*c.LocationName) != "" {
			market += "/" + formatSingleLine(*c.LocationName)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%d\t%s\n",
			c.ID, c.Domain, market, c.Devices, c.SERPDepth, c.ScheduleInterval, c.KeywordCount, formatRankTimeDash(c.LastSuccessfulRunAt))
	}
	return tw.Flush()
}

// ---------------------------------------------------------------------------
// keywords list | add | remove | pin
// ---------------------------------------------------------------------------

func newRankKeywordsListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef, configRef string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List tracked keywords, pinned first",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			if _, err := scope.svcs.rank.GetConfig(ctx, scope.projectID, scope.configID); err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			kws, err := scope.svcs.rank.ListKeywords(ctx, scope.projectID, scope.configID)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			if kws == nil {
				kws = []rank.Keyword{}
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, map[string]any{"keywords": kws})
			}
			tw := newTabWriter(out)
			_, _ = fmt.Fprintln(tw, "ID\tKEYWORD\tPINNED\tVOLUME\tKD\tCPC")
			for _, k := range kws {
				pinned := "no"
				if k.PinnedAt != nil {
					pinned = "yes"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, formatSingleLine(k.Keyword), pinned,
					formatIntPtrDash(k.SearchVolume), formatIntPtrDash(k.KeywordDifficulty), formatFloat2PtrDash(k.CPC))
			}
			return tw.Flush()
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	return cmd
}

func newRankKeywordsAddCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, configRef string
		keywordsRaw, filePath string
		matchCase             bool
	)
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add keywords ($0 cached metrics backfill; never starts a check)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			kws, err := readRankKeywordsInput(cmd, keywordsRaw, filePath)
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			res, err := scope.svcs.rank.AddKeywords(ctx, scope.projectID, scope.configID, rank.AddKeywordsRequest{Keywords: kws, MatchCase: matchCase})
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, res)
			}
			if _, err := fmt.Fprintf(out, "Added %d keywords\n", res.Added); err != nil {
				return err
			}
			if res.Skipped > 0 {
				if _, err := fmt.Fprintf(out, "Skipped %d keywords already tracked or duplicated\n", res.Skipped); err != nil {
					return err
				}
			}
			if res.OverLimit != nil {
				_, err = fmt.Fprintf(out, "Not added: %d keywords over the %d keyword limit\n", res.OverLimit.NotAdded, res.OverLimit.Limit)
			}
			return err
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	flags := cmd.Flags()
	flags.StringVar(&keywordsRaw, "keywords", "", "Comma-separated keywords to add")
	flags.StringVar(&filePath, "file", "", "Text file with one keyword per line")
	flags.BoolVar(&matchCase, "match-case", false, "Keep the keywords' letter case instead of folding it")
	return cmd
}

func newRankKeywordsRemoveCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef, configRef, idsRaw string
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove tracked keywords (their snapshots are kept for history)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ids, err := parseRankUUIDList(idsRaw, "ids", true)
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			res, err := scope.svcs.rank.RemoveKeywords(ctx, scope.projectID, scope.configID, ids)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, res)
			}
			_, err = fmt.Fprintf(out, "Removed %d keywords\n", res.Removed)
			return err
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	cmd.Flags().StringVar(&idsRaw, "ids", "", "Comma-separated tracked keyword UUIDs (required)")
	return cmd
}

func newRankKeywordsPinCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, configRef, idsRaw string
		unpin                         bool
	)
	cmd := &cobra.Command{
		Use:   "pin",
		Short: "Pin (or with --unpin, unpin) tracked keywords",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ids, err := parseRankUUIDList(idsRaw, "ids", true)
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			n, err := scope.svcs.rank.SetKeywordsPinned(ctx, scope.projectID, scope.configID, ids, !unpin)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			out := cmd.OutOrStdout()
			if isRankJSON(scope.svcs) {
				return writeIndentedJSON(out, map[string]int{"updated": n})
			}
			_, err = fmt.Fprintf(out, "Updated %d keywords\n", n)
			return err
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	flags := cmd.Flags()
	flags.StringVar(&idsRaw, "ids", "", "Comma-separated tracked keyword UUIDs (required)")
	flags.BoolVar(&unpin, "unpin", false, "Unpin instead of pin")
	return cmd
}

func addRankScopeFlags(cmd *cobra.Command, projectRef, configRef *string) {
	flags := cmd.Flags()
	flags.StringVar(projectRef, "project", "", rankProjectFlagUsage)
	flags.StringVar(configRef, "config", "", rankConfigFlagUsage)
}

// readRankKeywordsInput reads exactly one of --keywords (comma-separated) or --file
// (one keyword per line); blank entries are dropped.
func readRankKeywordsInput(cmd *cobra.Command, keywordsRaw, filePath string) ([]string, error) {
	hasList := cmd.Flags().Changed("keywords")
	hasFile := cmd.Flags().Changed("file")
	switch {
	case hasList && hasFile:
		return nil, fmt.Errorf("%w: pass either --keywords or --file, not both", domain.ErrValidation)
	case !hasList && !hasFile:
		return nil, fmt.Errorf("%w: --keywords or --file is required", domain.ErrValidation)
	}
	var raw []string
	if hasList {
		raw = strings.Split(keywordsRaw, ",")
	} else {
		f, err := os.Open(strings.TrimSpace(filePath))
		if err != nil {
			return nil, fmt.Errorf("%w: open --file: %v", domain.ErrValidation, err)
		}
		defer func() { _ = f.Close() }()
		// Read one byte past the cap so an oversized file is refused, never truncated.
		data, err := io.ReadAll(io.LimitReader(f, rankKeywordsFileMaxBytes+1))
		if err != nil {
			return nil, fmt.Errorf("%w: read --file: %v", domain.ErrValidation, err)
		}
		if len(data) > rankKeywordsFileMaxBytes {
			return nil, fmt.Errorf("%w: --file exceeds 4 MiB", domain.ErrValidation)
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			raw = append(raw, sc.Text())
		}
		if err := sc.Err(); err != nil {
			return nil, fmt.Errorf("%w: read --file: %v", domain.ErrValidation, err)
		}
	}
	out := make([]string, 0, len(raw))
	for _, kw := range raw {
		if kw = strings.TrimSpace(kw); kw != "" {
			out = append(out, kw)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no keywords given", domain.ErrValidation)
	}
	return out, nil
}

// parseRankUUIDList parses comma-separated UUIDs from --<flag>.
func parseRankUUIDList(raw, flag string, required bool) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		id, err := parseUUIDArg(part, flag)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if required && len(ids) == 0 {
		return nil, fmt.Errorf("%w: --%s is required", domain.ErrValidation, flag)
	}
	return ids, nil
}

// ---------------------------------------------------------------------------
// estimate
// ---------------------------------------------------------------------------

func newRankEstimateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef, configRef, additionalRaw string
	cmd := &cobra.Command{
		Use:   "estimate",
		Short: "Zero-cost worst-case USD estimate of one rank check (2 reads, operators 5x)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var additional []string
			for _, kw := range strings.Split(additionalRaw, ",") {
				if kw = strings.TrimSpace(kw); kw != "" {
					additional = append(additional, kw)
				}
			}
			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			return runRankEstimate(ctx, cmd, scope, rank.EstimateRequest{AdditionalKeywords: additional})
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	cmd.Flags().StringVar(&additionalRaw, "additional", "", "Comma-separated keywords to price on top of the tracked ones")
	return cmd
}

// runRankEstimate prices a check and prints the Spec 4.3 estimate line or CostEstimate
// JSON. It never calls a vendor.
func runRankEstimate(ctx context.Context, cmd *cobra.Command, scope *rankScope, req rank.EstimateRequest) error {
	est, err := scope.svcs.rank.EstimateCost(ctx, scope.projectID, scope.configID, req)
	if err != nil {
		return rankCLIError(scope.svcs.cfg, err)
	}
	out := cmd.OutOrStdout()
	if isRankJSON(scope.svcs) {
		return writeIndentedJSON(out, est)
	}
	cfg, err := scope.svcs.rank.GetConfig(ctx, scope.projectID, scope.configID)
	if err != nil {
		return rankCLIError(scope.svcs.cfg, err)
	}
	_, err = fmt.Fprintf(out, "Estimate: $%.4f USD max (%d keywords x %d devices x %d reads, depth %d)\n",
		est.EstimatedCostUSD, est.KeywordCount, est.DevicesCount, est.MaxReads, cfg.SERPDepth)
	return err
}

// ---------------------------------------------------------------------------
// run
// ---------------------------------------------------------------------------

// rankRunWaitResult is the --wait JSON: the trigger result plus the final run.
type rankRunWaitResult struct {
	rank.TriggerRunResult
	Run *rank.RunStatus `json:"run"`
}

func newRankRunCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, configRef, idsRaw string
		estimateOnly, wait            bool
		maxCostUSD                    float64
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Reconcile stale runs and start a rank check; --wait runs the local worker until it ends",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ids, err := parseRankUUIDList(idsRaw, "keyword-ids", false)
			if err != nil {
				return err
			}
			var maxCost *float64
			if cmd.Flags().Changed("max-cost-usd") {
				if maxCostUSD < 0 || math.IsNaN(maxCostUSD) || math.IsInf(maxCostUSD, 0) {
					return fmt.Errorf("%w: --max-cost-usd must be a non-negative finite USD amount", domain.ErrValidation)
				}
				maxCost = &maxCostUSD
			}
			if estimateOnly && wait {
				return fmt.Errorf("%w: --estimate-only cannot be combined with --wait", domain.ErrValidation)
			}

			baseCtx := commandContext(cmd)
			if estimateOnly {
				scope, err := openRankScope(baseCtx, cmd, gf, deps, nil, projectRef, configRef, true)
				if err != nil {
					return err
				}
				defer scope.svcs.Close()
				return runRankEstimate(baseCtx, cmd, scope, rank.EstimateRequest{KeywordIDs: ids})
			}

			sigCtx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			var printer *rankCLIProgressPrinter
			var broker jobs.EventPublisher
			if wait {
				printer = newRankCLIProgressPrinter(cmd.ErrOrStderr())
				broker = printer
			}
			scope, err := openRankScope(sigCtx, cmd, gf, deps, broker, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			svcs := scope.svcs

			res, err := svcs.rank.TriggerRun(sigCtx, scope.projectID, scope.configID, rank.TriggerRunRequest{KeywordIDs: ids, MaxCostUSD: maxCost})
			if err != nil {
				return rankCLIError(svcs.cfg, err)
			}
			out := cmd.OutOrStdout()
			if !wait {
				if isRankJSON(svcs) {
					return writeIndentedJSON(out, res)
				}
				return writeRankStartedText(out, res)
			}
			if !isRankJSON(svcs) {
				if err := writeRankStartedText(out, res); err != nil {
					return err
				}
			}

			printer.SetRunID(res.RunID)
			if err := svcs.jobsEngine.Start(sigCtx); err != nil {
				return fmt.Errorf("start local jobs engine: %w", err)
			}
			defer func() {
				_ = svcs.jobsEngine.Shutdown(context.Background())
			}()
			svcs.jobsEngine.Wake()

			final, err := waitForRankRunTerminal(sigCtx, svcs.rank, scope.projectID, scope.configID, res.RunID, printer.Done())
			if err != nil {
				return rankCLIError(svcs.cfg, err)
			}
			settleRankJob(sigCtx, svcs.jobsRepo, final)

			if final.ErrorMessage != nil {
				clean := sanitizeCLISecrets(svcs.cfg, *final.ErrorMessage)
				final.ErrorMessage = &clean
			}
			if isRankJSON(svcs) {
				if err := writeIndentedJSON(out, rankRunWaitResult{TriggerRunResult: res, Run: final}); err != nil {
					return err
				}
			} else if err := writeRankRunFinalText(out, final); err != nil {
				return err
			}
			switch final.Status {
			case rank.RunCompleted, rank.RunPartial:
				return nil
			case rank.RunFailed, rank.RunCancelled:
				return fmt.Errorf("rank run %s ended with status %s", final.ID, final.Status)
			}
			return fmt.Errorf("rank run %s is still %s; its job stays queued and resumes with the next local worker", final.ID, final.Status)
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	flags := cmd.Flags()
	flags.StringVar(&idsRaw, "keyword-ids", "", "Comma-separated tracked keyword UUIDs for a subset check")
	flags.BoolVar(&estimateOnly, "estimate-only", false, "Print the worst-case estimate and exit with zero outbound calls")
	flags.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Fail closed when the worst-case estimate exceeds this USD ceiling")
	flags.BoolVar(&wait, "wait", false, "Run the local worker until the run ends and stream rank.progress to stderr")
	return cmd
}

func writeRankStartedText(w io.Writer, res rank.TriggerRunResult) error {
	_, err := fmt.Fprintf(w, "Started rank run %s (job=%s, max_est=$%.4f)\n", res.RunID, res.JobID, res.EstimatedCostUSD)
	return err
}

func writeRankRunFinalText(w io.Writer, st *rank.RunStatus) error {
	if _, err := fmt.Fprintf(w, "Rank run %s finished: status=%s checked=%d/%d actual_cost=$%.4f\n",
		st.ID, st.Status, st.KeywordsChecked, st.KeywordsTotal, st.ActualCostUSD); err != nil {
		return err
	}
	if st.ErrorMessage != nil && strings.TrimSpace(*st.ErrorMessage) != "" {
		if _, err := fmt.Fprintf(w, "Error: %s\n", formatSingleLine(*st.ErrorMessage)); err != nil {
			return err
		}
	}
	return nil
}

// waitForRankRunTerminal polls the run every rankWaitPollInterval until it is
// terminal. It also returns, with the run's current status, as soon as doneCh closes
// (a terminal rank.progress event), and returns ctx's error when ctx is cancelled;
// the job stays durable either way.
func waitForRankRunTerminal(ctx context.Context, svc rank.Service, projectID, configID, runID uuid.UUID, doneCh <-chan struct{}) (*rank.RunStatus, error) {
	read := func() (*rank.RunStatus, error) {
		latest, err := svc.GetLatestRun(ctx, projectID, configID)
		if err != nil {
			return nil, err
		}
		if latest != nil && latest.ID == runID {
			return latest, nil
		}
		// A newer run exists, so this one already left the active slot.
		runs, err := svc.ListRuns(ctx, projectID, configID, 100)
		if err != nil {
			return nil, err
		}
		for i := range runs {
			if runs[i].ID == runID {
				return &runs[i], nil
			}
		}
		return nil, fmt.Errorf("%w: rank run %s", domain.ErrNotFound, runID)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if st, err := read(); err != nil || rank.IsTerminalRunStatus(st.Status) {
		return st, err
	}
	ticker := time.NewTicker(rankWaitPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-doneCh:
			return read()
		case <-ticker.C:
			if st, err := read(); err != nil || rank.IsTerminalRunStatus(st.Status) {
				return st, err
			}
		}
	}
}

// settleRankJob gives the local worker a brief moment to persist the job's terminal
// (or sleeping) status after the run closed, so the engine shutdown does not release
// a job that only has bookkeeping left.
func settleRankJob(ctx context.Context, jobsRepo *jobs.Repository, st *rank.RunStatus) {
	if st == nil || st.JobID == nil || jobsRepo == nil || !rank.IsTerminalRunStatus(st.Status) {
		return
	}
	deadline := time.Now().Add(rankJobSettleDeadline)
	for time.Now().Before(deadline) {
		j, err := jobsRepo.GetJob(ctx, *st.JobID)
		if err != nil || j.Status.IsTerminal() || j.Status == jobs.StatusSleeping {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(rankJobSettleTick):
		}
	}
}

// rankCLIProgressPrinter prints rank.progress events of one run to stderr and closes
// Done on the run's terminal phase.
type rankCLIProgressPrinter struct {
	mu       sync.Mutex
	w        io.Writer
	runID    uuid.UUID
	doneCh   chan struct{}
	doneOnce sync.Once
}

func newRankCLIProgressPrinter(w io.Writer) *rankCLIProgressPrinter {
	return &rankCLIProgressPrinter{w: w, doneCh: make(chan struct{})}
}

func (p *rankCLIProgressPrinter) SetRunID(id uuid.UUID) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.runID = id
	p.mu.Unlock()
}

// Done is closed once the run's terminal phase is published; nil on a nil printer.
func (p *rankCLIProgressPrinter) Done() <-chan struct{} {
	if p == nil {
		return nil
	}
	return p.doneCh
}

func (p *rankCLIProgressPrinter) Publish(event string, payload any) {
	if event != rank.EventRankProgress {
		return
	}
	var ev rank.RankProgressEvent
	switch v := payload.(type) {
	case rank.RankProgressEvent:
		ev = v
	case *rank.RankProgressEvent:
		if v == nil {
			return
		}
		ev = *v
	default:
		return
	}
	p.mu.Lock()
	if p.runID == uuid.Nil || ev.RunID != p.runID {
		p.mu.Unlock()
		return
	}
	shortID := ev.RunID.String()[:8]
	if p.w != nil {
		_, _ = fmt.Fprintf(p.w, "[rank %s] phase=%s checked=%d/%d pending=%d stragglers=%d poll_round=%d\n",
			shortID, ev.Phase, ev.KeywordsChecked, ev.KeywordsTotal, ev.PendingTasks, ev.StragglersCarried, ev.PollRound)
	}
	p.mu.Unlock()
	if rank.IsTerminalRunStatus(ev.Phase) {
		p.doneOnce.Do(func() { close(p.doneCh) })
	}
}

// ---------------------------------------------------------------------------
// history
// ---------------------------------------------------------------------------

func newRankHistoryCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef, configRef string
		compare, keywordRef   string
		device                string
		sinceDays, runs       int
		matrix, trend         bool
	)
	cmd := &cobra.Command{
		Use:   "history",
		Short: "Show latest positions with deltas, one keyword's curve, the position matrix or the bucket trend",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			var keywordID *uuid.UUID
			if flags.Changed("keyword-id") {
				id, err := parseUUIDArg(keywordRef, "keyword-id")
				if err != nil {
					return err
				}
				keywordID = &id
			}
			if err := validateRankHistoryFlags(cmd, matrix, trend, keywordID != nil); err != nil {
				return err
			}
			if !flags.Changed("since-days") {
				sinceDays = rank.DefaultHistoryDays
			}
			if !flags.Changed("runs") {
				runs = rank.DefaultMatrixRuns
			}

			ctx := commandContext(cmd)
			scope, err := openRankScope(ctx, cmd, gf, deps, nil, projectRef, configRef, true)
			if err != nil {
				return err
			}
			defer scope.svcs.Close()
			svc, pid, cid := scope.svcs.rank, scope.projectID, scope.configID
			out := cmd.OutOrStdout()
			asJSON := isRankJSON(scope.svcs)

			switch {
			case matrix:
				m, err := svc.GetPositionMatrix(ctx, pid, cid, device, runs, keywordID)
				if err != nil {
					return rankCLIError(scope.svcs.cfg, err)
				}
				m.Runs = nonNilSlice(m.Runs)
				m.Keywords = nonNilSlice(m.Keywords)
				m.Cells = nonNilSlice(m.Cells)
				if asJSON {
					return writeIndentedJSON(out, m)
				}
				return writeRankMatrixText(out, m)
			case trend:
				points, err := svc.GetConfigTrend(ctx, pid, cid, device, sinceDays)
				if err != nil {
					return rankCLIError(scope.svcs.cfg, err)
				}
				points = nonNilSlice(points)
				if asJSON {
					return writeIndentedJSON(out, map[string]any{"points": points})
				}
				return writeRankTrendText(out, points)
			case keywordID != nil:
				points, err := svc.GetKeywordHistory(ctx, pid, cid, *keywordID, sinceDays)
				if err != nil {
					return rankCLIError(scope.svcs.cfg, err)
				}
				points = nonNilSlice(points)
				if asJSON {
					return writeIndentedJSON(out, map[string]any{"keyword_id": *keywordID, "points": points})
				}
				return writeRankKeywordHistoryText(out, points)
			}
			res, err := svc.GetLatestResults(ctx, pid, cid, compare)
			if err != nil {
				return rankCLIError(scope.svcs.cfg, err)
			}
			res.Rows = nonNilSlice(res.Rows)
			if asJSON {
				return writeIndentedJSON(out, res)
			}
			return writeRankLatestText(out, res)
		},
	}
	addRankScopeFlags(cmd, &projectRef, &configRef)
	flags := cmd.Flags()
	flags.StringVar(&compare, "compare", rank.DefaultComparePeriod, "Delta comparison period: 1d, 7d, 30d or 90d")
	flags.StringVar(&keywordRef, "keyword-id", "", "Tracked keyword UUID: its position curve (removed keywords included), or the matrix row filter")
	flags.IntVar(&sinceDays, "since-days", rank.DefaultHistoryDays, "History window in days for --keyword-id or --trend (1..730)")
	flags.BoolVar(&matrix, "matrix", false, "Show the run-by-keyword position matrix (requires --device)")
	flags.BoolVar(&trend, "trend", false, "Show per-run position buckets (requires --device)")
	flags.StringVar(&device, "device", "", "Device for --matrix or --trend: desktop or mobile")
	flags.IntVar(&runs, "runs", rank.DefaultMatrixRuns, "Finished runs in the --matrix (1..26)")
	return cmd
}

// validateRankHistoryFlags rejects flag combinations that do not select one view.
func validateRankHistoryFlags(cmd *cobra.Command, matrix, trend, hasKeyword bool) error {
	flags := cmd.Flags()
	bad := func(msg string) error { return fmt.Errorf("%w: %s", domain.ErrValidation, msg) }
	switch {
	case matrix && trend:
		return bad("--matrix and --trend are mutually exclusive")
	case (matrix || trend) && !flags.Changed("device"):
		return bad("--device is required with --matrix or --trend")
	case !matrix && !trend && flags.Changed("device"):
		return bad("--device applies only to --matrix or --trend")
	case !matrix && flags.Changed("runs"):
		return bad("--runs applies only to --matrix")
	case trend && hasKeyword:
		return bad("--keyword-id cannot be combined with --trend")
	case flags.Changed("compare") && (matrix || trend || hasKeyword):
		return bad("--compare applies only to the latest results view")
	case flags.Changed("since-days") && (matrix || (!trend && !hasKeyword)):
		return bad("--since-days applies only to --keyword-id or --trend")
	}
	return nil
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func writeRankLatestText(w io.Writer, res rank.LatestResultsResponse) error {
	cfg := res.Config
	if _, err := fmt.Fprintf(w, "Rank results for %s (%s/%s, depth %d), compare %s\n",
		cfg.Domain, cfg.CountryCode, cfg.LanguageCode, cfg.SERPDepth, res.ComparePeriod); err != nil {
		return err
	}
	if res.Run == nil {
		if _, err := fmt.Fprintln(w, "No rank check has run yet."); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(w, "Latest run %s: status=%s checked=%d/%d\n",
		res.Run.ID, res.Run.Status, res.Run.KeywordsChecked, res.Run.KeywordsTotal); err != nil {
		return err
	}
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "KEYWORD\tPOS\tDELTA\tURL\tFEATURES")
	for _, row := range res.Rows {
		kw := formatSingleLine(row.Keyword)
		if cfg.Devices == rank.DevicesBoth {
			kw += " [" + row.Device + "]"
		}
		url := "-"
		if row.URL != nil {
			url = displayOrDash(formatSingleLine(*row.URL))
		}
		features := "-"
		if len(row.SERPFeatures) > 0 {
			features = strings.Join(row.SERPFeatures, ",")
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", kw, formatIntPtrDash(row.Position), formatRankDelta(row.Delta), url, features)
	}
	return tw.Flush()
}

func writeRankKeywordHistoryText(w io.Writer, points []rank.KeywordHistoryPoint) error {
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "DEVICE\tCHECKED_AT\tPOS\tURL")
	for _, p := range points {
		url := "-"
		if p.URL != nil {
			url = displayOrDash(formatSingleLine(*p.URL))
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.Device, p.CheckedAt.UTC().Format(time.RFC3339), formatIntPtrDash(p.Position), url)
	}
	return tw.Flush()
}

func writeRankTrendText(w io.Writer, points []rank.ConfigTrendPoint) error {
	tw := newTabWriter(w)
	_, _ = fmt.Fprintln(tw, "RUN\tCHECKED_AT\tKEYWORDS\tTOP3\tTOP4_10\tTOP11_20\tNOT_RANKING\tNOT_CHECKED")
	for _, p := range points {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", p.RunID, p.CheckedAt.UTC().Format(time.RFC3339),
			p.KeywordsTotal, p.Top3, p.Top4to10, p.Top11to20, p.NotRanking, p.NotChecked)
	}
	return tw.Flush()
}

// writeRankMatrixText prints one row per keyword and one column per run (oldest
// first): the position, "-" for checked but not ranking, "n/c" for not checked.
func writeRankMatrixText(w io.Writer, m rank.PositionMatrixResponse) error {
	type cellKey struct{ run, kw uuid.UUID }
	cells := make(map[cellKey]rank.MatrixCell, len(m.Cells))
	for _, c := range m.Cells {
		cells[cellKey{c.RunID, c.KeywordID}] = c
	}
	tw := newTabWriter(w)
	header := []string{"KEYWORD"}
	for _, r := range m.Runs {
		header = append(header, r.CheckedAt.UTC().Format("2006-01-02"))
	}
	_, _ = fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, k := range m.Keywords {
		row := []string{formatSingleLine(k.Keyword)}
		if k.Removed {
			row[0] += " (removed)"
		}
		for _, r := range m.Runs {
			c, ok := cells[cellKey{r.RunID, k.KeywordID}]
			switch {
			case !ok || !c.Checked:
				row = append(row, "n/c")
			case c.Position == nil:
				row = append(row, "-")
			default:
				row = append(row, strconv.Itoa(*c.Position))
			}
		}
		_, _ = fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	return tw.Flush()
}

func formatRankDelta(d *int) string {
	switch {
	case d == nil:
		return "-"
	case *d > 0:
		return "+" + strconv.Itoa(*d)
	}
	return strconv.Itoa(*d)
}

func formatRankTimeDash(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
