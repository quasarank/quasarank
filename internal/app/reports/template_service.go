package reports

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/domain"
)

var builtinExecutiveTemplateUUID = uuid.MustParse(BuiltinExecutiveTemplateID)

// TemplateService owns report template validation, the per-project cap and
// the read-only rule for built-in templates.
type TemplateService struct {
	repo     TemplateRepository
	projects ProjectGetter
	now      func() time.Time
}

// NewTemplateService builds a TemplateService. now is required.
func NewTemplateService(repo TemplateRepository, projects ProjectGetter, now func() time.Time) *TemplateService {
	if repo == nil || projects == nil || now == nil {
		panic("reports: NewTemplateService requires repo, projects and now")
	}
	return &TemplateService{repo: repo, projects: projects, now: now}
}

func templateNotFound(id uuid.UUID) error {
	return fmt.Errorf("%w: report template %s not found", domain.ErrNotFound, id)
}

func builtinReadOnly(id uuid.UUID) error {
	return fmt.Errorf("%w: report template %s is built-in and read-only", domain.ErrConflict, id)
}

// resolveVisibleTemplate returns a built-in template or one owned by
// projectID. Any other template, including another project's, is not found.
func resolveVisibleTemplate(ctx context.Context, repo TemplateRepository, projectID, templateID uuid.UUID) (ReportTemplate, error) {
	tmpl, err := repo.Get(ctx, templateID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return ReportTemplate{}, templateNotFound(templateID)
		}
		return ReportTemplate{}, err
	}
	if tmpl.IsBuiltin {
		return tmpl, nil
	}
	if tmpl.ProjectID != nil && *tmpl.ProjectID == projectID {
		return tmpl, nil
	}
	return ReportTemplate{}, templateNotFound(templateID)
}

func (s *TemplateService) requireProject(ctx context.Context, projectID uuid.UUID) error {
	_, err := s.projects.Get(ctx, projectID, false)
	return err
}

// ownedTemplate loads a template the project may write: a built-in answers
// ErrConflict and another project's template answers ErrNotFound.
func (s *TemplateService) ownedTemplate(ctx context.Context, projectID, templateID uuid.UUID) (ReportTemplate, error) {
	tmpl, err := resolveVisibleTemplate(ctx, s.repo, projectID, templateID)
	if err != nil {
		return ReportTemplate{}, err
	}
	if tmpl.IsBuiltin {
		return ReportTemplate{}, builtinReadOnly(templateID)
	}
	return tmpl, nil
}

// List returns the built-in and project templates and the remaining project
// template slots (MaxTemplatesPerProject minus the project's own templates).
func (s *TemplateService) List(ctx context.Context, projectID uuid.UUID) ([]ReportTemplate, int, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return nil, 0, err
	}
	items, err := s.repo.ListVisible(ctx, projectID)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []ReportTemplate{}
	}
	own := 0
	for _, tmpl := range items {
		if !tmpl.IsBuiltin {
			own++
		}
	}
	return items, max(MaxTemplatesPerProject-own, 0), nil
}

// Save creates a project template (TemplateID nil) or overwrites one in place,
// returning the stored template and whether it was created. Built-ins are
// read-only. An MCP or agent create without HTMLTemplate copies the built-in
// executive starter HTML; an overwrite with a nil Instructions or HTMLTemplate
// keeps the stored value.
func (s *TemplateService) Save(ctx context.Context, in SaveTemplateInput) (ReportTemplate, bool, error) {
	if err := s.requireProject(ctx, in.ProjectID); err != nil {
		return ReportTemplate{}, false, err
	}
	var existing *ReportTemplate
	if in.TemplateID != nil {
		tmpl, err := s.ownedTemplate(ctx, in.ProjectID, *in.TemplateID)
		if err != nil {
			return ReportTemplate{}, false, err
		}
		existing = &tmpl
	}

	if !in.CreatedBy.valid() {
		return ReportTemplate{}, false, fmt.Errorf("%w: unsupported report template author %q", domain.ErrValidation, in.CreatedBy)
	}
	nameCap, descCap := MaxTemplateNameRunesREST, MaxTemplateDescriptionRunesREST
	if in.CreatedBy.usesMCPCaps() {
		nameCap, descCap = MaxTemplateNameRunesMCP, MaxTemplateDescriptionRunesMCP
	}

	name := strings.TrimSpace(domain.SanitizeNUL(in.Name))
	if n := utf8.RuneCountInString(name); n == 0 {
		return ReportTemplate{}, false, fmt.Errorf("%w: report template name is required", domain.ErrValidation)
	} else if n > nameCap {
		return ReportTemplate{}, false, fmt.Errorf("%w: report template name must be at most %d characters, got %d", domain.ErrValidation, nameCap, n)
	}

	description := strings.TrimSpace(domain.SanitizeNUL(in.Description))
	if n := utf8.RuneCountInString(description); n == 0 {
		return ReportTemplate{}, false, fmt.Errorf("%w: report template description is required", domain.ErrValidation)
	} else if n > descCap {
		return ReportTemplate{}, false, fmt.Errorf("%w: report template description must be at most %d characters, got %d", domain.ErrValidation, descCap, n)
	}

	var instructions string
	switch {
	case in.Instructions != nil:
		instructions = strings.TrimSpace(domain.SanitizeNUL(*in.Instructions))
		if n := utf8.RuneCountInString(instructions); n > MaxTemplateInstructionsRunes {
			return ReportTemplate{}, false, fmt.Errorf("%w: report template instructions must be at most %d characters, got %d", domain.ErrValidation, MaxTemplateInstructionsRunes, n)
		}
	case existing != nil:
		instructions = existing.Instructions
	}

	var html string
	switch {
	case in.HTMLTemplate != nil:
		// The value is stored untrimmed, and the 00010 CHECK trims only ASCII
		// spaces, so the upper bound counts the stored value exactly. Emptiness
		// uses the broader Go trim, which is never looser than the CHECK.
		html = domain.SanitizeNUL(*in.HTMLTemplate)
		if strings.TrimSpace(html) == "" {
			return ReportTemplate{}, false, fmt.Errorf("%w: report template html_template is required", domain.ErrValidation)
		}
		if n := utf8.RuneCountInString(html); n > MaxTemplateHTMLRunes {
			return ReportTemplate{}, false, fmt.Errorf("%w: report template html_template must be at most %d characters, got %d", domain.ErrValidation, MaxTemplateHTMLRunes, n)
		}
	case existing != nil:
		html = existing.HTMLTemplate
	case in.CreatedBy.usesMCPCaps():
		starter, err := s.repo.Get(ctx, builtinExecutiveTemplateUUID)
		if err != nil {
			return ReportTemplate{}, false, fmt.Errorf("load built-in starter template: %w", err)
		}
		html = starter.HTMLTemplate
	default:
		return ReportTemplate{}, false, fmt.Errorf("%w: report template html_template is required", domain.ErrValidation)
	}

	dupID, found, err := s.repo.FindIDByName(ctx, in.ProjectID, name)
	if err != nil {
		return ReportTemplate{}, false, err
	}
	if found && (existing == nil || dupID != existing.ID) {
		return ReportTemplate{}, false, fmt.Errorf("%w: a report template named %q already exists in this project (id %s)", domain.ErrConflict, name, dupID)
	}

	now := s.now().UTC()
	if existing == nil {
		count, err := s.repo.CountProject(ctx, in.ProjectID)
		if err != nil {
			return ReportTemplate{}, false, err
		}
		if count >= MaxTemplatesPerProject {
			return ReportTemplate{}, false, fmt.Errorf("%w: project already has %d report templates (max %d); delete one before saving another",
				domain.ErrValidation, count, MaxTemplatesPerProject)
		}
		projectID := in.ProjectID
		stored, err := s.repo.Insert(ctx, ReportTemplate{
			ID:           uuid.New(),
			ProjectID:    &projectID,
			Name:         name,
			Description:  description,
			Instructions: instructions,
			HTMLTemplate: html,
			CreatedBy:    in.CreatedBy,
			IsBuiltin:    false,
			CreatedAt:    now,
			UpdatedAt:    now,
		})
		if err != nil {
			return ReportTemplate{}, false, err
		}
		return stored, true, nil
	}

	next := *existing
	next.Name = name
	next.Description = description
	next.Instructions = instructions
	next.HTMLTemplate = html
	next.UpdatedAt = now
	stored, err := s.repo.Update(ctx, next)
	if err != nil {
		return ReportTemplate{}, false, err
	}
	return stored, false, nil
}

// Delete removes a project template. Built-ins answer ErrConflict and another
// project's template answers ErrNotFound. Reports keep working because their
// template_id is set to NULL.
func (s *TemplateService) Delete(ctx context.Context, projectID, templateID uuid.UUID) error {
	if err := s.requireProject(ctx, projectID); err != nil {
		return err
	}
	if _, err := s.ownedTemplate(ctx, projectID, templateID); err != nil {
		return err
	}
	return s.repo.Delete(ctx, projectID, templateID)
}

// Resolve returns a built-in template or one owned by projectID; any other
// template is ErrNotFound.
func (s *TemplateService) Resolve(ctx context.Context, projectID, templateID uuid.UUID) (ReportTemplate, error) {
	if err := s.requireProject(ctx, projectID); err != nil {
		return ReportTemplate{}, err
	}
	return resolveVisibleTemplate(ctx, s.repo, projectID, templateID)
}

// ListTemplateSummaries implements projctx.ReportTemplateLister. The project
// context store has already confirmed the project is active.
func (s *TemplateService) ListTemplateSummaries(ctx context.Context, projectID uuid.UUID) ([]projctx.ReportTemplateSummary, error) {
	items, err := s.repo.ListVisible(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]projctx.ReportTemplateSummary, 0, len(items))
	for _, tmpl := range items {
		out = append(out, projctx.ReportTemplateSummary{ID: tmpl.ID, Name: tmpl.Name, Description: tmpl.Description})
	}
	return out, nil
}

var _ projctx.ReportTemplateLister = (*TemplateService)(nil)
