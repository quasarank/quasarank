package mcptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

func TestFormat_TextBudgetAndPreview(t *testing.T) {
	t.Run("TruncateText keeps 40,000 runes including the suffix", func(t *testing.T) {
		long := strings.Repeat("界", 50_000)
		got := TruncateText(long)
		if n := utf8.RuneCountInString(got); n != MCPTextCharBudget {
			t.Fatalf("rune count = %d, want %d", n, MCPTextCharBudget)
		}
		if !strings.HasSuffix(got, TextTruncationSuffix) {
			t.Fatal("truncated text lacks TextTruncationSuffix")
		}
		if !utf8.ValidString(got) {
			t.Fatal("truncated text is not valid UTF-8")
		}
		keep := MCPTextCharBudget - utf8.RuneCountInString(TextTruncationSuffix)
		if prefix := strings.TrimSuffix(got, TextTruncationSuffix); prefix != strings.Repeat("界", keep) {
			t.Fatalf("prefix rune count = %d, want %d", utf8.RuneCountInString(prefix), keep)
		}

		exact := strings.Repeat("é", MCPTextCharBudget)
		if TruncateText(exact) != exact {
			t.Fatal("text at exactly 40,000 runes was changed")
		}
		if TruncateText("short") != "short" {
			t.Fatal("short text was changed")
		}
		over := exact + "x"
		if got := TruncateText(over); utf8.RuneCountInString(got) != MCPTextCharBudget || !strings.HasSuffix(got, TextTruncationSuffix) {
			t.Fatal("40,001-rune text was not truncated to the budget")
		}
	})

	t.Run("Invoke truncates Text and leaves structuredContent unchanged", func(t *testing.T) {
		payload := map[string]any{"rows": []any{"a", "b"}, "count": 2}
		def := fakeDef("list_site_audits", "site_audit")
		def.Handler = func(context.Context, json.RawMessage) (ToolOutput, error) {
			return ToolOutput{Text: strings.Repeat("ü", 45_000), StructuredContent: payload}, nil
		}
		reg := mustRegistry(t, nil, def)
		out, err := reg.Invoke(context.Background(), "list_site_audits", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if utf8.RuneCountInString(out.Text) != MCPTextCharBudget || !strings.HasSuffix(out.Text, TextTruncationSuffix) {
			t.Fatal("Invoke did not apply TruncateText")
		}
		if !reflect.DeepEqual(out.StructuredContent, map[string]any{"rows": []any{"a", "b"}, "count": 2}) {
			t.Fatalf("StructuredContent changed: %v", out.StructuredContent)
		}
	})

	t.Run("TruncatePreview at 300 and 301 runes", func(t *testing.T) {
		at := strings.Repeat("ß", 300)
		if TruncatePreview(at) != at {
			t.Fatal("300-rune preview changed")
		}
		over := strings.Repeat("ß", 301)
		if got, want := TruncatePreview(over), strings.Repeat("ß", 300)+"…"; got != want {
			t.Fatalf("301-rune preview = %q, want %q", got, want)
		}
		trailing := strings.Repeat("a", 298) + "  bcd"
		if got, want := TruncatePreview(trailing), strings.Repeat("a", 298)+"…"; got != want {
			t.Fatalf("preview with trailing space = %q, want %q", got, want)
		}
	})

	t.Run("FormatCell", func(t *testing.T) {
		var nilPtr *int
		seven := 7
		cases := []struct {
			in   any
			want string
		}{
			{nil, "—"},
			{"", "—"},
			{"   ", "—"},
			{nilPtr, "—"},
			{&seven, "7"},
			{3, "3"},
			{int64(-12), "-12"},
			{uint8(9), "9"},
			{2.5, "2.50"},
			{float32(0.25), "0.25"},
			{1.005e2, "100.50"},
			{3.0, "3"},
			{math.NaN(), "—"},
			{math.Inf(1), "—"},
			{true, "yes"},
			{false, "no"},
			{"Best Software | Brand\n\n  Name\t", "Best Software ¦ Brand Name"},
			{json.Number("12"), "12"},
			{json.Number("1.234"), "1.23"},
			{[]string{"a", "b"}, `["a","b"]`},
			{map[string]int{"k": 1}, `{"k":1}`},
		}
		for _, tc := range cases {
			if got := FormatCell(tc.in); got != tc.want {
				t.Fatalf("FormatCell(%#v) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("TruncateCell", func(t *testing.T) {
		if got := TruncateCell("abcdef", 4); got != "abc…" {
			t.Fatalf("TruncateCell = %q, want abc…", got)
		}
		if got := TruncateCell("abcd", 4); got != "abcd" {
			t.Fatalf("TruncateCell at limit = %q", got)
		}
		if got := TruncateCell("日本語テキスト", 3); got != "日本…" || !utf8.ValidString(got) {
			t.Fatalf("TruncateCell multibyte = %q", got)
		}
		if got := TruncateCell("", 3); got != "—" {
			t.Fatalf("TruncateCell empty = %q, want —", got)
		}
	})

	t.Run("FormatTable rows and overflow line", func(t *testing.T) {
		small := FormatTable([]string{"url", "status"}, [][]string{{"/a", "200"}, {"/b", "404"}})
		if want := "url | status\n/a | 200\n/b | 404"; small != want {
			t.Fatalf("FormatTable = %q, want %q", small, want)
		}

		row := strings.Repeat("x", 999)
		rows := make([][]string, 50)
		for i := range rows {
			rows[i] = []string{row}
		}
		got := FormatTable([]string{"h"}, rows)
		lines := strings.Split(got, "\n")
		// header (1) + 39 rows of (newline + 999 runes) = 39,001 runes; a 40th
		// row would reach 40,001, so 11 rows overflow.
		if len(lines) != 41 {
			t.Fatalf("line count = %d, want 41", len(lines))
		}
		if want := "…11 more rows are in structuredContent; this table preview is truncated."; lines[40] != want {
			t.Fatalf("overflow line = %q, want %q", lines[40], want)
		}
		// The header and rendered rows stay within the budget; the overflow
		// notice is outside it (TruncateText applies the final cap).
		if n := utf8.RuneCountInString(strings.Join(lines[:40], "\n")); n > MCPTextCharBudget {
			t.Fatalf("header plus rows length %d exceeds the budget", n)
		}

		wide := strings.Repeat("w", MCPTextCharBudget+10)
		got = FormatTable([]string{"h"}, [][]string{{wide}, {"next"}})
		if lines := strings.Split(got, "\n"); len(lines) != 3 || lines[1] != wide || !strings.HasPrefix(lines[2], "…1 more rows") {
			t.Fatal("a single very wide row must still render, followed by the overflow line")
		}
	})
}

func TestMapToolError_CodesAndSecretFreeLogging(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		code    string
		message string
	}{
		{"not found", fmt.Errorf("%w: project not found", domain.ErrNotFound), "not_found",
			"project not found. Call list_projects or list_site_audits to find valid IDs."},
		{"bare not found", domain.ErrNotFound, "not_found",
			"not found. Call list_projects or list_site_audits to find valid IDs."},
		{"not found with sentence", fmt.Errorf("%w: This saved result is unavailable or expired.", domain.ErrNotFound), "not_found",
			"This saved result is unavailable or expired. Call list_projects or list_site_audits to find valid IDs."},
		{"validation", fmt.Errorf("%w: maxPages must be between 10 and 10000", domain.ErrValidation), "validation_error",
			"maxPages must be between 10 and 10000"},
		{"blocked target", fmt.Errorf("%w: host %q resolved to blocked address 127.0.0.1", domain.ErrBlockedTarget, "internal.example"), "target_blocked",
			"The target URL is not allowed: it is not a public http(s) address."},
		{"conflict", fmt.Errorf("%w: audit is already running", domain.ErrConflict), "conflict",
			"audit is already running"},
		{"upstream", fmt.Errorf("%w: dial tcp 10.9.8.7:443: connection refused", domain.ErrRemoteUnavailable), "upstream_unavailable",
			"The upstream request failed. The data provider is temporarily unavailable; this is not a problem with the request."},
		{"internal", errors.New("pq: password authentication failed for SECRET_VALUE_CANARY"), "internal_error",
			"Internal error while running run_site_audit."},
		{"other sentinel is internal", fmt.Errorf("%w: key", domain.ErrRemoteAuth), "internal_error",
			"Internal error while running run_site_audit."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			out := MapToolError("run_site_audit", tc.err, newCapturingLogger(&buf))
			if code := errorCode(t, out); code != tc.code {
				t.Fatalf("code = %q, want %q", code, tc.code)
			}
			sc := structured(t, out)
			if sc["message"] != tc.message {
				t.Fatalf("message = %q, want %q", sc["message"], tc.message)
			}
			if want := tc.message + " (code: " + tc.code + ")"; out.Text != want {
				t.Fatalf("Text = %q, want %q", out.Text, want)
			}
			for _, leak := range []string{"127.0.0.1", "10.9.8.7", "internal.example", "SECRET_VALUE_CANARY", "domain:"} {
				if strings.Contains(out.Text, leak) || strings.Contains(fmt.Sprint(sc), leak) {
					t.Fatalf("output leaks %q: %q", leak, out.Text)
				}
			}
			if tc.code == "internal_error" && !strings.Contains(buf.String(), "mcp tool failed") {
				t.Fatalf("internal error not logged: %s", buf.String())
			}
		})
	}

	t.Run("target_blocked through Invoke never echoes the address", func(t *testing.T) {
		def := fakeDef("run_site_audit", "site_audit")
		def.Handler = func(context.Context, json.RawMessage) (ToolOutput, error) {
			return ToolOutput{}, fmt.Errorf("%w: host %q resolved to blocked address 127.0.0.1", domain.ErrBlockedTarget, "localhost")
		}
		reg := mustRegistry(t, nil, def)
		out, err := reg.Invoke(context.Background(), "run_site_audit", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if want := "The target URL is not allowed: it is not a public http(s) address. (code: target_blocked)"; out.Text != want {
			t.Fatalf("Text = %q, want %q", out.Text, want)
		}
	})

	t.Run("InputError logs only tool and collapsed fields", func(t *testing.T) {
		var buf bytes.Buffer
		def := fakeDef("update_project_context", "projects")
		def.Handler = func(context.Context, json.RawMessage) (ToolOutput, error) {
			return ToolOutput{}, &InputError{Fields: []string{"updates.*.section"}, Reasons: []string{"must be a canonical section key"}}
		}
		reg := mustRegistry(t, newCapturingLogger(&buf), def)
		out, err := reg.Invoke(context.Background(), "update_project_context",
			json.RawMessage(`{"updates":[{"section":"SECRET_VALUE_CANARY","content":"SECRET_VALUE_CANARY"}]}`))
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if code := errorCode(t, out); code != "input_validation" {
			t.Fatalf("code = %q, want input_validation", code)
		}
		sc := structured(t, out)
		if want := "Invalid arguments for update_project_context: updates.*.section: must be a canonical section key"; sc["message"] != want {
			t.Fatalf("message = %q, want %q", sc["message"], want)
		}
		if !reflect.DeepEqual(sc["fields"], []string{"updates.*.section"}) {
			t.Fatalf("fields = %v", sc["fields"])
		}
		logged := buf.String()
		if !strings.Contains(logged, "mcp tool input rejected") || !strings.Contains(logged, "updates.*.section") || !strings.Contains(logged, "update_project_context") {
			t.Fatalf("rejection log missing tool or fields: %s", logged)
		}
		if strings.Contains(logged, "SECRET_VALUE_CANARY") || strings.Contains(out.Text, "SECRET_VALUE_CANARY") {
			t.Fatalf("canary leaked: log=%s text=%s", logged, out.Text)
		}
		if strings.Contains(logged, "must be a canonical section key") {
			t.Fatalf("rejection log carries validator reasons: %s", logged)
		}
	})

	t.Run("DecodeArgs rejections never echo keys or values", func(t *testing.T) {
		var buf bytes.Buffer
		def := fakeDef("list_site_audits", "site_audit")
		def.Handler = func(_ context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				X int `json:"x"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			return ToolOutput{Text: "ok"}, nil
		}
		reg := mustRegistry(t, newCapturingLogger(&buf), def)
		for _, raw := range []string{`{"SECRET_VALUE_CANARY":1}`, `{"x":"SECRET_VALUE_CANARY"}`} {
			buf.Reset()
			out, err := reg.Invoke(context.Background(), "list_site_audits", json.RawMessage(raw))
			if err != nil {
				t.Fatalf("Invoke: %v", err)
			}
			if code := errorCode(t, out); code != "input_validation" {
				t.Fatalf("code = %q, want input_validation", code)
			}
			if strings.Contains(buf.String(), "SECRET_VALUE_CANARY") || strings.Contains(out.Text, "SECRET_VALUE_CANARY") {
				t.Fatalf("canary leaked for %s: log=%s text=%s", raw, buf.String(), out.Text)
			}
		}
	})

	t.Run("ErrorOutput keeps code and message authoritative", func(t *testing.T) {
		out := ErrorOutput("conflict", "Busy.", map[string]any{"code": "spoof", "message": "spoof", "retry": 1})
		sc := structured(t, out)
		if !out.IsError || sc["code"] != "conflict" || sc["message"] != "Busy." || sc["retry"] != 1 {
			t.Fatalf("ErrorOutput = %+v", out)
		}
		if out.Text != "Busy. (code: conflict)" {
			t.Fatalf("Text = %q", out.Text)
		}
	})
}

func TestMapToolError_ExternalAndBudgetSentinels(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantCode     string
		wantContains string
		forbidLeaks  []string
	}{
		{
			name:         "budget_exceeded",
			err:          fmt.Errorf("%w: daily limit $10.00 reached", domain.ErrBudgetExceeded),
			wantCode:     "budget_exceeded",
			wantContains: "daily limit $10.00 reached",
			forbidLeaks:  []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:         "estimate_only",
			err:          fmt.Errorf("%w: dry-run estimated cost $0.05", domain.ErrEstimateOnly),
			wantCode:     "estimate_only",
			wantContains: "dry-run estimated cost $0.05",
			forbidLeaks:  []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:         "external_not_configured",
			err:          fmt.Errorf("%w: set QUASARANK_DATAFORSEO_LOGIN and QUASARANK_DATAFORSEO_PASSWORD", domain.ErrExternalNotConfigured),
			wantCode:     "external_not_configured",
			wantContains: "QUASARANK_DATAFORSEO_LOGIN",
			forbidLeaks:  []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:        "external_auth_failed",
			err:         fmt.Errorf("%w: Basic dXNlcjpwYXNz SECRET_VALUE_CANARY", domain.ErrExternalAuth),
			wantCode:    "external_auth_failed",
			forbidLeaks: []string{"domain:", "dXNlcjpwYXNz", "SECRET_VALUE_CANARY"},
		},
		{
			name:        "external_balance_depleted",
			err:         fmt.Errorf("%w: account balance zero token=SECRET_VALUE_CANARY", domain.ErrExternalBalance),
			wantCode:    "external_balance_depleted",
			forbidLeaks: []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:        "rate_limited",
			err:         fmt.Errorf("%w: 429 from 10.9.8.7 SECRET_VALUE_CANARY", domain.ErrExternalRateLimited),
			wantCode:    "rate_limited",
			forbidLeaks: []string{"domain:", "10.9.8.7", "SECRET_VALUE_CANARY"},
		},
		{
			name:        "upstream_unavailable",
			err:         fmt.Errorf("%w: dial tcp 10.9.8.7:443 SECRET_VALUE_CANARY", domain.ErrExternalUnavailable),
			wantCode:    "upstream_unavailable",
			forbidLeaks: []string{"domain:", "10.9.8.7", "SECRET_VALUE_CANARY"},
		},
		{
			name:        "endpoint_unsupported",
			err:         fmt.Errorf("%w: token=SECRET_VALUE_CANARY", domain.ErrExternalUnsupportedEndpoint),
			wantCode:    "endpoint_unsupported",
			forbidLeaks: []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:         "invalid_model_name",
			err:          fmt.Errorf("%w: unknown model foo-bar", domain.ErrInvalidModelName),
			wantCode:     "invalid_model_name",
			wantContains: "unknown model foo-bar",
			forbidLeaks:  []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:         "unknown_location",
			err:          fmt.Errorf("%w: unknown local research location %q", domain.ErrUnknownLocation, "Austin, TX"),
			wantCode:     "unknown_location",
			wantContains: "Austin, TX",
			forbidLeaks:  []string{"domain:", "SECRET_VALUE_CANARY"},
		},
		{
			name:         "tag_in_use",
			err:          fmt.Errorf("%w: tag is still assigned to saved keywords", domain.ErrTagInUse),
			wantCode:     "tag_in_use",
			wantContains: "still assigned",
			forbidLeaks:  []string{"domain:", "SECRET_VALUE_CANARY"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			out := MapToolError("external_check", tc.err, newCapturingLogger(&buf))
			if !out.IsError {
				t.Fatalf("IsError = false, want true")
			}
			gotCode := errorCode(t, out)
			if gotCode == "internal_error" {
				t.Fatalf("code fell through to internal_error, want %q", tc.wantCode)
			}
			if gotCode != tc.wantCode {
				t.Fatalf("code = %q, want %q", gotCode, tc.wantCode)
			}
			sc := structured(t, out)
			msg, _ := sc["message"].(string)
			if strings.TrimSpace(msg) == "" {
				t.Fatalf("message is empty for code %q", tc.wantCode)
			}
			if tc.wantContains != "" && !strings.Contains(msg, tc.wantContains) {
				t.Fatalf("message = %q, want substring %q", msg, tc.wantContains)
			}
			if wantText := msg + " (code: " + tc.wantCode + ")"; out.Text != wantText {
				t.Fatalf("Text = %q, want %q", out.Text, wantText)
			}
			for _, leak := range tc.forbidLeaks {
				if strings.Contains(out.Text, leak) || strings.Contains(fmt.Sprint(sc), leak) {
					t.Fatalf("output leaked %q: text=%q structured=%v", leak, out.Text, sc)
				}
			}
		})
	}
}

func TestAssertOpenOutputSchema_RecursiveWalk(t *testing.T) {
	open := `{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type": "object",
		"properties": {
			"rows": {"type": "array", "items": {"type": "object", "properties": {"x": {"type": "object"}}}},
			"meta": {"type": "object", "additionalProperties": {"type": "string"}},
			"flag": {"type": "object", "additionalProperties": true}
		},
		"$defs": {"Row": {"type": "object"}},
		"anyOf": [{"type": "object"}, {"type": "object", "properties": {}}]
	}`
	if err := AssertOpenOutputSchema(json.RawMessage(open)); err != nil {
		t.Fatalf("open schema rejected: %v", err)
	}

	closed := []struct {
		name    string
		schema  string
		pointer string
	}{
		{"root", `{"type":"object","additionalProperties":false}`, `/additionalProperties`},
		{"nested items.properties", `{"type":"object","properties":{"rows":{"type":"array","items":{"type":"object","properties":{"x":{"type":"object","additionalProperties":false}}}}}}`,
			`/properties/rows/items/properties/x/additionalProperties`},
		{"$defs unevaluated", `{"type":"object","$defs":{"Row":{"type":"object","unevaluatedProperties":false}}}`, `/$defs/Row/unevaluatedProperties`},
		{"definitions", `{"type":"object","definitions":{"Row":{"additionalProperties":false}}}`, `/definitions/Row/additionalProperties`},
		{"anyOf branch", `{"type":"object","anyOf":[{"type":"string"},{"type":"object","additionalProperties":false}]}`, `/anyOf/1/additionalProperties`},
		{"oneOf branch", `{"type":"object","oneOf":[{"additionalProperties":false}]}`, `/oneOf/0/additionalProperties`},
		{"allOf branch", `{"type":"object","allOf":[{"unevaluatedProperties":false}]}`, `/allOf/0/unevaluatedProperties`},
		{"prefixItems", `{"type":"object","properties":{"t":{"type":"array","prefixItems":[{"type":"object","additionalProperties":false}]}}}`, `/properties/t/prefixItems/0/additionalProperties`},
		{"items array form", `{"type":"object","properties":{"t":{"type":"array","items":[{"additionalProperties":false}]}}}`, `/properties/t/items/0/additionalProperties`},
		{"additionalProperties object form", `{"type":"object","additionalProperties":{"type":"object","additionalProperties":false}}`, `/additionalProperties/additionalProperties`},
		{"patternProperties", `{"type":"object","patternProperties":{"^x":{"type":"object","unevaluatedProperties":false}}}`, `/patternProperties/^x/unevaluatedProperties`},
		{"pointer escaping", `{"type":"object","properties":{"a/b~c":{"additionalProperties":false}}}`, `/properties/a~1b~0c/additionalProperties`},
	}
	for _, tc := range closed {
		t.Run(tc.name, func(t *testing.T) {
			err := AssertOpenOutputSchema(json.RawMessage(tc.schema))
			if err == nil {
				t.Fatal("closed schema accepted")
			}
			if !strings.Contains(err.Error(), `"`+tc.pointer+`"`) {
				t.Fatalf("error %q does not name pointer %q", err, tc.pointer)
			}
		})
	}

	for _, bad := range []string{``, `{`, `[]`, `"object"`} {
		if err := AssertOpenOutputSchema(json.RawMessage(bad)); err == nil {
			t.Fatalf("AssertOpenOutputSchema(%q) = nil, want error", bad)
		}
	}
}

func TestMapToolError_TypedNilAiVisibilityErrorDoesNotPanic(t *testing.T) {
	var typedNil *aivis.AiVisibilityError
	var err error = typedNil

	var buf bytes.Buffer
	out := MapToolError("get_ai_visibility_tracker", err, newCapturingLogger(&buf))
	if !out.IsError {
		t.Fatalf("IsError = false, want true")
	}
	if got := errorCode(t, out); got != "internal_error" {
		t.Fatalf("code = %q, want %q", got, "internal_error")
	}
}

func TestIntegrationsURL_StdioFallbackIsAbsolute(t *testing.T) {
	pid := uuid.MustParse("6f1c2b3a-4d5e-4f60-8a7b-9c0d1e2f3a4b")
	const suffix = "/projects/6f1c2b3a-4d5e-4f60-8a7b-9c0d1e2f3a4b/integrations"
	cases := []struct {
		name     string
		ctx      context.Context
		fallback string
		want     string
	}{
		{"no caller and no fallback", context.Background(), "", "http://127.0.0.1:7810" + suffix},
		{"fallback base", context.Background(), "http://127.0.0.1:9911/", "http://127.0.0.1:9911" + suffix},
		{"caller base wins", WithCaller(context.Background(), CallerInfo{BaseURL: "http://127.0.0.1:7811/"}), "http://127.0.0.1:9911", "http://127.0.0.1:7811" + suffix},
		{"empty caller base uses fallback", WithCaller(context.Background(), CallerInfo{Source: "mcp_stdio"}), "http://127.0.0.1:9912", "http://127.0.0.1:9912" + suffix},
	}
	for _, tc := range cases {
		got := integrationsURL(tc.ctx, pid, tc.fallback)
		if got != tc.want {
			t.Errorf("%s: integrationsURL = %q, want %q", tc.name, got, tc.want)
		}
		if !strings.HasPrefix(got, "http://127.0.0.1:") {
			t.Errorf("%s: %q is not an absolute loopback URL", tc.name, got)
		}
	}
}

func TestMapToolError_FirstPartySentinels(t *testing.T) {
	quota := &google.APIError{Sentinel: domain.ErrQuotaExhausted, HTTPStatus: 429, RetryAfterSeconds: 120, Message: "Bearer ya29-SECRET quota"}
	out := MapToolError("get_search_console_performance", quota, nil)
	if code := errorCode(t, out); code != "quota_exhausted" {
		t.Fatalf("quota code = %q", code)
	}
	if got := structured(t, out)["retryAfterSeconds"]; got != 120 {
		t.Fatalf("retryAfterSeconds = %v, want 120", got)
	}
	cases := map[string]error{
		"transient_error":       &google.APIError{Sentinel: domain.ErrTransientUpstream, Timeout: true, Message: "Bearer ya29-SECRET"},
		"malformed_response":    &google.APIError{Sentinel: domain.ErrMalformedResponse, HTTPStatus: 200, Message: "Bearer ya29-SECRET"},
		"forbidden":             fmt.Errorf("%w: the connected account is not a verified user of this site", domain.ErrForbidden),
		"auth_config_missing":   domain.ErrAuthConfigMissing,
		"not_connected":         domain.ErrNotConnected,
		"property_not_selected": domain.ErrPropertyNotSelected,
		"requires_reconnect":    &google.APIError{Sentinel: domain.ErrRequiresReconnect, HTTPStatus: 401},
		"api_disabled":          &google.APIError{Sentinel: domain.ErrAPIDisabled, HTTPStatus: 403, API: "Search Console API"},
		"site_inaccessible":     &google.APIError{Sentinel: domain.ErrSiteInaccessible, HTTPStatus: 403},
		"property_inaccessible": &google.APIError{Sentinel: domain.ErrPropertyInaccessible, HTTPStatus: 403},
		"report_incompatible":   &google.APIError{Sentinel: domain.ErrReportIncompatible, HTTPStatus: 400},
	}
	for want, err := range cases {
		out := MapToolError("tool", err, nil)
		if code := errorCode(t, out); code != want {
			t.Errorf("%v: code = %q, want %q", err, code, want)
		}
		if strings.Contains(out.Text, "ya29-SECRET") || strings.Contains(out.Text, "domain:") {
			t.Errorf("%s: text leaks upstream detail: %q", want, out.Text)
		}
	}
}
