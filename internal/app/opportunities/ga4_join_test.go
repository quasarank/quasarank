package opportunities_test

import (
	"math"
	"slices"
	"testing"

	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/domain"
)

func fp(v float64) *float64 { return &v }

func ip(v int64) *int64 { return &v }

// landingRow builds a GA4 landing-page row with every metric present.
func landingRow(host, page string, sessions int64, engagement, keyEvents, rate float64) opportunities.GA4LandingPageRow {
	return opportunities.GA4LandingPageRow{
		HostName:            host,
		LandingPage:         page,
		Sessions:            sessions,
		ActiveUsers:         ip(sessions),
		EngagedSessions:     ip(sessions / 2),
		EngagementRate:      fp(engagement),
		KeyEvents:           fp(keyEvents),
		SessionKeyEventRate: fp(rate),
	}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestIndexGA4LandingPages_AntiHomepagePollution(t *testing.T) {
	t.Parallel()

	rows := []opportunities.GA4LandingPageRow{
		landingRow("acme.io", "", 500, 0.9, 50, 0.1),
		landingRow("acme.io", "(not set)", 400, 0.9, 40, 0.1),
		landingRow("acme.io", "pricing", 300, 0.9, 30, 0.1),
		landingRow("acme.io", "/", 7, 0.4, 1, 0.2),
	}
	idx, invalid := opportunities.IndexGA4LandingPages(rows)
	if invalid != 3 {
		t.Errorf("invalid = %d, want 3", invalid)
	}
	if len(idx) != 1 {
		t.Fatalf("index = %+v, want only the real / row", idx)
	}
	home, ok := idx["acme.io/"]
	if !ok {
		t.Fatalf("index lacks acme.io/: %+v", idx)
	}
	if home.Sessions != 7 || home.SourceRows != 1 || *home.KeyEvents != 1 {
		t.Errorf("acme.io/ = %+v, want only the 7-session / row", home)
	}
}

func TestIndexGA4LandingPages_RatioMerge(t *testing.T) {
	t.Parallel()

	t.Run("a single row keeps its rates verbatim", func(t *testing.T) {
		t.Parallel()
		idx, _ := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{landingRow("acme.io", "/docs", 10, 0.61, 9, 0.37)})
		m := idx["acme.io/docs"]
		if m.SessionKeyEventRate == nil || *m.SessionKeyEventRate != 0.37 || *m.EngagementRate != 0.61 || *m.KeyEvents != 9 {
			t.Errorf("docs = %+v, want rate 0.37 verbatim", m)
		}
		if m.SourceRows != 1 || len(m.RestrictedMetrics) != 0 {
			t.Errorf("docs SourceRows %d restricted %v, want 1 and none", m.SourceRows, m.RestrictedMetrics)
		}
	})

	t.Run("colliding rows sum counts and session-weight the rates", func(t *testing.T) {
		t.Parallel()
		idx, invalid := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{
			landingRow("acme.io", "/pricing", 100, 0.5, 30, 0.2),
			landingRow("acme.io", "/pricing/", 300, 0.7, 870, 0.6),
		})
		if invalid != 0 || len(idx) != 1 {
			t.Fatalf("invalid %d index %+v, want one merged key", invalid, idx)
		}
		m := idx["acme.io/pricing"]
		if m.Sessions != 400 || *m.KeyEvents != 900 || m.SourceRows != 2 {
			t.Errorf("pricing = sessions %d keyEvents %v rows %d, want 400/900/2", m.Sessions, *m.KeyEvents, m.SourceRows)
		}
		if !approx(*m.SessionKeyEventRate, 0.5) {
			t.Errorf("sessionKeyEventRate = %v, want 0.5 (never 2.25)", *m.SessionKeyEventRate)
		}
		if !approx(*m.EngagementRate, 0.65) {
			t.Errorf("engagementRate = %v, want 0.65", *m.EngagementRate)
		}
		if *m.ActiveUsers != 400 || *m.EngagedSessions != 200 {
			t.Errorf("activeUsers %d engagedSessions %d, want 400/200", *m.ActiveUsers, *m.EngagedSessions)
		}
	})

	t.Run("a nil metric on either row makes the merged value nil and restricted", func(t *testing.T) {
		t.Parallel()
		a := landingRow("acme.io", "/pricing", 100, 0.5, 30, 0.2)
		b := landingRow("acme.io", "/pricing/", 300, 0.7, 870, 0.6)
		b.KeyEvents = nil
		b.SessionKeyEventRate = nil
		b.RestrictedMetrics = []string{"keyEvents", "sessionKeyEventRate"}
		idx, _ := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{a, b})
		m := idx["acme.io/pricing"]
		if m.KeyEvents != nil || m.SessionKeyEventRate != nil {
			t.Errorf("merged keyEvents %v rate %v, want nil", m.KeyEvents, m.SessionKeyEventRate)
		}
		if !slices.Contains(m.RestrictedMetrics, "keyEvents") || !slices.Contains(m.RestrictedMetrics, "sessionKeyEventRate") {
			t.Errorf("RestrictedMetrics = %v, want keyEvents and sessionKeyEventRate", m.RestrictedMetrics)
		}
		if m.EngagementRate == nil || !approx(*m.EngagementRate, 0.65) {
			t.Errorf("engagementRate = %v, want 0.65", m.EngagementRate)
		}

		// A nil count with no restricted_metrics entry is still named restricted.
		c := landingRow("acme.io", "/docs", 10, 0.5, 3, 0.3)
		d := landingRow("acme.io", "/docs/", 10, 0.5, 3, 0.3)
		d.KeyEvents = nil
		idx, _ = opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{c, d})
		if m := idx["acme.io/docs"]; m.KeyEvents != nil || !slices.Equal(m.RestrictedMetrics, []string{"keyEvents"}) {
			t.Errorf("docs keyEvents %v restricted %v, want nil and [keyEvents]", m.KeyEvents, m.RestrictedMetrics)
		}
	})

	t.Run("zero sessions give rate 0 and rates clamp to [0, 1]", func(t *testing.T) {
		t.Parallel()
		idx, _ := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{
			landingRow("acme.io", "/zero", 0, 0.5, 0, 0.4),
			landingRow("acme.io", "/zero/", 0, 0.7, 0, 0.6),
			landingRow("acme.io", "/hot", 10, 1.2, 15, 1.2),
			landingRow("acme.io", "/hot/", 10, 1.2, 15, 1.2),
		})
		z := idx["acme.io/zero"]
		if z.SessionKeyEventRate == nil || *z.SessionKeyEventRate != 0 || *z.EngagementRate != 0 {
			t.Errorf("zero-session merge = rate %v engagement %v, want 0/0", z.SessionKeyEventRate, z.EngagementRate)
		}
		h := idx["acme.io/hot"]
		if *h.SessionKeyEventRate != 1 || *h.EngagementRate != 1 {
			t.Errorf("hot merge = rate %v engagement %v, want clamped 1/1", *h.SessionKeyEventRate, *h.EngagementRate)
		}
	})
}

func TestIndexGA4LandingPages_EncodingAndHostCaseJoin(t *testing.T) {
	t.Parallel()

	idx, invalid := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{
		landingRow("WWW.Acme.io", "/caf%C3%A9", 40, 0.5, 4, 0.1),
		landingRow("www.acme.io", "/Docs", 30, 0.5, 3, 0.1),
		landingRow("acme.io", "/a", 20, 0.5, 2, 0.1),
	})
	if invalid != 0 {
		t.Fatalf("invalid = %d, want 0", invalid)
	}
	cand := func(url string) domain.OpportunityCandidate {
		key, ok := opportunities.NormalizePageKey(url)
		if !ok {
			t.Fatalf("NormalizePageKey(%q) failed", url)
		}
		return domain.OpportunityCandidate{URL: url, NormalizedPage: key, Impressions: 100, Position: 5}
	}
	joined, cov := opportunities.JoinGA4([]domain.OpportunityCandidate{
		cand("https://www.acme.io/café?utm_source=x"),
		cand("https://www.acme.io/docs"),
		cand("https://acme.io:443/a"),
	}, idx)

	byURL := map[string]domain.OpportunityCandidate{}
	for _, c := range joined {
		byURL[c.URL] = c
	}
	if c := byURL["https://www.acme.io/café?utm_source=x"]; !c.GA4Joined || c.Sessions != 40 {
		t.Errorf("café candidate = %+v, want joined with 40 sessions", c)
	}
	if c := byURL["https://www.acme.io/docs"]; c.GA4Joined || c.Sessions != 0 || c.KeyEvents != nil {
		t.Errorf("/docs candidate = %+v, want gsc_only (/Docs is a different path)", c)
	}
	if c := byURL["https://acme.io:443/a"]; !c.GA4Joined || c.Sessions != 20 {
		t.Errorf(":443 candidate = %+v, want joined with 20 sessions", c)
	}
	want := opportunities.JoinCoverage{JoinedPages: 2, GSCOnlyPages: 1, UnmatchedGA4Rows: 1}
	if cov != want {
		t.Errorf("coverage = %+v, want %+v", cov, want)
	}
}

func TestJoinGA4_CopiesMetricsAndCountsUnmatchedSourceRows(t *testing.T) {
	t.Parallel()

	a := landingRow("acme.io", "/pricing", 100, 0.5, 30, 0.2)
	a.RestrictedMetrics = []string{"engagementRate"}
	a.EngagementRate = nil
	idx, _ := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{
		a,
		landingRow("acme.io", "/old", 5, 0.5, 0, 0),
		landingRow("acme.io", "/old/", 5, 0.5, 0, 0),
	})
	in := []domain.OpportunityCandidate{{URL: "https://acme.io/pricing", NormalizedPage: "acme.io/pricing", Impressions: 10, Position: 6}}
	out, cov := opportunities.JoinGA4(in, idx)
	if in[0].GA4Joined {
		t.Fatal("JoinGA4 mutated its input")
	}
	c := out[0]
	if !c.GA4Joined || c.Sessions != 100 || *c.KeyEvents != 30 || *c.SessionKeyEventRate != 0.2 || c.EngagementRate != nil {
		t.Errorf("joined candidate = %+v", c)
	}
	if *c.ActiveUsers != 100 || *c.EngagedSessions != 50 || !slices.Equal(c.RestrictedMetrics, []string{"engagementRate"}) {
		t.Errorf("joined counts/restricted = %v %v %v", *c.ActiveUsers, *c.EngagedSessions, c.RestrictedMetrics)
	}
	if cov != (opportunities.JoinCoverage{JoinedPages: 1, UnmatchedGA4Rows: 2}) {
		t.Errorf("coverage = %+v, want joined 1, unmatched 2 source rows", cov)
	}
}

// Fix round 1: GSC URL variants of one GA4 page (trailing slash, http/https)
// must not all receive the GA4 metrics. Only the variant with the highest
// impressions (ties: URL ascending) joins; the others stay gsc_only, so the
// page's business value is not duplicated into its own percentile population.
func TestJoinGA4_DuplicateGSCVariantsJoinOnlyTheWinner(t *testing.T) {
	t.Parallel()

	idx, _ := opportunities.IndexGA4LandingPages([]opportunities.GA4LandingPageRow{
		landingRow("www.acme.io", "/pricing", 400, 0.6, 200, 0.5),
		landingRow("www.acme.io", "/docs", 100, 0.4, 4, 0.04),
	})
	cand := func(url string, impressions int64, position float64) domain.OpportunityCandidate {
		key, ok := opportunities.NormalizePageKey(url)
		if !ok {
			t.Fatalf("NormalizePageKey(%q) failed", url)
		}
		return domain.OpportunityCandidate{URL: url, NormalizedPage: key, Impressions: impressions, Position: position}
	}
	in := []domain.OpportunityCandidate{
		cand("https://www.acme.io/pricing", 400, 6),
		cand("https://www.acme.io/pricing/", 900, 6),
		cand("http://www.acme.io/pricing", 900, 6),
		cand("https://www.acme.io/docs", 300, 9),
	}
	joined, cov := opportunities.JoinGA4(in, idx)

	// 900-impression tie: "http://..." sorts before "https://...".
	winner := "http://www.acme.io/pricing"
	for _, c := range joined {
		switch c.URL {
		case winner, "https://www.acme.io/docs":
			if !c.GA4Joined || c.Sessions == 0 || c.SessionKeyEventRate == nil {
				t.Errorf("%s = %+v, want joined with GA4 metrics", c.URL, c)
			}
		default:
			if c.GA4Joined || c.Sessions != 0 || c.KeyEvents != nil || c.SessionKeyEventRate != nil || c.EngagementRate != nil || c.RestrictedMetrics != nil {
				t.Errorf("%s = %+v, want gsc_only without GA4 metrics", c.URL, c)
			}
		}
	}
	if want := (opportunities.JoinCoverage{JoinedPages: 2, GSCOnlyPages: 2}); cov != want {
		t.Errorf("coverage = %+v, want %+v", cov, want)
	}
	again, _ := opportunities.JoinGA4(in, idx)
	if !slices.EqualFunc(again, joined, func(a, b domain.OpportunityCandidate) bool {
		return a.URL == b.URL && a.GA4Joined == b.GA4Joined
	}) {
		t.Error("JoinGA4 is not deterministic")
	}
	for _, c := range in {
		if c.GA4Joined {
			t.Fatal("JoinGA4 mutated its input")
		}
	}

	// The winner's business-value percentile is not compressed by a duplicate.
	connected := true
	resp, err := opportunities.NewLocalScorer().Score(t.Context(), domain.OpportunityScoreRequest{
		Payload: domain.OpportunityScorePayload{Candidates: joined, GA4Connected: &connected},
	})
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	for _, it := range resp.Result.Items {
		switch it.URL {
		case winner:
			if it.ScoreComponents == nil || it.ScoreComponents.BusinessValue != 1 {
				t.Errorf("winner components = %+v, want business_value 1", it.ScoreComponents)
			}
		case "https://www.acme.io/pricing", "https://www.acme.io/pricing/":
			if opportunities.ItemIsScored(it) || it.JoinStatus != opportunities.JoinStatusGSCOnly {
				t.Errorf("variant %s = %+v, want unscored gsc_only", it.URL, it)
			}
		}
	}
}
