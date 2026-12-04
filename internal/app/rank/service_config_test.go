package rank_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
)

const austin = "Austin,Texas,United States"

func mustCreateConfig(t *testing.T, f *rankFixture, svc *rank.ServiceImpl, projectID uuid.UUID, req rank.CreateConfigRequest) rank.Config {
	t.Helper()
	cfg, err := svc.CreateConfig(f.ctx, projectID, req)
	if err != nil {
		t.Fatalf("CreateConfig(%+v): %v", req, err)
	}
	return cfg
}

func mustNextCron(t *testing.T, expr, tz string, after time.Time) time.Time {
	t.Helper()
	next, err := jobs.NextCronTime(expr, tz, after)
	if err != nil {
		t.Fatalf("NextCronTime(%q, %q): %v", expr, tz, err)
	}
	return next.UTC()
}

func assertTimeEq(t *testing.T, label string, got *time.Time, want time.Time) {
	t.Helper()
	if got == nil || !got.Equal(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

// awayFromWallClock moves the fake clock weeks past the fixture start, which shares
// its week with the real clock, so a next_check_at computed from wall time would differ.
func awayFromWallClock(f *rankFixture) {
	f.clk.Advance(5 * 7 * 24 * time.Hour)
}

func TestService_CreateConfig_DefaultsMarketsAndProbe(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		awayFromWallClock(f)

		// SurfaceUI: both / 20 / weekly with a synchronized cron schedule.
		ui := mustCreateConfig(t, f, svc, f.project.ID, rank.CreateConfigRequest{Domain: "Example.com", Surface: rank.SurfaceUI})
		if ui.Domain != "example.com" || ui.Devices != rank.DevicesBoth || ui.SERPDepth != 20 || ui.ScheduleInterval != rank.IntervalWeekly {
			t.Fatalf("UI defaults = %s/%s/%d/%s, want example.com/both/20/weekly", ui.Domain, ui.Devices, ui.SERPDepth, ui.ScheduleInterval)
		}
		if ui.CountryCode != "US" || ui.LocationCode != 2840 || ui.LanguageCode != "en" || ui.ScheduleTimezone != "UTC" || !ui.IsActive {
			t.Fatalf("UI market = %s/%d/%s tz %s active %v, want US/2840/en UTC true", ui.CountryCode, ui.LocationCode, ui.LanguageCode, ui.ScheduleTimezone, ui.IsActive)
		}
		sched := f.schedule(t, ui)
		const wantCron = "0 4 * * 0" // RandIntn stub returns 0: 04:00 UTC on Sunday
		if sched.JobType != rank.JobTypeRankCheck || sched.ScheduleKind != jobs.ScheduleKindCron ||
			sched.MisfirePolicy != jobs.MisfirePolicyCoalesceOne || !sched.Enabled || sched.Timezone != "UTC" {
			t.Fatalf("schedule = %+v, want rank_check/cron/coalesce_one enabled UTC", sched)
		}
		if sched.CronExpr == nil || *sched.CronExpr != wantCron || ui.CronExpr == nil || *ui.CronExpr != wantCron {
			t.Fatalf("cron = %v (config %v), want %q", sched.CronExpr, ui.CronExpr, wantCron)
		}
		if sched.Name != "Rank check example.com" {
			t.Fatalf("schedule name = %q", sched.Name)
		}
		var payload map[string]any
		if err := json.Unmarshal(sched.PayloadJSON, &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		wantPayload := map[string]any{"config_id": ui.ID.String(), "project_id": f.project.ID.String(), "trigger": "scheduled"}
		if !reflect.DeepEqual(payload, wantPayload) {
			t.Fatalf("payload = %v, want %v", payload, wantPayload)
		}
		wantNext := mustNextCron(t, wantCron, "UTC", f.clk.Now())
		assertTimeEq(t, "next_check_at", ui.NextCheckAt, wantNext)
		if !sched.NextRunAt.Equal(wantNext) {
			t.Fatalf("schedule next_run_at = %v, want %v", sched.NextRunAt, wantNext)
		}

		// SurfaceMCP with an empty domain: mobile / 40 / manual on the project domain, no
		// schedule; en in DE (2276) is a valid multi-language market.
		mcp := mustCreateConfig(t, f, svc, f.project.ID, rank.CreateConfigRequest{
			Surface: rank.SurfaceMCP, CountryCode: rankStrPtr("DE"), LanguageCode: rankStrPtr("en"),
		})
		if mcp.Domain != "example.com" || mcp.Devices != rank.DeviceMobile || mcp.SERPDepth != 40 || mcp.ScheduleInterval != rank.IntervalManual {
			t.Fatalf("MCP defaults = %s/%s/%d/%s, want example.com/mobile/40/manual", mcp.Domain, mcp.Devices, mcp.SERPDepth, mcp.ScheduleInterval)
		}
		if mcp.CountryCode != "DE" || mcp.LocationCode != 2276 || mcp.LanguageCode != "en" {
			t.Fatalf("MCP market = %s/%d/%s, want DE/2276/en", mcp.CountryCode, mcp.LocationCode, mcp.LanguageCode)
		}
		if mcp.ScheduleID != nil || mcp.NextCheckAt != nil || mcp.CronExpr != nil {
			t.Fatalf("manual MCP config has a schedule: %+v", mcp)
		}

		domainless := f.newProject(t, nil)
		if _, err := svc.CreateConfig(f.ctx, domainless.ID, rank.CreateConfigRequest{Surface: rank.SurfaceMCP}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("domainless MCP create err = %v, want ErrValidation", err)
		}
		if _, err := svc.CreateConfig(f.ctx, f.project.ID, rank.CreateConfigRequest{Domain: "192.168.1.10", Surface: rank.SurfaceUI}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("IP domain err = %v, want ErrValidation", err)
		}
		if got := f.fake.TotalCalls(); got != 0 {
			t.Fatalf("fake calls before any location_name = %d, want 0", got)
		}

		// A location_name probes once; 40501 Invalid Field is a validation error pointing at
		// search_serp_locations, and nothing is stored.
		f.fake.SetProbe(40501)
		_, err := svc.CreateConfig(f.ctx, f.project.ID, rank.CreateConfigRequest{
			Domain: "example.com", LocationName: rankStrPtr("Nowhere"), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		if !errors.Is(err, domain.ErrValidation) || !strings.Contains(err.Error(), "search_serp_locations") {
			t.Fatalf("invalid location err = %v, want ErrValidation naming search_serp_locations", err)
		}
		if got := f.fake.ProbeCalls(); got != 1 {
			t.Fatalf("probe calls = %d, want 1", got)
		}

		// HTTP 500 from the sandbox fails open.
		f.fake.SetProbe(500)
		city := mustCreateConfig(t, f, svc, f.project.ID, rank.CreateConfigRequest{
			Domain: "example.com", LocationName: rankStrPtr("  " + austin + " "), ScheduleInterval: rankStrPtr(rank.IntervalManual),
		})
		if city.LocationName == nil || *city.LocationName != austin {
			t.Fatalf("city location_name = %v, want %q", city.LocationName, austin)
		}
		if got := f.fake.ProbeCalls(); got != 2 {
			t.Fatalf("probe calls = %d, want 2", got)
		}

		list, err := svc.ListConfigs(f.ctx, f.project.ID)
		if err != nil || len(list) != 3 {
			t.Fatalf("ListConfigs = %d configs, %v; want 3", len(list), err)
		}
		if n := f.jobCount(t, f.project.ID); n != 0 {
			t.Fatalf("jobs rows = %d, want 0", n)
		}
	})
}

func TestService_ConfigArchiveReactivateAndConflict(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID

		first := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "first.example.org", ScheduleInterval: rankStrPtr(rank.IntervalManual)})
		f.clk.Advance(time.Minute)
		own := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com"})
		ownSched := f.schedule(t, own)

		// Archive deactivates the config and disables its schedule.
		if err := svc.ArchiveConfig(f.ctx, pid, own.ID); err != nil {
			t.Fatalf("ArchiveConfig: %v", err)
		}
		archived, err := svc.GetConfig(f.ctx, pid, own.ID)
		if err != nil || archived.IsActive {
			t.Fatalf("archived config active = %v, err %v", archived.IsActive, err)
		}
		if f.schedule(t, archived).Enabled {
			t.Fatal("archived config schedule still enabled")
		}
		if err := f.repo.SetSkipReason(f.ctx, own.ID, rankStrPtr(rank.SkipNoKeywords)); err != nil {
			t.Fatalf("SetSkipReason: %v", err)
		}

		// Creating the same tuple reactivates the same row, clears the skip reason and
		// re-enables the kept schedule with a fresh next run from the clock.
		f.clk.Advance(9 * 24 * time.Hour)
		react := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com"})
		if react.ID != own.ID || !react.IsActive || react.LastSkipReason != nil {
			t.Fatalf("reactivated = id %s active %v skip %v, want id %s active true skip nil", react.ID, react.IsActive, react.LastSkipReason, own.ID)
		}
		reSched := f.schedule(t, react)
		if reSched.ID != ownSched.ID || !reSched.Enabled || *reSched.CronExpr != *ownSched.CronExpr {
			t.Fatalf("reactivated schedule = %+v, want the same enabled row with cron %q", reSched, *ownSched.CronExpr)
		}
		wantNext := mustNextCron(t, *ownSched.CronExpr, "UTC", f.clk.Now())
		assertTimeEq(t, "reactivated next_check_at", react.NextCheckAt, wantNext)
		if !reSched.NextRunAt.Equal(wantNext) {
			t.Fatalf("reactivated next_run_at = %v, want %v", reSched.NextRunAt, wantNext)
		}

		// A reactivated tracker whose schedule row was deleted gets it recreated.
		if err := svc.ArchiveConfig(f.ctx, pid, own.ID); err != nil {
			t.Fatalf("ArchiveConfig again: %v", err)
		}
		if err := f.jobsRepo.DeleteSchedule(f.ctx, ownSched.ID); err != nil {
			t.Fatalf("DeleteSchedule: %v", err)
		}
		f.clk.Advance(time.Hour)
		recreated := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com"})
		newSched := f.schedule(t, recreated)
		if newSched.ID == ownSched.ID || !newSched.Enabled || *newSched.CronExpr != *ownSched.CronExpr {
			t.Fatalf("recreated schedule = %+v, want a new enabled row with cron %q", newSched, *ownSched.CronExpr)
		}
		assertTimeEq(t, "recreated next_check_at", recreated.NextCheckAt, mustNextCron(t, *ownSched.CronExpr, "UTC", f.clk.Now()))

		// An active tuple conflicts, on create and on an update collision.
		if _, err := svc.CreateConfig(f.ctx, pid, rank.CreateConfigRequest{Domain: "example.com"}); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("duplicate create err = %v, want ErrConflict", err)
		}
		if _, err := svc.UpdateConfig(f.ctx, pid, first.ID, rank.UpdateConfigRequest{Domain: rankStrPtr("example.com")}); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("update collision err = %v, want ErrConflict", err)
		}

		// Delete removes only that config and its schedule.
		f.clk.Advance(time.Minute)
		doomed := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "doomed.example.net"})
		doomedSched := f.schedule(t, doomed)
		if err := svc.DeleteConfig(f.ctx, pid, doomed.ID); err != nil {
			t.Fatalf("DeleteConfig: %v", err)
		}
		if _, err := svc.GetConfig(f.ctx, pid, doomed.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("deleted config err = %v, want ErrNotFound", err)
		}
		if _, err := f.jobsRepo.GetSchedule(f.ctx, doomedSched.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("deleted schedule err = %v, want ErrNotFound", err)
		}
		if f.schedule(t, recreated).ID != newSched.ID {
			t.Fatal("deleting another config touched this schedule")
		}

		// ListConfigs: the project's own domain first, then created_at ascending.
		f.clk.Advance(time.Minute)
		last := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "last.example.org", ScheduleInterval: rankStrPtr(rank.IntervalManual)})
		list, err := svc.ListConfigs(f.ctx, pid)
		if err != nil {
			t.Fatalf("ListConfigs: %v", err)
		}
		var gotOrder []uuid.UUID
		for _, c := range list {
			gotOrder = append(gotOrder, c.ID)
		}
		if want := []uuid.UUID{own.ID, first.ID, last.ID}; !reflect.DeepEqual(gotOrder, want) {
			t.Fatalf("ListConfigs order = %v, want %v", gotOrder, want)
		}

		// UpdateConfig's is_active maps onto archive and reactivation.
		paused, err := svc.UpdateConfig(f.ctx, pid, own.ID, rank.UpdateConfigRequest{IsActive: rankPtr(false)})
		if err != nil || paused.IsActive || f.schedule(t, paused).Enabled {
			t.Fatalf("UpdateConfig(is_active=false) = active %v, %v; want archived with a disabled schedule", paused.IsActive, err)
		}
		f.clk.Advance(time.Hour)
		resumed, err := svc.UpdateConfig(f.ctx, pid, own.ID, rank.UpdateConfigRequest{IsActive: rankPtr(true)})
		if err != nil || !resumed.IsActive || !f.schedule(t, resumed).Enabled {
			t.Fatalf("UpdateConfig(is_active=true) = active %v, %v; want active with an enabled schedule", resumed.IsActive, err)
		}
		assertTimeEq(t, "resumed next_check_at", resumed.NextCheckAt, mustNextCron(t, *resumed.CronExpr, "UTC", f.clk.Now()))

		// The 501st active config is refused, by insert and by reactivation.
		seeded := make([]rank.Config, 0, rank.MaxConfigsPerProject)
		for i := len(list); i < rank.MaxConfigsPerProject; i++ {
			c, _, err := f.repo.InsertOrReactivateConfig(f.ctx, rank.Config{
				ProjectID: pid, Domain: fmt.Sprintf("cap-%03d.example.com", i), CountryCode: "US", LocationCode: 2840,
				LanguageCode: "en", Devices: rank.DevicesBoth, SERPDepth: 20, ScheduleInterval: rank.IntervalManual,
				ScheduleTimezone: "UTC", IsActive: true,
			}, rank.MaxConfigsPerProject)
			if err != nil {
				t.Fatalf("seed config %d: %v", i, err)
			}
			seeded = append(seeded, c)
		}
		if _, err := svc.CreateConfig(f.ctx, pid, rank.CreateConfigRequest{Domain: "overflow.example.com"}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("501st insert err = %v, want ErrValidation", err)
		}
		victim := seeded[0]
		if err := svc.ArchiveConfig(f.ctx, pid, victim.ID); err != nil {
			t.Fatalf("ArchiveConfig(victim): %v", err)
		}
		mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "filler.example.com", ScheduleInterval: rankStrPtr(rank.IntervalManual)})
		if _, err := svc.CreateConfig(f.ctx, pid, rank.CreateConfigRequest{Domain: victim.Domain}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("501st reactivation err = %v, want ErrValidation", err)
		}
		if _, err := svc.UpdateConfig(f.ctx, pid, victim.ID, rank.UpdateConfigRequest{IsActive: rankPtr(true)}); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("501st reactivation by update err = %v, want ErrValidation", err)
		}
		if got, err := svc.GetConfig(f.ctx, pid, victim.ID); err != nil || got.IsActive {
			t.Fatalf("victim active = %v, err %v; want still archived", got.IsActive, err)
		}
	})
}

func TestService_UpdateConfig_ProbeRerunRule(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		manual := rankStrPtr(rank.IntervalManual)

		sub := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com", LocationName: rankStrPtr(austin), ScheduleInterval: manual})
		if got := f.fake.ProbeCalls(); got != 1 {
			t.Fatalf("probe calls after create = %d, want 1", got)
		}

		// A language change on a sub-national config probes once.
		updated, err := svc.UpdateConfig(f.ctx, pid, sub.ID, rank.UpdateConfigRequest{LanguageCode: rankStrPtr("es")})
		if err != nil || updated.LanguageCode != "es" {
			t.Fatalf("language update = %q, %v", updated.LanguageCode, err)
		}
		if got := f.fake.ProbeCalls(); got != 2 {
			t.Fatalf("probe calls after language change = %d, want 2", got)
		}

		// A devices change probes zero times.
		if _, err := svc.UpdateConfig(f.ctx, pid, sub.ID, rank.UpdateConfigRequest{Devices: rankStrPtr(rank.DeviceDesktop)}); err != nil {
			t.Fatalf("devices update: %v", err)
		}
		if got := f.fake.ProbeCalls(); got != 2 {
			t.Fatalf("probe calls after devices change = %d, want 2", got)
		}

		// A location_code change on a national config probes zero times.
		nat := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com", ScheduleInterval: manual})
		moved, err := svc.UpdateConfig(f.ctx, pid, nat.ID, rank.UpdateConfigRequest{LocationCode: rankPtr(2276)})
		if err != nil || moved.LocationCode != 2276 || moved.CountryCode != "DE" {
			t.Fatalf("location update = %d/%s, %v; want 2276/DE", moved.LocationCode, moved.CountryCode, err)
		}
		if got := f.fake.ProbeCalls(); got != 2 {
			t.Fatalf("probe calls after national location change = %d, want 2", got)
		}

		// An empty location_name clears the sub-national target without probing (D24).
		cleared, err := svc.UpdateConfig(f.ctx, pid, sub.ID, rank.UpdateConfigRequest{LocationName: rankStrPtr("")})
		if err != nil || cleared.LocationName != nil {
			t.Fatalf("clear location_name = %v, %v", cleared.LocationName, err)
		}
		if got := f.fake.ProbeCalls(); got != 2 {
			t.Fatalf("probe calls after clearing = %d, want 2", got)
		}
	})
}

func TestService_ScheduleSync_CronRulesAndNoRerandomize(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		var draws []int
		counting := &countingSchedules{ScheduleStore: f.jobsRepo}
		svc := f.service(func(o *rank.ServiceOptions) {
			o.Schedules = counting
			o.RandIntn = func(n int) int {
				draws = append(draws, n)
				return map[int]int{6: 3, 60: 17, 7: 2}[n]
			}
		})
		pid := f.project.ID
		awayFromWallClock(f)

		// Weekly without a time: "<m> <h> * * <wd>" with h in 4..9 UTC.
		weekly := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com"})
		if weekly.CronExpr == nil || *weekly.CronExpr != "17 7 * * 2" {
			t.Fatalf("weekly cron = %v, want \"17 7 * * 2\"", weekly.CronExpr)
		}
		if h, _ := strconv.Atoi(strings.Fields(*weekly.CronExpr)[1]); h < 4 || h > 9 {
			t.Fatalf("weekly hour = %d, want 4..9", h)
		}
		assertTimeEq(t, "weekly next_check_at", weekly.NextCheckAt, mustNextCron(t, "17 7 * * 2", "UTC", f.clk.Now()))
		if !reflect.DeepEqual(draws, []int{6, 60, 7}) {
			t.Fatalf("RandIntn draws = %v, want [6 60 7]", draws)
		}

		// Monthly pins day 28.
		monthly := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "monthly.example.com", ScheduleInterval: rankStrPtr(rank.IntervalMonthly)})
		if monthly.CronExpr == nil || *monthly.CronExpr != "17 7 28 * *" {
			t.Fatalf("monthly cron = %v, want \"17 7 28 * *\"", monthly.CronExpr)
		}

		// An unrelated edit never re-randomizes or touches the schedule.
		f.clk.Advance(3 * time.Hour)
		drawsBefore := len(draws)
		edited, err := svc.UpdateConfig(f.ctx, pid, weekly.ID, rank.UpdateConfigRequest{SERPDepth: rankPtr(30)})
		if err != nil || edited.SERPDepth != 30 {
			t.Fatalf("depth update = %d, %v", edited.SERPDepth, err)
		}
		if *edited.CronExpr != *weekly.CronExpr || !edited.NextCheckAt.Equal(*weekly.NextCheckAt) {
			t.Fatalf("depth edit changed schedule: cron %q next %v, want %q %v", *edited.CronExpr, edited.NextCheckAt, *weekly.CronExpr, weekly.NextCheckAt)
		}
		if n := counting.updates.Load(); n != 0 || len(draws) != drawsBefore {
			t.Fatalf("depth edit: UpdateSchedule calls %d, new draws %d; want 0, 0", n, len(draws)-drawsBefore)
		}

		// A new schedule_time re-times the row with NextRunAt from the clock.
		retimed, err := svc.UpdateConfig(f.ctx, pid, monthly.ID, rank.UpdateConfigRequest{ScheduleTime: &rank.ScheduleTime{Hour: 5, Minute: 45}})
		if err != nil || *retimed.CronExpr != "45 5 28 * *" {
			t.Fatalf("retime = %v, %v; want \"45 5 28 * *\"", retimed.CronExpr, err)
		}
		assertTimeEq(t, "retimed next_check_at", retimed.NextCheckAt, mustNextCron(t, "45 5 28 * *", "UTC", f.clk.Now()))
		if n := counting.updates.Load(); n != 1 {
			t.Fatalf("UpdateSchedule calls after retime = %d, want 1", n)
		}

		// Switching to manual deletes the row and nulls the link.
		schedID := *weekly.ScheduleID
		manual, err := svc.UpdateConfig(f.ctx, pid, weekly.ID, rank.UpdateConfigRequest{ScheduleInterval: rankStrPtr(rank.IntervalManual)})
		if err != nil || manual.ScheduleID != nil || manual.NextCheckAt != nil || manual.CronExpr != nil {
			t.Fatalf("manual switch = %+v, %v; want no schedule link", manual, err)
		}
		if _, err := f.jobsRepo.GetSchedule(f.ctx, schedID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("schedule after manual switch err = %v, want ErrNotFound", err)
		}
	})
}

func TestService_ScheduleSync_TimezoneDSTAndRecreate(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		const ny = "America/New_York"
		awayFromWallClock(f)

		cfg := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{
			Domain:       "example.com",
			ScheduleTime: &rank.ScheduleTime{Weekday: rankPtr(1), Hour: 6, Minute: 30, Timezone: ny},
		})
		if cfg.CronExpr == nil || *cfg.CronExpr != "30 6 * * 1" || cfg.ScheduleTimezone != ny {
			t.Fatalf("cron = %v tz %q, want \"30 6 * * 1\" %s", cfg.CronExpr, cfg.ScheduleTimezone, ny)
		}
		if tz := f.schedule(t, cfg).Timezone; tz != ny {
			t.Fatalf("schedule timezone = %q, want %s", tz, ny)
		}
		assertTimeEq(t, "next_check_at", cfg.NextCheckAt, mustNextCron(t, "30 6 * * 1", ny, f.clk.Now()))

		// Across the March 2027 DST change the schedule still fires at 06:30 local.
		loc, err := time.LoadLocation(ny)
		if err != nil {
			t.Fatalf("LoadLocation: %v", err)
		}
		after := time.Date(2027, 3, 8, 12, 0, 0, 0, loc)
		next := mustNextCron(t, *cfg.CronExpr, ny, after)
		if want := time.Date(2027, 3, 15, 10, 30, 0, 0, time.UTC); !next.Equal(want) {
			t.Fatalf("next fire after %v = %v, want %v (06:30 EDT)", after, next, want)
		}

		// A schedule deleted outside the service is recreated with the same cron on the
		// next unrelated edit.
		if err := f.jobsRepo.DeleteSchedule(f.ctx, *cfg.ScheduleID); err != nil {
			t.Fatalf("DeleteSchedule: %v", err)
		}
		unlinked, err := svc.GetConfig(f.ctx, pid, cfg.ID)
		if err != nil || unlinked.ScheduleID != nil {
			t.Fatalf("config after external delete: schedule_id %v, %v", unlinked.ScheduleID, err)
		}
		f.clk.Advance(time.Hour)
		recreated, err := svc.UpdateConfig(f.ctx, pid, cfg.ID, rank.UpdateConfigRequest{Devices: rankStrPtr(rank.DeviceDesktop)})
		if err != nil {
			t.Fatalf("UpdateConfig(devices): %v", err)
		}
		if recreated.ScheduleID == nil || recreated.CronExpr == nil || *recreated.CronExpr != "30 6 * * 1" {
			t.Fatalf("recreated schedule = %v cron %v, want \"30 6 * * 1\"", recreated.ScheduleID, recreated.CronExpr)
		}
		if tz := f.schedule(t, recreated).Timezone; tz != ny {
			t.Fatalf("recreated schedule timezone = %q, want %s", tz, ny)
		}
		assertTimeEq(t, "recreated next_check_at", recreated.NextCheckAt, mustNextCron(t, "30 6 * * 1", ny, f.clk.Now()))
	})
}

func TestService_ScheduleSync_HealsDisabledScheduleOfActiveConfig(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service()
		pid := f.project.ID
		cfg := mustCreateConfig(t, f, svc, pid, rank.CreateConfigRequest{Domain: "example.com"})

		// An active config whose schedule row was left disabled (for example by a
		// reactivation whose schedule sync failed) heals on the next unrelated edit.
		if _, err := f.jobsRepo.UpdateSchedule(f.ctx, *cfg.ScheduleID, jobs.UpdateScheduleInput{Enabled: rankPtr(false)}); err != nil {
			t.Fatalf("disable schedule: %v", err)
		}
		awayFromWallClock(f)
		healed, err := svc.UpdateConfig(f.ctx, pid, cfg.ID, rank.UpdateConfigRequest{SERPDepth: rankPtr(30)})
		if err != nil {
			t.Fatalf("UpdateConfig(depth): %v", err)
		}
		sched := f.schedule(t, healed)
		if !sched.Enabled || sched.ID != *cfg.ScheduleID || *sched.CronExpr != *cfg.CronExpr {
			t.Fatalf("healed schedule = enabled %v id %s cron %q, want the same row enabled with cron %q", sched.Enabled, sched.ID, *sched.CronExpr, *cfg.CronExpr)
		}
		wantNext := mustNextCron(t, *cfg.CronExpr, "UTC", f.clk.Now())
		assertTimeEq(t, "healed next_check_at", healed.NextCheckAt, wantNext)
		if !sched.NextRunAt.Equal(wantNext) {
			t.Fatalf("healed next_run_at = %v, want %v", sched.NextRunAt, wantNext)
		}
	})
}

// failingLinkRepo fails every SetScheduleLink.
type failingLinkRepo struct {
	rank.Repository
}

func (failingLinkRepo) SetScheduleLink(context.Context, uuid.UUID, *uuid.UUID, *time.Time) error {
	return errors.New("injected schedule link failure")
}

func TestService_CreateConfig_LinkFailureLeavesNoOrphanSchedule(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		svc := f.service(func(o *rank.ServiceOptions) { o.Repo = failingLinkRepo{Repository: o.Repo} })
		pid := f.project.ID

		if _, err := svc.CreateConfig(f.ctx, pid, rank.CreateConfigRequest{Domain: "example.com"}); err == nil {
			t.Fatal("CreateConfig succeeded despite the link failure")
		}
		scheds, err := f.jobsRepo.ListSchedules(f.ctx, jobs.ListSchedulesFilter{ProjectID: &pid})
		if err != nil {
			t.Fatalf("ListSchedules: %v", err)
		}
		if len(scheds) != 0 {
			t.Fatalf("schedules after a failed create = %d, want 0 (no orphan)", len(scheds))
		}
		if configs, err := f.repo.ListActiveConfigs(f.ctx, pid); err != nil || len(configs) != 0 {
			t.Fatalf("configs after a failed create = %d, %v; want 0", len(configs), err)
		}
	})
}
