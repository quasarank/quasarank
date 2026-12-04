package embeds_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
)

const renderTemplate = `<!doctype html><html><head></head><body><div id="widget-root"></div><script type="module">boot()</script></body></html>`

var nonceShape = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)

func TestEncodeSafeInlineJSON_SixCharEscapes(t *testing.T) {
	title := "</script><script>alert(1)</script>&\u2028\u2029"
	out, err := embeds.EncodeSafeInlineJSON(map[string]any{"title": title})
	if err != nil {
		t.Fatalf("EncodeSafeInlineJSON: %v", err)
	}
	want := `\u003c/script\u003e\u003cscript\u003ealert(1)\u003c/script\u003e\u0026\u2028\u2029`
	if !strings.Contains(string(out), want) {
		t.Fatalf("encoded = %s, want it to contain %s", out, want)
	}
	for _, raw := range []string{"<", ">", "&", "\u2028", "\u2029"} {
		if strings.Contains(string(out), raw) {
			t.Fatalf("encoded output contains raw %q: %s", raw, out)
		}
	}
	var back map[string]string
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}
	if back["title"] != title {
		t.Fatalf("round-trip title = %q, want %q", back["title"], title)
	}
}

func TestRenderer_DataBlockNonceAndFailClosed(t *testing.T) {
	const token = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	svc := embeds.NewService(embeds.ServiceDeps{
		Repo:     newFakeRepo(),
		Projects: &fakeProjects{},
		Now:      func() time.Time { return fixedStart },
	})
	cfg := svc.HostConfig(embeds.Embed{
		ID:         uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		ProjectID:  uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		WidgetType: embeds.WidgetRankOverview,
		Title:      "Client Rank Overview",
		Config:     map[string]any{"device": "mobile"},
	}, token)

	r := embeds.NewRenderer([]byte(renderTemplate), rand.Reader)
	body, nonce, err := r.Render(cfg)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !nonceShape.MatchString(nonce) {
		t.Fatalf("nonce %q is not 22 raw-URL base64 characters", nonce)
	}
	data, err := embeds.EncodeSafeInlineJSON(cfg)
	if err != nil {
		t.Fatalf("EncodeSafeInlineJSON: %v", err)
	}
	wantBlock := embeds.DataScriptOpen + string(data) + `</script><script type="module" nonce="` + nonce + `">`
	s := string(body)
	if !strings.Contains(s, wantBlock) {
		t.Fatalf("body = %s\nwant it to contain %s", s, wantBlock)
	}
	if n := strings.Count(s, "nonce="); n != 1 {
		t.Fatalf("body has %d nonce= attributes, want 1", n)
	}
	if !strings.HasPrefix(s, `<!doctype html><html><head></head><body><div id="widget-root"></div>`+embeds.DataScriptOpen) {
		t.Fatalf("template prefix rewritten: %s", s)
	}
	if !strings.HasSuffix(s, `nonce="`+nonce+`">boot()</script></body></html>`) {
		t.Fatalf("template suffix rewritten: %s", s)
	}
	for _, want := range []string{`"mode":"embed"`, `"read_only":true`, `"data_url":"/e/` + token + `/data"`, `"token":"` + token + `"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("data block missing %s: %s", want, s)
		}
	}
	if strings.Contains(s, "LAB_") {
		t.Fatalf("body contains a legacy LAB_ global: %s", s)
	}

	wantCSP := "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; object-src 'none'; frame-ancestors *"
	if got := embeds.EmbedPageCSP(nonce); got != wantCSP {
		t.Fatalf("EmbedPageCSP = %q, want %q", got, wantCSP)
	}

	_, nonce2, err := r.Render(cfg)
	if err != nil || nonce2 == nonce {
		t.Fatalf("second Render nonce = %q (%v), want a fresh nonce", nonce2, err)
	}

	// Only the first module tag is nonced, matched ASCII case-insensitively.
	upper := `<html><body><SCRIPT TYPE="module">a()</SCRIPT><script type="module">b()</script></body></html>`
	body, nonce, err = embeds.NewRenderer([]byte(upper), rand.Reader).Render(cfg)
	if err != nil {
		t.Fatalf("Render(upper): %v", err)
	}
	if !strings.Contains(string(body), `</script><SCRIPT TYPE="module" nonce="`+nonce+`">a()</SCRIPT><script type="module">b()</script>`) {
		t.Fatalf("upper-case module tag not nonced in place: %s", body)
	}

	// The title is escaped inside the block.
	cfg.Title = "</script><script>alert(1)</script>"
	body, _, err = r.Render(cfg)
	if err != nil {
		t.Fatalf("Render(hostile title): %v", err)
	}
	if strings.Count(string(body), "</script>") != 2 {
		t.Fatalf("hostile title broke out of the data block: %s", body)
	}

	for _, tpl := range []string{
		`<!doctype html><html><body><script>boot()</script></body></html>`,
		`<!doctype html><html><body><script type="text/javascript">boot()</script></body></html>`,
		``,
	} {
		_, _, err := embeds.NewRenderer([]byte(tpl), rand.Reader).Render(cfg)
		if !errors.Is(err, embeds.ErrModuleScriptMissing) {
			t.Fatalf("Render(%q) err = %v, want ErrModuleScriptMissing", tpl, err)
		}
	}
}

func TestRenderer_UnavailableConstants(t *testing.T) {
	if embeds.DataScriptOpen != `<script id="quasarank-embed" type="application/json">` {
		t.Fatalf("DataScriptOpen = %q", embeds.DataScriptOpen)
	}
	if embeds.UnavailableBody != "This embed link is unavailable." {
		t.Fatalf("UnavailableBody = %q", embeds.UnavailableBody)
	}
	if embeds.UnavailableCSP != "default-src 'none'; frame-ancestors *" {
		t.Fatalf("UnavailableCSP = %q", embeds.UnavailableCSP)
	}
	if embeds.MaxConfigJSONBytes != 262_144 || embeds.DefaultRateLimit != 60 || embeds.DefaultRateWindow.Seconds() != 60 {
		t.Fatalf("limits = %d, %d, %s", embeds.MaxConfigJSONBytes, embeds.DefaultRateLimit, embeds.DefaultRateWindow)
	}
}
