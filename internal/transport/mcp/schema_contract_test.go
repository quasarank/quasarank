package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
)

const draft202012 = "https://json-schema.org/draft/2020-12/schema"

// schemaCase is one boundary input for assertSchemaAgreement.
type schemaCase struct {
	Name  string
	Args  string
	Valid bool
}

// resolveDraft202012 parses raw as a JSON Schema and resolves it, failing the
// test unless it declares and resolves as Draft 2020-12.
func resolveDraft202012(t *testing.T, label string, raw json.RawMessage) *jsonschema.Resolved {
	t.Helper()
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("%s: schema does not parse: %v", label, err)
	}
	if s.Schema != draft202012 {
		t.Fatalf("%s: $schema = %q, want %q", label, s.Schema, draft202012)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		t.Fatalf("%s: schema does not resolve: %v", label, err)
	}
	return resolved
}

// isInputValidation reports whether a registry result is the input_validation
// error envelope. Any other outcome, including domain errors such as
// not_found, counts as accepted by the Go validators.
func isInputValidation(t *testing.T, out ToolOutput, err error) bool {
	t.Helper()
	if err != nil {
		t.Fatalf("Invoke returned a protocol error: %v", err)
	}
	if !out.IsError {
		return false
	}
	m, ok := out.StructuredContent.(map[string]any)
	return ok && m["code"] == "input_validation"
}

// assertSchemaAgreement proves that the published canonical InputSchema of
// tool and the registry's runtime Go validation agree on every case.
func assertSchemaAgreement(t *testing.T, reg *Registry, tool string, cases []schemaCase) {
	t.Helper()
	def := findDef(t, reg.List(ListOptions{IncludeWidgets: true}), tool)
	resolved := resolveDraft202012(t, tool+" input schema", def.InputSchema)
	for _, tc := range cases {
		raw := strings.TrimSpace(tc.Args)
		if raw == "" {
			raw = "{}"
		}
		var instance any
		schemaValid := false
		if err := json.Unmarshal([]byte(raw), &instance); err == nil {
			schemaValid = resolved.Validate(instance) == nil
		}
		if schemaValid != tc.Valid {
			t.Errorf("%s/%s: JSON Schema valid = %v, want %v (args %s)", tool, tc.Name, schemaValid, tc.Valid, tc.Args)
		}
		out, err := reg.Invoke(context.Background(), tool, json.RawMessage(tc.Args))
		goValid := !isInputValidation(t, out, err)
		if goValid != tc.Valid {
			t.Errorf("%s/%s: Go validators accepted = %v, want %v (args %s, text %q)", tool, tc.Name, goValid, tc.Valid, tc.Args, out.Text)
		}
	}
}

func TestSchemaAgreement_DecodeArgsSelfTest(t *testing.T) {
	def := fakeDef("list_site_audits", "site_audit")
	def.InputSchema = ObjectSchema(map[string]any{
		"name":  map[string]any{"type": "string"},
		"count": map[string]any{"type": "integer"},
		"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	})
	def.Handler = func(_ context.Context, args json.RawMessage) (ToolOutput, error) {
		var in struct {
			Name  string   `json:"name"`
			Count int      `json:"count"`
			Tags  []string `json:"tags"`
		}
		if err := DecodeArgs(args, &in); err != nil {
			return ToolOutput{}, err
		}
		return ToolOutput{Text: "ok"}, nil
	}
	reg := mustRegistry(t, nil, def)
	assertSchemaAgreement(t, reg, "list_site_audits", []schemaCase{
		{Name: "empty args", Args: "", Valid: true},
		{Name: "whitespace args", Args: "  ", Valid: true},
		{Name: "empty object", Args: `{}`, Valid: true},
		{Name: "all fields", Args: `{"name":"a","count":3,"tags":["x"]}`, Valid: true},
		{Name: "wrong string type", Args: `{"name":1}`, Valid: false},
		{Name: "wrong integer type", Args: `{"count":"x"}`, Valid: false},
		{Name: "fractional integer", Args: `{"count":1.5}`, Valid: false},
		{Name: "wrong item type", Args: `{"tags":[1]}`, Valid: false},
		{Name: "unknown key", Args: `{"extra":1}`, Valid: false},
		{Name: "case-variant key", Args: `{"COUNT":1}`, Valid: false},
		{Name: "case-variant key mixed with exact", Args: `{"name":"a","Name":"b"}`, Valid: false},
		{Name: "array root", Args: `[]`, Valid: false},
		{Name: "string root", Args: `"x"`, Valid: false},
		{Name: "null root", Args: `null`, Valid: false},
	})
}

func TestSchemas_BuildersAndProperties(t *testing.T) {
	in := schemaObject(t, ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId"))
	if in["$schema"] != draft202012 || in["type"] != "object" || in["additionalProperties"] != false {
		t.Fatalf("ObjectSchema = %v", in)
	}
	if !reflect.DeepEqual(in["required"], []any{"projectId"}) {
		t.Fatalf("ObjectSchema required = %v", in["required"])
	}
	if _, ok := schemaObject(t, ObjectSchema(nil))["required"]; ok {
		t.Fatal("ObjectSchema without required names must omit the required key")
	}
	if props, ok := schemaObject(t, ObjectSchema(nil))["properties"].(map[string]any); !ok || len(props) != 0 {
		t.Fatal("ObjectSchema(nil) must emit an empty properties object")
	}

	out := schemaObject(t, OpenObjectSchema(map[string]any{"ok": map[string]any{"type": "boolean"}}))
	if out["$schema"] != draft202012 || out["type"] != "object" {
		t.Fatalf("OpenObjectSchema = %v", out)
	}
	if _, ok := out["additionalProperties"]; ok {
		t.Fatal("OpenObjectSchema must omit additionalProperties")
	}
	if err := AssertOpenOutputSchema(OpenObjectSchema(nil)); err != nil {
		t.Fatalf("OpenObjectSchema fails the open-schema check: %v", err)
	}

	wantProject := map[string]any{"type": "string", "pattern": UUIDPattern,
		"description": "Required. The Quasarank project ID to scope this call to. Get one from list_projects."}
	if got := ProjectIDProperty(); !reflect.DeepEqual(got, wantProject) {
		t.Fatalf("ProjectIDProperty = %v", got)
	}
	wantAudit := map[string]any{"type": "string", "pattern": UUIDPattern,
		"description": "Required. Exact audit ID from run_site_audit or list_site_audits."}
	if got := AuditIDProperty(); !reflect.DeepEqual(got, wantAudit) {
		t.Fatalf("AuditIDProperty = %v", got)
	}
	ProjectIDProperty()["type"] = "mutated"
	if ProjectIDProperty()["type"] != "string" {
		t.Fatal("ProjectIDProperty must return a fresh map")
	}

	resolveDraft202012(t, "ObjectSchema", ObjectSchema(map[string]any{"projectId": ProjectIDProperty(), "auditId": AuditIDProperty()}, "projectId", "auditId"))
	resolveDraft202012(t, "OpenObjectSchema", OpenObjectSchema(map[string]any{"rows": map[string]any{"type": "array"}}))
}

func TestSchemas_InputIssuesAndDecodeArgs(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "root",
		"root":              "root",
		"name":              "name",
		"updates.3.section": "updates.*.section",
		"a.10.b.0":          "a.*.b.*",
		"updates.*":         "updates.*",
	} {
		if got := CollapsePath(in); got != want {
			t.Fatalf("CollapsePath(%q) = %q, want %q", in, got, want)
		}
	}

	var issues InputIssues
	if issues.Err() != nil {
		t.Fatal("empty InputIssues.Err() != nil")
	}
	issues.Add("updates.0.section", "must be a canonical section key")
	issues.Add("updates.4.section", "must be a canonical section key")
	issues.Add("name", "required")
	issues.Add("updates.1.section", "too long")
	err := issues.Err()
	var inputErr *InputError
	if !errors.As(err, &inputErr) {
		t.Fatalf("Err() = %T, want *InputError", err)
	}
	if want := []string{"updates.*.section", "name", "updates.*.section"}; !slices.Equal(inputErr.Fields, want) {
		t.Fatalf("Fields = %v, want %v", inputErr.Fields, want)
	}
	if want := []string{"must be a canonical section key", "required", "too long"}; !slices.Equal(inputErr.Reasons, want) {
		t.Fatalf("Reasons = %v, want %v", inputErr.Reasons, want)
	}
	if msg := inputErr.Error(); !strings.Contains(msg, "updates.*.section") {
		t.Fatalf("Error() = %q", msg)
	}

	type nested struct {
		Section string `json:"section"`
	}
	type args struct {
		Name    string   `json:"name"`
		Count   int      `json:"count"`
		Updates []nested `json:"updates"`
	}
	decodeCases := []struct {
		raw    string
		field  string
		reason string
	}{
		{`{"nope":1}`, "root", "unknown field"},
		{`{"updates":[{"section":"a","zz":1}]}`, "root", "unknown field"},
		{`{"count":"x"}`, "count", "wrong type"},
		// encoding/json omits array indices from UnmarshalTypeError.Field.
		{`{"updates":[{"section":"a"},{"section":7}]}`, "updates.section", "wrong type"},
		{`[]`, "root", "must be a JSON object"},
		{`null`, "root", "must be a JSON object"},
		{`"x"`, "root", "must be a JSON object"},
		{`{"name":`, "root", "malformed JSON"},
		{`{"name":"a"} {}`, "root", "malformed JSON"},
	}
	for _, tc := range decodeCases {
		var dst args
		err := DecodeArgs(json.RawMessage(tc.raw), &dst)
		var ie *InputError
		if !errors.As(err, &ie) {
			t.Fatalf("DecodeArgs(%s) = %v, want *InputError", tc.raw, err)
		}
		if !slices.Equal(ie.Fields, []string{tc.field}) || !slices.Equal(ie.Reasons, []string{tc.reason}) {
			t.Fatalf("DecodeArgs(%s) = %v/%v, want [%s]/[%s]", tc.raw, ie.Fields, ie.Reasons, tc.field, tc.reason)
		}
	}
	for _, raw := range []string{``, ` `, `{}`, `{"name":"a","count":2,"updates":[{"section":"s"}]}`} {
		var dst args
		if err := DecodeArgs(json.RawMessage(raw), &dst); err != nil {
			t.Fatalf("DecodeArgs(%q) = %v, want nil", raw, err)
		}
	}

	t.Run("keys must match json tags exactly", func(t *testing.T) {
		type Embedded struct {
			Shared string `json:"shared"`
		}
		type strict struct {
			Embedded
			Count   int               `json:"count"`
			Plain   string            // untagged: the Go field name is the key
			Opt     string            `json:",omitempty"`
			Skip    string            `json:"-"`
			Updates []nested          `json:"updates"`
			Ptr     *nested           `json:"ptr"`
			Labels  map[string]nested `json:"labels"`
			ID      uuid.UUID         `json:"id"`
			Raw     json.RawMessage   `json:"raw"`
			Any     any               `json:"any"`
			hidden  string            // unexported fields are never keys
		}
		_ = strict{}.hidden
		rejected := []string{
			`{"COUNT":1}`,
			`{"Count":1}`,
			`{"count":1,"Count":2}`,
			`{"plain":"x"}`,
			`{"opt":"x"}`,
			`{"Skip":"x"}`,
			`{"-":"x"}`,
			`{"hidden":"x"}`,
			`{"SHARED":"x"}`,
			`{"Embedded":{"shared":"x"}}`,
			`{"updates":[{"section":"a"},{"Section":"b"}]}`,
			`{"ptr":{"SECTION":"a"}}`,
			`{"labels":{"k":{"Section":"a"}}}`,
		}
		for _, raw := range rejected {
			var dst strict
			err := DecodeArgs(json.RawMessage(raw), &dst)
			var ie *InputError
			if !errors.As(err, &ie) || !slices.Equal(ie.Fields, []string{"root"}) || !slices.Equal(ie.Reasons, []string{"unknown field"}) {
				t.Fatalf("DecodeArgs(%s) = %v, want root/unknown field", raw, err)
			}
		}
		accepted := `{"count":1,"Plain":"p","Opt":"o","shared":"s","updates":[{"section":"a"}],"ptr":{"section":"b"},` +
			`"labels":{"K":{"section":"c"}},"id":"6f1c2a8e-3b4d-4e5f-8a9b-0c1d2e3f4a5b","raw":{"Any":{"KEY":1}},"any":{"Whatever":[1]}}`
		var dst strict
		if err := DecodeArgs(json.RawMessage(accepted), &dst); err != nil {
			t.Fatalf("DecodeArgs(accepted) = %v", err)
		}
		if dst.Count != 1 || dst.Plain != "p" || dst.Opt != "o" || dst.Shared != "s" || dst.Ptr.Section != "b" || dst.Labels["K"].Section != "c" {
			t.Fatalf("DecodeArgs(accepted) decoded %+v", dst)
		}
		var exact struct {
			Count int `json:"count"`
		}
		if err := DecodeArgs(json.RawMessage(`{"count":1}`), &exact); err != nil || exact.Count != 1 {
			t.Fatalf("DecodeArgs exact = (%+v, %v)", exact, err)
		}
	})

	var uuidIssues InputIssues
	good := "6F1C2A8E-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	if got := ParseUUIDArg(&uuidIssues, "projectId", good); got != uuid.MustParse(good) || uuidIssues.Err() != nil {
		t.Fatalf("ParseUUIDArg(good) = %v, %v", got, uuidIssues.Err())
	}
	for _, bad := range []string{"", "not-a-uuid", "6f1c2a8e3b4d4e5f8a9b0c1d2e3f4a5b", "{6f1c2a8e-3b4d-4e5f-8a9b-0c1d2e3f4a5b}", "urn:uuid:6f1c2a8e-3b4d-4e5f-8a9b-0c1d2e3f4a5b"} {
		var issues InputIssues
		if got := ParseUUIDArg(&issues, "updates.2.removeResearchLog.0", bad); got != uuid.Nil {
			t.Fatalf("ParseUUIDArg(%q) = %v, want Nil", bad, got)
		}
		var ie *InputError
		if !errors.As(issues.Err(), &ie) || !slices.Equal(ie.Fields, []string{"updates.*.removeResearchLog.*"}) {
			t.Fatalf("ParseUUIDArg(%q) issues = %v", bad, issues.Err())
		}
	}
}
