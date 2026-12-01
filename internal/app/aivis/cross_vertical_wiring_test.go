package aivis_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	projctx "github.com/quasarank/quasarank/internal/app/context"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

var _ keywords.TrackerTopicSource = (*aivis.ConfigService)(nil)

type stubWebsiteLLM struct {
	content string
}

func (s *stubWebsiteLLM) Complete(_ context.Context, _ external.LLMRequest) (external.LLMResponse, error) {
	return external.LLMResponse{
		Content: s.content,
		Model:   "openai/gpt-5.6-luna",
	}, nil
}

func TestCrossVerticalWiring_WebsiteSaveSeedsTrackerAndKeywordsMergesTopics(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Acme B2B SaaS",
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})

		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			DataForSEO: &fakeDataForSEOAIClient{configured: true},
			Schedules:  aivis.NewScheduleSyncerAdapterWithClock(h.jobsRepo, h.clock.Now),
			Jobs:       h.jobsEng,
			JobLookup:  h.jobsRepo,
			Now:        h.clock.Now,
		})

		seeder := aivis.NewWebsiteTrackingSeederAdapter(cfgSvc, nil)
		ws := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects:       h.projSvc,
			Store:          h.ctxStore,
			TrackingSeeder: seeder,
			Clock:          h.clock.Now,
		})

		// 1. Call ws.Save with 4 SuggestedTopics (5 prompts each, max allowed by WebsiteService.Save)
		//    and RunSeededTracking: false.
		fourTopics := []projctx.SuggestedTopicDraft{
			{
				Name: "B2B CRM",
				Prompts: []string{
					"What is the best B2B CRM for SaaS teams?",
					"Compare top enterprise CRM platforms for SaaS.",
					"Which B2B CRM integrates well with product analytics?",
					"Best CRM tools for mid-market B2B sales teams.",
					"How do B2B SaaS companies evaluate CRM software?",
				},
			},
			{
				Name: "Revenue Operations",
				Prompts: []string{
					"Best revenue operations platforms for B2B SaaS.",
					"How to automate B2B pipeline forecasting?",
					"Top RevOps tools for scaling SaaS organizations.",
					"Which revenue intelligence platform fits growth-stage SaaS?",
					"Compare B2B revenue operations software suites.",
				},
			},
			{
				Name: "Enterprise Sales Pipeline Software",
				Prompts: []string{
					"Best enterprise sales pipeline tools for SaaS.",
					"How do B2B teams track multi-threaded enterprise deals?",
					"Top deal management software for complex SaaS sales.",
					"Compare enterprise pipeline analytics platforms.",
					"Which sales workflow tools support SOC 2 compliance?",
				},
			},
			{
				Name: "Excluded Fourth Topic",
				Prompts: []string{
					"Fourth topic prompt 1 for B2B SaaS.",
					"Fourth topic prompt 2 for B2B SaaS.",
					"Fourth topic prompt 3 for B2B SaaS.",
					"Fourth topic prompt 4 for B2B SaaS.",
					"Fourth topic prompt 5 for B2B SaaS.",
				},
			},
		}

		saveRes, err := ws.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "Acme",
			Domain:    "acme-saas.example.com",
			Overview:  "Acme provides B2B SaaS CRM and revenue operations software for enterprise teams.",
			Competitors: []projctx.VerifiedCompetitorDraft{
				{Name: "RivalCRM", Domain: "rival-crm.example.com", Notes: "Direct B2B CRM competitor"},
			},
			SuggestedTopics: fourTopics,
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{
			RunSeededTracking: false,
		})
		if err != nil {
			t.Fatalf("ws.Save first call: %v", err)
		}
		if !saveRes.SeededTracking {
			t.Fatal("expected SeededTracking == true on initial ws.Save")
		}

		state, err := cfgSvc.GetTracker(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GetTracker after save: %v", err)
		}
		if !state.Configured || state.Tracker == nil {
			t.Fatal("expected configured tracker after ws.Save")
		}
		if !state.Tracker.Enabled {
			t.Fatal("expected seeded tracker Enabled == true")
		}
		if state.Tracker.ScheduleInterval != aivis.ScheduleIntervalWeekly {
			t.Fatalf("ScheduleInterval = %q, want %q", state.Tracker.ScheduleInterval, aivis.ScheduleIntervalWeekly)
		}
		if !slices.Equal(state.Tracker.ActiveEngines, []aivis.Engine{aivis.EngineChatGPT}) {
			t.Fatalf("ActiveEngines = %v, want [%s]", state.Tracker.ActiveEngines, aivis.EngineChatGPT)
		}
		if len(state.Topics) != 3 {
			t.Fatalf("seeded topics count = %d (%v), want exact 3", len(state.Topics), state.Topics)
		}
		if len(state.Prompts) == 0 || len(state.Prompts) > 15 {
			t.Fatalf("seeded prompts count = %d, want 1..15", len(state.Prompts))
		}
		if slices.Contains(state.Topics, "Excluded Fourth Topic") {
			t.Fatalf("fourth topic must not be seeded: %v", state.Topics)
		}

		runs, err := h.aivisRepo.ListRuns(ctx, proj.ID, 10)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		if len(runs) != 0 {
			t.Fatalf("expected 0 runs when RunSeededTracking == false, got %d", len(runs))
		}
		queuedJobs, _, err := h.jobsRepo.ListJobs(ctx, jobs.ListJobsFilter{ProjectID: &proj.ID})
		if err != nil {
			t.Fatalf("ListJobs: %v", err)
		}
		if len(queuedJobs) != 0 {
			t.Fatalf("expected 0 enqueued jobs when RunSeededTracking == false, got %d", len(queuedJobs))
		}

		// 2. Call ws.Save a second time on the same project with different topics:
		//    SeededTracking must be false and existing tracker/prompts untouched (ON CONFLICT DO NOTHING).
		secondRes, err := ws.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID: proj.ID,
			Name:      "Acme",
			Domain:    "acme-saas.example.com",
			Overview:  "Updated B2B SaaS overview.",
			SuggestedTopics: []projctx.SuggestedTopicDraft{
				{
					Name: "Replacement Topic",
					Prompts: []string{
						"Replacement B2B prompt one.",
						"Replacement B2B prompt two.",
						"Replacement B2B prompt three.",
						"Replacement B2B prompt four.",
						"Replacement B2B prompt five.",
					},
				},
			},
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{
			RunSeededTracking: false,
		})
		if err != nil {
			t.Fatalf("ws.Save second call: %v", err)
		}
		if secondRes.SeededTracking {
			t.Fatal("expected SeededTracking == false on second ws.Save")
		}
		stateAfterSecond, err := cfgSvc.GetTracker(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GetTracker after second save: %v", err)
		}
		if stateAfterSecond.Tracker.ID != state.Tracker.ID {
			t.Fatalf("tracker ID changed: got %s, want %s", stateAfterSecond.Tracker.ID, state.Tracker.ID)
		}
		if len(stateAfterSecond.Prompts) != len(state.Prompts) || !slices.Equal(stateAfterSecond.Topics, state.Topics) {
			t.Fatalf("existing tracker prompts/topics modified on second save: topics=%v prompts=%d", stateAfterSecond.Topics, len(stateAfterSecond.Prompts))
		}

		// Direct seeder adapter call with 4 topics x 6 prompts also caps at 3 topics and 15 prompts.
		projCap := h.createProject(t, projects.CreateProjectInput{
			Name:            "Cap Check SaaS",
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		sixPromptTopics := make([]projctx.SuggestedTopicDraft, 4)
		for i := 0; i < 4; i++ {
			prompts := make([]string, 6)
			for j := 0; j < 6; j++ {
				prompts[j] = "B2B SaaS evaluation prompt " + string(rune('A'+i)) + "-" + string(rune('1'+j))
			}
			sixPromptTopics[i] = projctx.SuggestedTopicDraft{
				Name:    "Topic " + string(rune('A'+i)),
				Prompts: prompts,
			}
		}
		seededCap, err := seeder.PrepareAndWriteSeededTracker(ctx, projCap, sixPromptTopics)
		if err != nil || !seededCap {
			t.Fatalf("direct seeder PrepareAndWriteSeededTracker = (%v, %v), want (true, nil)", seededCap, err)
		}
		capState, err := cfgSvc.GetTracker(ctx, projCap.ID)
		if err != nil {
			t.Fatalf("GetTracker cap project: %v", err)
		}
		if len(capState.Topics) != 3 || len(capState.Prompts) != 15 {
			t.Fatalf("direct seeder cap = (%d topics, %d prompts), want (3, 15)", len(capState.Topics), len(capState.Prompts))
		}

		// 3. Clear ai_research_keywords and add one "General" prompt onto proj's tracker.
		//    Wire keywords.Service with TrackerTopics: cfgSvc (zero external clients).
		//    Assert active non-"General" tracker topics (<= 3 words) appear with SuggestionFromYourSite at $0 cost,
		//    while "General" and >3-word topics ("Enterprise Sales Pipeline Software") are excluded.
		if _, err := h.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			AIResearchKeywords: projects.OptionalStringNull(),
		}); err != nil {
			t.Fatalf("clear ai_research_keywords: %v", err)
		}
		if _, err := h.aivisRepo.ApplyPromptMutations(ctx, proj.ID, state.Tracker.ID, []aivis.PromptMutationOp{
			{
				Text:  "General B2B SaaS question without a specific topic.",
				Topic: aivis.DefaultTopic,
			},
		}, nil, h.clock.Now()); err != nil {
			t.Fatalf("add General prompt: %v", err)
		}

		kwSvc := keywords.NewService(keywords.ServiceOptions{
			Projects:      h.projSvc,
			TrackerTopics: cfgSvc,
			Clock:         h.clock.Now,
		})
		suggested, err := kwSvc.GetSuggested(ctx, proj.ID)
		if err != nil {
			t.Fatalf("keywordsSvc.GetSuggested: %v", err)
		}

		gotKeywords := make([]string, 0, len(suggested.Suggestions))
		for _, item := range suggested.Suggestions {
			if item.Reason != keywords.SuggestionFromYourSite {
				t.Fatalf("suggestion %q reason = %q, want %q", item.Keyword, item.Reason, keywords.SuggestionFromYourSite)
			}
			gotKeywords = append(gotKeywords, item.Keyword)
		}
		if !slices.Contains(gotKeywords, "b2b crm") || !slices.Contains(gotKeywords, "revenue operations") {
			t.Fatalf("expected active <=3-word tracker topics in suggestions, got %v", gotKeywords)
		}
		if slices.Contains(gotKeywords, "general") {
			t.Fatalf("expected General topic to be excluded from suggestions, got %v", gotKeywords)
		}
		if slices.Contains(gotKeywords, "enterprise sales pipeline software") {
			t.Fatalf("expected >3-word topic to be excluded by keywords max seed words, got %v", gotKeywords)
		}
		if suggested.CanGenerate {
			t.Fatal("expected CanGenerate == false when active tracker topics exist")
		}

		// Verify zero paid spend recorded across the entire flow.
		entries, _, err := h.spend.ListEntries(ctx, domain.LedgerListFilter{})
		if err != nil {
			t.Fatalf("ListEntries: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 external spend ledger rows, got %d", len(entries))
		}

		// 4. Verify NewWebsiteResearcherAdapter losslessly converts WebsiteService.Research draft,
		//    including PromptSavedTopics=true forwarding and SuggestedTopics mapping.
		if _, err := h.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			AIResearchKeywords: projects.OptionalStringValue("b2b crm\nrevenue operations"),
		}); err != nil {
			t.Fatalf("restore ai_research_keywords: %v", err)
		}

		researcher := aivis.NewWebsiteResearcherAdapter(ws)
		draft, err := researcher.Research(ctx, proj.ID, "acme-saas.example.com", aivis.WebsiteResearchOptions{
			PromptSavedTopics: false,
		})
		if err != nil {
			t.Fatalf("WebsiteResearcherAdapter.Research short-circuit: %v", err)
		}
		if draft.Name != "Acme" || draft.Domain != "acme-saas.example.com" || !draft.PreserveCompetitors {
			t.Fatalf("unexpected WebsiteResearchDraft: %+v", draft)
		}
		if !strings.Contains(draft.Overview, "Acme provides B2B SaaS CRM") {
			t.Fatalf("unexpected WebsiteResearchDraft.Overview: %q", draft.Overview)
		}

		wsWithLLM := projctx.NewWebsiteService(projctx.WebsiteServiceOptions{
			Projects: h.projSvc,
			Store:    h.ctxStore,
			LLM: &stubWebsiteLLM{
				content: `{"suggestedTopics":[{"name":"b2b crm","prompts":["Best B2B CRM 1","Best B2B CRM 2","Best B2B CRM 3","Best B2B CRM 4","Best B2B CRM 5"]},{"name":"revenue operations","prompts":["Best RevOps 1","Best RevOps 2","Best RevOps 3","Best RevOps 4","Best RevOps 5"]}]}`,
			},
			Clock: h.clock.Now,
		})
		llmDraft, err := aivis.NewWebsiteResearcherAdapter(wsWithLLM).Research(ctx, proj.ID, "acme-saas.example.com", aivis.WebsiteResearchOptions{
			PromptSavedTopics: true,
		})
		if err != nil {
			t.Fatalf("WebsiteResearcherAdapter.Research PromptSavedTopics=true: %v", err)
		}
		if len(llmDraft.SuggestedTopics) != 2 || llmDraft.SuggestedTopics[0].Name != "b2b crm" || len(llmDraft.SuggestedTopics[0].Prompts) != 5 {
			t.Fatalf("unexpected PromptSavedTopics draft topics: %+v", llmDraft.SuggestedTopics)
		}

		// Nil WebsiteService adapter returns ErrProviderNotConfigured.
		nilResearcher := aivis.NewWebsiteResearcherAdapter(nil)
		if _, err := nilResearcher.Research(ctx, proj.ID, "acme-saas.example.com", aivis.WebsiteResearchOptions{}); !errors.Is(err, domain.ErrExternalNotConfigured) {
			t.Fatalf("nil WebsiteResearcherAdapter err = %v, want domain.ErrExternalNotConfigured", err)
		}

		// Nil ConfigService seeder returns ErrValidation on PrepareAndWriteSeededTracker and no-ops StartSeededBaselineRun.
		nilSeeder := aivis.NewWebsiteTrackingSeederAdapter(nil, nil)
		if _, err := nilSeeder.PrepareAndWriteSeededTracker(ctx, proj, fourTopics[:1]); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("nil seeder PrepareAndWriteSeededTracker err = %v, want domain.ErrValidation", err)
		}
		nilSeeder.StartSeededBaselineRun(ctx, proj.ID)

		// WebsiteTrackingSeederAdapter logs non-nil StartSeededBaselineRun errors via slog instead of panicking.
		var logBuf bytes.Buffer
		logHandler := slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})
		badCfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{}) // uninitialized repo -> StartSeededBaselineRun returns error
		badSeeder := aivis.NewWebsiteTrackingSeederAdapter(badCfgSvc, slog.New(logHandler))
		badSeeder.StartSeededBaselineRun(ctx, proj.ID)
		if !strings.Contains(logBuf.String(), "seeded baseline run") {
			t.Fatalf("expected slog warning on StartSeededBaselineRun error, got log: %q", logBuf.String())
		}

		// Verify RunSeededTracking=true starts a baseline run on a fresh project.
		projBaseline := h.createProject(t, projects.CreateProjectInput{
			Name:            "Baseline Opt-In SaaS",
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		baseRes, err := ws.Save(ctx, projctx.SaveWebsiteSetupInput{
			ProjectID:       projBaseline.ID,
			Name:            "BaselineCo",
			Domain:          "baseline-saas.example.com",
			Overview:        "BaselineCo provides enterprise cloud observability.",
			SuggestedTopics: fourTopics[:1],
		}, projctx.AuthorUser, projctx.SaveWebsiteSetupOptions{
			RunSeededTracking: true,
		})
		if err != nil {
			t.Fatalf("ws.Save RunSeededTracking=true: %v", err)
		}
		if !baseRes.SeededTracking {
			t.Fatal("expected SeededTracking == true for baseline opt-in project")
		}
		baseRuns, err := h.aivisRepo.ListRuns(ctx, projBaseline.ID, 10)
		if err != nil {
			t.Fatalf("ListRuns baseline project: %v", err)
		}
		if len(baseRuns) != 1 || baseRuns[0].Trigger != aivis.RunTriggerBaseline {
			t.Fatalf("expected 1 baseline run when RunSeededTracking=true, got %+v", baseRuns)
		}
	})
}

func TestNormalizeSuggestion_AppliesNFKCAndListActiveTrackerTopics(t *testing.T) {
	// Fullwidth Latin NFKC + em-space collapse: "\uFF23\uFF32\uFF2D  \u2003 Tools" -> "crm tools"
	if got := aivis.NormalizeSuggestion("\uFF23\uFF32\uFF2D  Tools"); got != "crm tools" {
		t.Fatalf("NormalizeSuggestion NFKC = %q, want %q", got, "crm tools")
	}
	if got := aivis.NormalizeSuggestion("\uFF23\uFF32\uFF2D  \u2003 Tools"); got != "crm tools" {
		t.Fatalf("NormalizeSuggestion NFKC+emspace = %q, want %q", got, "crm tools")
	}
	if got := aivis.NormalizeSuggestion("  \x00\u2003  "); got != "" {
		t.Fatalf("NormalizeSuggestion blank+NUL = %q, want empty", got)
	}

	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Topics Test SaaS",
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
			Repo:       h.aivisRepo,
			Projects:   aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc),
			DataForSEO: &fakeDataForSEOAIClient{configured: true},
			Now:        h.clock.Now,
		})

		// Unconfigured tracker returns empty slice (non-nil) and nil error.
		unconfiguredTopics, err := cfgSvc.ListActiveTrackerTopics(ctx, proj.ID)
		if err != nil {
			t.Fatalf("ListActiveTrackerTopics unconfigured: %v", err)
		}
		if unconfiguredTopics == nil || len(unconfiguredTopics) != 0 {
			t.Fatalf("ListActiveTrackerTopics unconfigured = %#v, want []string{}", unconfiguredTopics)
		}

		// Configure tracker with active topics (including NFKC duplicate casing), "General", and an archived-only topic.
		seeded, err := cfgSvc.PrepareAndWriteSeededTracker(ctx, aivis.ProjectMeta{
			ID:              proj.ID,
			Name:            proj.Name,
			DefaultCountry:  proj.DefaultCountry,
			LocationCode:    proj.LocationCode,
			DefaultLanguage: proj.DefaultLanguage,
		}, []aivis.SeededTopic{
			{Name: "API Security", Prompts: []string{"Best B2B API security platform?"}},
			{Name: "Archive Only Topic", Prompts: []string{"Will be archived soon."}},
		})
		if err != nil || !seeded {
			t.Fatalf("PrepareAndWriteSeededTracker = (%v, %v), want (true, nil)", seeded, err)
		}
		tracker, err := h.aivisRepo.GetTrackerByProject(ctx, proj.ID)
		if err != nil || tracker == nil {
			t.Fatalf("GetTrackerByProject: tracker=%v err=%v", tracker, err)
		}
		prompts, err := h.aivisRepo.ListPrompts(ctx, tracker.ID, false)
		if err != nil {
			t.Fatalf("ListPrompts: %v", err)
		}
		var archiveID uuid.UUID
		for _, p := range prompts {
			if p.Topic == "Archive Only Topic" {
				archiveID = p.ID
			}
		}
		if archiveID == uuid.Nil {
			t.Fatal("failed to locate prompt to archive")
		}
		if _, err := h.aivisRepo.ApplyPromptMutations(ctx, proj.ID, tracker.ID, []aivis.PromptMutationOp{
			{Text: "General B2B question", Topic: aivis.DefaultTopic},
			{Text: "Lowercase general question", Topic: "general"},
			{Text: "NFKC duplicate topic prompt", Topic: "\uFF21\uFF30\uFF29  security"},
			{Text: "Compliance Automation prompt", Topic: "Compliance Automation"},
		}, []uuid.UUID{archiveID}, h.clock.Now()); err != nil {
			t.Fatalf("ApplyPromptMutations: %v", err)
		}

		topics, err := cfgSvc.ListActiveTrackerTopics(ctx, proj.ID)
		if err != nil {
			t.Fatalf("ListActiveTrackerTopics configured: %v", err)
		}
		// Expect exact 2 topics ("API Security" and "Compliance Automation"):
		// "General"/"general" omitted, archived-only topic omitted, NFKC duplicate collapsed.
		if len(topics) != 2 {
			t.Fatalf("ListActiveTrackerTopics = %v, want 2 deduplicated active non-General topics", topics)
		}
		normed := []string{aivis.NormalizeSuggestion(topics[0]), aivis.NormalizeSuggestion(topics[1])}
		slices.Sort(normed)
		want := []string{"api security", "compliance automation"}
		if !slices.Equal(normed, want) {
			t.Fatalf("ListActiveTrackerTopics normalized = %v, want %v", normed, want)
		}
	})
}
