package external_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"

	"github.com/quasarank/quasarank/internal/infra/external"
)

func TestKeywordMarketHelpers(t *testing.T) {
	t.Run("ResolveKeywordDataCountryCode", func(t *testing.T) {
		if got := external.ResolveKeywordDataCountryCode(1001634, "Curitiba,State of Parana,Brazil"); got != 2076 {
			t.Fatalf("ResolveKeywordDataCountryCode(1001634, Brazil city) = %d, want 2076", got)
		}
		if got := external.ResolveKeywordDataCountryCode(1024885, "Pittsburgh, Pennsylvania,  United States "); got != 2840 {
			t.Fatalf("ResolveKeywordDataCountryCode(1024885, US city) = %d, want 2840", got)
		}
		// Known country codes pass through unchanged.
		if got := external.ResolveKeywordDataCountryCode(2840, ""); got != 2840 {
			t.Fatalf("ResolveKeywordDataCountryCode(2840, empty) = %d, want 2840", got)
		}
		if got := external.ResolveKeywordDataCountryCode(2352, "Reykjavik,Iceland"); got != 2352 {
			t.Fatalf("ResolveKeywordDataCountryCode(2352, Iceland city) = %d, want 2352", got)
		}
		// Unknown code with empty or unmatched location name passes through unchanged.
		if got := external.ResolveKeywordDataCountryCode(1001634, ""); got != 1001634 {
			t.Fatalf("ResolveKeywordDataCountryCode(1001634, empty) = %d, want 1001634", got)
		}
		if got := external.ResolveKeywordDataCountryCode(1001634, "Nowhere,Atlantis"); got != 1001634 {
			t.Fatalf("ResolveKeywordDataCountryCode(1001634, unknown) = %d, want 1001634", got)
		}
	})

	t.Run("ResolveKeywordDataLanguage", func(t *testing.T) {
		if got := external.ResolveKeywordDataLanguage(2840, "es"); got != "es" {
			t.Fatalf("ResolveKeywordDataLanguage(2840, es) = %q, want es", got)
		}
		if got := external.ResolveKeywordDataLanguage(2840, "fr"); got != "en" {
			t.Fatalf("ResolveKeywordDataLanguage(2840, fr) = %q, want en", got)
		}
		if got := external.ResolveKeywordDataLanguage(2203, "en"); got != "cs" {
			t.Fatalf("ResolveKeywordDataLanguage(2203, en) = %q, want cs", got)
		}
		if got := external.ResolveKeywordDataLanguage(2352, "en"); got != "is" {
			t.Fatalf("ResolveKeywordDataLanguage(2352, en) = %q, want is", got)
		}
		if got := external.ResolveKeywordDataLanguage(2840, ""); got != "en" {
			t.Fatalf("ResolveKeywordDataLanguage(2840, empty) = %q, want en", got)
		}
		if got := external.ResolveKeywordDataLanguage(2756, "it"); got != "it" {
			t.Fatalf("ResolveKeywordDataLanguage(2756, it) = %q, want it", got)
		}
		if got := external.ResolveKeywordDataLanguage(999999, "de"); got != "de" {
			t.Fatalf("ResolveKeywordDataLanguage(unknown, de) = %q, want de", got)
		}
		if got := external.ResolveKeywordDataLanguage(999999, ""); got != "en" {
			t.Fatalf("ResolveKeywordDataLanguage(unknown, empty) = %q, want en", got)
		}
	})

	t.Run("IsAdsKeyword", func(t *testing.T) {
		valid := []string{
			"b2b saas seo",
			"enterprise analytics platform",
			"soc2 compliance 2026",
			strings.Repeat("a", 80),
			"one two three four five six seven eight nine ten",
			"s\u00f6kmotoroptimering",
			"\u65e5\u672c\u8a9e seo",
			"cloud-native/kubernetes",
			"c++ developer tools",
		}
		for _, kw := range valid {
			if !external.IsAdsKeyword(kw) {
				t.Errorf("IsAdsKeyword(%q) = false, want true", kw)
			}
		}

		invalid := []string{
			"",
			"   ",
			strings.Repeat("a", 81),
			strings.Repeat("\u00e9", 81),
			"one two three four five six seven eight nine ten eleven",
			"launch " + string(rune(0x1F680)),
			"smile " + string(rune(0x1F600)),
			"sun " + string(rune(0x2600)),
			"sparkle " + string(rune(0x2728)),
			"check " + string(rune(0x2705)),
			"brand " + string(rune(0x00A9)),
			"null\x00byte",
			"line\nbreak",
		}
		for _, badCh := range "!@%,*(){}<>|^~;=?`" {
			invalid = append(invalid, "saas "+string(badCh)+" tool")
		}
		for _, kw := range invalid {
			if external.IsAdsKeyword(kw) {
				t.Errorf("IsAdsKeyword(%q) = true, want false", kw)
			}
		}
	})

	t.Run("AdsLanguageCode", func(t *testing.T) {
		aliases := map[string]string{
			"nb":    "no",
			"he":    "iw",
			"zh-CN": "zh_CN",
			"zh-TW": "zh_TW",
		}
		for in, want := range aliases {
			if got := external.AdsLanguageCode(in); got != want {
				t.Errorf("AdsLanguageCode(%q) = %q, want %q", in, got, want)
			}
		}

		allowed46 := []string{
			"ar", "bn", "bg", "ca", "zh_CN", "zh_TW", "hr", "cs", "da", "nl",
			"en", "et", "fa", "fi", "fr", "de", "el", "iw", "hi", "hu",
			"is", "id", "it", "ja", "ko", "lv", "lt", "ms", "no", "pl",
			"pt", "ro", "ru", "sr", "sk", "sl", "es", "sv", "tl", "ta",
			"te", "th", "tr", "uk", "ur", "vi",
		}
		if len(allowed46) != 46 {
			t.Fatalf("expected 46 allowlist codes, got %d", len(allowed46))
		}
		for _, code := range allowed46 {
			if got := external.AdsLanguageCode(code); got != code {
				t.Errorf("AdsLanguageCode(%q) = %q, want %q", code, got, code)
			}
		}

		rejected := []string{"", "  ", "sq", "af", "fil", "pt-BR", "es-419", "zz"}
		for _, code := range rejected {
			if got := external.AdsLanguageCode(code); got != "" {
				t.Errorf("AdsLanguageCode(%q) = %q, want empty string", code, got)
			}
		}
		if external.AdsLanguageCodesLen() != 46 {
			t.Fatalf("len(adsLanguageCodes) = %d, want 46", external.AdsLanguageCodesLen())
		}
		if external.AdsLanguageAliasesLen() != 4 {
			t.Fatalf("len(adsLanguageAliases) = %d, want 4", external.AdsLanguageAliasesLen())
		}
	})

	t.Run("RangeTableInvariantsAndWireCompatibility", func(t *testing.T) {
		var latinCount int
		for i, r := range external.ExtendedPictographicTable.R16 {
			if r.Lo > r.Hi || r.Stride != 1 {
				t.Fatalf("R16[%d] invalid range: %+v", i, r)
			}
			if i > 0 && external.ExtendedPictographicTable.R16[i-1].Hi >= r.Lo {
				t.Fatalf("R16[%d] overlaps or unsorted: prev=%+v cur=%+v", i, external.ExtendedPictographicTable.R16[i-1], r)
			}
			if r.Hi <= 0x00FF {
				latinCount++
			}
		}
		if external.ExtendedPictographicTable.LatinOffset != latinCount {
			t.Fatalf("LatinOffset = %d, want %d", external.ExtendedPictographicTable.LatinOffset, latinCount)
		}
		for i, r := range external.ExtendedPictographicTable.R32 {
			if r.Lo > r.Hi || r.Stride != 1 || r.Lo <= 0xFFFF {
				t.Fatalf("R32[%d] invalid range: %+v", i, r)
			}
			if i > 0 && external.ExtendedPictographicTable.R32[i-1].Hi >= r.Lo {
				t.Fatalf("R32[%d] overlaps or unsorted: prev=%+v cur=%+v", i, external.ExtendedPictographicTable.R32[i-1], r)
			}
		}

		// Additive fields on domain DTOs must omit when empty to preserve Iteration 1 wire compatibility.
		rawPayload, err := json.Marshal(domain.SearchDataEnrichPayload{Keywords: []string{"seo"}})
		if err != nil {
			t.Fatalf("marshal payload failed: %v", err)
		}
		if got := string(rawPayload); got != `{"keywords":["seo"]}` {
			t.Fatalf("minimal SearchDataEnrichPayload JSON = %s, want {\"keywords\":[\"seo\"]}", got)
		}
		rawKw, err := json.Marshal(domain.EnrichedKeyword{Keyword: "seo"})
		if err != nil {
			t.Fatalf("marshal enriched keyword failed: %v", err)
		}
		if got := string(rawKw); got != `{"keyword":"seo"}` {
			t.Fatalf("minimal EnrichedKeyword JSON = %s, want {\"keyword\":\"seo\"}", got)
		}
	})
}

func TestLocalSearchDataEnricher_ThreeBranchesAndEstimateOnly(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC))

	t.Run("validation rejects empty keywords and unsupported country with zero egress", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "unexpected call", http.StatusInternalServerError)
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		if _, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{Keywords: []string{"   ", ""}},
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("empty keywords error = %v, want ErrValidation", err)
		}

		if _, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{Keywords: []string{"b2b saas"}, Country: "ZZ"},
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("unsupported country error = %v, want ErrValidation", err)
		}

		if _, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{Keywords: []string{"b2b saas"}, LocationCode: -1},
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("negative location_code error = %v, want ErrValidation", err)
		}

		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP calls on validation failures, got %d", hits.Load())
		}
		assertZeroLedgerRows(t, store)
	})

	t.Run("Branch A: US Labs national with Clickstream preference and deduplication", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var (
			mu       sync.Mutex
			reqPaths []string
			reqBody  []map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var tasks []map[string]any
			if err := json.Unmarshal(body, &tasks); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			reqPaths = append(reqPaths, r.URL.Path)
			reqBody = tasks
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0.02448,
				"tasks_count": 1,
				"tasks_error": 0,
				"tasks": [{
					"id": "task-branch-a",
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.02448,
					"result_count": 1,
					"result": [{
						"se_type": "google",
						"location_code": 2840,
						"language_code": "en",
						"items_count": 2,
						"items": [
							{
								"keyword": "enterprise geo",
								"keyword_info": {
									"search_volume": 420,
									"cpc": 2.10,
									"competition": 0.35,
									"monthly_searches": [
										{"year": 2026, "month": 10, "search_volume": 450}
									]
								},
								"keyword_info_normalized_with_clickstream": {
									"search_volume": null,
									"monthly_searches": null
								},
								"keyword_properties": {"keyword_difficulty": 28},
								"search_intent_info": {"main_intent": "informational"}
							},
							{
								"keyword": "b2b saas seo",
								"keyword_info": {
									"search_volume": 1200,
									"cpc": 4.25,
									"competition": 0.65,
									"monthly_searches": [
										{"year": 2026, "month": 10, "search_volume": 1200}
									]
								},
								"keyword_info_normalized_with_clickstream": {
									"search_volume": 1540,
									"monthly_searches": [
										{"year": 2026, "month": 10, "search_volume": 1600},
										{"year": 2026, "month": 9, "search_volume": 1480}
									]
								},
								"keyword_properties": {"keyword_difficulty": 42},
								"search_intent_info": {"main_intent": "commercial"}
							}
						]
					}]
				}]
			}`))
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		resp, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
			Payload: domain.SearchDataEnrichPayload{
				Keywords:           []string{"B2B SaaS SEO", "  b2b saas seo ", "Enterprise GEO", ""},
				LocationCode:       2840,
				Language:           "en",
				IncludeClickstream: true,
			},
		})
		if err != nil {
			t.Fatalf("Branch A Enrich failed: %v", err)
		}
		if resp.Status != domain.StatusOK {
			t.Fatalf("Status = %q, want %q", resp.Status, domain.StatusOK)
		}
		if resp.Meta.ProviderVersion != "local-dataforseo-v1" {
			t.Fatalf("ProviderVersion = %q, want local-dataforseo-v1", resp.Meta.ProviderVersion)
		}

		mu.Lock()
		if len(reqPaths) != 1 || reqPaths[0] != "/v3/dataforseo_labs/google/keyword_overview/live" {
			t.Fatalf("reqPaths = %v, want [/v3/dataforseo_labs/google/keyword_overview/live]", reqPaths)
		}
		if len(reqBody) != 1 {
			t.Fatalf("expected 1 Labs task in body, got %d", len(reqBody))
		}
		if got, ok := reqBody[0]["include_clickstream_data"].(bool); !ok || !got {
			t.Fatalf("include_clickstream_data = %v (ok=%v), want true", reqBody[0]["include_clickstream_data"], ok)
		}
		if got := int(reqBody[0]["location_code"].(float64)); got != 2840 {
			t.Fatalf("location_code = %d, want 2840", got)
		}
		mu.Unlock()

		if len(resp.Result.Keywords) != 2 {
			t.Fatalf("len(Keywords) = %d, want 2", len(resp.Result.Keywords))
		}

		// Item 0: caller casing preserved, clickstream volume & monthly searches preferred, cpc/competition retained from keyword_info.
		k0 := resp.Result.Keywords[0]
		if k0.Keyword != "B2B SaaS SEO" {
			t.Fatalf("k0.Keyword = %q, want B2B SaaS SEO", k0.Keyword)
		}
		if k0.SearchVolume != 1540 {
			t.Fatalf("k0.SearchVolume = %d, want 1540 (clickstream)", k0.SearchVolume)
		}
		if k0.Difficulty != 42 || k0.Intent != "commercial" || k0.Source != "labs" {
			t.Fatalf("k0 = %+v, want difficulty=42 intent=commercial source=labs", k0)
		}
		if k0.CPC == nil || *k0.CPC != 4.25 {
			t.Fatalf("k0.CPC = %v, want 4.25", k0.CPC)
		}
		if k0.Competition == nil || *k0.Competition != 0.65 {
			t.Fatalf("k0.Competition = %v, want 0.65", k0.Competition)
		}
		if len(k0.MonthlySearches) != 2 || k0.MonthlySearches[0].SearchVolume != 1600 || k0.MonthlySearches[1].SearchVolume != 1480 {
			t.Fatalf("k0.MonthlySearches = %+v, want clickstream monthly searches", k0.MonthlySearches)
		}

		// Item 1: null clickstream search_volume falls back to keyword_info.
		k1 := resp.Result.Keywords[1]
		if k1.Keyword != "Enterprise GEO" || k1.SearchVolume != 420 || k1.Source != "labs" {
			t.Fatalf("k1 = %+v, want Enterprise GEO vol=420 source=labs", k1)
		}
		if len(k1.MonthlySearches) != 1 || k1.MonthlySearches[0].SearchVolume != 450 {
			t.Fatalf("k1.MonthlySearches = %+v, want keyword_info monthly searches", k1.MonthlySearches)
		}
	})

	t.Run("Branch B: US Labs + city LocationName parallel merge, forces clickstream false, strict no-fallback", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var (
			mu          sync.Mutex
			labsTasks   []map[string]any
			adsTasks    []map[string]any
			inFlight    atomic.Int32
			maxInFlight atomic.Int32
			bothArrived = make(chan struct{})
			arrivedCnt  atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			// Synchronize both parallel requests so we prove they run concurrently.
			if arrivedCnt.Add(1) == 2 {
				close(bothArrived)
			} else {
				select {
				case <-bothArrived:
				case <-time.After(3 * time.Second):
				}
			}

			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var tasks []map[string]any
			if err := json.Unmarshal(body, &tasks); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v3/dataforseo_labs/google/keyword_overview/live":
				mu.Lock()
				labsTasks = tasks
				mu.Unlock()
				_, _ = w.Write([]byte(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.01236,
					"tasks_count": 1,
					"tasks_error": 0,
					"tasks": [{
						"id": "task-branch-b-labs",
						"status_code": 20000,
						"status_message": "Ok.",
						"cost": 0.01236,
						"result_count": 1,
						"result": [{
							"items": [
								{
									"keyword": "b2b saas seo",
									"keyword_info": {"search_volume": 9900, "cpc": 9.99, "competition": 0.99},
									"keyword_properties": {"keyword_difficulty": 55},
									"search_intent_info": {"main_intent": "commercial"}
								},
								{
									"keyword": "bad!keyword",
									"keyword_info": {"search_volume": 7777, "cpc": 7.77, "competition": 0.77},
									"keyword_properties": {"keyword_difficulty": 31},
									"search_intent_info": {"main_intent": "navigational"}
								},
								{
									"keyword": "omitted by ads",
									"keyword_info": {"search_volume": 5555, "cpc": 5.55, "competition": 0.55},
									"keyword_properties": {"keyword_difficulty": 19},
									"search_intent_info": {"main_intent": "informational"}
								}
							]
						}]
					}]
				}`))
			case "/v3/keywords_data/google_ads/search_volume/live":
				mu.Lock()
				adsTasks = tasks
				mu.Unlock()
				_, _ = w.Write([]byte(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.09,
					"tasks_count": 1,
					"tasks_error": 0,
					"tasks": [{
						"id": "task-branch-b-ads",
						"status_code": 20000,
						"status_message": "Ok.",
						"cost": 0.09,
						"result_count": 1,
						"result": [
							{
								"keyword": "b2b saas seo",
								"search_volume": 320,
								"cpc": 3.75,
								"competition": "MEDIUM",
								"competition_index": 48,
								"monthly_searches": [
									{"year": 2026, "month": 10, "search_volume": 340},
									{"year": 2026, "month": 9, "search_volume": 300}
								]
							}
						]
					}]
				}`))
			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		resp, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{
				Keywords:           []string{"B2B SaaS SEO", "bad!keyword", "omitted by ads"},
				LocationCode:       2840,
				LocationName:       "Pittsburgh,Pennsylvania,United States",
				Language:           "en",
				IncludeClickstream: true, // MUST be forced false on Labs in Branch B
			},
		})
		if err != nil {
			t.Fatalf("Branch B Enrich failed: %v", err)
		}
		if maxInFlight.Load() < 2 {
			t.Fatalf("expected Labs and Google Ads to execute in parallel (maxInFlight=%d)", maxInFlight.Load())
		}

		mu.Lock()
		// Assert Labs request JSON explicitly has include_clickstream_data: false and location_code: 2840.
		if len(labsTasks) != 1 {
			t.Fatalf("expected 1 Labs task, got %d", len(labsTasks))
		}
		csVal, hasCS := labsTasks[0]["include_clickstream_data"]
		if !hasCS {
			t.Fatalf("Labs request missing explicit include_clickstream_data key: %v", labsTasks[0])
		}
		if b, ok := csVal.(bool); !ok || b {
			t.Fatalf("Labs include_clickstream_data = %v, want false", csVal)
		}
		if got := int(labsTasks[0]["location_code"].(float64)); got != 2840 {
			t.Fatalf("Labs location_code = %d, want 2840", got)
		}

		// Assert Google Ads request JSON has location_name, NO location_code, and excludes bad!keyword.
		if len(adsTasks) != 1 {
			t.Fatalf("expected 1 Google Ads task, got %d", len(adsTasks))
		}
		if _, hasCode := adsTasks[0]["location_code"]; hasCode {
			t.Fatalf("Google Ads request must omit location_code when location_name is set: %v", adsTasks[0])
		}
		if got := adsTasks[0]["location_name"]; got != "Pittsburgh,Pennsylvania,United States" {
			t.Fatalf("Google Ads location_name = %v, want Pittsburgh,Pennsylvania,United States", got)
		}
		adsKwsRaw, _ := adsTasks[0]["keywords"].([]any)
		if len(adsKwsRaw) != 2 {
			t.Fatalf("Google Ads keywords = %v, want 2 valid keywords (bad!keyword filtered)", adsKwsRaw)
		}
		mu.Unlock()

		if len(resp.Result.Keywords) != 3 {
			t.Fatalf("len(Keywords) = %d, want 3", len(resp.Result.Keywords))
		}

		// 1. Valid keyword merged from Labs (Difficulty, Intent) + Google Ads (Volume, CPC, Competition, MonthlySearches).
		k0 := resp.Result.Keywords[0]
		if k0.Keyword != "B2B SaaS SEO" || k0.Source != "google_ads" {
			t.Fatalf("k0 = %+v, want B2B SaaS SEO source=google_ads", k0)
		}
		if k0.Difficulty != 55 || k0.Intent != "commercial" {
			t.Fatalf("k0 Labs fields = diff=%v intent=%q, want 55/commercial", k0.Difficulty, k0.Intent)
		}
		if k0.SearchVolume != 320 {
			t.Fatalf("k0.SearchVolume = %d, want 320 (Ads, not Labs 9900)", k0.SearchVolume)
		}
		if k0.CPC == nil || *k0.CPC != 3.75 {
			t.Fatalf("k0.CPC = %v, want 3.75", k0.CPC)
		}
		if k0.Competition == nil || *k0.Competition != 0.48 {
			t.Fatalf("k0.Competition = %v, want 0.48 (48/100)", k0.Competition)
		}
		if len(k0.MonthlySearches) != 2 || k0.MonthlySearches[0].SearchVolume != 340 {
			t.Fatalf("k0.MonthlySearches = %+v, want Ads monthly searches", k0.MonthlySearches)
		}

		// 2. Rejected by IsAdsKeyword -> keeps Labs Difficulty/Intent, ZERO fallback for Volume/CPC/Competition.
		k1 := resp.Result.Keywords[1]
		if k1.Keyword != "bad!keyword" || k1.Difficulty != 31 || k1.Intent != "navigational" {
			t.Fatalf("k1 = %+v, want Labs diff=31 intent=navigational", k1)
		}
		if k1.SearchVolume != 0 || k1.CPC != nil || k1.Competition != nil || len(k1.MonthlySearches) != 0 {
			t.Fatalf("k1 violated strict no-fallback rule: %+v", k1)
		}

		// 3. Valid keyword omitted by Google Ads -> also strict no-fallback.
		k2 := resp.Result.Keywords[2]
		if k2.Keyword != "omitted by ads" || k2.Difficulty != 19 || k2.Intent != "informational" {
			t.Fatalf("k2 = %+v, want Labs diff=19 intent=informational", k2)
		}
		if k2.SearchVolume != 0 || k2.CPC != nil || k2.Competition != nil || len(k2.MonthlySearches) != 0 {
			t.Fatalf("k2 violated strict no-fallback rule: %+v", k2)
		}
	})

	t.Run("Branch C: Iceland google_ads_only 702 valid + 2 invalid, chunked 700+2, EstimateOnly sum $0.18", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var (
			mu          sync.Mutex
			batchSizes  []int
			seenLangs   []string
			seenLocCode []int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/keywords_data/google_ads/search_volume/live" {
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var tasks []struct {
				Keywords     []string `json:"keywords"`
				LocationCode int      `json:"location_code"`
				LocationName string   `json:"location_name"`
				LanguageCode string   `json:"language_code"`
			}
			if err := json.Unmarshal(body, &tasks); err != nil || len(tasks) != 1 {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			if tasks[0].LocationName != "" {
				http.Error(w, "unexpected location_name", http.StatusBadRequest)
				return
			}
			mu.Lock()
			batchSizes = append(batchSizes, len(tasks[0].Keywords))
			seenLangs = append(seenLangs, tasks[0].LanguageCode)
			seenLocCode = append(seenLocCode, tasks[0].LocationCode)
			mu.Unlock()

			// Build direct task.result[] entries (no items wrapper) for the first and last keyword in each batch.
			type row struct {
				Keyword          string  `json:"keyword"`
				SearchVolume     int64   `json:"search_volume"`
				CPC              float64 `json:"cpc"`
				CompetitionIndex int     `json:"competition_index"`
			}
			rows := make([]row, 0, len(tasks[0].Keywords))
			for idx, kw := range tasks[0].Keywords {
				rows = append(rows, row{
					Keyword:          kw,
					SearchVolume:     int64(100 + idx),
					CPC:              1.25,
					CompetitionIndex: 75,
				})
			}
			respObj := map[string]any{
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.09,
				"tasks_count":    1,
				"tasks_error":    0,
				"tasks": []map[string]any{{
					"id":             "task-branch-c",
					"status_code":    20000,
					"status_message": "Ok.",
					"cost":           0.09,
					"result_count":   len(rows),
					"result":         rows,
				}},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(respObj)
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		// Build 702 valid keywords + 2 invalid keywords (one punctuation, one Extended_Pictographic rune).
		keywords := make([]string, 0, 704)
		keywords = append(keywords, "invalid!kw")
		for i := 0; i < 702; i++ {
			keywords = append(keywords, fmt.Sprintf("Iceland SaaS Term %04d", i))
		}
		keywords = append(keywords, "rocket "+string(rune(0x1F680)))

		req := domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{
				Keywords:     keywords,
				LocationCode: 2352, // Iceland (google_ads_only)
				Language:     "en", // snaps to "is" via ResolveKeywordDataLanguage
			},
		}

		// 1. EstimateOnly must report the sum across both batches (2 * $0.09 = $0.18) with 0 HTTP calls and 0 ledger rows.
		_, err := enricher.Enrich(external.WithEstimateOnly(context.Background(), true), req)
		var estErr *external.EstimateOnlyError
		if !errors.As(err, &estErr) || !errors.Is(err, domain.ErrEstimateOnly) {
			t.Fatalf("EstimateOnly error = %v, want *EstimateOnlyError", err)
		}
		assertFloatEqual(t, "Estimate.EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.18)
		mu.Lock()
		if len(batchSizes) != 0 {
			t.Fatalf("expected 0 HTTP calls during EstimateOnly, got %d", len(batchSizes))
		}
		mu.Unlock()
		assertZeroLedgerRows(t, store)

		// 2. MaxCostUSD tighter than total multi-batch cost ($0.15 < $0.18) must fail upfront with 0 HTTP calls.
		_, err = enricher.Enrich(external.WithMaxCostUSD(context.Background(), 0.15), req)
		var budgetErr *external.BudgetExceededError
		if !errors.As(err, &budgetErr) || !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("MaxCostUSD error = %v, want *BudgetExceededError", err)
		}
		assertFloatEqual(t, "BudgetExceeded.EstimatedUSD", budgetErr.EstimatedUSD, 0.18)
		assertZeroLedgerRows(t, store)

		// 3. Normal execution chunks 702 valid keywords into 700 + 2 and returns all 704 in caller order.
		resp, err := enricher.Enrich(context.Background(), req)
		if err != nil {
			t.Fatalf("Branch C Enrich failed: %v", err)
		}
		mu.Lock()
		if len(batchSizes) != 2 || batchSizes[0] != 700 || batchSizes[1] != 2 {
			t.Fatalf("batchSizes = %v, want [700 2]", batchSizes)
		}
		for i, lang := range seenLangs {
			if lang != "is" {
				t.Fatalf("batch %d language_code = %q, want is", i, lang)
			}
		}
		for i, code := range seenLocCode {
			if code != 2352 {
				t.Fatalf("batch %d location_code = %d, want 2352", i, code)
			}
		}
		mu.Unlock()

		if len(resp.Result.Keywords) != 704 {
			t.Fatalf("len(Keywords) = %d, want 704", len(resp.Result.Keywords))
		}
		// Invalid keyword at index 0: empty metric row without failing batch.
		if first := resp.Result.Keywords[0]; first.Keyword != "invalid!kw" || first.SearchVolume != 0 || first.CPC != nil || first.Competition != nil {
			t.Fatalf("invalid keyword[0] = %+v, want empty metrics", first)
		}
		// Valid keyword at index 1 (batch 1, idx 0).
		validFirst := resp.Result.Keywords[1]
		if validFirst.Keyword != "Iceland SaaS Term 0000" || validFirst.SearchVolume != 100 || validFirst.Source != "google_ads" {
			t.Fatalf("validFirst = %+v", validFirst)
		}
		if validFirst.Competition == nil || *validFirst.Competition != 0.75 {
			t.Fatalf("validFirst.Competition = %v, want 0.75 (75/100)", validFirst.Competition)
		}
		// Valid keyword at index 702 (batch 2, idx 1).
		validLast := resp.Result.Keywords[702]
		if validLast.Keyword != "Iceland SaaS Term 0701" || validLast.SearchVolume != 101 || validLast.Source != "google_ads" {
			t.Fatalf("validLast = %+v", validLast)
		}
		// Invalid emoji keyword at index 703.
		if last := resp.Result.Keywords[703]; last.Keyword != "rocket "+string(rune(0x1F680)) || last.SearchVolume != 0 || last.CPC != nil || last.Competition != nil {
			t.Fatalf("invalid keyword[703] = %+v, want empty metrics", last)
		}
	})

	t.Run("Branch B: unsupported Google Ads language omits language_code from JSON", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var (
			taskMu       sync.Mutex
			capturedTask map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var tasks []map[string]any
			_ = json.Unmarshal(body, &tasks)
			if r.URL.Path == "/v3/keywords_data/google_ads/search_volume/live" && len(tasks) == 1 {
				taskMu.Lock()
				capturedTask = tasks[0]
				taskMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"status_code": 20000, "status_message": "Ok.", "cost": 0.09, "tasks_count": 1, "tasks_error": 0,
					"tasks": [{"id": "t-sq-ads", "status_code": 20000, "status_message": "Ok.", "cost": 0.09, "result": []}]
				}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 20000, "status_message": "Ok.", "cost": 0.01212, "tasks_count": 1, "tasks_error": 0,
				"tasks": [{"id": "t-sq-labs", "status_code": 20000, "status_message": "Ok.", "cost": 0.01212, "result": [{"items": []}]}]
			}`))
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		// Albania (2008, default language "sq", not in Google Ads 46-code allowlist) with city LocationName.
		_, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{
				Keywords:     []string{"b2b crm"},
				LocationCode: 2008,
				LocationName: "Tirana,Albania",
				Language:     "sq",
			},
		})
		if err != nil {
			t.Fatalf("Enrich failed: %v", err)
		}
		taskMu.Lock()
		gotTask := capturedTask
		taskMu.Unlock()
		if _, hasLang := gotTask["language_code"]; hasLang {
			t.Fatalf("expected unsupported Google Ads language 'sq' to be omitted from JSON, got %v", gotTask)
		}
	})

	t.Run("Branch B: city code resolves to Brazil country code, EstimateOnly omits clickstream 2x, and sibling error settles cleanly", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var (
			mu          sync.Mutex
			labsLocCode int
			labsLang    string
			adsFail503  atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var tasks []map[string]any
			_ = json.Unmarshal(body, &tasks)
			switch r.URL.Path {
			case "/v3/dataforseo_labs/google/keyword_overview/live":
				if len(tasks) == 1 {
					mu.Lock()
					labsLocCode = int(tasks[0]["location_code"].(float64))
					labsLang, _ = tasks[0]["language_code"].(string)
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"status_code": 20000, "status_message": "Ok.", "cost": 0.01212, "tasks_count": 1, "tasks_error": 0,
					"tasks": [{"id": "t-br-labs", "status_code": 20000, "status_message": "Ok.", "cost": 0.01212, "result": [{"items": []}]}]
				}`))
			case "/v3/keywords_data/google_ads/search_volume/live":
				if adsFail503.Load() {
					http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"status_code": 20000, "status_message": "Ok.", "cost": 0.09, "tasks_count": 1, "tasks_error": 0,
					"tasks": [{"id": "t-br-ads", "status_code": 20000, "status_message": "Ok.", "cost": 0.09, "result": []}]
				}`))
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		brReq := domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{
				Keywords:           []string{"b2b crm", "enterprise erp"},
				LocationCode:       1001634, // Curitiba city code -> resolves to Brazil 2076
				LocationName:       "Curitiba,State of Parana,Brazil",
				Language:           "en", // snaps to "pt" for Brazil
				IncludeClickstream: true, // MUST NOT double-charge Labs in EstimateOnly either
			},
		}

		// EstimateOnly must sum non-clickstream Labs (0.012 + 2*0.00012 = 0.01224) + Ads (0.09) = 0.10224.
		_, err := enricher.Enrich(external.WithEstimateOnly(context.Background(), true), brReq)
		var estErr *external.EstimateOnlyError
		if !errors.As(err, &estErr) {
			t.Fatalf("EstimateOnly error = %v, want *EstimateOnlyError", err)
		}
		assertFloatEqual(t, "Branch B Estimate.EstimatedUSD", estErr.Estimate.EstimatedUSD, 0.10224)
		assertZeroLedgerRows(t, store)

		// Live execution resolves city code 1001634 -> Brazil 2076 and language "pt".
		if _, err := enricher.Enrich(context.Background(), brReq); err != nil {
			t.Fatalf("Branch B Brazil Enrich failed: %v", err)
		}
		mu.Lock()
		if labsLocCode != 2076 || labsLang != "pt" {
			t.Fatalf("Labs got location_code=%d language_code=%q, want 2076/pt", labsLocCode, labsLang)
		}
		mu.Unlock()

		// Sibling failure propagates ErrExternalUnavailable cleanly after both goroutines settle.
		adsFail503.Store(true)
		if _, err := enricher.Enrich(context.Background(), brReq); !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("Branch B Ads 503 error = %v, want ErrExternalUnavailable", err)
		}
	})

	t.Run("Branch C: all invalid keywords returns empty metrics with zero HTTP calls and zero spend", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "unexpected call", http.StatusInternalServerError)
		}))
		defer srv.Close()

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		enricher := external.NewLocalSearchDataEnricher(dfs, guard)

		resp, err := enricher.Enrich(context.Background(), domain.SearchDataEnrichRequest{
			Payload: domain.SearchDataEnrichPayload{
				Keywords:     []string{"bad!kw", "rocket " + string(rune(0x1F680))},
				LocationCode: 2352,
			},
		})
		if err != nil {
			t.Fatalf("Enrich failed: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP calls when all keywords are invalid, got %d", hits.Load())
		}
		assertZeroLedgerRows(t, store)
		if len(resp.Result.Keywords) != 2 {
			t.Fatalf("len(Keywords) = %d, want 2", len(resp.Result.Keywords))
		}
		for i, kw := range resp.Result.Keywords {
			if kw.SearchVolume != 0 || kw.CPC != nil || kw.Competition != nil {
				t.Fatalf("keyword[%d] = %+v, want empty metrics", i, kw)
			}
		}
	})
}

func TestProviderRegistry_DataSERPEnrichment_HotSwapAndFallback(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC))

	newLocalStack := func(t *testing.T) (*external.LocalSearchDataEnricher, *atomic.Int32, domain.SpendLedgerStore) {
		t.Helper()
		store := newSQLiteTestSpendLedger(t)
		var dfsHits atomic.Int32
		dfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dfsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 20000,
				"status_message": "Ok.",
				"cost": 0.01212,
				"tasks_count": 1,
				"tasks_error": 0,
				"tasks": [{
					"id": "task-local",
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0.01212,
					"result_count": 1,
					"result": [{
						"items": [{
							"keyword": "b2b saas seo",
							"keyword_info": {"search_volume": 1200, "cpc": 4.0, "competition": 0.5},
							"keyword_properties": {"keyword_difficulty": 40},
							"search_intent_info": {"main_intent": "commercial"}
						}]
					}]
				}]
			}`))
		}))
		t.Cleanup(dfsSrv.Close)

		dfs, guard := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  dfsSrv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		return external.NewLocalSearchDataEnricher(dfs, guard), &dfsHits, store
	}

	req := domain.SearchDataEnrichRequest{
		ProjectContext: domain.ProjectContextMeta{Domain: "example.com", Locale: "en-US"},
		Payload: domain.SearchDataEnrichPayload{
			Keywords:     []string{"b2b saas seo"},
			LocationCode: 2840,
			Language:     "en",
		},
	}

	t.Run("ModeLocal invokes LocalSearchDataEnricher", func(t *testing.T) {
		localEnricher, dfsHits, _ := newLocalStack(t)
		cfg := config.DefaultConfig().APISwap
		cfg.Capabilities[domain.CapDataSERPEnrichment] = config.CapabilitySlotConfig{Mode: config.ModeLocal}

		reg, err := provider.NewRegistry(cfg, provider.LocalImplementations{
			SearchDataEnricher: localEnricher,
		})
		if err != nil {
			t.Fatalf("NewRegistry failed: %v", err)
		}
		if got := reg.StatusSnapshot()[domain.CapDataSERPEnrichment]; got != config.ModeLocal {
			t.Fatalf("slot status = %q, want %q", got, config.ModeLocal)
		}

		resp, err := reg.SearchDataEnricher().Enrich(context.Background(), req)
		if err != nil {
			t.Fatalf("Enrich failed: %v", err)
		}
		if dfsHits.Load() != 1 {
			t.Fatalf("expected 1 DataForSEO call, got %d", dfsHits.Load())
		}
		if resp.Status != domain.StatusOK || resp.Meta.Degraded || resp.Meta.ProviderVersion != "local-dataforseo-v1" {
			t.Fatalf("unexpected resp meta/status: %+v", resp)
		}
		if len(resp.Result.Keywords) != 1 || resp.Result.Keywords[0].SearchVolume != 1200 {
			t.Fatalf("unexpected keywords: %+v", resp.Result.Keywords)
		}
	})

	t.Run("ModeRemoteAPI with FailClosed routes exclusively to remote and fails on 503 with 0 DataForSEO calls", func(t *testing.T) {
		localEnricher, dfsHits, store := newLocalStack(t)

		var (
			remoteStatus atomic.Int32
			remoteHits   atomic.Int32
			remoteMu     sync.Mutex
			remotePath   string
		)
		remoteStatus.Store(http.StatusOK)
		remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			remoteHits.Add(1)
			remoteMu.Lock()
			remotePath = r.URL.Path
			remoteMu.Unlock()
			status := int(remoteStatus.Load())
			if status != http.StatusOK {
				http.Error(w, "service unavailable", status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"request_id": "req-remote-1",
				"status": "ok",
				"schema_version": "v1",
				"result": {
					"keywords": [{
						"keyword": "b2b saas seo",
						"search_volume": 9999,
						"difficulty": 77,
						"cpc": 5.5,
						"competition": 0.8,
						"intent": "commercial",
						"source": "remote_api",
						"monthly_searches": [{"year": 2026, "month": 10, "search_volume": 9999}]
					}]
				},
				"meta": {"provider_version": "remote-v1", "latency_ms": 12}
			}`))
		}))
		defer remoteSrv.Close()

		cfg := config.DefaultConfig().APISwap
		cfg.BaseURL = remoteSrv.URL
		cfg.APIKey = "canary-remote-swap-key"
		cfg.FallbackPolicy = config.FallbackPolicyFailClosed
		cfg.Capabilities[domain.CapDataSERPEnrichment] = config.CapabilitySlotConfig{Mode: config.ModeRemoteAPI}

		reg, err := provider.NewRegistry(
			cfg,
			provider.LocalImplementations{SearchDataEnricher: localEnricher},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback(netguard.WithTimeout(5*time.Second))),
		)
		if err != nil {
			t.Fatalf("NewRegistry failed: %v", err)
		}

		// Remote 200 succeeds with 0 DataForSEO calls.
		resp, err := reg.SearchDataEnricher().Enrich(context.Background(), req)
		if err != nil {
			t.Fatalf("remote Enrich failed: %v", err)
		}
		remoteMu.Lock()
		gotRemotePath := remotePath
		remoteMu.Unlock()
		if gotRemotePath != "/v1/capabilities/data.serp_enrichment" {
			t.Fatalf("remote path = %q, want /v1/capabilities/data.serp_enrichment", gotRemotePath)
		}
		if dfsHits.Load() != 0 {
			t.Fatalf("expected 0 DataForSEO calls in ModeRemoteAPI, got %d", dfsHits.Load())
		}
		assertZeroLedgerRows(t, store)
		if resp.Meta.Degraded || resp.Meta.ProviderVersion != "remote-v1" {
			t.Fatalf("unexpected remote meta: %+v", resp.Meta)
		}
		if len(resp.Result.Keywords) != 1 || resp.Result.Keywords[0].Source != "remote_api" || resp.Result.Keywords[0].SearchVolume != 9999 {
			t.Fatalf("unexpected remote keywords: %+v", resp.Result.Keywords)
		}
		if resp.Result.Keywords[0].CPC == nil || *resp.Result.Keywords[0].CPC != 5.5 {
			t.Fatalf("remote CPC did not round-trip: %+v", resp.Result.Keywords[0])
		}

		// Remote 503 fails closed with 0 DataForSEO calls.
		remoteStatus.Store(http.StatusServiceUnavailable)
		if _, err := reg.SearchDataEnricher().Enrich(context.Background(), req); !errors.Is(err, domain.ErrRemoteUnavailable) {
			t.Fatalf("remote 503 error = %v, want ErrRemoteUnavailable", err)
		}
		if dfsHits.Load() != 0 {
			t.Fatalf("expected 0 DataForSEO calls on fail_closed 503, got %d", dfsHits.Load())
		}
		if remoteHits.Load() != 2 {
			t.Fatalf("expected 2 remote hits, got %d", remoteHits.Load())
		}
		assertZeroLedgerRows(t, store)
	})

	t.Run("ModeRemoteAPI with FallbackLocal degrades to LocalSearchDataEnricher with Meta.Degraded true on 503", func(t *testing.T) {
		localEnricher, dfsHits, _ := newLocalStack(t)

		remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream down", http.StatusServiceUnavailable)
		}))
		defer remoteSrv.Close()

		cfg := config.DefaultConfig().APISwap
		cfg.BaseURL = remoteSrv.URL
		cfg.APIKey = "canary-remote-swap-key"
		cfg.FallbackPolicy = config.FallbackPolicyFallbackLocal
		cfg.Capabilities[domain.CapDataSERPEnrichment] = config.CapabilitySlotConfig{Mode: config.ModeRemoteAPI}

		reg, err := provider.NewRegistry(
			cfg,
			provider.LocalImplementations{SearchDataEnricher: localEnricher},
			provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback(netguard.WithTimeout(5*time.Second))),
		)
		if err != nil {
			t.Fatalf("NewRegistry failed: %v", err)
		}

		resp, err := reg.SearchDataEnricher().Enrich(context.Background(), req)
		if err != nil {
			t.Fatalf("fallback_local Enrich failed: %v", err)
		}
		if dfsHits.Load() != 1 {
			t.Fatalf("expected 1 DataForSEO fallback call, got %d", dfsHits.Load())
		}
		if resp.Status != domain.StatusOK || !resp.Meta.Degraded || resp.Meta.ProviderVersion != "local-dataforseo-v1" {
			t.Fatalf("expected degraded local response, got %+v", resp)
		}
		if len(resp.Result.Keywords) != 1 || resp.Result.Keywords[0].SearchVolume != 1200 || resp.Result.Keywords[0].Source != "labs" {
			t.Fatalf("unexpected fallback keywords: %+v", resp.Result.Keywords)
		}
	})
}
