package aivis

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	// DefaultAnswerTruncateRunes is the default rune ceiling for GetAnswer when full is false.
	DefaultAnswerTruncateRunes = 24000

	// ExportTTL is the active download lifetime for local AI visibility export artifacts.
	ExportTTL = 1 * time.Hour

	// ExportSweepAge is the retention ceiling after which expired export sidecars and files are swept.
	ExportSweepAge = 24 * time.Hour

	// MaxSourceSupportingObs caps the number of supporting observation IDs per aggregated source row.
	MaxSourceSupportingObs = 20

	// MaxHistoryRuns caps the number of newest runs spanned when include_history is true.
	MaxHistoryRuns = 50

	// DefaultResultsLimit is the default page size for GetResults and GetSources.
	DefaultResultsLimit = 25

	// MaxResultsLimit is the maximum page size for REST/CLI GetResults and GetSources calls.
	MaxResultsLimit = 500

	// MaxMCPResultsLimit is the maximum page size enforced by MCP tools.
	MaxMCPResultsLimit = 50

	// DefaultListRunsLimit is the default page size for ListRuns.
	DefaultListRunsLimit = 20

	// MaxListRunsLimit is the maximum page size for ListRuns.
	MaxListRunsLimit = 100
)

var offsetCursorRe = regexp.MustCompile(`^[0-9]+$`)

// EvaluatorMeta carries active evaluator mode, provider version, latency, and degraded status
// on REST, CLI, and service responses.
type EvaluatorMeta struct {
	EvaluatorMode   string `json:"evaluator_mode"`
	ProviderVersion string `json:"provider_version,omitempty"`
	LatencyMS       int64  `json:"latency_ms"`
	Degraded        bool   `json:"degraded"`
}

// BrandMatchView is the transport-facing projection of one point-in-time ai_matches row.
type BrandMatchView struct {
	BrandName          string                        `json:"brand_name"`
	BrandDomain        string                        `json:"brand_domain"`
	IsTargetBrand      bool                          `json:"is_target_brand"`
	Mentioned          bool                          `json:"mentioned"`
	Cited              bool                          `json:"cited"`
	MatchSource        string                        `json:"match_source"`
	FirstMentionOffset *int                          `json:"first_mention_offset,omitempty"`
	Spans              []domain.AIVisibilityTextSpan `json:"spans"`
	Sentiment          *string                       `json:"sentiment,omitempty"`
	Score              *float64                      `json:"score,omitempty"`
}

// ObservationRow is the transport-facing projection of one prompt/engine observation row.
type ObservationRow struct {
	ID                 uuid.UUID        `json:"id"`
	RunID              uuid.UUID        `json:"run_id"`
	PromptID           uuid.UUID        `json:"prompt_id"`
	PromptText         string           `json:"prompt_text"`
	Topic              string           `json:"topic"`
	PromptArchivedAt   *time.Time       `json:"prompt_archived_at,omitempty"`
	Engine             Engine           `json:"engine"`
	Branded            bool             `json:"branded"`
	CollectionStatus   string           `json:"collection_status"`
	OutcomeStatus      *string          `json:"outcome_status"`
	Status             string           `json:"status"`
	ModelName          *string          `json:"model_name,omitempty"`
	ErrorCode          *string          `json:"error_code,omitempty"`
	ErrorMessage       *string          `json:"error_message,omitempty"`
	RunTrigger         string           `json:"run_trigger"`
	RunStatus          string           `json:"run_status"`
	RunCreatedAt       time.Time        `json:"run_created_at"`
	CollectedAt        *time.Time       `json:"collected_at,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	TargetMentioned    bool             `json:"target_mentioned"`
	TargetCited        bool             `json:"target_cited"`
	CompetitorMentions int              `json:"competitor_mentions"`
	SourceCount        int              `json:"source_count"`
	Matches            []BrandMatchView `json:"matches"`
}

// SourceView is the transport-facing projection of one normalized citation source on an answer.
type SourceView struct {
	ID           uuid.UUID `json:"id"`
	URL          string    `json:"url"`
	Domain       string    `json:"domain"`
	Title        *string   `json:"title,omitempty"`
	Rank         int       `json:"rank"`
	SourceOrigin string    `json:"source_origin"`
	Ownership    string    `json:"ownership,omitempty"`
}

// AnswerMentionView carries brand match metadata and half-open UTF-16 highlight spans for AnswerDetailResponse.
type AnswerMentionView struct {
	BrandName          string                        `json:"brand_name"`
	BrandDomain        string                        `json:"brand_domain"`
	IsTargetBrand      bool                          `json:"is_target_brand"`
	Mentioned          bool                          `json:"mentioned"`
	Cited              bool                          `json:"cited"`
	MatchSource        string                        `json:"match_source"`
	FirstMentionOffset *int                          `json:"first_mention_offset,omitempty"`
	Spans              []domain.AIVisibilityTextSpan `json:"spans"`
	Sentiment          *string                       `json:"sentiment,omitempty"`
	Score              *float64                      `json:"score,omitempty"`
}

// AppliedResultsFilters echoes the resolved filter and pagination parameters applied to GetResults.
type AppliedResultsFilters struct {
	RunID          *uuid.UUID `json:"run_id,omitempty"`
	Topic          string     `json:"topic,omitempty"`
	Engines        []Engine   `json:"engines,omitempty"`
	PromptID       *uuid.UUID `json:"prompt_id,omitempty"`
	IncludeHistory bool       `json:"include_history"`
	CompetitorGap  bool       `json:"competitor_gap"`
	Branded        string     `json:"branded"`
	Limit          int        `json:"limit"`
	Offset         int        `json:"offset"`
}

// ResultsQueryInput configures scoped filtering and offset-cursor pagination for GetResults.
type ResultsQueryInput struct {
	RunID          *uuid.UUID `json:"run_id,omitempty"`
	Topic          string     `json:"topic,omitempty"`
	Engines        []Engine   `json:"engines,omitempty"`
	PromptID       *uuid.UUID `json:"prompt_id,omitempty"`
	IncludeHistory bool       `json:"include_history,omitempty"`
	CompetitorGap  bool       `json:"competitor_gap,omitempty"`
	Branded        string     `json:"branded,omitempty"`
	Cursor         string     `json:"cursor,omitempty"`
	Limit          int        `json:"limit,omitempty"`
	MaxLimit       int        `json:"-"`
}

// ResultsResponse is the paginated results envelope returned by GetResults.
type ResultsResponse struct {
	RunID          *uuid.UUID            `json:"run_id"`
	Run            *RunView              `json:"run"`
	Rows           []ObservationRow      `json:"rows"`
	TotalCount     int                   `json:"total_count"`
	NextCursor     *string               `json:"next_cursor"`
	Summaries      []BrandSummary        `json:"summaries"`
	Coverage       CoverageView          `json:"coverage"`
	AppliedFilters AppliedResultsFilters `json:"applied_filters"`
	Truncated      bool                  `json:"truncated"`
	Meta           EvaluatorMeta         `json:"meta"`
}

// AnswerDetailResponse holds full or truncated prose, raw Markdown, citations, and UTF-16 mention spans for one observation.
type AnswerDetailResponse struct {
	Observation           ObservationRow      `json:"observation"`
	AnswerText            *string             `json:"answer_text"`
	AnswerMarkdown        *string             `json:"answer_markdown"`
	Sources               []SourceView        `json:"sources"`
	Mentions              []AnswerMentionView `json:"mentions"`
	RequestedLocationCode int                 `json:"requested_location_code"`
	RequestedLanguageCode string              `json:"requested_language_code"`
	Truncated             bool                `json:"truncated"`
	Meta                  EvaluatorMeta       `json:"meta"`
}

// SourcesQueryInput configures scoped filtering, grouping, ownership classification, and pagination for GetSources.
type SourcesQueryInput struct {
	RunID          *uuid.UUID `json:"run_id,omitempty"`
	Topic          string     `json:"topic,omitempty"`
	Engines        []Engine   `json:"engines,omitempty"`
	PromptID       *uuid.UUID `json:"prompt_id,omitempty"`
	IncludeHistory bool       `json:"include_history,omitempty"`
	CompetitorGap  bool       `json:"competitor_gap,omitempty"`
	Branded        string     `json:"branded,omitempty"`
	GroupBy        string     `json:"group_by,omitempty"`
	Ownership      string     `json:"ownership,omitempty"`
	Cursor         string     `json:"cursor,omitempty"`
	Limit          int        `json:"limit,omitempty"`
	MaxLimit       int        `json:"-"`
}

// AggregatedSourceRow aggregates answered-only citation counts, ownership, engine breakdown, and supporting observation IDs.
type AggregatedSourceRow struct {
	URL                      *string        `json:"url,omitempty"`
	Domain                   string         `json:"domain"`
	Title                    *string        `json:"title,omitempty"`
	Ownership                string         `json:"ownership"`
	Citations                int            `json:"citations"`
	AnswerCount              int            `json:"answer_count"`
	PromptCount              int            `json:"prompt_count"`
	URLCount                 int            `json:"url_count"`
	EngineCounts             map[Engine]int `json:"engine_counts"`
	AvgRank                  float64        `json:"avg_rank"`
	SupportingObservationIDs []uuid.UUID    `json:"supporting_observation_ids"`
}

// SourcesResponse is the paginated aggregated citation sources envelope returned by GetSources.
type SourcesResponse struct {
	RunID      *uuid.UUID            `json:"run_id"`
	Rows       []AggregatedSourceRow `json:"rows"`
	TotalCount int                   `json:"total_count"`
	NextCursor *string               `json:"next_cursor"`
	Coverage   CoverageView          `json:"coverage"`
	GroupBy    string                `json:"group_by"`
	Ownership  string                `json:"ownership"`
	Truncated  bool                  `json:"truncated"`
}

// ReEvaluateResponse summarizes offline run re-evaluation across answered observations.
type ReEvaluateResponse struct {
	Run                   RunView        `json:"run"`
	EvaluatedObservations int            `json:"evaluated_observations"`
	Summaries             []BrandSummary `json:"summaries"`
	Meta                  EvaluatorMeta  `json:"meta"`
}

// ExportInput configures single-run JSON or formula-safe CSV export creation.
type ExportInput struct {
	RunID          *uuid.UUID `json:"run_id,omitempty"`
	Topic          string     `json:"topic,omitempty"`
	Engines        []Engine   `json:"engines,omitempty"`
	PromptID       *uuid.UUID `json:"prompt_id,omitempty"`
	IncludeHistory bool       `json:"include_history,omitempty"`
	CompetitorGap  bool       `json:"competitor_gap,omitempty"`
	Branded        string     `json:"branded,omitempty"`
	Format         string     `json:"format,omitempty"`
}

// ExportMetadata describes a freshly written local export artifact and its download endpoint.
type ExportMetadata struct {
	ExportID    uuid.UUID `json:"export_id"`
	ProjectID   uuid.UUID `json:"project_id,omitempty"`
	RunID       uuid.UUID `json:"run_id,omitempty"`
	DownloadURL string    `json:"download_url"`
	ExpiresAt   time.Time `json:"expires_at"`
	Format      string    `json:"format"`
	RowCount    int       `json:"row_count"`
	FilePath    string    `json:"-"`
}

// ExportAnswer is one full untruncated observation entry inside the JSON export envelope.
type ExportAnswer struct {
	RunID          uuid.UUID        `json:"run_id"`
	ObservationID  uuid.UUID        `json:"observation_id"`
	PromptID       uuid.UUID        `json:"prompt_id"`
	Prompt         string           `json:"prompt"`
	Topic          string           `json:"topic"`
	Engine         Engine           `json:"engine"`
	Branded        bool             `json:"branded"`
	Status         string           `json:"status"`
	ModelName      *string          `json:"model_name,omitempty"`
	CollectedAt    *time.Time       `json:"collected_at,omitempty"`
	AnswerText     *string          `json:"answer_text"`
	AnswerMarkdown *string          `json:"answer_markdown"`
	BrandMentions  []string         `json:"brand_mentions"`
	CitationURLs   []string         `json:"citation_urls"`
	Matches        []BrandMatchView `json:"matches"`
	Sources        []SourceView     `json:"sources"`
	ErrorCode      *string          `json:"error_code,omitempty"`
	ErrorMessage   *string          `json:"error_message,omitempty"`
}

// ExportJSONDocument matches the exact Spec §5.1 top-level JSON export envelope.
type ExportJSONDocument struct {
	ExportedAt string         `json:"exportedAt"`
	ProjectID  string         `json:"projectId"`
	Run        RunView        `json:"run"`
	Coverage   CoverageView   `json:"coverage"`
	Answers    []ExportAnswer `json:"answers"`
}

// ExportFile wraps an open local export file handle and its HTTP streaming metadata.
type ExportFile struct {
	ExportID    uuid.UUID
	ProjectID   uuid.UUID
	RunID       uuid.UUID
	Format      string
	ContentType string
	FileName    string
	FilePath    string
	SizeBytes   int64
	CreatedAt   time.Time
	ExpiresAt   time.Time
	Reader      io.ReadCloser
}

// Close closes the underlying export file reader if open.
func (f ExportFile) Close() error {
	if f.Reader == nil {
		return nil
	}
	return f.Reader.Close()
}

type exportSidecar struct {
	ExportID  uuid.UUID `json:"export_id"`
	ProjectID uuid.UUID `json:"project_id"`
	RunID     uuid.UUID `json:"run_id"`
	Format    string    `json:"format"`
	RowCount  int       `json:"row_count"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ResultsServiceOptions wires repository, project context, reconciliation, capability registry,
// local export directory, and injectable clock for ResultsService.
type ResultsServiceOptions struct {
	Repo               Repository
	Projects           ProjectContextReader
	Config             *ConfigService
	ReconcileActiveRun func(ctx context.Context, projectID uuid.UUID) error
	Registry           *provider.Registry
	ExportDir          string
	Now                func() time.Time
}

// ResultsService serves AI visibility runs, paginated results, answer evidence details,
// aggregated cited sources, 90%-gated trends, zero-cost offline run re-evaluation, and
// formula-safe local JSON/CSV exports.
type ResultsService struct {
	repo        Repository
	projects    ProjectContextReader
	config      *ConfigService
	reconcileFn func(ctx context.Context, projectID uuid.UUID) error
	registry    *provider.Registry
	exportDir   string
	now         func() time.Time
}

// NewResultsService constructs a ResultsService from decoupled consumer ports.
func NewResultsService(opts ResultsServiceOptions) *ResultsService {
	return &ResultsService{
		repo:        opts.Repo,
		projects:    opts.Projects,
		config:      opts.Config,
		reconcileFn: opts.ReconcileActiveRun,
		registry:    opts.Registry,
		exportDir:   strings.TrimSpace(opts.ExportDir),
		now:         opts.Now,
	}
}

func (s *ResultsService) requireCoreDeps() error {
	if s == nil || s.repo == nil || s.projects == nil {
		return fmt.Errorf("%w: ResultsService is not initialized", domain.ErrValidation)
	}
	return nil
}

func (s *ResultsService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *ResultsService) reconcileActiveRun(ctx context.Context, projectID uuid.UUID) error {
	if s == nil {
		return nil
	}
	if s.reconcileFn != nil {
		return s.reconcileFn(ctx, projectID)
	}
	if s.config != nil {
		return s.config.ReconcileActiveRun(ctx, projectID)
	}
	return nil
}

func (s *ResultsService) activeEvaluatorMode() string {
	if s != nil && s.registry != nil {
		if m := strings.TrimSpace(s.registry.StatusSnapshot()[domain.CapAIVisibilityEvaluator]); m != "" {
			return m
		}
	}
	return config.ModeLocal
}

// ListRuns reconciles any stale/cancelled active run and returns the project's newest runs.
func (s *ResultsService) ListRuns(ctx context.Context, projectID uuid.UUID, limit int) ([]RunView, error) {
	if err := s.requireCoreDeps(); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = DefaultListRunsLimit
	}
	if limit < 0 || limit > MaxListRunsLimit {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", domain.ErrValidation, MaxListRunsLimit)
	}
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return nil, err
	}
	if err := s.reconcileActiveRun(ctx, projectID); err != nil {
		return nil, err
	}

	runs, err := s.repo.ListRuns(ctx, projectID, limit)
	if err != nil {
		return nil, err
	}
	views := make([]RunView, 0, len(runs))
	for _, r := range runs {
		views = append(views, RunToView(r, pollAfterPtr(r.Status)))
	}
	return views, nil
}

// GetRun reconciles any stale/cancelled active run and returns one run scoped to projectID.
func (s *ResultsService) GetRun(ctx context.Context, projectID, runID uuid.UUID) (RunView, error) {
	if err := s.requireCoreDeps(); err != nil {
		return RunView{}, err
	}
	if runID == uuid.Nil {
		return RunView{}, fmt.Errorf("%w: run_id is required", domain.ErrValidation)
	}
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return RunView{}, err
	}
	if err := s.reconcileActiveRun(ctx, projectID); err != nil {
		return RunView{}, err
	}

	run, err := s.repo.GetRun(ctx, projectID, runID)
	if err != nil {
		return RunView{}, err
	}
	return RunToView(run, pollAfterPtr(run.Status)), nil
}

// GetResults returns filtered, paginated observations, answered-only brand summaries, and 3-state coverage.
// When run_id is omitted and include_history is false, it selects the latest non-manual run (trigger <> 'manual').
func (s *ResultsService) GetResults(ctx context.Context, projectID uuid.UUID, in ResultsQueryInput) (ResultsResponse, error) {
	if err := s.requireCoreDeps(); err != nil {
		return ResultsResponse{}, err
	}
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return ResultsResponse{}, err
	}

	parsed, err := s.validateScopeParams(ctx, projectID, scopeParamsInput{
		RunID:          in.RunID,
		Topic:          in.Topic,
		Engines:        in.Engines,
		PromptID:       in.PromptID,
		IncludeHistory: in.IncludeHistory,
		CompetitorGap:  in.CompetitorGap,
		Branded:        in.Branded,
		Cursor:         in.Cursor,
		Limit:          in.Limit,
		MaxLimit:       in.MaxLimit,
	})
	if err != nil {
		return ResultsResponse{}, err
	}

	scope, err := s.resolveRunScope(ctx, projectID, parsed.runID, parsed.includeHistory)
	if err != nil {
		return ResultsResponse{}, err
	}

	applied := AppliedResultsFilters{
		RunID:          scope.runID,
		Topic:          parsed.topic,
		Engines:        parsed.engines,
		PromptID:       parsed.promptID,
		IncludeHistory: parsed.includeHistory,
		CompetitorGap:  parsed.competitorGap,
		Branded:        parsed.branded,
		Limit:          parsed.limit,
		Offset:         parsed.offset,
	}

	if scope.empty {
		return ResultsResponse{
			RunID:          nil,
			Run:            nil,
			Rows:           []ObservationRow{},
			TotalCount:     0,
			NextCursor:     nil,
			Summaries:      []BrandSummary{},
			Coverage:       CoverageView{},
			AppliedFilters: applied,
			Truncated:      false,
			Meta:           buildStoredEvaluatorMeta(s.activeEvaluatorMode(), false),
		}, nil
	}

	pageFilter := ResultsQueryFilter{
		ProjectID:      projectID,
		RunID:          scope.runID,
		RunIDs:         scope.runIDs,
		Topic:          parsed.topic,
		Engines:        parsed.engines,
		PromptID:       parsed.promptID,
		IncludeHistory: parsed.includeHistory,
		CompetitorGap:  parsed.competitorGap,
		Branded:        parsed.branded,
		Offset:         parsed.offset,
		Limit:          parsed.limit,
	}
	pageDetails, totalCount, err := s.repo.QueryResults(ctx, pageFilter)
	if err != nil {
		return ResultsResponse{}, err
	}

	// Load full scope observations for accurate coverage & brand summaries independent of pagination.
	var scopeDetails []ObservationWithDetails
	if parsed.offset == 0 && len(pageDetails) == totalCount && !parsed.competitorGap {
		scopeDetails = pageDetails
	} else {
		scopeFilter := pageFilter
		scopeFilter.CompetitorGap = false
		scopeFilter.Offset = 0
		scopeFilter.Limit = 0
		scopeDetails, _, err = s.repo.QueryResults(ctx, scopeFilter)
		if err != nil {
			return ResultsResponse{}, err
		}
	}

	// Batch-load matches for all answered observations in scope (plus any page rows) and sources for page rows.
	matchObsIDs := collectAnsweredAndPageIDs(scopeDetails, pageDetails)
	matchesByObs, err := s.repo.ListObservationMatches(ctx, matchObsIDs)
	if err != nil {
		return ResultsResponse{}, err
	}
	pageObsIDs := collectObservationIDs(pageDetails)
	sourcesByObs, err := s.repo.ListObservationSources(ctx, pageObsIDs)
	if err != nil {
		return ResultsResponse{}, err
	}

	hydrateDetails(scopeDetails, nil, matchesByObs)
	hydrateDetails(pageDetails, sourcesByObs, matchesByObs)

	coverage := ComputeCoverage(scopeDetails)

	summaryRows := scopeDetails
	if parsed.competitorGap {
		filtered := make([]ObservationWithDetails, 0, len(scopeDetails))
		for _, d := range scopeDetails {
			if isCompetitorGap(d) {
				filtered = append(filtered, d)
			}
		}
		summaryRows = filtered
	}
	summaries := SummarizeBrands(summaryRows)

	rows := make([]ObservationRow, 0, len(pageDetails))
	for _, d := range pageDetails {
		rows = append(rows, buildObservationRow(d))
	}

	nextCursor, truncated := buildNextCursor(parsed.offset, len(rows), totalCount)

	var runView *RunView
	if scope.run != nil {
		rv := RunToView(*scope.run, pollAfterPtr(scope.run.Status))
		runView = &rv
	}

	return ResultsResponse{
		RunID:          scope.runID,
		Run:            runView,
		Rows:           rows,
		TotalCount:     totalCount,
		NextCursor:     nextCursor,
		Summaries:      summaries,
		Coverage:       coverage,
		AppliedFilters: applied,
		Truncated:      truncated,
		Meta:           buildStoredEvaluatorMeta(scope.evaluatorMode, scope.evaluatorDegraded),
	}, nil
}

// GetAnswer returns one stored observation with prose, raw Markdown, ranked citations, and UTF-16 mention spans.
// Unless full is true, answer_text and answer_markdown are truncated at DefaultAnswerTruncateRunes runes.
func (s *ResultsService) GetAnswer(ctx context.Context, projectID, observationID uuid.UUID, full bool) (AnswerDetailResponse, error) {
	if err := s.requireCoreDeps(); err != nil {
		return AnswerDetailResponse{}, err
	}
	if observationID == uuid.Nil {
		return AnswerDetailResponse{}, fmt.Errorf("%w: observation_id is required", domain.ErrValidation)
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return AnswerDetailResponse{}, err
	}

	detail, err := s.repo.GetObservationDetail(ctx, projectID, observationID)
	if err != nil {
		return AnswerDetailResponse{}, err
	}
	run, err := s.repo.GetRun(ctx, projectID, detail.Observation.RunID)
	if err != nil {
		return AnswerDetailResponse{}, err
	}

	fallbackSpecs, err := s.loadFallbackBrandSpecs(ctx, project)
	if err != nil {
		return AnswerDetailResponse{}, err
	}
	targetDoms, compDoms := resolveObservationBrandDomains(detail.Matches, fallbackSpecs)

	answerText := cloneStrPtr(detail.Observation.CleanedAnswerText)
	answerMarkdown := cloneStrPtr(detail.Observation.RawAnswerMarkdown)
	truncated := false
	answerTextTruncated := false

	if !full {
		if answerText != nil && utf8.RuneCountInString(*answerText) > DefaultAnswerTruncateRunes {
			t := truncateRunes(*answerText, DefaultAnswerTruncateRunes)
			answerText = &t
			truncated = true
			answerTextTruncated = true
		}
		if answerMarkdown != nil && utf8.RuneCountInString(*answerMarkdown) > DefaultAnswerTruncateRunes {
			m := truncateRunes(*answerMarkdown, DefaultAnswerTruncateRunes)
			answerMarkdown = &m
			truncated = true
		}
	}

	maxSpanEnd := -1
	if answerTextTruncated && answerText != nil {
		maxSpanEnd = utf16CodeUnitLen(*answerText)
	}

	sources := buildSourceViews(detail.Sources, targetDoms, compDoms)
	mentions := make([]AnswerMentionView, 0, len(detail.Matches))
	for _, m := range detail.Matches {
		spans := clipHighlightSpans(m.HighlightSpans, maxSpanEnd)
		mentions = append(mentions, AnswerMentionView{
			BrandName:          m.BrandName,
			BrandDomain:        m.BrandDomain,
			IsTargetBrand:      m.IsTargetBrand,
			Mentioned:          m.Mentioned,
			Cited:              m.Cited,
			MatchSource:        m.MatchSource,
			FirstMentionOffset: cloneIntPtr(m.FirstMentionOffset),
			Spans:              spans,
			Sentiment:          cloneStrPtr(m.Sentiment),
			Score:              cloneFloat64Ptr(m.Score),
		})
	}

	return AnswerDetailResponse{
		Observation:           buildObservationRow(detail),
		AnswerText:            answerText,
		AnswerMarkdown:        answerMarkdown,
		Sources:               sources,
		Mentions:              mentions,
		RequestedLocationCode: detail.RunLocationCode,
		RequestedLanguageCode: detail.RunLanguageCode,
		Truncated:             truncated,
		Meta:                  buildStoredEvaluatorMeta(run.EvaluatorMode, run.EvaluatorDegraded),
	}, nil
}

// GetSources aggregates normalized cited URLs or domains strictly over answered observations,
// classifies ownership via OwnedDomain, and caps supporting observation IDs at MaxSourceSupportingObs.
func (s *ResultsService) GetSources(ctx context.Context, projectID uuid.UUID, in SourcesQueryInput) (SourcesResponse, error) {
	if err := s.requireCoreDeps(); err != nil {
		return SourcesResponse{}, err
	}
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return SourcesResponse{}, err
	}

	groupBy, err := validateSourceGroupBy(in.GroupBy)
	if err != nil {
		return SourcesResponse{}, err
	}
	ownership, err := validateSourceOwnership(in.Ownership)
	if err != nil {
		return SourcesResponse{}, err
	}

	parsed, err := s.validateScopeParams(ctx, projectID, scopeParamsInput{
		RunID:          in.RunID,
		Topic:          in.Topic,
		Engines:        in.Engines,
		PromptID:       in.PromptID,
		IncludeHistory: in.IncludeHistory,
		CompetitorGap:  in.CompetitorGap,
		Branded:        in.Branded,
		Cursor:         in.Cursor,
		Limit:          in.Limit,
		MaxLimit:       in.MaxLimit,
	})
	if err != nil {
		return SourcesResponse{}, err
	}

	scope, err := s.resolveRunScope(ctx, projectID, parsed.runID, parsed.includeHistory)
	if err != nil {
		return SourcesResponse{}, err
	}
	if scope.empty {
		return SourcesResponse{
			RunID:      nil,
			Rows:       []AggregatedSourceRow{},
			TotalCount: 0,
			NextCursor: nil,
			Coverage:   CoverageView{},
			GroupBy:    groupBy,
			Ownership:  ownership,
			Truncated:  false,
		}, nil
	}

	scopeDetails, _, err := s.repo.QueryResults(ctx, ResultsQueryFilter{
		ProjectID:      projectID,
		RunID:          scope.runID,
		RunIDs:         scope.runIDs,
		Topic:          parsed.topic,
		Engines:        parsed.engines,
		PromptID:       parsed.promptID,
		IncludeHistory: parsed.includeHistory,
		CompetitorGap:  false,
		Branded:        parsed.branded,
	})
	if err != nil {
		return SourcesResponse{}, err
	}

	coverage := ComputeCoverage(scopeDetails)

	answeredDetails := make([]ObservationWithDetails, 0, len(scopeDetails))
	answeredIDs := make([]uuid.UUID, 0, len(scopeDetails))
	for _, d := range scopeDetails {
		if classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus) != OutcomeStatusAnswered {
			continue
		}
		answeredDetails = append(answeredDetails, d)
		answeredIDs = append(answeredIDs, d.Observation.ID)
	}

	if len(answeredDetails) == 0 {
		return SourcesResponse{
			RunID:      scope.runID,
			Rows:       []AggregatedSourceRow{},
			TotalCount: 0,
			NextCursor: nil,
			Coverage:   coverage,
			GroupBy:    groupBy,
			Ownership:  ownership,
			Truncated:  false,
		}, nil
	}

	matchesByObs, err := s.repo.ListObservationMatches(ctx, answeredIDs)
	if err != nil {
		return SourcesResponse{}, err
	}
	sourcesByObs, err := s.repo.ListObservationSources(ctx, answeredIDs)
	if err != nil {
		return SourcesResponse{}, err
	}
	hydrateDetails(answeredDetails, sourcesByObs, matchesByObs)

	if parsed.competitorGap {
		gapOnly := make([]ObservationWithDetails, 0, len(answeredDetails))
		for _, d := range answeredDetails {
			if isCompetitorGap(d) {
				gapOnly = append(gapOnly, d)
			}
		}
		answeredDetails = gapOnly
	}

	fallbackSpecs, err := s.loadFallbackBrandSpecs(ctx, project)
	if err != nil {
		return SourcesResponse{}, err
	}

	allRows := aggregateSources(answeredDetails, fallbackSpecs, groupBy, ownership)
	totalCount := len(allRows)

	var pageRows []AggregatedSourceRow
	if parsed.offset >= totalCount {
		pageRows = []AggregatedSourceRow{}
	} else {
		end := min(parsed.offset+parsed.limit, totalCount)
		pageRows = allRows[parsed.offset:end]
	}

	nextCursor, truncated := buildNextCursor(parsed.offset, len(pageRows), totalCount)
	return SourcesResponse{
		RunID:      scope.runID,
		Rows:       pageRows,
		TotalCount: totalCount,
		NextCursor: nextCursor,
		Coverage:   coverage,
		GroupBy:    groupBy,
		Ownership:  ownership,
		Truncated:  truncated,
	}, nil
}

// GetTrend computes the 90%-coverage-gated 6-tuple Matched-Cells trend over 7, 28, or 90 days.
func (s *ResultsService) GetTrend(ctx context.Context, projectID uuid.UUID, days int, branded string) (TrendResult, error) {
	if err := s.requireCoreDeps(); err != nil {
		return TrendResult{}, err
	}
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return TrendResult{}, err
	}

	if days == 0 {
		days = defaultTrendDays
	}
	if days != 7 && days != 28 && days != 90 {
		return TrendResult{}, fmt.Errorf("%w: days must be one of 7, 28, or 90", domain.ErrValidation)
	}
	normBranded, err := validateBrandedParam(branded)
	if err != nil {
		return TrendResult{}, err
	}

	now := s.nowUTC()
	since := now.Add(-time.Duration(2*days) * 24 * time.Hour)
	runs, rows, err := s.repo.ListTrendObservations(ctx, projectID, since, MaxTrendRuns, normBranded)
	if err != nil {
		return TrendResult{}, err
	}

	res := ComputeTrend(now, days, normBranded, runs, rows)
	if res.Meta.ProviderVersion == "" && s.activeEvaluatorMode() == config.ModeLocal {
		res.Meta.ProviderVersion = localEvaluatorProviderVersion
	}
	return res, nil
}

type reEvalUpdate struct {
	obs             Observation
	sources         []Source
	matches         []Match
	semanticChanged bool
	rawMeta         json.RawMessage
}

// ReEvaluateRun replays all answered observations in runID offline through the active
// ai_visibility.evaluator (and optional content.semantic_processor) with zero DataForSEO calls,
// using explicitBrandSpecs when provided or the run's stored point-in-time brand snapshot otherwise.
func (s *ResultsService) ReEvaluateRun(
	ctx context.Context,
	projectID, runID uuid.UUID,
	explicitBrandSpecs []domain.AIVisibilityBrandSpec,
) (ReEvaluateResponse, error) {
	if err := s.requireCoreDeps(); err != nil {
		return ReEvaluateResponse{}, err
	}
	if runID == uuid.Nil {
		return ReEvaluateResponse{}, fmt.Errorf("%w: run_id is required", domain.ErrValidation)
	}
	if s.registry == nil {
		return ReEvaluateResponse{}, ErrEvaluatorUnavailable("provider registry is not configured")
	}

	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return ReEvaluateResponse{}, err
	}
	if err := s.reconcileActiveRun(ctx, projectID); err != nil {
		return ReEvaluateResponse{}, err
	}

	run, err := s.repo.GetRun(ctx, projectID, runID)
	if err != nil {
		return ReEvaluateResponse{}, err
	}
	if run.Status == RunStatusQueued || run.Status == RunStatusRunning {
		return ReEvaluateResponse{}, NewRunInProgressError(run.ID, "cannot re-evaluate an AI visibility run while it is still in progress")
	}

	var validatedExplicit []domain.AIVisibilityBrandSpec
	if len(explicitBrandSpecs) > 0 {
		validatedExplicit, err = validateExplicitBrandSpecs(explicitBrandSpecs)
		if err != nil {
			return ReEvaluateResponse{}, err
		}
	}

	details, _, err := s.repo.QueryResults(ctx, ResultsQueryFilter{
		ProjectID: projectID,
		RunID:     &runID,
		Branded:   "all",
	})
	if err != nil {
		return ReEvaluateResponse{}, err
	}

	obsIDs := collectObservationIDs(details)
	sourcesByObs, err := s.repo.ListObservationSources(ctx, obsIDs)
	if err != nil {
		return ReEvaluateResponse{}, err
	}
	existingMatchesByObs, err := s.repo.ListObservationMatches(ctx, obsIDs)
	if err != nil {
		return ReEvaluateResponse{}, err
	}

	fallbackSpecs, err := s.loadFallbackBrandSpecs(ctx, project)
	if err != nil {
		return ReEvaluateResponse{}, err
	}
	aliasesByDomain := make(map[string][]string, len(fallbackSpecs))
	for _, spec := range fallbackSpecs {
		if spec.Domain != "" && len(spec.Aliases) > 0 {
			aliasesByDomain[spec.Domain] = slices.Clone(spec.Aliases)
		}
	}

	runBrandSpecs := validatedExplicit
	if len(runBrandSpecs) == 0 {
		runBrandSpecs = reconstructRunBrandSnapshot(details, existingMatchesByObs, aliasesByDomain)
		if len(runBrandSpecs) == 0 {
			runBrandSpecs = fallbackSpecs
		}
	}

	projectDomain := resolveEvalProjectDomain(runBrandSpecs, project.Domain)
	locale := formatRunLocale(run.LanguageCode, run.CountryCode)

	// Evaluate every answered observation before writing to the DB so fail_closed errors abort cleanly.
	updates := make([]reEvalUpdate, 0, len(details))
	evalMode := s.activeEvaluatorMode()
	evalDegraded := false
	providerVersion := ""
	var totalLatencyMS int64

	for _, d := range details {
		if classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus) != OutcomeStatusAnswered {
			continue
		}
		obsSpecs := runBrandSpecs
		if len(validatedExplicit) == 0 {
			if perObs := reconstructBrandSpecsFromMatches(existingMatchesByObs[d.Observation.ID], aliasesByDomain); len(perObs) > 0 {
				obsSpecs = perObs
			}
		}

		sources := sourcesByObs[d.Observation.ID]
		outcome, evalErr := EvaluateObservation(
			ctx,
			s.registry,
			projectDomain,
			locale,
			d.Observation,
			d.PromptTopic,
			sources,
			obsSpecs,
		)
		if evalErr != nil {
			return ReEvaluateResponse{}, evalErr
		}

		if outcome.EvaluatorMode != "" {
			evalMode = outcome.EvaluatorMode
		}
		if outcome.Meta.Degraded || outcome.SemanticDegraded {
			evalDegraded = true
		}
		if outcome.Meta.ProviderVersion != "" {
			providerVersion = outcome.Meta.ProviderVersion
		}
		totalLatencyMS += outcome.Meta.LatencyMS

		upd := reEvalUpdate{
			obs:     d.Observation,
			sources: sources,
			matches: outcome.Matches,
		}
		if len(outcome.SemanticKeywords) > 0 {
			upd.semanticChanged = true
			upd.rawMeta = mergeSemanticMetadata(d.Observation.RawMetadataJSON, outcome.SemanticKeywords)
		}
		updates = append(updates, upd)
	}

	updatedMatchesByObs := make(map[uuid.UUID][]Match, len(updates))
	for _, upd := range updates {
		if upd.semanticChanged {
			collectedAt := s.nowUTC()
			if upd.obs.CollectedAt != nil {
				collectedAt = upd.obs.CollectedAt.UTC()
			}
			outcomeStatus := OutcomeStatusAnswered
			if upd.obs.OutcomeStatus != nil {
				outcomeStatus = *upd.obs.OutcomeStatus
			}
			if err := s.repo.PersistObservationEvidence(ctx, ObservationEvidenceInput{
				ProjectID:         projectID,
				ObservationID:     upd.obs.ID,
				CollectionStatus:  upd.obs.CollectionStatus,
				OutcomeStatus:     outcomeStatus,
				ExternalTaskID:    upd.obs.ExternalTaskID,
				ModelName:         upd.obs.ModelName,
				RawAnswerMarkdown: upd.obs.RawAnswerMarkdown,
				CleanedAnswerText: upd.obs.CleanedAnswerText,
				RawMetadataJSON:   upd.rawMeta,
				ErrorCode:         upd.obs.ErrorCode,
				ErrorMessage:      upd.obs.ErrorMessage,
				CollectedAt:       collectedAt,
				Sources:           upd.sources,
				Matches:           upd.matches,
			}); err != nil {
				return ReEvaluateResponse{}, err
			}
		} else {
			if err := s.repo.ReplaceObservationMatches(ctx, projectID, upd.obs.ID, upd.matches); err != nil {
				return ReEvaluateResponse{}, err
			}
		}
		updatedMatchesByObs[upd.obs.ID] = upd.matches
	}

	updatedRun, err := s.repo.RecomputeRunCounts(ctx, runID, evalMode, evalDegraded, false, s.nowUTC())
	if err != nil {
		return ReEvaluateResponse{}, err
	}

	hydrateDetails(details, sourcesByObs, updatedMatchesByObs)
	summaries := SummarizeBrands(details)

	if providerVersion == "" && evalMode == config.ModeLocal {
		providerVersion = localEvaluatorProviderVersion
	}

	return ReEvaluateResponse{
		Run:                   RunToView(updatedRun, pollAfterPtr(updatedRun.Status)),
		EvaluatedObservations: len(updates),
		Summaries:             summaries,
		Meta: EvaluatorMeta{
			EvaluatorMode:   evalMode,
			ProviderVersion: providerVersion,
			LatencyMS:       totalLatencyMS,
			Degraded:        evalDegraded,
		},
	}, nil
}

// CreateExport writes a single-run JSON or 9-column formula-safe CSV export file (mode 0600)
// and metadata sidecar under <ExportDir>/<projectID>/ (mode 0700) with a 1h download TTL.
func (s *ResultsService) CreateExport(ctx context.Context, projectID uuid.UUID, in ExportInput) (ExportMetadata, error) {
	if err := s.requireCoreDeps(); err != nil {
		return ExportMetadata{}, err
	}
	if projectID == uuid.Nil {
		return ExportMetadata{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if s.exportDir == "" {
		return ExportMetadata{}, fmt.Errorf("%w: export directory is not configured", domain.ErrValidation)
	}
	if in.IncludeHistory {
		return ExportMetadata{}, ErrExportScope("")
	}

	format, err := validateExportFormat(in.Format)
	if err != nil {
		return ExportMetadata{}, err
	}

	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return ExportMetadata{}, err
	}

	parsed, err := s.validateScopeParams(ctx, projectID, scopeParamsInput{
		RunID:          in.RunID,
		Topic:          in.Topic,
		Engines:        in.Engines,
		PromptID:       in.PromptID,
		IncludeHistory: false,
		CompetitorGap:  in.CompetitorGap,
		Branded:        in.Branded,
		Limit:          DefaultResultsLimit,
	})
	if err != nil {
		return ExportMetadata{}, err
	}

	var run Run
	if parsed.runID != nil {
		run, err = s.repo.GetRun(ctx, projectID, *parsed.runID)
		if err != nil {
			return ExportMetadata{}, err
		}
	} else {
		latest, lErr := s.repo.GetLatestScheduledRun(ctx, projectID)
		if lErr != nil {
			return ExportMetadata{}, lErr
		}
		if latest == nil {
			return ExportMetadata{}, ErrNoResults("no baseline or scheduled run exists to export")
		}
		run = *latest
	}

	scopeFilter := ResultsQueryFilter{
		ProjectID:     projectID,
		RunID:         &run.ID,
		Topic:         parsed.topic,
		Engines:       parsed.engines,
		PromptID:      parsed.promptID,
		CompetitorGap: false,
		Branded:       parsed.branded,
	}
	scopeDetails, _, err := s.repo.QueryResults(ctx, scopeFilter)
	if err != nil {
		return ExportMetadata{}, err
	}
	coverage := ComputeCoverage(scopeDetails)

	exportDetails := scopeDetails
	if parsed.competitorGap {
		gapFilter := scopeFilter
		gapFilter.CompetitorGap = true
		exportDetails, _, err = s.repo.QueryResults(ctx, gapFilter)
		if err != nil {
			return ExportMetadata{}, err
		}
	}

	obsIDs := collectObservationIDs(exportDetails)
	sourcesByObs, err := s.repo.ListObservationSources(ctx, obsIDs)
	if err != nil {
		return ExportMetadata{}, err
	}
	matchesByObs, err := s.repo.ListObservationMatches(ctx, obsIDs)
	if err != nil {
		return ExportMetadata{}, err
	}
	hydrateDetails(exportDetails, sourcesByObs, matchesByObs)

	fallbackSpecs, err := s.loadFallbackBrandSpecs(ctx, project)
	if err != nil {
		return ExportMetadata{}, err
	}

	now := s.nowUTC()
	exportID := uuid.New()
	expiresAt := now.Add(ExportTTL)

	var payload []byte
	if format == "json" {
		payload, err = buildExportJSON(now, projectID, run, coverage, exportDetails, fallbackSpecs)
	} else {
		payload, err = buildExportCSV(exportDetails)
	}
	if err != nil {
		return ExportMetadata{}, err
	}

	projDir, err := s.ensureProjectExportDir(projectID)
	if err != nil {
		return ExportMetadata{}, err
	}
	s.sweepProjectExportDir(projDir, now)

	payloadPath := filepath.Join(projDir, exportID.String()+"."+format)
	sidecarPath := filepath.Join(projDir, exportID.String()+".meta.json")

	if err := writeFileAtomic0600(projDir, payloadPath, payload); err != nil {
		return ExportMetadata{}, err
	}
	sidecarBytes, err := json.Marshal(exportSidecar{
		ExportID:  exportID,
		ProjectID: projectID,
		RunID:     run.ID,
		Format:    format,
		RowCount:  len(exportDetails),
		CreatedAt: now,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		_ = os.Remove(payloadPath)
		return ExportMetadata{}, fmt.Errorf("marshal export metadata: %w", err)
	}
	if err := writeFileAtomic0600(projDir, sidecarPath, sidecarBytes); err != nil {
		_ = os.Remove(payloadPath)
		return ExportMetadata{}, err
	}

	return ExportMetadata{
		ExportID:    exportID,
		ProjectID:   projectID,
		RunID:       run.ID,
		DownloadURL: fmt.Sprintf("/api/v1/projects/%s/ai-visibility/exports/%s", projectID, exportID),
		ExpiresAt:   expiresAt,
		Format:      format,
		RowCount:    len(exportDetails),
		FilePath:    payloadPath,
	}, nil
}

// OpenExport validates project ownership and TTL semantics (<= 1h stream, 1h..24h CodeExportExpired,
// > 24h swept as domain.ErrNotFound) and opens the local export file for streaming.
func (s *ResultsService) OpenExport(ctx context.Context, projectID, exportID uuid.UUID) (ExportFile, error) {
	if err := s.requireCoreDeps(); err != nil {
		return ExportFile{}, err
	}
	if projectID == uuid.Nil {
		return ExportFile{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if exportID == uuid.Nil {
		return ExportFile{}, fmt.Errorf("%w: export_id is required", domain.ErrValidation)
	}
	if s.exportDir == "" {
		return ExportFile{}, fmt.Errorf("%w: export directory is not configured", domain.ErrValidation)
	}
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return ExportFile{}, err
	}

	projDir, err := s.projectExportDirPath(projectID)
	if err != nil {
		return ExportFile{}, err
	}

	now := s.nowUTC()
	s.sweepProjectExportDir(projDir, now)

	sidecarPath := filepath.Join(projDir, exportID.String()+".meta.json")
	rawSidecar, err := os.ReadFile(sidecarPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ExportFile{}, fmt.Errorf("%w: export %s not found", domain.ErrNotFound, exportID)
		}
		return ExportFile{}, fmt.Errorf("read export metadata: %w", err)
	}

	var sc exportSidecar
	if err := json.Unmarshal(rawSidecar, &sc); err != nil {
		return ExportFile{}, fmt.Errorf("%w: export %s not found", domain.ErrNotFound, exportID)
	}
	if sc.ProjectID != projectID || sc.ExportID != exportID {
		return ExportFile{}, fmt.Errorf("%w: export %s not found", domain.ErrNotFound, exportID)
	}
	if sc.Format != "json" && sc.Format != "csv" {
		return ExportFile{}, fmt.Errorf("%w: export %s not found", domain.ErrNotFound, exportID)
	}

	payloadPath := filepath.Join(projDir, exportID.String()+"."+sc.Format)

	// Decision D6: > 24h swept as 404 Not Found; 1h < age <= 24h deletes payload and returns 410 EXPORT_EXPIRED.
	if now.Sub(sc.CreatedAt.UTC()) > ExportSweepAge {
		_ = os.Remove(payloadPath)
		_ = os.Remove(sidecarPath)
		return ExportFile{}, fmt.Errorf("%w: export %s not found", domain.ErrNotFound, exportID)
	}
	if now.After(sc.ExpiresAt.UTC()) {
		_ = os.Remove(payloadPath)
		return ExportFile{}, ErrExportExpired("")
	}

	f, err := os.Open(payloadPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ExportFile{}, fmt.Errorf("%w: export %s not found", domain.ErrNotFound, exportID)
		}
		return ExportFile{}, fmt.Errorf("open export file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return ExportFile{}, fmt.Errorf("stat export file: %w", err)
	}

	contentType := "application/json; charset=utf-8"
	if sc.Format == "csv" {
		contentType = "text/csv; charset=utf-8"
	}

	return ExportFile{
		ExportID:    sc.ExportID,
		ProjectID:   sc.ProjectID,
		RunID:       sc.RunID,
		Format:      sc.Format,
		ContentType: contentType,
		FileName:    fmt.Sprintf("ai-visibility-%s.%s", sc.ExportID.String(), sc.Format),
		FilePath:    payloadPath,
		SizeBytes:   info.Size(),
		CreatedAt:   sc.CreatedAt.UTC(),
		ExpiresAt:   sc.ExpiresAt.UTC(),
		Reader:      f,
	}, nil
}

// --- Scope Validation & Run Resolution Helpers ---

type scopeParamsInput struct {
	RunID          *uuid.UUID
	Topic          string
	Engines        []Engine
	PromptID       *uuid.UUID
	IncludeHistory bool
	CompetitorGap  bool
	Branded        string
	Cursor         string
	Limit          int
	MaxLimit       int
}

type validatedScopeParams struct {
	runID          *uuid.UUID
	topic          string
	engines        []Engine
	promptID       *uuid.UUID
	includeHistory bool
	competitorGap  bool
	branded        string
	offset         int
	limit          int
}

func (s *ResultsService) validateScopeParams(ctx context.Context, projectID uuid.UUID, in scopeParamsInput) (validatedScopeParams, error) {
	if in.IncludeHistory && (in.PromptID == nil || *in.PromptID == uuid.Nil) {
		return validatedScopeParams{}, ErrPromptRequired("")
	}
	if in.IncludeHistory && in.RunID != nil {
		return validatedScopeParams{}, fmt.Errorf("%w: run_id cannot be combined with include_history", domain.ErrValidation)
	}

	var runID *uuid.UUID
	if in.RunID != nil {
		if *in.RunID == uuid.Nil {
			return validatedScopeParams{}, fmt.Errorf("%w: run_id must be a valid UUID", domain.ErrValidation)
		}
		id := *in.RunID
		runID = &id
	}

	var promptID *uuid.UUID
	if in.PromptID != nil {
		if *in.PromptID == uuid.Nil {
			return validatedScopeParams{}, fmt.Errorf("%w: prompt_id must be a valid UUID", domain.ErrValidation)
		}
		// Verify prompt belongs to projectID to enforce strict cross-project 404 isolation.
		if _, err := s.repo.GetPrompt(ctx, projectID, *in.PromptID); err != nil {
			return validatedScopeParams{}, err
		}
		id := *in.PromptID
		promptID = &id
	}

	topic := strings.TrimSpace(domain.SanitizeNUL(in.Topic))
	if utf8.RuneCountInString(topic) > MaxTopicLength {
		return validatedScopeParams{}, fmt.Errorf("%w: topic must not exceed %d characters", domain.ErrValidation, MaxTopicLength)
	}

	var engines []Engine
	if len(in.Engines) > 0 {
		validated, err := validateAndDedupeEngines(in.Engines)
		if err != nil {
			return validatedScopeParams{}, err
		}
		engines = validated
	}

	branded, err := validateBrandedParam(in.Branded)
	if err != nil {
		return validatedScopeParams{}, err
	}

	offset, err := parseOffsetCursor(in.Cursor)
	if err != nil {
		return validatedScopeParams{}, err
	}

	maxLimit := MaxResultsLimit
	if in.MaxLimit > 0 && in.MaxLimit < maxLimit {
		maxLimit = in.MaxLimit
	}
	limit := in.Limit
	if limit == 0 {
		limit = min(DefaultResultsLimit, maxLimit)
	}
	if limit < 0 || limit > maxLimit {
		return validatedScopeParams{}, fmt.Errorf("%w: limit must be between 1 and %d", domain.ErrValidation, maxLimit)
	}

	return validatedScopeParams{
		runID:          runID,
		topic:          topic,
		engines:        engines,
		promptID:       promptID,
		includeHistory: in.IncludeHistory,
		competitorGap:  in.CompetitorGap,
		branded:        branded,
		offset:         offset,
		limit:          limit,
	}, nil
}

type resolvedRunScope struct {
	empty             bool
	runID             *uuid.UUID
	run               *Run
	runIDs            []uuid.UUID
	evaluatorMode     string
	evaluatorDegraded bool
}

func (s *ResultsService) resolveRunScope(ctx context.Context, projectID uuid.UUID, explicitRunID *uuid.UUID, includeHistory bool) (resolvedRunScope, error) {
	if explicitRunID != nil {
		run, err := s.repo.GetRun(ctx, projectID, *explicitRunID)
		if err != nil {
			return resolvedRunScope{}, err
		}
		id := run.ID
		return resolvedRunScope{
			runID:             &id,
			run:               &run,
			evaluatorMode:     run.EvaluatorMode,
			evaluatorDegraded: run.EvaluatorDegraded,
		}, nil
	}

	if includeHistory {
		runs, err := s.repo.ListRuns(ctx, projectID, MaxHistoryRuns)
		if err != nil {
			return resolvedRunScope{}, err
		}
		if len(runs) == 0 {
			return resolvedRunScope{empty: true}, nil
		}
		ids := make([]uuid.UUID, 0, len(runs))
		evalMode := s.activeEvaluatorMode()
		degraded := false
		for i, r := range runs {
			ids = append(ids, r.ID)
			if i == 0 && r.EvaluatorMode != "" {
				evalMode = r.EvaluatorMode
			}
			if r.EvaluatorDegraded {
				degraded = true
			}
		}
		return resolvedRunScope{
			runIDs:            ids,
			evaluatorMode:     evalMode,
			evaluatorDegraded: degraded,
		}, nil
	}

	latest, err := s.repo.GetLatestScheduledRun(ctx, projectID)
	if err != nil {
		return resolvedRunScope{}, err
	}
	if latest == nil {
		return resolvedRunScope{empty: true}, nil
	}
	id := latest.ID
	return resolvedRunScope{
		runID:             &id,
		run:               latest,
		evaluatorMode:     latest.EvaluatorMode,
		evaluatorDegraded: latest.EvaluatorDegraded,
	}, nil
}

func validateBrandedParam(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if s == "" {
		return "neutral", nil
	}
	switch s {
	case "neutral", "branded", "all":
		return s, nil
	default:
		return "", fmt.Errorf("%w: branded must be one of neutral, branded, or all", domain.ErrValidation)
	}
}

func validateSourceGroupBy(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if s == "" {
		return "url", nil
	}
	switch s {
	case "url", "domain":
		return s, nil
	default:
		return "", fmt.Errorf("%w: group_by must be either url or domain", domain.ErrValidation)
	}
}

func validateSourceOwnership(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if s == "" {
		return "all", nil
	}
	switch s {
	case "all", "own", "competitor", "other":
		return s, nil
	default:
		return "", fmt.Errorf("%w: ownership must be one of all, own, competitor, or other", domain.ErrValidation)
	}
}

func validateExportFormat(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if s == "" {
		return "json", nil
	}
	switch s {
	case "json", "csv":
		return s, nil
	default:
		return "", fmt.Errorf("%w: format must be either json or csv", domain.ErrValidation)
	}
}

func parseOffsetCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	if !offsetCursorRe.MatchString(cursor) {
		return 0, fmt.Errorf("%w: cursor must be a non-negative integer offset", domain.ErrValidation)
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: cursor offset out of range", domain.ErrValidation)
	}
	return n, nil
}

func buildNextCursor(offset, returnedCount, totalCount int) (*string, bool) {
	if offset+returnedCount < totalCount {
		next := strconv.Itoa(offset + returnedCount)
		return &next, true
	}
	return nil, false
}

// --- Projection, Aggregation & Brand Snapshot Helpers ---

func buildStoredEvaluatorMeta(mode string, degraded bool) EvaluatorMeta {
	m := strings.TrimSpace(mode)
	if m == "" {
		m = config.ModeLocal
	}
	ver := ""
	if m == config.ModeLocal {
		ver = localEvaluatorProviderVersion
	}
	return EvaluatorMeta{
		EvaluatorMode:   m,
		ProviderVersion: ver,
		LatencyMS:       0,
		Degraded:        degraded,
	}
}

func collectObservationIDs(details []ObservationWithDetails) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(details))
	for _, d := range details {
		ids = append(ids, d.Observation.ID)
	}
	return ids
}

func collectAnsweredAndPageIDs(scopeDetails, pageDetails []ObservationWithDetails) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(scopeDetails))
	ids := make([]uuid.UUID, 0, len(scopeDetails))
	for _, d := range scopeDetails {
		if classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus) != OutcomeStatusAnswered {
			continue
		}
		if _, dup := seen[d.Observation.ID]; !dup {
			seen[d.Observation.ID] = struct{}{}
			ids = append(ids, d.Observation.ID)
		}
	}
	for _, d := range pageDetails {
		if _, dup := seen[d.Observation.ID]; !dup {
			seen[d.Observation.ID] = struct{}{}
			ids = append(ids, d.Observation.ID)
		}
	}
	return ids
}

func hydrateDetails(details []ObservationWithDetails, sourcesByObs map[uuid.UUID][]Source, matchesByObs map[uuid.UUID][]Match) {
	for i := range details {
		obsID := details[i].Observation.ID
		if sourcesByObs != nil {
			if srcs := sourcesByObs[obsID]; srcs != nil {
				details[i].Sources = srcs
			} else {
				details[i].Sources = []Source{}
			}
		}
		if matchesByObs != nil {
			if ms := matchesByObs[obsID]; ms != nil {
				details[i].Matches = ms
			} else {
				details[i].Matches = []Match{}
			}
		}
	}
}

func isCompetitorGap(d ObservationWithDetails) bool {
	if classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus) != OutcomeStatusAnswered {
		return false
	}
	hasCompetitorHit := false
	for _, m := range d.Matches {
		if m.IsTargetBrand {
			if m.Mentioned || m.Cited {
				return false
			}
		} else if m.Mentioned || m.Cited {
			hasCompetitorHit = true
		}
	}
	return hasCompetitorHit
}

func buildObservationRow(d ObservationWithDetails) ObservationRow {
	matches := make([]BrandMatchView, 0, len(d.Matches))
	targetMentioned := false
	targetCited := false
	competitorMentions := 0

	for _, m := range d.Matches {
		if m.IsTargetBrand {
			if m.Mentioned {
				targetMentioned = true
			}
			if m.Cited {
				targetCited = true
			}
		} else if m.Mentioned {
			competitorMentions++
		}
		spans := slices.Clone(m.HighlightSpans)
		if spans == nil {
			spans = []domain.AIVisibilityTextSpan{}
		}
		matches = append(matches, BrandMatchView{
			BrandName:          m.BrandName,
			BrandDomain:        m.BrandDomain,
			IsTargetBrand:      m.IsTargetBrand,
			Mentioned:          m.Mentioned,
			Cited:              m.Cited,
			MatchSource:        m.MatchSource,
			FirstMentionOffset: cloneIntPtr(m.FirstMentionOffset),
			Spans:              spans,
			Sentiment:          cloneStrPtr(m.Sentiment),
			Score:              cloneFloat64Ptr(m.Score),
		})
	}

	return ObservationRow{
		ID:                 d.Observation.ID,
		RunID:              d.Observation.RunID,
		PromptID:           d.Observation.PromptID,
		PromptText:         d.PromptText,
		Topic:              d.PromptTopic,
		PromptArchivedAt:   d.PromptArchivedAt,
		Engine:             d.Observation.Engine,
		Branded:            d.Observation.Branded,
		CollectionStatus:   d.Observation.CollectionStatus,
		OutcomeStatus:      cloneStrPtr(d.Observation.OutcomeStatus),
		Status:             classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus),
		ModelName:          cloneStrPtr(d.Observation.ModelName),
		ErrorCode:          cloneStrPtr(d.Observation.ErrorCode),
		ErrorMessage:       cloneStrPtr(d.Observation.ErrorMessage),
		RunTrigger:         d.RunTrigger,
		RunStatus:          d.RunStatus,
		RunCreatedAt:       d.RunCreatedAt,
		CollectedAt:        d.Observation.CollectedAt,
		CreatedAt:          d.Observation.CreatedAt,
		TargetMentioned:    targetMentioned,
		TargetCited:        targetCited,
		CompetitorMentions: competitorMentions,
		SourceCount:        len(d.Sources),
		Matches:            matches,
	}
}

func (s *ResultsService) loadFallbackBrandSpecs(ctx context.Context, project ProjectMeta) ([]domain.AIVisibilityBrandSpec, error) {
	tracker, err := s.repo.GetTrackerByProject(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	competitors, err := s.projects.ListCompetitors(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	return ResolveBrandSpecs(project, tracker, competitors), nil
}

func resolveObservationBrandDomains(matches []Match, fallbackSpecs []domain.AIVisibilityBrandSpec) (targetDomains, competitorDomains []string) {
	if len(matches) > 0 {
		for _, m := range matches {
			dom := normalizeBareHost(m.BrandDomain)
			if dom == "" {
				continue
			}
			if m.IsTargetBrand {
				targetDomains = appendUniqueString(targetDomains, dom)
			} else {
				competitorDomains = appendUniqueString(competitorDomains, dom)
			}
		}
		if len(targetDomains) > 0 || len(competitorDomains) > 0 {
			return targetDomains, competitorDomains
		}
	}
	for _, spec := range fallbackSpecs {
		dom := normalizeBareHost(spec.Domain)
		if dom == "" {
			continue
		}
		if spec.IsTarget {
			targetDomains = appendUniqueString(targetDomains, dom)
		} else {
			competitorDomains = appendUniqueString(competitorDomains, dom)
		}
	}
	return targetDomains, competitorDomains
}

func classifySourceOwnership(citationDomain string, targetDomains, competitorDomains []string) string {
	for _, td := range targetDomains {
		if OwnedDomain(citationDomain, td) {
			return "own"
		}
	}
	for _, cd := range competitorDomains {
		if OwnedDomain(citationDomain, cd) {
			return "competitor"
		}
	}
	return "other"
}

func ownershipPrecedence(o string) int {
	switch o {
	case "own":
		return 3
	case "competitor":
		return 2
	default:
		return 1
	}
}

func buildSourceViews(sources []Source, targetDomains, competitorDomains []string) []SourceView {
	out := make([]SourceView, 0, len(sources))
	for _, s := range sources {
		out = append(out, SourceView{
			ID:           s.ID,
			URL:          s.URL,
			Domain:       s.Domain,
			Title:        cloneStrPtr(s.Title),
			Rank:         s.Rank,
			SourceOrigin: s.SourceOrigin,
			Ownership:    classifySourceOwnership(s.Domain, targetDomains, competitorDomains),
		})
	}
	return out
}

type sourceAgg struct {
	url          *string
	domain       string
	title        *string
	ownership    string
	citations    int
	rankSum      int
	obsSeen      map[uuid.UUID]struct{}
	promptSeen   map[uuid.UUID]struct{}
	urlSeen      map[string]struct{}
	engineObsMap map[Engine]map[uuid.UUID]struct{}
	supporting   []uuid.UUID
}

func aggregateSources(
	answeredDetails []ObservationWithDetails,
	fallbackSpecs []domain.AIVisibilityBrandSpec,
	groupBy, ownershipFilter string,
) []AggregatedSourceRow {
	groups := make(map[string]*sourceAgg)

	for _, d := range answeredDetails {
		if classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus) != OutcomeStatusAnswered {
			continue
		}
		targetDoms, compDoms := resolveObservationBrandDomains(d.Matches, fallbackSpecs)
		for _, src := range d.Sources {
			bareDom := normalizeBareHost(src.Domain)
			if bareDom == "" {
				bareDom = strings.ToLower(strings.TrimSpace(src.Domain))
			}
			key := src.URL
			var rowURL *string
			if groupBy == "domain" {
				key = bareDom
			} else {
				u := src.URL
				rowURL = &u
			}
			if key == "" {
				continue
			}

			own := classifySourceOwnership(src.Domain, targetDoms, compDoms)
			agg, exists := groups[key]
			if !exists {
				agg = &sourceAgg{
					url:          rowURL,
					domain:       bareDom,
					ownership:    own,
					obsSeen:      make(map[uuid.UUID]struct{}),
					promptSeen:   make(map[uuid.UUID]struct{}),
					urlSeen:      make(map[string]struct{}),
					engineObsMap: make(map[Engine]map[uuid.UUID]struct{}),
					supporting:   make([]uuid.UUID, 0, 4),
				}
				groups[key] = agg
			} else if ownershipPrecedence(own) > ownershipPrecedence(agg.ownership) {
				agg.ownership = own
			}

			if agg.title == nil && src.Title != nil && strings.TrimSpace(*src.Title) != "" {
				t := strings.TrimSpace(*src.Title)
				agg.title = &t
			}

			agg.citations++
			agg.rankSum += src.Rank
			agg.urlSeen[src.URL] = struct{}{}
			agg.promptSeen[d.Observation.PromptID] = struct{}{}

			if _, seenObs := agg.obsSeen[d.Observation.ID]; !seenObs {
				agg.obsSeen[d.Observation.ID] = struct{}{}
				if len(agg.supporting) < MaxSourceSupportingObs {
					agg.supporting = append(agg.supporting, d.Observation.ID)
				}
			}

			engSet, ok := agg.engineObsMap[d.Observation.Engine]
			if !ok {
				engSet = make(map[uuid.UUID]struct{})
				agg.engineObsMap[d.Observation.Engine] = engSet
			}
			engSet[d.Observation.ID] = struct{}{}
		}
	}

	out := make([]AggregatedSourceRow, 0, len(groups))
	for _, agg := range groups {
		if ownershipFilter != "all" && agg.ownership != ownershipFilter {
			continue
		}
		engineCounts := make(map[Engine]int, len(agg.engineObsMap))
		for eng, obsSet := range agg.engineObsMap {
			engineCounts[eng] = len(obsSet)
		}
		var avgRank float64
		if agg.citations > 0 {
			avgRank = round1(float64(agg.rankSum) / float64(agg.citations))
		}
		out = append(out, AggregatedSourceRow{
			URL:                      agg.url,
			Domain:                   agg.domain,
			Title:                    agg.title,
			Ownership:                agg.ownership,
			Citations:                agg.citations,
			AnswerCount:              len(agg.obsSeen),
			PromptCount:              len(agg.promptSeen),
			URLCount:                 len(agg.urlSeen),
			EngineCounts:             engineCounts,
			AvgRank:                  avgRank,
			SupportingObservationIDs: agg.supporting,
		})
	}

	slices.SortFunc(out, func(a, b AggregatedSourceRow) int {
		if c := cmp.Compare(b.AnswerCount, a.AnswerCount); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Citations, a.Citations); c != 0 {
			return c
		}
		if c := cmp.Compare(b.PromptCount, a.PromptCount); c != 0 {
			return c
		}
		if c := cmp.Compare(a.AvgRank, b.AvgRank); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Domain, b.Domain); c != 0 {
			return c
		}
		var au, bu string
		if a.URL != nil {
			au = *a.URL
		}
		if b.URL != nil {
			bu = *b.URL
		}
		return cmp.Compare(au, bu)
	})

	return out
}

func validateExplicitBrandSpecs(raw []domain.AIVisibilityBrandSpec) ([]domain.AIVisibilityBrandSpec, error) {
	seenDomains := make(map[string]struct{}, len(raw))
	out := make([]domain.AIVisibilityBrandSpec, 0, len(raw))
	targetCount := 0

	for _, spec := range raw {
		dom := normalizeBareHost(spec.Domain)
		if dom == "" || len(dom) > maxMatchBrandDomainBytes {
			return nil, fmt.Errorf("%w: brand_specs domain %q is invalid", domain.ErrValidation, spec.Domain)
		}
		if _, dup := seenDomains[dom]; dup {
			continue
		}
		seenDomains[dom] = struct{}{}

		name := strings.TrimSpace(domain.SanitizeNUL(spec.Name))
		if spec.IsTarget && isDefaultProjectName(name) {
			name = dom
		}
		if name == "" {
			name = dom
		}
		if utf8.RuneCountInString(name) > maxMatchBrandNameRunes {
			return nil, fmt.Errorf("%w: brand_specs name must not exceed %d characters", domain.ErrValidation, maxMatchBrandNameRunes)
		}

		aliases, err := validateAndDedupeAliases(spec.Aliases)
		if err != nil {
			return nil, err
		}

		if spec.IsTarget {
			targetCount++
			if targetCount > 1 {
				return nil, fmt.Errorf("%w: brand_specs can specify at most one target brand", domain.ErrValidation)
			}
		}

		out = append(out, domain.AIVisibilityBrandSpec{
			Name:     name,
			Domain:   dom,
			Aliases:  aliases,
			IsTarget: spec.IsTarget,
		})
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("%w: brand_specs must contain at least one brand", domain.ErrValidation)
	}
	slices.SortStableFunc(out, func(a, b domain.AIVisibilityBrandSpec) int {
		if a.IsTarget != b.IsTarget {
			if a.IsTarget {
				return -1
			}
			return 1
		}
		return 0
	})
	return out, nil
}

func reconstructRunBrandSnapshot(
	details []ObservationWithDetails,
	existingMatches map[uuid.UUID][]Match,
	aliasesByDomain map[string][]string,
) []domain.AIVisibilityBrandSpec {
	combined := make([]Match, 0)
	for _, d := range details {
		if ms := existingMatches[d.Observation.ID]; len(ms) > 0 {
			combined = append(combined, ms...)
		}
	}
	return reconstructBrandSpecsFromMatches(combined, aliasesByDomain)
}

func reconstructBrandSpecsFromMatches(matches []Match, aliasesByDomain map[string][]string) []domain.AIVisibilityBrandSpec {
	if len(matches) == 0 {
		return nil
	}
	byDomain := make(map[string]domain.AIVisibilityBrandSpec, len(matches))
	for _, m := range matches {
		dom := normalizeBareHost(m.BrandDomain)
		if dom == "" {
			continue
		}
		existing, ok := byDomain[dom]
		if !ok {
			name := strings.TrimSpace(domain.SanitizeNUL(m.BrandName))
			if name == "" {
				name = dom
			}
			byDomain[dom] = domain.AIVisibilityBrandSpec{
				Name:     name,
				Domain:   dom,
				Aliases:  slices.Clone(aliasesByDomain[dom]),
				IsTarget: m.IsTargetBrand,
			}
		} else if m.IsTargetBrand && !existing.IsTarget {
			existing.IsTarget = true
			byDomain[dom] = existing
		}
	}
	if len(byDomain) == 0 {
		return nil
	}
	out := make([]domain.AIVisibilityBrandSpec, 0, len(byDomain))
	for _, spec := range byDomain {
		out = append(out, spec)
	}
	slices.SortFunc(out, func(a, b domain.AIVisibilityBrandSpec) int {
		if a.IsTarget != b.IsTarget {
			if a.IsTarget {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.Domain, b.Domain); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

func resolveEvalProjectDomain(specs []domain.AIVisibilityBrandSpec, projectDomain *string) string {
	for _, sp := range specs {
		if sp.IsTarget && sp.Domain != "" {
			return sp.Domain
		}
	}
	if projectDomain != nil {
		return normalizeBareHost(*projectDomain)
	}
	return ""
}

func clipHighlightSpans(spans []domain.AIVisibilityTextSpan, maxEnd int) []domain.AIVisibilityTextSpan {
	if len(spans) == 0 {
		return []domain.AIVisibilityTextSpan{}
	}
	if maxEnd < 0 {
		return slices.Clone(spans)
	}
	out := make([]domain.AIVisibilityTextSpan, 0, len(spans))
	for _, sp := range spans {
		if sp.Start >= maxEnd {
			continue
		}
		clipped := sp
		if clipped.End > maxEnd {
			clipped.End = maxEnd
		}
		if clipped.End > clipped.Start {
			out = append(out, clipped)
		}
	}
	return out
}

// --- Export Serialization & Local Storage Helpers (Decision D6) ---

func buildExportJSON(
	now time.Time,
	projectID uuid.UUID,
	run Run,
	coverage CoverageView,
	details []ObservationWithDetails,
	fallbackSpecs []domain.AIVisibilityBrandSpec,
) ([]byte, error) {
	answers := make([]ExportAnswer, 0, len(details))
	for _, d := range details {
		targetDoms, compDoms := resolveObservationBrandDomains(d.Matches, fallbackSpecs)
		row := buildObservationRow(d)
		answers = append(answers, ExportAnswer{
			RunID:          d.Observation.RunID,
			ObservationID:  d.Observation.ID,
			PromptID:       d.Observation.PromptID,
			Prompt:         d.PromptText,
			Topic:          d.PromptTopic,
			Engine:         d.Observation.Engine,
			Branded:        d.Observation.Branded,
			Status:         row.Status,
			ModelName:      cloneStrPtr(d.Observation.ModelName),
			CollectedAt:    d.Observation.CollectedAt,
			AnswerText:     cloneStrPtr(d.Observation.CleanedAnswerText),
			AnswerMarkdown: cloneStrPtr(d.Observation.RawAnswerMarkdown),
			BrandMentions:  collectMentionedBrandLabels(d.Matches),
			CitationURLs:   collectCitationURLs(d.Sources),
			Matches:        row.Matches,
			Sources:        buildSourceViews(d.Sources, targetDoms, compDoms),
			ErrorCode:      cloneStrPtr(d.Observation.ErrorCode),
			ErrorMessage:   cloneStrPtr(d.Observation.ErrorMessage),
		})
	}

	doc := ExportJSONDocument{
		ExportedAt: now.UTC().Format(time.RFC3339),
		ProjectID:  projectID.String(),
		Run:        RunToView(run, pollAfterPtr(run.Status)),
		Coverage:   coverage,
		Answers:    answers,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal export JSON: %w", err)
	}
	return raw, nil
}

var exportCSVHeaders = []string{
	"run_id",
	"observation_id",
	"prompt",
	"engine",
	"status",
	"collected_at",
	"brand_mentions",
	"citation_urls",
	"answer",
}

func buildExportCSV(details []ObservationWithDetails) ([]byte, error) {
	var buf bytes.Buffer
	writeQuotedCSVRow(&buf, exportCSVHeaders)

	for _, d := range details {
		collectedAt := ""
		if d.Observation.CollectedAt != nil {
			collectedAt = d.Observation.CollectedAt.UTC().Format(time.RFC3339)
		}
		answerText := ""
		if d.Observation.CleanedAnswerText != nil {
			answerText = *d.Observation.CleanedAnswerText
		}
		brandMentions := strings.Join(collectMentionedBrandLabels(d.Matches), "; ")
		citationURLs := strings.Join(collectCitationURLs(d.Sources), "; ")

		writeQuotedCSVRow(&buf, []string{
			d.Observation.RunID.String(),
			d.Observation.ID.String(),
			NeutralizeCSVCell(d.PromptText),
			string(d.Observation.Engine),
			classifyOutcome(d.Observation.CollectionStatus, d.Observation.OutcomeStatus),
			collectedAt,
			NeutralizeCSVCell(brandMentions),
			NeutralizeCSVCell(citationURLs),
			NeutralizeCSVCell(answerText),
		})
	}
	return buf.Bytes(), nil
}

func writeQuotedCSVRow(buf *bytes.Buffer, fields []string) {
	for i, f := range fields {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteByte('"')
		buf.WriteString(strings.ReplaceAll(f, `"`, `""`))
		buf.WriteByte('"')
	}
	buf.WriteString("\r\n")
}

func collectMentionedBrandLabels(matches []Match) []string {
	out := make([]string, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if !m.Mentioned {
			continue
		}
		label := strings.TrimSpace(domain.SanitizeNUL(m.BrandName))
		if label == "" {
			label = strings.TrimSpace(domain.SanitizeNUL(m.BrandDomain))
		}
		if label == "" {
			continue
		}
		key := strings.ToLower(label)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, label)
	}
	return out
}

func collectCitationURLs(sources []Source) []string {
	out := make([]string, 0, len(sources))
	for _, s := range sources {
		if u := strings.TrimSpace(domain.SanitizeNUL(s.URL)); u != "" {
			out = append(out, u)
		}
	}
	return out
}

func (s *ResultsService) projectExportDirPath(projectID uuid.UUID) (string, error) {
	base := filepath.Clean(s.exportDir)
	if base == "" || base == "." {
		return "", fmt.Errorf("%w: export directory is not configured", domain.ErrValidation)
	}
	projDir := filepath.Join(base, projectID.String())
	rel, err := filepath.Rel(base, projDir)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: invalid export path", domain.ErrValidation)
	}
	return projDir, nil
}

func (s *ResultsService) ensureProjectExportDir(projectID uuid.UUID) (string, error) {
	base := filepath.Clean(s.exportDir)
	projDir, err := s.projectExportDirPath(projectID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		return "", fmt.Errorf("create export directory: %w", err)
	}
	if err := os.Chmod(base, 0o700); err != nil {
		return "", fmt.Errorf("chmod export base directory: %w", err)
	}
	if err := os.Chmod(projDir, 0o700); err != nil {
		return "", fmt.Errorf("chmod export project directory: %w", err)
	}
	return projDir, nil
}

func (s *ResultsService) sweepProjectExportDir(projDir string, now time.Time) {
	entries, err := os.ReadDir(projDir)
	if err != nil {
		return
	}
	sidecarIDs := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		prefix := strings.TrimSuffix(name, ".meta.json")
		sidecarIDs[prefix] = struct{}{}

		metaPath := filepath.Join(projDir, name)
		raw, rErr := os.ReadFile(metaPath)
		if rErr != nil {
			continue
		}
		var sc exportSidecar
		if uErr := json.Unmarshal(raw, &sc); uErr != nil {
			if info, sErr := entry.Info(); sErr == nil && now.Sub(info.ModTime().UTC()) > ExportSweepAge {
				_ = os.Remove(metaPath)
			}
			continue
		}
		if now.Sub(sc.CreatedAt.UTC()) > ExportSweepAge {
			_ = os.Remove(metaPath)
			if sc.Format == "json" || sc.Format == "csv" {
				_ = os.Remove(filepath.Join(projDir, prefix+"."+sc.Format))
			}
		} else if now.After(sc.ExpiresAt.UTC()) {
			// Sweep expired (> 1h) payload files opportunistically while keeping the tiny
			// metadata sidecar until ExportSweepAge (24h) so OpenExport still reports 410 EXPORT_EXPIRED.
			if sc.Format == "json" || sc.Format == "csv" {
				_ = os.Remove(filepath.Join(projDir, prefix+"."+sc.Format))
			}
		}
	}

	// Clean up any orphan payload files lacking a metadata sidecar past ExportSweepAge.
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".meta.json") {
			continue
		}
		ext := filepath.Ext(name)
		if ext != ".json" && ext != ".csv" {
			continue
		}
		prefix := strings.TrimSuffix(name, ext)
		if _, hasSidecar := sidecarIDs[prefix]; hasSidecar {
			continue
		}
		if info, sErr := entry.Info(); sErr == nil && now.Sub(info.ModTime().UTC()) > ExportSweepAge {
			_ = os.Remove(filepath.Join(projDir, name))
		}
	}
}

func writeFileAtomic0600(dir, finalPath string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".export-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp export file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp export file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp export file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp export file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("chmod export file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("rename export file: %w", err)
	}
	cleanup = false
	return nil
}

func appendUniqueString(slice []string, val string) []string {
	if slices.Contains(slice, val) {
		return slice
	}
	return append(slice, val)
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
