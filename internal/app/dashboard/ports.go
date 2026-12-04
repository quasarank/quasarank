// Package dashboard aggregates the four project dashboard cards (audit,
// search, rank and AI visibility) behind narrow read-only ports, with a
// claim-deduplicated read-through cache. It imports no database driver and
// no other domain package besides projects (for the ClaimStore contract).
package dashboard

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
)

// CardStatus is the per-card outcome carried by CardEnvelope.
type CardStatus string

// Card statuses (spec 3.1).
const (
	CardStatusOK            CardStatus = "ok"
	CardStatusEmpty         CardStatus = "empty"
	CardStatusNotConfigured CardStatus = "not_configured"
	CardStatusStale         CardStatus = "stale"
	CardStatusError         CardStatus = "error"
)

// ProjectMeta is the active project the dashboard is built for.
type ProjectMeta struct {
	ID              uuid.UUID `json:"id"`
	Name            string    `json:"name"`
	BrandName       *string   `json:"brand_name"`
	Domain          *string   `json:"domain"`
	DefaultCountry  string    `json:"default_country"`
	LocationCode    int       `json:"location_code"`
	DefaultLanguage string    `json:"default_language"`
}

// ProjectReader resolves an active (non-archived) project. A missing or
// archived project yields an error wrapping domain.ErrNotFound.
type ProjectReader interface {
	GetActiveProject(ctx context.Context, projectID uuid.UUID) (ProjectMeta, error)
}

// RefreshClaimer is satisfied directly by projects.ClaimStore (db.Bundle.Claims).
type RefreshClaimer = projects.ClaimStore

// AuditSummaryReader reads the audit card.
type AuditSummaryReader interface {
	ReadAuditSummary(ctx context.Context, project ProjectMeta) (CardStatus, *AuditSummary, error)
}

// SearchSummaryReader reads the search (GSC + GA4) card.
type SearchSummaryReader interface {
	ReadSearchSummary(ctx context.Context, project ProjectMeta) (CardStatus, *SearchSummary, error)
}

// RankSummaryReader reads the rank tracking card.
type RankSummaryReader interface {
	ReadRankSummary(ctx context.Context, project ProjectMeta) (CardStatus, *RankSummary, error)
}

// AIVisSummaryReader reads the AI visibility card.
type AIVisSummaryReader interface {
	ReadAIVisSummary(ctx context.Context, project ProjectMeta) (CardStatus, *AIVisSummary, error)
}

// CacheStore is the subset of *filecache.Store the read-through cache uses.
// *filecache.Store satisfies it without an adapter.
type CacheStore interface {
	Get(namespace, key string, expectedSchemaVersion int, out any) (bool, error)
	Set(namespace, key string, schemaVersion int, ttl time.Duration, payload any) error
}

// SearchConnections describes which first-party Google sources are
// connected for a project (D24).
type SearchConnections struct {
	GSCConnected           bool
	GSCSiteURL             *string
	GA4Connected           bool
	GA4PropertyDisplayName *string
	// GA4PropertyID is the bound GA4 property, when one is stored.
	GA4PropertyID *string
	// GSCVersion and GA4Version are opaque per-row versions (connection id
	// plus updated_at). A rebind or a new connection row changes them. They
	// are empty when no row exists.
	GSCVersion string
	GA4Version string
}

// SearchConnectionReader reads the GSC and GA4 connection rows. It returns
// CardStatusNotConfigured with a nil error when the connection tables are
// missing (standalone schema).
type SearchConnectionReader interface {
	ReadSearchConnections(ctx context.Context, projectID uuid.UUID) (SearchConnections, CardStatus, error)
}

// GSCKPIs are the 28-day Search Console KPIs plus striking-distance rows.
type GSCKPIs struct {
	Clicks           int64
	Impressions      int64
	CTR              float64
	AvgPosition      *float64
	StrikingDistance []OpportunityItem
}

// GSCMetricsReader is the narrow Search Console metrics port. The adapter
// resolves the date windows (including the GSC data lag) itself:
// ReadQueryImpressions returns the per-query impressions of the last 7
// completed days (recent) and of the preceding 28-day baseline, each read
// with rowLimit rows at most.
type GSCMetricsReader interface {
	ReadKPIs(ctx context.Context, projectID uuid.UUID) (GSCKPIs, error)
	ReadQueryImpressions(ctx context.Context, projectID uuid.UUID, rowLimit int) (recent, baseline []EmergingQuery, err error)
}

// GA4OrganicReader reads organic sessions and key events. A nil pointer
// means the metric is absent.
type GA4OrganicReader interface {
	ReadOrganic(ctx context.Context, projectID uuid.UUID) (sessions, keyEvents *int64, err error)
}
