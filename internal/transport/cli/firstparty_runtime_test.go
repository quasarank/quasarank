package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/testutil"
)

// ga4WiringLandingRows answers the organic_landing_pages runReport with the
// requested headers and one row for /crm on the bound host.
func ga4WiringLandingRows(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dimensions []struct {
			Name string `json:"name"`
		} `json:"dimensions"`
		Metrics []struct {
			Name string `json:"name"`
		} `json:"metrics"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	type value struct {
		Value string `json:"value"`
	}
	values := map[string]string{
		"hostName": "wiring.example.com", "landingPage": "/crm",
		"sessions": "120", "activeUsers": "100", "engagedSessions": "80",
		"engagementRate": "0.66", "keyEvents": "12", "sessionKeyEventRate": "0.1",
	}
	var dimHeaders, metricHeaders []map[string]string
	var dims, metrics []value
	for _, d := range body.Dimensions {
		dimHeaders = append(dimHeaders, map[string]string{"name": d.Name})
		dims = append(dims, value{values[d.Name]})
	}
	for _, m := range body.Metrics {
		metricHeaders = append(metricHeaders, map[string]string{"name": m.Name})
		metrics = append(metrics, value{values[m.Name]})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"dimensionHeaders": dimHeaders,
		"metricHeaders":    metricHeaders,
		"rows":             []map[string]any{{"dimensionValues": dims, "metricValues": metrics}},
		"rowCount":         1,
	})
}

// TestFirstPartyRuntime_WiresGA4IntoOpportunities pins A20-6 / R20-F7: the
// runtime builds ga4.Service from FirstPartyEndpoints.GA4 and hands it to the
// opportunity service, so a project with a bound GA4 property scores in Mode A
// through the real GA4 report path, and an unbound one still falls back to Mode B.
func TestFirstPartyRuntime_WiresGA4IntoOpportunities(t *testing.T) {
	var analyticsCalls, runReportCalls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/searchAnalytics/query"):
			analyticsCalls.Add(1)
			firstPartyWiringRows(w, r)
		case r.URL.Path == "/data/v1beta/properties/424242:runReport":
			if r.Header.Get("Authorization") != "Bearer wiring-ga4-access" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			runReportCalls.Add(1)
			ga4WiringLandingRows(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	deps := loopbackTestDeps()
	deps.FirstPartyEndpoints = &FirstPartyEndpoints{
		GSC: &gsc.Endpoints{
			WebmastersBaseURL: fake.URL + "/webmasters/v3",
			InspectionBaseURL: fake.URL + "/v1",
			Timeout:           5 * time.Second,
		},
		GA4: &ga4.Endpoints{
			AdminV1Beta:  fake.URL + "/admin/v1beta",
			AdminV1Alpha: fake.URL + "/admin/v1alpha",
			Data:         fake.URL + "/data/v1beta",
		},
	}
	svcs := openInternalTestServices(t, testutil.NewTempSQLitePath(t), t.TempDir(), t.TempDir(), deps)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	masterKey, err := config.ResolveMasterKey(svcs.cfg)
	if err != nil {
		t.Fatalf("resolve master key: %v", err)
	}
	seal := func(plain string) string {
		t.Helper()
		enc, err := config.EncryptSecretWithAAD(masterKey, plain, []byte(config.GoogleOAuthTokensAAD))
		if err != nil {
			t.Fatalf("seal token: %v", err)
		}
		return enc
	}
	now := time.Now().UTC()
	email := "owner@example.com"
	seed := func(projectID uuid.UUID, provider, access, scope string) {
		t.Helper()
		if _, err := svcs.db.GoogleConnections.UpsertConnection(ctx, google.UpsertConnectionInput{
			ID: uuid.New(), ProjectID: projectID, Provider: provider, GoogleAccountID: "wiring-account",
			AccountEmail: &email, AccessTokenEnc: seal(access), RefreshTokenEnc: seal(access + "-refresh"),
			TokenExpiresAt: now.Add(24 * time.Hour), GrantedScopes: scope, Now: now,
		}); err != nil {
			t.Fatalf("seed %s connection: %v", provider, err)
		}
	}
	newProject := func(name, dom string) uuid.UUID {
		t.Helper()
		p, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: name, Domain: &dom})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		seed(p.ID, google.ProviderGSC, "wiring-gsc-access", google.ScopeWebmastersReadonly)
		if _, err := svcs.db.GoogleConnections.BindGSCSite(ctx, p.ID, "sc-domain:wiring.example.com", "siteOwner", now); err != nil {
			t.Fatalf("bind gsc site: %v", err)
		}
		return p.ID
	}

	bound := newProject("Bound Project", "wiring.example.com")
	seed(bound, google.ProviderGA4, "wiring-ga4-access", google.ScopeAnalyticsReadonly)
	if _, err := svcs.db.GoogleConnections.BindGA4Property(ctx, bound, google.GA4PropertyBinding{
		PropertyID: "properties/424242", DisplayName: "Wiring", TimeZone: "Europe/Berlin", CurrencyCode: "EUR", Now: now,
	}); err != nil {
		t.Fatalf("bind ga4 property: %v", err)
	}

	res, err := svcs.opportunities.GetOpportunities(ctx, bound, opportunities.Request{})
	if err != nil {
		t.Fatalf("GetOpportunities(bound): %v", err)
	}
	if !res.Scoring.GA4Connected || res.Source != opportunities.SourceGSCAndGA4 || runReportCalls.Load() != 1 {
		t.Fatalf("bound result = source %q scoring %+v runReport calls %d, want Mode A through the GA4 service",
			res.Source, res.Scoring, runReportCalls.Load())
	}
	if res.Coverage.JoinedPages != 1 || res.Coverage.GA4RowsConsidered != 1 {
		t.Fatalf("coverage = %+v, want /crm joined", res.Coverage)
	}
	if res.Request.GA4TimeZone == nil || *res.Request.GA4TimeZone != "Europe/Berlin" {
		t.Fatalf("ga4_time_zone = %v, want Europe/Berlin", res.Request.GA4TimeZone)
	}

	loose := newProject("Loose Project", "loose.example.com")
	res, err = svcs.opportunities.GetOpportunities(ctx, loose, opportunities.Request{})
	if err != nil {
		t.Fatalf("GetOpportunities(no GA4): %v", err)
	}
	if res.Scoring.GA4Connected || runReportCalls.Load() != 1 {
		t.Fatalf("no-GA4 result scoring %+v runReport calls %d, want Mode B without a GA4 call", res.Scoring, runReportCalls.Load())
	}
	if analyticsCalls.Load() != 2 {
		t.Fatalf("Search Console calls = %d, want 2", analyticsCalls.Load())
	}
}
