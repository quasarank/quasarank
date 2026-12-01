package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/aivis"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	aivisDefaultListRunsLimit = 20
	aivisMaxListRunsLimit     = 400
	aivisDefaultTrendMaxRuns  = 400
	aivisHistoryMaxRuns       = 50
	aivisSQLiteInChunkSize    = 500
)

const aivisTrackerSelectCols = `
	id, project_id, target_brand_name, target_brand_domain,
	brand_aliases, competitors_json, enabled, active_engines,
	country_code, location_code, language_code, schedule_interval,
	schedule_id, next_check_at, last_skip_reason, created_at, updated_at
`

const aivisPromptSelectCols = `
	id, project_id, tracker_id, topic, text, paused,
	archived_at, replaces_prompt_id, created_at, updated_at
`

const aivisRunSelectCols = `
	id, project_id, tracker_id, job_id, trigger, status,
	country_code, location_code, language_code, engines_snapshot,
	expected_count, answered_count, no_answer_count, failed_count, pending_count,
	engine_counts_json, evaluator_mode, evaluator_degraded,
	late_read_deadline_at, created_at, completed_at
`

const aivisRunSelectColsPrefixed = `
	r.id, r.project_id, r.tracker_id, r.job_id, r.trigger, r.status,
	r.country_code, r.location_code, r.language_code, r.engines_snapshot,
	r.expected_count, r.answered_count, r.no_answer_count, r.failed_count, r.pending_count,
	r.engine_counts_json, r.evaluator_mode, r.evaluator_degraded,
	r.late_read_deadline_at, r.created_at, r.completed_at
`

const aivisObservationSelectCols = `
	id, project_id, run_id, prompt_id, engine, branded,
	collection_status, outcome_status, external_task_id, model_name,
	raw_answer_markdown, cleaned_answer_text, raw_metadata_json,
	error_code, error_message, collected_at, created_at, updated_at
`

const aivisObservationSelectColsPrefixed = `
	o.id, o.project_id, o.run_id, o.prompt_id, o.engine, o.branded,
	o.collection_status, o.outcome_status, o.external_task_id, o.model_name,
	o.raw_answer_markdown, o.cleaned_answer_text, o.raw_metadata_json,
	o.error_code, o.error_message, o.collected_at, o.created_at, o.updated_at
`

// AIVisRepository implements aivis.Repository over SQLite WAL.
type AIVisRepository struct {
	db *DB
}

var _ aivis.Repository = (*AIVisRepository)(nil)

// NewAIVisRepository constructs a SQLite-backed aivis.Repository.
func NewAIVisRepository(db *DB) aivis.Repository {
	return &AIVisRepository{db: db}
}

func aivisNowOrUTC(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func aivisBoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func aivisNullableUUID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

func aivisParseNullableUUID(ns sql.NullString) (*uuid.UUID, error) {
	if !ns.Valid {
		return nil, nil
	}
	id, err := uuid.Parse(ns.String)
	if err != nil {
		return nil, fmt.Errorf("%w: parse uuid %q: %v", domain.ErrDatabase, ns.String, err)
	}
	return &id, nil
}

func aivisSanitizeAliases(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, domain.SanitizeNUL(s))
	}
	return out
}

func aivisSanitizeCompetitors(in []aivis.TrackerCompetitor) []aivis.TrackerCompetitor {
	out := make([]aivis.TrackerCompetitor, 0, len(in))
	for _, c := range in {
		clean := aivis.TrackerCompetitor{
			Name:   domain.SanitizeNUL(c.Name),
			Domain: domain.SanitizeNUL(c.Domain),
		}
		if len(c.Aliases) > 0 {
			clean.Aliases = aivisSanitizeAliases(c.Aliases)
		}
		out = append(out, clean)
	}
	return out
}

func aivisSanitizeEngines(in []aivis.Engine) []aivis.Engine {
	out := make([]aivis.Engine, 0, len(in))
	for _, e := range in {
		out = append(out, aivis.Engine(domain.SanitizeNUL(string(e))))
	}
	return out
}

func aivisMarshalJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(domain.SanitizeNULJSON(raw)), nil
}

func aivisSanitizeRawObject(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	return string(domain.SanitizeNULJSON(trimmed))
}

func aivisComputeInitialRunCounts(engines []aivis.Engine, obs []aivis.Observation) (int, int, int, int, int, map[aivis.Engine]aivis.EngineRunCounts) {
	byEngine := make(map[aivis.Engine]aivis.EngineRunCounts, len(engines))
	for _, e := range engines {
		byEngine[e] = aivis.EngineRunCounts{}
	}
	var expected, answered, noAnswer, failed, pending int
	for _, o := range obs {
		cs := o.CollectionStatus
		if cs == "" {
			cs = aivis.CollectionStatusPending
		}
		c := byEngine[o.Engine]
		c.Expected++
		expected++
		switch cs {
		case aivis.CollectionStatusPending:
			c.Pending++
			pending++
		case aivis.CollectionStatusCompleted:
			if o.OutcomeStatus != nil && *o.OutcomeStatus == aivis.OutcomeStatusNoAnswer {
				c.NoAnswer++
				noAnswer++
			} else {
				c.Answered++
				answered++
			}
		case aivis.CollectionStatusFailed:
			c.Failed++
			failed++
		}
		byEngine[o.Engine] = c
	}
	return expected, answered, noAnswer, failed, pending, byEngine
}

func aivisPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func aivisDedupeUUIDs(ids []uuid.UUID) []uuid.UUID {
	if len(ids) <= 1 {
		return ids
	}
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func mapAIVisSQLiteError(err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	mapped := MapError(err, notFoundMsg)
	if errors.Is(mapped, domain.ErrConflict) {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "ai_prompts.tracker_id") && strings.Contains(msg, "ai_prompts.text"):
			return aivis.ErrDuplicatePrompt("")
		case strings.Contains(msg, "ai_runs.tracker_id"):
			return aivis.NewRunInProgressError(uuid.Nil, "")
		}
	}
	return mapped
}

func scanAIVisTracker(row rowScanner) (aivis.Tracker, error) {
	var (
		idStr, projIDStr string
		targetName       sql.NullString
		targetDomain     sql.NullString
		aliasesStr       string
		competitorsStr   string
		enabledInt       int
		enginesStr       string
		countryCode      string
		locationCode     int
		languageCode     string
		intervalStr      string
		scheduleID       sql.NullString
		nextCheckAt      sql.NullString
		lastSkipReason   sql.NullString
		createdStr       string
		updatedStr       string
	)
	if err := row.Scan(
		&idStr,
		&projIDStr,
		&targetName,
		&targetDomain,
		&aliasesStr,
		&competitorsStr,
		&enabledInt,
		&enginesStr,
		&countryCode,
		&locationCode,
		&languageCode,
		&intervalStr,
		&scheduleID,
		&nextCheckAt,
		&lastSkipReason,
		&createdStr,
		&updatedStr,
	); err != nil {
		return aivis.Tracker{}, err
	}

	id, err := uuid.Parse(idStr)
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: parse tracker id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	schedPtr, err := aivisParseNullableUUID(scheduleID)
	if err != nil {
		return aivis.Tracker{}, err
	}
	nextPtr, err := ParseNullTime(nextCheckAt)
	if err != nil {
		return aivis.Tracker{}, err
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return aivis.Tracker{}, err
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return aivis.Tracker{}, err
	}

	aliases := make([]string, 0)
	if aliasesStr != "" {
		if err := json.Unmarshal([]byte(aliasesStr), &aliases); err != nil {
			return aivis.Tracker{}, fmt.Errorf("%w: unmarshal brand_aliases: %v", domain.ErrDatabase, err)
		}
		if aliases == nil {
			aliases = make([]string, 0)
		}
	}
	competitors := make([]aivis.TrackerCompetitor, 0)
	if competitorsStr != "" {
		if err := json.Unmarshal([]byte(competitorsStr), &competitors); err != nil {
			return aivis.Tracker{}, fmt.Errorf("%w: unmarshal competitors_json: %v", domain.ErrDatabase, err)
		}
		if competitors == nil {
			competitors = make([]aivis.TrackerCompetitor, 0)
		}
	}
	engines := make([]aivis.Engine, 0)
	if enginesStr != "" {
		if err := json.Unmarshal([]byte(enginesStr), &engines); err != nil {
			return aivis.Tracker{}, fmt.Errorf("%w: unmarshal active_engines: %v", domain.ErrDatabase, err)
		}
		if engines == nil {
			engines = make([]aivis.Engine, 0)
		}
	}

	return aivis.Tracker{
		ID:                id,
		ProjectID:         projID,
		TargetBrandName:   nullStringPtr(targetName),
		TargetBrandDomain: nullStringPtr(targetDomain),
		BrandAliases:      aliases,
		Competitors:       competitors,
		Enabled:           enabledInt != 0,
		ActiveEngines:     engines,
		CountryCode:       countryCode,
		LocationCode:      locationCode,
		LanguageCode:      languageCode,
		ScheduleInterval:  aivis.ScheduleInterval(intervalStr),
		ScheduleID:        schedPtr,
		NextCheckAt:       nextPtr,
		LastSkipReason:    nullStringPtr(lastSkipReason),
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
	}, nil
}

func scanAIVisPrompt(row rowScanner) (aivis.Prompt, error) {
	var (
		idStr, projIDStr, trackerIDStr string
		topic, text                    string
		pausedInt                      int
		archivedAt                     sql.NullString
		replacesID                     sql.NullString
		createdStr, updatedStr         string
	)
	if err := row.Scan(
		&idStr,
		&projIDStr,
		&trackerIDStr,
		&topic,
		&text,
		&pausedInt,
		&archivedAt,
		&replacesID,
		&createdStr,
		&updatedStr,
	); err != nil {
		return aivis.Prompt{}, err
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return aivis.Prompt{}, fmt.Errorf("%w: parse prompt id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return aivis.Prompt{}, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	trackerID, err := uuid.Parse(trackerIDStr)
	if err != nil {
		return aivis.Prompt{}, fmt.Errorf("%w: parse tracker_id %q: %v", domain.ErrDatabase, trackerIDStr, err)
	}
	archPtr, err := ParseNullTime(archivedAt)
	if err != nil {
		return aivis.Prompt{}, err
	}
	repPtr, err := aivisParseNullableUUID(replacesID)
	if err != nil {
		return aivis.Prompt{}, err
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return aivis.Prompt{}, err
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return aivis.Prompt{}, err
	}

	return aivis.Prompt{
		ID:               id,
		ProjectID:        projID,
		TrackerID:        trackerID,
		Topic:            topic,
		Text:             text,
		Paused:           pausedInt != 0,
		ArchivedAt:       archPtr,
		ReplacesPromptID: repPtr,
		CreatedAt:        createdAt,
		UpdatedAt:        updatedAt,
	}, nil
}

func scanAIVisRun(row rowScanner) (aivis.Run, error) {
	var (
		idStr, projIDStr, trackerIDStr string
		jobID                          sql.NullString
		trigger, status                string
		countryCode                    string
		locationCode                   int
		languageCode                   string
		enginesStr                     string
		expected, answered, noAnswer   int
		failed, pending                int
		engineCountsStr                string
		evalMode                       string
		evalDegradedInt                int
		deadlineStr, createdStr        string
		completedAt                    sql.NullString
	)
	if err := row.Scan(
		&idStr,
		&projIDStr,
		&trackerIDStr,
		&jobID,
		&trigger,
		&status,
		&countryCode,
		&locationCode,
		&languageCode,
		&enginesStr,
		&expected,
		&answered,
		&noAnswer,
		&failed,
		&pending,
		&engineCountsStr,
		&evalMode,
		&evalDegradedInt,
		&deadlineStr,
		&createdStr,
		&completedAt,
	); err != nil {
		return aivis.Run{}, err
	}
	return buildAIVisRun(
		idStr, projIDStr, trackerIDStr, jobID,
		trigger, status, countryCode, locationCode, languageCode,
		enginesStr, expected, answered, noAnswer, failed, pending,
		engineCountsStr, evalMode, evalDegradedInt, deadlineStr, createdStr, completedAt,
	)
}

func buildAIVisRun(
	idStr, projIDStr, trackerIDStr string, jobID sql.NullString,
	trigger, status, countryCode string, locationCode int, languageCode string,
	enginesStr string, expected, answered, noAnswer, failed, pending int,
	engineCountsStr, evalMode string, evalDegradedInt int,
	deadlineStr, createdStr string, completedAt sql.NullString,
) (aivis.Run, error) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: parse run id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	trackerID, err := uuid.Parse(trackerIDStr)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: parse tracker_id %q: %v", domain.ErrDatabase, trackerIDStr, err)
	}
	jobPtr, err := aivisParseNullableUUID(jobID)
	if err != nil {
		return aivis.Run{}, err
	}
	deadlineAt, err := ParseTime(deadlineStr)
	if err != nil {
		return aivis.Run{}, err
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return aivis.Run{}, err
	}
	compPtr, err := ParseNullTime(completedAt)
	if err != nil {
		return aivis.Run{}, err
	}

	engines := make([]aivis.Engine, 0)
	if enginesStr != "" {
		if err := json.Unmarshal([]byte(enginesStr), &engines); err != nil {
			return aivis.Run{}, fmt.Errorf("%w: unmarshal engines_snapshot: %v", domain.ErrDatabase, err)
		}
		if engines == nil {
			engines = make([]aivis.Engine, 0)
		}
	}
	counts := make(map[aivis.Engine]aivis.EngineRunCounts)
	if engineCountsStr != "" {
		if err := json.Unmarshal([]byte(engineCountsStr), &counts); err != nil {
			return aivis.Run{}, fmt.Errorf("%w: unmarshal engine_counts_json: %v", domain.ErrDatabase, err)
		}
		if counts == nil {
			counts = make(map[aivis.Engine]aivis.EngineRunCounts)
		}
	}

	return aivis.Run{
		ID:                 id,
		ProjectID:          projID,
		TrackerID:          trackerID,
		JobID:              jobPtr,
		Trigger:            trigger,
		Status:             status,
		CountryCode:        countryCode,
		LocationCode:       locationCode,
		LanguageCode:       languageCode,
		EnginesSnapshot:    engines,
		ExpectedCount:      expected,
		AnsweredCount:      answered,
		NoAnswerCount:      noAnswer,
		FailedCount:        failed,
		PendingCount:       pending,
		EngineCounts:       counts,
		EvaluatorMode:      evalMode,
		EvaluatorDegraded:  evalDegradedInt != 0,
		LateReadDeadlineAt: deadlineAt,
		CreatedAt:          createdAt,
		CompletedAt:        compPtr,
	}, nil
}

func scanAIVisObservation(row rowScanner) (aivis.Observation, error) {
	var (
		idStr, projIDStr, runIDStr, promptIDStr string
		engineStr                               string
		brandedInt                              int
		collectionStatus                        string
		outcomeStatus                           sql.NullString
		externalTaskID, modelName               sql.NullString
		rawMD, cleanTxt                         sql.NullString
		rawMetaStr                              string
		errCode, errMsg                         sql.NullString
		collectedAt                             sql.NullString
		createdStr, updatedStr                  string
	)
	if err := row.Scan(
		&idStr,
		&projIDStr,
		&runIDStr,
		&promptIDStr,
		&engineStr,
		&brandedInt,
		&collectionStatus,
		&outcomeStatus,
		&externalTaskID,
		&modelName,
		&rawMD,
		&cleanTxt,
		&rawMetaStr,
		&errCode,
		&errMsg,
		&collectedAt,
		&createdStr,
		&updatedStr,
	); err != nil {
		return aivis.Observation{}, err
	}
	return buildAIVisObservation(
		idStr, projIDStr, runIDStr, promptIDStr, engineStr, brandedInt,
		collectionStatus, outcomeStatus, externalTaskID, modelName,
		rawMD, cleanTxt, rawMetaStr, errCode, errMsg, collectedAt, createdStr, updatedStr,
	)
}

func buildAIVisObservation(
	idStr, projIDStr, runIDStr, promptIDStr, engineStr string, brandedInt int,
	collectionStatus string, outcomeStatus, externalTaskID, modelName sql.NullString,
	rawMD, cleanTxt sql.NullString, rawMetaStr string,
	errCode, errMsg, collectedAt sql.NullString, createdStr, updatedStr string,
) (aivis.Observation, error) {
	id, err := uuid.Parse(idStr)
	if err != nil {
		return aivis.Observation{}, fmt.Errorf("%w: parse observation id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projID, err := uuid.Parse(projIDStr)
	if err != nil {
		return aivis.Observation{}, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
	}
	runID, err := uuid.Parse(runIDStr)
	if err != nil {
		return aivis.Observation{}, fmt.Errorf("%w: parse run_id %q: %v", domain.ErrDatabase, runIDStr, err)
	}
	promptID, err := uuid.Parse(promptIDStr)
	if err != nil {
		return aivis.Observation{}, fmt.Errorf("%w: parse prompt_id %q: %v", domain.ErrDatabase, promptIDStr, err)
	}
	collPtr, err := ParseNullTime(collectedAt)
	if err != nil {
		return aivis.Observation{}, err
	}
	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return aivis.Observation{}, err
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return aivis.Observation{}, err
	}
	rawMeta := json.RawMessage("{}")
	if trimmed := strings.TrimSpace(rawMetaStr); trimmed != "" {
		rawMeta = json.RawMessage(trimmed)
	}

	return aivis.Observation{
		ID:                id,
		ProjectID:         projID,
		RunID:             runID,
		PromptID:          promptID,
		Engine:            aivis.Engine(engineStr),
		Branded:           brandedInt != 0,
		CollectionStatus:  collectionStatus,
		OutcomeStatus:     nullStringPtr(outcomeStatus),
		ExternalTaskID:    nullStringPtr(externalTaskID),
		ModelName:         nullStringPtr(modelName),
		RawAnswerMarkdown: nullStringPtr(rawMD),
		CleanedAnswerText: nullStringPtr(cleanTxt),
		RawMetadataJSON:   rawMeta,
		ErrorCode:         nullStringPtr(errCode),
		ErrorMessage:      nullStringPtr(errMsg),
		CollectedAt:       collPtr,
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
	}, nil
}

// GetTrackerByProject returns the project's tracker, or (nil, nil) when absent.
func (r *AIVisRepository) GetTrackerByProject(ctx context.Context, projectID uuid.UUID) (*aivis.Tracker, error) {
	t, err := scanAIVisTracker(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+aivisTrackerSelectCols+` FROM ai_trackers WHERE project_id = ?
	`, projectID.String()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, mapAIVisSQLiteError(err, "tracker not found")
	}
	return &t, nil
}

// UpsertTracker creates or updates the project's single ai_trackers row.
func (r *AIVisRepository) UpsertTracker(ctx context.Context, t aivis.Tracker) (aivis.Tracker, error) {
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	createdAt := aivisNowOrUTC(t.CreatedAt)
	updatedAt := aivisNowOrUTC(t.UpdatedAt)

	aliasesJSON, err := aivisMarshalJSON(aivisSanitizeAliases(t.BrandAliases))
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: marshal brand_aliases: %v", domain.ErrValidation, err)
	}
	competitorsJSON, err := aivisMarshalJSON(aivisSanitizeCompetitors(t.Competitors))
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: marshal competitors_json: %v", domain.ErrValidation, err)
	}
	enginesJSON, err := aivisMarshalJSON(aivisSanitizeEngines(t.ActiveEngines))
	if err != nil {
		return aivis.Tracker{}, fmt.Errorf("%w: marshal active_engines: %v", domain.ErrValidation, err)
	}

	interval := t.ScheduleInterval
	if interval == "" {
		interval = aivis.ScheduleIntervalWeekly
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ai_trackers (
			id, project_id, target_brand_name, target_brand_domain,
			brand_aliases, competitors_json, enabled, active_engines,
			country_code, location_code, language_code, schedule_interval,
			schedule_id, next_check_at, last_skip_reason, created_at, updated_at
		) VALUES (
			?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?
		)
		ON CONFLICT (project_id) DO UPDATE SET
			target_brand_name   = excluded.target_brand_name,
			target_brand_domain = excluded.target_brand_domain,
			brand_aliases       = excluded.brand_aliases,
			competitors_json    = excluded.competitors_json,
			enabled             = excluded.enabled,
			active_engines      = excluded.active_engines,
			country_code        = excluded.country_code,
			location_code       = excluded.location_code,
			language_code       = excluded.language_code,
			schedule_interval   = excluded.schedule_interval,
			schedule_id         = excluded.schedule_id,
			next_check_at       = excluded.next_check_at,
			last_skip_reason    = excluded.last_skip_reason,
			updated_at          = excluded.updated_at
	`,
		t.ID.String(),
		t.ProjectID.String(),
		sanitizeNullableString(t.TargetBrandName),
		sanitizeNullableString(t.TargetBrandDomain),
		aliasesJSON,
		competitorsJSON,
		aivisBoolInt(t.Enabled),
		enginesJSON,
		domain.SanitizeNUL(t.CountryCode),
		t.LocationCode,
		domain.SanitizeNUL(t.LanguageCode),
		domain.SanitizeNUL(string(interval)),
		aivisNullableUUID(t.ScheduleID),
		FormatNullTime(t.NextCheckAt),
		sanitizeNullableString(t.LastSkipReason),
		FormatTime(createdAt),
		FormatTime(updatedAt),
	); err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "project not found")
	}

	saved, err := scanAIVisTracker(tx.QueryRowContext(ctx, `
		SELECT `+aivisTrackerSelectCols+` FROM ai_trackers WHERE project_id = ?
	`, t.ProjectID.String()))
	if err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "tracker not found")
	}

	if err := tx.Commit(); err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	return saved, nil
}

// InsertTrackerIfAbsent idempotently creates a tracker and its initial prompts only when absent.
func (r *AIVisRepository) InsertTrackerIfAbsent(ctx context.Context, t aivis.Tracker, initialPrompts []aivis.Prompt) (bool, aivis.Tracker, error) {
	if t.ID == uuid.Nil {
		t.ID = uuid.New()
	}
	createdAt := aivisNowOrUTC(t.CreatedAt)
	updatedAt := aivisNowOrUTC(t.UpdatedAt)

	aliasesJSON, err := aivisMarshalJSON(aivisSanitizeAliases(t.BrandAliases))
	if err != nil {
		return false, aivis.Tracker{}, fmt.Errorf("%w: marshal brand_aliases: %v", domain.ErrValidation, err)
	}
	competitorsJSON, err := aivisMarshalJSON(aivisSanitizeCompetitors(t.Competitors))
	if err != nil {
		return false, aivis.Tracker{}, fmt.Errorf("%w: marshal competitors_json: %v", domain.ErrValidation, err)
	}
	enginesJSON, err := aivisMarshalJSON(aivisSanitizeEngines(t.ActiveEngines))
	if err != nil {
		return false, aivis.Tracker{}, fmt.Errorf("%w: marshal active_engines: %v", domain.ErrValidation, err)
	}

	interval := t.ScheduleInterval
	if interval == "" {
		interval = aivis.ScheduleIntervalWeekly
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO ai_trackers (
			id, project_id, target_brand_name, target_brand_domain,
			brand_aliases, competitors_json, enabled, active_engines,
			country_code, location_code, language_code, schedule_interval,
			schedule_id, next_check_at, last_skip_reason, created_at, updated_at
		) VALUES (
			?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?
		)
		ON CONFLICT (project_id) DO NOTHING
	`,
		t.ID.String(),
		t.ProjectID.String(),
		sanitizeNullableString(t.TargetBrandName),
		sanitizeNullableString(t.TargetBrandDomain),
		aliasesJSON,
		competitorsJSON,
		aivisBoolInt(t.Enabled),
		enginesJSON,
		domain.SanitizeNUL(t.CountryCode),
		t.LocationCode,
		domain.SanitizeNUL(t.LanguageCode),
		domain.SanitizeNUL(string(interval)),
		aivisNullableUUID(t.ScheduleID),
		FormatNullTime(t.NextCheckAt),
		sanitizeNullableString(t.LastSkipReason),
		FormatTime(createdAt),
		FormatTime(updatedAt),
	)
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisSQLiteError(err, "project not found")
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	created := affected == 1
	if created {
		for _, p := range initialPrompts {
			pid := p.ID
			if pid == uuid.Nil {
				pid = uuid.New()
			}
			topic := strings.TrimSpace(domain.SanitizeNUL(p.Topic))
			if topic == "" {
				topic = aivis.DefaultTopic
			}
			pCreated := createdAt
			if !p.CreatedAt.IsZero() {
				pCreated = p.CreatedAt.UTC()
			}
			pUpdated := updatedAt
			if !p.UpdatedAt.IsZero() {
				pUpdated = p.UpdatedAt.UTC()
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ai_prompts (
					id, project_id, tracker_id, topic, text, paused,
					archived_at, replaces_prompt_id, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)
				ON CONFLICT (tracker_id, text) WHERE archived_at IS NULL DO NOTHING
			`,
				pid.String(),
				t.ProjectID.String(),
				t.ID.String(),
				topic,
				domain.SanitizeNUL(p.Text),
				aivisBoolInt(p.Paused),
				FormatTime(pCreated),
				FormatTime(pUpdated),
			); err != nil {
				return false, aivis.Tracker{}, mapAIVisSQLiteError(err, "tracker not found")
			}
		}
	}

	stored, err := scanAIVisTracker(tx.QueryRowContext(ctx, `
		SELECT `+aivisTrackerSelectCols+` FROM ai_trackers WHERE project_id = ?
	`, t.ProjectID.String()))
	if err != nil {
		return false, aivis.Tracker{}, mapAIVisSQLiteError(err, "tracker not found")
	}

	if err := tx.Commit(); err != nil {
		return false, aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	return created, stored, nil
}

// UpdateTrackerSchedule updates schedule metadata on a project's tracker.
func (r *AIVisRepository) UpdateTrackerSchedule(ctx context.Context, projectID uuid.UUID, enabled bool, interval aivis.ScheduleInterval, scheduleID *uuid.UUID, nextCheckAt *time.Time, lastSkipReason *string) (aivis.Tracker, error) {
	if interval == "" {
		interval = aivis.ScheduleIntervalWeekly
	}
	nowStr := FormatTime(time.Now().UTC())

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE ai_trackers
		SET enabled           = ?,
		    schedule_interval = ?,
		    schedule_id       = ?,
		    next_check_at     = ?,
		    last_skip_reason  = ?,
		    updated_at        = ?
		WHERE project_id = ?
	`,
		aivisBoolInt(enabled),
		domain.SanitizeNUL(string(interval)),
		aivisNullableUUID(scheduleID),
		FormatNullTime(nextCheckAt),
		sanitizeNullableString(lastSkipReason),
		nowStr,
		projectID.String(),
	)
	if err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "tracker or schedule not found")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	if affected == 0 {
		return aivis.Tracker{}, fmt.Errorf("%w: tracker for project %s not found", domain.ErrNotFound, projectID)
	}

	stored, err := scanAIVisTracker(tx.QueryRowContext(ctx, `
		SELECT `+aivisTrackerSelectCols+` FROM ai_trackers WHERE project_id = ?
	`, projectID.String()))
	if err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "tracker not found")
	}

	if err := tx.Commit(); err != nil {
		return aivis.Tracker{}, mapAIVisSQLiteError(err, "")
	}
	return stored, nil
}

// SetTrackerSkipReason updates or clears last_skip_reason on a project's tracker.
func (r *AIVisRepository) SetTrackerSkipReason(ctx context.Context, projectID uuid.UUID, reason *string) error {
	nowStr := FormatTime(time.Now().UTC())
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE ai_trackers
		SET last_skip_reason = ?,
		    updated_at       = ?
		WHERE project_id = ?
	`, sanitizeNullableString(reason), nowStr, projectID.String())
	if err != nil {
		return mapAIVisSQLiteError(err, "tracker not found")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	if affected == 0 {
		return fmt.Errorf("%w: tracker for project %s not found", domain.ErrNotFound, projectID)
	}
	if err := tx.Commit(); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	return nil
}

// ListPrompts lists active (or all including archived) prompts for trackerID.
func (r *AIVisRepository) ListPrompts(ctx context.Context, trackerID uuid.UUID, includeArchived bool) ([]aivis.Prompt, error) {
	query := `SELECT ` + aivisPromptSelectCols + ` FROM ai_prompts WHERE tracker_id = ?`
	if !includeArchived {
		query += ` AND archived_at IS NULL`
	}
	query += ` ORDER BY (archived_at IS NOT NULL) ASC, topic ASC, created_at ASC, id ASC`

	rows, err := r.db.ReadDB().QueryContext(ctx, query, trackerID.String())
	if err != nil {
		return nil, mapAIVisSQLiteError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.Prompt, 0)
	for rows.Next() {
		p, scanErr := scanAIVisPrompt(rows)
		if scanErr != nil {
			return nil, mapAIVisSQLiteError(scanErr, "")
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisSQLiteError(err, "")
	}
	return out, nil
}

// GetPrompt returns one prompt scoped to projectID.
func (r *AIVisRepository) GetPrompt(ctx context.Context, projectID, promptID uuid.UUID) (aivis.Prompt, error) {
	p, err := scanAIVisPrompt(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+aivisPromptSelectCols+`
		FROM ai_prompts
		WHERE project_id = ? AND id = ?
	`, projectID.String(), promptID.String()))
	if err != nil {
		return aivis.Prompt{}, mapAIVisSQLiteError(err, "prompt not found")
	}
	return p, nil
}

// ApplyPromptMutations atomically archives, adds, updates metadata, and replaces immutable prompt text.
func (r *AIVisRepository) ApplyPromptMutations(ctx context.Context, projectID, trackerID uuid.UUID, edits []aivis.PromptMutationOp, archiveIDs []uuid.UUID, now time.Time) (aivis.PromptMutationResult, error) {
	nowUTC := aivisNowOrUTC(now)
	nowStr := FormatTime(nowUTC)
	res := aivis.PromptMutationResult{
		Prompts: make([]aivis.Prompt, 0, len(edits)),
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	// Verify tracker existence and project ownership inside the write tx (parity with PostgreSQL).
	var existingTrackerID string
	if err := tx.QueryRowContext(ctx, `
		SELECT id FROM ai_trackers
		WHERE id = ? AND project_id = ?
	`, trackerID.String(), projectID.String()).Scan(&existingTrackerID); err != nil {
		return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "tracker not found")
	}

	for _, aid := range archiveIDs {
		execRes, err := tx.ExecContext(ctx, `
			UPDATE ai_prompts
			SET archived_at = ?,
			    updated_at  = ?
			WHERE id = ?
			  AND project_id = ?
			  AND tracker_id = ?
			  AND archived_at IS NULL
		`, nowStr, nowStr, aid.String(), projectID.String(), trackerID.String())
		if err != nil {
			return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
		}
		if n, _ := execRes.RowsAffected(); n > 0 {
			res.Archived++
		}
	}

	for _, op := range edits {
		text := domain.SanitizeNUL(op.Text)
		topic := strings.TrimSpace(domain.SanitizeNUL(op.Topic))
		if topic == "" {
			topic = aivis.DefaultTopic
		}

		if op.ID != nil {
			oldPrompt, err := scanAIVisPrompt(tx.QueryRowContext(ctx, `
				SELECT `+aivisPromptSelectCols+`
				FROM ai_prompts
				WHERE id = ? AND project_id = ? AND tracker_id = ? AND archived_at IS NULL
			`, op.ID.String(), projectID.String(), trackerID.String()))
			if err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
			}

			if text == oldPrompt.Text {
				if _, err := tx.ExecContext(ctx, `
					UPDATE ai_prompts
					SET topic      = ?,
					    paused     = ?,
					    updated_at = ?
					WHERE id = ? AND project_id = ? AND tracker_id = ?
				`, topic, aivisBoolInt(op.Paused), nowStr, oldPrompt.ID.String(), projectID.String(), trackerID.String()); err != nil {
					return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
				}
				updated, err := scanAIVisPrompt(tx.QueryRowContext(ctx, `
					SELECT `+aivisPromptSelectCols+` FROM ai_prompts WHERE id = ?
				`, oldPrompt.ID.String()))
				if err != nil {
					return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
				}
				res.Updated++
				res.Prompts = append(res.Prompts, updated)
				continue
			}

			// Reject active duplicate.
			var dupCnt int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM ai_prompts
				WHERE tracker_id = ? AND text = ? AND archived_at IS NULL AND id <> ?
			`, trackerID.String(), text, oldPrompt.ID.String()).Scan(&dupCnt); err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "")
			}
			if dupCnt > 0 {
				return aivis.PromptMutationResult{}, aivis.ErrDuplicatePrompt("")
			}

			// Archive old row.
			if _, err := tx.ExecContext(ctx, `
				UPDATE ai_prompts
				SET archived_at = ?,
				    updated_at  = ?
				WHERE id = ? AND project_id = ? AND tracker_id = ?
			`, nowStr, nowStr, oldPrompt.ID.String(), projectID.String(), trackerID.String()); err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
			}
			res.Archived++

			// Restore matching archived prompt if one exists, otherwise insert replacement.
			var archivedIDStr string
			findErr := tx.QueryRowContext(ctx, `
				SELECT id
				FROM ai_prompts
				WHERE tracker_id = ? AND text = ? AND archived_at IS NOT NULL
				ORDER BY archived_at DESC, created_at DESC
				LIMIT 1
			`, trackerID.String(), text).Scan(&archivedIDStr)
			if findErr == nil {
				if _, err := tx.ExecContext(ctx, `
					UPDATE ai_prompts
					SET archived_at        = NULL,
					    topic              = ?,
					    paused             = ?,
					    replaces_prompt_id = COALESCE(replaces_prompt_id, ?),
					    updated_at         = ?
					WHERE id = ? AND project_id = ? AND tracker_id = ?
				`, topic, aivisBoolInt(op.Paused), oldPrompt.ID.String(), nowStr, archivedIDStr, projectID.String(), trackerID.String()); err != nil {
					return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
				}
				restored, err := scanAIVisPrompt(tx.QueryRowContext(ctx, `
					SELECT `+aivisPromptSelectCols+` FROM ai_prompts WHERE id = ?
				`, archivedIDStr))
				if err != nil {
					return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
				}
				res.Restored++
				res.Updated++
				res.Prompts = append(res.Prompts, restored)
				continue
			}
			if !errors.Is(findErr, sql.ErrNoRows) {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(findErr, "")
			}

			newID := uuid.New()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO ai_prompts (
					id, project_id, tracker_id, topic, text, paused,
					archived_at, replaces_prompt_id, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)
			`, newID.String(), projectID.String(), trackerID.String(), topic, text, aivisBoolInt(op.Paused), oldPrompt.ID.String(), nowStr, nowStr); err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "tracker not found")
			}
			inserted, err := scanAIVisPrompt(tx.QueryRowContext(ctx, `
				SELECT `+aivisPromptSelectCols+` FROM ai_prompts WHERE id = ?
			`, newID.String()))
			if err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
			}
			res.Updated++
			res.Prompts = append(res.Prompts, inserted)
			continue
		}

		// Bulk add (op.ID == nil): skip active duplicates, restore archived matches, otherwise insert.
		var activeCnt int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM ai_prompts
			WHERE tracker_id = ? AND text = ? AND archived_at IS NULL
		`, trackerID.String(), text).Scan(&activeCnt); err != nil {
			return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "")
		}
		if activeCnt > 0 {
			res.Skipped++
			continue
		}

		var archivedIDStr string
		findErr := tx.QueryRowContext(ctx, `
			SELECT id
			FROM ai_prompts
			WHERE tracker_id = ? AND text = ? AND archived_at IS NOT NULL
			ORDER BY archived_at DESC, created_at DESC
			LIMIT 1
		`, trackerID.String(), text).Scan(&archivedIDStr)
		if findErr == nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE ai_prompts
				SET archived_at = NULL,
				    topic       = ?,
				    paused      = ?,
				    updated_at  = ?
				WHERE id = ? AND project_id = ? AND tracker_id = ?
			`, topic, aivisBoolInt(op.Paused), nowStr, archivedIDStr, projectID.String(), trackerID.String()); err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
			}
			restored, err := scanAIVisPrompt(tx.QueryRowContext(ctx, `
				SELECT `+aivisPromptSelectCols+` FROM ai_prompts WHERE id = ?
			`, archivedIDStr))
			if err != nil {
				return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
			}
			res.Restored++
			res.Prompts = append(res.Prompts, restored)
			continue
		}
		if !errors.Is(findErr, sql.ErrNoRows) {
			return aivis.PromptMutationResult{}, mapAIVisSQLiteError(findErr, "")
		}

		newID := uuid.New()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_prompts (
				id, project_id, tracker_id, topic, text, paused,
				archived_at, replaces_prompt_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)
		`, newID.String(), projectID.String(), trackerID.String(), topic, text, aivisBoolInt(op.Paused), nowStr, nowStr); err != nil {
			return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "tracker not found")
		}
		inserted, err := scanAIVisPrompt(tx.QueryRowContext(ctx, `
			SELECT `+aivisPromptSelectCols+` FROM ai_prompts WHERE id = ?
		`, newID.String()))
		if err != nil {
			return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "prompt not found")
		}
		res.Created++
		res.Prompts = append(res.Prompts, inserted)
	}

	if err := tx.Commit(); err != nil {
		return aivis.PromptMutationResult{}, mapAIVisSQLiteError(err, "")
	}
	return res, nil
}

// CreateRunWithObservations atomically inserts an ai_runs row and seeds its ai_observations rows.
func (r *AIVisRepository) CreateRunWithObservations(ctx context.Context, run aivis.Run, obs []aivis.Observation) (aivis.Run, error) {
	if run.ID == uuid.Nil {
		run.ID = uuid.New()
	}
	createdAt := aivisNowOrUTC(run.CreatedAt)
	deadlineAt := run.LateReadDeadlineAt
	if deadlineAt.IsZero() {
		deadlineAt = createdAt.Add(aivis.LateReadWindow)
	} else {
		deadlineAt = deadlineAt.UTC()
	}
	status := run.Status
	if status == "" {
		status = aivis.RunStatusQueued
	}
	evalMode := run.EvaluatorMode
	if evalMode == "" {
		evalMode = "local"
	}

	engines := aivisSanitizeEngines(run.EnginesSnapshot)
	expected, answered, noAnswer, failed, pending, byEngine := aivisComputeInitialRunCounts(engines, obs)

	enginesJSON, err := aivisMarshalJSON(engines)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: marshal engines_snapshot: %v", domain.ErrValidation, err)
	}
	countsJSON, err := aivisMarshalJSON(byEngine)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: marshal engine_counts_json: %v", domain.ErrValidation, err)
	}

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO ai_runs (
			id, project_id, tracker_id, job_id, trigger, status,
			country_code, location_code, language_code, engines_snapshot,
			expected_count, answered_count, no_answer_count, failed_count, pending_count,
			engine_counts_json, evaluator_mode, evaluator_degraded,
			late_read_deadline_at, created_at, completed_at
		) VALUES (
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?,
			?, ?, ?,
			?, ?, ?
		)
	`,
		run.ID.String(),
		run.ProjectID.String(),
		run.TrackerID.String(),
		aivisNullableUUID(run.JobID),
		domain.SanitizeNUL(run.Trigger),
		domain.SanitizeNUL(status),
		domain.SanitizeNUL(run.CountryCode),
		run.LocationCode,
		domain.SanitizeNUL(run.LanguageCode),
		enginesJSON,
		expected,
		answered,
		noAnswer,
		failed,
		pending,
		countsJSON,
		domain.SanitizeNUL(evalMode),
		aivisBoolInt(run.EvaluatorDegraded),
		FormatTime(deadlineAt),
		FormatTime(createdAt),
		FormatNullTime(run.CompletedAt),
	); err != nil {
		mapped := mapAIVisSQLiteError(err, "tracker or project not found")
		var aiErr *aivis.AiVisibilityError
		if errors.As(mapped, &aiErr) && aiErr.Code == aivis.CodeRunInProgress {
			_ = tx.Rollback()
			var activeIDStr string
			if qErr := r.db.ReadDB().QueryRowContext(ctx, `
				SELECT id FROM ai_runs
				WHERE tracker_id = ? AND status IN ('queued', 'running')
				ORDER BY created_at DESC LIMIT 1
			`, run.TrackerID.String()).Scan(&activeIDStr); qErr == nil {
				if parsed, pErr := uuid.Parse(activeIDStr); pErr == nil {
					return aivis.Run{}, aivis.NewRunInProgressError(parsed, "")
				}
			}
			return aivis.Run{}, mapped
		}
		return aivis.Run{}, mapped
	}

	for _, o := range obs {
		oid := o.ID
		if oid == uuid.Nil {
			oid = uuid.New()
		}
		cs := o.CollectionStatus
		if cs == "" {
			cs = aivis.CollectionStatusPending
		}
		oCreated := createdAt
		if !o.CreatedAt.IsZero() {
			oCreated = o.CreatedAt.UTC()
		}
		oUpdated := oCreated
		if !o.UpdatedAt.IsZero() {
			oUpdated = o.UpdatedAt.UTC()
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_observations (
				id, project_id, run_id, prompt_id, engine, branded,
				collection_status, outcome_status, external_task_id, model_name,
				raw_answer_markdown, cleaned_answer_text, raw_metadata_json,
				error_code, error_message, collected_at, created_at, updated_at
			) VALUES (
				?, ?, ?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, ?, ?, ?
			)
		`,
			oid.String(),
			run.ProjectID.String(),
			run.ID.String(),
			o.PromptID.String(),
			domain.SanitizeNUL(string(o.Engine)),
			aivisBoolInt(o.Branded),
			domain.SanitizeNUL(cs),
			sanitizeNullableString(o.OutcomeStatus),
			sanitizeNullableString(o.ExternalTaskID),
			sanitizeNullableString(o.ModelName),
			sanitizeNullableString(o.RawAnswerMarkdown),
			sanitizeNullableString(o.CleanedAnswerText),
			aivisSanitizeRawObject(o.RawMetadataJSON),
			sanitizeNullableString(o.ErrorCode),
			sanitizeNullableString(o.ErrorMessage),
			FormatNullTime(o.CollectedAt),
			FormatTime(oCreated),
			FormatTime(oUpdated),
		); err != nil {
			return aivis.Run{}, mapAIVisSQLiteError(err, "prompt or run not found")
		}
	}

	stored, err := scanAIVisRun(tx.QueryRowContext(ctx, `
		SELECT `+aivisRunSelectCols+` FROM ai_runs WHERE id = ?
	`, run.ID.String()))
	if err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "run not found")
	}

	if err := tx.Commit(); err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "")
	}
	return stored, nil
}

// AttachRunJob links a jobs.id onto an existing ai_runs row.
func (r *AIVisRepository) AttachRunJob(ctx context.Context, runID, jobID uuid.UUID) error {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE ai_runs SET job_id = ? WHERE id = ?`, jobID.String(), runID.String())
	if err != nil {
		return mapAIVisSQLiteError(err, "job or run not found")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	if affected == 0 {
		return aivis.ErrRunNotFound("")
	}
	if err := tx.Commit(); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	return nil
}

// GetRun returns one run scoped to projectID.
func (r *AIVisRepository) GetRun(ctx context.Context, projectID, runID uuid.UUID) (aivis.Run, error) {
	run, err := scanAIVisRun(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM ai_runs
		WHERE project_id = ? AND id = ?
	`, projectID.String(), runID.String()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return aivis.Run{}, aivis.ErrRunNotFound("")
		}
		return aivis.Run{}, mapAIVisSQLiteError(err, "run not found")
	}
	return run, nil
}

// GetActiveRun returns the active (queued/running) run and linked jobs.status, or (nil, nil).
func (r *AIVisRepository) GetActiveRun(ctx context.Context, projectID uuid.UUID) (*aivis.ActiveRunJobState, error) {
	var (
		idStr, projIDStr, trackerIDStr string
		jobID                          sql.NullString
		trigger, status                string
		countryCode                    string
		locationCode                   int
		languageCode                   string
		enginesStr                     string
		expected, answered, noAnswer   int
		failed, pending                int
		engineCountsStr                string
		evalMode                       string
		evalDegradedInt                int
		deadlineStr, createdStr        string
		completedAt                    sql.NullString
		jobStatus                      sql.NullString
	)
	err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+aivisRunSelectColsPrefixed+`, j.status
		FROM ai_runs r
		LEFT JOIN jobs j ON j.id = r.job_id
		WHERE r.project_id = ?
		  AND r.status IN ('queued', 'running')
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT 1
	`, projectID.String()).Scan(
		&idStr,
		&projIDStr,
		&trackerIDStr,
		&jobID,
		&trigger,
		&status,
		&countryCode,
		&locationCode,
		&languageCode,
		&enginesStr,
		&expected,
		&answered,
		&noAnswer,
		&failed,
		&pending,
		&engineCountsStr,
		&evalMode,
		&evalDegradedInt,
		&deadlineStr,
		&createdStr,
		&completedAt,
		&jobStatus,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, mapAIVisSQLiteError(err, "")
	}
	run, err := buildAIVisRun(
		idStr, projIDStr, trackerIDStr, jobID,
		trigger, status, countryCode, locationCode, languageCode,
		enginesStr, expected, answered, noAnswer, failed, pending,
		engineCountsStr, evalMode, evalDegradedInt, deadlineStr, createdStr, completedAt,
	)
	if err != nil {
		return nil, err
	}
	return &aivis.ActiveRunJobState{
		Run:       run,
		JobStatus: nullStringPtr(jobStatus),
	}, nil
}

// GetLatestScheduledRun returns the newest non-manual (baseline or scheduled) run, or (nil, nil).
func (r *AIVisRepository) GetLatestScheduledRun(ctx context.Context, projectID uuid.UUID) (*aivis.Run, error) {
	run, err := scanAIVisRun(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM ai_runs
		WHERE project_id = ? AND trigger <> 'manual'
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, projectID.String()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, mapAIVisSQLiteError(err, "")
	}
	return &run, nil
}

// ListRuns returns newest runs for projectID bounded by limit.
func (r *AIVisRepository) ListRuns(ctx context.Context, projectID uuid.UUID, limit int) ([]aivis.Run, error) {
	if limit <= 0 {
		limit = aivisDefaultListRunsLimit
	}
	if limit > aivisMaxListRunsLimit {
		limit = aivisMaxListRunsLimit
	}

	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM ai_runs
		WHERE project_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, projectID.String(), limit)
	if err != nil {
		return nil, mapAIVisSQLiteError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.Run, 0)
	for rows.Next() {
		run, scanErr := scanAIVisRun(rows)
		if scanErr != nil {
			return nil, mapAIVisSQLiteError(scanErr, "")
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisSQLiteError(err, "")
	}
	return out, nil
}

// HasScheduledOrBaselineRun reports whether projectID has any baseline or scheduled run.
func (r *AIVisRepository) HasScheduledOrBaselineRun(ctx context.Context, projectID uuid.UUID) (bool, error) {
	var cnt int
	if err := r.db.ReadDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM ai_runs
		WHERE project_id = ? AND trigger IN ('baseline', 'scheduled')
	`, projectID.String()).Scan(&cnt); err != nil {
		return false, mapAIVisSQLiteError(err, "")
	}
	return cnt > 0, nil
}

// TransitionRunToRunning transitions a queued run to running (idempotent if already running; false if terminal).
func (r *AIVisRepository) TransitionRunToRunning(ctx context.Context, runID uuid.UUID) (bool, error) {
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return false, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE ai_runs
		SET status = 'running'
		WHERE id = ? AND status IN ('queued', 'running')
	`, runID.String())
	if err != nil {
		return false, mapAIVisSQLiteError(err, "")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, mapAIVisSQLiteError(err, "")
	}
	if err := tx.Commit(); err != nil {
		return false, mapAIVisSQLiteError(err, "")
	}
	return affected > 0, nil
}

// ListRunObservations returns all observations for runID scoped to projectID.
func (r *AIVisRepository) ListRunObservations(ctx context.Context, projectID, runID uuid.UUID) ([]aivis.Observation, error) {
	rows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT `+aivisObservationSelectCols+`
		FROM ai_observations
		WHERE project_id = ? AND run_id = ?
		ORDER BY created_at ASC, id ASC
	`, projectID.String(), runID.String())
	if err != nil {
		return nil, mapAIVisSQLiteError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.Observation, 0)
	for rows.Next() {
		o, scanErr := scanAIVisObservation(rows)
		if scanErr != nil {
			return nil, mapAIVisSQLiteError(scanErr, "")
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, mapAIVisSQLiteError(err, "")
	}
	return out, nil
}

// SetObservationExternalTaskID stores the upstream standard-queue task ID on an observation.
func (r *AIVisRepository) SetObservationExternalTaskID(ctx context.Context, observationID uuid.UUID, taskID string, now time.Time) error {
	nowStr := FormatTime(aivisNowOrUTC(now))
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE ai_observations
		SET external_task_id = ?,
		    updated_at       = ?
		WHERE id = ?
	`, domain.SanitizeNUL(taskID), nowStr, observationID.String())
	if err != nil {
		return mapAIVisSQLiteError(err, "observation not found")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	if affected == 0 {
		return fmt.Errorf("%w: observation %s not found", domain.ErrNotFound, observationID)
	}
	if err := tx.Commit(); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	return nil
}

// PersistObservationEvidence atomically updates an observation and replaces its ai_sources and ai_matches.
func (r *AIVisRepository) PersistObservationEvidence(ctx context.Context, in aivis.ObservationEvidenceInput) error {
	collectedAt := aivisNowOrUTC(in.CollectedAt)
	collectedStr := FormatTime(collectedAt)

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	var outcomeArg any
	if strings.TrimSpace(in.OutcomeStatus) != "" {
		outcomeArg = domain.SanitizeNUL(in.OutcomeStatus)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE ai_observations
		SET collection_status   = ?,
		    outcome_status      = ?,
		    external_task_id    = COALESCE(?, external_task_id),
		    model_name          = ?,
		    raw_answer_markdown = ?,
		    cleaned_answer_text = ?,
		    raw_metadata_json   = ?,
		    error_code          = ?,
		    error_message       = ?,
		    collected_at        = ?,
		    updated_at          = ?
		WHERE id = ? AND project_id = ?
	`,
		domain.SanitizeNUL(in.CollectionStatus),
		outcomeArg,
		sanitizeNullableString(in.ExternalTaskID),
		sanitizeNullableString(in.ModelName),
		sanitizeNullableString(in.RawAnswerMarkdown),
		sanitizeNullableString(in.CleanedAnswerText),
		aivisSanitizeRawObject(in.RawMetadataJSON),
		sanitizeNullableString(in.ErrorCode),
		sanitizeNullableString(in.ErrorMessage),
		collectedStr,
		collectedStr,
		in.ObservationID.String(),
		in.ProjectID.String(),
	)
	if err != nil {
		return mapAIVisSQLiteError(err, "observation not found")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	if affected == 0 {
		return fmt.Errorf("%w: observation %s not found", domain.ErrNotFound, in.ObservationID)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM ai_sources WHERE observation_id = ? AND project_id = ?`, in.ObservationID.String(), in.ProjectID.String()); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	for _, src := range in.Sources {
		sid := src.ID
		if sid == uuid.Nil {
			sid = uuid.New()
		}
		origin := src.SourceOrigin
		if origin == "" {
			origin = aivis.SourceOriginReference
		}
		srcCreated := collectedAt
		if !src.CreatedAt.IsZero() {
			srcCreated = src.CreatedAt.UTC()
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_sources (
				id, project_id, observation_id, url, domain, title, rank, source_origin, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			sid.String(),
			in.ProjectID.String(),
			in.ObservationID.String(),
			domain.SanitizeNUL(src.URL),
			domain.SanitizeNUL(src.Domain),
			sanitizeNullableString(src.Title),
			src.Rank,
			domain.SanitizeNUL(origin),
			FormatTime(srcCreated),
		); err != nil {
			return mapAIVisSQLiteError(err, "observation not found")
		}
	}

	if err := aivisReplaceMatchesSQLite(ctx, tx, in.ProjectID, in.ObservationID, in.Matches, collectedAt); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	return nil
}

// ReplaceObservationMatches atomically replaces ai_matches for one observation during re-evaluation.
func (r *AIVisRepository) ReplaceObservationMatches(ctx context.Context, projectID, observationID uuid.UUID, matches []aivis.Match) error {
	nowUTC := time.Now().UTC()

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	var cnt int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM ai_observations WHERE id = ? AND project_id = ?
	`, observationID.String(), projectID.String()).Scan(&cnt); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	if cnt == 0 {
		return fmt.Errorf("%w: observation %s not found", domain.ErrNotFound, observationID)
	}

	if err := aivisReplaceMatchesSQLite(ctx, tx, projectID, observationID, matches, nowUTC); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	return nil
}

func aivisReplaceMatchesSQLite(ctx context.Context, tx *sql.Tx, projectID, observationID uuid.UUID, matches []aivis.Match, defaultNow time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM ai_matches WHERE observation_id = ? AND project_id = ?`, observationID.String(), projectID.String()); err != nil {
		return mapAIVisSQLiteError(err, "")
	}
	for _, m := range matches {
		mid := m.ID
		if mid == uuid.Nil {
			mid = uuid.New()
		}
		spans := m.HighlightSpans
		if spans == nil {
			spans = []domain.AIVisibilityTextSpan{}
		}
		spansJSON, err := aivisMarshalJSON(spans)
		if err != nil {
			return fmt.Errorf("%w: marshal highlight_spans_json: %v", domain.ErrValidation, err)
		}
		mCreated := defaultNow
		if !m.CreatedAt.IsZero() {
			mCreated = m.CreatedAt.UTC()
		}
		var offsetArg any
		if m.FirstMentionOffset != nil {
			offsetArg = *m.FirstMentionOffset
		}
		var scoreArg any
		if m.Score != nil {
			scoreArg = *m.Score
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ai_matches (
				id, project_id, observation_id, brand_name, brand_domain,
				is_target_brand, mentioned, cited, match_source,
				first_mention_offset, highlight_spans_json, sentiment, score, created_at
			) VALUES (
				?, ?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?, ?, ?
			)
		`,
			mid.String(),
			projectID.String(),
			observationID.String(),
			domain.SanitizeNUL(m.BrandName),
			domain.SanitizeNUL(m.BrandDomain),
			aivisBoolInt(m.IsTargetBrand),
			aivisBoolInt(m.Mentioned),
			aivisBoolInt(m.Cited),
			domain.SanitizeNUL(m.MatchSource),
			offsetArg,
			spansJSON,
			sanitizeNullableString(m.Sentiment),
			scoreArg,
			FormatTime(mCreated),
		); err != nil {
			return mapAIVisSQLiteError(err, "observation not found")
		}
	}
	return nil
}

// FailPendingObservations marks all pending observations in runID as failed.
func (r *AIVisRepository) FailPendingObservations(ctx context.Context, runID uuid.UUID, errorCode, errorMessage string, now time.Time) (int, error) {
	nowStr := FormatTime(aivisNowOrUTC(now))
	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE ai_observations
		SET collection_status = 'failed',
		    outcome_status    = 'failed',
		    error_code        = ?,
		    error_message     = ?,
		    updated_at        = ?
		WHERE run_id = ? AND collection_status = 'pending'
	`, domain.SanitizeNUL(errorCode), domain.SanitizeNUL(errorMessage), nowStr, runID.String())
	if err != nil {
		return 0, mapAIVisSQLiteError(err, "")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, mapAIVisSQLiteError(err, "")
	}
	if err := tx.Commit(); err != nil {
		return 0, mapAIVisSQLiteError(err, "")
	}
	return int(affected), nil
}

// RecomputeRunCounts atomically recomputes 3-state + pending counts, engine_counts_json, evaluator metadata, and status.
func (r *AIVisRepository) RecomputeRunCounts(ctx context.Context, runID uuid.UUID, evaluatorMode string, evaluatorDegraded bool, finalize bool, now time.Time) (aivis.Run, error) {
	nowUTC := aivisNowOrUTC(now)

	tx, err := r.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	current, err := scanAIVisRun(tx.QueryRowContext(ctx, `
		SELECT `+aivisRunSelectCols+` FROM ai_runs WHERE id = ?
	`, runID.String()))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return aivis.Run{}, aivis.ErrRunNotFound("")
		}
		return aivis.Run{}, mapAIVisSQLiteError(err, "run not found")
	}

	byEngine := make(map[aivis.Engine]aivis.EngineRunCounts, len(current.EnginesSnapshot))
	for _, e := range current.EnginesSnapshot {
		byEngine[e] = aivis.EngineRunCounts{}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT
			engine,
			COUNT(*) AS expected_cnt,
			COALESCE(SUM(CASE WHEN collection_status = 'completed' AND outcome_status = 'answered'  THEN 1 ELSE 0 END), 0) AS answered_cnt,
			COALESCE(SUM(CASE WHEN collection_status = 'completed' AND outcome_status = 'no_answer' THEN 1 ELSE 0 END), 0) AS no_answer_cnt,
			COALESCE(SUM(CASE WHEN collection_status = 'failed'    AND outcome_status = 'failed'    THEN 1 ELSE 0 END), 0) AS failed_cnt,
			COALESCE(SUM(CASE WHEN collection_status = 'pending'   AND outcome_status IS NULL       THEN 1 ELSE 0 END), 0) AS pending_cnt
		FROM ai_observations
		WHERE run_id = ?
		GROUP BY engine
	`, runID.String())
	if err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "")
	}

	var totalExpected, totalAnswered, totalNoAnswer, totalFailed, totalPending int
	for rows.Next() {
		var engStr string
		var c aivis.EngineRunCounts
		if err := rows.Scan(&engStr, &c.Expected, &c.Answered, &c.NoAnswer, &c.Failed, &c.Pending); err != nil {
			rows.Close()
			return aivis.Run{}, mapAIVisSQLiteError(err, "")
		}
		byEngine[aivis.Engine(engStr)] = c
		totalExpected += c.Expected
		totalAnswered += c.Answered
		totalNoAnswer += c.NoAnswer
		totalFailed += c.Failed
		totalPending += c.Pending
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return aivis.Run{}, mapAIVisSQLiteError(err, "")
	}
	rows.Close()

	newStatus := current.Status
	completedAt := current.CompletedAt
	isTerminal := current.Status == aivis.RunStatusCompleted || current.Status == aivis.RunStatusPartial || current.Status == aivis.RunStatusFailed
	if finalize || isTerminal {
		switch {
		case totalPending == 0 && totalFailed == 0:
			newStatus = aivis.RunStatusCompleted
		case totalAnswered+totalNoAnswer > 0:
			newStatus = aivis.RunStatusPartial
		default:
			newStatus = aivis.RunStatusFailed
		}
		if completedAt == nil {
			ts := nowUTC
			completedAt = &ts
		}
	}

	newEvalMode := current.EvaluatorMode
	if trimmed := strings.TrimSpace(domain.SanitizeNUL(evaluatorMode)); trimmed != "" {
		newEvalMode = trimmed
	}

	countsJSON, err := aivisMarshalJSON(byEngine)
	if err != nil {
		return aivis.Run{}, fmt.Errorf("%w: marshal engine_counts_json: %v", domain.ErrValidation, err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE ai_runs
		SET expected_count     = ?,
		    answered_count     = ?,
		    no_answer_count    = ?,
		    failed_count       = ?,
		    pending_count      = ?,
		    engine_counts_json = ?,
		    evaluator_mode     = ?,
		    evaluator_degraded = ?,
		    status             = ?,
		    completed_at       = ?
		WHERE id = ?
	`,
		totalExpected,
		totalAnswered,
		totalNoAnswer,
		totalFailed,
		totalPending,
		countsJSON,
		newEvalMode,
		aivisBoolInt(evaluatorDegraded),
		newStatus,
		FormatNullTime(completedAt),
		runID.String(),
	); err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "run not found")
	}

	updated, err := scanAIVisRun(tx.QueryRowContext(ctx, `
		SELECT `+aivisRunSelectCols+` FROM ai_runs WHERE id = ?
	`, runID.String()))
	if err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "run not found")
	}

	if err := tx.Commit(); err != nil {
		return aivis.Run{}, mapAIVisSQLiteError(err, "")
	}
	return updated, nil
}

// QueryResults returns filtered, paginated observations joined with prompt and run context plus total count.
func (r *AIVisRepository) QueryResults(ctx context.Context, filter aivis.ResultsQueryFilter) ([]aivis.ObservationWithDetails, int, error) {
	if filter.Offset < 0 {
		filter.Offset = 0
	}

	var conditions []string
	var args []any

	conditions = append(conditions, "o.project_id = ?")
	args = append(args, filter.ProjectID.String())

	switch {
	case filter.RunID != nil:
		conditions = append(conditions, "o.run_id = ?")
		args = append(args, filter.RunID.String())
	case len(filter.RunIDs) > 0:
		conditions = append(conditions, "o.run_id IN ("+aivisPlaceholders(len(filter.RunIDs))+")")
		for _, id := range filter.RunIDs {
			args = append(args, id.String())
		}
	case filter.IncludeHistory:
		conditions = append(conditions, "o.run_id IN (SELECT id FROM ai_runs WHERE project_id = ? ORDER BY created_at DESC, id DESC LIMIT ?)")
		args = append(args, filter.ProjectID.String(), aivisHistoryMaxRuns)
	}
	if topic := strings.TrimSpace(filter.Topic); topic != "" {
		conditions = append(conditions, "p.topic = ?")
		args = append(args, domain.SanitizeNUL(topic))
	}
	if len(filter.Engines) > 0 {
		conditions = append(conditions, "o.engine IN ("+aivisPlaceholders(len(filter.Engines))+")")
		for _, e := range filter.Engines {
			args = append(args, string(e))
		}
	}
	if filter.PromptID != nil {
		conditions = append(conditions, "o.prompt_id = ?")
		args = append(args, filter.PromptID.String())
	}
	switch strings.ToLower(strings.TrimSpace(filter.Branded)) {
	case "neutral":
		conditions = append(conditions, "o.branded = 0")
	case "branded":
		conditions = append(conditions, "o.branded = 1")
	}
	if outcome := strings.TrimSpace(filter.OutcomeStatus); outcome != "" {
		conditions = append(conditions, "o.outcome_status = ?")
		args = append(args, domain.SanitizeNUL(outcome))
	}
	if filter.CompetitorGap {
		conditions = append(conditions, `
			o.outcome_status = 'answered'
			AND EXISTS (
				SELECT 1 FROM ai_matches mc
				WHERE mc.observation_id = o.id
				  AND mc.is_target_brand = 0
				  AND (mc.mentioned = 1 OR mc.cited = 1)
			)
			AND NOT EXISTS (
				SELECT 1 FROM ai_matches mt
				WHERE mt.observation_id = o.id
				  AND mt.is_target_brand = 1
				  AND (mt.mentioned = 1 OR mt.cited = 1)
			)
		`)
	}

	fromClause := `
		FROM ai_observations o
		JOIN ai_prompts p ON p.id = o.prompt_id
		JOIN ai_runs r ON r.id = o.run_id
		WHERE ` + strings.Join(conditions, " AND ")

	var total int
	if err := r.db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) `+fromClause, args...).Scan(&total); err != nil {
		return nil, 0, mapAIVisSQLiteError(err, "")
	}

	selectQuery := `
		SELECT ` + aivisObservationSelectColsPrefixed + `,
		       p.text, p.topic, p.archived_at,
		       r.created_at, r.trigger, r.status,
		       r.country_code, r.location_code, r.language_code
	` + fromClause + `
		ORDER BY r.created_at DESC, p.topic ASC, p.text ASC, o.engine ASC, o.id ASC
	`
	queryArgs := append([]any(nil), args...)
	if filter.Limit > 0 {
		selectQuery += " LIMIT ? OFFSET ?"
		queryArgs = append(queryArgs, filter.Limit, filter.Offset)
	}

	rows, err := r.db.ReadDB().QueryContext(ctx, selectQuery, queryArgs...)
	if err != nil {
		return nil, 0, mapAIVisSQLiteError(err, "")
	}
	defer rows.Close()

	out := make([]aivis.ObservationWithDetails, 0)
	for rows.Next() {
		item, scanErr := scanAIVisObservationWithDetails(rows)
		if scanErr != nil {
			return nil, 0, mapAIVisSQLiteError(scanErr, "")
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapAIVisSQLiteError(err, "")
	}
	return out, total, nil
}

func scanAIVisObservationWithDetails(row rowScanner) (aivis.ObservationWithDetails, error) {
	var (
		idStr, projIDStr, runIDStr, promptIDStr string
		engineStr                               string
		brandedInt                              int
		collectionStatus                        string
		outcomeStatus                           sql.NullString
		externalTaskID, modelName               sql.NullString
		rawMD, cleanTxt                         sql.NullString
		rawMetaStr                              string
		errCode, errMsg                         sql.NullString
		collectedAt                             sql.NullString
		createdStr, updatedStr                  string
		promptText, promptTopic                 string
		promptArchivedAt                        sql.NullString
		runCreatedStr                           string
		runTrigger, runStatus                   string
		runCountry                              string
		runLocation                             int
		runLanguage                             string
	)
	if err := row.Scan(
		&idStr,
		&projIDStr,
		&runIDStr,
		&promptIDStr,
		&engineStr,
		&brandedInt,
		&collectionStatus,
		&outcomeStatus,
		&externalTaskID,
		&modelName,
		&rawMD,
		&cleanTxt,
		&rawMetaStr,
		&errCode,
		&errMsg,
		&collectedAt,
		&createdStr,
		&updatedStr,
		&promptText,
		&promptTopic,
		&promptArchivedAt,
		&runCreatedStr,
		&runTrigger,
		&runStatus,
		&runCountry,
		&runLocation,
		&runLanguage,
	); err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	obs, err := buildAIVisObservation(
		idStr, projIDStr, runIDStr, promptIDStr, engineStr, brandedInt,
		collectionStatus, outcomeStatus, externalTaskID, modelName,
		rawMD, cleanTxt, rawMetaStr, errCode, errMsg, collectedAt, createdStr, updatedStr,
	)
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	promptArchPtr, err := ParseNullTime(promptArchivedAt)
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	runCreatedAt, err := ParseTime(runCreatedStr)
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}

	return aivis.ObservationWithDetails{
		Observation:      obs,
		PromptText:       promptText,
		PromptTopic:      promptTopic,
		PromptArchivedAt: promptArchPtr,
		RunCreatedAt:     runCreatedAt,
		RunTrigger:       runTrigger,
		RunStatus:        runStatus,
		RunCountryCode:   runCountry,
		RunLocationCode:  runLocation,
		RunLanguageCode:  runLanguage,
		Sources:          make([]aivis.Source, 0),
		Matches:          make([]aivis.Match, 0),
	}, nil
}

// GetObservationDetail returns one observation with its prompt/run context, sources, and matches.
func (r *AIVisRepository) GetObservationDetail(ctx context.Context, projectID, observationID uuid.UUID) (aivis.ObservationWithDetails, error) {
	item, err := scanAIVisObservationWithDetails(r.db.ReadDB().QueryRowContext(ctx, `
		SELECT `+aivisObservationSelectColsPrefixed+`,
		       p.text, p.topic, p.archived_at,
		       r.created_at, r.trigger, r.status,
		       r.country_code, r.location_code, r.language_code
		FROM ai_observations o
		JOIN ai_prompts p ON p.id = o.prompt_id
		JOIN ai_runs r ON r.id = o.run_id
		WHERE o.project_id = ? AND o.id = ?
	`, projectID.String(), observationID.String()))
	if err != nil {
		return aivis.ObservationWithDetails{}, mapAIVisSQLiteError(err, "observation not found")
	}

	srcMap, err := r.ListObservationSources(ctx, []uuid.UUID{observationID})
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	if srcs := srcMap[observationID]; srcs != nil {
		item.Sources = srcs
	}

	matchMap, err := r.ListObservationMatches(ctx, []uuid.UUID{observationID})
	if err != nil {
		return aivis.ObservationWithDetails{}, err
	}
	if ms := matchMap[observationID]; ms != nil {
		item.Matches = ms
	}

	return item, nil
}

// ListObservationSources batch-loads normalized citation sources grouped by observation ID.
func (r *AIVisRepository) ListObservationSources(ctx context.Context, observationIDs []uuid.UUID) (map[uuid.UUID][]aivis.Source, error) {
	uniqueIDs := aivisDedupeUUIDs(observationIDs)
	out := make(map[uuid.UUID][]aivis.Source, len(uniqueIDs))
	if len(uniqueIDs) == 0 {
		return out, nil
	}

	for start := 0; start < len(uniqueIDs); start += aivisSQLiteInChunkSize {
		end := min(start+aivisSQLiteInChunkSize, len(uniqueIDs))
		chunk := uniqueIDs[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id.String()
		}

		rows, err := r.db.ReadDB().QueryContext(ctx, `
			SELECT id, project_id, observation_id, url, domain, title, rank, source_origin, created_at
			FROM ai_sources
			WHERE observation_id IN (`+aivisPlaceholders(len(chunk))+`)
			ORDER BY observation_id ASC, rank ASC, id ASC
		`, args...)
		if err != nil {
			return nil, mapAIVisSQLiteError(err, "")
		}

		for rows.Next() {
			var (
				idStr, projIDStr, obsIDStr string
				urlStr, domStr             string
				title                      sql.NullString
				rank                       int
				origin, createdStr         string
			)
			if err := rows.Scan(&idStr, &projIDStr, &obsIDStr, &urlStr, &domStr, &title, &rank, &origin, &createdStr); err != nil {
				rows.Close()
				return nil, mapAIVisSQLiteError(err, "")
			}
			id, err := uuid.Parse(idStr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: parse source id %q: %v", domain.ErrDatabase, idStr, err)
			}
			projID, err := uuid.Parse(projIDStr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
			}
			obsID, err := uuid.Parse(obsIDStr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: parse observation_id %q: %v", domain.ErrDatabase, obsIDStr, err)
			}
			createdAt, err := ParseTime(createdStr)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[obsID] = append(out[obsID], aivis.Source{
				ID:            id,
				ProjectID:     projID,
				ObservationID: obsID,
				URL:           urlStr,
				Domain:        domStr,
				Title:         nullStringPtr(title),
				Rank:          rank,
				SourceOrigin:  origin,
				CreatedAt:     createdAt,
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, mapAIVisSQLiteError(err, "")
		}
		rows.Close()
	}
	return out, nil
}

// ListObservationMatches batch-loads point-in-time brand matches grouped by observation ID.
func (r *AIVisRepository) ListObservationMatches(ctx context.Context, observationIDs []uuid.UUID) (map[uuid.UUID][]aivis.Match, error) {
	uniqueIDs := aivisDedupeUUIDs(observationIDs)
	out := make(map[uuid.UUID][]aivis.Match, len(uniqueIDs))
	if len(uniqueIDs) == 0 {
		return out, nil
	}

	for start := 0; start < len(uniqueIDs); start += aivisSQLiteInChunkSize {
		end := min(start+aivisSQLiteInChunkSize, len(uniqueIDs))
		chunk := uniqueIDs[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id.String()
		}

		rows, err := r.db.ReadDB().QueryContext(ctx, `
			SELECT id, project_id, observation_id, brand_name, brand_domain,
			       is_target_brand, mentioned, cited, match_source,
			       first_mention_offset, highlight_spans_json, sentiment, score, created_at
			FROM ai_matches
			WHERE observation_id IN (`+aivisPlaceholders(len(chunk))+`)
			ORDER BY observation_id ASC, is_target_brand DESC, brand_name ASC, id ASC
		`, args...)
		if err != nil {
			return nil, mapAIVisSQLiteError(err, "")
		}

		for rows.Next() {
			var (
				idStr, projIDStr, obsIDStr string
				brandName, brandDomain     string
				isTarget, mentioned, cited int
				matchSource                string
				firstOffset                sql.NullInt64
				spansStr                   string
				sentiment                  sql.NullString
				score                      sql.NullFloat64
				createdStr                 string
			)
			if err := rows.Scan(
				&idStr, &projIDStr, &obsIDStr, &brandName, &brandDomain,
				&isTarget, &mentioned, &cited, &matchSource,
				&firstOffset, &spansStr, &sentiment, &score, &createdStr,
			); err != nil {
				rows.Close()
				return nil, mapAIVisSQLiteError(err, "")
			}
			id, err := uuid.Parse(idStr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: parse match id %q: %v", domain.ErrDatabase, idStr, err)
			}
			projID, err := uuid.Parse(projIDStr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: parse project_id %q: %v", domain.ErrDatabase, projIDStr, err)
			}
			obsID, err := uuid.Parse(obsIDStr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("%w: parse observation_id %q: %v", domain.ErrDatabase, obsIDStr, err)
			}
			createdAt, err := ParseTime(createdStr)
			if err != nil {
				rows.Close()
				return nil, err
			}
			spans := make([]domain.AIVisibilityTextSpan, 0)
			if spansStr != "" {
				if err := json.Unmarshal([]byte(spansStr), &spans); err != nil {
					rows.Close()
					return nil, fmt.Errorf("%w: unmarshal highlight_spans_json: %v", domain.ErrDatabase, err)
				}
				if spans == nil {
					spans = make([]domain.AIVisibilityTextSpan, 0)
				}
			}
			out[obsID] = append(out[obsID], aivis.Match{
				ID:                 id,
				ProjectID:          projID,
				ObservationID:      obsID,
				BrandName:          brandName,
				BrandDomain:        brandDomain,
				IsTargetBrand:      isTarget != 0,
				Mentioned:          mentioned != 0,
				Cited:              cited != 0,
				MatchSource:        matchSource,
				FirstMentionOffset: spendLedgerNullIntPtr(firstOffset),
				HighlightSpans:     spans,
				Sentiment:          nullStringPtr(sentiment),
				Score:              spendLedgerNullFloat64Ptr(score),
				CreatedAt:          createdAt,
			})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, mapAIVisSQLiteError(err, "")
		}
		rows.Close()
	}
	return out, nil
}

// ListTrendObservations loads up to maxRuns finished runs since `since` and their observations joined with target matches.
func (r *AIVisRepository) ListTrendObservations(ctx context.Context, projectID uuid.UUID, since time.Time, maxRuns int, branded string) ([]aivis.Run, []aivis.TrendObservationRow, error) {
	if maxRuns <= 0 {
		maxRuns = aivisDefaultTrendMaxRuns
	}
	if maxRuns > aivisDefaultTrendMaxRuns {
		maxRuns = aivisDefaultTrendMaxRuns
	}

	runRows, err := r.db.ReadDB().QueryContext(ctx, `
		SELECT `+aivisRunSelectCols+`
		FROM ai_runs
		WHERE project_id = ?
		  AND status NOT IN ('queued', 'running')
		  AND created_at >= ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, projectID.String(), FormatTime(since), maxRuns)
	if err != nil {
		return nil, nil, mapAIVisSQLiteError(err, "")
	}
	defer runRows.Close()

	runs := make([]aivis.Run, 0)
	runIDs := make([]uuid.UUID, 0)
	for runRows.Next() {
		run, scanErr := scanAIVisRun(runRows)
		if scanErr != nil {
			return nil, nil, mapAIVisSQLiteError(scanErr, "")
		}
		runs = append(runs, run)
		runIDs = append(runIDs, run.ID)
	}
	if err := runRows.Err(); err != nil {
		return nil, nil, mapAIVisSQLiteError(err, "")
	}
	if len(runIDs) == 0 {
		return runs, []aivis.TrendObservationRow{}, nil
	}

	args := make([]any, 0, 1+len(runIDs))
	args = append(args, projectID.String())
	for _, id := range runIDs {
		args = append(args, id.String())
	}

	obsQuery := `
		SELECT
			r.id, r.created_at,
			o.id, o.prompt_id, o.engine, o.branded,
			r.country_code, r.location_code, r.language_code,
			o.collection_status, o.outcome_status,
			m.brand_name, m.brand_domain,
			COALESCE(m.mentioned, 0), COALESCE(m.cited, 0)
		FROM ai_observations o
		JOIN ai_runs r ON r.id = o.run_id
		LEFT JOIN ai_matches m
		       ON m.observation_id = o.id
		      AND m.is_target_brand = 1
		WHERE o.project_id = ?
		  AND o.run_id IN (` + aivisPlaceholders(len(runIDs)) + `)
	`
	switch strings.ToLower(strings.TrimSpace(branded)) {
	case "neutral":
		obsQuery += ` AND o.branded = 0`
	case "branded":
		obsQuery += ` AND o.branded = 1`
	}
	obsQuery += ` ORDER BY r.created_at ASC, o.id ASC`

	obsRows, err := r.db.ReadDB().QueryContext(ctx, obsQuery, args...)
	if err != nil {
		return nil, nil, mapAIVisSQLiteError(err, "")
	}
	defer obsRows.Close()

	trendObs := make([]aivis.TrendObservationRow, 0)
	for obsRows.Next() {
		var (
			runIDStr, runCreatedStr string
			obsIDStr, promptIDStr   string
			engineStr               string
			brandedInt              int
			countryCode             string
			locationCode            int
			languageCode            string
			collectionStatus        string
			outcomeStatus           sql.NullString
			brandName, brandDomain  sql.NullString
			mentionedInt, citedInt  int
		)
		if err := obsRows.Scan(
			&runIDStr,
			&runCreatedStr,
			&obsIDStr,
			&promptIDStr,
			&engineStr,
			&brandedInt,
			&countryCode,
			&locationCode,
			&languageCode,
			&collectionStatus,
			&outcomeStatus,
			&brandName,
			&brandDomain,
			&mentionedInt,
			&citedInt,
		); err != nil {
			return nil, nil, mapAIVisSQLiteError(err, "")
		}
		runID, err := uuid.Parse(runIDStr)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: parse run_id %q: %v", domain.ErrDatabase, runIDStr, err)
		}
		runCreatedAt, err := ParseTime(runCreatedStr)
		if err != nil {
			return nil, nil, err
		}
		obsID, err := uuid.Parse(obsIDStr)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: parse observation_id %q: %v", domain.ErrDatabase, obsIDStr, err)
		}
		promptID, err := uuid.Parse(promptIDStr)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: parse prompt_id %q: %v", domain.ErrDatabase, promptIDStr, err)
		}
		trendObs = append(trendObs, aivis.TrendObservationRow{
			RunID:             runID,
			RunCreatedAt:      runCreatedAt,
			ObservationID:     obsID,
			PromptID:          promptID,
			Engine:            aivis.Engine(engineStr),
			Branded:           brandedInt != 0,
			CountryCode:       countryCode,
			LocationCode:      locationCode,
			LanguageCode:      languageCode,
			CollectionStatus:  collectionStatus,
			OutcomeStatus:     nullStringPtr(outcomeStatus),
			TargetBrandName:   nullStringPtr(brandName),
			TargetBrandDomain: nullStringPtr(brandDomain),
			TargetMentioned:   mentionedInt != 0,
			TargetCited:       citedInt != 0,
		})
	}
	if err := obsRows.Err(); err != nil {
		return nil, nil, mapAIVisSQLiteError(err, "")
	}
	return runs, trendObs, nil
}
