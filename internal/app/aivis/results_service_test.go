package aivis_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
)

func newLocalTestRegistry(t *testing.T) *provider.Registry {
	t.Helper()
	reg, err := provider.NewRegistry(config.DefaultConfig().APISwap, provider.LocalImplementations{
		AIVisibilityEvaluator: aivis.NewLocalEvaluator(),
	})
	if err != nil {
		t.Fatalf("NewRegistry(local): %v", err)
	}
	return reg
}

func newTestResultsAndConfigServices(
	t *testing.T,
	h *dualBackendHarness,
	reg *provider.Registry,
	exportDir string,
) (*aivis.ConfigService, *aivis.ResultsService) {
	t.Helper()
	projReader := aivis.NewProjectContextReaderAdapter(h.projSvc, h.ctxSvc)
	cfgSvc := aivis.NewConfigService(aivis.ConfigServiceOptions{
		Repo:      h.aivisRepo,
		Projects:  projReader,
		Jobs:      h.jobsEng,
		JobLookup: h.jobsRepo,
		Now:       h.clock.Now,
	})
	resSvc := aivis.NewResultsService(aivis.ResultsServiceOptions{
		Repo:      h.aivisRepo,
		Projects:  projReader,
		Config:    cfgSvc,
		Registry:  reg,
		ExportDir: exportDir,
		Now:       h.clock.Now,
	})
	return cfgSvc, resSvc
}

func seedTrackerAndPrompts(
	t *testing.T,
	h *dualBackendHarness,
	projectID uuid.UUID,
	engines []aivis.Engine,
	prompts []aivis.Prompt,
) (aivis.Tracker, []aivis.Prompt) {
	t.Helper()
	ctx := context.Background()
	now := h.clock.Now().UTC()

	tracker, err := h.aivisRepo.UpsertTracker(ctx, aivis.Tracker{
		ID:               uuid.New(),
		ProjectID:        projectID,
		BrandAliases:     []string{},
		Competitors:      []aivis.TrackerCompetitor{},
		Enabled:          true,
		ActiveEngines:    engines,
		CountryCode:      "US",
		LocationCode:     2840,
		LanguageCode:     "en",
		ScheduleInterval: aivis.ScheduleIntervalWeekly,
		CreatedAt:        now,
		UpdatedAt:        now,
	})
	if err != nil {
		t.Fatalf("UpsertTracker: %v", err)
	}

	ops := make([]aivis.PromptMutationOp, 0, len(prompts))
	for _, p := range prompts {
		topic := p.Topic
		if topic == "" {
			topic = aivis.DefaultTopic
		}
		ops = append(ops, aivis.PromptMutationOp{
			Text:   p.Text,
			Topic:  topic,
			Paused: p.Paused,
		})
	}
	res, err := h.aivisRepo.ApplyPromptMutations(ctx, projectID, tracker.ID, ops, nil, now)
	if err != nil {
		t.Fatalf("ApplyPromptMutations: %v", err)
	}
	return tracker, res.Prompts
}

type seededObsSpec struct {
	PromptID         uuid.UUID
	Engine           aivis.Engine
	Branded          bool
	CollectionStatus string
	OutcomeStatus    *string
	RawMarkdown      *string
	CleanedText      *string
	ErrorCode        *string
	ErrorMessage     *string
	CollectedAt      *time.Time
	Sources          []aivis.Source
	Matches          []aivis.Match
}

func seedRunWithEvidence(
	t *testing.T,
	h *dualBackendHarness,
	projectID, trackerID uuid.UUID,
	trigger, status string,
	createdAt time.Time,
	engines []aivis.Engine,
	specs []seededObsSpec,
) (aivis.Run, []aivis.Observation) {
	t.Helper()
	ctx := context.Background()
	runID := uuid.New()

	obsList := make([]aivis.Observation, 0, len(specs))
	for _, sp := range specs {
		cs := sp.CollectionStatus
		if cs == "" {
			cs = aivis.CollectionStatusCompleted
		}
		out := sp.OutcomeStatus
		if cs == aivis.CollectionStatusCompleted && out == nil {
			a := aivis.OutcomeStatusAnswered
			out = &a
		}
		if cs == aivis.CollectionStatusFailed && out == nil {
			f := aivis.OutcomeStatusFailed
			out = &f
		}
		if cs == aivis.CollectionStatusPending {
			out = nil
		}
		collAt := sp.CollectedAt
		if collAt == nil && cs != aivis.CollectionStatusPending {
			ts := createdAt.Add(time.Minute).UTC()
			collAt = &ts
		}
		obsList = append(obsList, aivis.Observation{
			ID:                uuid.New(),
			ProjectID:         projectID,
			RunID:             runID,
			PromptID:          sp.PromptID,
			Engine:            sp.Engine,
			Branded:           sp.Branded,
			CollectionStatus:  cs,
			OutcomeStatus:     out,
			RawAnswerMarkdown: sp.RawMarkdown,
			CleanedAnswerText: sp.CleanedText,
			RawMetadataJSON:   json.RawMessage("{}"),
			ErrorCode:         sp.ErrorCode,
			ErrorMessage:      sp.ErrorMessage,
			CollectedAt:       collAt,
			CreatedAt:         createdAt.UTC(),
			UpdatedAt:         createdAt.UTC(),
		})
	}

	var completedAt *time.Time
	if status == aivis.RunStatusCompleted || status == aivis.RunStatusPartial || status == aivis.RunStatusFailed {
		ts := createdAt.Add(2 * time.Minute).UTC()
		completedAt = &ts
	}

	run, err := h.aivisRepo.CreateRunWithObservations(ctx, aivis.Run{
		ID:                 runID,
		ProjectID:          projectID,
		TrackerID:          trackerID,
		Trigger:            trigger,
		Status:             status,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    engines,
		EvaluatorMode:      config.ModeLocal,
		EvaluatorDegraded:  false,
		LateReadDeadlineAt: createdAt.Add(aivis.LateReadWindow).UTC(),
		CreatedAt:          createdAt.UTC(),
		CompletedAt:        completedAt,
	}, obsList)
	if err != nil {
		t.Fatalf("CreateRunWithObservations(%s): %v", trigger, err)
	}

	for i, sp := range specs {
		if len(sp.Sources) == 0 && len(sp.Matches) == 0 {
			continue
		}
		obs := obsList[i]
		outcomeStr := ""
		if obs.OutcomeStatus != nil {
			outcomeStr = *obs.OutcomeStatus
		}
		collected := createdAt.Add(time.Minute).UTC()
		if obs.CollectedAt != nil {
			collected = obs.CollectedAt.UTC()
		}
		sources := make([]aivis.Source, len(sp.Sources))
		for j, s := range sp.Sources {
			if s.ID == uuid.Nil {
				s.ID = uuid.New()
			}
			s.ProjectID = projectID
			s.ObservationID = obs.ID
			if s.Rank <= 0 {
				s.Rank = j + 1
			}
			if s.SourceOrigin == "" {
				s.SourceOrigin = aivis.SourceOriginReference
			}
			sources[j] = s
		}
		matches := make([]aivis.Match, len(sp.Matches))
		for j, m := range sp.Matches {
			if m.ID == uuid.Nil {
				m.ID = uuid.New()
			}
			m.ProjectID = projectID
			m.ObservationID = obs.ID
			if m.MatchSource == "" {
				m.MatchSource = aivis.DeriveMatchSource(m.Mentioned, m.Cited)
			}
			if m.HighlightSpans == nil {
				m.HighlightSpans = []domain.AIVisibilityTextSpan{}
			}
			matches[j] = m
		}
		if err := h.aivisRepo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
			ProjectID:         projectID,
			ObservationID:     obs.ID,
			CollectionStatus:  obs.CollectionStatus,
			OutcomeStatus:     outcomeStr,
			RawAnswerMarkdown: obs.RawAnswerMarkdown,
			CleanedAnswerText: obs.CleanedAnswerText,
			RawMetadataJSON:   json.RawMessage("{}"),
			ErrorCode:         obs.ErrorCode,
			ErrorMessage:      obs.ErrorMessage,
			CollectedAt:       collected,
			Sources:           sources,
			Matches:           matches,
		}); err != nil {
			t.Fatalf("PersistObservationEvidence(%d): %v", i, err)
		}
	}

	return run, obsList
}

func TestResultsService_DefaultScheduledRunSelectionAndCrossProjectIsolation(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		exportDir := filepath.Join(t.TempDir(), "exports")
		reg := newLocalTestRegistry(t)
		_, svc := newTestResultsAndConfigServices(t, h, reg, exportDir)

		projA := h.createProject(t, projects.CreateProjectInput{
			Name:            "Acme Analytics",
			BrandName:       strPtr("Acme"),
			Domain:          strPtr("acme.io"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		projB := h.createProject(t, projects.CreateProjectInput{
			Name:            "Beacon Cloud",
			BrandName:       strPtr("Beacon"),
			Domain:          strPtr("beacon.io"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})

		trackerA, promptsA := seedTrackerAndPrompts(t, h, projA.ID,
			[]aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
			[]aivis.Prompt{
				{Topic: "GEO", Text: "best b2b geo tracking software"},
				{Topic: "SEO", Text: "enterprise technical audit platform"},
			},
		)
		trackerB, promptsB := seedTrackerAndPrompts(t, h, projB.ID,
			[]aivis.Engine{aivis.EngineChatGPT},
			[]aivis.Prompt{
				{Topic: "Cloud", Text: "enterprise cloud cost visibility tool"},
			},
		)

		t0 := h.clock.Now().UTC().Add(-2 * time.Hour)

		// Verify empty non-manual default selection when ONLY a manual run exists.
		manualOnlyRun, _ := seedRunWithEvidence(t, h, projB.ID, trackerB.ID,
			aivis.RunTriggerManual, aivis.RunStatusCompleted, t0,
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{{
				PromptID:    promptsB[0].ID,
				Engine:      aivis.EngineChatGPT,
				RawMarkdown: strPtr("Beacon leads cloud visibility."),
				CleanedText: strPtr("Beacon leads cloud visibility."),
				Sources:     []aivis.Source{{URL: "https://beacon.io/guide", Domain: "beacon.io", Rank: 1}},
				Matches: []aivis.Match{{
					BrandName:          "Beacon",
					BrandDomain:        "beacon.io",
					IsTargetBrand:      true,
					Mentioned:          true,
					Cited:              true,
					FirstMentionOffset: intPtr(0),
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: 6}},
				}},
			}},
		)
		emptyResB, err := svc.GetResults(ctx, projB.ID, aivis.ResultsQueryInput{})
		if err != nil {
			t.Fatalf("GetResults(manual-only project): %v", err)
		}
		if emptyResB.RunID != nil || emptyResB.Run != nil || len(emptyResB.Rows) != 0 || emptyResB.TotalCount != 0 {
			t.Fatalf("manual-only project should return empty default results, got runID=%v total=%d", emptyResB.RunID, emptyResB.TotalCount)
		}
		emptySrcB, err := svc.GetSources(ctx, projB.ID, aivis.SourcesQueryInput{})
		if err != nil {
			t.Fatalf("GetSources(manual-only project): %v", err)
		}
		if emptySrcB.RunID != nil || len(emptySrcB.Rows) != 0 || emptySrcB.TotalCount != 0 {
			t.Fatalf("manual-only project should return empty default sources, got runID=%v total=%d", emptySrcB.RunID, emptySrcB.TotalCount)
		}

		// Project B gets a scheduled run + export for cross-project isolation tests.
		schedRunB, obsB := seedRunWithEvidence(t, h, projB.ID, trackerB.ID,
			aivis.RunTriggerScheduled, aivis.RunStatusCompleted, t0.Add(5*time.Minute),
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{{
				PromptID:    promptsB[0].ID,
				Engine:      aivis.EngineChatGPT,
				RawMarkdown: strPtr("Beacon overview"),
				CleanedText: strPtr("Beacon overview"),
				Sources:     []aivis.Source{{URL: "https://beacon.io/docs", Domain: "beacon.io", Rank: 1}},
				Matches: []aivis.Match{{
					BrandName:          "Beacon",
					BrandDomain:        "beacon.io",
					IsTargetBrand:      true,
					Mentioned:          true,
					Cited:              true,
					FirstMentionOffset: intPtr(0),
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: 6}},
				}},
			}},
		)
		exportB, err := svc.CreateExport(ctx, projB.ID, aivis.ExportInput{Format: "json"})
		if err != nil {
			t.Fatalf("CreateExport(projB): %v", err)
		}

		// Project A: seed a scheduled run followed by a NEWER partial manual spot-check run.
		schedRunA, obsSchedA := seedRunWithEvidence(t, h, projA.ID, trackerA.ID,
			aivis.RunTriggerScheduled, aivis.RunStatusCompleted, t0.Add(10*time.Minute),
			[]aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
			[]seededObsSpec{
				{
					PromptID:    promptsA[0].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr("Acme offers GEO tracking."),
					CleanedText: strPtr("Acme offers GEO tracking."),
					Sources:     []aivis.Source{{URL: "https://acme.io/geo", Domain: "acme.io", Title: strPtr("Acme GEO"), Rank: 1}},
					Matches: []aivis.Match{{
						BrandName:          "Acme",
						BrandDomain:        "acme.io",
						IsTargetBrand:      true,
						Mentioned:          true,
						Cited:              true,
						FirstMentionOffset: intPtr(0),
						HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: 4}},
					}},
				},
				{
					PromptID:    promptsA[1].ID,
					Engine:      aivis.EngineGemini,
					RawMarkdown: strPtr("Rival provides audits."),
					CleanedText: strPtr("Rival provides audits."),
					Sources:     []aivis.Source{{URL: "https://rival.io/audit", Domain: "rival.io", Title: strPtr("Rival Audit"), Rank: 1}},
					Matches: []aivis.Match{
						{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false},
						{BrandName: "Rival", BrandDomain: "rival.io", IsTargetBrand: false, Mentioned: true, Cited: true, FirstMentionOffset: intPtr(0), HighlightSpans: []domain.AIVisibilityTextSpan{{Start: 0, End: 5}}},
					},
				},
			},
		)

		manualRunA, _ := seedRunWithEvidence(t, h, projA.ID, trackerA.ID,
			aivis.RunTriggerManual, aivis.RunStatusCompleted, t0.Add(30*time.Minute),
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{{
				PromptID:    promptsA[0].ID,
				Engine:      aivis.EngineChatGPT,
				RawMarkdown: strPtr("Manual spot check only."),
				CleanedText: strPtr("Manual spot check only."),
				Sources:     []aivis.Source{{URL: "https://manual-only.example/spot", Domain: "manual-only.example", Rank: 1}},
				Matches: []aivis.Match{{
					BrandName:     "Acme",
					BrandDomain:   "acme.io",
					IsTargetBrand: true,
					Mentioned:     false,
					Cited:         false,
				}},
			}},
		)

		// 1. Default run selection (omitted run_id) MUST select schedRunA, never manualRunA!
		resDefault, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{})
		if err != nil {
			t.Fatalf("GetResults(default): %v", err)
		}
		if resDefault.RunID == nil || *resDefault.RunID != schedRunA.ID {
			t.Fatalf("GetResults default run_id = %v, want scheduled run %s (manual was %s)", resDefault.RunID, schedRunA.ID, manualRunA.ID)
		}
		if resDefault.Run == nil || resDefault.Run.ID != schedRunA.ID || resDefault.TotalCount != 2 {
			t.Fatalf("GetResults default run=%+v total=%d, want %s / 2", resDefault.Run, resDefault.TotalCount, schedRunA.ID)
		}

		srcDefault, err := svc.GetSources(ctx, projA.ID, aivis.SourcesQueryInput{})
		if err != nil {
			t.Fatalf("GetSources(default): %v", err)
		}
		if srcDefault.RunID == nil || *srcDefault.RunID != schedRunA.ID {
			t.Fatalf("GetSources default run_id = %v, want scheduled run %s", srcDefault.RunID, schedRunA.ID)
		}
		for _, row := range srcDefault.Rows {
			if row.Domain == "manual-only.example" {
				t.Fatalf("GetSources(default) leaked manual spot-check source: %+v", row)
			}
		}

		expDefault, err := svc.CreateExport(ctx, projA.ID, aivis.ExportInput{Format: "json"})
		if err != nil {
			t.Fatalf("CreateExport(default): %v", err)
		}
		if expDefault.RunID != schedRunA.ID {
			t.Fatalf("CreateExport default run_id = %s, want scheduled run %s", expDefault.RunID, schedRunA.ID)
		}

		// Explicit manual run_id selects manualRunA cleanly.
		resManual, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{RunID: &manualRunA.ID})
		if err != nil {
			t.Fatalf("GetResults(explicit manual): %v", err)
		}
		if resManual.RunID == nil || *resManual.RunID != manualRunA.ID || resManual.TotalCount != 1 {
			t.Fatalf("GetResults(explicit manual) got runID=%v total=%d", resManual.RunID, resManual.TotalCount)
		}

		// 2. Pagination cursor, limit cap, and validation boundaries.
		page1, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Limit: 1})
		if err != nil {
			t.Fatalf("GetResults(page1): %v", err)
		}
		if len(page1.Rows) != 1 || page1.TotalCount != 2 || !page1.Truncated || page1.NextCursor == nil || *page1.NextCursor != "1" {
			t.Fatalf("page1 unexpected: len=%d total=%d truncated=%v next=%v", len(page1.Rows), page1.TotalCount, page1.Truncated, page1.NextCursor)
		}
		page2, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Limit: 1, Cursor: *page1.NextCursor})
		if err != nil {
			t.Fatalf("GetResults(page2): %v", err)
		}
		if len(page2.Rows) != 1 || page2.Truncated || page2.NextCursor != nil {
			t.Fatalf("page2 unexpected: len=%d truncated=%v next=%v", len(page2.Rows), page2.Truncated, page2.NextCursor)
		}
		if page1.Rows[0].ID == page2.Rows[0].ID {
			t.Fatalf("page1 and page2 returned duplicate observation %s", page1.Rows[0].ID)
		}

		for _, badCursor := range []string{"-1", "abc", "1.5", " 1", "+1"} {
			if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Cursor: badCursor}); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("Cursor %q: err = %v, want ErrValidation", badCursor, err)
			}
		}
		if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Limit: 51, MaxLimit: aivis.MaxMCPResultsLimit}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Limit > MaxMCPResultsLimit: err = %v, want ErrValidation", err)
		}
		if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Limit: 501}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Limit 501: err = %v, want ErrValidation", err)
		}
		if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Branded: "invalid"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Branded invalid: err = %v, want ErrValidation", err)
		}
		if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{Engines: []aivis.Engine{"unknown_engine"}}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Engine invalid: err = %v, want ErrValidation", err)
		}

		// 3. include_history validation and 50-run cap including manual runs.
		_, err = svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{IncludeHistory: true})
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodePromptRequired, http.StatusBadRequest)

		_, err = svc.GetSources(ctx, projA.ID, aivis.SourcesQueryInput{IncludeHistory: true})
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodePromptRequired, http.StatusBadRequest)

		// Combining explicit run_id with include_history=true must be rejected with ErrValidation.
		if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{
			RunID:          &schedRunA.ID,
			PromptID:       &promptsA[0].ID,
			IncludeHistory: true,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetResults(run_id + include_history) err = %v, want ErrValidation", err)
		}
		if _, err := svc.GetSources(ctx, projA.ID, aivis.SourcesQueryInput{
			RunID:          &schedRunA.ID,
			PromptID:       &promptsA[0].ID,
			IncludeHistory: true,
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetSources(run_id + include_history) err = %v, want ErrValidation", err)
		}

		// Seed 50 MORE runs (total 52 runs on projA: 2 earlier + 50 additional, mixing manual & scheduled)
		// so we verify include_history spans at most MaxHistoryRuns = 50 runs INCLUDING manual runs.
		baseHist := t0.Add(time.Hour)
		var newestManualID uuid.UUID
		for i := range 50 {
			trig := aivis.RunTriggerScheduled
			if i%5 == 0 {
				trig = aivis.RunTriggerManual
			}
			r, _ := seedRunWithEvidence(t, h, projA.ID, trackerA.ID,
				trig, aivis.RunStatusCompleted, baseHist.Add(time.Duration(i)*time.Minute),
				[]aivis.Engine{aivis.EngineChatGPT},
				[]seededObsSpec{{
					PromptID:    promptsA[0].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr(fmt.Sprintf("History answer %d for Acme", i)),
					CleanedText: strPtr(fmt.Sprintf("History answer %d for Acme", i)),
					Matches: []aivis.Match{{
						BrandName:          "Acme",
						BrandDomain:        "acme.io",
						IsTargetBrand:      true,
						Mentioned:          true,
						Cited:              false,
						FirstMentionOffset: intPtr(20),
					}},
				}},
			)
			if trig == aivis.RunTriggerManual {
				newestManualID = r.ID
			}
		}

		histRes, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{
			PromptID:       &promptsA[0].ID,
			IncludeHistory: true,
			Limit:          100,
		})
		if err != nil {
			t.Fatalf("GetResults(include_history): %v", err)
		}
		if histRes.RunID != nil || histRes.Run != nil {
			t.Fatalf("include_history must return nil RunID/Run, got %v", histRes.RunID)
		}
		if histRes.TotalCount != aivis.MaxHistoryRuns || len(histRes.Rows) != aivis.MaxHistoryRuns {
			t.Fatalf("include_history count = %d/%d, want %d", len(histRes.Rows), histRes.TotalCount, aivis.MaxHistoryRuns)
		}
		sawManual := false
		for _, row := range histRes.Rows {
			if row.RunID == schedRunA.ID || row.RunID == manualRunA.ID {
				t.Fatalf("include_history leaked run older than newest %d runs: %s", aivis.MaxHistoryRuns, row.RunID)
			}
			if row.RunID == newestManualID {
				sawManual = true
			}
		}
		if !sawManual {
			t.Fatalf("include_history must include manual runs within the newest %d runs", aivis.MaxHistoryRuns)
		}

		// 4. ReconcileActiveRun invoked on GetRun & ListRuns.
		cancelledJob, err := h.jobsEng.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projA.ID,
			JobType:   aivis.JobTypeAIVisibility,
			Payload:   json.RawMessage(`{}`),
		})
		if err != nil {
			t.Fatalf("Enqueue job: %v", err)
		}
		if _, err := h.jobsEng.Cancel(ctx, cancelledJob.ID); err != nil {
			t.Fatalf("Cancel job: %v", err)
		}
		activeRun, _ := seedRunWithEvidence(t, h, projA.ID, trackerA.ID,
			aivis.RunTriggerManual, aivis.RunStatusRunning, baseHist.Add(2*time.Hour),
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{{
				PromptID:         promptsA[0].ID,
				Engine:           aivis.EngineChatGPT,
				CollectionStatus: aivis.CollectionStatusPending,
			}},
		)
		if err := h.aivisRepo.AttachRunJob(ctx, activeRun.ID, cancelledJob.ID); err != nil {
			t.Fatalf("AttachRunJob: %v", err)
		}
		reconciledView, err := svc.GetRun(ctx, projA.ID, activeRun.ID)
		if err != nil {
			t.Fatalf("GetRun(reconcile): %v", err)
		}
		if reconciledView.Status != aivis.RunStatusFailed || reconciledView.PendingCount != 0 || reconciledView.FailedCount != 1 {
			t.Fatalf("GetRun did not reconcile cancelled active run: %+v", reconciledView)
		}
		if reconciledView.PollAfterSeconds != nil {
			t.Fatalf("terminal run PollAfterSeconds = %v, want nil", *reconciledView.PollAfterSeconds)
		}

		runsList, err := svc.ListRuns(ctx, projA.ID, 5)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		if len(runsList) != 5 || runsList[0].ID != activeRun.ID {
			t.Fatalf("ListRuns returned %d runs, first=%v, want %s", len(runsList), runsList[0].ID, activeRun.ID)
		}
		if _, err := svc.ListRuns(ctx, projA.ID, 101); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListRuns(101) err = %v, want ErrValidation", err)
		}
		if _, err := svc.ListRuns(ctx, projA.ID, -1); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ListRuns(-1) err = %v, want ErrValidation", err)
		}

		// 5. Strict cross-project isolation on every endpoint.
		_, err = svc.GetRun(ctx, projA.ID, schedRunB.ID)
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeRunNotFound, http.StatusNotFound)

		_, err = svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{RunID: &manualOnlyRun.ID})
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeRunNotFound, http.StatusNotFound)

		if _, err := svc.GetResults(ctx, projA.ID, aivis.ResultsQueryInput{PromptID: &promptsB[0].ID}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project GetResults(promptID) err = %v, want ErrNotFound", err)
		}
		if _, err := svc.GetAnswer(ctx, projA.ID, obsB[0].ID, false); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project GetAnswer err = %v, want ErrNotFound", err)
		}
		if _, err := svc.GetAnswer(ctx, projB.ID, obsSchedA[0].ID, false); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project GetAnswer reverse err = %v, want ErrNotFound", err)
		}
		_, err = svc.GetSources(ctx, projA.ID, aivis.SourcesQueryInput{RunID: &schedRunB.ID})
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeRunNotFound, http.StatusNotFound)
		if _, err := svc.GetSources(ctx, projA.ID, aivis.SourcesQueryInput{PromptID: &promptsB[0].ID}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project GetSources(promptID) err = %v, want ErrNotFound", err)
		}
		_, err = svc.ReEvaluateRun(ctx, projA.ID, schedRunB.ID, nil)
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeRunNotFound, http.StatusNotFound)
		_, err = svc.CreateExport(ctx, projA.ID, aivis.ExportInput{RunID: &schedRunB.ID, Format: "json"})
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeRunNotFound, http.StatusNotFound)
		if _, err := svc.OpenExport(ctx, projA.ID, exportB.ExportID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cross-project OpenExport err = %v, want ErrNotFound", err)
		}
		if _, err := svc.OpenExport(ctx, projA.ID, uuid.Nil); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("OpenExport(uuid.Nil) err = %v, want ErrValidation", err)
		}
	})
}

func TestResultsService_AnswerTruncationSourcesOwnershipAndCompetitorGap(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		exportDir := filepath.Join(t.TempDir(), "exports")
		reg := newLocalTestRegistry(t)
		_, svc := newTestResultsAndConfigServices(t, h, reg, exportDir)

		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Acme SaaS",
			BrandName:       strPtr("Acme"),
			Domain:          strPtr("acme.io"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})

		// Create 26 prompts so we can test 25 answered observations citing one URL (> MaxSourceSupportingObs=20)
		// plus non-answered observations and all 6 competitor_gap cases.
		promptInputs := make([]aivis.Prompt, 0, 28)
		for i := range 28 {
			promptInputs = append(promptInputs, aivis.Prompt{
				Topic: "Discovery",
				Text:  fmt.Sprintf("b2b workflow analytics prompt %02d", i+1),
			})
		}
		tracker, prompts := seedTrackerAndPrompts(t, h, proj.ID,
			[]aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
			promptInputs,
		)

		// Long answer with > 24,000 runes including supplementary-plane rune & accented text.
		longPrefix := "\U0001F50E Acme Caf\u00e9 "
		longBody := strings.Repeat("a", aivis.DefaultAnswerTruncateRunes+1000-utf8.RuneCountInString(longPrefix))
		longAnswer := longPrefix + longBody
		longMarkdown := "# " + longAnswer
		if utf8.RuneCountInString(longAnswer) != aivis.DefaultAnswerTruncateRunes+1000 {
			t.Fatalf("test setup: longAnswer runes = %d", utf8.RuneCountInString(longAnswer))
		}

		noAnsStatus := aivis.OutcomeStatusNoAnswer
		failStatus := aivis.OutcomeStatusFailed

		specs := make([]seededObsSpec, 0, 28)
		// Obs 0: Long answer, target mentioned & cited, competitor also mentioned (NOT competitor gap).
		specs = append(specs, seededObsSpec{
			PromptID:    prompts[0].ID,
			Engine:      aivis.EngineChatGPT,
			RawMarkdown: strPtr(longMarkdown),
			CleanedText: strPtr(longAnswer),
			Sources: []aivis.Source{
				{URL: "https://docs.acme.io/mcp", Domain: "docs.acme.io", Title: strPtr("Acme MCP Docs"), Rank: 1},
				{URL: "https://www.acme.io/pricing", Domain: "www.acme.io", Title: strPtr("Acme Pricing"), Rank: 2},
				{URL: "https://rival.io/compare", Domain: "rival.io", Title: strPtr("Rival Compare"), Rank: 3},
				{URL: "https://acme.io.evil.example/trick", Domain: "acme.io.evil.example", Title: strPtr("Lookalike"), Rank: 4},
				{URL: "https://g2.com/reports/b2b", Domain: "g2.com", Title: strPtr("G2 Report"), Rank: 5},
			},
			Matches: []aivis.Match{
				{
					BrandName:          "Acme",
					BrandDomain:        "acme.io",
					IsTargetBrand:      true,
					Mentioned:          true,
					Cited:              true,
					FirstMentionOffset: intPtr(3),
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 3, End: 7}},
				},
				{
					BrandName:          "Rival",
					BrandDomain:        "rival.io",
					IsTargetBrand:      false,
					Mentioned:          true,
					Cited:              true,
					FirstMentionOffset: intPtr(15),
					HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 15, End: 20}},
				},
			},
		})

		// Obs 1: COMPETITOR GAP #1 — answered, target neither mentioned nor cited, competitor mentioned.
		specs = append(specs, seededObsSpec{
			PromptID:    prompts[1].ID,
			Engine:      aivis.EngineChatGPT,
			RawMarkdown: strPtr("Rival is recommended for workflow analytics."),
			CleanedText: strPtr("Rival is recommended for workflow analytics."),
			Sources: []aivis.Source{
				{URL: "https://docs.acme.io/mcp", Domain: "docs.acme.io", Rank: 1},
				{URL: "https://acme.io/overview", Domain: "acme.io", Rank: 2},
			},
			Matches: []aivis.Match{
				{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false},
				{BrandName: "Rival", BrandDomain: "rival.io", IsTargetBrand: false, Mentioned: true, Cited: false, FirstMentionOffset: intPtr(0)},
			},
		})

		// Obs 2: COMPETITOR GAP #2 — answered, target neither mentioned nor cited, competitor cited only.
		specs = append(specs, seededObsSpec{
			PromptID:    prompts[2].ID,
			Engine:      aivis.EngineGemini,
			RawMarkdown: strPtr("Leading platforms focus on pipeline metrics."),
			CleanedText: strPtr("Leading platforms focus on pipeline metrics."),
			Sources: []aivis.Source{
				{URL: "https://docs.acme.io/mcp", Domain: "docs.acme.io", Rank: 1},
				{URL: "https://www.rival.io/platform", Domain: "www.rival.io", Rank: 2},
			},
			Matches: []aivis.Match{
				{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false},
				{BrandName: "Rival", BrandDomain: "rival.io", IsTargetBrand: false, Mentioned: false, Cited: true},
			},
		})

		// Obs 3: NOT competitor gap — target cited (not mentioned), competitor mentioned.
		specs = append(specs, seededObsSpec{
			PromptID:    prompts[3].ID,
			Engine:      aivis.EngineChatGPT,
			RawMarkdown: strPtr("Rival appears in prose while Acme is cited."),
			CleanedText: strPtr("Rival appears in prose while Acme is cited."),
			Sources:     []aivis.Source{{URL: "https://docs.acme.io/mcp", Domain: "docs.acme.io", Rank: 1}},
			Matches: []aivis.Match{
				{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: true},
				{BrandName: "Rival", BrandDomain: "rival.io", IsTargetBrand: false, Mentioned: true, Cited: false, FirstMentionOffset: intPtr(0)},
			},
		})

		// Obs 4: NOT competitor gap — neither target nor competitor mentioned/cited.
		specs = append(specs, seededObsSpec{
			PromptID:    prompts[4].ID,
			Engine:      aivis.EngineGemini,
			RawMarkdown: strPtr("Generic industry overview with no vendors named."),
			CleanedText: strPtr("Generic industry overview with no vendors named."),
			Sources:     []aivis.Source{{URL: "https://docs.acme.io/mcp", Domain: "docs.acme.io", Rank: 1}},
			Matches: []aivis.Match{
				{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false},
				{BrandName: "Rival", BrandDomain: "rival.io", IsTargetBrand: false, Mentioned: false, Cited: false},
			},
		})

		// Obs 5..24: 20 more answered observations (total 25 answered citing https://docs.acme.io/mcp).
		for i := 5; i < 25; i++ {
			eng := aivis.EngineChatGPT
			if i%2 == 1 {
				eng = aivis.EngineGemini
			}
			specs = append(specs, seededObsSpec{
				PromptID:    prompts[i].ID,
				Engine:      eng,
				RawMarkdown: strPtr("Acme documentation is authoritative."),
				CleanedText: strPtr("Acme documentation is authoritative."),
				Sources:     []aivis.Source{{URL: "https://docs.acme.io/mcp", Domain: "docs.acme.io", Rank: 1}},
				Matches: []aivis.Match{
					{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: true, Cited: true, FirstMentionOffset: intPtr(0)},
				},
			})
		}

		// Obs 25: no_answer (with a stray source to verify non-answered rows are strictly excluded from GetSources).
		specs = append(specs, seededObsSpec{
			PromptID:         prompts[25].ID,
			Engine:           aivis.EngineChatGPT,
			CollectionStatus: aivis.CollectionStatusCompleted,
			OutcomeStatus:    &noAnsStatus,
			Sources:          []aivis.Source{{URL: "https://no-answer-should-ignore.example/x", Domain: "no-answer-should-ignore.example", Rank: 1}},
		})

		// Obs 26: failed (with a stray source to verify failed rows are strictly excluded from GetSources).
		specs = append(specs, seededObsSpec{
			PromptID:         prompts[26].ID,
			Engine:           aivis.EngineGemini,
			CollectionStatus: aivis.CollectionStatusFailed,
			OutcomeStatus:    &failStatus,
			ErrorCode:        strPtr("UPSTREAM_50000"),
			ErrorMessage:     strPtr("upstream timeout"),
			Sources:          []aivis.Source{{URL: "https://failed-should-ignore.example/y", Domain: "failed-should-ignore.example", Rank: 1}},
		})

		run, obs := seedRunWithEvidence(t, h, proj.ID, tracker.ID,
			aivis.RunTriggerScheduled, aivis.RunStatusPartial, h.clock.Now().UTC().Add(-time.Hour),
			[]aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
			specs,
		)

		// 1. Answer truncation at 24,000 runes (full=false) vs full text (full=true).
		ansTrunc, err := svc.GetAnswer(ctx, proj.ID, obs[0].ID, false)
		if err != nil {
			t.Fatalf("GetAnswer(full=false): %v", err)
		}
		if !ansTrunc.Truncated {
			t.Fatalf("GetAnswer(full=false) Truncated = false, want true")
		}
		if ansTrunc.AnswerText == nil || utf8.RuneCountInString(*ansTrunc.AnswerText) != aivis.DefaultAnswerTruncateRunes {
			t.Fatalf("truncated AnswerText runes = %d, want %d", utf8.RuneCountInString(*ansTrunc.AnswerText), aivis.DefaultAnswerTruncateRunes)
		}
		if ansTrunc.AnswerMarkdown == nil || utf8.RuneCountInString(*ansTrunc.AnswerMarkdown) != aivis.DefaultAnswerTruncateRunes {
			t.Fatalf("truncated AnswerMarkdown runes = %d, want %d", utf8.RuneCountInString(*ansTrunc.AnswerMarkdown), aivis.DefaultAnswerTruncateRunes)
		}
		if ansTrunc.RequestedLocationCode != 2840 || ansTrunc.RequestedLanguageCode != "en" {
			t.Fatalf("requested locale = %d/%q, want 2840/en", ansTrunc.RequestedLocationCode, ansTrunc.RequestedLanguageCode)
		}
		if len(ansTrunc.Sources) != 5 || len(ansTrunc.Mentions) != 2 {
			t.Fatalf("sources=%d mentions=%d, want 5/2", len(ansTrunc.Sources), len(ansTrunc.Mentions))
		}

		ansFull, err := svc.GetAnswer(ctx, proj.ID, obs[0].ID, true)
		if err != nil {
			t.Fatalf("GetAnswer(full=true): %v", err)
		}
		if ansFull.Truncated {
			t.Fatalf("GetAnswer(full=true) Truncated = true, want false")
		}
		if ansFull.AnswerText == nil || *ansFull.AnswerText != longAnswer {
			t.Fatalf("full AnswerText mismatch (len=%d, want %d)", len(*ansFull.AnswerText), len(longAnswer))
		}
		if ansFull.AnswerMarkdown == nil || *ansFull.AnswerMarkdown != longMarkdown {
			t.Fatalf("full AnswerMarkdown mismatch")
		}

		ansShort, err := svc.GetAnswer(ctx, proj.ID, obs[1].ID, false)
		if err != nil {
			t.Fatalf("GetAnswer(short): %v", err)
		}
		if ansShort.Truncated {
			t.Fatalf("short answer Truncated = true, want false")
		}

		// no_answer observation returns nil AnswerText/AnswerMarkdown and Truncated=false.
		ansNoAns, err := svc.GetAnswer(ctx, proj.ID, obs[25].ID, false)
		if err != nil {
			t.Fatalf("GetAnswer(no_answer): %v", err)
		}
		if ansNoAns.AnswerText != nil || ansNoAns.AnswerMarkdown != nil || ansNoAns.Truncated {
			t.Fatalf("no_answer GetAnswer unexpected: text=%v md=%v truncated=%v", ansNoAns.AnswerText, ansNoAns.AnswerMarkdown, ansNoAns.Truncated)
		}
		if ansNoAns.Observation.Status != aivis.OutcomeStatusNoAnswer {
			t.Fatalf("no_answer status = %q, want no_answer", ansNoAns.Observation.Status)
		}

		// 2. GetSources: group_by = url | domain, ownership = all | own | competitor | other,
		// answered-only aggregation, and MaxSourceSupportingObs = 20 cap.
		srcURLAll, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{
			RunID:     &run.ID,
			GroupBy:   "url",
			Ownership: "all",
			Limit:     50,
		})
		if err != nil {
			t.Fatalf("GetSources(url, all): %v", err)
		}
		if srcURLAll.GroupBy != "url" {
			t.Fatalf("GroupBy = %q, want url", srcURLAll.GroupBy)
		}
		if srcURLAll.Coverage.Expected != 27 || srcURLAll.Coverage.Answered != 25 || srcURLAll.Coverage.NoAnswer != 1 || srcURLAll.Coverage.Failed != 1 {
			t.Fatalf("unexpected GetSources coverage: %+v", srcURLAll.Coverage)
		}
		// Must exclude no_answer and failed sources!
		for _, row := range srcURLAll.Rows {
			if strings.Contains(row.Domain, "should-ignore.example") {
				t.Fatalf("GetSources included non-answered observation source: %+v", row)
			}
		}
		if len(srcURLAll.Rows) == 0 || srcURLAll.Rows[0].URL == nil || *srcURLAll.Rows[0].URL != "https://docs.acme.io/mcp" {
			t.Fatalf("top cited URL row = %+v, want https://docs.acme.io/mcp", srcURLAll.Rows)
		}
		topRow := srcURLAll.Rows[0]
		if topRow.AnswerCount != 25 || topRow.Citations != 25 || topRow.Ownership != "own" {
			t.Fatalf("topRow counts/ownership = %+v, want answer_count=25 citations=25 ownership=own", topRow)
		}
		if len(topRow.SupportingObservationIDs) != aivis.MaxSourceSupportingObs {
			t.Fatalf("len(SupportingObservationIDs) = %d, want cap %d", len(topRow.SupportingObservationIDs), aivis.MaxSourceSupportingObs)
		}

		// group_by = domain collapses www.acme.io + acme.io -> acme.io (2 citations, 2 URLs, ownership=own),
		// keeps docs.acme.io (own), collapses www.rival.io + rival.io -> rival.io (competitor),
		// and classifies acme.io.evil.example & g2.com as "other".
		srcDomOwn, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{
			RunID:     &run.ID,
			GroupBy:   "domain",
			Ownership: "own",
		})
		if err != nil {
			t.Fatalf("GetSources(domain, own): %v", err)
		}
		if srcDomOwn.TotalCount != 2 {
			t.Fatalf("own domains total = %d (%+v), want 2 (docs.acme.io, acme.io)", srcDomOwn.TotalCount, srcDomOwn.Rows)
		}
		domSet := map[string]aivis.AggregatedSourceRow{}
		for _, r := range srcDomOwn.Rows {
			if r.URL != nil {
				t.Fatalf("group_by=domain should have nil URL, got %q", *r.URL)
			}
			domSet[r.Domain] = r
		}
		if domSet["acme.io"].URLCount != 2 || domSet["acme.io"].Citations != 2 || domSet["acme.io"].Ownership != "own" {
			t.Fatalf("acme.io domain agg = %+v, want url_count=2 citations=2 ownership=own", domSet["acme.io"])
		}

		srcDomComp, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{
			RunID:     &run.ID,
			GroupBy:   "domain",
			Ownership: "competitor",
		})
		if err != nil {
			t.Fatalf("GetSources(domain, competitor): %v", err)
		}
		if srcDomComp.TotalCount != 1 || srcDomComp.Rows[0].Domain != "rival.io" || srcDomComp.Rows[0].URLCount != 2 {
			t.Fatalf("competitor domains = %+v, want 1 row for rival.io with url_count=2", srcDomComp.Rows)
		}

		srcDomOther, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{
			RunID:     &run.ID,
			GroupBy:   "domain",
			Ownership: "other",
		})
		if err != nil {
			t.Fatalf("GetSources(domain, other): %v", err)
		}
		otherDoms := make([]string, 0, len(srcDomOther.Rows))
		for _, r := range srcDomOther.Rows {
			otherDoms = append(otherDoms, r.Domain)
		}
		sort.Strings(otherDoms)
		if !slices.Equal(otherDoms, []string{"acme.io.evil.example", "g2.com"}) {
			t.Fatalf("other domains = %v, want [acme.io.evil.example g2.com]", otherDoms)
		}

		// Pagination on GetSources (cursor + limit + truncated).
		srcPage1, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{
			RunID:     &run.ID,
			GroupBy:   "domain",
			Ownership: "own",
			Limit:     1,
		})
		if err != nil {
			t.Fatalf("GetSources(page1): %v", err)
		}
		if len(srcPage1.Rows) != 1 || srcPage1.TotalCount != 2 || !srcPage1.Truncated || srcPage1.NextCursor == nil || *srcPage1.NextCursor != "1" {
			t.Fatalf("GetSources page1 unexpected: len=%d total=%d truncated=%v next=%v", len(srcPage1.Rows), srcPage1.TotalCount, srcPage1.Truncated, srcPage1.NextCursor)
		}
		srcPage2, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{
			RunID:     &run.ID,
			GroupBy:   "domain",
			Ownership: "own",
			Limit:     1,
			Cursor:    *srcPage1.NextCursor,
		})
		if err != nil {
			t.Fatalf("GetSources(page2): %v", err)
		}
		if len(srcPage2.Rows) != 1 || srcPage2.Truncated || srcPage2.NextCursor != nil || srcPage2.Rows[0].Domain == srcPage1.Rows[0].Domain {
			t.Fatalf("GetSources page2 unexpected: %+v", srcPage2)
		}

		// Invalid group_by & ownership -> ErrValidation.
		if _, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{GroupBy: "host"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("invalid group_by err = %v, want ErrValidation", err)
		}
		if _, err := svc.GetSources(ctx, proj.ID, aivis.SourcesQueryInput{Ownership: "external"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("invalid ownership err = %v, want ErrValidation", err)
		}

		// 3. competitor_gap = true returns ONLY obs[1] (competitor mentioned) and obs[2] (competitor cited).
		gapRes, err := svc.GetResults(ctx, proj.ID, aivis.ResultsQueryInput{
			RunID:         &run.ID,
			CompetitorGap: true,
			Limit:         50,
		})
		if err != nil {
			t.Fatalf("GetResults(competitor_gap=true): %v", err)
		}
		if gapRes.TotalCount != 2 || len(gapRes.Rows) != 2 {
			t.Fatalf("competitor_gap rows = %d (total %d), want 2", len(gapRes.Rows), gapRes.TotalCount)
		}
		gotGapIDs := []uuid.UUID{gapRes.Rows[0].ID, gapRes.Rows[1].ID}
		if !slices.Contains(gotGapIDs, obs[1].ID) || !slices.Contains(gotGapIDs, obs[2].ID) {
			t.Fatalf("competitor_gap IDs = %v, want {%s, %s}", gotGapIDs, obs[1].ID, obs[2].ID)
		}
		for _, row := range gapRes.Rows {
			if row.Status != aivis.OutcomeStatusAnswered {
				t.Fatalf("competitor_gap returned non-answered row %s (%s)", row.ID, row.Status)
			}
			if row.TargetMentioned || row.TargetCited {
				t.Fatalf("competitor_gap returned row where target was hit: %+v", row)
			}
		}

		// 4. GetTrend validation & happy path.
		trendRes, err := svc.GetTrend(ctx, proj.ID, 7, "neutral")
		if err != nil {
			t.Fatalf("GetTrend(7, neutral): %v", err)
		}
		if trendRes.Days != 7 || trendRes.Comparison != aivis.ComparisonNoPrevious {
			t.Fatalf("GetTrend unexpected: days=%d comparison=%q", trendRes.Days, trendRes.Comparison)
		}
		if _, err := svc.GetTrend(ctx, proj.ID, 14, "neutral"); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetTrend(days=14) err = %v, want ErrValidation", err)
		}
		if _, err := svc.GetTrend(ctx, proj.ID, 7, "invalid"); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetTrend(branded=invalid) err = %v, want ErrValidation", err)
		}
	})
}

func TestResultsService_ReEvaluateRunZeroDataForSEOCalls(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		exportDir := filepath.Join(t.TempDir(), "exports")
		dfs := &fakeDataForSEOAIClient{configured: true}

		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "OldAcme Corp",
			BrandName:       strPtr("OldAcme"),
			Domain:          strPtr("oldacme.io"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		tracker, prompts := seedTrackerAndPrompts(t, h, proj.ID,
			[]aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
			[]aivis.Prompt{
				{Topic: "GEO", Text: "best enterprise geo platform"},
				{Topic: "GEO", Text: "ai citation analytics"},
			},
		)

		noAns := aivis.OutcomeStatusNoAnswer
		run, obs := seedRunWithEvidence(t, h, proj.ID, tracker.ID,
			aivis.RunTriggerScheduled, aivis.RunStatusCompleted, h.clock.Now().UTC().Add(-time.Hour),
			[]aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
			[]seededObsSpec{
				{
					PromptID:    prompts[0].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr("OldAcme and NewBrand lead the market."),
					CleanedText: strPtr("OldAcme and NewBrand lead the market."),
					Sources:     []aivis.Source{{URL: "https://oldacme.io/geo", Domain: "oldacme.io", Rank: 1}},
					Matches: []aivis.Match{
						{BrandName: "OldAcme", BrandDomain: "oldacme.io", IsTargetBrand: true, Mentioned: true, Cited: true, FirstMentionOffset: intPtr(0)},
						{BrandName: "OldRival", BrandDomain: "oldrival.io", IsTargetBrand: false, Mentioned: false, Cited: false},
					},
				},
				{
					PromptID:         prompts[1].ID,
					Engine:           aivis.EngineGemini,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    &noAns,
				},
			},
		)

		// Rename the project AFTER the run completed to verify ReEvaluateRun uses stored point-in-time snapshot when explicitBrandSpecs is nil.
		if _, err := h.projSvc.Update(ctx, proj.ID, projects.ProjectUpdate{
			Name:      strPtr("RenamedCorp"),
			BrandName: projects.OptionalStringValue("RenamedCorp"),
			Domain:    projects.OptionalStringValue("renamed.io"),
		}); err != nil {
			t.Fatalf("Update project: %v", err)
		}

		// Loopback remote evaluator & semantic processor server using the canonical capability envelope.
		var (
			evalStatusCode atomic.Int32
			evalCalls      atomic.Int32
			semCalls       atomic.Int32
			mu             sync.Mutex
			lastBrandSpecs []domain.AIVisibilityBrandSpec
		)
		evalStatusCode.Store(http.StatusOK)

		remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var env struct {
				RequestID  string          `json:"request_id"`
				Capability string          `json:"capability"`
				Payload    json.RawMessage `json:"payload"`
			}
			if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			switch env.Capability {
			case domain.CapAIVisibilityEvaluator:
				evalCalls.Add(1)
				if code := int(evalStatusCode.Load()); code != http.StatusOK {
					w.WriteHeader(code)
					_, _ = w.Write([]byte(`{"error":"remote evaluator outage"}`))
					return
				}
				var payload domain.AIVisibilityEvaluatePayload
				if err := json.Unmarshal(env.Payload, &payload); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				lastBrandSpecs = slices.Clone(payload.BrandSpecs)
				mu.Unlock()

				matches := make([]domain.AIVisibilityMatch, 0, len(payload.BrandSpecs))
				for _, spec := range payload.BrandSpecs {
					isTarget := spec.IsTarget
					mentioned := strings.Contains(strings.ToLower(payload.Observations[0].Response), strings.ToLower(spec.Name))
					cited := false
					for _, c := range payload.Observations[0].Citations {
						if aivis.OwnedDomain(c, spec.Domain) {
							cited = true
						}
					}
					var off *int
					var spans []domain.AIVisibilityTextSpan
					if mentioned {
						idx := strings.Index(strings.ToLower(payload.Observations[0].Response), strings.ToLower(spec.Name))
						off = &idx
						spans = []domain.AIVisibilityTextSpan{{Start: idx, End: idx + len(spec.Name)}}
					}
					matches = append(matches, domain.AIVisibilityMatch{
						Brand:              spec.Name,
						BrandDomain:        spec.Domain,
						IsTargetBrand:      &isTarget,
						Mentioned:          mentioned,
						Cited:              cited,
						MatchSource:        aivis.DeriveMatchSource(mentioned, cited),
						FirstMentionOffset: off,
						Spans:              spans,
						Sentiment:          "positive",
						Score:              0.92,
						ObservationID:      payload.Observations[0].ObservationID,
					})
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"request_id":     env.RequestID,
					"status":         domain.StatusOK,
					"schema_version": domain.SchemaVersionV1,
					"result":         domain.AIVisibilityEvaluateResult{Matches: matches},
					"meta": map[string]any{
						"provider_version": "remote-eval-v2",
						"latency_ms":       12,
					},
					"error": nil,
				})

			case domain.CapContentSemanticProcessor:
				semCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"request_id":     env.RequestID,
					"status":         domain.StatusOK,
					"schema_version": domain.SchemaVersionV1,
					"result":         domain.SemanticProcessResult{Keywords: []string{"b2b-geo", "citation-share"}},
					"meta": map[string]any{
						"provider_version": "remote-sem-v1",
						"latency_ms":       5,
					},
					"error": nil,
				})

			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(remoteSrv.Close)

		buildRegistry := func(fallbackPolicy string, withSemantic bool) *provider.Registry {
			t.Helper()
			caps := map[string]config.CapabilitySlotConfig{
				domain.CapAIVisibilityEvaluator: {Mode: config.ModeRemoteAPI},
			}
			if withSemantic {
				caps[domain.CapContentSemanticProcessor] = config.CapabilitySlotConfig{Mode: config.ModeRemoteAPI}
			}
			cfg := config.APISwapConfig{
				BaseURL:        remoteSrv.URL,
				APIKey:         "test-remote-key",
				TimeoutMS:      5000,
				FallbackPolicy: fallbackPolicy,
				Capabilities:   caps,
			}
			reg, err := provider.NewRegistry(
				cfg,
				provider.LocalImplementations{AIVisibilityEvaluator: aivis.NewLocalEvaluator()},
				provider.WithNetGuardClient(netguard.NewTestClientAllowLoopback()),
			)
			if err != nil {
				t.Fatalf("NewRegistry(%s): %v", fallbackPolicy, err)
			}
			return reg
		}

		// 1. Remote API replay using stored point-in-time brand snapshot (nil explicitBrandSpecs) + semantic enrichment.
		regRemote := buildRegistry(config.FallbackPolicyFailClosed, true)
		_, svcRemote := newTestResultsAndConfigServices(t, h, regRemote, exportDir)

		reResp, err := svcRemote.ReEvaluateRun(ctx, proj.ID, run.ID, nil)
		if err != nil {
			t.Fatalf("ReEvaluateRun(remote snapshot): %v", err)
		}
		if dfs.calls.Load() != 0 {
			t.Fatalf("DataForSEO calls = %d, want 0", dfs.calls.Load())
		}
		if evalCalls.Load() != 1 {
			t.Fatalf("remote evaluator calls = %d, want 1 (only answered obs)", evalCalls.Load())
		}
		if semCalls.Load() != 1 {
			t.Fatalf("remote semantic calls = %d, want 1", semCalls.Load())
		}
		if reResp.EvaluatedObservations != 1 {
			t.Fatalf("EvaluatedObservations = %d, want 1", reResp.EvaluatedObservations)
		}
		if reResp.Run.EvaluatorMode != config.ModeRemoteAPI || reResp.Run.EvaluatorDegraded {
			t.Fatalf("Run evaluator meta = %q / degraded=%v, want remote_api/false", reResp.Run.EvaluatorMode, reResp.Run.EvaluatorDegraded)
		}
		if reResp.Meta.EvaluatorMode != config.ModeRemoteAPI || reResp.Meta.ProviderVersion != "remote-eval-v2" || reResp.Meta.Degraded {
			t.Fatalf("ReEvaluateResponse.Meta = %+v, want remote_api/remote-eval-v2/false", reResp.Meta)
		}
		mu.Lock()
		gotSnapshot := slices.Clone(lastBrandSpecs)
		mu.Unlock()
		if len(gotSnapshot) != 2 || gotSnapshot[0].Domain != "oldacme.io" || gotSnapshot[0].Name != "OldAcme" || !gotSnapshot[0].IsTarget {
			t.Fatalf("remote evaluator did not receive stored point-in-time snapshot: %+v", gotSnapshot)
		}

		detailAfter, err := h.aivisRepo.GetObservationDetail(ctx, proj.ID, obs[0].ID)
		if err != nil {
			t.Fatalf("GetObservationDetail: %v", err)
		}
		if len(detailAfter.Matches) != 2 || detailAfter.Matches[0].Sentiment == nil || *detailAfter.Matches[0].Sentiment != "positive" || detailAfter.Matches[0].Score == nil || *detailAfter.Matches[0].Score != 0.92 {
			t.Fatalf("persisted matches missing remote sentiment/score: %+v", detailAfter.Matches)
		}
		if !strings.Contains(string(detailAfter.Observation.RawMetadataJSON), "b2b-geo") {
			t.Fatalf("raw_metadata_json missing semantic keywords: %s", string(detailAfter.Observation.RawMetadataJSON))
		}

		// 2. Explicit brand_specs overrides stored snapshot.
		explicitSpecs := []domain.AIVisibilityBrandSpec{
			{Name: "NewBrand", Domain: "newbrand.io", IsTarget: true},
		}
		reExplicit, err := svcRemote.ReEvaluateRun(ctx, proj.ID, run.ID, explicitSpecs)
		if err != nil {
			t.Fatalf("ReEvaluateRun(explicit): %v", err)
		}
		if reExplicit.EvaluatedObservations != 1 {
			t.Fatalf("explicit EvaluatedObservations = %d, want 1", reExplicit.EvaluatedObservations)
		}
		detailExplicit, err := h.aivisRepo.GetObservationDetail(ctx, proj.ID, obs[0].ID)
		if err != nil {
			t.Fatalf("GetObservationDetail(explicit): %v", err)
		}
		if len(detailExplicit.Matches) != 1 || detailExplicit.Matches[0].BrandDomain != "newbrand.io" || !detailExplicit.Matches[0].Mentioned {
			t.Fatalf("explicit brand_specs not persisted: %+v", detailExplicit.Matches)
		}

		// Invalid explicit brand_specs (blank domain / two targets) -> ErrValidation.
		if _, err := svcRemote.ReEvaluateRun(ctx, proj.ID, run.ID, []domain.AIVisibilityBrandSpec{{Name: "Bad", Domain: ""}}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("blank domain brand_spec err = %v, want ErrValidation", err)
		}
		if _, err := svcRemote.ReEvaluateRun(ctx, proj.ID, run.ID, []domain.AIVisibilityBrandSpec{
			{Name: "A", Domain: "a.io", IsTarget: true},
			{Name: "B", Domain: "b.io", IsTarget: true},
		}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("multiple target brand_specs err = %v, want ErrValidation", err)
		}

		// 3. Remote 500 under fail_closed -> CodeEvaluatorUnavailable and DB remains untouched!
		evalStatusCode.Store(http.StatusInternalServerError)
		_, err = svcRemote.ReEvaluateRun(ctx, proj.ID, run.ID, nil)
		assertAiVisErrorCode(t, err, domain.ErrRemoteUnavailable, aivis.CodeEvaluatorUnavailable, 0)

		runAfterFail, err := h.aivisRepo.GetRun(ctx, proj.ID, run.ID)
		if err != nil {
			t.Fatalf("GetRun after fail_closed: %v", err)
		}
		if runAfterFail.EvaluatorDegraded {
			t.Fatalf("fail_closed must not mark run degraded")
		}

		// 4. Remote 500 under fallback_local -> succeeds locally, sets evaluator_degraded = true!
		regFallback := buildRegistry(config.FallbackPolicyFallbackLocal, false)
		_, svcFallback := newTestResultsAndConfigServices(t, h, regFallback, exportDir)

		reDegraded, err := svcFallback.ReEvaluateRun(ctx, proj.ID, run.ID, nil)
		if err != nil {
			t.Fatalf("ReEvaluateRun(fallback_local): %v", err)
		}
		if !reDegraded.Run.EvaluatorDegraded || !reDegraded.Meta.Degraded {
			t.Fatalf("fallback_local must set degraded=true, got run=%v meta=%+v", reDegraded.Run.EvaluatorDegraded, reDegraded.Meta)
		}
		if reDegraded.Run.EvaluatorMode != config.ModeRemoteAPI {
			t.Fatalf("fallback_local run evaluator_mode = %q, want remote_api", reDegraded.Run.EvaluatorMode)
		}

		// Subsequent GetResults & GetAnswer propagate Meta.Degraded == true from ai_runs.evaluator_degraded.
		resDeg, err := svcFallback.GetResults(ctx, proj.ID, aivis.ResultsQueryInput{RunID: &run.ID})
		if err != nil {
			t.Fatalf("GetResults(degraded): %v", err)
		}
		if !resDeg.Meta.Degraded {
			t.Fatalf("GetResults Meta.Degraded = false, want true")
		}
		ansDeg, err := svcFallback.GetAnswer(ctx, proj.ID, obs[0].ID, false)
		if err != nil {
			t.Fatalf("GetAnswer(degraded): %v", err)
		}
		if !ansDeg.Meta.Degraded {
			t.Fatalf("GetAnswer Meta.Degraded = false, want true")
		}
		// 5. ReEvaluateRun rejects an active (running) run with CodeRunInProgress (409).
		runningRun, _ := seedRunWithEvidence(t, h, proj.ID, tracker.ID,
			aivis.RunTriggerManual, aivis.RunStatusRunning, h.clock.Now().UTC(),
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{{
				PromptID:         prompts[0].ID,
				Engine:           aivis.EngineChatGPT,
				CollectionStatus: aivis.CollectionStatusPending,
			}},
		)
		_, err = svcFallback.ReEvaluateRun(ctx, proj.ID, runningRun.ID, nil)
		inProgErr := assertAiVisErrorCode(t, err, domain.ErrConflict, aivis.CodeRunInProgress, http.StatusConflict)
		if inProgErr.RunID == nil || *inProgErr.RunID != runningRun.ID {
			t.Fatalf("RUN_IN_PROGRESS RunID = %v, want %s", inProgErr.RunID, runningRun.ID)
		}

		if dfs.calls.Load() != 0 {
			t.Fatalf("DataForSEO calls = %d, want 0", dfs.calls.Load())
		}
	})
}

func TestResultsService_ExportCSVFormulaAndExpiry(t *testing.T) {
	openDualBackends(t, func(t *testing.T, h *dualBackendHarness) {
		ctx := context.Background()
		exportDir := filepath.Join(t.TempDir(), "exports")
		reg := newLocalTestRegistry(t)
		_, svc := newTestResultsAndConfigServices(t, h, reg, exportDir)

		proj := h.createProject(t, projects.CreateProjectInput{
			Name:            "Acme Corp",
			BrandName:       strPtr("Acme"),
			Domain:          strPtr("acme.io"),
			DefaultCountry:  strPtr("US"),
			DefaultLanguage: strPtr("en"),
		})
		tracker, prompts := seedTrackerAndPrompts(t, h, proj.ID,
			[]aivis.Engine{aivis.EngineChatGPT},
			[]aivis.Prompt{
				{Topic: "Security", Text: "  =CMD()"},
				{Topic: "Security", Text: "+1 enterprise saas"},
				{Topic: "Security", Text: "-2 legacy comparison"},
				{Topic: "Security", Text: "@SUM(A1:A2) analytics"},
			},
		)

		// 1. Reject include_history = true with CodeExportScope (400).
		_, err := svc.CreateExport(ctx, proj.ID, aivis.ExportInput{IncludeHistory: true, Format: "json"})
		assertAiVisErrorCode(t, err, domain.ErrValidation, aivis.CodeExportScope, http.StatusBadRequest)

		// 2. Reject missing scheduled/baseline run with CodeNoResults (404), even if a manual run exists.
		t0 := h.clock.Now().UTC()
		_, _ = seedRunWithEvidence(t, h, proj.ID, tracker.ID,
			aivis.RunTriggerManual, aivis.RunStatusCompleted, t0.Add(-30*time.Minute),
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{{
				PromptID:    prompts[0].ID,
				Engine:      aivis.EngineChatGPT,
				RawMarkdown: strPtr("manual only"),
				CleanedText: strPtr("manual only"),
			}},
		)
		_, err = svc.CreateExport(ctx, proj.ID, aivis.ExportInput{Format: "csv"})
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeNoResults, http.StatusNotFound)

		// Invalid format -> ErrValidation.
		if _, err := svc.CreateExport(ctx, proj.ID, aivis.ExportInput{Format: "xlsx"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("invalid export format err = %v, want ErrValidation", err)
		}

		// Seed scheduled run with formula payloads in prompt & answer plus multi-mention & multi-URL rows.
		collectedAt := t0.Add(-10 * time.Minute)
		schedRun, _ := seedRunWithEvidence(t, h, proj.ID, tracker.ID,
			aivis.RunTriggerScheduled, aivis.RunStatusCompleted, t0.Add(-15*time.Minute),
			[]aivis.Engine{aivis.EngineChatGPT},
			[]seededObsSpec{
				{
					PromptID:    prompts[0].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr("  =CMD()"),
					CleanedText: strPtr("  =CMD()"),
					CollectedAt: &collectedAt,
					Sources: []aivis.Source{
						{URL: "https://acme.io/security", Domain: "acme.io", Title: strPtr("Acme Sec"), Rank: 1},
						{URL: "https://rival.io/sec", Domain: "rival.io", Title: strPtr("Rival Sec"), Rank: 2},
					},
					Matches: []aivis.Match{
						{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: true, Cited: true, FirstMentionOffset: intPtr(0)},
						{BrandName: "Rival", BrandDomain: "rival.io", IsTargetBrand: false, Mentioned: true, Cited: true, FirstMentionOffset: intPtr(4)},
					},
				},
				{
					PromptID:    prompts[1].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr("+1"),
					CleanedText: strPtr("+1"),
					CollectedAt: &collectedAt,
					Matches:     []aivis.Match{{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false}},
				},
				{
					PromptID:    prompts[2].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr("-2"),
					CleanedText: strPtr("-2"),
					CollectedAt: &collectedAt,
					Matches:     []aivis.Match{{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false}},
				},
				{
					PromptID:    prompts[3].ID,
					Engine:      aivis.EngineChatGPT,
					RawMarkdown: strPtr("@SUM"),
					CleanedText: strPtr("@SUM"),
					CollectedAt: &collectedAt,
					Matches:     []aivis.Match{{BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: false}},
				},
			},
		)

		// 3. JSON export envelope verification.
		jsonMeta, err := svc.CreateExport(ctx, proj.ID, aivis.ExportInput{Format: "json"})
		if err != nil {
			t.Fatalf("CreateExport(json): %v", err)
		}
		wantURL := fmt.Sprintf("/api/v1/projects/%s/ai-visibility/exports/%s", proj.ID, jsonMeta.ExportID)
		if jsonMeta.DownloadURL != wantURL || jsonMeta.Format != "json" || jsonMeta.RowCount != 4 {
			t.Fatalf("jsonMeta = %+v, want url=%s format=json rows=4", jsonMeta, wantURL)
		}
		if !jsonMeta.ExpiresAt.Equal(t0.Add(aivis.ExportTTL)) {
			t.Fatalf("jsonMeta.ExpiresAt = %v, want %v", jsonMeta.ExpiresAt, t0.Add(aivis.ExportTTL))
		}

		// Verify file mode 0600 and project dir mode 0700.
		if info, statErr := os.Stat(jsonMeta.FilePath); statErr != nil {
			t.Fatalf("stat json export: %v", statErr)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("json export file mode = %04o, want 0600", info.Mode().Perm())
		}
		projDir := filepath.Dir(jsonMeta.FilePath)
		if info, statErr := os.Stat(projDir); statErr != nil {
			t.Fatalf("stat project export dir: %v", statErr)
		} else if info.Mode().Perm() != 0o700 {
			t.Fatalf("export project dir mode = %04o, want 0700", info.Mode().Perm())
		}

		jsonFile, err := svc.OpenExport(ctx, proj.ID, jsonMeta.ExportID)
		if err != nil {
			t.Fatalf("OpenExport(json): %v", err)
		}
		jsonRaw, err := io.ReadAll(jsonFile.Reader)
		_ = jsonFile.Close()
		if err != nil {
			t.Fatalf("read json export: %v", err)
		}

		var jsonEnvelope map[string]json.RawMessage
		if err := json.Unmarshal(jsonRaw, &jsonEnvelope); err != nil {
			t.Fatalf("unmarshal json export: %v", err)
		}
		keys := make([]string, 0, len(jsonEnvelope))
		for k := range jsonEnvelope {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		wantKeys := []string{"answers", "coverage", "exportedAt", "projectId", "run"}
		if !slices.Equal(keys, wantKeys) {
			t.Fatalf("JSON export top-level keys = %v, want %v", keys, wantKeys)
		}
		var exportedAtStr, exportedProjID string
		_ = json.Unmarshal(jsonEnvelope["exportedAt"], &exportedAtStr)
		_ = json.Unmarshal(jsonEnvelope["projectId"], &exportedProjID)
		if _, err := time.Parse(time.RFC3339, exportedAtStr); err != nil {
			t.Fatalf("exportedAt %q is not RFC3339: %v", exportedAtStr, err)
		}
		if exportedProjID != proj.ID.String() {
			t.Fatalf("projectId = %q, want %q", exportedProjID, proj.ID.String())
		}

		// 4. CSV export verification: exact 9 double-quoted headers, "; "-joined mentions/URLs,
		// CRLF separators, OWASP formula neutralization, 0600/0700 permissions.
		csvMeta, err := svc.CreateExport(ctx, proj.ID, aivis.ExportInput{Format: "csv"})
		if err != nil {
			t.Fatalf("CreateExport(csv): %v", err)
		}
		if info, statErr := os.Stat(csvMeta.FilePath); statErr != nil {
			t.Fatalf("stat csv export: %v", statErr)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("csv export file mode = %04o, want 0600", info.Mode().Perm())
		}

		csvFile, err := svc.OpenExport(ctx, proj.ID, csvMeta.ExportID)
		if err != nil {
			t.Fatalf("OpenExport(csv): %v", err)
		}
		csvRaw, err := io.ReadAll(csvFile.Reader)
		_ = csvFile.Close()
		if err != nil {
			t.Fatalf("read csv export: %v", err)
		}

		wantHeaderLine := `"run_id","observation_id","prompt","engine","status","collected_at","brand_mentions","citation_urls","answer"` + "\r\n"
		if !bytes.HasPrefix(csvRaw, []byte(wantHeaderLine)) {
			t.Fatalf("CSV header mismatch:\ngot:  %q\nwant prefix: %q", string(csvRaw[:min(len(csvRaw), 180)]), wantHeaderLine)
		}
		// Every line break must be CRLF (\r\n), no bare LF.
		if bytes.Contains(bytes.ReplaceAll(csvRaw, []byte("\r\n"), nil), []byte("\n")) {
			t.Fatalf("CSV contains bare LF without CRLF")
		}

		records, err := csv.NewReader(bytes.NewReader(csvRaw)).ReadAll()
		if err != nil {
			t.Fatalf("parse CSV export: %v", err)
		}
		if len(records) != 5 {
			t.Fatalf("CSV record count = %d (header + 4 rows), want 5", len(records))
		}

		// Map rows by neutralized answer cell to assert every formula & joined column cleanly.
		byAnswer := make(map[string][]string, 4)
		for _, rec := range records[1:] {
			if len(rec) != 9 {
				t.Fatalf("CSV row has %d columns, want 9: %v", len(rec), rec)
			}
			if rec[0] != schedRun.ID.String() {
				t.Fatalf("CSV run_id = %q, want %q", rec[0], schedRun.ID.String())
			}
			byAnswer[rec[8]] = rec
		}

		cmdRow, ok := byAnswer["'  =CMD()"]
		if !ok {
			t.Fatalf("missing neutralized '  =CMD() row; got answers: %v", byAnswer)
		}
		if cmdRow[2] != "'  =CMD()" {
			t.Fatalf("prompt cell = %q, want %q", cmdRow[2], "'  =CMD()")
		}
		if cmdRow[6] != "Acme; Rival" {
			t.Fatalf("brand_mentions cell = %q, want %q", cmdRow[6], "Acme; Rival")
		}
		if cmdRow[7] != "https://acme.io/security; https://rival.io/sec" {
			t.Fatalf("citation_urls cell = %q, want %q", cmdRow[7], "https://acme.io/security; https://rival.io/sec")
		}
		for _, wantAns := range []string{"'+1", "'-2", "'@SUM"} {
			if _, exists := byAnswer[wantAns]; !exists {
				t.Fatalf("missing neutralized formula answer %q in CSV", wantAns)
			}
		}

		// 5. Expiry (> 1h -> CodeExportExpired 410) and > 24h sweep (-> ErrNotFound 404).
		h.clock.Advance(59 * time.Minute)
		stillValid, err := svc.OpenExport(ctx, proj.ID, csvMeta.ExportID)
		if err != nil {
			t.Fatalf("OpenExport at 59m: %v", err)
		}
		_ = stillValid.Close()

		h.clock.Advance(2 * time.Minute) // now t0 + 61m (> 1h, <= 24h)

		// Creating a sibling export after 1h must opportunistically delete older expired (>1h)
		// payload files from disk while preserving their sidecar for 410 EXPORT_EXPIRED until 24h.
		siblingMeta, err := svc.CreateExport(ctx, proj.ID, aivis.ExportInput{Format: "json"})
		if err != nil {
			t.Fatalf("CreateExport(sibling at 61m): %v", err)
		}
		if _, statErr := os.Stat(jsonMeta.FilePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("opportunistic >1h sweep on sibling CreateExport did not delete expired payload %s (err=%v)", jsonMeta.FilePath, statErr)
		}
		_, err = svc.OpenExport(ctx, proj.ID, jsonMeta.ExportID)
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeExportExpired, 0)

		// Verify the freshly written sibling export itself remains valid and readable.
		sibFile, err := svc.OpenExport(ctx, proj.ID, siblingMeta.ExportID)
		if err != nil {
			t.Fatalf("OpenExport(sibling): %v", err)
		}
		_ = sibFile.Close()

		_, err = svc.OpenExport(ctx, proj.ID, csvMeta.ExportID)
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeExportExpired, 0)

		// Payload file must have been deleted on expired sweep/read, while sidecar remains until 24h.
		if _, statErr := os.Stat(csvMeta.FilePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expired payload file should be deleted, stat err = %v", statErr)
		}
		// Repeated read within 24h still returns CodeExportExpired.
		_, err = svc.OpenExport(ctx, proj.ID, csvMeta.ExportID)
		assertAiVisErrorCode(t, err, domain.ErrNotFound, aivis.CodeExportExpired, 0)

		// Advance past 24h -> sweep removes sidecar and returns plain ErrNotFound (NOT CodeExportExpired).
		h.clock.Advance(24 * time.Hour)
		_, err = svc.OpenExport(ctx, proj.ID, csvMeta.ExportID)
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("OpenExport >24h err = %v, want ErrNotFound", err)
		}
		var aiErr *aivis.AiVisibilityError
		if errors.As(err, &aiErr) && aiErr.Code == aivis.CodeExportExpired {
			t.Fatalf("OpenExport >24h must be swept as 404 Not Found, got CodeExportExpired")
		}

		// Opportunistic sweep during CreateExport removes >24h sidecars and payloads from disk as well.
		if _, err := svc.CreateExport(ctx, proj.ID, aivis.ExportInput{Format: "json"}); err != nil {
			t.Fatalf("CreateExport(trigger >24h sweep): %v", err)
		}
		jsonSidecar := filepath.Join(projDir, jsonMeta.ExportID.String()+".meta.json")
		if _, statErr := os.Stat(jsonSidecar); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("opportunistic >24h sweep did not remove old sidecar %s (err=%v)", jsonSidecar, statErr)
		}
		if _, statErr := os.Stat(siblingMeta.FilePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("opportunistic >24h sweep did not remove sibling payload %s (err=%v)", siblingMeta.FilePath, statErr)
		}
	})
}
