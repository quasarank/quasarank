package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

const backlinkSnapshotSelectCols = `
	id, project_id, domain, rank, backlinks, referring_domains,
	broken_backlinks, new_backlinks, lost_backlinks,
	new_referring_domains, lost_referring_domains, captured_at
`

// BacklinkSnapshotStore implements domain.BacklinkSnapshotStore over SQLite WAL.
type BacklinkSnapshotStore struct {
	db *DB
}

var _ domain.BacklinkSnapshotStore = (*BacklinkSnapshotStore)(nil)

// NewBacklinkSnapshotStore constructs a SQLite-backed domain.BacklinkSnapshotStore.
func NewBacklinkSnapshotStore(db *DB) domain.BacklinkSnapshotStore {
	return &BacklinkSnapshotStore{db: db}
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

func nullableInt64Arg(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func scanBacklinkSnapshot(row rowScanner) (domain.BacklinkSnapshot, error) {
	var (
		idStr         string
		projectIDStr  string
		dom           string
		rankNull      sql.NullInt64
		blNull        sql.NullInt64
		rdNull        sql.NullInt64
		brokenNull    sql.NullInt64
		newBLNull     sql.NullInt64
		lostBLNull    sql.NullInt64
		newRDNull     sql.NullInt64
		lostRDNull    sql.NullInt64
		capturedAtStr string
	)
	if err := row.Scan(
		&idStr,
		&projectIDStr,
		&dom,
		&rankNull,
		&blNull,
		&rdNull,
		&brokenNull,
		&newBLNull,
		&lostBLNull,
		&newRDNull,
		&lostRDNull,
		&capturedAtStr,
	); err != nil {
		return domain.BacklinkSnapshot{}, MapError(err, "project not found")
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return domain.BacklinkSnapshot{}, fmt.Errorf("%w: parse backlink_snapshots id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return domain.BacklinkSnapshot{}, fmt.Errorf("%w: parse backlink_snapshots project_id %q: %v", domain.ErrDatabase, projectIDStr, err)
	}
	capturedAt, err := ParseTime(capturedAtStr)
	if err != nil {
		return domain.BacklinkSnapshot{}, fmt.Errorf("%w: parse backlink_snapshots captured_at: %v", domain.ErrDatabase, err)
	}

	return domain.BacklinkSnapshot{
		ID:                   id,
		ProjectID:            projectID,
		Domain:               dom,
		Rank:                 spendLedgerNullIntPtr(rankNull),
		Backlinks:            nullInt64Ptr(blNull),
		ReferringDomains:     nullInt64Ptr(rdNull),
		BrokenBacklinks:      nullInt64Ptr(brokenNull),
		NewBacklinks:         nullInt64Ptr(newBLNull),
		LostBacklinks:        nullInt64Ptr(lostBLNull),
		NewReferringDomains:  nullInt64Ptr(newRDNull),
		LostReferringDomains: nullInt64Ptr(lostRDNull),
		CapturedAt:           capturedAt,
	}, nil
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

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return domain.BacklinkSnapshot{}, fmt.Errorf("backlink_snapshots: begin insert tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	created, err := scanBacklinkSnapshot(tx.QueryRowContext(ctx, `
		INSERT INTO backlink_snapshots (
			id, project_id, domain, rank, backlinks, referring_domains,
			broken_backlinks, new_backlinks, lost_backlinks,
			new_referring_domains, lost_referring_domains, captured_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, ?,
			?, ?, ?
		)
		RETURNING `+backlinkSnapshotSelectCols,
		snap.ID.String(),
		snap.ProjectID.String(),
		dom,
		nullableIntArg(snap.Rank),
		nullableInt64Arg(snap.Backlinks),
		nullableInt64Arg(snap.ReferringDomains),
		nullableInt64Arg(snap.BrokenBacklinks),
		nullableInt64Arg(snap.NewBacklinks),
		nullableInt64Arg(snap.LostBacklinks),
		nullableInt64Arg(snap.NewReferringDomains),
		nullableInt64Arg(snap.LostReferringDomains),
		FormatTime(capturedAt),
	))
	if err != nil {
		return domain.BacklinkSnapshot{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.BacklinkSnapshot{}, fmt.Errorf("backlink_snapshots: commit insert tx: %w", MapError(err, ""))
	}
	return created, nil
}

// List returns backlink snapshots for a project (optionally filtered by domain)
// ordered newest first (captured_at DESC, id DESC).
func (s *BacklinkSnapshotStore) List(ctx context.Context, filter domain.BacklinkSnapshotListFilter) ([]domain.BacklinkSnapshot, error) {
	limit := clampBacklinkSnapshotsLimit(filter.Limit)
	dom := strings.TrimSpace(domain.SanitizeNUL(filter.Domain))

	args := []any{filter.ProjectID.String()}
	query := `SELECT ` + backlinkSnapshotSelectCols + ` FROM backlink_snapshots WHERE project_id = ?`
	if dom != "" {
		args = append(args, dom)
		query += ` AND domain = ?`
	}
	args = append(args, limit)
	query += ` ORDER BY captured_at DESC, id DESC LIMIT ?`

	rows, err := s.db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, MapError(err, "")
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
		return nil, MapError(err, "")
	}
	return out, nil
}
