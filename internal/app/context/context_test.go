package projctx_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func ptr[T any](v T) *T {
	return &v
}

type seedLogRow struct {
	id        uuid.UUID
	projectID uuid.UUID
	daysAgo   int
	summary   string
	createdBy string
}

type contextTestBackend struct {
	name                 string
	store                projctx.Store
	projSvc              *projects.Service
	ctxSvc               *projctx.Service
	createProject        func(t *testing.T, name string) projects.Project
	seedResearchLog      func(ctx context.Context, rows []seedLogRow) error
	currentUTCDate       func(ctx context.Context) (string, error)
	countResearchLogByID func(ctx context.Context, id uuid.UUID) (int, error)
}

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	// Acquire the shared test DB advisory lock FIRST so LIFO t.Cleanup executes
	// row cleanups -> pool.Close() -> pg_advisory_unlock + lock conn close LAST.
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
	// Register pool.Close FIRST so LIFO executes row cleanups before closing pool.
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

func forEachBackend(t *testing.T, fn func(t *testing.T, name string, b contextTestBackend)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := openTestSQLite(t)
		store := sqlite.NewContextStore(db)
		projSvc := projects.NewService(sqlite.NewProjectRepository(db))
		ctxSvc := projctx.NewService(store, projSvc)

		b := contextTestBackend{
			name:    "sqlite",
			store:   store,
			projSvc: projSvc,
			ctxSvc:  ctxSvc,
			createProject: func(t *testing.T, name string) projects.Project {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()

				proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: name})
				if err != nil {
					t.Fatalf("create test project failed: %v", err)
				}
				t.Cleanup(func() {
					cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cleanCancel()
					_, _ = db.WriteDB().ExecContext(cleanCtx, `DELETE FROM projects WHERE id = ?`, proj.ID.String())
				})
				return proj
			},
			seedResearchLog: func(ctx context.Context, rows []seedLogRow) error {
				now := time.Now().UTC()
				for _, r := range rows {
					ts := now.AddDate(0, 0, -r.daysAgo)
					entryDate := ts.Format("2006-01-02")
					createdAt := sqlite.FormatTime(ts)
					if _, err := db.WriteDB().ExecContext(ctx, `
						INSERT INTO project_research_log (id, project_id, entry_date, summary, created_by, created_at)
						VALUES (?, ?, ?, ?, ?, ?)
					`, r.id.String(), r.projectID.String(), entryDate, r.summary, r.createdBy, createdAt); err != nil {
						return err
					}
				}
				return nil
			},
			currentUTCDate: func(_ context.Context) (string, error) {
				return time.Now().UTC().Format("2006-01-02"), nil
			},
			countResearchLogByID: func(ctx context.Context, id uuid.UUID) (int, error) {
				var count int
				err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM project_research_log WHERE id = ?`, id.String()).Scan(&count)
				return count, err
			},
		}
		fn(t, "sqlite", b)
	})

	t.Run("postgres", func(t *testing.T) {
		pool := openTestPool(t)
		store := postgres.NewContextStore(pool)
		projSvc := projects.NewService(postgres.NewProjectRepository(pool))
		ctxSvc := projctx.NewService(store, projSvc)

		b := contextTestBackend{
			name:    "postgres",
			store:   store,
			projSvc: projSvc,
			ctxSvc:  ctxSvc,
			createProject: func(t *testing.T, name string) projects.Project {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()

				proj, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: name})
				if err != nil {
					t.Fatalf("create test project failed: %v", err)
				}
				t.Cleanup(func() {
					cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cleanCancel()
					_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, proj.ID)
				})
				return proj
			},
			seedResearchLog: func(ctx context.Context, rows []seedLogRow) error {
				for _, r := range rows {
					if _, err := pool.Exec(ctx, `
						INSERT INTO public.project_research_log (id, project_id, entry_date, summary, created_by, created_at)
						VALUES ($1, $2, (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - $3::int, $4, $5, NOW() - ($3::int * INTERVAL '1 day'))
					`, r.id, r.projectID, r.daysAgo, r.summary, r.createdBy); err != nil {
						return err
					}
				}
				return nil
			},
			currentUTCDate: func(ctx context.Context) (string, error) {
				var today string
				err := pool.QueryRow(ctx, `SELECT to_char((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date, 'YYYY-MM-DD')`).Scan(&today)
				return today, err
			},
			countResearchLogByID: func(ctx context.Context, id uuid.UUID) (int, error) {
				var count int
				err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.project_research_log WHERE id = $1`, id).Scan(&count)
				return count, err
			},
		}
		fn(t, "postgres", b)
	})
}

func TestContext_MultiOpBatchAndAtomicRollback(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b contextTestBackend) {
		proj := b.createProject(t, "Context Batch Project "+uuid.NewString()[:8])
		svc := b.ctxSvc

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// 1. Valid multi-op batch including NUL byte stripping.
		got, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{
				Op:        projctx.OpSetBrandName,
				BrandName: ptr("Acme\x00 Labs"),
			},
			{
				Op:      projctx.OpSetSection,
				Section: ptr(projctx.SectionBusinessOverview),
				Content: ptr("  hello\x00world  "),
			},
			{
				Op:      projctx.OpSetCustomSection,
				Slug:    ptr("launch-plan"),
				Title:   ptr("Launch\x00 Plan"),
				Content: ptr("Ship in Q4\x00."),
			},
			{
				Op: projctx.OpAddCompetitors,
				Competitors: []projctx.CompetitorInput{
					{Domain: "https://WWW.Rival.com/pricing", Name: ptr("Rival\x00 Co"), Notes: ptr("First note")},
					{Domain: "rival.com", Name: ptr("Rival\x00 Updated"), Notes: ptr("Strong on docs\x00")},
					{Domain: "beta.io"},
				},
			},
			{
				Op: projctx.OpAddKeyPages,
				Pages: []projctx.KeyPageInput{
					{URL: "http://WWW.Acme.com/pricing?plan=pro#faq", Role: ptr("money"), Topic: ptr("Pricing\x00")},
					{URL: "acme.com/blog/", Role: ptr("hub")},
				},
			},
			{
				Op:      projctx.OpAppendResearchLog,
				Summary: ptr("Ran keyword audit\x00. Verdict: go."),
			},
		}, "user")
		if err != nil {
			t.Fatalf("valid multi-op Update failed: %v", err)
		}

		if got.BrandName == nil || *got.BrandName != "Acme Labs" {
			t.Fatalf("brand_name = %v, want %q", got.BrandName, "Acme Labs")
		}
		if len(got.Sections) != 1 || got.Sections[0].Key != projctx.SectionBusinessOverview || got.Sections[0].Content != "helloworld" {
			t.Fatalf("sections = %+v, want single business_overview=%q", got.Sections, "helloworld")
		}
		wantMissing := []string{
			projctx.SectionCurrentGoal,
			projctx.SectionPositioning,
			projctx.SectionWritingPreferences,
		}
		if strings.Join(got.MissingSections, ",") != strings.Join(wantMissing, ",") {
			t.Fatalf("missing_sections = %v, want %v", got.MissingSections, wantMissing)
		}
		if len(got.CustomSections) != 1 || got.CustomSections[0].Slug != "launch-plan" ||
			got.CustomSections[0].Title == nil || *got.CustomSections[0].Title != "Launch Plan" ||
			got.CustomSections[0].Content != "Ship in Q4." {
			t.Fatalf("custom_sections = %+v", got.CustomSections)
		}
		if len(got.Competitors) != 2 || got.Competitors[0].Domain != "beta.io" || got.Competitors[1].Domain != "rival.com" {
			t.Fatalf("competitors = %+v, want [beta.io, rival.com]", got.Competitors)
		}
		if got.Competitors[1].Name == nil || *got.Competitors[1].Name != "Rival Updated" ||
			got.Competitors[1].Notes == nil || *got.Competitors[1].Notes != "Strong on docs" {
			t.Fatalf("deduped rival.com = %+v", got.Competitors[1])
		}
		if len(got.KeyPages) != 2 || got.KeyPages[0].URL != "https://acme.com/blog/" || got.KeyPages[1].URL != "https://acme.com/pricing?plan=pro" {
			t.Fatalf("key_pages = %+v", got.KeyPages)
		}
		if len(got.ResearchLog) != 1 || got.ResearchLog[0].Summary != "Ran keyword audit. Verdict: go." {
			t.Fatalf("research_log = %+v", got.ResearchLog)
		}

		// Verify COALESCE preservation for custom section title and competitor notes/name.
		got, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{
				Op:      projctx.OpSetCustomSection,
				Slug:    ptr("launch-plan"),
				Content: ptr("Ship in Q1."),
			},
			{
				Op: projctx.OpAddCompetitors,
				Competitors: []projctx.CompetitorInput{
					{Domain: "rival.com"},
				},
			},
		}, "sam")
		if err != nil {
			t.Fatalf("COALESCE update failed: %v", err)
		}
		if got.CustomSections[0].Title == nil || *got.CustomSections[0].Title != "Launch Plan" || got.CustomSections[0].Content != "Ship in Q1." {
			t.Fatalf("custom section title not preserved via COALESCE: %+v", got.CustomSections[0])
		}
		if got.Competitors[1].Name == nil || *got.Competitors[1].Name != "Rival Updated" ||
			got.Competitors[1].Notes == nil || *got.Competitors[1].Notes != "Strong on docs" {
			t.Fatalf("competitor name/notes not preserved via COALESCE: %+v", got.Competitors[1])
		}

		// 2. Atomic rollback when ops[2] exceeds 4000 runes (unicode-aware).
		// Verify exactly 4000 multi-byte runes (12,000 bytes) succeeds first.
		exactRunes := strings.Repeat("\u4e2d", projctx.ProseMaxChars)
		if _, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{
				Op:      projctx.OpSetSection,
				Section: ptr(projctx.SectionWritingPreferences),
				Content: ptr(exactRunes),
			},
		}, "user"); err != nil {
			t.Fatalf("exactly 4000 multi-byte runes should succeed, got: %v", err)
		}

		tooLong := strings.Repeat("\u4e2d", projctx.ProseMaxChars+1)
		_, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{
				Op:      projctx.OpSetSection,
				Section: ptr(projctx.SectionCurrentGoal),
				Content: ptr("Should not persist"),
			},
			{
				Op: projctx.OpAddCompetitors,
				Competitors: []projctx.CompetitorInput{
					{Domain: "never-written.example.com"},
				},
			},
			{
				Op:      projctx.OpSetSection,
				Section: ptr(projctx.SectionPositioning),
				Content: ptr(tooLong),
			},
		}, "mcp")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for >4000 runes, got: %v", err)
		}
		const wantPrefix = "updates[2] was rejected (nothing in this batch was applied):"
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("error = %q, want prefix %q", err.Error(), wantPrefix)
		}

		after, err := svc.GetContext(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GetContext after rollback failed: %v", err)
		}
		for _, s := range after.Sections {
			if s.Key == projctx.SectionCurrentGoal {
				t.Fatalf("ops[0] leaked past rollback: found current_goal=%q", s.Content)
			}
		}
		for _, c := range after.Competitors {
			if c.Domain == "never-written.example.com" {
				t.Fatalf("ops[1] leaked past rollback: found competitor %q", c.Domain)
			}
		}

		// 3. Clearing section via whitespace deletes the row; clearing brand_name sets NULL.
		cleared, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionBusinessOverview), Content: ptr("   ")},
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionWritingPreferences), Content: ptr("")},
			{Op: projctx.OpSetBrandName, BrandName: ptr("   ")},
		}, "cli")
		if err != nil {
			t.Fatalf("clear op failed: %v", err)
		}
		if cleared.BrandName != nil {
			t.Fatalf("expected nil BrandName after clear, got %q", *cleared.BrandName)
		}
		if len(cleared.Sections) != 0 || len(cleared.MissingSections) != 4 {
			t.Fatalf("expected 0 sections and 4 missing after clear, got sections=%d missing=%v", len(cleared.Sections), cleared.MissingSections)
		}
	})
}

func TestContext_ReviewFocusCapEvolutionAndMoneyRolePreservation(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b contextTestBackend) {
		proj := b.createProject(t, "Cap Evolution Project "+uuid.NewString()[:8])
		svc := b.ctxSvc

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Seed 100 competitors in one valid op.
		seed := make([]projctx.CompetitorInput, projctx.MaxCompetitors)
		for i := 0; i < projctx.MaxCompetitors; i++ {
			seed[i] = projctx.CompetitorInput{
				Domain: fmt.Sprintf("comp%d.example.com", i),
			}
		}
		got, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpAddCompetitors, Competitors: seed},
		}, "user")
		if err != nil {
			t.Fatalf("seed 100 competitors failed: %v", err)
		}
		if len(got.Competitors) != projctx.MaxCompetitors {
			t.Fatalf("seeded competitors = %d, want %d", len(got.Competitors), projctx.MaxCompetitors)
		}

		// Adding 101st without removing must fail atomically at updates[2].
		_, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionCurrentGoal), Content: ptr("No partial write")},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "comp1.example.com", Name: ptr("Existing OK")}}},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "comp101.example.com"}}},
		}, "sam")
		if !errors.Is(err, domain.ErrValidation) || !strings.HasPrefix(err.Error(), "updates[2] was rejected (nothing in this batch was applied):") {
			t.Fatalf("expected updates[2] ErrValidation for 101st competitor, got: %v", err)
		}

		// Review Focus #5: remove_competitors + add_competitors at 100/100 in a single batch succeeds!
		got, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpRemoveCompetitors, Domains: []string{"https://www.COMP0.example.com/"}},
			{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "comp100.example.com", Name: ptr("Hundred")}}},
		}, "mcp")
		if err != nil {
			t.Fatalf("remove-then-add at 100/100 failed: %v", err)
		}
		if len(got.Competitors) != projctx.MaxCompetitors {
			t.Fatalf("competitors count after remove+add = %d, want %d", len(got.Competitors), projctx.MaxCompetitors)
		}
		var saw0, saw100 bool
		for _, c := range got.Competitors {
			if c.Domain == "comp0.example.com" {
				saw0 = true
			}
			if c.Domain == "comp100.example.com" {
				saw100 = true
			}
		}
		if saw0 || !saw100 {
			t.Fatalf("expected comp0 removed and comp100 added (saw0=%v saw100=%v)", saw0, saw100)
		}

		// Custom section cap (20): 21st fails, delete + add in one batch succeeds.
		customOps := make([]projctx.PatchOp, projctx.MaxCustomSections)
		for i := 0; i < projctx.MaxCustomSections; i++ {
			customOps[i] = projctx.PatchOp{
				Op:      projctx.OpSetCustomSection,
				Slug:    ptr(fmt.Sprintf("note-%d", i)),
				Content: ptr("body"),
			}
		}
		if _, err := svc.Update(ctx, proj.ID, customOps, "user"); err != nil {
			t.Fatalf("seed 20 custom sections failed: %v", err)
		}
		_, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionCurrentGoal), Content: ptr("rollback me")},
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionPositioning), Content: ptr("rollback me too")},
			{Op: projctx.OpSetCustomSection, Slug: ptr("note-20"), Content: ptr("overflow")},
		}, "sam")
		if !errors.Is(err, domain.ErrValidation) || !strings.HasPrefix(err.Error(), "updates[2] was rejected (nothing in this batch was applied):") {
			t.Fatalf("expected updates[2] ErrValidation for 21st custom section, got: %v", err)
		}
		got, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpDeleteCustomSection, Slug: ptr("note-0")},
			{Op: projctx.OpSetCustomSection, Slug: ptr("note-20"), Title: ptr("Twenty"), Content: ptr("fits now")},
		}, "sam")
		if err != nil {
			t.Fatalf("delete+add custom section at 20/20 failed: %v", err)
		}
		if len(got.CustomSections) != projctx.MaxCustomSections {
			t.Fatalf("custom_sections count = %d, want %d", len(got.CustomSections), projctx.MaxCustomSections)
		}

		// Review Focus #5: key page role preservation ("money" survives omitted role; new page defaults to "other").
		_, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{
				Op: projctx.OpAddKeyPages,
				Pages: []projctx.KeyPageInput{
					{URL: "https://example.com", Role: ptr("money"), Notes: ptr("Primary conversion page")},
				},
			},
		}, "user")
		if err != nil {
			t.Fatalf("insert money key page failed: %v", err)
		}

		got, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{
				Op: projctx.OpAddKeyPages,
				Pages: []projctx.KeyPageInput{
					{URL: "https://www.Example.com/#hero", Topic: ptr("Homepage")},
					{URL: "https://example.com/about", Topic: ptr("About")},
				},
			},
		}, "mcp")
		if err != nil {
			t.Fatalf("re-add key pages with omitted role failed: %v", err)
		}
		if len(got.KeyPages) != 2 {
			t.Fatalf("key_pages count = %d, want 2: %+v", len(got.KeyPages), got.KeyPages)
		}
		byURL := make(map[string]projctx.KeyPage, len(got.KeyPages))
		for _, kp := range got.KeyPages {
			byURL[kp.URL] = kp
		}
		home, ok := byURL["https://example.com"]
		if !ok {
			t.Fatalf("expected canonicalized https://example.com, got %+v", got.KeyPages)
		}
		if home.Role != "money" {
			t.Fatalf("home.Role = %q, want %q (omitted role must preserve stored money role)", home.Role, "money")
		}
		if home.Topic == nil || *home.Topic != "Homepage" {
			t.Fatalf("home.Topic = %v, want Homepage", home.Topic)
		}
		if home.Notes == nil || *home.Notes != "Primary conversion page" {
			t.Fatalf("home.Notes = %v, want preserved note", home.Notes)
		}
		about, ok := byURL["https://example.com/about"]
		if !ok {
			t.Fatalf("expected https://example.com/about, got %+v", got.KeyPages)
		}
		if about.Role != "other" {
			t.Fatalf("new key page with omitted role got %q, want %q", about.Role, "other")
		}

		// Key page cap (100): fill to 100, 101st fails atomically, remove_key_pages + add_key_pages succeeds.
		extraPages := make([]projctx.KeyPageInput, projctx.MaxKeyPages-2)
		for i := range extraPages {
			extraPages[i] = projctx.KeyPageInput{
				URL: fmt.Sprintf("https://example.com/p/%d", i),
			}
		}
		got, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpAddKeyPages, Pages: extraPages},
		}, "user")
		if err != nil {
			t.Fatalf("fill 100 key pages failed: %v", err)
		}
		if len(got.KeyPages) != projctx.MaxKeyPages {
			t.Fatalf("key_pages count = %d, want %d", len(got.KeyPages), projctx.MaxKeyPages)
		}
		_, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetSection, Section: ptr(projctx.SectionCurrentGoal), Content: ptr("rollback keypage overflow")},
			{Op: projctx.OpAddKeyPages, Pages: []projctx.KeyPageInput{{URL: "https://example.com/p/overflow"}}},
		}, "sam")
		if !errors.Is(err, domain.ErrValidation) || !strings.HasPrefix(err.Error(), "updates[1] was rejected (nothing in this batch was applied):") {
			t.Fatalf("expected updates[1] ErrValidation for 101st key page, got: %v", err)
		}
		got, err = svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpRemoveKeyPages, URLs: []string{"http://www.EXAMPLE.com/p/0#top"}},
			{Op: projctx.OpAddKeyPages, Pages: []projctx.KeyPageInput{{URL: "https://example.com/p/100", Role: ptr("spoke")}}},
		}, "mcp")
		if err != nil {
			t.Fatalf("remove+add key page at 100/100 failed: %v", err)
		}
		if len(got.KeyPages) != projctx.MaxKeyPages {
			t.Fatalf("key_pages count after remove+add = %d, want %d", len(got.KeyPages), projctx.MaxKeyPages)
		}
		var sawRemovedPage, sawAddedPage bool
		for _, kp := range got.KeyPages {
			if kp.URL == "https://example.com/p/0" {
				sawRemovedPage = true
			}
			if kp.URL == "https://example.com/p/100" && kp.Role == "spoke" {
				sawAddedPage = true
			}
		}
		if sawRemovedPage || !sawAddedPage {
			t.Fatalf("expected /p/0 removed and /p/100 added (sawRemoved=%v sawAdded=%v)", sawRemovedPage, sawAddedPage)
		}
	})
}

func TestContext_ResearchLogUTCStampAnd90DayPrune(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b contextTestBackend) {
		proj := b.createProject(t, "Research Log Project "+uuid.NewString()[:8])
		otherProj := b.createProject(t, "Other Project "+uuid.NewString()[:8])
		svc := b.ctxSvc

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Insert a 91-day-old row (must be pruned), a 90-day-old row (must survive), and another project's row.
		expiredID := uuid.New()
		boundaryID := uuid.New()
		otherID := uuid.New()
		if err := b.seedResearchLog(ctx, []seedLogRow{
			{id: expiredID, projectID: proj.ID, daysAgo: 91, summary: "Expired 91-day entry", createdBy: "sam"},
			{id: boundaryID, projectID: proj.ID, daysAgo: 90, summary: "Boundary 90-day entry", createdBy: "sam"},
			{id: otherID, projectID: otherProj.ID, daysAgo: 95, summary: "Other project old entry", createdBy: "sam"},
		}); err != nil {
			t.Fatalf("seed research log rows failed: %v", err)
		}

		dbTodayUTC, err := b.currentUTCDate(ctx)
		if err != nil {
			t.Fatalf("query db UTC date failed: %v", err)
		}

		got, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpAppendResearchLog, Summary: ptr("Fresh SERP check. Verdict: target comparison terms.")},
		}, "sam")
		if err != nil {
			t.Fatalf("append_research_log failed: %v", err)
		}

		if len(got.ResearchLog) != 2 {
			t.Fatalf("research_log len = %d, want 2 (fresh + 90-day boundary, 91-day pruned): %+v", len(got.ResearchLog), got.ResearchLog)
		}
		if got.ResearchLog[0].EntryDate != dbTodayUTC {
			t.Fatalf("fresh entry_date = %q, want UTC today %q", got.ResearchLog[0].EntryDate, dbTodayUTC)
		}
		if got.ResearchLog[0].Summary != "Fresh SERP check. Verdict: target comparison terms." {
			t.Fatalf("fresh summary = %q", got.ResearchLog[0].Summary)
		}
		if got.ResearchLog[1].ID != boundaryID {
			t.Fatalf("expected 90-day boundary row %s to survive, got %+v", boundaryID, got.ResearchLog[1])
		}

		// Ensure pruning & remove_research_log are strictly scoped to project_id.
		if _, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpRemoveResearchLog, IDs: []uuid.UUID{otherID, boundaryID}},
		}, "user"); err != nil {
			t.Fatalf("remove_research_log failed: %v", err)
		}
		otherCount, err := b.countResearchLogByID(ctx, otherID)
		if err != nil {
			t.Fatalf("count other project log failed: %v", err)
		}
		if otherCount != 1 {
			t.Fatalf("other project's research log row was deleted (count=%d)", otherCount)
		}
	})
}

func TestContext_SaveOnboardingRejectsSelfCompetitorAndRendersMarkdownDigest(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b contextTestBackend) {
		proj := b.createProject(t, "Onboarding Project "+uuid.NewString()[:8])
		projSvc := b.projSvc
		svc := b.ctxSvc

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// 1. Self-domain competitor rejection (normalizing https://www.acme.com/blog == acme.com).
		_, _, err := svc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
			Name:   ptr("Acme Site"),
			Domain: "acme.com",
			Competitors: []projctx.CompetitorInput{
				{Domain: "https://www.acme.com/blog"},
			},
		}, "user")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation for self-competitor, got: %v", err)
		}
		if !strings.Contains(err.Error(), "Project domain cannot be listed as a competitor") {
			t.Fatalf("error = %q, want %q", err.Error(), "Project domain cannot be listed as a competitor")
		}

		// 2. Atomic rollback of projects table when a context op fails inside SaveOnboarding.
		_, _, err = svc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
			Name:             ptr("Should Roll Back"),
			BrandName:        ptr("Ghost Brand"),
			Domain:           "acme.com",
			DefaultCountry:   ptr("GB"),
			BusinessOverview: ptr(strings.Repeat("x", projctx.ProseMaxChars+1)),
		}, "user")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("expected ErrValidation when onboarding business_overview exceeds cap, got: %v", err)
		}
		unchangedProj, err := projSvc.Get(ctx, proj.ID, false)
		if err != nil {
			t.Fatalf("get project after onboarding rollback failed: %v", err)
		}
		if unchangedProj.Domain != nil || unchangedProj.BrandName != nil || unchangedProj.Name != proj.Name || unchangedProj.DefaultCountry != "US" {
			t.Fatalf("projects table was half-updated on failed onboarding: %+v", unchangedProj)
		}

		// 3. Valid atomic SaveOnboarding updates both projects and context tables.
		savedProj, savedCtx, err := svc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
			Name:             ptr("Acme Corp"),
			BrandName:        ptr("Acme"),
			Domain:           "https://WWW.Acme.com/",
			DefaultCountry:   ptr("GB"),
			BusinessOverview: ptr("We sell paint."),
			Competitors: []projctx.CompetitorInput{
				{Domain: "rival.io", Name: ptr("Rival"), Notes: ptr("Strong in UK")},
			},
			KeyPages: []projctx.KeyPageInput{
				{URL: "https://www.acme.com/pricing", Role: ptr("money"), Topic: ptr("Pricing"), Notes: ptr("Main funnel")},
			},
		}, "user")
		if err != nil {
			t.Fatalf("valid SaveOnboarding failed: %v", err)
		}
		if savedProj.Name != "Acme Corp" || savedProj.Domain == nil || *savedProj.Domain != "acme.com" ||
			savedProj.BrandName == nil || *savedProj.BrandName != "Acme" ||
			savedProj.DefaultCountry != "GB" || savedProj.LocationCode != 2826 || savedProj.DefaultLanguage != "en" {
			t.Fatalf("unexpected saved project: %+v", savedProj)
		}
		if savedCtx.BrandName == nil || *savedCtx.BrandName != "Acme" ||
			len(savedCtx.Sections) != 1 || len(savedCtx.Competitors) != 1 || len(savedCtx.KeyPages) != 1 {
			t.Fatalf("unexpected saved context: %+v", savedCtx)
		}
	})

	// 4. Exact RenderMarkdownDigest parity tests (pure unit, backend-independent).
	emptyDigest := projctx.RenderMarkdownDigest(projctx.ProjectContext{
		MissingSections: projctx.CanonicalSectionKeys,
	})
	wantEmpty := strings.Join([]string{
		"# Project context",
		"",
		"## Business overview",
		"",
		"_Empty_",
		"",
		"## Current goal",
		"",
		"_Empty_",
		"",
		"## Positioning",
		"",
		"_Empty_",
		"",
		"## Writing preferences",
		"",
		"_Empty_",
		"",
		"## Competitors",
		"",
		"_Empty_",
		"",
		"## Key pages",
		"",
		"_Empty_",
		"",
		"## Research log",
		"",
		"_Empty_",
		"",
		"## Report templates",
		"",
		"_Empty_",
		"",
		"Missing sections: business_overview, current_goal, positioning, writing_preferences",
	}, "\n")
	if emptyDigest != wantEmpty {
		t.Fatalf("empty digest mismatch:\n--- got ---\n%s\n--- want ---\n%s", emptyDigest, wantEmpty)
	}

	logID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	populatedDigest := projctx.RenderMarkdownDigest(projctx.ProjectContext{
		BrandName: ptr("Acme"),
		Sections: []projctx.Section{
			{Key: projctx.SectionBusinessOverview, Content: "We sell paint."},
			{Key: projctx.SectionCurrentGoal, Content: "Grow signups."},
			{Key: projctx.SectionPositioning, Content: "Fast setup."},
			{Key: projctx.SectionWritingPreferences, Content: "Plain voice."},
		},
		MissingSections: []string{},
		CustomSections: []projctx.CustomSection{
			{Slug: "launch-plan", Title: ptr("Launch plan"), Content: "Ship in Q4."},
			{Slug: "raw-slug", Title: nil, Content: "Fallback heading."},
		},
		Competitors: []projctx.Competitor{
			{Domain: "rival.io", Name: ptr("Rival"), Notes: ptr("Strong in UK")},
			{Domain: "minimal.com"},
		},
		KeyPages: []projctx.KeyPage{
			{URL: "https://acme.com/pricing", Role: "money", Topic: ptr("Pricing"), Notes: ptr("Main funnel")},
			{URL: "https://acme.com", Role: "other"},
		},
		ResearchLog: []projctx.ResearchLogEntry{
			{ID: logID, EntryDate: "2026-08-15", Summary: "Keyword research. Verdict: go.", CreatedBy: "sam"},
		},
	})
	wantPopulated := strings.Join([]string{
		"# Project context",
		"",
		"## Brand name",
		"",
		"Acme",
		"",
		"## Business overview",
		"",
		"We sell paint.",
		"",
		"## Current goal",
		"",
		"Grow signups.",
		"",
		"## Positioning",
		"",
		"Fast setup.",
		"",
		"## Writing preferences",
		"",
		"Plain voice.",
		"",
		"## Launch plan",
		"",
		"Ship in Q4.",
		"",
		"## raw-slug",
		"",
		"Fallback heading.",
		"",
		"## Competitors",
		"",
		"- rival.io \u2014 Rival (Strong in UK)",
		"- minimal.com",
		"",
		"## Key pages",
		"",
		"- https://acme.com/pricing \u2014 money \u00b7 Pricing (Main funnel)",
		"- https://acme.com \u2014 other",
		"",
		"## Research log (1 entry)",
		"",
		"- 2026-08-15: Keyword research. Verdict: go. [id: 11111111-2222-3333-4444-555555555555]",
		"",
		"## Report templates",
		"",
		"_Empty_",
		"",
		"Missing sections: none",
	}, "\n")
	if populatedDigest != wantPopulated {
		t.Fatalf("populated digest mismatch:\n--- got ---\n%s\n--- want ---\n%s", populatedDigest, wantPopulated)
	}

	// 20 entries triggers plural heading and truncation notice.
	twenty := make([]projctx.ResearchLogEntry, projctx.ResearchLogReadLimit)
	for i := range twenty {
		twenty[i] = projctx.ResearchLogEntry{
			ID:        logID,
			EntryDate: "2026-08-15",
			Summary:   "Keyword research.",
			CreatedBy: "sam",
		}
	}
	atLimit := projctx.RenderMarkdownDigest(projctx.ProjectContext{ResearchLog: twenty})
	if !strings.Contains(atLimit, "## Research log (20 entries)\n\n") {
		t.Fatalf("missing 20-entries heading:\n%s", atLimit)
	}
	if !strings.Contains(atLimit, "\n\n_Older entries within the 90-day window are omitted._\n\n## Report templates\n\n_Empty_\n\nMissing sections: none") {
		t.Fatalf("missing truncation notice:\n%s", atLimit)
	}
	if strings.Contains(populatedDigest, "_Older entries") {
		t.Fatalf("1-entry digest must not include omission notice")
	}
}

func TestContext_JSONPatchOpStrictDiscriminationAndURLNormalization(t *testing.T) {
	// URL normalization cases.
	urlCases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "https://www.Example.com/#hero", want: "https://example.com"},
		{raw: "http://WWW.Acme.com/pricing?plan=pro#faq", want: "https://acme.com/pricing?plan=pro"},
		{raw: "acme.com/blog/", want: "https://acme.com/blog/"},
		{raw: "example.com", want: "https://example.com"},
		{raw: "example.com/", want: "https://example.com"},
		{raw: "http://example.com:80/docs", want: "https://example.com/docs"},
		{raw: "https://example.com:443/", want: "https://example.com"},
		{raw: "https://example.com:8443/docs", want: "https://example.com:8443/docs"},
		{raw: "https://example.com?a=1", want: "https://example.com/?a=1"},
		{raw: "https://example.com:0/bad", wantErr: true},
		{raw: "https://example.com:99999/bad", wantErr: true},
		{raw: "ftp://example.com/file", wantErr: true},
		{raw: "http://127.0.0.1/admin", wantErr: true},
		{raw: "https://example.por/page", wantErr: true},
		{raw: "https://user:pass@example.com/page", wantErr: true},
		{raw: "javascript:alert(1)", wantErr: true},
		{raw: "   ", wantErr: true},
	}
	for _, tc := range urlCases {
		got, err := projctx.NormalizeKeyPageURL(tc.raw)
		if tc.wantErr {
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("NormalizeKeyPageURL(%q) = (%q, %v), want ErrValidation", tc.raw, got, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeKeyPageURL(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	// Valid JSON round-trip across all 10 ops.
	validJSON := `[
		{"op":"set_brand_name","brand_name":"Acme"},
		{"op":"set_section","section":"current_goal","content":"Grow"},
		{"op":"set_custom_section","slug":"q4-plan","title":"Q4 Plan","content":"Ship"},
		{"op":"delete_custom_section","slug":"q4-plan"},
		{"op":"add_competitors","competitors":[{"domain":"rival.com","name":"Rival","notes":"Note"}]},
		{"op":"remove_competitors","domains":["rival.com"]},
		{"op":"add_key_pages","pages":[{"url":"https://acme.com","role":"money","topic":"Home","notes":"Note"}]},
		{"op":"remove_key_pages","urls":["https://acme.com"]},
		{"op":"append_research_log","summary":"Checked SERPs"},
		{"op":"remove_research_log","ids":["11111111-2222-3333-4444-555555555555"]}
	]`
	var ops []projctx.PatchOp
	if err := json.Unmarshal([]byte(validJSON), &ops); err != nil {
		t.Fatalf("unmarshal 10 valid ops failed: %v", err)
	}
	if len(ops) != 10 {
		t.Fatalf("decoded %d ops, want 10", len(ops))
	}

	// Invalid JSON payloads must fail strictly with ErrValidation.
	invalidOps := []string{
		`null`,
		`123`,
		`{}`,
		`{"op":"unknown_op"}`,
		`{"op":"set_section","section":"current_goal","contents":"typo"}`,
		`{"op":"set_brand_name","brand_name":"Acme","section":"current_goal"}`,
		`{"op":"add_competitors","competitors":[{"domain":"rival.com","extra":true}]}`,
		`{"op":"add_key_pages","pages":[{"url":"https://acme.com","extra":true}]}`,
		`{"op":"remove_research_log","ids":["not-a-uuid"]}`,
	}
	for _, raw := range invalidOps {
		var op projctx.PatchOp
		err := json.Unmarshal([]byte(raw), &op)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("json.Unmarshal(%s) err = %v, want ErrValidation", raw, err)
		}
	}

	// Go-constructed PatchOp with cross-op stray fields must fail in ResolveUpdates.
	_, err := projctx.ResolveUpdates([]projctx.PatchOp{
		{
			Op:        projctx.OpSetSection,
			Section:   ptr(projctx.SectionCurrentGoal),
			Content:   ptr("Grow"),
			BrandName: ptr("Stray"),
		},
	}, projctx.CurrentState{})
	if !errors.Is(err, domain.ErrValidation) || !strings.HasPrefix(err.Error(), "updates[0] was rejected (nothing in this batch was applied):") {
		t.Fatalf("expected updates[0] ErrValidation for cross-op stray field, got: %v", err)
	}

	// Split-op cap evasion across two ops at 99/100 must fail at updates[1].
	ninetyNine := make(map[string]struct{}, projctx.MaxCompetitors-1)
	for i := 0; i < projctx.MaxCompetitors-1; i++ {
		ninetyNine[fmt.Sprintf("c%d.example.com", i)] = struct{}{}
	}
	_, err = projctx.ResolveUpdates([]projctx.PatchOp{
		{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "new1.example.com"}}},
		{Op: projctx.OpAddCompetitors, Competitors: []projctx.CompetitorInput{{Domain: "new2.example.com"}}},
	}, projctx.CurrentState{Domains: ninetyNine})
	if !errors.Is(err, domain.ErrValidation) || !strings.HasPrefix(err.Error(), "updates[1] was rejected (nothing in this batch was applied):") {
		t.Fatalf("expected updates[1] ErrValidation for split-op cap evasion, got: %v", err)
	}
}

func TestContext_NotFoundAndConcurrentCapSerialization(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b contextTestBackend) {
		proj := b.createProject(t, "Concurrent Cap Project "+uuid.NewString()[:8])
		_ = b.createProject(t, "Keeper Project "+uuid.NewString()[:8])
		projSvc := b.projSvc
		svc := b.ctxSvc

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Missing project returns ErrNotFound.
		if _, err := svc.GetContext(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("GetContext missing project err = %v, want ErrNotFound", err)
		}

		// Seed 99 competitors, then race 4 goroutines each trying to add a distinct 100th competitor.
		seed := make([]projctx.CompetitorInput, projctx.MaxCompetitors-1)
		for i := range seed {
			seed[i] = projctx.CompetitorInput{Domain: fmt.Sprintf("race%d.example.com", i)}
		}
		if _, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpAddCompetitors, Competitors: seed},
		}, "user"); err != nil {
			t.Fatalf("seed 99 competitors failed: %v", err)
		}

		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, errs[idx] = svc.Update(ctx, proj.ID, []projctx.PatchOp{
					{
						Op: projctx.OpAddCompetitors,
						Competitors: []projctx.CompetitorInput{
							{Domain: fmt.Sprintf("winner%d.example.com", idx)},
						},
					},
				}, "sam")
			}(i)
		}
		wg.Wait()

		var okCount, valCount int
		for _, err := range errs {
			if err == nil {
				okCount++
			} else if errors.Is(err, domain.ErrValidation) {
				valCount++
			} else {
				t.Fatalf("unexpected concurrent error: %v", err)
			}
		}
		if okCount != 1 || valCount != 3 {
			t.Fatalf("concurrent 99->100 race: ok=%d validation=%d, want ok=1 validation=3", okCount, valCount)
		}

		// Archived project returns ErrNotFound for GetContext, Update, and SaveOnboarding.
		if _, err := projSvc.Archive(ctx, proj.ID); err != nil {
			t.Fatalf("archive project failed: %v", err)
		}
		if _, err := svc.GetContext(ctx, proj.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("GetContext on archived project = %v, want ErrNotFound", err)
		}
		if _, err := svc.Update(ctx, proj.ID, []projctx.PatchOp{
			{Op: projctx.OpSetBrandName, BrandName: ptr("Nope")},
		}, "user"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("Update on archived project = %v, want ErrNotFound", err)
		}
		if _, _, err := svc.SaveOnboarding(ctx, proj.ID, projctx.OnboardingSaveInput{
			Domain: "acme.com",
		}, "user"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("SaveOnboarding on archived project = %v, want ErrNotFound", err)
		}
	})
}

func TestContextStore_RejectsUnsupportedResolvedOpKind(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b contextTestBackend) {
		proj := b.createProject(t, "Invalid OpKind Project "+uuid.NewString()[:8])

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := b.store.ApplyPatchBatch(ctx, proj.ID, "user", func(projctx.CurrentState) ([]projctx.ResolvedOp, error) {
			return []projctx.ResolvedOp{
				{Kind: projctx.OpKindSetBrandName, BrandName: ptr("ShouldRollback")},
				{Kind: projctx.ResolvedOpKind("invalid_op_kind")},
			}, nil
		})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ApplyPatchBatch(invalid op kind) err = %v, want domain.ErrValidation", err)
		}

		got, err := b.ctxSvc.GetContext(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GetContext after rolled-back invalid op kind: %v", err)
		}
		if got.BrandName != nil {
			t.Fatalf("BrandName = %q after invalid op kind failure, want nil (rolled back)", *got.BrandName)
		}
	})
}
