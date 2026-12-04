// Package rank implements organic rank tracking: tracked keyword configurations,
// durable rank_check jobs and historical position snapshots.
package rank

import (
	"math"
	"time"

	"github.com/google/uuid"
)

// Canonical constants and caps (Spec 3.1).
const (
	JobTypeRankCheck         = "rank_check"
	EventRankProgress        = "rank.progress"
	MaxConfigsPerProject     = 500
	MaxKeywordsPerConfig     = 5000
	MaxTrackedKeywordRunes   = 200
	MaxTasksPerPost          = 100
	MaxReadsPerCheck         = 2
	TaskGetConcurrency       = 25
	TaskGetBatchFloor        = 1 * time.Second // <= 1,500 req/min per job
	TaskGetsPerCollectChunk  = 500
	StragglerShare           = 0.02             // <= 2% carried into round 2
	ReadWindow               = 60 * time.Minute // No round-2 starts after 60m
	DelayedNoticeAfter       = 60 * time.Minute // UI delayed banner threshold
	OrphanRunReconcileWindow = 35 * time.Minute // Mirror aivis orphan-run window (job_id IS NULL)
	StuckRunTimeout          = 12 * time.Hour   // Hard cap before stale active run is reconciled
	MaxGotoURLsPerRequest    = 100              // Matches external.MaxGotoURLsPerRequest
	UncheckedKeywordsShown   = 10
	QueuedBasePageCostUSD    = 0.0006  // First 10 results (standard queue)
	QueuedExtraPageCostUSD   = 0.00045 // Each additional page of 10 (75% of base)
	RankCheckDelayedError    = "Our search data provider didn't return results in time."
)

// Read-model defaults and bounds.
const (
	// StalePollGrace is how far past next_poll_at a sleeping job may be before the run
	// is reported as maybe_stale.
	StalePollGrace       = 15 * time.Minute
	DefaultComparePeriod = "7d"
	DefaultHistoryDays   = 365
	MaxHistoryDays       = 730
	DefaultMatrixRuns    = 12
	MaxMatrixRuns        = 26
)

// Device selection stored on rank_tracking_configs.devices and rank_snapshots.device.
const (
	DevicesBoth   = "both"
	DeviceDesktop = "desktop"
	DeviceMobile  = "mobile"
)

// Schedule intervals stored on rank_tracking_configs.schedule_interval.
const (
	IntervalManual  = "manual"
	IntervalDaily   = "daily"
	IntervalWeekly  = "weekly"
	IntervalMonthly = "monthly"
)

// Run triggers stored on rank_check_runs.trigger.
const (
	TriggerManual    = "manual"
	TriggerScheduled = "scheduled"
)

// Run statuses stored on rank_check_runs.status.
const (
	RunPending   = "pending"
	RunRunning   = "running"
	RunCompleted = "completed"
	RunPartial   = "partial"
	RunFailed    = "failed"
	RunCancelled = "cancelled"
)

// IsTerminalRunStatus reports whether status is a finished run state (completed,
// partial, failed or cancelled).
func IsTerminalRunStatus(status string) bool {
	switch status {
	case RunCompleted, RunPartial, RunFailed, RunCancelled:
		return true
	}
	return false
}

// RoundCostUSD rounds a USD amount to 6 decimals, the NUMERIC(12, 6) scale of the
// rank_check_runs cost columns, so both backends store identical values.
func RoundCostUSD(x float64) float64 {
	return math.Round(x*1e6) / 1e6
}

// Skip reasons stored on rank_tracking_configs.last_skip_reason.
const (
	SkipNoKeywords        = "no_keywords"
	SkipBudgetExceeded    = "budget_exceeded"
	SkipActiveJobInFlight = "active_job_in_flight"
)

// Surface selects the locked create defaults (Spec 3.1, D24).
type Surface string

const (
	// SurfaceUI covers REST and CLI: devices both, depth 20, weekly.
	SurfaceUI Surface = "ui"
	// SurfaceMCP covers MCP tools: devices mobile, depth 40, manual, project-domain fallback.
	SurfaceMCP Surface = "mcp"
)

// Config is one rank_tracking_configs row. CronExpr is derived from the linked
// schedules row and is nil when no schedule is linked.
type Config struct {
	ID                  uuid.UUID  `json:"id"`
	ProjectID           uuid.UUID  `json:"project_id"`
	Domain              string     `json:"domain"`
	CountryCode         string     `json:"country_code"`
	LocationCode        int        `json:"location_code"`
	LanguageCode        string     `json:"language_code"`
	LocationName        *string    `json:"location_name"`
	Devices             string     `json:"devices"`
	SERPDepth           int        `json:"serp_depth"`
	ScheduleInterval    string     `json:"schedule_interval"`
	ScheduleID          *uuid.UUID `json:"schedule_id"`
	ScheduleTimezone    string     `json:"schedule_timezone"`
	IsActive            bool       `json:"is_active"`
	LastSuccessfulRunAt *time.Time `json:"last_successful_run_at"`
	NextCheckAt         *time.Time `json:"next_check_at"`
	LastSkipReason      *string    `json:"last_skip_reason"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	CronExpr            *string    `json:"cron_expr"`
}

// ConfigSummary is an active config plus its current tracked keyword count.
type ConfigSummary struct {
	Config
	KeywordCount int `json:"keyword_count"`
}

// Keyword is one rank_tracking_keywords row.
type Keyword struct {
	ID                uuid.UUID  `json:"id"`
	ConfigID          uuid.UUID  `json:"config_id"`
	ProjectID         uuid.UUID  `json:"project_id"`
	Keyword           string     `json:"keyword"`
	MatchCase         bool       `json:"match_case"`
	SearchVolume      *int       `json:"search_volume"`
	KeywordDifficulty *int       `json:"keyword_difficulty"`
	CPC               *float64   `json:"cpc"`
	MetricsFetchedAt  *time.Time `json:"metrics_fetched_at"`
	PinnedAt          *time.Time `json:"pinned_at"`
	CreatedAt         time.Time  `json:"created_at"`
}

// Run is one rank_check_runs row.
type Run struct {
	ID               uuid.UUID  `json:"id"`
	ConfigID         uuid.UUID  `json:"config_id"`
	ProjectID        uuid.UUID  `json:"project_id"`
	JobID            *uuid.UUID `json:"job_id"`
	Trigger          string     `json:"trigger"`
	Status           string     `json:"status"`
	KeywordsTotal    int        `json:"keywords_total"`
	KeywordsChecked  int        `json:"keywords_checked"`
	IsSubsetRun      bool       `json:"is_subset_run"`
	EstimatedCostUSD float64    `json:"estimated_cost_usd"`
	ActualCostUSD    float64    `json:"actual_cost_usd"`
	ErrorMessage     *string    `json:"error_message"`
	StartedAt        time.Time  `json:"started_at"`
	CompletedAt      *time.Time `json:"completed_at"`
}

// Snapshot is one rank_snapshots row. KeywordID carries no foreign key, so a
// snapshot outlives the deletion of its tracked keyword.
type Snapshot struct {
	ID           uuid.UUID `json:"id"`
	RunID        uuid.UUID `json:"run_id"`
	ConfigID     uuid.UUID `json:"config_id"`
	ProjectID    uuid.UUID `json:"project_id"`
	KeywordID    uuid.UUID `json:"keyword_id"`
	Keyword      string    `json:"keyword"`
	Device       string    `json:"device"`
	Position     *int      `json:"position"`
	URL          *string   `json:"url"`
	SERPFeatures []string  `json:"serp_features"`
	CheckedAt    time.Time `json:"checked_at"`
}

// NewKeyword is one keyword to insert. A zero CreatedAt means the adapter's current
// time; callers with an injected clock pass it explicitly.
type NewKeyword struct {
	Keyword           string
	MatchCase         bool
	SearchVolume      *int
	KeywordDifficulty *int
	CPC               *float64
	MetricsFetchedAt  *time.Time
	CreatedAt         time.Time
}

// KeywordMetricsUpdate overwrites the cached metrics of one tracked keyword.
type KeywordMetricsUpdate struct {
	KeywordID         uuid.UUID
	SearchVolume      *int
	KeywordDifficulty *int
	CPC               *float64
	FetchedAt         time.Time
}

// RunUpdate is a guarded transition of an active run. A nil pointer and an empty
// Status leave the column unchanged, except that a terminal Status writes
// ErrorMessage exactly (nil clears a provisional error). A terminal Status requires
// CompletedAt from the caller's clock; a nil CompletedAt gives domain.ErrValidation.
type RunUpdate struct {
	Status           string
	KeywordsTotal    *int
	KeywordsChecked  *int
	EstimatedCostUSD *float64
	ActualCostUSD    *float64
	ErrorMessage     *string
	CompletedAt      *time.Time
}

// ActiveRunState pairs the active (pending or running) run with its linked job,
// read through one LEFT JOIN (D11). A deleted job row nulls job_id (ON DELETE SET
// NULL), so Run.JobID and every Job* field are nil together.
type ActiveRunState struct {
	Run               Run        `json:"run"`
	JobStatus         *string    `json:"job_status"`
	JobNextPollAt     *time.Time `json:"job_next_poll_at"`
	JobLeaseExpiresAt *time.Time `json:"job_lease_expires_at"`
}

// PairKey addresses one (keyword, device) snapshot pair inside a run.
type PairKey struct {
	KeywordID uuid.UUID
	Device    string
}

// SnapshotURL is a snapshot id with its stored URL.
type SnapshotURL struct {
	ID  uuid.UUID
	URL string
}

// TrendRow holds the per-run position buckets of one device. Every count is in
// keywords, because a run holds at most one snapshot per (keyword, device).
type TrendRow struct {
	RunID     uuid.UUID
	StartedAt time.Time
	// KeywordsTotal is rank_check_runs.keywords_total: the keywords the run set out to
	// check, which is the per-device target, so not_checked = max(0, KeywordsTotal - Total).
	KeywordsTotal int
	Top3          int
	Top4to10      int
	Top11to20     int
	// Total counts the run's snapshots for this device, NULL positions included, so
	// not_ranking = Total - Top3 - Top4to10 - Top11to20.
	Total int
}

// MatrixData is the raw position-matrix read. Runs are the newest finished non-subset
// runs, ordered oldest to newest. Keywords are the tracked keywords in pin order, or
// the single requested keyword; a requested keyword that only survives in snapshots
// is synthesized from them and flagged in Removed. Snapshots cover exactly those runs,
// that device and those keywords.
type MatrixData struct {
	Runs      []Run
	Keywords  []Keyword
	Removed   map[uuid.UUID]bool
	Snapshots []Snapshot
}

// RankCheckPayload is the rank_check job payload (D22), a superset of the schedule
// payload {"config_id","project_id","trigger"}.
type RankCheckPayload struct {
	ConfigID   uuid.UUID   `json:"config_id"`
	ProjectID  uuid.UUID   `json:"project_id"`
	RunID      *uuid.UUID  `json:"run_id,omitempty"`
	Trigger    string      `json:"trigger"`
	KeywordIDs []uuid.UUID `json:"keyword_ids,omitempty"`
	MaxCostUSD *float64    `json:"max_cost_usd,omitempty"`
}

// RankCheckCheckpoint is the durable jobs.checkpoint_json of a rank_check job (Spec 3.3).
type RankCheckCheckpoint struct {
	Phase             string       `json:"phase"` // prepare | r1_post | r1_poll | r2_plan | r2_post | r2_poll | drop_misses | goto_unwrap | finalize
	RunID             uuid.UUID    `json:"run_id"`
	ConfigID          uuid.UUID    `json:"config_id"`
	ProjectID         uuid.UUID    `json:"project_id"`
	Domain            string       `json:"domain"`
	LocationCode      int          `json:"location_code"`
	LanguageCode      string       `json:"language_code"`
	LocationName      *string      `json:"location_name,omitempty"`
	Devices           string       `json:"devices"`
	SERPDepth         int          `json:"serp_depth"`
	Trigger           string       `json:"trigger"`
	ReadsEndAt        time.Time    `json:"reads_end_at"`
	Keywords          []KeywordRef `json:"keywords"`
	FewEnoughToCarry  int          `json:"few_enough_to_carry"`
	PendingTasks      []PostedTask `json:"pending_tasks,omitempty"`
	CarriedStragglers []PostedTask `json:"carried_stragglers,omitempty"`
	PollRound         int          `json:"poll_round"`
	RetryPass         int          `json:"retry_pass"`
	RetryPairs        []PairReads  `json:"retry_pairs,omitempty"`
	RankedEarlier     []bool       `json:"ranked_earlier,omitempty"`
	PolledKeys        []string     `json:"polled_keys,omitempty"`
	FirstReadTimedOut bool         `json:"first_read_timed_out"`
	BatchError        *string      `json:"batch_error,omitempty"`
	ActualCostUSD     float64      `json:"actual_cost_usd"`
}

// KeywordRef is a tracked keyword captured in the checkpoint.
type KeywordRef struct {
	ID      uuid.UUID `json:"id"`
	Keyword string    `json:"keyword"`
}

// PostedTask is one accepted task_post entry awaiting task_get.
type PostedTask struct {
	TaskID    string    `json:"task_id"`
	KeywordID uuid.UUID `json:"keyword_id"`
	Keyword   string    `json:"keyword"`
	Device    string    `json:"device"`
}

// PairReads records the positions read for one (keyword, device) pair. A nil entry
// is an answered read with no target match, or a failed read.
type PairReads struct {
	Reads    []*int `json:"reads"`
	Answered bool   `json:"answered"`
}

// PostBatchOutput is the cached result of one paid task_post step (D9). Vendor
// outcomes never fail the step: charged errors keep CostUSD and refusals land in Error.
type PostBatchOutput struct {
	Accepted []PostedTask `json:"accepted"`
	CostUSD  float64      `json:"cost_usd"`
	Error    *string      `json:"error,omitempty"`
}

// RankProgressEvent is the rank.progress SSE payload (Spec 4.2, D21). Phase is one of
// prepare, r1_post, r1_poll, r2_retry, goto_unwrap, completed, partial, failed or cancelled.
type RankProgressEvent struct {
	ProjectID         uuid.UUID  `json:"project_id"`
	ConfigID          uuid.UUID  `json:"config_id"`
	RunID             uuid.UUID  `json:"run_id"`
	JobID             uuid.UUID  `json:"job_id"`
	Phase             string     `json:"phase"`
	KeywordsChecked   int        `json:"keywords_checked"`
	KeywordsTotal     int        `json:"keywords_total"`
	PendingTasks      int        `json:"pending_tasks"`
	StragglersCarried int        `json:"stragglers_carried"`
	PollRound         int        `json:"poll_round"`
	NextPollAt        *time.Time `json:"next_poll_at"`
}
