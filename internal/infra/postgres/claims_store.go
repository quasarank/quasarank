package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// ClaimStore provides PostgreSQL-backed concurrent refresh deduplication
// with fencing tokens.
type ClaimStore struct {
	pool *pgxpool.Pool
}

var _ projects.ClaimStore = (*ClaimStore)(nil)

// NewClaimStore constructs a PostgreSQL-backed projects.ClaimStore.
func NewClaimStore(pool *pgxpool.Pool) projects.ClaimStore {
	return &ClaimStore{pool: pool}
}

func mapClaimPGError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: claim conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: project not found (%s)", domain.ErrNotFound, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: claim constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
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
	leaseMS := lease.Milliseconds()
	if leaseMS < 1 {
		leaseMS = 1
	}

	token := uuid.New()
	var returnedToken uuid.UUID
	err = s.pool.QueryRow(ctx, `
		INSERT INTO public.data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at)
		VALUES ($1, $2, $3, NOW() + ($4 * INTERVAL '1 millisecond'))
		ON CONFLICT (claim_key) DO UPDATE
			SET project_id = EXCLUDED.project_id,
				fence_token = EXCLUDED.fence_token,
				next_attempt_at = EXCLUDED.next_attempt_at,
				updated_at = NOW()
			WHERE public.data_refresh_claims.next_attempt_at <= NOW()
		RETURNING fence_token
	`, key, projectID, token, leaseMS).Scan(&returnedToken)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, nil
		}
		return uuid.Nil, false, fmt.Errorf("projects: claim refresh lock %q: %w", key, mapClaimPGError(err))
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
	cooldownMS := cooldown.Milliseconds()

	if _, err := s.pool.Exec(ctx, `
		UPDATE public.data_refresh_claims
		SET next_attempt_at = NOW() + ($3 * INTERVAL '1 millisecond'),
			updated_at = NOW()
		WHERE claim_key = $1 AND fence_token = $2
	`, key, token, cooldownMS); err != nil {
		return fmt.Errorf("projects: finish refresh lock %q: %w", key, mapClaimPGError(err))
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
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM public.data_refresh_claims
		WHERE claim_key = $1 AND fence_token = $2
	`, key, token); err != nil {
		return fmt.Errorf("projects: release refresh lock %q: %w", key, mapClaimPGError(err))
	}
	return nil
}
