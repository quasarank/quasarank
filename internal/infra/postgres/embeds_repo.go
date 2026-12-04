package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/domain"
)

// embedColsPG is the embed projection. It never selects token_hash.
const embedColsPG = `e.id, e.project_id, e.widget_type, e.title, e.config_json, e.revoked_at, e.created_at`

const embedNotFoundMsgPG = "embed not found"

// EmbedRepository implements embeds.EmbedRepository over PostgreSQL public.project_embeds.
type EmbedRepository struct {
	pool *pgxpool.Pool
}

var _ embeds.EmbedRepository = (*EmbedRepository)(nil)

// NewEmbedRepository constructs a PostgreSQL-backed embeds.EmbedRepository.
func NewEmbedRepository(pool *pgxpool.Pool) embeds.EmbedRepository {
	return &EmbedRepository{pool: pool}
}

// embedErrNounPG names embeds in mapRepoPGError constraint messages.
const embedErrNounPG = "embed"

func scanEmbedPG(row pgx.Row) (embeds.Embed, error) {
	var (
		e   embeds.Embed
		wt  string
		cfg []byte
	)
	if err := row.Scan(&e.ID, &e.ProjectID, &wt, &e.Title, &cfg, &e.RevokedAt, &e.CreatedAt); err != nil {
		return embeds.Embed{}, err
	}
	e.WidgetType = embeds.WidgetType(wt)
	e.Config = map[string]any{}
	if len(cfg) > 0 {
		if err := json.Unmarshal(cfg, &e.Config); err != nil {
			return embeds.Embed{}, fmt.Errorf("%w: decode embed config: %v", domain.ErrDatabase, err)
		}
	}
	e.CreatedAt = e.CreatedAt.UTC()
	e.RevokedAt = reportUTCPtrPG(e.RevokedAt)
	return e, nil
}

func encodeEmbedConfigPG(cfg map[string]any) (string, error) {
	if cfg == nil {
		return "{}", nil
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("%w: embed config is not valid JSON: %v", domain.ErrValidation, err)
	}
	return domain.SanitizeNUL(string(b)), nil
}

// Insert stores a new embed with the service-supplied ID and created_at.
func (r *EmbedRepository) Insert(ctx context.Context, e embeds.Embed, tokenHash string) (embeds.Embed, error) {
	if e.CreatedAt.IsZero() {
		return embeds.Embed{}, fmt.Errorf("%w: embed created_at is required", domain.ErrValidation)
	}
	cfg, err := encodeEmbedConfigPG(e.Config)
	if err != nil {
		return embeds.Embed{}, err
	}
	out, err := scanEmbedPG(r.pool.QueryRow(ctx, `
		INSERT INTO public.project_embeds AS e (id, project_id, widget_type, title, token_hash, config_json, created_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)
		RETURNING `+embedColsPG,
		e.ID, e.ProjectID, domain.SanitizeNUL(string(e.WidgetType)), domain.SanitizeNUL(e.Title),
		domain.SanitizeNUL(tokenHash), cfg, e.CreatedAt.UTC()))
	if err != nil {
		return embeds.Embed{}, mapRepoPGError(embedErrNounPG, err, "project not found")
	}
	return out, nil
}

// List returns the project's embeds, newest first.
func (r *EmbedRepository) List(ctx context.Context, projectID uuid.UUID, includeRevoked bool) ([]embeds.Embed, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+embedColsPG+` FROM public.project_embeds e
		WHERE e.project_id = $1 AND ($2 OR e.revoked_at IS NULL)
		ORDER BY e.created_at DESC, e.id DESC`, projectID, includeRevoked)
	if err != nil {
		return nil, mapRepoPGError(embedErrNounPG, err, embedNotFoundMsgPG)
	}
	defer rows.Close()
	out := []embeds.Embed{}
	for rows.Next() {
		e, err := scanEmbedPG(rows)
		if err != nil {
			return nil, mapRepoPGError(embedErrNounPG, err, embedNotFoundMsgPG)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoPGError(embedErrNounPG, err, embedNotFoundMsgPG)
	}
	return out, nil
}

// Revoke stamps revoked_at once; a repeat call keeps the first value.
func (r *EmbedRepository) Revoke(ctx context.Context, projectID, embedID uuid.UUID, at time.Time) (embeds.Embed, error) {
	if at.IsZero() {
		return embeds.Embed{}, fmt.Errorf("%w: embed revoked_at is required", domain.ErrValidation)
	}
	out, err := scanEmbedPG(r.pool.QueryRow(ctx, `
		UPDATE public.project_embeds AS e SET revoked_at = COALESCE(e.revoked_at, $1)
		WHERE e.id = $2 AND e.project_id = $3
		RETURNING `+embedColsPG, at.UTC(), embedID, projectID))
	if err != nil {
		return embeds.Embed{}, mapRepoPGError(embedErrNounPG, err, embedNotFoundMsgPG)
	}
	return out, nil
}

// GetActiveByTokenHash returns an unrevoked embed whose project is not archived.
func (r *EmbedRepository) GetActiveByTokenHash(ctx context.Context, hash string) (embeds.Embed, error) {
	out, err := scanEmbedPG(r.pool.QueryRow(ctx, `
		SELECT `+embedColsPG+` FROM public.project_embeds e
		JOIN public.projects p ON p.id = e.project_id AND p.archived_at IS NULL
		WHERE e.token_hash = $1 AND e.revoked_at IS NULL`, domain.SanitizeNUL(hash)))
	if err != nil {
		return embeds.Embed{}, mapRepoPGError(embedErrNounPG, err, embedNotFoundMsgPG)
	}
	return out, nil
}
