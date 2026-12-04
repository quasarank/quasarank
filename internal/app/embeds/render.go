package embeds

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// DataScriptOpen opens the non-executable JSON data block.
	DataScriptOpen = `<script id="quasarank-embed" type="application/json">`
	// UnavailableBody is the uniform 404 body for every unusable token.
	UnavailableBody = "This embed link is unavailable."
	// UnavailableCSP is the Content-Security-Policy of the uniform 404.
	UnavailableCSP = "default-src 'none'; frame-ancestors *"

	dataScriptClose = "</script>"
	// moduleTag is matched ASCII case-insensitively; the nonce goes before its ">".
	moduleTag  = `<script type="module">`
	nonceBytes = 16
)

// ErrModuleScriptMissing means the widget template has no <script type="module">
// tag to carry the nonce, so the page fails closed.
var ErrModuleScriptMissing = errors.New(`embeds: widget template has no <script type="module"> tag`)

// EncodeSafeInlineJSON marshals v with HTML escaping and then forces the
// 6-character ASCII escapes for <, >, &, U+2028 and U+2029, so the output can
// sit inside a <script> element without breaking out of it (spec 5.2 A.2).
// json.Marshal already escapes all five (D19); the explicit passes pin it.
func EncodeSafeInlineJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode embed json: %w", err)
	}
	b = bytes.ReplaceAll(b, []byte("<"), []byte(`\u003c`))
	b = bytes.ReplaceAll(b, []byte(">"), []byte(`\u003e`))
	b = bytes.ReplaceAll(b, []byte("&"), []byte(`\u0026`))
	b = bytes.ReplaceAll(b, []byte("\u2028"), []byte(`\u2028`))
	b = bytes.ReplaceAll(b, []byte("\u2029"), []byte(`\u2029`))
	return b, nil
}

// EmbedPageCSP returns the exact Content-Security-Policy of GET /e/{token}.
func EmbedPageCSP(nonce string) string {
	return "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; object-src 'none'; frame-ancestors *"
}

// Renderer splices the JSON data block and a fresh nonce into the widget
// template. Nothing else in the template is parsed or rewritten.
type Renderer struct {
	template []byte
	random   io.Reader
	moduleAt int // byte index of the first module tag, or -1
}

// NewRenderer copies template and locates its first <script type="module">
// tag once. A nil random falls back to crypto/rand.
func NewRenderer(template []byte, random io.Reader) *Renderer {
	if random == nil {
		random = rand.Reader
	}
	tpl := bytes.Clone(template)
	return &Renderer{template: tpl, random: random, moduleAt: indexASCIIFold(tpl, moduleTag)}
}

// Render returns the host page for cfg and the nonce it attached. The data
// block goes immediately before the first module tag, and only that tag gets
// nonce="...". A template without the tag returns ErrModuleScriptMissing.
func (r *Renderer) Render(cfg EmbedHostConfig) ([]byte, string, error) {
	if r.moduleAt < 0 {
		return nil, "", ErrModuleScriptMissing
	}
	if cfg.Config == nil {
		cfg.Config = map[string]any{}
	}
	data, err := EncodeSafeInlineJSON(cfg)
	if err != nil {
		return nil, "", err
	}
	raw := make([]byte, nonceBytes)
	if _, err := io.ReadFull(r.random, raw); err != nil {
		return nil, "", fmt.Errorf("embed nonce: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(raw)

	at := r.moduleAt
	closeAt := at + len(moduleTag) - 1 // index of the tag's ">"
	var out bytes.Buffer
	out.Grow(len(r.template) + len(DataScriptOpen) + len(data) + len(dataScriptClose) + len(nonce) + 10)
	out.Write(r.template[:at])
	out.WriteString(DataScriptOpen)
	out.Write(data)
	out.WriteString(dataScriptClose)
	out.Write(r.template[at:closeAt])
	out.WriteString(` nonce="` + nonce + `"`)
	out.Write(r.template[closeAt:])
	return out.Bytes(), nonce, nil
}

// indexASCIIFold returns the byte index of the first occurrence of the
// lowercase ASCII needle in s, matching ASCII letters case-insensitively and
// every other byte exactly, or -1. Folding only ASCII over the original bytes
// keeps the splice point exact for any non-ASCII content (the Task 2 sandbox
// splice technique).
func indexASCIIFold(s []byte, needle string) int {
	for i := 0; i+len(needle) <= len(s); i++ {
		if hasASCIIFoldAt(s, i, needle) {
			return i
		}
	}
	return -1
}

func hasASCIIFoldAt(s []byte, i int, needle string) bool {
	for j := 0; j < len(needle); j++ {
		c := s[i+j]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != needle[j] {
			return false
		}
	}
	return true
}
