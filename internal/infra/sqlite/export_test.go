package sqlite

import (
	"context"

	"github.com/google/uuid"
	"github.com/quasarank/quasarank/internal/app/jobs"
)

// ParseNullUUIDForTest exposes parseNullUUIDSQLite to external package tests.
var ParseNullUUIDForTest = parseNullUUIDSQLite

// TryAcquireSystemLockForTest exposes tryAcquireSystemLock to external package tests.
func TryAcquireSystemLockForTest(ctx context.Context, store jobs.Store, claimKey string) (uuid.UUID, bool, error) {
	return store.(*JobsStore).tryAcquireSystemLock(ctx, claimKey)
}
