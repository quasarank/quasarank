package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
)

const widgetsGroup = "widgets"

var errWidgetsUnavailable = errors.New("mcptransport: widget store is not configured")

// WidgetTools returns the Group 12 MCP Apps widget tools. Neither tool fetches
// upstream data, mutates state, or spends budget: both display a snapshot the
// matching widget source saved for an MCP Apps caller, through
// WidgetStore.Display. The registry lists them only for MCP Apps callers.
func WidgetTools(store *WidgetStore) []ToolDefinition {
	return []ToolDefinition{
		showWidgetTool(store, "show_serp_results", "Show SERP results", "get_serp_results",
			"Google search results"),
		showWidgetTool(store, "show_search_console_performance", "Show Search Console performance", "get_search_console_performance",
			"Search Console performance (or its connection prompt)"),
	}
}

type showWidgetArgs struct {
	ProjectID string `json:"projectId"`
	ResultID  string `json:"resultId"`
}

// showWidgetTool builds one display tool over the snapshots of source.
func showWidgetTool(store *WidgetStore, name, title, source, what string) ToolDefinition {
	return ToolDefinition{
		Name:  name,
		Title: title,
		Description: "Display the " + what + " saved by a previous " + source + " call in the interactive Quasarank research widget, where the user can inspect, filter, paginate, and send a selection back to the conversation. " +
			"Pass the resultId that " + source + " returned. Never runs research and uses no credits; a missing, expired (after one hour), other-project, or other-tool resultId returns not_found, so run " + source + " again.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"resultId": map[string]any{
				"type":        "string",
				"pattern":     UUIDPattern,
				"description": "Required. The resultId returned by " + source + " for this project within the last hour.",
			},
		}, "projectId", "resultId"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"displayed": map[string]any{"type": "boolean"},
			"resultId":  map[string]any{"type": "string"},
		}),
		Group:             widgetsGroup,
		RequiresProjectID: true,
		IsWidget:          true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true, DestructiveHint: false, OpenWorldHint: false},
		Meta:              WidgetToolMeta(),
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in showWidgetArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			rid := ParseUUIDArg(&issues, "resultId", in.ResultID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if store == nil {
				return ToolOutput{}, errWidgetsUnavailable
			}
			return store.Display(ctx, source, pid.String(), rid.String())
		},
	}
}
