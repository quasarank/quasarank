package mcptransport

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// jsonSchemaDraft202012 is the $schema URI every published tool schema declares.
const jsonSchemaDraft202012 = "https://json-schema.org/draft/2020-12/schema"

// UUIDPattern is the JSON Schema pattern for canonical hyphenated UUID strings.
const UUIDPattern = "^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"

var uuidPattern = regexp.MustCompile(UUIDPattern)

// InputError reports rejected tool arguments as collapsed field paths with
// fixed reason strings. It never carries argument values.
type InputError struct {
	Fields  []string
	Reasons []string
}

func (e *InputError) Error() string {
	return "mcptransport: invalid tool input at " + strings.Join(e.Fields, ", ")
}

// InputIssues collects ordered, de-duplicated (path, reason) pairs.
type InputIssues struct {
	fields  []string
	reasons []string
}

// Add records reason at path. Literal indices in path are collapsed
// ("updates.3.section" -> "updates.*.section"); repeated pairs are dropped.
func (v *InputIssues) Add(path, reason string) {
	path = CollapsePath(path)
	for i := range v.fields {
		if v.fields[i] == path && v.reasons[i] == reason {
			return
		}
	}
	v.fields = append(v.fields, path)
	v.reasons = append(v.reasons, reason)
}

// Err returns nil when no issue was added, else an *InputError.
func (v *InputIssues) Err() error {
	if len(v.fields) == 0 {
		return nil
	}
	return &InputError{
		Fields:  append([]string(nil), v.fields...),
		Reasons: append([]string(nil), v.reasons...),
	}
}

// CollapsePath replaces every all-digit segment of a dotted path with "*".
// The empty path is "root".
func CollapsePath(path string) string {
	if path == "" {
		return "root"
	}
	segments := strings.Split(path, ".")
	for i, s := range segments {
		if s != "" && strings.Trim(s, "0123456789") == "" {
			segments[i] = "*"
		}
	}
	return strings.Join(segments, ".")
}

// rootInputError is a single-issue *InputError at the root path.
func rootInputError(reason string) error {
	return &InputError{Fields: []string{"root"}, Reasons: []string{reason}}
}

// DecodeArgs strictly decodes a JSON object into dst with unknown fields
// disallowed. Empty or whitespace-only args decode as {}. Rejections are
// returned as *InputError with fixed reasons that never echo keys or values.
func DecodeArgs(args json.RawMessage, dst any) error {
	raw := bytes.TrimSpace(args)
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if raw[0] != '{' {
		return rootInputError("must be a JSON object")
	}
	if t := reflect.TypeOf(dst); t != nil && !hasExactKeys(raw, t) {
		return rootInputError("unknown field")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return decodeInputError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return rootInputError("malformed JSON")
	}
	return nil
}

func decodeInputError(err error) error {
	var typeErr *json.UnmarshalTypeError
	var syntaxErr *json.SyntaxError
	var invalidErr *json.InvalidUnmarshalError
	switch {
	case errors.As(err, &invalidErr):
		return err // programmer error: dst is not a non-nil pointer
	case errors.As(err, &typeErr):
		return &InputError{Fields: []string{CollapsePath(typeErr.Field)}, Reasons: []string{"wrong type"}}
	case errors.As(err, &syntaxErr), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return rootInputError("malformed JSON")
	default:
		return rootInputError(inputReasonFallback)
	}
}

var (
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// hasExactKeys reports whether every object key in raw that decodes into a
// struct of t (at any depth, through pointers, slices, arrays, and map values)
// is an exact, case-sensitive json field name of that struct. encoding/json
// alone matches keys case-insensitively, which would let "projectid" or
// "COUNT" bypass closed schemas. Values that do not match t's shape are left
// to the decoder, which reports them as type or syntax errors.
func hasExactKeys(raw json.RawMessage, t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if decodesItself(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return true
		}
		fields := jsonFieldTypes(t)
		for key, value := range obj {
			ft, ok := fields[key]
			if !ok || !hasExactKeys(value, ft) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return true
		}
		for _, item := range items {
			if !hasExactKeys(item, t.Elem()) {
				return false
			}
		}
	case reflect.Map:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return true
		}
		for _, value := range obj {
			if !hasExactKeys(value, t.Elem()) {
				return false
			}
		}
	}
	return true
}

// decodesItself reports whether t (or *t) implements custom JSON or text
// decoding, so its keys are not encoding/json struct fields.
func decodesItself(t reflect.Type) bool {
	pt := reflect.PointerTo(t)
	return t.Implements(jsonUnmarshalerType) || pt.Implements(jsonUnmarshalerType) ||
		t.Implements(textUnmarshalerType) || pt.Implements(textUnmarshalerType)
}

// jsonFieldTypes maps each json key of struct t to its field type, following
// encoding/json naming: the tag name, else the Go field name; "-" is skipped;
// untagged embedded structs promote their fields, which outer fields shadow.
func jsonFieldTypes(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, t.NumField())
	var promoted []map[string]reflect.Type
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			et := f.Type
			if et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				promoted = append(promoted, jsonFieldTypes(et))
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	for _, inner := range promoted {
		for name, ft := range inner {
			if _, shadowed := fields[name]; !shadowed {
				fields[name] = ft
			}
		}
	}
	return fields
}

// ObjectSchema returns a closed Draft 2020-12 input object schema.
func ObjectSchema(properties map[string]any, required ...string) json.RawMessage {
	schema := baseObjectSchema(properties)
	schema["additionalProperties"] = false
	if len(required) > 0 {
		schema["required"] = required
	}
	return mustMarshalSchema(schema)
}

// OpenObjectSchema returns an open Draft 2020-12 output object schema: it has
// no additionalProperties key, so clients accept additive fields.
func OpenObjectSchema(properties map[string]any) json.RawMessage {
	return mustMarshalSchema(baseObjectSchema(properties))
}

func baseObjectSchema(properties map[string]any) map[string]any {
	if properties == nil {
		properties = map[string]any{}
	}
	return map[string]any{
		"$schema":    jsonSchemaDraft202012,
		"type":       "object",
		"properties": properties,
	}
}

// mustMarshalSchema panics on unserializable schema fragments, which are
// static programmer-defined values.
func mustMarshalSchema(schema map[string]any) json.RawMessage {
	b, err := json.Marshal(schema)
	if err != nil {
		panic("mcptransport: schema is not JSON-serializable: " + err.Error())
	}
	return b
}

// ProjectIDProperty returns a fresh projectId property schema.
func ProjectIDProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"pattern":     UUIDPattern,
		"description": "Required. The Quasarank project ID to scope this call to. Get one from list_projects.",
	}
}

// AuditIDProperty returns a fresh auditId property schema.
func AuditIDProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"pattern":     UUIDPattern,
		"description": "Required. Exact audit ID from run_site_audit or list_site_audits.",
	}
}

// ParseUUIDArg parses raw as a canonical hyphenated UUID (UUIDPattern). On
// failure it adds an issue at path and returns uuid.Nil.
func ParseUUIDArg(issues *InputIssues, path, raw string) uuid.UUID {
	if raw == "" {
		issues.Add(path, "required")
		return uuid.Nil
	}
	if !uuidPattern.MatchString(raw) {
		issues.Add(path, "must be a UUID")
		return uuid.Nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		issues.Add(path, "must be a UUID")
		return uuid.Nil
	}
	return id
}
