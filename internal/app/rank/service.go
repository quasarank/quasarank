package rank

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// Service is the rank tracking application surface (Spec 3.5).
type Service interface {
	ListConfigs(ctx context.Context, projectID uuid.UUID) ([]ConfigSummary, error)
	GetConfig(ctx context.Context, projectID, configID uuid.UUID) (Config, error)
	CreateConfig(ctx context.Context, projectID uuid.UUID, req CreateConfigRequest) (Config, error)
	UpdateConfig(ctx context.Context, projectID, configID uuid.UUID, req UpdateConfigRequest) (Config, error)
	ArchiveConfig(ctx context.Context, projectID, configID uuid.UUID) error
	DeleteConfig(ctx context.Context, projectID, configID uuid.UUID) error

	ListKeywords(ctx context.Context, projectID, configID uuid.UUID) ([]Keyword, error)
	AddKeywords(ctx context.Context, projectID, configID uuid.UUID, req AddKeywordsRequest) (AddKeywordsResult, error)
	RemoveKeywords(ctx context.Context, projectID, configID uuid.UUID, keywordIDs []uuid.UUID) (RemoveKeywordsResult, error)
	SetKeywordsPinned(ctx context.Context, projectID, configID uuid.UUID, keywordIDs []uuid.UUID, pinned bool) (int, error)
	RefreshMetrics(ctx context.Context, projectID, configID uuid.UUID, req RefreshMetricsRequest) (RefreshMetricsResult, error)

	EstimateCost(ctx context.Context, projectID, configID uuid.UUID, req EstimateRequest) (CostEstimate, error)
	ReconcileActiveRun(ctx context.Context, configID uuid.UUID) error
	TriggerRun(ctx context.Context, projectID, configID uuid.UUID, req TriggerRunRequest) (TriggerRunResult, error)
	GetLatestRun(ctx context.Context, projectID, configID uuid.UUID) (*RunStatus, error)
	ListRuns(ctx context.Context, projectID, configID uuid.UUID, limit int) ([]RunStatus, error)

	GetLatestResults(ctx context.Context, projectID, configID uuid.UUID, comparePeriod string) (LatestResultsResponse, error)
	GetKeywordHistory(ctx context.Context, projectID, configID, keywordID uuid.UUID, sinceDays int) ([]KeywordHistoryPoint, error)
	GetConfigTrend(ctx context.Context, projectID, configID uuid.UUID, device string, sinceDays int) ([]ConfigTrendPoint, error)
	GetPositionMatrix(ctx context.Context, projectID, configID uuid.UUID, device string, runLimit int, trackingKeywordID *uuid.UUID) (PositionMatrixResponse, error)
}

// ServiceOptions wires the service's consumer ports (ports.go) and injectable clock,
// random source and logger.
type ServiceOptions struct {
	Repo         Repository
	Projects     ProjectReader
	MetricsCache MetricsCache
	Metrics      MetricsRefresher
	SERP         SERPGateway
	Budget       BudgetReader
	Jobs         JobEnqueuer
	Schedules    ScheduleStore
	Clock        func() time.Time
	// RandIntn returns a value in [0, n). It runs only when a schedule row is created
	// without a caller-supplied schedule_time or any stored time to reuse (D23), and
	// when a switch to weekly finds no weekday to reuse (one RandIntn(7) draw).
	RandIntn func(int) int
	Logger   *slog.Logger
}

type service struct {
	repo         Repository
	projects     ProjectReader
	metricsCache MetricsCache
	metrics      MetricsRefresher
	serp         SERPGateway
	budget       BudgetReader
	jobs         JobEnqueuer
	schedules    ScheduleStore
	clock        func() time.Time
	randIntn     func(int) int
	logger       *slog.Logger
}

func newService(opts ServiceOptions) *service {
	s := &service{
		repo:         opts.Repo,
		projects:     opts.Projects,
		metricsCache: opts.MetricsCache,
		metrics:      opts.Metrics,
		serp:         opts.SERP,
		budget:       opts.Budget,
		jobs:         opts.Jobs,
		schedules:    opts.Schedules,
		clock:        opts.Clock,
		randIntn:     opts.RandIntn,
		logger:       opts.Logger,
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.randIntn == nil {
		s.randIntn = rand.IntN
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	return s
}

func (s *service) now() time.Time {
	return s.clock().UTC()
}

// CreateConfigRequest creates (or reactivates) a tracker. Nil fields take the market
// defaults of the project and the locked defaults of Surface (D24); an empty Surface
// means SurfaceUI.
type CreateConfigRequest struct {
	Domain           string        `json:"domain"`
	CountryCode      *string       `json:"country_code,omitempty"`
	LocationCode     *int          `json:"location_code,omitempty"`
	LanguageCode     *string       `json:"language_code,omitempty"`
	LocationName     *string       `json:"location_name,omitempty"`
	Devices          *string       `json:"devices,omitempty"`
	SERPDepth        *int          `json:"serp_depth,omitempty"`
	ScheduleInterval *string       `json:"schedule_interval,omitempty"`
	ScheduleTime     *ScheduleTime `json:"schedule_time,omitempty"`
	Surface          Surface       `json:"-"`
}

// UpdateConfigRequest patches a tracker; nil fields stay unchanged. An empty
// LocationName clears the sub-national target. IsActive false archives the tracker and
// true reactivates it.
type UpdateConfigRequest struct {
	Domain           *string       `json:"domain,omitempty"`
	CountryCode      *string       `json:"country_code,omitempty"`
	LocationCode     *int          `json:"location_code,omitempty"`
	LanguageCode     *string       `json:"language_code,omitempty"`
	LocationName     *string       `json:"location_name,omitempty"`
	Devices          *string       `json:"devices,omitempty"`
	SERPDepth        *int          `json:"serp_depth,omitempty"`
	ScheduleInterval *string       `json:"schedule_interval,omitempty"`
	ScheduleTime     *ScheduleTime `json:"schedule_time,omitempty"`
	IsActive         *bool         `json:"is_active,omitempty"`
}

// ---------------------------------------------------------------------------
// Configs
// ---------------------------------------------------------------------------

// ListConfigs returns the active configs oldest first, with the project's own domain first.
func (s *service) ListConfigs(ctx context.Context, projectID uuid.UUID) ([]ConfigSummary, error) {
	project, err := s.projects.Get(ctx, projectID, false)
	if err != nil {
		return nil, err
	}
	configs, err := s.repo.ListActiveConfigs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if project.Domain == nil {
		return configs, nil
	}
	own, err := projects.NormalizeDomain(*project.Domain)
	if err != nil {
		return configs, nil
	}
	slices.SortStableFunc(configs, func(a, b ConfigSummary) int {
		switch aOwn, bOwn := a.Domain == own, b.Domain == own; {
		case aOwn && !bOwn:
			return -1
		case bOwn && !aOwn:
			return 1
		}
		return 0
	})
	return configs, nil
}

// GetConfig returns the project-scoped config, archived rows included.
func (s *service) GetConfig(ctx context.Context, projectID, configID uuid.UUID) (Config, error) {
	return s.repo.GetConfig(ctx, projectID, configID)
}

// CreateConfig validates, probes and stores a tracker, then syncs its schedule. An
// archived tracker with the same tuple is reactivated instead.
func (s *service) CreateConfig(ctx context.Context, projectID uuid.UUID, req CreateConfigRequest) (Config, error) {
	project, err := s.projects.Get(ctx, projectID, false)
	if err != nil {
		return Config{}, err
	}
	devices, depth, interval, err := surfaceDefaults(req.Surface)
	if err != nil {
		return Config{}, err
	}

	rawDomain := strings.TrimSpace(req.Domain)
	if rawDomain == "" && req.Surface == SurfaceMCP {
		if project.Domain == nil || strings.TrimSpace(*project.Domain) == "" {
			return Config{}, fmt.Errorf("%w: domain is required because the project has no domain configured", domain.ErrValidation)
		}
		rawDomain = *project.Domain
	}
	if rawDomain == "" {
		return Config{}, fmt.Errorf("%w: domain is required", domain.ErrValidation)
	}
	dom, err := projects.NormalizeDomain(rawDomain)
	if err != nil {
		return Config{}, err
	}

	country, location, lang, err := ResolveConfigMarket(project, req.CountryCode, req.LocationCode, req.LanguageCode)
	if err != nil {
		return Config{}, err
	}
	locationName, err := normalizeLocationName(req.LocationName)
	if err != nil {
		return Config{}, err
	}
	if req.Devices != nil {
		devices = *req.Devices
	}
	if req.SERPDepth != nil {
		depth = *req.SERPDepth
	}
	if req.ScheduleInterval != nil {
		interval = *req.ScheduleInterval
	}
	if err := validateTrackerSettings(devices, depth, interval, req.ScheduleTime); err != nil {
		return Config{}, err
	}

	if locationName != nil {
		if err := s.probeLocation(ctx, projectID, *locationName, lang); err != nil {
			return Config{}, err
		}
	}

	now := s.now()
	stored, reactivated, err := s.repo.InsertOrReactivateConfig(ctx, Config{
		ProjectID:        projectID,
		Domain:           dom,
		CountryCode:      country,
		LocationCode:     location,
		LanguageCode:     lang,
		LocationName:     locationName,
		Devices:          devices,
		SERPDepth:        depth,
		ScheduleInterval: interval,
		ScheduleTimezone: scheduleTimezone(req.ScheduleTime),
		IsActive:         true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, MaxConfigsPerProject)
	if err != nil {
		return Config{}, err
	}

	synced, err := s.syncSchedule(ctx, stored, req.ScheduleTime)
	if err != nil {
		if !reactivated {
			if delErr := s.repo.DeleteConfig(ctx, projectID, stored.ID); delErr != nil {
				s.logger.Warn("rank: rollback of unscheduled config failed", "config_id", stored.ID, "error", delErr)
			}
		}
		return Config{}, err
	}
	return synced, nil
}

// UpdateConfig patches a tracker. It re-probes a sub-national target only when the
// location name, location code or language changed (D12), and touches the schedule
// only when its cron, timezone or name changes (D23).
func (s *service) UpdateConfig(ctx context.Context, projectID, configID uuid.UUID, req UpdateConfigRequest) (Config, error) {
	cur, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return Config{}, err
	}
	next := cur

	if req.Domain != nil {
		dom, err := projects.NormalizeDomain(*req.Domain)
		if err != nil {
			return Config{}, err
		}
		next.Domain = dom
	}
	if req.CountryCode != nil || req.LocationCode != nil || req.LanguageCode != nil {
		project, err := s.projects.Get(ctx, projectID, false)
		if err != nil {
			return Config{}, err
		}
		location := req.LocationCode
		if req.CountryCode == nil && location == nil {
			location = &cur.LocationCode
		}
		next.CountryCode, next.LocationCode, next.LanguageCode, err = ResolveConfigMarket(project, req.CountryCode, location, req.LanguageCode)
		if err != nil {
			return Config{}, err
		}
	}
	if req.LocationName != nil {
		if next.LocationName, err = normalizeLocationName(req.LocationName); err != nil {
			return Config{}, err
		}
	}
	if req.Devices != nil {
		next.Devices = *req.Devices
	}
	if req.SERPDepth != nil {
		next.SERPDepth = *req.SERPDepth
	}
	if req.ScheduleInterval != nil {
		next.ScheduleInterval = *req.ScheduleInterval
	}
	if req.ScheduleTime != nil {
		next.ScheduleTimezone = scheduleTimezone(req.ScheduleTime)
	}
	if err := validateTrackerSettings(next.Devices, next.SERPDepth, next.ScheduleInterval, req.ScheduleTime); err != nil {
		return Config{}, err
	}

	if next.LocationName != nil && (!equalStringPtr(cur.LocationName, next.LocationName) ||
		cur.LocationCode != next.LocationCode || cur.LanguageCode != next.LanguageCode) {
		if err := s.probeLocation(ctx, projectID, *next.LocationName, next.LanguageCode); err != nil {
			return Config{}, err
		}
	}

	reactivate := req.IsActive != nil && *req.IsActive && !cur.IsActive
	if reactivate {
		active, err := s.repo.CountActiveConfigs(ctx, projectID)
		if err != nil {
			return Config{}, err
		}
		if active >= MaxConfigsPerProject {
			return Config{}, fmt.Errorf("%w: project already has %d active rank trackers (max %d)", domain.ErrValidation, active, MaxConfigsPerProject)
		}
	}

	next.UpdatedAt = s.now()
	stored, err := s.repo.UpdateConfig(ctx, next)
	if err != nil {
		return Config{}, err
	}
	if reactivate {
		if stored, _, err = s.repo.InsertOrReactivateConfig(ctx, stored, MaxConfigsPerProject); err != nil {
			return Config{}, err
		}
	}
	if stored, err = s.syncSchedule(ctx, stored, req.ScheduleTime); err != nil {
		return Config{}, err
	}
	if req.IsActive != nil && !*req.IsActive && stored.IsActive {
		if err := s.repo.ArchiveConfig(ctx, projectID, configID); err != nil {
			return Config{}, err
		}
		return s.repo.GetConfig(ctx, projectID, configID)
	}
	return stored, nil
}

// ArchiveConfig deactivates the tracker and disables its schedule, keeping keywords and
// snapshots.
func (s *service) ArchiveConfig(ctx context.Context, projectID, configID uuid.UUID) error {
	if _, err := s.repo.GetConfig(ctx, projectID, configID); err != nil {
		return err
	}
	return s.repo.ArchiveConfig(ctx, projectID, configID)
}

// DeleteConfig permanently deletes the tracker, its keywords, runs, snapshots and schedule.
func (s *service) DeleteConfig(ctx context.Context, projectID, configID uuid.UUID) error {
	if _, err := s.repo.GetConfig(ctx, projectID, configID); err != nil {
		return err
	}
	return s.repo.DeleteConfig(ctx, projectID, configID)
}

// probeLocation validates a sub-national SERP target with the free sandbox probe, which
// fails open on outages. Vendor calls run under the project's budget context.
func (s *service) probeLocation(ctx context.Context, projectID uuid.UUID, locationName, languageCode string) error {
	if s.serp == nil {
		return nil
	}
	err := s.serp.ProbeSERPLocation(external.WithProjectID(ctx, projectID), locationName, languageCode)
	if err != nil && errors.Is(err, domain.ErrValidation) {
		return fmt.Errorf("%w; look up a supported location_name with search_serp_locations", err)
	}
	return err
}

// surfaceDefaults returns the locked create defaults of a surface (D24).
func surfaceDefaults(surface Surface) (devices string, depth int, interval string, err error) {
	switch surface {
	case SurfaceUI, "":
		return DevicesBoth, 20, IntervalWeekly, nil
	case SurfaceMCP:
		return DeviceMobile, 40, IntervalManual, nil
	}
	return "", 0, "", fmt.Errorf("%w: unknown surface %q", domain.ErrValidation, surface)
}

func validateTrackerSettings(devices string, depth int, interval string, st *ScheduleTime) error {
	if DevicesFor(devices) == nil {
		return fmt.Errorf("%w: devices must be one of desktop, mobile or both, got %q", domain.ErrValidation, devices)
	}
	if err := ValidateSERPDepth(depth); err != nil {
		return err
	}
	return ValidateScheduleTime(interval, st)
}

// normalizeLocationName trims a sub-national SERP target; empty means none.
func normalizeLocationName(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	name := strings.TrimSpace(domain.SanitizeNUL(*raw))
	if name == "" {
		return nil, nil
	}
	if n := utf8.RuneCountInString(name); n > 200 {
		return nil, fmt.Errorf("%w: location_name must be at most 200 characters, got %d", domain.ErrValidation, n)
	}
	return &name, nil
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
