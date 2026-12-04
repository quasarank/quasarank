package embeds

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/google/uuid"
)

// ReasonNotConfigured marks a data source that is not wired or a SERP embed
// without a frozen snapshot.
const ReasonNotConfigured = "not_configured"

type dataReader struct {
	rank RankOverviewSource
	gsc  SearchConsoleSource
}

// NewDataReader composes the zero-cost embed reader (D7). A nil source yields
// the not-configured payload for its widget instead of an error.
func NewDataReader(rank RankOverviewSource, gsc SearchConsoleSource) EmbedDataReader {
	return &dataReader{rank: rank, gsc: gsc}
}

// ReadRankOverview delegates to the rank source; device filtering and paging
// are the source's job (R50-F3).
func (r *dataReader) ReadRankOverview(ctx context.Context, projectID uuid.UUID, q RankOverviewQuery) (RankOverviewSnapshot, error) {
	if r.rank == nil {
		return RankOverviewSnapshot{"ok": false, "reason": ReasonNotConfigured, "configs": []any{}}, nil
	}
	return r.rank.ReadRankOverview(ctx, projectID, q)
}

// ReadSearchConsolePerformance delegates to the read-only GSC source.
func (r *dataReader) ReadSearchConsolePerformance(ctx context.Context, projectID uuid.UUID, q SearchConsoleQuery) (SearchConsoleSnapshot, error) {
	if r.gsc == nil {
		return SearchConsoleSnapshot{"ok": false, "connected": false, "reason": ReasonNotConfigured, "rows": []any{}}, nil
	}
	return r.gsc.ReadSearchConsolePerformance(ctx, projectID, q)
}

// ReadSerpResults returns the frozen config.snapshot with its results sliced
// by q. It never fetches a live SERP and never mutates cfg.
func (r *dataReader) ReadSerpResults(_ context.Context, _ uuid.UUID, cfg map[string]any, q SerpResultsQuery) (SerpResultsSnapshot, error) {
	snap, ok := cfg["snapshot"].(map[string]any)
	if !ok {
		return SerpResultsSnapshot{"ok": false, "reason": ReasonNotConfigured, "results": []any{}}, nil
	}
	out := SerpResultsSnapshot(maps.Clone(snap))
	results, err := asJSONArray(snap["results"])
	if err != nil {
		return nil, err
	}
	start := min(max(q.Offset, 0), len(results))
	end := len(results)
	if q.Limit > 0 {
		end = min(start+q.Limit, len(results))
	}
	out["results"] = append([]any{}, results[start:end]...)
	return out, nil
}

// asJSONArray returns v as []any, normalizing typed slices through JSON.
func asJSONArray(v any) ([]any, error) {
	switch t := v.(type) {
	case nil:
		return []any{}, nil
	case []any:
		return t, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []any
	if err := json.Unmarshal(b, &out); err != nil {
		return []any{}, nil
	}
	return out, nil
}
