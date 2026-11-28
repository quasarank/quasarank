package mcptransport

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/quasarank/quasarank/internal/testutil"
)

// OpenMCPTestDBForTest exposes the package's test-DB loader to the external parity test: it
// takes the shared advisory lock, migrates, opens a pool and returns the validated *_test DSN.
func OpenMCPTestDBForTest(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	pool := openMCPTestPool(t)
	return pool, testutil.LoadTestDatabaseURL(t)
}
