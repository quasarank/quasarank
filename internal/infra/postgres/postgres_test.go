package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func TestSanitizeNUL_StripsZeroBytesAndPreservesUTF8(t *testing.T) {
	gotStr := postgres.SanitizeNUL("hello\x00world\x00日本語")
	wantStr := "helloworld日本語"
	if gotStr != wantStr {
		t.Fatalf("SanitizeNUL() = %q, want %q", gotStr, wantStr)
	}

	if gotClean := postgres.SanitizeNUL("plain-ascii-日本語"); gotClean != "plain-ascii-日本語" {
		t.Fatalf("SanitizeNUL(clean) = %q, want unchanged", gotClean)
	}

	gotBytes := postgres.SanitizeNULBytes([]byte("a\x00b"))
	wantBytes := []byte("ab")
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("SanitizeNULBytes() = %q, want %q", gotBytes, wantBytes)
	}

	if gotNil := postgres.SanitizeNULBytes(nil); len(gotNil) != 0 {
		t.Fatalf("SanitizeNULBytes(nil) = %v, want empty", gotNil)
	}
}

func TestSanitizeNULJSON_StripsNULEscapesAndPreservesEscapedLiterals(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []byte
	}{
		{
			name: "nil_input",
			in:   nil,
			want: nil,
		},
		{
			name: "clean_json",
			in:   []byte(`{"msg":"hello world","jp":"日本語"}`),
			want: []byte(`{"msg":"hello world","jp":"日本語"}`),
		},
		{
			name: "raw_nul_byte",
			in:   []byte("{\"msg\":\"a\x00b\"}"),
			want: []byte(`{"msg":"ab"}`),
		},
		{
			name: "lowercase_u0000",
			in:   []byte(`{"msg":"a\u0000b\u0000c"}`),
			want: []byte(`{"msg":"abc"}`),
		},
		{
			name: "uppercase_U0000",
			in:   []byte(`{"msg":"a\U0000b"}`),
			want: []byte(`{"msg":"ab"}`),
		},
		{
			name: "escaped_literal_double_backslash_preserved",
			in:   []byte(`{"lit":"\\u0000","upper":"\\U0000"}`),
			want: []byte(`{"lit":"\\u0000","upper":"\\U0000"}`),
		},
		{
			name: "triple_backslash_strips_nul_preserves_literal_backslash",
			in:   []byte(`{"mixed":"\\\u0000"}`),
			want: []byte(`{"mixed":"\\"}`),
		},
		{
			name: "quad_backslash_preserved",
			in:   []byte(`{"quad":"\\\\u0000"}`),
			want: []byte(`{"quad":"\\\\u0000"}`),
		},
		{
			name: "mixed_literal_and_real_nul_and_other_unicode",
			in:   []byte(`{"lit":"\\u0000","bad":"x\u0000y","keep":"\u0041"}`),
			want: []byte(`{"lit":"\\u0000","bad":"xy","keep":"\u0041"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := postgres.SanitizeNULJSON(tc.in)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("SanitizeNULJSON(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestAcquireTestDBLock_SerializesAndReleases(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)

	t.Run("holds_exclusive_lock_until_cleanup", func(t *testing.T) {
		postgres.AcquireTestDBLock(t, dsn)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		probeConn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect probe conn: %v", err)
		}
		defer probeConn.Close(ctx)

		var acquired bool
		if err := probeConn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, postgres.AdvisoryLockTestDB).Scan(&acquired); err != nil {
			t.Fatalf("pg_try_advisory_lock: %v", err)
		}
		if acquired {
			_, _ = probeConn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, postgres.AdvisoryLockTestDB)
			t.Fatal("expected AdvisoryLockTestDB to be held while subtest is active")
		}
	})

	// After subtest t.Cleanup releases the lock, re-acquiring succeeds without deadlocking.
	postgres.AcquireTestDBLock(t, dsn)
}

func TestOpenPool_RejectsMaxConnsOverTen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unreachable port proves validation fails before any network dial or pool creation.
	dsn := "postgres://quasarank:unused@127.0.0.1:1/quasarank_test?sslmode=disable"

	for _, maxConns := range []int32{11, 0, -1} {
		pool, err := postgres.OpenPool(ctx, dsn, maxConns)
		if err == nil {
			if pool != nil {
				pool.Close()
			}
			t.Fatalf("OpenPool(..., maxConns=%d) returned nil error, want rejection", maxConns)
		}
		if pool != nil {
			pool.Close()
			t.Fatalf("OpenPool(..., maxConns=%d) returned non-nil pool on error", maxConns)
		}
	}
}

func TestMigrateUpAndPool_IdempotentSmoke(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("first MigrateUp failed: %v", err)
	}
	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("second MigrateUp (idempotency check) failed: %v", err)
	}

	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool(maxConns=4) failed: %v", err)
	}
	defer pool.Close()

	if got := pool.Config().MaxConns; got != 4 {
		t.Fatalf("pool.Config().MaxConns = %d, want 4", got)
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query public.lab_schema_meta: %v", err)
	}
	if schemaVersion < 2 {
		t.Fatalf("public.lab_schema_meta.schema_version = %d, want >= 2", schemaVersion)
	}

	var appliedCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 1 AND is_applied = true`).Scan(&appliedCount); err != nil {
		t.Fatalf("query public.goose_db_version: %v", err)
	}
	if appliedCount != 1 {
		t.Fatalf("public.goose_db_version applied count for version 1 = %d, want 1", appliedCount)
	}
}

func TestMigration00002_GateG1_UpDownUpAndConstraints(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Step 1: Up -> Down(1) -> Up cycle
	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("initial MigrateUp failed: %v", err)
	}
	if err := postgres.MigrateDownTo(ctx, dsn, 1); err != nil {
		t.Fatalf("MigrateDownTo(1) failed: %v", err)
	}
	// Guarantee the test DB never stays rolled back at v1 if a mid-test assertion fails.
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

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after down: %v", err)
	}
	if schemaVersion != 1 {
		t.Fatalf("schema_version after MigrateDownTo(1) = %d, want 1", schemaVersion)
	}

	var projectsExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'projects'
		)`).Scan(&projectsExists); err != nil {
		t.Fatalf("check public.projects existence after down: %v", err)
	}
	if projectsExists {
		t.Fatal("expected public.projects to be dropped after MigrateDownTo(1)")
	}

	// Clean up any pre-retirement public.app_settings table left in the test DB before re-applying 00002.
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS public.app_settings`); err != nil {
		t.Fatalf("drop legacy public.app_settings before re-apply: %v", err)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after re-apply: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after re-apply MigrateUp = %d, want 2", schemaVersion)
	}

	// Step 2: Verify all 9 tables exist in public schema, public.app_settings is absent, and indexnow_key is absent
	expectedTables := []string{
		"projects",
		"data_refresh_claims",
		"schedules",
		"jobs",
		"job_steps",
		"project_context_sections",
		"project_competitors",
		"project_key_pages",
		"project_research_log",
	}
	for _, tbl := range expectedTables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check table %s existence: %v", tbl, err)
		}
		if !exists {
			t.Fatalf("expected table public.%s to exist after migration 00002", tbl)
		}
	}

	var appSettingsExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'app_settings'
		)`).Scan(&appSettingsExists); err != nil {
		t.Fatalf("check public.app_settings absence: %v", err)
	}
	if appSettingsExists {
		t.Fatal("expected retired table public.app_settings not to exist after migration 00002")
	}

	var indexNowCols int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'projects' AND column_name = 'indexnow_key'
	`).Scan(&indexNowCols); err != nil {
		t.Fatalf("check projects.indexnow_key absence: %v", err)
	}
	if indexNowCols != 0 {
		t.Fatalf("public.projects must not contain indexnow_key in 00002, found %d rows", indexNowCols)
	}

	// Step 3: Verify built-in maintenance schedule seed
	var seedCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.schedules
		WHERE name = 'system_daily_maintenance' AND project_id IS NULL
	`).Scan(&seedCount); err != nil {
		t.Fatalf("query system_daily_maintenance seed: %v", err)
	}
	if seedCount != 1 {
		t.Fatalf("system_daily_maintenance seed count = %d, want 1", seedCount)
	}

	// Helper asserting PostgreSQL CHECK constraint violation (SQLSTATE 23514)
	assertCheckViolation := func(name string, query string, args ...any) {
		t.Helper()
		_, execErr := pool.Exec(ctx, query, args...)
		if execErr == nil {
			t.Fatalf("CHECK case %q succeeded unexpectedly; expected PostgreSQL check violation", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(execErr, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("CHECK case %q returned error %v, want PG SQLSTATE 23514", name, execErr)
		}
	}

	// Seed parent project and queued job for child CHECK and CASCADE tests
	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain)
		VALUES ($1, 'Gate G1 Project', 'gateg1.example.com')
	`, projID); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if _, err := pool.Exec(cleanupCtx, `DELETE FROM public.projects WHERE id = $1`, projID); err != nil {
			t.Errorf("cleanup test project %s: %v", projID, err)
		}
	})

	schedID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at)
		VALUES ($1, $2, 'gate-g1-sched', 'maintenance_prune', 'interval', 3600, NOW() + INTERVAL '1 hour')
	`, schedID, projID); err != nil {
		t.Fatalf("insert test schedule: %v", err)
	}

	jobID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.jobs (id, project_id, schedule_id, job_type, status)
		VALUES ($1, $2, $3, 'maintenance_prune', 'queued')
	`, jobID, projID, schedID); err != nil {
		t.Fatalf("insert test job: %v", err)
	}

	// Step 4: CHECK constraint rejections
	assertCheckViolation(
		"jobs running with lease_owner NULL",
		`INSERT INTO public.jobs (job_type, status, lease_owner, lease_expires_at) VALUES ('t', 'running', NULL, NOW() + INTERVAL '1 minute')`,
	)
	assertCheckViolation(
		"jobs sleeping with next_poll_at NULL",
		`INSERT INTO public.jobs (job_type, status, next_poll_at) VALUES ('t', 'sleeping', NULL)`,
	)
	assertCheckViolation(
		"jobs completed with finished_at NULL",
		`INSERT INTO public.jobs (job_type, status, finished_at) VALUES ('t', 'completed', NULL)`,
	)
	assertCheckViolation(
		"job_steps paid_submission with max_retries = 1",
		`INSERT INTO public.job_steps (job_id, step_key, step_kind, max_retries) VALUES ($1, 'paid-bad', 'paid_submission', 1)`,
		jobID,
	)
	assertCheckViolation(
		"project_key_pages invalid role",
		`INSERT INTO public.project_key_pages (project_id, url, role, updated_by) VALUES ($1, 'https://gateg1.example.com/bad', 'invalid_role', 'user')`,
		projID,
	)
	assertCheckViolation(
		"project_context_sections content length 4001",
		`INSERT INTO public.project_context_sections (project_id, key, content, updated_by) VALUES ($1, 'business_overview', $2, 'user')`,
		projID, strings.Repeat("a", 4001),
	)

	// Step 5: Populate all remaining child tables and verify ON DELETE CASCADE
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.project_context_sections (project_id, key, content, updated_by)
		VALUES ($1, 'business_overview', 'Valid overview content', 'user')
	`, projID); err != nil {
		t.Fatalf("insert project_context_sections: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.project_competitors (project_id, domain, name, updated_by)
		VALUES ($1, 'rival.example.com', 'Rival Co', 'user')
	`, projID); err != nil {
		t.Fatalf("insert project_competitors: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.project_key_pages (project_id, url, role, updated_by)
		VALUES ($1, 'https://gateg1.example.com/pricing', 'money', 'user')
	`, projID); err != nil {
		t.Fatalf("insert project_key_pages: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.project_research_log (project_id, summary, created_by)
		VALUES ($1, 'Gate G1 research note', 'user')
	`, projID); err != nil {
		t.Fatalf("insert project_research_log: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at)
		VALUES ($1, $2, $3, NOW() + INTERVAL '3 minutes')
	`, "gate-g1-claim-"+projID.String(), projID, uuid.New()); err != nil {
		t.Fatalf("insert data_refresh_claims: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.job_steps (job_id, step_key, step_kind, max_retries)
		VALUES ($1, 'gate-g1-step', 'general', 3)
	`, jobID); err != nil {
		t.Fatalf("insert job_steps: %v", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projID); err != nil {
		t.Fatalf("delete test project for cascade verification: %v", err)
	}

	cascadeChecks := []struct {
		name  string
		query string
		arg   uuid.UUID
	}{
		{"project_context_sections", `SELECT COUNT(*) FROM public.project_context_sections WHERE project_id = $1`, projID},
		{"project_competitors", `SELECT COUNT(*) FROM public.project_competitors WHERE project_id = $1`, projID},
		{"project_key_pages", `SELECT COUNT(*) FROM public.project_key_pages WHERE project_id = $1`, projID},
		{"project_research_log", `SELECT COUNT(*) FROM public.project_research_log WHERE project_id = $1`, projID},
		{"data_refresh_claims", `SELECT COUNT(*) FROM public.data_refresh_claims WHERE project_id = $1`, projID},
		{"schedules", `SELECT COUNT(*) FROM public.schedules WHERE project_id = $1`, projID},
		{"jobs", `SELECT COUNT(*) FROM public.jobs WHERE project_id = $1`, projID},
		{"job_steps", `SELECT COUNT(*) FROM public.job_steps WHERE job_id = $1`, jobID},
	}
	for _, cc := range cascadeChecks {
		var remaining int
		if err := pool.QueryRow(ctx, cc.query, cc.arg).Scan(&remaining); err != nil {
			t.Fatalf("count remaining %s after project delete: %v", cc.name, err)
		}
		if remaining != 0 {
			t.Fatalf("expected 0 remaining rows in %s after project cascade delete, got %d", cc.name, remaining)
		}
	}
}

func TestMigration00003_UpDownUp_AndSchemaVersionFreeze(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Step 1: Up -> DownTo(2) -> Up cycle
	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("initial MigrateUp failed: %v", err)
	}
	if err := postgres.MigrateDownTo(ctx, dsn, 2); err != nil {
		t.Fatalf("MigrateDownTo(2) failed: %v", err)
	}
	// Guarantee the test DB never stays rolled back at v2 if a mid-test assertion fails.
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

	auditTables := []string{
		"audits",
		"audit_frontier",
		"audit_pages",
		"audit_page_links",
		"audit_issues",
		"audit_lighthouse_results",
		"crawler_credentials",
	}

	// Verify all 7 tables are removed after rolling back to version 2.
	for _, tbl := range auditTables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check table %s absence after down: %v", tbl, err)
		}
		if exists {
			t.Fatalf("expected table public.%s to be dropped after MigrateDownTo(2)", tbl)
		}
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after down to 2: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after MigrateDownTo(2) = %d, want 2", schemaVersion)
	}

	// Re-apply migration 00003.
	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}

	// Hard Gate G1 invariant: 00003 MUST NOT touch public.lab_schema_meta.
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after MigrateUp(00003): %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after migration 00003 = %d, want 2 (frozen)", schemaVersion)
	}

	var v3Applied int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 3 AND is_applied = true`).Scan(&v3Applied); err != nil {
		t.Fatalf("query goose_db_version for v3: %v", err)
	}
	if v3Applied != 1 {
		t.Fatalf("goose_db_version applied count for version 3 = %d, want 1", v3Applied)
	}

	// Verify all 7 tables exist.
	for _, tbl := range auditTables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check table %s existence after up: %v", tbl, err)
		}
		if !exists {
			t.Fatalf("expected table public.%s to exist after migration 00003", tbl)
		}
	}

	// Verify all 32 columns of public.audit_pages exist verbatim.
	expectedAuditPageCols := []string{
		"id", "audit_id", "url",
		"status_code", "redirect_url",
		"title", "meta_description", "canonical_url", "robots_meta",
		"og_title", "og_description", "og_image",
		"h1_count", "h2_count", "h3_count", "h4_count", "h5_count", "h6_count",
		"word_count",
		"images_total", "images_missing_alt",
		"internal_link_count", "external_link_count",
		"has_structured_data", "is_indexable", "x_robots_tag", "header_canonical_url",
		"crawl_depth", "in_sitemap", "content_hash", "fetch_class",
		"response_time_ms",
	}
	rows, err := pool.Query(ctx, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'audit_pages'
	`)
	if err != nil {
		t.Fatalf("query audit_pages columns: %v", err)
	}
	defer rows.Close()

	actualCols := make(map[string]bool)
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			t.Fatalf("scan column_name: %v", err)
		}
		actualCols[col] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit_pages columns: %v", err)
	}
	if len(actualCols) != 32 {
		t.Fatalf("public.audit_pages column count = %d, want 32", len(actualCols))
	}
	for _, col := range expectedAuditPageCols {
		if !actualCols[col] {
			t.Fatalf("public.audit_pages missing expected column %q", col)
		}
	}

	// Verify all 14 indexes created by migration 00003 exist in public schema.
	expectedIndexes := []string{
		"audits_project_started_idx",
		"audits_job_id_idx",
		"audit_frontier_claim_idx",
		"audit_frontier_sitemap_pending_idx",
		"audit_frontier_chunk_idx",
		"audit_pages_audit_url_idx",
		"audit_pages_audit_fetch_class_idx",
		"audit_pages_audit_status_idx",
		"audit_issues_audit_type_idx",
		"audit_issues_audit_severity_idx",
		"audit_issues_page_id_idx",
		"audit_lighthouse_results_audit_id_idx",
		"audit_lighthouse_results_page_id_idx",
		"crawler_credentials_project_idx",
	}
	idxRows, err := pool.Query(ctx, `
		SELECT indexname
		FROM pg_indexes
		WHERE schemaname = 'public'
	`)
	if err != nil {
		t.Fatalf("query pg_indexes: %v", err)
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
			t.Fatalf("expected index public.%s to exist in pg_indexes after migration 00003", idxName)
		}
	}

	// Verify key CHECK constraints on new tables.
	assertCheckViolation := func(name string, query string, args ...any) {
		t.Helper()
		_, execErr := pool.Exec(ctx, query, args...)
		if execErr == nil {
			t.Fatalf("CHECK case %q succeeded unexpectedly; expected PostgreSQL check violation", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(execErr, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("CHECK case %q returned error %v, want PG SQLSTATE 23514", name, execErr)
		}
	}

	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain)
		VALUES ($1, 'Gate G1 00003 Project', 'gateg1-00003.example.com')
	`, projID); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})

	auditID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.audits (id, project_id, start_url)
		VALUES ($1, $2, 'https://gateg1-00003.example.com/')
	`, auditID, projID); err != nil {
		t.Fatalf("insert test audit: %v", err)
	}

	assertCheckViolation(
		"audits invalid status",
		`INSERT INTO public.audits (project_id, start_url, status) VALUES ($1, 'https://example.com/', 'bogus')`,
		projID,
	)
	assertCheckViolation(
		"audits invalid phase",
		`INSERT INTO public.audits (project_id, start_url, current_phase) VALUES ($1, 'https://example.com/', 'bogus_phase')`,
		projID,
	)
	assertCheckViolation(
		"audit_frontier invalid source",
		`INSERT INTO public.audit_frontier (audit_id, url, source) VALUES ($1, 'https://example.com/a', 'manual')`,
		auditID,
	)
	assertCheckViolation(
		"audit_pages invalid fetch_class",
		`INSERT INTO public.audit_pages (id, audit_id, url, fetch_class) VALUES ('p-bad', $1, 'https://example.com/a', 'timeout')`,
		auditID,
	)
	assertCheckViolation(
		"audit_issues invalid severity",
		`INSERT INTO public.audit_issues (id, audit_id, page_url, issue_type, severity) VALUES ('i-bad', $1, 'https://example.com/a', 'missing-title', 'urgent')`,
		auditID,
	)
	// public.crawler_credentials is cookie-only: removed Shopify providers fail the CHECK.
	for _, removed := range []string{"shopify", "shopify_password"} {
		assertCheckViolation(
			"crawler_credentials removed provider "+removed,
			`INSERT INTO public.crawler_credentials (project_id, host, provider, secret_payload_enc) VALUES ($1, 'removed.example.com', $2, 'enc:v1:abc')`,
			projID, removed,
		)
	}
	_, execErr := pool.Exec(ctx,
		`INSERT INTO public.crawler_credentials (project_id, host, provider) VALUES ($1, 'cookie.example.com', 'cookie')`,
		projID,
	)
	var notNullErr *pgconn.PgError
	if !errors.As(execErr, &notNullErr) || notNullErr.Code != "23502" {
		t.Fatalf("crawler_credentials cookie missing secret_payload_enc returned error %v, want PG SQLSTATE 23502", execErr)
	}

	var defaultProvider string
	if err := pool.QueryRow(ctx, `
		INSERT INTO public.crawler_credentials (project_id, host, secret_payload_enc)
		VALUES ($1, 'default.example.com', 'enc:v1:abc')
		RETURNING provider
	`, projID).Scan(&defaultProvider); err != nil {
		t.Fatalf("insert crawler_credentials with default provider: %v", err)
	}
	if defaultProvider != "cookie" {
		t.Fatalf("crawler_credentials default provider = %q, want cookie", defaultProvider)
	}

	credColRows, err := pool.Query(ctx, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'crawler_credentials'
		ORDER BY ordinal_position
	`)
	if err != nil {
		t.Fatalf("query crawler_credentials columns: %v", err)
	}
	defer credColRows.Close()
	var credCols []string
	for credColRows.Next() {
		var col string
		if err := credColRows.Scan(&col); err != nil {
			t.Fatalf("scan crawler_credentials column_name: %v", err)
		}
		credCols = append(credCols, col)
	}
	if err := credColRows.Err(); err != nil {
		t.Fatalf("iterate crawler_credentials columns: %v", err)
	}
	wantCredCols := "id,project_id,host,provider,secret_payload_enc,expires_at,created_at,updated_at"
	if got := strings.Join(credCols, ","); got != wantCredCols {
		t.Fatalf("public.crawler_credentials columns = %s, want %s", got, wantCredCols)
	}
}
