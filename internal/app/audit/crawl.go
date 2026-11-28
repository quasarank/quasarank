package audit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	// ChunkTargetPages is the max frontier URLs leased per crawl chunk.
	ChunkTargetPages = 200
	// DefaultChunkSoftDeadline stops launching new fetches inside one chunk.
	DefaultChunkSoftDeadline = 90 * time.Second
	// PerRequestTimeout bounds a single outbound HTTP GET during Phase 2 crawl.
	PerRequestTimeout = 15 * time.Second
	// FirstPersistBatchSize is the initial probe sub-batch size to sample HTML byte weight.
	FirstPersistBatchSize = 5
	// PersistBatchSize is the standard sub-batch size persisted to PostgreSQL.
	PersistBatchSize = 25
	// MaxQueuedPersistBatches caps pending persist sub-batches for DB backpressure.
	MaxQueuedPersistBatches = 2
	// MaxStoredLinksPerPage caps deduplicated internal outlinks stored per page row.
	MaxStoredLinksPerPage = 500
	// MaxDiscoveredPerBatch caps newly discovered frontier URLs queued per persisted batch.
	MaxDiscoveredPerBatch = 20_000
	// MaxProgressTitleChars caps page title length in audit.progress recentPages payloads.
	MaxProgressTitleChars = 300
	// MaxRecentProgressPages bounds the rolling recentPages tail in audit.progress SSE payloads.
	MaxRecentProgressPages = 20
	// ProgressPublishMinInterval throttles non-transition audit.progress SSE publishes.
	ProgressPublishMinInterval = 250 * time.Millisecond
	// RenderedCrawlTimeLimit caps rendered JS crawls before stopping cleanly (22h).
	RenderedCrawlTimeLimit = time.Duration(domain.RenderedCrawlTimeLimitHours) * time.Hour
	// AuditSnippetCacheTTL bounds temporary HTML snippets cached for Phase 4 ext analyzer.
	AuditSnippetCacheTTL = 24 * time.Hour

	nonHTMLChallengeSnippetCap = 4096
)

var (
	errThrottleCheckpointFailed = errors.New("audit: failed to persist crawl throttle state")
	errAuditCancelled           = errors.New("audit: cancelled")
)

type auditProgressEmitter struct {
	broker    jobs.EventPublisher
	clock     func() time.Time
	auditID   uuid.UUID
	projectID uuid.UUID
	jobID     *uuid.UUID

	mu                    sync.Mutex
	lastNonTransitionEmit time.Time
	recentPages           []AuditRecentPage
}

func newAuditProgressEmitter(
	broker jobs.EventPublisher,
	clock func() time.Time,
	auditID, projectID uuid.UUID,
	jobID *uuid.UUID,
) *auditProgressEmitter {
	if clock == nil {
		clock = time.Now
	}
	return &auditProgressEmitter{
		broker:      broker,
		clock:       clock,
		auditID:     auditID,
		projectID:   projectID,
		jobID:       jobID,
		recentPages: make([]AuditRecentPage, 0, MaxRecentProgressPages),
	}
}

func (e *auditProgressEmitter) emit(
	force bool,
	status domain.AuditStatus,
	phase domain.AuditPhase,
	pagesCrawled, pagesTotal int,
	lhCompleted, lhFailed, lhTotal int,
	newRecent []AuditRecentPage,
	cooldownUntil *time.Time,
	errCode *domain.AuditErrorCode,
) {
	if e == nil || e.broker == nil {
		return
	}

	now := e.clock().UTC()

	e.mu.Lock()
	if len(newRecent) > 0 {
		e.recentPages = append(e.recentPages, newRecent...)
		if len(e.recentPages) > MaxRecentProgressPages {
			e.recentPages = append([]AuditRecentPage(nil), e.recentPages[len(e.recentPages)-MaxRecentProgressPages:]...)
		}
	}
	if !force && !e.lastNonTransitionEmit.IsZero() && now.Sub(e.lastNonTransitionEmit) < ProgressPublishMinInterval {
		e.mu.Unlock()
		return
	}
	if !force {
		e.lastNonTransitionEmit = now
	}
	recentCopy := make([]AuditRecentPage, len(e.recentPages))
	copy(recentCopy, e.recentPages)
	e.mu.Unlock()

	var cooldownCopy *time.Time
	if cooldownUntil != nil {
		t := cooldownUntil.UTC()
		cooldownCopy = &t
	}
	e.broker.Publish(EventAuditProgress, AuditProgressEvent{
		AuditID:             e.auditID,
		ProjectID:           e.projectID,
		JobID:               e.jobID,
		Status:              status,
		CurrentPhase:        phase,
		PagesCrawled:        pagesCrawled,
		PagesTotal:          pagesTotal,
		LighthouseCompleted: lhCompleted,
		LighthouseFailed:    lhFailed,
		LighthouseTotal:     lhTotal,
		RecentPages:         recentCopy,
		CooldownUntil:       cooldownCopy,
		ErrorCode:           errCode,
		Timestamp:           now,
	})
}

type crawlChunkInput struct {
	auditID           uuid.UUID
	projectID         uuid.UUID
	exec              *jobs.Execution
	origin            string
	cfg               domain.AuditConfig
	robots            *RobotsResult
	chunkNo           int
	attemptedBefore   int
	startWindow       int
	prevThrottle      *domain.CrawlThrottleState
	renderDeadlineAt  *time.Time
	renderCreditsUsed int
	cred              *domain.ResolvedCrawlerCredential
	registry          *provider.Registry
	projectDomain     string
	projectLocale     string
	emitter           *auditProgressEmitter
}

type crawlChunkResult struct {
	attemptedInChunk  int
	attempted         int
	pending           int
	leased            int
	endWindow         int
	rateLimited       bool
	timedOut          bool
	outOfCredits      bool
	throttleState     domain.CrawlThrottleState
	resumeAt          *time.Time
	renderCreditsUsed int
}

type fetchedHTTPPage struct {
	statusCode         int
	headers            http.Header
	body               []byte
	isHTML             bool
	responseTimeMs     int
	rateLimited        bool
	redirectURL        *string
	xRobotsTag         string
	headerCanonicalURL *string
}

type pageFetchOutcome struct {
	entry    domain.ClaimedURL
	page     *CrawledPageResult
	deferred bool
	quotaHit bool
	err      error
}

type persistBatchOutcome struct {
	stats domain.FrontierStats
	err   error
}

func (s *Service) runCrawlChunk(ctx context.Context, in crawlChunkInput) (crawlChunkResult, error) {
	pagesLeft := in.cfg.MaxPages - in.attemptedBefore
	claimLimit := min(ChunkTargetPages, pagesLeft)

	claimedChunk, err := s.repo.ClaimChunk(ctx, in.auditID, in.chunkNo, claimLimit, pagesLeft)
	if err != nil {
		return crawlChunkResult{}, fmt.Errorf("audit crawl: claim chunk %d: %w", in.chunkNo, err)
	}

	limits := DesktopCrawlWindow
	windowSize := ClampCrawlWindow(in.startWindow, limits)
	if claimedChunk.IsRetry {
		limits = RetryCrawlWindow
		windowSize = limits.Initial
	}

	if s.hooks.onChunkClaimed != nil {
		s.hooks.onChunkClaimed(in.chunkNo, claimedChunk, limits)
	}

	now := s.now().UTC()
	deadlineAt := now.Add(s.chunkSoftDeadline)
	if in.renderDeadlineAt != nil && in.renderDeadlineAt.Before(deadlineAt) {
		deadlineAt = *in.renderDeadlineAt
	}

	prevThrottle := in.prevThrottle
	if claimedChunk.IsRetry && prevThrottle != nil {
		cp := *prevThrottle
		minNext := now.UnixMilli() + cp.IntervalMs
		if minNext > cp.NextRequestAt {
			cp.NextRequestAt = minNext
		}
		prevThrottle = &cp
	}

	persistThrottle := func(state domain.CrawlThrottleState) error {
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if saveErr := s.repo.SaveThrottleState(persistCtx, in.auditID, state); saveErr != nil {
			return fmt.Errorf("%w: %v", errThrottleCheckpointFailed, saveErr)
		}
		return nil
	}

	throttle := NewCrawlThrottle(deadlineAt, prevThrottle, persistThrottle, s.throttleOpts...)

	if len(claimedChunk.URLs) == 0 {
		stats, statsErr := s.repo.GetFrontierStats(ctx, in.auditID)
		if statsErr != nil {
			return crawlChunkResult{}, statsErr
		}
		ts := throttle.State()
		var resumeAt *time.Time
		if !throttle.Stopped() && ts.PausedUntil > s.now().UnixMilli() {
			t := time.UnixMilli(ts.PausedUntil).UTC()
			resumeAt = &t
		}
		return crawlChunkResult{
			attemptedInChunk: 0,
			attempted:        stats.Attempted,
			pending:          stats.Pending,
			leased:           stats.Leased,
			endWindow:        in.startWindow,
			rateLimited:      throttle.Stopped(),
			throttleState:    ts,
			resumeAt:         resumeAt,
		}, nil
	}

	depthByURL := make(map[string]*int, len(claimedChunk.URLs))
	for _, entry := range claimedChunk.URLs {
		depthByURL[entry.URL] = entry.Depth
	}

	renderer, renderEnabled := resolveActivePageRenderer(in.cfg, in.registry)
	cacheSnippets := isExtAnalyzerEnabled(in.registry) && s.cache != nil

	var chunkRenderCredits atomic.Int64
	canAffordRender := func(inFlightCount int) bool {
		if !renderEnabled || in.cfg.RenderCreditCap <= 0 {
			return true
		}
		used := in.renderCreditsUsed + int(chunkRenderCredits.Load())
		return used+inFlightCount < in.cfg.RenderCreditCap
	}

	chunkCtx, chunkCancel := context.WithCancel(ctx)
	defer chunkCancel()

	resCh := make(chan pageFetchOutcome, len(claimedChunk.URLs))
	persistReqCh := make(chan []CrawledPageResult, MaxQueuedPersistBatches+2)
	persistDoneCh := make(chan persistBatchOutcome, MaxQueuedPersistBatches+2)

	// Single sequential persister goroutine bounds DB write concurrency to 1 sub-batch at a time.
	var persistWG sync.WaitGroup
	persistWG.Add(1)
	go func() {
		defer persistWG.Done()
		batchNo := 0
		totalPersisted := 0
		for pages := range persistReqCh {
			batchNo++
			stats, pErr := s.persistCrawledSubBatch(ctx, persistSubBatchInput{
				auditID:    in.auditID,
				projectID:  in.projectID,
				exec:       in.exec,
				origin:     in.origin,
				robots:     in.robots,
				maxPages:   in.cfg.MaxPages,
				pages:      pages,
				depthByURL: depthByURL,
				emitter:    in.emitter,
			})
			totalPersisted += len(pages)
			if pErr == nil && s.hooks.afterSubBatchPersisted != nil {
				pErr = s.hooks.afterSubBatchPersisted(in.chunkNo, batchNo, totalPersisted)
			}
			persistDoneCh <- persistBatchOutcome{stats: stats, err: pErr}
			if pErr != nil {
				// Stop persisting further queued batches after an error/crash.
				for range persistReqCh {
					persistDoneCh <- persistBatchOutcome{err: pErr}
				}
				return
			}
		}
	}()

	var (
		nextIndex        = 0
		inFlight         = 0
		attemptedInChunk = 0
		deferred         = make([]string, 0)
		batch            = make([]CrawledPageResult, 0, PersistBatchSize)
		persistThreshold = FirstPersistBatchSize
		queuedPersists   = 0
		stopLaunching    = false
		outOfCredits     = false
		persistErr       error
		fatalErr         error
	)

	flush := func() {
		if len(batch) == 0 {
			return
		}
		toPersist := batch
		batch = make([]CrawledPageResult, 0, PersistBatchSize)
		persistThreshold = PersistBatchSize

		samples := make([]CrawlBatchSample, len(toPersist))
		for i, p := range toPersist {
			samples[i] = CrawlBatchSample{
				FetchClass:     p.FetchClass,
				RateLimited:    p.RateLimited,
				ResponseTimeMs: p.ResponseTimeMs,
				HTMLBytes:      p.HTMLBytes,
			}
		}
		windowSize = AdjustCrawlWindow(windowSize, samples, limits)
		queuedPersists++
		persistReqCh <- toPersist
	}

	for {
		for inFlight < windowSize &&
			nextIndex < len(claimedChunk.URLs) &&
			!stopLaunching &&
			persistErr == nil &&
			fatalErr == nil &&
			!throttle.Stopped() &&
			queuedPersists <= MaxQueuedPersistBatches &&
			s.now().Before(deadlineAt) &&
			canAffordRender(inFlight) &&
			chunkCtx.Err() == nil {
			entry := claimedChunk.URLs[nextIndex]
			nextIndex++
			inFlight++
			go func(e domain.ClaimedURL) {
				page, isDeferred, quotaHit, crawlErr := s.crawlOnePage(chunkCtx, crawlOnePageInput{
					auditID:       in.auditID,
					entry:         e,
					throttle:      throttle,
					cred:          in.cred,
					cfg:           in.cfg,
					renderer:      renderer,
					renderEnabled: renderEnabled,
					projectDomain: in.projectDomain,
					projectLocale: in.projectLocale,
					cacheSnippets: cacheSnippets,
					renderCredits: &chunkRenderCredits,
				})
				resCh <- pageFetchOutcome{
					entry:    e,
					page:     page,
					deferred: isDeferred,
					quotaHit: quotaHit,
					err:      crawlErr,
				}
			}(entry)
		}

		if inFlight > 0 {
			select {
			case out := <-resCh:
				inFlight--
				switch {
				case out.quotaHit:
					outOfCredits = true
					stopLaunching = true
					deferred = append(deferred, out.entry.URL)
				case out.err != nil:
					if fatalErr == nil {
						fatalErr = out.err
					}
					stopLaunching = true
					chunkCancel()
					deferred = append(deferred, out.entry.URL)
				case out.deferred || out.page == nil:
					if out.deferred {
						stopLaunching = true
					}
					deferred = append(deferred, out.entry.URL)
				default:
					attemptedInChunk++
					batch = append(batch, *out.page)
					if len(batch) >= persistThreshold {
						flush()
					}
				}
			case pRes := <-persistDoneCh:
				queuedPersists--
				if pRes.err != nil && persistErr == nil {
					persistErr = pRes.err
					stopLaunching = true
					chunkCancel()
				}
			}
			continue
		}

		// No fetches in flight. Wait for persistence backpressure to drain if more work remains.
		if !stopLaunching &&
			persistErr == nil &&
			fatalErr == nil &&
			!throttle.Stopped() &&
			queuedPersists > MaxQueuedPersistBatches &&
			nextIndex < len(claimedChunk.URLs) &&
			s.now().Before(deadlineAt) &&
			canAffordRender(0) &&
			chunkCtx.Err() == nil {
			pRes := <-persistDoneCh
			queuedPersists--
			if pRes.err != nil && persistErr == nil {
				persistErr = pRes.err
				stopLaunching = true
				chunkCancel()
			}
			continue
		}
		break
	}

	// Only flush trailing buffered pages if no crash/fatal error occurred.
	if persistErr == nil && fatalErr == nil && ctx.Err() == nil {
		flush()
	}

	close(persistReqCh)
	for queuedPersists > 0 {
		pRes := <-persistDoneCh
		queuedPersists--
		if pRes.err != nil && persistErr == nil {
			persistErr = pRes.err
		}
	}
	persistWG.Wait()

	// On crash/fatal/cancel, return immediately WITHOUT releasing remaining leases
	// so retry recovery observes leased rows with IsRetry == true and RetryCrawlWindow.
	if persistErr != nil {
		return crawlChunkResult{}, persistErr
	}
	if throttle.CheckpointFailed() {
		return crawlChunkResult{}, jobs.NonRetryable(throttle.CheckpointErr())
	}
	if fatalErr != nil {
		return crawlChunkResult{}, fatalErr
	}
	if err := ctx.Err(); err != nil {
		return crawlChunkResult{}, err
	}

	if err := s.repo.SaveThrottleState(ctx, in.auditID, throttle.State()); err != nil {
		return crawlChunkResult{}, fmt.Errorf("%w: %v", errThrottleCheckpointFailed, err)
	}

	unattempted := make([]string, 0, len(deferred)+(len(claimedChunk.URLs)-nextIndex))
	unattempted = append(unattempted, deferred...)
	for _, entry := range claimedChunk.URLs[nextIndex:] {
		unattempted = append(unattempted, entry.URL)
	}
	if len(unattempted) > 0 {
		if err := s.repo.ReleaseLeasedURLs(ctx, in.auditID, unattempted); err != nil {
			return crawlChunkResult{}, fmt.Errorf("audit crawl: release unattempted URLs: %w", err)
		}
	}

	stats, err := s.repo.GetFrontierStats(ctx, in.auditID)
	if err != nil {
		return crawlChunkResult{}, fmt.Errorf("audit crawl: frontier stats: %w", err)
	}

	ts := throttle.State()
	nowMs := s.now().UnixMilli()

	creditExhausted := outOfCredits || ((len(unattempted) > 0 || stats.Pending > 0) && !canAffordRender(0))
	timedOut := false
	if in.renderDeadlineAt != nil {
		nextPossibleMs := max(nowMs, max(ts.PausedUntil, ts.NextRequestAt))
		if (len(unattempted) > 0 || stats.Pending > 0) && nextPossibleMs >= in.renderDeadlineAt.UnixMilli() {
			timedOut = true
		}
	}

	var resumeAt *time.Time
	if !throttle.Stopped() && !creditExhausted && !timedOut && ts.PausedUntil > nowMs {
		t := time.UnixMilli(ts.PausedUntil).UTC()
		resumeAt = &t
	}

	return crawlChunkResult{
		attemptedInChunk:  attemptedInChunk,
		attempted:         stats.Attempted,
		pending:           stats.Pending,
		leased:            stats.Leased,
		endWindow:         windowSize,
		rateLimited:       throttle.Stopped(),
		timedOut:          timedOut,
		outOfCredits:      creditExhausted,
		throttleState:     ts,
		resumeAt:          resumeAt,
		renderCreditsUsed: int(chunkRenderCredits.Load()),
	}, nil
}

type crawlOnePageInput struct {
	auditID       uuid.UUID
	entry         domain.ClaimedURL
	throttle      *CrawlThrottle
	cred          *domain.ResolvedCrawlerCredential
	cfg           domain.AuditConfig
	renderer      domain.PageRenderer
	renderEnabled bool
	projectDomain string
	projectLocale string
	cacheSnippets bool
	renderCredits *atomic.Int64
}

func (s *Service) crawlOnePage(ctx context.Context, in crawlOnePageInput) (*CrawledPageResult, bool, bool, error) {
	startTime := time.Now()

	fetched, deferred, fetchErr := s.fetchPageHTTP(ctx, in.entry.URL, in.throttle, in.cred)
	if fetchErr != nil {
		if in.throttle.CheckpointFailed() {
			return nil, false, false, in.throttle.CheckpointErr()
		}
		if ctx.Err() != nil {
			return nil, false, false, ctx.Err()
		}
		elapsedMs := int(max(0, time.Since(startTime).Milliseconds()))
		res := BuildCrawledPageResult(
			in.auditID,
			in.entry.URL,
			0,
			domain.FetchClassError,
			nil,
			elapsedMs,
			"",
			nil,
			in.entry.Depth,
			in.entry.InSitemap,
			false,
			nil,
			false,
		)
		return &res, false, false, nil
	}
	if deferred || fetched == nil {
		return nil, true, false, nil
	}

	statusCode := fetched.statusCode
	if statusCode >= 300 && statusCode < 400 {
		res := BuildCrawledPageResult(
			in.auditID,
			in.entry.URL,
			statusCode,
			domain.FetchClassOK,
			fetched.redirectURL,
			fetched.responseTimeMs,
			fetched.xRobotsTag,
			fetched.headerCanonicalURL,
			in.entry.Depth,
			in.entry.InSitemap,
			false,
			nil,
			fetched.rateLimited,
		)
		return &res, false, false, nil
	}

	isHTML := fetched.isHTML
	body := fetched.body
	cfMitigated := fetched.headers != nil && strings.TrimSpace(fetched.headers.Get("Cf-Mitigated")) != ""
	fetchClass := ClassifyFetch(statusCode, cfMitigated, snippetPrefix(body, 4000))

	challenged := fetchClass == domain.FetchClassBlocked && statusCode != http.StatusUnauthorized
	if in.renderEnabled && in.renderer != nil && (challenged || (isHTML && fetchClass == domain.FetchClassOK && statusCode < 400)) {
		renderResp, renderErr := in.renderer.Render(ctx, domain.PageRenderRequest{
			ProjectContext: domain.ProjectContextMeta{
				Domain: in.projectDomain,
				Locale: in.projectLocale,
			},
			Payload: domain.PageRenderPayload{
				URL:       in.entry.URL,
				WaitUntil: "networkidle2",
			},
		})
		if renderErr != nil {
			if errors.Is(renderErr, domain.ErrRemoteQuota) {
				return nil, true, true, nil
			}
			if ctx.Err() != nil {
				return nil, false, false, ctx.Err()
			}
			if errors.Is(renderErr, domain.ErrNotConfigured) {
				// Cleanly keep static HTML if slot reports unconfigured.
			} else if !challenged {
				res := BuildCrawledPageResult(
					in.auditID,
					in.entry.URL,
					0,
					domain.FetchClassError,
					nil,
					fetched.responseTimeMs,
					fetched.xRobotsTag,
					fetched.headerCanonicalURL,
					in.entry.Depth,
					in.entry.InSitemap,
					false,
					nil,
					fetched.rateLimited,
				)
				return &res, false, false, nil
			}
		} else if renderResp.Status != domain.StatusNotConfigured {
			if in.renderCredits != nil {
				in.renderCredits.Add(1)
			}
			usableHTML, usableErr := validateRenderedHTML(in.entry.URL, renderResp.Result)
			if usableErr != nil {
				// Reject silent URL substitution or empty rendered HTML.
				if !challenged {
					res := BuildCrawledPageResult(
						in.auditID,
						in.entry.URL,
						0,
						domain.FetchClassError,
						nil,
						fetched.responseTimeMs,
						fetched.xRobotsTag,
						fetched.headerCanonicalURL,
						in.entry.Depth,
						in.entry.InSitemap,
						false,
						nil,
						fetched.rateLimited,
					)
					return &res, false, false, nil
				}
			} else {
				body = []byte(usableHTML)
				isHTML = true
				if renderResp.Result.StatusCode > 0 {
					statusCode = renderResp.Result.StatusCode
				} else if challenged {
					statusCode = http.StatusOK
				}
				fetchClass = ClassifyFetch(statusCode, false, snippetPrefix(body, 4000))
			}
		}
	}

	res := BuildCrawledPageResult(
		in.auditID,
		in.entry.URL,
		statusCode,
		fetchClass,
		nil,
		fetched.responseTimeMs,
		fetched.xRobotsTag,
		fetched.headerCanonicalURL,
		in.entry.Depth,
		in.entry.InSitemap,
		isHTML,
		body,
		fetched.rateLimited,
	)

	// Cache bounded <=32 KiB HTML snippet + headers when audit.page_analyzer_ext is enabled.
	if in.cacheSnippets && res.IsHTML && res.FetchClass == domain.FetchClassOK && res.StatusCode >= 200 && res.StatusCode < 300 {
		snippet := boundUTF8Bytes(postgres.SanitizeNUL(string(body)), MaxExtHTMLSnippetBytes)
		hdrs := flattenResponseHeaders(fetched.headers)
		key := fmt.Sprintf("%s/%s", in.auditID.String(), res.ID)
		_ = s.cache.Set(
			AuditSnippetsCacheNamespace,
			key,
			AuditSnippetsCacheSchemaVersion,
			AuditSnippetCacheTTL,
			AuditHTMLSnippet{HTMLSnippet: snippet, Headers: hdrs},
		)
	}

	return &res, false, false, nil
}

func (s *Service) fetchPageHTTP(
	ctx context.Context,
	rawURL string,
	throttle *CrawlThrottle,
	cred *domain.ResolvedCrawlerCredential,
) (*fetchedHTTPPage, bool, error) {
	httpClient := s.netguard.HTTPClient()

	for attempt := 1; ; attempt++ {
		if !throttle.Ready(ctx) {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, true, nil
		}

		// Measure actual HTTP TTFB with Go's monotonic clock so logical/throttle clock jumps
		// or NTP step adjustments never pollute per-page responseTimeMs or slow-response rules.
		startedAt := time.Now()
		reqCtx, cancel := context.WithTimeout(ctx, PerRequestTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			return nil, false, err
		}
		if err := prepareAuditRequest(req, cred, s.signer, "text/html,application/xhtml+xml"); err != nil {
			cancel()
			return nil, false, err
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			cancel()
			return nil, false, err
		}

		elapsedMs := int(max(0, time.Since(startedAt).Milliseconds()))
		statusCode := resp.StatusCode
		headers := resp.Header.Clone()
		rateLimited := attempt > 1

		if statusCode == http.StatusTooManyRequests {
			retryAfter := headers.Get("Retry-After")
			closeResponseBody(resp)
			cancel()

			retry, backoffErr := throttle.Backoff(rawURL, retryAfter)
			if backoffErr != nil {
				return nil, false, backoffErr
			}
			if !retry {
				return &fetchedHTTPPage{
					statusCode:     statusCode,
					headers:        headers,
					responseTimeMs: elapsedMs,
					rateLimited:    true,
				}, false, nil
			}
			continue
		}

		if recErr := throttle.Recovered(rawURL); recErr != nil {
			closeResponseBody(resp)
			cancel()
			return nil, false, recErr
		}

		xRobotsTag := strings.Join(headers.Values("X-Robots-Tag"), ", ")
		headerCanonical := ParseLinkHeaderCanonical(strings.Join(headers.Values("Link"), ", "), rawURL)

		if statusCode >= 300 && statusCode < 400 {
			loc := strings.TrimSpace(headers.Get("Location"))
			closeResponseBody(resp)
			cancel()
			var redirectPtr *string
			if loc != "" {
				if norm, ok := NormalizeURL(loc, rawURL, false); ok {
					redirectPtr = &norm
				}
			}
			return &fetchedHTTPPage{
				statusCode:         statusCode,
				headers:            headers,
				responseTimeMs:     elapsedMs,
				rateLimited:        rateLimited,
				redirectURL:        redirectPtr,
				xRobotsTag:         xRobotsTag,
				headerCanonicalURL: headerCanonical,
			}, false, nil
		}

		ct := strings.ToLower(headers.Get("Content-Type"))
		isHTML := strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml+xml")

		var body []byte
		if resp.Body != nil {
			var readErr error
			switch {
			case isHTML:
				body, readErr = io.ReadAll(io.LimitReader(resp.Body, MaxHTMLBytes))
			case statusCode == http.StatusServiceUnavailable || (statusCode >= 200 && statusCode < 300):
				body, readErr = io.ReadAll(io.LimitReader(resp.Body, nonHTMLChallengeSnippetCap))
			}
			closeResponseBody(resp)
			if readErr != nil {
				cancel()
				return nil, false, readErr
			}
		}
		cancel()

		return &fetchedHTTPPage{
			statusCode:         statusCode,
			headers:            headers,
			body:               body,
			isHTML:             isHTML,
			responseTimeMs:     elapsedMs,
			rateLimited:        rateLimited,
			xRobotsTag:         xRobotsTag,
			headerCanonicalURL: headerCanonical,
		}, false, nil
	}
}

type persistSubBatchInput struct {
	auditID    uuid.UUID
	projectID  uuid.UUID
	exec       *jobs.Execution
	origin     string
	robots     *RobotsResult
	maxPages   int
	pages      []CrawledPageResult
	depthByURL map[string]*int
	emitter    *auditProgressEmitter
}

func (s *Service) persistCrawledSubBatch(ctx context.Context, in persistSubBatchInput) (domain.FrontierStats, error) {
	auditPages := make([]domain.AuditPage, 0, len(in.pages))
	crawledURLs := make([]string, 0, len(in.pages))
	detectedIssues := make([]DetectedIssue, 0)
	linkRows := make([]domain.AuditPageLinkRow, 0, len(in.pages))
	discoveredIdx := make(map[string]int)
	discovered := make([]domain.DiscoveredURL, 0)
	recentPages := make([]AuditRecentPage, 0, len(in.pages))
	crawledAt := s.now().UTC()

	addDiscovered := func(targetURL string, depth *int) {
		if idx, exists := discoveredIdx[targetURL]; exists {
			if depth != nil && (discovered[idx].Depth == nil || *depth < *discovered[idx].Depth) {
				d := *depth
				discovered[idx].Depth = &d
			}
			return
		}
		if len(discovered) >= MaxDiscoveredPerBatch {
			return
		}
		if !shouldQueueCrawlLink(targetURL, in.origin, in.robots, s.allowLoopback) {
			return
		}
		var depthCopy *int
		if depth != nil {
			d := *depth
			depthCopy = &d
		}
		discoveredIdx[targetURL] = len(discovered)
		discovered = append(discovered, domain.DiscoveredURL{
			URL:   targetURL,
			Depth: depthCopy,
		})
	}

	for _, page := range in.pages {
		page.ID = domain.DeterministicAuditRowID(in.auditID.String(), page.URL)
		auditPages = append(auditPages, page.ToAuditPage(in.auditID))
		crawledURLs = append(crawledURLs, page.URL)
		detectedIssues = append(detectedIssues, RunPageReporters(page)...)

		pageDepth := in.depthByURL[page.URL]
		if pageDepth == nil {
			pageDepth = page.CrawlDepth
		}
		var childDepth *int
		if pageDepth != nil {
			cd := *pageDepth + 1
			childDepth = &cd
		}

		targets := make([]string, 0, min(len(page.Links), MaxStoredLinksPerPage))
		for _, lnk := range page.Links {
			if !lnk.IsInternal {
				continue
			}
			if len(targets) < MaxStoredLinksPerPage {
				targets = append(targets, lnk.TargetURL)
			}
			addDiscovered(lnk.TargetURL, childDepth)
		}
		if len(targets) > 0 {
			linkRows = append(linkRows, domain.AuditPageLinkRow{
				AuditID: in.auditID,
				PageID:  page.ID,
				URL:     page.URL,
				Targets: targets,
			})
		}

		// Redirect targets continue at the exact same crawl depth.
		if page.RedirectURL != nil && *page.RedirectURL != "" {
			addDiscovered(*page.RedirectURL, pageDepth)
		}

		var scPtr *int
		if page.StatusCode > 0 {
			sc := page.StatusCode
			scPtr = &sc
		}
		var titlePtr *string
		if t := truncateProgressTitle(page.Title); t != "" {
			titlePtr = &t
		}
		recentPages = append(recentPages, AuditRecentPage{
			URL:        page.URL,
			StatusCode: scPtr,
			Title:      titlePtr,
			FetchClass: page.FetchClass,
			CrawledAt:  crawledAt,
		})
	}

	auditIssues, err := ToAuditIssues(in.auditID, detectedIssues)
	if err != nil {
		return domain.FrontierStats{}, err
	}

	stats, err := s.repo.RecordBatch(ctx, in.auditID, domain.RecordBatchInput{
		CrawledURLs: crawledURLs,
		Pages:       auditPages,
		Issues:      auditIssues,
		Links:       linkRows,
		Discovered:  discovered,
	})
	if err != nil {
		return domain.FrontierStats{}, fmt.Errorf("audit crawl: record batch: %w", err)
	}
	if len(crawledURLs) > 0 && stats.Seen == 0 {
		return domain.FrontierStats{}, errAuditCancelled
	}

	pagesTotal := min(stats.Seen, in.maxPages)
	if pagesTotal < stats.Attempted {
		pagesTotal = stats.Attempted
	}
	if err := s.repo.UpdatePhaseAndProgress(
		ctx,
		in.auditID,
		domain.AuditPhaseCrawling,
		stats.Attempted,
		pagesTotal,
		0, 0, 0,
	); err != nil {
		return domain.FrontierStats{}, fmt.Errorf("audit crawl: update progress: %w", err)
	}

	if in.exec != nil {
		_ = in.exec.PublishProgress(ctx, jobs.ProgressUpdate{
			Phase:     string(domain.AuditPhaseCrawling),
			Completed: stats.Attempted,
			Total:     pagesTotal,
		})
	}

	in.emitter.emit(
		false,
		domain.AuditStatusRunning,
		domain.AuditPhaseCrawling,
		stats.Attempted,
		pagesTotal,
		0, 0, 0,
		recentPages,
		nil,
		nil,
	)

	return stats, nil
}

func shouldQueueCrawlLink(
	targetURL, origin string,
	robots *RobotsResult,
	allowLoopback bool,
) bool {
	return IsSameOrigin(targetURL, origin) &&
		IsCrawlableURL(targetURL, allowLoopback) &&
		IsAuditablePageURL(targetURL) &&
		robots.IsAllowed(targetURL)
}

func resolveActivePageRenderer(cfg domain.AuditConfig, reg *provider.Registry) (domain.PageRenderer, bool) {
	if !cfg.RenderJavaScript || reg == nil {
		return nil, false
	}
	mode := reg.StatusSnapshot()[domain.CapDataJSRenderer]
	if mode == "" || mode == config.ModeStub {
		return nil, false
	}
	renderer := reg.PageRenderer()
	if renderer == nil {
		return nil, false
	}
	return renderer, true
}

func isExtAnalyzerEnabled(reg *provider.Registry) bool {
	if reg == nil {
		return false
	}
	mode := reg.StatusSnapshot()[domain.CapAuditPageAnalyzerExt]
	return mode != "" && mode != config.ModeStub
}

func validateRenderedHTML(requestedURL string, res domain.PageRenderResult) (string, error) {
	if strings.TrimSpace(res.FinalURL) != "" {
		normFinal, okFinal := NormalizeURL(res.FinalURL, requestedURL, false)
		normReq, okReq := NormalizeURL(requestedURL, requestedURL, false)
		if !okFinal || !okReq || normFinal != normReq {
			return "", fmt.Errorf("rendered URL mismatch: requested=%q final=%q", requestedURL, res.FinalURL)
		}
	}
	if strings.TrimSpace(res.HTML) == "" {
		return "", errors.New("rendered HTML is empty")
	}
	return boundUTF8Bytes(postgres.SanitizeNUL(res.HTML), MaxHTMLBytes), nil
}

func snippetPrefix(body []byte, maxBytes int) string {
	if len(body) <= maxBytes {
		return string(body)
	}
	return string(body[:maxBytes])
}

func flattenResponseHeaders(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		out[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	return out
}

func truncateProgressTitle(s string) string {
	trimmed := strings.TrimSpace(postgres.SanitizeNUL(s))
	if utf8.RuneCountInString(trimmed) <= MaxProgressTitleChars {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:MaxProgressTitleChars])
}
