package projctx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	pgCodeUniqueViolation = "23505"
	pgCodeCheckViolation  = "23514"
)

// dbQuerier abstracts *pgxpool.Pool and pgx.Tx for shared read paths.
type dbQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Service manages atomic Project Context shared memory and onboarding persistence.
type Service struct {
	pool        *pgxpool.Pool
	projectsSvc *projects.Service
}

// NewService constructs a Project Context service backed by pool and projectsSvc.
func NewService(pool *pgxpool.Pool, projectsSvc *projects.Service) *Service {
	return &Service{
		pool:        pool,
		projectsSvc: projectsSvc,
	}
}

// GetContext returns the structured qualitative memory for an active project.
// Archived or nonexistent projects fail with domain.ErrNotFound.
func (s *Service) GetContext(ctx context.Context, projectID uuid.UUID) (ProjectContext, error) {
	return getContext(ctx, s.pool, projectID)
}

// Update validates and applies an atomic batch of PatchOps to an active project.
// The active project row is locked FOR UPDATE so concurrent batches serialize cleanly
// and enforce per-project caps without race leaks.
func (s *Service) Update(ctx context.Context, projectID uuid.UUID, ops []PatchOp, author string) (ProjectContext, error) {
	if !isValidAuthor(author) {
		return ProjectContext{}, validationError(fmt.Sprintf("unsupported context author %q", author))
	}
	if len(ops) < 1 || len(ops) > MaxUpdatesPerBatch {
		return ProjectContext{}, validationError(fmt.Sprintf("updates must contain between 1 and %d operations", MaxUpdatesPerBatch))
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ProjectContext{}, fmt.Errorf("projctx: begin update tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT id FROM public.projects WHERE id = $1 AND archived_at IS NULL FOR UPDATE
	`, projectID).Scan(&lockedID); err != nil {
		return ProjectContext{}, mapPGError(err)
	}

	state, err := loadCurrentState(ctx, tx, projectID)
	if err != nil {
		return ProjectContext{}, err
	}

	resolved, err := ResolveUpdates(ops, state)
	if err != nil {
		return ProjectContext{}, err
	}

	if err := applyResolvedOps(ctx, tx, projectID, resolved, author); err != nil {
		return ProjectContext{}, err
	}

	out, err := getContext(ctx, tx, projectID)
	if err != nil {
		return ProjectContext{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return ProjectContext{}, fmt.Errorf("projctx: commit update tx: %w", err)
	}
	return out, nil
}

// SaveOnboarding atomically updates project identity/market settings in public.projects
// and applies initial onboarding context (business_overview, competitors, key_pages) inside
// a single PostgreSQL transaction so a failing context op never leaves public.projects half-updated.
func (s *Service) SaveOnboarding(
	ctx context.Context,
	projectID uuid.UUID,
	in OnboardingSaveInput,
	author string,
) (projects.Project, ProjectContext, error) {
	if !isValidAuthor(author) {
		return projects.Project{}, ProjectContext{}, validationError(fmt.Sprintf("unsupported context author %q", author))
	}

	normDomain, err := projects.NormalizeDomain(postgres.SanitizeNUL(in.Domain))
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}

	var normName *string
	if in.Name != nil {
		clean := strings.TrimSpace(postgres.SanitizeNUL(*in.Name))
		n := utf8.RuneCountInString(clean)
		if n < 1 || n > 120 {
			return projects.Project{}, ProjectContext{}, validationError("project name must be between 1 and 120 characters")
		}
		normName = &clean
	}

	var (
		brandNameSet bool
		normBrand    *string
	)
	if in.BrandName != nil {
		brandNameSet = true
		clean := strings.TrimSpace(postgres.SanitizeNUL(*in.BrandName))
		if utf8.RuneCountInString(clean) > maxBrandNameRunes {
			return projects.Project{}, ProjectContext{}, validationError(fmt.Sprintf("brand_name must not exceed %d characters", maxBrandNameRunes))
		}
		if clean != "" {
			normBrand = &clean
		}
	}

	// Self-domain competitor check upfront so onboarding always surfaces the canonical error.
	for _, c := range in.Competitors {
		rawComp := strings.TrimSpace(postgres.SanitizeNUL(c.Domain))
		if compDomain, domErr := projects.NormalizeDomain(rawComp); domErr == nil && compDomain == normDomain {
			return projects.Project{}, ProjectContext{}, validationError("Project domain cannot be listed as a competitor")
		}
	}

	ops := make([]PatchOp, 0, 3)
	if in.BusinessOverview != nil {
		secKey := SectionBusinessOverview
		ops = append(ops, PatchOp{
			Op:      OpSetSection,
			Section: &secKey,
			Content: in.BusinessOverview,
		})
	}
	if len(in.Competitors) > 0 {
		ops = append(ops, PatchOp{
			Op:          OpAddCompetitors,
			Competitors: in.Competitors,
		})
	}
	if len(in.KeyPages) > 0 {
		ops = append(ops, PatchOp{
			Op:    OpAddKeyPages,
			Pages: in.KeyPages,
		})
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return projects.Project{}, ProjectContext{}, fmt.Errorf("projctx: begin onboarding tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	existing, err := lockActiveProject(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}

	fallback := &projects.MarketDefaults{
		Country:      existing.DefaultCountry,
		LocationCode: existing.LocationCode,
		Language:     existing.DefaultLanguage,
	}
	country, locCode, lang, err := projects.ResolveMarket(
		in.DefaultCountry,
		in.LocationCode,
		in.DefaultLanguage,
		fallback,
	)
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}

	var resolved []ResolvedOp
	if len(ops) > 0 {
		state, err := loadCurrentState(ctx, tx, projectID)
		if err != nil {
			return projects.Project{}, ProjectContext{}, err
		}
		resolved, err = ResolveUpdates(ops, state)
		if err != nil {
			return projects.Project{}, ProjectContext{}, err
		}
	}

	updatedProj, err := updateOnboardingProjectTx(ctx, tx, projectID, normName, brandNameSet, normBrand, normDomain, country, locCode, lang)
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}

	if len(resolved) > 0 {
		if err := applyResolvedOps(ctx, tx, projectID, resolved, author); err != nil {
			return projects.Project{}, ProjectContext{}, err
		}
	}

	projCtx, err := getContext(ctx, tx, projectID)
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return projects.Project{}, ProjectContext{}, fmt.Errorf("projctx: commit onboarding tx: %w", err)
	}
	return updatedProj, projCtx, nil
}

const projectColumns = `
	id, name, brand_name, domain,
	default_country, location_code, default_language,
	ai_research_keywords, archived_at, created_at, updated_at
`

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
		return projects.Project{}, mapPGError(err)
	}
	return p, nil
}

func lockActiveProject(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (projects.Project, error) {
	return scanProject(tx.QueryRow(ctx, `
		SELECT `+projectColumns+`
		FROM public.projects
		WHERE id = $1 AND archived_at IS NULL
		FOR UPDATE
	`, projectID))
}

func updateOnboardingProjectTx(
	ctx context.Context,
	tx pgx.Tx,
	projectID uuid.UUID,
	name *string,
	brandNameSet bool,
	brandName *string,
	normDomain string,
	country string,
	locationCode int,
	language string,
) (projects.Project, error) {
	setClauses := make([]string, 0, 7)
	args := make([]any, 0, 8)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if name != nil {
		setClauses = append(setClauses, "name = "+nextArg(*name))
	}
	if brandNameSet {
		setClauses = append(setClauses, "brand_name = "+nextArg(brandName))
	}
	setClauses = append(setClauses,
		"domain = "+nextArg(normDomain),
		"default_country = "+nextArg(country),
		"location_code = "+nextArg(locationCode),
		"default_language = "+nextArg(language),
		"updated_at = NOW()",
	)

	idArg := nextArg(projectID)
	query := `UPDATE public.projects SET ` + strings.Join(setClauses, ", ") +
		` WHERE id = ` + idArg + ` AND archived_at IS NULL RETURNING ` + projectColumns

	return scanProject(tx.QueryRow(ctx, query, args...))
}

func loadCurrentState(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) (CurrentState, error) {
	state := CurrentState{
		CustomKeys: make(map[string]struct{}),
		Domains:    make(map[string]struct{}),
		URLs:       make(map[string]struct{}),
	}

	secRows, err := tx.Query(ctx, `
		SELECT key FROM public.project_context_sections
		WHERE project_id = $1 AND key LIKE $2
	`, projectID, CustomSectionKeyPrefix+"%")
	if err != nil {
		return CurrentState{}, fmt.Errorf("projctx: load custom section keys: %w", err)
	}
	for secRows.Next() {
		var key string
		if err := secRows.Scan(&key); err != nil {
			secRows.Close()
			return CurrentState{}, fmt.Errorf("projctx: scan custom section key: %w", err)
		}
		state.CustomKeys[key] = struct{}{}
	}
	if err := secRows.Err(); err != nil {
		secRows.Close()
		return CurrentState{}, fmt.Errorf("projctx: iterate custom section keys: %w", err)
	}
	secRows.Close()

	compRows, err := tx.Query(ctx, `
		SELECT domain FROM public.project_competitors WHERE project_id = $1
	`, projectID)
	if err != nil {
		return CurrentState{}, fmt.Errorf("projctx: load competitor domains: %w", err)
	}
	for compRows.Next() {
		var d string
		if err := compRows.Scan(&d); err != nil {
			compRows.Close()
			return CurrentState{}, fmt.Errorf("projctx: scan competitor domain: %w", err)
		}
		state.Domains[d] = struct{}{}
	}
	if err := compRows.Err(); err != nil {
		compRows.Close()
		return CurrentState{}, fmt.Errorf("projctx: iterate competitor domains: %w", err)
	}
	compRows.Close()

	pageRows, err := tx.Query(ctx, `
		SELECT url FROM public.project_key_pages WHERE project_id = $1
	`, projectID)
	if err != nil {
		return CurrentState{}, fmt.Errorf("projctx: load key page urls: %w", err)
	}
	for pageRows.Next() {
		var u string
		if err := pageRows.Scan(&u); err != nil {
			pageRows.Close()
			return CurrentState{}, fmt.Errorf("projctx: scan key page url: %w", err)
		}
		state.URLs[u] = struct{}{}
	}
	if err := pageRows.Err(); err != nil {
		pageRows.Close()
		return CurrentState{}, fmt.Errorf("projctx: iterate key page urls: %w", err)
	}
	pageRows.Close()

	return state, nil
}

func applyResolvedOps(
	ctx context.Context,
	tx pgx.Tx,
	projectID uuid.UUID,
	ops []ResolvedOp,
	author string,
) error {
	for _, op := range ops {
		switch op.kind {
		case opKindSetBrandName:
			if _, err := tx.Exec(ctx, `
				UPDATE public.projects
				SET brand_name = $1, updated_at = NOW()
				WHERE id = $2 AND archived_at IS NULL
			`, op.brandName, projectID); err != nil {
				return mapPGError(err)
			}

		case opKindUpsertSection:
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
			`, projectID, op.key, op.title, op.content, author); err != nil {
				return mapPGError(err)
			}

		case opKindDeleteSection:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_context_sections
				WHERE project_id = $1 AND key = $2
			`, projectID, op.key); err != nil {
				return mapPGError(err)
			}

		case opKindUpsertCompetitors:
			for _, row := range op.competitors {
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
				`, uuid.New(), projectID, row.Domain, row.Name, row.Notes, author); err != nil {
					return mapPGError(err)
				}
			}

		case opKindDeleteCompetitors:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_competitors
				WHERE project_id = $1 AND domain = ANY($2::text[])
			`, projectID, op.domains); err != nil {
				return mapPGError(err)
			}

		case opKindUpsertKeyPages:
			for _, row := range op.keyPages {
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
				`, uuid.New(), projectID, row.URL, row.Role, row.Topic, row.Notes, author); err != nil {
					return mapPGError(err)
				}
			}

		case opKindDeleteKeyPages:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_key_pages
				WHERE project_id = $1 AND url = ANY($2::text[])
			`, projectID, op.urls); err != nil {
				return mapPGError(err)
			}

		case opKindAppendResearchLog:
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.project_research_log (
					id, project_id, entry_date, summary, created_by, created_at
				)
				VALUES ($1, $2, (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date, $3, $4, clock_timestamp())
			`, uuid.New(), projectID, op.summary, author); err != nil {
				return mapPGError(err)
			}
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_research_log
				WHERE project_id = $1
				  AND entry_date < ((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - $2::int)
			`, projectID, ResearchLogRetentionDays); err != nil {
				return mapPGError(err)
			}

		case opKindDeleteResearchLog:
			if _, err := tx.Exec(ctx, `
				DELETE FROM public.project_research_log
				WHERE project_id = $1 AND id = ANY($2::uuid[])
			`, projectID, op.ids); err != nil {
				return mapPGError(err)
			}
		}
	}
	return nil
}

type sectionRow struct {
	key       string
	title     *string
	content   string
	updatedAt time.Time
	updatedBy string
}

func getContext(ctx context.Context, q dbQuerier, projectID uuid.UUID) (ProjectContext, error) {
	var brandName *string
	if err := q.QueryRow(ctx, `
		SELECT brand_name FROM public.projects WHERE id = $1 AND archived_at IS NULL
	`, projectID).Scan(&brandName); err != nil {
		return ProjectContext{}, mapPGError(err)
	}

	// Load sections sorted by key ASC (keeps custom:<slug> sorted by slug ASC).
	secRows, err := q.Query(ctx, `
		SELECT key, title, content, updated_at, updated_by
		FROM public.project_context_sections
		WHERE project_id = $1
		ORDER BY key ASC
	`, projectID)
	if err != nil {
		return ProjectContext{}, fmt.Errorf("projctx: list sections: %w", err)
	}
	storedByKey := make(map[string]sectionRow)
	customSections := make([]CustomSection, 0)
	for secRows.Next() {
		var r sectionRow
		if err := secRows.Scan(&r.key, &r.title, &r.content, &r.updatedAt, &r.updatedBy); err != nil {
			secRows.Close()
			return ProjectContext{}, fmt.Errorf("projctx: scan section: %w", err)
		}
		storedByKey[r.key] = r
		if strings.HasPrefix(r.key, CustomSectionKeyPrefix) {
			customSections = append(customSections, CustomSection{
				Slug:      strings.TrimPrefix(r.key, CustomSectionKeyPrefix),
				Title:     r.title,
				Content:   r.content,
				UpdatedAt: r.updatedAt,
				UpdatedBy: r.updatedBy,
			})
		}
	}
	if err := secRows.Err(); err != nil {
		secRows.Close()
		return ProjectContext{}, fmt.Errorf("projctx: iterate sections: %w", err)
	}
	secRows.Close()

	sections := make([]Section, 0, len(CanonicalSectionKeys))
	missingSections := make([]string, 0, len(CanonicalSectionKeys))
	for _, key := range CanonicalSectionKeys {
		if r, ok := storedByKey[key]; ok {
			sections = append(sections, Section{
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
		return ProjectContext{}, fmt.Errorf("projctx: list competitors: %w", err)
	}
	competitors := make([]Competitor, 0)
	for compRows.Next() {
		var c Competitor
		if err := compRows.Scan(&c.ID, &c.Domain, &c.Name, &c.Notes, &c.UpdatedAt, &c.UpdatedBy); err != nil {
			compRows.Close()
			return ProjectContext{}, fmt.Errorf("projctx: scan competitor: %w", err)
		}
		competitors = append(competitors, c)
	}
	if err := compRows.Err(); err != nil {
		compRows.Close()
		return ProjectContext{}, fmt.Errorf("projctx: iterate competitors: %w", err)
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
		return ProjectContext{}, fmt.Errorf("projctx: list key pages: %w", err)
	}
	keyPages := make([]KeyPage, 0)
	for pageRows.Next() {
		var kp KeyPage
		if err := pageRows.Scan(&kp.ID, &kp.URL, &kp.Role, &kp.Topic, &kp.Notes, &kp.UpdatedAt, &kp.UpdatedBy); err != nil {
			pageRows.Close()
			return ProjectContext{}, fmt.Errorf("projctx: scan key page: %w", err)
		}
		keyPages = append(keyPages, kp)
	}
	if err := pageRows.Err(); err != nil {
		pageRows.Close()
		return ProjectContext{}, fmt.Errorf("projctx: iterate key pages: %w", err)
	}
	pageRows.Close()

	// Load latest 20 research log entries sorted reverse-chronologically.
	logRows, err := q.Query(ctx, `
		SELECT id, to_char(entry_date, 'YYYY-MM-DD'), summary, created_by, created_at
		FROM public.project_research_log
		WHERE project_id = $1
		ORDER BY created_at DESC, entry_date DESC, id DESC
		LIMIT $2
	`, projectID, ResearchLogReadLimit)
	if err != nil {
		return ProjectContext{}, fmt.Errorf("projctx: list research log: %w", err)
	}
	researchLog := make([]ResearchLogEntry, 0)
	for logRows.Next() {
		var e ResearchLogEntry
		if err := logRows.Scan(&e.ID, &e.EntryDate, &e.Summary, &e.CreatedBy, &e.CreatedAt); err != nil {
			logRows.Close()
			return ProjectContext{}, fmt.Errorf("projctx: scan research log: %w", err)
		}
		researchLog = append(researchLog, e)
	}
	if err := logRows.Err(); err != nil {
		logRows.Close()
		return ProjectContext{}, fmt.Errorf("projctx: iterate research log: %w", err)
	}
	logRows.Close()

	return ProjectContext{
		BrandName:       brandName,
		Sections:        sections,
		MissingSections: missingSections,
		CustomSections:  customSections,
		Competitors:     competitors,
		KeyPages:        keyPages,
		ResearchLog:     researchLog,
	}, nil
}

func mapPGError(err error) error {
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
			return fmt.Errorf("%w: constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		}
	}
	return err
}
