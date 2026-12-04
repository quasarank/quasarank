package rank_test

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// serpTask wraps items into a completed task_get entry.
func serpTask(t *testing.T, items ...map[string]any) external.DataForSEOTask {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatalf("marshal items: %v", err)
	}
	return external.DataForSEOTask{StatusCode: 20000, StatusMessage: "Ok.", Result: []json.RawMessage{raw}}
}

func organicItem(host string, rankGroup any, rankAbsolute int) map[string]any {
	return map[string]any{
		"type":          "organic",
		"rank_group":    rankGroup,
		"rank_absolute": rankAbsolute,
		"domain":        host,
		"url":           "https://" + host + "/page",
	}
}

func mustParseSERP(t *testing.T, task external.DataForSEOTask, target string) rank.ParsedSERP {
	t.Helper()
	got, err := rank.ParseSERPTask(task, target)
	if err != nil {
		t.Fatalf("ParseSERPTask: %v", err)
	}
	return got
}

func TestParseSERP_TargetMatchBoundaries(t *testing.T) {
	t.Run("lookalike hosts never match, a subdomain does", func(t *testing.T) {
		got := mustParseSERP(t, serpTask(t,
			organicItem("notexample.com", 1, 1),
			organicItem("example.com.evil.io", 2, 2),
			organicItem("example.co", 3, 3),
			organicItem("blog.example.com", 4, 4),
		), "example.com")
		if !intPtrEq(got.Position, 4) || got.URL == nil || *got.URL != "https://blog.example.com/page" {
			t.Fatalf("parsed = position %s url %v, want 4 at the blog.example.com page", fmtIntPtr(got.Position), got.URL)
		}
	})

	t.Run("host match is case-insensitive", func(t *testing.T) {
		got := mustParseSERP(t, serpTask(t, organicItem("WWW.Example.com", 6, 9)), "example.com")
		if !intPtrEq(got.Position, 6) {
			t.Fatalf("WWW.Example.com position = %s, want 6", fmtIntPtr(got.Position))
		}
	})

	t.Run("goto breadcrumb host is credited at rank_group with the goto URL", func(t *testing.T) {
		c := dummyvendor.Load(t, "dataforseo_v3", "serp-rank-task-get-goto-200")
		var env external.DataForSEOEnvelope
		if err := json.Unmarshal(c.Response.Body, &env); err != nil || len(env.Tasks) != 1 {
			t.Fatalf("decode goto cassette: %v (%d tasks)", err, len(env.Tasks))
		}
		got := mustParseSERP(t, env.Tasks[0], "example.com")
		if !intPtrEq(got.Position, 2) {
			t.Fatalf("goto position = %s, want rank_group 2 (not rank_absolute 5)", fmtIntPtr(got.Position))
		}
		if got.URL == nil || *got.URL != "https://www.google.com/goto?url=abc" {
			t.Fatalf("goto URL = %v, want the /goto URL kept for Phase 4", got.URL)
		}
	})

	t.Run("nil rank_group falls back to rank_absolute", func(t *testing.T) {
		got := mustParseSERP(t, serpTask(t, organicItem("example.com", nil, 7)), "example.com")
		if !intPtrEq(got.Position, 7) {
			t.Fatalf("position = %s, want rank_absolute 7", fmtIntPtr(got.Position))
		}
	})

	t.Run("non-organic items never rank but feed deduped ordered features", func(t *testing.T) {
		got := mustParseSERP(t, serpTask(t,
			map[string]any{"type": "organic", "rank_group": 1, "rank_absolute": 1, "domain": "alpha.example.org", "url": "https://alpha.example.org/"},
			map[string]any{"type": "people_also_ask", "rank_group": 1, "rank_absolute": 2, "domain": "example.com"},
			map[string]any{"type": "organic", "rank_group": 2, "rank_absolute": 3, "domain": "beta.example.net", "url": "https://beta.example.net/"},
			map[string]any{"type": "", "rank_group": 3, "rank_absolute": 4},
		), "example.com")
		if got.Position != nil || got.URL != nil {
			t.Fatalf("parsed = position %s url %v, want no match", fmtIntPtr(got.Position), got.URL)
		}
		if want := []string{"organic", "people_also_ask"}; !slices.Equal(got.Features, want) {
			t.Fatalf("features = %q, want %q", got.Features, want)
		}
	})

	t.Run("40501 no search results is an empty SERP", func(t *testing.T) {
		got := mustParseSERP(t, external.DataForSEOTask{StatusCode: 40501, StatusMessage: "No Search Results."}, "example.com")
		if got.Position != nil || got.URL != nil || got.Features == nil || len(got.Features) != 0 {
			t.Fatalf("40501 = position %s url %v features %#v, want nil/nil/[]", fmtIntPtr(got.Position), got.URL, got.Features)
		}
	})

	t.Run("malformed result is an invalid response", func(t *testing.T) {
		task := external.DataForSEOTask{StatusCode: 20000, Result: []json.RawMessage{json.RawMessage(`{"items":"oops"}`)}}
		if _, err := rank.ParseSERPTask(task, "example.com"); !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("malformed result err = %v, want ErrInvalidResponse", err)
		}
	})
}

// TestParseSERP_FirstMatchWithoutPositionIsUnranked pins Spec 3.3 Phase 2 step 3: only
// the FIRST organic item of the target counts. When it carries neither rank_group nor
// rank_absolute the target has no position but keeps that item's URL (url =
// organicMatch.URL), and a later matching item is never credited.
func TestParseSERP_FirstMatchWithoutPositionIsUnranked(t *testing.T) {
	got := mustParseSERP(t, serpTask(t,
		map[string]any{"type": "organic", "domain": "alpha.example.org", "rank_group": 1, "rank_absolute": 1, "url": "https://alpha.example.org/"},
		map[string]any{"type": "organic", "domain": "www.example.com", "url": "https://www.example.com/first"},
		organicItem("blog.example.com", 3, 3),
	), "example.com")
	if got.Position != nil || got.URL == nil || *got.URL != "https://www.example.com/first" {
		t.Fatalf("parsed = position %s url %v, want no position at the first match's URL (the later blog.example.com item is not the first match)",
			fmtIntPtr(got.Position), got.URL)
	}
	if want := []string{"organic"}; !slices.Equal(got.Features, want) {
		t.Fatalf("features = %q, want %q", got.Features, want)
	}
}
