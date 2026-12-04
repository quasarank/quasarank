package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
)

// Widget snapshot cache settings (spec 4.3).
const (
	WidgetCacheNamespace     = "mcp-widget"
	WidgetCacheSchemaVersion = 1
	WidgetSnapshotTTL        = time.Hour
)

// WidgetShowTools maps each widget source tool to the display tool that
// renders its saved snapshot.
var WidgetShowTools = map[string]string{
	"get_serp_results":               "show_serp_results",
	"get_search_console_performance": "show_search_console_performance",
}

// widgetForwardedMetaKeys are the only out.Meta entries a snapshot keeps and
// Display forwards: the source tool's Quasarank page url, so the widget's
// "Open in Quasarank" link resolves. A source tool without a url forwards
// nothing.
var widgetForwardedMetaKeys = []string{"url"}

// forwardedWidgetMeta returns the non-empty string entries of meta named in
// widgetForwardedMetaKeys, or nil when there are none.
func forwardedWidgetMeta(meta map[string]any) map[string]any {
	var out map[string]any
	for _, key := range widgetForwardedMetaKeys {
		if v, ok := meta[key].(string); ok && v != "" {
			if out == nil {
				out = make(map[string]any, len(widgetForwardedMetaKeys))
			}
			out[key] = v
		}
	}
	return out
}

// WidgetContext records the call that produced a snapshot.
type WidgetContext struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

// WidgetSnapshot is the cached payload a display tool hands to the widget.
type WidgetSnapshot struct {
	Context WidgetContext `json:"context"`
	Data    any           `json:"data"`
	Text    string        `json:"text"`
	// Meta keeps only the forwarded out.Meta entries (the page url).
	Meta map[string]any `json:"meta,omitempty"`
}

// ProjectGetter is the projects.Service subset the widget store needs.
type ProjectGetter interface {
	Get(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error)
}

// WidgetStore saves widget source results for one hour and serves them to
// display tools without re-running research.
type WidgetStore struct {
	cache    *filecache.Store
	projects ProjectGetter
	logger   *slog.Logger
}

// NewWidgetStore returns a store over cache that validates projects with
// projects. A nil logger uses slog.Default().
func NewWidgetStore(cache *filecache.Store, projects ProjectGetter, logger *slog.Logger) *WidgetStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &WidgetStore{cache: cache, projects: projects, logger: logger}
}

func widgetCacheKey(tool, projectID, resultID string) string {
	return tool + ":" + projectID + ":" + resultID
}

// Remember snapshots a successful widget source result and returns out with
// "resultId" added to its structured content and a hint line appended to its
// text. It fails open: whenever the snapshot cannot be built or stored, out is
// returned unchanged so paid research is never discarded.
func (w *WidgetStore) Remember(_ context.Context, tool string, args json.RawMessage, out ToolOutput) ToolOutput {
	if w == nil || w.cache == nil || out.IsError || out.StructuredContent == nil {
		return out
	}
	showTool, ok := WidgetShowTools[tool]
	if !ok {
		return out
	}
	projectID, ok := projectIDArg(args)
	if !ok {
		return out
	}
	data, ok := structuredObject(out.StructuredContent)
	if !ok {
		w.logger.Warn("mcp widget snapshot not stored", "tool", tool)
		return out
	}
	resultID := uuid.NewString()
	data["resultId"] = resultID
	snapshot := WidgetSnapshot{
		Context: WidgetContext{Tool: tool, Arguments: bytes.Clone(args)},
		Data:    data,
		Text:    out.Text,
		Meta:    forwardedWidgetMeta(out.Meta),
	}
	key := widgetCacheKey(tool, projectID, resultID)
	if err := w.cache.Set(WidgetCacheNamespace, key, WidgetCacheSchemaVersion, WidgetSnapshotTTL, snapshot); err != nil {
		// The error may carry cache paths, so only the tool name is logged.
		w.logger.Warn("mcp widget snapshot not stored", "tool", tool)
		return out
	}
	out.StructuredContent = data
	out.Text += fmt.Sprintf("\nresultId: %s (optional: pass it to %s for an interactive view; valid for one hour)", resultID, showTool)
	return out
}

// Lookup returns the saved snapshot of tool for projectID and resultID. ok is
// false when the store is unset, the project is malformed, unknown or
// archived, or the snapshot is missing, expired, or saved for another tool or
// project (the cache key carries both, and the stored tool is re-checked).
// Data is the stored JSON as a json.RawMessage, so numbers keep their digits.
// Lookup never runs the source tool.
func (w *WidgetStore) Lookup(ctx context.Context, tool, projectID, resultID string) (WidgetSnapshot, bool) {
	pid, active := w.activeProject(ctx, projectID)
	if !active || w.cache == nil || resultID == "" {
		return WidgetSnapshot{}, false
	}
	var data json.RawMessage
	snapshot := WidgetSnapshot{Data: &data}
	hit, err := w.cache.Get(WidgetCacheNamespace, widgetCacheKey(tool, pid.String(), resultID), WidgetCacheSchemaVersion, &snapshot)
	if err != nil {
		w.logger.Warn("mcp widget snapshot not read", "tool", tool)
		return WidgetSnapshot{}, false
	}
	if !hit || snapshot.Context.Tool != tool || len(data) == 0 {
		return WidgetSnapshot{}, false
	}
	snapshot.Data = data
	return snapshot, true
}

// activeProject parses projectID and reports whether it names an active
// (non-archived) project.
func (w *WidgetStore) activeProject(ctx context.Context, projectID string) (uuid.UUID, bool) {
	if w == nil || w.projects == nil {
		return uuid.Nil, false
	}
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return uuid.Nil, false
	}
	if _, err := w.projects.Get(ctx, pid, false); err != nil {
		return uuid.Nil, false
	}
	return pid, true
}

// Display returns the saved snapshot of tool for projectID and resultID, with
// Meta {projectId, quasarankWidget} plus the forwarded url when the source
// tool set one. It never runs the source tool. An unknown or archived
// project, or a snapshot that is missing, expired, or saved for another
// project or tool, returns an error wrapping domain.ErrNotFound.
func (w *WidgetStore) Display(ctx context.Context, tool, projectID, resultID string) (ToolOutput, error) {
	snapshot, ok := w.Lookup(ctx, tool, projectID, resultID)
	if !ok {
		if _, active := w.activeProject(ctx, projectID); !active {
			return ToolOutput{}, fmt.Errorf("%w: project not found", domain.ErrNotFound)
		}
		return ToolOutput{}, fmt.Errorf("%w: This saved result is unavailable or expired. Run %s for this project again, then show its new resultId. Displaying results never runs research automatically.", domain.ErrNotFound, tool)
	}
	pid, _ := uuid.Parse(projectID)
	meta := map[string]any{"projectId": pid.String(), "quasarankWidget": snapshot}
	for key, value := range forwardedWidgetMeta(snapshot.Meta) {
		meta[key] = value
	}
	return ToolOutput{
		Text:              "Showing the saved Quasarank results.",
		StructuredContent: map[string]any{"displayed": true, "resultId": resultID},
		WidgetResourceURI: MCPWidgetURI,
		Meta:              meta,
	}, nil
}

// projectIDArg returns the canonical form of the exact-case "projectId"
// string argument, or false when it is absent or not a UUID.
func projectIDArg(args json.RawMessage) (string, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(args, &obj); err != nil {
		return "", false
	}
	raw, ok := obj["projectId"]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// structuredObject re-marshals v into a fresh JSON object, keeping numbers
// exact, so adding "resultId" never mutates the handler's value.
func structuredObject(v any) (map[string]any, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}
