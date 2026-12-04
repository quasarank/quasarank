package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/backlinks"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const (
	healthProbeTimeout    = 1500 * time.Millisecond
	maxHealthProbeBodyLen = 64 * 1024
	minBootstrapTokenLen  = 32
	bootstrapTokenEnvVar  = "QUASARANK_BOOTSTRAP_TOKEN"
)

func newWebCmd(deps Deps, gf *globalFlags) *cobra.Command {
	var (
		hostFlag string
		portFlag int
		noOpen   bool
	)

	webCmd := &cobra.Command{
		Use:   "web",
		Short: "Start the local loopback web workbench",
		Args:  validationArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			overrides := buildFlagOverrides(cmd, gf)
			if cmd.Flags().Changed("host") {
				h := hostFlag
				overrides.Host = &h
			}

			ephemeralPort := false
			if cmd.Flags().Changed("port") {
				if portFlag < 0 || portFlag > 65535 {
					return fmt.Errorf("%w: invalid --port %d: must be between 0 and 65535", domain.ErrValidation, portFlag)
				}
				if portFlag == 0 {
					ephemeralPort = true
				} else {
					p := portFlag
					overrides.Port = &p
				}
			}

			cfg, err := config.Load(overrides)
			if err != nil {
				return err
			}
			if ephemeralPort {
				cfg.Server.Port = 0
			}

			var bootstrapTokenOpt string
			if rawToken := config.LookupEnv(bootstrapTokenEnvVar); rawToken != "" {
				trimmed := strings.TrimSpace(rawToken)
				if len(trimmed) < minBootstrapTokenLen {
					return fmt.Errorf("%w: invalid %s: must be at least %d characters", domain.ErrValidation, bootstrapTokenEnvVar, minBootstrapTokenLen)
				}
				bootstrapTokenOpt = trimmed
			}

			host := strings.TrimSpace(cfg.Server.Host)
			port := cfg.Server.Port
			listenAddr := net.JoinHostPort(host, strconv.Itoa(port))

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			openBrowser := deps.OpenBrowser
			if openBrowser == nil {
				openBrowser = defaultOpenBrowser
			}

			ln, err := net.Listen("tcp", listenAddr)
			if err != nil {
				if port > 0 && errors.Is(err, syscall.EADDRINUSE) {
					baseURL := "http://" + listenAddr
					if probeExistingLabInstance(cmd.Context(), deps.HTTPClient, baseURL) {
						_, _ = fmt.Fprintf(out, "Existing quasarank instance detected at %s; reusing.\n", baseURL)
						if !noOpen {
							if openErr := openBrowser(baseURL); openErr != nil {
								_, _ = fmt.Fprintf(errOut, "warning: failed to open browser: %v\n", openErr)
							}
						}
						return nil
					}
					return fmt.Errorf("port %d is occupied by another process; pass --port <port> to choose a free port", port)
				}
				return fmt.Errorf("listen %s: %w", listenAddr, err)
			}
			defer func() {
				_ = ln.Close()
			}()

			boundAddr := ln.Addr().String()
			baseCtx := commandContext(cmd)
			sigCtx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()

			logger := slog.New(config.NewRedactingHandler(slog.NewTextHandler(errOut, nil)))

			httpOpts := httpserver.Options{
				Config:         cfg,
				Version:        deps.version(),
				BootstrapToken: bootstrapTokenOpt,
				Logger:         logger,
			}

			masterKey, err := config.ResolveMasterKey(cfg)
			if err != nil {
				return fmt.Errorf("load master key: %w", err)
			}
			bundle, err := db.Open(sigCtx, cfg, 0)
			if err != nil {
				return err
			}
			// Register bundle.Close FIRST so broker.Close() and jobsEngine.Shutdown() run before the DB closes.
			defer bundle.Close()

			broker := httpserver.NewEventBroker()
			defer broker.Close()

			cache := filecache.New(cfg.CacheDir)
			extRT := newExternalRuntime(cfg, bundle, cache, deps)
			reg, err := newProviderRegistry(cfg, deps.AuditNetGuard, provider.LocalImplementations{
				AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
				SearchDataEnricher:    extRT.serpEnricher,
				OpportunityScorer:     opportunities.NewLocalScorer(),
			})
			if err != nil {
				return fmt.Errorf("init provider registry: %w", err)
			}

			projectsSvc := projects.NewService(bundle.Projects)
			reportTemplates := newReportTemplates(bundle, projectsSvc)
			projCtxSvc := projctx.NewService(bundle.Context, projectsSvc, projctx.WithReportTemplates(reportTemplates))
			jobsStore := bundle.Jobs
			jobsRepo := jobs.NewRepository(jobsStore)
			jobsEngine := jobs.NewEngine(jobsStore, broker, jobs.EngineConfig{})
			if err := jobsEngine.Register(jobs.NewMaintenancePruneHandler(jobsStore, cache)); err != nil {
				return fmt.Errorf("register maintenance_prune handler: %w", err)
			}

			auditNG, auditAllowLoopback := buildOutboundNetGuard(cfg, deps.AuditNetGuard)
			auditLookup := outboundLookupHostIPs(cfg, deps.AuditNetGuard)
			auditRepo := bundle.Audits
			rt := newAuditRuntime(auditRuntimeOptions{
				repo:                  auditRepo,
				projects:              projectsSvc,
				cache:                 cache,
				masterKey:             masterKey,
				cfg:                   cfg,
				deps:                  deps,
				allowLoopback:         auditAllowLoopback,
				loopbackOnly:          loopbackOnlyMode(cfg),
				lookupHostIPs:         auditLookup,
				paidLighthouseFetcher: extRT.dfs.FetchPaidLighthouse,
				logger:                logger,
			})
			// Resolve the signer state once at startup so a malformed JWK or origin from
			// env/.env logs its single redacted warning now; crawling stays unsigned.
			_ = rt.signer.Enabled()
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
				LookupHostIPs:     auditLookup,
				AllowLoopback:     auditAllowLoopback,
				Logger:            logger,
			})
			if err := jobsEngine.Register(audit.NewSiteAuditJob(auditSvc)); err != nil {
				return fmt.Errorf("register site_audit handler: %w", err)
			}

			aivisRT := newAIVisRuntime(aivisRuntimeOptions{
				cfg:        cfg,
				repo:       bundle.AIVisRepo,
				projects:   projectsSvc,
				projCtx:    projCtxSvc,
				external:   extRT,
				jobsRepo:   jobsRepo,
				jobsEngine: jobsEngine,
				registry:   reg,
				events:     broker,
			})
			if err := jobsEngine.Register(aivisRT.job); err != nil {
				return fmt.Errorf("register ai_visibility_run handler: %w", err)
			}

			ng, _ := buildOutboundNetGuard(cfg, deps.ScraperNetGuard,
				netguard.WithTimeout(scrape.FetchTimeout),
				netguard.WithMaxBodyBytes(scrape.MaxResponseBytes),
			)
			scraper := scrape.New(ng, func() domain.PageRenderer {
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
				return err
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
				return fmt.Errorf("register rank_check handler: %w", err)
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
			// The process's one WidgetStore (A50-8): the MCP tools and the embed
			// snapshot resolver share it through the reporting runtime.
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

			// /mcp serves the same services as the REST API. BearerToken comes from the
			// resolved startup configuration (Process ENV > .env); restart quasarank web
			// to pick up token changes written to .env.
			toolDeps := mcptransport.ToolDeps{
				ProjectToolDeps:    mcptransport.ProjectToolDeps{Projects: projectsSvc, Context: projCtxSvc, Website: websiteSvc},
				KeywordsToolDeps:   mcptransport.KeywordsToolDeps{Keywords: keywordsSvc},
				AuditToolDeps:      mcptransport.AuditToolDeps{Audits: auditSvc},
				BacklinksToolDeps:  mcptransport.BacklinksToolDeps{Backlinks: backlinksSvc},
				DomainSerpToolDeps: mcptransport.DomainSerpToolDeps{DomainIntel: domainIntelSvc, Locations: locationCatalog},
				AIVisToolDeps: mcptransport.AIVisToolDeps{
					Config:   aivisRT.config,
					Results:  aivisRT.results,
					Research: aivisStateless.research,
					Explorer: aivisStateless.explorer,
				},
				RankToolDeps:     mcptransport.RankToolDeps{Rank: rankRT.service},
				GSCToolDeps:      mcptransport.GSCToolDeps{GSC: firstParty.gsc},
				GA4ToolDeps:      mcptransport.GA4ToolDeps{GA4: firstParty.ga4, Opportunities: firstParty.opportunities},
				IndexNowToolDeps: mcptransport.IndexNowToolDeps{IndexNow: firstParty.indexnow},
				ReportsToolDeps:  mcptransport.ReportsToolDeps{Reports: reporting.reports, Templates: reporting.templates},
				Widgets:          reporting.widgets,
				Logger:           logger,
				FallbackBaseURL:  "http://" + boundAddr,
			}
			mcpRegistry, err := mcptransport.NewDefaultRegistry(toolDeps)
			if err != nil {
				return fmt.Errorf("build mcp tool registry: %w", err)
			}
			mcpToken := cfg.MCP.BearerToken
			httpOpts.MCP = &httpserver.MCPOptions{
				Registry:    mcpRegistry,
				BearerToken: func() string { return mcpToken },
			}

			httpOpts.DBPing = bundle.Ping
			httpOpts.Registry = reg
			httpOpts.EventBroker = broker
			httpOpts.Projects = projectsSvc
			httpOpts.JobsEngine = jobsEngine
			httpOpts.JobsRepo = jobsRepo
			httpOpts.Scraper = scraper
			httpOpts.ProjectContext = projCtxSvc
			httpOpts.WebsiteResearch = websiteSvc
			httpOpts.Keywords = keywordsSvc
			httpOpts.Audits = auditSvc
			httpOpts.WebBotAuth = rt.signer
			httpOpts.BudgetGuard = extRT.budgetGuard
			httpOpts.DataForSEO = extRT.dfs
			httpOpts.LLMClient = extRT.llm
			httpOpts.AIVisConfig = aivisRT.config
			httpOpts.AIVisResults = aivisRT.results
			httpOpts.AIVisResearch = aivisStateless.research
			httpOpts.AIVisExplorer = aivisStateless.explorer
			httpOpts.AIVisBrandLookup = aivisStateless.brandLookup
			httpOpts.Backlinks = backlinksSvc
			httpOpts.DomainIntel = domainIntelSvc
			httpOpts.Google = firstParty.google
			httpOpts.GSC = firstParty.gsc
			httpOpts.GA4 = firstParty.ga4
			httpOpts.Opportunities = firstParty.opportunities
			httpOpts.IndexNow = firstParty.indexnow
			httpOpts.Rank = rankRT.service
			httpOpts.Dashboard = reporting.dashboard
			httpOpts.Reports = reporting.reports
			httpOpts.ReportTemplates = reporting.templates
			httpOpts.Embeds = reporting.embeds
			httpOpts.ListenAddr = boundAddr
			deps.observeWiring(compositionWiring{root: "web", toolDeps: toolDeps, reporting: reporting, http: &httpOpts})

			srv, err := httpserver.New(httpOpts)
			if err != nil {
				return fmt.Errorf("init http server: %w", err)
			}

			if err := jobsEngine.Start(sigCtx); err != nil {
				return fmt.Errorf("start jobs engine: %w", err)
			}
			defer func() {
				_ = jobsEngine.Shutdown(context.Background())
			}()

			baseURL := "http://" + boundAddr
			bootstrapToken := srv.BootstrapToken()
			launchURL := fmt.Sprintf("%s/?token=%s", baseURL, bootstrapToken)
			_, _ = fmt.Fprintf(out, "Quasarank local workbench listening at %s\n", baseURL)
			_, _ = fmt.Fprintf(out, "Authenticated URL (per-process bootstrap token): %s\n", launchURL)

			serveErrCh := make(chan error, 1)
			go func() {
				serveErrCh <- srv.Serve(sigCtx, ln)
			}()

			if !noOpen {
				if openErr := openBrowser(launchURL); openErr != nil {
					logger.Warn("failed to open browser", "err", scrubTokenFromError(openErr, bootstrapToken))
				}
			}

			serveErr := <-serveErrCh

			shutdownErr := jobsEngine.Shutdown(context.Background())
			broker.Close()
			if serveErr != nil {
				return serveErr
			}
			return shutdownErr
		},
	}

	flags := webCmd.Flags()
	flags.StringVar(&hostFlag, "host", config.DefaultHost, "Loopback host interface to bind")
	flags.IntVar(&portFlag, "port", config.DefaultPort, "TCP port to bind (0 for ephemeral port)")
	flags.BoolVar(&noOpen, "no-open", false, "Do not automatically open the system browser")

	return webCmd
}

func probeExistingLabInstance(ctx context.Context, injected *http.Client, baseURL string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()

	var client http.Client
	if injected != nil {
		client = *injected
	}
	if client.Timeout <= 0 || client.Timeout > healthProbeTimeout {
		client.Timeout = healthProbeTimeout
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/api/v1/health", nil)
	if err != nil {
		return false
	}

	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return false
	}

	var payload struct {
		Service string `json:"service"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxHealthProbeBodyLen)).Decode(&payload); err != nil {
		return false
	}
	return payload.Service == serviceName
}

func defaultOpenBrowser(targetURL string) error {
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		return fmt.Errorf("refusing to open non-HTTP URL")
	}

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", targetURL)
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", targetURL)
	default:
		return fmt.Errorf("unsupported platform %s for opening browser", runtime.GOOS)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func scrubTokenFromError(err error, token string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if token != "" {
		msg = strings.ReplaceAll(msg, token, config.RedactedValue)
	}
	return msg
}
