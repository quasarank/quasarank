package backlinks_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

type staticSettingsProvider struct {
	settings external.RuntimeSettings
}

func (p staticSettingsProvider) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return p.settings, nil
}

type memProjectGetter struct {
	projects map[uuid.UUID]projects.Project
}

func (m *memProjectGetter) Get(_ context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error) {
	p, ok := m.projects[id]
	if !ok {
		return projects.Project{}, domain.ErrNotFound
	}
	if !includeArchived && p.ArchivedAt != nil {
		return projects.Project{}, domain.ErrNotFound
	}
	return p, nil
}

type interceptLedgerStore struct {
	domain.SpendLedgerStore
	onReserve func(ctx context.Context, params domain.ReservePaidParams) (domain.ReservePaidResult, error)
}

func (s *interceptLedgerStore) ReservePaid(ctx context.Context, params domain.ReservePaidParams) (domain.ReservePaidResult, error) {
	if s.onReserve != nil {
		return s.onReserve(ctx, params)
	}
	return s.SpendLedgerStore.ReservePaid(ctx, params)
}

type testHarness struct {
	svc        *backlinks.Service
	srv        *dummyvendor.Server
	clk        *fakeclock.Clock
	ledger     domain.SpendLedgerStore
	snapshots  backlinks.SnapshotStore
	cache      *filecache.Store
	projectID  uuid.UUID
	logBuf     *bytes.Buffer
	logMu      *sync.Mutex
	settings   external.RuntimeSettings
	guard      *external.BudgetGuard
	dfsClient  *external.DataForSEOClient
	projGetter *memProjectGetter
}

type syncBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func newTestHarness(t *testing.T, customLedger func(domain.SpendLedgerStore) domain.SpendLedgerStore) *testHarness {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	srv := dummyvendor.New(t)

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite MigrateUp: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })

	projRepo := sqlite.NewProjectRepository(sdb)
	dom := "example.com"
	proj, err := projRepo.Create(ctx, projects.Project{
		ID:              uuid.New(),
		Name:            "B2B SaaS Test Project",
		Domain:          &dom,
		DefaultCountry:  "US",
		LocationCode:    2840,
		DefaultLanguage: "en",
	})
	if err != nil {
		t.Fatalf("seed project: %v", err)
	}

	projGetter := &memProjectGetter{
		projects: map[uuid.UUID]projects.Project{
			proj.ID: proj,
		},
	}

	baseLedger := sqlite.NewSpendLedgerStore(sdb)
	ledger := baseLedger
	if customLedger != nil {
		ledger = customLedger(baseLedger)
	}
	snapshots := sqlite.NewBacklinkSnapshotStore(sdb)
	cache := filecache.New(t.TempDir(), filecache.WithClock(clk.Now))

	settings := external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "test-dfs-password",
		DataForSEOBaseURL:  srv.URL(),
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      10.00,
	}
	sp := staticSettingsProvider{settings: settings}
	guard := external.NewBudgetGuard(ledger, sp, external.WithBudgetClock(clk.Now))
	dfsClient := external.NewDataForSEOClient(
		sp,
		guard,
		cache,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
		)),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	)

	var (
		logBuf bytes.Buffer
		logMu  sync.Mutex
	)
	logger := slog.New(slog.NewTextHandler(&syncBuffer{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))

	svc := backlinks.NewService(backlinks.ServiceOptions{
		DFS:         dfsClient,
		BudgetGuard: guard,
		Cache:       cache,
		Snapshots:   snapshots,
		Projects:    projGetter,
		Logger:      logger,
		Now:         clk.Now,
	})

	return &testHarness{
		svc:        svc,
		srv:        srv,
		clk:        clk,
		ledger:     baseLedger,
		snapshots:  snapshots,
		cache:      cache,
		projectID:  proj.ID,
		logBuf:     &logBuf,
		logMu:      &logMu,
		settings:   settings,
		guard:      guard,
		dfsClient:  dfsClient,
		projGetter: projGetter,
	}
}

func (h *testHarness) logs() string {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return h.logBuf.String()
}

func (h *testHarness) ledgerCount(t *testing.T) int {
	t.Helper()
	_, total, err := h.ledger.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 100})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	return total
}

func (h *testHarness) snapshotCount(t *testing.T) int {
	t.Helper()
	snaps, err := h.snapshots.List(context.Background(), backlinks.SnapshotListFilter{
		ProjectID: h.projectID,
		Limit:     backlinks.MaxSnapshotsLimit,
	})
	if err != nil {
		t.Fatalf("snapshots.List: %v", err)
	}
	return len(snaps)
}

func boolPtr(v bool) *bool { return &v }

func decodeFirstTaskBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("unmarshal request body array: %v (raw=%s)", err, string(raw))
	}
	if len(arr) != 1 {
		t.Fatalf("expected 1 task in request body array, got %d", len(arr))
	}
	return arr[0]
}

func marshalJSONNoEscape(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("marshalJSONNoEscape: %v", err)
	}
	return strings.TrimSpace(buf.String())
}

func mustInlineCassette(t *testing.T, name, method, path string, status int, body any) dummyvendor.Cassette {
	t.Helper()
	var rawBody json.RawMessage
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal inline cassette body: %v", err)
		}
		rawBody = b
	}
	return dummyvendor.Cassette{
		Vendor:     "dataforseo_v3",
		Name:       name,
		Provenance: "inline unit test fixture",
		Request: dummyvendor.RequestSpec{
			Method: method,
			Path:   path,
			Headers: map[string]string{
				"Authorization": "Basic *",
				"Content-Type":  "application/json",
				"Accept":        "application/json",
			},
		},
		Response: dummyvendor.ResponseSpec{
			Status:  status,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    rawBody,
		},
	}
}

func assertApproxUSD(t *testing.T, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("USD = %.6f, want %.6f", got, want)
	}
}

func TestService_GetSummary_SubdomainsDomainExactURLAndTodayAppend(t *testing.T) {
	t.Run("subdomains defaults typo coalescing today append and 6h filecache TTL", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		// Second set for post-TTL re-fetch.
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))

		res, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "https://www.Example.com/",
		})
		if err != nil {
			t.Fatalf("GetSummary(subdomains): %v", err)
		}
		if res.Target != "example.com" || res.DisplayTarget != "example.com" {
			t.Fatalf("Target/DisplayTarget = %q/%q, want example.com/example.com", res.Target, res.DisplayTarget)
		}
		if res.Scope != backlinks.ScopeSubdomains || !res.IncludeSubdomains || res.Path != "" {
			t.Fatalf("Scope=%q IncludeSubdomains=%v Path=%q", res.Scope, res.IncludeSubdomains, res.Path)
		}
		if !res.HasData || res.CacheHit {
			t.Fatalf("HasData=%v CacheHit=%v, want true/false", res.HasData, res.CacheHit)
		}
		if res.Summary.Rank == nil || *res.Summary.Rank != 68 {
			t.Fatalf("Summary.Rank = %v, want 68", res.Summary.Rank)
		}
		if res.Summary.Backlinks == nil || *res.Summary.Backlinks != 14820 {
			t.Fatalf("Summary.Backlinks = %v, want 14820", res.Summary.Backlinks)
		}
		if res.Summary.ReferringDomains == nil || *res.Summary.ReferringDomains != 612 {
			t.Fatalf("Summary.ReferringDomains = %v, want 612", res.Summary.ReferringDomains)
		}
		if res.Summary.SpamScore == nil || *res.Summary.SpamScore != 12 {
			t.Fatalf("Summary.SpamScore = %v, want 12", res.Summary.SpamScore)
		}
		// Typo coalescing on summary (new_reffering_domains: 24, lost_referring_domains: 7).
		if res.Summary.NewReferringDomains == nil || *res.Summary.NewReferringDomains != 24 {
			t.Fatalf("Summary.NewReferringDomains = %v, want 24", res.Summary.NewReferringDomains)
		}
		if res.Summary.LostReferringDomains == nil || *res.Summary.LostReferringDomains != 7 {
			t.Fatalf("Summary.LostReferringDomains = %v, want 7", res.Summary.LostReferringDomains)
		}

		// History has 2 rows + today's summary appended => 3 trend points, 2 new/lost points.
		if len(res.Trends) != 3 {
			t.Fatalf("len(Trends) = %d, want 3 (2 history + today)", len(res.Trends))
		}
		if res.Trends[0].Date != "2026-10-01" || res.Trends[1].Date != "2026-11-01" {
			t.Fatalf("history trend dates = %q, %q", res.Trends[0].Date, res.Trends[1].Date)
		}
		todayPt := res.Trends[2]
		if todayPt.Date != "2026-11-29" ||
			todayPt.Backlinks == nil || *todayPt.Backlinks != 14820 ||
			todayPt.ReferringDomains == nil || *todayPt.ReferringDomains != 612 ||
			todayPt.Rank == nil || *todayPt.Rank != 68 {
			t.Fatalf("appended today trend point mismatch: %+v", todayPt)
		}
		if len(res.NewLostTrends) != 2 {
			t.Fatalf("len(NewLostTrends) = %d, want 2", len(res.NewLostTrends))
		}
		if res.NewLostTrends[0].NewReferringDomains == nil || *res.NewLostTrends[0].NewReferringDomains != 18 ||
			res.NewLostTrends[0].LostReferringDomains == nil || *res.NewLostTrends[0].LostReferringDomains != 4 {
			t.Fatalf("row 0 typo coalescing mismatch: %+v", res.NewLostTrends[0])
		}
		if res.NewLostTrends[1].NewReferringDomains == nil || *res.NewLostTrends[1].NewReferringDomains != 21 ||
			res.NewLostTrends[1].LostReferringDomains == nil || *res.NewLostTrends[1].LostReferringDomains != 6 {
			t.Fatalf("row 1 corrected key coalescing mismatch: %+v", res.NewLostTrends[1])
		}

		// Verify exact common payload defaults on summary/live and date window on history/live.
		calls := h.srv.Calls()
		if len(calls) != 2 {
			t.Fatalf("initial upstream calls = %d, want 2", len(calls))
		}
		var sumBody, histBody map[string]any
		for _, c := range calls {
			switch c.Path {
			case "/v3/backlinks/summary/live":
				sumBody = decodeFirstTaskBody(t, c.Body)
			case "/v3/backlinks/history/live":
				histBody = decodeFirstTaskBody(t, c.Body)
			default:
				t.Fatalf("unexpected upstream path %q", c.Path)
			}
		}
		if sumBody["target"] != "example.com" ||
			sumBody["include_subdomains"] != true ||
			sumBody["include_indirect_links"] != true ||
			sumBody["exclude_internal_backlinks"] != true ||
			sumBody["backlinks_status_type"] != "live" ||
			sumBody["rank_scale"] != "one_hundred" {
			t.Fatalf("summary/live payload defaults mismatch: %+v", sumBody)
		}
		if histBody["target"] != "example.com" ||
			histBody["date_from"] != "2025-11-28" ||
			histBody["date_to"] != "2026-11-28" ||
			histBody["rank_scale"] != "one_hundred" {
			t.Fatalf("history/live payload mismatch: %+v", histBody)
		}

		// Immediate second call hits 6h filecache with 0 additional upstream calls.
		// Also verify spend_ledger entries were attributed to h.projectID (D1).
		entries, totalEntries, err := h.ledger.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 10})
		if err != nil {
			t.Fatalf("ListEntries: %v", err)
		}
		if totalEntries != 2 {
			t.Fatalf("ledger entries after initial summary+history = %d, want 2", totalEntries)
		}
		for _, entry := range entries {
			if entry.ProjectID == nil || *entry.ProjectID != h.projectID {
				t.Fatalf("spend_ledger entry %s missing project_id attribution: got %v, want %s", entry.ID, entry.ProjectID, h.projectID)
			}
		}

		h.clk.Advance(5*time.Hour + 59*time.Minute)
		cached, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("GetSummary(cache hit): %v", err)
		}
		if !cached.CacheHit {
			t.Fatal("expected CacheHit == true before 6h expiry")
		}
		if len(h.srv.Calls()) != 2 {
			t.Fatalf("calls after cache hit = %d, want 2", len(h.srv.Calls()))
		}

		// Advancing past 6h triggers fresh upstream fetch.
		h.clk.Advance(2 * time.Minute)
		fresh, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("GetSummary(post-TTL): %v", err)
		}
		if fresh.CacheHit {
			t.Fatal("expected CacheHit == false after 6h TTL expiry")
		}
		if len(h.srv.Calls()) != 4 {
			t.Fatalf("calls after TTL expiry = %d, want 4", len(h.srv.Calls()))
		}

		h.srv.AssertPositiveCallBudget(t, 3)
	})

	t.Run("domain scope skips today append and exact_url skips history", func(t *testing.T) {
		h := newTestHarness(t, nil)
		// Domain scope: summary + history
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		// Exact URL scope: summary only
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))

		domRes, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "Example.com",
			Scope:     "domain",
		})
		if err != nil {
			t.Fatalf("GetSummary(domain): %v", err)
		}
		if domRes.Scope != backlinks.ScopeDomain || domRes.IncludeSubdomains {
			t.Fatalf("Scope=%q IncludeSubdomains=%v, want domain/false", domRes.Scope, domRes.IncludeSubdomains)
		}
		if len(domRes.Trends) != 2 {
			t.Fatalf("domain scope must NOT append today point: len(Trends)=%d, want 2", len(domRes.Trends))
		}

		exactRes, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "http://www.Example.com/Blog/Post/",
			Scope:     "exact_url",
		})
		if err != nil {
			t.Fatalf("GetSummary(exact_url): %v", err)
		}
		if exactRes.Target != "http://www.example.com/Blog/Post/" || exactRes.DisplayTarget != "http://www.example.com/Blog/Post/" {
			t.Fatalf("exact_url Target/DisplayTarget = %q/%q", exactRes.Target, exactRes.DisplayTarget)
		}
		if len(exactRes.Trends) != 0 || len(exactRes.NewLostTrends) != 0 {
			t.Fatalf("exact_url must skip history: trends=%d newLost=%d", len(exactRes.Trends), len(exactRes.NewLostTrends))
		}

		calls := h.srv.Calls()
		if len(calls) != 3 {
			t.Fatalf("total calls = %d, want 3 (2 for domain + 1 for exact_url)", len(calls))
		}
		var domainSumSeen, exactSumSeen bool
		historyCalls := 0
		for _, c := range calls {
			body := decodeFirstTaskBody(t, c.Body)
			switch c.Path {
			case "/v3/backlinks/summary/live":
				if body["target"] == "example.com" && body["include_subdomains"] == false {
					domainSumSeen = true
				}
				if body["target"] == "http://www.example.com/Blog/Post/" {
					exactSumSeen = true
				}
			case "/v3/backlinks/history/live":
				historyCalls++
			}
		}
		if !domainSumSeen || !exactSumSeen || historyCalls != 1 {
			t.Fatalf("domainSumSeen=%v exactSumSeen=%v historyCalls=%d", domainSumSeen, exactSumSeen, historyCalls)
		}
		h.srv.AssertPositiveCallBudget(t, 3)
	})

	t.Run("missing project fails before billing or egress", func(t *testing.T) {
		h := newTestHarness(t, nil)
		_, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: uuid.New(),
			Target:    "example.com",
		})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
		if len(h.srv.Calls()) != 0 || h.ledgerCount(t) != 0 {
			t.Fatalf("expected 0 calls and 0 ledger rows, got calls=%d ledger=%d", len(h.srv.Calls()), h.ledgerCount(t))
		}
	})
}

func TestService_GetSummary_SubfolderTwoReadTotals(t *testing.T) {
	t.Run("dummyvendor contract verifies 2 backlinks/live calls with 4-clause url_to and no spam filter", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

		res, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/docs/api/",
			Scope:     "subfolder",
		})
		if err != nil {
			t.Fatalf("GetSummary(subfolder): %v", err)
		}
		if res.Target != "example.com" || res.DisplayTarget != "example.com/docs/api" || res.Path != "/docs/api" {
			t.Fatalf("target fields mismatch: target=%q display=%q path=%q", res.Target, res.DisplayTarget, res.Path)
		}
		if res.Scope != backlinks.ScopeSubfolder || res.IncludeSubdomains {
			t.Fatalf("scope/include_subdomains mismatch: %q/%v", res.Scope, res.IncludeSubdomains)
		}
		if res.Summary.Backlinks == nil || *res.Summary.Backlinks != 125 {
			t.Fatalf("Summary.Backlinks = %v, want 125", res.Summary.Backlinks)
		}
		if res.Summary.ReferringDomains == nil || *res.Summary.ReferringDomains != 125 {
			t.Fatalf("Summary.ReferringDomains = %v, want 125", res.Summary.ReferringDomains)
		}
		if res.Summary.Rank != nil || res.Summary.SpamScore != nil || res.Summary.BrokenBacklinks != nil ||
			res.Summary.ReferringPages != nil || res.Summary.NewBacklinks != nil || res.Summary.LostBacklinks != nil {
			t.Fatalf("non-total subfolder summary fields must be nil, got %+v", res.Summary)
		}
		if len(res.Trends) != 0 || len(res.NewLostTrends) != 0 {
			t.Fatalf("subfolder trends must be empty, got %d / %d", len(res.Trends), len(res.NewLostTrends))
		}

		calls := h.srv.Calls()
		if len(calls) != 2 {
			t.Fatalf("calls = %d, want 2", len(calls))
		}
		modes := map[string]bool{}
		for _, c := range calls {
			if c.Path != "/v3/backlinks/backlinks/live" {
				t.Fatalf("unexpected path %q (must skip summary/live and history/live)", c.Path)
			}
			body := decodeFirstTaskBody(t, c.Body)
			mode, _ := body["mode"].(string)
			modes[mode] = true
			if body["limit"] != float64(1) {
				t.Fatalf("mode %q limit = %v, want 1", mode, body["limit"])
			}
			if body["include_subdomains"] != false || body["rank_scale"] != "one_hundred" ||
				body["exclude_internal_backlinks"] != true || body["include_indirect_links"] != true {
				t.Fatalf("mode %q payload defaults mismatch: %+v", mode, body)
			}
			rawFilter, err := json.Marshal(body["filters"])
			if err != nil {
				t.Fatalf("marshal filters: %v", err)
			}
			filterStr := string(rawFilter)
			if strings.Contains(filterStr, "backlink_spam_score") {
				t.Fatalf("subfolder overview must NOT push down spam filter: %s", filterStr)
			}
			if cnt := backlinks.CountFilterConditions(body["filters"]); cnt != 4 {
				t.Fatalf("subfolder filter leaf count = %d, want 4 (%s)", cnt, filterStr)
			}
			if !strings.Contains(filterStr, `"url_to"`) || !strings.Contains(filterStr, `/docs/api`) {
				t.Fatalf("expected 4-clause url_to prefix filter, got %s", filterStr)
			}
		}
		if !modes["as_is"] || !modes["one_per_domain"] {
			t.Fatalf("expected both as_is and one_per_domain modes, got %+v", modes)
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("distinct mode totals map as_is to Backlinks and one_per_domain to ReferringDomains", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		modeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/backlinks/backlinks/live" {
				http.Error(w, "unexpected path", http.StatusNotFound)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var reqs []map[string]any
			_ = json.Unmarshal(raw, &reqs)
			totalCount := 0
			if len(reqs) == 1 {
				switch reqs[0]["mode"] {
				case "as_is":
					totalCount = 420
				case "one_per_domain":
					totalCount = 85
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024036,
				"tasks_count":    1,
				"tasks_error":    0,
				"tasks": []map[string]any{{
					"id":             "sub-mode-task",
					"status_code":    20000,
					"status_message": "Ok.",
					"cost":           0.024036,
					"result_count":   1,
					"result": []map[string]any{{
						"total_count": totalCount,
						"items_count": 0,
						"items":       []any{},
					}},
				}},
			})
		}))
		t.Cleanup(modeSrv.Close)

		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		dbPath := testutil.NewTempSQLitePath(t)
		if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
			t.Fatalf("MigrateUp: %v", err)
		}
		sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
		if err != nil {
			t.Fatalf("OpenDB: %v", err)
		}
		t.Cleanup(func() { _ = sdb.Close() })

		projRepo := sqlite.NewProjectRepository(sdb)
		proj, err := projRepo.Create(ctx, projects.Project{
			ID:              uuid.New(),
			Name:            "Mode Test Project",
			DefaultCountry:  "US",
			LocationCode:    2840,
			DefaultLanguage: "en",
		})
		if err != nil {
			t.Fatalf("seed project: %v", err)
		}
		projID := proj.ID
		sp := staticSettingsProvider{settings: external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "pw",
			DataForSEOBaseURL:  modeSrv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}}
		guard := external.NewBudgetGuard(sqlite.NewSpendLedgerStore(sdb), sp, external.WithBudgetClock(clk.Now))
		dfs := external.NewDataForSEOClient(sp, guard, nil,
			external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback()),
			external.WithDataForSEOClock(clk.Now, clk.Sleep),
		)
		svc := backlinks.NewService(backlinks.ServiceOptions{
			DFS:         dfs,
			BudgetGuard: guard,
			Cache:       filecache.New(t.TempDir(), filecache.WithClock(clk.Now)),
			Snapshots:   sqlite.NewBacklinkSnapshotStore(sdb),
			Projects: &memProjectGetter{projects: map[uuid.UUID]projects.Project{
				projID: {ID: projID, Name: "P"},
			}},
			Now: clk.Now,
		})

		res, err := svc.GetSummary(ctx, backlinks.SummaryInput{
			ProjectID: projID,
			Target:    "https://example.com/docs",
			Scope:     "subfolder",
		})
		if err != nil {
			t.Fatalf("GetSummary(subfolder): %v", err)
		}
		if res.Summary.Backlinks == nil || *res.Summary.Backlinks != 420 {
			t.Fatalf("Summary.Backlinks = %v, want 420", res.Summary.Backlinks)
		}
		if res.Summary.ReferringDomains == nil || *res.Summary.ReferringDomains != 85 {
			t.Fatalf("Summary.ReferringDomains = %v, want 85", res.Summary.ReferringDomains)
		}
	})
}

func TestService_GetSummary_SubdomainHistoryDegradationVsHardErrors(t *testing.T) {
	t.Run("subdomain HTTP 503 on history degrades to empty trends with warning", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		err503 := mustInlineCassette(t, "history-503", http.MethodPost, "/v3/backlinks/history/live", http.StatusServiceUnavailable, map[string]any{
			"status_code": 50301, "status_message": "Upstream unavailable",
		})
		// Retryable paid read attempts 1 initial + 2 retries = 3 calls.
		h.srv.Enqueue(err503)
		h.srv.Enqueue(err503)
		h.srv.Enqueue(err503)

		res, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "blog.example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("expected subdomain history 503 to degrade cleanly, got err=%v", err)
		}
		if !res.HasData || res.Summary.Backlinks == nil || *res.Summary.Backlinks != 14820 {
			t.Fatalf("expected summary data preserved, got %+v", res.Summary)
		}
		if len(res.Trends) != 0 || len(res.NewLostTrends) != 0 {
			t.Fatalf("expected degraded empty trends, got trends=%d newLost=%d", len(res.Trends), len(res.NewLostTrends))
		}
		if !strings.Contains(h.logs(), "level=WARN") {
			t.Fatalf("expected WARN log on subdomain history degradation, got logs: %s", h.logs())
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("subdomain upstream task error on history degrades to empty trends with warning", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(mustInlineCassette(t, "history-task-err", http.MethodPost, "/v3/backlinks/history/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.0,
			"tasks_count":    1,
			"tasks_error":    1,
			"tasks": []map[string]any{{
				"id":             "hist-err-task",
				"status_code":    50000,
				"status_message": "Internal Error",
				"cost":           0.0,
				"result":         []any{},
			}},
		}))

		res, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "blog.example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("expected subdomain history task error to degrade, got err=%v", err)
		}
		if len(res.Trends) != 0 {
			t.Fatalf("len(Trends) = %d, want 0", len(res.Trends))
		}
		if !strings.Contains(h.logs(), "level=WARN") {
			t.Fatalf("expected WARN log on subdomain history task error, got logs: %s", h.logs())
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("subdomain HTTP 401 on history fails hard with ErrExternalAuth", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(mustInlineCassette(t, "history-401", http.MethodPost, "/v3/backlinks/history/live", http.StatusUnauthorized, map[string]any{
			"status_code": 40100, "status_message": "You are not authorized",
		}))

		_, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "blog.example.com",
			Scope:     "subdomains",
		})
		if !errors.Is(err, domain.ErrExternalAuth) {
			t.Fatalf("err = %v, want domain.ErrExternalAuth (must NOT silently degrade)", err)
		}
	})

	t.Run("subdomain ErrBudgetExceeded on history fails hard instead of degrading", func(t *testing.T) {
		h := newTestHarness(t, func(base domain.SpendLedgerStore) domain.SpendLedgerStore {
			return &interceptLedgerStore{
				SpendLedgerStore: base,
				onReserve: func(ctx context.Context, params domain.ReservePaidParams) (domain.ReservePaidResult, error) {
					if params.Operation == string(external.OperationBacklinksHistory) {
						return domain.ReservePaidResult{TodayEffectiveMicroUSD: params.DailyLimitMicroUSD}, domain.ErrBudgetExceeded
					}
					return base.ReservePaid(ctx, params)
				},
			}
		})
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))

		_, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "blog.example.com",
			Scope:     "subdomains",
		})
		if !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("err = %v, want domain.ErrBudgetExceeded (must NOT silently degrade)", err)
		}
	})

	t.Run("apex domain history 503 fails hard rather than degrading", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		err503 := mustInlineCassette(t, "history-503", http.MethodPost, "/v3/backlinks/history/live", http.StatusServiceUnavailable, map[string]any{
			"status_code": 50301, "status_message": "Upstream unavailable",
		})
		h.srv.Enqueue(err503)
		h.srv.Enqueue(err503)
		h.srv.Enqueue(err503)

		_, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("apex domain err = %v, want domain.ErrExternalUnavailable", err)
		}
	})
}

func TestService_ListBacklinks_ReferringDomains_TopPages_AndCacheIsolation(t *testing.T) {
	t.Run("ListBacklinks spam pushdown camelCase sort aliases and cache isolation across scope path hide_spam", func(t *testing.T) {
		h := newTestHarness(t, nil)
		// 1: subdomains hide_spam=true (default), sort=domainRank
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		// 2: subdomains hide_spam=false, sort=spamScore
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		// 3: subfolder /docs hide_spam=true, sort=firstSeen
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

		page1, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			SortField: "domainRank",
		})
		if err != nil {
			t.Fatalf("ListBacklinks(default hide_spam): %v", err)
		}
		if !page1.HideSpam || page1.Mode != "one_per_domain" || page1.Status != "live" ||
			page1.Page != 1 || page1.PageSize != 50 || page1.CacheHit {
			t.Fatalf("unexpected page1 metadata: %+v", page1)
		}
		if page1.TotalCount == nil || *page1.TotalCount != 125 || !page1.HasMore {
			t.Fatalf("TotalCount/HasMore = %v/%v, want 125/true", page1.TotalCount, page1.HasMore)
		}
		if len(page1.Rows) != 3 {
			t.Fatalf("len(Rows) = %d, want 3", len(page1.Rows))
		}
		if !page1.Rows[0].Dofollow || page1.Rows[0].SpamScore == nil || *page1.Rows[0].SpamScore != 8 {
			t.Fatalf("row 0 mismatch: %+v", page1.Rows[0])
		}
		if !page1.Rows[1].IsLost || page1.Rows[1].LastSeen == nil || *page1.Rows[1].LastSeen != "2026-10-15 00:00:00 +00:00" {
			t.Fatalf("row 1 lost_date/last_seen mismatch: %+v", page1.Rows[1])
		}
		if !page1.Rows[2].IsBroken || page1.Rows[2].RelAttributes == nil || len(page1.Rows[2].RelAttributes) != 0 {
			t.Fatalf("row 2 broken/non-nil RelAttributes mismatch: %+v", page1.Rows[2])
		}

		// Equivalent snake_case sort_field hits cache (0 extra upstream calls).
		page1Cached, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			SortField: "domain_rank",
		})
		if err != nil {
			t.Fatalf("ListBacklinks(cache hit): %v", err)
		}
		if !page1Cached.CacheHit {
			t.Fatal("expected CacheHit == true for equivalent snake_case sort alias")
		}
		if len(h.srv.Calls()) != 1 {
			t.Fatalf("calls after cache hit = %d, want 1", len(h.srv.Calls()))
		}

		// hide_spam=false MUST bypass cache and omit spam pushdown.
		pageNoSpam, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			SortField: "spamScore",
			HideSpam:  boolPtr(false),
		})
		if err != nil {
			t.Fatalf("ListBacklinks(hide_spam=false): %v", err)
		}
		if pageNoSpam.CacheHit || pageNoSpam.HideSpam {
			t.Fatalf("expected CacheHit=false HideSpam=false, got %v/%v", pageNoSpam.CacheHit, pageNoSpam.HideSpam)
		}

		// Subfolder scope MUST isolate cache from subdomains and prepend 4-clause url_to filter.
		pageSub, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/docs",
			Scope:     "subfolder",
			SortField: "firstSeen",
		})
		if err != nil {
			t.Fatalf("ListBacklinks(subfolder): %v", err)
		}
		if pageSub.CacheHit || pageSub.DisplayTarget != "example.com/docs" {
			t.Fatalf("subfolder page mismatch: cacheHit=%v display=%q", pageSub.CacheHit, pageSub.DisplayTarget)
		}

		// Verify wire payloads for all 3 calls.
		calls := h.srv.Calls()
		if len(calls) != 3 {
			t.Fatalf("total calls = %d, want 3", len(calls))
		}
		body0 := decodeFirstTaskBody(t, calls[0].Body)
		rawF0 := marshalJSONNoEscape(t, body0["filters"])
		if rawF0 != `[["backlink_spam_score","<",40],"or",["backlink_spam_score","=",null]]` {
			t.Fatalf("call 0 spam pushdown = %s", rawF0)
		}
		rawOrder0, _ := json.Marshal(body0["order_by"])
		if string(rawOrder0) != `["domain_from_rank,desc"]` {
			t.Fatalf("call 0 order_by = %s, want [\"domain_from_rank,desc\"]", string(rawOrder0))
		}

		body1 := decodeFirstTaskBody(t, calls[1].Body)
		if _, hasFilters := body1["filters"]; hasFilters {
			t.Fatalf("hide_spam=false with empty filters must omit filters key, got %v", body1["filters"])
		}
		rawOrder1, _ := json.Marshal(body1["order_by"])
		if string(rawOrder1) != `["backlink_spam_score,desc"]` {
			t.Fatalf("call 1 order_by = %s, want [\"backlink_spam_score,desc\"]", string(rawOrder1))
		}

		body2 := decodeFirstTaskBody(t, calls[2].Body)
		if cnt := backlinks.CountFilterConditions(body2["filters"]); cnt != 6 {
			t.Fatalf("subfolder + hide_spam filter count = %d, want 6 (4 subfolder + 2 spam)", cnt)
		}
		rawOrder2, _ := json.Marshal(body2["order_by"])
		if string(rawOrder2) != `["first_seen,desc"]` {
			t.Fatalf("call 2 order_by = %s, want [\"first_seen,desc\"]", string(rawOrder2))
		}

		// Distinct path (/blog vs /docs) MUST isolate cache.
		h2 := newTestHarness(t, nil)
		h2.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		h2.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		if _, err := h2.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h2.projectID, Target: "https://example.com/docs", Scope: "subfolder",
		}); err != nil {
			t.Fatalf("ListBacklinks(/docs): %v", err)
		}
		resBlog, err := h2.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h2.projectID, Target: "https://example.com/blog", Scope: "subfolder",
		})
		if err != nil {
			t.Fatalf("ListBacklinks(/blog): %v", err)
		}
		if resBlog.CacheHit {
			t.Fatal("expected /blog subfolder NOT to hit /docs cache entry")
		}
		h2.srv.AssertPositiveCallBudget(t, 2)

		h.srv.AssertPositiveCallBudget(t, 3)
	})

	t.Run("ListReferringDomains rejects subfolder and pushes plural spam score filter", func(t *testing.T) {
		h := newTestHarness(t, nil)

		if _, err := h.svc.ListReferringDomains(context.Background(), backlinks.ListReferringDomainsInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/docs",
			Scope:     "subfolder",
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("subfolder ListReferringDomains err = %v, want domain.ErrValidation", err)
		}
		if len(h.srv.Calls()) != 0 || h.ledgerCount(t) != 0 {
			t.Fatalf("expected 0 calls/ledger on subfolder rejection, got calls=%d ledger=%d", len(h.srv.Calls()), h.ledgerCount(t))
		}

		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))

		res, err := h.svc.ListReferringDomains(context.Background(), backlinks.ListReferringDomainsInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("ListReferringDomains(default): %v", err)
		}
		if !res.HideSpam || res.CacheHit || len(res.Rows) != 2 || res.Rows[0].Domain != "docs.example.org" {
			t.Fatalf("unexpected referring domains response: %+v", res)
		}
		body0 := decodeFirstTaskBody(t, h.srv.Calls()[0].Body)
		rawF0 := marshalJSONNoEscape(t, body0["filters"])
		if rawF0 != `["backlinks_spam_score","<=",40]` {
			t.Fatalf("referring_domains spam filter = %s, want [\"backlinks_spam_score\",\"<=\",40]", rawF0)
		}

		// hide_spam=false isolates cache and omits spam filter.
		resNoSpam, err := h.svc.ListReferringDomains(context.Background(), backlinks.ListReferringDomainsInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			HideSpam:  boolPtr(false),
		})
		if err != nil {
			t.Fatalf("ListReferringDomains(hide_spam=false): %v", err)
		}
		if resNoSpam.CacheHit {
			t.Fatal("expected hide_spam=false not to hit hide_spam=true cache")
		}
		body1 := decodeFirstTaskBody(t, h.srv.Calls()[1].Body)
		if _, hasFilters := body1["filters"]; hasFilters {
			t.Fatalf("expected no filters when hide_spam=false, got %v", body1["filters"])
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("ListTopPages prepends 4-clause url prefix filter on subfolder", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-domain-pages-200"))

		res, err := h.svc.ListTopPages(context.Background(), backlinks.ListTopPagesInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/docs",
			Scope:     "subfolder",
		})
		if err != nil {
			t.Fatalf("ListTopPages(subfolder): %v", err)
		}
		if len(res.Rows) != 2 || res.Rows[0].URL != "https://example.com/docs/api" {
			t.Fatalf("unexpected top pages rows: %+v", res.Rows)
		}
		body := decodeFirstTaskBody(t, h.srv.Calls()[0].Body)
		rawF, _ := json.Marshal(body["filters"])
		if cnt := backlinks.CountFilterConditions(body["filters"]); cnt != 4 {
			t.Fatalf("top pages subfolder filter count = %d, want 4 (%s)", cnt, string(rawF))
		}
		if !strings.Contains(string(rawF), `"url"`) || !strings.Contains(string(rawF), `/docs`) {
			t.Fatalf("expected 4-clause url filter, got %s", string(rawF))
		}
		h.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("GetHistory rejects subfolder exact_url and invalid date ranges", func(t *testing.T) {
		h := newTestHarness(t, nil)

		badCases := []backlinks.HistoryInput{
			{ProjectID: h.projectID, Target: "https://example.com/docs", Scope: "subfolder"},
			{ProjectID: h.projectID, Target: "https://example.com/docs", Scope: "exact_url"},
			{ProjectID: h.projectID, Target: "example.com", Scope: "subdomains", DateFrom: "2026-11-28", DateTo: "2026-10-01"},
			{ProjectID: h.projectID, Target: "example.com", Scope: "domain", DateFrom: "not-a-date", DateTo: "2026-11-28"},
		}
		for i, in := range badCases {
			if _, err := h.svc.GetHistory(context.Background(), in); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("case %d: err = %v, want domain.ErrValidation", i, err)
			}
		}
		if len(h.srv.Calls()) != 0 {
			t.Fatalf("expected 0 upstream calls on invalid GetHistory inputs, got %d", len(h.srv.Calls()))
		}

		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		hist, err := h.svc.GetHistory(context.Background(), backlinks.HistoryInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			DateFrom:  "2026-10-01",
			DateTo:    "2026-11-28",
		})
		if err != nil {
			t.Fatalf("GetHistory(valid): %v", err)
		}
		if hist.CacheHit || len(hist.Rows) != 2 || hist.DateFrom != "2026-10-01" || hist.DateTo != "2026-11-28" {
			t.Fatalf("unexpected GetHistory result: %+v", hist)
		}
		if hist.Rows[0].NewReferringDomains == nil || *hist.Rows[0].NewReferringDomains != 18 ||
			hist.Rows[1].NewReferringDomains == nil || *hist.Rows[1].NewReferringDomains != 21 {
			t.Fatalf("history typo coalescing mismatch: %+v", hist.Rows)
		}
		h.srv.AssertPositiveCallBudget(t, 1)
	})
}

func TestService_GetBacklinksOverview_ParallelAndSubfolderScopeNote(t *testing.T) {
	t.Run("subdomains runs parallel summary+referring_domains honors max_cost_usd and charges 0 for cached leg", func(t *testing.T) {
		h := newTestHarness(t, nil)

		// Pre-flight CheckBudget rejects when max_cost_usd is below combined uncached upper bound.
		// Uncached subdomains overview = summary (0.024036) + 1yr history (0.024 + 366*0.000036 = 0.037176)
		// + top-100 referring domains (0.024 + 100*0.000036 = 0.027600) = 0.088812.
		lowCapCtx := external.WithMaxCostUSD(context.Background(), 0.05)
		if _, err := h.svc.GetBacklinksOverview(lowCapCtx, backlinks.OverviewCompositeInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		}); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("low max_cost_usd err = %v, want domain.ErrBudgetExceeded", err)
		}
		if len(h.srv.Calls()) != 0 || h.ledgerCount(t) != 0 {
			t.Fatalf("expected 0 calls/ledger on pre-flight rejection, got calls=%d ledger=%d", len(h.srv.Calls()), h.ledgerCount(t))
		}

		// Warm ONLY GetSummary cache first (summary + history).
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		if _, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		}); err != nil {
			t.Fatalf("warm GetSummary: %v", err)
		}

		// EstimateOnly with summary cached and referring_domains uncached => ONLY referring_domains cost ($0.027600).
		_, estErr := h.svc.GetBacklinksOverview(external.WithEstimateOnly(context.Background(), true), backlinks.OverviewCompositeInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		var eoErr *external.EstimateOnlyError
		if !errors.As(estErr, &eoErr) {
			t.Fatalf("err = %v, want *external.EstimateOnlyError", estErr)
		}
		assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, 0.027600)

		// Now call GetBacklinksOverview with max_cost_usd = 0.03 (above $0.0276, below uncached $0.0888):
		// succeeds because cached overview leg costs $0.00 and only top-100 referring_domains hits upstream!
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
		comp, err := h.svc.GetBacklinksOverview(external.WithMaxCostUSD(context.Background(), 0.03), backlinks.OverviewCompositeInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("GetBacklinksOverview(one cached leg): %v", err)
		}
		if comp.Target != "example.com" || comp.Scope != backlinks.ScopeSubdomains || comp.ScopeNote != nil {
			t.Fatalf("unexpected composite header: target=%q scope=%q scopeNote=%v", comp.Target, comp.Scope, comp.ScopeNote)
		}
		if !comp.Overview.CacheHit {
			t.Fatal("expected Overview.CacheHit == true")
		}
		if comp.ReferringDomains == nil || comp.ReferringDomains.CacheHit || comp.ReferringDomains.PageSize != 100 || len(comp.ReferringDomains.Rows) != 2 {
			t.Fatalf("unexpected ReferringDomains: %+v", comp.ReferringDomains)
		}

		// Verify referring_domains/live call requested limit=100, order_by=["backlinks,desc"].
		lastCall := h.srv.Calls()[len(h.srv.Calls())-1]
		if lastCall.Path != "/v3/backlinks/referring_domains/live" {
			t.Fatalf("last call path = %q, want /v3/backlinks/referring_domains/live", lastCall.Path)
		}
		rdBody := decodeFirstTaskBody(t, lastCall.Body)
		if rdBody["limit"] != float64(100) {
			t.Fatalf("referring_domains limit = %v, want 100", rdBody["limit"])
		}

		// Full uncached parallel call on a fresh target hits summary + history + referring_domains.
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-referring-domains-200"))
		freshComp, err := h.svc.GetBacklinksOverview(context.Background(), backlinks.OverviewCompositeInput{
			ProjectID: h.projectID,
			Target:    "example.org",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("GetBacklinksOverview(fresh): %v", err)
		}
		if freshComp.Overview.CacheHit || freshComp.ReferringDomains == nil || freshComp.ReferringDomains.CacheHit {
			t.Fatalf("expected both legs fresh, got overviewCache=%v rd=%+v", freshComp.Overview.CacheHit, freshComp.ReferringDomains)
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("subfolder skips referring_domains and returns non-empty ScopeNote", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
		h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))

		comp, err := h.svc.GetBacklinksOverview(context.Background(), backlinks.OverviewCompositeInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/docs",
			Scope:     "subfolder",
		})
		if err != nil {
			t.Fatalf("GetBacklinksOverview(subfolder): %v", err)
		}
		if comp.ReferringDomains != nil {
			t.Fatalf("expected ReferringDomains == nil on subfolder, got %+v", comp.ReferringDomains)
		}
		if comp.ScopeNote == nil || strings.TrimSpace(*comp.ScopeNote) == "" {
			t.Fatalf("expected non-empty ScopeNote on subfolder, got %v", comp.ScopeNote)
		}
		for _, c := range h.srv.Calls() {
			if c.Path == "/v3/backlinks/referring_domains/live" {
				t.Fatal("subfolder overview must NEVER call referring_domains/live")
			}
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})
}

func TestService_EstimateOnly_ZeroEgressZeroSnapshotsAndCacheHitZero(t *testing.T) {
	h := newTestHarness(t, nil)
	estCtx := external.WithEstimateOnly(context.Background(), true)

	// 1. Subfolder overview cache miss => exact $0.048072, 0 calls, 0 ledger, 0 snapshots.
	_, err := h.svc.GetSummary(estCtx, backlinks.SummaryInput{
		ProjectID: h.projectID,
		Target:    "https://example.com/docs",
		Scope:     "subfolder",
	})
	var eoErr *external.EstimateOnlyError
	if !errors.As(err, &eoErr) {
		t.Fatalf("subfolder EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, 0.048072)

	// 2. GetSummary(SaveSnapshot: true) cache miss => summary + 1yr history, 0 calls, 0 ledger, 0 snapshots.
	wantSumHistUSD := 0.024036 + (0.024 + 366*0.000036) // 2025-11-28 .. 2026-11-28 inclusive = 366 days
	_, err = h.svc.GetSummary(estCtx, backlinks.SummaryInput{
		ProjectID:    h.projectID,
		Target:       "example.com",
		Scope:        "subdomains",
		SaveSnapshot: true,
	})
	if !errors.As(err, &eoErr) {
		t.Fatalf("GetSummary(SaveSnapshot) EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, wantSumHistUSD)

	// 3. CaptureSnapshot cache miss => same upper bound, 0 calls, 0 ledger, 0 snapshots.
	_, err = h.svc.CaptureSnapshot(estCtx, backlinks.CaptureSnapshotInput{
		ProjectID: h.projectID,
		Target:    "example.com",
		Scope:     "subdomains",
	})
	if !errors.As(err, &eoErr) {
		t.Fatalf("CaptureSnapshot EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, wantSumHistUSD)

	if len(h.srv.Calls()) != 0 || h.ledgerCount(t) != 0 || h.snapshotCount(t) != 0 {
		t.Fatalf("EstimateOnly cache misses must do 0 egress/ledger/snapshots, got calls=%d ledger=%d snaps=%d",
			len(h.srv.Calls()), h.ledgerCount(t), h.snapshotCount(t))
	}

	// Populate cache with a normal GetSummary (SaveSnapshot: false).
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
	if _, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
		ProjectID: h.projectID,
		Target:    "example.com",
		Scope:     "subdomains",
	}); err != nil {
		t.Fatalf("populate cache: %v", err)
	}
	callsBefore := len(h.srv.Calls())
	ledgerBefore := h.ledgerCount(t)

	// 4. Cache hit + EstimateOnly on GetSummary(SaveSnapshot: true) => EstimatedUSD == 0, 0 egress, 0 snapshots!
	_, err = h.svc.GetSummary(estCtx, backlinks.SummaryInput{
		ProjectID:    h.projectID,
		Target:       "example.com",
		Scope:        "subdomains",
		SaveSnapshot: true,
	})
	if !errors.As(err, &eoErr) {
		t.Fatalf("cached GetSummary EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, 0)

	// 5. Cache hit + EstimateOnly on CaptureSnapshot => EstimatedUSD == 0, 0 egress, 0 snapshots!
	_, err = h.svc.CaptureSnapshot(estCtx, backlinks.CaptureSnapshotInput{
		ProjectID: h.projectID,
		Target:    "example.com",
		Scope:     "subdomains",
	})
	if !errors.As(err, &eoErr) {
		t.Fatalf("cached CaptureSnapshot EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, 0)

	if len(h.srv.Calls()) != callsBefore || h.ledgerCount(t) != ledgerBefore || h.snapshotCount(t) != 0 {
		t.Fatalf("EstimateOnly cache hit mutated state: calls=%d/%d ledger=%d/%d snaps=%d",
			len(h.srv.Calls()), callsBefore, h.ledgerCount(t), ledgerBefore, h.snapshotCount(t))
	}

	// 6. ListBacklinks cache hit + EstimateOnly => EstimatedUSD == 0, 0 extra calls.
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-rows-200"))
	if _, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
		ProjectID: h.projectID,
		Target:    "example.com",
		Scope:     "subdomains",
	}); err != nil {
		t.Fatalf("warm ListBacklinks cache: %v", err)
	}
	callsAfterRows := len(h.srv.Calls())
	_, err = h.svc.ListBacklinks(estCtx, backlinks.ListBacklinksInput{
		ProjectID: h.projectID,
		Target:    "example.com",
		Scope:     "subdomains",
	})
	if !errors.As(err, &eoErr) {
		t.Fatalf("cached ListBacklinks EstimateOnly err = %v, want *external.EstimateOnlyError", err)
	}
	assertApproxUSD(t, eoErr.Estimate.EstimatedUSD, 0)
	if len(h.srv.Calls()) != callsAfterRows {
		t.Fatalf("cached ListBacklinks EstimateOnly made unexpected upstream call")
	}

	h.srv.AssertPositiveCallBudget(t, 1)
}

func TestService_CaptureSnapshot_RejectsSubfolderAndExactURLBeforeBilling(t *testing.T) {
	h := newTestHarness(t, nil)

	// Reject subfolder and exact_url on both CaptureSnapshot and GetSummary(SaveSnapshot: true) BEFORE billing.
	for _, sc := range []string{"subfolder", "exact_url"} {
		if _, err := h.svc.CaptureSnapshot(context.Background(), backlinks.CaptureSnapshotInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/docs",
			Scope:     sc,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("CaptureSnapshot(%s) err = %v, want domain.ErrValidation", sc, err)
		}
		if _, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID:    h.projectID,
			Target:       "https://example.com/docs",
			Scope:        sc,
			SaveSnapshot: true,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetSummary(SaveSnapshot=true, %s) err = %v, want domain.ErrValidation", sc, err)
		}
	}
	if len(h.srv.Calls()) != 0 || h.ledgerCount(t) != 0 || h.snapshotCount(t) != 0 {
		t.Fatalf("rejected scopes must not call upstream or bill: calls=%d ledger=%d snaps=%d",
			len(h.srv.Calls()), h.ledgerCount(t), h.snapshotCount(t))
	}

	// CaptureSnapshot succeeds on subdomains and normalizes Domain to host.
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
	snap1, err := h.svc.CaptureSnapshot(context.Background(), backlinks.CaptureSnapshotInput{
		ProjectID: h.projectID,
		Target:    "https://www.Example.com/",
		Scope:     "subdomains",
	})
	if err != nil {
		t.Fatalf("CaptureSnapshot(subdomains): %v", err)
	}
	if snap1.ID == uuid.Nil || snap1.Domain != "example.com" ||
		snap1.Rank == nil || *snap1.Rank != 68 ||
		snap1.Backlinks == nil || *snap1.Backlinks != 14820 ||
		snap1.ReferringDomains == nil || *snap1.ReferringDomains != 612 ||
		snap1.BrokenBacklinks == nil || *snap1.BrokenBacklinks != 42 ||
		snap1.NewBacklinks == nil || *snap1.NewBacklinks != 310 ||
		snap1.LostBacklinks == nil || *snap1.LostBacklinks != 85 ||
		snap1.NewReferringDomains == nil || *snap1.NewReferringDomains != 24 ||
		snap1.LostReferringDomains == nil || *snap1.LostReferringDomains != 7 {
		t.Fatalf("captured snapshot mismatch: %+v", snap1)
	}

	// GetSummary(SaveSnapshot: true) succeeds on domain scope and sets SnapshotID.
	h.clk.Advance(time.Minute)
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-summary-200"))
	h.srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "backlinks-history-200"))
	sumRes, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
		ProjectID:    h.projectID,
		Target:       "blog.example.com",
		Scope:        "domain",
		SaveSnapshot: true,
	})
	if err != nil {
		t.Fatalf("GetSummary(domain, SaveSnapshot=true): %v", err)
	}
	if sumRes.SnapshotID == nil || *sumRes.SnapshotID == uuid.Nil {
		t.Fatalf("expected non-nil SnapshotID, got %v", sumRes.SnapshotID)
	}

	// ListSnapshots reads stored snapshots at $0 cost and normalizes domain filter to host.
	callsBefore := len(h.srv.Calls())
	ledgerBefore := h.ledgerCount(t)

	allSnaps, err := h.svc.ListSnapshots(context.Background(), h.projectID, "", 100)
	if err != nil {
		t.Fatalf("ListSnapshots(all): %v", err)
	}
	if len(allSnaps) != 2 {
		t.Fatalf("len(allSnaps) = %d, want 2", len(allSnaps))
	}
	if allSnaps[0].ID != *sumRes.SnapshotID || allSnaps[1].ID != snap1.ID {
		t.Fatalf("expected newest-first order, got %s then %s", allSnaps[0].ID, allSnaps[1].ID)
	}

	filteredSnaps, err := h.svc.ListSnapshots(context.Background(), h.projectID, "https://www.Example.com/", 100)
	if err != nil {
		t.Fatalf("ListSnapshots(filtered): %v", err)
	}
	if len(filteredSnaps) != 1 || filteredSnaps[0].ID != snap1.ID {
		t.Fatalf("filtered snapshots mismatch: %+v", filteredSnaps)
	}
	if len(h.srv.Calls()) != callsBefore || h.ledgerCount(t) != ledgerBefore {
		t.Fatalf("ListSnapshots must incur 0 calls and 0 ledger rows")
	}
	h.srv.AssertPositiveCallBudget(t, 2)
}

func TestService_DecodeEdgeCases_NullResultsFloatIntsAndFieldCoalescing(t *testing.T) {
	t.Run("summary result empty array and result null decode as HasData false with nil pointers", func(t *testing.T) {
		h := newTestHarness(t, nil)

		h.srv.Enqueue(mustInlineCassette(t, "summary-empty", http.MethodPost, "/v3/backlinks/summary/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024036,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "empty-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024036,
				"result_count":   0,
				"result":         []any{},
			}},
		}))
		resEmpty, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/empty",
			Scope:     "exact_url",
		})
		if err != nil {
			t.Fatalf("GetSummary(result: []): %v", err)
		}
		if resEmpty.HasData || resEmpty.Summary.Rank != nil || resEmpty.Summary.Backlinks != nil ||
			resEmpty.Summary.ReferringDomains != nil || resEmpty.Summary.SpamScore != nil {
			t.Fatalf("expected HasData=false and nil pointers for result:[], got %+v", resEmpty)
		}

		h.srv.Enqueue(mustInlineCassette(t, "summary-null", http.MethodPost, "/v3/backlinks/summary/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024036,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "null-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024036,
				"result_count":   1,
				"result":         []any{nil},
			}},
		}))
		resNull, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/null",
			Scope:     "exact_url",
		})
		if err != nil {
			t.Fatalf("GetSummary(result: [null]): %v", err)
		}
		if resNull.HasData || resNull.Summary.Rank != nil || resNull.Summary.Backlinks != nil ||
			resNull.Summary.ReferringDomains != nil || resNull.Summary.SpamScore != nil {
			t.Fatalf("expected HasData=false and nil pointers for result:[null], got %+v", resNull)
		}
		h.srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("float JSON integers and backlinks field coalescing decode cleanly", func(t *testing.T) {
		h := newTestHarness(t, nil)

		h.srv.Enqueue(mustInlineCassette(t, "summary-floats", http.MethodPost, "/v3/backlinks/summary/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024036,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "floats-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024036,
				"result_count":   1,
				"result": []map[string]any{{
					"target":                 "https://example.com/float",
					"rank":                   42.0,
					"backlinks":              150.0,
					"referring_domains":      19.0,
					"backlinks_spam_score":   11.0,
					"new_reffering_domains":  3.0,
					"lost_reffering_domains": 1.0,
					"referring_links_tld":    map[string]any{"com": 12.0, "org": 7.0},
				}},
			}},
		}))
		sumRes, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
			ProjectID: h.projectID,
			Target:    "https://example.com/float",
			Scope:     "exact_url",
		})
		if err != nil {
			t.Fatalf("GetSummary(floats): %v", err)
		}
		if !sumRes.HasData ||
			sumRes.Summary.Rank == nil || *sumRes.Summary.Rank != 42 ||
			sumRes.Summary.Backlinks == nil || *sumRes.Summary.Backlinks != 150 ||
			sumRes.Summary.ReferringDomains == nil || *sumRes.Summary.ReferringDomains != 19 ||
			sumRes.Summary.SpamScore == nil || *sumRes.Summary.SpamScore != 11 ||
			sumRes.Summary.NewReferringDomains == nil || *sumRes.Summary.NewReferringDomains != 3 ||
			sumRes.Summary.LostReferringDomains == nil || *sumRes.Summary.LostReferringDomains != 1 ||
			sumRes.Summary.ReferringLinksTLD["com"] != 12 {
			t.Fatalf("float JSON summary decode mismatch: %+v", sumRes.Summary)
		}

		// Backlinks rows: float ints, plural backlinks_spam_score fallback, attributes fallback,
		// lost_date -> is_lost=true & last_seen fallback, and null rel_attributes -> non-nil [].
		h.srv.Enqueue(mustInlineCassette(t, "rows-coalesce", http.MethodPost, "/v3/backlinks/backlinks/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024072,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "rows-edge-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024072,
				"result_count":   1,
				"result": []map[string]any{{
					"total_count": 2.0,
					"items_count": 2,
					"items": []map[string]any{
						{
							"domain_from":          "docs.example.org",
							"url_from":             "https://docs.example.org/p1",
							"url_to":               "https://example.com/float",
							"domain_from_rank":     55.0,
							"rank":                 41.0,
							"backlinks_spam_score": 17.0,
							"dofollow":             false,
							"attributes":           []string{"sponsored", "nofollow"},
							"lost_date":            "2026-10-20 00:00:00 +00:00",
						},
						{
							"domain_from":    "news.example.net",
							"url_from":       "https://news.example.net/p2",
							"url_to":         "https://example.com/float",
							"rank":           33.0,
							"dofollow":       true,
							"rel_attributes": nil,
							"last_visited":   "2026-11-25 00:00:00 +00:00",
						},
					},
				}},
			}},
		}))

		rowsPage, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
		})
		if err != nil {
			t.Fatalf("ListBacklinks(coalesce): %v", err)
		}
		if rowsPage.TotalCount == nil || *rowsPage.TotalCount != 2 || len(rowsPage.Rows) != 2 {
			t.Fatalf("unexpected rowsPage counts: total=%v len=%d", rowsPage.TotalCount, len(rowsPage.Rows))
		}
		r0 := rowsPage.Rows[0]
		if r0.DomainFromRank == nil || *r0.DomainFromRank != 55 ||
			r0.Rank == nil || *r0.Rank != 41 ||
			r0.SpamScore == nil || *r0.SpamScore != 17 ||
			!r0.IsLost ||
			r0.LastSeen == nil || *r0.LastSeen != "2026-10-20 00:00:00 +00:00" ||
			len(r0.RelAttributes) != 2 || r0.RelAttributes[0] != "sponsored" {
			t.Fatalf("row 0 coalescing mismatch: %+v", r0)
		}
		r1 := rowsPage.Rows[1]
		if r1.RelAttributes == nil || len(r1.RelAttributes) != 0 ||
			r1.IsLost ||
			r1.LastSeen == nil || *r1.LastSeen != "2026-11-25 00:00:00 +00:00" {
			t.Fatalf("row 1 fallback mismatch: %+v", r1)
		}
		rawJSON, err := json.Marshal(r1)
		if err != nil {
			t.Fatalf("marshal row 1: %v", err)
		}
		if !strings.Contains(string(rawJSON), `"rel_attributes":[]`) {
			t.Fatalf("expected non-nil empty JSON array for rel_attributes, got %s", string(rawJSON))
		}
		h.srv.AssertPositiveCallBudget(t, 1)
	})
}

func TestService_EmptyPageHasMoreFalse(t *testing.T) {
	t.Run("ListBacklinks empty items with positive total_count returns HasMore false", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(mustInlineCassette(t, "rows-empty-page", http.MethodPost, "/v3/backlinks/backlinks/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "rows-empty-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024,
				"result_count":   1,
				"result": []map[string]any{{
					"total_count": 500,
					"items_count": 0,
					"items":       []any{},
				}},
			}},
		}))

		page, err := h.svc.ListBacklinks(context.Background(), backlinks.ListBacklinksInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			Page:      2,
			PageSize:  50,
		})
		if err != nil {
			t.Fatalf("ListBacklinks(empty page): %v", err)
		}
		if len(page.Rows) != 0 {
			t.Fatalf("len(page.Rows) = %d, want 0", len(page.Rows))
		}
		if page.TotalCount == nil || *page.TotalCount != 500 {
			t.Fatalf("page.TotalCount = %v, want 500", page.TotalCount)
		}
		if page.HasMore {
			t.Fatalf("page.HasMore = true on empty page (offset=50, rows=0, total_count=500), want false")
		}
		h.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("ListReferringDomains empty items with positive total_count returns HasMore false", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(mustInlineCassette(t, "domains-empty-page", http.MethodPost, "/v3/backlinks/referring_domains/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "domains-empty-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024,
				"result_count":   1,
				"result": []map[string]any{{
					"total_count": 250,
					"items_count": 0,
					"items":       []any{},
				}},
			}},
		}))

		page, err := h.svc.ListReferringDomains(context.Background(), backlinks.ListReferringDomainsInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			Page:      1,
			PageSize:  50,
		})
		if err != nil {
			t.Fatalf("ListReferringDomains(empty page): %v", err)
		}
		if len(page.Rows) != 0 || page.HasMore {
			t.Fatalf("ListReferringDomains empty page: len=%d HasMore=%v, want len=0 HasMore=false", len(page.Rows), page.HasMore)
		}
		h.srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("ListTopPages empty items with positive total_count returns HasMore false", func(t *testing.T) {
		h := newTestHarness(t, nil)
		h.srv.Enqueue(mustInlineCassette(t, "pages-empty-page", http.MethodPost, "/v3/backlinks/domain_pages_summary/live", http.StatusOK, map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024,
			"tasks_count":    1,
			"tasks_error":    0,
			"tasks": []map[string]any{{
				"id":             "pages-empty-1",
				"status_code":    20000,
				"status_message": "Ok.",
				"cost":           0.024,
				"result_count":   1,
				"result": []map[string]any{{
					"total_count": 100,
					"items_count": 0,
					"items":       []any{},
				}},
			}},
		}))

		page, err := h.svc.ListTopPages(context.Background(), backlinks.ListTopPagesInput{
			ProjectID: h.projectID,
			Target:    "example.com",
			Scope:     "subdomains",
			Page:      1,
			PageSize:  50,
		})
		if err != nil {
			t.Fatalf("ListTopPages(empty page): %v", err)
		}
		if len(page.Rows) != 0 || page.HasMore {
			t.Fatalf("ListTopPages empty page: len=%d HasMore=%v, want len=0 HasMore=false", len(page.Rows), page.HasMore)
		}
		h.srv.AssertPositiveCallBudget(t, 1)
	})
}

func TestService_FlexIntRejects64BitFloatOverflow(t *testing.T) {
	h := newTestHarness(t, nil)
	h.srv.Enqueue(mustInlineCassette(t, "summary-rank-overflow", http.MethodPost, "/v3/backlinks/summary/live", http.StatusOK, map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           0.024036,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]any{{
			"id":             "overflow-1",
			"status_code":    20000,
			"status_message": "Ok.",
			"cost":           0.024036,
			"result_count":   1,
			"result": []map[string]any{{
				"target": "https://example.com/overflow",
				"rank":   json.RawMessage("9223372036854775808.0"),
			}},
		}},
	}))

	res, err := h.svc.GetSummary(context.Background(), backlinks.SummaryInput{
		ProjectID: h.projectID,
		Target:    "https://example.com/overflow",
		Scope:     "exact_url",
	})
	if err == nil {
		rankVal := 0
		if res.Summary.Rank != nil {
			rankVal = *res.Summary.Rank
		}
		t.Fatalf("expected decode error for rank=9223372036854775808.0, got nil error with rank=%d (math.MinInt=%d)", rankVal, math.MinInt)
	}
	if !strings.Contains(err.Error(), "out of int range") {
		t.Fatalf("unexpected error for rank overflow: %v", err)
	}
	h.srv.AssertPositiveCallBudget(t, 1)
}
