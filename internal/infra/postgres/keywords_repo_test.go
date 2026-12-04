package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

func intPtrPG(v int) *int             { return &v }
func float64PtrPG(v float64) *float64 { return &v }
func strPtrPG(v string) *string       { return &v }

func openKeywordsTestPG(t *testing.T) (context.Context, *pgxpool.Pool, projects.Repository, keywords.Repository) {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("postgres.OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	return ctx, pool, postgres.NewProjectRepository(pool), postgres.NewKeywordsRepository(pool)
}

func createTestProjectPG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repo projects.Repository, name string) projects.Project {
	t.Helper()
	p, err := repo.Create(ctx, projects.Project{
		ID:              uuid.New(),
		Name:            name,
		DefaultCountry:  projects.DefaultCountry,
		LocationCode:    projects.DefaultLocationCode,
		DefaultLanguage: projects.DefaultLanguage,
	})
	if err != nil {
		t.Fatalf("create project %q: %v", name, err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, p.ID)
	})
	return p
}

func TestMigration00005_UpDownUp_AndSchemaVersionFreeze(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("initial MigrateUp failed: %v", err)
	}
	if err := postgres.MigrateDownTo(ctx, dsn, 4); err != nil {
		t.Fatalf("MigrateDownTo(4) failed: %v", err)
	}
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

	tables := []string{
		"saved_keywords",
		"saved_keyword_tags",
		"saved_keyword_tag_assignments",
		"keyword_metrics",
	}

	for _, tbl := range tables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check %s absence after down: %v", tbl, err)
		}
		if exists {
			t.Fatalf("expected public.%s to be dropped after MigrateDownTo(4)", tbl)
		}
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after down to 4: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after MigrateDownTo(4) = %d, want 2", schemaVersion)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}

	// Hard Gate G1 invariant: 00005 MUST NOT touch public.lab_schema_meta.
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after MigrateUp(00005): %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after migration 00005 = %d, want 2 (frozen)", schemaVersion)
	}

	var v5Applied int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 5 AND is_applied = true`).Scan(&v5Applied); err != nil {
		t.Fatalf("query goose_db_version for v5: %v", err)
	}
	if v5Applied != 1 {
		t.Fatalf("goose_db_version applied count for version 5 = %d, want 1", v5Applied)
	}

	for _, tbl := range tables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check %s existence after up: %v", tbl, err)
		}
		if !exists {
			t.Fatalf("expected public.%s to exist after MigrateUp", tbl)
		}
	}

	expectedIndexes := map[string][]string{
		"saved_keywords":                {"saved_keywords_project_created_idx", "saved_keywords_unique_project_keyword_location_language"},
		"saved_keyword_tags":            {"saved_keyword_tags_project_name_idx", "saved_keyword_tags_project_normalized_name_idx"},
		"saved_keyword_tag_assignments": {"saved_keyword_tag_assignments_tag_idx", "saved_keyword_tag_assignments_unique_idx"},
		"keyword_metrics":               {"keyword_metrics_lookup_idx", "keyword_metrics_unique_project_keyword_location_language"},
	}

	for tbl, wantIdxs := range expectedIndexes {
		idxRows, err := pool.Query(ctx, `
			SELECT indexname FROM pg_indexes
			WHERE schemaname = 'public' AND tablename = $1
		`, tbl)
		if err != nil {
			t.Fatalf("query pg_indexes for %s: %v", tbl, err)
		}
		actual := make(map[string]bool)
		for idxRows.Next() {
			var name string
			if err := idxRows.Scan(&name); err != nil {
				idxRows.Close()
				t.Fatalf("scan indexname: %v", err)
			}
			actual[name] = true
		}
		if err := idxRows.Err(); err != nil {
			idxRows.Close()
			t.Fatalf("iterate pg_indexes: %v", err)
		}
		idxRows.Close()
		for _, want := range wantIdxs {
			if !actual[want] {
				t.Fatalf("expected index public.%s on table %s after migration 00005", want, tbl)
			}
		}
	}
}

func TestKeywordsRepo_ConstraintsSanitizationAndCascade(t *testing.T) {
	ctx, pool, projRepo, kwRepo := openKeywordsTestPG(t)
	proj := createTestProjectPG(t, ctx, pool, projRepo, "kw-constraints-pg")

	assertCheckViolation := func(name, query string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, query, args...)
		if err == nil {
			t.Fatalf("CHECK case %q succeeded unexpectedly", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("CHECK case %q error = %v, want PostgreSQL SQLSTATE 23514", name, err)
		}
	}

	// saved_keywords CHECK constraints.
	assertCheckViolation("non_lowercased_saved_keyword", `
		INSERT INTO public.saved_keywords (id, project_id, keyword, location_code, language_code)
		VALUES ($1, $2, $3, 2840, 'en')
	`, uuid.New(), proj.ID, "B2B SaaS")
	assertCheckViolation("invalid_saved_keyword_location", `
		INSERT INTO public.saved_keywords (id, project_id, keyword, location_code, language_code)
		VALUES ($1, $2, $3, 0, 'en')
	`, uuid.New(), proj.ID, "b2b saas")

	// saved_keyword_tags CHECK constraints.
	assertCheckViolation("invalid_tag_color_neon", `
		INSERT INTO public.saved_keyword_tags (id, project_id, name, normalized_name, color)
		VALUES ($1, $2, 'Priority', 'priority', 'neon')
	`, uuid.New(), proj.ID)
	assertCheckViolation("non_lowercased_tag_normalized_name", `
		INSERT INTO public.saved_keyword_tags (id, project_id, name, normalized_name, color)
		VALUES ($1, $2, 'Priority', 'Priority', 'sky')
	`, uuid.New(), proj.ID)

	// keyword_metrics CHECK constraints.
	baseMetricSQL := `
		INSERT INTO public.keyword_metrics (
			id, project_id, keyword, location_code, language_code,
			search_volume, cpc, competition, keyword_difficulty, intent, monthly_searches
		) VALUES ($1, $2, $3, 2840, 'en', $4, $5, $6, $7, $8, $9::jsonb)
	`
	assertCheckViolation("negative_search_volume", baseMetricSQL, uuid.New(), proj.ID, "kw1", -1, 1.0, 0.5, 50, "commercial", "[]")
	assertCheckViolation("negative_cpc", baseMetricSQL, uuid.New(), proj.ID, "kw2", 100, -0.01, 0.5, 50, "commercial", "[]")
	assertCheckViolation("competition_above_one", baseMetricSQL, uuid.New(), proj.ID, "kw3", 100, 1.0, 1.5, 50, "commercial", "[]")
	assertCheckViolation("competition_below_zero", baseMetricSQL, uuid.New(), proj.ID, "kw4", 100, 1.0, -0.1, 50, "commercial", "[]")
	assertCheckViolation("kd_above_100", baseMetricSQL, uuid.New(), proj.ID, "kw5", 100, 1.0, 0.5, 101, "commercial", "[]")
	assertCheckViolation("kd_below_zero", baseMetricSQL, uuid.New(), proj.ID, "kw6", 100, 1.0, 0.5, -1, "commercial", "[]")
	assertCheckViolation("invalid_intent_shopping", baseMetricSQL, uuid.New(), proj.ID, "kw7", 100, 1.0, 0.5, 50, "shopping", "[]")
	assertCheckViolation("non_array_monthly_searches", baseMetricSQL, uuid.New(), proj.ID, "kw8", 100, 1.0, 0.5, 50, "commercial", "{}")
	assertCheckViolation("non_lowercased_metric_keyword", baseMetricSQL, uuid.New(), proj.ID, "UpperCase", 100, 1.0, 0.5, 50, "commercial", "[]")

	// NUL byte sanitization on repository writes.
	fetched := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	ids, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    proj.ID,
		Keywords:     []string{"  B2B\x00 CRM  "},
		LocationCode: 2840,
		LanguageCode: "en\x00",
		TagNames:     []string{"  High\x00   Intent  "},
		TagMode:      "append",
		Metrics: []keywords.KeywordMetricUpsert{{
			Keyword:           "b2b\x00 crm",
			LocationCode:      2840,
			LanguageCode:      "en\x00",
			SearchVolume:      intPtrPG(1200),
			CPC:               float64PtrPG(3.5),
			Competition:       float64PtrPG(0.45),
			KeywordDifficulty: intPtrPG(42),
			Intent:            strPtrPG("commer\x00cial"),
			MonthlySearches:   []keywords.MonthlySearchPoint{{Year: 2026, Month: 11, SearchVolume: 1200}},
			FetchedAt:         fetched,
		}},
	})
	if err != nil {
		t.Fatalf("SaveKeywords with NUL bytes failed: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("SaveKeywords len(ids) = %d, want 1", len(ids))
	}

	page, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: proj.ID})
	if err != nil {
		t.Fatalf("ListSavedKeywords failed: %v", err)
	}
	if page.TotalCount != 1 || len(page.Rows) != 1 {
		t.Fatalf("ListSavedKeywords returned %d/%d rows, want 1", len(page.Rows), page.TotalCount)
	}
	row := page.Rows[0]
	if row.Keyword != "b2b crm" {
		t.Fatalf("sanitized keyword = %q, want %q", row.Keyword, "b2b crm")
	}
	if row.Intent == nil || *row.Intent != "commercial" {
		t.Fatalf("sanitized intent = %v, want commercial", row.Intent)
	}
	if len(row.Tags) != 1 || row.Tags[0].Name != "High Intent" || row.Tags[0].NormalizedName != "high intent" {
		t.Fatalf("sanitized tags = %+v, want [High Intent / high intent]", row.Tags)
	}
	if len(row.MonthlySearches) != 1 || row.MonthlySearches[0].SearchVolume != 1200 {
		t.Fatalf("monthly searches = %+v, want 1 entry", row.MonthlySearches)
	}

	// DELETE FROM projects cascades all 4 tables.
	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, proj.ID); err != nil {
		t.Fatalf("delete project failed: %v", err)
	}

	for _, check := range []struct {
		name  string
		query string
	}{
		{"saved_keywords", `SELECT COUNT(*) FROM public.saved_keywords WHERE project_id = $1`},
		{"saved_keyword_tags", `SELECT COUNT(*) FROM public.saved_keyword_tags WHERE project_id = $1`},
		{"saved_keyword_tag_assignments", `SELECT COUNT(*) FROM public.saved_keyword_tag_assignments WHERE saved_keyword_id = $1`},
		{"keyword_metrics", `SELECT COUNT(*) FROM public.keyword_metrics WHERE project_id = $1`},
	} {
		arg := proj.ID
		if check.name == "saved_keyword_tag_assignments" {
			arg = ids[0]
		}
		var cnt int
		if err := pool.QueryRow(ctx, check.query, arg).Scan(&cnt); err != nil {
			t.Fatalf("count %s after cascade: %v", check.name, err)
		}
		if cnt != 0 {
			t.Fatalf("expected %s count = 0 after project cascade delete, got %d", check.name, cnt)
		}
	}
}

func TestKeywordsRepo_NullsLastSortParityAndCrossProjectIsolation(t *testing.T) {
	ctx, pool, projRepo, kwRepo := openKeywordsTestPG(t)
	projA := createTestProjectPG(t, ctx, pool, projRepo, "kw-sort-proj-a-pg")
	projB := createTestProjectPG(t, ctx, pool, projRepo, "kw-sort-proj-b-pg")

	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

	idsA, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    projA.ID,
		Keywords:     []string{"alpha", "beta", "gamma"},
		LocationCode: 2840,
		LanguageCode: "en",
		TagNames:     []string{"core"},
		TagMode:      "append",
		Metrics: []keywords.KeywordMetricUpsert{
			{
				Keyword:           "alpha",
				LocationCode:      2840,
				LanguageCode:      "en",
				SearchVolume:      intPtrPG(100),
				CPC:               float64PtrPG(1.50),
				Competition:       float64PtrPG(0.20),
				KeywordDifficulty: intPtrPG(20),
				Intent:            strPtrPG("informational"),
				FetchedAt:         t1,
			},
			{
				Keyword:           "beta",
				LocationCode:      2840,
				LanguageCode:      "en",
				SearchVolume:      intPtrPG(500),
				CPC:               float64PtrPG(4.25),
				Competition:       float64PtrPG(0.80),
				KeywordDifficulty: intPtrPG(65),
				Intent:            strPtrPG("commercial"),
				FetchedAt:         t2,
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveKeywords projA failed: %v", err)
	}
	if len(idsA) != 3 {
		t.Fatalf("projA saved count = %d, want 3", len(idsA))
	}

	idsB, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    projB.ID,
		Keywords:     []string{"secret competitor keyword"},
		LocationCode: 2840,
		LanguageCode: "en",
		TagNames:     []string{"private-b"},
		TagMode:      "append",
		Metrics: []keywords.KeywordMetricUpsert{{
			Keyword:      "secret competitor keyword",
			LocationCode: 2840,
			LanguageCode: "en",
			SearchVolume: intPtrPG(9999),
			FetchedAt:    t2,
		}},
	})
	if err != nil {
		t.Fatalf("SaveKeywords projB failed: %v", err)
	}

	tagsB, err := kwRepo.ListTags(ctx, projB.ID)
	if err != nil || len(tagsB) != 1 {
		t.Fatalf("ListTags projB = (%+v, %v), want 1 tag", tagsB, err)
	}
	tagBID := tagsB[0].ID

	// Verify NULLS LAST on all 5 nullable metric sort columns in BOTH asc and desc.
	sortCols := []string{"search_volume", "cpc", "competition", "keyword_difficulty", "fetched_at"}
	for _, col := range sortCols {
		for _, tc := range []struct {
			order string
			want  []string
		}{
			{"asc", []string{"alpha", "beta", "gamma"}},
			{"desc", []string{"beta", "alpha", "gamma"}},
		} {
			page, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
				ProjectID: projA.ID,
				Sort:      col,
				Order:     tc.order,
			})
			if err != nil {
				t.Fatalf("ListSavedKeywords sort=%s order=%s failed: %v", col, tc.order, err)
			}
			got := make([]string, len(page.Rows))
			for i, r := range page.Rows {
				got[i] = r.Keyword
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sort=%s order=%s keywords = %v, want %v (gamma NULL must be last)", col, tc.order, got, tc.want)
			}
		}
	}

	// Deterministic sk.id ASC tie-break verification (both non-null tie and NULL tie).
	tieIDs, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    projA.ID,
		Keywords:     []string{"delta-tie-vol", "epsilon-tie-null"},
		LocationCode: 2840,
		LanguageCode: "en",
		Metrics: []keywords.KeywordMetricUpsert{{
			Keyword:      "delta-tie-vol",
			LocationCode: 2840,
			LanguageCode: "en",
			SearchVolume: intPtrPG(100),
			FetchedAt:    t1,
		}},
	})
	if err != nil {
		t.Fatalf("SaveKeywords tie rows failed: %v", err)
	}
	tiePage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID: projA.ID,
		Sort:      "search_volume",
		Order:     "asc",
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords tie check failed: %v", err)
	}
	if len(tiePage.Rows) != 5 {
		t.Fatalf("tiePage rows = %d, want 5", len(tiePage.Rows))
	}
	// First two rows both have search_volume=100 -> must be ordered by id ASC.
	if tiePage.Rows[0].ID.String() >= tiePage.Rows[1].ID.String() {
		t.Fatalf("vol=100 tie not ordered by sk.id ASC: %s >= %s", tiePage.Rows[0].ID, tiePage.Rows[1].ID)
	}
	// Last two rows both have NULL search_volume -> must be last and ordered by id ASC.
	if tiePage.Rows[3].SearchVolume != nil || tiePage.Rows[4].SearchVolume != nil {
		t.Fatalf("expected last 2 rows to have NULL search_volume, got %v and %v", tiePage.Rows[3].SearchVolume, tiePage.Rows[4].SearchVolume)
	}
	if tiePage.Rows[3].ID.String() >= tiePage.Rows[4].ID.String() {
		t.Fatalf("NULL tie not ordered by sk.id ASC: %s >= %s", tiePage.Rows[3].ID, tiePage.Rows[4].ID)
	}
	// Remove extra tie rows to keep assertions clean below.
	if n, err := kwRepo.RemoveSavedKeywords(ctx, projA.ID, tieIDs); err != nil || n != 2 {
		t.Fatalf("RemoveSavedKeywords tie rows = (%d, %v), want (2, nil)", n, err)
	}

	// Cross-project isolation assertions.
	pageA, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID})
	if err != nil {
		t.Fatalf("ListSavedKeywords projA: %v", err)
	}
	if pageA.TotalCount != 3 {
		t.Fatalf("projA TotalCount = %d, want 3", pageA.TotalCount)
	}
	for _, tg := range pageA.Tags {
		if tg.ID == tagBID || tg.NormalizedName == "private-b" {
			t.Fatalf("projA leaked projB tag: %+v", tg)
		}
	}

	refreshCross, err := kwRepo.ListSavedKeywordsForRefresh(ctx, projA.ID, idsB)
	if err != nil {
		t.Fatalf("ListSavedKeywordsForRefresh cross-project err: %v", err)
	}
	if len(refreshCross) != 0 {
		t.Fatalf("ListSavedKeywordsForRefresh cross-project returned %d rows, want 0", len(refreshCross))
	}

	deletedCross, err := kwRepo.RemoveSavedKeywords(ctx, projA.ID, idsB)
	if err != nil {
		t.Fatalf("RemoveSavedKeywords cross-project err: %v", err)
	}
	if deletedCross != 0 {
		t.Fatalf("RemoveSavedKeywords cross-project deleted = %d, want 0", deletedCross)
	}

	manageCross, err := kwRepo.ManageSavedKeywordTags(ctx, keywords.ManageTagsInput{
		ProjectID:       projA.ID,
		SavedKeywordIDs: idsB,
		AddTagNames:     []string{"injected"},
		RemoveTagIDs:    []uuid.UUID{tagBID},
	})
	if err != nil {
		t.Fatalf("ManageSavedKeywordTags cross-project err: %v", err)
	}
	if manageCross.TaggedCount != 0 || manageCross.RemovedAssignments != 0 || len(manageCross.AddedTags) != 0 {
		t.Fatalf("ManageSavedKeywordTags cross-project mutated state: %+v", manageCross)
	}

	// Project A attempting to remove Project B's tag from Project A's keyword removes 0 assignments.
	manageCrossTag, err := kwRepo.ManageSavedKeywordTags(ctx, keywords.ManageTagsInput{
		ProjectID:       projA.ID,
		SavedKeywordIDs: idsA,
		RemoveTagIDs:    []uuid.UUID{tagBID},
	})
	if err != nil {
		t.Fatalf("ManageSavedKeywordTags cross-project tag err: %v", err)
	}
	if manageCrossTag.RemovedAssignments != 0 || len(manageCrossTag.RemovedTagIDs) != 0 {
		t.Fatalf("cross-project tag removal affected rows: %+v", manageCrossTag)
	}

	if _, err := kwRepo.UpdateTag(ctx, projA.ID, tagBID, keywords.UpdateTagInput{Name: strPtrPG("hijacked")}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpdateTag cross-project err = %v, want domain.ErrNotFound", err)
	}
	if err := kwRepo.DeleteTag(ctx, projA.ID, tagBID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteTag cross-project err = %v, want domain.ErrNotFound", err)
	}

	// Verify Project B data is completely untouched.
	pageB, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: projB.ID})
	if err != nil || pageB.TotalCount != 1 || len(pageB.Rows[0].Tags) != 1 || pageB.Rows[0].Tags[0].ID != tagBID {
		t.Fatalf("projB data altered after cross-project attempts: page=%+v err=%v", pageB, err)
	}

	// UpdateTag validation & conflict + DeleteTag protection (domain.ErrTagInUse).
	tagsA, err := kwRepo.ListTags(ctx, projA.ID)
	if err != nil || len(tagsA) != 1 {
		t.Fatalf("ListTags projA = (%+v, %v), want 1 tag", tagsA, err)
	}
	coreTagID := tagsA[0].ID
	if tagsA[0].KeywordCount != 3 {
		t.Fatalf("core tag KeywordCount = %d, want 3", tagsA[0].KeywordCount)
	}

	updatedTag, err := kwRepo.UpdateTag(ctx, projA.ID, coreTagID, keywords.UpdateTagInput{
		Name:     strPtrPG("  Core   Priority  "),
		ColorSet: true,
		Color:    strPtrPG("sky"),
	})
	if err != nil {
		t.Fatalf("UpdateTag failed: %v", err)
	}
	if updatedTag.Name != "Core Priority" || updatedTag.NormalizedName != "core priority" || updatedTag.Color == nil || *updatedTag.Color != "sky" {
		t.Fatalf("UpdateTag got %+v", updatedTag)
	}

	// Re-ensuring an existing tag with different casing preserves its ID, name, and color untouched.
	reEnsureRes, err := kwRepo.ManageSavedKeywordTags(ctx, keywords.ManageTagsInput{
		ProjectID:       projA.ID,
		SavedKeywordIDs: idsA[:1],
		AddTagNames:     []string{"CORE PRIORITY"},
	})
	if err != nil || len(reEnsureRes.AddedTags) != 1 {
		t.Fatalf("re-ensure colored tag failed: res=%+v err=%v", reEnsureRes, err)
	}
	if got := reEnsureRes.AddedTags[0]; got.ID != coreTagID || got.Name != "Core Priority" || got.Color == nil || *got.Color != "sky" {
		t.Fatalf("re-ensured tag mutated existing row: got %+v, want id=%s name=%q color=%q", got, coreTagID, "Core Priority", "sky")
	}

	// Clear color back to nil.
	clearedTag, err := kwRepo.UpdateTag(ctx, projA.ID, coreTagID, keywords.UpdateTagInput{ColorSet: true, Color: nil})
	if err != nil || clearedTag.Color != nil {
		t.Fatalf("UpdateTag clear color = (%+v, %v), want Color == nil", clearedTag, err)
	}

	// Invalid color rejected with ErrValidation.
	if _, err := kwRepo.UpdateTag(ctx, projA.ID, coreTagID, keywords.UpdateTagInput{ColorSet: true, Color: strPtrPG("neon")}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("UpdateTag invalid color err = %v, want domain.ErrValidation", err)
	}

	// Duplicate tag rename rejected with ErrConflict.
	addDupRes, err := kwRepo.ManageSavedKeywordTags(ctx, keywords.ManageTagsInput{
		ProjectID:       projA.ID,
		SavedKeywordIDs: idsA[:1],
		AddTagNames:     []string{"Secondary"},
	})
	if err != nil || len(addDupRes.AddedTags) != 1 {
		t.Fatalf("add Secondary tag failed: res=%+v err=%v", addDupRes, err)
	}
	secondaryTagID := addDupRes.AddedTags[0].ID
	if _, err := kwRepo.UpdateTag(ctx, projA.ID, secondaryTagID, keywords.UpdateTagInput{Name: strPtrPG("core priority")}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("UpdateTag duplicate rename err = %v, want domain.ErrConflict", err)
	}
	// Clean up secondary tag so DeleteTag assertions below stay focused on coreTagID.
	if _, err := kwRepo.ManageSavedKeywordTags(ctx, keywords.ManageTagsInput{
		ProjectID:       projA.ID,
		SavedKeywordIDs: idsA[:1],
		RemoveTagIDs:    []uuid.UUID{secondaryTagID},
	}); err != nil {
		t.Fatalf("detach secondary tag failed: %v", err)
	}
	if err := kwRepo.DeleteTag(ctx, projA.ID, secondaryTagID); err != nil {
		t.Fatalf("delete secondary tag failed: %v", err)
	}

	// Invalid sort field and order rejected with ErrValidation.
	if _, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID, Sort: "nonexistent"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ListSavedKeywords invalid sort err = %v, want domain.ErrValidation", err)
	}
	if _, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: projA.ID, Order: "sideways"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ListSavedKeywords invalid order err = %v, want domain.ErrValidation", err)
	}

	// Pagination returns exact page slice and total_count.
	paged, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID: projA.ID,
		Sort:      "keyword",
		Order:     "asc",
		Page:      2,
		PageSize:  2,
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords page 2 failed: %v", err)
	}
	if paged.TotalCount != 3 || paged.Page != 2 || paged.PageSize != 2 || len(paged.Rows) != 1 || paged.Rows[0].Keyword != "gamma" {
		t.Fatalf("page 2 result = %+v, want TotalCount=3 Page=2 PageSize=2 Rows=[gamma]", paged)
	}

	// DeleteTag MUST fail with domain.ErrTagInUse while assignments exist.
	if err := kwRepo.DeleteTag(ctx, projA.ID, coreTagID); !errors.Is(err, domain.ErrTagInUse) {
		t.Fatalf("DeleteTag while assigned err = %v, want domain.ErrTagInUse", err)
	}

	// Detach from all keywords in Project A, then DeleteTag succeeds.
	detachRes, err := kwRepo.ManageSavedKeywordTags(ctx, keywords.ManageTagsInput{
		ProjectID:       projA.ID,
		SavedKeywordIDs: idsA,
		RemoveTagIDs:    []uuid.UUID{coreTagID},
	})
	if err != nil {
		t.Fatalf("ManageSavedKeywordTags detach failed: %v", err)
	}
	if detachRes.RemovedAssignments != 3 || len(detachRes.RemovedTagIDs) != 1 || detachRes.RemovedTagIDs[0] != coreTagID {
		t.Fatalf("detachRes = %+v, want RemovedAssignments=3, RemovedTagIDs=[%s]", detachRes, coreTagID)
	}
	if err := kwRepo.DeleteTag(ctx, projA.ID, coreTagID); err != nil {
		t.Fatalf("DeleteTag after detach failed: %v", err)
	}
	tagsAfterDel, err := kwRepo.ListTags(ctx, projA.ID)
	if err != nil || len(tagsAfterDel) != 0 {
		t.Fatalf("ListTags after delete = (%+v, %v), want empty", tagsAfterDel, err)
	}
}

func TestKeywordsRepo_TagModesImportAtomicAndFilters(t *testing.T) {
	ctx, pool, projRepo, kwRepo := openKeywordsTestPG(t)
	proj := createTestProjectPG(t, ctx, pool, projRepo, "kw-filters-import-pg")

	// 1. tag_mode = "append" vs "replace" and validation.
	ids, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    proj.ID,
		Keywords:     []string{"b2b crm"},
		LocationCode: 2840,
		LanguageCode: "en",
		TagNames:     []string{"  Alpha   Tag  "},
		TagMode:      "append",
	})
	if err != nil || len(ids) != 1 {
		t.Fatalf("initial SaveKeywords = (%v, %v)", ids, err)
	}

	// Append second tag.
	ids2, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    proj.ID,
		Keywords:     []string{"B2B CRM"},
		LocationCode: 2840,
		LanguageCode: "en",
		TagNames:     []string{"Beta Tag", "alpha tag"},
		TagMode:      "append",
	})
	if err != nil || len(ids2) != 1 || ids2[0] != ids[0] {
		t.Fatalf("append SaveKeywords = (%v, %v), want same id %s", ids2, err, ids[0])
	}
	pAppend, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: proj.ID})
	if err != nil || len(pAppend.Rows) != 1 || len(pAppend.Rows[0].Tags) != 2 {
		t.Fatalf("after append tags = %+v, err=%v, want 2 tags", pAppend.Rows, err)
	}

	// Replace with empty tags must fail validation.
	if _, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    proj.ID,
		Keywords:     []string{"b2b crm"},
		LocationCode: 2840,
		LanguageCode: "en",
		TagMode:      "replace",
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("replace with empty tags err = %v, want domain.ErrValidation", err)
	}

	// Replace with third tag removes previous assignments on that keyword.
	if _, err := kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    proj.ID,
		Keywords:     []string{"b2b crm"},
		LocationCode: 2840,
		LanguageCode: "en",
		TagNames:     []string{"Gamma Tag"},
		TagMode:      "replace",
	}); err != nil {
		t.Fatalf("replace SaveKeywords failed: %v", err)
	}
	pReplace, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{ProjectID: proj.ID})
	if err != nil || len(pReplace.Rows[0].Tags) != 1 || pReplace.Rows[0].Tags[0].NormalizedName != "gamma tag" {
		t.Fatalf("after replace tags = %+v, err=%v, want [gamma tag]", pReplace.Rows[0].Tags, err)
	}

	// 2. Wildcard escaping (%, _, \) in search / include_terms / exclude_terms, numeric ranges, tag_ids & tag_names match-any.
	tNow := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	_, err = kwRepo.SaveKeywords(ctx, keywords.SaveKeywordsBatchInput{
		ProjectID:    proj.ID,
		Keywords:     []string{`100% b2b_saas\core`, `1000 b2bXsaasYcore`, `enterprise analytics pricing`},
		LocationCode: 2840,
		LanguageCode: "en",
		TagNames:     []string{"Escaped"},
		TagMode:      "append",
		Metrics: []keywords.KeywordMetricUpsert{
			{
				Keyword:           `100% b2b_saas\core`,
				LocationCode:      2840,
				LanguageCode:      "en",
				SearchVolume:      intPtrPG(300),
				CPC:               float64PtrPG(2.50),
				Competition:       float64PtrPG(0.40),
				KeywordDifficulty: intPtrPG(35),
				Intent:            strPtrPG("commercial"),
				FetchedAt:         tNow,
			},
			{
				Keyword:           `1000 b2bXsaasYcore`,
				LocationCode:      2840,
				LanguageCode:      "en",
				SearchVolume:      intPtrPG(800),
				CPC:               float64PtrPG(6.00),
				Competition:       float64PtrPG(0.75),
				KeywordDifficulty: intPtrPG(70),
				Intent:            strPtrPG("transactional"),
				FetchedAt:         tNow,
			},
			{
				Keyword:           `enterprise analytics pricing`,
				LocationCode:      2840,
				LanguageCode:      "en",
				SearchVolume:      intPtrPG(450),
				CPC:               float64PtrPG(5.00),
				Competition:       float64PtrPG(0.60),
				KeywordDifficulty: intPtrPG(50),
				Intent:            strPtrPG("commercial"),
				FetchedAt:         tNow,
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveKeywords filter fixtures failed: %v", err)
	}

	// Include literal %, _, \ must match ONLY `100% b2b_saas\core`, NOT `1000 b2bXsaasYcore`.
	escPage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID:    proj.ID,
		IncludeTerms: []string{"100%", `B2B_SAAS\`},
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords escaped include_terms failed: %v", err)
	}
	if escPage.TotalCount != 1 || len(escPage.Rows) != 1 || escPage.Rows[0].Keyword != `100% b2b_saas\core` {
		t.Fatalf("escaped include_terms got %+v, want only 100%% b2b_saas\\core", escPage.Rows)
	}

	// Exclude literal % must drop `100% b2b_saas\core` while keeping `1000 b2bXsaasYcore`.
	exclPage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID:    proj.ID,
		Search:       "100",
		ExcludeTerms: []string{"100%"},
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords escaped exclude_terms failed: %v", err)
	}
	if exclPage.TotalCount != 1 || exclPage.Rows[0].Keyword != "1000 b2bxsaasycore" {
		t.Fatalf("escaped exclude_terms got %+v, want only 1000 b2bxsaasycore", exclPage.Rows)
	}

	// Numeric range filter (min/max vol, cpc, difficulty).
	rangePage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID:     proj.ID,
		MinVolume:     intPtrPG(350),
		MaxVolume:     intPtrPG(700),
		MinCPC:        float64PtrPG(4.0),
		MaxCPC:        float64PtrPG(5.5),
		MinDifficulty: intPtrPG(40),
		MaxDifficulty: intPtrPG(60),
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords numeric range failed: %v", err)
	}
	if rangePage.TotalCount != 1 || rangePage.Rows[0].Keyword != "enterprise analytics pricing" {
		t.Fatalf("numeric range filter got %+v, want enterprise analytics pricing", rangePage.Rows)
	}

	// tag_ids / tag_names match-any.
	allTags, err := kwRepo.ListTags(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ListTags failed: %v", err)
	}
	tagByNorm := make(map[string]uuid.UUID)
	for _, tg := range allTags {
		tagByNorm[tg.NormalizedName] = tg.ID
	}
	byIDPage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID: proj.ID,
		TagIDs:    []uuid.UUID{tagByNorm["gamma tag"], tagByNorm["escaped"]},
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords TagIDs match-any failed: %v", err)
	}
	if byIDPage.TotalCount != 4 {
		t.Fatalf("TagIDs match-any TotalCount = %d, want 4", byIDPage.TotalCount)
	}
	byNamePage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID: proj.ID,
		TagNames:  []string{"  GAMMA   tag "},
	})
	if err != nil {
		t.Fatalf("ListSavedKeywords TagNames failed: %v", err)
	}
	if byNamePage.TotalCount != 1 || byNamePage.Rows[0].Keyword != "b2b crm" {
		t.Fatalf("TagNames got %+v, want only b2b crm", byNamePage.Rows)
	}

	// 3. UpsertKeywordMetrics in >100-row chunks (235 rows + duplicate within batch).
	bulkMetrics := make([]keywords.KeywordMetricUpsert, 0, 236)
	for i := 0; i < 235; i++ {
		bulkMetrics = append(bulkMetrics, keywords.KeywordMetricUpsert{
			Keyword:           fmt.Sprintf("chunk-kw-%03d", i),
			LocationCode:      2840,
			LanguageCode:      "en",
			SearchVolume:      intPtrPG(100 + i),
			CPC:               float64PtrPG(1.25),
			Competition:       float64PtrPG(0.5),
			KeywordDifficulty: intPtrPG(30),
			Intent:            strPtrPG("informational"),
			MonthlySearches:   []keywords.MonthlySearchPoint{{Year: 2026, Month: 10, SearchVolume: 100 + i}},
			FetchedAt:         tNow,
		})
	}
	// Duplicate key in same batch (last write wins, must not trigger PG SQLSTATE 21000).
	bulkMetrics = append(bulkMetrics, keywords.KeywordMetricUpsert{
		Keyword:      "chunk-kw-000",
		LocationCode: 2840,
		LanguageCode: "en",
		SearchVolume: intPtrPG(999),
		FetchedAt:    tNow.Add(time.Hour),
	})
	upserted, err := kwRepo.UpsertKeywordMetrics(ctx, proj.ID, bulkMetrics)
	if err != nil {
		t.Fatalf("UpsertKeywordMetrics >100-row chunks failed: %v", err)
	}
	if upserted != 235 {
		t.Fatalf("UpsertKeywordMetrics count = %d, want 235", upserted)
	}
	var chunk0Vol int
	if err := pool.QueryRow(ctx, `
		SELECT search_volume FROM public.keyword_metrics
		WHERE project_id = $1 AND keyword = 'chunk-kw-000' AND location_code = 2840 AND language_code = 'en'
	`, proj.ID).Scan(&chunk0Vol); err != nil {
		t.Fatalf("query chunk-kw-000 metric: %v", err)
	}
	if chunk0Vol != 999 {
		t.Fatalf("chunk-kw-000 search_volume = %d, want 999 (last write wins)", chunk0Vol)
	}

	// ListSavedKeywordsForRefresh with empty IDs returns all saved keywords for project.
	refreshAll, err := kwRepo.ListSavedKeywordsForRefresh(ctx, proj.ID, nil)
	if err != nil || len(refreshAll) != 4 {
		t.Fatalf("ListSavedKeywordsForRefresh(all) = (%d, %v), want 4", len(refreshAll), err)
	}

	// 4. ImportKeywordsAtomic: rollback on invalid input leaves zero rows/tags/metrics.
	_, err = kwRepo.ImportKeywordsAtomic(ctx, proj.ID, []keywords.ImportKeywordRecord{
		{
			Keyword:      "atomic-good-row",
			LocationCode: 2840,
			LanguageCode: "en",
			TagNames:     []string{"atomic-rollback-tag"},
			Metric: &keywords.KeywordMetricUpsert{
				Keyword:      "atomic-good-row",
				LocationCode: 2840,
				LanguageCode: "en",
				SearchVolume: intPtrPG(750),
				FetchedAt:    tNow,
			},
		},
		{
			Keyword:      "atomic-bad-metric",
			LocationCode: 2840,
			LanguageCode: "en",
			Metric: &keywords.KeywordMetricUpsert{
				Keyword:      "atomic-bad-metric",
				LocationCode: 2840,
				LanguageCode: "en",
				Competition:  float64PtrPG(1.5), // violates CHECK (0..1)
				FetchedAt:    tNow,
			},
		},
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ImportKeywordsAtomic invalid metric err = %v, want domain.ErrValidation", err)
	}

	var goodCount, rollbackTagCount, rollbackMetricCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.saved_keywords WHERE project_id = $1 AND keyword = 'atomic-good-row'`, proj.ID).Scan(&goodCount); err != nil {
		t.Fatalf("count rollback saved_keywords: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.saved_keyword_tags WHERE project_id = $1 AND normalized_name = 'atomic-rollback-tag'`, proj.ID).Scan(&rollbackTagCount); err != nil {
		t.Fatalf("count rollback saved_keyword_tags: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.keyword_metrics WHERE project_id = $1 AND keyword = 'atomic-good-row'`, proj.ID).Scan(&rollbackMetricCount); err != nil {
		t.Fatalf("count rollback keyword_metrics: %v", err)
	}
	if goodCount != 0 || rollbackTagCount != 0 || rollbackMetricCount != 0 {
		t.Fatalf("ImportKeywordsAtomic did not roll back cleanly: keywords=%d tags=%d metrics=%d", goodCount, rollbackTagCount, rollbackMetricCount)
	}

	// ImportKeywordsAtomic happy path (deduplicates keywords and unions tags).
	impIDs, err := kwRepo.ImportKeywordsAtomic(ctx, proj.ID, []keywords.ImportKeywordRecord{
		{
			Keyword:      "Atomic Imported Kw",
			LocationCode: 2840,
			LanguageCode: "en",
			TagNames:     []string{"Import-A"},
			Metric: &keywords.KeywordMetricUpsert{
				Keyword:           "atomic imported kw",
				LocationCode:      2840,
				LanguageCode:      "en",
				SearchVolume:      intPtrPG(620),
				KeywordDifficulty: intPtrPG(28),
				Intent:            strPtrPG("commercial"),
				FetchedAt:         tNow,
			},
		},
		{
			Keyword:      "atomic imported kw",
			LocationCode: 2840,
			LanguageCode: "en",
			TagNames:     []string{"Import-B"},
		},
	})
	if err != nil {
		t.Fatalf("ImportKeywordsAtomic valid batch failed: %v", err)
	}
	if len(impIDs) != 1 {
		t.Fatalf("ImportKeywordsAtomic len(ids) = %d, want 1", len(impIDs))
	}
	impPage, err := kwRepo.ListSavedKeywords(ctx, keywords.SavedKeywordListFilter{
		ProjectID: proj.ID,
		Search:    "atomic imported kw",
	})
	if err != nil || impPage.TotalCount != 1 || len(impPage.Rows[0].Tags) != 2 {
		t.Fatalf("imported row = %+v err=%v, want 1 row with 2 unioned tags", impPage.Rows, err)
	}
}

func TestKeywordsRepo_GetCachedKeywordMetrics_NationalScope(t *testing.T) {
	ctx, pool, projRepo, kwRepo := openKeywordsTestPG(t)
	projA := createTestProjectPG(t, ctx, pool, projRepo, "kw-cached-proj-a-pg")
	projB := createTestProjectPG(t, ctx, pool, projRepo, "kw-cached-proj-b-pg")

	fetched := time.Date(2026, 11, 28, 9, 30, 0, 0, time.UTC)
	if _, err := kwRepo.UpsertKeywordMetrics(ctx, projA.ID, []keywords.KeywordMetricUpsert{
		{Keyword: "seo tool", LocationCode: 2840, LanguageCode: "en", SearchVolume: intPtrPG(1300), KeywordDifficulty: intPtrPG(41), CPC: float64PtrPG(7.5), FetchedAt: fetched},
		{Keyword: "crm", LocationCode: 2840, LanguageCode: "en", SearchVolume: intPtrPG(90500), FetchedAt: fetched},
		{Keyword: "seo tool", LocationCode: 2826, LanguageCode: "en", SearchVolume: intPtrPG(480), FetchedAt: fetched},
		{Keyword: "seo\x00tool", LocationCode: 2840, LanguageCode: "en", SearchVolume: intPtrPG(210), FetchedAt: fetched},
	}); err != nil {
		t.Fatalf("seed projA metrics: %v", err)
	}
	if _, err := kwRepo.UpsertKeywordMetrics(ctx, projB.ID, []keywords.KeywordMetricUpsert{
		{Keyword: "crm", LocationCode: 2840, LanguageCode: "en", SearchVolume: intPtrPG(1), FetchedAt: fetched},
	}); err != nil {
		t.Fatalf("seed projB metrics: %v", err)
	}

	got, err := kwRepo.GetCachedKeywordMetrics(ctx, projA.ID, 2840, "en", []string{" SEO Tool ", "missing"})
	if err != nil {
		t.Fatalf("GetCachedKeywordMetrics national: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("national lookup len = %d (%+v), want 1", len(got), got)
	}
	m, ok := got["seo tool"]
	if !ok {
		t.Fatalf("national lookup keys = %+v, want key %q", got, "seo tool")
	}
	if m.SearchVolume == nil || *m.SearchVolume != 1300 || m.KeywordDifficulty == nil || *m.KeywordDifficulty != 41 || m.CPC == nil || *m.CPC != 7.5 {
		t.Fatalf("seo tool metric = %+v, want volume 1300, KD 41, CPC 7.5", m)
	}
	if !m.FetchedAt.Equal(fetched) || m.FetchedAt.Location() != time.UTC {
		t.Fatalf("seo tool FetchedAt = %v, want %v UTC", m.FetchedAt, fetched)
	}

	crm, err := kwRepo.GetCachedKeywordMetrics(ctx, projA.ID, 2840, "en", []string{"CRM", "crm", "  crm\t"})
	if err != nil || len(crm) != 1 {
		t.Fatalf("deduped crm lookup = %+v err=%v, want 1 entry", crm, err)
	}
	if c := crm["crm"]; c.SearchVolume == nil || *c.SearchVolume != 90500 || c.KeywordDifficulty != nil || c.CPC != nil {
		t.Fatalf("crm metric = %+v, want volume 90500 and nil KD/CPC", c)
	}

	// NUL-bearing input normalizes like the writer (SanitizeNUL before trim and lowercase).
	nul, err := kwRepo.GetCachedKeywordMetrics(ctx, projA.ID, 2840, "en", []string{"\x00CRM", "seo\x00tool"})
	if err != nil || len(nul) != 2 {
		t.Fatalf("NUL-bearing lookup = %+v err=%v, want 2 entries", nul, err)
	}
	if c := nul["crm"]; c.SearchVolume == nil || *c.SearchVolume != 90500 {
		t.Fatalf("NUL crm metric = %+v, want volume 90500", c)
	}
	if s := nul["seotool"]; s.SearchVolume == nil || *s.SearchVolume != 210 {
		t.Fatalf("NUL seotool metric = %+v, want volume 210", s)
	}

	// 1200 distinct keys span three 500-key chunks; the hit sits in the last chunk.
	many := make([]string, 0, 1201)
	for i := range 1200 {
		many = append(many, fmt.Sprintf("filler keyword %04d", i))
	}
	many = append(many, "SEO TOOL")
	chunked, err := kwRepo.GetCachedKeywordMetrics(ctx, projA.ID, 2840, "en", many)
	if err != nil || len(chunked) != 1 || chunked["seo tool"].SearchVolume == nil || *chunked["seo tool"].SearchVolume != 1300 {
		t.Fatalf("chunked lookup = %+v err=%v, want only seo tool with volume 1300", chunked, err)
	}

	emptyCases := []struct {
		name      string
		projectID uuid.UUID
		location  int
		language  string
		keywords  []string
	}{
		{name: "other location", projectID: projA.ID, location: 2276, language: "en", keywords: []string{"seo tool", "crm"}},
		{name: "other language", projectID: projA.ID, location: 2840, language: "de", keywords: []string{"seo tool"}},
		{name: "other project", projectID: projB.ID, location: 2840, language: "en", keywords: []string{"seo tool"}},
		{name: "unknown project", projectID: uuid.New(), location: 2840, language: "en", keywords: []string{"seo tool"}},
		{name: "empty slice", projectID: projA.ID, location: 2840, language: "en", keywords: []string{}},
		{name: "nil slice", projectID: projA.ID, location: 2840, language: "en", keywords: nil},
		{name: "blank and unmatchable keys", projectID: projA.ID, location: 2840, language: "en", keywords: []string{"", "   ", "\x00", " \x00 "}},
	}
	for _, tc := range emptyCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := kwRepo.GetCachedKeywordMetrics(ctx, tc.projectID, tc.location, tc.language, tc.keywords)
			if err != nil {
				t.Fatalf("GetCachedKeywordMetrics: %v", err)
			}
			if res == nil || len(res) != 0 {
				t.Fatalf("result = %#v, want non-nil empty map", res)
			}
		})
	}

	if _, err := kwRepo.GetCachedKeywordMetrics(ctx, uuid.Nil, 2840, "en", []string{"seo tool"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("nil project err = %v, want ErrValidation", err)
	}
}
