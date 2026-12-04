package opportunities

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// BoundGA4Property describes the GA4 property bound to a project (Spec 5.2.1).
// ConnectionID and UpdatedAt version the opportunity cache key.
type BoundGA4Property struct {
	PropertyID           string
	PropertyDisplayName  string
	PropertyTimeZone     string
	PropertyCurrencyCode string
	ConnectionID         uuid.UUID
	UpdatedAt            time.Time
}

// GA4LandingPageRow is one organic landing-page row from GA4. Restricted metrics
// stay nil and are listed in RestrictedMetrics by their GA4 metric names; they are
// never coerced to zero.
type GA4LandingPageRow struct {
	HostName            string
	LandingPage         string
	Sessions            int64
	ActiveUsers         *int64
	EngagedSessions     *int64
	EngagementRate      *float64
	KeyEvents           *float64
	SessionKeyEventRate *float64
	RestrictedMetrics   []string
}

// GA4OpportunityInput is the GA4 side of an opportunity run: the landing-page rows
// plus the report metadata, quota and warnings to forward with the result.
type GA4OpportunityInput struct {
	Rows           []GA4LandingPageRow
	TotalRowCount  int
	HasLimitedData bool
	Warnings       []string
	ReportMetadata json.RawMessage
	Quota          json.RawMessage
}

// GA4LandingPageSource is the GA4 port of the opportunity service (Spec 5.2.1),
// implemented by ga4.Service and required by NewService (A20-8).
// GetBoundProperty resolves the property, and with it the anchor time zone,
// before any fetch. The bool results report whether a property is bound; an
// unbound connection returns ok=false with ConnectionID set (D4), and no
// connection returns the zero value.
type GA4LandingPageSource interface {
	GetBoundProperty(ctx context.Context, projectID uuid.UUID) (BoundGA4Property, bool, error)
	FetchOrganicLandingPagesForOpportunities(ctx context.Context, projectID uuid.UUID, startDate, endDate string, refresh bool) (GA4OpportunityInput, bool, error)
}

// ScorerRegistry is the slice of provider.Registry the service needs: the wired
// search.opportunity_scorer and the effective slot modes (for the cache key).
type ScorerRegistry interface {
	OpportunityScorer() domain.OpportunityScorer
	StatusSnapshot() map[string]string
}
