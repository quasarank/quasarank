package rank

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Repository is the driver-free persistence port over the four rank_* tables,
// implemented by internal/infra/{postgres,sqlite}/rank_repo.go.
//
// Conventions shared by both adapters:
//   - Zero IDs are replaced with uuid.New(); zero timestamps with the current UTC time.
//   - Text and JSON arguments pass through domain.SanitizeNUL / SanitizeNULJSON.
//   - Costs are rounded to 6 decimals.
//   - Unique violations map to domain.ErrConflict, CHECK violations to
//     domain.ErrValidation and missing rows to domain.ErrNotFound.
//   - "Finished" means rank_check_runs.status IN ('completed','partial'). Snapshot
//     reads only see finished runs; trend and matrix reads also exclude subset runs.
type Repository interface {
	// InsertOrReactivateConfig inserts cfg, or reactivates the archived row with the
	// same (project_id, domain, location_code, language_code, location_name) tuple,
	// in one transaction. A reactivation overwrites the settings, sets is_active,
	// clears last_skip_reason, keeps the row id and any schedule link, and returns
	// true. An active row with the same tuple gives domain.ErrConflict; reaching
	// maxActive active configs gives domain.ErrValidation.
	InsertOrReactivateConfig(ctx context.Context, cfg Config, maxActive int) (Config, bool, error)
	// GetConfig returns the project-scoped config, archived rows included.
	GetConfig(ctx context.Context, projectID, configID uuid.UUID) (Config, error)
	// ListActiveConfigs returns active configs oldest first with keyword counts.
	ListActiveConfigs(ctx context.Context, projectID uuid.UUID) ([]ConfigSummary, error)
	// CountActiveConfigs counts the project's active configs.
	CountActiveConfigs(ctx context.Context, projectID uuid.UUID) (int, error)
	// UpdateConfig writes the domain, market, location, devices, depth, schedule
	// interval and timezone of the project-scoped row and returns the stored config.
	// It never writes is_active (cfg.IsActive is ignored): ArchiveConfig and
	// InsertOrReactivateConfig are the only writers, so archiving always disables the
	// schedule and reactivation always enforces the active-config cap. Schedule link,
	// skip reason and success time have dedicated setters. A tuple collision gives
	// domain.ErrConflict.
	UpdateConfig(ctx context.Context, cfg Config) (Config, error)
	// SetScheduleLink writes schedule_id and next_check_at exactly (nil clears).
	SetScheduleLink(ctx context.Context, configID uuid.UUID, scheduleID *uuid.UUID, nextCheckAt *time.Time) error
	// ArchiveConfig sets is_active = false and disables the linked schedule in one transaction.
	ArchiveConfig(ctx context.Context, projectID, configID uuid.UUID) error
	// DeleteConfig deletes the config (cascading keywords, runs and snapshots) and its
	// linked schedule in one transaction.
	DeleteConfig(ctx context.Context, projectID, configID uuid.UUID) error
	// SetSkipReason writes last_skip_reason exactly (nil clears).
	SetSkipReason(ctx context.Context, configID uuid.UUID, reason *string) error
	// MarkConfigSucceeded sets last_successful_run_at = at and clears last_skip_reason.
	MarkConfigSucceeded(ctx context.Context, configID uuid.UUID, at time.Time) error

	// ListKeywords returns the config's keywords pinned first (newest pin first),
	// then created_at ascending.
	ListKeywords(ctx context.Context, configID uuid.UUID) ([]Keyword, error)
	// GetKeywordsByIDs returns the listed keywords that belong to configID, in pin order.
	GetKeywordsByIDs(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]Keyword, error)
	// CountKeywords counts the config's tracked keywords.
	CountKeywords(ctx context.Context, configID uuid.UUID) (int, error)
	// InsertKeywords inserts with ON CONFLICT (config_id, keyword) DO NOTHING and
	// returns only the inserted rows, in input order. A config outside projectID
	// gives domain.ErrNotFound.
	InsertKeywords(ctx context.Context, projectID, configID uuid.UUID, keywords []NewKeyword) ([]Keyword, error)
	// DeleteKeywords deletes the listed keywords of configID and returns the deleted
	// ids. Snapshots are untouched.
	DeleteKeywords(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// SetKeywordsPinned writes pinned_at (nil unpins) and returns the rows changed.
	SetKeywordsPinned(ctx context.Context, configID uuid.UUID, ids []uuid.UUID, pinnedAt *time.Time) (int, error)
	// UpdateKeywordMetrics overwrites cached metrics and returns the rows changed.
	UpdateKeywordMetrics(ctx context.Context, configID uuid.UUID, updates []KeywordMetricsUpdate) (int, error)

	// TryCreateRun inserts a run in one transaction. A config outside run.ProjectID
	// gives domain.ErrNotFound; an existing active run of the config gives
	// domain.ErrConflict (rank_check_runs_one_active_per_config_idx).
	TryCreateRun(ctx context.Context, run Run) (Run, error)
	// AttachRunJob links jobID onto the run.
	AttachRunJob(ctx context.Context, runID, jobID uuid.UUID) error
	// GetActiveRun returns the config's active run joined with its job, or (nil, nil).
	GetActiveRun(ctx context.Context, configID uuid.UUID) (*ActiveRunState, error)
	// TransitionRun applies upd WHERE status IN ('pending','running') and reports
	// whether a row changed. A terminal upd.Status without upd.CompletedAt gives
	// domain.ErrValidation; see RunUpdate for the ErrorMessage rules.
	TransitionRun(ctx context.Context, runID uuid.UUID, upd RunUpdate) (bool, error)
	// GetRun returns a run scoped to project and config.
	GetRun(ctx context.Context, projectID, configID, runID uuid.UUID) (Run, error)
	// GetLatestRun returns the newest run of any status (started_at DESC, id DESC), or nil.
	GetLatestRun(ctx context.Context, configID uuid.UUID) (*Run, error)
	// GetLatestFinishedRun returns the newest finished run, or nil.
	GetLatestFinishedRun(ctx context.Context, configID uuid.UUID) (*Run, error)
	// ListRuns returns the newest runs of any status, bounded by limit (1..100, default 20).
	ListRuns(ctx context.Context, configID uuid.UUID, limit int) ([]Run, error)

	// InsertSnapshots inserts with ON CONFLICT (run_id, keyword_id, device) DO NOTHING
	// and returns the rows inserted.
	InsertSnapshots(ctx context.Context, snaps []Snapshot) (int, error)
	// UpsertSnapshots inserts or overwrites position, url and serp_features.
	UpsertSnapshots(ctx context.Context, snaps []Snapshot) error
	// ListRunSnapshots returns every snapshot of the run, whatever the run status.
	ListRunSnapshots(ctx context.Context, runID uuid.UUID) ([]Snapshot, error)
	// RecomputeKeywordsChecked counts the run's distinct snapshot keywords, overall and
	// per device, and stores the total on the run while it is still active.
	RecomputeKeywordsChecked(ctx context.Context, runID uuid.UUID) (int, map[string]int, error)
	// DeleteNullSnapshots deletes the listed pairs of the run whose position IS NULL.
	DeleteNullSnapshots(ctx context.Context, runID uuid.UUID, pairs []PairKey) (int, error)
	// ListRunSnapshotURLs returns the run's snapshots that carry a URL.
	ListRunSnapshotURLs(ctx context.Context, runID uuid.UUID) ([]SnapshotURL, error)
	// UpdateSnapshotURLs rewrites snapshot URLs by snapshot id in one transaction.
	UpdateSnapshotURLs(ctx context.Context, urls map[uuid.UUID]string) error

	// GetBestPositionsForKeywords returns MIN(position) over finished runs for each
	// listed keyword that has a snapshot; a keyword never ranked maps to nil.
	GetBestPositionsForKeywords(ctx context.Context, configID uuid.UUID, keywordIDs []uuid.UUID) (map[uuid.UUID]*int, error)
	// GetLatestSnapshots returns the newest finished snapshot per (keyword, device).
	GetLatestSnapshots(ctx context.Context, configID uuid.UUID) ([]Snapshot, error)
	// GetComparisonSnapshots returns the newest finished snapshot per (keyword, device)
	// with checked_at <= notAfter.
	GetComparisonSnapshots(ctx context.Context, configID uuid.UUID, notAfter time.Time) ([]Snapshot, error)
	// GetEarliestSnapshotsForKeywords returns the oldest finished snapshot per
	// (keyword, device) for the listed keywords.
	GetEarliestSnapshotsForKeywords(ctx context.Context, configID uuid.UUID, keywordIDs []uuid.UUID) ([]Snapshot, error)
	// GetNewestSnapshotAt returns MAX(checked_at) over finished snapshots, or nil.
	GetNewestSnapshotAt(ctx context.Context, configID uuid.UUID) (*time.Time, error)
	// GetKeywordHistory returns finished snapshots of one keyword with checked_at >=
	// since, oldest first. It works for removed keywords.
	GetKeywordHistory(ctx context.Context, configID, keywordID uuid.UUID, since time.Time) ([]Snapshot, error)
	// GetConfigTrend returns one row per finished non-subset run with started_at >=
	// since, oldest first.
	GetConfigTrend(ctx context.Context, configID uuid.UUID, device string, since time.Time) ([]TrendRow, error)
	// GetPositionMatrix returns the newest runLimit finished non-subset runs with
	// their snapshots for device; see MatrixData.
	GetPositionMatrix(ctx context.Context, configID uuid.UUID, device string, runLimit int, keywordID *uuid.UUID) (MatrixData, error)
}
