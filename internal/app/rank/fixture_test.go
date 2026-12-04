package rank_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/jobs"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// The concrete types the composition root wires satisfy the consumer ports as-is (D6).
var (
	_ rank.SERPGateway      = (*external.DataForSEOClient)(nil)
	_ rank.BudgetReader     = (*external.BudgetGuard)(nil)
	_ rank.ProjectReader    = (*projects.Service)(nil)
	_ rank.MetricsCache     = (keywords.Repository)(nil)
	_ rank.MetricsRefresher = (*keywords.Service)(nil)
	_ rank.JobEnqueuer      = (*jobs.Engine)(nil)
	_ rank.ScheduleStore    = (*jobs.Repository)(nil)
)

var rankFixtureStart = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// mutableSettings is a SettingsProvider whose budget limits tests can change.
type mutableSettings struct {
	mu       sync.Mutex
	settings external.RuntimeSettings
}

func (m *mutableSettings) ResolveExternalSettings(context.Context) (external.RuntimeSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings, nil
}

// rankFixture is one backend's real persistence, DataForSEO client over the loopback
// fake, BudgetGuard, jobs repository and engine, all on one fake clock.
type rankFixture struct {
	backend  string
	ctx      context.Context
	clk      *fakeclock.Clock
	bundle   *db.Bundle
	repo     rank.Repository
	projects *projects.Service
	project  projects.Project
	fake     *fakeSERP
	settings *mutableSettings
	dfs      *external.DataForSEOClient
	guard    *external.BudgetGuard
	jobsRepo *jobs.Repository
	engine   *jobs.Engine

	// sqlitePath and dsn locate the backend for execSQL's raw handle, which lives as
	// long as the backend-level test owner (subtests may share the fixture).
	sqlitePath string
	dsn        string
	owner      *testing.T
	rawExec    func(ctx context.Context, query string, args ...any) error
}

// forEachBackend runs fn against a fresh fixture on SQLite and on PostgreSQL.
func forEachBackend(t *testing.T, fn func(t *testing.T, f *rankFixture)) {
	t.Helper()
	for _, backend := range []string{config.DBProviderSQLite, config.DBProviderPostgres} {
		t.Run(backend, func(t *testing.T) {
			fn(t, newRankFixture(t, backend))
		})
	}
}

func newRankFixture(t *testing.T, backend string) *rankFixture {
	t.Helper()
	ctx := context.Background()
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cfg := config.Config{DBProvider: backend, DBMaxConns: 6}
	switch backend {
	case config.DBProviderSQLite:
		cfg.SQLitePath = testutil.NewTempSQLitePath(t)
	case config.DBProviderPostgres:
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)
		cfg.DatabaseURL = dsn
	default:
		t.Fatalf("unknown backend %q", backend)
	}
	bundle, err := db.Open(openCtx, cfg, 6)
	if err != nil {
		t.Fatalf("db.Open(%s): %v", backend, err)
	}
	t.Cleanup(bundle.Close)

	clk := fakeclock.New(rankFixtureStart)
	fake := newFakeSERP(t)
	settings := &mutableSettings{settings: external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "test-dfs-password",
		DataForSEOBaseURL:  fake.URL,
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      10.00,
	}}
	guard := external.NewBudgetGuard(bundle.SpendLedger, settings, external.WithBudgetClock(clk.Now))
	dfs := external.NewDataForSEOClient(settings, guard, nil,
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
			netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
		)),
		external.WithSandboxBaseURL(fake.URL),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	)

	f := &rankFixture{
		backend:  backend,
		ctx:      ctx,
		clk:      clk,
		bundle:   bundle,
		repo:     bundle.RankRepo,
		projects: projects.NewService(bundle.Projects),
		fake:     fake,
		settings: settings,
		dfs:      dfs,
		guard:    guard,
		jobsRepo: jobs.NewRepository(bundle.Jobs),
		engine:   jobs.NewEngine(bundle.Jobs, nil, jobs.EngineConfig{Clock: clk.Now}),

		sqlitePath: cfg.SQLitePath,
		dsn:        cfg.DatabaseURL,
		owner:      t,
	}
	if backend == config.DBProviderPostgres {
		f.resetSpendLedger(t)
	}
	f.project = f.newProject(t, rankStrPtr("example.com"))
	return f
}

// resetSpendLedger empties the shared PostgreSQL spend_ledger now and at cleanup, as the
// aivis job tests do under the same test-database lock. The daily budget is global (it
// spans every project) and every fixture runs on the same fake UTC day, so spend left by
// earlier tests or runs would otherwise eat into this fixture's daily headroom.
func (f *rankFixture) resetSpendLedger(t *testing.T) {
	t.Helper()
	const wipe = `DELETE FROM spend_ledger`
	f.execSQL(t, wipe)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = f.rawExec(ctx, wipe)
	})
}

// newProject creates a US/en project, deleted again at cleanup (cascading its rows).
func (f *rankFixture) newProject(t *testing.T, dom *string) projects.Project {
	t.Helper()
	proj, err := f.projects.Create(f.ctx, projects.CreateProjectInput{
		Name:            "Rank fixture " + uuid.NewString()[:8],
		Domain:          dom,
		DefaultCountry:  rankStrPtr("US"),
		LocationCode:    rankPtr(2840),
		DefaultLanguage: rankStrPtr("en"),
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = f.bundle.Projects.Delete(cleanCtx, proj.ID)
	})
	return proj
}

// options returns the production wiring of the service ports.
func (f *rankFixture) options() rank.ServiceOptions {
	return rank.ServiceOptions{
		Repo:         f.repo,
		Projects:     f.projects,
		MetricsCache: f.bundle.KeywordsRepo,
		SERP:         f.dfs,
		Budget:       f.guard,
		Jobs:         f.engine,
		Schedules:    f.jobsRepo,
		Clock:        f.clk.Now,
		RandIntn:     func(int) int { return 0 },
		Logger:       slog.New(slog.DiscardHandler),
	}
}

// service builds the concrete service with the fixture wiring, adjusted by mutators.
func (f *rankFixture) service(mutators ...func(*rank.ServiceOptions)) *rank.ServiceImpl {
	opts := f.options()
	for _, m := range mutators {
		m(&opts)
	}
	return rank.NewServiceImpl(opts)
}

// jobCount counts the jobs rows of projectID.
func (f *rankFixture) jobCount(t *testing.T, projectID uuid.UUID) int {
	t.Helper()
	_, total, err := f.jobsRepo.ListJobs(f.ctx, jobs.ListJobsFilter{ProjectID: &projectID})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	return total
}

// schedule loads the config's linked schedule row.
func (f *rankFixture) schedule(t *testing.T, cfg rank.Config) jobs.Schedule {
	t.Helper()
	if cfg.ScheduleID == nil {
		t.Fatalf("config %s has no schedule link", cfg.ID)
	}
	sched, err := f.jobsRepo.GetSchedule(f.ctx, *cfg.ScheduleID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	return sched
}

// execSQL runs one raw statement, written with ? placeholders, on the fixture backend.
// It exists for job-row states the jobs API cannot reach directly (a deleted job, a
// failed or sleeping job without a claiming worker). time.Time arguments are encoded
// for the backend.
func (f *rankFixture) execSQL(t *testing.T, query string, args ...any) {
	t.Helper()
	if f.rawExec == nil {
		f.openRawExec(t)
	}
	if err := f.rawExec(f.ctx, query, args...); err != nil {
		t.Fatalf("execSQL(%s): %v", query, err)
	}
}

func (f *rankFixture) openRawExec(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	switch f.backend {
	case config.DBProviderSQLite:
		sdb, err := sqlite.OpenDB(ctx, f.sqlitePath, 1)
		if err != nil {
			t.Fatalf("sqlite.OpenDB: %v", err)
		}
		f.owner.Cleanup(func() { _ = sdb.Close() })
		f.rawExec = func(ctx context.Context, query string, args ...any) error {
			for i, a := range args {
				if at, ok := a.(time.Time); ok {
					args[i] = sqlite.FormatTime(at)
				}
			}
			_, err := sdb.WriteDB().ExecContext(ctx, query, args...)
			return err
		}
	case config.DBProviderPostgres:
		pool, err := postgres.OpenPool(ctx, f.dsn, 2)
		if err != nil {
			t.Fatalf("postgres.OpenPool: %v", err)
		}
		f.owner.Cleanup(pool.Close)
		f.rawExec = func(ctx context.Context, query string, args ...any) error {
			var b strings.Builder
			n := 0
			for _, r := range query {
				if r == '?' {
					n++
					fmt.Fprintf(&b, "$%d", n)
					continue
				}
				b.WriteRune(r)
			}
			_, err := pool.Exec(ctx, b.String(), args...)
			return err
		}
	}
}

// setJobSleeping moves a job to sleeping with nextPollAt, as a worker that persisted a
// sleep would leave it.
func (f *rankFixture) setJobSleeping(t *testing.T, jobID uuid.UUID, nextPollAt time.Time) {
	t.Helper()
	f.execSQL(t, `UPDATE jobs SET status = 'sleeping', next_poll_at = ?, lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`,
		nextPollAt.UTC(), jobID.String())
}

// setJobRunning moves a job to running under a worker lease that expires at leaseExpiresAt.
func (f *rankFixture) setJobRunning(t *testing.T, jobID uuid.UUID, leaseExpiresAt time.Time) {
	t.Helper()
	f.execSQL(t, `UPDATE jobs SET status = 'running', lease_owner = 'rank-test-worker', lease_expires_at = ? WHERE id = ?`,
		leaseExpiresAt.UTC(), jobID.String())
}

// setJobFailed moves a job to the terminal failed state.
func (f *rankFixture) setJobFailed(t *testing.T, jobID uuid.UUID) {
	t.Helper()
	f.execSQL(t, `UPDATE jobs SET status = 'failed', finished_at = ?, error_message = 'worker panic', lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`,
		f.clk.Now().UTC(), jobID.String())
}

// deleteJob hard-deletes a job row; rank_check_runs.job_id is nulled by ON DELETE SET NULL.
func (f *rankFixture) deleteJob(t *testing.T, jobID uuid.UUID) {
	t.Helper()
	f.execSQL(t, `DELETE FROM jobs WHERE id = ?`, jobID.String())
}

// countingSchedules wraps a ScheduleStore and counts UpdateSchedule calls.
type countingSchedules struct {
	rank.ScheduleStore
	updates atomic.Int32
}

func (c *countingSchedules) UpdateSchedule(ctx context.Context, id uuid.UUID, patch jobs.UpdateScheduleInput) (jobs.Schedule, error) {
	c.updates.Add(1)
	return c.ScheduleStore.UpdateSchedule(ctx, id, patch)
}

// countingMetricsCache wraps a MetricsCache and counts lookups.
type countingMetricsCache struct {
	rank.MetricsCache
	calls atomic.Int32
}

func (c *countingMetricsCache) GetCachedKeywordMetrics(ctx context.Context, projectID uuid.UUID, locationCode int, languageCode string, kws []string) (map[string]keywords.CachedKeywordMetric, error) {
	c.calls.Add(1)
	return c.MetricsCache.GetCachedKeywordMetrics(ctx, projectID, locationCode, languageCode, kws)
}

func rankPtr[T any](v T) *T { return &v }

func rankStrPtr(s string) *string { return &s }
