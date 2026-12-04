package dashboard_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/dashboard"
)

func i64(v int64) *int64 { return &v }

func connectedGSC() *fakeConns {
	return &fakeConns{status: dashboard.CardStatusOK, conns: dashboard.SearchConnections{GSCConnected: true, GSCSiteURL: strPtr("sc-domain:acme.io")}}
}

func TestSearchSummary_EmergingQueriesAndTruncationGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("full baseline cap suppresses emerging queries", func(t *testing.T) {
		baseline := make([]dashboard.EmergingQuery, dashboard.EmergingBaselineRowLimit)
		for i := range baseline {
			baseline[i] = dashboard.EmergingQuery{Query: fmt.Sprintf("q%d", i), Impressions: 1}
		}
		gsc := &fakeGSC{
			recent:   []dashboard.EmergingQuery{{Query: "brand new", Impressions: 500}},
			baseline: baseline,
		}
		st, sum, err := dashboard.NewSearchSummaryReader(connectedGSC(), gsc, nil).ReadSearchSummary(ctx, testProject("acme.io"))
		if err != nil || st != dashboard.CardStatusOK || sum == nil {
			t.Fatalf("got (%q, %+v, %v)", st, sum, err)
		}
		if gsc.queryCalls != 1 || !reflect.DeepEqual(gsc.rowLimits, []int{25000}) {
			t.Fatalf("query calls = %d rowLimits = %v, want one call with 25000", gsc.queryCalls, gsc.rowLimits)
		}
		if !sum.GSC.BaselineTruncated || sum.GSC.EmergingQueries == nil || len(sum.GSC.EmergingQueries) != 0 {
			t.Fatalf("gsc = truncated %v emerging %v, want true and []", sum.GSC.BaselineTruncated, sum.GSC.EmergingQueries)
		}
		raw, _ := json.Marshal(sum)
		if !strings.Contains(string(raw), `"baseline_truncated":true`) || !strings.Contains(string(raw), `"emerging_queries":[]`) {
			t.Fatalf("json = %s", raw)
		}
	})

	t.Run("filters sorts and caps emerging queries", func(t *testing.T) {
		recent := []dashboard.EmergingQuery{
			{Query: "old favourite", Impressions: 900}, // in baseline
			{Query: "too small", Impressions: 9},       // below threshold
			{Query: "exactly ten", Impressions: 10},
			{Query: "site:acme.io pricing", Impressions: 400},
			{Query: "-inurl:blog x", Impressions: 400},
			{Query: "allintitle:foo", Impressions: 400},
			{Query: "filetype:pdf y", Impressions: 400},
			{Query: "pricing site", Impressions: 300},
			{Query: "b tie", Impressions: 200},
			{Query: "a tie", Impressions: 200},
		}
		for i := 0; i < 8; i++ {
			recent = append(recent, dashboard.EmergingQuery{Query: fmt.Sprintf("filler %d", i), Impressions: int64(100 - i)})
		}
		gsc := &fakeGSC{
			recent:   recent,
			baseline: []dashboard.EmergingQuery{{Query: "old favourite", Impressions: 3000}},
		}
		_, sum, err := dashboard.NewSearchSummaryReader(connectedGSC(), gsc, nil).ReadSearchSummary(ctx, testProject("acme.io"))
		if err != nil {
			t.Fatal(err)
		}
		if sum.GSC.BaselineTruncated {
			t.Fatal("baseline_truncated = true, want false")
		}
		var got []string
		for _, q := range sum.GSC.EmergingQueries {
			got = append(got, q.Query)
		}
		want := []string{"pricing site", "a tie", "b tie", "filler 0", "filler 1", "filler 2", "filler 3", "filler 4", "filler 5", "filler 6"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("emerging = %v, want %v", got, want)
		}
	})

	t.Run("impression threshold and baseline exclusion edges", func(t *testing.T) {
		gsc := &fakeGSC{
			recent: []dashboard.EmergingQuery{
				{Query: "old favourite", Impressions: 900},
				{Query: "too small", Impressions: 9},
				{Query: "exactly ten", Impressions: 10},
			},
			baseline: []dashboard.EmergingQuery{{Query: "old favourite", Impressions: 3000}},
		}
		_, sum, err := dashboard.NewSearchSummaryReader(connectedGSC(), gsc, nil).ReadSearchSummary(ctx, testProject("acme.io"))
		if err != nil {
			t.Fatal(err)
		}
		want := []dashboard.EmergingQuery{{Query: "exactly ten", Impressions: 10}}
		if !reflect.DeepEqual(sum.GSC.EmergingQueries, want) {
			t.Fatalf("emerging = %+v, want %+v (9 dropped, 10 kept, baseline query dropped)", sum.GSC.EmergingQueries, want)
		}
	})

	t.Run("operator filter", func(t *testing.T) {
		for q, want := range map[string]bool{
			"site:acme.io pricing": true,
			"-inurl:blog x":        true,
			"allintitle:foo":       true,
			"filetype:pdf y":       true,
			"best SITE:acme.io":    true,
			"intext:quasar":        true,
			"pricing site":         false,
			"site: spaced":         false,
			"website:builder":      false,
		} {
			if got := dashboard.IsSearchOperatorQuery(q); got != want {
				t.Errorf("IsSearchOperatorQuery(%q) = %v, want %v", q, got, want)
			}
		}
	})
}

func TestSearchSummary_ConnectionsAndDegradation(t *testing.T) {
	ctx := context.Background()
	project := testProject("acme.io")

	t.Run("missing tables are not configured with nil data", func(t *testing.T) {
		gsc := &fakeGSC{}
		st, sum, err := dashboard.NewSearchSummaryReader(&fakeConns{status: dashboard.CardStatusNotConfigured}, gsc, &fakeGA4{}).ReadSearchSummary(ctx, project)
		if err != nil || st != dashboard.CardStatusNotConfigured || sum != nil {
			t.Fatalf("got (%q, %+v, %v)", st, sum, err)
		}
		if gsc.kpiCalls+gsc.queryCalls != 0 {
			t.Fatal("metric calls made")
		}
	})

	t.Run("neither connected is not configured with data and zero metric calls", func(t *testing.T) {
		gsc, ga4 := &fakeGSC{}, &fakeGA4{}
		st, sum, err := dashboard.NewSearchSummaryReader(&fakeConns{status: dashboard.CardStatusOK}, gsc, ga4).ReadSearchSummary(ctx, project)
		if err != nil || st != dashboard.CardStatusNotConfigured || sum == nil {
			t.Fatalf("got (%q, %+v, %v)", st, sum, err)
		}
		if sum.GSC.Connected || sum.GA4.Connected {
			t.Fatalf("flags = %v %v, want false false", sum.GSC.Connected, sum.GA4.Connected)
		}
		if gsc.kpiCalls+gsc.queryCalls+ga4.calls != 0 {
			t.Fatal("metric calls made")
		}
		raw, _ := json.Marshal(sum)
		if !strings.Contains(string(raw), `"striking_distance":[]`) || !strings.Contains(string(raw), `"emerging_queries":[]`) {
			t.Fatalf("json = %s, want empty arrays", raw)
		}
	})

	t.Run("gsc only is ok and striking distance is cut to five", func(t *testing.T) {
		pos := 7.5
		var striking []dashboard.OpportunityItem
		for i := 0; i < 7; i++ {
			striking = append(striking, dashboard.OpportunityItem{Query: fmt.Sprintf("s%d", i), Page: "https://acme.io/", Impressions: int64(70 - i), Position: 8})
		}
		gsc := &fakeGSC{kpis: dashboard.GSCKPIs{Clicks: 12, Impressions: 3400, CTR: 0.0035, AvgPosition: &pos, StrikingDistance: striking}}
		ga4 := &fakeGA4{}
		st, sum, err := dashboard.NewSearchSummaryReader(connectedGSC(), gsc, ga4).ReadSearchSummary(ctx, project)
		if err != nil || st != dashboard.CardStatusOK || sum == nil {
			t.Fatalf("got (%q, %+v, %v)", st, sum, err)
		}
		g := sum.GSC
		if !g.Connected || g.SiteURL == nil || *g.SiteURL != "sc-domain:acme.io" || g.WindowDays != 28 || g.Clicks != 12 || g.Impressions != 3400 || g.CTR != 0.0035 || g.AvgPosition == nil || *g.AvgPosition != 7.5 {
			t.Fatalf("gsc = %+v", g)
		}
		if len(g.StrikingDistance) != 5 || g.StrikingDistance[0].Query != "s0" || g.StrikingDistance[4].Query != "s4" {
			t.Fatalf("striking = %+v, want first 5", g.StrikingDistance)
		}
		if sum.GA4.Connected || ga4.calls != 0 {
			t.Fatalf("ga4 = %+v calls %d, want disconnected and uncalled", sum.GA4, ga4.calls)
		}
		for _, id := range gsc.gotProjects {
			if id != projectID {
				t.Fatalf("gsc port got project %s", id)
			}
		}
	})

	t.Run("null avg position stays null", func(t *testing.T) {
		gsc := &fakeGSC{}
		_, sum, err := dashboard.NewSearchSummaryReader(connectedGSC(), gsc, nil).ReadSearchSummary(ctx, project)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(sum.GSC)
		if !strings.Contains(string(raw), `"avg_position":null`) {
			t.Fatalf("json = %s", raw)
		}
	})

	t.Run("ga4 only is ok", func(t *testing.T) {
		conns := &fakeConns{status: dashboard.CardStatusOK, conns: dashboard.SearchConnections{GA4Connected: true, GA4PropertyDisplayName: strPtr("Acme Web")}}
		gsc, ga4 := &fakeGSC{}, &fakeGA4{sessions: i64(1200), keyEvents: i64(34)}
		st, sum, err := dashboard.NewSearchSummaryReader(conns, gsc, ga4).ReadSearchSummary(ctx, project)
		if err != nil || st != dashboard.CardStatusOK {
			t.Fatalf("got (%q, %v)", st, err)
		}
		a := sum.GA4
		if !a.Connected || a.PropertyDisplayName == nil || *a.PropertyDisplayName != "Acme Web" || a.OrganicSessions == nil || *a.OrganicSessions != 1200 || a.KeyEvents == nil || *a.KeyEvents != 34 {
			t.Fatalf("ga4 = %+v", a)
		}
		if gsc.kpiCalls+gsc.queryCalls != 0 {
			t.Fatal("gsc metrics called while disconnected")
		}
	})

	t.Run("metric errors fail the loader", func(t *testing.T) {
		boom := errors.New("boom")
		for name, build := range map[string]func() dashboard.SearchSummaryReader{
			"kpi": func() dashboard.SearchSummaryReader {
				return dashboard.NewSearchSummaryReader(connectedGSC(), &fakeGSC{kpiErr: boom}, nil)
			},
			"queries": func() dashboard.SearchSummaryReader {
				return dashboard.NewSearchSummaryReader(connectedGSC(), &fakeGSC{queryErr: boom}, nil)
			},
			"ga4": func() dashboard.SearchSummaryReader {
				conns := &fakeConns{status: dashboard.CardStatusOK, conns: dashboard.SearchConnections{GA4Connected: true}}
				return dashboard.NewSearchSummaryReader(conns, &fakeGSC{}, &fakeGA4{err: boom})
			},
			"connections": func() dashboard.SearchSummaryReader {
				return dashboard.NewSearchSummaryReader(&fakeConns{err: boom}, &fakeGSC{}, nil)
			},
		} {
			_, sum, err := build().ReadSearchSummary(ctx, project)
			if !errors.Is(err, boom) || sum != nil {
				t.Fatalf("%s: got (%+v, %v), want wrapped boom", name, sum, err)
			}
		}
	})
}

func TestHealthScore_And_AIVisGate(t *testing.T) {
	for _, tc := range []struct {
		c, w, p int
		want    *int
	}{
		{2, 4, 10, intPtr(70)},
		{1, 1, 10, intPtr(87)},
		{20, 0, 10, intPtr(0)},
		{0, 0, 10, intPtr(100)},
		{0, 0, 0, nil},
	} {
		got := dashboard.HealthScore(tc.c, tc.w, tc.p)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("HealthScore(%d,%d,%d) = %v, want %v", tc.c, tc.w, tc.p, deref(got), deref(tc.want))
		}
	}

	change := 0.1
	incomplete := &dashboard.AIVisSummary{Comparison: "incomplete", MentionChange: &change, CitationChange: &change}
	dashboard.GateAIVisChanges(incomplete)
	if incomplete.MentionChange != nil || incomplete.CitationChange != nil {
		t.Fatalf("incomplete changes = %v %v, want nil nil", incomplete.MentionChange, incomplete.CitationChange)
	}
	comparable := &dashboard.AIVisSummary{Comparison: "comparable", MentionChange: &change, CitationChange: &change}
	dashboard.GateAIVisChanges(comparable)
	if comparable.MentionChange == nil || comparable.CitationChange == nil {
		t.Fatal("comparable changes were cleared")
	}
	dashboard.GateAIVisChanges(nil) // must not panic
}

func intPtr(v int) *int { return &v }

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}
