package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
)

// MapAuditPGErrorForTest exposes mapAuditPGError to external package tests.
var MapAuditPGErrorForTest = mapAuditPGError

// MapRepoPGErrorForTest exposes the shared rank, reports and embeds error
// mapper to the characterization test.
var MapRepoPGErrorForTest = mapRepoPGError

// RankErrNounPG, ReportErrNounPG and EmbedErrNounPG are the nouns each
// repository passes to mapRepoPGError.
const (
	RankErrNounPG   = rankErrNounPG
	ReportErrNounPG = reportErrNounPG
	EmbedErrNounPG  = embedErrNounPG
)

// IsUndefinedTableForTest exposes isUndefinedTable to external package tests.
var IsUndefinedTableForTest = isUndefinedTable

// MigrateUpFSForTest applies every migration in fsys under public.goose_db_version
// so tests can exercise a standalone migration subset.
func MigrateUpFSForTest(ctx context.Context, dsn string, fsys fs.FS) error {
	provider, cleanup, err := openGooseProviderFS(ctx, dsn, fsys)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("postgres: apply test migrations: %w", err)
	}
	return nil
}

// MigrateDownToFSForTest rolls the migrations in fsys back to target under public.goose_db_version.
func MigrateDownToFSForTest(ctx context.Context, dsn string, fsys fs.FS, target int64) error {
	if target < 0 {
		return errors.New("postgres: target migration version must be >= 0")
	}
	provider, cleanup, err := openGooseProviderFS(ctx, dsn, fsys)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.DownTo(ctx, target); err != nil {
		return fmt.Errorf("postgres: rollback test migrations to %d: %w", target, err)
	}
	return nil
}

// ReportListSQLForTest is the exact SQL ReportRepository.List runs.
var ReportListSQLForTest = reportListPG

// ReportMetadataColumnsForTest is the metadata projection every report write returns.
var ReportMetadataColumnsForTest = reportMetaReturningPG

// ReportDetailSQLForTest returns the SQL GetDetail runs for includeHTML.
func ReportDetailSQLForTest(includeHTML bool) string {
	if includeHTML {
		return reportDetailHTMLPG
	}
	return reportDetailMetaPG
}
