// Package embeds owns the read-only, token-scoped /e/{token} widget embeds:
// embed management, the safe inline-JSON host page renderer, the per-token
// sliding-window limiter, read-only action classification and the zero-cost
// data reader. It imports no database driver and no transport package.
package embeds

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// WidgetType is one of the three read-only embeddable widgets.
type WidgetType string

// Widget types (spec 5.2 B.3; the project_embeds widget_type CHECK).
const (
	WidgetSerpResults   WidgetType = "serp_results"
	WidgetSearchConsole WidgetType = "search_console_performance"
	WidgetRankOverview  WidgetType = "rank_overview"
)

// Embed statuses reported by EmbedView.
const (
	StatusActive  = "active"
	StatusRevoked = "revoked"
)

// Caps and defaults.
const (
	// MaxTitleRunes caps the trimmed embed title (project_embeds CHECK).
	MaxTitleRunes = 120
	// MaxConfigJSONBytes caps the JSON-encoded config, frozen snapshot included.
	MaxConfigJSONBytes = 262_144
	// MaxQueryLimit caps limit on every embed data read.
	MaxQueryLimit = 200
	// DefaultQueryLimit applies when a data read omits limit.
	DefaultQueryLimit = 100
	// MaxGSCFilters caps the combined Search Console dimension filters.
	MaxGSCFilters = 5
	// DefaultRateLimit and DefaultRateWindow bound /e/{token}/data per token hash.
	DefaultRateLimit  = 60
	DefaultRateWindow = 60 * time.Second
)

// ParseWidgetType validates a widget type, answering domain.ErrValidation for
// anything outside the allowlist.
func ParseWidgetType(raw string) (WidgetType, error) {
	w := WidgetType(strings.TrimSpace(raw))
	if !w.valid() {
		return "", fmt.Errorf("%w: widget_type must be one of serp_results, search_console_performance, rank_overview", domain.ErrValidation)
	}
	return w, nil
}

func (w WidgetType) valid() bool {
	switch w {
	case WidgetSerpResults, WidgetSearchConsole, WidgetRankOverview:
		return true
	}
	return false
}

// Embed is a stored embed. The raw token and its hash are never part of it.
type Embed struct {
	ID         uuid.UUID
	ProjectID  uuid.UUID
	WidgetType WidgetType
	Title      string
	Config     map[string]any
	RevokedAt  *time.Time
	CreatedAt  time.Time
}

// EmbedView is the management-plane projection of an Embed.
type EmbedView struct {
	ID         uuid.UUID      `json:"id"`
	ProjectID  uuid.UUID      `json:"project_id"`
	WidgetType WidgetType     `json:"widget_type"`
	Title      string         `json:"title"`
	Config     map[string]any `json:"config_json"`
	Status     string         `json:"status"`
	RevokedAt  *time.Time     `json:"revoked_at"`
	CreatedAt  time.Time      `json:"created_at"`
}

// ViewOf projects an Embed for the management plane.
func ViewOf(e Embed) EmbedView {
	status := StatusActive
	if e.RevokedAt != nil {
		status = StatusRevoked
	}
	cfg := e.Config
	if cfg == nil {
		cfg = map[string]any{}
	}
	return EmbedView{
		ID:         e.ID,
		ProjectID:  e.ProjectID,
		WidgetType: e.WidgetType,
		Title:      e.Title,
		Config:     cfg,
		Status:     status,
		RevokedAt:  e.RevokedAt,
		CreatedAt:  e.CreatedAt,
	}
}

// EmbedHostConfig is the non-executable JSON data block of the /e/{token}
// host page (spec 5.2 A.3). It is the only place the raw token appears,
// because the widget needs it for data_url.
type EmbedHostConfig struct {
	Mode       string         `json:"mode"`
	ReadOnly   bool           `json:"read_only"`
	Token      string         `json:"token"`
	EmbedID    uuid.UUID      `json:"embed_id"`
	WidgetType WidgetType     `json:"widget_type"`
	Title      string         `json:"title"`
	DataURL    string         `json:"data_url"`
	Config     map[string]any `json:"config"`
}

// CreateInput is a new embed request.
type CreateInput struct {
	ProjectID  uuid.UUID
	WidgetType WidgetType
	Title      string
	Config     map[string]any
}

// CreateResult carries the one-time raw token and its embed URL.
type CreateResult struct {
	Embed    EmbedView `json:"embed"`
	Token    string    `json:"token"`
	EmbedURL string    `json:"embed_url"`
}

// DimensionFilter is one read-only Search Console dimension filter.
type DimensionFilter struct {
	Dimension  string `json:"dimension"`
	Operator   string `json:"operator"`
	Expression string `json:"expression"`
}

// SearchConsoleQuery is the full read-only SearchConsoleWidget query contract
// (spec 5.2 B.4).
type SearchConsoleQuery struct {
	DateRange             string   // last_7_days | last_28_days | last_3_months | last_6_months | last_12_months | last_16_months
	StartDate             string   // optional YYYY-MM-DD (clamped to 16-month floor)
	EndDate               string   // optional YYYY-MM-DD
	Dimensions            []string // subset of query | page | country | device | date | searchAppearance
	Type                  string   // web | discover | news | googleNews | image | video (default web)
	MinPosition           *float64
	MaxPosition           *float64
	MinImpressions        *int64
	Page                  string            // optional exact page drill-down URL
	Filters               []DimensionFilter // optional read-only filters (equals|notEquals|contains|notContains)
	BrandedClassification string            // all | branded | non_branded
	StartRow              int               // >= 0 pagination offset
	Limit                 int               // max 200
}

// RankOverviewQuery reads stored rank data. Device filtering and paging are
// applied by the rank source adapter.
type RankOverviewQuery struct {
	TrackerID *uuid.UUID
	Device    string // desktop | mobile | both
	Limit     int    // 1..200
	Offset    int    // >= 0
}

// SerpResultsQuery pages the frozen SERP snapshot.
type SerpResultsQuery struct {
	Limit  int
	Offset int
}

// Widget payloads, each a JSON object.
type (
	RankOverviewSnapshot  map[string]any
	SearchConsoleSnapshot map[string]any
	SerpResultsSnapshot   map[string]any
)

// Read-only dispatch errors (spec 5.2 B.3).
var (
	// ErrActionForbidden marks a write, mutating or paid action.
	ErrActionForbidden = errors.New("embeds: action forbidden on a read-only embed")
	// ErrWidgetMismatch marks a known widget action that is not the embed's widget.
	ErrWidgetMismatch = errors.New("embeds: action does not match the embed widget")
	// ErrActionNotFound marks any action outside the widget allowlist.
	ErrActionNotFound = errors.New("embeds: unknown embed action")
)
