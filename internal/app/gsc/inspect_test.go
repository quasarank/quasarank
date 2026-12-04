package gsc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/domain"
)

// inspectBody mirrors the URL Inspection wire request.
type inspectBody struct {
	SiteURL       string `json:"siteUrl"`
	InspectionURL string `json:"inspectionUrl"`
	LanguageCode  string `json:"languageCode"`
}

// inspectPassBody is a full 200 URL Inspection response for url.
func inspectPassBody(url string) string {
	return fmt.Sprintf(`{"inspectionResult":{"inspectionResultLink":"https://search.example.com/inspect?id=%[1]s",`+
		`"indexStatusResult":{"verdict":"PASS","coverageState":"Submitted and indexed","robotsTxtState":"ALLOWED",`+
		`"indexingState":"INDEXING_ALLOWED","lastCrawlTime":"2026-11-28T08:15:42Z","pageFetchState":"SUCCESSFUL",`+
		`"googleCanonical":"%[1]s","userCanonical":"%[1]s/","sitemap":["https://www.example.com/sitemap.xml"],`+
		`"referringUrls":["https://www.example.com/","https://www.example.com/blog"],"crawledAs":"MOBILE"},`+
		`"mobileUsabilityResult":{"verdict":"PARTIAL"},"richResultsResult":{"verdict":"FAIL"}}}`, url)
}

// fakeInspect is an inline URL Inspection server. respond picks each URL's
// answer; gate, when positive, holds every request until that many are in
// flight at once, which proves the fan-out without sleeping.
type fakeInspect struct {
	t       *testing.T
	srv     *httptest.Server
	respond func(body inspectBody) (int, string)

	gate     int32
	inflight atomic.Int32
	peak     atomic.Int32
	open     chan struct{}
	openOnce sync.Once

	mu     sync.Mutex
	bodies []inspectBody
	paths  []string
	auth   []string
}

func newFakeInspect(t *testing.T, gate int, respond func(body inspectBody) (int, string)) *fakeInspect {
	t.Helper()
	f := &fakeInspect{t: t, respond: respond, gate: int32(gate), open: make(chan struct{})}
	if gate <= 0 {
		f.openOnce.Do(func() { close(f.open) })
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeInspect) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body inspectBody
	if err := json.Unmarshal(raw, &body); err != nil {
		f.t.Errorf("decode inspection body %q: %v", raw, err)
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.paths = append(f.paths, r.Method+" "+r.URL.EscapedPath())
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()

	n := f.inflight.Add(1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if n >= f.gate {
		f.openOnce.Do(func() { close(f.open) })
	}
	// Safety net only: a serial client never reaches the gate, and this turns a
	// hang into a failure.
	safety := time.NewTimer(10 * time.Second)
	defer safety.Stop()
	select {
	case <-f.open:
	case <-r.Context().Done():
	case <-safety.C:
		f.t.Errorf("gate of %d concurrent requests never opened (in flight %d)", f.gate, n)
	}
	f.inflight.Add(-1)

	status, text := f.respond(body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func (f *fakeInspect) calls() []inspectBody {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]inspectBody(nil), f.bodies...)
}

// countingAccess counts access-token mints.
type countingAccess struct {
	gsc.GoogleAccess
	mints atomic.Int32
}

func (c *countingAccess) GetAccessToken(ctx context.Context, provider string, projectID uuid.UUID) (string, error) {
	c.mints.Add(1)
	return c.GoogleAccess.GetAccessToken(ctx, provider, projectID)
}

// newInspectHarness wires a harness to f with a token-mint counter.
func newInspectHarness(t *testing.T, f *fakeInspect, mutate func(*gsc.ServiceOptions)) (*harness, *countingAccess) {
	t.Helper()
	counter := &countingAccess{}
	h := newHarness(t, f.srv.URL, func(o *gsc.ServiceOptions) {
		counter.GoogleAccess = o.Google
		o.Google = counter
		if mutate != nil {
			mutate(o)
		}
	})
	return h, counter
}

func inspectURLs(n int) []string {
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://www.example.com/page-%d", i)
	}
	return urls
}

const (
	bodyPermissionDenied  = `{"error":{"code":403,"message":"You do not own this site, or the inspected URL is not part of this property.","status":"PERMISSION_DENIED"}}`
	bodyScopeInsufficient = `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED",` +
		`"details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
	bodyServiceDisabled = `{"error":{"code":403,"message":"Google Search Console API has not been used in project 123 before or it is disabled.",` +
		`"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`
	bodyUnauthorized = `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`
	bodyInvalidArg   = `{"error":{"code":400,"message":"Invalid inspection URL.","status":"INVALID_ARGUMENT"}}`
	bodyNotFound     = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	bodyQuota        = `{"error":{"code":429,"message":"Quota exceeded.","status":"RESOURCE_EXHAUSTED"}}`
	bodyUnavailable  = `{"error":{"code":503,"message":"The service is currently unavailable.","status":"UNAVAILABLE"}}`
)

func TestInspectURLs_BoundsConcurrencyAndPerURLIsolation(t *testing.T) {
	t.Run("0 or 11 URLs are a validation error without upstream calls", func(t *testing.T) {
		f := newFakeInspect(t, 0, func(b inspectBody) (int, string) { return http.StatusOK, inspectPassBody(b.InspectionURL) })
		h, counter := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		for _, n := range []int{0, 11} {
			_, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(n)})
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("%d URLs: error = %v, want ErrValidation", n, err)
			}
		}
		if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{"https://www.example.com/", "  "}}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("blank URL: error = %v, want ErrValidation", err)
		}
		if n := len(f.calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
		if n := counter.mints.Load(); n != 0 {
			t.Fatalf("token mints = %d, want 0", n)
		}
	})

	t.Run("7 URLs run at most 5 at a time on one token", func(t *testing.T) {
		f := newFakeInspect(t, gsc.InspectConcurrency, func(b inspectBody) (int, string) {
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		})
		h, counter := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		urls := inspectURLs(7)
		res, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: urls})
		if err != nil {
			t.Fatalf("InspectURLs: %v", err)
		}
		if peak := f.peak.Load(); peak != int32(gsc.InspectConcurrency) {
			t.Fatalf("peak concurrency = %d, want %d", peak, gsc.InspectConcurrency)
		}
		if n := counter.mints.Load(); n != 1 {
			t.Fatalf("token mints = %d, want 1", n)
		}
		if res.SiteURL != domainSite || len(res.Results) != 7 {
			t.Fatalf("result = %s with %d items", res.SiteURL, len(res.Results))
		}
		for i, item := range res.Results {
			if item.URL != urls[i] || item.Result == nil || item.Error != nil {
				t.Fatalf("item %d = %+v, want a result for %s", i, item, urls[i])
			}
		}
		for _, b := range f.calls() {
			if b.SiteURL != domainSite {
				t.Fatalf("siteUrl = %q, want %q verbatim", b.SiteURL, domainSite)
			}
		}
		f.mu.Lock()
		for i := range f.paths {
			if f.paths[i] != "POST /v1/urlInspection/index:inspect" || f.auth[i] != "Bearer gsc-access-token" {
				t.Errorf("request %d = %s with %q", i, f.paths[i], f.auth[i])
			}
		}
		f.mu.Unlock()
	})

	t.Run("a narrow pool never exceeds its width", func(t *testing.T) {
		// With 10 URLs on 2 workers, an unbounded fan-out would put far more than
		// 2 requests in flight before the first two complete.
		f := newFakeInspect(t, 2, func(b inspectBody) (int, string) {
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		})
		h, counter := newInspectHarness(t, f, func(o *gsc.ServiceOptions) { o.InspectConcurrency = 2 })
		h.connectBound(t, domainSite)
		if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(10)}); err != nil {
			t.Fatalf("InspectURLs: %v", err)
		}
		if peak := f.peak.Load(); peak != 2 {
			t.Fatalf("peak concurrency = %d, want 2", peak)
		}
		if n, mints := len(f.calls()), counter.mints.Load(); n != 10 || mints != 1 {
			t.Fatalf("calls = %d, mints = %d, want 10 and 1", n, mints)
		}
	})

	t.Run("a configured concurrency is capped at 10", func(t *testing.T) {
		f := newFakeInspect(t, gsc.MaxInspectConcurrency, func(b inspectBody) (int, string) {
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		})
		h, _ := newInspectHarness(t, f, func(o *gsc.ServiceOptions) { o.InspectConcurrency = 50 })
		h.connectBound(t, domainSite)
		if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(10)}); err != nil {
			t.Fatalf("InspectURLs: %v", err)
		}
		if peak := f.peak.Load(); peak != int32(gsc.MaxInspectConcurrency) {
			t.Fatalf("peak concurrency = %d, want %d", peak, gsc.MaxInspectConcurrency)
		}
	})

	t.Run("per-URL failures are isolated inline in input order", func(t *testing.T) {
		urls := inspectURLs(8)
		answers := map[string]struct {
			status int
			body   string
		}{
			urls[1]: {http.StatusForbidden, bodyPermissionDenied},
			urls[2]: {http.StatusBadRequest, bodyInvalidArg},
			urls[3]: {http.StatusNotFound, bodyNotFound},
			urls[4]: {http.StatusTooManyRequests, bodyQuota},
			urls[5]: {http.StatusServiceUnavailable, bodyUnavailable},
			urls[7]: {http.StatusForbidden, bodyScopeInsufficient},
		}
		f := newFakeInspect(t, gsc.InspectConcurrency, func(b inspectBody) (int, string) {
			if a, ok := answers[b.InspectionURL]; ok {
				return a.status, a.body
			}
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		})
		h, _ := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		res, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: urls})
		if err != nil {
			t.Fatalf("InspectURLs: %v", err)
		}
		want := []struct {
			code   string
			status int
		}{
			{},
			{"site_inaccessible", http.StatusForbidden},
			{"validation_error", http.StatusBadRequest},
			{"site_inaccessible", http.StatusNotFound},
			{"quota_exhausted", http.StatusTooManyRequests},
			{"transient_error", http.StatusServiceUnavailable},
			{},
			{"requires_reconnect", http.StatusForbidden},
		}
		if len(res.Results) != len(urls) {
			t.Fatalf("items = %d, want %d", len(res.Results), len(urls))
		}
		for i, item := range res.Results {
			if item.URL != urls[i] {
				t.Fatalf("item %d URL = %q, want %q (input order)", i, item.URL, urls[i])
			}
			if want[i].code == "" {
				if item.Result == nil || item.Error != nil || item.Result.Verdict != "PASS" {
					t.Fatalf("item %d = %+v, want a PASS result", i, item)
				}
				continue
			}
			if item.Result != nil || item.Error == nil {
				t.Fatalf("item %d = %+v, want an inline error", i, item)
			}
			if item.Error.Code != want[i].code || item.Error.HTTPStatus != want[i].status {
				t.Fatalf("item %d error = %+v, want code %s status %d", i, *item.Error, want[i].code, want[i].status)
			}
			if item.Error.Message == "" {
				t.Fatalf("item %d error message is empty", i)
			}
		}
		if got := res.Results[1].Error.Message; got != "You do not own this site, or the inspected URL is not part of this property." {
			t.Fatalf("403 message = %q", got)
		}
		if n := len(f.calls()); n != len(urls) {
			t.Fatalf("upstream calls = %d, want %d (no sibling aborted)", n, len(urls))
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})

	t.Run("a malformed 2xx body is an inline malformed_response", func(t *testing.T) {
		f := newFakeInspect(t, 0, func(b inspectBody) (int, string) {
			if b.InspectionURL == "https://www.example.com/page-0" {
				return http.StatusOK, `{"unexpected":true}`
			}
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		})
		h, _ := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		res, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(2)})
		if err != nil {
			t.Fatalf("InspectURLs: %v", err)
		}
		if e := res.Results[0].Error; e == nil || e.Code != "malformed_response" || e.HTTPStatus != http.StatusOK {
			t.Fatalf("item 0 error = %+v, want malformed_response 200", e)
		}
		if res.Results[1].Result == nil {
			t.Fatalf("item 1 = %+v, want a result", res.Results[1])
		}
	})

	t.Run("unconnected and unbound projects fail before any call", func(t *testing.T) {
		f := newFakeInspect(t, 0, func(b inspectBody) (int, string) { return http.StatusOK, inspectPassBody(b.InspectionURL) })
		h, _ := newInspectHarness(t, f, nil)
		if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(1)}); !errors.Is(err, domain.ErrNotConnected) {
			t.Fatalf("unconnected error = %v, want ErrNotConnected", err)
		}
		h.connect(t, h.projectID, accountA)
		if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(1)}); !errors.Is(err, domain.ErrPropertyNotSelected) {
			t.Fatalf("unbound error = %v, want ErrPropertyNotSelected", err)
		}
		if n := len(f.calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})
}

func TestInspectURLs_AbortsOnly401ServiceDisabledOrReconnect(t *testing.T) {
	failFirst := func(status int, body string) func(b inspectBody) (int, string) {
		return func(b inspectBody) (int, string) {
			if b.InspectionURL == "https://www.example.com/page-0" {
				return status, body
			}
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		}
	}
	serial := func(o *gsc.ServiceOptions) { o.InspectConcurrency = 1 }

	t.Run("a 401 aborts the batch and requires reconnect", func(t *testing.T) {
		f := newFakeInspect(t, 0, failFirst(http.StatusUnauthorized, bodyUnauthorized))
		h, _ := newInspectHarness(t, f, serial)
		h.connectBound(t, domainSite)
		res, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(4)})
		apiErr := requireAPIError(t, err, domain.ErrRequiresReconnect)
		if apiErr.HTTPStatus != http.StatusUnauthorized || apiErr.Reason != google.ReasonInvalidAccessToken {
			t.Fatalf("APIError = %+v, want 401 %s", apiErr, google.ReasonInvalidAccessToken)
		}
		if res.Results != nil {
			t.Fatalf("aborted call returned %d items", len(res.Results))
		}
		if n := len(f.calls()); n != 1 {
			t.Fatalf("upstream calls = %d, want 1 (the abort cancels the rest)", n)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInvalidAccessToken))
	})

	t.Run("a 401 among concurrent siblings still aborts", func(t *testing.T) {
		f := newFakeInspect(t, 0, failFirst(http.StatusUnauthorized, bodyUnauthorized))
		h, _ := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		_, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(10)})
		requireAPIError(t, err, domain.ErrRequiresReconnect)
		requireAuthStatus(t, h.conn(t), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInvalidAccessToken))
	})

	t.Run("SERVICE_DISABLED aborts with api_disabled and a later success resets it", func(t *testing.T) {
		var disabled atomic.Bool
		disabled.Store(true)
		f := newFakeInspect(t, 0, func(b inspectBody) (int, string) {
			if disabled.Load() && b.InspectionURL == "https://www.example.com/page-0" {
				return http.StatusForbidden, bodyServiceDisabled
			}
			return http.StatusOK, inspectPassBody(b.InspectionURL)
		})
		h, _ := newInspectHarness(t, f, serial)
		h.connectBound(t, domainSite)
		_, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(3)})
		if apiErr := requireAPIError(t, err, domain.ErrAPIDisabled); apiErr.Reason != google.ReasonServiceDisabled {
			t.Fatalf("Reason = %q, want %q", apiErr.Reason, google.ReasonServiceDisabled)
		}
		if n := len(f.calls()); n != 1 {
			t.Fatalf("upstream calls = %d, want 1", n)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusAPIDisabled, strPtr(google.ReasonServiceDisabled))

		disabled.Store(false)
		if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(1)}); err != nil {
			t.Fatalf("recovery inspection: %v", err)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})

	t.Run("a token-mint reconnect makes zero inspection requests", func(t *testing.T) {
		f := newFakeInspect(t, 0, func(b inspectBody) (int, string) { return http.StatusOK, inspectPassBody(b.InspectionURL) })
		h, counter := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		code := google.ReasonInvalidGrant
		if err := h.store.UpdateAuthStatus(h.ctx, google.ProviderGSC, h.projectID, google.AuthStatusRequiresReconnect, &code, h.clk.Now()); err != nil {
			t.Fatalf("mark reconnect: %v", err)
		}
		_, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(3)})
		if !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Fatalf("error = %v, want ErrRequiresReconnect", err)
		}
		if n := len(f.calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
		if n := counter.mints.Load(); n != 1 {
			t.Fatalf("token mints = %d, want 1", n)
		}
	})

	t.Run("a caller cancellation fails the call", func(t *testing.T) {
		f := newFakeInspect(t, 0, func(b inspectBody) (int, string) { return http.StatusOK, inspectPassBody(b.InspectionURL) })
		h, _ := newInspectHarness(t, f, nil)
		h.connectBound(t, domainSite)
		ctx, cancel := context.WithCancel(h.ctx)
		cancel()
		if _, err := h.svc.InspectURLs(ctx, h.projectID, gsc.InspectRequest{URLs: inspectURLs(3)}); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		requireAuthStatus(t, h.conn(t), google.AuthStatusActive, nil)
	})
}

func TestInspectURLs_SurfacedFieldsAndCache(t *testing.T) {
	const target = "https://www.example.com/pricing"
	f := newFakeInspect(t, 0, func(b inspectBody) (int, string) { return http.StatusOK, inspectPassBody(b.InspectionURL) })
	h, counter := newInspectHarness(t, f, nil)
	conn := h.connectBound(t, domainSite)

	res, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{" " + target + " "}, LanguageCode: "en-US"})
	if err != nil {
		t.Fatalf("InspectURLs: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].URL != target || res.Results[0].Result == nil {
		t.Fatalf("results = %+v", res.Results)
	}
	want := gsc.URLInspectionResult{
		Verdict:                "PASS",
		IndexingState:          "INDEXING_ALLOWED",
		CoverageState:          "Submitted and indexed",
		GoogleCanonical:        target,
		UserCanonical:          target + "/",
		LastCrawlTime:          "2026-11-28T08:15:42Z",
		RobotsTxtState:         "ALLOWED",
		PageFetchState:         "SUCCESSFUL",
		CrawledAs:              "MOBILE",
		Sitemap:                []string{"https://www.example.com/sitemap.xml"},
		ReferringURLs:          []string{"https://www.example.com/", "https://www.example.com/blog"},
		MobileUsabilityVerdict: "PARTIAL",
		RichResultsVerdict:     "FAIL",
		InspectionResultLink:   "https://search.example.com/inspect?id=" + target,
	}
	if got := *res.Results[0].Result; !reflect.DeepEqual(got, want) {
		t.Fatalf("result =\n%+v\nwant\n%+v", got, want)
	}
	calls := f.calls()
	if len(calls) != 1 || calls[0].InspectionURL != target || calls[0].LanguageCode != "en-US" || calls[0].SiteURL != domainSite {
		t.Fatalf("wire bodies = %+v", calls)
	}

	// JSON tags follow Spec 4.4 exactly.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var generic struct {
		Results []struct {
			Result map[string]any `json:"result"`
			Error  any            `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"verdict", "indexingState", "coverageState", "googleCanonical", "userCanonical", "lastCrawlTime",
		"robotsTxtState", "pageFetchState", "crawledAs", "sitemap", "referringUrls", "mobileUsabilityVerdict",
		"richResultsVerdict", "inspectionResultLink"} {
		if _, ok := generic.Results[0].Result[key]; !ok {
			t.Fatalf("result JSON %s lacks %q", raw, key)
		}
	}
	if len(generic.Results[0].Result) != 14 || generic.Results[0].Error != nil {
		t.Fatalf("result JSON %s has %d keys and error %v", raw, len(generic.Results[0].Result), generic.Results[0].Error)
	}

	key := fmt.Sprintf("v1:project:%s:conn:%s:v:%d:site:%s:url:%s:lang:%s",
		h.projectID, conn.ID, conn.UpdatedAt.UTC().UnixNano(), domainSite, target, "en-US")
	if _, err := os.Stat(h.cache.PathFor(gsc.NamespaceInspect, key)); err != nil {
		t.Fatalf("gsc_inspect entry %q missing: %v", key, err)
	}

	again, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{target}, LanguageCode: "en-US"})
	if err != nil {
		t.Fatalf("cached InspectURLs: %v", err)
	}
	if !reflect.DeepEqual(*again.Results[0].Result, want) {
		t.Fatalf("cached result = %+v", *again.Results[0].Result)
	}
	if n := len(f.calls()); n != 1 {
		t.Fatalf("upstream calls after repeat = %d, want 1 (served from gsc_inspect)", n)
	}
	if n := counter.mints.Load(); n != 1 {
		t.Fatalf("token mints after a fully cached batch = %d, want 1", n)
	}

	if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{target}, LanguageCode: "de"}); err != nil {
		t.Fatalf("other language: %v", err)
	}
	if n := len(f.calls()); n != 2 {
		t.Fatalf("upstream calls after a new language = %d, want 2 (language is in the key)", n)
	}

	if _, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{target}, LanguageCode: "en-US", Refresh: true}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if n := len(f.calls()); n != 3 {
		t.Fatalf("upstream calls after refresh = %d, want 3 (refresh bypasses the cache)", n)
	}

	// Mixed batch: the cached URL is served locally, only the new one goes upstream.
	other := "https://www.example.com/features"
	mixed, err := h.svc.InspectURLs(h.ctx, h.projectID, gsc.InspectRequest{URLs: []string{target, other}, LanguageCode: "en-US"})
	if err != nil {
		t.Fatalf("mixed batch: %v", err)
	}
	calls = f.calls()
	if len(calls) != 4 || calls[3].InspectionURL != other {
		t.Fatalf("mixed batch calls = %+v, want one new call for %s", calls, other)
	}
	if mixed.Results[0].URL != target || mixed.Results[1].URL != other || mixed.Results[1].Result == nil {
		t.Fatalf("mixed results = %+v", mixed.Results)
	}

	// Errors are never cached.
	f2 := newFakeInspect(t, 0, func(b inspectBody) (int, string) { return http.StatusNotFound, bodyNotFound })
	h2, _ := newInspectHarness(t, f2, nil)
	h2.connectBound(t, domainSite)
	for range 2 {
		res, err := h2.svc.InspectURLs(h2.ctx, h2.projectID, gsc.InspectRequest{URLs: []string{target}})
		if err != nil || res.Results[0].Error == nil {
			t.Fatalf("404 batch = %+v, %v", res, err)
		}
	}
	if n := len(f2.calls()); n != 2 {
		t.Fatalf("upstream calls for a repeated 404 = %d, want 2", n)
	}

	// An invalid language code is rejected before any call.
	if _, err := h2.svc.InspectURLs(h2.ctx, h2.projectID, gsc.InspectRequest{URLs: []string{target}, LanguageCode: "en US"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("bad language error = %v, want ErrValidation", err)
	}
}
