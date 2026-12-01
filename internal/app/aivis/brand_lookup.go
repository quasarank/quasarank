package aivis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

const (
	// CacheNamespaceBrandLookup is the filecache namespace for 24-hour Brand Lookup responses.
	CacheNamespaceBrandLookup = "aivis-brand-lookup"

	// BrandLookupCacheSchemaVersion is the canonical v1 schema version for Brand Lookup cache entries.
	BrandLookupCacheSchemaVersion = 1

	// BrandLookupCacheTTL is the 24-hour TTL for Brand Lookup cached results.
	BrandLookupCacheTTL = 24 * time.Hour

	// BrandLookupMaxQueryRunes caps the trimmed rune length of the lookup query and each competitor.
	BrandLookupMaxQueryRunes = 250

	// BrandLookupMaxCompetitors caps the maximum number of competitors compared in Brand Lookup.
	BrandLookupMaxCompetitors = 5

	// BrandLookupTopPagesCap caps the number of top cited pages returned per platform.
	BrandLookupTopPagesCap = 10

	// BrandLookupTopQueriesCap caps the number of top queries returned per platform.
	BrandLookupTopQueriesCap = 25

	// ResearchScopeSubdomains matches the target host (including www.) and any subdomain.
	ResearchScopeSubdomains = "subdomains"

	// ResearchScopeDomain matches only the exact target host (including www.), excluding subdomains.
	ResearchScopeDomain = "domain"

	// ResearchScopeSubfolder matches the exact host and URL paths at or beneath a non-root path prefix.
	ResearchScopeSubfolder = "subfolder"

	// ResearchScopeExactURL matches the exact host and exact normalized non-root URL path.
	ResearchScopeExactURL = "exact_url"

	brandLookupTargetTypeDomain  = "domain"
	brandLookupTargetTypeKeyword = "keyword"

	brandLookupPlatformChatGPT     = "chat_gpt"
	brandLookupPlatformGoogle      = "google"
	brandLookupChatGPTLocationCode = 2840
	brandLookupChatGPTLanguageCode = "en"

	brandLookupAggregatedListLimit   = 20
	brandLookupTopPagesItemsLimit    = 10
	brandLookupTopPagesInternalLimit = 5
	brandLookupMentionsSearchLimit   = 100
	brandLookupCrossInternalLimit    = 5

	brandLookupAnswerSnippetMaxRunes = 300
	brandLookupMaxMentionedBrands    = 15

	// Conservative pre-flight unit costs matching internal/infra/external/pricing.go verbatim:
	//   ai.mentions_aggregated       = $0.101
	//   ai.mentions_top_pages        = $0.101
	//   ai.mentions_search (100)     = $0.10 + 100 * $0.001 = $0.20
	//   ai.mentions_cross_aggregated = $0.101
	// Per platform without competitors: $0.402 -> 2 platforms = $0.804
	// Per platform with competitors:    $0.503 -> 2 platforms = $1.006
	brandLookupAggregatedCostUSD      = 0.101
	brandLookupTopPagesCostUSD        = 0.101
	brandLookupMentionsSearchCostUSD  = 0.20
	brandLookupCrossAggregatedCostUSD = 0.101

	brandLookupChatGPTNonUSScopeNote = "ChatGPT LLM Mentions are US-English (location 2840, en) only and are excluded from non-US combined totals and Share of Voice."
)

// DetectedTarget represents a Brand Lookup query or competitor classified as either "domain" or "keyword".
type DetectedTarget struct {
	Type  string `json:"type"`
	Value string `json:"value"`
	Raw   string `json:"raw"`
}

// ResearchTarget holds the canonicalized 4-scope domain or URL filter for Brand Lookup.
type ResearchTarget struct {
	Hostname          string `json:"hostname"`
	Scope             string `json:"scope"`
	Path              string `json:"path,omitempty"`
	IncludeSubdomains bool   `json:"include_subdomains"`
	DisplayTarget     string `json:"display_target"`
}

// BrandLookupInput carries caller parameters for a stateless Brand Lookup execution.
type BrandLookupInput struct {
	Query        string   `json:"query"`
	Competitors  []string `json:"competitors,omitempty"`
	Scope        string   `json:"scope,omitempty"`
	EstimateOnly bool     `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64 `json:"max_cost_usd,omitempty"`
}

// BrandLookupTopPage represents one safe, normalized top cited page returned for a platform.
type BrandLookupTopPage struct {
	URL           string   `json:"url"`
	Domain        string   `json:"domain"`
	Title         *string  `json:"title,omitempty"`
	Mentions      int      `json:"mentions"`
	SamplePrompts []string `json:"sample_prompts"`
}

// BrandLookupQuerySource holds one sanitized safe http(s) cited source on a BrandLookupTopQuery.
type BrandLookupQuerySource struct {
	URL    string  `json:"url"`
	Domain string  `json:"domain"`
	Title  *string `json:"title,omitempty"`
}

// BrandLookupTopQuery represents one ranked AI query with strictly zero fabricated volume fields.
type BrandLookupTopQuery struct {
	Question        string                   `json:"question"`
	AnswerSnippet   string                   `json:"answer_snippet,omitempty"`
	Platform        string                   `json:"platform"`
	Sources         []BrandLookupQuerySource `json:"sources"`
	MentionedBrands []string                 `json:"mentioned_brands"`
}

// BrandLookupPlatformResult holds isolated AI-search visibility results for one platform ("chat_gpt" or "google").
type BrandLookupPlatformResult struct {
	Platform         string                `json:"platform"`
	LocationCode     int                   `json:"location_code"`
	LanguageCode     string                `json:"language_code"`
	Mentions         *int                  `json:"mentions"`
	IncludedInTotals bool                  `json:"included_in_totals"`
	ScopeNote        string                `json:"scope_note,omitempty"`
	TopPages         []BrandLookupTopPage  `json:"top_pages"`
	TopQueries       []BrandLookupTopQuery `json:"top_queries"`
	Error            string                `json:"error,omitempty"`
}

// SOVBrandInput carries one seeded brand's aggregated mention count (nil = no data, 0 = known zero)
// for Share of Voice computation.
type SOVBrandInput struct {
	Label    string
	Target   string
	IsTarget bool
	Mentions *int
}

// ShareOfVoiceEntry holds one brand's Share of Voice row distinguishing nil ("no data") from known 0.
type ShareOfVoiceEntry struct {
	Label    string   `json:"label"`
	Target   string   `json:"target"`
	IsTarget bool     `json:"is_target"`
	Mentions *int     `json:"mentions"`
	SharePct *float64 `json:"share_pct"`
}

// BrandLookupResult carries the stateless Brand Lookup overview across ChatGPT and Google AI Overviews.
// Fabricated ai_search_volume and monthly_volume metrics are omitted by contract.
type BrandLookupResult struct {
	Query                    string                      `json:"query"`
	TargetType               string                      `json:"target_type"`
	TargetValue              string                      `json:"target_value"`
	Scope                    string                      `json:"scope,omitempty"`
	DisplayTarget            string                      `json:"display_target"`
	Competitors              []string                    `json:"competitors"`
	LocationCode             int                         `json:"location_code"`
	LanguageCode             string                      `json:"language_code"`
	TotalMentions            *int                        `json:"total_mentions"`
	HasData                  bool                        `json:"has_data"`
	AggregatesAreDomainLevel bool                        `json:"aggregates_are_domain_level"`
	PerPlatform              []BrandLookupPlatformResult `json:"per_platform"`
	ShareOfVoice             []ShareOfVoiceEntry         `json:"share_of_voice"`
	FetchedAt                time.Time                   `json:"fetched_at"`
}

// BrandLookupResponse wraps BrandLookupResult with cache-hit and pre-flight cost estimate metadata.
type BrandLookupResponse struct {
	Result           BrandLookupResult `json:"result"`
	CacheHit         bool              `json:"cache_hit"`
	EstimatedCostUSD float64           `json:"estimated_cost_usd"`
}

// BrandLookupOptions wires decoupled consumer ports, filecache, and clock for BrandLookup.
type BrandLookupOptions struct {
	Projects   ProjectContextReader
	DataForSEO DataForSEOAIClient
	Budget     BudgetChecker
	Cache      *filecache.Store
	Now        func() time.Time
}

// BrandLookup orchestrates stateless AI-search Brand Lookup across ChatGPT and Google AI Overviews
// with 4-scope domain/URL filtering, competitor Share of Voice, and 24-hour local file caching.
type BrandLookup struct {
	projects ProjectContextReader
	dfs      DataForSEOAIClient
	budget   BudgetChecker
	cache    *filecache.Store
	now      func() time.Time
}

// NewBrandLookup constructs a BrandLookup engine from decoupled consumer ports.
func NewBrandLookup(opts BrandLookupOptions) *BrandLookup {
	return &BrandLookup{
		projects: opts.Projects,
		dfs:      opts.DataForSEO,
		budget:   opts.Budget,
		cache:    opts.Cache,
		now:      opts.Now,
	}
}

// --- Pure exported helpers ---

// DetectTarget classifies raw as a "domain" if it is non-empty, contains no whitespace,
// contains ".", and passes projects.NormalizeDomain (including Mozilla Public Suffix List
// validation so localhost, IP literals, and fake TLDs classify as "keyword"); otherwise "keyword".
func DetectTarget(raw string) DetectedTarget {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
	if trimmed == "" {
		return DetectedTarget{Type: brandLookupTargetTypeKeyword, Value: "", Raw: ""}
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) < 0 && strings.Contains(trimmed, ".") {
		if normDomain, err := projects.NormalizeDomain(trimmed); err == nil && normDomain != "" {
			return DetectedTarget{
				Type:  brandLookupTargetTypeDomain,
				Value: normDomain,
				Raw:   trimmed,
			}
		}
	}
	return DetectedTarget{
		Type:  brandLookupTargetTypeKeyword,
		Value: trimmed,
		Raw:   trimmed,
	}
}

// ParseResearchTarget parses a domain or URL target into one of the four canonical research scopes
// ("subdomains", "domain", "subfolder", "exact_url"). Bare domains default to "subdomains";
// domains with a non-root path default to "subfolder". Explicit "subfolder" or "exact_url" on a
// bare domain or root-only path returns domain.ErrValidation.
func ParseResearchTarget(raw, requestedScope string) (*ResearchTarget, error) {
	trimmedRaw := strings.TrimSpace(domain.SanitizeNUL(raw))
	scope, hasScope, err := parseResearchScope(requestedScope)
	if err != nil {
		return nil, err
	}

	detected := DetectTarget(trimmedRaw)
	if detected.Type != brandLookupTargetTypeDomain {
		return nil, fmt.Errorf("%w: target %q is not a valid domain", domain.ErrValidation, trimmedRaw)
	}
	hostname := detected.Value

	candidate := trimmedRaw
	if !strings.Contains(trimmedRaw, "://") {
		candidate = "https://" + trimmedRaw
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid domain URL %q", domain.ErrValidation, trimmedRaw)
	}
	normPath := normalizeURLPath(u)

	if !hasScope {
		if normPath != "" {
			scope = ResearchScopeSubfolder
		} else {
			scope = ResearchScopeSubdomains
		}
	}

	switch scope {
	case ResearchScopeSubdomains:
		return &ResearchTarget{
			Hostname:          hostname,
			Scope:             ResearchScopeSubdomains,
			Path:              "",
			IncludeSubdomains: true,
			DisplayTarget:     hostname,
		}, nil
	case ResearchScopeDomain:
		return &ResearchTarget{
			Hostname:          hostname,
			Scope:             ResearchScopeDomain,
			Path:              "",
			IncludeSubdomains: false,
			DisplayTarget:     hostname,
		}, nil
	case ResearchScopeSubfolder:
		if normPath == "" {
			return nil, fmt.Errorf("%w: subfolder scope requires a non-root URL path", domain.ErrValidation)
		}
		return &ResearchTarget{
			Hostname:          hostname,
			Scope:             ResearchScopeSubfolder,
			Path:              normPath,
			IncludeSubdomains: false,
			DisplayTarget:     hostname + normPath,
		}, nil
	case ResearchScopeExactURL:
		if normPath == "" {
			return nil, fmt.Errorf("%w: exact_url scope requires a non-root URL path", domain.ErrValidation)
		}
		return &ResearchTarget{
			Hostname:          hostname,
			Scope:             ResearchScopeExactURL,
			Path:              normPath,
			IncludeSubdomains: false,
			DisplayTarget:     hostname + normPath,
		}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported research scope %q", domain.ErrValidation, scope)
	}
}

// URLMatchesResearchTarget reports whether rawURL is a safe http(s) URL (without userinfo)
// matching target's hostname and 4-scope rules:
//   - subdomains: exact host (ignoring leading www.) or any strict subdomain (never evil<host>).
//   - domain: exact host (ignoring leading www.) only.
//   - subfolder: exact host (ignoring leading www.) and normalized path equal to target.Path or starting with target.Path + "/".
//   - exact_url: exact host (ignoring leading www.) and normalized path equal to target.Path (ignoring trailing slash).
func URLMatchesResearchTarget(rawURL string, target *ResearchTarget) bool {
	if target == nil {
		return false
	}
	targetHost := normalizeScopeHost(target.Hostname)
	if targetHost == "" {
		return false
	}

	raw := strings.TrimSpace(domain.SanitizeNUL(rawURL))
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	candHost := normalizeScopeHost(u.Hostname())
	if candHost == "" {
		return false
	}

	switch target.Scope {
	case ResearchScopeSubdomains:
		return candHost == targetHost || strings.HasSuffix(candHost, "."+targetHost)
	case ResearchScopeDomain:
		return candHost == targetHost
	case ResearchScopeSubfolder:
		if candHost != targetHost {
			return false
		}
		targetPath := normalizeTargetPathString(target.Path)
		candPath := normalizeURLPath(u)
		if targetPath == "" || candPath == "" {
			return false
		}
		lp := strings.ToLower(candPath)
		tp := strings.ToLower(targetPath)
		return lp == tp || strings.HasPrefix(lp, tp+"/")
	case ResearchScopeExactURL:
		if candHost != targetHost {
			return false
		}
		targetPath := normalizeTargetPathString(target.Path)
		if targetPath == "" {
			return false
		}
		candPath := normalizeURLPath(u)
		return strings.EqualFold(candPath, targetPath)
	default:
		return false
	}
}

// ComputeShareOfVoice computes deterministic Share of Voice leaderboard entries across all
// seeded brands. Brands with nil Mentions ("no data") are excluded from the denominator and
// receive SharePct = nil; brands with Mentions = 0 are included in the denominator and receive
// SharePct = 0.0 when denominator > 0 (or SharePct = nil when denominator == 0).
func ComputeShareOfVoice(brands []SOVBrandInput) []ShareOfVoiceEntry {
	if len(brands) == 0 {
		return []ShareOfVoiceEntry{}
	}

	denominator := 0
	for _, b := range brands {
		if b.Mentions != nil {
			if m := *b.Mentions; m > 0 {
				denominator += m
			}
		}
	}

	entries := make([]ShareOfVoiceEntry, 0, len(brands))
	for _, b := range brands {
		var mentionsPtr *int
		var sharePtr *float64
		if b.Mentions != nil {
			m := *b.Mentions
			if m < 0 {
				m = 0
			}
			mentionsPtr = &m
			if denominator > 0 {
				pct := round2((float64(m) / float64(denominator)) * 100.0)
				sharePtr = &pct
			}
		}
		entries = append(entries, ShareOfVoiceEntry{
			Label:    strings.TrimSpace(domain.SanitizeNUL(b.Label)),
			Target:   strings.TrimSpace(domain.SanitizeNUL(b.Target)),
			IsTarget: b.IsTarget,
			Mentions: mentionsPtr,
			SharePct: sharePtr,
		})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		aHas := a.Mentions != nil
		bHas := b.Mentions != nil
		if aHas != bHas {
			return aHas
		}
		if aHas && bHas && *a.Mentions != *b.Mentions {
			return *a.Mentions > *b.Mentions
		}
		if a.IsTarget != b.IsTarget {
			return a.IsTarget
		}
		at := strings.ToLower(a.Target)
		bt := strings.ToLower(b.Target)
		if at != bt {
			return at < bt
		}
		return strings.ToLower(a.Label) < strings.ToLower(b.Label)
	})

	return entries
}

// --- Service method ---

type brandLookupPlatformPlan struct {
	index            int
	platform         string
	locationCode     int
	languageCode     string
	includedInTotals bool
	scopeNote        string
}

type brandLookupPlatformOutcome struct {
	agg      AggregatedTotal
	aggErr   error
	pages    []TopPagesItem
	pagesErr error
	mentions []MentionItem
	msErr    error
	cross    []CrossAggregatedItem
	crossErr error
}

// Lookup executes stateless Brand Lookup across ChatGPT (US-en) and Google AI Overviews (project market)
// with 4-scope domain/URL post-filtering, sorted competitor 24h file caching, Share of Voice comparison,
// strict omission of fabricated AI search volume, and cache-write protection against partial failures.
func (s *BrandLookup) Lookup(
	ctx context.Context,
	projectID uuid.UUID,
	in BrandLookupInput,
) (BrandLookupResponse, error) {
	if s == nil || s.projects == nil {
		return BrandLookupResponse{}, fmt.Errorf("%w: BrandLookup service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if projectID == uuid.Nil {
		return BrandLookupResponse{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if err := validateOptionalResearchMaxCost(in.MaxCostUSD); err != nil {
		return BrandLookupResponse{}, err
	}

	trimmedQuery := strings.TrimSpace(domain.SanitizeNUL(in.Query))
	queryRunes := utf8.RuneCountInString(trimmedQuery)
	if queryRunes < 1 || queryRunes > BrandLookupMaxQueryRunes {
		return BrandLookupResponse{}, fmt.Errorf("%w: query must be between 1 and %d characters", domain.ErrValidation, BrandLookupMaxQueryRunes)
	}

	detected := DetectTarget(trimmedQuery)
	trimmedScope := strings.TrimSpace(domain.SanitizeNUL(in.Scope))

	var (
		researchTarget           *ResearchTarget
		scopeStr                 string
		displayTarget            string
		aggregatesAreDomainLevel bool
	)
	if detected.Type == brandLookupTargetTypeKeyword {
		if trimmedScope != "" {
			return BrandLookupResponse{}, fmt.Errorf("%w: scope applies only to domain lookups", domain.ErrValidation)
		}
		displayTarget = detected.Value
	} else {
		rt, err := ParseResearchTarget(trimmedQuery, trimmedScope)
		if err != nil {
			return BrandLookupResponse{}, err
		}
		researchTarget = rt
		scopeStr = rt.Scope
		displayTarget = rt.DisplayTarget
		aggregatesAreDomainLevel = isURLResearchScope(rt)
	}

	canonicalComps, sortedLowerComps, err := canonicalizeBrandCompetitors(in.Competitors, detected.Value)
	if err != nil {
		return BrandLookupResponse{}, err
	}
	competitorValues := make([]string, len(canonicalComps))
	for i, c := range canonicalComps {
		competitorValues[i] = c.Value
	}

	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return BrandLookupResponse{}, err
	}
	locationCode := project.LocationCode
	if locationCode <= 0 {
		locationCode = projects.DefaultLocationCode
	}
	languageCode := strings.TrimSpace(domain.SanitizeNUL(project.DefaultLanguage))
	if languageCode == "" {
		languageCode = projects.DefaultLanguage
	}

	cacheKey := buildBrandLookupCacheKey(
		projectID,
		detected,
		sortedLowerComps,
		locationCode,
		languageCode,
		researchTarget,
	)

	// Probe 24h filecache before dry-run estimation or provider/budget checks.
	if s.cache != nil {
		var cached BrandLookupResult
		if hit, cacheErr := s.cache.Get(CacheNamespaceBrandLookup, cacheKey, BrandLookupCacheSchemaVersion, &cached); cacheErr == nil && hit {
			normalizeBrandLookupResult(&cached)
			return BrandLookupResponse{
				Result:           cached,
				CacheHit:         true,
				EstimatedCostUSD: 0,
			}, nil
		}
	}

	hasCompetitors := len(canonicalComps) > 0
	plannedCostUSD := estimateBrandLookupCostUSD(hasCompetitors)

	if in.EstimateOnly {
		return BrandLookupResponse{
			Result: BrandLookupResult{
				Query:                    trimmedQuery,
				TargetType:               detected.Type,
				TargetValue:              detected.Value,
				Scope:                    scopeStr,
				DisplayTarget:            displayTarget,
				Competitors:              competitorValues,
				LocationCode:             locationCode,
				LanguageCode:             languageCode,
				TotalMentions:            nil,
				HasData:                  false,
				AggregatesAreDomainLevel: aggregatesAreDomainLevel,
				PerPlatform:              []BrandLookupPlatformResult{},
				ShareOfVoice:             []ShareOfVoiceEntry{},
				FetchedAt:                s.nowUTC(),
			},
			CacheHit:         false,
			EstimatedCostUSD: plannedCostUSD,
		}, nil
	}

	if s.dfs == nil || !s.dfs.IsConfigured(ctx) {
		return BrandLookupResponse{}, ErrProviderNotConfigured("DataForSEO credentials are not configured")
	}
	if err := s.checkBrandLookupBudget(ctx, projectID, plannedCostUSD, in.MaxCostUSD); err != nil {
		return BrandLookupResponse{}, err
	}

	includeChatGPT := locationCode == brandLookupChatGPTLocationCode &&
		strings.HasPrefix(strings.ToLower(languageCode), "en")
	chatGPTScopeNote := ""
	if !includeChatGPT {
		chatGPTScopeNote = brandLookupChatGPTNonUSScopeNote
	}

	plans := []brandLookupPlatformPlan{
		{
			index:            0,
			platform:         brandLookupPlatformChatGPT,
			locationCode:     brandLookupChatGPTLocationCode,
			languageCode:     brandLookupChatGPTLanguageCode,
			includedInTotals: includeChatGPT,
			scopeNote:        chatGPTScopeNote,
		},
		{
			index:            1,
			platform:         brandLookupPlatformGoogle,
			locationCode:     locationCode,
			languageCode:     languageCode,
			includedInTotals: true,
			scopeNote:        "",
		},
	}

	includeSubdomains := researchTarget == nil || researchTarget.Scope == ResearchScopeSubdomains
	outcomes := make([]brandLookupPlatformOutcome, len(plans))

	var wg sync.WaitGroup
	for i := range plans {
		plan := plans[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			outcomes[plan.index] = s.executePlatformLookup(
				ctx,
				projectID,
				plan,
				detected,
				canonicalComps,
				includeSubdomains,
			)
		}()
	}
	wg.Wait()

	// Inspect abort errors (context cancellation, budget, auth, balance, config, DB) deterministically.
	if ctx.Err() != nil {
		return BrandLookupResponse{}, ctx.Err()
	}
	for i := range plans {
		if abortErr := firstBrandLookupAbortError(ctx, outcomes[i]); abortErr != nil {
			return BrandLookupResponse{}, abortErr
		}
	}

	allSubCallsSucceeded := true
	perPlatform := make([]BrandLookupPlatformResult, len(plans))

	var (
		totalMentionsSum int
		hasTotalMentions bool
	)

	// Seed Share of Voice accumulator up front so omitted/no-data competitors remain present with nil Mentions.
	type sovAccum struct {
		label    string
		target   string
		key      string
		isTarget bool
		mentions int
		hasData  bool
	}
	var (
		sovList  []*sovAccum
		sovByKey map[string]*sovAccum
	)
	if hasCompetitors {
		sovList = make([]*sovAccum, 0, 1+len(canonicalComps))
		sovByKey = make(map[string]*sovAccum, 1+len(canonicalComps))

		targetKey := strings.ToLower(detected.Value)
		targetAcc := &sovAccum{
			label:    detected.Value,
			target:   detected.Value,
			key:      targetKey,
			isTarget: true,
		}
		sovList = append(sovList, targetAcc)
		sovByKey[targetKey] = targetAcc

		for _, comp := range canonicalComps {
			k := strings.ToLower(comp.Value)
			acc := &sovAccum{
				label:    comp.Value,
				target:   comp.Value,
				key:      k,
				isTarget: false,
			}
			sovList = append(sovList, acc)
			sovByKey[k] = acc
		}
	}

	for i, plan := range plans {
		out := outcomes[i]
		var platformErrs []string
		recordSubErr := func(err error) {
			if err == nil {
				return
			}
			allSubCallsSucceeded = false
			msg := brandLookupErrorMessage(err)
			if msg != "" && !slices.Contains(platformErrs, msg) {
				platformErrs = append(platformErrs, msg)
			}
		}

		recordSubErr(out.aggErr)
		recordSubErr(out.pagesErr)
		recordSubErr(out.msErr)
		if hasCompetitors {
			recordSubErr(out.crossErr)
		}

		var mentionsPtr *int
		if out.aggErr == nil && out.agg.HasData {
			m := out.agg.Mentions
			if m < 0 {
				m = 0
			}
			mentionsPtr = &m
			if plan.includedInTotals {
				totalMentionsSum += m
				hasTotalMentions = true
			}
		}

		topPages := shapeBrandLookupTopPages(out.pages, researchTarget)
		topQueries := shapeBrandLookupTopQueries(out.mentions, plan.platform, researchTarget)

		if hasCompetitors && out.crossErr == nil && plan.includedInTotals {
			for _, item := range out.cross {
				if !item.HasData {
					continue
				}
				k := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(item.Key)))
				acc, ok := sovByKey[k]
				if !ok {
					continue
				}
				m := item.Mentions
				if m < 0 {
					m = 0
				}
				acc.mentions += m
				acc.hasData = true
			}
		}

		perPlatform[i] = BrandLookupPlatformResult{
			Platform:         plan.platform,
			LocationCode:     plan.locationCode,
			LanguageCode:     plan.languageCode,
			Mentions:         mentionsPtr,
			IncludedInTotals: plan.includedInTotals,
			ScopeNote:        plan.scopeNote,
			TopPages:         topPages,
			TopQueries:       topQueries,
			Error:            strings.Join(platformErrs, "; "),
		}
	}

	var totalMentionsPtr *int
	if hasTotalMentions {
		v := totalMentionsSum
		totalMentionsPtr = &v
	}

	shareOfVoice := []ShareOfVoiceEntry{}
	if hasCompetitors {
		sovInputs := make([]SOVBrandInput, len(sovList))
		for i, acc := range sovList {
			var mPtr *int
			if acc.hasData {
				v := acc.mentions
				mPtr = &v
			}
			sovInputs[i] = SOVBrandInput{
				Label:    acc.label,
				Target:   acc.target,
				IsTarget: acc.isTarget,
				Mentions: mPtr,
			}
		}
		shareOfVoice = ComputeShareOfVoice(sovInputs)
	}

	hasData := brandLookupHasData(perPlatform, shareOfVoice)

	result := BrandLookupResult{
		Query:                    trimmedQuery,
		TargetType:               detected.Type,
		TargetValue:              detected.Value,
		Scope:                    scopeStr,
		DisplayTarget:            displayTarget,
		Competitors:              competitorValues,
		LocationCode:             locationCode,
		LanguageCode:             languageCode,
		TotalMentions:            totalMentionsPtr,
		HasData:                  hasData,
		AggregatesAreDomainLevel: aggregatesAreDomainLevel,
		PerPlatform:              perPlatform,
		ShareOfVoice:             shareOfVoice,
		FetchedAt:                s.nowUTC(),
	}

	// Strict cache-write guard: persist ONLY when every sub-call succeeded AND result has data.
	if s.cache != nil && allSubCallsSucceeded && result.HasData {
		if setErr := s.cache.Set(CacheNamespaceBrandLookup, cacheKey, BrandLookupCacheSchemaVersion, BrandLookupCacheTTL, result); setErr != nil {
			slog.Warn("aivis: write brand lookup filecache failed", "error", setErr)
		}
	}

	return BrandLookupResponse{
		Result:           result,
		CacheHit:         false,
		EstimatedCostUSD: plannedCostUSD,
	}, nil
}

// --- Internal helpers ---

func (s *BrandLookup) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *BrandLookup) checkBrandLookupBudget(ctx context.Context, projectID uuid.UUID, ceilingUSD float64, callerMaxCostUSD *float64) error {
	if callerMaxCostUSD != nil && round6(ceilingUSD) > round6(*callerMaxCostUSD) {
		return ErrCostLimitExceeded(
			fmt.Sprintf("estimated brand lookup cost $%.6f exceeds max_cost_usd $%.6f", ceilingUSD, *callerMaxCostUSD),
		)
	}
	if s.budget != nil {
		if err := s.budget.CheckBudget(ctx, projectID, ceilingUSD, callerMaxCostUSD); err != nil {
			return wrapBudgetError(err)
		}
	}
	return nil
}

func (s *BrandLookup) executePlatformLookup(
	ctx context.Context,
	projectID uuid.UUID,
	plan brandLookupPlatformPlan,
	detected DetectedTarget,
	competitors []DetectedTarget,
	includeSubdomains bool,
) brandLookupPlatformOutcome {
	var (
		out brandLookupPlatformOutcome
		wg  sync.WaitGroup
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		agg, _, err := s.dfs.AggregatedMetrics(ctx, AggregatedMetricsReq{
			ProjectID:         projectID,
			Platform:          plan.platform,
			Target:            []MentionsTarget{buildBrandMentionsTarget(detected, includeSubdomains)},
			LocationCode:      plan.locationCode,
			LanguageCode:      plan.languageCode,
			InternalListLimit: brandLookupAggregatedListLimit,
		})
		out.agg = agg
		out.aggErr = err
	}()

	go func() {
		defer wg.Done()
		pages, _, err := s.dfs.TopPages(ctx, TopPagesReq{
			ProjectID:         projectID,
			Platform:          plan.platform,
			Target:            []MentionsTarget{buildBrandMentionsTarget(detected, includeSubdomains)},
			LocationCode:      plan.locationCode,
			LanguageCode:      plan.languageCode,
			LinksScope:        "sources",
			ItemsListLimit:    brandLookupTopPagesItemsLimit,
			InternalListLimit: brandLookupTopPagesInternalLimit,
		})
		out.pages = pages
		out.pagesErr = err
	}()

	go func() {
		defer wg.Done()
		items, _, err := s.dfs.MentionsSearch(ctx, MentionsSearchReq{
			ProjectID:    projectID,
			Platform:     plan.platform,
			Target:       []MentionsTarget{buildBrandMentionsTarget(detected, includeSubdomains)},
			LocationCode: plan.locationCode,
			LanguageCode: plan.languageCode,
			Limit:        brandLookupMentionsSearchLimit,
			OrderBy:      []string{"ai_search_volume,desc"},
		})
		out.mentions = items
		out.msErr = err
	}()

	if len(competitors) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cross, _, err := s.dfs.CrossAggregatedMetrics(ctx, CrossAggregatedReq{
				ProjectID:         projectID,
				Platform:          plan.platform,
				AggregationKeys:   buildCrossAggregationKeys(detected, competitors, includeSubdomains),
				LocationCode:      plan.locationCode,
				LanguageCode:      plan.languageCode,
				InternalListLimit: brandLookupCrossInternalLimit,
			})
			out.cross = cross
			out.crossErr = err
		}()
	}

	wg.Wait()
	return out
}

func buildBrandMentionsTarget(target DetectedTarget, includeSubdomains bool) MentionsTarget {
	if target.Type == brandLookupTargetTypeDomain {
		inc := includeSubdomains
		return MentionsTarget{
			Domain:            target.Value,
			IncludeSubdomains: &inc,
		}
	}
	matchType := "word_match"
	if len(strings.Fields(target.Value)) <= 3 {
		matchType = "partial_match"
	}
	return MentionsTarget{
		Keyword:     target.Value,
		SearchScope: []string{"question", "answer"},
		MatchType:   matchType,
	}
}

func buildCrossAggregationKeys(
	target DetectedTarget,
	competitors []DetectedTarget,
	includeSubdomains bool,
) map[string][]MentionsTarget {
	keys := make(map[string][]MentionsTarget, 1+len(competitors))
	keys[strings.ToLower(target.Value)] = []MentionsTarget{buildBrandMentionsTarget(target, includeSubdomains)}
	for _, comp := range competitors {
		keys[strings.ToLower(comp.Value)] = []MentionsTarget{buildBrandMentionsTarget(comp, includeSubdomains)}
	}
	return keys
}

func estimateBrandLookupCostUSD(hasCompetitors bool) float64 {
	perPlatform := brandLookupAggregatedCostUSD + brandLookupTopPagesCostUSD + brandLookupMentionsSearchCostUSD
	if hasCompetitors {
		perPlatform += brandLookupCrossAggregatedCostUSD
	}
	return round6(2 * perPlatform)
}

func buildBrandLookupCacheKey(
	projectID uuid.UUID,
	detected DetectedTarget,
	sortedLowerComps []string,
	locationCode int,
	languageCode string,
	researchTarget *ResearchTarget,
) string {
	scopeVal := "none"
	pathVal := ""
	if researchTarget != nil {
		scopeVal = researchTarget.Scope
		if isURLResearchScope(researchTarget) {
			pathVal = strings.ToLower(researchTarget.Path)
		}
	}
	return fmt.Sprintf(
		"v1:project:%s:type:%s:target:%s:comp:%s:loc:%d:lang:%s:scope:%s:path:%s",
		projectID.String(),
		detected.Type,
		strings.ToLower(detected.Value),
		strings.Join(sortedLowerComps, "|"),
		locationCode,
		strings.ToLower(languageCode),
		scopeVal,
		pathVal,
	)
}

func canonicalizeBrandCompetitors(raw []string, targetValue string) ([]DetectedTarget, []string, error) {
	if len(raw) > BrandLookupMaxCompetitors {
		return nil, nil, fmt.Errorf("%w: competitors cannot exceed %d entries", domain.ErrValidation, BrandLookupMaxCompetitors)
	}
	if len(raw) == 0 {
		return []DetectedTarget{}, []string{}, nil
	}

	seen := map[string]struct{}{
		strings.ToLower(targetValue): {},
	}
	deduped := make([]DetectedTarget, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(domain.SanitizeNUL(entry))
		n := utf8.RuneCountInString(trimmed)
		if n < 1 || n > BrandLookupMaxQueryRunes {
			return nil, nil, fmt.Errorf("%w: each competitor must be between 1 and %d characters", domain.ErrValidation, BrandLookupMaxQueryRunes)
		}
		d := DetectTarget(trimmed)
		lower := strings.ToLower(d.Value)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		deduped = append(deduped, d)
	}

	sort.SliceStable(deduped, func(i, j int) bool {
		return strings.ToLower(deduped[i].Value) < strings.ToLower(deduped[j].Value)
	})

	sortedLower := make([]string, len(deduped))
	for i, d := range deduped {
		sortedLower[i] = strings.ToLower(d.Value)
	}
	slices.Sort(sortedLower)

	return deduped, sortedLower, nil
}

func shapeBrandLookupTopPages(items []TopPagesItem, target *ResearchTarget) []BrandLookupTopPage {
	if len(items) == 0 {
		return []BrandLookupTopPage{}
	}
	urlScoped := isURLResearchScope(target)

	out := make([]BrandLookupTopPage, 0, min(len(items), BrandLookupTopPagesCap))
	seen := make(map[string]int, len(items))
	for _, item := range items {
		normSources := NormalizeCitations([]RawCitation{{
			URL:    item.URL,
			Title:  item.Title,
			Origin: SourceOriginReference,
		}})
		if len(normSources) == 0 {
			continue
		}
		src := normSources[0]
		if urlScoped && !URLMatchesResearchTarget(src.URL, target) {
			continue
		}

		mentions := item.Mentions
		if mentions < 0 {
			mentions = 0
		}
		prompts := sanitizeBrandLookupStringList(item.SamplePrompts, 0)

		if idx, exists := seen[src.URL]; exists {
			if out[idx].Title == nil && src.Title != nil {
				out[idx].Title = cloneStrPtr(src.Title)
			}
			if mentions > out[idx].Mentions {
				out[idx].Mentions = mentions
			}
			if len(prompts) > 0 {
				out[idx].SamplePrompts = sanitizeBrandLookupStringList(append(out[idx].SamplePrompts, prompts...), 0)
			}
			continue
		}

		seen[src.URL] = len(out)
		out = append(out, BrandLookupTopPage{
			URL:           src.URL,
			Domain:        src.Domain,
			Title:         cloneStrPtr(src.Title),
			Mentions:      mentions,
			SamplePrompts: prompts,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Mentions != out[j].Mentions {
			return out[i].Mentions > out[j].Mentions
		}
		return out[i].URL < out[j].URL
	})
	if len(out) > BrandLookupTopPagesCap {
		out = out[:BrandLookupTopPagesCap]
	}
	return out
}

func shapeBrandLookupTopQueries(items []MentionItem, platform string, target *ResearchTarget) []BrandLookupTopQuery {
	if len(items) == 0 {
		return []BrandLookupTopQuery{}
	}
	urlScoped := isURLResearchScope(target)

	type rankedQuery struct {
		volume int
		query  BrandLookupTopQuery
	}
	ranked := make([]rankedQuery, 0, len(items))

	for _, item := range items {
		question := strings.TrimSpace(domain.SanitizeNUL(item.Question))
		if question == "" {
			continue
		}

		normSources := NormalizeCitations(item.Sources)
		if urlScoped {
			matchedAny := false
			for _, src := range normSources {
				if URLMatchesResearchTarget(src.URL, target) {
					matchedAny = true
					break
				}
			}
			if !matchedAny {
				continue
			}
		}

		sources := make([]BrandLookupQuerySource, 0, len(normSources))
		for _, src := range normSources {
			sources = append(sources, BrandLookupQuerySource{
				URL:    src.URL,
				Domain: src.Domain,
				Title:  cloneStrPtr(src.Title),
			})
		}

		answerSnippet := truncateRunes(
			strings.TrimSpace(MarkdownToText(domain.SanitizeNUL(item.Answer))),
			brandLookupAnswerSnippetMaxRunes,
		)
		mentionedBrands := sanitizeBrandLookupStringList(item.BrandEntities, brandLookupMaxMentionedBrands)

		vol := item.AISearchVolume
		if vol < 0 {
			vol = 0
		}
		ranked = append(ranked, rankedQuery{
			volume: vol,
			query: BrandLookupTopQuery{
				Question:        question,
				AnswerSnippet:   answerSnippet,
				Platform:        platform,
				Sources:         sources,
				MentionedBrands: mentionedBrands,
			},
		})
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].volume != ranked[j].volume {
			return ranked[i].volume > ranked[j].volume
		}
		return ranked[i].query.Question < ranked[j].query.Question
	})

	limit := min(len(ranked), BrandLookupTopQueriesCap)
	out := make([]BrandLookupTopQuery, limit)
	for i := range limit {
		out[i] = ranked[i].query
	}
	return out
}

func sanitizeBrandLookupStringList(raw []string, capLimit int) []string {
	if len(raw) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		if capLimit > 0 && len(out) >= capLimit {
			break
		}
		cleaned := strings.TrimSpace(domain.SanitizeNUL(entry))
		if cleaned == "" {
			continue
		}
		key := strings.ToLower(cleaned)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cleaned)
	}
	return out
}

func brandLookupHasData(perPlatform []BrandLookupPlatformResult, sov []ShareOfVoiceEntry) bool {
	for _, p := range perPlatform {
		if (p.Mentions != nil && *p.Mentions > 0) || len(p.TopPages) > 0 || len(p.TopQueries) > 0 {
			return true
		}
	}
	for _, entry := range sov {
		if entry.Mentions != nil && *entry.Mentions > 0 {
			return true
		}
	}
	return false
}

func normalizeBrandLookupResult(res *BrandLookupResult) {
	if res == nil {
		return
	}
	if res.Competitors == nil {
		res.Competitors = []string{}
	}
	if res.ShareOfVoice == nil {
		res.ShareOfVoice = []ShareOfVoiceEntry{}
	}
	if res.PerPlatform == nil {
		res.PerPlatform = []BrandLookupPlatformResult{}
	}
	for i := range res.PerPlatform {
		p := &res.PerPlatform[i]
		if p.TopPages == nil {
			p.TopPages = []BrandLookupTopPage{}
		}
		for j := range p.TopPages {
			if p.TopPages[j].SamplePrompts == nil {
				p.TopPages[j].SamplePrompts = []string{}
			}
		}
		if p.TopQueries == nil {
			p.TopQueries = []BrandLookupTopQuery{}
		}
		for j := range p.TopQueries {
			if p.TopQueries[j].Sources == nil {
				p.TopQueries[j].Sources = []BrandLookupQuerySource{}
			}
			if p.TopQueries[j].MentionedBrands == nil {
				p.TopQueries[j].MentionedBrands = []string{}
			}
		}
	}
}

func firstBrandLookupAbortError(ctx context.Context, out brandLookupPlatformOutcome) error {
	for _, err := range []error{out.aggErr, out.pagesErr, out.msErr, out.crossErr} {
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isBrandLookupAbortError(err) {
			return mapExternalError(err)
		}
	}
	return nil
}

func isBrandLookupAbortError(err error) bool {
	if err == nil {
		return false
	}
	var aiErr *AiVisibilityError
	if errors.As(err, &aiErr) {
		switch aiErr.Code {
		case CodeCostLimitExceeded, CodeProviderNotConfigured:
			return true
		}
	}
	return errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrExternalNotConfigured) ||
		errors.Is(err, domain.ErrExternalAuth) ||
		errors.Is(err, domain.ErrExternalBalance) ||
		errors.Is(err, domain.ErrDatabase)
}

func brandLookupErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(domain.SanitizeNUL(domain.UserMessage(err)))
	if msg == "" {
		return "upstream brand lookup request failed"
	}
	return msg
}

func parseResearchScope(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
	if trimmed == "" {
		return "", false, nil
	}
	switch strings.ToLower(trimmed) {
	case ResearchScopeSubdomains:
		return ResearchScopeSubdomains, true, nil
	case ResearchScopeDomain:
		return ResearchScopeDomain, true, nil
	case ResearchScopeSubfolder:
		return ResearchScopeSubfolder, true, nil
	case ResearchScopeExactURL:
		return ResearchScopeExactURL, true, nil
	default:
		return "", false, fmt.Errorf("%w: unsupported research scope %q (allowed: subdomains, domain, subfolder, exact_url)", domain.ErrValidation, trimmed)
	}
}

func isURLResearchScope(target *ResearchTarget) bool {
	return target != nil && (target.Scope == ResearchScopeSubfolder || target.Scope == ResearchScopeExactURL)
}

func normalizeScopeHost(rawHost string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(rawHost))), ".")
	h = strings.TrimPrefix(h, "www.")
	h = strings.TrimSuffix(h, ".")
	return h
}

func normalizeURLPath(u *url.URL) string {
	if u == nil {
		return ""
	}
	return normalizeTargetPathString(u.EscapedPath())
}

func normalizeTargetPathString(rawPath string) string {
	p := strings.TrimSpace(domain.SanitizeNUL(rawPath))
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == "/" {
		return ""
	}
	return strings.TrimRight(cleaned, "/")
}

func round2(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}
