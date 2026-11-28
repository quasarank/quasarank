package mcptransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/projects"
)

// ProjectToolDeps are the services behind the Group 1 projects tools. Nil
// services are allowed for listing; handlers require non-nil services.
type ProjectToolDeps struct {
	Projects *projects.Service
	Context  *projctx.Service
}

const projectsGroup = "projects"

// OpenSEO bounds for create_project and the project-context patch ops.
const (
	maxProjectNameRunes     = 120
	maxProjectDomainRunes   = 255
	maxContextBrandRunes    = 120
	maxCustomSlugRunes      = 60
	maxCustomTitleRunes     = 120
	maxOpListItems          = 100
	maxCompetitorDomainRune = 255
	maxCompetitorNameRunes  = 120
	maxContextNotesRunes    = 500
	maxKeyPageURLRunes      = 2048
	maxKeyPageTopicRunes    = 200
	maxResearchSummaryRunes = 1000
)

// Fixed validation reasons. They never embed argument values.
const (
	reasonRequired         = "required"
	reasonOneOp            = "must be exactly one supported update operation"
	reasonLanguageLocation = "A language requires a location."
	reasonSlug             = "must be a lowercase slug like 'launch-plan' (max 60 characters)"
	reasonSectionKey       = "must be one of business_overview, current_goal, positioning, writing_preferences"
	reasonKeyPageRole      = "must be one of hub, spoke, money, other"
	reasonNotEmpty         = "must not be empty"
)

var (
	customSlugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	keyPageRoles      = []string{projctx.RoleHub, projctx.RoleSpoke, projctx.RoleMoney, projctx.RoleOther}
)

const updatesDescription = `Patch ops, applied in order. Set the name AI visibility looks for in answers with {brandName: "Acme"}, after the user confirms it; an empty string goes back to the project name. Clear a standard section with {section: "current_goal", content: ""}; delete a custom section with {deleteCustomSection: "slug"}; removeCompetitors takes domains, removeKeyPages takes URLs, and removeResearchLog takes entry IDs from the project context. Adds upsert by domain/url; research-log entries are date-stamped by the server.`

const customSlugDescription = "Lowercase letters and digits separated by hyphens, e.g. 'launch-plan'. No underscores or spaces. Use the same slug to edit or delete the section."

// ProjectTools returns the Group 1 projects tool definitions. Constructing and
// listing them never dereferences deps.
func ProjectTools(deps ProjectToolDeps) []ToolDefinition {
	return []ToolDefinition{
		listProjectsTool(deps),
		createProjectTool(deps),
		getProjectContextTool(deps),
		updateProjectContextTool(deps),
	}
}

// ---------------------------------------------------------------------------
// Wire DTOs (camelCase only; the services' snake_case tags never reach MCP).

type projectRowDTO struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	BrandName      *string `json:"brandName"`
	Domain         *string `json:"domain"`
	DefaultCountry string  `json:"defaultCountry"`
	LocationCode   int     `json:"locationCode"`
	LanguageCode   string  `json:"languageCode"`
	URL            string  `json:"url"`
}

type listProjectsOutput struct {
	Projects []projectRowDTO `json:"projects"`
}

type createProjectOutput struct {
	Project projectRowDTO `json:"project"`
}

type contextSectionDTO struct {
	Key       string `json:"key"`
	Content   string `json:"content"`
	UpdatedAt string `json:"updatedAt"`
	UpdatedBy string `json:"updatedBy"`
}

type contextCustomSectionDTO struct {
	Slug      string  `json:"slug"`
	Title     *string `json:"title"`
	Content   string  `json:"content"`
	UpdatedAt string  `json:"updatedAt"`
	UpdatedBy string  `json:"updatedBy"`
}

type contextCompetitorDTO struct {
	ID        string  `json:"id"`
	Domain    string  `json:"domain"`
	Name      *string `json:"name"`
	Notes     *string `json:"notes"`
	UpdatedAt string  `json:"updatedAt"`
	UpdatedBy string  `json:"updatedBy"`
}

type contextKeyPageDTO struct {
	ID        string  `json:"id"`
	URL       string  `json:"url"`
	Role      string  `json:"role"`
	Topic     *string `json:"topic"`
	Notes     *string `json:"notes"`
	UpdatedAt string  `json:"updatedAt"`
	UpdatedBy string  `json:"updatedBy"`
}

type contextResearchLogDTO struct {
	ID        string `json:"id"`
	EntryDate string `json:"entryDate"`
	Summary   string `json:"summary"`
	CreatedBy string `json:"createdBy"`
}

type contextReportTemplateDTO struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type projectContextDTO struct {
	BrandName       *string                    `json:"brandName"`
	Sections        []contextSectionDTO        `json:"sections"`
	MissingSections []string                   `json:"missingSections"`
	CustomSections  []contextCustomSectionDTO  `json:"customSections"`
	Competitors     []contextCompetitorDTO     `json:"competitors"`
	KeyPages        []contextKeyPageDTO        `json:"keyPages"`
	ResearchLog     []contextResearchLogDTO    `json:"researchLog"`
	ReportTemplates []contextReportTemplateDTO `json:"reportTemplates"`
}

// projectContextURL is the local workbench page for one project's context.
func projectContextURL(ctx context.Context, id string) string {
	return strings.TrimRight(CallerFrom(ctx).BaseURL, "/") + "/projects/" + id + "/context"
}

func projectRow(ctx context.Context, p projects.Project) projectRowDTO {
	id := p.ID.String()
	return projectRowDTO{
		ID:             id,
		Name:           p.Name,
		BrandName:      p.BrandName,
		Domain:         p.Domain,
		DefaultCountry: p.DefaultCountry,
		LocationCode:   p.LocationCode,
		LanguageCode:   p.DefaultLanguage,
		URL:            projectContextURL(ctx, id),
	}
}

// projectLine is OpenSEO's one-line project summary without the list prefix.
func projectLine(p projects.Project) string {
	domain := ""
	if p.Domain != nil && *p.Domain != "" {
		domain = " (" + *p.Domain + ")"
	}
	return fmt.Sprintf("%s  %s%s  market:%d/%s", p.ID, p.Name, domain, p.LocationCode, p.DefaultLanguage)
}

// formatProjectListText renders the list_projects text block.
func formatProjectListText(list []projects.Project) string {
	lines := make([]string, 0, len(list))
	if len(list) == 0 {
		lines = append(lines, "No projects yet. Ask the user for their website, then call create_project with its domain. Creating a project uses no credits.")
	}
	for _, p := range list {
		lines = append(lines, "- "+projectLine(p))
	}
	return fmt.Sprintf("Projects (%d):\n%s", len(list), strings.Join(lines, "\n"))
}

func formatContextTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// toContextDTO maps the service context onto the camelCase wire shape with
// every slice non-nil.
func toContextDTO(c projctx.ProjectContext) projectContextDTO {
	out := projectContextDTO{
		BrandName:       c.BrandName,
		Sections:        make([]contextSectionDTO, 0, len(c.Sections)),
		MissingSections: append(make([]string, 0, len(c.MissingSections)), c.MissingSections...),
		CustomSections:  make([]contextCustomSectionDTO, 0, len(c.CustomSections)),
		Competitors:     make([]contextCompetitorDTO, 0, len(c.Competitors)),
		KeyPages:        make([]contextKeyPageDTO, 0, len(c.KeyPages)),
		ResearchLog:     make([]contextResearchLogDTO, 0, len(c.ResearchLog)),
		ReportTemplates: []contextReportTemplateDTO{},
	}
	for _, s := range c.Sections {
		out.Sections = append(out.Sections, contextSectionDTO{
			Key: s.Key, Content: s.Content, UpdatedAt: formatContextTime(s.UpdatedAt), UpdatedBy: s.UpdatedBy,
		})
	}
	for _, s := range c.CustomSections {
		out.CustomSections = append(out.CustomSections, contextCustomSectionDTO{
			Slug: s.Slug, Title: s.Title, Content: s.Content, UpdatedAt: formatContextTime(s.UpdatedAt), UpdatedBy: s.UpdatedBy,
		})
	}
	for _, r := range c.Competitors {
		out.Competitors = append(out.Competitors, contextCompetitorDTO{
			ID: r.ID.String(), Domain: r.Domain, Name: r.Name, Notes: r.Notes,
			UpdatedAt: formatContextTime(r.UpdatedAt), UpdatedBy: r.UpdatedBy,
		})
	}
	for _, r := range c.KeyPages {
		out.KeyPages = append(out.KeyPages, contextKeyPageDTO{
			ID: r.ID.String(), URL: r.URL, Role: r.Role, Topic: r.Topic, Notes: r.Notes,
			UpdatedAt: formatContextTime(r.UpdatedAt), UpdatedBy: r.UpdatedBy,
		})
	}
	for _, e := range c.ResearchLog {
		out.ResearchLog = append(out.ResearchLog, contextResearchLogDTO{
			ID: e.ID.String(), EntryDate: e.EntryDate, Summary: e.Summary, CreatedBy: e.CreatedBy,
		})
	}
	return out
}

// contextOutput builds the shared get/update result.
func contextOutput(ctx context.Context, id, text string, c projctx.ProjectContext) ToolOutput {
	return ToolOutput{
		Text:              text,
		StructuredContent: toContextDTO(c),
		Meta:              map[string]any{"projectId": id, "url": projectContextURL(ctx, id)},
	}
}

// ---------------------------------------------------------------------------
// Schemas.

func nullableString() map[string]any { return map[string]any{"type": []any{"string", "null"}} }

func projectRowSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":             map[string]any{"type": "string"},
			"name":           map[string]any{"type": "string"},
			"brandName":      nullableString(),
			"domain":         nullableString(),
			"defaultCountry": map[string]any{"type": "string"},
			"locationCode":   map[string]any{"type": "integer"},
			"languageCode":   map[string]any{"type": "string"},
			"url":            map[string]any{"type": "string"},
		},
	}
}

func looseObjectArray() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "object"}}
}

func projectContextOutputSchema() json.RawMessage {
	return OpenObjectSchema(map[string]any{
		"brandName":       nullableString(),
		"sections":        looseObjectArray(),
		"missingSections": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"customSections":  looseObjectArray(),
		"competitors":     looseObjectArray(),
		"keyPages":        looseObjectArray(),
		"researchLog":     looseObjectArray(),
		"reportTemplates": looseObjectArray(),
	})
}

func boundedString(minRunes, maxRunes int) map[string]any {
	s := map[string]any{"type": "string", "maxLength": maxRunes}
	if minRunes > 0 {
		s["minLength"] = minRunes
	}
	return s
}

func slugSchema() map[string]any {
	return map[string]any{
		"type":        "string",
		"maxLength":   maxCustomSlugRunes,
		"pattern":     customSlugPattern.String(),
		"description": customSlugDescription,
	}
}

func boundedArray(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "minItems": 1, "maxItems": maxOpListItems, "items": items}
}

// closedOp is one strict patch-op member schema.
func closedOp(properties map[string]any, required ...string) map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             required,
		"additionalProperties": false,
	}
}

func updateOpSchemas() []any {
	competitor := closedOp(map[string]any{
		"domain": boundedString(1, maxCompetitorDomainRune),
		"name":   boundedString(0, maxCompetitorNameRunes),
		"notes":  boundedString(0, maxContextNotesRunes),
	}, "domain")
	keyPage := closedOp(map[string]any{
		"url":   boundedString(1, maxKeyPageURLRunes),
		"role":  map[string]any{"type": "string", "enum": keyPageRoles},
		"topic": boundedString(0, maxKeyPageTopicRunes),
		"notes": boundedString(0, maxContextNotesRunes),
	}, "url")
	nonEmpty := map[string]any{"type": "string", "minLength": 1}
	return []any{
		closedOp(map[string]any{"brandName": boundedString(0, maxContextBrandRunes)}, "brandName"),
		closedOp(map[string]any{
			"section": map[string]any{"type": "string", "enum": projctx.CanonicalSectionKeys},
			"content": map[string]any{"type": "string"},
		}, "section", "content"),
		closedOp(map[string]any{
			"customSection": slugSchema(),
			"title":         boundedString(1, maxCustomTitleRunes),
			"content":       map[string]any{"type": "string"},
		}, "customSection", "content"),
		closedOp(map[string]any{"deleteCustomSection": slugSchema()}, "deleteCustomSection"),
		closedOp(map[string]any{"addCompetitors": boundedArray(competitor)}, "addCompetitors"),
		closedOp(map[string]any{"removeCompetitors": boundedArray(nonEmpty)}, "removeCompetitors"),
		closedOp(map[string]any{"addKeyPages": boundedArray(keyPage)}, "addKeyPages"),
		closedOp(map[string]any{"removeKeyPages": boundedArray(nonEmpty)}, "removeKeyPages"),
		closedOp(map[string]any{
			"removeResearchLog": boundedArray(map[string]any{"type": "string", "pattern": UUIDPattern}),
		}, "removeResearchLog"),
		closedOp(map[string]any{
			"appendResearchLog": closedOp(map[string]any{"summary": boundedString(1, maxResearchSummaryRunes)}, "summary"),
		}, "appendResearchLog"),
	}
}

// withSchemaKeyword adds one top-level keyword to a static schema.
func withSchemaKeyword(raw json.RawMessage, key string, value any) json.RawMessage {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		panic("mcptransport: static schema does not parse: " + err.Error())
	}
	m[key] = value
	return mustMarshalSchema(m)
}

// ---------------------------------------------------------------------------
// Shared validation helpers.

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func checkRunes(issues *InputIssues, path, value string, minRunes, maxRunes int) {
	if n := runeLen(value); n < minRunes || n > maxRunes {
		if minRunes > 0 {
			issues.Add(path, "must be "+strconv.Itoa(minRunes)+" to "+strconv.Itoa(maxRunes)+" characters")
		} else {
			issues.Add(path, "must be at most "+strconv.Itoa(maxRunes)+" characters")
		}
	}
}

// trimOptional trims *s and checks it against maxRunes.
func trimOptional(issues *InputIssues, path string, s *string, maxRunes int) *string {
	if s == nil {
		return nil
	}
	v := strings.TrimSpace(*s)
	checkRunes(issues, path, v, 0, maxRunes)
	return &v
}

func checkItemCount(issues *InputIssues, path string, n, maxItems int) bool {
	if n < 1 || n > maxItems {
		issues.Add(path, "must contain 1 to "+strconv.Itoa(maxItems)+" items")
		return false
	}
	return true
}

func checkSlug(issues *InputIssues, path, raw string) string {
	slug := strings.TrimSpace(raw)
	if slug == "" || runeLen(slug) > maxCustomSlugRunes || !customSlugPattern.MatchString(slug) {
		issues.Add(path, reasonSlug)
	}
	return slug
}

// ---------------------------------------------------------------------------
// list_projects

func listProjectsTool(deps ProjectToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "list_projects",
		Title: "List projects",
		Description: "List the user's projects with their id, name, domain, and default market. Use it whenever another Quasarank tool needs a projectId: pass the project's id. " +
			"Tools fall back to the project's default market when a call omits location or language. Uses no credits. When there is no project yet, use create_project.",
		InputSchema:  ObjectSchema(nil),
		OutputSchema: OpenObjectSchema(map[string]any{"projects": map[string]any{"type": "array", "items": projectRowSchema()}}),
		Group:        projectsGroup,
		Annotations:  &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct{}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			list, err := deps.Projects.List(ctx, false, false)
			if err != nil {
				return ToolOutput{}, err
			}
			rows := make([]projectRowDTO, 0, len(list))
			for _, p := range list {
				rows = append(rows, projectRow(ctx, p))
			}
			return ToolOutput{
				Text:              formatProjectListText(list),
				StructuredContent: listProjectsOutput{Projects: rows},
				Meta:              map[string]any{"url": strings.TrimRight(CallerFrom(ctx).BaseURL, "/") + "/"},
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// create_project

type createProjectArgs struct {
	Name         string  `json:"name"`
	Domain       *string `json:"domain"`
	LocationCode *int    `json:"locationCode"`
	LanguageCode *string `json:"languageCode"`
}

func createProjectTool(deps ProjectToolDeps) ToolDefinition {
	input := ObjectSchema(map[string]any{
		"name": map[string]any{
			"type": "string", "minLength": 1, "maxLength": maxProjectNameRunes,
			"description": "Project name (1-120 characters).",
		},
		"domain": map[string]any{
			"type": "string", "maxLength": maxProjectDomainRunes,
			"description": `Optional root domain for the project, e.g. "example.com" (host only, no scheme or path). Sets the default target for domain, backlink, and rank tools.`,
		},
		"locationCode": map[string]any{
			"type":        "integer",
			"description": "Optional DataForSEO location code for the project's default market (e.g. 2840 = United States, 2504 = Morocco). Falls back to 2840 (United States) when omitted.",
		},
		"languageCode": map[string]any{
			"type":        "string",
			"description": `Optional language code (e.g. "en", "fr"). Requires locationCode; derived from the location when omitted.`,
		},
	}, "name")
	input = withSchemaKeyword(input, "dependentRequired", map[string]any{"languageCode": []string{"locationCode"}})
	return ToolDefinition{
		Name:  "create_project",
		Title: "Create project",
		Description: "Create a project in the user's workspace. Provide a name, and optionally a domain and a default market (locationCode and languageCode; a languageCode requires a locationCode). " +
			"Pass the returned id as projectId to other Quasarank tools. Uses no credits. Call list_projects first to avoid creating a duplicate.",
		InputSchema:  input,
		OutputSchema: OpenObjectSchema(map[string]any{"project": projectRowSchema()}),
		Group:        projectsGroup,
		IsWrite:      true,
		Annotations:  &ToolAnnotations{},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in createProjectArgs
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			name := strings.TrimSpace(in.Name)
			checkRunes(&issues, "name", name, 1, maxProjectNameRunes)
			var domain *string
			if in.Domain != nil {
				if d := strings.TrimSpace(*in.Domain); d != "" {
					checkRunes(&issues, "domain", d, 0, maxProjectDomainRunes)
					domain = &d
				}
			}
			if in.LanguageCode != nil && in.LocationCode == nil {
				issues.Add("languageCode", reasonLanguageLocation)
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			p, err := deps.Projects.Create(ctx, projects.CreateProjectInput{
				Name:            name,
				Domain:          domain,
				LocationCode:    in.LocationCode,
				DefaultLanguage: in.LanguageCode,
			})
			if err != nil {
				return ToolOutput{}, err
			}
			row := projectRow(ctx, p)
			return ToolOutput{
				Text:              "Created project " + projectLine(p),
				StructuredContent: createProjectOutput{Project: row},
				Meta:              map[string]any{"url": row.URL},
			}, nil
		},
	}
}

// ---------------------------------------------------------------------------
// get_project_context

func getProjectContextTool(deps ProjectToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "get_project_context",
		Title: "Get project context",
		Description: "Read a project's shared memory: business overview, current goal, positioning, writing preferences, custom sections, competitors, key pages, and the recent research log. " +
			"Call it before SEO work to ground the work in what the user already told Quasarank, and check the research log before buying the same research again. " +
			"Uses no credits. To fill sections listed as missing, use update_project_context.",
		InputSchema:       ObjectSchema(map[string]any{"projectId": ProjectIDProperty()}, "projectId"),
		OutputSchema:      projectContextOutputSchema(),
		Group:             projectsGroup,
		RequiresProjectID: true,
		Annotations:       &ToolAnnotations{ReadOnlyHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string `json:"projectId"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			id := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			c, err := deps.Context.GetContext(ctx, id)
			if err != nil {
				return ToolOutput{}, err
			}
			return contextOutput(ctx, id.String(), projctx.RenderMarkdownDigest(c), c), nil
		},
	}
}

// ---------------------------------------------------------------------------
// update_project_context

type competitorWire struct {
	Domain string  `json:"domain"`
	Name   *string `json:"name"`
	Notes  *string `json:"notes"`
}

type keyPageWire struct {
	URL   string  `json:"url"`
	Role  *string `json:"role"`
	Topic *string `json:"topic"`
	Notes *string `json:"notes"`
}

type researchLogWire struct {
	Summary *string `json:"summary"`
}

// updateOpWire is the union of every OpenSEO patch-op key. Exactly one
// discriminating key may be present (content and title only as companions).
type updateOpWire struct {
	BrandName           *string           `json:"brandName"`
	Section             *string           `json:"section"`
	Content             *string           `json:"content"`
	CustomSection       *string           `json:"customSection"`
	Title               *string           `json:"title"`
	DeleteCustomSection *string           `json:"deleteCustomSection"`
	AddCompetitors      *[]competitorWire `json:"addCompetitors"`
	RemoveCompetitors   *[]string         `json:"removeCompetitors"`
	AddKeyPages         *[]keyPageWire    `json:"addKeyPages"`
	RemoveKeyPages      *[]string         `json:"removeKeyPages"`
	RemoveResearchLog   *[]string         `json:"removeResearchLog"`
	AppendResearchLog   *researchLogWire  `json:"appendResearchLog"`
}

// discriminators lists the op-identifying keys present in w.
func (w updateOpWire) discriminators() []string {
	var keys []string
	add := func(present bool, key string) {
		if present {
			keys = append(keys, key)
		}
	}
	add(w.BrandName != nil, "brandName")
	add(w.Section != nil, "section")
	add(w.CustomSection != nil, "customSection")
	add(w.DeleteCustomSection != nil, "deleteCustomSection")
	add(w.AddCompetitors != nil, "addCompetitors")
	add(w.RemoveCompetitors != nil, "removeCompetitors")
	add(w.AddKeyPages != nil, "addKeyPages")
	add(w.RemoveKeyPages != nil, "removeKeyPages")
	add(w.RemoveResearchLog != nil, "removeResearchLog")
	add(w.AppendResearchLog != nil, "appendResearchLog")
	return keys
}

// translateUpdateOp strictly decodes one raw op and maps it to a PatchOp.
// Shape failures report the collapsed element path; bound failures report the
// field path below it. ok is false when the op must not be applied.
func translateUpdateOp(issues *InputIssues, i int, raw json.RawMessage) (projctx.PatchOp, bool) {
	base := "updates." + strconv.Itoa(i)
	var w updateOpWire
	if err := DecodeArgs(raw, &w); err != nil {
		reason := reasonOneOp
		var inputErr *InputError
		if errors.As(err, &inputErr) && len(inputErr.Reasons) > 0 {
			reason = inputErr.Reasons[0]
		}
		issues.Add(base, reason)
		return projctx.PatchOp{}, false
	}
	keys := w.discriminators()
	if len(keys) != 1 {
		issues.Add(base, reasonOneOp)
		return projctx.PatchOp{}, false
	}
	key := keys[0]
	hasContent := w.Content != nil
	if (hasContent && key != "section" && key != "customSection") || (w.Title != nil && key != "customSection") {
		issues.Add(base, reasonOneOp)
		return projctx.PatchOp{}, false
	}
	before := len(issues.fields)
	var op projctx.PatchOp
	switch key {
	case "brandName":
		op = projctx.PatchOp{Op: projctx.OpSetBrandName, BrandName: trimOptional(issues, base+".brandName", w.BrandName, maxContextBrandRunes)}
	case "section":
		if !slices.Contains(projctx.CanonicalSectionKeys, *w.Section) {
			issues.Add(base+".section", reasonSectionKey)
		}
		if !hasContent {
			issues.Add(base+".content", reasonRequired)
		}
		op = projctx.PatchOp{Op: projctx.OpSetSection, Section: w.Section, Content: w.Content}
	case "customSection":
		slug := checkSlug(issues, base+".customSection", *w.CustomSection)
		var title *string
		if w.Title != nil {
			t := strings.TrimSpace(*w.Title)
			checkRunes(issues, base+".title", t, 1, maxCustomTitleRunes)
			title = &t
		}
		if !hasContent {
			issues.Add(base+".content", reasonRequired)
		}
		op = projctx.PatchOp{Op: projctx.OpSetCustomSection, Slug: &slug, Title: title, Content: w.Content}
	case "deleteCustomSection":
		slug := checkSlug(issues, base+".deleteCustomSection", *w.DeleteCustomSection)
		op = projctx.PatchOp{Op: projctx.OpDeleteCustomSection, Slug: &slug}
	case "addCompetitors":
		path := base + ".addCompetitors"
		list := *w.AddCompetitors
		checkItemCount(issues, path, len(list), maxOpListItems)
		items := make([]projctx.CompetitorInput, 0, len(list))
		for j, c := range list {
			item := path + "." + strconv.Itoa(j)
			d := strings.TrimSpace(c.Domain)
			checkRunes(issues, item+".domain", d, 1, maxCompetitorDomainRune)
			items = append(items, projctx.CompetitorInput{
				Domain: d,
				Name:   trimOptional(issues, item+".name", c.Name, maxCompetitorNameRunes),
				Notes:  trimOptional(issues, item+".notes", c.Notes, maxContextNotesRunes),
			})
		}
		op = projctx.PatchOp{Op: projctx.OpAddCompetitors, Competitors: items}
	case "removeCompetitors":
		op = projctx.PatchOp{Op: projctx.OpRemoveCompetitors, Domains: trimmedList(issues, base+".removeCompetitors", *w.RemoveCompetitors)}
	case "addKeyPages":
		path := base + ".addKeyPages"
		list := *w.AddKeyPages
		checkItemCount(issues, path, len(list), maxOpListItems)
		items := make([]projctx.KeyPageInput, 0, len(list))
		for j, p := range list {
			item := path + "." + strconv.Itoa(j)
			u := strings.TrimSpace(p.URL)
			checkRunes(issues, item+".url", u, 1, maxKeyPageURLRunes)
			if p.Role != nil && !slices.Contains(keyPageRoles, *p.Role) {
				issues.Add(item+".role", reasonKeyPageRole)
			}
			items = append(items, projctx.KeyPageInput{
				URL:   u,
				Role:  p.Role,
				Topic: trimOptional(issues, item+".topic", p.Topic, maxKeyPageTopicRunes),
				Notes: trimOptional(issues, item+".notes", p.Notes, maxContextNotesRunes),
			})
		}
		op = projctx.PatchOp{Op: projctx.OpAddKeyPages, Pages: items}
	case "removeKeyPages":
		op = projctx.PatchOp{Op: projctx.OpRemoveKeyPages, URLs: trimmedList(issues, base+".removeKeyPages", *w.RemoveKeyPages)}
	case "removeResearchLog":
		path := base + ".removeResearchLog"
		list := *w.RemoveResearchLog
		checkItemCount(issues, path, len(list), maxOpListItems)
		op = projctx.PatchOp{Op: projctx.OpRemoveResearchLog}
		for j, raw := range list {
			op.IDs = append(op.IDs, ParseUUIDArg(issues, path+"."+strconv.Itoa(j), raw))
		}
	case "appendResearchLog":
		path := base + ".appendResearchLog.summary"
		if w.AppendResearchLog.Summary == nil {
			issues.Add(path, reasonRequired)
			return projctx.PatchOp{}, false
		}
		s := strings.TrimSpace(*w.AppendResearchLog.Summary)
		checkRunes(issues, path, s, 1, maxResearchSummaryRunes)
		op = projctx.PatchOp{Op: projctx.OpAppendResearchLog, Summary: &s}
	}
	return op, len(issues.fields) == before
}

// trimmedList trims each entry and requires 1..100 non-empty entries.
func trimmedList(issues *InputIssues, path string, list []string) []string {
	checkItemCount(issues, path, len(list), maxOpListItems)
	out := make([]string, 0, len(list))
	for j, v := range list {
		v = strings.TrimSpace(v)
		if v == "" {
			issues.Add(path+"."+strconv.Itoa(j), reasonNotEmpty)
		}
		out = append(out, v)
	}
	return out
}

func updateProjectContextTool(deps ProjectToolDeps) ToolDefinition {
	return ToolDefinition{
		Name:  "update_project_context",
		Title: "Update project context",
		Description: "Add, edit, or delete entries in a project's shared memory, which the app, SAM, and other agents all read. " +
			"Sections are prose (~4,000 characters max), competitors and key pages are curated shortlists (100 max each), and appendResearchLog records research already bought. " +
			"Confirm facts with the user before storing them. Uses no credits. Call get_project_context first to find entries to remove.",
		InputSchema: ObjectSchema(map[string]any{
			"projectId": ProjectIDProperty(),
			"updates": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    projctx.MaxUpdatesPerBatch,
				"items":       map[string]any{"anyOf": updateOpSchemas()},
				"description": updatesDescription,
			},
		}, "projectId", "updates"),
		OutputSchema:      projectContextOutputSchema(),
		Group:             projectsGroup,
		RequiresProjectID: true,
		IsWrite:           true,
		Annotations:       &ToolAnnotations{DestructiveHint: true},
		Handler: func(ctx context.Context, args json.RawMessage) (ToolOutput, error) {
			var in struct {
				ProjectID string            `json:"projectId"`
				Updates   []json.RawMessage `json:"updates"`
			}
			if err := DecodeArgs(args, &in); err != nil {
				return ToolOutput{}, err
			}
			var issues InputIssues
			id := ParseUUIDArg(&issues, "projectId", in.ProjectID)
			ops := make([]projctx.PatchOp, 0, len(in.Updates))
			if checkItemCount(&issues, "updates", len(in.Updates), projctx.MaxUpdatesPerBatch) {
				for i, raw := range in.Updates {
					if op, ok := translateUpdateOp(&issues, i, raw); ok {
						ops = append(ops, op)
					}
				}
			}
			if err := issues.Err(); err != nil {
				return ToolOutput{}, err
			}
			c, err := deps.Context.Update(ctx, id, ops, CallerFrom(ctx).Author())
			if err != nil {
				return ToolOutput{}, err
			}
			text := fmt.Sprintf("Updated project context (%d change(s)).\n\n%s", len(in.Updates), projctx.RenderMarkdownDigest(c))
			return contextOutput(ctx, id.String(), text, c), nil
		},
	}
}
