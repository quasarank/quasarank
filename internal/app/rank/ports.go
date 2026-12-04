package rank

import (
	"context"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// Consumer ports (D6). Each is a method subset that an existing concrete type satisfies
// as-is, so the composition root wires those types directly:
//   - SERPGateway: *external.DataForSEOClient
//   - BudgetReader (pricing.go): *external.BudgetGuard
//   - ProjectReader: *projects.Service
//   - MetricsCache: keywords.Repository
//   - MetricsRefresher: *keywords.Service
//   - JobEnqueuer: *jobs.Engine
//   - ScheduleStore: *jobs.Repository

// SERPGateway is the DataForSEO surface a rank check uses: paid batch task_post, free
// task_get and /goto unwrapping, and the free sandbox location probe.
type SERPGateway interface {
	DoPaidMultiTask(ctx context.Context, req external.PaidCallRequest, decodeFn func(tasks []external.DataForSEOTask) error) (external.PaidCallResponse, error)
	FetchTaskResult(ctx context.Context, taskGetPath string) (external.TaskGetOutcome, error)
	ResolveGotoURLs(ctx context.Context, gotoURLs []string) (map[string]string, error)
	ProbeSERPLocation(ctx context.Context, locationName, languageCode string) error
}

// ProjectReader loads a project for scope checks, market defaults and the domain fallback.
type ProjectReader interface {
	Get(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error)
}

// MetricsCache reads stored national keyword metrics at zero cost (never a vendor call).
type MetricsCache interface {
	GetCachedKeywordMetrics(ctx context.Context, projectID uuid.UUID, locationCode int, languageCode string, keywords []string) (map[string]keywords.CachedKeywordMetric, error)
}

// MetricsRefresher runs an explicit, budget-guarded keyword metrics lookup.
type MetricsRefresher interface {
	GetKeywordMetrics(ctx context.Context, in keywords.GetKeywordMetricsInput) (keywords.GetKeywordMetricsResult, error)
}

// JobEnqueuer enqueues durable jobs.
type JobEnqueuer interface {
	Enqueue(ctx context.Context, req jobs.EnqueueRequest) (jobs.Job, error)
}

// ScheduleStore creates, edits and deletes the schedules row a scheduled config owns.
type ScheduleStore interface {
	CreateSchedule(ctx context.Context, in jobs.CreateScheduleInput) (jobs.Schedule, error)
	UpdateSchedule(ctx context.Context, id uuid.UUID, patch jobs.UpdateScheduleInput) (jobs.Schedule, error)
	DeleteSchedule(ctx context.Context, id uuid.UUID) error
	GetSchedule(ctx context.Context, id uuid.UUID) (jobs.Schedule, error)
}
