package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

// sqliteDriverErrors holds real modernc.org/sqlite errors raised against a
// scratch schema, so the mapper sees exactly what the repositories see.
type sqliteDriverErrors struct {
	unique, primaryKey, foreignKey, check, other error
}

func raiseSQLiteDriverErrors(t *testing.T) sqliteDriverErrors {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sdb, err := sqlite.OpenDB(ctx, testutil.NewTempSQLitePath(t), 2)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	db := sdb.WriteDB()

	for _, stmt := range []string{
		`CREATE TABLE errmap_parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE errmap_child (
			id INTEGER PRIMARY KEY,
			name TEXT UNIQUE,
			n INTEGER CHECK (n >= 0),
			parent_id INTEGER REFERENCES errmap_parent(id)
		)`,
		`INSERT INTO errmap_parent (id) VALUES (1)`,
		`INSERT INTO errmap_child (id, name, n, parent_id) VALUES (1, 'a', 0, 1)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("scratch schema %q: %v", stmt, err)
		}
	}

	raise := func(name, query string) error {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		if err == nil {
			t.Fatalf("%s: statement succeeded unexpectedly", name)
		}
		return err
	}
	return sqliteDriverErrors{
		unique:     raise("unique", `INSERT INTO errmap_child (id, name, n, parent_id) VALUES (2, 'a', 0, 1)`),
		primaryKey: raise("primary key", `INSERT INTO errmap_child (id, name, n, parent_id) VALUES (1, 'b', 0, 1)`),
		foreignKey: raise("foreign key", `INSERT INTO errmap_child (id, name, n, parent_id) VALUES (3, 'c', 0, 99)`),
		check:      raise("check", `INSERT INTO errmap_child (id, name, n, parent_id) VALUES (4, 'd', -1, 1)`),
		other:      raise("other", `INSERT INTO errmap_missing_table (id) VALUES (1)`),
	}
}

// errmapSentinels are the classes every mapped error is checked against with
// errors.Is: each case lists the ones that must match, and the rest must not.
var errmapSentinels = []error{
	domain.ErrNotFound,
	domain.ErrConflict,
	domain.ErrValidation,
	domain.ErrDatabase,
	context.Canceled,
	context.DeadlineExceeded,
}

// TestRepoSQErrorMapper_Characterization pins the error mapping the rank,
// reports and embeds repositories share: same driver error in, same domain
// sentinels and exact message out.
func TestRepoSQErrorMapper_Characterization(t *testing.T) {
	raw := raiseSQLiteDriverErrors(t)
	const notFoundMsg = "rank config not found"
	plain := errors.New("boom")
	wrappedValidation := fmt.Errorf("%w: report title is required", domain.ErrValidation)

	cases := []struct {
		name        string
		in          error
		notFoundMsg string
		wantNil     bool
		wantMsg     string
		wantIs      []error
		keepsCause  bool
	}{
		{name: "nil", in: nil, notFoundMsg: notFoundMsg, wantNil: true},
		{name: "no rows", in: sql.ErrNoRows, notFoundMsg: notFoundMsg,
			wantMsg: "domain: not found: rank config not found", wantIs: []error{domain.ErrNotFound}},
		{name: "no rows wrapped", in: fmt.Errorf("scan: %w", sql.ErrNoRows), notFoundMsg: notFoundMsg,
			wantMsg: "domain: not found: rank config not found", wantIs: []error{domain.ErrNotFound}},
		{name: "no rows empty message", in: sql.ErrNoRows, notFoundMsg: "",
			wantMsg: "domain: not found", wantIs: []error{domain.ErrNotFound}},
		{name: "unique violation", in: raw.unique, notFoundMsg: notFoundMsg,
			wantMsg: "domain: conflict: " + raw.unique.Error(), wantIs: []error{domain.ErrConflict}},
		{name: "primary key violation", in: raw.primaryKey, notFoundMsg: notFoundMsg,
			wantMsg: "domain: conflict: " + raw.primaryKey.Error(), wantIs: []error{domain.ErrConflict}},
		{name: "foreign key violation", in: raw.foreignKey, notFoundMsg: notFoundMsg,
			wantMsg: "domain: not found: rank config not found", wantIs: []error{domain.ErrNotFound}},
		{name: "foreign key violation empty message", in: raw.foreignKey, notFoundMsg: "",
			wantMsg: "domain: not found: " + raw.foreignKey.Error(), wantIs: []error{domain.ErrNotFound}},
		{name: "check violation", in: raw.check, notFoundMsg: notFoundMsg,
			wantMsg: "domain: validation failed: " + raw.check.Error(), wantIs: []error{domain.ErrValidation}},
		{name: "other driver error", in: raw.other, notFoundMsg: notFoundMsg,
			wantMsg: "domain: database error: " + raw.other.Error(), wantIs: []error{domain.ErrDatabase}},
		{name: "context canceled", in: context.Canceled, notFoundMsg: notFoundMsg,
			wantMsg: "context canceled", wantIs: []error{context.Canceled}, keepsCause: true},
		{name: "context canceled wrapped", in: fmt.Errorf("query: %w", context.Canceled), notFoundMsg: notFoundMsg,
			wantMsg: "query: context canceled", wantIs: []error{context.Canceled}, keepsCause: true},
		{name: "deadline exceeded", in: context.DeadlineExceeded, notFoundMsg: notFoundMsg,
			wantMsg: "context deadline exceeded", wantIs: []error{context.DeadlineExceeded}, keepsCause: true},
		{name: "domain sentinel passthrough", in: wrappedValidation, notFoundMsg: notFoundMsg,
			wantMsg: "domain: validation failed: report title is required", wantIs: []error{domain.ErrValidation}, keepsCause: true},
		{name: "unknown error", in: plain, notFoundMsg: notFoundMsg,
			wantMsg: "domain: database error: boom", wantIs: []error{domain.ErrDatabase}, keepsCause: true},
	}

	// The rank, reports and embeds repositories all call mapRepoSQError, so a
	// single entry covers the three of them.
	mappers := []struct {
		repo string
		fn   func(error, string) error
	}{
		{repo: "rank+reports+embeds", fn: sqlite.MapRepoSQErrorForTest},
	}

	for _, m := range mappers {
		for _, tc := range cases {
			t.Run(m.repo+"/"+tc.name, func(t *testing.T) {
				got := m.fn(tc.in, tc.notFoundMsg)
				if tc.wantNil {
					if got != nil {
						t.Fatalf("got %v, want nil", got)
					}
					return
				}
				if got == nil {
					t.Fatal("got nil, want an error")
				}
				if got.Error() != tc.wantMsg {
					t.Fatalf("message = %q, want %q", got.Error(), tc.wantMsg)
				}
				for _, s := range errmapSentinels {
					want := false
					for _, w := range tc.wantIs {
						if w == s {
							want = true
						}
					}
					if errors.Is(got, s) != want {
						t.Fatalf("errors.Is(%v, %v) = %v, want %v", got, s, !want, want)
					}
				}
				if errors.Is(got, tc.in) != tc.keepsCause {
					t.Fatalf("errors.Is(got, input) = %v, want %v", !tc.keepsCause, tc.keepsCause)
				}
			})
		}
	}
}
