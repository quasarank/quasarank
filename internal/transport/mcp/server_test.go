package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/ui"
)

func boolPtr(b bool) *bool { return &b }

// connectInMemory starts srv on an in-memory transport pair and returns the
// connected client session. Both ends are closed on test cleanup.
func connectInMemory(t *testing.T, srv *mcp.Server, client *mcp.Client) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server Connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	if client == nil {
		client = mcp.NewClient(&mcp.Implementation{Name: "quasarank-test-client", Version: "0.0.1"}, nil)
	}
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func reMarshal(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	out, err := json.Marshal(generic)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	return string(out)
}

func TestServer_InMemoryInitializeListAndCall(t *testing.T) {
	okDef := fakeDef("get_ok", "projects")
	okDef.InputSchema = ObjectSchema(map[string]any{
		"projectId": ProjectIDProperty(),
		"limit":     map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
	}, "projectId")
	okDef.OutputSchema = OpenObjectSchema(map[string]any{
		"ok":    map[string]any{"type": "boolean"},
		"count": map[string]any{"type": "integer"},
	})
	okDef.Annotations = &ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: false}
	okDef.Meta = map[string]any{"category": "test"}
	okDef.Handler = func(_ context.Context, args json.RawMessage) (ToolOutput, error) {
		return ToolOutput{
			Text:              "ok text " + string(args),
			StructuredContent: map[string]any{"ok": true, "count": 2},
			Meta:              map[string]any{"projectId": "p-1"},
		}, nil
	}
	missingDef := fakeDef("get_missing", "site_audit")
	missingDef.Annotations = &ToolAnnotations{ReadOnlyHint: false, DestructiveHint: true, OpenWorldHint: true}
	missingDef.Handler = func(context.Context, json.RawMessage) (ToolOutput, error) {
		return ToolOutput{}, fmt.Errorf("%w: audit not found", domain.ErrNotFound)
	}
	reg := mustRegistry(t, nil, okDef, missingDef)

	srv := NewServer(reg, ServerOptions{Version: "9.8.7", Source: SourceStdio, Logger: discardLogger()})
	cs := connectInMemory(t, srv, nil)
	ctx := context.Background()

	init := cs.InitializeResult()
	if init == nil || init.ServerInfo == nil {
		t.Fatalf("InitializeResult = %+v, want server info", init)
	}
	if init.ServerInfo.Name != "Quasarank MCP" {
		t.Errorf("ServerInfo.Name = %q, want %q", init.ServerInfo.Name, "Quasarank MCP")
	}
	if init.ServerInfo.Title != "Quasarank" {
		t.Errorf("ServerInfo.Title = %q, want %q", init.ServerInfo.Title, "Quasarank")
	}
	if init.ServerInfo.Version != "9.8.7" {
		t.Errorf("ServerInfo.Version = %q, want 9.8.7", init.ServerInfo.Version)
	}
	if init.Instructions != ServerInstructions {
		t.Errorf("Instructions = %q, want ServerInstructions", init.Instructions)
	}
	caps := init.Capabilities
	if caps == nil || caps.Tools == nil {
		t.Fatalf("Capabilities = %+v, want tools capability", caps)
	}
	if caps.Tools.ListChanged {
		t.Errorf("Capabilities.Tools.ListChanged = true, want false")
	}
	if caps.Logging != nil {
		t.Errorf("Capabilities.Logging = %+v, want nil", caps.Logging)
	}
	if caps.Resources != nil || caps.Prompts != nil {
		t.Errorf("Capabilities resources/prompts = %+v / %+v, want nil", caps.Resources, caps.Prompts)
	}

	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listed.Tools) != 2 {
		t.Fatalf("ListTools returned %d tools, want 2", len(listed.Tools))
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, def := range reg.List(ListOptions{}) {
		got, ok := byName[def.Name]
		if !ok {
			t.Fatalf("tool %q not listed", def.Name)
		}
		if got.Title != def.Title || got.Description != def.Description {
			t.Errorf("%s title/description = %q/%q, want %q/%q", def.Name, got.Title, got.Description, def.Title, def.Description)
		}
		if g, w := reMarshal(t, got.InputSchema), reMarshal(t, def.InputSchema); g != w {
			t.Errorf("%s InputSchema = %s, want %s", def.Name, g, w)
		}
		if g, w := reMarshal(t, got.OutputSchema), reMarshal(t, def.OutputSchema); g != w {
			t.Errorf("%s OutputSchema = %s, want %s", def.Name, g, w)
		}
		wantAnn := &mcp.ToolAnnotations{
			ReadOnlyHint:    def.Annotations.ReadOnlyHint,
			DestructiveHint: boolPtr(def.Annotations.DestructiveHint),
			IdempotentHint:  def.Annotations.IdempotentHint,
			OpenWorldHint:   boolPtr(def.Annotations.OpenWorldHint),
		}
		if !reflect.DeepEqual(got.Annotations, wantAnn) {
			t.Errorf("%s Annotations = %s, want %s", def.Name, reMarshal(t, got.Annotations), reMarshal(t, wantAnn))
		}
	}
	if got := byName["get_ok"].Meta; !reflect.DeepEqual(map[string]any(got), map[string]any{"category": "test"}) {
		t.Errorf("get_ok Meta = %v, want category=test", got)
	}
	if got := byName["get_missing"].Meta; got != nil {
		t.Errorf("get_missing Meta = %v, want nil", got)
	}

	okRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_ok",
		Arguments: map[string]any{"projectId": "6f1c2a4e-0d1b-4c39-9f4e-7e1f5b2a9c10", "limit": 5},
	})
	if err != nil {
		t.Fatalf("CallTool get_ok: %v", err)
	}
	if okRes.IsError {
		t.Fatalf("get_ok IsError = true")
	}
	if len(okRes.Content) != 1 {
		t.Fatalf("get_ok Content = %d items, want 1", len(okRes.Content))
	}
	text, ok := okRes.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("get_ok Content[0] = %T, want *mcp.TextContent", okRes.Content[0])
	}
	if want := `ok text {"limit":5,"projectId":"6f1c2a4e-0d1b-4c39-9f4e-7e1f5b2a9c10"}`; text.Text != want {
		t.Errorf("get_ok text = %q, want %q", text.Text, want)
	}
	if g := reMarshal(t, okRes.StructuredContent); g != `{"count":2,"ok":true}` {
		t.Errorf("get_ok StructuredContent = %s", g)
	}
	if okRes.Meta["projectId"] != "p-1" {
		t.Errorf("get_ok Meta = %v, want projectId p-1", okRes.Meta)
	}

	missRes, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_missing", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool get_missing: %v", err)
	}
	if !missRes.IsError {
		t.Fatalf("get_missing IsError = false, want true")
	}
	var missStructured map[string]any
	if err := json.Unmarshal([]byte(reMarshal(t, missRes.StructuredContent)), &missStructured); err != nil {
		t.Fatalf("decode get_missing structured content: %v", err)
	}
	if missStructured["code"] != "not_found" {
		t.Errorf("get_missing code = %v, want not_found", missStructured["code"])
	}

	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "nope", Arguments: map[string]any{}})
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		t.Fatalf("CallTool nope error = %v (%T), want *jsonrpc.Error", err, err)
	}
	if rpcErr.Code != -32602 {
		t.Errorf("CallTool nope code = %d, want -32602", rpcErr.Code)
	}
}

// staleRegistry lists one tool but no longer knows it on Invoke, which is how
// the handler sees a registry/server race.
type staleRegistry struct {
	def    ToolDefinition
	err    error
	called int
}

func (s *staleRegistry) List(ListOptions) []ToolDefinition { return []ToolDefinition{s.def} }

func (s *staleRegistry) Invoke(context.Context, string, json.RawMessage) (ToolOutput, error) {
	s.called++
	return ToolOutput{}, s.err
}

func TestServer_HandlerMapsInvokeErrorsToProtocolErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int64
		wantMsg  string
	}{
		{name: "unknown tool", err: ErrUnknownTool, wantCode: jsonrpc.CodeInvalidParams, wantMsg: "unknown tool"},
		{name: "wrapped unknown tool", err: fmt.Errorf("lookup: %w", ErrUnknownTool), wantCode: jsonrpc.CodeInvalidParams, wantMsg: "unknown tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := &staleRegistry{def: fakeDef("get_stale", "projects"), err: tc.err}
			cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceStdio, Logger: discardLogger()}), nil)
			_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_stale", Arguments: map[string]any{}})
			var rpcErr *jsonrpc.Error
			if !errors.As(err, &rpcErr) {
				t.Fatalf("CallTool error = %v (%T), want *jsonrpc.Error", err, err)
			}
			if rpcErr.Code != tc.wantCode || rpcErr.Message != tc.wantMsg {
				t.Errorf("rpc error = %d %q, want %d %q", rpcErr.Code, rpcErr.Message, tc.wantCode, tc.wantMsg)
			}
			if reg.called != 1 {
				t.Errorf("Invoke called %d times, want 1", reg.called)
			}
		})
	}

	t.Run("other invoke errors are protocol errors", func(t *testing.T) {
		reg := &staleRegistry{def: fakeDef("get_stale", "projects"), err: errors.New("registry exploded")}
		cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceStdio, Logger: discardLogger()}), nil)
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_stale", Arguments: map[string]any{}})
		if err == nil {
			t.Fatalf("CallTool err = nil (result %+v), want protocol error", res)
		}
	})
}

// callerSpy records the CallerInfo of every invocation.
type callerSpy struct {
	mu      sync.Mutex
	callers []CallerInfo
}

func (s *callerSpy) def(name string) ToolDefinition {
	d := fakeDef(name, "projects")
	d.Handler = func(ctx context.Context, _ json.RawMessage) (ToolOutput, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.callers = append(s.callers, CallerFrom(ctx))
		return ToolOutput{Text: "ok", StructuredContent: map[string]any{"ok": true}}, nil
	}
	return d
}

func (s *callerSpy) last(t *testing.T) CallerInfo {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.callers) == 0 {
		t.Fatalf("handler was not called")
	}
	return s.callers[len(s.callers)-1]
}

func appsExtension(mime string) map[string]any {
	return map[string]any{"mimeTypes": []any{mime}}
}

func TestCapabilities_SupportsAppsDetectionAndClientLabels(t *testing.T) {
	if MCPAppsExtensionID != "io.modelcontextprotocol/ui" ||
		MCPAppsResourceMIMEType != "text/html;profile=mcp-app" ||
		MCPClientCapabilitiesMetaKey != "io.modelcontextprotocol/clientCapabilities" ||
		MCPWidgetURI != "ui://quasarank/research-v1.html" {
		t.Fatalf("MCP Apps constants drifted")
	}
	if mcp.MetaKeyClientCapabilities != MCPClientCapabilitiesMetaKey {
		t.Fatalf("SDK client capabilities meta key = %q", mcp.MetaKeyClientCapabilities)
	}
	if SourceStdio != "mcp_stdio" || SourceHTTP != "mcp_http" || SourceSAM != "sam" || DefaultClientLabel != "MCP Client" {
		t.Fatalf("source / label constants drifted")
	}

	t.Run("pure capability detection", func(t *testing.T) {
		yes := &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)}}
		typed := &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: map[string][]string{"mimeTypes": {"text/plain", MCPAppsResourceMIMEType}}}}
		wrongMIME := &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: appsExtension("text/html")}}
		wrongKey := &mcp.ClientCapabilities{Extensions: map[string]any{"io.modelcontextprotocol/other": appsExtension(MCPAppsResourceMIMEType)}}
		for _, tc := range []struct {
			name string
			caps *mcp.ClientCapabilities
			want bool
		}{
			{"nil", nil, false},
			{"no extensions", &mcp.ClientCapabilities{}, false},
			{"apps mime", yes, true},
			{"typed settings value", typed, true},
			{"wrong mime", wrongMIME, false},
			{"missing key", wrongKey, false},
			{"non-list mime types", &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: map[string]any{"mimeTypes": MCPAppsResourceMIMEType}}}, false},
		} {
			if got := SupportsAppsFromCapabilities(tc.caps); got != tc.want {
				t.Errorf("SupportsAppsFromCapabilities(%s) = %v, want %v", tc.name, got, tc.want)
			}
		}

		uiExtMeta := map[string]any{
			MCPClientCapabilitiesMetaKey: map[string]any{
				"extensions": map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)},
			},
		}
		for _, tc := range []struct {
			name string
			meta map[string]any
			want bool
		}{
			{"nil", nil, false},
			{"mcp apps extension shape", uiExtMeta, true},
			{"typed capabilities value", map[string]any{MCPClientCapabilitiesMetaKey: yes}, true},
			{"wrong mime", map[string]any{MCPClientCapabilitiesMetaKey: map[string]any{
				"extensions": map[string]any{MCPAppsExtensionID: appsExtension("text/html;profile=other")}}}, false},
			{"missing meta key", map[string]any{"other": uiExtMeta[MCPClientCapabilitiesMetaKey]}, false},
			{"missing extension key", map[string]any{MCPClientCapabilitiesMetaKey: map[string]any{"extensions": map[string]any{}}}, false},
			{"garbage value", map[string]any{MCPClientCapabilitiesMetaKey: "yes"}, false},
		} {
			if got := SupportsAppsFromMeta(tc.meta); got != tc.want {
				t.Errorf("SupportsAppsFromMeta(%s) = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("initialize capabilities enable apps for the session", func(t *testing.T) {
		spy := &callerSpy{}
		reg := mustRegistry(t, nil, spy.def("get_ok"))
		client := mcp.NewClient(&mcp.Implementation{Name: "cursor-vscode", Version: "1.0"}, &mcp.ClientOptions{
			Capabilities: &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)}},
		})
		cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceHTTP, BaseURL: "http://127.0.0.1:7810", Logger: discardLogger()}), client)
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_ok", Arguments: map[string]any{}}); err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		got := spy.last(t)
		want := CallerInfo{Source: SourceHTTP, ClientLabel: "Cursor", BaseURL: "http://127.0.0.1:7810", SupportsApps: true}
		if got != want {
			t.Errorf("caller = %+v, want %+v", got, want)
		}
	})

	t.Run("per-request meta enables apps without a protocol version", func(t *testing.T) {
		spy := &callerSpy{}
		reg := mustRegistry(t, nil, spy.def("get_ok"))
		cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceStdio, Logger: discardLogger()}), nil)
		ctx := context.Background()
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_ok", Arguments: map[string]any{}}); err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if got := spy.last(t); got.SupportsApps || got.Source != SourceStdio || got.ClientLabel != "quasarank-test-client" || got.BaseURL != "" {
			t.Errorf("plain caller = %+v, want stdio, no apps, label from client name", got)
		}
		meta := mcp.Meta{MCPClientCapabilitiesMetaKey: map[string]any{
			"extensions": map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)},
		}}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Meta: meta, Name: "get_ok", Arguments: map[string]any{}}); err != nil {
			t.Fatalf("CallTool with meta: %v", err)
		}
		if got := spy.last(t); !got.SupportsApps {
			t.Errorf("caller with apps meta = %+v, want SupportsApps", got)
		}
		wrong := mcp.Meta{MCPClientCapabilitiesMetaKey: map[string]any{
			"extensions": map[string]any{MCPAppsExtensionID: appsExtension("text/html")},
		}}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Meta: wrong, Name: "get_ok", Arguments: map[string]any{}}); err != nil {
			t.Fatalf("CallTool with wrong meta: %v", err)
		}
		if got := spy.last(t); got.SupportsApps {
			t.Errorf("caller with wrong mime meta = %+v, want no apps", got)
		}
	})

	t.Run("server option forces apps", func(t *testing.T) {
		spy := &callerSpy{}
		reg := mustRegistry(t, nil, spy.def("get_ok"))
		cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceStdio, SupportsApps: true, Logger: discardLogger()}), nil)
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_ok", Arguments: map[string]any{}}); err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if got := spy.last(t); !got.SupportsApps {
			t.Errorf("caller = %+v, want SupportsApps from server options", got)
		}
	})

	t.Run("client labels", func(t *testing.T) {
		long := ""
		for range 20 {
			long += "abcd "
		}
		for _, tc := range []struct {
			name string
			info *mcp.Implementation
			ua   string
			want string
		}{
			{"claude code ua", nil, "claude-code/2.1", "Claude Code"},
			{"claude code ua case", &mcp.Implementation{Name: "other"}, "Claude-Code/2.1.259 (sdk-cli)", "Claude Code"},
			{"codex ua", nil, "codex-mcp-client/0.9", "Codex"},
			{"cursor ua", nil, "Cursor/1.0", "Cursor"},
			{"cursor ua substring", nil, "Mozilla/5.0 cursor-agent", "Cursor"},
			{"ua beats client info", &mcp.Implementation{Name: "claude-code"}, "codex-mcp-client/0.9", "Codex"},
			{"unknown ua falls through", &mcp.Implementation{Name: "cursor-vscode"}, "curl/8.4.0", "Cursor"},
			{"info cursor", &mcp.Implementation{Name: "cursor-vscode"}, "", "Cursor"},
			{"info claude-code", &mcp.Implementation{Name: "claude-code"}, "", "Claude Code"},
			{"info claude code spaced", &mcp.Implementation{Name: "Claude Code Desktop"}, "", "Claude Code"},
			{"info codex", &mcp.Implementation{Name: "codex_cli"}, "", "Codex"},
			{"title sanitized", &mcp.Implementation{Title: "My <Tool>!"}, "", "My Tool"},
			{"title beats name", &mcp.Implementation{Name: "raw-name", Title: "VS  Code\tInsiders"}, "", "VS CodeInsiders"},
			{"name fallback", &mcp.Implementation{Name: "zed.editor+mcp"}, "", "zed.editor+mcp"},
			{"title sanitized empty falls to name", &mcp.Implementation{Name: "fallback", Title: "<<>>"}, "", "fallback"},
			{"capped at 60", &mcp.Implementation{Title: long}, "", "abcd abcd abcd abcd abcd abcd abcd abcd abcd abcd abcd abcd"},
			{"empty", nil, "", "MCP Client"},
			{"empty info", &mcp.Implementation{}, "   ", "MCP Client"},
			{"only junk", &mcp.Implementation{Name: "<>!@#"}, "", "MCP Client"},
		} {
			if got := ResolveClientLabel(tc.info, tc.ua); got != tc.want {
				t.Errorf("ResolveClientLabel(%s) = %q, want %q", tc.name, got, tc.want)
			}
		}
	})
}

func TestServer_HandlerReadsUserAgentAndToleratesNilExtra(t *testing.T) {
	spy := &callerSpy{}
	reg := mustRegistry(t, nil, spy.def("get_ok"))
	handler := newToolHandler(reg, ServerOptions{Source: SourceHTTP, BaseURL: "http://127.0.0.1:7810"})

	withUA := &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Name: "get_ok", Arguments: json.RawMessage(`{}`)},
		Extra:  &mcp.RequestExtra{Header: http.Header{"User-Agent": []string{"claude-code/2.1.259 (sdk-cli)"}}},
	}
	res, err := handler(context.Background(), withUA)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("handler = %+v, %v; want success", res, err)
	}
	if got := spy.last(t); got.ClientLabel != "Claude Code" || got.Source != SourceHTTP || got.BaseURL != "http://127.0.0.1:7810" {
		t.Errorf("caller = %+v, want Claude Code over mcp_http", got)
	}

	noExtra := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "get_ok"}}
	if _, err := handler(context.Background(), noExtra); err != nil {
		t.Fatalf("handler without Extra: %v", err)
	}
	if got := spy.last(t); got.ClientLabel != DefaultClientLabel || got.SupportsApps {
		t.Errorf("caller without Extra = %+v, want default label and no apps", got)
	}
}

func TestServer_HandlerPanicReturnsIsErrorAndServerKeepsServing(t *testing.T) {
	reg := mustRegistry(t, nil, panickingDef("explode_tool"), fakeDef("get_ok", "projects"))
	srv := NewServer(reg, ServerOptions{Version: "1.0.0", Source: SourceStdio, Logger: discardLogger()})
	cs := connectInMemory(t, srv, nil)
	ctx := context.Background()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "explode_tool", Arguments: map[string]any{"note": panicCanary}})
	if err != nil {
		t.Fatalf("CallTool explode_tool: %v", err)
	}
	if !res.IsError {
		t.Fatalf("explode_tool IsError = false, want true")
	}
	var sc map[string]any
	if err := json.Unmarshal([]byte(reMarshal(t, res.StructuredContent)), &sc); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
	if sc["code"] != "internal_error" {
		t.Fatalf("code = %v, want internal_error", sc["code"])
	}

	okRes, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_ok", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool get_ok after panic: %v", err)
	}
	if okRes.IsError {
		t.Fatalf("get_ok after panic IsError = true")
	}
}

// appsMetaValue is the per-request _meta that advertises MCP Apps support.
func appsMetaValue() mcp.Meta {
	return mcp.Meta{MCPClientCapabilitiesMetaKey: map[string]any{
		"extensions": map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)},
	}}
}

// appsClient returns a client whose initialize advertises the MCP Apps extension.
func appsClient(name string) *mcp.Client {
	return mcp.NewClient(&mcp.Implementation{Name: name, Version: "1"}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)}},
	})
}

var widgetSourceNames = []string{"get_serp_results", "get_search_console_performance"}

func listedByName(listed *mcp.ListToolsResult) map[string]*mcp.Tool {
	out := make(map[string]*mcp.Tool, len(listed.Tools))
	for _, tool := range listed.Tools {
		out[tool.Name] = tool
	}
	return out
}

// assertPlainListing checks the 75-tool non-Apps catalog: no show_* tool and
// no resultId on either widget source schema.
func assertPlainListing(t *testing.T, label string, listed *mcp.ListToolsResult) {
	t.Helper()
	if len(listed.Tools) != 75 {
		t.Fatalf("%s: tools/list returned %d tools, want 75", label, len(listed.Tools))
	}
	byName := listedByName(listed)
	for _, name := range widgetToolNames {
		if _, ok := byName[name]; ok {
			t.Errorf("%s: plain listing exposes %s", label, name)
		}
	}
	for _, name := range widgetSourceNames {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("%s: %s not listed", label, name)
		}
		if strings.Contains(reMarshal(t, tool.OutputSchema), "resultId") {
			t.Errorf("%s: plain %s output schema has resultId: %s", label, name, reMarshal(t, tool.OutputSchema))
		}
	}
}

// assertAppsListing checks the 77-tool MCP Apps catalog.
func assertAppsListing(t *testing.T, label string, listed *mcp.ListToolsResult) {
	t.Helper()
	if len(listed.Tools) != 77 {
		t.Fatalf("%s: tools/list returned %d tools, want 77", label, len(listed.Tools))
	}
	byName := listedByName(listed)
	for _, name := range widgetToolNames {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("%s: apps listing lacks %s", label, name)
		}
		if g, w := reMarshal(t, tool.Meta), reMarshal(t, WidgetToolMeta()); g != w {
			t.Errorf("%s: %s Meta = %s, want %s", label, name, g, w)
		}
	}
	for _, name := range widgetSourceNames {
		props, _ := schemaObject(t, json.RawMessage(reMarshal(t, byName[name].OutputSchema)))["properties"].(map[string]any)
		if !reflect.DeepEqual(props["resultId"], map[string]any{"type": "string"}) {
			t.Errorf("%s: apps %s output schema resultId = %v, want {type:string}", label, name, props["resultId"])
		}
	}
}

// defsFingerprint renders every client-visible field of defs as JSON.
func defsFingerprint(t *testing.T, defs []ToolDefinition) string {
	t.Helper()
	tools := make([]*mcp.Tool, 0, len(defs))
	for _, def := range defs {
		tools = append(tools, sdkTool(def))
	}
	return reMarshal(t, tools)
}

func assertUnknownTool(t *testing.T, label string, err error) {
	t.Helper()
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != jsonrpc.CodeInvalidParams || rpcErr.Message != "unknown tool" {
		t.Fatalf("%s: error = %v (%T), want -32602 unknown tool", label, err, err)
	}
}

func TestServer_DynamicAppsNegotiation(t *testing.T) {
	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	wantHTML, err := fs.ReadFile(ui.WidgetFS(), "index.html")
	if err != nil {
		t.Fatalf("read widget html: %v", err)
	}
	registryBefore := defsFingerprint(t, reg.List(ListOptions{IncludeWidgets: true}))
	plainBefore := defsFingerprint(t, reg.List(ListOptions{}))
	ctx := context.Background()
	showArgs := map[string]any{"projectId": "6f1c2a4e-0d1b-4c39-9f4e-7e1f5b2a9c10", "resultId": "0b7e4f7a-3c55-4f0e-9d0e-7e8b7a6c5d4e"}

	assertAppsSession := func(t *testing.T, cs *mcp.ClientSession) {
		t.Helper()
		caps := cs.InitializeResult().Capabilities
		if caps == nil || !reflect.DeepEqual(caps.Resources, &mcp.ResourceCapabilities{ListChanged: false, Subscribe: false}) {
			t.Fatalf("Capabilities.Resources = %+v, want {ListChanged:false Subscribe:false}", caps)
		}
		if caps.Prompts != nil || caps.Tools == nil || caps.Tools.ListChanged {
			t.Errorf("Capabilities = %+v, want tools without listChanged and no prompts", caps)
		}
		listed, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		assertAppsListing(t, "apps", listed)
		resources, err := cs.ListResources(ctx, nil)
		if err != nil {
			t.Fatalf("ListResources: %v", err)
		}
		if len(resources.Resources) != 1 {
			t.Fatalf("resources/list = %d resources, want 1", len(resources.Resources))
		}
		res := resources.Resources[0]
		if res.URI != "ui://quasarank/research-v1.html" || res.Name != "Quasarank research" || res.MIMEType != "text/html;profile=mcp-app" {
			t.Errorf("resource = %+v", res)
		}
		const wantMeta = `{"openai/widgetDescription":"Quasarank Search Console performance and Google search results. Inspect, filter, paginate, and send a selection back to the conversation.","ui":{"csp":{"connectDomains":[],"resourceDomains":[]},"prefersBorder":true}}`
		if g := reMarshal(t, res.Meta); g != wantMeta {
			t.Errorf("resource _meta = %s\nwant %s", g, wantMeta)
		}
		if g := reMarshal(t, WidgetResourceMeta()); g != wantMeta {
			t.Errorf("WidgetResourceMeta() = %s\nwant %s", g, wantMeta)
		}
		read, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPWidgetURI})
		if err != nil {
			t.Fatalf("ReadResource: %v", err)
		}
		if len(read.Contents) != 1 || read.Contents[0].Text != string(wantHTML) ||
			read.Contents[0].MIMEType != MCPAppsResourceMIMEType || read.Contents[0].URI != MCPWidgetURI {
			t.Errorf("resources/read = %+v, want the embedded index.html", read.Contents)
		}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "show_serp_results", Arguments: showArgs}); err != nil {
			t.Errorf("CallTool show_serp_results: %v, want the tool to be reachable", err)
		}
	}

	t.Run("a plain client", func(t *testing.T) {
		cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceStdio, Logger: discardLogger()}), nil)
		caps := cs.InitializeResult().Capabilities
		if caps == nil || caps.Resources != nil || caps.Prompts != nil {
			t.Fatalf("Capabilities = %+v, want resources and prompts nil", caps)
		}
		listed, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		assertPlainListing(t, "plain", listed)
		resources, err := cs.ListResources(ctx, nil)
		if err != nil {
			t.Fatalf("ListResources: %v", err)
		}
		if len(resources.Resources) != 0 {
			t.Errorf("resources/list = %+v, want empty", resources.Resources)
		}
		_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: MCPWidgetURI})
		var rpcErr *jsonrpc.Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != mcp.CodeResourceNotFound {
			t.Errorf("ReadResource error = %v, want CodeResourceNotFound", err)
		}
		for _, name := range widgetToolNames {
			_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: showArgs})
			assertUnknownTool(t, name, err)
		}
	})

	t.Run("an initialize that carries the MCP Apps extension", func(t *testing.T) {
		assertAppsSession(t, connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceStdio, Logger: discardLogger()}), appsClient("apps-client")))
	})

	t.Run("per-request meta upgrades one request only", func(t *testing.T) {
		cs := connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceHTTP, Logger: discardLogger()}), nil)
		first, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		assertPlainListing(t, "before meta", first)
		withMeta, err := cs.ListTools(ctx, &mcp.ListToolsParams{Meta: appsMetaValue()})
		if err != nil {
			t.Fatalf("ListTools with meta: %v", err)
		}
		assertAppsListing(t, "with meta", withMeta)
		after, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("ListTools after meta: %v", err)
		}
		assertPlainListing(t, "after meta", after)
		// Copy-on-write: the Apps request left the plain listing byte-identical.
		if g, w := reMarshal(t, after), reMarshal(t, first); g != w {
			t.Errorf("plain listing changed after an Apps request:\n got %s\nwant %s", g, w)
		}
		again, err := cs.ListTools(ctx, &mcp.ListToolsParams{Meta: appsMetaValue()})
		if err != nil {
			t.Fatalf("ListTools with meta again: %v", err)
		}
		if g, w := reMarshal(t, again), reMarshal(t, withMeta); g != w {
			t.Errorf("apps listing changed after a plain request")
		}
		resources, err := cs.ListResources(ctx, &mcp.ListResourcesParams{Meta: appsMetaValue()})
		if err != nil || len(resources.Resources) != 1 {
			t.Fatalf("ListResources with meta = %+v, %v; want the widget resource", resources, err)
		}
		if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{Meta: appsMetaValue(), URI: MCPWidgetURI}); err != nil {
			t.Fatalf("ReadResource with meta: %v", err)
		}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Meta: appsMetaValue(), Name: "show_serp_results", Arguments: showArgs}); err != nil {
			t.Fatalf("CallTool show_serp_results with meta: %v", err)
		}
		_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "show_serp_results", Arguments: showArgs})
		assertUnknownTool(t, "show_serp_results without meta", err)
		if plain, err := cs.ListResources(ctx, nil); err != nil || len(plain.Resources) != 0 {
			t.Errorf("ListResources without meta = %+v, %v; want empty", plain, err)
		}
	})

	t.Run("server option forces apps", func(t *testing.T) {
		assertAppsSession(t, connectInMemory(t, NewServer(reg, ServerOptions{Source: SourceHTTP, SupportsApps: true, Logger: discardLogger()}), nil))
	})

	if g := defsFingerprint(t, reg.List(ListOptions{IncludeWidgets: true})); g != registryBefore {
		t.Errorf("registry Apps listing was mutated by the servers")
	}
	if g := defsFingerprint(t, reg.List(ListOptions{})); g != plainBefore {
		t.Errorf("registry plain listing was mutated by the servers")
	}
}

func TestAppsCapable_Matrix(t *testing.T) {
	withExt := &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: appsExtension(MCPAppsResourceMIMEType)}}
	wrongMIME := &mcp.ClientCapabilities{Extensions: map[string]any{MCPAppsExtensionID: appsExtension("text/html")}}
	noExt := &mcp.ClientCapabilities{}
	appsMeta := map[string]any(appsMetaValue())
	wrongMeta := map[string]any{MCPClientCapabilitiesMetaKey: map[string]any{
		"extensions": map[string]any{MCPAppsExtensionID: appsExtension("text/plain")},
	}}
	for _, tc := range []struct {
		name string
		opts ServerOptions
		caps *mcp.ClientCapabilities
		meta map[string]any
		want bool
	}{
		{"all nil", ServerOptions{}, nil, nil, false},
		{"options forced on", ServerOptions{SupportsApps: true}, nil, nil, true},
		{"options forced on beats plain caps", ServerOptions{SupportsApps: true}, noExt, wrongMeta, true},
		{"capabilities without extensions", ServerOptions{}, noExt, nil, false},
		{"capabilities with the extension", ServerOptions{}, withExt, nil, true},
		{"capabilities with the wrong MIME type", ServerOptions{}, wrongMIME, nil, false},
		{"per-request meta", ServerOptions{}, nil, appsMeta, true},
		{"per-request meta with the wrong MIME type", ServerOptions{}, nil, wrongMeta, false},
		{"meta upgrades plain capabilities", ServerOptions{}, noExt, appsMeta, true},
		{"empty meta", ServerOptions{}, nil, map[string]any{}, false},
	} {
		if got := appsCapable(tc.opts, tc.caps, tc.meta); got != tc.want {
			t.Errorf("appsCapable(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The Streamable HTTP client sends tools/list without params, so the session
// capabilities must still decide the listing on a server without the option.
func TestServer_StreamableSessionCapabilitiesWithoutParams(t *testing.T) {
	reg, err := NewDefaultRegistry(ToolDeps{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	srv := NewServer(reg, ServerOptions{Source: SourceHTTP, Logger: discardLogger()})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{JSONResponse: true}))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name   string
		client *mcp.Client
		apps   bool
	}{
		{"apps session", appsClient("http-apps"), true},
		{"plain session", mcp.NewClient(&mcp.Implementation{Name: "http-plain", Version: "1"}, nil), false},
	} {
		cs, err := tc.client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
		if err != nil {
			t.Fatalf("%s: connect: %v", tc.name, err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		listed, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("%s: ListTools: %v", tc.name, err)
		}
		if tc.apps {
			assertAppsListing(t, tc.name, listed)
		} else {
			assertPlainListing(t, tc.name, listed)
		}
		if got := cs.InitializeResult().Capabilities.Resources != nil; got != tc.apps {
			t.Errorf("%s: resources capability present = %v, want %v", tc.name, got, tc.apps)
		}
	}
}
