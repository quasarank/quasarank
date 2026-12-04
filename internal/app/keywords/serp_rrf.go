package keywords

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

const (
	// SERPAnalysisDepth is the default top-10 SERP read depth.
	SERPAnalysisDepth = 10
	// SERPMaxDepth is the maximum supported SERP read depth.
	SERPMaxDepth = 100
	// SERPReadsPerQuery is the number of independent SERP reads fused per query.
	SERPReadsPerQuery = 3
	// TaskPriorityHigh selects DataForSEO's high-priority queue when final_urls is false.
	TaskPriorityHigh = 2
	// FusionK is the Reciprocal Rank Fusion smoothing constant (Spec §4.4.C).
	FusionK = 60.0
	// ReadCollectTimeout is the single shared polling budget across all 1..10 queries in a batch.
	ReadCollectTimeout = 40 * time.Second
	// ReadPollInterval is the delay between concurrent free task_get poll rounds.
	ReadPollInterval = 3 * time.Second
	// ReadPollMinTimeout is the minimum remaining deadline required to issue a poll request.
	ReadPollMinTimeout = 1 * time.Second
	// SERPCacheTTL is the 12-hour TTL for serp-analysis snapshots and finalized serp-reads values.
	SERPCacheTTL = 12 * time.Hour
	// ReadReceiptTTL is the 12-hour TTL for Stage-1 serp-reads task receipts.
	ReadReceiptTTL = 12 * time.Hour
	// SERPAnalysisCacheNamespace is the canonical filecache namespace for desktop SERP snapshots.
	SERPAnalysisCacheNamespace = "serp-analysis"
	// SERPReadsCacheNamespace is the canonical filecache namespace for two-stage SERP read receipts/values.
	SERPReadsCacheNamespace = "serp-reads"

	serpAnalysisCacheVersion = 1
	serpReadsCacheVersion    = 1
	maxSERPBatchQueries      = 10

	serpTaskPostPath      = "/v3/serp/google/organic/task_post"
	serpTaskGetPathPrefix = "/v3/serp/google/organic/task_get/advanced/"

	serpStatusCompleted  = "completed"
	serpStatusProcessing = "processing"
	serpStatusFailed     = "failed"

	serpCodeProcessing     = "SERP_PROCESSING"
	serpProcessingMessage  = "Retry with identical parameters to collect at zero cost."
	serpReasonNoOrganic    = "no_organic_results"
	serpBreadcrumbSep      = "\u203a"
	serpDeviceDesktop      = "desktop"
	serpDeviceMobile       = "mobile"
	serpOSWindows          = "windows"
	serpOSAndroid          = "android"
	serpItemTypeOrganic    = "organic"
	serpTaskPostStatusOK   = 20100
	serpOpReadsTaskPostStr = string(external.OperationSERPReadsTaskPost)
)

var googleGotoHostRe = regexp.MustCompile(`^(www\.)?google\.[a-z.]+$`)

// SerpItem represents a single parsed item from one DataForSEO organic SERP read.
type SerpItem struct {
	Type         string  `json:"type"`
	RankGroup    *int    `json:"rank_group,omitempty"`
	RankAbsolute *int    `json:"rank_absolute,omitempty"`
	Title        string  `json:"title,omitempty"`
	URL          string  `json:"url,omitempty"`
	Domain       *string `json:"domain,omitempty"`
	Breadcrumb   string  `json:"breadcrumb,omitempty"`
	Description  string  `json:"description,omitempty"`
}

// MergedSerpItem represents one RRF-fused SERP organic result or feature item across 1..3 reads.
type MergedSerpItem struct {
	Type         string  `json:"type"`
	Rank         *int    `json:"rank,omitempty"`
	BestPosition int     `json:"best_position"`
	SeenIn       int     `json:"seen_in"`
	Score        float64 `json:"score"`
	Title        string  `json:"title"`
	URL          string  `json:"url"`
	Domain       *string `json:"domain"`
	Description  string  `json:"description"`
}

// SerpResultItem represents one sequential organic result row derived from merged SERP reads.
type SerpResultItem struct {
	Rank         int     `json:"rank"`
	BestPosition int     `json:"best_position"`
	SeenIn       int     `json:"seen_in"`
	Domain       *string `json:"domain"`
	Title        string  `json:"title"`
	URL          string  `json:"url"`
	Description  string  `json:"description"`
}

// SerpReadOptions configures batch 3-read SERP collection via ReadMergedSERPs.
type SerpReadOptions struct {
	LocationCode *int     `json:"location_code,omitempty"`
	LanguageCode *string  `json:"language_code,omitempty"`
	LocationName string   `json:"location_name,omitempty"`
	Depth        int      `json:"depth,omitempty"`
	Device       string   `json:"device,omitempty"`
	FinalURLs    bool     `json:"final_urls,omitempty"`
	EstimateOnly bool     `json:"estimate_only,omitempty"`
	MaxCostUSD   *float64 `json:"max_cost_usd,omitempty"`
}

// SerpReadOutcome captures the isolated per-query result of a batch ReadMergedSERPs call.
type SerpReadOutcome struct {
	Keyword      string           `json:"keyword"`
	Status       string           `json:"status"`
	OK           bool             `json:"ok"`
	Depth        int              `json:"depth"`
	Items        []MergedSerpItem `json:"items"`
	OrganicItems []SerpResultItem `json:"organic_items"`
	Reason       string           `json:"reason,omitempty"`
	CacheHit     bool             `json:"cache_hit"`
	Err          error            `json:"-"`
}

// CheckSERPInput configures a single-query 3-read SERP RRF check with serp-analysis snapshot caching.
type CheckSERPInput struct {
	ProjectID       uuid.UUID `json:"project_id"`
	Keyword         string    `json:"keyword"`
	LocationCode    *int      `json:"location_code,omitempty"`
	LanguageCode    *string   `json:"language_code,omitempty"`
	LocationName    string    `json:"location_name,omitempty"`
	Depth           int       `json:"depth,omitempty"`
	Device          string    `json:"device,omitempty"`
	FinalURLs       bool      `json:"final_urls,omitempty"`
	IncludeFeatures bool      `json:"include_features,omitempty"`
	EstimateOnly    bool      `json:"estimate_only,omitempty"`
	MaxCostUSD      *float64  `json:"max_cost_usd,omitempty"`
}

// CheckSERPResult represents the single-query response for CheckSERP (HTTP 200 completed or 202 processing).
type CheckSERPResult struct {
	Status           string           `json:"status"`
	Code             string           `json:"code,omitempty"`
	Message          string           `json:"message,omitempty"`
	RequestedKeyword string           `json:"requested_keyword,omitempty"`
	Depth            int              `json:"depth,omitempty"`
	Items            []MergedSerpItem `json:"items"`
	OrganicItems     []SerpResultItem `json:"organic_items"`
	Reason           string           `json:"reason,omitempty"`
	CacheHit         bool             `json:"cache_hit"`
}

type serpReceipt struct {
	TaskIDs []string `json:"task_ids"`
}

type serpReadsPayload struct {
	Reads [][]SerpItem `json:"reads"`
}

type serpAnalysisSnapshot struct {
	Depth int              `json:"depth"`
	Items []MergedSerpItem `json:"items"`
}

type serpTaskPostRequest struct {
	Keyword      string `json:"keyword"`
	LocationCode *int   `json:"location_code,omitempty"`
	LocationName string `json:"location_name,omitempty"`
	LanguageCode string `json:"language_code"`
	Device       string `json:"device"`
	OS           string `json:"os"`
	Depth        int    `json:"depth"`
	Priority     *int   `json:"priority,omitempty"`
}

type rawSerpTaskResult struct {
	Items []SerpItem `json:"items"`
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneSerpItem(it SerpItem) SerpItem {
	return SerpItem{
		Type:         it.Type,
		RankGroup:    cloneIntPtr(it.RankGroup),
		RankAbsolute: cloneIntPtr(it.RankAbsolute),
		Title:        it.Title,
		URL:          it.URL,
		Domain:       cloneStrPtr(it.Domain),
		Breadcrumb:   it.Breadcrumb,
		Description:  it.Description,
	}
}

func cloneMergedSerpItem(it MergedSerpItem) MergedSerpItem {
	return MergedSerpItem{
		Type:         it.Type,
		Rank:         cloneIntPtr(it.Rank),
		BestPosition: it.BestPosition,
		SeenIn:       it.SeenIn,
		Score:        it.Score,
		Title:        it.Title,
		URL:          it.URL,
		Domain:       cloneStrPtr(it.Domain),
		Description:  it.Description,
	}
}

func cloneMergedSerpItems(items []MergedSerpItem) []MergedSerpItem {
	if len(items) == 0 {
		return []MergedSerpItem{}
	}
	out := make([]MergedSerpItem, len(items))
	for i, it := range items {
		out[i] = cloneMergedSerpItem(it)
	}
	return out
}

func filterOrganicMergedItems(items []MergedSerpItem) []MergedSerpItem {
	out := make([]MergedSerpItem, 0, len(items))
	for _, it := range items {
		if it.Type == serpItemTypeOrganic {
			out = append(out, cloneMergedSerpItem(it))
		}
	}
	return out
}

// IsGoogleGotoURL reports whether raw is a Google redirect URL: a host matching
// ^(www\.)?google\.[a-z.]+$ (case-insensitive) with path == "/goto". Empty or
// unparsable input is not a redirect.
func IsGoogleGotoURL(raw string) bool {
	rawURL := strings.TrimSpace(raw)
	if rawURL == "" {
		return false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return googleGotoHostRe.MatchString(host) && parsed.Path == "/goto"
}

// UnwrapGoogleGotoItem inspects item.URL for Google redirect hosts (see IsGoogleGotoURL).
// When matched, it extracts the target host from the first U+203A-delimited
// breadcrumb segment (requiring an http:// or https:// scheme, lowercased with leading "www."
// stripped) or sets Domain to nil so google.com is never credited.
func UnwrapGoogleGotoItem(item SerpItem) SerpItem {
	out := cloneSerpItem(item)
	if !IsGoogleGotoURL(out.URL) {
		return out
	}

	head := strings.TrimSpace(strings.Split(out.Breadcrumb, serpBreadcrumbSep)[0])
	lowerHead := strings.ToLower(head)
	if !strings.HasPrefix(lowerHead, "http://") && !strings.HasPrefix(lowerHead, "https://") {
		out.Domain = nil
		return out
	}
	parsedHead, err := url.Parse(head)
	if err != nil {
		out.Domain = nil
		return out
	}
	extracted := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parsedHead.Hostname())), "www.")
	if extracted == "" {
		out.Domain = nil
		return out
	}
	out.Domain = &extracted
	return out
}

func serpMergeKey(item SerpItem) string {
	siteOrTitle := ""
	if item.Domain != nil {
		normalized := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(*item.Domain)), "www.")
		if normalized != "" {
			siteOrTitle = normalized
		}
	}
	if siteOrTitle == "" {
		siteOrTitle = strings.TrimSpace(item.Title)
	}
	return fmt.Sprintf("%s|%s", item.Type, siteOrTitle)
}

func serpItemBestPos(item SerpItem) int {
	if item.RankGroup != nil {
		return *item.RankGroup
	}
	if item.RankAbsolute != nil {
		return *item.RankAbsolute
	}
	return math.MaxInt
}

func serpItemRankAbsolute(item SerpItem) int {
	if item.RankAbsolute != nil {
		return *item.RankAbsolute
	}
	return math.MaxInt
}

type rrfEntry struct {
	mergeKey  string
	item      SerpItem
	bestPos   int
	positions []int
	seenIn    int
	score     float64
}

// MergeSerpReads fuses 1..N SERP reads using Reciprocal Rank Fusion (FusionK = 60.0),
// unwrapping Google /goto redirects, deduplicating per read, and returning organic rows first
// (Score DESC, SeenIn DESC, BestPosition ASC, mergeKey ASC) followed by non-organic SERP features
// (rank_absolute ASC, mergeKey ASC).
func MergeSerpReads(reads [][]SerpItem) []MergedSerpItem {
	if len(reads) == 0 {
		return []MergedSerpItem{}
	}

	acc := make(map[string]*rrfEntry)
	for _, read := range reads {
		if len(read) == 0 {
			continue
		}
		seenOnRead := make(map[string]struct{}, len(read))
		for _, rawItem := range read {
			item := UnwrapGoogleGotoItem(rawItem)
			key := serpMergeKey(item)
			if _, dup := seenOnRead[key]; dup {
				continue
			}
			seenOnRead[key] = struct{}{}

			pos := serpItemBestPos(item)
			entry, exists := acc[key]
			if !exists {
				acc[key] = &rrfEntry{
					mergeKey:  key,
					item:      item,
					bestPos:   pos,
					positions: []int{pos},
					seenIn:    1,
				}
				continue
			}
			entry.seenIn++
			entry.positions = append(entry.positions, pos)
			if pos < entry.bestPos {
				entry.bestPos = pos
				entry.item = item
			}
		}
	}

	if len(acc) == 0 {
		return []MergedSerpItem{}
	}

	organicEntries := make([]*rrfEntry, 0, len(acc))
	featureEntries := make([]*rrfEntry, 0)
	for _, entry := range acc {
		// Sort per-read positions before summing so RRF scores are bit-for-bit permutation-invariant.
		slices.Sort(entry.positions)
		var score float64
		for _, pos := range entry.positions {
			denom := FusionK + float64(pos)
			if denom > 0 {
				score += 1.0 / denom
			}
		}
		entry.score = score

		if entry.item.Type == serpItemTypeOrganic {
			organicEntries = append(organicEntries, entry)
		} else {
			featureEntries = append(featureEntries, entry)
		}
	}

	slices.SortFunc(organicEntries, func(a, b *rrfEntry) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.seenIn, a.seenIn); c != 0 {
			return c
		}
		if c := cmp.Compare(a.bestPos, b.bestPos); c != 0 {
			return c
		}
		return cmp.Compare(a.mergeKey, b.mergeKey)
	})

	slices.SortFunc(featureEntries, func(a, b *rrfEntry) int {
		if c := cmp.Compare(serpItemRankAbsolute(a.item), serpItemRankAbsolute(b.item)); c != 0 {
			return c
		}
		return cmp.Compare(a.mergeKey, b.mergeKey)
	})

	out := make([]MergedSerpItem, 0, len(organicEntries)+len(featureEntries))
	for i, e := range organicEntries {
		rank := i + 1
		bp := e.bestPos
		if bp == math.MaxInt {
			bp = 0
		}
		out = append(out, MergedSerpItem{
			Type:         e.item.Type,
			Rank:         &rank,
			BestPosition: bp,
			SeenIn:       e.seenIn,
			Score:        e.score,
			Title:        e.item.Title,
			URL:          e.item.URL,
			Domain:       cloneStrPtr(e.item.Domain),
			Description:  e.item.Description,
		})
	}
	for _, e := range featureEntries {
		bp := e.bestPos
		if bp == math.MaxInt {
			bp = 0
		}
		out = append(out, MergedSerpItem{
			Type:         e.item.Type,
			Rank:         nil,
			BestPosition: bp,
			SeenIn:       e.seenIn,
			Score:        e.score,
			Title:        e.item.Title,
			URL:          e.item.URL,
			Domain:       cloneStrPtr(e.item.Domain),
			Description:  e.item.Description,
		})
	}
	return out
}

// ExtractOrganicItems filters merged SERP items to organic rows and assigns sequential ranks 1..N.
func ExtractOrganicItems(items []MergedSerpItem) []SerpResultItem {
	if len(items) == 0 {
		return []SerpResultItem{}
	}
	out := make([]SerpResultItem, 0, len(items))
	for _, it := range items {
		if it.Type != serpItemTypeOrganic {
			continue
		}
		out = append(out, SerpResultItem{
			Rank:         len(out) + 1,
			BestPosition: it.BestPosition,
			SeenIn:       it.SeenIn,
			Domain:       cloneStrPtr(it.Domain),
			Title:        it.Title,
			URL:          it.URL,
			Description:  it.Description,
		})
	}
	return out
}

func validateSERPDepth(depth int, checkMode bool) (int, error) {
	if depth == 0 {
		return SERPAnalysisDepth, nil
	}
	if checkMode {
		if depth == SERPAnalysisDepth || depth == SERPMaxDepth {
			return depth, nil
		}
		return 0, fmt.Errorf("%w: depth must be %d or %d", domain.ErrValidation, SERPAnalysisDepth, SERPMaxDepth)
	}
	if depth < SERPAnalysisDepth || depth > SERPMaxDepth || depth%10 != 0 {
		return 0, fmt.Errorf("%w: depth must be between %d and %d in steps of 10", domain.ErrValidation, SERPAnalysisDepth, SERPMaxDepth)
	}
	return depth, nil
}

func validateSERPDevice(raw string) (device, osName string, err error) {
	d := strings.ToLower(strings.TrimSpace(domain.SanitizeNUL(raw)))
	switch d {
	case "", serpDeviceDesktop:
		return serpDeviceDesktop, serpOSWindows, nil
	case serpDeviceMobile:
		return serpDeviceMobile, serpOSAndroid, nil
	default:
		return "", "", fmt.Errorf("%w: unsupported device %q (must be desktop or mobile)", domain.ErrValidation, raw)
	}
}

func normalizeSERPQueries(raw []string) ([]string, error) {
	if len(raw) == 0 || len(raw) > maxSERPBatchQueries {
		return nil, fmt.Errorf("%w: queries must contain between 1 and %d items", domain.ErrValidation, maxSERPBatchQueries)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, q := range raw {
		kw := NormalizeKeyword(domain.SanitizeNUL(q))
		if kw == "" {
			continue
		}
		if utf8.RuneCountInString(kw) > maxKeywordRunes {
			return nil, fmt.Errorf("%w: keyword exceeds %d characters", domain.ErrValidation, maxKeywordRunes)
		}
		if _, dup := seen[kw]; dup {
			continue
		}
		seen[kw] = struct{}{}
		out = append(out, kw)
	}
	if len(out) == 0 || len(out) > maxSERPBatchQueries {
		return nil, fmt.Errorf("%w: queries must contain between 1 and %d non-empty keywords", domain.ErrValidation, maxSERPBatchQueries)
	}
	return out, nil
}

func buildSerpAnalysisCacheKey(
	projectID uuid.UUID,
	keyword string,
	locationCode int,
	languageCode string,
	locationName string,
) string {
	raw, _ := json.Marshal(map[string]any{
		"keyword":       keyword,
		"language_code": languageCode,
		"location_code": locationCode,
		"location_name": locationName,
		"project_id":    projectID.String(),
	})
	return string(raw)
}

func buildSerpReadsCacheKey(
	projectID uuid.UUID,
	keyword string,
	locationCode int,
	languageCode string,
	locationName string,
	depth int,
	device string,
	finalURLs bool,
) string {
	raw, _ := json.Marshal(map[string]any{
		"depth":         depth,
		"device":        device,
		"final_urls":    finalURLs,
		"keyword":       keyword,
		"language_code": languageCode,
		"location_code": locationCode,
		"location_name": locationName,
		"project_id":    projectID.String(),
	})
	return string(raw)
}

func (s *Service) readSerpAnalysisCache(key string) (serpAnalysisSnapshot, bool) {
	if s == nil || s.cache == nil {
		return serpAnalysisSnapshot{}, false
	}
	var snap serpAnalysisSnapshot
	hit, err := s.cache.Get(SERPAnalysisCacheNamespace, key, serpAnalysisCacheVersion, &snap)
	if err != nil || !hit {
		return serpAnalysisSnapshot{}, false
	}
	return snap, true
}

func (s *Service) writeSerpAnalysisCache(key string, snap serpAnalysisSnapshot) {
	if s == nil || s.cache == nil {
		return
	}
	if err := s.cache.Set(SERPAnalysisCacheNamespace, key, serpAnalysisCacheVersion, SERPCacheTTL, snap); err != nil {
		s.logger.Warn("write serp-analysis filecache entry failed", "error", err)
	}
}

func (s *Service) readSerpReadsStage2(key string) (serpReadsPayload, bool) {
	if s == nil || s.cache == nil {
		return serpReadsPayload{}, false
	}
	var payload serpReadsPayload
	hit, err := s.cache.Get(SERPReadsCacheNamespace, key, serpReadsCacheVersion, &payload)
	if err != nil || !hit {
		return serpReadsPayload{}, false
	}
	return payload, true
}

func (s *Service) readSerpReadsStage1(key string) (serpReceipt, bool) {
	if s == nil || s.cache == nil {
		return serpReceipt{}, false
	}
	var receipt serpReceipt
	hit, err := s.cache.GetReceipt(SERPReadsCacheNamespace, key, serpReadsCacheVersion, &receipt)
	if err != nil || !hit {
		return serpReceipt{}, false
	}
	validIDs := make([]string, 0, len(receipt.TaskIDs))
	for _, rawID := range receipt.TaskIDs {
		id := strings.TrimSpace(domain.SanitizeNUL(rawID))
		if id != "" {
			validIDs = append(validIDs, id)
		}
	}
	if len(validIDs) == 0 {
		return serpReceipt{}, false
	}
	return serpReceipt{TaskIDs: validIDs}, true
}

func (s *Service) putSerpReadsReceipt(key string, taskIDs []string) {
	if s == nil || s.cache == nil || len(taskIDs) == 0 {
		return
	}
	if err := s.cache.PutReceipt(SERPReadsCacheNamespace, key, serpReadsCacheVersion, ReadReceiptTTL, serpReceipt{TaskIDs: taskIDs}); err != nil {
		s.logger.Warn("write serp-reads Stage-1 receipt failed", "error", err)
	}
}

func (s *Service) upgradeSerpReadsReceipt(key string, reads [][]SerpItem) {
	if s == nil || s.cache == nil {
		return
	}
	if err := s.cache.UpgradeReceipt(SERPReadsCacheNamespace, key, serpReadsCacheVersion, SERPCacheTTL, serpReadsPayload{Reads: reads}); err != nil {
		s.logger.Warn("upgrade serp-reads Stage-2 cache failed", "error", err)
	}
}

func (s *Service) deleteSerpReadsEntry(key string) {
	if s == nil || s.cache == nil {
		return
	}
	if err := s.cache.Delete(SERPReadsCacheNamespace, key); err != nil {
		s.logger.Warn("delete serp-reads cache entry failed", "error", err)
	}
}

func decodeSerpTaskGetItems(task external.DataForSEOTask) ([]SerpItem, error) {
	items := make([]SerpItem, 0)
	for _, rawRes := range task.Result {
		trimmed := bytes.TrimSpace(rawRes)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var parsed rawSerpTaskResult
		if err := json.Unmarshal(trimmed, &parsed); err != nil {
			return nil, fmt.Errorf("%w: decode serp task_get result: %v", domain.ErrInvalidResponse, err)
		}
		for _, it := range parsed.Items {
			it.Type = strings.TrimSpace(domain.SanitizeNUL(it.Type))
			if it.Type == "" {
				continue
			}
			it.Title = domain.SanitizeNUL(it.Title)
			it.URL = domain.SanitizeNUL(it.URL)
			it.Breadcrumb = domain.SanitizeNUL(it.Breadcrumb)
			it.Description = domain.SanitizeNUL(it.Description)
			if it.Domain != nil {
				d := strings.TrimSpace(domain.SanitizeNUL(*it.Domain))
				if d == "" {
					it.Domain = nil
				} else {
					it.Domain = &d
				}
			}
			items = append(items, UnwrapGoogleGotoItem(it))
		}
	}
	return items, nil
}

type serpTaskPollStatus int

const (
	serpTaskPending serpTaskPollStatus = iota
	serpTaskCompleted
	serpTaskFailed
)

type serpTaskTracker struct {
	id     string
	status serpTaskPollStatus
	items  []SerpItem
	err    error
}

type serpQueryState struct {
	keyword         string
	cacheKey        string
	stage2Hit       bool
	stage2Reads     [][]SerpItem
	replay          bool
	replayDone      bool
	coldMiss        bool
	postErr         error
	postFailedCount int
	tasks           []*serpTaskTracker
}

func (q *serpQueryState) hasPendingTasks() bool {
	for _, t := range q.tasks {
		if t.status == serpTaskPending {
			return true
		}
	}
	return false
}

func (q *serpQueryState) firstFatalPendingError() error {
	for _, t := range q.tasks {
		if t.status == serpTaskPending && isFatalSERPAccountError(t.err) {
			return t.err
		}
	}
	return nil
}

func isFatalSERPAccountError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, domain.ErrExternalAuth) ||
		errors.Is(err, domain.ErrExternalBalance) ||
		errors.Is(err, domain.ErrExternalNotConfigured) ||
		errors.Is(err, domain.ErrBlockedTarget) ||
		errors.Is(err, domain.ErrBudgetExceeded) ||
		errors.Is(err, domain.ErrEstimateOnly)
}

func buildCheckSERPResult(
	keyword string,
	depth int,
	allItems []MergedSerpItem,
	includeFeatures bool,
	cacheHit bool,
) CheckSERPResult {
	organic := ExtractOrganicItems(allItems)
	var items []MergedSerpItem
	if includeFeatures {
		items = cloneMergedSerpItems(allItems)
	} else {
		items = filterOrganicMergedItems(allItems)
	}
	reason := ""
	if len(organic) == 0 {
		reason = serpReasonNoOrganic
	}
	return CheckSERPResult{
		Status:           serpStatusCompleted,
		RequestedKeyword: keyword,
		Depth:            depth,
		Items:            items,
		OrganicItems:     organic,
		Reason:           reason,
		CacheHit:         cacheHit,
	}
}

func buildProcessingCheckSERPResult(keyword string, depth int) CheckSERPResult {
	return CheckSERPResult{
		Status:           serpStatusProcessing,
		Code:             serpCodeProcessing,
		Message:          serpProcessingMessage,
		RequestedKeyword: keyword,
		Depth:            depth,
		Items:            []MergedSerpItem{},
		OrganicItems:     []SerpResultItem{},
		CacheHit:         false,
	}
}

func (s *Service) resolveSERPMarketAndLocation(
	ctx context.Context,
	projectID uuid.UUID,
	reqLoc *int,
	reqLang *string,
	rawLocationName string,
) (project projects.Project, locCode int, langCode string, locationName string, err error) {
	if s == nil || s.projects == nil {
		return projects.Project{}, 0, "", "", fmt.Errorf("%w: keywords service is not initialized", domain.ErrValidation)
	}
	if projectID == uuid.Nil {
		return projects.Project{}, 0, "", "", fmt.Errorf("%w: project_id is required", domain.ErrValidation)
	}
	project, err = s.projects.Get(ctx, projectID, false)
	if err != nil {
		return projects.Project{}, 0, "", "", err
	}

	locCode, langCode = ResolveMarket(reqLoc, reqLang, project)
	if locCode <= 0 {
		return projects.Project{}, 0, "", "", fmt.Errorf("%w: location_code must be positive, got %d", domain.ErrValidation, locCode)
	}
	if strings.TrimSpace(langCode) == "" || !projects.IsSupportedLanguageCode(langCode) {
		return projects.Project{}, 0, "", "", fmt.Errorf("%w: unsupported language_code %q", domain.ErrValidation, langCode)
	}

	locationName = strings.TrimSpace(domain.SanitizeNUL(rawLocationName))
	if locationName != "" {
		if s.locations == nil {
			return projects.Project{}, 0, "", "", fmt.Errorf("%w: location catalog is not configured", domain.ErrExternalNotConfigured)
		}
		if _, err := s.locations.AssertLocalResearchLocation(ctx, locCode, locationName); err != nil {
			return projects.Project{}, 0, "", "", err
		}
	}
	return project, locCode, langCode, locationName, nil
}

// CheckSERP executes a single-query 3-read SERP RRF check. For default desktop non-final_urls
// requests, it maintains the 12-hour serp-analysis snapshot cache (keyed without depth so depth=100
// serves depth=10 at $0 cost and an empty depth=100 fetch never evicts a populated depth=10 entry).
// Non-desktop or final_urls requests bypass serp-analysis and delegate directly to serp-reads.
func (s *Service) CheckSERP(ctx context.Context, in CheckSERPInput) (CheckSERPResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	keyword := NormalizeKeyword(domain.SanitizeNUL(in.Keyword))
	if keyword == "" {
		return CheckSERPResult{}, fmt.Errorf("%w: keyword must not be empty", domain.ErrValidation)
	}
	if utf8.RuneCountInString(keyword) > maxKeywordRunes {
		return CheckSERPResult{}, fmt.Errorf("%w: keyword exceeds %d characters", domain.ErrValidation, maxKeywordRunes)
	}

	depth, err := validateSERPDepth(in.Depth, true)
	if err != nil {
		return CheckSERPResult{}, err
	}
	device, osName, err := validateSERPDevice(in.Device)
	if err != nil {
		return CheckSERPResult{}, err
	}

	project, locCode, langCode, locationName, err := s.resolveSERPMarketAndLocation(
		ctx, in.ProjectID, in.LocationCode, in.LanguageCode, in.LocationName,
	)
	if err != nil {
		return CheckSERPResult{}, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, in.EstimateOnly, in.MaxCostUSD)
	useAnalysisCache := device == serpDeviceDesktop && !in.FinalURLs

	var (
		analysisKey string
		cachedSnap  serpAnalysisSnapshot
		hasCached   bool
	)
	if useAnalysisCache {
		analysisKey = buildSerpAnalysisCacheKey(project.ID, keyword, locCode, langCode, locationName)
		cachedSnap, hasCached = s.readSerpAnalysisCache(analysisKey)
		if hasCached && cachedSnap.Depth >= depth {
			if isEstimateOnly {
				return CheckSERPResult{}, s.checkBudget(callCtx, serpOpReadsTaskPostStr, 0)
			}
			return buildCheckSERPResult(keyword, cachedSnap.Depth, cachedSnap.Items, in.IncludeFeatures, true), nil
		}
	}

	outcomes, finalizedMap, err := s.readMergedSERPsResolved(
		ctx,
		callCtx,
		isEstimateOnly,
		project.ID,
		[]string{keyword},
		locCode,
		langCode,
		locationName,
		depth,
		device,
		osName,
		in.FinalURLs,
	)
	if err != nil {
		return CheckSERPResult{}, err
	}

	outcome := outcomes[keyword]
	if outcome.Err != nil {
		return CheckSERPResult{}, outcome.Err
	}
	if outcome.Status == serpStatusProcessing {
		return buildProcessingCheckSERPResult(keyword, depth), nil
	}

	// Only write serp-analysis when finalized (!pending) and non-empty so an empty depth=100 fetch
	// NEVER evicts a populated depth=10 snapshot and partial reads never trap future replays.
	if useAnalysisCache && finalizedMap[keyword] && len(outcome.Items) > 0 {
		s.writeSerpAnalysisCache(analysisKey, serpAnalysisSnapshot{
			Depth: depth,
			Items: cloneMergedSerpItems(outcome.Items),
		})
	}

	return buildCheckSERPResult(keyword, outcome.Depth, outcome.Items, in.IncludeFeatures, outcome.CacheHit), nil
}

// ReadMergedSERPs executes 3-read SERP RRF collection across 1..10 normalized deduplicated queries
// using the two-stage serp-reads cache (12h TTL, isolated by device and final_urls) under a single
// shared 40-second ReadCollectTimeout deadline without holding HTTP semaphores across 3-second sleeps.
func (s *Service) ReadMergedSERPs(
	ctx context.Context,
	projectID uuid.UUID,
	queries []string,
	opts SerpReadOptions,
) (map[string]SerpReadOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	uniqueQueries, err := normalizeSERPQueries(queries)
	if err != nil {
		return nil, err
	}
	depth, err := validateSERPDepth(opts.Depth, false)
	if err != nil {
		return nil, err
	}
	device, osName, err := validateSERPDevice(opts.Device)
	if err != nil {
		return nil, err
	}

	project, locCode, langCode, locationName, err := s.resolveSERPMarketAndLocation(
		ctx, projectID, opts.LocationCode, opts.LanguageCode, opts.LocationName,
	)
	if err != nil {
		return nil, err
	}

	callCtx, isEstimateOnly := s.buildCallContext(ctx, project.ID, opts.EstimateOnly, opts.MaxCostUSD)
	outcomes, _, err := s.readMergedSERPsResolved(
		ctx,
		callCtx,
		isEstimateOnly,
		project.ID,
		uniqueQueries,
		locCode,
		langCode,
		locationName,
		depth,
		device,
		osName,
		opts.FinalURLs,
	)
	if err != nil {
		return nil, err
	}
	return outcomes, nil
}

func (s *Service) readMergedSERPsResolved(
	ctx context.Context,
	callCtx context.Context,
	isEstimateOnly bool,
	projectID uuid.UUID,
	uniqueQueries []string,
	locCode int,
	langCode string,
	locationName string,
	depth int,
	device string,
	osName string,
	finalURLs bool,
) (map[string]SerpReadOutcome, map[string]bool, error) {
	states := make([]*serpQueryState, len(uniqueQueries))
	var (
		totalEstUSD      float64
		needDataForSEO   bool
		coldMissStates   []*serpQueryState
		stage1ReplayList []*serpQueryState
	)

	// Step 1: Inspect serp-reads Stage-2 (value) and Stage-1 (receipt) across ALL queries upfront.
	for i, kw := range uniqueQueries {
		key := buildSerpReadsCacheKey(projectID, kw, locCode, langCode, locationName, depth, device, finalURLs)
		st := &serpQueryState{
			keyword:  kw,
			cacheKey: key,
		}
		if payload, hit := s.readSerpReadsStage2(key); hit {
			st.stage2Hit = true
			st.stage2Reads = payload.Reads
		} else if receipt, hit := s.readSerpReadsStage1(key); hit {
			st.replay = true
			needDataForSEO = true
			st.tasks = make([]*serpTaskTracker, len(receipt.TaskIDs))
			for j, id := range receipt.TaskIDs {
				st.tasks[j] = &serpTaskTracker{id: id, status: serpTaskPending}
			}
			stage1ReplayList = append(stage1ReplayList, st)
		} else {
			st.coldMiss = true
			needDataForSEO = true
			qEst, err := external.EstimateCostUSD(external.OperationSERPReadsTaskPost, external.EstimateInput{
				Keyword:   kw,
				Depth:     depth,
				FinalURLs: finalURLs,
			})
			if err != nil {
				return nil, nil, err
			}
			totalEstUSD += qEst
			coldMissStates = append(coldMissStates, st)
		}
		states[i] = st
	}
	totalEstUSD = roundUSD(totalEstUSD)

	// Step 2: Single upfront BudgetGuard check covering all cold-miss queries (and $0 on cache/receipt hit with EstimateOnly).
	if isEstimateOnly || totalEstUSD > 0 {
		if err := s.checkBudget(callCtx, serpOpReadsTaskPostStr, totalEstUSD); err != nil {
			return nil, nil, err
		}
	}

	if needDataForSEO && s.dataForSEO == nil {
		return nil, nil, fmt.Errorf("%w: DataForSEO client is not configured", domain.ErrExternalNotConfigured)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	// Establish ONE shared 40s collection deadline across all 1..10 queries.
	deadline := s.now().Add(ReadCollectTimeout)

	// Step 3: Submit paid 3-read task_post batches concurrently for cold-miss queries.
	if len(coldMissStates) > 0 {
		var postWG sync.WaitGroup
		scopeIdem := len(coldMissStates) > 1
		for idx, st := range coldMissStates {
			postWG.Add(1)
			go func(qIdx int, qState *serpQueryState) {
				defer postWG.Done()
				qCtx := scopedSubCallContext(callCtx, scopeIdem, "serp-post", qIdx)
				taskIDs, postFailed, postErr := s.postSerpReadTasks(
					qCtx, qState.keyword, locCode, langCode, locationName, depth, device, osName, finalURLs,
				)
				if postErr != nil {
					qState.postErr = postErr
					return
				}
				qState.postFailedCount = postFailed
				qState.tasks = make([]*serpTaskTracker, len(taskIDs))
				for i, id := range taskIDs {
					qState.tasks[i] = &serpTaskTracker{id: id, status: serpTaskPending}
				}
				s.putSerpReadsReceipt(qState.cacheKey, taskIDs)
			}(idx, st)
		}
		postWG.Wait()
		// Any accepted task_post has already persisted its Stage-1 receipt for free replay;
		// propagate caller cancellation immediately rather than polling or mutating cache state.
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}

	// Step 4: Unified concurrent polling across all pollable queries under ONE shared 40s deadline.
	// - Stage-1 receipt hits (replay == true) receive EXACTLY 1 free FetchTaskResult per taskID.
	// - Cold misses with final_urls == true skip polling and immediately return "processing".
	// - Cold misses with final_urls == false poll concurrently every 3s (sleeping OUTSIDE HTTP semaphores).
	pollableStates := make([]*serpQueryState, 0, len(stage1ReplayList)+len(coldMissStates))
	for _, st := range stage1ReplayList {
		pollableStates = append(pollableStates, st)
	}
	if !finalURLs {
		for _, st := range coldMissStates {
			if st.postErr == nil && len(st.tasks) > 0 {
				pollableStates = append(pollableStates, st)
			}
		}
	}

	if len(pollableStates) > 0 {
		s.pollSerpBatch(ctx, callCtx, pollableStates, deadline)
		// Preserve all paid Stage-1 receipts and avoid caching partial reads when caller cancels ctx.
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}

	// Step 5: Finalize per-query outcomes, upgrade receipts, or delete dead/empty receipts.
	outcomes := make(map[string]SerpReadOutcome, len(states))
	finalizedMap := make(map[string]bool, len(states))

	var (
		hasNonFatalResult bool
		firstFatalErr     error
	)

	for _, st := range states {
		outcome, finalized := s.finalizeSerpQueryState(st, depth, finalURLs)
		outcomes[st.keyword] = outcome
		finalizedMap[st.keyword] = finalized

		if outcome.Err != nil {
			if firstFatalErr == nil && isFatalSERPAccountError(outcome.Err) {
				firstFatalErr = outcome.Err
			}
		} else {
			hasNonFatalResult = true
		}
	}

	// If every query failed with a credential/account-level error and zero sibling queries succeeded,
	// bubble the fatal error directly to the caller.
	if !hasNonFatalResult && firstFatalErr != nil {
		return nil, nil, firstFatalErr
	}

	return outcomes, finalizedMap, nil
}

func (s *Service) postSerpReadTasks(
	callCtx context.Context,
	keyword string,
	locCode int,
	langCode string,
	locationName string,
	depth int,
	device string,
	osName string,
	finalURLs bool,
) (taskIDs []string, rejectedCount int, err error) {
	item := serpTaskPostRequest{
		Keyword:      keyword,
		LanguageCode: langCode,
		Device:       device,
		OS:           osName,
		Depth:        depth,
	}
	if locationName != "" {
		item.LocationName = locationName
	} else {
		loc := locCode
		item.LocationCode = &loc
	}
	if !finalURLs {
		prio := TaskPriorityHigh
		item.Priority = &prio
	}

	body := make([]serpTaskPostRequest, SERPReadsPerQuery)
	for i := range body {
		body[i] = item
	}

	var accepted []string
	_, err = s.dataForSEO.DoPaidMultiTask(callCtx, external.PaidCallRequest{
		Product:   external.ProductSERP,
		Operation: external.OperationSERPReadsTaskPost,
		Method:    http.MethodPost,
		Path:      serpTaskPostPath,
		Body:      body,
		EstimateInput: external.EstimateInput{
			Keyword:   keyword,
			Depth:     depth,
			FinalURLs: finalURLs,
		},
		ExpectedTaskStatus: serpTaskPostStatusOK,
		Retryable:          false,
	}, func(tasks []external.DataForSEOTask) error {
		accepted = make([]string, 0, len(tasks))
		for _, t := range tasks {
			if t.StatusCode == serpTaskPostStatusOK {
				id := strings.TrimSpace(domain.SanitizeNUL(t.ID))
				if id != "" {
					accepted = append(accepted, id)
				}
			}
		}
		if len(accepted) == 0 {
			return fmt.Errorf("%w: serp task_post accepted zero task IDs", domain.ErrInvalidResponse)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	rejected := SERPReadsPerQuery - len(accepted)
	if rejected < 0 {
		rejected = 0
	}
	return accepted, rejected, nil
}

func (s *Service) pollSerpBatch(
	ctx context.Context,
	callCtx context.Context,
	states []*serpQueryState,
	deadline time.Time,
) {
	for round := 0; ; round++ {
		if ctx.Err() != nil {
			return
		}

		remaining := deadline.Sub(s.now())

		var roundTasks []*serpTaskTracker
		for _, st := range states {
			if st.replay && st.replayDone {
				continue
			}
			if st.firstFatalPendingError() != nil {
				continue
			}
			if !st.replay && remaining < ReadPollMinTimeout {
				continue
			}
			for _, tk := range st.tasks {
				if tk.status == serpTaskPending {
					roundTasks = append(roundTasks, tk)
				}
			}
		}
		if len(roundTasks) == 0 {
			return
		}

		pollTimeout := remaining
		if pollTimeout < ReadPollMinTimeout {
			pollTimeout = ReadPollMinTimeout
		}

		// Poll all currently pending tasks concurrently; DataForSEOClient acquires and releases
		// its ProductFreeAux semaphore strictly around each individual HTTP request.
		var wg sync.WaitGroup
		for _, tk := range roundTasks {
			wg.Add(1)
			go func(tracker *serpTaskTracker) {
				defer wg.Done()
				pollCtx, cancel := context.WithTimeout(callCtx, pollTimeout)
				defer cancel()

				outcome, err := s.dataForSEO.FetchTaskResult(pollCtx, serpTaskGetPathPrefix+tracker.id)
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						// Always keep pending on timeout or caller cancellation so paid Stage-1 receipts stay replayable.
						return
					}
					if errors.Is(err, domain.ErrInvalidResponse) || errors.Is(err, domain.ErrValidation) {
						tracker.status = serpTaskFailed
						tracker.err = err
						return
					}
					// Non-terminal transport/rate-limit/auth/balance errors reaching task_get do NOT
					// indicate a dead upstream task: keep serpTaskPending so Stage-1 receipts are
					// never deleted and partial reads are never prematurely finalized.
					tracker.err = err
					return
				}

				tracker.err = nil
				switch outcome.State {
				case external.TaskStatePending:
					return
				case external.TaskStateCompleted:
					items, decErr := decodeSerpTaskGetItems(outcome.Task)
					if decErr != nil {
						tracker.status = serpTaskFailed
						tracker.err = decErr
						return
					}
					tracker.items = items
					tracker.status = serpTaskCompleted
				default:
					taskErr := fmt.Errorf(
						"%w: DataForSEO SERP task %s failed with status %d: %s",
						domain.ErrExternalUnavailable,
						tracker.id,
						outcome.UpstreamStatusCode,
						outcome.StatusMessage,
					)
					if outcome.Retryable {
						// Retryable upstream flake (e.g. 50000/40101): keep serpTaskPending so subsequent
						// poll rounds retry and Stage-1 receipts stay intact instead of being deleted.
						tracker.err = taskErr
						return
					}
					tracker.status = serpTaskFailed
					tracker.err = taskErr
				}
			}(tk)
		}
		wg.Wait()
		if ctx.Err() != nil {
			return
		}

		// Stage-1 receipt hits (replay == true) receive strictly 1 poll pass per taskID.
		for _, st := range states {
			if st.replay {
				st.replayDone = true
			}
		}

		// Determine if any non-replay query still has retryable pending tasks to poll.
		anyMoreNonReplayPending := false
		for _, st := range states {
			if !st.replay && st.firstFatalPendingError() == nil && st.hasPendingTasks() {
				anyMoreNonReplayPending = true
				break
			}
		}
		if !anyMoreNonReplayPending {
			return
		}

		// Never sleep past the shared 40s deadline or wake with less than ReadPollMinTimeout left.
		remaining = deadline.Sub(s.now())
		if remaining < ReadPollInterval+ReadPollMinTimeout {
			return
		}

		// Sleep OUTSIDE all HTTP semaphores (all goroutines from wg.Wait have already exited).
		if err := s.sleep(ctx, ReadPollInterval); err != nil {
			return
		}
	}
}

func (s *Service) finalizeSerpQueryState(
	st *serpQueryState,
	depth int,
	finalURLs bool,
) (outcome SerpReadOutcome, finalized bool) {
	if st.stage2Hit {
		merged := MergeSerpReads(st.stage2Reads)
		organic := ExtractOrganicItems(merged)
		reason := ""
		if len(organic) == 0 {
			reason = serpReasonNoOrganic
		}
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusCompleted,
			OK:           true,
			Depth:        depth,
			Items:        merged,
			OrganicItems: organic,
			Reason:       reason,
			CacheHit:     true,
		}, true
	}

	if st.postErr != nil {
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusFailed,
			OK:           false,
			Depth:        depth,
			Items:        []MergedSerpItem{},
			OrganicItems: []SerpResultItem{},
			CacheHit:     false,
			Err:          st.postErr,
		}, false
	}

	completedReads := make([][]SerpItem, 0, len(st.tasks))
	var (
		pendingCount         int
		failedCount          int
		firstTaskErr         error
		firstFatalPendingErr error
	)
	for _, tk := range st.tasks {
		switch tk.status {
		case serpTaskCompleted:
			completedReads = append(completedReads, tk.items)
		case serpTaskPending:
			pendingCount++
			if firstFatalPendingErr == nil && isFatalSERPAccountError(tk.err) {
				firstFatalPendingErr = tk.err
			}
		case serpTaskFailed:
			failedCount++
			if firstTaskErr == nil && tk.err != nil {
				firstTaskErr = tk.err
			}
		}
	}

	// Preserve the paid Stage-1 receipt (never deleting it and never upgrading partial reads
	// into 12-hour caches) while surfacing fatal auth/balance/configuration errors cleanly.
	if firstFatalPendingErr != nil {
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusFailed,
			OK:           false,
			Depth:        depth,
			Items:        []MergedSerpItem{},
			OrganicItems: []SerpResultItem{},
			CacheHit:     false,
			Err:          firstFatalPendingErr,
		}, false
	}

	pending := pendingCount > 0
	anyFailed := failedCount > 0 || st.postFailedCount > 0
	merged := MergeSerpReads(completedReads)
	organic := ExtractOrganicItems(merged)

	// Spec §4.4.B.4: pending && final_urls -> return "processing" without upgrading receipt.
	if pending && finalURLs {
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusProcessing,
			OK:           true,
			Depth:        depth,
			Items:        []MergedSerpItem{},
			OrganicItems: []SerpResultItem{},
			CacheHit:     false,
		}, false
	}

	// Spec §4.4.B.4: len(merged) > 0 -> upgrade only when !pending; return partial items if pending && !final_urls.
	if len(merged) > 0 {
		if !pending {
			s.upgradeSerpReadsReceipt(st.cacheKey, completedReads)
		}
		reason := ""
		if len(organic) == 0 {
			reason = serpReasonNoOrganic
		}
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusCompleted,
			OK:           true,
			Depth:        depth,
			Items:        merged,
			OrganicItems: organic,
			Reason:       reason,
			CacheHit:     false,
		}, !pending
	}

	// Spec §4.4.B.4: len(merged) == 0 && pending -> return "processing" keeping Stage-1 receipt.
	if pending {
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusProcessing,
			OK:           true,
			Depth:        depth,
			Items:        []MergedSerpItem{},
			OrganicItems: []SerpResultItem{},
			CacheHit:     false,
		}, false
	}

	// Spec §4.4.B.4: len(merged) == 0 && !pending -> delete receipt so future retries do not wedge.
	s.deleteSerpReadsEntry(st.cacheKey)
	if anyFailed {
		retErr := firstTaskErr
		if retErr == nil || (!isFatalSERPAccountError(retErr) && !errors.Is(retErr, domain.ErrExternalUnavailable)) {
			retErr = fmt.Errorf("%w: all SERP reads failed for %q", domain.ErrExternalUnavailable, st.keyword)
		}
		return SerpReadOutcome{
			Keyword:      st.keyword,
			Status:       serpStatusFailed,
			OK:           false,
			Depth:        depth,
			Items:        []MergedSerpItem{},
			OrganicItems: []SerpResultItem{},
			CacheHit:     false,
			Err:          retErr,
		}, false
	}

	return SerpReadOutcome{
		Keyword:      st.keyword,
		Status:       serpStatusCompleted,
		OK:           true,
		Depth:        depth,
		Items:        []MergedSerpItem{},
		OrganicItems: []SerpResultItem{},
		Reason:       serpReasonNoOrganic,
		CacheHit:     false,
	}, false
}
