package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/migrations"
)

var reportsTablesPG = []string{"report_templates", "reports", "project_embeds"}

var reportBuiltinsPG = []struct{ id, name string }{
	{"00000000-0000-4000-8000-000000000001", "Executive B2B SEO/GEO Brief"},
	{"00000000-0000-4000-8000-000000000002", "Technical Audit Action Plan"},
	{"00000000-0000-4000-8000-000000000003", "AI Visibility & Citation Scorecard"},
}

var (
	reportScriptTagPG   = regexp.MustCompile(`(?i)<script`)
	reportExternalURLPG = regexp.MustCompile(`https?://`)
)

const (
	pgCodeCheckViolation  = "23514"
	pgCodeUniqueViolation = "23505"
)

// standaloneFS copies only the 00001, 00002 and 00010 migrations out of src so
// 00010 can be proven to depend on nothing beyond the projects chassis.
func standaloneFS(t *testing.T, src fs.FS) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	for _, prefix := range []string{"00001_", "00002_", "00010_"} {
		matches, err := fs.Glob(src, prefix+"*.sql")
		if err != nil {
			t.Fatalf("glob %s: %v", prefix, err)
		}
		if len(matches) != 1 {
			t.Fatalf("glob %s*.sql matched %d files, want 1", prefix, len(matches))
		}
		raw, err := fs.ReadFile(src, matches[0])
		if err != nil {
			t.Fatalf("read %s: %v", matches[0], err)
		}
		out[matches[0]] = &fstest.MapFile{Data: raw, Mode: 0o644}
	}
	return out
}

func assertReportBuiltinsPG(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT id::text, name, is_builtin, project_id IS NULL, created_by, html_template
		FROM public.report_templates
		WHERE project_id IS NULL
		ORDER BY id
	`)
	if err != nil {
		t.Fatalf("query built-in templates: %v", err)
	}
	defer rows.Close()

	i := 0
	for rows.Next() {
		var id, name, createdBy, html string
		var isBuiltin, projectNull bool
		if err := rows.Scan(&id, &name, &isBuiltin, &projectNull, &createdBy, &html); err != nil {
			t.Fatalf("scan built-in template: %v", err)
		}
		if i >= len(reportBuiltinsPG) {
			t.Fatalf("unexpected extra built-in template %s (%q)", id, name)
		}
		want := reportBuiltinsPG[i]
		if id != want.id || name != want.name {
			t.Fatalf("built-in %d = (%s, %q), want (%s, %q)", i, id, name, want.id, want.name)
		}
		if !isBuiltin || !projectNull || createdBy != "system" {
			t.Fatalf("built-in %s: is_builtin=%v project_id_null=%v created_by=%q", id, isBuiltin, projectNull, createdBy)
		}
		if !strings.Contains(html, "{{title}}") {
			t.Fatalf("built-in %s html_template missing {{title}}", id)
		}
		if reportScriptTagPG.MatchString(html) {
			t.Fatalf("built-in %s html_template contains a script tag", id)
		}
		if reportExternalURLPG.MatchString(html) {
			t.Fatalf("built-in %s html_template contains an external URL", id)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate built-in templates: %v", err)
	}
	if i != len(reportBuiltinsPG) {
		t.Fatalf("built-in template count = %d, want %d", i, len(reportBuiltinsPG))
	}
}

func TestMigration00010_UpDownUp_SchemaVersionFreezeAndSeeds(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	dsn := testutil.LoadTestDatabaseURL(t)
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	if v := pgSchemaVersion(t, ctx, pool); v != 2 {
		t.Fatalf("schema_version after MigrateUp = %d, want 2", v)
	}
	for _, tbl := range reportsTablesPG {
		if !pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to exist after MigrateUp", tbl)
		}
	}
	assertReportBuiltinsPG(t, ctx, pool)

	var prev int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(version_id), 0)
		FROM public.goose_db_version
		WHERE version_id < 10 AND is_applied = true
	`).Scan(&prev); err != nil {
		t.Fatalf("query prev version: %v", err)
	}
	if prev <= 0 || prev >= 10 {
		t.Fatalf("prev version = %d, want 0 < prev < 10", prev)
	}

	if err := postgres.MigrateDownTo(ctx, dsn, prev); err != nil {
		t.Fatalf("MigrateDownTo(%d) failed: %v", prev, err)
	}
	for _, tbl := range reportsTablesPG {
		if pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to be dropped after MigrateDownTo(%d)", tbl, prev)
		}
	}
	if v := pgSchemaVersion(t, ctx, pool); v != 2 {
		t.Fatalf("schema_version after down = %d, want 2", v)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("second MigrateUp failed: %v", err)
	}
	for _, tbl := range reportsTablesPG {
		if !pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to exist after second MigrateUp", tbl)
		}
	}
	if n := pgCount(t, ctx, pool, `SELECT COUNT(*) FROM public.report_templates WHERE is_builtin`); n != 3 {
		t.Fatalf("built-in seed count after second MigrateUp = %d, want 3", n)
	}
	assertReportBuiltinsPG(t, ctx, pool)
	if v := pgSchemaVersion(t, ctx, pool); v != 2 {
		t.Fatalf("schema_version after second up = %d, want 2", v)
	}
}

func shaHexPG(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

type reportRowPG struct {
	title     string
	html      string
	sizeBytes int
	createdBy string
	hash      any
	enc       any
	sharedAt  any
	template  any
}

func newReportRowPG(title string) reportRowPG {
	html := "<html><body>ok</body></html>"
	return reportRowPG{title: title, html: html, sizeBytes: len(html), createdBy: "user"}
}

func insertReportPG(ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID, r reportRowPG) (uuid.UUID, error) {
	id := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO public.reports (id, project_id, title, html, size_bytes, created_by, share_token_hash, share_token_enc, shared_at, template_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, id, projectID, r.title, r.html, r.sizeBytes, r.createdBy, r.hash, r.enc, r.sharedAt, r.template)
	return id, err
}

func insertProjectTemplatePG(ctx context.Context, pool *pgxpool.Pool, projectID *uuid.UUID, name string, isBuiltin bool) (uuid.UUID, error) {
	id := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO public.report_templates (id, project_id, name, description, html_template, created_by, is_builtin)
		VALUES ($1, $2, $3, 'Project starter', '<html><body><h1>{{title}}</h1></body></html>', 'user', $4)
	`, id, projectID, name, isBuiltin)
	return id, err
}

func insertEmbedPG(ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID, widgetType, tokenHash, configJSON string) (uuid.UUID, error) {
	id := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO public.project_embeds (id, project_id, widget_type, title, token_hash, config_json)
		VALUES ($1, $2, $3, 'Rank widget', $4, $5::jsonb)
	`, id, projectID, widgetType, tokenHash, configJSON)
	return id, err
}

func requireRejectedPG(t *testing.T, name, wantCode string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("case %q succeeded unexpectedly; want SQLSTATE %s", name, wantCode)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != wantCode {
		t.Fatalf("case %q: err = %v, want SQLSTATE %s", name, err, wantCode)
	}
}

func TestMigration00010_CheckConstraintsAndCascades(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	proj := insertGoogleTestProjectPG(t, ctx, pool, "example.com", false)
	sharedAt := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	// Positive baselines so every rejection below differs from an accepted row by one field.
	if _, err := insertReportPG(ctx, pool, proj, newReportRowPG("Baseline")); err != nil {
		t.Fatalf("baseline report insert: %v", err)
	}
	shared := newReportRowPG("Shared baseline")
	shared.hash, shared.enc, shared.sharedAt = shaHexPG("shared-baseline-"+proj.String()), "enc:v1:QUJD", sharedAt
	if _, err := insertReportPG(ctx, pool, proj, shared); err != nil {
		t.Fatalf("baseline shared report insert: %v", err)
	}
	maxHTML := "<html>" + strings.Repeat("a", 512000-len("<html></html>")) + "</html>"
	maxRow := newReportRowPG("Max size")
	maxRow.html, maxRow.sizeBytes = maxHTML, len(maxHTML)
	if _, err := insertReportPG(ctx, pool, proj, maxRow); err != nil {
		t.Fatalf("512000-byte report insert: %v", err)
	}
	if _, err := insertEmbedPG(ctx, pool, proj, "rank_overview", shaHexPG("embed-baseline-"+proj.String()), `{"device":"desktop"}`); err != nil {
		t.Fatalf("baseline embed insert: %v", err)
	}
	if _, err := insertProjectTemplatePG(ctx, pool, &proj, "Baseline template", false); err != nil {
		t.Fatalf("baseline project template insert: %v", err)
	}

	// Reports.
	tooBig := "<html>" + strings.Repeat("a", 512001-len("<html></html>")) + "</html>"
	r := newReportRowPG("Too big")
	r.html, r.sizeBytes = tooBig, len(tooBig)
	_, err := insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "512001-byte html", pgCodeCheckViolation, err)

	r = newReportRowPG("Size mismatch")
	r.html, r.sizeBytes = "<html></html>", 12
	_, err = insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "size_bytes mismatch", pgCodeCheckViolation, err)

	r = newReportRowPG("Bad hash")
	r.hash, r.enc, r.sharedAt = "ABC", "enc:v1:QUJD", sharedAt
	_, err = insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "share_token_hash ABC", pgCodeCheckViolation, err)

	r = newReportRowPG("Hash without enc")
	r.hash, r.sharedAt = shaHexPG("hash-without-enc-"+proj.String()), sharedAt
	_, err = insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "hash without enc", pgCodeCheckViolation, err)

	r = newReportRowPG("Hash without shared_at")
	r.hash, r.enc = shaHexPG("hash-without-shared-at-"+proj.String()), "enc:v1:QUJD"
	_, err = insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "hash and enc without shared_at", pgCodeCheckViolation, err)

	r = newReportRowPG("Plain enc")
	r.hash, r.enc, r.sharedAt = shaHexPG("plain-enc-"+proj.String()), "plain", sharedAt
	_, err = insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "share_token_enc plain", pgCodeCheckViolation, err)

	r = newReportRowPG("System author")
	r.createdBy = "system"
	_, err = insertReportPG(ctx, pool, proj, r)
	requireRejectedPG(t, "reports created_by system", pgCodeCheckViolation, err)

	// Embeds.
	_, err = insertEmbedPG(ctx, pool, proj, "unknown_widget", shaHexPG("embed-unknown-"+proj.String()), `{}`)
	requireRejectedPG(t, "widget_type unknown_widget", pgCodeCheckViolation, err)
	_, err = insertEmbedPG(ctx, pool, proj, "serp_results", strings.ToUpper(shaHexPG("embed-upper-"+proj.String())), `{}`)
	requireRejectedPG(t, "uppercase token_hash", pgCodeCheckViolation, err)
	_, err = insertEmbedPG(ctx, pool, proj, "serp_results", shaHexPG("embed-array-"+proj.String()), `[]`)
	requireRejectedPG(t, "config_json array", pgCodeCheckViolation, err)

	// Templates.
	_, err = insertProjectTemplatePG(ctx, pool, nil, "Orphan template", false)
	requireRejectedPG(t, "non-builtin template with NULL project_id", pgCodeCheckViolation, err)

	// Case- and whitespace-insensitive title uniqueness per project.
	if _, err := insertReportPG(ctx, pool, proj, newReportRowPG(" Weekly ")); err != nil {
		t.Fatalf("insert ' Weekly ': %v", err)
	}
	_, err = insertReportPG(ctx, pool, proj, newReportRowPG("weekly"))
	requireRejectedPG(t, "duplicate title weekly", pgCodeUniqueViolation, err)

	// Cascades: deleting a template nulls reports.template_id.
	tplID, err := insertProjectTemplatePG(ctx, pool, &proj, "Disposable template", false)
	if err != nil {
		t.Fatalf("insert disposable template: %v", err)
	}
	linked := newReportRowPG("Linked to template")
	linked.template = tplID
	linkedID, err := insertReportPG(ctx, pool, proj, linked)
	if err != nil {
		t.Fatalf("insert linked report: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM public.report_templates WHERE id = $1`, tplID); err != nil {
		t.Fatalf("delete template: %v", err)
	}
	if n := pgCount(t, ctx, pool, `SELECT COUNT(*) FROM public.reports WHERE id = $1 AND template_id IS NULL`, linkedID); n != 1 {
		t.Fatalf("report %s template_id not nulled after template delete", linkedID)
	}

	// Cascades: deleting the project removes its reports, templates and embeds; built-ins survive.
	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, proj); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	for _, tbl := range reportsTablesPG {
		if n := pgCount(t, ctx, pool, `SELECT COUNT(*) FROM public.`+tbl+` WHERE project_id = $1`, proj); n != 0 {
			t.Fatalf("public.%s rows for deleted project = %d, want 0", tbl, n)
		}
	}
	if n := pgCount(t, ctx, pool, `SELECT COUNT(*) FROM public.report_templates WHERE is_builtin`); n != 3 {
		t.Fatalf("built-in templates after project delete = %d, want 3", n)
	}
}

func pgAppliedVersions(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []int64 {
	t.Helper()
	var versions []int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(array_agg(version_id ORDER BY version_id), '{}'::bigint[])
		FROM public.goose_db_version
		WHERE version_id > 0 AND is_applied = true
	`).Scan(&versions); err != nil {
		t.Fatalf("query applied goose versions: %v", err)
	}
	return versions
}

// TestMigration00010_StandaloneMapFS_00001_00002_00010 follows D28: under the
// shared test-DB lock it rolls the full chain to 0, applies only 00001, 00002
// and 00010 under public.goose_db_version, asserts, rolls back, and always
// restores the full chain.
func TestMigration00010_StandaloneMapFS_00001_00002_00010(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	fsys := standaloneFS(t, migrations.FS)
	standaloneApplied := false
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer recoverCancel()
		if standaloneApplied {
			if err := postgres.MigrateDownToFSForTest(recoverCtx, dsn, fsys, 0); err != nil {
				t.Errorf("recovery standalone MigrateDownToFSForTest(0) failed: %v", err)
			}
		}
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	if err := postgres.MigrateDownTo(ctx, dsn, 0); err != nil {
		t.Fatalf("MigrateDownTo(0) failed: %v", err)
	}

	standaloneApplied = true
	if err := postgres.MigrateUpFSForTest(ctx, dsn, fsys); err != nil {
		t.Fatalf("MigrateUpFSForTest(standalone) failed: %v", err)
	}

	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	if got := pgAppliedVersions(t, ctx, pool); !slices.Equal(got, []int64{1, 2, 10}) {
		t.Fatalf("applied goose versions = %v, want [1 2 10]", got)
	}
	for _, tbl := range reportsTablesPG {
		if !pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to exist in the standalone chain", tbl)
		}
	}
	for _, tbl := range []string{"audits", "ai_trackers"} {
		if pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to be absent from the standalone chain", tbl)
		}
	}
	assertReportBuiltinsPG(t, ctx, pool)
	if v := pgSchemaVersion(t, ctx, pool); v != 2 {
		t.Fatalf("schema_version in standalone chain = %d, want 2", v)
	}

	if err := postgres.MigrateDownToFSForTest(ctx, dsn, fsys, 0); err != nil {
		t.Fatalf("MigrateDownToFSForTest(standalone, 0) failed: %v", err)
	}
	standaloneApplied = false
	if got := pgAppliedVersions(t, ctx, pool); len(got) != 0 {
		t.Fatalf("applied goose versions after standalone rollback = %v, want none", got)
	}
	for _, tbl := range append([]string{"projects"}, reportsTablesPG...) {
		if pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to be dropped after standalone rollback", tbl)
		}
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("full MigrateUp after standalone rollback failed: %v", err)
	}
	for _, tbl := range append([]string{"audits", "ai_trackers"}, reportsTablesPG...) {
		if !pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to exist after full MigrateUp", tbl)
		}
	}
	assertReportBuiltinsPG(t, ctx, pool)
}
