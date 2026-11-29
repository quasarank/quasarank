package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	driverName    = "sqlite"
	minReadConns  = 4
	busyTimeoutMS = 10000
	dbDirPerm     = 0o700
	dbFilePerm    = 0o600
)

// DB encapsulates a dual-handle SQLite WAL topology: a single-connection
// BEGIN IMMEDIATE writer handle and a concurrent query-only reader pool.
type DB struct {
	writeDB *sql.DB
	readDB  *sql.DB
	path    string
}

// WriteDB returns the single-connection writer handle configured with _txlock=immediate.
func (d *DB) WriteDB() *sql.DB { return d.writeDB }

// ReadDB returns the concurrent read-only pool configured with PRAGMA query_only=1.
func (d *DB) ReadDB() *sql.DB { return d.readDB }

// Path returns the resolved absolute filesystem path of the SQLite database file.
func (d *DB) Path() string { return d.path }

// Ping verifies both the writer and reader handles are reachable.
func (d *DB) Ping(ctx context.Context) error {
	if d == nil || d.writeDB == nil || d.readDB == nil {
		return fmt.Errorf("%w: sqlite db is not initialized", domain.ErrDatabase)
	}
	var one int
	if err := d.writeDB.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		return fmt.Errorf("%w: sqlite write ping: %v", domain.ErrDatabase, err)
	}
	if err := d.readDB.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		return fmt.Errorf("%w: sqlite read ping: %v", domain.ErrDatabase, err)
	}
	return nil
}

// Close closes both the reader and writer pools.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var errs []error
	if d.readDB != nil {
		if err := d.readDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.writeDB != nil {
		if err := d.writeDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// OpenDB validates and hardens the target SQLite file path, opens the WAL
// writer and concurrent reader pools with per-connection PRAGMAs, enforces
// 0600 permissions on the database file, and verifies connectivity.
func OpenDB(ctx context.Context, path string, maxReadConns int32) (*DB, error) {
	absPath, err := prepareSQLitePath(path)
	if err != nil {
		return nil, err
	}

	writeDB, err := openWriteDB(ctx, absPath)
	if err != nil {
		return nil, err
	}

	readDB, err := sql.Open(driverName, buildFileURI(absPath, readParams()))
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("sqlite: open read db: %w", err)
	}
	readConns := max(minReadConns, int(maxReadConns))
	readDB.SetMaxOpenConns(readConns)
	readDB.SetMaxIdleConns(readConns)
	readDB.SetConnMaxLifetime(0)

	if err := readDB.PingContext(ctx); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("sqlite: ping read db: %w", err)
	}

	return &DB{
		writeDB: writeDB,
		readDB:  readDB,
		path:    absPath,
	}, nil
}

func openWriteDB(ctx context.Context, absPath string) (*sql.DB, error) {
	writeDB, err := sql.Open(driverName, buildFileURI(absPath, writeParams()))
	if err != nil {
		return nil, fmt.Errorf("sqlite: open write db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)

	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("sqlite: ping write db: %w", err)
	}

	if err := enforceFilePermissions(absPath); err != nil {
		_ = writeDB.Close()
		return nil, err
	}

	return writeDB, nil
}

func prepareSQLitePath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("%w: sqlite database path must not be empty", domain.ErrValidation)
	}
	if strings.EqualFold(trimmed, ":memory:") || strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		return "", fmt.Errorf("%w: sqlite database path must be a regular filesystem path", domain.ErrValidation)
	}

	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("sqlite: resolve database path: %w", err)
	}

	parentDir := filepath.Dir(absPath)
	if err := os.MkdirAll(parentDir, dbDirPerm); err != nil {
		return "", fmt.Errorf("sqlite: create parent directory: %w", err)
	}

	if err := rejectSymlinksAndNonRegular(absPath); err != nil {
		return "", err
	}

	// Pre-create a brand new database file with 0600 permissions before SQLite
	// initializes WAL/SHM sidecar files so sidecars inherit restrictive permissions.
	if _, err := os.Lstat(absPath); errors.Is(err, os.ErrNotExist) {
		f, createErr := os.OpenFile(absPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, dbFilePerm)
		if createErr == nil {
			_ = f.Close()
		} else if !errors.Is(createErr, os.ErrExist) {
			return "", fmt.Errorf("sqlite: initialize database file: %w", createErr)
		}
	}

	// Tighten permissions on pre-existing DB and any existing WAL/SHM sidecars
	// before sql.Open/PingContext so newly created sidecars also inherit 0600.
	if err := enforceFilePermissions(absPath); err != nil {
		return "", err
	}

	return absPath, nil
}

func rejectSymlinksAndNonRegular(absPath string) error {
	candidates := []string{
		absPath,
		absPath + "-wal",
		absPath + "-shm",
	}
	for _, p := range candidates {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("sqlite: inspect %s: %w", filepath.Base(p), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: sqlite path %s must not be a symlink", domain.ErrValidation, filepath.Base(p))
		}
		if info.IsDir() {
			return fmt.Errorf("%w: sqlite path %s must not be a directory", domain.ErrValidation, filepath.Base(p))
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: sqlite path %s must be a regular file", domain.ErrValidation, filepath.Base(p))
		}
	}
	return nil
}

func enforceFilePermissions(absPath string) error {
	if err := rejectSymlinksAndNonRegular(absPath); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := os.Chmod(absPath, dbFilePerm); err != nil {
		return fmt.Errorf("sqlite: enforce 0600 permissions on database file: %w", err)
	}
	for _, sidecar := range []string{absPath + "-wal", absPath + "-shm"} {
		info, err := os.Lstat(sidecar)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("sqlite: inspect %s: %w", filepath.Base(sidecar), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: sqlite path %s must not be a symlink", domain.ErrValidation, filepath.Base(sidecar))
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: sqlite path %s must be a regular file", domain.ErrValidation, filepath.Base(sidecar))
		}
		if err := os.Chmod(sidecar, dbFilePerm); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("sqlite: enforce 0600 permissions on %s: %w", filepath.Base(sidecar), err)
		}
	}
	return nil
}

func basePragmaParams() []string {
	return []string{
		fmt.Sprintf("_pragma=busy_timeout(%d)", busyTimeoutMS),
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		"_pragma=foreign_keys(1)",
		"_pragma=temp_store(MEMORY)",
	}
}

func writeParams() []string {
	return append(basePragmaParams(), "_txlock=immediate")
}

func readParams() []string {
	return append(basePragmaParams(), "_pragma=query_only(1)")
}

func buildFileURI(absPath string, params []string) string {
	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: strings.Join(params, "&"),
	}
	return u.String()
}
