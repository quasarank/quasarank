package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/aivis/extadapter"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	aivisWaitPollInterval  = 50 * time.Millisecond
	aivisJobSettleDeadline = 2 * time.Second
	aivisJobSettleTick     = 15 * time.Millisecond
	aivisPromptTableMaxLen = 72
	aivisExcerptContextU16 = 45
)

type aivisRuntimeOptions struct {
	cfg        config.Config
	repo       aivis.Repository
	projects   *projects.Service
	projCtx    *projctx.Service
	external   externalRuntime
	jobsRepo   *jobs.Repository
	jobsEngine *jobs.Engine
	registry   *provider.Registry
	events     jobs.EventPublisher
}

// aivisRuntime holds the AI Visibility tracking services, shared adapters, and job handler wired
// symmetrically across both CLI (`root.go`) and web server (`web.go`) composition roots.
type aivisRuntime struct {
	config     *aivis.ConfigService
	results    *aivis.ResultsService
	job        *aivis.AiVisibilityJob
	dfs        aivis.DataForSEOAIClient
	llm        aivis.RelevanceLLMClient
	budget     aivis.BudgetChecker
	projReader aivis.ProjectContextReader
}

type aivisStatelessRuntimeOptions struct {
	repo              aivis.Repository
	runtime           aivisRuntime
	websiteResearcher aivis.WebsiteResearcher
	cache             *filecache.Store
	registry          *provider.Registry
}

// aivisStatelessRuntime holds the Wave 30 stateless AI Visibility engines wired
// symmetrically across both CLI (`root.go`) and web server (`web.go`) composition roots.
type aivisStatelessRuntime struct {
	research    *aivis.PromptResearch
	explorer    *aivis.PromptExplorer
	brandLookup *aivis.BrandLookup
}

func newAIVisRuntime(o aivisRuntimeOptions) aivisRuntime {
	dfsClient := extadapter.NewDataForSEOAIClientAdapter(o.external.dfs, o.external.settings)
	llmClient := extadapter.NewRelevanceLLMClientAdapter(o.external.llm, o.external.settings)
	budgetChecker := extadapter.NewBudgetCheckerAdapter(o.external.budgetGuard)
	projReader := aivis.NewProjectContextReaderAdapter(o.projects, o.projCtx)
	schedSyncer := aivis.NewScheduleSyncerAdapter(o.jobsRepo)

	evalModeFn := func() string {
		if o.registry != nil {
			if mode := strings.TrimSpace(o.registry.StatusSnapshot()[domain.CapAIVisibilityEvaluator]); mode != "" {
				return mode
			}
		}
		return config.ModeLocal
	}

	configSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:          o.repo,
		Projects:      projReader,
		DataForSEO:    dfsClient,
		LLM:           llmClient,
		Budget:        budgetChecker,
		Schedules:     schedSyncer,
		Jobs:          o.jobsEngine,
		JobLookup:     o.jobsRepo,
		EvaluatorMode: evalModeFn,
	})

	exportDir := filepath.Join(o.cfg.DataDir, "exports", "ai-visibility")
	resultsSvc := aivis.NewResultsService(aivis.ResultsServiceOptions{
		Repo:      o.repo,
		Projects:  projReader,
		Config:    configSvc,
		Registry:  o.registry,
		ExportDir: exportDir,
	})

	jobHandler := aivis.NewAiVisibilityJob(aivis.JobOptions{
		Repo:       o.repo,
		Projects:   projReader,
		DataForSEO: dfsClient,
		Budget:     budgetChecker,
		Registry:   o.registry,
		Config:     configSvc,
		JobLookup:  o.jobsRepo,
		Events:     o.events,
	})

	return aivisRuntime{
		config:     configSvc,
		results:    resultsSvc,
		job:        jobHandler,
		dfs:        dfsClient,
		llm:        llmClient,
		budget:     budgetChecker,
		projReader: projReader,
	}
}

func newAIVisStatelessRuntime(o aivisStatelessRuntimeOptions) aivisStatelessRuntime {
	return aivisStatelessRuntime{
		research: aivis.NewPromptResearch(aivis.PromptResearchOptions{
			Repo:       o.repo,
			Projects:   o.runtime.projReader,
			Config:     o.runtime.config,
			DataForSEO: o.runtime.dfs,
			LLM:        o.runtime.llm,
			Budget:     o.runtime.budget,
			Researcher: o.websiteResearcher,
			Cache:      o.cache,
			Registry:   o.registry,
		}),
		explorer: aivis.NewPromptExplorer(aivis.PromptExplorerOptions{
			Projects:   o.runtime.projReader,
			DataForSEO: o.runtime.dfs,
			Budget:     o.runtime.budget,
			Cache:      o.cache,
		}),
		brandLookup: aivis.NewBrandLookup(aivis.BrandLookupOptions{
			Projects:   o.runtime.projReader,
			DataForSEO: o.runtime.dfs,
			Budget:     o.runtime.budget,
			Cache:      o.cache,
		}),
	}
}

func sanitizeAIVisCLIError(cfg config.Config, err error) error {
	if err == nil {
		return nil
	}
	var aiErr *aivis.AiVisibilityError
	if errors.As(err, &aiErr) {
		cleanMsg := sanitizeCLISecrets(cfg, aiErr.Message)
		if cleanMsg == aiErr.Message {
			return err
		}
		return &aivis.AiVisibilityError{
			Sentinel: aiErr.Sentinel,
			Code:     aiErr.Code,
			Message:  cleanMsg,
			RunID:    aiErr.RunID,
		}
	}
	return sanitizeExternalCLIError(cfg, err)
}

func newAIVisCmd(deps Deps, gf *globalFlags) *cobra.Command {
	aivisCmd := &cobra.Command{
		Use:   "aivis",
		Short: "Track and analyze B2B AI search visibility across generative engines",
	}

	aivisCmd.AddCommand(
		newAIVisTrackerCmd(deps, gf),
		newAIVisPromptsCmd(deps, gf),
		newAIVisEstimateCmd(deps, gf),
		newAIVisRunCmd(deps, gf),
		newAIVisStatusCmd(deps, gf),
		newAIVisResultsCmd(deps, gf),
		newAIVisTrendCmd(deps, gf),
		newAIVisExportCmd(deps, gf),
		newAIVisExploreCmd(deps, gf),
		newAIVisResearchCmd(deps, gf),
		newAIVisBrandCmd(deps, gf),
	)
	return aivisCmd
}

// --- Group 1: tracker (get|save|schedule) ---

func newAIVisTrackerCmd(deps Deps, gf *globalFlags) *cobra.Command {
	trackerCmd := &cobra.Command{
		Use:   "tracker",
		Short: "Inspect, configure, and schedule an AI visibility tracker",
	}
	trackerCmd.AddCommand(
		newAIVisTrackerGetCmd(deps, gf),
		newAIVisTrackerSaveCmd(deps, gf),
		newAIVisTrackerScheduleCmd(deps, gf),
	)
	return trackerCmd
}

func newAIVisTrackerGetCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "get",
		Short: "Show AI visibility tracker configuration, capabilities, and recent runs",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			state, err := svcs.aivisConfig.GetTracker(ctx, projectID)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, state)
			}
			return writeAIVisTrackerStateText(out, state)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisTrackerSaveCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		enginesRaw   string
		brandName    string
		brandDomain  string
		aliasesRaw   string
		country      string
		locationCode int
		language     string
	)

	cmd := &cobra.Command{
		Use:   "save",
		Short: "Create or update AI visibility tracker engines, target brand, and market",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			var in aivis.SaveTrackerInput
			if flags.Changed("brand-name") {
				v := brandName
				in.TargetBrandName = &v
			}
			if flags.Changed("brand-domain") {
				v := brandDomain
				in.TargetBrandDomain = &v
			}
			if flags.Changed("aliases") {
				list := splitCSVStrings(aliasesRaw)
				in.BrandAliases = &list
			}
			if flags.Changed("engines") {
				in.Engines = parseEnginesCSV(enginesRaw)
			}
			if flags.Changed("country") {
				v := country
				in.CountryCode = &v
			}
			if flags.Changed("location-code") {
				v := locationCode
				in.LocationCode = &v
			}
			if flags.Changed("language") {
				v := language
				in.LanguageCode = &v
			}

			res, err := svcs.aivisConfig.SaveTracker(ctx, projectID, in)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			tr := res.State.Tracker
			if tr == nil {
				_, err = fmt.Fprintln(out, "Saved tracker")
				return err
			}
			_, err = fmt.Fprintf(out, "Saved tracker %s (engines=%s, market=%s/%s)\n",
				tr.ID.String(), joinEngines(tr.ActiveEngines), tr.CountryCode, tr.LanguageCode)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&enginesRaw, "engines", "", "Comma-separated engines (chatgpt,gemini,google_ai_overview,google_ai_mode,claude,perplexity)")
	flags.StringVar(&brandName, "brand-name", "", "Target brand display name override")
	flags.StringVar(&brandDomain, "brand-domain", "", "Target brand hostname override")
	flags.StringVar(&aliasesRaw, "aliases", "", "Comma-separated target brand aliases (max 20)")
	flags.StringVar(&country, "country", "", "ISO 3166-1 alpha-2 country code override")
	flags.IntVar(&locationCode, "location-code", 0, "DataForSEO market location_code override")
	flags.StringVar(&language, "language", "", "Market language code override")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisTrackerScheduleCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		enabled    bool
		interval   string
		hour       int
		minute     int
		weekday    int
		timezone   string
	)

	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Enable, pause, or adjust recurring AI visibility schedule",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			in := aivis.SetScheduleInput{
				Enabled: enabled,
			}
			if flags.Changed("interval") {
				iv := aivis.ScheduleInterval(strings.ToLower(strings.TrimSpace(interval)))
				in.ScheduleInterval = &iv
			}

			anyTimeFlag := flags.Changed("hour") || flags.Changed("minute") || flags.Changed("weekday") || flags.Changed("timezone")
			if anyTimeFlag {
				if !flags.Changed("hour") || !flags.Changed("minute") {
					return fmt.Errorf("%w: both --hour and --minute are required when setting cron schedule time", domain.ErrValidation)
				}
				st := &aivis.ScheduleTime{
					Hour:     hour,
					Minute:   minute,
					TimeZone: strings.TrimSpace(timezone),
				}
				if flags.Changed("weekday") {
					wd := weekday
					st.Weekday = &wd
				}
				in.ScheduleTime = st
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			res, err := svcs.aivisConfig.SetSchedule(ctx, projectID, in)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			statusStr := "paused"
			schedInterval := aivis.ScheduleIntervalWeekly
			var nextCheckAt *time.Time
			if res.State.Tracker != nil {
				if res.State.Tracker.Enabled {
					statusStr = "enabled"
				}
				schedInterval = res.State.Tracker.ScheduleInterval
				nextCheckAt = res.State.Tracker.NextCheckAt
			}
			if _, err := fmt.Fprintf(out, "Schedule %s (%s, next=%s)\n",
				statusStr, schedInterval, formatOptionalTime(nextCheckAt)); err != nil {
				return err
			}
			if res.BaselineRun != nil {
				_, err = fmt.Fprintf(out, "Baseline run queued: %s (status=%s)\n", res.BaselineRun.ID.String(), res.BaselineRun.Status)
				return err
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.BoolVar(&enabled, "enabled", false, "Enable or pause the recurring tracker schedule (required)")
	flags.StringVar(&interval, "interval", "", "Recurring schedule cadence: daily, weekly, or monthly")
	flags.IntVar(&hour, "hour", 0, "Wall-clock hour (0..23) for daily or weekly cron schedules")
	flags.IntVar(&minute, "minute", 0, "Wall-clock minute (0..59) for daily or weekly cron schedules")
	flags.IntVar(&weekday, "weekday", 1, "Day of week (0=Sunday..6=Saturday) for weekly cron schedules")
	flags.StringVar(&timezone, "timezone", "UTC", "IANA timezone name for cron schedules")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("enabled")
	return cmd
}

// --- Group 2: prompts (list|add|edit|archive|generate|import|export) ---

func newAIVisPromptsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	promptsCmd := &cobra.Command{
		Use:   "prompts",
		Short: "Manage immutable tracked prompts, LLM suggestions, and CSV import/export",
	}
	promptsCmd.AddCommand(
		newAIVisPromptsListCmd(deps, gf),
		newAIVisPromptsAddCmd(deps, gf),
		newAIVisPromptsEditCmd(deps, gf),
		newAIVisPromptsArchiveCmd(deps, gf),
		newAIVisPromptsGenerateCmd(deps, gf),
		newAIVisPromptsImportCmd(deps, gf),
		newAIVisPromptsExportCmd(deps, gf),
	)
	return promptsCmd
}

func newAIVisPromptsListCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef      string
		includeArchived bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List tracked prompts for a project",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			state, err := svcs.aivisConfig.GetTracker(ctx, projectID)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			prompts := make([]aivis.PromptView, 0, len(state.Prompts))
			for _, p := range state.Prompts {
				if !includeArchived && p.ArchivedAt != nil {
					continue
				}
				prompts = append(prompts, p)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{"prompts": prompts})
			}

			tw := newTabWriter(out)
			if _, err := fmt.Fprintln(tw, "ID\tTOPIC\tSTATUS\tBRANDED\tTEXT"); err != nil {
				return err
			}
			for _, p := range prompts {
				status := "active"
				if p.ArchivedAt != nil {
					status = "archived"
				} else if p.Paused {
					status = "paused"
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					p.ID.String(), p.Topic, status, strconv.FormatBool(p.Branded), p.Text); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.BoolVar(&includeArchived, "include-archived", false, "Include archived prompt versions")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisPromptsAddCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		text       string
		topic      string
		paused     bool
	)

	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add a tracked prompt to the project's AI visibility tracker",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			item := aivis.PromptPatchItem{Text: text}
			if cmd.Flags().Changed("topic") {
				t := topic
				item.Topic = &t
			}
			if cmd.Flags().Changed("paused") {
				p := paused
				item.Paused = &p
			}

			res, err := svcs.aivisConfig.SaveTracker(ctx, projectID, aivis.SaveTrackerInput{
				Prompts: []aivis.PromptPatchItem{item},
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			_, err = fmt.Fprintf(out, "Prompts updated (created=%d restored=%d skipped=%d)\n",
				res.Created, res.Restored, res.Skipped)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&text, "text", "", "Prompt text to track (required)")
	flags.StringVar(&topic, "topic", aivis.DefaultTopic, "Prompt topic group")
	flags.BoolVar(&paused, "paused", false, "Create prompt in paused state")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("text")
	return cmd
}

func newAIVisPromptsEditCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		text       string
		topic      string
		paused     bool
	)

	cmd := &cobra.Command{
		Use:   "edit <prompt-id>",
		Short: "Edit prompt metadata or create an immutable replacement prompt on text change",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			promptID, err := parseUUIDArg(args[0], "prompt-id")
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			if !flags.Changed("text") && !flags.Changed("topic") && !flags.Changed("paused") {
				return fmt.Errorf("%w: specify at least one of --text, --topic, or --paused", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			resolvedText := text
			if !flags.Changed("text") {
				state, gErr := svcs.aivisConfig.GetTracker(ctx, projectID)
				if gErr != nil {
					return sanitizeAIVisCLIError(svcs.cfg, gErr)
				}
				found := false
				for _, p := range state.Prompts {
					if p.ID == promptID && p.ArchivedAt == nil {
						resolvedText = p.Text
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("%w: prompt %s not found", domain.ErrNotFound, promptID)
				}
			}

			idCopy := promptID
			item := aivis.PromptPatchItem{
				ID:   &idCopy,
				Text: resolvedText,
			}
			if flags.Changed("topic") {
				t := topic
				item.Topic = &t
			}
			if flags.Changed("paused") {
				p := paused
				item.Paused = &p
			}

			res, err := svcs.aivisConfig.SaveTracker(ctx, projectID, aivis.SaveTrackerInput{
				Prompts: []aivis.PromptPatchItem{item},
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			_, err = fmt.Fprintf(out, "Prompt edit applied (created=%d updated=%d restored=%d archived=%d)\n",
				res.Created, res.Updated, res.Restored, res.Archived)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&text, "text", "", "Replacement prompt text (archives old prompt and creates linked replacement)")
	flags.StringVar(&topic, "topic", "", "Updated prompt topic")
	flags.BoolVar(&paused, "paused", false, "Set paused state")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisPromptsArchiveCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "archive <prompt-id>",
		Short: "Archive an active tracked prompt while preserving historical observations",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			promptID, err := parseUUIDArg(args[0], "prompt-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			state, err := svcs.aivisConfig.GetTracker(ctx, projectID)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}
			if !state.Configured {
				return aivis.ErrTrackerRequired("")
			}
			found := false
			for _, p := range state.Prompts {
				if p.ID == promptID && p.ArchivedAt == nil {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("%w: prompt %s not found", domain.ErrNotFound, promptID)
			}

			res, err := svcs.aivisConfig.SaveTracker(ctx, projectID, aivis.SaveTrackerInput{
				ArchivePromptIDs: []uuid.UUID{promptID},
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			_, err = fmt.Fprintf(out, "Archived prompt %s (archived=%d)\n", promptID.String(), res.Archived)
			return err
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisPromptsGenerateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		topic        string
		exclude      []string
		locationCode int
		language     string
		estimateOnly bool
		maxCostUSD   float64
	)

	cmd := &cobra.Command{
		Use:   "generate",
		Short: "Generate B2B buyer prompt suggestions using the configured LLM (saves nothing)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			in := aivis.GeneratePromptsInput{
				Topic:          topic,
				ExcludePrompts: exclude,
				LocationCode:   locationCode,
				LanguageCode:   language,
				EstimateOnly:   estimateOnly,
			}
			if cmd.Flags().Changed("max-cost-usd") {
				v := maxCostUSD
				in.MaxCostUSD = &v
			}

			res, err := svcs.aivisConfig.GeneratePrompts(ctx, projectID, in)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			if estimateOnly {
				_, err = fmt.Fprintf(out, "estimated_cost_usd: $%.6f\n", res.EstimatedCostUSD)
				return err
			}
			if _, err := fmt.Fprintf(out, "topic: %s\n", res.Topic); err != nil {
				return err
			}
			for i, p := range res.Prompts {
				if _, err := fmt.Fprintf(out, "%d. %s\n", i+1, p); err != nil {
					return err
				}
			}
			if res.ActualCostUSD > 0 {
				if _, err := fmt.Fprintf(out, "actual_cost_usd: $%.6f\n", res.ActualCostUSD); err != nil {
					return err
				}
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&topic, "topic", "", "Optional target topic name")
	flags.StringArrayVar(&exclude, "exclude", nil, "Prompt text to exclude from suggestions (repeatable, max 10)")
	flags.IntVar(&locationCode, "location-code", 0, "Market location_code override")
	flags.StringVar(&language, "language", "", "Market language code override")
	flags.BoolVar(&estimateOnly, "estimate-only", false, "Estimate LLM suggestion cost without making an outbound call")
	flags.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Maximum USD ceiling for this generation call")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisPromptsImportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		filePath   string
	)

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Atomically import tracked prompts from a UTF-8 CSV file (or - for stdin)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			csvData, err := readBoundedCSVFile(cmd.InOrStdin(), filePath)
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			res, err := svcs.aivisConfig.ImportPromptsCSV(ctx, projectID, csvData)
			if err != nil {
				if len(res.Errors) > 0 {
					parts := make([]string, 0, len(res.Errors))
					for _, re := range res.Errors {
						parts = append(parts, fmt.Sprintf("row %d: %s", re.Row, re.Reason))
					}
					return fmt.Errorf("%w: %s", domain.ErrValidation, strings.Join(parts, "; "))
				}
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			_, err = fmt.Fprintf(out, "Imported prompts (created=%d restored=%d skipped=%d)\n",
				res.Created, res.Restored, res.Skipped)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&filePath, "file", "", "Path to UTF-8 CSV file with prompt[,topic,paused] headers, or - for stdin (required)")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

func newAIVisPromptsExportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef      string
		includeArchived bool
		outputPath      string
	)

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export tracked prompts as formula-neutralized CSV to stdout or --output",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			csvBytes, err := svcs.aivisConfig.ExportPromptsCSV(ctx, projectID, includeArchived)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			if trimmedOut := strings.TrimSpace(outputPath); trimmedOut != "" {
				if err := writeExportFileAtomically0600(trimmedOut, csvBytes); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(errOut, "Exported prompts CSV (%d bytes) to %s\n", len(csvBytes), trimmedOut)
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, map[string]any{
						"output": trimmedOut,
						"bytes":  len(csvBytes),
					})
				}
				return nil
			}
			_, err = out.Write(csvBytes)
			return err
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.BoolVar(&includeArchived, "include-archived", false, "Include archived prompt versions")
	flags.StringVar(&outputPath, "output", "", "Destination file path (mode 0600); writes to stdout when omitted")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// --- Group 3: estimate ---

func newAIVisEstimateCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		interval     string
		promptIDsRaw string
	)

	cmd := &cobra.Command{
		Use:   "estimate",
		Short: "Project scheduled, live run-now, and monthly USD costs offline (zero egress)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			var in aivis.EstimateCostInput
			if flags.Changed("interval") {
				iv := aivis.ScheduleInterval(strings.ToLower(strings.TrimSpace(interval)))
				in.ScheduleInterval = &iv
			}
			if flags.Changed("prompt-ids") {
				ids, err := parseUUIDListCSV(promptIDsRaw, "prompt-ids")
				if err != nil {
					return err
				}
				in.PromptIDs = ids
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			est, err := svcs.aivisConfig.EstimateCost(ctx, projectID, in)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{"estimate": est})
			}
			return writeAIVisEstimateText(out, est)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&interval, "interval", "", "Hypothetical schedule cadence: daily, weekly, or monthly")
	flags.StringVar(&promptIDsRaw, "prompt-ids", "", "Optional comma-separated active prompt UUIDs")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// --- Group 4: run ---

type aivisCLIProgressPrinter struct {
	mu        sync.Mutex
	w         io.Writer
	projectID uuid.UUID
	runID     uuid.UUID
	doneCh    chan struct{}
	doneOnce  sync.Once
}

func newAIVisCLIProgressPrinter(w io.Writer) *aivisCLIProgressPrinter {
	return &aivisCLIProgressPrinter{
		w:      w,
		doneCh: make(chan struct{}),
	}
}

func (p *aivisCLIProgressPrinter) SetProjectID(id uuid.UUID) {
	p.mu.Lock()
	p.projectID = id
	p.mu.Unlock()
}

func (p *aivisCLIProgressPrinter) SetRunID(id uuid.UUID) {
	p.mu.Lock()
	p.runID = id
	p.mu.Unlock()
}

func (p *aivisCLIProgressPrinter) Done() <-chan struct{} {
	return p.doneCh
}

func (p *aivisCLIProgressPrinter) Publish(event string, payload any) {
	if event != aivis.EventAIVisProgress {
		return
	}
	var ev aivis.ProgressEvent
	switch v := payload.(type) {
	case aivis.ProgressEvent:
		ev = v
	case *aivis.ProgressEvent:
		if v == nil {
			return
		}
		ev = *v
	default:
		return
	}

	p.mu.Lock()
	targetRun := p.runID
	targetProject := p.projectID
	if targetRun != uuid.Nil {
		if ev.RunID != targetRun {
			p.mu.Unlock()
			return
		}
	} else if targetProject != uuid.Nil && ev.ProjectID != targetProject {
		p.mu.Unlock()
		return
	}

	shortID := ev.RunID.String()
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	line := fmt.Sprintf("[aivis %s] phase=%s status=%s answered=%d/%d no_answer=%d failed=%d pending=%d",
		shortID, ev.Phase, ev.Status, ev.Answered, ev.Expected, ev.NoAnswer, ev.Failed, ev.Pending)
	if ev.EvaluatorDegraded {
		line += " [DEGRADED]"
	}
	if p.w != nil {
		_, _ = fmt.Fprintln(p.w, line)
	}
	p.mu.Unlock()

	if isAIVisRunPublished(ev.Status) {
		p.doneOnce.Do(func() {
			close(p.doneCh)
		})
	}
}

func isAIVisRunPublished(status string) bool {
	return status != "" && status != aivis.RunStatusQueued && status != aivis.RunStatusRunning
}

func newAIVisRunCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef   string
		estimateOnly bool
		maxCostUSD   float64
		promptIDsRaw string
		wait         bool
		reEvalRunID  string
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Estimate, start, wait on, or offline re-evaluate an AI visibility run",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			reEvalMode := flags.Changed("re-evaluate") || strings.TrimSpace(reEvalRunID) != ""
			if reEvalMode {
				if estimateOnly || wait || flags.Changed("max-cost-usd") || flags.Changed("prompt-ids") {
					return fmt.Errorf("%w: --re-evaluate cannot be combined with --estimate-only, --wait, --max-cost-usd, or --prompt-ids", domain.ErrValidation)
				}
				runID, err := parseUUIDArg(reEvalRunID, "re-evaluate")
				if err != nil {
					return err
				}

				ctx := commandContext(cmd)
				svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
				if err != nil {
					return err
				}
				defer svcs.Close()

				projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
				if err != nil {
					return err
				}

				res, err := svcs.aivisResults.ReEvaluateRun(ctx, projectID, runID, nil)
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}

				out := cmd.OutOrStdout()
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisReEvaluateText(out, res)
			}

			var promptIDs []uuid.UUID
			if flags.Changed("prompt-ids") {
				ids, err := parseUUIDListCSV(promptIDsRaw, "prompt-ids")
				if err != nil {
					return err
				}
				promptIDs = ids
			}

			if estimateOnly {
				ctx := commandContext(cmd)
				svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
				if err != nil {
					return err
				}
				defer svcs.Close()

				projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
				if err != nil {
					return err
				}

				est, err := svcs.aivisConfig.EstimateCost(ctx, projectID, aivis.EstimateCostInput{
					PromptIDs: promptIDs,
				})
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}

				out := cmd.OutOrStdout()
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, map[string]any{
						"estimate_only": true,
						"estimate":      est,
					})
				}
				return writeAIVisEstimateText(out, est)
			}

			if !flags.Changed("max-cost-usd") {
				return fmt.Errorf("%w: --max-cost-usd is required (or pass --estimate-only)", domain.ErrValidation)
			}

			baseCtx := commandContext(cmd)
			sigCtx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()

			var printer *aivisCLIProgressPrinter
			var broker jobs.EventPublisher
			if wait {
				printer = newAIVisCLIProgressPrinter(cmd.ErrOrStderr())
				broker = printer
			}

			svcs, err := openDBServicesWithDeps(sigCtx, cmd, gf, deps, broker)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(sigCtx, svcs.projects, projectRef)
			if err != nil {
				return err
			}
			if printer != nil {
				printer.SetProjectID(projectID)
			}

			created, err := svcs.aivisConfig.RunCheck(sigCtx, projectID, aivis.RunCheckInput{
				MaxCostUSD: maxCostUSD,
				PromptIDs:  promptIDs,
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if !wait {
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, created)
				}
				_, err = fmt.Fprintf(out, "Started run %s (job=%s, observations=%d)\n",
					created.Run.ID.String(), created.JobID.String(), created.Run.ExpectedCount)
				return err
			}

			printer.SetRunID(created.Run.ID)

			if err := svcs.jobsEngine.Start(sigCtx); err != nil {
				return fmt.Errorf("start local jobs engine: %w", err)
			}
			defer func() {
				_ = svcs.jobsEngine.Shutdown(context.Background())
			}()
			svcs.jobsEngine.Wake()

			finalRun, err := waitForAIVisRunPublished(sigCtx, svcs.aivisResults, svcs.jobsRepo, projectID, created.Run.ID, printer.Done())
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			if svcs.cfg.Format == config.FormatJSON {
				if err := writeIndentedJSON(out, aivis.RunCheckResult{
					Run:   finalRun,
					JobID: created.JobID,
				}); err != nil {
					return err
				}
			} else {
				if err := writeAIVisRunStatusText(out, finalRun); err != nil {
					return err
				}
			}

			if finalRun.Status == aivis.RunStatusFailed {
				return fmt.Errorf("AI visibility run %s ended with status failed", finalRun.ID)
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.BoolVar(&estimateOnly, "estimate-only", false, "Print cost projection and exit 0 with zero outbound paid calls")
	flags.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Maximum USD spend ceiling for this run (> 0 and <= 100)")
	flags.StringVar(&promptIDsRaw, "prompt-ids", "", "Optional comma-separated active prompt UUIDs for a spot check")
	flags.BoolVar(&wait, "wait", false, "Run local worker until initial run publication and stream progress to stderr")
	flags.StringVar(&reEvalRunID, "re-evaluate", "", "Replay an existing finished run offline through the active evaluator (zero DataForSEO calls)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// waitForAIVisRunPublished polls ai_runs.status and returns as soon as the run leaves
// ('queued', 'running') — i.e. live completion or 30m finalize_initial. If the linked
// job transitions to jobs.StatusSleeping for 23h late_read backfill, this returns
// immediately without blocking on the sleep timer.
func waitForAIVisRunPublished(
	ctx context.Context,
	resultsSvc *aivis.ResultsService,
	jobsRepo *jobs.Repository,
	projectID, runID uuid.UUID,
	doneCh <-chan struct{},
) (aivis.RunView, error) {
	ticker := time.NewTicker(aivisWaitPollInterval)
	defer ticker.Stop()

	checkOnce := func() (aivis.RunView, bool, error) {
		cur, err := resultsSvc.GetRun(ctx, projectID, runID)
		if err != nil {
			return aivis.RunView{}, false, err
		}
		if !isAIVisRunPublished(cur.Status) {
			return cur, false, nil
		}
		// Give the local worker a brief moment to persist jobs.status = completed|partial|failed|sleeping
		// before Shutdown cancels worker contexts. Never wait past StatusSleeping (23h late_read).
		if cur.JobID != nil && jobsRepo != nil {
			settleDeadline := time.Now().Add(aivisJobSettleDeadline)
			for time.Now().Before(settleDeadline) {
				j, jErr := jobsRepo.GetJob(ctx, *cur.JobID)
				if jErr != nil || j.Status.IsTerminal() || j.Status == jobs.StatusSleeping {
					break
				}
				select {
				case <-ctx.Done():
					return cur, true, ctx.Err()
				case <-time.After(aivisJobSettleTick):
				}
			}
		}
		return cur, true, nil
	}

	if cur, done, err := checkOnce(); err != nil || done {
		return cur, err
	}

	for {
		select {
		case <-ctx.Done():
			return aivis.RunView{}, ctx.Err()
		case <-doneCh:
			doneCh = nil
			if cur, done, err := checkOnce(); err != nil || done {
				return cur, err
			}
		case <-ticker.C:
			if cur, done, err := checkOnce(); err != nil || done {
				return cur, err
			}
		}
	}
}

// --- Group 5: status ---

func newAIVisStatusCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "status <run-id>",
		Short: "Inspect AI visibility run progress, per-engine counts, and late-read deadline",
		Args:  validationArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			runID, err := parseUUIDArg(args[0], "run-id")
			if err != nil {
				return err
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			run, err := svcs.aivisResults.GetRun(ctx, projectID, runID)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, map[string]any{"run": run})
			}
			return writeAIVisRunStatusText(out, run)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// --- Group 6: results ---

func newAIVisResultsCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef      string
		runFlag         string
		topic           string
		enginesRaw      string
		branded         string
		competitorGap   bool
		observationFlag string
		fullAnswer      bool
		sourcesMode     bool
		groupBy         string
		ownership       string
		promptFlag      string
		includeHistory  bool
		cursor          string
		limit           int
	)

	cmd := &cobra.Command{
		Use:   "results",
		Short: "Inspect AI visibility observations, brand summaries, answer details, or cited sources",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			hasObservation := strings.TrimSpace(observationFlag) != ""
			if hasObservation && sourcesMode {
				return fmt.Errorf("%w: specify at most one of --observation or --sources", domain.ErrValidation)
			}
			if flags.Changed("limit") && (limit < 1 || limit > aivis.MaxResultsLimit) {
				return fmt.Errorf("%w: --limit must be between 1 and %d", domain.ErrValidation, aivis.MaxResultsLimit)
			}

			var runID *uuid.UUID
			if strings.TrimSpace(runFlag) != "" {
				parsed, err := parseUUIDArg(runFlag, "run")
				if err != nil {
					return err
				}
				runID = &parsed
			}
			var promptID *uuid.UUID
			if strings.TrimSpace(promptFlag) != "" {
				parsed, err := parseUUIDArg(promptFlag, "prompt")
				if err != nil {
					return err
				}
				promptID = &parsed
			}
			var engines []aivis.Engine
			if flags.Changed("engines") {
				engines = parseEnginesCSV(enginesRaw)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if hasObservation {
				obsID, err := parseUUIDArg(observationFlag, "observation")
				if err != nil {
					return err
				}
				ans, err := svcs.aivisResults.GetAnswer(ctx, projectID, obsID, fullAnswer)
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, ans)
				}
				return writeAIVisAnswerText(out, ans)
			}

			if sourcesMode {
				res, err := svcs.aivisResults.GetSources(ctx, projectID, aivis.SourcesQueryInput{
					RunID:          runID,
					Topic:          strings.TrimSpace(topic),
					Engines:        engines,
					PromptID:       promptID,
					IncludeHistory: includeHistory,
					CompetitorGap:  competitorGap,
					Branded:        strings.TrimSpace(branded),
					GroupBy:        strings.TrimSpace(groupBy),
					Ownership:      strings.TrimSpace(ownership),
					Cursor:         strings.TrimSpace(cursor),
					Limit:          limit,
				})
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisSourcesText(out, res)
			}

			res, err := svcs.aivisResults.GetResults(ctx, projectID, aivis.ResultsQueryInput{
				RunID:          runID,
				Topic:          strings.TrimSpace(topic),
				Engines:        engines,
				PromptID:       promptID,
				IncludeHistory: includeHistory,
				CompetitorGap:  competitorGap,
				Branded:        strings.TrimSpace(branded),
				Cursor:         strings.TrimSpace(cursor),
				Limit:          limit,
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeAIVisResultsText(out, res)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&runFlag, "run", "", "Specific run UUID (defaults to latest baseline or scheduled run)")
	flags.StringVar(&topic, "topic", "", "Filter by prompt topic")
	flags.StringVar(&enginesRaw, "engines", "", "Filter by comma-separated engines")
	flags.StringVar(&branded, "branded", "neutral", "Branded prompt filter: neutral, branded, or all")
	flags.BoolVar(&competitorGap, "competitor-gap", false, "Only rows where a competitor was mentioned/cited and target brand was absent")
	flags.StringVar(&observationFlag, "observation", "", "Drill into one observation UUID (answer text, spans, and citations)")
	flags.BoolVar(&fullAnswer, "full", false, "Return full untruncated answer text when --observation is set")
	flags.BoolVar(&sourcesMode, "sources", false, "Aggregate cited URLs/domains across answered observations")
	flags.StringVar(&groupBy, "group-by", "url", "Aggregation granularity for --sources: url or domain")
	flags.StringVar(&ownership, "ownership", "all", "Ownership filter for --sources: all, own, competitor, or other")
	flags.StringVar(&promptFlag, "prompt", "", "Filter by specific prompt UUID")
	flags.BoolVar(&includeHistory, "include-history", false, "Include up to 50 recent runs for --prompt")
	flags.StringVar(&cursor, "cursor", "", "Opaque pagination offset cursor")
	flags.IntVar(&limit, "limit", aivis.DefaultResultsLimit, "Maximum rows per page (1..500)")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// --- Group 7: trend ---

func newAIVisTrendCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef string
		days       int
		branded    string
	)

	cmd := &cobra.Command{
		Use:   "trend",
		Short: "Compute 90%-coverage-gated 6-tuple matched-cells AI visibility trends",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			res, err := svcs.aivisResults.GetTrend(ctx, projectID, days, strings.TrimSpace(branded))
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeAIVisTrendText(out, res)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.IntVar(&days, "days", 7, "Comparison window in days: 7, 28, or 90")
	flags.StringVar(&branded, "branded", "neutral", "Branded prompt filter: neutral, branded, or all")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// --- Group 8: export ---

func newAIVisExportCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef    string
		runFlag       string
		exportFormat  string
		topic         string
		enginesRaw    string
		branded       string
		competitorGap bool
		promptFlag    string
		outputPath    string
	)

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export AI visibility run observations, mentions, and citations as JSON or formula-safe CSV",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			normFmt := strings.ToLower(strings.TrimSpace(exportFormat))
			if normFmt == "" {
				normFmt = "json"
			}
			if normFmt != "json" && normFmt != "csv" {
				return fmt.Errorf("%w: invalid --format %q: must be json or csv", domain.ErrValidation, exportFormat)
			}

			var runID *uuid.UUID
			if strings.TrimSpace(runFlag) != "" {
				parsed, err := parseUUIDArg(runFlag, "run")
				if err != nil {
					return err
				}
				runID = &parsed
			}
			var promptID *uuid.UUID
			if strings.TrimSpace(promptFlag) != "" {
				parsed, err := parseUUIDArg(promptFlag, "prompt")
				if err != nil {
					return err
				}
				promptID = &parsed
			}
			var engines []aivis.Engine
			if cmd.Flags().Changed("engines") {
				engines = parseEnginesCSV(enginesRaw)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			meta, err := svcs.aivisResults.CreateExport(ctx, projectID, aivis.ExportInput{
				RunID:         runID,
				Topic:         strings.TrimSpace(topic),
				Engines:       engines,
				PromptID:      promptID,
				CompetitorGap: competitorGap,
				Branded:       strings.TrimSpace(branded),
				Format:        normFmt,
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			ef, err := svcs.aivisResults.OpenExport(ctx, projectID, meta.ExportID)
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}
			defer func() { _ = ef.Close() }()

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			if trimmedOut := strings.TrimSpace(outputPath); trimmedOut != "" {
				raw, rErr := io.ReadAll(ef.Reader)
				if rErr != nil {
					return fmt.Errorf("read export payload: %w", rErr)
				}
				if err := writeExportFileAtomically0600(trimmedOut, raw); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(errOut, "Exported %d rows (%s) to %s\n", meta.RowCount, meta.Format, trimmedOut)
				if meta.Format == "json" {
					return writeIndentedJSON(out, map[string]any{
						"export_id": meta.ExportID,
						"run_id":    meta.RunID,
						"format":    meta.Format,
						"row_count": meta.RowCount,
						"output":    trimmedOut,
					})
				}
				return nil
			}

			if _, err := io.Copy(out, ef.Reader); err != nil {
				return fmt.Errorf("write export to stdout: %w", err)
			}
			_, _ = fmt.Fprintf(errOut, "Exported %d rows (%s) from run %s\n", meta.RowCount, meta.Format, meta.RunID.String())
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&runFlag, "run", "", "Specific run UUID (defaults to latest baseline or scheduled run)")
	flags.StringVar(&exportFormat, "format", "json", "Export format: json or csv")
	flags.StringVar(&topic, "topic", "", "Filter by prompt topic")
	flags.StringVar(&enginesRaw, "engines", "", "Filter by comma-separated engines")
	flags.StringVar(&branded, "branded", "neutral", "Branded prompt filter: neutral, branded, or all")
	flags.BoolVar(&competitorGap, "competitor-gap", false, "Only competitor-gap observations")
	flags.StringVar(&promptFlag, "prompt", "", "Filter by specific prompt UUID")
	flags.StringVar(&outputPath, "output", "", "Destination file path (mode 0600); writes to stdout when omitted")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

// --- Parsing, File I/O, and Text Renderers ---

func splitCSVStrings(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseEnginesCSV(raw string) []aivis.Engine {
	parts := splitCSVStrings(raw)
	out := make([]aivis.Engine, 0, len(parts))
	for _, p := range parts {
		out = append(out, aivis.Engine(strings.ToLower(p)))
	}
	return out
}

func joinEngines(engines []aivis.Engine) string {
	parts := make([]string, 0, len(engines))
	for _, e := range engines {
		parts = append(parts, string(e))
	}
	return strings.Join(parts, ",")
}

func parseUUIDListCSV(raw, label string) ([]uuid.UUID, error) {
	parts := splitCSVStrings(raw)
	if len(parts) == 0 {
		return nil, fmt.Errorf("%w: --%s must contain at least one UUID", domain.ErrValidation, label)
	}
	out := make([]uuid.UUID, 0, len(parts))
	for _, p := range parts {
		id, err := parseUUIDArg(p, label)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func readBoundedCSVFile(stdin io.Reader, path string) ([]byte, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: --file is required", domain.ErrValidation)
	}
	var r io.Reader
	if trimmed == "-" {
		if stdin == nil {
			return nil, fmt.Errorf("%w: --file - requires stdin", domain.ErrValidation)
		}
		r = stdin
	} else {
		f, err := os.Open(trimmed)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%w: --file %q does not exist", domain.ErrValidation, trimmed)
			}
			return nil, fmt.Errorf("%w: cannot open --file %q: %v", domain.ErrValidation, trimmed, err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	raw, err := io.ReadAll(io.LimitReader(r, aivis.MaxPromptsCSVBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to read --file %q: %v", domain.ErrValidation, trimmed, err)
	}
	if len(raw) > aivis.MaxPromptsCSVBytes {
		return nil, fmt.Errorf("%w: CSV file exceeds %d bytes", domain.ErrValidation, aivis.MaxPromptsCSVBytes)
	}
	return raw, nil
}

func writeExportFileAtomically0600(targetPath string, content []byte) error {
	cleaned := strings.TrimSpace(targetPath)
	if cleaned == "" {
		return fmt.Errorf("%w: --output path must not be blank", domain.ErrValidation)
	}
	if info, err := os.Stat(cleaned); err == nil && info.IsDir() {
		return fmt.Errorf("%w: --output path %q is a directory", domain.ErrValidation, cleaned)
	}
	dir := filepath.Dir(cleaned)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create output directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".aivis-export.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp export file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp export file: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp export file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp export file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp export file: %w", err)
	}
	if err := os.Rename(tmpPath, cleaned); err != nil {
		return fmt.Errorf("install export file %s: %w", cleaned, err)
	}
	cleanup = false
	if err := os.Chmod(cleaned, 0o600); err != nil {
		return fmt.Errorf("enforce export file permissions: %w", err)
	}
	return nil
}

func writeAIVisTrackerStateText(w io.Writer, state aivis.TrackerState) error {
	if _, err := fmt.Fprintf(w, "configured: %t\n", state.Configured); err != nil {
		return err
	}
	if state.Tracker != nil {
		tr := state.Tracker
		targetBrand := "-"
		for _, b := range state.Brands {
			if b.IsTarget {
				targetBrand = fmt.Sprintf("%s (%s)", b.Name, b.Domain)
				break
			}
		}
		schedState := "paused"
		if tr.Enabled {
			schedState = "enabled"
		}
		activeCount, pausedCount, archivedCount := 0, 0, 0
		for _, p := range state.Prompts {
			if p.ArchivedAt != nil {
				archivedCount++
			} else if p.Paused {
				pausedCount++
			} else {
				activeCount++
			}
		}

		lines := [][2]string{
			{"tracker_id", tr.ID.String()},
			{"target_brand", targetBrand},
			{"engines", joinEngines(tr.ActiveEngines)},
			{"market", fmt.Sprintf("%s/%s (location_code=%d)", tr.CountryCode, tr.LanguageCode, tr.LocationCode)},
			{"schedule", fmt.Sprintf("%s (%s, next=%s)", schedState, tr.ScheduleInterval, formatOptionalTime(tr.NextCheckAt))},
			{"prompts", fmt.Sprintf("active=%d paused=%d archived=%d topics=%d", activeCount, pausedCount, archivedCount, len(state.Topics))},
		}
		for _, kv := range lines {
			if _, err := fmt.Fprintf(w, "%s: %s\n", kv[0], kv[1]); err != nil {
				return err
			}
		}
		if tr.LastSkipReason != nil && *tr.LastSkipReason != "" {
			if _, err := fmt.Fprintf(w, "last_skip_reason: %s\n", *tr.LastSkipReason); err != nil {
				return err
			}
		}
	}
	if _, err := fmt.Fprintf(w, "provider_configured: %t\n", state.ProviderConfigured); err != nil {
		return err
	}
	if strings.TrimSpace(state.NextStep) != "" {
		if _, err := fmt.Fprintf(w, "next_step: %s\n", state.NextStep); err != nil {
			return err
		}
	}
	if len(state.RecentRuns) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "RUN_ID\tTRIGGER\tSTATUS\tANSWERED\tEXPECTED\tCREATED_AT"); err != nil {
			return err
		}
		for _, r := range state.RecentRuns {
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n",
				r.ID.String(), r.Trigger, r.Status, r.AnsweredCount, r.ExpectedCount, r.CreatedAt.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
		}
		return tw.Flush()
	}
	return nil
}

func writeAIVisEstimateText(w io.Writer, est aivis.CostEstimate) error {
	tw := newTabWriter(w)
	rows := [][2]string{
		{"PROMPTS", strconv.Itoa(est.PromptCount)},
		{"ENGINES", strconv.Itoa(est.EngineCount)},
		{"OBSERVATIONS", strconv.Itoa(est.Observations)},
		{"SCHEDULED_COST_USD", fmt.Sprintf("$%.4f (%d credits)", est.ScheduledCostUSD, est.CostCredits)},
		{"RUN_NOW_COST_USD", fmt.Sprintf("$%.4f (%d credits)", est.RunNowCostUSD, est.RunNowCostCredits)},
		{"SCHEDULE_INTERVAL", fmt.Sprintf("%s (%d/month)", est.ScheduleInterval, est.ChecksPerMonth)},
		{"MONTHLY_COST_USD", fmt.Sprintf("$%.4f", est.MonthlyCostUSD)},
		{"CURRENCY", est.Currency},
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\n", r[0], r[1]); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, warn := range est.Warnings {
		if _, err := fmt.Fprintf(w, "warning: %s\n", warn); err != nil {
			return err
		}
	}
	return nil
}

func writeAIVisRunStatusText(w io.Writer, run aivis.RunView) error {
	jobStr := "-"
	if run.JobID != nil {
		jobStr = run.JobID.String()
	}
	statusStr := run.Status
	if run.EvaluatorDegraded {
		statusStr += " [DEGRADED]"
	}
	lines := [][2]string{
		{"run_id", run.ID.String()},
		{"project_id", run.ProjectID.String()},
		{"job_id", jobStr},
		{"trigger", run.Trigger},
		{"status", statusStr},
		{"market", fmt.Sprintf("%s/%s (location_code=%d)", run.CountryCode, run.LanguageCode, run.LocationCode)},
		{"evaluator_mode", run.EvaluatorMode},
		{"evaluator_degraded", strconv.FormatBool(run.EvaluatorDegraded)},
		{"observations", fmt.Sprintf("expected=%d answered=%d no_answer=%d failed=%d pending=%d",
			run.ExpectedCount, run.AnsweredCount, run.NoAnswerCount, run.FailedCount, run.PendingCount)},
		{"late_read_deadline", run.LateReadDeadlineAt.UTC().Format(time.RFC3339)},
		{"created_at", run.CreatedAt.UTC().Format(time.RFC3339)},
		{"completed_at", formatOptionalTime(run.CompletedAt)},
	}
	for _, kv := range lines {
		if _, err := fmt.Fprintf(w, "%s: %s\n", kv[0], kv[1]); err != nil {
			return err
		}
	}

	engineOrder := orderedRunEngines(run)
	if len(engineOrder) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "ENGINE\tANSWERED\tNO_ANSWER\tFAILED\tPENDING"); err != nil {
			return err
		}
		for _, eng := range engineOrder {
			c := run.EngineCounts[eng]
			if _, err := fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\n",
				eng, c.Answered, c.NoAnswer, c.Failed, c.Pending); err != nil {
				return err
			}
		}
		return tw.Flush()
	}
	return nil
}

func orderedRunEngines(run aivis.RunView) []aivis.Engine {
	seen := make(map[aivis.Engine]struct{}, len(run.Engines)+len(run.EngineCounts))
	out := make([]aivis.Engine, 0, len(run.Engines)+len(run.EngineCounts))
	for _, e := range run.Engines {
		if _, ok := seen[e]; ok {
			continue
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}
	extra := make([]aivis.Engine, 0)
	for e := range run.EngineCounts {
		if _, ok := seen[e]; ok {
			continue
		}
		extra = append(extra, e)
	}
	slices.Sort(extra)
	return append(out, extra...)
}

func writeAIVisReEvaluateText(w io.Writer, res aivis.ReEvaluateResponse) error {
	badge := ""
	if res.Meta.Degraded || res.Run.EvaluatorDegraded {
		badge = " [DEGRADED]"
	}
	if _, err := fmt.Fprintf(w, "Re-evaluated run %s (observations=%d, status=%s, evaluator=%s)%s\n",
		res.Run.ID.String(), res.EvaluatedObservations, res.Run.Status, res.Meta.EvaluatorMode, badge); err != nil {
		return err
	}
	if len(res.Summaries) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		return writeAIVisBrandSummariesTable(w, res.Summaries)
	}
	return nil
}

func writeAIVisResultsText(w io.Writer, res aivis.ResultsResponse) error {
	runStr := "-"
	if res.RunID != nil {
		runStr = res.RunID.String()
	}
	degraded := res.Meta.Degraded || (res.Run != nil && res.Run.EvaluatorDegraded)
	evalLine := res.Meta.EvaluatorMode
	if evalLine == "" {
		evalLine = config.ModeLocal
	}
	if degraded {
		evalLine += " [DEGRADED]"
	}
	if _, err := fmt.Fprintf(w, "run_id: %s\nevaluator: %s\ncoverage: answered=%d no_answer=%d failed=%d pending=%d expected=%d (%.1f%%)\n",
		runStr, evalLine,
		res.Coverage.Answered, res.Coverage.NoAnswer, res.Coverage.Failed, res.Coverage.Pending, res.Coverage.Expected,
		res.Coverage.CoverageRate*100.0,
	); err != nil {
		return err
	}

	if len(res.Summaries) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if err := writeAIVisBrandSummariesTable(w, res.Summaries); err != nil {
			return err
		}
	}

	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "OBSERVATION_ID\tENGINE\tSTATUS\tMENTION\tCITED\tCOMP_MENTIONS\tSOURCES\tTOPIC\tPROMPT"); err != nil {
		return err
	}
	for _, row := range res.Rows {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%t\t%d\t%d\t%s\t%s\n",
			row.ID.String(), row.Engine, row.Status,
			row.TargetMentioned, row.TargetCited, row.CompetitorMentions, row.SourceCount,
			row.Topic, truncateDisplayText(row.PromptText, aivisPromptTableMaxLen),
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeAIVisBrandSummariesTable(w io.Writer, summaries []aivis.BrandSummary) error {
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "BRAND\tDOMAIN\tTARGET\tANSWERS\tMENTIONS\tMENTION%\tCITATIONS\tCITATION%\tAVG_POS"); err != nil {
		return err
	}
	for _, s := range summaries {
		avgPos := "-"
		if s.AvgPosition != nil {
			avgPos = fmt.Sprintf("%.1f", *s.AvgPosition)
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%t\t%d\t%d\t%s\t%d\t%s\t%s\n",
			s.BrandName, s.BrandDomain, s.IsTargetBrand,
			s.Answers, s.Mentions, formatOptionalPct(s.MentionRate),
			s.Citations, formatOptionalPct(s.CitationRate), avgPos,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeAIVisAnswerText(w io.Writer, ans aivis.AnswerDetailResponse) error {
	evalLine := ans.Meta.EvaluatorMode
	if evalLine == "" {
		evalLine = config.ModeLocal
	}
	if ans.Meta.Degraded {
		evalLine += " [DEGRADED]"
	}
	if _, err := fmt.Fprintf(w, "observation_id: %s\nrun_id: %s\nprompt: %s\ntopic: %s\nengine: %s\nstatus: %s\nevaluator: %s\n",
		ans.Observation.ID.String(), ans.Observation.RunID.String(),
		ans.Observation.PromptText, ans.Observation.Topic, ans.Observation.Engine,
		ans.Observation.Status, evalLine,
	); err != nil {
		return err
	}

	if ans.AnswerText != nil && strings.TrimSpace(*ans.AnswerText) != "" {
		if _, err := fmt.Fprintf(w, "\n--- Answer ---\n%s\n", *ans.AnswerText); err != nil {
			return err
		}
		if ans.Truncated {
			if _, err := fmt.Fprintln(w, "(truncated; pass --full for complete text)"); err != nil {
				return err
			}
		}
	} else if ans.Observation.ErrorCode != nil && *ans.Observation.ErrorCode != "" {
		errMsg := ""
		if ans.Observation.ErrorMessage != nil {
			errMsg = ": " + *ans.Observation.ErrorMessage
		}
		if _, err := fmt.Fprintf(w, "\nerror: %s%s\n", *ans.Observation.ErrorCode, errMsg); err != nil {
			return err
		}
	}

	if len(ans.Mentions) > 0 {
		if _, err := fmt.Fprintln(w, "\n--- Brand Mentions ---"); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "BRAND\tDOMAIN\tTARGET\tMENTIONED\tCITED\tSOURCE\tSPANS\tEXCERPT"); err != nil {
			return err
		}
		answerStr := ""
		if ans.AnswerText != nil {
			answerStr = *ans.AnswerText
		}
		for _, m := range ans.Mentions {
			excerpt := "-"
			if len(m.Spans) > 0 && answerStr != "" {
				excerpt = extractUTF16SpanExcerpt(answerStr, m.Spans[0], aivisExcerptContextU16)
			}
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%t\t%t\t%t\t%s\t%d\t%s\n",
				m.BrandName, m.BrandDomain, m.IsTargetBrand, m.Mentioned, m.Cited, m.MatchSource, len(m.Spans), excerpt); err != nil {
				return err
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(ans.Sources) > 0 {
		if _, err := fmt.Fprintln(w, "\n--- Citations ---"); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "RANK\tOWNERSHIP\tORIGIN\tDOMAIN\tURL"); err != nil {
			return err
		}
		for _, s := range ans.Sources {
			if _, err := fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n",
				s.Rank, s.Ownership, s.SourceOrigin, s.Domain, s.URL); err != nil {
				return err
			}
		}
		return tw.Flush()
	}
	return nil
}

func writeAIVisSourcesText(w io.Writer, res aivis.SourcesResponse) error {
	runStr := "-"
	if res.RunID != nil {
		runStr = res.RunID.String()
	}
	if _, err := fmt.Fprintf(w, "run_id: %s\ngroup_by: %s\nownership: %s\ncoverage: answered=%d/%d (%.1f%%)\n\n",
		runStr, res.GroupBy, res.Ownership,
		res.Coverage.Answered, res.Coverage.Expected, res.Coverage.CoverageRate*100.0); err != nil {
		return err
	}

	tw := newTabWriter(w)
	if res.GroupBy == "domain" {
		if _, err := fmt.Fprintln(tw, "DOMAIN\tOWNERSHIP\tCITATIONS\tANSWERS\tPROMPTS\tURLS\tAVG_RANK"); err != nil {
			return err
		}
		for _, row := range res.Rows {
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%.1f\n",
				row.Domain, row.Ownership, row.Citations, row.AnswerCount, row.PromptCount, row.URLCount, row.AvgRank); err != nil {
				return err
			}
		}
		return tw.Flush()
	}

	if _, err := fmt.Fprintln(tw, "URL\tDOMAIN\tOWNERSHIP\tCITATIONS\tANSWERS\tPROMPTS\tAVG_RANK"); err != nil {
		return err
	}
	for _, row := range res.Rows {
		u := "-"
		if row.URL != nil {
			u = *row.URL
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%.1f\n",
			u, row.Domain, row.Ownership, row.Citations, row.AnswerCount, row.PromptCount, row.AvgRank); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeAIVisTrendText(w io.Writer, res aivis.TrendResult) error {
	degradedTag := ""
	if res.Meta.Degraded {
		degradedTag = " [DEGRADED]"
	}
	if _, err := fmt.Fprintf(w, "comparison: %s (days=%d, branded=%s)%s\ncurrent:  runs=%d answered=%d/%d (coverage=%.1f%%) matched_cells=%d\nprevious: runs=%d answered=%d/%d (coverage=%.1f%%) matched_cells=%d\n",
		res.Comparison, res.Days, res.Branded, degradedTag,
		res.Current.Runs, res.Current.Answered, res.Current.Expected, res.Current.Coverage*100.0, res.Current.MatchedCells,
		res.Previous.Runs, res.Previous.Answered, res.Previous.Expected, res.Previous.Coverage*100.0, res.Previous.MatchedCells,
	); err != nil {
		return err
	}
	if res.Comparison != aivis.ComparisonComparable {
		if _, err := fmt.Fprintf(w, "note: trend deltas suppressed (N/A) because comparison=%s\n", res.Comparison); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}

	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "SCOPE\tMENTION%\tMENTION_DELTA\tCITATION%\tCITATION_DELTA\tCOVERAGE\tMATCHED_CELLS"); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%.1f%%\t%d\n",
		"all_engines",
		formatOptionalPct(res.Mentions.Current),
		formatTrendDelta(res.Comparison, res.Mentions.Change),
		formatOptionalPct(res.Citations.Current),
		formatTrendDelta(res.Comparison, res.Citations.Change),
		res.Current.Coverage*100.0,
		res.Current.MatchedCells,
	); err != nil {
		return err
	}
	for _, eng := range res.Engines {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%.1f%%\t%d\n",
			eng.Engine,
			formatOptionalPct(eng.Mentions.Current),
			formatTrendDelta(eng.Comparison, eng.Mentions.Change),
			formatOptionalPct(eng.Citations.Current),
			formatTrendDelta(eng.Comparison, eng.Citations.Change),
			eng.CurrentCoverage*100.0,
			eng.MatchedCells,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func formatOptionalPct(v *float64) string {
	if v == nil {
		return "N/A"
	}
	return fmt.Sprintf("%.1f%%", *v)
}

func formatTrendDelta(comparison string, change *float64) string {
	if comparison != aivis.ComparisonComparable || change == nil {
		return "N/A"
	}
	return fmt.Sprintf("%+.1fpp", *change)
}

func truncateDisplayText(s string, maxRunes int) string {
	flat := strings.Join(strings.Fields(s), " ")
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func extractUTF16SpanExcerpt(text string, span domain.AIVisibilityTextSpan, pad int) string {
	units := utf16.Encode([]rune(text))
	if len(units) == 0 || span.Start < 0 || span.Start >= len(units) {
		return "-"
	}
	end := span.End
	if end > len(units) {
		end = len(units)
	}
	if end < span.Start {
		end = span.Start
	}
	lo := span.Start - pad
	if lo < 0 {
		lo = 0
	}
	hi := end + pad
	if hi > len(units) {
		hi = len(units)
	}
	// Avoid slicing mid-surrogate pair.
	if lo > 0 && units[lo] >= 0xDC00 && units[lo] <= 0xDFFF {
		lo--
	}
	if hi < len(units) && hi > 0 && units[hi-1] >= 0xD800 && units[hi-1] <= 0xDBFF {
		hi++
	}
	before := string(utf16.Decode(units[lo:span.Start]))
	match := string(utf16.Decode(units[span.Start:end]))
	after := string(utf16.Decode(units[end:hi]))
	excerpt := strings.Join(strings.Fields(before+"["+match+"]"+after), " ")
	if lo > 0 {
		excerpt = "..." + excerpt
	}
	if hi < len(units) {
		excerpt += "..."
	}
	return excerpt
}

// --- Wave 30 Stateless Subcommands: explore, research, brand ---

func validateOptionalCLIMaxCostUSD(cmd *cobra.Command, raw float64) (*float64, error) {
	if cmd == nil || !cmd.Flags().Changed("max-cost-usd") {
		return nil, nil
	}
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw < 0 {
		return nil, fmt.Errorf("%w: --max-cost-usd must be a non-negative finite USD amount", domain.ErrValidation)
	}
	v := raw
	return &v, nil
}

func handleAIVisPaidCLIError(cmd *cobra.Command, cfg config.Config, err error) error {
	if err == nil {
		return nil
	}
	if handled, outErr := HandleCostControlResult(cmd, cfg.Format, err); handled {
		return sanitizeAIVisCLIError(cfg, outErr)
	}
	return sanitizeAIVisCLIError(cfg, err)
}

func parseExplorerModelsCSV(raw string) ([]aivis.ModelSlug, error) {
	parts := splitCSVStrings(raw)
	if len(parts) == 0 {
		return nil, fmt.Errorf("%w: --models must specify at least one model (chat_gpt,claude,gemini,perplexity)", domain.ErrValidation)
	}
	out := make([]aivis.ModelSlug, 0, len(parts))
	for _, p := range parts {
		out = append(out, aivis.ModelSlug(strings.ToLower(p)))
	}
	return out, nil
}

func newAIVisExploreCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef     string
		promptText     string
		modelsRaw      string
		webSearch      bool
		country        string
		highlightBrand string
		estimateOnly   bool
		maxCostUSD     float64
	)

	cmd := &cobra.Command{
		Use:   "explore",
		Short: "Run a stateless 1-4 model live side-by-side prompt comparison (7-day cache)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			maxCostPtr, err := validateOptionalCLIMaxCostUSD(cmd, maxCostUSD)
			if err != nil {
				return err
			}

			var models []aivis.ModelSlug
			if cmd.Flags().Changed("models") {
				models, err = parseExplorerModelsCSV(modelsRaw)
				if err != nil {
					return err
				}
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			ws := webSearch
			res, err := svcs.aivisExplorer.ExplorePrompt(ctx, projectID, aivis.ExplorePromptInput{
				Prompt:                    promptText,
				Models:                    models,
				WebSearch:                 &ws,
				WebSearchCountryCode:      country,
				HighlightBrand:            highlightBrand,
				AutoResolveProjectCountry: false,
				EstimateOnly:              estimateOnly,
				MaxCostUSD:                maxCostPtr,
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, res)
			}
			return writeAIVisExploreText(out, res, estimateOnly)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&promptText, "prompt", "", "Prompt text to explore (1..500 chars, required)")
	flags.StringVar(&modelsRaw, "models", string(aivis.ModelSlugChatGPT), "Comma-separated model slugs: chat_gpt,claude,gemini,perplexity")
	flags.BoolVar(&webSearch, "web-search", true, "Enable live web search grounding")
	flags.StringVar(&country, "country", "", "Optional ISO 3166-1 alpha-2 country code for web search")
	flags.StringVar(&highlightBrand, "highlight-brand", "", "Optional brand string to highlight at $0 (independent of 7d cache)")
	flags.BoolVar(&estimateOnly, "estimate-only", false, "Estimate USD cost without making outbound paid calls")
	flags.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Maximum USD ceiling for this exploration call")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("prompt")
	return cmd
}

func newAIVisResearchCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef     string
		keyword        string
		setupFlag      bool
		listKeywords   bool
		addKeywords    []string
		removeKeywords []string
		estimateOnly   bool
		maxCostUSD     float64
	)

	cmd := &cobra.Command{
		Use:   "research",
		Short: "Discover buyer questions (24h dual cache), bootstrap research setup, or manage saved research keywords",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			maxCostPtr, err := validateOptionalCLIMaxCostUSD(cmd, maxCostUSD)
			if err != nil {
				return err
			}

			flags := cmd.Flags()
			hasKeyword := flags.Changed("keyword")
			hasSetup := setupFlag
			hasList := listKeywords
			hasAdd := flags.Changed("add-keyword")
			hasRemove := flags.Changed("remove-keyword")

			actionCount := 0
			for _, active := range []bool{hasKeyword, hasSetup, hasList, hasAdd, hasRemove} {
				if active {
					actionCount++
				}
			}
			if actionCount != 1 {
				return fmt.Errorf("%w: specify exactly one of --keyword, --setup, --list-keywords, --add-keyword, or --remove-keyword", domain.ErrValidation)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()

			switch {
			case hasList:
				res, err := svcs.aivisResearch.ListResearchKeywords(ctx, projectID)
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisResearchKeywordsText(out, res)

			case hasAdd:
				res, err := svcs.aivisResearch.UpdateResearchKeywords(ctx, projectID, addKeywords, nil)
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisResearchKeywordsText(out, res)

			case hasRemove:
				res, err := svcs.aivisResearch.UpdateResearchKeywords(ctx, projectID, nil, removeKeywords)
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisResearchKeywordsText(out, res)

			case hasSetup:
				res, err := svcs.aivisResearch.StartResearchSetup(ctx, projectID, aivis.StartResearchSetupInput{
					EstimateOnly:      estimateOnly,
					MaxCostUSD:        maxCostPtr,
					RunSeededTracking: false,
					RequireDomain:     false,
				})
				if err != nil {
					return handleAIVisPaidCLIError(cmd, svcs.cfg, err)
				}
				if res.Keywords == nil {
					res.Keywords = []string{}
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisResearchSetupText(out, res)

			default: // hasKeyword
				res, err := svcs.aivisResearch.ResearchPrompts(ctx, projectID, aivis.ResearchPromptsInput{
					Keyword:      keyword,
					EstimateOnly: estimateOnly,
					MaxCostUSD:   maxCostPtr,
				})
				if err != nil {
					return sanitizeAIVisCLIError(svcs.cfg, err)
				}
				if svcs.cfg.Format == config.FormatJSON {
					return writeIndentedJSON(out, res)
				}
				return writeAIVisPromptResearchText(out, res, estimateOnly)
			}
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&keyword, "keyword", "", "Topic or keyword to run 2-stage Prompt Research for")
	flags.BoolVar(&setupFlag, "setup", false, "Bootstrap Prompt Research topics and saved keywords from the project website")
	flags.BoolVar(&listKeywords, "list-keywords", false, "List saved research keywords merged with active tracker topics ($0)")
	flags.StringArrayVar(&addKeywords, "add-keyword", nil, "Add research keyword(s) to the front of saved keywords (repeatable)")
	flags.StringArrayVar(&removeKeywords, "remove-keyword", nil, "Remove saved research keyword(s) (repeatable)")
	flags.BoolVar(&estimateOnly, "estimate-only", false, "Estimate USD cost without making outbound paid calls")
	flags.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Maximum USD ceiling for this research or setup call")
	_ = cmd.MarkFlagRequired("project")
	return cmd
}

func newAIVisBrandCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		projectRef     string
		query          string
		competitorsRaw string
		scope          string
		estimateOnly   bool
		maxCostUSD     float64
	)

	cmd := &cobra.Command{
		Use:   "brand",
		Short: "Run stateless AI-search Brand Lookup across ChatGPT and Google AI Overviews (24h cache)",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			maxCostPtr, err := validateOptionalCLIMaxCostUSD(cmd, maxCostUSD)
			if err != nil {
				return err
			}

			var competitors []string
			if cmd.Flags().Changed("competitors") {
				competitors = splitCSVStrings(competitorsRaw)
			}

			ctx := commandContext(cmd)
			svcs, err := openDBServicesWithDeps(ctx, cmd, gf, deps, nil)
			if err != nil {
				return err
			}
			defer svcs.Close()

			projectID, err := resolveProjectRef(ctx, svcs.projects, projectRef)
			if err != nil {
				return err
			}

			resp, err := svcs.aivisBrandLookup.Lookup(ctx, projectID, aivis.BrandLookupInput{
				Query:        query,
				Competitors:  competitors,
				Scope:        scope,
				EstimateOnly: estimateOnly,
				MaxCostUSD:   maxCostPtr,
			})
			if err != nil {
				return sanitizeAIVisCLIError(svcs.cfg, err)
			}
			if !estimateOnly && allCLIBrandLookupPlatformsFailed(resp.Result) {
				return sanitizeAIVisCLIError(svcs.cfg, fmt.Errorf("%w: %s", domain.ErrExternalUnavailable, joinCLIBrandLookupPlatformErrors(resp.Result.PerPlatform)))
			}

			out := cmd.OutOrStdout()
			if svcs.cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, resp)
			}
			return writeAIVisBrandLookupText(out, resp, estimateOnly)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&projectRef, "project", "", "Project UUID, domain, name, or slug (required)")
	flags.StringVar(&query, "query", "", "Brand name or domain/URL to analyze (1..250 chars, required)")
	flags.StringVar(&competitorsRaw, "competitors", "", "Optional comma-separated competitors for Share of Voice (max 5)")
	flags.StringVar(&scope, "scope", "", "Domain scope: subdomains, domain, subfolder, or exact_url")
	flags.BoolVar(&estimateOnly, "estimate-only", false, "Estimate USD cost without making outbound paid calls")
	flags.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Maximum USD ceiling for this brand lookup call")
	_ = cmd.MarkFlagRequired("project")
	_ = cmd.MarkFlagRequired("query")
	return cmd
}

func allCLIBrandLookupPlatformsFailed(r aivis.BrandLookupResult) bool {
	if r.HasData || r.TotalMentions != nil || len(r.PerPlatform) == 0 {
		return false
	}
	for _, entry := range r.ShareOfVoice {
		if entry.Mentions != nil {
			return false
		}
	}
	for _, p := range r.PerPlatform {
		if strings.TrimSpace(p.Error) == "" {
			return false
		}
		if p.Mentions != nil || len(p.TopPages) > 0 || len(p.TopQueries) > 0 {
			return false
		}
	}
	return true
}

func joinCLIBrandLookupPlatformErrors(platforms []aivis.BrandLookupPlatformResult) string {
	parts := make([]string, 0, len(platforms))
	for _, p := range platforms {
		msg := strings.TrimSpace(p.Error)
		if msg == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", p.Platform, msg))
	}
	if len(parts) == 0 {
		return "brand lookup upstream provider unavailable"
	}
	return strings.Join(parts, "; ")
}

func writeAIVisExploreText(w io.Writer, res aivis.PromptExplorerResult, estimateOnly bool) error {
	if estimateOnly {
		_, err := fmt.Fprintf(w, "prompt: %s\nestimate_only: true\nestimated_cost_usd: $%.6f\n",
			res.Prompt, res.EstimatedCostUSD)
		return err
	}
	hb := "-"
	if res.HighlightBrand != nil && strings.TrimSpace(*res.HighlightBrand) != "" {
		hb = *res.HighlightBrand
	}
	if _, err := fmt.Fprintf(w, "prompt: %s\nhighlight_brand: %s\nfetched_at: %s\nestimated_cost_usd: $%.6f\n",
		res.Prompt, hb, res.FetchedAt.UTC().Format(time.RFC3339), res.EstimatedCostUSD); err != nil {
		return err
	}
	for _, r := range res.Results {
		modelLabel := string(r.Model)
		if strings.TrimSpace(r.ModelName) != "" {
			modelLabel = fmt.Sprintf("%s (%s)", r.Model, r.ModelName)
		}
		if _, err := fmt.Fprintf(w, "\n=== %s [status=%s cache_hit=%t] ===\n", modelLabel, r.Status, r.CacheHit); err != nil {
			return err
		}
		if r.Status != "ok" {
			if _, err := fmt.Fprintf(w, "error: %s: %s\n", displayOrDash(r.ErrorCode), displayOrDash(r.Message)); err != nil {
				return err
			}
			continue
		}
		cc := "-"
		if r.WebSearchCountryCode != nil && strings.TrimSpace(*r.WebSearchCountryCode) != "" {
			cc = *r.WebSearchCountryCode
		}
		if _, err := fmt.Fprintf(w, "web_search: %t (country=%s)  output_tokens: %d  brand_mentioned: %t\n",
			r.WebSearch, cc, r.OutputTokens, r.BrandMentioned); err != nil {
			return err
		}
		if strings.TrimSpace(r.Text) != "" {
			if _, err := fmt.Fprintf(w, "\n%s\n", r.Text); err != nil {
				return err
			}
		}
		if len(r.FanOutQueries) > 0 {
			if _, err := fmt.Fprintln(w, "\nFan-Out Queries:"); err != nil {
				return err
			}
			for i, q := range r.FanOutQueries {
				if _, err := fmt.Fprintf(w, "  %d. %s\n", i+1, q); err != nil {
					return err
				}
			}
		}
		if len(r.Citations) > 0 {
			if _, err := fmt.Fprintln(w, "\nCitations:"); err != nil {
				return err
			}
			tw := newTabWriter(w)
			if _, err := fmt.Fprintln(tw, "#\tMATCHED\tDOMAIN\tTITLE\tURL"); err != nil {
				return err
			}
			for i, c := range r.Citations {
				if _, err := fmt.Fprintf(tw, "%d\t%t\t%s\t%s\t%s\n",
					i+1, c.MatchedBrand, c.Domain, formatStrPtrDash(c.Title), c.URL); err != nil {
					return err
				}
			}
			if err := tw.Flush(); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeAIVisResearchKeywordsText(w io.Writer, res aivis.ResearchKeywordsResult) error {
	trackedSet := make(map[string]struct{}, len(res.TrackedTopics))
	for _, t := range res.TrackedTopics {
		trackedSet[t] = struct{}{}
	}
	if _, err := fmt.Fprintf(w, "keywords: %d  tracked_topics: %d\n", len(res.Keywords), len(res.TrackedTopics)); err != nil {
		return err
	}
	if len(res.Keywords) == 0 {
		_, err := fmt.Fprintln(w, "(none)")
		return err
	}
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "#\tKEYWORD\tTRACKED_TOPIC"); err != nil {
		return err
	}
	for i, kw := range res.Keywords {
		_, isTracked := trackedSet[kw]
		if _, err := fmt.Fprintf(tw, "%d\t%s\t%t\n", i+1, kw, isTracked); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeAIVisResearchSetupText(w io.Writer, res aivis.StartResearchSetupResult) error {
	kwSummary := "none"
	if len(res.Keywords) > 0 {
		kwSummary = strings.Join(res.Keywords, ", ")
	}
	if _, err := fmt.Fprintf(w, "status: %s\nkeywords: %s\n", res.Status, kwSummary); err != nil {
		return err
	}
	if res.Status == "none" {
		_, err := fmt.Fprintln(w, "hint: Set your project's website before generating keywords.")
		return err
	}
	if res.Review != nil {
		if _, err := fmt.Fprintf(w, "\n--- Website Research Review Draft ---\nname: %s\ndomain: %s\noverview: %s\ncompetitors: %d\nsuggested_topics: %d\nsuggested_keywords: %s\n",
			displayOrDash(formatSingleLine(res.Review.Name)),
			displayOrDash(res.Review.Domain),
			displayOrDash(formatSingleLine(res.Review.Overview)),
			len(res.Review.Competitors),
			len(res.Review.SuggestedTopics),
			displayOrDash(strings.Join(res.Review.SuggestedKeywords, ", ")),
		); err != nil {
			return err
		}
	}
	return nil
}

func writeAIVisPromptResearchText(w io.Writer, res aivis.PromptResearchResult, estimateOnly bool) error {
	if estimateOnly {
		_, err := fmt.Fprintf(w, "keyword: %s\nestimate_only: true\ncache_hit: stage1=%t stage2=%t\nestimated_cost_usd: $%.6f\n",
			res.Keyword, res.CacheHit.Stage1, res.CacheHit.Stage2, res.EstimatedCostUSD)
		return err
	}
	degraded := ""
	if res.Meta.Degraded {
		degraded = " [DEGRADED]"
	}
	if _, err := fmt.Fprintf(w, "keyword: %s%s\ncache_hit: stage1=%t stage2=%t\nestimated_cost_usd: $%.6f\nprompts: %d\n",
		res.Keyword, degraded, res.CacheHit.Stage1, res.CacheHit.Stage2, res.EstimatedCostUSD, len(res.Prompts)); err != nil {
		return err
	}
	if len(res.SemanticTopics) > 0 {
		if _, err := fmt.Fprintf(w, "semantic_topics: %s\n", strings.Join(res.SemanticTopics, ", ")); err != nil {
			return err
		}
	}
	if len(res.Prompts) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "RANK\tVARIANTS\tSOURCES\tOWN_CITED\tMENTIONED\tTRACKED\tPROMPT"); err != nil {
		return err
	}
	for i, p := range res.Prompts {
		if _, err := fmt.Fprintf(tw, "%d\t%d\t%d\t%t\t%t\t%t\t%s\n",
			i+1, len(p.Variants), len(p.Sources), p.OwnDomainCited, p.BrandMentioned, p.Tracked, p.Text); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeAIVisBrandLookupText(w io.Writer, resp aivis.BrandLookupResponse, estimateOnly bool) error {
	r := resp.Result
	if estimateOnly {
		_, err := fmt.Fprintf(w, "query: %s\ntarget: %s (%s)\nscope: %s\nestimate_only: true\ncache_hit: %t\nestimated_cost_usd: $%.6f\n",
			r.Query, r.DisplayTarget, r.TargetType, displayOrDash(r.Scope), resp.CacheHit, resp.EstimatedCostUSD)
		return err
	}

	totalStr := "No data"
	if r.TotalMentions != nil {
		totalStr = strconv.Itoa(*r.TotalMentions)
	}
	if _, err := fmt.Fprintf(w, "query: %s\ntarget: %s (%s)\nscope: %s\nmarket: %d/%s\ntotal_mentions: %s\nhas_data: %t\ncache_hit: %t\nestimated_cost_usd: $%.6f\n",
		r.Query, r.DisplayTarget, r.TargetType, displayOrDash(r.Scope),
		r.LocationCode, r.LanguageCode, totalStr, r.HasData, resp.CacheHit, resp.EstimatedCostUSD); err != nil {
		return err
	}
	if r.AggregatesAreDomainLevel {
		if _, err := fmt.Fprintln(w, "note: aggregate mention totals and Share of Voice are domain-level while top pages and queries are filtered to the requested URL scope."); err != nil {
			return err
		}
	}

	if len(r.PerPlatform) > 0 {
		if _, err := fmt.Fprintln(w, "\n--- Platform KPIs ---"); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "PLATFORM\tLOCALE\tMENTIONS\tIN_TOTALS\tTOP_PAGES\tTOP_QUERIES\tNOTE"); err != nil {
			return err
		}
		for _, p := range r.PerPlatform {
			mStr := "No data"
			if p.Mentions != nil {
				mStr = strconv.Itoa(*p.Mentions)
			}
			note := p.ScopeNote
			if strings.TrimSpace(p.Error) != "" {
				if note != "" {
					note += "; "
				}
				note += "error: " + p.Error
			}
			if _, err := fmt.Fprintf(tw, "%s\t%d/%s\t%s\t%t\t%d\t%d\t%s\n",
				p.Platform, p.LocationCode, p.LanguageCode, mStr, p.IncludedInTotals, len(p.TopPages), len(p.TopQueries), displayOrDash(note)); err != nil {
				return err
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(r.ShareOfVoice) > 0 {
		if _, err := fmt.Fprintln(w, "\n--- Share of Voice ---"); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "BRAND\tTARGET\tIS_TARGET\tMENTIONS\tSHARE_PCT"); err != nil {
			return err
		}
		for _, s := range r.ShareOfVoice {
			mStr := "No data"
			if s.Mentions != nil {
				mStr = strconv.Itoa(*s.Mentions)
			}
			pctStr := "No data"
			if s.SharePct != nil {
				pctStr = fmt.Sprintf("%.1f%%", *s.SharePct)
			}
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%t\t%s\t%s\n",
				s.Label, s.Target, s.IsTarget, mStr, pctStr); err != nil {
				return err
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	var anyPages bool
	for _, p := range r.PerPlatform {
		if len(p.TopPages) > 0 {
			anyPages = true
			break
		}
	}
	if anyPages {
		if _, err := fmt.Fprintln(w, "\n--- Top Cited Pages ---"); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "PLATFORM\tMENTIONS\tDOMAIN\tURL\tSAMPLE_PROMPTS"); err != nil {
			return err
		}
		for _, p := range r.PerPlatform {
			for _, page := range p.TopPages {
				if _, err := fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\n",
					p.Platform, page.Mentions, page.Domain, page.URL, displayOrDash(strings.Join(page.SamplePrompts, " | "))); err != nil {
					return err
				}
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	var anyQueries bool
	for _, p := range r.PerPlatform {
		if len(p.TopQueries) > 0 {
			anyQueries = true
			break
		}
	}
	if anyQueries {
		if _, err := fmt.Fprintln(w, "\n--- Top Queries ---"); err != nil {
			return err
		}
		tw := newTabWriter(w)
		if _, err := fmt.Fprintln(tw, "PLATFORM\tSOURCES\tMENTIONED_BRANDS\tQUESTION"); err != nil {
			return err
		}
		for _, p := range r.PerPlatform {
			for _, q := range p.TopQueries {
				if _, err := fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n",
					p.Platform, len(q.Sources), displayOrDash(strings.Join(q.MentionedBrands, ", ")), q.Question); err != nil {
					return err
				}
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	return nil
}
