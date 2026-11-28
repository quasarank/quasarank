package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	// advisoryLockProjectLifecycle serializes active-project cardinality guards
	// for Archive / Restore / Delete operations (distinct from jobs watchdog/scheduler locks).
	advisoryLockProjectLifecycle int64 = 0x4F53454F00000101

	pgCodeUniqueViolation = "23505"
	pgCodeCheckViolation  = "23514"
)

// Project represents one local workspace project row in public.projects.
type Project struct {
	ID                 uuid.UUID  `json:"id"`
	Name               string     `json:"name"`
	BrandName          *string    `json:"brand_name"`
	Domain             *string    `json:"domain"`
	DefaultCountry     string     `json:"default_country"`
	LocationCode       int        `json:"location_code"`
	DefaultLanguage    string     `json:"default_language"`
	AIResearchKeywords *string    `json:"ai_research_keywords,omitempty"`
	ArchivedAt         *time.Time `json:"archived_at"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// OptionalString distinguishes omitted PATCH fields (Set=false),
// explicit null/clear (Set=true, Value=nil), and set strings (Set=true, Value!=nil).
type OptionalString struct {
	Set   bool
	Value *string
}

// OptionalStringValue creates a set non-null OptionalString.
func OptionalStringValue(s string) OptionalString {
	return OptionalString{Set: true, Value: &s}
}

// OptionalStringNull creates a set null OptionalString that clears the field.
func OptionalStringNull() OptionalString {
	return OptionalString{Set: true, Value: nil}
}

// UnmarshalJSON tracks field presence while distinguishing null from string values.
func (o *OptionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

// CreateProjectInput carries caller-supplied attributes for creating a new project.
type CreateProjectInput struct {
	Name            string  `json:"name"`
	BrandName       *string `json:"brand_name,omitempty"`
	Domain          *string `json:"domain,omitempty"`
	DefaultCountry  *string `json:"default_country,omitempty"`
	LocationCode    *int    `json:"location_code,omitempty"`
	DefaultLanguage *string `json:"default_language,omitempty"`
}

// ProjectUpdate carries partial updates applied to an active project.
type ProjectUpdate struct {
	Name               *string        `json:"name,omitempty"`
	BrandName          OptionalString `json:"brand_name"`
	Domain             OptionalString `json:"domain"`
	DefaultCountry     *string        `json:"default_country,omitempty"`
	LocationCode       *int           `json:"location_code,omitempty"`
	DefaultLanguage    *string        `json:"default_language,omitempty"`
	AIResearchKeywords OptionalString `json:"ai_research_keywords"`
}

// Repository defines persistence operations for public.projects.
type Repository interface {
	List(ctx context.Context, includeArchived bool) ([]Project, error)
	CountActive(ctx context.Context) (int, error)
	GetByID(ctx context.Context, id uuid.UUID, includeArchived bool) (Project, error)
	Create(ctx context.Context, p Project) (Project, error)
	TryCreateDefault(ctx context.Context) (*uuid.UUID, error)
	Update(ctx context.Context, id uuid.UUID, patch ProjectUpdate) (Project, error)
	Archive(ctx context.Context, id uuid.UUID) (Project, error)
	Restore(ctx context.Context, id uuid.UUID) (Project, error)
	Delete(ctx context.Context, id uuid.UUID) error
}

type guardedLifecycleRepo interface {
	ArchiveGuarded(ctx context.Context, id uuid.UUID) (Project, error)
	DeleteGuarded(ctx context.Context, id uuid.UUID, force bool) error
}

// PostgresRepository persists projects in PostgreSQL public.projects.
type PostgresRepository struct {
	pool *pgxpool.Pool
}

// NewPostgresRepository constructs a PostgreSQL-backed Repository.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &PostgresRepository{pool: pool}
}

const projectSelectCols = `
	id, name, brand_name, domain,
	default_country, location_code, default_language,
	ai_research_keywords, archived_at, created_at, updated_at
`

func scanProject(row pgx.Row) (Project, error) {
	var p Project
	err := row.Scan(
		&p.ID,
		&p.Name,
		&p.BrandName,
		&p.Domain,
		&p.DefaultCountry,
		&p.LocationCode,
		&p.DefaultLanguage,
		&p.AIResearchKeywords,
		&p.ArchivedAt,
		&p.CreatedAt,
		&p.UpdatedAt,
	)
	if err != nil {
		return Project{}, mapProjectPGError(err)
	}
	return p, nil
}

func mapProjectPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: project not found", domain.ErrNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: project conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: project constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		}
	}
	return err
}

func sanitizePtr(s *string) *string {
	if s == nil {
		return nil
	}
	clean := postgres.SanitizeNUL(*s)
	return &clean
}

// List returns active (or all) projects ordered newest first.
func (r *PostgresRepository) List(ctx context.Context, includeArchived bool) ([]Project, error) {
	query := `SELECT ` + projectSelectCols + ` FROM public.projects`
	if !includeArchived {
		query += ` WHERE archived_at IS NULL`
	}
	query += ` ORDER BY created_at DESC, id DESC`

	rows, err := r.pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("projects: list: %w", err)
	}
	defer rows.Close()

	out := make([]Project, 0)
	for rows.Next() {
		p, scanErr := scanProject(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("projects: scan list row: %w", scanErr)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("projects: iterate list rows: %w", err)
	}
	return out, nil
}

// CountActive returns the number of non-archived projects.
func (r *PostgresRepository) CountActive(ctx context.Context) (int, error) {
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&count); err != nil {
		return 0, fmt.Errorf("projects: count active: %w", err)
	}
	return count, nil
}

// GetByID fetches one project by ID, optionally including archived rows.
func (r *PostgresRepository) GetByID(ctx context.Context, id uuid.UUID, includeArchived bool) (Project, error) {
	query := `SELECT ` + projectSelectCols + ` FROM public.projects WHERE id = $1`
	if !includeArchived {
		query += ` AND archived_at IS NULL`
	}
	return scanProject(r.pool.QueryRow(ctx, query, id))
}

// Create inserts a new project row and returns the persisted record.
func (r *PostgresRepository) Create(ctx context.Context, p Project) (Project, error) {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	name := postgres.SanitizeNUL(p.Name)
	brandName := sanitizePtr(p.BrandName)
	dom := sanitizePtr(p.Domain)
	country := postgres.SanitizeNUL(p.DefaultCountry)
	lang := postgres.SanitizeNUL(p.DefaultLanguage)
	aiKW := sanitizePtr(p.AIResearchKeywords)

	return scanProject(r.pool.QueryRow(ctx, `
		INSERT INTO public.projects (
			id, name, brand_name, domain,
			default_country, location_code, default_language,
			ai_research_keywords
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING `+projectSelectCols,
		p.ID, name, brandName, dom, country, p.LocationCode, lang, aiKW,
	))
}

// TryCreateDefault idempotently inserts the cold-start ("Default", domain IS NULL) singleton row.
// Returns (nil, nil) when another concurrent caller already created it.
func (r *PostgresRepository) TryCreateDefault(ctx context.Context) (*uuid.UUID, error) {
	id := uuid.New()
	var inserted uuid.UUID
	err := r.pool.QueryRow(ctx, `
		INSERT INTO public.projects (id, name, domain, default_country, location_code, default_language)
		VALUES ($1, 'Default', NULL, $2, $3, $4)
		ON CONFLICT DO NOTHING
		RETURNING id
	`, id, DefaultCountry, DefaultLocationCode, DefaultLanguage).Scan(&inserted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("projects: try create default: %w", err)
	}
	return &inserted, nil
}

// Update applies partial field updates to an active project.
func (r *PostgresRepository) Update(ctx context.Context, id uuid.UUID, patch ProjectUpdate) (Project, error) {
	setClauses := make([]string, 0, 8)
	args := make([]any, 0, 9)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if patch.Name != nil {
		setClauses = append(setClauses, "name = "+nextArg(postgres.SanitizeNUL(*patch.Name)))
	}
	if patch.BrandName.Set {
		setClauses = append(setClauses, "brand_name = "+nextArg(sanitizePtr(patch.BrandName.Value)))
	}
	if patch.Domain.Set {
		setClauses = append(setClauses, "domain = "+nextArg(sanitizePtr(patch.Domain.Value)))
	}
	if patch.DefaultCountry != nil {
		setClauses = append(setClauses, "default_country = "+nextArg(postgres.SanitizeNUL(*patch.DefaultCountry)))
	}
	if patch.LocationCode != nil {
		setClauses = append(setClauses, "location_code = "+nextArg(*patch.LocationCode))
	}
	if patch.DefaultLanguage != nil {
		setClauses = append(setClauses, "default_language = "+nextArg(postgres.SanitizeNUL(*patch.DefaultLanguage)))
	}
	if patch.AIResearchKeywords.Set {
		setClauses = append(setClauses, "ai_research_keywords = "+nextArg(sanitizePtr(patch.AIResearchKeywords.Value)))
	}

	if len(setClauses) == 0 {
		return r.GetByID(ctx, id, false)
	}

	setClauses = append(setClauses, "updated_at = NOW()")
	idPlaceholder := nextArg(id)
	query := `UPDATE public.projects SET ` + strings.Join(setClauses, ", ") +
		` WHERE id = ` + idPlaceholder + ` AND archived_at IS NULL RETURNING ` + projectSelectCols

	return scanProject(r.pool.QueryRow(ctx, query, args...))
}

// Archive soft-archives a project while atomically ensuring active count never drops to zero.
func (r *PostgresRepository) Archive(ctx context.Context, id uuid.UUID) (Project, error) {
	return r.ArchiveGuarded(ctx, id)
}

// ArchiveGuarded archives id inside an advisory-locked transaction so concurrent
// archive/delete operations cannot reduce active project count to zero.
func (r *PostgresRepository) ArchiveGuarded(ctx context.Context, id uuid.UUID) (Project, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("projects: begin archive tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockProjectLifecycle); err != nil {
		return Project{}, fmt.Errorf("projects: lock lifecycle: %w", err)
	}

	var archivedAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT archived_at FROM public.projects WHERE id = $1 FOR UPDATE`, id).Scan(&archivedAt); err != nil {
		return Project{}, mapProjectPGError(err)
	}
	if archivedAt != nil {
		return Project{}, fmt.Errorf("%w: project is already archived", domain.ErrNotFound)
	}

	var activeCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&activeCount); err != nil {
		return Project{}, fmt.Errorf("projects: count active in archive tx: %w", err)
	}
	if activeCount <= 1 {
		return Project{}, fmt.Errorf("%w: cannot archive the only active project", domain.ErrConflict)
	}

	proj, err := scanProject(tx.QueryRow(ctx, `
		UPDATE public.projects
		SET archived_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND archived_at IS NULL
		RETURNING `+projectSelectCols, id))
	if err != nil {
		return Project{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("projects: commit archive tx: %w", err)
	}
	return proj, nil
}

// Restore clears archived_at on a project, mapping singleton default index clashes to ErrConflict.
func (r *PostgresRepository) Restore(ctx context.Context, id uuid.UUID) (Project, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Project{}, fmt.Errorf("projects: begin restore tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockProjectLifecycle); err != nil {
		return Project{}, fmt.Errorf("projects: lock lifecycle: %w", err)
	}

	proj, err := scanProject(tx.QueryRow(ctx, `
		UPDATE public.projects
		SET archived_at = NULL, updated_at = NOW()
		WHERE id = $1
		RETURNING `+projectSelectCols, id))
	if err != nil {
		return Project{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Project{}, fmt.Errorf("projects: commit restore tx: %w", err)
	}
	return proj, nil
}

// Delete removes a project unconditionally (cascade-deleting all child rows).
func (r *PostgresRepository) Delete(ctx context.Context, id uuid.UUID) error {
	return r.DeleteGuarded(ctx, id, true)
}

// DeleteGuarded removes a project inside an advisory-locked transaction, refusing to
// delete the sole remaining active project unless force is true.
func (r *PostgresRepository) DeleteGuarded(ctx context.Context, id uuid.UUID, force bool) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("projects: begin delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockProjectLifecycle); err != nil {
		return fmt.Errorf("projects: lock lifecycle: %w", err)
	}

	var archivedAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT archived_at FROM public.projects WHERE id = $1 FOR UPDATE`, id).Scan(&archivedAt); err != nil {
		return mapProjectPGError(err)
	}

	if !force && archivedAt == nil {
		var activeCount int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&activeCount); err != nil {
			return fmt.Errorf("projects: count active in delete tx: %w", err)
		}
		if activeCount <= 1 {
			return fmt.Errorf("%w: cannot delete the only active project without force", domain.ErrConflict)
		}
	}

	tag, err := tx.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, id)
	if err != nil {
		return mapProjectPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: project not found", domain.ErrNotFound)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("projects: commit delete tx: %w", err)
	}
	return nil
}
