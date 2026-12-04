package opportunities

import (
	"slices"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

// GA4 metric names as listed in RestrictedMetrics (the GA4 Data API names the
// scorer matches on).
const (
	ga4MetricActiveUsers     = "activeUsers"
	ga4MetricEngagedSessions = "engagedSessions"
)

// GA4PageMetrics is the GA4 side of one normalized landing page: the merged
// metrics of every GA4 row whose host and landing page normalize to its key.
// A nil metric is restricted and named in RestrictedMetrics; SourceRows counts
// the merged GA4 rows.
type GA4PageMetrics struct {
	Sessions            int64
	ActiveUsers         *int64
	EngagedSessions     *int64
	KeyEvents           *float64
	SessionKeyEventRate *float64
	EngagementRate      *float64
	RestrictedMetrics   []string
	SourceRows          int
}

// JoinCoverage counts the outcome of joining GSC candidates with GA4 pages.
// JoinedPages is the number of distinct GA4 pages joined (one candidate each);
// JoinedPages + GSCOnlyPages is the candidate count; UnmatchedGA4Rows sums the
// SourceRows of GA4 pages no candidate matched.
type JoinCoverage struct {
	JoinedPages      int
	GSCOnlyPages     int
	UnmatchedGA4Rows int
}

// IndexGA4LandingPages indexes GA4 landing-page rows by
// NormalizePageKey(hostName + landingPage) (Spec 20 4.2) and returns the index
// with the number of invalid rows.
//
// A row is invalid, and dropped, when its landing page does not start with "/"
// (so "", "(not set)" and relative values never collapse onto the homepage) or
// when the key does not normalize. A key with one row keeps that row's rates
// verbatim. Colliding rows (such as /pricing and /pricing/) sum their counts
// and session-weight their rates, sum(rate_i*sessions_i)/sum(sessions_i)
// clamped to [0, 1] (0 when no sessions), never keyEvents/sessions. Any nil
// part makes the merged metric nil, and every nil metric is named in
// RestrictedMetrics.
func IndexGA4LandingPages(rows []GA4LandingPageRow) (map[string]GA4PageMetrics, int) {
	groups := make(map[string][]GA4LandingPageRow)
	invalid := 0
	for _, r := range rows {
		if !strings.HasPrefix(r.LandingPage, "/") {
			invalid++
			continue
		}
		key, ok := NormalizePageKey(r.HostName + r.LandingPage)
		if !ok {
			invalid++
			continue
		}
		groups[key] = append(groups[key], r)
	}
	idx := make(map[string]GA4PageMetrics, len(groups))
	for key, g := range groups {
		idx[key] = mergeGA4Rows(g)
	}
	return idx, invalid
}

// mergeGA4Rows merges the rows of one key; a single row keeps its rates verbatim.
func mergeGA4Rows(g []GA4LandingPageRow) GA4PageMetrics {
	m := GA4PageMetrics{SourceRows: len(g)}
	for _, r := range g {
		m.Sessions += r.Sessions
		for _, name := range r.RestrictedMetrics {
			if !slices.Contains(m.RestrictedMetrics, name) {
				m.RestrictedMetrics = append(m.RestrictedMetrics, name)
			}
		}
	}
	if len(g) == 1 {
		r := g[0]
		m.ActiveUsers = cloneInt(r.ActiveUsers)
		m.EngagedSessions = cloneInt(r.EngagedSessions)
		m.KeyEvents = cloneFloat(r.KeyEvents)
		m.SessionKeyEventRate = cloneFloat(r.SessionKeyEventRate)
		m.EngagementRate = cloneFloat(r.EngagementRate)
	} else {
		m.ActiveUsers = sumInts(g, func(r GA4LandingPageRow) *int64 { return r.ActiveUsers })
		m.EngagedSessions = sumInts(g, func(r GA4LandingPageRow) *int64 { return r.EngagedSessions })
		m.KeyEvents = sumFloats(g, func(r GA4LandingPageRow) *float64 { return r.KeyEvents })
		m.SessionKeyEventRate = weightedRate(g, func(r GA4LandingPageRow) *float64 { return r.SessionKeyEventRate })
		m.EngagementRate = weightedRate(g, func(r GA4LandingPageRow) *float64 { return r.EngagementRate })
	}
	for _, nilMetric := range []struct {
		name  string
		isNil bool
	}{
		{ga4MetricActiveUsers, m.ActiveUsers == nil},
		{ga4MetricEngagedSessions, m.EngagedSessions == nil},
		{MetricEngagementRate, m.EngagementRate == nil},
		{ga4MetricKeyEvents, m.KeyEvents == nil},
		{MetricSessionKeyEventRate, m.SessionKeyEventRate == nil},
	} {
		if nilMetric.isNil && !slices.Contains(m.RestrictedMetrics, nilMetric.name) {
			m.RestrictedMetrics = append(m.RestrictedMetrics, nilMetric.name)
		}
	}
	return m
}

func sumInts(g []GA4LandingPageRow, get func(GA4LandingPageRow) *int64) *int64 {
	var sum int64
	for _, r := range g {
		v := get(r)
		if v == nil {
			return nil
		}
		sum += *v
	}
	return &sum
}

func sumFloats(g []GA4LandingPageRow, get func(GA4LandingPageRow) *float64) *float64 {
	var sum float64
	for _, r := range g {
		v := get(r)
		if v == nil {
			return nil
		}
		sum += *v
	}
	return &sum
}

// weightedRate is the session-weighted mean of a GA4 rate over g, clamped to
// [0, 1]; 0 when g has no sessions, nil when any row's rate is nil.
func weightedRate(g []GA4LandingPageRow, get func(GA4LandingPageRow) *float64) *float64 {
	var num float64
	var sessions int64
	for _, r := range g {
		v := get(r)
		if v == nil {
			return nil
		}
		num += *v * float64(r.Sessions)
		sessions += r.Sessions
	}
	out := 0.0
	if sessions > 0 {
		out = min(max(num/float64(sessions), 0), 1)
	}
	return &out
}

// JoinGA4 attaches each indexed GA4 page to exactly one candidate (GA4Joined
// true) and leaves every other candidate GSC-only. Several GSC URL variants can
// normalize to one key (scheme, trailing slash, query); the variant with the
// most impressions wins, ties broken by URL ascending, so a page's sessions and
// key events are never duplicated across rows or into the scoring population.
// JoinedPages counts the distinct GA4 pages joined. It returns new candidates,
// in input order, and never mutates cands.
func JoinGA4(cands []domain.OpportunityCandidate, idx map[string]GA4PageMetrics) ([]domain.OpportunityCandidate, JoinCoverage) {
	winners := make(map[string]int, len(idx))
	for i, c := range cands {
		if _, ok := idx[c.NormalizedPage]; c.NormalizedPage == "" || !ok {
			continue
		}
		w, seen := winners[c.NormalizedPage]
		if !seen || c.Impressions > cands[w].Impressions ||
			(c.Impressions == cands[w].Impressions && c.URL < cands[w].URL) {
			winners[c.NormalizedPage] = i
		}
	}

	out := make([]domain.OpportunityCandidate, len(cands))
	matched := make(map[string]bool, len(winners))
	var cov JoinCoverage
	for i, c := range cands {
		w, ok := winners[c.NormalizedPage]
		if !ok || w != i {
			out[i] = c
			cov.GSCOnlyPages++
			continue
		}
		m := idx[c.NormalizedPage]
		matched[c.NormalizedPage] = true
		c.GA4Joined = true
		c.Sessions = m.Sessions
		c.ActiveUsers = cloneInt(m.ActiveUsers)
		c.EngagedSessions = cloneInt(m.EngagedSessions)
		c.KeyEvents = cloneFloat(m.KeyEvents)
		c.SessionKeyEventRate = cloneFloat(m.SessionKeyEventRate)
		c.EngagementRate = cloneFloat(m.EngagementRate)
		c.RestrictedMetrics = slices.Clone(m.RestrictedMetrics)
		out[i] = c
		cov.JoinedPages++
	}
	for key, m := range idx {
		if !matched[key] {
			cov.UnmatchedGA4Rows += m.SourceRows
		}
	}
	return out, cov
}

func cloneInt(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}
