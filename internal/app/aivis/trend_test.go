package aivis_test

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
)

func trendIntPtr(v int) *int {
	return &v
}

func assertFloatPtrEq(t *testing.T, label string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %.4f", label, want)
	}
	if math.Abs(*got-want) > 1e-9 {
		t.Fatalf("%s = %.6f, want %.6f", label, *got, want)
	}
}

func assertFloatPtrNil(t *testing.T, label string, got *float64) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s = %.6f, want nil", label, *got)
	}
}

func makeFinishedRun(id uuid.UUID, createdAt time.Time, status string, loc int, lang string) aivis.Run {
	return aivis.Run{
		ID:           id,
		ProjectID:    uuid.MustParse("00000000-0000-4000-8000-000000000001"),
		TrackerID:    uuid.MustParse("00000000-0000-4000-8000-000000000002"),
		Trigger:      aivis.RunTriggerScheduled,
		Status:       status,
		CountryCode:  "US",
		LocationCode: loc,
		LanguageCode: lang,
		CreatedAt:    createdAt,
	}
}

func makeTrendRow(
	run aivis.Run,
	promptID uuid.UUID,
	engine aivis.Engine,
	branded bool,
	collectionStatus string,
	outcomeStatus *string,
	brandName, brandDomain *string,
	mentioned, cited bool,
) aivis.TrendObservationRow {
	return aivis.TrendObservationRow{
		RunID:             run.ID,
		RunCreatedAt:      run.CreatedAt,
		ObservationID:     uuid.New(),
		PromptID:          promptID,
		Engine:            engine,
		Branded:           branded,
		CountryCode:       run.CountryCode,
		LocationCode:      run.LocationCode,
		LanguageCode:      run.LanguageCode,
		CollectionStatus:  collectionStatus,
		OutcomeStatus:     outcomeStatus,
		TargetBrandName:   brandName,
		TargetBrandDomain: brandDomain,
		TargetMentioned:   mentioned,
		TargetCited:       cited,
	}
}

func TestTrend_AnsweredOnlyDenominatorExcludesNoAnswerAndFailed(t *testing.T) {
	t.Parallel()

	t.Run("ten_expected_six_answered_two_no_answer_two_failed", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		runID := uuid.New()
		run := makeFinishedRun(runID, now.Add(-24*time.Hour), aivis.RunStatusPartial, 2840, "en")

		obsRows := make([]aivis.ObservationWithDetails, 0, 10)
		trendRows := make([]aivis.TrendObservationRow, 0, 10)

		// 6 answered: 3 mentioned, 2 cited.
		for i := range 6 {
			promptID := uuid.New()
			mentioned := i < 3
			cited := i < 2
			var offset *int
			if mentioned {
				offset = trendIntPtr(10 + i)
			}
			obsID := uuid.New()
			obsRows = append(obsRows, aivis.ObservationWithDetails{
				Observation: aivis.Observation{
					ID:               obsID,
					RunID:            runID,
					PromptID:         promptID,
					Engine:           aivis.EngineChatGPT,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusAnswered),
				},
				RunCreatedAt: run.CreatedAt,
				Matches: []aivis.Match{
					{
						ObservationID:      obsID,
						BrandName:          "Acme",
						BrandDomain:        "acme.io",
						IsTargetBrand:      true,
						Mentioned:          mentioned,
						Cited:              cited,
						FirstMentionOffset: offset,
					},
				},
			})
			trendRows = append(trendRows, makeTrendRow(
				run, promptID, aivis.EngineChatGPT, false,
				aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered),
				strPtr("Acme"), strPtr("acme.io"), mentioned, cited,
			))
		}

		// 2 no_answer (attach bogus mentioned=true matches to prove exclusion).
		for range 2 {
			promptID := uuid.New()
			obsID := uuid.New()
			obsRows = append(obsRows, aivis.ObservationWithDetails{
				Observation: aivis.Observation{
					ID:               obsID,
					RunID:            runID,
					PromptID:         promptID,
					Engine:           aivis.EngineChatGPT,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusNoAnswer),
				},
				RunCreatedAt: run.CreatedAt,
				Matches: []aivis.Match{
					{
						ObservationID:      obsID,
						BrandName:          "Acme",
						BrandDomain:        "acme.io",
						IsTargetBrand:      true,
						Mentioned:          true,
						Cited:              true,
						FirstMentionOffset: trendIntPtr(0),
					},
				},
			})
			trendRows = append(trendRows, makeTrendRow(
				run, promptID, aivis.EngineChatGPT, false,
				aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusNoAnswer),
				strPtr("Acme"), strPtr("acme.io"), true, true,
			))
		}

		// 2 failed (also attach bogus mentioned=true to prove exclusion).
		for range 2 {
			promptID := uuid.New()
			obsID := uuid.New()
			obsRows = append(obsRows, aivis.ObservationWithDetails{
				Observation: aivis.Observation{
					ID:               obsID,
					RunID:            runID,
					PromptID:         promptID,
					Engine:           aivis.EngineChatGPT,
					CollectionStatus: aivis.CollectionStatusFailed,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusFailed),
				},
				RunCreatedAt: run.CreatedAt,
				Matches: []aivis.Match{
					{
						ObservationID:      obsID,
						BrandName:          "Acme",
						BrandDomain:        "acme.io",
						IsTargetBrand:      true,
						Mentioned:          true,
						Cited:              true,
						FirstMentionOffset: trendIntPtr(0),
					},
				},
			})
			trendRows = append(trendRows, makeTrendRow(
				run, promptID, aivis.EngineChatGPT, false,
				aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed),
				strPtr("Acme"), strPtr("acme.io"), true, true,
			))
		}

		cov := aivis.ComputeCoverage(obsRows)
		if cov.Expected != 10 || cov.Answered != 6 || cov.NoAnswer != 2 || cov.Failed != 2 || cov.Pending != 0 {
			t.Fatalf("ComputeCoverage counts = %+v, want expected=10 answered=6 no_answer=2 failed=2 pending=0", cov)
		}
		if math.Abs(cov.CoverageRate-0.60) > 1e-9 {
			t.Fatalf("CoverageRate = %f, want 0.60", cov.CoverageRate)
		}

		summaries := aivis.SummarizeBrands(obsRows)
		if len(summaries) != 1 {
			t.Fatalf("len(SummarizeBrands) = %d, want 1", len(summaries))
		}
		s := summaries[0]
		if s.BrandName != "Acme" || s.BrandDomain != "acme.io" || !s.IsTargetBrand {
			t.Fatalf("unexpected target brand identity: %+v", s)
		}
		if s.Answers != 6 || s.Mentions != 3 || s.Citations != 2 {
			t.Fatalf("summary counts = (answers=%d mentions=%d citations=%d), want (6, 3, 2)", s.Answers, s.Mentions, s.Citations)
		}
		assertFloatPtrEq(t, "summary.MentionRate", s.MentionRate, 50.0)
		assertFloatPtrEq(t, "summary.CitationRate", s.CitationRate, 33.3)
		assertFloatPtrEq(t, "summary.AvgPosition", s.AvgPosition, 1.0)
		if s.PositionTotal != 3 || s.PositionCount != 3 {
			t.Fatalf("summary position = (%d/%d), want (3/3)", s.PositionTotal, s.PositionCount)
		}

		tr := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{run}, trendRows)
		if tr.Comparison != aivis.ComparisonNoPrevious {
			t.Fatalf("Comparison = %q, want %q", tr.Comparison, aivis.ComparisonNoPrevious)
		}
		if tr.Current.Expected != 10 || tr.Current.Answered != 6 || tr.Current.NoAnswer != 2 || tr.Current.Failed != 2 {
			t.Fatalf("Current period counts = %+v, want expected=10 answered=6 no_answer=2 failed=2", tr.Current)
		}
		if math.Abs(tr.Current.Coverage-0.60) > 1e-9 {
			t.Fatalf("Current.Coverage = %f, want 0.60", tr.Current.Coverage)
		}
		assertFloatPtrEq(t, "Mentions.Current", tr.Mentions.Current, 50.0)
		assertFloatPtrEq(t, "Citations.Current", tr.Citations.Current, 33.3)
		assertFloatPtrNil(t, "Mentions.Previous", tr.Mentions.Previous)
		assertFloatPtrNil(t, "Mentions.Change", tr.Mentions.Change)
		assertFloatPtrNil(t, "Citations.Previous", tr.Citations.Previous)
		assertFloatPtrNil(t, "Citations.Change", tr.Citations.Change)
	})

	t.Run("zero_answered_yields_nil_rates", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		run := makeFinishedRun(uuid.New(), now.Add(-12*time.Hour), aivis.RunStatusFailed, 2840, "en")

		obsRows := []aivis.ObservationWithDetails{
			{
				Observation: aivis.Observation{
					ID:               uuid.New(),
					RunID:            run.ID,
					PromptID:         uuid.New(),
					Engine:           aivis.EngineGoogleAIOverview,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusNoAnswer),
				},
			},
			{
				Observation: aivis.Observation{
					ID:               uuid.New(),
					RunID:            run.ID,
					PromptID:         uuid.New(),
					Engine:           aivis.EngineGoogleAIOverview,
					CollectionStatus: aivis.CollectionStatusFailed,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusFailed),
				},
			},
			{
				Observation: aivis.Observation{
					ID:               uuid.New(),
					RunID:            run.ID,
					PromptID:         uuid.New(),
					Engine:           aivis.EngineGoogleAIOverview,
					CollectionStatus: aivis.CollectionStatusPending,
					OutcomeStatus:    nil,
				},
			},
		}

		cov := aivis.ComputeCoverage(obsRows)
		if cov.Expected != 3 || cov.Answered != 0 || cov.NoAnswer != 1 || cov.Failed != 1 || cov.Pending != 1 || cov.CoverageRate != 0 {
			t.Fatalf("ComputeCoverage = %+v, want expected=3 answered=0 no_answer=1 failed=1 pending=1 rate=0", cov)
		}

		summaries := aivis.SummarizeBrands(obsRows)
		if summaries == nil || len(summaries) != 0 {
			t.Fatalf("SummarizeBrands = %#v, want non-nil empty slice", summaries)
		}

		trendRows := []aivis.TrendObservationRow{
			makeTrendRow(run, uuid.New(), aivis.EngineGoogleAIOverview, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusNoAnswer), nil, nil, false, false),
			makeTrendRow(run, uuid.New(), aivis.EngineGoogleAIOverview, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
		}
		tr := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{run}, trendRows)
		if tr.Current.Answered != 0 || tr.Current.NoAnswer != 1 || tr.Current.Failed != 1 || tr.Current.Coverage != 0 {
			t.Fatalf("Current = %+v", tr.Current)
		}
		assertFloatPtrNil(t, "Mentions.Current", tr.Mentions.Current)
		assertFloatPtrNil(t, "Citations.Current", tr.Citations.Current)
		if len(tr.Runs) != 1 {
			t.Fatalf("len(Runs) = %d, want 1", len(tr.Runs))
		}
		assertFloatPtrNil(t, "Runs[0].MentionRate", tr.Runs[0].MentionRate)
		assertFloatPtrNil(t, "Runs[0].CitationRate", tr.Runs[0].CitationRate)
	})

	t.Run("summarize_brands_avg_position_ties_and_deterministic_sort", func(t *testing.T) {
		t.Parallel()

		t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		obs1 := uuid.New()
		obs2 := uuid.New()
		obs3 := uuid.New()
		obsNoAns := uuid.New()

		rows := []aivis.ObservationWithDetails{
			{
				Observation: aivis.Observation{
					ID:               obs1,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusAnswered),
				},
				RunCreatedAt: t0,
				Matches: []aivis.Match{
					// Unordered input offsets: Beta(5) -> rank 1, Acme(20) -> rank 2, Gamma cited only (no rank).
					{ObservationID: obs1, BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: true, Cited: true, FirstMentionOffset: trendIntPtr(20)},
					{ObservationID: obs1, BrandName: "Beta", BrandDomain: "beta.io", IsTargetBrand: false, Mentioned: true, Cited: false, FirstMentionOffset: trendIntPtr(5)},
					{ObservationID: obs1, BrandName: "Gamma", BrandDomain: "gamma.io", IsTargetBrand: false, Mentioned: false, Cited: true, FirstMentionOffset: nil},
					{ObservationID: obs1, BrandName: "Alpha", BrandDomain: "alpha.io", IsTargetBrand: false, Mentioned: false, Cited: true, FirstMentionOffset: nil},
				},
			},
			{
				Observation: aivis.Observation{
					ID:               obs2,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusAnswered),
				},
				RunCreatedAt: t0.Add(time.Hour),
				Matches: []aivis.Match{
					// Exact offset tie: Acme(10) and Beta(10) both rank 1; Delta(40) gets competition rank 3.
					{ObservationID: obs2, BrandName: "Delta", BrandDomain: "delta.io", IsTargetBrand: false, Mentioned: true, Cited: false, FirstMentionOffset: trendIntPtr(40)},
					{ObservationID: obs2, BrandName: "Beta", BrandDomain: "beta.io", IsTargetBrand: false, Mentioned: true, Cited: false, FirstMentionOffset: trendIntPtr(10)},
					{ObservationID: obs2, BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: true, Cited: false, FirstMentionOffset: trendIntPtr(10)},
				},
			},
			{
				Observation: aivis.Observation{
					ID:               obs3,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusAnswered),
				},
				RunCreatedAt: t0.Add(2 * time.Hour),
				Matches: []aivis.Match{
					// Acme(0) -> rank 1.
					{ObservationID: obs3, BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: true, Cited: false, FirstMentionOffset: trendIntPtr(0)},
				},
			},
			{
				// Non-answered observation MUST NOT affect answers, mentions, or positions.
				Observation: aivis.Observation{
					ID:               obsNoAns,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusNoAnswer),
				},
				RunCreatedAt: t0.Add(3 * time.Hour),
				Matches: []aivis.Match{
					{ObservationID: obsNoAns, BrandName: "Delta", BrandDomain: "delta.io", IsTargetBrand: false, Mentioned: true, Cited: true, FirstMentionOffset: trendIntPtr(0)},
				},
			},
		}

		got := aivis.SummarizeBrands(rows)
		// Expected sort order:
		// 0: Acme (target brand always first; mentions=3, citations=1, pos=2+1+1=4/3 -> 1.3)
		// 1: Beta (mentions=2, citations=0, pos=1+1=2/2 -> 1.0)
		// 2: Delta (mentions=1, citations=0, pos=3/1 -> 3.0)
		// 3: Alpha (mentions=0, citations=1, alphabetical tie-break before Gamma)
		// 4: Gamma (mentions=0, citations=1)
		wantOrder := []string{"acme.io", "beta.io", "delta.io", "alpha.io", "gamma.io"}
		if len(got) != len(wantOrder) {
			t.Fatalf("len(SummarizeBrands) = %d, want %d (%+v)", len(got), len(wantOrder), got)
		}
		for i, dom := range wantOrder {
			if got[i].BrandDomain != dom {
				t.Fatalf("summaries[%d].BrandDomain = %q, want %q (full=%+v)", i, got[i].BrandDomain, dom, got)
			}
			if got[i].Answers != 3 {
				t.Fatalf("summaries[%d].Answers = %d, want 3", i, got[i].Answers)
			}
		}

		// Acme: 3/3 = 100.0%, 1/3 = 33.3%, pos = 4/3 = 1.3
		assertFloatPtrEq(t, "Acme.MentionRate", got[0].MentionRate, 100.0)
		assertFloatPtrEq(t, "Acme.CitationRate", got[0].CitationRate, 33.3)
		assertFloatPtrEq(t, "Acme.AvgPosition", got[0].AvgPosition, 1.3)
		if got[0].PositionTotal != 4 || got[0].PositionCount != 3 {
			t.Fatalf("Acme position = %d/%d, want 4/3", got[0].PositionTotal, got[0].PositionCount)
		}

		// Beta: 2/3 = 66.7%, 0/3 = 0.0%, pos = 2/2 = 1.0
		assertFloatPtrEq(t, "Beta.MentionRate", got[1].MentionRate, 66.7)
		assertFloatPtrEq(t, "Beta.CitationRate", got[1].CitationRate, 0.0)
		assertFloatPtrEq(t, "Beta.AvgPosition", got[1].AvgPosition, 1.0)

		// Delta: 1/3 = 33.3%, pos = 3/1 = 3.0
		assertFloatPtrEq(t, "Delta.MentionRate", got[2].MentionRate, 33.3)
		assertFloatPtrEq(t, "Delta.AvgPosition", got[2].AvgPosition, 3.0)

		// Alpha & Gamma: cited-only -> MentionRate=0.0, CitationRate=33.3, AvgPosition=nil
		assertFloatPtrEq(t, "Alpha.MentionRate", got[3].MentionRate, 0.0)
		assertFloatPtrEq(t, "Alpha.CitationRate", got[3].CitationRate, 33.3)
		assertFloatPtrNil(t, "Alpha.AvgPosition", got[3].AvgPosition)
		assertFloatPtrNil(t, "Gamma.AvgPosition", got[4].AvgPosition)
	})
}

func TestTrend_SixTupleMatchedCellsAndEqualWeighting(t *testing.T) {
	t.Parallel()

	t.Run("equal_weight_per_cell_across_uneven_run_counts", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		p1 := uuid.New()
		p2 := uuid.New()

		// Previous period (days -14..-7): 3 runs; P1 in all 3 runs, P2 in only 1 run.
		prevRun1 := makeFinishedRun(uuid.New(), now.Add(-12*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		prevRun2 := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		prevRun3 := makeFinishedRun(uuid.New(), now.Add(-8*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")

		// Current period (days -7..0): 3 runs; P1 in all 3 runs, P2 in only 1 run.
		curRun1 := makeFinishedRun(uuid.New(), now.Add(-5*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curRun2 := makeFinishedRun(uuid.New(), now.Add(-3*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curRun3 := makeFinishedRun(uuid.New(), now.Add(-1*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")

		runs := []aivis.Run{curRun3, prevRun1, curRun1, prevRun3, curRun2, prevRun2} // intentionally unsorted
		rows := []aivis.TrendObservationRow{
			// Previous: P1 = 3/3 mentioned (100%), 0/3 cited (0%); P2 = 0/1 mentioned (0%), 1/1 cited (100%).
			// Equal cell weight mean: mentions = 50.0, citations = 50.0 (obs-weighted would be 75.0 / 25.0).
			makeTrendRow(prevRun1, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(prevRun2, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(prevRun3, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(prevRun1, p2, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, true),

			// Current: P1 = 1/3 mentioned (33.333%), 2/3 cited (66.666%); P2 = 1/1 mentioned (100%), 1/1 cited (100%).
			// Equal cell weight mean: mentions = round1(66.666) = 66.7, citations = round1(83.333) = 83.3.
			makeTrendRow(curRun1, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
			makeTrendRow(curRun2, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, true),
			makeTrendRow(curRun3, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(curRun1, p2, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
		}

		res := aivis.ComputeTrend(now, 7, "neutral", runs, rows)
		if res.Comparison != aivis.ComparisonComparable {
			t.Fatalf("Comparison = %q, want %q", res.Comparison, aivis.ComparisonComparable)
		}
		if res.Current.Cells != 2 || res.Current.MatchedCells != 2 || res.Previous.Cells != 2 || res.Previous.MatchedCells != 2 {
			t.Fatalf("cell counts mismatch: cur=%+v prev=%+v", res.Current, res.Previous)
		}
		assertFloatPtrEq(t, "Mentions.Previous", res.Mentions.Previous, 50.0)
		assertFloatPtrEq(t, "Mentions.Current", res.Mentions.Current, 66.7)
		assertFloatPtrEq(t, "Mentions.Change", res.Mentions.Change, 16.7)
		assertFloatPtrEq(t, "Citations.Previous", res.Citations.Previous, 50.0)
		assertFloatPtrEq(t, "Citations.Current", res.Citations.Current, 83.3)
		assertFloatPtrEq(t, "Citations.Change", res.Citations.Change, 33.3)

		// Verify Runs[] chronological order (oldest -> newest).
		if len(res.Runs) != 6 {
			t.Fatalf("len(Runs) = %d, want 6", len(res.Runs))
		}
		for i := 1; i < len(res.Runs); i++ {
			if res.Runs[i].CreatedAt.Before(res.Runs[i-1].CreatedAt) {
				t.Fatalf("Runs not in chronological order at index %d: %v < %v", i, res.Runs[i].CreatedAt, res.Runs[i-1].CreatedAt)
			}
		}
	})

	t.Run("adding_new_prompts_in_current_excludes_them_from_delta_and_run_chart", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")

		sharedPrompts := make([]uuid.UUID, 10)
		for i := range sharedPrompts {
			sharedPrompts[i] = uuid.New()
		}
		newPrompts := make([]uuid.UUID, 5)
		for i := range newPrompts {
			newPrompts[i] = uuid.New()
		}

		rows := make([]aivis.TrendObservationRow, 0, 25)
		// Previous: 10 shared prompts, 10/10 answered, 4 mentioned (40.0%), 2 cited (20.0%).
		for i, pid := range sharedPrompts {
			rows = append(rows, makeTrendRow(
				prevRun, pid, aivis.EngineChatGPT, false,
				aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered),
				strPtr("Acme"), strPtr("acme.io"), i < 4, i < 2,
			))
		}
		// Current: 10 shared prompts (6 mentioned = 60.0%, 3 cited = 30.0%) + 5 new prompts (0 mentioned, 0 cited).
		for i, pid := range sharedPrompts {
			rows = append(rows, makeTrendRow(
				curRun, pid, aivis.EngineChatGPT, false,
				aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered),
				strPtr("Acme"), strPtr("acme.io"), i < 6, i < 3,
			))
		}
		for _, pid := range newPrompts {
			rows = append(rows, makeTrendRow(
				curRun, pid, aivis.EngineChatGPT, false,
				aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered),
				strPtr("Acme"), strPtr("acme.io"), false, false,
			))
		}

		res := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{curRun, prevRun}, rows)
		if res.Comparison != aivis.ComparisonComparable {
			t.Fatalf("Comparison = %q, want %q (adding new prompts must not trigger incomplete)", res.Comparison, aivis.ComparisonComparable)
		}
		if res.Current.Cells != 15 || res.Current.MatchedCells != 10 {
			t.Fatalf("Current cells = %d, matched = %d, want 15 / 10", res.Current.Cells, res.Current.MatchedCells)
		}
		if res.Previous.Cells != 10 || res.Previous.MatchedCells != 10 {
			t.Fatalf("Previous cells = %d, matched = %d, want 10 / 10", res.Previous.Cells, res.Previous.MatchedCells)
		}
		assertFloatPtrEq(t, "Mentions.Current", res.Mentions.Current, 60.0)
		assertFloatPtrEq(t, "Mentions.Previous", res.Mentions.Previous, 40.0)
		assertFloatPtrEq(t, "Mentions.Change", res.Mentions.Change, 20.0)
		assertFloatPtrEq(t, "Citations.Current", res.Citations.Current, 30.0)
		assertFloatPtrEq(t, "Citations.Previous", res.Citations.Previous, 20.0)
		assertFloatPtrEq(t, "Citations.Change", res.Citations.Change, 10.0)

		if len(res.Runs) != 2 {
			t.Fatalf("len(Runs) = %d, want 2", len(res.Runs))
		}
		if res.Runs[0].RunID != prevRun.ID || res.Runs[1].RunID != curRun.ID {
			t.Fatalf("Runs order = [%s, %s], want [%s, %s]", res.Runs[0].RunID, res.Runs[1].RunID, prevRun.ID, curRun.ID)
		}
		// Current run chart point must reflect matched cells (60.0% / 30.0%), NOT diluted 6/15 (40.0%) / 3/15 (20.0%).
		assertFloatPtrEq(t, "Runs[0].MentionRate", res.Runs[0].MentionRate, 40.0)
		assertFloatPtrEq(t, "Runs[0].CitationRate", res.Runs[0].CitationRate, 20.0)
		assertFloatPtrEq(t, "Runs[1].MentionRate", res.Runs[1].MentionRate, 60.0)
		assertFloatPtrEq(t, "Runs[1].CitationRate", res.Runs[1].CitationRate, 30.0)
	})

	t.Run("branded_filter_neutral_branded_all", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		pNeutral := uuid.New()
		pBranded := uuid.New()

		rows := []aivis.TrendObservationRow{
			makeTrendRow(prevRun, pNeutral, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(prevRun, pBranded, aivis.EngineChatGPT, true, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
			makeTrendRow(curRun, pNeutral, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(curRun, pBranded, aivis.EngineChatGPT, true, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
		}

		resNeutral := aivis.ComputeTrend(now, 7, "", []aivis.Run{prevRun, curRun}, rows)
		if resNeutral.Branded != "neutral" {
			t.Fatalf("default Branded = %q, want neutral", resNeutral.Branded)
		}
		assertFloatPtrEq(t, "neutral Mentions.Current", resNeutral.Mentions.Current, 0.0)

		resBranded := aivis.ComputeTrend(now, 7, "branded", []aivis.Run{prevRun, curRun}, rows)
		if resBranded.Branded != "branded" {
			t.Fatalf("Branded = %q, want branded", resBranded.Branded)
		}
		assertFloatPtrEq(t, "branded Mentions.Current", resBranded.Mentions.Current, 100.0)

		resAll := aivis.ComputeTrend(now, 7, "all", []aivis.Run{prevRun, curRun}, rows)
		if resAll.Branded != "all" {
			t.Fatalf("Branded = %q, want all", resAll.Branded)
		}
		assertFloatPtrEq(t, "all Mentions.Current", resAll.Mentions.Current, 50.0)
	})
}

func TestTrend_NinetyPercentCoverageGateAndHardSuppression(t *testing.T) {
	t.Parallel()

	t.Run("exact_ninety_percent_coverage_cases_are_comparable", func(t *testing.T) {
		t.Parallel()

		// Test exact 9/10 and larger 9/10 multiples (27/30, 63/70, 261/290) to verify zero float drift.
		cases := []struct {
			name     string
			answered int
			expected int
		}{
			{name: "9_of_10", answered: 9, expected: 10},
			{name: "27_of_30", answered: 27, expected: 30},
			{name: "63_of_70", answered: 63, expected: 70},
			{name: "261_of_290", answered: 261, expected: 290},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
				prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusPartial, 2840, "en")
				curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusPartial, 2840, "en")

				prompts := make([]uuid.UUID, tc.expected)
				for i := range prompts {
					prompts[i] = uuid.New()
				}

				rows := make([]aivis.TrendObservationRow, 0, 2*tc.expected)
				for i, pid := range prompts {
					if i < tc.answered {
						rows = append(rows,
							makeTrendRow(prevRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
							makeTrendRow(curRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, i%3 == 0),
						)
					} else {
						rows = append(rows,
							makeTrendRow(prevRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
							makeTrendRow(curRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusNoAnswer), nil, nil, false, false),
						)
					}
				}

				res := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, rows)
				if res.Comparison != aivis.ComparisonComparable {
					t.Fatalf("%s: Comparison = %q, want %q (curCov=%f prevCov=%f)", tc.name, res.Comparison, aivis.ComparisonComparable, res.Current.Coverage, res.Previous.Coverage)
				}
				assertFloatPtrEq(t, "Mentions.Current", res.Mentions.Current, 100.0)
				assertFloatPtrEq(t, "Mentions.Previous", res.Mentions.Previous, 0.0)
				assertFloatPtrEq(t, "Mentions.Change", res.Mentions.Change, 100.0)
				assertFloatPtrEq(t, "Citations.Current", res.Citations.Current, 33.3)
				assertFloatPtrEq(t, "Citations.Previous", res.Citations.Previous, 0.0)
				assertFloatPtrEq(t, "Citations.Change", res.Citations.Change, 33.3)
				if len(res.Engines) != 1 || res.Engines[0].Mentions.Change == nil || res.Engines[0].Citations.Change == nil {
					t.Fatalf("expected non-nil per-engine changes for comparable 90%% case: %+v", res.Engines)
				}
			})
		}
	})

	t.Run("eighty_percent_in_either_period_suppresses_overall_and_all_engine_changes", func(t *testing.T) {
		t.Parallel()

		for _, dropInCurrent := range []bool{true, false} {
			name := "drop_in_previous"
			if dropInCurrent {
				name = "drop_in_current"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
				prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusPartial, 2840, "en")
				curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusPartial, 2840, "en")

				prompts := make([]uuid.UUID, 5)
				for i := range prompts {
					prompts[i] = uuid.New()
				}

				rows := make([]aivis.TrendObservationRow, 0, 20)
				for i, pid := range prompts {
					// ChatGPT: 5/5 (100%) in BOTH periods!
					rows = append(rows,
						makeTrendRow(prevRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
						makeTrendRow(curRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
					)
					// Gemini: 3/5 (60%) in the dropped period -> overall = 8/10 (0.80 < 0.90).
					prevFailed := !dropInCurrent && i >= 3
					curFailed := dropInCurrent && i >= 3
					if prevFailed {
						rows = append(rows, makeTrendRow(prevRun, pid, aivis.EngineGemini, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false))
					} else {
						rows = append(rows, makeTrendRow(prevRun, pid, aivis.EngineGemini, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false))
					}
					if curFailed {
						rows = append(rows, makeTrendRow(curRun, pid, aivis.EngineGemini, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusNoAnswer), nil, nil, false, false))
					} else {
						rows = append(rows, makeTrendRow(curRun, pid, aivis.EngineGemini, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false))
					}
				}

				res := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, rows)
				if res.Comparison != aivis.ComparisonIncomplete {
					t.Fatalf("Comparison = %q, want %q", res.Comparison, aivis.ComparisonIncomplete)
				}
				// Top-level rates remain populated, Change MUST be nil.
				assertFloatPtrEq(t, "Mentions.Current", res.Mentions.Current, 100.0)
				assertFloatPtrEq(t, "Mentions.Previous", res.Mentions.Previous, 0.0)
				assertFloatPtrNil(t, "Mentions.Change", res.Mentions.Change)
				assertFloatPtrNil(t, "Citations.Change", res.Citations.Change)

				// Per-engine hard suppression: EVEN chatgpt (which had 5/5=100% coverage) MUST have Change == nil!
				if len(res.Engines) != 2 {
					t.Fatalf("len(Engines) = %d, want 2", len(res.Engines))
				}
				if res.Engines[0].Engine != aivis.EngineChatGPT || res.Engines[1].Engine != aivis.EngineGemini {
					t.Fatalf("Engine order = [%s, %s], want [chatgpt, gemini]", res.Engines[0].Engine, res.Engines[1].Engine)
				}
				for _, eng := range res.Engines {
					if eng.Mentions.Current == nil || eng.Citations.Current == nil {
						t.Fatalf("engine %s Current rates must remain populated: %+v", eng.Engine, eng)
					}
					assertFloatPtrNil(t, string(eng.Engine)+".Mentions.Change", eng.Mentions.Change)
					assertFloatPtrNil(t, string(eng.Engine)+".Citations.Change", eng.Citations.Change)
				}
			})
		}
	})

	t.Run("overall_comparable_still_suppresses_individual_incomplete_engine", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusPartial, 2840, "en")
		curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusPartial, 2840, "en")

		rows := make([]aivis.TrendObservationRow, 0, 40)
		// Perplexity: 18/18 in both periods (100%).
		for range 18 {
			pid := uuid.New()
			rows = append(rows,
				makeTrendRow(prevRun, pid, aivis.EnginePerplexity, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
				makeTrendRow(curRun, pid, aivis.EnginePerplexity, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
			)
		}
		// ChatGPT: 2/2 in previous, 1/2 in current (50% < 90%). Overall current = 19/20 = 95% >= 90%.
		pA := uuid.New()
		pB := uuid.New()
		rows = append(rows,
			makeTrendRow(prevRun, pA, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(prevRun, pB, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(curRun, pA, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(curRun, pB, aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
		)

		res := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, rows)
		if res.Comparison != aivis.ComparisonComparable {
			t.Fatalf("overall Comparison = %q, want comparable", res.Comparison)
		}
		if res.Mentions.Change == nil || res.Citations.Change == nil {
			t.Fatalf("expected non-nil overall changes: %+v / %+v", res.Mentions, res.Citations)
		}
		if len(res.Engines) != 2 {
			t.Fatalf("len(Engines) = %d, want 2", len(res.Engines))
		}
		// Canonical order: chatgpt before perplexity.
		if res.Engines[0].Engine != aivis.EngineChatGPT || res.Engines[1].Engine != aivis.EnginePerplexity {
			t.Fatalf("Engines order = [%s, %s], want [chatgpt, perplexity]", res.Engines[0].Engine, res.Engines[1].Engine)
		}
		if res.Engines[0].Comparison != aivis.ComparisonIncomplete {
			t.Fatalf("chatgpt Comparison = %q, want incomplete", res.Engines[0].Comparison)
		}
		assertFloatPtrNil(t, "chatgpt.Mentions.Change", res.Engines[0].Mentions.Change)
		assertFloatPtrNil(t, "chatgpt.Citations.Change", res.Engines[0].Citations.Change)
		assertFloatPtrEq(t, "chatgpt.Mentions.Current", res.Engines[0].Mentions.Current, 100.0)

		if res.Engines[1].Comparison != aivis.ComparisonComparable {
			t.Fatalf("perplexity Comparison = %q, want comparable", res.Engines[1].Comparison)
		}
		assertFloatPtrEq(t, "perplexity.Mentions.Change", res.Engines[1].Mentions.Change, 100.0)
	})

	t.Run("scope_changed_on_each_of_six_tuple_components", func(t *testing.T) {
		t.Parallel()

		type scopeSpec struct {
			name        string
			changeField string
		}
		cases := []scopeSpec{
			{name: "prompt_id_changed", changeField: "prompt_id"},
			{name: "engine_changed", changeField: "engine"},
			{name: "location_code_changed", changeField: "location_code"},
			{name: "language_code_changed", changeField: "language_code"},
			{name: "brand_name_changed", changeField: "brand_name"},
			{name: "brand_domain_changed", changeField: "brand_domain"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
				pPrev := uuid.New()
				pCur := pPrev
				engPrev := aivis.EngineChatGPT
				engCur := engPrev
				locPrev := 2840
				locCur := locPrev
				langPrev := "en"
				langCur := langPrev
				namePrev := "Acme"
				nameCur := namePrev
				domPrev := "acme.io"
				domCur := domPrev

				switch tc.changeField {
				case "prompt_id":
					pCur = uuid.New()
				case "engine":
					engCur = aivis.EngineGemini
				case "location_code":
					locCur = 2826
				case "language_code":
					langCur = "de"
				case "brand_name":
					nameCur = "Acme Cloud"
				case "brand_domain":
					domCur = "acme.com"
				}

				prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusCompleted, locPrev, langPrev)
				curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusCompleted, locCur, langCur)
				rows := []aivis.TrendObservationRow{
					makeTrendRow(prevRun, pPrev, engPrev, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr(namePrev), strPtr(domPrev), false, false),
					makeTrendRow(curRun, pCur, engCur, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr(nameCur), strPtr(domCur), true, true),
				}

				res := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, rows)
				if res.Comparison != aivis.ComparisonScopeChanged {
					t.Fatalf("%s: Comparison = %q, want %q", tc.name, res.Comparison, aivis.ComparisonScopeChanged)
				}
				if res.Current.MatchedCells != 0 || res.Previous.MatchedCells != 0 {
					t.Fatalf("%s: matched cells = (%d, %d), want (0, 0)", tc.name, res.Current.MatchedCells, res.Previous.MatchedCells)
				}
				assertFloatPtrEq(t, "Mentions.Current", res.Mentions.Current, 100.0)
				assertFloatPtrEq(t, "Citations.Current", res.Citations.Current, 100.0)
				assertFloatPtrNil(t, "Mentions.Previous", res.Mentions.Previous)
				assertFloatPtrNil(t, "Mentions.Change", res.Mentions.Change)
				assertFloatPtrNil(t, "Citations.Previous", res.Citations.Previous)
				assertFloatPtrNil(t, "Citations.Change", res.Citations.Change)
				for _, eng := range res.Engines {
					assertFloatPtrNil(t, string(eng.Engine)+".Mentions.Change", eng.Mentions.Change)
					assertFloatPtrNil(t, string(eng.Engine)+".Citations.Change", eng.Citations.Change)
				}
			})
		}
	})

	t.Run("comparison_precedence_no_data_over_no_previous_over_scope_changed_over_comparable_over_incomplete", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		p1 := uuid.New()
		p2 := uuid.New()

		// 1. no_data: current.runs == 0 (even when previous has runs).
		resNoData := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun}, []aivis.TrendObservationRow{
			makeTrendRow(prevRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
		})
		if resNoData.Comparison != aivis.ComparisonNoData {
			t.Fatalf("no_data: Comparison = %q, want %q", resNoData.Comparison, aivis.ComparisonNoData)
		}
		assertFloatPtrNil(t, "no_data Mentions.Current", resNoData.Mentions.Current)
		assertFloatPtrNil(t, "no_data Mentions.Change", resNoData.Mentions.Change)

		// 2. no_previous: current.runs > 0, previous.runs == 0 (even when current coverage < 90%).
		resNoPrev := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{curRun}, []aivis.TrendObservationRow{
			makeTrendRow(curRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
		})
		if resNoPrev.Comparison != aivis.ComparisonNoPrevious {
			t.Fatalf("no_previous: Comparison = %q, want %q", resNoPrev.Comparison, aivis.ComparisonNoPrevious)
		}

		// 3. scope_changed: both have runs, matched_cells == 0 (even when both coverages are 50% < 90%).
		resScope := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, []aivis.TrendObservationRow{
			makeTrendRow(prevRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(prevRun, uuid.New(), aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
			makeTrendRow(curRun, p2, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(curRun, uuid.New(), aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
		})
		if resScope.Comparison != aivis.ComparisonScopeChanged {
			t.Fatalf("scope_changed precedence: Comparison = %q, want %q", resScope.Comparison, aivis.ComparisonScopeChanged)
		}

		// 4. comparable: both >= 90%, matched_cells > 0.
		resComp := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, []aivis.TrendObservationRow{
			makeTrendRow(prevRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(curRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
		})
		if resComp.Comparison != aivis.ComparisonComparable {
			t.Fatalf("comparable: Comparison = %q, want %q", resComp.Comparison, aivis.ComparisonComparable)
		}

		// 5. incomplete: matched_cells > 0, coverage < 90%.
		resIncomp := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, []aivis.TrendObservationRow{
			makeTrendRow(prevRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(curRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(curRun, p2, aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
		})
		if resIncomp.Comparison != aivis.ComparisonIncomplete {
			t.Fatalf("incomplete: Comparison = %q, want %q", resIncomp.Comparison, aivis.ComparisonIncomplete)
		}
	})
}

func TestTrend_WindowBoundariesActiveRunsCapAndJSONContract(t *testing.T) {
	t.Parallel()

	t.Run("window_boundaries_and_active_run_exclusion", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		cutoff1 := now.Add(-7 * 24 * time.Hour)
		cutoff2 := now.Add(-14 * 24 * time.Hour)
		p1 := uuid.New()

		runFuture := makeFinishedRun(uuid.New(), now.Add(time.Nanosecond), aivis.RunStatusCompleted, 2840, "en")
		runAtNow := makeFinishedRun(uuid.New(), now, aivis.RunStatusCompleted, 2840, "en")
		runQueued := makeFinishedRun(uuid.New(), now.Add(-time.Hour), aivis.RunStatusQueued, 2840, "en")
		runRunning := makeFinishedRun(uuid.New(), now.Add(-2*time.Hour), aivis.RunStatusRunning, 2840, "en")
		runAtCutoff1 := makeFinishedRun(uuid.New(), cutoff1, aivis.RunStatusCompleted, 2840, "en")
		runAtCutoff2 := makeFinishedRun(uuid.New(), cutoff2, aivis.RunStatusCompleted, 2840, "en")

		runAtNow.EvaluatorDegraded = true

		runs := []aivis.Run{runFuture, runAtNow, runQueued, runRunning, runAtCutoff1, runAtCutoff2}
		rows := []aivis.TrendObservationRow{
			makeTrendRow(runFuture, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(runAtNow, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
			makeTrendRow(runQueued, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(runRunning, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(runAtCutoff1, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
			makeTrendRow(runAtCutoff2, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, true),
		}

		res := aivis.ComputeTrend(now, 7, "neutral", runs, rows)
		if res.Current.Runs != 1 || res.Previous.Runs != 1 {
			t.Fatalf("period run counts = (cur=%d, prev=%d), want (1, 1)", res.Current.Runs, res.Previous.Runs)
		}
		if !res.Current.From.Equal(cutoff1) || !res.Current.To.Equal(now) {
			t.Fatalf("Current window = [%v, %v], want [%v, %v]", res.Current.From, res.Current.To, cutoff1, now)
		}
		if !res.Previous.From.Equal(cutoff2) || !res.Previous.To.Equal(cutoff1) {
			t.Fatalf("Previous window = [%v, %v], want [%v, %v]", res.Previous.From, res.Previous.To, cutoff2, cutoff1)
		}
		if res.Comparison != aivis.ComparisonComparable {
			t.Fatalf("Comparison = %q, want comparable", res.Comparison)
		}
		if !res.Meta.Degraded {
			t.Fatal("expected Meta.Degraded = true when a kept finished run is degraded")
		}
		assertFloatPtrEq(t, "Mentions.Current", res.Mentions.Current, 100.0)
		assertFloatPtrEq(t, "Mentions.Previous", res.Mentions.Previous, 0.0)
		assertFloatPtrEq(t, "Mentions.Change", res.Mentions.Change, 100.0)
		if len(res.Runs) != 2 || res.Runs[0].RunID != runAtCutoff1.ID || res.Runs[1].RunID != runAtNow.ID {
			t.Fatalf("unexpected Runs = %+v", res.Runs)
		}
	})

	t.Run("caps_to_max_trend_runs_newest_finished", func(t *testing.T) {
		t.Parallel()

		if aivis.MaxTrendRuns != 400 {
			t.Fatalf("MaxTrendRuns = %d, want 400", aivis.MaxTrendRuns)
		}
		if aivis.MinCoverage != 0.90 {
			t.Fatalf("MinCoverage = %f, want 0.90", aivis.MinCoverage)
		}

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		p1 := uuid.New()
		runs := make([]aivis.Run, 0, 405)
		rows := make([]aivis.TrendObservationRow, 0, 405)
		// Create 405 runs spread within 14 days (oldest 5 are at -13d..-13d+4m, newest 400 after that).
		oldestBase := now.Add(-13 * 24 * time.Hour)
		for i := range 405 {
			r := makeFinishedRun(uuid.New(), oldestBase.Add(time.Duration(i)*30*time.Minute), aivis.RunStatusCompleted, 2840, "en")
			runs = append(runs, r)
			rows = append(rows, makeTrendRow(r, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), i >= 5, false))
		}

		res := aivis.ComputeTrend(now, 7, "neutral", runs, rows)
		if res.Current.Runs+res.Previous.Runs != aivis.MaxTrendRuns {
			t.Fatalf("total kept runs = %d, want %d", res.Current.Runs+res.Previous.Runs, aivis.MaxTrendRuns)
		}
		if len(res.Runs) != aivis.MaxTrendRuns {
			t.Fatalf("len(Runs) = %d, want %d", len(res.Runs), aivis.MaxTrendRuns)
		}
		// The 5 oldest runs (which had mentioned=false) must have been dropped by the 400-run newest cap.
		if res.Runs[0].RunID != runs[5].ID {
			t.Fatalf("oldest kept run = %s, want runs[5] (%s)", res.Runs[0].RunID, runs[5].ID)
		}
		if res.Runs[len(res.Runs)-1].RunID != runs[404].ID {
			t.Fatalf("newest kept run = %s, want runs[404] (%s)", res.Runs[len(res.Runs)-1].RunID, runs[404].ID)
		}
		assertFloatPtrEq(t, "Mentions.Previous", res.Mentions.Previous, 100.0)
	})

	t.Run("json_wire_contract_explicit_nulls_and_empty_arrays", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		emptyRes := aivis.ComputeTrend(now, 0, "", nil, nil)
		if emptyRes.Days != 7 {
			t.Fatalf("default Days = %d, want 7", emptyRes.Days)
		}
		raw, err := json.Marshal(emptyRes)
		if err != nil {
			t.Fatalf("json.Marshal(emptyRes): %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if doc["comparison"] != aivis.ComparisonNoData {
			t.Fatalf("json comparison = %v, want %q", doc["comparison"], aivis.ComparisonNoData)
		}
		if engines, ok := doc["engines"].([]any); !ok || len(engines) != 0 {
			t.Fatalf("json engines = %#v, want empty array []", doc["engines"])
		}
		if runsArr, ok := doc["runs"].([]any); !ok || len(runsArr) != 0 {
			t.Fatalf("json runs = %#v, want empty array []", doc["runs"])
		}
		mentionsMap, ok := doc["mentions"].(map[string]any)
		if !ok {
			t.Fatalf("json mentions = %#v, want object", doc["mentions"])
		}
		for _, k := range []string{"current", "previous", "change"} {
			v, exists := mentionsMap[k]
			if !exists || v != nil {
				t.Fatalf("json mentions[%q] exists=%v val=%#v, want explicit null", k, exists, v)
			}
		}

		// Verify incomplete comparison serializes explicit JSON null for change on both top-level and engine metrics.
		prevRun := makeFinishedRun(uuid.New(), now.Add(-35*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusPartial, 2840, "en")
		p1 := uuid.New()
		p2 := uuid.New()
		incompRes := aivis.ComputeTrend(now, 28, "neutral", []aivis.Run{prevRun, curRun}, []aivis.TrendObservationRow{
			makeTrendRow(prevRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(curRun, p1, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(curRun, p2, aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false),
		})
		if incompRes.Days != 28 {
			t.Fatalf("Days = %d, want 28", incompRes.Days)
		}
		if !incompRes.Current.From.Equal(now.Add(-28 * 24 * time.Hour)) {
			t.Fatalf("28d Current.From = %v, want %v", incompRes.Current.From, now.Add(-28*24*time.Hour))
		}
		if !incompRes.Previous.From.Equal(now.Add(-56 * 24 * time.Hour)) {
			t.Fatalf("28d Previous.From = %v, want %v", incompRes.Previous.From, now.Add(-56*24*time.Hour))
		}
		incompRaw, err := json.Marshal(incompRes)
		if err != nil {
			t.Fatalf("json.Marshal(incompRes): %v", err)
		}
		var incompDoc map[string]any
		if err := json.Unmarshal(incompRaw, &incompDoc); err != nil {
			t.Fatalf("json.Unmarshal(incompRes): %v", err)
		}
		topMentions := incompDoc["mentions"].(map[string]any)
		if val, exists := topMentions["change"]; !exists || val != nil {
			t.Fatalf("incomplete top-level mentions.change exists=%v val=%#v, want explicit null", exists, val)
		}
		engs := incompDoc["engines"].([]any)
		if len(engs) != 1 {
			t.Fatalf("len(engines) = %d, want 1", len(engs))
		}
		engMentions := engs[0].(map[string]any)["mentions"].(map[string]any)
		if val, exists := engMentions["change"]; !exists || val != nil {
			t.Fatalf("incomplete engine mentions.change exists=%v val=%#v, want explicit null", exists, val)
		}

		// Verify BrandSummary JSON emits explicit null for avg_position when not mentioned.
		obsID := uuid.New()
		summaries := aivis.SummarizeBrands([]aivis.ObservationWithDetails{
			{
				Observation: aivis.Observation{
					ID:               obsID,
					CollectionStatus: aivis.CollectionStatusCompleted,
					OutcomeStatus:    strPtr(aivis.OutcomeStatusAnswered),
				},
				Matches: []aivis.Match{
					{ObservationID: obsID, BrandName: "Acme", BrandDomain: "acme.io", IsTargetBrand: true, Mentioned: false, Cited: true},
				},
			},
		})
		sumRaw, err := json.Marshal(summaries)
		if err != nil {
			t.Fatalf("json.Marshal(summaries): %v", err)
		}
		var sumArr []map[string]any
		if err := json.Unmarshal(sumRaw, &sumArr); err != nil {
			t.Fatalf("json.Unmarshal(summaries): %v", err)
		}
		if val, exists := sumArr[0]["avg_position"]; !exists || val != nil {
			t.Fatalf("BrandSummary avg_position exists=%v val=%#v, want explicit null", exists, val)
		}
	})

	t.Run("sub_ninety_percent_boundary_89_of_100_and_26_of_29_are_incomplete", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name     string
			answered int
			expected int
		}{
			{name: "89_of_100", answered: 89, expected: 100},
			{name: "26_of_29", answered: 26, expected: 29},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
				prevRun := makeFinishedRun(uuid.New(), now.Add(-10*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
				curRun := makeFinishedRun(uuid.New(), now.Add(-2*24*time.Hour), aivis.RunStatusPartial, 2840, "en")

				rows := make([]aivis.TrendObservationRow, 0, 2*tc.expected)
				for i := range tc.expected {
					pid := uuid.New()
					rows = append(rows, makeTrendRow(prevRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false))
					if i < tc.answered {
						rows = append(rows, makeTrendRow(curRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false))
					} else {
						rows = append(rows, makeTrendRow(curRun, pid, aivis.EngineChatGPT, false, aivis.CollectionStatusFailed, strPtr(aivis.OutcomeStatusFailed), nil, nil, false, false))
					}
				}

				res := aivis.ComputeTrend(now, 7, "neutral", []aivis.Run{prevRun, curRun}, rows)
				if res.Comparison != aivis.ComparisonIncomplete {
					t.Fatalf("%s: Comparison = %q, want %q", tc.name, res.Comparison, aivis.ComparisonIncomplete)
				}
				assertFloatPtrNil(t, tc.name+" Mentions.Change", res.Mentions.Change)
				assertFloatPtrNil(t, tc.name+" Citations.Change", res.Citations.Change)
			})
		}
	})

	t.Run("zero_delta_is_positive_zero_and_unmatched_spot_run_has_nil_chart_rate", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		prevRun := makeFinishedRun(uuid.New(), now.Add(-100*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curMain := makeFinishedRun(uuid.New(), now.Add(-3*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		curSpot := makeFinishedRun(uuid.New(), now.Add(-1*24*time.Hour), aivis.RunStatusCompleted, 2840, "en")
		pShared := uuid.New()
		pNewOnly := uuid.New()

		rows := []aivis.TrendObservationRow{
			makeTrendRow(prevRun, pShared, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			makeTrendRow(curMain, pShared, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), true, false),
			// Spot run only touches pNewOnly (not in matched cells).
			makeTrendRow(curSpot, pNewOnly, aivis.EngineChatGPT, false, aivis.CollectionStatusCompleted, strPtr(aivis.OutcomeStatusAnswered), strPtr("Acme"), strPtr("acme.io"), false, false),
		}

		res := aivis.ComputeTrend(now, 90, "neutral", []aivis.Run{prevRun, curMain, curSpot}, rows)
		if res.Comparison != aivis.ComparisonComparable {
			t.Fatalf("Comparison = %q, want comparable", res.Comparison)
		}
		assertFloatPtrEq(t, "Mentions.Change", res.Mentions.Change, 0.0)
		if math.Signbit(*res.Mentions.Change) {
			t.Fatal("Mentions.Change must be +0.0, not -0.0")
		}
		if len(res.Runs) != 3 {
			t.Fatalf("len(Runs) = %d, want 3", len(res.Runs))
		}
		assertFloatPtrEq(t, "Runs[0].MentionRate", res.Runs[0].MentionRate, 100.0)
		assertFloatPtrEq(t, "Runs[1].MentionRate", res.Runs[1].MentionRate, 100.0)
		assertFloatPtrNil(t, "Runs[2].MentionRate (unmatched spot run)", res.Runs[2].MentionRate)
		assertFloatPtrNil(t, "Runs[2].CitationRate (unmatched spot run)", res.Runs[2].CitationRate)
	})
}
