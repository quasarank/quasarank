package projctx

import (
	"context"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
)

// OnboardingProjectPatch carries validated project identity and market attributes
// written atomically alongside initial onboarding context operations.
type OnboardingProjectPatch struct {
	Name            *string
	BrandNameSet    bool
	BrandName       *string
	Domain          string
	DefaultCountry  string
	LocationCode    int
	DefaultLanguage string
}

// WebsiteSetupStoreInput carries validated website setup fields written atomically
// inside SaveWebsiteSetup.
type WebsiteSetupStoreInput struct {
	BrandName          *string
	EffectiveDomain    string
	Overview           string
	Competitors        []CompetitorInput
	KeyPages           []KeyPageInput
	AIResearchKeywords []string
}

// Store defines the persistence contract for atomic Project Context memory and onboarding writes.
type Store interface {
	GetContext(ctx context.Context, projectID uuid.UUID) (ProjectContext, error)
	ApplyPatchBatch(ctx context.Context, projectID uuid.UUID, author string, resolve func(CurrentState) ([]ResolvedOp, error)) (ProjectContext, error)
	SaveOnboarding(ctx context.Context, projectID uuid.UUID, author string, prepare func(existing projects.Project, state CurrentState) (OnboardingProjectPatch, []ResolvedOp, error)) (projects.Project, ProjectContext, error)
	SaveWebsiteSetup(ctx context.Context, projectID uuid.UUID, author string, prepare func(existing projects.Project, existingCompetitors []Competitor) (WebsiteSetupStoreInput, bool, error)) (updated projects.Project, keywordsIgnored bool, err error)
}
