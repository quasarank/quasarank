package sqlite_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

func openAuditTestSQLite(t *testing.T) *sqlite.DB {
	t.Helper()
	dbPath := testutil.NewTempSQLitePath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp failed: %v", err)
	}
	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite.OpenDB failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func insertAuditTestProjectSQLite(t *testing.T, db *sqlite.DB, archived bool) uuid.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	projID := uuid.New()
	var archivedAt any
	if archived {
		archivedAt = sqlite.FormatTime(time.Now().UTC())
	}
	now := sqlite.FormatTime(time.Now().UTC())
	if _, err := db.WriteDB().ExecContext(ctx, `
		INSERT INTO projects (id, name, domain, archived_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, projID.String(), "Audit Repo Test "+projID.String()[:8], "auditrepo.example.com", archivedAt, now, now); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	return projID
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func TestAuditRepository_CreateWithJob_ActiveProjectGuard(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Missing project -> ErrNotFound
	_, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: uuid.New(),
		StartURL:  "https://example.com/",
		Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "none"},
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("CreateAuditWithJob(missing project) error = %v, want ErrNotFound", err)
	}

	// Archived project -> ErrNotFound
	archivedProjID := insertAuditTestProjectSQLite(t, db, true)
	_, err = repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: archivedProjID,
		StartURL:  "https://example.com/",
		Config:    domain.AuditConfig{MaxPages: 50, LighthouseStrategy: "none"},
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("CreateAuditWithJob(archived project) error = %v, want ErrNotFound", err)
	}

	// Empty StartURL -> ErrValidation
	projID := insertAuditTestProjectSQLite(t, db, false)
	if _, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "   \x00  ",
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("CreateAuditWithJob(empty startUrl) error = %v, want ErrValidation", err)
	}

	// Active project -> creates both jobs and audits atomically.
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID:  projID,
		StartURL:   "https://example.com/\x00clean",
		Config:     domain.AuditConfig{MaxPages: 25, LighthouseStrategy: "none", ExcludePaths: []string{"/tmp/*"}},
		PagesTotal: 25,
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob(active project) failed: %v", err)
	}
	if audit.JobID == nil || *audit.JobID == uuid.Nil {
		t.Fatalf("expected non-nil JobID, got %v", audit.JobID)
	}
	if audit.StartURL != "https://example.com/clean" {
		t.Fatalf("StartURL = %q, want NUL-stripped value", audit.StartURL)
	}
	if audit.Status != domain.AuditStatusRunning || audit.CurrentPhase != domain.AuditPhaseStartProbe {
		t.Fatalf("unexpected initial state: status=%q phase=%q", audit.Status, audit.CurrentPhase)
	}
	if audit.StartedAt.IsZero() || audit.StartedAt.Location() != time.UTC {
		t.Fatalf("StartedAt = %v, want non-zero UTC timestamp", audit.StartedAt)
	}

	var jobType, jobStatus, payloadRaw string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT job_type, status, payload_json FROM jobs WHERE id = ?`, audit.JobID.String()).
		Scan(&jobType, &jobStatus, &payloadRaw); err != nil {
		t.Fatalf("query created job: %v", err)
	}
	if jobType != "site_audit" || jobStatus != "queued" {
		t.Fatalf("created job = (%q, %q), want (site_audit, queued)", jobType, jobStatus)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(payloadRaw), &payload); err != nil {
		t.Fatalf("unmarshal job payload: %v", err)
	}
	if len(payload) != 2 || payload["audit_id"] != audit.ID.String() || payload["project_id"] != projID.String() {
		t.Fatalf("unexpected job payload_json: %v", payload)
	}

	resolvedProjID, err := repo.ResolveAuditProjectID(ctx, audit.ID)
	if err != nil || resolvedProjID != projID {
		t.Fatalf("ResolveAuditProjectID = (%s, %v), want %s", resolvedProjID, err, projID)
	}
	if _, err := repo.ResolveAuditProjectID(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("ResolveAuditProjectID(missing) error = %v, want ErrNotFound", err)
	}
}

func TestAuditRepository_ClaimChunk_SitemapBudgetProtection(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://budget.test/",
		Config:    domain.AuditConfig{MaxPages: 5, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	sitemapURLs := []string{
		"https://budget.test/sm-1",
		"https://budget.test/sm-2",
		"https://budget.test/sm-3",
	}
	seeded, err := repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
		AuditID:     audit.ID,
		SitemapURLs: sitemapURLs,
		MaxPages:    5,
	})
	if err != nil {
		t.Fatalf("SaveDiscoveryAndSeedFrontier failed: %v", err)
	}
	if seeded != 3 {
		t.Fatalf("seeded = %d, want 3", seeded)
	}

	linkDiscovered := make([]domain.DiscoveredURL, 0, 10)
	for i := 1; i <= 10; i++ {
		linkDiscovered = append(linkDiscovered, domain.DiscoveredURL{
			URL:   fmt.Sprintf("https://budget.test/tag/%d", i),
			Depth: intPtr(1),
		})
	}
	stats, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Discovered: linkDiscovered,
	})
	if err != nil {
		t.Fatalf("RecordBatch(discovered) failed: %v", err)
	}
	if stats.Pending != 13 {
		t.Fatalf("stats.Pending = %d, want 13", stats.Pending)
	}

	maxPages := 5
	claimedSitemap := 0
	claimedNonSitemap := 0
	for chunkNo := 1; chunkNo <= maxPages; chunkNo++ {
		pagesLeft := maxPages - (chunkNo - 1)
		chunk, err := repo.ClaimChunk(ctx, audit.ID, chunkNo, 1, pagesLeft)
		if err != nil {
			t.Fatalf("ClaimChunk(chunk=%d) failed: %v", chunkNo, err)
		}
		if chunk.IsRetry || len(chunk.URLs) != 1 {
			t.Fatalf("chunk %d = (%+v), want 1 fresh URL", chunkNo, chunk)
		}
		u := chunk.URLs[0]
		if u.InSitemap {
			claimedSitemap++
		} else {
			claimedNonSitemap++
			if chunkNo > 2 {
				t.Fatalf("chunk %d claimed non-sitemap URL %q instead of reserving last 3 slots for sitemap", chunkNo, u.URL)
			}
		}
		if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
			CrawledURLs: []string{u.URL},
		}); err != nil {
			t.Fatalf("mark crawled chunk %d: %v", chunkNo, err)
		}
	}

	if claimedNonSitemap != 2 || claimedSitemap != 3 {
		t.Fatalf("claimed breakdown = (%d non-sitemap, %d sitemap), want (2, 3)", claimedNonSitemap, claimedSitemap)
	}
}

func TestAuditRepository_ClaimChunk_CrashRetryIdempotency(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://retry.test/",
		Config:    domain.AuditConfig{MaxPages: 20, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	startURL := "https://retry.test/"
	_, err = repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
		AuditID:  audit.ID,
		StartURL: &startURL,
		SitemapURLs: []string{
			"https://retry.test/",
			"https://retry.test/a",
			"https://retry.test/b",
			"https://retry.test/c",
		},
		MaxPages: 20,
	})
	if err != nil {
		t.Fatalf("SaveDiscoveryAndSeedFrontier failed: %v", err)
	}

	// First claim of chunk 1 -> fresh (IsRetry == false), 2 URLs (link startURL first, then sitemap /a).
	first, err := repo.ClaimChunk(ctx, audit.ID, 1, 2, 20)
	if err != nil {
		t.Fatalf("first ClaimChunk failed: %v", err)
	}
	if first.IsRetry || len(first.URLs) != 2 {
		t.Fatalf("first ClaimChunk = (IsRetry=%v, len=%d), want (false, 2)", first.IsRetry, len(first.URLs))
	}
	if first.URLs[0].URL != "https://retry.test/" || !first.URLs[0].InSitemap || first.URLs[0].Depth == nil || *first.URLs[0].Depth != 0 {
		t.Fatalf("first claimed URL = %+v, want startURL with depth=0 in_sitemap=true", first.URLs[0])
	}

	// Crash before crawling -> re-calling chunk 1 returns identical leased URLs with IsRetry == true.
	retry1, err := repo.ClaimChunk(ctx, audit.ID, 1, 2, 20)
	if err != nil {
		t.Fatalf("retry ClaimChunk (leased) failed: %v", err)
	}
	if !retry1.IsRetry || len(retry1.URLs) != 2 {
		t.Fatalf("retry ClaimChunk (leased) = (IsRetry=%v, len=%d), want (true, 2)", retry1.IsRetry, len(retry1.URLs))
	}
	if retry1.URLs[0].URL != first.URLs[0].URL || retry1.URLs[1].URL != first.URLs[1].URL {
		t.Fatalf("retry URLs = %+v, want %+v", retry1.URLs, first.URLs)
	}

	// Mark chunk 1 URLs crawled -> re-calling chunk 1 returns empty slice + IsRetry == true.
	if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		CrawledURLs: []string{first.URLs[0].URL, first.URLs[1].URL},
	}); err != nil {
		t.Fatalf("RecordBatch(crawled) failed: %v", err)
	}

	retry2, err := repo.ClaimChunk(ctx, audit.ID, 1, 2, 18)
	if err != nil {
		t.Fatalf("retry ClaimChunk (already crawled) failed: %v", err)
	}
	if !retry2.IsRetry || len(retry2.URLs) != 0 {
		t.Fatalf("retry ClaimChunk (already crawled) = (IsRetry=%v, len=%d), want (true, 0)", retry2.IsRetry, len(retry2.URLs))
	}

	// Releasing leased URLs returns them to pending with chunk_no = NULL.
	chunk2, err := repo.ClaimChunk(ctx, audit.ID, 2, 2, 18)
	if err != nil || len(chunk2.URLs) != 2 {
		t.Fatalf("ClaimChunk(chunk=2) = (%+v, %v), want 2 URLs", chunk2, err)
	}
	if err := repo.ReleaseLeasedURLs(ctx, audit.ID, []string{chunk2.URLs[1].URL}); err != nil {
		t.Fatalf("ReleaseLeasedURLs failed: %v", err)
	}
	stats, err := repo.GetFrontierStats(ctx, audit.ID)
	if err != nil {
		t.Fatalf("GetFrontierStats failed: %v", err)
	}
	if stats.Attempted != 2 || stats.Leased != 1 || stats.Pending != 1 || stats.Seen != 4 {
		t.Fatalf("unexpected FrontierStats: %+v", stats)
	}
}

func TestAuditRepository_CompletePurgesTemp_AndCancelRefusal_AndQueries(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)

	// --- Scenario A: Cancelled audit cannot be overwritten by CompleteAuditAndPurgeTemp ---
	auditCancelled, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://cancel.test/",
		Config:    domain.AuditConfig{MaxPages: 20, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob(cancelled) failed: %v", err)
	}
	cStart := "https://cancel.test/"
	if _, err := repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
		AuditID:  auditCancelled.ID,
		StartURL: &cStart,
		MaxPages: 20,
	}); err != nil {
		t.Fatalf("seed cancelled audit failed: %v", err)
	}
	cancelledRow, err := repo.CancelAuditAndPurgeTemp(ctx, projID, auditCancelled.ID)
	if err != nil {
		t.Fatalf("CancelAuditAndPurgeTemp failed: %v", err)
	}
	if cancelledRow.Status != domain.AuditStatusCancelled || cancelledRow.CurrentPhase != domain.AuditPhaseCancelled || cancelledRow.CompletedAt == nil {
		t.Fatalf("cancelledRow = (%q, %q, completedAt=%v), want (cancelled, cancelled, non-nil)", cancelledRow.Status, cancelledRow.CurrentPhase, cancelledRow.CompletedAt)
	}

	if _, err := repo.CancelAuditAndPurgeTemp(ctx, projID, auditCancelled.ID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second CancelAuditAndPurgeTemp error = %v, want ErrConflict", err)
	}

	completed, err := repo.CompleteAuditAndPurgeTemp(ctx, auditCancelled.ID, 1)
	if err != nil {
		t.Fatalf("CompleteAuditAndPurgeTemp(cancelled) failed: %v", err)
	}
	if completed {
		t.Fatal("CompleteAuditAndPurgeTemp on cancelled audit returned completed=true, want false")
	}
	reloadedCancelled, err := repo.GetAudit(ctx, projID, auditCancelled.ID)
	if err != nil {
		t.Fatalf("GetAudit(cancelled) failed: %v", err)
	}
	if reloadedCancelled.Status != domain.AuditStatusCancelled {
		t.Fatalf("cancelled audit status overwritten to %q", reloadedCancelled.Status)
	}

	// --- Scenario B: Full lifecycle, live links, finalize inputs, complete purge, queries, delete ---
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://example.test/",
		Config:    domain.AuditConfig{MaxPages: 20, LighthouseStrategy: "auto"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob(main) failed: %v", err)
	}

	if err := repo.UpdateProbeResult(ctx, audit.ID, "https://www.example.test/", domain.AuditConfig{
		MaxPages:           20,
		LighthouseStrategy: "auto",
	}, domain.AuditPhaseDiscovery); err != nil {
		t.Fatalf("UpdateProbeResult failed: %v", err)
	}

	startURL := "https://www.example.test/"
	robots := "User-agent: *\x00\nAllow: /\n"
	if _, err := repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
		AuditID:     audit.ID,
		RobotsTxt:   &robots,
		StartURL:    &startURL,
		SitemapURLs: []string{"https://www.example.test/", "https://www.example.test/about", "https://www.example.test/about"},
		MaxPages:    20,
	}); err != nil {
		t.Fatalf("SaveDiscoveryAndSeedFrontier failed: %v", err)
	}

	p1ID := domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/")
	p2ID := domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/about")
	p3ID := domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/robots.txt")

	_, err = repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		CrawledURLs: []string{
			"https://www.example.test/",
			"https://www.example.test/about",
			"https://www.example.test/robots.txt",
		},
		Pages: []domain.AuditPage{
			{
				ID: p1ID, AuditID: audit.ID, URL: "https://www.example.test/",
				StatusCode: intPtr(200), Title: strPtr("Home\x00 Page"), MetaDescription: strPtr("Welcome"),
				CanonicalURL: strPtr("https://www.example.test/"), H1Count: 1, WordCount: 250,
				ImagesTotal: 2, ImagesMissingAlt: 0, InternalLinkCount: 1, ExternalLinkCount: 0,
				HasStructuredData: true, IsIndexable: true, CrawlDepth: intPtr(0), InSitemap: true,
				ContentHash: strPtr("hash1"), FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(120),
			},
			{
				ID: p2ID, AuditID: audit.ID, URL: "https://www.example.test/about",
				StatusCode: intPtr(200), Title: nil, MetaDescription: nil,
				H1Count: 0, WordCount: 10, ImagesTotal: 3, ImagesMissingAlt: 2,
				InternalLinkCount: 1, ExternalLinkCount: 0, HasStructuredData: false, IsIndexable: true,
				CrawlDepth: intPtr(1), InSitemap: true, ContentHash: strPtr("hash2"),
				FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(300),
			},
			{
				ID: p3ID, AuditID: audit.ID, URL: "https://www.example.test/robots.txt",
				StatusCode: intPtr(200), Title: nil,
				FetchClass: domain.FetchClassOK, IsIndexable: true, ResponseTimeMs: intPtr(30),
			},
		},
		Issues: []domain.AuditIssue{
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/about", "missing-title", ""),
				AuditID: audit.ID, PageID: &p2ID, PageURL: "https://www.example.test/about",
				IssueType: "missing-title", Severity: domain.IssueSeverityCritical,
			},
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/about", "thin-content", ""),
				AuditID: audit.ID, PageID: &p2ID, PageURL: "https://www.example.test/about",
				IssueType: "thin-content", Severity: domain.IssueSeverityWarning,
				DetailsJSON: json.RawMessage(`{"wordCount":10}`),
			},
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/", "deep-page", ""),
				AuditID: audit.ID, PageID: &p1ID, PageURL: "https://www.example.test/",
				IssueType: "deep-page", Severity: domain.IssueSeverityInfo,
				DetailsJSON: json.RawMessage(`{"crawlDepth":5}`),
			},
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://www.example.test/about", "javascript-rendering-suspected", ""),
				AuditID: audit.ID, PageID: &p2ID, PageURL: "https://www.example.test/about",
				IssueType: "javascript-rendering-suspected", Severity: domain.IssueSeverityWarning,
			},
		},
		Links: []domain.AuditPageLinkRow{
			{AuditID: audit.ID, PageID: p1ID, URL: "https://www.example.test/", Targets: []string{"https://www.example.test/about"}},
			{AuditID: audit.ID, PageID: p2ID, URL: "https://www.example.test/about", Targets: []string{"https://www.example.test/about", "https://www.example.test/"}},
		},
	})
	if err != nil {
		t.Fatalf("RecordBatch(main) failed: %v", err)
	}

	// QueryLivePageLinks before purge returns live inlinks (via json_each, excluding self-link) & outlinks.
	inlinks, outlinks, hasRows, err := repo.QueryLivePageLinks(ctx, audit.ID, p2ID, "https://www.example.test/about", 50)
	if err != nil {
		t.Fatalf("QueryLivePageLinks failed: %v", err)
	}
	if !hasRows || len(inlinks) != 1 || inlinks[0] != "https://www.example.test/" || len(outlinks) != 2 {
		t.Fatalf("QueryLivePageLinks = (in=%v, out=%v, hasRows=%v), want 1 non-self inlink & 2 outlinks", inlinks, outlinks, hasRows)
	}

	// Bounded limit on QueryLivePageLinks
	_, outLimited, _, err := repo.QueryLivePageLinks(ctx, audit.ID, p2ID, "https://www.example.test/about", 1)
	if err != nil || len(outLimited) != 1 {
		t.Fatalf("QueryLivePageLinks(limit=1) outlinks = %v err=%v, want len 1", outLimited, err)
	}

	// Insert a Lighthouse row to verify GetSummary, GetPageByID, GetLighthouse, and DeleteAudit cache keys.
	perf := 92
	lcp := 1234.5
	if err := repo.UpsertLighthouseResult(ctx, domain.AuditLighthouseResult{
		AuditID:          audit.ID,
		PageID:           p1ID,
		Strategy:         "mobile",
		PerformanceScore: &perf,
		LCPMs:            &lcp,
		CacheKey:         strPtr("lh-cache-key-1"),
		PayloadSizeBytes: intPtr(4096),
	}); err != nil {
		t.Fatalf("UpsertLighthouseResult failed: %v", err)
	}

	// LoadFinalizeInputs checks slim pages, links, and shellPageIDs.
	slimPages, linkRows, shellIDs, err := repo.LoadFinalizeInputs(ctx, audit.ID)
	if err != nil {
		t.Fatalf("LoadFinalizeInputs failed: %v", err)
	}
	if len(slimPages) != 3 || len(linkRows) != 2 || len(shellIDs) != 1 || !shellIDs[p2ID] {
		t.Fatalf("LoadFinalizeInputs = (%d pages, %d links, shells=%v), want (3, 2, {%s:true})", len(slimPages), len(linkRows), shellIDs, p2ID)
	}

	// CompleteAuditAndPurgeTemp completes audit and purges BOTH audit_frontier and audit_page_links.
	ok, err := repo.CompleteAuditAndPurgeTemp(ctx, audit.ID, 3)
	if err != nil || !ok {
		t.Fatalf("CompleteAuditAndPurgeTemp = (%v, %v), want (true, nil)", ok, err)
	}

	var frontierCount, linkCount int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_frontier WHERE audit_id = ?`, audit.ID.String()).Scan(&frontierCount); err != nil {
		t.Fatalf("count audit_frontier: %v", err)
	}
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_page_links WHERE audit_id = ?`, audit.ID.String()).Scan(&linkCount); err != nil {
		t.Fatalf("count audit_page_links: %v", err)
	}
	if frontierCount != 0 || linkCount != 0 {
		t.Fatalf("post-complete temp counts = (frontier=%d, links=%d), want (0, 0)", frontierCount, linkCount)
	}

	// QueryLivePageLinks after purge reports hasRows == false.
	_, _, hasRowsAfter, err := repo.QueryLivePageLinks(ctx, audit.ID, p2ID, "https://www.example.test/about", 50)
	if err != nil || hasRowsAfter {
		t.Fatalf("QueryLivePageLinks after purge = (hasRows=%v, err=%v), want (false, nil)", hasRowsAfter, err)
	}

	// Verify ListPages computed missingTitle.
	pageRows, totalPages, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{
		Sort:  "url",
		Order: "asc",
	})
	if err != nil {
		t.Fatalf("ListPages failed: %v", err)
	}
	if totalPages != 3 || len(pageRows) != 3 {
		t.Fatalf("ListPages = (%d rows, total=%d), want (3, 3)", len(pageRows), totalPages)
	}
	missingTitleByURL := make(map[string]bool, len(pageRows))
	for _, r := range pageRows {
		missingTitleByURL[r.URL] = r.MissingTitle
	}
	if !missingTitleByURL["https://www.example.test/about"] {
		t.Fatal("expected /about to have MissingTitle=true")
	}
	if missingTitleByURL["https://www.example.test/robots.txt"] {
		t.Fatal("expected /robots.txt without missing-title issue to have MissingTitle=false")
	}

	// Invalid sort column rejected with ErrValidation (SQL injection guard).
	if _, _, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{Sort: "url; DROP TABLE audits"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ListPages(invalid sort) error = %v, want ErrValidation", err)
	}

	// Verify ListIssues severity ordering: critical < warning < info.
	issues, totalIssues, err := repo.ListIssues(ctx, projID, audit.ID, domain.IssueFilter{})
	if err != nil {
		t.Fatalf("ListIssues failed: %v", err)
	}
	if totalIssues != 4 || len(issues) != 4 {
		t.Fatalf("ListIssues = (%d, total=%d), want (4, 4)", len(issues), totalIssues)
	}
	if issues[0].Severity != domain.IssueSeverityCritical ||
		issues[1].Severity != domain.IssueSeverityWarning ||
		issues[2].Severity != domain.IssueSeverityWarning ||
		issues[3].Severity != domain.IssueSeverityInfo {
		t.Fatalf("ListIssues severity order = [%s, %s, %s, %s], want [critical, warning, warning, info]",
			issues[0].Severity, issues[1].Severity, issues[2].Severity, issues[3].Severity)
	}

	// Verify GetSummary aggregates.
	summary, err := repo.GetSummary(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetSummary failed: %v", err)
	}
	if summary.PageCount != 3 || summary.IssueCount != 4 || summary.FetchClassCounts.OK != 3 {
		t.Fatalf("unexpected summary counts: %+v", summary)
	}
	if summary.AverageResponseMs != 150 {
		t.Fatalf("AverageResponseMs = %d, want 150", summary.AverageResponseMs)
	}
	if summary.CanonicalHost != "www.example.test" {
		t.Fatalf("CanonicalHost = %q, want www.example.test", summary.CanonicalHost)
	}
	if len(summary.Lighthouse) != 1 || summary.Lighthouse[0].PageURL != "https://www.example.test/" {
		t.Fatalf("unexpected summary.Lighthouse: %+v", summary.Lighthouse)
	}

	// Verify GetPageByID and GetLighthouse.
	gotPage, gotIssues, gotLH, err := repo.GetPageByID(ctx, projID, audit.ID, p1ID)
	if err != nil {
		t.Fatalf("GetPageByID failed: %v", err)
	}
	if gotPage.Title == nil || *gotPage.Title != "Home Page" || len(gotIssues) != 1 || len(gotLH) != 1 {
		t.Fatalf("unexpected GetPageByID: page=%+v issues=%d lh=%d", gotPage, len(gotIssues), len(gotLH))
	}

	lhRows, err := repo.GetLighthouse(ctx, projID, audit.ID, domain.LighthouseFilter{Strategy: "mobile"})
	if err != nil || len(lhRows) != 1 {
		t.Fatalf("GetLighthouse(mobile) = (%+v, %v), want 1 row", lhRows, err)
	}
	lhDesktop, err := repo.GetLighthouse(ctx, projID, audit.ID, domain.LighthouseFilter{Strategy: "desktop"})
	if err != nil || len(lhDesktop) != 0 {
		t.Fatalf("GetLighthouse(desktop) = (%+v, %v), want 0 rows", lhDesktop, err)
	}

	// Verify ListAudits returns both audits newest-first with severity issue counts.
	listItems, listTotal, err := repo.ListAudits(ctx, projID, 20, 0)
	if err != nil || listTotal != 2 || len(listItems) != 2 {
		t.Fatalf("ListAudits = (%d, total=%d, err=%v), want 2", len(listItems), listTotal, err)
	}
	if listItems[0].ID != audit.ID || listItems[0].IssueCount != 4 || listItems[0].CriticalCount != 1 || listItems[0].WarningCount != 2 || listItems[0].InfoCount != 1 {
		t.Fatalf("ListAudits[0] = %+v, want audit=%s counts 4/1/2/1", listItems[0], audit.ID)
	}

	// Verify DeleteAudit returns Lighthouse cache_keys and cascades.
	cacheKeys, err := repo.DeleteAudit(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("DeleteAudit failed: %v", err)
	}
	if len(cacheKeys) != 1 || cacheKeys[0] != "lh-cache-key-1" {
		t.Fatalf("DeleteAudit cacheKeys = %v, want [lh-cache-key-1]", cacheKeys)
	}
	if _, err := repo.GetAudit(ctx, projID, audit.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetAudit after delete error = %v, want ErrNotFound", err)
	}
	// Wrong project or already-deleted audit returns ErrNotFound.
	if _, err := repo.DeleteAudit(ctx, uuid.New(), auditCancelled.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteAudit(wrong project) error = %v, want ErrNotFound", err)
	}
}

func TestAuditRepository_MultiBatchSeed_Throttle_Fail_DiscoverAndFiltersEscaping(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://bulk.test/",
		Config:    domain.AuditConfig{MaxPages: 5000, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	// Exercise 200-row batching across 2,050 unique + 1 duplicate sitemap URL + StartURL.
	sitemapURLs := make([]string, 0, 2052)
	for i := 0; i < 2050; i++ {
		sitemapURLs = append(sitemapURLs, fmt.Sprintf("https://bulk.test/page-%04d", i))
	}
	sitemapURLs = append(sitemapURLs, "https://bulk.test/page-0000", "https://bulk.test/")

	startURL := "https://bulk.test/"
	seeded, err := repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
		AuditID:     audit.ID,
		StartURL:    &startURL,
		SitemapURLs: sitemapURLs,
		MaxPages:    5000,
	})
	if err != nil {
		t.Fatalf("SaveDiscoveryAndSeedFrontier(2050) failed: %v", err)
	}
	if seeded != 2051 {
		t.Fatalf("seeded = %d, want 2051 (start + 2050 unique sitemap)", seeded)
	}

	// Verify StartURL preserved depth=0, source='link' AND got in_sitemap=1 from sitemap overlap.
	var rootDepth *int
	var rootSource string
	var rootInSitemap int
	if err := db.ReadDB().QueryRowContext(ctx, `
		SELECT depth, source, in_sitemap FROM audit_frontier WHERE audit_id = ? AND url = ?
	`, audit.ID.String(), startURL).Scan(&rootDepth, &rootSource, &rootInSitemap); err != nil {
		t.Fatalf("query startURL frontier row: %v", err)
	}
	if rootDepth == nil || *rootDepth != 0 || rootSource != "link" || rootInSitemap != 1 {
		t.Fatalf("startURL frontier = (depth=%v, source=%q, in_sitemap=%d), want (0, link, 1)", rootDepth, rootSource, rootInSitemap)
	}

	// Discover upgrades a pending sitemap seed (depth NULL) to link depth=2, preserving in_sitemap=1,
	// and ignores a later discovery at depth=3.
	target := "https://bulk.test/page-0005"
	if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Discovered: []domain.DiscoveredURL{{URL: target, Depth: intPtr(2)}},
	}); err != nil {
		t.Fatalf("RecordBatch discover depth=2 failed: %v", err)
	}
	if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Discovered: []domain.DiscoveredURL{{URL: target, Depth: intPtr(3)}},
	}); err != nil {
		t.Fatalf("RecordBatch discover depth=3 failed: %v", err)
	}
	var gotDepth *int
	var gotSource string
	var gotInSitemap int
	if err := db.ReadDB().QueryRowContext(ctx, `
		SELECT depth, source, in_sitemap
		FROM audit_frontier
		WHERE audit_id = ? AND url = ?
	`, audit.ID.String(), target).Scan(&gotDepth, &gotSource, &gotInSitemap); err != nil {
		t.Fatalf("query upgraded frontier row: %v", err)
	}
	if gotDepth == nil || *gotDepth != 2 || gotSource != "link" || gotInSitemap != 1 {
		t.Fatalf("upgraded frontier row = (depth=%v, source=%q, in_sitemap=%d), want (2, link, 1)", gotDepth, gotSource, gotInSitemap)
	}

	// SaveThrottleState & UpdatePhaseAndProgress round-trip cleanly.
	ts := domain.CrawlThrottleState{
		IntervalMs:    2000,
		NextRequestAt: 1700000000000,
		PausedUntil:   1700000060000,
		Refusals:      map[string]int{"https://bulk.test/429": 1},
		GivenUpRun:    1,
		Served:        0,
		CooldownMs:    60000,
	}
	if err := repo.SaveThrottleState(ctx, audit.ID, ts); err != nil {
		t.Fatalf("SaveThrottleState failed: %v", err)
	}
	if err := repo.UpdatePhaseAndProgress(ctx, audit.ID, domain.AuditPhaseCrawling, 10, 2051, 4, 2, 1); err != nil {
		t.Fatalf("UpdatePhaseAndProgress failed: %v", err)
	}
	reloaded, err := repo.GetAudit(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetAudit failed: %v", err)
	}
	if reloaded.ThrottleState == nil || reloaded.ThrottleState.Refusals["https://bulk.test/429"] != 1 || reloaded.ThrottleState.CooldownMs != 60000 {
		t.Fatalf("reloaded ThrottleState = %+v, want preserved refusals & cooldown", reloaded.ThrottleState)
	}
	if reloaded.PagesCrawled != 10 || reloaded.LighthouseCompleted != 2 || reloaded.LighthouseFailed != 1 {
		t.Fatalf("reloaded progress = (%d, %d, %d), want (10, 2, 1)", reloaded.PagesCrawled, reloaded.LighthouseCompleted, reloaded.LighthouseFailed)
	}

	// InsertIssuesBatch sanitizes \u0000 JSON escapes and is idempotent on duplicate IDs.
	issID := domain.DeterministicAuditRowID(audit.ID.String(), startURL, "crawl-page-limit", "")
	iss := domain.AuditIssue{
		ID:          issID,
		AuditID:     audit.ID,
		PageID:      nil,
		PageURL:     startURL,
		IssueType:   "crawl-page-limit",
		Severity:    domain.IssueSeverityWarning,
		DetailsJSON: json.RawMessage(`{"note":"bad\u0000nul","pagesCrawled":10}`),
	}
	if err := repo.InsertIssuesBatch(ctx, []domain.AuditIssue{iss, iss}); err != nil {
		t.Fatalf("InsertIssuesBatch failed: %v", err)
	}
	issues, totalIss, err := repo.ListIssues(ctx, projID, audit.ID, domain.IssueFilter{IssueType: "crawl-page-limit", Severity: domain.IssueSeverityWarning})
	if err != nil || totalIss != 1 || len(issues) != 1 {
		t.Fatalf("ListIssues(crawl-page-limit) = (%d, total=%d, err=%v), want 1", len(issues), totalIss, err)
	}

	// ListPages all filters, whitelist sorts, and LIKE escaping (%, _, \).
	p1 := domain.DeterministicAuditRowID(audit.ID.String(), "https://bulk.test/ok")
	p2 := domain.DeterministicAuditRowID(audit.ID.String(), "https://bulk.test/redir")
	p3 := domain.DeterministicAuditRowID(audit.ID.String(), "https://bulk.test/err")
	p4 := domain.DeterministicAuditRowID(audit.ID.String(), `https://bulk.test/100%_a\b`)
	p5 := domain.DeterministicAuditRowID(audit.ID.String(), "https://bulk.test/10099XaZb")
	if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Pages: []domain.AuditPage{
			{ID: p1, AuditID: audit.ID, URL: "https://bulk.test/ok", StatusCode: intPtr(200), Title: strPtr("Alpha"), H1Count: 2, WordCount: 300, ImagesTotal: 4, ImagesMissingAlt: 1, FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(500)},
			{ID: p2, AuditID: audit.ID, URL: "https://bulk.test/redir", StatusCode: intPtr(301), RedirectURL: strPtr("https://bulk.test/ok"), H1Count: 1, WordCount: 0, ImagesTotal: 1, ImagesMissingAlt: 0, FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(50)},
			{ID: p3, AuditID: audit.ID, URL: "https://bulk.test/err", StatusCode: nil, WordCount: 0, FetchClass: domain.FetchClassError, ResponseTimeMs: nil},
			{ID: p4, AuditID: audit.ID, URL: `https://bulk.test/100%_a\b`, StatusCode: intPtr(200), Title: strPtr(`Save 50%_off\now`), WordCount: 200, FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(100)},
			{ID: p5, AuditID: audit.ID, URL: "https://bulk.test/10099XaZb", StatusCode: intPtr(404), Title: strPtr("Save 5099XoffZnow"), WordCount: 200, FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(200)},
		},
	}); err != nil {
		t.Fatalf("RecordBatch(filter pages) failed: %v", err)
	}

	// Escaping %, _, \ in Query and URLContains must match p4 only, NOT p5!
	escRows, escTotal, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{
		Query:       `50%_off\now`,
		URLContains: `100%_a\b`,
	})
	if err != nil || escTotal != 1 || len(escRows) != 1 || escRows[0].ID != p4 {
		t.Fatalf("ListPages(LIKE escape) = (%+v, total=%d, err=%v), want [p4]", escRows, escTotal, err)
	}

	okRows, okTotal, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{
		Query:         "alpha",
		Status:        "ok",
		StatusCode:    intPtr(200),
		FetchClass:    "ok",
		MinWords:      intPtr(100),
		MaxWords:      intPtr(500),
		MinResponseMs: intPtr(100),
		MaxResponseMs: intPtr(1000),
		MissingAlt:    "yes",
		Sort:          "responseTimeMs",
		Order:         "desc",
	})
	if err != nil || okTotal != 1 || len(okRows) != 1 || okRows[0].ID != p1 {
		t.Fatalf("ListPages(filtered ok) = (%+v, total=%d, err=%v), want [p1]", okRows, okTotal, err)
	}

	redirRows, redirTotal, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{
		Status:     "redirect",
		MissingAlt: "no",
	})
	if err != nil || redirTotal != 1 || len(redirRows) != 1 || redirRows[0].ID != p2 {
		t.Fatalf("ListPages(redirect) = (%+v, total=%d, err=%v), want [p2]", redirRows, redirTotal, err)
	}

	errRows, errTotal, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{Status: "error"})
	if err != nil || errTotal != 1 || len(errRows) != 1 || errRows[0].ID != p5 {
		t.Fatalf("ListPages(error) = (%+v, total=%d, err=%v), want [p5]", errRows, errTotal, err)
	}

	missingRows, missingTotal, err := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{
		Status:     "missing",
		FetchClass: "error",
		Sort:       "statusCode",
		Order:      "asc",
	})
	if err != nil || missingTotal != 1 || len(missingRows) != 1 || missingRows[0].ID != p3 {
		t.Fatalf("ListPages(missing) = (%+v, total=%d, err=%v), want [p3]", missingRows, missingTotal, err)
	}

	// Verify all remaining sort columns execute cleanly and place NULLs last.
	for _, sortCol := range []string{"url", "statusCode", "title", "h1Count", "wordCount", "images", "images_total", "responseTimeMs"} {
		for _, ord := range []string{"asc", "desc"} {
			rows, total, sErr := repo.ListPages(ctx, projID, audit.ID, domain.PageFilter{Sort: sortCol, Order: ord})
			if sErr != nil || total != 5 || len(rows) != 5 {
				t.Fatalf("ListPages(sort=%s, order=%s) = (%d, total=%d, err=%v), want 5", sortCol, ord, len(rows), total, sErr)
			}
			if (sortCol == "statusCode" || sortCol == "responseTimeMs") && rows[4].ID != p3 {
				t.Fatalf("ListPages(sort=%s, order=%s) last row = %s, want NULL row p3 last", sortCol, ord, rows[4].ID)
			}
		}
	}

	// FailAudit transitions running -> failed and preserves error diagnostics.
	if err := repo.FailAudit(ctx, audit.ID, domain.AuditErrorDBError, "boom\x00detail", "finalizing"); err != nil {
		t.Fatalf("FailAudit failed: %v", err)
	}
	failedAudit, err := repo.GetAudit(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetAudit(failed) failed: %v", err)
	}
	if failedAudit.Status != domain.AuditStatusFailed || failedAudit.CurrentPhase != domain.AuditPhaseFailed ||
		failedAudit.ErrorCode == nil || *failedAudit.ErrorCode != domain.AuditErrorDBError ||
		failedAudit.ErrorDetail == nil || *failedAudit.ErrorDetail != "boomdetail" ||
		failedAudit.FailedPhase == nil || *failedAudit.FailedPhase != "finalizing" ||
		failedAudit.CompletedAt == nil {
		t.Fatalf("unexpected failed audit state: %+v", failedAudit)
	}
}

func TestAuditRepository_RecordBatch_SkipsCancelledAuditAndRejectsMissing(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := repo.RecordBatch(ctx, uuid.New(), domain.RecordBatchInput{
		Discovered: []domain.DiscoveredURL{{URL: "https://missing.test/a", Depth: intPtr(1)}},
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("RecordBatch(missing audit) error = %v, want ErrNotFound", err)
	}

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://cancel-race.test/",
		Config:    domain.AuditConfig{MaxPages: 20, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	if _, err := repo.CancelAuditAndPurgeTemp(ctx, projID, audit.ID); err != nil {
		t.Fatalf("CancelAuditAndPurgeTemp failed: %v", err)
	}

	pageID := domain.DeterministicAuditRowID(audit.ID.String(), "https://cancel-race.test/leaked")
	stats, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		CrawledURLs: []string{"https://cancel-race.test/leaked"},
		Pages: []domain.AuditPage{
			{
				ID: pageID, AuditID: audit.ID, URL: "https://cancel-race.test/leaked",
				StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, IsIndexable: true,
			},
		},
		Issues: []domain.AuditIssue{
			{
				ID:        domain.DeterministicAuditRowID(audit.ID.String(), "https://cancel-race.test/leaked", "missing-title", ""),
				AuditID:   audit.ID,
				PageID:    &pageID,
				PageURL:   "https://cancel-race.test/leaked",
				IssueType: "missing-title",
				Severity:  domain.IssueSeverityCritical,
			},
		},
		Links: []domain.AuditPageLinkRow{
			{AuditID: audit.ID, PageID: pageID, URL: "https://cancel-race.test/leaked", Targets: []string{"https://cancel-race.test/other"}},
		},
		Discovered: []domain.DiscoveredURL{
			{URL: "https://cancel-race.test/other", Depth: intPtr(1)},
		},
	})
	if err != nil {
		t.Fatalf("RecordBatch(cancelled audit) failed: %v", err)
	}
	if stats != (domain.FrontierStats{}) {
		t.Fatalf("RecordBatch(cancelled audit) stats = %+v, want zero FrontierStats", stats)
	}

	for _, tbl := range []string{"audit_frontier", "audit_page_links", "audit_pages", "audit_issues"} {
		var cnt int
		if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+tbl+` WHERE audit_id = ?`, audit.ID.String()).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("%s leaked %d row(s) after RecordBatch on cancelled audit", tbl, cnt)
		}
	}
}

func TestAuditRepository_GetSummary_AverageResponseMsExcludesNullRows(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://avg.test/",
		Config:    domain.AuditConfig{MaxPages: 20, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	pErrID := domain.DeterministicAuditRowID(audit.ID.String(), "https://avg.test/timeout")
	if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Pages: []domain.AuditPage{
			{
				ID: pErrID, AuditID: audit.ID, URL: "https://avg.test/timeout",
				StatusCode: nil, FetchClass: domain.FetchClassError, ResponseTimeMs: nil,
			},
		},
	}); err != nil {
		t.Fatalf("RecordBatch(null only) failed: %v", err)
	}
	summaryNullOnly, err := repo.GetSummary(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetSummary(null only) failed: %v", err)
	}
	if summaryNullOnly.PageCount != 1 || summaryNullOnly.AverageResponseMs != 0 {
		t.Fatalf("GetSummary(null only) = (pages=%d, avgMs=%d), want (1, 0)", summaryNullOnly.PageCount, summaryNullOnly.AverageResponseMs)
	}

	if _, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Pages: []domain.AuditPage{
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://avg.test/1"),
				AuditID: audit.ID, URL: "https://avg.test/1",
				StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(120),
			},
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://avg.test/2"),
				AuditID: audit.ID, URL: "https://avg.test/2",
				StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(300),
			},
			{
				ID:      domain.DeterministicAuditRowID(audit.ID.String(), "https://avg.test/3"),
				AuditID: audit.ID, URL: "https://avg.test/3",
				StatusCode: intPtr(200), FetchClass: domain.FetchClassOK, ResponseTimeMs: intPtr(30),
			},
		},
	}); err != nil {
		t.Fatalf("RecordBatch(measured) failed: %v", err)
	}

	summary, err := repo.GetSummary(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetSummary(mixed) failed: %v", err)
	}
	if summary.PageCount != 4 || summary.FetchClassCounts.OK != 3 || summary.FetchClassCounts.Error != 1 {
		t.Fatalf("unexpected mixed summary counts: %+v", summary)
	}
	if summary.AverageResponseMs != 150 {
		t.Fatalf("AverageResponseMs = %d, want 150 (excluding NULL response_time_ms row)", summary.AverageResponseMs)
	}
}

func TestAuditRepository_RecordBatch_DiscoveredDedupMinDepthAndBatchChunking(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://chunk.test/",
		Config:    domain.AuditConfig{MaxPages: 5000, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	smURL := "https://chunk.test/from-sitemap"
	if _, err := repo.SaveDiscoveryAndSeedFrontier(ctx, domain.SeedFrontierInput{
		AuditID:     audit.ID,
		SitemapURLs: []string{smURL},
		MaxPages:    5000,
	}); err != nil {
		t.Fatalf("SaveDiscoveryAndSeedFrontier failed: %v", err)
	}

	discovered := []domain.DiscoveredURL{
		{URL: "https://chunk.test/dup-min", Depth: nil},
		{URL: "https://chunk.test/dup-min", Depth: intPtr(4)},
		{URL: "https://chunk.test/dup-min", Depth: intPtr(2)},
		{URL: "https://chunk.test/dup-min", Depth: intPtr(5)},
		{URL: "https://chunk.test/dup-min\x00", Depth: nil},
		{URL: "https://chunk.test/dup-nil", Depth: nil},
		{URL: "https://chunk.test/dup-nil", Depth: nil},
		{URL: "https://chunk.test/dup-first-non-nil", Depth: intPtr(3)},
		{URL: "https://chunk.test/dup-first-non-nil", Depth: nil},
		{URL: smURL, Depth: intPtr(5)},
		{URL: smURL, Depth: intPtr(1)},
	}
	// > 200-row batch size to exercise SQLite parameter batching across multiple chunks.
	for i := 0; i < 650; i++ {
		discovered = append(discovered, domain.DiscoveredURL{
			URL:   fmt.Sprintf("https://chunk.test/bulk-%04d", i),
			Depth: intPtr(1 + (i % 3)),
		})
	}

	stats, err := repo.RecordBatch(ctx, audit.ID, domain.RecordBatchInput{
		Discovered: discovered,
	})
	if err != nil {
		t.Fatalf("RecordBatch(chunked discovered) failed: %v", err)
	}
	if stats.Seen != 654 || stats.Pending != 654 {
		t.Fatalf("stats = %+v, want Seen=654 Pending=654", stats)
	}

	checkFrontier := func(rawURL string, wantDepth *int, wantSource string, wantInSitemap bool) {
		t.Helper()
		var gotDepth *int
		var gotSource string
		var gotInSitemapInt int
		if err := db.ReadDB().QueryRowContext(ctx, `
			SELECT depth, source, in_sitemap
			FROM audit_frontier
			WHERE audit_id = ? AND url = ?
		`, audit.ID.String(), rawURL).Scan(&gotDepth, &gotSource, &gotInSitemapInt); err != nil {
			t.Fatalf("query frontier %q: %v", rawURL, err)
		}
		gotInSitemap := gotInSitemapInt != 0
		depthMatch := (wantDepth == nil && gotDepth == nil) || (wantDepth != nil && gotDepth != nil && *wantDepth == *gotDepth)
		if !depthMatch || gotSource != wantSource || gotInSitemap != wantInSitemap {
			t.Fatalf("frontier[%q] = (depth=%v, source=%q, in_sitemap=%v), want (depth=%v, source=%q, in_sitemap=%v)",
				rawURL, gotDepth, gotSource, gotInSitemap, wantDepth, wantSource, wantInSitemap)
		}
	}

	checkFrontier("https://chunk.test/dup-min", intPtr(2), "link", false)
	checkFrontier("https://chunk.test/dup-nil", nil, "link", false)
	checkFrontier("https://chunk.test/dup-first-non-nil", intPtr(3), "link", false)
	checkFrontier(smURL, intPtr(1), "link", true)

	// Also exercise >200-URL ClaimChunk + ReleaseLeasedURLs chunking.
	claimed, err := repo.ClaimChunk(ctx, audit.ID, 1, 250, 5000)
	if err != nil || len(claimed.URLs) != 250 {
		t.Fatalf("ClaimChunk(250) = (len=%d, err=%v), want 250", len(claimed.URLs), err)
	}
	toRelease := make([]string, len(claimed.URLs))
	for i, u := range claimed.URLs {
		toRelease[i] = u.URL
	}
	if err := repo.ReleaseLeasedURLs(ctx, audit.ID, toRelease); err != nil {
		t.Fatalf("ReleaseLeasedURLs(250) failed: %v", err)
	}
	afterRelease, err := repo.GetFrontierStats(ctx, audit.ID)
	if err != nil {
		t.Fatalf("GetFrontierStats failed: %v", err)
	}
	if afterRelease.Leased != 0 || afterRelease.Pending != 654 {
		t.Fatalf("afterRelease = %+v, want Leased=0 Pending=654", afterRelease)
	}
}

func TestAuditRepository_CrawlerCredentials_UpsertListGetDelete(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	otherProjID := insertAuditTestProjectSQLite(t, db, false)

	// Missing project -> ErrNotFound (FK violation).
	if _, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID: uuid.New(), Host: "missing.example.com", Provider: "cookie",
		SecretPayloadEnc: strPtr("enc:v1:missing"),
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpsertCrawlerCredential(missing project) error = %v, want ErrNotFound", err)
	}

	// Provider CHECK violation -> ErrValidation.
	if _, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID: projID, Host: "bad.example.com", Provider: "basic_auth",
		SecretPayloadEnc: strPtr("enc:v1:bad"),
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("UpsertCrawlerCredential(bad provider) error = %v, want ErrValidation", err)
	}

	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	first, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID: projID, Host: "App.Example.com", Provider: "cookie",
		SecretPayloadEnc: strPtr("enc:v1:first\x00cookie"),
		ExpiresAt:        &expires,
	})
	if err != nil {
		t.Fatalf("UpsertCrawlerCredential(cookie) failed: %v", err)
	}
	if first.ID == uuid.Nil || first.Host != "app.example.com" || first.Provider != "cookie" {
		t.Fatalf("unexpected first upsert row: %+v", first)
	}
	if first.SecretPayloadEnc == nil || *first.SecretPayloadEnc != "enc:v1:firstcookie" {
		t.Fatalf("SecretPayloadEnc = %v, want NUL-stripped ciphertext", first.SecretPayloadEnc)
	}
	if first.ExpiresAt == nil || !first.ExpiresAt.Equal(expires) {
		t.Fatalf("ExpiresAt = %v, want %v", first.ExpiresAt, expires)
	}

	// (project_id, host) conflict replaces the ciphertext and expiry in place, keeping the id.
	second, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID: projID, Host: "app.example.com", Provider: "cookie",
		SecretPayloadEnc: strPtr("enc:v1:cookie"),
	})
	if err != nil {
		t.Fatalf("UpsertCrawlerCredential(conflict) failed: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("conflict upsert changed id %s -> %s", first.ID, second.ID)
	}
	if second.Provider != "cookie" ||
		second.SecretPayloadEnc == nil || *second.SecretPayloadEnc != "enc:v1:cookie" || second.ExpiresAt != nil {
		t.Fatalf("conflict upsert did not replace fields: %+v", second)
	}
	if second.UpdatedAt.Before(first.UpdatedAt) {
		t.Fatalf("UpdatedAt went backwards: %v -> %v", first.UpdatedAt, second.UpdatedAt)
	}

	// Reusing a non-nil ID from another host for a new host must mint a fresh UUID
	// (matching PostgreSQL's DEFAULT gen_random_uuid()) instead of colliding on PK.
	cloned := first
	cloned.Host = "cloned.example.com"
	cloned.SecretPayloadEnc = strPtr("enc:v1:cloned")
	clonedRes, err := repo.UpsertCrawlerCredential(ctx, cloned)
	if err != nil {
		t.Fatalf("UpsertCrawlerCredential(cloned non-nil ID for new host) failed: %v", err)
	}
	if clonedRes.ID == uuid.Nil || clonedRes.ID == first.ID {
		t.Fatalf("UpsertCrawlerCredential(cloned) id = %s, want fresh UUID != %s", clonedRes.ID, first.ID)
	}
	if err := repo.DeleteCrawlerCredential(ctx, projID, clonedRes.ID); err != nil {
		t.Fatalf("DeleteCrawlerCredential(cloned) failed: %v", err)
	}

	if _, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID: projID, Host: "a.example.com", Provider: "cookie",
		SecretPayloadEnc: strPtr("enc:v1:a"),
	}); err != nil {
		t.Fatalf("UpsertCrawlerCredential(a.example.com) failed: %v", err)
	}
	otherCred, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID: otherProjID, Host: "app.example.com", Provider: "cookie",
		SecretPayloadEnc: strPtr("enc:v1:other"),
	})
	if err != nil {
		t.Fatalf("UpsertCrawlerCredential(other project) failed: %v", err)
	}

	list, err := repo.ListCrawlerCredentials(ctx, projID)
	if err != nil {
		t.Fatalf("ListCrawlerCredentials failed: %v", err)
	}
	if len(list) != 2 || list[0].Host != "a.example.com" || list[1].Host != "app.example.com" {
		t.Fatalf("ListCrawlerCredentials = %+v, want [a.example.com, app.example.com]", list)
	}
	if list[1].ID != first.ID || list[1].ProjectID != projID || list[1].Provider != "cookie" || list[1].CreatedAt.IsZero() {
		t.Fatalf("unexpected list summary: %+v", list[1])
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal summaries: %v", err)
	}
	if strings.Contains(string(raw), "enc:v1:") {
		t.Fatalf("summaries leaked ciphertext: %s", raw)
	}

	empty, err := repo.ListCrawlerCredentials(ctx, uuid.New())
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("ListCrawlerCredentials(unknown project) = (%v, %v), want non-nil empty slice", empty, err)
	}

	got, err := repo.GetCrawlerCredentialByHost(ctx, projID, "APP.example.com")
	if err != nil {
		t.Fatalf("GetCrawlerCredentialByHost failed: %v", err)
	}
	if got.ID != first.ID || got.SecretPayloadEnc == nil || *got.SecretPayloadEnc != "enc:v1:cookie" {
		t.Fatalf("GetCrawlerCredentialByHost = %+v", got)
	}
	if _, err := repo.GetCrawlerCredentialByHost(ctx, projID, "nope.example.com"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetCrawlerCredentialByHost(missing) error = %v, want ErrNotFound", err)
	}

	if err := repo.DeleteCrawlerCredential(ctx, projID, otherCred.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteCrawlerCredential(wrong project) error = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetCrawlerCredentialByHost(ctx, otherProjID, "app.example.com"); err != nil {
		t.Fatalf("other project credential deleted by wrong-project delete: %v", err)
	}
	if err := repo.DeleteCrawlerCredential(ctx, projID, first.ID); err != nil {
		t.Fatalf("DeleteCrawlerCredential failed: %v", err)
	}
	if err := repo.DeleteCrawlerCredential(ctx, projID, first.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second DeleteCrawlerCredential error = %v, want ErrNotFound", err)
	}
}

func TestAuditRepository_LighthouseCandidatesResultsAndProgress(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://lh.example.com/",
		Config:    domain.AuditConfig{MaxPages: 20, LighthouseStrategy: "auto"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	insertPage := func(rawURL string, status *int, fetchClass string, depth *int) string {
		t.Helper()
		id := domain.DeterministicAuditRowID(audit.ID.String(), rawURL)
		if _, err := db.WriteDB().ExecContext(ctx, `
			INSERT INTO audit_pages (id, audit_id, url, status_code, fetch_class, crawl_depth)
			VALUES (?, ?, ?, ?, ?, ?)
		`, id, audit.ID.String(), rawURL, status, fetchClass, depth); err != nil {
			t.Fatalf("insert audit page %s: %v", rawURL, err)
		}
		return id
	}
	rootID := insertPage("https://lh.example.com/", intPtr(200), "ok", intPtr(0))
	insertPage("https://lh.example.com/z-depth1", intPtr(204), "ok", intPtr(1))
	insertPage("https://lh.example.com/a-depth1", intPtr(200), "ok", intPtr(1))
	insertPage("https://lh.example.com/no-depth", intPtr(200), "ok", nil)
	insertPage("https://lh.example.com/redirect", intPtr(301), "ok", intPtr(1))
	insertPage("https://lh.example.com/missing", intPtr(404), "ok", intPtr(1))
	insertPage("https://lh.example.com/blocked", intPtr(200), "blocked", intPtr(1))
	insertPage("https://lh.example.com/limited", intPtr(200), "rate_limited", intPtr(1))
	insertPage("https://lh.example.com/nostatus", nil, "error", intPtr(1))

	candidates, err := repo.ListLighthouseCandidates(ctx, audit.ID)
	if err != nil {
		t.Fatalf("ListLighthouseCandidates failed: %v", err)
	}
	gotURLs := make([]string, 0, len(candidates))
	for _, c := range candidates {
		gotURLs = append(gotURLs, c.URL)
	}
	wantURLs := []string{
		"https://lh.example.com/",
		"https://lh.example.com/a-depth1",
		"https://lh.example.com/z-depth1",
		"https://lh.example.com/no-depth",
	}
	if strings.Join(gotURLs, ",") != strings.Join(wantURLs, ",") {
		t.Fatalf("ListLighthouseCandidates URLs = %v, want %v", gotURLs, wantURLs)
	}
	if candidates[0].ID != rootID || candidates[0].StatusCode != 200 || candidates[0].FetchClass != domain.FetchClassOK ||
		candidates[0].CrawlDepth == nil || *candidates[0].CrawlDepth != 0 || candidates[3].CrawlDepth != nil {
		t.Fatalf("unexpected candidate fields: %+v / %+v", candidates[0], candidates[3])
	}

	perf := 91
	lcp := 1234.5
	res := domain.AuditLighthouseResult{
		AuditID:          audit.ID,
		PageID:           rootID,
		Strategy:         "mobile",
		PerformanceScore: &perf,
		LCPMs:            &lcp,
		CacheKey:         strPtr("site-audit/key\x00.json"),
		PayloadSizeBytes: intPtr(2048),
	}
	if err := repo.UpsertLighthouseResult(ctx, res); err != nil {
		t.Fatalf("UpsertLighthouseResult(insert) failed: %v", err)
	}
	wantID := domain.DeterministicAuditRowID(audit.ID.String(), rootID, "mobile")

	// Re-upsert on (audit_id, page_id, strategy) replaces metrics with the error row.
	res.PerformanceScore = nil
	res.LCPMs = nil
	res.ErrorMessage = strPtr("lighthouse run interrupted\x00")
	if err := repo.UpsertLighthouseResult(ctx, res); err != nil {
		t.Fatalf("UpsertLighthouseResult(update) failed: %v", err)
	}
	if err := repo.UpsertLighthouseResult(ctx, domain.AuditLighthouseResult{
		AuditID: audit.ID, PageID: rootID, Strategy: "tablet",
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("UpsertLighthouseResult(bad strategy) error = %v, want ErrValidation", err)
	}

	got, err := repo.GetLighthouseResultByID(ctx, projID, audit.ID, wantID)
	if err != nil {
		t.Fatalf("GetLighthouseResultByID failed: %v", err)
	}
	if got.ID != wantID || got.PageURL != "https://lh.example.com/" || got.Strategy != "mobile" ||
		got.PerformanceScore != nil || got.LCPMs != nil ||
		got.ErrorMessage == nil || *got.ErrorMessage != "lighthouse run interrupted" ||
		got.CacheKey == nil || *got.CacheKey != "site-audit/key.json" ||
		got.PayloadSizeBytes == nil || *got.PayloadSizeBytes != 2048 {
		t.Fatalf("unexpected lighthouse row: %+v", got)
	}
	if _, err := repo.GetLighthouseResultByID(ctx, uuid.New(), audit.ID, wantID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetLighthouseResultByID(wrong project) error = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetLighthouseResultByID(ctx, projID, audit.ID, "missing-result"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetLighthouseResultByID(missing) error = %v, want ErrNotFound", err)
	}

	if err := repo.UpdateLighthouseProgress(ctx, audit.ID, 8, 3, 1); err != nil {
		t.Fatalf("UpdateLighthouseProgress failed: %v", err)
	}
	reloaded, err := repo.GetAudit(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetAudit failed: %v", err)
	}
	if reloaded.LighthouseTotal != 8 || reloaded.LighthouseCompleted != 3 || reloaded.LighthouseFailed != 1 {
		t.Fatalf("lighthouse counters = (%d,%d,%d), want (8,3,1)",
			reloaded.LighthouseTotal, reloaded.LighthouseCompleted, reloaded.LighthouseFailed)
	}
	if err := repo.UpdateLighthouseProgress(ctx, uuid.New(), 1, 0, 0); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpdateLighthouseProgress(missing) error = %v, want ErrNotFound", err)
	}

	// Once the audit is no longer running, writes become silent no-ops.
	if _, err := repo.CancelAuditAndPurgeTemp(ctx, projID, audit.ID); err != nil {
		t.Fatalf("CancelAuditAndPurgeTemp failed: %v", err)
	}
	if err := repo.UpdateLighthouseProgress(ctx, audit.ID, 8, 8, 0); err != nil {
		t.Fatalf("UpdateLighthouseProgress(cancelled) failed: %v", err)
	}
	if err := repo.UpsertLighthouseResult(ctx, domain.AuditLighthouseResult{
		AuditID: audit.ID, PageID: rootID, Strategy: "desktop", PerformanceScore: &perf,
	}); err != nil {
		t.Fatalf("UpsertLighthouseResult(cancelled) failed: %v", err)
	}
	afterCancel, err := repo.GetAudit(ctx, projID, audit.ID)
	if err != nil {
		t.Fatalf("GetAudit(after cancel) failed: %v", err)
	}
	if afterCancel.LighthouseCompleted != 3 {
		t.Fatalf("lighthouse_completed changed on cancelled audit: %d", afterCancel.LighthouseCompleted)
	}
	rows, err := repo.GetLighthouse(ctx, projID, audit.ID, domain.LighthouseFilter{})
	if err != nil {
		t.Fatalf("GetLighthouse failed: %v", err)
	}
	if len(rows) != 1 || rows[0].Strategy != "mobile" {
		t.Fatalf("GetLighthouse rows after cancel = %+v, want only the mobile row", rows)
	}
	if err := repo.UpsertLighthouseResult(ctx, domain.AuditLighthouseResult{
		AuditID: uuid.New(), PageID: rootID, Strategy: "desktop",
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpsertLighthouseResult(missing audit) error = %v, want ErrNotFound", err)
	}
}

func TestAuditRepository_ErrDatabaseWrapping(t *testing.T) {
	db := openAuditTestSQLite(t)
	repo := sqlite.NewAuditRepository(db)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	projID := insertAuditTestProjectSQLite(t, db, false)
	audit, err := repo.CreateAuditWithJob(ctx, domain.CreateAuditRecordInput{
		ProjectID: projID,
		StartURL:  "https://errdb.test/",
		Config:    domain.AuditConfig{MaxPages: 10, LighthouseStrategy: "none"},
	})
	if err != nil {
		t.Fatalf("CreateAuditWithJob failed: %v", err)
	}

	// Corrupt started_at in place so ParseTime fails -> must wrap domain.ErrDatabase.
	if _, err := db.WriteDB().ExecContext(ctx, `UPDATE audits SET started_at = 'not-a-timestamp' WHERE id = ?`, audit.ID.String()); err != nil {
		t.Fatalf("corrupt started_at: %v", err)
	}
	if _, err := repo.GetAudit(ctx, projID, audit.ID); !errors.Is(err, domain.ErrDatabase) {
		t.Fatalf("GetAudit(corrupt started_at) err = %v, want domain.ErrDatabase", err)
	}

	// NOT NULL constraint violation (unmapped SQLite constraint) -> must wrap domain.ErrDatabase.
	if _, err := repo.UpsertCrawlerCredential(ctx, domain.StoredCrawlerCredential{
		ProjectID:        projID,
		Host:             "nullsecret.example.com",
		Provider:         "cookie",
		SecretPayloadEnc: nil,
	}); !errors.Is(err, domain.ErrDatabase) {
		t.Fatalf("UpsertCrawlerCredential(nil secret) err = %v, want domain.ErrDatabase", err)
	}
}
