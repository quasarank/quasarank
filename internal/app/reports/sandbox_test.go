package reports_test

import (
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/reports"
)

const wantCSPTail = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; object-src 'none'; frame-ancestors 'self'"

func TestSandboxConstants_Exact(t *testing.T) {
	const want = "allow-popups allow-popups-to-escape-sandbox"
	if reports.SandboxBaseTokens != want {
		t.Fatalf("SandboxBaseTokens = %q, want %q", reports.SandboxBaseTokens, want)
	}
	if reports.ReportIframeSandbox != want {
		t.Fatalf("ReportIframeSandbox = %q, want %q", reports.ReportIframeSandbox, want)
	}
	const wantScript = `addEventListener("load",()=>{for(const d of document.querySelectorAll("details"))d.open=true;setTimeout(()=>print(),150)})`
	if reports.PrintScript != wantScript {
		t.Fatalf("PrintScript = %q, want %q", reports.PrintScript, wantScript)
	}
	if reports.PrintScriptSHA256 != "uE0MLbgBgIu3I3pghlY0762kVHKlP7Udz5qzZNT7piw=" {
		t.Fatalf("PrintScriptSHA256 = %q", reports.PrintScriptSHA256)
	}
}

func TestReportCSP_TwoStatesExact(t *testing.T) {
	wantFalse := "sandbox allow-popups allow-popups-to-escape-sandbox; " + wantCSPTail
	wantTrue := "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox allow-modals; script-src 'sha256-uE0MLbgBgIu3I3pghlY0762kVHKlP7Udz5qzZNT7piw='; " + wantCSPTail

	if got := reports.ReportCSP(false); got != wantFalse {
		t.Fatalf("ReportCSP(false) =\n%q\nwant\n%q", got, wantFalse)
	}
	if got := reports.ReportCSP(true); got != wantTrue {
		t.Fatalf("ReportCSP(true) =\n%q\nwant\n%q", got, wantTrue)
	}
	for _, mode := range []bool{false, true} {
		csp := reports.ReportCSP(mode)
		if strings.Contains(csp, "allow-same-origin") {
			t.Fatalf("ReportCSP(%v) contains allow-same-origin: %q", mode, csp)
		}
		for _, want := range []string{"default-src 'none'", "img-src data:", "connect-src 'none'"} {
			if !strings.Contains(csp, want) {
				t.Fatalf("ReportCSP(%v) missing %q: %q", mode, want, csp)
			}
		}
	}
	nonPrint := reports.ReportCSP(false)
	for _, banned := range []string{"allow-scripts", "script-src", "allow-modals"} {
		if strings.Contains(nonPrint, banned) {
			t.Fatalf("ReportCSP(false) contains %q: %q", banned, nonPrint)
		}
	}
	for _, banned := range []string{"nonce-", "'unsafe-eval'", "allow-same-origin"} {
		if strings.Contains(reports.ReportCSP(true), banned) {
			t.Fatalf("ReportCSP(true) contains %q", banned)
		}
	}
}

func TestPrintScriptSHA256_Recomputed(t *testing.T) {
	sum := sha256.Sum256([]byte(reports.PrintScript))
	got := base64.StdEncoding.EncodeToString(sum[:])
	if got != reports.PrintScriptSHA256 {
		t.Fatalf("base64(sha256(PrintScript)) = %q, want %q", got, reports.PrintScriptSHA256)
	}
}

func TestInjectPrintScript_SpliceOrder(t *testing.T) {
	tag := "<script>" + reports.PrintScript + "</script>"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "last body wins over earlier body inside a comment, case-insensitive",
			in:   "<html><body><!-- </body> -->text</BODY></html>",
			want: "<html><body><!-- </body> -->text" + tag + "</BODY></html>",
		},
		{
			name: "mixed-case body tag",
			in:   "<html><body>x</BoDy>trailer</html>",
			want: "<html><body>x" + tag + "</BoDy>trailer</html>",
		},
		{
			name: "falls back to last html when no body close",
			in:   "<html><!-- </html> -->content</HTML>",
			want: "<html><!-- </html> -->content" + tag + "</HTML>",
		},
		{
			name: "appends when neither close tag exists",
			in:   "<p>fragment only",
			want: "<p>fragment only" + tag,
		},
		{
			name: "empty document appends",
			in:   "",
			want: tag,
		},
		{
			name: "partial tag text does not match",
			in:   "<p>a</bod",
			want: "<p>a</bod" + tag,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reports.InjectPrintScript(tc.in); got != tc.want {
				t.Fatalf("InjectPrintScript(%q) =\n%q\nwant\n%q", tc.in, got, tc.want)
			}
		})
	}
}

// Unicode lowercasing changes the byte length of some characters (U+0130
// lowercases from 2 to 3 bytes; U+1E9E lowercases from 3 to 2 bytes), so the
// splice point must be computed over the original bytes, not a lowered copy.
func TestInjectPrintScript_MultibyteCaseChangingPrefixIsByteSafe(t *testing.T) {
	tag := "<script>" + reports.PrintScript + "</script>"
	cases := []struct {
		name   string
		prefix string
		close  string
		suffix string
	}{
		{"dotted capital I before body", "<html><body>İİİ text ", "</body>", "</html>"},
		{"capital sharp s before body", "<html><body>ẞẞẞẞ text ", "</Body>", "</html>"},
		{"mixed before html fallback", "<html>İẞİ ÉΩ ", "</HTML>", "\n"},
		{"many dotted I shift lowered offsets far", "<body>" + strings.Repeat("İ", 64), "</body>", "</html>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.prefix + tc.close + tc.suffix
			want := tc.prefix + tag + tc.close + tc.suffix
			got := reports.InjectPrintScript(in)
			if got != want {
				t.Fatalf("InjectPrintScript(%q) =\n%q\nwant\n%q", in, got, want)
			}
			if strings.Replace(got, tag, "", 1) != in {
				t.Fatalf("removing the single injected tag does not restore the input bytes")
			}
		})
	}
}

func TestBuildDocumentResponse_HeadersAndDanglingTag(t *testing.T) {
	const payload = `<!doctype html><html><body><script>alert(1)</script><script src="https://evil.example/a" </body></html>`

	for _, mode := range []bool{false, true} {
		resp := reports.BuildDocumentResponse(payload, mode)
		wantHeaders := map[string]string{
			"Content-Type":               "text/html; charset=utf-8",
			"Content-Security-Policy":    reports.ReportCSP(mode),
			"Cross-Origin-Opener-Policy": "same-origin",
			"Referrer-Policy":            "no-referrer",
			"X-Content-Type-Options":     "nosniff",
			"Cache-Control":              "no-store",
			"X-Robots-Tag":               "noindex, nofollow",
		}
		if !maps.Equal(resp.Headers, wantHeaders) {
			t.Fatalf("print=%v headers =\n%v\nwant\n%v", mode, resp.Headers, wantHeaders)
		}
		for k := range resp.Headers {
			if strings.EqualFold(k, "Set-Cookie") {
				t.Fatalf("print=%v emitted Set-Cookie", mode)
			}
		}
	}

	printResp := reports.BuildDocumentResponse(payload, true)
	body := string(printResp.Body)
	if strings.Contains(body, "nonce=") {
		t.Fatalf("print body contains nonce=: %q", body)
	}
	if strings.Contains(body, "/report-widgets/v1.js") {
		t.Fatalf("print body references /report-widgets/v1.js: %q", body)
	}
	if n := strings.Count(body, "<script>"+reports.PrintScript); n != 1 {
		t.Fatalf("print body has %d attribute-free print scripts, want 1: %q", n, body)
	}
	tag := "<script>" + reports.PrintScript + "</script>"
	if strings.Replace(body, tag, "", 1) != payload {
		t.Fatalf("print body does not keep the stored bytes verbatim: %q", body)
	}
	wantPrint := `<!doctype html><html><body><script>alert(1)</script><script src="https://evil.example/a" ` + tag + `</body></html>`
	if body != wantPrint {
		t.Fatalf("print body =\n%q\nwant\n%q", body, wantPrint)
	}

	plain := reports.BuildDocumentResponse(payload, false)
	if string(plain.Body) != payload {
		t.Fatalf("non-print body is not byte-identical:\n%q\nwant\n%q", plain.Body, payload)
	}
	if csp := plain.Headers["Content-Security-Policy"]; strings.Contains(csp, "allow-scripts") || strings.Contains(csp, "script-src") {
		t.Fatalf("non-print CSP allows scripts: %q", csp)
	}
}

func TestBuildDocumentResponse_NoCloseTagsAppendsAtEnd(t *testing.T) {
	const payload = "<p>no closing tags at all"
	resp := reports.BuildDocumentResponse(payload, true)
	want := payload + "<script>" + reports.PrintScript + "</script>"
	if string(resp.Body) != want {
		t.Fatalf("body = %q, want %q", resp.Body, want)
	}
}

func TestBuildDocumentResponse_HeadersAreIndependentCopies(t *testing.T) {
	a := reports.BuildDocumentResponse("<html></html>", false)
	a.Headers["Content-Security-Policy"] = "tampered"
	b := reports.BuildDocumentResponse("<html></html>", false)
	if b.Headers["Content-Security-Policy"] != reports.ReportCSP(false) {
		t.Fatalf("header map is shared across responses")
	}
}
