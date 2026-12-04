package projctx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
)

const (
	// Canonical typed section keys for the project-context vocabulary.
	SectionBusinessOverview   = "business_overview"
	SectionCurrentGoal        = "current_goal"
	SectionPositioning        = "positioning"
	SectionWritingPreferences = "writing_preferences"

	// CustomSectionKeyPrefix is prepended to custom section slugs in project_context_sections.key.
	CustomSectionKeyPrefix = "custom:"

	// Hard bounds and retention limits matching Spec Section 3.6.A.
	ProseMaxChars            = 4000 // Runes
	MaxUpdatesPerBatch       = 50
	MaxCustomSections        = 20
	MaxCompetitors           = 100
	MaxKeyPages              = 100
	ResearchLogRetentionDays = 90
	ResearchLogReadLimit     = 20

	// Patch operation discriminators (Spec Section 3.6.B).
	OpSetBrandName        = "set_brand_name"
	OpSetSection          = "set_section"
	OpSetCustomSection    = "set_custom_section"
	OpDeleteCustomSection = "delete_custom_section"
	OpAddCompetitors      = "add_competitors"
	OpRemoveCompetitors   = "remove_competitors"
	OpAddKeyPages         = "add_key_pages"
	OpRemoveKeyPages      = "remove_key_pages"
	OpAppendResearchLog   = "append_research_log"
	OpRemoveResearchLog   = "remove_research_log"

	// Allowed key page roles (matches public.project_key_pages CHECK constraint).
	RoleHub   = "hub"
	RoleSpoke = "spoke"
	RoleMoney = "money"
	RoleOther = "other"

	// Allowed context authors (matches public.project_context_* CHECK constraints).
	AuthorUser = "user"
	AuthorCLI  = "cli"
	AuthorSAM  = "sam"
	AuthorMCP  = "mcp"
)

// CanonicalSectionKeys defines the declared display and digest order for the 4 typed sections.
var CanonicalSectionKeys = []string{
	SectionBusinessOverview,
	SectionCurrentGoal,
	SectionPositioning,
	SectionWritingPreferences,
}

// CanonicalSectionLabels maps each canonical section key to its Markdown digest heading.
var CanonicalSectionLabels = map[string]string{
	SectionBusinessOverview:   "Business overview",
	SectionCurrentGoal:        "Current goal",
	SectionPositioning:        "Positioning",
	SectionWritingPreferences: "Writing preferences",
}

// Section represents one stored canonical prose section.
type Section struct {
	Key       string    `json:"key"`
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// CustomSection represents one stored custom:<slug> prose section.
type CustomSection struct {
	Slug      string    `json:"slug"`
	Title     *string   `json:"title"`
	Content   string    `json:"content"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// Competitor represents one tracked competitor domain for a project.
type Competitor struct {
	ID        uuid.UUID `json:"id"`
	Domain    string    `json:"domain"`
	Name      *string   `json:"name"`
	Notes     *string   `json:"notes"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// KeyPage represents one curated key page entry for a project.
type KeyPage struct {
	ID        uuid.UUID `json:"id"`
	URL       string    `json:"url"`
	Role      string    `json:"role"`
	Topic     *string   `json:"topic"`
	Notes     *string   `json:"notes"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// ResearchLogEntry represents one entry in the 90-day rolling project research log.
type ResearchLogEntry struct {
	ID        uuid.UUID `json:"id"`
	EntryDate string    `json:"entry_date"`
	Summary   string    `json:"summary"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// ProjectContext is the full structured qualitative memory shared across Web, CLI, MCP, and SAM.
type ProjectContext struct {
	BrandName       *string            `json:"brand_name"`
	Sections        []Section          `json:"sections"`
	MissingSections []string           `json:"missing_sections"`
	CustomSections  []CustomSection    `json:"custom_sections"`
	Competitors     []Competitor       `json:"competitors"`
	KeyPages        []KeyPage          `json:"key_pages"`
	ResearchLog     []ResearchLogEntry `json:"research_log"`
	// ReportTemplates lists the built-in and project report templates visible to
	// the project. It is always a non-nil slice, so the JSON is [] rather than null.
	ReportTemplates []ReportTemplateSummary `json:"report_templates"`
}

// ReportTemplateSummary is the compact report template entry surfaced in the
// project context and its Markdown digest.
type ReportTemplateSummary struct {
	ID          uuid.UUID `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
}

// CompetitorInput carries a caller-supplied competitor entry for add_competitors or onboarding.
type CompetitorInput struct {
	Domain string  `json:"domain"`
	Name   *string `json:"name,omitempty"`
	Notes  *string `json:"notes,omitempty"`
}

// KeyPageInput carries a caller-supplied key page entry for add_key_pages or onboarding.
type KeyPageInput struct {
	URL   string  `json:"url"`
	Role  *string `json:"role,omitempty"`
	Topic *string `json:"topic,omitempty"`
	Notes *string `json:"notes,omitempty"`
}

// OnboardingSaveInput combines project identity/market updates with initial structured context.
type OnboardingSaveInput struct {
	Name             *string           `json:"name,omitempty"`
	BrandName        *string           `json:"brand_name,omitempty"`
	Domain           string            `json:"domain"`
	DefaultCountry   *string           `json:"default_country,omitempty"`
	LocationCode     *int              `json:"location_code,omitempty"`
	DefaultLanguage  *string           `json:"default_language,omitempty"`
	BusinessOverview *string           `json:"business_overview,omitempty"`
	Competitors      []CompetitorInput `json:"competitors,omitempty"`
	KeyPages         []KeyPageInput    `json:"key_pages,omitempty"`
}

// PatchOp is a disjoint discriminated union across all 10 Project Context update operations.
// UnmarshalJSON strictly enforces the allowed field set for the declared "op" discriminator.
type PatchOp struct {
	Op string `json:"op"`

	// set_brand_name
	BrandName *string `json:"brand_name,omitempty"`

	// set_section
	Section *string `json:"section,omitempty"`

	// set_custom_section, delete_custom_section
	Slug  *string `json:"slug,omitempty"`
	Title *string `json:"title,omitempty"`

	// set_section, set_custom_section
	Content *string `json:"content,omitempty"`

	// add_competitors
	Competitors []CompetitorInput `json:"competitors,omitempty"`

	// remove_competitors
	Domains []string `json:"domains,omitempty"`

	// add_key_pages
	Pages []KeyPageInput `json:"pages,omitempty"`

	// remove_key_pages
	URLs []string `json:"urls,omitempty"`

	// append_research_log
	Summary *string `json:"summary,omitempty"`

	// remove_research_log
	IDs []uuid.UUID `json:"ids,omitempty"`
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON content")
	}
	return nil
}

// UnmarshalJSON discriminates by the exact "op" field and rejects unknown or cross-op fields.
func (p *PatchOp) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return validationError("patch op must be a JSON object")
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return validationError(fmt.Sprintf("invalid patch op JSON: %v", err))
	}
	opRaw, ok := rawMap["op"]
	if !ok {
		return validationError(`patch op requires "op" field`)
	}
	var opName string
	if err := json.Unmarshal(opRaw, &opName); err != nil || opName == "" {
		return validationError(`patch op "op" must be a non-empty string`)
	}

	*p = PatchOp{Op: opName}

	switch opName {
	case OpSetBrandName:
		var payload struct {
			Op        string  `json:"op"`
			BrandName *string `json:"brand_name"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.BrandName = payload.BrandName

	case OpSetSection:
		var payload struct {
			Op      string  `json:"op"`
			Section *string `json:"section"`
			Content *string `json:"content"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Section = payload.Section
		p.Content = payload.Content

	case OpSetCustomSection:
		var payload struct {
			Op      string  `json:"op"`
			Slug    *string `json:"slug"`
			Title   *string `json:"title"`
			Content *string `json:"content"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Slug = payload.Slug
		p.Title = payload.Title
		p.Content = payload.Content

	case OpDeleteCustomSection:
		var payload struct {
			Op   string  `json:"op"`
			Slug *string `json:"slug"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Slug = payload.Slug

	case OpAddCompetitors:
		var payload struct {
			Op          string            `json:"op"`
			Competitors []CompetitorInput `json:"competitors"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Competitors = payload.Competitors

	case OpRemoveCompetitors:
		var payload struct {
			Op      string   `json:"op"`
			Domains []string `json:"domains"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Domains = payload.Domains

	case OpAddKeyPages:
		var payload struct {
			Op    string         `json:"op"`
			Pages []KeyPageInput `json:"pages"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Pages = payload.Pages

	case OpRemoveKeyPages:
		var payload struct {
			Op   string   `json:"op"`
			URLs []string `json:"urls"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.URLs = payload.URLs

	case OpAppendResearchLog:
		var payload struct {
			Op      string  `json:"op"`
			Summary *string `json:"summary"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.Summary = payload.Summary

	case OpRemoveResearchLog:
		var payload struct {
			Op  string      `json:"op"`
			IDs []uuid.UUID `json:"ids"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			return validationError(fmt.Sprintf("invalid %q op: %v", opName, err))
		}
		p.IDs = payload.IDs

	default:
		return validationError(fmt.Sprintf("unsupported patch op %q", opName))
	}

	return nil
}
