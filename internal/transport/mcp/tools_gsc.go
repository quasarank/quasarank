package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// GSCToolDeps are the services behind the Group 7 gsc tools. A nil GSC is
// allowed for listing; handlers require it.
type GSCToolDeps struct {
	GSC *gsc.Service
	// fallbackBaseURL is ToolDeps.FallbackBaseURL, copied in by
	// NewDefaultRegistry. connectUrl uses it when the caller has no base URL.
	fallbackBaseURL string
}

const (
	gscGroup = "gsc"

	maxGSCSiteURLRunes          = 2048
	maxGSCAccountIDRunes        = 255
	maxGSCFilterExpressionRunes = 4096
	maxGSCInspectURLRunes       = 2048
	maxGSCLanguageCodeBytes     = 35
	maxGSCDimensions            = 4
	maxGSCFilters               = 5

	// gscDatePattern is the YYYY-MM-DD shape of startDate and endDate.
	gscDatePattern = `^[0-9]{4}-[0-9]{2}-[0-9]{2}$`
	// gscLanguagePattern is a BCP-47-shaped tag: ASCII letters, digits and
	// hyphens, starting with a letter, at most 35 bytes (so never a ':').
	gscLanguagePattern = `^[A-Za-z][A-Za-z0-9-]{0,34}$`
)

// D16 connection-prompt reasons.
const (
	reasonNotConnected        = "not_connected"
	reasonPropertyNotSelected = "property_not_selected"
	reasonRequiresReconnect   = "requires_reconnect"
	reasonAPIDisabled         = "api_disabled"
	reasonSiteInaccessible    = "site_inaccessible"
	reasonAuthConfigMissing   = "auth_config_missing"
)

var (
	gscDateRe     = regexp.MustCompile(gscDatePattern)
	gscLanguageRe = regexp.MustCompile(gscLanguagePattern)

	gscTypes      = []string{gsc.TypeWeb, gsc.TypeImage, gsc.TypeVideo, gsc.TypeNews, gsc.TypeDiscover, gsc.TypeGoogleNews}
	gscDimensions = []string{gsc.DimensionQuery, gsc.DimensionPage, gsc.DimensionCountry, gsc.DimensionDevice,
		gsc.DimensionDate, gsc.DimensionSearchAppearance, gsc.DimensionBrandedClassification}
	gscFilterDimensions = []string{gsc.DimensionQuery, gsc.DimensionPage, gsc.DimensionCountry, gsc.DimensionDevice,
		gsc.DimensionSearchAppearance, gsc.DimensionBrandedClassification}
	gscOperators  = []string{gsc.OperatorEquals, gsc.OperatorNotEquals, gsc.OperatorContains, gsc.OperatorNotContains}
	gscDataStates = []string{gsc.DataStateAll, gsc.DataStateFinal}
	gscPresets    = []string{"last_7_days", "last_28_days", "last_3_months", "last_6_months", "last_12_months", "last_16_months"}

	errProjectsUnavailable = errors.New("mcptransport: projects service is not configured")
	errGSCUnavailable      = errors.New("mcptransport: search console service is not configured")
)

// GSCTools returns the Group 7 gsc tool definitions in catalog order.
// Constructing and listing them never dereferences deps or projects; handlers
// reject unknown projects through projects before any Search Console call.
func GSCTools(deps GSCToolDeps, projects *projects.Service) []ToolDefinition {
	h := gscHandlers{deps: deps, projects: projects}
	return []ToolDefinition{
		listSearchConsoleSitesTool(h),
		setSearchConsoleSiteTool(h),
		getSearchConsolePerformanceTool(h),
		inspectURLsTool(h),
	}
}

// gscHandlers carries what every Group 7 handler needs.
type gscHandlers struct {
	deps     GSCToolDeps
	projects *projects.Service
}

// ready rejects unknown projects with not_found, then requires the service.
func (h gscHandlers) ready(ctx context.Context, pid uuid.UUID) error {
	if err := requireKnownProject(ctx, h.projects, pid); err != nil {
		return err
	}
	if h.deps.GSC == nil {
		return errGSCUnavailable
	}
	return nil
}

func (h gscHandlers) connectURL(ctx context.Context, pid uuid.UUID) string {
	return integrationsURL(ctx, pid, h.deps.fallbackBaseURL)
}

// outcome turns a service error into a D16 connection prompt when it is a
// connection state, and passes every other error through to MapToolError.
func (h gscHandlers) outcome(ctx context.Context, pid uuid.UUID, err error) (ToolOutput, error) {
	if reason, ok := GSCConnectionReason(err); ok {
		return gscConnectionPrompt(reason, h.connectURL(ctx, pid), err), nil
	}
	return ToolOutput{}, err
}

// requireKnownProject is requireProject over the concrete projects service.
func requireKnownProject(ctx context.Context, svc *projects.Service, pid uuid.UUID) error {
	if pid == uuid.Nil {
		return fmt.Errorf("%w: project not found", domain.ErrNotFound)
	}
	if svc == nil {
		return errProjectsUnavailable
	}
	return requireProject(ctx, svc, pid)
}

// ---------------------------------------------------------------------------
// Connection prompts (D16).

// GSCConnectionReason maps a Search Console connection-state error to its
// prompt reason (not_connected, property_not_selected, requires_reconnect,
// api_disabled, site_inaccessible or auth_config_missing). ok is false for
// every other error. It is the only connection classifier: the Group 7 tools
// and the search_console_performance embed both use it.
func GSCConnectionReason(err error) (string, bool) {
	switch {
	case errors.Is(err, domain.ErrNotConnected):
		return reasonNotConnected, true
	case errors.Is(err, domain.ErrPropertyNotSelected):
		return reasonPropertyNotSelected, true
	case errors.Is(err, domain.ErrRequiresReconnect):
		return reasonRequiresReconnect, true
	case errors.Is(err, domain.ErrAPIDisabled):
		return reasonAPIDisabled, true
	case errors.Is(err, domain.ErrSiteInaccessible):
		return reasonSiteInaccessible, true
	case errors.Is(err, domain.ErrAuthConfigMissing):
		return reasonAuthConfigMissing, true
	default:
		return "", false
	}
}

// connectionPromptContent is the D16 prompt shape. connectUrl is present only
// when non-empty.
func connectionPromptContent(reason, connectURL string) map[string]any {
	sc := map[string]any{"ok": false, "reason": reason, "connectionRequired": true}
	if connectURL != "" {
		sc["connectUrl"] = connectURL
	}
	return sc
}

// gscConnectionPrompt is the non-error result for a Search Console connection
// state. It is not IsError, so widget snapshots can cache it.
func gscConnectionPrompt(reason, connectURL string, err error) ToolOutput {
	var msg string
	switch reason {
	case reasonNotConnected:
		msg = "Google Search Console is not connected for this project. Connect Google on the project's Integrations page."
	case reasonPropertyNotSelected:
		msg = "Google is connected, but no Search Console site is bound to this project. Call list_search_console_sites and set_search_console_site, or pick a site on the Integrations page."
	case reasonRequiresReconnect:
		msg = requiresReconnectMsg
	case reasonAPIDisabled:
		msg = apiDisabledMessage(err)
	case reasonSiteInaccessible:
		msg = siteInaccessibleMsg
	case reasonAuthConfigMissing:
		msg = authConfigMissingMsg
	}
	text := msg
	if connectURL != "" {
		text += " Integrations page: " + connectURL
	}
	return ToolOutput{
		Text:              text + " (reason: " + reason + ")",
		StructuredContent: connectionPromptContent(reason, connectURL),
	}
}

// ---------------------------------------------------------------------------
// Shared schema fragments.

func gscPromptProperties() map[string]any {
	return map[string]any{
		"ok":                 map[string]any{"type": "boolean", "description": "false when a Search Console connection step is needed."},
		"reason":             enumSchema([]string{reasonNotConnected, reasonPropertyNotSelected, reasonRequiresReconnect, reasonAPIDisabled, reasonSiteInaccessible, reasonAuthConfigMissing}, "Why the connection step is needed (present when ok is false)."),
		"connectionRequired": map[string]any{"type": "boolean"},
		"connectUrl":         map[string]any{"type": "string", "description": "Absolute URL of the project's Integrations page."},
	}
}

func gscOutputSchema(props map[string]any) json.RawMessage {
	all := gscPromptProperties()
	for k, v := range props {
		all[k] = v
	}
	return OpenObjectSchema(all)
}

const gscConnectionNote = " When Search Console is not connected, no site is bound, the grant needs reconnecting, the API is disabled, or the bound site is no longer readable, the result is not an error: it is {ok: false, reason, connectionRequired: true, connectUrl}; send the user to connectUrl and retry afterwards."

// ---------------------------------------------------------------------------
// list_search_console_sites

type gscProjectArgs struct {
	ProjectID string `json:"projectId"`
}

func listSearchConsoleSitesTool(h gscHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "list_search_console_sites",
		Title: "List Search Console sites",
		Description: "List the Google Search Console properties (sites) the project's connected Google account can read, with each site's permission level and which one is bound to the project. " +
			"Use it before set_search_console_site. Read-only, $0.00, cached for 15 minutes." + gscConnectionNote,
		InputSchema: ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId"),
		OutputSchema: gscOutputSchema(map[string]any{
			"sites": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"siteUrl":         map[string]any{"type": "string"},
						"permissionLevel": map[string]any{"type": "string"},
						"isSelected":      map[string]any{"type": "boolean"},
					},
				},
			},
			"selectedSiteUrl": nullableString(),
		}),
		Group:             gscGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in gscProjectArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := h.ready(ctx, pid); err != nil {
				return ToolOutput{}, err
			}
			res, err := h.deps.GSC.ListSites(ctx, pid, false)
			if err != nil {
				return h.outcome(ctx, pid, err)
			}
			connectURL := h.connectURL(ctx, pid)
			sites := make([]map[string]any, 0, len(res.Sites))
			cells := make([][]string, 0, len(res.Sites))
			for _, s := range res.Sites {
				sites = append(sites, map[string]any{"siteUrl": s.SiteURL, "permissionLevel": s.PermissionLevel, "isSelected": s.IsSelected})
				cells = append(cells, []string{FormatCell(s.SiteURL), FormatCell(s.PermissionLevel), FormatCell(s.IsSelected)})
			}
			var selected any
			text := fmt.Sprintf("%d Search Console %s readable by the connected Google account; none is bound yet, so call set_search_console_site.", len(sites), plural(len(sites), "site"))
			if res.SelectedSiteURL != nil {
				selected = *res.SelectedSiteURL
				text = fmt.Sprintf("%d Search Console %s readable by the connected Google account; bound site: %s.", len(sites), plural(len(sites), "site"), *res.SelectedSiteURL)
			}
			if len(cells) > 0 {
				text += "\n" + FormatTable([]string{"site", "permission", "selected"}, cells)
			}
			return ToolOutput{
				Text: text,
				StructuredContent: map[string]any{
					"ok":              true,
					"sites":           sites,
					"selectedSiteUrl": selected,
					"connectUrl":      connectURL,
				},
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// set_search_console_site

type setSearchConsoleSiteArgs struct {
	ProjectID    string  `json:"projectId"`
	SiteURL      string  `json:"siteUrl"`
	GSCAccountID *string `json:"gscAccountId"`
}

func setSearchConsoleSiteTool(h gscHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "set_search_console_site",
		Title: "Bind Search Console site",
		Description: "Bind one Search Console site to the project, exactly as list_search_console_sites returns it (for example sc-domain:example.com or https://www.example.com/). " +
			"The site is checked live against the connected account's site list: an unlisted site is not_found and a siteUnverifiedUser site is forbidden. " +
			"Optional gscAccountId must match the connected Google account, otherwise nothing changes (validation_error). This is the only Search Console write; it is idempotent." + gscConnectionNote,
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"siteUrl": map[string]any{
				"type": "string", "minLength": 1, "maxLength": maxGSCSiteURLRunes,
				"description": "Required. The exact site URL from list_search_console_sites, bound verbatim.",
			},
			"gscAccountId": map[string]any{
				"type": "string", "minLength": 1, "maxLength": maxGSCAccountIDRunes,
				"description": "Optional. Google account id the connection must belong to; a mismatch rejects the call without any change.",
			},
		}, "projectId", "siteUrl"),
		OutputSchema: gscOutputSchema(map[string]any{
			"siteUrl":         map[string]any{"type": "string"},
			"permissionLevel": map[string]any{"type": "string"},
			"accountEmail":    nullableString(),
		}),
		Group:             gscGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{IdempotentHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in setSearchConsoleSiteArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if in.SiteURL == "" {
				issues.Add("siteUrl", reasonRequired)
			} else {
				checkRunes(&issues, "siteUrl", in.SiteURL, 1, maxGSCSiteURLRunes)
			}
			if in.GSCAccountID != nil {
				checkRunes(&issues, "gscAccountId", *in.GSCAccountID, 1, maxGSCAccountIDRunes)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := h.ready(ctx, pid); err != nil {
				return ToolOutput{}, err
			}
			var opts []gsc.BindOption
			if in.GSCAccountID != nil {
				opts = append(opts, gsc.WithExpectedAccountID(*in.GSCAccountID))
			}
			bound, err := h.deps.GSC.BindSite(ctx, pid, in.SiteURL, opts...)
			if err != nil {
				return h.outcome(ctx, pid, err)
			}
			var email any
			if bound.AccountEmail != nil {
				email = *bound.AccountEmail
			}
			return ToolOutput{
				Text: fmt.Sprintf("Bound Search Console site %s (permission %s) to the project.", bound.SiteURL, bound.PermissionLevel),
				StructuredContent: map[string]any{
					"ok":              true,
					"siteUrl":         bound.SiteURL,
					"permissionLevel": bound.PermissionLevel,
					"accountEmail":    email,
				},
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_search_console_performance

type gscFilterArgs struct {
	Dimension  string `json:"dimension"`
	Operator   string `json:"operator"`
	Expression string `json:"expression"`
}

type gscPerformanceArgs struct {
	ProjectID      string          `json:"projectId"`
	Dimensions     []string        `json:"dimensions"`
	DateRange      *string         `json:"dateRange"`
	StartDate      *string         `json:"startDate"`
	EndDate        *string         `json:"endDate"`
	Filters        []gscFilterArgs `json:"filters"`
	RowLimit       *int            `json:"rowLimit"`
	StartRow       *int            `json:"startRow"`
	MinPosition    *float64        `json:"minPosition"`
	MaxPosition    *float64        `json:"maxPosition"`
	MinImpressions *int64          `json:"minImpressions"`
	Type           *string         `json:"type"`
	DataState      *string         `json:"dataState"`
}

func gscPerformanceInputSchema() json.RawMessage {
	date := func(desc string) map[string]any {
		return map[string]any{"type": "string", "pattern": gscDatePattern, "description": desc}
	}
	return ObjectSchema(map[string]any{
		"projectId": ProjectIDProperty(),
		"dimensions": map[string]any{
			"type": "array", "minItems": 1, "maxItems": maxGSCDimensions,
			"items":       map[string]any{"type": "string", "enum": gscDimensions},
			"description": `Dimensions to group by (default ["query"]). searchAppearance cannot be combined with other dimensions; discover and googleNews do not support query or brandedClassification.`,
		},
		"dateRange": enumSchema(gscPresets, "Preset window ending 3 days ago (default last_28_days). Ignored when startDate and endDate are given."),
		"startDate": date("YYYY-MM-DD. Give startDate and endDate together, within the last 16 months."),
		"endDate":   date("YYYY-MM-DD. Give startDate and endDate together."),
		"filters": map[string]any{
			"type": "array", "maxItems": maxGSCFilters,
			"description": `Up to 5 AND-ed filters. brandedClassification filters use operator "equals" with expression "BRANDED" or "NON_BRANDED" and cannot be combined with a query filter.`,
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dimension":  map[string]any{"type": "string", "enum": gscFilterDimensions},
					"operator":   map[string]any{"type": "string", "enum": gscOperators},
					"expression": map[string]any{"type": "string", "minLength": 1, "maxLength": maxGSCFilterExpressionRunes},
				},
				"required":             []string{"dimension", "operator", "expression"},
				"additionalProperties": false,
			},
		},
		"rowLimit": map[string]any{
			"type": "integer", "minimum": 1, "maximum": gsc.MaxRowLimit,
			"description": "Rows to return, 1 to 1000 (default 250 when omitted).",
		},
		"startRow": map[string]any{
			"type": "integer", "minimum": 0,
			"description": "Zero-based row offset in Google's row space; pass the previous nextStartRow to continue.",
		},
		"minPosition":    map[string]any{"type": "number", "minimum": 1, "description": "Keep rows ranked at or below this average position number (1 is the top)."},
		"maxPosition":    map[string]any{"type": "number", "minimum": 1, "description": "Keep rows ranked at or above this average position number."},
		"minImpressions": map[string]any{"type": "integer", "minimum": 0, "description": "Keep rows with at least this many impressions."},
		"type":           enumSchema(gscTypes, "Search type (default web). news is the Search News tab; googleNews is the Google News app."),
		"dataState":      enumSchema(gscDataStates, `"all" (default, includes fresh data) or "final" (finalized days only).`),
	}, "projectId")
}

func getSearchConsolePerformanceTool(h gscHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "get_search_console_performance",
		Title: "Get Search Console performance",
		Description: "Query Google Search Console Search Analytics for the project's bound site: clicks, impressions, CTR and average position grouped by up to 4 dimensions, with filters, date presets or explicit dates, and pagination. " +
			"Rows are flat objects keyed by dimension name; ctr is rounded to 4 decimals and position to 1 decimal (null when Google reports none). " +
			"minPosition, maxPosition and minImpressions filter fetched rows; continue with startRow = nextStartRow while hasMore is true. Read-only, $0.00, cached for 1 hour." + gscConnectionNote,
		InputSchema: gscPerformanceInputSchema(),
		OutputSchema: gscOutputSchema(map[string]any{
			"siteUrl":      map[string]any{"type": "string"},
			"startDate":    map[string]any{"type": "string"},
			"endDate":      map[string]any{"type": "string"},
			"dimensions":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"rowCount":     map[string]any{"type": "integer"},
			"rows":         looseObjectArray(),
			"hasMore":      map[string]any{"type": "boolean"},
			"nextStartRow": nullableInt(),
			"resultId":     map[string]any{"type": "string"},
		}),
		Group:             gscGroup,
		RequiresProjectID: true,
		WidgetSource:      true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in gscPerformanceArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			pid, req, err := in.validate()
			if err != nil {
				return ToolOutput{}, err
			}
			if err := h.ready(ctx, pid); err != nil {
				return ToolOutput{}, err
			}
			if _, err := gsc.ValidatePerformanceRequest(req, gsc.MaxRowLimit); err != nil {
				return ToolOutput{}, err
			}
			res, err := h.deps.GSC.QueryPerformance(ctx, pid, req)
			if err != nil {
				if reason, ok := GSCConnectionReason(err); ok && reason == reasonNotConnected {
					return ToolOutput{
						Text:              gscConnectionPrompt(reasonNotConnected, h.connectURL(ctx, pid), err).Text,
						StructuredContent: SearchConsoleStructuredContent(gsc.PerformanceResult{}, h.connectURL(ctx, pid)),
					}, nil
				}
				return h.outcome(ctx, pid, err)
			}
			return ToolOutput{
				Text:              formatSearchConsolePerformanceText(res),
				StructuredContent: SearchConsoleStructuredContent(res, h.connectURL(ctx, pid)),
			}, nil
		},
	}
}

// validate applies the input schema rules and builds the service request.
func (in gscPerformanceArgs) validate() (uuid.UUID, gsc.PerformanceRequest, error) {
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
	if in.Dimensions != nil && (len(in.Dimensions) < 1 || len(in.Dimensions) > maxGSCDimensions) {
		issues.Add("dimensions", fmt.Sprintf("must hold 1 to %d dimensions", maxGSCDimensions))
	}
	for i, d := range in.Dimensions {
		checkEnum(&issues, fmt.Sprintf("dimensions.%d", i), &d, gscDimensions)
	}
	checkEnum(&issues, "dateRange", in.DateRange, gscPresets)
	checkGSCDate(&issues, "startDate", in.StartDate)
	checkGSCDate(&issues, "endDate", in.EndDate)
	if len(in.Filters) > maxGSCFilters {
		issues.Add("filters", fmt.Sprintf("must hold at most %d filters", maxGSCFilters))
	}
	filters := make([]gsc.Filter, 0, len(in.Filters))
	for i, f := range in.Filters {
		base := fmt.Sprintf("filters.%d.", i)
		checkEnum(&issues, base+"dimension", &f.Dimension, gscFilterDimensions)
		checkEnum(&issues, base+"operator", &f.Operator, gscOperators)
		checkRunes(&issues, base+"expression", f.Expression, 1, maxGSCFilterExpressionRunes)
		filters = append(filters, gsc.Filter{Dimension: f.Dimension, Operator: f.Operator, Expression: f.Expression})
	}
	checkIntRange(&issues, "rowLimit", in.RowLimit, 1, gsc.MaxRowLimit)
	checkMinInt(&issues, "startRow", in.StartRow, 0)
	checkGSCPosition(&issues, "minPosition", in.MinPosition)
	checkGSCPosition(&issues, "maxPosition", in.MaxPosition)
	if in.MinImpressions != nil && *in.MinImpressions < 0 {
		issues.Add("minImpressions", "must be at least 0")
	}
	checkEnum(&issues, "type", in.Type, gscTypes)
	checkEnum(&issues, "dataState", in.DataState, gscDataStates)
	if err := issues.Err(); err != nil {
		return uuid.Nil, gsc.PerformanceRequest{}, err
	}
	return pid, gsc.PerformanceRequest{
		Type:           deref(in.Type),
		DateRange:      deref(in.DateRange),
		StartDate:      deref(in.StartDate),
		EndDate:        deref(in.EndDate),
		Dimensions:     in.Dimensions,
		Filters:        filters,
		RowLimit:       intOr(in.RowLimit, 0),
		StartRow:       intOr(in.StartRow, 0),
		MinPosition:    in.MinPosition,
		MaxPosition:    in.MaxPosition,
		MinImpressions: in.MinImpressions,
		DataState:      deref(in.DataState),
	}, nil
}

func checkGSCDate(issues *InputIssues, path string, v *string) {
	if v != nil && !gscDateRe.MatchString(*v) {
		issues.Add(path, "must be a YYYY-MM-DD date")
	}
}

func checkGSCPosition(issues *InputIssues, path string, v *float64) {
	if v != nil && (math.IsNaN(*v) || *v < 1) {
		issues.Add(path, "must be at least 1")
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// SearchConsoleStructuredContent is the get_search_console_performance
// structured content, shared with the report embeds. A result with no site
// (the zero PerformanceResult) means Search Console is not connected and maps
// to {ok:false, reason:"not_connected", connectionRequired:true, connectUrl},
// with connectUrl present only when non-empty. Otherwise it is the flat rows
// shape {ok:true, siteUrl, startDate, endDate, dimensions, rowCount, rows,
// hasMore, nextStartRow}: each row carries its dimension values by name plus
// clicks, impressions, ctr rounded to 4 decimals and position rounded to 1
// decimal (null when Google reports none).
func SearchConsoleStructuredContent(res gsc.PerformanceResult, connectURL string) map[string]any {
	if res.SiteURL == "" {
		return connectionPromptContent(reasonNotConnected, connectURL)
	}
	rows := make([]map[string]any, 0, len(res.Rows))
	for _, r := range res.Rows {
		row := make(map[string]any, len(r.Dimensions)+4)
		for name, value := range r.Dimensions {
			row[name] = value
		}
		row["clicks"] = r.Clicks
		row["impressions"] = r.Impressions
		row["ctr"] = roundTo(r.CTR, 4)
		var position any
		if r.Position != nil {
			position = roundTo(*r.Position, 1)
		}
		row["position"] = position
		rows = append(rows, row)
	}
	var next any
	if res.NextStartRow != nil {
		next = *res.NextStartRow
	}
	return map[string]any{
		"ok":           true,
		"siteUrl":      res.SiteURL,
		"startDate":    res.StartDate,
		"endDate":      res.EndDate,
		"dimensions":   append([]string{}, res.Dimensions...),
		"rowCount":     res.RowCount,
		"rows":         rows,
		"hasMore":      res.HasMore,
		"nextStartRow": next,
	}
}

// roundTo rounds v half away from zero to the given number of decimals.
func roundTo(v float64, decimals int) float64 {
	scale := math.Pow10(decimals)
	return math.Round(v*scale) / scale
}

func formatSearchConsolePerformanceText(res gsc.PerformanceResult) string {
	header := fmt.Sprintf("Search Console performance for %s from %s to %s by %s: %d %s",
		res.SiteURL, res.StartDate, res.EndDate, strings.Join(res.Dimensions, ", "), res.RowCount, plural(res.RowCount, "row"))
	if res.HasMore && res.NextStartRow != nil {
		header += fmt.Sprintf("; more rows exist, call again with startRow %d", *res.NextStartRow)
	}
	header += "."
	if len(res.Rows) == 0 {
		return header + "\nNo rows match this query."
	}
	headers := append(append([]string{}, res.Dimensions...), "clicks", "impressions", "ctr", "position")
	cells := make([][]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		row := make([]string, 0, len(headers))
		for _, d := range res.Dimensions {
			row = append(row, TruncateCell(r.Dimensions[d], 80))
		}
		var position any
		if r.Position != nil {
			position = roundTo(*r.Position, 1)
		}
		row = append(row, FormatCell(r.Clicks), FormatCell(r.Impressions),
			strconv.FormatFloat(roundTo(r.CTR, 4), 'f', -1, 64), FormatCell(position))
		cells = append(cells, row)
	}
	return header + "\n" + FormatTable(headers, cells)
}

// ---------------------------------------------------------------------------
// inspect_urls

type inspectURLsArgs struct {
	ProjectID    string   `json:"projectId"`
	URLs         []string `json:"urls"`
	LanguageCode *string  `json:"languageCode"`
}

type inspectErrorDTO struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus *int   `json:"httpStatus"`
}

type inspectItemDTO struct {
	URL    string                   `json:"url"`
	Result *gsc.URLInspectionResult `json:"result"`
	Error  *inspectErrorDTO         `json:"error"`
}

func inspectURLsTool(h gscHandlers) ToolDefinition {
	return ToolDefinition{
		Name:  "inspect_urls",
		Title: "Inspect URLs in Search Console",
		Description: "Run Google URL Inspection for 1 to 10 URLs of the project's bound Search Console site: verdict, indexing and coverage state, Google-selected versus declared canonical, last crawl time, robots.txt and fetch state, sitemaps, and mobile usability and rich results verdicts. " +
			"A failure on one URL (for example a URL outside the property) is reported inline on that URL as {code, message, httpStatus} and never fails the batch. Read-only, $0.00, cached for 6 hours." + gscConnectionNote,
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"urls": map[string]any{
				"type": "array", "minItems": 1, "maxItems": gsc.MaxInspectURLs,
				"items":       map[string]any{"type": "string", "minLength": 1, "maxLength": maxGSCInspectURLRunes},
				"description": "Required. 1 to 10 absolute URLs inside the bound site.",
			},
			"languageCode": map[string]any{
				"type": "string", "pattern": gscLanguagePattern, "maxLength": maxGSCLanguageCodeBytes,
				"description": "Optional BCP-47 language tag for translated issue text, such as en-US: at most 35 bytes of ASCII letters, digits and hyphens, starting with a letter (no ':').",
			},
		}, "projectId", "urls"),
		OutputSchema: gscOutputSchema(map[string]any{
			"siteUrl": map[string]any{"type": "string"},
			"results": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"url":    map[string]any{"type": "string"},
						"result": map[string]any{"type": []any{"object", "null"}},
						"error": map[string]any{
							"type": []any{"object", "null"},
							"properties": map[string]any{
								"code":       map[string]any{"type": "string"},
								"message":    map[string]any{"type": "string"},
								"httpStatus": nullableInt(),
							},
						},
					},
				},
			},
		}),
		Group:             gscGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in inspectURLsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if len(in.URLs) < 1 || len(in.URLs) > gsc.MaxInspectURLs {
				issues.Add("urls", fmt.Sprintf("must hold 1 to %d URLs", gsc.MaxInspectURLs))
			}
			for i, u := range in.URLs {
				checkRunes(&issues, fmt.Sprintf("urls.%d", i), u, 1, maxGSCInspectURLRunes)
			}
			if in.LanguageCode != nil && !gscLanguageRe.MatchString(*in.LanguageCode) {
				issues.Add("languageCode", "must be a BCP-47 tag of at most 35 ASCII letters, digits and hyphens")
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := h.ready(ctx, pid); err != nil {
				return ToolOutput{}, err
			}
			res, err := h.deps.GSC.InspectURLs(ctx, pid, gsc.InspectRequest{URLs: in.URLs, LanguageCode: deref(in.LanguageCode)})
			if err != nil {
				return h.outcome(ctx, pid, err)
			}
			items := make([]inspectItemDTO, 0, len(res.Results))
			cells := make([][]string, 0, len(res.Results))
			failed := 0
			for _, item := range res.Results {
				dto := inspectItemDTO{URL: item.URL, Result: item.Result}
				row := []string{TruncateCell(item.URL, 80), emptyCell, emptyCell, emptyCell, emptyCell}
				if item.Error != nil {
					failed++
					dto.Error = &inspectErrorDTO{Code: item.Error.Code, Message: item.Error.Message}
					if item.Error.HTTPStatus != 0 {
						status := item.Error.HTTPStatus
						dto.Error.HTTPStatus = &status
					}
					row[4] = TruncateCell(item.Error.Code+": "+item.Error.Message, 120)
				} else if r := item.Result; r != nil {
					row[1], row[2], row[3] = FormatCell(r.Verdict), TruncateCell(r.CoverageState, 60), TruncateCell(r.GoogleCanonical, 80)
				}
				items = append(items, dto)
				cells = append(cells, row)
			}
			text := fmt.Sprintf("URL Inspection for %s: %d %s inspected, %d failed individually.",
				res.SiteURL, len(items), plural(len(items), "URL"), failed)
			text += "\n" + FormatTable([]string{"url", "verdict", "coverage", "google canonical", "error"}, cells)
			return ToolOutput{
				Text:              text,
				StructuredContent: map[string]any{"ok": true, "siteUrl": res.SiteURL, "results": items},
			}, nil
		},
	}
}
