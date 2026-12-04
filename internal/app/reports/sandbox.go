// Package reports owns stored HTML reports and the opaque-origin sandbox that
// serves them. Stored report HTML is untrusted: it is never parsed, sanitized
// or rewritten, and the only change ever made to it is the attribute-free,
// hash-authorized print script in print mode.
package reports

const (
	// SandboxBaseTokens are the CSP sandbox tokens shared by both report states.
	SandboxBaseTokens = "allow-popups allow-popups-to-escape-sandbox"
	// ReportIframeSandbox intentionally omits both allow-same-origin AND allow-scripts
	// because non-print reports execute zero JavaScript (new-tab ?print=1 uses server CSP alone).
	ReportIframeSandbox = "allow-popups allow-popups-to-escape-sandbox"

	// PrintScript is the attribute-free inline print script, authorized
	// exclusively by its SHA-256 hash (never a nonce).
	PrintScript = `addEventListener("load",()=>{for(const d of document.querySelectorAll("details"))d.open=true;setTimeout(()=>print(),150)})`
	// PrintScriptSHA256 is base64(sha256(PrintScript)).
	PrintScriptSHA256 = "uE0MLbgBgIu3I3pghlY0762kVHKlP7Udz5qzZNT7piw="

	cspTail = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'; object-src 'none'; frame-ancestors 'self'"

	printTag = "<script>" + PrintScript + "</script>"
)

// ReportCSP returns the exact Content-Security-Policy for a report document.
// Neither state grants allow-same-origin; only print mode grants scripts, and
// then only the hash of PrintScript.
func ReportCSP(printMode bool) string {
	if printMode {
		return "sandbox allow-scripts " + SandboxBaseTokens + " allow-modals; script-src 'sha256-" + PrintScriptSHA256 + "'; " + cspTail
	}
	return "sandbox " + SandboxBaseTokens + "; " + cspTail
}

// InjectPrintScript splices the attribute-free print script immediately
// before the last case-insensitive "</body>", else before the last
// case-insensitive "</html>", else at the end. The search folds ASCII case
// over the original bytes, so non-ASCII text whose Unicode lowercase form
// has a different byte length cannot shift the splice point.
func InjectPrintScript(html string) string {
	i := lastIndexASCIIFold(html, "</body>")
	if i < 0 {
		i = lastIndexASCIIFold(html, "</html>")
	}
	if i < 0 {
		return html + printTag
	}
	return html[:i] + printTag + html[i:]
}

// lastIndexASCIIFold returns the byte index of the last occurrence of the
// lowercase ASCII needle in s, matching ASCII letters case-insensitively and
// every other byte exactly, or -1.
func lastIndexASCIIFold(s, needle string) int {
	for i := len(s) - len(needle); i >= 0; i-- {
		if hasASCIIFoldAt(s, i, needle) {
			return i
		}
	}
	return -1
}

func hasASCIIFoldAt(s string, i int, needle string) bool {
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

// DocumentResponse is the transport-neutral response for a report document.
type DocumentResponse struct {
	Headers map[string]string
	Body    []byte
}

// BuildDocumentResponse is the single renderer shared by every report
// document route, so headers and print injection cannot drift between them.
// Without print mode the body is byte-identical to the stored HTML. The
// headers never include Set-Cookie.
func BuildDocumentResponse(html string, printMode bool) DocumentResponse {
	body := html
	if printMode {
		body = InjectPrintScript(html)
	}
	return DocumentResponse{
		Headers: map[string]string{
			"Content-Type":               "text/html; charset=utf-8",
			"Content-Security-Policy":    ReportCSP(printMode),
			"Cross-Origin-Opener-Policy": "same-origin",
			"Referrer-Policy":            "no-referrer",
			"X-Content-Type-Options":     "nosniff",
			"Cache-Control":              "no-store",
			"X-Robots-Tag":               "noindex, nofollow",
		},
		Body: []byte(body),
	}
}
