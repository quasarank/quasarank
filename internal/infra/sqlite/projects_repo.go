package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const projectSelectCols = `
	id, name, brand_name, domain,
	default_country, location_code, default_language,
	ai_research_keywords, archived_at, created_at, updated_at
`

// ProjectRepository persists workspace projects in SQLite.
type ProjectRepository struct {
	db *DB
}

var (
	_ projects.Repository                 = (*ProjectRepository)(nil)
	_ projects.GuardedLifecycleRepository = (*ProjectRepository)(nil)
)

// NewProjectRepository constructs a SQLite-backed projects.Repository.
func NewProjectRepository(db *DB) projects.Repository {
	return &ProjectRepository{db: db}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanProject(row rowScanner) (projects.Project, error) {
	var (
		idStr      string
		name       string
		brandName  sql.NullString
		dom        sql.NullString
		country    string
		locCode    int
		lang       string
		aiKW       sql.NullString
		archivedAt sql.NullString
		createdStr string
		updatedStr string
	)
	if err := row.Scan(
		&idStr,
		&name,
		&brandName,
		&dom,
		&country,
		&locCode,
		&lang,
		&aiKW,
		&archivedAt,
		&createdStr,
		&updatedStr,
	); err != nil {
		return projects.Project{}, MapError(err, "project not found")
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return projects.Project{}, fmt.Errorf("%w: parse project id %q: %v", domain.ErrDatabase, idStr, err)
	}
	archivedPtr, err := ParseNullTime(archivedAt)
	if err != nil {
		return projects.Project{}, fmt.Errorf("%w: parse archived_at: %v", domain.ErrDatabase, err)
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return projects.Project{}, fmt.Errorf("%w: parse created_at: %v", domain.ErrDatabase, err)
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return projects.Project{}, fmt.Errorf("%w: parse updated_at: %v", domain.ErrDatabase, err)
	}

	return projects.Project{
		ID:                 id,
		Name:               name,
		BrandName:          nullStringPtr(brandName),
		Domain:             nullStringPtr(dom),
		DefaultCountry:     country,
		LocationCode:       locCode,
		DefaultLanguage:    lang,
		AIResearchKeywords: nullStringPtr(aiKW),
		ArchivedAt:         archivedPtr,
		CreatedAt:          createdAt,
		UpdatedAt:          updatedAt,
	}, nil
}

func nullStringPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func sanitizeNullableString(s *string) any {
	if s == nil {
		return nil
	}
	return domain.SanitizeNUL(*s)
}

// List returns active (or all) projects ordered newest first.
func (r *ProjectRepository) List(ctx context.Context, includeArchived bool) ([]projects.Project, error) {
	query := `SELECT ` + projectSelectCols + ` FROM projects`
	if !includeArchived {
		query += ` WHERE archived_at IS NULL`
	}
	query += ` ORDER BY created_at DESC, id DESC`

	rows, err := r.db.ReadDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("projects: list: %w", MapError(err, ""))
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
		return nil, fmt.Errorf("projects: iterate list rows: %w", MapError(err, ""))
	}
	return out, nil
}

// CountActive returns the number of non-archived projects.
func (r *ProjectRepository) CountActive(ctx context.Context) (int, error) {
	var count int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE archived_at IS NULL`).Scan(&count); err != nil {
		return 0, fmt.Errorf("projects: count active: %w", MapError(err, ""))
	}
	return count, nil
}

// GetByID fetches one project by ID, optionally including archived rows.
func (r *ProjectRepository) GetByID(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error) {
	query := `SELECT ` + projectSelectCols + ` FROM projects WHERE id = ?`
	if !includeArchived {
		query += ` AND archived_at IS NULL`
	}
	return scanProject(r.db.ReadDB().QueryRowContext(ctx, query, id.String()))
}

// Create inserts a new project row and returns the persisted record.
func (r *ProjectRepository) Create(ctx context.Context, p projects.Project) (projects.Project, error) {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	nowStr := FormatTime(time.Now().UTC())

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, fmt.Errorf("projects: begin create tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	created, err := scanProject(tx.QueryRowContext(ctx, `
		INSERT INTO projects (
			id, name, brand_name, domain,
			default_country, location_code, default_language,
			ai_research_keywords, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING `+projectSelectCols,
		p.ID.String(),
		domain.SanitizeNUL(p.Name),
		sanitizeNullableString(p.BrandName),
		sanitizeNullableString(p.Domain),
		domain.SanitizeNUL(p.DefaultCountry),
		p.LocationCode,
		domain.SanitizeNUL(p.DefaultLanguage),
		sanitizeNullableString(p.AIResearchKeywords),
		nowStr,
		nowStr,
	))
	if err != nil {
		return projects.Project{}, err
	}

	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("projects: commit create tx: %w", MapError(err, ""))
	}
	return created, nil
}

// TryCreateDefault idempotently inserts the cold-start ("Default", domain IS NULL) singleton row.
// Returns (nil, nil) when another concurrent caller already created it.
func (r *ProjectRepository) TryCreateDefault(ctx context.Context) (*uuid.UUID, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("projects: begin try create default tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	id := uuid.New()
	nowStr := FormatTime(time.Now().UTC())
	var insertedStr string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO projects (
			id, name, domain, default_country, location_code, default_language,
			created_at, updated_at
		)
		VALUES (?, 'Default', NULL, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING
		RETURNING id
	`, id.String(), projects.DefaultCountry, projects.DefaultLocationCode, projects.DefaultLanguage, nowStr, nowStr).Scan(&insertedStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("projects: try create default: %w", MapError(err, ""))
	}

	inserted, err := uuid.Parse(insertedStr)
	if err != nil {
		return nil, fmt.Errorf("%w: parse default project id %q: %v", domain.ErrDatabase, insertedStr, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("projects: commit try create default tx: %w", MapError(err, ""))
	}
	return &inserted, nil
}

// Update applies partial field updates to an active project.
func (r *ProjectRepository) Update(ctx context.Context, id uuid.UUID, patch projects.ProjectUpdate) (projects.Project, error) {
	setClauses := make([]string, 0, 8)
	args := make([]any, 0, 9)

	if patch.Name != nil {
		setClauses = append(setClauses, "name = ?")
		args = append(args, domain.SanitizeNUL(*patch.Name))
	}
	if patch.BrandName.Set {
		setClauses = append(setClauses, "brand_name = ?")
		args = append(args, sanitizeNullableString(patch.BrandName.Value))
	}
	if patch.Domain.Set {
		setClauses = append(setClauses, "domain = ?")
		args = append(args, sanitizeNullableString(patch.Domain.Value))
	}
	if patch.DefaultCountry != nil {
		setClauses = append(setClauses, "default_country = ?")
		args = append(args, domain.SanitizeNUL(*patch.DefaultCountry))
	}
	if patch.LocationCode != nil {
		setClauses = append(setClauses, "location_code = ?")
		args = append(args, *patch.LocationCode)
	}
	if patch.DefaultLanguage != nil {
		setClauses = append(setClauses, "default_language = ?")
		args = append(args, domain.SanitizeNUL(*patch.DefaultLanguage))
	}
	if patch.AIResearchKeywords.Set {
		setClauses = append(setClauses, "ai_research_keywords = ?")
		args = append(args, sanitizeNullableString(patch.AIResearchKeywords.Value))
	}

	if len(setClauses) == 0 {
		return r.GetByID(ctx, id, false)
	}

	nowStr := FormatTime(time.Now().UTC())
	setClauses = append(setClauses, "updated_at = ?")
	args = append(args, nowStr, id.String())

	query := `UPDATE projects SET ` + strings.Join(setClauses, ", ") +
		` WHERE id = ? AND archived_at IS NULL RETURNING ` + projectSelectCols

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, fmt.Errorf("projects: begin update tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	updated, err := scanProject(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		return projects.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("projects: commit update tx: %w", MapError(err, ""))
	}
	return updated, nil
}

// Archive soft-archives a project while atomically ensuring active count never drops to zero.
func (r *ProjectRepository) Archive(ctx context.Context, id uuid.UUID) (projects.Project, error) {
	return r.ArchiveGuarded(ctx, id)
}

// ArchiveGuarded archives id inside a BEGIN IMMEDIATE transaction so concurrent
// archive/delete operations cannot reduce active project count to zero.
func (r *ProjectRepository) ArchiveGuarded(ctx context.Context, id uuid.UUID) (projects.Project, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, fmt.Errorf("projects: begin archive tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var archivedAt sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM projects WHERE id = ?`, id.String()).Scan(&archivedAt); err != nil {
		return projects.Project{}, MapError(err, "project not found")
	}
	if archivedAt.Valid {
		return projects.Project{}, fmt.Errorf("%w: project is already archived", domain.ErrNotFound)
	}

	var activeCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE archived_at IS NULL`).Scan(&activeCount); err != nil {
		return projects.Project{}, fmt.Errorf("projects: count active in archive tx: %w", MapError(err, ""))
	}
	if activeCount <= 1 {
		return projects.Project{}, fmt.Errorf("%w: cannot archive the only active project", domain.ErrConflict)
	}

	nowStr := FormatTime(time.Now().UTC())
	proj, err := scanProject(tx.QueryRowContext(ctx, `
		UPDATE projects
		SET archived_at = ?, updated_at = ?
		WHERE id = ? AND archived_at IS NULL
		RETURNING `+projectSelectCols, nowStr, nowStr, id.String()))
	if err != nil {
		return projects.Project{}, err
	}

	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("projects: commit archive tx: %w", MapError(err, ""))
	}
	return proj, nil
}

// Restore clears archived_at on a project, mapping singleton default index clashes to ErrConflict.
func (r *ProjectRepository) Restore(ctx context.Context, id uuid.UUID) (projects.Project, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, fmt.Errorf("projects: begin restore tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	nowStr := FormatTime(time.Now().UTC())
	proj, err := scanProject(tx.QueryRowContext(ctx, `
		UPDATE projects
		SET archived_at = NULL, updated_at = ?
		WHERE id = ?
		RETURNING `+projectSelectCols, nowStr, id.String()))
	if err != nil {
		return projects.Project{}, err
	}

	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("projects: commit restore tx: %w", MapError(err, ""))
	}
	return proj, nil
}

// Delete removes a project unconditionally (cascade-deleting all child rows).
func (r *ProjectRepository) Delete(ctx context.Context, id uuid.UUID) error {
	return r.DeleteGuarded(ctx, id, true)
}

// DeleteGuarded removes a project inside a BEGIN IMMEDIATE transaction, refusing to
// delete the sole remaining active project unless force is true.
func (r *ProjectRepository) DeleteGuarded(ctx context.Context, id uuid.UUID, force bool) error {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("projects: begin delete tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var archivedAt sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM projects WHERE id = ?`, id.String()).Scan(&archivedAt); err != nil {
		return MapError(err, "project not found")
	}

	if !force && !archivedAt.Valid {
		var activeCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE archived_at IS NULL`).Scan(&activeCount); err != nil {
			return fmt.Errorf("projects: count active in delete tx: %w", MapError(err, ""))
		}
		if activeCount <= 1 {
			return fmt.Errorf("%w: cannot delete the only active project without force", domain.ErrConflict)
		}
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id.String())
	if err != nil {
		return MapError(err, "project not found")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("projects: delete rows affected: %w", MapError(err, ""))
	}
	if affected == 0 {
		return fmt.Errorf("%w: project not found", domain.ErrNotFound)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("projects: commit delete tx: %w", MapError(err, ""))
	}
	return nil
}
