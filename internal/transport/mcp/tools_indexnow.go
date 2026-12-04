package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/app/projects"
)

// IndexNowToolDeps are the services behind the Group 10 indexnow tool. A nil
// IndexNow is allowed for listing; the handler requires it.
type IndexNowToolDeps struct {
	IndexNow *indexnow.Service
}

const indexNowGroup = "indexnow"

var errIndexNowUnavailable = errors.New("mcptransport: indexnow service is not configured")

// IndexNowTools returns the Group 10 indexnow tool definitions. Constructing
// and listing them never dereferences deps or projects.
func IndexNowTools(deps IndexNowToolDeps, projects *projects.Service) []ToolDefinition {
	return []ToolDefinition{submitIndexNowURLsTool(deps, projects)}
}

type submitIndexNowURLsArgs struct {
	ProjectID string   `json:"projectId"`
	URLs      []string `json:"urls"`
}

type indexNowHostDTO struct {
	Host          string  `json:"host"`
	URLCount      int     `json:"urlCount"`
	KeyFileStatus string  `json:"keyFileStatus"`
	Status        string  `json:"status"`
	Engine        *string `json:"engine,omitempty"`
	HTTPStatus    *int    `json:"httpStatus,omitempty"`
	Message       string  `json:"message"`
}

type indexNowSkippedDTO struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

type indexNowSubmitOutput struct {
	Key        string               `json:"key"`
	KeyCreated bool                 `json:"keyCreated"`
	Hosts      []indexNowHostDTO    `json:"hosts"`
	Skipped    []indexNowSkippedDTO `json:"skipped"`
}

func submitIndexNowURLsTool(deps IndexNowToolDeps, projectsSvc *projects.Service) ToolDefinition {
	return ToolDefinition{
		Name:  "submit_indexnow_urls",
		Title: "Submit URLs to IndexNow",
		Description: "Notify IndexNow search engines (Bing, then Yandex, then Yep as fallbacks) that pages on the project's website changed. Submit only new, updated or deleted pages, never the whole site on a schedule. " +
			"The first call creates the project's 32-hex IndexNow key. Each host's key file (https://<host>/<key>.txt) is verified first; a host whose key file is missing, wrong, redirected or unreachable is not submitted and gets an exact remediation message to show the user. " +
			"URLs off the project's domain are skipped with a reason. Accepts 1 to 10,000 URLs; $0.00.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"urls": map[string]any{
				"type": "array", "minItems": 1, "maxItems": indexnow.MaxSubmitURLs,
				"items":       map[string]any{"type": "string", "maxLength": indexnow.MaxURLLength},
				"description": "Required. 1 to 10,000 absolute http(s) URLs on the project's domain or its subdomains, each at most 2048 characters.",
			},
		}, "projectId", "urls"),
		OutputSchema: OpenObjectSchema(map[string]any{
			"key":        map[string]any{"type": "string", "description": "The project's IndexNow key; host it at https://<host>/<key>.txt."},
			"keyCreated": map[string]any{"type": "boolean"},
			"hosts": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"host":          map[string]any{"type": "string"},
						"urlCount":      map[string]any{"type": "integer"},
						"keyFileStatus": enumSchema(indexnow.VerificationStates(), "Key-file check result; only found and unknown allow submission."),
						"status":        enumSchema([]string{indexnow.SubmitStatusSubmitted, indexnow.SubmitStatusFailed}, "Per-host outcome."),
						"engine":        map[string]any{"type": "string"},
						"httpStatus":    map[string]any{"type": "integer"},
						"message":       map[string]any{"type": "string", "description": "Outcome or exact remediation to show the user."},
					},
				},
			},
			"skipped": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"url":    map[string]any{"type": "string"},
						"reason": map[string]any{"type": "string"},
					},
				},
			},
		}),
		Group:             indexNowGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{OpenWorldHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in submitIndexNowURLsArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			pid := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if len(in.URLs) < 1 || len(in.URLs) > indexnow.MaxSubmitURLs {
				issues.Add("urls", fmt.Sprintf("must hold 1 to %s URLs", groupThousands(indexnow.MaxSubmitURLs)))
			}
			for i, u := range in.URLs {
				checkRunes(&issues, fmt.Sprintf("urls.%d", i), u, 0, indexnow.MaxURLLength)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			if err := requireKnownProject(ctx, projectsSvc, pid); err != nil {
				return ToolOutput{}, err
			}
			if deps.IndexNow == nil {
				return ToolOutput{}, errIndexNowUnavailable
			}
			res, err := deps.IndexNow.Submit(ctx, pid, in.URLs)
			if err != nil {
				return ToolOutput{}, err
			}
			out := toIndexNowSubmitOutput(res)
			return ToolOutput{Text: formatIndexNowSubmitText(out), StructuredContent: out}, nil
		},
	}
}

func toIndexNowSubmitOutput(res indexnow.SubmitResult) indexNowSubmitOutput {
	out := indexNowSubmitOutput{
		Key:        res.Key,
		KeyCreated: res.KeyCreated,
		Hosts:      make([]indexNowHostDTO, 0, len(res.Hosts)),
		Skipped:    make([]indexNowSkippedDTO, 0, len(res.Skipped)),
	}
	for _, h := range res.Hosts {
		out.Hosts = append(out.Hosts, indexNowHostDTO{
			Host:          h.Host,
			URLCount:      h.URLCount,
			KeyFileStatus: h.KeyFileStatus,
			Status:        h.Status,
			Engine:        h.Engine,
			HTTPStatus:    h.HTTPStatus,
			Message:       h.Message,
		})
	}
	for _, s := range res.Skipped {
		out.Skipped = append(out.Skipped, indexNowSkippedDTO{URL: s.URL, Reason: s.Reason})
	}
	return out
}

func formatIndexNowSubmitText(out indexNowSubmitOutput) string {
	lines := make([]string, 0, len(out.Hosts)+3)
	keyNote := "existing key"
	if out.KeyCreated {
		keyNote = "new key created"
	}
	lines = append(lines, fmt.Sprintf("IndexNow submission (%s %s): %d %s, %d %s skipped.",
		keyNote, out.Key, len(out.Hosts), plural(len(out.Hosts), "host"), len(out.Skipped), plural(len(out.Skipped), "URL")))
	for _, h := range out.Hosts {
		lines = append(lines, fmt.Sprintf("- %s: %s (%d %s, key file %s). %s",
			h.Host, h.Status, h.URLCount, plural(h.URLCount, "URL"), h.KeyFileStatus, h.Message))
	}
	if len(out.Skipped) > 0 {
		reasons := map[string]int{}
		var order []string
		for _, s := range out.Skipped {
			if reasons[s.Reason] == 0 {
				order = append(order, s.Reason)
			}
			reasons[s.Reason]++
		}
		parts := make([]string, 0, len(order))
		for _, r := range order {
			parts = append(parts, fmt.Sprintf("%s: %d", r, reasons[r]))
		}
		lines = append(lines, "Skipped URLs by reason: "+strings.Join(parts, ", ")+".")
	}
	return strings.Join(lines, "\n")
}
