package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/domain"
)

// embedColsSQ is the embed projection. It never selects token_hash.
const embedColsSQ = `e.id, e.project_id, e.widget_type, e.title, e.config_json, e.revoked_at, e.created_at`

// embedReturningSQ is embedColsSQ for RETURNING clauses, where SQLite rejects a table alias.
const embedReturningSQ = `id, project_id, widget_type, title, config_json, revoked_at, created_at`

const embedNotFoundMsg = "embed not found"

// EmbedRepository implements embeds.EmbedRepository over SQLite WAL.
type EmbedRepository struct {
	db *DB
}

var _ embeds.EmbedRepository = (*EmbedRepository)(nil)

// NewEmbedRepository constructs a SQLite-backed embeds.EmbedRepository.
func NewEmbedRepository(db *DB) embeds.EmbedRepository {
	return &EmbedRepository{db: db}
}

func scanEmbedSQ(row rowScanner) (embeds.Embed, error) {
	var (
		e                       embeds.Embed
		idStr, projStr, wt, cfg string
		revoked                 sql.NullString
		createdStr              string
	)
	if err := row.Scan(&idStr, &projStr, &wt, &e.Title, &cfg, &revoked, &createdStr); err != nil {
		return embeds.Embed{}, err
	}
	var err error
	if e.ID, err = reportParseUUIDSQ(idStr); err != nil {
		return embeds.Embed{}, err
	}
	if e.ProjectID, err = reportParseUUIDSQ(projStr); err != nil {
		return embeds.Embed{}, err
	}
	e.WidgetType = embeds.WidgetType(wt)
	e.Config = map[string]any{}
	if err := json.Unmarshal([]byte(cfg), &e.Config); err != nil {
		return embeds.Embed{}, fmt.Errorf("%w: decode embed config: %v", domain.ErrDatabase, err)
	}
	if e.RevokedAt, err = ParseNullTime(revoked); err != nil {
		return embeds.Embed{}, err
	}
	if e.CreatedAt, err = ParseTime(createdStr); err != nil {
		return embeds.Embed{}, err
	}
	return e, nil
}

func encodeEmbedConfigSQ(cfg map[string]any) (string, error) {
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
	cfg, err := encodeEmbedConfigSQ(e.Config)
	if err != nil {
		return embeds.Embed{}, err
	}
	out, err := scanEmbedSQ(r.db.WriteDB().QueryRowContext(ctx, `
		INSERT INTO project_embeds (id, project_id, widget_type, title, token_hash, config_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		RETURNING `+embedReturningSQ,
		e.ID.String(), e.ProjectID.String(), domain.SanitizeNUL(string(e.WidgetType)), domain.SanitizeNUL(e.Title),
		domain.SanitizeNUL(tokenHash), cfg, FormatTime(e.CreatedAt)))
	if err != nil {
		return embeds.Embed{}, mapRepoSQError(err, "project not found")
	}
	return out, nil
}

// List returns the project's embeds, newest first.
func (r *EmbedRepository) List(ctx context.Context, projectID uuid.UUID, includeRevoked bool) ([]embeds.Embed, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT `+embedColsSQ+` FROM project_embeds e
		WHERE e.project_id = ? AND (? OR e.revoked_at IS NULL)
		ORDER BY e.created_at DESC, e.id DESC`, projectID.String(), includeRevoked)
	if err != nil {
		return nil, mapRepoSQError(err, embedNotFoundMsg)
	}
	defer func() { _ = rows.Close() }()
	out := []embeds.Embed{}
	for rows.Next() {
		e, err := scanEmbedSQ(rows)
		if err != nil {
			return nil, mapRepoSQError(err, embedNotFoundMsg)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoSQError(err, embedNotFoundMsg)
	}
	return out, nil
}

// Revoke stamps revoked_at once; a repeat call keeps the first value.
func (r *EmbedRepository) Revoke(ctx context.Context, projectID, embedID uuid.UUID, at time.Time) (embeds.Embed, error) {
	if at.IsZero() {
		return embeds.Embed{}, fmt.Errorf("%w: embed revoked_at is required", domain.ErrValidation)
	}
	out, err := scanEmbedSQ(r.db.WriteDB().QueryRowContext(ctx, `
		UPDATE project_embeds SET revoked_at = COALESCE(revoked_at, ?)
		WHERE id = ? AND project_id = ?
		RETURNING `+embedReturningSQ, FormatTime(at), embedID.String(), projectID.String()))
	if err != nil {
		return embeds.Embed{}, mapRepoSQError(err, embedNotFoundMsg)
	}
	return out, nil
}

// GetActiveByTokenHash returns an unrevoked embed whose project is not archived.
func (r *EmbedRepository) GetActiveByTokenHash(ctx context.Context, hash string) (embeds.Embed, error) {
	out, err := scanEmbedSQ(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+embedColsSQ+` FROM project_embeds e
		JOIN projects p ON p.id = e.project_id AND p.archived_at IS NULL
		WHERE e.token_hash = ? AND e.revoked_at IS NULL`, domain.SanitizeNUL(hash)))
	if err != nil {
		return embeds.Embed{}, mapRepoSQError(err, embedNotFoundMsg)
	}
	return out, nil
}
