package gsc_test

import (
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// gscGoldenOutcome is what the GSC client must produce for one cassette.
type gscGoldenOutcome struct {
	// op is sites, query or inspect.
	op          string
	req         gsc.PerformanceRequest
	wantErr     error
	wantReason  string
	wantRetry   int
	wantRows    int
	wantNilPos  bool
	wantFirst   string
	wantSites   int
	wantVerdict string
	// wantInline is the lowercased code of an inspection error isolated inline
	// on the URL instead of failing the batch.
	wantInline string
}

// gscGoldenWant pins every google_search_console cassette to its expected outcome.
var gscGoldenWant = map[string]gscGoldenOutcome{
	"sites-list-200":                          {op: "sites", wantSites: 3},
	"search-analytics-query-200":              {op: "query", wantRows: 3, wantFirst: "b2b saas seo"},
	"search-analytics-discover-200":           {op: "query", req: gsc.PerformanceRequest{Type: "discover", Dimensions: []string{"page"}}, wantRows: 2, wantNilPos: true, wantFirst: "https://www.example.com/blog/saas-seo-guide"},
	"search-analytics-quota-429":              {op: "query", wantErr: domain.ErrQuotaExhausted, wantRetry: 120},
	"search-analytics-service-disabled-403":   {op: "query", wantErr: domain.ErrAPIDisabled, wantReason: google.ReasonServiceDisabled},
	"search-analytics-scope-insufficient-403": {op: "query", wantErr: domain.ErrRequiresReconnect, wantReason: google.ReasonInsufficientScope},
	"search-analytics-forbidden-403":          {op: "query", wantErr: domain.ErrSiteInaccessible},
	"search-analytics-unauthorized-401":       {op: "query", wantErr: domain.ErrRequiresReconnect, wantReason: google.ReasonInvalidAccessToken},
	"search-analytics-malformed-200":          {op: "query", wantErr: domain.ErrMalformedResponse},
	"url-inspection-200":                      {op: "inspect", wantVerdict: "PASS"},
	"url-inspection-forbidden-403":            {op: "inspect", wantInline: "site_inaccessible"},
}

func TestGSCGolden_EveryCassettePinned(t *testing.T) {
	names := dummyvendor.Names(t, gscVendor)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
		if _, ok := gscGoldenWant[name]; !ok {
			t.Errorf("cassette %s/%s has no expected outcome in gscGoldenWant", gscVendor, name)
		}
	}
	var missing []string
	for name := range gscGoldenWant {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		t.Errorf("gscGoldenWant row %q has no cassette %s/%s.json", name, gscVendor, name)
	}
	if len(names) != 11 {
		t.Errorf("cassettes = %d, want 11", len(names))
	}

	for _, name := range names {
		want, ok := gscGoldenWant[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := dummyvendor.Load(t, gscVendor, name)
			if !strings.Contains(c.Provenance, "synthetic, trimmed") {
				t.Fatalf("provenance = %q", c.Provenance)
			}
			srv := dummyvendor.New(t)
			srv.Enqueue(c)
			h := newHarness(t, srv.URL(), nil)

			var err error
			switch want.op {
			case "sites":
				h.connect(t, h.projectID, accountA)
				var res gsc.SitesResult
				res, err = h.svc.ListSites(h.ctx, h.projectID, true)
				if err == nil && len(res.Sites) != want.wantSites {
					t.Fatalf("sites = %d, want %d", len(res.Sites), want.wantSites)
				}
			case "query":
				h.connectBound(t, domainSite)
				var res gsc.PerformanceResult
				res, err = h.svc.QueryPerformance(h.ctx, h.projectID, want.req)
				if err == nil {
					if len(res.Rows) != want.wantRows {
						t.Fatalf("rows = %d, want %d", len(res.Rows), want.wantRows)
					}
					first := res.Rows[0].Dimensions[res.Dimensions[0]]
					if first != want.wantFirst {
						t.Fatalf("first key = %q, want %q", first, want.wantFirst)
					}
					for _, row := range res.Rows {
						if (row.Position == nil) != want.wantNilPos {
							t.Fatalf("row %v position nil = %v, want %v", row.Dimensions, row.Position == nil, want.wantNilPos)
						}
					}
				}
			case "inspect":
				h.connectBound(t, domainSite)
				var res gsc.InspectResult
				res, err = h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{goldenInspectURL}})
				if err == nil {
					checkInspectGolden(t, res, want)
				}
			default:
				t.Fatalf("unknown op %q", want.op)
			}

			if want.wantErr != nil {
				apiErr := requireAPIError(t, err, want.wantErr)
				if apiErr.Reason != want.wantReason {
					t.Fatalf("Reason = %q, want %q", apiErr.Reason, want.wantReason)
				}
				if apiErr.RetryAfterSeconds != want.wantRetry {
					t.Fatalf("RetryAfterSeconds = %d, want %d", apiErr.RetryAfterSeconds, want.wantRetry)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			calls := srv.Calls()
			if len(calls) != 1 || calls[0].Served != name {
				t.Fatalf("calls = %+v, want exactly one serving %s", calls, name)
			}
		})
	}
}

// goldenInspectURL is the URL every inspection cassette answers for.
const goldenInspectURL = "https://www.example.com/pricing"

// checkInspectGolden checks the single item of an inspection batch: a result
// with the wanted verdict, or the wanted inline error with the upstream status.
func checkInspectGolden(t *testing.T, res gsc.InspectResult, want gscGoldenOutcome) {
	t.Helper()
	if res.SiteURL != domainSite || len(res.Results) != 1 || res.Results[0].URL != goldenInspectURL {
		t.Fatalf("inspection = %+v", res)
	}
	item := res.Results[0]
	if want.wantInline != "" {
		if item.Result != nil || item.Error == nil || item.Error.Code != want.wantInline || item.Error.HTTPStatus != http.StatusForbidden {
			t.Fatalf("item = %+v, want inline %s 403", item, want.wantInline)
		}
		return
	}
	if item.Error != nil || item.Result == nil || item.Result.Verdict != want.wantVerdict {
		t.Fatalf("item = %+v, want verdict %s", item, want.wantVerdict)
	}
}
