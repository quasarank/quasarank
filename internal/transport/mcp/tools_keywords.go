package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// KeywordsToolDeps are the services behind the Group 2 keywords tools. Nil
// services are allowed for listing; handlers require a non-nil Keywords.
type KeywordsToolDeps struct {
	Keywords *keywords.Service
}

const (
	keywordsGroup = "keywords"

	maxSavedSearchRunes       = 200
	maxSavedTagsPerCall       = 20
	maxSavedLimit             = 500
	defaultSavedLimit         = 100
	maxResearchSeedsPerCall   = 5
	maxKeywordSeedRunes       = 255
	maxKeywordLocationRunes   = 200
	minLanguageCodeRunes      = 2
	maxLanguageCodeRunes      = 10
	maxMCPSaveKeywords        = 100
	maxMCPMetricKeywords      = 700
	maxMCPMetricKeywordRunes  = 80
	defaultResearchResultSize = 150
)

var (
	savedKeywordSortFields = []string{
		"created_at",
		"keyword",
		"search_volume",
		"cpc",
		"competition",
		"keyword_difficulty",
		"fetched_at",
	}
	keywordMetricSortFields = []string{
		"search_volume",
		"keyword_difficulty",
		"cpc",
		"competition",
	}
	saveKeywordTagModes = []string{"append", "replace"}
	keywordIntents      = []string{"informational", "commercial", "transactional", "navigational", "unknown"}
	researchLimits      = []int{150, 300, 500}
)

// KeywordsTools returns the Group 2 keywords tool definitions. Constructing
// and listing them never dereferences deps or projects.
func KeywordsTools(deps KeywordsToolDeps, projects *projects.Service) []ToolDefinition {
	lookup := projectLookup(projects)
	return []ToolDefinition{
		listSavedKeywordsTool(deps, lookup),
		removeSavedKeywordsTool(deps, lookup),
		getSuggestedKeywordsTool(deps, lookup),
		researchKeywordsTool(deps, lookup),
		saveKeywordsTool(deps, lookup),
		getKeywordMetricsTool(deps, lookup),
	}
}

// ---------------------------------------------------------------------------
// Shared paid-tool cost-control and formatting helpers.

func boolOrDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

func estimateOnlyProperty() map[string]any {
	return map[string]any{
		"type":        "boolean",
		"description": "When true, return an upper-bound USD cost estimate without making paid external calls or writing to the database. Default false.",
	}
}

func maxCostUSDProperty() map[string]any {
	return map[string]any{
		"type":        "number",
		"minimum":     0,
		"description": "Optional maximum USD spend ceiling for this call; fails closed with budget_exceeded before any paid external call if estimated cost exceeds this cap.",
	}
}

func validateOptionalMaxCostUSD(issues *InputIssues, v *float64) {
	if v == nil {
		return
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		issues.Add("maxCostUsd", "must be a non-negative finite number")
	}
}

type costEstimateDTO struct {
	Operation             string  `json:"operation"`
	Provider              string  `json:"provider,omitempty"`
	Endpoint              string  `json:"endpoint,omitempty"`
	EstimatedUSD          float64 `json:"estimatedUsd"`
	SingleCallLimitUSD    float64 `json:"singleCallLimitUsd"`
	DailyLimitUSD         float64 `json:"dailyLimitUsd"`
	TodaySpendUSD         float64 `json:"todaySpendUsd"`
	RemainingDailyUSD     float64 `json:"remainingDailyUsd"`
	WouldExceedSingleCall bool    `json:"wouldExceedSingleCall"`
	WouldExceedDaily      bool    `json:"wouldExceedDaily"`
}

type estimateOnlyToolOutput struct {
	EstimateOnly bool            `json:"estimateOnly"`
	Estimate     costEstimateDTO `json:"estimate"`
}

func estimateOnlyToolResult(pid, pageURL string, report external.CostEstimateReport) ToolOutput {
	dto := estimateOnlyToolOutput{
		EstimateOnly: true,
		Estimate: costEstimateDTO{
			Operation:             report.Operation,
			Provider:              report.Provider,
			Endpoint:              report.Endpoint,
			EstimatedUSD:          report.EstimatedUSD,
			SingleCallLimitUSD:    report.SingleCallLimitUSD,
			DailyLimitUSD:         report.DailyLimitUSD,
			TodaySpendUSD:         report.TodaySpendUSD,
			RemainingDailyUSD:     report.RemainingDailyUSD,
			WouldExceedSingleCall: report.WouldExceedSingleCall,
			WouldExceedDaily:      report.WouldExceedDaily,
		},
	}
	text := fmt.Sprintf(
		"Estimate only (no external calls or database writes): %s estimated $%.6f USD (today $%.6f / daily limit $%.6f, remaining $%.6f).",
		dto.Estimate.Operation,
		dto.Estimate.EstimatedUSD,
		dto.Estimate.TodaySpendUSD,
		dto.Estimate.DailyLimitUSD,
		dto.Estimate.RemainingDailyUSD,
	)
	if dto.Estimate.WouldExceedSingleCall || dto.Estimate.WouldExceedDaily {
		text += " Warning: estimated cost exceeds configured budget limits."
	}
	return ToolOutput{
		Text:              text,
		StructuredContent: dto,
		Meta:              map[string]any{"projectId": pid, "url": pageURL},
	}
}

func keywordsPageURL(ctx context.Context, pid string) string {
	return baseURL(ctx) + "/projects/" + pid + "/keywords"
}

func keywordsMeta(ctx context.Context, pid string) map[string]any {
	return map[string]any{"projectId": pid, "url": keywordsPageURL(ctx, pid)}
}

func checkOptionalLocationAndLanguage(issues *InputIssues, prefix string, loc *int, lang *string) *string {
	locPath := "locationCode"
	langPath := "languageCode"
	if prefix != "" {
		locPath = prefix + "." + locPath
		langPath = prefix + "." + langPath
	}
	checkMinInt(issues, locPath, loc, 1)
	if lang == nil {
		return nil
	}
	clean := strings.TrimSpace(*lang)
	checkRunes(issues, langPath, clean, minLanguageCodeRunes, maxLanguageCodeRunes)
	return &clean
}

func checkOptionalLocationName(issues *InputIssues, prefix string, locName *string) string {
	if locName == nil {
		return ""
	}
	path := "locationName"
	if prefix != "" {
		path = prefix + "." + path
	}
	clean := strings.TrimSpace(*locName)
	checkRunes(issues, path, clean, 1, maxKeywordLocationRunes)
	return clean
}

// ---------------------------------------------------------------------------
// Wire DTOs (strict camelCase only; service snake_case tags never reach MCP).

type monthlySearchPointDTO struct {
	Year         int `json:"year"`
	Month        int `json:"month"`
	SearchVolume int `json:"searchVolume"`
}

type savedKeywordTagDTO struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	NormalizedName string  `json:"normalizedName"`
	Color          *string `json:"color"`
}

type savedKeywordTagSummaryDTO struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	NormalizedName string  `json:"normalizedName"`
	Color          *string `json:"color"`
	KeywordCount   int     `json:"keywordCount"`
}

type savedKeywordRowDTO struct {
	ID                string                  `json:"id"`
	Keyword           string                  `json:"keyword"`
	LocationCode      int                     `json:"locationCode"`
	LanguageCode      string                  `json:"languageCode"`
	CreatedAt         string                  `json:"createdAt"`
	SearchVolume      *int                    `json:"searchVolume"`
	CPC               *float64                `json:"cpc"`
	Competition       *float64                `json:"competition"`
	KeywordDifficulty *int                    `json:"keywordDifficulty"`
	Intent            *string                 `json:"intent"`
	MonthlySearches   []monthlySearchPointDTO `json:"monthlySearches"`
	FetchedAt         *string                 `json:"fetchedAt"`
	Tags              []savedKeywordTagDTO    `json:"tags"`
}

type listSavedKeywordsOutput struct {
	Rows       []savedKeywordRowDTO        `json:"rows"`
	TotalCount int                         `json:"totalCount"`
	Page       int                         `json:"page"`
	Limit      int                         `json:"limit"`
	Tags       []savedKeywordTagSummaryDTO `json:"tags"`
}

type removeSavedKeywordsOutput struct {
	DeletedCount int `json:"deletedCount"`
}

type suggestedKeywordDTO struct {
	Keyword string `json:"keyword"`
	Reason  string `json:"reason"`
}

type getSuggestedKeywordsOutput struct {
	Suggestions            []suggestedKeywordDTO `json:"suggestions"`
	CanGenerate            bool                  `json:"canGenerate"`
	SearchConsoleConnected bool                  `json:"searchConsoleConnected"`
	NextSteps              []string              `json:"nextSteps,omitempty"`
}

type keywordResearchRowDTO struct {
	Keyword           string                  `json:"keyword"`
	SearchVolume      *int                    `json:"searchVolume"`
	CPC               *float64                `json:"cpc"`
	Competition       *float64                `json:"competition"`
	KeywordDifficulty *int                    `json:"keywordDifficulty"`
	Intent            string                  `json:"intent"`
	Trend             []monthlySearchPointDTO `json:"trend"`
}

type keywordResearchSeedResultDTO struct {
	Seed             string                  `json:"seed"`
	Rows             []keywordResearchRowDTO `json:"rows"`
	Source           string                  `json:"source"`
	UsedFallback     bool                    `json:"usedFallback"`
	Provider         string                  `json:"provider"`
	Localized        bool                    `json:"localized"`
	LocationName     string                  `json:"locationName,omitempty"`
	CacheHit         bool                    `json:"cacheHit"`
	EstimatedCostUSD float64                 `json:"estimatedCostUsd"`
}

type researchKeywordsOutput struct {
	Results               []keywordResearchSeedResultDTO `json:"results"`
	TotalRows             int                            `json:"totalRows"`
	TotalEstimatedCostUSD float64                        `json:"totalEstimatedCostUsd"`
}

type saveKeywordsOutput struct {
	SavedKeywordIDs []string `json:"savedKeywordIds"`
	SavedCount      int      `json:"savedCount"`
}

type getKeywordMetricsOutput struct {
	Rows               []keywordResearchRowDTO `json:"rows"`
	MissingVolumeCount int                     `json:"missingVolumeCount"`
	Degraded           bool                    `json:"degraded"`
	EstimatedCostUSD   float64                 `json:"estimatedCostUsd"`
}

func toMonthlySearchPointDTOs(in []keywords.MonthlySearchPoint) []monthlySearchPointDTO {
	out := make([]monthlySearchPointDTO, 0, len(in))
	for _, pt := range in {
		out = append(out, monthlySearchPointDTO{
			Year:         pt.Year,
			Month:        pt.Month,
			SearchVolume: pt.SearchVolume,
		})
	}
	return out
}

func toKeywordResearchRowDTOs(in []keywords.KeywordResearchRow) []keywordResearchRowDTO {
	out := make([]keywordResearchRowDTO, 0, len(in))
	for _, r := range in {
		out = append(out, keywordResearchRowDTO{
			Keyword:           r.Keyword,
			SearchVolume:      r.SearchVolume,
			CPC:               r.CPC,
			Competition:       r.Competition,
			KeywordDifficulty: r.KeywordDifficulty,
			Intent:            r.Intent,
			Trend:             toMonthlySearchPointDTOs(r.Trend),
		})
	}
	return out
}

func formatKeywordMetricTable(rows []keywordResearchRowDTO) string {
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = []string{
			TruncateCell(r.Keyword, 80),
			FormatCell(r.SearchVolume),
			FormatCell(r.CPC),
			FormatCell(r.Competition),
			FormatCell(r.KeywordDifficulty),
			FormatCell(r.Intent),
		}
	}
	return FormatTable([]string{"keyword", "volume", "cpc", "comp", "kd", "intent"}, cells)
}

// ---------------------------------------------------------------------------
// 1. list_saved_keywords

type listSavedKeywordsArgs struct {
	ProjectID string    `json:"projectId"`
	Search    *string   `json:"search"`
	Tags      *[]string `json:"tags"`
	Page      *int      `json:"page"`
	Limit     *int      `json:"limit"`
	Sort      *string   `json:"sort"`
	Order     *string   `json:"order"`
}

func listSavedKeywordsTool(deps KeywordsToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "list_saved_keywords",
		Title: "List saved keywords",
		Description: "List a project's saved keywords joined with cached national search metrics (volume, CPC, competition, keyword difficulty, intent) and color tags. " +
			"Supports search, tag filtering, sorting, and pagination (up to 500 rows per page). Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"search": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   maxSavedSearchRunes,
				"description": "Optional case-insensitive substring filter on keyword text (1-200 characters).",
			},
			"tags": map[string]any{
				"type":        "array",
				"maxItems":    maxSavedTagsPerCall,
				"items":       boundedString(1, keywords.MaxTagNameRunes),
				"description": "Optional tag names to filter by (match any; up to 20 tags, each 1-64 characters).",
			},
			"page":  intSchema("1-based page number. Default 1.", 1),
			"limit": intSchema("Rows per page (1-500). Default 100.", 1, maxSavedLimit),
			"sort":  enumSchema(savedKeywordSortFields, "Sort column. Default created_at."),
			"order": enumSchema(sortOrders, "Sort direction: asc or desc. Default desc."),
		}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"rows":       looseObjectArray(),
			"totalCount": map[string]any{"type": "integer"},
			"page":       map[string]any{"type": "integer"},
			"limit":      map[string]any{"type": "integer"},
			"tags":       looseObjectArray(),
		}),
		Group:             keywordsGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in listSavedKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			search := ""
			if in.Search != nil {
				search = strings.TrimSpace(*in.Search)
				checkRunes(&issues, "search", search, 1, maxSavedSearchRunes)
			}
			var tagNames []string
			if in.Tags != nil {
				list := *in.Tags
				if len(list) > maxSavedTagsPerCall {
					issues.Add("tags", "must contain at most "+strconv.Itoa(maxSavedTagsPerCall)+" items")
				}
				tagNames = make([]string, 0, len(list))
				for i, raw := range list {
					clean := strings.TrimSpace(raw)
					checkRunes(&issues, "tags."+strconv.Itoa(i), clean, 1, keywords.MaxTagNameRunes)
					tagNames = append(tagNames, clean)
				}
			}
			checkMinInt(&issues, "page", in.Page, 1)
			checkIntRange(&issues, "limit", in.Limit, 1, maxSavedLimit)
			checkEnum(&issues, "sort", in.Sort, savedKeywordSortFields)
			checkEnum(&issues, "order", in.Order, sortOrders)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Keywords == nil {
				return ToolOutput{}, fmt.Errorf("%w: keywords service is not configured", domain.ErrExternalNotConfigured)
			}

			pageNum := intOr(in.Page, 1)
			limit := intOr(in.Limit, defaultSavedLimit)
			res, err := deps.Keywords.ListSaved(ctx, keywords.SavedKeywordListFilter{
				ProjectID: pid,
				Search:    search,
				TagNames:  tagNames,
				Page:      pageNum,
				PageSize:  limit,
				Sort:      strOr(in.Sort, ""),
				Order:     strOr(in.Order, ""),
			})
			if err != nil {
				return ToolOutput{}, err
			}

			rows := make([]savedKeywordRowDTO, 0, len(res.Rows))
			for _, r := range res.Rows {
				rTags := make([]savedKeywordTagDTO, 0, len(r.Tags))
				for _, tg := range r.Tags {
					rTags = append(rTags, savedKeywordTagDTO{
						ID:             tg.ID.String(),
						Name:           tg.Name,
						NormalizedName: tg.NormalizedName,
						Color:          tg.Color,
					})
				}
				rows = append(rows, savedKeywordRowDTO{
					ID:                r.ID.String(),
					Keyword:           r.Keyword,
					LocationCode:      r.LocationCode,
					LanguageCode:      r.LanguageCode,
					CreatedAt:         formatTime(r.CreatedAt),
					SearchVolume:      r.SearchVolume,
					CPC:               r.CPC,
					Competition:       r.Competition,
					KeywordDifficulty: r.KeywordDifficulty,
					Intent:            r.Intent,
					MonthlySearches:   toMonthlySearchPointDTOs(r.MonthlySearches),
					FetchedAt:         formatOptionalTime(r.FetchedAt),
					Tags:              rTags,
				})
			}
			tagSummaries := make([]savedKeywordTagSummaryDTO, 0, len(res.Tags))
			for _, ts := range res.Tags {
				tagSummaries = append(tagSummaries, savedKeywordTagSummaryDTO{
					ID:             ts.ID.String(),
					Name:           ts.Name,
					NormalizedName: ts.NormalizedName,
					Color:          ts.Color,
					KeywordCount:   ts.KeywordCount,
				})
			}

			dto := listSavedKeywordsOutput{
				Rows:       rows,
				TotalCount: res.TotalCount,
				Page:       res.Page,
				Limit:      res.PageSize,
				Tags:       tagSummaries,
			}
			header := fmt.Sprintf("Saved keywords: showing %d of %d (page %d, limit %d).", len(rows), res.TotalCount, res.Page, res.PageSize)
			text := header
			if len(rows) > 0 {
				cells := make([][]string, len(rows))
				for i, r := range rows {
					tagLabels := make([]string, 0, len(r.Tags))
					for _, tg := range r.Tags {
						tagLabels = append(tagLabels, tg.Name)
					}
					cells[i] = []string{
						r.ID,
						TruncateCell(r.Keyword, 60),
						FormatCell(r.SearchVolume),
						FormatCell(r.CPC),
						FormatCell(r.KeywordDifficulty),
						FormatCell(r.Intent),
						TruncateCell(strings.Join(tagLabels, ", "), 40),
						fmt.Sprintf("%d/%s", r.LocationCode, r.LanguageCode),
					}
				}
				text += "\n" + FormatTable([]string{"id", "keyword", "volume", "cpc", "kd", "intent", "tags", "market"}, cells)
			}
			return ToolOutput{
				Text:              text,
				StructuredContent: dto,
				Meta:              keywordsMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 2. remove_saved_keywords

type removeSavedKeywordsArgs struct {
	ProjectID       string   `json:"projectId"`
	SavedKeywordIDs []string `json:"savedKeywordIds"`
}

func removeSavedKeywordsTool(deps KeywordsToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "remove_saved_keywords",
		Title: "Remove saved keywords",
		Description: "Permanently remove 1 to 2,000 saved keywords by ID from a project. " +
			"Call list_saved_keywords first to find exact savedKeywordIds. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"savedKeywordIds": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    keywords.MaxRemoveOrTagKeywordIDs,
				"items":       map[string]any{"type": "string", "pattern": UUIDPattern},
				"description": "Required. 1 to 2,000 saved keyword UUIDs to remove from the project.",
			},
		}, "projectId", "savedKeywordIds"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"deletedCount": map[string]any{"type": "integer"},
		}),
		Group:             keywordsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in removeSavedKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			var ids []uuid.UUID
			if checkItemCount(&issues, "savedKeywordIds", len(in.SavedKeywordIDs), keywords.MaxRemoveOrTagKeywordIDs) {
				ids = make([]uuid.UUID, 0, len(in.SavedKeywordIDs))
				for i, raw := range in.SavedKeywordIDs {
					ids = append(ids, ParseUUIDArg(&issues, "savedKeywordIds."+strconv.Itoa(i), raw))
				}
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Keywords == nil {
				return ToolOutput{}, fmt.Errorf("%w: keywords service is not configured", domain.ErrExternalNotConfigured)
			}

			deleted, err := deps.Keywords.RemoveSaved(ctx, pid, ids)
			if err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{
				Text:              fmt.Sprintf("Removed %d saved %s.", deleted, plural(deleted, "keyword")),
				StructuredContent: removeSavedKeywordsOutput{DeletedCount: deleted},
				Meta:              keywordsMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 3. get_suggested_keywords

type getSuggestedKeywordsArgs struct {
	ProjectID string `json:"projectId"`
}

func getSuggestedKeywordsTool(deps KeywordsToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "get_suggested_keywords",
		Title: "Get suggested keywords",
		Description: "Return up to 10 short seed keyword suggestions (3 words or fewer) derived from saved project topics and optional connected Google Search Console striking-distance queries, plus actionable next-step hints. " +
			"Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
		}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"suggestions":            looseObjectArray(),
			"canGenerate":            map[string]any{"type": "boolean"},
			"searchConsoleConnected": map[string]any{"type": "boolean"},
			"nextSteps":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		}),
		Group:             keywordsGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getSuggestedKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Keywords == nil {
				return ToolOutput{}, fmt.Errorf("%w: keywords service is not configured", domain.ErrExternalNotConfigured)
			}

			res, err := deps.Keywords.GetSuggested(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			suggs := make([]suggestedKeywordDTO, 0, len(res.Suggestions))
			for _, s := range res.Suggestions {
				suggs = append(suggs, suggestedKeywordDTO{
					Keyword: s.Keyword,
					Reason:  string(s.Reason),
				})
			}

			var nextSteps []string
			if res.CanGenerate {
				nextSteps = append(nextSteps, "Run research_project_website and save_project_website_setup to draft and save initial site topics and seed keywords for this project.")
			}
			if !res.SearchConsoleConnected {
				nextSteps = append(nextSteps, "Google Search Console is not connected for this project; connect Google Search Console in the local Quasarank workbench to include striking-distance query seeds.")
			}

			dto := getSuggestedKeywordsOutput{
				Suggestions:            suggs,
				CanGenerate:            res.CanGenerate,
				SearchConsoleConnected: res.SearchConsoleConnected,
				NextSteps:              nextSteps,
			}

			lines := make([]string, 0, len(nextSteps)+3)
			if len(suggs) == 0 {
				lines = append(lines, fmt.Sprintf("Suggested keywords (0; searchConsoleConnected=%v).", res.SearchConsoleConnected))
			} else {
				cells := make([][]string, len(suggs))
				for i, s := range suggs {
					cells[i] = []string{FormatCell(s.Keyword), FormatCell(s.Reason)}
				}
				lines = append(lines, fmt.Sprintf("Suggested keywords (%d; searchConsoleConnected=%v):", len(suggs), res.SearchConsoleConnected))
				lines = append(lines, FormatTable([]string{"keyword", "reason"}, cells))
			}
			for _, hint := range nextSteps {
				lines = append(lines, "Next step: "+hint)
			}
			return ToolOutput{
				Text:              strings.Join(lines, "\n"),
				StructuredContent: dto,
				Meta:              keywordsMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 4. research_keywords

type researchKeywordSeedWire struct {
	Seed         string  `json:"seed"`
	LocationCode *int    `json:"locationCode"`
	LanguageCode *string `json:"languageCode"`
	LocationName *string `json:"locationName"`
}

type researchKeywordsArgs struct {
	ProjectID              string                    `json:"projectId"`
	Seeds                  []researchKeywordSeedWire `json:"seeds"`
	ResultLimit            *int                      `json:"resultLimit"`
	IncludeClickstreamData *bool                     `json:"includeClickstreamData"`
	GroupKeywords          *bool                     `json:"groupKeywords"`
	EstimateOnly           *bool                     `json:"estimateOnly"`
	MaxCostUSD             *float64                  `json:"maxCostUsd"`
}

func researchKeywordsTool(deps KeywordsToolDeps, lookup ProjectGetter) ToolDefinition {
	seedItem := closedOp(map[string]any{
		"seed": map[string]any{
			"type":        "string",
			"minLength":   1,
			"maxLength":   maxKeywordSeedRunes,
			"description": "Required. Seed keyword or word-bounded wildcard query such as \"best * for crm\" (1-255 characters).",
		},
		"locationCode": intSchema("Optional country location code (e.g. 2840 = US, 2826 = UK). Defaults to the project default market.", 1),
		"languageCode": map[string]any{
			"type":        "string",
			"minLength":   minLanguageCodeRunes,
			"maxLength":   maxLanguageCodeRunes,
			"description": "Optional language code (e.g. \"en\", \"de\"). Defaults to the project or country default language.",
		},
		"locationName": map[string]any{
			"type":        "string",
			"minLength":   1,
			"maxLength":   maxKeywordLocationRunes,
			"description": "Optional exact sub-country city/county location name (e.g. \"Austin,Texas,United States\") for local Google Ads volume override.",
		},
	}, "seed")

	return ToolDefinition{
		Name:  "research_keywords",
		Title: "Research keywords",
		Description: "Discover keyword ideas and commercial SEO metrics for 1 to 5 seeds across 211 countries (94 DataForSEO Labs markets with volume, CPC, competition, KD, and intent; 117 Google Ads markets with volume, CPC, and competition). " +
			"Supports word-bounded wildcards (*) on Labs markets and exact city/county locationName overrides with strict no-fallback local volume. " +
			"Uses paid external data with 24-hour local file caching and USD budget guardrails; includeClickstreamData: true doubles DataForSEO Labs cost; pass estimateOnly: true for a zero-cost dry-run estimate or maxCostUsd to cap spend.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"seeds": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxResearchSeedsPerCall,
				"items":       seedItem,
				"description": "Required. 1 to 5 seed objects to research.",
			},
			"resultLimit": map[string]any{
				"type":        "integer",
				"enum":        []any{150, 300, 500},
				"description": "Maximum keyword rows returned per seed: 150 (default), 300, or 500.",
			},
			"includeClickstreamData": map[string]any{
				"type":        "boolean",
				"description": "Include Clickstream-normalized search volume on supported Labs markets (2x Labs cost; ignored on local or Google Ads markets). Default false.",
			},
			"groupKeywords": map[string]any{
				"type":        "boolean",
				"description": "Group close variants/synonyms when true. Default false.",
			},
			"estimateOnly": estimateOnlyProperty(),
			"maxCostUsd":   maxCostUSDProperty(),
		}, "projectId", "seeds"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"results":               looseObjectArray(),
			"totalRows":             map[string]any{"type": "integer"},
			"totalEstimatedCostUsd": map[string]any{"type": "number"},
			"estimateOnly":          map[string]any{"type": "boolean"},
			"estimate":              objectSchema(),
		}),
		Group:             keywordsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in researchKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)

			type parsedSeed struct {
				seed         string
				locationCode *int
				languageCode *string
				locationName string
			}
			var seeds []parsedSeed
			if checkItemCount(&issues, "seeds", len(in.Seeds), maxResearchSeedsPerCall) {
				seeds = make([]parsedSeed, 0, len(in.Seeds))
				for i, s := range in.Seeds {
					base := "seeds." + strconv.Itoa(i)
					kw := strings.TrimSpace(s.Seed)
					checkRunes(&issues, base+".seed", kw, 1, maxKeywordSeedRunes)
					lang := checkOptionalLocationAndLanguage(&issues, base, s.LocationCode, s.LanguageCode)
					locName := checkOptionalLocationName(&issues, base, s.LocationName)
					seeds = append(seeds, parsedSeed{
						seed:         kw,
						locationCode: s.LocationCode,
						languageCode: lang,
						locationName: locName,
					})
				}
			}
			if in.ResultLimit != nil && !slices.Contains(researchLimits, *in.ResultLimit) {
				issues.Add("resultLimit", "must be 150, 300, or 500")
			}
			validateOptionalMaxCostUSD(&issues, in.MaxCostUSD)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Keywords == nil {
				return ToolOutput{}, fmt.Errorf("%w: keywords service is not configured", domain.ErrExternalNotConfigured)
			}

			limit := intOr(in.ResultLimit, defaultResearchResultSize)
			includeClickstream := boolOrDefault(in.IncludeClickstreamData, false)
			groupKeywords := boolOrDefault(in.GroupKeywords, false)
			estimateOnly := boolOrDefault(in.EstimateOnly, false)

			// Helper to compute combined dry-run estimate across all seeds with zero paid egress and zero DB writes.
			estimateAllSeeds := func() (external.CostEstimateReport, error) {
				var combined external.CostEstimateReport
				var totalMicro int64
				hasBudgetLimits := false
				for idx, s := range seeds {
					_, err := deps.Keywords.Research(ctx, keywords.ResearchInput{
						ProjectID:          pid,
						Keywords:           []string{s.seed},
						LocationCode:       s.locationCode,
						LanguageCode:       s.languageCode,
						LocationName:       s.locationName,
						ResultLimit:        limit,
						Mode:               keywords.ModeAuto,
						IncludeClickstream: includeClickstream,
						GroupKeywords:      groupKeywords,
						EstimateOnly:       true,
						MaxCostUSD:         in.MaxCostUSD,
					})
					var estErr *external.EstimateOnlyError
					if !errors.As(err, &estErr) {
						if err == nil {
							return external.CostEstimateReport{}, fmt.Errorf("%w: expected estimate-only response", domain.ErrEstimateOnly)
						}
						return external.CostEstimateReport{}, err
					}
					rep := estErr.Estimate
					if idx == 0 {
						combined = rep
					}
					if rep.SingleCallLimitUSD > 0 || rep.DailyLimitUSD > 0 || rep.WouldExceedSingleCall || rep.WouldExceedDaily {
						hasBudgetLimits = true
					}
					seedMicro, mErr := external.USDToMicro(rep.EstimatedUSD)
					if mErr != nil {
						return external.CostEstimateReport{}, mErr
					}
					totalMicro += seedMicro
				}
				combined.EstimatedUSD = external.MicroToUSD(totalMicro)
				if hasBudgetLimits {
					if singleMicro, mErr := external.USDToMicro(combined.SingleCallLimitUSD); mErr == nil {
						combined.WouldExceedSingleCall = totalMicro > singleMicro
					}
					if todayMicro, err1 := external.USDToMicro(combined.TodaySpendUSD); err1 == nil {
						if dailyMicro, err2 := external.USDToMicro(combined.DailyLimitUSD); err2 == nil {
							combined.WouldExceedDaily = todayMicro > dailyMicro || totalMicro > dailyMicro-todayMicro
						}
					}
				} else {
					combined.WouldExceedSingleCall = false
					combined.WouldExceedDaily = false
				}
				if in.MaxCostUSD != nil {
					if maxMicro, mErr := external.USDToMicro(*in.MaxCostUSD); mErr == nil && totalMicro > maxMicro {
						combined.WouldExceedSingleCall = true
					}
				}
				return combined, nil
			}

			if estimateOnly {
				rep, err := estimateAllSeeds()
				if err != nil {
					return ToolOutput{}, err
				}
				return estimateOnlyToolResult(pid.String(), keywordsPageURL(ctx, pid.String()), rep), nil
			}

			// Fail closed upfront across multi-seed requests so every seed is validated
			// and combined maxCostUsd, single-call, and daily caps are enforced before
			// any seed incurs paid upstream egress.
			var remainingMaxMicro int64
			hasRemainingCap := false
			if len(seeds) > 1 {
				rep, err := estimateAllSeeds()
				if err != nil {
					return ToolOutput{}, err
				}
				estMicro, err := external.USDToMicro(rep.EstimatedUSD)
				if err != nil {
					return ToolOutput{}, err
				}
				if in.MaxCostUSD != nil {
					capMicro, err := external.USDToMicro(*in.MaxCostUSD)
					if err != nil {
						return ToolOutput{}, err
					}
					if estMicro > capMicro {
						return ToolOutput{}, &external.BudgetExceededError{
							Scope:             "max_cost_override",
							Operation:         "keywords.research",
							EstimatedUSD:      rep.EstimatedUSD,
							LimitUSD:          *in.MaxCostUSD,
							TodaySpendUSD:     rep.TodaySpendUSD,
							RemainingDailyUSD: rep.RemainingDailyUSD,
						}
					}
					remainingMaxMicro = capMicro
					hasRemainingCap = true
				}
				if estMicro > 0 && rep.WouldExceedSingleCall {
					return ToolOutput{}, &external.BudgetExceededError{
						Scope:             "single_call",
						Operation:         "keywords.research",
						EstimatedUSD:      rep.EstimatedUSD,
						LimitUSD:          rep.SingleCallLimitUSD,
						TodaySpendUSD:     rep.TodaySpendUSD,
						RemainingDailyUSD: rep.RemainingDailyUSD,
					}
				}
				if estMicro > 0 && rep.WouldExceedDaily {
					return ToolOutput{}, &external.BudgetExceededError{
						Scope:             "daily",
						Operation:         "keywords.research",
						EstimatedUSD:      rep.EstimatedUSD,
						LimitUSD:          rep.DailyLimitUSD,
						TodaySpendUSD:     rep.TodaySpendUSD,
						RemainingDailyUSD: rep.RemainingDailyUSD,
					}
				}
			}

			results := make([]keywordResearchSeedResultDTO, 0, len(seeds))
			totalRows := 0
			var totalCostMicro int64

			for _, s := range seeds {
				seedMaxCost := in.MaxCostUSD
				if hasRemainingCap {
					v := external.MicroToUSD(remainingMaxMicro)
					seedMaxCost = &v
				}
				res, err := deps.Keywords.Research(ctx, keywords.ResearchInput{
					ProjectID:          pid,
					Keywords:           []string{s.seed},
					LocationCode:       s.locationCode,
					LanguageCode:       s.languageCode,
					LocationName:       s.locationName,
					ResultLimit:        limit,
					Mode:               keywords.ModeAuto,
					IncludeClickstream: includeClickstream,
					GroupKeywords:      groupKeywords,
					MaxCostUSD:         seedMaxCost,
				})
				if err != nil {
					return ToolOutput{}, err
				}
				rowsDTO := toKeywordResearchRowDTOs(res.Rows)
				totalRows += len(rowsDTO)
				if cMicro, mErr := external.USDToMicro(res.EstimatedCostUSD); mErr == nil {
					totalCostMicro += cMicro
					if hasRemainingCap {
						if cMicro >= remainingMaxMicro {
							remainingMaxMicro = 0
						} else {
							remainingMaxMicro -= cMicro
						}
					}
				}
				results = append(results, keywordResearchSeedResultDTO{
					Seed:             s.seed,
					Rows:             rowsDTO,
					Source:           res.Source,
					UsedFallback:     res.UsedFallback,
					Provider:         string(res.Provider),
					Localized:        res.Localized,
					LocationName:     res.LocationName,
					CacheHit:         res.CacheHit,
					EstimatedCostUSD: res.EstimatedCostUSD,
				})
			}

			dto := researchKeywordsOutput{
				Results:               results,
				TotalRows:             totalRows,
				TotalEstimatedCostUSD: external.MicroToUSD(totalCostMicro),
			}

			sections := make([]string, 0, len(results)+1)
			sections = append(sections, fmt.Sprintf(
				"Keyword research completed for %d %s (%d total rows, estimated $%.4f USD).",
				len(results), plural(len(results), "seed"), totalRows, dto.TotalEstimatedCostUSD,
			))
			for _, sr := range results {
				head := fmt.Sprintf("Seed %q (%d rows, provider=%s, source=%s, localized=%v, cacheHit=%v):",
					sr.Seed, len(sr.Rows), sr.Provider, sr.Source, sr.Localized, sr.CacheHit)
				if len(sr.Rows) == 0 {
					sections = append(sections, head+" no rows returned.")
					continue
				}
				sections = append(sections, head+"\n"+formatKeywordMetricTable(sr.Rows))
			}

			return ToolOutput{
				Text:              strings.Join(sections, "\n\n"),
				StructuredContent: dto,
				Meta:              keywordsMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 5. save_keywords

type monthlySearchPointWire struct {
	Year         *int `json:"year"`
	Month        *int `json:"month"`
	SearchVolume *int `json:"searchVolume"`
}

type saveKeywordMetricWire struct {
	Keyword           string                   `json:"keyword"`
	LocationCode      *int                     `json:"locationCode"`
	LanguageCode      *string                  `json:"languageCode"`
	SearchVolume      *int                     `json:"searchVolume"`
	CPC               *float64                 `json:"cpc"`
	Competition       *float64                 `json:"competition"`
	KeywordDifficulty *int                     `json:"keywordDifficulty"`
	Intent            *string                  `json:"intent"`
	MonthlySearches   []monthlySearchPointWire `json:"monthlySearches"`
}

type saveKeywordsArgs struct {
	ProjectID    string                   `json:"projectId"`
	Keywords     []string                 `json:"keywords"`
	Metrics      *[]saveKeywordMetricWire `json:"metrics"`
	Tags         *[]string                `json:"tags"`
	TagMode      *string                  `json:"tagMode"`
	LocationCode *int                     `json:"locationCode"`
	LanguageCode *string                  `json:"languageCode"`
}

func saveKeywordsTool(deps KeywordsToolDeps, lookup ProjectGetter) ToolDefinition {
	monthlyPointSchema := closedOp(map[string]any{
		"year":         intSchema("Calendar year (1970-2100).", 1970, 2100),
		"month":        intSchema("Calendar month (1-12).", 1, 12),
		"searchVolume": intSchema("Monthly search volume (>= 0).", 0),
	}, "year", "month", "searchVolume")
	metricItemSchema := closedOp(map[string]any{
		"keyword":      boundedString(1, maxKeywordSeedRunes),
		"locationCode": intSchema("Optional national country location code.", 1),
		"languageCode": boundedString(minLanguageCodeRunes, maxLanguageCodeRunes),
		"searchVolume": map[string]any{"anyOf": []any{map[string]any{"type": "integer", "minimum": 0}, map[string]any{"type": "null"}}},
		"cpc":          map[string]any{"anyOf": []any{map[string]any{"type": "number", "minimum": 0}, map[string]any{"type": "null"}}},
		"competition":  map[string]any{"anyOf": []any{map[string]any{"type": "number", "minimum": 0, "maximum": 1}, map[string]any{"type": "null"}}},
		"keywordDifficulty": map[string]any{
			"anyOf": []any{map[string]any{"type": "integer", "minimum": 0, "maximum": 100}, map[string]any{"type": "null"}},
		},
		"intent": map[string]any{
			"anyOf": []any{map[string]any{"type": "string", "enum": keywordIntents}, map[string]any{"type": "null"}},
		},
		"monthlySearches": map[string]any{"type": "array", "items": monthlyPointSchema},
	}, "keyword")

	return ToolDefinition{
		Name:  "save_keywords",
		Title: "Save keywords",
		Description: "Save 1 to 100 keywords into a project's saved keywords list with optional tags (append or replace) and optional national keyword metrics. " +
			"Omit metrics when saving keywords from localized city/county research so national metrics are never overwritten with local figures. Uses no credits.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"keywords": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxMCPSaveKeywords,
				"items":       boundedString(1, maxKeywordSeedRunes),
				"description": "Required. 1 to 100 keywords to save.",
			},
			"metrics": map[string]any{
				"type":        "array",
				"maxItems":    maxMCPSaveKeywords,
				"items":       metricItemSchema,
				"description": "Optional national metrics to upsert alongside saved keywords (up to 100 items).",
			},
			"tags": map[string]any{
				"type":        "array",
				"maxItems":    maxSavedTagsPerCall,
				"items":       boundedString(1, keywords.MaxTagNameRunes),
				"description": "Optional tag names to apply (up to 20 tags, each 1-64 characters).",
			},
			"tagMode":      enumSchema(saveKeywordTagModes, "How tags are applied to existing saved keywords: \"append\" (default) or \"replace\" (requires at least one tag)."),
			"locationCode": intSchema("Optional country location code. Defaults to the project default market.", 1),
			"languageCode": map[string]any{
				"type":        "string",
				"minLength":   minLanguageCodeRunes,
				"maxLength":   maxLanguageCodeRunes,
				"description": "Optional language code. Defaults to the project or country default language.",
			},
		}, "projectId", "keywords"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"savedKeywordIds": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"savedCount":      map[string]any{"type": "integer"},
		}),
		Group:             keywordsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in saveKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)

			var kws []string
			if checkItemCount(&issues, "keywords", len(in.Keywords), maxMCPSaveKeywords) {
				kws = make([]string, 0, len(in.Keywords))
				for i, raw := range in.Keywords {
					clean := strings.TrimSpace(raw)
					checkRunes(&issues, "keywords."+strconv.Itoa(i), clean, 1, maxKeywordSeedRunes)
					kws = append(kws, clean)
				}
			}

			var tagNames []string
			if in.Tags != nil {
				list := *in.Tags
				if len(list) > maxSavedTagsPerCall {
					issues.Add("tags", "must contain at most "+strconv.Itoa(maxSavedTagsPerCall)+" items")
				}
				tagNames = make([]string, 0, len(list))
				for i, raw := range list {
					clean := strings.TrimSpace(raw)
					checkRunes(&issues, "tags."+strconv.Itoa(i), clean, 1, keywords.MaxTagNameRunes)
					tagNames = append(tagNames, clean)
				}
			}

			checkEnum(&issues, "tagMode", in.TagMode, saveKeywordTagModes)
			langPtr := checkOptionalLocationAndLanguage(&issues, "", in.LocationCode, in.LanguageCode)

			var metrics []keywords.KeywordMetricUpsert
			if in.Metrics != nil {
				list := *in.Metrics
				if len(list) > maxMCPSaveKeywords {
					issues.Add("metrics", "must contain at most "+strconv.Itoa(maxMCPSaveKeywords)+" items")
				}
				metrics = make([]keywords.KeywordMetricUpsert, 0, len(list))
				for i, m := range list {
					base := "metrics." + strconv.Itoa(i)
					mkw := strings.TrimSpace(m.Keyword)
					checkRunes(&issues, base+".keyword", mkw, 1, maxKeywordSeedRunes)
					mlangPtr := checkOptionalLocationAndLanguage(&issues, base, m.LocationCode, m.LanguageCode)
					checkMinInt(&issues, base+".searchVolume", m.SearchVolume, 0)
					if m.CPC != nil && (math.IsNaN(*m.CPC) || math.IsInf(*m.CPC, 0) || *m.CPC < 0) {
						issues.Add(base+".cpc", "must be a non-negative finite number")
					}
					if m.Competition != nil && (math.IsNaN(*m.Competition) || math.IsInf(*m.Competition, 0) || *m.Competition < 0 || *m.Competition > 1) {
						issues.Add(base+".competition", "must be between 0 and 1")
					}
					checkIntRange(&issues, base+".keywordDifficulty", m.KeywordDifficulty, 0, 100)
					checkEnum(&issues, base+".intent", m.Intent, keywordIntents)

					monthly := make([]keywords.MonthlySearchPoint, 0, len(m.MonthlySearches))
					for j, pt := range m.MonthlySearches {
						ptBase := base + ".monthlySearches." + strconv.Itoa(j)
						if pt.Year == nil {
							issues.Add(ptBase+".year", reasonRequired)
						} else if *pt.Year < 1970 || *pt.Year > 2100 {
							issues.Add(ptBase+".year", "must be between 1970 and 2100")
						}
						if pt.Month == nil {
							issues.Add(ptBase+".month", reasonRequired)
						} else if *pt.Month < 1 || *pt.Month > 12 {
							issues.Add(ptBase+".month", "must be between 1 and 12")
						}
						if pt.SearchVolume == nil {
							issues.Add(ptBase+".searchVolume", reasonRequired)
						} else if *pt.SearchVolume < 0 {
							issues.Add(ptBase+".searchVolume", "must be at least 0")
						}
						if pt.Year != nil && pt.Month != nil && pt.SearchVolume != nil {
							monthly = append(monthly, keywords.MonthlySearchPoint{
								Year:         *pt.Year,
								Month:        *pt.Month,
								SearchVolume: *pt.SearchVolume,
							})
						}
					}
					metrics = append(metrics, keywords.KeywordMetricUpsert{
						Keyword:           mkw,
						LocationCode:      intOr(m.LocationCode, 0),
						LanguageCode:      strOr(mlangPtr, ""),
						SearchVolume:      m.SearchVolume,
						CPC:               m.CPC,
						Competition:       m.Competition,
						KeywordDifficulty: m.KeywordDifficulty,
						Intent:            m.Intent,
						MonthlySearches:   monthly,
					})
				}
			}

			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Keywords == nil {
				return ToolOutput{}, fmt.Errorf("%w: keywords service is not configured", domain.ErrExternalNotConfigured)
			}

			ids, err := deps.Keywords.Save(ctx, keywords.SaveKeywordsBatchInput{
				ProjectID:    pid,
				Keywords:     kws,
				LocationCode: intOr(in.LocationCode, 0),
				LanguageCode: strOr(langPtr, ""),
				TagNames:     tagNames,
				TagMode:      strOr(in.TagMode, ""),
				Metrics:      metrics,
			})
			if err != nil {
				return ToolOutput{}, err
			}

			idStrings := make([]string, len(ids))
			for i, id := range ids {
				idStrings[i] = id.String()
			}
			return ToolOutput{
				Text: fmt.Sprintf("Saved %d %s.", len(idStrings), plural(len(idStrings), "keyword")),
				StructuredContent: saveKeywordsOutput{
					SavedKeywordIDs: idStrings,
					SavedCount:      len(idStrings),
				},
				Meta: keywordsMeta(ctx, pid.String()),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 6. get_keyword_metrics

type getKeywordMetricsArgs struct {
	ProjectID              string   `json:"projectId"`
	Keywords               []string `json:"keywords"`
	LocationCode           *int     `json:"locationCode"`
	LanguageCode           *string  `json:"languageCode"`
	LocationName           *string  `json:"locationName"`
	SortBy                 *string  `json:"sortBy"`
	IncludeMonthlyTrends   *bool    `json:"includeMonthlyTrends"`
	IncludeClickstreamData *bool    `json:"includeClickstreamData"`
	EstimateOnly           *bool    `json:"estimateOnly"`
	MaxCostUSD             *float64 `json:"maxCostUsd"`
}

func getKeywordMetricsTool(deps KeywordsToolDeps, lookup ProjectGetter) ToolDefinition {
	return ToolDefinition{
		Name:  "get_keyword_metrics",
		Title: "Get keyword metrics",
		Description: "Fetch search volume, monthly trends, CPC, competition, keyword difficulty, and search intent for 1 to 700 keywords (each up to 80 characters) in a national market or with an exact city/county locationName override. " +
			"Uses paid external data with USD budget guardrails; pass estimateOnly: true for a zero-cost dry-run estimate or maxCostUsd to cap spend.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"keywords": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    maxMCPMetricKeywords,
				"items":       boundedString(1, maxMCPMetricKeywordRunes),
				"description": "Required. 1 to 700 keywords to measure (each 1-80 characters).",
			},
			"locationCode": intSchema("Optional country location code. Defaults to the project default market.", 1),
			"languageCode": map[string]any{
				"type":        "string",
				"minLength":   minLanguageCodeRunes,
				"maxLength":   maxLanguageCodeRunes,
				"description": "Optional language code. Defaults to the project or country default language.",
			},
			"locationName": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   maxKeywordLocationRunes,
				"description": "Optional exact sub-country city/county location name for local Google Ads volume override.",
			},
			"sortBy": enumSchema(keywordMetricSortFields, "Optional sort field: search_volume, keyword_difficulty, cpc, or competition."),
			"includeMonthlyTrends": map[string]any{
				"type":        "boolean",
				"description": "Include 12-month historical volume trends in each row. Default true.",
			},
			"includeClickstreamData": map[string]any{
				"type":        "boolean",
				"description": "Include Clickstream-normalized search volume on supported Labs markets (2x Labs cost; ignored on local or Google Ads markets). Default false.",
			},
			"estimateOnly": estimateOnlyProperty(),
			"maxCostUsd":   maxCostUSDProperty(),
		}, "projectId", "keywords"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"rows":               looseObjectArray(),
			"missingVolumeCount": map[string]any{"type": "integer"},
			"degraded":           map[string]any{"type": "boolean"},
			"estimatedCostUsd":   map[string]any{"type": "number"},
			"estimateOnly":       map[string]any{"type": "boolean"},
			"estimate":           objectSchema(),
		}),
		Group:             keywordsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getKeywordMetricsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)

			var kws []string
			if checkItemCount(&issues, "keywords", len(in.Keywords), maxMCPMetricKeywords) {
				kws = make([]string, 0, len(in.Keywords))
				for i, raw := range in.Keywords {
					clean := strings.TrimSpace(raw)
					checkRunes(&issues, "keywords."+strconv.Itoa(i), clean, 1, maxMCPMetricKeywordRunes)
					kws = append(kws, clean)
				}
			}
			langPtr := checkOptionalLocationAndLanguage(&issues, "", in.LocationCode, in.LanguageCode)
			locName := checkOptionalLocationName(&issues, "", in.LocationName)
			checkEnum(&issues, "sortBy", in.SortBy, keywordMetricSortFields)
			validateOptionalMaxCostUSD(&issues, in.MaxCostUSD)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireProject(ctx, lookup, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.Keywords == nil {
				return ToolOutput{}, fmt.Errorf("%w: keywords service is not configured", domain.ErrExternalNotConfigured)
			}

			res, err := deps.Keywords.GetKeywordMetrics(ctx, keywords.GetKeywordMetricsInput{
				ProjectID:            pid,
				Keywords:             kws,
				LocationCode:         in.LocationCode,
				LanguageCode:         langPtr,
				LocationName:         locName,
				IncludeClickstream:   boolOrDefault(in.IncludeClickstreamData, false),
				IncludeMonthlyTrends: in.IncludeMonthlyTrends,
				SortBy:               strOr(in.SortBy, ""),
				EstimateOnly:         boolOrDefault(in.EstimateOnly, false),
				MaxCostUSD:           in.MaxCostUSD,
			})
			if err != nil {
				var estErr *external.EstimateOnlyError
				if errors.As(err, &estErr) {
					return estimateOnlyToolResult(pid.String(), keywordsPageURL(ctx, pid.String()), estErr.Estimate), nil
				}
				return ToolOutput{}, err
			}

			rowsDTO := toKeywordResearchRowDTOs(res.Rows)
			dto := getKeywordMetricsOutput{
				Rows:               rowsDTO,
				MissingVolumeCount: res.MissingVolumeCount,
				Degraded:           res.Degraded,
				EstimatedCostUSD:   res.EstimatedCostUSD,
			}
			header := fmt.Sprintf("Keyword metrics (%d %s, missingVolume=%d, degraded=%v, estimated $%.4f USD).",
				len(rowsDTO), plural(len(rowsDTO), "row"), res.MissingVolumeCount, res.Degraded, res.EstimatedCostUSD)
			text := header
			if len(rowsDTO) > 0 {
				text += "\n" + formatKeywordMetricTable(rowsDTO)
			}
			return ToolOutput{
				Text:              text,
				StructuredContent: dto,
				Meta:              keywordsMeta(ctx, pid.String()),
			}, nil
		},
	}
}
