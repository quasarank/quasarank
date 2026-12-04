package rank

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
)

// Schedule sync (Spec 3.1.4, D8, D23).

// maxScheduleNameRunes mirrors the schedules.name length rule of jobs.Repository.
const maxScheduleNameRunes = 120

// scheduleTimezone is the timezone persisted for a schedule time; empty means UTC.
func scheduleTimezone(st *ScheduleTime) string {
	if st == nil || st.Timezone == "" {
		return "UTC"
	}
	return st.Timezone
}

// syncSchedule reconciles the schedules row owned by the stored config cfg:
//   - manual: delete the row and clear schedule_id and next_check_at;
//   - no row (new, or nulled by an external delete): create one;
//   - existing row: update it only when the cron, timezone or name changes, or when
//     the config is active and its row is disabled (reactivation, or healing a row
//     left disabled by an earlier failed sync).
//
// Every created, re-timed or re-enabled row gets NextRunAt from the service clock,
// copied to next_check_at. A created row whose link fails is deleted again.
func (s *service) syncSchedule(ctx context.Context, cfg Config, st *ScheduleTime) (Config, error) {
	if cfg.ScheduleInterval == IntervalManual {
		if cfg.ScheduleID == nil && cfg.NextCheckAt == nil {
			return cfg, nil
		}
		if cfg.ScheduleID != nil {
			if err := s.schedules.DeleteSchedule(ctx, *cfg.ScheduleID); err != nil && !errors.Is(err, domain.ErrNotFound) {
				return Config{}, err
			}
		}
		if err := s.repo.SetScheduleLink(ctx, cfg.ID, nil, nil); err != nil {
			return Config{}, err
		}
		return s.repo.GetConfig(ctx, cfg.ProjectID, cfg.ID)
	}

	var current *jobs.Schedule
	if cfg.ScheduleID != nil {
		sched, err := s.schedules.GetSchedule(ctx, *cfg.ScheduleID)
		switch {
		case err == nil:
			current = &sched
		case !errors.Is(err, domain.ErrNotFound):
			return Config{}, err
		}
	}

	cron, tz, err := s.cronFor(cfg, current, st)
	if err != nil {
		return Config{}, err
	}
	now := s.now()
	if tz != cfg.ScheduleTimezone {
		cfg.ScheduleTimezone = tz
		cfg.UpdatedAt = now
		if cfg, err = s.repo.UpdateConfig(ctx, cfg); err != nil {
			return Config{}, err
		}
	}
	name := scheduleName(cfg.Domain)

	if current == nil {
		next, err := jobs.NextCronTime(cron, tz, now)
		if err != nil {
			return Config{}, err
		}
		payload, err := json.Marshal(RankCheckPayload{ConfigID: cfg.ID, ProjectID: cfg.ProjectID, Trigger: TriggerScheduled})
		if err != nil {
			return Config{}, err
		}
		sched, err := s.schedules.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:     &cfg.ProjectID,
			Name:          name,
			JobType:       JobTypeRankCheck,
			PayloadJSON:   payload,
			ScheduleKind:  jobs.ScheduleKindCron,
			CronExpr:      &cron,
			Timezone:      tz,
			Enabled:       ptr(cfg.IsActive),
			MisfirePolicy: jobs.MisfirePolicyCoalesceOne,
			NextRunAt:     &next,
		})
		if err != nil {
			return Config{}, err
		}
		linked, err := s.linkSchedule(ctx, cfg, sched)
		if err != nil {
			if delErr := s.schedules.DeleteSchedule(ctx, sched.ID); delErr != nil && !errors.Is(delErr, domain.ErrNotFound) {
				s.logger.Warn("rank: rollback of unlinked schedule failed", "config_id", cfg.ID, "schedule_id", sched.ID, "error", delErr)
			}
			return Config{}, err
		}
		return linked, nil
	}

	retime := current.CronExpr == nil || *current.CronExpr != cron || current.Timezone != tz
	reenable := cfg.IsActive && !current.Enabled
	rename := current.Name != name
	if !retime && !reenable && !rename {
		return cfg, nil
	}
	var patch jobs.UpdateScheduleInput
	if rename {
		patch.Name = &name
	}
	if reenable {
		patch.Enabled = ptr(true)
	}
	if retime || reenable {
		next, err := jobs.NextCronTime(cron, tz, now)
		if err != nil {
			return Config{}, err
		}
		patch.CronExpr, patch.Timezone, patch.NextRunAt = &cron, &tz, &next
	}
	sched, err := s.schedules.UpdateSchedule(ctx, current.ID, patch)
	if err != nil {
		return Config{}, err
	}
	if !retime && !reenable {
		return cfg, nil
	}
	return s.linkSchedule(ctx, cfg, sched)
}

func (s *service) linkSchedule(ctx context.Context, cfg Config, sched jobs.Schedule) (Config, error) {
	next := sched.NextRunAt.UTC()
	if err := s.repo.SetScheduleLink(ctx, cfg.ID, &sched.ID, &next); err != nil {
		return Config{}, err
	}
	return s.repo.GetConfig(ctx, cfg.ProjectID, cfg.ID)
}

// cronFor returns the cron expression and timezone of a scheduled config. The time of
// day comes from, in order: the caller's schedule_time; the existing row's cron; the
// wall time of the stored next_check_at (a row deleted outside the service, D8); a
// random UTC time (D23). A weekly schedule without a known weekday draws one.
func (s *service) cronFor(cfg Config, current *jobs.Schedule, st *ScheduleTime) (string, string, error) {
	var (
		base  ScheduleTime
		found bool
	)
	switch {
	case st != nil:
		base, found = *st, true
	case current != nil && current.CronExpr != nil:
		base, found = scheduleTimeFromCron(*current.CronExpr, current.Timezone)
	case cfg.NextCheckAt != nil:
		base, found = scheduleTimeAt(*cfg.NextCheckAt, cfg.ScheduleTimezone)
	}
	if !found {
		base = RandomScheduleTime(s.randIntn)
	} else if cfg.ScheduleInterval == IntervalWeekly && base.Weekday == nil {
		base.Weekday = ptr(s.randIntn(7))
	}
	if base.Timezone == "" {
		base.Timezone = "UTC"
	}
	cron, err := BuildCronExpr(cfg.ScheduleInterval, base)
	if err != nil {
		return "", "", err
	}
	return cron, base.Timezone, nil
}

// scheduleTimeFromCron reads minute, hour and (when numeric) weekday back from a
// 5-field cron expression built by BuildCronExpr.
func scheduleTimeFromCron(expr, tz string) (ScheduleTime, bool) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return ScheduleTime{}, false
	}
	minute, mErr := strconv.Atoi(fields[0])
	hour, hErr := strconv.Atoi(fields[1])
	if mErr != nil || hErr != nil {
		return ScheduleTime{}, false
	}
	st := ScheduleTime{Hour: hour, Minute: minute, Timezone: tz}
	if wd, err := strconv.Atoi(fields[4]); err == nil && wd >= 0 && wd <= 6 {
		st.Weekday = &wd
	}
	return st, true
}

// scheduleTimeAt returns the wall time of a fire instant in tz.
func scheduleTimeAt(at time.Time, tz string) (ScheduleTime, bool) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return ScheduleTime{}, false
	}
	local := at.In(loc)
	wd := int(local.Weekday())
	return ScheduleTime{Weekday: &wd, Hour: local.Hour(), Minute: local.Minute(), Timezone: tz}, true
}

// scheduleName is "Rank check <domain>", capped at the schedules name limit.
func scheduleName(dom string) string {
	name := "Rank check " + dom
	if utf8.RuneCountInString(name) <= maxScheduleNameRunes {
		return name
	}
	return string([]rune(name)[:maxScheduleNameRunes])
}
