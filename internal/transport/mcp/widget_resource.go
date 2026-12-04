package mcptransport

import (
	"context"
	"errors"
	"io/fs"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/ui"
)

// MCP Apps research widget resource contract (spec 5.3 A).
const (
	WidgetResourceName = "Quasarank research"
	WidgetDescription  = "Quasarank Search Console performance and Google search results. Inspect, filter, paginate, and send a selection back to the conversation."

	// widgetHTMLFile is the compiled single-file widget inside ui.WidgetFS().
	widgetHTMLFile = "index.html"
)

var errWidgetHTMLUnavailable = errors.New("mcptransport: research widget HTML is unavailable")

// WidgetResourceMeta returns a fresh copy of the resource _meta:
// {"ui":{"prefersBorder":true,"csp":{"connectDomains":[],"resourceDomains":[]}},
// "openai/widgetDescription":WidgetDescription}. The widget is fully offline,
// so it declares no connect or resource domains.
func WidgetResourceMeta() map[string]any {
	return map[string]any{
		"ui": map[string]any{
			"prefersBorder": true,
			"csp": map[string]any{
				"connectDomains":  []any{},
				"resourceDomains": []any{},
			},
		},
		"openai/widgetDescription": WidgetDescription,
	}
}

// WidgetToolMeta returns a fresh copy of the tool _meta that points a show_*
// tool at the research widget: {"ui":{"resourceUri":MCPWidgetURI}}.
func WidgetToolMeta() map[string]any {
	return map[string]any{"ui": map[string]any{"resourceUri": MCPWidgetURI}}
}

// widgetHTML caches the embedded widget bytes, read once per process.
var widgetHTML struct {
	once sync.Once
	text string
	err  error
}

func loadWidgetHTML() (string, error) {
	widgetHTML.once.Do(func() {
		raw, err := fs.ReadFile(ui.WidgetFS(), widgetHTMLFile)
		if err != nil {
			widgetHTML.err = errWidgetHTMLUnavailable
			return
		}
		widgetHTML.text = string(raw)
	})
	return widgetHTML.text, widgetHTML.err
}

// registerWidgetResource adds the research widget resource to srv. The apps
// negotiation middleware hides it from clients without MCP Apps support.
func registerWidgetResource(srv *mcp.Server) {
	srv.AddResource(&mcp.Resource{
		URI:      MCPWidgetURI,
		Name:     WidgetResourceName,
		MIMEType: MCPAppsResourceMIMEType,
		Meta:     mcp.Meta(WidgetResourceMeta()),
	}, readWidgetResource)
}

// readWidgetResource serves the embedded widget HTML for MCPWidgetURI.
func readWidgetResource(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	if req == nil || req.Params == nil || req.Params.URI != MCPWidgetURI {
		uri := ""
		if req != nil && req.Params != nil {
			uri = req.Params.URI
		}
		return nil, mcp.ResourceNotFoundError(uri)
	}
	html, err := loadWidgetHTML()
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI:      MCPWidgetURI,
		MIMEType: MCPAppsResourceMIMEType,
		Text:     html,
		Meta:     mcp.Meta(WidgetResourceMeta()),
	}}}, nil
}
