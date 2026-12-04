package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/quasarank/quasarank/internal/domain"
)

// pgCodeUndefinedTable is SQLSTATE 42P01 (undefined_table).
const pgCodeUndefinedTable = "42P01"

// isUndefinedTable reports whether err is a raw PostgreSQL undefined_table
// error. Call it on the driver error before any mapping (D4).
func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgCodeUndefinedTable
}

// mapRepoPGError is the error mapper the rank, reports and embeds
// repositories share. noun names the entity in constraint messages ("rank
// tracking", "report", "embed"). Unique, foreign-key and check violations map
// to domain.ErrConflict, ErrNotFound and ErrValidation with the driver error
// kept wrapped; context cancellation passes through; anything else wraps as
// domain.ErrDatabase.
func mapRepoPGError(noun string, err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, notFoundMsg)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: %s conflict (%s): %w", domain.ErrConflict, noun, pgErr.ConstraintName, err)
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: %s (%s): %w", domain.ErrNotFound, notFoundMsg, pgErr.ConstraintName, err)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: %s constraint violated (%s): %w", domain.ErrValidation, noun, pgErr.ConstraintName, err)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
}
