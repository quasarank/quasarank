package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
)

// reportMetaSelectSQ builds the HTML-free report metadata projection. It never
// names html or share_token_enc (spec 4.1 No-HTML-on-List).
func reportMetaSelectSQ(alias string) string {
	return alias + "id, " + alias + "project_id, " + alias + "title, " + alias + "description, " +
		alias + "size_bytes, " + alias + "skill, " + alias + "template_id, " + alias + "created_by, (" +
		alias + "share_token_hash IS NOT NULL), " + alias + "shared_at, " + alias + "created_at, " + alias + "updated_at"
}

// reportActiveFromSQ joins reports to their project and hides archived projects.
const reportActiveFromSQ = ` FROM reports r JOIN projects p ON p.id = r.project_id AND p.archived_at IS NULL`

var (
	reportMetaReturningSQ = reportMetaSelectSQ("")
	reportListSQ          = `SELECT ` + reportMetaSelectSQ("r.") + reportActiveFromSQ +
		` WHERE r.project_id = ? ORDER BY r.updated_at DESC, r.id DESC LIMIT ? OFFSET ?`
	reportDetailMetaSQ = `SELECT ` + reportMetaSelectSQ("r.") + `, r.share_token_enc` + reportActiveFromSQ +
		` WHERE r.project_id = ? AND r.id = ?`
	reportDetailHTMLSQ = `SELECT ` + reportMetaSelectSQ("r.") + `, r.share_token_enc, r.html` + reportActiveFromSQ +
		` WHERE r.project_id = ? AND r.id = ?`
)

const reportTemplateColsSQ = `id, project_id, name, description, instructions, html_template,
	created_by, is_builtin, created_at, updated_at`

const reportNotFoundMsg = "report not found"

const reportTemplateNotFoundMsg = "report template not found"

// ReportRepository implements reports.ReportRepository over SQLite WAL.
type ReportRepository struct {
	db *DB
}

// ReportTemplateRepository implements reports.TemplateRepository over SQLite WAL.
type ReportTemplateRepository struct {
	db *DB
}

var (
	_ reports.ReportRepository   = (*ReportRepository)(nil)
	_ reports.TemplateRepository = (*ReportTemplateRepository)(nil)
)

// NewReportRepository constructs a SQLite-backed reports.ReportRepository.
func NewReportRepository(db *DB) reports.ReportRepository {
	return &ReportRepository{db: db}
}

// NewReportTemplateRepository constructs a SQLite-backed reports.TemplateRepository.
func NewReportTemplateRepository(db *DB) reports.TemplateRepository {
	return &ReportTemplateRepository{db: db}
}

func reportRequireTimeSQ(t time.Time, field string) (string, error) {
	if t.IsZero() {
		return "", fmt.Errorf("%w: report %s is required", domain.ErrValidation, field)
	}
	return FormatTime(t), nil
}

func reportNullStringSQ(s *string) any {
	if s == nil {
		return nil
	}
	return domain.SanitizeNUL(*s)
}

func reportNullUUIDSQ(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

func reportParseUUIDSQ(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: parse uuid %q: %v", domain.ErrDatabase, raw, err)
	}
	return id, nil
}

func reportParseNullUUIDSQ(ns sql.NullString) (*uuid.UUID, error) {
	if !ns.Valid {
		return nil, nil
	}
	id, err := reportParseUUIDSQ(ns.String)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// scanReportMetaSQ scans the reportMetaSelectSQ projection followed by extra destinations.
func scanReportMetaSQ(row rowScanner, extra ...any) (reports.ReportMetadata, error) {
	var (
		m                      reports.ReportMetadata
		idStr, projStr, by     string
		skill, tmplID, shared  sql.NullString
		isShared               int
		createdStr, updatedStr string
	)
	dest := []any{
		&idStr, &projStr, &m.Title, &m.Description, &m.SizeBytes, &skill, &tmplID, &by,
		&isShared, &shared, &createdStr, &updatedStr,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return reports.ReportMetadata{}, err
	}
	var err error
	if m.ID, err = reportParseUUIDSQ(idStr); err != nil {
		return reports.ReportMetadata{}, err
	}
	if m.ProjectID, err = reportParseUUIDSQ(projStr); err != nil {
		return reports.ReportMetadata{}, err
	}
	if m.TemplateID, err = reportParseNullUUIDSQ(tmplID); err != nil {
		return reports.ReportMetadata{}, err
	}
	if skill.Valid {
		v := skill.String
		m.Skill = &v
	}
	m.CreatedBy = reports.CreatedBy(by)
	m.Shared = isShared == 1
	if m.SharedAt, err = ParseNullTime(shared); err != nil {
		return reports.ReportMetadata{}, err
	}
	if m.CreatedAt, err = ParseTime(createdStr); err != nil {
		return reports.ReportMetadata{}, err
	}
	if m.UpdatedAt, err = ParseTime(updatedStr); err != nil {
		return reports.ReportMetadata{}, err
	}
	return m, nil
}

func scanReportTemplateSQ(row rowScanner) (reports.ReportTemplate, error) {
	var (
		t                      reports.ReportTemplate
		idStr, by              string
		projStr                sql.NullString
		isBuiltin              int
		createdStr, updatedStr string
	)
	if err := row.Scan(&idStr, &projStr, &t.Name, &t.Description, &t.Instructions, &t.HTMLTemplate,
		&by, &isBuiltin, &createdStr, &updatedStr); err != nil {
		return reports.ReportTemplate{}, err
	}
	var err error
	if t.ID, err = reportParseUUIDSQ(idStr); err != nil {
		return reports.ReportTemplate{}, err
	}
	if t.ProjectID, err = reportParseNullUUIDSQ(projStr); err != nil {
		return reports.ReportTemplate{}, err
	}
	t.CreatedBy = reports.CreatedBy(by)
	t.IsBuiltin = isBuiltin == 1
	if t.CreatedAt, err = ParseTime(createdStr); err != nil {
		return reports.ReportTemplate{}, err
	}
	if t.UpdatedAt, err = ParseTime(updatedStr); err != nil {
		return reports.ReportTemplate{}, err
	}
	return t, nil
}

// ---------------------------------------------------------------------------
// Reports
// ---------------------------------------------------------------------------

// Insert stores a new report. size_bytes is recomputed from the NUL-sanitized
// html so it always matches the stored octet length.
func (r *ReportRepository) Insert(ctx context.Context, rec reports.ReportRecord) (reports.ReportMetadata, error) {
	createdAt, err := reportRequireTimeSQ(rec.CreatedAt, "created_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	updatedAt, err := reportRequireTimeSQ(rec.UpdatedAt, "updated_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	html := domain.SanitizeNUL(rec.HTML)
	meta, err := scanReportMetaSQ(r.db.WriteDB().QueryRowContext(ctx, `
		INSERT INTO reports (
			id, project_id, title, description, html, size_bytes, skill, template_id,
			created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING `+reportMetaReturningSQ,
		rec.ID.String(), rec.ProjectID.String(), domain.SanitizeNUL(rec.Title), domain.SanitizeNUL(rec.Description),
		html, len(html), reportNullStringSQ(rec.Skill), reportNullUUIDSQ(rec.TemplateID),
		domain.SanitizeNUL(string(rec.CreatedBy)), createdAt, updatedAt))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoSQError(err, "project or report template not found")
	}
	return meta, nil
}

// Update rewrites the content columns and updated_at of a report in projectID.
func (r *ReportRepository) Update(ctx context.Context, rec reports.ReportRecord) (reports.ReportMetadata, error) {
	updatedAt, err := reportRequireTimeSQ(rec.UpdatedAt, "updated_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	html := domain.SanitizeNUL(rec.HTML)
	meta, err := scanReportMetaSQ(r.db.WriteDB().QueryRowContext(ctx, `
		UPDATE reports SET
			title = ?, description = ?, html = ?, size_bytes = ?, skill = ?, template_id = ?, updated_at = ?
		WHERE id = ? AND project_id = ?
		RETURNING `+reportMetaReturningSQ,
		domain.SanitizeNUL(rec.Title), domain.SanitizeNUL(rec.Description), html, len(html),
		reportNullStringSQ(rec.Skill), reportNullUUIDSQ(rec.TemplateID), updatedAt,
		rec.ID.String(), rec.ProjectID.String()))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoSQError(err, reportNotFoundMsg)
	}
	return meta, nil
}

// Delete removes the report scoped to projectID.
func (r *ReportRepository) Delete(ctx context.Context, projectID, reportID uuid.UUID) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `DELETE FROM reports WHERE id = ? AND project_id = ?`,
		reportID.String(), projectID.String())
	if err != nil {
		return mapRepoSQError(err, reportNotFoundMsg)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapRepoSQError(err, reportNotFoundMsg)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, reportNotFoundMsg)
	}
	return nil
}

// GetDetail returns metadata and share_token_enc, plus html only when includeHTML.
func (r *ReportRepository) GetDetail(ctx context.Context, projectID, reportID uuid.UUID, includeHTML bool) (reports.ReportRow, error) {
	var (
		out  reports.ReportRow
		enc  sql.NullString
		html sql.NullString
		err  error
	)
	if includeHTML {
		out.ReportMetadata, err = scanReportMetaSQ(r.db.ReadDB().QueryRowContext(ctx, reportDetailHTMLSQ,
			projectID.String(), reportID.String()), &enc, &html)
	} else {
		out.ReportMetadata, err = scanReportMetaSQ(r.db.ReadDB().QueryRowContext(ctx, reportDetailMetaSQ,
			projectID.String(), reportID.String()), &enc)
	}
	if err != nil {
		return reports.ReportRow{}, mapRepoSQError(err, reportNotFoundMsg)
	}
	if enc.Valid {
		v := enc.String
		out.ShareTokenEnc = &v
	}
	if includeHTML && html.Valid {
		v := html.String
		out.HTML = &v
	}
	return out, nil
}

// FindIDByTitle matches lower(trim(title)) within the project.
func (r *ReportRepository) FindIDByTitle(ctx context.Context, projectID uuid.UUID, title string) (uuid.UUID, bool, error) {
	var idStr string
	err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT id FROM reports WHERE project_id = ? AND lower(trim(title)) = lower(trim(?))
	`, projectID.String(), domain.SanitizeNUL(title)).Scan(&idStr)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, mapRepoSQError(err, "")
	}
	id, err := reportParseUUIDSQ(idStr)
	if err != nil {
		return uuid.Nil, false, err
	}
	return id, true, nil
}

// List returns HTML-free metadata ordered by updated_at DESC, id DESC.
func (r *ReportRepository) List(ctx context.Context, projectID uuid.UUID, limit, offset int) ([]reports.ReportMetadata, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, reportListSQ, projectID.String(), limit, offset)
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	defer func() { _ = rows.Close() }()
	out := []reports.ReportMetadata{}
	for rows.Next() {
		m, err := scanReportMetaSQ(rows)
		if err != nil {
			return nil, mapRepoSQError(err, "")
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return out, nil
}

// Count returns the number of reports in the project.
func (r *ReportRepository) Count(ctx context.Context, projectID uuid.UUID) (int, error) {
	var n int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM reports WHERE project_id = ?`,
		projectID.String()).Scan(&n); err != nil {
		return 0, mapRepoSQError(err, "")
	}
	return n, nil
}

// SumSizeBytes returns the workspace-wide SUM(size_bytes) without reading html.
func (r *ReportRepository) SumSizeBytes(ctx context.Context) (int64, error) {
	var n int64
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM reports`).Scan(&n); err != nil {
		return 0, mapRepoSQError(err, "")
	}
	return n, nil
}

// SetShare stores the token hash and ciphertext and stamps shared_at. updated_at is untouched.
func (r *ReportRepository) SetShare(ctx context.Context, projectID, reportID uuid.UUID, tokenHash, tokenEnc string, sharedAt time.Time) (reports.ReportMetadata, error) {
	at, err := reportRequireTimeSQ(sharedAt, "shared_at")
	if err != nil {
		return reports.ReportMetadata{}, err
	}
	meta, err := scanReportMetaSQ(r.db.WriteDB().QueryRowContext(ctx, `
		UPDATE reports SET share_token_hash = ?, share_token_enc = ?, shared_at = ?
		WHERE id = ? AND project_id = ?
		RETURNING `+reportMetaReturningSQ,
		domain.SanitizeNUL(tokenHash), domain.SanitizeNUL(tokenEnc), at, reportID.String(), projectID.String()))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoSQError(err, reportNotFoundMsg)
	}
	return meta, nil
}

// ClearShare nulls the share columns. It is idempotent and never touches updated_at.
func (r *ReportRepository) ClearShare(ctx context.Context, projectID, reportID uuid.UUID) (reports.ReportMetadata, error) {
	meta, err := scanReportMetaSQ(r.db.WriteDB().QueryRowContext(ctx, `
		UPDATE reports SET share_token_hash = NULL, share_token_enc = NULL, shared_at = NULL
		WHERE id = ? AND project_id = ?
		RETURNING `+reportMetaReturningSQ, reportID.String(), projectID.String()))
	if err != nil {
		return reports.ReportMetadata{}, mapRepoSQError(err, reportNotFoundMsg)
	}
	return meta, nil
}

// GetDocumentByID returns the html of a report whose project is not archived.
func (r *ReportRepository) GetDocumentByID(ctx context.Context, reportID uuid.UUID) (reports.ReportDocument, error) {
	return r.getDocument(ctx, `SELECT r.id, r.project_id, r.html`+reportActiveFromSQ+` WHERE r.id = ?`, reportID.String())
}

// GetByShareTokenHash returns the shared report whose project is not archived.
func (r *ReportRepository) GetByShareTokenHash(ctx context.Context, hash string) (reports.ReportDocument, error) {
	return r.getDocument(ctx, `SELECT r.id, r.project_id, r.html`+reportActiveFromSQ+` WHERE r.share_token_hash = ?`,
		domain.SanitizeNUL(hash))
}

func (r *ReportRepository) getDocument(ctx context.Context, query string, arg any) (reports.ReportDocument, error) {
	var (
		doc            reports.ReportDocument
		idStr, projStr string
	)
	if err := r.db.ReadDB().QueryRowContext(ctx, query, arg).Scan(&idStr, &projStr, &doc.HTML); err != nil {
		return reports.ReportDocument{}, mapRepoSQError(err, reportNotFoundMsg)
	}
	var err error
	if doc.ID, err = reportParseUUIDSQ(idStr); err != nil {
		return reports.ReportDocument{}, err
	}
	if doc.ProjectID, err = reportParseUUIDSQ(projStr); err != nil {
		return reports.ReportDocument{}, err
	}
	return doc, nil
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

// ListVisible returns the built-ins in ID order, then the project's templates
// ordered by updated_at DESC, id DESC.
func (r *ReportTemplateRepository) ListVisible(ctx context.Context, projectID uuid.UUID) ([]reports.ReportTemplate, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT `+reportTemplateColsSQ+` FROM report_templates
		WHERE is_builtin = 1 OR project_id = ?
		ORDER BY is_builtin DESC, CASE WHEN is_builtin = 1 THEN id END ASC, updated_at DESC, id DESC
	`, projectID.String())
	if err != nil {
		return nil, mapRepoSQError(err, "")
	}
	defer func() { _ = rows.Close() }()
	out := []reports.ReportTemplate{}
	for rows.Next() {
		t, err := scanReportTemplateSQ(rows)
		if err != nil {
			return nil, mapRepoSQError(err, "")
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, mapRepoSQError(err, "")
	}
	return out, nil
}

// Get returns any template, built-in or project-scoped.
func (r *ReportTemplateRepository) Get(ctx context.Context, templateID uuid.UUID) (reports.ReportTemplate, error) {
	t, err := scanReportTemplateSQ(r.db.ReadDB().QueryRowContext(ctx,
		`SELECT `+reportTemplateColsSQ+` FROM report_templates WHERE id = ?`, templateID.String()))
	if err != nil {
		return reports.ReportTemplate{}, mapRepoSQError(err, reportTemplateNotFoundMsg)
	}
	return t, nil
}

// FindIDByName matches lower(trim(name)) among the project's own templates.
func (r *ReportTemplateRepository) FindIDByName(ctx context.Context, projectID uuid.UUID, name string) (uuid.UUID, bool, error) {
	var idStr string
	err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT id FROM report_templates
		WHERE project_id = ? AND is_builtin = 0 AND lower(trim(name)) = lower(trim(?))
	`, projectID.String(), domain.SanitizeNUL(name)).Scan(&idStr)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, mapRepoSQError(err, "")
	}
	id, err := reportParseUUIDSQ(idStr)
	if err != nil {
		return uuid.Nil, false, err
	}
	return id, true, nil
}

// CountProject counts the project's own (non-built-in) templates.
func (r *ReportTemplateRepository) CountProject(ctx context.Context, projectID uuid.UUID) (int, error) {
	var n int
	if err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM report_templates WHERE project_id = ? AND is_builtin = 0
	`, projectID.String()).Scan(&n); err != nil {
		return 0, mapRepoSQError(err, "")
	}
	return n, nil
}

// Insert stores a project template. Built-ins are seeded by migration only.
func (r *ReportTemplateRepository) Insert(ctx context.Context, tmpl reports.ReportTemplate) (reports.ReportTemplate, error) {
	if tmpl.ProjectID == nil || tmpl.IsBuiltin {
		return reports.ReportTemplate{}, fmt.Errorf("%w: report template must belong to a project", domain.ErrValidation)
	}
	createdAt, err := reportRequireTimeSQ(tmpl.CreatedAt, "template created_at")
	if err != nil {
		return reports.ReportTemplate{}, err
	}
	updatedAt, err := reportRequireTimeSQ(tmpl.UpdatedAt, "template updated_at")
	if err != nil {
		return reports.ReportTemplate{}, err
	}
	out, err := scanReportTemplateSQ(r.db.WriteDB().QueryRowContext(ctx, `
		INSERT INTO report_templates (
			id, project_id, name, description, instructions, html_template,
			created_by, is_builtin, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
		RETURNING `+reportTemplateColsSQ,
		tmpl.ID.String(), tmpl.ProjectID.String(), domain.SanitizeNUL(tmpl.Name), domain.SanitizeNUL(tmpl.Description),
		domain.SanitizeNUL(tmpl.Instructions), domain.SanitizeNUL(tmpl.HTMLTemplate),
		domain.SanitizeNUL(string(tmpl.CreatedBy)), createdAt, updatedAt))
	if err != nil {
		return reports.ReportTemplate{}, mapRepoSQError(err, "project not found")
	}
	return out, nil
}

// Update rewrites a project template's editable columns and updated_at.
func (r *ReportTemplateRepository) Update(ctx context.Context, tmpl reports.ReportTemplate) (reports.ReportTemplate, error) {
	if tmpl.ProjectID == nil {
		return reports.ReportTemplate{}, fmt.Errorf("%w: %s", domain.ErrNotFound, reportTemplateNotFoundMsg)
	}
	updatedAt, err := reportRequireTimeSQ(tmpl.UpdatedAt, "template updated_at")
	if err != nil {
		return reports.ReportTemplate{}, err
	}
	out, err := scanReportTemplateSQ(r.db.WriteDB().QueryRowContext(ctx, `
		UPDATE report_templates SET
			name = ?, description = ?, instructions = ?, html_template = ?, updated_at = ?
		WHERE id = ? AND project_id = ? AND is_builtin = 0
		RETURNING `+reportTemplateColsSQ,
		domain.SanitizeNUL(tmpl.Name), domain.SanitizeNUL(tmpl.Description), domain.SanitizeNUL(tmpl.Instructions),
		domain.SanitizeNUL(tmpl.HTMLTemplate), updatedAt, tmpl.ID.String(), tmpl.ProjectID.String()))
	if err != nil {
		return reports.ReportTemplate{}, mapRepoSQError(err, reportTemplateNotFoundMsg)
	}
	return out, nil
}

// Delete removes a project template scoped to projectID; built-ins never match.
func (r *ReportTemplateRepository) Delete(ctx context.Context, projectID, templateID uuid.UUID) error {
	res, err := r.db.WriteDB().ExecContext(ctx, `
		DELETE FROM report_templates WHERE id = ? AND project_id = ? AND is_builtin = 0
	`, templateID.String(), projectID.String())
	if err != nil {
		return mapRepoSQError(err, reportTemplateNotFoundMsg)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return mapRepoSQError(err, reportTemplateNotFoundMsg)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, reportTemplateNotFoundMsg)
	}
	return nil
}
