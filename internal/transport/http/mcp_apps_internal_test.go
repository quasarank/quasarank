package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	mcptransport "github.com/quasarank/quasarank/internal/transport/mcp"
)

const mcpAppsInitializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}},"clientInfo":{"name":"apps","version":"1"}}}`

// newAppsTestEndpoint serves a bare /mcp endpoint over the 77-tool catalog.
func newAppsTestEndpoint(t *testing.T) (*mcpEndpoint, *httptest.Server) {
	t.Helper()
	reg, err := mcptransport.NewDefaultRegistry(mcptransport.ToolDeps{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	closing := make(chan struct{})
	e := newMCPEndpoint(&MCPOptions{Registry: reg}, "0.0.0-test", slog.New(slog.DiscardHandler), nil, closing)
	ts := httptest.NewServer(e.handler)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { close(closing) })
	return e, ts
}

func cachedServerKeys(e *mcpEndpoint) []string {
	var keys []string
	e.servers.Range(func(k, _ any) bool {
		keys = append(keys, k.(string))
		return true
	})
	slices.Sort(keys)
	return keys
}

func TestMCPHTTP_AppsCacheKeySplitAndNoLeak(t *testing.T) {
	e, ts := newAppsTestEndpoint(t)
	host := strings.TrimPrefix(ts.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	connect := func(opts *mcp.ClientOptions) *mcp.ClientSession {
		t.Helper()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "apps-split", Version: "1"}, opts).Connect(ctx,
			&mcp.StreamableClientTransport{Endpoint: ts.URL + MCPPath, HTTPClient: &http.Client{}}, nil)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}
	apps := connect(&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{Extensions: map[string]any{
		mcptransport.MCPAppsExtensionID: map[string]any{"mimeTypes": []any{mcptransport.MCPAppsResourceMIMEType}},
	}}})
	plain := connect(nil)

	for _, tc := range []struct {
		name      string
		cs        *mcp.ClientSession
		wantApps  bool
		wantTools int
	}{
		{"apps", apps, true, 77},
		{"plain", plain, false, 75},
		// The Apps session again: the plain session did not change it.
		{"apps again", apps, true, 77},
	} {
		caps := tc.cs.InitializeResult().Capabilities
		if (caps.Resources != nil) != tc.wantApps {
			t.Errorf("%s: Capabilities.Resources = %+v, want non-nil %v", tc.name, caps.Resources, tc.wantApps)
		}
		listed, err := tc.cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("%s: ListTools: %v", tc.name, err)
		}
		if len(listed.Tools) != tc.wantTools {
			t.Errorf("%s: tools/list = %d tools, want %d", tc.name, len(listed.Tools), tc.wantTools)
		}
		resources, err := tc.cs.ListResources(ctx, nil)
		if err != nil {
			t.Fatalf("%s: ListResources: %v", tc.name, err)
		}
		if got := len(resources.Resources); (got == 1) != tc.wantApps || got > 1 {
			t.Errorf("%s: resources/list = %d resources", tc.name, got)
		}
	}

	if got, want := cachedServerKeys(e), []string{host + "|apps", host + "|plain"}; !slices.Equal(got, want) {
		t.Fatalf("cached server keys = %v, want %v", got, want)
	}

	t.Run("a 70 KiB initialize without capabilities decodes intact and counts as plain", func(t *testing.T) {
		pad := strings.Repeat("p", 70<<10)
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"big","version":"1"},"_meta":{"pad":"` + pad + `"}}}`
		if len(body) <= mcpAppsPeekLimit {
			t.Fatalf("body is %d bytes, want more than the %d byte peek limit", len(body), mcpAppsPeekLimit)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+MCPPath, strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, body %s", resp.StatusCode, raw)
		}
		var msg struct {
			Result struct {
				Capabilities map[string]any `json:"capabilities"`
				ServerInfo   struct {
					Name string `json:"name"`
				} `json:"serverInfo"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		if msg.Result.ServerInfo.Name != mcptransport.ServerName {
			t.Fatalf("initialize result = %s, want the Quasarank server", raw)
		}
		if _, has := msg.Result.Capabilities["resources"]; has {
			t.Errorf("70 KiB plain initialize advertised resources: %s", raw)
		}
		if got := cachedServerKeys(e); !slices.Equal(got, []string{host + "|apps", host + "|plain"}) {
			t.Errorf("cached server keys after the large initialize = %v", got)
		}
	})
}

func TestMCPHTTP_PeekSupportsAppsRestoresBody(t *testing.T) {
	big := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"_meta":{"pad":"` + strings.Repeat("q", 70<<10) + `"}}}`
	// Apps capabilities placed past the peek limit are never read.
	pastLimit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"_meta":{"pad":"` + strings.Repeat("r", 70<<10) + `"},"capabilities":{"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}}}}`
	metaList := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}}}}}`
	wrongMIME := strings.Replace(mcpAppsInitializeBody, "text/html;profile=mcp-app", "text/html", 1)
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"apps initialize", mcpAppsInitializeBody, true},
		{"apps meta on tools/list", metaList, true},
		{"plain initialize", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"capabilities":{}}}`, false},
		{"wrong mime type", wrongMIME, false},
		{"70 KiB plain initialize", big, false},
		{"apps capabilities past the limit", pastLimit, false},
		{"malformed json", `{"jsonrpc":`, false},
		{"batch array", `[` + mcpAppsInitializeBody + `]`, false},
		{"empty body", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
			if got := peekSupportsApps(req); got != tc.want {
				t.Errorf("peekSupportsApps = %v, want %v", got, tc.want)
			}
			rest, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("read restored body: %v", err)
			}
			if !bytes.Equal(rest, []byte(tc.body)) {
				t.Errorf("restored body differs: %d bytes, want %d", len(rest), len(tc.body))
			}
		})
	}

	t.Run("a GET without a body is plain", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		if peekSupportsApps(req) {
			t.Error("GET counted as apps")
		}
	})

	t.Run("cache keys lower-case the host", func(t *testing.T) {
		e, _ := newAppsTestEndpoint(t)
		for _, tc := range []struct {
			body string
			want string
		}{
			{mcpAppsInitializeBody, "localhost:7810|apps"},
			{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"capabilities":{}}}`, "localhost:7810|plain"},
		} {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tc.body))
			req.Host = "LocalHost:7810"
			req = req.WithContext(withMCPApps(req.Context(), peekSupportsApps(req)))
			e.server(req)
			if !slices.Contains(cachedServerKeys(e), tc.want) {
				t.Errorf("cached keys = %v, want %q", cachedServerKeys(e), tc.want)
			}
		}
	})
}
