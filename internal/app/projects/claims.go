package projects

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

// DefaultClaimLease is the default deduplication lock lease duration (180 seconds),
// exceeding upstream provider timeouts so failed requests back off safely.
const DefaultClaimLease = 180 * time.Second

const maxClaimKeyRunes = 255

// RefreshClaimStore provides PostgreSQL-backed concurrent refresh deduplication
// with fencing tokens (replacing Cloudflare KV fencing locks).
type RefreshClaimStore struct {
	pool *pgxpool.Pool
}

// NewRefreshClaimStore constructs a RefreshClaimStore backed by pool.
func NewRefreshClaimStore(pool *pgxpool.Pool) *RefreshClaimStore {
	return &RefreshClaimStore{pool: pool}
}

// Claim atomically acquires or steals an expired refresh claim lock.
// Returns (token, true, nil) when acquired, or (uuid.Nil, false, nil) when an
// active unexpired owner already holds the claim.
func (s *RefreshClaimStore) Claim(
	ctx context.Context,
	claimKey string,
	projectID *uuid.UUID,
	lease time.Duration,
) (uuid.UUID, bool, error) {
	key, err := normalizeClaimKey(claimKey)
	if err != nil {
		return uuid.Nil, false, err
	}
	if lease <= 0 {
		lease = DefaultClaimLease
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
		return uuid.Nil, false, fmt.Errorf("projects: claim refresh lock %q: %w", key, err)
	}
	return returnedToken, true, nil
}

// Finish extends the claim's next_attempt_at cooldown window strictly for the
// current fence_token holder. Stale expired owners are fenced out as a no-op.
func (s *RefreshClaimStore) Finish(
	ctx context.Context,
	claimKey string,
	token uuid.UUID,
	cooldown time.Duration,
) error {
	key, err := normalizeClaimKey(claimKey)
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
		return fmt.Errorf("projects: finish refresh lock %q: %w", key, err)
	}
	return nil
}

// Release deletes the claim row strictly if the caller still holds fence_token.
// Stale expired owners are fenced out as a no-op.
func (s *RefreshClaimStore) Release(ctx context.Context, claimKey string, token uuid.UUID) error {
	key, err := normalizeClaimKey(claimKey)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM public.data_refresh_claims
		WHERE claim_key = $1 AND fence_token = $2
	`, key, token); err != nil {
		return fmt.Errorf("projects: release refresh lock %q: %w", key, err)
	}
	return nil
}

func normalizeClaimKey(raw string) (string, error) {
	clean := strings.TrimSpace(postgres.SanitizeNUL(raw))
	n := utf8.RuneCountInString(clean)
	if n < 1 || n > maxClaimKeyRunes {
		return "", fmt.Errorf("%w: claim_key must be between 1 and %d characters", domain.ErrValidation, maxClaimKeyRunes)
	}
	return clean, nil
}
