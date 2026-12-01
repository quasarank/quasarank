package projctx

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const ownWebsiteCompetitorMessage = "Your own website cannot be a competitor."

// Save validates and atomically persists reviewed website research setup for an active project,
// setting brand_name directly ("Default" -> NULL, preserving projects.name) and filling missing
// domain, business_overview, competitors, key_pages, and ai_research_keywords without clobbering
// existing saved lists.
func (s *WebsiteService) Save(
	ctx context.Context,
	input SaveWebsiteSetupInput,
	author string,
	opts SaveWebsiteSetupOptions,
) (SaveWebsiteSetupResult, error) {
	if s == nil || s.store == nil {
		return SaveWebsiteSetupResult{}, validationError("website setup service is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !isValidAuthor(author) {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("unsupported context author %q", author))
	}
	if input.ProjectID == uuid.Nil {
		return SaveWebsiteSetupResult{}, validationError("projectId is required")
	}

	// Step 1: Validate all transport-neutral setup fields upfront.
	trimmedName := strings.TrimSpace(domain.SanitizeNUL(input.Name))
	if n := utf8.RuneCountInString(trimmedName); n < 1 || n > maxBrandNameRunes {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("name must be between 1 and %d characters", maxBrandNameRunes))
	}

	rawDomain := strings.TrimSpace(domain.SanitizeNUL(input.Domain))
	if dn := utf8.RuneCountInString(rawDomain); dn < 1 || dn > 255 {
		return SaveWebsiteSetupResult{}, validationError("domain must be between 1 and 255 characters")
	}
	normInputDomain, err := projects.NormalizeDomain(rawDomain)
	if err != nil {
		return SaveWebsiteSetupResult{}, err
	}

	trimmedOverview := strings.TrimSpace(domain.SanitizeNUL(input.Overview))
	if on := utf8.RuneCountInString(trimmedOverview); on < 1 || on > ProseMaxChars {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("overview must be between 1 and %d characters", ProseMaxChars))
	}

	if len(input.Competitors) > MaxCompetitors {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("competitors must not exceed %d entries", MaxCompetitors))
	}
	if len(input.SuggestedTopics) > MaxSuggestedTopics {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("suggestedTopics must not exceed %d entries", MaxSuggestedTopics))
	}
	if len(input.SuggestedKeywords) > MaxSuggestedKeywords {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("suggestedKeywords must not exceed %d entries", MaxSuggestedKeywords))
	}
	if len(input.KeyPages) > MaxKeyPages {
		return SaveWebsiteSetupResult{}, validationError(fmt.Sprintf("keyPages must not exceed %d entries", MaxKeyPages))
	}

	normalizedTopics, err := validateSetupTopics(input.SuggestedTopics)
	if err != nil {
		return SaveWebsiteSetupResult{}, err
	}
	normalizedKeywords, err := validateSetupKeywords(input.SuggestedKeywords)
	if err != nil {
		return SaveWebsiteSetupResult{}, err
	}
	normalizedKeyPages, err := validateSetupKeyPages(input.KeyPages)
	if err != nil {
		return SaveWebsiteSetupResult{}, err
	}

	// Step 4: "Default" brand guard ("Default" / "default" -> NULL; otherwise overwrite brand_name directly).
	var brandName *string
	if !strings.EqualFold(trimmedName, "default") {
		bn := trimmedName
		brandName = &bn
	}

	// Build candidate ai_research_keywords = [topic.Name...] + suggestedKeywords (deduplicated, max 100).
	candidateKeywords := buildCandidateResearchKeywords(normalizedTopics, normalizedKeywords)

	// Steps 2, 3, 5: Atomic dual-backend persistence inside one transaction.
	updatedProject, keywordsIgnored, err := s.store.SaveWebsiteSetup(
		ctx,
		input.ProjectID,
		author,
		func(existing projects.Project, existingCompetitors []Competitor) (WebsiteSetupStoreInput, bool, error) {
			effectiveDomain := normInputDomain
			if existing.Domain != nil && strings.TrimSpace(domain.SanitizeNUL(*existing.Domain)) != "" {
				if d, dErr := projects.NormalizeDomain(domain.SanitizeNUL(*existing.Domain)); dErr == nil {
					effectiveDomain = d
				} else {
					effectiveDomain = strings.TrimSpace(domain.SanitizeNUL(*existing.Domain))
				}
			}

			var storeCompetitors []CompetitorInput
			if len(existingCompetitors) == 0 && len(input.Competitors) > 0 {
				var compErr error
				storeCompetitors, compErr = prepareSetupCompetitors(input.Competitors, effectiveDomain)
				if compErr != nil {
					return WebsiteSetupStoreInput{}, false, compErr
				}
			}

			existingKeywords := ParseAIResearchKeywords(existing.AIResearchKeywords)
			ignored := computeKeywordsIgnored(existingKeywords, candidateKeywords)

			return WebsiteSetupStoreInput{
				BrandName:          brandName,
				EffectiveDomain:    effectiveDomain,
				Overview:           trimmedOverview,
				Competitors:        storeCompetitors,
				KeyPages:           normalizedKeyPages,
				AIResearchKeywords: candidateKeywords,
			}, ignored, nil
		},
	)
	if err != nil {
		return SaveWebsiteSetupResult{}, err
	}

	// Step 6: Optional post-commit AI visibility tracker seeding (nil until Wave 30 wires aivis).
	seededTracking := false
	if seeder := s.getTrackingSeeder(); seeder != nil && len(normalizedTopics) > 0 {
		seedTopics := normalizedTopics[:min(maxSeededTrackingTopics, len(normalizedTopics))]
		seededTracking, err = seeder.PrepareAndWriteSeededTracker(ctx, updatedProject, seedTopics)
		if err != nil {
			return SaveWebsiteSetupResult{}, err
		}
		if seededTracking && opts.RunSeededTracking {
			seeder.StartSeededBaselineRun(ctx, updatedProject.ID)
		}
	}

	return SaveWebsiteSetupResult{
		Project:         updatedProject,
		SeededTracking:  seededTracking,
		KeywordsIgnored: keywordsIgnored,
	}, nil
}

func validateSetupTopics(topics []SuggestedTopicDraft) ([]SuggestedTopicDraft, error) {
	if len(topics) == 0 {
		return nil, nil
	}
	out := make([]SuggestedTopicDraft, 0, len(topics))
	for i, t := range topics {
		name := strings.TrimSpace(domain.SanitizeNUL(t.Name))
		if n := utf8.RuneCountInString(name); n < 1 || n > maxTopicNameRunes {
			return nil, validationError(fmt.Sprintf("suggestedTopics[%d].name must be between 1 and %d characters", i, maxTopicNameRunes))
		}
		if len(t.Prompts) < 1 || len(t.Prompts) > PromptsPerSuggestedTopic {
			return nil, validationError(fmt.Sprintf("suggestedTopics[%d].prompts must contain between 1 and %d entries", i, PromptsPerSuggestedTopic))
		}
		prompts := make([]string, 0, len(t.Prompts))
		for j, p := range t.Prompts {
			clean := strings.TrimSpace(domain.SanitizeNUL(p))
			if pn := utf8.RuneCountInString(clean); pn < 1 || pn > maxPromptRunes {
				return nil, validationError(fmt.Sprintf("suggestedTopics[%d].prompts[%d] must be between 1 and %d characters", i, j, maxPromptRunes))
			}
			prompts = append(prompts, clean)
		}
		out = append(out, SuggestedTopicDraft{
			Name:    name,
			Prompts: prompts,
		})
	}
	return out, nil
}

func validateSetupKeywords(keywords []string) ([]string, error) {
	if len(keywords) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(keywords))
	for i, raw := range keywords {
		clean := strings.TrimSpace(domain.SanitizeNUL(raw))
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) > maxKeywordRunes {
			return nil, validationError(fmt.Sprintf("suggestedKeywords[%d] must not exceed %d characters", i, maxKeywordRunes))
		}
		out = append(out, clean)
	}
	return out, nil
}

func validateSetupKeyPages(pages []KeyPageSetupInput) ([]KeyPageInput, error) {
	if len(pages) == 0 {
		return nil, nil
	}
	seenURLs := make(map[string]struct{}, len(pages))
	out := make([]KeyPageInput, 0, len(pages))
	for i, kp := range pages {
		rawURL := strings.TrimSpace(domain.SanitizeNUL(kp.URL))
		if !hasHTTPScheme(rawURL) {
			return nil, validationError(fmt.Sprintf("keyPages[%d].url must be a valid http:// or https:// URL", i))
		}
		normURL, err := NormalizeKeyPageURL(rawURL)
		if err != nil {
			return nil, err
		}
		role := strings.TrimSpace(domain.SanitizeNUL(kp.Role))
		if role == "" {
			role = RoleOther
		}
		if !isValidKeyPageRole(role) {
			return nil, validationError(fmt.Sprintf("keyPages[%d].role %q is invalid", i, kp.Role))
		}
		topicPtr, err := normalizeOptionalText(kp.Topic, maxTopicRunes, "key page topic")
		if err != nil {
			return nil, validationError(err.Error())
		}
		notesPtr, err := normalizeOptionalText(kp.Notes, maxNotesRunes, "key page notes")
		if err != nil {
			return nil, validationError(err.Error())
		}
		if _, dup := seenURLs[normURL]; dup {
			continue
		}
		seenURLs[normURL] = struct{}{}
		roleCopy := role
		out = append(out, KeyPageInput{
			URL:   normURL,
			Role:  &roleCopy,
			Topic: topicPtr,
			Notes: notesPtr,
		})
	}
	return out, nil
}

func prepareSetupCompetitors(competitors []VerifiedCompetitorDraft, effectiveDomain string) ([]CompetitorInput, error) {
	seenDomains := make(map[string]struct{}, len(competitors))
	out := make([]CompetitorInput, 0, len(competitors))
	for _, comp := range competitors {
		rawDom := strings.TrimSpace(domain.SanitizeNUL(comp.Domain))
		if rawDom == "" || utf8.RuneCountInString(rawDom) > 255 {
			return nil, validationError("competitor domain must be between 1 and 255 characters")
		}
		normDom, err := projects.NormalizeDomain(rawDom)
		if err != nil {
			return nil, err
		}
		if normDom == effectiveDomain {
			return nil, validationError(ownWebsiteCompetitorMessage)
		}

		var namePtr *string
		if cleanName := strings.TrimSpace(domain.SanitizeNUL(comp.Name)); cleanName != "" {
			if utf8.RuneCountInString(cleanName) > maxCompetitorNameRunes {
				return nil, validationError(fmt.Sprintf("competitor name must not exceed %d characters", maxCompetitorNameRunes))
			}
			namePtr = &cleanName
		}

		var notesPtr *string
		if cleanNotes := strings.TrimSpace(domain.SanitizeNUL(comp.Notes)); cleanNotes != "" {
			if utf8.RuneCountInString(cleanNotes) > maxNotesRunes {
				return nil, validationError(fmt.Sprintf("competitor notes must not exceed %d characters", maxNotesRunes))
			}
			notesPtr = &cleanNotes
		}

		if _, dup := seenDomains[normDom]; dup {
			continue
		}
		seenDomains[normDom] = struct{}{}
		out = append(out, CompetitorInput{
			Domain: normDom,
			Name:   namePtr,
			Notes:  notesPtr,
		})
	}
	return out, nil
}

func buildCandidateResearchKeywords(topics []SuggestedTopicDraft, keywords []string) []string {
	raw := make([]string, 0, len(topics)+len(keywords))
	for _, t := range topics {
		raw = append(raw, t.Name)
	}
	raw = append(raw, keywords...)
	cleaned := make([]string, 0, len(raw))
	for _, item := range raw {
		s := domain.SanitizeNUL(item)
		s = strings.ReplaceAll(s, "\r", " ")
		s = strings.ReplaceAll(s, "\n", " ")
		cleaned = append(cleaned, s)
	}
	return normalizeAIResearchKeywordList(cleaned)
}

func computeKeywordsIgnored(existingKeywords, candidateKeywords []string) bool {
	if len(existingKeywords) == 0 || len(candidateKeywords) == 0 {
		return false
	}
	existingSet := make(map[string]struct{}, len(existingKeywords))
	for _, kw := range existingKeywords {
		existingSet[strings.ToLower(kw)] = struct{}{}
	}
	for _, kw := range candidateKeywords {
		if _, ok := existingSet[strings.ToLower(kw)]; !ok {
			return true
		}
	}
	return false
}
