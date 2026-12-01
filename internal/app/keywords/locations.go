package keywords

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
	"golang.org/x/text/unicode/norm"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

const (
	// SerpLocationsCacheNamespace is the canonical filecache namespace for sub-country SERP locations.
	SerpLocationsCacheNamespace = "serp-locations"
	// SerpLocationsCacheVersion is the schema version for cached serp-locations payloads.
	SerpLocationsCacheVersion = 1
	// SerpLocationsCacheTTL is the 30-day cache lifetime for serp-locations entries.
	SerpLocationsCacheTTL = 30 * 24 * time.Hour

	serpLocationsFetchTimeout = 60 * time.Second
	minLocationSearchRunes    = 1
	maxLocationSearchRunes    = 120
	maxRankedLocations        = 50
)

// SerpLocationEntry represents one allowed sub-country SERP location option.
type SerpLocationEntry struct {
	LocationCode int    `json:"location_code"`
	LocationName string `json:"location_name"`
	LocationType string `json:"location_type"`
	DisplayLabel string `json:"display_label"`
}

// SERPLocationsFetcher retrieves the raw sub-country SERP location rows for a 2-letter lowercase ISO country.
type SERPLocationsFetcher interface {
	FetchSERPLocations(ctx context.Context, isoCountry string) ([]external.SERPLocationRow, error)
}

// allowedSerpLocationTypeRank maps the 5 allowed sub-country location types to their
// deterministic ranking weights (Spec §4.3.A).
var allowedSerpLocationTypeRank = map[string]int{
	"City":         0,
	"Municipality": 1,
	"County":       3,
	"Region":       4,
	"DMA Region":   6,
}

// subCountryAbbreviations maps lowercase ISO country codes to state/province/territory
// abbreviation tables expanded ONLY on query token index > 0 (Spec §4.3.A).
var subCountryAbbreviations = map[string]map[string]string{
	// 50 US states + District of Columbia = 51 entries.
	"us": {
		"al": "alabama",
		"ak": "alaska",
		"az": "arizona",
		"ar": "arkansas",
		"ca": "california",
		"co": "colorado",
		"ct": "connecticut",
		"de": "delaware",
		"dc": "district of columbia",
		"fl": "florida",
		"ga": "georgia",
		"hi": "hawaii",
		"id": "idaho",
		"il": "illinois",
		"in": "indiana",
		"ia": "iowa",
		"ks": "kansas",
		"ky": "kentucky",
		"la": "louisiana",
		"me": "maine",
		"md": "maryland",
		"ma": "massachusetts",
		"mi": "michigan",
		"mn": "minnesota",
		"ms": "mississippi",
		"mo": "missouri",
		"mt": "montana",
		"ne": "nebraska",
		"nv": "nevada",
		"nh": "new hampshire",
		"nj": "new jersey",
		"nm": "new mexico",
		"ny": "new york",
		"nc": "north carolina",
		"nd": "north dakota",
		"oh": "ohio",
		"ok": "oklahoma",
		"or": "oregon",
		"pa": "pennsylvania",
		"ri": "rhode island",
		"sc": "south carolina",
		"sd": "south dakota",
		"tn": "tennessee",
		"tx": "texas",
		"ut": "utah",
		"vt": "vermont",
		"va": "virginia",
		"wa": "washington",
		"wv": "west virginia",
		"wi": "wisconsin",
		"wy": "wyoming",
	},
	// 10 Canadian provinces + 3 territories = 13 entries.
	"ca": {
		"ab": "alberta",
		"bc": "british columbia",
		"mb": "manitoba",
		"nb": "new brunswick",
		"nl": "newfoundland and labrador",
		"ns": "nova scotia",
		"nt": "northwest territories",
		"nu": "nunavut",
		"on": "ontario",
		"pe": "prince edward island",
		"qc": "quebec",
		"sk": "saskatchewan",
		"yt": "yukon",
	},
	// 6 Australian states + 2 territories = 8 entries.
	"au": {
		"act": "australian capital territory",
		"nsw": "new south wales",
		"nt":  "northern territory",
		"qld": "queensland",
		"sa":  "south australia",
		"tas": "tasmania",
		"vic": "victoria",
		"wa":  "western australia",
	},
}

// LocationCatalog serves cached, filtered, and searchable sub-country SERP locations
// per country market with in-process singleflight coalescing.
type LocationCatalog struct {
	fetcher SERPLocationsFetcher
	cache   *filecache.Store
	sf      singleflight.Group
}

// NewLocationCatalog constructs a LocationCatalog backed by fetcher and an optional filecache Store.
func NewLocationCatalog(fetcher SERPLocationsFetcher, cache *filecache.Store) *LocationCatalog {
	return &LocationCatalog{
		fetcher: fetcher,
		cache:   cache,
	}
}

func serpLocationsCacheKey(isoCountry string) string {
	b, _ := json.Marshal(struct {
		ISOCountry string `json:"iso_country"`
	}{
		ISOCountry: isoCountry,
	})
	return string(b)
}

func formatDisplayLabel(locationName string) string {
	parts := strings.Split(locationName, ",")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return strings.Join(cleaned, ", ")
}

func filterSerpLocations(rows []external.SERPLocationRow) []SerpLocationEntry {
	entries := make([]SerpLocationEntry, 0, len(rows))
	for _, row := range rows {
		if _, allowed := allowedSerpLocationTypeRank[row.LocationType]; !allowed {
			continue
		}
		locName := domain.SanitizeNUL(row.LocationName)
		if strings.TrimSpace(locName) == "" {
			continue
		}
		entries = append(entries, SerpLocationEntry{
			LocationCode: row.LocationCode,
			LocationName: locName,
			LocationType: row.LocationType,
			DisplayLabel: formatDisplayLabel(locName),
		})
	}
	return entries
}

// ListLocationsForCountry returns all allowed sub-country SERP locations for locationCode,
// reading from the 30-day serp-locations filecache and coalescing concurrent misses via singleflight.
func (c *LocationCatalog) ListLocationsForCountry(ctx context.Context, locationCode int) ([]SerpLocationEntry, error) {
	if c == nil {
		return nil, fmt.Errorf("%w: location catalog is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if locationCode <= 0 {
		return nil, fmt.Errorf("%w: location_code must be positive, got %d", domain.ErrValidation, locationCode)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	isoCountry := GetISOCountryCode(locationCode)
	cacheKey := serpLocationsCacheKey(isoCountry)

	if c.cache != nil {
		var cached []SerpLocationEntry
		hit, err := c.cache.Get(SerpLocationsCacheNamespace, cacheKey, SerpLocationsCacheVersion, &cached)
		if err == nil && hit {
			if cached == nil {
				return []SerpLocationEntry{}, nil
			}
			return slices.Clone(cached), nil
		}
	}

	ch := c.sf.DoChan(isoCountry, func() (any, error) {
		if c.cache != nil {
			var cached []SerpLocationEntry
			hit, err := c.cache.Get(SerpLocationsCacheNamespace, cacheKey, SerpLocationsCacheVersion, &cached)
			if err == nil && hit {
				if cached == nil {
					return []SerpLocationEntry{}, nil
				}
				return cached, nil
			}
		}

		if c.fetcher == nil {
			return nil, fmt.Errorf("%w: SERP locations fetcher is not configured", domain.ErrExternalNotConfigured)
		}

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serpLocationsFetchTimeout)
		defer cancel()

		rows, fetchErr := c.fetcher.FetchSERPLocations(fetchCtx, isoCountry)
		if fetchErr != nil {
			return nil, fetchErr
		}
		entries := filterSerpLocations(rows)

		if c.cache != nil {
			if setErr := c.cache.Set(
				SerpLocationsCacheNamespace,
				cacheKey,
				SerpLocationsCacheVersion,
				SerpLocationsCacheTTL,
				entries,
			); setErr != nil {
				slog.Warn("write serp-locations filecache entry failed", "iso_country", isoCountry, "error", setErr)
			}
		}
		return entries, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		entries, _ := res.Val.([]SerpLocationEntry)
		if entries == nil {
			return []SerpLocationEntry{}, nil
		}
		return slices.Clone(entries), nil
	}
}

// AssertLocalResearchLocation validates that locationName exactly matches an allowed sub-country
// entry for locationCode, failing with domain.ErrUnknownLocation before any paid call on miss.
func (c *LocationCatalog) AssertLocalResearchLocation(ctx context.Context, locationCode int, locationName string) (SerpLocationEntry, error) {
	if strings.TrimSpace(locationName) == "" {
		return SerpLocationEntry{}, fmt.Errorf("%w: location_name must not be empty", domain.ErrUnknownLocation)
	}
	entries, err := c.ListLocationsForCountry(ctx, locationCode)
	if err != nil {
		return SerpLocationEntry{}, err
	}
	for _, entry := range entries {
		if entry.LocationName == locationName {
			return entry, nil
		}
	}
	return SerpLocationEntry{}, fmt.Errorf(
		"%w: unknown local research location %q for market %d",
		domain.ErrUnknownLocation,
		domain.SanitizeNUL(locationName),
		locationCode,
	)
}

// SearchLocations validates query length (1..120 runes), loads the cached sub-country catalog
// for locationCode, and returns up to 50 NFD-ranked matches.
func (c *LocationCatalog) SearchLocations(ctx context.Context, locationCode int, query string) ([]SerpLocationEntry, error) {
	trimmed := strings.TrimSpace(query)
	n := utf8.RuneCountInString(trimmed)
	if n < minLocationSearchRunes || n > maxLocationSearchRunes {
		return nil, fmt.Errorf(
			"%w: location search query must be between %d and %d characters",
			domain.ErrValidation,
			minLocationSearchRunes,
			maxLocationSearchRunes,
		)
	}
	entries, err := c.ListLocationsForCountry(ctx, locationCode)
	if err != nil {
		return nil, err
	}
	return RankSerpLocations(trimmed, entries, GetISOCountryCode(locationCode)), nil
}

// foldLocationText performs Unicode NFD decomposition, strips combining nonspacing marks (Mn),
// lowercases, and collapses runs of whitespace to a single ASCII space.
func foldLocationText(s string) string {
	decomposed := norm.NFD.String(s)
	var b strings.Builder
	b.Grow(len(decomposed))
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func locationTypeRank(locationType string) int {
	if rank, ok := allowedSerpLocationTypeRank[locationType]; ok {
		return rank
	}
	return 7
}

// RankSerpLocations filters and ranks sub-country locations against query using Unicode NFD
// diacritic folding, trailing-token (index > 0) US/CA/AU state/province abbreviation expansion,
// primary-place score tiers (0..3), locationTypeRank tie-breaking, and a 50-result cap.
func RankSerpLocations(query string, locations []SerpLocationEntry, isoCountry string) []SerpLocationEntry {
	foldedQuery := foldLocationText(query)
	if foldedQuery == "" {
		return []SerpLocationEntry{}
	}

	rawTokens := strings.FieldsFunc(foldedQuery, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
	if len(rawTokens) == 0 {
		return []SerpLocationEntry{}
	}

	abbrMap := subCountryAbbreviations[strings.ToLower(strings.TrimSpace(isoCountry))]
	tokens := make([]string, len(rawTokens))
	for i, tok := range rawTokens {
		if i > 0 && abbrMap != nil {
			if expanded, ok := abbrMap[tok]; ok {
				tokens[i] = expanded
				continue
			}
		}
		tokens[i] = tok
	}
	phrase := strings.Join(tokens, " ")

	type scoredEntry struct {
		entry    SerpLocationEntry
		folded   string
		score    int
		typeRank int
	}

	matches := make([]scoredEntry, 0)
	for _, loc := range locations {
		folded := foldLocationText(loc.LocationName)
		allMatched := true
		for _, tok := range tokens {
			if !strings.Contains(folded, tok) {
				allMatched = false
				break
			}
		}
		if !allMatched {
			continue
		}

		place := folded
		if idx := strings.IndexByte(folded, ','); idx >= 0 {
			place = strings.TrimSpace(folded[:idx])
		}

		score := 3
		switch {
		case place == phrase:
			score = 0
		case place == tokens[0]:
			score = 1
		case strings.HasPrefix(place, tokens[0]):
			score = 2
		}

		matches = append(matches, scoredEntry{
			entry:    loc,
			folded:   folded,
			score:    score,
			typeRank: locationTypeRank(loc.LocationType),
		})
	}

	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score < matches[j].score
		}
		if matches[i].typeRank != matches[j].typeRank {
			return matches[i].typeRank < matches[j].typeRank
		}
		if matches[i].folded != matches[j].folded {
			return matches[i].folded < matches[j].folded
		}
		return matches[i].entry.LocationCode < matches[j].entry.LocationCode
	})

	limit := len(matches)
	if limit > maxRankedLocations {
		limit = maxRankedLocations
	}
	out := make([]SerpLocationEntry, limit)
	for i := 0; i < limit; i++ {
		out[i] = matches[i].entry
	}
	return out
}

// ListCountries verifies that projectID belongs to an active project and returns all 211 supported
// keyword research country markets with their provider routing and language metadata.
func (s *Service) ListCountries(ctx context.Context, projectID uuid.UUID) ([]CountryInfo, error) {
	if s == nil || s.projects == nil {
		return nil, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if _, err := s.projects.Get(ctx, projectID, false); err != nil {
		return nil, err
	}
	return Markets(), nil
}

// SearchLocations verifies that projectID belongs to an active project, resolves locationCode
// (falling back to the project's default LocationCode when nil), and returns up to 50 ranked
// sub-country SERP locations matching query from the free 30-day cached catalog.
func (s *Service) SearchLocations(ctx context.Context, projectID uuid.UUID, locationCode *int, query string) ([]SerpLocationEntry, error) {
	if s == nil || s.projects == nil {
		return nil, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return nil, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if locationCode != nil && *locationCode <= 0 {
		return nil, fmt.Errorf("%w: location_code must be positive, got %d", domain.ErrValidation, *locationCode)
	}

	project, err := s.projects.Get(ctx, projectID, false)
	if err != nil {
		return nil, err
	}

	locCode := project.LocationCode
	if locCode <= 0 {
		locCode = projects.DefaultLocationCode
	}
	if locationCode != nil {
		locCode = *locationCode
	}
	if _, ok := marketByCode[locCode]; !ok {
		return nil, fmt.Errorf("%w: unsupported location_code %d", domain.ErrValidation, locCode)
	}

	trimmed := strings.TrimSpace(query)
	n := utf8.RuneCountInString(trimmed)
	if n < minLocationSearchRunes || n > maxLocationSearchRunes {
		return nil, fmt.Errorf(
			"%w: location search query must be between %d and %d characters",
			domain.ErrValidation,
			minLocationSearchRunes,
			maxLocationSearchRunes,
		)
	}
	if s.locations == nil {
		return nil, fmt.Errorf("%w: SERP locations catalog is not configured", domain.ErrExternalNotConfigured)
	}
	return s.locations.SearchLocations(ctx, locCode, trimmed)
}
