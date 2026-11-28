package projects

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
)

const (
	maxProjectNameRunes      = 120
	maxProjectBrandNameRunes = 120
)

// Service orchestrates project CRUD, market resolution, domain normalization, and lifecycle guards.
type Service struct {
	repo Repository
}

// NewService constructs a project workspace service over repo.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// List returns projects ordered newest first, optionally auto-creating the cold-start Default project
// when ensureDefault is true and zero active projects exist.
func (s *Service) List(ctx context.Context, includeArchived, ensureDefault bool) ([]Project, error) {
	if ensureDefault {
		if !includeArchived {
			return s.EnsureDefault(ctx)
		}
		activeCount, err := s.repo.CountActive(ctx)
		if err != nil {
			return nil, err
		}
		if activeCount == 0 {
			if _, err := s.repo.TryCreateDefault(ctx); err != nil {
				return nil, err
			}
		}
	}
	return s.repo.List(ctx, includeArchived)
}

// EnsureDefault guarantees at least one active project exists (inserting the singleton
// ("Default", domain=NULL) row safely under concurrency) and returns the active project list.
func (s *Service) EnsureDefault(ctx context.Context) ([]Project, error) {
	active, err := s.repo.List(ctx, false)
	if err != nil {
		return nil, err
	}
	if len(active) > 0 {
		return active, nil
	}
	if _, err := s.repo.TryCreateDefault(ctx); err != nil {
		return nil, err
	}
	return s.repo.List(ctx, false)
}

// Get retrieves one project by ID.
func (s *Service) Get(ctx context.Context, id uuid.UUID, includeArchived bool) (Project, error) {
	return s.repo.GetByID(ctx, id, includeArchived)
}

// Create validates and normalizes domain and market settings, then inserts a new project.
func (s *Service) Create(ctx context.Context, in CreateProjectInput) (Project, error) {
	name, err := normalizeProjectName(in.Name)
	if err != nil {
		return Project{}, err
	}

	brandName, err := normalizeBrandName(in.BrandName)
	if err != nil {
		return Project{}, err
	}

	var normDomain *string
	if in.Domain != nil {
		cleaned := postgres.SanitizeNUL(*in.Domain)
		d, domErr := NormalizeDomain(cleaned)
		if domErr != nil {
			return Project{}, domErr
		}
		normDomain = &d
	}

	country, locCode, lang, err := ResolveMarket(in.DefaultCountry, in.LocationCode, in.DefaultLanguage, nil)
	if err != nil {
		return Project{}, err
	}

	return s.repo.Create(ctx, Project{
		ID:              uuid.New(),
		Name:            name,
		BrandName:       brandName,
		Domain:          normDomain,
		DefaultCountry:  country,
		LocationCode:    locCode,
		DefaultLanguage: lang,
	})
}

// Update validates and applies partial updates to an active project.
func (s *Service) Update(ctx context.Context, id uuid.UUID, patch ProjectUpdate) (Project, error) {
	existing, err := s.repo.GetByID(ctx, id, false)
	if err != nil {
		return Project{}, err
	}

	var normPatch ProjectUpdate

	if patch.Name != nil {
		name, nameErr := normalizeProjectName(*patch.Name)
		if nameErr != nil {
			return Project{}, nameErr
		}
		normPatch.Name = &name
	}

	if patch.BrandName.Set {
		normPatch.BrandName.Set = true
		if patch.BrandName.Value != nil {
			bn, bnErr := normalizeBrandName(patch.BrandName.Value)
			if bnErr != nil {
				return Project{}, bnErr
			}
			normPatch.BrandName.Value = bn
		}
	}

	if patch.Domain.Set {
		normPatch.Domain.Set = true
		if patch.Domain.Value != nil {
			cleaned := postgres.SanitizeNUL(*patch.Domain.Value)
			d, domErr := NormalizeDomain(cleaned)
			if domErr != nil {
				return Project{}, domErr
			}
			normPatch.Domain.Value = &d
		}
	}

	if patch.AIResearchKeywords.Set {
		normPatch.AIResearchKeywords.Set = true
		if patch.AIResearchKeywords.Value != nil {
			cleaned := postgres.SanitizeNUL(*patch.AIResearchKeywords.Value)
			normPatch.AIResearchKeywords.Value = &cleaned
		}
	}

	if patch.DefaultCountry != nil || patch.LocationCode != nil || patch.DefaultLanguage != nil {
		fallback := &MarketDefaults{
			Country:      existing.DefaultCountry,
			LocationCode: existing.LocationCode,
			Language:     existing.DefaultLanguage,
		}
		country, locCode, lang, mErr := ResolveMarket(patch.DefaultCountry, patch.LocationCode, patch.DefaultLanguage, fallback)
		if mErr != nil {
			return Project{}, mErr
		}
		normPatch.DefaultCountry = &country
		normPatch.LocationCode = &locCode
		normPatch.DefaultLanguage = &lang
	}

	return s.repo.Update(ctx, id, normPatch)
}

// Archive soft-archives a project, rejecting attempts to archive the sole remaining active project.
func (s *Service) Archive(ctx context.Context, id uuid.UUID) (Project, error) {
	if g, ok := s.repo.(guardedLifecycleRepo); ok {
		return g.ArchiveGuarded(ctx, id)
	}
	if _, err := s.repo.GetByID(ctx, id, false); err != nil {
		return Project{}, err
	}
	activeCount, err := s.repo.CountActive(ctx)
	if err != nil {
		return Project{}, err
	}
	if activeCount <= 1 {
		return Project{}, fmt.Errorf("%w: cannot archive the only active project", domain.ErrConflict)
	}
	return s.repo.Archive(ctx, id)
}

// Restore clears archived_at on a previously archived project.
func (s *Service) Restore(ctx context.Context, id uuid.UUID) (Project, error) {
	return s.repo.Restore(ctx, id)
}

// Delete permanently removes a project (and cascades child tables), rejecting deletion of
// the sole remaining active project unless force is true.
func (s *Service) Delete(ctx context.Context, id uuid.UUID, force bool) error {
	if g, ok := s.repo.(guardedLifecycleRepo); ok {
		return g.DeleteGuarded(ctx, id, force)
	}
	existing, err := s.repo.GetByID(ctx, id, true)
	if err != nil {
		return err
	}
	if !force && existing.ArchivedAt == nil {
		activeCount, err := s.repo.CountActive(ctx)
		if err != nil {
			return err
		}
		if activeCount <= 1 {
			return fmt.Errorf("%w: cannot delete the only active project without force", domain.ErrConflict)
		}
	}
	return s.repo.Delete(ctx, id)
}

func normalizeProjectName(raw string) (string, error) {
	clean := strings.TrimSpace(postgres.SanitizeNUL(raw))
	n := utf8.RuneCountInString(clean)
	if n < 1 || n > maxProjectNameRunes {
		return "", fmt.Errorf("%w: project name must be between 1 and %d characters", domain.ErrValidation, maxProjectNameRunes)
	}
	return clean, nil
}

func normalizeBrandName(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	clean := strings.TrimSpace(postgres.SanitizeNUL(*raw))
	if clean == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(clean) > maxProjectBrandNameRunes {
		return nil, fmt.Errorf("%w: brand_name must not exceed %d characters", domain.ErrValidation, maxProjectBrandNameRunes)
	}
	return &clean, nil
}
