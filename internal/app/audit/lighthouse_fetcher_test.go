package audit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestLighthouseRunner_DelegatesTier3ToPaidLighthouseFetcher(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite MigrateUp: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })

	backend := newSQLiteAuditBackend(sdb)
	pageURL := "https://example.com/"
	projID, auditRec, pageIDs := createLHTestAudit(t, backend, pageURL, []string{pageURL})

	var directHTTPCount atomic.Int32
	trapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHTTPCount.Add(1)
		http.Error(w, "unexpected direct HTTP call", http.StatusInternalServerError)
	}))
	defer trapSrv.Close()

	type fetchCall struct {
		projectID uuid.UUID
		targetURL string
		strategy  string
	}
	var (
		mu    sync.Mutex
		calls []fetchCall
	)
	fixture := lhFixtureReport(t, lhFixtureOpts{inpKey: "interaction-to-next-paint", inpMs: 120})

	runner := NewLighthouseRunner(LighthouseRunnerOptions{
		Repo:          backend.repo,
		Cache:         filecache.New(t.TempDir()),
		NetGuard:      netguard.NewTestClientAllowLoopback(),
		AllowLoopback: true,
		LookupHostIPs: publicLookup,
		LookPath:      fakeLookPath(map[string]bool{}),
		Config: config.Config{
			External: config.ExternalConfig{
				DataForSEO: config.DataForSEOConfig{
					Login:    "acct@example.com",
					Password: "canary-dfs-password",
				},
			},
		},
		DataForSEOBaseURL: trapSrv.URL,
		PaidLighthouseFetcher: func(_ context.Context, gotProjectID uuid.UUID, targetURL, strategy string) ([]byte, error) {
			mu.Lock()
			calls = append(calls, fetchCall{
				projectID: gotProjectID,
				targetURL: targetURL,
				strategy:  strategy,
			})
			mu.Unlock()
			return fixture, nil
		},
	})

	if got := runner.ProviderName(); got != lighthouseProviderDataForSEO {
		t.Fatalf("ProviderName() = %q, want %q", got, lighthouseProviderDataForSEO)
	}

	if err := runner.RunPhase(ctx, domain.LighthousePhaseInput{
		AuditID:      auditRec.ID,
		ProjectID:    projID,
		StartURL:     pageURL,
		Config:       domain.AuditConfig{MaxPages: 10, LighthouseStrategy: "auto"},
		PagesCrawled: 1,
	}); err != nil {
		t.Fatalf("RunPhase: %v", err)
	}

	if got := directHTTPCount.Load(); got != 0 {
		t.Fatalf("direct HTTP calls = %d, want 0 when PaidLighthouseFetcher is injected", got)
	}

	mu.Lock()
	gotCalls := append([]fetchCall(nil), calls...)
	mu.Unlock()

	if len(gotCalls) != 2 {
		t.Fatalf("PaidLighthouseFetcher calls = %d, want 2 (mobile + desktop)", len(gotCalls))
	}
	seenStrategies := map[string]bool{}
	for _, c := range gotCalls {
		if c.projectID != projID {
			t.Fatalf("fetcher projectID = %s, want %s", c.projectID, projID)
		}
		if c.targetURL != pageURL {
			t.Fatalf("fetcher targetURL = %q, want %q", c.targetURL, pageURL)
		}
		seenStrategies[c.strategy] = true
	}
	if !seenStrategies["mobile"] || !seenStrategies["desktop"] {
		t.Fatalf("seen strategies = %v, want mobile and desktop", seenStrategies)
	}

	results, err := backend.repo.GetLighthouse(ctx, projID, auditRec.ID, domain.LighthouseFilter{})
	if err != nil {
		t.Fatalf("GetLighthouse: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("stored lighthouse results = %d, want 2", len(results))
	}
	for _, r := range results {
		if r.PageID != pageIDs[0] {
			t.Fatalf("result PageID = %q, want %q", r.PageID, pageIDs[0])
		}
		if r.ErrorMessage != nil {
			t.Fatalf("unexpected ErrorMessage on %s: %q", r.Strategy, *r.ErrorMessage)
		}
		if r.PerformanceScore == nil || *r.PerformanceScore != 42 {
			t.Fatalf("PerformanceScore = %v, want 42", r.PerformanceScore)
		}
	}
}
