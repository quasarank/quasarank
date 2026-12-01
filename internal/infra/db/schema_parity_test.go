package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/migrations"
)

type columnInfo struct {
	Name       string
	NotNull    bool
	HasDefault bool
}

type tableSchema struct {
	Columns      []columnInfo
	PrimaryKey   []string
	ForeignKeys  []string
	UniqueTuples []string
}

func TestSchemaParity_PostgresAndSQLite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Migrate PostgreSQL *_test DB behind the shared advisory lock.
	pgDSN := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, pgDSN)
	if err := postgres.MigrateUp(ctx, pgDSN); err != nil {
		t.Fatalf("postgres.MigrateUp: %v", err)
	}
	pgPool, err := postgres.OpenPool(ctx, pgDSN, 2)
	if err != nil {
		t.Fatalf("postgres.OpenPool: %v", err)
	}
	defer pgPool.Close()

	// 2. Migrate a fresh file-backed SQLite DB.
	sqlitePath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, sqlitePath); err != nil {
		t.Fatalf("sqlite.MigrateUp: %v", err)
	}
	sqDB, err := sqlite.OpenDB(ctx, sqlitePath, 2)
	if err != nil {
		t.Fatalf("sqlite.OpenDB: %v", err)
	}
	defer func() { _ = sqDB.Close() }()

	pgTables, err := introspectPostgres(ctx, pgPool)
	if err != nil {
		t.Fatalf("introspectPostgres: %v", err)
	}
	sqTables, err := introspectSQLite(ctx, sqDB.ReadDB())
	if err != nil {
		t.Fatalf("introspectSQLite: %v", err)
	}

	// Invariant 1: exact table set equality.
	pgNames := sortedKeys(pgTables)
	sqNames := sortedKeys(sqTables)
	if !reflect.DeepEqual(pgNames, sqNames) {
		t.Fatalf("table set mismatch:\n  postgres: %v\n  sqlite:   %v", pgNames, sqNames)
	}
	if len(pgNames) == 0 {
		t.Fatal("no tables discovered in migrated schemas")
	}

	for _, table := range pgNames {
		t.Run(table, func(t *testing.T) {
			pg := pgTables[table]
			sq := sqTables[table]

			// Invariant 2: columns (name, notNull, hasDefault).
			if !reflect.DeepEqual(pg.Columns, sq.Columns) {
				t.Errorf("columns mismatch on %s:\n  postgres: %+v\n  sqlite:   %+v", table, pg.Columns, sq.Columns)
			}

			// Invariant 3 & 5: primary key and unique constraint/index parity.
			if table == "audit_frontier" {
				// D5 + Ruling R3: Postgres uses PK(audit_id, url) + seq BIGSERIAL;
				// SQLite uses seq INTEGER PRIMARY KEY AUTOINCREMENT + UNIQUE(audit_id, url) on NOT NULL columns.
				wantPGPK := []string{"audit_id", "url"}
				wantSQPK := []string{"seq"}
				if !reflect.DeepEqual(pg.PrimaryKey, wantPGPK) {
					t.Errorf("audit_frontier postgres PK = %v, want %v", pg.PrimaryKey, wantPGPK)
				}
				if !reflect.DeepEqual(sq.PrimaryKey, wantSQPK) {
					t.Errorf("audit_frontier sqlite PK = %v, want %v", sq.PrimaryKey, wantSQPK)
				}
				if !slices.Contains(sq.UniqueTuples, "audit_id,url") {
					t.Errorf("audit_frontier sqlite unique tuples = %v, want non-partial unique tuple audit_id,url", sq.UniqueTuples)
				}
				// Verify any additional unique tuples beyond the surrogate UNIQUE(audit_id, url) match Postgres.
				sqFiltered := make([]string, 0, len(sq.UniqueTuples))
				for _, u := range sq.UniqueTuples {
					if u != "audit_id,url" {
						sqFiltered = append(sqFiltered, u)
					}
				}
				if !reflect.DeepEqual(pg.UniqueTuples, sqFiltered) {
					t.Errorf("audit_frontier extra unique tuples mismatch:\n  postgres: %v\n  sqlite:   %v", pg.UniqueTuples, sqFiltered)
				}
			} else {
				if !reflect.DeepEqual(pg.PrimaryKey, sq.PrimaryKey) {
					t.Errorf("primary key mismatch on %s:\n  postgres: %v\n  sqlite:   %v", table, pg.PrimaryKey, sq.PrimaryKey)
				}
				if !reflect.DeepEqual(pg.UniqueTuples, sq.UniqueTuples) {
					t.Errorf("unique tuples mismatch on %s:\n  postgres: %v\n  sqlite:   %v", table, pg.UniqueTuples, sq.UniqueTuples)
				}
			}

			// Invariant 4: foreign keys (including ON DELETE action).
			if !reflect.DeepEqual(pg.ForeignKeys, sq.ForeignKeys) {
				t.Errorf("foreign keys mismatch on %s:\n  postgres: %v\n  sqlite:   %v", table, pg.ForeignKeys, sq.ForeignKeys)
			}
		})
	}
}

func introspectPostgres(ctx context.Context, pool *pgxpool.Pool) (map[string]tableSchema, error) {
	rows, err := pool.Query(ctx, `
		SELECT table_name
		FROM information_schema.tables
		WHERE table_schema = 'public'
		  AND table_type = 'BASE TABLE'
		  AND table_name <> 'goose_db_version'
		ORDER BY table_name
	`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make(map[string]tableSchema, len(names))
	for _, table := range names {
		var ts tableSchema

		// Columns.
		colRows, err := pool.Query(ctx, `
			SELECT column_name,
			       (is_nullable = 'NO') AS not_null,
			       COALESCE(column_default, '') AS col_default
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1
			ORDER BY column_name
		`, table)
		if err != nil {
			return nil, fmt.Errorf("pg columns %s: %w", table, err)
		}
		for colRows.Next() {
			var name, colDefault string
			var notNull bool
			if err := colRows.Scan(&name, &notNull, &colDefault); err != nil {
				colRows.Close()
				return nil, err
			}
			hasDefault := colDefault != ""
			// Explicit parity exception: Postgres uses DEFAULT gen_random_uuid() on UUID id columns,
			// whereas Go generates UUIDs explicitly for both Postgres and SQLite.
			if name == "id" && strings.Contains(strings.ToLower(colDefault), "gen_random_uuid()") {
				hasDefault = false
			}
			ts.Columns = append(ts.Columns, columnInfo{
				Name:       name,
				NotNull:    notNull,
				HasDefault: hasDefault,
			})
		}
		if err := colRows.Err(); err != nil {
			colRows.Close()
			return nil, err
		}
		colRows.Close()

		// Primary key columns.
		pkRows, err := pool.Query(ctx, `
			SELECT a.attname
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY(i.indkey)
			WHERE n.nspname = 'public' AND c.relname = $1 AND i.indisprimary
			ORDER BY a.attname
		`, table)
		if err != nil {
			return nil, fmt.Errorf("pg pk %s: %w", table, err)
		}
		for pkRows.Next() {
			var col string
			if err := pkRows.Scan(&col); err != nil {
				pkRows.Close()
				return nil, err
			}
			ts.PrimaryKey = append(ts.PrimaryKey, col)
		}
		if err := pkRows.Err(); err != nil {
			pkRows.Close()
			return nil, err
		}
		pkRows.Close()

		// Foreign keys.
		fkRows, err := pool.Query(ctx, `
			SELECT
				ARRAY(
					SELECT a.attname
					FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum
					ORDER BY k.ord
				) AS cols,
				ref_cls.relname AS ref_table,
				ARRAY(
					SELECT a.attname
					FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, ord)
					JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum
					ORDER BY k.ord
				) AS ref_cols,
				CASE con.confdeltype
					WHEN 'a' THEN 'NO ACTION'
					WHEN 'r' THEN 'RESTRICT'
					WHEN 'c' THEN 'CASCADE'
					WHEN 'n' THEN 'SET NULL'
					WHEN 'd' THEN 'SET DEFAULT'
					ELSE con.confdeltype::text
				END AS on_delete
			FROM pg_constraint con
			JOIN pg_class cls ON cls.oid = con.conrelid
			JOIN pg_namespace ns ON ns.oid = cls.relnamespace
			JOIN pg_class ref_cls ON ref_cls.oid = con.confrelid
			WHERE ns.nspname = 'public'
			  AND cls.relname = $1
			  AND con.contype = 'f'
		`, table)
		if err != nil {
			return nil, fmt.Errorf("pg fk %s: %w", table, err)
		}
		for fkRows.Next() {
			var cols, refCols []string
			var refTable, onDelete string
			if err := fkRows.Scan(&cols, &refTable, &refCols, &onDelete); err != nil {
				fkRows.Close()
				return nil, err
			}
			tuple := fmt.Sprintf("%s->%s.%s onDelete=%s",
				strings.Join(cols, ","), refTable, strings.Join(refCols, ","), strings.ToUpper(onDelete))
			ts.ForeignKeys = append(ts.ForeignKeys, tuple)
		}
		if err := fkRows.Err(); err != nil {
			fkRows.Close()
			return nil, err
		}
		fkRows.Close()
		sort.Strings(ts.ForeignKeys)

		// Unique constraints & unique indexes (non-PK).
		uqRows, err := pool.Query(ctx, `
			SELECT
				ic.relname AS index_name,
				(i.indpred IS NOT NULL) AS is_partial,
				ARRAY(
					SELECT COALESCE(a.attname, '<expr>')
					FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
					LEFT JOIN pg_attribute a
					  ON a.attrelid = c.oid AND a.attnum = k.attnum AND k.attnum > 0
					WHERE k.ord <= i.indnkeyatts
					ORDER BY k.ord
				) AS cols
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_class ic ON ic.oid = i.indexrelid
			WHERE n.nspname = 'public'
			  AND c.relname = $1
			  AND i.indisunique
			  AND NOT i.indisprimary
			  AND i.indisvalid
		`, table)
		if err != nil {
			return nil, fmt.Errorf("pg unique %s: %w", table, err)
		}
		uqSet := make(map[string]struct{})
		for uqRows.Next() {
			var idxName string
			var isPartial bool
			var cols []string
			if err := uqRows.Scan(&idxName, &isPartial, &cols); err != nil {
				uqRows.Close()
				return nil, err
			}
			sort.Strings(cols)
			key := strings.Join(cols, ",")
			if isPartial {
				key += "|partial"
			}
			// Documented singleton partial unique index equivalence:
			// Postgres indexes constant expression ((1)) WHERE name = 'Default' AND domain IS NULL AND archived_at IS NULL;
			// SQLite indexes (name) with the identical WHERE predicate.
			if table == "projects" && idxName == "projects_one_active_default_idx" && key == "<expr>|partial" {
				key = "<singleton_default>|partial"
			}
			uqSet[key] = struct{}{}
		}
		if err := uqRows.Err(); err != nil {
			uqRows.Close()
			return nil, err
		}
		uqRows.Close()
		ts.UniqueTuples = sortedKeys(uqSet)

		out[table] = ts
	}
	return out, nil
}

func introspectSQLite(ctx context.Context, db *sql.DB) (map[string]tableSchema, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT name, COALESCE(sql, '')
		FROM sqlite_master
		WHERE type = 'table'
		  AND name <> 'goose_db_version'
		  AND name NOT LIKE 'sqlite_%'
		ORDER BY name
	`)
	if err != nil {
		return nil, err
	}
	tableDDL := make(map[string]string)
	var names []string
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
		tableDDL[name] = ddl
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make(map[string]tableSchema, len(names))
	pkByTable := make(map[string][]string, len(names))
	for _, table := range names {
		var ts tableSchema

		// Columns & PK (collected for all tables first so shorthand FKs can resolve any parent PK).
		colRows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, table))
		if err != nil {
			return nil, fmt.Errorf("sqlite table_info %s: %w", table, err)
		}
		for colRows.Next() {
			var cid, notNullInt, pkInt int
			var name, colType string
			var dflt sql.NullString
			if err := colRows.Scan(&cid, &name, &colType, &notNullInt, &dflt, &pkInt); err != nil {
				colRows.Close()
				return nil, err
			}
			hasDefault := dflt.Valid
			// Ruling R3: audit_frontier.seq INTEGER PRIMARY KEY AUTOINCREMENT matches Postgres BIGSERIAL.
			if table == "audit_frontier" && name == "seq" && pkInt > 0 &&
				strings.Contains(strings.ToUpper(tableDDL[table]), "AUTOINCREMENT") {
				hasDefault = true
			}
			ts.Columns = append(ts.Columns, columnInfo{
				Name:       name,
				NotNull:    notNullInt != 0,
				HasDefault: hasDefault,
			})
			if pkInt > 0 {
				ts.PrimaryKey = append(ts.PrimaryKey, name)
			}
		}
		if err := colRows.Err(); err != nil {
			colRows.Close()
			return nil, err
		}
		colRows.Close()
		sort.Slice(ts.Columns, func(i, j int) bool { return ts.Columns[i].Name < ts.Columns[j].Name })
		sort.Strings(ts.PrimaryKey)

		out[table] = ts
		pkByTable[strings.ToLower(table)] = ts.PrimaryKey
	}

	for _, table := range names {
		ts := out[table]

		// Foreign keys.
		fkRows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA foreign_key_list("%s")`, table))
		if err != nil {
			return nil, fmt.Errorf("sqlite foreign_key_list %s: %w", table, err)
		}
		type fkBuilder struct {
			refTable string
			onDelete string
			cols     []string
			refCols  []string
		}
		fksByID := make(map[int]*fkBuilder)
		var fkOrder []int
		for fkRows.Next() {
			var id, seq int
			var refTable, fromCol, onUpdate, onDelete, match string
			var toCol sql.NullString
			if err := fkRows.Scan(&id, &seq, &refTable, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
				fkRows.Close()
				return nil, err
			}
			refCol := toCol.String
			if !toCol.Valid {
				pks := pkByTable[strings.ToLower(refTable)]
				if len(pks) != 1 {
					fkRows.Close()
					return nil, fmt.Errorf("sqlite table %q shorthand foreign key to %q: target has %d primary key columns, want 1", table, refTable, len(pks))
				}
				refCol = pks[0]
			}
			b, ok := fksByID[id]
			if !ok {
				b = &fkBuilder{refTable: refTable, onDelete: strings.ToUpper(onDelete)}
				fksByID[id] = b
				fkOrder = append(fkOrder, id)
			}
			b.cols = append(b.cols, fromCol)
			b.refCols = append(b.refCols, refCol)
		}
		if err := fkRows.Err(); err != nil {
			fkRows.Close()
			return nil, err
		}
		fkRows.Close()
		for _, id := range fkOrder {
			b := fksByID[id]
			tuple := fmt.Sprintf("%s->%s.%s onDelete=%s",
				strings.Join(b.cols, ","), b.refTable, strings.Join(b.refCols, ","), b.onDelete)
			ts.ForeignKeys = append(ts.ForeignKeys, tuple)
		}
		sort.Strings(ts.ForeignKeys)

		// Unique constraints & unique indexes (non-PK).
		idxRows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA index_list("%s")`, table))
		if err != nil {
			return nil, fmt.Errorf("sqlite index_list %s: %w", table, err)
		}
		type sqIdx struct {
			name    string
			partial bool
		}
		var uniqueIdxs []sqIdx
		for idxRows.Next() {
			var seq, uniqueInt, partialInt int
			var idxName, origin string
			if err := idxRows.Scan(&seq, &idxName, &uniqueInt, &origin, &partialInt); err != nil {
				idxRows.Close()
				return nil, err
			}
			if uniqueInt == 1 && origin != "pk" {
				uniqueIdxs = append(uniqueIdxs, sqIdx{name: idxName, partial: partialInt != 0})
			}
		}
		if err := idxRows.Err(); err != nil {
			idxRows.Close()
			return nil, err
		}
		idxRows.Close()

		uqSet := make(map[string]struct{})
		for _, idx := range uniqueIdxs {
			infoRows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA index_info("%s")`, idx.name))
			if err != nil {
				return nil, fmt.Errorf("sqlite index_info %s: %w", idx.name, err)
			}
			var cols []string
			for infoRows.Next() {
				var seqno, cid int
				var colName sql.NullString
				if err := infoRows.Scan(&seqno, &cid, &colName); err != nil {
					infoRows.Close()
					return nil, err
				}
				if cid == -2 || !colName.Valid {
					cols = append(cols, "<expr>")
				} else {
					cols = append(cols, colName.String)
				}
			}
			if err := infoRows.Err(); err != nil {
				infoRows.Close()
				return nil, err
			}
			infoRows.Close()
			sort.Strings(cols)
			key := strings.Join(cols, ",")
			if idx.partial {
				key += "|partial"
			}
			if table == "projects" && idx.name == "projects_one_active_default_idx" && key == "name|partial" {
				key = "<singleton_default>|partial"
			}
			uqSet[key] = struct{}{}
		}
		ts.UniqueTuples = sortedKeys(uqSet)

		out[table] = ts
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --- SQLite migration cascading-drop safety gate ---

const allowCascadingDropMarker = "-- quasarank: allow-cascading-drop"

type sqliteMigrationFile struct {
	name string
	sql  string
}

type affectedChild struct {
	table  string
	action string
}

type cascadingDropViolation struct {
	migration string
	table     string
	affected  []string
}

var (
	reDropTable   = regexp.MustCompile(`(?im)^\s*DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?[` + "`" + `"[]?(\w+)[` + "`" + `"\]]?`)
	reCopyTable   = regexp.MustCompile(`(?is)^CREATE\s+TABLE\s+[` + "`" + `"[]?(\w+)[` + "`" + `"\]]?\s+AS\s+SELECT\b[\s\S]*?\bFROM\s+[` + "`" + `"[]?(\w+)[` + "`" + `"\]]?`)
	reRenameTable = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+[` + "`" + `"[]?(\w+)[` + "`" + `"\]]?\s+RENAME\s+TO\s+[` + "`" + `"[]?(\w+)[` + "`" + `"\]]?`)
)

func TestSQLiteMigrations_NoUnsafeCascadingDrop(t *testing.T) {
	// 1. Scan all embedded migrations/sqlite/*.sql (-- +goose Up sections).
	entries, err := fs.ReadDir(migrations.SQLiteFS, ".")
	if err != nil {
		t.Fatalf("read migrations.SQLiteFS: %v", err)
	}
	var migs []sqliteMigrationFile
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		raw, err := fs.ReadFile(migrations.SQLiteFS, entry.Name())
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		migs = append(migs, sqliteMigrationFile{
			name: entry.Name(),
			sql:  extractGooseUp(string(raw)),
		})
	}
	sort.Slice(migs, func(i, j int) bool { return migs[i].name < migs[j].name })
	if len(migs) == 0 {
		t.Fatal("no SQLite migration files found in migrations.SQLiteFS")
	}

	violations, err := findUnsafeCascadingDrops(t, migs)
	if err != nil {
		t.Fatalf("findUnsafeCascadingDrops(embedded): %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("unsafe cascading DROP TABLE detected in embedded SQLite migrations: %+v", violations)
	}

	// 2. Detector self-tests on synthetic migrations (file-backed SQLite, never :memory:).
	const baseSchema = `
CREATE TABLE parent (id TEXT PRIMARY KEY NOT NULL, name TEXT);
CREATE TABLE child (id TEXT PRIMARY KEY NOT NULL, parent_id TEXT REFERENCES parent(id) ON DELETE CASCADE);
CREATE TABLE grandchild (id TEXT PRIMARY KEY NOT NULL, child_id TEXT REFERENCES child(id) ON DELETE CASCADE);
CREATE TABLE note (id TEXT PRIMARY KEY NOT NULL, parent_id TEXT REFERENCES parent(id) ON DELETE SET NULL);
`
	const plainRebuild = `
CREATE TABLE __new_parent (id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL);
INSERT INTO __new_parent SELECT id, coalesce(name, '') FROM parent;
DROP TABLE parent;
ALTER TABLE __new_parent RENAME TO parent;
`
	const safeRebuild = `
PRAGMA defer_foreign_keys = ON;
CREATE TABLE __keep_child AS SELECT * FROM child;
CREATE TABLE __keep_grandchild AS SELECT * FROM grandchild;
CREATE TABLE __keep_note AS SELECT * FROM note;
CREATE TABLE __new_parent (id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL);
INSERT INTO __new_parent SELECT id, coalesce(name, '') FROM parent;
DROP TABLE parent;
ALTER TABLE __new_parent RENAME TO parent;
INSERT OR REPLACE INTO child SELECT * FROM __keep_child;
INSERT OR REPLACE INTO grandchild SELECT * FROM __keep_grandchild;
UPDATE note SET parent_id = (SELECT parent_id FROM __keep_note k WHERE k.id = note.id);
DROP TABLE __keep_note;
DROP TABLE __keep_grandchild;
DROP TABLE __keep_child;
`
	const unsafeSetNullReplace = `
PRAGMA defer_foreign_keys = ON;
CREATE TABLE __keep_child AS SELECT * FROM child;
CREATE TABLE __keep_grandchild AS SELECT * FROM grandchild;
CREATE TABLE __keep_note AS SELECT * FROM note;
CREATE TABLE __new_parent (id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL);
INSERT INTO __new_parent SELECT id, coalesce(name, '') FROM parent;
DROP TABLE parent;
ALTER TABLE __new_parent RENAME TO parent;
INSERT OR REPLACE INTO child SELECT * FROM __keep_child;
INSERT OR REPLACE INTO grandchild SELECT * FROM __keep_grandchild;
INSERT OR REPLACE INTO note SELECT * FROM __keep_note;
`

	t.Run("rejects_plain_rebuild_with_cascading_children", func(t *testing.T) {
		got, err := findUnsafeCascadingDrops(t, []sqliteMigrationFile{
			{name: "00001_base.sql", sql: baseSchema},
			{name: "00002_rebuild.sql", sql: plainRebuild},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || got[0].table != "parent" {
			t.Fatalf("got violations %+v, want 1 violation on parent", got)
		}
		wantAffected := []string{"child", "grandchild", "note"}
		if !reflect.DeepEqual(got[0].affected, wantAffected) {
			t.Fatalf("affected = %v, want %v", got[0].affected, wantAffected)
		}
	})

	t.Run("rejects_set_null_child_restored_with_insert_or_replace", func(t *testing.T) {
		got, err := findUnsafeCascadingDrops(t, []sqliteMigrationFile{
			{name: "00001_base.sql", sql: baseSchema},
			{name: "00002_bad_restore.sql", sql: unsafeSetNullReplace},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || !reflect.DeepEqual(got[0].affected, []string{"note"}) {
			t.Fatalf("got violations %+v, want violation affecting [note]", got)
		}
	})

	t.Run("rejects_copy_made_after_drop", func(t *testing.T) {
		afterDrop := `
CREATE TABLE __new_parent (id TEXT PRIMARY KEY NOT NULL, name TEXT NOT NULL);
INSERT INTO __new_parent SELECT id, coalesce(name, '') FROM parent;
DROP TABLE parent;
CREATE TABLE __keep_child AS SELECT * FROM child;
CREATE TABLE __keep_grandchild AS SELECT * FROM grandchild;
CREATE TABLE __keep_note AS SELECT * FROM note;
ALTER TABLE __new_parent RENAME TO parent;
INSERT OR REPLACE INTO child SELECT * FROM __keep_child;
INSERT OR REPLACE INTO grandchild SELECT * FROM __keep_grandchild;
UPDATE note SET parent_id = (SELECT parent_id FROM __keep_note k WHERE k.id = note.id);
`
		got, err := findUnsafeCascadingDrops(t, []sqliteMigrationFile{
			{name: "00001_base.sql", sql: baseSchema},
			{name: "00002_copy_after_drop.sql", sql: afterDrop},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantAffected := []string{"child", "grandchild", "note"}
		if len(got) != 1 || !reflect.DeepEqual(got[0].affected, wantAffected) {
			t.Fatalf("got violations %+v, want violation affecting %v", got, wantAffected)
		}
	})

	t.Run("accepts_safe_copy_and_restore_rebuild", func(t *testing.T) {
		got, err := findUnsafeCascadingDrops(t, []sqliteMigrationFile{
			{name: "00001_base.sql", sql: baseSchema},
			{name: "00002_safe_rebuild.sql", sql: safeRebuild},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 violations for safe rebuild, got %+v", got)
		}
	})

	t.Run("handles_goose_statement_begin_trigger_blocks", func(t *testing.T) {
		const triggerMig = `
CREATE TABLE immutable_items (
	id TEXT PRIMARY KEY NOT NULL,
	text TEXT NOT NULL
);

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS immutable_items_text_trg
BEFORE UPDATE OF text ON immutable_items
FOR EACH ROW
WHEN NEW.text IS NOT OLD.text
BEGIN
	SELECT RAISE(ABORT, 'immutable_items.text is immutable; insert replacement row');
END;
-- +goose StatementEnd

CREATE INDEX IF NOT EXISTS immutable_items_text_idx ON immutable_items (text);
`
		stmts := splitSQLStatements(triggerMig)
		if len(stmts) != 3 {
			t.Fatalf("splitSQLStatements() produced %d statements, want 3:\n%#v", len(stmts), stmts)
		}
		if !strings.Contains(stmts[1], "CREATE TRIGGER") || !strings.Contains(stmts[1], "SELECT RAISE(ABORT") || !strings.Contains(stmts[1], "END;") {
			t.Fatalf("trigger block statement was split or corrupted: %q", stmts[1])
		}
		got, err := findUnsafeCascadingDrops(t, []sqliteMigrationFile{
			{name: "00001_trigger.sql", sql: triggerMig},
		})
		if err != nil {
			t.Fatalf("findUnsafeCascadingDrops failed on trigger block: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 violations for trigger migration, got %+v", got)
		}
	})
}

func extractGooseUp(src string) string {
	lines := strings.Split(src, "\n")
	var out []string
	inUp := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "-- +goose Up") {
			inUp = true
			continue
		}
		if strings.HasPrefix(trimmed, "-- +goose Down") {
			break
		}
		if inUp {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func splitSQLStatements(src string) []string {
	var stmts []string
	var cur strings.Builder
	inSingle := false
	inStatementBlock := false
	for i := 0; i < len(src); i++ {
		ch := src[i]
		if !inSingle && ch == '-' && i+1 < len(src) && src[i+1] == '-' {
			end := i + 2
			for end < len(src) && src[end] != '\n' {
				end++
			}
			commentLine := strings.TrimSpace(src[i:end])
			switch {
			case strings.HasPrefix(commentLine, "-- +goose StatementBegin"):
				if s := strings.TrimSpace(cur.String()); s != "" {
					stmts = append(stmts, s)
					cur.Reset()
				}
				inStatementBlock = true
			case strings.HasPrefix(commentLine, "-- +goose StatementEnd"):
				if s := strings.TrimSpace(cur.String()); s != "" {
					stmts = append(stmts, s)
					cur.Reset()
				}
				inStatementBlock = false
			default:
				if end < len(src) {
					cur.WriteByte('\n')
				}
			}
			i = end
			continue
		}
		if ch == '\'' {
			cur.WriteByte(ch)
			if inSingle && i+1 < len(src) && src[i+1] == '\'' {
				i++
				cur.WriteByte('\'')
				continue
			}
			inSingle = !inSingle
			continue
		}
		if !inSingle && !inStatementBlock && ch == ';' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				stmts = append(stmts, s)
			}
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		stmts = append(stmts, s)
	}
	return stmts
}

func findUnsafeCascadingDrops(t *testing.T, migs []sqliteMigrationFile) ([]cascadingDropViolation, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	db, err := sqlite.OpenDB(ctx, dbPath, 1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	var violations []cascadingDropViolation
	for _, m := range migs {
		allowed := false
		for _, line := range strings.Split(m.sql, "\n") {
			if strings.TrimSpace(line) == allowCascadingDropMarker {
				allowed = true
				break
			}
		}
		stmts := splitSQLStatements(m.sql)
		for idx, stmt := range stmts {
			if match := reDropTable.FindStringSubmatch(stmt); match != nil {
				table := strings.ToLower(match[1])
				affected, err := affectedByDrop(ctx, db.WriteDB(), table)
				if err != nil {
					return nil, err
				}
				var lost []string
				before := stmts[:idx]
				after := stmts[idx+1:]
				for _, child := range affected {
					if !restoresChild(before, after, child) {
						lost = append(lost, child.table)
					}
				}
				sort.Strings(lost)
				if len(lost) > 0 && !allowed {
					violations = append(violations, cascadingDropViolation{
						migration: m.name,
						table:     table,
						affected:  lost,
					})
				}
			}
			if _, err := db.WriteDB().ExecContext(ctx, stmt); err != nil {
				return nil, fmt.Errorf("exec %s statement %d (%s): %w", m.name, idx, stmt, err)
			}
		}
	}
	return violations, nil
}

func affectedByDrop(ctx context.Context, db *sql.DB, targetTable string) ([]affectedChild, error) {
	type fkEdge struct {
		child  string
		parent string
		action string
	}
	tblRows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	var tables []string
	for tblRows.Next() {
		var name string
		if err := tblRows.Scan(&name); err != nil {
			tblRows.Close()
			return nil, err
		}
		tables = append(tables, name)
	}
	if err := tblRows.Err(); err != nil {
		tblRows.Close()
		return nil, err
	}
	tblRows.Close()

	var edges []fkEdge
	for _, tbl := range tables {
		fkRows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA foreign_key_list("%s")`, tbl))
		if err != nil {
			return nil, err
		}
		for fkRows.Next() {
			var id, seq int
			var parent, fromCol, onUpdate, onDelete, match string
			var toCol sql.NullString
			if err := fkRows.Scan(&id, &seq, &parent, &fromCol, &toCol, &onUpdate, &onDelete, &match); err != nil {
				fkRows.Close()
				return nil, err
			}
			edges = append(edges, fkEdge{
				child:  strings.ToLower(tbl),
				parent: strings.ToLower(parent),
				action: strings.ToUpper(onDelete),
			})
		}
		if err := fkRows.Err(); err != nil {
			fkRows.Close()
			return nil, err
		}
		fkRows.Close()
	}

	rowActions := map[string]bool{"CASCADE": true, "SET NULL": true, "SET DEFAULT": true}
	affected := make(map[string]string)
	var visit func(parent string)
	visit = func(parent string) {
		for _, e := range edges {
			if e.parent != parent || e.child == targetTable {
				continue
			}
			if !rowActions[e.action] {
				continue
			}
			if affected[e.child] == "CASCADE" {
				continue
			}
			if _, seen := affected[e.child]; seen && e.action != "CASCADE" {
				continue
			}
			affected[e.child] = e.action
			if e.action == "CASCADE" {
				visit(e.child)
			}
		}
	}
	visit(targetTable)

	out := make([]affectedChild, 0, len(affected))
	for child, action := range affected {
		out = append(out, affectedChild{table: child, action: action})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].table < out[j].table })
	return out, nil
}

func restoresChild(before, after []string, child affectedChild) bool {
	var copies []string
	for _, stmt := range before {
		if m := reCopyTable.FindStringSubmatch(stmt); m != nil && strings.EqualFold(m[2], child.table) {
			copies = append(copies, m[1])
		}
	}
	if len(copies) == 0 {
		return false
	}
	target := child.table
	for _, stmt := range after {
		if m := reRenameTable.FindStringSubmatch(stmt); m != nil && strings.EqualFold(m[1], target) {
			target = strings.ToLower(m[2])
		}
	}
	var writePrefix string
	switch {
	case child.action != "CASCADE":
		writePrefix = `(?i)^UPDATE(?:\s+OR\s+\w+)?\s+`
	case target != child.table:
		writePrefix = `(?i)^INSERT\s+OR\s+IGNORE\s+INTO\s+`
	default:
		writePrefix = `(?i)^(?:INSERT(?:\s+OR\s+\w+)?|REPLACE)\s+INTO\s+`
	}
	reWrite := regexp.MustCompile(writePrefix + `[` + "`" + `"[]?` + regexp.QuoteMeta(target) + `\b`)
	for _, stmt := range after {
		if !reWrite.MatchString(stmt) {
			continue
		}
		for _, cp := range copies {
			reCopyRef := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(cp) + `\b`)
			if reCopyRef.MatchString(stmt) {
				return true
			}
		}
	}
	return false
}

func TestSQLiteForeignKeyIntrospection_HandlesShorthandReferences(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("resolves shorthand REFERENCES to single-column PK", func(t *testing.T) {
		sdb, err := sqlite.OpenDB(ctx, testutil.NewTempSQLitePath(t), 2)
		if err != nil {
			t.Fatalf("sqlite.OpenDB: %v", err)
		}
		defer func() { _ = sdb.Close() }()

		// a_child sorts before z_parent to verify parent PK resolution is order-independent.
		if _, err := sdb.WriteDB().ExecContext(ctx, `
			CREATE TABLE z_parent (
				id TEXT PRIMARY KEY NOT NULL
			);
			CREATE TABLE a_child (
				id TEXT PRIMARY KEY NOT NULL,
				parent_id TEXT NOT NULL REFERENCES z_parent ON DELETE CASCADE
			);
		`); err != nil {
			t.Fatalf("create shorthand FK schema: %v", err)
		}

		schema, err := introspectSQLite(ctx, sdb.ReadDB())
		if err != nil {
			t.Fatalf("introspectSQLite failed on shorthand REFERENCES: %v", err)
		}
		childSchema, ok := schema["a_child"]
		if !ok {
			t.Fatalf("missing a_child in introspected schema: %+v", schema)
		}
		wantFKs := []string{"parent_id->z_parent.id onDelete=CASCADE"}
		if !reflect.DeepEqual(childSchema.ForeignKeys, wantFKs) {
			t.Fatalf("a_child.ForeignKeys = %v, want %v", childSchema.ForeignKeys, wantFKs)
		}

		affected, err := affectedByDrop(ctx, sdb.ReadDB(), "z_parent")
		if err != nil {
			t.Fatalf("affectedByDrop failed on shorthand REFERENCES: %v", err)
		}
		wantAffected := []affectedChild{{table: "a_child", action: "CASCADE"}}
		if !reflect.DeepEqual(affected, wantAffected) {
			t.Fatalf("affectedByDrop(z_parent) = %+v, want %+v", affected, wantAffected)
		}
	})

	t.Run("errors clearly when shorthand REFERENCES targets table without single-column PK", func(t *testing.T) {
		sdb, err := sqlite.OpenDB(ctx, testutil.NewTempSQLitePath(t), 2)
		if err != nil {
			t.Fatalf("sqlite.OpenDB: %v", err)
		}
		defer func() { _ = sdb.Close() }()

		if _, err := sdb.WriteDB().ExecContext(ctx, `
			CREATE TABLE composite_parent (
				a TEXT NOT NULL,
				b TEXT NOT NULL,
				PRIMARY KEY (a, b)
			);
			CREATE TABLE shorthand_child (
				id TEXT PRIMARY KEY NOT NULL,
				pa TEXT NOT NULL REFERENCES composite_parent
			);
		`); err != nil {
			t.Fatalf("create composite parent schema: %v", err)
		}

		_, err = introspectSQLite(ctx, sdb.ReadDB())
		if err == nil {
			t.Fatal("expected introspectSQLite to return an error for shorthand FK targeting composite PK, got nil")
		}
		if !strings.Contains(err.Error(), "primary key") {
			t.Fatalf("introspectSQLite error = %q, want clear primary key message", err.Error())
		}
	})
}
