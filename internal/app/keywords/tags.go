package keywords

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// MaxTagNameRunes is the maximum rune length of a normalized saved keyword tag display name.
	MaxTagNameRunes = 64
	// MaxSaveKeywordsPerRequest is the maximum number of keywords accepted per Save request.
	MaxSaveKeywordsPerRequest = 500
	// MaxRemoveOrTagKeywordIDs is the maximum number of saved keyword IDs accepted per RemoveSaved or ManageTags request.
	MaxRemoveOrTagKeywordIDs = 2000

	maxSavedListPageSize = 500
)

// TagColorPalette defines the exact 8 canonical palette keys supported for saved keyword tags.
var TagColorPalette = []string{
	"slate", "rose", "amber", "lime", "emerald", "sky", "violet", "fuchsia",
}

var tagColorSet = map[string]struct{}{
	"slate":   {},
	"rose":    {},
	"amber":   {},
	"lime":    {},
	"emerald": {},
	"sky":     {},
	"violet":  {},
	"fuchsia": {},
}

var canonicalIntentSet = map[string]struct{}{
	"informational": {},
	"commercial":    {},
	"transactional": {},
	"navigational":  {},
	"unknown":       {},
}

// NormalizeTag strips NUL bytes, trims whitespace, collapses internal whitespace runs to a single space,
// enforces 1..64 runes, and returns both the display name and lowercase normalized lookup key.
func NormalizeTag(raw string) (name string, normalized string, err error) {
	clean := domain.SanitizeNUL(raw)
	name = strings.Join(strings.Fields(clean), " ")
	n := utf8.RuneCountInString(name)
	if n < 1 || n > MaxTagNameRunes {
		return "", "", fmt.Errorf("%w: tag name must be 1..%d characters", domain.ErrValidation, MaxTagNameRunes)
	}
	return name, strings.ToLower(name), nil
}

// ValidateTagColor validates an optional tag palette key against TagColorPalette.
// A nil input returns (nil, nil); non-nil values are trimmed, lowercased, and must match one of the 8 keys.
func ValidateTagColor(color *string) (*string, error) {
	if color == nil {
		return nil, nil
	}
	clean := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(*color)))
	if _, ok := tagColorSet[clean]; !ok {
		return nil, fmt.Errorf("%w: unsupported tag color %q", domain.ErrValidation, *color)
	}
	return &clean, nil
}

// JavaHash31 computes the 32-bit Java String.hashCode() over UTF-16 code units of s.
func JavaHash31(s string) int32 {
	var h int32
	for _, cu := range utf16.Encode([]rune(s)) {
		h = h*31 + int32(cu)
	}
	return h
}

// DeterministicTagColor derives a stable fallback palette color for a tag ID when its color is nil.
// It uses int64 absolute value so math.MinInt32 never overflows into a negative slice index.
func DeterministicTagColor(tagID string) string {
	h := int64(JavaHash31(tagID))
	if h < 0 {
		h = -h
	}
	return TagColorPalette[int(h%int64(len(TagColorPalette)))]
}

func validateSavedKeywordListFilter(filter SavedKeywordListFilter) (SavedKeywordListFilter, error) {
	if filter.ProjectID == uuid.Nil {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if filter.Page < 0 {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: page must be >= 1", domain.ErrValidation)
	}
	if filter.Page == 0 {
		filter.Page = 1
	}
	if filter.PageSize < 0 || filter.PageSize > maxSavedListPageSize {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: page_size must be between 1 and %d", domain.ErrValidation, maxSavedListPageSize)
	}
	if filter.PageSize == 0 {
		filter.PageSize = 50
	}
	if filter.MinVolume != nil && *filter.MinVolume < 0 {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: min_volume must be non-negative", domain.ErrValidation)
	}
	if filter.MaxVolume != nil && *filter.MaxVolume < 0 {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: max_volume must be non-negative", domain.ErrValidation)
	}
	if filter.MinCPC != nil && (math.IsNaN(*filter.MinCPC) || math.IsInf(*filter.MinCPC, 0) || *filter.MinCPC < 0) {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: min_cpc must be non-negative", domain.ErrValidation)
	}
	if filter.MaxCPC != nil && (math.IsNaN(*filter.MaxCPC) || math.IsInf(*filter.MaxCPC, 0) || *filter.MaxCPC < 0) {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: max_cpc must be non-negative", domain.ErrValidation)
	}
	if filter.MinDifficulty != nil && (*filter.MinDifficulty < 0 || *filter.MinDifficulty > 100) {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: min_difficulty must be between 0 and 100", domain.ErrValidation)
	}
	if filter.MaxDifficulty != nil && (*filter.MaxDifficulty < 0 || *filter.MaxDifficulty > 100) {
		return SavedKeywordListFilter{}, fmt.Errorf("%w: max_difficulty must be between 0 and 100", domain.ErrValidation)
	}
	return filter, nil
}

func validateStrictCanonicalIntent(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	clean := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(*raw)))
	if clean == "" {
		return nil, nil
	}
	if _, ok := canonicalIntentSet[clean]; !ok {
		return nil, fmt.Errorf("%w: invalid intent %q", domain.ErrValidation, *raw)
	}
	return &clean, nil
}

func validateMetricUpsert(m KeywordMetricUpsert, defaultLoc int, defaultLang string, defaultNow func() time.Time) (KeywordMetricUpsert, error) {
	kw := NormalizeKeyword(domain.SanitizeNUL(m.Keyword))
	if n := utf8.RuneCountInString(kw); n < 1 || n > maxKeywordRunes {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: metric keyword must be 1..%d characters", domain.ErrValidation, maxKeywordRunes)
	}
	loc := m.LocationCode
	if loc == 0 {
		loc = defaultLoc
	}
	if loc <= 0 {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: metric location_code must be positive", domain.ErrValidation)
	}
	lang := strings.TrimSpace(domain.SanitizeNUL(m.LanguageCode))
	if lang == "" {
		lang = defaultLang
	}
	if n := utf8.RuneCountInString(lang); n < 2 || n > 10 {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: metric language_code must be 2..10 characters", domain.ErrValidation)
	}
	if m.SearchVolume != nil && *m.SearchVolume < 0 {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: search_volume must be non-negative", domain.ErrValidation)
	}
	if m.CPC != nil && (math.IsNaN(*m.CPC) || math.IsInf(*m.CPC, 0) || *m.CPC < 0) {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: cpc must be non-negative", domain.ErrValidation)
	}
	if m.Competition != nil && (math.IsNaN(*m.Competition) || math.IsInf(*m.Competition, 0) || *m.Competition < 0 || *m.Competition > 1) {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: competition must be between 0 and 1", domain.ErrValidation)
	}
	if m.KeywordDifficulty != nil && (*m.KeywordDifficulty < 0 || *m.KeywordDifficulty > 100) {
		return KeywordMetricUpsert{}, fmt.Errorf("%w: keyword_difficulty must be between 0 and 100", domain.ErrValidation)
	}
	intent, err := validateStrictCanonicalIntent(m.Intent)
	if err != nil {
		return KeywordMetricUpsert{}, err
	}
	fetchedAt := m.FetchedAt.UTC()
	if m.FetchedAt.IsZero() && defaultNow != nil {
		fetchedAt = defaultNow().UTC()
	}
	return KeywordMetricUpsert{
		Keyword:           kw,
		LocationCode:      loc,
		LanguageCode:      lang,
		SearchVolume:      cloneIntPtr(m.SearchVolume),
		CPC:               cloneFloat64Ptr(m.CPC),
		Competition:       cloneFloat64Ptr(m.Competition),
		KeywordDifficulty: cloneIntPtr(m.KeywordDifficulty),
		Intent:            intent,
		MonthlySearches:   cloneMonthlyPoints(m.MonthlySearches),
		FetchedAt:         fetchedAt,
	}, nil
}

func normalizeTagNameSlice(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		name, norm, err := NormalizeTag(r)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// ListSaved lists saved project keywords joined with national metrics and tags at zero external cost.
func (s *Service) ListSaved(ctx context.Context, filter SavedKeywordListFilter) (SavedKeywordListPage, error) {
	if s == nil || s.repo == nil {
		return SavedKeywordListPage{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleaned, err := validateSavedKeywordListFilter(filter)
	if err != nil {
		return SavedKeywordListPage{}, err
	}
	return s.repo.ListSavedKeywords(ctx, cleaned)
}

// Save persists 1..500 keywords, optional tags (append or replace), and optional national metrics.
func (s *Service) Save(ctx context.Context, in SaveKeywordsBatchInput) ([]uuid.UUID, error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.ProjectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if len(in.Keywords) == 0 {
		return nil, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	if len(in.Keywords) > MaxSaveKeywordsPerRequest {
		return nil, fmt.Errorf("%w: at most %d keywords per save request", domain.ErrValidation, MaxSaveKeywordsPerRequest)
	}
	if in.LocationCode < 0 {
		return nil, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
	}

	uniqueKWs := make([]string, 0, len(in.Keywords))
	seenKWs := make(map[string]struct{}, len(in.Keywords))
	for _, raw := range in.Keywords {
		kw := NormalizeKeyword(domain.SanitizeNUL(raw))
		if n := utf8.RuneCountInString(kw); n < 1 || n > maxKeywordRunes {
			return nil, fmt.Errorf("%w: keyword must be 1..%d characters", domain.ErrValidation, maxKeywordRunes)
		}
		if _, dup := seenKWs[kw]; dup {
			continue
		}
		seenKWs[kw] = struct{}{}
		uniqueKWs = append(uniqueKWs, kw)
	}

	tags, err := normalizeTagNameSlice(in.TagNames)
	if err != nil {
		return nil, err
	}

	tagMode := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(in.TagMode)))
	if tagMode == "" {
		tagMode = "append"
	}
	if tagMode != "append" && tagMode != "replace" {
		return nil, fmt.Errorf("%w: unsupported tag_mode %q", domain.ErrValidation, in.TagMode)
	}
	if tagMode == "replace" && len(tags) == 0 {
		return nil, fmt.Errorf("%w: tag_mode replace requires at least one tag", domain.ErrValidation)
	}

	locCode := in.LocationCode
	langCode := strings.TrimSpace(domain.SanitizeNUL(in.LanguageCode))
	if locCode == 0 || langCode == "" {
		var reqLoc *int
		if locCode > 0 {
			v := locCode
			reqLoc = &v
		}
		var reqLang *string
		if langCode != "" {
			v := langCode
			reqLang = &v
		}
		if s.projects != nil {
			project, err := s.projects.Get(ctx, in.ProjectID, false)
			if err != nil {
				return nil, err
			}
			locCode, langCode = ResolveMarket(reqLoc, reqLang, project)
		} else {
			if locCode == 0 {
				locCode = projects.DefaultLocationCode
			}
			if langCode == "" {
				langCode = GetDefaultLanguageCode(locCode)
			}
		}
	}
	if locCode <= 0 {
		return nil, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
	}
	if n := utf8.RuneCountInString(langCode); n < 2 || n > 10 {
		return nil, fmt.Errorf("%w: language_code must be 2..10 characters", domain.ErrValidation)
	}

	metrics := make([]KeywordMetricUpsert, 0, len(in.Metrics))
	for _, m := range in.Metrics {
		validated, err := validateMetricUpsert(m, locCode, langCode, s.now)
		if err != nil {
			return nil, err
		}
		metrics = append(metrics, validated)
	}

	return s.repo.SaveKeywords(ctx, SaveKeywordsBatchInput{
		ProjectID:    in.ProjectID,
		Keywords:     uniqueKWs,
		LocationCode: locCode,
		LanguageCode: langCode,
		TagNames:     tags,
		TagMode:      tagMode,
		Metrics:      metrics,
	})
}

// RemoveSaved deletes 1..2000 saved keywords strictly scoped to projectID.
func (s *Service) RemoveSaved(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) (int, error) {
	if s == nil || s.repo == nil {
		return 0, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return 0, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if len(ids) == 0 {
		return 0, fmt.Errorf("%w: saved_keyword_ids must not be empty", domain.ErrValidation)
	}
	if len(ids) > MaxRemoveOrTagKeywordIDs {
		return 0, fmt.Errorf("%w: at most %d saved_keyword_ids per request", domain.ErrValidation, MaxRemoveOrTagKeywordIDs)
	}
	for _, id := range ids {
		if id == uuid.Nil {
			return 0, fmt.Errorf("%w: saved_keyword_ids must not contain nil UUID", domain.ErrValidation)
		}
	}
	return s.repo.RemoveSavedKeywords(ctx, projectID, ids)
}

// ManageTags attaches tags by name and/or detaches tags by ID across 1..2000 project-owned saved keywords.
func (s *Service) ManageTags(ctx context.Context, in ManageTagsInput) (ManageTagsResult, error) {
	if s == nil || s.repo == nil {
		return ManageTagsResult{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.ProjectID == uuid.Nil {
		return ManageTagsResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if len(in.SavedKeywordIDs) == 0 {
		return ManageTagsResult{}, fmt.Errorf("%w: saved_keyword_ids must not be empty", domain.ErrValidation)
	}
	if len(in.SavedKeywordIDs) > MaxRemoveOrTagKeywordIDs {
		return ManageTagsResult{}, fmt.Errorf("%w: at most %d saved_keyword_ids per request", domain.ErrValidation, MaxRemoveOrTagKeywordIDs)
	}
	for _, id := range in.SavedKeywordIDs {
		if id == uuid.Nil {
			return ManageTagsResult{}, fmt.Errorf("%w: saved_keyword_ids must not contain nil UUID", domain.ErrValidation)
		}
	}
	for _, id := range in.RemoveTagIDs {
		if id == uuid.Nil {
			return ManageTagsResult{}, fmt.Errorf("%w: remove_tag_ids must not contain nil UUID", domain.ErrValidation)
		}
	}
	addTags, err := normalizeTagNameSlice(in.AddTagNames)
	if err != nil {
		return ManageTagsResult{}, err
	}
	if len(addTags) == 0 && len(in.RemoveTagIDs) == 0 {
		return ManageTagsResult{}, fmt.Errorf("%w: at least one of add_tags or remove_tag_ids is required", domain.ErrValidation)
	}
	return s.repo.ManageSavedKeywordTags(ctx, ManageTagsInput{
		ProjectID:       in.ProjectID,
		SavedKeywordIDs: in.SavedKeywordIDs,
		AddTagNames:     addTags,
		RemoveTagIDs:    in.RemoveTagIDs,
	})
}

// ListTags returns all saved keyword tags for an active project along with their keyword counts.
func (s *Service) ListTags(ctx context.Context, projectID uuid.UUID) ([]SavedKeywordTagSummary, error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	return s.repo.ListTags(ctx, projectID)
}

// UpdateTag renames a project tag and/or updates its validated palette color (or clears color to nil).
func (s *Service) UpdateTag(ctx context.Context, projectID, tagID uuid.UUID, patch UpdateTagInput) (SavedKeywordTag, error) {
	if s == nil || s.repo == nil {
		return SavedKeywordTag{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil || tagID == uuid.Nil {
		return SavedKeywordTag{}, fmt.Errorf("%w: project_id and tag_id are required", domain.ErrValidation)
	}

	var cleanPatch UpdateTagInput
	if patch.Name != nil {
		name, _, err := NormalizeTag(*patch.Name)
		if err != nil {
			return SavedKeywordTag{}, err
		}
		cleanPatch.Name = &name
	}
	if patch.ColorSet {
		validColor, err := ValidateTagColor(patch.Color)
		if err != nil {
			return SavedKeywordTag{}, err
		}
		cleanPatch.ColorSet = true
		cleanPatch.Color = validColor
	}

	return s.repo.UpdateTag(ctx, projectID, tagID, cleanPatch)
}

// DeleteTag removes an unassigned project tag, rejecting with domain.ErrTagInUse if any keywords are attached.
func (s *Service) DeleteTag(ctx context.Context, projectID, tagID uuid.UUID) error {
	if s == nil || s.repo == nil {
		return fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil || tagID == uuid.Nil {
		return fmt.Errorf("%w: project_id and tag_id are required", domain.ErrValidation)
	}
	return s.repo.DeleteTag(ctx, projectID, tagID)
}
