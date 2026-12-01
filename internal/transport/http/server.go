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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/backlinks"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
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
}

// Server hosts the local loopback HTTP API, SSE event stream, report widgets, and embedded SPA.
type Server struct {
	host              string
	port              int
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

	closing   chan struct{}
	closeOnce sync.Once
	// mcpClosed is closed once every MCP session has closed; nil when /mcp is unmounted.
	mcpClosed <-chan struct{}

	distFS    fs.FS
	indexHTML []byte
}

// New constructs a configured local HTTP server chassis.
func New(opts Options) (*Server, error) {
	host := strings.TrimSpace(opts.Config.Server.Host)
	if host == "" {
		host = config.DefaultHost
	}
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

	s := &Server{
		host:              host,
		port:              port,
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
		closing:           make(chan struct{}),
		distFS:            distFS,
		indexHTML:         indexHTML,
	}
	if opts.Registry != nil {
		s.registry.Store(opts.Registry)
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

// HeartbeatInterval returns the configured SSE heartbeat interval.
func (s *Server) HeartbeatInterval() time.Duration {
	return s.heartbeatInterval
}

// SwapRegistry atomically replaces the active provider registry served by /api/v1/health
// and runtime capability consumers without restarting the HTTP server.
func (s *Server) SwapRegistry(reg *provider.Registry) {
	s.registry.Store(reg)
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

// Start binds Host:Port and delegates to Serve.
func (s *Server) Start(ctx context.Context) error {
	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("httpserver: listen %s: %w", addr, err)
	}
	return s.Serve(ctx, ln)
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
			slog.String("path", r.URL.Path),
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
	})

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
func (s *Server) hostGuard(next http.Handler) http.Handler {
	strict := HostOriginGuard(next)
	directory := DirectoryHostGuard(s.webBotAuth)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSignaturesDirectoryRequest(r) {
			directory.ServeHTTP(w, r)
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
