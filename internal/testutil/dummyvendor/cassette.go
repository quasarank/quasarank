// Package dummyvendor is a loopback contract server for vendor HTTP clients.
// It replays synthetic golden cassettes stored at
// testdata/golden/<vendor>/<name>.json, verifies each request against the
// cassette's request contract, injects connection faults, and counts
// positive (2xx) calls per route so tests can assert a call budget.
package dummyvendor

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"testing"
)

//go:embed testdata/golden
var golden embed.FS

const goldenRoot = "testdata/golden"

// Cassette is one scripted vendor exchange: the request contract the client
// must satisfy and the response the server replays.
type Cassette struct {
	Vendor     string       `json:"vendor"`
	Name       string       `json:"name"`
	Provenance string       `json:"provenance"`
	Request    RequestSpec  `json:"request"`
	Response   ResponseSpec `json:"response"`
}

// RequestSpec is the request contract a cassette enforces.
type RequestSpec struct {
	Method     string            `json:"method"`
	Path       string            `json:"path"`                  // exact r.URL.Path
	Query      []string          `json:"query,omitempty"`       // keys that must be present AND non-empty
	Headers    map[string]string `json:"headers,omitempty"`     // exact; value ending in "*" = prefix match; "*" alone = present
	JSONFields []string          `json:"json_fields,omitempty"` // dotted paths that must exist; numeric segments index arrays
}

// ResponseSpec is the response a cassette replays.
type ResponseSpec struct {
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     json.RawMessage   `json:"body,omitempty"`      // written verbatim
	BodyText *string           `json:"body_text,omitempty"` // raw text for malformed payloads
}

// Parse decodes and validates one cassette. Unknown fields, trailing data,
// empty vendor/name/provenance/method/path, a status outside 100..599, and
// setting both body and body_text are rejected.
func Parse(data []byte) (Cassette, error) {
	var c Cassette
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Cassette{}, fmt.Errorf("dummyvendor: parse cassette: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Cassette{}, errors.New("dummyvendor: parse cassette: trailing data after the cassette object")
	}
	if bytes.Equal(bytes.TrimSpace(c.Response.Body), []byte("null")) {
		c.Response.Body = nil
	}
	required := []struct{ field, value string }{
		{"vendor", c.Vendor},
		{"name", c.Name},
		{"provenance", c.Provenance},
		{"request.method", c.Request.Method},
		{"request.path", c.Request.Path},
	}
	for _, r := range required {
		if strings.TrimSpace(r.value) == "" {
			return Cassette{}, fmt.Errorf("dummyvendor: parse cassette: %s is empty", r.field)
		}
	}
	if c.Response.Status < 100 || c.Response.Status > 599 {
		return Cassette{}, fmt.Errorf("dummyvendor: parse cassette %s/%s: response.status %d outside 100..599", c.Vendor, c.Name, c.Response.Status)
	}
	if len(c.Response.Body) > 0 && c.Response.BodyText != nil {
		return Cassette{}, fmt.Errorf("dummyvendor: parse cassette %s/%s: set at most one of response.body and response.body_text", c.Vendor, c.Name)
	}
	return c, nil
}

// Load parses the embedded cassette testdata/golden/<vendor>/<name>.json and
// fails the test unless its vendor and name match that path.
func Load(t testing.TB, vendor, name string) Cassette {
	t.Helper()
	p := path.Join(goldenRoot, vendor, name+".json")
	data, err := golden.ReadFile(p)
	if err != nil {
		t.Fatalf("dummyvendor: load cassette %s/%s: %v", vendor, name, err)
	}
	c, err := Parse(data)
	if err != nil {
		t.Fatalf("dummyvendor: load cassette %s/%s: %v", vendor, name, err)
	}
	if c.Vendor != vendor || c.Name != name {
		t.Fatalf("dummyvendor: load cassette %s/%s: file declares %s/%s", vendor, name, c.Vendor, c.Name)
	}
	return c
}

// Names returns the sorted cassette names (file stems) embedded for vendor.
func Names(t testing.TB, vendor string) []string {
	t.Helper()
	entries, err := fs.ReadDir(golden, path.Join(goldenRoot, vendor))
	if err != nil {
		t.Fatalf("dummyvendor: list cassettes for %s: %v", vendor, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".json" {
			continue
		}
		names = append(names, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(names)
	return names
}
