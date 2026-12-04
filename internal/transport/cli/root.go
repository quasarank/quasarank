package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/tabwriter"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/backlinks"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const serviceName = "quasarank"

// Deps supplies external dependencies for the lab CLI, enabling deterministic testing.
type Deps struct {
	Version          string
	Commit           string
	OpenBrowser      func(string) error
	HTTPClient       *http.Client
	ScraperNetGuard  *netguard.Client
	AuditNetGuard    *netguard.Client
	ExternalNetGuard *netguard.Client
	// LighthouseLookPath overrides local Chrome/lighthouse discovery (tests only).
	LighthouseLookPath func(string) (string, error)
	In                 io.Reader
	Out                io.Writer
	ErrOut             io.Writer
	// FirstPartyEndpoints overrides the Google, Search Console and IndexNow endpoints (tests only).
	FirstPartyEndpoints *FirstPartyEndpoints
	// wiringObserver receives each composition root's wiring once it is built
	// (tests only; see export_test.go).
	wiringObserver func(compositionWiring)
}

func (d Deps) version() string {
	if strings.TrimSpace(d.Version) == "" {
		return "dev"
	}
	return d.Version
}

func (d Deps) commit() string {
	if strings.TrimSpace(d.Commit) == "" {
		return "none"
	}
	return d.Commit
}

func (d Deps) in() io.Reader {
	if d.In != nil {
		return d.In
	}
	return os.Stdin
}

func (d Deps) out() io.Writer {
	if d.Out != nil {
		return d.Out
	}
	return os.Stdout
}

func (d Deps) errOut() io.Writer {
	if d.ErrOut != nil {
		return d.ErrOut
	}
	return os.Stderr
}

type globalFlags struct {
	dataDir     string
	cacheDir    string
	envFile     string
	dbProvider  string
	sqlitePath  string
	databaseURL string
	format      string
}

type cliExitError struct {
	code int
	err  error
}

func (e cliExitError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e cliExitError) Unwrap() error {
	return e.err
}

func (e cliExitError) ExitCode() int {
	return e.code
}

// ExitCode maps CLI and domain errors to canonical process exit codes:
//
//	0: nil error or domain.ErrEstimateOnly
//	2: Cobra flag/argument errors, domain.ErrValidation, domain.ErrUnknownLocation, or domain.ErrExternalNotConfigured
//	3: domain.ErrNotFound, domain.ErrConflict, domain.ErrTagInUse, domain.ErrBlockedTarget, or upstream provider errors
//	4: domain.ErrBudgetExceeded
//	5: SERP_PROCESSING (coded exit error)
//	1: all other errors
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	if code := domain.CLIExitCode(err); code != 1 {
		return code
	}
	if isCobraUsageError(err) {
		return 2
	}
	return 1
}

func isCobraUsageError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	prefixes := []string{
		"unknown flag:",
		"unknown shorthand flag:",
		"flag needs an argument:",
		"required flag(s) ",
		"unknown command ",
		"bad flag syntax:",
		"flag accessed but not defined:",
		"if any flags in the group ",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(msg, p) {
			return true
		}
	}
	if strings.HasPrefix(msg, "invalid argument ") && strings.Contains(msg, " flag:") {
		return true
	}
	if (strings.HasPrefix(msg, "accepts ") || strings.HasPrefix(msg, "requires at least ")) &&
		strings.Contains(msg, " arg(s)") {
		return true
	}
	return false
}

func validationArgs(fn cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := fn(cmd, args); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrValidation, err)
		}
		return nil
	}
}

// NewRootCmd constructs the root Cobra command for the lab CLI.
func NewRootCmd(deps Deps) *cobra.Command {
	gf := &globalFlags{}

	rootCmd := &cobra.Command{
		Use:           "quasarank",
		Short:         "Quasarank local-first SEO & GEO workbench CLI",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.SetIn(deps.in())
	rootCmd.SetOut(deps.out())
	rootCmd.SetErr(deps.errOut())
	rootCmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return fmt.Errorf("%w: %v", domain.ErrValidation, err)
	})

	pf := rootCmd.PersistentFlags()
	pf.StringVar(&gf.dataDir, "data-dir", "", "Directory for local runtime data files")
	pf.StringVar(&gf.cacheDir, "cache-dir", "", "Directory for local file cache")
	pf.StringVar(&gf.envFile, "env-file", "", "Path to .env configuration file")
	pf.StringVar(&gf.dbProvider, "db-provider", "", "Database backend: sqlite (default) or postgres")
	pf.StringVar(&gf.sqlitePath, "sqlite-path", "", "Path to local SQLite database file (defaults to <data-dir>/quasarank.db)")
	pf.StringVar(&gf.databaseURL, "database-url", "", "PostgreSQL connection URL (selects postgres when --db-provider is unset)")
	pf.StringVar(&gf.format, "format", config.DefaultFormat, "Output format: text or json")

	rootCmd.AddCommand(
		newVersionCmd(deps, gf),
		newConfigCmd(deps, gf),
		newWebCmd(deps, gf),
		newProjectCmd(deps, gf),
		newCronCmd(deps, gf),
		newJobsCmd(deps, gf),
		newContextCmd(deps, gf),
		newScrapeCmd(deps, gf),
		newAuditCmd(deps, gf),
		newAIVisCmd(deps, gf),
		newBudgetCmd(deps, gf),
		newExternalCmd(deps, gf),
		newKeywordsCmd(deps, gf),
		newSerpCmd(deps, gf),
		newBacklinksCmd(deps, gf),
		newDomainCmd(deps, gf),
		newMCPCmd(deps, gf),
		newGoogleCmd(deps, gf),
		newGSCCmd(deps, gf),
		newGA4Cmd(deps, gf),
		newIndexNowCmd(deps, gf),
		newRankCmd(deps, gf),
		newDashboardCmd(deps, gf),
		newReportCmd(deps, gf),
		newTemplateCmd(deps, gf),
		newEmbedCmd(deps, gf),
	)

	installDocsHelpFooter(rootCmd)

	return rootCmd
}

type dbServices struct {
	cfg              config.Config
	db               *db.Bundle
	cache            *filecache.Store
	projects         *projects.Service
	jobsRepo         *jobs.Repository
	jobsEngine       *jobs.Engine
	projCtx          *projctx.Service
	website          *projctx.WebsiteService
	locations        *keywords.LocationCatalog
	keywords         *keywords.Service
	audits           *audit.Service
	backlinks        *backlinks.Service
	domainIntel      *domainintel.Service
	external         externalRuntime
	aivisConfig      *aivis.ConfigService
	aivisResults     *aivis.ResultsService
	aivisResearch    *aivis.PromptResearch
	aivisExplorer    *aivis.PromptExplorer
	aivisBrandLookup *aivis.BrandLookup
	google           *google.Service
	gsc              *gsc.Service
	ga4              *ga4.Service
	opportunities    *opportunities.Service
	indexnow         *indexnow.Service
	rank             rank.Service
	// widgets is the process's one widget store (A50-8), shared by the MCP
	// tools and the embed snapshot resolver.
	widgets   *mcptransport.WidgetStore
	reporting reportingRuntime
}

func (s *dbServices) Close() {
	if s != nil && s.db != nil && s.db.Close != nil {
		s.db.Close()
	}
}

func openDBServices(ctx context.Context, cmd *cobra.Command, gf *globalFlags) (*dbServices, error) {
	return openDBServicesWithDeps(ctx, cmd, gf, Deps{}, nil)
}

func openDBServicesWithDeps(ctx context.Context, cmd *cobra.Command, gf *globalFlags, deps Deps, broker jobs.EventPublisher) (*dbServices, error) {
	return openDBServicesWithOptions(ctx, cmd, gf, dbServiceOptions{deps: deps, broker: broker})
}

// dbServiceOptions tunes openDBServicesWithOptions. A zero maxConnsCap leaves the configured
// db_max_conns unchanged; a positive cap bounds the pool to min(cfg.DBMaxConns, maxConnsCap).
// A nil logger selects newCLIWarnLogger(cmd.ErrOrStderr()); every service built here that takes
// a logger receives it, so no service falls back to the process-global slog default.
type dbServiceOptions struct {
	deps        Deps
	broker      jobs.EventPublisher
	maxConnsCap int32
	logger      *slog.Logger
}

// cappedMaxConns returns min(configured, maxConnsCap), or configured when the cap is zero.
func cappedMaxConns(configured, maxConnsCap int32) int32 {
	if maxConnsCap > 0 && configured > maxConnsCap {
		return maxConnsCap
	}
	return configured
}

// openDBServicesWithOptions loads layered config, runs migrations, opens the pool and wires the
// DB-backed services shared by the CLI commands. Diagnostics go to cmd's stderr only.
func openDBServicesWithOptions(ctx context.Context, cmd *cobra.Command, gf *globalFlags, opts dbServiceOptions) (*dbServices, error) {
	deps, broker := opts.deps, opts.broker
	logger := opts.logger
	if logger == nil {
		logger = newCLIWarnLogger(cmd.ErrOrStderr())
	}
	if globalFormatChanged(cmd) {
		if _, err := normalizeFormat(gf.format); err != nil {
			return nil, err
		}
	}

	overrides := buildFlagOverrides(cmd, gf)
	cfg, err := config.Load(overrides)
	if err != nil {
		return nil, err
	}

	masterKey, err := config.ResolveMasterKey(cfg)
	if err != nil {
		return nil, fmt.Errorf("load master key: %w", err)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	cfg.DBMaxConns = cappedMaxConns(cfg.DBMaxConns, opts.maxConnsCap)
	bundle, err := db.Open(ctx, cfg, opts.maxConnsCap)
	if err != nil {
		return nil, err
	}

	cache := filecache.New(cfg.CacheDir)
	projectsSvc := projects.NewService(bundle.Projects)
	jobsStore := bundle.Jobs
	jobsRepo := jobs.NewRepository(jobsStore)
	jobsEngine := jobs.NewEngine(jobsStore, broker, jobs.EngineConfig{})
	if err := jobsEngine.Register(jobs.NewMaintenancePruneHandler(jobsStore, cache)); err != nil {
		bundle.Close()
		return nil, fmt.Errorf("register maintenance_prune handler: %w", err)
	}

	extRT := newExternalRuntime(cfg, bundle, cache, deps)
	reg, err := newProviderRegistry(cfg, deps.AuditNetGuard, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
		SearchDataEnricher:    extRT.serpEnricher,
		OpportunityScorer:     opportunities.NewLocalScorer(),
	})
	if err != nil {
		bundle.Close()
		return nil, fmt.Errorf("init provider registry: %w", err)
	}

	auditNG, allowLoopback := buildOutboundNetGuard(cfg, deps.AuditNetGuard)
	lookup := outboundLookupHostIPs(cfg, deps.AuditNetGuard)
	auditRepo := bundle.Audits
	rt := newAuditRuntime(auditRuntimeOptions{
		repo:                  auditRepo,
		projects:              projectsSvc,
		cache:                 cache,
		masterKey:             masterKey,
		cfg:                   cfg,
		deps:                  deps,
		allowLoopback:         allowLoopback,
		loopbackOnly:          loopbackOnlyMode(cfg),
		lookupHostIPs:         lookup,
		paidLighthouseFetcher: extRT.dfs.FetchPaidLighthouse,
		logger:                logger,
	})
	auditSvc := audit.NewService(audit.ServiceOptions{
		Repo:       auditRepo,
		Projects:   projectsSvc,
		JobsEngine: jobsEngine,
		Cache:      cache,
		NetGuard:   auditNG,
		RegistryProvider: func() *provider.Registry {
			return reg
		},
		Broker:            broker,
		CredentialService: rt.credentials,
		Signer:            rt.signer,
		Lighthouse:        rt.lighthouse,
		LookupHostIPs:     lookup,
		AllowLoopback:     allowLoopback,
		Logger:            logger,
	})
	if err := jobsEngine.Register(audit.NewSiteAuditJob(auditSvc)); err != nil {
		bundle.Close()
		return nil, fmt.Errorf("register site_audit handler: %w", err)
	}
	reportTemplates := newReportTemplates(bundle, projectsSvc)
	ctxSvc := projctx.NewService(bundle.Context, projectsSvc, projctx.WithReportTemplates(reportTemplates))
	aivisRT := newAIVisRuntime(aivisRuntimeOptions{
		cfg:        cfg,
		repo:       bundle.AIVisRepo,
		projects:   projectsSvc,
		projCtx:    ctxSvc,
		external:   extRT,
		jobsRepo:   jobsRepo,
		jobsEngine: jobsEngine,
		registry:   reg,
		events:     broker,
	})
	if err := jobsEngine.Register(aivisRT.job); err != nil {
		bundle.Close()
		return nil, fmt.Errorf("register ai_visibility_run handler: %w", err)
	}

	scraperNG, _ := buildOutboundNetGuard(cfg, deps.ScraperNetGuard,
		netguard.WithTimeout(scrape.FetchTimeout),
		netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
	)
	scraper := scrape.New(scraperNG, func() domain.PageRenderer {
		return reg.PageRenderer()
	})
	websiteSvc := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
		Projects:       projectsSvc,
		Store:          bundle.Context,
		Scraper:        scraper,
		LLM:            extRT.llm,
		DataForSEO:     extRT.dfs,
		BudgetGuard:    extRT.budgetGuard,
		TrackingSeeder: aivis.NewWebsiteTrackingSeederAdapter(aivisRT.config, logger),
		Logger:         logger,
	})
	firstParty, err := newFirstPartyRuntime(firstPartyRuntimeOptions{
		cfg:       cfg,
		deps:      deps,
		bundle:    bundle,
		cache:     cache,
		masterKey: masterKey,
		projects:  projectsSvc,
		registry:  reg,
		logger:    logger,
	})
	if err != nil {
		bundle.Close()
		return nil, err
	}
	locationCatalog := keywords.NewLocationCatalog(extRT.dfs, cache)
	keywordsSvc := keywords.NewService(keywords.ServiceOptions{
		Repo:        bundle.KeywordsRepo,
		Projects:    projectsSvc,
		Cache:       cache,
		DataForSEO:  extRT.dfs,
		BudgetGuard: extRT.budgetGuard,
		Locations:   locationCatalog,
		RegistryProvider: func() *provider.Registry {
			return reg
		},
		WebsiteResearcher: websiteSvc,
		TrackerTopics:     aivisRT.config,
		GSCSeeds:          firstParty.seeds,
		Logger:            logger,
	})
	rankRT := newRankRuntime(rankRuntimeOptions{
		repo:         bundle.RankRepo,
		projects:     projectsSvc,
		keywordsRepo: bundle.KeywordsRepo,
		keywords:     keywordsSvc,
		external:     extRT,
		jobsRepo:     jobsRepo,
		jobsEngine:   jobsEngine,
		events:       broker,
		logger:       logger,
	})
	if err := jobsEngine.Register(rankRT.job); err != nil {
		bundle.Close()
		return nil, fmt.Errorf("register rank_check handler: %w", err)
	}
	aivisStateless := newAIVisStatelessRuntime(aivisStatelessRuntimeOptions{
		repo:              bundle.AIVisRepo,
		runtime:           aivisRT,
		websiteResearcher: aivis.NewWebsiteResearcherAdapter(websiteSvc),
		cache:             cache,
		registry:          reg,
	})
	backlinksSvc := backlinks.NewService(backlinks.ServiceOptions{
		DFS:         extRT.dfs,
		BudgetGuard: extRT.budgetGuard,
		Cache:       cache,
		Snapshots:   bundle.BacklinkSnapshots,
		Projects:    projectsSvc,
		Logger:      logger,
	})
	domainIntelSvc := domainintel.NewService(domainintel.ServiceOptions{
		DFS:         extRT.dfs,
		BudgetGuard: extRT.budgetGuard,
		Cache:       cache,
		Projects:    projectsSvc,
		Keywords:    keywordsSvc,
		Locations:   locationCatalog,
		Logger:      logger,
	})
	widgets := mcptransport.NewWidgetStore(cache, projectsSvc, logger)
	reporting := newReportingRuntime(reportingRuntimeOptions{
		bundle:    bundle,
		cache:     cache,
		projects:  projectsSvc,
		templates: reportTemplates,
		masterKey: masterKey,
		widgets:   widgets,
		logger:    logger,
		gsc:       firstParty.gsc,
		ga4:       firstParty.ga4,
		rank:      rankRT.service,
	})

	return &dbServices{
		cfg:              cfg,
		db:               bundle,
		cache:            cache,
		projects:         projectsSvc,
		jobsRepo:         jobsRepo,
		jobsEngine:       jobsEngine,
		projCtx:          ctxSvc,
		website:          websiteSvc,
		locations:        locationCatalog,
		keywords:         keywordsSvc,
		audits:           auditSvc,
		backlinks:        backlinksSvc,
		domainIntel:      domainIntelSvc,
		external:         extRT,
		aivisConfig:      aivisRT.config,
		aivisResults:     aivisRT.results,
		aivisResearch:    aivisStateless.research,
		aivisExplorer:    aivisStateless.explorer,
		aivisBrandLookup: aivisStateless.brandLookup,
		google:           firstParty.google,
		gsc:              firstParty.gsc,
		ga4:              firstParty.ga4,
		opportunities:    firstParty.opportunities,
		indexnow:         firstParty.indexnow,
		rank:             rankRT.service,
		widgets:          widgets,
		reporting:        reporting,
	}, nil
}

type auditRuntimeOptions struct {
	repo          domain.AuditRepository
	projects      *projects.Service
	cache         *filecache.Store
	masterKey     []byte
	cfg           config.Config
	deps          Deps
	allowLoopback bool
	// loopbackOnly and lookupHostIPs carry the loopback_only egress mode into the
	// Lighthouse runner; lookupHostIPs is nil when the default resolver applies.
	loopbackOnly          bool
	lookupHostIPs         func(context.Context, string) ([]netip.Addr, error)
	paidLighthouseFetcher func(ctx context.Context, projectID uuid.UUID, targetURL, strategy string) ([]byte, error)
	logger                *slog.Logger
}

// auditRuntime holds the 10/20 site-audit collaborators shared by `quasarank web` and the
// DB-backed CLI commands. Every field is a non-nil concrete pointer, so storing one in a
// domain interface never produces a typed-nil value.
type auditRuntime struct {
	credentials *audit.CrawlerCredentialService
	signer      *audit.WebBotAuthSigner
	lighthouse  *audit.DefaultLighthouseRunner
}

func newAuditRuntime(o auditRuntimeOptions) auditRuntime {
	return auditRuntime{
		credentials: audit.NewCrawlerCredentialService(audit.CrawlerCredentialOptions{
			Repo:      o.repo,
			Projects:  o.projects,
			MasterKey: o.masterKey,
			Logger:    o.logger,
		}),
		signer: audit.NewWebBotAuthSigner(audit.WebBotAuthOptions{
			Config: o.cfg,
			Logger: o.logger,
		}),
		// NetGuard stays nil so the runner builds its dedicated 75s / 64 MiB client (strict or,
		// with LoopbackOnly, loopback_only) instead of inheriting the shared 30s / 10 MiB
		// crawler budget. Empty endpoint overrides select the public defaults.
		lighthouse: audit.NewLighthouseRunner(audit.LighthouseRunnerOptions{
			Repo:                  o.repo,
			Cache:                 o.cache,
			Config:                o.cfg,
			AllowLoopback:         o.allowLoopback,
			LookupHostIPs:         o.lookupHostIPs,
			LookPath:              o.deps.LighthouseLookPath,
			PageSpeedEndpoint:     o.cfg.External.PageSpeed.Endpoint,
			DataForSEOBaseURL:     o.cfg.External.DataForSEO.BaseURL,
			PaidLighthouseFetcher: o.paidLighthouseFetcher,
			LoopbackOnly:          o.loopbackOnly,
			Logger:                o.logger,
		}),
	}
}

// newCLIWarnLogger returns a redacting warn-level logger for short-lived CLI commands.
func newCLIWarnLogger(w io.Writer) *slog.Logger {
	return slog.New(config.NewRedactingHandler(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelWarn})))
}

func commandContext(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func parseUUIDArg(raw, label string) (uuid.UUID, error) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: invalid %s %q", domain.ErrValidation, label, raw)
	}
	return id, nil
}

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
}

func newVersionCmd(deps Deps, gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print CLI version and build metadata",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := normalizeFormat(gf.format)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return writeIndentedJSON(out, map[string]string{
					"service": serviceName,
					"version": deps.version(),
					"commit":  deps.commit(),
				})
			}
			_, err = fmt.Fprintf(out, "%s version %s (commit %s)\n", serviceName, deps.version(), deps.commit())
			return err
		},
	}
}

func newConfigCmd(deps Deps, gf *globalFlags) *cobra.Command {
	configCmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect, initialize, and validate local workbench configuration",
	}

	pathCmd := &cobra.Command{
		Use:   "path",
		Short: "Print resolved XDG config, env file, data, and cache paths",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, format, err := resolveConfigPaths(cmd, gf)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if format == config.FormatJSON {
				return writeIndentedJSON(out, paths)
			}
			_, err = fmt.Fprintf(out, "config_dir: %s\nenv_file: %s\ndata_dir: %s\ncache_dir: %s\n",
				paths.ConfigDir, paths.EnvFile, paths.DataDir, paths.CacheDir)
			return err
		},
	}

	var forceInit bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Create the default .env configuration file with mode 0600",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			format, err := resolveCLIFormat(cmd, gf)
			if err != nil {
				return err
			}
			envFile, _, err := resolveEnvFileTarget(cmd, gf)
			if err != nil {
				return err
			}

			var backupPath string
			if info, statErr := os.Stat(envFile); statErr == nil {
				if info.IsDir() {
					return fmt.Errorf("%w: env file path %s is a directory", domain.ErrValidation, envFile)
				}
				if !forceInit {
					return fmt.Errorf("%w: env file already exists at %s (pass --force to back up to %s.bak and overwrite)",
						domain.ErrConflict, envFile, envFile)
				}
				existing, readErr := os.ReadFile(envFile)
				if readErr != nil {
					return fmt.Errorf("read existing env file %s: %w", envFile, readErr)
				}
				backupPath = envFile + ".bak"
				if err := writeFileAtomically0600(backupPath, existing); err != nil {
					return fmt.Errorf("write backup env file %s: %w", backupPath, err)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("stat env file %s: %w", envFile, statErr)
			}

			if err := writeFileAtomically0600(envFile, []byte(config.EnvTemplate())); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if format == config.FormatJSON {
				resp := struct {
					EnvFile    string `json:"env_file"`
					BackupFile string `json:"backup_file,omitempty"`
				}{
					EnvFile:    envFile,
					BackupFile: backupPath,
				}
				return writeIndentedJSON(out, resp)
			}
			if backupPath != "" {
				if _, err := fmt.Fprintf(out, "backed up existing env file to %s\n", backupPath); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(out, "initialized env file at %s\n", envFile)
			return err
		},
	}
	initCmd.Flags().BoolVar(&forceInit, "force", false, "Back up an existing .env file to <env_file>.bak (0600) and overwrite it")

	checkCmd := &cobra.Command{
		Use:   "check",
		Short: "Validate layered configuration and print redacted summary",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("format") {
				if _, err := normalizeFormat(gf.format); err != nil {
					return err
				}
			}

			overrides := buildFlagOverrides(cmd, gf)
			cfg, err := config.Load(overrides)
			if err != nil {
				return err
			}

			reg, err := newProviderRegistry(cfg, nil, provider.LocalImplementations{
				AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
				OpportunityScorer:     opportunities.NewLocalScorer(),
			})
			if err != nil {
				return err
			}

			summary := cfg.SafeSummary()
			summary["effective_slots"] = reg.StatusSnapshot()

			out := cmd.OutOrStdout()
			if cfg.Format == config.FormatJSON {
				return writeIndentedJSON(out, summary)
			}
			return writeConfigTextSummary(out, summary, reg.StatusSnapshot())
		},
	}

	configCmd.AddCommand(pathCmd, initCmd, checkCmd)
	return configCmd
}

type configPaths struct {
	ConfigDir string `json:"config_dir"`
	EnvFile   string `json:"env_file"`
	DataDir   string `json:"data_dir"`
	CacheDir  string `json:"cache_dir"`
}

func resolveConfigPaths(cmd *cobra.Command, gf *globalFlags) (configPaths, string, error) {
	overrides := buildFlagOverrides(cmd, gf)

	envFile, explicit, err := config.ResolveEnvFile(overrides)
	if err != nil {
		return configPaths{}, "", err
	}

	explicitFormat, formatFixed, err := resolveExplicitCLIFormat(cmd, gf)
	if err != nil {
		return configPaths{}, "", err
	}

	var dataDir string
	dataDirExplicit := false
	if overrides.DataDir != nil {
		trimmed := strings.TrimSpace(*overrides.DataDir)
		if trimmed == "" {
			return configPaths{}, "", fmt.Errorf("%w: data_dir flag must not be blank", domain.ErrValidation)
		}
		dataDir = expandCLIHome(trimmed)
		dataDirExplicit = true
	} else if v, set := config.LookupProcessEnv("QUASARANK_DATA_DIR"); set && v != "" {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return configPaths{}, "", fmt.Errorf("%w: QUASARANK_DATA_DIR must not be blank", domain.ErrValidation)
		}
		dataDir = expandCLIHome(trimmed)
		dataDirExplicit = true
	}

	var cacheDir string
	cacheDirExplicit := false
	if overrides.CacheDir != nil {
		trimmed := strings.TrimSpace(*overrides.CacheDir)
		if trimmed == "" {
			return configPaths{}, "", fmt.Errorf("%w: cache_dir flag must not be blank", domain.ErrValidation)
		}
		cacheDir = expandCLIHome(trimmed)
		cacheDirExplicit = true
	} else if v, set := config.LookupProcessEnv("QUASARANK_CACHE_DIR"); set && v != "" {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return configPaths{}, "", fmt.Errorf("%w: QUASARANK_CACHE_DIR must not be blank", domain.ErrValidation)
		}
		cacheDir = expandCLIHome(trimmed)
		cacheDirExplicit = true
	}

	// Best-effort .env read: ignore missing files, syntax errors, and unrelated invalid values
	// so `quasarank config path` stays usable for diagnosing a broken configuration file.
	var dotEnv map[string]string
	if explicit || !testing.Testing() {
		if vals, exists, loadErr := config.LoadDotEnvFile(envFile); loadErr == nil && exists {
			dotEnv = vals
		}
	}

	format := explicitFormat
	if !formatFixed {
		format = formatFromDotEnv(dotEnv)
	}

	if !dataDirExplicit {
		if v, set := config.LookupDotEnv(dotEnv, "QUASARANK_DATA_DIR"); set && v != "" {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				dataDir = expandCLIHome(trimmed)
				dataDirExplicit = true
			}
		}
	}
	if !dataDirExplicit {
		dataDir = config.DefaultDataDir()
	}

	if !cacheDirExplicit {
		if v, set := config.LookupDotEnv(dotEnv, "QUASARANK_CACHE_DIR"); set && v != "" {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				cacheDir = expandCLIHome(trimmed)
				cacheDirExplicit = true
			}
		}
	}
	if !cacheDirExplicit {
		if dataDirExplicit {
			cacheDir = filepath.Join(dataDir, "cache")
		} else {
			cacheDir = config.DefaultCacheDir()
		}
	}

	return configPaths{
		ConfigDir: config.DefaultConfigDir(),
		EnvFile:   envFile,
		DataDir:   dataDir,
		CacheDir:  cacheDir,
	}, format, nil
}

func resolveEnvFileTarget(cmd *cobra.Command, gf *globalFlags) (string, bool, error) {
	return config.ResolveEnvFile(buildFlagOverrides(cmd, gf))
}

func resolveExplicitCLIFormat(cmd *cobra.Command, gf *globalFlags) (string, bool, error) {
	if cmd.Flags().Changed("format") {
		f, err := normalizeFormat(gf.format)
		if err != nil {
			return "", false, err
		}
		return f, true, nil
	}
	if v := config.LookupEnv("QUASARANK_FORMAT"); v != "" {
		f, err := normalizeFormat(v)
		if err != nil {
			return "", false, err
		}
		return f, true, nil
	}
	return "", false, nil
}

func formatFromDotEnv(dotEnv map[string]string) string {
	if v, set := config.LookupDotEnv(dotEnv, "QUASARANK_FORMAT"); set && v != "" {
		if f, err := normalizeFormat(v); err == nil {
			return f
		}
	}
	return config.DefaultFormat
}

func resolveCLIFormat(cmd *cobra.Command, gf *globalFlags) (string, error) {
	if f, fixed, err := resolveExplicitCLIFormat(cmd, gf); err != nil {
		return "", err
	} else if fixed {
		return f, nil
	}
	return config.DefaultFormat, nil
}

func expandCLIHome(path string) string {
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

func writeFileAtomically0600(targetPath string, content []byte) error {
	dir := filepath.Dir(targetPath)
	_, dirStatErr := os.Stat(dir)
	dirExisted := dirStatErr == nil
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}
	if !dirExisted {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("enforce config directory permissions %s: %w", dir, err)
		}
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

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp env file: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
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
	if err := os.Chmod(targetPath, 0o600); err != nil {
		return fmt.Errorf("enforce env file permissions: %w", err)
	}
	return nil
}

func buildFlagOverrides(cmd *cobra.Command, gf *globalFlags) config.FlagOverrides {
	var overrides config.FlagOverrides
	if cmd.Flags().Changed("data-dir") {
		v := gf.dataDir
		overrides.DataDir = &v
	}
	if cmd.Flags().Changed("cache-dir") {
		v := gf.cacheDir
		overrides.CacheDir = &v
	}
	if cmd.Flags().Changed("env-file") {
		v := gf.envFile
		overrides.EnvFile = &v
	}
	if cmd.Flags().Changed("db-provider") {
		v := gf.dbProvider
		overrides.DBProvider = &v
	}
	if cmd.Flags().Changed("sqlite-path") {
		v := gf.sqlitePath
		overrides.SQLitePath = &v
	}
	if cmd.Flags().Changed("database-url") {
		v := gf.databaseURL
		overrides.DatabaseURL = &v
	}
	if globalFormatChanged(cmd) {
		v := strings.ToLower(strings.TrimSpace(gf.format))
		overrides.Format = &v
	}
	return overrides
}

// globalFormatChanged reports whether the root persistent --format flag was explicitly set,
// ignoring subcommands that shadow --format with a domain-specific flag (such as `aivis export`).
func globalFormatChanged(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	if cmd.LocalNonPersistentFlags().Lookup("format") != nil {
		return false
	}
	return cmd.Flags().Changed("format")
}

func normalizeFormat(raw string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	switch normalized {
	case config.FormatText:
		return config.FormatText, nil
	case config.FormatJSON:
		return config.FormatJSON, nil
	default:
		return "", fmt.Errorf("%w: invalid --format %q: must be %s or %s", domain.ErrValidation, raw, config.FormatText, config.FormatJSON)
	}
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeConfigTextSummary(w io.Writer, summary map[string]any, slots map[string]string) error {
	server, _ := summary["server"].(map[string]any)
	apiSwap, _ := summary["api_swap"].(map[string]any)

	if _, err := fmt.Fprintf(w, "config: ok\n"); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "config_dir: %v\n", summary["config_dir"]); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "env_file: %v (exists=%v)\n", summary["env_file"], summary["env_file_exists"]); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data_dir: %v\n", summary["data_dir"]); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "cache_dir: %v\n", summary["cache_dir"]); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "db_provider: %v\n", summary["db_provider"]); err != nil {
		return err
	}
	if summary["db_provider"] == config.DBProviderSQLite {
		if _, err := fmt.Fprintf(w, "sqlite_path: %v\n", summary["sqlite_path"]); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "database_url: %v\n", summary["database_url"]); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "db_max_conns: %v\n", summary["db_max_conns"]); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "outbound_egress_mode: %v\n", summary["outbound_egress_mode"]); err != nil {
		return err
	}
	if server != nil {
		if _, err := fmt.Fprintf(w, "server: %v:%v (oauth_callback_port=%v)\n",
			server["host"], server["port"], server["oauth_callback_port"]); err != nil {
			return err
		}
	}
	if apiSwap != nil {
		if _, err := fmt.Fprintf(w, "api_swap: api_key_set=%v fallback_policy=%v timeout_ms=%v\n",
			apiSwap["api_key_set"], apiSwap["fallback_policy"], apiSwap["timeout_ms"]); err != nil {
			return err
		}
	}

	keys := make([]string, 0, len(slots))
	for k := range slots {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if _, err := fmt.Fprintf(w, "slot.%s: %s\n", k, slots[k]); err != nil {
			return err
		}
	}
	return nil
}
