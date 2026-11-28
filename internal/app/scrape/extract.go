package scrape

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// MinPrimaryBodyRunes is the minimum primary body rune count required to discard <nav>/<footer> boilerplate.
	MinPrimaryBodyRunes = 200

	wordBoundaryLookback = 64
)

type textStreamBuffer struct {
	buf          strings.Builder
	hasText      bool
	pendingSpace bool
	runes        int
	limit        int
}

func (b *textStreamBuffer) markBoundary() {
	if b.hasText {
		b.pendingSpace = true
	}
}

func (b *textStreamBuffer) writeChunk(chunk string) {
	if b.runes >= b.limit {
		return
	}
	for len(chunk) > 0 {
		r, size := utf8.DecodeRuneInString(chunk)
		chunk = chunk[size:]
		if r == 0 {
			continue
		}
		if unicode.IsSpace(r) {
			if b.hasText {
				b.pendingSpace = true
			}
			continue
		}
		if b.runes >= b.limit {
			break
		}
		if b.pendingSpace {
			if b.runes+1 >= b.limit {
				b.runes = b.limit
				b.pendingSpace = false
				break
			}
			b.buf.WriteByte(' ')
			b.runes++
			b.pendingSpace = false
		}
		b.buf.WriteRune(r)
		b.runes++
		b.hasText = true
	}
}

// extractHTML performs a single-pass streaming tokenization of rawHTML using
// golang.org/x/net/html, extracting the first <title> outside ignored elements
// and visible body text separated by single ASCII spaces at tag boundaries,
// demoting <nav>/<footer> boilerplate when primary body copy meets MinPrimaryBodyRunes,
// NUL-sanitized and truncated cleanly on a word boundary within PerPageCharLimit runes.
func extractHTML(rawHTML string) (title *string, text string) {
	// Strip NUL bytes prior to HTML5 tokenization so raw 0x00 cannot turn into U+FFFD.
	cleanHTML := postgres.SanitizeNUL(rawHTML)
	if cleanHTML == "" {
		return nil, ""
	}

	z := html.NewTokenizer(strings.NewReader(cleanHTML))

	var titleBuf strings.Builder
	bufferLimit := PerPageCharLimit + wordBoundaryLookback
	primaryBuf := textStreamBuffer{limit: bufferLimit}
	boilerplateBuf := textStreamBuffer{limit: bufferLimit}

	ignoredDepth := 0
	boilerplateDepth := 0
	inTitle := false
	titleCaptured := false

	activeBuf := func() *textStreamBuffer {
		if boilerplateDepth > 0 {
			return &boilerplateBuf
		}
		return &primaryBuf
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			goto done

		case html.StartTagToken:
			nameBytes, _ := z.TagName()
			tag := string(nameBytes)
			if isIgnoredTag(tag) {
				ignoredDepth++
				continue
			}
			if ignoredDepth > 0 {
				continue
			}
			if tag == "title" {
				inTitle = true
				continue
			}
			if !inTitle {
				activeBuf().markBoundary()
				if isBoilerplateTag(tag) {
					boilerplateDepth++
				}
			}

		case html.EndTagToken:
			nameBytes, _ := z.TagName()
			tag := string(nameBytes)
			if isIgnoredTag(tag) {
				if ignoredDepth > 0 {
					ignoredDepth--
				}
				continue
			}
			if ignoredDepth > 0 {
				continue
			}
			if tag == "title" && inTitle {
				inTitle = false
				titleCaptured = true
				if primaryBuf.runes >= primaryBuf.limit {
					goto done
				}
				continue
			}
			if !inTitle {
				activeBuf().markBoundary()
				if isBoilerplateTag(tag) {
					if boilerplateDepth > 0 {
						boilerplateDepth--
					}
					primaryBuf.markBoundary()
				}
			}

		case html.SelfClosingTagToken:
			if ignoredDepth > 0 || inTitle {
				continue
			}
			nameBytes, _ := z.TagName()
			if isIgnoredTag(string(nameBytes)) {
				continue
			}
			activeBuf().markBoundary()

		case html.TextToken:
			if ignoredDepth > 0 {
				continue
			}
			chunk := postgres.SanitizeNUL(string(z.Text()))
			if chunk == "" {
				continue
			}
			if inTitle {
				if !titleCaptured {
					titleBuf.WriteString(chunk)
				}
				continue
			}
			activeBuf().writeChunk(chunk)
			if titleCaptured && primaryBuf.runes >= primaryBuf.limit {
				goto done
			}
		}
	}

done:
	if rawTitle := collapseWhitespace(postgres.SanitizeNUL(titleBuf.String())); rawTitle != "" {
		t := rawTitle
		title = &t
	}

	primary := postgres.SanitizeNUL(primaryBuf.buf.String())
	boilerplate := postgres.SanitizeNUL(boilerplateBuf.buf.String())

	var selected string
	if utf8.RuneCountInString(primary) >= MinPrimaryBodyRunes {
		selected = primary
	} else {
		switch {
		case primary != "" && boilerplate != "":
			selected = primary + " " + boilerplate
		case primary != "":
			selected = primary
		default:
			selected = boilerplate
		}
	}

	text = truncateAtWordBoundary(selected, PerPageCharLimit)
	return title, text
}

func truncateAtWordBoundary(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	r := []rune(trimmed)
	if len(r) <= maxRunes {
		return trimmed
	}

	if unicode.IsSpace(r[maxRunes]) {
		if candidate := trimTrailingSpaceAndComma(string(r[:maxRunes])); candidate != "" {
			return candidate
		}
		return strings.TrimRightFunc(string(r[:maxRunes]), unicode.IsSpace)
	}

	floor := maxRunes - wordBoundaryLookback
	if floor < 0 {
		floor = 0
	}
	for i := maxRunes - 1; i >= floor; i-- {
		if i == 0 {
			break
		}
		if unicode.IsSpace(r[i]) {
			if candidate := trimTrailingSpaceAndComma(string(r[:i])); candidate != "" {
				return candidate
			}
			continue
		}
		if isWordBoundaryPunct(r[i]) {
			if candidate := trimTrailingSpaceAndComma(string(r[:i+1])); candidate != "" {
				return candidate
			}
		}
	}

	return strings.TrimRightFunc(string(r[:maxRunes]), unicode.IsSpace)
}

func isWordBoundaryPunct(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '!', '?', ')', ']', '}',
		'。', '，', '、', '；', '：', '！', '？', '）', '】', '》':
		return true
	default:
		return false
	}
}

func trimTrailingSpaceAndComma(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '，' || r == '、'
	})
}

func isIgnoredTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template":
		return true
	default:
		return false
	}
}

func isBoilerplateTag(tag string) bool {
	return tag == "nav" || tag == "footer"
}

func collapseWhitespace(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	hasText := false
	pendingSpace := false
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		s = s[size:]
		if r == 0 {
			continue
		}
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
