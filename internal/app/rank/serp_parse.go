package rank

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// ParsedSERP is the target-domain reading of one completed task_get SERP. Position and
// URL are nil when no organic item matches the target; a first match without any rank
// leaves Position nil and keeps its URL. Features is never nil.
type ParsedSERP struct {
	Position *int
	URL      *string
	Features []string
}

// ParseSERPTask reads one completed organic task_get entry for target (Spec 3.3 Phase 2
// step 3). Every item first passes keywords.UnwrapGoogleGotoItem, so a Google /goto
// redirect is credited to its breadcrumb host and never to google.com. The target
// ranks at the first organic item whose bare host equals target or is a subdomain of it
// (case-insensitive); its position is rank_group, falling back to rank_absolute only
// when rank_group is nil, and its URL is kept as served (Phase 4 unwraps /goto). When
// that first item has neither, Position is nil but URL is still that item's URL
// (url = organicMatch.URL), and no later item is credited. Features are the distinct
// non-empty item types in SERP order. A task without a result (40501 "No Search
// Results.") is a valid empty SERP.
func ParseSERPTask(task external.DataForSEOTask, target string) (ParsedSERP, error) {
	out := ParsedSERP{Features: []string{}}
	if len(task.Result) == 0 {
		return out, nil
	}
	var result struct {
		Items []keywords.SerpItem `json:"items"`
	}
	if err := json.Unmarshal(task.Result[0], &result); err != nil {
		return ParsedSERP{}, fmt.Errorf("%w: decode SERP result of task %s: %v", domain.ErrInvalidResponse, task.ID, err)
	}

	host := bareHost(target)
	seen := make(map[string]bool, len(result.Items))
	matched := false
	for _, raw := range result.Items {
		item := keywords.UnwrapGoogleGotoItem(raw)
		if typ := strings.TrimSpace(item.Type); typ != "" && !seen[typ] {
			seen[typ] = true
			out.Features = append(out.Features, typ)
		}
		if matched || item.Type != "organic" || item.Domain == nil || !hostMatches(*item.Domain, host) {
			continue
		}
		// Only the first matching item counts: without a position it leaves the
		// target unranked at its URL, and a later matching item is never credited.
		matched = true
		if item.URL != "" {
			out.URL = ptr(item.URL)
		}
		pos := item.RankGroup
		if pos == nil {
			pos = item.RankAbsolute
		}
		if pos != nil {
			out.Position = ptr(*pos)
		}
	}
	return out, nil
}

// bareHost lowercases a host and strips surrounding space, a trailing dot and a leading "www.".
func bareHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	return strings.TrimPrefix(h, "www.")
}

// hostMatches reports whether dom is target or one of its subdomains. A label boundary
// is required, so notexample.com and example.com.evil.io never match example.com.
func hostMatches(dom, target string) bool {
	if target == "" {
		return false
	}
	d := bareHost(dom)
	return d == target || strings.HasSuffix(d, "."+target)
}
