package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// ClaimStore provides SQLite-backed concurrent refresh deduplication
// with fencing tokens.
type ClaimStore struct {
	db *DB
}

var _ projects.ClaimStore = (*ClaimStore)(nil)

// NewClaimStore constructs a SQLite-backed projects.ClaimStore.
func NewClaimStore(db *DB) projects.ClaimStore {
	return &ClaimStore{db: db}
}

// Claim atomically acquires or steals an expired refresh claim lock.
// Returns (token, true, nil) when acquired, or (uuid.Nil, false, nil) when an
// active unexpired owner already holds the claim.
func (s *ClaimStore) Claim(
	ctx context.Context,
	claimKey string,
	projectID *uuid.UUID,
	lease time.Duration,
) (uuid.UUID, bool, error) {
	key, err := projects.NormalizeClaimKey(claimKey)
	if err != nil {
		return uuid.Nil, false, err
	}
	if lease <= 0 {
		lease = projects.DefaultClaimLease
	}
	if lease < time.Millisecond {
		lease = time.Millisecond
	}

	now := time.Now().UTC()
	nowStr := FormatTime(now)
	nextAttemptStr := FormatTime(now.Add(lease))
	token := uuid.New()

	var projIDArg any
	if projectID != nil {
		projIDArg = projectID.String()
	}

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("projects: begin claim tx %q: %w", key, MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var returnedTokenStr string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO data_refresh_claims (
			claim_key, project_id, fence_token, next_attempt_at, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (claim_key) DO UPDATE
			SET project_id = excluded.project_id,
				fence_token = excluded.fence_token,
				next_attempt_at = excluded.next_attempt_at,
				updated_at = excluded.updated_at
			WHERE data_refresh_claims.next_attempt_at <= ?
		RETURNING fence_token
	`, key, projIDArg, token.String(), nextAttemptStr, nowStr, nowStr, nowStr).Scan(&returnedTokenStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, fmt.Errorf("projects: claim refresh lock %q: %w", key, MapError(err, "project not found"))
	}

	returnedToken, err := uuid.Parse(returnedTokenStr)
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("%w: parse fence_token %q: %v", domain.ErrDatabase, returnedTokenStr, err)
	}
	if err := tx.Commit(); err != nil {
		return uuid.Nil, false, fmt.Errorf("projects: commit claim tx %q: %w", key, MapError(err, ""))
	}
	return returnedToken, true, nil
}

// Finish extends the claim's next_attempt_at cooldown window strictly for the
// current fence_token holder. Stale expired owners are fenced out as a no-op.
func (s *ClaimStore) Finish(
	ctx context.Context,
	claimKey string,
	token uuid.UUID,
	cooldown time.Duration,
) error {
	key, err := projects.NormalizeClaimKey(claimKey)
	if err != nil {
		return err
	}
	if cooldown < 0 {
		cooldown = 0
	}

	now := time.Now().UTC()
	nowStr := FormatTime(now)
	nextAttemptStr := FormatTime(now.Add(cooldown))

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("projects: begin finish tx %q: %w", key, MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		UPDATE data_refresh_claims
		SET next_attempt_at = ?, updated_at = ?
		WHERE claim_key = ? AND fence_token = ?
	`, nextAttemptStr, nowStr, key, token.String()); err != nil {
		return fmt.Errorf("projects: finish refresh lock %q: %w", key, MapError(err, ""))
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("projects: commit finish tx %q: %w", key, MapError(err, ""))
	}
	return nil
}

// Release deletes the claim row strictly if the caller still holds fence_token.
// Stale expired owners are fenced out as a no-op.
func (s *ClaimStore) Release(ctx context.Context, claimKey string, token uuid.UUID) error {
	key, err := projects.NormalizeClaimKey(claimKey)
	if err != nil {
		return err
	}

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("projects: begin release tx %q: %w", key, MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM data_refresh_claims
		WHERE claim_key = ? AND fence_token = ?
	`, key, token.String()); err != nil {
		return fmt.Errorf("projects: release refresh lock %q: %w", key, MapError(err, ""))
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("projects: commit release tx %q: %w", key, MapError(err, ""))
	}
	return nil
}
