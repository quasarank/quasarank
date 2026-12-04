// Package opportunities implements the deterministic 50/30/20 search opportunity
// baseline behind the search.opportunity_scorer capability slot.
package opportunities

// ProviderVersion identifies the local opportunity scorer in CapabilityMeta.
const ProviderVersion = "local-quasarank-v1"

// Leaderboard limits and the GSC average-position band that qualifies a page as a candidate.
const (
	DefaultLimit         = 50
	MaxLimit             = 100
	MinCandidatePosition = 4.0
	MaxCandidatePosition = 20.0
)

// Formula is the exact scoring formula reported with every local result.
const Formula = "round(100 * (0.5*demand + 0.3*business_value + 0.2*reachability))"

// Scorer warnings.
const (
	WarningGA4NotConnectedFallback = "ga4_not_connected_fallback"
	WarningGA4MetricsRestricted    = "ga4_metrics_restricted"
)

// Service warnings (Spec 20 4.1-4.3, D8).
const (
	// WarningSourceTimeZonesDiffer: the bound GA4 property's time zone is not the
	// Pacific Time that fixes Search Console's day boundaries.
	WarningSourceTimeZonesDiffer = "source_time_zones_differ"
	// WarningGA4NoOrganicLandingPages: GA4 returned no organic landing pages
	// while GSC produced candidates.
	WarningGA4NoOrganicLandingPages = "ga4_no_organic_landing_pages"
	// WarningGA4UnavailableFallback: the GA4 side failed in optional mode, so
	// the result fell back to Mode B and is not cached.
	WarningGA4UnavailableFallback = "ga4_unavailable_fallback"
)

// Join statuses reported per scored item.
const (
	JoinStatusJoined  = "joined"
	JoinStatusGSCOnly = "gsc_only"
)

// Business value metrics reported per result.
const (
	MetricNone                = "none"
	MetricEngagementRate      = "engagementRate"
	MetricSessionKeyEventRate = "sessionKeyEventRate"
)

// Score weights of the 50/30/20 baseline.
const (
	weightDemand        = 0.5
	weightBusinessValue = 0.3
	weightReachability  = 0.2
)

// NormalizeLimit maps a requested leaderboard size onto 1..MaxLimit:
// a non-positive value becomes DefaultLimit and anything above MaxLimit is capped.
func NormalizeLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultLimit
	case limit > MaxLimit:
		return MaxLimit
	default:
		return limit
	}
}
