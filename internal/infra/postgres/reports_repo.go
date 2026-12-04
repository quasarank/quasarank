package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
)

// reportMetaSelectPG builds the HTML-free report metadata projection. It never
// names html or share_token_enc (spec 4.1 No-HTML-on-List).
func reportMetaSelectPG(alias string) string {
	return alias + "id, " + alias + "project_id, " + alias + "title, " + alias + "description, " +
		alias + "size_bytes, " + alias + "skill, " + alias + "template_id, " + alias + "created_by, (" +
		alias + "share_token_hash IS NOT NULL), " + alias + "shared_at, " + alias + "created_at, " + alias + "updated_at"
}

// reportActiveFromPG joins reports to their project and hides archived projects.
const reportActiveFromPG = ` FROM public.reports r JOIN public.projects p ON p.id = r.project_id AND p.archived_at IS NULL`

var (
	reportMetaReturningPG = reportMetaSelectPG("")
	reportListPG          = `SELECT ` + reportMetaSelectPG("r.") + reportActiveFromPG +
		` WHERE r.project_id = $1 ORDER BY r.updated_at DESC, r.id DESC LIMIT $2 OFFSET $3`
	reportDetailMetaPG = `SELECT ` + reportMetaSelectPG("r.") + `, r.share_token_enc` + reportActiveFromPG +
		` WHERE r.project_id = $1 AND r.id = $2`
	reportDetailHTMLPG = `SELECT ` + reportMetaSelectPG("r.") + `, r.share_token_enc, r.html` + reportActiveFromPG +
		` WHERE r.project_id = $1 AND r.id = $2`
)

const reportTemplateColsPG = `id, project_id, name, description, instructions, html_template,
	created_by, is_builtin, created_at, updated_at`

const reportNotFoundMsgPG = "report not found"

const reportTemplateNotFoundMsgPG = "report template not found"

// ReportRepository implements reports.ReportRepository over PostgreSQL public.reports.
type ReportRepository struct {
	pool *pgxpool.Pool
}

// ReportTemplateRepository implements reports.TemplateRepository over PostgreSQL public.report_templates.
type ReportTemplateRepository struct {
	pool *pgxpool.Pool
}

var (
	_ reports.ReportRepository   = (*ReportRepository)(nil)
	_ reports.TemplateRepository = (*ReportTemplateRepository)(nil)
)

// NewReportRepository constructs a PostgreSQL-backed reports.ReportRepository.
func NewReportRepository(pool *pgxpool.Pool) reports.ReportRepository {
	return &ReportRepository{pool: pool}
}

// NewReportTemplateRepository constructs a PostgreSQL-backed reports.TemplateRepository.
func NewReportTemplateRepository(pool *pgxpool.Pool) reports.TemplateRepository {
	return &ReportTemplateRepository{pool: pool}
}

// reportErrNounPG names reports in mapRepoPGError constraint messages.
const reportErrNounPG = "report"

func reportRequireTimePG(t time.Time, field string) (time.Time, error) {
	if t.IsZero() {
		return time.Time{}, fmt.Errorf("%w: report %s is required", domain.ErrValidation, field)
	}
	return t.UTC(), nil
}

func reportNullStringPG(s *string) *string {
	if s == nil {
		return nil
	}
	v := domain.SanitizeNUL(*s)
	return &v
}

func reportUTCPtrPG(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

// scanReportMetaPG scans the reportMetaSelectPG projection followed by extra destinations.
func scanReportMetaPG(row pgx.Row, extra ...any) (reports.ReportMetadata, error) {
	var (
		m  reports.ReportMetadata
		by string
	)
	dest := []any{
		&m.ID, &m.ProjectID, &m.Title, &m.Description, &m.SizeBytes, &m.Skill, &m.TemplateID, &by,
		&m.Shared, &m.SharedAt, &m.CreatedAt, &m.UpdatedAt,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return reports.ReportMetadata{}, err
	}
	m.CreatedBy = reports.CreatedBy(by)
	m.SharedAt = reportUTCPtrPG(m.SharedAt)
	m.CreatedAt = m.CreatedAt.UTC()
	m.UpdatedAt = m.UpdatedAt.UTC()
	return m, nil
}

func scanReportTemplatePG(row pgx.Row) (reports.ReportTemplate, error) {
	var (
		t  reports.ReportTemplate
		by string
	)
	if err := row.Scan(&t.ID, &t.ProjectID, &t.Name, &t.Description, &t.Instructions, &t.HTMLTemplate,
		&by, &t.IsBuiltin, &t.CreatedAt, &t.UpdatedAt); err != nil {
		return reports.ReportTemplate{}, err
	}
	t.CreatedBy = reports.CreatedBy(by)
	t.CreatedAt = t.CreatedAt.UTC()
	t.UpdatedAt = t.UpdatedAt.UTC()
	return t, nil
}

// ---------------------------------------------------------------------------
// Reports
// ---------------------------------------------------------------------------

// Insert stores a new report. size_bytes is recomputed from the NUL-sanitized
// html so it always matches the stored octet length.
func (r *ReportRepository) Insert(ctx context.Context, rec reports.ReportRecord) (reports.ReportMetadata, error) {
	createdAt, err := reportRequireTimePG(rec.CreatedAt, "created_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	updatedAt, err := reportRequireTimePG(rec.UpdatedAt, "updated_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	html := domain.SanitizeNUL(rec.HTML)
	meta, err := scanReportMetaPG(r.pool.QueryRow(ctx, `
		INSERT INTO public.reports (
			id, project_id, title, description, html, size_bytes, skill, template_id,
			created_by, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING `+reportMetaReturningPG,
		rec.ID, rec.ProjectID, domain.SanitizeNUL(rec.Title), domain.SanitizeNUL(rec.Description),
		html, len(html), reportNullStringPG(rec.Skill), rec.TemplateID,
		domain.SanitizeNUL(string(rec.CreatedBy)), createdAt, updatedAt))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoPGError(reportErrNounPG, err, "project or report template not found")
	}
	return meta, nil
}

// Update rewrites the content columns and updated_at of a report in projectID.
func (r *ReportRepository) Update(ctx context.Context, rec reports.ReportRecord) (reports.ReportMetadata, error) {
	updatedAt, err := reportRequireTimePG(rec.UpdatedAt, "updated_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	html := domain.SanitizeNUL(rec.HTML)
	meta, err := scanReportMetaPG(r.pool.QueryRow(ctx, `
		UPDATE public.reports SET
			title = $1, description = $2, html = $3, size_bytes = $4, skill = $5, template_id = $6, updated_at = $7
		WHERE id = $8 AND project_id = $9
		RETURNING `+reportMetaReturningPG,
		domain.SanitizeNUL(rec.Title), domain.SanitizeNUL(rec.Description), html, len(html),
		reportNullStringPG(rec.Skill), rec.TemplateID, updatedAt, rec.ID, rec.ProjectID))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoPGError(reportErrNounPG, err, reportNotFoundMsgPG)
	}
	return meta, nil
}

// Delete removes the report scoped to projectID.
func (r *ReportRepository) Delete(ctx context.Context, projectID, reportID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM public.reports WHERE id = $1 AND project_id = $2`, reportID, projectID)
	if err != nil {
		return mapRepoPGError(reportErrNounPG, err, reportNotFoundMsgPG)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, reportNotFoundMsgPG)
	}
	return nil
}

// GetDetail returns metadata and share_token_enc, plus html only when includeHTML.
func (r *ReportRepository) GetDetail(ctx context.Context, projectID, reportID uuid.UUID, includeHTML bool) (reports.ReportRow, error) {
	var (
		out  reports.ReportRow
		html *string
		err  error
	)
	if includeHTML {
		out.ReportMetadata, err = scanReportMetaPG(r.pool.QueryRow(ctx, reportDetailHTMLPG, projectID, reportID),
			&out.ShareTokenEnc, &html)
	} else {
		out.ReportMetadata, err = scanReportMetaPG(r.pool.QueryRow(ctx, reportDetailMetaPG, projectID, reportID),
			&out.ShareTokenEnc)
	}
	if err != nil {
		return reports.ReportRow{}, mapRepoPGError(reportErrNounPG, err, reportNotFoundMsgPG)
	}
	out.HTML = html
	return out, nil
}

// FindIDByTitle matches lower(btrim(title)) within the project.
func (r *ReportRepository) FindIDByTitle(ctx context.Context, projectID uuid.UUID, title string) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx, `
		SELECT id FROM public.reports WHERE project_id = $1 AND lower(btrim(title)) = lower(btrim($2))
	`, projectID, domain.SanitizeNUL(title)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, mapRepoPGError(reportErrNounPG, err, "")
	}
	return id, true, nil
}

// List returns HTML-free metadata ordered by updated_at DESC, id DESC.
func (r *ReportRepository) List(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]reports.ReportMetadata, error) {
	rows, err := r.pool.Query(ctx, reportListPG, projectID, limit, offset)
	if err != nil {
		return nil, mapRepoPGError(reportErrNounPG, err, "")
	}
	defer rows.Close()
	out := []reports.ReportMetadata{}
	for rows.Next() {
		m, err := scanReportMetaPG(rows)
		if err != nil {
			return nil, mapRepoPGError(reportErrNounPG, err, "")
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoPGError(reportErrNounPG, err, "")
	}
	return out, nil
}

// Count returns the number of reports in the project.
func (r *ReportRepository) Count(ctx context.Context, projectID uuid.UUID) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.reports WHERE project_id = $1`, projectID).Scan(&n); err != nil {
		return 0, mapRepoPGError(reportErrNounPG, err, "")
	}
	return n, nil
}

// SumSizeBytes returns the workspace-wide SUM(size_bytes) without reading html.
func (r *ReportRepository) SumSizeBytes(ctx context.Context) (int64, error) {
	var n int64
	if err := r.pool.QueryRow(ctx, `SELECT COALESCE(SUM(size_bytes), 0)::bigint FROM public.reports`).Scan(&n); err != nil {
		return 0, mapRepoPGError(reportErrNounPG, err, "")
	}
	return n, nil
}

// SetShare stores the token hash and ciphertext and stamps shared_at. updated_at is untouched.
func (r *ReportRepository) SetShare(ctx context.Context, projectID, reportID uuid.UUID, tokenHash, tokenEnc string, sharedAt time.Time) (reports.ReportMetadata, error) {
	at, err := reportRequireTimePG(sharedAt, "shared_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	meta, err := scanReportMetaPG(r.pool.QueryRow(ctx, `
		UPDATE public.reports SET share_token_hash = $1, share_token_enc = $2, shared_at = $3
		WHERE id = $4 AND project_id = $5
		RETURNING `+reportMetaReturningPG,
		domain.SanitizeNUL(tokenHash), domain.SanitizeNUL(tokenEnc), at, reportID, projectID))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoPGError(reportErrNounPG, err, reportNotFoundMsgPG)
	}
	return meta, nil
}

// ClearShare nulls the share columns. It is idempotent and never touches updated_at.
func (r *ReportRepository) ClearShare(ctx context.Context, projectID, reportID uuid.UUID) (reports.ReportMetadata, error) {
	meta, err := scanReportMetaPG(r.pool.QueryRow(ctx, `
		UPDATE public.reports SET share_token_hash = NULL, share_token_enc = NULL, shared_at = NULL
		WHERE id = $1 AND project_id = $2
		RETURNING `+reportMetaReturningPG, reportID, projectID))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoPGError(reportErrNounPG, err, reportNotFoundMsgPG)
	}
	return meta, nil
}

// GetDocumentByID returns the html of a report whose project is not archived.
func (r *ReportRepository) GetDocumentByID(ctx context.Context, reportID uuid.UUID) (reports.ReportDocument, error) {
	return r.getDocument(ctx, `SELECT r.id, r.project_id, r.html`+reportActiveFromPG+` WHERE r.id = $1`, reportID)
}

// GetByShareTokenHash returns the shared report whose project is not archived.
func (r *ReportRepository) GetByShareTokenHash(ctx context.Context, hash string) (reports.ReportDocument, error) {
	return r.getDocument(ctx, `SELECT r.id, r.project_id, r.html`+reportActiveFromPG+` WHERE r.share_token_hash = $1`,
		domain.SanitizeNUL(hash))
}

func (r *ReportRepository) getDocument(ctx context.Context, query string, arg any) (reports.ReportDocument, error) {
	var doc reports.ReportDocument
	if err := r.pool.QueryRow(ctx, query, arg).Scan(&doc.ID, &doc.ProjectID, &doc.HTML); err != nil {
		return reports.ReportDocument{}, mapRepoPGError(reportErrNounPG, err, reportNotFoundMsgPG)
	}
	return doc, nil
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

// ListVisible returns the built-ins in ID order, then the project's templates
// ordered by updated_at DESC, id DESC.
func (r *ReportTemplateRepository) ListVisible(ctx context.Context, projectID uuid.UUID) ([]reports.ReportTemplate, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+reportTemplateColsPG+` FROM public.report_templates
		WHERE is_builtin = TRUE OR project_id = $1
		ORDER BY is_builtin DESC, CASE WHEN is_builtin THEN id END ASC, updated_at DESC, id DESC
	`, projectID)
	if err != nil {
		return nil, mapRepoPGError(reportErrNounPG, err, "")
	}
	defer rows.Close()
	out := []reports.ReportTemplate{}
	for rows.Next() {
		t, err := scanReportTemplatePG(rows)
		if err != nil {
			return nil, mapRepoPGError(reportErrNounPG, err, "")
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoPGError(reportErrNounPG, err, "")
	}
	return out, nil
}

// Get returns any template, built-in or project-scoped.
func (r *ReportTemplateRepository) Get(ctx context.Context, templateID uuid.UUID) (reports.ReportTemplate, error) {
	t, err := scanReportTemplatePG(r.pool.QueryRow(ctx,
		`SELECT `+reportTemplateColsPG+` FROM public.report_templates WHERE id = $1`, templateID))
	if err != nil {
		return reports.ReportTemplate{}, mapRepoPGError(reportErrNounPG, err, reportTemplateNotFoundMsgPG)
	}
	return t, nil
}

// FindIDByName matches lower(btrim(name)) among the project's own templates.
func (r *ReportTemplateRepository) FindIDByName(ctx context.Context, projectID uuid.UUID, name string) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx, `
		SELECT id FROM public.report_templates
		WHERE project_id = $1 AND is_builtin = FALSE AND lower(btrim(name)) = lower(btrim($2))
	`, projectID, domain.SanitizeNUL(name)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, mapRepoPGError(reportErrNounPG, err, "")
	}
	return id, true, nil
}

// CountProject counts the project's own (non-built-in) templates.
func (r *ReportTemplateRepository) CountProject(ctx context.Context, projectID uuid.UUID) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM public.report_templates WHERE project_id = $1 AND is_builtin = FALSE
	`, projectID).Scan(&n); err != nil {
		return 0, mapRepoPGError(reportErrNounPG, err, "")
	}
	return n, nil
}

// Insert stores a project template. Built-ins are seeded by migration only.
func (r *ReportTemplateRepository) Insert(ctx context.Context, tmpl reports.ReportTemplate) (reports.ReportTemplate, error) {
	if tmpl.ProjectID == nil || tmpl.IsBuiltin {
		return reports.ReportTemplate{}, fmt.Errorf("%w: report template must belong to a project", domain.ErrValidation)
	}
	createdAt, err := reportRequireTimePG(tmpl.CreatedAt, "template created_at")
	if err != nil {
		return reports.ReportTemplate{}, err
	}
	updatedAt, err := reportRequireTimePG(tmpl.UpdatedAt, "template updated_at")
	if err != nil {
		return reports.ReportTemplate{}, err
	}
	out, err := scanReportTemplatePG(r.pool.QueryRow(ctx, `
		INSERT INTO public.report_templates (
			id, project_id, name, description, instructions, html_template,
			created_by, is_builtin, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, FALSE, $8, $9)
		RETURNING `+reportTemplateColsPG,
		tmpl.ID, *tmpl.ProjectID, domain.SanitizeNUL(tmpl.Name), domain.SanitizeNUL(tmpl.Description),
		domain.SanitizeNUL(tmpl.Instructions), domain.SanitizeNUL(tmpl.HTMLTemplate),
		domain.SanitizeNUL(string(tmpl.CreatedBy)), createdAt, updatedAt))
	if err != nil {
		return reports.ReportTemplate{}, mapRepoPGError(reportErrNounPG, err, "project not found")
	}
	return out, nil
}

// Update rewrites a project template's editable columns and updated_at.
func (r *ReportTemplateRepository) Update(ctx context.Context, tmpl reports.ReportTemplate) (reports.ReportTemplate, error) {
	if tmpl.ProjectID == nil {
		return reports.ReportTemplate{}, fmt.Errorf("%w: %s", domain.ErrNotFound, reportTemplateNotFoundMsgPG)
	}
	updatedAt, err := reportRequireTimePG(tmpl.UpdatedAt, "template updated_at")
	if err != nil {
		return reports.ReportTemplate{}, err
	}
	out, err := scanReportTemplatePG(r.pool.QueryRow(ctx, `
		UPDATE public.report_templates SET
			name = $1, description = $2, instructions = $3, html_template = $4, updated_at = $5
		WHERE id = $6 AND project_id = $7 AND is_builtin = FALSE
		RETURNING `+reportTemplateColsPG,
		domain.SanitizeNUL(tmpl.Name), domain.SanitizeNUL(tmpl.Description), domain.SanitizeNUL(tmpl.Instructions),
		domain.SanitizeNUL(tmpl.HTMLTemplate), updatedAt, tmpl.ID, *tmpl.ProjectID))
	if err != nil {
		return reports.ReportTemplate{}, mapRepoPGError(reportErrNounPG, err, reportTemplateNotFoundMsgPG)
	}
	return out, nil
}

// Delete removes a project template scoped to projectID; built-ins never match.
func (r *ReportTemplateRepository) Delete(ctx context.Context, projectID, templateID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM public.report_templates WHERE id = $1 AND project_id = $2 AND is_builtin = FALSE
	`, templateID, projectID)
	if err != nil {
		return mapRepoPGError(reportErrNounPG, err, reportTemplateNotFoundMsgPG)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, reportTemplateNotFoundMsgPG)
	}
	return nil
}
