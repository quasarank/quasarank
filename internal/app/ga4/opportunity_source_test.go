package ga4_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/opportunities"
)

func TestGetBoundProperty_States(t *testing.T) {
	t.Run("no row is ok=false with a zero value and a nil error", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.repo.conn = nil
		got, ok, err := h.svc.GetBoundProperty(h.ctx, h.projectID)
		if err != nil || ok || got != (opportunities.BoundGA4Property{}) {
			t.Fatalf("GetBoundProperty = %+v, %v, %v; want zero, false, nil", got, ok, err)
		}
		h.requireCalls(t, 0)
	})

	t.Run("unbound is ok=false with the connection id (D4)", func(t *testing.T) {
		h := newSvcHarness(t, "")
		got, ok, err := h.svc.GetBoundProperty(h.ctx, h.projectID)
		if err != nil || ok {
			t.Fatalf("GetBoundProperty = %+v, %v, %v; want ok=false, nil", got, ok, err)
		}
		if got.ConnectionID != h.repo.conn.ID || got.ConnectionID == uuid.Nil {
			t.Fatalf("ConnectionID = %s, want %s", got.ConnectionID, h.repo.conn.ID)
		}
		if got.PropertyID != "" || got.PropertyTimeZone != "" {
			t.Fatalf("unbound property carries binding fields: %+v", got)
		}
	})

	t.Run("bound returns every field", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		got, ok, err := h.svc.GetBoundProperty(h.ctx, h.projectID)
		if err != nil || !ok {
			t.Fatalf("GetBoundProperty ok=%v err=%v, want bound", ok, err)
		}
		want := opportunities.BoundGA4Property{
			PropertyID:           testPropertyPath,
			PropertyDisplayName:  "Bound Site",
			PropertyTimeZone:     "Europe/Berlin",
			PropertyCurrencyCode: "EUR",
			ConnectionID:         h.repo.conn.ID,
			UpdatedAt:            h.repo.conn.UpdatedAt,
		}
		if got != want {
			t.Fatalf("GetBoundProperty = %+v, want %+v", got, want)
		}
		h.requireCalls(t, 0)
	})
}

func TestFetchOrganicLandingPagesForOpportunities_RequestAndMapping(t *testing.T) {
	t.Run("request shape and restricted mapping", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, []fakeRow{
			{dims: []string{"www.example.com", "/pricing"}, metrics: []string{"120", "100", "80", "0.66", "999", "999"}},
			{dims: []string{"www.example.com", "/docs"}, metrics: []string{"40", "35", "20", "0.5", "999", "999"}},
		}, 2, `{"subjectToThresholding":true,"schemaRestrictionResponse":{"activeMetricRestrictions":[{"metricName":"keyEvents"},{"metricName":"sessionKeyEventRate"}]}}`))

		in, ok, err := h.svc.FetchOrganicLandingPagesForOpportunities(h.ctx, h.projectID, "2026-11-02", "2026-11-29", false)
		if err != nil || !ok {
			t.Fatalf("Fetch ok=%v err=%v, want ok", ok, err)
		}
		calls := h.requireCalls(t, 1)
		assertJSONEqual(t, calls[0].Body, wireBody(
			`"dateRanges":[{"startDate":"2026-11-02","endDate":"2026-11-29"}]`,
			`"dimensions":`+wireNames(landingDims...), `"metrics":`+wireNames(landingMetrics...),
			wireOrganic, wireOrder("sessions"), `"limit":1000`, wireFlags))

		if len(in.Rows) != 2 || in.TotalRowCount != 2 {
			t.Fatalf("rows = %+v total %d, want 2/2", in.Rows, in.TotalRowCount)
		}
		r := in.Rows[0]
		if r.HostName != "www.example.com" || r.LandingPage != "/pricing" || r.Sessions != 120 {
			t.Fatalf("row 0 = %+v", r)
		}
		if r.ActiveUsers == nil || *r.ActiveUsers != 100 || r.EngagedSessions == nil || *r.EngagedSessions != 80 {
			t.Fatalf("row 0 counts = %v %v", r.ActiveUsers, r.EngagedSessions)
		}
		if r.EngagementRate == nil || *r.EngagementRate != 0.66 {
			t.Fatalf("row 0 engagementRate = %v, want 0.66", r.EngagementRate)
		}
		if r.KeyEvents != nil || r.SessionKeyEventRate != nil {
			t.Fatalf("restricted metrics coerced: keyEvents %v sessionKeyEventRate %v", r.KeyEvents, r.SessionKeyEventRate)
		}
		if !slices.Equal(r.RestrictedMetrics, []string{"keyEvents", "sessionKeyEventRate"}) {
			t.Fatalf("RestrictedMetrics = %v, want [keyEvents sessionKeyEventRate]", r.RestrictedMetrics)
		}
		if !in.HasLimitedData {
			t.Fatal("HasLimitedData = false, want true")
		}
		if in.Warnings == nil || len(in.Warnings) != 0 {
			t.Fatalf("Warnings = %#v, want []", in.Warnings)
		}
		if !bytes.Contains(in.ReportMetadata, []byte(`"has_limited_data":true`)) || !bytes.Contains(in.ReportMetadata, []byte(`"restricted_metrics":["keyEvents","sessionKeyEventRate"]`)) {
			t.Fatalf("ReportMetadata = %s", in.ReportMetadata)
		}
		if !bytes.Contains(in.Quota, []byte(`"tokensPerDay"`)) {
			t.Fatalf("Quota = %s, want propertyQuota verbatim", in.Quota)
		}
		var md map[string]any
		if err := json.Unmarshal(in.ReportMetadata, &md); err != nil {
			t.Fatalf("ReportMetadata is not JSON: %v", err)
		}
	})

	t.Run("an end past the last complete day is clamped with one warning", func(t *testing.T) {
		h := newSvcHarness(t, testPropertyPath)
		h.srv.Enqueue(reportCassette(runReportPath, landingDims, landingMetrics, genRows(landingDims, landingMetrics, 0, 1), 1, ""))
		in, ok, err := h.svc.FetchOrganicLandingPagesForOpportunities(h.ctx, h.projectID, "2026-11-02", "2026-12-20", false)
		if err != nil || !ok {
			t.Fatalf("Fetch ok=%v err=%v", ok, err)
		}
		if !slices.Equal(in.Warnings, []string{ga4.WarnEndDateClamped}) {
			t.Fatalf("Warnings = %v, want [end_date_clamped]", in.Warnings)
		}
		calls := h.requireCalls(t, 1)
		if b := requestBody(t, calls[0]); b["dateRanges"].([]any)[0].(map[string]any)["endDate"] != "2026-12-01" {
			t.Fatalf("dateRanges = %v, want end 2026-12-01", b["dateRanges"])
		}
	})

	t.Run("unbound and unconnected are ok=false without upstream calls", func(t *testing.T) {
		h := newSvcHarness(t, "")
		if _, ok, err := h.svc.FetchOrganicLandingPagesForOpportunities(h.ctx, h.projectID, "2026-11-02", "2026-11-29", false); ok || err != nil {
			t.Fatalf("unbound Fetch ok=%v err=%v, want false, nil", ok, err)
		}
		h.repo.conn = nil
		if _, ok, err := h.svc.FetchOrganicLandingPagesForOpportunities(h.ctx, h.projectID, "2026-11-02", "2026-11-29", false); ok || err != nil {
			t.Fatalf("unconnected Fetch ok=%v err=%v, want false, nil", ok, err)
		}
		h.requireCalls(t, 0)
	})
}
