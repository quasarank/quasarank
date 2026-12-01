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

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// pgQuerier abstracts *pgxpool.Pool and pgx.Tx for shared Project Context reads.
type pgQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ContextStore implements projctx.Store over PostgreSQL using pgx/v5.
type ContextStore struct {
	pool *pgxpool.Pool
}

var _ projctx.Store = (*ContextStore)(nil)

// NewContextStore constructs a PostgreSQL-backed projctx.Store.
func NewContextStore(pool *pgxpool.Pool) projctx.Store {
	return &ContextStore{pool: pool}
}

// GetContext returns the structured qualitative memory for an active project.
func (s *ContextStore) GetContext(ctx context.Context, projectID uuid.UUID) (projctx.ProjectContext, error) {
	return getContextPG(ctx, s.pool, projectID)
}

// ApplyPatchBatch locks the active project row FOR UPDATE, loads current cap state,
// resolves operations via resolve, applies all mutations atomically, and returns the updated context.
func (s *ContextStore) ApplyPatchBatch(
	ctx context.Context,
	projectID uuid.UUID,
	author string,
	resolve func(projctx.CurrentState) ([]projctx.ResolvedOp, error),
) (projctx.ProjectContext, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: begin update tx: %w", mapContextPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT id FROM public.projects WHERE id = $1 AND archived_at IS NULL FOR UPDATE
	`, projectID).Scan(&lockedID); err != nil {
		return projctx.ProjectContext{}, mapContextPGError(err)
	}

	state, err := loadCurrentStatePG(ctx, tx, projectID)
	if err != nil {
		return projctx.ProjectContext{}, err
	}

	resolved, err := resolve(state)
	if err != nil {
		return projctx.ProjectContext{}, err
	}

	if err := applyResolvedOpsPG(ctx, tx, projectID, resolved, author); err != nil {
		return projctx.ProjectContext{}, err
	}

	out, err := getContextPG(ctx, tx, projectID)
	if err != nil {
		return projctx.ProjectContext{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: commit update tx: %w", mapContextPGError(err))
	}
	return out, nil
}

// SaveOnboarding locks the active project row FOR UPDATE, loads current cap state,
// delegates validation/planning to prepare, updates public.projects and context tables
// atomically inside one transaction, and returns both updated records.
func (s *ContextStore) SaveOnboarding(
	ctx context.Context,
	projectID uuid.UUID,
	author string,
	prepare func(existing projects.Project, state projctx.CurrentState) (projctx.OnboardingProjectPatch, []projctx.ResolvedOp, error),
) (projects.Project, projctx.ProjectContext, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, fmt.Errorf("projctx: begin onboarding tx: %w", mapContextPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	existing, err := lockActiveProjectPG(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	state, err := loadCurrentStatePG(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	patch, resolved, err := prepare(existing, state)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	updatedProj, err := updateOnboardingProjectPG(ctx, tx, projectID, patch)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	if len(resolved) > 0 {
		if err := applyResolvedOpsPG(ctx, tx, projectID, resolved, author); err != nil {
			return projects.Project{}, projctx.ProjectContext{}, err
		}
	}

	projCtx, err := getContextPG(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, projctx.ProjectContext{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return projects.Project{}, projctx.ProjectContext{}, fmt.Errorf("projctx: commit onboarding tx: %w", mapContextPGError(err))
	}
	return updatedProj, projCtx, nil
}

// SaveWebsiteSetup locks the active project row FOR UPDATE, loads existing competitors,
// invokes prepare, and atomically updates public.projects (overwriting brand_name directly
// while filling missing domain and ai_research_keywords) and inserts business_overview,
// competitors (only when currently empty), and key_pages (ON CONFLICT DO NOTHING).
func (s *ContextStore) SaveWebsiteSetup(
	ctx context.Context,
	projectID uuid.UUID,
	author string,
	prepare func(existing projects.Project, existingCompetitors []projctx.Competitor) (projctx.WebsiteSetupStoreInput, bool, error),
) (projects.Project, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return projects.Project{}, false, fmt.Errorf("projctx: begin website setup tx: %w", mapContextPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	existing, err := lockActiveProjectPG(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, false, err
	}

	existingCompetitors, err := listCompetitorsPG(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, false, err
	}

	in, keywordsIgnored, err := prepare(existing, existingCompetitors)
	if err != nil {
		return projects.Project{}, false, err
	}

	var effectiveDomainPtr *string
	if cleanDom := strings.TrimSpace(domain.SanitizeNUL(in.EffectiveDomain)); cleanDom != "" {
		effectiveDomainPtr = &cleanDom
	}
	formattedKeywords := projctx.FormatAIResearchKeywords(in.AIResearchKeywords)

	updatedProj, err := scanProject(tx.QueryRow(ctx, `
		UPDATE public.projects
		SET brand_name = $1::text,
		    domain = COALESCE(domain, $2::text),
		    ai_research_keywords = CASE
		        WHEN ai_research_keywords IS NULL OR btrim(ai_research_keywords) = '' THEN $3::text
		        ELSE ai_research_keywords
		    END,
		    updated_at = NOW()
		WHERE id = $4 AND archived_at IS NULL
		RETURNING `+projectSelectCols,
		sanitizeStringPtr(in.BrandName),
		effectiveDomainPtr,
		sanitizeStringPtr(formattedKeywords),
		projectID,
	))
	if err != nil {
		return projects.Project{}, false, err
	}

	if cleanOverview := strings.TrimSpace(domain.SanitizeNUL(in.Overview)); cleanOverview != "" {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.project_context_sections (
				project_id, key, title, content, updated_at, updated_by
			)
			VALUES ($1, $2, NULL, $3, NOW(), $4)
			ON CONFLICT (project_id, key) DO NOTHING
		`, projectID, projctx.SectionBusinessOverview, cleanOverview, author); err != nil {
			return projects.Project{}, false, mapContextPGError(err)
		}
	}

	if len(existingCompetitors) == 0 && len(in.Competitors) > 0 {
		if err := insertWebsiteSetupCompetitorsPG(ctx, tx, projectID, in.Competitors, author); err != nil {
			return projects.Project{}, false, err
		}
	}

	for _, kp := range in.KeyPages {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.project_key_pages (
				id, project_id, url, role, topic, notes, updated_at, updated_by
			)
			VALUES ($1, $2, $3, COALESCE($4::text, 'other'), $5::text, $6::text, NOW(), $7)
			ON CONFLICT (project_id, url) DO NOTHING
		`, uuid.New(), projectID, domain.SanitizeNUL(kp.URL), sanitizeStringPtr(kp.Role), sanitizeStringPtr(kp.Topic), sanitizeStringPtr(kp.Notes), author); err != nil {
			return projects.Project{}, false, mapContextPGError(err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return projects.Project{}, false, fmt.Errorf("projctx: commit website setup tx: %w", mapContextPGError(err))
	}
	return updatedProj, keywordsIgnored, nil
}

func listCompetitorsPG(ctx context.Context, q pgQuerier, projectID uuid.UUID) ([]projctx.Competitor, error) {
	compRows, err := q.Query(ctx, `
		SELECT id, domain, name, notes, updated_at, updated_by
		FROM public.project_competitors
		WHERE project_id = $1
		ORDER BY domain ASC
	`, projectID)
	if err != nil {
		return nil, fmt.Errorf("projctx: list competitors: %w", mapContextPGError(err))
	}
	defer compRows.Close()

	competitors := make([]projctx.Competitor, 0)
	for compRows.Next() {
		var c projctx.Competitor
		if err := compRows.Scan(&c.ID, &c.Domain, &c.Name, &c.Notes, &c.UpdatedAt, &c.UpdatedBy); err != nil {
			return nil, fmt.Errorf("projctx: scan competitor: %w", mapContextPGError(err))
		}
		competitors = append(competitors, c)
	}
	if err := compRows.Err(); err != nil {
		return nil, fmt.Errorf("projctx: iterate competitors: %w", mapContextPGError(err))
	}
	return competitors, nil
}

func insertWebsiteSetupCompetitorsPG(
	ctx context.Context,
	tx pgx.Tx,
	projectID uuid.UUID,
	competitors []projctx.CompetitorInput,
	author string,
) error {
	values := make([]string, 0, len(competitors))
	args := make([]any, 0, len(competitors)*6+1)
	for _, c := range competitors {
		base := len(args) + 1
		values = append(values, fmt.Sprintf("($%d::uuid, $%d::uuid, $%d::text, $%d::text, $%d::text, $%d::text)",
			base, base+1, base+2, base+3, base+4, base+5))
		args = append(args,
			uuid.New(),
			projectID,
			domain.SanitizeNUL(c.Domain),
			sanitizeStringPtr(c.Name),
			sanitizeStringPtr(c.Notes),
			author,
		)
	}
	args = append(args, projectID)
	projArg := len(args)

	query := `
		WITH candidate_competitors(id, project_id, domain, name, notes, updated_by) AS (
			VALUES ` + strings.Join(values, ", ") + `
		)
		INSERT INTO public.project_competitors (
			id, project_id, domain, name, notes, updated_at, updated_by
		)
		SELECT id, project_id, domain, name, notes, NOW(), updated_by
		FROM candidate_competitors
		WHERE NOT EXISTS (
			SELECT 1 FROM public.project_competitors WHERE project_id = $` + fmt.Sprintf("%d", projArg) + `::uuid
		)
		ON CONFLICT (project_id, domain) DO NOTHING
	`
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return mapContextPGError(err)
	}
	return nil
}

func lockActiveProjectPG(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (projects.Project, error) {
	return scanProject(tx.QueryRow(ctx, `
		SELECT `+projectSelectCols+`
		FROM public.projects
		WHERE id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, projectID))
}

func updateOnboardingProjectPG(
	ctx context.Context,
	tx pgx.Tx,
	projectID uuid.UUID,
	patch projctx.OnboardingProjectPatch,
) (projects.Project, error) {
	setClauses := make([]string, 0, 7)
	args := make([]any, 0, 8)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if patch.Name != nil {
		setClauses = append(setClauses, "name = "+nextArg(domain.SanitizeNUL(*patch.Name)))
	}
	if patch.BrandNameSet {
		setClauses = append(setClauses, "brand_name = "+nextArg(sanitizeStringPtr(patch.BrandName)))
	}
	setClauses = append(setClauses,
		"domain = "+nextArg(domain.SanitizeNUL(patch.Domain)),
		"default_country = "+nextArg(domain.SanitizeNUL(patch.DefaultCountry)),
		"location_code = "+nextArg(patch.LocationCode),
		"default_language = "+nextArg(domain.SanitizeNUL(patch.DefaultLanguage)),
		"updated_at = NOW()",
	)

	idArg := nextArg(projectID)
	query := `UPDATE public.projects SET ` + strings.Join(setClauses, ", ") +
		` WHERE id = ` + idArg + ` AND archived_at IS NULL RETURNING ` + projectSelectCols

	return scanProject(tx.QueryRow(ctx, query, args...))
}

func loadCurrentStatePG(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (projctx.CurrentState, error) {
	state := projctx.CurrentState{
		CustomKeys: make(map[string]struct{}),
		Domains:    make(map[string]struct{}),
		URLs:       make(map[string]struct{}),
	}

	secRows, err := tx.Query(ctx, `
		SELECT key FROM public.project_context_sections
		WHERE project_id = $1 AND key LIKE $2
	`, projectID, projctx.CustomSectionKeyPrefix+"%")
	if err != nil {
		return projctx.CurrentState{}, fmt.Errorf("projctx: load custom section keys: %w", mapContextPGError(err))
	}
	for secRows.Next() {
		var key string
		if err := secRows.Scan(&key); err != nil {
			secRows.Close()
			return projctx.CurrentState{}, fmt.Errorf("projctx: scan custom section key: %w", mapContextPGError(err))
		}
		state.CustomKeys[key] = struct{}{}
	}
	if err := secRows.Err(); err != nil {
		secRows.Close()
		return projctx.CurrentState{}, fmt.Errorf("projctx: iterate custom section keys: %w", mapContextPGError(err))
	}
	secRows.Close()

	compRows, err := tx.Query(ctx, `
		SELECT domain FROM public.project_competitors WHERE project_id = $1
	`, projectID)
	if err != nil {
		return projctx.CurrentState{}, fmt.Errorf("projctx: load competitor domains: %w", mapContextPGError(err))
	}
	for compRows.Next() {
		var d string
		if err := compRows.Scan(&d); err != nil {
			compRows.Close()
			return projctx.CurrentState{}, fmt.Errorf("projctx: scan competitor domain: %w", mapContextPGError(err))
		}
		state.Domains[d] = struct{}{}
	}
	if err := compRows.Err(); err != nil {
		compRows.Close()
		return projctx.CurrentState{}, fmt.Errorf("projctx: iterate competitor domains: %w", mapContextPGError(err))
	}
	compRows.Close()

	pageRows, err := tx.Query(ctx, `
		SELECT url FROM public.project_key_pages WHERE project_id = $1
	`, projectID)
	if err != nil {
		return projctx.CurrentState{}, fmt.Errorf("projctx: load key page urls: %w", mapContextPGError(err))
	}
	for pageRows.Next() {
		var u string
		if err := pageRows.Scan(&u); err != nil {
			pageRows.Close()
			return projctx.CurrentState{}, fmt.Errorf("projctx: scan key page url: %w", mapContextPGError(err))
		}
		state.URLs[u] = struct{}{}
	}
	if err := pageRows.Err(); err != nil {
		pageRows.Close()
		return projctx.CurrentState{}, fmt.Errorf("projctx: iterate key page urls: %w", mapContextPGError(err))
	}
	pageRows.Close()

	return state, nil
}

func applyResolvedOpsPG(
	ctx context.Context,
	tx pgx.Tx,
	projectID uuid.UUID,
	ops []projctx.ResolvedOp,
	author string,
) error {
	for _, op := range ops {
		switch op.Kind {
		case projctx.OpKindSetBrandName:
			if _, err := tx.Exec(ctx, `
				UPDATE public.projects
				SET brand_name = $1, updated_at = NOW()
				WHERE id = $2 AND archived_at IS NULL
			`, sanitizeStringPtr(op.BrandName), projectID); err != nil {
				return mapContextPGError(err)
			}

		case projctx.OpKindUpsertSection:
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.project_context_sections (
					project_id, key, title, content, updated_at, updated_by
				)
				VALUES ($1, $2, $3::text, $4, NOW(), $5)
				ON CONFLICT (project_id, key) DO UPDATE
				SET title      = COALESCE(EXCLUDED.title, public.project_context_sections.title),
				    content    = EXCLUDED.content,
				    updated_at = NOW(),
				    updated_by = EXCLUDED.updated_by
			`, projectID, domain.SanitizeNUL(op.Key), sanitizeStringPtr(op.Title), domain.SanitizeNUL(op.Content), author); err != nil {
				return mapContextPGError(err)
			}

		case projctx.OpKindDeleteSection:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_context_sections
				WHERE project_id = $1 AND key = $2
			`, projectID, domain.SanitizeNUL(op.Key)); err != nil {
				return mapContextPGError(err)
			}

		case projctx.OpKindUpsertCompetitors:
			for _, row := range op.Competitors {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.project_competitors (
						id, project_id, domain, name, notes, updated_at, updated_by
					)
					VALUES ($1, $2, $3, $4::text, $5::text, NOW(), $6)
					ON CONFLICT (project_id, domain) DO UPDATE
					SET name       = COALESCE(EXCLUDED.name, public.project_competitors.name),
					    notes      = COALESCE(EXCLUDED.notes, public.project_competitors.notes),
					    updated_at = NOW(),
					    updated_by = EXCLUDED.updated_by
				`, uuid.New(), projectID, domain.SanitizeNUL(row.Domain), sanitizeStringPtr(row.Name), sanitizeStringPtr(row.Notes), author); err != nil {
					return mapContextPGError(err)
				}
			}

		case projctx.OpKindDeleteCompetitors:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_competitors
				WHERE project_id = $1 AND domain = ANY($2::text[])
			`, projectID, op.Domains); err != nil {
				return mapContextPGError(err)
			}

		case projctx.OpKindUpsertKeyPages:
			for _, row := range op.KeyPages {
				if _, err := tx.Exec(ctx, `
					INSERT INTO public.project_key_pages (
						id, project_id, url, role, topic, notes, updated_at, updated_by
					)
					VALUES ($1, $2, $3, COALESCE($4::text, 'other'), $5::text, $6::text, NOW(), $7)
					ON CONFLICT (project_id, url) DO UPDATE
					SET role       = COALESCE($4::text, public.project_key_pages.role),
					    topic      = COALESCE($5::text, public.project_key_pages.topic),
					    notes      = COALESCE($6::text, public.project_key_pages.notes),
					    updated_at = NOW(),
					    updated_by = $7
				`, uuid.New(), projectID, domain.SanitizeNUL(row.URL), sanitizeStringPtr(row.Role), sanitizeStringPtr(row.Topic), sanitizeStringPtr(row.Notes), author); err != nil {
					return mapContextPGError(err)
				}
			}

		case projctx.OpKindDeleteKeyPages:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_key_pages
				WHERE project_id = $1 AND url = ANY($2::text[])
			`, projectID, op.URLs); err != nil {
				return mapContextPGError(err)
			}

		case projctx.OpKindAppendResearchLog:
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.project_research_log (
					id, project_id, entry_date, summary, created_by, created_at
				)
				VALUES ($1, $2, (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date, $3, $4, clock_timestamp())
			`, uuid.New(), projectID, domain.SanitizeNUL(op.Summary), author); err != nil {
				return mapContextPGError(err)
			}
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_research_log
				WHERE project_id = $1
				  AND entry_date < ((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - $2::int)
			`, projectID, projctx.ResearchLogRetentionDays); err != nil {
				return mapContextPGError(err)
			}

		case projctx.OpKindDeleteResearchLog:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_research_log
				WHERE project_id = $1 AND id = ANY($2::uuid[])
			`, projectID, op.IDs); err != nil {
				return mapContextPGError(err)
			}

		default:
			return fmt.Errorf("%w: unsupported context operation kind %q", domain.ErrValidation, op.Kind)
		}
	}
	return nil
}

type sectionRowPG struct {
	key       string
	title     *string
	content   string
	updatedAt time.Time
	updatedBy string
}

func getContextPG(ctx context.Context, q pgQuerier, projectID uuid.UUID) (projctx.ProjectContext, error) {
	var brandName *string
	if err := q.QueryRow(ctx, `
		SELECT brand_name FROM public.projects WHERE id = $1 AND archived_at IS NULL
	`, projectID).Scan(&brandName); err != nil {
		return projctx.ProjectContext{}, mapContextPGError(err)
	}

	// Load sections sorted by key ASC (keeps custom:<slug> sorted by slug ASC).
	secRows, err := q.Query(ctx, `
		SELECT key, title, content, updated_at, updated_by
		FROM public.project_context_sections
		WHERE project_id = $1
		ORDER BY key ASC
	`, projectID)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list sections: %w", mapContextPGError(err))
	}
	storedByKey := make(map[string]sectionRowPG)
	customSections := make([]projctx.CustomSection, 0)
	for secRows.Next() {
		var r sectionRowPG
		if err := secRows.Scan(&r.key, &r.title, &r.content, &r.updatedAt, &r.updatedBy); err != nil {
			secRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan section: %w", mapContextPGError(err))
		}
		storedByKey[r.key] = r
		if strings.HasPrefix(r.key, projctx.CustomSectionKeyPrefix) {
			customSections = append(customSections, projctx.CustomSection{
				Slug:      strings.TrimPrefix(r.key, projctx.CustomSectionKeyPrefix),
				Title:     r.title,
				Content:   r.content,
				UpdatedAt: r.updatedAt,
				UpdatedBy: r.updatedBy,
			})
		}
	}
	if err := secRows.Err(); err != nil {
		secRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate sections: %w", mapContextPGError(err))
	}
	secRows.Close()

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
	compRows, err := q.Query(ctx, `
		SELECT id, domain, name, notes, updated_at, updated_by
		FROM public.project_competitors
		WHERE project_id = $1
		ORDER BY domain ASC
	`, projectID)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list competitors: %w", mapContextPGError(err))
	}
	competitors := make([]projctx.Competitor, 0)
	for compRows.Next() {
		var c projctx.Competitor
		if err := compRows.Scan(&c.ID, &c.Domain, &c.Name, &c.Notes, &c.UpdatedAt, &c.UpdatedBy); err != nil {
			compRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan competitor: %w", mapContextPGError(err))
		}
		competitors = append(competitors, c)
	}
	if err := compRows.Err(); err != nil {
		compRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate competitors: %w", mapContextPGError(err))
	}
	compRows.Close()

	// Load key pages sorted by url ASC.
	pageRows, err := q.Query(ctx, `
		SELECT id, url, role, topic, notes, updated_at, updated_by
		FROM public.project_key_pages
		WHERE project_id = $1
		ORDER BY url ASC
	`, projectID)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list key pages: %w", mapContextPGError(err))
	}
	keyPages := make([]projctx.KeyPage, 0)
	for pageRows.Next() {
		var kp projctx.KeyPage
		if err := pageRows.Scan(&kp.ID, &kp.URL, &kp.Role, &kp.Topic, &kp.Notes, &kp.UpdatedAt, &kp.UpdatedBy); err != nil {
			pageRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan key page: %w", mapContextPGError(err))
		}
		keyPages = append(keyPages, kp)
	}
	if err := pageRows.Err(); err != nil {
		pageRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate key pages: %w", mapContextPGError(err))
	}
	pageRows.Close()

	// Load latest 20 research log entries sorted reverse-chronologically.
	logRows, err := q.Query(ctx, `
		SELECT id, to_char(entry_date, 'YYYY-MM-DD'), summary, created_by, created_at
		FROM public.project_research_log
		WHERE project_id = $1
		ORDER BY created_at DESC, entry_date DESC, id DESC
		LIMIT $2
	`, projectID, projctx.ResearchLogReadLimit)
	if err != nil {
		return projctx.ProjectContext{}, fmt.Errorf("projctx: list research log: %w", mapContextPGError(err))
	}
	researchLog := make([]projctx.ResearchLogEntry, 0)
	for logRows.Next() {
		var e projctx.ResearchLogEntry
		if err := logRows.Scan(&e.ID, &e.EntryDate, &e.Summary, &e.CreatedBy, &e.CreatedAt); err != nil {
			logRows.Close()
			return projctx.ProjectContext{}, fmt.Errorf("projctx: scan research log: %w", mapContextPGError(err))
		}
		researchLog = append(researchLog, e)
	}
	if err := logRows.Err(); err != nil {
		logRows.Close()
		return projctx.ProjectContext{}, fmt.Errorf("projctx: iterate research log: %w", mapContextPGError(err))
	}
	logRows.Close()

	return projctx.ProjectContext{
		BrandName:       brandName,
		Sections:        sections,
		MissingSections: missingSections,
		CustomSections:  customSections,
		Competitors:     competitors,
		KeyPages:        keyPages,
		ResearchLog:     researchLog,
	}, nil
}

func mapContextPGError(err error) error {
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
			return fmt.Errorf("%w: constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
}
