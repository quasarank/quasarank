package dashboard

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// CardEnvelope is the uniform per-card wrapper (spec 3.2 item 1).
type CardEnvelope[T any] struct {
	Status            CardStatus `json:"status"`
	FetchedAt         *time.Time `json:"fetched_at,omitempty"`
	Stale             bool       `json:"stale"`
	RefreshInProgress bool       `json:"refresh_in_progress"`
	RefreshError      *string    `json:"refresh_error,omitempty"`
	Data              *T         `json:"data"`
}

// LighthouseAverages are the mean Lighthouse category scores of an audit.
// Each field is nil when no non-NULL score exists.
type LighthouseAverages struct {
	Performance   *float64 `json:"performance"`
	Accessibility *float64 `json:"accessibility"`
	BestPractices *float64 `json:"best_practices"`
	SEO           *float64 `json:"seo"`
}

// TopIssue is one grouped audit issue type.
type TopIssue struct {
	IssueType     string `json:"issue_type"`
	Severity      string `json:"severity"`
	AffectedPages int    `json:"affected_pages"`
}

// AuditSummary is the audit card payload.
type AuditSummary struct {
	AuditID       uuid.UUID           `json:"audit_id"`
	Status        string              `json:"status"`
	StartURL      string              `json:"start_url"`
	HealthScore   *int                `json:"health_score"`
	PagesCrawled  int                 `json:"pages_crawled"`
	PagesTotal    int                 `json:"pages_total"`
	CurrentPhase  string              `json:"current_phase"`
	CriticalCount int                 `json:"critical_count"`
	WarningCount  int                 `json:"warning_count"`
	InfoCount     int                 `json:"info_count"`
	LighthouseAvg *LighthouseAverages `json:"lighthouse_avg"`
	StartedAt     time.Time           `json:"started_at"`
	CompletedAt   *time.Time          `json:"completed_at"`
	TopIssues     []TopIssue          `json:"top_issues"`
}

// OpportunityItem is one striking-distance query/page pair.
type OpportunityItem struct {
	Query       string  `json:"query"`
	Page        string  `json:"page"`
	Clicks      int64   `json:"clicks"`
	Impressions int64   `json:"impressions"`
	Position    float64 `json:"position"`
}

// EmergingQuery is a query with its impressions over a window.
type EmergingQuery struct {
	Query       string `json:"query"`
	Impressions int64  `json:"impressions"`
}

// GSCSummary is the Search Console half of the search card.
type GSCSummary struct {
	Connected         bool              `json:"connected"`
	SiteURL           *string           `json:"site_url"`
	WindowDays        int               `json:"window_days"`
	Clicks            int64             `json:"clicks"`
	Impressions       int64             `json:"impressions"`
	CTR               float64           `json:"ctr"`
	AvgPosition       *float64          `json:"avg_position"`
	StrikingDistance  []OpportunityItem `json:"striking_distance"`
	EmergingQueries   []EmergingQuery   `json:"emerging_queries"`
	BaselineTruncated bool              `json:"baseline_truncated"`
}

// GA4Summary is the Google Analytics 4 half of the search card.
type GA4Summary struct {
	Connected           bool    `json:"connected"`
	PropertyDisplayName *string `json:"property_display_name"`
	OrganicSessions     *int64  `json:"organic_sessions"`
	KeyEvents           *int64  `json:"key_events"`
}

// SearchSummary is the search card payload.
type SearchSummary struct {
	GSC GSCSummary `json:"gsc"`
	GA4 GA4Summary `json:"ga4"`
}

// RankMover is one keyword whose position moved over 7 days.
type RankMover struct {
	Keyword  string `json:"keyword"`
	Previous int    `json:"previous"`
	Current  int    `json:"current"`
	Delta    int    `json:"delta"`
}

// RankSummary is the rank tracking card payload.
type RankSummary struct {
	TrackersCount        int         `json:"trackers_count"`
	TrackedKeywordsCount int         `json:"tracked_keywords_count"`
	LastSuccessfulRunAt  *time.Time  `json:"last_successful_run_at"`
	Top3                 int         `json:"top_3"`
	Top10                int         `json:"top_10"`
	Top20                int         `json:"top_20"`
	NotRanked            int         `json:"not_ranked"`
	AvgPosition          *float64    `json:"avg_position"`
	TopGainers           []RankMover `json:"top_gainers"`
	TopLosers            []RankMover `json:"top_losers"`
}

// AIVisComparable is the only comparison value under which period-over-period
// changes may be reported.
const AIVisComparable = "comparable"

// AIVisSummary is the AI visibility card payload.
type AIVisSummary struct {
	TrackerEnabled    bool     `json:"tracker_enabled"`
	ActiveEngines     []string `json:"active_engines"`
	LatestRunStatus   *string  `json:"latest_run_status"`
	Days              int      `json:"days"`
	Comparison        string   `json:"comparison"`
	CoveragePct       float64  `json:"coverage_pct"`
	MentionRate       *float64 `json:"mention_rate"`
	CitationRate      *float64 `json:"citation_rate"`
	MentionChange     *float64 `json:"mention_change"`
	CitationChange    *float64 `json:"citation_change"`
	EvaluatorDegraded bool     `json:"evaluator_degraded"`
}

// Section names one dashboard card.
type Section string

// Dashboard sections.
const (
	SectionAudit  Section = "audit"
	SectionSearch Section = "search"
	SectionRank   Section = "rank"
	SectionAIVis  Section = "ai_vis"
)

// AllSections lists every section in canonical order.
var AllSections = []Section{SectionAudit, SectionSearch, SectionRank, SectionAIVis}

// ParseSections validates raw section names. Blank input means every
// section. Duplicates collapse, and the result keeps canonical order. An
// unknown name yields an error wrapping domain.ErrValidation.
func ParseSections(raw []string) ([]Section, error) {
	want := make(map[Section]bool, len(AllSections))
	for _, r := range raw {
		name := Section(strings.TrimSpace(r))
		if !isSection(name) {
			return nil, fmt.Errorf("%w: unknown dashboard section %q (want audit, search, rank or ai_vis)", domain.ErrValidation, strings.TrimSpace(r))
		}
		want[name] = true
	}
	if len(want) == 0 {
		return append([]Section(nil), AllSections...), nil
	}
	out := make([]Section, 0, len(want))
	for _, s := range AllSections {
		if want[s] {
			out = append(out, s)
		}
	}
	return out, nil
}

func isSection(s Section) bool {
	for _, known := range AllSections {
		if s == known {
			return true
		}
	}
	return false
}

// Options controls GetOverview. When ForceRefresh is set, the sections in
// Sections (every section when empty) bypass the freshness window; the other
// cards are still served through the normal read-through path.
type Options struct {
	ForceRefresh bool
	Sections     []Section
}

// Cards holds the four card envelopes.
type Cards struct {
	Audit  CardEnvelope[AuditSummary]  `json:"audit"`
	Search CardEnvelope[SearchSummary] `json:"search"`
	Rank   CardEnvelope[RankSummary]   `json:"rank"`
	AIVis  CardEnvelope[AIVisSummary]  `json:"ai_vis"`
}

// DashboardResponse is the full dashboard payload.
type DashboardResponse struct {
	Project     ProjectMeta `json:"project"`
	Cards       Cards       `json:"cards"`
	GeneratedAt time.Time   `json:"generated_at"`
}

// HealthScore computes the audit health baseline (spec 3.2 item 2):
// max(0, 100 - round((critical*1.0 + warning*0.25) / crawled * 100)),
// clamped to [0, 100]. It returns nil when no page was crawled.
func HealthScore(criticalPages, warningPages, pagesCrawled int) *int {
	if pagesCrawled <= 0 {
		return nil
	}
	penalty := math.Round((float64(criticalPages)*1.0 + float64(warningPages)*0.25) / float64(pagesCrawled) * 100)
	score := 100 - int(penalty)
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return &score
}

// GateAIVisChanges enforces the coverage gate: the period-over-period
// changes are cleared whenever the comparison is not "comparable".
func GateAIVisChanges(s *AIVisSummary) {
	if s == nil || s.Comparison == AIVisComparable {
		return
	}
	s.MentionChange = nil
	s.CitationChange = nil
}
