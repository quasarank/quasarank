package projctx

import (
	"fmt"
	"strings"
)

func pushSection(lines *[]string, heading string, body []string) {
	*lines = append(*lines, "## "+heading, "")
	if len(body) > 0 {
		*lines = append(*lines, body...)
	} else {
		*lines = append(*lines, "_Empty_")
	}
	*lines = append(*lines, "")
}

// RenderMarkdownDigest renders the canonical "# Project context" Markdown digest
// shared across Web, CLI, MCP, and SAM.
func RenderMarkdownDigest(c ProjectContext) string {
	lines := []string{"# Project context", ""}

	if c.BrandName != nil && *c.BrandName != "" {
		pushSection(&lines, "Brand name", []string{*c.BrandName})
	}

	sectionByKey := make(map[string]Section, len(c.Sections))
	for _, s := range c.Sections {
		sectionByKey[s.Key] = s
	}

	for _, key := range CanonicalSectionKeys {
		if sec, ok := sectionByKey[key]; ok {
			pushSection(&lines, CanonicalSectionLabels[key], []string{sec.Content})
		} else {
			pushSection(&lines, CanonicalSectionLabels[key], nil)
		}
	}

	for _, custom := range c.CustomSections {
		heading := custom.Slug
		if custom.Title != nil && *custom.Title != "" {
			heading = *custom.Title
		}
		pushSection(&lines, heading, []string{custom.Content})
	}

	competitorLines := make([]string, 0, len(c.Competitors))
	for _, comp := range c.Competitors {
		var b strings.Builder
		b.WriteString("- ")
		b.WriteString(comp.Domain)
		if comp.Name != nil && *comp.Name != "" {
			b.WriteString(" \u2014 ")
			b.WriteString(*comp.Name)
		}
		if comp.Notes != nil && *comp.Notes != "" {
			b.WriteString(" (")
			b.WriteString(*comp.Notes)
			b.WriteString(")")
		}
		competitorLines = append(competitorLines, b.String())
	}
	pushSection(&lines, "Competitors", competitorLines)

	keyPageLines := make([]string, 0, len(c.KeyPages))
	for _, page := range c.KeyPages {
		var b strings.Builder
		b.WriteString("- ")
		b.WriteString(page.URL)
		b.WriteString(" \u2014 ")
		b.WriteString(page.Role)
		if page.Topic != nil && *page.Topic != "" {
			b.WriteString(" \u00b7 ")
			b.WriteString(*page.Topic)
		}
		if page.Notes != nil && *page.Notes != "" {
			b.WriteString(" (")
			b.WriteString(*page.Notes)
			b.WriteString(")")
		}
		keyPageLines = append(keyPageLines, b.String())
	}
	pushSection(&lines, "Key pages", keyPageLines)

	logHeading := "Research log"
	if n := len(c.ResearchLog); n > 0 {
		unit := "entries"
		if n == 1 {
			unit = "entry"
		}
		logHeading = fmt.Sprintf("Research log (%d %s)", n, unit)
	}
	logLines := make([]string, 0, len(c.ResearchLog)+2)
	for _, entry := range c.ResearchLog {
		logLines = append(logLines, fmt.Sprintf("- %s: %s [id: %s]", entry.EntryDate, entry.Summary, entry.ID.String()))
	}
	if len(c.ResearchLog) >= ResearchLogReadLimit {
		logLines = append(logLines, "", fmt.Sprintf("_Older entries within the %d-day window are omitted._", ResearchLogRetentionDays))
	}
	pushSection(&lines, logHeading, logLines)

	templateLines := make([]string, 0, len(c.ReportTemplates))
	for _, tmpl := range c.ReportTemplates {
		templateLines = append(templateLines, fmt.Sprintf("- %s: %s [id: %s]", tmpl.Name, tmpl.Description, tmpl.ID.String()))
	}
	pushSection(&lines, "Report templates", templateLines)

	if len(c.MissingSections) > 0 {
		lines = append(lines, "Missing sections: "+strings.Join(c.MissingSections, ", "))
	} else {
		lines = append(lines, "Missing sections: none")
	}

	return strings.Join(lines, "\n")
}
