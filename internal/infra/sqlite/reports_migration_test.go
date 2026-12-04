package sqlite_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/migrations"
)

var reportsTablesSQ = []string{"report_templates", "reports", "project_embeds"}

var reportBuiltinsSQ = []struct{ id, name string }{
	{"00000000-0000-4000-8000-000000000001", "Executive B2B SEO/GEO Brief"},
	{"00000000-0000-4000-8000-000000000002", "Technical Audit Action Plan"},
	{"00000000-0000-4000-8000-000000000003", "AI Visibility & Citation Scorecard"},
}

var (
	reportScriptTagSQ   = regexp.MustCompile(`(?i)<script`)
	reportExternalURLSQ = regexp.MustCompile(`https?://`)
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

func assertReportBuiltinsSQ(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
		SELECT id, name, is_builtin, project_id IS NULL, created_by, html_template
		FROM report_templates
		WHERE project_id IS NULL
		ORDER BY id
	`)
	if err != nil {
		t.Fatalf("query built-in templates: %v", err)
	}
	defer func() { _ = rows.Close() }()

	i := 0
	for rows.Next() {
		var id, name, createdBy, html string
		var isBuiltin int
		var projectNull bool
		if err := rows.Scan(&id, &name, &isBuiltin, &projectNull, &createdBy, &html); err != nil {
			t.Fatalf("scan built-in template: %v", err)
		}
		if i >= len(reportBuiltinsSQ) {
			t.Fatalf("unexpected extra built-in template %s (%q)", id, name)
		}
		want := reportBuiltinsSQ[i]
		if id != want.id || name != want.name {
			t.Fatalf("built-in %d = (%s, %q), want (%s, %q)", i, id, name, want.id, want.name)
		}
		if isBuiltin != 1 || !projectNull || createdBy != "system" {
			t.Fatalf("built-in %s: is_builtin=%d project_id_null=%v created_by=%q", id, isBuiltin, projectNull, createdBy)
		}
		if !strings.Contains(html, "{{title}}") {
			t.Fatalf("built-in %s html_template missing {{title}}", id)
		}
		if reportScriptTagSQ.MatchString(html) {
			t.Fatalf("built-in %s html_template contains a script tag", id)
		}
		if reportExternalURLSQ.MatchString(html) {
			t.Fatalf("built-in %s html_template contains an external URL", id)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate built-in templates: %v", err)
	}
	if i != len(reportBuiltinsSQ) {
		t.Fatalf("built-in template count = %d, want %d", i, len(reportBuiltinsSQ))
	}
}

func TestMigration00010_UpDownUp_SchemaVersionFreezeAndSeeds(t *testing.T) {
	ctx, sdb, dbPath := openGoogleTestSQLite(t)
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := sqlite.MigrateUp(recoverCtx, dbPath); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	if v := sqSchemaVersion(t, ctx, sdb); v != 2 {
		t.Fatalf("schema_version after MigrateUp = %d, want 2", v)
	}
	for _, tbl := range reportsTablesSQ {
		if !sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to exist after MigrateUp", tbl)
		}
	}
	assertReportBuiltinsSQ(t, ctx, sdb.ReadDB())

	var prev int64
	if err := sdb.ReadDB().QueryRowContext(ctx, `
		SELECT COALESCE(MAX(version_id), 0)
		FROM goose_db_version
		WHERE version_id < 10 AND is_applied = 1
	`).Scan(&prev); err != nil {
		t.Fatalf("query prev version: %v", err)
	}
	if prev <= 0 || prev >= 10 {
		t.Fatalf("prev version = %d, want 0 < prev < 10", prev)
	}

	if err := sqlite.MigrateDownTo(ctx, dbPath, prev); err != nil {
		t.Fatalf("MigrateDownTo(%d) failed: %v", prev, err)
	}
	for _, tbl := range reportsTablesSQ {
		if sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to be dropped after MigrateDownTo(%d)", tbl, prev)
		}
	}
	if v := sqSchemaVersion(t, ctx, sdb); v != 2 {
		t.Fatalf("schema_version after down = %d, want 2", v)
	}

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("second MigrateUp failed: %v", err)
	}
	for _, tbl := range reportsTablesSQ {
		if !sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to exist after second MigrateUp", tbl)
		}
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM report_templates WHERE is_builtin = 1`); n != 3 {
		t.Fatalf("built-in seed count after second MigrateUp = %d, want 3", n)
	}
	assertReportBuiltinsSQ(t, ctx, sdb.ReadDB())
	if v := sqSchemaVersion(t, ctx, sdb); v != 2 {
		t.Fatalf("schema_version after second up = %d, want 2", v)
	}
}

func shaHexSQ(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

type reportRowSQ struct {
	title     string
	html      string
	sizeBytes int
	createdBy string
	hash      any
	enc       any
	sharedAt  any
	template  any
}

func newReportRowSQ(title string) reportRowSQ {
	html := "<html><body>ok</body></html>"
	return reportRowSQ{title: title, html: html, sizeBytes: len(html), createdBy: "user"}
}

func insertReportSQ(ctx context.Context, db *sql.DB, projectID uuid.UUID, r reportRowSQ) (string, error) {
	id := uuid.NewString()
	_, err := db.ExecContext(ctx, `
		INSERT INTO reports (id, project_id, title, html, size_bytes, created_by, share_token_hash, share_token_enc, shared_at, template_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, projectID.String(), r.title, r.html, r.sizeBytes, r.createdBy, r.hash, r.enc, r.sharedAt, r.template)
	return id, err
}

func insertProjectTemplateSQ(ctx context.Context, db *sql.DB, projectID any, name string, isBuiltin int) (string, error) {
	id := uuid.NewString()
	_, err := db.ExecContext(ctx, `
		INSERT INTO report_templates (id, project_id, name, description, html_template, created_by, is_builtin)
		VALUES (?, ?, ?, 'Project starter', '<html><body><h1>{{title}}</h1></body></html>', 'user', ?)
	`, id, projectID, name, isBuiltin)
	return id, err
}

func insertEmbedSQ(ctx context.Context, db *sql.DB, projectID uuid.UUID, widgetType, tokenHash, configJSON string) (string, error) {
	id := uuid.NewString()
	_, err := db.ExecContext(ctx, `
		INSERT INTO project_embeds (id, project_id, widget_type, title, token_hash, config_json)
		VALUES (?, ?, ?, 'Rank widget', ?, ?)
	`, id, projectID.String(), widgetType, tokenHash, configJSON)
	return id, err
}

func requireRejectedSQ(t *testing.T, name string, want error, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("case %q succeeded unexpectedly; want %v", name, want)
	}
	if mapped := sqlite.MapError(err, ""); !errors.Is(mapped, want) {
		t.Fatalf("case %q: MapError(%v) = %v, want %v", name, err, mapped, want)
	}
}

func TestMigration00010_CheckConstraintsAndCascades(t *testing.T) {
	ctx, sdb, _ := openGoogleTestSQLite(t)
	db := sdb.WriteDB()
	proj := insertGoogleTestProjectSQ(t, ctx, sdb, "example.com", false)
	sharedAt := sqlite.FormatTime(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))

	// Positive baselines so every rejection below differs from an accepted row by one field.
	if _, err := insertReportSQ(ctx, db, proj, newReportRowSQ("Baseline")); err != nil {
		t.Fatalf("baseline report insert: %v", err)
	}
	shared := newReportRowSQ("Shared baseline")
	shared.hash, shared.enc, shared.sharedAt = shaHexSQ("shared-baseline"), "enc:v1:QUJD", sharedAt
	if _, err := insertReportSQ(ctx, db, proj, shared); err != nil {
		t.Fatalf("baseline shared report insert: %v", err)
	}
	maxHTML := "<html>" + strings.Repeat("a", 512000-len("<html></html>")) + "</html>"
	maxRow := newReportRowSQ("Max size")
	maxRow.html, maxRow.sizeBytes = maxHTML, len(maxHTML)
	if _, err := insertReportSQ(ctx, db, proj, maxRow); err != nil {
		t.Fatalf("512000-byte report insert: %v", err)
	}
	if _, err := insertEmbedSQ(ctx, db, proj, "rank_overview", shaHexSQ("embed-baseline"), `{"device":"desktop"}`); err != nil {
		t.Fatalf("baseline embed insert: %v", err)
	}
	if _, err := insertProjectTemplateSQ(ctx, db, proj.String(), "Baseline template", 0); err != nil {
		t.Fatalf("baseline project template insert: %v", err)
	}

	// Reports.
	tooBig := "<html>" + strings.Repeat("a", 512001-len("<html></html>")) + "</html>"
	r := newReportRowSQ("Too big")
	r.html, r.sizeBytes = tooBig, len(tooBig)
	_, err := insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "512001-byte html", domain.ErrValidation, err)

	r = newReportRowSQ("Size mismatch")
	r.html, r.sizeBytes = "<html></html>", 12
	_, err = insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "size_bytes mismatch", domain.ErrValidation, err)

	r = newReportRowSQ("Bad hash")
	r.hash, r.enc, r.sharedAt = "ABC", "enc:v1:QUJD", sharedAt
	_, err = insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "share_token_hash ABC", domain.ErrValidation, err)

	r = newReportRowSQ("Hash without enc")
	r.hash, r.sharedAt = shaHexSQ("hash-without-enc"), sharedAt
	_, err = insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "hash without enc", domain.ErrValidation, err)

	r = newReportRowSQ("Hash without shared_at")
	r.hash, r.enc = shaHexSQ("hash-without-shared-at"), "enc:v1:QUJD"
	_, err = insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "hash and enc without shared_at", domain.ErrValidation, err)

	r = newReportRowSQ("Plain enc")
	r.hash, r.enc, r.sharedAt = shaHexSQ("plain-enc"), "plain", sharedAt
	_, err = insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "share_token_enc plain", domain.ErrValidation, err)

	r = newReportRowSQ("System author")
	r.createdBy = "system"
	_, err = insertReportSQ(ctx, db, proj, r)
	requireRejectedSQ(t, "reports created_by system", domain.ErrValidation, err)

	// Embeds.
	_, err = insertEmbedSQ(ctx, db, proj, "unknown_widget", shaHexSQ("embed-unknown"), `{}`)
	requireRejectedSQ(t, "widget_type unknown_widget", domain.ErrValidation, err)
	_, err = insertEmbedSQ(ctx, db, proj, "serp_results", strings.ToUpper(shaHexSQ("embed-upper")), `{}`)
	requireRejectedSQ(t, "uppercase token_hash", domain.ErrValidation, err)
	_, err = insertEmbedSQ(ctx, db, proj, "serp_results", shaHexSQ("embed-array"), `[]`)
	requireRejectedSQ(t, "config_json array", domain.ErrValidation, err)

	// Templates.
	_, err = insertProjectTemplateSQ(ctx, db, nil, "Orphan template", 0)
	requireRejectedSQ(t, "non-builtin template with NULL project_id", domain.ErrValidation, err)

	// Case- and whitespace-insensitive title uniqueness per project.
	if _, err := insertReportSQ(ctx, db, proj, newReportRowSQ(" Weekly ")); err != nil {
		t.Fatalf("insert ' Weekly ': %v", err)
	}
	_, err = insertReportSQ(ctx, db, proj, newReportRowSQ("weekly"))
	requireRejectedSQ(t, "duplicate title weekly", domain.ErrConflict, err)

	// Cascades: deleting a template nulls reports.template_id.
	tplID, err := insertProjectTemplateSQ(ctx, db, proj.String(), "Disposable template", 0)
	if err != nil {
		t.Fatalf("insert disposable template: %v", err)
	}
	linked := newReportRowSQ("Linked to template")
	linked.template = tplID
	linkedID, err := insertReportSQ(ctx, db, proj, linked)
	if err != nil {
		t.Fatalf("insert linked report: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM report_templates WHERE id = ?`, tplID); err != nil {
		t.Fatalf("delete template: %v", err)
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM reports WHERE id = ? AND template_id IS NULL`, linkedID); n != 1 {
		t.Fatalf("report %s template_id not nulled after template delete", linkedID)
	}

	// Cascades: deleting the project removes its reports, templates and embeds; built-ins survive.
	if _, err := db.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, proj.String()); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	for _, tbl := range reportsTablesSQ {
		if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM `+tbl+` WHERE project_id = ?`, proj.String()); n != 0 {
			t.Fatalf("%s rows for deleted project = %d, want 0", tbl, n)
		}
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM report_templates WHERE is_builtin = 1`); n != 3 {
		t.Fatalf("built-in templates after project delete = %d, want 3", n)
	}
}

func TestMigration00010_StandaloneMapFS_00001_00002_00010(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	fsys := standaloneFS(t, migrations.SQLiteFS)
	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUpFSForTest(ctx, dbPath, fsys); err != nil {
		t.Fatalf("MigrateUpFSForTest(standalone) failed: %v", err)
	}

	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB failed: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	for _, tbl := range reportsTablesSQ {
		if !sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to exist in the standalone chain", tbl)
		}
	}
	for _, tbl := range []string{"audits", "ai_trackers"} {
		if sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to be absent from the standalone chain", tbl)
		}
	}
	assertReportBuiltinsSQ(t, ctx, sdb.ReadDB())
	if v := sqSchemaVersion(t, ctx, sdb); v != 2 {
		t.Fatalf("schema_version in standalone chain = %d, want 2", v)
	}
	if err := sdb.Close(); err != nil {
		t.Fatalf("close standalone DB: %v", err)
	}

	// Down-migrate the standalone FS before reusing the file for the full chain.
	if err := sqlite.MigrateDownToFSForTest(ctx, dbPath, fsys, 0); err != nil {
		t.Fatalf("MigrateDownToFSForTest(standalone, 0) failed: %v", err)
	}
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("full MigrateUp after standalone rollback failed: %v", err)
	}
	full, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB after full MigrateUp: %v", err)
	}
	t.Cleanup(func() { _ = full.Close() })
	for _, tbl := range append([]string{"audits", "ai_trackers"}, reportsTablesSQ...) {
		if !sqTableExists(t, ctx, full, tbl) {
			t.Fatalf("expected %s to exist after full MigrateUp", tbl)
		}
	}
	assertReportBuiltinsSQ(t, ctx, full.ReadDB())
}
