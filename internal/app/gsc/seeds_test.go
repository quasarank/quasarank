package gsc_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"testing"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/domain"
)

func seedRow(query, page string, position float64, impressions, clicks int64) gsc.Row {
	p := position
	return gsc.Row{Keys: []string{query, page}, Clicks: clicks, Impressions: impressions, CTR: 0.01, Position: &p}
}

func TestSelectSeeds_BandsDedupAndWordCap(t *testing.T) {
	rows := []gsc.Row{
		// close_to_top_three candidates (rank 4..6).
		seedRow("crm onboarding", "https://www.example.com/onboarding", 4.4, 500, 20),
		seedRow("crm onboarding", "https://www.example.com/blog/onboarding", 8.0, 900, 5),
		seedRow("Saas  CRM", "https://www.example.com/", 5.0, 900, 40),
		seedRow("crm setup", "https://www.example.com/setup", 6.4, 300, 9),
		seedRow("crm import", "https://www.example.com/import", 5.5, 100, 1),
		// Rounding: 6.5 is rank 7 and 20.5 is rank 21, both out of band.
		seedRow("crm pricing", "https://www.example.com/pricing", 6.5, 10000, 99),
		seedRow("crm audit", "https://www.example.com/audit", 20.5, 10000, 99),
		// More than MaxSeedWords words.
		seedRow("best b2b crm tool", "https://www.example.com/best", 5.0, 10000, 99),
		// close_to_page_one candidates (rank 11..20).
		seedRow("crm api", "https://www.example.com/api", 10.6, 800, 7),
		seedRow("crm sso", "https://www.example.com/sso", 20.4, 700, 6),
		seedRow("crm webhooks", "https://www.example.com/webhooks", 15.0, 600, 5),
		seedRow("crm export", "https://www.example.com/export", 12.0, 50, 0),
		// Normalizes to "saas crm", already claimed by close_to_top_three.
		seedRow("saas crm", "https://www.example.com/saas", 14.0, 2000, 3),
		// No position: ignored.
		{Keys: []string{"crm trial", "https://www.example.com/trial"}, Impressions: 5000},
	}

	got := gsc.SelectSeeds(rows)
	want := []gsc.Seed{
		{Keyword: "saas crm", Reason: keywords.SuggestionCloseToTopThree, Page: "https://www.example.com/", Position: 5.0, Impressions: 900, Clicks: 40},
		{Keyword: "crm onboarding", Reason: keywords.SuggestionCloseToTopThree, Page: "https://www.example.com/onboarding", Position: 4.4, Impressions: 500, Clicks: 20},
		{Keyword: "crm setup", Reason: keywords.SuggestionCloseToTopThree, Page: "https://www.example.com/setup", Position: 6.4, Impressions: 300, Clicks: 9},
		{Keyword: "crm api", Reason: keywords.SuggestionCloseToPageOne, Page: "https://www.example.com/api", Position: 10.6, Impressions: 800, Clicks: 7},
		{Keyword: "crm sso", Reason: keywords.SuggestionCloseToPageOne, Page: "https://www.example.com/sso", Position: 20.4, Impressions: 700, Clicks: 6},
		{Keyword: "crm webhooks", Reason: keywords.SuggestionCloseToPageOne, Page: "https://www.example.com/webhooks", Position: 15.0, Impressions: 600, Clicks: 5},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SelectSeeds =\n%+v\nwant\n%+v", got, want)
	}

	if out := gsc.SelectSeeds(nil); out == nil || len(out) != 0 {
		t.Fatalf("SelectSeeds(nil) = %#v, want an empty non-nil slice", out)
	}
}

// seedsResponse is a ["query","page"] Search Analytics body for rows.
func seedsResponse(t *testing.T, rows []gsc.Row) string {
	t.Helper()
	type wireRow struct {
		Keys        []string `json:"keys"`
		Clicks      int64    `json:"clicks"`
		Impressions int64    `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    *float64 `json:"position,omitempty"`
	}
	out := make([]wireRow, len(rows))
	for i, r := range rows {
		out[i] = wireRow{Keys: r.Keys, Clicks: r.Clicks, Impressions: r.Impressions, CTR: r.CTR, Position: r.Position}
	}
	raw, err := json.Marshal(map[string]any{"rows": out})
	if err != nil {
		t.Fatalf("encode rows: %v", err)
	}
	return string(raw)
}

var extractRows = []gsc.Row{
	seedRow("crm onboarding", "https://www.example.com/onboarding", 4.4, 500, 20),
	seedRow("crm api", "https://www.example.com/api", 10.6, 800, 7),
	seedRow("crm pricing", "https://www.example.com/pricing", 2.0, 9000, 300),
}

func TestExtractSeeds_QueryParamsAndCache(t *testing.T) {
	f := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, seedsResponse(t, extractRows) })
	h := newHarness(t, f.srv.URL, nil)
	conn := h.connectBound(t, domainSite)

	res, err := h.svc.ExtractSeeds(h.ctx, h.projectID, false)
	if err != nil {
		t.Fatalf("ExtractSeeds: %v", err)
	}
	calls := f.calls()
	if len(calls) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(calls))
	}
	body := calls[0]
	if !reflect.DeepEqual(body.Dimensions, []string{"query", "page"}) || body.Type != "web" || body.RowLimit != 1000 ||
		body.StartRow != 0 || body.StartDate != "2026-11-02" || body.EndDate != "2026-11-29" || len(body.DimensionFilterGroups) != 0 {
		t.Fatalf("request body = %+v", body)
	}
	if p := f.lastPath(); p != "/webmasters/v3/sites/sc-domain:example.com/searchAnalytics/query" {
		t.Fatalf("path = %q", p)
	}

	wantRange := gsc.DateRangeInfo{Preset: gsc.PresetLast28Days, StartDate: "2026-11-02", EndDate: "2026-11-29"}
	if res.SiteURL != domainSite || !reflect.DeepEqual(res.DateRange, wantRange) {
		t.Fatalf("result header = %s %+v", res.SiteURL, res.DateRange)
	}
	if want := gsc.SelectSeeds(extractRows); !reflect.DeepEqual(res.Seeds, want) || len(want) != 2 {
		t.Fatalf("seeds = %+v, want %+v", res.Seeds, want)
	}

	key := fmt.Sprintf("v1:project:%s:conn:%s:v:%d:site:%s:end:%s",
		h.projectID, conn.ID, conn.UpdatedAt.UTC().UnixNano(), domainSite, "2026-11-29")
	if _, err := os.Stat(h.cache.PathFor(gsc.NamespaceSeeds, key)); err != nil {
		t.Fatalf("gsc_seeds entry %q missing: %v", key, err)
	}

	again, err := h.svc.ExtractSeeds(h.ctx, h.projectID, false)
	if err != nil || !reflect.DeepEqual(again, res) {
		t.Fatalf("cached ExtractSeeds = %+v, %v", again, err)
	}
	if n := len(f.calls()); n != 1 {
		t.Fatalf("upstream calls after repeat = %d, want 1", n)
	}

	if _, err := h.svc.ExtractSeeds(h.ctx, h.projectID, true); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if n := len(f.calls()); n != 2 {
		t.Fatalf("upstream calls after refresh = %d, want 2 (refresh bypasses both caches)", n)
	}

	// An empty property gives an empty, non-nil seed list.
	empty := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, `{}` })
	he := newHarness(t, empty.srv.URL, nil)
	he.connectBound(t, domainSite)
	res, err = he.svc.ExtractSeeds(he.ctx, he.projectID, false)
	if err != nil || res.Seeds == nil || len(res.Seeds) != 0 {
		t.Fatalf("empty property = %#v, %v", res.Seeds, err)
	}
}

func TestSeedSourceAdapter_MapsAndDegradesCleanly(t *testing.T) {
	var _ keywords.GSCSeedSource = gsc.NewSeedSourceAdapter(nil)

	t.Run("a bound site maps seeds and reports connected", func(t *testing.T) {
		f := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, seedsResponse(t, extractRows) })
		h := newHarness(t, f.srv.URL, nil)
		h.connectBound(t, domainSite)
		seeds, connected, err := gsc.NewSeedSourceAdapter(h.svc).ListStrikingDistanceSeeds(h.ctx, h.projectID)
		if err != nil || !connected {
			t.Fatalf("ListStrikingDistanceSeeds = %v, %v", connected, err)
		}
		want := []keywords.SuggestedKeyword{
			{Keyword: "crm onboarding", Reason: keywords.SuggestionCloseToTopThree},
			{Keyword: "crm api", Reason: keywords.SuggestionCloseToPageOne},
		}
		if !reflect.DeepEqual(seeds, want) {
			t.Fatalf("seeds = %+v, want %+v", seeds, want)
		}
	})

	t.Run("a bound site without striking-distance rows is connected with no seeds", func(t *testing.T) {
		f := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusOK, `{"rows":[]}` })
		h := newHarness(t, f.srv.URL, nil)
		h.connectBound(t, domainSite)
		seeds, connected, err := gsc.NewSeedSourceAdapter(h.svc).ListStrikingDistanceSeeds(h.ctx, h.projectID)
		if err != nil || !connected || len(seeds) != 0 {
			t.Fatalf("ListStrikingDistanceSeeds = %v, %v, %v", seeds, connected, err)
		}
	})

	degrade := []struct {
		name   string
		status int
		body   string
		setup  func(t *testing.T, h *harness)
		check  func(t *testing.T, h *harness)
		calls  int
	}{
		{name: "unconnected", setup: func(*testing.T, *harness) {}},
		{name: "no site", setup: func(t *testing.T, h *harness) { h.connect(t, h.projectID, accountA) }},
		{
			name: "reconnect", status: http.StatusUnauthorized, body: bodyUnauthorized, calls: 1,
			setup: func(t *testing.T, h *harness) { h.connectBound(t, domainSite) },
			check: func(t *testing.T, h *harness) {
				requireAuthStatus(t, h.conn(t), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInvalidAccessToken))
			},
		},
		{
			name: "api disabled", status: http.StatusForbidden, body: bodyServiceDisabled, calls: 1,
			setup: func(t *testing.T, h *harness) { h.connectBound(t, domainSite) },
		},
		{
			name: "site inaccessible", status: http.StatusForbidden, body: bodyPermissionDenied, calls: 1,
			setup: func(t *testing.T, h *harness) { h.connectBound(t, domainSite) },
		},
	}
	for _, tc := range degrade {
		t.Run(tc.name+" degrades to not connected", func(t *testing.T) {
			f := newFakeGSCWith(t, 0, func(saBody) (int, string) { return tc.status, tc.body })
			h := newHarness(t, f.srv.URL, nil)
			tc.setup(t, h)
			seeds, connected, err := gsc.NewSeedSourceAdapter(h.svc).ListStrikingDistanceSeeds(h.ctx, h.projectID)
			if seeds != nil || connected || err != nil {
				t.Fatalf("ListStrikingDistanceSeeds = %v, %v, %v, want nil, false, nil", seeds, connected, err)
			}
			if n := len(f.calls()); n != tc.calls {
				t.Fatalf("upstream calls = %d, want %d", n, tc.calls)
			}
			if tc.check != nil {
				tc.check(t, h)
			}
		})
	}

	t.Run("a transient error is returned", func(t *testing.T) {
		f := newFakeGSCWith(t, 0, func(saBody) (int, string) { return http.StatusServiceUnavailable, bodyUnavailable })
		h := newHarness(t, f.srv.URL, nil)
		h.connectBound(t, domainSite)
		seeds, connected, err := gsc.NewSeedSourceAdapter(h.svc).ListStrikingDistanceSeeds(h.ctx, h.projectID)
		if seeds != nil || connected || !errors.Is(err, domain.ErrTransientUpstream) {
			t.Fatalf("ListStrikingDistanceSeeds = %v, %v, %v, want nil, false, ErrTransientUpstream", seeds, connected, err)
		}
	})
}
