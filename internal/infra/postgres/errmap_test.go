package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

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

// errmapRepo describes one repository's use of the mapper: the noun in its
// constraint messages, and whether constraint violations keep the driver
// error wrapped (": %w").
type errmapRepo struct {
	name       string
	noun       string
	wrapsCause bool
	fn         func(error, string) error
}

// TestRepoPGErrorMapper_Characterization pins the error mapping the rank,
// reports and embeds repositories share: same driver error in, same domain
// sentinels and exact message out.
func TestRepoPGErrorMapper_Characterization(t *testing.T) {
	const notFoundMsg = "rank config not found"
	unique := &pgconn.PgError{Severity: "ERROR", Code: "23505", Message: `duplicate key value violates unique constraint "uq_errmap"`, ConstraintName: "uq_errmap"}
	foreignKey := &pgconn.PgError{Severity: "ERROR", Code: "23503", Message: `insert or update on table "errmap" violates foreign key constraint "fk_errmap"`, ConstraintName: "fk_errmap"}
	check := &pgconn.PgError{Severity: "ERROR", Code: "23514", Message: `new row for relation "errmap" violates check constraint "ck_errmap"`, ConstraintName: "ck_errmap"}
	notNull := &pgconn.PgError{Severity: "ERROR", Code: "23502", Message: `null value in column "name" violates not-null constraint`}
	wrappedUnique := fmt.Errorf("insert rank config: %w", unique)
	plain := errors.New("boom")
	wrappedValidation := fmt.Errorf("%w: report title is required", domain.ErrValidation)

	// causeSuffix is the ": %w" tail a repo appends to constraint-violation
	// messages when it keeps the driver error wrapped.
	causeSuffix := func(r errmapRepo, in error) string {
		if r.wrapsCause {
			return ": " + in.Error()
		}
		return ""
	}

	cases := []struct {
		name        string
		in          error
		notFoundMsg string
		wantNil     bool
		wantMsg     func(r errmapRepo) string
		wantIs      []error
		// keepsCause reports whether errors.Is(got, in) holds; nil means it
		// follows the repo's wrapsCause.
		keepsCause *bool
	}{
		{name: "nil", in: nil, notFoundMsg: notFoundMsg, wantNil: true},
		{name: "no rows", in: pgx.ErrNoRows, notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "domain: not found: rank config not found" },
			wantIs:     []error{domain.ErrNotFound},
			keepsCause: boolPtr(false)},
		{name: "no rows wrapped", in: fmt.Errorf("scan: %w", pgx.ErrNoRows), notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "domain: not found: rank config not found" },
			wantIs:     []error{domain.ErrNotFound},
			keepsCause: boolPtr(false)},
		{name: "no rows empty message", in: pgx.ErrNoRows, notFoundMsg: "",
			wantMsg:    func(errmapRepo) string { return "domain: not found: " },
			wantIs:     []error{domain.ErrNotFound},
			keepsCause: boolPtr(false)},
		{name: "unique violation", in: unique, notFoundMsg: notFoundMsg,
			wantMsg: func(r errmapRepo) string {
				return "domain: conflict: " + r.noun + " conflict (uq_errmap)" + causeSuffix(r, unique)
			},
			wantIs: []error{domain.ErrConflict}},
		{name: "unique violation wrapped", in: wrappedUnique, notFoundMsg: notFoundMsg,
			wantMsg: func(r errmapRepo) string {
				return "domain: conflict: " + r.noun + " conflict (uq_errmap)" + causeSuffix(r, wrappedUnique)
			},
			wantIs: []error{domain.ErrConflict}},
		{name: "foreign key violation", in: foreignKey, notFoundMsg: notFoundMsg,
			wantMsg: func(r errmapRepo) string {
				return "domain: not found: rank config not found (fk_errmap)" + causeSuffix(r, foreignKey)
			},
			wantIs: []error{domain.ErrNotFound}},
		{name: "check violation", in: check, notFoundMsg: notFoundMsg,
			wantMsg: func(r errmapRepo) string {
				return "domain: validation failed: " + r.noun + " constraint violated (ck_errmap)" + causeSuffix(r, check)
			},
			wantIs: []error{domain.ErrValidation}},
		{name: "other driver error", in: notNull, notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "domain: database error: " + notNull.Error() },
			wantIs:     []error{domain.ErrDatabase},
			keepsCause: boolPtr(true)},
		{name: "context canceled", in: context.Canceled, notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "context canceled" },
			wantIs:     []error{context.Canceled},
			keepsCause: boolPtr(true)},
		{name: "context canceled wrapped", in: fmt.Errorf("query: %w", context.Canceled), notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "query: context canceled" },
			wantIs:     []error{context.Canceled},
			keepsCause: boolPtr(true)},
		{name: "deadline exceeded", in: context.DeadlineExceeded, notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "context deadline exceeded" },
			wantIs:     []error{context.DeadlineExceeded},
			keepsCause: boolPtr(true)},
		{name: "domain sentinel wrapped as database error", in: wrappedValidation, notFoundMsg: notFoundMsg,
			wantMsg: func(errmapRepo) string {
				return "domain: database error: domain: validation failed: report title is required"
			},
			wantIs:     []error{domain.ErrDatabase, domain.ErrValidation},
			keepsCause: boolPtr(true)},
		{name: "unknown error", in: plain, notFoundMsg: notFoundMsg,
			wantMsg:    func(errmapRepo) string { return "domain: database error: boom" },
			wantIs:     []error{domain.ErrDatabase},
			keepsCause: boolPtr(true)},
	}

	// Rank once dropped the driver error on constraint violations (wrapsCause
	// false); all three repositories now keep it wrapped with ": %w".
	shared := func(noun string) func(error, string) error {
		return func(err error, notFoundMsg string) error {
			return postgres.MapRepoPGErrorForTest(noun, err, notFoundMsg)
		}
	}
	repos := []errmapRepo{
		{name: "rank", noun: "rank tracking", wrapsCause: true, fn: shared(postgres.RankErrNounPG)},
		{name: "reports", noun: "report", wrapsCause: true, fn: shared(postgres.ReportErrNounPG)},
		{name: "embeds", noun: "embed", wrapsCause: true, fn: shared(postgres.EmbedErrNounPG)},
	}

	for _, r := range repos {
		for _, tc := range cases {
			t.Run(r.name+"/"+tc.name, func(t *testing.T) {
				got := r.fn(tc.in, tc.notFoundMsg)
				if tc.wantNil {
					if got != nil {
						t.Fatalf("got %v, want nil", got)
					}
					return
				}
				if got == nil {
					t.Fatal("got nil, want an error")
				}
				if want := tc.wantMsg(r); got.Error() != want {
					t.Fatalf("message = %q, want %q", got.Error(), want)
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
				keepsCause := r.wrapsCause
				if tc.keepsCause != nil {
					keepsCause = *tc.keepsCause
				}
				if errors.Is(got, tc.in) != keepsCause {
					t.Fatalf("errors.Is(got, input) = %v, want %v", !keepsCause, keepsCause)
				}
				var pgErr *pgconn.PgError
				if wantAs := keepsCause && errors.As(tc.in, &pgErr); errors.As(got, &pgErr) != wantAs {
					t.Fatalf("errors.As(got, *pgconn.PgError) = %v, want %v", !wantAs, wantAs)
				}
			})
		}
	}
}

func boolPtr(b bool) *bool { return &b }
