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

// CanonicalSkillSlugs is the locked set of 11 skill folder slugs that the
// plugin may ship across all release stages. Closed Loop 1 ships a subset.
var CanonicalSkillSlugs = []string{"ai-prompt-research", "ai-visibility-audit", "competitive-landscape", "competitor-analysis",
	"keyword-clustering", "keyword-research", "link-prospecting", "seo-audit", "seo-coach", "seo-project-setup", "seo-report"}

// loop1RequiredSkills must be present from Closed Loop 1 onward.
var loop1RequiredSkills = []string{"seo-audit", "seo-project-setup", "seo-coach"}

// loop2RequiredSkills is the exact closed set of 10 skills shipped in Closed Loop 2 (v0.2).
var loop2RequiredSkills = []string{
	"ai-prompt-research",
	"ai-visibility-audit",
	"competitive-landscape",
	"competitor-analysis",
	"keyword-clustering",
	"keyword-research",
	"link-prospecting",
	"seo-audit",
	"seo-coach",
	"seo-project-setup",
}

// loop3BannedToolIdentifiers must not appear anywhere in Loop 2 SKILL.md files.
var loop3BannedToolIdentifiers = []string{
	"save_report",
	"get_search_console_performance",
	"get_ranked_keywords",
}

// geoSkillAllowedTools locks the exact Spec §5.2 tool sets for the two Loop 2 GEO skills.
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
	},
}

const (
	pluginVersion  = "0.1.1"
	pluginName     = "quasarank"
	httpMCPURL     = "http://127.0.0.1:7810/mcp"
	pngSignature   = "\x89PNG\r\n\x1a\n"
	iconSidePixels = 512
)

// hostedDomains are upstream hosted endpoints that must never ship in plugins/.
var hostedDomains = []string{"open" + "seo.so", "every.app"}

// bannedB2CPhrases are lower-cased e-commerce and B2C Local SEO claims that
// must never ship in plugins/ (B2B SaaS SEO and GEO scope only).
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
		ComposerIcon string `json:"composerIcon"`
		Logo         string `json:"logo"`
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
		for _, slug := range slugs {
			if !slices.Contains(CanonicalSkillSlugs, slug) {
				t.Errorf("skills/%s is not a canonical skill slug", slug)
			}
		}
		for _, slug := range loop1RequiredSkills {
			if !slices.Contains(slugs, slug) {
				t.Errorf("required Loop 1 skill skills/%s is missing", slug)
			}
		}
		if len(slugs) != len(loop2RequiredSkills) {
			t.Errorf("Loop 2 skills/ has %d skills (%v), want exact %d (%v)", len(slugs), slugs, len(loop2RequiredSkills), loop2RequiredSkills)
		}
		for _, slug := range loop2RequiredSkills {
			if !slices.Contains(slugs, slug) {
				t.Errorf("required Loop 2 skill skills/%s is missing", slug)
			}
		}

		forbiddenRoot := "/opt/" + "01-prod/"
		forbiddenBrandDomain := "quasarank" + ".com"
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
			if strings.Contains(lowerText, forbiddenBrandDomain) || externalURLPattern.MatchString(text) {
				t.Errorf("skills/%s/SKILL.md contains a forbidden external URL or hosted domain", slug)
			}
			if bannedWhoamiRe.MatchString(text) {
				t.Errorf("skills/%s/SKILL.md references retired tool whoami", slug)
			}
			for _, bannedTool := range loop3BannedToolIdentifiers {
				if strings.Contains(lowerText, strings.ToLower(bannedTool)) {
					t.Errorf("skills/%s/SKILL.md references Loop 3 tool identifier %q", slug, bannedTool)
				}
			}
			extracted := extractToolIdentifiers(text)
			for _, name := range extracted {
				if !registered[name] {
					t.Errorf("skills/%s/SKILL.md references unregistered tool `%s`", slug, name)
				}
			}
			if allowed, isGEOSkill := geoSkillAllowedTools[slug]; isGEOSkill {
				if strings.Contains(lowerText, "seo-report") {
					t.Errorf("skills/%s/SKILL.md must not reference seo-report in Loop 2", slug)
				}
				seen := make(map[string]bool, len(extracted))
				for _, name := range extracted {
					seen[name] = true
					if !slices.Contains(allowed, name) {
						t.Errorf("skills/%s/SKILL.md references tool `%s` outside its Spec 5.2 allowlist", slug, name)
					}
				}
				for _, wantTool := range allowed {
					if !seen[wantTool] {
						t.Errorf("skills/%s/SKILL.md does not reference required Spec 5.2 tool `%s`", slug, wantTool)
					}
				}
			}
			if slug == "seo-coach" {
				for _, skillSlug := range loop2RequiredSkills {
					if !strings.Contains(text, skillSlug) {
						t.Errorf("skills/seo-coach/SKILL.md does not route to Loop 2 skill %q", skillSlug)
					}
				}
			}
		}
	})

	t.Run("extractor_flags_dead_tools", func(t *testing.T) {
		sample := "Call `whoami` first.\n\n```text\nthen save_report(keyword)\n```\nKeep `run_site_audit` and `{ appendResearchLog: { summary } }`.\n"
		got := extractToolIdentifiers(sample)
		want := []string{"save_report", "whoami", "run_site_audit"}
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
		for _, dead := range []string{"whoami", "save_report"} {
			if registered[dead] {
				t.Errorf("%s must not be registered in Closed Loop 2", dead)
			}
		}
		if !registered["run_site_audit"] {
			t.Error("run_site_audit must be registered")
		}
	})
}

// TestPluginManifests_UseB2BSaaSPositioning locks the B2B SaaS positioning
// copy in all three client manifests.
func TestPluginManifests_UseB2BSaaSPositioning(t *testing.T) {
	const (
		wantDescription      = "SEO & GEO for B2B SaaS: keyword research, competitor analysis, technical site audits, rank tracking, AI visibility, GSC/GA4, and sandboxed HTML reports."
		wantShortDescription = "SEO & GEO research tools for B2B SaaS."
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
