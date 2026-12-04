package mcptransport

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/quasarank/quasarank/internal/app/domainintel"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// DomainSerpToolDeps are the services behind the remaining 6 Group 3
// domain_serp tools (completing Group 3 8/8 alongside BacklinksToolDeps).
// Nil services are allowed for listing; handlers require their backing service.
type DomainSerpToolDeps struct {
	DomainIntel *domainintel.Service
	Locations   *keywords.LocationCatalog
}

const (
	maxDomainTargetRunes            = 2048
	maxSerpQueriesPerCall           = 10
	maxSerpQueryKeywordRunes        = 255
	maxSerpQueryLocationRunes       = 200
	maxSerpLocationQueryRunes       = 100
	maxCompetitorKeywordsPerCall    = 100
	maxCompetitorKeywordRunes       = 120
	maxCompetitorResultTypes        = 4
	maxCompetitorExcludeDomains     = 50
	maxCompetitorExcludeDomainRunes = 255
	maxCompetitorLimit              = 100
	maxCompetitorOffset             = 1000
)

var (
	isoCountryCodePattern = regexp.MustCompile(`^[A-Za-z]{2}$`)
	domainIntelScopes     = []string{"subdomains", "domain", "subfolder", "exact_url", "url"}
	serpDevices           = []string{"desktop", "mobile"}
	serpDepthValues       = []int{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	competitorResultTypes = []string{"organic", "paid", "featured_snippet", "local_pack"}
	competitorSortFields  = []string{"visibility", "traffic_estimate", "avg_position", "keyword_count"}
)

// DomainSerpTools returns the remaining 6 Group 3 domain_serp tool definitions.
// Constructing and listing them never dereferences deps or projects.
func DomainSerpTools(deps DomainSerpToolDeps, projects *projects.Service) []ToolDefinition {
	lookup := projectLookup(projects)
	return []ToolDefinition{
		getDomainOverviewTool(deps, lookup),
		getDomainKeywordSuggestionsTool(deps, lookup),
		getSerpResultsTool(deps, lookup),
		searchSerpLocationsTool(deps),
		findSerpCompetitorsTool(deps, lookup),
		getRankedKeywordsTool(deps, lookup),
	}
}

// ---------------------------------------------------------------------------
// Shared helpers.

func domainPageURL(ctx context.Context, pid string) string {
	return baseURL(ctx) + "/projects/" + pid + "/domain"
}

func domainMeta(ctx context.Context, pid string) map[string]any {
	return map[string]any{"projectId": pid, "url": domainPageURL(ctx, pid)}
}

func domainTargetProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"minLength":   1,
		"maxLength":   maxDomainTargetRunes,
		"description": "Required. Domain, subdomain, subfolder path, or exact page URL to inspect (1-2048 characters).",
	}
}

func domainIntelScopeProperty() map[string]any {
	return enumSchema(
		domainIntelScopes,
		`Optional research scope: "subdomains" (default for bare hosts), "domain" (exact host only), "subfolder" (default for non-root paths), or "exact_url" (single normalized page; alias "url").`,
	)
}

func domainLocationCodeProperty() map[string]any {
	return intSchema(
		"Optional DataForSEO Labs country location code (94 supported markets). Defaults to the project default market (or US 2840 when the project market is Google-Ads-only).",
		1,
	)
}

func domainLanguageCodeProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"minLength":   minLanguageCodeRunes,
		"maxLength":   maxLanguageCodeRunes,
		"description": "Optional language code (2-10 characters). Defaults to the project or country default language.",
	}
}

func validateDomainTarget(issues *InputIssues, raw string) {
	if raw == "" {
		issues.Add("domain", reasonRequired)
		return
	}
	checkRunes(issues, "domain", raw, 1, maxDomainTargetRunes)
}

func checkOptionalBoundedRunes(issues *InputIssues, path string, value *string, minRunes, maxRunes int) {
	if value != nil {
		checkRunes(issues, path, *value, minRunes, maxRunes)
	}
}

func trimStringPtr(s *string) *string {
	if s == nil {
		return nil
	}
	v := strings.TrimSpace(*s)
	return &v
}

func toDomainIntelScopePtr(raw *string) *domainintel.Scope {
	if raw == nil {
		return nil
	}
	sc := domainintel.Scope(*raw)
	return &sc
}

// ---------------------------------------------------------------------------
// Wire DTOs (strict camelCase only; service snake_case tags never reach MCP).

type domainOverviewToolOutput struct {
	Domain          string `json:"domain"`
	DisplayTarget   string `json:"displayTarget"`
	Scope           string `json:"scope"`
	DomainWide      bool   `json:"domainWide"`
	OrganicTraffic  *int64 `json:"organicTraffic"`
	OrganicKeywords *int64 `json:"organicKeywords"`
	HasData         bool   `json:"hasData"`
	FetchedAt       string `json:"fetchedAt"`
	CacheHit        bool   `json:"cacheHit"`
}

type domainSuggestedKeywordDTO struct {
	Keyword           string   `json:"keyword"`
	Rank              *int     `json:"rank"`
	URL               string   `json:"url"`
	RelativeURL       string   `json:"relativeUrl"`
	SearchVolume      *int     `json:"searchVolume"`
	CPC               *float64 `json:"cpc"`
	Competition       *float64 `json:"competition"`
	KeywordDifficulty *int     `json:"keywordDifficulty"`
	Intent            string   `json:"intent"`
	Traffic           *float64 `json:"traffic"`
}

type domainKeywordSuggestionsToolOutput struct {
	Domain        string                      `json:"domain"`
	DisplayTarget string                      `json:"displayTarget"`
	Scope         string                      `json:"scope"`
	Keywords      []domainSuggestedKeywordDTO `json:"keywords"`
	FetchedAt     string                      `json:"fetchedAt"`
	CacheHit      bool                        `json:"cacheHit"`
}

type serpResultRowDTO struct {
	Type         string  `json:"type"`
	Rank         *int    `json:"rank"`
	BestPosition int     `json:"bestPosition"`
	SeenIn       int     `json:"seenIn"`
	Title        string  `json:"title"`
	URL          string  `json:"url"`
	Domain       *string `json:"domain"`
	Description  string  `json:"description"`
}

type serpQueryResultDTO struct {
	Status       string             `json:"status"`
	OK           bool               `json:"ok"`
	Keyword      string             `json:"keyword"`
	Depth        int                `json:"depth"`
	Device       string             `json:"device"`
	LocationCode int                `json:"locationCode"`
	LocationName string             `json:"locationName,omitempty"`
	LanguageCode string             `json:"languageCode"`
	Items        []serpResultRowDTO `json:"items"`
	Reason       string             `json:"reason,omitempty"`
	Error        string             `json:"error,omitempty"`
	CacheHit     bool               `json:"cacheHit"`
}

type getSerpResultsToolOutput struct {
	Results []serpQueryResultDTO `json:"results"`
}

type serpLocationEntryDTO struct {
	LocationCode int    `json:"locationCode"`
	LocationName string `json:"locationName"`
	LocationType string `json:"locationType"`
	DisplayLabel string `json:"displayLabel"`
}

type searchSerpLocationsToolOutput struct {
	Query        string                 `json:"query"`
	CountryCode  string                 `json:"countryCode"`
	LocationCode int                    `json:"locationCode"`
	Locations    []serpLocationEntryDTO `json:"locations"`
}

type serpCompetitorRowDTO struct {
	Domain            string   `json:"domain"`
	KeywordsCount     *int     `json:"keywordsCount"`
	AvgPosition       *float64 `json:"avgPosition"`
	MedianPosition    *float64 `json:"medianPosition"`
	Rating            *int     `json:"rating"`
	Visibility        *float64 `json:"visibility"`
	ETV               *float64 `json:"etv"`
	RelevantSerpItems *int     `json:"relevantSerpItems"`
}

type findSerpCompetitorsToolOutput struct {
	Competitors []serpCompetitorRowDTO `json:"competitors"`
	CacheHit    bool                   `json:"cacheHit"`
}

// ---------------------------------------------------------------------------
// Text formatting.

var (
	domainSuggestedKeywordHeaders = []string{"rank", "keyword", "volume", "kd", "cpc", "traffic", "intent", "relative url"}
	serpResultRowHeaders          = []string{"type", "rank", "best pos", "seen", "domain", "title", "url"}
	serpLocationHeaders           = []string{"location code", "location name", "type", "display label"}
	serpCompetitorHeaders         = []string{"domain", "keywords", "avg pos", "median pos", "visibility", "etv", "serp items"}
)

func formatDomainOverviewText(dto domainOverviewToolOutput) string {
	lines := []string{
		fmt.Sprintf(
			"Domain overview for %s (scope: %s): organic traffic %s, organic keywords %s, hasData=%v, cacheHit=%v.",
			dto.DisplayTarget,
			dto.Scope,
			FormatCell(dto.OrganicTraffic),
			FormatCell(dto.OrganicKeywords),
			dto.HasData,
			dto.CacheHit,
		),
	}
	if dto.DomainWide {
		lines = append(lines, fmt.Sprintf(
			"Note: domainWide is true — domain-wide overview metrics reflect the full domain (%s), not just the narrower %s scope (%s).",
			dto.Domain, dto.Scope, dto.DisplayTarget,
		))
	}
	return strings.Join(lines, "\n")
}

func formatDomainKeywordSuggestionsText(dto domainKeywordSuggestionsToolOutput) string {
	header := fmt.Sprintf(
		"Domain keyword suggestions for %s (scope: %s, %d %s, cacheHit=%v):",
		dto.DisplayTarget,
		dto.Scope,
		len(dto.Keywords),
		plural(len(dto.Keywords), "keyword"),
		dto.CacheHit,
	)
	if len(dto.Keywords) == 0 {
		return header + "\nNo ranked organic keywords returned."
	}
	cells := make([][]string, len(dto.Keywords))
	for i, r := range dto.Keywords {
		cells[i] = []string{
			FormatCell(r.Rank),
			TruncateCell(r.Keyword, 70),
			FormatCell(r.SearchVolume),
			FormatCell(r.KeywordDifficulty),
			FormatCell(r.CPC),
			FormatCell(r.Traffic),
			FormatCell(r.Intent),
			TruncateCell(r.RelativeURL, 70),
		}
	}
	return header + "\n" + FormatTable(domainSuggestedKeywordHeaders, cells)
}

func formatSerpResultsText(dto getSerpResultsToolOutput) string {
	sections := make([]string, 0, len(dto.Results)+1)
	sections = append(sections, fmt.Sprintf("SERP results for %d %s:", len(dto.Results), pluralQuery(len(dto.Results))))
	for _, r := range dto.Results {
		loc := fmt.Sprintf("%d/%s", r.LocationCode, r.LanguageCode)
		if r.LocationName != "" {
			loc += " (" + r.LocationName + ")"
		}
		head := fmt.Sprintf("Query %q (status=%s, device=%s, depth=%d, market=%s, cacheHit=%v):",
			r.Keyword, r.Status, r.Device, r.Depth, loc, r.CacheHit)
		switch r.Status {
		case "failed":
			msg := r.Error
			if msg == "" {
				msg = "SERP query failed"
			}
			sections = append(sections, head+" "+msg)
		case "processing":
			msg := r.Reason
			if msg == "" {
				msg = "SERP reads still processing; retry shortly."
			}
			sections = append(sections, head+" "+msg)
		default:
			if len(r.Items) == 0 {
				sections = append(sections, head+" no SERP items returned.")
				continue
			}
			cells := make([][]string, len(r.Items))
			for i, it := range r.Items {
				cells[i] = []string{
					FormatCell(it.Type),
					FormatCell(it.Rank),
					FormatCell(it.BestPosition),
					FormatCell(it.SeenIn),
					FormatCell(it.Domain),
					TruncateCell(it.Title, 60),
					TruncateCell(it.URL, 80),
				}
			}
			sections = append(sections, head+"\n"+FormatTable(serpResultRowHeaders, cells))
		}
	}
	return strings.Join(sections, "\n\n")
}

func formatSerpLocationsText(dto searchSerpLocationsToolOutput) string {
	noun := "matches"
	if len(dto.Locations) == 1 {
		noun = "match"
	}
	header := fmt.Sprintf(
		"SERP locations for %q in %s (locationCode %d): %d %s.",
		dto.Query,
		dto.CountryCode,
		dto.LocationCode,
		len(dto.Locations),
		noun,
	)
	if len(dto.Locations) == 0 {
		return header + "\nNo matching sub-country SERP locations found."
	}
	cells := make([][]string, len(dto.Locations))
	for i, loc := range dto.Locations {
		cells[i] = []string{
			FormatCell(loc.LocationCode),
			FormatCell(loc.LocationName),
			FormatCell(loc.LocationType),
			FormatCell(loc.DisplayLabel),
		}
	}
	return header + "\n" + FormatTable(serpLocationHeaders, cells)
}

func formatSerpCompetitorsText(dto findSerpCompetitorsToolOutput) string {
	header := fmt.Sprintf(
		"SERP competitors (%d %s, cacheHit=%v):",
		len(dto.Competitors),
		plural(len(dto.Competitors), "domain"),
		dto.CacheHit,
	)
	if len(dto.Competitors) == 0 {
		return header + "\nNo competing domains returned."
	}
	cells := make([][]string, len(dto.Competitors))
	for i, r := range dto.Competitors {
		cells[i] = []string{
			FormatCell(r.Domain),
			FormatCell(r.KeywordsCount),
			FormatCell(r.AvgPosition),
			FormatCell(r.MedianPosition),
			FormatCell(r.Visibility),
			FormatCell(r.ETV),
			FormatCell(r.RelevantSerpItems),
		}
	}
	return header + "\n" + FormatTable(serpCompetitorHeaders, cells)
}

func pluralQuery(n int) string {
	if n == 1 {
		return "query"
	}
	return "queries"
}

// ---------------------------------------------------------------------------
// 1. get_domain_overview

type getDomainOverviewArgs struct {
	ProjectID         string  `json:"projectId"`
	Domain            string  `json:"domain"`
	Scope             *string `json:"scope"`
	IncludeSubdomains *bool   `json:"includeSubdomains"`
	LocationCode      *int    `json:"locationCode"`
	LanguageCode      *string `json:"languageCode"`
}

func getDomainOverviewTool(deps DomainSerpToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "get_domain_overview",
		Title: "Get domain overview",
		Description: "Estimate organic search traffic (ETV) and ranked keyword count for a domain, subdomain, subfolder, or exact URL using DataForSEO Labs (94 supported countries) with a 12-hour hostname-shared cache and USD budget guardrails. " +
			"Narrow scopes (domain, subfolder, exact_url, or alias url) return domainWide: true because domain_rank_overview aggregates full-domain metrics. " +
			"For top organic keywords on the target, use get_domain_keyword_suggestions.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"domain":    domainTargetProperty(),
			"scope":     domainIntelScopeProperty(),
			"includeSubdomains": map[string]any{
				"type":        "boolean",
				"description": "Deprecated fallback when scope is omitted: true uses subdomains (default), false uses exact host domain.",
			},
			"locationCode": domainLocationCodeProperty(),
			"languageCode": domainLanguageCodeProperty(),
		}, "projectId", "domain"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"domain":          map[string]any{"type": "string"},
			"displayTarget":   map[string]any{"type": "string"},
			"scope":           map[string]any{"type": "string"},
			"domainWide":      map[string]any{"type": "boolean"},
			"organicTraffic":  nullableInt(),
			"organicKeywords": nullableInt(),
			"hasData":         map[string]any{"type": "boolean"},
			"fetchedAt":       map[string]any{"type": "string"},
			"cacheHit":        map[string]any{"type": "boolean"},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		WidgetSource:      false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getDomainOverviewArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			validateDomainTarget(&issues, in.Domain)
			checkEnum(&issues, "scope", in.Scope, domainIntelScopes)
			checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			checkOptionalBoundedRunes(&issues, "languageCode", in.LanguageCode, minLanguageCodeRunes, maxLanguageCodeRunes)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.DomainIntel == nil {
				return ToolOutput{}, fmt.Errorf("%w: domain intelligence service is not configured", domain.ErrExternalNotConfigured)
			}

			res, err := deps.DomainIntel.GetOverview(ctx, domainintel.OverviewInput{
				ProjectID:         pid,
				Domain:            in.Domain,
				Scope:             toDomainIntelScopePtr(in.Scope),
				IncludeSubdomains: in.IncludeSubdomains,
				LocationCode:      in.LocationCode,
				LanguageCode:      trimStringPtr(in.LanguageCode),
			})
			if err != nil {
				return ToolOutput{}, err
			}

			dto := domainOverviewToolOutput{
				Domain:          res.Domain,
				DisplayTarget:   res.DisplayTarget,
				Scope:           string(res.Scope),
				DomainWide:      res.DomainWide,
				OrganicTraffic:  res.OrganicTraffic,
				OrganicKeywords: res.OrganicKeywords,
				HasData:         res.HasData,
				FetchedAt:       formatTime(res.FetchedAt),
				CacheHit:        res.CacheHit,
			}
			return ToolOutput{
				Text:              formatDomainOverviewText(dto),
				StructuredContent: dto,
				Meta:              domainMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 2. get_domain_keyword_suggestions

type getDomainKeywordSuggestionsArgs struct {
	ProjectID         string  `json:"projectId"`
	Domain            string  `json:"domain"`
	Scope             *string `json:"scope"`
	IncludeSubdomains *bool   `json:"includeSubdomains"`
	LocationCode      *int    `json:"locationCode"`
	LanguageCode      *string `json:"languageCode"`
}

func getDomainKeywordSuggestionsTool(deps DomainSerpToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "get_domain_keyword_suggestions",
		Title: "Get domain keyword suggestions",
		Description: "Extract up to 100 top organic keywords that a domain, exact host, subfolder, or exact URL currently ranks for, ranked by estimated traffic (ETV), using DataForSEO Labs (94 supported countries) with a 12-hour cache and USD budget guardrails. " +
			"Returns keyword, rank, URL, relativeUrl, searchVolume, cpc, competition, keywordDifficulty, intent, and traffic.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"domain":    domainTargetProperty(),
			"scope":     domainIntelScopeProperty(),
			"includeSubdomains": map[string]any{
				"type":        "boolean",
				"description": "Deprecated fallback when scope is omitted: true uses subdomains (default), false uses exact host domain.",
			},
			"locationCode": domainLocationCodeProperty(),
			"languageCode": domainLanguageCodeProperty(),
		}, "projectId", "domain"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"domain":        map[string]any{"type": "string"},
			"displayTarget": map[string]any{"type": "string"},
			"scope":         map[string]any{"type": "string"},
			"keywords":      looseObjectArray(),
			"fetchedAt":     map[string]any{"type": "string"},
			"cacheHit":      map[string]any{"type": "boolean"},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		WidgetSource:      false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getDomainKeywordSuggestionsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			validateDomainTarget(&issues, in.Domain)
			checkEnum(&issues, "scope", in.Scope, domainIntelScopes)
			checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			checkOptionalBoundedRunes(&issues, "languageCode", in.LanguageCode, minLanguageCodeRunes, maxLanguageCodeRunes)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.DomainIntel == nil {
				return ToolOutput{}, fmt.Errorf("%w: domain intelligence service is not configured", domain.ErrExternalNotConfigured)
			}

			res, err := deps.DomainIntel.GetSuggestedKeywords(ctx, domainintel.SuggestedKeywordsInput{
				ProjectID:         pid,
				Domain:            in.Domain,
				Scope:             toDomainIntelScopePtr(in.Scope),
				IncludeSubdomains: in.IncludeSubdomains,
				LocationCode:      in.LocationCode,
				LanguageCode:      trimStringPtr(in.LanguageCode),
			})
			if err != nil {
				return ToolOutput{}, err
			}

			rows := make([]domainSuggestedKeywordDTO, 0, len(res.Keywords))
			for _, r := range res.Keywords {
				rows = append(rows, domainSuggestedKeywordDTO{
					Keyword:           r.Keyword,
					Rank:              r.Rank,
					URL:               r.URL,
					RelativeURL:       r.RelativeURL,
					SearchVolume:      r.SearchVolume,
					CPC:               r.CPC,
					Competition:       r.Competition,
					KeywordDifficulty: r.KeywordDifficulty,
					Intent:            r.Intent,
					Traffic:           r.Traffic,
				})
			}

			dto := domainKeywordSuggestionsToolOutput{
				Domain:        res.Domain,
				DisplayTarget: res.DisplayTarget,
				Scope:         string(res.Scope),
				Keywords:      rows,
				FetchedAt:     formatTime(res.FetchedAt),
				CacheHit:      res.CacheHit,
			}
			return ToolOutput{
				Text:              formatDomainKeywordSuggestionsText(dto),
				StructuredContent: dto,
				Meta:              domainMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 3. get_serp_results

type serpQueryWireArgs struct {
	Keyword      string  `json:"keyword"`
	LocationCode *int    `json:"locationCode"`
	LocationName *string `json:"locationName"`
	LanguageCode *string `json:"languageCode"`
	Device       *string `json:"device"`
}

type getSerpResultsArgs struct {
	ProjectID string              `json:"projectId"`
	Queries   []serpQueryWireArgs `json:"queries"`
	Depth     *int                `json:"depth"`
	FinalURLs *bool               `json:"finalUrls"`
}

func getSerpResultsTool(deps DomainSerpToolDeps, lookup ProjectGetter) ToolDefinition {
	queryItemSchema := closedOp(map[string]any{
		"keyword": map[string]any{
			"type":        "string",
			"minLength":   1,
			"maxLength":   maxSerpQueryKeywordRunes,
			"description": "Required. Search query keyword (1-255 characters).",
		},
		"locationCode": intSchema("Optional country location code. Defaults to the project default market.", 1),
		"locationName": map[string]any{
			"type":        "string",
			"minLength":   1,
			"maxLength":   maxSerpQueryLocationRunes,
			"description": "Optional exact sub-country location name from search_serp_locations (1-200 characters).",
		},
		"languageCode": map[string]any{
			"type":        "string",
			"minLength":   minLanguageCodeRunes,
			"maxLength":   maxLanguageCodeRunes,
			"description": "Optional SERP language code (2-10 characters). Defaults to the project or country default language.",
		},
		"device": enumSchema(serpDevices, `Optional search device: "desktop" (default) or "mobile".`),
	}, "keyword")

	return ToolDefinition{
		Name:  "get_serp_results",
		Title: "Get SERP results",
		Description: "Fetch live Google SERP results (both organic listings and SERP features such as AI overviews, featured snippets, and people also ask) for 1 to 10 queries with optional per-query market, locationName, language, and device overrides. " +
			"Uses 3-read Reciprocal Rank Fusion over a 12-hour cache with per-query fault isolation and USD budget guardrails; pass finalUrls: true to unwrap Google /goto redirect targets. " +
			"Use search_serp_locations to look up exact sub-country locationName values.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"queries": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxSerpQueriesPerCall,
				"items":       queryItemSchema,
				"description": "Required. 1 to 10 SERP queries to fetch in parallel with per-query fault isolation.",
			},
			"depth": map[string]any{
				"type":        "integer",
				"enum":        []any{10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
				"description": "SERP result depth per query: 10 to 100 in steps of 10 (default 10).",
			},
			"finalUrls": map[string]any{
				"type":        "boolean",
				"description": "When true, resolve Google /goto redirect targets to final destination URLs. Default false.",
			},
		}, "projectId", "queries"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"results": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"status":       map[string]any{"type": "string"},
						"ok":           map[string]any{"type": "boolean"},
						"keyword":      map[string]any{"type": "string"},
						"depth":        map[string]any{"type": "integer"},
						"device":       map[string]any{"type": "string"},
						"locationCode": map[string]any{"type": "integer"},
						"locationName": map[string]any{"type": "string"},
						"languageCode": map[string]any{"type": "string"},
						"items":        looseObjectArray(),
						"reason":       map[string]any{"type": "string"},
						"error":        map[string]any{"type": "string"},
						"cacheHit":     map[string]any{"type": "boolean"},
					},
				},
			},
			"resultId": map[string]any{"type": "string"},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		WidgetSource:      true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getSerpResultsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if checkItemCount(&issues, "queries", len(in.Queries), maxSerpQueriesPerCall) {
				for i, q := range in.Queries {
					base := "queries." + strconv.Itoa(i)
					if q.Keyword == "" {
						issues.Add(base+".keyword", reasonRequired)
					} else {
						checkRunes(&issues, base+".keyword", q.Keyword, 1, maxSerpQueryKeywordRunes)
					}
					checkMinInt(&issues, base+".locationCode", q.LocationCode, 1)
					checkOptionalBoundedRunes(&issues, base+".locationName", q.LocationName, 1, maxSerpQueryLocationRunes)
					checkOptionalBoundedRunes(&issues, base+".languageCode", q.LanguageCode, minLanguageCodeRunes, maxLanguageCodeRunes)
					checkEnum(&issues, base+".device", q.Device, serpDevices)
				}
			}
			if in.Depth != nil && !slices.Contains(serpDepthValues, *in.Depth) {
				issues.Add("depth", "must be one of 10, 20, 30, 40, 50, 60, 70, 80, 90, 100")
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.DomainIntel == nil {
				return ToolOutput{}, fmt.Errorf("%w: domain intelligence service is not configured", domain.ErrExternalNotConfigured)
			}

			queries := make([]domainintel.SERPQueryInput, 0, len(in.Queries))
			for _, q := range in.Queries {
				locName := ""
				if q.LocationName != nil {
					locName = strings.TrimSpace(*q.LocationName)
				}
				queries = append(queries, domainintel.SERPQueryInput{
					Keyword:      q.Keyword,
					LocationCode: q.LocationCode,
					LocationName: locName,
					LanguageCode: trimStringPtr(q.LanguageCode),
					Device:       strOr(q.Device, ""),
				})
			}

			batch, err := deps.DomainIntel.GetSERPResults(ctx, domainintel.GetSERPResultsInput{
				ProjectID: pid,
				Queries:   queries,
				Depth:     intOr(in.Depth, 0),
				FinalURLs: boolOrDefault(in.FinalURLs, false),
			})
			if err != nil {
				return ToolOutput{}, err
			}

			results := make([]serpQueryResultDTO, 0, len(batch.Results))
			for _, r := range batch.Results {
				items := make([]serpResultRowDTO, 0, len(r.Items))
				for _, it := range r.Items {
					items = append(items, serpResultRowDTO{
						Type:         it.Type,
						Rank:         it.Rank,
						BestPosition: it.BestPosition,
						SeenIn:       it.SeenIn,
						Title:        it.Title,
						URL:          it.URL,
						Domain:       it.Domain,
						Description:  it.Description,
					})
				}
				results = append(results, serpQueryResultDTO{
					Status:       r.Status,
					OK:           r.OK,
					Keyword:      r.Keyword,
					Depth:        r.Depth,
					Device:       r.Device,
					LocationCode: r.LocationCode,
					LocationName: r.LocationName,
					LanguageCode: r.LanguageCode,
					Items:        items,
					Reason:       r.Reason,
					Error:        r.Error,
					CacheHit:     r.CacheHit,
				})
			}

			dto := getSerpResultsToolOutput{Results: results}
			return ToolOutput{
				Text:              formatSerpResultsText(dto),
				StructuredContent: dto,
				Meta:              domainMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 4. search_serp_locations

type searchSerpLocationsArgs struct {
	Query       string `json:"query"`
	CountryCode string `json:"countryCode"`
}

func searchSerpLocationsTool(deps DomainSerpToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "search_serp_locations",
		Title: "Search SERP locations",
		Description: "Search supported sub-country SERP locations (City, Municipality, County, Region, DMA Region) for a 2-letter ISO country code (including \"UK\" -> \"GB\") using a 30-day cached DataForSEO location catalog. " +
			"Returns up to 50 NFD-ranked matches with exact locationName strings ready for get_serp_results, research_keywords, or get_keyword_metrics. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"query": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   maxSerpLocationQueryRunes,
				"description": "Required. Sub-country city, county, or region search string (1-100 characters, e.g. \"San Francisco\" or \"Austin, TX\").",
			},
			"countryCode": map[string]any{
				"type":        "string",
				"pattern":     isoCountryCodePattern.String(),
				"description": "Required. 2-letter ISO 3166-1 alpha-2 country code (e.g. \"US\", \"GB\", \"UK\", \"DE\").",
			},
		}, "query", "countryCode"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"query":        map[string]any{"type": "string"},
			"countryCode":  map[string]any{"type": "string"},
			"locationCode": map[string]any{"type": "integer"},
			"locations":    looseObjectArray(),
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: false,
		IsWrite:           false,
		WidgetSource:      false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in searchSerpLocationsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			if in.Query == "" {
				issues.Add("query", reasonRequired)
			} else {
				checkRunes(&issues, "query", in.Query, 1, maxSerpLocationQueryRunes)
			}
			if in.CountryCode == "" {
				issues.Add("countryCode", reasonRequired)
			} else if !isoCountryCodePattern.MatchString(in.CountryCode) {
				issues.Add("countryCode", "must be a 2-letter ISO country code")
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}

			cc := in.CountryCode
			resolvedCountry, locCode, _, err := projects.ResolveMarket(&cc, nil, nil, nil)
			if err != nil {
				return ToolOutput{}, err
			}
			if deps.Locations == nil {
				return ToolOutput{}, fmt.Errorf("%w: SERP locations catalog is not configured", domain.ErrExternalNotConfigured)
			}

			entries, err := deps.Locations.SearchLocations(ctx, locCode, in.Query)
			if err != nil {
				return ToolOutput{}, err
			}

			locs := make([]serpLocationEntryDTO, 0, len(entries))
			for _, e := range entries {
				locs = append(locs, serpLocationEntryDTO{
					LocationCode: e.LocationCode,
					LocationName: e.LocationName,
					LocationType: e.LocationType,
					DisplayLabel: e.DisplayLabel,
				})
			}

			dto := searchSerpLocationsToolOutput{
				Query:        strings.TrimSpace(in.Query),
				CountryCode:  resolvedCountry,
				LocationCode: locCode,
				Locations:    locs,
			}
			return ToolOutput{
				Text:              formatSerpLocationsText(dto),
				StructuredContent: dto,
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 5. find_serp_competitors

type findSerpCompetitorsArgs struct {
	ProjectID         string    `json:"projectId"`
	Keywords          []string  `json:"keywords"`
	Market            *string   `json:"market"`
	LocationCode      *int      `json:"locationCode"`
	LanguageCode      *string   `json:"languageCode"`
	ResultTypes       *[]string `json:"resultTypes"`
	ExcludeDomains    *[]string `json:"excludeDomains"`
	IncludeSubdomains *bool     `json:"includeSubdomains"`
	SortBy            *string   `json:"sortBy"`
	Limit             *int      `json:"limit"`
	Offset            *int      `json:"offset"`
}

func findSerpCompetitorsTool(deps DomainSerpToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "find_serp_competitors",
		Title: "Find SERP competitors",
		Description: "Discover competing domains ranking across 1 to 100 target keywords using DataForSEO Labs (94 supported countries) with a 12-hour local cache and USD budget guardrails. " +
			"Supports market or locationCode overrides, SERP resultTypes filtering, excludeDomains post-filtering, includeSubdomains grouping, sorting (visibility, traffic_estimate, avg_position, keyword_count), and pagination.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"keywords": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxCompetitorKeywordsPerCall,
				"items":       boundedString(1, maxCompetitorKeywordRunes),
				"description": "Required. 1 to 100 target keywords (each 1-120 characters) to evaluate SERP competitors across.",
			},
			"market": map[string]any{
				"type":        "string",
				"pattern":     isoCountryCodePattern.String(),
				"description": "Optional 2-letter ISO country code (e.g. \"US\", \"GB\", \"UK\", \"DE\"). Must not conflict with locationCode when both are set.",
			},
			"locationCode": domainLocationCodeProperty(),
			"languageCode": domainLanguageCodeProperty(),
			"resultTypes": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxCompetitorResultTypes,
				"items":       enumSchema(competitorResultTypes, `SERP result type: "organic", "paid", "featured_snippet", or "local_pack".`),
				"description": `Optional SERP item types to include (1-4 items; defaults to ["organic", "local_pack"]).`,
			},
			"excludeDomains": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxCompetitorExcludeDomains,
				"items":       boundedString(1, maxCompetitorExcludeDomainRunes),
				"description": "Optional list of 1 to 50 domains (each 1-255 characters) to exclude from returned competitors (matches apex and subdomains).",
			},
			"includeSubdomains": map[string]any{
				"type":        "boolean",
				"description": "Group subdomain rankings under the apex domain. Default true.",
			},
			"sortBy": enumSchema(competitorSortFields, `Sort metric: "visibility" (default), "traffic_estimate", "avg_position" (ascending), or "keyword_count".`),
			"limit":  intSchema("Maximum number of competitors to return (1-100, default 50).", 1, maxCompetitorLimit),
			"offset": intSchema("Zero-based pagination offset (0-1000, default 0).", 0, maxCompetitorOffset),
		}, "projectId", "keywords"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"competitors": looseObjectArray(),
			"cacheHit":    map[string]any{"type": "boolean"},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		WidgetSource:      false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in findSerpCompetitorsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if checkItemCount(&issues, "keywords", len(in.Keywords), maxCompetitorKeywordsPerCall) {
				for i, kw := range in.Keywords {
					checkRunes(&issues, "keywords."+strconv.Itoa(i), kw, 1, maxCompetitorKeywordRunes)
				}
			}
			if in.Market != nil && !isoCountryCodePattern.MatchString(*in.Market) {
				issues.Add("market", "must be a 2-letter ISO country code")
			}
			checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			checkOptionalBoundedRunes(&issues, "languageCode", in.LanguageCode, minLanguageCodeRunes, maxLanguageCodeRunes)
			var resultTypes []string
			if in.ResultTypes != nil {
				list := *in.ResultTypes
				if checkItemCount(&issues, "resultTypes", len(list), maxCompetitorResultTypes) {
					for i, rt := range list {
						if !slices.Contains(competitorResultTypes, rt) {
							issues.Add("resultTypes."+strconv.Itoa(i), "must be one of "+strings.Join(competitorResultTypes, ", "))
						}
					}
					resultTypes = list
				}
			}
			var excludeDomains []string
			if in.ExcludeDomains != nil {
				list := *in.ExcludeDomains
				if checkItemCount(&issues, "excludeDomains", len(list), maxCompetitorExcludeDomains) {
					for i, d := range list {
						checkRunes(&issues, "excludeDomains."+strconv.Itoa(i), d, 1, maxCompetitorExcludeDomainRunes)
					}
					excludeDomains = list
				}
			}
			checkEnum(&issues, "sortBy", in.SortBy, competitorSortFields)
			checkIntRange(&issues, "limit", in.Limit, 1, maxCompetitorLimit)
			checkIntRange(&issues, "offset", in.Offset, 0, maxCompetitorOffset)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.DomainIntel == nil {
				return ToolOutput{}, fmt.Errorf("%w: domain intelligence service is not configured", domain.ErrExternalNotConfigured)
			}

			locCodePtr := in.LocationCode
			if in.Market != nil {
				_, resolvedLoc, _, err := projects.ResolveMarket(in.Market, in.LocationCode, nil, nil)
				if err != nil {
					return ToolOutput{}, err
				}
				locCodePtr = &resolvedLoc
			}

			res, err := deps.DomainIntel.FindSerpCompetitors(ctx, domainintel.FindSerpCompetitorsInput{
				ProjectID:         pid,
				Keywords:          in.Keywords,
				LocationCode:      locCodePtr,
				LanguageCode:      trimStringPtr(in.LanguageCode),
				ItemTypes:         resultTypes,
				IncludeSubdomains: in.IncludeSubdomains,
				ExcludeDomains:    excludeDomains,
				SortBy:            strOr(in.SortBy, ""),
				Limit:             intOr(in.Limit, 0),
				Offset:            intOr(in.Offset, 0),
			})
			if err != nil {
				return ToolOutput{}, err
			}

			rows := make([]serpCompetitorRowDTO, 0, len(res.Competitors))
			for _, r := range res.Competitors {
				rows = append(rows, serpCompetitorRowDTO{
					Domain:            r.Domain,
					KeywordsCount:     r.KeywordsCount,
					AvgPosition:       r.AvgPosition,
					MedianPosition:    r.MedianPosition,
					Rating:            r.Rating,
					Visibility:        r.Visibility,
					ETV:               r.ETV,
					RelevantSerpItems: r.RelevantSerpItems,
				})
			}

			dto := findSerpCompetitorsToolOutput{
				Competitors: rows,
				CacheHit:    res.CacheHit,
			}
			return ToolOutput{
				Text:              formatSerpCompetitorsText(dto),
				StructuredContent: dto,
				Meta:              domainMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 6. get_ranked_keywords

const (
	maxRankedKeywordResultTypes = 5
	maxRankedKeywordBrandTerms  = 10
	maxRankedKeywordBrandRunes  = 80
	maxRankedKeywordRank        = 100
	maxRankedKeywordLimit       = 100
	maxRankedKeywordOffset      = 1000
)

var (
	rankedKeywordResultTypes = []string{"organic", "paid", "featured_snippet", "local_pack", "ai_overview_reference"}
	// rankedKeywordDefaultTypes is the MCP default; the UI keeps its own.
	rankedKeywordDefaultTypes = []string{"organic", "paid"}
	rankedKeywordSortFields   = []string{"rank", "search_volume", "traffic_estimate", "cpc"}
	// rankedKeywordSortModes translates MCP sortBy keys to domainintel sort modes.
	rankedKeywordSortModes = map[string]string{
		"rank":             "rank",
		"search_volume":    "volume",
		"traffic_estimate": "traffic",
		"cpc":              "cpc",
	}
	rankedKeywordHeaders = []string{"rank", "keyword", "type", "volume", "kd", "cpc", "traffic", "relative url"}
)

type getRankedKeywordsArgs struct {
	ProjectID         string    `json:"projectId"`
	Target            string    `json:"target"`
	Scope             *string   `json:"scope"`
	Market            *string   `json:"market"`
	LocationCode      *int      `json:"locationCode"`
	LanguageCode      *string   `json:"languageCode"`
	ResultTypes       *[]string `json:"resultTypes"`
	IncludeSubdomains *bool     `json:"includeSubdomains"`
	MinSearchVolume   *int      `json:"minSearchVolume"`
	MaxRank           *int      `json:"maxRank"`
	ExcludeBrandTerms *[]string `json:"excludeBrandTerms"`
	SortBy            *string   `json:"sortBy"`
	Limit             *int      `json:"limit"`
	Offset            *int      `json:"offset"`
}

type rankedKeywordDTO struct {
	Keyword           string   `json:"keyword"`
	ItemType          string   `json:"itemType"`
	Rank              *int     `json:"rank"`
	URL               string   `json:"url"`
	RelativeURL       string   `json:"relativeUrl"`
	Title             string   `json:"title"`
	SearchVolume      *int     `json:"searchVolume"`
	CPC               *float64 `json:"cpc"`
	Competition       *float64 `json:"competition"`
	KeywordDifficulty *int     `json:"keywordDifficulty"`
	Intent            string   `json:"intent"`
	TrafficEstimate   *float64 `json:"trafficEstimate"`
}

// getRankedKeywordsToolOutput is the MCP page. It always carries limit and
// offset and never the UI page/pageSize keys of domainintel.RankedKeywordsPage.
type getRankedKeywordsToolOutput struct {
	Domain        string             `json:"domain"`
	DisplayTarget string             `json:"displayTarget"`
	Scope         string             `json:"scope"`
	Keywords      []rankedKeywordDTO `json:"keywords"`
	TotalCount    *int64             `json:"totalCount"`
	HasMore       bool               `json:"hasMore"`
	Limit         int                `json:"limit"`
	Offset        int                `json:"offset"`
	FetchedAt     string             `json:"fetchedAt"`
	CacheHit      bool               `json:"cacheHit"`
}

func getRankedKeywordsTool(deps DomainSerpToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "get_ranked_keywords",
		Title: "Get ranked keywords",
		Description: "List the Google keywords a domain, subdomain, subfolder, or exact page currently ranks for, with rank, ranking URL, search volume, keyword difficulty, CPC, intent and trafficEstimate (estimated monthly organic traffic), using DataForSEO Labs (94 supported countries) with a 12-hour cache and USD budget guardrails. " +
			`A target with a non-root path (for example example.com/blog) defaults to scope "subfolder"; pass scope "exact_url" (alias "url") for that single page. ` +
			`Defaults: resultTypes ["organic", "paid"], sortBy "search_volume", limit 50, offset 0. Filter with minSearchVolume, maxRank and excludeBrandTerms; market takes a 2-letter country code.`,
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"target": map[string]any{
				"type": "string", "minLength": 1, "maxLength": maxDomainTargetRunes,
				"description": "Required. Domain, subdomain, subfolder path, or exact page URL to inspect (1-2048 characters).",
			},
			"scope": domainIntelScopeProperty(),
			"market": map[string]any{
				"type":        "string",
				"pattern":     isoCountryCodePattern.String(),
				"description": "Optional 2-letter ISO country code (e.g. \"US\", \"GB\", \"UK\", \"DE\"). Must not conflict with locationCode when both are set.",
			},
			"locationCode": domainLocationCodeProperty(),
			"languageCode": domainLanguageCodeProperty(),
			"resultTypes": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxRankedKeywordResultTypes,
				"items":       enumSchema(rankedKeywordResultTypes, `SERP result type: "organic", "paid", "featured_snippet", "local_pack", or "ai_overview_reference".`),
				"description": `Optional SERP item types to include (1-5 items; defaults to ["organic", "paid"]).`,
			},
			"includeSubdomains": map[string]any{
				"type":        "boolean",
				"description": "Fallback when scope is omitted on a bare host: true includes subdomains (default), false pins the exact host.",
			},
			"minSearchVolume": intSchema("Optional minimum monthly search volume.", 0),
			"maxRank":         intSchema("Optional worst rank to include (1-100).", 1, maxRankedKeywordRank),
			"excludeBrandTerms": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxRankedKeywordBrandTerms,
				"items":       boundedString(1, maxRankedKeywordBrandRunes),
				"description": "Optional 1 to 10 brand terms (each 1-80 characters); keywords containing any of them are dropped.",
			},
			"sortBy": enumSchema(rankedKeywordSortFields, `Sort: "search_volume" (default), "traffic_estimate", "cpc", or "rank" (ascending).`),
			"limit":  intSchema("Rows to return (1-100, default 50).", 1, maxRankedKeywordLimit),
			"offset": intSchema("Zero-based pagination offset (0-1000, default 0).", 0, maxRankedKeywordOffset),
		}, "projectId", "target"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"domain":        map[string]any{"type": "string"},
			"displayTarget": map[string]any{"type": "string"},
			"scope":         map[string]any{"type": "string"},
			"keywords":      looseObjectArray(),
			"totalCount":    nullableInt(),
			"hasMore":       map[string]any{"type": "boolean"},
			"limit":         map[string]any{"type": "integer"},
			"offset":        map[string]any{"type": "integer"},
			"fetchedAt":     map[string]any{"type": "string"},
			"cacheHit":      map[string]any{"type": "boolean"},
		}),
		Group:             domainSerpGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		WidgetSource:      false,
		Annotations:       &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getRankedKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if in.Target == "" {
				issues.Add("target", reasonRequired)
			} else {
				checkRunes(&issues, "target", in.Target, 1, maxDomainTargetRunes)
			}
			checkEnum(&issues, "scope", in.Scope, domainIntelScopes)
			if in.Market != nil && !isoCountryCodePattern.MatchString(*in.Market) {
				issues.Add("market", "must be a 2-letter ISO country code")
			}
			checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			checkOptionalBoundedRunes(&issues, "languageCode", in.LanguageCode, minLanguageCodeRunes, maxLanguageCodeRunes)
			resultTypes := rankedKeywordDefaultTypes
			if in.ResultTypes != nil {
				list := *in.ResultTypes
				if checkItemCount(&issues, "resultTypes", len(list), maxRankedKeywordResultTypes) {
					for i, rt := range list {
						if !slices.Contains(rankedKeywordResultTypes, rt) {
							issues.Add("resultTypes."+strconv.Itoa(i), "must be one of "+strings.Join(rankedKeywordResultTypes, ", "))
						}
					}
				}
				resultTypes = list
			}
			checkMinInt(&issues, "minSearchVolume", in.MinSearchVolume, 0)
			checkIntRange(&issues, "maxRank", in.MaxRank, 1, maxRankedKeywordRank)
			var brandTerms []string
			if in.ExcludeBrandTerms != nil {
				list := *in.ExcludeBrandTerms
				if checkItemCount(&issues, "excludeBrandTerms", len(list), maxRankedKeywordBrandTerms) {
					for i, term := range list {
						checkRunes(&issues, "excludeBrandTerms."+strconv.Itoa(i), term, 1, maxRankedKeywordBrandRunes)
					}
				}
				brandTerms = list
			}
			checkEnum(&issues, "sortBy", in.SortBy, rankedKeywordSortFields)
			checkIntRange(&issues, "limit", in.Limit, 1, maxRankedKeywordLimit)
			checkIntRange(&issues, "offset", in.Offset, 0, maxRankedKeywordOffset)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.DomainIntel == nil {
				return ToolOutput{}, fmt.Errorf("%w: domain intelligence service is not configured", domain.ErrExternalNotConfigured)
			}

			locCodePtr := in.LocationCode
			if in.Market != nil {
				_, resolvedLoc, _, err := projects.ResolveMarket(in.Market, in.LocationCode, nil, nil)
				if err != nil {
					return ToolOutput{}, err
				}
				locCodePtr = &resolvedLoc
			}
			// A non-nil Offset always selects offset pagination, so the page
			// echoes limit and offset and never collides with UI page entries.
			offset := intOr(in.Offset, 0)
			res, err := deps.DomainIntel.GetRankedKeywords(ctx, domainintel.RankedKeywordsInput{
				ProjectID:         pid,
				Domain:            in.Target,
				Scope:             toDomainIntelScopePtr(in.Scope),
				IncludeSubdomains: in.IncludeSubdomains,
				LocationCode:      locCodePtr,
				LanguageCode:      trimStringPtr(in.LanguageCode),
				ItemTypes:         resultTypes,
				SortMode:          rankedKeywordSortModes[strOr(in.SortBy, "search_volume")],
				Filters: domainintel.RankedKeywordsFilter{
					MinVol:            in.MinSearchVolume,
					MaxRank:           in.MaxRank,
					ExcludeBrandTerms: brandTerms,
				},
				Limit:  in.Limit,
				Offset: &offset,
			})
			if err != nil {
				return ToolOutput{}, err
			}

			rows := make([]rankedKeywordDTO, 0, len(res.Keywords))
			for _, r := range res.Keywords {
				rows = append(rows, rankedKeywordDTO{
					Keyword:           r.Keyword,
					ItemType:          r.ItemType,
					Rank:              r.Rank,
					URL:               r.URL,
					RelativeURL:       r.RelativeURL,
					Title:             r.Title,
					SearchVolume:      r.SearchVolume,
					CPC:               r.CPC,
					Competition:       r.Competition,
					KeywordDifficulty: r.KeywordDifficulty,
					Intent:            r.Intent,
					TrafficEstimate:   r.Traffic,
				})
			}
			dto := getRankedKeywordsToolOutput{
				Domain:        res.Domain,
				DisplayTarget: res.DisplayTarget,
				Scope:         string(res.Scope),
				Keywords:      rows,
				TotalCount:    res.TotalCount,
				HasMore:       res.HasMore,
				Limit:         res.Limit,
				Offset:        res.Offset,
				FetchedAt:     formatTime(res.FetchedAt),
				CacheHit:      res.CacheHit,
			}
			return ToolOutput{
				Text:              formatRankedKeywordsText(dto),
				StructuredContent: dto,
				Meta:              domainMeta(ctx, pid.String()),
			}, nil
		},
	}
}

func formatRankedKeywordsText(dto getRankedKeywordsToolOutput) string {
	header := fmt.Sprintf(
		"Ranked keywords for %s (scope: %s, rows %d-%d of %s, hasMore=%v, cacheHit=%v):",
		dto.DisplayTarget,
		dto.Scope,
		min(dto.Offset+1, dto.Offset+len(dto.Keywords)),
		dto.Offset+len(dto.Keywords),
		FormatCell(dto.TotalCount),
		dto.HasMore,
		dto.CacheHit,
	)
	if len(dto.Keywords) == 0 {
		return header + "\nNo ranked keywords returned."
	}
	if dto.HasMore {
		header += fmt.Sprintf("\nMore rows exist: call again with offset %d.", dto.Offset+len(dto.Keywords))
	}
	cells := make([][]string, len(dto.Keywords))
	for i, r := range dto.Keywords {
		cells[i] = []string{
			FormatCell(r.Rank),
			TruncateCell(r.Keyword, 70),
			FormatCell(r.ItemType),
			FormatCell(r.SearchVolume),
			FormatCell(r.KeywordDifficulty),
			FormatCell(r.CPC),
			FormatCell(r.TrafficEstimate),
			TruncateCell(r.RelativeURL, 70),
		}
	}
	return header + "\n" + FormatTable(rankedKeywordHeaders, cells)
}
