package ga4_test

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// ga4GoldenWant pins every ga4 cassette to the W10 sentinel the client must
// return for it; nil means success (A20-3).
var ga4GoldenWant = map[string]error{
	"account-summaries-200":           nil,
	"property-get-200":                nil,
	"run-report-landing-pages-200":    nil,
	"run-report-restricted-200":       nil,
	"run-report-headerless-empty-200": nil,
	"data-streams-200":                nil,
	"enhanced-measurement-200":        nil,
	"key-events-200":                  nil,
	"custom-dimensions-200":           nil,
	"custom-metrics-200":              nil,
	"service-disabled-403":            domain.ErrAPIDisabled,
	"permission-denied-403":           domain.ErrPropertyInaccessible,
	"unauthenticated-401":             domain.ErrRequiresReconnect,
	"quota-429":                       domain.ErrQuotaExhausted,
	"invalid-argument-400":            domain.ErrReportIncompatible,
	"backend-error-503":               domain.ErrTransientUpstream,
}

// callCassette sends the request a cassette expects, choosing the GA4 API and
// base URL from its method and path, and returns the API it targeted.
func (h *clientHarness) callCassette(t *testing.T, c dummyvendor.Cassette, out any) (ga4.API, error) {
	t.Helper()
	ep := h.client.Endpoints()
	switch {
	case c.Request.Method == http.MethodPost && strings.HasPrefix(c.Request.Path, "/v1beta/"):
		return ga4.APIData, h.client.PostJSON(h.ctx, h.conn, ga4.APIData, ep.Data, strings.TrimPrefix(c.Request.Path, "/v1beta/"), runReportBody(), out)
	case c.Request.Method == http.MethodGet && strings.HasPrefix(c.Request.Path, "/v1beta/"):
		return ga4.APIAdmin, h.client.GetJSON(h.ctx, h.conn, ga4.APIAdmin, ep.AdminV1Beta, strings.TrimPrefix(c.Request.Path, "/v1beta/"), cassetteQuery(c), out)
	case c.Request.Method == http.MethodGet && strings.HasPrefix(c.Request.Path, "/v1alpha/"):
		return ga4.APIAdmin, h.client.GetJSON(h.ctx, h.conn, ga4.APIAdmin, ep.AdminV1Alpha, strings.TrimPrefix(c.Request.Path, "/v1alpha/"), cassetteQuery(c), out)
	default:
		t.Fatalf("cassette %s: unsupported route %s %s", c.Name, c.Request.Method, c.Request.Path)
		return "", nil
	}
}

// cassetteQuery returns the Admin list query when the cassette requires pageSize.
func cassetteQuery(c dummyvendor.Cassette) url.Values {
	if slices.Contains(c.Request.Query, "pageSize") {
		return adminListQuery()
	}
	return nil
}

func TestGA4Client_GoldenParity(t *testing.T) {
	names := dummyvendor.Names(t, ga4Vendor)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
		if _, ok := ga4GoldenWant[name]; !ok {
			t.Errorf("cassette %s/%s has no expected outcome in ga4GoldenWant", ga4Vendor, name)
		}
	}
	var missing []string
	for name := range ga4GoldenWant {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		t.Errorf("ga4GoldenWant row %q has no cassette %s/%s.json", name, ga4Vendor, name)
	}
	if len(names) != 16 {
		t.Errorf("cassettes = %d, want 16", len(names))
	}

	for _, name := range names {
		want, ok := ga4GoldenWant[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := dummyvendor.Load(t, ga4Vendor, name)
			if !strings.Contains(c.Provenance, "synthetic, trimmed") {
				t.Fatalf("provenance = %q", c.Provenance)
			}
			h := newClientHarness(t, 5*time.Second)
			h.srv.Enqueue(c)

			var out map[string]any
			api, err := h.callCassette(t, c, &out)
			recorded := h.requireOneOutcome(t)
			if want == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if len(out) == 0 {
					t.Fatal("decoded body is empty")
				}
				if recorded != nil {
					t.Fatalf("recorded outcome = %v, want nil", recorded)
				}
			} else {
				apiErr := requireAPIError(t, err, want)
				if apiErr.API != string(api) {
					t.Fatalf("API = %q, want %q", apiErr.API, api)
				}
				if !errors.Is(recorded, want) {
					t.Fatalf("recorded outcome = %v, want %v", recorded, want)
				}
				if want == domain.ErrQuotaExhausted && apiErr.RetryAfterSeconds != 120 {
					t.Fatalf("RetryAfterSeconds = %d, want 120", apiErr.RetryAfterSeconds)
				}
			}

			calls := h.srv.Calls()
			if len(calls) != 1 || calls[0].Served != name {
				t.Fatalf("calls = %+v, want exactly one serving %s", calls, name)
			}
			if got := calls[0].Header.Get("Authorization"); got != "Bearer "+testAccessToken {
				t.Fatalf("Authorization = %q, want the minted bearer", got)
			}
		})
	}
}
