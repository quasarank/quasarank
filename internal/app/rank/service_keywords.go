package rank

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// AddKeywordsRequest adds tracked keywords to a config. MatchCase stores them verbatim.
// MaxEstimatedScheduledCheckCredits (MCP only) caps the scheduled check cost of the
// config after the add; nil (UI) is exempt.
type AddKeywordsRequest struct {
	Keywords                          []string `json:"keywords"`
	MatchCase                         bool     `json:"match_case,omitempty"`
	MaxEstimatedScheduledCheckCredits *int     `json:"max_estimated_scheduled_check_credits,omitempty"`
}

// OverLimit reports the keywords refused by the MaxKeywordsPerConfig cap.
type OverLimit struct {
	Limit    int `json:"limit"`
	NotAdded int `json:"not_added"`
}

// AddKeywordsResult reports an add: Skipped counts duplicates and twins of stored or
// earlier keywords.
type AddKeywordsResult struct {
	Added     int         `json:"added"`
	AddedIDs  []uuid.UUID `json:"added_ids"`
	Skipped   int         `json:"skipped"`
	OverLimit *OverLimit  `json:"over_limit,omitempty"`
}

// RemoveKeywordsResult reports a removal; snapshots of removed keywords survive.
type RemoveKeywordsResult struct {
	Removed    int         `json:"removed"`
	RemovedIDs []uuid.UUID `json:"removed_ids"`
}

// RefreshMetricsRequest refreshes the metrics of every tracked keyword, or of KeywordIDs.
type RefreshMetricsRequest struct {
	KeywordIDs []uuid.UUID `json:"keyword_ids,omitempty"`
	MaxCostUSD *float64    `json:"max_cost_usd,omitempty"`
}

// RefreshMetricsResult reports a refresh: Missing counts keywords without returned metrics.
type RefreshMetricsResult struct {
	Updated  int  `json:"updated"`
	Missing  int  `json:"missing"`
	Degraded bool `json:"degraded"`
}

// ListKeywords returns the config's keywords pinned first, then oldest first.
func (s *service) ListKeywords(ctx context.Context, projectID, configID uuid.UUID) ([]Keyword, error) {
	if _, err := s.repo.GetConfig(ctx, projectID, configID); err != nil {
		return nil, err
	}
	return s.repo.ListKeywords(ctx, configID)
}

// AddKeywords folds, dedupes and inserts keywords up to the per-config cap, hydrating
// national metrics from the $0 cache. It never enqueues a check. With a scheduled-cost
// ceiling it checks the estimate before the insert and again after it, rolling back
// its own rows when a concurrent add pushed the config over the ceiling.
func (s *service) AddKeywords(ctx context.Context, projectID, configID uuid.UUID, req AddKeywordsRequest) (AddKeywordsResult, error) {
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return AddKeywordsResult{}, err
	}
	if len(req.Keywords) == 0 {
		return AddKeywordsResult{}, fmt.Errorf("%w: keywords must not be empty", domain.ErrValidation)
	}
	existing, err := s.repo.ListKeywords(ctx, configID)
	if err != nil {
		return AddKeywordsResult{}, err
	}

	candidates, skipped, err := dedupeKeywords(req.Keywords, existing, cfg.LanguageCode, req.MatchCase)
	if err != nil {
		return AddKeywordsResult{}, err
	}
	result := AddKeywordsResult{AddedIDs: []uuid.UUID{}}
	if capacity := max(0, MaxKeywordsPerConfig-len(existing)); len(candidates) > capacity {
		result.OverLimit = &OverLimit{Limit: MaxKeywordsPerConfig, NotAdded: len(candidates) - capacity}
		candidates = candidates[:capacity]
	}

	ceiling := req.MaxEstimatedScheduledCheckCredits
	if cfg.ScheduleInterval == IntervalManual {
		ceiling = nil
	}
	if ceiling != nil {
		texts := make([]string, 0, len(existing)+len(candidates))
		for _, k := range existing {
			texts = append(texts, k.Keyword)
		}
		if err := checkScheduledCeiling(cfg, append(texts, candidates...), *ceiling); err != nil {
			return AddKeywordsResult{}, err
		}
	}

	if len(candidates) > 0 {
		metrics := s.cachedMetrics(ctx, cfg, candidates)
		now := s.now()
		rows := make([]NewKeyword, len(candidates))
		for i, kw := range candidates {
			rows[i] = NewKeyword{Keyword: kw, MatchCase: req.MatchCase, CreatedAt: now}
			if m, ok := metrics[keywords.NormalizeKeyword(kw)]; ok {
				fetched := m.FetchedAt.UTC()
				rows[i].SearchVolume, rows[i].KeywordDifficulty, rows[i].CPC, rows[i].MetricsFetchedAt = m.SearchVolume, m.KeywordDifficulty, m.CPC, &fetched
			}
		}
		inserted, err := s.repo.InsertKeywords(ctx, projectID, configID, rows)
		if err != nil {
			return AddKeywordsResult{}, err
		}
		for _, k := range inserted {
			result.AddedIDs = append(result.AddedIDs, k.ID)
		}
		skipped += len(candidates) - len(inserted)
	}

	if ceiling != nil && len(result.AddedIDs) > 0 {
		all, err := s.repo.ListKeywords(ctx, configID)
		if err != nil {
			return AddKeywordsResult{}, err
		}
		texts := make([]string, len(all))
		for i, k := range all {
			texts[i] = k.Keyword
		}
		if ceilErr := checkScheduledCeiling(cfg, texts, *ceiling); ceilErr != nil {
			if _, err := s.repo.DeleteKeywords(ctx, configID, result.AddedIDs); err != nil {
				return AddKeywordsResult{}, fmt.Errorf("%w (rollback of added keywords failed: %w)", ceilErr, err)
			}
			return AddKeywordsResult{}, fmt.Errorf("%w (a concurrent add raised the scheduled check cost; the new keywords were rolled back)", ceilErr)
		}
	}

	result.Added = len(result.AddedIDs)
	result.Skipped = skipped
	return result, nil
}

// dedupeKeywords folds raw keywords and drops duplicates of stored keywords and of
// earlier candidates. Without matchCase a candidate is a duplicate when its foldTwins
// set meets the twins of any stored keyword or earlier candidate; with matchCase only
// the exact stored text counts. Every raw keyword must fold (1..200 runes).
func dedupeKeywords(raw []string, existing []Keyword, lang string, matchCase bool) ([]string, int, error) {
	exact := make(map[string]struct{}, len(existing)+len(raw))
	twins := make(map[string]struct{}, 3*(len(existing)+len(raw)))
	addTwins := func(s string) {
		for k := range foldTwins(s, lang) {
			twins[k] = struct{}{}
		}
	}
	for _, k := range existing {
		exact[k.Keyword] = struct{}{}
		if !matchCase {
			addTwins(k.Keyword)
		}
	}

	var (
		out     []string
		skipped int
	)
	for _, r := range raw {
		stored, keys, err := FoldKeyword(r, lang, matchCase)
		if err != nil {
			return nil, 0, err
		}
		_, dup := exact[stored]
		for _, k := range keys {
			if _, hit := twins[k]; hit {
				dup = true
			}
		}
		if dup {
			skipped++
			continue
		}
		exact[stored] = struct{}{}
		for _, k := range keys {
			twins[k] = struct{}{}
		}
		out = append(out, stored)
	}
	return out, skipped, nil
}

// checkScheduledCeiling refuses a keyword set whose worst-case scheduled check costs
// more than ceiling credits.
func checkScheduledCeiling(cfg Config, texts []string, ceiling int) error {
	est, err := EstimateCostUSD(texts, cfg.Devices, cfg.SERPDepth, cfg.ScheduleInterval)
	if err != nil {
		return err
	}
	if est.EstimatedCostCredits > ceiling {
		return fmt.Errorf("%w: a scheduled check of %d keywords would cost up to %d credits, above the %d-credit ceiling",
			domain.ErrValidation, len(texts), est.EstimatedCostCredits, ceiling)
	}
	return nil
}

// cachedMetrics reads stored national metrics at $0. City configs skip the lookup
// (keyword_metrics is national-only, A30-5), and a cache failure never blocks the add.
func (s *service) cachedMetrics(ctx context.Context, cfg Config, kws []string) map[string]keywords.CachedKeywordMetric {
	if cfg.LocationName != nil || s.metricsCache == nil {
		return nil
	}
	metrics, err := s.metricsCache.GetCachedKeywordMetrics(ctx, cfg.ProjectID, cfg.LocationCode, cfg.LanguageCode, kws)
	if err != nil {
		s.logger.Warn("rank: cached keyword metrics lookup failed; keywords added without metrics", "config_id", cfg.ID, "error", err)
		return nil
	}
	return metrics
}

// RemoveKeywords deletes tracked keywords; their snapshots survive. Any id outside the
// config gives domain.ErrNotFound and removes nothing.
func (s *service) RemoveKeywords(ctx context.Context, projectID, configID uuid.UUID, keywordIDs []uuid.UUID) (RemoveKeywordsResult, error) {
	ids, err := s.scopedKeywordIDs(ctx, projectID, configID, keywordIDs)
	if err != nil {
		return RemoveKeywordsResult{}, err
	}
	removed, err := s.repo.DeleteKeywords(ctx, configID, ids)
	if err != nil {
		return RemoveKeywordsResult{}, err
	}
	if removed == nil {
		removed = []uuid.UUID{}
	}
	return RemoveKeywordsResult{Removed: len(removed), RemovedIDs: removed}, nil
}

// SetKeywordsPinned pins (at the service clock) or unpins keywords and returns the rows
// changed. Any id outside the config gives domain.ErrNotFound and changes nothing.
func (s *service) SetKeywordsPinned(ctx context.Context, projectID, configID uuid.UUID, keywordIDs []uuid.UUID, pinned bool) (int, error) {
	ids, err := s.scopedKeywordIDs(ctx, projectID, configID, keywordIDs)
	if err != nil {
		return 0, err
	}
	var at *time.Time
	if pinned {
		at = ptr(s.now())
	}
	return s.repo.SetKeywordsPinned(ctx, configID, ids, at)
}

// RefreshMetrics refreshes keyword metrics through the budget-guarded metrics service
// in the config's market (city configs pass their location name) and stores them on
// the tracked keywords.
func (s *service) RefreshMetrics(ctx context.Context, projectID, configID uuid.UUID, req RefreshMetricsRequest) (RefreshMetricsResult, error) {
	cfg, err := s.repo.GetConfig(ctx, projectID, configID)
	if err != nil {
		return RefreshMetricsResult{}, err
	}
	var tracked []Keyword
	if len(req.KeywordIDs) == 0 {
		tracked, err = s.repo.ListKeywords(ctx, configID)
	} else {
		tracked, err = s.keywordsInConfig(ctx, configID, req.KeywordIDs)
	}
	if err != nil || len(tracked) == 0 {
		return RefreshMetricsResult{}, err
	}
	if s.metrics == nil {
		return RefreshMetricsResult{}, fmt.Errorf("%w: keyword metrics are not configured", domain.ErrExternalNotConfigured)
	}

	texts := make([]string, len(tracked))
	for i, k := range tracked {
		texts[i] = k.Keyword
	}
	in := keywords.GetKeywordMetricsInput{
		ProjectID:    projectID,
		Keywords:     texts,
		LocationCode: &cfg.LocationCode,
		LanguageCode: &cfg.LanguageCode,
		MaxCostUSD:   req.MaxCostUSD,
	}
	if cfg.LocationName != nil {
		in.LocationName = *cfg.LocationName
	}
	res, err := s.metrics.GetKeywordMetrics(external.WithProjectID(ctx, projectID), in)
	if err != nil {
		return RefreshMetricsResult{}, err
	}

	rows := make(map[string]keywords.KeywordResearchRow, len(res.Rows))
	for _, r := range res.Rows {
		rows[keywords.NormalizeKeyword(r.Keyword)] = r
	}
	now := s.now()
	updates := make([]KeywordMetricsUpdate, 0, len(tracked))
	for _, k := range tracked {
		r, ok := rows[keywords.NormalizeKeyword(k.Keyword)]
		if !ok {
			continue
		}
		updates = append(updates, KeywordMetricsUpdate{
			KeywordID: k.ID, SearchVolume: r.SearchVolume, KeywordDifficulty: r.KeywordDifficulty, CPC: r.CPC, FetchedAt: now,
		})
	}
	updated := 0
	if len(updates) > 0 {
		if updated, err = s.repo.UpdateKeywordMetrics(ctx, configID, updates); err != nil {
			return RefreshMetricsResult{}, err
		}
	}
	return RefreshMetricsResult{Updated: updated, Missing: len(tracked) - len(updates), Degraded: res.Degraded}, nil
}

// scopedKeywordIDs checks the config's project scope and that every id belongs to it,
// returning the deduped ids.
func (s *service) scopedKeywordIDs(ctx context.Context, projectID, configID uuid.UUID, keywordIDs []uuid.UUID) ([]uuid.UUID, error) {
	if _, err := s.repo.GetConfig(ctx, projectID, configID); err != nil {
		return nil, err
	}
	found, err := s.keywordsInConfig(ctx, configID, keywordIDs)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(found))
	for i, k := range found {
		ids[i] = k.ID
	}
	return ids, nil
}

// keywordsInConfig loads the listed keywords, giving domain.ErrNotFound unless every
// (deduped) id belongs to configID.
func (s *service) keywordsInConfig(ctx context.Context, configID uuid.UUID, keywordIDs []uuid.UUID) ([]Keyword, error) {
	ids := slices.Compact(slices.SortedFunc(slices.Values(keywordIDs), func(a, b uuid.UUID) int {
		return slices.Compare(a[:], b[:])
	}))
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: keyword_ids must not be empty", domain.ErrValidation)
	}
	found, err := s.repo.GetKeywordsByIDs(ctx, configID, ids)
	if err != nil {
		return nil, err
	}
	if len(found) != len(ids) {
		return nil, fmt.Errorf("%w: %d of %d keyword(s) not found in this rank tracker", domain.ErrNotFound, len(ids)-len(found), len(ids))
	}
	return found, nil
}
