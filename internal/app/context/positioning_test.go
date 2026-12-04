package projctx_test

import (
	"strings"
	"testing"

	projctx "github.com/quasarank/quasarank/internal/app/context"
)

func TestWebsiteResearchSystemPrompt_IsIndustryNeutral(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		banned []string
		keeps  []string
	}{
		{
			name:   "full_plan",
			prompt: projctx.WebsiteResearchSystemPrompt(true, true, true, true, true, nil),
			banned: []string{"b2b", "saas", "enterprise software"},
			keeps: []string{
				"You are an SEO and GEO research analyst preparing structured project context.",
				"SECURITY RULE:",
				"SCOPE RULE: Describe the target business in its own industry and market and never assume a vertical. Focus on its products or services, target buyers, direct competitors, topics, and keywords.",
				"Call search_competitors once",
				"to verify real direct competitors.",
				"neutral buyer evaluation prompts",
				"short SEO head-term keywords",
			},
		},
		{
			name:   "saved_topics",
			prompt: projctx.WebsiteResearchSystemPrompt(false, false, false, true, false, []string{"Pump Sizing", "OEM Pumps"}),
			banned: []string{"b2b", "saas"},
			keeps: []string{
				"using these exact topic names in order: Pump Sizing, OEM Pumps. Each topic must include 5 distinct, neutral buyer evaluation prompts",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lower := strings.ToLower(tc.prompt)
			for _, term := range tc.banned {
				if strings.Contains(lower, term) {
					t.Errorf("prompt contains industry lock %q:\n%s", term, tc.prompt)
				}
			}
			for _, want := range tc.keeps {
				if !strings.Contains(tc.prompt, want) {
					t.Errorf("prompt lost required substring %q:\n%s", want, tc.prompt)
				}
			}
		})
	}
}
