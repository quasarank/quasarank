package aivis

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// MaxPromptsCSVBytes caps uploaded CSV prompt imports at 1 MiB.
	MaxPromptsCSVBytes = 1 << 20

	// MaxGenerateSectionRunes bounds each project context section passed to GeneratePrompts.
	MaxGenerateSectionRunes = 3500

	// MaxGenerateExcludePrompts bounds the caller excludePrompts list on GeneratePrompts.
	MaxGenerateExcludePrompts = 10

	// MaxGeneratedPrompts caps the number of deduplicated prompts returned by GeneratePrompts.
	MaxGeneratedPrompts = 5

	// OrphanRunReconcileWindow is the grace duration before reconciling an active run with job_id IS NULL.
	OrphanRunReconcileWindow = 35 * time.Minute

	maxTrackerBrandNameRunes  = 120
	maxTrackerCompetitors     = 100
	defaultActivePollInterval = 5
	recentRunsLimit           = 10
)

// EngineCapability describes per-engine pricing, acquisition track, and unsupported project location codes.
type EngineCapability struct {
	Engine                   Engine  `json:"engine"`
	Track                    string  `json:"track"`
	ScheduledCostUSD         float64 `json:"scheduled_cost_usd"`
	LiveCostUSD              float64 `json:"live_cost_usd"`
	UnsupportedLocationCodes []int   `json:"unsupported_location_codes"`
}

// AllEngineCapabilities returns capabilities for all 6 AI visibility engines in canonical order.
func AllEngineCapabilities() []EngineCapability {
	engines := AllEngines()
	out := make([]EngineCapability, 0, len(engines))
	for _, eng := range engines {
		sched, live := engineUnitCosts(eng)
		out = append(out, EngineCapability{
			Engine:                   eng,
			Track:                    EngineTrack(eng),
			ScheduledCostUSD:         sched,
			LiveCostUSD:              live,
			UnsupportedLocationCodes: EngineUnsupportedLocationCodes(eng),
		})
	}
	return out
}

// PromptView is the transport-facing projection of a tracked prompt with branded classification.
type PromptView struct {
	ID               uuid.UUID  `json:"id"`
	Topic            string     `json:"topic"`
	Text             string     `json:"text"`
	Paused           bool       `json:"paused"`
	Branded          bool       `json:"branded"`
	ArchivedAt       *time.Time `json:"archived_at,omitempty"`
	ReplacesPromptID *uuid.UUID `json:"replaces_prompt_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// BrandView is the transport-facing projection of a resolved target or competitor brand.
type BrandView struct {
	Name     string   `json:"name"`
	Domain   string   `json:"domain"`
	Aliases  []string `json:"aliases,omitempty"`
	IsTarget bool     `json:"is_target"`
}

// TrackerState aggregates a project's tracker configuration, prompts, brands, capabilities, and recent runs.
type TrackerState struct {
	Configured         bool               `json:"configured"`
	Tracker            *Tracker           `json:"tracker"`
	Topics             []string           `json:"topics"`
	Prompts            []PromptView       `json:"prompts"`
	Brands             []BrandView        `json:"brands"`
	Engines            []Engine           `json:"engines"`
	Capabilities       []EngineCapability `json:"capabilities"`
	RecentRuns         []RunView          `json:"recent_runs"`
	ProviderConfigured bool               `json:"provider_configured"`
	NextStep           string             `json:"next_step,omitempty"`
}

// PromptPatchItem represents one prompt add or edit inside SaveTrackerInput or TrackerPatch.
type PromptPatchItem struct {
	ID     *uuid.UUID `json:"id,omitempty"`
	Text   string     `json:"text"`
	Topic  *string    `json:"topic,omitempty"`
	Paused *bool      `json:"paused,omitempty"`
}

// SaveTrackerInput carries partial or full tracker configuration and prompt mutation operations.
type SaveTrackerInput struct {
	TargetBrandName   *string              `json:"target_brand_name,omitempty"`
	ClearBrandName    bool                 `json:"-"`
	TargetBrandDomain *string              `json:"target_brand_domain,omitempty"`
	ClearBrandDomain  bool                 `json:"-"`
	BrandAliases      *[]string            `json:"brand_aliases,omitempty"`
	Competitors       *[]TrackerCompetitor `json:"competitors,omitempty"`
	Engines           []Engine             `json:"engines,omitempty"`
	CountryCode       *string              `json:"country_code,omitempty"`
	LocationCode      *int                 `json:"location_code,omitempty"`
	LanguageCode      *string              `json:"language_code,omitempty"`
	Prompts           []PromptPatchItem    `json:"prompts,omitempty"`
	ArchivePromptIDs  []uuid.UUID          `json:"archive_prompt_ids,omitempty"`
}

// SaveTrackerResult summarizes SaveTracker state and prompt mutation counters.
type SaveTrackerResult struct {
	State    TrackerState `json:"state"`
	Created  int          `json:"created"`
	Updated  int          `json:"updated"`
	Restored int          `json:"restored"`
	Skipped  int          `json:"skipped"`
	Archived int          `json:"archived"`
}

// GeneratePromptsInput carries parameters for LLM-generated prompt suggestions (stateless; saves nothing).
type GeneratePromptsInput struct {
	Topic          string   `json:"topic,omitempty"`
	ExcludePrompts []string `json:"exclude_prompts,omitempty"`
	LocationCode   int      `json:"location_code"`
	LanguageCode   string   `json:"language_code"`
	EstimateOnly   bool     `json:"estimate_only,omitempty"`
	MaxCostUSD     *float64 `json:"max_cost_usd,omitempty"`
}

// GeneratePromptsResult holds generated topic name, deduplicated prompts, and cost metadata.
type GeneratePromptsResult struct {
	Topic            string   `json:"topic"`
	Prompts          []string `json:"prompts"`
	EstimatedCostUSD float64  `json:"estimated_cost_usd,omitempty"`
	ActualCostUSD    float64  `json:"actual_cost_usd,omitempty"`
}

// CSVRowError records a 1-based CSV row validation failure returned by ImportPromptsCSV.
type CSVRowError struct {
	Row    int    `json:"row"`
	Reason string `json:"reason"`
}

// ImportPromptsResult reports atomic CSV import counts, any row validation errors, and refreshed state.
type ImportPromptsResult struct {
	Created  int           `json:"created"`
	Restored int           `json:"restored"`
	Skipped  int           `json:"skipped"`
	Errors   []CSVRowError `json:"errors,omitempty"`
	State    TrackerState  `json:"state"`
}

// SetScheduleInput updates recurring schedule enablement, interval, and optional wall-clock cron time.
type SetScheduleInput struct {
	Enabled          bool              `json:"enabled"`
	ScheduleInterval *ScheduleInterval `json:"schedule_interval,omitempty"`
	ScheduleTime     *ScheduleTime     `json:"schedule_time,omitempty"`
}

// SetScheduleResult returns refreshed tracker state and any auto-started first-enable baseline run.
type SetScheduleResult struct {
	State       TrackerState `json:"state"`
	BaselineRun *RunView     `json:"baseline_run"`
}

// TrackerPatch describes hypothetical tracker edits evaluated offline by EstimateCost.
type TrackerPatch struct {
	Engines          []Engine          `json:"engines,omitempty"`
	CountryCode      *string           `json:"country_code,omitempty"`
	LocationCode     *int              `json:"location_code,omitempty"`
	LanguageCode     *string           `json:"language_code,omitempty"`
	ScheduleInterval *ScheduleInterval `json:"schedule_interval,omitempty"`
	Prompts          []PromptPatchItem `json:"prompts,omitempty"`
	ArchivePromptIDs []uuid.UUID       `json:"archive_prompt_ids,omitempty"`
}

// EstimateCostInput configures an offline zero-egress cost projection.
type EstimateCostInput struct {
	ScheduleInterval *ScheduleInterval `json:"schedule_interval,omitempty"`
	Patch            *TrackerPatch     `json:"patch,omitempty"`
	PromptIDs        []uuid.UUID       `json:"prompt_ids,omitempty"`
}

// CostEstimate carries scheduled, immediate live, credit-equivalent, and monthly USD cost projections.
type CostEstimate struct {
	PromptCount       int              `json:"prompt_count"`
	EngineCount       int              `json:"engine_count"`
	Observations      int              `json:"observations"`
	ScheduledCostUSD  float64          `json:"scheduled_cost_usd"`
	RunNowCostUSD     float64          `json:"run_now_cost_usd"`
	CostCredits       int              `json:"cost_credits"`
	RunNowCostCredits int              `json:"run_now_cost_credits"`
	ScheduleInterval  ScheduleInterval `json:"schedule_interval"`
	ChecksPerMonth    int              `json:"checks_per_month"`
	MonthlyCostUSD    float64          `json:"monthly_cost_usd"`
	Currency          string           `json:"currency"`
	Warnings          []string         `json:"warnings"`
}

// RunCheckInput triggers an immediate manual AI visibility check guarded by max_cost_usd.
type RunCheckInput struct {
	MaxCostUSD float64     `json:"max_cost_usd"`
	PromptIDs  []uuid.UUID `json:"prompt_ids,omitempty"`
}

// RunCheckResult returns the queued run view and durable job ID.
type RunCheckResult struct {
	Run   RunView   `json:"run"`
	JobID uuid.UUID `json:"job_id"`
}

// AIVisibilityJobPayload is serialized into jobs.payload_json for ai_visibility_run jobs.
type AIVisibilityJobPayload struct {
	ProjectID uuid.UUID `json:"project_id"`
	TrackerID uuid.UUID `json:"tracker_id"`
	RunID     uuid.UUID `json:"run_id,omitempty"`
	Trigger   string    `json:"trigger"`
}

// ConfigServiceOptions wires consumer ports and dependencies for ConfigService.
type ConfigServiceOptions struct {
	Repo          Repository
	Projects      ProjectContextReader
	DataForSEO    DataForSEOAIClient
	LLM           RelevanceLLMClient
	Budget        BudgetChecker
	Schedules     ScheduleSyncer
	Jobs          JobEnqueuer
	JobLookup     JobLookup
	EvaluatorMode func() string
	Now           func() time.Time
}

// ConfigService orchestrates AI visibility tracker CRUD, immutable prompt versioning,
// LLM prompt suggestions, CSV import/export, offline cost estimation, schedule sync,
// manual/baseline run dispatch, active run reconciliation, and driver-free onboarding seeding.
type ConfigService struct {
	repo          Repository
	projects      ProjectContextReader
	dfs           DataForSEOAIClient
	llm           RelevanceLLMClient
	budget        BudgetChecker
	schedules     ScheduleSyncer
	jobs          JobEnqueuer
	jobLookup     JobLookup
	evaluatorMode func() string
	now           func() time.Time
}

// NewConfigService constructs a ConfigService from decoupled consumer ports.
func NewConfigService(opts ConfigServiceOptions) *ConfigService {
	return &ConfigService{
		repo:          opts.Repo,
		projects:      opts.Projects,
		dfs:           opts.DataForSEO,
		llm:           opts.LLM,
		budget:        opts.Budget,
		schedules:     opts.Schedules,
		jobs:          opts.Jobs,
		jobLookup:     opts.JobLookup,
		evaluatorMode: opts.EvaluatorMode,
		now:           opts.Now,
	}
}

func (s *ConfigService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *ConfigService) currentEvaluatorMode() string {
	if s != nil && s.evaluatorMode != nil {
		if m := strings.TrimSpace(s.evaluatorMode()); m != "" {
			return m
		}
	}
	return "local"
}

// EngineCapabilities returns capabilities for all 6 supported AI visibility engines.
func (s *ConfigService) EngineCapabilities() []EngineCapability {
	return AllEngineCapabilities()
}

// NormalizeSuggestion applies Unicode NFKC normalization, strips NUL bytes, trims,
// collapses internal whitespace runs, and lowercases s for deterministic topic and
// prompt suggestion deduplication.
func NormalizeSuggestion(s string) string {
	cleaned := norm.NFKC.String(domain.SanitizeNUL(s))
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(strings.Join(fields, " "))
}

// NeutralizeCSVCell prevents spreadsheet formula injection by prepending a single quote
// whenever the left-trimmed cell begins with '=', '+', '-', or '@'.
func NeutralizeCSVCell(value string) string {
	clean := domain.SanitizeNUL(value)
	trimmed := strings.TrimLeftFunc(clean, unicode.IsSpace)
	if trimmed == "" {
		return clean
	}
	switch trimmed[0] {
	case '=', '+', '-', '@':
		return "'" + clean
	default:
		return clean
	}
}

// GetTracker loads the project's tracker configuration, prompts, resolved brands,
// engine capabilities, recent runs, and deterministic next-step hint.
func (s *ConfigService) GetTracker(ctx context.Context, projectID uuid.UUID) (TrackerState, error) {
	if err := s.requireCoreDeps(); err != nil {
		return TrackerState{}, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return TrackerState{}, err
	}
	if err := s.ReconcileActiveRun(ctx, projectID); err != nil {
		return TrackerState{}, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return TrackerState{}, err
	}
	competitors, err := s.projects.ListCompetitors(ctx, projectID)
	if err != nil {
		return TrackerState{}, err
	}

	brandSpecs := ResolveBrandSpecs(project, tracker, competitors)
	brands := make([]BrandView, 0, len(brandSpecs))
	for _, spec := range brandSpecs {
		brands = append(brands, BrandView{
			Name:     spec.Name,
			Domain:   spec.Domain,
			Aliases:  slices.Clone(spec.Aliases),
			IsTarget: spec.IsTarget,
		})
	}
	targetBrand := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, tracker)

	providerConfigured := s.dfs != nil && s.dfs.IsConfigured(ctx)
	caps := s.EngineCapabilities()

	if tracker == nil {
		return TrackerState{
			Configured:         false,
			Tracker:            nil,
			Topics:             []string{},
			Prompts:            []PromptView{},
			Brands:             brands,
			Engines:            []Engine{EngineChatGPT, EngineGemini},
			Capabilities:       caps,
			RecentRuns:         []RunView{},
			ProviderConfigured: providerConfigured,
			NextStep:           trackerNextStep(false, nil, nil, nil),
		}, nil
	}

	rawPrompts, err := s.repo.ListPrompts(ctx, tracker.ID, true)
	if err != nil {
		return TrackerState{}, err
	}
	promptViews := make([]PromptView, 0, len(rawPrompts))
	topicSet := make(map[string]struct{})
	unpausedCount := 0
	for _, p := range rawPrompts {
		promptViews = append(promptViews, PromptView{
			ID:               p.ID,
			Topic:            p.Topic,
			Text:             p.Text,
			Paused:           p.Paused,
			Branded:          PromptIsBranded(p.Text, targetBrand),
			ArchivedAt:       p.ArchivedAt,
			ReplacesPromptID: p.ReplacesPromptID,
			CreatedAt:        p.CreatedAt,
			UpdatedAt:        p.UpdatedAt,
		})
		if p.ArchivedAt == nil {
			topicSet[p.Topic] = struct{}{}
			if !p.Paused {
				unpausedCount++
			}
		}
	}
	topics := make([]string, 0, len(topicSet))
	for t := range topicSet {
		topics = append(topics, t)
	}
	sort.Strings(topics)

	runs, err := s.repo.ListRuns(ctx, projectID, recentRunsLimit)
	if err != nil {
		return TrackerState{}, err
	}
	recentRuns := make([]RunView, 0, len(runs))
	var activeRun *Run
	for i := range runs {
		r := runs[i]
		if activeRun == nil && (r.Status == RunStatusQueued || r.Status == RunStatusRunning) {
			copyRun := r
			activeRun = &copyRun
		}
		recentRuns = append(recentRuns, RunToView(r, pollAfterPtr(r.Status)))
	}

	latestScheduled, err := s.repo.GetLatestScheduledRun(ctx, projectID)
	if err != nil {
		return TrackerState{}, err
	}

	engines := slices.Clone(tracker.ActiveEngines)
	if engines == nil {
		engines = []Engine{}
	}

	return TrackerState{
		Configured:         true,
		Tracker:            tracker,
		Topics:             topics,
		Prompts:            promptViews,
		Brands:             brands,
		Engines:            engines,
		Capabilities:       caps,
		RecentRuns:         recentRuns,
		ProviderConfigured: providerConfigured,
		NextStep:           trackerNextStep(true, &unpausedCount, activeRun, latestScheduled),
	}, nil
}

func trackerNextStep(configured bool, unpausedCount *int, activeRun *Run, latestScheduled *Run) string {
	if !configured {
		return "Configure your AI visibility tracker and add prompts to begin tracking."
	}
	if unpausedCount == nil || *unpausedCount == 0 {
		return "Add or unpause prompts before running an AI visibility check."
	}
	if activeRun != nil {
		return "An AI visibility run is currently in progress; poll run status for updates."
	}
	if latestScheduled == nil {
		return "Enable recurring tracking or run an immediate AI visibility check to collect your first baseline."
	}
	return "Inspect the latest AI visibility results or run an on-demand check."
}

// SaveTracker validates brand identity, engine market capabilities, and immutable prompt mutations,
// then atomically persists tracker settings and prompt changes.
func (s *ConfigService) SaveTracker(ctx context.Context, projectID uuid.UUID, in SaveTrackerInput) (SaveTrackerResult, error) {
	if err := s.requireCoreDeps(); err != nil {
		return SaveTrackerResult{}, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return SaveTrackerResult{}, err
	}
	existing, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return SaveTrackerResult{}, err
	}

	now := s.nowUTC()

	// 1. Resolve target brand name and normalized target brand domain.
	var targetName *string
	var targetDomain *string
	if existing != nil {
		targetName = cloneStrPtr(existing.TargetBrandName)
		targetDomain = cloneStrPtr(existing.TargetBrandDomain)
	}
	if in.ClearBrandName {
		targetName = nil
	} else if in.TargetBrandName != nil {
		cleaned := strings.TrimSpace(domain.SanitizeNUL(*in.TargetBrandName))
		if cleaned == "" {
			targetName = nil
		} else {
			if utf8.RuneCountInString(cleaned) > maxTrackerBrandNameRunes {
				return SaveTrackerResult{}, fmt.Errorf("%w: target_brand_name must not exceed %d characters", domain.ErrValidation, maxTrackerBrandNameRunes)
			}
			targetName = &cleaned
		}
	}
	if in.ClearBrandDomain {
		targetDomain = nil
	} else if in.TargetBrandDomain != nil {
		cleaned := strings.TrimSpace(domain.SanitizeNUL(*in.TargetBrandDomain))
		if cleaned == "" {
			targetDomain = nil
		} else {
			normDom, domErr := projects.NormalizeDomain(cleaned)
			if domErr != nil {
				return SaveTrackerResult{}, domErr
			}
			targetDomain = &normDom
		}
	}

	effectiveDomain := resolveEffectiveTargetDomain(project.Domain, targetDomain)
	if effectiveDomain == "" {
		return SaveTrackerResult{}, ErrBrandRequired("project has no domain and tracker specifies no target_brand_domain")
	}

	// 2. Resolve and cap brand_aliases (<= 20).
	aliases := []string{}
	if existing != nil && len(existing.BrandAliases) > 0 {
		aliases = slices.Clone(existing.BrandAliases)
	}
	if in.BrandAliases != nil {
		parsedAliases, aErr := validateAndDedupeAliases(*in.BrandAliases)
		if aErr != nil {
			return SaveTrackerResult{}, aErr
		}
		aliases = parsedAliases
	}

	// 3. Resolve and validate tracker-level competitor overrides.
	competitors := []TrackerCompetitor{}
	if existing != nil && len(existing.Competitors) > 0 {
		competitors = slices.Clone(existing.Competitors)
	}
	if in.Competitors != nil {
		parsedComps, cErr := validateTrackerCompetitors(*in.Competitors)
		if cErr != nil {
			return SaveTrackerResult{}, cErr
		}
		competitors = parsedComps
	}

	// 4. Resolve active_engines (1..6 valid engines; default ["chatgpt", "gemini"]).
	explicitEngines := in.Engines != nil
	var engines []Engine
	if explicitEngines {
		parsedEngines, eErr := validateAndDedupeEngines(in.Engines)
		if eErr != nil {
			return SaveTrackerResult{}, eErr
		}
		engines = parsedEngines
	} else if existing != nil && len(existing.ActiveEngines) > 0 {
		engines = slices.Clone(existing.ActiveEngines)
	} else {
		engines = []Engine{EngineChatGPT, EngineGemini}
	}

	// 5. Resolve market and validate engine capabilities with default-tracker US fallback.
	explicitMarket := in.CountryCode != nil || in.LocationCode != nil || in.LanguageCode != nil
	fallbackMarket := &projects.MarketDefaults{
		Country:      project.DefaultCountry,
		LocationCode: project.LocationCode,
		Language:     project.DefaultLanguage,
	}
	if existing != nil {
		fallbackMarket = &projects.MarketDefaults{
			Country:      existing.CountryCode,
			LocationCode: existing.LocationCode,
			Language:     existing.LanguageCode,
		}
	}

	country, locCode, lang, mErr := projects.ResolveMarket(in.CountryCode, in.LocationCode, in.LanguageCode, fallbackMarket)
	if mErr != nil {
		return SaveTrackerResult{}, ErrUnsupportedMarket(mErr.Error())
	}

	if err := validateEnginesForMarket(engines, country, locCode); err != nil {
		if existing == nil && !explicitMarket && !explicitEngines {
			country = projects.DefaultCountry
			locCode = projects.DefaultLocationCode
			lang = projects.DefaultLanguage
		} else {
			return SaveTrackerResult{}, err
		}
	}
	if err := validateEnginesForMarket(engines, country, locCode); err != nil {
		return SaveTrackerResult{}, err
	}

	// 6. Validate prompt mutations and enforce caps atomically BEFORE any persistence write.
	var existingActivePrompts []Prompt
	if existing != nil {
		existingActivePrompts, err = s.repo.ListPrompts(ctx, existing.ID, false)
		if err != nil {
			return SaveTrackerResult{}, err
		}
	}
	ops, archiveIDs, err := validateAndPlanPromptMutations(existingActivePrompts, in.Prompts, in.ArchivePromptIDs)
	if err != nil {
		return SaveTrackerResult{}, err
	}

	// 7. Persist tracker (preserving schedule metadata on updates; setting initial >=7d 04:00-10:00 UTC window on create).
	trackerToSave := Tracker{
		ProjectID:         projectID,
		TargetBrandName:   targetName,
		TargetBrandDomain: targetDomain,
		BrandAliases:      aliases,
		Competitors:       competitors,
		ActiveEngines:     engines,
		CountryCode:       country,
		LocationCode:      locCode,
		LanguageCode:      lang,
		UpdatedAt:         now,
	}
	if existing != nil {
		trackerToSave.ID = existing.ID
		trackerToSave.Enabled = existing.Enabled
		trackerToSave.ScheduleInterval = existing.ScheduleInterval
		trackerToSave.ScheduleID = existing.ScheduleID
		trackerToSave.NextCheckAt = existing.NextCheckAt
		trackerToSave.LastSkipReason = existing.LastSkipReason
		trackerToSave.CreatedAt = existing.CreatedAt
	} else {
		nextAt := computeInitialNextCheckAt(projectID, now)
		trackerToSave.ID = uuid.New()
		trackerToSave.Enabled = true
		trackerToSave.ScheduleInterval = ScheduleIntervalWeekly
		trackerToSave.NextCheckAt = &nextAt
		trackerToSave.CreatedAt = now
	}

	savedTracker, err := s.repo.UpsertTracker(ctx, trackerToSave)
	if err != nil {
		return SaveTrackerResult{}, err
	}

	// 8. Apply immutable prompt mutations if requested.
	var mutRes PromptMutationResult
	if len(ops) > 0 || len(archiveIDs) > 0 {
		mutRes, err = s.repo.ApplyPromptMutations(ctx, projectID, savedTracker.ID, ops, archiveIDs, now)
		if err != nil {
			return SaveTrackerResult{}, err
		}
	}

	state, err := s.GetTracker(ctx, projectID)
	if err != nil {
		return SaveTrackerResult{}, err
	}

	return SaveTrackerResult{
		State:    state,
		Created:  mutRes.Created,
		Updated:  mutRes.Updated,
		Restored: mutRes.Restored,
		Skipped:  mutRes.Skipped,
		Archived: mutRes.Archived,
	}, nil
}

// GeneratePrompts calls RelevanceLLMClient to suggest up to 5 deduplicated neutral B2B buyer prompts
// for a topic using truncated project context (<= 3500 runes per section). Saves nothing.
func (s *ConfigService) GeneratePrompts(ctx context.Context, projectID uuid.UUID, in GeneratePromptsInput) (GeneratePromptsResult, error) {
	if err := s.requireCoreDeps(); err != nil {
		return GeneratePromptsResult{}, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return GeneratePromptsResult{}, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return GeneratePromptsResult{}, err
	}

	var trackerDomain *string
	if tracker != nil {
		trackerDomain = tracker.TargetBrandDomain
	}
	effectiveDomain := resolveEffectiveTargetDomain(project.Domain, trackerDomain)
	if effectiveDomain == "" {
		return GeneratePromptsResult{}, ErrBrandRequired("project has no domain and tracker specifies no target_brand_domain")
	}

	requestedTopic := strings.TrimSpace(domain.SanitizeNUL(in.Topic))
	if utf8.RuneCountInString(requestedTopic) > MaxTopicLength {
		return GeneratePromptsResult{}, fmt.Errorf("%w: topic must not exceed %d characters", domain.ErrValidation, MaxTopicLength)
	}
	if len(in.ExcludePrompts) > MaxGenerateExcludePrompts {
		return GeneratePromptsResult{}, fmt.Errorf("%w: exclude_prompts cannot exceed %d entries", domain.ErrValidation, MaxGenerateExcludePrompts)
	}
	if in.MaxCostUSD != nil {
		if math.IsNaN(*in.MaxCostUSD) || math.IsInf(*in.MaxCostUSD, 0) || *in.MaxCostUSD <= 0 || *in.MaxCostUSD > MaxManualRunCostUSD {
			return GeneratePromptsResult{}, fmt.Errorf("%w: max_cost_usd must be > 0 and <= %.0f", domain.ErrValidation, MaxManualRunCostUSD)
		}
	}

	fallbackMarket := &projects.MarketDefaults{
		Country:      project.DefaultCountry,
		LocationCode: project.LocationCode,
		Language:     project.DefaultLanguage,
	}
	if tracker != nil {
		fallbackMarket = &projects.MarketDefaults{
			Country:      tracker.CountryCode,
			LocationCode: tracker.LocationCode,
			Language:     tracker.LanguageCode,
		}
	}
	if in.LocationCode < 0 {
		return GeneratePromptsResult{}, fmt.Errorf("%w: location_code must be >= 0", domain.ErrValidation)
	}
	var locPtr *int
	if in.LocationCode > 0 {
		v := in.LocationCode
		locPtr = &v
	}
	var langPtr *string
	if trimmedLang := strings.TrimSpace(in.LanguageCode); trimmedLang != "" {
		langPtr = &trimmedLang
	}
	country, locCode, lang, mErr := projects.ResolveMarket(nil, locPtr, langPtr, fallbackMarket)
	if mErr != nil {
		return GeneratePromptsResult{}, ErrUnsupportedMarket(mErr.Error())
	}

	// Enforce active prompt and topic caps before any external call.
	var existingPrompts []Prompt
	existingTopicNorms := make(map[string]struct{})
	existingPromptNorms := make(map[string]struct{})
	existingTopicsOrdered := make([]string, 0)
	if tracker != nil {
		existingPrompts, err = s.repo.ListPrompts(ctx, tracker.ID, false)
		if err != nil {
			return GeneratePromptsResult{}, err
		}
		if len(existingPrompts) >= MaxActivePrompts {
			return GeneratePromptsResult{}, ErrPromptLimit(fmt.Sprintf("active prompts have reached the maximum of %d", MaxActivePrompts))
		}
		for _, p := range existingPrompts {
			if normP := NormalizeSuggestion(p.Text); normP != "" {
				existingPromptNorms[normP] = struct{}{}
			}
			normT := NormalizeSuggestion(p.Topic)
			if _, seen := existingTopicNorms[normT]; !seen {
				existingTopicNorms[normT] = struct{}{}
				existingTopicsOrdered = append(existingTopicsOrdered, p.Topic)
			}
		}
		if len(existingTopicNorms) >= MaxActiveTopics {
			reqNorm := NormalizeSuggestion(requestedTopic)
			if reqNorm == "" {
				return GeneratePromptsResult{}, ErrTopicLimit(fmt.Sprintf("active topics have reached the maximum of %d", MaxActiveTopics))
			}
			if _, exists := existingTopicNorms[reqNorm]; !exists {
				return GeneratePromptsResult{}, ErrTopicLimit(fmt.Sprintf("active topics have reached the maximum of %d", MaxActiveTopics))
			}
		}
	}

	if !in.EstimateOnly && (s.llm == nil || !s.llm.IsConfigured(ctx)) {
		return GeneratePromptsResult{}, ErrProviderNotConfigured("LLM provider is not configured for prompt generation")
	}

	sections, err := s.projects.ListSections(ctx, projectID)
	if err != nil {
		return GeneratePromptsResult{}, err
	}
	competitors, err := s.projects.ListCompetitors(ctx, projectID)
	if err != nil {
		return GeneratePromptsResult{}, err
	}

	targetBrand := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, tracker)
	systemPrompt, userPrompt := buildGeneratePromptsMessages(
		targetBrand,
		country,
		locCode,
		lang,
		requestedTopic,
		sections,
		competitors,
		existingTopicsOrdered,
		existingPrompts,
		in.ExcludePrompts,
	)

	estUSD := estimateGeneratePromptsUpperBoundUSD(len(systemPrompt) + len(userPrompt))
	if in.EstimateOnly {
		return GeneratePromptsResult{
			Topic:            requestedTopic,
			Prompts:          []string{},
			EstimatedCostUSD: estUSD,
		}, nil
	}

	if in.MaxCostUSD != nil && round6(estUSD) > round6(*in.MaxCostUSD) {
		return GeneratePromptsResult{}, ErrCostLimitExceeded(
			fmt.Sprintf("estimated prompt generation cost $%.6f exceeds max_cost_usd $%.6f", estUSD, *in.MaxCostUSD),
		)
	}
	if s.budget != nil {
		if bErr := s.budget.CheckBudget(ctx, projectID, estUSD, in.MaxCostUSD); bErr != nil {
			return GeneratePromptsResult{}, wrapBudgetError(bErr)
		}
	}

	gen, actualCost, err := s.llm.GenerateTopicPrompts(withProjectContext(ctx, projectID), systemPrompt, userPrompt, defaultLLMGenerateMaxTokens)
	if err != nil {
		return GeneratePromptsResult{}, mapExternalError(err)
	}

	resolvedTopic := requestedTopic
	if resolvedTopic == "" {
		resolvedTopic = strings.TrimSpace(domain.SanitizeNUL(gen.Name))
	}
	if resolvedTopic == "" {
		resolvedTopic = DefaultTopic
	}
	resolvedTopic = truncateRunes(resolvedTopic, MaxTopicLength)

	excludedNorms := make(map[string]struct{}, len(in.ExcludePrompts)+len(existingPromptNorms))
	for norm := range existingPromptNorms {
		excludedNorms[norm] = struct{}{}
	}
	for _, ex := range in.ExcludePrompts {
		if norm := NormalizeSuggestion(ex); norm != "" {
			excludedNorms[norm] = struct{}{}
		}
	}

	deduped := make([]string, 0, MaxGeneratedPrompts)
	for _, rawPrompt := range gen.Prompts {
		cleaned := strings.TrimSpace(domain.SanitizeNUL(rawPrompt))
		if cleaned == "" || utf8.RuneCountInString(cleaned) > MaxPromptLength {
			continue
		}
		norm := NormalizeSuggestion(cleaned)
		if norm == "" {
			continue
		}
		if _, skip := excludedNorms[norm]; skip {
			continue
		}
		excludedNorms[norm] = struct{}{}
		deduped = append(deduped, cleaned)
		if len(deduped) == MaxGeneratedPrompts {
			break
		}
	}

	return GeneratePromptsResult{
		Topic:            resolvedTopic,
		Prompts:          deduped,
		EstimatedCostUSD: estUSD,
		ActualCostUSD:    actualCost,
	}, nil
}

// ImportPromptsCSV parses UTF-8 (BOM-stripped) CSV up to 1 MiB with header ("prompt" or "text",
// optional "topic" and "paused" accepting true|false|1|0) and merges prompts atomically.
func (s *ConfigService) ImportPromptsCSV(ctx context.Context, projectID uuid.UUID, csvData []byte) (ImportPromptsResult, error) {
	if err := s.requireCoreDeps(); err != nil {
		return ImportPromptsResult{}, err
	}
	if len(csvData) == 0 {
		return ImportPromptsResult{}, fmt.Errorf("%w: CSV data is empty", domain.ErrValidation)
	}
	if len(csvData) > MaxPromptsCSVBytes {
		return ImportPromptsResult{}, fmt.Errorf("%w: CSV size %d exceeds maximum %d bytes", domain.ErrValidation, len(csvData), MaxPromptsCSVBytes)
	}
	data := bytes.TrimPrefix(csvData, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		return ImportPromptsResult{}, fmt.Errorf("%w: CSV data must be valid UTF-8", domain.ErrValidation)
	}

	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return ImportPromptsResult{}, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return ImportPromptsResult{}, err
	}
	if tracker == nil && resolveEffectiveTargetDomain(project.Domain, nil) == "" {
		return ImportPromptsResult{}, ErrBrandRequired("project has no domain and tracker specifies no target_brand_domain")
	}

	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil {
		return ImportPromptsResult{}, fmt.Errorf("%w: parse CSV: %v", domain.ErrValidation, err)
	}
	if len(rows) == 0 {
		return ImportPromptsResult{}, fmt.Errorf("%w: CSV header row is required", domain.ErrValidation)
	}

	promptCol, topicCol, pausedCol := -1, -1, -1
	for i, rawHeader := range rows[0] {
		h := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(rawHeader)))
		switch h {
		case "prompt", "text":
			if promptCol < 0 {
				promptCol = i
			}
		case "topic":
			if topicCol < 0 {
				topicCol = i
			}
		case "paused":
			if pausedCol < 0 {
				pausedCol = i
			}
		}
	}
	if promptCol < 0 {
		return ImportPromptsResult{}, fmt.Errorf("%w: CSV header must include a 'prompt' or 'text' column", domain.ErrValidation)
	}

	var rowErrors []CSVRowError
	items := make([]PromptPatchItem, 0, max(0, len(rows)-1))
	for idx, rec := range rows[1:] {
		rowNum := idx + 2
		if isBlankCSVRow(rec) {
			continue
		}

		rawText := ""
		if promptCol < len(rec) {
			rawText = rec[promptCol]
		}
		text := strings.TrimSpace(domain.SanitizeNUL(rawText))
		if text == "" {
			rowErrors = append(rowErrors, CSVRowError{Row: rowNum, Reason: "prompt text is required"})
			continue
		}
		if utf8.RuneCountInString(text) > MaxPromptLength {
			rowErrors = append(rowErrors, CSVRowError{Row: rowNum, Reason: fmt.Sprintf("prompt text exceeds %d characters", MaxPromptLength)})
			continue
		}

		topic := DefaultTopic
		if topicCol >= 0 && topicCol < len(rec) {
			if t := strings.TrimSpace(domain.SanitizeNUL(rec[topicCol])); t != "" {
				topic = t
			}
		}
		if utf8.RuneCountInString(topic) > MaxTopicLength {
			rowErrors = append(rowErrors, CSVRowError{Row: rowNum, Reason: fmt.Sprintf("topic exceeds %d characters", MaxTopicLength)})
			continue
		}

		paused := false
		if pausedCol >= 0 && pausedCol < len(rec) {
			rawPaused := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(rec[pausedCol])))
			if rawPaused != "" {
				switch rawPaused {
				case "true", "1":
					paused = true
				case "false", "0":
					paused = false
				default:
					rowErrors = append(rowErrors, CSVRowError{Row: rowNum, Reason: fmt.Sprintf("invalid paused value %q (expected true, false, 1, or 0)", rawPaused)})
					continue
				}
			}
		}

		topicCopy := topic
		pausedCopy := paused
		items = append(items, PromptPatchItem{
			Text:   text,
			Topic:  &topicCopy,
			Paused: &pausedCopy,
		})
	}

	if len(rowErrors) > 0 {
		return ImportPromptsResult{Errors: rowErrors}, fmt.Errorf("%w: CSV contains %d invalid row(s)", domain.ErrValidation, len(rowErrors))
	}

	var existingActive []Prompt
	if tracker != nil {
		existingActive, err = s.repo.ListPrompts(ctx, tracker.ID, false)
		if err != nil {
			return ImportPromptsResult{}, err
		}
	}

	ops, _, err := validateAndPlanPromptMutations(existingActive, items, nil)
	if err != nil {
		return ImportPromptsResult{}, err
	}

	now := s.nowUTC()
	if tracker == nil {
		defaultEngines := []Engine{EngineChatGPT, EngineGemini}
		country, locCode, lang := resolveDefaultTrackerMarket(project, defaultEngines)
		nextAt := computeInitialNextCheckAt(projectID, now)
		createdTracker, uErr := s.repo.UpsertTracker(ctx, Tracker{
			ID:               uuid.New(),
			ProjectID:        projectID,
			BrandAliases:     []string{},
			Competitors:      []TrackerCompetitor{},
			Enabled:          true,
			ActiveEngines:    defaultEngines,
			CountryCode:      country,
			LocationCode:     locCode,
			LanguageCode:     lang,
			ScheduleInterval: ScheduleIntervalWeekly,
			NextCheckAt:      &nextAt,
			CreatedAt:        now,
			UpdatedAt:        now,
		})
		if uErr != nil {
			return ImportPromptsResult{}, uErr
		}
		tracker = &createdTracker
	}

	var mutRes PromptMutationResult
	if len(ops) > 0 {
		mutRes, err = s.repo.ApplyPromptMutations(ctx, projectID, tracker.ID, ops, nil, now)
		if err != nil {
			return ImportPromptsResult{}, err
		}
	}

	state, err := s.GetTracker(ctx, projectID)
	if err != nil {
		return ImportPromptsResult{}, err
	}

	return ImportPromptsResult{
		Created:  mutRes.Created,
		Restored: mutRes.Restored,
		Skipped:  mutRes.Skipped,
		State:    state,
	}, nil
}

// ExportPromptsCSV exports tracker prompts as formula-neutralized CSV
// with exact columns: prompt,topic,paused,branded,has_results.
func (s *ConfigService) ExportPromptsCSV(ctx context.Context, projectID uuid.UUID, includeArchived bool) ([]byte, error) {
	if err := s.requireCoreDeps(); err != nil {
		return nil, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	targetBrand := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, tracker)

	var prompts []Prompt
	hasResults := make(map[uuid.UUID]bool)
	if tracker != nil {
		prompts, err = s.repo.ListPrompts(ctx, tracker.ID, includeArchived)
		if err != nil {
			return nil, err
		}
		if len(prompts) > 0 {
			answeredRows, _, qErr := s.repo.QueryResults(ctx, ResultsQueryFilter{
				ProjectID:     projectID,
				Branded:       "all",
				OutcomeStatus: OutcomeStatusAnswered,
			})
			if qErr != nil {
				return nil, qErr
			}
			for _, row := range answeredRows {
				hasResults[row.Observation.PromptID] = true
			}
		}
	}

	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"prompt", "topic", "paused", "branded", "has_results"}); err != nil {
		return nil, err
	}
	for _, p := range prompts {
		row := []string{
			NeutralizeCSVCell(p.Text),
			NeutralizeCSVCell(p.Topic),
			strconv.FormatBool(p.Paused),
			strconv.FormatBool(PromptIsBranded(p.Text, targetBrand)),
			strconv.FormatBool(hasResults[p.ID]),
		}
		if err := w.Write(row); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SetSchedule updates ai_trackers schedule settings, synchronizes the linked schedules row,
// clears next_check_at when disabled, and auto-starts a baseline run on first enable
// (recording last_skip_reason rather than failing SetSchedule if budget or an active run blocks it).
func (s *ConfigService) SetSchedule(ctx context.Context, projectID uuid.UUID, in SetScheduleInput) (SetScheduleResult, error) {
	if err := s.requireCoreDeps(); err != nil {
		return SetScheduleResult{}, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return SetScheduleResult{}, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return SetScheduleResult{}, err
	}
	if tracker == nil {
		return SetScheduleResult{}, ErrTrackerRequired("")
	}

	interval := tracker.ScheduleInterval
	if interval == "" {
		interval = ScheduleIntervalWeekly
	}
	if in.ScheduleInterval != nil {
		if !IsValidScheduleInterval(*in.ScheduleInterval) {
			return SetScheduleResult{}, fmt.Errorf("%w: invalid schedule_interval %q", domain.ErrValidation, *in.ScheduleInterval)
		}
		interval = *in.ScheduleInterval
	}
	if _, err := validateScheduleTime(in.ScheduleTime); err != nil {
		return SetScheduleResult{}, err
	}

	var (
		scheduleID  *uuid.UUID
		nextCheckAt *time.Time
	)
	if s.schedules != nil {
		sid, nextAt, sErr := s.schedules.UpsertTrackerSchedule(ctx, projectID, tracker.ID, tracker.ScheduleID, in.Enabled, interval, in.ScheduleTime, nil)
		if sErr != nil {
			return SetScheduleResult{}, sErr
		}
		scheduleID = &sid
		if in.Enabled && nextAt != nil {
			t := nextAt.UTC()
			nextCheckAt = &t
		}
	} else {
		scheduleID = tracker.ScheduleID
		if in.Enabled {
			nextAt, nErr := computeNextScheduleTime(s.nowUTC(), interval, in.ScheduleTime)
			if nErr != nil {
				return SetScheduleResult{}, nErr
			}
			nextCheckAt = &nextAt
		}
	}
	if !in.Enabled {
		nextCheckAt = nil
	}

	updatedTracker, err := s.repo.UpdateTrackerSchedule(ctx, projectID, in.Enabled, interval, scheduleID, nextCheckAt, nil)
	if err != nil {
		return SetScheduleResult{}, err
	}

	var baselineRun *RunView
	if in.Enabled {
		hasPrior, hErr := s.repo.HasScheduledOrBaselineRun(ctx, projectID)
		if hErr != nil {
			return SetScheduleResult{}, hErr
		}
		if !hasPrior {
			rv, bErr := s.startBaselineRunBestEffort(ctx, project, updatedTracker)
			if bErr != nil {
				return SetScheduleResult{}, bErr
			}
			baselineRun = rv
		}
	}

	state, err := s.GetTracker(ctx, projectID)
	if err != nil {
		return SetScheduleResult{}, err
	}
	return SetScheduleResult{
		State:       state,
		BaselineRun: baselineRun,
	}, nil
}

// EstimateCost computes offline scheduled, immediate live, credit-equivalent, and monthly USD costs
// with zero outbound HTTP calls.
func (s *ConfigService) EstimateCost(ctx context.Context, projectID uuid.UUID, in EstimateCostInput) (CostEstimate, error) {
	if err := s.requireCoreDeps(); err != nil {
		return CostEstimate{}, err
	}
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return CostEstimate{}, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return CostEstimate{}, err
	}
	if tracker == nil {
		return CostEstimate{}, ErrTrackerRequired("")
	}

	engines := slices.Clone(tracker.ActiveEngines)
	interval := tracker.ScheduleInterval
	if interval == "" {
		interval = ScheduleIntervalWeekly
	}
	country := tracker.CountryCode
	locCode := tracker.LocationCode

	if in.Patch != nil {
		if in.Patch.Engines != nil {
			parsed, eErr := validateAndDedupeEngines(in.Patch.Engines)
			if eErr != nil {
				return CostEstimate{}, eErr
			}
			engines = parsed
		}
		if in.Patch.ScheduleInterval != nil {
			if !IsValidScheduleInterval(*in.Patch.ScheduleInterval) {
				return CostEstimate{}, fmt.Errorf("%w: invalid schedule_interval %q", domain.ErrValidation, *in.Patch.ScheduleInterval)
			}
			interval = *in.Patch.ScheduleInterval
		}
		if in.Patch.CountryCode != nil || in.Patch.LocationCode != nil || in.Patch.LanguageCode != nil {
			fallback := &projects.MarketDefaults{
				Country:      tracker.CountryCode,
				LocationCode: tracker.LocationCode,
				Language:     tracker.LanguageCode,
			}
			c, l, _, mErr := projects.ResolveMarket(in.Patch.CountryCode, in.Patch.LocationCode, in.Patch.LanguageCode, fallback)
			if mErr != nil {
				return CostEstimate{}, ErrUnsupportedMarket(mErr.Error())
			}
			country = c
			locCode = l
		}
	}
	if in.ScheduleInterval != nil {
		if !IsValidScheduleInterval(*in.ScheduleInterval) {
			return CostEstimate{}, fmt.Errorf("%w: invalid schedule_interval %q", domain.ErrValidation, *in.ScheduleInterval)
		}
		interval = *in.ScheduleInterval
	}
	if err := validateEnginesForMarket(engines, country, locCode); err != nil {
		return CostEstimate{}, err
	}

	activePrompts, err := s.repo.ListPrompts(ctx, tracker.ID, false)
	if err != nil {
		return CostEstimate{}, err
	}
	if in.Patch != nil && (len(in.Patch.Prompts) > 0 || len(in.Patch.ArchivePromptIDs) > 0) {
		projected, pErr := simulatePatchedActivePrompts(activePrompts, in.Patch.Prompts, in.Patch.ArchivePromptIDs)
		if pErr != nil {
			return CostEstimate{}, pErr
		}
		activePrompts = projected
	}

	selectedPrompts, err := selectPromptsForRun(activePrompts, in.PromptIDs)
	if err != nil {
		return CostEstimate{}, err
	}

	return calculateCostEstimate(len(selectedPrompts), engines, interval), nil
}

// RunCheck reconciles any cancelled/orphaned active run, enforces max_cost_usd and BudgetChecker,
// guards against concurrent active runs (409 RUN_IN_PROGRESS with active RunID), seeds pending
// observations, and enqueues an ai_visibility_run job.
func (s *ConfigService) RunCheck(ctx context.Context, projectID uuid.UUID, in RunCheckInput) (RunCheckResult, error) {
	if err := s.requireCoreDeps(); err != nil {
		return RunCheckResult{}, err
	}
	if math.IsNaN(in.MaxCostUSD) || math.IsInf(in.MaxCostUSD, 0) || in.MaxCostUSD <= 0 || in.MaxCostUSD > MaxManualRunCostUSD {
		return RunCheckResult{}, fmt.Errorf("%w: max_cost_usd must be > 0 and <= %.0f", domain.ErrValidation, MaxManualRunCostUSD)
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return RunCheckResult{}, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return RunCheckResult{}, err
	}
	if tracker == nil {
		return RunCheckResult{}, ErrTrackerRequired("")
	}

	maxCost := in.MaxCostUSD
	return s.startRun(ctx, project, *tracker, RunTriggerManual, in.PromptIDs, &maxCost)
}

// ReconcileActiveRun resolves any active (queued/running) ai_runs row whose linked job reached
// a terminal state (cancelled/failed/completed/partial) or whose job_id remained NULL past 35m,
// failing remaining pending observations with error_code='CANCELLED' and recomputing run status.
func (s *ConfigService) ReconcileActiveRun(ctx context.Context, projectID uuid.UUID) error {
	if s == nil || s.repo == nil {
		return nil
	}
	active, err := s.repo.GetActiveRun(ctx, projectID)
	if err != nil || active == nil {
		return err
	}

	now := s.nowUTC()
	var (
		shouldReconcile bool
		reasonMsg       string
	)

	if active.JobStatus != nil {
		st := jobs.Status(*active.JobStatus)
		if st.IsTerminal() {
			shouldReconcile = true
			reasonMsg = fmt.Sprintf("linked job terminated with status %s", *active.JobStatus)
		}
	} else if active.Run.JobID != nil {
		if s.jobLookup != nil {
			j, jErr := s.jobLookup.GetJob(ctx, *active.Run.JobID)
			if jErr == nil && j.Status.IsTerminal() {
				shouldReconcile = true
				reasonMsg = fmt.Sprintf("linked job terminated with status %s", j.Status)
			} else if errors.Is(jErr, domain.ErrNotFound) {
				shouldReconcile = true
				reasonMsg = "linked job record not found"
			}
		} else if now.Sub(active.Run.CreatedAt.UTC()) >= OrphanRunReconcileWindow {
			shouldReconcile = true
			reasonMsg = "linked job missing past reconciliation window"
		}
	} else if now.Sub(active.Run.CreatedAt.UTC()) >= OrphanRunReconcileWindow {
		shouldReconcile = true
		reasonMsg = "run had no linked job past 35m reconciliation window"
	}

	if !shouldReconcile {
		return nil
	}

	if _, err := s.repo.FailPendingObservations(ctx, active.Run.ID, "CANCELLED", reasonMsg, now); err != nil {
		return err
	}
	if _, err := s.repo.RecomputeRunCounts(ctx, active.Run.ID, active.Run.EvaluatorMode, active.Run.EvaluatorDegraded, true, now); err != nil {
		return err
	}
	return nil
}

// PrepareAndWriteSeededTracker implements the driver-free WebsiteTrackingSeeder hook:
// when no tracker exists for project.ID and topics are non-empty, it seeds up to 3 unique topics
// (<= 5 prompts each = max 15) onto an enabled weekly ["chatgpt"] tracker (snapping unsupported
// ChatGPT markets to US/2840/en), using ON CONFLICT (project_id) DO NOTHING so existing trackers
// remain completely untouched.
func (s *ConfigService) PrepareAndWriteSeededTracker(ctx context.Context, project ProjectMeta, topics []SeededTopic) (bool, error) {
	if s == nil || s.repo == nil {
		return false, fmt.Errorf("%w: aivis repository is not initialized", domain.ErrValidation)
	}
	if project.ID == uuid.Nil {
		return false, fmt.Errorf("%w: project.id is required", domain.ErrValidation)
	}
	if len(topics) == 0 {
		return false, nil
	}

	now := s.nowUTC()
	trackerID := uuid.New()

	seenTopics := make(map[string]struct{}, SeededTrackingTopics)
	seenPromptNorms := make(map[string]struct{}, SeededTrackingTopics*SeededPromptsPerTopic)
	initialPrompts := make([]Prompt, 0, SeededTrackingTopics*SeededPromptsPerTopic)
	acceptedTopics := 0

	for _, t := range topics {
		if acceptedTopics >= SeededTrackingTopics {
			break
		}
		topicName := strings.TrimSpace(domain.SanitizeNUL(t.Name))
		if topicName == "" {
			topicName = DefaultTopic
		}
		topicName = truncateRunes(topicName, MaxTopicLength)
		normTopic := NormalizeSuggestion(topicName)
		if _, dup := seenTopics[normTopic]; dup {
			continue
		}

		topicPrompts := make([]Prompt, 0, SeededPromptsPerTopic)
		for _, rawPrompt := range t.Prompts {
			if len(topicPrompts) >= SeededPromptsPerTopic {
				break
			}
			text := strings.TrimSpace(domain.SanitizeNUL(rawPrompt))
			if text == "" || utf8.RuneCountInString(text) > MaxPromptLength {
				continue
			}
			normPrompt := NormalizeSuggestion(text)
			if normPrompt == "" {
				continue
			}
			if _, dup := seenPromptNorms[normPrompt]; dup {
				continue
			}
			seenPromptNorms[normPrompt] = struct{}{}
			topicPrompts = append(topicPrompts, Prompt{
				ID:        uuid.New(),
				ProjectID: project.ID,
				TrackerID: trackerID,
				Topic:     topicName,
				Text:      text,
				Paused:    false,
				CreatedAt: now,
				UpdatedAt: now,
			})
		}

		if len(topicPrompts) == 0 {
			continue
		}
		seenTopics[normTopic] = struct{}{}
		acceptedTopics++
		initialPrompts = append(initialPrompts, topicPrompts...)
	}

	if len(initialPrompts) == 0 {
		return false, nil
	}

	engines := []Engine{EngineChatGPT}
	country, locCode, lang := resolveDefaultTrackerMarket(project, engines)
	nextCheckAt := computeInitialNextCheckAt(project.ID, now)

	created, storedTracker, err := s.repo.InsertTrackerIfAbsent(ctx, Tracker{
		ID:               trackerID,
		ProjectID:        project.ID,
		BrandAliases:     []string{},
		Competitors:      []TrackerCompetitor{},
		Enabled:          true,
		ActiveEngines:    engines,
		CountryCode:      country,
		LocationCode:     locCode,
		LanguageCode:     lang,
		ScheduleInterval: ScheduleIntervalWeekly,
		NextCheckAt:      &nextCheckAt,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, initialPrompts)
	if err != nil {
		return false, err
	}
	if !created {
		return false, nil
	}

	if s.schedules != nil {
		schedID, nextRunAt, sErr := s.schedules.UpsertTrackerSchedule(ctx, project.ID, storedTracker.ID, nil, true, ScheduleIntervalWeekly, nil, &nextCheckAt)
		if sErr != nil {
			return true, sErr
		}
		if _, uErr := s.repo.UpdateTrackerSchedule(ctx, project.ID, true, ScheduleIntervalWeekly, &schedID, nextRunAt, nil); uErr != nil {
			return true, uErr
		}
	}

	return true, nil
}

// StartSeededBaselineRun starts a "baseline" run for a newly seeded tracker ONLY when
// runSeededTracking is true (for example, interactive onboarding) and never from MCP.
func (s *ConfigService) StartSeededBaselineRun(ctx context.Context, projectID uuid.UUID, runSeededTracking bool) (*RunView, error) {
	if !runSeededTracking {
		return nil, nil
	}
	if err := s.requireCoreDeps(); err != nil {
		return nil, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil || tracker == nil {
		return nil, err
	}
	hasPrior, err := s.repo.HasScheduledOrBaselineRun(ctx, projectID)
	if err != nil || hasPrior {
		return nil, err
	}
	return s.startBaselineRunBestEffort(ctx, project, *tracker)
}

// ListActiveTrackerTopics returns deduplicated active (non-archived) non-"General" topic names
// configured on projectID's AI visibility tracker, satisfying keywords.TrackerTopicSource.
// Returns an empty slice when no tracker is configured for the project.
func (s *ConfigService) ListActiveTrackerTopics(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("%w: aivis repository is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	tracker, err := s.repo.GetTrackerByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if tracker == nil {
		return []string{}, nil
	}
	prompts, err := s.repo.ListPrompts(ctx, tracker.ID, false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0)
	seen := make(map[string]struct{})
	for _, p := range prompts {
		if p.ArchivedAt != nil {
			continue
		}
		topic := strings.TrimSpace(domain.SanitizeNUL(p.Topic))
		if topic == "" || strings.EqualFold(topic, DefaultTopic) {
			continue
		}
		normKey := NormalizeSuggestion(topic)
		if normKey == "" || strings.EqualFold(normKey, DefaultTopic) {
			continue
		}
		if _, dup := seen[normKey]; dup {
			continue
		}
		seen[normKey] = struct{}{}
		out = append(out, topic)
	}
	return out, nil
}

// --- Internal helpers ---

func (s *ConfigService) requireCoreDeps() error {
	if s == nil || s.repo == nil || s.projects == nil {
		return fmt.Errorf("%w: ConfigService is not initialized", domain.ErrValidation)
	}
	return nil
}

func (s *ConfigService) startBaselineRunBestEffort(ctx context.Context, project ProjectMeta, tracker Tracker) (*RunView, error) {
	res, err := s.startRun(ctx, project, tracker, RunTriggerBaseline, nil, nil)
	if err != nil {
		if isSkippableBaselineError(err) {
			reason := truncateRunes(strings.TrimSpace(domain.UserMessage(err)), 500)
			if reason == "" {
				reason = err.Error()
			}
			_ = s.repo.SetTrackerSkipReason(ctx, project.ID, &reason)
			return nil, nil
		}
		return nil, err
	}
	rv := res.Run
	return &rv, nil
}

func isSkippableBaselineError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrConflict) ||
		errors.Is(err, domain.ErrExternalNotConfigured) {
		return true
	}
	var aiErr *AiVisibilityError
	if errors.As(err, &aiErr) {
		switch aiErr.Code {
		case CodeCostLimitExceeded, CodeRunInProgress, CodeProviderNotConfigured:
			return true
		}
	}
	// Also skip baseline run gracefully if tracker has zero active unpaused prompts yet.
	if errors.Is(err, domain.ErrValidation) && strings.Contains(strings.ToLower(err.Error()), "no active") {
		return true
	}
	return false
}

func (s *ConfigService) startRun(
	ctx context.Context,
	project ProjectMeta,
	tracker Tracker,
	trigger string,
	promptIDs []uuid.UUID,
	callerMaxCostUSD *float64,
) (RunCheckResult, error) {
	if err := s.ReconcileActiveRun(ctx, project.ID); err != nil {
		return RunCheckResult{}, err
	}

	active, err := s.repo.GetActiveRun(ctx, project.ID)
	if err != nil {
		return RunCheckResult{}, err
	}
	if active != nil {
		return RunCheckResult{}, NewRunInProgressError(active.Run.ID, "")
	}

	if err := validateEnginesForMarket(tracker.ActiveEngines, tracker.CountryCode, tracker.LocationCode); err != nil {
		return RunCheckResult{}, err
	}

	activePrompts, err := s.repo.ListPrompts(ctx, tracker.ID, false)
	if err != nil {
		return RunCheckResult{}, err
	}
	selectedPrompts, err := selectPromptsForRun(activePrompts, promptIDs)
	if err != nil {
		return RunCheckResult{}, err
	}
	if len(selectedPrompts) == 0 {
		return RunCheckResult{}, fmt.Errorf("%w: no active unpaused prompts to run", domain.ErrValidation)
	}

	if s.dfs == nil || !s.dfs.IsConfigured(ctx) {
		return RunCheckResult{}, ErrProviderNotConfigured("DataForSEO credentials are not configured")
	}

	est := calculateCostEstimate(len(selectedPrompts), tracker.ActiveEngines, tracker.ScheduleInterval)
	requiredCostUSD := est.RunNowCostUSD
	if trigger == RunTriggerScheduled {
		requiredCostUSD = est.ScheduledCostUSD
	}

	if callerMaxCostUSD != nil && round6(requiredCostUSD) > round6(*callerMaxCostUSD) {
		return RunCheckResult{}, ErrCostLimitExceeded(
			fmt.Sprintf("estimated run cost $%.6f exceeds max_cost_usd $%.6f", requiredCostUSD, *callerMaxCostUSD),
		)
	}
	if s.budget != nil {
		if bErr := s.budget.CheckBudget(ctx, project.ID, requiredCostUSD, callerMaxCostUSD); bErr != nil {
			return RunCheckResult{}, wrapBudgetError(bErr)
		}
	}

	if s.jobs == nil {
		return RunCheckResult{}, fmt.Errorf("%w: jobs enqueuer is not initialized", domain.ErrValidation)
	}

	now := s.nowUTC()
	runID := uuid.New()
	targetBrand := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, &tracker)

	obs := make([]Observation, 0, len(selectedPrompts)*len(tracker.ActiveEngines))
	for _, p := range selectedPrompts {
		branded := PromptIsBranded(p.Text, targetBrand)
		for _, eng := range tracker.ActiveEngines {
			obs = append(obs, Observation{
				ID:               uuid.New(),
				ProjectID:        project.ID,
				RunID:            runID,
				PromptID:         p.ID,
				Engine:           eng,
				Branded:          branded,
				CollectionStatus: CollectionStatusPending,
				RawMetadataJSON:  json.RawMessage("{}"),
				CreatedAt:        now,
				UpdatedAt:        now,
			})
		}
	}

	createdRun, err := s.repo.CreateRunWithObservations(ctx, Run{
		ID:                 runID,
		ProjectID:          project.ID,
		TrackerID:          tracker.ID,
		Trigger:            trigger,
		Status:             RunStatusQueued,
		CountryCode:        tracker.CountryCode,
		LocationCode:       tracker.LocationCode,
		LanguageCode:       tracker.LanguageCode,
		EnginesSnapshot:    slices.Clone(tracker.ActiveEngines),
		EvaluatorMode:      s.currentEvaluatorMode(),
		EvaluatorDegraded:  false,
		LateReadDeadlineAt: now.Add(LateReadWindow),
		CreatedAt:          now,
	}, obs)
	if err != nil {
		return RunCheckResult{}, err
	}

	payloadBytes, err := json.Marshal(AIVisibilityJobPayload{
		ProjectID: project.ID,
		TrackerID: tracker.ID,
		RunID:     createdRun.ID,
		Trigger:   trigger,
	})
	if err != nil {
		s.abortUnenqueuedRun(ctx, createdRun, "ENQUEUE_FAILED", err.Error(), now)
		return RunCheckResult{}, fmt.Errorf("%w: marshal ai visibility job payload: %v", domain.ErrValidation, err)
	}

	projCopy := project.ID
	job, err := s.jobs.Enqueue(ctx, jobs.EnqueueRequest{
		ProjectID: &projCopy,
		JobType:   JobTypeAIVisibility,
		Payload:   json.RawMessage(payloadBytes),
	})
	if err != nil {
		s.abortUnenqueuedRun(ctx, createdRun, "ENQUEUE_FAILED", err.Error(), now)
		return RunCheckResult{}, err
	}

	if err := s.repo.AttachRunJob(ctx, createdRun.ID, job.ID); err != nil {
		return RunCheckResult{}, err
	}
	jobIDCopy := job.ID
	createdRun.JobID = &jobIDCopy

	return RunCheckResult{
		Run:   RunToView(createdRun, pollAfterPtr(createdRun.Status)),
		JobID: job.ID,
	}, nil
}

func (s *ConfigService) abortUnenqueuedRun(ctx context.Context, run Run, code, msg string, now time.Time) {
	_, _ = s.repo.FailPendingObservations(ctx, run.ID, code, msg, now)
	_, _ = s.repo.RecomputeRunCounts(ctx, run.ID, run.EvaluatorMode, run.EvaluatorDegraded, true, now)
}

func wrapBudgetError(err error) error {
	if err == nil {
		return nil
	}
	var aiErr *AiVisibilityError
	if errors.As(err, &aiErr) {
		return err
	}
	if errors.Is(err, domain.ErrBudgetExceeded) {
		return ErrCostLimitExceeded(err.Error())
	}
	return err
}

func engineUnitCosts(eng Engine) (scheduledUSD, liveUSD float64) {
	switch eng {
	case EngineClaude:
		return CostClaude, CostClaude
	case EnginePerplexity:
		return CostPerplexity, CostPerplexity
	default:
		return CostScheduledTrackAB, CostLiveTrackAB
	}
}

func checksPerMonthForInterval(interval ScheduleInterval) int {
	switch interval {
	case ScheduleIntervalDaily:
		return 30
	case ScheduleIntervalMonthly:
		return 1
	default:
		return 4
	}
}

func calculateCostEstimate(promptCount int, engines []Engine, interval ScheduleInterval) CostEstimate {
	if !IsValidScheduleInterval(interval) {
		interval = ScheduleIntervalWeekly
	}
	var perPromptScheduled, perPromptLive float64
	hasTrackC := false
	for _, eng := range engines {
		sched, live := engineUnitCosts(eng)
		perPromptScheduled += sched
		perPromptLive += live
		if EngineTrack(eng) == "track_c" {
			hasTrackC = true
		}
	}

	observations := promptCount * len(engines)
	scheduledCostUSD := round6(float64(promptCount) * perPromptScheduled)
	runNowCostUSD := round6(float64(promptCount) * perPromptLive)
	costCredits := int(math.Round(scheduledCostUSD * 1000.0))
	runNowCostCredits := int(math.Round(runNowCostUSD * 1000.0))
	checksPerMonth := checksPerMonthForInterval(interval)
	monthlyCostUSD := round6(scheduledCostUSD * float64(checksPerMonth))

	warnings := make([]string, 0, 2)
	if promptCount == 0 {
		warnings = append(warnings, "No active unpaused prompts selected.")
	}
	if hasTrackC {
		warnings = append(warnings, "Claude and Perplexity use live Model API ceiling estimates.")
	}

	return CostEstimate{
		PromptCount:       promptCount,
		EngineCount:       len(engines),
		Observations:      observations,
		ScheduledCostUSD:  scheduledCostUSD,
		RunNowCostUSD:     runNowCostUSD,
		CostCredits:       costCredits,
		RunNowCostCredits: runNowCostCredits,
		ScheduleInterval:  interval,
		ChecksPerMonth:    checksPerMonth,
		MonthlyCostUSD:    monthlyCostUSD,
		Currency:          "USD",
		Warnings:          warnings,
	}
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

func pollAfterPtr(status string) *int {
	if status == RunStatusQueued || status == RunStatusRunning {
		v := defaultActivePollInterval
		return &v
	}
	return nil
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func resolveEffectiveTargetDomain(projectDomain, trackerDomain *string) string {
	if trackerDomain != nil {
		if d := normalizeBareHost(*trackerDomain); d != "" {
			return d
		}
	}
	if projectDomain != nil {
		if d := normalizeBareHost(*projectDomain); d != "" {
			return d
		}
	}
	return ""
}

func validateAndDedupeAliases(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		cleaned := strings.TrimSpace(domain.SanitizeNUL(entry))
		if cleaned == "" {
			continue
		}
		if utf8.RuneCountInString(cleaned) > maxTrackerBrandNameRunes {
			return nil, fmt.Errorf("%w: brand alias must not exceed %d characters", domain.ErrValidation, maxTrackerBrandNameRunes)
		}
		key := strings.ToLower(cleaned)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cleaned)
	}
	if len(out) > MaxBrandAliases {
		return nil, fmt.Errorf("%w: brand_aliases cannot exceed %d entries", domain.ErrValidation, MaxBrandAliases)
	}
	return out, nil
}

func validateTrackerCompetitors(raw []TrackerCompetitor) ([]TrackerCompetitor, error) {
	if len(raw) > maxTrackerCompetitors {
		return nil, fmt.Errorf("%w: competitors cannot exceed %d entries", domain.ErrValidation, maxTrackerCompetitors)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]TrackerCompetitor, 0, len(raw))
	for _, c := range raw {
		dom, err := projects.NormalizeDomain(domain.SanitizeNUL(c.Domain))
		if err != nil {
			return nil, err
		}
		if _, dup := seen[dom]; dup {
			continue
		}
		seen[dom] = struct{}{}
		name := strings.TrimSpace(domain.SanitizeNUL(c.Name))
		if name == "" {
			name = dom
		}
		if utf8.RuneCountInString(name) > maxTrackerBrandNameRunes {
			return nil, fmt.Errorf("%w: competitor name must not exceed %d characters", domain.ErrValidation, maxTrackerBrandNameRunes)
		}
		aliases, aErr := validateAndDedupeAliases(c.Aliases)
		if aErr != nil {
			return nil, aErr
		}
		out = append(out, TrackerCompetitor{
			Name:    name,
			Domain:  dom,
			Aliases: aliases,
		})
	}
	return out, nil
}

func validateAndDedupeEngines(raw []Engine) ([]Engine, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: at least one AI engine must be selected", domain.ErrValidation)
	}
	seen := make(map[Engine]struct{}, len(raw))
	out := make([]Engine, 0, len(raw))
	for _, e := range raw {
		eng := Engine(strings.TrimSpace(domain.SanitizeNUL(string(e))))
		if !IsValidEngine(eng) {
			return nil, fmt.Errorf("%w: unsupported AI engine %q", domain.ErrValidation, e)
		}
		if _, dup := seen[eng]; dup {
			continue
		}
		seen[eng] = struct{}{}
		out = append(out, eng)
	}
	if len(out) == 0 || len(out) > len(AllEngines()) {
		return nil, fmt.Errorf("%w: engines must contain between 1 and %d entries", domain.ErrValidation, len(AllEngines()))
	}
	return out, nil
}

func validateEnginesForMarket(engines []Engine, countryCode string, locationCode int) error {
	cc := strings.ToUpper(strings.TrimSpace(countryCode))
	for _, eng := range engines {
		switch eng {
		case EngineChatGPT:
			if slices.Contains(chatGPTUnsupportedLocations, locationCode) {
				return ErrUnsupportedMarket(fmt.Sprintf("engine %q does not support location_code %d (%s)", eng, locationCode, cc))
			}
		case EngineClaude:
			if _, ok := claudeAllowedCountrySet[cc]; !ok || slices.Contains(claudeUnsupportedLocations, locationCode) {
				return ErrUnsupportedMarket(fmt.Sprintf("engine %q does not support market %s (%d)", eng, cc, locationCode))
			}
		}
	}
	return nil
}

func resolveDefaultTrackerMarket(project ProjectMeta, engines []Engine) (string, int, string) {
	fallback := &projects.MarketDefaults{
		Country:      project.DefaultCountry,
		LocationCode: project.LocationCode,
		Language:     project.DefaultLanguage,
	}
	country, locCode, lang, err := projects.ResolveMarket(nil, nil, nil, fallback)
	if err != nil || validateEnginesForMarket(engines, country, locCode) != nil {
		return projects.DefaultCountry, projects.DefaultLocationCode, projects.DefaultLanguage
	}
	return country, locCode, lang
}

// computeInitialNextCheckAt picks a deterministic instant >= 7 full days ahead
// within the 04:00-10:00 UTC collection window.
func computeInitialNextCheckAt(projectID uuid.UUID, now time.Time) time.Time {
	nowUTC := now.UTC()
	minTarget := nowUTC.Add(7 * 24 * time.Hour)

	h := fnv.New32a()
	_, _ = h.Write(projectID[:])
	offsetMinutes := int(binary.BigEndian.Uint32(h.Sum(nil)) % 360) // 0..359 minutes inside 04:00..09:59 UTC

	dayWindowStart := time.Date(minTarget.Year(), minTarget.Month(), minTarget.Day(), 4, 0, 0, 0, time.UTC)
	candidate := dayWindowStart.Add(time.Duration(offsetMinutes) * time.Minute)
	if candidate.Before(minTarget) {
		candidate = candidate.AddDate(0, 0, 1)
	}
	return candidate.UTC()
}

func computeNextScheduleTime(now time.Time, interval ScheduleInterval, st *ScheduleTime) (time.Time, error) {
	kind, cronExpr, intervalSec, tz, err := buildScheduleSpec(interval, st)
	if err != nil {
		return time.Time{}, err
	}
	if kind == jobs.ScheduleKindCron && cronExpr != nil {
		return jobs.NextCronTime(*cronExpr, tz, now.UTC())
	}
	return now.UTC().Add(time.Duration(*intervalSec) * time.Second), nil
}

func validateAndPlanPromptMutations(
	existingActive []Prompt,
	items []PromptPatchItem,
	archiveIDs []uuid.UUID,
) ([]PromptMutationOp, []uuid.UUID, error) {
	activeByID := make(map[uuid.UUID]Prompt, len(existingActive))
	activeByText := make(map[string]uuid.UUID, len(existingActive))
	for _, p := range existingActive {
		if p.ArchivedAt != nil {
			continue
		}
		activeByID[p.ID] = p
		activeByText[p.Text] = p.ID
	}

	// Deduplicate archive IDs and apply archives first (matching ApplyPromptMutations transaction order).
	cleanArchiveIDs := make([]uuid.UUID, 0, len(archiveIDs))
	archiveSeen := make(map[uuid.UUID]struct{}, len(archiveIDs))
	for _, aid := range archiveIDs {
		if aid == uuid.Nil {
			continue
		}
		if _, dup := archiveSeen[aid]; dup {
			continue
		}
		archiveSeen[aid] = struct{}{}
		cleanArchiveIDs = append(cleanArchiveIDs, aid)
		if existingP, ok := activeByID[aid]; ok {
			delete(activeByID, aid)
			if curOwner, ok := activeByText[existingP.Text]; ok && curOwner == aid {
				delete(activeByText, existingP.Text)
			}
		}
	}

	ops := make([]PromptMutationOp, 0, len(items))
	for _, item := range items {
		text := strings.TrimSpace(domain.SanitizeNUL(item.Text))
		textRunes := utf8.RuneCountInString(text)
		if textRunes < 1 || textRunes > MaxPromptLength {
			return nil, nil, fmt.Errorf("%w: prompt text must be between 1 and %d characters", domain.ErrValidation, MaxPromptLength)
		}

		if item.ID != nil {
			oldPrompt, ok := activeByID[*item.ID]
			if !ok {
				return nil, nil, fmt.Errorf("%w: prompt %s not found", domain.ErrNotFound, *item.ID)
			}

			topic := oldPrompt.Topic
			if item.Topic != nil {
				t := strings.TrimSpace(domain.SanitizeNUL(*item.Topic))
				if t == "" {
					t = DefaultTopic
				}
				topic = t
			}
			if utf8.RuneCountInString(topic) > MaxTopicLength {
				return nil, nil, fmt.Errorf("%w: topic must not exceed %d characters", domain.ErrValidation, MaxTopicLength)
			}

			paused := oldPrompt.Paused
			if item.Paused != nil {
				paused = *item.Paused
			}

			if text != oldPrompt.Text {
				if ownerID, dup := activeByText[text]; dup && ownerID != oldPrompt.ID {
					return nil, nil, ErrDuplicatePrompt("")
				}
				delete(activeByText, oldPrompt.Text)
				delete(activeByID, oldPrompt.ID)

				simID := uuid.New()
				activeByID[simID] = Prompt{ID: simID, Topic: topic, Text: text, Paused: paused}
				activeByText[text] = simID
			} else {
				oldPrompt.Topic = topic
				oldPrompt.Paused = paused
				activeByID[oldPrompt.ID] = oldPrompt
			}

			idCopy := *item.ID
			ops = append(ops, PromptMutationOp{
				ID:     &idCopy,
				Text:   text,
				Topic:  topic,
				Paused: paused,
			})
			continue
		}

		topic := DefaultTopic
		if item.Topic != nil {
			if t := strings.TrimSpace(domain.SanitizeNUL(*item.Topic)); t != "" {
				topic = t
			}
		}
		if utf8.RuneCountInString(topic) > MaxTopicLength {
			return nil, nil, fmt.Errorf("%w: topic must not exceed %d characters", domain.ErrValidation, MaxTopicLength)
		}
		paused := false
		if item.Paused != nil {
			paused = *item.Paused
		}

		if _, exists := activeByText[text]; !exists {
			simID := uuid.New()
			activeByID[simID] = Prompt{ID: simID, Topic: topic, Text: text, Paused: paused}
			activeByText[text] = simID
		}

		ops = append(ops, PromptMutationOp{
			ID:     nil,
			Text:   text,
			Topic:  topic,
			Paused: paused,
		})
	}

	if len(activeByID) > MaxActivePrompts {
		return nil, nil, ErrPromptLimit(fmt.Sprintf("active prompts (%d) exceed maximum of %d", len(activeByID), MaxActivePrompts))
	}
	topicNorms := make(map[string]struct{}, len(activeByID))
	for _, p := range activeByID {
		topicNorms[NormalizeSuggestion(p.Topic)] = struct{}{}
	}
	if len(topicNorms) > MaxActiveTopics {
		return nil, nil, ErrTopicLimit(fmt.Sprintf("active topics (%d) exceed maximum of %d", len(topicNorms), MaxActiveTopics))
	}

	return ops, cleanArchiveIDs, nil
}

func simulatePatchedActivePrompts(existingActive []Prompt, items []PromptPatchItem, archiveIDs []uuid.UUID) ([]Prompt, error) {
	ops, cleanArchiveIDs, err := validateAndPlanPromptMutations(existingActive, items, archiveIDs)
	if err != nil {
		return nil, err
	}

	activeByID := make(map[uuid.UUID]Prompt, len(existingActive))
	activeByText := make(map[string]uuid.UUID, len(existingActive))
	for _, p := range existingActive {
		if p.ArchivedAt != nil {
			continue
		}
		activeByID[p.ID] = p
		activeByText[p.Text] = p.ID
	}
	for _, aid := range cleanArchiveIDs {
		if p, ok := activeByID[aid]; ok {
			delete(activeByID, aid)
			if owner, ok := activeByText[p.Text]; ok && owner == aid {
				delete(activeByText, p.Text)
			}
		}
	}
	for _, op := range ops {
		if op.ID != nil {
			old := activeByID[*op.ID]
			if op.Text == old.Text {
				old.Topic = op.Topic
				old.Paused = op.Paused
				activeByID[old.ID] = old
			} else {
				delete(activeByText, old.Text)
				delete(activeByID, old.ID)
				newID := uuid.New()
				activeByID[newID] = Prompt{ID: newID, Topic: op.Topic, Text: op.Text, Paused: op.Paused}
				activeByText[op.Text] = newID
			}
			continue
		}
		if _, exists := activeByText[op.Text]; exists {
			continue
		}
		newID := uuid.New()
		activeByID[newID] = Prompt{ID: newID, Topic: op.Topic, Text: op.Text, Paused: op.Paused}
		activeByText[op.Text] = newID
	}

	out := make([]Prompt, 0, len(activeByID))
	for _, p := range activeByID {
		out = append(out, p)
	}
	return out, nil
}

func selectPromptsForRun(activePrompts []Prompt, promptIDs []uuid.UUID) ([]Prompt, error) {
	if len(promptIDs) == 0 {
		out := make([]Prompt, 0, len(activePrompts))
		for _, p := range activePrompts {
			if p.ArchivedAt == nil && !p.Paused {
				out = append(out, p)
			}
		}
		return out, nil
	}

	byID := make(map[uuid.UUID]Prompt, len(activePrompts))
	for _, p := range activePrompts {
		if p.ArchivedAt == nil {
			byID[p.ID] = p
		}
	}
	seen := make(map[uuid.UUID]struct{}, len(promptIDs))
	out := make([]Prompt, 0, len(promptIDs))
	for _, id := range promptIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		p, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: prompt %s not found in active tracker prompts", domain.ErrNotFound, id)
		}
		out = append(out, p)
	}
	return out, nil
}

func isBlankCSVRow(rec []string) bool {
	for _, cell := range rec {
		if strings.TrimSpace(domain.SanitizeNUL(cell)) != "" {
			return false
		}
	}
	return true
}

func estimateGeneratePromptsUpperBoundUSD(promptBytes int) float64 {
	// Conservative upper bound matching external.OperationLLMChatCompletions default tier
	// ($5/1M input tokens, $20/1M output tokens, 2000 max output tokens).
	estInputTokens := math.Ceil(float64(promptBytes)/3.5) + 64
	return round6((estInputTokens*5.0 + float64(defaultLLMGenerateMaxTokens)*20.0) / 1_000_000.0)
}

func buildGeneratePromptsMessages(
	targetBrand domain.AIVisibilityBrandSpec,
	country string,
	locationCode int,
	lang string,
	requestedTopic string,
	sections []ProjectSection,
	competitors []ProjectCompetitor,
	existingTopics []string,
	existingPrompts []Prompt,
	excludePrompts []string,
) (systemPrompt, userPrompt string) {
	systemPrompt = "You are a B2B SaaS GEO visibility strategist. Generate up to 5 neutral, non-branded buyer search prompts that B2B decision-makers ask AI assistants when researching software solutions in this category. Never generate consumer retail prompts. Return strict JSON: {\"name\": \"<concise topic name>\", \"prompts\": [\"...\"]}."

	var b strings.Builder
	fmt.Fprintf(&b, "Target brand: %s (domain: %s)\n", targetBrand.Name, targetBrand.Domain)
	fmt.Fprintf(&b, "Market: %s (location_code=%d, language=%s)\n", country, locationCode, lang)
	if requestedTopic != "" {
		fmt.Fprintf(&b, "Requested topic: %s\n", requestedTopic)
	}
	if len(sections) > 0 {
		b.WriteString("\nProject context sections:\n")
		for _, sec := range sections {
			content := truncateRunes(strings.TrimSpace(domain.SanitizeNUL(sec.Content)), MaxGenerateSectionRunes)
			if content == "" {
				continue
			}
			heading := sec.Key
			if sec.Title != nil && strings.TrimSpace(*sec.Title) != "" {
				heading = strings.TrimSpace(domain.SanitizeNUL(*sec.Title))
			}
			fmt.Fprintf(&b, "## %s\n%s\n\n", heading, content)
		}
	}
	if len(competitors) > 0 {
		b.WriteString("Known competitors:\n")
		for _, c := range competitors {
			name := c.Domain
			if c.Name != nil && strings.TrimSpace(*c.Name) != "" {
				name = strings.TrimSpace(domain.SanitizeNUL(*c.Name))
			}
			fmt.Fprintf(&b, "- %s (%s)\n", name, c.Domain)
		}
		b.WriteByte('\n')
	}
	if len(existingTopics) > 0 {
		fmt.Fprintf(&b, "Existing topics: %s\n", strings.Join(existingTopics, ", "))
	}
	if len(existingPrompts) > 0 {
		b.WriteString("Already tracked prompts (do not repeat):\n")
		limit := min(len(existingPrompts), 50)
		for _, p := range existingPrompts[:limit] {
			fmt.Fprintf(&b, "- %s\n", p.Text)
		}
	}
	if len(excludePrompts) > 0 {
		b.WriteString("Explicitly excluded prompts (do not generate):\n")
		for _, ex := range excludePrompts {
			if trimmed := strings.TrimSpace(domain.SanitizeNUL(ex)); trimmed != "" {
				fmt.Fprintf(&b, "- %s\n", trimmed)
			}
		}
	}
	return systemPrompt, b.String()
}
