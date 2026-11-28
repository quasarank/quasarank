package mcptransport

import (
	"context"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server identity and caller attribution constants (spec 4.2 and 2.2).
const (
	ServerName         = "Quasarank MCP"
	ServerTitle        = "Quasarank"
	ServerInstructions = "Quasarank local workbench MCP server. Start with list_projects because most tools require projectId. Paid external research tools enforce local USD budget caps configured in ~/.lab/config.yaml; confirm with the user before large keyword, SERP, rank-tracking, or AI visibility batches. Read get_project_context before starting SEO work and check its research log to avoid repeating paid queries."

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
func NewServer(registry ToolRegistry, opts ServerOptions) *mcp.Server {
	srv := mcp.NewServer(
		&mcp.Implementation{Name: ServerName, Title: ServerTitle, Version: opts.Version},
		&mcp.ServerOptions{
			Instructions: ServerInstructions,
			Logger:       opts.Logger,
			// A non-nil Capabilities disables the inferred tools.listChanged
			// and the default logging capability.
			Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: false}},
		},
	)
	handler := newToolHandler(registry, opts)
	for _, def := range registry.List(ListOptions{IncludeWidgets: opts.SupportsApps}) {
		srv.AddTool(sdkTool(def), handler)
	}
	return srv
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
		Source:      opts.Source,
		ClientLabel: ResolveClientLabel(req.ClientInfo(), userAgent),
		BaseURL:     opts.BaseURL,
		SupportsApps: opts.SupportsApps ||
			SupportsAppsFromCapabilities(req.ClientCapabilities()) ||
			SupportsAppsFromMeta(req.Params.Meta),
	}
}
