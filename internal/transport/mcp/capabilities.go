package mcptransport

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP Apps extension identifiers (aligned with the MCP Apps extension and OpenSEO v0.1.31).
const (
	MCPAppsExtensionID           = "io.modelcontextprotocol/ui"
	MCPAppsResourceMIMEType      = "text/html;profile=mcp-app"
	MCPClientCapabilitiesMetaKey = "io.modelcontextprotocol/clientCapabilities"
	MCPWidgetURI                 = "ui://quasarank/research-v1.html"
)

// maxClientLabelChars caps the client label, which derives from
// attacker-controlled client info or User-Agent values (OpenSEO
// REPORT_MAX_CREATED_BY_CHARS).
const maxClientLabelChars = 60

var (
	claudeCodeUserAgent = regexp.MustCompile(`(?i)^claude-code/`)
	codexUserAgent      = regexp.MustCompile(`(?i)^codex-mcp-client/`)
	unsafeLabelChars    = regexp.MustCompile(`[^A-Za-z0-9._+\- ]`)
	labelWhitespace     = regexp.MustCompile(`\s+`)
)

// SupportsAppsFromCapabilities reports whether caps advertises the MCP Apps
// extension with the MCP App HTML resource MIME type.
func SupportsAppsFromCapabilities(caps *mcp.ClientCapabilities) bool {
	if caps == nil {
		return false
	}
	return extensionSupportsApps(caps.Extensions[MCPAppsExtensionID])
}

// SupportsAppsFromMeta reports whether a per-request _meta map carries
// clientCapabilities.extensions[MCPAppsExtensionID].mimeTypes containing the
// MCP App HTML resource MIME type (parity with OpenSEO ui-capabilities.ts).
func SupportsAppsFromMeta(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	caps, ok := asObject(meta[MCPClientCapabilitiesMetaKey])
	if !ok {
		return false
	}
	extensions, ok := asObject(caps["extensions"])
	if !ok {
		return false
	}
	return extensionSupportsApps(extensions[MCPAppsExtensionID])
}

// extensionSupportsApps reports whether one extension settings value lists
// MCPAppsResourceMIMEType under "mimeTypes".
func extensionSupportsApps(settings any) bool {
	obj, ok := asObject(settings)
	if !ok {
		return false
	}
	switch mimeTypes := obj["mimeTypes"].(type) {
	case []any:
		return slices.Contains(mimeTypes, any(MCPAppsResourceMIMEType))
	case []string:
		return slices.Contains(mimeTypes, MCPAppsResourceMIMEType)
	default:
		return false
	}
}

// asObject returns v as a JSON object. Values decoded from the wire are
// already map[string]any; typed in-process values (such as
// *mcp.ClientCapabilities) are converted through a JSON round trip.
func asObject(v any) (map[string]any, bool) {
	switch o := v.(type) {
	case nil:
		return nil, false
	case map[string]any:
		return o, true
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}

// ResolveClientLabel returns the display label of the calling client. It is
// a self-reported hint, never an identity. Known User-Agent prefixes win, then
// known client names, then the sanitized client title or name, and finally
// DefaultClientLabel.
func ResolveClientLabel(info *mcp.Implementation, userAgent string) string {
	ua := strings.TrimSpace(userAgent)
	switch {
	case claudeCodeUserAgent.MatchString(ua):
		return "Claude Code"
	case codexUserAgent.MatchString(ua):
		return "Codex"
	case strings.Contains(strings.ToLower(ua), "cursor"):
		return "Cursor"
	}
	if info == nil {
		return DefaultClientLabel
	}
	name := strings.ToLower(info.Name)
	switch {
	case strings.Contains(name, "claude-code"), strings.Contains(name, "claude code"):
		return "Claude Code"
	case strings.Contains(name, "cursor"):
		return "Cursor"
	case strings.Contains(name, "codex"):
		return "Codex"
	}
	if label := sanitizeClientLabel(info.Title); label != "" {
		return label
	}
	if label := sanitizeClientLabel(info.Name); label != "" {
		return label
	}
	return DefaultClientLabel
}

// sanitizeClientLabel keeps [A-Za-z0-9._+\- ], collapses whitespace, trims,
// and caps the result at maxClientLabelChars (OpenSEO sanitizeLabel).
func sanitizeClientLabel(value string) string {
	s := unsafeLabelChars.ReplaceAllString(value, "")
	s = strings.TrimSpace(labelWhitespace.ReplaceAllString(s, " "))
	if len(s) > maxClientLabelChars {
		// Only ASCII survives sanitization, so byte slicing is rune safe.
		s = strings.TrimSpace(s[:maxClientLabelChars])
	}
	return s
}
