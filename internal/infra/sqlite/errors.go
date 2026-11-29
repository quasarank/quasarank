package sqlite

import (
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
