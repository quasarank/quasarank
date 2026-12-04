package embeds_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/embeds"
)

type fakeRankSource struct{ calls []rankCall }

func (f *fakeRankSource) ReadRankOverview(_ context.Context, projectID uuid.UUID, q embeds.RankOverviewQuery) (embeds.RankOverviewSnapshot, error) {
	f.calls = append(f.calls, rankCall{projectID, q})
	return embeds.RankOverviewSnapshot{"configs": []any{"live"}}, nil
}

type fakeGSCSource struct{ calls []gscCall }

func (f *fakeGSCSource) ReadSearchConsolePerformance(_ context.Context, projectID uuid.UUID, q embeds.SearchConsoleQuery) (embeds.SearchConsoleSnapshot, error) {
	f.calls = append(f.calls, gscCall{projectID, q})
	return embeds.SearchConsoleSnapshot{"ok": true}, nil
}

func TestDataReader_NilSourcesAndFrozenSerp(t *testing.T) {
	ctx := context.Background()
	r := embeds.NewDataReader(nil, nil)

	gsc, err := r.ReadSearchConsolePerformance(ctx, projectA, embeds.SearchConsoleQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ReadSearchConsolePerformance(nil source): %v", err)
	}
	if got := mustJSON(t, gsc); got != `{"connected":false,"ok":false,"reason":"not_configured","rows":[]}` {
		t.Fatalf("nil GSC source = %s", got)
	}
	rank, err := r.ReadRankOverview(ctx, projectA, embeds.RankOverviewQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ReadRankOverview(nil source): %v", err)
	}
	if got := mustJSON(t, rank); got != `{"configs":[],"ok":false,"reason":"not_configured"}` {
		t.Fatalf("nil rank source = %s", got)
	}

	results := []any{
		map[string]any{"rank": 1.0}, map[string]any{"rank": 2.0}, map[string]any{"rank": 3.0},
		map[string]any{"rank": 4.0}, map[string]any{"rank": 5.0},
	}
	cfg := map[string]any{
		"snapshot_key": "res-1",
		"snapshot":     map[string]any{"query": "crm software", "results": results},
	}
	page, err := r.ReadSerpResults(ctx, projectA, cfg, embeds.SerpResultsQuery{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("ReadSerpResults: %v", err)
	}
	want := embeds.SerpResultsSnapshot{"query": "crm software", "results": []any{results[1], results[2]}}
	if !reflect.DeepEqual(page, want) {
		t.Fatalf("SERP page = %#v, want %#v", page, want)
	}
	if got := cfg["snapshot"].(map[string]any)["results"].([]any); len(got) != 5 {
		t.Fatalf("ReadSerpResults mutated the stored snapshot: %d results", len(got))
	}
	tail, err := r.ReadSerpResults(ctx, projectA, cfg, embeds.SerpResultsQuery{Limit: 10, Offset: 4})
	if err != nil || !reflect.DeepEqual(tail["results"], []any{results[4]}) {
		t.Fatalf("SERP tail = %#v, %v", tail, err)
	}
	past, err := r.ReadSerpResults(ctx, projectA, cfg, embeds.SerpResultsQuery{Limit: 10, Offset: 99})
	if err != nil || !reflect.DeepEqual(past["results"], []any{}) {
		t.Fatalf("SERP past the end = %#v, %v", past, err)
	}
	missing, err := r.ReadSerpResults(ctx, projectA, map[string]any{}, embeds.SerpResultsQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ReadSerpResults(no snapshot): %v", err)
	}
	if got := mustJSON(t, missing); got != `{"ok":false,"reason":"not_configured","results":[]}` {
		t.Fatalf("no snapshot = %s", got)
	}

	// Live sources receive the pinned project and the query unchanged.
	rs, gs := &fakeRankSource{}, &fakeGSCSource{}
	live := embeds.NewDataReader(rs, gs)
	tracker := uuid.New()
	rq := embeds.RankOverviewQuery{TrackerID: &tracker, Device: "mobile", Limit: 150, Offset: 100}
	if _, err := live.ReadRankOverview(ctx, projectA, rq); err != nil {
		t.Fatalf("live rank: %v", err)
	}
	gq := embeds.SearchConsoleQuery{Type: "web", Limit: 50}
	if _, err := live.ReadSearchConsolePerformance(ctx, projectA, gq); err != nil {
		t.Fatalf("live gsc: %v", err)
	}
	if len(rs.calls) != 1 || rs.calls[0].projectID != projectA || !reflect.DeepEqual(rs.calls[0].q, rq) {
		t.Fatalf("rank source calls = %+v", rs.calls)
	}
	if len(gs.calls) != 1 || gs.calls[0].projectID != projectA || !reflect.DeepEqual(gs.calls[0].q, gq) {
		t.Fatalf("gsc source calls = %+v", gs.calls)
	}
}
