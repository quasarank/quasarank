package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/quasarank/quasarank/internal/testutil"
)

const (
	// AdvisoryLockTestDB serializes integration tests across packages sharing the `*_test` database.
	// Distinct from jobs.AdvisoryLockWatchdog (0x5153524B00000001),
	// jobs.AdvisoryLockScheduler (0x5153524B00000002),
	// postgres.AdvisoryLockBudget (0x5153524B00000010), and
	// projects.advisoryLockProjectLifecycle (0x5153524B00000101).
	AdvisoryLockTestDB int64 = 0x5153524B54455354 // ASCII "QSRKTEST"
)

// AcquireTestDBLock opens a dedicated pgx.Conn to the validated *_test database,
// acquires the session-level PostgreSQL advisory lock AdvisoryLockTestDB, and
// registers a t.Cleanup hook to unlock and close the connection.
//
// Callers MUST invoke AcquireTestDBLock BEFORE opening a pgxpool or registering
// row cleanups so LIFO cleanup executes row cleanups -> pool.Close() ->
// pg_advisory_unlock + conn.Close() last.
func AcquireTestDBLock(t testing.TB, dsn string) {
	if !testing.Testing() {
		panic("postgres.AcquireTestDBLock is test-only")
	}
	t.Helper()

	safeDSN := testutil.RequireTestDatabaseURL(dsn)

	acquireCtx, acquireCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer acquireCancel()

	conn, err := pgx.Connect(acquireCtx, safeDSN)
	if err != nil {
		t.Fatalf("postgres.AcquireTestDBLock: connect failed: %v", err)
	}

	if _, err := conn.Exec(acquireCtx, `SELECT pg_advisory_lock($1)`, AdvisoryLockTestDB); err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = conn.Close(closeCtx)
		closeCancel()
		t.Fatalf("postgres.AcquireTestDBLock: pg_advisory_lock failed: %v", err)
	}

	t.Cleanup(func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer releaseCancel()
		_, _ = conn.Exec(releaseCtx, `SELECT pg_advisory_unlock($1)`, AdvisoryLockTestDB)
		_ = conn.Close(releaseCtx)
	})
}
