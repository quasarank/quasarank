package reports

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

// ReportRepository persists reports. Implementations live in the infra
// packages; this package never imports a database driver.
//
// Every project-scoped method answers domain.ErrNotFound when the report does
// not belong to projectID. List, Count and SumSizeBytes never read the html
// column, and nothing but GetDetail returns share_token_enc. The repository
// only ever receives the share token hash and ciphertext, never the raw token.
type ReportRepository interface {
	// Insert stores a new report with the ID, timestamps and size the service set.
	Insert(ctx context.Context, rec ReportRecord) (ReportMetadata, error)
	// Update rewrites title, description, html, size_bytes, skill, template_id
	// and updated_at. It never touches created_by, created_at or share state.
	Update(ctx context.Context, rec ReportRecord) (ReportMetadata, error)
	// Delete removes the report scoped to projectID.
	Delete(ctx context.Context, projectID, reportID uuid.UUID) error

	// GetDetail returns the report metadata, its share_token_enc and, only when
	// includeHTML is true, its html.
	GetDetail(ctx context.Context, projectID, reportID uuid.UUID, includeHTML bool) (ReportRow, error)
	// FindIDByTitle matches lower(btrim(title)) within the project.
	FindIDByTitle(ctx context.Context, projectID uuid.UUID, title string) (uuid.UUID, bool, error)
	// List returns metadata ordered by updated_at DESC, id DESC.
	List(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]ReportMetadata, error)
	// Count returns the number of reports in the project.
	Count(ctx context.Context, projectID uuid.UUID) (int, error)
	// SumSizeBytes returns SUM(size_bytes) across every report in the workspace.
	SumSizeBytes(ctx context.Context) (int64, error)

	// SetShare stores the token hash and ciphertext and stamps shared_at
	// without modifying updated_at.
	SetShare(ctx context.Context, projectID, reportID uuid.UUID, tokenHash, tokenEnc string, sharedAt time.Time) (ReportMetadata, error)
	// ClearShare nulls share_token_hash, share_token_enc and shared_at. It is idempotent.
	ClearShare(ctx context.Context, projectID, reportID uuid.UUID) (ReportMetadata, error)

	// GetDocumentByID returns a report whose project is not archived.
	GetDocumentByID(ctx context.Context, reportID uuid.UUID) (ReportDocument, error)
	// GetByShareTokenHash returns the shared report whose project is not archived.
	GetByShareTokenHash(ctx context.Context, hash string) (ReportDocument, error)
}

// TemplateRepository persists report templates. Get answers domain.ErrNotFound
// for an unknown ID; ownership checks are the service's job.
type TemplateRepository interface {
	// ListVisible returns the built-ins first, then the project's templates
	// ordered by updated_at DESC, id DESC.
	ListVisible(ctx context.Context, projectID uuid.UUID) ([]ReportTemplate, error)
	// Get returns any template, built-in or project-scoped.
	Get(ctx context.Context, templateID uuid.UUID) (ReportTemplate, error)
	// FindIDByName matches lower(btrim(name)) among the project's own templates.
	FindIDByName(ctx context.Context, projectID uuid.UUID, name string) (uuid.UUID, bool, error)
	// CountProject counts the project's own (non-built-in) templates.
	CountProject(ctx context.Context, projectID uuid.UUID) (int, error)
	// Insert stores a project template with the ID and timestamps the service set.
	Insert(ctx context.Context, tmpl ReportTemplate) (ReportTemplate, error)
	// Update rewrites name, description, instructions, html_template and
	// updated_at of a project template.
	Update(ctx context.Context, tmpl ReportTemplate) (ReportTemplate, error)
	// Delete removes a project template scoped to projectID.
	Delete(ctx context.Context, projectID, templateID uuid.UUID) error
}
