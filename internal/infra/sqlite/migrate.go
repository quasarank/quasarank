package sqlite

import (
	"context"
	"errors"
	"fmt"

	"github.com/pressly/goose/v3"
	"github.com/quasarank/quasarank/migrations"
)

func openGooseProvider(ctx context.Context, path string) (*goose.Provider, func(), error) {
	absPath, err := prepareSQLitePath(path)
	if err != nil {
		return nil, nil, err
	}

	writeDB, err := openWriteDB(ctx, absPath)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = writeDB.Close()
	}

	provider, err := goose.NewProvider(
		goose.DialectSQLite3,
		writeDB,
		migrations.SQLiteFS,
		goose.WithTableName("goose_db_version"),
		goose.WithDisableGlobalRegistry(true),
	)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("sqlite: init goose provider: %w", err)
	}

	return provider, cleanup, nil
}

// MigrateUp runs embedded SQLite SQL migrations via goose/v3 using an isolated
// Provider (no global goose state) and version table goose_db_version on a
// dedicated single connection.
func MigrateUp(ctx context.Context, path string) error {
	provider, cleanup, err := openGooseProvider(ctx, path)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("sqlite: apply migrations: %w", err)
	}

	return nil
}

// MigrateDownTo rolls back embedded SQLite SQL migrations down to targetVersion
// via goose/v3 using an isolated Provider and version table goose_db_version.
func MigrateDownTo(ctx context.Context, path string, targetVersion int64) error {
	if targetVersion < 0 {
		return errors.New("sqlite: target migration version must be >= 0")
	}

	provider, cleanup, err := openGooseProvider(ctx, path)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.DownTo(ctx, targetVersion); err != nil {
		return fmt.Errorf("sqlite: rollback migrations to %d: %w", targetVersion, err)
	}

	return nil
}
