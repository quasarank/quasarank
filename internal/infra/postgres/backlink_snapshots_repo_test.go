package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

func int64Ptr(v int64) *int64 { return &v }

func TestMigration00006_UpDownUp_AndSchemaVersionFreeze(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("initial MigrateUp failed: %v", err)
	}
	if err := postgres.MigrateDownTo(ctx, dsn, 5); err != nil {
		t.Fatalf("MigrateDownTo(5) failed: %v", err)
	}
	// Always restore the shared test DB to latest migration on exit.
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'backlink_snapshots'
		)
	`).Scan(&exists); err != nil {
		t.Fatalf("check backlink_snapshots absence after down: %v", err)
	}
	if exists {
		t.Fatal("expected public.backlink_snapshots to be dropped after MigrateDownTo(5)")
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after down to 5: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after MigrateDownTo(5) = %d, want 2", schemaVersion)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}

	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after MigrateUp(00006): %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after migration 00006 = %d, want 2 (frozen)", schemaVersion)
	}

	var v6Applied int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 6 AND is_applied = true`).Scan(&v6Applied); err != nil {
		t.Fatalf("query goose_db_version for v6: %v", err)
	}
	if v6Applied != 1 {
		t.Fatalf("goose_db_version applied count for version 6 = %d, want 1", v6Applied)
	}

	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'backlink_snapshots'
		)
	`).Scan(&exists); err != nil {
		t.Fatalf("check backlink_snapshots existence after up: %v", err)
	}
	if !exists {
		t.Fatal("expected public.backlink_snapshots to exist after MigrateUp")
	}

	expectedIndexes := []string{
		"backlink_snapshots_project_captured_idx",
		"backlink_snapshots_project_domain_captured_idx",
	}
	idxRows, err := pool.Query(ctx, `
		SELECT indexname
		FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'backlink_snapshots'
	`)
	if err != nil {
		t.Fatalf("query pg_indexes for backlink_snapshots: %v", err)
	}
	defer idxRows.Close()

	actualIndexes := make(map[string]bool)
	for idxRows.Next() {
		var name string
		if err := idxRows.Scan(&name); err != nil {
			t.Fatalf("scan indexname: %v", err)
		}
		actualIndexes[name] = true
	}
	if err := idxRows.Err(); err != nil {
		t.Fatalf("iterate pg_indexes: %v", err)
	}
	for _, idxName := range expectedIndexes {
		if !actualIndexes[idxName] {
			t.Fatalf("expected index public.%s to exist in pg_indexes after migration 00006", idxName)
		}
	}
}

func TestBacklinkSnapshots_ConstraintsSanitizationAndImmutability(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	projRepo := postgres.NewProjectRepository(pool)
	origDomain := "acme.example.com"
	proj, err := projRepo.Create(ctx, projects.Project{
		Name:            "Backlinks Constraints PG",
		Domain:          &origDomain,
		DefaultCountry:  projects.DefaultCountry,
		LocationCode:    projects.DefaultLocationCode,
		DefaultLanguage: projects.DefaultLanguage,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, proj.ID)
	})

	store := postgres.NewBacklinkSnapshotStore(pool)

	invalidCases := []struct {
		name    string
		snap    backlinks.BacklinkSnapshot
		wantErr error
	}{
		{
			name:    "rank_below_zero",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", Rank: intPtr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "rank_above_100",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", Rank: intPtr(101)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_backlinks",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", Backlinks: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_referring_domains",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", ReferringDomains: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_broken_backlinks",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", BrokenBacklinks: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_new_backlinks",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", NewBacklinks: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_lost_backlinks",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", LostBacklinks: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_new_referring_domains",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", NewReferringDomains: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "negative_lost_referring_domains",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "acme.example.com", LostReferringDomains: int64Ptr(-1)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "blank_domain",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "   "},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "nul_only_domain",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: "\x00  "},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "domain_over_255_chars",
			snap:    backlinks.BacklinkSnapshot{ProjectID: proj.ID, Domain: strings.Repeat("a", 256)},
			wantErr: domain.ErrValidation,
		},
		{
			name:    "unknown_project_id",
			snap:    backlinks.BacklinkSnapshot{ProjectID: uuid.New(), Domain: "acme.example.com"},
			wantErr: domain.ErrNotFound,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.Insert(ctx, tc.snap); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Insert(%s) error = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	// NUL sanitization + nullable metrics round-trip as nil + default ID/CapturedAt.
	nulSnap, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID: proj.ID,
		Domain:    "acme\x00.example.com",
	})
	if err != nil {
		t.Fatalf("Insert with NUL byte and nil metrics failed: %v", err)
	}
	if nulSnap.ID == uuid.Nil {
		t.Fatal("expected generated non-nil snapshot ID")
	}
	if nulSnap.ProjectID != proj.ID {
		t.Fatalf("ProjectID = %s, want %s", nulSnap.ProjectID, proj.ID)
	}
	if nulSnap.Domain != "acme.example.com" {
		t.Fatalf("Domain = %q, want %q", nulSnap.Domain, "acme.example.com")
	}
	if nulSnap.CapturedAt.IsZero() || nulSnap.CapturedAt.Location() != time.UTC {
		t.Fatalf("CapturedAt = %v (loc %v), want non-zero UTC", nulSnap.CapturedAt, nulSnap.CapturedAt.Location())
	}
	if nulSnap.Rank != nil || nulSnap.Backlinks != nil || nulSnap.ReferringDomains != nil ||
		nulSnap.BrokenBacklinks != nil || nulSnap.NewBacklinks != nil || nulSnap.LostBacklinks != nil ||
		nulSnap.NewReferringDomains != nil || nulSnap.LostReferringDomains != nil {
		t.Fatalf("expected all nullable metrics to round-trip as nil, got %+v", nulSnap)
	}

	// Non-nil metrics round-trip verbatim (plus boundary rank=0 and rank=100).
	capturedFull := time.Date(2026, 11, 29, 10, 15, 30, 123456000, time.UTC)
	fullSnap, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:            proj.ID,
		Domain:               "acme.example.com",
		Rank:                 intPtr(87),
		Backlinks:            int64Ptr(123456),
		ReferringDomains:     int64Ptr(987),
		BrokenBacklinks:      int64Ptr(12),
		NewBacklinks:         int64Ptr(45),
		LostBacklinks:        int64Ptr(8),
		NewReferringDomains:  int64Ptr(6),
		LostReferringDomains: int64Ptr(2),
		CapturedAt:           capturedFull,
	})
	if err != nil {
		t.Fatalf("Insert full metrics failed: %v", err)
	}
	if fullSnap.Rank == nil || *fullSnap.Rank != 87 ||
		fullSnap.Backlinks == nil || *fullSnap.Backlinks != 123456 ||
		fullSnap.ReferringDomains == nil || *fullSnap.ReferringDomains != 987 ||
		fullSnap.BrokenBacklinks == nil || *fullSnap.BrokenBacklinks != 12 ||
		fullSnap.NewBacklinks == nil || *fullSnap.NewBacklinks != 45 ||
		fullSnap.LostBacklinks == nil || *fullSnap.LostBacklinks != 8 ||
		fullSnap.NewReferringDomains == nil || *fullSnap.NewReferringDomains != 6 ||
		fullSnap.LostReferringDomains == nil || *fullSnap.LostReferringDomains != 2 ||
		!fullSnap.CapturedAt.Equal(capturedFull) {
		t.Fatalf("full snapshot mismatch: %+v", fullSnap)
	}

	if _, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:  proj.ID,
		Domain:     "acme.example.com",
		Rank:       intPtr(0),
		Backlinks:  int64Ptr(0),
		CapturedAt: capturedFull.Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("Insert boundary rank=0 failed: %v", err)
	}
	if _, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:  proj.ID,
		Domain:     "acme.example.com",
		Rank:       intPtr(100),
		CapturedAt: capturedFull.Add(-3 * time.Hour),
	}); err != nil {
		t.Fatalf("Insert boundary rank=100 failed: %v", err)
	}

	// Updating projects.domain must NOT rewrite historical backlink_snapshots.domain.
	if _, err := projRepo.Update(ctx, proj.ID, projects.ProjectUpdate{
		Domain: projects.OptionalStringValue("rebranded.example.com"),
	}); err != nil {
		t.Fatalf("update project domain: %v", err)
	}

	listed, err := store.List(ctx, backlinks.SnapshotListFilter{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("List after project domain update: %v", err)
	}
	if len(listed) != 4 {
		t.Fatalf("len(listed) = %d, want 4", len(listed))
	}
	for _, row := range listed {
		if row.Domain != "acme.example.com" {
			t.Fatalf("snapshot %s domain mutated to %q, want immutable %q", row.ID, row.Domain, "acme.example.com")
		}
	}

	var foundFull, foundNil *backlinks.BacklinkSnapshot
	for i := range listed {
		switch listed[i].ID {
		case fullSnap.ID:
			foundFull = &listed[i]
		case nulSnap.ID:
			foundNil = &listed[i]
		}
	}
	if foundNil == nil || foundNil.Rank != nil || foundNil.Backlinks != nil || foundNil.ReferringDomains != nil {
		t.Fatalf("listed nil-metrics snapshot mismatch: %+v", foundNil)
	}
	if foundFull == nil ||
		foundFull.Rank == nil || *foundFull.Rank != 87 ||
		foundFull.Backlinks == nil || *foundFull.Backlinks != 123456 ||
		foundFull.ReferringDomains == nil || *foundFull.ReferringDomains != 987 ||
		foundFull.BrokenBacklinks == nil || *foundFull.BrokenBacklinks != 12 ||
		foundFull.NewBacklinks == nil || *foundFull.NewBacklinks != 45 ||
		foundFull.LostBacklinks == nil || *foundFull.LostBacklinks != 8 ||
		foundFull.NewReferringDomains == nil || *foundFull.NewReferringDomains != 6 ||
		foundFull.LostReferringDomains == nil || *foundFull.LostReferringDomains != 2 ||
		!foundFull.CapturedAt.Equal(capturedFull) {
		t.Fatalf("listed full-metrics snapshot mismatch: %+v", foundFull)
	}
}

func TestBacklinkSnapshots_ProjectIsolationAndCascade(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	projRepo := postgres.NewProjectRepository(pool)
	domA := "alpha.example.com"
	domB := "gamma.example.com"
	projA, err := projRepo.Create(ctx, projects.Project{
		Name:            "Backlinks Isolation A PG",
		Domain:          &domA,
		DefaultCountry:  projects.DefaultCountry,
		LocationCode:    projects.DefaultLocationCode,
		DefaultLanguage: projects.DefaultLanguage,
	})
	if err != nil {
		t.Fatalf("create projA: %v", err)
	}
	projB, err := projRepo.Create(ctx, projects.Project{
		Name:            "Backlinks Isolation B PG",
		Domain:          &domB,
		DefaultCountry:  projects.DefaultCountry,
		LocationCode:    projects.DefaultLocationCode,
		DefaultLanguage: projects.DefaultLanguage,
	})
	if err != nil {
		t.Fatalf("create projB: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = ANY($1)`, []uuid.UUID{projA.ID, projB.ID})
	})

	store := postgres.NewBacklinkSnapshotStore(pool)

	// Empty project returns non-nil empty slice.
	emptyRows, err := store.List(ctx, backlinks.SnapshotListFilter{ProjectID: projA.ID})
	if err != nil {
		t.Fatalf("List empty project failed: %v", err)
	}
	if emptyRows == nil || len(emptyRows) != 0 {
		t.Fatalf("List empty project = %#v, want non-nil empty slice", emptyRows)
	}

	base := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	lowID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	highID := uuid.MustParse("ffffffff-ffff-4fff-8fff-ffffffffffff")

	a1, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:  projA.ID,
		Domain:     "alpha.example.com",
		Rank:       intPtr(40),
		CapturedAt: base,
	})
	if err != nil {
		t.Fatalf("insert a1: %v", err)
	}
	a2Low, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ID:         lowID,
		ProjectID:  projA.ID,
		Domain:     "alpha.example.com",
		Rank:       intPtr(50),
		CapturedAt: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("insert a2Low: %v", err)
	}
	a2High, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ID:         highID,
		ProjectID:  projA.ID,
		Domain:     "alpha.example.com",
		Rank:       intPtr(55),
		CapturedAt: base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("insert a2High: %v", err)
	}
	a3Beta, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:  projA.ID,
		Domain:     "beta.example.com",
		Rank:       intPtr(60),
		CapturedAt: base.Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("insert a3Beta: %v", err)
	}

	b1, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:  projB.ID,
		Domain:     "alpha.example.com",
		Rank:       intPtr(70),
		CapturedAt: base.Add(3 * time.Hour),
	})
	if err != nil {
		t.Fatalf("insert b1: %v", err)
	}
	b2, err := store.Insert(ctx, backlinks.BacklinkSnapshot{
		ProjectID:  projB.ID,
		Domain:     "gamma.example.com",
		Rank:       intPtr(80),
		CapturedAt: base.Add(4 * time.Hour),
	})
	if err != nil {
		t.Fatalf("insert b2: %v", err)
	}

	// Project A unfiltered: ordered captured_at DESC, id DESC; isolated from Project B.
	gotA, err := store.List(ctx, backlinks.SnapshotListFilter{ProjectID: projA.ID})
	if err != nil {
		t.Fatalf("List projA failed: %v", err)
	}
	wantAOrder := []uuid.UUID{a3Beta.ID, a2High.ID, a2Low.ID, a1.ID}
	if len(gotA) != len(wantAOrder) {
		t.Fatalf("List projA len = %d, want %d", len(gotA), len(wantAOrder))
	}
	for i, wantID := range wantAOrder {
		if gotA[i].ID != wantID {
			t.Fatalf("List projA[%d].ID = %s, want %s", i, gotA[i].ID, wantID)
		}
		if gotA[i].ProjectID != projA.ID {
			t.Fatalf("List projA[%d].ProjectID = %s, want %s", i, gotA[i].ProjectID, projA.ID)
		}
	}

	// Optional Domain filter (including whitespace/NUL trimming).
	gotAlpha, err := store.List(ctx, backlinks.SnapshotListFilter{
		ProjectID: projA.ID,
		Domain:    "  alpha\x00.example.com  ",
	})
	if err != nil {
		t.Fatalf("List projA domain filter failed: %v", err)
	}
	wantAlphaOrder := []uuid.UUID{a2High.ID, a2Low.ID, a1.ID}
	if len(gotAlpha) != len(wantAlphaOrder) {
		t.Fatalf("List projA alpha len = %d, want %d", len(gotAlpha), len(wantAlphaOrder))
	}
	for i, wantID := range wantAlphaOrder {
		if gotAlpha[i].ID != wantID {
			t.Fatalf("List projA alpha[%d].ID = %s, want %s", i, gotAlpha[i].ID, wantID)
		}
	}

	// Non-matching domain returns non-nil empty slice.
	noMatch, err := store.List(ctx, backlinks.SnapshotListFilter{
		ProjectID: projA.ID,
		Domain:    "nomatch.example.com",
	})
	if err != nil {
		t.Fatalf("List non-matching domain failed: %v", err)
	}
	if noMatch == nil || len(noMatch) != 0 {
		t.Fatalf("List non-matching domain = %#v, want non-nil empty slice", noMatch)
	}

	// Limit enforcement and cap handling.
	limited, err := store.List(ctx, backlinks.SnapshotListFilter{
		ProjectID: projA.ID,
		Limit:     2,
	})
	if err != nil {
		t.Fatalf("List with Limit=2 failed: %v", err)
	}
	if len(limited) != 2 || limited[0].ID != a3Beta.ID || limited[1].ID != a2High.ID {
		t.Fatalf("List(Limit=2) = %+v, want [%s, %s]", limited, a3Beta.ID, a2High.ID)
	}

	capped, err := store.List(ctx, backlinks.SnapshotListFilter{
		ProjectID: projA.ID,
		Limit:     backlinks.MaxSnapshotsLimit + 250,
	})
	if err != nil {
		t.Fatalf("List with Limit > MaxSnapshotsLimit failed: %v", err)
	}
	if len(capped) != 4 {
		t.Fatalf("List(Limit > max) len = %d, want 4", len(capped))
	}

	// Cascade delete: deleting projA removes all its snapshots while keeping projB intact.
	if err := projRepo.Delete(ctx, projA.ID); err != nil {
		t.Fatalf("delete projA: %v", err)
	}

	var remainingA int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.backlink_snapshots WHERE project_id = $1`, projA.ID).Scan(&remainingA); err != nil {
		t.Fatalf("count remaining projA snapshots: %v", err)
	}
	if remainingA != 0 {
		t.Fatalf("remaining projA snapshots after project delete = %d, want 0 (ON DELETE CASCADE)", remainingA)
	}

	afterDeleteA, err := store.List(ctx, backlinks.SnapshotListFilter{ProjectID: projA.ID})
	if err != nil {
		t.Fatalf("List deleted projA failed: %v", err)
	}
	if afterDeleteA == nil || len(afterDeleteA) != 0 {
		t.Fatalf("List deleted projA = %#v, want non-nil empty slice", afterDeleteA)
	}

	gotB, err := store.List(ctx, backlinks.SnapshotListFilter{ProjectID: projB.ID})
	if err != nil {
		t.Fatalf("List projB after projA delete failed: %v", err)
	}
	if len(gotB) != 2 || gotB[0].ID != b2.ID || gotB[1].ID != b1.ID {
		t.Fatalf("List projB after projA delete = %+v, want [%s, %s]", gotB, b2.ID, b1.ID)
	}
}
