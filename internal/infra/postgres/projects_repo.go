package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// advisoryLockProjectLifecycle serializes active-project cardinality guards
// for Archive / Restore / Delete operations (distinct from jobs watchdog/scheduler locks).
const advisoryLockProjectLifecycle int64 = 0x4F53454F00000101

const projectSelectCols = `
	id, name, brand_name, domain,
	default_country, location_code, default_language,
	ai_research_keywords, archived_at, created_at, updated_at
`

// ProjectRepository persists projects in PostgreSQL public.projects.
type ProjectRepository struct {
	pool *pgxpool.Pool
}

var (
	_ projects.Repository                 = (*ProjectRepository)(nil)
	_ projects.GuardedLifecycleRepository = (*ProjectRepository)(nil)
)

// NewProjectRepository constructs a PostgreSQL-backed projects.Repository.
func NewProjectRepository(pool *pgxpool.Pool) projects.Repository {
	return &ProjectRepository{pool: pool}
}

func scanProject(row pgx.Row) (projects.Project, error) {
	var p projects.Project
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
		return projects.Project{}, mapProjectPGError(err)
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
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: project not found (%s)", domain.ErrNotFound, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: project constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
}

// List returns active (or all) projects ordered newest first.
func (r *ProjectRepository) List(ctx context.Context, includeArchived bool) ([]projects.Project, error) {
	query := `SELECT ` + projectSelectCols + ` FROM public.projects`
	if !includeArchived {
		query += ` WHERE archived_at IS NULL`
	}
	query += ` ORDER BY created_at DESC, id DESC`

	rows, err := r.pool.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("projects: list: %w", mapProjectPGError(err))
	}
	defer rows.Close()

	out := make([]projects.Project, 0)
	for rows.Next() {
		p, scanErr := scanProject(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("projects: scan list row: %w", scanErr)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("projects: iterate list rows: %w", mapProjectPGError(err))
	}
	return out, nil
}

// CountActive returns the number of non-archived projects.
func (r *ProjectRepository) CountActive(ctx context.Context) (int, error) {
	var count int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&count); err != nil {
		return 0, fmt.Errorf("projects: count active: %w", mapProjectPGError(err))
	}
	return count, nil
}

// GetByID fetches one project by ID, optionally including archived rows.
func (r *ProjectRepository) GetByID(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error) {
	query := `SELECT ` + projectSelectCols + ` FROM public.projects WHERE id = $1`
	if !includeArchived {
		query += ` AND archived_at IS NULL`
	}
	return scanProject(r.pool.QueryRow(ctx, query, id))
}

// Create inserts a new project row and returns the persisted record.
func (r *ProjectRepository) Create(ctx context.Context, p projects.Project) (projects.Project, error) {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	name := domain.SanitizeNUL(p.Name)
	brandName := sanitizeStringPtr(p.BrandName)
	dom := sanitizeStringPtr(p.Domain)
	country := domain.SanitizeNUL(p.DefaultCountry)
	lang := domain.SanitizeNUL(p.DefaultLanguage)
	aiKW := sanitizeStringPtr(p.AIResearchKeywords)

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
func (r *ProjectRepository) TryCreateDefault(ctx context.Context) (*uuid.UUID, error) {
	id := uuid.New()
	var inserted uuid.UUID
	err := r.pool.QueryRow(ctx, `
		INSERT INTO public.projects (id, name, domain, default_country, location_code, default_language)
		VALUES ($1, 'Default', NULL, $2, $3, $4)
		ON CONFLICT DO NOTHING
		RETURNING id
	`, id, projects.DefaultCountry, projects.DefaultLocationCode, projects.DefaultLanguage).Scan(&inserted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("projects: try create default: %w", mapProjectPGError(err))
	}
	return &inserted, nil
}

// Update applies partial field updates to an active project.
func (r *ProjectRepository) Update(ctx context.Context, id uuid.UUID, patch projects.ProjectUpdate) (projects.Project, error) {
	setClauses := make([]string, 0, 8)
	args := make([]any, 0, 9)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if patch.Name != nil {
		setClauses = append(setClauses, "name = "+nextArg(domain.SanitizeNUL(*patch.Name)))
	}
	if patch.BrandName.Set {
		setClauses = append(setClauses, "brand_name = "+nextArg(sanitizeStringPtr(patch.BrandName.Value)))
	}
	if patch.Domain.Set {
		setClauses = append(setClauses, "domain = "+nextArg(sanitizeStringPtr(patch.Domain.Value)))
	}
	if patch.DefaultCountry != nil {
		setClauses = append(setClauses, "default_country = "+nextArg(domain.SanitizeNUL(*patch.DefaultCountry)))
	}
	if patch.LocationCode != nil {
		setClauses = append(setClauses, "location_code = "+nextArg(*patch.LocationCode))
	}
	if patch.DefaultLanguage != nil {
		setClauses = append(setClauses, "default_language = "+nextArg(domain.SanitizeNUL(*patch.DefaultLanguage)))
	}
	if patch.AIResearchKeywords.Set {
		setClauses = append(setClauses, "ai_research_keywords = "+nextArg(sanitizeStringPtr(patch.AIResearchKeywords.Value)))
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
func (r *ProjectRepository) Archive(ctx context.Context, id uuid.UUID) (projects.Project, error) {
	return r.ArchiveGuarded(ctx, id)
}

// ArchiveGuarded archives id inside an advisory-locked transaction so concurrent
// archive/delete operations cannot reduce active project count to zero.
func (r *ProjectRepository) ArchiveGuarded(ctx context.Context, id uuid.UUID) (projects.Project, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return projects.Project{}, fmt.Errorf("projects: begin archive tx: %w", mapProjectPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockProjectLifecycle); err != nil {
		return projects.Project{}, fmt.Errorf("projects: lock lifecycle: %w", mapProjectPGError(err))
	}

	var archivedAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT archived_at FROM public.projects WHERE id = $1 FOR UPDATE`, id).Scan(&archivedAt); err != nil {
		return projects.Project{}, mapProjectPGError(err)
	}
	if archivedAt != nil {
		return projects.Project{}, fmt.Errorf("%w: project is already archived", domain.ErrNotFound)
	}

	var activeCount int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&activeCount); err != nil {
		return projects.Project{}, fmt.Errorf("projects: count active in archive tx: %w", mapProjectPGError(err))
	}
	if activeCount <= 1 {
		return projects.Project{}, fmt.Errorf("%w: cannot archive the only active project", domain.ErrConflict)
	}

	proj, err := scanProject(tx.QueryRow(ctx, `
		UPDATE public.projects
		SET archived_at = NOW(), updated_at = NOW()
		WHERE id = $1 AND archived_at IS NULL
		RETURNING `+projectSelectCols, id))
	if err != nil {
		return projects.Project{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return projects.Project{}, fmt.Errorf("projects: commit archive tx: %w", mapProjectPGError(err))
	}
	return proj, nil
}

// Restore clears archived_at on a project, mapping singleton default index clashes to ErrConflict.
func (r *ProjectRepository) Restore(ctx context.Context, id uuid.UUID) (projects.Project, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return projects.Project{}, fmt.Errorf("projects: begin restore tx: %w", mapProjectPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockProjectLifecycle); err != nil {
		return projects.Project{}, fmt.Errorf("projects: lock lifecycle: %w", mapProjectPGError(err))
	}

	proj, err := scanProject(tx.QueryRow(ctx, `
		UPDATE public.projects
		SET archived_at = NULL, updated_at = NOW()
		WHERE id = $1
		RETURNING `+projectSelectCols, id))
	if err != nil {
		return projects.Project{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return projects.Project{}, fmt.Errorf("projects: commit restore tx: %w", mapProjectPGError(err))
	}
	return proj, nil
}

// Delete removes a project unconditionally (cascade-deleting all child rows).
func (r *ProjectRepository) Delete(ctx context.Context, id uuid.UUID) error {
	return r.DeleteGuarded(ctx, id, true)
}

// DeleteGuarded removes a project inside an advisory-locked transaction, refusing to
// delete the sole remaining active project unless force is true.
func (r *ProjectRepository) DeleteGuarded(ctx context.Context, id uuid.UUID, force bool) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("projects: begin delete tx: %w", mapProjectPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisoryLockProjectLifecycle); err != nil {
		return fmt.Errorf("projects: lock lifecycle: %w", mapProjectPGError(err))
	}

	var archivedAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT archived_at FROM public.projects WHERE id = $1 FOR UPDATE`, id).Scan(&archivedAt); err != nil {
		return mapProjectPGError(err)
	}

	if !force && archivedAt == nil {
		var activeCount int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&activeCount); err != nil {
			return fmt.Errorf("projects: count active in delete tx: %w", mapProjectPGError(err))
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
		return fmt.Errorf("projects: commit delete tx: %w", mapProjectPGError(err))
	}
	return nil
}
