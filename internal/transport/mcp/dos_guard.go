package mcptransport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// MaxToolInputElements caps the JSON elements of one tool input (OpenSEO maxToolInputElements).
	MaxToolInputElements = 20_000
	// MaxToolInputDepth caps container nesting of one tool input.
	MaxToolInputDepth = 64
	// MaxHTTPMCPBodyBytes is the hard HTTP body ceiling before JSON parsing (10 MiB).
	MaxHTTPMCPBodyBytes = 10 << 20
)

// InputLimitError reports that a tool input exceeded a DoS guard limit.
type InputLimitError struct {
	Kind  string // "elements" | "depth"
	Limit int
}

func (e *InputLimitError) Error() string {
	return fmt.Sprintf("mcptransport: tool input exceeds the %s limit of %d", e.Kind, e.Limit)
}

// ErrMalformedJSON reports tool input that is not one well-formed JSON value.
var ErrMalformedJSON = errors.New("mcptransport: malformed JSON")

// containerFrame tracks one open JSON container while streaming tokens.
type containerFrame struct {
	object    bool
	expectKey bool // the next string token in this object is a key
}

// CountAndCheckJSONElements walks raw JSON using encoding/json.Decoder token
// streaming (zero full-AST allocation) and fails fast as soon as total
// elements exceed maxElements or container nesting exceeds maxDepth.
//
// Every object, array, and scalar counts as 1 element; object keys do not
// count. Empty or whitespace-only input counts as 0 elements (treated as {}).
// Syntax errors and trailing data return ErrMalformedJSON.
func CountAndCheckJSONElements(raw json.RawMessage, maxElements, maxDepth int) (int, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var stack []containerFrame
	count := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return count, ErrMalformedJSON
		}
		if delim, ok := tok.(json.Delim); ok && (delim == '}' || delim == ']') {
			stack = stack[:len(stack)-1]
		} else {
			if _, isKey := tok.(string); isKey && len(stack) > 0 && stack[len(stack)-1].expectKey {
				stack[len(stack)-1].expectKey = false
				continue
			}
			count++
			if count > maxElements {
				return count, &InputLimitError{Kind: "elements", Limit: maxElements}
			}
			if len(stack) > 0 && stack[len(stack)-1].object {
				stack[len(stack)-1].expectKey = true
			}
			if ok && (delim == '{' || delim == '[') {
				stack = append(stack, containerFrame{object: delim == '{', expectKey: delim == '{'})
				if len(stack) > maxDepth {
					return count, &InputLimitError{Kind: "depth", Limit: maxDepth}
				}
			}
		}
		if len(stack) == 0 {
			break
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		return count, ErrMalformedJSON
	}
	return count, nil
}
