package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMigration00007_UpDownUp_AndTriggerImmutability(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("initial MigrateUp failed: %v", err)
	}
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	var prevVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(version_id), 0)
		FROM public.goose_db_version
		WHERE version_id < 7 AND is_applied = true
	`).Scan(&prevVersion); err != nil {
		t.Fatalf("query prevVersion: %v", err)
	}
	if prevVersion <= 0 {
		t.Fatalf("prevVersion = %d, want > 0", prevVersion)
	}

	if err := postgres.MigrateDownTo(ctx, dsn, prevVersion); err != nil {
		t.Fatalf("MigrateDownTo(%d) failed: %v", prevVersion, err)
	}

	aiTables := []string{
		"ai_trackers",
		"ai_prompts",
		"ai_runs",
		"ai_observations",
		"ai_sources",
		"ai_matches",
	}
	for _, tbl := range aiTables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check %s absence after down: %v", tbl, err)
		}
		if exists {
			t.Fatalf("expected public.%s to be dropped after MigrateDownTo(%d)", tbl, prevVersion)
		}
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after down: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after down = %d, want 2", schemaVersion)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}

	// Hard Gate G1 invariant: 00007 MUST NOT touch lab_schema_meta.schema_version.
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after up: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after migration 00007 = %d, want 2", schemaVersion)
	}

	var v7Applied int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 7 AND is_applied = true`).Scan(&v7Applied); err != nil {
		t.Fatalf("query goose_db_version for v7: %v", err)
	}
	if v7Applied != 1 {
		t.Fatalf("goose_db_version applied count for version 7 = %d, want 1", v7Applied)
	}

	for _, tbl := range aiTables {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check %s existence after up: %v", tbl, err)
		}
		if !exists {
			t.Fatalf("expected public.%s to exist after MigrateUp", tbl)
		}
	}

	// Zero phantom device column on ai_trackers and ai_runs.
	for _, tbl := range []string{"ai_trackers", "ai_runs"} {
		var hasDevice bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = $1 AND column_name = 'device'
			)
		`, tbl).Scan(&hasDevice); err != nil {
			t.Fatalf("check device column on %s: %v", tbl, err)
		}
		if hasDevice {
			t.Fatalf("public.%s must not have a device column", tbl)
		}
	}

	// Trigger immutability test: UPDATE ai_prompts SET text = ... must be rejected; topic/paused update must succeed.
	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain)
		VALUES ($1, 'AIVis Trigger Test', $2)
	`, projID, "aivis-trg-"+projID.String()[:8]+".example.com"); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})

	trackerID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.ai_trackers (id, project_id)
		VALUES ($1, $2)
	`, trackerID, projID); err != nil {
		t.Fatalf("insert tracker: %v", err)
	}
	promptID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.ai_prompts (id, project_id, tracker_id, topic, text)
		VALUES ($1, $2, $3, 'CRM', 'Best B2B CRM tools')
	`, promptID, projID, trackerID); err != nil {
		t.Fatalf("insert prompt: %v", err)
	}

	_, mutErr := pool.Exec(ctx, `UPDATE public.ai_prompts SET text = 'mutated' WHERE id = $1`, promptID)
	if mutErr == nil {
		t.Fatal("expected trigger to reject UPDATE ai_prompts SET text = 'mutated', got nil")
	}
	if !strings.Contains(mutErr.Error(), "ai_prompts.text is immutable") {
		t.Fatalf("trigger error = %q, want substring %q", mutErr.Error(), "ai_prompts.text is immutable")
	}

	if _, err := pool.Exec(ctx, `UPDATE public.ai_prompts SET topic = 'New', paused = TRUE WHERE id = $1`, promptID); err != nil {
		t.Fatalf("expected topic/paused update to succeed, got: %v", err)
	}
}

func TestAIVisRepo_ConstraintsCascadeAndConcurrency(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	repo := postgres.NewAIVisRepository(pool)

	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, brand_name, domain)
		VALUES ($1, 'Acme SaaS', 'Acme', $2)
	`, projID, "acme-"+projID.String()[:8]+".example.com"); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})

	// 1. Missing tracker returns (nil, nil).
	gotTracker, err := repo.GetTrackerByProject(ctx, projID)
	if err != nil || gotTracker != nil {
		t.Fatalf("GetTrackerByProject(missing) = (%v, %v), want (nil, nil)", gotTracker, err)
	}

	// 2. InsertTrackerIfAbsent creates once and ignores subsequent calls.
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	brandName := "Acme"
	brandDomain := "acme.example.com"
	created, tracker, err := repo.InsertTrackerIfAbsent(ctx, aivis.Tracker{
		ProjectID:         projID,
		TargetBrandName:   &brandName,
		TargetBrandDomain: &brandDomain,
		BrandAliases:      []string{"Acme Corp"},
		Competitors:       []aivis.TrackerCompetitor{{Name: "Beta", Domain: "beta.example.com", Aliases: []string{"BetaIO"}}},
		Enabled:           true,
		ActiveEngines:     []aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
		CountryCode:       "US",
		LocationCode:      2840,
		LanguageCode:      "en",
		ScheduleInterval:  aivis.ScheduleIntervalWeekly,
		CreatedAt:         now,
		UpdatedAt:         now,
	}, []aivis.Prompt{
		{Topic: "Analytics", Text: "Best B2B analytics platforms", CreatedAt: now, UpdatedAt: now},
	})
	if err != nil {
		t.Fatalf("InsertTrackerIfAbsent(1) failed: %v", err)
	}
	if !created || tracker.ID == uuid.Nil {
		t.Fatalf("InsertTrackerIfAbsent(1) created=%v id=%s, want created=true non-nil ID", created, tracker.ID)
	}

	created2, tracker2, err := repo.InsertTrackerIfAbsent(ctx, aivis.Tracker{
		ProjectID:        projID,
		Enabled:          false,
		ActiveEngines:    []aivis.Engine{aivis.EngineClaude},
		CountryCode:      "GB",
		LocationCode:     2826,
		LanguageCode:     "en",
		ScheduleInterval: aivis.ScheduleIntervalDaily,
		CreatedAt:        now.Add(time.Minute),
		UpdatedAt:        now.Add(time.Minute),
	}, []aivis.Prompt{
		{Topic: "Ignored", Text: "Should never be inserted", CreatedAt: now, UpdatedAt: now},
	})
	if err != nil {
		t.Fatalf("InsertTrackerIfAbsent(2) failed: %v", err)
	}
	if created2 || tracker2.ID != tracker.ID {
		t.Fatalf("InsertTrackerIfAbsent(2) created=%v id=%s, want false and %s", created2, tracker2.ID, tracker.ID)
	}

	// UpsertTracker + UpdateTrackerSchedule + SetTrackerSkipReason.
	tracker.BrandAliases = []string{"Acme Corp", "AcmeCloud"}
	tracker.UpdatedAt = now.Add(2 * time.Minute)
	upserted, err := repo.UpsertTracker(ctx, tracker)
	if err != nil {
		t.Fatalf("UpsertTracker failed: %v", err)
	}
	if upserted.ID != tracker.ID || len(upserted.BrandAliases) != 2 {
		t.Fatalf("UpsertTracker returned unexpected tracker: %+v", upserted)
	}

	schedID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.schedules (id, project_id, name, job_type, schedule_kind, interval_seconds, next_run_at)
		VALUES ($1, $2, 'aivis-weekly', 'ai_visibility_run', 'interval', 604800, $3)
	`, schedID, projID, now.Add(7*24*time.Hour)); err != nil {
		t.Fatalf("insert schedule: %v", err)
	}
	nextCheck := now.Add(7 * 24 * time.Hour)
	skipReason := "budget_cap"
	schedTracker, err := repo.UpdateTrackerSchedule(ctx, projID, true, aivis.ScheduleIntervalWeekly, &schedID, &nextCheck, &skipReason)
	if err != nil {
		t.Fatalf("UpdateTrackerSchedule failed: %v", err)
	}
	if schedTracker.ScheduleID == nil || *schedTracker.ScheduleID != schedID || schedTracker.LastSkipReason == nil || *schedTracker.LastSkipReason != skipReason {
		t.Fatalf("UpdateTrackerSchedule mismatch: %+v", schedTracker)
	}
	if err := repo.SetTrackerSkipReason(ctx, projID, nil); err != nil {
		t.Fatalf("SetTrackerSkipReason(nil) failed: %v", err)
	}

	// 3. ApplyPromptMutations: immutable text edit, archived restore, duplicate conflict.
	initialPrompts, err := repo.ListPrompts(ctx, tracker.ID, false)
	if err != nil || len(initialPrompts) != 1 {
		t.Fatalf("ListPrompts initial = (%d, %v), want 1", len(initialPrompts), err)
	}
	p1 := initialPrompts[0]

	// Add second prompt + duplicate of p1 (silently skipped).
	mutAdd, err := repo.ApplyPromptMutations(ctx, projID, tracker.ID, []aivis.PromptMutationOp{
		{Text: "Top enterprise observability SaaS", Topic: "Observability", Paused: false},
		{Text: p1.Text, Topic: "Analytics", Paused: false},
	}, nil, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("ApplyPromptMutations(add) failed: %v", err)
	}
	if mutAdd.Created != 1 || mutAdd.Skipped != 1 {
		t.Fatalf("mutAdd = %+v, want Created=1 Skipped=1", mutAdd)
	}

	promptsAfterAdd, err := repo.ListPrompts(ctx, tracker.ID, false)
	if err != nil || len(promptsAfterAdd) != 2 {
		t.Fatalf("ListPrompts after add = (%d, %v), want 2", len(promptsAfterAdd), err)
	}
	var p2 aivis.Prompt
	for _, pr := range promptsAfterAdd {
		if pr.ID != p1.ID {
			p2 = pr
		}
	}

	// In-place topic/paused edit when text is identical.
	mutMeta, err := repo.ApplyPromptMutations(ctx, projID, tracker.ID, []aivis.PromptMutationOp{
		{ID: &p1.ID, Text: p1.Text, Topic: "BI Analytics", Paused: true},
	}, nil, now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("ApplyPromptMutations(meta edit) failed: %v", err)
	}
	if mutMeta.Updated != 1 || mutMeta.Archived != 0 {
		t.Fatalf("mutMeta = %+v, want Updated=1 Archived=0", mutMeta)
	}

	// Editing p1.text to match active p2.text must return CodeDuplicatePrompt (domain.ErrConflict).
	_, dupErr := repo.ApplyPromptMutations(ctx, projID, tracker.ID, []aivis.PromptMutationOp{
		{ID: &p1.ID, Text: p2.Text, Topic: "Observability", Paused: false},
	}, nil, now.Add(5*time.Minute))
	if !errors.Is(dupErr, domain.ErrConflict) {
		t.Fatalf("duplicate edit err = %v, want domain.ErrConflict", dupErr)
	}
	var dupAIErr *aivis.AiVisibilityError
	if !errors.As(dupErr, &dupAIErr) || dupAIErr.Code != aivis.CodeDuplicatePrompt {
		t.Fatalf("duplicate edit AiVisibilityError = %+v, want Code=%q", dupAIErr, aivis.CodeDuplicatePrompt)
	}

	// Immutable text edit on p1: archives p1 and creates replacement with replaces_prompt_id == p1.ID.
	mutText, err := repo.ApplyPromptMutations(ctx, projID, tracker.ID, []aivis.PromptMutationOp{
		{ID: &p1.ID, Text: "Best B2B analytics platforms for SaaS", Topic: "BI Analytics", Paused: false},
	}, nil, now.Add(6*time.Minute))
	if err != nil {
		t.Fatalf("ApplyPromptMutations(text edit) failed: %v", err)
	}
	if mutText.Archived != 1 || len(mutText.Prompts) != 1 {
		t.Fatalf("mutText = %+v, want Archived=1 and 1 replacement prompt", mutText)
	}
	p1Archived, err := repo.GetPrompt(ctx, projID, p1.ID)
	if err != nil {
		t.Fatalf("GetPrompt(p1) failed: %v", err)
	}
	if p1Archived.ArchivedAt == nil || p1Archived.Text != "Best B2B analytics platforms" {
		t.Fatalf("p1 after text edit = %+v, want archived_at != nil and original text intact", p1Archived)
	}
	p3 := mutText.Prompts[0]
	if p3.ID == p1.ID || p3.ReplacesPromptID == nil || *p3.ReplacesPromptID != p1.ID {
		t.Fatalf("replacement prompt p3 = %+v, want new ID and replaces_prompt_id == %s", p3, p1.ID)
	}

	// Re-adding p1's archived text restores p1 seamlessly.
	mutRestore, err := repo.ApplyPromptMutations(ctx, projID, tracker.ID, []aivis.PromptMutationOp{
		{Text: p1.Text, Topic: "Restored Analytics", Paused: false},
	}, nil, now.Add(7*time.Minute))
	if err != nil {
		t.Fatalf("ApplyPromptMutations(restore) failed: %v", err)
	}
	if mutRestore.Restored != 1 || len(mutRestore.Prompts) != 1 || mutRestore.Prompts[0].ID != p1.ID || mutRestore.Prompts[0].ArchivedAt != nil {
		t.Fatalf("mutRestore = %+v, want p1 (%s) restored with archived_at == nil", mutRestore, p1.ID)
	}

	// 4. CreateRunWithObservations + concurrent active run conflict + job reconciliation state.
	run1, err := repo.CreateRunWithObservations(ctx, aivis.Run{
		ProjectID:          projID,
		TrackerID:          tracker.ID,
		Trigger:            aivis.RunTriggerScheduled,
		Status:             aivis.RunStatusQueued,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT, aivis.EngineGemini},
		EvaluatorMode:      "local",
		LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
		CreatedAt:          now.Add(10 * time.Minute),
	}, []aivis.Observation{
		{PromptID: p3.ID, Engine: aivis.EngineChatGPT, Branded: false},
		{PromptID: p3.ID, Engine: aivis.EngineGemini, Branded: false},
	})
	if err != nil {
		t.Fatalf("CreateRunWithObservations(run1) failed: %v", err)
	}
	if run1.ExpectedCount != 2 || run1.PendingCount != 2 {
		t.Fatalf("run1 counts = expected:%d pending:%d, want 2/2", run1.ExpectedCount, run1.PendingCount)
	}

	// Second concurrent active run must fail with domain.ErrConflict + CodeRunInProgress carrying run1.ID.
	_, conflictErr := repo.CreateRunWithObservations(ctx, aivis.Run{
		ProjectID:          projID,
		TrackerID:          tracker.ID,
		Trigger:            aivis.RunTriggerManual,
		Status:             aivis.RunStatusQueued,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
		EvaluatorMode:      "local",
		LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
		CreatedAt:          now.Add(11 * time.Minute),
	}, nil)
	if !errors.Is(conflictErr, domain.ErrConflict) {
		t.Fatalf("concurrent run err = %v, want domain.ErrConflict", conflictErr)
	}
	var runConflictErr *aivis.AiVisibilityError
	if !errors.As(conflictErr, &runConflictErr) || runConflictErr.Code != aivis.CodeRunInProgress || runConflictErr.RunID == nil || *runConflictErr.RunID != run1.ID {
		t.Fatalf("concurrent run AiVisibilityError = %+v, want Code=%q RunID=%s", runConflictErr, aivis.CodeRunInProgress, run1.ID)
	}

	// Attach a real job row and inspect GetActiveRun.
	jobID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.jobs (id, project_id, job_type, status)
		VALUES ($1, $2, 'ai_visibility_run', 'queued')
	`, jobID, projID); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	if err := repo.AttachRunJob(ctx, run1.ID, jobID); err != nil {
		t.Fatalf("AttachRunJob failed: %v", err)
	}
	activeState, err := repo.GetActiveRun(ctx, projID)
	if err != nil || activeState == nil || activeState.Run.ID != run1.ID || activeState.JobStatus == nil || *activeState.JobStatus != "queued" {
		t.Fatalf("GetActiveRun = (%+v, %v), want run1 with job_status=queued", activeState, err)
	}
	transitioned, err := repo.TransitionRunToRunning(ctx, run1.ID)
	if err != nil || !transitioned {
		t.Fatalf("TransitionRunToRunning(queued) = (%v, %v), want (true, nil)", transitioned, err)
	}

	// 5. Cross-column CHECK constraints on ai_observations and ai_matches.
	obsList, err := repo.ListRunObservations(ctx, projID, run1.ID)
	if err != nil || len(obsList) != 2 {
		t.Fatalf("ListRunObservations = (%d, %v), want 2", len(obsList), err)
	}
	obs1, obs2 := obsList[0], obsList[1]

	assertPGCheck := func(name, query string, args ...any) {
		t.Helper()
		_, execErr := pool.Exec(ctx, query, args...)
		if execErr == nil {
			t.Fatalf("CHECK case %q succeeded unexpectedly", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(execErr, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("CHECK case %q err = %v, want SQLSTATE 23514", name, execErr)
		}
	}

	assertPGCheck("obs_pending_with_outcome", `
		INSERT INTO public.ai_observations (id, project_id, run_id, prompt_id, engine, branded, collection_status, outcome_status)
		VALUES ($1, $2, $3, $4, 'claude', FALSE, 'pending', 'answered')
	`, uuid.New(), projID, run1.ID, p3.ID)
	assertPGCheck("match_prose_with_mentioned_false", `
		INSERT INTO public.ai_matches (id, project_id, observation_id, brand_name, brand_domain, is_target_brand, mentioned, cited, match_source)
		VALUES ($1, $2, $3, 'Acme', 'acme.example.com', TRUE, FALSE, FALSE, 'prose')
	`, uuid.New(), projID, obs1.ID)

	// 6. PersistObservationEvidence + RecomputeRunCounts + FailPendingObservations + late-read promotion.
	if err := repo.SetObservationExternalTaskID(ctx, obs2.ID, "dfs-task-2", now.Add(12*time.Minute)); err != nil {
		t.Fatalf("SetObservationExternalTaskID failed: %v", err)
	}
	rawMD := "Acme\x00 is great [Acme](https://acme.example.com)"
	cleanTxt := "Acme is great Acme"
	title := "Acme\x00 Docs"
	offset := 0
	if err := repo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:         projID,
		ObservationID:     obs1.ID,
		CollectionStatus:  aivis.CollectionStatusCompleted,
		OutcomeStatus:     aivis.OutcomeStatusAnswered,
		RawAnswerMarkdown: &rawMD,
		CleanedAnswerText: &cleanTxt,
		RawMetadataJSON:   json.RawMessage(`{"note":"ok\u0000"}`),
		CollectedAt:       now.Add(13 * time.Minute),
		Sources: []aivis.Source{
			{URL: "https://acme.example.com/docs", Domain: "acme.example.com", Title: &title, Rank: 1, SourceOrigin: aivis.SourceOriginReference},
		},
		Matches: []aivis.Match{
			{
				BrandName:          "Acme",
				BrandDomain:        "acme.example.com",
				IsTargetBrand:      true,
				Mentioned:          true,
				Cited:              true,
				MatchSource:        aivis.MatchSourceBoth,
				FirstMentionOffset: &offset,
				HighlightSpans:     []domain.AIVisibilityTextSpan{{Start: 0, End: 4}},
			},
			{
				BrandName:     "Beta",
				BrandDomain:   "beta.example.com",
				IsTargetBrand: false,
				Mentioned:     false,
				Cited:         false,
				MatchSource:   aivis.MatchSourceNone,
			},
		},
	}); err != nil {
		t.Fatalf("PersistObservationEvidence(obs1) failed: %v", err)
	}

	// Fail remaining pending obs2 (simulating 30m finalize_initial NOT_ARRIVED), then finalize run1.
	failedCount, err := repo.FailPendingObservations(ctx, run1.ID, "NOT_ARRIVED", "timed out", now.Add(40*time.Minute))
	if err != nil || failedCount != 1 {
		t.Fatalf("FailPendingObservations = (%d, %v), want (1, nil)", failedCount, err)
	}
	run1Partial, err := repo.RecomputeRunCounts(ctx, run1.ID, "local", false, true, now.Add(40*time.Minute))
	if err != nil {
		t.Fatalf("RecomputeRunCounts(finalize) failed: %v", err)
	}
	if run1Partial.Status != aivis.RunStatusPartial || run1Partial.AnsweredCount != 1 || run1Partial.FailedCount != 1 || run1Partial.PendingCount != 0 || run1Partial.ExpectedCount != 2 {
		t.Fatalf("run1Partial = %+v, want partial 1 answered / 1 failed / 0 pending / 2 expected", run1Partial)
	}
	if run1Partial.AnsweredCount+run1Partial.NoAnswerCount+run1Partial.FailedCount+run1Partial.PendingCount != run1Partial.ExpectedCount {
		t.Fatal("run count conservation invariant violated")
	}

	// Once run1 is terminal (partial), a second run on the same tracker MUST now succeed!
	run2, err := repo.CreateRunWithObservations(ctx, aivis.Run{
		ProjectID:          projID,
		TrackerID:          tracker.ID,
		Trigger:            aivis.RunTriggerManual,
		Status:             aivis.RunStatusQueued,
		CountryCode:        "US",
		LocationCode:       2840,
		LanguageCode:       "en",
		EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
		EvaluatorMode:      "local",
		LateReadDeadlineAt: now.Add(24 * time.Hour),
		CreatedAt:          now.Add(45 * time.Minute),
	}, []aivis.Observation{
		{PromptID: p2.ID, Engine: aivis.EngineChatGPT, Branded: false},
	})
	if err != nil {
		t.Fatalf("CreateRunWithObservations(run2 after run1 partial) failed: %v", err)
	}

	// GetLatestScheduledRun ignores manual run2 and returns scheduled run1.
	latestSched, err := repo.GetLatestScheduledRun(ctx, projID)
	if err != nil || latestSched == nil || latestSched.ID != run1.ID {
		t.Fatalf("GetLatestScheduledRun = (%+v, %v), want run1 (%s)", latestSched, err, run1.ID)
	}
	hasSched, err := repo.HasScheduledOrBaselineRun(ctx, projID)
	if err != nil || !hasSched {
		t.Fatalf("HasScheduledOrBaselineRun = (%v, %v), want true", hasSched, err)
	}

	// Late-read backfill on obs2 promotes run1 from partial -> completed.
	if err := repo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
		ProjectID:        projID,
		ObservationID:    obs2.ID,
		CollectionStatus: aivis.CollectionStatusCompleted,
		OutcomeStatus:    aivis.OutcomeStatusNoAnswer,
		RawMetadataJSON:  json.RawMessage(`{}`),
		CollectedAt:      now.Add(70 * time.Minute),
	}); err != nil {
		t.Fatalf("PersistObservationEvidence(obs2 late backfill) failed: %v", err)
	}
	run1Completed, err := repo.RecomputeRunCounts(ctx, run1.ID, "local", false, false, now.Add(70*time.Minute))
	if err != nil {
		t.Fatalf("RecomputeRunCounts(late backfill) failed: %v", err)
	}
	if run1Completed.Status != aivis.RunStatusCompleted || run1Completed.AnsweredCount != 1 || run1Completed.NoAnswerCount != 1 || run1Completed.FailedCount != 0 {
		t.Fatalf("run1Completed = %+v, want completed 1 answered / 1 no_answer / 0 failed", run1Completed)
	}

	// QueryResults, GetObservationDetail, ListObservationSources, ListObservationMatches, ListTrendObservations.
	rows, total, err := repo.QueryResults(ctx, aivis.ResultsQueryFilter{
		ProjectID: projID,
		RunID:     &run1.ID,
		Branded:   "neutral",
		Limit:     10,
	})
	if err != nil || total != 2 || len(rows) != 2 {
		t.Fatalf("QueryResults = (len=%d, total=%d, err=%v), want 2/2/nil", len(rows), total, err)
	}
	detail, err := repo.GetObservationDetail(ctx, projID, obs1.ID)
	if err != nil || len(detail.Sources) != 1 || len(detail.Matches) != 2 {
		t.Fatalf("GetObservationDetail = (sources=%d, matches=%d, err=%v), want 1/2/nil", len(detail.Sources), len(detail.Matches), err)
	}
	if detail.Observation.RawAnswerMarkdown == nil || strings.Contains(*detail.Observation.RawAnswerMarkdown, "\x00") {
		t.Fatalf("NUL byte not sanitized in raw_answer_markdown: %+v", detail.Observation.RawAnswerMarkdown)
	}
	srcMap, err := repo.ListObservationSources(ctx, []uuid.UUID{obs1.ID, obs2.ID})
	if err != nil || len(srcMap[obs1.ID]) != 1 {
		t.Fatalf("ListObservationSources = (%+v, %v), want 1 source for obs1", srcMap, err)
	}
	matchMap, err := repo.ListObservationMatches(ctx, []uuid.UUID{obs1.ID, obs2.ID})
	if err != nil || len(matchMap[obs1.ID]) != 2 {
		t.Fatalf("ListObservationMatches = (%+v, %v), want 2 matches for obs1", matchMap, err)
	}
	trendRuns, trendObs, err := repo.ListTrendObservations(ctx, projID, now, 400, "neutral")
	if err != nil || len(trendRuns) != 1 || trendRuns[0].ID != run1.ID || len(trendObs) != 2 {
		t.Fatalf("ListTrendObservations = (runs=%d, obs=%d, err=%v), want 1 finished run (run1) and 2 obs", len(trendRuns), len(trendObs), err)
	}

	// ReplaceObservationMatches (re-evaluation replay) -> flips obs1 into a competitor gap.
	if err := repo.ReplaceObservationMatches(ctx, projID, obs1.ID, []aivis.Match{
		{
			BrandName:     "Acme",
			BrandDomain:   "acme.example.com",
			IsTargetBrand: true,
			Mentioned:     false,
			Cited:         false,
			MatchSource:   aivis.MatchSourceNone,
		},
		{
			BrandName:     "Beta",
			BrandDomain:   "beta.example.com",
			IsTargetBrand: false,
			Mentioned:     true,
			Cited:         false,
			MatchSource:   aivis.MatchSourceProse,
		},
	}); err != nil {
		t.Fatalf("ReplaceObservationMatches failed: %v", err)
	}
	gapRows, gapTotal, err := repo.QueryResults(ctx, aivis.ResultsQueryFilter{
		ProjectID:     projID,
		RunID:         &run1.ID,
		CompetitorGap: true,
		Limit:         10,
	})
	if err != nil || gapTotal != 1 || len(gapRows) != 1 || gapRows[0].Observation.ID != obs1.ID {
		t.Fatalf("QueryResults(competitor_gap) = (len=%d, total=%d, err=%v), want 1 row (obs1)", len(gapRows), gapTotal, err)
	}

	// Cross-project / missing GetRun returns CodeRunNotFound wrapping domain.ErrNotFound.
	_, missingRunErr := repo.GetRun(ctx, uuid.New(), run1.ID)
	if !errors.Is(missingRunErr, domain.ErrNotFound) {
		t.Fatalf("cross-project GetRun err = %v, want domain.ErrNotFound", missingRunErr)
	}
	var missingAIErr *aivis.AiVisibilityError
	if !errors.As(missingRunErr, &missingAIErr) || missingAIErr.Code != aivis.CodeRunNotFound {
		t.Fatalf("cross-project GetRun AiVisibilityError = %+v, want Code=%q", missingAIErr, aivis.CodeRunNotFound)
	}
	allRuns, err := repo.ListRuns(ctx, projID, 10)
	if err != nil || len(allRuns) != 2 || allRuns[0].ID != run2.ID {
		t.Fatalf("ListRuns = (len=%d, err=%v), want 2 runs newest-first (run2 first)", len(allRuns), err)
	}
	// TransitionRunToRunning returns false for already-completed run1.
	stillActive, err := repo.TransitionRunToRunning(ctx, run1.ID)
	if err != nil || stillActive {
		t.Fatalf("TransitionRunToRunning(completed) = (%v, %v), want (false, nil)", stillActive, err)
	}
	// Archive via archiveIDs.
	mutArch, err := repo.ApplyPromptMutations(ctx, projID, tracker.ID, nil, []uuid.UUID{p2.ID}, now.Add(80*time.Minute))
	if err != nil || mutArch.Archived != 1 {
		t.Fatalf("ApplyPromptMutations(archiveIDs) = (%+v, %v), want Archived=1", mutArch, err)
	}

	// 7. ON DELETE CASCADE from projects removes all 6 ai_* tables' rows for this project.
	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	for _, tbl := range []string{"ai_trackers", "ai_prompts", "ai_runs", "ai_observations", "ai_sources", "ai_matches"} {
		var cnt int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.`+tbl+` WHERE project_id = $1`, projID).Scan(&cnt); err != nil {
			t.Fatalf("count %s after cascade delete: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("public.%s still has %d rows for deleted project %s (expected ON DELETE CASCADE)", tbl, cnt, projID)
		}
	}
}

func TestAIVisRepo_ApplyPromptMutations_SerializedAndMissingTracker(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 10)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	repo := postgres.NewAIVisRepository(pool)

	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, brand_name, domain)
		VALUES ($1, 'AIVis Concurrency PG', 'Acme', $2)
	`, projID, "aivis-conc-"+projID.String()[:8]+".example.com"); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})

	now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)

	tracker, err := repo.UpsertTracker(ctx, aivis.Tracker{
		ProjectID:        projID,
		Enabled:          true,
		ActiveEngines:    []aivis.Engine{aivis.EngineChatGPT},
		CountryCode:      "US",
		LocationCode:     2840,
		LanguageCode:     "en",
		ScheduleInterval: aivis.ScheduleIntervalWeekly,
		CreatedAt:        now,
		UpdatedAt:        now,
	})
	if err != nil {
		t.Fatalf("UpsertTracker failed: %v", err)
	}

	t.Run("missing_tracker_returns_not_found_on_empty_batch", func(t *testing.T) {
		if _, err := repo.ApplyPromptMutations(ctx, projID, uuid.New(), nil, nil, now); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("ApplyPromptMutations(nonexistent tracker, empty batch) err = %v, want domain.ErrNotFound", err)
		}
		if _, err := repo.ApplyPromptMutations(ctx, uuid.New(), tracker.ID, nil, nil, now); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("ApplyPromptMutations(wrong project, empty batch) err = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("concurrent_bulk_adds_serialize_without_duplicate_error", func(t *testing.T) {
		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, workers)
		results := make([]aivis.PromptMutationResult, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx], errs[idx] = repo.ApplyPromptMutations(ctx, projID, tracker.ID, []aivis.PromptMutationOp{
					{Text: "Concurrent serialized B2B GEO prompt", Topic: "Security", Paused: false},
				}, nil, now.Add(time.Duration(idx)*time.Second))
			}(i)
		}
		close(start)
		wg.Wait()

		var totalCreated, totalSkipped int
		for i, wErr := range errs {
			if wErr != nil {
				t.Fatalf("concurrent worker %d failed unexpectedly: %v", i, wErr)
			}
			totalCreated += results[i].Created
			totalSkipped += results[i].Skipped
		}
		if totalCreated != 1 || totalSkipped != workers-1 {
			t.Fatalf("concurrent totals = created:%d skipped:%d, want created:1 skipped:%d", totalCreated, totalSkipped, workers-1)
		}
	})

	t.Run("batch_loads_deduplicate_cross_chunk_observation_ids", func(t *testing.T) {
		prompts, err := repo.ListPrompts(ctx, tracker.ID, false)
		if err != nil || len(prompts) == 0 {
			t.Fatalf("ListPrompts = (len=%d, err=%v), want >= 1", len(prompts), err)
		}
		run, err := repo.CreateRunWithObservations(ctx, aivis.Run{
			ProjectID:          projID,
			TrackerID:          tracker.ID,
			Trigger:            aivis.RunTriggerManual,
			Status:             aivis.RunStatusQueued,
			CountryCode:        "US",
			LocationCode:       2840,
			LanguageCode:       "en",
			EnginesSnapshot:    []aivis.Engine{aivis.EngineChatGPT},
			EvaluatorMode:      "local",
			LateReadDeadlineAt: now.Add(aivis.LateReadWindow),
			CreatedAt:          now,
		}, []aivis.Observation{
			{PromptID: prompts[0].ID, Engine: aivis.EngineChatGPT, Branded: false},
		})
		if err != nil {
			t.Fatalf("CreateRunWithObservations: %v", err)
		}
		obsList, err := repo.ListRunObservations(ctx, projID, run.ID)
		if err != nil || len(obsList) != 1 {
			t.Fatalf("ListRunObservations: len=%d err=%v", len(obsList), err)
		}
		obsID := obsList[0].ID
		rawMD := "Acme security platform"
		cleanTxt := "Acme security platform"
		if err := repo.PersistObservationEvidence(ctx, aivis.ObservationEvidenceInput{
			ProjectID:         projID,
			ObservationID:     obsID,
			CollectionStatus:  aivis.CollectionStatusCompleted,
			OutcomeStatus:     aivis.OutcomeStatusAnswered,
			RawAnswerMarkdown: &rawMD,
			CleanedAnswerText: &cleanTxt,
			RawMetadataJSON:   json.RawMessage(`{}`),
			CollectedAt:       now.Add(time.Minute),
			Sources: []aivis.Source{
				{URL: "https://acme.example.com/security", Domain: "acme.example.com", Rank: 1, SourceOrigin: aivis.SourceOriginReference},
			},
			Matches: []aivis.Match{
				{BrandName: "Acme", BrandDomain: "acme.example.com", IsTargetBrand: true, Mentioned: true, Cited: true, MatchSource: aivis.MatchSourceBoth},
			},
		}); err != nil {
			t.Fatalf("PersistObservationEvidence: %v", err)
		}

		dupIDs := make([]uuid.UUID, 505)
		dupIDs[0] = obsID
		for i := 1; i < 504; i++ {
			dupIDs[i] = uuid.New()
		}
		dupIDs[504] = obsID

		srcMap, err := repo.ListObservationSources(ctx, dupIDs)
		if err != nil {
			t.Fatalf("ListObservationSources(dupIDs): %v", err)
		}
		if len(srcMap[obsID]) != 1 {
			t.Fatalf("len(srcMap[obsID]) = %d, want 1", len(srcMap[obsID]))
		}
		matchMap, err := repo.ListObservationMatches(ctx, dupIDs)
		if err != nil {
			t.Fatalf("ListObservationMatches(dupIDs): %v", err)
		}
		if len(matchMap[obsID]) != 1 {
			t.Fatalf("len(matchMap[obsID]) = %d, want 1", len(matchMap[obsID]))
		}
	})
}
