package aivis_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/aivis"
)

func strPtr(s string) *string {
	return &s
}

func TestCleaning_TrackBAIOverviewExtraction(t *testing.T) {
	t.Parallel()

	rawMD := "## Enterprise B2B Observability\n" +
		"Acme leads the space [1](https://docs.acme.io/guide?utm_source=google#intro) " +
		"alongside [Acme Docs](https://docs.acme.io/guide?ref=nav&utm_medium=ai#sec) " +
		"and [Inline Solution](https://inline.acme.io/platform?b=2&utm_campaign=q4&a=1#top).\n" +
		"Ignore redirect [Google Wrapper](https://www.google.com/url?q=https://hidden.example/page) " +
		"and image ![Architecture](https://cdn.acme.io/diagram.png)."

	overviewObj := map[string]any{
		"type":     "ai_overview",
		"markdown": rawMD,
		"references": []map[string]any{
			{
				"url":   "https://www.google.com/url?q=https://blocked.example/ref",
				"title": "Google Redirect Ref",
			},
			{
				"url":   "https://ref1.acme.io/overview?utm_source=serp#top",
				"title": nil,
			},
		},
		"items": []map[string]any{
			{
				"type": "ai_overview_element",
				"text": "Sub-element prose",
				"references": []map[string]any{
					{
						"url":   "https://ref1.acme.io/overview?gclid=abc123",
						"title": "Backfilled Ref1 Title",
					},
					{
						"url":   "https://nested.beta.io/report?fbclid=xyz#summary",
						"title": "Nested Beta Report",
					},
				},
			},
		},
	}

	taskPayload, err := json.Marshal(map[string]any{
		"keyword": "enterprise b2b observability",
		"items": []any{
			map[string]any{"type": "organic", "url": "https://organic.example"},
			overviewObj,
			map[string]any{
				"type":     "ai_overview",
				"markdown": "Second overview must be ignored",
			},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal payload: %v", err)
	}

	// Verify ExtractAIOverviewAnswer directly.
	gotMD, gotRefs, gotRawOverview, found := aivis.ExtractAIOverviewAnswer(taskPayload)
	if !found {
		t.Fatal("ExtractAIOverviewAnswer() found = false, want true")
	}
	if gotMD != rawMD {
		t.Fatalf("ExtractAIOverviewAnswer() markdown mismatch:\ngot:  %q\nwant: %q", gotMD, rawMD)
	}
	if len(gotRefs) != 4 {
		t.Fatalf("ExtractAIOverviewAnswer() len(refs) = %d, want 4", len(gotRefs))
	}
	for i, r := range gotRefs {
		if r.Origin != aivis.SourceOriginReference {
			t.Errorf("refs[%d].Origin = %q, want %q", i, r.Origin, aivis.SourceOriginReference)
		}
	}
	if !json.Valid(gotRawOverview) {
		t.Fatalf("rawOverview is not valid JSON: %s", string(gotRawOverview))
	}

	// Verify ExtractLinkedPages skips images and *.google.com redirects.
	linked := aivis.ExtractLinkedPages(rawMD)
	if len(linked) != 3 {
		t.Fatalf("ExtractLinkedPages() len = %d, want 3: %+v", len(linked), linked)
	}
	for i, l := range linked {
		if l.Origin != aivis.SourceOriginInlineLink {
			t.Errorf("linked[%d].Origin = %q, want %q", i, l.Origin, aivis.SourceOriginInlineLink)
		}
		if strings.Contains(strings.ToLower(l.URL), "google.com") {
			t.Errorf("linked[%d] leaked google.com URL: %q", i, l.URL)
		}
		if strings.Contains(l.URL, "cdn.acme.io/diagram.png") {
			t.Errorf("linked[%d] leaked image URL: %q", i, l.URL)
		}
	}

	// Verify ParseAIOverviewAnswer end-to-end.
	parsed := aivis.ParseAIOverviewAnswer(taskPayload)
	if parsed.OutcomeStatus != aivis.OutcomeStatusAnswered {
		t.Fatalf("OutcomeStatus = %q, want %q", parsed.OutcomeStatus, aivis.OutcomeStatusAnswered)
	}
	if parsed.RawMarkdown == nil || *parsed.RawMarkdown != rawMD {
		t.Fatalf("RawMarkdown = %v, want exact verbatim overview.markdown", parsed.RawMarkdown)
	}
	if parsed.CleanedText == nil || strings.Contains(*parsed.CleanedText, "diagram.png") || strings.Contains(*parsed.CleanedText, "[1]") {
		t.Fatalf("CleanedText not cleaned as expected: %v", parsed.CleanedText)
	}
	if !strings.Contains(*parsed.CleanedText, "Acme Docs") {
		t.Fatalf("CleanedText missing normal link label 'Acme Docs': %q", *parsed.CleanedText)
	}

	// Verify references precede inline_link in 1-based rank order and *.google.com dropped across all origins.
	wantSources := []struct {
		url    string
		domain string
		title  string
		rank   int
		origin string
	}{
		{
			url:    "https://ref1.acme.io/overview",
			domain: "ref1.acme.io",
			title:  "Backfilled Ref1 Title",
			rank:   1,
			origin: aivis.SourceOriginReference,
		},
		{
			url:    "https://nested.beta.io/report",
			domain: "nested.beta.io",
			title:  "Nested Beta Report",
			rank:   2,
			origin: aivis.SourceOriginReference,
		},
		{
			url:    "https://docs.acme.io/guide",
			domain: "docs.acme.io",
			title:  "",
			rank:   3,
			origin: aivis.SourceOriginInlineLink,
		},
		{
			url:    "https://docs.acme.io/guide?ref=nav",
			domain: "docs.acme.io",
			title:  "Acme Docs",
			rank:   4,
			origin: aivis.SourceOriginInlineLink,
		},
		{
			url:    "https://inline.acme.io/platform?a=1&b=2",
			domain: "inline.acme.io",
			title:  "Inline Solution",
			rank:   5,
			origin: aivis.SourceOriginInlineLink,
		},
	}
	if len(parsed.Sources) != len(wantSources) {
		t.Fatalf("len(Sources) = %d, want %d: %+v", len(parsed.Sources), len(wantSources), parsed.Sources)
	}
	for i, w := range wantSources {
		got := parsed.Sources[i]
		if got.URL != w.url || got.Domain != w.domain || got.Rank != w.rank || got.SourceOrigin != w.origin {
			t.Errorf("Sources[%d] = {URL:%q Domain:%q Rank:%d Origin:%q}, want {URL:%q Domain:%q Rank:%d Origin:%q}",
				i, got.URL, got.Domain, got.Rank, got.SourceOrigin, w.url, w.domain, w.rank, w.origin)
		}
		if w.title == "" {
			if got.Title != nil {
				t.Errorf("Sources[%d].Title = %q, want nil", i, *got.Title)
			}
		} else if got.Title == nil || *got.Title != w.title {
			t.Errorf("Sources[%d].Title = %v, want %q", i, got.Title, w.title)
		}
	}

	// Verify raw ai_overview object is preserved inside RawMetadataJSON.
	var metaCheck map[string]any
	if err := json.Unmarshal(parsed.RawMetadataJSON, &metaCheck); err != nil {
		t.Fatalf("RawMetadataJSON invalid JSON object: %v (%s)", err, string(parsed.RawMetadataJSON))
	}
	if metaCheck["type"] != "ai_overview" {
		t.Fatalf("RawMetadataJSON.type = %v, want ai_overview", metaCheck["type"])
	}
	if metaCheck["markdown"] != rawMD {
		t.Fatalf("RawMetadataJSON.markdown mismatch")
	}
	if _, ok := metaCheck["references"]; !ok {
		t.Fatal("RawMetadataJSON missing references")
	}
	if _, ok := metaCheck["items"]; !ok {
		t.Fatal("RawMetadataJSON missing items")
	}

	// Missing ai_overview item -> outcome_status = "no_answer", RawMarkdown == nil, CleanedText == nil.
	missingCases := []struct {
		name string
		raw  json.RawMessage
	}{
		{name: "only organic", raw: json.RawMessage(`{"items":[{"type":"organic","url":"https://acme.io"}]}`)},
		{name: "empty items", raw: json.RawMessage(`{"items":[]}`)},
		{name: "empty object", raw: json.RawMessage(`{}`)},
		{name: "nil input", raw: nil},
		{name: "malformed json", raw: json.RawMessage(`{not-json`)},
	}
	for _, tc := range missingCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := aivis.ParseAIOverviewAnswer(tc.raw)
			if got.OutcomeStatus != aivis.OutcomeStatusNoAnswer {
				t.Fatalf("OutcomeStatus = %q, want %q", got.OutcomeStatus, aivis.OutcomeStatusNoAnswer)
			}
			if got.RawMarkdown != nil {
				t.Fatalf("RawMarkdown = %q, want nil", *got.RawMarkdown)
			}
			if got.CleanedText != nil {
				t.Fatalf("CleanedText = %q, want nil", *got.CleanedText)
			}
			if !json.Valid(got.RawMetadataJSON) || !bytes.HasPrefix(bytes.TrimSpace(got.RawMetadataJSON), []byte("{")) {
				t.Fatalf("RawMetadataJSON = %q, want valid JSON object", string(got.RawMetadataJSON))
			}
		})
	}
}

func TestCleaning_NULByteSanitization(t *testing.T) {
	t.Parallel()

	// 1. Raw 0x00 bytes embedded directly inside Track B payload (markdown, title, raw metadata).
	rawPayloadWithNUL := []byte("{\"items\":[{\"type\":\"ai_overview\"," +
		"\"markdown\":\"Acme\x00 Platform leads B2B SaaS.\"," +
		"\"references\":[{\"url\":\"https://acme.io/docs\",\"title\":\"Acme\x00 Docs\"}]," +
		"\"extra\":\"meta\x00value\"}]}")

	parsedRaw := aivis.ParseAIOverviewAnswer(rawPayloadWithNUL)
	if parsedRaw.OutcomeStatus != aivis.OutcomeStatusAnswered {
		t.Fatalf("raw NUL OutcomeStatus = %q, want %q", parsedRaw.OutcomeStatus, aivis.OutcomeStatusAnswered)
	}
	assertNoNULInParsedAnswer(t, "TrackB-raw-NUL", parsedRaw)
	if *parsedRaw.RawMarkdown != "Acme Platform leads B2B SaaS." {
		t.Fatalf("RawMarkdown = %q, want %q", *parsedRaw.RawMarkdown, "Acme Platform leads B2B SaaS.")
	}
	if len(parsedRaw.Sources) != 1 || parsedRaw.Sources[0].Title == nil || *parsedRaw.Sources[0].Title != "Acme Docs" {
		t.Fatalf("Sources = %+v, want sanitized title 'Acme Docs'", parsedRaw.Sources)
	}

	// 2. JSON-escaped \u0000 inside marshaled payloads across all three parsers.
	trackBEscaped, _ := json.Marshal(map[string]any{
		"items": []map[string]any{
			{
				"type":     "ai_overview",
				"markdown": "Escaped\x00 Markdown",
				"references": []map[string]any{
					{"url": "https://acme.io/a", "title": "Title\x00One"},
				},
				"meta_note": "Note\x00Here",
			},
		},
	})
	assertNoNULInParsedAnswer(t, "TrackB-escaped-NUL", aivis.ParseAIOverviewAnswer(trackBEscaped))

	trackAEscaped, _ := json.Marshal(map[string]any{
		"model":    "gpt-\x005",
		"markdown": "Scraper\x00 Answer",
		"sources": []map[string]any{
			{"url": "https://acme.io/scraper", "title": "Scraper\x00 Title"},
		},
	})
	parsedA := aivis.ParseLLMScraperAnswer(trackAEscaped)
	if parsedA.OutcomeStatus != aivis.OutcomeStatusAnswered {
		t.Fatalf("TrackA OutcomeStatus = %q, want answered", parsedA.OutcomeStatus)
	}
	assertNoNULInParsedAnswer(t, "TrackA-escaped-NUL", parsedA)

	trackCEscaped, _ := json.Marshal(map[string]any{
		"model_name": "claude\x00-sonnet",
		"items": []map[string]any{
			{
				"type": "message",
				"sections": []map[string]any{
					{
						"type": "text",
						"text": "Response\x00 Prose",
						"annotations": []map[string]any{
							{"url": "https://acme.io/ann", "title": "Ann\x00 Title"},
						},
					},
				},
			},
		},
	})
	parsedC := aivis.ParseLLMResponseAnswer(trackCEscaped)
	if parsedC.OutcomeStatus != aivis.OutcomeStatusAnswered {
		t.Fatalf("TrackC OutcomeStatus = %q, want answered", parsedC.OutcomeStatus)
	}
	assertNoNULInParsedAnswer(t, "TrackC-escaped-NUL", parsedC)

	// 3. Direct MarkdownToText and NormalizeCitations calls with raw NULs.
	if got := aivis.MarkdownToText("Hello\x00 **World**"); strings.ContainsRune(got, 0) || got != "Hello World" {
		t.Fatalf("MarkdownToText with NUL = %q, want %q", got, "Hello World")
	}
	norm := aivis.NormalizeCitations([]aivis.RawCitation{
		{URL: "https://acme.io/x\x00y", Title: strPtr("T\x001"), Origin: aivis.SourceOriginReference},
	})
	if len(norm) != 1 || strings.ContainsRune(norm[0].URL, 0) || norm[0].Title == nil || *norm[0].Title != "T1" {
		t.Fatalf("NormalizeCitations with NUL = %+v", norm)
	}
}

func assertNoNULInParsedAnswer(t *testing.T, label string, p aivis.ParsedAnswer) {
	t.Helper()
	if p.RawMarkdown != nil && strings.ContainsRune(*p.RawMarkdown, 0) {
		t.Errorf("%s: RawMarkdown contains NUL: %q", label, *p.RawMarkdown)
	}
	if p.CleanedText != nil && strings.ContainsRune(*p.CleanedText, 0) {
		t.Errorf("%s: CleanedText contains NUL: %q", label, *p.CleanedText)
	}
	if p.ModelName != nil && strings.ContainsRune(*p.ModelName, 0) {
		t.Errorf("%s: ModelName contains NUL: %q", label, *p.ModelName)
	}
	for i, src := range p.Sources {
		if strings.ContainsRune(src.URL, 0) || strings.ContainsRune(src.Domain, 0) {
			t.Errorf("%s: Sources[%d] URL/Domain contains NUL: %+v", label, i, src)
		}
		if src.Title != nil && strings.ContainsRune(*src.Title, 0) {
			t.Errorf("%s: Sources[%d].Title contains NUL: %q", label, i, *src.Title)
		}
	}
	if bytes.ContainsRune(p.RawMetadataJSON, 0) {
		t.Errorf("%s: RawMetadataJSON contains raw NUL byte", label)
	}
	if bytes.Contains(bytes.ToLower(p.RawMetadataJSON), []byte(`\u0000`)) {
		t.Errorf("%s: RawMetadataJSON contains \\u0000 escape: %s", label, string(p.RawMetadataJSON))
	}
	if !json.Valid(p.RawMetadataJSON) {
		t.Errorf("%s: RawMetadataJSON is invalid JSON: %s", label, string(p.RawMetadataJSON))
	}
}

func TestCleaning_CitationPillStrippingAndMarkdownToText(t *testing.T) {
	t.Parallel()

	pillCases := []struct {
		label  string
		rawURL string
		want   bool
	}{
		{"1", "https://acme.io/a", true},
		{"[1]", "https://acme.io/a", true},
		{"[[1]]", "https://acme.io/a", true},
		{"42", "https://acme.io/a", true},
		{"acme.io", "https://www.acme.io/b", true},
		{"www.acme.io", "https://acme.io/b", true},
		{"[acme.io]", "https://www.acme.io/b", true},
		{"WWW.ACME.IO", "https://acme.io:8443/b", true},
		{"docs.acme.io", "https://docs.acme.io/guide", true},
		{"Acme Platform", "https://acme.io/b", false},
		{"acme", "https://acme.io/b", false},
		{"acme.io", "https://other.io/b", false},
		{"", "https://acme.io/b", false},
		{"1a", "https://acme.io/b", false},
		{" [ 12 ] ", "", true},
		{"acme.io", "://invalid-url", false},
		{"acme.io", "", false},
		{"\u0661", "https://acme.io/b", false}, // non-ASCII digit
	}
	for _, tc := range pillCases {
		if got := aivis.IsCitationPill(tc.label, tc.rawURL); got != tc.want {
			t.Errorf("IsCitationPill(%q, %q) = %v, want %v", tc.label, tc.rawURL, got, tc.want)
		}
	}

	md := strings.Join([]string{
		"# Heading One",
		"### Heading Three",
		"![alt](https://cdn.acme.io/img.png)Check [Acme Platform](https://acme.io/b) [1](https://acme.io/a) [[1]](https://acme.io/a) [acme.io](https://www.acme.io/b) [www.acme.io](https://acme.io/b).",
		"Use **bold**, __em__, and `code`.",
		"- top item",
		"  - indented dash",
		"    * indented star",
		"\t+ tab plus",
	}, "\n")

	wantText := strings.Join([]string{
		"Heading One",
		"Heading Three",
		"Check Acme Platform    .",
		"Use bold, em, and code.",
		"top item",
		"  indented dash",
		"    indented star",
		"\ttab plus",
	}, "\n")

	if got := aivis.MarkdownToText(md); got != wantText {
		t.Fatalf("MarkdownToText() mismatch:\ngot:\n%q\nwant:\n%q", got, wantText)
	}

	// Whitespace-only cleaned output classifies as no_answer (RawMarkdown == nil, CleanedText == nil).
	pillOnlyMD := "  ![logo](https://cdn.acme.io/logo.png) [1](https://acme.io/a) [[2]](https://acme.io/b) [acme.io](https://www.acme.io/c) **__``** \n\t "
	overviewOnlyPills, _ := json.Marshal(map[string]any{
		"items": []map[string]any{
			{"type": "ai_overview", "markdown": pillOnlyMD},
		},
	})
	parsedB := aivis.ParseAIOverviewAnswer(overviewOnlyPills)
	if parsedB.OutcomeStatus != aivis.OutcomeStatusNoAnswer || parsedB.RawMarkdown != nil || parsedB.CleanedText != nil {
		t.Fatalf("TrackB pill-only = {Status:%q Raw:%v Cleaned:%v}, want no_answer with nil prose",
			parsedB.OutcomeStatus, parsedB.RawMarkdown, parsedB.CleanedText)
	}

	scraperOnlyPills, _ := json.Marshal(map[string]any{
		"markdown": pillOnlyMD,
	})
	parsedA := aivis.ParseLLMScraperAnswer(scraperOnlyPills)
	if parsedA.OutcomeStatus != aivis.OutcomeStatusNoAnswer || parsedA.RawMarkdown != nil || parsedA.CleanedText != nil {
		t.Fatalf("TrackA pill-only = {Status:%q Raw:%v Cleaned:%v}, want no_answer with nil prose",
			parsedA.OutcomeStatus, parsedA.RawMarkdown, parsedA.CleanedText)
	}

	respOnlyPills, _ := json.Marshal(map[string]any{
		"items": []map[string]any{
			{
				"type": "message",
				"sections": []map[string]any{
					{"type": "text", "text": pillOnlyMD},
				},
			},
		},
	})
	parsedC := aivis.ParseLLMResponseAnswer(respOnlyPills)
	if parsedC.OutcomeStatus != aivis.OutcomeStatusNoAnswer || parsedC.RawMarkdown != nil || parsedC.CleanedText != nil {
		t.Fatalf("TrackC pill-only = {Status:%q Raw:%v Cleaned:%v}, want no_answer with nil prose",
			parsedC.OutcomeStatus, parsedC.RawMarkdown, parsedC.CleanedText)
	}
}

func TestCleaning_NormalizeCitations(t *testing.T) {
	t.Parallel()

	tooLongURL := "https://acme.io/" + strings.Repeat("a", 16385-len("https://acme.io/"))
	exactMaxURL := "https://max.acme.io/" + strings.Repeat("b", 16384-len("https://max.acme.io/"))

	candidates := []aivis.RawCitation{
		// Invalid / disallowed URLs that must be dropped.
		{URL: "javascript:alert(1)", Title: strPtr("XSS"), Origin: aivis.SourceOriginReference},
		{URL: "data:text/html,<h1>hi</h1>", Title: strPtr("Data"), Origin: aivis.SourceOriginReference},
		{URL: "file:///etc/passwd", Title: strPtr("File"), Origin: aivis.SourceOriginReference},
		{URL: "ftp://acme.io/archive.tar", Title: strPtr("FTP"), Origin: aivis.SourceOriginReference},
		{URL: "https://user:pass@acme.io/secret", Title: strPtr("Creds"), Origin: aivis.SourceOriginReference},
		{URL: "https://user@acme.io/secret", Title: strPtr("UserOnly"), Origin: aivis.SourceOriginReference},
		{URL: "https://@acme.io/secret", Title: strPtr("EmptyUserInfo"), Origin: aivis.SourceOriginReference},
		{URL: tooLongURL, Title: strPtr("Too Long"), Origin: aivis.SourceOriginReference},
		{URL: "https://google.com/url?q=https://acme.io", Title: strPtr("Google Root"), Origin: aivis.SourceOriginReference},
		{URL: "https://google.com./url?q=https://acme.io", Title: strPtr("Google FQDN"), Origin: aivis.SourceOriginReference},
		{URL: "https://news.google.com/articles/123", Title: strPtr("Google News"), Origin: aivis.SourceOriginInlineLink},
		{URL: "https://WWW.GOOGLE.COM/search?q=acme", Title: strPtr("Google Upper"), Origin: aivis.SourceOriginAnnotation},
		{URL: "https:///no-host", Title: strPtr("Empty Host"), Origin: aivis.SourceOriginReference},
		{URL: "   ", Title: strPtr("Blank"), Origin: aivis.SourceOriginReference},

		// Valid URLs testing fragment stripping, tracking param removal, deterministic query order, dedupe, title backfill, host lowercasing.
		{
			URL:    "HTTPS://Docs.Acme.IO/guide?z=2&utm_source=chatgpt&UTM_MEDIUM=email&gclid=1&fbclid=2&msclkid=3&a=1#section",
			Title:  strPtr("   \t "), // whitespace-only title normalizes to nil and allows backfill
			Origin: aivis.SourceOriginReference,
		},
		{
			URL:    "http://NotGoogle.COM/pricing?utm_campaign=launch&plan=enterprise#faq",
			Title:  strPtr("NotGoogle Pricing"),
			Origin: aivis.SourceOriginInlineLink,
		},
		// Duplicate of #1 with title backfill (must keep rank 1 and origin reference).
		{
			URL:    "https://docs.acme.io/guide?a=1&z=2&GCLID=999&FBCLID=888&MSCLKID=777#other",
			Title:  strPtr("Acme Guide"),
			Origin: aivis.SourceOriginInlineLink,
		},
		// Third duplicate of #1 with different title (must NOT overwrite already backfilled title).
		{
			URL:    "https://docs.acme.io/guide?a=1&z=2",
			Title:  strPtr("Should Not Overwrite"),
			Origin: aivis.SourceOriginAnnotation,
		},
		// Trailing empty query marker strips cleanly and unknown origin falls back to reference.
		{
			URL:    "https://clean.acme.io/page?",
			Title:  nil,
			Origin: "",
		},
		// Exact max boundary (16384 chars) must be accepted.
		{
			URL:    exactMaxURL,
			Title:  strPtr("Exact Max"),
			Origin: aivis.SourceOriginAnnotation,
		},
	}

	got := aivis.NormalizeCitations(candidates)
	if len(got) != 4 {
		t.Fatalf("len(NormalizeCitations) = %d, want 4: %+v", len(got), got)
	}

	// #1: Acme Guide
	if got[0].URL != "https://docs.acme.io/guide?a=1&z=2" {
		t.Errorf("got[0].URL = %q, want %q", got[0].URL, "https://docs.acme.io/guide?a=1&z=2")
	}
	if got[0].Domain != "docs.acme.io" {
		t.Errorf("got[0].Domain = %q, want %q", got[0].Domain, "docs.acme.io")
	}
	if got[0].Rank != 1 {
		t.Errorf("got[0].Rank = %d, want 1", got[0].Rank)
	}
	if got[0].SourceOrigin != aivis.SourceOriginReference {
		t.Errorf("got[0].SourceOrigin = %q, want %q", got[0].SourceOrigin, aivis.SourceOriginReference)
	}
	if got[0].Title == nil || *got[0].Title != "Acme Guide" {
		t.Errorf("got[0].Title = %v, want %q", got[0].Title, "Acme Guide")
	}

	// #2: NotGoogle Pricing (http allowed, host lowercased, proves suffix check requires dot boundary)
	if got[1].URL != "http://notgoogle.com/pricing?plan=enterprise" {
		t.Errorf("got[1].URL = %q, want %q", got[1].URL, "http://notgoogle.com/pricing?plan=enterprise")
	}
	if got[1].Domain != "notgoogle.com" || got[1].Rank != 2 || got[1].SourceOrigin != aivis.SourceOriginInlineLink {
		t.Errorf("got[1] = %+v, unexpected domain/rank/origin", got[1])
	}
	if got[1].Title == nil || *got[1].Title != "NotGoogle Pricing" {
		t.Errorf("got[1].Title = %v, want %q", got[1].Title, "NotGoogle Pricing")
	}

	// #3: Clean URL without trailing '?' and default reference origin
	if got[2].URL != "https://clean.acme.io/page" || got[2].Domain != "clean.acme.io" || got[2].Rank != 3 || got[2].SourceOrigin != aivis.SourceOriginReference || got[2].Title != nil {
		t.Errorf("got[2] = %+v, unexpected", got[2])
	}

	// #4: Exact 16384-char URL
	if got[3].URL != exactMaxURL || got[3].Domain != "max.acme.io" || got[3].Rank != 4 || got[3].SourceOrigin != aivis.SourceOriginAnnotation {
		t.Errorf("got[3] = {Domain:%q Rank:%d Origin:%q len:%d}, unexpected", got[3].Domain, got[3].Rank, got[3].SourceOrigin, len(got[3].URL))
	}

	if empty := aivis.NormalizeCitations(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("NormalizeCitations(nil) = %#v, want non-nil empty slice", empty)
	}
}

func TestCleaning_ParseLLMResponseAnswer_AndPromptEscaping(t *testing.T) {
	t.Parallel()

	// EscapeTrackingPrompt cases.
	escapeCases := []struct {
		in   string
		want string
	}{
		{"C++ 100% SaaS", "C%2B%2B 100%25 SaaS"},
		{"%+", "%25%2B"},
		{"+%+", "%2B%25%2B"},
		{"plain enterprise prompt", "plain enterprise prompt"},
		{"", ""},
	}
	for _, tc := range escapeCases {
		if got := aivis.EscapeTrackingPrompt(tc.in); got != tc.want {
			t.Errorf("EscapeTrackingPrompt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// ParseLLMResponseAnswer concatenates item.type == "message" non-empty section.text with "\n\n"
	// and extracts section.annotations[] with source_origin = "annotation".
	payload, err := json.Marshal(map[string]any{
		"model_name": "claude-sonnet-4-6",
		"web_search": true,
		"items": []map[string]any{
			{
				"type": "reasoning",
				"sections": []map[string]any{
					{
						"type": "text",
						"text": "Internal reasoning should never appear",
						"annotations": []map[string]any{
							{"url": "https://reasoning.example/ignore", "title": "Ignore"},
						},
					},
				},
			},
			{
				"type": "message",
				"sections": []map[string]any{
					{
						"type": "text",
						"text": "## Summary\n**Acme** offers SOC 2 analytics [1](https://acme.io/soc2).",
						"annotations": []map[string]any{
							{"url": "https://acme.io/soc2?utm_source=claude#certs", "title": "Acme SOC 2"},
							{"url": "https://www.google.com/url?q=https://skip.example", "title": "Skip Google"},
						},
					},
					{
						"type": "text",
						"text": "   ",
					},
					{
						"type": "text",
						"text": "Compare with [Beta Cloud](https://beta.io/cloud).",
						"annotations": []map[string]any{
							{"url": "https://beta.io/cloud?gclid=123", "title": "Beta Cloud"},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	got := aivis.ParseLLMResponseAnswer(payload)
	if got.OutcomeStatus != aivis.OutcomeStatusAnswered {
		t.Fatalf("OutcomeStatus = %q, want %q", got.OutcomeStatus, aivis.OutcomeStatusAnswered)
	}
	if got.ModelName == nil || *got.ModelName != "claude-sonnet-4-6" {
		t.Fatalf("ModelName = %v, want %q", got.ModelName, "claude-sonnet-4-6")
	}

	wantRaw := "## Summary\n**Acme** offers SOC 2 analytics [1](https://acme.io/soc2).\n\nCompare with [Beta Cloud](https://beta.io/cloud)."
	if got.RawMarkdown == nil || *got.RawMarkdown != wantRaw {
		t.Fatalf("RawMarkdown:\ngot:  %v\nwant: %q", got.RawMarkdown, wantRaw)
	}
	wantClean := "Summary\nAcme offers SOC 2 analytics .\n\nCompare with Beta Cloud."
	if got.CleanedText == nil || *got.CleanedText != wantClean {
		t.Fatalf("CleanedText:\ngot:  %v\nwant: %q", got.CleanedText, wantClean)
	}

	if len(got.Sources) != 2 {
		t.Fatalf("len(Sources) = %d, want 2: %+v", len(got.Sources), got.Sources)
	}
	if got.Sources[0].URL != "https://acme.io/soc2" || got.Sources[0].Rank != 1 || got.Sources[0].SourceOrigin != aivis.SourceOriginAnnotation {
		t.Errorf("Sources[0] = %+v", got.Sources[0])
	}
	if got.Sources[1].URL != "https://beta.io/cloud" || got.Sources[1].Rank != 2 || got.Sources[1].SourceOrigin != aivis.SourceOriginAnnotation {
		t.Errorf("Sources[1] = %+v", got.Sources[1])
	}
	if !json.Valid(got.RawMetadataJSON) {
		t.Fatalf("RawMetadataJSON invalid: %s", string(got.RawMetadataJSON))
	}

	// Empty / non-message response -> no_answer.
	noMsg := aivis.ParseLLMResponseAnswer(json.RawMessage(`{"items":[{"type":"reasoning","sections":[{"type":"text","text":"only thoughts"}]}]}`))
	if noMsg.OutcomeStatus != aivis.OutcomeStatusNoAnswer || noMsg.RawMarkdown != nil || noMsg.CleanedText != nil {
		t.Fatalf("no-message ParseLLMResponseAnswer = %+v, want no_answer with nil prose", noMsg)
	}
}

func TestCleaning_ParseLLMScraperAnswer(t *testing.T) {
	t.Parallel()

	// Top-level markdown + sources + nested item sources + inline link.
	payload, err := json.Marshal(map[string]any{
		"model":    "gpt-5",
		"markdown": "Top choice is **Acme** ([acme.io](https://acme.io/platform?utm_source=chatgpt.com)) and [Gamma Docs](https://docs.gamma.io/start).",
		"sources": []map[string]any{
			{"url": "https://acme.io/platform?utm_source=chatgpt.com", "title": "Acme Platform"},
		},
		"items": []map[string]any{
			{
				"type":     "chat_gpt_text",
				"markdown": "Ignored because top-level markdown exists",
				"sources": []map[string]any{
					{"url": "https://beta.io/compare", "title": "Beta Compare"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	got := aivis.ParseLLMScraperAnswer(payload)
	if got.OutcomeStatus != aivis.OutcomeStatusAnswered {
		t.Fatalf("OutcomeStatus = %q, want %q", got.OutcomeStatus, aivis.OutcomeStatusAnswered)
	}
	if got.ModelName == nil || *got.ModelName != "gpt-5" {
		t.Fatalf("ModelName = %v, want gpt-5", got.ModelName)
	}
	if got.CleanedText == nil || *got.CleanedText != "Top choice is Acme () and Gamma Docs." {
		t.Fatalf("CleanedText = %v, want %q", got.CleanedText, "Top choice is Acme () and Gamma Docs.")
	}
	if len(got.Sources) != 3 {
		t.Fatalf("len(Sources) = %d, want 3: %+v", len(got.Sources), got.Sources)
	}
	if got.Sources[0].URL != "https://acme.io/platform" || got.Sources[0].SourceOrigin != aivis.SourceOriginReference || got.Sources[0].Rank != 1 {
		t.Errorf("Sources[0] = %+v", got.Sources[0])
	}
	if got.Sources[1].URL != "https://beta.io/compare" || got.Sources[1].SourceOrigin != aivis.SourceOriginReference || got.Sources[1].Rank != 2 {
		t.Errorf("Sources[1] = %+v", got.Sources[1])
	}
	if got.Sources[2].URL != "https://docs.gamma.io/start" || got.Sources[2].SourceOrigin != aivis.SourceOriginInlineLink || got.Sources[2].Rank != 3 {
		t.Errorf("Sources[2] = %+v", got.Sources[2])
	}

	// Fallback to items[].markdown / items[].text when top-level markdown is empty.
	fallbackPayload, _ := json.Marshal(map[string]any{
		"model": "gemini-2.5-flash",
		"items": []map[string]any{
			{"type": "gemini_text", "markdown": "First section."},
			{"type": "gemini_text", "text": "Second section."},
		},
	})
	fb := aivis.ParseLLMScraperAnswer(fallbackPayload)
	if fb.OutcomeStatus != aivis.OutcomeStatusAnswered || fb.RawMarkdown == nil || *fb.RawMarkdown != "First section.\n\nSecond section." {
		t.Fatalf("fallback ParseLLMScraperAnswer = %+v", fb)
	}

	// Malformed/empty/non-object JSON across all parsers -> no_answer + valid "{}" raw metadata object.
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{}`),
		json.RawMessage(`null`),
		json.RawMessage(`[]`),
		json.RawMessage(`"hello"`),
		json.RawMessage(`123`),
		json.RawMessage(`{bad`),
	} {
		for _, res := range []aivis.ParsedAnswer{
			aivis.ParseLLMScraperAnswer(raw),
			aivis.ParseAIOverviewAnswer(raw),
			aivis.ParseLLMResponseAnswer(raw),
		} {
			if res.OutcomeStatus != aivis.OutcomeStatusNoAnswer || res.RawMarkdown != nil || res.CleanedText != nil {
				t.Fatalf("non-object/empty(%s) = %+v, want no_answer with nil prose", string(raw), res)
			}
			if string(res.RawMetadataJSON) != "{}" {
				t.Fatalf("non-object/empty(%s) RawMetadataJSON = %q, want %q", string(raw), string(res.RawMetadataJSON), "{}")
			}
		}
	}

	// Linked image extracts the link destination without extracting the image URL.
	linkedImg := aivis.ExtractLinkedPages("[![logo](https://cdn.acme.io/logo.png)](https://acme.io/home)")
	if len(linkedImg) != 1 || linkedImg[0].URL != "https://acme.io/home" || linkedImg[0].Title != nil {
		t.Fatalf("ExtractLinkedPages(linked image) = %+v, want single https://acme.io/home with nil title", linkedImg)
	}
}
