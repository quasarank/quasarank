package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/domain"
)

// IndexNowKeyStore implements indexnow.KeyStore over public.projects.indexnow_key.
type IndexNowKeyStore struct {
	pool *pgxpool.Pool
}

var _ indexnow.KeyStore = (*IndexNowKeyStore)(nil)

// NewIndexNowKeyStore constructs a PostgreSQL-backed indexnow.KeyStore.
func NewIndexNowKeyStore(pool *pgxpool.Pool) indexnow.KeyStore {
	return &IndexNowKeyStore{pool: pool}
}

// GetProjectKey returns the active project's domain and IndexNow key.
func (s *IndexNowKeyStore) GetProjectKey(ctx context.Context, projectID uuid.UUID) (indexnow.ProjectKey, error) {
	var pk indexnow.ProjectKey
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(domain, ''), COALESCE(indexnow_key, '')
		FROM public.projects
		WHERE id = $1 AND archived_at IS NULL
	`, projectID).Scan(&pk.Domain, &pk.Key); err != nil {
		return indexnow.ProjectKey{}, mapProjectPGError(err)
	}
	return pk, nil
}

// EnsureKey runs the Spec 6.1.4 conditional UPDATE ... RETURNING and re-queries
// the winning key when a concurrent call stored one first.
func (s *IndexNowKeyStore) EnsureKey(ctx context.Context, projectID uuid.UUID, candidateKey string, now time.Time) (indexnow.ProjectKey, bool, error) {
	if !indexnow.ValidKey(candidateKey) {
		return indexnow.ProjectKey{}, false, fmt.Errorf("%w: indexnow key must match ^[0-9a-f]{32}$", domain.ErrValidation)
	}
	var pk indexnow.ProjectKey
	err := s.pool.QueryRow(ctx, `
		UPDATE public.projects
		SET indexnow_key = $2, updated_at = $3
		WHERE id = $1 AND archived_at IS NULL AND indexnow_key IS NULL
		RETURNING COALESCE(domain, ''), indexnow_key
	`, projectID, candidateKey, now.UTC()).Scan(&pk.Domain, &pk.Key)
	if err == nil {
		return pk, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return indexnow.ProjectKey{}, false, mapProjectPGError(err)
	}

	existing, err := s.GetProjectKey(ctx, projectID)
	if err != nil {
		return indexnow.ProjectKey{}, false, err
	}
	if existing.Key == "" {
		return indexnow.ProjectKey{}, false, fmt.Errorf("%w: indexnow key was not stored", domain.ErrConflict)
	}
	return existing, false, nil
}
