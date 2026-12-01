package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

const (
	// LighthouseCacheNamespace is the filecache namespace holding raw Lighthouse reports.
	LighthouseCacheNamespace = "lighthouse"
	// LighthouseCacheSchemaVersion is the filecache envelope schema version for raw reports.
	LighthouseCacheSchemaVersion = 1
	// LighthouseCacheTTL is the retention of raw Lighthouse reports (Spec §4.3).
	LighthouseCacheTTL = 90 * 24 * time.Hour
	// LighthouseURLConcurrency is the number of sampled URLs per wave (mobile + desktop each).
	LighthouseURLConcurrency = 5
	// MaxLighthouseSamplePages caps the template sample (<= 20 strategy runs).
	MaxLighthouseSamplePages = 10

	// DefaultPageSpeedEndpoint is the Google PageSpeed Insights v5 endpoint (overridable).
	DefaultPageSpeedEndpoint = "https://www.googleapis.com/pagespeedonline/v5/runPagespeed"
	// DefaultDataForSEOBaseURL is the direct DataForSEO API origin (overridable).
	DefaultDataForSEOBaseURL = "https://api.dataforseo.com"

	dataForSEOLighthousePath = "/v3/on_page/lighthouse/live/json"

	lighthouseProviderLocalChrome = "local_chrome"
	lighthouseProviderPageSpeed   = "pagespeed"
	lighthouseProviderDataForSEO  = "dataforseo"
	lighthouseProviderNone        = "none"

	lighthouseRemoteTimeout      = 60 * time.Second
	lighthouseLocalTimeout       = 120 * time.Second
	lighthouseMaxReportBytes     = 64 << 20
	lighthouseMaxStderrBytes     = 2 << 10
	lighthouseErrorMaxRunes      = 1000
	lighthouseProviderMsgMaxRune = 300
	lighthouseMaxIssueItems      = 10
)

var (
	lighthouseStrategies = [2]string{"mobile", "desktop"}
	// lighthouseCategories lists the canonical LHR category keys in report order.
	lighthouseCategories      = []string{"performance", "accessibility", "best-practices", "seo"}
	lighthouseChromeLookNames = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}

	// lighthouseSecretParamRE scrubs credential-bearing query parameters such as PSI ?key=.
	lighthouseSecretParamRE = regexp.MustCompile(`(?i)\b(key|api_key|apikey|access_token|token)=[^&\s"'<>]+`)

	// chromeLaunchMarkers identify local Chrome/Lighthouse launch failures (not target errors).
	chromeLaunchMarkers = []string{
		"error while loading shared libraries",
		"cannot open shared object file",
		"unable to connect to chrome",
		"chromenotinstallederror",
		"chrome_path",
		"failed to launch",
		"no usable sandbox",
		"could not find chrome",
	}

	// lighthouseDiagnosticAuditKeys never count as failing issues.
	lighthouseDiagnosticAuditKeys = map[string]struct{}{
		"largest-contentful-paint-element": {},
		"layout-shifts":                    {},
		"diagnostics":                      {},
		"metrics":                          {},
		"network-requests":                 {},
		"network-rtt":                      {},
		"network-server-latency":           {},
		"main-thread-tasks":                {},
		"screenshot-thumbnails":            {},
		"final-screenshot":                 {},
		"script-treemap-data":              {},
		"resource-summary":                 {},
	}

	// lighthouseNonScoringModes never count as failing issues.
	lighthouseNonScoringModes = map[string]struct{}{
		"numeric":       {},
		"notApplicable": {},
		"informative":   {},
		"manual":        {},
		"error":         {},
	}

	lighthouseIssueItemKeys = []string{"url", "source", "nodeLabel", "snippet", "totalBytes", "wastedBytes", "wastedMs", "label", "value"}
)

// --- Sample selection (Spec §4.1) ---

// SelectLighthouseSample deterministically picks the start page plus one representative
// page per URL path template from 2xx "ok" candidates, capped at MaxLighthouseSamplePages.
func SelectLighthouseSample(pages []domain.LighthouseCandidatePage, startURL, strategy string) []domain.LighthouseCandidatePage {
	selected := make([]domain.LighthouseCandidatePage, 0, MaxLighthouseSamplePages)
	if strings.EqualFold(strings.TrimSpace(strategy), string(domain.LighthouseStrategyNone)) {
		return selected
	}

	valid := make([]domain.LighthouseCandidatePage, 0, len(pages))
	for _, p := range pages {
		if p.StatusCode >= 200 && p.StatusCode < 300 && p.FetchClass == domain.FetchClassOK {
			valid = append(valid, p)
		}
	}

	startIdx := -1
	startKey := CanonicalURLKey(startURL)
	for i, p := range valid {
		if CanonicalURLKey(p.URL) == startKey {
			startIdx = i
			break
		}
	}
	if startIdx < 0 {
		startLoose := canonicalURLKeyWithoutTrailingSlash(startURL)
		for i, p := range valid {
			if canonicalURLKeyWithoutTrailingSlash(p.URL) == startLoose {
				startIdx = i
				break
			}
		}
	}

	seenTemplates := make(map[string]struct{}, MaxLighthouseSamplePages)
	if startIdx >= 0 {
		start := valid[startIdx]
		selected = append(selected, start)
		seenTemplates[urlPathTemplate(start.URL)] = struct{}{}
	}
	for i, p := range valid {
		if len(selected) >= MaxLighthouseSamplePages {
			break
		}
		if i == startIdx {
			continue
		}
		tpl := urlPathTemplate(p.URL)
		if _, dup := seenTemplates[tpl]; dup {
			continue
		}
		seenTemplates[tpl] = struct{}{}
		selected = append(selected, p)
	}
	return selected
}

func urlPathTemplate(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return DetectURLTemplate("")
	}
	return DetectURLTemplate(parsed.Path)
}

// canonicalURLKeyWithoutTrailingSlash strips one trailing slash from non-root paths
// of CanonicalURLKey(raw) for the start URL fallback match.
func canonicalURLKeyWithoutTrailingSlash(raw string) string {
	key := CanonicalURLKey(raw)
	parsed, err := url.Parse(key)
	if err != nil {
		return key
	}
	if parsed.Path != "/" && strings.HasSuffix(parsed.Path, "/") {
		parsed.Path = strings.TrimSuffix(parsed.Path, "/")
		parsed.RawPath = ""
	}
	return parsed.String()
}

// --- Runner ---

// LighthouseRunnerOptions configures NewLighthouseRunner; omitted hooks default to
// production implementations (exec.LookPath, the lighthouse CLI, public endpoints);
// inside go test binaries the default LookPath finds nothing. When ConfigProvider is
// non-nil it is consulted on every call; otherwise the static Config value is used.
type LighthouseRunnerOptions struct {
	Repo           domain.AuditRepository
	Cache          *filecache.Store
	NetGuard       *netguard.Client
	Config         config.Config
	ConfigProvider func() config.Config
	AllowLoopback  bool
	LookupHostIPs  func(ctx context.Context, host string) ([]netip.Addr, error)
	LookPath       func(string) (string, error)
	RunLocalCLI    func(ctx context.Context, chromePath, lhPath, targetURL, strategy string) ([]byte, error)
	// PageSpeedEndpoint and DataForSEOBaseURL override the public defaults.
	PageSpeedEndpoint string
	DataForSEOBaseURL string
	// PaidLighthouseFetcher optionally delegates tier-3 DataForSEO Lighthouse fetches
	// through the budget-guarded external gateway. When nil, DefaultLighthouseRunner
	// executes its standalone DataForSEO HTTP path unchanged.
	PaidLighthouseFetcher func(ctx context.Context, projectID uuid.UUID, targetURL, strategy string) ([]byte, error)
	// LoopbackOnly selects the hermetic loopback_only egress mode: when NetGuard is
	// nil the default client admits only loopback targets, and the local_chrome tier
	// is dropped because Chrome's network stack cannot be confined by netguard.
	LoopbackOnly bool
	Clock        func() time.Time
	Logger       *slog.Logger
}

// DefaultLighthouseRunner executes Phase 3 template-sampled Lighthouse runs over the
// local_chrome -> pagespeed -> dataforseo backend chain resolved from configuration.
type DefaultLighthouseRunner struct {
	repo                  domain.AuditRepository
	cache                 *filecache.Store
	netguard              *netguard.Client
	cfgProvider           func() config.Config
	allowLoopback         bool
	lookupHostIPs         func(ctx context.Context, host string) ([]netip.Addr, error)
	lookPath              func(string) (string, error)
	runLocalCLI           func(ctx context.Context, chromePath, lhPath, targetURL, strategy string) ([]byte, error)
	psiEndpoint           string
	dfsBaseURL            string
	paidLighthouseFetcher func(ctx context.Context, projectID uuid.UUID, targetURL, strategy string) ([]byte, error)
	loopbackOnly          bool
	clock                 func() time.Time
	logger                *slog.Logger
}

var _ domain.LighthouseRunner = (*DefaultLighthouseRunner)(nil)

// NewLighthouseRunner constructs a DefaultLighthouseRunner with canonical defaults.
func NewLighthouseRunner(opts LighthouseRunnerOptions) *DefaultLighthouseRunner {
	cfgProvider := opts.ConfigProvider
	if cfgProvider == nil {
		staticCfg := opts.Config
		cfgProvider = func() config.Config { return staticCfg }
	}
	r := &DefaultLighthouseRunner{
		repo:                  opts.Repo,
		cache:                 opts.Cache,
		netguard:              opts.NetGuard,
		cfgProvider:           cfgProvider,
		allowLoopback:         opts.AllowLoopback,
		lookupHostIPs:         opts.LookupHostIPs,
		lookPath:              opts.LookPath,
		runLocalCLI:           opts.RunLocalCLI,
		psiEndpoint:           strings.TrimSpace(opts.PageSpeedEndpoint),
		dfsBaseURL:            strings.TrimRight(strings.TrimSpace(opts.DataForSEOBaseURL), "/"),
		paidLighthouseFetcher: opts.PaidLighthouseFetcher,
		loopbackOnly:          opts.LoopbackOnly,
		clock:                 opts.Clock,
		logger:                opts.Logger,
	}
	if r.netguard == nil && r.loopbackOnly {
		r.netguard = netguard.NewLoopbackOnly(
			netguard.WithTimeout(lighthouseRemoteTimeout+15*time.Second),
			netguard.WithMaxBodyBytes(lighthouseMaxReportBytes),
		)
	}
	if r.netguard == nil {
		r.netguard = netguard.New(
			netguard.WithTimeout(lighthouseRemoteTimeout+15*time.Second),
			netguard.WithMaxBodyBytes(lighthouseMaxReportBytes),
		)
	}
	if r.lookPath == nil {
		r.lookPath = defaultLighthouseLookPath()
	}
	if r.runLocalCLI == nil {
		r.runLocalCLI = runLocalLighthouseCLI
	}
	if r.psiEndpoint == "" {
		r.psiEndpoint = DefaultPageSpeedEndpoint
	}
	if r.dfsBaseURL == "" {
		r.dfsBaseURL = DefaultDataForSEOBaseURL
	}
	if r.clock == nil {
		r.clock = time.Now
	}
	if r.logger == nil {
		r.logger = slog.Default()
	}
	return r
}

type lighthouseTier struct {
	name       string
	chromePath string
	lhPath     string
}

// resolveTiers returns the ordered active backends for cfg.
func (r *DefaultLighthouseRunner) resolveTiers(cfg config.Config) []lighthouseTier {
	tiers := make([]lighthouseTier, 0, 3)
	// Chrome's own network stack is outside netguard, so loopback_only never uses it.
	if !r.loopbackOnly {
		if chrome, lh, ok := r.detectLocalChrome(cfg); ok {
			tiers = append(tiers, lighthouseTier{name: lighthouseProviderLocalChrome, chromePath: chrome, lhPath: lh})
		}
	}
	if cfg.External.PageSpeed.APIKey != "" {
		tiers = append(tiers, lighthouseTier{name: lighthouseProviderPageSpeed})
	}
	if cfg.External.DataForSEO.Login != "" && cfg.External.DataForSEO.Password != "" {
		tiers = append(tiers, lighthouseTier{name: lighthouseProviderDataForSEO})
	}
	return tiers
}

func (r *DefaultLighthouseRunner) detectLocalChrome(cfg config.Config) (string, string, bool) {
	var chrome string
	if configured := strings.TrimSpace(cfg.Crawler.LighthouseChromePath); configured != "" {
		p, err := r.lookPath(configured)
		if err != nil {
			return "", "", false
		}
		chrome = p
	} else {
		for _, name := range lighthouseChromeLookNames {
			if p, err := r.lookPath(name); err == nil && p != "" {
				chrome = p
				break
			}
		}
	}
	if chrome == "" {
		return "", "", false
	}
	lh, err := r.lookPath("lighthouse")
	if err != nil || lh == "" {
		return "", "", false
	}
	return chrome, lh, true
}

// ProviderName reports the highest-priority backend available under current configuration.
func (r *DefaultLighthouseRunner) ProviderName() string {
	if r == nil {
		return lighthouseProviderNone
	}
	tiers := r.resolveTiers(r.cfgProvider())
	if len(tiers) == 0 {
		return lighthouseProviderNone
	}
	return tiers[0].name
}

// Available reports whether any backend is usable under current configuration.
func (r *DefaultLighthouseRunner) Available() bool {
	return r != nil && len(r.resolveTiers(r.cfgProvider())) > 0
}

// RunPhase samples URL templates and executes mobile + desktop runs in waves of
// LighthouseURLConcurrency URLs, fencing each run as a max_retries = 0 job step.
func (r *DefaultLighthouseRunner) RunPhase(ctx context.Context, in domain.LighthousePhaseInput) error {
	if r == nil || r.repo == nil {
		return errors.New("lighthouse runner: repository is required")
	}
	if strings.EqualFold(in.Config.LighthouseStrategy, string(domain.LighthouseStrategyNone)) {
		return nil
	}
	cfg := r.cfgProvider()
	tiers := r.resolveTiers(cfg)
	if len(tiers) == 0 {
		r.logger.Info("audit: lighthouse skipped; no backend available", "audit_id", in.AuditID)
		return nil
	}

	candidates, err := r.repo.ListLighthouseCandidates(ctx, in.AuditID)
	if err != nil {
		return err
	}
	sample := SelectLighthouseSample(candidates, in.StartURL, in.Config.LighthouseStrategy)

	prior, err := r.repo.GetAudit(ctx, in.ProjectID, in.AuditID)
	if err != nil {
		return err
	}

	run := &lighthousePhaseRun{
		r:           r,
		in:          in,
		cfg:         cfg,
		tiers:       tiers,
		secrets:     lighthouseSecrets(cfg),
		total:       len(sample) * len(lighthouseStrategies),
		priorDone:   prior.LighthouseCompleted,
		priorFailed: prior.LighthouseFailed,
		recorder:    in.StepRecorder,
	}
	if run.recorder == nil {
		run.recorder = func(stepCtx context.Context, _ string, _ bool, fn func(context.Context) (json.RawMessage, error)) (json.RawMessage, bool, error) {
			out, fnErr := fn(stepCtx)
			return out, false, fnErr
		}
	}

	// Resumed phases keep the counters a previous attempt recorded (never zeroed).
	if err := run.publishProgress(ctx, min(run.priorDone, run.total), min(run.priorFailed, run.total)); err != nil {
		return err
	}

	for start := 0; start < len(sample); start += LighthouseURLConcurrency {
		wave := sample[start:min(start+LighthouseURLConcurrency, len(sample))]
		paid := run.tiers[run.currentTier()].name == lighthouseProviderDataForSEO
		var wg sync.WaitGroup
		for _, page := range wave {
			for _, strategy := range lighthouseStrategies {
				wg.Add(1)
				go func(page domain.LighthouseCandidatePage, strategy string) {
					defer wg.Done()
					if runErr := run.runOne(ctx, page, strategy, paid); runErr != nil {
						run.setFatal(runErr)
					}
				}(page, strategy)
			}
		}
		wg.Wait()
		if fatal := run.fatalErr(); fatal != nil {
			return fatal
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	run.mu.Lock()
	done, failed := run.done, run.failed
	run.mu.Unlock()
	return run.publishProgress(ctx, done, failed)
}

type lighthousePhaseRun struct {
	r        *DefaultLighthouseRunner
	in       domain.LighthousePhaseInput
	cfg      config.Config
	tiers    []lighthouseTier
	secrets  []string
	recorder domain.LighthouseStepRecorder

	total       int
	priorDone   int
	priorFailed int

	mu     sync.Mutex
	floor  int // index of the active tier; only ever increases (runtime demotion)
	done   int
	failed int
	fatal  error
}

type lighthouseStepReceipt struct {
	Completed bool `json:"completed"`
	Failed    bool `json:"failed"`
}

func (p *lighthousePhaseRun) currentTier() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.floor
}

// demote moves the active tier past idx once; it reports whether this call demoted.
func (p *lighthousePhaseRun) demote(idx int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.floor != idx || idx+1 >= len(p.tiers) {
		return false
	}
	p.floor = idx + 1
	return true
}

func (p *lighthousePhaseRun) setFatal(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fatal == nil {
		p.fatal = err
	}
}

func (p *lighthousePhaseRun) fatalErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fatal
}

// publishProgress persists and emits counters; calls are serialized by the caller or mu.
func (p *lighthousePhaseRun) publishProgress(ctx context.Context, done, failed int) error {
	if err := p.r.repo.UpdateLighthouseProgress(ctx, p.in.AuditID, p.total, done, failed); err != nil {
		return err
	}
	if p.in.OnProgress != nil {
		p.in.OnProgress(p.total, done, failed)
	}
	return nil
}

// recordOutcome tallies one run; emitted counters never drop below a prior attempt's.
func (p *lighthousePhaseRun) recordOutcome(ctx context.Context, completed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if completed {
		p.done++
	} else {
		p.failed++
	}
	done := min(max(p.done, p.priorDone), p.total)
	failed := min(max(p.failed, p.priorFailed), p.total-done)
	if err := p.publishProgress(ctx, done, failed); err != nil {
		p.r.logger.Warn("audit: lighthouse progress update failed", "audit_id", p.in.AuditID, "err", err)
	}
}

func (p *lighthousePhaseRun) runOne(ctx context.Context, page domain.LighthouseCandidatePage, strategy string, paid bool) error {
	stepKey := fmt.Sprintf("phase3:lh:%s:%s", page.ID, strategy)
	out, _, err := p.recorder(ctx, stepKey, paid, func(stepCtx context.Context) (json.RawMessage, error) {
		completed, execErr := p.execute(stepCtx, page, strategy)
		if execErr != nil {
			return nil, execErr
		}
		raw, mErr := json.Marshal(lighthouseStepReceipt{Completed: completed, Failed: !completed})
		return json.RawMessage(raw), mErr
	})
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, domain.ErrStepRetriesExhausted) || errors.Is(err, domain.ErrPaidStepUncertain)) {
			// A worker may have died after persisting a successful row but before the step
			// committed; keep that row and count it instead of overwriting it with an error.
			existing, gErr := p.r.repo.GetLighthouseResultByID(ctx, p.in.ProjectID, p.in.AuditID,
				domain.DeterministicAuditRowID(p.in.AuditID.String(), page.ID, strategy))
			switch {
			case gErr == nil && existing.ErrorMessage == nil && existing.CacheKey != nil:
				p.r.logger.Info("audit: lighthouse step interrupted after its result was stored; keeping the stored result",
					"audit_id", p.in.AuditID, "page_id", page.ID, "strategy", strategy)
				p.recordOutcome(ctx, true)
				return nil
			case gErr != nil && !errors.Is(gErr, domain.ErrNotFound):
				return gErr
			}
			msg := "lighthouse run interrupted: a previous worker stopped while this max_retries=0 step was in flight; it is not re-run to avoid duplicate provider calls"
			if lighthouseStepPreviouslyFailed(err) {
				msg = "lighthouse run not retried: a previous attempt of this max_retries=0 step failed; it is not re-run to avoid duplicate provider calls"
			}
			if uErr := p.r.repo.UpsertLighthouseResult(ctx, domain.AuditLighthouseResult{
				AuditID:      p.in.AuditID,
				PageID:       page.ID,
				Strategy:     strategy,
				ErrorMessage: &msg,
			}); uErr != nil {
				return uErr
			}
			p.r.logger.Warn("audit: lighthouse step interrupted; recording isolated failure",
				"audit_id", p.in.AuditID, "page_id", page.ID, "strategy", strategy)
			p.recordOutcome(ctx, false)
			return nil
		}
		return err
	}
	var receipt lighthouseStepReceipt
	if err := json.Unmarshal(out, &receipt); err != nil {
		return fmt.Errorf("lighthouse runner: decode step receipt %q: %w", stepKey, err)
	}
	p.recordOutcome(ctx, receipt.Completed)
	return nil
}

// lighthouseStepPreviouslyFailed reports whether a fenced step error came from a step row
// already in the 'failed' state (jobs.Execution words that case "failed with attempts="),
// as opposed to one left 'running' by a worker that stopped mid-step.
func lighthouseStepPreviouslyFailed(err error) bool {
	return errors.Is(err, domain.ErrStepRetriesExhausted) && strings.Contains(err.Error(), " failed with attempts=")
}

// execute runs one (page, strategy) through the tier chain and persists the summary row.
// Target failures are durably recorded (completed=false, nil error); only cancellation
// and persistence errors are returned.
func (p *lighthousePhaseRun) execute(ctx context.Context, page domain.LighthouseCandidatePage, strategy string) (bool, error) {
	startedAt := p.r.clock()
	raw, provider, runErr := p.runWithFallback(ctx, page.URL, strategy)
	if err := ctx.Err(); err != nil {
		return false, err
	}

	res := domain.AuditLighthouseResult{AuditID: p.in.AuditID, PageID: page.ID, Strategy: strategy}
	if runErr == nil {
		report, parseErr := parseLighthouseReport(raw)
		if parseErr == nil {
			parseErr = report.validate()
		}
		if parseErr != nil {
			runErr = fmt.Errorf("%s: %w", provider, parseErr)
		} else {
			report.applySummary(&res)
			p.storeRawReport(raw, page.ID, strategy, &res)
		}
	}

	if runErr != nil {
		msg := scrubLighthouseSecrets(runErr.Error(), p.secrets)
		res = domain.AuditLighthouseResult{AuditID: p.in.AuditID, PageID: page.ID, Strategy: strategy, ErrorMessage: &msg}
		p.r.logger.Warn("audit: lighthouse run failed",
			"audit_id", p.in.AuditID, "page_id", page.ID, "strategy", strategy, "provider", provider, "error", msg)
	} else {
		p.r.logger.Debug("audit: lighthouse run completed",
			"audit_id", p.in.AuditID, "page_id", page.ID, "strategy", strategy, "provider", provider,
			"duration_ms", p.r.clock().Sub(startedAt).Milliseconds())
	}
	if err := p.r.repo.UpsertLighthouseResult(ctx, res); err != nil {
		return false, err
	}
	return runErr == nil, nil
}

func (p *lighthousePhaseRun) storeRawReport(raw []byte, pageID, strategy string, res *domain.AuditLighthouseResult) {
	if p.r.cache == nil {
		return
	}
	sanitized := domain.SanitizeNULBytes(raw)
	cacheKey := fmt.Sprintf("site-audit/%s/%s/%s-%s.json", p.in.ProjectID, p.in.AuditID, pageID, strategy)
	if err := p.r.cache.Set(LighthouseCacheNamespace, cacheKey, LighthouseCacheSchemaVersion, LighthouseCacheTTL, json.RawMessage(sanitized)); err != nil {
		p.r.logger.Warn("audit: lighthouse report cache write failed", "audit_id", p.in.AuditID, "page_id", pageID, "strategy", strategy, "err", err)
		return
	}
	size := len(sanitized)
	res.CacheKey = &cacheKey
	res.PayloadSizeBytes = &size
}

// runWithFallback executes the active tier, demoting at most once per tier on a
// backend-unavailable error (Chrome launch failure, PSI 429/403) when a fallback exists.
func (p *lighthousePhaseRun) runWithFallback(ctx context.Context, targetURL, strategy string) ([]byte, string, error) {
	for {
		idx := p.currentTier()
		tier := p.tiers[idx]
		raw, err := p.runTier(ctx, tier, targetURL, strategy)
		if err == nil {
			return raw, tier.name, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, tier.name, ctxErr
		}
		if idx+1 < len(p.tiers) && isLighthouseBackendUnavailable(tier.name, err) {
			if p.demote(idx) {
				p.r.logger.Warn("audit: lighthouse provider unavailable; falling back",
					"audit_id", p.in.AuditID, "from", tier.name, "to", p.tiers[idx+1].name,
					"error", scrubLighthouseSecrets(err.Error(), p.secrets))
			}
			continue
		}
		return nil, tier.name, fmt.Errorf("%s: %w", tier.name, err)
	}
}

func (p *lighthousePhaseRun) runTier(ctx context.Context, tier lighthouseTier, targetURL, strategy string) ([]byte, error) {
	switch tier.name {
	case lighthouseProviderLocalChrome:
		normalized, err := NormalizeAndValidateStartURL(ctx, targetURL, p.r.allowLoopback, p.r.lookupHostIPs)
		if err != nil {
			return nil, err
		}
		runCtx, cancel := context.WithTimeout(ctx, lighthouseLocalTimeout)
		defer cancel()
		return p.r.runLocalCLI(runCtx, tier.chromePath, tier.lhPath, normalized, strategy)
	case lighthouseProviderPageSpeed:
		return p.runPageSpeed(ctx, targetURL, strategy)
	case lighthouseProviderDataForSEO:
		return p.runDataForSEO(ctx, targetURL, strategy)
	default:
		return nil, fmt.Errorf("unknown lighthouse provider %q", tier.name)
	}
}

// lighthouseHTTPError is a non-2xx provider response.
type lighthouseHTTPError struct {
	Status  int
	Message string
}

func (e *lighthouseHTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func (p *lighthousePhaseRun) runPageSpeed(ctx context.Context, targetURL, strategy string) ([]byte, error) {
	endpoint, err := url.Parse(p.r.psiEndpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid pagespeed endpoint: %w", err)
	}
	q := endpoint.Query()
	q.Set("url", targetURL)
	q.Set("strategy", strings.ToUpper(strategy))
	q.Del("category")
	for _, c := range []string{"PERFORMANCE", "ACCESSIBILITY", "BEST_PRACTICES", "SEO"} {
		q.Add("category", c)
	}
	q.Set("key", p.cfg.External.PageSpeed.APIKey)
	endpoint.RawQuery = q.Encode()

	runCtx, cancel := context.WithTimeout(ctx, lighthouseRemoteTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(runCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("build pagespeed request failed")
	}
	req.Header.Set("Accept", "application/json")
	resp, body, err := p.r.netguard.DoLimited(req)
	if err != nil {
		return nil, redactURLError(err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &lighthouseHTTPError{Status: resp.StatusCode, Message: providerErrorMessage(body)}
	}
	var envelope struct {
		LighthouseResult json.RawMessage `json:"lighthouseResult"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode pagespeed response: %w", err)
	}
	if len(envelope.LighthouseResult) == 0 || bytes.Equal(bytes.TrimSpace(envelope.LighthouseResult), []byte("null")) {
		return nil, errors.New("pagespeed response missing lighthouseResult")
	}
	return envelope.LighthouseResult, nil
}

func (p *lighthousePhaseRun) runDataForSEO(ctx context.Context, targetURL, strategy string) ([]byte, error) {
	if p.r.paidLighthouseFetcher != nil {
		return p.r.paidLighthouseFetcher(ctx, p.in.ProjectID, targetURL, strategy)
	}
	ext := p.cfg.External
	endpoint := p.r.dfsBaseURL + dataForSEOLighthousePath
	payload, err := json.Marshal([]map[string]any{{
		"url":        targetURL,
		"for_mobile": strategy == "mobile",
		"categories": []string{"performance", "accessibility", "best_practices", "seo"},
	}})
	if err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithTimeout(ctx, lighthouseRemoteTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(runCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("build dataforseo request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(ext.DataForSEO.Login, ext.DataForSEO.Password)
	resp, body, err := p.r.netguard.DoLimited(req)
	if err != nil {
		return nil, redactURLError(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &lighthouseHTTPError{Status: resp.StatusCode, Message: providerErrorMessage(body)}
	}
	var envelope struct {
		StatusCode    int    `json:"status_code"`
		StatusMessage string `json:"status_message"`
		Tasks         []struct {
			StatusCode    int               `json:"status_code"`
			StatusMessage string            `json:"status_message"`
			Result        []json.RawMessage `json:"result"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode dataforseo response: %w", err)
	}
	if envelope.StatusCode != 20000 {
		return nil, fmt.Errorf("dataforseo status %d: %s", envelope.StatusCode, truncateRunes(envelope.StatusMessage, lighthouseProviderMsgMaxRune))
	}
	if len(envelope.Tasks) == 0 {
		return nil, errors.New("dataforseo response missing task")
	}
	task := envelope.Tasks[0]
	if task.StatusCode != 20000 {
		return nil, fmt.Errorf("dataforseo task status %d: %s", task.StatusCode, truncateRunes(task.StatusMessage, lighthouseProviderMsgMaxRune))
	}
	if len(task.Result) == 0 || bytes.Equal(bytes.TrimSpace(task.Result[0]), []byte("null")) {
		return nil, errors.New("dataforseo response missing result")
	}
	return task.Result[0], nil
}

// redactURLError rebuilds a *url.Error with its query string credentials scrubbed.
func redactURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	return &url.Error{Op: ue.Op, URL: lighthouseSecretParamRE.ReplaceAllString(ue.URL, "${1}=[REDACTED]"), Err: ue.Err}
}

func providerErrorMessage(body []byte) string {
	var parsed struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		StatusMessage string `json:"status_message"`
		Detail        any    `json:"detail"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	msg := parsed.StatusMessage
	if parsed.Error != nil && parsed.Error.Message != "" {
		msg = parsed.Error.Message
	} else if s, ok := parsed.Detail.(string); ok && msg == "" {
		msg = s
	}
	return truncateRunes(strings.TrimSpace(msg), lighthouseProviderMsgMaxRune)
}

func isLighthouseBackendUnavailable(provider string, err error) bool {
	switch provider {
	case lighthouseProviderLocalChrome:
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return true
		}
		lower := strings.ToLower(err.Error())
		for _, marker := range chromeLaunchMarkers {
			if strings.Contains(lower, marker) {
				return true
			}
		}
		return false
	case lighthouseProviderPageSpeed:
		var httpErr *lighthouseHTTPError
		return errors.As(err, &httpErr) && (httpErr.Status == http.StatusTooManyRequests || httpErr.Status == http.StatusForbidden)
	default:
		return false
	}
}

func lighthouseSecrets(cfg config.Config) []string {
	out := make([]string, 0, 3)
	for _, v := range []string{
		cfg.External.PageSpeed.APIKey,
		cfg.External.DataForSEO.Password,
		cfg.External.DataForSEO.Login,
	} {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// scrubLighthouseSecrets redacts credential query parameters and every configured
// secret (raw, query-escaped, path-escaped) from msg, strips NUL, and bounds length.
func scrubLighthouseSecrets(msg string, secrets []string) string {
	out := lighthouseSecretParamRE.ReplaceAllString(msg, "${1}=[REDACTED]")
	for _, secret := range secrets {
		for _, variant := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret)} {
			if variant != "" {
				out = strings.ReplaceAll(out, variant, "[REDACTED]")
			}
		}
	}
	return truncateRunes(domain.SanitizeNUL(out), lighthouseErrorMaxRunes)
}

// --- Local Lighthouse CLI ---

// defaultLighthouseLookPath returns exec.LookPath in production. Inside go test
// binaries it reports every binary missing (exec.ErrNotFound) so a test can never
// select the local tier and launch Chrome by accident; tests that exercise the
// local tier inject LighthouseRunnerOptions.LookPath.
func defaultLighthouseLookPath() func(string) (string, error) {
	if testing.Testing() {
		return func(string) (string, error) { return "", exec.ErrNotFound }
	}
	return exec.LookPath
}

// lighthouseCLIWaitDelay bounds how long Wait blocks after the interrupt is sent
// before the lighthouse process is force-killed and its pipes are closed.
const lighthouseCLIWaitDelay = 10 * time.Second

// runLocalLighthouseCLI runs the headless lighthouse CLI against Chrome at chromePath.
func runLocalLighthouseCLI(ctx context.Context, chromePath, lhPath, targetURL, strategy string) ([]byte, error) {
	args := []string{
		targetURL,
		"--output=json",
		"--output-path=stdout",
		"--quiet",
		"--chrome-flags=--headless=new --no-sandbox --disable-gpu",
		"--only-categories=performance,accessibility,best-practices,seo",
	}
	if strategy == "desktop" {
		args = append(args, "--preset=desktop")
	} else {
		args = append(args, "--form-factor=mobile")
	}
	cmd := exec.CommandContext(ctx, lhPath, args...)
	// chrome-launcher starts Chrome detached and only tears it down on SIGINT, so a
	// cancel/timeout must interrupt the node process instead of SIGKILLing it (which
	// would orphan headless Chrome). WaitDelay force-kills after the grace period.
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" {
			return cmd.Process.Kill()
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = lighthouseCLIWaitDelay
	cmd.Env = lighthouseChildEnv(chromePath)
	stdout := &cappedBuffer{max: lighthouseMaxReportBytes}
	stderr := &cappedBuffer{max: lighthouseMaxStderrBytes, truncate: true}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("lighthouse CLI failed: %w: %s", err, strings.TrimSpace(stderr.buf.String()))
	}
	return stdout.buf.Bytes(), nil
}

// lighthouseChildEnv passes only the variables Chrome needs (never vendor secrets).
func lighthouseChildEnv(chromePath string) []string {
	env := []string{"CHROME_PATH=" + chromePath}
	for _, k := range []string{"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LANG", "USERPROFILE", "SYSTEMROOT", "LOCALAPPDATA", "APPDATA", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

var errLighthouseOutputTooLarge = errors.New("lighthouse output exceeds size limit")

type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	truncate bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if len(p) <= room {
		return c.buf.Write(p)
	}
	if !c.truncate {
		return 0, errLighthouseOutputTooLarge
	}
	if room > 0 {
		c.buf.Write(p[:room])
	}
	return len(p), nil
}

// --- Lighthouse report parsing ---

type lighthouseCategory struct {
	Score     *float64 `json:"score"`
	AuditRefs []struct {
		ID string `json:"id"`
	} `json:"auditRefs"`
}

type lighthouseAudit struct {
	Title            string   `json:"title"`
	Description      string   `json:"description"`
	Score            *float64 `json:"score"`
	ScoreDisplayMode *string  `json:"scoreDisplayMode"`
	DisplayValue     *string  `json:"displayValue"`
	NumericValue     *float64 `json:"numericValue"`
	Details          *struct {
		OverallSavingsMs    *float64        `json:"overallSavingsMs"`
		OverallSavingsBytes *float64        `json:"overallSavingsBytes"`
		Items               json.RawMessage `json:"items"`
	} `json:"details"`
}

type lighthouseReport struct {
	categories map[string]lighthouseCategory
	rawAudits  map[string]json.RawMessage
	audits     map[string]lighthouseAudit
	runtimeErr *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
}

// parseLighthouseReport decodes an LHR leniently: malformed individual audits are skipped.
func parseLighthouseReport(raw []byte) (lighthouseReport, error) {
	var doc struct {
		Categories   map[string]json.RawMessage `json:"categories"`
		Audits       map[string]json.RawMessage `json:"audits"`
		RuntimeError *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"runtimeError"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return lighthouseReport{}, fmt.Errorf("invalid lighthouse report JSON: %w", err)
	}
	rep := lighthouseReport{
		categories: make(map[string]lighthouseCategory, len(doc.Categories)),
		rawAudits:  doc.Audits,
		audits:     make(map[string]lighthouseAudit, len(doc.Audits)),
		runtimeErr: doc.RuntimeError,
	}
	for k, v := range doc.Categories {
		var c lighthouseCategory
		if json.Unmarshal(v, &c) == nil {
			rep.categories[k] = c
		}
	}
	for k, v := range doc.Audits {
		var a lighthouseAudit
		if json.Unmarshal(v, &a) == nil {
			rep.audits[k] = a
		}
	}
	return rep, nil
}

func (rep lighthouseReport) validate() error {
	if rep.runtimeErr != nil && rep.runtimeErr.Code != "" && rep.runtimeErr.Code != "NO_ERROR" {
		return fmt.Errorf("lighthouse runtime error %s: %s", rep.runtimeErr.Code, truncateRunes(rep.runtimeErr.Message, lighthouseProviderMsgMaxRune))
	}
	for _, c := range lighthouseCategories {
		if rep.categoryScore(c) != nil {
			return nil
		}
	}
	return errors.New("lighthouse report has no category scores")
}

func (rep lighthouseReport) categoryScore(category string) *int {
	c, ok := rep.categories[category]
	if !ok {
		return nil
	}
	return lighthouseScorePercent(c.Score)
}

func (rep lighthouseReport) numericValue(auditKey string) *float64 {
	a, ok := rep.audits[auditKey]
	if !ok || a.NumericValue == nil || math.IsNaN(*a.NumericValue) || math.IsInf(*a.NumericValue, 0) {
		return nil
	}
	v := *a.NumericValue
	return &v
}

func (rep lighthouseReport) applySummary(res *domain.AuditLighthouseResult) {
	res.PerformanceScore = rep.categoryScore("performance")
	res.AccessibilityScore = rep.categoryScore("accessibility")
	res.BestPracticesScore = rep.categoryScore("best-practices")
	res.SEOScore = rep.categoryScore("seo")
	res.LCPMs = rep.numericValue("largest-contentful-paint")
	res.CLS = rep.numericValue("cumulative-layout-shift")
	res.TTFBMs = rep.numericValue("server-response-time")
	for _, key := range []string{"interaction-to-next-paint", "experimental-interaction-to-next-paint", "max-potential-fid"} {
		if _, present := rep.rawAudits[key]; present {
			res.INPMs = rep.numericValue(key)
			break
		}
	}
}

func lighthouseScorePercent(score *float64) *int {
	if score == nil || math.IsNaN(*score) || math.IsInf(*score, 0) {
		return nil
	}
	v := int(math.Round(*score * 100))
	v = min(max(v, 0), 100)
	return &v
}

// --- Export ---

// LighthouseExportIssue is one failing Lighthouse audit (raw score < 0.9).
type LighthouseExportIssue struct {
	Category         string               `json:"category"`
	AuditKey         string               `json:"auditKey"`
	Title            string               `json:"title"`
	Description      string               `json:"description"`
	Score            *int                 `json:"score"`
	ScoreDisplayMode *string              `json:"scoreDisplayMode"`
	DisplayValue     *string              `json:"displayValue"`
	ImpactMs         *float64             `json:"impactMs"`
	ImpactBytes      *float64             `json:"impactBytes"`
	Severity         domain.IssueSeverity `json:"severity"`
	Items            []string             `json:"items"`
}

// LighthouseExportResponse is the summary row plus the requested raw-report projection.
type LighthouseExportResponse struct {
	Result        domain.AuditLighthouseResult `json:"result"`
	Export        string                       `json:"export"`
	Category      string                       `json:"category,omitempty"`
	CategoryScore *int                         `json:"categoryScore,omitempty"`
	Report        json.RawMessage              `json:"report,omitempty"`
	Audits        map[string]json.RawMessage   `json:"audits,omitempty"`
	Issues        []LighthouseExportIssue      `json:"issues,omitempty"`
}

func isLighthouseCategory(c string) bool {
	for _, known := range lighthouseCategories {
		if c == known {
			return true
		}
	}
	return false
}

// buildLighthouseExport projects raw for mode ("full" | "issues" | "category").
func buildLighthouseExport(res domain.AuditLighthouseResult, raw json.RawMessage, mode, category string) (LighthouseExportResponse, error) {
	resp := LighthouseExportResponse{Result: res, Export: mode, Category: category}
	if mode == "full" {
		resp.Category = ""
		resp.Report = raw
		return resp, nil
	}
	rep, err := parseLighthouseReport(raw)
	if err != nil {
		return LighthouseExportResponse{}, err
	}
	resp.Issues = rep.issues(category)
	if mode == "category" {
		resp.CategoryScore = rep.categoryScore(category)
		resp.Audits = map[string]json.RawMessage{}
		for _, ref := range rep.categories[category].AuditRefs {
			if a, ok := rep.rawAudits[ref.ID]; ok {
				resp.Audits[ref.ID] = a
			}
		}
	}
	return resp, nil
}

// issues lists failing audits (raw score < 0.9) for category ("" = all), sorted by
// impact descending then score ascending.
func (rep lighthouseReport) issues(category string) []LighthouseExportIssue {
	out := make([]LighthouseExportIssue, 0)
	for _, cat := range lighthouseCategories {
		if category != "" && cat != category {
			continue
		}
		for _, ref := range rep.categories[cat].AuditRefs {
			a, ok := rep.audits[ref.ID]
			if !ok || a.Score == nil || *a.Score >= 0.9 {
				continue
			}
			if _, diag := lighthouseDiagnosticAuditKeys[ref.ID]; diag {
				continue
			}
			if a.ScoreDisplayMode != nil {
				if _, nonScoring := lighthouseNonScoringModes[*a.ScoreDisplayMode]; nonScoring {
					continue
				}
			}
			issue := LighthouseExportIssue{
				Category:         cat,
				AuditKey:         ref.ID,
				Title:            a.Title,
				Description:      a.Description,
				Score:            lighthouseScorePercent(a.Score),
				ScoreDisplayMode: a.ScoreDisplayMode,
				DisplayValue:     a.DisplayValue,
				Items:            []string{},
			}
			if issue.Title == "" {
				issue.Title = ref.ID
			}
			if a.Details != nil {
				issue.ImpactMs = a.Details.OverallSavingsMs
				issue.ImpactBytes = a.Details.OverallSavingsBytes
				issue.Items = compactLighthouseItems(a.Details.Items)
			}
			issue.Severity = lighthouseIssueSeverity(issue.Score, issue.ImpactMs, issue.ImpactBytes)
			out = append(out, issue)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ii, ij := lighthouseIssueImpact(out[i]), lighthouseIssueImpact(out[j])
		if ii != ij {
			return ii > ij
		}
		return derefScore(out[i].Score) < derefScore(out[j].Score)
	})
	return out
}

func lighthouseIssueImpact(iss LighthouseExportIssue) float64 {
	var ms, b float64
	if iss.ImpactMs != nil {
		ms = *iss.ImpactMs
	}
	if iss.ImpactBytes != nil {
		b = *iss.ImpactBytes
	}
	return ms*1000 + b
}

func derefScore(s *int) int {
	if s == nil {
		return 100
	}
	return *s
}

func lighthouseIssueSeverity(score *int, impactMs, impactBytes *float64) domain.IssueSeverity {
	var ms, b float64
	if impactMs != nil {
		ms = *impactMs
	}
	if impactBytes != nil {
		b = *impactBytes
	}
	switch {
	case ms >= 300 || b >= 150_000:
		return domain.IssueSeverityCritical
	case score != nil && *score < 50:
		return domain.IssueSeverityCritical
	case ms >= 100 || b >= 50_000:
		return domain.IssueSeverityWarning
	case score != nil && *score < 90:
		return domain.IssueSeverityWarning
	default:
		return domain.IssueSeverityInfo
	}
}

// compactLighthouseItems keeps up to 10 detail items (a list, or a single insight object)
// as compact JSON strings with the preferred keys in a fixed order.
func compactLighthouseItems(raw json.RawMessage) []string {
	items := []string{}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return items
	}
	var list []json.RawMessage
	if trimmed[0] == '{' {
		list = []json.RawMessage{trimmed}
	} else if err := json.Unmarshal(trimmed, &list); err != nil {
		return items
	}
	for _, entry := range list {
		if len(items) >= lighthouseMaxIssueItems {
			break
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(entry, &obj); err != nil || obj == nil {
			continue
		}
		keys := make([]string, 0, len(lighthouseIssueItemKeys))
		for _, k := range lighthouseIssueItemKeys {
			if v, ok := obj[k]; ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			keys = keys[:min(len(keys), 6)]
		}
		var b bytes.Buffer
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			name, _ := json.Marshal(k)
			b.Write(name)
			b.WriteByte(':')
			if err := json.Compact(&b, obj[k]); err != nil {
				b.WriteString("null")
			}
		}
		b.WriteByte('}')
		items = append(items, b.String())
	}
	return items
}
