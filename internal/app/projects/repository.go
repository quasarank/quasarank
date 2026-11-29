package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Project represents one local workspace project row in projects.
type Project struct {
	ID                 uuid.UUID  `json:"id"`
	Name               string     `json:"name"`
	BrandName          *string    `json:"brand_name"`
	Domain             *string    `json:"domain"`
	DefaultCountry     string     `json:"default_country"`
	LocationCode       int        `json:"location_code"`
	DefaultLanguage    string     `json:"default_language"`
	AIResearchKeywords *string    `json:"ai_research_keywords,omitempty"`
	ArchivedAt         *time.Time `json:"archived_at"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// OptionalString distinguishes omitted PATCH fields (Set=false),
// explicit null/clear (Set=true, Value=nil), and set strings (Set=true, Value!=nil).
type OptionalString struct {
	Set   bool
	Value *string
}

// OptionalStringValue creates a set non-null OptionalString.
func OptionalStringValue(s string) OptionalString {
	return OptionalString{Set: true, Value: &s}
}

// OptionalStringNull creates a set null OptionalString that clears the field.
func OptionalStringNull() OptionalString {
	return OptionalString{Set: true, Value: nil}
}

// UnmarshalJSON tracks field presence while distinguishing null from string values.
func (o *OptionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

// CreateProjectInput carries caller-supplied attributes for creating a new project.
type CreateProjectInput struct {
	Name            string  `json:"name"`
	BrandName       *string `json:"brand_name,omitempty"`
	Domain          *string `json:"domain,omitempty"`
	DefaultCountry  *string `json:"default_country,omitempty"`
	LocationCode    *int    `json:"location_code,omitempty"`
	DefaultLanguage *string `json:"default_language,omitempty"`
}

// ProjectUpdate carries partial updates applied to an active project.
type ProjectUpdate struct {
	Name               *string        `json:"name,omitempty"`
	BrandName          OptionalString `json:"brand_name"`
	Domain             OptionalString `json:"domain"`
	DefaultCountry     *string        `json:"default_country,omitempty"`
	LocationCode       *int           `json:"location_code,omitempty"`
	DefaultLanguage    *string        `json:"default_language,omitempty"`
	AIResearchKeywords OptionalString `json:"ai_research_keywords"`
}

// Repository defines persistence operations for workspace projects.
type Repository interface {
	List(ctx context.Context, includeArchived bool) ([]Project, error)
	CountActive(ctx context.Context) (int, error)
	GetByID(ctx context.Context, id uuid.UUID, includeArchived bool) (Project, error)
	Create(ctx context.Context, p Project) (Project, error)
	TryCreateDefault(ctx context.Context) (*uuid.UUID, error)
	Update(ctx context.Context, id uuid.UUID, patch ProjectUpdate) (Project, error)
	Archive(ctx context.Context, id uuid.UUID) (Project, error)
	Restore(ctx context.Context, id uuid.UUID) (Project, error)
	Delete(ctx context.Context, id uuid.UUID) error
}

// GuardedLifecycleRepository is an optional extension implemented by transactional
// repositories to atomically guard active-project cardinality on Archive and Delete.
type GuardedLifecycleRepository interface {
	ArchiveGuarded(ctx context.Context, id uuid.UUID) (Project, error)
	DeleteGuarded(ctx context.Context, id uuid.UUID, force bool) error
}
