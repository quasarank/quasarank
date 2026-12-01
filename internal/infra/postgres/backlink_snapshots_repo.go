package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
)

const backlinkSnapshotSelectCols = `
	id, project_id, domain, rank, backlinks, referring_domains,
	broken_backlinks, new_backlinks, lost_backlinks,
	new_referring_domains, lost_referring_domains, captured_at
`

// BacklinkSnapshotStore implements domain.BacklinkSnapshotStore over PostgreSQL public.backlink_snapshots.
type BacklinkSnapshotStore struct {
	pool *pgxpool.Pool
}

var _ domain.BacklinkSnapshotStore = (*BacklinkSnapshotStore)(nil)

// NewBacklinkSnapshotStore constructs a PostgreSQL-backed domain.BacklinkSnapshotStore.
func NewBacklinkSnapshotStore(pool *pgxpool.Pool) domain.BacklinkSnapshotStore {
	return &BacklinkSnapshotStore{pool: pool}
}

func mapBacklinkSnapshotPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: backlink snapshot not found", domain.ErrNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: backlink snapshot conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: project not found (%s)", domain.ErrNotFound, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: backlink snapshot constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
}

func clampBacklinkSnapshotsLimit(limit int) int {
	if limit <= 0 {
		return domain.DefaultBacklinkSnapshotsLimit
	}
	if limit > domain.MaxBacklinkSnapshotsLimit {
		return domain.MaxBacklinkSnapshotsLimit
	}
	return limit
}

func scanBacklinkSnapshot(row pgx.Row) (domain.BacklinkSnapshot, error) {
	var out domain.BacklinkSnapshot
	if err := row.Scan(
		&out.ID,
		&out.ProjectID,
		&out.Domain,
		&out.Rank,
		&out.Backlinks,
		&out.ReferringDomains,
		&out.BrokenBacklinks,
		&out.NewBacklinks,
		&out.LostBacklinks,
		&out.NewReferringDomains,
		&out.LostReferringDomains,
		&out.CapturedAt,
	); err != nil {
		return domain.BacklinkSnapshot{}, mapBacklinkSnapshotPGError(err)
	}
	out.CapturedAt = out.CapturedAt.UTC()
	return out, nil
}

// Insert persists a new point-in-time backlink snapshot and returns the stored row.
func (s *BacklinkSnapshotStore) Insert(ctx context.Context, snap domain.BacklinkSnapshot) (domain.BacklinkSnapshot, error) {
	if snap.ID == uuid.Nil {
		snap.ID = uuid.New()
	}
	capturedAt := snap.CapturedAt.UTC()
	if snap.CapturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	}
	dom := strings.TrimSpace(domain.SanitizeNUL(snap.Domain))

	return scanBacklinkSnapshot(s.pool.QueryRow(ctx, `
		INSERT INTO public.backlink_snapshots (
			id, project_id, domain, rank, backlinks, referring_domains,
			broken_backlinks, new_backlinks, lost_backlinks,
			new_referring_domains, lost_referring_domains, captured_at
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9,
			$10, $11, $12
		)
		RETURNING `+backlinkSnapshotSelectCols,
		snap.ID,
		snap.ProjectID,
		dom,
		snap.Rank,
		snap.Backlinks,
		snap.ReferringDomains,
		snap.BrokenBacklinks,
		snap.NewBacklinks,
		snap.LostBacklinks,
		snap.NewReferringDomains,
		snap.LostReferringDomains,
		capturedAt,
	))
}

// List returns backlink snapshots for a project (optionally filtered by domain)
// ordered newest first (captured_at DESC, id DESC).
func (s *BacklinkSnapshotStore) List(ctx context.Context, filter domain.BacklinkSnapshotListFilter) ([]domain.BacklinkSnapshot, error) {
	limit := clampBacklinkSnapshotsLimit(filter.Limit)
	dom := strings.TrimSpace(domain.SanitizeNUL(filter.Domain))

	args := []any{filter.ProjectID}
	query := `SELECT ` + backlinkSnapshotSelectCols + ` FROM public.backlink_snapshots WHERE project_id = $1`
	if dom != "" {
		args = append(args, dom)
		query += fmt.Sprintf(` AND domain = $%d`, len(args))
	}
	args = append(args, limit)
	query += fmt.Sprintf(` ORDER BY captured_at DESC, id DESC LIMIT $%d`, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, mapBacklinkSnapshotPGError(err)
	}
	defer rows.Close()

	out := make([]domain.BacklinkSnapshot, 0)
	for rows.Next() {
		row, scanErr := scanBacklinkSnapshot(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, mapBacklinkSnapshotPGError(err)
	}
	return out, nil
}
