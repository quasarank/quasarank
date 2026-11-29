package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestSQLiteTimeFormat_LexicographicalOrderMatchesInstant(t *testing.T) {
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 28, 10, 0, 0, 1, time.UTC)
	t2 := time.Date(2026, 11, 28, 10, 0, 0, 500_000_000, time.UTC)
	t3 := time.Date(2026, 11, 28, 10, 0, 1, 0, time.UTC)

	times := []time.Time{t0, t1, t2, t3}
	formatted := make([]string, len(times))
	for i, ts := range times {
		s := sqlite.FormatTime(ts)
		if len(s) != 30 {
			t.Fatalf("FormatTime(%v) = %q (len %d), want 30-char fixed-width UTC string", ts, s, len(s))
		}
		if !strings.HasSuffix(s, "Z") {
			t.Fatalf("FormatTime(%v) = %q, want trailing Z", ts, s)
		}
		formatted[i] = s
	}

	if formatted[0] != "2026-11-28T10:00:00.000000000Z" {
		t.Fatalf("FormatTime(t0) = %q, want 2026-11-28T10:00:00.000000000Z", formatted[0])
	}
	if formatted[1] != "2026-11-28T10:00:00.000000001Z" {
		t.Fatalf("FormatTime(t1) = %q, want 2026-11-28T10:00:00.000000001Z", formatted[1])
	}
	if formatted[2] != "2026-11-28T10:00:00.500000000Z" {
		t.Fatalf("FormatTime(t2) = %q, want 2026-11-28T10:00:00.500000000Z", formatted[2])
	}
	if formatted[3] != "2026-11-28T10:00:01.000000000Z" {
		t.Fatalf("FormatTime(t3) = %q, want 2026-11-28T10:00:01.000000000Z", formatted[3])
	}

	// Non-UTC input must normalize to UTC.
	plus2 := time.FixedZone("UTC+2", 2*60*60)
	if got := sqlite.FormatTime(t0.In(plus2)); got != formatted[0] {
		t.Fatalf("FormatTime(UTC+2) = %q, want %q", got, formatted[0])
	}

	// Go string comparison matches chronological order.
	for i := 0; i < len(formatted)-1; i++ {
		if !(formatted[i] < formatted[i+1]) {
			t.Fatalf("expected %q < %q", formatted[i], formatted[i+1])
		}
	}

	// SQLite WHERE ts <= ? ORDER BY ts ASC matches chronological order.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.WriteDB().ExecContext(ctx, `CREATE TABLE ts_order_test (id INTEGER PRIMARY KEY, ts TEXT NOT NULL)`); err != nil {
		t.Fatalf("create ts_order_test: %v", err)
	}
	// Insert out of order to prove ORDER BY uses lexicographical text order cleanly.
	insertOrder := []int{3, 0, 2, 1}
	for _, idx := range insertOrder {
		if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO ts_order_test (id, ts) VALUES (?, ?)`, idx, formatted[idx]); err != nil {
			t.Fatalf("insert idx=%d: %v", idx, err)
		}
	}

	rows, err := db.ReadDB().QueryContext(ctx, `SELECT id, ts FROM ts_order_test WHERE ts <= ? ORDER BY ts ASC`, formatted[2])
	if err != nil {
		t.Fatalf("query ts <= t2: %v", err)
	}
	defer rows.Close()

	var gotIDs []int
	var gotTS []string
	for rows.Next() {
		var id int
		var ts string
		if err := rows.Scan(&id, &ts); err != nil {
			t.Fatalf("scan: %v", err)
		}
		gotIDs = append(gotIDs, id)
		gotTS = append(gotTS, ts)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err: %v", err)
	}
	if len(gotIDs) != 3 || gotIDs[0] != 0 || gotIDs[1] != 1 || gotIDs[2] != 2 {
		t.Fatalf("WHERE ts <= t2 ORDER BY ts ASC returned ids %v (%v), want [0 1 2]", gotIDs, gotTS)
	}

	// Round-trip fixed-width, RFC3339, RFC3339Nano, and non-UTC offset.
	for i, s := range formatted {
		parsed, err := sqlite.ParseTime(s)
		if err != nil {
			t.Fatalf("ParseTime(%q): %v", s, err)
		}
		if !parsed.Equal(times[i]) || parsed.Location() != time.UTC {
			t.Fatalf("ParseTime(%q) = %v, want %v UTC", s, parsed, times[i])
		}
	}
	for _, raw := range []string{
		"2026-11-28T10:00:00Z",
		"2026-11-28T12:00:00+02:00",
	} {
		parsed, err := sqlite.ParseTime(raw)
		if err != nil {
			t.Fatalf("ParseTime(%q): %v", raw, err)
		}
		if !parsed.Equal(t0) || parsed.Location() != time.UTC {
			t.Fatalf("ParseTime(%q) = %v, want %v UTC", raw, parsed, t0)
		}
	}
	parsedHalf, err := sqlite.ParseTime("2026-11-28T10:00:00.5Z")
	if err != nil || !parsedHalf.Equal(t2) {
		t.Fatalf("ParseTime(RFC3339Nano) = (%v, %v), want %v", parsedHalf, err, t2)
	}
	for _, bad := range []string{"", "   ", "not-a-timestamp", "2026-11-28"} {
		if _, err := sqlite.ParseTime(bad); !errors.Is(err, domain.ErrDatabase) {
			t.Errorf("ParseTime(%q) error = %v, want domain.ErrDatabase", bad, err)
		}
	}

	// Nullable helpers.
	if got := sqlite.FormatNullTime(nil); got != nil {
		t.Fatalf("FormatNullTime(nil) = %v, want nil", got)
	}
	if got := sqlite.FormatNullTime(&t2); got != formatted[2] {
		t.Fatalf("FormatNullTime(&t2) = %v, want %q", got, formatted[2])
	}
	if got, err := sqlite.ParseNullTime(sql.NullString{Valid: false}); err != nil || got != nil {
		t.Fatalf("ParseNullTime(NULL) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := sqlite.ParseNullTime(sql.NullString{String: formatted[1], Valid: true}); err != nil || got == nil || !got.Equal(t1) {
		t.Fatalf("ParseNullTime(t1) = (%v, %v), want %v", got, err, t1)
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if got, err := sqlite.ParseNullTime(sql.NullString{String: blank, Valid: true}); !errors.Is(err, domain.ErrDatabase) || got != nil {
			t.Errorf("ParseNullTime(Valid=true, %q) = (%v, %v), want (nil, domain.ErrDatabase)", blank, got, err)
		}
		if got, err := sqlite.ParseNullUUIDForTest(sql.NullString{String: blank, Valid: true}, "last_job_id"); !errors.Is(err, domain.ErrDatabase) || got != nil {
			t.Errorf("parseNullUUIDSQLite(Valid=true, %q) = (%v, %v), want (nil, domain.ErrDatabase)", blank, got, err)
		}
	}
	if got, err := sqlite.ParseNullUUIDForTest(sql.NullString{Valid: false}, "last_job_id"); err != nil || got != nil {
		t.Fatalf("parseNullUUIDSQLite(NULL) = (%v, %v), want (nil, nil)", got, err)
	}
	validID := uuid.New()
	if got, err := sqlite.ParseNullUUIDForTest(sql.NullString{String: validID.String(), Valid: true}, "last_job_id"); err != nil || got == nil || *got != validID {
		t.Fatalf("parseNullUUIDSQLite(valid) = (%v, %v), want %s", got, err, validID)
	}
}

func TestSQLiteOpenDB_RejectsSymlinkAndEnforces0600(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Blank / whitespace path rejected.
	for _, blank := range []string{"", "   ", "\t\n"} {
		if db, err := sqlite.OpenDB(ctx, blank, 4); err == nil {
			_ = db.Close()
			t.Fatalf("OpenDB(%q) succeeded unexpectedly", blank)
		}
		if err := sqlite.MigrateUp(ctx, blank); err == nil {
			t.Fatalf("MigrateUp(%q) succeeded unexpectedly", blank)
		}
	}

	// Directory path rejected.
	dirTarget := t.TempDir()
	if db, err := sqlite.OpenDB(ctx, dirTarget, 4); err == nil {
		_ = db.Close()
		t.Fatalf("OpenDB(dir) succeeded unexpectedly")
	}

	// Symlinked .db, .db-wal, and .db-shm targets all fail closed (both live and dangling).
	if runtime.GOOS != "windows" {
		realTarget := filepath.Join(t.TempDir(), "real.db")
		if err := os.WriteFile(realTarget, nil, 0o600); err != nil {
			t.Fatalf("create real target: %v", err)
		}

		cases := []struct {
			name     string
			suffix   string
			dangling bool
		}{
			{"symlink_db_live", "", false},
			{"symlink_db_dangling", "", true},
			{"symlink_wal_live", "-wal", false},
			{"symlink_wal_dangling", "-wal", true},
			{"symlink_shm_live", "-shm", false},
			{"symlink_shm_dangling", "-shm", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				dbPath := filepath.Join(dir, "quasarank_test.db")
				linkPath := dbPath + tc.suffix
				target := realTarget
				if tc.dangling {
					target = filepath.Join(dir, "does-not-exist-target")
				}
				if err := os.Symlink(target, linkPath); err != nil {
					t.Fatalf("create symlink %s: %v", linkPath, err)
				}
				if db, err := sqlite.OpenDB(ctx, dbPath, 4); err == nil {
					_ = db.Close()
					t.Fatalf("OpenDB accepted symlink at %s", linkPath)
				}
				if err := sqlite.MigrateUp(ctx, dbPath); err == nil {
					t.Fatalf("MigrateUp accepted symlink at %s", linkPath)
				}
			})
		}
	}

	// Regular new DB creates nested parent dir (including spaces in path) 0700 and file 0600.
	nestedDir := filepath.Join(t.TempDir(), "data dir", "nested")
	dbPath := filepath.Join(nestedDir, "quasarank_test.db")
	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB(new nested path): %v", err)
	}
	defer func() { _ = db.Close() }()

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(nestedDir)
		if err != nil {
			t.Fatalf("stat parent dir: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("parent dir permissions = %#o, want 0700", got)
		}
		fileInfo, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("stat db file: %v", err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("db file permissions = %#o, want 0600", got)
		}

		// Tightens pre-existing looser file permissions back to 0600 on re-open
		// BEFORE SQLite creates -wal/-shm sidecars, so sidecars also inherit 0600.
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		if err := os.Chmod(dbPath, 0o644); err != nil {
			t.Fatalf("chmod 0644: %v", err)
		}
		db2, err := sqlite.OpenDB(ctx, dbPath, 4)
		if err != nil {
			t.Fatalf("re-open db: %v", err)
		}
		defer func() { _ = db2.Close() }()
		if _, err := db2.WriteDB().ExecContext(ctx, `CREATE TABLE perm_check (id INTEGER PRIMARY KEY); INSERT INTO perm_check VALUES (1);`); err != nil {
			t.Fatalf("write to create wal/shm sidecars: %v", err)
		}
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s after reopen+write: %v", filepath.Base(p), err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Fatalf("%s permissions after reopen+write = %#o, want 0600", filepath.Base(p), got)
			}
		}

		// Tightens pre-existing looser 0644 .db, -wal, and -shm sidecars on open.
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		db3, err := sqlite.OpenDB(ctx, dbPath, 4)
		if err != nil {
			t.Fatalf("re-open db with loose sidecars: %v", err)
		}
		defer func() { _ = db3.Close() }()
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s after loose-sidecar reopen: %v", filepath.Base(p), err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Fatalf("%s permissions after loose-sidecar reopen = %#o, want 0600", filepath.Base(p), got)
			}
		}
	}
}

func TestSQLiteOpenDB_PragmasApplyPerConnectionAndCascadeDeletes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}

	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if db.Path() == "" {
		t.Fatal("Path() returned empty string")
	}

	checkPragmas := func(label string, q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, wantQueryOnly int) {
		t.Helper()
		var journalMode string
		if err := q.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
			t.Fatalf("%s PRAGMA journal_mode: %v", label, err)
		}
		if !strings.EqualFold(journalMode, "wal") {
			t.Fatalf("%s PRAGMA journal_mode = %q, want wal", label, journalMode)
		}

		var fk int
		if err := q.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatalf("%s PRAGMA foreign_keys: %v", label, err)
		}
		if fk != 1 {
			t.Fatalf("%s PRAGMA foreign_keys = %d, want 1", label, fk)
		}

		var busyTimeout int
		if err := q.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
			t.Fatalf("%s PRAGMA busy_timeout: %v", label, err)
		}
		if busyTimeout != 10000 {
			t.Fatalf("%s PRAGMA busy_timeout = %d, want 10000", label, busyTimeout)
		}

		var synchronous int
		if err := q.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil {
			t.Fatalf("%s PRAGMA synchronous: %v", label, err)
		}
		if synchronous != 1 {
			t.Fatalf("%s PRAGMA synchronous = %d, want 1 (NORMAL)", label, synchronous)
		}

		var tempStore int
		if err := q.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&tempStore); err != nil {
			t.Fatalf("%s PRAGMA temp_store: %v", label, err)
		}
		if tempStore != 2 {
			t.Fatalf("%s PRAGMA temp_store = %d, want 2 (MEMORY)", label, tempStore)
		}

		var queryOnly int
		if err := q.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil {
			t.Fatalf("%s PRAGMA query_only: %v", label, err)
		}
		if queryOnly != wantQueryOnly {
			t.Fatalf("%s PRAGMA query_only = %d, want %d", label, queryOnly, wantQueryOnly)
		}
	}

	checkPragmas("writeDB", db.WriteDB(), 0)

	// Hold 4 concurrent connections on ReadDB() simultaneously so every physical pool connection is verified.
	const numReadConns = 4
	conns := make([]*sql.Conn, 0, numReadConns)
	for i := 0; i < numReadConns; i++ {
		c, err := db.ReadDB().Conn(ctx)
		if err != nil {
			t.Fatalf("ReadDB().Conn(%d): %v", i, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		checkPragmas("readDB_conn", c, 1)
		if _, err := c.ExecContext(ctx, `INSERT INTO projects (id, name) VALUES (?, 'read-only-fail')`, uuid.NewString()); err == nil {
			t.Fatalf("readDB conn %d allowed INSERT despite PRAGMA query_only=1", i)
		}
		_ = c.Close()
	}

	// Insert full parent->child hierarchy and verify ON DELETE CASCADE across every table.
	projID := uuid.NewString()
	schedID := uuid.NewString()
	jobID := uuid.NewString()
	stepID := uuid.NewString()
	auditID := uuid.NewString()
	pageID := "page-cascade-1"
	issueID := "issue-cascade-1"
	lhID := "lh-cascade-1"
	credID := uuid.NewString()
	compID := uuid.NewString()
	keyPageID := uuid.NewString()
	logID := uuid.NewString()
	now := sqlite.FormatTime(time.Now().UTC().Add(time.Hour))

	stmts := []struct {
		name string
		sql  string
		args []any
	}{
		{"projects", `INSERT INTO projects (id, name, domain) VALUES (?, 'Cascade Project', 'cascade.example.com')`, []any{projID}},
		{"data_refresh_claims", `INSERT INTO data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at) VALUES (?, ?, ?, ?)`, []any{"claim:" + projID, projID, uuid.NewString(), now}},
		{"schedules", `INSERT INTO schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at) VALUES (?, ?, 'sched-1', 'maintenance_prune', 'interval', 3600, ?)`, []any{schedID, projID, now}},
		{"jobs", `INSERT INTO jobs (id, project_id, schedule_id, job_type, status) VALUES (?, ?, ?, 'site_audit', 'queued')`, []any{jobID, projID, schedID}},
		{"job_steps", `INSERT INTO job_steps (id, job_id, step_key) VALUES (?, ?, 'step-1')`, []any{stepID, jobID}},
		{"project_context_sections", `INSERT INTO project_context_sections (project_id, key, content, updated_by) VALUES (?, 'business_overview', 'Overview', 'user')`, []any{projID}},
		{"project_competitors", `INSERT INTO project_competitors (id, project_id, domain, updated_by) VALUES (?, ?, 'rival.example.com', 'user')`, []any{compID, projID}},
		{"project_key_pages", `INSERT INTO project_key_pages (id, project_id, url, updated_by) VALUES (?, ?, 'https://cascade.example.com/pricing', 'user')`, []any{keyPageID, projID}},
		{"project_research_log", `INSERT INTO project_research_log (id, project_id, summary, created_by) VALUES (?, ?, 'Research entry', 'user')`, []any{logID, projID}},
		{"audits", `INSERT INTO audits (id, project_id, job_id, start_url) VALUES (?, ?, ?, 'https://cascade.example.com/')`, []any{auditID, projID, jobID}},
		{"audit_frontier", `INSERT INTO audit_frontier (audit_id, url, source) VALUES (?, 'https://cascade.example.com/', 'link')`, []any{auditID}},
		{"audit_pages", `INSERT INTO audit_pages (id, audit_id, url) VALUES (?, ?, 'https://cascade.example.com/')`, []any{pageID, auditID}},
		{"audit_page_links", `INSERT INTO audit_page_links (audit_id, page_id, url, targets_json) VALUES (?, ?, 'https://cascade.example.com/', '[]')`, []any{auditID, pageID}},
		{"audit_issues", `INSERT INTO audit_issues (id, audit_id, page_id, page_url, issue_type) VALUES (?, ?, ?, 'https://cascade.example.com/', 'missing-title')`, []any{issueID, auditID, pageID}},
		{"audit_lighthouse_results", `INSERT INTO audit_lighthouse_results (id, audit_id, page_id, strategy) VALUES (?, ?, ?, 'mobile')`, []any{lhID, auditID, pageID}},
		{"crawler_credentials", `INSERT INTO crawler_credentials (id, project_id, host, secret_payload_enc) VALUES (?, ?, 'cascade.example.com', 'enc:v1:test')`, []any{credID, projID}},
	}
	for _, st := range stmts {
		if _, err := db.WriteDB().ExecContext(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("insert %s: %v", st.name, err)
		}
	}

	// Verify ON DELETE SET NULL on schedules->jobs.schedule_id and jobs->audits.job_id before testing CASCADE.
	setNullProjID := uuid.NewString()
	setNullSchedID := uuid.NewString()
	setNullJobID := uuid.NewString()
	setNullAuditID := uuid.NewString()
	for _, st := range []struct {
		name string
		sql  string
		args []any
	}{
		{"setnull_project", `INSERT INTO projects (id, name) VALUES (?, 'SetNull Project')`, []any{setNullProjID}},
		{"setnull_schedule", `INSERT INTO schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at) VALUES (?, ?, 'sn-sched', 'site_audit', 'interval', 3600, ?)`, []any{setNullSchedID, setNullProjID, now}},
		{"setnull_job", `INSERT INTO jobs (id, project_id, schedule_id, job_type, status) VALUES (?, ?, ?, 'site_audit', 'queued')`, []any{setNullJobID, setNullProjID, setNullSchedID}},
		{"setnull_audit", `INSERT INTO audits (id, project_id, job_id, start_url) VALUES (?, ?, ?, 'https://setnull.example.com/')`, []any{setNullAuditID, setNullProjID, setNullJobID}},
	} {
		if _, err := db.WriteDB().ExecContext(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("insert %s: %v", st.name, err)
		}
	}
	if _, err := db.WriteDB().ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, setNullSchedID); err != nil {
		t.Fatalf("delete setnull schedule: %v", err)
	}
	var gotSchedID sql.NullString
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT schedule_id FROM jobs WHERE id = ?`, setNullJobID).Scan(&gotSchedID); err != nil {
		t.Fatalf("query job after schedule delete: %v", err)
	}
	if gotSchedID.Valid {
		t.Fatalf("jobs.schedule_id = %q after schedule delete, want NULL", gotSchedID.String)
	}
	if _, err := db.WriteDB().ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, setNullJobID); err != nil {
		t.Fatalf("delete setnull job: %v", err)
	}
	var gotJobID sql.NullString
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT job_id FROM audits WHERE id = ?`, setNullAuditID).Scan(&gotJobID); err != nil {
		t.Fatalf("query audit after job delete: %v", err)
	}
	if gotJobID.Valid {
		t.Fatalf("audits.job_id = %q after job delete, want NULL", gotJobID.String)
	}

	if _, err := db.WriteDB().ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, projID); err != nil {
		t.Fatalf("delete project: %v", err)
	}

	childCounts := []struct {
		name  string
		query string
		arg   any
	}{
		{"data_refresh_claims", `SELECT COUNT(*) FROM data_refresh_claims WHERE project_id = ?`, projID},
		{"schedules", `SELECT COUNT(*) FROM schedules WHERE project_id = ?`, projID},
		{"jobs", `SELECT COUNT(*) FROM jobs WHERE project_id = ?`, projID},
		{"job_steps", `SELECT COUNT(*) FROM job_steps WHERE job_id = ?`, jobID},
		{"project_context_sections", `SELECT COUNT(*) FROM project_context_sections WHERE project_id = ?`, projID},
		{"project_competitors", `SELECT COUNT(*) FROM project_competitors WHERE project_id = ?`, projID},
		{"project_key_pages", `SELECT COUNT(*) FROM project_key_pages WHERE project_id = ?`, projID},
		{"project_research_log", `SELECT COUNT(*) FROM project_research_log WHERE project_id = ?`, projID},
		{"audits", `SELECT COUNT(*) FROM audits WHERE project_id = ?`, projID},
		{"audit_frontier", `SELECT COUNT(*) FROM audit_frontier WHERE audit_id = ?`, auditID},
		{"audit_pages", `SELECT COUNT(*) FROM audit_pages WHERE audit_id = ?`, auditID},
		{"audit_page_links", `SELECT COUNT(*) FROM audit_page_links WHERE audit_id = ?`, auditID},
		{"audit_issues", `SELECT COUNT(*) FROM audit_issues WHERE audit_id = ?`, auditID},
		{"audit_lighthouse_results", `SELECT COUNT(*) FROM audit_lighthouse_results WHERE audit_id = ?`, auditID},
		{"crawler_credentials", `SELECT COUNT(*) FROM crawler_credentials WHERE project_id = ?`, projID},
	}
	for _, cc := range childCounts {
		var count int
		if err := db.ReadDB().QueryRowContext(ctx, cc.query, cc.arg).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", cc.name, err)
		}
		if count != 0 {
			t.Fatalf("expected 0 remaining rows in %s after project delete, got %d", cc.name, count)
		}
	}
}

func TestSQLiteMigrations_UpDownUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)

	if err := sqlite.MigrateDownTo(ctx, dbPath, -1); err == nil {
		t.Fatal("MigrateDownTo(-1) succeeded unexpectedly")
	}

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("initial MigrateUp: %v", err)
	}
	// Idempotency check.
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("second MigrateUp: %v", err)
	}

	if err := sqlite.MigrateDownTo(ctx, dbPath, 0); err != nil {
		t.Fatalf("MigrateDownTo(0): %v", err)
	}

	// Verify all product tables are dropped after MigrateDownTo(0).
	dbAfterDown, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB after down: %v", err)
	}
	var remainingTables int
	if err := dbAfterDown.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name <> 'goose_db_version' AND name NOT LIKE 'sqlite_%'
	`).Scan(&remainingTables); err != nil {
		_ = dbAfterDown.Close()
		t.Fatalf("count tables after down: %v", err)
	}
	_ = dbAfterDown.Close()
	if remainingTables != 0 {
		t.Fatalf("expected 0 product tables after MigrateDownTo(0), got %d", remainingTables)
	}

	// Re-apply all migrations.
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("re-apply MigrateUp: %v", err)
	}

	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB after re-apply: %v", err)
	}
	defer func() { _ = db.Close() }()

	var schemaVersion int
	var initializedAt string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT schema_version, initialized_at FROM lab_schema_meta WHERE id = 1`).Scan(&schemaVersion, &initializedAt); err != nil {
		t.Fatalf("query lab_schema_meta: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("lab_schema_meta.schema_version = %d, want 2", schemaVersion)
	}
	if len(initializedAt) != 30 {
		t.Fatalf("lab_schema_meta.initialized_at = %q (len %d), want 30-char fixed-width UTC timestamp", initializedAt, len(initializedAt))
	}
	if _, err := sqlite.ParseTime(initializedAt); err != nil {
		t.Fatalf("ParseTime(initialized_at=%q): %v", initializedAt, err)
	}

	var schedID, jobType, cronExpr, nextRunAt string
	var enabled int
	if err := db.ReadDB().QueryRowContext(ctx, `
		SELECT id, job_type, cron_expr, enabled, next_run_at
		FROM schedules
		WHERE name = 'system_daily_maintenance' AND project_id IS NULL
	`).Scan(&schedID, &jobType, &cronExpr, &enabled, &nextRunAt); err != nil {
		t.Fatalf("query system_daily_maintenance seed: %v", err)
	}
	if schedID != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("seed schedule id = %q, want 00000000-0000-4000-8000-000000000001", schedID)
	}
	if jobType != "maintenance_prune" || cronExpr != "0 3 * * *" || enabled != 1 {
		t.Fatalf("unexpected seed row: job_type=%q cron_expr=%q enabled=%d", jobType, cronExpr, enabled)
	}
	if len(nextRunAt) != 30 || !strings.HasSuffix(nextRunAt, "T03:00:00.000000000Z") {
		t.Fatalf("seed next_run_at = %q, want 30-char fixed-width UTC ending in T03:00:00.000000000Z", nextRunAt)
	}
	if _, err := sqlite.ParseTime(nextRunAt); err != nil {
		t.Fatalf("ParseTime(next_run_at=%q): %v", nextRunAt, err)
	}
}

func TestSQLiteMigrations_CheckConstraintsMatchPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	assertMappedErr := func(name string, wantSentinel error, query string, args ...any) {
		t.Helper()
		_, err := db.WriteDB().ExecContext(ctx, query, args...)
		if err == nil {
			t.Fatalf("case %q succeeded unexpectedly; want %v", name, wantSentinel)
		}
		mapped := sqlite.MapError(err, "missing parent")
		if !errors.Is(mapped, wantSentinel) {
			t.Fatalf("case %q: MapError(%v) = %v, want %v", name, err, mapped, wantSentinel)
		}
	}

	// 1. default_country validation.
	for _, badCountry := range []string{"us", "USA", "12", "U1", ""} {
		assertMappedErr(
			"bad default_country "+badCountry,
			domain.ErrValidation,
			`INSERT INTO projects (id, name, default_country) VALUES (?, 'Bad Country', ?)`,
			uuid.NewString(), badCountry,
		)
	}

	// Valid project seed.
	projID := uuid.NewString()
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO projects (id, name, default_country) VALUES (?, 'Valid Project', 'US')`, projID); err != nil {
		t.Fatalf("insert valid project: %v", err)
	}

	// 2. project_context_sections custom: key regex parity.
	invalidKeys := []string{
		"custom:",
		"custom:-a",
		"custom:a-",
		"custom:a--b",
		"custom:A",
		"custom:aB",
		"custom:a_b",
		"custom:a b",
		"not_canonical",
		"custom:" + strings.Repeat("a", 61), // len 68 > 67
	}
	for _, k := range invalidKeys {
		assertMappedErr(
			"invalid context key "+k,
			domain.ErrValidation,
			`INSERT INTO project_context_sections (project_id, key, content, updated_by) VALUES (?, ?, 'body', 'user')`,
			projID, k,
		)
	}

	validKeys := []string{
		"business_overview",
		"custom:a",
		"custom:seo-plan-2026",
		"custom:" + strings.Repeat("a", 60), // exact len 67
	}
	for _, k := range validKeys {
		if _, err := db.WriteDB().ExecContext(ctx,
			`INSERT INTO project_context_sections (project_id, key, content, updated_by) VALUES (?, ?, 'valid content', 'user')`,
			projID, k,
		); err != nil {
			t.Fatalf("valid context key %q failed: %v", k, err)
		}
	}

	// 3. json_valid checks.
	assertMappedErr(
		"jobs invalid payload_json",
		domain.ErrValidation,
		`INSERT INTO jobs (id, project_id, job_type, payload_json) VALUES (?, ?, 'site_audit', '{bad')`,
		uuid.NewString(), projID,
	)
	assertMappedErr(
		"audits invalid config_json",
		domain.ErrValidation,
		`INSERT INTO audits (id, project_id, start_url, config_json) VALUES (?, ?, 'https://example.com/', '{bad')`,
		uuid.NewString(), projID,
	)

	// 4. projects_one_active_default_idx partial unique index.
	firstDefaultID := uuid.NewString()
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO projects (id, name, domain, archived_at) VALUES (?, 'Default', NULL, NULL)`, firstDefaultID); err != nil {
		t.Fatalf("insert first active default project: %v", err)
	}
	assertMappedErr(
		"duplicate active default project",
		domain.ErrConflict,
		`INSERT INTO projects (id, name, domain, archived_at) VALUES (?, 'Default', NULL, NULL)`,
		uuid.NewString(),
	)
	// Archived default project does not collide with active default project.
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO projects (id, name, domain, archived_at) VALUES (?, 'Default', NULL, ?)`, uuid.NewString(), sqlite.FormatTime(time.Now().UTC())); err != nil {
		t.Fatalf("insert archived default project should succeed: %v", err)
	}

	// 5. Additional CHECKs + FK + PK/UNIQUE + NOT NULL error mapping checks.
	jobID := uuid.NewString()
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO jobs (id, project_id, job_type, status) VALUES (?, ?, 'site_audit', 'queued')`, jobID, projID); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	assertMappedErr(
		"jobs running without lease_owner",
		domain.ErrValidation,
		`INSERT INTO jobs (id, job_type, status, lease_owner, lease_expires_at) VALUES (?, 't', 'running', NULL, ?)`,
		uuid.NewString(), sqlite.FormatTime(time.Now().UTC().Add(time.Minute)),
	)
	assertMappedErr(
		"jobs sleeping without next_poll_at",
		domain.ErrValidation,
		`INSERT INTO jobs (id, job_type, status, next_poll_at) VALUES (?, 't', 'sleeping', NULL)`,
		uuid.NewString(),
	)
	assertMappedErr(
		"jobs completed without finished_at",
		domain.ErrValidation,
		`INSERT INTO jobs (id, job_type, status, finished_at) VALUES (?, 't', 'completed', NULL)`,
		uuid.NewString(),
	)
	assertMappedErr(
		"job_steps paid_submission with max_retries=1",
		domain.ErrValidation,
		`INSERT INTO job_steps (id, job_id, step_key, step_kind, max_retries) VALUES (?, ?, 'paid-bad', 'paid_submission', 1)`,
		uuid.NewString(), jobID,
	)
	assertMappedErr(
		"project_key_pages invalid role",
		domain.ErrValidation,
		`INSERT INTO project_key_pages (id, project_id, url, role, updated_by) VALUES (?, ?, 'https://example.com/bad', 'invalid_role', 'user')`,
		uuid.NewString(), projID,
	)
	assertMappedErr(
		"project_context_sections content length 4001",
		domain.ErrValidation,
		`INSERT INTO project_context_sections (project_id, key, content, updated_by) VALUES (?, 'current_goal', ?, 'user')`,
		projID, strings.Repeat("a", 4001),
	)
	assertMappedErr(
		"crawler_credentials invalid provider",
		domain.ErrValidation,
		`INSERT INTO crawler_credentials (id, project_id, host, provider, secret_payload_enc) VALUES (?, ?, 'example.com', 'basic', 'enc:v1:abc')`,
		uuid.NewString(), projID,
	)
	// schedules.last_job_id enforces 36-char lowercase UUID format when non-NULL.
	schedNextRun := sqlite.FormatTime(time.Now().UTC().Add(time.Hour))
	for _, badLastJobID := range []string{"not-a-uuid", "", "00000000-0000-4000-8000-0000000000AA"} {
		assertMappedErr(
			"schedules invalid last_job_id "+badLastJobID,
			domain.ErrValidation,
			`INSERT INTO schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at, last_job_id) VALUES (?, ?, 'bad-last-job', 'site_audit', 'interval', 3600, ?, ?)`,
			uuid.NewString(), projID, schedNextRun, badLastJobID,
		)
	}
	if _, err := db.WriteDB().ExecContext(ctx,
		`INSERT INTO schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at, last_job_id) VALUES (?, ?, 'null-last-job', 'site_audit', 'interval', 3600, ?, NULL)`,
		uuid.NewString(), projID, schedNextRun,
	); err != nil {
		t.Fatalf("insert schedule with NULL last_job_id failed: %v", err)
	}
	if _, err := db.WriteDB().ExecContext(ctx,
		`INSERT INTO schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at, last_job_id) VALUES (?, ?, 'valid-last-job', 'site_audit', 'interval', 3600, ?, ?)`,
		uuid.NewString(), projID, schedNextRun, uuid.NewString(),
	); err != nil {
		t.Fatalf("insert schedule with valid UUID last_job_id failed: %v", err)
	}
	// Foreign key violation maps to ErrNotFound.
	assertMappedErr(
		"fk violation maps to ErrNotFound",
		domain.ErrNotFound,
		`INSERT INTO audits (id, project_id, start_url) VALUES (?, ?, 'https://example.com/')`,
		uuid.NewString(), uuid.NewString(),
	)
	// Primary key violation maps to ErrConflict.
	assertMappedErr(
		"pk violation maps to ErrConflict",
		domain.ErrConflict,
		`INSERT INTO projects (id, name) VALUES (?, 'Dup PK')`,
		projID,
	)
	// NOT NULL violation (1299) maps to ErrDatabase.
	assertMappedErr(
		"not null violation maps to ErrDatabase",
		domain.ErrDatabase,
		`INSERT INTO crawler_credentials (id, project_id, host, provider) VALUES (?, ?, 'notnull.example.com', 'cookie')`,
		uuid.NewString(), projID,
	)
	// sql.ErrNoRows maps to ErrNotFound.
	if err := sqlite.MapError(sql.ErrNoRows, "project not found"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("MapError(sql.ErrNoRows) = %v, want ErrNotFound", err)
	}
	if err := sqlite.MapError(nil, "unused"); err != nil {
		t.Fatalf("MapError(nil) = %v, want nil", err)
	}
}

func TestJobsStore_PruneExpiredRecords_RollsBackAndReportsZeroOnFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	projID := uuid.NewString()
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO projects (id, name) VALUES (?, 'Prune Rollback Project')`, projID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := db.WriteDB().ExecContext(ctx,
			`INSERT INTO project_research_log (id, project_id, entry_date, summary, created_by) VALUES (?, ?, '2020-01-01', 'stale log', 'user')`,
			uuid.NewString(), projID,
		); err != nil {
			t.Fatalf("insert stale log %d: %v", i, err)
		}
	}
	expiredAt := sqlite.FormatTime(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if _, err := db.WriteDB().ExecContext(ctx,
		`INSERT INTO data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at) VALUES ('stale-claim', ?, ?, ?)`,
		projID, uuid.NewString(), expiredAt,
	); err != nil {
		t.Fatalf("insert stale claim: %v", err)
	}

	// Force the second DELETE in PruneExpiredRecords to fail after the first DELETE succeeds.
	if _, err := db.WriteDB().ExecContext(ctx, `
		CREATE TRIGGER fail_claim_delete
		BEFORE DELETE ON data_refresh_claims
		BEGIN
			SELECT RAISE(ABORT, 'injected claim delete failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	store := sqlite.NewJobsStore(db)
	logsPruned, claimsPruned, err := store.PruneExpiredRecords(ctx, "2026-01-01", time.Now().UTC())
	if err == nil {
		t.Fatal("expected PruneExpiredRecords to fail when second DELETE aborts, got nil")
	}
	if logsPruned != 0 || claimsPruned != 0 {
		t.Fatalf("PruneExpiredRecords on rollback returned (%d, %d), want (0, 0)", logsPruned, claimsPruned)
	}

	var remainingLogs int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM project_research_log WHERE project_id = ?`, projID).Scan(&remainingLogs); err != nil {
		t.Fatalf("count project_research_log: %v", err)
	}
	if remainingLogs != 2 {
		t.Fatalf("project_research_log count after rolled-back prune = %d, want 2", remainingLogs)
	}
}

func TestJobsStore_TryAcquireSystemLock_ClearsStaleProjectIDOnConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	db, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer func() { _ = db.Close() }()

	projID := uuid.NewString()
	if _, err := db.WriteDB().ExecContext(ctx, `INSERT INTO projects (id, name) VALUES (?, 'Stale Claim Project')`, projID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	const lockKey = "system:jobs:test-conflict-lock"
	expiredAt := sqlite.FormatTime(time.Now().UTC().Add(-time.Hour))
	if _, err := db.WriteDB().ExecContext(ctx,
		`INSERT INTO data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at) VALUES (?, ?, ?, ?)`,
		lockKey, projID, uuid.NewString(), expiredAt,
	); err != nil {
		t.Fatalf("insert expired project-scoped claim: %v", err)
	}

	store := sqlite.NewJobsStore(db)
	token, acquired, err := sqlite.TryAcquireSystemLockForTest(ctx, store, lockKey)
	if err != nil {
		t.Fatalf("tryAcquireSystemLock failed: %v", err)
	}
	if !acquired || token == uuid.Nil {
		t.Fatalf("tryAcquireSystemLock = (token=%s, acquired=%v), want acquired with non-nil token", token, acquired)
	}

	var gotProjID sql.NullString
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT project_id FROM data_refresh_claims WHERE claim_key = ?`, lockKey).Scan(&gotProjID); err != nil {
		t.Fatalf("query lock row: %v", err)
	}
	if gotProjID.Valid {
		t.Fatalf("system lock project_id = %q after conflict takeover, want NULL", gotProjID.String)
	}

	// Deleting the former project must not cascade-delete the active system lock.
	if _, err := db.WriteDB().ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, projID); err != nil {
		t.Fatalf("delete former project: %v", err)
	}
	var lockCount int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM data_refresh_claims WHERE claim_key = ?`, lockKey).Scan(&lockCount); err != nil {
		t.Fatalf("count lock row after project delete: %v", err)
	}
	if lockCount != 1 {
		t.Fatalf("system lock count after deleting former project = %d, want 1", lockCount)
	}
}
