package embeds_test

import (
	"errors"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func TestRateLimiter_SlidingWindowAndPrune(t *testing.T) {
	clk := fakeclock.New(fixedStart)
	l := embeds.NewRateLimiter(embeds.DefaultRateLimit, embeds.DefaultRateWindow, clk.Now)

	for i := 0; i < 60; i++ {
		if !l.Allow("a") {
			t.Fatalf("request %d denied, want the first 60 allowed", i+1)
		}
	}
	if l.Allow("a") {
		t.Fatal("61st request in the window allowed, want denied")
	}
	if !l.Allow("b") {
		t.Fatal("key b denied by key a's bucket, want independent keys")
	}
	clk.Advance(60 * time.Second)
	if !l.Allow("a") {
		t.Fatal("request after the window slid past denied, want allowed")
	}

	// Sliding, not fixed: half the budget at t, half at t+30s; at t+60s only
	// the first half has expired.
	s := embeds.NewRateLimiter(60, 60*time.Second, clk.Now)
	for i := 0; i < 30; i++ {
		s.Allow("s")
	}
	clk.Advance(30 * time.Second)
	for i := 0; i < 30; i++ {
		if !s.Allow("s") {
			t.Fatalf("second-half request %d denied", i+1)
		}
	}
	if s.Allow("s") {
		t.Fatal("request over budget allowed")
	}
	clk.Advance(30 * time.Second)
	for i := 0; i < 30; i++ {
		if !s.Allow("s") {
			t.Fatalf("request %d after the first half expired denied", i+1)
		}
	}
	if s.Allow("s") {
		t.Fatal("31st request after a half-window slide allowed, want denied")
	}

	// Idle buckets are pruned after two minutes.
	if n := embeds.BucketCountForTest(l); n != 2 {
		t.Fatalf("bucket count = %d, want 2 (a and b)", n)
	}
	clk.Advance(2 * time.Minute)
	if !l.Allow("c") {
		t.Fatal("fresh key denied")
	}
	if n := embeds.BucketCountForTest(l); n != 1 {
		t.Fatalf("bucket count after 2 idle minutes = %d, want 1", n)
	}
}

func TestClassifyAction(t *testing.T) {
	forbidden := []string{
		"save_keywords", "run_rank_check", "run_audit", "write",
		"create_report", "update_project", "delete_embed", "save_x", "run_x",
		"trigger_crawl", "revoke_embed", "submit_url", "import_keywords",
		"SAVE_KEYWORDS",
	}
	for _, w := range []embeds.WidgetType{embeds.WidgetRankOverview, embeds.WidgetSearchConsole, embeds.WidgetSerpResults} {
		for _, a := range forbidden {
			if err := embeds.ClassifyAction(a, w); !errors.Is(err, embeds.ErrActionForbidden) {
				t.Fatalf("ClassifyAction(%q, %s) = %v, want ErrActionForbidden", a, w, err)
			}
		}
		for _, a := range []string{"get_report", "list_projects", "", "rank_overview_x"} {
			if err := embeds.ClassifyAction(a, w); !errors.Is(err, embeds.ErrActionNotFound) {
				t.Fatalf("ClassifyAction(%q, %s) = %v, want ErrActionNotFound", a, w, err)
			}
		}
		if err := embeds.ClassifyAction(string(w), w); err != nil {
			t.Fatalf("ClassifyAction(%q, %s) = %v, want nil", w, w, err)
		}
	}
	if err := embeds.ClassifyAction("serp_results", embeds.WidgetRankOverview); !errors.Is(err, embeds.ErrWidgetMismatch) {
		t.Fatalf("serp_results on a rank embed = %v, want ErrWidgetMismatch", err)
	}
	if err := embeds.ClassifyAction("search_console_performance", embeds.WidgetSerpResults); !errors.Is(err, embeds.ErrWidgetMismatch) {
		t.Fatalf("GSC action on a SERP embed = %v, want ErrWidgetMismatch", err)
	}
}
