package domainintel

import (
	"context"
	"errors"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

func TestGetRankedKeywords_LimitOffsetAndIncludeSubdomains(t *testing.T) {
	h := newServiceTestHarness(t)
	ctx := context.Background()

	enqueue := func() {
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "labs-ranked-keywords-200"))
	}
	lastBody := func(wantCalls int) map[string]any {
		t.Helper()
		calls := h.srv.Calls()
		if len(calls) != wantCalls {
			t.Fatalf("upstream calls = %d, want %d", len(calls), wantCalls)
		}
		return decodeFirstTaskReq(t, calls[len(calls)-1].Body)
	}
	assertNoIncludeSubdomainsKey := func(label string, body map[string]any) {
		t.Helper()
		if _, ok := body["include_subdomains"]; ok {
			t.Fatalf("%s: body carries include_subdomains key: %#v", label, body)
		}
	}

	base := RankedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
		Limit:     intPtr(25),
		Offset:    intPtr(50),
	}

	// Cold EstimateOnly estimates EstimateInput{Rows: 25}: 0.012 + 25*0.00012.
	estIn := base
	estIn.EstimateOnly = true
	_, err := h.svc.GetRankedKeywords(ctx, estIn)
	var estErr *external.EstimateOnlyError
	if !errors.As(err, &estErr) {
		t.Fatalf("EstimateOnly limit 25 err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "limit 25 EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.015)

	// Offset alone defaults the limit to 50 rows: 0.012 + 50*0.00012.
	_, err = h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
		ProjectID:    h.usProject.ID,
		Domain:       "example.com",
		Offset:       intPtr(100),
		EstimateOnly: true,
	})
	estErr = nil
	if !errors.As(err, &estErr) {
		t.Fatalf("EstimateOnly offset-only err = %v, want *external.EstimateOnlyError", err)
	}
	assertNearUSD(t, "offset-only EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.018)
	if got := len(h.srv.Calls()); got != 0 {
		t.Fatalf("EstimateOnly made %d upstream calls, want 0", got)
	}

	// Paid call 1: limit 25, offset 50 reach the body directly.
	enqueue()
	first, err := h.svc.GetRankedKeywords(ctx, base)
	if err != nil {
		t.Fatalf("GetRankedKeywords limit 25 offset 50: %v", err)
	}
	if first.CacheHit || first.Limit != 25 || first.Offset != 50 || first.Scope != ScopeSubdomains {
		t.Fatalf("limit/offset page mismatch: %+v", first)
	}
	body := lastBody(1)
	if body["limit"] != float64(25) || body["offset"] != float64(50) {
		t.Fatalf("limit/offset body = limit %v offset %v, want 25/50", body["limit"], body["offset"])
	}
	if _, ok := body["filters"]; ok {
		t.Fatalf("subdomains scope must not pin a host: %#v", body["filters"])
	}
	assertNoIncludeSubdomainsKey("nil include_subdomains", body)

	// Paid call 2: offset 75 is a distinct cache key.
	enqueue()
	second := base
	second.Offset = intPtr(75)
	page2, err := h.svc.GetRankedKeywords(ctx, second)
	if err != nil {
		t.Fatalf("GetRankedKeywords offset 75: %v", err)
	}
	if page2.CacheHit || page2.Offset != 75 {
		t.Fatalf("offset 75 page mismatch: %+v", page2)
	}
	if body := lastBody(2); body["offset"] != float64(75) || body["limit"] != float64(25) {
		t.Fatalf("offset 75 body = limit %v offset %v", body["limit"], body["offset"])
	}

	// Repeating the first request is a cache hit with no new call.
	hit, err := h.svc.GetRankedKeywords(ctx, base)
	if err != nil {
		t.Fatalf("GetRankedKeywords repeat: %v", err)
	}
	if !hit.CacheHit || hit.Limit != 25 || hit.Offset != 50 {
		t.Fatalf("repeat limit/offset want cache hit, got %+v", hit)
	}
	if got := len(h.srv.Calls()); got != 2 {
		t.Fatalf("cache hit made a call: %d total, want 2", got)
	}

	// Paid call 3: UI Page 2, PageSize 50 does not collide with Offset 50,
	// and keeps its pre-existing request and cache key byte-identical.
	enqueue()
	ui, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
		ProjectID: h.usProject.ID,
		Domain:    "example.com",
		Page:      2,
		PageSize:  50,
	})
	if err != nil {
		t.Fatalf("GetRankedKeywords UI page 2: %v", err)
	}
	if ui.CacheHit || ui.Page != 2 || ui.PageSize != 50 || ui.Limit != 0 || ui.Offset != 0 {
		t.Fatalf("UI page mismatch: %+v", ui)
	}
	if body := lastBody(3); body["limit"] != float64(50) || body["offset"] != float64(50) {
		t.Fatalf("UI body = limit %v offset %v, want 50/50", body["limit"], body["offset"])
	}
	uiKey, err := marshalCacheKey(map[string]any{
		"project_id":    h.usProject.ID.String(),
		"hostname":      "example.com",
		"scope":         string(ScopeSubdomains),
		"path":          "",
		"location_code": 2840,
		"language_code": "en",
		"item_types":    []string{"organic"},
		"page":          2,
		"page_size":     50,
		"sort":          "traffic",
		"order":         "desc",
		"filters":       nil,
		"search":        "",
	})
	if err != nil {
		t.Fatalf("marshalCacheKey: %v", err)
	}
	var uiCached RankedKeywordsPage
	if !h.svc.readCache(CacheNamespaceKeywords, uiKey, &uiCached) || uiCached.Page != 2 {
		t.Fatalf("UI cache key changed: no entry under the pre-existing page/page_size key")
	}

	// Paid call 4: Limit 50, Offset 50 sends the same vendor request as UI
	// page 2 but must not read the UI cache entry.
	enqueue()
	same := base
	same.Limit = intPtr(50)
	sameReq, err := h.svc.GetRankedKeywords(ctx, same)
	if err != nil {
		t.Fatalf("GetRankedKeywords limit 50 offset 50: %v", err)
	}
	if sameReq.CacheHit || sameReq.Limit != 50 || sameReq.Offset != 50 {
		t.Fatalf("limit 50 offset 50 collided with UI page 2: %+v", sameReq)
	}
	if body := lastBody(4); body["limit"] != float64(50) || body["offset"] != float64(50) {
		t.Fatalf("limit 50 offset 50 body = limit %v offset %v", body["limit"], body["offset"])
	}

	// Paid call 5: IncludeSubdomains false narrows to Scope "domain" with a
	// host pin, sends no include_subdomains key, and misses the nil-call key.
	enqueue()
	narrow := base
	narrow.IncludeSubdomains = boolPtr(false)
	narrowPage, err := h.svc.GetRankedKeywords(ctx, narrow)
	if err != nil {
		t.Fatalf("GetRankedKeywords include_subdomains false: %v", err)
	}
	if narrowPage.CacheHit || narrowPage.Scope != ScopeDomain {
		t.Fatalf("include_subdomains false page mismatch: %+v", narrowPage)
	}
	body = lastBody(5)
	assertNoIncludeSubdomainsKey("include_subdomains false", body)
	domainTarget, err := ParseResearchTarget("example.com", nil, boolPtr(false))
	if err != nil {
		t.Fatalf("ParseResearchTarget: %v", err)
	}
	wantPin := BuildRankedKeywordsScopeFilter(domainTarget)
	if len(wantPin) == 0 {
		t.Fatalf("domain scope must produce a host pin")
	}
	if got, want := marshalJSONNoEscape(t, body["filters"]), marshalJSONNoEscape(t, wantPin); got != want {
		t.Fatalf("host pin mismatch:\n got: %s\nwant: %s", got, want)
	}

	// Out-of-range Limit/Offset fail with ErrValidation at 0 calls.
	for _, tc := range []struct {
		name          string
		limit, offset *int
	}{
		{"limit 0", intPtr(0), nil},
		{"limit 101", intPtr(101), nil},
		{"offset -1", nil, intPtr(-1)},
		{"offset 1001", nil, intPtr(1001)},
	} {
		_, err := h.svc.GetRankedKeywords(ctx, RankedKeywordsInput{
			ProjectID: h.usProject.ID,
			Domain:    "example.com",
			Limit:     tc.limit,
			Offset:    tc.offset,
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s err = %v, want domain.ErrValidation", tc.name, err)
		}
	}
	if got := len(h.srv.Calls()); got != 5 {
		t.Fatalf("validation rejections called upstream: %d total, want 5", got)
	}

	// Five paid calls on one route: limit 25/offset 50, offset 75, UI page 2,
	// limit 50/offset 50, and include_subdomains false. The brief's budget of
	// 3 grows by 2 for the limit-50 collision probe and the R30-F7 host-pin miss.
	h.srv.AssertPositiveCallBudget(t, 5)
}
