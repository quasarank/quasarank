package keywords

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	// MaxCSVImportBytes is the hard 5 MiB size limit for CSV/plain-text keyword imports.
	MaxCSVImportBytes = 5 << 20
	// MaxCSVImportKeywords is the hard limit on unique normalized keywords per import.
	MaxCSVImportKeywords = 2000

	opKeywordsImportMetrics = "keywords.import_metrics"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ImportKeywordsInput configures an atomic CSV or plain-text saved keyword import.
type ImportKeywordsInput struct {
	ProjectID    uuid.UUID `json:"project_id"`
	RawCSV       []byte    `json:"raw_csv"`
	DefaultTag   string    `json:"default_tag,omitempty"`
	LocationCode *int      `json:"location_code,omitempty"`
	LanguageCode *string   `json:"language_code,omitempty"`
	FetchMetrics bool      `json:"fetch_metrics,omitempty"`
	EstimateOnly bool      `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64  `json:"max_cost_usd,omitempty"`
}

// ImportKeywordsResult reports saved keyword IDs and optional metric refresh counts from ImportKeywords.
type ImportKeywordsResult struct {
	ImportedCount    int         `json:"imported_count"`
	SavedKeywordIDs  []uuid.UUID `json:"saved_keyword_ids"`
	MetricsRefreshed int         `json:"metrics_refreshed"`
}

func isOWASPFormulaTrigger(b byte) bool {
	switch b {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return true
	default:
		return false
	}
}

// SanitizeCSVCell defends against CSV formula injection (OWASP) by prefixing "'" whenever
// the first byte of the NUL-sanitized string is one of = + - @ \t \r \n.
func SanitizeCSVCell(s string) string {
	clean := domain.SanitizeNUL(s)
	if len(clean) > 0 && isOWASPFormulaTrigger(clean[0]) {
		return "'" + clean
	}
	return clean
}

// unsanitizeCSVCell reverses a single leading OWASP "'" neutralizer emitted by SanitizeCSVCell
// while leaving genuine leading apostrophes (such as "'90s") untouched.
func unsanitizeCSVCell(s string) string {
	clean := domain.SanitizeNUL(s)
	if len(clean) >= 2 && clean[0] == '\'' && isOWASPFormulaTrigger(clean[1]) {
		return clean[1:]
	}
	return clean
}

func formatCSVIntPtr(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

func formatCSVFloat2Ptr(v *float64) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return ""
	}
	return fmt.Sprintf("%.2f", *v)
}

func formatCSVSortedTags(tags []SavedKeywordTag) string {
	if len(tags) == 0 {
		return ""
	}
	names := make([]string, 0, len(tags))
	for _, t := range tags {
		clean := strings.TrimSpace(domain.SanitizeNUL(t.Name))
		if clean != "" {
			names = append(names, clean)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.SortFunc(names, func(a, b string) int {
		if c := cmp.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return SanitizeCSVCell(strings.Join(names, ", "))
}

// ExportSavedKeywordsCSV writes rows in the canonical 8-column RFC 4180 CSV format
// (Keyword,Volume,CPC,Competition,Score,Intent,Tags,Fetched At) with LF line endings,
// OWASP formula neutralization, %.2f formatting for CPC/Competition, and optional UTF-8 BOM.
func ExportSavedKeywordsCSV(w io.Writer, rows []SavedKeywordRow, includeBOM bool) error {
	if w == nil {
		return fmt.Errorf("%w: csv writer is required", domain.ErrValidation)
	}
	if includeBOM {
		if _, err := w.Write(utf8BOM); err != nil {
			return err
		}
	}

	cw := csv.NewWriter(w)
	cw.UseCRLF = false

	header := []string{"Keyword", "Volume", "CPC", "Competition", "Score", "Intent", "Tags", "Fetched At"}
	if err := cw.Write(header); err != nil {
		return err
	}

	for _, row := range rows {
		intentStr := ""
		if row.Intent != nil {
			intentStr = SanitizeCSVCell(*row.Intent)
		}
		fetchedStr := ""
		if row.FetchedAt != nil && !row.FetchedAt.IsZero() {
			fetchedStr = row.FetchedAt.UTC().Format(time.RFC3339)
		}
		rec := []string{
			SanitizeCSVCell(row.Keyword),
			formatCSVIntPtr(row.SearchVolume),
			formatCSVFloat2Ptr(row.CPC),
			formatCSVFloat2Ptr(row.Competition),
			formatCSVIntPtr(row.KeywordDifficulty),
			intentStr,
			formatCSVSortedTags(row.Tags),
			fetchedStr,
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}

	cw.Flush()
	return cw.Error()
}

// ExportResearchCSV writes keyword research rows in the canonical 6-column RFC 4180 CSV format,
// qualifying Volume, CPC, and Competition headers with locationDisplayLabel when non-empty.
func ExportResearchCSV(w io.Writer, rows []KeywordResearchRow, locationDisplayLabel string, includeBOM bool) error {
	if w == nil {
		return fmt.Errorf("%w: csv writer is required", domain.ErrValidation)
	}
	if includeBOM {
		if _, err := w.Write(utf8BOM); err != nil {
			return err
		}
	}

	cw := csv.NewWriter(w)
	cw.UseCRLF = false

	label := strings.TrimSpace(domain.SanitizeNUL(locationDisplayLabel))
	var header []string
	if label == "" {
		header = []string{"Keyword", "Volume", "CPC", "Competition", "Score", "Intent"}
	} else {
		header = []string{
			"Keyword",
			fmt.Sprintf("Volume (%s)", label),
			fmt.Sprintf("CPC (%s)", label),
			fmt.Sprintf("Competition (%s)", label),
			"Score",
			"Intent",
		}
	}
	if err := cw.Write(header); err != nil {
		return err
	}

	for _, row := range rows {
		rec := []string{
			SanitizeCSVCell(row.Keyword),
			formatCSVIntPtr(row.SearchVolume),
			formatCSVFloat2Ptr(row.CPC),
			formatCSVFloat2Ptr(row.Competition),
			formatCSVIntPtr(row.KeywordDifficulty),
			SanitizeCSVCell(row.Intent),
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}

	cw.Flush()
	return cw.Error()
}

type csvColumnMap struct {
	keyword      int
	volume       int
	cpc          int
	competition  int
	score        int
	intent       int
	tags         int
	locationCode int
	languageCode int
	fetchedAt    int
}

func newCSVColumnMap() csvColumnMap {
	return csvColumnMap{
		keyword:      -1,
		volume:       -1,
		cpc:          -1,
		competition:  -1,
		score:        -1,
		intent:       -1,
		tags:         -1,
		locationCode: -1,
		languageCode: -1,
		fetchedAt:    -1,
	}
}

func normalizeCSVHeader(raw string) string {
	clean := unsanitizeCSVCell(raw)
	fields := strings.Fields(strings.ToLower(clean))
	return strings.Join(fields, " ")
}

func matchStructuredHeader(headerRow []string) (csvColumnMap, bool) {
	cols := newCSVColumnMap()
	if len(headerRow) < 2 {
		return cols, false
	}
	for i, raw := range headerRow {
		switch normalizeCSVHeader(raw) {
		case "keyword", "keywords":
			if cols.keyword < 0 {
				cols.keyword = i
			}
		case "volume", "search_volume", "search volume":
			if cols.volume < 0 {
				cols.volume = i
			}
		case "cpc":
			if cols.cpc < 0 {
				cols.cpc = i
			}
		case "competition":
			if cols.competition < 0 {
				cols.competition = i
			}
		case "score", "keyword_difficulty", "keyword difficulty", "kd":
			if cols.score < 0 {
				cols.score = i
			}
		case "intent":
			if cols.intent < 0 {
				cols.intent = i
			}
		case "tags":
			if cols.tags < 0 {
				cols.tags = i
			}
		case "location_code", "location code":
			if cols.locationCode < 0 {
				cols.locationCode = i
			}
		case "language_code", "language code":
			if cols.languageCode < 0 {
				cols.languageCode = i
			}
		case "fetched_at", "fetched at":
			if cols.fetchedAt < 0 {
				cols.fetchedAt = i
			}
		}
	}
	return cols, cols.keyword >= 0
}

type importDedupKey struct {
	keyword      string
	locationCode int
	languageCode string
}

type importAccumulator struct {
	defaultTagName string
	defaultTagNorm string
	orderedKeys    []importDedupKey
	byKey          map[importDedupKey]*ImportKeywordRecord
	tagSets        map[importDedupKey]map[string]struct{}
	uniqueKWs      map[string]struct{}
}

func newImportAccumulator(defaultTagName, defaultTagNorm string) *importAccumulator {
	return &importAccumulator{
		defaultTagName: defaultTagName,
		defaultTagNorm: defaultTagNorm,
		orderedKeys:    make([]importDedupKey, 0),
		byKey:          make(map[importDedupKey]*ImportKeywordRecord),
		tagSets:        make(map[importDedupKey]map[string]struct{}),
		uniqueKWs:      make(map[string]struct{}),
	}
}

func (a *importAccumulator) add(kw string, locCode int, langCode string, tags []string, metric *KeywordMetricUpsert, line int) error {
	if _, exists := a.uniqueKWs[kw]; !exists {
		if len(a.uniqueKWs) >= MaxCSVImportKeywords {
			return fmt.Errorf("%w: line %d: import exceeds maximum of %d unique keywords", domain.ErrValidation, line, MaxCSVImportKeywords)
		}
		a.uniqueKWs[kw] = struct{}{}
	}

	key := importDedupKey{keyword: kw, locationCode: locCode, languageCode: langCode}
	rec, exists := a.byKey[key]
	if !exists {
		if len(a.orderedKeys) >= MaxCSVImportKeywords {
			return fmt.Errorf("%w: line %d: import exceeds maximum of %d unique keywords", domain.ErrValidation, line, MaxCSVImportKeywords)
		}
		rec = &ImportKeywordRecord{
			Keyword:      kw,
			LocationCode: locCode,
			LanguageCode: langCode,
		}
		a.byKey[key] = rec
		a.tagSets[key] = make(map[string]struct{})
		a.orderedKeys = append(a.orderedKeys, key)
	}

	tagSet := a.tagSets[key]
	appendTag := func(displayName, normName string) {
		if displayName == "" || normName == "" {
			return
		}
		if _, dup := tagSet[normName]; dup {
			return
		}
		tagSet[normName] = struct{}{}
		rec.TagNames = append(rec.TagNames, displayName)
	}

	for _, t := range tags {
		name, norm, err := NormalizeTag(t)
		if err != nil {
			return fmt.Errorf("%w: line %d, column %q: %v", domain.ErrValidation, line, "tags", err)
		}
		appendTag(name, norm)
	}
	if a.defaultTagName != "" {
		appendTag(a.defaultTagName, a.defaultTagNorm)
	}

	if metric != nil {
		if rec.Metric == nil {
			mCopy := *metric
			rec.Metric = &mCopy
		} else {
			if metric.SearchVolume != nil {
				rec.Metric.SearchVolume = cloneIntPtr(metric.SearchVolume)
			}
			if metric.CPC != nil {
				rec.Metric.CPC = cloneFloat64Ptr(metric.CPC)
			}
			if metric.Competition != nil {
				rec.Metric.Competition = cloneFloat64Ptr(metric.Competition)
			}
			if metric.KeywordDifficulty != nil {
				rec.Metric.KeywordDifficulty = cloneIntPtr(metric.KeywordDifficulty)
			}
			if metric.Intent != nil {
				intent := *metric.Intent
				rec.Metric.Intent = &intent
			}
			if !metric.FetchedAt.IsZero() {
				rec.Metric.FetchedAt = metric.FetchedAt
			}
		}
	}

	return nil
}

func (a *importAccumulator) records() []ImportKeywordRecord {
	out := make([]ImportKeywordRecord, 0, len(a.orderedKeys))
	for _, k := range a.orderedKeys {
		out = append(out, *a.byKey[k])
	}
	return out
}

func cellAt(rec []string, idx int) string {
	if idx < 0 || idx >= len(rec) {
		return ""
	}
	return rec[idx]
}

func isBlankCSVRecord(rec []string) bool {
	for _, c := range rec {
		if strings.TrimSpace(domain.SanitizeNUL(c)) != "" {
			return false
		}
	}
	return true
}

func looksLikeStructuredHeaderLine(raw []byte) bool {
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(domain.SanitizeNUL(rawLine), "\r"))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		return strings.HasPrefix(lower, "keyword,") ||
			strings.HasPrefix(lower, "keywords,") ||
			strings.HasPrefix(lower, `"keyword",`) ||
			strings.HasPrefix(lower, `"keywords",`) ||
			strings.Contains(lower, ",keyword,") ||
			strings.Contains(lower, ",keywords,")
	}
	return false
}

func parseErrorLine(pe *csv.ParseError) int {
	if pe == nil {
		return 1
	}
	if pe.StartLine > 0 && pe.Line > pe.StartLine {
		return pe.StartLine
	}
	if pe.Line > 0 {
		return pe.Line
	}
	if pe.StartLine > 0 {
		return pe.StartLine
	}
	return 1
}

func parseStructuredCSV(raw []byte, defaultLoc int, defaultLang string, acc *importAccumulator) (bool, error) {
	probeReader := csv.NewReader(bytes.NewReader(raw))
	probeReader.FieldsPerRecord = -1
	probeReader.LazyQuotes = false

	var (
		headerRow []string
		err       error
	)
	for {
		headerRow, err = probeReader.Read()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			if looksLikeStructuredHeaderLine(raw) {
				var parseErr *csv.ParseError
				if errors.As(err, &parseErr) {
					return true, fmt.Errorf("%w: line %d: malformed CSV (%v)", domain.ErrValidation, parseErrorLine(parseErr), parseErr.Err)
				}
				return true, fmt.Errorf("%w: malformed CSV: %v", domain.ErrValidation, err)
			}
			return false, nil
		}
		if isBlankCSVRecord(headerRow) {
			continue
		}
		break
	}

	cols, matched := matchStructuredHeader(headerRow)
	if !matched {
		return false, nil
	}

	for {
		rec, readErr := probeReader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			var parseErr *csv.ParseError
			if errors.As(readErr, &parseErr) {
				return true, fmt.Errorf("%w: line %d: malformed CSV (%v)", domain.ErrValidation, parseErrorLine(parseErr), parseErr.Err)
			}
			return true, fmt.Errorf("%w: malformed CSV: %v", domain.ErrValidation, readErr)
		}
		if isBlankCSVRecord(rec) {
			continue
		}

		lineForCol := func(colIdx int) int {
			if colIdx >= 0 && colIdx < len(rec) {
				if line, _ := probeReader.FieldPos(colIdx); line > 0 {
					return line
				}
			}
			if line, _ := probeReader.FieldPos(0); line > 0 {
				return line
			}
			return 1
		}

		rowLine := lineForCol(cols.keyword)
		rawKW := unsanitizeCSVCell(cellAt(rec, cols.keyword))
		kw := NormalizeKeyword(rawKW)
		if kw == "" {
			return true, fmt.Errorf("%w: line %d, column %q: keyword must not be empty", domain.ErrValidation, rowLine, "keyword")
		}
		if utf8.RuneCountInString(kw) > maxKeywordRunes {
			return true, fmt.Errorf("%w: line %d, column %q: keyword must be 1..%d characters", domain.ErrValidation, rowLine, "keyword", maxKeywordRunes)
		}

		locCode := defaultLoc
		if cols.locationCode >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.locationCode))); s != "" {
				parsed, convErr := strconv.Atoi(s)
				if convErr != nil || parsed <= 0 {
					return true, fmt.Errorf("%w: line %d, column %q: must be a positive integer", domain.ErrValidation, lineForCol(cols.locationCode), "location_code")
				}
				locCode = parsed
			}
		}

		langCode := defaultLang
		if cols.languageCode >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.languageCode))); s != "" {
				if n := utf8.RuneCountInString(s); n < 2 || n > 10 {
					return true, fmt.Errorf("%w: line %d, column %q: must be 2..10 characters", domain.ErrValidation, lineForCol(cols.languageCode), "language_code")
				}
				langCode = s
			}
		}

		var (
			vol       *int
			cpc       *float64
			comp      *float64
			score     *int
			intent    *string
			fetchedAt time.Time
			hasMetric bool
		)

		if cols.volume >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.volume))); s != "" {
				v, convErr := strconv.Atoi(s)
				if convErr != nil || v < 0 {
					return true, fmt.Errorf("%w: line %d, column %q: must be a non-negative integer", domain.ErrValidation, lineForCol(cols.volume), "volume")
				}
				vol = &v
				hasMetric = true
			}
		}

		if cols.cpc >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.cpc))); s != "" {
				v, convErr := strconv.ParseFloat(s, 64)
				if convErr != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
					return true, fmt.Errorf("%w: line %d, column %q: must be a non-negative number", domain.ErrValidation, lineForCol(cols.cpc), "cpc")
				}
				cpc = &v
				hasMetric = true
			}
		}

		if cols.competition >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.competition))); s != "" {
				v, convErr := strconv.ParseFloat(s, 64)
				if convErr != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
					return true, fmt.Errorf("%w: line %d, column %q: must be between 0 and 1", domain.ErrValidation, lineForCol(cols.competition), "competition")
				}
				comp = &v
				hasMetric = true
			}
		}

		if cols.score >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.score))); s != "" {
				v, convErr := strconv.Atoi(s)
				if convErr != nil || v < 0 || v > 100 {
					return true, fmt.Errorf("%w: line %d, column %q: must be between 0 and 100", domain.ErrValidation, lineForCol(cols.score), "score")
				}
				score = &v
				hasMetric = true
			}
		}

		if cols.intent >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.intent))); s != "" {
				lower := strings.ToLower(s)
				if _, ok := canonicalIntentSet[lower]; !ok {
					return true, fmt.Errorf("%w: line %d, column %q: invalid intent %q", domain.ErrValidation, lineForCol(cols.intent), "intent", s)
				}
				intent = &lower
				hasMetric = true
			}
		}

		if cols.fetchedAt >= 0 {
			if s := strings.TrimSpace(unsanitizeCSVCell(cellAt(rec, cols.fetchedAt))); s != "" {
				t, parseErr := time.Parse(time.RFC3339Nano, s)
				if parseErr != nil {
					return true, fmt.Errorf("%w: line %d, column %q: must be an RFC 3339 timestamp", domain.ErrValidation, lineForCol(cols.fetchedAt), "fetched_at")
				}
				fetchedAt = t.UTC()
				hasMetric = true
			}
		}

		var rowTags []string
		if cols.tags >= 0 {
			rawTagsCell := unsanitizeCSVCell(cellAt(rec, cols.tags))
			if strings.TrimSpace(rawTagsCell) != "" {
				for _, piece := range strings.Split(rawTagsCell, ",") {
					if strings.TrimSpace(piece) == "" {
						continue
					}
					name, _, tagErr := NormalizeTag(piece)
					if tagErr != nil {
						return true, fmt.Errorf("%w: line %d, column %q: %v", domain.ErrValidation, lineForCol(cols.tags), "tags", tagErr)
					}
					rowTags = append(rowTags, name)
				}
			}
		}

		var metric *KeywordMetricUpsert
		if hasMetric {
			metric = &KeywordMetricUpsert{
				Keyword:           kw,
				LocationCode:      locCode,
				LanguageCode:      langCode,
				SearchVolume:      vol,
				CPC:               cpc,
				Competition:       comp,
				KeywordDifficulty: score,
				Intent:            intent,
				MonthlySearches:   []MonthlySearchPoint{},
				FetchedAt:         fetchedAt,
			}
		}

		if err := acc.add(kw, locCode, langCode, rowTags, metric, rowLine); err != nil {
			return true, err
		}
	}

	return true, nil
}

func extractPlainTextFirstColumn(line string, lineNo int) (string, error) {
	trimmed := strings.TrimSpace(domain.SanitizeNUL(line))
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		r := csv.NewReader(strings.NewReader(trimmed))
		r.FieldsPerRecord = -1
		r.LazyQuotes = false
		rec, err := r.Read()
		if err != nil {
			return "", fmt.Errorf("%w: line %d, column %q: malformed CSV (%v)", domain.ErrValidation, lineNo, "keyword", err)
		}
		if len(rec) == 0 {
			return "", nil
		}
		return rec[0], nil
	}
	if idx := strings.IndexByte(trimmed, '\t'); idx >= 0 {
		return trimmed[:idx], nil
	}
	if idx := strings.IndexByte(trimmed, ','); idx >= 0 {
		return trimmed[:idx], nil
	}
	return trimmed, nil
}

// ParseImportKeywords parses either a structured RFC 4180 CSV (round-trip compatible with
// ExportSavedKeywordsCSV and ExportResearchCSV) or a headerless plain-text / single-column keyword list.
// It strips UTF-8 BOM, neutralizes OWASP leading apostrophes cleanly, deduplicates preserving first-seen
// order while unioning tags, enforces the 5 MiB size limit and 2,000-keyword cap, and cites exact 1-based
// line numbers and column names on validation errors.
func ParseImportKeywords(raw []byte, defaultLoc int, defaultLang, defaultTag string) ([]ImportKeywordRecord, error) {
	if len(raw) > MaxCSVImportBytes {
		return nil, fmt.Errorf("%w: CSV upload exceeds %d bytes limit", domain.ErrValidation, MaxCSVImportBytes)
	}
	if defaultLoc <= 0 {
		return nil, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
	}
	lang := strings.TrimSpace(domain.SanitizeNUL(defaultLang))
	if n := utf8.RuneCountInString(lang); n < 2 || n > 10 {
		return nil, fmt.Errorf("%w: language_code must be 2..10 characters", domain.ErrValidation)
	}

	var defaultTagName, defaultTagNorm string
	if strings.TrimSpace(domain.SanitizeNUL(defaultTag)) != "" {
		name, norm, err := NormalizeTag(defaultTag)
		if err != nil {
			return nil, fmt.Errorf("%w: default_tag: %v", domain.ErrValidation, err)
		}
		defaultTagName = name
		defaultTagNorm = norm
	}

	stripped := bytes.TrimPrefix(raw, utf8BOM)
	if len(bytes.TrimSpace(stripped)) == 0 {
		return nil, fmt.Errorf("%w: CSV input must contain at least one keyword", domain.ErrValidation)
	}

	acc := newImportAccumulator(defaultTagName, defaultTagNorm)

	handled, err := parseStructuredCSV(stripped, defaultLoc, lang, acc)
	if err != nil {
		return nil, err
	}
	if !handled {
		lines := strings.Split(string(stripped), "\n")
		for idx, rawLine := range lines {
			lineNo := idx + 1
			line := strings.TrimSuffix(rawLine, "\r")
			if strings.TrimSpace(domain.SanitizeNUL(line)) == "" {
				continue
			}
			firstCol, err := extractPlainTextFirstColumn(line, lineNo)
			if err != nil {
				return nil, err
			}
			kw := NormalizeKeyword(unsanitizeCSVCell(firstCol))
			if kw == "" || kw == "keyword" || kw == "keywords" {
				continue
			}
			if utf8.RuneCountInString(kw) > maxKeywordRunes {
				return nil, fmt.Errorf("%w: line %d, column %q: keyword must be 1..%d characters", domain.ErrValidation, lineNo, "keyword", maxKeywordRunes)
			}
			if err := acc.add(kw, defaultLoc, lang, nil, nil, lineNo); err != nil {
				return nil, err
			}
		}
	}

	records := acc.records()
	if len(records) == 0 {
		return nil, fmt.Errorf("%w: CSV input must contain at least one keyword", domain.ErrValidation)
	}
	return records, nil
}

func estimateImportMetricsUSD(records []ImportKeywordRecord) (float64, error) {
	if len(records) == 0 {
		return 0, nil
	}
	entries := make([]marketKeywordEntry, 0, len(records))
	for _, rec := range records {
		entries = append(entries, marketKeywordEntry{
			keyword:      rec.Keyword,
			locationCode: rec.LocationCode,
			languageCode: rec.LanguageCode,
		})
	}
	groupKeys, groupMap := groupMarketKeywords(entries)
	return estimateMarketGroupsUSD(groupKeys, groupMap)
}

// ImportKeywords validates the entire CSV/plain-text payload before any estimation, egress, or DB write,
// persists all records atomically via Repository.ImportKeywordsAtomic, and optionally refreshes national metrics.
func (s *Service) ImportKeywords(ctx context.Context, in ImportKeywordsInput) (ImportKeywordsResult, error) {
	if s == nil || s.repo == nil || s.projects == nil {
		return ImportKeywordsResult{}, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.ProjectID == uuid.Nil {
		return ImportKeywordsResult{}, fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	if len(in.RawCSV) > MaxCSVImportBytes {
		return ImportKeywordsResult{}, fmt.Errorf("%w: CSV upload exceeds %d bytes limit", domain.ErrValidation, MaxCSVImportBytes)
	}
	if in.LocationCode != nil && *in.LocationCode <= 0 {
		return ImportKeywordsResult{}, fmt.Errorf("%w: location_code must be positive", domain.ErrValidation)
	}
	if in.MaxCostUSD != nil {
		if _, err := external.USDToMicro(*in.MaxCostUSD); err != nil {
			return ImportKeywordsResult{}, fmt.Errorf("%w: invalid max_cost_usd", err)
		}
	}

	project, err := s.projects.Get(ctx, in.ProjectID, false)
	if err != nil {
		return ImportKeywordsResult{}, err
	}

	locCode, langCode := ResolveMarket(in.LocationCode, in.LanguageCode, project)
	records, err := ParseImportKeywords(in.RawCSV, locCode, langCode, in.DefaultTag)
	if err != nil {
		return ImportKeywordsResult{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, in.EstimateOnly, in.MaxCostUSD)
	if opts := external.CallOptionsFromContext(callCtx); opts.MaxCostUSD != nil {
		if _, err := external.USDToMicro(*opts.MaxCostUSD); err != nil {
			return ImportKeywordsResult{}, fmt.Errorf("%w: invalid max_cost_usd", err)
		}
	}
	if isEstimateOnly {
		var estUSD float64
		if in.FetchMetrics {
			estUSD, err = estimateImportMetricsUSD(records)
			if err != nil {
				return ImportKeywordsResult{}, err
			}
		}
		return ImportKeywordsResult{}, s.checkBudget(callCtx, opKeywordsImportMetrics, estUSD)
	}

	if in.FetchMetrics {
		isRemoteMode := s.remoteSERPEnricher() != nil
		if !isRemoteMode {
			if s.dataForSEO == nil {
				return ImportKeywordsResult{}, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
			}
			if s.budgetGuard != nil {
				if sum, sumErr := s.budgetGuard.Summary(ctx, external.BudgetSummaryQuery{Limit: 0}); sumErr == nil && !sum.Providers.DataForSEO.Configured {
					return ImportKeywordsResult{}, fmt.Errorf("%w: DataForSEO credentials are not configured", domain.ErrExternalNotConfigured)
				}
			}
			totalEst, err := estimateImportMetricsUSD(records)
			if err != nil {
				return ImportKeywordsResult{}, err
			}
			if totalEst > 0 {
				if err := s.checkBudget(callCtx, opKeywordsImportMetrics, totalEst); err != nil {
					return ImportKeywordsResult{}, err
				}
			}
		}
	}

	savedIDs, err := s.repo.ImportKeywordsAtomic(ctx, project.ID, records)
	if err != nil {
		return ImportKeywordsResult{}, err
	}

	metricsRefreshed := 0
	if in.FetchMetrics && len(savedIDs) > 0 {
		refreshRes, err := s.RefreshSavedKeywordMetrics(callCtx, RefreshSavedMetricsInput{
			ProjectID:       project.ID,
			SavedKeywordIDs: savedIDs,
			MaxCostUSD:      in.MaxCostUSD,
		})
		if err != nil {
			return ImportKeywordsResult{}, err
		}
		metricsRefreshed = refreshRes.Updated
	}

	return ImportKeywordsResult{
		ImportedCount:    len(savedIDs),
		SavedKeywordIDs:  savedIDs,
		MetricsRefreshed: metricsRefreshed,
	}, nil
}

// ExportSavedKeywords queries all saved keywords matching filter in deterministic sorted order at $0 cost
// and streams them to w in canonical 8-column RFC 4180 OWASP-safe CSV format.
func (s *Service) ExportSavedKeywords(ctx context.Context, filter SavedKeywordListFilter, w io.Writer, includeBOM bool) (int, error) {
	if s == nil || s.repo == nil {
		return 0, fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if w == nil {
		return 0, fmt.Errorf("%w: export writer is required", domain.ErrValidation)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cleanFilter := filter
	cleanFilter.Page = 1
	cleanFilter.PageSize = maxSavedListPageSize
	cleanFilter, err := validateSavedKeywordListFilter(cleanFilter)
	if err != nil {
		return 0, err
	}

	allRows := make([]SavedKeywordRow, 0)
	for page := 1; ; page++ {
		cleanFilter.Page = page
		res, err := s.repo.ListSavedKeywords(ctx, cleanFilter)
		if err != nil {
			return 0, err
		}
		allRows = append(allRows, res.Rows...)
		if len(res.Rows) == 0 || len(allRows) >= res.TotalCount {
			break
		}
	}

	if err := ExportSavedKeywordsCSV(w, allRows, includeBOM); err != nil {
		return 0, err
	}
	return len(allRows), nil
}
