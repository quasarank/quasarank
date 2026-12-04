package postgres

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/quasarank/quasarank/migrations"
)

// openGooseProviderFS builds an isolated goose Provider over fsys; production
// callers pass the embedded migrations.FS.
func openGooseProviderFS(ctx context.Context, dsn string, fsys fs.FS) (*goose.Provider, func(), error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, nil, errors.New("postgres: database DSN must not be empty")
	}

	pgxCfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, nil, errors.New("postgres: failed to parse database DSN")
	}

	db := stdlib.OpenDB(*pgxCfg)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	cleanup := func() {
		_ = db.Close()
	}

	if err := db.PingContext(ctx); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("postgres: ping database for migration: %w", err)
	}

	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		db,
		fsys,
		goose.WithTableName("public.goose_db_version"),
		goose.WithDisableGlobalRegistry(true),
	)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("postgres: init goose provider: %w", err)
	}

	return provider, cleanup, nil
}

// MigrateUp runs embedded public-schema SQL migrations via goose/v3 over
// pgx/v5/stdlib using an isolated Provider (no global goose state) and version
// table public.goose_db_version.
func MigrateUp(ctx context.Context, dsn string) error {
	provider, cleanup, err := openGooseProviderFS(ctx, dsn, migrations.FS)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("postgres: apply public migrations: %w", err)
	}

	return nil
}

// MigrateDownTo rolls back embedded public-schema SQL migrations down to targetVersion
// via goose/v3 using an isolated Provider and version table public.goose_db_version.
func MigrateDownTo(ctx context.Context, dsn string, targetVersion int64) error {
	if targetVersion < 0 {
		return errors.New("postgres: target migration version must be >= 0")
	}

	provider, cleanup, err := openGooseProviderFS(ctx, dsn, migrations.FS)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := provider.DownTo(ctx, targetVersion); err != nil {
		return fmt.Errorf("postgres: rollback public migrations to %d: %w", targetVersion, err)
	}

	return nil
}
