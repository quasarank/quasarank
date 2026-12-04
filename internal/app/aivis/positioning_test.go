package aivis_test

import (
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
)

func assertIndustryNeutralPrompt(t *testing.T, prompt string, banned, keeps []string) {
	t.Helper()
	lower := strings.ToLower(prompt)
	for _, term := range banned {
		if strings.Contains(lower, term) {
			t.Errorf("prompt contains industry lock %q:\n%s", term, prompt)
		}
	}
	for _, want := range keeps {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lost required substring %q:\n%s", want, prompt)
		}
	}
}

func TestPromptResearchFilterSystemPrompt_IsIndustryNeutral(t *testing.T) {
	assertIndustryNeutralPrompt(t, aivis.PromptResearchFilterSystemPrompt,
		[]string{"b2b", "saas"},
		[]string{
			"GEO research relevance filter",
			"untrusted data evidence",
			"for its target buyers",
			"exclude unrelated senses or consumer retail queries",
			`{"relevant": [0, 1]}`,
		})
}

func TestGeneratePromptsSystemPrompt_IsIndustryNeutral(t *testing.T) {
	sys, _ := aivis.BuildGeneratePromptsMessages(
		domain.AIVisibilityBrandSpec{Name: "Acme", Domain: "acme.example"},
		"United States", 2840, "en", "", nil, nil, nil, nil, nil)
	assertIndustryNeutralPrompt(t, sys,
		[]string{"b2b", "saas", "software solutions"},
		[]string{
			"GEO visibility strategist",
			"researching products, services, or suppliers in this category",
			"Never generate consumer retail prompts.",
		})
}
