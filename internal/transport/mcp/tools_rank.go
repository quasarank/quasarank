package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

// RankToolDeps are the services behind the Group 5 rank_tracking tools. A nil
// Rank is allowed for listing; handlers require it.
type RankToolDeps struct {
	Rank rank.Service
}

const rankGroup = "rank_tracking"

const (
	defaultRankReadLimit     = 100
	maxRankTrackerLimit      = 1000
	maxRankHistoryLimit      = 500
	maxRankDomainRunes       = 255
	maxRankLocationNameRunes = 200
	maxRankTimezoneRunes     = 64
	rankCreditUSD            = 0.001
)

var (
	errRankUnavailable = errors.New("mcptransport: rank service is not configured")

	rankDeviceSelections = []string{rank.DeviceDesktop, rank.DeviceMobile, rank.DevicesBoth}
	rankReadDevices      = []string{rank.DeviceDesktop, rank.DeviceMobile}
	rankIntervals        = []string{rank.IntervalManual, rank.IntervalDaily, rank.IntervalWeekly, rank.IntervalMonthly}
)

// RankTools returns the 8 Group 5 rank_tracking tool definitions. Constructing
// and listing them never dereferences deps or projects.
func RankTools(deps RankToolDeps, projects *projects.Service) []ToolDefinition {
	h := rankHandlers{deps: deps, projects: projects}
	return []ToolDefinition{
		createRankTrackerTool(h),
		getRankTrackerTool(h),
		getRankHistoryTool(h),
		addRankTrackingKeywordsTool(h),
		removeRankTrackingKeywordsTool(h),
		pinRankTrackingKeywordsTool(h),
		estimateRankTrackerCostTool(h),
		runRankTrackerTool(h),
	}
}

// rankHandlers carries the dependencies shared by every rank_tracking handler.
type rankHandlers struct {
	deps     RankToolDeps
	projects *projects.Service
}

// service rejects an unknown project with not_found, then returns the rank service.
func (h rankHandlers) service(ctx context.Context, pid uuid.UUID) (rank.Service, error) {
	if err := requireKnownProject(ctx, h.projects, pid); err != nil {
		return nil, err
	}
	if h.deps.Rank == nil {
		return nil, errRankUnavailable
	}
	return h.deps.Rank, nil
}

// ---------------------------------------------------------------------------
// Shared helpers.

func rankMeta(ctx context.Context, pid uuid.UUID) map[string]any {
	return map[string]any{"projectId": pid.String(), "url": baseURL(ctx) + "/projects/" + pid.String() + "/rank-tracking"}
}

func rankTrackerIDProperty(required bool) map[string]any {
	desc := "Optional. A rank tracker ID from get_rank_tracker; omit to list the project's trackers."
	if required {
		desc = "Required. The rank tracker ID from create_rank_tracker or get_rank_tracker."
	}
	return map[string]any{"type": "string", "pattern": UUIDPattern, "description": desc}
}

func rankKeywordIDsProperty(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"minItems":    1,
		"maxItems":    rank.MaxKeywordsPerConfig,
		"items":       map[string]any{"type": "string", "pattern": UUIDPattern},
		"description": desc,
	}
}

func multipleOfIntSchema(description string, minV, maxV, step int) map[string]any {
	s := intSchema(description, minV, maxV)
	s["multipleOf"] = step
	return s
}

// parseRankKeywordIDs parses 1..MaxKeywordsPerConfig keyword UUIDs at path.
func parseRankKeywordIDs(issues *InputIssues, path string, raw []string) []uuid.UUID {
	if !checkItemCount(issues, path, len(raw), rank.MaxKeywordsPerConfig) {
		return nil
	}
	ids := make([]uuid.UUID, len(raw))
	for i, s := range raw {
		ids[i] = ParseUUIDArg(issues, path+"."+strconv.Itoa(i), s)
	}
	return ids
}

func rankCredits(n int) string {
	if n == 1 {
		return "1 credit"
	}
	return strconv.Itoa(n) + " credits"
}

func rankPositionCell(p *int) string {
	if p == nil {
		return emptyCell
	}
	return strconv.Itoa(*p)
}

func rankDeltaCell(d *int) string {
	switch {
	case d == nil:
		return emptyCell
	case *d > 0:
		return "+" + strconv.Itoa(*d)
	default:
		return strconv.Itoa(*d)
	}
}

func rankMarket(t rankTrackerDTO) string {
	m := t.CountryCode + "/" + t.LanguageCode
	if t.LocationName != nil {
		m += " " + *t.LocationName
	}
	return m
}

// ---------------------------------------------------------------------------
// Wire DTOs (camelCase only; the service snake_case tags never reach MCP, and
// no DTO carries projectId).

type rankTrackerDTO struct {
	ID                  string  `json:"id"`
	Domain              string  `json:"domain"`
	CountryCode         string  `json:"countryCode"`
	LocationCode        int     `json:"locationCode"`
	LanguageCode        string  `json:"languageCode"`
	LocationName        *string `json:"locationName"`
	Devices             string  `json:"devices"`
	SerpDepth           int     `json:"serpDepth"`
	ScheduleInterval    string  `json:"scheduleInterval"`
	ScheduleTimezone    string  `json:"scheduleTimezone"`
	CronExpr            *string `json:"cronExpr"`
	IsActive            bool    `json:"isActive"`
	KeywordCount        *int    `json:"keywordCount,omitempty"`
	LastSuccessfulRunAt *string `json:"lastSuccessfulRunAt"`
	NextCheckAt         *string `json:"nextCheckAt"`
	LastSkipReason      *string `json:"lastSkipReason"`
	CreatedAt           string  `json:"createdAt"`
	UpdatedAt           string  `json:"updatedAt"`
}

func toRankTrackerDTO(c rank.Config, keywordCount *int) rankTrackerDTO {
	return rankTrackerDTO{
		ID:                  c.ID.String(),
		Domain:              c.Domain,
		CountryCode:         c.CountryCode,
		LocationCode:        c.LocationCode,
		LanguageCode:        c.LanguageCode,
		LocationName:        c.LocationName,
		Devices:             c.Devices,
		SerpDepth:           c.SERPDepth,
		ScheduleInterval:    c.ScheduleInterval,
		ScheduleTimezone:    c.ScheduleTimezone,
		CronExpr:            c.CronExpr,
		IsActive:            c.IsActive,
		KeywordCount:        keywordCount,
		LastSuccessfulRunAt: formatOptionalTime(c.LastSuccessfulRunAt),
		NextCheckAt:         formatOptionalTime(c.NextCheckAt),
		LastSkipReason:      c.LastSkipReason,
		CreatedAt:           formatTime(c.CreatedAt),
		UpdatedAt:           formatTime(c.UpdatedAt),
	}
}

type rankRunDTO struct {
	ID                  string  `json:"id"`
	JobID               *string `json:"jobId"`
	Trigger             string  `json:"trigger"`
	Status              string  `json:"status"`
	KeywordsTotal       int     `json:"keywordsTotal"`
	KeywordsChecked     int     `json:"keywordsChecked"`
	KeywordCount        int     `json:"keywordCount"`
	EstimatedCostUSD    float64 `json:"estimatedCostUsd"`
	ActualCostUSD       float64 `json:"actualCostUsd"`
	ErrorMessage        *string `json:"errorMessage"`
	StartedAt           string  `json:"startedAt"`
	CompletedAt         *string `json:"completedAt"`
	LastSuccessfulRunAt *string `json:"lastSuccessfulRunAt"`
	LastRunCompletedAt  *string `json:"lastRunCompletedAt"`
	LastRunIncomplete   bool    `json:"lastRunIncomplete"`
	IsDelayed           bool    `json:"isDelayed"`
	MaybeStale          bool    `json:"maybeStale"`
	StaleReason         *string `json:"staleReason"`
}

func toRankRunDTO(r *rank.RunStatus) *rankRunDTO {
	if r == nil {
		return nil
	}
	var job *string
	if r.JobID != nil {
		s := r.JobID.String()
		job = &s
	}
	return &rankRunDTO{
		ID:                  r.ID.String(),
		JobID:               job,
		Trigger:             r.Trigger,
		Status:              r.Status,
		KeywordsTotal:       r.KeywordsTotal,
		KeywordsChecked:     r.KeywordsChecked,
		KeywordCount:        r.KeywordCount,
		EstimatedCostUSD:    r.EstimatedCostUSD,
		ActualCostUSD:       r.ActualCostUSD,
		ErrorMessage:        r.ErrorMessage,
		StartedAt:           formatTime(r.StartedAt),
		CompletedAt:         formatOptionalTime(r.CompletedAt),
		LastSuccessfulRunAt: formatOptionalTime(r.LastSuccessfulRunAt),
		LastRunCompletedAt:  formatOptionalTime(r.LastRunCompletedAt),
		LastRunIncomplete:   r.LastRunIncomplete,
		IsDelayed:           r.IsDelayed,
		MaybeStale:          r.MaybeStale,
		StaleReason:         r.StaleReason,
	}
}

type rankResultRowDTO struct {
	KeywordID         string   `json:"keywordId"`
	Keyword           string   `json:"keyword"`
	MatchCase         bool     `json:"matchCase"`
	Device            string   `json:"device"`
	Position          *int     `json:"position"`
	PreviousPosition  *int     `json:"previousPosition"`
	Delta             *int     `json:"delta"`
	URL               *string  `json:"url"`
	SerpFeatures      []string `json:"serpFeatures"`
	CheckedAt         *string  `json:"checkedAt"`
	Pinned            bool     `json:"pinned"`
	PinnedAt          *string  `json:"pinnedAt"`
	SearchVolume      *int     `json:"searchVolume"`
	KeywordDifficulty *int     `json:"keywordDifficulty"`
	CPC               *float64 `json:"cpc"`
	GoogleSerpURL     string   `json:"googleSerpUrl"`
}

func toRankResultRowDTO(r rank.RankResultRow) rankResultRowDTO {
	features := r.SERPFeatures
	if features == nil {
		features = []string{}
	}
	return rankResultRowDTO{
		KeywordID:         r.KeywordID.String(),
		Keyword:           r.Keyword,
		MatchCase:         r.MatchCase,
		Device:            r.Device,
		Position:          r.Position,
		PreviousPosition:  r.PreviousPosition,
		Delta:             r.Delta,
		URL:               r.URL,
		SerpFeatures:      features,
		CheckedAt:         formatOptionalTime(r.CheckedAt),
		Pinned:            r.PinnedAt != nil,
		PinnedAt:          formatOptionalTime(r.PinnedAt),
		SearchVolume:      r.SearchVolume,
		KeywordDifficulty: r.KeywordDifficulty,
		CPC:               r.CPC,
		GoogleSerpURL:     r.GoogleSERPURL,
	}
}

// RankTrackerStructuredContentPage is the canonical get_rank_tracker payload
// with an explicit row window, shared by the tool handler and the
// rank_overview embed so the two can never drift (R50-F3). A nil latest gives
// the list form {configs}, which ignores the window; a non-nil latest gives
// the single-tracker page {tracker, comparePeriod, run, rows, offset, limit,
// total}.
func RankTrackerStructuredContentPage(configs []rank.ConfigSummary, latest *rank.LatestResultsResponse, offset, limit int) map[string]any {
	return rankTrackerContent(configs, latest, offset, limit)
}

// rankTrackerContent builds the get_rank_tracker payload with the caller's
// row window. Rows keep the service order (pinned first); total counts every
// row before paging.
func rankTrackerContent(configs []rank.ConfigSummary, latest *rank.LatestResultsResponse, offset, limit int) map[string]any {
	if latest == nil {
		out := make([]rankTrackerDTO, 0, len(configs))
		for _, c := range configs {
			count := c.KeywordCount
			out = append(out, toRankTrackerDTO(c.Config, &count))
		}
		return map[string]any{"configs": out}
	}
	total := len(latest.Rows)
	start := min(max(offset, 0), total)
	end := min(start+max(limit, 0), total)
	rows := make([]rankResultRowDTO, 0, end-start)
	for _, r := range latest.Rows[start:end] {
		rows = append(rows, toRankResultRowDTO(r))
	}
	distinct := make(map[uuid.UUID]struct{}, total)
	for _, r := range latest.Rows {
		distinct[r.KeywordID] = struct{}{}
	}
	keywordCount := len(distinct)
	return map[string]any{
		"tracker":       toRankTrackerDTO(latest.Config, &keywordCount),
		"comparePeriod": latest.ComparePeriod,
		"run":           toRankRunDTO(latest.Run),
		"rows":          rows,
		"offset":        offset,
		"limit":         limit,
		"total":         total,
	}
}

func rankTrackerOutputSchemaProperties() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"id": map[string]any{"type": "string"}, "domain": map[string]any{"type": "string"}},
	}
}

// ---------------------------------------------------------------------------
// 1. create_rank_tracker

type rankScheduleTimeArgs struct {
	Hour     *int    `json:"hour"`
	Minute   *int    `json:"minute"`
	Weekday  *int    `json:"weekday"`
	TimeZone *string `json:"timeZone"`
}

type createRankTrackerArgs struct {
	ProjectID        string                `json:"projectId"`
	Domain           *string               `json:"domain"`
	LocationCode     *int                  `json:"locationCode"`
	LanguageCode     *string               `json:"languageCode"`
	LocationName     *string               `json:"locationName"`
	Devices          *string               `json:"devices"`
	SerpDepth        *int                  `json:"serpDepth"`
	ScheduleInterval *string               `json:"scheduleInterval"`
	ScheduleTime     *rankScheduleTimeArgs `json:"scheduleTime"`
}

func createRankTrackerTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "create_rank_tracker",
		Title: "Create rank tracker",
		Description: "Create (or reactivate) a Google organic rank tracker for a domain in one market. Defaults: the project's domain and market, devices \"mobile\", serpDepth 40 and scheduleInterval \"manual\". " +
			"A scheduled tracker (daily, weekly or monthly) runs paid checks on its own; scheduleTime {hour, minute, weekday?, timeZone?} is rejected on manual and needs weekday on weekly. " +
			"Creating a tracker is free and never starts a check: add keywords with add_rank_tracking_keywords, price with estimate_rank_tracker_cost, then run_rank_tracker.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"domain": map[string]any{
				"type": "string", "minLength": 1, "maxLength": maxRankDomainRunes,
				"description": "Optional domain to track. Defaults to the project's domain.",
			},
			"locationCode": intSchema("Optional DataForSEO country location code (for example 2840 for the US). Defaults to the project market.", 1),
			"languageCode": domainLanguageCodeProperty(),
			"locationName": map[string]any{
				"type": "string", "minLength": 1, "maxLength": maxRankLocationNameRunes,
				"description": "Optional sub-national SERP location (exact name from search_serp_locations, for example \"Austin,Texas,United States\").",
			},
			"devices":          enumSchema(rankDeviceSelections, `Devices to check: "desktop", "mobile" (default) or "both".`),
			"serpDepth":        multipleOfIntSchema("SERP depth to scan: 10 to 100 in steps of 10 (default 40). Deeper scans cost more.", 10, 100, 10),
			"scheduleInterval": enumSchema(rankIntervals, `Check cadence: "manual" (default), "daily", "weekly" or "monthly".`),
			"scheduleTime": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"hour", "minute"},
				"description":          "Optional wall-clock time of scheduled checks. Not allowed on manual; weekday is required on weekly. Omitted on a scheduled tracker, a random early-morning UTC time is picked.",
				"properties": map[string]any{
					"hour":     intSchema("Hour 0 to 23.", 0, 23),
					"minute":   intSchema("Minute 0 to 59.", 0, 59),
					"weekday":  intSchema("Weekday 0 (Sunday) to 6; required on weekly.", 0, 6),
					"timeZone": map[string]any{"type": "string", "maxLength": maxRankTimezoneRunes, "description": "IANA time zone such as \"Europe/Berlin\". Defaults to UTC."},
				},
			},
		}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"tracker": rankTrackerOutputSchemaProperties(),
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in createRankTrackerArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			checkOptionalBoundedRunes(&issues, "domain", in.Domain, 1, maxRankDomainRunes)
			checkMinInt(&issues, "locationCode", in.LocationCode, 1)
			checkOptionalBoundedRunes(&issues, "languageCode", in.LanguageCode, minLanguageCodeRunes, maxLanguageCodeRunes)
			checkOptionalBoundedRunes(&issues, "locationName", in.LocationName, 1, maxRankLocationNameRunes)
			checkEnum(&issues, "devices", in.Devices, rankDeviceSelections)
			if in.SerpDepth != nil && rank.ValidateSERPDepth(*in.SerpDepth) != nil {
				issues.Add("serpDepth", "must be 10 to 100 in steps of 10")
			}
			checkEnum(&issues, "scheduleInterval", in.ScheduleInterval, rankIntervals)
			var st *rank.ScheduleTime
			if in.ScheduleTime != nil {
				st = parseRankScheduleTime(&issues, in.ScheduleTime)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			cfg, err := svc.CreateConfig(ctx, pid, rank.CreateConfigRequest{
				Domain:           strings.TrimSpace(strOr(in.Domain, "")),
				LocationCode:     in.LocationCode,
				LanguageCode:     trimStringPtr(in.LanguageCode),
				LocationName:     in.LocationName,
				Devices:          in.Devices,
				SERPDepth:        in.SerpDepth,
				ScheduleInterval: in.ScheduleInterval,
				ScheduleTime:     st,
				Surface:          rank.SurfaceMCP,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			dto := toRankTrackerDTO(cfg, nil)
			text := fmt.Sprintf("Created rank tracker %s for %s (%s, devices %s, depth %d, schedule %s).\n"+
				"Next: add keywords with add_rank_tracking_keywords, price a check with estimate_rank_tracker_cost, then run_rank_tracker.",
				dto.ID, dto.Domain, rankMarket(dto), dto.Devices, dto.SerpDepth, dto.ScheduleInterval)
			return ToolOutput{Text: text, StructuredContent: map[string]any{"tracker": dto}, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

// parseRankScheduleTime checks the scheduleTime bounds and maps timeZone onto
// rank.ScheduleTime.Timezone. The service checks the interval rules.
func parseRankScheduleTime(issues *InputIssues, in *rankScheduleTimeArgs) *rank.ScheduleTime {
	if in.Hour == nil {
		issues.Add("scheduleTime.hour", reasonRequired)
	}
	if in.Minute == nil {
		issues.Add("scheduleTime.minute", reasonRequired)
	}
	checkIntRange(issues, "scheduleTime.hour", in.Hour, 0, 23)
	checkIntRange(issues, "scheduleTime.minute", in.Minute, 0, 59)
	checkIntRange(issues, "scheduleTime.weekday", in.Weekday, 0, 6)
	checkOptionalRunes(issues, "scheduleTime.timeZone", in.TimeZone, maxRankTimezoneRunes)
	return &rank.ScheduleTime{
		Weekday:  in.Weekday,
		Hour:     intOr(in.Hour, 0),
		Minute:   intOr(in.Minute, 0),
		Timezone: strOr(in.TimeZone, ""),
	}
}

// ---------------------------------------------------------------------------
// 2. get_rank_tracker

type getRankTrackerArgs struct {
	ProjectID string  `json:"projectId"`
	TrackerID *string `json:"trackerId"`
	Offset    *int    `json:"offset"`
	Limit     *int    `json:"limit"`
}

var rankTrackerHeaders = []string{"id", "domain", "market", "devices", "depth", "schedule", "keywords", "last ok"}
var rankResultHeaders = []string{"keyword", "device", "pos", "delta", "url"}

func getRankTrackerTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "get_rank_tracker",
		Title: "Get rank tracker",
		Description: "Without trackerId, list the project's active rank trackers with their keyword counts. With trackerId, read the latest Google positions of every tracked keyword and device (pinned keywords first) with 7-day deltas, " +
			"the ranking URL, SERP features, a localized googleSerpUrl to verify each position by hand, and the latest run status (isDelayed, maybeStale, staleReason, keywordCount, lastRunCompletedAt, lastRunIncomplete). " +
			"Rows page with offset and limit (default 100). Free; reads stored results only.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"trackerId": rankTrackerIDProperty(false),
			"offset":    intSchema("Zero-based row offset when trackerId is set (default 0).", 0),
			"limit":     intSchema("Rows to return when trackerId is set: 1 to 1000 (default 100).", 1, maxRankTrackerLimit),
		}, "projectId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"configs":       looseObjectArray(),
			"tracker":       rankTrackerOutputSchemaProperties(),
			"comparePeriod": map[string]any{"type": "string"},
			"run":           map[string]any{"type": []any{"object", "null"}},
			"rows":          looseObjectArray(),
			"offset":        map[string]any{"type": "integer"},
			"limit":         map[string]any{"type": "integer"},
			"total":         map[string]any{"type": "integer"},
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getRankTrackerArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			var tid uuid.UUID
			if in.TrackerID != nil {
				tid = ParseUUIDArg(&issues, "trackerId", *in.TrackerID)
			}
			checkMinInt(&issues, "offset", in.Offset, 0)
			checkIntRange(&issues, "limit", in.Limit, 1, maxRankTrackerLimit)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			if in.TrackerID == nil {
				configs, err := svc.ListConfigs(ctx, pid)
				if err != nil {
					return ToolOutput{}, err
				}
				sc := RankTrackerStructuredContentPage(configs, nil, 0, 0)
				return ToolOutput{Text: formatRankTrackerList(sc["configs"].([]rankTrackerDTO)), StructuredContent: sc, Meta: rankMeta(ctx, pid)}, nil
			}
			latest, err := svc.GetLatestResults(ctx, pid, tid, rank.DefaultComparePeriod)
			if err != nil {
				return ToolOutput{}, err
			}
			offset, limit := intOr(in.Offset, 0), intOr(in.Limit, defaultRankReadLimit)
			sc := RankTrackerStructuredContentPage(nil, &latest, offset, limit)
			return ToolOutput{Text: formatRankTrackerResults(sc), StructuredContent: sc, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

func formatRankTrackerList(configs []rankTrackerDTO) string {
	if len(configs) == 0 {
		return "No active rank trackers in this project. Create one with create_rank_tracker."
	}
	header := fmt.Sprintf("%d active rank %s. Pass a trackerId to get_rank_tracker for positions.", len(configs), plural(len(configs), "tracker"))
	cells := make([][]string, len(configs))
	for i, c := range configs {
		lastOK := emptyCell
		if c.LastSuccessfulRunAt != nil {
			lastOK = *c.LastSuccessfulRunAt
		}
		cells[i] = []string{c.ID, c.Domain, rankMarket(c), c.Devices, strconv.Itoa(c.SerpDepth), c.ScheduleInterval, FormatCell(c.KeywordCount), lastOK}
	}
	return header + "\n" + FormatTable(rankTrackerHeaders, cells)
}

func formatRankTrackerResults(sc map[string]any) string {
	tracker := sc["tracker"].(rankTrackerDTO)
	rows := sc["rows"].([]rankResultRowDTO)
	offset, total := sc["offset"].(int), sc["total"].(int)
	lines := []string{fmt.Sprintf("Rank tracker %s for %s (%s, devices %s, depth %d, schedule %s): rows %d-%d of %d, deltas against %s.",
		tracker.ID, tracker.Domain, rankMarket(tracker), tracker.Devices, tracker.SerpDepth, tracker.ScheduleInterval,
		min(offset+1, offset+len(rows)), offset+len(rows), total, sc["comparePeriod"])}
	if run, _ := sc["run"].(*rankRunDTO); run != nil {
		line := fmt.Sprintf("Latest run %s: %s, %d of %d keywords checked, started %s.", run.ID, run.Status, run.KeywordsChecked, run.KeywordsTotal, run.StartedAt)
		if run.ErrorMessage != nil {
			line += " Error: " + *run.ErrorMessage
		}
		if run.MaybeStale && run.StaleReason != nil {
			line += " Possibly stale: " + *run.StaleReason
		}
		lines = append(lines, line)
	} else {
		lines = append(lines, "No run yet; start one with run_rank_tracker.")
	}
	lines = append(lines, "Each row's googleSerpUrl (in structuredContent) opens the localized Google results page to verify a position by hand. A positive delta is an improvement.")
	if len(rows) == 0 {
		return strings.Join(append(lines, "No rows in this window."), "\n")
	}
	cells := make([][]string, len(rows))
	for i, r := range rows {
		kw := r.Keyword
		if r.Pinned {
			kw += " (pinned)"
		}
		url := emptyCell
		if r.URL != nil {
			url = *r.URL
		}
		cells[i] = []string{TruncateCell(kw, 70), r.Device, rankPositionCell(r.Position), rankDeltaCell(r.Delta), TruncateCell(url, 90)}
	}
	return strings.Join(lines, "\n") + "\n" + FormatTable(rankResultHeaders, cells)
}

// ---------------------------------------------------------------------------
// 3. get_rank_history

type getRankHistoryArgs struct {
	ProjectID         string  `json:"projectId"`
	TrackerID         string  `json:"trackerId"`
	Device            *string `json:"device"`
	Runs              *int    `json:"runs"`
	TrackingKeywordID *string `json:"trackingKeywordId"`
	Offset            *int    `json:"offset"`
	Limit             *int    `json:"limit"`
}

type rankHistoryRunDTO struct {
	RunID     string `json:"runId"`
	CheckedAt string `json:"checkedAt"`
}

type rankHistoryPointDTO struct {
	RunID     string `json:"runId"`
	CheckedAt string `json:"checkedAt"`
	Position  *int   `json:"position"`
	Checked   bool   `json:"checked"`
}

type rankHistoryRowDTO struct {
	KeywordID string                `json:"keywordId"`
	Keyword   string                `json:"keyword"`
	Removed   bool                  `json:"removed"`
	History   []rankHistoryPointDTO `json:"history"`
}

type rankHistoryOutput struct {
	TrackerID string              `json:"trackerId"`
	Device    string              `json:"device"`
	Runs      []rankHistoryRunDTO `json:"runs"`
	Rows      []rankHistoryRowDTO `json:"rows"`
	Offset    int                 `json:"offset"`
	Limit     int                 `json:"limit"`
	Total     int                 `json:"total"`
}

func getRankHistoryTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "get_rank_history",
		Title: "Get rank history",
		Description: "Read the position matrix of a rank tracker: the last runs (1 to 26, default 12) of full checks against each tracked keyword on one device, as rows[].history[] of {runId, checkedAt, position, checked}. " +
			"checked false means the run did not check that keyword; position null with checked true means not ranking within the scanned depth. " +
			"trackingKeywordId narrows the matrix to one keyword, including a removed keyword whose history survives (removed true); the output shape never changes. " +
			"device defaults to the tracker's device (mobile for \"both\"). Rows page with offset and limit (default 100). Free.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":         ProjectIDProperty(),
			"trackerId":         rankTrackerIDProperty(true),
			"device":            enumSchema(rankReadDevices, `Device to read: "desktop" or "mobile".`),
			"runs":              intSchema("Number of most recent full runs: 1 to 26 (default 12).", 1, rank.MaxMatrixRuns),
			"trackingKeywordId": map[string]any{"type": "string", "pattern": UUIDPattern, "description": "Optional tracked keyword ID (from get_rank_tracker rows) to read alone, including a removed keyword."},
			"offset":            intSchema("Zero-based keyword row offset (default 0).", 0),
			"limit":             intSchema("Keyword rows to return: 1 to 500 (default 100).", 1, maxRankHistoryLimit),
		}, "projectId", "trackerId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"trackerId": map[string]any{"type": "string"},
			"device":    map[string]any{"type": "string"},
			"runs":      looseObjectArray(),
			"rows":      looseObjectArray(),
			"offset":    map[string]any{"type": "integer"},
			"limit":     map[string]any{"type": "integer"},
			"total":     map[string]any{"type": "integer"},
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in getRankHistoryArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			tid := ParseUUIDArg(&issues, "trackerId", in.TrackerID)
			checkEnum(&issues, "device", in.Device, rankReadDevices)
			checkIntRange(&issues, "runs", in.Runs, 1, rank.MaxMatrixRuns)
			var keywordID *uuid.UUID
			if in.TrackingKeywordID != nil {
				id := ParseUUIDArg(&issues, "trackingKeywordId", *in.TrackingKeywordID)
				keywordID = &id
			}
			checkMinInt(&issues, "offset", in.Offset, 0)
			checkIntRange(&issues, "limit", in.Limit, 1, maxRankHistoryLimit)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			device := strOr(in.Device, "")
			if device == "" {
				cfg, err := svc.GetConfig(ctx, pid, tid)
				if err != nil {
					return ToolOutput{}, err
				}
				device = rank.DeviceMobile
				if cfg.Devices == rank.DeviceDesktop {
					device = rank.DeviceDesktop
				}
			}
			matrix, err := svc.GetPositionMatrix(ctx, pid, tid, device, intOr(in.Runs, rank.DefaultMatrixRuns), keywordID)
			if err != nil {
				return ToolOutput{}, err
			}
			out := toRankHistoryOutput(tid, matrix, intOr(in.Offset, 0), intOr(in.Limit, defaultRankReadLimit))
			return ToolOutput{Text: formatRankHistoryText(out), StructuredContent: out, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

func toRankHistoryOutput(tid uuid.UUID, m rank.PositionMatrixResponse, offset, limit int) rankHistoryOutput {
	out := rankHistoryOutput{
		TrackerID: tid.String(),
		Device:    m.Device,
		Runs:      make([]rankHistoryRunDTO, 0, len(m.Runs)),
		Rows:      []rankHistoryRowDTO{},
		Offset:    offset,
		Limit:     limit,
		Total:     len(m.Keywords),
	}
	for _, r := range m.Runs {
		out.Runs = append(out.Runs, rankHistoryRunDTO{RunID: r.RunID.String(), CheckedAt: formatTime(r.CheckedAt)})
	}
	start := min(offset, len(m.Keywords))
	end := min(start+limit, len(m.Keywords))
	page := m.Keywords[start:end]
	index := make(map[uuid.UUID]int, len(page))
	for i, k := range page {
		index[k.KeywordID] = i
		out.Rows = append(out.Rows, rankHistoryRowDTO{
			KeywordID: k.KeywordID.String(), Keyword: k.Keyword, Removed: k.Removed, History: []rankHistoryPointDTO{},
		})
	}
	for _, c := range m.Cells {
		i, ok := index[c.KeywordID]
		if !ok {
			continue
		}
		out.Rows[i].History = append(out.Rows[i].History, rankHistoryPointDTO{
			RunID: c.RunID.String(), CheckedAt: formatTime(c.CheckedAt), Position: c.Position, Checked: c.Checked,
		})
	}
	return out
}

func formatRankHistoryText(out rankHistoryOutput) string {
	header := fmt.Sprintf("Rank history on %s: %d %s across the last %d %s; keyword rows %d-%d of %d.",
		out.Device, out.Total, plural(out.Total, "keyword"), len(out.Runs), plural(len(out.Runs), "run"),
		min(out.Offset+1, out.Offset+len(out.Rows)), out.Offset+len(out.Rows), out.Total)
	if len(out.Runs) == 0 || len(out.Rows) == 0 {
		return header + "\nNo finished full runs to show yet."
	}
	header += "\nCells: position, " + emptyCell + " not ranking within the scanned depth, n/c not checked in that run."
	headers := []string{"keyword"}
	for _, r := range out.Runs {
		headers = append(headers, r.CheckedAt[:min(10, len(r.CheckedAt))])
	}
	cells := make([][]string, len(out.Rows))
	for i, row := range out.Rows {
		byRun := make(map[string]rankHistoryPointDTO, len(row.History))
		for _, p := range row.History {
			byRun[p.RunID] = p
		}
		kw := row.Keyword
		if row.Removed {
			kw += " (removed)"
		}
		line := []string{TruncateCell(kw, 60)}
		for _, r := range out.Runs {
			p, ok := byRun[r.RunID]
			switch {
			case !ok || !p.Checked:
				line = append(line, "n/c")
			default:
				line = append(line, rankPositionCell(p.Position))
			}
		}
		cells[i] = line
	}
	return header + "\n" + FormatTable(headers, cells)
}

// ---------------------------------------------------------------------------
// 4. add_rank_tracking_keywords

type addRankTrackingKeywordsArgs struct {
	ProjectID                         string   `json:"projectId"`
	TrackerID                         string   `json:"trackerId"`
	Keywords                          []string `json:"keywords"`
	MatchCase                         *bool    `json:"matchCase"`
	MaxEstimatedScheduledCheckCredits *int     `json:"maxEstimatedScheduledCheckCredits"`
}

type rankOverLimitDTO struct {
	Limit    int `json:"limit"`
	NotAdded int `json:"notAdded"`
}

type rankAddKeywordsOutput struct {
	Added     int               `json:"added"`
	AddedIDs  []string          `json:"addedIds"`
	Skipped   int               `json:"skipped"`
	OverLimit *rankOverLimitDTO `json:"overLimit,omitempty"`
}

func addRankTrackingKeywordsTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "add_rank_tracking_keywords",
		Title: "Add rank tracking keywords",
		Description: "Add keywords to a rank tracker (each 1 to 200 characters; case-folded duplicates are skipped unless matchCase is true). Stored keyword metrics are attached at no cost, and adding never starts a check. " +
			"On a scheduled tracker, maxEstimatedScheduledCheckCredits is required (1 credit = $0.001): the add is refused when one scheduled check of the enlarged keyword set could cost more. Price it first with estimate_rank_tracker_cost.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"trackerId": rankTrackerIDProperty(true),
			"keywords": map[string]any{
				"type": "array", "minItems": 1, "maxItems": rank.MaxKeywordsPerConfig,
				"items":       boundedString(1, rank.MaxTrackedKeywordRunes),
				"description": "Required. Keywords to track (1 to 5,000 per call, at most 5,000 per tracker).",
			},
			"matchCase": map[string]any{"type": "boolean", "description": "Store keywords verbatim instead of case-folding them (default false)."},
			"maxEstimatedScheduledCheckCredits": intSchema(
				"Required on daily, weekly or monthly trackers: the most credits (1 credit = $0.001) one scheduled check of all tracked keywords may cost after the add.", 1),
		}, "projectId", "trackerId", "keywords"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"added":     map[string]any{"type": "integer"},
			"addedIds":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"skipped":   map[string]any{"type": "integer"},
			"overLimit": objectSchema(),
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in addRankTrackingKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			tid := ParseUUIDArg(&issues, "trackerId", in.TrackerID)
			if checkItemCount(&issues, "keywords", len(in.Keywords), rank.MaxKeywordsPerConfig) {
				for i, kw := range in.Keywords {
					checkRunes(&issues, "keywords."+strconv.Itoa(i), kw, 1, rank.MaxTrackedKeywordRunes)
				}
			}
			checkMinInt(&issues, "maxEstimatedScheduledCheckCredits", in.MaxEstimatedScheduledCheckCredits, 1)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			cfg, err := svc.GetConfig(ctx, pid, tid)
			if err != nil {
				return ToolOutput{}, err
			}
			if cfg.ScheduleInterval != rank.IntervalManual && in.MaxEstimatedScheduledCheckCredits == nil {
				return ToolOutput{}, fmt.Errorf("%w: maxEstimatedScheduledCheckCredits is required on a %s tracker; price the enlarged keyword set with estimate_rank_tracker_cost first",
					domain.ErrValidation, cfg.ScheduleInterval)
			}
			res, err := svc.AddKeywords(ctx, pid, tid, rank.AddKeywordsRequest{
				Keywords:                          in.Keywords,
				MatchCase:                         in.MatchCase != nil && *in.MatchCase,
				MaxEstimatedScheduledCheckCredits: in.MaxEstimatedScheduledCheckCredits,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			out := rankAddKeywordsOutput{Added: res.Added, AddedIDs: make([]string, 0, len(res.AddedIDs)), Skipped: res.Skipped}
			for _, id := range res.AddedIDs {
				out.AddedIDs = append(out.AddedIDs, id.String())
			}
			text := fmt.Sprintf("Added %d %s to rank tracker %s; skipped %d %s.",
				out.Added, plural(out.Added, "keyword"), tid, out.Skipped, plural(out.Skipped, "duplicate"))
			if res.OverLimit != nil {
				out.OverLimit = &rankOverLimitDTO{Limit: res.OverLimit.Limit, NotAdded: res.OverLimit.NotAdded}
				text += fmt.Sprintf(" %d %s not added: a tracker holds at most %s keywords.",
					res.OverLimit.NotAdded, plural(res.OverLimit.NotAdded, "keyword"), groupThousands(res.OverLimit.Limit))
			}
			text += "\nAdding never starts a check; run_rank_tracker does."
			return ToolOutput{Text: text, StructuredContent: out, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 5. remove_rank_tracking_keywords

type rankKeywordIDsArgs struct {
	ProjectID  string   `json:"projectId"`
	TrackerID  string   `json:"trackerId"`
	KeywordIDs []string `json:"keywordIds"`
}

type rankRemoveKeywordsOutput struct {
	Removed    int      `json:"removed"`
	RemovedIDs []string `json:"removedIds"`
}

func removeRankTrackingKeywordsTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "remove_rank_tracking_keywords",
		Title: "Remove rank tracking keywords",
		Description: "Stop tracking keywords in a rank tracker. Their stored positions are kept, so get_rank_history with trackingKeywordId still shows a removed keyword's history. " +
			"Every ID must belong to the tracker, or nothing is removed. Free.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":  ProjectIDProperty(),
			"trackerId":  rankTrackerIDProperty(true),
			"keywordIds": rankKeywordIDsProperty("Required. Tracked keyword IDs (keywordId in get_rank_tracker rows) to remove."),
		}, "projectId", "trackerId", "keywordIds"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"removed":    map[string]any{"type": "integer"},
			"removedIds": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in rankKeywordIDsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			tid := ParseUUIDArg(&issues, "trackerId", in.TrackerID)
			ids := parseRankKeywordIDs(&issues, "keywordIds", in.KeywordIDs)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			res, err := svc.RemoveKeywords(ctx, pid, tid, ids)
			if err != nil {
				return ToolOutput{}, err
			}
			out := rankRemoveKeywordsOutput{Removed: res.Removed, RemovedIDs: make([]string, 0, len(res.RemovedIDs))}
			for _, id := range res.RemovedIDs {
				out.RemovedIDs = append(out.RemovedIDs, id.String())
			}
			text := fmt.Sprintf("Removed %d %s from rank tracker %s; their position history is kept.", out.Removed, plural(out.Removed, "keyword"), tid)
			return ToolOutput{Text: text, StructuredContent: out, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 6. pin_rank_tracking_keywords

type pinRankTrackingKeywordsArgs struct {
	ProjectID  string   `json:"projectId"`
	TrackerID  string   `json:"trackerId"`
	KeywordIDs []string `json:"keywordIds"`
	Pinned     *bool    `json:"pinned"`
}

type rankPinKeywordsOutput struct {
	Updated int  `json:"updated"`
	Pinned  bool `json:"pinned"`
}

func pinRankTrackingKeywordsTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:        "pin_rank_tracking_keywords",
		Title:       "Pin rank tracking keywords",
		Description: "Pin keywords to the top of a rank tracker's views (pinned true) or unpin them (pinned false). Every ID must belong to the tracker, or nothing changes. Free.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":  ProjectIDProperty(),
			"trackerId":  rankTrackerIDProperty(true),
			"keywordIds": rankKeywordIDsProperty("Required. Tracked keyword IDs (keywordId in get_rank_tracker rows) to pin or unpin."),
			"pinned":     map[string]any{"type": "boolean", "description": "Required. true pins, false unpins."},
		}, "projectId", "trackerId", "keywordIds", "pinned"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"updated": map[string]any{"type": "integer"},
			"pinned":  map[string]any{"type": "boolean"},
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in pinRankTrackingKeywordsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			tid := ParseUUIDArg(&issues, "trackerId", in.TrackerID)
			ids := parseRankKeywordIDs(&issues, "keywordIds", in.KeywordIDs)
			if in.Pinned == nil {
				issues.Add("pinned", reasonRequired)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			n, err := svc.SetKeywordsPinned(ctx, pid, tid, ids, *in.Pinned)
			if err != nil {
				return ToolOutput{}, err
			}
			verb := "Pinned"
			if !*in.Pinned {
				verb = "Unpinned"
			}
			text := fmt.Sprintf("%s %d %s in rank tracker %s.", verb, n, plural(n, "keyword"), tid)
			return ToolOutput{Text: text, StructuredContent: rankPinKeywordsOutput{Updated: n, Pinned: *in.Pinned}, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 7. estimate_rank_tracker_cost

type estimateRankTrackerCostArgs struct {
	ProjectID              string    `json:"projectId"`
	TrackerID              string    `json:"trackerId"`
	AdditionalKeywordCount *int      `json:"additionalKeywordCount"`
	AdditionalKeywords     *[]string `json:"additionalKeywords"`
}

type rankEstimateOutput struct {
	EstimatedCostUSD     float64  `json:"estimatedCostUsd"`
	EstimatedCostCredits int      `json:"estimatedCostCredits"`
	KeywordCount         int      `json:"keywordCount"`
	DevicesCount         int      `json:"devicesCount"`
	TotalTasks           int      `json:"totalTasks"`
	MaxReads             int      `json:"maxReads"`
	MonthlyProjectionUSD *float64 `json:"monthlyProjectionUsd,omitempty"`
}

func estimateRankTrackerCostTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "estimate_rank_tracker_cost",
		Title: "Estimate rank tracker cost",
		Description: "Price one worst-case check of a rank tracker's keywords (2 reads per keyword and device at the tracker's depth) in USD and credits (1 credit = $0.001), with the monthly projection of a scheduled tracker. " +
			"additionalKeywords (or, when absent, additionalKeywordCount placeholders) prices the tracker as if those keywords were added; queries with search operators such as site: cost 5x. " +
			"Free and offline: use it before add_rank_tracking_keywords on a scheduled tracker and before run_rank_tracker.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":              ProjectIDProperty(),
			"trackerId":              rankTrackerIDProperty(true),
			"additionalKeywordCount": intSchema("Optional number of hypothetical extra keywords to price (0 to 5,000). Ignored when additionalKeywords is set.", 0, rank.MaxKeywordsPerConfig),
			"additionalKeywords": map[string]any{
				"type": "array", "maxItems": rank.MaxKeywordsPerConfig,
				"items":       boundedString(1, rank.MaxTrackedKeywordRunes),
				"description": "Optional exact extra keywords to price; overrides additionalKeywordCount.",
			},
		}, "projectId", "trackerId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"estimatedCostUsd":     map[string]any{"type": "number"},
			"estimatedCostCredits": map[string]any{"type": "integer"},
			"keywordCount":         map[string]any{"type": "integer"},
			"devicesCount":         map[string]any{"type": "integer"},
			"totalTasks":           map[string]any{"type": "integer"},
			"maxReads":             map[string]any{"type": "integer"},
			"monthlyProjectionUsd": map[string]any{"type": "number"},
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in estimateRankTrackerCostArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			tid := ParseUUIDArg(&issues, "trackerId", in.TrackerID)
			checkIntRange(&issues, "additionalKeywordCount", in.AdditionalKeywordCount, 0, rank.MaxKeywordsPerConfig)
			req := rank.EstimateRequest{AdditionalKeywordCount: intOr(in.AdditionalKeywordCount, 0)}
			if in.AdditionalKeywords != nil {
				list := *in.AdditionalKeywords
				if len(list) > rank.MaxKeywordsPerConfig {
					issues.Add("additionalKeywords", "must contain at most "+strconv.Itoa(rank.MaxKeywordsPerConfig)+" items")
				}
				for i, kw := range list {
					checkRunes(&issues, "additionalKeywords."+strconv.Itoa(i), kw, 1, rank.MaxTrackedKeywordRunes)
				}
				req = rank.EstimateRequest{AdditionalKeywords: list}
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			est, err := svc.EstimateCost(ctx, pid, tid, req)
			if err != nil {
				return ToolOutput{}, err
			}
			out := rankEstimateOutput{
				EstimatedCostUSD:     est.EstimatedCostUSD,
				EstimatedCostCredits: est.EstimatedCostCredits,
				KeywordCount:         est.KeywordCount,
				DevicesCount:         est.DevicesCount,
				TotalTasks:           est.TotalTasks,
				MaxReads:             est.MaxReads,
				MonthlyProjectionUSD: est.MonthlyProjectionUSD,
			}
			text := fmt.Sprintf("Estimate: up to $%.4f (%s) per check: %d %s x %d %s x %d reads.",
				out.EstimatedCostUSD, rankCredits(out.EstimatedCostCredits), out.KeywordCount, plural(out.KeywordCount, "keyword"),
				out.DevicesCount, plural(out.DevicesCount, "device"), out.MaxReads)
			if out.MonthlyProjectionUSD != nil {
				text += fmt.Sprintf(" Scheduled checks project to $%.4f per month.", *out.MonthlyProjectionUSD)
			}
			text += fmt.Sprintf("\nPass maxCostCredits of at least %d to run_rank_tracker.", out.EstimatedCostCredits)
			return ToolOutput{Text: text, StructuredContent: out, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// 8. run_rank_tracker

type runRankTrackerArgs struct {
	ProjectID      string `json:"projectId"`
	TrackerID      string `json:"trackerId"`
	MaxCostCredits *int   `json:"maxCostCredits"`
}

type rankRunStartedOutput struct {
	OK                   bool    `json:"ok"`
	RunID                string  `json:"runId"`
	JobID                string  `json:"jobId"`
	EstimatedCostUSD     float64 `json:"estimatedCostUsd"`
	EstimatedCostCredits int     `json:"estimatedCostCredits"`
}

type rankRunBlockedOutput struct {
	OK            bool   `json:"ok"`
	BlockingRunID string `json:"blockingRunId"`
}

func runRankTrackerTool(h rankHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "run_rank_tracker",
		Title: "Run rank tracker",
		Description: "Start a paid background check of every keyword in a rank tracker. maxCostCredits is required (1 credit = $0.001): the check is refused when a fresh worst-case estimate exceeds it, so price it first with estimate_rank_tracker_cost and confirm with the user. " +
			"A stale active run is reconciled first; when a run is still active the call answers {ok: false, blockingRunId} without starting another. " +
			"Checks run on the standard queue and can take minutes to hours; read progress and positions with get_rank_tracker.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId":      ProjectIDProperty(),
			"trackerId":      rankTrackerIDProperty(true),
			"maxCostCredits": intSchema("Required. The most credits (1 credit = $0.001) this check may cost.", 1),
		}, "projectId", "trackerId", "maxCostCredits"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"ok":                   map[string]any{"type": "boolean"},
			"runId":                map[string]any{"type": "string"},
			"jobId":                map[string]any{"type": "string"},
			"estimatedCostUsd":     map[string]any{"type": "number"},
			"estimatedCostCredits": map[string]any{"type": "integer"},
			"blockingRunId":        map[string]any{"type": "string"},
		}),
		Group:             rankGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in runRankTrackerArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			tid := ParseUUIDArg(&issues, "trackerId", in.TrackerID)
			if in.MaxCostCredits == nil {
				issues.Add("maxCostCredits", reasonRequired)
			}
			checkMinInt(&issues, "maxCostCredits", in.MaxCostCredits, 1)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			svc, err := h.service(ctx, pid)
			if err != nil {
				return ToolOutput{}, err
			}
			ceiling := *in.MaxCostCredits
			est, err := svc.EstimateCost(ctx, pid, tid, rank.EstimateRequest{})
			if err != nil {
				return ToolOutput{}, err
			}
			// Credits are compared as integers; the USD ceiling only reaches the
			// service once the integer check passed.
			if credits := rank.Credits(est.EstimatedCostUSD); credits > ceiling {
				return ToolOutput{}, fmt.Errorf("%w: a check of this tracker could cost up to %s, above maxCostCredits %d; raise maxCostCredits or remove keywords",
					domain.ErrValidation, rankCredits(credits), ceiling)
			}
			maxUSD := float64(ceiling) * rankCreditUSD
			res, err := svc.TriggerRun(ctx, pid, tid, rank.TriggerRunRequest{MaxCostUSD: &maxUSD})
			var conflict *rank.ActiveRunConflictError
			if errors.As(err, &conflict) {
				out := rankRunBlockedOutput{OK: false, BlockingRunID: conflict.RunID.String()}
				text := fmt.Sprintf("Rank run %s is still active for this tracker, so no new check started. Follow it with get_rank_tracker.", out.BlockingRunID)
				return ToolOutput{Text: text, StructuredContent: out, Meta: rankMeta(ctx, pid)}, nil
			}
			if err != nil {
				return ToolOutput{}, err
			}
			out := rankRunStartedOutput{
				OK:                   true,
				RunID:                res.RunID.String(),
				JobID:                res.JobID.String(),
				EstimatedCostUSD:     res.EstimatedCostUSD,
				EstimatedCostCredits: rank.Credits(res.EstimatedCostUSD),
			}
			text := fmt.Sprintf("Started rank run %s (job %s), estimated at up to $%.4f (%s). Read progress and positions with get_rank_tracker.",
				out.RunID, out.JobID, out.EstimatedCostUSD, rankCredits(out.EstimatedCostCredits))
			return ToolOutput{Text: text, StructuredContent: out, Meta: rankMeta(ctx, pid)}, nil
		},
	}
}
