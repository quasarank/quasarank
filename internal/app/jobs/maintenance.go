package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/quasarank/quasarank/internal/infra/filecache"
)

// MaintenancePruneHandler implements the built-in daily maintenance_prune job.
type MaintenancePruneHandler struct {
	store Store
	cache *filecache.Store
}

// NewMaintenancePruneHandler constructs the built-in maintenance_prune Handler.
func NewMaintenancePruneHandler(store Store, cache *filecache.Store) Handler {
	return &MaintenancePruneHandler{
		store: store,
		cache: cache,
	}
}

// Type returns JobTypeMaintenancePrune ("maintenance_prune").
func (h *MaintenancePruneHandler) Type() string {
	return JobTypeMaintenancePrune
}

// Execute prunes expired local filecache entries, >90-day UTC project_research_log rows,
// and >24h-expired data_refresh_claims rows, persisting counts to result_summary_json.
func (h *MaintenancePruneHandler) Execute(ctx context.Context, exec *Execution) (Outcome, error) {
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

	now := time.Now().UTC()
	if exec != nil && exec.nowFn != nil {
		now = exec.nowFn().UTC()
	}
	researchCutoffDate := now.AddDate(0, 0, -90).Format("2006-01-02")
	claimsCutoff := now.Add(-24 * time.Hour)

	researchPruned, claimsPruned, err := h.store.PruneExpiredRecords(ctx, researchCutoffDate, claimsCutoff)
	if err != nil {
		return Outcome{}, err
	}
	summary.ResearchLogsPruned = researchPruned
	summary.ClaimsPruned = claimsPruned

	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		return Outcome{}, fmt.Errorf("maintenance_prune: marshal summary: %w", err)
	}

	return Outcome{
		Status:  StatusCompleted,
		Summary: summaryJSON,
	}, nil
}
