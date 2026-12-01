package aivis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	defaultLLMGenerateMaxTokens = 2000

	intervalSecondsDaily   = 86400
	intervalSecondsWeekly  = 604800
	intervalSecondsMonthly = 2592000
)

func mapExternalError(err error) error {
	if err == nil {
		return nil
	}
	var aiErr *AiVisibilityError
	if errors.As(err, &aiErr) {
		return err
	}
	switch {
	case errors.Is(err, domain.ErrExternalNotConfigured):
		return ErrProviderNotConfigured(err.Error())
	case errors.Is(err, domain.ErrBudgetExceeded):
		return ErrCostLimitExceeded(err.Error())
	case errors.Is(err, domain.ErrInvalidModelName):
		return ErrInvalidModelName(err.Error())
	default:
		return err
	}
}

// --- ProjectContextReader adapter ---

type projectContextReaderAdapter struct {
	projectsSvc *projects.Service
	ctxSvc      *projctx.Service
}

// NewProjectContextReaderAdapter adapts *projects.Service and *projctx.Service into aivis.ProjectContextReader.
func NewProjectContextReaderAdapter(projectsSvc *projects.Service, ctxSvc *projctx.Service) ProjectContextReader {
	return &projectContextReaderAdapter{
		projectsSvc: projectsSvc,
		ctxSvc:      ctxSvc,
	}
}

func (a *projectContextReaderAdapter) GetProject(ctx context.Context, projectID uuid.UUID) (ProjectMeta, error) {
	if a == nil || a.projectsSvc == nil {
		return ProjectMeta{}, fmt.Errorf("%w: projects service is not initialized", domain.ErrValidation)
	}
	p, err := a.projectsSvc.Get(ctx, projectID, false)
	if err != nil {
		return ProjectMeta{}, err
	}
	return ProjectMeta{
		ID:                 p.ID,
		Name:               p.Name,
		BrandName:          p.BrandName,
		Domain:             p.Domain,
		DefaultCountry:     p.DefaultCountry,
		LocationCode:       p.LocationCode,
		DefaultLanguage:    p.DefaultLanguage,
		AIResearchKeywords: p.AIResearchKeywords,
	}, nil
}

func (a *projectContextReaderAdapter) ListSections(ctx context.Context, projectID uuid.UUID) ([]ProjectSection, error) {
	if a == nil || a.ctxSvc == nil {
		return []ProjectSection{}, nil
	}
	pc, err := a.ctxSvc.GetContext(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectSection, 0, len(pc.Sections)+len(pc.CustomSections))
	for _, s := range pc.Sections {
		var titlePtr *string
		if lbl, ok := projctx.CanonicalSectionLabels[s.Key]; ok && lbl != "" {
			titleCopy := lbl
			titlePtr = &titleCopy
		}
		out = append(out, ProjectSection{
			Key:     s.Key,
			Title:   titlePtr,
			Content: s.Content,
		})
	}
	for _, cs := range pc.CustomSections {
		out = append(out, ProjectSection{
			Key:     projctx.CustomSectionKeyPrefix + cs.Slug,
			Title:   cs.Title,
			Content: cs.Content,
		})
	}
	return out, nil
}

func (a *projectContextReaderAdapter) ListCompetitors(ctx context.Context, projectID uuid.UUID) ([]ProjectCompetitor, error) {
	if a == nil || a.ctxSvc == nil {
		return []ProjectCompetitor{}, nil
	}
	pc, err := a.ctxSvc.GetContext(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectCompetitor, 0, len(pc.Competitors))
	for _, c := range pc.Competitors {
		out = append(out, ProjectCompetitor{
			Domain: c.Domain,
			Name:   c.Name,
			Notes:  c.Notes,
		})
	}
	return out, nil
}

func (a *projectContextReaderAdapter) GetBusinessOverview(ctx context.Context, projectID uuid.UUID) (string, error) {
	if a == nil || a.ctxSvc == nil {
		return "", nil
	}
	pc, err := a.ctxSvc.GetContext(ctx, projectID)
	if err != nil {
		return "", err
	}
	for _, s := range pc.Sections {
		if s.Key == projctx.SectionBusinessOverview {
			return s.Content, nil
		}
	}
	return "", nil
}

func (a *projectContextReaderAdapter) ListResearchKeywords(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	meta, err := a.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if meta.AIResearchKeywords == nil {
		return []string{}, nil
	}
	lines := strings.Split(domain.SanitizeNUL(*meta.AIResearchKeywords), "\n")
	kws := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		kws = append(kws, trimmed)
	}
	return kws, nil
}

func (a *projectContextReaderAdapter) ReplaceResearchKeywords(ctx context.Context, projectID uuid.UUID, keywords []string) error {
	if a == nil || a.projectsSvc == nil {
		return fmt.Errorf("%w: projects service is not initialized", domain.ErrValidation)
	}
	cleaned := make([]string, 0, len(keywords))
	for _, raw := range keywords {
		item := strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(domain.SanitizeNUL(raw)))
		if item == "" {
			continue
		}
		cleaned = append(cleaned, item)
	}
	opt := projects.OptionalStringNull()
	if len(cleaned) > 0 {
		opt = projects.OptionalStringValue(strings.Join(cleaned, "\n"))
	}
	_, err := a.projectsSvc.Update(ctx, projectID, projects.ProjectUpdate{
		AIResearchKeywords: opt,
	})
	return err
}

// --- WebsiteTrackingSeeder adapter ---

type websiteTrackingSeederAdapter struct {
	cfg    *ConfigService
	logger *slog.Logger
}

var _ projctx.WebsiteTrackingSeeder = (*websiteTrackingSeederAdapter)(nil)

// NewWebsiteTrackingSeederAdapter adapts *ConfigService into projctx.WebsiteTrackingSeeder.
func NewWebsiteTrackingSeederAdapter(cfg *ConfigService, logger *slog.Logger) projctx.WebsiteTrackingSeeder {
	if logger == nil {
		logger = slog.Default()
	}
	return &websiteTrackingSeederAdapter{
		cfg:    cfg,
		logger: logger,
	}
}

func (a *websiteTrackingSeederAdapter) PrepareAndWriteSeededTracker(
	ctx context.Context,
	project projects.Project,
	topics []projctx.SuggestedTopicDraft,
) (bool, error) {
	if a == nil || a.cfg == nil {
		return false, fmt.Errorf("%w: AI visibility config service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	meta := ProjectMeta{
		ID:                 project.ID,
		Name:               project.Name,
		BrandName:          project.BrandName,
		Domain:             project.Domain,
		DefaultCountry:     project.DefaultCountry,
		LocationCode:       project.LocationCode,
		DefaultLanguage:    project.DefaultLanguage,
		AIResearchKeywords: project.AIResearchKeywords,
	}
	seeded := make([]SeededTopic, 0, len(topics))
	for _, t := range topics {
		prompts := make([]string, len(t.Prompts))
		copy(prompts, t.Prompts)
		seeded = append(seeded, SeededTopic{
			Name:    t.Name,
			Prompts: prompts,
		})
	}
	return a.cfg.PrepareAndWriteSeededTracker(ctx, meta, seeded)
}

func (a *websiteTrackingSeederAdapter) StartSeededBaselineRun(ctx context.Context, projectID uuid.UUID) {
	if a == nil || a.cfg == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := a.cfg.StartSeededBaselineRun(ctx, projectID, true); err != nil {
		logger := a.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.WarnContext(ctx, "aivis: failed to start seeded baseline run",
			"project_id", projectID.String(),
			"error", err,
		)
	}
}

// --- WebsiteResearcher adapter ---

type websiteResearcherAdapter struct {
	ws *projctx.WebsiteService
}

var _ WebsiteResearcher = (*websiteResearcherAdapter)(nil)

// NewWebsiteResearcherAdapter adapts *projctx.WebsiteService into aivis.WebsiteResearcher.
func NewWebsiteResearcherAdapter(ws *projctx.WebsiteService) WebsiteResearcher {
	return &websiteResearcherAdapter{ws: ws}
}

func (a *websiteResearcherAdapter) Research(
	ctx context.Context,
	projectID uuid.UUID,
	website string,
	opts WebsiteResearchOptions,
) (WebsiteResearchDraft, error) {
	if a == nil || a.ws == nil {
		return WebsiteResearchDraft{}, ErrProviderNotConfigured("website research service is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := a.ws.Research(ctx, projectID, website, projctx.ResearchWebsiteOptions{
		PromptSavedTopics: opts.PromptSavedTopics,
		EstimateOnly:      opts.EstimateOnly,
		MaxCostUSD:        opts.MaxCostUSD,
	})
	if err != nil {
		return WebsiteResearchDraft{}, mapExternalError(err)
	}

	competitors := make([]WebsiteResearchCompetitor, 0, len(res.Competitors))
	for _, c := range res.Competitors {
		competitors = append(competitors, WebsiteResearchCompetitor{
			Name:      c.Name,
			Domain:    c.Domain,
			Notes:     c.Notes,
			SourceURL: c.SourceURL,
		})
	}
	topics := make([]SeededTopic, 0, len(res.SuggestedTopics))
	for _, t := range res.SuggestedTopics {
		prompts := make([]string, len(t.Prompts))
		copy(prompts, t.Prompts)
		topics = append(topics, SeededTopic{
			Name:    t.Name,
			Prompts: prompts,
		})
	}
	kws := make([]string, len(res.SuggestedKeywords))
	copy(kws, res.SuggestedKeywords)

	return WebsiteResearchDraft{
		Name:                res.Name,
		Domain:              res.Domain,
		Overview:            res.Overview,
		Competitors:         competitors,
		PreserveCompetitors: res.PreserveCompetitors,
		SuggestedTopics:     topics,
		SuggestedKeywords:   kws,
	}, nil
}

// --- ScheduleSyncer adapter ---

type scheduleSyncerAdapter struct {
	jobsRepo *jobs.Repository
	now      func() time.Time
}

// NewScheduleSyncerAdapter adapts *jobs.Repository into aivis.ScheduleSyncer.
func NewScheduleSyncerAdapter(jobsRepo *jobs.Repository) ScheduleSyncer {
	return NewScheduleSyncerAdapterWithClock(jobsRepo, nil)
}

// NewScheduleSyncerAdapterWithClock adapts *jobs.Repository into aivis.ScheduleSyncer using clock (defaults to time.Now).
func NewScheduleSyncerAdapterWithClock(jobsRepo *jobs.Repository, clock func() time.Time) ScheduleSyncer {
	if clock == nil {
		clock = time.Now
	}
	return &scheduleSyncerAdapter{jobsRepo: jobsRepo, now: clock}
}

func (a *scheduleSyncerAdapter) nowUTC() time.Time {
	if a != nil && a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func scheduleIntervalSeconds(interval ScheduleInterval) (int, error) {
	switch interval {
	case ScheduleIntervalDaily:
		return intervalSecondsDaily, nil
	case ScheduleIntervalWeekly:
		return intervalSecondsWeekly, nil
	case ScheduleIntervalMonthly:
		return intervalSecondsMonthly, nil
	default:
		return 0, fmt.Errorf("%w: invalid schedule_interval %q", domain.ErrValidation, interval)
	}
}

func validateScheduleTime(st *ScheduleTime) (string, error) {
	if st == nil {
		return "UTC", nil
	}
	if st.Hour < 0 || st.Hour > 23 {
		return "", fmt.Errorf("%w: schedule_time.hour must be 0..23", domain.ErrValidation)
	}
	if st.Minute < 0 || st.Minute > 59 {
		return "", fmt.Errorf("%w: schedule_time.minute must be 0..59", domain.ErrValidation)
	}
	if st.Weekday != nil && (*st.Weekday < 0 || *st.Weekday > 6) {
		return "", fmt.Errorf("%w: schedule_time.weekday must be 0..6", domain.ErrValidation)
	}
	tz := strings.TrimSpace(domain.SanitizeNUL(st.TimeZone))
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "", fmt.Errorf("%w: invalid schedule_time timezone %q", domain.ErrValidation, tz)
	}
	return tz, nil
}

func buildScheduleSpec(interval ScheduleInterval, st *ScheduleTime) (kind string, cronExpr *string, intervalSec *int, tz string, err error) {
	if !IsValidScheduleInterval(interval) {
		return "", nil, nil, "", fmt.Errorf("%w: invalid schedule_interval %q", domain.ErrValidation, interval)
	}
	tz, err = validateScheduleTime(st)
	if err != nil {
		return "", nil, nil, "", err
	}

	if st != nil && (interval == ScheduleIntervalDaily || interval == ScheduleIntervalWeekly) {
		var expr string
		if interval == ScheduleIntervalDaily {
			expr = fmt.Sprintf("%d %d * * *", st.Minute, st.Hour)
		} else {
			weekday := 1 // Default Monday when omitted on weekly cron.
			if st.Weekday != nil {
				weekday = *st.Weekday
			}
			expr = fmt.Sprintf("%d %d * * %d", st.Minute, st.Hour, weekday)
		}
		if err := jobs.ValidateCronExpr(expr); err != nil {
			return "", nil, nil, "", err
		}
		return jobs.ScheduleKindCron, &expr, nil, tz, nil
	}

	sec, err := scheduleIntervalSeconds(interval)
	if err != nil {
		return "", nil, nil, "", err
	}
	return jobs.ScheduleKindInterval, nil, &sec, tz, nil
}

func (a *scheduleSyncerAdapter) UpsertTrackerSchedule(
	ctx context.Context,
	projectID, trackerID uuid.UUID,
	existingScheduleID *uuid.UUID,
	enabled bool,
	interval ScheduleInterval,
	scheduleTime *ScheduleTime,
	initialNextRunAt *time.Time,
) (uuid.UUID, *time.Time, error) {
	if a == nil || a.jobsRepo == nil {
		return uuid.Nil, nil, fmt.Errorf("%w: jobs repository is not initialized", domain.ErrValidation)
	}
	kind, cronExpr, intervalSec, tz, err := buildScheduleSpec(interval, scheduleTime)
	if err != nil {
		return uuid.Nil, nil, err
	}

	payloadBytes, err := json.Marshal(map[string]any{
		"project_id": projectID.String(),
		"tracker_id": trackerID.String(),
		"trigger":    RunTriggerScheduled,
	})
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("%w: marshal schedule payload: %v", domain.ErrValidation, err)
	}
	payloadRaw := json.RawMessage(payloadBytes)
	misfire := jobs.MisfirePolicyCoalesceOne

	var normalizedInitialNextRun *time.Time
	if initialNextRunAt != nil {
		t := initialNextRunAt.UTC()
		normalizedInitialNextRun = &t
	}

	if existingScheduleID != nil && *existingScheduleID != uuid.Nil {
		curSched, getErr := a.jobsRepo.GetSchedule(ctx, *existingScheduleID)
		if getErr == nil {
			var nextRunOverride *time.Time
			if enabled && !curSched.Enabled {
				if normalizedInitialNextRun != nil {
					nextRunOverride = normalizedInitialNextRun
				} else {
					now := a.nowUTC()
					if kind == jobs.ScheduleKindCron && cronExpr != nil {
						if next, nErr := jobs.NextCronTime(*cronExpr, tz, now); nErr == nil {
							nextRunOverride = &next
						}
					} else if intervalSec != nil {
						next := now.Add(time.Duration(*intervalSec) * time.Second)
						nextRunOverride = &next
					}
				}
			}

			updated, upErr := a.jobsRepo.UpdateSchedule(ctx, *existingScheduleID, jobs.UpdateScheduleInput{
				PayloadJSON:     &payloadRaw,
				ScheduleKind:    &kind,
				CronExpr:        cronExpr,
				IntervalSeconds: intervalSec,
				Timezone:        &tz,
				Enabled:         &enabled,
				MisfirePolicy:   &misfire,
				NextRunAt:       nextRunOverride,
			})
			if upErr != nil {
				return uuid.Nil, nil, upErr
			}
			if !enabled {
				return updated.ID, nil, nil
			}
			next := updated.NextRunAt.UTC()
			return updated.ID, &next, nil
		}
		if !errors.Is(getErr, domain.ErrNotFound) {
			return uuid.Nil, nil, getErr
		}
	}

	projCopy := projectID
	created, err := a.jobsRepo.CreateSchedule(ctx, jobs.CreateScheduleInput{
		ProjectID:       &projCopy,
		Name:            "AI Visibility Tracking",
		JobType:         JobTypeAIVisibility,
		PayloadJSON:     payloadRaw,
		ScheduleKind:    kind,
		CronExpr:        cronExpr,
		IntervalSeconds: intervalSec,
		Timezone:        tz,
		Enabled:         &enabled,
		MisfirePolicy:   misfire,
		NextRunAt:       normalizedInitialNextRun,
	})
	if err != nil {
		return uuid.Nil, nil, err
	}
	if !enabled {
		return created.ID, nil, nil
	}
	next := created.NextRunAt.UTC()
	return created.ID, &next, nil
}
