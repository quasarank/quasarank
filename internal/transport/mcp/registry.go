// Package mcptransport holds the transport-neutral Model Context Protocol (MCP)
// tool registry shared by the MCP server and the SAM conversational agent,
// together with its input guards, text formatting, and safe error mapping.
package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	projctx "github.com/quasarank/quasarank/internal/app/context"
)

// ToolFunc executes one registered tool against validated raw JSON arguments.
type ToolFunc func(ctx context.Context, args json.RawMessage) (ToolOutput, error)

// ToolAnnotations mirrors MCP 2025-03-26+ behavioral hints for client confirmation UX.
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// ToolDefinition describes one callable Quasarank MCP tool in the shared registry.
type ToolDefinition struct {
	Name              string           // Canonical snake_case MCP tool name
	Title             string           // Human-readable display title for MCP clients
	Description       string           // Actionable model-facing tool description
	InputSchema       json.RawMessage  // Valid JSON Schema Draft 2020-12 object schema
	OutputSchema      json.RawMessage  // Open JSON Schema object (never additionalProperties:false)
	Group             string           // One of the 11 canonical group slugs
	RequiresProjectID bool             // True when tool takes projectId and scopes to one project
	IsWidget          bool             // True ONLY for show_serp_results and show_search_console_performance
	IsWrite           bool             // True when tool mutates local state or triggers paid/external work
	WidgetSource      bool             // True for get_serp_results and get_search_console_performance
	Annotations       *ToolAnnotations // Published to MCP clients in tools/list
	Meta              map[string]any   // Optional tool-level _meta (e.g. ui.resourceUri for widgets)
	Handler           ToolFunc         // Service-backed execution handler
}

// ToolOutput is the transport-neutral result produced by every ToolFunc.
type ToolOutput struct {
	Text              string         // Human/model-readable summary/table (capped at 40,000 chars)
	StructuredContent any            // Typed JSON-serializable payload matching OutputSchema
	IsError           bool           // True for model-recoverable domain/validation errors
	WidgetResourceURI string         // Non-empty ("ui://quasarank/research-v1.html") for widget tools
	Meta              map[string]any // Optional _meta entries (projectId, url, quasarankWidget)
}

// ListOptions filters and transforms tool definitions for different callers (MCP vs SAM).
type ListOptions struct {
	IncludeWidgets bool     // True only when caller negotiated MCP Apps UI capability
	StripProjectID bool     // True for 30/60 SAM: removes "projectId" from InputSchema properties & required
	Groups         []string // Optional allowlist of group slugs; empty returns all registered groups
	ExcludeNames   []string // Optional denylist (e.g. SAM excludes list_projects, create_project, get_project_context)
}

// ToolRegistry is the single source of truth for all Quasarank tools across MCP and SAM.
type ToolRegistry interface {
	List(opts ListOptions) []ToolDefinition
	Invoke(ctx context.Context, name string, args json.RawMessage) (ToolOutput, error)
}

// CanonicalGroups is the ordered list of the 11 tool group slugs. The B2C
// Local SEO group (Group 6) is retired under the No-E-Commerce / No-B2C policy.
var CanonicalGroups = []string{"projects", "keywords", "domain_serp", "ai_visibility", "rank_tracking",
	"gsc", "ga4", "site_audit", "indexnow", "reports", "widgets"}

// ErrUnknownTool is returned by Invoke for a name that is not registered.
var ErrUnknownTool = errors.New("mcptransport: unknown tool")

// widgetToolNames are the only tools allowed to set IsWidget.
var widgetToolNames = []string{"show_serp_results", "show_search_console_performance"}

// CallerInfo carries per-call attribution metadata.
type CallerInfo struct {
	Source       string // SourceStdio, SourceHTTP or SourceSAM
	ClientLabel  string
	BaseURL      string
	SupportsApps bool
}

// IsSAM reports whether the call comes from the SAM conversational agent.
func (c CallerInfo) IsSAM() bool {
	return c.Source == SourceSAM
}

// Author returns the project-context author recorded for writes by this caller.
func (c CallerInfo) Author() string {
	if c.IsSAM() {
		return projctx.AuthorSAM
	}
	return projctx.AuthorMCP
}

type callerKey struct{}

type injectedProjectIDKey struct{}

// WithCaller binds c to ctx.
func WithCaller(ctx context.Context, c CallerInfo) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom returns the CallerInfo bound to ctx, or the zero value when absent.
func CallerFrom(ctx context.Context) CallerInfo {
	c, _ := ctx.Value(callerKey{}).(CallerInfo)
	return c
}

// WithInjectedProjectID binds an immutable session project ID to ctx. Invoke
// then overwrites projectId in the arguments of every RequiresProjectID tool.
func WithInjectedProjectID(ctx context.Context, projectID string) context.Context {
	return context.WithValue(ctx, injectedProjectIDKey{}, projectID)
}

// InjectedProjectID returns the project ID bound by WithInjectedProjectID, or "".
func InjectedProjectID(ctx context.Context) string {
	id, _ := ctx.Value(injectedProjectIDKey{}).(string)
	return id
}

// RegistryOptions configures a Registry.
type RegistryOptions struct {
	Logger  *slog.Logger
	Widgets *WidgetStore // Snapshots WidgetSource results for MCP Apps callers; nil disables
}

// ToolDeps are the services behind every tool group implemented so far.
// Nil services are allowed for listing; handlers require them.
type ToolDeps struct {
	ProjectToolDeps
	KeywordsToolDeps
	AuditToolDeps
	BacklinksToolDeps
	DomainSerpToolDeps
	AIVisToolDeps
	RankToolDeps
	GSCToolDeps
	GA4ToolDeps
	IndexNowToolDeps
	ReportsToolDeps
	Widgets *WidgetStore
	Logger  *slog.Logger
	// FallbackBaseURL is the absolute base (for example http://127.0.0.1:7810)
	// used for links such as the Search Console connectUrl and the GA4
	// actionUrl when a call carries no CallerInfo.BaseURL.
	FallbackBaseURL string
}

// defaultRegistryCapacity is the number of tools NewDefaultRegistry registers.
const defaultRegistryCapacity = 77

// NewDefaultRegistry registers every implemented tool across the projects,
// keywords, domain_serp (backlinks, domain overview/suggestions, SERP results,
// SERP locations, SERP competitors, ranked keywords), ai_visibility,
// rank_tracking, gsc, ga4, site_audit, indexnow, reports, and widgets groups
// (the widgets are listed only for MCP Apps callers). Every project-scoped
// group takes ProjectToolDeps.Projects through its constructor so unknown
// project IDs return not_found consistently.
func NewDefaultRegistry(deps ToolDeps) (*Registry, error) {
	gscDeps := deps.GSCToolDeps
	gscDeps.fallbackBaseURL = deps.FallbackBaseURL
	ga4Deps := deps.GA4ToolDeps
	ga4Deps.fallbackBaseURL = deps.FallbackBaseURL
	reportDeps := deps.ReportsToolDeps
	reportDeps.fallbackBaseURL = deps.FallbackBaseURL
	defs := make([]ToolDefinition, 0, defaultRegistryCapacity)
	defs = append(defs, ProjectTools(deps.ProjectToolDeps)...)
	defs = append(defs, KeywordsTools(deps.KeywordsToolDeps, deps.Projects)...)
	defs = append(defs, AuditTools(deps.AuditToolDeps, deps.Projects)...)
	defs = append(defs, BacklinksTools(deps.BacklinksToolDeps, deps.Projects)...)
	defs = append(defs, DomainSerpTools(deps.DomainSerpToolDeps, deps.Projects)...)
	defs = append(defs, AIVisTools(deps.AIVisToolDeps)...)
	defs = append(defs, RankTools(deps.RankToolDeps, deps.Projects)...)
	defs = append(defs, GSCTools(gscDeps, deps.Projects)...)
	defs = append(defs, GA4Tools(ga4Deps, deps.Projects)...)
	defs = append(defs, IndexNowTools(deps.IndexNowToolDeps, deps.Projects)...)
	defs = append(defs, ReportTools(reportDeps, deps.Projects)...)
	defs = append(defs, WidgetTools(deps.Widgets)...)
	return NewRegistry(RegistryOptions{Logger: deps.Logger, Widgets: deps.Widgets}, defs...)
}

// registeredTool is one definition plus its schema variants, computed once.
type registeredTool struct {
	def           ToolDefinition
	samInput      json.RawMessage // projectId stripped when RequiresProjectID
	nonAppsOutput json.RawMessage // resultId stripped when WidgetSource
}

// Registry is the locked ToolRegistry implementation.
type Registry struct {
	logger  *slog.Logger
	widgets *WidgetStore
	tools   map[string]*registeredTool
	names   []string // sorted
}

var _ ToolRegistry = (*Registry)(nil)

// NewRegistry validates defs and memoizes their schema variants.
func NewRegistry(opts RegistryOptions, defs ...ToolDefinition) (*Registry, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	r := &Registry{logger: logger, widgets: opts.Widgets, tools: make(map[string]*registeredTool, len(defs))}
	for _, def := range defs {
		if err := validateDefinition(def); err != nil {
			return nil, err
		}
		if _, dup := r.tools[def.Name]; dup {
			return nil, fmt.Errorf("mcptransport: duplicate tool name %q", def.Name)
		}
		rt := &registeredTool{def: def, samInput: def.InputSchema, nonAppsOutput: def.OutputSchema}
		var err error
		if def.RequiresProjectID {
			if rt.samInput, err = stripSchemaProperty(def.InputSchema, "projectId", true); err != nil {
				return nil, fmt.Errorf("mcptransport: tool %q: SAM input schema: %w", def.Name, err)
			}
		}
		if def.WidgetSource {
			if rt.nonAppsOutput, err = stripSchemaProperty(def.OutputSchema, "resultId", false); err != nil {
				return nil, fmt.Errorf("mcptransport: tool %q: non-Apps output schema: %w", def.Name, err)
			}
		}
		r.tools[def.Name] = rt
		r.names = append(r.names, def.Name)
	}
	slices.Sort(r.names)
	return r, nil
}

func validateDefinition(def ToolDefinition) error {
	if strings.TrimSpace(def.Name) == "" {
		return errors.New("mcptransport: tool name must not be empty")
	}
	if !slices.Contains(CanonicalGroups, def.Group) {
		return fmt.Errorf("mcptransport: tool %q: group %q is not a canonical group", def.Name, def.Group)
	}
	if def.Handler == nil {
		return fmt.Errorf("mcptransport: tool %q: handler must not be nil", def.Name)
	}
	if err := requireObjectTypeSchema(def.InputSchema); err != nil {
		return fmt.Errorf("mcptransport: tool %q: input schema: %w", def.Name, err)
	}
	if err := requireObjectTypeSchema(def.OutputSchema); err != nil {
		return fmt.Errorf("mcptransport: tool %q: output schema: %w", def.Name, err)
	}
	if err := AssertOpenOutputSchema(def.OutputSchema); err != nil {
		return fmt.Errorf("mcptransport: tool %q: %w", def.Name, err)
	}
	if def.IsWidget && !slices.Contains(widgetToolNames, def.Name) {
		return fmt.Errorf("mcptransport: tool %q: IsWidget is reserved for %s", def.Name, strings.Join(widgetToolNames, " and "))
	}
	return nil
}

// requireObjectTypeSchema checks that raw is a JSON object with "type": "object".
func requireObjectTypeSchema(raw json.RawMessage) error {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return errors.New("must be a JSON object")
	}
	if m["type"] != "object" {
		return errors.New(`must declare "type": "object"`)
	}
	return nil
}

// stripSchemaProperty returns schema with name removed from "properties" and,
// when fromRequired, from "required". An emptied "required" key is dropped.
func stripSchemaProperty(schema json.RawMessage, name string, fromRequired bool) (json.RawMessage, error) {
	var m map[string]any
	if err := json.Unmarshal(schema, &m); err != nil {
		return nil, err
	}
	if props, ok := m["properties"].(map[string]any); ok {
		delete(props, name)
	}
	if fromRequired {
		if req, ok := m["required"].([]any); ok {
			req = slices.DeleteFunc(req, func(v any) bool { return v == name })
			if len(req) == 0 {
				delete(m, "required")
			} else {
				m["required"] = req
			}
		}
	}
	return json.Marshal(m)
}

// List returns the definitions selected by opts, sorted by name. Schema bytes,
// annotations, and meta maps are fresh copies that callers may mutate.
func (r *Registry) List(opts ListOptions) []ToolDefinition {
	out := make([]ToolDefinition, 0, len(r.names))
	for _, name := range r.names {
		rt := r.tools[name]
		def := rt.def
		if len(opts.Groups) > 0 && !slices.Contains(opts.Groups, def.Group) {
			continue
		}
		if slices.Contains(opts.ExcludeNames, def.Name) {
			continue
		}
		if def.IsWidget && !opts.IncludeWidgets {
			continue
		}
		input, output := def.InputSchema, def.OutputSchema
		if opts.StripProjectID {
			input = rt.samInput
		}
		if !opts.IncludeWidgets {
			output = rt.nonAppsOutput
		}
		def.InputSchema = bytes.Clone(input)
		def.OutputSchema = bytes.Clone(output)
		if def.Annotations != nil {
			a := *def.Annotations
			def.Annotations = &a
		}
		def.Meta = maps.Clone(def.Meta)
		out = append(out, def)
	}
	return out
}

// Invoke runs the named tool: DoS guard, project ID injection, handler, error
// mapping, the text budget, then the widget snapshot hook for successful
// WidgetSource results of MCP Apps callers. A handler panic is contained and
// yields internal_error. Only an unknown name returns a Go error.
func (r *Registry) Invoke(ctx context.Context, name string, args json.RawMessage) (ToolOutput, error) {
	rt, ok := r.tools[name]
	if !ok {
		return ToolOutput{}, ErrUnknownTool
	}
	if rejected, ok := r.guardInput(name, args); ok {
		return rejected, nil
	}
	if pid := InjectedProjectID(ctx); pid != "" && rt.def.RequiresProjectID {
		injected, err := injectProjectID(args, pid)
		if err != nil {
			return MapToolError(name, err, r.logger), nil
		}
		args = injected
	}
	out, err := r.runHandler(ctx, rt.def.Handler, name, args)
	if err != nil {
		out = MapToolError(name, err, r.logger)
	}
	out.Text = TruncateText(out.Text)
	// The resultId hint is appended after the budget so truncation never
	// hides it; the hint stays visible even when the main table is truncated.
	if err == nil && !out.IsError && out.StructuredContent != nil &&
		rt.def.WidgetSource && r.widgets != nil && CallerFrom(ctx).SupportsApps {
		out = r.widgets.Remember(ctx, name, args, out)
	}
	return out, nil
}

// runHandler calls handler and contains any panic it raises. The SDK runs
// tool calls on its own goroutines with no recover, so an uncontained panic
// would end the whole process. A panic logs only the tool name and the panic
// value, never the arguments, and yields the internal_error envelope with a
// nil error.
func (r *Registry) runHandler(ctx context.Context, handler ToolFunc, name string, args json.RawMessage) (out ToolOutput, err error) {
	defer func() {
		if v := recover(); v != nil {
			r.logger.Error("mcp tool panicked", "tool", name, "panic", fmt.Sprint(v))
			out, err = ErrorOutput("internal_error", fmt.Sprintf(internalErrorMsgFmt, name), nil), nil
		}
	}()
	return handler(ctx, args)
}

// guardInput applies CountAndCheckJSONElements and reports the rejection
// envelope when the input must not reach the handler.
func (r *Registry) guardInput(name string, args json.RawMessage) (ToolOutput, bool) {
	_, err := CountAndCheckJSONElements(args, MaxToolInputElements, MaxToolInputDepth)
	if err == nil {
		return ToolOutput{}, false
	}
	var limitErr *InputLimitError
	switch {
	case errors.As(err, &limitErr) && limitErr.Kind == "depth":
		return inputTooLargeOutput(
			fmt.Sprintf("Tool input exceeds the maximum allowed JSON nesting depth of %d.", limitErr.Limit),
			map[string]any{"maxDepth": limitErr.Limit}), true
	case errors.As(err, &limitErr):
		return inputTooLargeOutput(
			fmt.Sprintf("Tool input exceeds the maximum allowed %s JSON elements.", groupThousands(limitErr.Limit)),
			map[string]any{"limit": limitErr.Limit}), true
	default:
		return MapToolError(name, &InputError{Fields: []string{"root"}, Reasons: []string{"malformed JSON"}}, r.logger), true
	}
}

// inputTooLargeOutput builds the spec 4.1 envelope, whose Text places the code
// before the final period: "... 20,000 JSON elements (code: input_too_large).".
func inputTooLargeOutput(message string, extra map[string]any) ToolOutput {
	out := ErrorOutput("input_too_large", message, extra)
	out.Text = strings.TrimSuffix(message, ".") + " (code: input_too_large)."
	return out
}

// injectProjectID replaces any caller-supplied projectId / project_id key, in
// any letter case, with a single "projectId": pid.
func injectProjectID(args json.RawMessage, pid string) (json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(args)) > 0 {
		if !isJSONObject(args) {
			return nil, &InputError{Fields: []string{"root"}, Reasons: []string{"must be a JSON object"}}
		}
		if err := json.Unmarshal(args, &obj); err != nil {
			return nil, &InputError{Fields: []string{"root"}, Reasons: []string{"malformed JSON"}}
		}
	}
	// encoding/json matches struct fields case-insensitively and the last
	// duplicate wins, so every case variant of either alias must go.
	for key := range obj {
		if strings.EqualFold(key, "projectId") || strings.EqualFold(key, "project_id") {
			delete(obj, key)
		}
	}
	encoded, err := json.Marshal(pid)
	if err != nil {
		return nil, err
	}
	obj["projectId"] = encoded
	return json.Marshal(obj)
}

// isJSONObject reports whether the first non-space byte of raw opens an object.
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// groupThousands renders n with comma thousands separators (20000 -> "20,000").
func groupThousands(n int) string {
	if n < 0 {
		return "-" + groupThousands(-n)
	}
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
