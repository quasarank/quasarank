// Package gsc reads Google Search Console data for a project's bound site:
// site listing and binding, Search Analytics queries, URL Inspection and seed
// extraction, behind versioned file caches.
package gsc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/keywords"
)

// Date window constants (Spec 4.2).
const (
	// DataLagDays is how many days Search Console data trails today.
	DataLagDays = 3
	// MaxHistoryMonths is how far back Search Console keeps data.
	MaxHistoryMonths = 16
)

// Row limits (Spec 4.2, D15).
const (
	// DefaultRowLimit applies when a request leaves RowLimit at zero.
	DefaultRowLimit = 250
	// MaxRowLimit is the REST, CLI and MCP cap.
	MaxRowLimit = 1000
	// HardRowLimit is the internal cap, equal to Google's per-request maximum.
	HardRowLimit = 25000
	// MetricFilterFetchSize is the upstream page fetched when metric filters apply.
	MetricFilterFetchSize = 1000
)

// URL Inspection bounds (Spec 4.4).
const (
	MaxInspectURLs        = 10
	InspectConcurrency    = 5
	MaxInspectConcurrency = 10
)

// MaxSeedWords is the longest seed phrase, shared with the keywords service.
const MaxSeedWords = keywords.MaxSeedWords

// Cache namespaces and the schema version of every GSC cache payload (Spec 4.6).
// Site lists reuse google.GSCSitesCacheNamespace.
const (
	CacheSchemaVersion = 1
	NamespaceAnalytics = "gsc_analytics"
	NamespaceInspect   = "gsc_inspect"
	NamespaceSeeds     = "gsc_seeds"
)

// Cache TTLs per namespace.
const (
	sitesCacheTTL     = 15 * time.Minute
	analyticsCacheTTL = time.Hour
	inspectCacheTTL   = 6 * time.Hour
	seedsCacheTTL     = 6 * time.Hour
)

// Filter is one Search Analytics dimension filter.
type Filter struct {
	Dimension  string `json:"dimension"`
	Operator   string `json:"operator"`
	Expression string `json:"expression"`
}

// PerformanceRequest is a Search Analytics query. Zero values take the
// ValidatePerformanceRequest defaults. MinPosition, MaxPosition and
// MinImpressions are post-query metric filters applied to fetched rows.
type PerformanceRequest struct {
	Type           string   `json:"type,omitempty"`
	DateRange      string   `json:"date_range,omitempty"`
	StartDate      string   `json:"start_date,omitempty"`
	EndDate        string   `json:"end_date,omitempty"`
	Dimensions     []string `json:"dimensions,omitempty"`
	Filters        []Filter `json:"filters,omitempty"`
	RowLimit       int      `json:"row_limit,omitempty"`
	StartRow       int      `json:"start_row,omitempty"`
	MinPosition    *float64 `json:"min_position,omitempty"`
	MaxPosition    *float64 `json:"max_position,omitempty"`
	MinImpressions *int64   `json:"min_impressions,omitempty"`
	DataState      string   `json:"data_state,omitempty"`
	Refresh        bool     `json:"refresh,omitempty"`
}

// Row is one validated Search Analytics row. Keys follow the request's
// dimension order. Position is nil when Google reports no rank, and always nil
// for discover and googleNews.
type Row struct {
	Keys        []string `json:"keys"`
	Clicks      int64    `json:"clicks"`
	Impressions int64    `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    *float64 `json:"position,omitempty"`
}

// PerformanceRow is a Row keyed by dimension name. It marshals flat (D15):
// each dimension name is a key next to clicks, impressions, ctr and position.
type PerformanceRow struct {
	Dimensions  map[string]string
	Clicks      int64
	Impressions int64
	CTR         float64
	Position    *float64
}

// metricKeys are the fixed PerformanceRow keys; a dimension never uses them.
var metricKeys = map[string]bool{"clicks": true, "impressions": true, "ctr": true, "position": true}

// MarshalJSON writes the dimensions in name order, then clicks, impressions,
// ctr and position (null when nil).
func (r PerformanceRow) MarshalJSON() ([]byte, error) {
	names := make([]string, 0, len(r.Dimensions))
	for name := range r.Dimensions {
		if metricKeys[name] {
			return nil, fmt.Errorf("gsc: dimension %q collides with a metric key", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for _, name := range names {
		k, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(r.Dimensions[name])
		if err != nil {
			return nil, err
		}
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(v)
		buf.WriteByte(',')
	}
	metrics, err := json.Marshal(struct {
		Clicks      int64    `json:"clicks"`
		Impressions int64    `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    *float64 `json:"position"`
	}{r.Clicks, r.Impressions, r.CTR, r.Position})
	if err != nil {
		return nil, err
	}
	buf.Write(metrics[1:])
	return buf.Bytes(), nil
}

// UnmarshalJSON reads the flat form: the metric keys fill the metrics and every
// other string-valued key becomes a dimension.
func (r *PerformanceRow) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var out PerformanceRow
	out.Dimensions = make(map[string]string, len(raw))
	for key, value := range raw {
		var err error
		switch key {
		case "clicks":
			err = json.Unmarshal(value, &out.Clicks)
		case "impressions":
			err = json.Unmarshal(value, &out.Impressions)
		case "ctr":
			err = json.Unmarshal(value, &out.CTR)
		case "position":
			err = json.Unmarshal(value, &out.Position)
		default:
			var s string
			err = json.Unmarshal(value, &s)
			out.Dimensions[key] = s
		}
		if err != nil {
			return fmt.Errorf("gsc: decode performance row %q: %w", key, err)
		}
	}
	*r = out
	return nil
}

// PerformanceResult is one QueryPerformance page. StartDate and EndDate are the
// resolved window; NextStartRow is in Google's upstream row space and is nil
// when HasMore is false.
type PerformanceResult struct {
	SiteURL      string             `json:"site_url"`
	StartDate    string             `json:"start_date"`
	EndDate      string             `json:"end_date"`
	Dimensions   []string           `json:"dimensions"`
	Request      PerformanceRequest `json:"request"`
	RowCount     int                `json:"row_count"`
	Rows         []PerformanceRow   `json:"rows"`
	HasMore      bool               `json:"has_more"`
	NextStartRow *int               `json:"next_start_row"`
	Cached       bool               `json:"cached"`
}

// Site is one Search Console site of the connected account.
type Site struct {
	SiteURL         string `json:"site_url"`
	PermissionLevel string `json:"permission_level"`
	IsSelected      bool   `json:"is_selected"`
}

// SitesResult lists the account's sites. SelectedSiteURL is the bound site, if any.
type SitesResult struct {
	Sites           []Site  `json:"sites"`
	SelectedSiteURL *string `json:"selected_site_url"`
	Cached          bool    `json:"cached"`
}

// BoundSite is the site a BindSite call stored, verbatim.
type BoundSite struct {
	SiteURL         string  `json:"site_url"`
	PermissionLevel string  `json:"permission_level"`
	AccountEmail    *string `json:"account_email"`
}

// ConnectionSummary describes a project's Search Console connection without
// tokens. Connected is false, with every other field zero, when no connection exists.
type ConnectionSummary struct {
	Connected       bool      `json:"connected"`
	ConnectionID    uuid.UUID `json:"connection_id"`
	UpdatedAt       time.Time `json:"updated_at"`
	AuthStatus      string    `json:"auth_status"`
	SiteURL         *string   `json:"site_url"`
	AccountEmail    *string   `json:"account_email"`
	PermissionLevel *string   `json:"permission_level"`
	LastErrorCode   *string   `json:"last_error_code"`
}
