package jobs

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// Repository provides validated read/write access to jobs, job steps, and schedules
// backed by a Store implementation.
type Repository struct {
	store Store
	now   func() time.Time
}

// NewRepository constructs a Store-backed jobs and schedules Repository.
func NewRepository(store Store) *Repository {
	return &Repository{
		store: store,
		now:   time.Now,
	}
}

// ListJobs queries jobs matching optional project_id, job_type, and status filters
// with bounded pagination (limit 1..200, default 50) and returns the rows plus total count.
func (r *Repository) ListJobs(ctx context.Context, filter ListJobsFilter) ([]Job, int, error) {
	limit := filter.Limit
	if limit == 0 {
		limit = defaultListJobsLimit
	}
	if limit < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be >= 0", domain.ErrValidation)
	}
	if limit > maxListJobsLimit {
		limit = maxListJobsLimit
	}
	if filter.Offset < 0 {
		return nil, 0, fmt.Errorf("%w: offset must be >= 0", domain.ErrValidation)
	}
	if filter.Status != "" && !filter.Status.IsValid() {
		return nil, 0, fmt.Errorf("%w: invalid job status %q", domain.ErrValidation, filter.Status)
	}

	filter.JobType = strings.TrimSpace(domain.SanitizeNUL(filter.JobType))
	return r.store.ListJobs(ctx, filter, limit)
}

// GetJob loads a single job by ID.
func (r *Repository) GetJob(ctx context.Context, jobID uuid.UUID) (Job, error) {
	return r.store.GetJob(ctx, jobID)
}

// GetJobWithSteps loads a job and its ordered idempotent step ledger.
func (r *Repository) GetJobWithSteps(ctx context.Context, jobID uuid.UUID) (Job, []JobStep, error) {
	return r.store.GetJobWithSteps(ctx, jobID)
}

// ListSchedules lists schedules matching optional project_id and enabled filters.
func (r *Repository) ListSchedules(ctx context.Context, filter ListSchedulesFilter) ([]Schedule, error) {
	return r.store.ListSchedules(ctx, filter)
}

// GetSchedule loads a schedule by ID.
func (r *Repository) GetSchedule(ctx context.Context, id uuid.UUID) (Schedule, error) {
	return r.store.GetSchedule(ctx, id)
}

// CreateSchedule validates and inserts a new recurring schedule.
func (r *Repository) CreateSchedule(ctx context.Context, in CreateScheduleInput) (Schedule, error) {
	name := strings.TrimSpace(domain.SanitizeNUL(in.Name))
	if n := utf8.RuneCountInString(name); n < 1 || n > 120 {
		return Schedule{}, fmt.Errorf("%w: schedule name must be 1..120 characters", domain.ErrValidation)
	}

	jobType := strings.TrimSpace(domain.SanitizeNUL(in.JobType))
	if n := utf8.RuneCountInString(jobType); n < 1 || n > 80 {
		return Schedule{}, fmt.Errorf("%w: job_type must be 1..80 characters", domain.ErrValidation)
	}

	payload, err := normalizeJSONPayload(in.PayloadJSON, "payload_json")
	if err != nil {
		return Schedule{}, err
	}

	tz := strings.TrimSpace(domain.SanitizeNUL(in.Timezone))
	if tz == "" {
		tz = "UTC"
	}
	if utf8.RuneCountInString(tz) > 64 {
		return Schedule{}, fmt.Errorf("%w: timezone must be <= 64 characters", domain.ErrValidation)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return Schedule{}, fmt.Errorf("%w: invalid timezone %q", domain.ErrValidation, tz)
	}

	policy := strings.TrimSpace(domain.SanitizeNUL(in.MisfirePolicy))
	if policy == "" {
		policy = MisfirePolicyCoalesceOne
	}
	if policy != MisfirePolicyCoalesceOne && policy != MisfirePolicySkip {
		return Schedule{}, fmt.Errorf("%w: invalid misfire_policy %q", domain.ErrValidation, policy)
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	kind := strings.TrimSpace(domain.SanitizeNUL(in.ScheduleKind))
	var cronExpr *string
	var intervalSec *int
	now := r.now().UTC()
	var nextRun time.Time

	switch kind {
	case ScheduleKindCron:
		if in.CronExpr == nil || in.IntervalSeconds != nil {
			return Schedule{}, fmt.Errorf("%w: cron schedule requires cron_expr and forbids interval_seconds", domain.ErrValidation)
		}
		expr := strings.TrimSpace(domain.SanitizeNUL(*in.CronExpr))
		if err := ValidateCronExpr(expr); err != nil {
			return Schedule{}, err
		}
		cronExpr = &expr
		if in.NextRunAt != nil {
			nextRun = in.NextRunAt.UTC()
		} else {
			nextRun, err = NextCronTime(expr, tz, now)
			if err != nil {
				return Schedule{}, err
			}
		}
	case ScheduleKindInterval:
		if in.IntervalSeconds == nil || in.CronExpr != nil {
			return Schedule{}, fmt.Errorf("%w: interval schedule requires interval_seconds and forbids cron_expr", domain.ErrValidation)
		}
		sec := *in.IntervalSeconds
		if sec < minIntervalSeconds {
			return Schedule{}, fmt.Errorf("%w: interval_seconds must be >= %d", domain.ErrValidation, minIntervalSeconds)
		}
		intervalSec = &sec
		if in.NextRunAt != nil {
			nextRun = in.NextRunAt.UTC()
		} else {
			nextRun = now.Add(time.Duration(sec) * time.Second)
		}
	default:
		return Schedule{}, fmt.Errorf("%w: schedule_kind must be 'cron' or 'interval'", domain.ErrValidation)
	}

	return r.store.CreateSchedule(ctx, Schedule{
		ID:              uuid.New(),
		ProjectID:       in.ProjectID,
		Name:            name,
		JobType:         jobType,
		PayloadJSON:     payload,
		ScheduleKind:    kind,
		CronExpr:        cronExpr,
		IntervalSeconds: intervalSec,
		Timezone:        tz,
		Enabled:         enabled,
		MisfirePolicy:   policy,
		NextRunAt:       nextRun.UTC(),
		CreatedAt:       now,
		UpdatedAt:       now,
	})
}

// UpdateSchedule applies a validated partial update to an existing schedule.
func (r *Repository) UpdateSchedule(ctx context.Context, id uuid.UUID, patch UpdateScheduleInput) (Schedule, error) {
	return r.store.UpdateSchedule(ctx, id, func(cur Schedule) (Schedule, error) {
		cadenceChanged := false

		if patch.Name != nil {
			name := strings.TrimSpace(domain.SanitizeNUL(*patch.Name))
			if n := utf8.RuneCountInString(name); n < 1 || n > 120 {
				return Schedule{}, fmt.Errorf("%w: schedule name must be 1..120 characters", domain.ErrValidation)
			}
			cur.Name = name
		}

		if patch.PayloadJSON != nil {
			payload, err := normalizeJSONPayload(*patch.PayloadJSON, "payload_json")
			if err != nil {
				return Schedule{}, err
			}
			cur.PayloadJSON = payload
		}

		if patch.Timezone != nil {
			tz := strings.TrimSpace(domain.SanitizeNUL(*patch.Timezone))
			if tz == "" || utf8.RuneCountInString(tz) > 64 {
				return Schedule{}, fmt.Errorf("%w: timezone must be 1..64 characters", domain.ErrValidation)
			}
			if _, err := time.LoadLocation(tz); err != nil {
				return Schedule{}, fmt.Errorf("%w: invalid timezone %q", domain.ErrValidation, tz)
			}
			if tz != cur.Timezone {
				cadenceChanged = true
			}
			cur.Timezone = tz
		}

		if patch.Enabled != nil {
			cur.Enabled = *patch.Enabled
		}

		if patch.MisfirePolicy != nil {
			policy := strings.TrimSpace(domain.SanitizeNUL(*patch.MisfirePolicy))
			if policy != MisfirePolicyCoalesceOne && policy != MisfirePolicySkip {
				return Schedule{}, fmt.Errorf("%w: invalid misfire_policy %q", domain.ErrValidation, policy)
			}
			cur.MisfirePolicy = policy
		}

		if patch.ScheduleKind != nil {
			kind := strings.TrimSpace(domain.SanitizeNUL(*patch.ScheduleKind))
			if kind != ScheduleKindCron && kind != ScheduleKindInterval {
				return Schedule{}, fmt.Errorf("%w: schedule_kind must be 'cron' or 'interval'", domain.ErrValidation)
			}
			if kind != cur.ScheduleKind {
				cadenceChanged = true
				if kind == ScheduleKindCron {
					cur.IntervalSeconds = nil
				} else {
					cur.CronExpr = nil
				}
			}
			cur.ScheduleKind = kind
		}

		if patch.CronExpr != nil {
			expr := strings.TrimSpace(domain.SanitizeNUL(*patch.CronExpr))
			if cur.CronExpr == nil || *cur.CronExpr != expr {
				cadenceChanged = true
			}
			cur.CronExpr = &expr
		}

		if patch.IntervalSeconds != nil {
			sec := *patch.IntervalSeconds
			if cur.IntervalSeconds == nil || *cur.IntervalSeconds != sec {
				cadenceChanged = true
			}
			cur.IntervalSeconds = &sec
		}

		now := r.now().UTC()
		switch cur.ScheduleKind {
		case ScheduleKindCron:
			if cur.CronExpr == nil || cur.IntervalSeconds != nil {
				return Schedule{}, fmt.Errorf("%w: cron schedule requires cron_expr and forbids interval_seconds", domain.ErrValidation)
			}
			if err := ValidateCronExpr(*cur.CronExpr); err != nil {
				return Schedule{}, err
			}
			if patch.NextRunAt != nil {
				cur.NextRunAt = patch.NextRunAt.UTC()
			} else if cadenceChanged {
				nextRun, err := NextCronTime(*cur.CronExpr, cur.Timezone, now)
				if err != nil {
					return Schedule{}, err
				}
				cur.NextRunAt = nextRun.UTC()
			}
		case ScheduleKindInterval:
			if cur.IntervalSeconds == nil || cur.CronExpr != nil {
				return Schedule{}, fmt.Errorf("%w: interval schedule requires interval_seconds and forbids cron_expr", domain.ErrValidation)
			}
			if *cur.IntervalSeconds < minIntervalSeconds {
				return Schedule{}, fmt.Errorf("%w: interval_seconds must be >= %d", domain.ErrValidation, minIntervalSeconds)
			}
			if patch.NextRunAt != nil {
				cur.NextRunAt = patch.NextRunAt.UTC()
			} else if cadenceChanged {
				cur.NextRunAt = now.Add(time.Duration(*cur.IntervalSeconds) * time.Second)
			}
		default:
			return Schedule{}, fmt.Errorf("%w: invalid schedule_kind %q", domain.ErrValidation, cur.ScheduleKind)
		}

		cur.UpdatedAt = now
		return cur, nil
	})
}

// DeleteSchedule deletes a project-owned schedule. System schedules (project_id IS NULL)
// are protected and rejected with domain.ErrConflict.
func (r *Repository) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	return r.store.DeleteSchedule(ctx, id)
}
