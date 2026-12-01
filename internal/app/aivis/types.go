package aivis

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// Engine identifies one supported AI search engine tracked by AI Visibility.
type Engine string

const (
	EngineChatGPT          Engine = "chatgpt"
	EngineGemini           Engine = "gemini"
	EngineGoogleAIOverview Engine = "google_ai_overview"
	EngineGoogleAIMode     Engine = "google_ai_mode"
	EngineClaude           Engine = "claude"
	EnginePerplexity       Engine = "perplexity"
)

// AllEngines returns a defensive copy of all 6 supported AI visibility engines.
func AllEngines() []Engine {
	return []Engine{
		EngineChatGPT,
		EngineGemini,
		EngineGoogleAIOverview,
		EngineGoogleAIMode,
		EngineClaude,
		EnginePerplexity,
	}
}

// IsValidEngine reports whether e is one of the 6 supported AI visibility engines.
func IsValidEngine(e Engine) bool {
	switch e {
	case EngineChatGPT, EngineGemini, EngineGoogleAIOverview, EngineGoogleAIMode, EngineClaude, EnginePerplexity:
		return true
	default:
		return false
	}
}

// EngineTrack maps an engine to its acquisition track ("track_a" | "track_b" | "track_c").
func EngineTrack(e Engine) string {
	switch e {
	case EngineChatGPT, EngineGemini:
		return "track_a"
	case EngineGoogleAIOverview, EngineGoogleAIMode:
		return "track_b"
	case EngineClaude, EnginePerplexity:
		return "track_c"
	default:
		return ""
	}
}

var chatGPTUnsupportedLocations = []int{
	2016, 2162, 2166, 2184, 2275,
	2316, 2344, 2446, 2531, 2534,
	2535, 2570, 2574, 2580, 2612,
	2772, 2831, 2832, 2833, 2862,
}

var claudeAllowedCountries = []string{
	"AR", "AT", "AU", "BE", "BR", "CA", "CH", "CL", "CN",
	"DE", "DK", "ES", "FI", "FR", "GB", "HK", "ID", "IN",
	"IT", "JP", "KR", "MX", "MY", "NL", "NO", "NZ", "PH",
	"PL", "PT", "RU", "SA", "SE", "TR", "TW", "US", "ZA",
}

var claudeAllowedCountrySet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(claudeAllowedCountries))
	for _, cc := range claudeAllowedCountries {
		m[cc] = struct{}{}
	}
	return m
}()

var claudeUnsupportedLocations = func() []int {
	markets := projects.AllMarkets()
	out := make([]int, 0, len(markets))
	for _, m := range markets {
		if _, ok := claudeAllowedCountrySet[m.Country]; !ok {
			out = append(out, m.LocationCode)
		}
	}
	sort.Ints(out)
	return out
}()

// ChatGPTUnsupportedLocations returns the 20 project location codes unsupported by ChatGPT LLM Scraper.
func ChatGPTUnsupportedLocations() []int {
	return slices.Clone(chatGPTUnsupportedLocations)
}

// ClaudeAllowedCountries returns the 36 ISO 3166-1 alpha-2 country codes supported by Claude web search.
func ClaudeAllowedCountries() []string {
	return slices.Clone(claudeAllowedCountries)
}

// EngineUnsupportedLocationCodes returns the sorted slice of project location codes
// that cannot be collected by engine (20 for ChatGPT, 177 for Claude, 0 for others).
func EngineUnsupportedLocationCodes(engine Engine) []int {
	switch engine {
	case EngineChatGPT:
		return ChatGPTUnsupportedLocations()
	case EngineClaude:
		return slices.Clone(claudeUnsupportedLocations)
	default:
		return []int{}
	}
}

// MapEngineLanguage maps canonical project language codes to engine-specific upstream language codes.
func MapEngineLanguage(engine Engine, lang string) string {
	code := strings.TrimSpace(lang)
	switch engine {
	case EngineChatGPT:
		switch code {
		case "nb":
			return "no"
		case "tl":
			return "fil"
		}
	case EngineGemini, EngineGoogleAIMode:
		switch code {
		case "nb":
			return "no"
		case "tl":
			return "fil"
		case "pt":
			return "pt-BR"
		}
	}
	return code
}

// Hard caps, pricing constants, and job/event identifiers.
const (
	MaxActivePrompts      = 300
	MaxActiveTopics       = 30
	MaxPromptLength       = 2000
	MaxTopicLength        = 100
	DefaultTopic          = "General"
	MaxBrandAliases       = 20
	MaxManualRunCostUSD   = 100.0
	CostScheduledTrackAB  = 0.0012
	CostLiveTrackAB       = 0.0040
	CostClaude            = 0.1800
	CostPerplexity        = 0.0400
	SeededTrackingTopics  = 3
	SeededPromptsPerTopic = 5

	JobTypeAIVisibility = "ai_visibility_run"
	EventAIVisProgress  = "aivis.progress"
	LateReadWindow      = 23 * time.Hour
)

// ScheduleInterval identifies recurring schedule cadence for AI visibility trackers.
type ScheduleInterval string

const (
	ScheduleIntervalDaily   ScheduleInterval = "daily"
	ScheduleIntervalWeekly  ScheduleInterval = "weekly"
	ScheduleIntervalMonthly ScheduleInterval = "monthly"
)

// IsValidScheduleInterval reports whether v is a supported tracker schedule interval.
func IsValidScheduleInterval(v ScheduleInterval) bool {
	switch v {
	case ScheduleIntervalDaily, ScheduleIntervalWeekly, ScheduleIntervalMonthly:
		return true
	default:
		return false
	}
}

// ScheduleTime carries optional wall-clock schedule preferences for daily or weekly cron schedules.
type ScheduleTime struct {
	Hour     int    `json:"hour"`
	Minute   int    `json:"minute"`
	Weekday  *int   `json:"weekday,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

// Run trigger, status, observation status, source origin, and match source constants.
const (
	RunTriggerManual    = "manual"
	RunTriggerBaseline  = "baseline"
	RunTriggerScheduled = "scheduled"

	RunStatusQueued    = "queued"
	RunStatusRunning   = "running"
	RunStatusCompleted = "completed"
	RunStatusPartial   = "partial"
	RunStatusFailed    = "failed"

	CollectionStatusPending   = "pending"
	CollectionStatusCompleted = "completed"
	CollectionStatusFailed    = "failed"

	OutcomeStatusAnswered = "answered"
	OutcomeStatusNoAnswer = "no_answer"
	OutcomeStatusFailed   = "failed"

	SourceOriginReference  = "reference"
	SourceOriginInlineLink = "inline_link"
	SourceOriginAnnotation = "annotation"

	MatchSourceNone     = "none"
	MatchSourceProse    = "prose"
	MatchSourceCitation = "citation"
	MatchSourceBoth     = "both"
)

// Deterministic machine reason codes surfaced across REST, CLI, and MCP.
const (
	CodeTrackerRequired       = "TRACKER_REQUIRED"
	CodeBrandRequired         = "BRAND_REQUIRED"
	CodeUnsupportedMarket     = "UNSUPPORTED_MARKET"
	CodePromptLimit           = "PROMPT_LIMIT"
	CodeTopicLimit            = "TOPIC_LIMIT"
	CodePromptRequired        = "PROMPT_REQUIRED"
	CodeExportScope           = "EXPORT_SCOPE"
	CodeDuplicatePrompt       = "DUPLICATE_PROMPT"
	CodeRunInProgress         = "RUN_IN_PROGRESS"
	CodeRunNotFound           = "RUN_NOT_FOUND"
	CodeNoResults             = "NO_RESULTS"
	CodeCostLimitExceeded     = "COST_LIMIT_EXCEEDED"
	CodeProviderNotConfigured = "PROVIDER_NOT_CONFIGURED"
	CodeInvalidModelName      = "INVALID_MODEL_NAME"
	CodeEvaluatorUnavailable  = "EVALUATOR_UNAVAILABLE"
	CodeExportExpired         = "EXPORT_EXPIRED"
)

// AiVisibilityError wraps a canonical domain sentinel with a deterministic machine reason code.
type AiVisibilityError struct {
	Sentinel error
	Code     string
	Message  string
	RunID    *uuid.UUID
}

// Error returns the caller-facing message for this AI visibility error.
func (e *AiVisibilityError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	if e.Sentinel != nil {
		return e.Sentinel.Error()
	}
	return e.Code
}

// Unwrap exposes the underlying domain sentinel error for errors.Is / ErrorStatusAndCode / CLIExitCode.
func (e *AiVisibilityError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Sentinel
}

// NewError constructs a typed AiVisibilityError wrapping sentinel with a machine reason code.
func NewError(sentinel error, code, msg string) *AiVisibilityError {
	return &AiVisibilityError{
		Sentinel: sentinel,
		Code:     code,
		Message:  msg,
	}
}

// NewRunInProgressError constructs a conflict error carrying the active run's ID.
func NewRunInProgressError(runID uuid.UUID, msg string) *AiVisibilityError {
	var ptr *uuid.UUID
	if runID != uuid.Nil {
		id := runID
		ptr = &id
	}
	if strings.TrimSpace(msg) == "" {
		msg = "an AI visibility run is already in progress for this tracker"
	}
	return &AiVisibilityError{
		Sentinel: domain.ErrConflict,
		Code:     CodeRunInProgress,
		Message:  msg,
		RunID:    ptr,
	}
}

// ErrTrackerRequired constructs a TRACKER_REQUIRED validation error.
func ErrTrackerRequired(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "configure an AI visibility tracker first"
	}
	return NewError(domain.ErrValidation, CodeTrackerRequired, msg)
}

// ErrBrandRequired constructs a BRAND_REQUIRED validation error.
func ErrBrandRequired(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "a target brand domain is required"
	}
	return NewError(domain.ErrValidation, CodeBrandRequired, msg)
}

// ErrUnsupportedMarket constructs an UNSUPPORTED_MARKET validation error.
func ErrUnsupportedMarket(msg string) *AiVisibilityError {
	return NewError(domain.ErrValidation, CodeUnsupportedMarket, msg)
}

// ErrPromptLimit constructs a PROMPT_LIMIT validation error.
func ErrPromptLimit(msg string) *AiVisibilityError {
	return NewError(domain.ErrValidation, CodePromptLimit, msg)
}

// ErrTopicLimit constructs a TOPIC_LIMIT validation error.
func ErrTopicLimit(msg string) *AiVisibilityError {
	return NewError(domain.ErrValidation, CodeTopicLimit, msg)
}

// ErrPromptRequired constructs a PROMPT_REQUIRED validation error.
func ErrPromptRequired(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "prompt_id is required when include_history is true"
	}
	return NewError(domain.ErrValidation, CodePromptRequired, msg)
}

// ErrExportScope constructs an EXPORT_SCOPE validation error.
func ErrExportScope(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "include_history is not supported for run exports"
	}
	return NewError(domain.ErrValidation, CodeExportScope, msg)
}

// ErrDuplicatePrompt constructs a DUPLICATE_PROMPT conflict error.
func ErrDuplicatePrompt(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "an active prompt with this exact text already exists"
	}
	return NewError(domain.ErrConflict, CodeDuplicatePrompt, msg)
}

// ErrRunNotFound constructs a RUN_NOT_FOUND not-found error.
func ErrRunNotFound(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "AI visibility run not found"
	}
	return NewError(domain.ErrNotFound, CodeRunNotFound, msg)
}

// ErrNoResults constructs a NO_RESULTS not-found error.
func ErrNoResults(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "no AI visibility results found for this project"
	}
	return NewError(domain.ErrNotFound, CodeNoResults, msg)
}

// ErrCostLimitExceeded constructs a COST_LIMIT_EXCEEDED budget error.
func ErrCostLimitExceeded(msg string) *AiVisibilityError {
	return NewError(domain.ErrBudgetExceeded, CodeCostLimitExceeded, msg)
}

// ErrProviderNotConfigured constructs a PROVIDER_NOT_CONFIGURED error.
func ErrProviderNotConfigured(msg string) *AiVisibilityError {
	return NewError(domain.ErrExternalNotConfigured, CodeProviderNotConfigured, msg)
}

// ErrInvalidModelName constructs an INVALID_MODEL_NAME error.
func ErrInvalidModelName(msg string) *AiVisibilityError {
	return NewError(domain.ErrInvalidModelName, CodeInvalidModelName, msg)
}

// ErrEvaluatorUnavailable constructs an EVALUATOR_UNAVAILABLE error.
func ErrEvaluatorUnavailable(msg string) *AiVisibilityError {
	return NewError(domain.ErrRemoteUnavailable, CodeEvaluatorUnavailable, msg)
}

// ErrExportExpired constructs an EXPORT_EXPIRED error.
func ErrExportExpired(msg string) *AiVisibilityError {
	if strings.TrimSpace(msg) == "" {
		msg = "AI visibility export has expired"
	}
	return NewError(domain.ErrNotFound, CodeExportExpired, msg)
}

// ProjectMeta carries project identity and market defaults read through ProjectContextReader.
type ProjectMeta struct {
	ID                 uuid.UUID `json:"id"`
	Name               string    `json:"name"`
	BrandName          *string   `json:"brand_name,omitempty"`
	Domain             *string   `json:"domain,omitempty"`
	DefaultCountry     string    `json:"default_country"`
	LocationCode       int       `json:"location_code"`
	DefaultLanguage    string    `json:"default_language"`
	AIResearchKeywords *string   `json:"ai_research_keywords,omitempty"`
}

// ProjectSection carries one project qualitative context section for prompt generation.
type ProjectSection struct {
	Key     string  `json:"key"`
	Title   *string `json:"title,omitempty"`
	Content string  `json:"content"`
}

// ProjectCompetitor carries one project-level competitor entry read through ProjectContextReader.
type ProjectCompetitor struct {
	Domain string  `json:"domain"`
	Name   *string `json:"name,omitempty"`
	Notes  *string `json:"notes,omitempty"`
}

// SeededTopic carries a topic and buyer prompt suggestions for onboarding tracker seeding.
type SeededTopic struct {
	Name    string   `json:"name"`
	Prompts []string `json:"prompts"`
}

// TrackerCompetitor stores a tracker-level competitor override entry inside ai_trackers.competitors_json.
type TrackerCompetitor struct {
	Name    string   `json:"name"`
	Domain  string   `json:"domain"`
	Aliases []string `json:"aliases,omitempty"`
}

// Tracker mirrors one row in ai_trackers.
type Tracker struct {
	ID                uuid.UUID           `json:"id"`
	ProjectID         uuid.UUID           `json:"project_id"`
	TargetBrandName   *string             `json:"target_brand_name,omitempty"`
	TargetBrandDomain *string             `json:"target_brand_domain,omitempty"`
	BrandAliases      []string            `json:"brand_aliases"`
	Competitors       []TrackerCompetitor `json:"competitors"`
	Enabled           bool                `json:"enabled"`
	ActiveEngines     []Engine            `json:"active_engines"`
	CountryCode       string              `json:"country_code"`
	LocationCode      int                 `json:"location_code"`
	LanguageCode      string              `json:"language_code"`
	ScheduleInterval  ScheduleInterval    `json:"schedule_interval"`
	ScheduleID        *uuid.UUID          `json:"schedule_id,omitempty"`
	NextCheckAt       *time.Time          `json:"next_check_at,omitempty"`
	LastSkipReason    *string             `json:"last_skip_reason,omitempty"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// Prompt mirrors one immutable tracked prompt row in ai_prompts.
type Prompt struct {
	ID               uuid.UUID  `json:"id"`
	ProjectID        uuid.UUID  `json:"project_id"`
	TrackerID        uuid.UUID  `json:"tracker_id"`
	Topic            string     `json:"topic"`
	Text             string     `json:"text"`
	Paused           bool       `json:"paused"`
	ArchivedAt       *time.Time `json:"archived_at,omitempty"`
	ReplacesPromptID *uuid.UUID `json:"replaces_prompt_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// EngineRunCounts holds per-engine 3-state + pending observation counts for one run.
type EngineRunCounts struct {
	Expected int `json:"expected"`
	Answered int `json:"answered"`
	NoAnswer int `json:"no_answer"`
	Failed   int `json:"failed"`
	Pending  int `json:"pending"`
}

// Run mirrors one AI visibility collection run row in ai_runs.
type Run struct {
	ID                 uuid.UUID                  `json:"id"`
	ProjectID          uuid.UUID                  `json:"project_id"`
	TrackerID          uuid.UUID                  `json:"tracker_id"`
	JobID              *uuid.UUID                 `json:"job_id,omitempty"`
	Trigger            string                     `json:"trigger"`
	Status             string                     `json:"status"`
	CountryCode        string                     `json:"country_code"`
	LocationCode       int                        `json:"location_code"`
	LanguageCode       string                     `json:"language_code"`
	EnginesSnapshot    []Engine                   `json:"engines_snapshot"`
	ExpectedCount      int                        `json:"expected_count"`
	AnsweredCount      int                        `json:"answered_count"`
	NoAnswerCount      int                        `json:"no_answer_count"`
	FailedCount        int                        `json:"failed_count"`
	PendingCount       int                        `json:"pending_count"`
	EngineCounts       map[Engine]EngineRunCounts `json:"engine_counts"`
	EvaluatorMode      string                     `json:"evaluator_mode"`
	EvaluatorDegraded  bool                       `json:"evaluator_degraded"`
	LateReadDeadlineAt time.Time                  `json:"late_read_deadline_at"`
	CreatedAt          time.Time                  `json:"created_at"`
	CompletedAt        *time.Time                 `json:"completed_at,omitempty"`
}

// RunView is the transport-facing projection of Run returned by REST, CLI, and MCP.
type RunView struct {
	ID                 uuid.UUID                  `json:"id"`
	ProjectID          uuid.UUID                  `json:"project_id"`
	TrackerID          uuid.UUID                  `json:"tracker_id"`
	JobID              *uuid.UUID                 `json:"job_id,omitempty"`
	Trigger            string                     `json:"trigger"`
	Status             string                     `json:"status"`
	CountryCode        string                     `json:"country_code"`
	LocationCode       int                        `json:"location_code"`
	LanguageCode       string                     `json:"language_code"`
	Engines            []Engine                   `json:"engines"`
	ExpectedCount      int                        `json:"expected_count"`
	AnsweredCount      int                        `json:"answered_count"`
	NoAnswerCount      int                        `json:"no_answer_count"`
	FailedCount        int                        `json:"failed_count"`
	PendingCount       int                        `json:"pending_count"`
	EngineCounts       map[Engine]EngineRunCounts `json:"engine_counts"`
	EvaluatorMode      string                     `json:"evaluator_mode"`
	EvaluatorDegraded  bool                       `json:"evaluator_degraded"`
	LateReadDeadlineAt time.Time                  `json:"late_read_deadline_at"`
	PollAfterSeconds   *int                       `json:"poll_after_seconds,omitempty"`
	CreatedAt          time.Time                  `json:"created_at"`
	CompletedAt        *time.Time                 `json:"completed_at,omitempty"`
}

// RunToView projects a storage Run into a transport-safe RunView with non-nil slices and maps.
func RunToView(r Run, pollAfterSeconds *int) RunView {
	engines := slices.Clone(r.EnginesSnapshot)
	if engines == nil {
		engines = []Engine{}
	}
	counts := make(map[Engine]EngineRunCounts, len(r.EngineCounts))
	for k, v := range r.EngineCounts {
		counts[k] = v
	}
	return RunView{
		ID:                 r.ID,
		ProjectID:          r.ProjectID,
		TrackerID:          r.TrackerID,
		JobID:              r.JobID,
		Trigger:            r.Trigger,
		Status:             r.Status,
		CountryCode:        r.CountryCode,
		LocationCode:       r.LocationCode,
		LanguageCode:       r.LanguageCode,
		Engines:            engines,
		ExpectedCount:      r.ExpectedCount,
		AnsweredCount:      r.AnsweredCount,
		NoAnswerCount:      r.NoAnswerCount,
		FailedCount:        r.FailedCount,
		PendingCount:       r.PendingCount,
		EngineCounts:       counts,
		EvaluatorMode:      r.EvaluatorMode,
		EvaluatorDegraded:  r.EvaluatorDegraded,
		LateReadDeadlineAt: r.LateReadDeadlineAt,
		PollAfterSeconds:   pollAfterSeconds,
		CreatedAt:          r.CreatedAt,
		CompletedAt:        r.CompletedAt,
	}
}

// Observation mirrors one (run, prompt, engine) row in ai_observations.
type Observation struct {
	ID                uuid.UUID       `json:"id"`
	ProjectID         uuid.UUID       `json:"project_id"`
	RunID             uuid.UUID       `json:"run_id"`
	PromptID          uuid.UUID       `json:"prompt_id"`
	Engine            Engine          `json:"engine"`
	Branded           bool            `json:"branded"`
	CollectionStatus  string          `json:"collection_status"`
	OutcomeStatus     *string         `json:"outcome_status,omitempty"`
	ExternalTaskID    *string         `json:"external_task_id,omitempty"`
	ModelName         *string         `json:"model_name,omitempty"`
	RawAnswerMarkdown *string         `json:"raw_answer_markdown,omitempty"`
	CleanedAnswerText *string         `json:"cleaned_answer_text,omitempty"`
	RawMetadataJSON   json.RawMessage `json:"raw_metadata_json"`
	ErrorCode         *string         `json:"error_code,omitempty"`
	ErrorMessage      *string         `json:"error_message,omitempty"`
	CollectedAt       *time.Time      `json:"collected_at,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
}

// Source mirrors one normalized citation URL row in ai_sources.
type Source struct {
	ID            uuid.UUID `json:"id"`
	ProjectID     uuid.UUID `json:"project_id"`
	ObservationID uuid.UUID `json:"observation_id"`
	URL           string    `json:"url"`
	Domain        string    `json:"domain"`
	Title         *string   `json:"title,omitempty"`
	Rank          int       `json:"rank"`
	SourceOrigin  string    `json:"source_origin"`
	CreatedAt     time.Time `json:"created_at"`
}

// Match mirrors one point-in-time brand evaluation row in ai_matches.
type Match struct {
	ID                 uuid.UUID                     `json:"id"`
	ProjectID          uuid.UUID                     `json:"project_id"`
	ObservationID      uuid.UUID                     `json:"observation_id"`
	BrandName          string                        `json:"brand_name"`
	BrandDomain        string                        `json:"brand_domain"`
	IsTargetBrand      bool                          `json:"is_target_brand"`
	Mentioned          bool                          `json:"mentioned"`
	Cited              bool                          `json:"cited"`
	MatchSource        string                        `json:"match_source"`
	FirstMentionOffset *int                          `json:"first_mention_offset,omitempty"`
	HighlightSpans     []domain.AIVisibilityTextSpan `json:"highlight_spans"`
	Sentiment          *string                       `json:"sentiment,omitempty"`
	Score              *float64                      `json:"score,omitempty"`
	CreatedAt          time.Time                     `json:"created_at"`
}

// ObservationWithDetails joins one Observation with its prompt and run context plus optional sources/matches.
type ObservationWithDetails struct {
	Observation      Observation `json:"observation"`
	PromptText       string      `json:"prompt_text"`
	PromptTopic      string      `json:"prompt_topic"`
	PromptArchivedAt *time.Time  `json:"prompt_archived_at,omitempty"`
	RunCreatedAt     time.Time   `json:"run_created_at"`
	RunTrigger       string      `json:"run_trigger"`
	RunStatus        string      `json:"run_status"`
	RunCountryCode   string      `json:"run_country_code"`
	RunLocationCode  int         `json:"run_location_code"`
	RunLanguageCode  string      `json:"run_language_code"`
	Sources          []Source    `json:"sources"`
	Matches          []Match     `json:"matches"`
}

// PromptMutationOp represents one add or edit operation inside ApplyPromptMutations.
type PromptMutationOp struct {
	ID     *uuid.UUID `json:"id,omitempty"`
	Text   string     `json:"text"`
	Topic  string     `json:"topic"`
	Paused bool       `json:"paused"`
}

// PromptMutationResult summarizes immutable prompt additions, edits, restores, skips, and archives.
type PromptMutationResult struct {
	Created  int      `json:"created"`
	Updated  int      `json:"updated"`
	Restored int      `json:"restored"`
	Skipped  int      `json:"skipped"`
	Archived int      `json:"archived"`
	Prompts  []Prompt `json:"prompts"`
}

// RunCountsUpdate holds recomputed aggregate counts and status for an AI visibility run.
type RunCountsUpdate struct {
	ExpectedCount int                        `json:"expected_count"`
	AnsweredCount int                        `json:"answered_count"`
	NoAnswerCount int                        `json:"no_answer_count"`
	FailedCount   int                        `json:"failed_count"`
	PendingCount  int                        `json:"pending_count"`
	EngineCounts  map[Engine]EngineRunCounts `json:"engine_counts"`
	Status        string                     `json:"status"`
}

// ObservationEvidenceInput carries atomic observation update + sources + matches for PersistObservationEvidence.
type ObservationEvidenceInput struct {
	ProjectID         uuid.UUID       `json:"project_id"`
	ObservationID     uuid.UUID       `json:"observation_id"`
	CollectionStatus  string          `json:"collection_status"`
	OutcomeStatus     string          `json:"outcome_status"`
	ExternalTaskID    *string         `json:"external_task_id,omitempty"`
	ModelName         *string         `json:"model_name,omitempty"`
	RawAnswerMarkdown *string         `json:"raw_answer_markdown,omitempty"`
	CleanedAnswerText *string         `json:"cleaned_answer_text,omitempty"`
	RawMetadataJSON   json.RawMessage `json:"raw_metadata_json,omitempty"`
	ErrorCode         *string         `json:"error_code,omitempty"`
	ErrorMessage      *string         `json:"error_message,omitempty"`
	CollectedAt       time.Time       `json:"collected_at"`
	Sources           []Source        `json:"sources"`
	Matches           []Match         `json:"matches"`
}

// ResultsQueryFilter controls scoped filtering and pagination for QueryResults.
type ResultsQueryFilter struct {
	ProjectID      uuid.UUID   `json:"project_id"`
	RunID          *uuid.UUID  `json:"run_id,omitempty"`
	RunIDs         []uuid.UUID `json:"run_ids,omitempty"`
	Topic          string      `json:"topic,omitempty"`
	Engines        []Engine    `json:"engines,omitempty"`
	PromptID       *uuid.UUID  `json:"prompt_id,omitempty"`
	IncludeHistory bool        `json:"include_history,omitempty"`
	CompetitorGap  bool        `json:"competitor_gap,omitempty"`
	Branded        string      `json:"branded,omitempty"`
	OutcomeStatus  string      `json:"outcome_status,omitempty"`
	Offset         int         `json:"offset,omitempty"`
	Limit          int         `json:"limit,omitempty"`
}

// SourcesQueryFilter extends ResultsQueryFilter with source grouping and ownership filters.
type SourcesQueryFilter struct {
	ResultsQueryFilter
	GroupBy   string `json:"group_by,omitempty"`
	Ownership string `json:"ownership,omitempty"`
}

// TrendObservationRow carries one observation plus its run scope and target-brand match for trend calculation.
type TrendObservationRow struct {
	RunID             uuid.UUID `json:"run_id"`
	RunCreatedAt      time.Time `json:"run_created_at"`
	ObservationID     uuid.UUID `json:"observation_id"`
	PromptID          uuid.UUID `json:"prompt_id"`
	Engine            Engine    `json:"engine"`
	Branded           bool      `json:"branded"`
	CountryCode       string    `json:"country_code"`
	LocationCode      int       `json:"location_code"`
	LanguageCode      string    `json:"language_code"`
	CollectionStatus  string    `json:"collection_status"`
	OutcomeStatus     *string   `json:"outcome_status,omitempty"`
	TargetBrandName   *string   `json:"target_brand_name,omitempty"`
	TargetBrandDomain *string   `json:"target_brand_domain,omitempty"`
	TargetMentioned   bool      `json:"target_mentioned"`
	TargetCited       bool      `json:"target_cited"`
}

// ActiveRunJobState pairs an active (queued/running) AI visibility run with its linked jobs.status.
type ActiveRunJobState struct {
	Run       Run     `json:"run"`
	JobStatus *string `json:"job_status,omitempty"`
}
