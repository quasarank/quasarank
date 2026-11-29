package projctx

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

// Service manages atomic Project Context shared memory and onboarding persistence.
type Service struct {
	store       Store
	projectsSvc *projects.Service
}

// NewService constructs a Project Context service backed by store and projectsSvc.
func NewService(store Store, projectsSvc *projects.Service) *Service {
	return &Service{
		store:       store,
		projectsSvc: projectsSvc,
	}
}

// GetContext returns the structured qualitative memory for an active project.
// Archived or nonexistent projects fail with domain.ErrNotFound.
func (s *Service) GetContext(ctx context.Context, projectID uuid.UUID) (ProjectContext, error) {
	return s.store.GetContext(ctx, projectID)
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

	return s.store.ApplyPatchBatch(ctx, projectID, author, func(state CurrentState) ([]ResolvedOp, error) {
		return ResolveUpdates(ops, state)
	})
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

	return s.store.SaveOnboarding(ctx, projectID, author, func(existing projects.Project, state CurrentState) (OnboardingProjectPatch, []ResolvedOp, error) {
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
}
