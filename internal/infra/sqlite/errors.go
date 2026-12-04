package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
	moderncsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// MapError translates SQLite and database/sql errors into canonical domain sentinel errors.
func MapError(err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		if msg := strings.TrimSpace(notFoundMsg); msg != "" {
			return fmt.Errorf("%w: %s", domain.ErrNotFound, msg)
		}
		return domain.ErrNotFound
	}
	var sqliteErr *moderncsqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%w: %v", domain.ErrConflict, err)
		case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
			if msg := strings.TrimSpace(notFoundMsg); msg != "" {
				return fmt.Errorf("%w: %s", domain.ErrNotFound, msg)
			}
			return fmt.Errorf("%w: %v", domain.ErrNotFound, err)
		case sqlite3.SQLITE_CONSTRAINT_CHECK:
			return fmt.Errorf("%w: %v", domain.ErrValidation, err)
		default:
			return fmt.Errorf("%w: %v", domain.ErrDatabase, err)
		}
	}
	return err
}

// mapRepoSQError is the error mapper the rank, reports and embeds
// repositories share. It applies MapError and wraps anything MapError leaves
// unclassified as domain.ErrDatabase, keeping the original error in the chain.
// Domain sentinels and context cancellation pass through unchanged.
func mapRepoSQError(err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	mapped := MapError(err, notFoundMsg)
	if errors.Is(mapped, domain.ErrConflict) || errors.Is(mapped, domain.ErrNotFound) ||
		errors.Is(mapped, domain.ErrValidation) || errors.Is(mapped, domain.ErrDatabase) ||
		errors.Is(mapped, context.Canceled) || errors.Is(mapped, context.DeadlineExceeded) {
		return mapped
	}
	return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
}

// isUndefinedTable reports whether err is a raw SQLite "no such table" error
// (primary code SQLITE_ERROR). Call it on the driver error before MapError,
// which wraps with %v and drops the chain (D4).
func isUndefinedTable(err error) bool {
	var sqliteErr *moderncsqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	return sqliteErr.Code()&0xff == sqlite3.SQLITE_ERROR && strings.Contains(sqliteErr.Error(), "no such table")
}
