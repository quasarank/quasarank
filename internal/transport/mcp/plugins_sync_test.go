package mcptransport

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// CanonicalSkillSlugs is the exact, sorted set of 11 skill folder slugs that
// the v1.0.0 plugin ships under plugins/skills/.
var CanonicalSkillSlugs = []string{"ai-prompt-research", "ai-visibility-audit", "competitive-landscape", "competitor-analysis",
	"keyword-clustering", "keyword-research", "link-prospecting", "seo-audit", "seo-coach", "seo-project-setup", "seo-report"}

// skillPrimaryTools locks the final v1.0.0 primary tool set each skill must
// cite (spec 50 section 5.4 B, rows 1-11). Skills other than the two GEO
// skills may cite further registered tools.
var skillPrimaryTools = map[string][]string{
	"seo-project-setup": {"list_projects", "create_project", "research_project_website", "save_project_website_setup",
		"get_project_context", "update_project_context", "list_search_console_sites", "set_search_console_site",
		"list_google_analytics_properties", "set_google_analytics_property", "get_search_console_performance", "find_serp_competitors"},
	"seo-coach": {"list_projects", "get_project_context", "update_project_context", "get_search_console_performance", "list_reports"},
	"keyword-research": {"list_projects", "get_project_context", "update_project_context", "list_saved_keywords",
		"get_suggested_keywords", "research_keywords", "get_keyword_metrics", "get_serp_results", "search_serp_locations",
		"get_ranked_keywords", "get_search_console_performance", "save_keywords"},
	"keyword-clustering": {"get_project_context", "update_project_context", "list_saved_keywords", "research_keywords",
		"get_serp_results", "get_ranked_keywords", "get_search_console_performance", "save_keywords"},
	"competitive-landscape": {"get_project_context", "update_project_context", "find_serp_competitors", "get_domain_overview",
		"get_ranked_keywords", "get_backlinks_overview", "get_serp_results", "get_keyword_metrics", "research_keywords",
		"get_search_console_performance"},
	"competitor-analysis": {"get_project_context", "update_project_context", "get_domain_overview",
		"get_domain_keyword_suggestions", "get_ranked_keywords", "get_backlinks_overview", "get_backlinks_profile",
		"find_serp_competitors", "get_serp_results", "research_keywords", "get_search_console_performance"},
	"link-prospecting": {"get_project_context", "update_project_context", "get_domain_overview", "get_backlinks_overview",
		"get_backlinks_profile", "find_serp_competitors", "get_ranked_keywords", "get_serp_results", "research_keywords"},
	"seo-audit": {"list_projects", "create_project", "get_project_context", "update_project_context", "run_site_audit",
		"get_audit_status", "get_audit_issues", "get_audit_pages", "get_audit_lighthouse", "get_search_console_performance",
		"get_search_opportunities", "get_domain_overview", "get_backlinks_overview", "get_ranked_keywords",
		"get_keyword_metrics", "get_serp_results", "research_keywords"},
	"ai-prompt-research":  geoSkillAllowedTools["ai-prompt-research"],
	"ai-visibility-audit": geoSkillAllowedTools["ai-visibility-audit"],
	"seo-report":          {"list_reports", "get_report", "save_report", "set_report_sharing", "list_report_templates"},
}

// reportDeliverySkills are the analysis skills whose spec 50 section 5.4 B
// row says they deliver via seo-report (rows 3-8 and 10).
var reportDeliverySkills = []string{
	"keyword-research",
	"keyword-clustering",
	"competitive-landscape",
	"competitor-analysis",
	"link-prospecting",
	"seo-audit",
	"ai-visibility-audit",
}

// reportShapeSkills must carry the canonical in-chat report labels and the
// `pick` row convention in their supporting data tables.
var reportShapeSkills = []string{
	"keyword-research",
	"keyword-clustering",
	"competitive-landscape",
	"competitor-analysis",
	"link-prospecting",
}

// canonicalReportLabels are the in-chat report labels reportShapeSkills share.
var canonicalReportLabels = []string{
	"**Verdict**",
	"**The moves**",
	"**Facts**",
	"**Do this**",
	"**Why**",
	"**How this report was made**",
}

// seoReportRequiredMentions are the tools and delivery rules seo-report must state.
var seoReportRequiredMentions = []string{
	"list_reports",
	"get_report",
	"save_report",
	"set_report_sharing",
	"list_report_templates",
	"local loopback revocable link",
	"quasarank report export-html <report-id> --project <project-id>",
	"</html>",
	"512,000",
}

// codexDefaultPrompts are the 5 full-suite Codex starter prompts (D30).
var codexDefaultPrompts = []string{
	"Set up my project in Quasarank and connect Search Console and GA4.",
	"Run a site audit and give me the 1-3 fixes that matter most.",
	"Find striking-distance keywords in Search Console and plan content for them.",
	"Check our AI search visibility and recommend GEO improvements.",
	"Summarize this month's SEO and GEO results as a saved Quasarank report.",
}

// geoSkillAllowedTools locks the exact tool sets of the two GEO skills (spec 50 section 5.4 B, rows 9-10).
var geoSkillAllowedTools = map[string][]string{
	"ai-prompt-research": {
		"list_projects",
		"get_project_context",
		"update_project_context",
		"get_ai_visibility_tracker",
		"complete_ai_research_setup",
		"update_ai_research_keywords",
		"research_ai_visibility_prompts",
		"generate_ai_visibility_prompts",
		"explore_prompt",
		"list_saved_keywords",
		"get_search_console_performance",
	},
	"ai-visibility-audit": {
		"list_projects",
		"get_project_context",
		"update_project_context",
		"get_ai_visibility_tracker",
		"get_ai_visibility_run",
		"get_ai_visibility_results",
		"get_ai_visibility_sources",
		"get_ai_visibility_answer",
		"get_ai_visibility_trend",
		"estimate_ai_visibility_cost",
		"save_ai_visibility_tracker",
		"set_ai_visibility_schedule",
		"run_ai_visibility_check",
		"research_ai_visibility_prompts",
		"explore_prompt",
		"get_serp_results",
		"get_backlinks_overview",
		"get_ranked_keywords",
	},
}

// firstPartySkillTools are the Search Console, GA4 and IndexNow tools each
// listed skill must cite (spec 50 section 5.4 B, final v1.0.0 tool column).
var firstPartySkillTools = map[string][]string{
	"seo-project-setup": {"list_search_console_sites", "set_search_console_site", "get_search_console_performance",
		"list_google_analytics_properties", "set_google_analytics_property"},
	"seo-audit":             {"get_search_console_performance", "inspect_urls", "submit_indexnow_urls", "get_search_opportunities"},
	"seo-coach":             {"get_search_console_performance"},
	"keyword-research":      {"get_search_console_performance"},
	"keyword-clustering":    {"get_search_console_performance"},
	"competitive-landscape": {"get_search_console_performance"},
	"competitor-analysis":   {"get_search_console_performance"},
	"ai-prompt-research":    {"get_search_console_performance"},
}

const (
	pluginVersion  = "1.0.0"
	pluginName     = "quasarank"
	httpMCPURL     = "http://127.0.0.1:7810/mcp"
	pngSignature   = "\x89PNG\r\n\x1a\n"
	iconSidePixels = 512
)

// hostedDomains are upstream hosted endpoints that must never ship in plugins/.
var hostedDomains = []string{"open" + "seo.so", "every.app"}

// bannedB2CPhrases are lower-cased e-commerce and B2C Local SEO claims that
// must never ship in plugins/ (SEO and GEO workbench scope only).
var bannedB2CPhrases = []string{"local seo", "local-seo", "google maps", "shopify", "storefront", "e-commerce", "ecommerce"}

// toolIdentifierPattern matches MCP tool-shaped identifiers inside code spans.
var toolIdentifierPattern = regexp.MustCompile(
	`\b(?:(?:list|create|get|set|save|update|delete|remove|add|pin|run|research|explore|generate|complete|estimate|find|search|inspect|submit|show|export)_[a-z0-9_]+|whoami)\b`)

var (
	fencedBlockPattern = regexp.MustCompile("(?s)```[^\n]*\n(.*?)```")
	codeSpanPattern    = regexp.MustCompile("`([^`\n]+)`")
	bannedAEOPattern   = regexp.MustCompile(`(?i)\baeo\b`)
	bannedWhoamiRe     = regexp.MustCompile(`(?i)\bwhoami\b`)
	externalURLPattern = regexp.MustCompile(`(?i)https?://`)
)

// pluginManifest holds the path-bearing fields of the three client manifests.
type pluginManifest struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Icon       string `json:"icon"`
	Logo       string `json:"logo"`
	Skills     string `json:"skills"`
	MCPServers string `json:"mcpServers"`
	Interface  *struct {
		ComposerIcon  string   `json:"composerIcon"`
		Logo          string   `json:"logo"`
		DefaultPrompt []string `json:"defaultPrompt"`
	} `json:"interface"`
}

type mcpTemplate struct {
	MCPServers map[string]struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Type    string   `json:"type"`
		URL     string   `json:"url"`
	} `json:"mcpServers"`
}

type skillFrontmatter struct {
	Name        string
	Description string
}

// pluginsRoot resolves quasarank/plugins from this test file's location.
func pluginsRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed to resolve the test file path")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..", "plugins")
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		t.Fatalf("plugins directory %q is missing: %v", root, err)
	}
	return root
}

// extractToolIdentifiers returns every tool-shaped identifier inside inline
// code spans and fenced code blocks of a Markdown document, in order.
func extractToolIdentifiers(markdown string) []string {
	var spans []string
	for _, m := range fencedBlockPattern.FindAllStringSubmatch(markdown, -1) {
		spans = append(spans, m[1])
	}
	rest := fencedBlockPattern.ReplaceAllString(markdown, "\n")
	for _, m := range codeSpanPattern.FindAllStringSubmatch(rest, -1) {
		spans = append(spans, m[1])
	}
	var out []string
	for _, span := range spans {
		out = append(out, toolIdentifierPattern.FindAllString(span, -1)...)
	}
	return out
}

// parseSkillFrontmatter parses flat key: value frontmatter between leading "---" lines.
func parseSkillFrontmatter(text string) (skillFrontmatter, error) {
	var fm skillFrontmatter
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return fm, errors.New("SKILL.md must start with a --- frontmatter line")
	}
	body, _, found := strings.Cut(text[len("---\n"):], "\n---\n")
	if !found {
		return fm, errors.New("SKILL.md frontmatter has no closing --- line")
	}
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, rawVal, ok := strings.Cut(trimmed, ":")
		if !ok {
			return fm, errors.New("invalid frontmatter line: missing ':'")
		}
		val := strings.TrimSpace(rawVal)
		switch {
		case len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"':
			unquoted, err := strconv.Unquote(val)
			if err != nil {
				return fm, err
			}
			val = unquoted
		case len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'':
			val = strings.ReplaceAll(val[1:len(val)-1], "''", "'")
		}
		switch strings.TrimSpace(k) {
		case "name":
			fm.Name = val
		case "description":
			fm.Description = val
		}
	}
	return fm, nil
}

func isEmojiRune(r rune) bool {
	return (r >= 0x2600 && r <= 0x27BF) || (r >= 0x1F300 && r <= 0x1FAFF)
}

func decodeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

// requirePluginPath asserts a manifest-referenced relative path exists inside plugins/.
func requirePluginPath(t *testing.T, root, manifest, field, ref string, wantDir bool) {
	t.Helper()
	if ref == "" {
		t.Errorf("%s: %s is empty", manifest, field)
		return
	}
	if filepath.IsAbs(ref) {
		t.Errorf("%s: %s %q must be relative", manifest, field, ref)
		return
	}
	full := filepath.Join(root, filepath.FromSlash(ref))
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Errorf("%s: %s %q escapes plugins/", manifest, field, ref)
		return
	}
	info, err := os.Stat(full)
	if err != nil {
		t.Errorf("%s: %s %q does not exist: %v", manifest, field, ref, err)
		return
	}
	if info.IsDir() != wantDir {
		t.Errorf("%s: %s %q has IsDir=%v, want %v", manifest, field, ref, info.IsDir(), wantDir)
	}
}

func TestPluginsAndSkillsSyncIntegrity(t *testing.T) {
	root := pluginsRoot(t)

	t.Run("manifests", func(t *testing.T) {
		for _, rel := range []string{".claude-plugin/plugin.json", ".cursor-plugin/plugin.json", ".codex-plugin/plugin.json"} {
			var m pluginManifest
			decodeJSONFile(t, filepath.Join(root, rel), &m)
			if m.Name != pluginName {
				t.Errorf("%s: name = %q, want %q", rel, m.Name, pluginName)
			}
			if m.Version != pluginVersion {
				t.Errorf("%s: version = %q, want %q", rel, m.Version, pluginVersion)
			}
			requirePluginPath(t, root, rel, "skills", m.Skills, true)
			requirePluginPath(t, root, rel, "mcpServers", m.MCPServers, false)
			icons := 0
			for field, ref := range map[string]string{"icon": m.Icon, "logo": m.Logo} {
				if ref != "" {
					icons++
					requirePluginPath(t, root, rel, field, ref, false)
				}
			}
			if m.Interface != nil {
				icons++
				requirePluginPath(t, root, rel, "interface.composerIcon", m.Interface.ComposerIcon, false)
				requirePluginPath(t, root, rel, "interface.logo", m.Interface.Logo, false)
			}
			if rel == ".codex-plugin/plugin.json" {
				if m.Interface == nil || !slices.Equal(m.Interface.DefaultPrompt, codexDefaultPrompts) {
					var got []string
					if m.Interface != nil {
						got = m.Interface.DefaultPrompt
					}
					t.Errorf("%s: interface.defaultPrompt = %q, want the %d full-suite prompts %q", rel, got, len(codexDefaultPrompts), codexDefaultPrompts)
				}
			}
			if icons == 0 {
				t.Errorf("%s: references no icon, logo, or interface icons", rel)
			}
		}
	})

	t.Run("mcp_templates", func(t *testing.T) {
		var stdio mcpTemplate
		decodeJSONFile(t, filepath.Join(root, ".mcp.json"), &stdio)
		s, ok := stdio.MCPServers[pluginName]
		if !ok {
			t.Fatalf(".mcp.json: mcpServers.%s is missing", pluginName)
		}
		if s.Command != "quasarank" || !slices.Equal(s.Args, []string{"mcp", "--stdio"}) {
			t.Errorf(".mcp.json: command=%q args=%q, want quasarank [mcp --stdio]", s.Command, s.Args)
		}
		var httpT mcpTemplate
		decodeJSONFile(t, filepath.Join(root, ".mcp.http.json"), &httpT)
		h, ok := httpT.MCPServers[pluginName]
		if !ok {
			t.Fatalf(".mcp.http.json: mcpServers.%s is missing", pluginName)
		}
		if h.Type != "http" || h.URL != httpMCPURL {
			t.Errorf(".mcp.http.json: type=%q url=%q, want http %s", h.Type, h.URL, httpMCPURL)
		}
	})

	t.Run("tree_hygiene", func(t *testing.T) {
		forbiddenRoot := "/opt/" + "01-prod/"
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if strings.EqualFold(d.Name(), "README.md") {
				t.Errorf("forbidden README.md at plugins/%s", filepath.ToSlash(rel))
			}
			if d.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, host := range hostedDomains {
				if bytes.Contains(data, []byte(host)) {
					t.Errorf("plugins/%s references hosted domain %q", filepath.ToSlash(rel), host)
				}
			}
			if bytes.Contains(data, []byte(forbiddenRoot)) {
				t.Errorf("plugins/%s contains an internal host path", filepath.ToSlash(rel))
			}
			if !bytes.HasPrefix(data, []byte(pngSignature)) {
				lower := bytes.ToLower(data)
				for _, phrase := range bannedB2CPhrases {
					if bytes.Contains(lower, []byte(phrase)) {
						t.Errorf("plugins/%s contains banned e-commerce or B2C phrase %q", filepath.ToSlash(rel), phrase)
					}
				}
				for i, r := range string(data) {
					if isEmojiRune(r) {
						t.Errorf("plugins/%s contains emoji U+%04X at byte %d", filepath.ToSlash(rel), r, i)
						break
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk plugins/: %v", err)
		}
	})

	t.Run("icon_png", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(root, "assets", "icon.png"))
		if err != nil {
			t.Fatalf("read assets/icon.png: %v", err)
		}
		if len(data) < 33 || string(data[:8]) != pngSignature {
			t.Fatal("assets/icon.png does not start with the PNG signature")
		}
		if string(data[12:16]) != "IHDR" {
			t.Fatalf("assets/icon.png first chunk = %q, want IHDR", data[12:16])
		}
		w, h := binary.BigEndian.Uint32(data[16:20]), binary.BigEndian.Uint32(data[20:24])
		if w != iconSidePixels || h != iconSidePixels {
			t.Errorf("assets/icon.png is %dx%d, want %dx%d", w, h, iconSidePixels, iconSidePixels)
		}
		if bitDepth, colorType := data[24], data[25]; bitDepth != 8 || colorType != 6 {
			t.Errorf("assets/icon.png bit depth %d color type %d, want 8-bit RGBA (8, 6)", bitDepth, colorType)
		}
	})

	t.Run("skills", func(t *testing.T) {
		reg, err := NewDefaultRegistry(ToolDeps{})
		if err != nil {
			t.Fatalf("NewDefaultRegistry: %v", err)
		}
		registered := map[string]bool{}
		for _, def := range reg.List(ListOptions{IncludeWidgets: true}) {
			registered[def.Name] = true
		}

		entries, err := os.ReadDir(filepath.Join(root, "skills"))
		if err != nil {
			t.Fatalf("read skills/: %v", err)
		}
		var slugs []string
		for _, e := range entries {
			if e.IsDir() {
				slugs = append(slugs, e.Name())
			}
		}
		for _, slug := range CanonicalSkillSlugs {
			for _, phrase := range bannedB2CPhrases {
				if strings.Contains(slug, phrase) {
					t.Errorf("canonical skill slug %q carries banned e-commerce or B2C phrase %q", slug, phrase)
				}
			}
		}
		if len(CanonicalSkillSlugs) != 11 || !slices.IsSorted(CanonicalSkillSlugs) {
			t.Fatalf("CanonicalSkillSlugs must be the sorted 11-skill v1.0.0 set, got %d: %v", len(CanonicalSkillSlugs), CanonicalSkillSlugs)
		}
		if !slices.Equal(slugs, CanonicalSkillSlugs) {
			t.Errorf("skills/ = %v, want exactly the 11 canonical skills %v", slugs, CanonicalSkillSlugs)
		}
		if len(skillPrimaryTools) != len(CanonicalSkillSlugs) {
			t.Errorf("skillPrimaryTools covers %d skills, want %d", len(skillPrimaryTools), len(CanonicalSkillSlugs))
		}

		forbiddenRoot := "/opt/" + "01-prod/"
		forbiddenBrandDomains := []string{"quasarank" + ".com", "quasarank" + ".cn"}
		for _, slug := range slugs {
			path := filepath.Join(root, "skills", slug, "SKILL.md")
			info, err := os.Lstat(path)
			if err != nil {
				t.Errorf("skills/%s/SKILL.md: %v", slug, err)
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				t.Errorf("skills/%s/SKILL.md must be a regular file, mode %v", slug, info.Mode())
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Errorf("read skills/%s/SKILL.md: %v", slug, err)
				continue
			}
			text := string(data)
			lowerText := strings.ToLower(text)
			fm, err := parseSkillFrontmatter(text)
			if err != nil {
				t.Errorf("skills/%s/SKILL.md frontmatter: %v", slug, err)
			} else {
				if fm.Name != slug {
					t.Errorf("skills/%s/SKILL.md: name = %q, want %q", slug, fm.Name, slug)
				}
				if strings.TrimSpace(fm.Description) == "" {
					t.Errorf("skills/%s/SKILL.md: description is empty", slug)
				}
			}
			if strings.ContainsFunc(text, isEmojiRune) {
				t.Errorf("skills/%s/SKILL.md contains an emoji code point", slug)
			}
			if strings.Contains(text, forbiddenRoot) {
				t.Errorf("skills/%s/SKILL.md contains an internal host path", slug)
			}
			if bannedAEOPattern.MatchString(text) {
				t.Errorf("skills/%s/SKILL.md uses forbidden AEO terminology; use GEO exclusively", slug)
			}
			if externalURLPattern.MatchString(text) {
				t.Errorf("skills/%s/SKILL.md contains a forbidden external URL", slug)
			}
			for _, domain := range forbiddenBrandDomains {
				if strings.Contains(lowerText, domain) {
					t.Errorf("skills/%s/SKILL.md references hosted domain %q", slug, domain)
				}
			}
			if bannedWhoamiRe.MatchString(text) {
				t.Errorf("skills/%s/SKILL.md references retired tool whoami", slug)
			}
			extracted := extractToolIdentifiers(text)
			for _, name := range extracted {
				if !registered[name] {
					t.Errorf("skills/%s/SKILL.md references unregistered tool `%s`", slug, name)
				}
			}
			for _, wantTool := range skillPrimaryTools[slug] {
				if !slices.Contains(extracted, wantTool) {
					t.Errorf("skills/%s/SKILL.md does not cite spec 5.4 B primary tool `%s`", slug, wantTool)
				}
			}
			for _, wantTool := range firstPartySkillTools[slug] {
				if !slices.Contains(extracted, wantTool) {
					t.Errorf("skills/%s/SKILL.md does not cite first-party tool `%s`", slug, wantTool)
				}
			}
			if slices.Contains(reportDeliverySkills, slug) && !strings.Contains(text, "`seo-report`") {
				t.Errorf("skills/%s/SKILL.md does not deliver via `seo-report`", slug)
			}
			if slices.Contains(reportShapeSkills, slug) {
				for _, label := range canonicalReportLabels {
					if !strings.Contains(text, label) {
						t.Errorf("skills/%s/SKILL.md missing canonical report label %q", slug, label)
					}
				}
				if !strings.Contains(text, "`pick`") {
					t.Errorf("skills/%s/SKILL.md must document marking `pick` rows first in supporting data tables", slug)
				}
			}
			if slug == "seo-report" {
				for _, mention := range seoReportRequiredMentions {
					if !strings.Contains(text, mention) {
						t.Errorf("skills/seo-report/SKILL.md does not mention %q", mention)
					}
				}
			}
			if allowed, isGEOSkill := geoSkillAllowedTools[slug]; isGEOSkill {
				seen := make(map[string]bool, len(extracted))
				for _, name := range extracted {
					seen[name] = true
					if !slices.Contains(allowed, name) {
						t.Errorf("skills/%s/SKILL.md references tool `%s` outside its spec 50 section 5.4 B allowlist", slug, name)
					}
				}
				for _, wantTool := range allowed {
					if !seen[wantTool] {
						t.Errorf("skills/%s/SKILL.md does not reference required spec 50 section 5.4 B tool `%s`", slug, wantTool)
					}
				}
			}
			if slug == "seo-coach" {
				if !strings.Contains(text, "GSC and IndexNow are available") {
					t.Error("skills/seo-coach/SKILL.md lacks the first-party guardrail: GSC and IndexNow are available")
				}
				// A20-9: GA4 ships with the ga4 group, so the coach no longer withholds it.
				if strings.Contains(text, "promise GA4") {
					t.Error("skills/seo-coach/SKILL.md still tells agents not to promise GA4")
				}
				// A30-7: rank tracking ships with the rank_tracking group.
				if strings.Contains(lowerText, "daily rank tracking") {
					t.Error("skills/seo-coach/SKILL.md still withholds rank tracking")
				}
				if strings.Contains(text, "reports yet") || strings.Contains(text, "v0.2") {
					t.Error("skills/seo-coach/SKILL.md still describes the pre-1.0.0 skill set or withholds seo-report")
				}
				for _, skillSlug := range CanonicalSkillSlugs {
					if !strings.Contains(text, "`"+skillSlug+"`") {
						t.Errorf("skills/seo-coach/SKILL.md does not route to skill `%s`", skillSlug)
					}
				}
			}
		}
	})

	t.Run("extractor_flags_dead_tools", func(t *testing.T) {
		sample := "Call `whoami` first.\n\n```text\nthen get_unregistered_tool(keyword)\n```\nKeep `run_site_audit` and `{ appendResearchLog: { summary } }`.\n"
		got := extractToolIdentifiers(sample)
		want := []string{"get_unregistered_tool", "whoami", "run_site_audit"}
		if !slices.Equal(got, want) {
			t.Fatalf("extractToolIdentifiers = %q, want %q", got, want)
		}
		reg, err := NewDefaultRegistry(ToolDeps{})
		if err != nil {
			t.Fatalf("NewDefaultRegistry: %v", err)
		}
		registered := map[string]bool{}
		for _, def := range reg.List(ListOptions{IncludeWidgets: true}) {
			registered[def.Name] = true
		}
		for _, dead := range []string{"whoami", "get_unregistered_tool"} {
			if registered[dead] {
				t.Errorf("%s must not be registered", dead)
			}
		}
		if !registered["save_report"] {
			t.Error("save_report must be registered by the reports group")
		}
		if !registered["run_site_audit"] {
			t.Error("run_site_audit must be registered")
		}
	})
}

// TestPluginManifests_UseWorkbenchPositioning locks the open-source workbench
// positioning copy in all three client manifests.
func TestPluginManifests_UseWorkbenchPositioning(t *testing.T) {
	const (
		wantDescription      = "Open-source SEO & GEO workbench: technical site audits, keyword research, competitor analysis, rank tracking, AI visibility, GSC/GA4, and sandboxed HTML reports."
		wantShortDescription = "Open-source SEO & GEO audit and research tools."
	)
	root := pluginsRoot(t)
	for _, client := range []string{".claude-plugin", ".cursor-plugin", ".codex-plugin"} {
		t.Run(client, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, client, "plugin.json"))
			if err != nil {
				t.Fatalf("read %s/plugin.json: %v", client, err)
			}
			var manifest struct {
				Description string `json:"description"`
				Interface   *struct {
					ShortDescription string `json:"shortDescription"`
				} `json:"interface"`
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				t.Fatalf("decode %s/plugin.json: %v", client, err)
			}
			if manifest.Description != wantDescription {
				t.Errorf("%s description = %q, want %q", client, manifest.Description, wantDescription)
			}
			if client != ".codex-plugin" {
				return
			}
			if manifest.Interface == nil {
				t.Fatalf("%s interface block is missing", client)
			}
			if manifest.Interface.ShortDescription != wantShortDescription {
				t.Errorf("%s interface.shortDescription = %q, want %q", client, manifest.Interface.ShortDescription, wantShortDescription)
			}
		})
	}
}
