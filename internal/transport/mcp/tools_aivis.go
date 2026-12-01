package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
)

// AIVisToolDeps are the services behind the Group 4 ai_visibility tools. Nil
// services are allowed for listing; handlers require non-nil services for their tool.
type AIVisToolDeps struct {
	Config   *aivis.ConfigService
	Results  *aivis.ResultsService
	Research *aivis.PromptResearch
	Explorer *aivis.PromptExplorer
}

const (
	aiVisibilityGroup       = "ai_visibility"
	aivisCursorPattern      = `^\d+$`
	aivisISO2CountryPattern = `^[A-Za-z]{2}$`
	aivisMinLanguageRunes   = 2
	aivisMaxLanguageRunes   = 10
	aivisMaxTimeZoneRunes   = 64
	aivisMaxEngines         = 6
	aivisMaxExplorerModels  = 4
	aivisTextAnswerPreview  = 6000
)

var (
	aivisCursorPatternRe      = regexp.MustCompile(aivisCursorPattern)
	aivisISO2CountryRe        = regexp.MustCompile(aivisISO2CountryPattern)
	aivisEngineStrings        = []string{string(aivis.EngineChatGPT), string(aivis.EngineGemini), string(aivis.EngineGoogleAIOverview), string(aivis.EngineGoogleAIMode), string(aivis.EngineClaude), string(aivis.EnginePerplexity)}
	aivisExplorerModelStrings = []string{string(aivis.ModelSlugChatGPT), string(aivis.ModelSlugClaude), string(aivis.ModelSlugGemini), string(aivis.ModelSlugPerplexity)}
	aivisScheduleIntervals    = []string{string(aivis.ScheduleIntervalDaily), string(aivis.ScheduleIntervalWeekly), string(aivis.ScheduleIntervalMonthly)}
	aivisBrandedModes         = []string{"all", "neutral", "branded"}
	aivisSourceGroupByModes   = []string{"url", "domain"}
	aivisSourceOwnershipModes = []string{"all", "own", "competitor", "other"}
	aivisExportFormats        = []string{"json", "csv"}
	aivisSetupStatuses        = []string{"ready", "running", "review", "failed", "none"}
	aivisTrendDaysEnum        = []any{7, 28, 90}

	errAIVisConfigNotInit   = errors.New("ai visibility config service is not initialized")
	errAIVisResultsNotInit  = errors.New("ai visibility results service is not initialized")
	errAIVisResearchNotInit = errors.New("ai visibility research service is not initialized")
	errAIVisExplorerNotInit = errors.New("ai visibility explorer service is not initialized")
)

// AIVisTools returns all 16 Group 4 AI visibility tool definitions (12 prompt
// tracking tools and 4 stateless prompt explorer and research tools).
// Constructing and listing them never dereferences deps.
func AIVisTools(deps AIVisToolDeps) []ToolDefinition {
	return []ToolDefinition{
		getAIVisTrackerTool(deps),
		generateAIVisPromptsTool(deps),
		saveAIVisTrackerTool(deps),
		estimateAIVisCostTool(deps),
		setAIVisScheduleTool(deps),
		runAIVisCheckTool(deps),
		getAIVisRunTool(deps),
		getAIVisResultsTool(deps),
		getAIVisAnswerTool(deps),
		getAIVisSourcesTool(deps),
		getAIVisTrendTool(deps),
		exportAIVisDataTool(deps),
		explorePromptTool(deps),
		researchAIVisPromptsTool(deps),
		completeAIResearchSetupTool(deps),
		updateAIResearchKeywordsTool(deps),
	}
}

// ---------------------------------------------------------------------------
// Uniform success envelope & shared helpers.

type aivisSuccessEnvelope struct {
	Status string `json:"status"`
	Data   any    `json:"data"`
}

func aivisPageURL(ctx context.Context, pid string) string {
	base := baseURL(ctx)
	if base == "" {
		return ""
	}
	return base + "/projects/" + pid + "/ai-visibility"
}

func aivisSuccessOutput(ctx context.Context, pid, text string, data any) ToolOutput {
	meta := map[string]any{"projectId": pid}
	if u := aivisPageURL(ctx, pid); u != "" {
		meta["url"] = u
	}
	return ToolOutput{
		Text: text,
		StructuredContent: aivisSuccessEnvelope{
			Status: "success",
			Data:   data,
		},
		Meta: meta,
	}
}

func aivisEnvelopeOutputSchema(dataProps map[string]any) json.RawMessage {
	dataSchema := map[string]any{"type": "object"}
	if dataProps != nil {
		dataSchema["properties"] = dataProps
	}
	return OpenObjectSchema(map[string]any{
		"status": map[string]any{"type": "string", "enum": []string{"success", "error"}},
		"data":   dataSchema,
	})
}

func optionalUUIDString(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

func formatAIVisEngines(engines []aivis.Engine) []string {
	out := make([]string, 0, len(engines))
	for _, e := range engines {
		out = append(out, string(e))
	}
	return out
}

func formatOptionalPct(v *float64) string {
	if v == nil {
		return emptyCell
	}
	return fmt.Sprintf("%.1f%%", *v)
}

func formatOptionalDelta(v *float64) string {
	if v == nil {
		return emptyCell
	}
	return fmt.Sprintf("%+.1fpp", *v)
}

// ---------------------------------------------------------------------------
// Wire DTOs (strict camelCase; service snake_case JSON tags never reach MCP).

type aivisTrackerCompetitorDTO struct {
	Name    string   `json:"name"`
	Domain  string   `json:"domain"`
	Aliases []string `json:"aliases"`
}

type aivisTrackerDTO struct {
	ID                string                      `json:"id"`
	TargetBrandName   *string                     `json:"targetBrandName"`
	TargetBrandDomain *string                     `json:"targetBrandDomain"`
	BrandAliases      []string                    `json:"brandAliases"`
	Competitors       []aivisTrackerCompetitorDTO `json:"competitors"`
	Enabled           bool                        `json:"enabled"`
	ActiveEngines     []string                    `json:"activeEngines"`
	CountryCode       string                      `json:"countryCode"`
	LocationCode      int                         `json:"locationCode"`
	LanguageCode      string                      `json:"languageCode"`
	ScheduleInterval  string                      `json:"scheduleInterval"`
	ScheduleID        *string                     `json:"scheduleId"`
	NextCheckAt       *string                     `json:"nextCheckAt"`
	LastSkipReason    *string                     `json:"lastSkipReason"`
	CreatedAt         string                      `json:"createdAt"`
	UpdatedAt         string                      `json:"updatedAt"`
}

type aivisPromptDTO struct {
	ID               string  `json:"id"`
	Topic            string  `json:"topic"`
	Text             string  `json:"text"`
	Paused           bool    `json:"paused"`
	Branded          bool    `json:"branded"`
	ArchivedAt       *string `json:"archivedAt"`
	ReplacesPromptID *string `json:"replacesPromptId"`
	CreatedAt        string  `json:"createdAt"`
	UpdatedAt        string  `json:"updatedAt"`
}

type aivisBrandDTO struct {
	Name     string   `json:"name"`
	Domain   string   `json:"domain"`
	Aliases  []string `json:"aliases"`
	IsTarget bool     `json:"isTarget"`
}

type aivisEngineCapabilityDTO struct {
	Engine                   string  `json:"engine"`
	Track                    string  `json:"track"`
	ScheduledCostUSD         float64 `json:"scheduledCostUsd"`
	LiveCostUSD              float64 `json:"liveCostUsd"`
	UnsupportedLocationCodes []int   `json:"unsupportedLocationCodes"`
}

type aivisEngineRunCountsDTO struct {
	Expected int `json:"expected"`
	Answered int `json:"answered"`
	NoAnswer int `json:"noAnswer"`
	Failed   int `json:"failed"`
	Pending  int `json:"pending"`
}

type aivisRunDTO struct {
	ID                 string                             `json:"id"`
	TrackerID          string                             `json:"trackerId"`
	JobID              *string                            `json:"jobId"`
	Trigger            string                             `json:"trigger"`
	Status             string                             `json:"status"`
	CountryCode        string                             `json:"countryCode"`
	LocationCode       int                                `json:"locationCode"`
	LanguageCode       string                             `json:"languageCode"`
	Engines            []string                           `json:"engines"`
	ExpectedCount      int                                `json:"expectedCount"`
	AnsweredCount      int                                `json:"answeredCount"`
	NoAnswerCount      int                                `json:"noAnswerCount"`
	FailedCount        int                                `json:"failedCount"`
	PendingCount       int                                `json:"pendingCount"`
	EngineCounts       map[string]aivisEngineRunCountsDTO `json:"engineCounts"`
	EvaluatorMode      string                             `json:"evaluatorMode"`
	EvaluatorDegraded  bool                               `json:"evaluatorDegraded"`
	LateReadDeadlineAt string                             `json:"lateReadDeadlineAt"`
	PollAfterSeconds   *int                               `json:"pollAfterSeconds"`
	CreatedAt          string                             `json:"createdAt"`
	CompletedAt        *string                            `json:"completedAt"`
}

type aivisTrackerStateDTO struct {
	Configured         bool                       `json:"configured"`
	Tracker            *aivisTrackerDTO           `json:"tracker"`
	Topics             []string                   `json:"topics"`
	Prompts            []aivisPromptDTO           `json:"prompts"`
	Brands             []aivisBrandDTO            `json:"brands"`
	Engines            []string                   `json:"engines"`
	Capabilities       []aivisEngineCapabilityDTO `json:"capabilities"`
	RecentRuns         []aivisRunDTO              `json:"recentRuns"`
	ProviderConfigured bool                       `json:"providerConfigured"`
	NextStep           string                     `json:"nextStep"`
}

type aivisGeneratePromptsDTO struct {
	Topic            string   `json:"topic"`
	Prompts          []string `json:"prompts"`
	EstimatedCostUSD float64  `json:"estimatedCostUsd,omitempty"`
	ActualCostUSD    float64  `json:"actualCostUsd,omitempty"`
}

type aivisSaveTrackerDTO struct {
	State    aivisTrackerStateDTO `json:"state"`
	Created  int                  `json:"created"`
	Updated  int                  `json:"updated"`
	Restored int                  `json:"restored"`
	Skipped  int                  `json:"skipped"`
	Archived int                  `json:"archived"`
}

type aivisCostEstimateDTO struct {
	PromptCount       int      `json:"promptCount"`
	EngineCount       int      `json:"engineCount"`
	Observations      int      `json:"observations"`
	CostUSD           float64  `json:"costUsd"`
	ScheduledCostUSD  float64  `json:"scheduledCostUsd"`
	RunNowCostUSD     float64  `json:"runNowCostUsd"`
	CostCredits       int      `json:"costCredits"`
	RunNowCostCredits int      `json:"runNowCostCredits"`
	ScheduleInterval  string   `json:"scheduleInterval"`
	ChecksPerMonth    int      `json:"checksPerMonth"`
	MonthlyCostUSD    float64  `json:"monthlyCostUsd"`
	Currency          string   `json:"currency"`
	Warnings          []string `json:"warnings"`
}

type aivisSetScheduleDTO struct {
	State       aivisTrackerStateDTO `json:"state"`
	BaselineRun *aivisRunDTO         `json:"baselineRun"`
}

type aivisRunCheckDTO struct {
	Run   aivisRunDTO `json:"run"`
	JobID string      `json:"jobId"`
}

type aivisTextSpanDTO struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type aivisBrandMatchDTO struct {
	BrandName          string             `json:"brandName"`
	BrandDomain        string             `json:"brandDomain"`
	IsTargetBrand      bool               `json:"isTargetBrand"`
	Mentioned          bool               `json:"mentioned"`
	Cited              bool               `json:"cited"`
	MatchSource        string             `json:"matchSource"`
	FirstMentionOffset *int               `json:"firstMentionOffset"`
	Spans              []aivisTextSpanDTO `json:"spans"`
	Sentiment          *string            `json:"sentiment"`
	Score              *float64           `json:"score"`
}

type aivisObservationRowDTO struct {
	ID                 string               `json:"id"`
	RunID              string               `json:"runId"`
	PromptID           string               `json:"promptId"`
	PromptText         string               `json:"promptText"`
	Topic              string               `json:"topic"`
	PromptArchivedAt   *string              `json:"promptArchivedAt"`
	Engine             string               `json:"engine"`
	Branded            bool                 `json:"branded"`
	CollectionStatus   string               `json:"collectionStatus"`
	OutcomeStatus      *string              `json:"outcomeStatus"`
	Status             string               `json:"status"`
	ModelName          *string              `json:"modelName"`
	ErrorCode          *string              `json:"errorCode"`
	ErrorMessage       *string              `json:"errorMessage"`
	RunTrigger         string               `json:"runTrigger"`
	RunStatus          string               `json:"runStatus"`
	RunCreatedAt       string               `json:"runCreatedAt"`
	CollectedAt        *string              `json:"collectedAt"`
	CreatedAt          string               `json:"createdAt"`
	TargetMentioned    bool                 `json:"targetMentioned"`
	TargetCited        bool                 `json:"targetCited"`
	CompetitorMentions int                  `json:"competitorMentions"`
	SourceCount        int                  `json:"sourceCount"`
	Matches            []aivisBrandMatchDTO `json:"matches"`
}

type aivisBrandSummaryDTO struct {
	BrandName     string   `json:"brandName"`
	BrandDomain   string   `json:"brandDomain"`
	IsTargetBrand bool     `json:"isTargetBrand"`
	Answers       int      `json:"answers"`
	Mentions      int      `json:"mentions"`
	Citations     int      `json:"citations"`
	MentionRate   *float64 `json:"mentionRate"`
	CitationRate  *float64 `json:"citationRate"`
	AvgPosition   *float64 `json:"avgPosition"`
	PositionTotal int      `json:"positionTotal"`
	PositionCount int      `json:"positionCount"`
}

type aivisCoverageDTO struct {
	Expected     int     `json:"expected"`
	Answered     int     `json:"answered"`
	NoAnswer     int     `json:"noAnswer"`
	Failed       int     `json:"failed"`
	Pending      int     `json:"pending"`
	CoverageRate float64 `json:"coverageRate"`
}

type aivisAppliedFiltersDTO struct {
	RunID          *string  `json:"runId"`
	Topic          string   `json:"topic"`
	Engines        []string `json:"engines"`
	PromptID       *string  `json:"promptId"`
	IncludeHistory bool     `json:"includeHistory"`
	CompetitorGap  bool     `json:"competitorGap"`
	Branded        string   `json:"branded"`
	Limit          int      `json:"limit"`
	Offset         int      `json:"offset"`
}

type aivisEvaluatorMetaDTO struct {
	EvaluatorMode   string `json:"evaluatorMode"`
	ProviderVersion string `json:"providerVersion"`
	LatencyMS       int64  `json:"latencyMs"`
	Degraded        bool   `json:"degraded"`
}

type aivisResultsDTO struct {
	RunID          *string                  `json:"runId"`
	Run            *aivisRunDTO             `json:"run"`
	Rows           []aivisObservationRowDTO `json:"rows"`
	TotalCount     int                      `json:"totalCount"`
	NextCursor     *string                  `json:"nextCursor"`
	Summaries      []aivisBrandSummaryDTO   `json:"summaries"`
	Coverage       aivisCoverageDTO         `json:"coverage"`
	AppliedFilters aivisAppliedFiltersDTO   `json:"appliedFilters"`
	Truncated      bool                     `json:"truncated"`
	Meta           aivisEvaluatorMetaDTO    `json:"meta"`
}

type aivisSourceDTO struct {
	ID           string  `json:"id"`
	URL          string  `json:"url"`
	Domain       string  `json:"domain"`
	Title        *string `json:"title"`
	Rank         int     `json:"rank"`
	SourceOrigin string  `json:"sourceOrigin"`
	Ownership    string  `json:"ownership"`
}

type aivisAnswerDetailDTO struct {
	Observation           aivisObservationRowDTO `json:"observation"`
	AnswerText            *string                `json:"answerText"`
	AnswerMarkdown        *string                `json:"answerMarkdown"`
	Sources               []aivisSourceDTO       `json:"sources"`
	Mentions              []aivisBrandMatchDTO   `json:"mentions"`
	RequestedLocationCode int                    `json:"requestedLocationCode"`
	RequestedLanguageCode string                 `json:"requestedLanguageCode"`
	Truncated             bool                   `json:"truncated"`
	Meta                  aivisEvaluatorMetaDTO  `json:"meta"`
}

type aivisAggregatedSourceDTO struct {
	URL                      *string        `json:"url"`
	Domain                   string         `json:"domain"`
	Title                    *string        `json:"title"`
	Ownership                string         `json:"ownership"`
	Citations                int            `json:"citations"`
	AnswerCount              int            `json:"answerCount"`
	PromptCount              int            `json:"promptCount"`
	URLCount                 int            `json:"urlCount"`
	EngineCounts             map[string]int `json:"engineCounts"`
	AvgRank                  float64        `json:"avgRank"`
	SupportingObservationIDs []string       `json:"supportingObservationIds"`
}

type aivisSourcesDTO struct {
	RunID      *string                    `json:"runId"`
	Rows       []aivisAggregatedSourceDTO `json:"rows"`
	TotalCount int                        `json:"totalCount"`
	NextCursor *string                    `json:"nextCursor"`
	Coverage   aivisCoverageDTO           `json:"coverage"`
	GroupBy    string                     `json:"groupBy"`
	Ownership  string                     `json:"ownership"`
	Truncated  bool                       `json:"truncated"`
}

type aivisTrendPeriodDTO struct {
	Runs         int     `json:"runs"`
	Expected     int     `json:"expected"`
	Answered     int     `json:"answered"`
	NoAnswer     int     `json:"noAnswer"`
	Failed       int     `json:"failed"`
	Cells        int     `json:"cells"`
	MatchedCells int     `json:"matchedCells"`
	Coverage     float64 `json:"coverage"`
	From         string  `json:"from"`
	To           string  `json:"to"`
}

type aivisTrendMetricDTO struct {
	Current  *float64 `json:"current"`
	Previous *float64 `json:"previous"`
	Change   *float64 `json:"change"`
}

type aivisEngineTrendDTO struct {
	Engine           string              `json:"engine"`
	Comparison       string              `json:"comparison"`
	CurrentCoverage  float64             `json:"currentCoverage"`
	PreviousCoverage float64             `json:"previousCoverage"`
	MatchedCells     int                 `json:"matchedCells"`
	Mentions         aivisTrendMetricDTO `json:"mentions"`
	Citations        aivisTrendMetricDTO `json:"citations"`
}

type aivisTrendRunPointDTO struct {
	RunID        string   `json:"runId"`
	CreatedAt    string   `json:"createdAt"`
	Status       string   `json:"status"`
	Answered     int      `json:"answered"`
	Expected     int      `json:"expected"`
	MentionRate  *float64 `json:"mentionRate"`
	CitationRate *float64 `json:"citationRate"`
}

type aivisCapabilityMetaDTO struct {
	ProviderVersion string `json:"providerVersion"`
	LatencyMS       int64  `json:"latencyMs"`
	Degraded        bool   `json:"degraded"`
}

type aivisTrendDTO struct {
	Days       int                     `json:"days"`
	Branded    string                  `json:"branded"`
	Comparison string                  `json:"comparison"`
	Current    aivisTrendPeriodDTO     `json:"current"`
	Previous   aivisTrendPeriodDTO     `json:"previous"`
	Mentions   aivisTrendMetricDTO     `json:"mentions"`
	Citations  aivisTrendMetricDTO     `json:"citations"`
	Engines    []aivisEngineTrendDTO   `json:"engines"`
	Runs       []aivisTrendRunPointDTO `json:"runs"`
	Meta       aivisCapabilityMetaDTO  `json:"meta"`
}

type aivisExportDTO struct {
	ExportID  string `json:"exportId"`
	RunID     string `json:"runId"`
	Format    string `json:"format"`
	RowCount  int    `json:"rowCount"`
	ExpiresAt string `json:"expiresAt"`
	URL       string `json:"url,omitempty"`
	FilePath  string `json:"filePath"`
}

// ---------------------------------------------------------------------------
// DTO projection helpers.

func toAIVisRunDTO(r aivis.RunView) aivisRunDTO {
	counts := make(map[string]aivisEngineRunCountsDTO, len(r.EngineCounts))
	for eng, c := range r.EngineCounts {
		counts[string(eng)] = aivisEngineRunCountsDTO{
			Expected: c.Expected,
			Answered: c.Answered,
			NoAnswer: c.NoAnswer,
			Failed:   c.Failed,
			Pending:  c.Pending,
		}
	}
	return aivisRunDTO{
		ID:                 r.ID.String(),
		TrackerID:          r.TrackerID.String(),
		JobID:              optionalUUIDString(r.JobID),
		Trigger:            r.Trigger,
		Status:             r.Status,
		CountryCode:        r.CountryCode,
		LocationCode:       r.LocationCode,
		LanguageCode:       r.LanguageCode,
		Engines:            formatAIVisEngines(r.Engines),
		ExpectedCount:      r.ExpectedCount,
		AnsweredCount:      r.AnsweredCount,
		NoAnswerCount:      r.NoAnswerCount,
		FailedCount:        r.FailedCount,
		PendingCount:       r.PendingCount,
		EngineCounts:       counts,
		EvaluatorMode:      r.EvaluatorMode,
		EvaluatorDegraded:  r.EvaluatorDegraded,
		LateReadDeadlineAt: formatTime(r.LateReadDeadlineAt),
		PollAfterSeconds:   r.PollAfterSeconds,
		CreatedAt:          formatTime(r.CreatedAt),
		CompletedAt:        formatOptionalTime(r.CompletedAt),
	}
}

func toAIVisTrackerDTO(t *aivis.Tracker) *aivisTrackerDTO {
	if t == nil {
		return nil
	}
	aliases := append(make([]string, 0, len(t.BrandAliases)), t.BrandAliases...)
	comps := make([]aivisTrackerCompetitorDTO, 0, len(t.Competitors))
	for _, c := range t.Competitors {
		comps = append(comps, aivisTrackerCompetitorDTO{
			Name:    c.Name,
			Domain:  c.Domain,
			Aliases: append(make([]string, 0, len(c.Aliases)), c.Aliases...),
		})
	}
	return &aivisTrackerDTO{
		ID:                t.ID.String(),
		TargetBrandName:   t.TargetBrandName,
		TargetBrandDomain: t.TargetBrandDomain,
		BrandAliases:      aliases,
		Competitors:       comps,
		Enabled:           t.Enabled,
		ActiveEngines:     formatAIVisEngines(t.ActiveEngines),
		CountryCode:       t.CountryCode,
		LocationCode:      t.LocationCode,
		LanguageCode:      t.LanguageCode,
		ScheduleInterval:  string(t.ScheduleInterval),
		ScheduleID:        optionalUUIDString(t.ScheduleID),
		NextCheckAt:       formatOptionalTime(t.NextCheckAt),
		LastSkipReason:    t.LastSkipReason,
		CreatedAt:         formatTime(t.CreatedAt),
		UpdatedAt:         formatTime(t.UpdatedAt),
	}
}

func toAIVisTrackerStateDTO(s aivis.TrackerState) aivisTrackerStateDTO {
	prompts := make([]aivisPromptDTO, 0, len(s.Prompts))
	for _, p := range s.Prompts {
		prompts = append(prompts, aivisPromptDTO{
			ID:               p.ID.String(),
			Topic:            p.Topic,
			Text:             p.Text,
			Paused:           p.Paused,
			Branded:          p.Branded,
			ArchivedAt:       formatOptionalTime(p.ArchivedAt),
			ReplacesPromptID: optionalUUIDString(p.ReplacesPromptID),
			CreatedAt:        formatTime(p.CreatedAt),
			UpdatedAt:        formatTime(p.UpdatedAt),
		})
	}
	brands := make([]aivisBrandDTO, 0, len(s.Brands))
	for _, b := range s.Brands {
		brands = append(brands, aivisBrandDTO{
			Name:     b.Name,
			Domain:   b.Domain,
			Aliases:  append(make([]string, 0, len(b.Aliases)), b.Aliases...),
			IsTarget: b.IsTarget,
		})
	}
	caps := make([]aivisEngineCapabilityDTO, 0, len(s.Capabilities))
	for _, c := range s.Capabilities {
		codes := make([]int, 0, len(c.UnsupportedLocationCodes))
		codes = append(codes, c.UnsupportedLocationCodes...)
		caps = append(caps, aivisEngineCapabilityDTO{
			Engine:                   string(c.Engine),
			Track:                    c.Track,
			ScheduledCostUSD:         c.ScheduledCostUSD,
			LiveCostUSD:              c.LiveCostUSD,
			UnsupportedLocationCodes: codes,
		})
	}
	runs := make([]aivisRunDTO, 0, len(s.RecentRuns))
	for _, r := range s.RecentRuns {
		runs = append(runs, toAIVisRunDTO(r))
	}
	return aivisTrackerStateDTO{
		Configured:         s.Configured,
		Tracker:            toAIVisTrackerDTO(s.Tracker),
		Topics:             append(make([]string, 0, len(s.Topics)), s.Topics...),
		Prompts:            prompts,
		Brands:             brands,
		Engines:            formatAIVisEngines(s.Engines),
		Capabilities:       caps,
		RecentRuns:         runs,
		ProviderConfigured: s.ProviderConfigured,
		NextStep:           s.NextStep,
	}
}

func toAIVisSpansDTO(spans []domain.AIVisibilityTextSpan) []aivisTextSpanDTO {
	out := make([]aivisTextSpanDTO, 0, len(spans))
	for _, sp := range spans {
		out = append(out, aivisTextSpanDTO{Start: sp.Start, End: sp.End})
	}
	return out
}

func toAIVisBrandMatchDTO(m aivis.BrandMatchView) aivisBrandMatchDTO {
	return aivisBrandMatchDTO{
		BrandName:          m.BrandName,
		BrandDomain:        m.BrandDomain,
		IsTargetBrand:      m.IsTargetBrand,
		Mentioned:          m.Mentioned,
		Cited:              m.Cited,
		MatchSource:        m.MatchSource,
		FirstMentionOffset: m.FirstMentionOffset,
		Spans:              toAIVisSpansDTO(m.Spans),
		Sentiment:          m.Sentiment,
		Score:              m.Score,
	}
}

func toAIVisAnswerMentionDTO(m aivis.AnswerMentionView) aivisBrandMatchDTO {
	return aivisBrandMatchDTO{
		BrandName:          m.BrandName,
		BrandDomain:        m.BrandDomain,
		IsTargetBrand:      m.IsTargetBrand,
		Mentioned:          m.Mentioned,
		Cited:              m.Cited,
		MatchSource:        m.MatchSource,
		FirstMentionOffset: m.FirstMentionOffset,
		Spans:              toAIVisSpansDTO(m.Spans),
		Sentiment:          m.Sentiment,
		Score:              m.Score,
	}
}

func toAIVisObservationRowDTO(r aivis.ObservationRow) aivisObservationRowDTO {
	matches := make([]aivisBrandMatchDTO, 0, len(r.Matches))
	for _, m := range r.Matches {
		matches = append(matches, toAIVisBrandMatchDTO(m))
	}
	return aivisObservationRowDTO{
		ID:                 r.ID.String(),
		RunID:              r.RunID.String(),
		PromptID:           r.PromptID.String(),
		PromptText:         r.PromptText,
		Topic:              r.Topic,
		PromptArchivedAt:   formatOptionalTime(r.PromptArchivedAt),
		Engine:             string(r.Engine),
		Branded:            r.Branded,
		CollectionStatus:   r.CollectionStatus,
		OutcomeStatus:      r.OutcomeStatus,
		Status:             r.Status,
		ModelName:          r.ModelName,
		ErrorCode:          r.ErrorCode,
		ErrorMessage:       r.ErrorMessage,
		RunTrigger:         r.RunTrigger,
		RunStatus:          r.RunStatus,
		RunCreatedAt:       formatTime(r.RunCreatedAt),
		CollectedAt:        formatOptionalTime(r.CollectedAt),
		CreatedAt:          formatTime(r.CreatedAt),
		TargetMentioned:    r.TargetMentioned,
		TargetCited:        r.TargetCited,
		CompetitorMentions: r.CompetitorMentions,
		SourceCount:        r.SourceCount,
		Matches:            matches,
	}
}

func toAIVisCoverageDTO(c aivis.CoverageView) aivisCoverageDTO {
	return aivisCoverageDTO{
		Expected:     c.Expected,
		Answered:     c.Answered,
		NoAnswer:     c.NoAnswer,
		Failed:       c.Failed,
		Pending:      c.Pending,
		CoverageRate: c.CoverageRate,
	}
}

func toAIVisEvaluatorMetaDTO(m aivis.EvaluatorMeta) aivisEvaluatorMetaDTO {
	return aivisEvaluatorMetaDTO{
		EvaluatorMode:   m.EvaluatorMode,
		ProviderVersion: m.ProviderVersion,
		LatencyMS:       m.LatencyMS,
		Degraded:        m.Degraded,
	}
}

func toAIVisSourceDTO(s aivis.SourceView) aivisSourceDTO {
	return aivisSourceDTO{
		ID:           s.ID.String(),
		URL:          s.URL,
		Domain:       s.Domain,
		Title:        s.Title,
		Rank:         s.Rank,
		SourceOrigin: s.SourceOrigin,
		Ownership:    s.Ownership,
	}
}

func toAIVisTrendPeriodDTO(p aivis.TrendPeriod) aivisTrendPeriodDTO {
	return aivisTrendPeriodDTO{
		Runs:         p.Runs,
		Expected:     p.Expected,
		Answered:     p.Answered,
		NoAnswer:     p.NoAnswer,
		Failed:       p.Failed,
		Cells:        p.Cells,
		MatchedCells: p.MatchedCells,
		Coverage:     p.Coverage,
		From:         formatTime(p.From),
		To:           formatTime(p.To),
	}
}

func toAIVisTrendMetricDTO(m aivis.TrendMetric) aivisTrendMetricDTO {
	return aivisTrendMetricDTO{
		Current:  m.Current,
		Previous: m.Previous,
		Change:   m.Change,
	}
}

// ---------------------------------------------------------------------------
// Shared input schemas & validation helpers.

func aivisEnginesProperty(description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"minItems":    1,
		"maxItems":    aivisMaxEngines,
		"items":       map[string]any{"type": "string", "enum": aivisEngineStrings},
		"description": description,
	}
}

func aivisPromptPatchItemSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"text"},
		"properties": map[string]any{
			"id":     map[string]any{"type": "string", "pattern": UUIDPattern, "description": "Optional existing prompt ID to update (editing text archives the old prompt and inserts a replacement)."},
			"text":   map[string]any{"type": "string", "minLength": 1, "maxLength": aivis.MaxPromptLength, "description": "Required prompt text (1 to 2000 characters)."},
			"topic":  map[string]any{"type": "string", "maxLength": aivis.MaxTopicLength, "description": "Optional topic label (max 100 characters; default General)."},
			"paused": map[string]any{"type": "boolean", "description": "Optional pause flag (default false)."},
		},
	}
}

func aivisUUIDListProperty(maxItems int, description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"maxItems":    maxItems,
		"items":       map[string]any{"type": "string", "pattern": UUIDPattern},
		"description": description,
	}
}

func aivisLanguageCodeProperty(description string) map[string]any {
	return map[string]any{
		"type":        "string",
		"minLength":   aivisMinLanguageRunes,
		"maxLength":   aivisMaxLanguageRunes,
		"description": description,
	}
}

type aivisPromptPatchArg struct {
	ID     *string `json:"id"`
	Text   *string `json:"text"`
	Topic  *string `json:"topic"`
	Paused *bool   `json:"paused"`
}

func parseAIVisEnginesArg(issues *InputIssues, path string, raw []string) []aivis.Engine {
	if raw == nil {
		return nil
	}
	if len(raw) < 1 || len(raw) > aivisMaxEngines {
		issues.Add(path, "must contain 1 to "+strconv.Itoa(aivisMaxEngines)+" items")
		return nil
	}
	out := make([]aivis.Engine, 0, len(raw))
	for i, v := range raw {
		if !slices.Contains(aivisEngineStrings, v) {
			issues.Add(path+"."+strconv.Itoa(i), "must be one of "+strings.Join(aivisEngineStrings, ", "))
			continue
		}
		out = append(out, aivis.Engine(v))
	}
	return out
}

func parseAIVisUUIDSliceArg(issues *InputIssues, path string, raw []string, maxItems int) []uuid.UUID {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > maxItems {
		issues.Add(path, "must contain at most "+strconv.Itoa(maxItems)+" items")
		return nil
	}
	out := make([]uuid.UUID, 0, len(raw))
	for i, s := range raw {
		before := len(issues.fields)
		id := ParseUUIDArg(issues, path+"."+strconv.Itoa(i), s)
		if len(issues.fields) == before {
			out = append(out, id)
		}
	}
	return out
}

func parseAIVisPromptPatchesArg(issues *InputIssues, path string, raw []aivisPromptPatchArg) []aivis.PromptPatchItem {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > aivis.MaxActivePrompts {
		issues.Add(path, "must contain at most "+strconv.Itoa(aivis.MaxActivePrompts)+" items")
		return nil
	}
	out := make([]aivis.PromptPatchItem, 0, len(raw))
	for i, p := range raw {
		base := path + "." + strconv.Itoa(i)
		var idPtr *uuid.UUID
		if p.ID != nil {
			before := len(issues.fields)
			id := ParseUUIDArg(issues, base+".id", *p.ID)
			if len(issues.fields) == before {
				idCopy := id
				idPtr = &idCopy
			}
		}
		var text string
		if p.Text == nil {
			issues.Add(base+".text", reasonRequired)
		} else {
			text = *p.Text
			checkRunes(issues, base+".text", text, 1, aivis.MaxPromptLength)
		}
		checkOptionalRunes(issues, base+".topic", p.Topic, aivis.MaxTopicLength)
		out = append(out, aivis.PromptPatchItem{
			ID:     idPtr,
			Text:   text,
			Topic:  p.Topic,
			Paused: p.Paused,
		})
	}
	return out
}

func parseOptionalUUIDArg(issues *InputIssues, path string, raw *string) *uuid.UUID {
	if raw == nil {
		return nil
	}
	before := len(issues.fields)
	id := ParseUUIDArg(issues, path, *raw)
	if len(issues.fields) > before {
		return nil
	}
	return &id
}

func checkAIVisCursor(issues *InputIssues, path string, raw *string) string {
	if raw == nil {
		return ""
	}
	if !aivisCursorPatternRe.MatchString(*raw) {
		issues.Add(path, "must be a non-negative integer offset")
		return ""
	}
	return *raw
}

func aivisResultFilterProperties(includeHistory, includePagination bool) map[string]any {
	props := map[string]any{
		"projectId":     ProjectIDProperty(),
		"runId":         map[string]any{"type": "string", "pattern": UUIDPattern, "description": "Optional run ID. Omit to use the latest baseline or scheduled run (never manual spot-checks)."},
		"topic":         map[string]any{"type": "string", "maxLength": aivis.MaxTopicLength, "description": "Optional topic filter (max 100 characters)."},
		"engines":       aivisEnginesProperty("Optional subset of AI engines to include (1 to 6)."),
		"promptId":      map[string]any{"type": "string", "pattern": UUIDPattern, "description": "Optional prompt ID filter."},
		"competitorGap": map[string]any{"type": "boolean", "description": "When true, restrict to observations where a competitor is mentioned or cited and the target brand is not (default false)."},
		"branded":       enumSchema(aivisBrandedModes, "Prompt cohort filter: neutral (unbranded, default), branded, or all."),
	}
	if includeHistory {
		props["includeHistory"] = map[string]any{"type": "boolean", "description": "When true, span up to 50 newest runs for promptId (requires promptId; default false)."}
	}
	if includePagination {
		props["cursor"] = map[string]any{"type": "string", "pattern": aivisCursorPattern, "description": "Optional pagination cursor returned as nextCursor from a previous page."}
		props["limit"] = intSchema("Maximum rows per page (1 to 50, default 25).", 1, aivis.MaxMCPResultsLimit)
	}
	return props
}

// ---------------------------------------------------------------------------
// 1. get_ai_visibility_tracker

func getAIVisTrackerTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_ai_visibility_tracker",
		Title: "Get AI visibility tracker",
		Description: "Inspect a project's AI search visibility tracker configuration, active and archived prompts, resolved target and competitor brands, " +
			"per-engine market capabilities, recent collection runs, and recommended next step. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
		}, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"configured":         map[string]any{"type": "boolean"},
			"tracker":            map[string]any{"type": []any{"object", "null"}},
			"topics":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"prompts":            map[string]any{"type": "array", "items": objectSchema()},
			"brands":             map[string]any{"type": "array", "items": objectSchema()},
			"engines":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"capabilities":       map[string]any{"type": "array", "items": objectSchema()},
			"recentRuns":         map[string]any{"type": "array", "items": objectSchema()},
			"providerConfigured": map[string]any{"type": "boolean"},
			"nextStep":           map[string]any{"type": "string"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string `json:"projectId"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Config == nil {
				return ToolOutput{}, errAIVisConfigNotInit
			}
			state, err := deps.Config.GetTracker(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			dto := toAIVisTrackerStateDTO(state)
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisTrackerText(dto), dto), nil
		},
	}
}

func formatAIVisTrackerText(s aivisTrackerStateDTO) string {
	if !s.Configured || s.Tracker == nil {
		return fmt.Sprintf("AI visibility tracker is not configured (providerConfigured=%t).\nNext step: %s",
			s.ProviderConfigured, s.NextStep)
	}
	activePrompts := 0
	for _, p := range s.Prompts {
		if p.ArchivedAt == nil {
			activePrompts++
		}
	}
	nextCheck := emptyCell
	if s.Tracker.NextCheckAt != nil {
		nextCheck = *s.Tracker.NextCheckAt
	}
	return fmt.Sprintf("AI visibility tracker %s: enabled=%t, schedule=%s, market=%s/%d/%s, engines=%s, prompts=%d (%d active), recentRuns=%d, nextCheckAt=%s.\nNext step: %s",
		s.Tracker.ID, s.Tracker.Enabled, s.Tracker.ScheduleInterval,
		s.Tracker.CountryCode, s.Tracker.LocationCode, s.Tracker.LanguageCode,
		strings.Join(s.Engines, ","), len(s.Prompts), activePrompts, len(s.RecentRuns), nextCheck, s.NextStep)
}

// ---------------------------------------------------------------------------
// 2. generate_ai_visibility_prompts

func generateAIVisPromptsTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "generate_ai_visibility_prompts",
		Title: "Generate AI visibility prompts",
		Description: "Generate up to 5 editable, neutral B2B buyer prompt suggestions for a topic from the project's saved context and competitors. " +
			"Saves nothing until you call save_ai_visibility_tracker.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"topic":     map[string]any{"type": "string", "maxLength": aivis.MaxTopicLength, "description": "Optional topic focus for prompt suggestions (max 100 characters)."},
			"excludePrompts": map[string]any{
				"type":        "array",
				"maxItems":    aivis.MaxGenerateExcludePrompts,
				"items":       map[string]any{"type": "string", "minLength": 1, "maxLength": aivis.MaxPromptLength},
				"description": "Optional prompts to avoid repeating (up to 10).",
			},
			"locationCode": intSchema("Required. Numeric target market location code (e.g. 2840 for United States).", 1),
			"languageCode": aivisLanguageCodeProperty("Required. Target language code (2 to 10 characters, e.g. 'en')."),
		}, "projectId", "locationCode", "languageCode"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"topic":            map[string]any{"type": "string"},
			"prompts":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"estimatedCostUsd": map[string]any{"type": "number"},
			"actualCostUsd":    map[string]any{"type": "number"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID      string   `json:"projectId"`
				Topic          *string  `json:"topic"`
				ExcludePrompts []string `json:"excludePrompts"`
				LocationCode   *int     `json:"locationCode"`
				LanguageCode   *string  `json:"languageCode"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			checkOptionalRunes(&issues, "topic", in.Topic, aivis.MaxTopicLength)
			if len(in.ExcludePrompts) > aivis.MaxGenerateExcludePrompts {
				issues.Add("excludePrompts", "must contain at most "+strconv.Itoa(aivis.MaxGenerateExcludePrompts)+" items")
			} else {
				for i, p := range in.ExcludePrompts {
					checkRunes(&issues, "excludePrompts."+strconv.Itoa(i), p, 1, aivis.MaxPromptLength)
				}
			}
			if in.LocationCode == nil {
				issues.Add("locationCode", reasonRequired)
			} else {
				checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			}
			if in.LanguageCode == nil {
				issues.Add("languageCode", reasonRequired)
			} else {
				checkRunes(&issues, "languageCode", *in.LanguageCode, aivisMinLanguageRunes, aivisMaxLanguageRunes)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Config == nil {
				return ToolOutput{}, errAIVisConfigNotInit
			}
			res, err := deps.Config.GeneratePrompts(ctx, pid, aivis.GeneratePromptsInput{
				Topic:          strOr(in.Topic, ""),
				ExcludePrompts: in.ExcludePrompts,
				LocationCode:   *in.LocationCode,
				LanguageCode:   *in.LanguageCode,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := aivisGeneratePromptsDTO{
				Topic:            res.Topic,
				Prompts:          append(make([]string, 0, len(res.Prompts)), res.Prompts...),
				EstimatedCostUSD: res.EstimatedCostUSD,
				ActualCostUSD:    res.ActualCostUSD,
			}
			lines := make([]string, 0, len(dto.Prompts)+1)
			lines = append(lines, fmt.Sprintf("Generated %d prompt suggestion(s) for topic %q (not saved yet):", len(dto.Prompts), dto.Topic))
			for _, p := range dto.Prompts {
				lines = append(lines, "- "+p)
			}
			return aivisSuccessOutput(ctx, pid.String(), strings.Join(lines, "\n"), dto), nil
		},
	}
}

// ---------------------------------------------------------------------------
// 3. save_ai_visibility_tracker

func saveAIVisTrackerTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "save_ai_visibility_tracker",
		Title: "Save AI visibility tracker",
		Description: "Create or update a project's AI search visibility tracker settings (engines, market) and mutate tracked prompts. " +
			"Prompt text edits preserve history by archiving the prior prompt and inserting a replacement row.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":        ProjectIDProperty(),
			"engines":          aivisEnginesProperty("Active AI engines to track (1 to 6)."),
			"locationCode":     intSchema("Numeric target market location code (e.g. 2840).", 1),
			"languageCode":     aivisLanguageCodeProperty("Target language code (2 to 10 characters, e.g. 'en')."),
			"prompts":          map[string]any{"type": "array", "maxItems": aivis.MaxActivePrompts, "items": aivisPromptPatchItemSchema(), "description": "Prompts to add or update (max 300 active prompts)."},
			"archivePromptIds": aivisUUIDListProperty(aivis.MaxActivePrompts, "Prompt IDs to archive."),
		}, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"state":    objectSchema(),
			"created":  map[string]any{"type": "integer"},
			"updated":  map[string]any{"type": "integer"},
			"restored": map[string]any{"type": "integer"},
			"skipped":  map[string]any{"type": "integer"},
			"archived": map[string]any{"type": "integer"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID        string                `json:"projectId"`
				Engines          []string              `json:"engines"`
				LocationCode     *int                  `json:"locationCode"`
				LanguageCode     *string               `json:"languageCode"`
				Prompts          []aivisPromptPatchArg `json:"prompts"`
				ArchivePromptIDs []string              `json:"archivePromptIds"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			engines := parseAIVisEnginesArg(&issues, "engines", in.Engines)
			checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			if in.LanguageCode != nil {
				checkRunes(&issues, "languageCode", *in.LanguageCode, aivisMinLanguageRunes, aivisMaxLanguageRunes)
			}
			prompts := parseAIVisPromptPatchesArg(&issues, "prompts", in.Prompts)
			archiveIDs := parseAIVisUUIDSliceArg(&issues, "archivePromptIds", in.ArchivePromptIDs, aivis.MaxActivePrompts)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Config == nil {
				return ToolOutput{}, errAIVisConfigNotInit
			}
			res, err := deps.Config.SaveTracker(ctx, pid, aivis.SaveTrackerInput{
				Engines:          engines,
				LocationCode:     in.LocationCode,
				LanguageCode:     in.LanguageCode,
				Prompts:          prompts,
				ArchivePromptIDs: archiveIDs,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := aivisSaveTrackerDTO{
				State:    toAIVisTrackerStateDTO(res.State),
				Created:  res.Created,
				Updated:  res.Updated,
				Restored: res.Restored,
				Skipped:  res.Skipped,
				Archived: res.Archived,
			}
			text := fmt.Sprintf("Saved AI visibility tracker (engines=%s): %d created, %d updated, %d restored, %d skipped, %d archived.\nNext step: %s",
				strings.Join(dto.State.Engines, ","), dto.Created, dto.Updated, dto.Restored, dto.Skipped, dto.Archived, dto.State.NextStep)
			return aivisSuccessOutput(ctx, pid.String(), text, dto), nil
		},
	}
}

// ---------------------------------------------------------------------------
// 4. estimate_ai_visibility_cost

func estimateAIVisCostTool(deps AIVisToolDeps) ToolDefinition {
	patchSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"description":          "Optional hypothetical tracker edits to price before saving.",
		"properties": map[string]any{
			"engines":          aivisEnginesProperty("Proposed active engines (1 to 6)."),
			"locationCode":     intSchema("Proposed numeric location code.", 1),
			"languageCode":     aivisLanguageCodeProperty("Proposed language code (2 to 10 characters)."),
			"scheduleInterval": enumSchema(aivisScheduleIntervals, "Proposed schedule interval: daily, weekly, or monthly."),
			"prompts":          map[string]any{"type": "array", "maxItems": aivis.MaxActivePrompts, "items": aivisPromptPatchItemSchema(), "description": "Proposed prompt additions or edits."},
			"archivePromptIds": aivisUUIDListProperty(aivis.MaxActivePrompts, "Proposed prompt IDs to archive."),
		},
	}
	return ToolDefinition{
		Name:  "estimate_ai_visibility_cost",
		Title: "Estimate AI visibility cost",
		Description: "Compute an offline USD and credit-equivalent cost estimate for scheduled runs, immediate live run-now checks, and monthly spend. " +
			"Makes zero outbound paid calls. Call this before run_ai_visibility_check.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":        ProjectIDProperty(),
			"scheduleInterval": enumSchema(aivisScheduleIntervals, "Optional schedule interval override: daily, weekly, or monthly."),
			"patch":            patchSchema,
			"promptIds":        aivisUUIDListProperty(aivis.MaxActivePrompts, "Optional subset of active prompt IDs to price."),
		}, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"promptCount":       map[string]any{"type": "integer"},
			"engineCount":       map[string]any{"type": "integer"},
			"observations":      map[string]any{"type": "integer"},
			"costUsd":           map[string]any{"type": "number"},
			"scheduledCostUsd":  map[string]any{"type": "number"},
			"runNowCostUsd":     map[string]any{"type": "number"},
			"costCredits":       map[string]any{"type": "integer"},
			"runNowCostCredits": map[string]any{"type": "integer"},
			"scheduleInterval":  map[string]any{"type": "string"},
			"checksPerMonth":    map[string]any{"type": "integer"},
			"monthlyCostUsd":    map[string]any{"type": "number"},
			"currency":          map[string]any{"type": "string"},
			"warnings":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID        string  `json:"projectId"`
				ScheduleInterval *string `json:"scheduleInterval"`
				Patch            *struct {
					Engines          []string              `json:"engines"`
					LocationCode     *int                  `json:"locationCode"`
					LanguageCode     *string               `json:"languageCode"`
					ScheduleInterval *string               `json:"scheduleInterval"`
					Prompts          []aivisPromptPatchArg `json:"prompts"`
					ArchivePromptIDs []string              `json:"archivePromptIds"`
				} `json:"patch"`
				PromptIDs []string `json:"promptIds"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			checkEnum(&issues, "scheduleInterval", in.ScheduleInterval, aivisScheduleIntervals)
			var intervalPtr *aivis.ScheduleInterval
			if in.ScheduleInterval != nil {
				iv := aivis.ScheduleInterval(*in.ScheduleInterval)
				intervalPtr = &iv
			}
			var patch *aivis.TrackerPatch
			if in.Patch != nil {
				pEngines := parseAIVisEnginesArg(&issues, "patch.engines", in.Patch.Engines)
				checkMinInt(&issues, "patch.locationCode", in.Patch.LocationCode, 1)
				if in.Patch.LanguageCode != nil {
					checkRunes(&issues, "patch.languageCode", *in.Patch.LanguageCode, aivisMinLanguageRunes, aivisMaxLanguageRunes)
				}
				checkEnum(&issues, "patch.scheduleInterval", in.Patch.ScheduleInterval, aivisScheduleIntervals)
				var pInterval *aivis.ScheduleInterval
				if in.Patch.ScheduleInterval != nil {
					iv := aivis.ScheduleInterval(*in.Patch.ScheduleInterval)
					pInterval = &iv
				}
				pPrompts := parseAIVisPromptPatchesArg(&issues, "patch.prompts", in.Patch.Prompts)
				pArchives := parseAIVisUUIDSliceArg(&issues, "patch.archivePromptIds", in.Patch.ArchivePromptIDs, aivis.MaxActivePrompts)
				patch = &aivis.TrackerPatch{
					Engines:          pEngines,
					LocationCode:     in.Patch.LocationCode,
					LanguageCode:     in.Patch.LanguageCode,
					ScheduleInterval: pInterval,
					Prompts:          pPrompts,
					ArchivePromptIDs: pArchives,
				}
			}
			promptIDs := parseAIVisUUIDSliceArg(&issues, "promptIds", in.PromptIDs, aivis.MaxActivePrompts)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Config == nil {
				return ToolOutput{}, errAIVisConfigNotInit
			}
			est, err := deps.Config.EstimateCost(ctx, pid, aivis.EstimateCostInput{
				ScheduleInterval: intervalPtr,
				Patch:            patch,
				PromptIDs:        promptIDs,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := aivisCostEstimateDTO{
				PromptCount:       est.PromptCount,
				EngineCount:       est.EngineCount,
				Observations:      est.Observations,
				CostUSD:           est.ScheduledCostUSD,
				ScheduledCostUSD:  est.ScheduledCostUSD,
				RunNowCostUSD:     est.RunNowCostUSD,
				CostCredits:       est.CostCredits,
				RunNowCostCredits: est.RunNowCostCredits,
				ScheduleInterval:  string(est.ScheduleInterval),
				ChecksPerMonth:    est.ChecksPerMonth,
				MonthlyCostUSD:    est.MonthlyCostUSD,
				Currency:          est.Currency,
				Warnings:          append(make([]string, 0, len(est.Warnings)), est.Warnings...),
			}
			text := fmt.Sprintf("AI visibility estimate: %d %s x %d %s = %d observations; scheduled $%.4f (%d credits), run-now $%.4f (%d credits), monthly (%s, %d checks) $%.4f %s.",
				dto.PromptCount, plural(dto.PromptCount, "prompt"),
				dto.EngineCount, plural(dto.EngineCount, "engine"),
				dto.Observations, dto.CostUSD, dto.CostCredits,
				dto.RunNowCostUSD, dto.RunNowCostCredits,
				dto.ScheduleInterval, dto.ChecksPerMonth, dto.MonthlyCostUSD, dto.Currency)
			if len(dto.Warnings) > 0 {
				text += "\nWarnings: " + strings.Join(dto.Warnings, "; ")
			}
			return aivisSuccessOutput(ctx, pid.String(), text, dto), nil
		},
	}
}

// ---------------------------------------------------------------------------
// 5. set_ai_visibility_schedule

func setAIVisScheduleTool(deps AIVisToolDeps) ToolDefinition {
	scheduleTimeSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"hour", "minute"},
		"description":          "Optional wall-clock cron time for daily or weekly schedules.",
		"properties": map[string]any{
			"hour":     intSchema("Hour of day (0 to 23).", 0, 23),
			"minute":   intSchema("Minute of hour (0 to 59).", 0, 59),
			"weekday":  intSchema("Day of week for weekly schedules (0=Sunday .. 6=Saturday).", 0, 6),
			"timeZone": map[string]any{"type": "string", "minLength": 1, "maxLength": aivisMaxTimeZoneRunes, "description": "Valid IANA timezone name (default UTC)."},
		},
	}
	return ToolDefinition{
		Name:  "set_ai_visibility_schedule",
		Title: "Set AI visibility schedule",
		Description: "Enable or pause recurring AI visibility checks and optionally configure cadence and wall-clock schedule time. " +
			"Enabling for the first time with no prior scheduled or baseline run automatically enqueues a baseline run.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":        ProjectIDProperty(),
			"enabled":          map[string]any{"type": "boolean", "description": "Required. Enable (true) or pause (false) recurring AI visibility tracking."},
			"scheduleInterval": enumSchema(aivisScheduleIntervals, "Optional cadence: daily, weekly, or monthly."),
			"scheduleTime":     scheduleTimeSchema,
		}, "projectId", "enabled"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"state":       objectSchema(),
			"baselineRun": map[string]any{"type": []any{"object", "null"}},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID        string  `json:"projectId"`
				Enabled          *bool   `json:"enabled"`
				ScheduleInterval *string `json:"scheduleInterval"`
				ScheduleTime     *struct {
					Hour     *int    `json:"hour"`
					Minute   *int    `json:"minute"`
					Weekday  *int    `json:"weekday"`
					TimeZone *string `json:"timeZone"`
				} `json:"scheduleTime"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if in.Enabled == nil {
				issues.Add("enabled", reasonRequired)
			}
			checkEnum(&issues, "scheduleInterval", in.ScheduleInterval, aivisScheduleIntervals)
			var intervalPtr *aivis.ScheduleInterval
			if in.ScheduleInterval != nil {
				iv := aivis.ScheduleInterval(*in.ScheduleInterval)
				intervalPtr = &iv
			}
			var schedTime *aivis.ScheduleTime
			if in.ScheduleTime != nil {
				if in.ScheduleTime.Hour == nil {
					issues.Add("scheduleTime.hour", reasonRequired)
				} else {
					checkIntRange(&issues, "scheduleTime.hour", in.ScheduleTime.Hour, 0, 23)
				}
				if in.ScheduleTime.Minute == nil {
					issues.Add("scheduleTime.minute", reasonRequired)
				} else {
					checkIntRange(&issues, "scheduleTime.minute", in.ScheduleTime.Minute, 0, 59)
				}
				checkIntRange(&issues, "scheduleTime.weekday", in.ScheduleTime.Weekday, 0, 6)
				if in.ScheduleTime.TimeZone != nil {
					checkRunes(&issues, "scheduleTime.timeZone", *in.ScheduleTime.TimeZone, 1, aivisMaxTimeZoneRunes)
				}
				if in.ScheduleTime.Hour != nil && in.ScheduleTime.Minute != nil {
					schedTime = &aivis.ScheduleTime{
						Hour:     *in.ScheduleTime.Hour,
						Minute:   *in.ScheduleTime.Minute,
						Weekday:  in.ScheduleTime.Weekday,
						TimeZone: strOr(in.ScheduleTime.TimeZone, ""),
					}
				}
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Config == nil {
				return ToolOutput{}, errAIVisConfigNotInit
			}
			res, err := deps.Config.SetSchedule(ctx, pid, aivis.SetScheduleInput{
				Enabled:          *in.Enabled,
				ScheduleInterval: intervalPtr,
				ScheduleTime:     schedTime,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			var baselineDTO *aivisRunDTO
			if res.BaselineRun != nil {
				r := toAIVisRunDTO(*res.BaselineRun)
				baselineDTO = &r
			}
			dto := aivisSetScheduleDTO{
				State:       toAIVisTrackerStateDTO(res.State),
				BaselineRun: baselineDTO,
			}
			stateLabel := "paused"
			if *in.Enabled {
				stateLabel = "enabled"
			}
			nextCheck := emptyCell
			intervalStr := emptyCell
			if dto.State.Tracker != nil {
				intervalStr = dto.State.Tracker.ScheduleInterval
				if dto.State.Tracker.NextCheckAt != nil {
					nextCheck = *dto.State.Tracker.NextCheckAt
				}
			}
			text := fmt.Sprintf("AI visibility schedule %s (%s, nextCheckAt=%s).", stateLabel, intervalStr, nextCheck)
			if baselineDTO != nil {
				text += fmt.Sprintf(" Baseline run %s started (expected=%d); poll get_ai_visibility_run.", baselineDTO.ID, baselineDTO.ExpectedCount)
			}
			return aivisSuccessOutput(ctx, pid.String(), text, dto), nil
		},
	}
}

// ---------------------------------------------------------------------------
// 6. run_ai_visibility_check

func runAIVisCheckTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "run_ai_visibility_check",
		Title: "Run AI visibility check",
		Description: "Enqueue an immediate on-demand AI visibility run guarded by maxCostUsd and local budget limits. " +
			"Rejects concurrent active runs with code RUN_IN_PROGRESS and active runId. Poll progress with get_ai_visibility_run.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"maxCostUsd": map[string]any{
				"type":             "number",
				"exclusiveMinimum": 0,
				"maximum":          aivis.MaxManualRunCostUSD,
				"description":      "Required. Caller-approved maximum USD cost ceiling (> 0 and <= 100). Call estimate_ai_visibility_cost first.",
			},
			"promptIds": aivisUUIDListProperty(aivis.MaxActivePrompts, "Optional subset of active prompt IDs for a targeted spot-check."),
		}, "projectId", "maxCostUsd"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"run":   objectSchema(),
			"jobId": map[string]any{"type": "string"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID  string   `json:"projectId"`
				MaxCostUSD *float64 `json:"maxCostUsd"`
				PromptIDs  []string `json:"promptIds"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if in.MaxCostUSD == nil {
				issues.Add("maxCostUsd", reasonRequired)
			} else if math.IsNaN(*in.MaxCostUSD) || math.IsInf(*in.MaxCostUSD, 0) || *in.MaxCostUSD <= 0 || *in.MaxCostUSD > aivis.MaxManualRunCostUSD {
				issues.Add("maxCostUsd", "must be greater than 0 and at most 100")
			}
			promptIDs := parseAIVisUUIDSliceArg(&issues, "promptIds", in.PromptIDs, aivis.MaxActivePrompts)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Config == nil {
				return ToolOutput{}, errAIVisConfigNotInit
			}
			res, err := deps.Config.RunCheck(ctx, pid, aivis.RunCheckInput{
				MaxCostUSD: *in.MaxCostUSD,
				PromptIDs:  promptIDs,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := aivisRunCheckDTO{
				Run:   toAIVisRunDTO(res.Run),
				JobID: res.JobID.String(),
			}
			text := fmt.Sprintf("Started AI visibility run %s (job=%s, status=%s, expected=%d). Poll get_ai_visibility_run for updates.",
				dto.Run.ID, dto.JobID, dto.Run.Status, dto.Run.ExpectedCount)
			return aivisSuccessOutput(ctx, pid.String(), text, dto), nil
		},
	}
}

// ---------------------------------------------------------------------------
// 7. get_ai_visibility_run

func getAIVisRunTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:        "get_ai_visibility_run",
		Title:       "Get AI visibility run",
		Description: "Inspect the status, 3-state observation counts (answered, no_answer, failed, pending), per-engine breakdown, and pollAfterSeconds for one AI visibility run. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"runId":     map[string]any{"type": "string", "pattern": UUIDPattern, "description": "Required. AI visibility run ID."},
		}, "projectId", "runId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"id":                 map[string]any{"type": "string"},
			"trackerId":          map[string]any{"type": "string"},
			"jobId":              nullableString(),
			"trigger":            map[string]any{"type": "string"},
			"status":             map[string]any{"type": "string"},
			"countryCode":        map[string]any{"type": "string"},
			"locationCode":       map[string]any{"type": "integer"},
			"languageCode":       map[string]any{"type": "string"},
			"engines":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"expectedCount":      map[string]any{"type": "integer"},
			"answeredCount":      map[string]any{"type": "integer"},
			"noAnswerCount":      map[string]any{"type": "integer"},
			"failedCount":        map[string]any{"type": "integer"},
			"pendingCount":       map[string]any{"type": "integer"},
			"engineCounts":       objectSchema(),
			"evaluatorMode":      map[string]any{"type": "string"},
			"evaluatorDegraded":  map[string]any{"type": "boolean"},
			"lateReadDeadlineAt": map[string]any{"type": "string"},
			"pollAfterSeconds":   nullableInt(),
			"createdAt":          map[string]any{"type": "string"},
			"completedAt":        nullableString(),
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string `json:"projectId"`
				RunID     string `json:"runId"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			rid := ParseUUIDArg(&issues, "runId", in.RunID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Results == nil {
				return ToolOutput{}, errAIVisResultsNotInit
			}
			rv, err := deps.Results.GetRun(ctx, pid, rid)
			if err != nil {
				return ToolOutput{}, err
			}
			dto := toAIVisRunDTO(rv)
			text := fmt.Sprintf("Run %s (%s): status=%s, expected=%d (answered=%d, no_answer=%d, failed=%d, pending=%d).",
				dto.ID, dto.Trigger, dto.Status, dto.ExpectedCount, dto.AnsweredCount, dto.NoAnswerCount, dto.FailedCount, dto.PendingCount)
			if dto.PollAfterSeconds != nil {
				text += fmt.Sprintf(" Poll again in %ds.", *dto.PollAfterSeconds)
			}
			return aivisSuccessOutput(ctx, pid.String(), text, dto), nil
		},
	}
}

// ---------------------------------------------------------------------------
// 8. get_ai_visibility_results

func getAIVisResultsTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_ai_visibility_results",
		Title: "Get AI visibility results",
		Description: "Read paginated AI visibility prompt/engine observations, answered-only brand mention/citation summaries, and 3-state coverage. " +
			"Omitting runId selects the latest baseline or scheduled run (never manual spot-checks). Uses no credits.",
		InputSchema: ObjectSchema(aivisResultFilterProperties(true, true), "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"runId":          nullableString(),
			"run":            map[string]any{"type": []any{"object", "null"}},
			"rows":           map[string]any{"type": "array", "items": objectSchema()},
			"totalCount":     map[string]any{"type": "integer"},
			"nextCursor":     nullableString(),
			"summaries":      map[string]any{"type": "array", "items": objectSchema()},
			"coverage":       objectSchema(),
			"appliedFilters": objectSchema(),
			"truncated":      map[string]any{"type": "boolean"},
			"meta":           objectSchema(),
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID      string   `json:"projectId"`
				RunID          *string  `json:"runId"`
				Topic          *string  `json:"topic"`
				Engines        []string `json:"engines"`
				PromptID       *string  `json:"promptId"`
				IncludeHistory *bool    `json:"includeHistory"`
				CompetitorGap  *bool    `json:"competitorGap"`
				Branded        *string  `json:"branded"`
				Cursor         *string  `json:"cursor"`
				Limit          *int     `json:"limit"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			runID := parseOptionalUUIDArg(&issues, "runId", in.RunID)
			checkOptionalRunes(&issues, "topic", in.Topic, aivis.MaxTopicLength)
			engines := parseAIVisEnginesArg(&issues, "engines", in.Engines)
			promptID := parseOptionalUUIDArg(&issues, "promptId", in.PromptID)
			checkEnum(&issues, "branded", in.Branded, aivisBrandedModes)
			cursor := checkAIVisCursor(&issues, "cursor", in.Cursor)
			checkIntRange(&issues, "limit", in.Limit, 1, aivis.MaxMCPResultsLimit)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Results == nil {
				return ToolOutput{}, errAIVisResultsNotInit
			}
			res, err := deps.Results.GetResults(ctx, pid, aivis.ResultsQueryInput{
				RunID:          runID,
				Topic:          strOr(in.Topic, ""),
				Engines:        engines,
				PromptID:       promptID,
				IncludeHistory: in.IncludeHistory != nil && *in.IncludeHistory,
				CompetitorGap:  in.CompetitorGap != nil && *in.CompetitorGap,
				Branded:        strOr(in.Branded, "neutral"),
				Cursor:         cursor,
				Limit:          intOr(in.Limit, aivis.DefaultResultsLimit),
				MaxLimit:       aivis.MaxMCPResultsLimit,
			})
			if err != nil {
				return ToolOutput{}, err
			}

			var runDTO *aivisRunDTO
			if res.Run != nil {
				r := toAIVisRunDTO(*res.Run)
				runDTO = &r
			}
			rows := make([]aivisObservationRowDTO, 0, len(res.Rows))
			for _, r := range res.Rows {
				rows = append(rows, toAIVisObservationRowDTO(r))
			}
			summaries := make([]aivisBrandSummaryDTO, 0, len(res.Summaries))
			for _, s := range res.Summaries {
				summaries = append(summaries, aivisBrandSummaryDTO{
					BrandName:     s.BrandName,
					BrandDomain:   s.BrandDomain,
					IsTargetBrand: s.IsTargetBrand,
					Answers:       s.Answers,
					Mentions:      s.Mentions,
					Citations:     s.Citations,
					MentionRate:   s.MentionRate,
					CitationRate:  s.CitationRate,
					AvgPosition:   s.AvgPosition,
					PositionTotal: s.PositionTotal,
					PositionCount: s.PositionCount,
				})
			}
			dto := aivisResultsDTO{
				RunID:      optionalUUIDString(res.RunID),
				Run:        runDTO,
				Rows:       rows,
				TotalCount: res.TotalCount,
				NextCursor: res.NextCursor,
				Summaries:  summaries,
				Coverage:   toAIVisCoverageDTO(res.Coverage),
				AppliedFilters: aivisAppliedFiltersDTO{
					RunID:          optionalUUIDString(res.AppliedFilters.RunID),
					Topic:          res.AppliedFilters.Topic,
					Engines:        formatAIVisEngines(res.AppliedFilters.Engines),
					PromptID:       optionalUUIDString(res.AppliedFilters.PromptID),
					IncludeHistory: res.AppliedFilters.IncludeHistory,
					CompetitorGap:  res.AppliedFilters.CompetitorGap,
					Branded:        res.AppliedFilters.Branded,
					Limit:          res.AppliedFilters.Limit,
					Offset:         res.AppliedFilters.Offset,
				},
				Truncated: res.Truncated,
				Meta:      toAIVisEvaluatorMetaDTO(res.Meta),
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisResultsText(dto), dto), nil
		},
	}
}

func formatAIVisResultsText(d aivisResultsDTO) string {
	var b strings.Builder
	runLabel := "none"
	if d.RunID != nil {
		runLabel = *d.RunID
	}
	fmt.Fprintf(&b, "AI visibility results (run=%s): showing %d of %d %s; coverage %d/%d answered (%d no_answer, %d failed, %d pending).",
		runLabel, len(d.Rows), d.TotalCount, plural(d.TotalCount, "observation"),
		d.Coverage.Answered, d.Coverage.Expected, d.Coverage.NoAnswer, d.Coverage.Failed, d.Coverage.Pending)
	if d.Meta.Degraded {
		b.WriteString(" [DEGRADED]")
	}
	if len(d.Summaries) > 0 {
		b.WriteString("\n\n")
		sRows := make([][]string, 0, len(d.Summaries))
		for _, s := range d.Summaries {
			role := "competitor"
			if s.IsTargetBrand {
				role = "target"
			}
			sRows = append(sRows, []string{
				FormatCell(s.BrandName), role, FormatCell(s.Answers),
				formatOptionalPct(s.MentionRate), formatOptionalPct(s.CitationRate), FormatCell(s.AvgPosition),
			})
		}
		b.WriteString(FormatTable([]string{"brand", "role", "answers", "mentionRate", "citationRate", "avgPos"}, sRows))
	}
	if len(d.Rows) > 0 {
		b.WriteString("\n\n")
		oRows := make([][]string, 0, len(d.Rows))
		for _, r := range d.Rows {
			oRows = append(oRows, []string{
				r.ID, TruncateCell(r.PromptText, 60), r.Engine, r.Status,
				FormatCell(r.TargetMentioned), FormatCell(r.TargetCited), FormatCell(r.SourceCount),
			})
		}
		b.WriteString(FormatTable([]string{"observationId", "prompt", "engine", "status", "mentioned", "cited", "sources"}, oRows))
	}
	if d.NextCursor != nil {
		fmt.Fprintf(&b, "\nNext cursor: %s", *d.NextCursor)
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 9. get_ai_visibility_answer

func getAIVisAnswerTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_ai_visibility_answer",
		Title: "Get AI visibility answer",
		Description: "Read one stored AI answer with cleaned prose, raw Markdown, ranked cited URLs, and UTF-16 brand mention highlight spans. " +
			"Truncates answer text above 24,000 characters unless full is true. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":     ProjectIDProperty(),
			"observationId": map[string]any{"type": "string", "pattern": UUIDPattern, "description": "Required. Observation ID from get_ai_visibility_results or get_ai_visibility_sources."},
			"full":          map[string]any{"type": "boolean", "description": "When true, return untruncated answer text and Markdown (default false)."},
		}, "projectId", "observationId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"observation":           objectSchema(),
			"answerText":            nullableString(),
			"answerMarkdown":        nullableString(),
			"sources":               map[string]any{"type": "array", "items": objectSchema()},
			"mentions":              map[string]any{"type": "array", "items": objectSchema()},
			"requestedLocationCode": map[string]any{"type": "integer"},
			"requestedLanguageCode": map[string]any{"type": "string"},
			"truncated":             map[string]any{"type": "boolean"},
			"meta":                  objectSchema(),
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID     string `json:"projectId"`
				ObservationID string `json:"observationId"`
				Full          *bool  `json:"full"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			oid := ParseUUIDArg(&issues, "observationId", in.ObservationID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Results == nil {
				return ToolOutput{}, errAIVisResultsNotInit
			}
			res, err := deps.Results.GetAnswer(ctx, pid, oid, in.Full != nil && *in.Full)
			if err != nil {
				return ToolOutput{}, err
			}
			sources := make([]aivisSourceDTO, 0, len(res.Sources))
			for _, s := range res.Sources {
				sources = append(sources, toAIVisSourceDTO(s))
			}
			mentions := make([]aivisBrandMatchDTO, 0, len(res.Mentions))
			for _, m := range res.Mentions {
				mentions = append(mentions, toAIVisAnswerMentionDTO(m))
			}
			dto := aivisAnswerDetailDTO{
				Observation:           toAIVisObservationRowDTO(res.Observation),
				AnswerText:            res.AnswerText,
				AnswerMarkdown:        res.AnswerMarkdown,
				Sources:               sources,
				Mentions:              mentions,
				RequestedLocationCode: res.RequestedLocationCode,
				RequestedLanguageCode: res.RequestedLanguageCode,
				Truncated:             res.Truncated,
				Meta:                  toAIVisEvaluatorMetaDTO(res.Meta),
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisAnswerText(dto), dto), nil
		},
	}
}

func formatAIVisAnswerText(d aivisAnswerDetailDTO) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Observation %s (%s, status=%s)\nPrompt: %s\nMarket: %d/%s | Sources: %d | Mentions: %d",
		d.Observation.ID, d.Observation.Engine, d.Observation.Status,
		d.Observation.PromptText, d.RequestedLocationCode, d.RequestedLanguageCode,
		len(d.Sources), len(d.Mentions))
	if d.Truncated {
		b.WriteString(" | Truncated: yes")
	}
	if d.AnswerText != nil && strings.TrimSpace(*d.AnswerText) != "" {
		preview := *d.AnswerText
		if runeLen(preview) > aivisTextAnswerPreview {
			preview = preview[:runePrefixLen(preview, aivisTextAnswerPreview)] + ellipsis
		}
		b.WriteString("\n\nAnswer:\n")
		b.WriteString(preview)
	}
	if len(d.Sources) > 0 {
		b.WriteString("\n\nSources:")
		for _, s := range d.Sources {
			fmt.Fprintf(&b, "\n%d. [%s] %s", s.Rank, s.Ownership, s.URL)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 10. get_ai_visibility_sources

func getAIVisSourcesTool(deps AIVisToolDeps) ToolDefinition {
	props := aivisResultFilterProperties(true, true)
	props["groupBy"] = enumSchema(aivisSourceGroupByModes, "Aggregation granularity: url (default) or domain.")
	props["ownership"] = enumSchema(aivisSourceOwnershipModes, "Ownership filter: all (default), own, competitor, or other.")
	return ToolDefinition{
		Name:  "get_ai_visibility_sources",
		Title: "Get AI visibility cited sources",
		Description: "Aggregate cited URLs or domains across answered AI visibility observations with ownership classification (own, competitor, other) and up to 20 supporting observation IDs per row. " +
			"Omitting runId selects the latest baseline or scheduled run. Uses no credits.",
		InputSchema: ObjectSchema(props, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"runId":      nullableString(),
			"rows":       map[string]any{"type": "array", "items": objectSchema()},
			"totalCount": map[string]any{"type": "integer"},
			"nextCursor": nullableString(),
			"coverage":   objectSchema(),
			"groupBy":    map[string]any{"type": "string"},
			"ownership":  map[string]any{"type": "string"},
			"truncated":  map[string]any{"type": "boolean"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID      string   `json:"projectId"`
				RunID          *string  `json:"runId"`
				Topic          *string  `json:"topic"`
				Engines        []string `json:"engines"`
				PromptID       *string  `json:"promptId"`
				IncludeHistory *bool    `json:"includeHistory"`
				CompetitorGap  *bool    `json:"competitorGap"`
				Branded        *string  `json:"branded"`
				Cursor         *string  `json:"cursor"`
				Limit          *int     `json:"limit"`
				GroupBy        *string  `json:"groupBy"`
				Ownership      *string  `json:"ownership"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			runID := parseOptionalUUIDArg(&issues, "runId", in.RunID)
			checkOptionalRunes(&issues, "topic", in.Topic, aivis.MaxTopicLength)
			engines := parseAIVisEnginesArg(&issues, "engines", in.Engines)
			promptID := parseOptionalUUIDArg(&issues, "promptId", in.PromptID)
			checkEnum(&issues, "branded", in.Branded, aivisBrandedModes)
			cursor := checkAIVisCursor(&issues, "cursor", in.Cursor)
			checkIntRange(&issues, "limit", in.Limit, 1, aivis.MaxMCPResultsLimit)
			checkEnum(&issues, "groupBy", in.GroupBy, aivisSourceGroupByModes)
			checkEnum(&issues, "ownership", in.Ownership, aivisSourceOwnershipModes)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Results == nil {
				return ToolOutput{}, errAIVisResultsNotInit
			}
			res, err := deps.Results.GetSources(ctx, pid, aivis.SourcesQueryInput{
				RunID:          runID,
				Topic:          strOr(in.Topic, ""),
				Engines:        engines,
				PromptID:       promptID,
				IncludeHistory: in.IncludeHistory != nil && *in.IncludeHistory,
				CompetitorGap:  in.CompetitorGap != nil && *in.CompetitorGap,
				Branded:        strOr(in.Branded, "neutral"),
				GroupBy:        strOr(in.GroupBy, "url"),
				Ownership:      strOr(in.Ownership, "all"),
				Cursor:         cursor,
				Limit:          intOr(in.Limit, aivis.DefaultResultsLimit),
				MaxLimit:       aivis.MaxMCPResultsLimit,
			})
			if err != nil {
				return ToolOutput{}, err
			}

			rows := make([]aivisAggregatedSourceDTO, 0, len(res.Rows))
			for _, r := range res.Rows {
				engCounts := make(map[string]int, len(r.EngineCounts))
				for eng, cnt := range r.EngineCounts {
					engCounts[string(eng)] = cnt
				}
				obsIDs := make([]string, 0, len(r.SupportingObservationIDs))
				for _, oid := range r.SupportingObservationIDs {
					obsIDs = append(obsIDs, oid.String())
				}
				rows = append(rows, aivisAggregatedSourceDTO{
					URL:                      r.URL,
					Domain:                   r.Domain,
					Title:                    r.Title,
					Ownership:                r.Ownership,
					Citations:                r.Citations,
					AnswerCount:              r.AnswerCount,
					PromptCount:              r.PromptCount,
					URLCount:                 r.URLCount,
					EngineCounts:             engCounts,
					AvgRank:                  r.AvgRank,
					SupportingObservationIDs: obsIDs,
				})
			}
			dto := aivisSourcesDTO{
				RunID:      optionalUUIDString(res.RunID),
				Rows:       rows,
				TotalCount: res.TotalCount,
				NextCursor: res.NextCursor,
				Coverage:   toAIVisCoverageDTO(res.Coverage),
				GroupBy:    res.GroupBy,
				Ownership:  res.Ownership,
				Truncated:  res.Truncated,
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisSourcesText(dto), dto), nil
		},
	}
}

func formatAIVisSourcesText(d aivisSourcesDTO) string {
	var b strings.Builder
	runLabel := "none"
	if d.RunID != nil {
		runLabel = *d.RunID
	}
	fmt.Fprintf(&b, "AI visibility sources (run=%s, groupBy=%s, ownership=%s): showing %d of %d.",
		runLabel, d.GroupBy, d.Ownership, len(d.Rows), d.TotalCount)
	if len(d.Rows) > 0 {
		b.WriteString("\n\n")
		tRows := make([][]string, 0, len(d.Rows))
		for _, r := range d.Rows {
			label := r.Domain
			if r.URL != nil && *r.URL != "" {
				label = *r.URL
			}
			tRows = append(tRows, []string{
				TruncateCell(label, 80), r.Ownership, FormatCell(r.Citations),
				FormatCell(r.AnswerCount), FormatCell(r.AvgRank),
			})
		}
		b.WriteString(FormatTable([]string{"source", "ownership", "citations", "answers", "avgRank"}, tRows))
	}
	if d.NextCursor != nil {
		fmt.Fprintf(&b, "\nNext cursor: %s", *d.NextCursor)
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 11. get_ai_visibility_trend

func getAIVisTrendTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_ai_visibility_trend",
		Title: "Get AI visibility trend",
		Description: "Compute 90%-coverage-gated 6-tuple Matched-Cells AI visibility trends over 7, 28, or 90 days. " +
			"Publishes period deltas only when comparison is comparable; suppresses deltas on incomplete, scope_changed, no_previous, or no_data. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"days":      map[string]any{"type": "integer", "enum": aivisTrendDaysEnum, "description": "Comparison window in days: 7 (default), 28, or 90."},
			"branded":   enumSchema(aivisBrandedModes, "Prompt cohort filter: neutral (unbranded, default), branded, or all."),
		}, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"days":       map[string]any{"type": "integer"},
			"branded":    map[string]any{"type": "string"},
			"comparison": map[string]any{"type": "string"},
			"current":    objectSchema(),
			"previous":   objectSchema(),
			"mentions":   objectSchema(),
			"citations":  objectSchema(),
			"engines":    map[string]any{"type": "array", "items": objectSchema()},
			"runs":       map[string]any{"type": "array", "items": objectSchema()},
			"meta":       objectSchema(),
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string  `json:"projectId"`
				Days      *int    `json:"days"`
				Branded   *string `json:"branded"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if in.Days != nil && *in.Days != 7 && *in.Days != 28 && *in.Days != 90 {
				issues.Add("days", "must be one of 7, 28, 90")
			}
			checkEnum(&issues, "branded", in.Branded, aivisBrandedModes)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Results == nil {
				return ToolOutput{}, errAIVisResultsNotInit
			}
			res, err := deps.Results.GetTrend(ctx, pid, intOr(in.Days, 7), strOr(in.Branded, "neutral"))
			if err != nil {
				return ToolOutput{}, err
			}
			engines := make([]aivisEngineTrendDTO, 0, len(res.Engines))
			for _, e := range res.Engines {
				engines = append(engines, aivisEngineTrendDTO{
					Engine:           string(e.Engine),
					Comparison:       e.Comparison,
					CurrentCoverage:  e.CurrentCoverage,
					PreviousCoverage: e.PreviousCoverage,
					MatchedCells:     e.MatchedCells,
					Mentions:         toAIVisTrendMetricDTO(e.Mentions),
					Citations:        toAIVisTrendMetricDTO(e.Citations),
				})
			}
			runs := make([]aivisTrendRunPointDTO, 0, len(res.Runs))
			for _, r := range res.Runs {
				runs = append(runs, aivisTrendRunPointDTO{
					RunID:        r.RunID.String(),
					CreatedAt:    formatTime(r.CreatedAt),
					Status:       r.Status,
					Answered:     r.Answered,
					Expected:     r.Expected,
					MentionRate:  r.MentionRate,
					CitationRate: r.CitationRate,
				})
			}
			dto := aivisTrendDTO{
				Days:       res.Days,
				Branded:    res.Branded,
				Comparison: res.Comparison,
				Current:    toAIVisTrendPeriodDTO(res.Current),
				Previous:   toAIVisTrendPeriodDTO(res.Previous),
				Mentions:   toAIVisTrendMetricDTO(res.Mentions),
				Citations:  toAIVisTrendMetricDTO(res.Citations),
				Engines:    engines,
				Runs:       runs,
				Meta: aivisCapabilityMetaDTO{
					ProviderVersion: res.Meta.ProviderVersion,
					LatencyMS:       res.Meta.LatencyMS,
					Degraded:        res.Meta.Degraded,
				},
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisTrendText(dto), dto), nil
		},
	}
}

func formatAIVisTrendText(d aivisTrendDTO) string {
	var b strings.Builder
	fmt.Fprintf(&b, "AI visibility trend (%dd, cohort=%s): comparison=%s, current coverage %.0f%% (%d/%d), previous coverage %.0f%% (%d/%d), matchedCells=%d.\nMentions: %s (delta %s) | Citations: %s (delta %s).",
		d.Days, d.Branded, d.Comparison,
		d.Current.Coverage*100, d.Current.Answered, d.Current.Expected,
		d.Previous.Coverage*100, d.Previous.Answered, d.Previous.Expected,
		d.Current.MatchedCells,
		formatOptionalPct(d.Mentions.Current), formatOptionalDelta(d.Mentions.Change),
		formatOptionalPct(d.Citations.Current), formatOptionalDelta(d.Citations.Change))
	if len(d.Engines) > 0 {
		b.WriteString("\n\n")
		rows := make([][]string, 0, len(d.Engines))
		for _, e := range d.Engines {
			rows = append(rows, []string{
				e.Engine, e.Comparison,
				formatOptionalPct(e.Mentions.Current), formatOptionalDelta(e.Mentions.Change),
				formatOptionalPct(e.Citations.Current), formatOptionalDelta(e.Citations.Change),
			})
		}
		b.WriteString(FormatTable([]string{"engine", "comparison", "mentions", "mentionDelta", "citations", "citationDelta"}, rows))
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 12. export_ai_visibility_data

func exportAIVisDataTool(deps AIVisToolDeps) ToolDefinition {
	props := aivisResultFilterProperties(false, false)
	props["format"] = enumSchema(aivisExportFormats, "Export file format: json (default) or csv (9-column formula-safe CSV).")
	return ToolDefinition{
		Name:  "export_ai_visibility_data",
		Title: "Export AI visibility data",
		Description: "Write a local JSON or 9-column formula-safe CSV export file (mode 0600, 1h download TTL) for one AI visibility run. " +
			"Returns both an HTTP download url when a local server base URL is active and the local filePath for stdio callers. Uses no credits.",
		InputSchema: ObjectSchema(props, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"exportId":  map[string]any{"type": "string"},
			"runId":     map[string]any{"type": "string"},
			"format":    map[string]any{"type": "string"},
			"rowCount":  map[string]any{"type": "integer"},
			"expiresAt": map[string]any{"type": "string"},
			"url":       map[string]any{"type": "string"},
			"filePath":  map[string]any{"type": "string"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID     string   `json:"projectId"`
				RunID         *string  `json:"runId"`
				Topic         *string  `json:"topic"`
				Engines       []string `json:"engines"`
				PromptID      *string  `json:"promptId"`
				CompetitorGap *bool    `json:"competitorGap"`
				Branded       *string  `json:"branded"`
				Format        *string  `json:"format"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			runID := parseOptionalUUIDArg(&issues, "runId", in.RunID)
			checkOptionalRunes(&issues, "topic", in.Topic, aivis.MaxTopicLength)
			engines := parseAIVisEnginesArg(&issues, "engines", in.Engines)
			promptID := parseOptionalUUIDArg(&issues, "promptId", in.PromptID)
			checkEnum(&issues, "branded", in.Branded, aivisBrandedModes)
			checkEnum(&issues, "format", in.Format, aivisExportFormats)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Results == nil {
				return ToolOutput{}, errAIVisResultsNotInit
			}
			meta, err := deps.Results.CreateExport(ctx, pid, aivis.ExportInput{
				RunID:         runID,
				Topic:         strOr(in.Topic, ""),
				Engines:       engines,
				PromptID:      promptID,
				CompetitorGap: in.CompetitorGap != nil && *in.CompetitorGap,
				Branded:       strOr(in.Branded, "neutral"),
				Format:        strOr(in.Format, "json"),
			})
			if err != nil {
				return ToolOutput{}, err
			}
			exportURL := ""
			if base := baseURL(ctx); base != "" {
				exportURL = base + meta.DownloadURL
			}
			dto := aivisExportDTO{
				ExportID:  meta.ExportID.String(),
				RunID:     meta.RunID.String(),
				Format:    meta.Format,
				RowCount:  meta.RowCount,
				ExpiresAt: formatTime(meta.ExpiresAt),
				URL:       exportURL,
				FilePath:  meta.FilePath,
			}
			text := fmt.Sprintf("Exported %d %s from run %s as %s (expires %s).\nFile: %s",
				dto.RowCount, plural(dto.RowCount, "row"), dto.RunID, dto.Format, dto.ExpiresAt, dto.FilePath)
			if dto.URL != "" {
				text += "\nDownload URL: " + dto.URL
			}
			out := aivisSuccessOutput(ctx, pid.String(), text, dto)
			if dto.URL != "" {
				out.Meta["url"] = dto.URL
			}
			return out, nil
		},
	}
}

// ---------------------------------------------------------------------------
// Stateless Group 4 DTOs & helpers (strict camelCase, zero fabricated volume).

type aivisExplorerCitationDTO struct {
	URL          string  `json:"url"`
	Domain       string  `json:"domain"`
	Title        *string `json:"title,omitempty"`
	MatchedBrand bool    `json:"matchedBrand"`
}

type aivisExplorerModelResultDTO struct {
	Model                string                     `json:"model"`
	ModelName            string                     `json:"modelName,omitempty"`
	Status               string                     `json:"status"`
	Text                 string                     `json:"text,omitempty"`
	Citations            []aivisExplorerCitationDTO `json:"citations"`
	FanOutQueries        []string                   `json:"fanOutQueries"`
	OutputTokens         int                        `json:"outputTokens"`
	WebSearch            bool                       `json:"webSearch"`
	WebSearchCountryCode *string                    `json:"webSearchCountryCode,omitempty"`
	BrandMentioned       bool                       `json:"brandMentioned"`
	HighlightSpans       []aivisTextSpanDTO         `json:"highlightSpans"`
	CacheHit             bool                       `json:"cacheHit"`
	ErrorCode            string                     `json:"errorCode,omitempty"`
	Message              string                     `json:"message,omitempty"`
}

type aivisExplorePromptDTO struct {
	Prompt           string                        `json:"prompt"`
	HighlightBrand   *string                       `json:"highlightBrand"`
	FetchedAt        string                        `json:"fetchedAt"`
	Results          []aivisExplorerModelResultDTO `json:"results"`
	EstimatedCostUSD float64                       `json:"estimatedCostUsd"`
}

type aivisResearchedPromptSourceDTO struct {
	URL    string  `json:"url"`
	Domain string  `json:"domain"`
	Title  *string `json:"title,omitempty"`
	Own    bool    `json:"own"`
}

type aivisResearchedPromptDTO struct {
	Text           string                           `json:"text"`
	Variants       []string                         `json:"variants"`
	Sources        []aivisResearchedPromptSourceDTO `json:"sources"`
	OwnDomainCited bool                             `json:"ownDomainCited"`
	BrandMentioned bool                             `json:"brandMentioned"`
	Tracked        bool                             `json:"tracked"`
}

type aivisPromptResearchCacheHitDTO struct {
	Stage1 bool `json:"stage1"`
	Stage2 bool `json:"stage2"`
}

type aivisResearchPromptsDTO struct {
	Keyword          string                         `json:"keyword"`
	Prompts          []aivisResearchedPromptDTO     `json:"prompts"`
	CacheHit         aivisPromptResearchCacheHitDTO `json:"cacheHit"`
	SemanticTopics   []string                       `json:"semanticTopics"`
	EstimatedCostUSD float64                        `json:"estimatedCostUsd"`
	Meta             aivisCapabilityMetaDTO         `json:"meta"`
}

type aivisCompleteResearchSetupDTO struct {
	Keywords []string                      `json:"keywords"`
	Status   string                        `json:"status"`
	Review   *researchProjectWebsiteOutput `json:"review"`
}

type aivisResearchKeywordsDTO struct {
	Keywords      []string `json:"keywords"`
	TrackedTopics []string `json:"trackedTopics"`
}

func toAIVisWebsiteResearchDraftDTO(draft *aivis.WebsiteResearchDraft) *researchProjectWebsiteOutput {
	if draft == nil {
		return nil
	}
	comps := make([]verifiedCompetitorDTO, 0, len(draft.Competitors))
	for _, c := range draft.Competitors {
		comps = append(comps, verifiedCompetitorDTO{
			Name:      c.Name,
			Domain:    c.Domain,
			Notes:     c.Notes,
			SourceURL: c.SourceURL,
		})
	}
	topics := make([]suggestedTopicDTO, 0, len(draft.SuggestedTopics))
	for _, t := range draft.SuggestedTopics {
		topics = append(topics, suggestedTopicDTO{
			Name:    t.Name,
			Prompts: append(make([]string, 0, len(t.Prompts)), t.Prompts...),
		})
	}
	return &researchProjectWebsiteOutput{
		Name:                draft.Name,
		Domain:              draft.Domain,
		Overview:            draft.Overview,
		Competitors:         comps,
		PreserveCompetitors: draft.PreserveCompetitors,
		SuggestedTopics:     topics,
		SuggestedKeywords:   append(make([]string, 0, len(draft.SuggestedKeywords)), draft.SuggestedKeywords...),
	}
}

func parseAIVisExplorerModelsArg(issues *InputIssues, path string, raw []string) []aivis.ModelSlug {
	if raw == nil {
		return nil
	}
	if len(raw) < 1 || len(raw) > aivisMaxExplorerModels {
		issues.Add(path, "must contain 1 to "+strconv.Itoa(aivisMaxExplorerModels)+" items")
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]aivis.ModelSlug, 0, len(raw))
	for i, v := range raw {
		if !slices.Contains(aivisExplorerModelStrings, v) {
			issues.Add(path+"."+strconv.Itoa(i), "must be one of "+strings.Join(aivisExplorerModelStrings, ", "))
			continue
		}
		if _, dup := seen[v]; dup {
			issues.Add(path, "must not contain duplicate models")
			continue
		}
		seen[v] = struct{}{}
		out = append(out, aivis.ModelSlug(v))
	}
	return out
}

func validateAIVisKeywordBatch(issues *InputIssues, path string, items []string) {
	if len(items) > aivis.MaxResearchKeywords {
		issues.Add(path, "must contain at most "+strconv.Itoa(aivis.MaxResearchKeywords)+" items")
		return
	}
	for i, item := range items {
		checkRunes(issues, path+"."+strconv.Itoa(i), item, 1, aivis.MaxResearchKeywordRunes)
	}
}

func aivisKeywordBatchProperty(description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"maxItems":    aivis.MaxResearchKeywords,
		"items":       map[string]any{"type": "string", "minLength": 1, "maxLength": aivis.MaxResearchKeywordRunes},
		"description": description,
	}
}

// ---------------------------------------------------------------------------
// 13. explore_prompt

func explorePromptTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "explore_prompt",
		Title: "Explore AI prompt",
		Description: "Run a stateless side-by-side live comparison for one B2B buyer prompt across 1 to 4 AI models (chat_gpt, claude, gemini, perplexity) " +
			"with per-model fault isolation, optional brand mention highlighting, and a 7-day local cache. " +
			"Defaults to models=['chat_gpt'] and webSearch=true; when webSearch is true and webSearchCountryCode is omitted, automatically resolves the project market country when supported by every requested model.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"prompt": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   aivis.ExplorerMaxPromptRunes,
				"description": "Required. Buyer prompt to compare across AI models (1 to 500 characters).",
			},
			"models": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    aivisMaxExplorerModels,
				"uniqueItems": true,
				"items":       map[string]any{"type": "string", "enum": aivisExplorerModelStrings},
				"description": "Optional AI models to compare (1 to 4 unique slugs: chat_gpt, claude, gemini, perplexity; default ['chat_gpt']).",
			},
			"highlightBrand": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   aivis.ExplorerMaxHighlightBrandRunes,
				"description": "Optional brand name to highlight in answers and citations at zero extra cost (1 to 250 characters).",
			},
			"webSearch": map[string]any{
				"type":        "boolean",
				"description": "Optional. Enable live web search grounding when answering the prompt (default true).",
			},
			"webSearchCountryCode": map[string]any{
				"type":        "string",
				"pattern":     aivisISO2CountryPattern,
				"description": "Optional 2-letter ISO 3166-1 alpha-2 country code for web search. When omitted and webSearch is true, auto-resolves the project's market country if supported by every requested model.",
			},
		}, "projectId", "prompt"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"prompt":           map[string]any{"type": "string"},
			"highlightBrand":   nullableString(),
			"fetchedAt":        map[string]any{"type": "string"},
			"results":          map[string]any{"type": "array", "items": objectSchema()},
			"estimatedCostUsd": map[string]any{"type": "number"},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID            string   `json:"projectId"`
				Prompt               string   `json:"prompt"`
				Models               []string `json:"models"`
				HighlightBrand       *string  `json:"highlightBrand"`
				WebSearch            *bool    `json:"webSearch"`
				WebSearchCountryCode *string  `json:"webSearchCountryCode"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			checkRunes(&issues, "prompt", in.Prompt, 1, aivis.ExplorerMaxPromptRunes)
			models := parseAIVisExplorerModelsArg(&issues, "models", in.Models)
			if in.HighlightBrand != nil {
				checkRunes(&issues, "highlightBrand", *in.HighlightBrand, 1, aivis.ExplorerMaxHighlightBrandRunes)
			}
			if in.WebSearchCountryCode != nil && !aivisISO2CountryRe.MatchString(*in.WebSearchCountryCode) {
				issues.Add("webSearchCountryCode", "must be a 2-letter ISO 3166-1 alpha-2 country code")
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Explorer == nil {
				return ToolOutput{}, errAIVisExplorerNotInit
			}

			webSearch := boolOrDefault(in.WebSearch, true)
			countryCode := strOr(in.WebSearchCountryCode, "")
			autoResolve := webSearch && countryCode == ""

			res, err := deps.Explorer.ExplorePrompt(ctx, pid, aivis.ExplorePromptInput{
				Prompt:                    in.Prompt,
				Models:                    models,
				WebSearch:                 &webSearch,
				WebSearchCountryCode:      countryCode,
				HighlightBrand:            strOr(in.HighlightBrand, ""),
				AutoResolveProjectCountry: autoResolve,
			})
			if err != nil {
				return ToolOutput{}, err
			}

			results := make([]aivisExplorerModelResultDTO, 0, len(res.Results))
			for _, r := range res.Results {
				cites := make([]aivisExplorerCitationDTO, 0, len(r.Citations))
				for _, c := range r.Citations {
					cites = append(cites, aivisExplorerCitationDTO{
						URL:          c.URL,
						Domain:       c.Domain,
						Title:        c.Title,
						MatchedBrand: c.MatchedBrand,
					})
				}
				results = append(results, aivisExplorerModelResultDTO{
					Model:                string(r.Model),
					ModelName:            r.ModelName,
					Status:               r.Status,
					Text:                 r.Text,
					Citations:            cites,
					FanOutQueries:        append(make([]string, 0, len(r.FanOutQueries)), r.FanOutQueries...),
					OutputTokens:         r.OutputTokens,
					WebSearch:            r.WebSearch,
					WebSearchCountryCode: r.WebSearchCountryCode,
					BrandMentioned:       r.BrandMentioned,
					HighlightSpans:       toAIVisSpansDTO(r.HighlightSpans),
					CacheHit:             r.CacheHit,
					ErrorCode:            r.ErrorCode,
					Message:              r.Message,
				})
			}

			dto := aivisExplorePromptDTO{
				Prompt:           res.Prompt,
				HighlightBrand:   res.HighlightBrand,
				FetchedAt:        formatTime(res.FetchedAt),
				Results:          results,
				EstimatedCostUSD: res.EstimatedCostUSD,
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisExplorePromptText(dto), dto), nil
		},
	}
}

func formatAIVisExplorePromptText(d aivisExplorePromptDTO) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Explored prompt across %d %s (estimatedCostUsd=$%.4f): %q",
		len(d.Results), plural(len(d.Results), "model"), d.EstimatedCostUSD, d.Prompt)
	if d.HighlightBrand != nil && *d.HighlightBrand != "" {
		fmt.Fprintf(&b, " | highlightBrand=%q", *d.HighlightBrand)
	}
	for _, r := range d.Results {
		b.WriteString("\n\n")
		if r.Status != "ok" {
			fmt.Fprintf(&b, "## %s [ERROR: %s]\n%s", r.Model, r.ErrorCode, r.Message)
			continue
		}
		modelLabel := r.Model
		if r.ModelName != "" {
			modelLabel += " (" + r.ModelName + ")"
		}
		cc := emptyCell
		if r.WebSearchCountryCode != nil && *r.WebSearchCountryCode != "" {
			cc = *r.WebSearchCountryCode
		}
		fmt.Fprintf(&b, "## %s | webSearch=%s | country=%s | brandMentioned=%s | cacheHit=%s | outputTokens=%d",
			modelLabel, FormatCell(r.WebSearch), cc, FormatCell(r.BrandMentioned), FormatCell(r.CacheHit), r.OutputTokens)
		if strings.TrimSpace(r.Text) != "" {
			preview := r.Text
			if runeLen(preview) > aivisTextAnswerPreview {
				preview = preview[:runePrefixLen(preview, aivisTextAnswerPreview)] + ellipsis
			}
			b.WriteString("\n")
			b.WriteString(preview)
		}
		if len(r.FanOutQueries) > 0 {
			b.WriteString("\nFan-out queries: ")
			b.WriteString(strings.Join(r.FanOutQueries, "; "))
		}
		if len(r.Citations) > 0 {
			b.WriteString("\nCitations:")
			for i, c := range r.Citations {
				tag := ""
				if c.MatchedBrand {
					tag = " [matchedBrand]"
				}
				fmt.Fprintf(&b, "\n%d. %s%s", i+1, c.URL, tag)
			}
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 14. research_ai_visibility_prompts

func researchAIVisPromptsTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "research_ai_visibility_prompts",
		Title: "Research AI visibility prompts",
		Description: "Discover relevant B2B buyer questions for a keyword via 2-stage 24-hour cached AI prompt research: " +
			"Stage 1 recalls candidate questions from LLM mentions and Stage 2 filters them against the project's business overview and collapses near-duplicate phrasings. " +
			"Questions are ordered by relative demand; raw provider volume estimates are intentionally omitted.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"keyword": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   aivis.MaxResearchKeywordRunes,
				"description": "Required. Seed topic or keyword to research buyer questions for (1 to 100 characters).",
			},
		}, "projectId", "keyword"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"keyword":          map[string]any{"type": "string"},
			"prompts":          map[string]any{"type": "array", "items": objectSchema()},
			"cacheHit":         objectSchema(),
			"semanticTopics":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"estimatedCostUsd": map[string]any{"type": "number"},
			"meta":             objectSchema(),
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string `json:"projectId"`
				Keyword   string `json:"keyword"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			checkRunes(&issues, "keyword", in.Keyword, 1, aivis.MaxResearchKeywordRunes)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Research == nil {
				return ToolOutput{}, errAIVisResearchNotInit
			}
			res, err := deps.Research.ResearchPrompts(ctx, pid, aivis.ResearchPromptsInput{
				Keyword: in.Keyword,
			})
			if err != nil {
				return ToolOutput{}, err
			}

			prompts := make([]aivisResearchedPromptDTO, 0, len(res.Prompts))
			for _, p := range res.Prompts {
				sources := make([]aivisResearchedPromptSourceDTO, 0, len(p.Sources))
				for _, s := range p.Sources {
					sources = append(sources, aivisResearchedPromptSourceDTO{
						URL:    s.URL,
						Domain: s.Domain,
						Title:  s.Title,
						Own:    s.Own,
					})
				}
				prompts = append(prompts, aivisResearchedPromptDTO{
					Text:           p.Text,
					Variants:       append(make([]string, 0, len(p.Variants)), p.Variants...),
					Sources:        sources,
					OwnDomainCited: p.OwnDomainCited,
					BrandMentioned: p.BrandMentioned,
					Tracked:        p.Tracked,
				})
			}

			dto := aivisResearchPromptsDTO{
				Keyword: res.Keyword,
				Prompts: prompts,
				CacheHit: aivisPromptResearchCacheHitDTO{
					Stage1: res.CacheHit.Stage1,
					Stage2: res.CacheHit.Stage2,
				},
				SemanticTopics:   append(make([]string, 0, len(res.SemanticTopics)), res.SemanticTopics...),
				EstimatedCostUSD: res.EstimatedCostUSD,
				Meta: aivisCapabilityMetaDTO{
					ProviderVersion: res.Meta.ProviderVersion,
					LatencyMS:       res.Meta.LatencyMS,
					Degraded:        res.Meta.Degraded,
				},
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisResearchPromptsText(dto), dto), nil
		},
	}
}

func formatAIVisResearchPromptsText(d aivisResearchPromptsDTO) string {
	var b strings.Builder
	fmt.Fprintf(&b, "AI prompt research for %q: %d %s (cacheHit: stage1=%t, stage2=%t, estimatedCostUsd=$%.4f).",
		d.Keyword, len(d.Prompts), plural(len(d.Prompts), "question"),
		d.CacheHit.Stage1, d.CacheHit.Stage2, d.EstimatedCostUSD)
	if d.Meta.Degraded {
		b.WriteString(" [DEGRADED]")
	}
	if len(d.SemanticTopics) > 0 {
		b.WriteString("\nSemantic topics: ")
		b.WriteString(strings.Join(d.SemanticTopics, ", "))
	}
	if len(d.Prompts) == 0 {
		b.WriteString("\nNo relevant buyer questions matched this keyword.")
		return b.String()
	}
	b.WriteString("\n\n")
	rows := make([][]string, 0, len(d.Prompts))
	for _, p := range d.Prompts {
		rows = append(rows, []string{
			TruncateCell(p.Text, 80),
			FormatCell(len(p.Variants)),
			FormatCell(len(p.Sources)),
			FormatCell(p.OwnDomainCited),
			FormatCell(p.BrandMentioned),
			FormatCell(p.Tracked),
		})
	}
	b.WriteString(FormatTable([]string{"question", "variants", "sources", "ownCited", "brandMentioned", "tracked"}, rows))
	return b.String()
}

// ---------------------------------------------------------------------------
// 15. complete_ai_research_setup

func completeAIResearchSetupTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "complete_ai_research_setup",
		Title: "Complete AI research setup",
		Description: "Bootstrap or check Prompt Research setup for a project. Short-circuits at zero cost with status 'ready' when an AI visibility tracker already exists. " +
			"Otherwise researches the project's website: returns status 'review' with a website research draft when business overview or competitors are missing (call save_project_website_setup after confirming with the user), " +
			"or seeds the weekly tracker and research keywords and returns status 'ready' when context is already complete. Never triggers immediate paid baseline collection.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
		}, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"keywords": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"status":   map[string]any{"type": "string", "enum": aivisSetupStatuses},
			"review":   map[string]any{"type": []any{"object", "null"}},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string `json:"projectId"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Research == nil {
				return ToolOutput{}, errAIVisResearchNotInit
			}
			res, err := deps.Research.StartResearchSetup(ctx, pid, aivis.StartResearchSetupInput{
				RunSeededTracking: false,
				RequireDomain:     true,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := aivisCompleteResearchSetupDTO{
				Keywords: append(make([]string, 0, len(res.Keywords)), res.Keywords...),
				Status:   res.Status,
				Review:   toAIVisWebsiteResearchDraftDTO(res.Review),
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisCompleteResearchSetupText(dto), dto), nil
		},
	}
}

func formatAIVisCompleteResearchSetupText(d aivisCompleteResearchSetupDTO) string {
	var b strings.Builder
	fmt.Fprintf(&b, "AI research setup status: %s (%d %s).",
		d.Status, len(d.Keywords), plural(len(d.Keywords), "keyword"))
	if len(d.Keywords) > 0 {
		b.WriteString("\nKeywords: ")
		b.WriteString(strings.Join(d.Keywords, ", "))
	}
	if d.Review != nil {
		b.WriteString("\n\n")
		b.WriteString(formatResearchProjectWebsiteText(*d.Review))
	} else if d.Status == "ready" {
		b.WriteString("\nPrompt research is ready. No paid baseline collection run was started automatically.")
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// 16. update_ai_research_keywords

func updateAIResearchKeywordsTool(deps AIVisToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "update_ai_research_keywords",
		Title: "Update AI research keywords",
		Description: "Read or update a project's saved AI research keywords (max 100 entries, each 1 to 100 characters). " +
			"When both add and remove are omitted or empty, performs a zero-cost read returning merged saved keywords and active non-General tracker topics without modifying stored data. " +
			"When add is supplied, prepends or moves added keywords to the top of the saved list; remove deletes matching saved entries.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"remove":    aivisKeywordBatchProperty("Optional list of saved research keywords to remove (up to 100 items, 1 to 100 characters each)."),
			"add":       aivisKeywordBatchProperty("Optional list of research keywords to add or move to the top of the saved list (up to 100 items, 1 to 100 characters each)."),
		}, "projectId"),
		OutputSchema: aivisEnvelopeOutputSchema(map[string]any{
			"keywords":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"trackedTopics": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		}),
		Group:             aiVisibilityGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string   `json:"projectId"`
				Remove    []string `json:"remove"`
				Add       []string `json:"add"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			validateAIVisKeywordBatch(&issues, "remove", in.Remove)
			validateAIVisKeywordBatch(&issues, "add", in.Add)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if deps.Research == nil {
				return ToolOutput{}, errAIVisResearchNotInit
			}
			res, err := deps.Research.UpdateResearchKeywords(ctx, pid, in.Add, in.Remove)
			if err != nil {
				return ToolOutput{}, err
			}
			dto := aivisResearchKeywordsDTO{
				Keywords:      append(make([]string, 0, len(res.Keywords)), res.Keywords...),
				TrackedTopics: append(make([]string, 0, len(res.TrackedTopics)), res.TrackedTopics...),
			}
			return aivisSuccessOutput(ctx, pid.String(), formatAIVisResearchKeywordsText(dto, len(in.Add), len(in.Remove)), dto), nil
		},
	}
}

func formatAIVisResearchKeywordsText(d aivisResearchKeywordsDTO, added, removed int) string {
	var b strings.Builder
	if added == 0 && removed == 0 {
		fmt.Fprintf(&b, "AI research keywords (read-only): %d %s, %d tracked %s.",
			len(d.Keywords), plural(len(d.Keywords), "keyword"),
			len(d.TrackedTopics), plural(len(d.TrackedTopics), "topic"))
	} else {
		fmt.Fprintf(&b, "Updated AI research keywords (+%d, -%d): %d %s, %d tracked %s.",
			added, removed,
			len(d.Keywords), plural(len(d.Keywords), "keyword"),
			len(d.TrackedTopics), plural(len(d.TrackedTopics), "topic"))
	}
	if len(d.Keywords) > 0 {
		b.WriteString("\nKeywords: ")
		b.WriteString(strings.Join(d.Keywords, ", "))
	} else {
		b.WriteString("\nKeywords: none")
	}
	if len(d.TrackedTopics) > 0 {
		b.WriteString("\nTracked topics: ")
		b.WriteString(strings.Join(d.TrackedTopics, ", "))
	}
	return b.String()
}
