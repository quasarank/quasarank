package keywords

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// SuggestionReason identifies the provenance of a zero-cost seed keyword suggestion.
type SuggestionReason string

const (
	// SuggestionCloseToTopThree identifies a Google Search Console striking-distance query ranked 4..6.
	SuggestionCloseToTopThree SuggestionReason = "close_to_top_three"
	// SuggestionCloseToPageOne identifies a Google Search Console striking-distance query ranked 11..20.
	SuggestionCloseToPageOne SuggestionReason = "close_to_page_one"
	// SuggestionFromYourSite identifies a seed derived from project saved topics or ai_research_keywords.
	SuggestionFromYourSite SuggestionReason = "from_your_site"

	// MaxSeedWords is the maximum number of whitespace-separated words allowed in a seed suggestion.
	MaxSeedWords = 3
	// MaxSuggestions is the maximum number of seed suggestions returned by GetSuggested.
	MaxSuggestions = 10

	opKeywordsGenerateSuggested = "keywords.generate_suggested"
)

// SuggestedKeyword is a single normalized <= 3-word seed keyword with its suggestion reason.
type SuggestedKeyword struct {
	Keyword string           `json:"keyword"`
	Reason  SuggestionReason `json:"reason"`
}

// GSCSeedSource supplies zero-cost striking-distance seeds from Google Search Console when connected.
// It is nil when Google Search Console is not wired and degrades cleanly on expected grant/connection errors.
type GSCSeedSource interface {
	ListStrikingDistanceSeeds(ctx context.Context, projectID uuid.UUID) (seeds []SuggestedKeyword, connected bool, err error)
}

// TrackerTopicSource supplies active AI visibility tracker topic names for a project when wired.
type TrackerTopicSource interface {
	ListActiveTrackerTopics(ctx context.Context, projectID uuid.UUID) ([]string, error)
}

// WebsiteResearcher is the narrow consumer-side port satisfied by *projctx.WebsiteService.
type WebsiteResearcher interface {
	Research(ctx context.Context, projectID uuid.UUID, website string, opts projctx.ResearchWebsiteOptions) (projctx.WebsiteResearchResult, error)
}

var _ WebsiteResearcher = (*projctx.WebsiteService)(nil)

// SuggestedKeywordsResponse holds up to 10 zero-cost seed suggestions and UI/MCP generation hints.
type SuggestedKeywordsResponse struct {
	Suggestions            []SuggestedKeyword `json:"suggestions"`
	CanGenerate            bool               `json:"can_generate"`
	SearchConsoleConnected bool               `json:"search_console_connected"`
}

// GenerateSuggestedOptions configures pre-flight cost estimation and budget caps for GenerateSuggested.
type GenerateSuggestedOptions struct {
	EstimateOnly bool     `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64 `json:"max_cost_usd,omitempty"`
}

// GenerateSuggestedResponse reports refreshed suggestions and whether new topics were generated.
type GenerateSuggestedResponse struct {
	Suggestions []SuggestedKeyword `json:"suggestions"`
	Generated   bool               `json:"generated"`
}

func isTypedNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Map, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func normalizeNilWebsiteResearcher(v WebsiteResearcher) WebsiteResearcher {
	if isTypedNilInterface(v) {
		return nil
	}
	return v
}

func normalizeNilGSCSeedSource(v GSCSeedSource) GSCSeedSource {
	if isTypedNilInterface(v) {
		return nil
	}
	return v
}

func normalizeNilTrackerTopicSource(v TrackerTopicSource) TrackerTopicSource {
	if isTypedNilInterface(v) {
		return nil
	}
	return v
}

func normalizeSeedSuggestion(raw string) (string, bool) {
	clean := domain.SanitizeNUL(raw)
	fields := strings.Fields(clean)
	if len(fields) == 0 || len(fields) > MaxSeedWords {
		return "", false
	}
	kw := NormalizeKeyword(strings.Join(fields, " "))
	if kw == "" || utf8.RuneCountInString(kw) > maxKeywordRunes {
		return "", false
	}
	return kw, true
}

// GetSuggested returns up to 10 normalized <= 3-word seed keyword suggestions at $0 external cost
// by combining optional Google Search Console striking-distance seeds, optional active tracker topics,
// and projects.ai_research_keywords.
func (s *Service) GetSuggested(ctx context.Context, projectID uuid.UUID) (SuggestedKeywordsResponse, error) {
	if s == nil || s.projects == nil {
		return SuggestedKeywordsResponse{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return SuggestedKeywordsResponse{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	project, err := s.projects.Get(ctx, projectID, false)
	if err != nil {
		return SuggestedKeywordsResponse{}, err
	}

	var (
		gscSeeds  []SuggestedKeyword
		connected bool
	)
	if s.gscSeeds != nil {
		seeds, ok, gscErr := s.gscSeeds.ListStrikingDistanceSeeds(ctx, project.ID)
		if gscErr != nil {
			s.logger.WarnContext(ctx, "keywords: gsc seed source unavailable; continuing without search console seeds",
				"project_id", project.ID,
				"error", gscErr,
			)
		} else {
			gscSeeds = seeds
			connected = ok
		}
	}

	var trackerTopics []string
	if s.trackerTopics != nil {
		rawTrackerTopics, trErr := s.trackerTopics.ListActiveTrackerTopics(ctx, project.ID)
		if trErr != nil {
			s.logger.WarnContext(ctx, "keywords: tracker topic source unavailable; continuing with saved project topics",
				"project_id", project.ID,
				"error", trErr,
			)
		} else {
			for _, topic := range rawTrackerTopics {
				if trimmed := strings.TrimSpace(domain.SanitizeNUL(topic)); trimmed != "" {
					trackerTopics = append(trackerTopics, trimmed)
				}
			}
		}
	}

	savedAIKeywords := projctx.ParseAIResearchKeywords(project.AIResearchKeywords)
	topics := make([]string, 0, len(trackerTopics)+len(savedAIKeywords))
	topics = append(topics, trackerTopics...)
	topics = append(topics, savedAIKeywords...)

	suggestions := make([]SuggestedKeyword, 0, MaxSuggestions)
	seen := make(map[string]struct{}, MaxSuggestions)

	appendCandidate := func(raw string, reason SuggestionReason) bool {
		kw, ok := normalizeSeedSuggestion(raw)
		if !ok {
			return false
		}
		if _, dup := seen[kw]; dup {
			return false
		}
		if reason == "" {
			reason = SuggestionFromYourSite
		}
		seen[kw] = struct{}{}
		suggestions = append(suggestions, SuggestedKeyword{
			Keyword: kw,
			Reason:  reason,
		})
		return len(suggestions) >= MaxSuggestions
	}

	for _, seed := range gscSeeds {
		if appendCandidate(seed.Keyword, seed.Reason) {
			break
		}
	}
	if len(suggestions) < MaxSuggestions {
		for _, topic := range topics {
			if appendCandidate(topic, SuggestionFromYourSite) {
				break
			}
		}
	}

	hasDomain := project.Domain != nil && strings.TrimSpace(domain.SanitizeNUL(*project.Domain)) != ""
	return SuggestedKeywordsResponse{
		Suggestions:            suggestions,
		CanGenerate:            hasDomain && len(topics) == 0,
		SearchConsoleConnected: connected,
	}, nil
}

// GenerateSuggested drafts initial site topics and keywords via WebsiteResearcher (with SkipCompetitors=true)
// when projects.ai_research_keywords is empty, persists them as newline-separated entries without creating an
// AI visibility tracker, and returns refreshed suggestions.
func (s *Service) GenerateSuggested(ctx context.Context, projectID uuid.UUID, opts GenerateSuggestedOptions) (GenerateSuggestedResponse, error) {
	if s == nil || s.projects == nil {
		return GenerateSuggestedResponse{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return GenerateSuggestedResponse{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}

	project, err := s.projects.Get(ctx, projectID, false)
	if err != nil {
		return GenerateSuggestedResponse{}, err
	}

	if project.Domain == nil || strings.TrimSpace(domain.SanitizeNUL(*project.Domain)) == "" {
		return GenerateSuggestedResponse{}, fmt.Errorf("%w: project domain is required to generate keyword suggestions", domain.ErrValidation)
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, opts.EstimateOnly, opts.MaxCostUSD)
	existing := projctx.ParseAIResearchKeywords(project.AIResearchKeywords)
	if len(existing) > 0 {
		if isEstimateOnly {
			return GenerateSuggestedResponse{}, s.checkBudget(callCtx, opKeywordsGenerateSuggested, 0)
		}
		suggested, err := s.GetSuggested(ctx, project.ID)
		if err != nil {
			return GenerateSuggestedResponse{}, err
		}
		return GenerateSuggestedResponse{
			Suggestions: suggested.Suggestions,
			Generated:   false,
		}, nil
	}

	if s.websiteResearcher == nil {
		return GenerateSuggestedResponse{}, fmt.Errorf("%w: website researcher is not configured", domain.ErrExternalNotConfigured)
	}

	effectiveMaxCost := opts.MaxCostUSD
	if effectiveMaxCost == nil {
		effectiveMaxCost = external.CallOptionsFromContext(callCtx).MaxCostUSD
	}

	res, err := s.websiteResearcher.Research(callCtx, project.ID, strings.TrimSpace(domain.SanitizeNUL(*project.Domain)), projctx.ResearchWebsiteOptions{
		SkipCompetitors: true,
		EstimateOnly:    isEstimateOnly,
		MaxCostUSD:      effectiveMaxCost,
	})
	if err != nil {
		return GenerateSuggestedResponse{}, err
	}
	if isEstimateOnly {
		return GenerateSuggestedResponse{}, s.checkBudget(callCtx, opKeywordsGenerateSuggested, 0)
	}

	combined := make([]string, 0, len(res.SuggestedTopics)+len(res.SuggestedKeywords))
	for _, topic := range res.SuggestedTopics {
		combined = append(combined, topic.Name)
	}
	combined = append(combined, res.SuggestedKeywords...)

	formatted := projctx.FormatAIResearchKeywords(combined)
	generated := false
	if formatted != nil {
		if _, err := s.projects.Update(ctx, project.ID, projects.ProjectUpdate{
			AIResearchKeywords: projects.OptionalStringValue(*formatted),
		}); err != nil {
			return GenerateSuggestedResponse{}, err
		}
		generated = true
	}

	refreshed, err := s.GetSuggested(ctx, project.ID)
	if err != nil {
		return GenerateSuggestedResponse{}, err
	}
	return GenerateSuggestedResponse{
		Suggestions: refreshed.Suggestions,
		Generated:   generated,
	}, nil
}
