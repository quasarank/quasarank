package aivis

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
)

// ChargedUpstreamError wraps a charged upstream provider error so internal/app/aivis
// can inspect upstream status metadata without importing internal/infra/external.
type ChargedUpstreamError struct {
	UpstreamStatusCode int
	ParseError         bool
	IsInvalidField     bool
	Err                error
}

// Error returns the wrapped upstream error text or a concise fallback summary.
func (e *ChargedUpstreamError) Error() string {
	if e == nil {
		return "charged upstream error"
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("charged upstream error (status %d)", e.UpstreamStatusCode)
}

// Unwrap exposes the underlying provider error so callers can inspect concrete
// infrastructure error types or domain sentinels via errors.As / errors.Is.
func (e *ChargedUpstreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ModelSlug identifies a DataForSEO AI Optimization LLM Responses engine slug.
type ModelSlug string

const (
	ModelSlugChatGPT    ModelSlug = "chat_gpt"
	ModelSlugClaude     ModelSlug = "claude"
	ModelSlugGemini     ModelSlug = "gemini"
	ModelSlugPerplexity ModelSlug = "perplexity"
)

// EngineToModelSlug maps a tracked Engine to its DataForSEO LLM Responses model slug.
func EngineToModelSlug(engine Engine) (ModelSlug, bool) {
	switch engine {
	case EngineChatGPT:
		return ModelSlugChatGPT, true
	case EngineClaude:
		return ModelSlugClaude, true
	case EngineGemini:
		return ModelSlugGemini, true
	case EnginePerplexity:
		return ModelSlugPerplexity, true
	default:
		return "", false
	}
}

// TaskOutcomeState describes the lifecycle state returned by free task_get polling.
type TaskOutcomeState string

const (
	TaskOutcomePending   TaskOutcomeState = "pending"
	TaskOutcomeCompleted TaskOutcomeState = "completed"
	TaskOutcomeFailed    TaskOutcomeState = "failed"
)

// TrackingTaskItem carries one prompt + correlation tag inside a Track A/B standard task_post batch.
type TrackingTaskItem struct {
	Tag    string `json:"tag"`
	Prompt string `json:"prompt"`
}

// TrackingTaskPostReq submits a batch of up to 100 Track A/B standard-queue tasks.
type TrackingTaskPostReq struct {
	ProjectID    uuid.UUID          `json:"project_id"`
	Engine       Engine             `json:"engine"`
	LocationCode int                `json:"location_code"`
	LanguageCode string             `json:"language_code"`
	Tasks        []TrackingTaskItem `json:"tasks"`
}

// TrackingTaskPosted reports upstream acceptance or rejection for a single posted task.
type TrackingTaskPosted struct {
	Tag                string  `json:"tag"`
	TaskID             string  `json:"task_id"`
	Accepted           bool    `json:"accepted"`
	UpstreamStatusCode int     `json:"upstream_status_code"`
	StatusMessage      string  `json:"status_message,omitempty"`
	CostUSD            float64 `json:"cost_usd"`
}

// TrackingTaskPostResp summarizes a Track A/B standard task_post batch submission.
type TrackingTaskPostResp struct {
	Tasks         []TrackingTaskPosted `json:"tasks"`
	ActualCostUSD float64              `json:"actual_cost_usd"`
}

// TrackingLiveReq executes one live Track A/B tracking collection call.
type TrackingLiveReq struct {
	ProjectID    uuid.UUID `json:"project_id"`
	Engine       Engine    `json:"engine"`
	Prompt       string    `json:"prompt"`
	LocationCode int       `json:"location_code"`
	LanguageCode string    `json:"language_code"`
	Tag          string    `json:"tag,omitempty"`
}

// TrackingLiveResp carries the raw task result and settled cost of a live Track A/B call.
type TrackingLiveResp struct {
	TaskID             string          `json:"task_id"`
	NoResults          bool            `json:"no_results"`
	UpstreamStatusCode int             `json:"upstream_status_code"`
	StatusMessage      string          `json:"status_message,omitempty"`
	Result             json.RawMessage `json:"result,omitempty"`
	ActualCostUSD      float64         `json:"actual_cost_usd"`
}

// TrackingTaskOutcome carries the result of a budget-bypassing free Track A/B task_get poll.
type TrackingTaskOutcome struct {
	State              TaskOutcomeState `json:"state"`
	Retryable          bool             `json:"retryable"`
	NoResults          bool             `json:"no_results"`
	TaskID             string           `json:"task_id,omitempty"`
	UpstreamStatusCode int              `json:"upstream_status_code"`
	StatusMessage      string           `json:"status_message,omitempty"`
	Result             json.RawMessage  `json:"result,omitempty"`
}

// LLMResponseReq invokes a paid Track C / Prompt Explorer live LLM Responses endpoint.
type LLMResponseReq struct {
	ProjectID               uuid.UUID `json:"project_id"`
	Slug                    ModelSlug `json:"slug"`
	ModelName               string    `json:"model_name"`
	UserPrompt              string    `json:"user_prompt"`
	WebSearch               bool      `json:"web_search"`
	ForceWebSearch          bool      `json:"force_web_search,omitempty"`
	WebSearchCountryISOCode string    `json:"web_search_country_iso_code,omitempty"`
	MaxOutputTokens         int       `json:"max_output_tokens,omitempty"`
	SystemMessage           string    `json:"system_message,omitempty"`
	Temperature             *float64  `json:"temperature,omitempty"`
	Tag                     string    `json:"tag,omitempty"`
}

// LLMResponseResult carries the raw task result and settled cost of an LLM Responses call.
type LLMResponseResult struct {
	TaskID             string          `json:"task_id"`
	ModelName          string          `json:"model_name"`
	UpstreamStatusCode int             `json:"upstream_status_code"`
	StatusMessage      string          `json:"status_message,omitempty"`
	Result             json.RawMessage `json:"result,omitempty"`
	ActualCostUSD      float64         `json:"actual_cost_usd"`
}

// MentionsTarget describes one target filter in Wave 30 DataForSEO LLM Mentions requests.
type MentionsTarget struct {
	Domain            string   `json:"domain,omitempty"`
	Keyword           string   `json:"keyword,omitempty"`
	SearchScope       []string `json:"search_scope,omitempty"`
	SearchFilter      string   `json:"search_filter,omitempty"`
	MatchType         string   `json:"match_type,omitempty"`
	IncludeSubdomains *bool    `json:"include_subdomains,omitempty"`
}

// MentionsSearchReq queries /v3/ai_optimization/llm_mentions/search/live.
type MentionsSearchReq struct {
	ProjectID    uuid.UUID        `json:"project_id"`
	Platform     string           `json:"platform,omitempty"`
	Target       []MentionsTarget `json:"target,omitempty"`
	LocationCode int              `json:"location_code,omitempty"`
	LanguageCode string           `json:"language_code,omitempty"`
	Limit        int              `json:"limit,omitempty"`
	Offset       int              `json:"offset,omitempty"`
	OrderBy      []string         `json:"order_by,omitempty"`
	Filters      []any            `json:"filters,omitempty"`
}

// MentionItem represents one mention item returned by MentionsSearch.
// AISearchVolume is strictly internal (json:"-") and must never be serialized to user-facing DTOs.
type MentionItem struct {
	Platform       string          `json:"platform,omitempty"`
	Question       string          `json:"question,omitempty"`
	Answer         string          `json:"answer,omitempty"`
	AISearchVolume int             `json:"-"`
	Sources        []RawCitation   `json:"sources,omitempty"`
	BrandEntities  []string        `json:"brand_entities,omitempty"`
	Raw            json.RawMessage `json:"raw,omitempty"`
}

// AggregatedMetricsReq queries /v3/ai_optimization/llm_mentions/aggregated_metrics/live.
type AggregatedMetricsReq struct {
	ProjectID         uuid.UUID        `json:"project_id"`
	Platform          string           `json:"platform,omitempty"`
	Target            []MentionsTarget `json:"target,omitempty"`
	LocationCode      int              `json:"location_code,omitempty"`
	LanguageCode      string           `json:"language_code,omitempty"`
	InternalListLimit int              `json:"internal_list_limit,omitempty"`
}

// AggregatedTotal carries aggregated mention totals for one brand or domain.
type AggregatedTotal struct {
	Mentions    int             `json:"mentions"`
	Impressions int             `json:"impressions"`
	HasData     bool            `json:"has_data"`
	Raw         json.RawMessage `json:"raw,omitempty"`
}

// TopPagesReq queries /v3/ai_optimization/llm_mentions/top_pages/live.
type TopPagesReq struct {
	ProjectID         uuid.UUID        `json:"project_id"`
	Platform          string           `json:"platform,omitempty"`
	Target            []MentionsTarget `json:"target,omitempty"`
	LocationCode      int              `json:"location_code,omitempty"`
	LanguageCode      string           `json:"language_code,omitempty"`
	LinksScope        string           `json:"links_scope,omitempty"`
	ItemsListLimit    int              `json:"items_list_limit,omitempty"`
	InternalListLimit int              `json:"internal_list_limit,omitempty"`
	Limit             int              `json:"limit,omitempty"`
}

// TopPagesItem represents one top cited page returned by TopPages.
type TopPagesItem struct {
	URL           string          `json:"url"`
	Domain        string          `json:"domain,omitempty"`
	Title         *string         `json:"title,omitempty"`
	Mentions      int             `json:"mentions"`
	SamplePrompts []string        `json:"sample_prompts,omitempty"`
	Raw           json.RawMessage `json:"raw,omitempty"`
}

// CrossAggregatedReq queries /v3/ai_optimization/llm_mentions/cross_aggregated_metrics/live.
type CrossAggregatedReq struct {
	ProjectID         uuid.UUID                   `json:"project_id"`
	Platform          string                      `json:"platform,omitempty"`
	AggregationKeys   map[string][]MentionsTarget `json:"aggregation_keys,omitempty"`
	LocationCode      int                         `json:"location_code,omitempty"`
	LanguageCode      string                      `json:"language_code,omitempty"`
	InternalListLimit int                         `json:"internal_list_limit,omitempty"`
}

// CrossAggregatedItem represents one keyed group returned by CrossAggregatedMetrics.
type CrossAggregatedItem struct {
	Key         string          `json:"key"`
	Mentions    int             `json:"mentions"`
	Impressions int             `json:"impressions"`
	HasData     bool            `json:"has_data"`
	Raw         json.RawMessage `json:"raw,omitempty"`
}

// WebsiteResearchCompetitor carries one verified competitor drafted by WebsiteResearcher.
type WebsiteResearchCompetitor struct {
	Name      string `json:"name"`
	Domain    string `json:"domain"`
	Notes     string `json:"notes"`
	SourceURL string `json:"source_url,omitempty"`
}

// WebsiteResearchDraft carries the decoupled website research draft consumed by StartResearchSetup.
type WebsiteResearchDraft struct {
	Name                string                      `json:"name"`
	Domain              string                      `json:"domain"`
	Overview            string                      `json:"overview"`
	Competitors         []WebsiteResearchCompetitor `json:"competitors"`
	PreserveCompetitors bool                        `json:"preserve_competitors"`
	SuggestedTopics     []SeededTopic               `json:"suggested_topics"`
	SuggestedKeywords   []string                    `json:"suggested_keywords"`
}

// WebsiteResearchOptions configures WebsiteResearcher.Research invocations from PromptResearch.
type WebsiteResearchOptions struct {
	PromptSavedTopics bool     `json:"prompt_saved_topics,omitempty"`
	EstimateOnly      bool     `json:"estimate_only,omitempty"`
	MaxCostUSD        *float64 `json:"max_cost_usd,omitempty"`
}

// WebsiteResearcher decouples PromptResearch.StartResearchSetup from *projctx.WebsiteService.
type WebsiteResearcher interface {
	Research(ctx context.Context, projectID uuid.UUID, website string, opts WebsiteResearchOptions) (WebsiteResearchDraft, error)
}

// GeneratedTopic holds the structured JSON result returned by GenerateTopicPrompts.
type GeneratedTopic struct {
	Name    string   `json:"name"`
	Prompts []string `json:"prompts"`
}

// DataForSEOAIClient is the decoupled consumer port for DataForSEO AI tracking, free task polling,
// free AI model catalog lookups, live LLM Responses, and Wave 30 LLM Mentions endpoints.
type DataForSEOAIClient interface {
	IsConfigured(ctx context.Context) bool
	// Paid Track A & B endpoints (atomic Reserve -> Settle owned by DataForSEOClient, Retryable: false)
	PostTrackingTasks(ctx context.Context, req TrackingTaskPostReq) (TrackingTaskPostResp, error)
	FetchTrackingLive(ctx context.Context, req TrackingLiveReq) (TrackingLiveResp, error)
	// Free auxiliary Track A & B polling (bypasses BudgetGuard)
	GetTrackingTaskResult(ctx context.Context, engine Engine, taskID string) (TrackingTaskOutcome, error)
	// Free auxiliary AI model catalog (bypasses BudgetGuard, cached 1h + snapshot fallback)
	ListLLMModels(ctx context.Context, slug ModelSlug) ([]string, error)
	ResolveLatestModelName(ctx context.Context, slug ModelSlug) (string, error)
	ValidateModelName(ctx context.Context, slug ModelSlug, modelName string) error
	// Paid Track C & Prompt Explorer endpoint (atomic Reserve -> Settle owned by DataForSEOClient, pre-validated)
	FetchLLMResponse(ctx context.Context, req LLMResponseReq) (LLMResponseResult, error)
	// Paid LLM Mentions endpoints consumed in Wave 30 Prompt Research & Brand Lookup (governed by BudgetGuard)
	MentionsSearch(ctx context.Context, req MentionsSearchReq) ([]MentionItem, float64, error)
	AggregatedMetrics(ctx context.Context, req AggregatedMetricsReq) (AggregatedTotal, float64, error)
	TopPages(ctx context.Context, req TopPagesReq) ([]TopPagesItem, float64, error)
	CrossAggregatedMetrics(ctx context.Context, req CrossAggregatedReq) ([]CrossAggregatedItem, float64, error)
}

// RelevanceLLMClient is the decoupled consumer port for structured JSON LLM completions.
type RelevanceLLMClient interface {
	IsConfigured(ctx context.Context) bool
	// Structured JSON completion returning {"relevant": [int]} for Wave 30 Stage-2 Prompt Research.
	FilterRelevantQuestionIDs(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) ([]int, float64, error)
	// Structured JSON completion returning {"name": string, "prompts": [string]} for GeneratePrompts.
	GenerateTopicPrompts(ctx context.Context, systemPrompt, userPrompt string, maxTokens int) (GeneratedTopic, float64, error)
}

// BudgetChecker delegates to the read-only BudgetGuard.CheckBudget (zero ledger reservation).
// Individual HTTP calls inside DataForSEOClient and LLMClient own atomic Reserve -> Settle in spend_ledger,
// preventing double-reservation when pre-checking multi-call runs.
type BudgetChecker interface {
	CheckBudget(ctx context.Context, projectID uuid.UUID, estimatedUpperBoundUSD float64, callerMaxCostUSD *float64) error
}

// ProjectContextReader decouples internal/app/aivis from concrete project and context services.
type ProjectContextReader interface {
	GetProject(ctx context.Context, projectID uuid.UUID) (ProjectMeta, error)
	ListSections(ctx context.Context, projectID uuid.UUID) ([]ProjectSection, error)
	ListCompetitors(ctx context.Context, projectID uuid.UUID) ([]ProjectCompetitor, error)
	GetBusinessOverview(ctx context.Context, projectID uuid.UUID) (string, error)
	ListResearchKeywords(ctx context.Context, projectID uuid.UUID) ([]string, error)
	ReplaceResearchKeywords(ctx context.Context, projectID uuid.UUID, keywords []string) error
}

// ScheduleSyncer decouples AI visibility tracker schedule synchronization from *jobs.Repository.
type ScheduleSyncer interface {
	UpsertTrackerSchedule(ctx context.Context, projectID, trackerID uuid.UUID, existingScheduleID *uuid.UUID, enabled bool, interval ScheduleInterval, scheduleTime *ScheduleTime, initialNextRunAt *time.Time) (scheduleID uuid.UUID, nextRunAt *time.Time, err error)
}

// JobEnqueuer decouples AI visibility run enqueueing from *jobs.Engine.
type JobEnqueuer interface {
	Enqueue(ctx context.Context, req jobs.EnqueueRequest) (jobs.Job, error)
}

// JobLookup decouples job status lookups (used during active run reconciliation) from *jobs.Repository.
type JobLookup interface {
	GetJob(ctx context.Context, jobID uuid.UUID) (jobs.Job, error)
}

type projectContextKey struct{}

// withProjectContext attaches a project UUID to ctx so adapters without an explicit projectID
// parameter (such as RelevanceLLMClient) still attribute spend_ledger rows to the project.
func withProjectContext(ctx context.Context, projectID uuid.UUID) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, projectContextKey{}, projectID)
}

// ProjectIDFromContext extracts the project UUID attached to ctx by internal/app/aivis, if any.
func ProjectIDFromContext(ctx context.Context) (uuid.UUID, bool) {
	if ctx == nil {
		return uuid.Nil, false
	}
	id, ok := ctx.Value(projectContextKey{}).(uuid.UUID)
	return id, ok && id != uuid.Nil
}
