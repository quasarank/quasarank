package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/net/html"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// MaxHTMLBytes caps how many raw HTML bytes AnalyzeHTML reads from one response (1 MiB).
	MaxHTMLBytes = 1 << 20
	// MaxExtractedLinks caps deduplicated extracted links per page.
	MaxExtractedLinks = 1000
	// MaxExtractedImages caps extracted <img> elements per page.
	MaxExtractedImages = 1000
	// MaxAnchorChars caps extracted anchor text length in Unicode runes.
	MaxAnchorChars = 200
	// MaxExtHTMLSnippetBytes caps optional HTML snippets cached for audit.page_analyzer_ext (32 KiB).
	MaxExtHTMLSnippetBytes = 32 << 10
)

// PageLink represents one normalized, deduplicated outgoing link extracted from a page.
type PageLink struct {
	TargetURL  string  `json:"targetUrl"`
	Anchor     *string `json:"anchor"`
	IsInternal bool    `json:"isInternal"`
	IsNofollow bool    `json:"isNofollow"`
}

// PageImage represents one <img> tag extracted from a page.
// A nil Alt denotes an absent alt attribute (missing alt), whereas a pointer to ""
// denotes decorative alt="" markup and is valid.
type PageImage struct {
	Src *string `json:"src"`
	Alt *string `json:"alt"`
}

// PageAnalysis holds SEO metadata, visible text, headings, images, links, and
// app-shell signals extracted in a single streaming pass over HTML.
type PageAnalysis struct {
	URL               string
	StatusCode        int
	RedirectURL       *string
	ResponseTimeMs    int
	Title             string
	MetaDescription   string
	Canonical         *string
	RobotsMeta        *string
	OGTitle           *string
	OGDescription     *string
	OGImage           *string
	H1s               []string
	HeadingOrder      []int
	WordCount         int
	BodyText          string
	JavascriptShell   bool
	Images            []PageImage
	Links             []PageLink
	HasStructuredData bool
	HreflangTags      []string
}

// CrawledPageResult holds the complete analyzed result for one crawled URL.
type CrawledPageResult struct {
	ID                 string
	URL                string
	StatusCode         int
	FetchClass         domain.FetchClass
	RedirectURL        *string
	Title              string
	MetaDescription    string
	CanonicalURL       *string
	RobotsMeta         *string
	XRobotsTag         *string
	HeaderCanonicalURL *string
	OGTitle            *string
	OGDescription      *string
	OGImage            *string
	H1Count            int
	H2Count            int
	H3Count            int
	H4Count            int
	H5Count            int
	H6Count            int
	HeadingOrder       []int
	WordCount          int
	ContentHash        *string
	IsHTML             bool
	JavascriptShell    bool
	HTMLBytes          int
	RateLimited        bool
	ImagesTotal        int
	ImagesMissingAlt   int
	Images             []PageImage
	Links              []PageLink
	HasStructuredData  bool
	HreflangTags       []string
	IsIndexable        bool
	ResponseTimeMs     int
	CrawlDepth         *int
	InSitemap          bool
}

var nonContentTags = map[string]struct{}{
	"script":   {},
	"style":    {},
	"noscript": {},
	"svg":      {},
}

var appRootIDs = map[string]struct{}{
	"root":   {},
	"app":    {},
	"__next": {},
	"__nuxt": {},
}

var headingLevels = map[string]int{
	"h1": 1,
	"h2": 2,
	"h3": 3,
	"h4": 4,
	"h5": 5,
	"h6": 6,
}

var blockTags = map[string]struct{}{
	"address":    {},
	"article":    {},
	"aside":      {},
	"blockquote": {},
	"br":         {},
	"caption":    {},
	"dd":         {},
	"details":    {},
	"dialog":     {},
	"div":        {},
	"dl":         {},
	"dt":         {},
	"fieldset":   {},
	"figcaption": {},
	"figure":     {},
	"footer":     {},
	"form":       {},
	"h1":         {},
	"h2":         {},
	"h3":         {},
	"h4":         {},
	"h5":         {},
	"h6":         {},
	"header":     {},
	"hgroup":     {},
	"hr":         {},
	"li":         {},
	"main":       {},
	"nav":        {},
	"ol":         {},
	"p":          {},
	"pre":        {},
	"section":    {},
	"summary":    {},
	"table":      {},
	"td":         {},
	"th":         {},
	"tr":         {},
	"ul":         {},
}

type openAnchorState struct {
	href string
	rel  string
	text strings.Builder
}

// countingNULStripReader strips 0x00 bytes in-place before HTML tokenization
// while recording the exact raw byte count read from the underlying reader.
type countingNULStripReader struct {
	r         io.Reader
	bytesRead int
}

func (c *countingNULStripReader) Read(p []byte) (int, error) {
	for {
		n, err := c.r.Read(p)
		if n > 0 {
			c.bytesRead += n
			out := 0
			for i := 0; i < n; i++ {
				if p[i] != 0 {
					p[out] = p[i]
					out++
				}
			}
			if out > 0 {
				return out, err
			}
			if err != nil {
				return 0, err
			}
			continue
		}
		return 0, err
	}
}

// AnalyzeHTML streams up to MaxHTMLBytes from r through golang.org/x/net/html's
// tokenizer without allocating a DOM tree, returning extracted SEO metadata,
// raw bytes read, and any non-EOF read error.
func AnalyzeHTML(r io.Reader, pageURL string, statusCode int, responseTimeMs int, redirectURL *string) (PageAnalysis, int, error) {
	result := PageAnalysis{
		URL:            pageURL,
		StatusCode:     statusCode,
		RedirectURL:    redirectURL,
		ResponseTimeMs: responseTimeMs,
		H1s:            make([]string, 0),
		HeadingOrder:   make([]int, 0),
		Images:         make([]PageImage, 0),
		Links:          make([]PageLink, 0),
		HreflangTags:   make([]string, 0),
	}
	if r == nil {
		return result, 0, nil
	}

	cr := &countingNULStripReader{r: io.LimitReader(r, MaxHTMLBytes)}
	z := html.NewTokenizer(cr)

	var (
		titleBuf           strings.Builder
		titleDepth         int
		titleDone          bool
		noscriptDepth      int
		suppressDepth      int
		bodyDepth          int
		headDepth          int
		sawBody            bool
		metaDescriptionSet bool
		hasAppRoot         bool
		hasExecutable      bool

		bodyBuf     strings.Builder
		fallbackBuf strings.Builder
		openH1      *strings.Builder
		openAnchor  *openAnchorState
	)

	linksByTarget := make(map[string]struct{})

	addVisibleText := func(s string) {
		if suppressDepth > 0 || s == "" {
			return
		}
		if bodyDepth > 0 {
			bodyBuf.WriteString(s)
		} else if headDepth == 0 {
			fallbackBuf.WriteString(s)
		}
	}

	closeAnchor := func() {
		if openAnchor == nil {
			return
		}
		oa := openAnchor
		openAnchor = nil
		if len(result.Links) >= MaxExtractedLinks {
			return
		}
		resolved, ok := NormalizeURL(oa.href, pageURL, false)
		if !ok {
			return
		}
		if _, exists := linksByTarget[resolved]; exists {
			return
		}
		linksByTarget[resolved] = struct{}{}

		collapsed := truncateRunes(collapseASCIIWhitespace(oa.text.String()), MaxAnchorChars)
		var anchorPtr *string
		if collapsed != "" {
			a := collapsed
			anchorPtr = &a
		}
		isNofollow := false
		for _, tok := range strings.Fields(strings.ToLower(oa.rel)) {
			if tok == "nofollow" {
				isNofollow = true
				break
			}
		}
		result.Links = append(result.Links, PageLink{
			TargetURL:  resolved,
			Anchor:     anchorPtr,
			IsInternal: IsSameOrigin(resolved, pageURL),
			IsNofollow: isNofollow,
		})
	}

	handleMetaTag := func(attrs map[string]string) {
		metaName := strings.ToLower(attrs["name"])
		switch {
		case metaName == "description":
			if !metaDescriptionSet {
				metaDescriptionSet = true
				result.MetaDescription = strings.TrimSpace(attrs["content"])
			}
		case metaName == "robots":
			if result.RobotsMeta == nil {
				if c, ok := attrs["content"]; ok {
					v := c
					result.RobotsMeta = &v
				}
			}
		case attrs["property"] == "og:title":
			if result.OGTitle == nil {
				if c, ok := attrs["content"]; ok {
					v := c
					result.OGTitle = &v
				}
			}
		case attrs["property"] == "og:description":
			if result.OGDescription == nil {
				if c, ok := attrs["content"]; ok {
					v := c
					result.OGDescription = &v
				}
			}
		case attrs["property"] == "og:image":
			if result.OGImage == nil {
				if c, ok := attrs["content"]; ok {
					v := c
					result.OGImage = &v
				}
			}
		}
	}

	handleLinkTag := func(attrs map[string]string) {
		rel := strings.ToLower(strings.TrimSpace(attrs["rel"]))
		switch rel {
		case "canonical":
			if result.Canonical == nil {
				if rawHref := strings.TrimSpace(attrs["href"]); rawHref != "" {
					if norm, ok := NormalizeURL(rawHref, pageURL, true); ok {
						result.Canonical = &norm
					} else {
						v := rawHref
						result.Canonical = &v
					}
				}
			}
		case "alternate":
			if hl := strings.TrimSpace(attrs["hreflang"]); hl != "" {
				result.HreflangTags = append(result.HreflangTags, hl)
			}
		}
	}

	handleOpenTag := func(tag string, attrs map[string]string) {
		if _, isNonContent := nonContentTags[tag]; isNonContent {
			suppressDepth++
		}
		if tag == "noscript" {
			noscriptDepth++
		}
		if noscriptDepth > 0 {
			return
		}
		if _, isBlock := blockTags[tag]; isBlock {
			addVisibleText(" ")
		}
		if (headDepth == 0 || tag == "body") && suppressDepth == 0 && !hasAppRoot {
			if tag == "app-root" {
				hasAppRoot = true
			} else if idVal, ok := attrs["id"]; ok {
				if _, isRoot := appRootIDs[idVal]; isRoot {
					hasAppRoot = true
				}
			}
		}

		switch tag {
		case "title":
			if !titleDone && suppressDepth == 0 {
				titleDepth++
			}
		case "head":
			headDepth++
		case "body":
			// In HTML5, </head> is optional when <body> opens; close <head> implicitly.
			headDepth = 0
			bodyDepth++
			sawBody = true
		case "meta":
			handleMetaTag(attrs)
		case "link":
			handleLinkTag(attrs)
		case "img":
			if len(result.Images) < MaxExtractedImages {
				var srcPtr, altPtr *string
				if s, ok := attrs["src"]; ok {
					v := s
					srcPtr = &v
				}
				if a, ok := attrs["alt"]; ok {
					v := a
					altPtr = &v
				}
				result.Images = append(result.Images, PageImage{
					Src: srcPtr,
					Alt: altPtr,
				})
			}
		case "script":
			scriptType := strings.ToLower(strings.TrimSpace(attrs["type"]))
			switch scriptType {
			case "", "module", "text/javascript", "application/javascript":
				hasExecutable = true
			case "application/ld+json":
				result.HasStructuredData = true
			}
		case "a":
			// HTML forbids nested <a>; implicitly close any currently open anchor first.
			closeAnchor()
			if href := attrs["href"]; href != "" && !isSkippedLinkProtocol(href) {
				openAnchor = &openAnchorState{
					href: href,
					rel:  attrs["rel"],
				}
			}
		}

		if level, ok := headingLevels[tag]; ok {
			result.HeadingOrder = append(result.HeadingOrder, level)
			if level == 1 && openH1 == nil {
				openH1 = &strings.Builder{}
			}
		}
	}

	handleCloseTag := func(tag string) {
		if _, isNonContent := nonContentTags[tag]; isNonContent && suppressDepth > 0 {
			suppressDepth--
		}
		if tag == "noscript" {
			if noscriptDepth > 0 {
				noscriptDepth--
			}
			return
		}
		if noscriptDepth > 0 {
			return
		}
		if _, isBlock := blockTags[tag]; isBlock {
			addVisibleText(" ")
		}
		switch tag {
		case "title":
			if titleDepth > 0 {
				titleDepth--
				if titleDepth == 0 {
					titleDone = true
				}
			}
		case "head":
			if headDepth > 0 {
				headDepth--
			}
		case "body":
			if bodyDepth > 0 {
				bodyDepth--
			}
		case "a":
			closeAnchor()
		case "h1":
			if openH1 != nil {
				result.H1s = append(result.H1s, strings.TrimSpace(openH1.String()))
				openH1 = nil
			}
		}
	}

	readAttrs := func(tag string, hasAttr bool) map[string]string {
		if !hasAttr {
			return nil
		}
		needsAttrs := false
		switch tag {
		case "meta", "link", "img", "script", "a":
			needsAttrs = true
		default:
			if !hasAppRoot && (headDepth == 0 || tag == "body") && suppressDepth == 0 {
				needsAttrs = true
			}
		}
		if !needsAttrs {
			return nil
		}
		attrs := make(map[string]string, 4)
		for more := true; more; {
			var k, v []byte
			k, v, more = z.TagAttr()
			key := string(k)
			if _, exists := attrs[key]; !exists {
				attrs[key] = string(v)
			}
		}
		return attrs
	}

	var readErr error
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				readErr = err
			}
			goto done

		case html.StartTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := string(nameBytes)
			attrs := readAttrs(tag, hasAttr)
			handleOpenTag(tag, attrs)

		case html.SelfClosingTagToken:
			nameBytes, hasAttr := z.TagName()
			tag := string(nameBytes)
			attrs := readAttrs(tag, hasAttr)
			handleOpenTag(tag, attrs)
			handleCloseTag(tag)

		case html.EndTagToken:
			nameBytes, _ := z.TagName()
			handleCloseTag(string(nameBytes))

		case html.TextToken:
			if suppressDepth > 0 {
				continue
			}
			text := string(z.Text())
			if titleDepth > 0 {
				titleBuf.WriteString(text)
				continue
			}
			if openH1 != nil {
				openH1.WriteString(text)
			}
			if openAnchor != nil {
				openAnchor.text.WriteString(text)
			}
			addVisibleText(text)
		}
	}

done:
	// Flush unclosed <a> or <h1> elements at EOF.
	closeAnchor()
	if openH1 != nil {
		result.H1s = append(result.H1s, strings.TrimSpace(openH1.String()))
		openH1 = nil
	}

	var rawBodyText string
	if sawBody {
		rawBodyText = bodyBuf.String()
	} else {
		rawBodyText = fallbackBuf.String()
	}
	result.Title = strings.TrimSpace(titleBuf.String())
	result.BodyText = collapseASCIIWhitespace(rawBodyText)
	result.WordCount = CountWords(result.BodyText)
	result.JavascriptShell = hasAppRoot &&
		hasExecutable &&
		result.WordCount < 20 &&
		len(result.HeadingOrder) == 0 &&
		len(result.Links) == 0 &&
		len(result.Images) == 0

	return result, cr.bytesRead, readErr
}

// BuildCrawledPageResult builds a complete CrawledPageResult from a fetched HTTP
// outcome, running AnalyzeHTML only for 2xx OK HTML responses.
func BuildCrawledPageResult(
	auditID uuid.UUID,
	url string,
	statusCode int,
	fetchClass domain.FetchClass,
	redirectURL *string,
	responseTimeMs int,
	xRobotsTag string,
	headerCanonicalURL *string,
	crawlDepth *int,
	inSitemap bool,
	isHTML bool,
	rawBody []byte,
	rateLimited bool,
) CrawledPageResult {
	cleanURL := postgres.SanitizeNUL(url)
	pageID := domain.DeterministicAuditRowID(auditID.String(), cleanURL)

	var xRobotsPtr *string
	if clean := strings.TrimSpace(postgres.SanitizeNUL(xRobotsTag)); clean != "" {
		v := clean
		xRobotsPtr = &v
	}

	var redirPtr *string
	if redirectURL != nil {
		if clean := strings.TrimSpace(postgres.SanitizeNUL(*redirectURL)); clean != "" {
			v := clean
			redirPtr = &v
		}
	}

	var hdrCanonPtr *string
	if headerCanonicalURL != nil {
		if clean := strings.TrimSpace(postgres.SanitizeNUL(*headerCanonicalURL)); clean != "" {
			v := clean
			hdrCanonPtr = &v
		}
	}

	var depthPtr *int
	if crawlDepth != nil {
		d := *crawlDepth
		depthPtr = &d
	}

	bodyLen := len(rawBody)
	if bodyLen > MaxHTMLBytes {
		bodyLen = MaxHTMLBytes
	}

	if !isHTML || fetchClass != domain.FetchClassOK || statusCode < 200 || statusCode >= 300 {
		return CrawledPageResult{
			ID:                 pageID,
			URL:                cleanURL,
			StatusCode:         statusCode,
			FetchClass:         fetchClass,
			RedirectURL:        redirPtr,
			XRobotsTag:         xRobotsPtr,
			HeaderCanonicalURL: hdrCanonPtr,
			HeadingOrder:       []int{},
			Images:             []PageImage{},
			Links:              []PageLink{},
			HreflangTags:       []string{},
			IsHTML:             false,
			HTMLBytes:          bodyLen,
			RateLimited:        rateLimited,
			IsIndexable:        false,
			ResponseTimeMs:     responseTimeMs,
			CrawlDepth:         depthPtr,
			InSitemap:          inSitemap,
		}
	}

	analysis, bytesRead, _ := AnalyzeHTML(bytes.NewReader(rawBody), cleanURL, statusCode, responseTimeMs, nil)

	var canonicalPtr *string
	if analysis.Canonical != nil && *analysis.Canonical != "" {
		rawCanon := postgres.SanitizeNUL(*analysis.Canonical)
		if norm, ok := NormalizeURL(rawCanon, cleanURL, true); ok {
			canonicalPtr = &norm
		} else if rawCanon != "" {
			canonicalPtr = &rawCanon
		}
	}

	robotsParts := make([]string, 0, 2)
	if analysis.RobotsMeta != nil && *analysis.RobotsMeta != "" {
		robotsParts = append(robotsParts, *analysis.RobotsMeta)
	}
	if xRobotsPtr != nil && *xRobotsPtr != "" {
		robotsParts = append(robotsParts, *xRobotsPtr)
	}
	combinedRobots := strings.ToLower(strings.Join(robotsParts, ","))
	isIndexable := !strings.Contains(combinedRobots, "noindex")

	h1Count := 0
	for _, h := range analysis.H1s {
		if len(h) > 0 {
			h1Count++
		}
	}
	var h2Count, h3Count, h4Count, h5Count, h6Count int
	for _, level := range analysis.HeadingOrder {
		switch level {
		case 2:
			h2Count++
		case 3:
			h3Count++
		case 4:
			h4Count++
		case 5:
			h5Count++
		case 6:
			h6Count++
		}
	}

	var contentHash *string
	if analysis.BodyText != "" && !analysis.JavascriptShell {
		sum := sha256.Sum256([]byte(analysis.BodyText))
		hexSum := hex.EncodeToString(sum[:])
		contentHash = &hexSum
	}

	imagesMissingAlt := 0
	for _, img := range analysis.Images {
		if img.Alt == nil {
			imagesMissingAlt++
		}
	}

	return CrawledPageResult{
		ID:                 pageID,
		URL:                cleanURL,
		StatusCode:         statusCode,
		FetchClass:         fetchClass,
		RedirectURL:        nil,
		Title:              postgres.SanitizeNUL(analysis.Title),
		MetaDescription:    postgres.SanitizeNUL(analysis.MetaDescription),
		CanonicalURL:       canonicalPtr,
		RobotsMeta:         sanitizeOptionalPtr(analysis.RobotsMeta),
		XRobotsTag:         xRobotsPtr,
		HeaderCanonicalURL: hdrCanonPtr,
		OGTitle:            sanitizeOptionalPtr(analysis.OGTitle),
		OGDescription:      sanitizeOptionalPtr(analysis.OGDescription),
		OGImage:            sanitizeOptionalPtr(analysis.OGImage),
		H1Count:            h1Count,
		H2Count:            h2Count,
		H3Count:            h3Count,
		H4Count:            h4Count,
		H5Count:            h5Count,
		H6Count:            h6Count,
		HeadingOrder:       analysis.HeadingOrder,
		WordCount:          analysis.WordCount,
		ContentHash:        contentHash,
		IsHTML:             true,
		JavascriptShell:    analysis.JavascriptShell,
		HTMLBytes:          bytesRead,
		RateLimited:        rateLimited,
		ImagesTotal:        len(analysis.Images),
		ImagesMissingAlt:   imagesMissingAlt,
		Images:             analysis.Images,
		Links:              analysis.Links,
		HasStructuredData:  analysis.HasStructuredData,
		HreflangTags:       analysis.HreflangTags,
		IsIndexable:        isIndexable,
		ResponseTimeMs:     responseTimeMs,
		CrawlDepth:         depthPtr,
		InSitemap:          inSitemap,
	}
}

// ToAuditPage maps a CrawledPageResult into a persisted domain.AuditPage row.
func (r CrawledPageResult) ToAuditPage(auditID uuid.UUID) domain.AuditPage {
	internalLinks := 0
	externalLinks := 0
	for _, link := range r.Links {
		if link.IsInternal {
			internalLinks++
		} else {
			externalLinks++
		}
	}

	var statusPtr *int
	if r.StatusCode > 0 {
		sc := r.StatusCode
		statusPtr = &sc
	}
	rt := r.ResponseTimeMs

	return domain.AuditPage{
		ID:                 r.ID,
		AuditID:            auditID,
		URL:                r.URL,
		StatusCode:         statusPtr,
		RedirectURL:        r.RedirectURL,
		Title:              nonEmptyStringPtr(r.Title),
		MetaDescription:    nonEmptyStringPtr(r.MetaDescription),
		CanonicalURL:       r.CanonicalURL,
		RobotsMeta:         r.RobotsMeta,
		OGTitle:            r.OGTitle,
		OGDescription:      r.OGDescription,
		OGImage:            r.OGImage,
		H1Count:            r.H1Count,
		H2Count:            r.H2Count,
		H3Count:            r.H3Count,
		H4Count:            r.H4Count,
		H5Count:            r.H5Count,
		H6Count:            r.H6Count,
		WordCount:          r.WordCount,
		ImagesTotal:        r.ImagesTotal,
		ImagesMissingAlt:   r.ImagesMissingAlt,
		InternalLinkCount:  internalLinks,
		ExternalLinkCount:  externalLinks,
		HasStructuredData:  r.HasStructuredData,
		IsIndexable:        r.IsIndexable,
		XRobotsTag:         r.XRobotsTag,
		HeaderCanonicalURL: r.HeaderCanonicalURL,
		CrawlDepth:         r.CrawlDepth,
		InSitemap:          r.InSitemap,
		ContentHash:        r.ContentHash,
		FetchClass:         r.FetchClass,
		ResponseTimeMs:     &rt,
	}
}

// InternalOutlinkTargets returns up to maxLinks deduplicated internal target URLs.
func (r CrawledPageResult) InternalOutlinkTargets(maxLinks int) []string {
	if maxLinks <= 0 {
		maxLinks = 500
	}
	targets := make([]string, 0, min(len(r.Links), maxLinks))
	seen := make(map[string]struct{}, len(r.Links))
	for _, l := range r.Links {
		if !l.IsInternal || l.TargetURL == "" {
			continue
		}
		if _, exists := seen[l.TargetURL]; exists {
			continue
		}
		seen[l.TargetURL] = struct{}{}
		targets = append(targets, l.TargetURL)
		if len(targets) >= maxLinks {
			break
		}
	}
	return targets
}

type scriptRunKind uint8

const (
	runNone scriptRunKind = iota
	runOtherWord
	runHan
	runHiragana
	runKatakana
	runThai
	runLao
	runKhmer
	runMyanmar
)

// CountWords counts visible words across both space-separated scripts and the
// 7 spaceless East/Southeast Asian scripts (Han, Hiragana, Katakana, Thai, Lao,
// Khmer, Myanmar) in pure Go without CGO.
func CountWords(bodyText string) int {
	total := 0
	for _, token := range strings.Fields(bodyText) {
		if !containsSpacelessScript(token) {
			total++
			continue
		}
		total += countSpacelessTokenWords(token)
	}
	return total
}

func containsSpacelessScript(s string) bool {
	for _, r := range s {
		if isSpacelessScriptRune(r) {
			return true
		}
	}
	return false
}

func isSpacelessScriptRune(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Thai, r) ||
		unicode.Is(unicode.Lao, r) ||
		unicode.Is(unicode.Khmer, r) ||
		unicode.Is(unicode.Myanmar, r)
}

func countSpacelessTokenWords(token string) int {
	words := 0
	curKind := runNone
	runRunes := 0
	baseLetters := 0

	flush := func() {
		if curKind == runNone || runRunes == 0 {
			curKind = runNone
			runRunes = 0
			baseLetters = 0
			return
		}
		switch curKind {
		case runOtherWord:
			words++
		case runHan:
			words += (runRunes + 1) / 2
		case runHiragana:
			if runRunes <= 3 {
				words++
			} else {
				words += (runRunes + 2) / 3
			}
		case runKatakana:
			if runRunes <= 6 {
				words++
			} else {
				words += (runRunes + 3) / 4
			}
		case runThai, runLao, runKhmer, runMyanmar:
			if baseLetters > 0 {
				n := (baseLetters + 3) / 4
				if n < 1 {
					n = 1
				}
				words += n
			}
		}
		curKind = runNone
		runRunes = 0
		baseLetters = 0
	}

	for _, r := range token {
		kind, isBaseLetter := classifyWordRune(r, curKind)
		if kind != curKind {
			flush()
			curKind = kind
		}
		if kind != runNone {
			runRunes++
			if isBaseLetter {
				baseLetters++
			}
		}
	}
	flush()
	return words
}

func classifyWordRune(r rune, curKind scriptRunKind) (scriptRunKind, bool) {
	if r == '\u30fc' {
		if curKind == runHiragana {
			return runHiragana, false
		}
		return runKatakana, false
	}

	switch {
	case unicode.Is(unicode.Han, r):
		return runHan, false
	case unicode.Is(unicode.Hiragana, r):
		return runHiragana, false
	case unicode.Is(unicode.Katakana, r):
		return runKatakana, false
	case unicode.Is(unicode.Thai, r):
		return classifySEAScriptRune(r, runThai)
	case unicode.Is(unicode.Lao, r):
		return classifySEAScriptRune(r, runLao)
	case unicode.Is(unicode.Khmer, r):
		return classifySEAScriptRune(r, runKhmer)
	case unicode.Is(unicode.Myanmar, r):
		return classifySEAScriptRune(r, runMyanmar)
	case unicode.IsLetter(r) || unicode.IsDigit(r):
		return runOtherWord, false
	default:
		return runNone, false
	}
}

func classifySEAScriptRune(r rune, kind scriptRunKind) (scriptRunKind, bool) {
	isMark := unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r)
	if isMark {
		return kind, false
	}
	if unicode.IsLetter(r) {
		return kind, true
	}
	if unicode.IsDigit(r) {
		return runOtherWord, false
	}
	return runNone, false
}

func isSkippedLinkProtocol(href string) bool {
	trimmed := strings.TrimSpace(href)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return true
	}
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:")
}

func collapseASCIIWhitespace(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	hasText := false
	pendingSpace := false
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if unicode.IsSpace(r) {
			if hasText {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			sb.WriteByte(' ')
			pendingSpace = false
		}
		sb.WriteRune(r)
		hasText = true
	}
	return sb.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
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

func sanitizeOptionalPtr(p *string) *string {
	if p == nil {
		return nil
	}
	clean := postgres.SanitizeNUL(*p)
	return &clean
}

func nonEmptyStringPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}
