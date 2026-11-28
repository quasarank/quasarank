package jobs

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/infra/filecache"
)

// MaintenancePruneHandler implements the built-in daily maintenance_prune job.
type MaintenancePruneHandler struct {
	pool  *pgxpool.Pool
	cache *filecache.Store
}

// NewMaintenancePruneHandler constructs the built-in maintenance_prune Handler.
func NewMaintenancePruneHandler(pool *pgxpool.Pool, cache *filecache.Store) Handler {
	return &MaintenancePruneHandler{
		pool:  pool,
		cache: cache,
	}
}

// Type returns JobTypeMaintenancePrune ("maintenance_prune").
func (h *MaintenancePruneHandler) Type() string {
	return JobTypeMaintenancePrune
}

// Execute prunes expired local filecache entries, >90-day UTC project_research_log rows,
// and >24h-expired data_refresh_claims rows, persisting counts to result_summary_json.
func (h *MaintenancePruneHandler) Execute(ctx context.Context, _ *Execution) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}

	var summary MaintenancePruneSummary

	if h.cache != nil {
		removed, err := h.cache.PruneExpired()
		if err != nil {
			return Outcome{}, fmt.Errorf("maintenance_prune: prune filecache: %w", err)
		}
		summary.CacheFilesRemoved = removed
	}

	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}

	logTag, err := h.pool.Exec(ctx, `
		DELETE FROM public.project_research_log
		WHERE entry_date < ((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date - 90)
	`)
	if err != nil {
		return Outcome{}, fmt.Errorf("maintenance_prune: prune project_research_log: %w", err)
	}
	summary.ResearchLogsPruned = int(logTag.RowsAffected())

	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}

	claimTag, err := h.pool.Exec(ctx, `
		DELETE FROM public.data_refresh_claims
		WHERE next_attempt_at < NOW() - INTERVAL '24 hours'
	`)
	if err != nil {
		return Outcome{}, fmt.Errorf("maintenance_prune: prune data_refresh_claims: %w", err)
	}
	summary.ClaimsPruned = int(claimTag.RowsAffected())

	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		return Outcome{}, fmt.Errorf("maintenance_prune: marshal summary: %w", err)
	}

	return Outcome{
		Status:  StatusCompleted,
		Summary: summaryJSON,
	}, nil
}
