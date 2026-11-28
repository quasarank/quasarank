package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

// AuditCapabilities reports live runtime capability availability for site audits (Spec §7.1).
type AuditCapabilities struct {
	CanRenderJavaScript   bool   `json:"canRenderJavaScript"`
	CanStoreCrawlerAccess bool   `json:"canStoreCrawlerAccess"`
	CanRunLighthouse      bool   `json:"canRunLighthouse"`
	LighthouseProvider    string `json:"lighthouseProvider"`
	ExtAnalyzerMode       string `json:"extAnalyzerMode"`
}

// StartAuditInput carries caller-supplied parameters to launch a new site audit.
type StartAuditInput struct {
	ProjectID          uuid.UUID
	StartURL           string
	MaxPages           int
	LighthouseStrategy string
	RenderJavaScript   bool
	ExcludePaths       []string
	RenderCreditCap    int
}

// ServiceOptions configures Service construction and optional clean-skip/test dependencies.
type ServiceOptions struct {
	Repo              domain.AuditRepository
	Projects          *projects.Service
	JobsEngine        *jobs.Engine
	Cache             *filecache.Store
	NetGuard          *netguard.Client
	RegistryProvider  func() *provider.Registry
	Broker            jobs.EventPublisher
	Credentials       domain.CredentialResolver
	CredentialService *CrawlerCredentialService
	Signer            domain.RequestSigner
	Lighthouse        domain.LighthouseRunner
	LookupHostIPs     func(ctx context.Context, host string) ([]netip.Addr, error)
	AllowLoopback     bool
	Clock             func() time.Time
	ThrottleOpts      []ThrottleOption
	ChunkSoftDeadline time.Duration
	Logger            *slog.Logger
}

type auditTestHooks struct {
	onChunkClaimed         func(chunkNo int, claimed domain.ClaimedChunk, limits CrawlWindowLimits)
	afterSubBatchPersisted func(chunkNo, batchNo, attemptedInChunk int) error
}

// Service orchestrates technical SEO site audit lifecycle, queries, and capabilities.
type Service struct {
	repo              domain.AuditRepository
	projects          *projects.Service
	jobsEngine        *jobs.Engine
	cache             *filecache.Store
	netguard          *netguard.Client
	registryProvider  func() *provider.Registry
	broker            jobs.EventPublisher
	credentials       domain.CredentialResolver
	credentialService *CrawlerCredentialService
	signer            domain.RequestSigner
	lighthouse        domain.LighthouseRunner
	lookupHostIPs     func(ctx context.Context, host string) ([]netip.Addr, error)
	allowLoopback     bool
	clock             func() time.Time
	throttleOpts      []ThrottleOption
	chunkSoftDeadline time.Duration
	logger            *slog.Logger
	hooks             auditTestHooks
}

// NewService constructs a site audit Service with canonical defaults for omitted options.
func NewService(opts ServiceOptions) *Service {
	clk := opts.Clock
	if clk == nil {
		clk = time.Now
	}
	ng := opts.NetGuard
	if ng == nil {
		ng = netguard.New()
	}
	softDeadline := opts.ChunkSoftDeadline
	if softDeadline <= 0 {
		softDeadline = DefaultChunkSoftDeadline
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var credentials domain.CredentialResolver = opts.Credentials
	if credentials == nil && opts.CredentialService != nil {
		credentials = opts.CredentialService
	}
	throttleOpts := append([]ThrottleOption(nil), opts.ThrottleOpts...)
	if len(throttleOpts) == 0 && opts.Clock != nil {
		throttleOpts = []ThrottleOption{WithThrottleClock(opts.Clock, nil)}
	}
	return &Service{
		repo:              opts.Repo,
		projects:          opts.Projects,
		jobsEngine:        opts.JobsEngine,
		cache:             opts.Cache,
		netguard:          ng,
		registryProvider:  opts.RegistryProvider,
		broker:            opts.Broker,
		credentials:       credentials,
		credentialService: opts.CredentialService,
		signer:            opts.Signer,
		lighthouse:        opts.Lighthouse,
		lookupHostIPs:     opts.LookupHostIPs,
		allowLoopback:     opts.AllowLoopback,
		clock:             clk,
		throttleOpts:      throttleOpts,
		chunkSoftDeadline: softDeadline,
		logger:            logger,
	}
}

// StartAudit validates inputs, atomically creates the audit and queued site_audit job,
// wakes idle workers, and emits the initial audit.progress event.
func (s *Service) StartAudit(ctx context.Context, in StartAuditInput) (domain.Audit, error) {
	if s.repo == nil {
		return domain.Audit{}, errors.New("audit service: repository is required")
	}
	if in.ProjectID == uuid.Nil {
		return domain.Audit{}, fmt.Errorf("%w: projectId is required", domain.ErrValidation)
	}

	normalizedURL, err := NormalizeAndValidateStartURL(ctx, in.StartURL, s.allowLoopback, s.lookupHostIPs)
	if err != nil {
		return domain.Audit{}, err
	}

	maxPages := in.MaxPages
	if maxPages == 0 {
		maxPages = domain.DefaultAuditPages
	}
	if maxPages < domain.MinAuditPages || maxPages > domain.MaxAuditPages {
		return domain.Audit{}, fmt.Errorf("%w: maxPages must be between %d and %d", domain.ErrValidation, domain.MinAuditPages, domain.MaxAuditPages)
	}

	lhStrategy := strings.ToLower(strings.TrimSpace(in.LighthouseStrategy))
	if lhStrategy == "" {
		lhStrategy = string(domain.LighthouseStrategyAuto)
	}
	if lhStrategy != string(domain.LighthouseStrategyAuto) && lhStrategy != string(domain.LighthouseStrategyNone) {
		return domain.Audit{}, fmt.Errorf("%w: invalid lighthouseStrategy %q", domain.ErrValidation, in.LighthouseStrategy)
	}

	excludePaths, err := ValidateExcludePaths(in.ExcludePaths)
	if err != nil {
		return domain.Audit{}, err
	}
	if in.RenderCreditCap < 0 {
		return domain.Audit{}, fmt.Errorf("%w: renderCreditCap must be >= 0", domain.ErrValidation)
	}

	cfg := domain.AuditConfig{
		MaxPages:           maxPages,
		LighthouseStrategy: lhStrategy,
		RenderJavaScript:   in.RenderJavaScript,
		ExcludePaths:       excludePaths,
		RenderCreditCap:    in.RenderCreditCap,
	}

	created, err := s.repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID:  in.ProjectID,
		StartURL:   normalizedURL,
		Config:     cfg,
		PagesTotal: 0,
	})
	if err != nil {
		return domain.Audit{}, err
	}

	if s.jobsEngine != nil {
		s.jobsEngine.Wake()
	}

	if s.broker != nil {
		s.broker.Publish(EventAuditProgress, AuditProgressEvent{
			AuditID:      created.ID,
			ProjectID:    created.ProjectID,
			JobID:        created.JobID,
			Status:       created.Status,
			CurrentPhase: created.CurrentPhase,
			PagesCrawled: created.PagesCrawled,
			PagesTotal:   created.PagesTotal,
			RecentPages:  []AuditRecentPage{},
			Timestamp:    s.now().UTC(),
		})
	}

	return created, nil
}

// CancelAudit cancels the underlying async job (ignoring already-terminal conflicts),
// atomically cancels the audit while purging transient tables, and emits terminal audit.progress.
func (s *Service) CancelAudit(ctx context.Context, projectID, auditID uuid.UUID) (domain.Audit, error) {
	if s.repo == nil {
		return domain.Audit{}, errors.New("audit service: repository is required")
	}
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return domain.Audit{}, fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}

	cur, err := s.repo.GetAudit(ctx, projectID, auditID)
	if err != nil {
		return domain.Audit{}, err
	}

	if cur.Status == domain.AuditStatusRunning && cur.JobID != nil && s.jobsEngine != nil {
		if _, cancelErr := s.jobsEngine.Cancel(ctx, *cur.JobID); cancelErr != nil {
			if !errors.Is(cancelErr, domain.ErrConflict) && !errors.Is(cancelErr, domain.ErrNotFound) {
				return domain.Audit{}, cancelErr
			}
		}
	}

	cancelled, err := s.repo.CancelAuditAndPurgeTemp(ctx, projectID, auditID)
	if err != nil {
		return domain.Audit{}, err
	}

	if s.broker != nil {
		s.broker.Publish(EventAuditProgress, AuditProgressEvent{
			AuditID:             cancelled.ID,
			ProjectID:           cancelled.ProjectID,
			JobID:               cancelled.JobID,
			Status:              domain.AuditStatusCancelled,
			CurrentPhase:        domain.AuditPhaseCancelled,
			PagesCrawled:        cancelled.PagesCrawled,
			PagesTotal:          cancelled.PagesTotal,
			LighthouseCompleted: cancelled.LighthouseCompleted,
			LighthouseFailed:    cancelled.LighthouseFailed,
			LighthouseTotal:     cancelled.LighthouseTotal,
			RecentPages:         []AuditRecentPage{},
			ErrorCode:           cancelled.ErrorCode,
			Timestamp:           s.now().UTC(),
		})
	}

	return cancelled, nil
}

// DeleteAudit deletes an audit (cancelling any running job best-effort) and removes
// associated filecache artifacts (audit_links and Lighthouse JSON entries).
func (s *Service) DeleteAudit(ctx context.Context, projectID, auditID uuid.UUID) error {
	if s.repo == nil {
		return errors.New("audit service: repository is required")
	}
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}

	if cur, err := s.repo.GetAudit(ctx, projectID, auditID); err == nil {
		if cur.Status == domain.AuditStatusRunning && cur.JobID != nil && s.jobsEngine != nil {
			_, _ = s.jobsEngine.Cancel(ctx, *cur.JobID)
		}
	}

	cacheKeys, err := s.repo.DeleteAudit(ctx, projectID, auditID)
	if err != nil {
		return err
	}

	if s.cache != nil {
		removeCacheFileBestEffort(s.cache, AuditLinksCacheNamespace, auditID.String())
		for _, key := range cacheKeys {
			if ns, k, ok := strings.Cut(key, "/"); ok && ns != "" && k != "" {
				removeCacheFileBestEffort(s.cache, ns, k)
			}
			removeCacheFileBestEffort(s.cache, "lighthouse", key)
			removeCacheFileBestEffort(s.cache, "audit_lighthouse", key)
		}
	}

	return nil
}

// GetCapabilities reports current live capability modes without requiring server restart.
func (s *Service) GetCapabilities(ctx context.Context, projectID uuid.UUID) (AuditCapabilities, error) {
	if projectID == uuid.Nil {
		return AuditCapabilities{}, fmt.Errorf("%w: projectId is required", domain.ErrValidation)
	}
	if s.projects != nil {
		if _, err := s.projects.Get(ctx, projectID, false); err != nil {
			return AuditCapabilities{}, err
		}
	}

	canRenderJS := false
	extMode := config.ModeStub
	if reg := s.currentRegistry(); reg != nil {
		snap := reg.StatusSnapshot()
		if mode := snap[domain.CapDataJSRenderer]; mode != "" && mode != config.ModeStub {
			canRenderJS = true
		}
		if mode := snap[domain.CapAuditPageAnalyzerExt]; mode != "" {
			extMode = mode
		}
	}

	canStoreCreds := s.credentials != nil && s.credentials.CanStoreCredentials()
	canRunLH := s.lighthouse != nil && s.lighthouse.Available()
	lhProvider := "none"
	if canRunLH {
		if name := strings.TrimSpace(s.lighthouse.ProviderName()); name != "" {
			lhProvider = name
		}
	}

	return AuditCapabilities{
		CanRenderJavaScript:   canRenderJS,
		CanStoreCrawlerAccess: canStoreCreds,
		CanRunLighthouse:      canRunLH,
		LighthouseProvider:    lhProvider,
		ExtAnalyzerMode:       extMode,
	}, nil
}

// ResolveAuditProjectID looks up the owning project UUID for auditID.
func (s *Service) ResolveAuditProjectID(ctx context.Context, auditID uuid.UUID) (uuid.UUID, error) {
	if s.repo == nil {
		return uuid.Nil, errors.New("audit service: repository is required")
	}
	if auditID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%w: auditId is required", domain.ErrValidation)
	}
	return s.repo.ResolveAuditProjectID(ctx, auditID)
}

// GetAudit fetches one site audit run scoped to projectID.
func (s *Service) GetAudit(ctx context.Context, projectID, auditID uuid.UUID) (domain.Audit, error) {
	if s.repo == nil {
		return domain.Audit{}, errors.New("audit service: repository is required")
	}
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return domain.Audit{}, fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}
	return s.repo.GetAudit(ctx, projectID, auditID)
}

// ListAudits lists audits for projectID ordered newest-first.
func (s *Service) ListAudits(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]domain.AuditListItem, int, error) {
	if projectID == uuid.Nil {
		return nil, 0, fmt.Errorf("%w: projectId is required", domain.ErrValidation)
	}
	return s.repo.ListAudits(ctx, projectID, limit, offset)
}

// GetSummary returns aggregated audit overview metrics and issue counts.
func (s *Service) GetSummary(ctx context.Context, projectID, auditID uuid.UUID) (domain.AuditSummary, error) {
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return domain.AuditSummary{}, fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}
	return s.repo.GetSummary(ctx, projectID, auditID)
}

// ListPages queries filtered, sorted, paginated crawled pages for an audit.
func (s *Service) ListPages(ctx context.Context, projectID, auditID uuid.UUID, filter domain.PageFilter) ([]domain.AuditPageRow, int, error) {
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return nil, 0, fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}
	return s.repo.ListPages(ctx, projectID, auditID, filter)
}

// GetPageDetail returns full page metadata, issues, Lighthouse rows, and bounded
// inlinks/outlinks resolved from live audit_page_links, filecache audit_links, or counts_only.
func (s *Service) GetPageDetail(ctx context.Context, projectID, auditID uuid.UUID, pageID string) (domain.AuditPageDetail, error) {
	if projectID == uuid.Nil || auditID == uuid.Nil || strings.TrimSpace(pageID) == "" {
		return domain.AuditPageDetail{}, fmt.Errorf("%w: projectId, auditId, and pageId are required", domain.ErrValidation)
	}

	page, issues, lighthouse, err := s.repo.GetPageByID(ctx, projectID, auditID, pageID)
	if err != nil {
		return domain.AuditPageDetail{}, err
	}

	inlinks, outlinks, hasLive, err := s.repo.QueryLivePageLinks(ctx, auditID, page.ID, page.URL, DefaultMaxLinksPerPage)
	if err != nil {
		return domain.AuditPageDetail{}, err
	}
	if hasLive {
		return domain.AuditPageDetail{
			Page:        page,
			Issues:      issues,
			Lighthouse:  lighthouse,
			Inlinks:     nonNilStrings(inlinks),
			Outlinks:    nonNilStrings(outlinks),
			LinksSource: "live",
		}, nil
	}

	if s.cache != nil {
		var snap domain.AuditLinksSnapshot
		ok, cacheErr := s.cache.Get(AuditLinksCacheNamespace, auditID.String(), AuditLinksCacheSchemaVersion, &snap)
		if cacheErr == nil && ok {
			entry := snap.Pages[page.ID]
			return domain.AuditPageDetail{
				Page:        page,
				Issues:      issues,
				Lighthouse:  lighthouse,
				Inlinks:     nonNilStrings(entry.Inlinks),
				Outlinks:    nonNilStrings(entry.Outlinks),
				LinksSource: "cache",
			}, nil
		}
	}

	return domain.AuditPageDetail{
		Page:        page,
		Issues:      issues,
		Lighthouse:  lighthouse,
		Inlinks:     []string{},
		Outlinks:    []string{},
		LinksSource: "counts_only",
	}, nil
}

// ListIssues queries filtered and severity-ordered audit issues.
func (s *Service) ListIssues(ctx context.Context, projectID, auditID uuid.UUID, filter domain.IssueFilter) ([]domain.AuditIssue, int, error) {
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return nil, 0, fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}
	return s.repo.ListIssues(ctx, projectID, auditID, filter)
}

// GetLighthouse returns Lighthouse results for an audit with optional page/strategy filters.
func (s *Service) GetLighthouse(ctx context.Context, projectID, auditID uuid.UUID, filter domain.LighthouseFilter) ([]domain.AuditLighthouseResult, error) {
	if projectID == uuid.Nil || auditID == uuid.Nil {
		return nil, fmt.Errorf("%w: projectId and auditId are required", domain.ErrValidation)
	}
	return s.repo.GetLighthouse(ctx, projectID, auditID, filter)
}

// GetLighthouseExport returns one Lighthouse result row plus the requested projection of
// its raw report read from filecache: exportMode "full" (default), "issues" (failing
// audits, optionally narrowed by category), or "category" (requires category). When the
// raw report is missing or evicted it returns domain.ErrLighthouseCacheExpired together
// with the non-nil summary row.
func (s *Service) GetLighthouseExport(ctx context.Context, projectID, auditID uuid.UUID, resultID, exportMode, category string) (LighthouseExportResponse, *domain.AuditLighthouseResult, error) {
	if projectID == uuid.Nil || auditID == uuid.Nil || strings.TrimSpace(resultID) == "" {
		return LighthouseExportResponse{}, nil, fmt.Errorf("%w: projectId, auditId, and resultId are required", domain.ErrValidation)
	}
	mode := strings.ToLower(strings.TrimSpace(exportMode))
	if mode == "" {
		mode = "full"
	}
	if mode != "full" && mode != "issues" && mode != "category" {
		return LighthouseExportResponse{}, nil, fmt.Errorf("%w: export must be full, issues, or category", domain.ErrValidation)
	}
	cat := strings.ToLower(strings.TrimSpace(category))
	if cat != "" && !isLighthouseCategory(cat) {
		return LighthouseExportResponse{}, nil, fmt.Errorf("%w: category must be performance, accessibility, best-practices, or seo", domain.ErrValidation)
	}
	if mode == "category" && cat == "" {
		return LighthouseExportResponse{}, nil, fmt.Errorf("%w: category is required for export=category", domain.ErrValidation)
	}

	res, err := s.repo.GetLighthouseResultByID(ctx, projectID, auditID, strings.TrimSpace(resultID))
	if err != nil {
		return LighthouseExportResponse{}, nil, err
	}
	if res.CacheKey == nil || strings.TrimSpace(*res.CacheKey) == "" || s.cache == nil {
		return LighthouseExportResponse{}, &res, fmt.Errorf("%w: no raw report stored for this result", domain.ErrLighthouseCacheExpired)
	}
	var raw json.RawMessage
	hit, err := s.cache.Get(LighthouseCacheNamespace, *res.CacheKey, LighthouseCacheSchemaVersion, &raw)
	if err != nil {
		return LighthouseExportResponse{}, &res, err
	}
	if !hit || len(raw) == 0 {
		return LighthouseExportResponse{}, &res, domain.ErrLighthouseCacheExpired
	}
	resp, err := buildLighthouseExport(res, raw, mode, cat)
	if err != nil {
		return LighthouseExportResponse{}, &res, err
	}
	return resp, &res, nil
}

// ListCrawlerCredentials returns secret-free crawler credential summaries for projectID.
func (s *Service) ListCrawlerCredentials(ctx context.Context, projectID uuid.UUID) ([]domain.CrawlerCredentialSummary, error) {
	if s.credentialService == nil {
		return nil, errCrawlerCredentialsNotConfigured
	}
	return s.credentialService.List(ctx, projectID)
}

// SaveCrawlerCredential validates, encrypts, and stores one cookie crawler credential; a
// non-nil problem reports a 422 expired rejection.
func (s *Service) SaveCrawlerCredential(ctx context.Context, in SaveCrawlerCredentialInput) (domain.CrawlerCredentialSummary, *domain.CrawlerCredentialProblem, error) {
	if s.credentialService == nil {
		return domain.CrawlerCredentialSummary{}, nil, errCrawlerCredentialsNotConfigured
	}
	return s.credentialService.Save(ctx, in)
}

// DeleteCrawlerCredential removes credentialID scoped to projectID.
func (s *Service) DeleteCrawlerCredential(ctx context.Context, projectID, credentialID uuid.UUID) error {
	if s.credentialService == nil {
		return errCrawlerCredentialsNotConfigured
	}
	return s.credentialService.Delete(ctx, projectID, credentialID)
}

var errCrawlerCredentialsNotConfigured = fmt.Errorf("%w: crawler credential storage is not configured", domain.ErrNotConfigured)

func (s *Service) now() time.Time {
	return s.clock()
}

func (s *Service) currentRegistry() *provider.Registry {
	if s.registryProvider == nil {
		return nil
	}
	return s.registryProvider()
}

// resolveCredential resolves the in-memory credential for hostOrURL (bare host or full URL);
// failures are logged by hostname only and the crawl continues without credentials.
func (s *Service) resolveCredential(ctx context.Context, projectID uuid.UUID, hostOrURL string) *domain.ResolvedCrawlerCredential {
	if s.credentials == nil || strings.TrimSpace(hostOrURL) == "" {
		return nil
	}
	cred, err := s.credentials.ResolveForHost(ctx, projectID, hostOrURL)
	if err != nil {
		host := hostnameOfURL(hostOrURL)
		if host == "" {
			host = hostOrURL
		}
		s.logger.Warn("audit: resolve crawler credential failed", "project_id", projectID, "host", host, "err", err)
		return nil
	}
	return cred
}

func (s *Service) resolveProjectMeta(ctx context.Context, projectID uuid.UUID, startURL string) (string, string) {
	dom := hostnameOfURL(startURL)
	locale := ""
	if s.projects == nil {
		return dom, locale
	}
	proj, err := s.projects.Get(ctx, projectID, true)
	if err != nil {
		return dom, locale
	}
	if proj.Domain != nil && strings.TrimSpace(*proj.Domain) != "" {
		dom = strings.TrimSpace(*proj.Domain)
	}
	if proj.DefaultLanguage != "" && proj.DefaultCountry != "" {
		locale = proj.DefaultLanguage + "-" + proj.DefaultCountry
	} else if proj.DefaultLanguage != "" {
		locale = proj.DefaultLanguage
	}
	return dom, locale
}

func removeCacheFileBestEffort(store *filecache.Store, namespace, key string) {
	if store == nil || namespace == "" || key == "" {
		return
	}
	if p := store.PathFor(namespace, key); p != "" {
		_ = os.Remove(p)
	}
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
