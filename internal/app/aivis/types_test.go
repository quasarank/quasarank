package aivis_test

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
)

func TestEnginesAndMarketCapabilities(t *testing.T) {
	t.Parallel()

	engines := aivis.AllEngines()
	wantEngines := []aivis.Engine{
		aivis.EngineChatGPT,
		aivis.EngineGemini,
		aivis.EngineGoogleAIOverview,
		aivis.EngineGoogleAIMode,
		aivis.EngineClaude,
		aivis.EnginePerplexity,
	}
	if !slices.Equal(engines, wantEngines) {
		t.Fatalf("AllEngines() = %v, want %v", engines, wantEngines)
	}
	for _, e := range wantEngines {
		if !aivis.IsValidEngine(e) {
			t.Errorf("IsValidEngine(%q) = false, want true", e)
		}
	}
	if aivis.IsValidEngine(aivis.Engine("unknown")) {
		t.Error("IsValidEngine(unknown) = true, want false")
	}

	trackCases := map[aivis.Engine]string{
		aivis.EngineChatGPT:          "track_a",
		aivis.EngineGemini:           "track_a",
		aivis.EngineGoogleAIOverview: "track_b",
		aivis.EngineGoogleAIMode:     "track_b",
		aivis.EngineClaude:           "track_c",
		aivis.EnginePerplexity:       "track_c",
		aivis.Engine("invalid"):      "",
	}
	for eng, want := range trackCases {
		if got := aivis.EngineTrack(eng); got != want {
			t.Errorf("EngineTrack(%q) = %q, want %q", eng, got, want)
		}
	}

	// ChatGPT: exact 20 unsupported location codes.
	cgUnsupported := aivis.ChatGPTUnsupportedLocations()
	if len(cgUnsupported) != 20 {
		t.Fatalf("len(ChatGPTUnsupportedLocations()) = %d, want 20", len(cgUnsupported))
	}
	if !slices.Equal(aivis.EngineUnsupportedLocationCodes(aivis.EngineChatGPT), cgUnsupported) {
		t.Fatal("EngineUnsupportedLocationCodes(chatgpt) mismatch with ChatGPTUnsupportedLocations()")
	}
	if !slices.Contains(cgUnsupported, 2016) || !slices.Contains(cgUnsupported, 2862) {
		t.Fatalf("ChatGPTUnsupportedLocations() missing boundary codes: %v", cgUnsupported)
	}
	if slices.Contains(cgUnsupported, 2840) {
		t.Fatal("ChatGPTUnsupportedLocations() must not include US (2840)")
	}

	// Claude: exact 36 allowed countries; CN and RU are not in projects.AllMarkets() (211 markets),
	// so 34 of the 36 match and 177 project markets are unsupported.
	claudeAllowed := aivis.ClaudeAllowedCountries()
	if len(claudeAllowed) != 36 {
		t.Fatalf("len(ClaudeAllowedCountries()) = %d, want 36", len(claudeAllowed))
	}
	allMarkets := projects.AllMarkets()
	if len(allMarkets) != 211 {
		t.Fatalf("len(projects.AllMarkets()) = %d, want 211", len(allMarkets))
	}
	allowedSet := make(map[string]bool, len(claudeAllowed))
	for _, cc := range claudeAllowed {
		allowedSet[cc] = true
	}
	wantClaudeUnsupported := 0
	for _, m := range allMarkets {
		if !allowedSet[m.Country] {
			wantClaudeUnsupported++
		}
	}
	claudeUnsupported := aivis.EngineUnsupportedLocationCodes(aivis.EngineClaude)
	if len(claudeUnsupported) != wantClaudeUnsupported || len(claudeUnsupported) != 177 {
		t.Fatalf("len(EngineUnsupportedLocationCodes(claude)) = %d, want %d (177)", len(claudeUnsupported), wantClaudeUnsupported)
	}
	if slices.Contains(claudeUnsupported, 2840) {
		t.Fatal("EngineUnsupportedLocationCodes(claude) must not include US (2840)")
	}

	// Gemini, Google AI Overview, Google AI Mode, Perplexity support all 211 markets.
	for _, eng := range []aivis.Engine{
		aivis.EngineGemini,
		aivis.EngineGoogleAIOverview,
		aivis.EngineGoogleAIMode,
		aivis.EnginePerplexity,
	} {
		if got := aivis.EngineUnsupportedLocationCodes(eng); len(got) != 0 {
			t.Errorf("EngineUnsupportedLocationCodes(%q) len = %d, want 0", eng, len(got))
		}
	}

	// Defensive copy check.
	cgUnsupported[0] = -1
	if aivis.ChatGPTUnsupportedLocations()[0] == -1 {
		t.Fatal("ChatGPTUnsupportedLocations() did not return a defensive copy")
	}
}

func TestMapEngineLanguage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		engine aivis.Engine
		lang   string
		want   string
	}{
		{aivis.EngineChatGPT, "nb", "no"},
		{aivis.EngineChatGPT, "tl", "fil"},
		{aivis.EngineChatGPT, "pt", "pt"},
		{aivis.EngineGemini, "nb", "no"},
		{aivis.EngineGemini, "tl", "fil"},
		{aivis.EngineGemini, "pt", "pt-BR"},
		{aivis.EngineGoogleAIMode, "nb", "no"},
		{aivis.EngineGoogleAIMode, "tl", "fil"},
		{aivis.EngineGoogleAIMode, "pt", "pt-BR"},
		{aivis.EngineGoogleAIOverview, "nb", "nb"},
		{aivis.EngineGoogleAIOverview, "tl", "tl"},
		{aivis.EngineGoogleAIOverview, "pt", "pt"},
		{aivis.EngineClaude, "en", "en"},
		{aivis.EnginePerplexity, "pt", "pt"},
	}
	for _, tc := range cases {
		if got := aivis.MapEngineLanguage(tc.engine, tc.lang); got != tc.want {
			t.Errorf("MapEngineLanguage(%q, %q) = %q, want %q", tc.engine, tc.lang, got, tc.want)
		}
	}
}

func TestAiVisibilityErrorAndRunToView(t *testing.T) {
	t.Parallel()

	runID := uuid.New()
	err := aivis.NewRunInProgressError(runID, "run already active")
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("errors.Is(err, domain.ErrConflict) = false")
	}
	var aiErr *aivis.AiVisibilityError
	if !errors.As(err, &aiErr) {
		t.Fatalf("errors.As(err, *AiVisibilityError) = false")
	}
	if aiErr.Code != aivis.CodeRunInProgress {
		t.Fatalf("Code = %q, want %q", aiErr.Code, aivis.CodeRunInProgress)
	}
	if aiErr.RunID == nil || *aiErr.RunID != runID {
		t.Fatalf("RunID = %v, want %s", aiErr.RunID, runID)
	}
	if status, _ := domain.ErrorStatusAndCode(err); status != http.StatusConflict {
		t.Fatalf("HTTP status = %d, want %d", status, http.StatusConflict)
	}
	if code := domain.CLIExitCode(err); code != 3 {
		t.Fatalf("CLIExitCode = %d, want 3", code)
	}

	budgetErr := aivis.NewError(domain.ErrBudgetExceeded, aivis.CodeCostLimitExceeded, "cost exceeds max")
	if status, _ := domain.ErrorStatusAndCode(budgetErr); status != http.StatusPaymentRequired {
		t.Fatalf("budget HTTP status = %d, want %d", status, http.StatusPaymentRequired)
	}
	if code := domain.CLIExitCode(budgetErr); code != 4 {
		t.Fatalf("budget CLIExitCode = %d, want 4", code)
	}

	if aivis.JobTypeAIVisibility != "ai_visibility_run" {
		t.Fatalf("JobTypeAIVisibility = %q", aivis.JobTypeAIVisibility)
	}
	if aivis.EventAIVisProgress != "aivis.progress" {
		t.Fatalf("EventAIVisProgress = %q", aivis.EventAIVisProgress)
	}
	if aivis.LateReadWindow != 23*time.Hour {
		t.Fatalf("LateReadWindow = %v", aivis.LateReadWindow)
	}

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	poll := 15
	view := aivis.RunToView(aivis.Run{
		ID:                 runID,
		ProjectID:          uuid.New(),
		TrackerID:          uuid.New(),
		Trigger:            aivis.RunTriggerManual,
		Status:             aivis.RunStatusQueued,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
		CreatedAt:          now,
	}, &poll)
	if view.Engines == nil || view.EngineCounts == nil {
		t.Fatal("RunToView must initialize non-nil Engines and EngineCounts")
	}
	if view.PollAfterSeconds == nil || *view.PollAfterSeconds != 15 {
		t.Fatalf("PollAfterSeconds = %v, want 15", view.PollAfterSeconds)
	}
}
