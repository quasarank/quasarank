package ga4

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/domain"
)

var _ opportunities.GA4LandingPageSource = (*Service)(nil)

// opportunityFetchLimit is the single page of organic landing pages an
// opportunity run joins (Spec 20 4.1 step 4).
const opportunityFetchLimit = 1000

// opportunityMetricOrder fixes the order of RestrictedMetrics entries on a
// landing-page row.
var opportunityMetricOrder = []string{
	"sessions", "activeUsers", "engagedSessions", "engagementRate", "keyEvents", "sessionKeyEventRate",
}

// GetBoundProperty resolves the project's bound GA4 property for the
// opportunity service without any upstream call. No GA4 row returns the zero
// value and ok=false; a row without a bound property returns ok=false with
// ConnectionID set, so strict callers can tell not connected from not
// selected (D4). An unknown or archived project is domain.ErrNotFound. An
// empty stored time zone reads as the bind-time default.
func (s *Service) GetBoundProperty(ctx context.Context, projectID uuid.UUID) (opportunities.BoundGA4Property, bool, error) {
	conn, err := s.connection(ctx, projectID)
	if errors.Is(err, domain.ErrNotConnected) {
		return opportunities.BoundGA4Property{}, false, nil
	}
	if err != nil {
		return opportunities.BoundGA4Property{}, false, err
	}
	if conn.PropertyID == nil || *conn.PropertyID == "" {
		return opportunities.BoundGA4Property{ConnectionID: conn.ID}, false, nil
	}
	tz := stringOrEmpty(conn.PropertyTimeZone)
	if tz == "" {
		tz = defaultPropertyTimeZone
	}
	return opportunities.BoundGA4Property{
		PropertyID:           *conn.PropertyID,
		PropertyDisplayName:  stringOrEmpty(conn.PropertyDisplayName),
		PropertyTimeZone:     tz,
		PropertyCurrencyCode: stringOrEmpty(conn.PropertyCurrencyCode),
		ConnectionID:         conn.ID,
		UpdatedAt:            conn.UpdatedAt,
	}, true, nil
}

// FetchOrganicLandingPagesForOpportunities runs the organic_landing_pages
// report (organic_search, limit 1000, offset 0) over [startDate, endDate]
// through RunReport, so it shares the report cache, the upstream budget and
// the date rules: an end after the property's last complete day is clamped
// with end_date_clamped in Warnings. A missing GA4 row or an unbound property
// returns ok=false and a nil error.
//
// Restricted metrics stay nil on every row and are listed in its
// RestrictedMetrics by their GA4 names (keyEvents, sessionKeyEventRate,
// engagementRate, ...); they are never coerced to 0.
func (s *Service) FetchOrganicLandingPagesForOpportunities(ctx context.Context, projectID uuid.UUID, startDate, endDate string, refresh bool) (opportunities.GA4OpportunityInput, bool, error) {
	limit, offset := opportunityFetchLimit, 0
	res, err := s.RunReport(ctx, projectID, ReportRequest{
		Kind:      KindOrganicLandingPages,
		Channel:   ChannelOrganicSearch,
		StartDate: startDate,
		EndDate:   endDate,
		Limit:     &limit,
		Offset:    &offset,
		Refresh:   refresh,
	})
	if errors.Is(err, domain.ErrNotConnected) || errors.Is(err, domain.ErrPropertyNotSelected) {
		return opportunities.GA4OpportunityInput{}, false, nil
	}
	if err != nil {
		return opportunities.GA4OpportunityInput{}, false, err
	}
	rep := res.Tabular
	if rep == nil {
		return opportunities.GA4OpportunityInput{}, false, errors.New("ga4: organic_landing_pages did not return a tabular report")
	}
	metadata, err := json.Marshal(rep.ReportMetadata)
	if err != nil {
		return opportunities.GA4OpportunityInput{}, false, fmt.Errorf("ga4: encode report metadata: %w", err)
	}
	restricted := rep.ReportMetadata.RestrictedMetrics
	rows := make([]opportunities.GA4LandingPageRow, 0, len(rep.Rows))
	for _, r := range rep.Rows {
		rows = append(rows, landingPageRow(r, restricted))
	}
	in := opportunities.GA4OpportunityInput{
		Rows:           rows,
		TotalRowCount:  rep.TotalRowCount,
		HasLimitedData: rep.ReportMetadata.HasLimitedData,
		Warnings:       slices.Clone(rep.Warnings),
		ReportMetadata: metadata,
	}
	if len(rep.Quota) > 0 && string(rep.Quota) != "null" {
		in.Quota = rep.Quota
	}
	return in, true, nil
}

// landingPageRow maps one normalized organic_landing_pages row. A metric that
// is nil (restricted) or listed in the report's restricted metrics is named in
// RestrictedMetrics.
func landingPageRow(r Row, restricted []string) opportunities.GA4LandingPageRow {
	out := opportunities.GA4LandingPageRow{
		HostName:            r.Dimensions["hostName"],
		LandingPage:         r.Dimensions["landingPage"],
		ActiveUsers:         roundCount(r.Metrics["activeUsers"]),
		EngagedSessions:     roundCount(r.Metrics["engagedSessions"]),
		EngagementRate:      r.Metrics["engagementRate"],
		KeyEvents:           r.Metrics["keyEvents"],
		SessionKeyEventRate: r.Metrics["sessionKeyEventRate"],
	}
	if sessions := roundCount(r.Metrics["sessions"]); sessions != nil {
		out.Sessions = *sessions
	}
	for _, name := range opportunityMetricOrder {
		if r.Metrics[name] == nil || slices.Contains(restricted, name) {
			out.RestrictedMetrics = append(out.RestrictedMetrics, name)
		}
	}
	return out
}

// roundCount rounds a GA4 count metric to an integer; nil stays nil.
func roundCount(v *float64) *int64 {
	if v == nil {
		return nil
	}
	n := int64(math.Round(*v))
	return &n
}

func stringOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
