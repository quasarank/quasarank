package gsc_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/domain"
)

func f64(v float64) *float64 { return &v }
func i64(v int64) *int64     { return &v }

func TestValidatePerformanceRequest_DimensionsFiltersAndTypes(t *testing.T) {
	if gsc.DefaultRowLimit != 250 || gsc.MaxRowLimit != 1000 || gsc.HardRowLimit != 25000 || gsc.MetricFilterFetchSize != 1000 {
		t.Fatalf("row limits = %d/%d/%d/%d", gsc.DefaultRowLimit, gsc.MaxRowLimit, gsc.HardRowLimit, gsc.MetricFilterFetchSize)
	}

	t.Run("defaults", func(t *testing.T) {
		got, err := gsc.ValidatePerformanceRequest(gsc.PerformanceRequest{}, gsc.MaxRowLimit)
		if err != nil {
			t.Fatalf("empty request: %v", err)
		}
		if got.Type != "web" || !reflect.DeepEqual(got.Dimensions, []string{"query"}) || got.RowLimit != 250 || got.DataState != "all" {
			t.Fatalf("defaults = %+v, want web/[query]/250/all", got)
		}
		if got.DateRange != "last_28_days" || got.StartRow != 0 {
			t.Fatalf("default range/start = %q/%d, want last_28_days/0", got.DateRange, got.StartRow)
		}
		// discover and googleNews forbid the query dimension, so they default to page.
		for _, typ := range []string{"discover", "googleNews"} {
			got, err := gsc.ValidatePerformanceRequest(gsc.PerformanceRequest{Type: typ}, gsc.MaxRowLimit)
			if err != nil || !reflect.DeepEqual(got.Dimensions, []string{"page"}) {
				t.Fatalf("%s defaults = %+v, %v; want [page]", typ, got.Dimensions, err)
			}
		}
		// Explicit dates leave the preset empty.
		got, err = gsc.ValidatePerformanceRequest(gsc.PerformanceRequest{StartDate: "2026-11-01", EndDate: "2026-11-20"}, gsc.MaxRowLimit)
		if err != nil || got.DateRange != "" {
			t.Fatalf("explicit dates = %+v, %v; want an empty date_range", got, err)
		}
	})

	t.Run("normalization does not alias the caller's slices", func(t *testing.T) {
		in := gsc.PerformanceRequest{Dimensions: []string{" page "}, Filters: []gsc.Filter{{Dimension: "page", Operator: "contains", Expression: "/blog"}}}
		got, err := gsc.ValidatePerformanceRequest(in, gsc.MaxRowLimit)
		if err != nil {
			t.Fatalf("validate: %v", err)
		}
		got.Dimensions[0] = "mutated"
		got.Filters[0].Expression = "mutated"
		if in.Dimensions[0] != " page " || in.Filters[0].Expression != "/blog" {
			t.Fatalf("caller request mutated: %+v", in)
		}
	})

	brandFilter := gsc.Filter{Dimension: "brandedClassification", Operator: "equals", Expression: "BRANDED"}
	queryFilter := gsc.Filter{Dimension: "query", Operator: "contains", Expression: "saas"}

	accepted := []struct {
		name string
		req  gsc.PerformanceRequest
		max  int
	}{
		{"news keeps query plus brand", gsc.PerformanceRequest{Type: "news", Dimensions: []string{"query", "brandedClassification"}, Filters: []gsc.Filter{{Dimension: "brandedClassification", Operator: "equals", Expression: "NON_BRANDED"}}}, gsc.MaxRowLimit},
		{"news with a query filter", gsc.PerformanceRequest{Type: "news", Filters: []gsc.Filter{queryFilter}}, gsc.MaxRowLimit},
		{"web brand filter", gsc.PerformanceRequest{Filters: []gsc.Filter{brandFilter}}, gsc.MaxRowLimit},
		{"searchAppearance alone", gsc.PerformanceRequest{Dimensions: []string{"searchAppearance"}}, gsc.MaxRowLimit},
		{"discover page and country", gsc.PerformanceRequest{Type: "discover", Dimensions: []string{"page", "country"}, Filters: []gsc.Filter{{Dimension: "country", Operator: "equals", Expression: "usa"}}}, gsc.MaxRowLimit},
		{"googleNews page and device filter", gsc.PerformanceRequest{Type: "googleNews", Dimensions: []string{"page"}, Filters: []gsc.Filter{{Dimension: "device", Operator: "equals", Expression: "MOBILE"}}}, gsc.MaxRowLimit},
		{"image and video types", gsc.PerformanceRequest{Type: "image"}, gsc.MaxRowLimit},
		{"row limit 1000 at max 1000", gsc.PerformanceRequest{RowLimit: 1000}, gsc.MaxRowLimit},
		{"row limit 25000 at the hard cap", gsc.PerformanceRequest{RowLimit: 25000}, gsc.HardRowLimit},
		{"position and impression bounds", gsc.PerformanceRequest{MinPosition: f64(1), MaxPosition: f64(20), MinImpressions: i64(0)}, gsc.MaxRowLimit},
		{"equal position bounds", gsc.PerformanceRequest{MinPosition: f64(5), MaxPosition: f64(5)}, gsc.MaxRowLimit},
		{"final data state and a start row", gsc.PerformanceRequest{DataState: "final", StartRow: 5000}, gsc.MaxRowLimit},
		{"explicit dates", gsc.PerformanceRequest{StartDate: "2026-11-01", EndDate: "2026-11-20"}, gsc.MaxRowLimit},
	}
	for _, c := range accepted {
		if _, err := gsc.ValidatePerformanceRequest(c.req, c.max); err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
	}

	rejected := []struct {
		name string
		req  gsc.PerformanceRequest
		max  int
	}{
		{"searchAppearance plus query", gsc.PerformanceRequest{Dimensions: []string{"searchAppearance", "query"}}, gsc.MaxRowLimit},
		{"unknown dimension", gsc.PerformanceRequest{Dimensions: []string{"keyword"}}, gsc.MaxRowLimit},
		{"duplicate dimension", gsc.PerformanceRequest{Dimensions: []string{"query", "query"}}, gsc.MaxRowLimit},
		{"brand filter with contains", gsc.PerformanceRequest{Filters: []gsc.Filter{{Dimension: "brandedClassification", Operator: "contains", Expression: "BRANDED"}}}, gsc.MaxRowLimit},
		{"brand filter with a non-enum value", gsc.PerformanceRequest{Filters: []gsc.Filter{{Dimension: "brandedClassification", Operator: "equals", Expression: "branded"}}}, gsc.MaxRowLimit},
		{"BRANDED plus a query filter", gsc.PerformanceRequest{Filters: []gsc.Filter{brandFilter, queryFilter}}, gsc.MaxRowLimit},
		{"discover with the query dimension", gsc.PerformanceRequest{Type: "discover", Dimensions: []string{"query"}}, gsc.MaxRowLimit},
		{"discover with the brand dimension", gsc.PerformanceRequest{Type: "discover", Dimensions: []string{"page", "brandedClassification"}}, gsc.MaxRowLimit},
		{"discover with a query filter", gsc.PerformanceRequest{Type: "discover", Dimensions: []string{"page"}, Filters: []gsc.Filter{queryFilter}}, gsc.MaxRowLimit},
		{"discover with a device filter", gsc.PerformanceRequest{Type: "discover", Dimensions: []string{"page"}, Filters: []gsc.Filter{{Dimension: "device", Operator: "equals", Expression: "MOBILE"}}}, gsc.MaxRowLimit},
		{"googleNews with a brand filter", gsc.PerformanceRequest{Type: "googleNews", Dimensions: []string{"page"}, Filters: []gsc.Filter{brandFilter}}, gsc.MaxRowLimit},
		{"googleNews with the query dimension", gsc.PerformanceRequest{Type: "googleNews", Dimensions: []string{"query"}}, gsc.MaxRowLimit},
		{"unknown type", gsc.PerformanceRequest{Type: "shopping"}, gsc.MaxRowLimit},
		{"unknown operator", gsc.PerformanceRequest{Filters: []gsc.Filter{{Dimension: "page", Operator: "includingRegex", Expression: ".*"}}}, gsc.MaxRowLimit},
		{"date filter", gsc.PerformanceRequest{Filters: []gsc.Filter{{Dimension: "date", Operator: "equals", Expression: "2026-11-01"}}}, gsc.MaxRowLimit},
		{"blank filter expression", gsc.PerformanceRequest{Filters: []gsc.Filter{{Dimension: "page", Operator: "contains", Expression: "  "}}}, gsc.MaxRowLimit},
		{"negative row limit", gsc.PerformanceRequest{RowLimit: -1}, gsc.MaxRowLimit},
		{"row limit 1001 at max 1000", gsc.PerformanceRequest{RowLimit: 1001}, gsc.MaxRowLimit},
		{"row limit 25001 at the hard cap", gsc.PerformanceRequest{RowLimit: 25001}, gsc.HardRowLimit},
		{"MinPosition 0", gsc.PerformanceRequest{MinPosition: f64(0)}, gsc.MaxRowLimit},
		{"MaxPosition 0", gsc.PerformanceRequest{MaxPosition: f64(0)}, gsc.MaxRowLimit},
		{"Min greater than Max", gsc.PerformanceRequest{MinPosition: f64(11), MaxPosition: f64(10)}, gsc.MaxRowLimit},
		{"MinImpressions -1", gsc.PerformanceRequest{MinImpressions: i64(-1)}, gsc.MaxRowLimit},
		{"DataState fresh", gsc.PerformanceRequest{DataState: "fresh"}, gsc.MaxRowLimit},
		{"StartRow -1", gsc.PerformanceRequest{StartRow: -1}, gsc.MaxRowLimit},
		{"half date range", gsc.PerformanceRequest{StartDate: "2026-11-01"}, gsc.MaxRowLimit},
		{"slashed date", gsc.PerformanceRequest{StartDate: "2026/11/01", EndDate: "2026-11-20"}, gsc.MaxRowLimit},
		{"start after end", gsc.PerformanceRequest{StartDate: "2026-11-21", EndDate: "2026-11-20"}, gsc.MaxRowLimit},
		{"unknown preset", gsc.PerformanceRequest{DateRange: "yesterday"}, gsc.MaxRowLimit},
	}
	for _, c := range rejected {
		if _, err := gsc.ValidatePerformanceRequest(c.req, c.max); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("%s: error = %v, want ErrValidation", c.name, err)
		}
	}
}

func TestPerformanceRequest_SnakeCaseJSON(t *testing.T) {
	raw, err := json.Marshal(gsc.PerformanceRequest{
		Type: "web", DateRange: "last_7_days", Dimensions: []string{"query"},
		Filters:  []gsc.Filter{{Dimension: "page", Operator: "contains", Expression: "/blog"}},
		RowLimit: 10, StartRow: 2, MinPosition: f64(1), MaxPosition: f64(20), MinImpressions: i64(5), DataState: "all", Refresh: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"type"`, `"date_range"`, `"dimensions"`, `"filters"`, `"dimension"`, `"operator"`, `"expression"`, `"row_limit"`, `"start_row"`, `"min_position"`, `"max_position"`, `"min_impressions"`, `"data_state"`, `"refresh"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("JSON %s lacks key %s", raw, key)
		}
	}
}
