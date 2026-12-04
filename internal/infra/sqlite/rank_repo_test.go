package sqlite_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
)

var rankTablesSQ = []string{"rank_tracking_configs", "rank_tracking_keywords", "rank_check_runs", "rank_snapshots"}

var rankT0 = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

func rankPtr[T any](v T) *T { return &v }

func openRankTestSQLite(t *testing.T) (context.Context, *sqlite.DB, rank.Repository, uuid.UUID) {
	t.Helper()
	ctx, sdb, _ := openGoogleTestSQLite(t)
	proj := insertGoogleTestProjectSQ(t, ctx, sdb, "example.com", false)
	return ctx, sdb, sqlite.NewRankRepository(sdb), proj
}

func newRankConfigSQ(projectID uuid.UUID, dom string, locationName *string) rank.Config {
	return rank.Config{
		ProjectID:        projectID,
		Domain:           dom,
		CountryCode:      "US",
		LocationCode:     2840,
		LanguageCode:     "en",
		LocationName:     locationName,
		Devices:          rank.DevicesBoth,
		SERPDepth:        20,
		ScheduleInterval: rank.IntervalManual,
		ScheduleTimezone: "UTC",
		IsActive:         true,
		CreatedAt:        rankT0,
		UpdatedAt:        rankT0,
	}
}

func mustInsertRankConfigSQ(t *testing.T, ctx context.Context, repo rank.Repository, cfg rank.Config) rank.Config {
	t.Helper()
	out, reactivated, err := repo.InsertOrReactivateConfig(ctx, cfg, rank.MaxConfigsPerProject)
	if err != nil {
		t.Fatalf("InsertOrReactivateConfig(%s): %v", cfg.Domain, err)
	}
	if reactivated {
		t.Fatalf("InsertOrReactivateConfig(%s) reactivated = true, want fresh insert", cfg.Domain)
	}
	return out
}

func mustCreateRankRunSQ(t *testing.T, ctx context.Context, repo rank.Repository, cfg rank.Config, startedAt time.Time, subset bool) rank.Run {
	t.Helper()
	run, err := repo.TryCreateRun(ctx, rank.Run{
		ConfigID:    cfg.ID,
		ProjectID:   cfg.ProjectID,
		Trigger:     rank.TriggerManual,
		Status:      rank.RunPending,
		IsSubsetRun: subset,
		StartedAt:   startedAt,
	})
	if err != nil {
		t.Fatalf("TryCreateRun: %v", err)
	}
	return run
}

func mustFinishRankRunSQ(t *testing.T, ctx context.Context, repo rank.Repository, run rank.Run, status string, keywordsTotal int) {
	t.Helper()
	ok, err := repo.TransitionRun(ctx, run.ID, rank.RunUpdate{
		Status:        status,
		KeywordsTotal: rankPtr(keywordsTotal),
		CompletedAt:   rankPtr(run.StartedAt.Add(30 * time.Minute)),
	})
	if err != nil || !ok {
		t.Fatalf("TransitionRun(%s) = %v, %v; want true, nil", status, ok, err)
	}
}

func rankSnapSQ(run rank.Run, kw rank.Keyword, device string, pos *int) rank.Snapshot {
	return rank.Snapshot{
		RunID:     run.ID,
		ConfigID:  run.ConfigID,
		ProjectID: run.ProjectID,
		KeywordID: kw.ID,
		Keyword:   kw.Keyword,
		Device:    device,
		Position:  pos,
		CheckedAt: run.StartedAt.Add(time.Minute),
	}
}

func sqCount(t *testing.T, ctx context.Context, sdb *sqlite.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := sdb.ReadDB().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

func TestMigration00009_UpDownUp_AndSchemaVersionFreeze(t *testing.T) {
	ctx, sdb, dbPath := openGoogleTestSQLite(t)
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := sqlite.MigrateUp(recoverCtx, dbPath); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	var prevVersion int64
	if err := sdb.ReadDB().QueryRowContext(ctx, `
		SELECT COALESCE(MAX(version_id), 0)
		FROM goose_db_version
		WHERE version_id < 9 AND is_applied = 1
	`).Scan(&prevVersion); err != nil {
		t.Fatalf("query prevVersion: %v", err)
	}
	if prevVersion != 8 {
		t.Fatalf("prevVersion = %d, want 8 (00008 must precede 00009)", prevVersion)
	}

	if err := sqlite.MigrateDownTo(ctx, dbPath, prevVersion); err != nil {
		t.Fatalf("MigrateDownTo(%d) failed: %v", prevVersion, err)
	}
	for _, tbl := range rankTablesSQ {
		if sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to be dropped after MigrateDownTo(%d)", tbl, prevVersion)
		}
	}
	if v := sqSchemaVersion(t, ctx, sdb); v != 2 {
		t.Fatalf("schema_version after down = %d, want 2", v)
	}

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}
	for _, tbl := range rankTablesSQ {
		if !sqTableExists(t, ctx, sdb, tbl) {
			t.Fatalf("expected %s to exist after MigrateUp", tbl)
		}
	}
	for _, idx := range []string{
		"rank_tracking_configs_national_idx",
		"rank_tracking_configs_subnational_idx",
		"rank_check_runs_one_active_per_config_idx",
	} {
		if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idx); n != 1 {
			t.Fatalf("index %s count = %d, want 1", idx, n)
		}
	}
	if v := sqSchemaVersion(t, ctx, sdb); v != 2 {
		t.Fatalf("schema_version after 00009 up = %d, want 2", v)
	}
}

func TestRankRepo_ConstraintsCascadeAndConflicts(t *testing.T) {
	ctx, sdb, repo, proj := openRankTestSQLite(t)

	cfgA := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))
	if cfgA.ID == uuid.Nil || !cfgA.IsActive || cfgA.LocationName != nil {
		t.Fatalf("inserted config = %+v, want id set, active, national", cfgA)
	}

	// Raw CHECK constraints.
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO rank_tracking_configs (id, project_id, domain, serp_depth) VALUES (?, ?, 'depth.example.com', 15)
	`, uuid.NewString(), proj.String()); err == nil {
		t.Fatal("serp_depth = 15 insert succeeded, want CHECK failure")
	}
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO rank_tracking_configs (id, project_id, domain, devices) VALUES (?, ?, 'tablet.example.com', 'tablet')
	`, uuid.NewString(), proj.String()); err == nil {
		t.Fatal("devices = 'tablet' insert succeeded, want CHECK failure")
	}

	// Active duplicate national tuple.
	if _, _, err := repo.InsertOrReactivateConfig(ctx, newRankConfigSQ(proj, "example.com", nil), rank.MaxConfigsPerProject); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("active duplicate err = %v, want ErrConflict", err)
	}
	// Active-config cap.
	if _, _, err := repo.InsertOrReactivateConfig(ctx, newRankConfigSQ(proj, "example.org", nil), 1); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("cap err = %v, want ErrValidation", err)
	}

	// Archived duplicate reactivates the same row and clears the skip reason.
	if err := repo.SetSkipReason(ctx, cfgA.ID, rankPtr(rank.SkipBudgetExceeded)); err != nil {
		t.Fatalf("SetSkipReason: %v", err)
	}
	if err := repo.ArchiveConfig(ctx, proj, cfgA.ID); err != nil {
		t.Fatalf("ArchiveConfig: %v", err)
	}
	again := newRankConfigSQ(proj, "example.com", nil)
	again.Devices = rank.DeviceMobile
	reCfg, reactivated, err := repo.InsertOrReactivateConfig(ctx, again, rank.MaxConfigsPerProject)
	if err != nil || !reactivated {
		t.Fatalf("reactivate = %v, %v; want true, nil", reactivated, err)
	}
	if reCfg.ID != cfgA.ID || !reCfg.IsActive || reCfg.LastSkipReason != nil || reCfg.Devices != rank.DeviceMobile {
		t.Fatalf("reactivated config = %+v, want same id, active, nil skip reason, devices mobile", reCfg)
	}

	// Sub-national tuple uniqueness is separate from the national tuple.
	austin := "Austin,Texas,United States"
	mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.net", &austin))
	if _, _, err := repo.InsertOrReactivateConfig(ctx, newRankConfigSQ(proj, "example.net", rankPtr(austin)), rank.MaxConfigsPerProject); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate sub-national err = %v, want ErrConflict", err)
	}
	mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.net", nil))

	// UpdateConfig into a sibling's tuple.
	cfgB := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.org", nil))
	cfgB.Domain = "example.com"
	if _, err := repo.UpdateConfig(ctx, cfgB); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("UpdateConfig collision err = %v, want ErrConflict", err)
	}
	if n, err := repo.CountActiveConfigs(ctx, proj); err != nil || n != 4 {
		t.Fatalf("CountActiveConfigs = %d, %v; want 4", n, err)
	}

	// One active run per config.
	run := mustCreateRankRunSQ(t, ctx, repo, cfgA, rankT0, false)
	if _, err := repo.TryCreateRun(ctx, rank.Run{ConfigID: cfgA.ID, ProjectID: proj, Trigger: rank.TriggerManual, Status: rank.RunPending, StartedAt: rankT0}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second pending run err = %v, want ErrConflict", err)
	}

	kws, err := repo.InsertKeywords(ctx, proj, cfgA.ID, []rank.NewKeyword{{Keyword: "seo tool", CreatedAt: rankT0}})
	if err != nil || len(kws) != 1 {
		t.Fatalf("InsertKeywords = %d, %v; want 1", len(kws), err)
	}
	if n, err := repo.InsertSnapshots(ctx, []rank.Snapshot{rankSnapSQ(run, kws[0], rank.DeviceDesktop, rankPtr(3))}); err != nil || n != 1 {
		t.Fatalf("InsertSnapshots = %d, %v; want 1", n, err)
	}

	// Deleting the project cascades through all four tables.
	if _, err := sdb.WriteDB().ExecContext(ctx, `DELETE FROM projects`); err != nil {
		t.Fatalf("delete projects: %v", err)
	}
	for _, tbl := range rankTablesSQ {
		if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM `+tbl); n != 0 {
			t.Fatalf("%s rows after project delete = %d, want 0", tbl, n)
		}
	}
}

func TestRankRepo_SnapshotSurvivalAndPinOrdering(t *testing.T) {
	ctx, sdb, repo, proj := openRankTestSQLite(t)
	cfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))

	kws, err := repo.InsertKeywords(ctx, proj, cfg.ID, []rank.NewKeyword{
		{Keyword: "kw_A", CreatedAt: rankT0},
		{Keyword: "kw_B", CreatedAt: rankT0.Add(time.Second)},
		{Keyword: "kw_C", CreatedAt: rankT0.Add(2 * time.Second)},
	})
	if err != nil || len(kws) != 3 {
		t.Fatalf("InsertKeywords = %d, %v; want 3", len(kws), err)
	}
	kwA, kwC := kws[0], kws[2]

	// ON CONFLICT (config_id, keyword) DO NOTHING returns only inserted rows.
	more, err := repo.InsertKeywords(ctx, proj, cfg.ID, []rank.NewKeyword{{Keyword: "kw_B"}, {Keyword: "kw_D", CreatedAt: rankT0.Add(3 * time.Second)}})
	if err != nil || len(more) != 1 || more[0].Keyword != "kw_D" {
		t.Fatalf("InsertKeywords duplicate = %+v, %v; want only kw_D", more, err)
	}
	// A config of another project is not writable through this project.
	if _, err := repo.InsertKeywords(ctx, uuid.New(), cfg.ID, []rank.NewKeyword{{Keyword: "kw_X"}}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("foreign-project InsertKeywords err = %v, want ErrNotFound", err)
	}

	if n, err := repo.SetKeywordsPinned(ctx, cfg.ID, []uuid.UUID{kwC.ID}, rankPtr(rankT0)); err != nil || n != 1 {
		t.Fatalf("pin kw_C = %d, %v", n, err)
	}
	if n, err := repo.SetKeywordsPinned(ctx, cfg.ID, []uuid.UUID{kwA.ID}, rankPtr(rankT0.Add(time.Minute))); err != nil || n != 1 {
		t.Fatalf("pin kw_A = %d, %v", n, err)
	}
	listed, err := repo.ListKeywords(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("ListKeywords: %v", err)
	}
	var order []string
	for _, k := range listed {
		order = append(order, k.Keyword)
	}
	if want := []string{"kw_A", "kw_C", "kw_B", "kw_D"}; len(order) != len(want) || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] || order[3] != want[3] {
		t.Fatalf("pin order = %v, want %v", order, want)
	}

	for i := 0; i < 3; i++ {
		run := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0.Add(time.Duration(i)*24*time.Hour), false)
		if n, err := repo.InsertSnapshots(ctx, []rank.Snapshot{rankSnapSQ(run, kwA, rank.DeviceDesktop, rankPtr(10-i))}); err != nil || n != 1 {
			t.Fatalf("InsertSnapshots run %d = %d, %v", i, n, err)
		}
		mustFinishRankRunSQ(t, ctx, repo, run, rank.RunCompleted, 4)
	}

	removed, err := repo.DeleteKeywords(ctx, cfg.ID, []uuid.UUID{kwA.ID, uuid.New()})
	if err != nil || len(removed) != 1 || removed[0] != kwA.ID {
		t.Fatalf("DeleteKeywords = %v, %v; want [kw_A]", removed, err)
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM rank_tracking_keywords WHERE id = ?`, kwA.ID.String()); n != 0 {
		t.Fatalf("kw_A keyword rows = %d, want 0", n)
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM rank_snapshots WHERE keyword_id = ?`, kwA.ID.String()); n != 3 {
		t.Fatalf("kw_A snapshots = %d, want 3", n)
	}
	hist, err := repo.GetKeywordHistory(ctx, cfg.ID, kwA.ID, rankT0.Add(-time.Hour))
	if err != nil || len(hist) != 3 {
		t.Fatalf("GetKeywordHistory = %d, %v; want 3", len(hist), err)
	}
	for i, p := range hist {
		if p.Position == nil || *p.Position != 10-i || p.Keyword != "kw_A" {
			t.Fatalf("history[%d] = %+v, want position %d oldest first", i, p, 10-i)
		}
	}
}

func TestRankRepo_ActiveRunJoinAndScheduleTx(t *testing.T) {
	ctx, sdb, repo, proj := openRankTestSQLite(t)
	cfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))

	schedID := uuid.New()
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO schedules (id, project_id, name, job_type, schedule_kind, cron_expr, next_run_at)
		VALUES (?, ?, 'Rank check example.com', 'rank_check', 'cron', '30 6 * * 1', ?)
	`, schedID.String(), proj.String(), sqlite.FormatTime(rankT0.Add(24*time.Hour))); err != nil {
		t.Fatalf("insert schedule: %v", err)
	}
	next := rankT0.Add(24 * time.Hour)
	if err := repo.SetScheduleLink(ctx, cfg.ID, &schedID, &next); err != nil {
		t.Fatalf("SetScheduleLink: %v", err)
	}
	got, err := repo.GetConfig(ctx, proj, cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if got.ScheduleID == nil || *got.ScheduleID != schedID || got.CronExpr == nil || *got.CronExpr != "30 6 * * 1" || got.NextCheckAt == nil || !got.NextCheckAt.Equal(next) {
		t.Fatalf("linked config = %+v, want schedule link, cron and next_check_at", got)
	}
	if _, err := repo.GetConfig(ctx, uuid.New(), cfg.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project GetConfig err = %v, want ErrNotFound", err)
	}

	// The scheduler advances schedules.next_run_at after each run; the config
	// read follows it instead of the next_check_at copied at link time.
	advanced := rankT0.Add(8 * 24 * time.Hour)
	if _, err := sdb.WriteDB().ExecContext(ctx, `UPDATE schedules SET next_run_at = ? WHERE id = ?`,
		sqlite.FormatTime(advanced), schedID.String()); err != nil {
		t.Fatalf("advance schedule: %v", err)
	}
	if got, err := repo.GetConfig(ctx, proj, cfg.ID); err != nil || got.NextCheckAt == nil || !got.NextCheckAt.Equal(advanced) {
		t.Fatalf("GetConfig after schedule advance = %+v, %v; want next_check_at %v", got.NextCheckAt, err, advanced)
	}
	if list, err := repo.ListActiveConfigs(ctx, proj); err != nil || len(list) != 1 || list[0].NextCheckAt == nil || !list[0].NextCheckAt.Equal(advanced) {
		t.Fatalf("ListActiveConfigs after schedule advance = %+v, %v; want next_check_at %v", list, err, advanced)
	}

	jobID := uuid.New()
	pollAt := rankT0.Add(4 * time.Minute)
	if _, err := sdb.WriteDB().ExecContext(ctx, `
		INSERT INTO jobs (id, project_id, job_type, status, next_poll_at) VALUES (?, ?, 'rank_check', 'sleeping', ?)
	`, jobID.String(), proj.String(), sqlite.FormatTime(pollAt)); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	run := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0, false)
	if err := repo.AttachRunJob(ctx, run.ID, jobID); err != nil {
		t.Fatalf("AttachRunJob: %v", err)
	}
	active, err := repo.GetActiveRun(ctx, cfg.ID)
	if err != nil || active == nil {
		t.Fatalf("GetActiveRun = %v, %v", active, err)
	}
	if active.Run.ID != run.ID || active.Run.JobID == nil || *active.Run.JobID != jobID ||
		active.JobStatus == nil || *active.JobStatus != "sleeping" ||
		active.JobNextPollAt == nil || !active.JobNextPollAt.Equal(pollAt) || active.JobLeaseExpiresAt != nil {
		t.Fatalf("active run state = %+v, want joined sleeping job", active)
	}

	// Deleting the job row nulls job_id (ON DELETE SET NULL), so the join is empty.
	if _, err := sdb.WriteDB().ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, jobID.String()); err != nil {
		t.Fatalf("delete job: %v", err)
	}
	active, err = repo.GetActiveRun(ctx, cfg.ID)
	if err != nil || active == nil {
		t.Fatalf("GetActiveRun after job delete = %v, %v", active, err)
	}
	if active.Run.JobID != nil || active.JobStatus != nil {
		t.Fatalf("after job delete JobID = %v, JobStatus = %v; want nil, nil", active.Run.JobID, active.JobStatus)
	}

	if ok, err := repo.TransitionRun(ctx, run.ID, rank.RunUpdate{Status: rank.RunRunning}); err != nil || !ok {
		t.Fatalf("TransitionRun running = %v, %v", ok, err)
	}
	mustFinishRankRunSQ(t, ctx, repo, run, rank.RunCompleted, 1)
	if ok, err := repo.TransitionRun(ctx, run.ID, rank.RunUpdate{Status: rank.RunFailed, CompletedAt: rankPtr(rankT0)}); err != nil || ok {
		t.Fatalf("TransitionRun on completed run = %v, %v; want false, nil", ok, err)
	}
	if active, err := repo.GetActiveRun(ctx, cfg.ID); err != nil || active != nil {
		t.Fatalf("GetActiveRun after completion = %+v, %v; want nil", active, err)
	}

	// Archive disables the schedule in the same transaction.
	if err := repo.ArchiveConfig(ctx, uuid.New(), cfg.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project ArchiveConfig err = %v, want ErrNotFound", err)
	}
	if err := repo.ArchiveConfig(ctx, proj, cfg.ID); err != nil {
		t.Fatalf("ArchiveConfig: %v", err)
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM schedules WHERE id = ? AND enabled = 0`, schedID.String()); n != 1 {
		t.Fatalf("disabled schedule rows = %d, want 1", n)
	}
	archived, err := repo.GetConfig(ctx, proj, cfg.ID)
	if err != nil || archived.IsActive {
		t.Fatalf("archived GetConfig = %+v, %v; want inactive row", archived, err)
	}
	if list, err := repo.ListActiveConfigs(ctx, proj); err != nil || len(list) != 0 {
		t.Fatalf("ListActiveConfigs after archive = %d, %v; want 0", len(list), err)
	}

	// Delete removes the config and its schedule.
	if err := repo.DeleteConfig(ctx, proj, cfg.ID); err != nil {
		t.Fatalf("DeleteConfig: %v", err)
	}
	if n := sqCount(t, ctx, sdb, `SELECT COUNT(*) FROM schedules WHERE id = ?`, schedID.String()); n != 0 {
		t.Fatalf("schedule rows after delete = %d, want 0", n)
	}
	if _, err := repo.GetConfig(ctx, proj, cfg.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetConfig after delete err = %v, want ErrNotFound", err)
	}
}

func TestRankRepo_ReadModelsAndSnapshotWrites(t *testing.T) {
	ctx, _, repo, proj := openRankTestSQLite(t)
	cfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))
	kws, err := repo.InsertKeywords(ctx, proj, cfg.ID, []rank.NewKeyword{
		{Keyword: "k1", CreatedAt: rankT0},
		{Keyword: "k2", CreatedAt: rankT0, SearchVolume: rankPtr(10)},
	})
	if err != nil || len(kws) != 2 {
		t.Fatalf("InsertKeywords = %d, %v", len(kws), err)
	}
	k1, k2 := kws[0], kws[1]

	run1 := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0, false)
	if _, err := repo.InsertSnapshots(ctx, []rank.Snapshot{
		rankSnapSQ(run1, k1, rank.DeviceDesktop, rankPtr(12)),
		rankSnapSQ(run1, k2, rank.DeviceDesktop, nil),
		rankSnapSQ(run1, k1, rank.DeviceMobile, rankPtr(5)),
	}); err != nil {
		t.Fatalf("InsertSnapshots run1: %v", err)
	}
	if checked, byDevice, err := repo.RecomputeKeywordsChecked(ctx, run1.ID); err != nil || checked != 2 || byDevice[rank.DeviceDesktop] != 2 || byDevice[rank.DeviceMobile] != 1 {
		t.Fatalf("RecomputeKeywordsChecked = %d, %v, %v; want 2, desktop 2, mobile 1", checked, byDevice, err)
	}
	mustFinishRankRunSQ(t, ctx, repo, run1, rank.RunCompleted, 2)

	run2 := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0.Add(7*24*time.Hour), false)
	if _, err := repo.InsertSnapshots(ctx, []rank.Snapshot{
		rankSnapSQ(run2, k1, rank.DeviceDesktop, rankPtr(4)),
		rankSnapSQ(run2, k2, rank.DeviceDesktop, rankPtr(9)),
	}); err != nil {
		t.Fatalf("InsertSnapshots run2: %v", err)
	}
	mustFinishRankRunSQ(t, ctx, repo, run2, rank.RunPartial, 2)

	run3 := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0.Add(8*24*time.Hour), true)
	if _, err := repo.InsertSnapshots(ctx, []rank.Snapshot{rankSnapSQ(run3, k1, rank.DeviceDesktop, rankPtr(2))}); err != nil {
		t.Fatalf("InsertSnapshots run3: %v", err)
	}
	mustFinishRankRunSQ(t, ctx, repo, run3, rank.RunCompleted, 1)

	run4 := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0.Add(9*24*time.Hour), false)
	if _, err := repo.InsertSnapshots(ctx, []rank.Snapshot{rankSnapSQ(run4, k1, rank.DeviceDesktop, rankPtr(1))}); err != nil {
		t.Fatalf("InsertSnapshots run4: %v", err)
	}
	mustFinishRankRunSQ(t, ctx, repo, run4, rank.RunFailed, 2)

	posOf := func(snaps []rank.Snapshot, kw uuid.UUID, device string) (*int, bool) {
		for _, s := range snaps {
			if s.KeywordID == kw && s.Device == device {
				return s.Position, true
			}
		}
		return nil, false
	}
	eqPos := func(p *int, want int) bool { return p != nil && *p == want }

	latest, err := repo.GetLatestSnapshots(ctx, cfg.ID)
	if err != nil || len(latest) != 3 {
		t.Fatalf("GetLatestSnapshots = %d, %v; want 3", len(latest), err)
	}
	if p, _ := posOf(latest, k1.ID, rank.DeviceDesktop); !eqPos(p, 2) {
		t.Fatalf("latest k1 desktop = %v, want 2 (subset run counts, failed run excluded)", p)
	}
	if p, _ := posOf(latest, k2.ID, rank.DeviceDesktop); !eqPos(p, 9) {
		t.Fatalf("latest k2 desktop = %v, want 9", p)
	}
	if latest[0].SERPFeatures == nil {
		t.Fatal("SERPFeatures = nil, want empty slice")
	}

	cmp, err := repo.GetComparisonSnapshots(ctx, cfg.ID, rankT0.Add(24*time.Hour))
	if err != nil || len(cmp) != 3 {
		t.Fatalf("GetComparisonSnapshots = %d, %v; want 3", len(cmp), err)
	}
	if p, _ := posOf(cmp, k1.ID, rank.DeviceDesktop); !eqPos(p, 12) {
		t.Fatalf("comparison k1 desktop = %v, want 12", p)
	}
	if p, ok := posOf(cmp, k2.ID, rank.DeviceDesktop); !ok || p != nil {
		t.Fatalf("comparison k2 desktop = %v (%v), want present nil", p, ok)
	}
	earliest, err := repo.GetEarliestSnapshotsForKeywords(ctx, cfg.ID, []uuid.UUID{k2.ID})
	if err != nil || len(earliest) != 1 || earliest[0].RunID != run1.ID {
		t.Fatalf("GetEarliestSnapshotsForKeywords = %+v, %v; want run1 k2", earliest, err)
	}
	best, err := repo.GetBestPositionsForKeywords(ctx, cfg.ID, []uuid.UUID{k1.ID, k2.ID})
	if err != nil || !eqPos(best[k1.ID], 2) || !eqPos(best[k2.ID], 9) {
		t.Fatalf("GetBestPositionsForKeywords = %v, %v; want k1 2, k2 9", best, err)
	}
	newest, err := repo.GetNewestSnapshotAt(ctx, cfg.ID)
	if err != nil || newest == nil || !newest.Equal(run3.StartedAt.Add(time.Minute)) {
		t.Fatalf("GetNewestSnapshotAt = %v, %v; want run3 checked_at", newest, err)
	}

	trend, err := repo.GetConfigTrend(ctx, cfg.ID, rank.DeviceDesktop, rankT0.Add(-time.Hour))
	if err != nil || len(trend) != 2 {
		t.Fatalf("GetConfigTrend = %+v, %v; want 2 non-subset finished runs", trend, err)
	}
	if trend[0].RunID != run1.ID || trend[0].Top11to20 != 1 || trend[0].Total != 2 || trend[0].KeywordsTotal != 2 ||
		trend[1].RunID != run2.ID || trend[1].Top4to10 != 2 || trend[1].Top3 != 0 || trend[1].Total != 2 {
		t.Fatalf("trend rows = %+v", trend)
	}

	matrix, err := repo.GetPositionMatrix(ctx, cfg.ID, rank.DeviceDesktop, 1, nil)
	if err != nil || len(matrix.Runs) != 1 || matrix.Runs[0].ID != run2.ID || len(matrix.Keywords) != 2 || len(matrix.Snapshots) != 2 {
		t.Fatalf("matrix(1) = %+v, %v; want run2 only, 2 keywords, 2 snapshots", matrix, err)
	}
	matrix, err = repo.GetPositionMatrix(ctx, cfg.ID, rank.DeviceDesktop, 12, nil)
	if err != nil || len(matrix.Runs) != 2 || matrix.Runs[0].ID != run1.ID || matrix.Runs[1].ID != run2.ID {
		t.Fatalf("matrix(12) runs = %+v, %v; want run1, run2 oldest first", matrix.Runs, err)
	}

	if _, err := repo.DeleteKeywords(ctx, cfg.ID, []uuid.UUID{k2.ID}); err != nil {
		t.Fatalf("DeleteKeywords k2: %v", err)
	}
	matrix, err = repo.GetPositionMatrix(ctx, cfg.ID, rank.DeviceDesktop, 12, &k2.ID)
	if err != nil || len(matrix.Keywords) != 1 || matrix.Keywords[0].ID != k2.ID || matrix.Keywords[0].Keyword != "k2" || !matrix.Removed[k2.ID] || len(matrix.Snapshots) != 2 {
		t.Fatalf("removed-keyword matrix = %+v, %v; want k2 removed with 2 snapshots", matrix, err)
	}

	runs, err := repo.ListRuns(ctx, cfg.ID, 10)
	if err != nil || len(runs) != 4 || runs[0].ID != run4.ID {
		t.Fatalf("ListRuns = %d, %v; want 4 newest first", len(runs), err)
	}
	if lr, err := repo.GetLatestRun(ctx, cfg.ID); err != nil || lr == nil || lr.ID != run4.ID || lr.Status != rank.RunFailed {
		t.Fatalf("GetLatestRun = %+v, %v; want run4 failed", lr, err)
	}
	if lf, err := repo.GetLatestFinishedRun(ctx, cfg.ID); err != nil || lf == nil || lf.ID != run3.ID {
		t.Fatalf("GetLatestFinishedRun = %+v, %v; want run3", lf, err)
	}
	if r, err := repo.GetRun(ctx, uuid.New(), cfg.ID, run1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-project GetRun = %+v, %v; want ErrNotFound", r, err)
	}

	// Snapshot writes on an active run.
	run5 := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0.Add(10*24*time.Hour), false)
	if n, err := repo.InsertSnapshots(ctx, []rank.Snapshot{
		rankSnapSQ(run5, k1, rank.DeviceDesktop, nil),
		rankSnapSQ(run5, k1, rank.DeviceMobile, nil),
	}); err != nil || n != 2 {
		t.Fatalf("InsertSnapshots run5 = %d, %v", n, err)
	}
	if n, err := repo.InsertSnapshots(ctx, []rank.Snapshot{rankSnapSQ(run5, k1, rank.DeviceDesktop, rankPtr(7))}); err != nil || n != 0 {
		t.Fatalf("InsertSnapshots conflict = %d, %v; want 0 (DO NOTHING)", n, err)
	}
	up := rankSnapSQ(run5, k1, rank.DeviceDesktop, rankPtr(3))
	up.URL = rankPtr("https://www.google.com/goto?url=abc")
	up.SERPFeatures = []string{"organic", "people_also_ask"}
	if err := repo.UpsertSnapshots(ctx, []rank.Snapshot{up}); err != nil {
		t.Fatalf("UpsertSnapshots: %v", err)
	}
	if n, err := repo.DeleteNullSnapshots(ctx, run5.ID, []rank.PairKey{{KeywordID: k1.ID, Device: rank.DeviceDesktop}, {KeywordID: k1.ID, Device: rank.DeviceMobile}}); err != nil || n != 1 {
		t.Fatalf("DeleteNullSnapshots = %d, %v; want 1", n, err)
	}
	urls, err := repo.ListRunSnapshotURLs(ctx, run5.ID)
	if err != nil || len(urls) != 1 || urls[0].URL != "https://www.google.com/goto?url=abc" {
		t.Fatalf("ListRunSnapshotURLs = %+v, %v", urls, err)
	}
	if err := repo.UpdateSnapshotURLs(ctx, map[uuid.UUID]string{urls[0].ID: "https://www.example.com/guide?ref=1"}); err != nil {
		t.Fatalf("UpdateSnapshotURLs: %v", err)
	}
	snaps, err := repo.ListRunSnapshots(ctx, run5.ID)
	if err != nil || len(snaps) != 1 || !eqPos(snaps[0].Position, 3) || snaps[0].URL == nil || *snaps[0].URL != "https://www.example.com/guide?ref=1" ||
		len(snaps[0].SERPFeatures) != 2 || snaps[0].SERPFeatures[1] != "people_also_ask" {
		t.Fatalf("run5 snapshots = %+v, %v", snaps, err)
	}
	if _, _, err := repo.RecomputeKeywordsChecked(ctx, run5.ID); err != nil {
		t.Fatalf("RecomputeKeywordsChecked run5: %v", err)
	}
	if active, err := repo.GetActiveRun(ctx, cfg.ID); err != nil || active == nil || active.Run.KeywordsChecked != 1 {
		t.Fatalf("active run5 = %+v, %v; want keywords_checked 1", active, err)
	}

	// Keyword metric and count helpers.
	if n, err := repo.UpdateKeywordMetrics(ctx, cfg.ID, []rank.KeywordMetricsUpdate{{KeywordID: k1.ID, SearchVolume: rankPtr(880), KeywordDifficulty: rankPtr(41), CPC: rankPtr(2.5), FetchedAt: rankT0}}); err != nil || n != 1 {
		t.Fatalf("UpdateKeywordMetrics = %d, %v", n, err)
	}
	byID, err := repo.GetKeywordsByIDs(ctx, cfg.ID, []uuid.UUID{k1.ID, k2.ID})
	if err != nil || len(byID) != 1 || byID[0].SearchVolume == nil || *byID[0].SearchVolume != 880 || byID[0].MetricsFetchedAt == nil {
		t.Fatalf("GetKeywordsByIDs = %+v, %v; want k1 with metrics", byID, err)
	}
	summaries, err := repo.ListActiveConfigs(ctx, proj)
	if err != nil || len(summaries) != 1 || summaries[0].KeywordCount != 1 {
		t.Fatalf("ListActiveConfigs = %+v, %v; want 1 config with 1 keyword", summaries, err)
	}
	if err := repo.MarkConfigSucceeded(ctx, cfg.ID, rankT0.Add(time.Hour)); err != nil {
		t.Fatalf("MarkConfigSucceeded: %v", err)
	}
	if got, err := repo.GetConfig(ctx, proj, cfg.ID); err != nil || got.LastSuccessfulRunAt == nil || !got.LastSuccessfulRunAt.Equal(rankT0.Add(time.Hour)) {
		t.Fatalf("GetConfig after MarkConfigSucceeded = %+v, %v", got, err)
	}
}

func TestRankRepo_UpdateConfigActiveFlagAndRunGuards(t *testing.T) {
	ctx, sdb, repo, proj := openRankTestSQLite(t)
	other := insertGoogleTestProjectSQ(t, ctx, sdb, "example.org", false)
	cfg := mustInsertRankConfigSQ(t, ctx, repo, newRankConfigSQ(proj, "example.com", nil))

	// UpdateConfig never writes is_active: a zero IsActive does not archive.
	edit := cfg
	edit.IsActive = false
	edit.SERPDepth = 30
	got, err := repo.UpdateConfig(ctx, edit)
	if err != nil || !got.IsActive || got.SERPDepth != 30 {
		t.Fatalf("UpdateConfig(IsActive=false) = %+v, %v; want still active, depth 30", got, err)
	}
	// ...and IsActive: true does not reactivate an archived row.
	if err := repo.ArchiveConfig(ctx, proj, cfg.ID); err != nil {
		t.Fatalf("ArchiveConfig: %v", err)
	}
	edit = got
	edit.IsActive = true
	got, err = repo.UpdateConfig(ctx, edit)
	if err != nil || got.IsActive {
		t.Fatalf("UpdateConfig(IsActive=true) on archived = %+v, %v; want still archived", got, err)
	}
	if _, reactivated, err := repo.InsertOrReactivateConfig(ctx, newRankConfigSQ(proj, "example.com", nil), rank.MaxConfigsPerProject); err != nil || !reactivated {
		t.Fatalf("reactivate = %v, %v", reactivated, err)
	}

	// TryCreateRun rejects a config that belongs to another (existing) project.
	if _, err := repo.TryCreateRun(ctx, rank.Run{ConfigID: cfg.ID, ProjectID: other, StartedAt: rankT0}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("foreign-project TryCreateRun err = %v, want ErrNotFound", err)
	}

	// ErrorMessage contract: non-terminal nil keeps, terminal nil clears.
	run := mustCreateRankRunSQ(t, ctx, repo, cfg, rankT0, false)
	if ok, err := repo.TransitionRun(ctx, run.ID, rank.RunUpdate{Status: rank.RunRunning, ErrorMessage: rankPtr("provisional")}); err != nil || !ok {
		t.Fatalf("TransitionRun provisional error = %v, %v", ok, err)
	}
	if ok, err := repo.TransitionRun(ctx, run.ID, rank.RunUpdate{Status: rank.RunRunning, KeywordsChecked: rankPtr(1)}); err != nil || !ok {
		t.Fatalf("TransitionRun non-terminal = %v, %v", ok, err)
	}
	if r, err := repo.GetRun(ctx, proj, cfg.ID, run.ID); err != nil || r.ErrorMessage == nil || *r.ErrorMessage != "provisional" {
		t.Fatalf("after non-terminal nil ErrorMessage = %+v, %v; want provisional kept", r.ErrorMessage, err)
	}

	// A terminal status without CompletedAt is rejected; the adapter has no clock.
	if ok, err := repo.TransitionRun(ctx, run.ID, rank.RunUpdate{Status: rank.RunCompleted}); !errors.Is(err, domain.ErrValidation) || ok {
		t.Fatalf("terminal without CompletedAt = %v, %v; want false, ErrValidation", ok, err)
	}
	mustFinishRankRunSQ(t, ctx, repo, run, rank.RunCompleted, 1)
	if r, err := repo.GetRun(ctx, proj, cfg.ID, run.ID); err != nil || r.ErrorMessage != nil || r.Status != rank.RunCompleted {
		t.Fatalf("after terminal nil ErrorMessage = %+v, %v; want cleared, completed", r, err)
	}
}
