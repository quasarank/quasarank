package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// JobTypeSiteAudit is the canonical jobs.Engine handler type for site audits.
	JobTypeSiteAudit = "site_audit"

	auditStepMaxRetries = 3
)

type siteAuditJobPayload struct {
	AuditID   uuid.UUID `json:"audit_id"`
	ProjectID uuid.UUID `json:"project_id"`
}

type phase0StepOutput struct {
	StartURL  string             `json:"startUrl"`
	Config    domain.AuditConfig `json:"config"`
	StartedAt time.Time          `json:"startedAt"`
}

type phase1StepOutput struct {
	SeededCount int `json:"seededCount"`
}

type auditJobCheckpoint struct {
	ChunkNo            int            `json:"chunk_no"`
	WindowHint         int            `json:"window_hint"`
	ZeroProgressChunks int            `json:"zero_progress_chunks"`
	RenderCreditsUsed  int            `json:"render_credits_used"`
	CrawlDone          bool           `json:"crawl_done"`
	CrawlCompleted     bool           `json:"crawl_completed"`
	PagesCrawled       int            `json:"pages_crawled"`
	StopIssueType      string         `json:"stop_issue_type,omitempty"`
	StopDetails        map[string]any `json:"stop_details,omitempty"`
}

// SiteAuditJob implements jobs.Handler to execute the resumable 5-phase site audit pipeline.
type SiteAuditJob struct {
	svc *Service
}

var _ jobs.Handler = (*SiteAuditJob)(nil)

// NewSiteAuditJob constructs a jobs.Handler backed by svc.
func NewSiteAuditJob(svc *Service) *SiteAuditJob {
	return &SiteAuditJob{svc: svc}
}

// Type returns the canonical site audit job type ("site_audit").
func (j *SiteAuditJob) Type() string {
	return JobTypeSiteAudit
}

// Execute runs Phases 0-4 with durable step checkpoints, sleeping cooldown handoff,
// mid-chunk crash recovery, and cancellation hygiene.
func (j *SiteAuditJob) Execute(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
	if j == nil || j.svc == nil {
		return jobs.Outcome{}, jobs.NonRetryable(errors.New("site_audit: service is nil"))
	}

	jobSnap := exec.Job()
	var payload siteAuditJobPayload
	if err := json.Unmarshal(jobSnap.PayloadJSON, &payload); err != nil || payload.AuditID == uuid.Nil || payload.ProjectID == uuid.Nil {
		return jobs.Outcome{}, jobs.NonRetryable(fmt.Errorf("%w: invalid site_audit payload", domain.ErrValidation))
	}

	auditRow, err := j.svc.repo.GetAudit(ctx, payload.ProjectID, payload.AuditID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return jobs.Outcome{}, jobs.NonRetryable(err)
		}
		return jobs.Outcome{}, err
	}
	if auditRow.Status == domain.AuditStatusCancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}
	if auditRow.Status.IsTerminal() {
		return jobs.Outcome{Status: jobs.StatusCompleted}, nil
	}

	emitter := newAuditProgressEmitter(j.svc.broker, j.svc.clock, payload.AuditID, payload.ProjectID, &jobSnap.ID)
	currentPhase := auditRow.CurrentPhase
	if currentPhase == "" {
		currentPhase = domain.AuditPhaseStartProbe
	}

	handleErr := func(phase domain.AuditPhase, runErr error) (jobs.Outcome, error) {
		if runErr == nil {
			return jobs.Outcome{}, nil
		}
		if errors.Is(runErr, errAuditCancelled) {
			return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
		}
		checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		cancelled, _ := j.isCancelled(checkCtx, exec, payload.ProjectID, payload.AuditID)
		checkCancel()
		if cancelled {
			return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
		}
		// Graceful jobs.Engine shutdown cancels ctx without cancel_requested_at;
		// do not fail the audit so Shutdown releases the lease cleanly.
		if errors.Is(runErr, context.Canceled) {
			return jobs.Outcome{}, runErr
		}
		// Only mark the audit failed if the error is non-retryable or this was the final attempt.
		nonRetryable := isAuditNonRetryable(runErr)
		exhausted := jobSnap.AttemptCount >= jobSnap.MaxAttempts
		if nonRetryable || exhausted {
			errCode := classifyAuditErrorCode(runErr)
			failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = j.svc.repo.FailAudit(failCtx, payload.AuditID, errCode, runErr.Error(), string(phase))
			latest := auditRow
			if refreshed, gErr := j.svc.repo.GetAudit(failCtx, payload.ProjectID, payload.AuditID); gErr == nil {
				latest = refreshed
			}
			cancel()

			emitter.emit(
				true,
				domain.AuditStatusFailed,
				domain.AuditPhaseFailed,
				latest.PagesCrawled,
				latest.PagesTotal,
				latest.LighthouseCompleted,
				latest.LighthouseFailed,
				latest.LighthouseTotal,
				nil,
				nil,
				&errCode,
			)
			if nonRetryable {
				return jobs.Outcome{}, jobs.NonRetryable(runErr)
			}
		}
		return jobs.Outcome{}, runErr
	}

	if cancelled, err := j.isCancelled(ctx, exec, payload.ProjectID, payload.AuditID); err != nil {
		return handleErr(currentPhase, err)
	} else if cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}

	// --- Phase 0: Start Probe ---
	currentPhase = domain.AuditPhaseStartProbe
	// phase0Cred keeps the credential resolved inside a freshly executed Phase 0 step so the
	// crawl reuses it (one credential resolution per run); replayed steps re-resolve below.
	var phase0Cred *domain.ResolvedCrawlerCredential
	step0Res, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:        "phase0:start_probe",
		Kind:       jobs.StepKindGeneral,
		MaxRetries: auditStepMaxRetries,
	}, func(stepCtx context.Context) (json.RawMessage, error) {
		cur, gErr := j.svc.repo.GetAudit(stepCtx, payload.ProjectID, payload.AuditID)
		if gErr != nil {
			return nil, gErr
		}
		initialHost := hostnameOfURL(cur.StartURL)
		cred := j.svc.resolveCredential(stepCtx, payload.ProjectID, cur.StartURL)

		probe, pErr := ResolveStartURLRedirects(
			stepCtx,
			j.svc.netguard,
			cur.StartURL,
			j.svc.allowLoopback,
			j.svc.lookupHostIPs,
			cred,
			j.svc.signer,
		)
		if pErr != nil {
			return nil, pErr
		}

		finalHost := hostnameOfURL(probe.URL)
		if finalHost != "" && !strings.EqualFold(finalHost, initialHost) {
			cred = j.svc.resolveCredential(stepCtx, payload.ProjectID, probe.URL)
		}

		cfg := cur.Config
		if cred != nil && cred.CredentialID != uuid.Nil {
			cfg.CrawlerCredentialID = cred.CredentialID.String()
		}

		if err := j.svc.repo.UpdateProbeResult(stepCtx, payload.AuditID, probe.URL, cfg, domain.AuditPhaseDiscovery); err != nil {
			return nil, err
		}

		emitter.emit(
			true,
			domain.AuditStatusRunning,
			domain.AuditPhaseDiscovery,
			0, 0, 0, 0, 0,
			nil, nil, nil,
		)
		_ = exec.PublishProgress(stepCtx, jobs.ProgressUpdate{
			Phase: string(domain.AuditPhaseDiscovery),
		})

		raw, mErr := json.Marshal(phase0StepOutput{
			StartURL:  probe.URL,
			Config:    cfg,
			StartedAt: j.svc.now().UTC(),
		})
		if mErr == nil {
			phase0Cred = cred
		}
		return json.RawMessage(raw), mErr
	})
	if err != nil {
		return handleErr(domain.AuditPhaseStartProbe, err)
	}

	var p0 phase0StepOutput
	if err := json.Unmarshal(step0Res.Output, &p0); err != nil {
		return handleErr(domain.AuditPhaseStartProbe, fmt.Errorf("site_audit: decode phase0 output: %w", err))
	}
	startURL := p0.StartURL
	cfg := p0.Config
	startedAt := p0.StartedAt
	if startedAt.IsZero() {
		startedAt = j.svc.now().UTC()
	}
	origin := originOf(startURL)
	cred := phase0Cred
	if cred == nil || !strings.EqualFold(cred.Host, hostnameOfURL(startURL)) {
		cred = j.svc.resolveCredential(ctx, payload.ProjectID, startURL)
	}

	if cancelled, err := j.isCancelled(ctx, exec, payload.ProjectID, payload.AuditID); err != nil {
		return handleErr(domain.AuditPhaseDiscovery, err)
	} else if cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}

	// --- Phase 1: Discovery (robots.txt + Recursive Sitemaps) ---
	currentPhase = domain.AuditPhaseDiscovery
	_, err = exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:        "phase1:discovery",
		Kind:       jobs.StepKindGeneral,
		MaxRetries: auditStepMaxRetries,
	}, func(stepCtx context.Context) (json.RawMessage, error) {
		disc, dErr := DiscoverURLs(stepCtx, DiscoveryInput{
			Origin:        origin,
			MaxPages:      cfg.MaxPages,
			Client:        j.svc.netguard,
			AllowLoopback: j.svc.allowLoopback,
			Credential:    cred,
			Signer:        j.svc.signer,
			ThrottleOpts:  j.svc.throttleOpts,
		})
		if dErr != nil {
			return nil, dErr
		}

		robots := ParseRobotsTxt(origin, disc.RobotsTxt, cfg.ExcludePaths)

		var seedStart *string
		normStart, ok := NormalizeURL(startURL, "", false)
		if !ok {
			normStart = startURL
		}
		if robots.IsAllowed(normStart) && IsSameOrigin(normStart, origin) && IsCrawlableURL(normStart, j.svc.allowLoopback) {
			seedStart = &normStart
		}

		seeds := make([]string, 0, len(disc.URLs))
		seen := make(map[string]struct{}, len(disc.URLs))
		for _, rawU := range disc.URLs {
			norm, okNorm := NormalizeURL(rawU, "", false)
			if !okNorm {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			if !IsSameOrigin(norm, origin) {
				continue
			}
			if !IsCrawlableURL(norm, j.svc.allowLoopback) {
				continue
			}
			if !IsAuditablePageURL(norm) {
				continue
			}
			if !robots.IsAllowed(norm) {
				continue
			}
			seeds = append(seeds, norm)
		}

		seededCount, sErr := j.svc.repo.SaveDiscoveryAndSeedFrontier(stepCtx, domain.SeedFrontierInput{
			AuditID:     payload.AuditID,
			RobotsTxt:   disc.RobotsTxt,
			StartURL:    seedStart,
			SitemapURLs: seeds,
			MaxPages:    cfg.MaxPages,
			NextPhase:   domain.AuditPhaseCrawling,
		})
		if sErr != nil {
			return nil, sErr
		}

		pagesTotal := min(seededCount, cfg.MaxPages)
		emitter.emit(
			true,
			domain.AuditStatusRunning,
			domain.AuditPhaseCrawling,
			0, pagesTotal, 0, 0, 0,
			nil, nil, nil,
		)
		_ = exec.PublishProgress(stepCtx, jobs.ProgressUpdate{
			Phase: string(domain.AuditPhaseCrawling),
			Total: pagesTotal,
		})

		raw, mErr := json.Marshal(phase1StepOutput{SeededCount: seededCount})
		return json.RawMessage(raw), mErr
	})
	if err != nil {
		return handleErr(domain.AuditPhaseDiscovery, err)
	}

	// Re-read verbatim robots_txt and persisted throttle_state_json from DB for deterministic replays.
	auditRow, err = j.svc.repo.GetAudit(ctx, payload.ProjectID, payload.AuditID)
	if err != nil {
		return handleErr(domain.AuditPhaseCrawling, err)
	}
	if auditRow.Status == domain.AuditStatusCancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}
	robots := ParseRobotsTxt(origin, auditRow.RobotsTxt, cfg.ExcludePaths)

	// --- Phase 2: Chunked Polite Crawl ---
	currentPhase = domain.AuditPhaseCrawling
	cp := loadAuditCheckpoint(exec.Job().CheckpointJSON)
	if cp.WindowHint <= 0 {
		cp.WindowHint = DesktopCrawlWindow.Initial
	}

	projectDomain, projectLocale := j.svc.resolveProjectMeta(ctx, payload.ProjectID, startURL)

	if !cp.CrawlDone {
		stats, statsErr := j.svc.repo.GetFrontierStats(ctx, payload.AuditID)
		if statsErr != nil {
			return handleErr(domain.AuditPhaseCrawling, statsErr)
		}

		var renderDeadlineAt *time.Time
		if cfg.RenderJavaScript {
			t := startedAt.Add(RenderedCrawlTimeLimit)
			renderDeadlineAt = &t
		}

		prevThrottle := auditRow.ThrottleState

		for (stats.Pending > 0 || stats.Leased > 0) && stats.Attempted < cfg.MaxPages {
			if cancelled, cErr := j.isCancelled(ctx, exec, payload.ProjectID, payload.AuditID); cErr != nil {
				return handleErr(domain.AuditPhaseCrawling, cErr)
			} else if cancelled {
				return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
			}

			if renderDeadlineAt != nil && !j.svc.now().Before(*renderDeadlineAt) {
				cp.CrawlDone = true
				cp.CrawlCompleted = false
				cp.PagesCrawled = stats.Attempted
				cp.StopIssueType = "crawl-time-limit"
				if err := exec.SaveCheckpoint(ctx, cp); err != nil {
					return handleErr(domain.AuditPhaseCrawling, err)
				}
				break
			}

			nextChunkNo := cp.ChunkNo + 1
			chunkRes, chunkErr := j.svc.runCrawlChunk(ctx, crawlChunkInput{
				auditID:           payload.AuditID,
				projectID:         payload.ProjectID,
				exec:              exec,
				origin:            origin,
				cfg:               cfg,
				robots:            robots,
				chunkNo:           nextChunkNo,
				attemptedBefore:   stats.Attempted,
				startWindow:       cp.WindowHint,
				prevThrottle:      prevThrottle,
				renderDeadlineAt:  renderDeadlineAt,
				renderCreditsUsed: cp.RenderCreditsUsed,
				cred:              cred,
				registry:          j.svc.currentRegistry(),
				projectDomain:     projectDomain,
				projectLocale:     projectLocale,
				emitter:           emitter,
			})
			if chunkErr != nil {
				return handleErr(domain.AuditPhaseCrawling, chunkErr)
			}

			stats.Attempted = chunkRes.attempted
			stats.Pending = chunkRes.pending
			stats.Leased = chunkRes.leased
			cp.RenderCreditsUsed += chunkRes.renderCreditsUsed
			cp.WindowHint = chunkRes.endWindow
			cp.ChunkNo = nextChunkNo
			tsCopy := chunkRes.throttleState
			prevThrottle = &tsCopy

			var stopType string
			switch {
			case chunkRes.rateLimited:
				stopType = "crawl-rate-limited"
			case chunkRes.timedOut:
				stopType = "crawl-time-limit"
			case chunkRes.outOfCredits:
				stopType = "crawl-credits-exhausted"
			}
			if stopType != "" {
				cp.CrawlDone = true
				cp.CrawlCompleted = false
				cp.PagesCrawled = stats.Attempted
				cp.StopIssueType = stopType
				cp.StopDetails = nil
				if err := exec.SaveCheckpoint(ctx, cp); err != nil {
					return handleErr(domain.AuditPhaseCrawling, err)
				}
				break
			}

			if (stats.Pending > 0 || stats.Leased > 0) && stats.Attempted < cfg.MaxPages && chunkRes.resumeAt != nil {
				cp.ZeroProgressChunks = 0
				if err := exec.SaveCheckpoint(ctx, cp); err != nil {
					return handleErr(domain.AuditPhaseCrawling, err)
				}

				pagesTotal := min(stats.Attempted+stats.Pending+stats.Leased, cfg.MaxPages)
				emitter.emit(
					true,
					domain.AuditStatusRunning,
					domain.AuditPhaseCrawling,
					stats.Attempted,
					pagesTotal,
					0, 0, 0,
					nil,
					chunkRes.resumeAt,
					nil,
				)
				return jobs.Outcome{
					Status:     jobs.StatusSleeping,
					NextPollAt: chunkRes.resumeAt,
				}, nil
			}

			if chunkRes.attemptedInChunk == 0 {
				cp.ZeroProgressChunks++
			} else {
				cp.ZeroProgressChunks = 0
			}
			if err := exec.SaveCheckpoint(ctx, cp); err != nil {
				return handleErr(domain.AuditPhaseCrawling, err)
			}
			if cp.ZeroProgressChunks >= 2 {
				break
			}
		}

		if !cp.CrawlDone {
			cp.CrawlDone = true
			cp.PagesCrawled = stats.Attempted
			if cp.StopIssueType == "" && stats.Pending > 0 && stats.Attempted >= cfg.MaxPages {
				cp.CrawlCompleted = false
				cp.StopIssueType = "crawl-page-limit"
				cp.StopDetails = map[string]any{
					"pagesCrawled":   stats.Attempted,
					"urlsNotCrawled": stats.Pending,
				}
			} else if cp.StopIssueType == "" {
				cp.CrawlCompleted = stats.Pending == 0 && stats.Leased == 0
			}
			if err := exec.SaveCheckpoint(ctx, cp); err != nil {
				return handleErr(domain.AuditPhaseCrawling, err)
			}
		}
	}

	if cancelled, err := j.isCancelled(ctx, exec, payload.ProjectID, payload.AuditID); err != nil {
		return handleErr(domain.AuditPhaseLighthouse, err)
	} else if cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}

	// --- Phase 3: Lighthouse (Clean-Skip when strategy=="none" or runner nil/unavailable) ---
	currentPhase = domain.AuditPhaseLighthouse
	_, err = exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:        "phase3:lighthouse",
		Kind:       jobs.StepKindGeneral,
		MaxRetries: auditStepMaxRetries,
	}, func(stepCtx context.Context) (json.RawMessage, error) {
		// A resumed Phase 3 keeps the Lighthouse counters recorded by earlier attempts,
		// including when it now takes the skip branch (a first entry still has zeros).
		prior, gErr := j.svc.repo.GetAudit(stepCtx, payload.ProjectID, payload.AuditID)
		if gErr != nil {
			return nil, gErr
		}
		if cfg.LighthouseStrategy == string(domain.LighthouseStrategyNone) ||
			j.svc.lighthouse == nil ||
			!j.svc.lighthouse.Available() {
			if uErr := j.svc.repo.UpdatePhaseAndProgress(
				stepCtx,
				payload.AuditID,
				domain.AuditPhaseLighthouse,
				cp.PagesCrawled,
				cp.PagesCrawled,
				prior.LighthouseTotal, prior.LighthouseCompleted, prior.LighthouseFailed,
			); uErr != nil {
				return nil, uErr
			}
			emitter.emit(
				true,
				domain.AuditStatusRunning,
				domain.AuditPhaseLighthouse,
				cp.PagesCrawled,
				cp.PagesCrawled,
				prior.LighthouseCompleted, prior.LighthouseFailed, prior.LighthouseTotal,
				nil, nil, nil,
			)
			return json.RawMessage(`{"skipped":true}`), nil
		}

		if uErr := j.svc.repo.UpdatePhaseAndProgress(
			stepCtx,
			payload.AuditID,
			domain.AuditPhaseLighthouse,
			cp.PagesCrawled,
			cp.PagesCrawled,
			prior.LighthouseTotal, prior.LighthouseCompleted, prior.LighthouseFailed,
		); uErr != nil {
			return nil, uErr
		}
		emitter.emit(
			true,
			domain.AuditStatusRunning,
			domain.AuditPhaseLighthouse,
			cp.PagesCrawled,
			cp.PagesCrawled,
			prior.LighthouseCompleted, prior.LighthouseFailed, prior.LighthouseTotal,
			nil, nil, nil,
		)
		if err := j.svc.lighthouse.RunPhase(stepCtx, domain.LighthousePhaseInput{
			AuditID:      payload.AuditID,
			ProjectID:    payload.ProjectID,
			JobID:        &jobSnap.ID,
			StartURL:     startURL,
			Config:       cfg,
			PagesCrawled: cp.PagesCrawled,
			StepRecorder: func(runCtx context.Context, stepKey string, isPaid bool, fn func(context.Context) (json.RawMessage, error)) (json.RawMessage, bool, error) {
				kind := jobs.StepKindGeneral
				if isPaid {
					kind = jobs.StepKindPaidSubmission
				}
				res, rErr := exec.RecordIdempotentStep(runCtx, jobs.StepOptions{
					Key:        stepKey,
					Kind:       kind,
					MaxRetries: 0,
				}, fn)
				return res.Output, res.Replayed, rErr
			},
			OnProgress: func(lhTotal, lhCompleted, lhFailed int) {
				emitter.emit(
					true,
					domain.AuditStatusRunning,
					domain.AuditPhaseLighthouse,
					cp.PagesCrawled,
					cp.PagesCrawled,
					lhCompleted, lhFailed, lhTotal,
					nil, nil, nil,
				)
				_ = exec.PublishProgress(stepCtx, jobs.ProgressUpdate{
					Phase:     string(domain.AuditPhaseLighthouse),
					Completed: lhCompleted + lhFailed,
					Total:     lhTotal,
				})
			},
		}); err != nil {
			return nil, err
		}
		raw, mErr := json.Marshal(map[string]any{
			"skipped":  false,
			"provider": j.svc.lighthouse.ProviderName(),
		})
		return json.RawMessage(raw), mErr
	})
	if err != nil {
		return handleErr(domain.AuditPhaseLighthouse, err)
	}

	if cancelled, err := j.isCancelled(ctx, exec, payload.ProjectID, payload.AuditID); err != nil {
		return handleErr(domain.AuditPhaseFinalizing, err)
	} else if cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}

	// --- Phase 4: Finalize (Cross-Page Checks, Ext Analyzer, Link Cache, Temp Purge) ---
	currentPhase = domain.AuditPhaseFinalizing
	_ = exec.EnterFinalizing(ctx)
	_, err = exec.RecordIdempotentStep(ctx, jobs.StepOptions{
		Key:        "phase4:finalize",
		Kind:       jobs.StepKindFinalize,
		MaxRetries: auditStepMaxRetries,
	}, func(stepCtx context.Context) (json.RawMessage, error) {
		lhCompleted, lhFailed, lhTotal := 0, 0, 0
		if cur, gErr := j.svc.repo.GetAudit(stepCtx, payload.ProjectID, payload.AuditID); gErr == nil {
			lhCompleted = cur.LighthouseCompleted
			lhFailed = cur.LighthouseFailed
			lhTotal = cur.LighthouseTotal
		}
		emitter.emit(
			true,
			domain.AuditStatusRunning,
			domain.AuditPhaseFinalizing,
			cp.PagesCrawled,
			cp.PagesCrawled,
			lhCompleted, lhFailed, lhTotal,
			nil, nil, nil,
		)
		if fErr := RunFinalizePhase(stepCtx, FinalizeInput{
			AuditID:        payload.AuditID,
			ProjectID:      payload.ProjectID,
			JobID:          &jobSnap.ID,
			StartURL:       startURL,
			Config:         cfg,
			PagesCrawled:   cp.PagesCrawled,
			CrawlCompleted: cp.CrawlCompleted,
			StopIssueType:  cp.StopIssueType,
			StopDetails:    cp.StopDetails,
			Repo:           j.svc.repo,
			Cache:          j.svc.cache,
			Registry:       j.svc.currentRegistry(),
			Broker:         j.svc.broker,
			ProjectDomain:  projectDomain,
			ProjectLocale:  projectLocale,
			Logger:         j.svc.logger,
		}); fErr != nil {
			return nil, fErr
		}
		return json.RawMessage(`{"completed":true}`), nil
	})
	if err != nil {
		return handleErr(domain.AuditPhaseFinalizing, err)
	}

	// Re-check cancellation before reporting job success so an in-flight cancel never shows completed.
	if cancelled, cErr := j.isCancelled(ctx, exec, payload.ProjectID, payload.AuditID); cErr == nil && cancelled {
		return jobs.Outcome{}, jobs.NonRetryable(errAuditCancelled)
	}

	summaryBytes, _ := json.Marshal(map[string]any{
		"audit_id":      payload.AuditID.String(),
		"pages_crawled": cp.PagesCrawled,
	})
	return jobs.Outcome{
		Status:  jobs.StatusCompleted,
		Summary: json.RawMessage(summaryBytes),
	}, nil
}

func (j *SiteAuditJob) isCancelled(ctx context.Context, exec *jobs.Execution, projectID, auditID uuid.UUID) (bool, error) {
	if exec != nil {
		if req, err := exec.IsCancelRequested(ctx); err == nil && req {
			return true, nil
		}
	}
	cur, err := j.svc.repo.GetAudit(ctx, projectID, auditID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	return cur.Status == domain.AuditStatusCancelled, nil
}

func loadAuditCheckpoint(raw json.RawMessage) auditJobCheckpoint {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
		return auditJobCheckpoint{}
	}
	var cp auditJobCheckpoint
	if err := json.Unmarshal(trimmed, &cp); err != nil {
		return auditJobCheckpoint{}
	}
	return cp
}

func isAuditNonRetryable(err error) bool {
	return errors.Is(err, domain.ErrBlockedTarget) ||
		errors.Is(err, domain.ErrValidation) ||
		errors.Is(err, domain.ErrNotFound) ||
		errors.Is(err, domain.ErrPaidStepUncertain) ||
		errors.Is(err, domain.ErrStepRetriesExhausted) ||
		errors.Is(err, errThrottleCheckpointFailed) ||
		errors.Is(err, errAuditCancelled)
}

func classifyAuditErrorCode(err error) domain.AuditErrorCode {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, errAuditCancelled):
		return domain.AuditErrorCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return domain.AuditErrorStepTimeout
	case errors.Is(err, errThrottleCheckpointFailed):
		return domain.AuditErrorDBError
	case errors.Is(err, domain.ErrBlockedTarget), errors.Is(err, domain.ErrValidation):
		return domain.AuditErrorWorkflowInternal
	default:
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			return domain.AuditErrorDBError
		}
		return domain.AuditErrorUnknown
	}
}
