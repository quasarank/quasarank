package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

const sqliteDeleteChunkSize = 500

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ContextStore implements projctx.Store over SQLite using dual-handle WAL isolation.
type ContextStore struct {
	db *DB
}

var _ projctx.Store = (*ContextStore)(nil)

// NewContextStore constructs a SQLite-backed projctx.Store.
func NewContextStore(db *DB) projctx.Store {
	return &ContextStore{db: db}
}

// GetContext returns the structured qualitative memory for an active project.
func (s *ContextStore) GetContext(ctx context.Context, projectID uuid.UUID) (projctx.ProjectContext, error) {
	return getContextSQLite(ctx, s.db.ReadDB(), projectID)
}

// ApplyPatchBatch executes one atomic batch inside a BEGIN IMMEDIATE transaction on WriteDB.
func (s *ContextStore) ApplyPatchBatch(
	ctx context.Context,
	projectID uuid.UUID,
	author string,
	resolve func(projctx.CurrentState) ([]projctx.ResolvedOp, error),
) (projctx.ProjectContext, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: begin update tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var lockedID string
	if err := tx.QueryRowContext(ctx, `
		SELECT id FROM projects WHERE id = ? AND archived_at IS NULL
	`, projectID.String()).Scan(&lockedID); err != nil {
		return projctx.ProjectContext{}, MapError(err, "project not found")
	}

	state, err := loadCurrentStateSQLite(ctx, tx, projectID)
	if err != nil {
		return projctx.ProjectContext{}, err
	}

	resolved, err := resolve(state)
	if err != nil {
		return projctx.ProjectContext{}, err
	}

	if err := applyResolvedOpsSQLite(ctx, tx, projectID, resolved, author); err != nil {
		return projctx.ProjectContext{}, err
	}

	out, err := getContextSQLite(ctx, tx, projectID)
	if err != nil {
		return projctx.ProjectContext{}, err
	}

	if err := tx.Commit(); err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: commit update tx: %w", MapError(err, ""))
	}
	return out, nil
}

// SaveOnboarding updates project identity/market settings and initial context
// atomically inside one BEGIN IMMEDIATE transaction on WriteDB.
func (s *ContextStore) SaveOnboarding(
	ctx context.Context,
	projectID uuid.UUID,
	author string,
	prepare func(existing projects.Project, state projctx.CurrentState) (projctx.OnboardingProjectPatch, []projctx.ResolvedOp, error),
) (projects.Project, projctx.ProjectContext, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, fmt.Errorf("projctx: begin onboarding tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanProject(tx.QueryRowContext(ctx, `
		SELECT `+projectSelectCols+`
		FROM projects
		WHERE id = ? AND archived_at IS NULL
	`, projectID.String()))
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	state, err := loadCurrentStateSQLite(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	patch, resolved, err := prepare(existing, state)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	updatedProj, err := updateOnboardingProjectSQLite(ctx, tx, projectID, patch)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	if len(resolved) > 0 {
		if err := applyResolvedOpsSQLite(ctx, tx, projectID, resolved, author); err != nil {
			return projects.Project{}, projctx.ProjectContext{}, err
		}
	}

	projCtx, err := getContextSQLite(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	if err := tx.Commit(); err != nil {
		return projects.Project{}, projctx.ProjectContext{}, fmt.Errorf("projctx: commit onboarding tx: %w", MapError(err, ""))
	}
	return updatedProj, projCtx, nil
}

// SaveWebsiteSetup atomically updates project brand_name, missing domain/ai_research_keywords,
// business_overview, competitors (only when currently empty), and key_pages inside one
// BEGIN IMMEDIATE transaction on WriteDB.
func (s *ContextStore) SaveWebsiteSetup(
	ctx context.Context,
	projectID uuid.UUID,
	author string,
	prepare func(existing projects.Project, existingCompetitors []projctx.Competitor) (projctx.WebsiteSetupStoreInput, bool, error),
) (projects.Project, bool, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, false, fmt.Errorf("projctx: begin website setup tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	projIDStr := projectID.String()
	existing, err := scanProject(tx.QueryRowContext(ctx, `
		SELECT `+projectSelectCols+`
		FROM projects
		WHERE id = ? AND archived_at IS NULL
	`, projIDStr))
	if err != nil {
		return projects.Project{}, false, err
	}

	existingCompetitors, err := listCompetitorsSQLite(ctx, tx, projIDStr)
	if err != nil {
		return projects.Project{}, false, err
	}

	in, keywordsIgnored, err := prepare(existing, existingCompetitors)
	if err != nil {
		return projects.Project{}, false, err
	}

	var effectiveDomainArg any
	if cleanDom := strings.TrimSpace(domain.SanitizeNUL(in.EffectiveDomain)); cleanDom != "" {
		effectiveDomainArg = cleanDom
	}
	formattedKeywords := projctx.FormatAIResearchKeywords(in.AIResearchKeywords)
	nowStr := FormatTime(time.Now().UTC())

	updatedProj, err := scanProject(tx.QueryRowContext(ctx, `
		UPDATE projects
		SET brand_name = ?,
		    domain = COALESCE(domain, ?),
		    ai_research_keywords = CASE
		        WHEN ai_research_keywords IS NULL OR trim(ai_research_keywords) = '' THEN ?
		        ELSE ai_research_keywords
		    END,
		    updated_at = ?
		WHERE id = ? AND archived_at IS NULL
		RETURNING `+projectSelectCols,
		sanitizeNullableString(in.BrandName),
		effectiveDomainArg,
		sanitizeNullableString(formattedKeywords),
		nowStr,
		projIDStr,
	))
	if err != nil {
		return projects.Project{}, false, err
	}

	if cleanOverview := strings.TrimSpace(domain.SanitizeNUL(in.Overview)); cleanOverview != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO project_context_sections (
				project_id, key, title, content, updated_at, updated_by
			)
			VALUES (?, ?, NULL, ?, ?, ?)
			ON CONFLICT (project_id, key) DO NOTHING
		`, projIDStr, projctx.SectionBusinessOverview, cleanOverview, nowStr, author); err != nil {
			return projects.Project{}, false, MapError(err, "project not found")
		}
	}

	if len(existingCompetitors) == 0 && len(in.Competitors) > 0 {
		if err := insertWebsiteSetupCompetitorsSQLite(ctx, tx, projectID, in.Competitors, author, nowStr); err != nil {
			return projects.Project{}, false, err
		}
	}

	for _, kp := range in.KeyPages {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO project_key_pages (
				id, project_id, url, role, topic, notes, updated_at, updated_by
			)
			VALUES (?, ?, ?, COALESCE(?, 'other'), ?, ?, ?, ?)
			ON CONFLICT (project_id, url) DO NOTHING
		`, uuid.NewString(), projIDStr, domain.SanitizeNUL(kp.URL), sanitizeNullableString(kp.Role), sanitizeNullableString(kp.Topic), sanitizeNullableString(kp.Notes), nowStr, author); err != nil {
			return projects.Project{}, false, MapError(err, "project not found")
		}
	}

	if err := tx.Commit(); err != nil {
		return projects.Project{}, false, fmt.Errorf("projctx: commit website setup tx: %w", MapError(err, ""))
	}
	return updatedProj, keywordsIgnored, nil
}

func listCompetitorsSQLite(ctx context.Context, q sqlQuerier, projIDStr string) ([]projctx.Competitor, error) {
	compRows, err := q.QueryContext(ctx, `
		SELECT id, domain, name, notes, updated_at, updated_by
		FROM project_competitors
		WHERE project_id = ?
		ORDER BY domain ASC
	`, projIDStr)
	if err != nil {
		return nil, fmt.Errorf("projctx: list competitors: %w", MapError(err, ""))
	}
	defer func() { _ = compRows.Close() }()

	competitors := make([]projctx.Competitor, 0)
	for compRows.Next() {
		var (
			idStr      string
			dom        string
			name       sql.NullString
			notes      sql.NullString
			updatedStr string
			updatedBy  string
		)
		if err := compRows.Scan(&idStr, &dom, &name, &notes, &updatedStr, &updatedBy); err != nil {
			return nil, fmt.Errorf("projctx: scan competitor: %w", MapError(err, ""))
		}
		id, err := uuid.Parse(idStr)
		if err != nil {
			return nil, fmt.Errorf("%w: parse competitor id %q: %v", domain.ErrDatabase, idStr, err)
		}
		updatedAt, err := ParseTime(updatedStr)
		if err != nil {
			return nil, fmt.Errorf("%w: parse competitor updated_at: %v", domain.ErrDatabase, err)
		}
		competitors = append(competitors, projctx.Competitor{
			ID:        id,
			Domain:    dom,
			Name:      nullStringPtr(name),
			Notes:     nullStringPtr(notes),
			UpdatedAt: updatedAt,
			UpdatedBy: updatedBy,
		})
	}
	if err := compRows.Err(); err != nil {
		return nil, fmt.Errorf("projctx: iterate competitors: %w", MapError(err, ""))
	}
	return competitors, nil
}

func insertWebsiteSetupCompetitorsSQLite(
	ctx context.Context,
	tx *sql.Tx,
	projectID uuid.UUID,
	competitors []projctx.CompetitorInput,
	author string,
	nowStr string,
) error {
	projIDStr := projectID.String()
	values := make([]string, 0, len(competitors))
	args := make([]any, 0, len(competitors)*7+1)
	for _, c := range competitors {
		values = append(values, "(?, ?, ?, ?, ?, ?, ?)")
		args = append(args,
			uuid.NewString(),
			projIDStr,
			domain.SanitizeNUL(c.Domain),
			sanitizeNullableString(c.Name),
			sanitizeNullableString(c.Notes),
			nowStr,
			author,
		)
	}
	args = append(args, projIDStr)

	query := `
		WITH candidate_competitors(id, project_id, domain, name, notes, updated_at, updated_by) AS (
			VALUES ` + strings.Join(values, ", ") + `
		)
		INSERT INTO project_competitors (
			id, project_id, domain, name, notes, updated_at, updated_by
		)
		SELECT id, project_id, domain, name, notes, updated_at, updated_by
		FROM candidate_competitors
		WHERE NOT EXISTS (
			SELECT 1 FROM project_competitors WHERE project_id = ?
		)
		ON CONFLICT (project_id, domain) DO NOTHING
	`
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return MapError(err, "project not found")
	}
	return nil
}

func updateOnboardingProjectSQLite(
	ctx context.Context,
	tx *sql.Tx,
	projectID uuid.UUID,
	patch projctx.OnboardingProjectPatch,
) (projects.Project, error) {
	setClauses := make([]string, 0, 7)
	args := make([]any, 0, 8)

	if patch.Name != nil {
		setClauses = append(setClauses, "name = ?")
		args = append(args, domain.SanitizeNUL(*patch.Name))
	}
	if patch.BrandNameSet {
		setClauses = append(setClauses, "brand_name = ?")
		args = append(args, sanitizeNullableString(patch.BrandName))
	}
	nowStr := FormatTime(time.Now().UTC())
	setClauses = append(setClauses,
		"domain = ?",
		"default_country = ?",
		"location_code = ?",
		"default_language = ?",
		"updated_at = ?",
	)
	args = append(args,
		domain.SanitizeNUL(patch.Domain),
		domain.SanitizeNUL(patch.DefaultCountry),
		patch.LocationCode,
		domain.SanitizeNUL(patch.DefaultLanguage),
		nowStr,
		projectID.String(),
	)

	query := `UPDATE projects SET ` + strings.Join(setClauses, ", ") +
		` WHERE id = ? AND archived_at IS NULL RETURNING ` + projectSelectCols

	return scanProject(tx.QueryRowContext(ctx, query, args...))
}

func loadCurrentStateSQLite(ctx context.Context, tx *sql.Tx, projectID uuid.UUID) (projctx.CurrentState, error) {
	state := projctx.CurrentState{
		CustomKeys: make(map[string]struct{}),
		Domains:    make(map[string]struct{}),
		URLs:       make(map[string]struct{}),
	}
	projIDStr := projectID.String()

	secRows, err := tx.QueryContext(ctx, `
		SELECT key FROM project_context_sections
		WHERE project_id = ? AND key GLOB ?
	`, projIDStr, projctx.CustomSectionKeyPrefix+"*")
	if err != nil {
		return projctx.CurrentState{}, fmt.Errorf("projctx: load custom section keys: %w", MapError(err, ""))
	}
	for secRows.Next() {
		var key string
		if err := secRows.Scan(&key); err != nil {
			_ = secRows.Close()
			return projctx.CurrentState{}, fmt.Errorf("projctx: scan custom section key: %w", MapError(err, ""))
		}
		state.CustomKeys[key] = struct{}{}
	}
	if err := secRows.Err(); err != nil {
		_ = secRows.Close()
		return projctx.CurrentState{}, fmt.Errorf("projctx: iterate custom section keys: %w", MapError(err, ""))
	}
	_ = secRows.Close()

	compRows, err := tx.QueryContext(ctx, `
		SELECT domain FROM project_competitors WHERE project_id = ?
	`, projIDStr)
	if err != nil {
		return projctx.CurrentState{}, fmt.Errorf("projctx: load competitor domains: %w", MapError(err, ""))
	}
	for compRows.Next() {
		var d string
		if err := compRows.Scan(&d); err != nil {
			_ = compRows.Close()
			return projctx.CurrentState{}, fmt.Errorf("projctx: scan competitor domain: %w", MapError(err, ""))
		}
		state.Domains[d] = struct{}{}
	}
	if err := compRows.Err(); err != nil {
		_ = compRows.Close()
		return projctx.CurrentState{}, fmt.Errorf("projctx: iterate competitor domains: %w", MapError(err, ""))
	}
	_ = compRows.Close()

	pageRows, err := tx.QueryContext(ctx, `
		SELECT url FROM project_key_pages WHERE project_id = ?
	`, projIDStr)
	if err != nil {
		return projctx.CurrentState{}, fmt.Errorf("projctx: load key page urls: %w", MapError(err, ""))
	}
	for pageRows.Next() {
		var u string
		if err := pageRows.Scan(&u); err != nil {
			_ = pageRows.Close()
			return projctx.CurrentState{}, fmt.Errorf("projctx: scan key page url: %w", MapError(err, ""))
		}
		state.URLs[u] = struct{}{}
	}
	if err := pageRows.Err(); err != nil {
		_ = pageRows.Close()
		return projctx.CurrentState{}, fmt.Errorf("projctx: iterate key page urls: %w", MapError(err, ""))
	}
	_ = pageRows.Close()

	return state, nil
}

func applyResolvedOpsSQLite(
	ctx context.Context,
	tx *sql.Tx,
	projectID uuid.UUID,
	ops []projctx.ResolvedOp,
	author string,
) error {
	projIDStr := projectID.String()

	for _, op := range ops {
		switch op.Kind {
		case projctx.OpKindSetBrandName:
			nowStr := FormatTime(time.Now().UTC())
			if _, err := tx.ExecContext(ctx, `
				UPDATE projects
				SET brand_name = ?, updated_at = ?
				WHERE id = ? AND archived_at IS NULL
			`, sanitizeNullableString(op.BrandName), nowStr, projIDStr); err != nil {
				return MapError(err, "project not found")
			}

		case projctx.OpKindUpsertSection:
			nowStr := FormatTime(time.Now().UTC())
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO project_context_sections (
					project_id, key, title, content, updated_at, updated_by
				)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT (project_id, key) DO UPDATE
				SET title      = COALESCE(excluded.title, project_context_sections.title),
				    content    = excluded.content,
				    updated_at = excluded.updated_at,
				    updated_by = excluded.updated_by
			`, projIDStr, domain.SanitizeNUL(op.Key), sanitizeNullableString(op.Title), domain.SanitizeNUL(op.Content), nowStr, author); err != nil {
				return MapError(err, "project not found")
			}

		case projctx.OpKindDeleteSection:
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM project_context_sections
				WHERE project_id = ? AND key = ?
			`, projIDStr, domain.SanitizeNUL(op.Key)); err != nil {
				return MapError(err, "project not found")
			}

		case projctx.OpKindUpsertCompetitors:
			for _, row := range op.Competitors {
				nowStr := FormatTime(time.Now().UTC())
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO project_competitors (
						id, project_id, domain, name, notes, updated_at, updated_by
					)
					VALUES (?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT (project_id, domain) DO UPDATE
					SET name       = COALESCE(excluded.name, project_competitors.name),
					    notes      = COALESCE(excluded.notes, project_competitors.notes),
					    updated_at = excluded.updated_at,
					    updated_by = excluded.updated_by
				`, uuid.NewString(), projIDStr, domain.SanitizeNUL(row.Domain), sanitizeNullableString(row.Name), sanitizeNullableString(row.Notes), nowStr, author); err != nil {
					return MapError(err, "project not found")
				}
			}

		case projctx.OpKindDeleteCompetitors:
			if err := execChunkedDelete(ctx, tx, `DELETE FROM project_competitors WHERE project_id = ? AND domain IN (`, projIDStr, op.Domains); err != nil {
				return MapError(err, "project not found")
			}

		case projctx.OpKindUpsertKeyPages:
			for _, row := range op.KeyPages {
				nowStr := FormatTime(time.Now().UTC())
				roleArg := sanitizeNullableString(row.Role)
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO project_key_pages (
						id, project_id, url, role, topic, notes, updated_at, updated_by
					)
					VALUES (?, ?, ?, COALESCE(?, 'other'), ?, ?, ?, ?)
					ON CONFLICT (project_id, url) DO UPDATE
					SET role       = COALESCE(?, project_key_pages.role),
					    topic      = COALESCE(excluded.topic, project_key_pages.topic),
					    notes      = COALESCE(excluded.notes, project_key_pages.notes),
					    updated_at = excluded.updated_at,
					    updated_by = excluded.updated_by
				`, uuid.NewString(), projIDStr, domain.SanitizeNUL(row.URL), roleArg, sanitizeNullableString(row.Topic), sanitizeNullableString(row.Notes), nowStr, author, roleArg); err != nil {
					return MapError(err, "project not found")
				}
			}

		case projctx.OpKindDeleteKeyPages:
			if err := execChunkedDelete(ctx, tx, `DELETE FROM project_key_pages WHERE project_id = ? AND url IN (`, projIDStr, op.URLs); err != nil {
				return MapError(err, "project not found")
			}

		case projctx.OpKindAppendResearchLog:
			now := time.Now().UTC()
			entryDate := now.Format("2006-01-02")
			createdAt := FormatTime(now)
			cutoffDate := now.AddDate(0, 0, -projctx.ResearchLogRetentionDays).Format("2006-01-02")

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO project_research_log (
					id, project_id, entry_date, summary, created_by, created_at
				)
				VALUES (?, ?, ?, ?, ?, ?)
			`, uuid.NewString(), projIDStr, entryDate, domain.SanitizeNUL(op.Summary), author, createdAt); err != nil {
				return MapError(err, "project not found")
			}
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM project_research_log
				WHERE project_id = ? AND entry_date < ?
			`, projIDStr, cutoffDate); err != nil {
				return MapError(err, "project not found")
			}

		case projctx.OpKindDeleteResearchLog:
			idStrs := make([]string, len(op.IDs))
			for i, id := range op.IDs {
				idStrs[i] = id.String()
			}
			if err := execChunkedDelete(ctx, tx, `DELETE FROM project_research_log WHERE project_id = ? AND id IN (`, projIDStr, idStrs); err != nil {
				return MapError(err, "project not found")
			}

		default:
			return fmt.Errorf("%w: unsupported context operation kind %q", domain.ErrValidation, op.Kind)
		}
	}
	return nil
}

func execChunkedDelete(ctx context.Context, tx *sql.Tx, queryPrefix, projectID string, values []string) error {
	for start := 0; start < len(values); start += sqliteDeleteChunkSize {
		end := min(start+sqliteDeleteChunkSize, len(values))
		chunk := values[start:end]

		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		args = append(args, projectID)
		for _, v := range chunk {
			args = append(args, v)
		}
		if _, err := tx.ExecContext(ctx, queryPrefix+placeholders+")", args...); err != nil {
			return err
		}
	}
	return nil
}

type sectionRowSQLite struct {
	key       string
	title     *string
	content   string
	updatedAt time.Time
	updatedBy string
}

func getContextSQLite(ctx context.Context, q sqlQuerier, projectID uuid.UUID) (projctx.ProjectContext, error) {
	projIDStr := projectID.String()

	var brandName sql.NullString
	if err := q.QueryRowContext(ctx, `
		SELECT brand_name FROM projects WHERE id = ? AND archived_at IS NULL
	`, projIDStr).Scan(&brandName); err != nil {
		return projctx.ProjectContext{}, MapError(err, "project not found")
	}

	// Load sections sorted by key ASC (keeps custom:<slug> sorted by slug ASC).
	secRows, err := q.QueryContext(ctx, `
		SELECT key, title, content, updated_at, updated_by
		FROM project_context_sections
		WHERE project_id = ?
		ORDER BY key ASC
	`, projIDStr)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list sections: %w", MapError(err, ""))
	}
	storedByKey := make(map[string]sectionRowSQLite)
	customSections := make([]projctx.CustomSection, 0)
	for secRows.Next() {
		var (
			key        string
			title      sql.NullString
			content    string
			updatedStr string
			updatedBy  string
		)
		if err := secRows.Scan(&key, &title, &content, &updatedStr, &updatedBy); err != nil {
			_ = secRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan section: %w", MapError(err, ""))
		}
		updatedAt, err := ParseTime(updatedStr)
		if err != nil {
			_ = secRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse section updated_at: %v", domain.ErrDatabase, err)
		}
		titlePtr := nullStringPtr(title)
		storedByKey[key] = sectionRowSQLite{
			key:       key,
			title:     titlePtr,
			content:   content,
			updatedAt: updatedAt,
			updatedBy: updatedBy,
		}
		if strings.HasPrefix(key, projctx.CustomSectionKeyPrefix) {
			customSections = append(customSections, projctx.CustomSection{
				Slug:      strings.TrimPrefix(key, projctx.CustomSectionKeyPrefix),
				Title:     titlePtr,
				Content:   content,
				UpdatedAt: updatedAt,
				UpdatedBy: updatedBy,
			})
		}
	}
	if err := secRows.Err(); err != nil {
		_ = secRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate sections: %w", MapError(err, ""))
	}
	_ = secRows.Close()

	sections := make([]projctx.Section, 0, len(projctx.CanonicalSectionKeys))
	missingSections := make([]string, 0, len(projctx.CanonicalSectionKeys))
	for _, key := range projctx.CanonicalSectionKeys {
		if r, ok := storedByKey[key]; ok {
			sections = append(sections, projctx.Section{
				Key:       key,
				Content:   r.content,
				UpdatedAt: r.updatedAt,
				UpdatedBy: r.updatedBy,
			})
		} else {
			missingSections = append(missingSections, key)
		}
	}

	// Load competitors sorted by domain ASC.
	compRows, err := q.QueryContext(ctx, `
		SELECT id, domain, name, notes, updated_at, updated_by
		FROM project_competitors
		WHERE project_id = ?
		ORDER BY domain ASC
	`, projIDStr)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list competitors: %w", MapError(err, ""))
	}
	competitors := make([]projctx.Competitor, 0)
	for compRows.Next() {
		var (
			idStr      string
			dom        string
			name       sql.NullString
			notes      sql.NullString
			updatedStr string
			updatedBy  string
		)
		if err := compRows.Scan(&idStr, &dom, &name, &notes, &updatedStr, &updatedBy); err != nil {
			_ = compRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan competitor: %w", MapError(err, ""))
		}
		id, err := uuid.Parse(idStr)
		if err != nil {
			_ = compRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse competitor id %q: %v", domain.ErrDatabase, idStr, err)
		}
		updatedAt, err := ParseTime(updatedStr)
		if err != nil {
			_ = compRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse competitor updated_at: %v", domain.ErrDatabase, err)
		}
		competitors = append(competitors, projctx.Competitor{
			ID:        id,
			Domain:    dom,
			Name:      nullStringPtr(name),
			Notes:     nullStringPtr(notes),
			UpdatedAt: updatedAt,
			UpdatedBy: updatedBy,
		})
	}
	if err := compRows.Err(); err != nil {
		_ = compRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate competitors: %w", MapError(err, ""))
	}
	_ = compRows.Close()

	// Load key pages sorted by url ASC.
	pageRows, err := q.QueryContext(ctx, `
		SELECT id, url, role, topic, notes, updated_at, updated_by
		FROM project_key_pages
		WHERE project_id = ?
		ORDER BY url ASC
	`, projIDStr)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list key pages: %w", MapError(err, ""))
	}
	keyPages := make([]projctx.KeyPage, 0)
	for pageRows.Next() {
		var (
			idStr      string
			pageURL    string
			role       string
			topic      sql.NullString
			notes      sql.NullString
			updatedStr string
			updatedBy  string
		)
		if err := pageRows.Scan(&idStr, &pageURL, &role, &topic, &notes, &updatedStr, &updatedBy); err != nil {
			_ = pageRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan key page: %w", MapError(err, ""))
		}
		id, err := uuid.Parse(idStr)
		if err != nil {
			_ = pageRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse key page id %q: %v", domain.ErrDatabase, idStr, err)
		}
		updatedAt, err := ParseTime(updatedStr)
		if err != nil {
			_ = pageRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse key page updated_at: %v", domain.ErrDatabase, err)
		}
		keyPages = append(keyPages, projctx.KeyPage{
			ID:        id,
			URL:       pageURL,
			Role:      role,
			Topic:     nullStringPtr(topic),
			Notes:     nullStringPtr(notes),
			UpdatedAt: updatedAt,
			UpdatedBy: updatedBy,
		})
	}
	if err := pageRows.Err(); err != nil {
		_ = pageRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate key pages: %w", MapError(err, ""))
	}
	_ = pageRows.Close()

	// Load latest 20 research log entries sorted reverse-chronologically.
	logRows, err := q.QueryContext(ctx, `
		SELECT id, entry_date, summary, created_by, created_at
		FROM project_research_log
		WHERE project_id = ?
		ORDER BY created_at DESC, entry_date DESC, id DESC
		LIMIT ?
	`, projIDStr, projctx.ResearchLogReadLimit)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list research log: %w", MapError(err, ""))
	}
	researchLog := make([]projctx.ResearchLogEntry, 0)
	for logRows.Next() {
		var (
			idStr      string
			entryDate  string
			summary    string
			createdBy  string
			createdStr string
		)
		if err := logRows.Scan(&idStr, &entryDate, &summary, &createdBy, &createdStr); err != nil {
			_ = logRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan research log: %w", MapError(err, ""))
		}
		id, err := uuid.Parse(idStr)
		if err != nil {
			_ = logRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse research log id %q: %v", domain.ErrDatabase, idStr, err)
		}
		createdAt, err := ParseTime(createdStr)
		if err != nil {
			_ = logRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("%w: parse research log created_at: %v", domain.ErrDatabase, err)
		}
		researchLog = append(researchLog, projctx.ResearchLogEntry{
			ID:        id,
			EntryDate: entryDate,
			Summary:   summary,
			CreatedBy: createdBy,
			CreatedAt: createdAt,
		})
	}
	if err := logRows.Err(); err != nil {
		_ = logRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate research log: %w", MapError(err, ""))
	}
	_ = logRows.Close()

	return projctx.ProjectContext{
		BrandName:       nullStringPtr(brandName),
		Sections:        sections,
		MissingSections: missingSections,
		CustomSections:  customSections,
		Competitors:     competitors,
		KeyPages:        keyPages,
		ResearchLog:     researchLog,
	}, nil
}
