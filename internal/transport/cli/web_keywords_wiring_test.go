package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/quasarank/quasarank/internal/app/projects"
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
