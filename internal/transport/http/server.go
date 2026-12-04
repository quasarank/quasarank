package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/backlinks"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/dashboard"
	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/app/scrape"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/ui"
)

const (
	// DefaultReadHeaderTimeout bounds HTTP header reading to protect against Slowloris attacks.
	DefaultReadHeaderTimeout = 5 * time.Second
	// DefaultWriteTimeout bounds standard HTTP response writes; SSE connections exempt themselves.
	DefaultWriteTimeout = 15 * time.Second
	// DefaultIdleTimeout bounds keep-alive idle connections.
	DefaultIdleTimeout = 60 * time.Second
	// DefaultShutdownTimeout bounds graceful server shutdown on context cancellation.
	DefaultShutdownTimeout = 10 * time.Second

	serviceName = "quasarank"

	// SignaturesDirectoryPath is the public RFC 9421 Web Bot Auth key directory route.
	SignaturesDirectoryPath = "/.well-known/http-message-signatures-directory"
)

// Options configures the local HTTP chassis.
type Options struct {
	Config            config.Config
	Version           string
	BootstrapToken    string
	HeartbeatInterval time.Duration
	WriteTimeout      time.Duration
	DBPing            func(context.Context) error
	Registry          *provider.Registry
	Logger            *slog.Logger

	EventBroker     *EventBroker
	Projects        *projects.Service
	JobsEngine      *jobs.Engine
	JobsRepo        *jobs.Repository
	Scraper         *scrape.Scraper
	ProjectContext  *projctx.Service
	WebsiteResearch *projctx.WebsiteService
	Keywords        *keywords.Service
	Audits          *audit.Service
	// WebBotAuth serves the public RFC 9421 signatures directory; nil serves 404.
	WebBotAuth *audit.WebBotAuthSigner
	// MCP mounts the Streamable HTTP MCP endpoint at MCPPath; nil leaves /mcp unmounted (404).
	MCP              *MCPOptions
	BudgetGuard      *external.BudgetGuard
	DataForSEO       *external.DataForSEOClient
	LLMClient        *external.LLMClient
	AIVisConfig      *aivis.ConfigService
	AIVisResults     *aivis.ResultsService
	AIVisResearch    *aivis.PromptResearch
	AIVisExplorer    *aivis.PromptExplorer
	AIVisBrandLookup *aivis.BrandLookup
	Backlinks        *backlinks.Service
	DomainIntel      *domainintel.Service

	// Google mounts the OAuth callback and the google/* project routes; nil leaves them unmounted.
	Google *google.Service
	// GSC mounts the gsc/* project routes; nil leaves them unmounted.
	GSC *gsc.Service
	// GA4 mounts the ga4/* project routes; nil leaves them unmounted.
	GA4 *ga4.Service
	// Opportunities mounts search-opportunities; nil leaves it unmounted.
	Opportunities *opportunities.Service
	// IndexNow mounts the indexnow/* project routes; nil leaves them unmounted.
	IndexNow *indexnow.Service
	// Rank mounts the rank/* project routes; nil leaves them unmounted.
	Rank rank.Service
	// Dashboard mounts the dashboard routes; nil leaves them unmounted.
	Dashboard *dashboard.Service
	// Reports mounts the reports routes and the sandboxed /r document routes; nil leaves
	// them unmounted.
	Reports *reports.Service
	// ReportTemplates mounts the templates routes; nil leaves them unmounted.
	ReportTemplates *reports.TemplateService
	// Embeds mounts the embed management routes and the public token-scoped
	// /e/{token} and /e/{token}/data routes; nil leaves them unmounted. When set,
	// New reads the embedded widget index.html once and fails fast if it has no
	// <script type="module"> tag (A50-9).
	Embeds *embeds.Service
	// widgetFS replaces ui.WidgetFS() for the embed widget template. It is set
	// only by tests (export_test.go); nil means ui.WidgetFS().
	widgetFS fs.FS
	// ListenAddr is the bound host:port, the OAuth redirect_uri fallback when a
	// request Host has no port. Serve replaces it with the listener address.
	ListenAddr string
}

// Server hosts the local loopback HTTP API, SSE event stream, report widgets, and embedded SPA.
type Server struct {
	version           string
	heartbeatInterval time.Duration
	writeTimeout      time.Duration
	shutdownTimeout   time.Duration
	dbPing            func(context.Context) error
	registry          atomic.Pointer[provider.Registry]
	logger            *slog.Logger
	auth              *BootstrapAuth
	handler           http.Handler

	broker           *EventBroker
	projects         *projects.Service
	jobsEngine       *jobs.Engine
	jobsRepo         *jobs.Repository
	scraper          *scrape.Scraper
	projectContext   *projctx.Service
	websiteResearch  *projctx.WebsiteService
	keywords         *keywords.Service
	audits           *audit.Service
	webBotAuth       *audit.WebBotAuthSigner
	mcp              *mcpEndpoint
	budgetGuard      *external.BudgetGuard
	dataForSEO       *external.DataForSEOClient
	llmClient        *external.LLMClient
	aivisConfig      *aivis.ConfigService
	aivisResults     *aivis.ResultsService
	aivisResearch    *aivis.PromptResearch
	aivisExplorer    *aivis.PromptExplorer
	aivisBrandLookup *aivis.BrandLookup
	backlinks        *backlinks.Service
	domainIntel      *domainintel.Service
	externalSecrets  []string

	google            *google.Service
	gsc               *gsc.Service
	ga4               *ga4.Service
	opportunities     *opportunities.Service
	indexNow          *indexnow.Service
	rank              rank.Service
	dashboard         *dashboard.Service
	reports           *reports.Service
	reportTemplates   *reports.TemplateService
	embeds            *embeds.Service
	embedRenderer     *embeds.Renderer
	oauthCallbackPort int
	// listenAddr holds the bound host:port (Options.ListenAddr, then the Serve listener).
	listenAddr atomic.Pointer[string]
	// dedicatedCallback is the running use_dedicated_callback listener, if any.
	dedicatedMu       sync.Mutex
	dedicatedCallback *GoogleCallbackListener

	closing   chan struct{}
	closeOnce sync.Once
	// mcpClosed is closed once every MCP session has closed; nil when /mcp is unmounted.
	mcpClosed <-chan struct{}

	distFS    fs.FS
	indexHTML []byte
}

// New constructs a configured local HTTP server chassis.
func New(opts Options) (*Server, error) {
	port := opts.Config.Server.Port
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("httpserver: invalid port %d", port)
	}

	heartbeat := opts.HeartbeatInterval
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeatInterval
	}
	writeTimeout := opts.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = DefaultWriteTimeout
	}

	var baseHandler slog.Handler = slog.DiscardHandler
	if opts.Logger != nil {
		baseHandler = opts.Logger.Handler()
	}
	logger := slog.New(config.NewRedactingHandler(baseHandler))

	auth, err := NewBootstrapAuth(opts.BootstrapToken)
	if err != nil {
		return nil, err
	}

	distFS := ui.DistFS()
	indexHTML, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		return nil, fmt.Errorf("httpserver: read embedded index.html: %w", err)
	}

	// The embed renderer is built once, and only when embeds are mounted, so a
	// widget template without <script type="module"> fails fast here (A50-9).
	var embedRenderer *embeds.Renderer
	if opts.Embeds != nil {
		embedRenderer, err = newEmbedRenderer(opts.widgetFS)
		if err != nil {
			return nil, err
		}
	}

	s := &Server{
		version:           opts.Version,
		heartbeatInterval: heartbeat,
		writeTimeout:      writeTimeout,
		shutdownTimeout:   DefaultShutdownTimeout,
		dbPing:            opts.DBPing,
		logger:            logger,
		auth:              auth,
		broker:            opts.EventBroker,
		projects:          opts.Projects,
		jobsEngine:        opts.JobsEngine,
		jobsRepo:          opts.JobsRepo,
		scraper:           opts.Scraper,
		projectContext:    opts.ProjectContext,
		websiteResearch:   opts.WebsiteResearch,
		keywords:          opts.Keywords,
		audits:            opts.Audits,
		webBotAuth:        opts.WebBotAuth,
		budgetGuard:       opts.BudgetGuard,
		dataForSEO:        opts.DataForSEO,
		llmClient:         opts.LLMClient,
		aivisConfig:       opts.AIVisConfig,
		aivisResults:      opts.AIVisResults,
		aivisResearch:     opts.AIVisResearch,
		aivisExplorer:     opts.AIVisExplorer,
		aivisBrandLookup:  opts.AIVisBrandLookup,
		backlinks:         opts.Backlinks,
		domainIntel:       opts.DomainIntel,
		externalSecrets:   collectExternalSecrets(opts.Config),
		google:            opts.Google,
		gsc:               opts.GSC,
		ga4:               opts.GA4,
		opportunities:     opts.Opportunities,
		indexNow:          opts.IndexNow,
		rank:              opts.Rank,
		dashboard:         opts.Dashboard,
		reports:           opts.Reports,
		reportTemplates:   opts.ReportTemplates,
		embeds:            opts.Embeds,
		embedRenderer:     embedRenderer,
		oauthCallbackPort: opts.Config.Server.OAuthCallbackPort,
		closing:           make(chan struct{}),
		distFS:            distFS,
		indexHTML:         indexHTML,
	}
	if opts.Registry != nil {
		s.registry.Store(opts.Registry)
	}
	if addr := strings.TrimSpace(opts.ListenAddr); addr != "" {
		s.listenAddr.Store(&addr)
	}
	if opts.MCP != nil {
		if opts.MCP.Registry == nil {
			return nil, errors.New("httpserver: MCPOptions.Registry must not be nil")
		}
		s.mcp = newMCPEndpoint(opts.MCP, opts.Version, logger, auth, s.closing)
	}
	s.handler = s.buildRouter()
	return s, nil
}

// Handler returns the root HTTP handler (including Host/Origin guard and logging middleware).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// BootstrapToken returns the active per-process bootstrap token.
func (s *Server) BootstrapToken() string {
	return s.auth.Token()
}

// CurrentRegistry returns the currently active provider registry.
func (s *Server) CurrentRegistry() *provider.Registry {
	return s.registry.Load()
}

// Serve serves HTTP requests on an already-bound listener and performs a graceful
// shutdown (with a 10s timeout) when ctx is canceled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return errors.New("httpserver: listener must not be nil")
	}
	if addr := ln.Addr(); addr != nil {
		bound := addr.String()
		s.listenAddr.Store(&bound)
	}

	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		WriteTimeout:      s.writeTimeout,
		IdleTimeout:       DefaultIdleTimeout,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelError),
	}

	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			errCh <- nil
			return
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		// Start the budget first: signalClosing never blocks, and closing MCP sessions (which
		// waits for in-flight tool handlers) is bounded by the same budget below.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
		defer cancel()
		mcpClosed := s.signalClosing()
		shutdownErr := srv.Shutdown(shutdownCtx)
		serveErr := <-errCh
		if mcpClosed != nil {
			select {
			case <-mcpClosed:
			case <-shutdownCtx.Done():
				s.logger.Warn("mcp sessions still closing after the shutdown budget; in-flight tool calls were abandoned")
			}
		}
		if shutdownErr != nil {
			return shutdownErr
		}
		return serveErr
	}
}

// signalClosing closes s.closing and the broker, starts closing every MCP session in the
// background, and returns the channel that reports when those sessions have closed (nil when
// /mcp is unmounted). It never blocks.
func (s *Server) signalClosing() <-chan struct{} {
	s.closeOnce.Do(func() {
		close(s.closing)
		if s.broker != nil {
			s.broker.Close()
		}
		if s.mcp != nil {
			s.mcpClosed = s.mcp.closeSessions()
		}
	})
	return s.mcpClosed
}

func (s *Server) handleDomainError(w http.ResponseWriter, r *http.Request, err error) {
	status, _ := domain.ErrorStatusAndCode(err)
	if status >= http.StatusInternalServerError && s.logger != nil {
		s.logger.ErrorContext(r.Context(), "http handler error",
			slog.String("method", r.Method),
			// The path is redacted so no route can log a capability token (W50 ruling 9).
			slog.String("path", redactedRequestPath(r)),
			slog.String("err", err.Error()),
		)
	}
	writeDomainError(w, err)
}

func (s *Server) buildRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(s.hostGuard)
	r.Use(RequestLogger(s.logger))

	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	})

	// Public, session-free Web Bot Auth key directory (reverse-proxied verifiers send
	// Host: <signature_agent_origin>); hostGuard admits that Host on this route only.
	r.Get(SignaturesDirectoryPath, s.handleSignaturesDirectory)
	r.Head(SignaturesDirectoryPath, s.handleSignaturesDirectory)

	r.Get("/api/v1/health", s.handleHealth)
	r.Post("/api/v1/auth/exchange", s.handleAuthExchange)

	// The Google OAuth callback is session-exempt: Google's top-level redirect carries no
	// SameSite=Strict lab_session cookie, so the single-use PKCE state authenticates it.
	// hostGuard and RequestLogger (path only, never the query) still run first. It is mounted
	// for every method so the handler itself answers non-GET with 405 and Allow: GET.
	if s.google != nil {
		r.Handle(googleCallbackRoute, http.HandlerFunc(s.handleGoogleCallback))
	}

	sse := newSSEHandler(s.heartbeatInterval, s.closing, s.broker)
	r.Group(func(authed chi.Router) {
		authed.Use(s.auth.RequireSession)
		authed.Get("/api/v1/session", s.handleSession)
		authed.Get("/api/v1/events", sse.ServeHTTP)

		if s.projects != nil {
			authed.Get("/api/v1/projects", s.handleListProjects)
			authed.Post("/api/v1/projects", s.handleCreateProject)
			authed.Get("/api/v1/projects/{projectId}", s.handleGetProject)
			authed.Patch("/api/v1/projects/{projectId}", s.handleUpdateProject)
			authed.Post("/api/v1/projects/{projectId}/archive", s.handleArchiveProject)
			authed.Post("/api/v1/projects/{projectId}/restore", s.handleRestoreProject)
			authed.Delete("/api/v1/projects/{projectId}", s.handleDeleteProject)
		}

		if s.projectContext != nil {
			authed.Post("/api/v1/projects/{projectId}/onboarding/save", s.handleSaveOnboarding)
			authed.Get("/api/v1/projects/{projectId}/context", s.handleGetProjectContext)
			authed.Patch("/api/v1/projects/{projectId}/context", s.handlePatchProjectContext)
		}

		if s.websiteResearch != nil {
			authed.Post("/api/v1/projects/{projectId}/website/research", s.handleWebsiteResearch)
			authed.Post("/api/v1/projects/{projectId}/website/setup", s.handleWebsiteSetup)
		}

		if s.keywords != nil {
			authed.Get("/api/v1/projects/{projectId}/keywords/suggestions", s.handleGetKeywordSuggestions)
			authed.Post("/api/v1/projects/{projectId}/keywords/suggestions/generate", s.handleGenerateKeywordSuggestions)
			authed.Get("/api/v1/projects/{projectId}/keywords/countries", s.handleListKeywordCountries)
			authed.Get("/api/v1/projects/{projectId}/keywords/locations", s.handleSearchKeywordLocations)
			authed.Post("/api/v1/projects/{projectId}/keywords/research", s.handleResearchKeywords)
			authed.Post("/api/v1/projects/{projectId}/keywords/metrics", s.handleGetKeywordMetrics)
			authed.Get("/api/v1/projects/{projectId}/saved-keywords", s.handleListSavedKeywords)
			authed.Post("/api/v1/projects/{projectId}/saved-keywords", s.handleSaveKeywords)
			authed.Delete("/api/v1/projects/{projectId}/saved-keywords", s.handleDeleteSavedKeywords)
			authed.Post("/api/v1/projects/{projectId}/saved-keywords/refresh-metrics", s.handleRefreshSavedKeywordMetrics)
			authed.Post("/api/v1/projects/{projectId}/saved-keywords/tags", s.handleManageSavedKeywordTags)
			authed.Patch("/api/v1/projects/{projectId}/saved-keywords/tags/{tagId}", s.handleUpdateSavedKeywordTag)
			authed.Delete("/api/v1/projects/{projectId}/saved-keywords/tags/{tagId}", s.handleDeleteSavedKeywordTag)
			authed.Post("/api/v1/projects/{projectId}/saved-keywords/import", s.handleImportSavedKeywords)
			authed.Get("/api/v1/projects/{projectId}/saved-keywords/export", s.handleExportSavedKeywords)
			authed.Post("/api/v1/projects/{projectId}/serp/check", s.handleCheckSERP)
		}

		if s.scraper != nil {
			authed.Post("/api/v1/scrape/onboarding", s.handleScrapeOnboarding)
			authed.Post("/api/v1/scrape/map-links", s.handleScrapeMapLinks)
			authed.Post("/api/v1/scrape/read-pages", s.handleScrapeReadPages)
		}

		if s.jobsRepo != nil {
			authed.Get("/api/v1/jobs", s.handleListJobs)
			authed.Get("/api/v1/jobs/{jobId}", s.handleGetJob)
			authed.Get("/api/v1/schedules", s.handleListSchedules)
			authed.Post("/api/v1/schedules", s.handleCreateSchedule)
			authed.Patch("/api/v1/schedules/{scheduleId}", s.handleUpdateSchedule)
			authed.Delete("/api/v1/schedules/{scheduleId}", s.handleDeleteSchedule)
		}

		if s.jobsEngine != nil {
			authed.Post("/api/v1/jobs/{jobId}/cancel", s.handleCancelJob)
			authed.Post("/api/v1/jobs/{jobId}/retry", s.handleRetryJob)
			authed.Post("/api/v1/schedules/{scheduleId}/trigger", s.handleTriggerSchedule)
			authed.Post("/api/v1/cron/tick", s.handleCronTick)
		}

		if s.audits != nil {
			authed.Get("/api/v1/projects/{projectId}/audits", s.handleListAudits)
			authed.Post("/api/v1/projects/{projectId}/audits", s.handleStartAudit)
			authed.Get("/api/v1/projects/{projectId}/audits/capabilities", s.handleGetAuditCapabilities)
			authed.Get("/api/v1/projects/{projectId}/audits/{auditId}", s.handleGetAuditSummary)
			authed.Get("/api/v1/projects/{projectId}/audits/{auditId}/pages", s.handleListAuditPages)
			authed.Get("/api/v1/projects/{projectId}/audits/{auditId}/pages/{pageId}", s.handleGetAuditPageDetail)
			authed.Get("/api/v1/projects/{projectId}/audits/{auditId}/issues", s.handleListAuditIssues)
			authed.Post("/api/v1/projects/{projectId}/audits/{auditId}/cancel", s.handleCancelAudit)
			authed.Delete("/api/v1/projects/{projectId}/audits/{auditId}", s.handleDeleteAudit)
			authed.Get("/api/v1/projects/{projectId}/audits/{auditId}/lighthouse/{resultId}", s.handleGetAuditLighthouseExport)
			authed.Get("/api/v1/projects/{projectId}/crawler-credentials", s.handleListCrawlerCredentials)
			authed.Put("/api/v1/projects/{projectId}/crawler-credentials", s.handlePutCrawlerCredential)
			authed.Delete("/api/v1/projects/{projectId}/crawler-credentials/{credentialId}", s.handleDeleteCrawlerCredential)
		}

		if s.budgetGuard != nil {
			authed.Get("/api/v1/budget/summary", s.handleGetBudgetSummary)
		}
		if s.dataForSEO != nil {
			authed.Get("/api/v1/external/balance", s.handleGetExternalBalance)
		}
		if s.dataForSEO != nil || s.llmClient != nil {
			authed.Post("/api/v1/external/check", s.handlePostExternalCheck)
		}

		if s.aivisConfig != nil {
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/tracker", s.handleGetAIVisTracker)
			authed.Put("/api/v1/projects/{projectId}/ai-visibility/tracker", s.handlePutAIVisTracker)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/prompts/generate", s.handleGenerateAIVisPrompts)
			authed.Patch("/api/v1/projects/{projectId}/ai-visibility/schedule", s.handlePatchAIVisSchedule)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/prompts/import", s.handleImportAIVisPrompts)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/prompts/export", s.handleExportAIVisPrompts)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/estimate", s.handleEstimateAIVisCost)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/runs", s.handleRunAIVisCheck)
		}
		if s.aivisResults != nil {
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/runs", s.handleListAIVisRuns)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/runs/{runId}", s.handleGetAIVisRun)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/runs/{runId}/re-evaluate", s.handleReEvaluateAIVisRun)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/results", s.handleGetAIVisResults)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/observations/{observationId}", s.handleGetAIVisObservation)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/sources", s.handleGetAIVisSources)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/trend", s.handleGetAIVisTrend)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/export", s.handleCreateAIVisExport)
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/exports/{exportId}", s.handleDownloadAIVisExport)
		}
		if s.aivisResearch != nil {
			authed.Get("/api/v1/projects/{projectId}/ai-visibility/research/keywords", s.handleGetAIVisResearchKeywords)
			authed.Patch("/api/v1/projects/{projectId}/ai-visibility/research/keywords", s.handlePatchAIVisResearchKeywords)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/research/setup", s.handleStartAIVisResearchSetup)
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/research", s.handleRunAIVisPromptResearch)
		}
		if s.aivisExplorer != nil {
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/explore", s.handleExploreAIVisPrompt)
		}
		if s.aivisBrandLookup != nil {
			authed.Post("/api/v1/projects/{projectId}/ai-visibility/brand-lookup", s.handleAIVisBrandLookup)
		}

		if s.backlinks != nil {
			authed.Post("/api/v1/projects/{projectId}/backlinks/summary", s.handleBacklinksSummary)
			authed.Post("/api/v1/projects/{projectId}/backlinks/list", s.handleBacklinksList)
			authed.Post("/api/v1/projects/{projectId}/backlinks/referring-domains", s.handleBacklinksReferringDomains)
			authed.Post("/api/v1/projects/{projectId}/backlinks/pages", s.handleBacklinksPages)
			authed.Post("/api/v1/projects/{projectId}/backlinks/history", s.handleBacklinksHistory)
			authed.Get("/api/v1/projects/{projectId}/backlinks/snapshots", s.handleListBacklinkSnapshots)
			authed.Post("/api/v1/projects/{projectId}/backlinks/snapshots", s.handleCaptureBacklinkSnapshot)
		}

		if s.domainIntel != nil {
			authed.Post("/api/v1/projects/{projectId}/domain/overview", s.handleDomainOverview)
			authed.Post("/api/v1/projects/{projectId}/domain/ranked-keywords", s.handleDomainRankedKeywords)
			authed.Post("/api/v1/projects/{projectId}/domain/relevant-pages", s.handleDomainRelevantPages)
			authed.Post("/api/v1/projects/{projectId}/domain/serp-competitors", s.handleDomainSerpCompetitors)
			authed.Post("/api/v1/projects/{projectId}/domain/suggested-keywords", s.handleDomainSuggestedKeywords)
		}

		if s.google != nil {
			authed.Get("/api/v1/projects/{projectId}/google/status", s.handleGoogleStatus)
			authed.Post("/api/v1/projects/{projectId}/google/oauth/start", s.handleGoogleOAuthStart)
			authed.Delete("/api/v1/projects/{projectId}/google/{provider}", s.handleGoogleDisconnect)
		}

		if s.gsc != nil {
			authed.Get("/api/v1/projects/{projectId}/gsc/sites", s.handleGSCSites)
			authed.Put("/api/v1/projects/{projectId}/gsc/site", s.handleGSCBindSite)
			authed.Post("/api/v1/projects/{projectId}/gsc/performance", s.handleGSCPerformance)
			authed.Get("/api/v1/projects/{projectId}/gsc/overview", s.handleGSCOverview)
			authed.Get("/api/v1/projects/{projectId}/gsc/table", s.handleGSCTable)
			authed.Get("/api/v1/projects/{projectId}/gsc/changes", s.handleGSCChanges)
			authed.Get("/api/v1/projects/{projectId}/gsc/detail", s.handleGSCDetail)
			authed.Post("/api/v1/projects/{projectId}/gsc/inspect", s.handleGSCInspect)
			authed.Get("/api/v1/projects/{projectId}/gsc/seeds", s.handleGSCSeeds)
		}

		if s.ga4 != nil {
			authed.Get("/api/v1/projects/{projectId}/ga4/properties", s.handleGA4Properties)
			authed.Put("/api/v1/projects/{projectId}/ga4/property", s.handleGA4BindProperty)
			authed.Post("/api/v1/projects/{projectId}/ga4/reports/{kind}", s.handleGA4Report)
		}

		if s.opportunities != nil {
			authed.Get("/api/v1/projects/{projectId}/search-opportunities", s.handleSearchOpportunities)
		}

		if s.indexNow != nil {
			authed.Get("/api/v1/projects/{projectId}/indexnow", s.handleGetIndexNowKey)
			authed.Post("/api/v1/projects/{projectId}/indexnow/key", s.handleEnsureIndexNowKey)
			authed.Get("/api/v1/projects/{projectId}/indexnow/verify", s.handleVerifyIndexNow)
			authed.Post("/api/v1/projects/{projectId}/indexnow/submit", s.handleSubmitIndexNow)
		}

		if s.rank != nil {
			authed.Get("/api/v1/projects/{projectId}/rank/configs", s.handleListRankConfigs)
			authed.Post("/api/v1/projects/{projectId}/rank/configs", s.handleCreateRankConfig)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}", s.handleGetRankConfig)
			authed.Patch("/api/v1/projects/{projectId}/rank/configs/{configId}", s.handlePatchRankConfig)
			authed.Delete("/api/v1/projects/{projectId}/rank/configs/{configId}", s.handleDeleteRankConfig)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}/keywords", s.handleListRankKeywords)
			authed.Post("/api/v1/projects/{projectId}/rank/configs/{configId}/keywords", s.handleAddRankKeywords)
			authed.Delete("/api/v1/projects/{projectId}/rank/configs/{configId}/keywords", s.handleRemoveRankKeywords)
			authed.Patch("/api/v1/projects/{projectId}/rank/configs/{configId}/keywords/pin", s.handlePinRankKeywords)
			authed.Post("/api/v1/projects/{projectId}/rank/configs/{configId}/refresh-metrics", s.handleRefreshRankMetrics)
			authed.Post("/api/v1/projects/{projectId}/rank/configs/{configId}/estimate", s.handleEstimateRankCheck)
			authed.Post("/api/v1/projects/{projectId}/rank/configs/{configId}/runs", s.handleTriggerRankRun)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}/runs", s.handleListRankRuns)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}/results", s.handleGetRankResults)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}/trend", s.handleGetRankTrend)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}/matrix", s.handleGetRankMatrix)
			authed.Get("/api/v1/projects/{projectId}/rank/configs/{configId}/keywords/{keywordId}/history", s.handleGetRankKeywordHistory)
		}

		if s.dashboard != nil {
			authed.Get("/api/v1/projects/{projectId}/dashboard", s.handleGetDashboard)
			authed.Post("/api/v1/projects/{projectId}/dashboard/refresh", s.handleRefreshDashboard)
		}

		if s.reports != nil {
			authed.Get("/api/v1/projects/{projectId}/reports", s.handleListReports)
			authed.Post("/api/v1/projects/{projectId}/reports", s.handleSaveReport)
			authed.Get("/api/v1/projects/{projectId}/reports/{reportId}", s.handleGetReport)
			authed.Put("/api/v1/projects/{projectId}/reports/{reportId}", s.handlePutReport)
			authed.Delete("/api/v1/projects/{projectId}/reports/{reportId}", s.handleDeleteReport)
			authed.Post("/api/v1/projects/{projectId}/reports/{reportId}/share", s.handleShareReport)
			authed.Delete("/api/v1/projects/{projectId}/reports/{reportId}/share", s.handleUnshareReport)
			// Session-authenticated sandboxed report document (spec 4.2 and 6.1).
			authed.Get("/r/{reportId}", s.handleReportDocument)
			authed.Head("/r/{reportId}", s.handleReportDocument)
		}

		if s.reportTemplates != nil {
			authed.Get("/api/v1/projects/{projectId}/templates", s.handleListReportTemplates)
			authed.Post("/api/v1/projects/{projectId}/templates", s.handleSaveReportTemplate)
			authed.Put("/api/v1/projects/{projectId}/templates/{templateId}", s.handlePutReportTemplate)
			authed.Delete("/api/v1/projects/{projectId}/templates/{templateId}", s.handleDeleteReportTemplate)
		}

		if s.embeds != nil {
			authed.Get("/api/v1/projects/{projectId}/embeds", s.handleListEmbeds)
			authed.Post("/api/v1/projects/{projectId}/embeds", s.handleCreateEmbed)
			authed.Post("/api/v1/projects/{projectId}/embeds/{embedId}/revoke", s.handleRevokeEmbed)
			authed.Delete("/api/v1/projects/{projectId}/embeds/{embedId}", s.handleRevokeEmbed)
		}
	})

	// Public token-scoped read-only embeds (spec 5.2 B.1). r.Handle serves every
	// method, so chi never answers 405 before the token-first uniform 404 gate.
	// hostGuard (loopback Host only, no Origin check, see isEmbedRequest) and
	// RequestLogger (which redacts the token) still run first.
	if s.embeds != nil {
		r.Handle("/e/{token}", http.HandlerFunc(s.handleEmbedPage))
		r.Handle("/e/{token}/data", http.HandlerFunc(s.handleEmbedData))
	}

	// The local loopback share link is the only cookie-exempt report route. hostGuard and
	// RequestLogger (which redacts the token) still run first.
	if s.reports != nil {
		r.Get("/r/share/{token}", s.handleSharedReportDocument)
		r.Head("/r/share/{token}", s.handleSharedReportDocument)
	}

	// /mcp sits outside the RequireSession group: MCPAuthMiddleware accepts the bearer token or
	// the session cookie. hostGuard and RequestLogger above still run first.
	if s.mcp != nil {
		r.Handle(MCPPath, s.mcp.handler)
	} else {
		r.Handle(MCPPath, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSONError(w, http.StatusNotFound, "not found")
		}))
	}

	reportWidgetsServer := http.StripPrefix("/report-widgets/", http.FileServerFS(ui.ReportWidgetsFS()))
	r.Handle("/report-widgets/*", reportWidgetsServer)

	// Mount the SPA/token fallback via NotFound rather than Handle("/*") so chi dispatches
	// r.MethodNotAllowed (405) when an unsupported verb targets a registered route.
	r.NotFound(s.spaAndTokenHandler().ServeHTTP)
	return r
}

// hostGuard applies DirectoryHostGuard to GET/HEAD of the exact, unescaped public
// signatures directory path and the strict loopback HostOriginGuard to every other
// request (all /api/* routes, report widgets, and the SPA).
// When embeds are mounted, /e/{token} and /e/{token}/data get embedHostGuard
// instead: loopback Host only, with no Origin check.
func (s *Server) hostGuard(next http.Handler) http.Handler {
	strict := HostOriginGuard(next)
	directory := DirectoryHostGuard(s.webBotAuth)(next)
	embed := embedHostGuard(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSignaturesDirectoryRequest(r) {
			directory.ServeHTTP(w, r)
			return
		}
		// /e/{token} and /e/{token}/data (only when mounted): loopback Host is
		// still enforced first (403), but the Origin check is skipped so the
		// handler's token-first uniform 404 runs for every method and Origin.
		if s.embeds != nil && isEmbedRequest(r) {
			embed.ServeHTTP(w, r)
			return
		}
		strict.ServeHTTP(w, r)
	})
}

func isSignaturesDirectoryRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return r.URL != nil && r.URL.RawPath == "" && r.URL.Path == SignaturesDirectoryPath
}

// DirectoryHostGuard admits loopback Hosts ("127.0.0.1" / "localhost", any valid port) and,
// when signer is non-nil, exactly the configured crawler.signature_agent_origin authority
// (signer.IsAllowedDirectoryHost). Every other Host receives 403 Forbidden. It is used only
// for the public signatures directory, which is unauthenticated and stateless.
func DirectoryHostGuard(signer *audit.WebBotAuthSigner) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowed := isAllowedHost(r.Host)
			if !allowed && signer != nil {
				allowed = signer.IsAllowedDirectoryHost(r.Host)
			}
			if !allowed {
				writeJSONError(w, http.StatusForbidden, "forbidden host")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// handleSignaturesDirectory serves the signed public JWK directory, or 404 when Web Bot
// Auth signing is not wired or not enabled.
func (s *Server) handleSignaturesDirectory(w http.ResponseWriter, r *http.Request) {
	if s.webBotAuth == nil {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	s.webBotAuth.ServeSignaturesDirectory(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	statusCode := http.StatusOK
	overallStatus := "ok"
	dbStatus := "disabled"

	if s.dbPing != nil {
		pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.dbPing(pingCtx); err != nil {
			statusCode = http.StatusServiceUnavailable
			overallStatus = "degraded"
			dbStatus = "error"
			s.logger.WarnContext(r.Context(), "health db ping failed")
		} else {
			dbStatus = "ok"
		}
	}

	slots := map[string]string{}
	if reg := s.CurrentRegistry(); reg != nil {
		slots = reg.StatusSnapshot()
	}

	writeJSON(w, statusCode, map[string]any{
		"status":  overallStatus,
		"service": serviceName,
		"version": s.version,
		"db":      dbStatus,
		"slots":   slots,
	})
}

func (s *Server) handleAuthExchange(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, 4096)
	defer body.Close()

	var payload struct {
		Token string `json:"token"`
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !s.auth.VerifyToken(payload.Token) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	s.auth.SetSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleSession(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) spaAndTokenHandler() http.Handler {
	fileServer := http.FileServerFS(s.distFS)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/" && r.URL.Query().Has("token") {
			candidate := r.URL.Query().Get("token")
			if !s.auth.VerifyToken(candidate) {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			s.auth.SetSessionCookie(w)
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}

		clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if clean != "" && clean != "index.html" {
			if info, err := fs.Stat(s.distFS, clean); err == nil && !info.IsDir() {
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(s.indexHTML)
		}
	})
}
