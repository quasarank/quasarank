package domain

import (
	"context"
	"encoding/json"
)

const (
	// CapAuditPageAnalyzerExt identifies the extended technical audit analyzer slot.
	CapAuditPageAnalyzerExt = "audit.page_analyzer_ext"
	// CapSearchOpportunityScorer identifies the search opportunity scoring slot.
	CapSearchOpportunityScorer = "search.opportunity_scorer"
	// CapAIVisibilityEvaluator identifies the AI visibility evaluation slot.
	CapAIVisibilityEvaluator = "ai_visibility.evaluator"
	// CapContentSemanticProcessor identifies the semantic content processing slot.
	CapContentSemanticProcessor = "content.semantic_processor"
	// CapDataSERPEnrichment identifies the search/SERP data enrichment slot.
	CapDataSERPEnrichment = "data.serp_enrichment"
	// CapDataJSRenderer identifies the JavaScript page rendering slot.
	CapDataJSRenderer = "data.js_renderer"

	// SchemaVersionV1 is the wire protocol schema version for placeholder capability APIs.
	SchemaVersionV1 = "v1"

	// StatusOK indicates a successful capability execution.
	StatusOK = "ok"
	// StatusNotConfigured indicates a stub capability slot with no active implementation.
	StatusNotConfigured = "not_configured"
	// StatusError indicates an error envelope returned by a capability provider.
	StatusError = "error"
)

// AllCapabilities returns the 6 canonical placeholder capability slot identifiers.
func AllCapabilities() []string {
	return []string{
		CapAuditPageAnalyzerExt,
		CapSearchOpportunityScorer,
		CapAIVisibilityEvaluator,
		CapContentSemanticProcessor,
		CapDataSERPEnrichment,
		CapDataJSRenderer,
	}
}

// ProjectContextMeta conveys scoped project metadata on capability requests.
type ProjectContextMeta struct {
	Domain string `json:"domain,omitempty"`
	Locale string `json:"locale,omitempty"`
}

// CapabilityMeta records provider execution metadata returned with every capability response.
type CapabilityMeta struct {
	ProviderVersion string `json:"provider_version,omitempty"`
	LatencyMS       int64  `json:"latency_ms,omitempty"`
	Degraded        bool   `json:"degraded,omitempty"`
}

// CapabilityResult holds the generic wire-level result envelope for a capability invocation.
type CapabilityResult struct {
	Status        string          `json:"status"`
	Capability    string          `json:"capability"`
	SchemaVersion string          `json:"schema_version"`
	Result        json.RawMessage `json:"result,omitempty"`
	Meta          CapabilityMeta  `json:"meta"`
}

// --- 1. audit.page_analyzer_ext ---

// AuditExtPayload carries normalized page crawl inputs for extended audit analysis.
type AuditExtPayload struct {
	URL         string            `json:"url"`
	StatusCode  int               `json:"status_code,omitempty"`
	HTMLSnippet string            `json:"html_snippet,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// AuditExtAnalyzeRequest is the typed request for AuditExtAnalyzer.
type AuditExtAnalyzeRequest struct {
	ProjectContext ProjectContextMeta `json:"project_context"`
	Payload        AuditExtPayload    `json:"payload"`
}

// AuditExtIssue represents a single diagnostic produced by an extended audit analyzer.
type AuditExtIssue struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// AuditExtResult contains extended audit diagnostics.
type AuditExtResult struct {
	Issues []AuditExtIssue `json:"issues,omitempty"`
}

// AuditExtAnalyzeResponse is the typed response for AuditExtAnalyzer.
type AuditExtAnalyzeResponse struct {
	Status string         `json:"status"`
	Result AuditExtResult `json:"result"`
	Meta   CapabilityMeta `json:"meta"`
}

// AuditExtAnalyzer is the placeholder interface for the audit.page_analyzer_ext slot.
type AuditExtAnalyzer interface {
	Analyze(ctx context.Context, req AuditExtAnalyzeRequest) (AuditExtAnalyzeResponse, error)
}

// --- 2. search.opportunity_scorer ---

// OpportunityCandidate carries aligned search telemetry inputs for one candidate page or query.
//
// The GA4 metric pointers stay nil when a metric is data-restricted, so a restricted
// value never coerces to 0. Every field after Sessions is an omitempty extension that
// keeps the v1 wire shape unchanged when unset.
type OpportunityCandidate struct {
	URL                 string   `json:"url"`
	Query               string   `json:"query,omitempty"`
	Impressions         int64    `json:"impressions,omitempty"`
	Clicks              int64    `json:"clicks,omitempty"`
	Position            float64  `json:"position,omitempty"`
	Sessions            int64    `json:"sessions,omitempty"`
	NormalizedPage      string   `json:"normalized_page,omitempty"`
	CTR                 float64  `json:"ctr,omitempty"`
	GA4Joined           bool     `json:"ga4_joined,omitempty"`
	ActiveUsers         *int64   `json:"active_users,omitempty"`
	EngagedSessions     *int64   `json:"engaged_sessions,omitempty"`
	EngagementRate      *float64 `json:"engagement_rate,omitempty"`
	KeyEvents           *float64 `json:"key_events,omitempty"`
	SessionKeyEventRate *float64 `json:"session_key_event_rate,omitempty"`
	RestrictedMetrics   []string `json:"restricted_metrics,omitempty"`
}

// OpportunityScorePayload carries candidate inputs for opportunity scoring.
type OpportunityScorePayload struct {
	Candidates   []OpportunityCandidate `json:"candidates"`
	GA4Connected *bool                  `json:"ga4_connected,omitempty"`
	Limit        int                    `json:"limit,omitempty"`
}

// OpportunityScoreComponents carries the rounded percentile components behind one score.
type OpportunityScoreComponents struct {
	Demand        float64 `json:"demand"`
	BusinessValue float64 `json:"business_value"`
	Reachability  float64 `json:"reachability"`
}

// OpportunityScoreRequest is the typed request for OpportunityScorer.
type OpportunityScoreRequest struct {
	ProjectContext ProjectContextMeta      `json:"project_context"`
	Payload        OpportunityScorePayload `json:"payload"`
}

// OpportunityScoredItem carries a scored candidate and recommended action.
type OpportunityScoredItem struct {
	URL    string  `json:"url"`
	Score  float64 `json:"score"`
	Action string  `json:"action,omitempty"`
	// Scored is tri-state: nil defaults to true so v1 remote_api scorers omitting "scored"
	// remain scored; explicit false marks trailing unmatched gsc_only rows in Mode A.
	Scored          *bool                       `json:"scored,omitempty"`
	JoinStatus      string                      `json:"join_status,omitempty"`
	ScoreComponents *OpportunityScoreComponents `json:"score_components,omitempty"`
	NormalizedPage  string                      `json:"normalized_page,omitempty"`
	Impressions     int64                       `json:"impressions,omitempty"`
	Clicks          int64                       `json:"clicks,omitempty"`
	CTR             float64                     `json:"ctr,omitempty"`
	Position        float64                     `json:"position,omitempty"`
}

// OpportunityScoreResult contains scored opportunity candidates.
type OpportunityScoreResult struct {
	Items               []OpportunityScoredItem `json:"items,omitempty"`
	Formula             string                  `json:"formula,omitempty"`
	BusinessValueMetric string                  `json:"business_value_metric,omitempty"`
	EngagementFallback  bool                    `json:"engagement_fallback,omitempty"`
	GA4Connected        *bool                   `json:"ga4_connected,omitempty"`
	Warnings            []string                `json:"warnings,omitempty"`
}

// OpportunityScoreResponse is the typed response for OpportunityScorer.
type OpportunityScoreResponse struct {
	Status string                 `json:"status"`
	Result OpportunityScoreResult `json:"result"`
	Meta   CapabilityMeta         `json:"meta"`
}

// OpportunityScorer is the placeholder interface for the search.opportunity_scorer slot.
type OpportunityScorer interface {
	Score(ctx context.Context, req OpportunityScoreRequest) (OpportunityScoreResponse, error)
}

// --- 3. ai_visibility.evaluator ---

// AIVisibilityBrandSpec carries structured target/competitor brand metadata for evaluation.
type AIVisibilityBrandSpec struct {
	Name     string   `json:"name"`
	Domain   string   `json:"domain"`
	Aliases  []string `json:"aliases,omitempty"`
	IsTarget bool     `json:"is_target,omitempty"`
}

// AIVisibilityTextSpan locates a brand mention in cleaned answer text using
// half-open UTF-16 code-unit offsets [Start, End) compatible with JavaScript String.slice.
type AIVisibilityTextSpan struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// AIVisibilityTrendSummary carries optional matched-cells trend aggregates computed by an evaluator.
type AIVisibilityTrendSummary struct {
	Comparison       string   `json:"comparison"`
	MatchedCells     int      `json:"matched_cells"`
	CurrentCells     int      `json:"current_cells"`
	PreviousCells    int      `json:"previous_cells"`
	CurrentCoverage  float64  `json:"current_coverage"`
	PreviousCoverage float64  `json:"previous_coverage"`
	MentionRate      *float64 `json:"mention_rate,omitempty"`
	CitationRate     *float64 `json:"citation_rate,omitempty"`
	MentionChange    *float64 `json:"mention_change,omitempty"`
	CitationChange   *float64 `json:"citation_change,omitempty"`
}

// AIVisibilityObservation carries one raw AI search response observation.
type AIVisibilityObservation struct {
	Prompt        string   `json:"prompt"`
	Engine        string   `json:"engine,omitempty"`
	Response      string   `json:"response"`
	Citations     []string `json:"citations,omitempty"`
	ObservationID string   `json:"observation_id,omitempty"`
	PromptID      string   `json:"prompt_id,omitempty"`
	OutcomeStatus string   `json:"outcome_status,omitempty"`
	Branded       *bool    `json:"branded,omitempty"`
	LocationCode  int      `json:"location_code,omitempty"`
	CountryCode   string   `json:"country_code,omitempty"`
	LanguageCode  string   `json:"language_code,omitempty"`
	Period        string   `json:"period,omitempty"`
	RawMarkdown   string   `json:"raw_markdown,omitempty"`
}

// AIVisibilityEvaluatePayload carries brands and observations for AI visibility evaluation.
type AIVisibilityEvaluatePayload struct {
	Brands       []string                  `json:"brands"`
	Observations []AIVisibilityObservation `json:"observations"`
	BrandSpecs   []AIVisibilityBrandSpec   `json:"brand_specs,omitempty"`
	ComputeTrend bool                      `json:"compute_trend,omitempty"`
}

// AIVisibilityEvaluateRequest is the typed request for AIVisibilityEvaluator.
type AIVisibilityEvaluateRequest struct {
	ProjectContext ProjectContextMeta          `json:"project_context"`
	Payload        AIVisibilityEvaluatePayload `json:"payload"`
}

// AIVisibilityMatch summarizes brand mention and evaluation output.
type AIVisibilityMatch struct {
	Brand              string                 `json:"brand"`
	Mentioned          bool                   `json:"mentioned"`
	Sentiment          string                 `json:"sentiment,omitempty"`
	Score              float64                `json:"score,omitempty"`
	ObservationID      string                 `json:"observation_id,omitempty"`
	BrandDomain        string                 `json:"brand_domain,omitempty"`
	IsTargetBrand      *bool                  `json:"is_target_brand,omitempty"`
	Cited              bool                   `json:"cited,omitempty"`
	MatchSource        string                 `json:"match_source,omitempty"`
	FirstMentionOffset *int                   `json:"first_mention_offset,omitempty"`
	Spans              []AIVisibilityTextSpan `json:"spans,omitempty"`
}

// AIVisibilityEvaluateResult contains evaluated AI visibility matches.
type AIVisibilityEvaluateResult struct {
	Matches []AIVisibilityMatch       `json:"matches,omitempty"`
	Trend   *AIVisibilityTrendSummary `json:"trend,omitempty"`
}

// AIVisibilityEvaluateResponse is the typed response for AIVisibilityEvaluator.
type AIVisibilityEvaluateResponse struct {
	Status string                     `json:"status"`
	Result AIVisibilityEvaluateResult `json:"result"`
	Meta   CapabilityMeta             `json:"meta"`
}

// AIVisibilityEvaluator is the placeholder interface for the ai_visibility.evaluator slot.
type AIVisibilityEvaluator interface {
	Evaluate(ctx context.Context, req AIVisibilityEvaluateRequest) (AIVisibilityEvaluateResponse, error)
}

// --- 4. content.semantic_processor ---

// SemanticProcessPayload carries document chunks and candidate topics for semantic processing.
type SemanticProcessPayload struct {
	URL       string   `json:"url,omitempty"`
	Documents []string `json:"documents"`
	Topics    []string `json:"topics,omitempty"`
}

// SemanticProcessRequest is the typed request for SemanticProcessor.
type SemanticProcessRequest struct {
	ProjectContext ProjectContextMeta     `json:"project_context"`
	Payload        SemanticProcessPayload `json:"payload"`
}

// SemanticProcessResult contains processed document text and extracted keywords.
type SemanticProcessResult struct {
	CleanedDocuments []string `json:"cleaned_documents,omitempty"`
	Keywords         []string `json:"keywords,omitempty"`
}

// SemanticProcessResponse is the typed response for SemanticProcessor.
type SemanticProcessResponse struct {
	Status string                `json:"status"`
	Result SemanticProcessResult `json:"result"`
	Meta   CapabilityMeta        `json:"meta"`
}

// SemanticProcessor is the placeholder interface for the content.semantic_processor slot.
type SemanticProcessor interface {
	Process(ctx context.Context, req SemanticProcessRequest) (SemanticProcessResponse, error)
}

// --- 5. data.serp_enrichment ---

// SearchDataEnrichPayload carries keywords and geo settings for SERP data enrichment.
type SearchDataEnrichPayload struct {
	Keywords           []string `json:"keywords"`
	Country            string   `json:"country,omitempty"`
	Language           string   `json:"language,omitempty"`
	LocationCode       int      `json:"location_code,omitempty"`
	LocationName       string   `json:"location_name,omitempty"`
	IncludeClickstream bool     `json:"include_clickstream,omitempty"`
}

// SearchDataEnrichRequest is the typed request for SearchDataEnricher.
type SearchDataEnrichRequest struct {
	ProjectContext ProjectContextMeta      `json:"project_context"`
	Payload        SearchDataEnrichPayload `json:"payload"`
}

// MonthlySearchVolume holds one calendar month's search volume observation.
type MonthlySearchVolume struct {
	Year         int   `json:"year"`
	Month        int   `json:"month"`
	SearchVolume int64 `json:"search_volume"`
}

// EnrichedKeyword holds enriched search metrics for a keyword.
type EnrichedKeyword struct {
	Keyword         string                `json:"keyword"`
	SearchVolume    int64                 `json:"search_volume,omitempty"`
	Difficulty      float64               `json:"difficulty,omitempty"`
	CPC             *float64              `json:"cpc,omitempty"`
	Competition     *float64              `json:"competition,omitempty"`
	Intent          string                `json:"intent,omitempty"`
	Source          string                `json:"source,omitempty"`
	MonthlySearches []MonthlySearchVolume `json:"monthly_searches,omitempty"`
}

// SearchDataEnrichResult contains enriched keyword entries.
type SearchDataEnrichResult struct {
	Keywords []EnrichedKeyword `json:"keywords,omitempty"`
}

// SearchDataEnrichResponse is the typed response for SearchDataEnricher.
type SearchDataEnrichResponse struct {
	Status string                 `json:"status"`
	Result SearchDataEnrichResult `json:"result"`
	Meta   CapabilityMeta         `json:"meta"`
}

// SearchDataEnricher is the placeholder interface for the data.serp_enrichment slot.
type SearchDataEnricher interface {
	Enrich(ctx context.Context, req SearchDataEnrichRequest) (SearchDataEnrichResponse, error)
}

// --- 6. data.js_renderer ---

// PageRenderPayload carries URL and rendering options for JavaScript page rendering.
type PageRenderPayload struct {
	URL       string `json:"url"`
	WaitUntil string `json:"wait_until,omitempty"`
	Mobile    bool   `json:"mobile,omitempty"`
}

// PageRenderRequest is the typed request for PageRenderer.
type PageRenderRequest struct {
	ProjectContext ProjectContextMeta `json:"project_context"`
	Payload        PageRenderPayload  `json:"payload"`
}

// PageRenderResult contains rendered HTML output and response metadata.
type PageRenderResult struct {
	FinalURL   string `json:"final_url,omitempty"`
	StatusCode int    `json:"status_code,omitempty"`
	HTML       string `json:"html,omitempty"`
}

// PageRenderResponse is the typed response for PageRenderer.
type PageRenderResponse struct {
	Status string           `json:"status"`
	Result PageRenderResult `json:"result"`
	Meta   CapabilityMeta   `json:"meta"`
}

// PageRenderer is the placeholder interface for the data.js_renderer slot.
type PageRenderer interface {
	Render(ctx context.Context, req PageRenderRequest) (PageRenderResponse, error)
}
