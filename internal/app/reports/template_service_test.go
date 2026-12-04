package reports_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/domain"
)

const starterHTML = "<html><body><h1>{{title}}</h1></body></html>"

func templateInput(projectID uuid.UUID, name string, by reports.CreatedBy) reports.SaveTemplateInput {
	return reports.SaveTemplateInput{
		ProjectID:    projectID,
		Name:         name,
		Description:  "Quarterly B2B SaaS SEO and GEO brief.",
		HTMLTemplate: strPtr(starterHTML),
		CreatedBy:    by,
	}
}

func TestTemplateService_CapsByAuthorUniquenessAndBuiltinReadOnly(t *testing.T) {
	ctx := context.Background()
	h := newTemplateHarness()
	pid := uuid.New()

	expectErr := func(name string, in reports.SaveTemplateInput, target error) {
		t.Helper()
		if _, _, err := h.svc.Save(ctx, in); !errors.Is(err, target) {
			t.Fatalf("%s: err = %v, want %v", name, err, target)
		}
	}
	expectOK := func(name string, in reports.SaveTemplateInput) reports.ReportTemplate {
		t.Helper()
		tmpl, _, err := h.svc.Save(ctx, in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return tmpl
	}

	// Name caps follow the author.
	expectErr("empty name", templateInput(pid, "  ", reports.CreatedByUser), domain.ErrValidation)
	expectErr("81-rune user name", templateInput(pid, strings.Repeat("u", 81), reports.CreatedByUser), domain.ErrValidation)
	expectOK("80-rune user name", templateInput(pid, strings.Repeat("v", 80), reports.CreatedByUser))
	expectOK("120-rune mcp name", templateInput(pid, strings.Repeat("m", 120), reports.CreatedByMCP))
	expectErr("121-rune mcp name", templateInput(pid, strings.Repeat("n", 121), reports.CreatedByMCP), domain.ErrValidation)

	// Description caps follow the author.
	userDesc := templateInput(pid, "User desc", reports.CreatedByUser)
	userDesc.Description = strings.Repeat("d", 201)
	expectErr("201-rune user description", userDesc, domain.ErrValidation)
	mcpDesc := templateInput(pid, "MCP desc", reports.CreatedByMCP)
	mcpDesc.Description = strings.Repeat("d", 300)
	expectOK("300-rune mcp description", mcpDesc)
	mcpDesc301 := templateInput(pid, "MCP desc 301", reports.CreatedByMCP)
	mcpDesc301.Description = strings.Repeat("d", 301)
	expectErr("301-rune mcp description", mcpDesc301, domain.ErrValidation)
	noDesc := templateInput(pid, "No desc", reports.CreatedByUser)
	noDesc.Description = " "
	expectErr("empty description", noDesc, domain.ErrValidation)

	longInstr := templateInput(pid, "Long instructions", reports.CreatedByMCP)
	longInstr.Instructions = strPtr(strings.Repeat("i", 10001))
	expectErr("10,001-rune instructions", longInstr, domain.ErrValidation)

	longHTML := templateInput(pid, "Long html", reports.CreatedByUser)
	longHTML.HTMLTemplate = strPtr(strings.Repeat("h", 65537))
	expectErr("65,537-rune html_template", longHTML, domain.ErrValidation)

	userNoHTML := templateInput(pid, "User without html", reports.CreatedByUser)
	userNoHTML.HTMLTemplate = nil
	expectErr("user save without html_template", userNoHTML, domain.ErrValidation)

	badAuthor := templateInput(pid, "System author", reports.CreatedBySystem)
	expectErr("system author", badAuthor, domain.ErrValidation)

	// Case-insensitive, trimmed uniqueness per project.
	q3 := expectOK("Q3 Brief", templateInput(pid, "Q3 Brief", reports.CreatedByUser))
	if q3.IsBuiltin || q3.ProjectID == nil || *q3.ProjectID != pid || q3.CreatedBy != reports.CreatedByUser {
		t.Fatalf("unexpected saved template: %+v", q3)
	}
	_, _, err := h.svc.Save(ctx, templateInput(pid, " q3 brief ", reports.CreatedByUser))
	if !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), q3.ID.String()) {
		t.Fatalf("duplicate name: err = %v, want ErrConflict naming %s", err, q3.ID)
	}
	expectOK("same name in another project", templateInput(uuid.New(), "Q3 Brief", reports.CreatedByUser))

	// Overwrite in place keeps created_by and created_at.
	h.clock.Advance(time.Hour)
	upd := templateInput(pid, "Q3 Brief", reports.CreatedByMCP)
	upd.TemplateID = &q3.ID
	upd.Description = "Updated."
	updated, created, err := h.svc.Save(ctx, upd)
	if err != nil || created {
		t.Fatalf("overwrite: created=%v err=%v", created, err)
	}
	if updated.CreatedBy != reports.CreatedByUser || !updated.CreatedAt.Equal(q3.CreatedAt) ||
		!updated.UpdatedAt.Equal(fixedStart.Add(time.Hour)) || updated.Description != "Updated." {
		t.Fatalf("overwrite result: %+v", updated)
	}

	// Remaining slots: 10 - project templates; built-ins are not counted.
	list, remaining, err := h.svc.List(ctx, pid)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	projectCount := 0
	for _, tmpl := range list {
		if !tmpl.IsBuiltin {
			projectCount++
		}
	}
	if projectCount != 4 {
		t.Fatalf("project templates = %d, want 4", projectCount)
	}
	if remaining != reports.MaxTemplatesPerProject-projectCount {
		t.Fatalf("remaining = %d, want %d", remaining, reports.MaxTemplatesPerProject-projectCount)
	}
	if len(list) != projectCount+3 || !list[0].IsBuiltin || !list[1].IsBuiltin || !list[2].IsBuiltin {
		t.Fatalf("List must return the 3 built-ins first, got %d items", len(list))
	}

	// The 11th project template fails; built-ins do not count.
	for i := projectCount; i < reports.MaxTemplatesPerProject; i++ {
		expectOK("fill", templateInput(pid, fmt.Sprintf("Fill %d", i), reports.CreatedByUser))
	}
	if _, remaining, _ := h.svc.List(ctx, pid); remaining != 0 {
		t.Fatalf("remaining at cap = %d, want 0", remaining)
	}
	expectErr("11th template", templateInput(pid, "Eleventh", reports.CreatedByUser), domain.ErrValidation)
	// Updating at the cap still works.
	atCap := templateInput(pid, "Q3 Brief", reports.CreatedByUser)
	atCap.TemplateID = &q3.ID
	expectOK("update at cap", atCap)

	// Built-ins are read-only.
	builtin := templateInput(pid, "Hijack", reports.CreatedByUser)
	builtin.TemplateID = &builtinExecID
	expectErr("save built-in", builtin, domain.ErrConflict)
	if err := h.svc.Delete(ctx, pid, builtinExecID); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete built-in: err = %v, want ErrConflict", err)
	}
	if h.repo.count("Update") != 2 || h.repo.count("Delete") != 0 {
		t.Fatalf("built-in guard must stop before the repo write (Update=%d Delete=%d)", h.repo.count("Update"), h.repo.count("Delete"))
	}

	// Another project's template is invisible.
	other := uuid.New()
	foreign := h.repo.addProjectTemplate(other, "Foreign")
	steal := templateInput(pid, "Steal", reports.CreatedByUser)
	steal.TemplateID = &foreign
	expectErr("overwrite another project's template", steal, domain.ErrNotFound)
	if err := h.svc.Delete(ctx, pid, foreign); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("delete another project's template: err = %v, want ErrNotFound", err)
	}

	if err := h.svc.Delete(ctx, pid, q3.ID); err != nil {
		t.Fatalf("delete own template: %v", err)
	}
	if _, remaining, _ := h.svc.List(ctx, pid); remaining != 1 {
		t.Fatalf("remaining after delete = %d, want 1", remaining)
	}
}

func TestTemplateService_MCPSaveWithoutHTMLUsesBuiltinStarter(t *testing.T) {
	ctx := context.Background()
	h := newTemplateHarness()
	pid := uuid.New()

	in := templateInput(pid, "Agent brief", reports.CreatedByMCP)
	in.HTMLTemplate = nil
	in.Instructions = strPtr("  Lead with the verdict.  ")
	tmpl, created, err := h.svc.Save(ctx, in)
	if err != nil || !created {
		t.Fatalf("MCP save: created=%v err=%v", created, err)
	}
	if tmpl.HTMLTemplate != builtinExecHTML {
		t.Fatalf("html_template = %q, want the built-in executive starter", tmpl.HTMLTemplate)
	}
	if tmpl.Instructions != "Lead with the verdict." {
		t.Fatalf("instructions = %q", tmpl.Instructions)
	}
	if tmpl.CreatedBy != reports.CreatedByMCP {
		t.Fatalf("created_by = %q", tmpl.CreatedBy)
	}

	agent := templateInput(pid, "SAM brief", reports.CreatedByAgent)
	agent.HTMLTemplate = nil
	if tmpl, _, err := h.svc.Save(ctx, agent); err != nil || tmpl.HTMLTemplate != builtinExecHTML {
		t.Fatalf("agent save without html: %v", err)
	}

	// An overwrite without HTML keeps the stored starter instead of resetting it.
	custom := templateInput(pid, "Custom", reports.CreatedByMCP)
	custom.HTMLTemplate = strPtr("<html><body>custom</body></html>")
	saved, _, err := h.svc.Save(ctx, custom)
	if err != nil {
		t.Fatalf("custom save: %v", err)
	}
	keep := templateInput(pid, "Custom", reports.CreatedByMCP)
	keep.TemplateID = &saved.ID
	keep.HTMLTemplate = nil
	kept, _, err := h.svc.Save(ctx, keep)
	if err != nil || kept.HTMLTemplate != "<html><body>custom</body></html>" {
		t.Fatalf("overwrite without html: %q, %v", kept.HTMLTemplate, err)
	}
}

func TestTemplateService_ResolveAndSummaries(t *testing.T) {
	ctx := context.Background()
	h := newTemplateHarness()
	pid := uuid.New()

	own := h.repo.addProjectTemplate(pid, "Own")
	foreign := h.repo.addProjectTemplate(uuid.New(), "Foreign")

	if tmpl, err := h.svc.Resolve(ctx, pid, builtinAIVisID); err != nil || !tmpl.IsBuiltin {
		t.Fatalf("Resolve(built-in): %+v, %v", tmpl, err)
	}
	if tmpl, err := h.svc.Resolve(ctx, pid, own); err != nil || tmpl.ID != own {
		t.Fatalf("Resolve(own): %+v, %v", tmpl, err)
	}
	if _, err := h.svc.Resolve(ctx, pid, foreign); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Resolve(foreign): err = %v, want ErrNotFound", err)
	}
	if _, err := h.svc.Resolve(ctx, pid, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Resolve(unknown): err = %v, want ErrNotFound", err)
	}

	summaries, err := h.svc.ListTemplateSummaries(ctx, pid)
	if err != nil {
		t.Fatalf("ListTemplateSummaries: %v", err)
	}
	if len(summaries) != 4 {
		t.Fatalf("summaries = %d, want 4", len(summaries))
	}
	want := projctx.ReportTemplateSummary{
		ID:          builtinExecID,
		Name:        "Executive B2B SEO/GEO Brief",
		Description: "High-level B2B organic and AI search KPI scorecard, top wins, and prioritized next actions for leadership.",
	}
	if summaries[0] != want {
		t.Fatalf("first summary = %+v, want %+v", summaries[0], want)
	}
	if summaries[3].ID != own {
		t.Fatalf("project template must follow the built-ins")
	}

	// The lister satisfies the projctx port.
	var _ projctx.ReportTemplateLister = h.svc

	h.projects.err = domain.ErrNotFound
	if _, _, err := h.svc.List(ctx, pid); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("List on archived project: err = %v, want ErrNotFound", err)
	}
	if _, _, err := h.svc.Save(ctx, templateInput(pid, "Archived", reports.CreatedByUser)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Save on archived project: err = %v, want ErrNotFound", err)
	}
	if err := h.svc.Delete(ctx, pid, own); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Delete on archived project: err = %v, want ErrNotFound", err)
	}
}

// TestTemplateService_HTMLCapCountsStoredValue pins fix round 1: the 00010
// CHECK trims ASCII spaces only, so the html_template upper bound counts the
// value exactly as stored, and whitespace-only HTML is empty.
func TestTemplateService_HTMLCapCountsStoredValue(t *testing.T) {
	ctx := context.Background()
	h := newTemplateHarness()
	pid := uuid.New()

	body := "<html>" + strings.Repeat("h", reports.MaxTemplateHTMLRunes-len("<html></html>")) + "</html>"
	if n := len(body); n != reports.MaxTemplateHTMLRunes {
		t.Fatalf("fixture is %d runes, want %d", n, reports.MaxTemplateHTMLRunes)
	}

	for name, html := range map[string]string{
		"trailing newline": body + "\n",
		"leading tab":      "\t" + body,
		"trailing NBSP":    body + " ",
		"trailing space":   body + " ",
	} {
		in := templateInput(pid, "Cap "+name, reports.CreatedByUser)
		in.HTMLTemplate = strPtr(html)
		_, _, err := h.svc.Save(ctx, in)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s: err = %v, want ErrValidation", name, err)
		}
		if !strings.Contains(err.Error(), "html_template must be at most 65536 characters") {
			t.Fatalf("%s: err %q missing the cap message", name, err.Error())
		}
	}

	atCap := templateInput(pid, "Exactly at cap", reports.CreatedByUser)
	atCap.HTMLTemplate = strPtr(body)
	if tmpl, _, err := h.svc.Save(ctx, atCap); err != nil || tmpl.HTMLTemplate != body {
		t.Fatalf("65,536-rune html_template must pass unchanged: %v", err)
	}

	for name, html := range map[string]string{"spaces": "   ", "newlines": "\n\n", "NUL only": "\x00"} {
		in := templateInput(pid, "Empty "+name, reports.CreatedByUser)
		in.HTMLTemplate = strPtr(html)
		if _, _, err := h.svc.Save(ctx, in); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s html_template: err = %v, want ErrValidation", name, err)
		}
	}

	// Audit: the other capped fields are stored Go-trimmed, so a boundary
	// value with surrounding whitespace is accepted and stored at the cap.
	padded := templateInput(pid, "\n"+strings.Repeat("n", reports.MaxTemplateNameRunesREST)+"\t", reports.CreatedByUser)
	padded.Description = " " + strings.Repeat("d", reports.MaxTemplateDescriptionRunesREST) + "\n"
	padded.Instructions = strPtr(strings.Repeat("i", reports.MaxTemplateInstructionsRunes) + "\n")
	tmpl, _, err := h.svc.Save(ctx, padded)
	if err != nil {
		t.Fatalf("padded boundary fields: %v", err)
	}
	if len(tmpl.Name) != reports.MaxTemplateNameRunesREST || len(tmpl.Description) != reports.MaxTemplateDescriptionRunesREST ||
		len(tmpl.Instructions) != reports.MaxTemplateInstructionsRunes {
		t.Fatalf("stored lengths name=%d desc=%d instr=%d must equal the caps", len(tmpl.Name), len(tmpl.Description), len(tmpl.Instructions))
	}
}
