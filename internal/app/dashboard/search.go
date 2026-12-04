package dashboard

import (
	"context"
	"fmt"
	"regexp"
	"sort"

	"github.com/google/uuid"
)

const (
	// SearchWindowDays is the GSC KPI window reported on the card.
	SearchWindowDays = 28
	// MaxStrikingDistance caps the striking-distance rows on the card.
	MaxStrikingDistance = 5
	// MaxEmergingQueries caps the emerging queries on the card.
	MaxEmergingQueries = 10
	// MinEmergingImpressions is the recent-window impression floor.
	MinEmergingImpressions = 10
)

var searchOperatorRe = regexp.MustCompile(`(?i)(?:^|\s)-?(?:site|filetype|(?:all)?in(?:url|title|text)):\S`)

// IsSearchOperatorQuery reports whether q uses a search operator such as
// site:, filetype:, inurl:, intitle:, intext: or their all* forms.
func IsSearchOperatorQuery(q string) bool {
	return searchOperatorRe.MatchString(q)
}

// searchConnectionAuthActive is the auth_status of a usable GSC or GA4 connection.
const searchConnectionAuthActive = "active"

// SearchConnectionActive applies the D24 connection rule shared by both
// backends: a GSC or GA4 row counts as connected only when its auth_status is
// "active" and it is bound (GSC site_url or GA4 property_id is not NULL).
func SearchConnectionActive(authStatus string, bound bool) bool {
	return authStatus == searchConnectionAuthActive && bound
}

type searchSummaryReader struct {
	conns SearchConnectionReader
	gsc   GSCMetricsReader
	ga4   GA4OrganicReader
}

// NewSearchSummaryReader composes the connection reader with the GSC and
// GA4 metric ports (D2). A nil metric port skips that source's metrics.
func NewSearchSummaryReader(conns SearchConnectionReader, gsc GSCMetricsReader, ga4 GA4OrganicReader) SearchSummaryReader {
	return &searchSummaryReader{conns: conns, gsc: gsc, ga4: ga4}
}

// ReadSearchConnections implements SearchConnectionReader by delegating to
// the composed connection reader. The service uses it to fold the connection
// identity into the search card cache key.
func (r *searchSummaryReader) ReadSearchConnections(ctx context.Context, projectID uuid.UUID) (SearchConnections, CardStatus, error) {
	return r.conns.ReadSearchConnections(ctx, projectID)
}

// ReadSearchSummary implements SearchSummaryReader (D24):
//   - missing connection tables give (not_configured, nil, nil);
//   - neither source connected gives not_configured with the connection
//     flags and zero metric calls;
//   - otherwise ok, and any metric error fails the loader.
func (r *searchSummaryReader) ReadSearchSummary(ctx context.Context, project ProjectMeta) (CardStatus, *SearchSummary, error) {
	conns, status, err := r.conns.ReadSearchConnections(ctx, project.ID)
	if err != nil {
		return "", nil, fmt.Errorf("dashboard: read search connections: %w", err)
	}
	if status == CardStatusNotConfigured {
		return CardStatusNotConfigured, nil, nil
	}

	sum := &SearchSummary{
		GSC: GSCSummary{
			Connected:        conns.GSCConnected,
			SiteURL:          conns.GSCSiteURL,
			WindowDays:       SearchWindowDays,
			StrikingDistance: []OpportunityItem{},
			EmergingQueries:  []EmergingQuery{},
		},
		GA4: GA4Summary{
			Connected:           conns.GA4Connected,
			PropertyDisplayName: conns.GA4PropertyDisplayName,
		},
	}
	if !conns.GSCConnected && !conns.GA4Connected {
		return CardStatusNotConfigured, sum, nil
	}

	if conns.GSCConnected && r.gsc != nil {
		if err := r.fillGSC(ctx, project, &sum.GSC); err != nil {
			return "", nil, err
		}
	}
	if conns.GA4Connected && r.ga4 != nil {
		sessions, keyEvents, err := r.ga4.ReadOrganic(ctx, project.ID)
		if err != nil {
			return "", nil, fmt.Errorf("dashboard: read ga4 organic metrics: %w", err)
		}
		sum.GA4.OrganicSessions = sessions
		sum.GA4.KeyEvents = keyEvents
	}
	return CardStatusOK, sum, nil
}

func (r *searchSummaryReader) fillGSC(ctx context.Context, project ProjectMeta, g *GSCSummary) error {
	kpis, err := r.gsc.ReadKPIs(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("dashboard: read gsc kpis: %w", err)
	}
	g.Clicks = kpis.Clicks
	g.Impressions = kpis.Impressions
	g.CTR = kpis.CTR
	g.AvgPosition = kpis.AvgPosition
	striking := kpis.StrikingDistance
	if len(striking) > MaxStrikingDistance {
		striking = striking[:MaxStrikingDistance]
	}
	g.StrikingDistance = append(g.StrikingDistance, striking...)

	recent, baseline, err := r.gsc.ReadQueryImpressions(ctx, project.ID, EmergingBaselineRowLimit)
	if err != nil {
		return fmt.Errorf("dashboard: read gsc query impressions: %w", err)
	}
	if len(baseline) >= EmergingBaselineRowLimit {
		// 25k completeness guard: a capped baseline cannot prove absence.
		g.BaselineTruncated = true
		return nil
	}
	g.EmergingQueries = emergingQueries(recent, baseline)
	return nil
}

// emergingQueries keeps recent queries with at least MinEmergingImpressions
// impressions that are absent from the baseline and use no search operator,
// sorted by impressions DESC then query ASC, capped at MaxEmergingQueries.
func emergingQueries(recent, baseline []EmergingQuery) []EmergingQuery {
	seen := make(map[string]bool, len(baseline))
	for _, b := range baseline {
		seen[b.Query] = true
	}
	out := make([]EmergingQuery, 0, MaxEmergingQueries)
	for _, q := range recent {
		if q.Impressions < MinEmergingImpressions || seen[q.Query] || IsSearchOperatorQuery(q.Query) {
			continue
		}
		seen[q.Query] = true // collapse duplicate recent rows
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Impressions != out[j].Impressions {
			return out[i].Impressions > out[j].Impressions
		}
		return out[i].Query < out[j].Query
	})
	if len(out) > MaxEmergingQueries {
		out = out[:MaxEmergingQueries]
	}
	return out
}
