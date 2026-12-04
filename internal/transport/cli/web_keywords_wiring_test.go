package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/app/gsc"
	"github.com/quasarank/quasarank/internal/app/keywords"
	"github.com/quasarank/quasarank/internal/app/opportunities"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil"
	httpserver "github.com/quasarank/quasarank/internal/transport/http"
)

// TestDualCompositionRoot_WiresWebsiteAndKeywordsServices pins that both openDBServicesWithOptions
// (cli/root.go) and quasarank web (cli/web.go) construct and expose WebsiteService and KeywordsService.
func TestDualCompositionRoot_WiresWebsiteAndKeywordsServices(t *testing.T) {
	sqlitePath := testutil.NewTempSQLitePath(t)
	dataDir := t.TempDir()
	cacheDir := t.TempDir()

	// 1. Composition root A: openDBServicesWithOptions (cli/root.go).
	var errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&errOut)
	gf := &globalFlags{
		dataDir:    dataDir,
		cacheDir:   cacheDir,
		dbProvider: "sqlite",
		sqlitePath: sqlitePath,
		format:     "json",
	}
	cmd.Flags().StringVar(&gf.dataDir, "data-dir", dataDir, "")
	cmd.Flags().StringVar(&gf.cacheDir, "cache-dir", cacheDir, "")
	cmd.Flags().StringVar(&gf.dbProvider, "db-provider", "sqlite", "")
	cmd.Flags().StringVar(&gf.sqlitePath, "sqlite-path", sqlitePath, "")
	cmd.Flags().StringVar(&gf.format, "format", "json", "")
	_ = cmd.Flags().Set("data-dir", dataDir)
	_ = cmd.Flags().Set("cache-dir", cacheDir)
	_ = cmd.Flags().Set("db-provider", "sqlite")
	_ = cmd.Flags().Set("sqlite-path", sqlitePath)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	svcs, err := openDBServicesWithOptions(ctx, cmd, gf, dbServiceOptions{
		deps: Deps{
			ScraperNetGuard:  netguard.NewTestClientAllowLoopback(),
			AuditNetGuard:    netguard.NewTestClientAllowLoopback(),
			ExternalNetGuard: netguard.NewTestClientAllowLoopback(),
		},
	})
	if err != nil {
		t.Fatalf("openDBServicesWithOptions: %v", err)
	}
	if svcs.website == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.website nil")
	}
	if svcs.keywords == nil {
		svcs.Close()
		t.Fatal("openDBServicesWithOptions left dbServices.keywords nil")
	}
	dom := "wiring.example.com"
	proj, err := svcs.projects.Create(ctx, projects.CreateProjectInput{
		Name:   "Wiring Project",
		Domain: &dom,
	})
	if err != nil {
		svcs.Close()
		t.Fatalf("create project: %v", err)
	}
	countries, err := svcs.keywords.ListCountries(ctx, proj.ID)
	if err != nil {
		svcs.Close()
		t.Fatalf("svcs.keywords.ListCountries: %v", err)
	}
	if len(countries) != 211 {
		svcs.Close()
		t.Fatalf("len(countries) = %d, want 211", len(countries))
	}
	svcs.Close()

	// 2. Composition root B: quasarank web (cli/web.go) mounts all 18 HTTP endpoints live.
	webCtx, webCancel := context.WithCancel(context.Background())
	defer webCancel()

	var webOut, webErr bytes.Buffer
	var probeErr error
	root := NewRootCmd(Deps{
		Version:            "dev",
		Out:                &webOut,
		ErrOut:             &webErr,
		ScraperNetGuard:    netguard.NewTestClientAllowLoopback(),
		AuditNetGuard:      netguard.NewTestClientAllowLoopback(),
		ExternalNetGuard:   netguard.NewTestClientAllowLoopback(),
		LighthouseLookPath: func(string) (string, error) { return "", io.EOF },
		OpenBrowser: func(launchURL string) error {
			defer webCancel()
			client := &http.Client{
				Timeout:       10 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			resp, err := client.Get(launchURL)
			if err != nil {
				probeErr = err
				return nil
			}
			_ = resp.Body.Close()
			var sess *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == httpserver.SessionCookieName {
					sess = c
				}
			}
			parsed, err := url.Parse(launchURL)
			if err != nil || sess == nil {
				probeErr = fmt.Errorf("missing session cookie (err=%v)", err)
				return nil
			}
			base := parsed.Scheme + "://" + parsed.Host

			// Probe mounted keywords/countries endpoint -> 200 OK with 211 entries.
			req1, _ := http.NewRequest(http.MethodGet, base+"/api/v1/projects/"+proj.ID.String()+"/keywords/countries", nil)
			req1.AddCookie(sess)
			r1, err := client.Do(req1)
			if err != nil {
				probeErr = err
				return nil
			}
			body1, _ := io.ReadAll(r1.Body)
			_ = r1.Body.Close()
			if r1.StatusCode != http.StatusOK {
				probeErr = fmt.Errorf("GET countries status = %d, want 200 (body=%s)", r1.StatusCode, string(body1))
				return nil
			}
			var cResp struct {
				Countries []any `json:"countries"`
			}
			if err := json.Unmarshal(body1, &cResp); err != nil || len(cResp.Countries) != 211 {
				probeErr = fmt.Errorf("countries len = %d (err=%v), want 211", len(cResp.Countries), err)
				return nil
			}

			// Probe mounted website/research endpoint -> 412 EXTERNAL_NOT_CONFIGURED (proving route is mounted, not 404).
			req2, _ := http.NewRequest(http.MethodPost, base+"/api/v1/projects/"+proj.ID.String()+"/website/research", strings.NewReader(`{"website":"https://wiring.example.com"}`))
			req2.Header.Set("Content-Type", "application/json")
			req2.AddCookie(sess)
			r2, err := client.Do(req2)
			if err != nil {
				probeErr = err
				return nil
			}
			body2, _ := io.ReadAll(r2.Body)
			_ = r2.Body.Close()
			if r2.StatusCode != http.StatusPreconditionFailed {
				probeErr = fmt.Errorf("POST website/research status = %d, want 412 (body=%s)", r2.StatusCode, string(body2))
				return nil
			}
			return nil
		},
	})
	root.SetArgs([]string{
		"web",
		"--port", "0",
		"--data-dir", dataDir,
		"--cache-dir", cacheDir,
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	})
	if err := root.ExecuteContext(webCtx); err != nil {
		t.Fatalf("quasarank web failed: %v (stderr=%s)", err, webErr.String())
	}
	if probeErr != nil {
		t.Fatalf("quasarank web probe failed: %v", probeErr)
	}
}

// firstPartyWiringRows answers a Search Analytics query with one striking-distance
// row (rank 5, close_to_top_three) and one page-two row, keyed by the requested
// dimensions.
func firstPartyWiringRows(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dimensions []string `json:"dimensions"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	type row struct {
		Keys        []string `json:"keys"`
		Clicks      int64    `json:"clicks"`
		Impressions int64    `json:"impressions"`
		CTR         float64  `json:"ctr"`
		Position    float64  `json:"position"`
	}
	src := []struct {
		query, page string
		position    float64
		impressions int64
	}{
		{"crm pipeline tool", "https://wiring.example.com/crm", 5.0, 900},
		{"b2b onboarding checklist", "https://wiring.example.com/onboarding", 14.2, 400},
	}
	rows := make([]row, 0, len(src))
	for _, s := range src {
		keys := make([]string, 0, len(body.Dimensions))
		for _, dim := range body.Dimensions {
			if dim == "page" {
				keys = append(keys, s.page)
			} else {
				keys = append(keys, s.query)
			}
		}
		rows = append(rows, row{Keys: keys, Clicks: 9, Impressions: s.impressions, CTR: 0.01, Position: s.position})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
}

// TestDualCompositionRoot_WiresGSCSeedsAndOpportunityScorer pins that both
// openDBServicesWithOptions (cli/root.go) and quasarank web (cli/web.go) feed
// keywords.ServiceOptions.GSCSeeds from the Search Console service and register
// the local search.opportunity_scorer: a bound site yields
// search_console_connected true with a close_to_top_three seed, and an
// unconnected project degrades to false without any Search Console call ($0).
func TestDualCompositionRoot_WiresGSCSeedsAndOpportunityScorer(t *testing.T) {
	sqlitePath := testutil.NewTempSQLitePath(t)
	dataDir := t.TempDir()

	var analyticsCalls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/searchAnalytics/query") {
			analyticsCalls.Add(1)
			firstPartyWiringRows(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fake.Close()

	deps := loopbackTestDeps()
	deps.FirstPartyEndpoints = &FirstPartyEndpoints{
		GSC: &gsc.Endpoints{
			WebmastersBaseURL: fake.URL + "/webmasters/v3",
			InspectionBaseURL: fake.URL + "/v1",
			Timeout:           5 * time.Second,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Composition root A: openDBServicesWithOptions (cli/root.go).
	svcs := openInternalTestServices(t, sqlitePath, dataDir, t.TempDir(), deps)
	if svcs.google == nil || svcs.gsc == nil || svcs.opportunities == nil || svcs.indexnow == nil {
		t.Fatalf("openDBServicesWithOptions left a first-party service nil: google=%v gsc=%v opportunities=%v indexnow=%v",
			svcs.google != nil, svcs.gsc != nil, svcs.opportunities != nil, svcs.indexnow != nil)
	}
	boundDomain := "wiring.example.com"
	bound, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "Bound Project", Domain: &boundDomain})
	if err != nil {
		t.Fatalf("create bound project: %v", err)
	}
	looseDomain := "loose.example.com"
	loose, err := svcs.projects.Create(ctx, projects.CreateProjectInput{Name: "Loose Project", Domain: &looseDomain})
	if err != nil {
		t.Fatalf("create unconnected project: %v", err)
	}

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
	if _, err := svcs.db.GoogleConnections.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: bound.ID, Provider: google.ProviderGSC, GoogleAccountID: "wiring-account",
		AccountEmail: &email, AccessTokenEnc: seal("wiring-seeded-access"), RefreshTokenEnc: seal("wiring-seeded-refresh"),
		TokenExpiresAt: now.Add(24 * time.Hour), GrantedScopes: google.ScopeWebmastersReadonly, Now: now,
	}); err != nil {
		t.Fatalf("seed gsc connection: %v", err)
	}
	if _, err := svcs.db.GoogleConnections.BindGSCSite(ctx, bound.ID, "sc-domain:wiring.example.com", "siteOwner", now); err != nil {
		t.Fatalf("bind gsc site: %v", err)
	}

	res, err := svcs.keywords.GetSuggested(ctx, bound.ID)
	if err != nil {
		t.Fatalf("root A GetSuggested(bound): %v", err)
	}
	if err := checkGSCSeedSuggestions(res, true); err != nil {
		t.Fatalf("root A bound: %v", err)
	}

	callsBefore := analyticsCalls.Load()
	res, err = svcs.keywords.GetSuggested(ctx, loose.ID)
	if err != nil {
		t.Fatalf("root A GetSuggested(unconnected): %v", err)
	}
	if err := checkGSCSeedSuggestions(res, false); err != nil {
		t.Fatalf("root A unconnected: %v", err)
	}
	if got := analyticsCalls.Load(); got != callsBefore {
		t.Fatalf("root A unconnected project made %d Search Console call(s), want 0", got-callsBefore)
	}

	opp, err := svcs.opportunities.GetOpportunities(ctx, bound.ID, opportunities.Request{})
	if err != nil {
		t.Fatalf("root A GetOpportunities: %v", err)
	}
	if opp.Meta.ProviderVersion != opportunities.ProviderVersion || opp.Meta.Degraded {
		t.Fatalf("root A opportunities meta = %+v, want the local scorer %q, not degraded", opp.Meta, opportunities.ProviderVersion)
	}
	svcs.Close()

	// 2. Composition root B: quasarank web (cli/web.go), with a fresh cache so the
	// Search Console fetch runs again through the web root's own services.
	webCtx, webCancel := context.WithCancel(context.Background())
	defer webCancel()
	var webOut, webErr bytes.Buffer
	var probeErr error
	webDeps := deps
	webDeps.Version = "dev"
	webDeps.Out = &webOut
	webDeps.ErrOut = &webErr
	webDeps.LighthouseLookPath = func(string) (string, error) { return "", io.EOF }
	webDeps.OpenBrowser = func(launchURL string) error {
		defer webCancel()
		probeErr = probeFirstPartyWebRoot(launchURL, bound.ID.String(), loose.ID.String(), &analyticsCalls)
		return nil
	}
	root := NewRootCmd(webDeps)
	root.SetArgs([]string{
		"web",
		"--port", "0",
		"--data-dir", dataDir,
		"--cache-dir", t.TempDir(),
		"--db-provider", "sqlite",
		"--sqlite-path", sqlitePath,
	})
	if err := root.ExecuteContext(webCtx); err != nil {
		t.Fatalf("quasarank web failed: %v (stderr=%s)", err, webErr.String())
	}
	if probeErr != nil {
		t.Fatalf("quasarank web probe failed: %v", probeErr)
	}
}

// checkGSCSeedSuggestions checks search_console_connected and the presence of
// the close_to_top_three seed against wantConnected.
func checkGSCSeedSuggestions(res keywords.SuggestedKeywordsResponse, wantConnected bool) error {
	if res.SearchConsoleConnected != wantConnected {
		return fmt.Errorf("search_console_connected = %v, want %v (res=%+v)", res.SearchConsoleConnected, wantConnected, res)
	}
	hasTopThree := false
	for _, s := range res.Suggestions {
		if s.Keyword == "crm pipeline tool" && s.Reason == keywords.SuggestionCloseToTopThree {
			hasTopThree = true
		}
	}
	if hasTopThree != wantConnected {
		return fmt.Errorf("close_to_top_three seed present = %v, want %v (suggestions=%+v)", hasTopThree, wantConnected, res.Suggestions)
	}
	return nil
}

// probeFirstPartyWebRoot exchanges the bootstrap token for a session and checks
// suggestions for both projects, the opportunities route and the health slots.
func probeFirstPartyWebRoot(launchURL, boundID, looseID string, analyticsCalls *atomic.Int32) error {
	client := &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(launchURL)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	var sess *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == httpserver.SessionCookieName {
			sess = c
		}
	}
	parsed, err := url.Parse(launchURL)
	if err != nil || sess == nil {
		return fmt.Errorf("missing session cookie (err=%v)", err)
	}
	base := parsed.Scheme + "://" + parsed.Host
	get := func(path string, dst any) error {
		req, _ := http.NewRequest(http.MethodGet, base+path, nil)
		req.AddCookie(sess)
		r, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = r.Body.Close() }()
		body, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusOK {
			return fmt.Errorf("GET %s status = %d, want 200 (body=%s)", path, r.StatusCode, body)
		}
		return json.Unmarshal(body, dst)
	}

	var bound keywords.SuggestedKeywordsResponse
	if err := get("/api/v1/projects/"+boundID+"/keywords/suggestions", &bound); err != nil {
		return err
	}
	if err := checkGSCSeedSuggestions(bound, true); err != nil {
		return fmt.Errorf("web bound: %w", err)
	}

	before := analyticsCalls.Load()
	var loose keywords.SuggestedKeywordsResponse
	if err := get("/api/v1/projects/"+looseID+"/keywords/suggestions", &loose); err != nil {
		return err
	}
	if err := checkGSCSeedSuggestions(loose, false); err != nil {
		return fmt.Errorf("web unconnected: %w", err)
	}
	if got := analyticsCalls.Load(); got != before {
		return fmt.Errorf("web unconnected project made %d Search Console call(s), want 0", got-before)
	}

	var opp opportunities.Result
	if err := get("/api/v1/projects/"+boundID+"/search-opportunities", &opp); err != nil {
		return err
	}
	if opp.Meta.ProviderVersion != opportunities.ProviderVersion || opp.Meta.Degraded {
		return fmt.Errorf("web opportunities meta = %+v, want the local scorer", opp.Meta)
	}

	// The GA4 routes are mounted: a project without a GA4 row answers the
	// service's NOT_CONNECTED, not the router's generic NOT_FOUND.
	req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/projects/"+looseID+"/ga4/properties", nil)
	req.AddCookie(sess)
	ga4Resp, err := client.Do(req)
	if err != nil {
		return err
	}
	ga4Body, _ := io.ReadAll(ga4Resp.Body)
	_ = ga4Resp.Body.Close()
	var ga4Env struct {
		Code string `json:"code"`
	}
	if ga4Resp.StatusCode != http.StatusNotFound || json.Unmarshal(ga4Body, &ga4Env) != nil || ga4Env.Code != "NOT_CONNECTED" {
		return fmt.Errorf("web GET ga4/properties = %d %s, want 404 NOT_CONNECTED", ga4Resp.StatusCode, ga4Body)
	}

	var health struct {
		Slots map[string]string `json:"slots"`
	}
	if err := get("/api/v1/health", &health); err != nil {
		return err
	}
	if got := health.Slots[domain.CapSearchOpportunityScorer]; got != config.ModeLocal {
		return fmt.Errorf("web health slots[%s] = %q, want %q", domain.CapSearchOpportunityScorer, got, config.ModeLocal)
	}
	return nil
}
