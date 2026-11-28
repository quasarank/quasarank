package audit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// --- Shared Lighthouse test fixtures ---

// lhFixtureOpts tunes the synthetic Lighthouse report (LHR) returned by fake backends.
type lhFixtureOpts struct {
	// inpKey selects which INP-family audit carries numericValue; "" omits all of them.
	inpKey string
	inpMs  float64
}

// lhFixtureReport returns a compact but structurally faithful LHR JSON document.
//
// Category scores: performance 0.42, accessibility 0.88, best-practices 0.95, seo 0.90.
// Failing audits (raw score < 0.9, scoring display modes, not diagnostic keys):
//   - render-blocking-resources (performance, 0.45, 600 ms savings)  -> critical
//   - uses-text-compression     (performance, 0.895, 60000 B savings) -> warning (rounds to 90)
//   - image-alt                 (accessibility, 0, binary)            -> critical
//
// Excluded: numeric metrics, informative diagnostics, diagnostic keys, notApplicable, manual.
func lhFixtureReport(t *testing.T, opts lhFixtureOpts) []byte {
	t.Helper()
	audits := map[string]any{
		"largest-contentful-paint": map[string]any{"title": "Largest Contentful Paint", "score": 0.5, "scoreDisplayMode": "numeric", "numericValue": 2450.5, "displayValue": "2.5 s"},
		"cumulative-layout-shift":  map[string]any{"title": "Cumulative Layout Shift", "score": 0.7, "scoreDisplayMode": "numeric", "numericValue": 0.12},
		"server-response-time":     map[string]any{"title": "Server response time", "score": 1, "scoreDisplayMode": "metricSavings", "numericValue": 320},
		"render-blocking-resources": map[string]any{
			"title": "Eliminate render-blocking resources", "description": "Resources are blocking the first paint.",
			"score": 0.45, "scoreDisplayMode": "metricSavings", "displayValue": "Potential savings of 600 ms",
			"details": map[string]any{
				"overallSavingsMs": 600,
				"items":            []any{map[string]any{"url": "https://cdn.example.com/app.css", "wastedMs": 600, "totalBytes": 12000, "ignored": "x"}},
			},
		},
		"uses-text-compression": map[string]any{
			"title": "Enable text compression", "score": 0.895, "scoreDisplayMode": "metricSavings",
			"details": map[string]any{"overallSavingsBytes": 60000, "items": []any{}},
		},
		"unused-javascript": map[string]any{"title": "Reduce unused JavaScript", "score": 0.95, "scoreDisplayMode": "metricSavings"},
		"diagnostics":       map[string]any{"title": "Diagnostics", "score": nil, "scoreDisplayMode": "informative"},
		"network-requests":  map[string]any{"title": "Network Requests", "score": 0, "scoreDisplayMode": "binary"},
		"image-alt": map[string]any{
			"title": "Image elements do not have [alt] attributes", "score": 0, "scoreDisplayMode": "binary",
			"details": map[string]any{"items": map[string]any{"nodeLabel": "hero", "snippet": "<img src=\"hero.png\">"}},
		},
		"color-contrast":    map[string]any{"title": "Contrast", "score": nil, "scoreDisplayMode": "notApplicable"},
		"errors-in-console": map[string]any{"title": "No browser errors", "score": 1, "scoreDisplayMode": "binary"},
		"document-title":    map[string]any{"title": "Document has a title", "score": 1, "scoreDisplayMode": "binary"},
		"meta-description":  map[string]any{"title": "Meta description", "score": 0, "scoreDisplayMode": "manual"},
	}
	if opts.inpKey != "" {
		audits[opts.inpKey] = map[string]any{"title": "INP", "score": 0.9, "scoreDisplayMode": "numeric", "numericValue": opts.inpMs}
	}
	refs := func(ids ...string) []any {
		out := make([]any, 0, len(ids))
		for _, id := range ids {
			out = append(out, map[string]any{"id": id})
		}
		return out
	}
	doc := map[string]any{
		"lighthouseVersion": "12.0.0",
		"requestedUrl":      "https://example.com/",
		"categories": map[string]any{
			"performance": map[string]any{"score": 0.42, "auditRefs": refs(
				"largest-contentful-paint", "cumulative-layout-shift", "server-response-time",
				"render-blocking-resources", "uses-text-compression", "unused-javascript", "diagnostics", "network-requests",
			)},
			"accessibility":  map[string]any{"score": 0.88, "auditRefs": refs("image-alt", "color-contrast")},
			"best-practices": map[string]any{"score": 0.95, "auditRefs": refs("errors-in-console")},
			"seo":            map[string]any{"score": 0.9, "auditRefs": refs("document-title", "meta-description")},
		},
		"audits": audits,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal LHR fixture: %v", err)
	}
	return raw
}

// memStepRecorder executes each step inline while recording (stepKey, isPaid) pairs.
type memStepRecorder struct {
	mu   sync.Mutex
	paid map[string]bool
}

func (m *memStepRecorder) record(ctx context.Context, stepKey string, isPaid bool, fn func(context.Context) (json.RawMessage, error)) (json.RawMessage, bool, error) {
	m.mu.Lock()
	if m.paid == nil {
		m.paid = map[string]bool{}
	}
	m.paid[stepKey] = isPaid
	m.mu.Unlock()
	out, err := fn(ctx)
	return out, false, err
}

func (m *memStepRecorder) paidCount() (paid, unpaid int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.paid {
		if p {
			paid++
		} else {
			unpaid++
		}
	}
	return paid, unpaid
}

// createLHTestAudit creates a running audit and inserts 2xx "ok" audit_pages rows at depth 1.
func createLHTestAudit(t *testing.T, pool *pgxpool.Pool, repo *postgres.AuditRepository, startURL string, pageURLs []string) (uuid.UUID, domain.Audit, []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	projID := createIntegProject(t, pool, "Lighthouse Runner", "lh-runner.test")
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  startURL,
		Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "auto"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob: %v", err)
	}
	ids := make([]string, 0, len(pageURLs))
	for i, u := range pageURLs {
		id := domain.DeterministicAuditRowID(audit.ID.String(), u)
		depth := 1
		if i == 0 {
			depth = 0
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.audit_pages (id, audit_id, url, status_code, fetch_class, crawl_depth)
			VALUES ($1, $2, $3, 200, 'ok', $4)
		`, id, audit.ID, u, depth); err != nil {
			t.Fatalf("insert audit page %s: %v", u, err)
		}
		ids = append(ids, id)
	}
	return projID, audit, ids
}

func derefFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func fakeLookPath(available map[string]bool) func(string) (string, error) {
	return func(name string) (string, error) {
		if available[name] {
			if strings.HasPrefix(name, "/") {
				return name, nil
			}
			return "/usr/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}
}

func publicLookup(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
}

// --- Test 1: deterministic sample selection (Spec §4.1) ---

func TestSelectLighthouseSample_StartURLPriority_TrailingSlashFallback_AndTemplateCap(t *testing.T) {
	ok := func(u string) domain.LighthouseCandidatePage {
		return domain.LighthouseCandidatePage{ID: "id:" + u, URL: u, StatusCode: 200, FetchClass: domain.FetchClassOK}
	}
	urlsOf := func(pages []domain.LighthouseCandidatePage) []string {
		out := make([]string, 0, len(pages))
		for _, p := range pages {
			out = append(out, p.URL)
		}
		return out
	}

	pages := []domain.LighthouseCandidatePage{
		{ID: "blocked", URL: "https://example.com/blocked", StatusCode: 200, FetchClass: domain.FetchClassBlocked},
		{ID: "missing", URL: "https://example.com/missing", StatusCode: 404, FetchClass: domain.FetchClassOK},
		{ID: "redirect", URL: "https://example.com/moved", StatusCode: 301, FetchClass: domain.FetchClassOK},
		ok("https://example.com/products/123"),
		ok("https://example.com/products/456"),
		ok("https://example.com/items/550e8400-e29b-41d4-a716-446655440000"),
		ok("https://example.com/items/6ba7b810-9dad-11d1-80b4-00c04fd430c8"),
		ok("https://example.com/"),
		ok("https://example.com/events/2026-11-25"),
		ok("https://example.com/events/2026-11-26"),
		ok("https://example.com/blog/how-to-audit-seo"),
		ok("https://example.com/blog/best-crawl-budget-tips"),
		ok("https://example.com/my-account"),
		ok("https://example.com/about-us"),
	}

	t.Run("strategy none returns empty", func(t *testing.T) {
		if got := SelectLighthouseSample(pages, "https://example.com/", "none"); len(got) != 0 {
			t.Fatalf("SelectLighthouseSample(none) = %v, want []", urlsOf(got))
		}
	})

	t.Run("start URL first, dynamic templates collapse, 2-word statics stay literal", func(t *testing.T) {
		got := urlsOf(SelectLighthouseSample(pages, "https://www.example.com", "auto"))
		want := []string{
			"https://example.com/",
			"https://example.com/products/123",
			"https://example.com/items/550e8400-e29b-41d4-a716-446655440000",
			"https://example.com/events/2026-11-25",
			"https://example.com/blog/how-to-audit-seo",
			"https://example.com/my-account",
			"https://example.com/about-us",
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("sample =\n  %v\nwant\n  %v", got, want)
		}
	})

	t.Run("trailing slash fallback and exact match preference", func(t *testing.T) {
		withDocs := append([]domain.LighthouseCandidatePage{}, pages...)
		withDocs = append(withDocs, ok("https://example.com/docs"))
		got := urlsOf(SelectLighthouseSample(withDocs, "https://example.com/docs/", "auto"))
		if len(got) == 0 || got[0] != "https://example.com/docs" {
			t.Fatalf("sample[0] = %v, want /docs via trailing-slash fallback", got)
		}

		exact := append([]domain.LighthouseCandidatePage{ok("https://example.com/docs")}, ok("https://example.com/docs/"))
		got = urlsOf(SelectLighthouseSample(exact, "https://example.com/docs/", "auto"))
		if strings.Join(got, ",") != "https://example.com/docs/" {
			t.Fatalf("sample = %v, want exact /docs/ only (same /docs template)", got)
		}

		// The root path never strips its slash: /docs must not satisfy a "/" start URL.
		got = urlsOf(SelectLighthouseSample([]domain.LighthouseCandidatePage{ok("https://example.com/docs")}, "https://example.com/", "auto"))
		if strings.Join(got, ",") != "https://example.com/docs" {
			t.Fatalf("sample = %v, want only /docs as a regular template", got)
		}
	})

	t.Run("capped at 10 pages (20 runs)", func(t *testing.T) {
		many := append([]domain.LighthouseCandidatePage{}, pages...)
		for _, seg := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta"} {
			many = append(many, ok("https://example.com/"+seg))
		}
		got := SelectLighthouseSample(many, "https://example.com/", "auto")
		if len(got) != MaxLighthouseSamplePages {
			t.Fatalf("len(sample) = %d, want %d", len(got), MaxLighthouseSamplePages)
		}
		if got[0].URL != "https://example.com/" {
			t.Fatalf("sample[0] = %q, want start URL", got[0].URL)
		}
		// 7 templates from the base pool, then alpha, beta, gamma; delta..zeta exceed the cap.
		if gotURLs := urlsOf(got); gotURLs[9] != "https://example.com/gamma" {
			t.Fatalf("sample[9] = %q, want https://example.com/gamma (deterministic order)", gotURLs[9])
		}
	})
}

// --- Test 2: 3-tier fallback, wave concurrency, PSI key scrubbing (Gate G5 / Review Focus #2) ---

func TestLighthouseRunner_ThreeTierFallback_WaveConcurrency_AndQueryKeyScrubbing(t *testing.T) {
	pool := openAuditIntegPool(t)
	repo := postgres.NewAuditRepository(pool)

	t.Run("provider priority follows configuration", func(t *testing.T) {
		var cfg atomic.Pointer[config.Config]
		cfg.Store(&config.Config{})
		var avail atomic.Pointer[map[string]bool]
		empty := map[string]bool{}
		avail.Store(&empty)
		runner := NewLighthouseRunner(LighthouseRunnerOptions{
			Repo: repo,
			Config: config.Config{
				External: config.ExternalConfig{
					PageSpeed: config.PageSpeedConfig{APIKey: "ignored-when-provider-set"},
				},
			},
			ConfigProvider: func() config.Config { return *cfg.Load() },
			LookPath:       func(name string) (string, error) { return fakeLookPath(*avail.Load())(name) },
			Logger:         slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)),
		})

		check := func(label, wantProvider string) {
			t.Helper()
			if got := runner.ProviderName(); got != wantProvider {
				t.Fatalf("%s: ProviderName() = %q, want %q", label, got, wantProvider)
			}
			if got := runner.Available(); got != (wantProvider != "none") {
				t.Fatalf("%s: Available() = %v, want %v", label, got, wantProvider != "none")
			}
		}

		check("nothing configured (ConfigProvider overrides static Config)", "none")

		cfg.Store(&config.Config{External: config.ExternalConfig{Treg: config.TregConfig{Token: "treg-token"}}})
		check("treg token only", "dataforseo")

		cfg.Store(&config.Config{External: config.ExternalConfig{DataForSEO: config.DataForSEOConfig{Login: "login"}}})
		check("dataforseo login without password", "none")

		cfg.Store(&config.Config{External: config.ExternalConfig{DataForSEO: config.DataForSEOConfig{Login: "login", Password: "pw"}}})
		check("dataforseo login+password", "dataforseo")

		cfg.Store(&config.Config{External: config.ExternalConfig{
			DataForSEO: config.DataForSEOConfig{Login: "login", Password: "pw"},
			PageSpeed:  config.PageSpeedConfig{APIKey: "psi-key"},
		}})
		check("pagespeed + dataforseo", "pagespeed")

		chromeOnly := map[string]bool{"chromium": true}
		avail.Store(&chromeOnly)
		check("chromium without lighthouse CLI", "pagespeed")

		full := map[string]bool{"chromium-browser": true, "lighthouse": true}
		avail.Store(&full)
		check("chromium-browser + lighthouse", "local_chrome")

		custom := map[string]bool{"/srv/tools/chrome": true, "lighthouse": true}
		avail.Store(&custom)
		cfg.Store(&config.Config{
			External: config.ExternalConfig{PageSpeed: config.PageSpeedConfig{APIKey: "psi-key"}},
			Crawler:  config.CrawlerConfig{LighthouseChromePath: "/srv/tools/chrome"},
		})
		check("configured chrome path", "local_chrome")

		cfg.Store(&config.Config{
			External: config.ExternalConfig{PageSpeed: config.PageSpeedConfig{APIKey: "psi-key"}},
			Crawler:  config.CrawlerConfig{LighthouseChromePath: "/srv/tools/missing-chrome"},
		})
		check("invalid configured chrome path", "pagespeed")
	})

	t.Run("chrome launch failure -> pagespeed 429 -> dataforseo with <=10 concurrent runs", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		pageURLs := []string{"https://site.example.com/"}
		for _, seg := range []string{"pricing", "docs", "contact", "careers", "privacy", "terms", "status"} {
			pageURLs = append(pageURLs, "https://site.example.com/"+seg)
		}
		projID, audit, _ := createLHTestAudit(t, pool, repo, "https://site.example.com/", pageURLs)

		var chromeCalls, psiCalls, dfsCalls atomic.Int32
		var inFlight, peak atomic.Int32
		trackStart := func() {
			n := inFlight.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
		}

		psiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			psiCalls.Add(1)
			q := r.URL.Query()
			if q.Get("key") != "psi-quota-key" || len(q["category"]) != 4 || (q.Get("strategy") != "MOBILE" && q.Get("strategy") != "DESKTOP") {
				t.Errorf("unexpected PSI query: %v", q)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Quota exceeded for quota metric 'Queries per day'"}}`))
		}))
		defer psiSrv.Close()

		lhr := lhFixtureReport(t, lhFixtureOpts{inpKey: "max-potential-fid", inpMs: 150})
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("dfs-login:dfs-password"))
		dfsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dfsCalls.Add(1)
			trackStart()
			defer inFlight.Add(-1)
			if r.Method != http.MethodPost || r.URL.Path != "/v3/on_page/lighthouse/live/json" || r.Header.Get("Authorization") != wantAuth {
				t.Errorf("unexpected DataForSEO request: %s %s auth=%v", r.Method, r.URL.Path, r.Header.Get("Authorization") == wantAuth)
			}
			var body []struct {
				URL        string   `json:"url"`
				ForMobile  *bool    `json:"for_mobile"`
				Categories []string `json:"categories"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body[0].ForMobile == nil || len(body[0].Categories) != 4 {
				t.Errorf("unexpected DataForSEO body: %+v err=%v", body, err)
			}
			// Hold each run briefly so concurrent strategy runs overlap.
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status_code":20000,"status_message":"Ok.","tasks":[{"id":"t-1","status_code":20000,"status_message":"Ok.","cost":0.00425,"result":[%s]}]}`, lhr)
		}))
		defer dfsSrv.Close()

		logBuf := &lockedBuffer{}
		cfg := config.Config{External: config.ExternalConfig{
			PageSpeed:  config.PageSpeedConfig{APIKey: "psi-quota-key"},
			DataForSEO: config.DataForSEOConfig{Login: "dfs-login", Password: "dfs-password"},
		}}
		cacheStore := filecache.New(t.TempDir())
		runner := NewLighthouseRunner(LighthouseRunnerOptions{
			Repo:          repo,
			Cache:         cacheStore,
			NetGuard:      netguard.NewTestClientAllowLoopback(),
			Config:        cfg,
			AllowLoopback: true,
			LookupHostIPs: publicLookup,
			LookPath:      fakeLookPath(map[string]bool{"google-chrome": true, "lighthouse": true}),
			RunLocalCLI: func(ctx context.Context, chromePath, lhPath, targetURL, strategy string) ([]byte, error) {
				chromeCalls.Add(1)
				if chromePath != "/usr/bin/google-chrome" || lhPath != "/usr/bin/lighthouse" {
					t.Errorf("RunLocalCLI paths = %q, %q", chromePath, lhPath)
				}
				return nil, errors.New("chrome exited: error while loading shared libraries: libnss3.so: cannot open shared object file: No such file or directory")
			},
			PageSpeedEndpoint: psiSrv.URL + "/runPagespeed",
			DataForSEOBaseURL: dfsSrv.URL,
			Logger:            slog.New(slog.NewTextHandler(logBuf, nil)),
		})
		if got := runner.ProviderName(); got != "local_chrome" {
			t.Fatalf("ProviderName() = %q, want local_chrome", got)
		}

		rec := &memStepRecorder{}
		var progressMu sync.Mutex
		var lastProgress [3]int
		err := runner.RunPhase(ctx, domain.LighthousePhaseInput{
			AuditID:      audit.ID,
			ProjectID:    projID,
			StartURL:     "https://site.example.com/",
			Config:       domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "auto"},
			PagesCrawled: len(pageURLs),
			StepRecorder: rec.record,
			OnProgress: func(total, completed, failed int) {
				progressMu.Lock()
				lastProgress = [3]int{total, completed, failed}
				progressMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("RunPhase: %v", err)
		}

		if got := dfsCalls.Load(); got != 16 {
			t.Fatalf("DataForSEO calls = %d, want 16 (8 pages x 2 strategies)", got)
		}
		if got := chromeCalls.Load(); got < 1 || got > 10 {
			t.Fatalf("local chrome calls = %d, want 1..10 (only the first wave before demotion)", got)
		}
		if got := psiCalls.Load(); got < 1 || got > 10 {
			t.Fatalf("PSI calls = %d, want 1..10 (only the first wave before demotion)", got)
		}
		if got := peak.Load(); got > 10 || got < 2 {
			t.Fatalf("peak concurrent runs = %d, want 2..10 (5 URLs x 2 strategies)", got)
		}
		paid, unpaid := rec.paidCount()
		if paid != 6 || unpaid != 10 {
			t.Fatalf("step kinds paid=%d unpaid=%d, want 6 paid (wave 2 after demotion) and 10 unpaid", paid, unpaid)
		}
		progressMu.Lock()
		gotProgress := lastProgress
		progressMu.Unlock()
		if gotProgress != [3]int{16, 16, 0} {
			t.Fatalf("last progress = %v, want [16 16 0]", gotProgress)
		}

		cur, err := repo.GetAudit(ctx, projID, audit.ID)
		if err != nil {
			t.Fatalf("GetAudit: %v", err)
		}
		if cur.LighthouseTotal != 16 || cur.LighthouseCompleted != 16 || cur.LighthouseFailed != 0 {
			t.Fatalf("audit lighthouse counters = %d/%d/%d, want 16/16/0", cur.LighthouseTotal, cur.LighthouseCompleted, cur.LighthouseFailed)
		}
		rows, err := repo.GetLighthouse(ctx, projID, audit.ID, domain.LighthouseFilter{})
		if err != nil {
			t.Fatalf("GetLighthouse: %v", err)
		}
		if len(rows) != 16 {
			t.Fatalf("lighthouse rows = %d, want 16", len(rows))
		}
		for _, row := range rows {
			if row.ErrorMessage != nil {
				t.Fatalf("row %s/%s error = %q, want nil", row.PageID, row.Strategy, *row.ErrorMessage)
			}
			if row.PerformanceScore == nil || *row.PerformanceScore != 42 || row.AccessibilityScore == nil || *row.AccessibilityScore != 88 ||
				row.BestPracticesScore == nil || *row.BestPracticesScore != 95 || row.SEOScore == nil || *row.SEOScore != 90 {
				t.Fatalf("row scores = %+v", row)
			}
			if row.LCPMs == nil || *row.LCPMs != 2450.5 || row.CLS == nil || math.Abs(*row.CLS-0.12) > 1e-6 || row.TTFBMs == nil || *row.TTFBMs != 320 {
				t.Fatalf("row CWV = lcp %v cls %v ttfb %v", derefFloat(row.LCPMs), derefFloat(row.CLS), derefFloat(row.TTFBMs))
			}
			if row.INPMs == nil || *row.INPMs != 150 {
				t.Fatalf("row INP = %v, want 150 from max-potential-fid fallback", row.INPMs)
			}
			wantKey := fmt.Sprintf("site-audit/%s/%s/%s-%s.json", projID, audit.ID, row.PageID, row.Strategy)
			if row.CacheKey == nil || *row.CacheKey != wantKey || row.PayloadSizeBytes == nil || *row.PayloadSizeBytes != len(lhr) {
				t.Fatalf("row cache key/size = %v/%v, want %s/%d", row.CacheKey, row.PayloadSizeBytes, wantKey, len(lhr))
			}
			var cached json.RawMessage
			hit, cErr := cacheStore.Get(LighthouseCacheNamespace, wantKey, LighthouseCacheSchemaVersion, &cached)
			if cErr != nil || !hit || string(cached) != string(lhr) {
				t.Fatalf("filecache Get(%s) hit=%v err=%v", wantKey, hit, cErr)
			}
		}
		logs := logBuf.String()
		if strings.Contains(logs, "psi-quota-key") || strings.Contains(logs, "dfs-password") {
			t.Fatalf("logs leaked a provider secret:\n%s", logs)
		}
		if !strings.Contains(logs, "local_chrome") || !strings.Contains(logs, "pagespeed") {
			t.Fatalf("expected demotion log lines for local_chrome and pagespeed, got:\n%s", logs)
		}
	})

	t.Run("pagespeed transport and HTTP errors never leak the API key", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		const secret = "PSI_SUPER_SECRET_KEY_123"
		projID, audit, pageIDs := createLHTestAudit(t, pool, repo, "https://leak.example.com/", []string{"https://leak.example.com/"})

		psiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("strategy") == "MOBILE" {
				// Abort the connection mid-request: the client surfaces a *url.Error embedding the full URL.
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Errorf("response writer cannot hijack")
					return
				}
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `{"error":{"code":500,"message":"backend failed for %s?key=%s"}}`, r.URL.Path, r.URL.Query().Get("key"))
		}))
		defer psiSrv.Close()

		logBuf := &lockedBuffer{}
		runner := NewLighthouseRunner(LighthouseRunnerOptions{
			Repo:              repo,
			Cache:             filecache.New(t.TempDir()),
			NetGuard:          netguard.NewTestClientAllowLoopback(),
			Config:            config.Config{External: config.ExternalConfig{PageSpeed: config.PageSpeedConfig{APIKey: secret}}},
			AllowLoopback:     true,
			LookPath:          fakeLookPath(nil),
			PageSpeedEndpoint: psiSrv.URL + "/runPagespeed",
			Logger:            slog.New(slog.NewTextHandler(logBuf, nil)),
		})
		if got := runner.ProviderName(); got != "pagespeed" {
			t.Fatalf("ProviderName() = %q, want pagespeed", got)
		}
		if err := runner.RunPhase(ctx, domain.LighthousePhaseInput{
			AuditID:   audit.ID,
			ProjectID: projID,
			StartURL:  "https://leak.example.com/",
			Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "auto"},
		}); err != nil {
			t.Fatalf("RunPhase: %v", err)
		}

		rows, err := repo.GetLighthouse(ctx, projID, audit.ID, domain.LighthouseFilter{PageID: pageIDs[0]})
		if err != nil || len(rows) != 2 {
			t.Fatalf("GetLighthouse rows=%d err=%v, want 2", len(rows), err)
		}
		for _, row := range rows {
			if row.ErrorMessage == nil {
				t.Fatalf("row %s error_message = nil, want scrubbed failure", row.Strategy)
			}
			msg := *row.ErrorMessage
			if strings.Contains(msg, secret) || !strings.Contains(msg, "[REDACTED]") {
				t.Fatalf("row %s error_message = %q, want [REDACTED] and no key", row.Strategy, msg)
			}
			if row.CacheKey != nil || row.PerformanceScore != nil {
				t.Fatalf("failed row %s carries cache key/scores: %+v", row.Strategy, row)
			}
		}
		var dbHits int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM public.audit_lighthouse_results
			WHERE audit_id = $1 AND row_to_json(audit_lighthouse_results)::text LIKE '%' || $2 || '%'
		`, audit.ID, secret).Scan(&dbHits); err != nil || dbHits != 0 {
			t.Fatalf("audit_lighthouse_results rows containing the key = %d (err %v), want 0", dbHits, err)
		}
		cur, err := repo.GetAudit(ctx, projID, audit.ID)
		if err != nil || cur.LighthouseTotal != 2 || cur.LighthouseFailed != 2 || cur.LighthouseCompleted != 0 {
			t.Fatalf("counters = %d/%d/%d err=%v, want total 2 failed 2", cur.LighthouseTotal, cur.LighthouseCompleted, cur.LighthouseFailed, err)
		}
		logs := logBuf.String()
		if strings.Contains(logs, secret) || !strings.Contains(logs, "[REDACTED]") {
			t.Fatalf("slog output must contain [REDACTED] and never the key:\n%s", logs)
		}
	})
}

// --- Test 3: max_retries = 0 crash-resume fencing and filecache exports (Gate G5 / Review Focus #5) ---

func TestSiteAuditJob_Phase3MaxRetriesZero_CrashResume_InterruptedStep_AndFilecacheExports(t *testing.T) {
	pool := openAuditIntegPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sitePaths := []string{"/", "/about-us", "/blog/how-to-audit-seo", "/products/1", "/products/2"}
	mux := http.NewServeMux()
	for _, p := range sitePaths {
		path := p
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write([]byte(makeHealthyHTML("Lighthouse Resume Page Title "+path, "Heading "+path, sitePaths)))
		})
	}
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	clk := fakeclock.New(time.Date(2026, 11, 25, 21, 0, 0, 0, time.UTC))
	projID := createIntegProject(t, pool, "Lighthouse Resume", "lh-resume.test")
	repo := postgres.NewAuditRepository(pool)
	cacheStore := filecache.New(t.TempDir())
	broker := &fakeEventPublisher{}
	engine := jobs.NewEngine(pool, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})

	lhr := lhFixtureReport(t, lhFixtureOpts{inpKey: "interaction-to-next-paint", inpMs: 180})
	var (
		mu         sync.Mutex
		calls      = map[string]int{} // "<path>:<strategy>" -> invocations in the current attempt
		completeOK = map[string]bool{"/:mobile": true, "/:desktop": true}
		crashMode  atomic.Bool
		blocked    atomic.Int32
	)
	crashMode.Store(true)
	runner := NewLighthouseRunner(LighthouseRunnerOptions{
		Repo:          repo,
		Cache:         cacheStore,
		NetGuard:      netguard.NewTestClientAllowLoopback(),
		AllowLoopback: true,
		LookPath:      fakeLookPath(map[string]bool{"google-chrome-stable": true, "lighthouse": true}),
		RunLocalCLI: func(ctx context.Context, _, _, targetURL, strategy string) ([]byte, error) {
			path := strings.TrimPrefix(targetURL, srv.URL)
			key := path + ":" + strategy
			mu.Lock()
			calls[key]++
			mu.Unlock()
			if crashMode.Load() && !completeOK[key] {
				// Attempt 1: every other run is still in flight when the worker dies.
				blocked.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return lhr, nil
		},
		Logger: slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)),
	})

	svc := NewService(ServiceOptions{
		Repo:             repo,
		Projects:         projects.NewService(projects.NewPostgresRepository(pool)),
		JobsEngine:       engine,
		Cache:            cacheStore,
		NetGuard:         netguard.NewTestClientAllowLoopback(),
		RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
		Broker:           broker,
		Lighthouse:       runner,
		AllowLoopback:    true,
		Clock:            clk.Now,
		ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
		Logger:           slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)),
	})
	if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
		t.Fatalf("register SiteAuditJob: %v", err)
	}

	started, err := svc.StartAudit(ctx, StartAuditInput{
		ProjectID:          projID,
		StartURL:           srv.URL + "/",
		MaxPages:           20,
		LighthouseStrategy: "auto",
	})
	if err != nil {
		t.Fatalf("StartAudit: %v", err)
	}
	jobID := *started.JobID
	pageID := func(path string) string { return domain.DeterministicAuditRowID(started.ID.String(), srv.URL+path) }
	stepKey := func(path, strategy string) string {
		return fmt.Sprintf("phase3:lh:%s:%s", pageID(path), strategy)
	}
	strandedKey := stepKey("/about-us", "mobile")

	countSteps := func(status string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM public.job_steps
			WHERE job_id = $1 AND step_key LIKE 'phase3:lh:%' AND status = $2
		`, jobID, status).Scan(&n); err != nil {
			t.Fatalf("count job_steps: %v", err)
		}
		return n
	}

	// --- Attempt 1: crawl completes, 2 Lighthouse runs finish, the worker dies mid-Phase-3. ---
	drainCtx, drainCancel := context.WithCancel(ctx)
	drainDone := make(chan error, 1)
	go func() {
		_, derr := engine.DrainOnce(drainCtx, 1)
		drainDone <- derr
	}()
	// The audit's lighthouse_completed counter is written after each step commits, so wait
	// for both the committed steps and the counter before simulating the crash; cancelling
	// between the two would leave the counter one behind (it is re-tallied on resume).
	auditCompleted := func() int {
		t.Helper()
		a, gErr := repo.GetAudit(ctx, projID, started.ID)
		if gErr != nil {
			t.Fatalf("GetAudit while waiting for crash point: %v", gErr)
		}
		return a.LighthouseCompleted
	}
	deadline := time.Now().Add(20 * time.Second)
	for blocked.Load() < 6 || countSteps("completed") < 2 || auditCompleted() < 2 {
		if time.Now().After(deadline) {
			drainCancel()
			t.Fatalf("timed out waiting for crash point: blocked=%d completed=%d auditCompleted=%d",
				blocked.Load(), countSteps("completed"), auditCompleted())
		}
		time.Sleep(20 * time.Millisecond)
	}
	drainCancel()
	select {
	case derr := <-drainDone:
		if !errors.Is(derr, context.Canceled) {
			t.Fatalf("DrainOnce attempt 1 err = %v, want context.Canceled", derr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for attempt 1 to release its lease")
	}

	// A SIGKILL leaves the in-flight step 'running' and never records the runs that had not
	// been fenced yet. Rewrite the graceful-cancel rows into exactly that post-crash snapshot.
	if _, err := pool.Exec(ctx, `
		UPDATE public.job_steps SET status = 'running', error_message = NULL, finished_at = NULL
		WHERE job_id = $1 AND step_key = $2
	`, jobID, strandedKey); err != nil {
		t.Fatalf("strand step: %v", err)
	}
	// One graceful-cancel failure stays 'failed' (attempts=1 > max_retries=0) so the resume
	// sees a previously failed step rather than one left running by a dead worker.
	previouslyFailedKey := stepKey("/products/1", "desktop")
	if _, err := pool.Exec(ctx, `
		DELETE FROM public.job_steps
		WHERE job_id = $1 AND step_key LIKE 'phase3:lh:%' AND status = 'failed' AND step_key <> $2
	`, jobID, previouslyFailedKey); err != nil {
		t.Fatalf("drop unfenced steps: %v", err)
	}
	var previouslyFailedStatus string
	if err := pool.QueryRow(ctx, `
		SELECT status FROM public.job_steps WHERE job_id = $1 AND step_key = $2
	`, jobID, previouslyFailedKey).Scan(&previouslyFailedStatus); err != nil || previouslyFailedStatus != "failed" {
		t.Fatalf("previously failed step status = %q err=%v, want failed", previouslyFailedStatus, err)
	}
	var strandedAttempts, strandedMaxRetries int
	var strandedKind string
	if err := pool.QueryRow(ctx, `
		SELECT attempts, max_retries, step_kind FROM public.job_steps WHERE job_id = $1 AND step_key = $2 AND status = 'running'
	`, jobID, strandedKey).Scan(&strandedAttempts, &strandedMaxRetries, &strandedKind); err != nil {
		t.Fatalf("query stranded step: %v", err)
	}
	if strandedAttempts != 1 || strandedMaxRetries != 0 || strandedKind != string(jobs.StepKindGeneral) {
		t.Fatalf("stranded step attempts=%d max_retries=%d kind=%s, want 1/0/general", strandedAttempts, strandedMaxRetries, strandedKind)
	}
	if got := countSteps("completed"); got != 2 {
		t.Fatalf("completed phase3:lh steps before resume = %d, want 2", got)
	}
	mid, err := repo.GetAudit(ctx, projID, started.ID)
	if err != nil {
		t.Fatalf("GetAudit mid: %v", err)
	}
	if mid.Status != domain.AuditStatusRunning || mid.LighthouseTotal != 8 || mid.LighthouseCompleted != 2 || mid.LighthouseFailed != 0 {
		t.Fatalf("audit after crash status=%s lh=%d/%d/%d, want running 8/2/0", mid.Status, mid.LighthouseTotal, mid.LighthouseCompleted, mid.LighthouseFailed)
	}
	// A crash after the successful row write but before the step commit leaves a 'running'
	// step whose result row is already complete; the resume must keep that row.
	if _, err := pool.Exec(ctx, `
		UPDATE public.job_steps SET status = 'running', output_json = NULL, finished_at = NULL
		WHERE job_id = $1 AND step_key = $2
	`, jobID, stepKey("/", "desktop")); err != nil {
		t.Fatalf("strand completed step: %v", err)
	}

	// --- Attempt 2: resume. ---
	mu.Lock()
	calls = map[string]int{}
	mu.Unlock()
	crashMode.Store(false)
	// Any Phase 3 re-entry must not zero the counters a previous attempt recorded.
	var minCompletedSeen atomic.Int32
	minCompletedSeen.Store(1 << 20)
	broker.mu.Lock()
	eventsBeforeResume := len(broker.events)
	broker.mu.Unlock()
	clk.Advance(30 * time.Second)
	if _, err := engine.DrainOnce(ctx, 1); err != nil {
		t.Fatalf("DrainOnce resume: %v", err)
	}

	mu.Lock()
	resumeCalls := calls
	mu.Unlock()
	for _, k := range []string{"/:mobile", "/:desktop", "/about-us:mobile", "/products/1:desktop"} {
		if resumeCalls[k] != 0 {
			t.Fatalf("resume re-executed %s %d times, want 0 (completed replay / stranded fencing)", k, resumeCalls[k])
		}
	}
	for _, k := range []string{"/about-us:desktop", "/blog/how-to-audit-seo:mobile", "/blog/how-to-audit-seo:desktop", "/products/1:mobile"} {
		if resumeCalls[k] != 1 {
			t.Fatalf("resume executed %s %d times, want 1 (calls=%v)", k, resumeCalls[k], resumeCalls)
		}
	}
	if resumeCalls["/products/2:mobile"] != 0 || resumeCalls["/products/2:desktop"] != 0 {
		t.Fatalf("/products/2 shares the /products/:id template and must not be sampled: %v", resumeCalls)
	}

	broker.mu.Lock()
	for _, ev := range broker.events[eventsBeforeResume:] {
		if p, ok := ev.payload.(AuditProgressEvent); ok && p.CurrentPhase == domain.AuditPhaseLighthouse && p.LighthouseTotal == 8 {
			if int32(p.LighthouseCompleted) < minCompletedSeen.Load() {
				minCompletedSeen.Store(int32(p.LighthouseCompleted))
			}
		}
	}
	broker.mu.Unlock()

	final, err := repo.GetAudit(ctx, projID, started.ID)
	if err != nil {
		t.Fatalf("GetAudit final: %v", err)
	}
	if final.Status != domain.AuditStatusCompleted {
		t.Fatalf("audit status = %s, want completed", final.Status)
	}
	// Completed: / mobile+desktop (desktop kept from its stranded-but-written row), /about-us
	// desktop, /blog mobile+desktop, /products/1 mobile. Failed: the stranded /about-us mobile
	// step and the previously failed /products/1 desktop step.
	if final.LighthouseTotal != 8 || final.LighthouseCompleted != 6 || final.LighthouseFailed != 2 {
		t.Fatalf("lighthouse counters = %d/%d/%d, want total 8 completed 6 failed 2", final.LighthouseTotal, final.LighthouseCompleted, final.LighthouseFailed)
	}
	var jobStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM public.jobs WHERE id = $1`, jobID).Scan(&jobStatus); err != nil || jobStatus != string(jobs.StatusCompleted) {
		t.Fatalf("job status = %q err=%v, want completed", jobStatus, err)
	}

	rows, err := repo.GetLighthouse(ctx, projID, started.ID, domain.LighthouseFilter{})
	if err != nil || len(rows) != 8 {
		t.Fatalf("lighthouse rows = %d err=%v, want 8", len(rows), err)
	}
	var strandedRow, rootMobile, rootDesktop, failedRow *domain.AuditLighthouseResult
	for i := range rows {
		row := &rows[i]
		switch {
		case row.PageID == pageID("/about-us") && row.Strategy == "mobile":
			strandedRow = row
		case row.PageID == pageID("/products/1") && row.Strategy == "desktop":
			failedRow = row
		case row.PageID == pageID("/") && row.Strategy == "mobile":
			rootMobile = row
		case row.PageID == pageID("/") && row.Strategy == "desktop":
			rootDesktop = row
			if row.ErrorMessage != nil {
				t.Fatalf("stranded step with a successful row was overwritten: error = %q", *row.ErrorMessage)
			}
		default:
			if row.ErrorMessage != nil {
				t.Fatalf("sibling row %s/%s error = %q, want isolated failure only", row.PageID, row.Strategy, *row.ErrorMessage)
			}
		}
	}
	if strandedRow == nil || strandedRow.ErrorMessage == nil ||
		!strings.Contains(*strandedRow.ErrorMessage, "interrupted") || !strings.Contains(*strandedRow.ErrorMessage, "max_retries=0") {
		t.Fatalf("stranded row = %+v, want interrupted max_retries=0 error_message", strandedRow)
	}
	if strandedRow.CacheKey != nil || strandedRow.PerformanceScore != nil {
		t.Fatalf("stranded row must carry no scores or cache key: %+v", strandedRow)
	}
	if !strings.Contains(*strandedRow.ErrorMessage, "in flight") {
		t.Fatalf("stranded row message = %q, want the in-flight wording", *strandedRow.ErrorMessage)
	}
	if failedRow == nil || failedRow.ErrorMessage == nil ||
		!strings.Contains(*failedRow.ErrorMessage, "previous attempt") || !strings.Contains(*failedRow.ErrorMessage, "failed") ||
		strings.Contains(*failedRow.ErrorMessage, "in flight") || !strings.Contains(*failedRow.ErrorMessage, "max_retries=0") {
		t.Fatalf("previously failed row = %+v, want a previous-attempt-failed max_retries=0 error_message", failedRow)
	}
	if rootDesktop == nil || rootDesktop.CacheKey == nil || rootDesktop.PerformanceScore == nil {
		t.Fatalf("root desktop row = %+v, want the successful row kept intact", rootDesktop)
	}
	if rootMobile == nil || rootMobile.ErrorMessage != nil || rootMobile.INPMs == nil || *rootMobile.INPMs != 180 {
		t.Fatalf("root mobile row = %+v, want successful row with INP 180", rootMobile)
	}

	// --- Exports (90-day filecache) ---
	t.Run("export full", func(t *testing.T) {
		resp, summary, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "full", "")
		if err != nil || summary == nil {
			t.Fatalf("GetLighthouseExport(full) err=%v summary=%v", err, summary)
		}
		if resp.Export != "full" || resp.Result.ID != rootMobile.ID || string(resp.Report) != string(lhr) {
			t.Fatalf("full export = export %q result %q report %d bytes", resp.Export, resp.Result.ID, len(resp.Report))
		}
		if resp.Issues != nil || resp.Audits != nil {
			t.Fatalf("full export must not include issues/audits")
		}
	})

	t.Run("export issues", func(t *testing.T) {
		resp, _, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "issues", "")
		if err != nil {
			t.Fatalf("GetLighthouseExport(issues): %v", err)
		}
		if resp.Report != nil {
			t.Fatalf("issues export must not include the raw report")
		}
		var got []string
		for _, iss := range resp.Issues {
			score := -1
			if iss.Score != nil {
				score = *iss.Score
			}
			got = append(got, fmt.Sprintf("%s/%s/%d/%s", iss.Category, iss.AuditKey, score, iss.Severity))
		}
		want := []string{
			"performance/render-blocking-resources/45/critical",
			"performance/uses-text-compression/90/warning",
			"accessibility/image-alt/0/critical",
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("issues = %v, want %v", got, want)
		}
		first := resp.Issues[0]
		if first.Title != "Eliminate render-blocking resources" || first.ImpactMs == nil || *first.ImpactMs != 600 ||
			first.DisplayValue == nil || first.ScoreDisplayMode == nil || *first.ScoreDisplayMode != "metricSavings" || len(first.Items) != 1 ||
			!strings.Contains(first.Items[0], "app.css") || strings.Contains(first.Items[0], "ignored") {
			t.Fatalf("first issue = %+v", first)
		}
		if items := resp.Issues[2].Items; len(items) != 1 || !strings.Contains(items[0], "hero") {
			t.Fatalf("image-alt items = %v, want the single object item", items)
		}
	})

	t.Run("export category performance", func(t *testing.T) {
		resp, _, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "category", "performance")
		if err != nil {
			t.Fatalf("GetLighthouseExport(category): %v", err)
		}
		if resp.Category != "performance" || resp.CategoryScore == nil || *resp.CategoryScore != 42 {
			t.Fatalf("category export category=%q score=%v", resp.Category, resp.CategoryScore)
		}
		if len(resp.Audits) != 8 || resp.Audits["render-blocking-resources"] == nil || resp.Audits["image-alt"] != nil {
			t.Fatalf("category audits = %d keys, want the 8 performance refs only", len(resp.Audits))
		}
		if len(resp.Issues) != 2 || resp.Issues[0].AuditKey != "render-blocking-resources" {
			t.Fatalf("category issues = %+v, want 2 performance issues", resp.Issues)
		}
	})

	t.Run("invalid export mode or category", func(t *testing.T) {
		if _, _, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "category", "pwa"); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("category=pwa err = %v, want ErrValidation", err)
		}
		if _, _, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "category", ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("category missing err = %v, want ErrValidation", err)
		}
		if _, _, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "everything", ""); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("export=everything err = %v, want ErrValidation", err)
		}
		if _, _, err := svc.GetLighthouseExport(ctx, projID, started.ID, "no-such-result", "full", ""); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("unknown result err = %v, want ErrNotFound", err)
		}
	})

	t.Run("evicted cache file returns ErrLighthouseCacheExpired with summary", func(t *testing.T) {
		if err := os.Remove(cacheStore.PathFor(LighthouseCacheNamespace, *rootMobile.CacheKey)); err != nil {
			t.Fatalf("remove cache file: %v", err)
		}
		_, summary, err := svc.GetLighthouseExport(ctx, projID, started.ID, rootMobile.ID, "issues", "")
		if !errors.Is(err, domain.ErrLighthouseCacheExpired) {
			t.Fatalf("err = %v, want ErrLighthouseCacheExpired", err)
		}
		if summary == nil || summary.ID != rootMobile.ID || summary.PerformanceScore == nil || *summary.PerformanceScore != 42 {
			t.Fatalf("summary = %+v, want the result row", summary)
		}
		_, summary, err = svc.GetLighthouseExport(ctx, projID, started.ID, strandedRow.ID, "full", "")
		if !errors.Is(err, domain.ErrLighthouseCacheExpired) || summary == nil || summary.ErrorMessage == nil {
			t.Fatalf("failed row export err=%v summary=%+v, want ErrLighthouseCacheExpired with summary", err, summary)
		}
	})

	if got := minCompletedSeen.Load(); got < 2 {
		t.Fatalf("a resumed Phase 3 progress event reported lighthouseCompleted=%d, want >= 2 (counters must not be zeroed)", got)
	}
}

// toggleLighthouseRunner is a domain.LighthouseRunner whose availability can flip between
// job attempts; RunPhase delegates to run.
type toggleLighthouseRunner struct {
	available atomic.Bool
	run       func(ctx context.Context, in domain.LighthousePhaseInput) error
}

func (r *toggleLighthouseRunner) ProviderName() string { return "local_chrome" }
func (r *toggleLighthouseRunner) Available() bool      { return r.available.Load() }
func (r *toggleLighthouseRunner) RunPhase(ctx context.Context, in domain.LighthousePhaseInput) error {
	return r.run(ctx, in)
}

// TestSiteAuditJob_Phase3SkipOnResume_KeepsPriorLighthouseCounters covers a Phase 3 that
// recorded counters, crashed, and resumed after the runner became unavailable: the skip
// branch must keep the prior counters, while a first-entry skip still writes zeros.
func TestSiteAuditJob_Phase3SkipOnResume_KeepsPriorLighthouseCounters(t *testing.T) {
	pool := openAuditIntegPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write([]byte(makeHealthyHTML("Lighthouse Skip Resume Root Page", "Root", nil)))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	clk := fakeclock.New(time.Date(2026, 11, 25, 22, 0, 0, 0, time.UTC))
	projID := createIntegProject(t, pool, "Lighthouse Skip Resume", "lh-skip-resume.test")
	repo := postgres.NewAuditRepository(pool)
	broker := &fakeEventPublisher{}
	engine := jobs.NewEngine(pool, broker, jobs.EngineConfig{Concurrency: 1, Clock: clk.Now})

	var entered atomic.Int32
	runner := &toggleLighthouseRunner{}
	runner.available.Store(true)
	runner.run = func(ctx context.Context, in domain.LighthousePhaseInput) error {
		if err := repo.UpdateLighthouseProgress(ctx, in.AuditID, 4, 2, 1); err != nil {
			return err
		}
		entered.Add(1)
		<-ctx.Done() // the worker dies mid-Phase-3
		return ctx.Err()
	}

	svc := NewService(ServiceOptions{
		Repo:             repo,
		Projects:         projects.NewService(projects.NewPostgresRepository(pool)),
		JobsEngine:       engine,
		Cache:            filecache.New(t.TempDir()),
		NetGuard:         netguard.NewTestClientAllowLoopback(),
		RegistryProvider: func() *provider.Registry { return mustStubRegistry(t) },
		Broker:           broker,
		Lighthouse:       runner,
		AllowLoopback:    true,
		Clock:            clk.Now,
		ThrottleOpts:     []ThrottleOption{WithThrottleClock(clk.Now, clk.Sleep)},
		Logger:           slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)),
	})
	if err := engine.Register(NewSiteAuditJob(svc)); err != nil {
		t.Fatalf("register SiteAuditJob: %v", err)
	}

	start := func() domain.Audit {
		t.Helper()
		a, err := svc.StartAudit(ctx, StartAuditInput{
			ProjectID: projID, StartURL: srv.URL + "/", MaxPages: 10, LighthouseStrategy: "auto",
		})
		if err != nil {
			t.Fatalf("StartAudit: %v", err)
		}
		return a
	}

	// --- Attempt 1 enters Phase 3, records 4/2/1, then the worker dies. ---
	resumed := start()
	drainCtx, drainCancel := context.WithCancel(ctx)
	drainDone := make(chan error, 1)
	go func() {
		_, derr := engine.DrainOnce(drainCtx, 1)
		drainDone <- derr
	}()
	deadline := time.Now().Add(20 * time.Second)
	for entered.Load() < 1 {
		if time.Now().After(deadline) {
			drainCancel()
			t.Fatal("timed out waiting for Phase 3 to start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	drainCancel()
	select {
	case <-drainDone:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for attempt 1 to release its lease")
	}

	// --- Attempt 2: the runner is now unavailable, so Phase 3 takes the skip branch. ---
	runner.available.Store(false)
	clk.Advance(30 * time.Second)
	if _, err := engine.DrainOnce(ctx, 1); err != nil {
		t.Fatalf("DrainOnce resume: %v", err)
	}
	final, err := repo.GetAudit(ctx, projID, resumed.ID)
	if err != nil {
		t.Fatalf("GetAudit: %v", err)
	}
	if final.Status != domain.AuditStatusCompleted {
		t.Fatalf("resumed audit status = %s, want completed", final.Status)
	}
	if final.LighthouseTotal != 4 || final.LighthouseCompleted != 2 || final.LighthouseFailed != 1 {
		t.Fatalf("resumed skip counters = %d/%d/%d, want prior 4/2/1 (skip must not zero them)",
			final.LighthouseTotal, final.LighthouseCompleted, final.LighthouseFailed)
	}

	// --- A first-entry skip (no prior counters) still records 0/0/0. ---
	runner.available.Store(true)
	fresh := start()
	runner.available.Store(false)
	if _, err := engine.DrainOnce(ctx, 1); err != nil {
		t.Fatalf("DrainOnce fresh: %v", err)
	}
	got, err := repo.GetAudit(ctx, projID, fresh.ID)
	if err != nil {
		t.Fatalf("GetAudit fresh: %v", err)
	}
	if got.Status != domain.AuditStatusCompleted || got.LighthouseTotal != 0 || got.LighthouseCompleted != 0 || got.LighthouseFailed != 0 {
		t.Fatalf("first-entry skip = %s %d/%d/%d, want completed 0/0/0",
			got.Status, got.LighthouseTotal, got.LighthouseCompleted, got.LighthouseFailed)
	}
	if entered.Load() != 1 {
		t.Fatalf("RunPhase entered %d times, want 1 (skip branch must not run Lighthouse)", entered.Load())
	}
}

// TestRunLocalLighthouseCLI_CancelSendsSIGINT_SoChromeLauncherCleansUp runs the
// default local-CLI runner against a hermetic shell stand-in for `lighthouse`
// that traps SIGINT. chrome-launcher only kills its detached headless Chrome on
// SIGINT, so cancelling the context must interrupt (not SIGKILL) the child.
func TestRunLocalLighthouseCLI_CancelSendsSIGINT_SoChromeLauncherCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX signals are not available on Windows")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	marker := filepath.Join(dir, "sigint")
	script := filepath.Join(dir, "lighthouse")
	body := "#!" + shPath + "\n" +
		"trap 'echo interrupted > \"" + marker + "\"; exit 130' INT\n" +
		"echo ready > \"" + ready + "\"\n" +
		"while :; do sleep 0.05; done\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, rerr := runLocalLighthouseCLI(ctx, "/nonexistent/chrome", script, "https://example.invalid/", "mobile")
		done <- rerr
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stand-in lighthouse never became ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	cancel()
	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(lighthouseCLIWaitDelay + 5*time.Second):
		t.Fatal("runLocalLighthouseCLI did not return within WaitDelay after cancel")
	}
	if runErr == nil {
		t.Fatal("expected an error after cancellation")
	}
	if elapsed := time.Since(start); elapsed > lighthouseCLIWaitDelay+2*time.Second {
		t.Fatalf("Wait took %v, want <= WaitDelay (%v)", elapsed, lighthouseCLIWaitDelay)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("SIGINT was not delivered to the lighthouse child (marker missing): %v", err)
	}
}

// TestNewLighthouseRunner_DefaultLookPathNeverSelectsLocalTierUnderGoTest puts
// executable lighthouse and Chrome stand-ins on PATH (and at a configured
// absolute path) where exec.LookPath would find them. Under go test the default
// LookPath must report them missing, so no Chrome child process can start.
func TestNewLighthouseRunner_DefaultLookPathNeverSelectsLocalTierUnderGoTest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable-bit PATH stand-ins are POSIX-only")
	}
	dir := t.TempDir()
	for _, name := range []string{"google-chrome", "lighthouse"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	cases := map[string]config.Config{
		"PATH lookup":         {},
		"configured absolute": {Crawler: config.CrawlerConfig{LighthouseChromePath: filepath.Join(dir, "google-chrome")}},
	}
	for name, cfg := range cases {
		r := NewLighthouseRunner(LighthouseRunnerOptions{
			Config: cfg,
		})
		if got := r.ProviderName(); got != lighthouseProviderNone {
			t.Fatalf("%s: ProviderName() = %q with the default LookPath under go test, want %q", name, got, lighthouseProviderNone)
		}
		if r.Available() {
			t.Fatalf("%s: Available() = true with the default LookPath under go test, want false", name)
		}
	}
}
