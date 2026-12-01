package aivis

import (
	"bytes"
	"encoding/json"
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	maxCitationURLLen     = 16384
	maxCitationDomainLen  = 255
	maxCitationTitleRunes = 10000
)

var (
	promptEscaper           = strings.NewReplacer("%", "%25", "+", "%2B")
	markdownInlineReplacer  = strings.NewReplacer("**", "", "__", "", "`", "")
	markdownImageRe         = regexp.MustCompile(`!\[[^\]]*\]\([^)\s]*\)`)
	markdownLinkRe          = regexp.MustCompile(`\[((?:[^[\]]|\[[^\]]*\])*)\]\(((?i:https?)://[^)\s]+)\)`)
	markdownHeadingRe       = regexp.MustCompile(`(?m)^#{1,6}[ \t]+`)
	markdownUnorderedListRe = regexp.MustCompile(`(?m)^([ \t]*)[*+-][ \t]+`)
)

// RawCitation holds an unnormalized citation candidate extracted from provider JSON or answer Markdown.
type RawCitation struct {
	URL    string
	Title  *string
	Origin string
}

// ParsedAnswer carries offline-cleaned answer prose, normalized citations, model metadata,
// and lossless raw metadata extracted from a provider task result.
type ParsedAnswer struct {
	OutcomeStatus   string
	RawMarkdown     *string
	CleanedText     *string
	Sources         []Source
	RawMetadataJSON json.RawMessage
	ModelName       *string
}

// EscapeTrackingPrompt escapes special upstream query characters in tracking prompts
// (% -> %25, + -> %2B) in a single pass without double-escaping.
func EscapeTrackingPrompt(prompt string) string {
	return promptEscaper.Replace(prompt)
}

type rawCitationPayload struct {
	URL   string  `json:"url"`
	Title *string `json:"title"`
}

type aiOverviewSubItemPayload struct {
	References []rawCitationPayload `json:"references"`
}

type aiOverviewItemPayload struct {
	Type       string                     `json:"type"`
	Markdown   string                     `json:"markdown"`
	References []rawCitationPayload       `json:"references"`
	Items      []aiOverviewSubItemPayload `json:"items"`
}

type trackBResultEnvelope struct {
	Type  string            `json:"type"`
	Items []json.RawMessage `json:"items"`
}

// ExtractAIOverviewAnswer extracts the first items[] entry with type == "ai_overview"
// from a Track B (google_ai_overview / google_ai_mode) task result payload.
// It returns the verbatim NUL-sanitized overview.markdown, references collected from
// overview.references followed by overview.items[].references in first-seen order,
// and the sanitized raw ai_overview JSON object for lossless replay.
func ExtractAIOverviewAnswer(taskResult json.RawMessage) (rawMarkdown string, refs []RawCitation, rawOverview json.RawMessage, found bool) {
	cleanedInput := bytes.TrimSpace(domain.SanitizeNULJSON(taskResult))
	if len(cleanedInput) == 0 || !json.Valid(cleanedInput) {
		return "", nil, nil, false
	}

	var env trackBResultEnvelope
	if err := json.Unmarshal(cleanedInput, &env); err != nil {
		return "", nil, nil, false
	}

	var matchedRaw json.RawMessage
	for _, rawItem := range env.Items {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(rawItem, &probe); err != nil {
			continue
		}
		if probe.Type == "ai_overview" {
			matchedRaw = rawItem
			break
		}
	}
	if len(matchedRaw) == 0 && env.Type == "ai_overview" {
		matchedRaw = cleanedInput
	}
	if len(matchedRaw) == 0 {
		return "", nil, nil, false
	}

	var overview aiOverviewItemPayload
	if err := json.Unmarshal(matchedRaw, &overview); err != nil {
		return "", nil, nil, false
	}

	rawMarkdown = domain.SanitizeNUL(overview.Markdown)
	refs = make([]RawCitation, 0, len(overview.References))
	refs = appendRawCitations(refs, overview.References, SourceOriginReference)
	for _, sub := range overview.Items {
		refs = appendRawCitations(refs, sub.References, SourceOriginReference)
	}

	rawOverview = sanitizeMetadataObject(matchedRaw)
	return rawMarkdown, refs, rawOverview, true
}

// ExtractLinkedPages scans Markdown for non-image links [label](https?://...) using a pure-Go
// preceding-byte check to skip image syntax (![alt](url)), drops *.google.com redirect wrappers,
// and returns remaining links tagged with SourceOriginInlineLink.
func ExtractLinkedPages(markdown string) []RawCitation {
	clean := domain.SanitizeNUL(markdown)
	if clean == "" {
		return nil
	}

	locs := markdownLinkRe.FindAllStringSubmatchIndex(clean, -1)
	if len(locs) == 0 {
		return nil
	}

	out := make([]RawCitation, 0, len(locs))
	for _, loc := range locs {
		// Pure-Go check because Go's RE2 engine omits lookbehind.
		if loc[0] > 0 && clean[loc[0]-1] == '!' {
			continue
		}
		label := clean[loc[2]:loc[3]]
		rawURL := strings.TrimSpace(clean[loc[4]:loc[5]])
		if rawURL == "" {
			continue
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		if isGoogleHost(u.Hostname()) {
			continue
		}

		var titlePtr *string
		plainLabel := strings.TrimSpace(markdownImageRe.ReplaceAllString(label, ""))
		if plainLabel != "" && !IsCitationPill(plainLabel, rawURL) {
			titlePtr = sanitizeTitlePtr(&plainLabel)
		}
		out = append(out, RawCitation{
			URL:    rawURL,
			Title:  titlePtr,
			Origin: SourceOriginInlineLink,
		})
	}
	return out
}

// IsCitationPill reports whether a Markdown link label represents an inline citation pill
// (pure ASCII digits such as [1] / [[1]], or the URL's lowercased hostname ignoring leading www.).
func IsCitationPill(label, rawURL string) bool {
	s := strings.TrimSpace(domain.SanitizeNUL(label))
	for len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return false
	}
	if isASCIIDigits(s) {
		return true
	}

	u, err := url.Parse(strings.TrimSpace(domain.SanitizeNUL(rawURL)))
	if err != nil {
		return false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "" {
		return false
	}
	normLabel := strings.TrimPrefix(strings.ToLower(s), "www.")
	return normLabel == host
}

// MarkdownToText strips Markdown images, removes citation pills, unwraps normal links to their labels,
// and strips **, __, backticks, ATX headings, and unordered list markers while preserving indentation.
func MarkdownToText(markdown string) string {
	s := domain.SanitizeNUL(markdown)
	if s == "" {
		return ""
	}
	s = markdownImageRe.ReplaceAllString(s, "")
	s = replaceMarkdownLinks(s)
	s = markdownInlineReplacer.Replace(s)
	s = markdownHeadingRe.ReplaceAllString(s, "")
	s = markdownUnorderedListRe.ReplaceAllString(s, "$1")
	return s
}

// NormalizeCitations validates, cleans, deduplicates, and ranks candidate citations in first-seen 1-based order.
// It accepts only safe http(s) URLs without userinfo up to 16,384 bytes, drops *.google.com redirects across all
// origins, strips #fragments and tracking query parameters (utm_*, gclid, fbclid, msclkid), re-encodes remaining
// query parameters deterministically, backfills nil titles from later duplicates, and lowercases Domain.
func NormalizeCitations(candidates []RawCitation) []Source {
	out := make([]Source, 0, len(candidates))
	seen := make(map[string]int, len(candidates))

	for _, c := range candidates {
		raw := strings.TrimSpace(domain.SanitizeNUL(c.URL))
		if raw == "" || len(raw) > maxCitationURLLen {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			continue
		}
		if u.User != nil {
			continue
		}
		host := strings.ToLower(u.Hostname())
		if host == "" || len(host) > maxCitationDomainLen {
			continue
		}
		if isGoogleHost(host) {
			continue
		}

		u.Scheme = scheme
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(host, port)
		} else if strings.Contains(host, ":") {
			u.Host = "[" + host + "]"
		} else {
			u.Host = host
		}

		u.Fragment = ""
		u.RawFragment = ""
		if u.RawQuery != "" {
			q := u.Query()
			for k := range q {
				if isTrackingQueryParam(k) {
					delete(q, k)
				}
			}
			u.RawQuery = q.Encode()
		}
		if u.RawQuery == "" {
			u.ForceQuery = false
		}

		normalizedURL := u.String()
		if normalizedURL == "" || len(normalizedURL) > maxCitationURLLen {
			continue
		}

		titlePtr := sanitizeTitlePtr(c.Title)
		if idx, exists := seen[normalizedURL]; exists {
			if out[idx].Title == nil && titlePtr != nil {
				out[idx].Title = titlePtr
			}
			continue
		}

		seen[normalizedURL] = len(out)
		out = append(out, Source{
			URL:          normalizedURL,
			Domain:       host,
			Title:        titlePtr,
			Rank:         len(out) + 1,
			SourceOrigin: normalizeSourceOrigin(c.Origin),
		})
	}
	return out
}

// ParseAIOverviewAnswer parses a Track B (google_ai_overview / google_ai_mode) task result payload
// offline into a normalized ParsedAnswer.
func ParseAIOverviewAnswer(taskResult json.RawMessage) ParsedAnswer {
	rawMD, refs, rawOverview, found := ExtractAIOverviewAnswer(taskResult)
	if !found {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			Sources:         []Source{},
			RawMetadataJSON: json.RawMessage("{}"),
		}
	}

	inlineLinks := ExtractLinkedPages(rawMD)
	candidates := make([]RawCitation, 0, len(refs)+len(inlineLinks))
	candidates = append(candidates, refs...)
	candidates = append(candidates, inlineLinks...)
	sources := NormalizeCitations(candidates)

	return buildParsedAnswer(rawMD, sources, rawOverview, nil)
}

type llmScraperItemPayload struct {
	Markdown   string               `json:"markdown"`
	Text       string               `json:"text"`
	Sources    []rawCitationPayload `json:"sources"`
	References []rawCitationPayload `json:"references"`
}

type llmScraperResultPayload struct {
	Model      string                  `json:"model"`
	ModelName  string                  `json:"model_name"`
	Markdown   string                  `json:"markdown"`
	Sources    []rawCitationPayload    `json:"sources"`
	References []rawCitationPayload    `json:"references"`
	Items      []llmScraperItemPayload `json:"items"`
}

// ParseLLMScraperAnswer parses a Track A (chatgpt / gemini LLM Scraper) task result payload
// offline into a normalized ParsedAnswer.
func ParseLLMScraperAnswer(taskResult json.RawMessage) ParsedAnswer {
	cleanedInput := bytes.TrimSpace(domain.SanitizeNULJSON(taskResult))
	if len(cleanedInput) == 0 || !json.Valid(cleanedInput) {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			Sources:         []Source{},
			RawMetadataJSON: json.RawMessage("{}"),
		}
	}

	var payload llmScraperResultPayload
	if err := json.Unmarshal(cleanedInput, &payload); err != nil {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			Sources:         []Source{},
			RawMetadataJSON: json.RawMessage("{}"),
		}
	}

	rawMD := domain.SanitizeNUL(payload.Markdown)
	if strings.TrimSpace(rawMD) == "" {
		parts := make([]string, 0, len(payload.Items))
		for _, item := range payload.Items {
			part := domain.SanitizeNUL(item.Markdown)
			if strings.TrimSpace(part) == "" {
				part = domain.SanitizeNUL(item.Text)
			}
			if strings.TrimSpace(part) != "" {
				parts = append(parts, part)
			}
		}
		rawMD = strings.Join(parts, "\n\n")
	}

	candidates := make([]RawCitation, 0, len(payload.Sources)+len(payload.References))
	candidates = appendRawCitations(candidates, payload.Sources, SourceOriginReference)
	candidates = appendRawCitations(candidates, payload.References, SourceOriginReference)
	for _, item := range payload.Items {
		candidates = appendRawCitations(candidates, item.Sources, SourceOriginReference)
		candidates = appendRawCitations(candidates, item.References, SourceOriginReference)
	}
	candidates = append(candidates, ExtractLinkedPages(rawMD)...)

	sources := NormalizeCitations(candidates)
	modelName := firstNonEmptySanitizedPtr(payload.Model, payload.ModelName)
	rawMeta := sanitizeMetadataObject(cleanedInput)

	return buildParsedAnswer(rawMD, sources, rawMeta, modelName)
}

type llmResponseSectionPayload struct {
	Type        string               `json:"type"`
	Text        string               `json:"text"`
	Annotations []rawCitationPayload `json:"annotations"`
}

type llmResponseItemPayload struct {
	Type     string                      `json:"type"`
	Sections []llmResponseSectionPayload `json:"sections"`
}

type llmResponseResultPayload struct {
	ModelName string                   `json:"model_name"`
	Model     string                   `json:"model"`
	Items     []llmResponseItemPayload `json:"items"`
}

// ParseLLMResponseAnswer parses a Track C (claude / perplexity live LLM Responses) task result payload
// offline by concatenating non-empty section.text entries from item.type == "message" separated by "\n\n"
// and normalizing section.annotations[] with source_origin = "annotation".
func ParseLLMResponseAnswer(taskResult json.RawMessage) ParsedAnswer {
	cleanedInput := bytes.TrimSpace(domain.SanitizeNULJSON(taskResult))
	if len(cleanedInput) == 0 || !json.Valid(cleanedInput) {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			Sources:         []Source{},
			RawMetadataJSON: json.RawMessage("{}"),
		}
	}

	var payload llmResponseResultPayload
	if err := json.Unmarshal(cleanedInput, &payload); err != nil {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			Sources:         []Source{},
			RawMetadataJSON: json.RawMessage("{}"),
		}
	}

	var parts []string
	var candidates []RawCitation
	for _, item := range payload.Items {
		if item.Type != "message" {
			continue
		}
		for _, sec := range item.Sections {
			txt := domain.SanitizeNUL(sec.Text)
			if strings.TrimSpace(txt) != "" {
				parts = append(parts, txt)
			}
			candidates = appendRawCitations(candidates, sec.Annotations, SourceOriginAnnotation)
		}
	}

	rawMD := domain.SanitizeNUL(strings.Join(parts, "\n\n"))
	sources := NormalizeCitations(candidates)
	modelName := firstNonEmptySanitizedPtr(payload.ModelName, payload.Model)
	rawMeta := sanitizeMetadataObject(cleanedInput)

	return buildParsedAnswer(rawMD, sources, rawMeta, modelName)
}

func buildParsedAnswer(rawMD string, sources []Source, rawMeta json.RawMessage, modelName *string) ParsedAnswer {
	sanitizedRaw := domain.SanitizeNUL(rawMD)
	cleanedText := MarkdownToText(sanitizedRaw)
	if sources == nil {
		sources = []Source{}
	}
	meta := sanitizeMetadataObject(rawMeta)

	if strings.TrimSpace(cleanedText) == "" {
		return ParsedAnswer{
			OutcomeStatus:   OutcomeStatusNoAnswer,
			RawMarkdown:     nil,
			CleanedText:     nil,
			Sources:         sources,
			RawMetadataJSON: meta,
			ModelName:       modelName,
		}
	}

	return ParsedAnswer{
		OutcomeStatus:   OutcomeStatusAnswered,
		RawMarkdown:     &sanitizedRaw,
		CleanedText:     &cleanedText,
		Sources:         sources,
		RawMetadataJSON: meta,
		ModelName:       modelName,
	}
}

func appendRawCitations(dst []RawCitation, items []rawCitationPayload, origin string) []RawCitation {
	for _, item := range items {
		rawURL := strings.TrimSpace(domain.SanitizeNUL(item.URL))
		if rawURL == "" {
			continue
		}
		dst = append(dst, RawCitation{
			URL:    rawURL,
			Title:  sanitizeTitlePtr(item.Title),
			Origin: origin,
		})
	}
	return dst
}

func replaceMarkdownLinks(s string) string {
	locs := markdownLinkRe.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, loc := range locs {
		b.WriteString(s[last:loc[0]])
		label := s[loc[2]:loc[3]]
		rawURL := s[loc[4]:loc[5]]
		if !IsCitationPill(label, rawURL) {
			b.WriteString(label)
		}
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func isASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isGoogleHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "google.com" || strings.HasSuffix(h, ".google.com")
}

func isTrackingQueryParam(key string) bool {
	lower := strings.ToLower(key)
	if strings.HasPrefix(lower, "utm_") {
		return true
	}
	switch lower {
	case "gclid", "fbclid", "msclkid":
		return true
	default:
		return false
	}
}

func normalizeSourceOrigin(origin string) string {
	switch strings.TrimSpace(domain.SanitizeNUL(origin)) {
	case SourceOriginReference:
		return SourceOriginReference
	case SourceOriginInlineLink:
		return SourceOriginInlineLink
	case SourceOriginAnnotation:
		return SourceOriginAnnotation
	default:
		return SourceOriginReference
	}
}

func sanitizeTitlePtr(in *string) *string {
	if in == nil {
		return nil
	}
	cleaned := strings.TrimSpace(domain.SanitizeNUL(*in))
	if cleaned == "" {
		return nil
	}
	cleaned = truncateRunes(cleaned, maxCitationTitleRunes)
	return &cleaned
}

func firstNonEmptySanitizedPtr(values ...string) *string {
	for _, v := range values {
		cleaned := strings.TrimSpace(domain.SanitizeNUL(v))
		if cleaned != "" {
			return &cleaned
		}
	}
	return nil
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func sanitizeMetadataObject(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	cleaned := bytes.TrimSpace(domain.SanitizeNULJSON(raw))
	if len(cleaned) == 0 || cleaned[0] != '{' || !json.Valid(cleaned) {
		return json.RawMessage("{}")
	}
	out := make([]byte, len(cleaned))
	copy(out, cleaned)
	return json.RawMessage(out)
}
