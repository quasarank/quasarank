package mcptransport

import (
	"context"
	"errors"
	"log/slog"
	"reflect"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server identity and caller attribution constants (spec 4.2 and 2.2).
const (
	ServerName         = "Quasarank MCP"
	ServerTitle        = "Quasarank"
	ServerInstructions = "Quasarank local workbench MCP server. Start with list_projects because most tools require projectId. Paid external research tools enforce local USD budget caps set by QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT and QUASARANK_BUDGET_DAILY_USD_LIMIT; confirm with the user before large keyword, SERP, rank-tracking, or AI visibility batches. Read get_project_context before starting SEO work and check its research log to avoid repeating paid queries. Deliver finished analysis as a saved HTML report: check list_reports first to avoid duplicates, follow a template from list_report_templates when asked, then call save_report."

	SourceStdio        = "mcp_stdio"
	SourceHTTP         = "mcp_http"
	SourceSAM          = "sam"
	DefaultClientLabel = "MCP Client"
)

// ServerOptions configures NewServer.
type ServerOptions struct {
	Version      string       // Build version reported in serverInfo
	Source       string       // CallerInfo.Source for every call (SourceStdio or SourceHTTP)
	BaseURL      string       // CallerInfo.BaseURL, e.g. "http://127.0.0.1:7810"
	SupportsApps bool         // Lists widget tools and marks every caller as MCP Apps capable
	Logger       *slog.Logger // SDK diagnostics; nil discards them
}

// NewServer builds an official go-sdk server that serves every tool of
// registry with its memoized raw JSON Schemas and routes calls through
// registry.Invoke with per-call CallerInfo.
//
// The server registers the full MCP Apps catalog (widget tools, resultId on
// widget source output schemas) and the research widget resource, then
// negotiates per client through appsNegotiationMiddleware: a client without
// MCP Apps support sees only the standard tools, no resultId, no resources,
// and no resources capability.
func NewServer(registry ToolRegistry, opts ServerOptions) *mcp.Server {
	srv := mcp.NewServer(
		&mcp.Implementation{Name: ServerName, Title: ServerTitle, Version: opts.Version},
		&mcp.ServerOptions{
			Instructions: ServerInstructions,
			Logger:       opts.Logger,
			// A non-nil Capabilities disables the inferred tools.listChanged
			// and the default logging capability. Resources is the MCP Apps
			// shape; the middleware removes it for clients without Apps.
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{ListChanged: false},
				Resources: &mcp.ResourceCapabilities{ListChanged: false, Subscribe: false},
			},
		},
	)
	handler := newToolHandler(registry, opts)
	for _, def := range registry.List(ListOptions{IncludeWidgets: true}) {
		srv.AddTool(sdkTool(def), handler)
	}
	registerWidgetResource(srv)
	srv.AddReceivingMiddleware(appsNegotiationMiddleware(registry, opts))
	return srv
}

// MCP methods the apps negotiation middleware adapts.
const (
	methodInitialize            = "initialize"
	methodDiscover              = "server/discover"
	methodListTools             = "tools/list"
	methodCallTool              = "tools/call"
	methodListResources         = "resources/list"
	methodListResourceTemplates = "resources/templates/list"
	methodReadResource          = "resources/read"
)

// appsNegotiationMiddleware adapts every request to the caller's MCP Apps
// support, decided per request by appsCapable from the server option, the
// initialize or session capabilities, and the per-request _meta. For a caller
// without Apps support it removes the resources capability, lists only the
// standard tools with their non-Apps output schemas, rejects widget tool calls
// as unknown tools, lists no resources, and answers resources/read with
// resource-not-found. It never mutates the registry, the SDK's results, or the
// tools they share: every change is made on a copy.
func appsNegotiationMiddleware(registry ToolRegistry, opts ServerOptions) mcp.Middleware {
	widgets := map[string]bool{}
	for _, def := range registry.List(ListOptions{IncludeWidgets: true}) {
		if def.IsWidget {
			widgets[def.Name] = true
		}
	}
	// plainTools holds the non-Apps form of every widget source tool.
	plainTools := map[string]*mcp.Tool{}
	for _, def := range registry.List(ListOptions{}) {
		if def.WidgetSource {
			plainTools[def.Name] = sdkTool(def)
		}
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case methodInitialize, methodDiscover, methodListTools, methodCallTool,
				methodListResources, methodListResourceTemplates, methodReadResource:
			default:
				return next(ctx, method, req)
			}
			if requestAppsCapable(opts, req) {
				res, err := next(ctx, method, req)
				if err != nil {
					return res, err
				}
				return withResourcesCapability(res, true), nil
			}
			switch method {
			case methodCallTool:
				if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && p != nil && widgets[p.Name] {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown tool"}
				}
			case methodReadResource:
				uri := ""
				if p, ok := req.GetParams().(*mcp.ReadResourceParams); ok && p != nil {
					uri = p.URI
				}
				return nil, mcp.ResourceNotFoundError(uri)
			}
			res, err := next(ctx, method, req)
			if err != nil {
				return res, err
			}
			return plainResult(res, widgets, plainTools), nil
		}
	}
}

// requestAppsCapable resolves the capabilities and _meta of req and applies
// appsCapable. initialize carries the capabilities in its params; every other
// request reads the per-request or session capabilities through the SDK, also
// when it was sent without params (as the Streamable HTTP client sends
// tools/list).
func requestAppsCapable(opts ServerOptions, req mcp.Request) bool {
	params := req.GetParams()
	var (
		caps *mcp.ClientCapabilities
		meta map[string]any
	)
	if !isNilParams(params) {
		meta = params.GetMeta()
	}
	if init, ok := params.(*mcp.InitializeParams); ok && init != nil {
		caps = init.Capabilities
	} else if cr, ok := req.(interface {
		ClientCapabilities() *mcp.ClientCapabilities
	}); ok {
		caps = cr.ClientCapabilities()
	}
	return appsCapable(opts, caps, meta)
}

// isNilParams reports whether p is absent or a typed nil pointer, which the
// SDK passes for requests sent without params.
func isNilParams(p mcp.Params) bool {
	if p == nil {
		return true
	}
	v := reflect.ValueOf(p)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// withResourcesCapability returns res with the resources capability set to
// the MCP Apps shape (apps) or removed, on a copy, for initialize and
// server/discover results. Other results pass through unchanged.
func withResourcesCapability(res mcp.Result, apps bool) mcp.Result {
	resources := func(caps *mcp.ServerCapabilities) *mcp.ServerCapabilities {
		if caps == nil {
			return nil
		}
		c := *caps
		c.Resources = nil
		if apps {
			c.Resources = &mcp.ResourceCapabilities{ListChanged: false, Subscribe: false}
		}
		return &c
	}
	switch r := res.(type) {
	case *mcp.InitializeResult:
		if r == nil {
			return res
		}
		c := *r
		c.Capabilities = resources(r.Capabilities)
		return &c
	case *mcp.DiscoverResult:
		if r == nil {
			return res
		}
		c := *r
		c.Capabilities = resources(r.Capabilities)
		return &c
	}
	return res
}

// plainResult returns the non-Apps form of res on a copy: no resources
// capability, no widget tools, non-Apps widget source schemas, and empty
// resource listings.
func plainResult(res mcp.Result, widgets map[string]bool, plainTools map[string]*mcp.Tool) mcp.Result {
	switch r := res.(type) {
	case *mcp.ListToolsResult:
		if r == nil {
			return res
		}
		c := *r
		c.Tools = make([]*mcp.Tool, 0, len(r.Tools))
		for _, tool := range r.Tools {
			if tool == nil || widgets[tool.Name] {
				continue
			}
			if plain, ok := plainTools[tool.Name]; ok {
				tool = plain
			}
			c.Tools = append(c.Tools, tool)
		}
		return &c
	case *mcp.ListResourcesResult:
		if r == nil {
			return res
		}
		c := *r
		c.Resources = []*mcp.Resource{}
		return &c
	case *mcp.ListResourceTemplatesResult:
		if r == nil {
			return res
		}
		c := *r
		c.ResourceTemplates = []*mcp.ResourceTemplate{}
		return &c
	}
	return withResourcesCapability(res, false)
}

// sdkTool converts one registry definition to its SDK form, passing the
// schema bytes through unchanged.
func sdkTool(def ToolDefinition) *mcp.Tool {
	tool := &mcp.Tool{
		Name:        def.Name,
		Title:       def.Title,
		Description: def.Description,
		InputSchema: def.InputSchema,
	}
	if len(def.OutputSchema) > 0 {
		tool.OutputSchema = def.OutputSchema
	}
	if a := def.Annotations; a != nil {
		destructive, openWorld := a.DestructiveHint, a.OpenWorldHint
		tool.Annotations = &mcp.ToolAnnotations{
			ReadOnlyHint:    a.ReadOnlyHint,
			DestructiveHint: &destructive,
			IdempotentHint:  a.IdempotentHint,
			OpenWorldHint:   &openWorld,
		}
	}
	if def.Meta != nil {
		tool.Meta = mcp.Meta(def.Meta)
	}
	return tool
}

// newToolHandler returns the raw SDK handler shared by every tool. The SDK
// performs no argument validation for raw handlers; the registry does.
func newToolHandler(registry ToolRegistry, opts ServerOptions) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req == nil || req.Params == nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing params"}
		}
		caller := callerInfoFor(req, opts)
		out, err := registry.Invoke(WithCaller(ctx, caller), req.Params.Name, req.Params.Arguments)
		if errors.Is(err, ErrUnknownTool) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown tool"}
		}
		if err != nil {
			return nil, err
		}
		res := &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: out.Text}},
			StructuredContent: out.StructuredContent,
			IsError:           out.IsError,
		}
		if out.Meta != nil {
			res.Meta = mcp.Meta(out.Meta)
		}
		return res, nil
	}
}

// callerInfoFor derives the per-call attribution from the server options,
// the client's self-reported identity, and its MCP Apps capability.
func callerInfoFor(req *mcp.CallToolRequest, opts ServerOptions) CallerInfo {
	userAgent := ""
	if req.Extra != nil && req.Extra.Header != nil {
		userAgent = req.Extra.Header.Get("User-Agent")
	}
	return CallerInfo{
		Source:       opts.Source,
		ClientLabel:  ResolveClientLabel(req.ClientInfo(), userAgent),
		BaseURL:      opts.BaseURL,
		SupportsApps: appsCapable(opts, req.ClientCapabilities(), req.Params.Meta),
	}
}

// appsCapable is the single MCP Apps capability decision: the server option,
// the session or request client capabilities, or the per-request _meta.
func appsCapable(opts ServerOptions, caps *mcp.ClientCapabilities, meta map[string]any) bool {
	return opts.SupportsApps || SupportsAppsFromCapabilities(caps) || SupportsAppsFromMeta(meta)
}
