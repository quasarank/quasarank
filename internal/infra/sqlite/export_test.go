package sqlite

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/google/uuid"
	"github.com/quasarank/quasarank/internal/app/jobs"
)

// ParseNullUUIDForTest exposes parseNullUUIDSQLite to external package tests.
var ParseNullUUIDForTest = parseNullUUIDSQLite

// MapRepoSQErrorForTest exposes the shared rank, reports and embeds error
// mapper to the characterization test.
var MapRepoSQErrorForTest = mapRepoSQError

// IsUndefinedTableForTest exposes isUndefinedTable to external package tests.
var IsUndefinedTableForTest = isUndefinedTable

// TryAcquireSystemLockForTest exposes tryAcquireSystemLock to external package tests.
func TryAcquireSystemLockForTest(ctx context.Context, store jobs.Store, claimKey string) (uuid.UUID, bool, error) {
	return store.(*JobsStore).tryAcquireSystemLock(ctx, claimKey)
}

// MigrateUpFSForTest applies every migration in fsys under goose_db_version so
// tests can exercise a standalone migration subset.
func MigrateUpFSForTest(ctx context.Context, path string, fsys fs.FS) error {
	provider, cleanup, err := openGooseProviderFS(ctx, path, fsys)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("sqlite: apply test migrations: %w", err)
	}
	return nil
}

// MigrateDownToFSForTest rolls the migrations in fsys back to target under goose_db_version.
func MigrateDownToFSForTest(ctx context.Context, path string, fsys fs.FS, target int64) error {
	if target < 0 {
		return errors.New("sqlite: target migration version must be >= 0")
	}
	provider, cleanup, err := openGooseProviderFS(ctx, path, fsys)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.DownTo(ctx, target); err != nil {
		return fmt.Errorf("sqlite: rollback test migrations to %d: %w", target, err)
	}
	return nil
}

// ReportListSQLForTest is the exact SQL ReportRepository.List runs.
var ReportListSQLForTest = reportListSQ

// ReportMetadataColumnsForTest is the metadata projection every report write returns.
var ReportMetadataColumnsForTest = reportMetaReturningSQ

// ReportDetailSQLForTest returns the SQL GetDetail runs for includeHTML.
func ReportDetailSQLForTest(includeHTML bool) string {
	if includeHTML {
		return reportDetailHTMLSQ
	}
	return reportDetailMetaSQ
}
