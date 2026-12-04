package embeds

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
)

// ProjectGetter resolves an active project. Archived or missing projects fail
// with domain.ErrNotFound when includeArchived is false.
type ProjectGetter interface {
	Get(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error)
}

// EmbedRepository persists embeds. Implementations live in the infra packages;
// this package never imports a database driver. The repository only ever
// receives the lowercase hex SHA-256 of a token, never the raw token.
type EmbedRepository interface {
	// Insert stores a new embed with the ID and created_at the service set.
	Insert(ctx context.Context, e Embed, tokenHash string) (Embed, error)
	// List returns the project's embeds ordered by created_at DESC, id DESC,
	// omitting revoked embeds unless includeRevoked is true.
	List(ctx context.Context, projectID uuid.UUID, includeRevoked bool) ([]Embed, error)
	// Revoke stamps revoked_at once; a repeat call keeps the first value. An
	// embed outside projectID answers domain.ErrNotFound.
	Revoke(ctx context.Context, projectID, embedID uuid.UUID, at time.Time) (Embed, error)
	// GetActiveByTokenHash returns an unrevoked embed whose project is not
	// archived, else domain.ErrNotFound.
	GetActiveByTokenHash(ctx context.Context, hash string) (Embed, error)
}

// EmbedDataReader is the zero-cost read port behind /e/{token}/data
// (spec 5.2 B.4). Every read is pinned to the embed's project.
type EmbedDataReader interface {
	ReadRankOverview(ctx context.Context, projectID uuid.UUID, q RankOverviewQuery) (RankOverviewSnapshot, error)
	ReadSearchConsolePerformance(ctx context.Context, projectID uuid.UUID, q SearchConsoleQuery) (SearchConsoleSnapshot, error)
	ReadSerpResults(ctx context.Context, projectID uuid.UUID, cfg map[string]any, q SerpResultsQuery) (SerpResultsSnapshot, error)
}

// RankOverviewSource reads stored rank tracking data only (no paid calls).
type RankOverviewSource interface {
	ReadRankOverview(ctx context.Context, projectID uuid.UUID, q RankOverviewQuery) (RankOverviewSnapshot, error)
}

// SearchConsoleSource reads Search Console data through the read-only GSC reader.
type SearchConsoleSource interface {
	ReadSearchConsolePerformance(ctx context.Context, projectID uuid.UUID, q SearchConsoleQuery) (SearchConsoleSnapshot, error)
}

// SnapshotResolver resolves a get_serp_results resultId scoped to a project.
// ok is false when the key is unknown, expired or belongs to another project.
type SnapshotResolver interface {
	ResolveSerpSnapshot(ctx context.Context, projectID uuid.UUID, key string) (map[string]any, bool, error)
}
