package opportunities

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

func f64(v float64) *float64 { return &v }

func boolp(v bool) *bool { return &v }

func scoreReq(ga4Connected *bool, limit int, cands ...domain.OpportunityCandidate) domain.OpportunityScoreRequest {
	return domain.OpportunityScoreRequest{
		ProjectContext: domain.ProjectContextMeta{Domain: "example.com"},
		Payload: domain.OpportunityScorePayload{
			Candidates:   cands,
			GA4Connected: ga4Connected,
			Limit:        limit,
		},
	}
}

func mustScore(t *testing.T, req domain.OpportunityScoreRequest) domain.OpportunityScoreResponse {
	t.Helper()
	resp, err := NewLocalScorer().Score(context.Background(), req)
	if err != nil {
		t.Fatalf("Score() error = %v", err)
	}
	if resp.Status != domain.StatusOK {
		t.Fatalf("Status = %q, want %q", resp.Status, domain.StatusOK)
	}
	if resp.Meta.ProviderVersion != ProviderVersion || resp.Meta.Degraded {
		t.Fatalf("Meta = %+v, want provider %q and not degraded", resp.Meta, ProviderVersion)
	}
	if resp.Result.Formula != Formula {
		t.Errorf("Formula = %q, want %q", resp.Result.Formula, Formula)
	}
	return resp
}

func itemByURL(t *testing.T, items []domain.OpportunityScoredItem, url string) domain.OpportunityScoredItem {
	t.Helper()
	for _, it := range items {
		if it.URL == url {
			return it
		}
	}
	t.Fatalf("no item with URL %q in %+v", url, items)
	return domain.OpportunityScoredItem{}
}

func assertComponents(t *testing.T, it domain.OpportunityScoredItem, demand, bv, reach float64) {
	t.Helper()
	if it.ScoreComponents == nil {
		t.Fatalf("%s: ScoreComponents = nil, want %v/%v/%v", it.URL, demand, bv, reach)
	}
	got := *it.ScoreComponents
	if got.Demand != demand || got.BusinessValue != bv || got.Reachability != reach {
		t.Errorf("%s: components = %+v, want demand=%v business_value=%v reachability=%v", it.URL, got, demand, bv, reach)
	}
}

func assertScored(t *testing.T, it domain.OpportunityScoredItem, score float64, joinStatus string) {
	t.Helper()
	if it.Scored == nil || !*it.Scored {
		t.Errorf("%s: Scored = %v, want explicit true", it.URL, it.Scored)
	}
	if it.Score != score {
		t.Errorf("%s: Score = %v, want %v", it.URL, it.Score, score)
	}
	if it.JoinStatus != joinStatus {
		t.Errorf("%s: JoinStatus = %q, want %q", it.URL, it.JoinStatus, joinStatus)
	}
}

func TestPercentileRanks_TiesAndSingle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   []float64
		want []float64
	}{
		{in: []float64{}, want: []float64{}},
		{in: nil, want: []float64{}},
		{in: []float64{5}, want: []float64{1.0}},
		{in: []float64{1, 2, 2, 4}, want: []float64{0, 1.0 / 3, 1.0 / 3, 1}},
		{in: []float64{3, 3, 3}, want: []float64{0, 0, 0}},
	}
	for _, tc := range cases {
		got := percentileRanks(tc.in)
		if got == nil || !slices.Equal(got, tc.want) {
			t.Errorf("percentileRanks(%v) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestLocalScorer_ModeBCeilingSeventy(t *testing.T) {
	t.Parallel()

	a := domain.OpportunityCandidate{URL: "https://example.com/a", NormalizedPage: "example.com/a", Impressions: 1000, Clicks: 12, CTR: 0.012, Position: 4}
	b := domain.OpportunityCandidate{URL: "https://example.com/b", NormalizedPage: "example.com/b", Impressions: 10, Position: 20}
	resp := mustScore(t, scoreReq(boolp(false), 0, b, a))
	res := resp.Result

	if len(res.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(res.Items))
	}
	if res.Items[0].URL != a.URL || res.Items[1].URL != b.URL {
		t.Errorf("order = [%s %s], want [a b]", res.Items[0].URL, res.Items[1].URL)
	}
	itA, itB := res.Items[0], res.Items[1]
	assertScored(t, itA, 70, JoinStatusGSCOnly)
	assertScored(t, itB, 0, JoinStatusGSCOnly)
	assertComponents(t, itA, 1, 0, 1)
	assertComponents(t, itB, 0, 0, 0)
	if itA.NormalizedPage != "example.com/a" || itA.Impressions != 1000 || itA.Clicks != 12 || itA.CTR != 0.012 || itA.Position != 4 {
		t.Errorf("item A telemetry not carried through: %+v", itA)
	}

	if res.BusinessValueMetric != MetricNone {
		t.Errorf("BusinessValueMetric = %q, want %q", res.BusinessValueMetric, MetricNone)
	}
	if res.EngagementFallback {
		t.Error("EngagementFallback = true, want false")
	}
	if res.GA4Connected == nil || *res.GA4Connected {
		t.Errorf("GA4Connected = %v, want explicit false", res.GA4Connected)
	}
	if !slices.Equal(res.Warnings, []string{WarningGA4NotConnectedFallback}) {
		t.Errorf("Warnings = %v, want [%s]", res.Warnings, WarningGA4NotConnectedFallback)
	}

	// A nil GA4Connected is Mode B as well.
	nilResp := mustScore(t, scoreReq(nil, 0, a, b))
	if nilResp.Result.Items[0].Score != 70 || !slices.Contains(nilResp.Result.Warnings, WarningGA4NotConnectedFallback) {
		t.Errorf("nil GA4Connected result = %+v, want Mode B", nilResp.Result)
	}
}

func TestLocalScorer_ModeARestrictedMetricsNeverCoerce(t *testing.T) {
	t.Parallel()

	// p1 leads demand and reachability; p2 trails both.
	base := func(p1ER, p2ER, p1KE, p2KE, p1SKER, p2SKER *float64) (domain.OpportunityCandidate, domain.OpportunityCandidate) {
		p1 := domain.OpportunityCandidate{URL: "https://example.com/p1", Impressions: 100, Position: 5, GA4Joined: true,
			EngagementRate: p1ER, KeyEvents: p1KE, SessionKeyEventRate: p1SKER}
		p2 := domain.OpportunityCandidate{URL: "https://example.com/p2", Impressions: 50, Position: 10, GA4Joined: true,
			EngagementRate: p2ER, KeyEvents: p2KE, SessionKeyEventRate: p2SKER}
		return p1, p2
	}

	type want struct {
		metric           string
		fallback         bool
		warnings         []string
		p1BV, p2BV       float64
		p1Score, p2Score float64
	}
	cases := []struct {
		name  string
		cands func() (domain.OpportunityCandidate, domain.OpportunityCandidate)
		want  want
	}{
		{
			// R20-F6: a restricted (nil) KeyEvents never triggers the engagement fallback,
			// even when every engagement rate is present.
			name: "restricted key events never fall back to engagement rate",
			cands: func() (domain.OpportunityCandidate, domain.OpportunityCandidate) {
				return base(f64(0.2), f64(0.8), nil, f64(3), nil, f64(0.1))
			},
			want: want{metric: MetricNone, fallback: false, warnings: []string{WarningGA4MetricsRestricted}, p1BV: 0, p2BV: 0, p1Score: 70, p2Score: 0},
		},
		{
			name: "restricted key events with a nil engagement rate score zero business value",
			cands: func() (domain.OpportunityCandidate, domain.OpportunityCandidate) {
				return base(nil, f64(0.8), nil, f64(3), nil, f64(0.1))
			},
			want: want{metric: MetricNone, fallback: false, warnings: []string{WarningGA4MetricsRestricted}, p1BV: 0, p2BV: 0, p1Score: 70, p2Score: 0},
		},
		{
			name: "restricted_metrics listing marks values restricted even when present",
			cands: func() (domain.OpportunityCandidate, domain.OpportunityCandidate) {
				p1, p2 := base(f64(0.2), f64(0.8), f64(5), f64(1), f64(0.9), f64(0.1))
				p1.RestrictedMetrics = []string{"sessionKeyEventRate"}
				return p1, p2
			},
			want: want{metric: MetricNone, fallback: false, warnings: []string{WarningGA4MetricsRestricted}, p1BV: 0, p2BV: 0, p1Score: 70, p2Score: 0},
		},
		{
			name: "unrestricted all-zero key events fall back to engagement rate",
			cands: func() (domain.OpportunityCandidate, domain.OpportunityCandidate) {
				return base(f64(0.2), f64(0.8), f64(0), f64(0), f64(0), f64(0))
			},
			want: want{metric: MetricEngagementRate, fallback: true, warnings: nil, p1BV: 0, p2BV: 1, p1Score: 70, p2Score: 30},
		},
		{
			name: "unrestricted key events use session key event rate",
			cands: func() (domain.OpportunityCandidate, domain.OpportunityCandidate) {
				return base(f64(0.9), f64(0.1), f64(2), f64(0), f64(0.05), f64(0.4))
			},
			want: want{metric: MetricSessionKeyEventRate, fallback: false, warnings: nil, p1BV: 0, p2BV: 1, p1Score: 70, p2Score: 30},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p1, p2 := tc.cands()
			res := mustScore(t, scoreReq(boolp(true), 0, p2, p1)).Result

			if res.BusinessValueMetric != tc.want.metric {
				t.Errorf("BusinessValueMetric = %q, want %q", res.BusinessValueMetric, tc.want.metric)
			}
			if res.EngagementFallback != tc.want.fallback {
				t.Errorf("EngagementFallback = %v, want %v", res.EngagementFallback, tc.want.fallback)
			}
			if !slices.Equal(res.Warnings, tc.want.warnings) {
				t.Errorf("Warnings = %v, want %v", res.Warnings, tc.want.warnings)
			}
			if res.GA4Connected == nil || !*res.GA4Connected {
				t.Errorf("GA4Connected = %v, want explicit true", res.GA4Connected)
			}
			it1, it2 := itemByURL(t, res.Items, p1.URL), itemByURL(t, res.Items, p2.URL)
			assertScored(t, it1, tc.want.p1Score, JoinStatusJoined)
			assertScored(t, it2, tc.want.p2Score, JoinStatusJoined)
			assertComponents(t, it1, 1, tc.want.p1BV, 1)
			assertComponents(t, it2, 0, tc.want.p2BV, 0)
		})
	}

	t.Run("unmatched candidates are unscored and trail by impressions", func(t *testing.T) {
		t.Parallel()
		p1, p2 := base(f64(0.9), f64(0.1), f64(2), f64(0), f64(0.05), f64(0.4))
		u1 := domain.OpportunityCandidate{URL: "https://example.com/u1", Impressions: 5000, Position: 4}
		u2 := domain.OpportunityCandidate{URL: "https://example.com/u2", Impressions: 9000, Position: 4}
		res := mustScore(t, scoreReq(boolp(true), 0, u1, p2, u2, p1)).Result

		gotOrder := make([]string, 0, len(res.Items))
		for _, it := range res.Items {
			gotOrder = append(gotOrder, it.URL)
		}
		wantOrder := []string{p1.URL, p2.URL, u2.URL, u1.URL}
		if !slices.Equal(gotOrder, wantOrder) {
			t.Fatalf("order = %v, want %v", gotOrder, wantOrder)
		}
		// Unmatched rows are outside the scoring population: p1 still owns the top demand rank.
		assertComponents(t, res.Items[0], 1, 0, 1)
		for _, it := range res.Items[2:] {
			if it.Scored == nil || *it.Scored {
				t.Errorf("%s: Scored = %v, want explicit false", it.URL, it.Scored)
			}
			if ItemIsScored(it) {
				t.Errorf("%s: ItemIsScored = true, want false", it.URL)
			}
			if it.Score != 0 || it.ScoreComponents != nil || it.JoinStatus != JoinStatusGSCOnly {
				t.Errorf("%s: unmatched item = %+v, want score 0, nil components, gsc_only", it.URL, it)
			}
		}
		if slices.Contains(res.Warnings, WarningGA4NotConnectedFallback) {
			t.Errorf("Mode A Warnings = %v, must not carry %s", res.Warnings, WarningGA4NotConnectedFallback)
		}
	})
}

func TestLocalScorer_SortTruncateAndRemoteV1Compat(t *testing.T) {
	t.Parallel()

	t.Run("limit defaults and caps", func(t *testing.T) {
		t.Parallel()
		cands := make([]domain.OpportunityCandidate, 0, 120)
		for i := range 120 {
			cands = append(cands, domain.OpportunityCandidate{
				URL:         fmt.Sprintf("https://example.com/p%03d", i),
				Impressions: int64(10 + i),
				Position:    4 + float64(i%16),
			})
		}
		for _, tc := range []struct{ limit, want int }{{0, DefaultLimit}, {-3, DefaultLimit}, {500, MaxLimit}, {3, 3}, {100, 100}} {
			res := mustScore(t, scoreReq(boolp(false), tc.limit, cands...)).Result
			if len(res.Items) != tc.want {
				t.Errorf("Limit %d: len(Items) = %d, want %d", tc.limit, len(res.Items), tc.want)
			}
			for i := 1; i < len(res.Items); i++ {
				if res.Items[i].Score > res.Items[i-1].Score {
					t.Fatalf("Limit %d: items not sorted by score desc at %d: %v > %v", tc.limit, i, res.Items[i].Score, res.Items[i-1].Score)
				}
			}
		}
	})

	t.Run("ties break by impressions then url", func(t *testing.T) {
		t.Parallel()
		cands := []domain.OpportunityCandidate{
			{URL: "https://example.com/b", Impressions: 100, Position: 8},
			{URL: "https://example.com/a", Impressions: 100, Position: 8},
			{URL: "https://example.com/c", Impressions: 100, Position: 8},
		}
		res := mustScore(t, scoreReq(boolp(false), 0, cands...)).Result
		got := []string{res.Items[0].URL, res.Items[1].URL, res.Items[2].URL}
		want := []string{"https://example.com/a", "https://example.com/b", "https://example.com/c"}
		if !slices.Equal(got, want) {
			t.Errorf("order = %v, want %v", got, want)
		}
	})

	t.Run("components rounded to four decimals", func(t *testing.T) {
		t.Parallel()
		cands := []domain.OpportunityCandidate{
			{URL: "https://example.com/d0", Impressions: 10, Position: 9},
			{URL: "https://example.com/d1", Impressions: 20, Position: 9},
			{URL: "https://example.com/d2", Impressions: 30, Position: 9},
			{URL: "https://example.com/d3", Impressions: 40, Position: 9},
		}
		res := mustScore(t, scoreReq(boolp(false), 0, cands...)).Result
		wantDemand := map[string]float64{
			"https://example.com/d0": 0,
			"https://example.com/d1": 0.3333,
			"https://example.com/d2": 0.6667,
			"https://example.com/d3": 1,
		}
		for url, d := range wantDemand {
			it := itemByURL(t, res.Items, url)
			assertComponents(t, it, d, 0, 0)
			wantScore := math.Round(100 * (0.5 * d))
			if it.Score != wantScore {
				t.Errorf("%s: Score = %v, want %v", url, it.Score, wantScore)
			}
		}
	})

	t.Run("v1 remote ok-200 item counts as scored", func(t *testing.T) {
		t.Parallel()
		cassette := dummyvendor.Load(t, "remote_capability", "ok-200")
		var body struct {
			Result domain.OpportunityScoreResult `json:"result"`
		}
		if err := json.Unmarshal(cassette.Response.Body, &body); err != nil {
			t.Fatalf("decode cassette: %v", err)
		}
		if len(body.Result.Items) != 1 {
			t.Fatalf("len(Items) = %d, want 1", len(body.Result.Items))
		}
		if it := body.Result.Items[0]; it.Scored != nil || !ItemIsScored(it) {
			t.Errorf("ok-200 item Scored = %v, ItemIsScored = %v, want nil and true", it.Scored, ItemIsScored(it))
		}
		if !ItemIsScored(domain.OpportunityScoredItem{Scored: boolp(true)}) || ItemIsScored(domain.OpportunityScoredItem{Scored: boolp(false)}) {
			t.Error("ItemIsScored must follow an explicit Scored value")
		}
	})

	t.Run("empty candidates", func(t *testing.T) {
		t.Parallel()
		res := mustScore(t, scoreReq(boolp(false), 0)).Result
		if len(res.Items) != 0 {
			t.Errorf("Items = %+v, want empty", res.Items)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := NewLocalScorer().Score(ctx, scoreReq(nil, 0)); err == nil {
			t.Error("Score() with a canceled context returned nil error")
		}
	})
}

func TestSortScoredItems_StableNilScoredCountsAsScored(t *testing.T) {
	t.Parallel()

	items := []domain.OpportunityScoredItem{
		{URL: "https://example.com/b", Score: 99, Impressions: 10, Scored: boolp(false)},
		{URL: "https://example.com/z", Score: 50, Impressions: 10, Action: "first"},
		{URL: "https://example.com/z", Score: 50, Impressions: 10, Scored: boolp(true), Action: "second"},
		{URL: "https://example.com/y", Score: 0, Impressions: 999, Scored: boolp(false)},
		{URL: "https://example.com/a", Score: 50, Impressions: 10},
		{URL: "https://example.com/c", Score: 50, Impressions: 20, Scored: boolp(true)},
		{URL: "https://example.com/d", Score: 60, Impressions: 1},
	}
	SortScoredItems(items)

	got := make([]string, 0, len(items))
	for _, it := range items {
		got = append(got, it.URL+"|"+it.Action)
	}
	want := []string{
		"https://example.com/d|",
		"https://example.com/c|",
		"https://example.com/a|",
		"https://example.com/z|first",
		"https://example.com/z|second",
		"https://example.com/b|",
		"https://example.com/y|",
	}
	if !slices.Equal(got, want) {
		t.Errorf("SortScoredItems order =\n%v\nwant\n%v", got, want)
	}

	if out := TruncateScoredItems(items, 2); len(out) != 2 || out[0].URL != "https://example.com/d" {
		t.Errorf("TruncateScoredItems(items, 2) = %+v, want the first two items", out)
	}
	if out := TruncateScoredItems(items, 0); len(out) != len(items) {
		t.Errorf("TruncateScoredItems(items, 0) kept %d items, want %d (default limit 50 exceeds the input)", len(out), len(items))
	}
	if out := TruncateScoredItems(nil, 10); len(out) != 0 {
		t.Errorf("TruncateScoredItems(nil, 10) = %+v, want empty", out)
	}
}
