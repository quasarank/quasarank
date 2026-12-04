package projctx

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// ReportTemplateLister lists the report templates visible to a project (built-ins
// first, then project templates) as compact summaries for the project context.
type ReportTemplateLister interface {
	ListTemplateSummaries(ctx context.Context, projectID uuid.UUID) ([]ReportTemplateSummary, error)
}

// Service manages atomic Project Context shared memory and onboarding persistence.
type Service struct {
	store       Store
	projectsSvc *projects.Service
	templates   ReportTemplateLister
	logger      *slog.Logger
}

// ServiceOption customizes a Service at construction time.
type ServiceOption func(*Service)

// WithReportTemplates injects the report template lister that populates
// ProjectContext.ReportTemplates. Without it the field is an empty slice.
func WithReportTemplates(lister ReportTemplateLister) ServiceOption {
	return func(s *Service) {
		s.templates = lister
	}
}

// WithLogger sets the logger used for degraded, non-fatal conditions. The
// default is slog.Default().
func WithLogger(logger *slog.Logger) ServiceOption {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// NewService constructs a Project Context service backed by store and projectsSvc.
func NewService(store Store, projectsSvc *projects.Service, opts ...ServiceOption) *Service {
	s := &Service{
		store:       store,
		projectsSvc: projectsSvc,
		logger:      slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// templatesMode selects how withTemplates treats a lister failure.
type templatesMode int

const (
	// templatesOnRead propagates a lister error (GetContext).
	templatesOnRead templatesMode = iota
	// templatesAfterWrite degrades a lister error to an empty list plus one
	// warning, because the write has already committed (Update, SaveOnboarding).
	templatesAfterWrite
)

// withTemplates is the single point where every ProjectContext returned by the
// service gains its report templates. With no lister the field is an empty
// non-nil slice, so the JSON is [] and never null. On the read path a lister
// error propagates; after a committed write it is logged once (project id and
// error only) and the committed context is returned with an empty list.
func (s *Service) withTemplates(ctx context.Context, projectID uuid.UUID, c ProjectContext, mode templatesMode) (ProjectContext, error) {
	c.ReportTemplates = []ReportTemplateSummary{}
	if s.templates == nil {
		return c, nil
	}
	summaries, err := s.templates.ListTemplateSummaries(ctx, projectID)
	if err != nil {
		if mode == templatesAfterWrite {
			s.logger.WarnContext(ctx, "project context: report templates unavailable after committed write",
				"project_id", projectID.String(), "error", err.Error())
			return c, nil
		}
		return ProjectContext{}, fmt.Errorf("list report templates: %w", err)
	}
	if summaries != nil {
		c.ReportTemplates = summaries
	}
	return c, nil
}

// GetContext returns the structured qualitative memory for an active project.
// Archived or nonexistent projects fail with domain.ErrNotFound.
func (s *Service) GetContext(ctx context.Context, projectID uuid.UUID) (ProjectContext, error) {
	c, err := s.store.GetContext(ctx, projectID)
	if err != nil {
		return c, err
	}
	return s.withTemplates(ctx, projectID, c, templatesOnRead)
}

// Update validates and applies an atomic batch of PatchOps to an active project.
// The store serializes concurrent batches per project so per-project caps hold without races.
func (s *Service) Update(ctx context.Context, projectID uuid.UUID, ops []PatchOp, author string) (ProjectContext, error) {
	if !isValidAuthor(author) {
		return ProjectContext{}, validationError(fmt.Sprintf("unsupported context author %q", author))
	}
	if len(ops) < 1 || len(ops) > MaxUpdatesPerBatch {
		return ProjectContext{}, validationError(fmt.Sprintf("updates must contain between 1 and %d operations", MaxUpdatesPerBatch))
	}

	c, err := s.store.ApplyPatchBatch(ctx, projectID, author, func(state CurrentState) ([]ResolvedOp, error) {
		return ResolveUpdates(ops, state)
	})
	if err != nil {
		return c, err
	}
	return s.withTemplates(ctx, projectID, c, templatesAfterWrite)
}

// SaveOnboarding atomically updates project identity/market settings and applies initial
// onboarding context (business_overview, competitors, key_pages) inside a single transaction
// so a failing context op never leaves the project row half-updated.
func (s *Service) SaveOnboarding(
	ctx context.Context,
	projectID uuid.UUID,
	in OnboardingSaveInput,
	author string,
) (projects.Project, ProjectContext, error) {
	if !isValidAuthor(author) {
		return projects.Project{}, ProjectContext{}, validationError(fmt.Sprintf("unsupported context author %q", author))
	}

	normDomain, err := projects.NormalizeDomain(domain.SanitizeNUL(in.Domain))
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}

	var normName *string
	if in.Name != nil {
		clean := strings.TrimSpace(domain.SanitizeNUL(*in.Name))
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
		clean := strings.TrimSpace(domain.SanitizeNUL(*in.BrandName))
		if utf8.RuneCountInString(clean) > maxBrandNameRunes {
			return projects.Project{}, ProjectContext{}, validationError(fmt.Sprintf("brand_name must not exceed %d characters", maxBrandNameRunes))
		}
		if clean != "" {
			normBrand = &clean
		}
	}

	// Self-domain competitor check upfront so onboarding always surfaces the canonical error.
	for _, c := range in.Competitors {
		rawComp := strings.TrimSpace(domain.SanitizeNUL(c.Domain))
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

	updated, c, err := s.store.SaveOnboarding(ctx, projectID, author, func(existing projects.Project, state CurrentState) (OnboardingProjectPatch, []ResolvedOp, error) {
		fallback := &projects.MarketDefaults{
			Country:      existing.DefaultCountry,
			LocationCode: existing.LocationCode,
			Language:     existing.DefaultLanguage,
		}
		country, locCode, lang, mErr := projects.ResolveMarket(
			in.DefaultCountry,
			in.LocationCode,
			in.DefaultLanguage,
			fallback,
		)
		if mErr != nil {
			return OnboardingProjectPatch{}, nil, mErr
		}

		var resolved []ResolvedOp
		if len(ops) > 0 {
			var rErr error
			resolved, rErr = ResolveUpdates(ops, state)
			if rErr != nil {
				return OnboardingProjectPatch{}, nil, rErr
			}
		}

		patch := OnboardingProjectPatch{
			Name:            normName,
			BrandNameSet:    brandNameSet,
			BrandName:       normBrand,
			Domain:          normDomain,
			DefaultCountry:  country,
			LocationCode:    locCode,
			DefaultLanguage: lang,
		}
		return patch, resolved, nil
	})
	if err != nil {
		return updated, c, err
	}
	c, err = s.withTemplates(ctx, projectID, c, templatesAfterWrite)
	if err != nil {
		return projects.Project{}, ProjectContext{}, err
	}
	return updated, c, nil
}
