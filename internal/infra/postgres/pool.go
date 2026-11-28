package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// MinPoolConns is the minimum permitted pgxpool MaxConns value.
	MinPoolConns int32 = 1
	// MaxPoolConns is the hard ceiling for local PostgreSQL pool connections.
	MaxPoolConns int32 = 10
)

// OpenPool opens and verifies a pgxpool.Pool whose MaxConns is strictly bounded
// to [1, 10]. Validation fails before parsing or opening any network connection.
func OpenPool(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error) {
	if maxConns < MinPoolConns || maxConns > MaxPoolConns {
		return nil, fmt.Errorf("postgres: maxConns must be between %d and %d, got %d", MinPoolConns, MaxPoolConns, maxConns)
	}
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres: database DSN must not be empty")
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("postgres: failed to parse database DSN")
	}
	cfg.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: create connection pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping database: %w", err)
	}

	return pool, nil
}
