package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func ptr[T any](v T) *T {
	return &v
}

type jobsTestBackend struct {
	name                          string
	store                         jobs.Store
	cleanupJobs                   func(t *testing.T, jobIDs ...uuid.UUID)
	cleanupSchedules              func(t *testing.T, scheduleIDs ...uuid.UUID)
	cleanupProjects               func(t *testing.T, projectIDs ...uuid.UUID)
	insertProject                 func(ctx context.Context, id uuid.UUID, name string) error
	seedRunningPaidStep           func(ctx context.Context, jobID uuid.UUID, stepKey string) error
	seedStaleJob                  func(ctx context.Context, jobID uuid.UUID, status jobs.Status, leaseOwner string, expiredAgo time.Duration, attemptCount int, cancelRequestedAgo *time.Duration) error
	makeRetryDue                  func(ctx context.Context, jobID uuid.UUID) error
	insertExternalQueuedJob       func(ctx context.Context, jobID uuid.UUID, jobType string) error
	findSystemMaintenanceSchedule func(ctx context.Context) (uuid.UUID, time.Time, bool, error)
	setSystemScheduleNextRunAt    func(ctx context.Context, nextRunAt time.Time) error
	rewindSchedules               func(ctx context.Context, ids []uuid.UUID, nextRunAt time.Time) error
	prepareMaintenanceFixtures    func(t *testing.T, ctx context.Context, projectID uuid.UUID) (freshLogID uuid.UUID, freshClaimKey string)
	countResearchLogByID          func(ctx context.Context, id uuid.UUID) (int, error)
	countClaimByKey               func(ctx context.Context, claimKey string) (int, error)
	runWatchdogContentionCheck    func(t *testing.T, ctx context.Context, jobID uuid.UUID, eng1, eng2 *jobs.Engine) (winRep, loseRep jobs.WatchdogReport)
	openClosableStore             func(t *testing.T) (store jobs.Store, closeFn func())
}

func openTestPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	// Acquire the shared test DB advisory lock FIRST so LIFO t.Cleanup executes
	// row cleanups -> pool.Close() -> pg_advisory_unlock + lock conn close LAST.
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp failed: %v", err)
	}

	pool, err := postgres.OpenPool(ctx, dsn, maxConns)
	if err != nil {
		t.Fatalf("postgres.OpenPool failed: %v", err)
	}
	// Register pool.Close FIRST so LIFO executes row cleanups while pool is still open.
	t.Cleanup(pool.Close)
	return pool
}

func openTestSQLite(t *testing.T, maxReadConns int32) *sqlite.DB {
	t.Helper()
	dbPath := testutil.NewTempSQLitePath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp failed: %v", err)
	}

	db, err := sqlite.OpenDB(ctx, dbPath, maxReadConns)
	if err != nil {
		t.Fatalf("sqlite.OpenDB failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func cleanupPGJobs(t *testing.T, pool *pgxpool.Pool, jobIDs ...uuid.UUID) {
	t.Helper()
	ids := append([]uuid.UUID(nil), jobIDs...)
	t.Cleanup(func() {
		if len(ids) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, `DELETE FROM public.jobs WHERE id = ANY($1)`, ids)
	})
}

func forEachJobsBackend(t *testing.T, maxConns int32, fn func(t *testing.T, b jobsTestBackend)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := openTestSQLite(t, maxConns)
		b := newSQLiteJobsBackend(db)
		fn(t, b)
	})

	t.Run("postgres", func(t *testing.T) {
		pool := openTestPool(t, maxConns)
		b := newPostgresJobsBackend(pool)
		fn(t, b)
	})
}

func newSQLiteJobsBackend(db *sqlite.DB) jobsTestBackend {
	return jobsTestBackend{
		name:  "sqlite",
		store: sqlite.NewJobsStore(db),
		cleanupJobs: func(t *testing.T, jobIDs ...uuid.UUID) {
			t.Helper()
			ids := append([]uuid.UUID(nil), jobIDs...)
			t.Cleanup(func() {
				if len(ids) == 0 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for _, id := range ids {
					_, _ = db.WriteDB().ExecContext(ctx, `DELETE FROM jobs WHERE id = ?`, id.String())
				}
			})
		},
		cleanupSchedules: func(t *testing.T, scheduleIDs ...uuid.UUID) {
			t.Helper()
			ids := append([]uuid.UUID(nil), scheduleIDs...)
			t.Cleanup(func() {
				if len(ids) == 0 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for _, id := range ids {
					_, _ = db.WriteDB().ExecContext(ctx, `DELETE FROM jobs WHERE schedule_id = ?`, id.String())
					_, _ = db.WriteDB().ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id.String())
				}
			})
		},
		cleanupProjects: func(t *testing.T, projectIDs ...uuid.UUID) {
			t.Helper()
			ids := append([]uuid.UUID(nil), projectIDs...)
			t.Cleanup(func() {
				if len(ids) == 0 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for _, id := range ids {
					_, _ = db.WriteDB().ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id.String())
				}
			})
		},
		insertProject: func(ctx context.Context, id uuid.UUID, name string) error {
			nowStr := sqlite.FormatTime(time.Now().UTC())
			_, err := db.WriteDB().ExecContext(ctx,
				`INSERT INTO projects (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)`,
				id.String(), name, nowStr, nowStr,
			)
			return err
		},
		seedRunningPaidStep: func(ctx context.Context, jobID uuid.UUID, stepKey string) error {
			nowStr := sqlite.FormatTime(time.Now().UTC())
			_, err := db.WriteDB().ExecContext(ctx, `
				INSERT INTO job_steps (id, job_id, step_key, step_kind, status, attempts, max_retries, started_at)
				VALUES (?, ?, ?, 'paid_submission', 'running', 1, 0, ?)
			`, uuid.New().String(), jobID.String(), stepKey, nowStr)
			return err
		},
		seedStaleJob: func(ctx context.Context, jobID uuid.UUID, status jobs.Status, leaseOwner string, expiredAgo time.Duration, attemptCount int, cancelRequestedAgo *time.Duration) error {
			now := time.Now().UTC()
			leaseExp := sqlite.FormatTime(now.Add(-expiredAgo))
			startedAt := sqlite.FormatTime(now.Add(-2 * time.Minute))
			var cancelReq any
			if cancelRequestedAgo != nil {
				cancelReq = sqlite.FormatTime(now.Add(-*cancelRequestedAgo))
			}
			_, err := db.WriteDB().ExecContext(ctx, `
				UPDATE jobs
				SET status = ?,
				    lease_owner = ?,
				    lease_expires_at = ?,
				    attempt_count = ?,
				    cancel_requested_at = ?,
				    started_at = ?,
				    updated_at = ?
				WHERE id = ?
			`, string(status), leaseOwner, leaseExp, attemptCount, cancelReq, startedAt, sqlite.FormatTime(now), jobID.String())
			return err
		},
		makeRetryDue: func(ctx context.Context, jobID uuid.UUID) error {
			due := sqlite.FormatTime(time.Now().UTC().Add(-time.Second))
			_, err := db.WriteDB().ExecContext(ctx, `UPDATE jobs SET next_poll_at = ? WHERE id = ?`, due, jobID.String())
			return err
		},
		insertExternalQueuedJob: func(ctx context.Context, jobID uuid.UUID, jobType string) error {
			nowStr := sqlite.FormatTime(time.Now().UTC())
			_, err := db.WriteDB().ExecContext(ctx, `
				INSERT INTO jobs (id, job_type, status, priority, payload_json, max_attempts, created_at, updated_at)
				VALUES (?, ?, 'queued', 0, '{}', 1, ?, ?)
			`, jobID.String(), jobType, nowStr, nowStr)
			return err
		},
		findSystemMaintenanceSchedule: func(ctx context.Context) (uuid.UUID, time.Time, bool, error) {
			var idStr, nextRunStr string
			err := db.ReadDB().QueryRowContext(ctx, `
				SELECT id, next_run_at
				FROM schedules
				WHERE name = 'system_daily_maintenance' AND project_id IS NULL
			`).Scan(&idStr, &nextRunStr)
			if err != nil {
				return uuid.Nil, time.Time{}, false, err
			}
			id, err := uuid.Parse(idStr)
			if err != nil {
				return uuid.Nil, time.Time{}, false, err
			}
			nextRun, err := sqlite.ParseTime(nextRunStr)
			if err != nil {
				return uuid.Nil, time.Time{}, false, err
			}
			return id, nextRun, true, nil
		},
		setSystemScheduleNextRunAt: func(ctx context.Context, nextRunAt time.Time) error {
			_, err := db.WriteDB().ExecContext(ctx, `
				UPDATE schedules
				SET next_run_at = ?
				WHERE name = 'system_daily_maintenance' AND project_id IS NULL
			`, sqlite.FormatTime(nextRunAt.UTC()))
			return err
		},
		rewindSchedules: func(ctx context.Context, ids []uuid.UUID, nextRunAt time.Time) error {
			ts := sqlite.FormatTime(nextRunAt.UTC())
			for _, id := range ids {
				if _, err := db.WriteDB().ExecContext(ctx, `UPDATE schedules SET next_run_at = ? WHERE id = ?`, ts, id.String()); err != nil {
					return err
				}
			}
			return nil
		},
		prepareMaintenanceFixtures: func(t *testing.T, ctx context.Context, projectID uuid.UUID) (uuid.UUID, string) {
			t.Helper()
			now := time.Now().UTC()
			cutoffDate := now.AddDate(0, 0, -90).Format("2006-01-02")
			claimsCutoff := sqlite.FormatTime(now.Add(-24 * time.Hour))
			_, _ = db.WriteDB().ExecContext(ctx, `DELETE FROM project_research_log WHERE entry_date < ?`, cutoffDate)
			_, _ = db.WriteDB().ExecContext(ctx, `DELETE FROM data_refresh_claims WHERE next_attempt_at < ?`, claimsCutoff)

			oldLogID := uuid.New()
			freshLogID := uuid.New()
			oldDate := now.AddDate(0, 0, -95).Format("2006-01-02")
			freshDate := now.AddDate(0, 0, -10).Format("2006-01-02")
			nowStr := sqlite.FormatTime(now)
			_, err := db.WriteDB().ExecContext(ctx, `
				INSERT INTO project_research_log (id, project_id, entry_date, summary, created_by, created_at)
				VALUES (?, ?, ?, 'stale log entry', 'cli', ?), (?, ?, ?, 'fresh log entry', 'cli', ?)
			`, oldLogID.String(), projectID.String(), oldDate, nowStr, freshLogID.String(), projectID.String(), freshDate, nowStr)
			if err != nil {
				t.Fatalf("seed research logs: %v", err)
			}

			oldClaimKey := "maint:old:" + uuid.NewString()[:8]
			freshClaimKey := "maint:fresh:" + uuid.NewString()[:8]
			t.Cleanup(func() {
				cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = db.WriteDB().ExecContext(cctx, `DELETE FROM data_refresh_claims WHERE claim_key IN (?, ?)`, oldClaimKey, freshClaimKey)
			})
			_, err = db.WriteDB().ExecContext(ctx, `
				INSERT INTO data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at, created_at, updated_at)
				VALUES
					(?, ?, ?, ?, ?, ?),
					(?, ?, ?, ?, ?, ?)
			`,
				oldClaimKey, projectID.String(), uuid.New().String(), sqlite.FormatTime(now.Add(-25*time.Hour)), nowStr, nowStr,
				freshClaimKey, projectID.String(), uuid.New().String(), sqlite.FormatTime(now.Add(time.Hour)), nowStr, nowStr,
			)
			if err != nil {
				t.Fatalf("seed refresh claims: %v", err)
			}
			return freshLogID, freshClaimKey
		},
		countResearchLogByID: func(ctx context.Context, id uuid.UUID) (int, error) {
			var count int
			err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM project_research_log WHERE id = ?`, id.String()).Scan(&count)
			return count, err
		},
		countClaimByKey: func(ctx context.Context, claimKey string) (int, error) {
			var count int
			err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM data_refresh_claims WHERE claim_key = ?`, claimKey).Scan(&count)
			return count, err
		},
		runWatchdogContentionCheck: func(t *testing.T, ctx context.Context, _ uuid.UUID, eng1, eng2 *jobs.Engine) (jobs.WatchdogReport, jobs.WatchdogReport) {
			t.Helper()
			// Hold cross-process watchdog lease row via a separate handle on the same SQLite DB.
			peerDB, err := sqlite.OpenDB(ctx, db.Path(), 2)
			if err != nil {
				t.Fatalf("open peer sqlite handle: %v", err)
			}
			defer func() { _ = peerDB.Close() }()

			claims := sqlite.NewClaimStore(peerDB)
			tok, acquired, err := claims.Claim(ctx, "system:jobs:watchdog", nil, 30*time.Second)
			if err != nil || !acquired {
				t.Fatalf("peer hold watchdog lock: acquired=%v err=%v", acquired, err)
			}

			loseRep, err := eng2.RunWatchdogOnce(ctx)
			if err != nil {
				t.Fatalf("contending RunWatchdogOnce returned error: %v", err)
			}

			if err := claims.Release(ctx, "system:jobs:watchdog", tok); err != nil {
				t.Fatalf("peer release watchdog lock: %v", err)
			}

			winRep, err := eng1.RunWatchdogOnce(ctx)
			if err != nil {
				t.Fatalf("winning RunWatchdogOnce returned error: %v", err)
			}
			return winRep, loseRep
		},
		openClosableStore: func(t *testing.T) (jobs.Store, func()) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			hbDB, err := sqlite.OpenDB(ctx, db.Path(), 2)
			if err != nil {
				t.Fatalf("open dedicated sqlite handle: %v", err)
			}
			var once sync.Once
			closeFn := func() {
				once.Do(func() {
					_ = hbDB.Close()
				})
			}
			t.Cleanup(closeFn)
			return sqlite.NewJobsStore(hbDB), closeFn
		},
	}
}

func newPostgresJobsBackend(pool *pgxpool.Pool) jobsTestBackend {
	return jobsTestBackend{
		name:  "postgres",
		store: postgres.NewJobsStore(pool),
		cleanupJobs: func(t *testing.T, jobIDs ...uuid.UUID) {
			cleanupPGJobs(t, pool, jobIDs...)
		},
		cleanupSchedules: func(t *testing.T, scheduleIDs ...uuid.UUID) {
			t.Helper()
			ids := append([]uuid.UUID(nil), scheduleIDs...)
			t.Cleanup(func() {
				if len(ids) == 0 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = pool.Exec(ctx, `DELETE FROM public.jobs WHERE schedule_id = ANY($1)`, ids)
				_, _ = pool.Exec(ctx, `DELETE FROM public.schedules WHERE id = ANY($1)`, ids)
			})
		},
		cleanupProjects: func(t *testing.T, projectIDs ...uuid.UUID) {
			t.Helper()
			ids := append([]uuid.UUID(nil), projectIDs...)
			t.Cleanup(func() {
				if len(ids) == 0 {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = pool.Exec(ctx, `DELETE FROM public.projects WHERE id = ANY($1)`, ids)
			})
		},
		insertProject: func(ctx context.Context, id uuid.UUID, name string) error {
			_, err := pool.Exec(ctx, `INSERT INTO public.projects (id, name) VALUES ($1, $2)`, id, name)
			return err
		},
		seedRunningPaidStep: func(ctx context.Context, jobID uuid.UUID, stepKey string) error {
			_, err := pool.Exec(ctx, `
				INSERT INTO public.job_steps (job_id, step_key, step_kind, status, attempts, max_retries)
				VALUES ($1, $2, 'paid_submission', 'running', 1, 0)
			`, jobID, stepKey)
			return err
		},
		seedStaleJob: func(ctx context.Context, jobID uuid.UUID, status jobs.Status, leaseOwner string, expiredAgo time.Duration, attemptCount int, cancelRequestedAgo *time.Duration) error {
			now := time.Now().UTC()
			leaseExp := now.Add(-expiredAgo)
			startedAt := now.Add(-2 * time.Minute)
			var cancelReq *time.Time
			if cancelRequestedAgo != nil {
				t := now.Add(-*cancelRequestedAgo)
				cancelReq = &t
			}
			_, err := pool.Exec(ctx, `
				UPDATE public.jobs
				SET status = $2,
				    lease_owner = $3,
				    lease_expires_at = $4,
				    attempt_count = $5,
				    cancel_requested_at = $6,
				    started_at = $7
				WHERE id = $1
			`, jobID, string(status), leaseOwner, leaseExp, attemptCount, cancelReq, startedAt)
			return err
		},
		makeRetryDue: func(ctx context.Context, jobID uuid.UUID) error {
			_, err := pool.Exec(ctx, `UPDATE public.jobs SET next_poll_at = NOW() - INTERVAL '1 second' WHERE id = $1`, jobID)
			return err
		},
		insertExternalQueuedJob: func(ctx context.Context, jobID uuid.UUID, jobType string) error {
			_, err := pool.Exec(ctx, `
				INSERT INTO public.jobs (id, job_type, status, priority, payload_json, max_attempts)
				VALUES ($1, $2, 'queued', 0, '{}'::jsonb, 1)
			`, jobID, jobType)
			return err
		},
		findSystemMaintenanceSchedule: func(ctx context.Context) (uuid.UUID, time.Time, bool, error) {
			var id uuid.UUID
			var nextRun time.Time
			err := pool.QueryRow(ctx, `
				SELECT id, next_run_at
				FROM public.schedules
				WHERE name = 'system_daily_maintenance' AND project_id IS NULL
			`).Scan(&id, &nextRun)
			if err != nil {
				return uuid.Nil, time.Time{}, false, err
			}
			return id, nextRun, true, nil
		},
		setSystemScheduleNextRunAt: func(ctx context.Context, nextRunAt time.Time) error {
			_, err := pool.Exec(ctx, `
				UPDATE public.schedules
				SET next_run_at = $1
				WHERE name = 'system_daily_maintenance' AND project_id IS NULL
			`, nextRunAt.UTC())
			return err
		},
		rewindSchedules: func(ctx context.Context, ids []uuid.UUID, nextRunAt time.Time) error {
			_, err := pool.Exec(ctx, `UPDATE public.schedules SET next_run_at = $1 WHERE id = ANY($2)`, nextRunAt.UTC(), ids)
			return err
		},
		prepareMaintenanceFixtures: func(t *testing.T, ctx context.Context, projectID uuid.UUID) (uuid.UUID, string) {
			t.Helper()
			_, _ = pool.Exec(ctx, `DELETE FROM public.project_research_log WHERE entry_date < ((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - 90)`)
			_, _ = pool.Exec(ctx, `DELETE FROM public.data_refresh_claims WHERE next_attempt_at < NOW() - INTERVAL '24 hours'`)

			oldLogID := uuid.New()
			freshLogID := uuid.New()
			_, err := pool.Exec(ctx, `
				INSERT INTO public.project_research_log (id, project_id, entry_date, summary, created_by)
				VALUES
					($1, $3, (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - 95, 'stale log entry', 'cli'),
					($2, $3, (CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - 10, 'fresh log entry', 'cli')
			`, oldLogID, freshLogID, projectID)
			if err != nil {
				t.Fatalf("seed research logs: %v", err)
			}

			oldClaimKey := "maint:old:" + uuid.NewString()[:8]
			freshClaimKey := "maint:fresh:" + uuid.NewString()[:8]
			t.Cleanup(func() {
				cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = pool.Exec(cctx, `DELETE FROM public.data_refresh_claims WHERE claim_key = ANY($1)`, []string{oldClaimKey, freshClaimKey})
			})
			_, err = pool.Exec(ctx, `
				INSERT INTO public.data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at)
				VALUES
					($1, $3, $4, NOW() - INTERVAL '25 hours'),
					($2, $3, $5, NOW() + INTERVAL '1 hour')
			`, oldClaimKey, freshClaimKey, projectID, uuid.New(), uuid.New())
			if err != nil {
				t.Fatalf("seed refresh claims: %v", err)
			}
			return freshLogID, freshClaimKey
		},
		countResearchLogByID: func(ctx context.Context, id uuid.UUID) (int, error) {
			var count int
			err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.project_research_log WHERE id = $1`, id).Scan(&count)
			return count, err
		},
		countClaimByKey: func(ctx context.Context, claimKey string) (int, error) {
			var count int
			err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.data_refresh_claims WHERE claim_key = $1`, claimKey).Scan(&count)
			return count, err
		},
		runWatchdogContentionCheck: func(t *testing.T, ctx context.Context, jobID uuid.UUID, eng1, eng2 *jobs.Engine) (jobs.WatchdogReport, jobs.WatchdogReport) {
			t.Helper()
			// Hold a row-level lock on the stale job row in a separate transaction so the
			// first RunWatchdogOnce acquires AdvisoryLockWatchdog and pauses on UPDATE,
			// guaranteeing true concurrency when the second RunWatchdogOnce invokes pg_try_advisory_lock.
			blockerTx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin blocker tx: %v", err)
			}
			defer blockerTx.Rollback(ctx)

			var lockedID uuid.UUID
			if err := blockerTx.QueryRow(ctx, `SELECT id FROM public.jobs WHERE id = $1 FOR UPDATE`, jobID).Scan(&lockedID); err != nil {
				t.Fatalf("lock stale job row: %v", err)
			}

			type wdOutcome struct {
				report jobs.WatchdogReport
				err    error
			}
			ch1 := make(chan wdOutcome, 1)
			go func() {
				r, e := eng1.RunWatchdogOnce(ctx)
				ch1 <- wdOutcome{report: r, err: e}
			}()

			// Wait until AdvisoryLockWatchdog (0x5153524B << 32 | 1) is visibly held in pg_locks.
			lockWaitDeadline := time.Now().Add(3 * time.Second)
			for {
				var held bool
				err := pool.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1
						FROM pg_locks
						WHERE locktype = 'advisory'
						  AND granted = TRUE
						  AND objsubid = 1
						  AND classid = 1364415051
						  AND objid = 1
					)
				`).Scan(&held)
				if err != nil {
					t.Fatalf("check pg_locks: %v", err)
				}
				if held {
					break
				}
				if time.Now().After(lockWaitDeadline) {
					t.Fatal("timed out waiting for first RunWatchdogOnce to acquire AdvisoryLockWatchdog")
				}
				time.Sleep(10 * time.Millisecond)
			}

			// Second concurrent RunWatchdogOnce must fail to acquire the advisory lock immediately.
			r2, err2 := eng2.RunWatchdogOnce(ctx)
			if err2 != nil {
				t.Fatalf("second RunWatchdogOnce returned error: %v", err2)
			}

			// Release the row lock so the first RunWatchdogOnce completes reclaim and unlocks.
			if err := blockerTx.Rollback(ctx); err != nil {
				t.Fatalf("rollback blocker tx: %v", err)
			}

			out1 := <-ch1
			if out1.err != nil {
				t.Fatalf("first RunWatchdogOnce returned error: %v", out1.err)
			}
			return out1.report, r2
		},
		openClosableStore: func(t *testing.T) (jobs.Store, func()) {
			t.Helper()
			dsn := testutil.LoadTestDatabaseURL(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			hbPool, err := postgres.OpenPool(ctx, dsn, 2)
			if err != nil {
				t.Fatalf("open dedicated heartbeat pool: %v", err)
			}
			var once sync.Once
			closeFn := func() {
				once.Do(hbPool.Close)
			}
			t.Cleanup(closeFn)
			return postgres.NewJobsStore(hbPool), closeFn
		},
	}
}

type recordedEvent struct {
	Event   string
	Payload jobs.JobEventPayload
}

type memoryEventRecorder struct {
	mu     sync.Mutex
	events []recordedEvent
}

func (r *memoryEventRecorder) Publish(event string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	var decoded jobs.JobEventPayload
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return
	}
	r.mu.Lock()
	r.events = append(r.events, recordedEvent{Event: event, Payload: decoded})
	r.mu.Unlock()
}

func (r *memoryEventRecorder) Snapshot() []recordedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedEvent, len(r.events))
	copy(out, r.events)
	return out
}

type funcHandler struct {
	jobType string
	fn      func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error)
}

func (h funcHandler) Type() string { return h.jobType }
func (h funcHandler) Execute(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
	return h.fn(ctx, exec)
}

type busySpyStore struct {
	jobs.Store
	onErr func(op string, err error)
}

func (s *busySpyStore) record(op string, err error) {
	if err != nil && s.onErr != nil {
		s.onErr(op, err)
	}
}

func (s *busySpyStore) EnqueueJob(ctx context.Context, j jobs.Job) (jobs.Job, error) {
	out, err := s.Store.EnqueueJob(ctx, j)
	s.record("EnqueueJob", err)
	return out, err
}

func (s *busySpyStore) ClaimNextJob(ctx context.Context, leaseOwner string, jobTypes []string, now, leaseExpiresAt time.Time) (jobs.Job, bool, error) {
	j, ok, err := s.Store.ClaimNextJob(ctx, leaseOwner, jobTypes, now, leaseExpiresAt)
	s.record("ClaimNextJob", err)
	return j, ok, err
}

func (s *busySpyStore) HeartbeatJob(ctx context.Context, jobID uuid.UUID, leaseOwner string, leaseUntil, now time.Time) (*time.Time, bool, error) {
	c, ok, err := s.Store.HeartbeatJob(ctx, jobID, leaseOwner, leaseUntil, now)
	s.record("HeartbeatJob", err)
	return c, ok, err
}

func (s *busySpyStore) PersistTerminalSuccess(ctx context.Context, jobID uuid.UUID, leaseOwner string, status jobs.Status, summary *string, now time.Time) (jobs.Job, bool, error) {
	j, ok, err := s.Store.PersistTerminalSuccess(ctx, jobID, leaseOwner, status, summary, now)
	s.record("PersistTerminalSuccess", err)
	return j, ok, err
}

func (s *busySpyStore) ReleaseOwnedLeases(ctx context.Context, leaseOwner string, now time.Time) ([]jobs.Job, error) {
	released, err := s.Store.ReleaseOwnedLeases(ctx, leaseOwner, now)
	s.record("ReleaseOwnedLeases", err)
	return released, err
}

func (s *busySpyStore) SaveCheckpoint(ctx context.Context, jobID uuid.UUID, leaseOwner string, checkpointJSON string, now time.Time) error {
	err := s.Store.SaveCheckpoint(ctx, jobID, leaseOwner, checkpointJSON, now)
	s.record("SaveCheckpoint", err)
	return err
}

func (s *busySpyStore) PublishProgress(ctx context.Context, jobID uuid.UUID, leaseOwner string, progressJSON string, now time.Time) error {
	err := s.Store.PublishProgress(ctx, jobID, leaseOwner, progressJSON, now)
	s.record("PublishProgress", err)
	return err
}

func (s *busySpyStore) ReconcileStaleLeases(ctx context.Context, now time.Time) ([]jobs.Job, bool, error) {
	reclaimed, ok, err := s.Store.ReconcileStaleLeases(ctx, now)
	s.record("ReconcileStaleLeases", err)
	return reclaimed, ok, err
}

func (s *busySpyStore) RunSchedulerTick(ctx context.Context, now time.Time, graceWindow time.Duration, defaultMaxAttempts int, nextRun func(jobs.Schedule, time.Time) (time.Time, error)) ([]jobs.Job, jobs.SchedulerTickReport, error) {
	enq, rep, err := s.Store.RunSchedulerTick(ctx, now, graceWindow, defaultMaxAttempts, nextRun)
	s.record("RunSchedulerTick", err)
	return enq, rep, err
}

func TestCronParser_StandardAndReviewFocusDSTAndFeb31(t *testing.T) {
	utc := time.UTC
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}

	cases := []struct {
		name  string
		expr  string
		tz    string
		after time.Time
		want  time.Time
	}{
		{
			name:  "daily_0300_same_day",
			expr:  "0 3 * * *",
			tz:    "UTC",
			after: time.Date(2026, 11, 24, 2, 59, 30, 0, utc),
			want:  time.Date(2026, 11, 24, 3, 0, 0, 0, utc),
		},
		{
			name:  "daily_0300_next_day_when_exact_match",
			expr:  "0 3 * * *",
			tz:    "UTC",
			after: time.Date(2026, 11, 24, 3, 0, 0, 0, utc),
			want:  time.Date(2026, 11, 25, 3, 0, 0, 0, utc),
		},
		{
			name:  "every_15m_business_hours_weekdays_skips_weekend",
			expr:  "*/15 9-17 * * 1-5",
			tz:    "UTC",
			after: time.Date(2026, 11, 27, 17, 45, 0, 0, utc), // Friday 17:45
			want:  time.Date(2026, 11, 30, 9, 0, 0, 0, utc),   // Monday 09:00
		},
		{
			name:  "every_15m_business_hours_midday",
			expr:  "*/15 9-17 * * 1-5",
			tz:    "UTC",
			after: time.Date(2026, 11, 24, 9, 14, 59, 0, utc),
			want:  time.Date(2026, 11, 24, 9, 15, 0, 0, utc),
		},
		{
			name:  "dom_list_1_and_15",
			expr:  "0 6 1,15 * *",
			tz:    "UTC",
			after: time.Date(2026, 11, 1, 6, 0, 0, 0, utc),
			want:  time.Date(2026, 11, 15, 6, 0, 0, 0, utc),
		},
		{
			name:  "stepped_range_hours",
			expr:  "0 9-17/2 * * *",
			tz:    "UTC",
			after: time.Date(2026, 11, 24, 9, 30, 0, 0, utc),
			want:  time.Date(2026, 11, 24, 11, 0, 0, 0, utc),
		},
		{
			name:  "sunday_as_7",
			expr:  "0 8 * * 7",
			tz:    "UTC",
			after: time.Date(2026, 11, 28, 10, 0, 0, 0, utc), // Saturday
			want:  time.Date(2026, 11, 29, 8, 0, 0, 0, utc),  // Sunday
		},
		{
			name:  "vixie_dom_and_dow_union",
			expr:  "0 9 15 * 1",
			tz:    "UTC",
			after: time.Date(2026, 11, 14, 10, 0, 0, 0, utc), // Saturday Nov 14 -> matches Sunday Nov 15 (dom) before Monday Nov 16 (dow)
			want:  time.Date(2026, 11, 15, 9, 0, 0, 0, utc),
		},
		{
			// Review Focus #3: nonexistent 02:30 wall time on 2027-03-14 America/New_York DST spring-forward
			name:  "review_focus_3_dst_spring_forward_skips_nonexistent_wall_time",
			expr:  "30 2 * * *",
			tz:    "America/New_York",
			after: time.Date(2027, 3, 14, 1, 55, 0, 0, ny),
			want:  time.Date(2027, 3, 15, 2, 30, 0, 0, ny),
		},
		{
			name:  "leap_day_feb_29",
			expr:  "0 0 29 2 *",
			tz:    "UTC",
			after: time.Date(2027, 1, 1, 0, 0, 0, 0, utc),
			want:  time.Date(2028, 2, 29, 0, 0, 0, 0, utc),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := jobs.ValidateCronExpr(tc.expr); err != nil {
				t.Fatalf("ValidateCronExpr(%q) unexpected error: %v", tc.expr, err)
			}
			got, err := jobs.NextCronTime(tc.expr, tc.tz, tc.after)
			if err != nil {
				t.Fatalf("NextCronTime(%q, %q, %v) unexpected error: %v", tc.expr, tc.tz, tc.after, err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("NextCronTime(%q, %q, %v) = %v, want %v", tc.expr, tc.tz, tc.after, got, tc.want)
			}
			if tc.tz == "America/New_York" {
				if got.Hour() != 2 || got.Minute() != 30 {
					t.Fatalf("expected 02:30 local wall time, got %v", got)
				}
				zoneName, offset := got.Zone()
				if zoneName != "EDT" || offset != -4*3600 {
					t.Fatalf("expected EDT (-0400), got %s (%d)", zoneName, offset)
				}
			}
		})
	}

	invalidExprs := []string{
		"",
		"* * * *",
		"* * * * * *",
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 13 *",
		"* * * * 8",
		"*/0 * * * *",
		"5-2 * * * *",
		"0 0 31 2 *",
		"0 0 30 2 *",
		"0 0 31 4 *",
		"0 0 31 4,6,9,11 *",
		"abc * * * *",
	}
	for _, expr := range invalidExprs {
		if err := jobs.ValidateCronExpr(expr); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("ValidateCronExpr(%q) err = %v, want domain.ErrValidation", expr, err)
		}
	}

	if _, err := jobs.NextCronTime("0 3 * * *", "Not/A_Real_Zone", time.Now()); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("NextCronTime with invalid timezone err = %v, want domain.ErrValidation", err)
	}
}

func TestJobs_ConcurrentClaimAndWatchdog(t *testing.T) {
	ctx := context.Background()
	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp failed: %v", err)
	}

	// Open two independent SQLite WAL handles on the same temp file
	// (simulating quasarank web + quasarank mcp --stdio).
	db1, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite.OpenDB #1: %v", err)
	}
	t.Cleanup(func() { _ = db1.Close() })

	db2, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite.OpenDB #2: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	var errMu sync.Mutex
	var storeErrs []string
	recordErr := func(handle string) func(op string, err error) {
		return func(op string, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			errMu.Lock()
			storeErrs = append(storeErrs, fmt.Sprintf("%s.%s: %v", handle, op, err))
			errMu.Unlock()
		}
	}

	store1 := &busySpyStore{Store: sqlite.NewJobsStore(db1), onErr: recordErr("db1")}
	store2 := &busySpyStore{Store: sqlite.NewJobsStore(db2), onErr: recordErr("db2")}

	const totalJobs = 12
	jobType := "sqlite_concurrent_" + uuid.NewString()[:8]

	var counts sync.Map
	var completedCount atomic.Int32
	allDone := make(chan struct{})

	handler := funcHandler{
		jobType: jobType,
		fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
			j := exec.Job()
			val, _ := counts.LoadOrStore(j.ID, new(atomic.Int32))
			val.(*atomic.Int32).Add(1)
			if err := exec.SaveCheckpoint(ctx, map[string]any{"job": j.ID.String(), "step": 1}); err != nil {
				return jobs.Outcome{}, err
			}
			if err := exec.PublishProgress(ctx, jobs.ProgressUpdate{
				Phase:     "run",
				Completed: 1,
				Total:     1,
			}); err != nil {
				return jobs.Outcome{}, err
			}
			time.Sleep(15 * time.Millisecond)
			if completedCount.Add(1) == totalJobs {
				close(allDone)
			}
			return jobs.Outcome{
				Status:  jobs.StatusCompleted,
				Summary: json.RawMessage(`{"ok":true}`),
			}, nil
		},
	}

	eng1 := jobs.NewEngine(store1, nil, jobs.EngineConfig{
		Concurrency:          4,
		PollInterval:         15 * time.Millisecond,
		WatchdogInterval:     10 * time.Minute,
		ScheduleTickInterval: 10 * time.Minute,
		LeaseOwner:           "sqlite-web-" + uuid.NewString()[:8],
	})
	eng2 := jobs.NewEngine(store2, nil, jobs.EngineConfig{
		Concurrency:          4,
		PollInterval:         15 * time.Millisecond,
		WatchdogInterval:     10 * time.Minute,
		ScheduleTickInterval: 10 * time.Minute,
		LeaseOwner:           "sqlite-mcp-" + uuid.NewString()[:8],
	})
	if err := eng1.Register(handler); err != nil {
		t.Fatalf("eng1.Register: %v", err)
	}
	if err := eng2.Register(handler); err != nil {
		t.Fatalf("eng2.Register: %v", err)
	}

	jobIDs := make([]uuid.UUID, 0, totalJobs)
	for i := 0; i < totalJobs; i++ {
		targetEng := eng1
		if i%2 == 1 {
			targetEng = eng2
		}
		j, err := targetEng.Enqueue(ctx, jobs.EnqueueRequest{
			JobType: jobType,
			Payload: json.RawMessage(fmt.Sprintf(`{"index":%d}`, i)),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		jobIDs = append(jobIDs, j.ID)
	}

	if err := eng1.Start(ctx); err != nil {
		t.Fatalf("eng1.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng1.Shutdown(context.Background()) })

	if err := eng2.Start(ctx); err != nil {
		t.Fatalf("eng2.Start: %v", err)
	}
	t.Cleanup(func() { _ = eng2.Shutdown(context.Background()) })

	select {
	case <-allDone:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for %d jobs to execute (got %d)", totalJobs, completedCount.Load())
	}

	repo := jobs.NewRepository(store1)
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range jobIDs {
		for {
			j, _, err := repo.GetJobWithSteps(ctx, id)
			if err != nil {
				t.Fatalf("GetJobWithSteps(%s): %v", id, err)
			}
			if j.Status == jobs.StatusCompleted {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("job %s remained in status %q", id, j.Status)
			}
			time.Sleep(15 * time.Millisecond)
		}

		val, ok := counts.Load(id)
		if !ok {
			t.Fatalf("job %s was never executed", id)
		}
		if got := val.(*atomic.Int32).Load(); got != 1 {
			t.Fatalf("job %s executed %d times, want exactly 1", id, got)
		}
	}

	if err := eng1.Shutdown(context.Background()); err != nil {
		t.Fatalf("eng1.Shutdown: %v", err)
	}
	if err := eng2.Shutdown(context.Background()); err != nil {
		t.Fatalf("eng2.Shutdown: %v", err)
	}

	// Verify cross-process watchdog try-lock contention across db1 and db2.
	staleJob, err := eng1.Enqueue(ctx, jobs.EnqueueRequest{
		JobType:     "sqlite_wd_" + uuid.NewString()[:8],
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("Enqueue stale job: %v", err)
	}
	now := time.Now().UTC()
	if _, err := db1.WriteDB().ExecContext(ctx, `
		UPDATE jobs
		SET status = 'running',
		    lease_owner = 'crashed-peer',
		    lease_expires_at = ?,
		    attempt_count = 1,
		    started_at = ?,
		    updated_at = ?
		WHERE id = ?
	`, sqlite.FormatTime(now.Add(-10*time.Second)), sqlite.FormatTime(now.Add(-2*time.Minute)), sqlite.FormatTime(now), staleJob.ID.String()); err != nil {
		t.Fatalf("seed stale job: %v", err)
	}

	// Handle #1 holds the cross-process watchdog lease row; Handle #2 must get LockAcquired: false.
	claims1 := sqlite.NewClaimStore(db1)
	wdTok, acquired, err := claims1.Claim(ctx, "system:jobs:watchdog", nil, 30*time.Second)
	if err != nil || !acquired {
		t.Fatalf("db1 hold watchdog lock: acquired=%v err=%v", acquired, err)
	}

	contendRep, err := eng2.RunWatchdogOnce(ctx)
	if err != nil {
		t.Fatalf("contending RunWatchdogOnce returned error: %v", err)
	}
	if contendRep.LockAcquired || contendRep.Reclaimed != 0 {
		t.Fatalf("expected contending watchdog to observe LockAcquired=false Reclaimed=0, got %+v", contendRep)
	}

	// Release lock on Handle #1; Handle #2 now acquires and reclaims the stale job.
	if err := claims1.Release(ctx, "system:jobs:watchdog", wdTok); err != nil {
		t.Fatalf("release watchdog lock: %v", err)
	}

	winRep, err := eng2.RunWatchdogOnce(ctx)
	if err != nil {
		t.Fatalf("winning RunWatchdogOnce returned error: %v", err)
	}
	if !winRep.LockAcquired || winRep.Reclaimed != 1 || winRep.Requeued != 1 {
		t.Fatalf("expected winning watchdog report LockAcquired=true Reclaimed=1 Requeued=1, got %+v", winRep)
	}

	reclaimed, err := repo.GetJob(ctx, staleJob.ID)
	if err != nil {
		t.Fatalf("GetJob(%s): %v", staleJob.ID, err)
	}
	if reclaimed.Status != jobs.StatusQueued || reclaimed.LeaseOwner != nil || reclaimed.LeaseExpiresAt != nil {
		t.Fatalf("unexpected reclaimed job state: %+v", reclaimed)
	}

	// Verify watchdog lock row was released on exit.
	var remainingLocks int
	if err := db1.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM data_refresh_claims WHERE claim_key = 'system:jobs:watchdog'`).Scan(&remainingLocks); err != nil {
		t.Fatalf("count watchdog lock rows: %v", err)
	}
	if remainingLocks != 0 {
		t.Fatalf("expected watchdog lock row cleaned up on exit, found %d", remainingLocks)
	}

	// Verify expired peer watchdog lock row is stolen and cleaned up cleanly.
	expiredTs := sqlite.FormatTime(time.Now().UTC().Add(-5 * time.Second))
	if _, err := db1.WriteDB().ExecContext(ctx, `
		INSERT INTO data_refresh_claims (claim_key, project_id, fence_token, next_attempt_at, created_at, updated_at)
		VALUES ('system:jobs:watchdog', NULL, ?, ?, ?, ?)
	`, uuid.New().String(), expiredTs, expiredTs, expiredTs); err != nil {
		t.Fatalf("seed expired peer watchdog lock: %v", err)
	}
	stealRep, err := eng2.RunWatchdogOnce(ctx)
	if err != nil {
		t.Fatalf("steal expired watchdog lock: %v", err)
	}
	if !stealRep.LockAcquired {
		t.Fatalf("expected RunWatchdogOnce to steal expired peer lock, got %+v", stealRep)
	}
	if err := db1.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM data_refresh_claims WHERE claim_key = 'system:jobs:watchdog'`).Scan(&remainingLocks); err != nil {
		t.Fatalf("count watchdog lock rows after steal: %v", err)
	}
	if remainingLocks != 0 {
		t.Fatalf("expected stolen watchdog lock row cleaned up on exit, found %d", remainingLocks)
	}

	// Verify cross-process scheduler try-lock contention across db1 and db2.
	schedTok, acquired, err := claims1.Claim(ctx, "system:jobs:scheduler", nil, 30*time.Second)
	if err != nil || !acquired {
		t.Fatalf("db1 hold scheduler lock: acquired=%v err=%v", acquired, err)
	}
	schedContend, err := eng2.RunSchedulerTickOnce(ctx)
	if err != nil {
		t.Fatalf("contending RunSchedulerTickOnce returned error: %v", err)
	}
	if schedContend.LockAcquired {
		t.Fatalf("expected contending scheduler tick to observe LockAcquired=false, got %+v", schedContend)
	}
	if err := claims1.Release(ctx, "system:jobs:scheduler", schedTok); err != nil {
		t.Fatalf("release scheduler lock: %v", err)
	}
	schedWin, err := eng2.RunSchedulerTickOnce(ctx)
	if err != nil {
		t.Fatalf("winning RunSchedulerTickOnce returned error: %v", err)
	}
	if !schedWin.LockAcquired {
		t.Fatalf("expected winning scheduler tick LockAcquired=true, got %+v", schedWin)
	}

	errMu.Lock()
	errs := append([]string(nil), storeErrs...)
	errMu.Unlock()
	if len(errs) > 0 {
		t.Fatalf("expected zero SQLITE_BUSY/store errors during concurrent multi-handle execution, got: %v", errs)
	}
}

func TestEngine_GateG3_ConcurrentMultiEngineSkipLocked(t *testing.T) {
	forEachJobsBackend(t, 10, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()

		jobType := "g3_test_" + uuid.NewString()[:8]
		const totalJobs = 20

		var counts sync.Map
		var completedCount atomic.Int32
		allDone := make(chan struct{})

		handler := funcHandler{
			jobType: jobType,
			fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
				j := exec.Job()
				val, _ := counts.LoadOrStore(j.ID, new(atomic.Int32))
				val.(*atomic.Int32).Add(1)
				time.Sleep(15 * time.Millisecond)
				if completedCount.Add(1) == totalJobs {
					close(allDone)
				}
				return jobs.Outcome{
					Status:  jobs.StatusCompleted,
					Summary: json.RawMessage(`{"ok":true}`),
				}, nil
			},
		}

		eng1 := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
			Concurrency:          8,
			PollInterval:         20 * time.Millisecond,
			WatchdogInterval:     10 * time.Minute,
			ScheduleTickInterval: 10 * time.Minute,
			LeaseOwner:           "g3-eng-1-" + uuid.NewString()[:8],
		})
		eng2 := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
			Concurrency:          8,
			PollInterval:         20 * time.Millisecond,
			WatchdogInterval:     10 * time.Minute,
			ScheduleTickInterval: 10 * time.Minute,
			LeaseOwner:           "g3-eng-2-" + uuid.NewString()[:8],
		})
		if err := eng1.Register(handler); err != nil {
			t.Fatalf("eng1.Register: %v", err)
		}
		if err := eng2.Register(handler); err != nil {
			t.Fatalf("eng2.Register: %v", err)
		}

		jobIDs := make([]uuid.UUID, 0, totalJobs)
		for i := 0; i < totalJobs; i++ {
			j, err := eng1.Enqueue(ctx, jobs.EnqueueRequest{
				JobType: jobType,
				Payload: json.RawMessage(fmt.Sprintf(`{"index":%d}`, i)),
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			jobIDs = append(jobIDs, j.ID)
		}
		b.cleanupJobs(t, jobIDs...)

		if err := eng1.Start(ctx); err != nil {
			t.Fatalf("eng1.Start: %v", err)
		}
		t.Cleanup(func() {
			_ = eng1.Shutdown(context.Background())
		})

		if err := eng2.Start(ctx); err != nil {
			t.Fatalf("eng2.Start: %v", err)
		}
		t.Cleanup(func() {
			_ = eng2.Shutdown(context.Background())
		})

		select {
		case <-allDone:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %d jobs to execute (got %d)", totalJobs, completedCount.Load())
		}

		repo := jobs.NewRepository(b.store)
		deadline := time.Now().Add(5 * time.Second)
		for _, id := range jobIDs {
			for {
				j, _, err := repo.GetJobWithSteps(ctx, id)
				if err != nil {
					t.Fatalf("GetJobWithSteps(%s): %v", id, err)
				}
				if j.Status == jobs.StatusCompleted {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("job %s remained in status %q", id, j.Status)
				}
				time.Sleep(15 * time.Millisecond)
			}

			val, ok := counts.Load(id)
			if !ok {
				t.Fatalf("job %s was never executed", id)
			}
			if got := val.(*atomic.Int32).Load(); got != 1 {
				t.Fatalf("job %s executed %d times, want exactly 1", id, got)
			}
		}
	})
}

func TestEngine_GateG4_SleepResumeCheckpointAndPaidStepFailClosed(t *testing.T) {
	forEachJobsBackend(t, 8, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		t.Run("sleep_resume_checkpoint_and_paid_replay", func(t *testing.T) {
			jobType := "g4a_test_" + uuid.NewString()[:8]
			var paidCalls atomic.Int32
			var sawReplayed atomic.Bool
			var sawCursor1 atomic.Bool
			sleptCh := make(chan struct{}, 1)
			completedCh := make(chan struct{}, 1)

			makeHandler := func() jobs.Handler {
				return funcHandler{
					jobType: jobType,
					fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
						// Verify paid_submission with MaxRetries > 0 is rejected.
						if _, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
							Key:        "invalid-paid",
							Kind:       jobs.StepKindPaidSubmission,
							MaxRetries: 1,
						}, func(context.Context) (json.RawMessage, error) {
							return json.RawMessage(`{}`), nil
						}); !errors.Is(err, domain.ErrValidation) {
							return jobs.Outcome{}, fmt.Errorf("expected ErrValidation for paid_submission max_retries=1, got %v", err)
						}

						stepRes, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
							Key:        "submit-paid-task",
							Kind:       jobs.StepKindPaidSubmission,
							MaxRetries: 0,
						}, func(ctx context.Context) (json.RawMessage, error) {
							paidCalls.Add(1)
							return json.RawMessage(`{"receipt":"rcpt-42"}`), nil
						})
						if err != nil {
							return jobs.Outcome{}, err
						}

						var ckpt struct {
							Cursor int `json:"cursor"`
						}
						_ = json.Unmarshal(exec.Job().CheckpointJSON, &ckpt)

						if ckpt.Cursor == 0 {
							if stepRes.Replayed {
								return jobs.Outcome{}, errors.New("expected initial paid step not to be replayed")
							}
							if err := exec.SaveCheckpoint(ctx, map[string]int{"cursor": 1}); err != nil {
								return jobs.Outcome{}, err
							}
							pollAt := time.Now().UTC().Add(150 * time.Millisecond)
							select {
							case sleptCh <- struct{}{}:
							default:
							}
							return jobs.Outcome{
								Status:     jobs.StatusSleeping,
								NextPollAt: &pollAt,
							}, nil
						}

						if ckpt.Cursor == 1 {
							sawCursor1.Store(true)
						}
						if stepRes.Replayed {
							sawReplayed.Store(true)
						}
						if string(stepRes.Output) != `{"receipt":"rcpt-42"}` {
							// Normalize JSON whitespace compare via map if needed.
							var m map[string]string
							if err := json.Unmarshal(stepRes.Output, &m); err != nil || m["receipt"] != "rcpt-42" {
								return jobs.Outcome{}, fmt.Errorf("unexpected replayed output: %s", string(stepRes.Output))
							}
						}

						if err := exec.EnterFinalizing(ctx); err != nil {
							return jobs.Outcome{}, err
						}
						select {
						case completedCh <- struct{}{}:
						default:
						}
						return jobs.Outcome{
							Status:  jobs.StatusCompleted,
							Summary: json.RawMessage(`{"done":true}`),
						}, nil
					},
				}
			}

			eng1 := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				Concurrency:          2,
				PollInterval:         20 * time.Millisecond,
				WatchdogInterval:     10 * time.Minute,
				ScheduleTickInterval: 10 * time.Minute,
				LeaseOwner:           "g4a-eng-1-" + uuid.NewString()[:8],
			})
			if err := eng1.Register(makeHandler()); err != nil {
				t.Fatalf("eng1.Register: %v", err)
			}

			job, err := eng1.Enqueue(ctx, jobs.EnqueueRequest{JobType: jobType})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			if err := eng1.Start(ctx); err != nil {
				t.Fatalf("eng1.Start: %v", err)
			}

			select {
			case <-sleptCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Engine #1 to reach sleep")
			}

			// Wait until DB status reflects sleeping before shutting down Engine #1.
			waitDeadline := time.Now().Add(3 * time.Second)
			for {
				cur, _, err := repo.GetJobWithSteps(ctx, job.ID)
				if err != nil {
					t.Fatalf("GetJobWithSteps: %v", err)
				}
				if cur.Status == jobs.StatusSleeping {
					break
				}
				if time.Now().After(waitDeadline) {
					t.Fatalf("job did not enter sleeping status (status=%s)", cur.Status)
				}
				time.Sleep(10 * time.Millisecond)
			}

			if err := eng1.Shutdown(context.Background()); err != nil {
				t.Fatalf("eng1.Shutdown: %v", err)
			}

			eng2 := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				Concurrency:          2,
				PollInterval:         20 * time.Millisecond,
				WatchdogInterval:     10 * time.Minute,
				ScheduleTickInterval: 10 * time.Minute,
				LeaseOwner:           "g4a-eng-2-" + uuid.NewString()[:8],
			})
			if err := eng2.Register(makeHandler()); err != nil {
				t.Fatalf("eng2.Register: %v", err)
			}
			if err := eng2.Start(ctx); err != nil {
				t.Fatalf("eng2.Start: %v", err)
			}
			t.Cleanup(func() {
				_ = eng2.Shutdown(context.Background())
			})

			select {
			case <-completedCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Engine #2 to resume and complete job")
			}

			finalDeadline := time.Now().Add(3 * time.Second)
			var finalJob jobs.Job
			var steps []jobs.JobStep
			for {
				finalJob, steps, err = repo.GetJobWithSteps(ctx, job.ID)
				if err != nil {
					t.Fatalf("GetJobWithSteps: %v", err)
				}
				if finalJob.Status == jobs.StatusCompleted {
					break
				}
				if time.Now().After(finalDeadline) {
					t.Fatalf("job did not reach completed status (status=%s)", finalJob.Status)
				}
				time.Sleep(15 * time.Millisecond)
			}

			if paidCalls.Load() != 1 {
				t.Fatalf("paidFn invoked %d times, want exactly 1", paidCalls.Load())
			}
			if !sawCursor1.Load() {
				t.Fatal("Engine #2 did not read checkpoint cursor == 1")
			}
			if !sawReplayed.Load() {
				t.Fatal("Engine #2 did not receive StepResult{Replayed: true}")
			}
			if finalJob.AttemptCount != 1 {
				t.Fatalf("final AttemptCount = %d, want 1", finalJob.AttemptCount)
			}
			if len(steps) != 1 || steps[0].Status != "completed" || steps[0].StepKind != jobs.StepKindPaidSubmission {
				t.Fatalf("unexpected job_steps rows: %+v", steps)
			}
		})

		t.Run("mid_flight_running_paid_step_fails_closed", func(t *testing.T) {
			jobType := "g4b_test_" + uuid.NewString()[:8]
			var paidCalls atomic.Int32
			var gotStepErr error
			recorder := &memoryEventRecorder{}

			eng := jobs.NewEngine(b.store, recorder, jobs.EngineConfig{
				Concurrency: 1,
				LeaseOwner:  "g4b-eng-" + uuid.NewString()[:8],
			})
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					_, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
						Key:        "paid-submit-1",
						Kind:       jobs.StepKindPaidSubmission,
						MaxRetries: 0,
					}, func(ctx context.Context) (json.RawMessage, error) {
						paidCalls.Add(1)
						return json.RawMessage(`{"charged":true}`), nil
					})
					gotStepErr = err
					if err != nil {
						return jobs.Outcome{}, err
					}
					return jobs.Outcome{Status: jobs.StatusCompleted}, nil
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
				JobType:     jobType,
				MaxAttempts: 3,
			})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			// Simulate a mid-flight crash that left a paid_submission step in status = 'running'.
			if err := b.seedRunningPaidStep(ctx, job.ID, "paid-submit-1"); err != nil {
				t.Fatalf("seed running paid_submission step: %v", err)
			}

			drained, err := eng.DrainOnce(ctx, 1)
			if err != nil {
				t.Fatalf("DrainOnce: %v", err)
			}
			if drained != 1 {
				t.Fatalf("DrainOnce drained %d jobs, want 1", drained)
			}

			if !errors.Is(gotStepErr, domain.ErrPaidStepUncertain) {
				t.Fatalf("RecordIdempotentStep err = %v, want domain.ErrPaidStepUncertain", gotStepErr)
			}
			if paidCalls.Load() != 0 {
				t.Fatalf("paidFn invoked %d times, want 0", paidCalls.Load())
			}

			finalJob, _, err := repo.GetJobWithSteps(ctx, job.ID)
			if err != nil {
				t.Fatalf("GetJobWithSteps: %v", err)
			}
			if finalJob.Status != jobs.StatusFailed {
				t.Fatalf("final status = %q, want %q", finalJob.Status, jobs.StatusFailed)
			}
			if finalJob.ErrorCode == nil || *finalJob.ErrorCode != "PAID_STEP_UNCERTAIN" {
				t.Fatalf("final error_code = %v, want PAID_STEP_UNCERTAIN", finalJob.ErrorCode)
			}
			if finalJob.FinishedAt == nil {
				t.Fatal("expected finished_at to be set on failed job")
			}
		})
	})
}

func TestEngine_GateG5_AdvisoryLockedWatchdogAndGracefulShutdown(t *testing.T) {
	forEachJobsBackend(t, 8, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		t.Run("advisory_locked_watchdog_reclaims_stale_lease_once", func(t *testing.T) {
			jobType := "g5a_test_" + uuid.NewString()[:8]
			recorder := &memoryEventRecorder{}

			eng1 := jobs.NewEngine(b.store, recorder, jobs.EngineConfig{
				LeaseOwner: "g5a-watchdog-1-" + uuid.NewString()[:8],
			})
			eng2 := jobs.NewEngine(b.store, recorder, jobs.EngineConfig{
				LeaseOwner: "g5a-watchdog-2-" + uuid.NewString()[:8],
			})

			job, err := eng1.Enqueue(ctx, jobs.EnqueueRequest{
				JobType:     jobType,
				MaxAttempts: 3,
			})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			// Put job into running state with expired lease_expires_at = NOW() - 5s.
			if err := b.seedStaleJob(ctx, job.ID, jobs.StatusRunning, "dead-worker", 5*time.Second, 1, nil); err != nil {
				t.Fatalf("seed stale running job: %v", err)
			}

			winRep, loseRep := b.runWatchdogContentionCheck(t, ctx, job.ID, eng1, eng2)

			acquiredCount := 0
			if winRep.LockAcquired {
				acquiredCount++
			}
			if loseRep.LockAcquired {
				acquiredCount++
			}
			if acquiredCount != 1 {
				t.Fatalf("expected exactly 1 caller to acquire watchdog lock, got win=%+v lose=%+v", winRep, loseRep)
			}
			if !winRep.LockAcquired || winRep.Reclaimed < 1 || winRep.Requeued < 1 {
				t.Fatalf("unexpected winning watchdog report: %+v", winRep)
			}
			if loseRep.LockAcquired || loseRep.Reclaimed != 0 {
				t.Fatalf("unexpected losing watchdog report: %+v", loseRep)
			}

			reclaimed, _, err := repo.GetJobWithSteps(ctx, job.ID)
			if err != nil {
				t.Fatalf("GetJobWithSteps: %v", err)
			}
			if reclaimed.Status != jobs.StatusQueued {
				t.Fatalf("reclaimed job status = %q, want %q", reclaimed.Status, jobs.StatusQueued)
			}
			if reclaimed.LeaseOwner != nil || reclaimed.LeaseExpiresAt != nil {
				t.Fatalf("expected nil lease fields after reclaim, got owner=%v expires=%v", reclaimed.LeaseOwner, reclaimed.LeaseExpiresAt)
			}

			// Verify job.updated event emitted for the reclaimed job.
			foundUpdated := false
			for _, ev := range recorder.Snapshot() {
				if ev.Event == jobs.EventJobUpdated && ev.Payload.JobID == job.ID && ev.Payload.Status == jobs.StatusQueued {
					foundUpdated = true
					break
				}
			}
			if !foundUpdated {
				t.Fatalf("expected job.updated SSE event for reclaimed job %s, got events: %+v", job.ID, recorder.Snapshot())
			}
		})

		t.Run("graceful_shutdown_releases_lease_immediately", func(t *testing.T) {
			jobType := "g5b_test_" + uuid.NewString()[:8]
			startedCh := make(chan struct{}, 1)

			eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				Concurrency:          2,
				LeaseTTL:             jobs.DefaultLeaseTTL, // 60s
				PollInterval:         20 * time.Millisecond,
				WatchdogInterval:     10 * time.Minute,
				ScheduleTickInterval: 10 * time.Minute,
				LeaseOwner:           "g5b-eng-" + uuid.NewString()[:8],
			})
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					select {
					case startedCh <- struct{}{}:
					default:
					}
					<-ctx.Done()
					return jobs.Outcome{}, ctx.Err()
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{JobType: jobType})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			if err := eng.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}

			select {
			case <-startedCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for blocking handler to start")
			}

			shutdownStart := time.Now()
			if err := eng.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			elapsed := time.Since(shutdownStart)
			if elapsed >= time.Second {
				t.Fatalf("Shutdown took %v, expected < 1s", elapsed)
			}

			released, _, err := repo.GetJobWithSteps(ctx, job.ID)
			if err != nil {
				t.Fatalf("GetJobWithSteps: %v", err)
			}
			if released.Status != jobs.StatusQueued {
				t.Fatalf("released job status = %q, want %q", released.Status, jobs.StatusQueued)
			}
			if released.LeaseOwner != nil || released.LeaseExpiresAt != nil {
				t.Fatalf("expected lease_owner and lease_expires_at to be NULL, got owner=%v expires=%v", released.LeaseOwner, released.LeaseExpiresAt)
			}
			if released.AttemptCount != 0 {
				t.Fatalf("released job AttemptCount = %d, want 0", released.AttemptCount)
			}
		})
	})
}

func TestEngine_GateG6_SchedulerMisfireCoalescingAndInFlightSkip(t *testing.T) {
	forEachJobsBackend(t, 8, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		now := time.Now().UTC().Truncate(time.Second)

		// Ensure system_daily_maintenance is strictly in the future for this test run and restore if modified.
		if _, sysOrigNextRun, ok, err := b.findSystemMaintenanceSchedule(ctx); err == nil && ok {
			if !sysOrigNextRun.After(now.Add(time.Minute)) {
				_ = b.setSystemScheduleNextRunAt(ctx, now.Add(24*time.Hour))
				t.Cleanup(func() {
					cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = b.setSystemScheduleNextRunAt(cctx, sysOrigNextRun)
				})
			}
		}

		// Create a dedicated test project to own our test schedules (cleanly cascaded on cleanup).
		projectID := uuid.New()
		if err := b.insertProject(ctx, projectID, "GateG6-"+projectID.String()[:8]); err != nil {
			t.Fatalf("insert test project: %v", err)
		}
		b.cleanupProjects(t, projectID)

		past5h10m := now.Add(-5*time.Hour - 10*time.Minute)
		intervalSec := 3600
		cronExpr := "0 * * * *"

		schedInterval, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:       &projectID,
			Name:            "g6-interval-" + uuid.NewString()[:8],
			JobType:         "g6_interval_job",
			ScheduleKind:    jobs.ScheduleKindInterval,
			IntervalSeconds: &intervalSec,
			Timezone:        "UTC",
			MisfirePolicy:   jobs.MisfirePolicyCoalesceOne,
			NextRunAt:       &past5h10m,
		})
		if err != nil {
			t.Fatalf("CreateSchedule(interval): %v", err)
		}
		schedCron, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:     &projectID,
			Name:          "g6-cron-" + uuid.NewString()[:8],
			JobType:       "g6_cron_job",
			ScheduleKind:  jobs.ScheduleKindCron,
			CronExpr:      &cronExpr,
			Timezone:      "UTC",
			MisfirePolicy: jobs.MisfirePolicyCoalesceOne,
			NextRunAt:     &past5h10m,
		})
		if err != nil {
			t.Fatalf("CreateSchedule(cron): %v", err)
		}
		b.cleanupSchedules(t, schedInterval.ID, schedCron.ID)

		eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
			Clock: func() time.Time { return now },
		})

		// Tick 1: both missed 5h10m ago -> coalesce_one enqueues exactly 1 job per schedule (Enqueued == 2).
		rep1, err := eng.RunSchedulerTickOnce(ctx)
		if err != nil {
			t.Fatalf("RunSchedulerTickOnce #1: %v", err)
		}
		if !rep1.LockAcquired {
			t.Fatal("expected LockAcquired == true on tick #1")
		}
		if rep1.Enqueued != 2 || rep1.Skipped != 0 {
			t.Fatalf("tick #1 report = %+v, want Enqueued=2 Skipped=0", rep1)
		}

		gotInterval, err := repo.GetSchedule(ctx, schedInterval.ID)
		if err != nil {
			t.Fatalf("GetSchedule(interval): %v", err)
		}
		gotCron, err := repo.GetSchedule(ctx, schedCron.ID)
		if err != nil {
			t.Fatalf("GetSchedule(cron): %v", err)
		}
		if !gotInterval.NextRunAt.After(now) {
			t.Fatalf("interval next_run_at = %v, want strictly after %v", gotInterval.NextRunAt, now)
		}
		if !gotCron.NextRunAt.After(now) {
			t.Fatalf("cron next_run_at = %v, want strictly after %v", gotCron.NextRunAt, now)
		}
		if gotInterval.LastJobID == nil || gotCron.LastJobID == nil {
			t.Fatalf("expected last_job_id populated on both schedules, got interval=%v cron=%v", gotInterval.LastJobID, gotCron.LastJobID)
		}

		// Tick 2 immediately -> 0 jobs enqueued.
		rep2, err := eng.RunSchedulerTickOnce(ctx)
		if err != nil {
			t.Fatalf("RunSchedulerTickOnce #2: %v", err)
		}
		if rep2.Enqueued != 0 {
			t.Fatalf("tick #2 Enqueued = %d, want 0", rep2.Enqueued)
		}

		// Rewind both schedules to now - 2h while their first jobs are still queued (in-flight).
		past2h := now.Add(-2 * time.Hour)
		if err := b.rewindSchedules(ctx, []uuid.UUID{schedInterval.ID, schedCron.ID}, past2h); err != nil {
			t.Fatalf("rewind schedules: %v", err)
		}

		rep3, err := eng.RunSchedulerTickOnce(ctx)
		if err != nil {
			t.Fatalf("RunSchedulerTickOnce #3: %v", err)
		}
		if rep3.Enqueued != 0 || rep3.Skipped != 2 {
			t.Fatalf("tick #3 report = %+v, want Enqueued=0 Skipped=2", rep3)
		}

		gotInterval, _ = repo.GetSchedule(ctx, schedInterval.ID)
		gotCron, _ = repo.GetSchedule(ctx, schedCron.ID)
		if gotInterval.LastSkipReason == nil || *gotInterval.LastSkipReason != "active_job_in_flight" {
			t.Fatalf("interval last_skip_reason = %v, want active_job_in_flight", gotInterval.LastSkipReason)
		}
		if gotCron.LastSkipReason == nil || *gotCron.LastSkipReason != "active_job_in_flight" {
			t.Fatalf("cron last_skip_reason = %v, want active_job_in_flight", gotCron.LastSkipReason)
		}

		// Seed a misfire_policy = 'skip' schedule with next_run_at = now - 10m (> 5m grace).
		past10m := now.Add(-10 * time.Minute)
		schedSkip, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:       &projectID,
			Name:            "g6-skip-" + uuid.NewString()[:8],
			JobType:         "g6_skip_job",
			ScheduleKind:    jobs.ScheduleKindInterval,
			IntervalSeconds: &intervalSec,
			Timezone:        "UTC",
			MisfirePolicy:   jobs.MisfirePolicySkip,
			NextRunAt:       &past10m,
		})
		if err != nil {
			t.Fatalf("CreateSchedule(skip): %v", err)
		}
		b.cleanupSchedules(t, schedSkip.ID)

		rep4, err := eng.RunSchedulerTickOnce(ctx)
		if err != nil {
			t.Fatalf("RunSchedulerTickOnce #4: %v", err)
		}
		if rep4.Enqueued != 0 || rep4.Skipped != 1 {
			t.Fatalf("tick #4 report = %+v, want Enqueued=0 Skipped=1", rep4)
		}

		gotSkip, err := repo.GetSchedule(ctx, schedSkip.ID)
		if err != nil {
			t.Fatalf("GetSchedule(skip): %v", err)
		}
		if gotSkip.LastSkipReason == nil || *gotSkip.LastSkipReason != "misfire_skipped" {
			t.Fatalf("skip schedule last_skip_reason = %v, want misfire_skipped", gotSkip.LastSkipReason)
		}
		if !gotSkip.NextRunAt.After(now) {
			t.Fatalf("skip schedule next_run_at = %v, want > %v", gotSkip.NextRunAt, now)
		}
	})
}

func TestMaintenancePruneHandler(t *testing.T) {
	forEachJobsBackend(t, 6, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		// Set up an isolated filecache with 1 expired entry and 1 fresh entry.
		cacheDir := t.TempDir()
		now := time.Now().UTC()
		expiredStore := filecache.New(cacheDir, filecache.WithClock(func() time.Time {
			return now.Add(-2 * time.Hour)
		}))
		if err := expiredStore.Set("testns", "expired-key", 1, 30*time.Minute, map[string]string{"k": "old"}); err != nil {
			t.Fatalf("seed expired cache entry: %v", err)
		}
		liveStore := filecache.New(cacheDir, filecache.WithClock(func() time.Time {
			return now
		}))
		if err := liveStore.Set("testns", "fresh-key", 1, 2*time.Hour, map[string]string{"k": "new"}); err != nil {
			t.Fatalf("seed fresh cache entry: %v", err)
		}

		projectID := uuid.New()
		if err := b.insertProject(ctx, projectID, "MaintTest-"+projectID.String()[:8]); err != nil {
			t.Fatalf("insert project: %v", err)
		}
		b.cleanupProjects(t, projectID)

		freshLogID, freshClaimKey := b.prepareMaintenanceFixtures(t, ctx, projectID)

		eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
			LeaseOwner: "maint-eng-" + uuid.NewString()[:8],
		})
		if err := eng.Register(jobs.NewMaintenancePruneHandler(b.store, liveStore)); err != nil {
			t.Fatalf("Register maintenance handler: %v", err)
		}

		job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
			JobType: jobs.JobTypeMaintenancePrune,
		})
		if err != nil {
			t.Fatalf("Enqueue maintenance_prune: %v", err)
		}
		b.cleanupJobs(t, job.ID)

		drained, err := eng.DrainOnce(ctx, 1)
		if err != nil {
			t.Fatalf("DrainOnce: %v", err)
		}
		if drained != 1 {
			t.Fatalf("DrainOnce drained %d, want 1", drained)
		}

		doneJob, _, err := repo.GetJobWithSteps(ctx, job.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps: %v", err)
		}
		if doneJob.Status != jobs.StatusCompleted {
			t.Fatalf("maintenance job status = %q, want %q (err=%v)", doneJob.Status, jobs.StatusCompleted, doneJob.ErrorMessage)
		}

		var summary struct {
			CacheFilesRemoved  int `json:"cache_files_removed"`
			ResearchLogsPruned int `json:"research_logs_pruned"`
			ClaimsPruned       int `json:"claims_pruned"`
		}
		if err := json.Unmarshal(doneJob.ResultSummaryJSON, &summary); err != nil {
			t.Fatalf("unmarshal result_summary_json (%s): %v", string(doneJob.ResultSummaryJSON), err)
		}
		if summary.CacheFilesRemoved != 1 || summary.ResearchLogsPruned != 1 || summary.ClaimsPruned != 1 {
			t.Fatalf("maintenance summary = %+v, want {CacheFilesRemoved:1 ResearchLogsPruned:1 ClaimsPruned:1}", summary)
		}

		// Verify fresh entries survived.
		var freshVal map[string]string
		ok, err := liveStore.Get("testns", "fresh-key", 1, &freshVal)
		if err != nil || !ok {
			t.Fatalf("expected fresh cache entry to remain, ok=%v err=%v", ok, err)
		}
		remainingLogs, err := b.countResearchLogByID(ctx, freshLogID)
		if err != nil || remainingLogs != 1 {
			t.Fatalf("expected fresh research log to remain, count=%d err=%v", remainingLogs, err)
		}
		remainingClaims, err := b.countClaimByKey(ctx, freshClaimKey)
		if err != nil || remainingClaims != 1 {
			t.Fatalf("expected fresh claim to remain, count=%d err=%v", remainingClaims, err)
		}
	})
}

func TestRepositoryAndEngine_CRUDCancelRetryTriggerAndProgress(t *testing.T) {
	forEachJobsBackend(t, 6, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)
		recorder := &memoryEventRecorder{}

		// 1. DeleteSchedule must reject system_daily_maintenance with ErrConflict.
		sysID, _, ok, err := b.findSystemMaintenanceSchedule(ctx)
		if err != nil || !ok {
			t.Fatalf("find system_daily_maintenance: ok=%v err=%v", ok, err)
		}
		if err := repo.DeleteSchedule(ctx, sysID); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("DeleteSchedule(system_daily_maintenance) err = %v, want domain.ErrConflict", err)
		}

		// 2. Project-owned schedule CRUD + TriggerSchedule conflict guard.
		projectID := uuid.New()
		if err := b.insertProject(ctx, projectID, "RepoCRUD-"+projectID.String()[:8]); err != nil {
			t.Fatalf("insert project: %v", err)
		}
		b.cleanupProjects(t, projectID)

		intervalSec := 600
		sched, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:       &projectID,
			Name:            "crud-sched-" + uuid.NewString()[:8],
			JobType:         "crud_job_type",
			ScheduleKind:    jobs.ScheduleKindInterval,
			IntervalSeconds: &intervalSec,
			Timezone:        "UTC",
		})
		if err != nil {
			t.Fatalf("CreateSchedule: %v", err)
		}
		b.cleanupSchedules(t, sched.ID)

		updatedCron := "15 4 * * *"
		updatedKind := jobs.ScheduleKindCron
		updatedSched, err := repo.UpdateSchedule(ctx, sched.ID, jobs.UpdateScheduleInput{
			ScheduleKind: &updatedKind,
			CronExpr:     &updatedCron,
		})
		if err != nil {
			t.Fatalf("UpdateSchedule: %v", err)
		}
		if updatedSched.ScheduleKind != jobs.ScheduleKindCron || updatedSched.CronExpr == nil || *updatedSched.CronExpr != updatedCron || updatedSched.IntervalSeconds != nil {
			t.Fatalf("unexpected updated schedule: %+v", updatedSched)
		}

		listedScheds, err := repo.ListSchedules(ctx, jobs.ListSchedulesFilter{
			ProjectID: &projectID,
			Enabled:   ptr(true),
		})
		if err != nil {
			t.Fatalf("ListSchedules: %v", err)
		}
		if len(listedScheds) != 1 || listedScheds[0].ID != sched.ID {
			t.Fatalf("ListSchedules got %+v, want single schedule %s", listedScheds, sched.ID)
		}

		eng := jobs.NewEngine(b.store, recorder, jobs.EngineConfig{
			LeaseOwner: "crud-eng-" + uuid.NewString()[:8],
		})

		triggeredJob, err := eng.TriggerSchedule(ctx, sched.ID)
		if err != nil {
			t.Fatalf("TriggerSchedule #1: %v", err)
		}
		b.cleanupJobs(t, triggeredJob.ID)

		// Triggering again while job is active must return ErrConflict.
		if _, err := eng.TriggerSchedule(ctx, sched.ID); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("TriggerSchedule #2 err = %v, want domain.ErrConflict", err)
		}

		// ListJobs with filter + total count.
		listed, total, err := repo.ListJobs(ctx, jobs.ListJobsFilter{
			ProjectID: &projectID,
			JobType:   "crud_job_type",
			Status:    jobs.StatusQueued,
			Limit:     10,
		})
		if err != nil {
			t.Fatalf("ListJobs: %v", err)
		}
		if total != 1 || len(listed) != 1 || listed[0].ID != triggeredJob.ID {
			t.Fatalf("ListJobs got len=%d total=%d, want 1", len(listed), total)
		}

		// Cancel queued job -> immediate cancelled; second Cancel -> ErrConflict.
		cancelled, err := eng.Cancel(ctx, triggeredJob.ID)
		if err != nil {
			t.Fatalf("Cancel queued job: %v", err)
		}
		if cancelled.Status != jobs.StatusCancelled || cancelled.FinishedAt == nil {
			t.Fatalf("expected immediate cancelled status, got %+v", cancelled)
		}
		if _, err := eng.Cancel(ctx, triggeredJob.ID); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Cancel terminal job err = %v, want domain.ErrConflict", err)
		}

		// Retry cancelled job -> fresh queued clone; Retry queued job -> ErrConflict.
		retried, err := eng.Retry(ctx, triggeredJob.ID)
		if err != nil {
			t.Fatalf("Retry cancelled job: %v", err)
		}
		b.cleanupJobs(t, retried.ID)
		if retried.ID == triggeredJob.ID || retried.Status != jobs.StatusQueued || retried.AttemptCount != 0 {
			t.Fatalf("unexpected retried job: %+v", retried)
		}
		if _, err := eng.Retry(ctx, retried.ID); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Retry queued job err = %v, want domain.ErrConflict", err)
		}

		// Execute handler that publishes progress, fails once with a plain (unclassified) error,
		// which the engine retries by default, then succeeds on retry.
		var attempts atomic.Int32
		if err := eng.Register(funcHandler{
			jobType: "crud_job_type",
			fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
				n := attempts.Add(1)
				if err := exec.PublishProgress(ctx, jobs.ProgressUpdate{
					Phase:     "work",
					Completed: int(n),
					Total:     2,
					Message:   "step",
				}); err != nil {
					return jobs.Outcome{}, err
				}
				if n == 1 {
					return jobs.Outcome{}, errors.New("temporary hiccup")
				}
				return jobs.Outcome{
					Status:  jobs.StatusCompleted,
					Summary: json.RawMessage(`{"attempts":2}`),
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		if drained, err := eng.DrainOnce(ctx, 1); err != nil || drained != 1 {
			t.Fatalf("DrainOnce #1 drained=%d err=%v", drained, err)
		}
		afterFail, _, err := repo.GetJobWithSteps(ctx, retried.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps after retryable error: %v", err)
		}
		if afterFail.Status != jobs.StatusQueued || afterFail.AttemptCount != 1 || afterFail.NextPollAt == nil {
			t.Fatalf("expected a plain handler error to be retried by default (requeued with backoff), got %+v", afterFail)
		}

		// Make next_poll_at due now and drain again to complete.
		if err := b.makeRetryDue(ctx, retried.ID); err != nil {
			t.Fatalf("make retry due: %v", err)
		}
		if drained, err := eng.DrainOnce(ctx, 1); err != nil || drained != 1 {
			t.Fatalf("DrainOnce #2 drained=%d err=%v", drained, err)
		}
		afterDone, _, err := repo.GetJobWithSteps(ctx, retried.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps after completion: %v", err)
		}
		if afterDone.Status != jobs.StatusCompleted || afterDone.AttemptCount != 2 {
			t.Fatalf("expected completed at attempt 2, got %+v", afterDone)
		}

		// Verify job.progress and job.completed events were published.
		var sawProgress, sawCompleted bool
		for _, ev := range recorder.Snapshot() {
			if ev.Payload.JobID == retried.ID && ev.Event == jobs.EventJobProgress {
				sawProgress = true
			}
			if ev.Payload.JobID == retried.ID && ev.Event == jobs.EventJobCompleted && ev.Payload.Status == jobs.StatusCompleted {
				sawCompleted = true
			}
		}
		if !sawProgress || !sawCompleted {
			t.Fatalf("expected job.progress (%v) and job.completed (%v) events", sawProgress, sawCompleted)
		}

		// Delete project-owned schedule succeeds.
		if err := repo.DeleteSchedule(ctx, sched.ID); err != nil {
			t.Fatalf("DeleteSchedule(project schedule): %v", err)
		}
	})
}

func TestEngine_CooperativeCancelHeartbeatStepRetriesAndWatchdogTerminals(t *testing.T) {
	forEachJobsBackend(t, 8, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		t.Run("heartbeat_cooperative_cancel", func(t *testing.T) {
			jobType := "coop_cancel_" + uuid.NewString()[:8]
			started := make(chan struct{}, 1)
			recorder := &memoryEventRecorder{}

			eng := jobs.NewEngine(b.store, recorder, jobs.EngineConfig{
				Concurrency:          1,
				LeaseTTL:             5 * time.Second,
				HeartbeatInterval:    30 * time.Millisecond,
				PollInterval:         20 * time.Millisecond,
				WatchdogInterval:     10 * time.Minute,
				ScheduleTickInterval: 10 * time.Minute,
				LeaseOwner:           "coop-cancel-" + uuid.NewString()[:8],
			})
			var sawCancelBefore, sawCancelAfter atomic.Bool
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					if req, err := exec.IsCancelRequested(ctx); err == nil {
						sawCancelBefore.Store(req)
					}
					select {
					case started <- struct{}{}:
					default:
					}
					<-ctx.Done()
					if req, err := exec.IsCancelRequested(context.Background()); err == nil {
						sawCancelAfter.Store(req)
					}
					return jobs.Outcome{}, ctx.Err()
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{JobType: jobType})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			if err := eng.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() {
				_ = eng.Shutdown(context.Background())
			})

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for handler start")
			}

			// Request cooperative cancel while running.
			cancelReq, err := eng.Cancel(ctx, job.ID)
			if err != nil {
				t.Fatalf("Cancel running job: %v", err)
			}
			if cancelReq.CancelRequestedAt == nil || cancelReq.Status != jobs.StatusRunning {
				t.Fatalf("expected running job with cancel_requested_at set, got %+v", cancelReq)
			}

			// Heartbeat should observe cancel_requested_at, cancel ctx, and mark status = 'cancelled'.
			deadline := time.Now().Add(3 * time.Second)
			for {
				cur, _, err := repo.GetJobWithSteps(ctx, job.ID)
				if err != nil {
					t.Fatalf("GetJobWithSteps: %v", err)
				}
				if cur.Status == jobs.StatusCancelled {
					if cur.FinishedAt == nil {
						t.Fatal("expected finished_at set on cancelled job")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("job did not transition to cancelled (status=%s)", cur.Status)
				}
				time.Sleep(15 * time.Millisecond)
			}
			if sawCancelBefore.Load() {
				t.Fatal("expected IsCancelRequested == false before Cancel")
			}
			if !sawCancelAfter.Load() {
				t.Fatal("expected IsCancelRequested == true after Cancel")
			}
		})

		t.Run("step_retries_and_paid_failed_exhausted", func(t *testing.T) {
			jobType := "step_retry_" + uuid.NewString()[:8]
			var paidFailErr, generalRetryErr error
			var generalCalls atomic.Int32

			eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				LeaseOwner: "step-retry-" + uuid.NewString()[:8],
			})
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					// 1. Failed paid_submission must never retry (returns ErrStepRetriesExhausted).
					_, firstErr := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
						Key:        "paid-fail-once",
						Kind:       jobs.StepKindPaidSubmission,
						MaxRetries: 0,
					}, func(ctx context.Context) (json.RawMessage, error) {
						return nil, errors.New("upstream 502")
					})
					if firstErr == nil {
						return jobs.Outcome{}, errors.New("expected initial paid step failure")
					}
					_, paidFailErr = exec.RecordIdempotentStep(ctx, jobs.StepOptions{
						Key:        "paid-fail-once",
						Kind:       jobs.StepKindPaidSubmission,
						MaxRetries: 0,
					}, func(ctx context.Context) (json.RawMessage, error) {
						return json.RawMessage(`{"should_not_run":true}`), nil
					})

					// 2. General step with MaxRetries=1 fails twice (attempts=2 > 1), third call gets ErrStepRetriesExhausted.
					for i := 0; i < 3; i++ {
						_, err := exec.RecordIdempotentStep(ctx, jobs.StepOptions{
							Key:        "general-retry-cap",
							Kind:       jobs.StepKindGeneral,
							MaxRetries: 1,
						}, func(ctx context.Context) (json.RawMessage, error) {
							generalCalls.Add(1)
							return nil, errors.New("transient error")
						})
						generalRetryErr = err
					}
					return jobs.Outcome{Status: jobs.StatusCompleted}, nil
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{JobType: jobType})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			if drained, err := eng.DrainOnce(ctx, 1); err != nil || drained != 1 {
				t.Fatalf("DrainOnce drained=%d err=%v", drained, err)
			}
			if !errors.Is(paidFailErr, domain.ErrStepRetriesExhausted) {
				t.Fatalf("re-attempting failed paid_submission err = %v, want domain.ErrStepRetriesExhausted", paidFailErr)
			}
			if generalCalls.Load() != 2 {
				t.Fatalf("general step invoked %d times with MaxRetries=1, want 2", generalCalls.Load())
			}
			if !errors.Is(generalRetryErr, domain.ErrStepRetriesExhausted) {
				t.Fatalf("3rd general step attempt err = %v, want domain.ErrStepRetriesExhausted", generalRetryErr)
			}
		})

		t.Run("watchdog_fails_exhausted_and_cancels_requested_stale_jobs", func(t *testing.T) {
			eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				LeaseOwner: "wd-term-" + uuid.NewString()[:8],
			})

			exhaustedJob, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
				JobType:     "wd_exhausted_" + uuid.NewString()[:8],
				MaxAttempts: 2,
			})
			if err != nil {
				t.Fatalf("Enqueue exhaustedJob: %v", err)
			}
			cancelJob, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
				JobType:     "wd_cancel_" + uuid.NewString()[:8],
				MaxAttempts: 3,
			})
			if err != nil {
				t.Fatalf("Enqueue cancelJob: %v", err)
			}
			b.cleanupJobs(t, exhaustedJob.ID, cancelJob.ID)

			if err := b.seedStaleJob(ctx, exhaustedJob.ID, jobs.StatusRunning, "dead-1", 10*time.Second, 2, nil); err != nil {
				t.Fatalf("seed exhausted stale job: %v", err)
			}
			if err := b.seedStaleJob(ctx, cancelJob.ID, jobs.StatusFinalizing, "dead-2", 10*time.Second, 1, ptr(30*time.Second)); err != nil {
				t.Fatalf("seed cancelled stale job: %v", err)
			}

			rep, err := eng.RunWatchdogOnce(ctx)
			if err != nil {
				t.Fatalf("RunWatchdogOnce: %v", err)
			}
			if !rep.LockAcquired || rep.Failed < 1 || rep.Cancelled < 1 {
				t.Fatalf("unexpected watchdog report: %+v", rep)
			}

			gotExhausted, _, err := repo.GetJobWithSteps(ctx, exhaustedJob.ID)
			if err != nil {
				t.Fatalf("GetJobWithSteps(exhausted): %v", err)
			}
			if gotExhausted.Status != jobs.StatusFailed || gotExhausted.ErrorCode == nil || *gotExhausted.ErrorCode != "LEASE_EXPIRED" {
				t.Fatalf("expected failed LEASE_EXPIRED, got %+v", gotExhausted)
			}

			gotCancelled, _, err := repo.GetJobWithSteps(ctx, cancelJob.ID)
			if err != nil {
				t.Fatalf("GetJobWithSteps(cancel): %v", err)
			}
			if gotCancelled.Status != jobs.StatusCancelled || gotCancelled.FinishedAt == nil {
				t.Fatalf("expected cancelled with finished_at, got %+v", gotCancelled)
			}
		})
	})
}

func TestEngine_SimultaneousCancelPreservesPaidStepUncertainAndRetriesExhausted(t *testing.T) {
	forEachJobsBackend(t, 8, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		t.Run("paid_step_uncertain_not_masked_by_cancel", func(t *testing.T) {
			jobType := "paid_cancel_race_" + uuid.NewString()[:8]
			started := make(chan struct{}, 1)
			proceed := make(chan struct{})

			eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				Concurrency:          1,
				LeaseTTL:             5 * time.Second,
				HeartbeatInterval:    20 * time.Millisecond,
				PollInterval:         20 * time.Millisecond,
				WatchdogInterval:     10 * time.Minute,
				ScheduleTickInterval: 10 * time.Minute,
				LeaseOwner:           "paid-cancel-" + uuid.NewString()[:8],
			})
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(handlerCtx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					select {
					case started <- struct{}{}:
					default:
					}
					<-proceed
					// Use a non-canceled DB ctx to simulate the step check racing with cancel_requested_at.
					_, err := exec.RecordIdempotentStep(context.Background(), jobs.StepOptions{
						Key:        "paid-submit-race",
						Kind:       jobs.StepKindPaidSubmission,
						MaxRetries: 0,
					}, func(context.Context) (json.RawMessage, error) {
						return json.RawMessage(`{"charged":true}`), nil
					})
					return jobs.Outcome{}, err
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
				JobType:     jobType,
				MaxAttempts: 3,
			})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			// Pre-seed an in-flight running paid_submission step so RecordIdempotentStep returns ErrPaidStepUncertain.
			if err := b.seedRunningPaidStep(ctx, job.ID, "paid-submit-race"); err != nil {
				t.Fatalf("seed running paid_submission step: %v", err)
			}

			if err := eng.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() {
				_ = eng.Shutdown(context.Background())
			})

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for handler start")
			}

			// Request cancellation while the job is running.
			if _, err := eng.Cancel(ctx, job.ID); err != nil {
				t.Fatalf("Cancel running job: %v", err)
			}
			close(proceed)

			deadline := time.Now().Add(3 * time.Second)
			for {
				cur, _, err := repo.GetJobWithSteps(ctx, job.ID)
				if err != nil {
					t.Fatalf("GetJobWithSteps: %v", err)
				}
				if cur.Status.IsTerminal() {
					if cur.Status != jobs.StatusFailed {
						t.Fatalf("final status = %q, want %q (cancel must not mask PAID_STEP_UNCERTAIN)", cur.Status, jobs.StatusFailed)
					}
					if cur.ErrorCode == nil || *cur.ErrorCode != "PAID_STEP_UNCERTAIN" {
						t.Fatalf("final error_code = %v, want PAID_STEP_UNCERTAIN", cur.ErrorCode)
					}
					if cur.ErrorMessage == nil || *cur.ErrorMessage == "" {
						t.Fatal("expected non-empty error_message on PAID_STEP_UNCERTAIN failure")
					}
					if cur.CancelRequestedAt == nil {
						t.Fatal("expected cancel_requested_at to remain intact for auditability")
					}
					if cur.FinishedAt == nil {
						t.Fatal("expected finished_at to be set")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for terminal job state (status=%s)", cur.Status)
				}
				time.Sleep(15 * time.Millisecond)
			}
		})

		t.Run("step_retries_exhausted_not_masked_by_cancel", func(t *testing.T) {
			jobType := "exhausted_cancel_race_" + uuid.NewString()[:8]
			eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
				Concurrency: 1,
				LeaseOwner:  "exhausted-cancel-" + uuid.NewString()[:8],
			})
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(handlerCtx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					if _, err := eng.Cancel(ctx, exec.Job().ID); err != nil {
						return jobs.Outcome{}, err
					}
					return jobs.Outcome{}, fmt.Errorf("%w: step exhausted during cancel", domain.ErrStepRetriesExhausted)
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{JobType: jobType, MaxAttempts: 3})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			if drained, err := eng.DrainOnce(ctx, 1); err != nil || drained != 1 {
				t.Fatalf("DrainOnce drained=%d err=%v", drained, err)
			}

			cur, _, err := repo.GetJobWithSteps(ctx, job.ID)
			if err != nil {
				t.Fatalf("GetJobWithSteps: %v", err)
			}
			if cur.Status != jobs.StatusFailed {
				t.Fatalf("final status = %q, want %q", cur.Status, jobs.StatusFailed)
			}
			if cur.ErrorCode == nil || *cur.ErrorCode != "STEP_RETRIES_EXHAUSTED" {
				t.Fatalf("final error_code = %v, want STEP_RETRIES_EXHAUSTED", cur.ErrorCode)
			}
			if cur.CancelRequestedAt == nil {
				t.Fatal("expected cancel_requested_at to remain intact for auditability")
			}
		})
	})
}

func TestEngine_SanitizeNULJSON_PersistsJSONBWithout22P05(t *testing.T) {
	forEachJobsBackend(t, 6, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		projectID := uuid.New()
		if err := b.insertProject(ctx, projectID, "NulJSON-"+projectID.String()[:8]); err != nil {
			t.Fatalf("insert project: %v", err)
		}
		b.cleanupProjects(t, projectID)

		// 1. CreateSchedule with embedded \u0000 escape and escaped literal \\u0000 in payload_json.
		intervalSec := 3600
		sched, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:       &projectID,
			Name:            "nul-json-sched-" + uuid.NewString()[:8],
			JobType:         "nul_json_job",
			PayloadJSON:     json.RawMessage(`{"bad":"a\u0000b","lit":"\\u0000"}`),
			ScheduleKind:    jobs.ScheduleKindInterval,
			IntervalSeconds: &intervalSec,
			Timezone:        "UTC",
		})
		if err != nil {
			t.Fatalf("CreateSchedule with \\u0000 payload failed: %v", err)
		}
		b.cleanupSchedules(t, sched.ID)

		var schedPayload map[string]string
		if err := json.Unmarshal(sched.PayloadJSON, &schedPayload); err != nil {
			t.Fatalf("unmarshal schedule payload: %v", err)
		}
		if schedPayload["bad"] != "ab" || schedPayload["lit"] != `\u0000` {
			t.Fatalf("unexpected sanitized schedule payload: %+v", schedPayload)
		}

		// 2. Handler exercising SaveCheckpoint, PublishProgress (Extra with \x00), RecordIdempotentStep, and Summary.
		jobType := "nul_json_exec_" + uuid.NewString()[:8]
		eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
			Concurrency: 1,
			LeaseOwner:  "nul-json-" + uuid.NewString()[:8],
		})
		if err := eng.Register(funcHandler{
			jobType: jobType,
			fn: func(handlerCtx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
				if err := exec.SaveCheckpoint(handlerCtx, map[string]string{
					"cursor": "page\x001",
					"lit":    `\u0000`,
				}); err != nil {
					return jobs.Outcome{}, fmt.Errorf("SaveCheckpoint: %w", err)
				}
				if err := exec.PublishProgress(handlerCtx, jobs.ProgressUpdate{
					Phase:     "crawl\x00phase",
					Completed: 1,
					Total:     2,
					Message:   "ok\x00msg",
					Extra: map[string]any{
						"raw_nul": "val\x00ue",
						"literal": `\u0000`,
					},
				}); err != nil {
					return jobs.Outcome{}, fmt.Errorf("PublishProgress: %w", err)
				}
				stepOut, err := exec.RecordIdempotentStep(handlerCtx, jobs.StepOptions{
					Key:        "step-nul",
					Kind:       jobs.StepKindGeneral,
					MaxRetries: 1,
				}, func(context.Context) (json.RawMessage, error) {
					return json.RawMessage(`{"receipt":"r\u00001","lit":"\\u0000"}`), nil
				})
				if err != nil {
					return jobs.Outcome{}, fmt.Errorf("RecordIdempotentStep: %w", err)
				}
				var decodedStep map[string]string
				if err := json.Unmarshal(stepOut.Output, &decodedStep); err != nil {
					return jobs.Outcome{}, err
				}
				if decodedStep["receipt"] != "r1" || decodedStep["lit"] != `\u0000` {
					return jobs.Outcome{}, fmt.Errorf("unexpected step output: %+v", decodedStep)
				}
				return jobs.Outcome{
					Status:  jobs.StatusCompleted,
					Summary: json.RawMessage(`{"note":"done\u0000!","lit":"\\u0000"}`),
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
			ProjectID: &projectID,
			JobType:   jobType,
			Payload:   json.RawMessage(`{"q":"hello\u0000world","lit":"\\u0000"}`),
		})
		if err != nil {
			t.Fatalf("Enqueue with \\u0000 payload failed: %v", err)
		}
		b.cleanupJobs(t, job.ID)

		if drained, err := eng.DrainOnce(ctx, 1); err != nil || drained != 1 {
			t.Fatalf("DrainOnce drained=%d err=%v", drained, err)
		}

		gotJob, steps, err := repo.GetJobWithSteps(ctx, job.ID)
		if err != nil {
			t.Fatalf("GetJobWithSteps: %v", err)
		}
		if gotJob.Status != jobs.StatusCompleted {
			t.Fatalf("job status = %q (err=%v), want completed", gotJob.Status, gotJob.ErrorMessage)
		}
		var ckpt map[string]string
		if err := json.Unmarshal(gotJob.CheckpointJSON, &ckpt); err != nil || ckpt["cursor"] != "page1" || ckpt["lit"] != `\u0000` {
			t.Fatalf("unexpected checkpoint_json: %s (err=%v)", string(gotJob.CheckpointJSON), err)
		}
		var prog jobs.ProgressUpdate
		if err := json.Unmarshal(gotJob.ProgressJSON, &prog); err != nil || prog.Extra["raw_nul"] != "value" || prog.Extra["literal"] != `\u0000` {
			t.Fatalf("unexpected progress_json: %s (err=%v)", string(gotJob.ProgressJSON), err)
		}
		if len(steps) != 1 || steps[0].Status != jobs.StepStatusCompleted {
			t.Fatalf("unexpected steps: %+v", steps)
		}
	})
}

func TestRepository_UpdateSchedulePreservesNextRunAtOnUnchangedCadence(t *testing.T) {
	forEachJobsBackend(t, 6, func(t *testing.T, b jobsTestBackend) {
		ctx := context.Background()
		repo := jobs.NewRepository(b.store)

		projectID := uuid.New()
		if err := b.insertProject(ctx, projectID, "CadenceProj-"+projectID.String()[:8]); err != nil {
			t.Fatalf("insert project: %v", err)
		}
		b.cleanupProjects(t, projectID)

		// 1. Interval schedule: passing the existing interval_seconds with a new name must preserve next_run_at.
		origInterval := 3600
		fixedNextInterval := time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC)
		intervalSched, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:       &projectID,
			Name:            "interval-orig-" + uuid.NewString()[:8],
			JobType:         jobs.JobTypeMaintenancePrune,
			ScheduleKind:    jobs.ScheduleKindInterval,
			IntervalSeconds: &origInterval,
			Timezone:        "UTC",
			NextRunAt:       &fixedNextInterval,
		})
		if err != nil {
			t.Fatalf("CreateSchedule(interval): %v", err)
		}
		b.cleanupSchedules(t, intervalSched.ID)

		renamedInterval := "interval-renamed-" + uuid.NewString()[:8]
		unchangedInterval := origInterval
		updatedInterval, err := repo.UpdateSchedule(ctx, intervalSched.ID, jobs.UpdateScheduleInput{
			Name:            &renamedInterval,
			IntervalSeconds: &unchangedInterval,
		})
		if err != nil {
			t.Fatalf("UpdateSchedule(unchanged interval): %v", err)
		}
		if !updatedInterval.NextRunAt.UTC().Equal(fixedNextInterval) {
			t.Fatalf("interval next_run_at changed from %s to %s when interval_seconds was unchanged", fixedNextInterval, updatedInterval.NextRunAt.UTC())
		}

		// Changing interval_seconds to a new value DOES recompute next_run_at.
		newInterval := 7200
		changedInterval, err := repo.UpdateSchedule(ctx, intervalSched.ID, jobs.UpdateScheduleInput{
			IntervalSeconds: &newInterval,
		})
		if err != nil {
			t.Fatalf("UpdateSchedule(changed interval): %v", err)
		}
		if changedInterval.NextRunAt.UTC().Equal(fixedNextInterval) {
			t.Fatalf("expected interval next_run_at to recompute on changed interval_seconds, stayed %s", fixedNextInterval)
		}

		// 2. Cron schedule: passing the existing cron_expr with a new name must preserve next_run_at.
		origCron := "0 3 * * *"
		fixedNextCron := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
		cronSched, err := repo.CreateSchedule(ctx, jobs.CreateScheduleInput{
			ProjectID:    &projectID,
			Name:         "cron-orig-" + uuid.NewString()[:8],
			JobType:      jobs.JobTypeMaintenancePrune,
			ScheduleKind: jobs.ScheduleKindCron,
			CronExpr:     &origCron,
			Timezone:     "UTC",
			NextRunAt:    &fixedNextCron,
		})
		if err != nil {
			t.Fatalf("CreateSchedule(cron): %v", err)
		}
		b.cleanupSchedules(t, cronSched.ID)

		renamedCron := "cron-renamed-" + uuid.NewString()[:8]
		unchangedCron := "  0 3 * * *  "
		updatedCron, err := repo.UpdateSchedule(ctx, cronSched.ID, jobs.UpdateScheduleInput{
			Name:     &renamedCron,
			CronExpr: &unchangedCron,
		})
		if err != nil {
			t.Fatalf("UpdateSchedule(unchanged cron): %v", err)
		}
		if !updatedCron.NextRunAt.UTC().Equal(fixedNextCron) {
			t.Fatalf("cron next_run_at changed from %s to %s when cron_expr was unchanged", fixedNextCron, updatedCron.NextRunAt.UTC())
		}

		// Changing cron_expr DOES recompute next_run_at.
		newCron := "15 4 * * *"
		changedCron, err := repo.UpdateSchedule(ctx, cronSched.ID, jobs.UpdateScheduleInput{
			CronExpr: &newCron,
		})
		if err != nil {
			t.Fatalf("UpdateSchedule(changed cron): %v", err)
		}
		if changedCron.NextRunAt.UTC().Equal(fixedNextCron) {
			t.Fatalf("expected cron next_run_at to recompute on changed cron_expr, stayed %s", fixedNextCron)
		}
	})
}

func TestEngine_AdvisoryUnlockFailureDiscardsConnAndHeartbeatLeaseDeadline(t *testing.T) {
	ctx := context.Background()

	t.Run("postgres/watchdog_unlock_failure_discards_conn_without_leaking_lock", func(t *testing.T) {
		pool := openTestPool(t, 8)
		eng := jobs.NewEngine(postgres.NewJobsStore(pool), nil, jobs.EngineConfig{
			LeaseOwner: "wd-term-conn-" + uuid.NewString()[:8],
		})
		job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{
			JobType:     "wd_term_conn_" + uuid.NewString()[:8],
			MaxAttempts: 3,
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		cleanupPGJobs(t, pool, job.ID)

		_, err = pool.Exec(ctx, `
			UPDATE public.jobs
			SET status = 'running',
			    lease_owner = 'dead-worker',
			    lease_expires_at = NOW() - INTERVAL '5 seconds',
			    attempt_count = 1,
			    started_at = NOW() - INTERVAL '2 minutes'
			WHERE id = $1
		`, job.ID)
		if err != nil {
			t.Fatalf("seed stale job: %v", err)
		}

		// Hold a row lock so RunWatchdogOnce acquires AdvisoryLockWatchdog and pauses on UPDATE.
		blockerTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker tx: %v", err)
		}
		defer blockerTx.Rollback(ctx)
		var lockedID uuid.UUID
		if err := blockerTx.QueryRow(ctx, `SELECT id FROM public.jobs WHERE id = $1 FOR UPDATE`, job.ID).Scan(&lockedID); err != nil {
			t.Fatalf("lock stale row: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, wdErr := eng.RunWatchdogOnce(ctx)
			errCh <- wdErr
		}()

		// Find backend PID holding AdvisoryLockWatchdog and terminate it so pg_advisory_unlock fails.
		var holderPID int32
		deadline := time.Now().Add(3 * time.Second)
		for {
			qErr := pool.QueryRow(ctx, `
				SELECT pid
				FROM pg_locks
				WHERE locktype = 'advisory'
				  AND granted = TRUE
				  AND objsubid = 1
				  AND classid = 1364415051
				  AND objid = 1
				LIMIT 1
			`).Scan(&holderPID)
			if qErr == nil && holderPID != 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for RunWatchdogOnce to acquire AdvisoryLockWatchdog")
			}
			time.Sleep(10 * time.Millisecond)
		}

		var terminated bool
		if err := pool.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, holderPID).Scan(&terminated); err != nil || !terminated {
			t.Fatalf("pg_terminate_backend(%d) = (%v, %v), want true", holderPID, terminated, err)
		}

		if err := blockerTx.Rollback(ctx); err != nil {
			t.Fatalf("rollback blocker tx: %v", err)
		}

		select {
		case wdErr := <-errCh:
			if wdErr == nil {
				t.Fatal("expected RunWatchdogOnce to fail after backend termination")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for terminated RunWatchdogOnce to return")
		}

		// Subsequent RunWatchdogOnce must immediately acquire the lock on a healthy pool connection.
		rep, err := eng.RunWatchdogOnce(ctx)
		if err != nil {
			t.Fatalf("follow-up RunWatchdogOnce failed: %v", err)
		}
		if !rep.LockAcquired {
			t.Fatal("expected follow-up RunWatchdogOnce to acquire AdvisoryLockWatchdog cleanly")
		}
	})

	t.Run("heartbeat_cancels_with_lease_lost_past_lease_deadline", func(t *testing.T) {
		forEachJobsBackend(t, 8, func(t *testing.T, b jobsTestBackend) {
			hbStore, closeHB := b.openClosableStore(t)

			var clockNano atomic.Int64
			startTime := time.Now().UTC()
			clockNano.Store(startTime.UnixNano())

			jobType := "hb_deadline_" + uuid.NewString()[:8]
			started := make(chan struct{}, 1)
			causeCh := make(chan error, 1)

			eng := jobs.NewEngine(hbStore, nil, jobs.EngineConfig{
				Clock:                func() time.Time { return time.Unix(0, clockNano.Load()).UTC() },
				Concurrency:          1,
				LeaseTTL:             200 * time.Millisecond,
				HeartbeatInterval:    20 * time.Millisecond,
				PollInterval:         20 * time.Millisecond,
				WatchdogInterval:     10 * time.Minute,
				ScheduleTickInterval: 10 * time.Minute,
				LeaseOwner:           "hb-deadline-" + uuid.NewString()[:8],
			})
			if err := eng.Register(funcHandler{
				jobType: jobType,
				fn: func(handlerCtx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
					select {
					case started <- struct{}{}:
					default:
					}
					<-handlerCtx.Done()
					causeCh <- context.Cause(handlerCtx)
					return jobs.Outcome{}, handlerCtx.Err()
				},
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			job, err := eng.Enqueue(ctx, jobs.EnqueueRequest{JobType: jobType})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			b.cleanupJobs(t, job.ID)

			drainDone := make(chan struct{})
			go func() {
				defer close(drainDone)
				_, _ = eng.DrainOnce(ctx, 1)
			}()

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for handler start")
			}

			// Close dedicated DB handle to force transient DB errors on heartbeat, and advance clock past leaseDeadline.
			closeHB()
			clockNano.Store(startTime.Add(500 * time.Millisecond).UnixNano())

			select {
			case gotCause := <-causeCh:
				if gotCause == nil || !strings.Contains(gotCause.Error(), "worker lease lost") {
					t.Fatalf("handler cancel cause = %v, want worker lease lost", gotCause)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for heartbeatLoop to cancel jobCtx past leaseDeadline")
			}

			select {
			case <-drainDone:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for DrainOnce to exit")
			}
		})
	})
}

func TestEngine_Wake_NilSafeAndSignalsIdleWorker(t *testing.T) {
	// Calling Wake on a nil receiver must never panic.
	var nilEngine *jobs.Engine
	nilEngine.Wake()

	forEachJobsBackend(t, 4, func(t *testing.T, b jobsTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Use a very long PollInterval so only Wake() can trigger immediate execution.
		eng := jobs.NewEngine(b.store, nil, jobs.EngineConfig{
			Concurrency:          1,
			PollInterval:         30 * time.Second,
			WatchdogInterval:     30 * time.Second,
			ScheduleTickInterval: 30 * time.Second,
		})

		jobType := "test_wake_" + uuid.NewString()[:8]
		executed := make(chan uuid.UUID, 1)
		if err := eng.Register(funcHandler{
			jobType: jobType,
			fn: func(ctx context.Context, exec *jobs.Execution) (jobs.Outcome, error) {
				executed <- exec.Job().ID
				return jobs.Outcome{Status: jobs.StatusCompleted}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		if err := eng.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = eng.Shutdown(shutCtx)
		})

		// Wait briefly for the worker to park on wakeCh/timer after its initial poll.
		time.Sleep(50 * time.Millisecond)

		// Insert a queued job row directly via SQL (simulating external tx enqueue) and call Wake().
		jobID := uuid.New()
		if err := b.insertExternalQueuedJob(ctx, jobID, jobType); err != nil {
			t.Fatalf("insert external queued job: %v", err)
		}
		b.cleanupJobs(t, jobID)

		eng.Wake()

		select {
		case gotID := <-executed:
			if gotID != jobID {
				t.Fatalf("executed job ID = %s, want %s", gotID, jobID)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Wake() to wake idle worker")
		}
	})
}
