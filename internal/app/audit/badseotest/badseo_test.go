package badseotest_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/audit"
	"github.com/quasarank/quasarank/internal/app/audit/badseotest"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

type fakePageRenderer struct {
	fn func(ctx context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error)
}

func (f fakePageRenderer) Render(ctx context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
	return f.fn(ctx, req)
}

type badseoBackend struct {
	name                string
	repo                domain.AuditRepository
	projectRepo         projects.Repository
	jobsStore           jobs.Store
	createProject       func(t *testing.T, name, dom string) uuid.UUID
	getJobStatusAndPoll func(t *testing.T, ctx context.Context, jobID uuid.UUID) (string, *time.Time)
	countTableRows      func(t *testing.T, ctx context.Context, table string, auditID uuid.UUID) int
}

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 6)
	if err != nil {
		t.Fatalf("postgres.OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openTestSQLite(t *testing.T) *sqlite.DB {
	t.Helper()
	dbPath := testutil.NewTempSQLitePath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp failed: %v", err)
	}
	db, err := sqlite.OpenDB(ctx, dbPath, 6)
	if err != nil {
		t.Fatalf("sqlite.OpenDB failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func createTestProject(t *testing.T, pool *pgxpool.Pool, name, dom string) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain)
		VALUES ($1, $2, $3)
	`, projID, name+"-"+projID.String()[:8], dom); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})
	return projID
}

func forEachBadSEOBackend(t *testing.T, fn func(t *testing.T, b badseoBackend)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := openTestSQLite(t)
		fn(t, badseoBackend{
			name:        "sqlite",
			repo:        sqlite.NewAuditRepository(db),
			projectRepo: sqlite.NewProjectRepository(db),
			jobsStore:   sqlite.NewJobsStore(db),
			createProject: func(t *testing.T, name, dom string) uuid.UUID {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				projID := uuid.New()
				now := sqlite.FormatTime(time.Now().UTC())
				if _, err := db.WriteDB().ExecContext(ctx, `
					INSERT INTO projects (id, name, domain, created_at, updated_at)
					VALUES (?, ?, ?, ?, ?)
				`, projID.String(), name+"-"+projID.String()[:8], dom, now, now); err != nil {
					t.Fatalf("insert sqlite test project: %v", err)
				}
				return projID
			},
			getJobStatusAndPoll: func(t *testing.T, ctx context.Context, jobID uuid.UUID) (string, *time.Time) {
				t.Helper()
				var jobStatus string
				var nextPollRaw sql.NullString
				if err := db.ReadDB().QueryRowContext(ctx, `SELECT status, next_poll_at FROM jobs WHERE id = ?`, jobID.String()).Scan(&jobStatus, &nextPollRaw); err != nil {
					t.Fatalf("query sqlite job failed: %v", err)
				}
				nextPoll, err := sqlite.ParseNullTime(nextPollRaw)
				if err != nil {
					t.Fatalf("parse sqlite next_poll_at: %v", err)
				}
				return jobStatus, nextPoll
			},
			countTableRows: func(t *testing.T, ctx context.Context, table string, auditID uuid.UUID) int {
				t.Helper()
				cleanTbl := strings.TrimPrefix(table, "public.")
				var n int
				if err := db.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+cleanTbl+" WHERE audit_id = ?", auditID.String()).Scan(&n); err != nil {
					t.Fatalf("count %s: %v", cleanTbl, err)
				}
				return n
			},
		})
	})

	t.Run("postgres", func(t *testing.T) {
		pool := openTestPool(t)
		fn(t, badseoBackend{
			name:        "postgres",
			repo:        postgres.NewAuditRepository(pool),
			projectRepo: postgres.NewProjectRepository(pool),
			jobsStore:   postgres.NewJobsStore(pool),
			createProject: func(t *testing.T, name, dom string) uuid.UUID {
				return createTestProject(t, pool, name, dom)
			},
			getJobStatusAndPoll: func(t *testing.T, ctx context.Context, jobID uuid.UUID) (string, *time.Time) {
				t.Helper()
				var jobStatus string
				var nextPollAt *time.Time
				if err := pool.QueryRow(ctx, `SELECT status, next_poll_at FROM public.jobs WHERE id = $1`, jobID).Scan(&jobStatus, &nextPollAt); err != nil {
					t.Fatalf("query job failed: %v", err)
				}
				return jobStatus, nextPollAt
			},
			countTableRows: func(t *testing.T, ctx context.Context, table string, auditID uuid.UUID) int {
				return countTableRows(t, ctx, pool, table, auditID)
			},
		})
	})
}

func newRegistryWithRenderer(t *testing.T, renderer domain.PageRenderer) *provider.Registry {
	t.Helper()
	reg, err := provider.NewRegistry(config.APISwapConfig{
		TimeoutMS:      5000,
		FallbackPolicy: config.FallbackPolicyFailClosed,
	}, provider.LocalImplementations{
		PageRenderer: renderer,
	})
	if err != nil {
		t.Fatalf("provider.NewRegistry failed: %v", err)
	}
	return reg
}

type auditHarness struct {
	repo   domain.AuditRepository
	engine *jobs.Engine
	svc    *audit.Service
	clk    *fakeclock.Clock
}

func newAuditHarness(t *testing.T, b badseoBackend, clk *fakeclock.Clock, renderer domain.PageRenderer) *auditHarness {
	t.Helper()
	repo := b.repo
	engine := jobs.NewEngine(b.jobsStore, nil, jobs.EngineConfig{
		Concurrency: 1,
		Clock:       clk.Now,
	})
	reg := newRegistryWithRenderer(t, renderer)
	svc := audit.NewService(audit.ServiceOptions{
		Repo:              repo,
		Projects:          projects.NewService(b.projectRepo),
		JobsEngine:        engine,
		Cache:             filecache.New(t.TempDir()),
		NetGuard:          netguard.NewTestClientAllowLoopback(),
		RegistryProvider:  func() *provider.Registry { return reg },
		AllowLoopback:     true,
		Clock:             clk.Now,
		ThrottleOpts:      []audit.ThrottleOption{audit.WithThrottleClock(clk.Now, clk.Sleep)},
		ChunkSoftDeadline: 90 * time.Second,
	})
	if err := engine.Register(audit.NewSiteAuditJob(svc)); err != nil {
		t.Fatalf("register SiteAuditJob: %v", err)
	}
	return &auditHarness{
		repo:   repo,
		engine: engine,
		svc:    svc,
		clk:    clk,
	}
}

func runAuditToCompletion(
	t *testing.T,
	ctx context.Context,
	b badseoBackend,
	h *auditHarness,
	in audit.StartAuditInput,
) domain.Audit {
	t.Helper()

	started, err := h.svc.StartAudit(ctx, in)
	if err != nil {
		t.Fatalf("StartAudit(%s) failed: %v", in.StartURL, err)
	}

	for step := 0; step < 20; step++ {
		if _, err := h.engine.DrainOnce(ctx, 1); err != nil {
			t.Fatalf("DrainOnce step %d failed: %v", step, err)
		}
		cur, err := h.repo.GetAudit(ctx, in.ProjectID, started.ID)
		if err != nil {
			t.Fatalf("GetAudit step %d failed: %v", step, err)
		}
		if cur.Status.IsTerminal() {
			return cur
		}

		jobStatus, nextPollAt := b.getJobStatusAndPoll(t, ctx, *started.JobID)
		if jobStatus == string(jobs.StatusSleeping) && nextPollAt != nil {
			delta := nextPollAt.Sub(h.clk.Now())
			if delta < 0 {
				delta = 0
			}
			h.clk.Advance(delta + time.Second)
		} else {
			h.clk.Advance(15 * time.Second)
		}
	}

	t.Fatalf("audit %s did not reach terminal state within 20 drain steps", started.ID)
	return domain.Audit{}
}

func listAllAuditIssues(t *testing.T, ctx context.Context, svc *audit.Service, projectID, auditID uuid.UUID) []domain.AuditIssue {
	t.Helper()
	issues, total, err := svc.ListIssues(ctx, projectID, auditID, domain.IssueFilter{
		Page:     1,
		PageSize: 2000,
	})
	if err != nil {
		t.Fatalf("ListIssues failed: %v", err)
	}
	if total != len(issues) {
		t.Fatalf("ListIssues returned %d of %d total rows", len(issues), total)
	}
	return issues
}

func listAllAuditPages(t *testing.T, ctx context.Context, svc *audit.Service, projectID, auditID uuid.UUID) []domain.AuditPageRow {
	t.Helper()
	pages, total, err := svc.ListPages(ctx, projectID, auditID, domain.PageFilter{
		Page:     1,
		PageSize: 2000,
	})
	if err != nil {
		t.Fatalf("ListPages failed: %v", err)
	}
	if total != len(pages) {
		t.Fatalf("ListPages returned %d of %d total rows", len(pages), total)
	}
	return pages
}

func countTableRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string, auditID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table+" WHERE audit_id = $1", auditID).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

type issuePair struct {
	pageURL   string
	issueType string
}

func assertExactIssueSet(t *testing.T, got []domain.AuditIssue, expected map[string][]string) {
	t.Helper()

	wantSet := make(map[issuePair]int)
	for pageURL, types := range expected {
		for _, typ := range types {
			wantSet[issuePair{pageURL: pageURL, issueType: typ}]++
		}
	}

	gotSet := make(map[issuePair]int, len(got))
	for _, iss := range got {
		gotSet[issuePair{pageURL: iss.PageURL, issueType: iss.IssueType}]++
	}

	var missing []string
	for pair, wantCount := range wantSet {
		if gotCount := gotSet[pair]; gotCount < wantCount {
			missing = append(missing, fmt.Sprintf("%s -> %s (want %d, got %d)", pair.pageURL, pair.issueType, wantCount, gotCount))
		}
	}

	var extra []string
	for pair, gotCount := range gotSet {
		if wantCount := wantSet[pair]; gotCount > wantCount {
			extra = append(extra, fmt.Sprintf("%s -> %s (want %d, got %d)", pair.pageURL, pair.issueType, wantCount, gotCount))
		}
	}

	slices.Sort(missing)
	slices.Sort(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("exact issue set mismatch (missing=%d, extra=%d):\nMISSING:\n  %s\nEXTRA:\n  %s",
			len(missing), len(extra),
			strings.Join(missing, "\n  "),
			strings.Join(extra, "\n  "),
		)
	}
}

func makeRenderedHealthyHTML(origin, path, title, h1 string, links []string) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><title>`)
	b.WriteString(title)
	fmt.Fprintf(&b, `</title><meta name="description" content="Rendered healthy technical SEO page description for %s providing sufficient unique context for parity validation in test suite."><link rel="canonical" href="`, path)
	b.WriteString(origin + path)
	b.WriteString(`"></head><body><h1>`)
	b.WriteString(h1)
	b.WriteString(`</h1><p>`)
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "Rendered content section %d for route %s covering indexing crawlability semantic structure metadata verification. ", i, path)
	}
	b.WriteString(`</p><nav>`)
	for _, href := range links {
		fmt.Fprintf(&b, `<a href="%s">Link %s</a> `, href, href)
	}
	b.WriteString(`</nav></body></html>`)
	return b.String()
}

func TestBadSEO_All33RulesExactParity_AndControlsClean(t *testing.T) {
	forEachBadSEOBackend(t, func(t *testing.T, b badseoBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		observedRuleCodes := make(map[string]bool)
		recordRules := func(issues []domain.AuditIssue) {
			for _, iss := range issues {
				observedRuleCodes[iss.IssueType] = true
			}
		}

		// 1. Main Catalog (ModeCatalog): exact (pageURL, issueType) set equality across rules 1-28 + /kitchen-sink + controls.
		t.Run("MainCatalog_ExactParity_AndControlsClean", func(t *testing.T) {
			srv := badseotest.NewServer(badseotest.Options{
				Mode: badseotest.ModeCatalog,
			})
			defer srv.Close()

			origin := srv.URL()
			clk := fakeclock.New(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC).UTC())
			projID := b.createProject(t, "BadSEO Main Catalog", "badseo.local")
			h := newAuditHarness(t, b, clk, nil)

			done := runAuditToCompletion(t, ctx, b, h, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           200,
				LighthouseStrategy: "none",
			})
			if done.Status != domain.AuditStatusCompleted {
				t.Fatalf("main catalog status = %q, want completed (error=%v)", done.Status, done.ErrorDetail)
			}

			issues := listAllAuditIssues(t, ctx, h.svc, projID, done.ID)
			expected := badseotest.ExpectedCatalogIssues(origin)
			assertExactIssueSet(t, issues, expected)
			recordRules(issues)

			// Verify all healthy controls and 6 spaceless-script i18n pages were actually crawled cleanly.
			pages := listAllAuditPages(t, ctx, h.svc, projID, done.ID)
			pageByURL := make(map[string]domain.AuditPageRow, len(pages))
			for _, p := range pages {
				pageByURL[p.URL] = p
			}

			healthy200Controls := []string{
				"/",
				"/privacy",
				"/redirect/trailing-slash/",
				"/status/rate-limited",
				"/i18n/han",
				"/i18n/ja",
				"/i18n/thai",
				"/i18n/lao",
				"/i18n/khmer",
				"/i18n/myanmar",
				"/structure/deep/1",
				"/structure/deep/2",
				"/structure/deep/3",
				"/structure/deep/4",
			}
			for _, path := range healthy200Controls {
				u := origin + path
				row, ok := pageByURL[u]
				if !ok {
					t.Fatalf("healthy control %s was not crawled", u)
				}
				if row.FetchClass != domain.FetchClassOK || row.StatusCode == nil || *row.StatusCode != http.StatusOK {
					t.Fatalf("healthy control %s = (fetchClass=%q, status=%v), want (ok, 200)", u, row.FetchClass, row.StatusCode)
				}
			}

			// Trailing-slash redirect must record 301 without looping.
			tsRow, ok := pageByURL[origin+"/redirect/trailing-slash"]
			if !ok || tsRow.StatusCode == nil || *tsRow.StatusCode != http.StatusMovedPermanently {
				t.Fatalf("/redirect/trailing-slash row = %+v, want 301", tsRow)
			}

			// All 6 i18n spaceless-script pages must have >= 150 segmented words and < 5 ASCII spaces in visible body text.
			httpClient := netguard.NewTestClientAllowLoopback().HTTPClient()
			for _, lang := range []string{"han", "ja", "thai", "lao", "khmer", "myanmar"} {
				u := origin + "/i18n/" + lang
				row := pageByURL[u]
				if row.WordCount < audit.ThinContentWords {
					t.Fatalf("%s WordCount = %d, want >= %d", u, row.WordCount, audit.ThinContentWords)
				}
				resp, err := httpClient.Get(u)
				if err != nil {
					t.Fatalf("GET %s: %v", u, err)
				}
				analysis, _, err := audit.AnalyzeHTML(resp.Body, u, resp.StatusCode, 10, nil)
				_ = resp.Body.Close()
				if err != nil {
					t.Fatalf("AnalyzeHTML(%s): %v", u, err)
				}
				if spaces := strings.Count(analysis.BodyText, " "); spaces >= 5 {
					t.Fatalf("%s visible body text has %d ASCII spaces, want < 5", u, spaces)
				}
				if analysis.WordCount < audit.ThinContentWords {
					t.Fatalf("%s AnalyzeHTML WordCount = %d, want >= %d", u, analysis.WordCount, audit.ThinContentWords)
				}
			}

			// Verify /links/broken-internal-link flags ONLY /status/not-found (404) and NOT /status/blocked.
			brokenLinkCount := 0
			for _, iss := range issues {
				if iss.PageURL == origin+"/links/broken-internal-link" && iss.IssueType == "broken-internal-link" {
					brokenLinkCount++
					var details struct {
						TargetURL    string `json:"targetUrl"`
						TargetStatus int    `json:"targetStatus"`
					}
					if err := json.Unmarshal(iss.DetailsJSON, &details); err != nil {
						t.Fatalf("unmarshal broken-internal-link details: %v", err)
					}
					if details.TargetURL != origin+"/status/not-found" || details.TargetStatus != http.StatusNotFound {
						t.Fatalf("broken-internal-link details = %+v, want targetUrl=%s targetStatus=404", details, origin+"/status/not-found")
					}
				}
			}
			if brokenLinkCount != 1 {
				t.Fatalf("broken-internal-link count on /links/broken-internal-link = %d, want 1", brokenLinkCount)
			}

			// Verify all blocked-target matrix routes were recorded as fetch_class="blocked".
			for _, path := range []string{
				"/status/blocked",
				"/status/blocked-401",
				"/status/blocked-202",
				"/status/blocked-cf-mitigated",
				"/status/blocked-200-cf",
				"/status/blocked-200-imunify",
				"/status/blocked-200-sgcaptcha",
				"/status/blocked-503-challenge",
			} {
				row, exists := pageByURL[origin+path]
				if !exists {
					t.Fatalf("blocked matrix route %s was not crawled", path)
				}
				if row.FetchClass != domain.FetchClassBlocked {
					t.Fatalf("blocked matrix route %s fetch_class = %q, want blocked", path, row.FetchClass)
				}
			}

			// Verify /content/images-missing-alt counts decorative alt="" as valid (3 total, 1 missing).
			imgRow := pageByURL[origin+"/content/images-missing-alt"]
			if imgRow.ImagesTotal != 3 || imgRow.ImagesMissingAlt != 1 {
				t.Fatalf("/content/images-missing-alt images = (total=%d, missingAlt=%d), want (3, 1)", imgRow.ImagesTotal, imgRow.ImagesMissingAlt)
			}

			// Verify /structure/deep/treasure has crawl_depth == 5.
			treasureID := domain.DeterministicAuditRowID(done.ID.String(), origin+"/structure/deep/treasure")
			treasureDetail, err := h.svc.GetPageDetail(ctx, projID, done.ID, treasureID)
			if err != nil {
				t.Fatalf("GetPageDetail(treasure): %v", err)
			}
			if treasureDetail.Page.CrawlDepth == nil || *treasureDetail.Page.CrawlDepth != 5 {
				t.Fatalf("/structure/deep/treasure crawlDepth = %v, want 5", treasureDetail.Page.CrawlDepth)
			}

			// Verify transient tables were purged cleanly post-finalize.
			if n := b.countTableRows(t, ctx, "public.audit_frontier", done.ID); n != 0 {
				t.Fatalf("audit_frontier count after finalize = %d, want 0", n)
			}
			if n := b.countTableRows(t, ctx, "public.audit_page_links", done.ID); n != 0 {
				t.Fatalf("audit_page_links count after finalize = %d, want 0", n)
			}
		})

		// 2. Sub-Suite A (ModeJSShell): Rule 29 (javascript-rendering-suspected), short-circuit + orphan suppression + render recovery.
		t.Run("SubSuiteA_JSShell_ShortCircuit_OrphanSuppression_AndRenderRecovery", func(t *testing.T) {
			srv := badseotest.NewServer(badseotest.Options{
				Mode: badseotest.ModeJSShell,
			})
			defer srv.Close()

			origin := srv.URL()
			projID := b.createProject(t, "BadSEO SubSuite A", "badseo-a.local")

			// Run 1: Without JS renderer -> ONLY javascript-rendering-suspected on /render/js-shell; /structure/orphan suppressed.
			clk1 := fakeclock.New(time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC).UTC())
			h1 := newAuditHarness(t, b, clk1, nil)
			a1 := runAuditToCompletion(t, ctx, b, h1, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
			})
			if a1.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteA run 1 status = %q, want completed", a1.Status)
			}
			issues1 := listAllAuditIssues(t, ctx, h1.svc, projID, a1.ID)
			assertExactIssueSet(t, issues1, map[string][]string{
				origin + "/render/js-shell": {"javascript-rendering-suspected"},
			})
			recordRules(issues1)

			// Run 2: With fake PageRenderer -> resolves shell (zero javascript-rendering-suspected) and re-enables orphan check.
			clk2 := fakeclock.New(time.Date(2026, 11, 25, 11, 30, 0, 0, time.UTC).UTC())
			renderer := fakePageRenderer{
				fn: func(_ context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
					var htmlBody string
					switch req.Payload.URL {
					case origin + "/":
						htmlBody = makeRenderedHealthyHTML(origin, "/", "JS Shell Suite Home Page Title", "Home", []string{"/render/js-shell"})
					case origin + "/render/js-shell":
						htmlBody = makeRenderedHealthyHTML(origin, "/render/js-shell", "Hydrated SPA Application Page Title", "Hydrated SPA", []string{"/"})
					case origin + "/structure/orphan":
						htmlBody = makeRenderedHealthyHTML(origin, "/structure/orphan", "JS Shell Suite Orphan Page Title", "Orphan", []string{"/"})
					default:
						htmlBody = makeRenderedHealthyHTML(origin, "/fallback", "Fallback Rendered Page Title", "Fallback", []string{"/"})
					}
					return domain.PageRenderResponse{
						Status: domain.StatusOK,
						Result: domain.PageRenderResult{
							FinalURL:   req.Payload.URL,
							StatusCode: http.StatusOK,
							HTML:       htmlBody,
						},
					}, nil
				},
			}
			h2 := newAuditHarness(t, b, clk2, renderer)
			a2 := runAuditToCompletion(t, ctx, b, h2, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
				RenderJavaScript:   true,
			})
			if a2.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteA run 2 status = %q, want completed", a2.Status)
			}
			issues2 := listAllAuditIssues(t, ctx, h2.svc, projID, a2.ID)
			assertExactIssueSet(t, issues2, map[string][]string{
				origin + "/structure/orphan": {"orphan-page"},
			})

			shellPageID := domain.DeterministicAuditRowID(a2.ID.String(), origin+"/render/js-shell")
			shellDetail, err := h2.svc.GetPageDetail(ctx, projID, a2.ID, shellPageID)
			if err != nil {
				t.Fatalf("GetPageDetail(js-shell) after render: %v", err)
			}
			if shellDetail.Page.Title == nil || *shellDetail.Page.Title != "Hydrated SPA Application Page Title" {
				t.Fatalf("rendered /render/js-shell title = %v, want hydrated title", shellDetail.Page.Title)
			}
			if shellDetail.Page.WordCount < audit.ThinContentWords {
				t.Fatalf("rendered /render/js-shell WordCount = %d, want >= %d", shellDetail.Page.WordCount, audit.ThinContentWords)
			}
		})

		// 3. Sub-Suite B (ModeSustained429): Rule 30 (crawl-rate-limited) via 3 consecutive 429s + >2h sleeping cooldown.
		t.Run("SubSuiteB_Sustained429_ThreeRefusals_AndLongCooldownSleep", func(t *testing.T) {
			srv := badseotest.NewServer(badseotest.Options{
				Mode: badseotest.ModeSustained429,
			})
			defer srv.Close()

			origin := srv.URL()
			projID := b.createProject(t, "BadSEO SubSuite B", "badseo-b.local")

			// B1: 3 consecutive always-429 URLs emit audit-level crawl-rate-limited.
			clk1 := fakeclock.New(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC).UTC())
			h1 := newAuditHarness(t, b, clk1, nil)
			a1 := runAuditToCompletion(t, ctx, b, h1, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
			})
			if a1.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteB B1 status = %q, want completed", a1.Status)
			}
			issues1 := listAllAuditIssues(t, ctx, h1.svc, projID, a1.ID)
			recordRules(issues1)

			sawStop := false
			for _, iss := range issues1 {
				if iss.IssueType == "orphan-page" {
					t.Fatalf("SubSuiteB B1 must suppress orphan-page, got %+v", iss)
				}
				if iss.IssueType == "crawl-rate-limited" && iss.PageID == nil && iss.PageURL == origin+"/" {
					sawStop = true
				}
			}
			if !sawStop {
				t.Fatalf("SubSuiteB B1 missing audit-level crawl-rate-limited issue, got %+v", issues1)
			}

			// B2: Long Retry-After puts job into sleeping state, then waking hits >2h cumulative cooldown -> crawl-rate-limited.
			clk2 := fakeclock.New(time.Date(2026, 11, 25, 12, 30, 0, 0, time.UTC).UTC())
			h2 := newAuditHarness(t, b, clk2, nil)
			started2, err := h2.svc.StartAudit(ctx, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/long-retry-root",
				MaxPages:           20,
				LighthouseStrategy: "none",
			})
			if err != nil {
				t.Fatalf("SubSuiteB B2 StartAudit failed: %v", err)
			}
			if _, err := h2.engine.DrainOnce(ctx, 1); err != nil {
				t.Fatalf("SubSuiteB B2 DrainOnce pass 1 failed: %v", err)
			}

			jobStatus, nextPollAt := b.getJobStatusAndPoll(t, ctx, *started2.JobID)
			if jobStatus != string(jobs.StatusSleeping) || nextPollAt == nil || !nextPollAt.After(clk2.Now()) {
				t.Fatalf("SubSuiteB B2 job = (status=%q, next_poll_at=%v), want sleeping with future next_poll_at after %v", jobStatus, nextPollAt, clk2.Now())
			}

			// Advance fake clock past next_poll_at so chunk 2 wakes, recovers /long-retry/1, then hits >2h cooldown on /long-retry/2.
			clk2.Advance(nextPollAt.Sub(clk2.Now()) + time.Second)
			if _, err := h2.engine.DrainOnce(ctx, 1); err != nil {
				t.Fatalf("SubSuiteB B2 DrainOnce pass 2 failed: %v", err)
			}

			after2, err := h2.repo.GetAudit(ctx, projID, started2.ID)
			if err != nil {
				t.Fatalf("SubSuiteB B2 GetAudit failed: %v", err)
			}
			if after2.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteB B2 status = %q, want completed", after2.Status)
			}
			issues2 := listAllAuditIssues(t, ctx, h2.svc, projID, started2.ID)
			recordRules(issues2)
			sawStop2 := false
			for _, iss := range issues2 {
				if iss.IssueType == "crawl-rate-limited" && iss.PageID == nil && iss.PageURL == origin+"/long-retry-root" {
					sawStop2 = true
				}
			}
			if !sawStop2 {
				t.Fatalf("SubSuiteB B2 missing crawl-rate-limited after >2h cooldown, got %+v", issues2)
			}
		})

		// 4. Sub-Suite C (ModeRenderedTimeLimit): Rule 31 (crawl-time-limit) when fake clock > 22h.
		t.Run("SubSuiteC_RenderedTimeLimit", func(t *testing.T) {
			srv := badseotest.NewServer(badseotest.Options{
				Mode: badseotest.ModeRenderedTimeLimit,
			})
			defer srv.Close()

			origin := srv.URL()
			clk := fakeclock.New(time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC).UTC())
			projID := b.createProject(t, "BadSEO SubSuite C", "badseo-c.local")
			renderer := fakePageRenderer{
				fn: func(_ context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
					if req.Payload.URL == origin+"/" {
						clk.Advance(22*time.Hour + time.Minute)
						return domain.PageRenderResponse{
							Status: domain.StatusOK,
							Result: domain.PageRenderResult{
								FinalURL:   req.Payload.URL,
								StatusCode: http.StatusOK,
								HTML:       makeRenderedHealthyHTML(origin, "/", "Rendered Time Cap Home Title", "Time Cap", []string{"/p/1", "/p/2", "/p/3"}),
							},
						}, nil
					}
					return domain.PageRenderResponse{
						Status: domain.StatusOK,
						Result: domain.PageRenderResult{
							FinalURL:   req.Payload.URL,
							StatusCode: http.StatusOK,
							HTML:       makeRenderedHealthyHTML(origin, "/p/other", "Rendered Time Cap Child Title", "Child", []string{"/"}),
						},
					}, nil
				},
			}
			h := newAuditHarness(t, b, clk, renderer)
			done := runAuditToCompletion(t, ctx, b, h, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
				RenderJavaScript:   true,
			})
			if done.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteC status = %q, want completed", done.Status)
			}

			issues := listAllAuditIssues(t, ctx, h.svc, projID, done.ID)
			assertExactIssueSet(t, issues, map[string][]string{
				origin + "/": {"crawl-time-limit"},
			})
			if issues[0].PageID != nil {
				t.Fatalf("crawl-time-limit must be audit-level (PageID == nil), got %v", *issues[0].PageID)
			}
			recordRules(issues)
		})

		// 5. Sub-Suite D (ModeRenderedCreditCap): Rule 32 (crawl-credits-exhausted) on domain.ErrRemoteQuota.
		t.Run("SubSuiteD_RenderedCreditCap", func(t *testing.T) {
			srv := badseotest.NewServer(badseotest.Options{
				Mode: badseotest.ModeRenderedCreditCap,
			})
			defer srv.Close()

			origin := srv.URL()
			clk := fakeclock.New(time.Date(2026, 11, 25, 14, 0, 0, 0, time.UTC).UTC())
			projID := b.createProject(t, "BadSEO SubSuite D", "badseo-d.local")
			renderer := fakePageRenderer{
				fn: func(_ context.Context, req domain.PageRenderRequest) (domain.PageRenderResponse, error) {
					if req.Payload.URL == origin+"/" {
						return domain.PageRenderResponse{
							Status: domain.StatusOK,
							Result: domain.PageRenderResult{
								FinalURL:   req.Payload.URL,
								StatusCode: http.StatusOK,
								HTML:       makeRenderedHealthyHTML(origin, "/", "Rendered Credit Cap Home Title", "Credit Cap", []string{"/p/1", "/p/2", "/p/3"}),
							},
						}, nil
					}
					return domain.PageRenderResponse{}, domain.ErrRemoteQuota
				},
			}
			h := newAuditHarness(t, b, clk, renderer)
			done := runAuditToCompletion(t, ctx, b, h, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           20,
				LighthouseStrategy: "none",
				RenderJavaScript:   true,
			})
			if done.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteD status = %q, want completed", done.Status)
			}

			issues := listAllAuditIssues(t, ctx, h.svc, projID, done.ID)
			assertExactIssueSet(t, issues, map[string][]string{
				origin + "/": {"crawl-credits-exhausted"},
			})
			if issues[0].PageID != nil {
				t.Fatalf("crawl-credits-exhausted must be audit-level (PageID == nil), got %v", *issues[0].PageID)
			}
			recordRules(issues)
		})

		// 6. Sub-Suite E (ModeSitemapTrap): Rule 33 (crawl-page-limit), 10/10 Sitemap URLs crawled, zero orphan-page.
		t.Run("SubSuiteE_SitemapTrap_PageLimit_AndBudgetProtection", func(t *testing.T) {
			srv := badseotest.NewServer(badseotest.Options{
				Mode: badseotest.ModeSitemapTrap,
			})
			defer srv.Close()

			origin := srv.URL()
			clk := fakeclock.New(time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC).UTC())
			projID := b.createProject(t, "BadSEO SubSuite E", "badseo-e.local")
			h := newAuditHarness(t, b, clk, nil)
			done := runAuditToCompletion(t, ctx, b, h, audit.StartAuditInput{
				ProjectID:          projID,
				StartURL:           origin + "/",
				MaxPages:           15,
				LighthouseStrategy: "none",
			})
			if done.Status != domain.AuditStatusCompleted {
				t.Fatalf("SubSuiteE status = %q, want completed", done.Status)
			}

			issues := listAllAuditIssues(t, ctx, h.svc, projID, done.ID)
			assertExactIssueSet(t, issues, map[string][]string{
				origin + "/": {"crawl-page-limit"},
			})
			if issues[0].PageID != nil {
				t.Fatalf("crawl-page-limit must be audit-level (PageID == nil), got %v", *issues[0].PageID)
			}
			var details struct {
				PagesCrawled   int `json:"pagesCrawled"`
				URLsNotCrawled int `json:"urlsNotCrawled"`
			}
			if err := json.Unmarshal(issues[0].DetailsJSON, &details); err != nil {
				t.Fatalf("unmarshal crawl-page-limit details: %v", err)
			}
			if details.PagesCrawled != 15 || details.URLsNotCrawled <= 0 {
				t.Fatalf("crawl-page-limit details = %+v, want pagesCrawled=15 urlsNotCrawled>0", details)
			}
			recordRules(issues)

			// Verify all 10/10 Sitemap URLs were crawled despite 200 /tag/<i> trap links.
			pages := listAllAuditPages(t, ctx, h.svc, projID, done.ID)
			if len(pages) != 15 {
				t.Fatalf("SubSuiteE crawled %d pages, want 15", len(pages))
			}
			crawledSet := make(map[string]bool, len(pages))
			for _, p := range pages {
				crawledSet[p.URL] = true
			}
			for i := 1; i <= 10; i++ {
				smURL := fmt.Sprintf("%s/sitemap-page/%d", origin, i)
				if !crawledSet[smURL] {
					t.Fatalf("sitemap URL %s was NOT crawled under maxPages=15 sitemap budget protection", smURL)
				}
			}
		})

		// 7. Union across Main Catalog + Sub-Suites A-E MUST cover all 33/33 domain.AllAuditRules() codes!
		allRules := domain.AllAuditRules()
		if len(allRules) != 33 {
			t.Fatalf("domain.AllAuditRules() length = %d, want 33", len(allRules))
		}

		canonicalSet := make(map[string]bool, len(allRules))
		var missingRules []string
		for _, spec := range allRules {
			canonicalSet[spec.Code] = true
			if !observedRuleCodes[spec.Code] {
				missingRules = append(missingRules, spec.Code)
			}
		}
		var extraRules []string
		for code := range observedRuleCodes {
			if !canonicalSet[code] {
				extraRules = append(extraRules, code)
			}
		}
		slices.Sort(missingRules)
		slices.Sort(extraRules)
		if len(missingRules) > 0 || len(extraRules) > 0 {
			t.Fatalf("33/33 rule union mismatch (observed=%d, missing=%v, extra=%v)", len(observedRuleCodes), missingRules, extraRules)
		}
	})
}
