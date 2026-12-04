package ga4

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
)

// Upstream limits (Spec 3.1).
const (
	// UpstreamTimeout bounds every GA4 Admin and Data API round trip.
	UpstreamTimeout = 45 * time.Second
	// AdminPageSize is the pageSize sent on every Admin API list call.
	AdminPageSize = 200
	// MaxAdminPages caps how many nextPageToken pages one Admin list follows.
	MaxAdminPages = 100
)

// Endpoints holds the GA4 base URLs. Tests point them at loopback fakes;
// production uses DefaultEndpoints.
type Endpoints struct {
	AdminV1Beta  string
	AdminV1Alpha string
	Data         string
}

// DefaultEndpoints returns the Spec 3.1 Google production base URLs.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		AdminV1Beta:  "https://analyticsadmin.googleapis.com/v1beta",
		AdminV1Alpha: "https://analyticsadmin.googleapis.com/v1alpha",
		Data:         "https://analyticsdata.googleapis.com/v1beta",
	}
}

// withDefaults fills every empty field from DefaultEndpoints and trims trailing slashes.
func (e Endpoints) withDefaults() Endpoints {
	d := DefaultEndpoints()
	if e.AdminV1Beta == "" {
		e.AdminV1Beta = d.AdminV1Beta
	}
	if e.AdminV1Alpha == "" {
		e.AdminV1Alpha = d.AdminV1Alpha
	}
	if e.Data == "" {
		e.Data = d.Data
	}
	e.AdminV1Beta = strings.TrimRight(e.AdminV1Beta, "/")
	e.AdminV1Alpha = strings.TrimRight(e.AdminV1Alpha, "/")
	e.Data = strings.TrimRight(e.Data, "/")
	return e
}

// API is the human name of the GA4 API a call targets. It is the value carried
// on google.APIError.API, so the API_DISABLED banner can name it.
type API string

// GA4 APIs.
const (
	APIAdmin API = "Google Analytics Admin API"
	APIData  API = "Google Analytics Data API"
)

// GoogleAccess is the narrow slice of the Google connection service the GA4
// client needs (A20-2); *google.Service satisfies it. GetAccessToken mints the
// analytics.readonly bearer, and RecordAPIOutcome is the only path by which a
// GA4 upstream result reaches the connection's auth_status.
type GoogleAccess interface {
	google.TokenProvider
	RecordAPIOutcome(ctx context.Context, provider string, projectID uuid.UUID, err error) error
}

var _ GoogleAccess = (*google.Service)(nil)

// The report shapes below are declared here with their fields and JSON tags
// (R20-F5); the overview, health, attribution-diagnostic and site-search
// behavior that fills them lives beside each report.

// Diagnostic is one structured finding on a report: an attribution or
// site-search diagnostic, a key-event decline, or a measurement health issue.
// Severity is "warning" or "info". Hosts lists the offending source text when
// the finding names hosts.
type Diagnostic struct {
	Code     string   `json:"code"`
	Severity string   `json:"severity"`
	Message  string   `json:"message"`
	Hosts    []string `json:"hosts,omitempty"`
}

// DiagnosticCoverage says whether the source_medium diagnostics saw the whole
// report: Complete is FetchedRowCount == TotalRowCount, and LimitedData mirrors
// report_metadata.has_limited_data.
type DiagnosticCoverage struct {
	Complete        bool `json:"complete"`
	LimitedData     bool `json:"limited_data"`
	FetchedRowCount int  `json:"fetched_row_count"`
	TotalRowCount   int  `json:"total_row_count"`
}

// SiteSearchActivity is the site_search status: "detected", "none" or "unknown".
type SiteSearchActivity struct {
	Status string `json:"status"`
}

// OverviewRequest is the resolved organic_overview request echoed on the
// report and canonicalized into its ga4_overview cache key. The overview takes
// no paging, so unlike ResolvedRequest it carries no limit or offset; it adds
// the previous period the comparison is computed against.
type OverviewRequest struct {
	StartDate         string `json:"start_date"`
	EndDate           string `json:"end_date"`
	PreviousStartDate string `json:"previous_start_date"`
	PreviousEndDate   string `json:"previous_end_date"`
	Channel           string `json:"channel"`
	Trend             string `json:"trend"`
}

// TrendPoint is one organic_overview trend period (a date or a yearWeek).
type TrendPoint struct {
	Period  string              `json:"period"`
	Metrics map[string]*float64 `json:"metrics"`
}

// OverviewReport is the organic_overview report: current and previous period
// summaries, their percent-change comparison, the trend series and structured
// diagnostics.
type OverviewReport struct {
	Source         string              `json:"source"`
	Kind           string              `json:"kind"`
	Request        OverviewRequest     `json:"request"`
	Current        map[string]*float64 `json:"current"`
	Previous       map[string]*float64 `json:"previous"`
	Comparison     map[string]*float64 `json:"comparison"`
	Trend          []TrendPoint        `json:"trend"`
	Diagnostics    []Diagnostic        `json:"diagnostics"`
	ReportMetadata ReportMetadata      `json:"report_metadata"`
	Quota          json.RawMessage     `json:"quota"`
	Warnings       []string            `json:"warnings"`
}

// EnhancedMeasurement is a web stream's enhanced measurement settings.
type EnhancedMeasurement struct {
	StreamEnabled     bool `json:"stream_enabled"`
	SiteSearchEnabled bool `json:"site_search_enabled"`
}

// WebStream is one web data stream of the property.
type WebStream struct {
	Name                string              `json:"name"`
	DisplayName         string              `json:"display_name"`
	DefaultURI          string              `json:"default_uri"`
	EnhancedMeasurement EnhancedMeasurement `json:"enhanced_measurement"`
}

// OtherStream is one non-web (app) data stream of the property.
type OtherStream struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
}

// KeyEventDef is one configured key event.
type KeyEventDef struct {
	EventName string `json:"event_name"`
}

// CustomDefinition is one custom dimension or metric.
type CustomDefinition struct {
	ParameterName string `json:"parameter_name"`
	DisplayName   string `json:"display_name"`
	Scope         string `json:"scope"`
}

// CustomDefinitions groups the property's custom dimensions and metrics.
type CustomDefinitions struct {
	Dimensions []CustomDefinition `json:"dimensions"`
	Metrics    []CustomDefinition `json:"metrics"`
}

// HealthSummary counts what the measurement_health report found.
type HealthSummary struct {
	WebStreamCount       int `json:"web_stream_count"`
	OtherStreamCount     int `json:"other_stream_count"`
	KeyEventCount        int `json:"key_event_count"`
	CustomDimensionCount int `json:"custom_dimension_count"`
	CustomMetricCount    int `json:"custom_metric_count"`
	IssueCount           int `json:"issue_count"`
}

// HealthReport is the measurement_health report over the property's Admin API
// configuration.
type HealthReport struct {
	Source            string            `json:"source"`
	Kind              string            `json:"kind"`
	PropertyID        string            `json:"property_id"`
	Summary           HealthSummary     `json:"summary"`
	Issues            []Diagnostic      `json:"issues"`
	WebStreams        []WebStream       `json:"web_streams"`
	OtherStreams      []OtherStream     `json:"other_streams"`
	KeyEvents         []KeyEventDef     `json:"key_events"`
	CustomDefinitions CustomDefinitions `json:"custom_definitions"`
	Warnings          []string          `json:"warnings"`
}
