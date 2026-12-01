package aivis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/provider"
)

const (
	localEvaluatorProviderVersion = "local-v1"
	maxMatchBrandNameRunes        = 120
	maxMatchBrandDomainBytes      = 255
)

type localEvaluator struct{}

// NewLocalEvaluator returns the open-source deterministic ai_visibility.evaluator implementation
// wired into provider.LocalImplementations.AIVisibilityEvaluator.
func NewLocalEvaluator() domain.AIVisibilityEvaluator {
	return localEvaluator{}
}

// Evaluate evaluates one or more observations against structured BrandSpecs (or legacy Brands)
// using equal-length URL/email masking, NFD UTF-16 boundary matching, and OwnedDomain checks.
func (localEvaluator) Evaluate(ctx context.Context, req domain.AIVisibilityEvaluateRequest) (domain.AIVisibilityEvaluateResponse, error) {
	if ctx != nil && ctx.Err() != nil {
		return domain.AIVisibilityEvaluateResponse{}, ctx.Err()
	}

	start := time.Now()
	structured := len(req.Payload.BrandSpecs) > 0

	var specs []domain.AIVisibilityBrandSpec
	if structured {
		specs = make([]domain.AIVisibilityBrandSpec, 0, len(req.Payload.BrandSpecs))
		for _, spec := range req.Payload.BrandSpecs {
			specs = append(specs, normalizeBrandSpec(spec))
		}
	} else if len(req.Payload.Brands) > 0 {
		specs = make([]domain.AIVisibilityBrandSpec, 0, len(req.Payload.Brands))
		for _, rawBrand := range req.Payload.Brands {
			trimmed := strings.TrimSpace(domain.SanitizeNUL(rawBrand))
			if trimmed == "" {
				continue
			}
			specs = append(specs, domain.AIVisibilityBrandSpec{
				Name: trimmed,
			})
		}
	}

	matches := make([]domain.AIVisibilityMatch, 0, len(req.Payload.Observations)*len(specs))
	for _, obs := range req.Payload.Observations {
		if ctx != nil && ctx.Err() != nil {
			return domain.AIVisibilityEvaluateResponse{}, ctx.Err()
		}

		prose := obs.Response
		citations := obs.Citations
		if obs.OutcomeStatus == OutcomeStatusNoAnswer || obs.OutcomeStatus == OutcomeStatusFailed {
			prose = ""
			citations = nil
		}

		for _, spec := range specs {
			var terms []string
			if structured {
				terms = BrandMatchTerms(spec)
			} else if spec.Name != "" {
				terms = []string{spec.Name}
			}

			spans := MentionSpans(prose, terms)
			mentioned := len(spans) > 0
			var firstOffset *int
			if mentioned {
				off := spans[0].Start
				firstOffset = &off
			}

			cited := false
			if spec.Domain != "" {
				for _, cit := range citations {
					if OwnedDomain(cit, spec.Domain) {
						cited = true
						break
					}
				}
			}

			matchSource := DeriveMatchSource(mentioned, cited)
			var isTargetPtr *bool
			if structured {
				v := spec.IsTarget
				isTargetPtr = &v
			}

			var outSpans []domain.AIVisibilityTextSpan
			if len(spans) > 0 {
				outSpans = spans
			}

			matches = append(matches, domain.AIVisibilityMatch{
				Brand:              spec.Name,
				Mentioned:          mentioned,
				ObservationID:      obs.ObservationID,
				BrandDomain:        spec.Domain,
				IsTargetBrand:      isTargetPtr,
				Cited:              cited,
				MatchSource:        matchSource,
				FirstMentionOffset: firstOffset,
				Spans:              outSpans,
			})
		}
	}

	return domain.AIVisibilityEvaluateResponse{
		Status: domain.StatusOK,
		Result: domain.AIVisibilityEvaluateResult{
			Matches: matches,
		},
		Meta: domain.CapabilityMeta{
			ProviderVersion: localEvaluatorProviderVersion,
			LatencyMS:       time.Since(start).Milliseconds(),
			Degraded:        false,
		},
	}, nil
}

// EvaluationOutcome carries point-in-time brand matches, active evaluator metadata,
// and optional semantic enrichment keywords produced for one observation.
type EvaluationOutcome struct {
	Matches          []Match
	EvaluatorMode    string
	Meta             domain.CapabilityMeta
	SemanticKeywords []string
	SemanticDegraded bool
}

// EvaluateObservation invokes the configured ai_visibility.evaluator slot on reg, maps returned
// matches onto point-in-time aivis.Match rows copying brand_name and brand_domain, and runs
// optional content.semantic_processor post-processing for answered observations with text.
func EvaluateObservation(
	ctx context.Context,
	reg *provider.Registry,
	projectDomain, locale string,
	obs Observation,
	promptTopic string,
	sources []Source,
	brands []domain.AIVisibilityBrandSpec,
) (EvaluationOutcome, error) {
	if reg == nil {
		return EvaluationOutcome{}, ErrEvaluatorUnavailable("provider registry is not configured")
	}

	evalMode := reg.StatusSnapshot()[domain.CapAIVisibilityEvaluator]
	if evalMode == "" {
		evalMode = config.ModeLocal
	}

	// Non-answered observations (pending / no_answer / failed) produce no matches and make zero remote calls.
	if obs.OutcomeStatus == nil || *obs.OutcomeStatus != OutcomeStatusAnswered {
		return EvaluationOutcome{
			Matches:       []Match{},
			EvaluatorMode: evalMode,
		}, nil
	}

	cleanedText := ""
	if obs.CleanedAnswerText != nil {
		cleanedText = domain.SanitizeNUL(*obs.CleanedAnswerText)
	}
	rawMarkdown := ""
	if obs.RawAnswerMarkdown != nil {
		rawMarkdown = domain.SanitizeNUL(*obs.RawAnswerMarkdown)
	}
	outcomeStatus := *obs.OutcomeStatus

	citations := make([]string, 0, len(sources))
	for _, s := range sources {
		if u := strings.TrimSpace(domain.SanitizeNUL(s.URL)); u != "" {
			citations = append(citations, u)
		} else if d := normalizeBareHost(s.Domain); d != "" {
			citations = append(citations, d)
		}
	}

	normBrands := make([]domain.AIVisibilityBrandSpec, 0, len(brands))
	brandNames := make([]string, 0, len(brands))
	for _, b := range brands {
		nb := normalizeBrandSpec(b)
		normBrands = append(normBrands, nb)
		if nb.Name != "" {
			brandNames = append(brandNames, nb.Name)
		}
	}

	obsIDStr := ""
	if obs.ID != uuid.Nil {
		obsIDStr = obs.ID.String()
	}
	promptIDStr := ""
	if obs.PromptID != uuid.Nil {
		promptIDStr = obs.PromptID.String()
	}
	brandedVal := obs.Branded

	projectCtx := domain.ProjectContextMeta{
		Domain: normalizeBareHost(projectDomain),
		Locale: strings.TrimSpace(domain.SanitizeNUL(locale)),
	}

	evalReq := domain.AIVisibilityEvaluateRequest{
		ProjectContext: projectCtx,
		Payload: domain.AIVisibilityEvaluatePayload{
			Brands:     brandNames,
			BrandSpecs: normBrands,
			Observations: []domain.AIVisibilityObservation{
				{
					Engine:        string(obs.Engine),
					Response:      cleanedText,
					Citations:     citations,
					ObservationID: obsIDStr,
					PromptID:      promptIDStr,
					OutcomeStatus: outcomeStatus,
					Branded:       &brandedVal,
					RawMarkdown:   rawMarkdown,
				},
			},
		},
	}

	evalResp, err := reg.AIVisibilityEvaluator().Evaluate(ctx, evalReq)
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx != nil && ctx.Err() != nil {
			return EvaluationOutcome{}, ctx.Err()
		}
		sentinel := err
		if !errors.Is(err, domain.ErrRemoteUnavailable) {
			sentinel = fmt.Errorf("%w: %w", domain.ErrRemoteUnavailable, err)
		}
		return EvaluationOutcome{}, &AiVisibilityError{
			Sentinel: sentinel,
			Code:     CodeEvaluatorUnavailable,
			Message:  fmt.Sprintf("ai visibility evaluator unavailable: %v", err),
		}
	}

	outcome := EvaluationOutcome{
		Matches:       []Match{},
		EvaluatorMode: evalMode,
		Meta:          evalResp.Meta,
	}

	switch evalResp.Status {
	case domain.StatusOK:
		outcome.Matches = mapCapabilityMatches(obs, normBrands, evalResp.Result.Matches)
	case domain.StatusNotConfigured:
		// Stub mode: leave Matches empty without error.
	default:
		return EvaluationOutcome{}, ErrEvaluatorUnavailable(fmt.Sprintf("ai visibility evaluator returned unexpected status %q", evalResp.Status))
	}

	// Optional content.semantic_processor post-processing hook (Spec §4.3.E).
	if obs.OutcomeStatus != nil && *obs.OutcomeStatus == OutcomeStatusAnswered && strings.TrimSpace(cleanedText) != "" {
		var topics []string
		if topic := strings.TrimSpace(domain.SanitizeNUL(promptTopic)); topic != "" {
			topics = []string{topic}
		}
		semResp, semErr := reg.SemanticProcessor().Process(ctx, domain.SemanticProcessRequest{
			ProjectContext: projectCtx,
			Payload: domain.SemanticProcessPayload{
				Documents: []string{cleanedText},
				Topics:    topics,
			},
		})
		if semErr != nil {
			if errors.Is(semErr, domain.ErrLocalFallbackUnavailable) {
				outcome.SemanticDegraded = true
				outcome.Meta.Degraded = true
				return outcome, nil
			}
			return EvaluationOutcome{}, fmt.Errorf("semantic processor: %w", semErr)
		}
		switch semResp.Status {
		case domain.StatusNotConfigured:
			// Default stub mode: skip cleanly with SemanticDegraded = false.
		case domain.StatusOK:
			outcome.SemanticKeywords = sanitizeSemanticKeywords(semResp.Result.Keywords)
			if semResp.Meta.Degraded {
				outcome.SemanticDegraded = true
				outcome.Meta.Degraded = true
			}
		default:
			return EvaluationOutcome{}, fmt.Errorf("%w: capability %s returned unexpected status %q", domain.ErrInvalidResponse, domain.CapContentSemanticProcessor, semResp.Status)
		}
	}

	return outcome, nil
}

func mapCapabilityMatches(obs Observation, normBrands []domain.AIVisibilityBrandSpec, rawMatches []domain.AIVisibilityMatch) []Match {
	obsIDStr := ""
	if obs.ID != uuid.Nil {
		obsIDStr = obs.ID.String()
	}

	specByDomain := make(map[string]int, len(normBrands))
	specByName := make(map[string]int, len(normBrands))
	for i, nb := range normBrands {
		if nb.Domain != "" {
			if _, exists := specByDomain[nb.Domain]; !exists {
				specByDomain[nb.Domain] = i
			}
		}
		if nb.Name != "" {
			key := normalizeTermToNFDLower(nb.Name)
			if _, exists := specByName[key]; !exists {
				specByName[key] = i
			}
		}
	}

	matchedBySpecIdx := make(map[int]domain.AIVisibilityMatch, len(rawMatches))
	extras := make([]domain.AIVisibilityMatch, 0)

	for _, rm := range rawMatches {
		if rm.ObservationID != "" && obsIDStr != "" && rm.ObservationID != obsIDStr {
			continue
		}
		idx := -1
		if dom := normalizeBareHost(rm.BrandDomain); dom != "" {
			if found, ok := specByDomain[dom]; ok {
				idx = found
			}
		}
		if idx < 0 {
			if key := normalizeTermToNFDLower(rm.Brand); key != "" {
				if found, ok := specByName[key]; ok {
					idx = found
				}
			}
		}
		if idx < 0 {
			if dom := normalizeBareHost(rm.Brand); dom != "" {
				if found, ok := specByDomain[dom]; ok {
					idx = found
				}
			}
		}

		if idx >= 0 {
			if _, exists := matchedBySpecIdx[idx]; !exists {
				matchedBySpecIdx[idx] = rm
			}
			continue
		}
		extras = append(extras, rm)
	}

	out := make([]Match, 0, len(normBrands)+len(extras))
	seenDomains := make(map[string]struct{}, len(normBrands)+len(extras))

	for i, nb := range normBrands {
		dom := nb.Domain
		if dom == "" || len(dom) > maxMatchBrandDomainBytes {
			continue
		}
		if _, dup := seenDomains[dom]; dup {
			continue
		}
		seenDomains[dom] = struct{}{}

		brandName := nb.Name
		if brandName == "" {
			brandName = dom
		}
		brandName = truncateRunes(domain.SanitizeNUL(brandName), maxMatchBrandNameRunes)

		rm, hasRemote := matchedBySpecIdx[i]
		if !hasRemote {
			out = append(out, Match{
				ID:             uuid.New(),
				ProjectID:      obs.ProjectID,
				ObservationID:  obs.ID,
				BrandName:      brandName,
				BrandDomain:    dom,
				IsTargetBrand:  nb.IsTarget,
				Mentioned:      false,
				Cited:          false,
				MatchSource:    MatchSourceNone,
				HighlightSpans: []domain.AIVisibilityTextSpan{},
			})
			continue
		}

		out = append(out, buildMatchRow(obs, brandName, dom, nb.IsTarget, rm))
	}

	for _, rm := range extras {
		dom := normalizeBareHost(rm.BrandDomain)
		if dom == "" || len(dom) > maxMatchBrandDomainBytes {
			continue
		}
		if _, dup := seenDomains[dom]; dup {
			continue
		}
		seenDomains[dom] = struct{}{}

		brandName := strings.TrimSpace(domain.SanitizeNUL(rm.Brand))
		if brandName == "" {
			brandName = dom
		}
		brandName = truncateRunes(brandName, maxMatchBrandNameRunes)

		// Unmatched remote extras are never allowed to claim is_target_brand = true,
		// preserving at most one target-brand row per observation for trend SQL joins.
		out = append(out, buildMatchRow(obs, brandName, dom, false, rm))
	}

	return out
}

func buildMatchRow(obs Observation, brandName, brandDomain string, isTarget bool, rm domain.AIVisibilityMatch) Match {
	spans := sanitizeSpans(rm.Spans)
	mentioned := rm.Mentioned
	cited := rm.Cited
	matchSource := DeriveMatchSource(mentioned, cited)

	var firstOffset *int
	if mentioned {
		if rm.FirstMentionOffset != nil && *rm.FirstMentionOffset >= 0 {
			off := *rm.FirstMentionOffset
			firstOffset = &off
		} else if len(spans) > 0 {
			off := spans[0].Start
			firstOffset = &off
		}
	}

	sentiment := sanitizeSentiment(rm.Sentiment)

	var scorePtr *float64
	if rm.Score != 0 && !math.IsNaN(rm.Score) && !math.IsInf(rm.Score, 0) {
		sc := rm.Score
		scorePtr = &sc
	}

	return Match{
		ID:                 uuid.New(),
		ProjectID:          obs.ProjectID,
		ObservationID:      obs.ID,
		BrandName:          brandName,
		BrandDomain:        brandDomain,
		IsTargetBrand:      isTarget,
		Mentioned:          mentioned,
		Cited:              cited,
		MatchSource:        matchSource,
		FirstMentionOffset: firstOffset,
		HighlightSpans:     spans,
		Sentiment:          sentiment,
		Score:              scorePtr,
	}
}

func sanitizeSpans(in []domain.AIVisibilityTextSpan) []domain.AIVisibilityTextSpan {
	if len(in) == 0 {
		return []domain.AIVisibilityTextSpan{}
	}
	out := make([]domain.AIVisibilityTextSpan, 0, len(in))
	for _, s := range in {
		if s.Start < 0 || s.End < s.Start {
			continue
		}
		out = append(out, s)
	}
	return out
}

func sanitizeSentiment(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	switch s {
	case "positive", "neutral", "negative", "mixed":
		return &s
	default:
		return nil
	}
}

func sanitizeSemanticKeywords(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, kw := range in {
		cleaned := strings.TrimSpace(domain.SanitizeNUL(kw))
		if cleaned != "" {
			out = append(out, cleaned)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
