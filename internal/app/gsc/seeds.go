package gsc

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
)

// Seed extraction bounds (Spec 4.5). A row's rank is its position rounded half
// away from zero, so 6.5 is rank 7 and 20.5 is rank 21.
const (
	// SeedRowLimit is the exact rowLimit of the seed Search Analytics query.
	SeedRowLimit = 1000
	// SeedsPerBand is how many seeds each band keeps.
	SeedsPerBand = 3
	// SeedTopThreeMinRank and SeedTopThreeMaxRank bound close_to_top_three.
	SeedTopThreeMinRank = 4
	SeedTopThreeMaxRank = 6
	// SeedPageOneMinRank and SeedPageOneMaxRank bound close_to_page_one.
	SeedPageOneMinRank = 11
	SeedPageOneMaxRank = 20
)

// Seed is one free striking-distance seed keyword with its best page.
type Seed struct {
	Keyword     string                    `json:"keyword"`
	Reason      keywords.SuggestionReason `json:"reason"`
	Page        string                    `json:"page"`
	Position    float64                   `json:"position"`
	Impressions int64                     `json:"impressions"`
	Clicks      int64                     `json:"clicks"`
}

// SeedsResult is an ExtractSeeds result over the last 28 days.
type SeedsResult struct {
	SiteURL   string        `json:"site_url"`
	DateRange DateRangeInfo `json:"date_range"`
	Seeds     []Seed        `json:"seeds"`
}

// seedBand is one rank band of Spec 4.5 step 5.
type seedBand struct {
	reason   keywords.SuggestionReason
	min, max int
}

// seedBands lists the bands in precedence order: a keyword claimed by an
// earlier band is skipped by later ones.
var seedBands = []seedBand{
	{reason: keywords.SuggestionCloseToTopThree, min: SeedTopThreeMinRank, max: SeedTopThreeMaxRank},
	{reason: keywords.SuggestionCloseToPageOne, min: SeedPageOneMinRank, max: SeedPageOneMaxRank},
}

// SelectSeeds applies Spec 4.5 steps 2-6 to ["query","page"] rows: it keeps
// each query's best page (BestPagePerQuery), drops queries longer than
// keywords.MaxSeedWords words, sorts by impressions descending (query
// ascending on ties), and takes the top SeedsPerBand distinct normalized
// keywords of each band, close_to_top_three first. A keyword already taken by
// close_to_top_three is never repeated as close_to_page_one. The result is
// never nil.
func SelectSeeds(rows []Row) []Seed {
	candidates := []QueryPageRow{}
	for _, r := range BestPagePerQuery(rows) {
		if n := len(strings.Fields(r.Query)); n > 0 && n <= keywords.MaxSeedWords {
			candidates = append(candidates, r)
		}
	}
	slices.SortStableFunc(candidates, func(a, b QueryPageRow) int {
		if c := cmp.Compare(b.Impressions, a.Impressions); c != 0 {
			return c
		}
		return cmp.Compare(a.Query, b.Query)
	})

	out := []Seed{}
	taken := map[string]bool{}
	for _, band := range seedBands {
		kept := 0
		for _, r := range candidates {
			if kept == SeedsPerBand {
				break
			}
			rank := int(math.Round(r.Position))
			if rank < band.min || rank > band.max {
				continue
			}
			kw := normalizeSeedKeyword(r.Query)
			if taken[kw] {
				continue
			}
			taken[kw] = true
			kept++
			out = append(out, Seed{
				Keyword:     kw,
				Reason:      band.reason,
				Page:        r.Page,
				Position:    r.Position,
				Impressions: r.Impressions,
				Clicks:      r.Clicks,
			})
		}
	}
	return out
}

// normalizeSeedKeyword lowercases a query and collapses its whitespace.
func normalizeSeedKeyword(q string) string {
	return strings.ToLower(strings.Join(strings.Fields(domain.SanitizeNUL(q)), " "))
}

// ExtractSeeds mines free striking-distance seeds from the bound site's last
// 28 days of web ["query","page"] rows (Spec 4.5). It sends exactly
// SeedRowLimit rows through the shared analytics cache (never the +1 probe)
// and caches the selection in gsc_seeds for six hours under the window's end
// date; refresh bypasses both caches. Errors: domain.ErrNotConnected,
// domain.ErrPropertyNotSelected, or a *google.APIError for upstream failures.
func (s *Service) ExtractSeeds(ctx context.Context, projectID uuid.UUID, refresh bool) (SeedsResult, error) {
	req, err := ValidatePerformanceRequest(PerformanceRequest{
		Type:       TypeWeb,
		DateRange:  PresetLast28Days,
		Dimensions: []string{DimensionQuery, DimensionPage},
		RowLimit:   SeedRowLimit,
		Refresh:    refresh,
	}, HardRowLimit)
	if err != nil {
		return SeedsResult{}, err
	}
	window, err := ResolveDateRange(s.today(), req.DateRange, "", "")
	if err != nil {
		return SeedsResult{}, err
	}
	b, err := s.boundSite(ctx, projectID)
	if err != nil {
		return SeedsResult{}, err
	}

	end := window.EndDate.Format(dateLayout)
	key := versionedPrefix(b) + ":end:" + end
	if !refresh {
		var cached SeedsResult
		if s.cacheGet(ctx, NamespaceSeeds, key, &cached) {
			if cached.Seeds == nil {
				cached.Seeds = []Seed{}
			}
			return cached, nil
		}
	}

	rows, _, err := s.fetchRows(ctx, b, req, window)
	if err != nil {
		return SeedsResult{}, err
	}
	out := SeedsResult{
		SiteURL: b.siteURL,
		DateRange: DateRangeInfo{
			Preset:    window.Preset,
			StartDate: window.StartDate.Format(dateLayout),
			EndDate:   end,
		},
		Seeds: SelectSeeds(rows),
	}
	s.cacheSet(ctx, NamespaceSeeds, key, seedsCacheTTL, out)
	return out, nil
}

// SeedSourceAdapter feeds ExtractSeeds into keywords.Service as its
// GSCSeedSource (Spec 4.5 step 7).
type SeedSourceAdapter struct {
	svc *Service
}

var _ keywords.GSCSeedSource = (*SeedSourceAdapter)(nil)

// NewSeedSourceAdapter wraps svc as a keywords.GSCSeedSource.
func NewSeedSourceAdapter(svc *Service) *SeedSourceAdapter {
	return &SeedSourceAdapter{svc: svc}
}

// ListStrikingDistanceSeeds returns the bound site's seeds with connected
// true. A project that is unconnected or unbound, or whose connection needs a
// reconnect, has the API disabled or lost access to the site, returns
// (nil, false, nil) so suggestions degrade to site and topic seeds. Any other
// failure returns (nil, false, err).
func (a *SeedSourceAdapter) ListStrikingDistanceSeeds(ctx context.Context, projectID uuid.UUID) ([]keywords.SuggestedKeyword, bool, error) {
	res, err := a.svc.ExtractSeeds(ctx, projectID, false)
	switch {
	case err == nil:
	case errors.Is(err, domain.ErrNotConnected),
		errors.Is(err, domain.ErrPropertyNotSelected),
		errors.Is(err, domain.ErrRequiresReconnect),
		errors.Is(err, domain.ErrAPIDisabled),
		errors.Is(err, domain.ErrSiteInaccessible):
		return nil, false, nil
	default:
		return nil, false, err
	}
	seeds := make([]keywords.SuggestedKeyword, 0, len(res.Seeds))
	for _, seed := range res.Seeds {
		seeds = append(seeds, keywords.SuggestedKeyword{Keyword: seed.Keyword, Reason: seed.Reason})
	}
	return seeds, true, nil
}
