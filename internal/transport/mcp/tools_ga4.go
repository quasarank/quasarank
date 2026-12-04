package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// GA4ToolDeps are the services behind the ga4 tools. Nil services are allowed
// for listing; handlers require them.
type GA4ToolDeps struct {
	GA4           *ga4.Service
	Opportunities *opportunities.Service
	// fallbackBaseURL is ToolDeps.FallbackBaseURL, copied in by
	// NewDefaultRegistry. actionUrl uses it when the caller has no base URL.
	fallbackBaseURL string
}

const (
	ga4Group = "ga4"

	// ComparisonRowLimit caps the comparison and trend previews in Text;
	// StructuredContent always keeps every row (Spec 20 5.4, D21).
	ComparisonRowLimit = 50

	maxGA4AccountIDRunes = 255
	ga4StatusOK          = "ok"
	ga4StatusError       = "error"
	restrictedCell       = "restricted"

	// sessionDropThreshold is the organic sessions change at or below which
	// the overview highlights a sharp decline (Spec 20 5.4).
	sessionDropThreshold = -0.20
)

var (
	errGA4Unavailable           = errors.New("mcptransport: google analytics service is not configured")
	errOpportunitiesUnavailable = errors.New("mcptransport: search opportunities service is not configured")

	ga4Channels             = []string{ga4.ChannelOrganicSearch, ga4.ChannelAll}
	ga4KeyEventBreakdowns   = []string{ga4.BreakdownEvent, ga4.BreakdownEventAndLandingPage}
	ga4AcquisitionBreakdown = []string{ga4.BreakdownChannelGroup, ga4.BreakdownSourceMedium, ga4.BreakdownCampaign}
	ga4AudienceBreakdowns   = []string{ga4.BreakdownDevice, ga4.BreakdownCountry, ga4.BreakdownNewVsReturning}
	ga4Trends               = []string{ga4.TrendDaily, ga4.TrendWeekly}

	// ga4MetricOrder orders the text-table metric columns; other metrics
	// follow alphabetically.
	ga4MetricOrder = []string{"sessions", "activeUsers", "totalUsers", "engagedSessions", "engagementRate",
		"screenPageViews", "userEngagementDuration", "eventCount", "keyEvents", "sessionKeyEventRate"}
)

// GA4Tools returns the ga4 tool definitions in catalog order. Constructing and
// listing them never dereferences deps or projects; handlers reject unknown
// projects through projects before any GA4 call.
func GA4Tools(deps GA4ToolDeps, projects *projects.Service) []ToolDefinition {
	h := ga4Handlers{deps: deps, projects: projects}
	return []ToolDefinition{
		listGoogleAnalyticsPropertiesTool(h),
		setGoogleAnalyticsPropertyTool(h),
		ga4ReportTool(h, ga4OrganicLandingPagesSpec),
		ga4ReportTool(h, ga4PagePerformanceSpec),
		ga4ReportTool(h, ga4KeyEventsSpec),
		getSearchOpportunitiesTool(h),
		ga4ReportTool(h, ga4OrganicOverviewSpec),
		ga4ReportTool(h, ga4TrafficAcquisitionSpec),
		ga4ReportTool(h, ga4MeasurementHealthSpec),
		ga4ReportTool(h, ga4SiteSearchSpec),
		ga4ReportTool(h, ga4AudienceSpec),
	}
}

// ga4Handlers carries what every ga4 handler needs.
type ga4Handlers struct {
	deps     GA4ToolDeps
	projects *projects.Service
}

// ready rejects unknown projects with not_found, then requires the GA4 service.
func (h ga4Handlers) ready(ctx context.Context, pid uuid.UUID) error {
	if err := requireKnownProject(ctx, h.projects, pid); err != nil {
		return err
	}
	if h.deps.GA4 == nil {
		return errGA4Unavailable
	}
	return nil
}

func (h ga4Handlers) actionURL(ctx context.Context, pid uuid.UUID) string {
	return integrationsURL(ctx, pid, h.deps.fallbackBaseURL)
}

// outcome returns the direct ga4 error output for a connection state and
// passes every other error through to MapToolError.
func (h ga4Handlers) outcome(ctx context.Context, pid uuid.UUID, err error, propertyHint string) (ToolOutput, error) {
	if out, ok := ga4ToolError(err, h.actionURL(ctx, pid), propertyHint); ok {
		return out, nil
	}
	return ToolOutput{}, err
}

// ga4PropertyHint follows the property_not_selected message on the GA4 tools.
const ga4PropertyHint = " Call list_google_analytics_properties and set_google_analytics_property, or pick a property on the Integrations page."

// ga4ToolError maps the six connection, binding and property-state errors to
// the cleanup D3 shape: IsError with StructuredContent {status:"error", code,
// message, actionUrl}, where actionUrl is the project's Integrations page.
// Every other error reports false and goes to MapToolError (A20-3), which is
// why the handlers return this output directly instead of a Go error.
func ga4ToolError(err error, actionURL, propertyHint string) (ToolOutput, bool) {
	var code, msg string
	switch {
	case errors.Is(err, domain.ErrAuthConfigMissing):
		code, msg = reasonAuthConfigMissing, authConfigMissingMsg
	case errors.Is(err, domain.ErrNotConnected):
		code, msg = reasonNotConnected, notConnectedMsg
	case errors.Is(err, domain.ErrPropertyNotSelected):
		code, msg = reasonPropertyNotSelected, propertyNotSelectedMsg+propertyHint
	case errors.Is(err, domain.ErrRequiresReconnect):
		code, msg = reasonRequiresReconnect, requiresReconnectMsg
	case errors.Is(err, domain.ErrAPIDisabled):
		code, msg = reasonAPIDisabled, apiDisabledMessage(err)
	case errors.Is(err, domain.ErrPropertyInaccessible):
		code, msg = "property_inaccessible", propertyInaccessibleMsg
	default:
		return ToolOutput{}, false
	}
	out := ErrorOutput(code, msg, map[string]any{"status": ga4StatusError, "actionUrl": actionURL})
	out.Text = msg + " Integrations page: " + actionURL + " (code: " + code + ")"
	return out, true
}

// ga4Meta carries the project only in _meta, never in structured content.
func ga4Meta(pid uuid.UUID) map[string]any { return map[string]any{"projectId": pid.String()} }

// ga4StructuredContent is the camelCase form of a service result with
// status "ok" added.
func ga4StructuredContent(v any) (map[string]any, error) {
	camel, err := snakeToCamelKeys(v)
	if err != nil {
		return nil, err
	}
	m, ok := camel.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("mcptransport: ga4 result %T is not a JSON object", v)
	}
	m["status"] = ga4StatusOK
	return m, nil
}

// ---------------------------------------------------------------------------
// camelCase conversion (D13, m11).

// ga4DataMapKeys name the fields whose object values are data maps keyed by
// GA4 names (dimension and metric names, comparison keys) rather than wire
// field names.
var ga4DataMapKeys = map[string]bool{
	"dimensions": true, "metrics": true, "key": true, "current": true,
	"previous": true, "percent_change": true, "comparison": true,
}

// snakeToCamelKeys returns the JSON form of v with every object key rewritten
// from snake_case to camelCase, recursively, except inside data maps:
//   - quota is GA4's propertyQuota and is copied verbatim;
//   - an object under a ga4DataMapKeys field whose values are all scalars
//     (row dimensions and metrics, comparison key/current/previous/
//     percent_change maps, the overview summaries) is copied verbatim, so a
//     dimension such as customEvent:form_id keeps its name. An object with
//     nested values there (a tabular comparison, with its rows) and an array
//     (custom definition lists) are wire structures and are converted.
//
// Numbers stay exact (json.Number).
func snakeToCamelKeys(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return camelizeJSON(doc), nil
}

func camelizeJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[snakeToCamel(k)] = camelizeField(k, val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = camelizeJSON(item)
		}
		return out
	default:
		return v
	}
}

func camelizeField(key string, val any) any {
	if key == "quota" {
		return val
	}
	if obj, ok := val.(map[string]any); ok && ga4DataMapKeys[key] && scalarValued(obj) {
		return val
	}
	return camelizeJSON(val)
}

// scalarValued reports whether every value of m is a string, number, bool or null.
func scalarValued(m map[string]any) bool {
	for _, v := range m {
		switch v.(type) {
		case map[string]any, []any:
			return false
		}
	}
	return true
}

// snakeToCamel rewrites one snake_case key ("previous_start_date" becomes
// "previousStartDate"); a key without underscores is unchanged.
func snakeToCamel(s string) string {
	if !strings.Contains(s, "_") {
		return s
	}
	parts := strings.Split(s, "_")
	var b strings.Builder
	b.WriteString(parts[0])
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]) + p[1:])
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Shared schema fragments.

const ga4ErrorNote = " When Google Analytics is not connected, no property is bound, the grant needs reconnecting, the API is disabled, or the bound property is no longer readable, the call fails with {status: \"error\", code, message, actionUrl}: send the user to actionUrl (the project's Integrations page) and retry afterwards."

func ga4OutputSchema(props map[string]any) json.RawMessage {
	all := map[string]any{
		"status":    enumSchema([]string{ga4StatusOK, ga4StatusError}, `"ok" on success; "error" when a Google Analytics connection step is needed.`),
		"code":      map[string]any{"type": "string", "description": "Error code (present when status is error)."},
		"message":   map[string]any{"type": "string"},
		"actionUrl": map[string]any{"type": "string", "description": "Absolute URL of the project's Integrations page (present when status is error)."},
	}
	for k, v := range props {
		all[k] = v
	}
	return OpenObjectSchema(all)
}

func ga4DateProperty(desc string) map[string]any {
	return map[string]any{"type": "string", "pattern": gscDatePattern, "description": desc}
}

func ga4CommonProperties(extra map[string]any) map[string]any {
	props := map[string]any{
		"projectId": ProjectIDProperty(),
		"startDate": ga4DateProperty("YYYY-MM-DD. Give startDate and endDate together; default is the 28 complete days ending yesterday in the property's time zone."),
		"endDate":   ga4DateProperty("YYYY-MM-DD. An endDate after the property's last complete day is clamped to it."),
		"limit": map[string]any{
			"type": "integer", "minimum": 1, "maximum": ga4.MaxLimit, "default": ga4.DefaultLimit,
			"description": "Rows to return, 1 to 1000 (default 100).",
		},
		"offset": map[string]any{
			"type": "integer", "minimum": 0, "default": 0,
			"description": "Zero-based row offset; pass the previous pageInfo.nextOffset to continue.",
		},
	}
	for k, v := range extra {
		props[k] = v
	}
	return props
}

func ga4ChannelProperty() map[string]any {
	return map[string]any{
		"type": "string", "enum": ga4Channels, "default": ga4.ChannelOrganicSearch,
		"description": `"organic_search" (default) keeps Organic Search sessions only; "all" covers every channel.`,
	}
}

func ga4BreakdownProperty(values []string, desc string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "default": values[0], "description": desc}
}

func ga4CompareProperty() map[string]any {
	return map[string]any{
		"type": "boolean", "default": false,
		"description": "Also compare with the equal-length period just before (comparison rows with current, previous and percentChange).",
	}
}

func ga4ReportMetadataSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"hasLimitedData":        map[string]any{"type": "boolean"},
			"subjectToThresholding": map[string]any{"type": "boolean"},
			"dataLossFromOtherRow":  map[string]any{"type": "boolean"},
			"sampling":              looseObjectArray(),
			"restrictedMetrics":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"emptyReason":           map[string]any{"type": "string"},
		},
	}
}

func ga4StringArray() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
}

func ga4LooseObject() map[string]any { return map[string]any{"type": "object"} }

func ga4QuotaSchema() map[string]any {
	return map[string]any{"type": []any{"object", "null"}, "description": "GA4 propertyQuota, verbatim."}
}

func ga4TabularOutputSchema() json.RawMessage {
	return ga4OutputSchema(map[string]any{
		"source":        map[string]any{"type": "string"},
		"kind":          map[string]any{"type": "string"},
		"request":       ga4LooseObject(),
		"rows":          looseObjectArray(),
		"rowCount":      map[string]any{"type": "integer"},
		"totalRowCount": map[string]any{"type": "integer"},
		"pageInfo": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"hasMore":    map[string]any{"type": "boolean"},
				"nextOffset": nullableInt(),
			},
		},
		"reportMetadata":     ga4ReportMetadataSchema(),
		"quota":              ga4QuotaSchema(),
		"warnings":           ga4StringArray(),
		"diagnostics":        looseObjectArray(),
		"diagnosticCoverage": ga4LooseObject(),
		"comparison":         ga4LooseObject(),
		"siteSearchActivity": ga4LooseObject(),
	})
}

func ga4OverviewOutputSchema() json.RawMessage {
	return ga4OutputSchema(map[string]any{
		"source": map[string]any{"type": "string"},
		"kind":   map[string]any{"type": "string"},
		"request": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"startDate":         map[string]any{"type": "string"},
				"endDate":           map[string]any{"type": "string"},
				"previousStartDate": map[string]any{"type": "string"},
				"previousEndDate":   map[string]any{"type": "string"},
				"channel":           map[string]any{"type": "string"},
				"trend":             map[string]any{"type": "string"},
			},
		},
		"current":        ga4LooseObject(),
		"previous":       ga4LooseObject(),
		"comparison":     ga4LooseObject(),
		"trend":          looseObjectArray(),
		"diagnostics":    looseObjectArray(),
		"reportMetadata": ga4ReportMetadataSchema(),
		"quota":          ga4QuotaSchema(),
		"warnings":       ga4StringArray(),
	})
}

func ga4HealthOutputSchema() json.RawMessage {
	definition := map[string]any{
		"type": "array",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"parameterName": map[string]any{"type": "string"},
				"displayName":   map[string]any{"type": "string"},
				"scope":         map[string]any{"type": "string"},
			},
		},
	}
	count := map[string]any{"type": "integer"}
	return ga4OutputSchema(map[string]any{
		"source":     map[string]any{"type": "string"},
		"kind":       map[string]any{"type": "string"},
		"propertyId": map[string]any{"type": "string"},
		"summary": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"webStreamCount": count, "otherStreamCount": count, "keyEventCount": count,
				"customDimensionCount": count, "customMetricCount": count, "issueCount": count,
			},
		},
		"issues":       looseObjectArray(),
		"webStreams":   looseObjectArray(),
		"otherStreams": looseObjectArray(),
		"keyEvents":    looseObjectArray(),
		"customDefinitions": map[string]any{
			"type":       "object",
			"properties": map[string]any{"dimensions": definition, "metrics": definition},
		},
		"warnings": ga4StringArray(),
	})
}

// ---------------------------------------------------------------------------
// list_google_analytics_properties

func listGoogleAnalyticsPropertiesTool(h ga4Handlers) ToolDefinition {
	return ToolDefinition{
		Name:  "list_google_analytics_properties",
		Title: "List Google Analytics properties",
		Description: "List the Google Analytics 4 properties the project's connected Google account can read, with each property's account and which one is bound to the project (isSelected). " +
			"Use it before set_google_analytics_property. Read-only, $0.00, cached for 15 minutes." + ga4ErrorNote,
		InputSchema: ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId"),
		OutputSchema: ga4OutputSchema(map[string]any{
			"properties": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"propertyId":         map[string]any{"type": "string"},
						"displayName":        map[string]any{"type": "string"},
						"accountDisplayName": map[string]any{"type": "string"},
						"isSelected":         map[string]any{"type": "boolean"},
					},
				},
			},
			"cached": map[string]any{"type": "boolean"},
		}),
		Group:             ga4Group,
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
			res, err := h.deps.GA4.ListProperties(ctx, pid, false)
			if err != nil {
				return h.outcome(ctx, pid, err, ga4PropertyHint)
			}
			sc, err := ga4StructuredContent(res)
			if err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{Text: formatGA4PropertiesText(res), StructuredContent: sc, Meta: ga4Meta(pid)}, nil
		},
	}
}

func formatGA4PropertiesText(res ga4.PropertyList) string {
	n := len(res.Properties)
	selected := ""
	cells := make([][]string, 0, n)
	for _, p := range res.Properties {
		if p.IsSelected {
			selected = p.PropertyID
		}
		cells = append(cells, []string{FormatCell(p.PropertyID), TruncateCell(p.DisplayName, 80), TruncateCell(p.AccountDisplayName, 80), FormatCell(p.IsSelected)})
	}
	text := fmt.Sprintf("%d Google Analytics 4 %s readable by the connected Google account; none is bound yet, so call set_google_analytics_property.", n, ga4PropertyNoun(n))
	if selected != "" {
		text = fmt.Sprintf("%d Google Analytics 4 %s readable by the connected Google account; bound property: %s.", n, ga4PropertyNoun(n), selected)
	}
	if len(cells) > 0 {
		text += "\n" + FormatTable([]string{"property", "name", "account", "selected"}, cells)
	}
	return text
}

func ga4PropertyNoun(n int) string {
	if n == 1 {
		return "property"
	}
	return "properties"
}

// ---------------------------------------------------------------------------
// set_google_analytics_property

type setGoogleAnalyticsPropertyArgs struct {
	ProjectID    string  `json:"projectId"`
	PropertyID   string  `json:"propertyId"`
	GA4AccountID *string `json:"ga4AccountId"`
}

func setGoogleAnalyticsPropertyTool(h ga4Handlers) ToolDefinition {
	return ToolDefinition{
		Name:  "set_google_analytics_property",
		Title: "Bind Google Analytics property",
		Description: "Bind one Google Analytics 4 property to the project by its resource name (properties/123456789, as list_google_analytics_properties returns it), together with its time zone and currency. " +
			"The property is checked live against the connected account's property list: an unlisted property is not_found. " +
			"Optional ga4AccountId must match the connected Google account, otherwise nothing changes (validation_error). Rebinding replaces the previous property, so confirm with the user first. This is the only Google Analytics write; it is idempotent." + ga4ErrorNote,
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"propertyId": map[string]any{
				"type": "string", "pattern": ga4.PropertyIDPattern.String(),
				"description": "Required. The GA4 property resource name from list_google_analytics_properties, such as properties/123456789.",
			},
			"ga4AccountId": map[string]any{
				"type": "string", "minLength": 1, "maxLength": maxGA4AccountIDRunes,
				"description": "Optional. Google account id the connection must belong to; a mismatch rejects the call without any change.",
			},
		}, "projectId", "propertyId"),
		OutputSchema: ga4OutputSchema(map[string]any{
			"propertyId":           map[string]any{"type": "string"},
			"propertyDisplayName":  map[string]any{"type": "string"},
			"propertyTimeZone":     map[string]any{"type": "string"},
			"propertyCurrencyCode": map[string]any{"type": "string"},
		}),
		Group:             ga4Group,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true, IdempotentHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in setGoogleAnalyticsPropertyArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			switch {
			case in.PropertyID == "":
				issues.Add("propertyId", reasonRequired)
			case !ga4.PropertyIDPattern.MatchString(in.PropertyID):
				issues.Add("propertyId", "must be a GA4 property resource name such as properties/123456789")
			}
			if in.GA4AccountID != nil {
				checkRunes(&issues, "ga4AccountId", *in.GA4AccountID, 1, maxGA4AccountIDRunes)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := h.ready(ctx, pid); err != nil {
				return ToolOutput{}, err
			}
			// D16: the account check reads the stored connection only, so a
			// mismatch costs no upstream call and mutates nothing.
			if in.GA4AccountID != nil {
				summary, err := h.deps.GA4.GetConnectionSummary(ctx, pid)
				if err != nil {
					return h.outcome(ctx, pid, err, ga4PropertyHint)
				}
				if !summary.Connected {
					return h.outcome(ctx, pid, domain.ErrNotConnected, ga4PropertyHint)
				}
				if summary.GoogleAccountID != *in.GA4AccountID {
					return ToolOutput{}, fmt.Errorf("%w: ga4AccountId does not match the Google account connected to this project; nothing changed", domain.ErrValidation)
				}
			}
			bound, err := h.deps.GA4.BindProperty(ctx, pid, in.PropertyID)
			if err != nil {
				return h.outcome(ctx, pid, err, ga4PropertyHint)
			}
			sc, err := ga4StructuredContent(bound)
			if err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{
				Text: fmt.Sprintf("Bound Google Analytics 4 property %s (%s; time zone %s, currency %s) to the project.",
					bound.PropertyID, TruncateCell(bound.PropertyDisplayName, 80), FormatCell(bound.PropertyTimeZone), FormatCell(bound.PropertyCurrencyCode)),
				StructuredContent: sc,
				Meta:              ga4Meta(pid),
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// Report tools.

// ga4ReportSpec describes one report tool. Its input arguments struct
// determines which inputs the tool accepts, so a locked channel has no
// channel input at all.
type ga4ReportSpec struct {
	name, title, description string
	kind                     string
	label                    string
	inputSchema              func() json.RawMessage
	outputSchema             func() json.RawMessage
	decode                   func(args json.RawMessage) (uuid.UUID, ga4.ReportRequest, error)
}

// ga4ReportInput builds the report request from validated tool arguments.
type ga4ReportInput interface {
	build(kind string) (uuid.UUID, ga4.ReportRequest, error)
}

// decodeGA4Report strictly decodes args into a fresh T and builds its request.
func decodeGA4Report[T any, PT interface {
	*T
	ga4ReportInput
}](kind string) func(json.RawMessage) (uuid.UUID, ga4.ReportRequest, error) {
	return func(args json.RawMessage) (uuid.UUID, ga4.ReportRequest, error) {
		in := PT(new(T))
		if err := DecodeArgs(args, in); err != nil {
			return uuid.Nil, ga4.ReportRequest{}, err
		}
		return in.build(kind)
	}
}

// ga4DatedArgs are the date inputs of every dated report.
type ga4DatedArgs struct {
	ProjectID string  `json:"projectId"`
	StartDate *string `json:"startDate"`
	EndDate   *string `json:"endDate"`
}

func (a ga4DatedArgs) fill(issues *InputIssues, req *ga4.ReportRequest) uuid.UUID {
	pid := ParseUUIDArg(issues, "projectId", a.ProjectID)
	checkGSCDate(issues, "startDate", a.StartDate)
	checkGSCDate(issues, "endDate", a.EndDate)
	req.StartDate, req.EndDate = deref(a.StartDate), deref(a.EndDate)
	return pid
}

// ga4CommonArgs are CommonGA4: projectId, the dates, limit and offset.
type ga4CommonArgs struct {
	ga4DatedArgs
	Limit  *int `json:"limit"`
	Offset *int `json:"offset"`
}

func (a ga4CommonArgs) fill(issues *InputIssues, req *ga4.ReportRequest) uuid.UUID {
	pid := a.ga4DatedArgs.fill(issues, req)
	checkIntRange(issues, "limit", a.Limit, 1, ga4.MaxLimit)
	checkMinInt(issues, "offset", a.Offset, 0)
	req.Limit, req.Offset = a.Limit, a.Offset
	return pid
}

func (a *ga4CommonArgs) build(kind string) (uuid.UUID, ga4.ReportRequest, error) {
	req := ga4.ReportRequest{Kind: kind}
	var issues InputIssues
	pid := a.fill(&issues, &req)
	return pid, req, issues.Err()
}

type ga4PagePerformanceArgs struct {
	ga4CommonArgs
	IncludeDate *bool   `json:"includeDate"`
	Channel     *string `json:"channel"`
}

func (a *ga4PagePerformanceArgs) build(kind string) (uuid.UUID, ga4.ReportRequest, error) {
	req := ga4.ReportRequest{Kind: kind}
	var issues InputIssues
	pid := a.fill(&issues, &req)
	checkEnum(&issues, "channel", a.Channel, ga4Channels)
	req.Channel = deref(a.Channel)
	req.IncludeDate = a.IncludeDate != nil && *a.IncludeDate
	return pid, req, issues.Err()
}

// ga4BreakdownArgs serve key_events and audience: breakdown, channel and
// comparePreviousPeriod.
type ga4BreakdownArgs struct {
	ga4CommonArgs
	Breakdown             *string `json:"breakdown"`
	Channel               *string `json:"channel"`
	ComparePreviousPeriod *bool   `json:"comparePreviousPeriod"`
}

func (a *ga4BreakdownArgs) build(kind string) (uuid.UUID, ga4.ReportRequest, error) {
	req := ga4.ReportRequest{Kind: kind}
	var issues InputIssues
	pid := a.fill(&issues, &req)
	breakdowns := ga4KeyEventBreakdowns
	if kind == ga4.KindAudience {
		breakdowns = ga4AudienceBreakdowns
	}
	checkEnum(&issues, "breakdown", a.Breakdown, breakdowns)
	checkEnum(&issues, "channel", a.Channel, ga4Channels)
	req.Breakdown, req.Channel = deref(a.Breakdown), deref(a.Channel)
	req.ComparePreviousPeriod = a.ComparePreviousPeriod != nil && *a.ComparePreviousPeriod
	return pid, req, issues.Err()
}

// ga4AcquisitionArgs serve traffic_acquisition, whose channel is locked to all.
type ga4AcquisitionArgs struct {
	ga4CommonArgs
	Breakdown             *string `json:"breakdown"`
	ComparePreviousPeriod *bool   `json:"comparePreviousPeriod"`
}

func (a *ga4AcquisitionArgs) build(kind string) (uuid.UUID, ga4.ReportRequest, error) {
	req := ga4.ReportRequest{Kind: kind}
	var issues InputIssues
	pid := a.fill(&issues, &req)
	checkEnum(&issues, "breakdown", a.Breakdown, ga4AcquisitionBreakdown)
	req.Breakdown = deref(a.Breakdown)
	req.ComparePreviousPeriod = a.ComparePreviousPeriod != nil && *a.ComparePreviousPeriod
	return pid, req, issues.Err()
}

// ga4OverviewArgs serve organic_overview: dates and trend, no paging.
type ga4OverviewArgs struct {
	ga4DatedArgs
	Trend *string `json:"trend"`
}

func (a *ga4OverviewArgs) build(kind string) (uuid.UUID, ga4.ReportRequest, error) {
	req := ga4.ReportRequest{Kind: kind}
	var issues InputIssues
	pid := a.fill(&issues, &req)
	checkEnum(&issues, "trend", a.Trend, ga4Trends)
	req.Trend = deref(a.Trend)
	return pid, req, issues.Err()
}

// ga4HealthArgs serve measurement_health: the project only.
type ga4HealthArgs struct {
	ProjectID string `json:"projectId"`
}

func (a *ga4HealthArgs) build(kind string) (uuid.UUID, ga4.ReportRequest, error) {
	var issues InputIssues
	pid := ParseUUIDArg(&issues, "projectId", a.ProjectID)
	return pid, ga4.ReportRequest{Kind: kind}, issues.Err()
}

var (
	ga4OrganicLandingPagesSpec = ga4ReportSpec{
		name:  "get_google_analytics_organic_landing_pages",
		title: "Get GA4 organic landing pages",
		description: "Report the project's GA4 Organic Search landing pages: sessions, active users, engaged sessions, engagement rate, key events and session key event rate per host and landing page, ordered by sessions. " +
			"The channel is fixed to organic_search. Restricted metrics are null in structuredContent and read \"restricted\" in the text, never 0. Continue with offset = pageInfo.nextOffset while pageInfo.hasMore. Read-only, $0.00, cached for 1 hour.",
		kind:         ga4.KindOrganicLandingPages,
		label:        "organic landing pages",
		inputSchema:  func() json.RawMessage { return ObjectSchema(ga4CommonProperties(nil), "projectId") },
		outputSchema: ga4TabularOutputSchema,
		decode:       decodeGA4Report[ga4CommonArgs](ga4.KindOrganicLandingPages),
	}
	ga4PagePerformanceSpec = ga4ReportSpec{
		name:  "get_google_analytics_page_performance",
		title: "Get GA4 page performance",
		description: "Report GA4 page performance per host and page path: views, active users, engagement duration and key events, ordered by views, for Organic Search (default) or all channels, optionally split by date. " +
			"Restricted metrics read \"restricted\". Read-only, $0.00, cached for 1 hour.",
		kind:  ga4.KindPagePerformance,
		label: "page performance",
		inputSchema: func() json.RawMessage {
			return ObjectSchema(ga4CommonProperties(map[string]any{
				"includeDate": map[string]any{"type": "boolean", "default": false, "description": "Also split rows by date."},
				"channel":     ga4ChannelProperty(),
			}), "projectId")
		},
		outputSchema: ga4TabularOutputSchema,
		decode:       decodeGA4Report[ga4PagePerformanceArgs](ga4.KindPagePerformance),
	}
	ga4KeyEventsSpec = ga4ReportSpec{
		name:  "get_google_analytics_key_events",
		title: "Get GA4 key events",
		description: "Report the GA4 key events (the lead conversions configured on the property, such as demo requests, quote requests, and signups) by event name, or by event and landing page, with key event and user counts, for Organic Search (default) or all channels. " +
			"comparePreviousPeriod works with breakdown event. Read-only, $0.00, cached for 1 hour.",
		kind:  ga4.KindKeyEvents,
		label: "key events",
		inputSchema: func() json.RawMessage {
			return ObjectSchema(ga4CommonProperties(map[string]any{
				"breakdown":             ga4BreakdownProperty(ga4KeyEventBreakdowns, `"event" (default) or "event_and_landing_page".`),
				"channel":               ga4ChannelProperty(),
				"comparePreviousPeriod": ga4CompareProperty(),
			}), "projectId")
		},
		outputSchema: ga4TabularOutputSchema,
		decode:       decodeGA4Report[ga4BreakdownArgs](ga4.KindKeyEvents),
	}
	ga4OrganicOverviewSpec = ga4ReportSpec{
		name:  "get_google_analytics_organic_overview",
		title: "Get GA4 organic overview",
		description: "Summarize GA4 Organic Search for a window against the equal-length period before it: sessions, active users, engaged sessions, engagement rate and key events with percent changes, a daily or weekly trend, and structured diagnostics such as key_events_sharp_decline. " +
			"The channel is fixed to organic_search. Read-only, $0.00, cached for 1 hour.",
		kind:  ga4.KindOrganicOverview,
		label: "organic overview",
		inputSchema: func() json.RawMessage {
			return ObjectSchema(map[string]any{
				"projectId": ProjectIDProperty(),
				"startDate": ga4DateProperty("YYYY-MM-DD. Give startDate and endDate together; default is the 28 complete days ending yesterday in the property's time zone."),
				"endDate":   ga4DateProperty("YYYY-MM-DD. An endDate after the property's last complete day is clamped to it."),
				"trend":     ga4BreakdownProperty(ga4Trends, `Trend granularity: "daily" (default) or "weekly".`),
			}, "projectId")
		},
		outputSchema: ga4OverviewOutputSchema,
		decode:       decodeGA4Report[ga4OverviewArgs](ga4.KindOrganicOverview),
	}
	ga4TrafficAcquisitionSpec = ga4ReportSpec{
		name:  "get_google_analytics_traffic_acquisition",
		title: "Get GA4 traffic acquisition",
		description: "Report GA4 sessions, active users, engagement and key events across all channels by default channel group, source / medium, or campaign. " +
			"The channel is fixed to all. The source_medium breakdown adds attribution diagnostics (unattributed share, internal referrals, case variants). comparePreviousPeriod works with breakdown channel_group. Read-only, $0.00, cached for 1 hour.",
		kind:  ga4.KindTrafficAcquisition,
		label: "traffic acquisition",
		inputSchema: func() json.RawMessage {
			return ObjectSchema(ga4CommonProperties(map[string]any{
				"breakdown":             ga4BreakdownProperty(ga4AcquisitionBreakdown, `"channel_group" (default), "source_medium" or "campaign".`),
				"comparePreviousPeriod": ga4CompareProperty(),
			}), "projectId")
		},
		outputSchema: ga4TabularOutputSchema,
		decode:       decodeGA4Report[ga4AcquisitionArgs](ga4.KindTrafficAcquisition),
	}
	ga4MeasurementHealthSpec = ga4ReportSpec{
		name:  "get_google_analytics_measurement_health",
		title: "Check GA4 measurement health",
		description: "Check the bound GA4 property's measurement setup from its configuration: web and other data streams, enhanced measurement and site search settings, configured key events, custom dimensions and metrics, and issues such as no web stream or no key events. " +
			"Run it when reports look empty or wrong. Read-only, $0.00, cached for 6 hours.",
		kind:  ga4.KindMeasurementHealth,
		label: "measurement health",
		inputSchema: func() json.RawMessage {
			return ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId")
		},
		outputSchema: ga4HealthOutputSchema,
		decode:       decodeGA4Report[ga4HealthArgs](ga4.KindMeasurementHealth),
	}
	ga4SiteSearchSpec = ga4ReportSpec{
		name:  "get_google_analytics_site_search",
		title: "Get GA4 site search",
		description: "Report the on-site search terms GA4 recorded (view_search_results events) with event counts, users, sessions and engagement, plus siteSearchActivity (detected, none or unknown). " +
			"The channel is fixed to all. Read-only, $0.00, cached for 1 hour.",
		kind:         ga4.KindSiteSearch,
		label:        "site search",
		inputSchema:  func() json.RawMessage { return ObjectSchema(ga4CommonProperties(nil), "projectId") },
		outputSchema: ga4TabularOutputSchema,
		decode:       decodeGA4Report[ga4CommonArgs](ga4.KindSiteSearch),
	}
	ga4AudienceSpec = ga4ReportSpec{
		name:  "get_google_analytics_audience_breakdown",
		title: "Get GA4 audience breakdown",
		description: "Report GA4 active users, sessions, engagement rate and key events by device, country, or new versus returning users, for Organic Search (default) or all channels. " +
			"comparePreviousPeriod works with breakdown device or new_vs_returning. Read-only, $0.00, cached for 1 hour.",
		kind:  ga4.KindAudience,
		label: "audience breakdown",
		inputSchema: func() json.RawMessage {
			return ObjectSchema(ga4CommonProperties(map[string]any{
				"breakdown":             ga4BreakdownProperty(ga4AudienceBreakdowns, `"device" (default), "country" or "new_vs_returning".`),
				"channel":               ga4ChannelProperty(),
				"comparePreviousPeriod": ga4CompareProperty(),
			}), "projectId")
		},
		outputSchema: ga4TabularOutputSchema,
		decode:       decodeGA4Report[ga4BreakdownArgs](ga4.KindAudience),
	}
)

// ga4ReportTool builds one report tool over ga4.Service.RunReport, which
// validates the kind and every report parameter (Spec 20 3.3).
func ga4ReportTool(h ga4Handlers, spec ga4ReportSpec) ToolDefinition {
	return ToolDefinition{
		Name:              spec.name,
		Title:             spec.title,
		Description:       spec.description + ga4ErrorNote,
		InputSchema:       spec.inputSchema(),
		OutputSchema:      spec.outputSchema(),
		Group:             ga4Group,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			pid, req, err := spec.decode(args)
			if err != nil {
				return ToolOutput{}, err
			}
			if err := h.ready(ctx, pid); err != nil {
				return ToolOutput{}, err
			}
			res, err := h.deps.GA4.RunReport(ctx, pid, req)
			if err != nil {
				return h.outcome(ctx, pid, err, ga4PropertyHint)
			}
			var text string
			switch {
			case res.Tabular != nil:
				text = formatGA4TabularText(*res.Tabular, spec.label)
			case res.Overview != nil:
				text = formatGA4OverviewText(*res.Overview)
			case res.Health != nil:
				text = formatGA4HealthText(*res.Health)
			}
			sc, err := ga4StructuredContent(res)
			if err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{Text: text, StructuredContent: sc, Meta: ga4Meta(pid)}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_search_opportunities

type searchOpportunitiesArgs struct {
	ProjectID string  `json:"projectId"`
	StartDate *string `json:"startDate"`
	EndDate   *string `json:"endDate"`
	Limit     *int    `json:"limit"`
}

func getSearchOpportunitiesTool(h ga4Handlers) ToolDefinition {
	return ToolDefinition{
		Name:  "get_search_opportunities",
		Title: "Get search opportunities",
		Description: "Rank the project's pages that sit in Search Console positions 4 to 20 by opportunity: round(100 * (0.5*demand + 0.3*business_value + 0.2*reachability)), where demand comes from Search Console impressions, business value from GA4 Organic Search key events (lead conversions such as demo requests, quote requests, and signups, else engagement rate), and reachability from position. " +
			"It needs both Search Console and GA4 connected with a site and property bound. Pages GA4 did not report are listed unscored (score null). scoring.scoreDataLimited flags thresholded, sampled or restricted GA4 data. Read-only, $0.00, cached for 1 hour." + ga4ErrorNote,
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"startDate": ga4DateProperty("YYYY-MM-DD. Give startDate and endDate together; default is the last 28 complete days."),
			"endDate":   ga4DateProperty("YYYY-MM-DD. Give startDate and endDate together."),
			"limit": map[string]any{
				"type": "integer", "minimum": 1, "maximum": opportunities.MaxLimit, "default": opportunities.DefaultLimit,
				"description": "Opportunities to return, 1 to 100 (default 50).",
			},
		}, "projectId"),
		OutputSchema: ga4OutputSchema(map[string]any{
			"source":             map[string]any{"type": "string"},
			"request":            ga4LooseObject(),
			"rowCount":           map[string]any{"type": "integer"},
			"totalCandidateRows": map[string]any{"type": "integer"},
			"rows":               looseObjectArray(),
			"scoring": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"formula":             map[string]any{"type": "string"},
					"businessValueMetric": map[string]any{"type": "string"},
					"engagementFallback":  map[string]any{"type": "boolean"},
					"ga4Connected":        map[string]any{"type": "boolean"},
					"scoreDataLimited":    map[string]any{"type": "boolean"},
					"ceiling":             map[string]any{"type": "integer"},
				},
			},
			"coverage":       ga4LooseObject(),
			"truncated":      ga4LooseObject(),
			"warnings":       ga4StringArray(),
			"reportMetadata": ga4LooseObject(),
			"quota":          ga4QuotaSchema(),
			"meta":           ga4LooseObject(),
			"cached":         map[string]any{"type": "boolean"},
		}),
		Group:             ga4Group,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in searchOpportunitiesArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			checkGSCDate(&issues, "startDate", in.StartDate)
			checkGSCDate(&issues, "endDate", in.EndDate)
			checkIntRange(&issues, "limit", in.Limit, 1, opportunities.MaxLimit)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireKnownProject(ctx, h.projects, pid); err != nil {
				return ToolOutput{}, err
			}
			if h.deps.Opportunities == nil {
				return ToolOutput{}, errOpportunitiesUnavailable
			}
			// MCP is strict (Approved Decision 4): both sources are required.
			res, err := h.deps.Opportunities.GetOpportunities(ctx, pid, opportunities.Request{
				StartDate:  deref(in.StartDate),
				EndDate:    deref(in.EndDate),
				Limit:      intOr(in.Limit, 0),
				RequireGA4: true,
			})
			if err != nil {
				return h.outcome(ctx, pid, err, "")
			}
			sc, err := ga4StructuredContent(res)
			if err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{Text: formatOpportunitiesText(res), StructuredContent: sc, Meta: ga4Meta(pid)}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// Text formatting.

// formatGA4MetricCell renders one metric cell: "restricted" for a metric that
// is present with a nil value (GA4 restricted it), "—" for an absent one, and
// the number otherwise.
func formatGA4MetricCell(metrics map[string]*float64, name string) string {
	v, ok := metrics[name]
	switch {
	case !ok:
		return emptyCell
	case v == nil:
		return restrictedCell
	default:
		return formatFloat(*v)
	}
}

// formatPercentChange renders a fractional change as a signed percentage; nil is "—".
func formatPercentChange(v *float64) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return emptyCell
	}
	return fmt.Sprintf("%+.1f%%", 100**v)
}

// orderedMetrics returns the metric names seen in maps, in ga4MetricOrder
// first and then alphabetically.
func orderedMetrics(maps ...map[string]*float64) []string {
	seen := map[string]bool{}
	for _, m := range maps {
		for k := range m {
			seen[k] = true
		}
	}
	out := make([]string, 0, len(seen))
	for _, name := range ga4MetricOrder {
		if seen[name] {
			out = append(out, name)
			delete(seen, name)
		}
	}
	rest := make([]string, 0, len(seen))
	for k := range seen {
		rest = append(rest, k)
	}
	slices.Sort(rest)
	return append(out, rest...)
}

func ga4SortedKeys[V any](maps ...map[string]V) []string {
	seen := map[string]bool{}
	for _, m := range maps {
		for k := range m {
			seen[k] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// capPreview keeps the first ComparisonRowLimit rows and returns the overflow
// line for the rest, which stay in structuredContent.
func capPreview(rows [][]string, what string) ([][]string, string) {
	if len(rows) <= ComparisonRowLimit {
		return rows, ""
	}
	return rows[:ComparisonRowLimit], fmt.Sprintf("…%d more rows in structuredContent; this %s preview shows the first %d.",
		len(rows)-ComparisonRowLimit, what, ComparisonRowLimit)
}

const emptyOrganicHint = "No Organic Search rows for this window. Verify the date range, check get_google_analytics_traffic_acquisition to see which channels bring sessions, or run get_google_analytics_measurement_health to check the tracking setup."

// ga4Notes renders the shared model-facing hints: the clamped end date and
// the active data limitations.
func ga4Notes(warnings []string, endDate string, md ga4.ReportMetadata) []string {
	var notes []string
	if slices.Contains(warnings, ga4.WarnEndDateClamped) {
		notes = append(notes, fmt.Sprintf("endDate was clamped to %s, the last complete day in the property's time zone.", endDate))
	}
	if md.HasLimitedData {
		var flags []string
		if md.SubjectToThresholding {
			flags = append(flags, "subjectToThresholding")
		}
		if len(md.Sampling) > 0 {
			flags = append(flags, "sampling")
		}
		if md.DataLossFromOtherRow {
			flags = append(flags, "dataLossFromOtherRow")
		}
		if len(md.RestrictedMetrics) > 0 {
			names := make([]string, len(md.RestrictedMetrics))
			for i, n := range md.RestrictedMetrics {
				names[i] = FormatCell(n)
			}
			flags = append(flags, "restrictedMetrics ("+strings.Join(names, ", ")+")")
		}
		notes = append(notes, "Limited data (hasLimitedData): "+strings.Join(flags, ", ")+
			". Treat the numbers as directional; restricted metrics read \"restricted\", never 0.")
	}
	if len(warnings) > 0 {
		notes = append(notes, "Warnings: "+strings.Join(warnings, ", ")+".")
	}
	return notes
}

func formatGA4Diagnostics(label string, diags []ga4.Diagnostic) string {
	if len(diags) == 0 {
		return ""
	}
	lines := []string{label + ":"}
	for _, d := range diags {
		line := fmt.Sprintf("- [%s] %s: %s", d.Severity, d.Code, FormatCell(d.Message))
		if len(d.Hosts) > 0 {
			hosts := make([]string, len(d.Hosts))
			for i, h := range d.Hosts {
				hosts[i] = TruncateCell(h, 80)
			}
			line += " (hosts: " + strings.Join(hosts, ", ") + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func formatGA4TabularText(rep ga4.TabularReport, label string) string {
	r := rep.Request
	header := fmt.Sprintf("GA4 %s from %s to %s (channel %s", label, r.StartDate, r.EndDate, r.Channel)
	if r.Breakdown != "" {
		header += ", breakdown " + r.Breakdown
	}
	header += fmt.Sprintf("): %d of %d %s from offset %d.", rep.RowCount, rep.TotalRowCount, plural(rep.TotalRowCount, "row"), r.Offset)
	parts := []string{header}

	// The hints, the comparison preview and the caveats come before the rows
	// table: at large limits the table alone fills MCPTextCharBudget, and
	// TruncateText cuts whatever follows it.
	if rep.PageInfo.HasMore && rep.PageInfo.NextOffset != nil {
		parts = append(parts, fmt.Sprintf("More rows exist: call again with offset set to nextOffset %d.", *rep.PageInfo.NextOffset))
	}
	parts = append(parts, ga4Notes(rep.Warnings, r.EndDate, rep.ReportMetadata)...)
	if r.Channel == ga4.ChannelOrganicSearch && rep.TotalRowCount == 0 {
		parts = append(parts, emptyOrganicHint)
	}
	if a := rep.SiteSearchActivity; a != nil {
		parts = append(parts, "Site search activity: "+a.Status+".")
	}
	if c := rep.DiagnosticCoverage; c != nil && !c.Complete {
		parts = append(parts, fmt.Sprintf("Attribution diagnostics saw %d of %d rows.", c.FetchedRowCount, c.TotalRowCount))
	}
	if d := formatGA4Diagnostics("Diagnostics", rep.Diagnostics); d != "" {
		parts = append(parts, d)
	}
	if rep.Comparison != nil {
		parts = append(parts, formatGA4ComparisonText(*rep.Comparison))
	}

	if len(rep.Rows) > 0 {
		dimMaps := make([]map[string]string, len(rep.Rows))
		metricMaps := make([]map[string]*float64, len(rep.Rows))
		for i, row := range rep.Rows {
			dimMaps[i], metricMaps[i] = row.Dimensions, row.Metrics
		}
		dims := ga4SortedKeys(dimMaps...)
		metrics := orderedMetrics(metricMaps...)
		cells := make([][]string, 0, len(rep.Rows))
		for _, row := range rep.Rows {
			line := make([]string, 0, len(dims)+len(metrics))
			for _, d := range dims {
				line = append(line, TruncateCell(row.Dimensions[d], 80))
			}
			for _, m := range metrics {
				line = append(line, formatGA4MetricCell(row.Metrics, m))
			}
			cells = append(cells, line)
		}
		table := FormatTable(append(dims, metrics...), cells)
		if len(parts) > 1 {
			table = "Rows:\n" + table
		}
		parts = append(parts, table)
	}
	return strings.Join(parts, "\n")
}

func formatGA4ComparisonText(c ga4.Comparison) string {
	header := fmt.Sprintf("Comparison with the previous period %s to %s: %d %s.", c.PreviousStartDate, c.PreviousEndDate, len(c.Rows), plural(len(c.Rows), "key"))
	if len(c.Rows) == 0 {
		return header
	}
	keyMaps := make([]map[string]string, 0, len(c.Rows))
	metricMaps := make([]map[string]*float64, 0, 3*len(c.Rows))
	for _, row := range c.Rows {
		keyMaps = append(keyMaps, row.Key)
		metricMaps = append(metricMaps, row.Current, row.Previous, row.PercentChange)
	}
	dims := ga4SortedKeys(keyMaps...)
	metrics := orderedMetrics(metricMaps...)
	headers := slices.Clone(dims)
	for _, m := range metrics {
		headers = append(headers, m, m+" prev", m+" change")
	}
	cells := make([][]string, 0, len(c.Rows))
	for _, row := range c.Rows {
		line := make([]string, 0, len(headers))
		for _, d := range dims {
			line = append(line, TruncateCell(row.Key[d], 80))
		}
		for _, m := range metrics {
			line = append(line, formatGA4MetricCell(row.Current, m), formatGA4MetricCell(row.Previous, m), formatPercentChange(row.PercentChange[m]))
		}
		cells = append(cells, line)
	}
	cells, overflow := capPreview(cells, "comparison")
	text := header + "\n" + FormatTable(headers, cells)
	if overflow != "" {
		text += "\n" + overflow
	}
	return text
}

func formatGA4OverviewText(rep ga4.OverviewReport) string {
	r := rep.Request
	parts := []string{fmt.Sprintf("GA4 organic overview from %s to %s versus %s to %s (trend %s).",
		r.StartDate, r.EndDate, r.PreviousStartDate, r.PreviousEndDate, r.Trend)}
	metrics := orderedMetrics(rep.Current, rep.Previous, rep.Comparison)
	cells := make([][]string, 0, len(metrics))
	for _, m := range metrics {
		cells = append(cells, []string{m, formatGA4MetricCell(rep.Current, m), formatGA4MetricCell(rep.Previous, m), formatPercentChange(rep.Comparison[m])})
	}
	parts = append(parts, FormatTable([]string{"metric", "current", "previous", "change"}, cells))
	if c := rep.Comparison["sessions"]; c != nil && *c <= sessionDropThreshold {
		parts = append(parts, fmt.Sprintf("Organic sessions dropped %.0f%% versus the previous period (%s to %s); check get_google_analytics_organic_landing_pages for the pages that lost traffic.",
			-100**c, formatGA4MetricCell(rep.Previous, "sessions"), formatGA4MetricCell(rep.Current, "sessions")))
	}
	if s := rep.Current["sessions"]; s != nil && *s == 0 {
		parts = append(parts, emptyOrganicHint)
	}
	if len(rep.Trend) > 0 {
		trendMaps := make([]map[string]*float64, len(rep.Trend))
		for i, p := range rep.Trend {
			trendMaps[i] = p.Metrics
		}
		trendMetrics := orderedMetrics(trendMaps...)
		trendCells := make([][]string, 0, len(rep.Trend))
		for _, p := range rep.Trend {
			line := []string{TruncateCell(p.Period, 20)}
			for _, m := range trendMetrics {
				line = append(line, formatGA4MetricCell(p.Metrics, m))
			}
			trendCells = append(trendCells, line)
		}
		trendCells, overflow := capPreview(trendCells, "trend")
		parts = append(parts, "Trend:\n"+FormatTable(append([]string{"period"}, trendMetrics...), trendCells))
		if overflow != "" {
			parts = append(parts, overflow)
		}
	}
	if d := formatGA4Diagnostics("Diagnostics", rep.Diagnostics); d != "" {
		parts = append(parts, d)
	}
	parts = append(parts, ga4Notes(rep.Warnings, r.EndDate, rep.ReportMetadata)...)
	return strings.Join(parts, "\n")
}

func formatGA4HealthText(rep ga4.HealthReport) string {
	s := rep.Summary
	parts := []string{fmt.Sprintf("GA4 measurement health for %s: %d web %s, %d other %s, %d key %s, %d custom %s, %d custom %s, %d %s.",
		rep.PropertyID, s.WebStreamCount, plural(s.WebStreamCount, "stream"), s.OtherStreamCount, plural(s.OtherStreamCount, "stream"),
		s.KeyEventCount, plural(s.KeyEventCount, "event"), s.CustomDimensionCount, plural(s.CustomDimensionCount, "dimension"),
		s.CustomMetricCount, plural(s.CustomMetricCount, "metric"), s.IssueCount, plural(s.IssueCount, "issue"))}
	if d := formatGA4Diagnostics("Issues", rep.Issues); d != "" {
		parts = append(parts, d)
	}
	if len(rep.WebStreams) > 0 {
		cells := make([][]string, 0, len(rep.WebStreams))
		for _, w := range rep.WebStreams {
			cells = append(cells, []string{TruncateCell(w.DisplayName, 60), TruncateCell(w.DefaultURI, 80),
				FormatCell(w.EnhancedMeasurement.StreamEnabled), FormatCell(w.EnhancedMeasurement.SiteSearchEnabled)})
		}
		parts = append(parts, FormatTable([]string{"web stream", "default URI", "enhanced measurement", "site search"}, cells))
	}
	if len(rep.KeyEvents) > 0 {
		names := make([]string, len(rep.KeyEvents))
		for i, k := range rep.KeyEvents {
			names[i] = TruncateCell(k.EventName, 60)
		}
		parts = append(parts, "Key events: "+strings.Join(names, ", ")+".")
	}
	for _, group := range []struct {
		label string
		defs  []ga4.CustomDefinition
	}{{"Custom dimensions", rep.CustomDefinitions.Dimensions}, {"Custom metrics", rep.CustomDefinitions.Metrics}} {
		if len(group.defs) == 0 {
			continue
		}
		names := make([]string, len(group.defs))
		for i, d := range group.defs {
			names[i] = TruncateCell(d.ParameterName, 60) + " (" + FormatCell(d.Scope) + ")"
		}
		parts = append(parts, group.label+": "+strings.Join(names, ", ")+".")
	}
	if len(rep.Warnings) > 0 {
		parts = append(parts, "Warnings: "+strings.Join(rep.Warnings, ", ")+".")
	}
	return strings.Join(parts, "\n")
}

// opportunityMetricCells maps a leaderboard row's GA4 metrics for
// formatGA4MetricCell: a metric GA4 restricted is present with nil, and a
// metric the row lacks (a gsc_only row) is absent.
func opportunityMetricCells(row opportunities.Row) map[string]*float64 {
	m := map[string]*float64{}
	if row.Sessions != nil {
		v := float64(*row.Sessions)
		m["sessions"] = &v
	}
	if row.KeyEvents != nil {
		m["keyEvents"] = row.KeyEvents
	}
	for _, name := range row.RestrictedMetrics {
		if _, ok := m[name]; !ok {
			m[name] = nil
		}
	}
	return m
}

func formatOpportunitiesText(res opportunities.Result) string {
	r := res.Request
	parts := []string{fmt.Sprintf("Search opportunities for %s from %s to %s (Search Console positions 4 to 20 joined with GA4 Organic Search landing pages; source %s): %d of %d %s; business value metric %s, score ceiling %d.",
		FormatCell(r.SiteURL), r.StartDate, r.EndDate, res.Source, res.RowCount, res.TotalCandidateRows, plural(res.TotalCandidateRows, "candidate"),
		res.Scoring.BusinessValueMetric, res.Scoring.Ceiling)}
	if res.Scoring.ScoreDataLimited {
		parts = append(parts, "scoreDataLimited: GA4 data was thresholded, sampled or restricted, so treat the scores as directional.")
	}
	if len(res.Rows) > 0 {
		cells := make([][]string, 0, len(res.Rows))
		for _, row := range res.Rows {
			score := emptyCell
			if row.Score != nil {
				score = formatFloat(*row.Score)
			}
			metrics := opportunityMetricCells(row)
			cells = append(cells, []string{score, TruncateCell(row.URL, 100), strconv.FormatFloat(roundTo(row.Position, 1), 'f', 1, 64), FormatCell(row.Impressions),
				FormatCell(row.Clicks), formatGA4MetricCell(metrics, "sessions"), formatGA4MetricCell(metrics, "keyEvents"),
				FormatCell(row.JoinStatus), TruncateCell(row.Action, 80)})
		}
		parts = append(parts, FormatTable([]string{"score", "url", "position", "impressions", "clicks", "sessions", "keyEvents", "join", "action"}, cells))
		if res.Coverage.GSCOnlyPages > 0 {
			parts = append(parts, fmt.Sprintf("%d %s had no GA4 Organic Search landing page match and stay unscored (score %s).",
				res.Coverage.GSCOnlyPages, plural(res.Coverage.GSCOnlyPages, "page"), emptyCell))
		}
	} else {
		parts = append(parts, "No pages rank in Search Console positions 4 to 20 for this window.")
	}
	if slices.Contains(res.Warnings, opportunities.WarningGA4NoOrganicLandingPages) {
		parts = append(parts, "GA4 returned no organic landing pages for this window while Search Console has candidates (ga4_no_organic_landing_pages); check get_google_analytics_organic_landing_pages and get_google_analytics_measurement_health.")
	}
	if len(res.Warnings) > 0 {
		parts = append(parts, "Warnings: "+strings.Join(res.Warnings, ", ")+".")
	}
	if res.Meta.Degraded {
		parts = append(parts, "[degraded: local fallback]")
	}
	return strings.Join(parts, "\n")
}
