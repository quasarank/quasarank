package mcptransport

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
)

// MCPTextCharBudget caps ToolOutput.Text in runes.
const MCPTextCharBudget = 40_000

// PreviewCharLimit caps long text fields in list responses.
const PreviewCharLimit = 300

// TextTruncationSuffix ends every Text truncated by TruncateText.
const TextTruncationSuffix = "\n\n[Text truncated at 40,000 characters; this is partial text output. The structuredContent payload is unchanged. Use pagination or a narrower request where supported.]"

const (
	emptyCell        = "—"
	ellipsis         = "…"
	tableOverflowFmt = "…%d more rows are in structuredContent; this table preview is truncated."

	notFoundGuidance       = " Call list_projects or list_site_audits to find valid IDs."
	targetBlockedMsg       = "The target URL is not allowed: it is not a public http(s) address."
	upstreamMsg            = "The upstream request failed. The data provider is temporarily unavailable; this is not a problem with the request."
	externalAuthMsg        = "External data provider authentication failed. Verify your configured credentials and retry."
	externalBalanceMsg     = "External data provider balance is depleted. Top up your upstream provider account and retry."
	externalRateLimitedMsg = "External data provider rate limit reached. Wait briefly and retry the request."
	externalUnsupportedMsg = "This endpoint is not supported by the configured external provider route."
	internalErrorMsgFmt    = "Internal error while running %s."
	inputReasonFallback    = "invalid value"
)

// TruncateText keeps s when it is at most MCPTextCharBudget runes; otherwise it
// returns the leading runes plus TextTruncationSuffix, MCPTextCharBudget runes
// in total. It cuts only on rune boundaries.
func TruncateText(s string) string {
	if utf8.RuneCountInString(s) <= MCPTextCharBudget {
		return s
	}
	keep := MCPTextCharBudget - utf8.RuneCountInString(TextTruncationSuffix)
	return s[:runePrefixLen(s, keep)] + TextTruncationSuffix
}

// TruncatePreview keeps s when it is at most PreviewCharLimit runes; otherwise
// it returns the first PreviewCharLimit runes, right-trimmed, plus "…".
func TruncatePreview(s string) string {
	if utf8.RuneCountInString(s) <= PreviewCharLimit {
		return s
	}
	return strings.TrimRightFunc(s[:runePrefixLen(s, PreviewCharLimit)], unicode.IsSpace) + ellipsis
}

// runePrefixLen returns the byte length of the first n runes of s.
func runePrefixLen(s string, n int) int {
	i := 0
	for pos := range s {
		if i == n {
			return pos
		}
		i++
	}
	return len(s)
}

// FormatCell renders one text-table cell: nil or empty becomes "—", integers
// print exactly, other numbers get 2 decimals, booleans print yes/no, and
// text collapses whitespace with "|" as "¦".
func FormatCell(v any) string {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return emptyCell
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return emptyCell
	}
	var text string
	switch {
	case rv.Type() == reflect.TypeFor[json.Number]():
		f, err := strconv.ParseFloat(rv.String(), 64)
		if err != nil {
			return emptyCell
		}
		return formatFloat(f)
	case rv.CanInt():
		return strconv.FormatInt(rv.Int(), 10)
	case rv.CanUint():
		return strconv.FormatUint(rv.Uint(), 10)
	case rv.CanFloat():
		return formatFloat(rv.Float())
	case rv.Kind() == reflect.Bool:
		if rv.Bool() {
			return "yes"
		}
		return "no"
	case rv.Kind() == reflect.String:
		text = rv.String()
	default:
		b, err := json.Marshal(rv.Interface())
		if err != nil {
			return emptyCell
		}
		text = string(b)
	}
	text = strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "|", "¦")
	if text == "" {
		return emptyCell
	}
	return text
}

func formatFloat(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return emptyCell
	}
	if f == math.Trunc(f) {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'f', 2, 64)
}

// TruncateCell formats s as a cell and caps it at n runes, ending a cut cell
// with "…".
func TruncateCell(s string, n int) string {
	cell := FormatCell(s)
	if n < 1 || utf8.RuneCountInString(cell) <= n {
		return cell
	}
	return cell[:runePrefixLen(cell, n-1)] + ellipsis
}

// FormatTable renders pre-formatted rows joined with " | " under a header line.
// Rows stop once the next one would exceed MCPTextCharBudget, except that the
// first row always renders, and an overflow line then names how many rows
// remain in structuredContent.
func FormatTable(headers []string, rows [][]string) string {
	header := strings.Join(headers, " | ")
	lines := []string{header}
	used := utf8.RuneCountInString(header)
	rendered := 0
	for _, row := range rows {
		line := strings.Join(row, " | ")
		n := 1 + utf8.RuneCountInString(line) // the preceding newline plus the row
		if rendered > 0 && used+n > MCPTextCharBudget {
			break
		}
		lines = append(lines, line)
		used += n
		rendered++
	}
	if rendered < len(rows) {
		lines = append(lines, fmt.Sprintf(tableOverflowFmt, len(rows)-rendered))
	}
	return strings.Join(lines, "\n")
}

// AssertOpenOutputSchema fails when schema is not a JSON object or when any
// reachable subschema sets "additionalProperties": false or
// "unevaluatedProperties": false. The error names the JSON pointer.
func AssertOpenOutputSchema(schema json.RawMessage) error {
	var root any
	if err := json.Unmarshal(schema, &root); err != nil {
		return errors.New("mcptransport: output schema is not valid JSON")
	}
	if _, ok := root.(map[string]any); !ok {
		return errors.New("mcptransport: output schema must be a JSON object")
	}
	return walkOpenSchema(root, "")
}

func walkOpenSchema(node any, ptr string) error {
	m, ok := node.(map[string]any)
	if !ok {
		return nil // boolean schemas and non-schema values close nothing
	}
	for _, kw := range []string{"additionalProperties", "unevaluatedProperties"} {
		if v, present := m[kw]; present && v == false {
			return fmt.Errorf("mcptransport: output schema sets %q: false at %q", kw, ptr+"/"+kw)
		}
	}
	for _, kw := range []string{"properties", "$defs", "definitions", "patternProperties"} {
		children, _ := m[kw].(map[string]any)
		for _, key := range slices.Sorted(maps.Keys(children)) {
			if err := walkOpenSchema(children[key], ptr+"/"+kw+"/"+escapePointer(key)); err != nil {
				return err
			}
		}
	}
	for _, kw := range []string{"items", "prefixItems", "anyOf", "oneOf", "allOf"} {
		switch v := m[kw].(type) {
		case []any:
			for i, child := range v {
				if err := walkOpenSchema(child, fmt.Sprintf("%s/%s/%d", ptr, kw, i)); err != nil {
					return err
				}
			}
		case map[string]any:
			if err := walkOpenSchema(v, ptr+"/"+kw); err != nil {
				return err
			}
		}
	}
	if v, ok := m["additionalProperties"].(map[string]any); ok {
		return walkOpenSchema(v, ptr+"/additionalProperties")
	}
	return nil
}

// escapePointer escapes one JSON pointer reference token (RFC 6901).
func escapePointer(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

// ErrorOutput builds the IsError envelope: StructuredContent carries extra plus
// the authoritative "code" and "message", and Text is message + " (code: <code>)".
func ErrorOutput(code, message string, extra map[string]any) ToolOutput {
	sc := make(map[string]any, len(extra)+2)
	maps.Copy(sc, extra)
	sc["code"] = code
	sc["message"] = message
	return ToolOutput{
		Text:              message + " (code: " + code + ")",
		StructuredContent: sc,
		IsError:           true,
	}
}

// MapToolError maps a handler error to a model-recoverable, secret-free
// envelope. Input rejections log only the tool and collapsed field paths;
// unexpected errors log the error and return a fixed message.
func MapToolError(tool string, err error, logger *slog.Logger) ToolOutput {
	if logger == nil {
		logger = slog.Default()
	}
	var aivisErr *aivis.AiVisibilityError
	var inputErr *InputError
	switch {
	case errors.As(err, &aivisErr) && aivisErr != nil:
		code := strings.TrimSpace(aivisErr.Code)
		if code == "" {
			code = "internal_error"
		}
		msg := strings.TrimSpace(domain.UserMessage(aivisErr))
		if msg == "" {
			msg = code
		}
		extra := map[string]any{"status": "error"}
		if aivisErr.RunID != nil && *aivisErr.RunID != uuid.Nil {
			extra["runId"] = aivisErr.RunID.String()
		}
		return ErrorOutput(code, msg, extra)
	case errors.As(err, &inputErr) && inputErr != nil:
		fields := append([]string(nil), inputErr.Fields...)
		logger.Warn("mcp tool input rejected", "tool", tool, "fields", fields)
		parts := make([]string, len(fields))
		for i, f := range fields {
			reason := inputReasonFallback
			if i < len(inputErr.Reasons) && inputErr.Reasons[i] != "" {
				reason = inputErr.Reasons[i]
			}
			parts[i] = f + ": " + reason
		}
		return ErrorOutput("input_validation",
			"Invalid arguments for "+tool+": "+strings.Join(parts, "; "),
			map[string]any{"fields": fields})
	case errors.Is(err, domain.ErrNotFound):
		return ErrorOutput("not_found", asSentence(domain.UserMessage(err))+notFoundGuidance, nil)
	case errors.Is(err, domain.ErrValidation):
		return ErrorOutput("validation_error", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrUnknownLocation):
		return ErrorOutput("unknown_location", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrBlockedTarget):
		return ErrorOutput("target_blocked", targetBlockedMsg, nil)
	case errors.Is(err, domain.ErrConflict):
		return ErrorOutput("conflict", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrTagInUse):
		return ErrorOutput("tag_in_use", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrBudgetExceeded):
		return ErrorOutput("budget_exceeded", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrEstimateOnly):
		return ErrorOutput("estimate_only", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrExternalNotConfigured):
		return ErrorOutput("external_not_configured", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrInvalidModelName):
		return ErrorOutput("invalid_model_name", domain.UserMessage(err), nil)
	case errors.Is(err, domain.ErrExternalAuth):
		return ErrorOutput("external_auth_failed", externalAuthMsg, nil)
	case errors.Is(err, domain.ErrExternalBalance):
		return ErrorOutput("external_balance_depleted", externalBalanceMsg, nil)
	case errors.Is(err, domain.ErrExternalRateLimited):
		return ErrorOutput("rate_limited", externalRateLimitedMsg, nil)
	case errors.Is(err, domain.ErrRemoteUnavailable), errors.Is(err, domain.ErrExternalUnavailable):
		return ErrorOutput("upstream_unavailable", upstreamMsg, nil)
	case errors.Is(err, domain.ErrExternalUnsupportedEndpoint):
		return ErrorOutput("endpoint_unsupported", externalUnsupportedMsg, nil)
	default:
		logger.Error("mcp tool failed", "tool", tool, "err", err)
		return ErrorOutput("internal_error", fmt.Sprintf(internalErrorMsgFmt, tool), nil)
	}
}

// asSentence ends msg with a period unless it already ends a sentence, so
// appended guidance reads as a separate sentence.
func asSentence(msg string) string {
	if msg == "" || strings.HasSuffix(msg, ".") || strings.HasSuffix(msg, "!") || strings.HasSuffix(msg, "?") {
		return msg
	}
	return msg + "."
}
