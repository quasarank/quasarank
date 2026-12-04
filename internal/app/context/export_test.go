package projctx

// WebsiteResearchSystemPrompt exposes buildWebsiteResearchSystemPrompt to projctx_test
// with only the plan fields that shape the system prompt set.
func WebsiteResearchSystemPrompt(needsName, missingOverview, missingCompetitors, needsTopics, needsKeywords bool, savedTopics []string) string {
	return buildWebsiteResearchSystemPrompt(researchPlan{
		needsName:          needsName,
		missingOverview:    missingOverview,
		missingCompetitors: missingCompetitors,
		needsTopics:        needsTopics,
		needsKeywords:      needsKeywords,
		savedTopics:        savedTopics,
	})
}
