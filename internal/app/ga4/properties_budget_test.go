package ga4_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// propertiesBudget is the upstream budget of the property budget tests.
const propertiesBudget = 500 * time.Millisecond

// deadlineRepo records the context deadline each BindGA4Property call sees.
type deadlineRepo struct {
	*fakeRepo
	mu        sync.Mutex
	deadlines []time.Time
	hasDL     []bool
}

func (r *deadlineRepo) BindGA4Property(ctx context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error) {
	dl, ok := ctx.Deadline()
	r.mu.Lock()
	r.deadlines = append(r.deadlines, dl)
	r.hasDL = append(r.hasDL, ok)
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return google.Connection{}, err
	}
	return r.fakeRepo.BindGA4Property(ctx, projectID, in)
}

// budgetFake answers the Admin API routes the property flows call. Each route
// handler sees its 1-based call number; a handler that returns false hangs
// until the request ends.
type budgetFake struct {
	srv     *httptest.Server
	calls   atomic.Int32
	closing chan struct{}
}

func newBudgetFake(t *testing.T, routes map[string]func(n int32, w http.ResponseWriter) bool) *budgetFake {
	t.Helper()
	f := &budgetFake{closing: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := f.calls.Add(1)
		h, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if h(n, w) {
			return
		}
		select {
		case <-r.Context().Done():
		case <-f.closing:
		}
	}))
	t.Cleanup(func() {
		close(f.closing)
		f.srv.Close()
	})
	return f
}

func (h *svcHarness) budgetService(repo ga4.ConnectionRepository, base string) *ga4.Service {
	return ga4.NewService(ga4.ServiceOptions{
		Repo:            repo,
		Google:          h.access,
		Projects:        h.projects,
		HTTP:            netguard.NewTestClientAllowLoopback(),
		Cache:           h.cache,
		Endpoints:       ga4.Endpoints{AdminV1Beta: base + "/v1beta", AdminV1Alpha: base + "/v1alpha", Data: base + "/v1beta"},
		Now:             h.clk.Now,
		UpstreamTimeout: propertiesBudget,
	})
}

func requireAdminTimeout(t *testing.T, err error, elapsed time.Duration) {
	t.Helper()
	requireErrIs(t, err, domain.ErrTransientUpstream)
	var apiErr *google.APIError
	if !errors.As(err, &apiErr) || !apiErr.Timeout || apiErr.API != string(ga4.APIAdmin) {
		t.Fatalf("err = %#v, want an Admin API timeout", err)
	}
	// Per-call budgets would take about 1.6 budgets; one shared budget about 1.
	if elapsed >= propertiesBudget*14/10 {
		t.Fatalf("failed after %v, want within one %v budget", elapsed, propertiesBudget)
	}
}

const (
	budgetPage1 = `{"accountSummaries":[{"displayName":"Acme","propertySummaries":[{"property":"properties/1","displayName":"One"}]}],"nextPageToken":"tok-2"}`
	budgetPage  = `{"accountSummaries":[{"displayName":"Acme","propertySummaries":[{"property":"properties/1","displayName":"One"}]}]}`
	budgetProp  = `{"name":"properties/1","displayName":"One","timeZone":"Europe/Berlin","currencyCode":"EUR"}`
)

// TestListProperties_PagesShareOneUpstreamBudget: the first accountSummaries
// page uses most of the budget and the second hangs; the listing must fail
// when the shared budget expires, not after a fresh per-page timeout.
func TestListProperties_PagesShareOneUpstreamBudget(t *testing.T) {
	h := newSvcHarness(t, "")
	f := newBudgetFake(t, map[string]func(int32, http.ResponseWriter) bool{
		"GET /v1beta/accountSummaries": func(n int32, w http.ResponseWriter) bool {
			if n > 1 {
				return false
			}
			time.Sleep(propertiesBudget * 6 / 10)
			_, _ = io.WriteString(w, budgetPage1)
			return true
		},
	})
	svc := h.budgetService(h.repo, f.srv.URL)

	start := time.Now()
	_, err := svc.ListProperties(h.ctx, h.projectID, true)
	requireAdminTimeout(t, err, time.Since(start))
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("upstream calls = %d, want 2", n)
	}
}

// TestBindProperty_UpstreamCallsShareOneBudgetAndWriteUsesCallerContext pins
// that the accountSummaries listing and GET /{propertyId} share one upstream
// budget, while the binding write runs on the caller's context.
func TestBindProperty_UpstreamCallsShareOneBudgetAndWriteUsesCallerContext(t *testing.T) {
	t.Run("a hanging property read fails within one budget and binds nothing", func(t *testing.T) {
		h := newSvcHarness(t, "")
		repo := &deadlineRepo{fakeRepo: h.repo}
		f := newBudgetFake(t, map[string]func(int32, http.ResponseWriter) bool{
			"GET /v1beta/accountSummaries": func(_ int32, w http.ResponseWriter) bool {
				time.Sleep(propertiesBudget * 6 / 10)
				_, _ = io.WriteString(w, budgetPage)
				return true
			},
			"GET /v1beta/properties/1": func(int32, http.ResponseWriter) bool { return false },
		})
		svc := h.budgetService(repo, f.srv.URL)

		start := time.Now()
		_, err := svc.BindProperty(h.ctx, h.projectID, "properties/1")
		requireAdminTimeout(t, err, time.Since(start))
		if _, binds := h.repo.counts(); binds != 0 {
			t.Fatalf("bind calls = %d, want 0", binds)
		}
	})

	t.Run("the write runs on the caller's context, not the budget", func(t *testing.T) {
		h := newSvcHarness(t, "")
		repo := &deadlineRepo{fakeRepo: h.repo}
		f := newBudgetFake(t, map[string]func(int32, http.ResponseWriter) bool{
			"GET /v1beta/accountSummaries": func(_ int32, w http.ResponseWriter) bool {
				_, _ = io.WriteString(w, budgetPage)
				return true
			},
			"GET /v1beta/properties/1": func(_ int32, w http.ResponseWriter) bool {
				_, _ = io.WriteString(w, budgetProp)
				return true
			},
		})
		svc := h.budgetService(repo, f.srv.URL)

		start := time.Now()
		got, err := svc.BindProperty(h.ctx, h.projectID, "properties/1")
		if err != nil || got.PropertyID != "properties/1" {
			t.Fatalf("BindProperty = %+v, %v", got, err)
		}
		callerDL, _ := h.ctx.Deadline()
		repo.mu.Lock()
		defer repo.mu.Unlock()
		if len(repo.deadlines) != 1 || !repo.hasDL[0] || !repo.deadlines[0].Equal(callerDL) {
			t.Fatalf("bind write deadlines = %v (set=%v), want exactly the caller's %v, not start+%v",
				repo.deadlines, repo.hasDL, callerDL, propertiesBudget)
		}
		if repo.deadlines[0].Before(start.Add(2 * propertiesBudget)) {
			t.Fatalf("bind write deadline %v sits inside the upstream budget", repo.deadlines[0])
		}
	})
}
