package opportunities

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
)

// ga4MetricKeyEvents is the GA4 Data API name of the key-event count metric, as listed
// in OpportunityCandidate.RestrictedMetrics.
const ga4MetricKeyEvents = "keyEvents"

// LocalOpportunityScorer is the open-source deterministic search.opportunity_scorer
// implementation: round(100 * (0.5*demand + 0.3*business_value + 0.2*reachability)),
// where every component is an empirical percentile rank over the scoring population.
//
// It scores the candidates it is given; position filtering and window alignment
// belong to the caller.
type LocalOpportunityScorer struct{}

var _ domain.OpportunityScorer = (*LocalOpportunityScorer)(nil)

// NewLocalScorer returns the local 50/30/20 opportunity scorer.
func NewLocalScorer() *LocalOpportunityScorer {
	return &LocalOpportunityScorer{}
}

// Score ranks the request candidates.
//
// Mode B (GA4 not connected, the default when Payload.GA4Connected is nil) scores
// every candidate with business value 0, so the ceiling is 70. Mode A (GA4 connected)
// scores only GA4-joined candidates; unmatched candidates trail as unscored rows.
// Items are sorted with SortScoredItems and truncated to the normalized limit.
func (s *LocalOpportunityScorer) Score(ctx context.Context, req domain.OpportunityScoreRequest) (domain.OpportunityScoreResponse, error) {
	if err := ctx.Err(); err != nil {
		return domain.OpportunityScoreResponse{}, err
	}
	start := time.Now()

	ga4Connected := req.Payload.GA4Connected != nil && *req.Payload.GA4Connected
	var res domain.OpportunityScoreResult
	if ga4Connected {
		res = scoreModeA(req.Payload.Candidates)
	} else {
		res = scoreModeB(req.Payload.Candidates)
	}
	res.Formula = Formula
	res.GA4Connected = &ga4Connected
	SortScoredItems(res.Items)
	res.Items = TruncateScoredItems(res.Items, req.Payload.Limit)

	return domain.OpportunityScoreResponse{
		Status: domain.StatusOK,
		Result: res,
		Meta: domain.CapabilityMeta{
			ProviderVersion: ProviderVersion,
			LatencyMS:       time.Since(start).Milliseconds(),
			Degraded:        false,
		},
	}, nil
}

// scoreModeB scores all candidates from GSC telemetry alone (business value 0).
func scoreModeB(cands []domain.OpportunityCandidate) domain.OpportunityScoreResult {
	return domain.OpportunityScoreResult{
		Items:               scorePopulation(cands, nil, JoinStatusGSCOnly),
		BusinessValueMetric: MetricNone,
		EngagementFallback:  false,
		Warnings:            []string{WarningGA4NotConnectedFallback},
	}
}

// scoreModeA scores the GA4-joined candidates and appends the unmatched ones unscored.
func scoreModeA(cands []domain.OpportunityCandidate) domain.OpportunityScoreResult {
	joined := make([]domain.OpportunityCandidate, 0, len(cands))
	unmatched := make([]domain.OpportunityCandidate, 0)
	for _, c := range cands {
		if c.GA4Joined {
			joined = append(joined, c)
		} else {
			unmatched = append(unmatched, c)
		}
	}

	values, metric, fallback, restricted := selectBusinessValue(joined)
	items := scorePopulation(joined, values, JoinStatusJoined)
	for _, c := range unmatched {
		item := itemFromCandidate(c)
		item.Scored = boolPtr(false)
		item.JoinStatus = JoinStatusGSCOnly
		items = append(items, item)
	}

	res := domain.OpportunityScoreResult{
		Items:               items,
		BusinessValueMetric: metric,
		EngagementFallback:  fallback,
	}
	if restricted {
		res.Warnings = []string{WarningGA4MetricsRestricted}
	}
	return res
}

// selectBusinessValue picks the Mode A business value metric without ever coercing a
// restricted (nil) GA4 metric to 0. A nil values slice means business value 0 for every row.
//
// Restricted key-event metrics on any joined row give business value 0 (metric none)
// and never the engagement fallback (Spec 20 1.1, 4.3; R20-F6): the fallback applies
// only when there are joined rows and every one has unrestricted KeyEvents == 0.
func selectBusinessValue(joined []domain.OpportunityCandidate) (values []float64, metric string, fallback, restricted bool) {
	for _, c := range joined {
		if keyEventMetricsRestricted(c) {
			return nil, MetricNone, false, true
		}
	}

	allZeroKeyEvents := len(joined) > 0
	for _, c := range joined {
		if *c.KeyEvents != 0 {
			allZeroKeyEvents = false
			break
		}
	}
	if allZeroKeyEvents {
		if er, ok := engagementRates(joined); ok {
			return er, MetricEngagementRate, true, false
		}
		return nil, MetricNone, false, false
	}

	values = make([]float64, len(joined))
	for i, c := range joined {
		values[i] = *c.SessionKeyEventRate
	}
	return values, MetricSessionKeyEventRate, false, false
}

// keyEventMetricsRestricted reports whether a candidate's key-event metrics are nil or
// listed as restricted.
func keyEventMetricsRestricted(c domain.OpportunityCandidate) bool {
	return c.KeyEvents == nil || c.SessionKeyEventRate == nil ||
		slices.Contains(c.RestrictedMetrics, ga4MetricKeyEvents) ||
		slices.Contains(c.RestrictedMetrics, MetricSessionKeyEventRate)
}

// engagementRates returns every joined row's engagement rate, or ok=false when any row
// lacks an unrestricted value.
func engagementRates(joined []domain.OpportunityCandidate) ([]float64, bool) {
	out := make([]float64, len(joined))
	for i, c := range joined {
		if c.EngagementRate == nil || slices.Contains(c.RestrictedMetrics, MetricEngagementRate) {
			return nil, false
		}
		out[i] = *c.EngagementRate
	}
	return out, true
}

// scorePopulation scores every candidate of one population. A nil businessValues slice
// scores business value 0.
func scorePopulation(pop []domain.OpportunityCandidate, businessValues []float64, joinStatus string) []domain.OpportunityScoredItem {
	demandIn := make([]float64, len(pop))
	reachIn := make([]float64, len(pop))
	for i, c := range pop {
		demandIn[i] = math.Log1p(float64(max(c.Impressions, 0)))
		reachIn[i] = MaxCandidatePosition - c.Position
	}
	demand := percentileRanks(demandIn)
	reach := percentileRanks(reachIn)
	var value []float64
	if businessValues != nil {
		value = percentileRanks(businessValues)
	}

	items := make([]domain.OpportunityScoredItem, 0, len(pop))
	for i, c := range pop {
		comp := domain.OpportunityScoreComponents{
			Demand:       roundComponent(demand[i]),
			Reachability: roundComponent(reach[i]),
		}
		if value != nil {
			comp.BusinessValue = roundComponent(value[i])
		}
		item := itemFromCandidate(c)
		item.Score = math.Round(100 * (weightDemand*comp.Demand + weightBusinessValue*comp.BusinessValue + weightReachability*comp.Reachability))
		item.Scored = boolPtr(true)
		item.JoinStatus = joinStatus
		item.ScoreComponents = &comp
		items = append(items, item)
	}
	return items
}

func itemFromCandidate(c domain.OpportunityCandidate) domain.OpportunityScoredItem {
	return domain.OpportunityScoredItem{
		URL:            c.URL,
		NormalizedPage: c.NormalizedPage,
		Impressions:    c.Impressions,
		Clicks:         c.Clicks,
		CTR:            c.CTR,
		Position:       c.Position,
	}
}

// percentileRanks returns the strictly-less empirical rank of each value in [0, 1]:
// count(x < v) / (n - 1). Ties share a rank, a single value ranks 1.0, and an empty
// input returns an empty (non-nil) slice.
func percentileRanks(values []float64) []float64 {
	out := make([]float64, len(values))
	switch len(values) {
	case 0:
		return out
	case 1:
		out[0] = 1.0
		return out
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	denom := float64(len(values) - 1)
	for i, v := range values {
		less, _ := slices.BinarySearch(sorted, v)
		out[i] = float64(less) / denom
	}
	return out
}

// roundComponent rounds a score component to four decimals.
func roundComponent(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// ItemIsScored reports whether an item carries a score. A nil Scored counts as scored,
// so v1 remote_api scorers that omit "scored" stay compatible.
func ItemIsScored(item domain.OpportunityScoredItem) bool {
	return item.Scored == nil || *item.Scored
}

// SortScoredItems stably sorts items by (ItemIsScored DESC, Score DESC, Impressions DESC,
// URL ASC). It is the single leaderboard ordering shared by the local scorer and the service.
func SortScoredItems(items []domain.OpportunityScoredItem) {
	slices.SortStableFunc(items, func(a, b domain.OpportunityScoredItem) int {
		if sa, sb := ItemIsScored(a), ItemIsScored(b); sa != sb {
			if sa {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Impressions, a.Impressions); c != 0 {
			return c
		}
		return cmp.Compare(a.URL, b.URL)
	})
}

// TruncateScoredItems keeps the first NormalizeLimit(limit) items.
func TruncateScoredItems(items []domain.OpportunityScoredItem, limit int) []domain.OpportunityScoredItem {
	if n := NormalizeLimit(limit); len(items) > n {
		return items[:n]
	}
	return items
}

func boolPtr(v bool) *bool { return &v }
