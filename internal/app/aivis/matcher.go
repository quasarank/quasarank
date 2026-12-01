package aivis

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"

	"github.com/quasarank/quasarank/internal/domain"
)

var (
	urlOrEmailMaskRe = regexp.MustCompile(`(?i)(?:https?://|www\.)[^\s<>]+|[\p{L}\p{N}._%+-]+@[\p{L}\p{N}.-]+\.[\p{L}]{2,}`)
	bareHostTokenRe  = regexp.MustCompile(`[\p{L}\p{N}._-]+(?:/[^\s<>()\[\]{}"',;!?]*)?`)
)

// MaskURLsAndEmails replaces URL and email occurrences with ASCII spaces matching each
// match's exact UTF-16 code-unit length so all surrounding prose keeps its original
// JavaScript String.prototype.slice UTF-16 offsets.
func MaskURLsAndEmails(text string) string {
	if text == "" {
		return ""
	}
	return urlOrEmailMaskRe.ReplaceAllStringFunc(text, func(match string) string {
		return strings.Repeat(" ", utf16CodeUnitLen(match))
	})
}

// MentionSpans locates all word-boundary-verified occurrences of candidate terms in cleanedText
// after equal-length URL/email masking and Unicode NFD decomposition, returning deduplicated,
// sorted, non-enclosed half-open UTF-16 code-unit spans [Start, End).
func MentionSpans(cleanedText string, terms []string) []domain.AIVisibilityTextSpan {
	if cleanedText == "" || len(terms) == 0 {
		return []domain.AIVisibilityTextSpan{}
	}

	maskedProse := MaskURLsAndEmails(cleanedText)

	// Step 2: Decompose maskedProse rune-by-rune to NFD while recording each decomposed rune's
	// original [origStartUTF16, origEndUTF16) range in cleanedText.
	nfdRunes := make([]rune, 0, len(maskedProse))
	origStartUTF16 := make([]int, 0, len(maskedProse))
	origEndUTF16 := make([]int, 0, len(maskedProse))
	utf16Offset := 0
	for _, r := range maskedProse {
		rLen16 := utf16RuneLen(r)
		decomp := norm.NFD.String(string(r))
		for _, dr := range decomp {
			nfdRunes = append(nfdRunes, dr)
			origStartUTF16 = append(origStartUTF16, utf16Offset)
			origEndUTF16 = append(origEndUTF16, utf16Offset+rLen16)
		}
		utf16Offset += rLen16
	}
	if len(nfdRunes) == 0 {
		return []domain.AIVisibilityTextSpan{}
	}

	// Lowercase nfdRunes rune-by-rune preserving 1:1 rune indexing and building byte->rune map.
	var lowerBuf strings.Builder
	lowerBuf.Grow(len(maskedProse))
	byteToRuneIdx := make([]int, 0, len(maskedProse)+1)
	for i, dr := range nfdRunes {
		lr := unicode.ToLower(dr)
		rBytes := utf8.RuneLen(lr)
		if rBytes < 0 {
			lr = utf8.RuneError
			rBytes = utf8.RuneLen(lr)
		}
		for range rBytes {
			byteToRuneIdx = append(byteToRuneIdx, i)
		}
		lowerBuf.WriteRune(lr)
	}
	byteToRuneIdx = append(byteToRuneIdx, len(nfdRunes))
	nfdLowerStr := lowerBuf.String()

	// Step 3: Compile unique normalized term patterns and scan with explicit word-boundary verification.
	seenPatterns := make(map[string]struct{}, len(terms))
	seenSpans := make(map[domain.AIVisibilityTextSpan]struct{})
	spans := make([]domain.AIVisibilityTextSpan, 0)

	for _, rawTerm := range terms {
		normTerm := normalizeTermToNFDLower(rawTerm)
		if normTerm == "" {
			continue
		}
		fields := strings.Fields(normTerm)
		if len(fields) == 0 {
			continue
		}
		quoted := make([]string, len(fields))
		for i, f := range fields {
			quoted[i] = regexp.QuoteMeta(f)
		}
		pattern := strings.Join(quoted, `[\s\p{Zs}]+`)
		if _, dup := seenPatterns[pattern]; dup {
			continue
		}
		seenPatterns[pattern] = struct{}{}

		re, err := regexp.Compile(pattern)
		if err != nil {
			continue
		}

		for pos := 0; pos < len(nfdLowerStr); {
			loc := re.FindStringIndex(nfdLowerStr[pos:])
			if loc == nil {
				break
			}
			absStart := pos + loc[0]
			absEnd := pos + loc[1]
			if absEnd > absStart {
				rStart := byteToRuneIdx[absStart]
				rEnd := byteToRuneIdx[absEnd]
				leftOK := rStart == 0 || !isWordRune(nfdRunes[rStart-1])
				rightOK := rEnd == len(nfdRunes) || !isWordRune(nfdRunes[rEnd])
				if leftOK && rightOK {
					span := domain.AIVisibilityTextSpan{
						Start: origStartUTF16[rStart],
						End:   origEndUTF16[rEnd-1],
					}
					if _, exists := seenSpans[span]; !exists {
						seenSpans[span] = struct{}{}
						spans = append(spans, span)
					}
				}
			}
			_, width := utf8.DecodeRuneInString(nfdLowerStr[absStart:])
			if width <= 0 {
				width = 1
			}
			pos = absStart + width
		}
	}

	if len(spans) <= 1 {
		return spans
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].Start != spans[j].Start {
			return spans[i].Start < spans[j].Start
		}
		return spans[i].End > spans[j].End
	})

	filtered := make([]domain.AIVisibilityTextSpan, 0, len(spans))
	maxEnd := -1
	for _, span := range spans {
		// Because spans are ordered by Start ASC, End DESC, an earlier kept span encloses
		// span iff its End >= span.End.
		if span.End <= maxEnd {
			continue
		}
		filtered = append(filtered, span)
		maxEnd = span.End
	}
	return filtered
}

// OwnedDomain reports whether citationHost belongs to brandDomain (exact host or subdomain),
// lowercasing both and stripping leading "www." while rejecting lookalike hosts such as
// acme.io.evil.example or notacme.io.
func OwnedDomain(citationHost, brandDomain string) bool {
	host := normalizeBareHost(citationHost)
	dom := normalizeBareHost(brandDomain)
	if host == "" || dom == "" {
		return false
	}
	return host == dom || strings.HasSuffix(host, "."+dom)
}

// BrandMatchTerms builds the deduplicated candidate prose-matching terms (>= 2 runes)
// for spec, applying the target-brand "Default" guard and appending the registrable root
// domain stem when label is a bare registrable root domain matching brand_domain's stem.
func BrandMatchTerms(spec domain.AIVisibilityBrandSpec) []string {
	normSpec := normalizeBrandSpec(spec)
	label := normSpec.Name
	brandDomain := normSpec.Domain

	candidates := make([]string, 0, 3+len(normSpec.Aliases))
	if label != "" {
		candidates = append(candidates, label)
	}
	if brandDomain != "" {
		candidates = append(candidates, brandDomain)
	}
	candidates = append(candidates, normSpec.Aliases...)

	if labelStem, ok := rootDomainStem(label); ok {
		if domStem, domOK := rootDomainStem(brandDomain); domOK && labelStem == domStem {
			candidates = append(candidates, labelStem)
		}
	}

	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
		if utf8.RuneCountInString(trimmed) < 2 {
			continue
		}
		key := normalizeTermToNFDLower(trimmed)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// ResolveTargetBrand resolves target brand identity using precedence
// COALESCE(tracker.target_brand_name, project.brand_name, project.name) and
// COALESCE(tracker.target_brand_domain, project.domain), applying the "Default" guard
// so an auto-created "Default" project substitutes its normalized domain.
func ResolveTargetBrand(projectName string, projectBrandName, projectDomain *string, tracker *Tracker) domain.AIVisibilityBrandSpec {
	var rawDomain string
	if tracker != nil && tracker.TargetBrandDomain != nil {
		rawDomain = *tracker.TargetBrandDomain
	}
	targetDomain := normalizeBareHost(rawDomain)
	if targetDomain == "" && projectDomain != nil {
		targetDomain = normalizeBareHost(*projectDomain)
	}

	var name string
	if tracker != nil && tracker.TargetBrandName != nil {
		name = strings.TrimSpace(domain.SanitizeNUL(*tracker.TargetBrandName))
	}
	if name == "" && projectBrandName != nil {
		name = strings.TrimSpace(domain.SanitizeNUL(*projectBrandName))
	}
	if name == "" {
		name = strings.TrimSpace(domain.SanitizeNUL(projectName))
	}

	if isDefaultProjectName(name) {
		name = targetDomain
	}
	if name == "" {
		name = targetDomain
	}

	var aliases []string
	if tracker != nil && len(tracker.BrandAliases) > 0 {
		aliases = cleanAliases(tracker.BrandAliases)
	}

	return domain.AIVisibilityBrandSpec{
		Name:     name,
		Domain:   targetDomain,
		Aliases:  aliases,
		IsTarget: true,
	}
}

// ResolveBrandSpecs builds the ordered brand specification list [targetBrand, ...competitors]
// for an observation, preferring tracker-level competitor overrides when present and otherwise
// falling back to projectCompetitors, deduplicated by normalized bare domain.
func ResolveBrandSpecs(project ProjectMeta, tracker *Tracker, projectCompetitors []ProjectCompetitor) []domain.AIVisibilityBrandSpec {
	target := ResolveTargetBrand(project.Name, project.BrandName, project.Domain, tracker)

	specs := make([]domain.AIVisibilityBrandSpec, 0, 1+len(projectCompetitors))
	seenDomains := make(map[string]struct{}, 1+len(projectCompetitors))
	if target.Domain != "" || target.Name != "" {
		specs = append(specs, target)
		if target.Domain != "" {
			seenDomains[target.Domain] = struct{}{}
		}
	}

	if tracker != nil && len(tracker.Competitors) > 0 {
		for _, comp := range tracker.Competitors {
			dom := normalizeBareHost(comp.Domain)
			if dom == "" {
				continue
			}
			if _, exists := seenDomains[dom]; exists {
				continue
			}
			seenDomains[dom] = struct{}{}
			name := strings.TrimSpace(domain.SanitizeNUL(comp.Name))
			if name == "" {
				name = dom
			}
			specs = append(specs, domain.AIVisibilityBrandSpec{
				Name:     name,
				Domain:   dom,
				Aliases:  cleanAliases(comp.Aliases),
				IsTarget: false,
			})
		}
		return specs
	}

	for _, comp := range projectCompetitors {
		dom := normalizeBareHost(comp.Domain)
		if dom == "" {
			continue
		}
		if _, exists := seenDomains[dom]; exists {
			continue
		}
		seenDomains[dom] = struct{}{}
		var name string
		if comp.Name != nil {
			name = strings.TrimSpace(domain.SanitizeNUL(*comp.Name))
		}
		if name == "" {
			name = dom
		}
		specs = append(specs, domain.AIVisibilityBrandSpec{
			Name:     name,
			Domain:   dom,
			IsTarget: false,
		})
	}
	return specs
}

// PromptIsBranded reports whether promptText references the target brand by name/alias
// (skipping the auto-created "Default" project name) or by bare target.Domain with strict
// domain boundaries.
func PromptIsBranded(promptText string, target domain.AIVisibilityBrandSpec) bool {
	if strings.TrimSpace(promptText) == "" {
		return false
	}

	bareDomain := normalizeBareHost(target.Domain)
	name := strings.TrimSpace(domain.SanitizeNUL(target.Name))

	proseTerms := make([]string, 0, 1+len(target.Aliases))
	if name != "" && !isDefaultProjectName(name) {
		// When target.Name equals target.Domain, defer to strict domain-boundary matching below
		// so lookalikes such as acme.io.evil.example are never accepted as prose mentions.
		if bareDomain == "" || !strings.EqualFold(normalizeBareHost(name), bareDomain) {
			proseTerms = append(proseTerms, name)
		}
	}
	for _, alias := range target.Aliases {
		trimmed := strings.TrimSpace(domain.SanitizeNUL(alias))
		if trimmed == "" || isDefaultProjectName(trimmed) {
			continue
		}
		if bareDomain != "" && strings.EqualFold(normalizeBareHost(trimmed), bareDomain) {
			continue
		}
		proseTerms = append(proseTerms, trimmed)
	}
	if len(proseTerms) > 0 {
		proseText := promptText
		if bareDomain != "" {
			proseText = maskTokensContainingDomain(proseText, bareDomain)
		}
		if len(MentionSpans(proseText, proseTerms)) > 0 {
			return true
		}
	}

	return containsDomainWithStrictBoundaries(promptText, bareDomain)
}

func maskTokensContainingDomain(text, bareDomain string) string {
	if text == "" || bareDomain == "" {
		return text
	}
	lowerDom := strings.ToLower(bareDomain)
	return bareHostTokenRe.ReplaceAllStringFunc(text, func(tok string) string {
		if strings.Contains(strings.ToLower(tok), lowerDom) {
			return strings.Repeat(" ", utf16CodeUnitLen(tok))
		}
		return tok
	})
}

// DeriveMatchSource maps (mentioned, cited) to the canonical ai_matches.match_source enum.
func DeriveMatchSource(mentioned, cited bool) string {
	switch {
	case mentioned && cited:
		return MatchSourceBoth
	case mentioned:
		return MatchSourceProse
	case cited:
		return MatchSourceCitation
	default:
		return MatchSourceNone
	}
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r) || r == '_'
}

func isDefaultProjectName(name string) bool {
	return strings.EqualFold(strings.TrimSpace(domain.SanitizeNUL(name)), "default")
}

func utf16RuneLen(r rune) int {
	n := utf16.RuneLen(r)
	if n < 0 {
		return 1
	}
	return n
}

func utf16CodeUnitLen(s string) int {
	n := 0
	for _, r := range s {
		n += utf16RuneLen(r)
	}
	return n
}

func normalizeTermToNFDLower(term string) string {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(term))
	if trimmed == "" {
		return ""
	}
	nfd := norm.NFD.String(trimmed)
	var b strings.Builder
	b.Grow(len(nfd))
	for _, r := range nfd {
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func normalizeBareHost(raw string) string {
	s := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if s == "" || s == "www." {
		return ""
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return ""
	}

	var host string
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.User != nil {
			return ""
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return ""
		}
		host = u.Hostname()
	} else if strings.ContainsAny(s, "/:?#@") {
		u, err := url.Parse("https://" + s)
		if err != nil || u.User != nil {
			return ""
		}
		host = u.Hostname()
	} else {
		host = s
	}

	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	host = strings.TrimPrefix(host, "www.")
	host = strings.TrimSuffix(host, ".")
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\@") {
		return ""
	}
	return host
}

func rootDomainStem(raw string) (string, bool) {
	host := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\:@?#") {
		return "", false
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || strings.HasPrefix(host, "www.") {
		return "", false
	}
	etld, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil || etld != host {
		return "", false
	}
	stem, _, ok := strings.Cut(etld, ".")
	if !ok || stem == "" {
		return "", false
	}
	return stem, true
}

func cleanAliases(aliases []string) []string {
	if len(aliases) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(aliases))
	out := make([]string, 0, len(aliases))
	for _, raw := range aliases {
		trimmed := strings.TrimSpace(domain.SanitizeNUL(raw))
		if trimmed == "" {
			continue
		}
		key := normalizeTermToNFDLower(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeBrandSpec(spec domain.AIVisibilityBrandSpec) domain.AIVisibilityBrandSpec {
	dom := normalizeBareHost(spec.Domain)
	name := strings.TrimSpace(domain.SanitizeNUL(spec.Name))
	if spec.IsTarget && isDefaultProjectName(name) {
		name = dom
	}
	if name == "" {
		name = dom
	}
	return domain.AIVisibilityBrandSpec{
		Name:     name,
		Domain:   dom,
		Aliases:  cleanAliases(spec.Aliases),
		IsTarget: spec.IsTarget,
	}
}

func containsDomainWithStrictBoundaries(text, bareDomain string) bool {
	if text == "" || bareDomain == "" {
		return false
	}
	textRunes := []rune(text)
	lowerText := make([]rune, len(textRunes))
	for i, r := range textRunes {
		lowerText[i] = unicode.ToLower(r)
	}
	domRunes := []rune(strings.ToLower(bareDomain))
	dLen := len(domRunes)
	if dLen == 0 || len(lowerText) < dLen {
		return false
	}
	for i := 0; i <= len(lowerText)-dLen; i++ {
		if lowerText[i] != domRunes[0] {
			continue
		}
		matched := true
		for j := 1; j < dLen; j++ {
			if lowerText[i+j] != domRunes[j] {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		leftOK := i == 0 || (!isWordRune(textRunes[i-1]) && textRunes[i-1] != '-')
		rightOK := i+dLen == len(textRunes) || (!isWordRune(textRunes[i+dLen]) && textRunes[i+dLen] != '.' && textRunes[i+dLen] != '-')
		if leftOK && rightOK {
			return true
		}
	}
	return false
}
