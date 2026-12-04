package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/domain"
)

// IndexNowKeyStore implements indexnow.KeyStore over projects.indexnow_key.
type IndexNowKeyStore struct {
	db *DB
}

var _ indexnow.KeyStore = (*IndexNowKeyStore)(nil)

// NewIndexNowKeyStore constructs a SQLite-backed indexnow.KeyStore.
func NewIndexNowKeyStore(db *DB) indexnow.KeyStore {
	return &IndexNowKeyStore{db: db}
}

const indexNowProjectQuerySQ = `
	SELECT COALESCE(domain, ''), COALESCE(indexnow_key, '')
	FROM projects
	WHERE id = ? AND archived_at IS NULL
`

// GetProjectKey returns the active project's domain and IndexNow key.
func (s *IndexNowKeyStore) GetProjectKey(ctx context.Context, projectID uuid.UUID) (indexnow.ProjectKey, error) {
	var pk indexnow.ProjectKey
	if err := s.db.ReadDB().QueryRowContext(ctx, indexNowProjectQuerySQ, projectID.String()).Scan(&pk.Domain, &pk.Key); err != nil {
		return indexnow.ProjectKey{}, MapError(err, "project not found")
	}
	return pk, nil
}

// EnsureKey runs the Spec 6.1.4 conditional UPDATE ... RETURNING on the serialized
// WriteDB handle and re-queries the winning key when a concurrent call stored one first.
func (s *IndexNowKeyStore) EnsureKey(ctx context.Context, projectID uuid.UUID, candidateKey string, now time.Time) (indexnow.ProjectKey, bool, error) {
	if !indexnow.ValidKey(candidateKey) {
		return indexnow.ProjectKey{}, false, fmt.Errorf("%w: indexnow key must match ^[0-9a-f]{32}$", domain.ErrValidation)
	}
	var pk indexnow.ProjectKey
	err := s.db.WriteDB().QueryRowContext(ctx, `
		UPDATE projects
		SET indexnow_key = ?, updated_at = ?
		WHERE id = ? AND archived_at IS NULL AND indexnow_key IS NULL
		RETURNING COALESCE(domain, ''), indexnow_key
	`, candidateKey, FormatTime(now), projectID.String()).Scan(&pk.Domain, &pk.Key)
	if err == nil {
		return pk, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return indexnow.ProjectKey{}, false, MapError(err, "project not found")
	}

	// Re-query on the writer handle so the read observes the committed winner.
	var existing indexnow.ProjectKey
	if err := s.db.WriteDB().QueryRowContext(ctx, indexNowProjectQuerySQ, projectID.String()).Scan(&existing.Domain, &existing.Key); err != nil {
		return indexnow.ProjectKey{}, false, MapError(err, "project not found")
	}
	if existing.Key == "" {
		return indexnow.ProjectKey{}, false, fmt.Errorf("%w: indexnow key was not stored", domain.ErrConflict)
	}
	return existing, false, nil
}
