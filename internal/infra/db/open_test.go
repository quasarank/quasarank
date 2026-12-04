package db_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/backlinks"
	"github.com/quasarank/quasarank/internal/app/embeds"
	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/reports"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/db"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestOpen_DefaultsToSQLiteInDataDir(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dataDir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.DBProvider = ""
	cfg.SQLitePath = ""
	cfg.DatabaseURL = ""

	bundle, err := db.Open(ctx, cfg, 0)
	if err != nil {
		t.Fatalf("db.Open default SQLite failed: %v", err)
	}
	t.Cleanup(bundle.Close)

	if bundle.Provider != config.DBProviderSQLite {
		t.Fatalf("bundle.Provider = %q, want %q", bundle.Provider, config.DBProviderSQLite)
	}
	if bundle.Projects == nil || bundle.Claims == nil || bundle.Context == nil || bundle.Jobs == nil || bundle.Audits == nil || bundle.SpendLedger == nil || bundle.KeywordsRepo == nil || bundle.BacklinkSnapshots == nil || bundle.AIVisRepo == nil || bundle.GoogleConnections == nil || bundle.IndexNowKeys == nil || bundle.Ping == nil || bundle.Close == nil {
		t.Fatalf("bundle has nil field(s): %+v", bundle)
	}
	if err := bundle.Ping(ctx); err != nil {
		t.Fatalf("bundle.Ping failed: %v", err)
	}

	wantPath := filepath.Join(dataDir, config.DefaultSQLiteFilename)
	info, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("stat default sqlite db %s: %v", wantPath, err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("sqlite db mode = %04o, want 0600", perm)
		}
	}

	created, err := bundle.Projects.TryCreateDefault(ctx)
	if err != nil {
		t.Fatalf("Projects.TryCreateDefault: %v", err)
	}
	if created == nil {
		t.Fatal("expected TryCreateDefault to create Default project on fresh DB")
	}
	list, err := bundle.Projects.List(ctx, false)
	if err != nil {
		t.Fatalf("Projects.List: %v", err)
	}
	if len(list) != 1 || list[0].Name != "Default" || list[0].ID != *created {
		t.Fatalf("Projects.List = %+v, want single Default project %s", list, *created)
	}

	// Closing twice is safe and reopening reads persisted state.
	bundle.Close()
	bundle.Close()

	reopened, err := db.Open(ctx, cfg, 2)
	if err != nil {
		t.Fatalf("reopen SQLite with maxConnsCap=2 failed: %v", err)
	}
	defer reopened.Close()
	list2, err := reopened.Projects.List(ctx, false)
	if err != nil {
		t.Fatalf("reopened Projects.List: %v", err)
	}
	if len(list2) != 1 || list2[0].ID != list[0].ID {
		t.Fatalf("reopened Projects.List = %+v, want persisted project %s", list2, list[0].ID)
	}
}

func TestOpen_AutoSelectsPostgresFromDatabaseURL(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBProvider = ""
	cfg.DatabaseURL = dsn

	bundle, err := db.Open(ctx, cfg, 4)
	if err != nil {
		t.Fatalf("db.Open auto-selected Postgres failed: %v", err)
	}
	t.Cleanup(bundle.Close)

	if bundle.Provider != config.DBProviderPostgres {
		t.Fatalf("bundle.Provider = %q, want %q", bundle.Provider, config.DBProviderPostgres)
	}
	if bundle.Projects == nil || bundle.Claims == nil || bundle.Context == nil || bundle.Jobs == nil || bundle.Audits == nil || bundle.SpendLedger == nil || bundle.KeywordsRepo == nil || bundle.BacklinkSnapshots == nil || bundle.AIVisRepo == nil || bundle.GoogleConnections == nil || bundle.IndexNowKeys == nil || bundle.Ping == nil || bundle.Close == nil {
		t.Fatalf("bundle has nil field(s): %+v", bundle)
	}
	if err := bundle.Ping(ctx); err != nil {
		t.Fatalf("bundle.Ping failed: %v", err)
	}
}

func TestOpen_FailClosedOnUnreachablePostgresOrSymlinkSQLite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("unreachable postgres never echoes DSN password", func(t *testing.T) {
		const secretPass = "DB_OPEN_CANARY_PASS_774411"
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderPostgres
		cfg.DatabaseURL = "postgres://quasarank:" + secretPass + "@127.0.0.1:1/quasarank_test?connect_timeout=1"

		bundle, err := db.Open(ctx, cfg, 2)
		if err == nil {
			bundle.Close()
			t.Fatal("expected error for unreachable postgres, got nil")
		}
		if bundle != nil {
			t.Fatalf("expected nil bundle on error, got %+v", bundle)
		}
		if strings.Contains(err.Error(), secretPass) {
			t.Fatalf("db.Open error leaked DSN password: %v", err)
		}
	})

	t.Run("malformed postgres DSN never echoes password", func(t *testing.T) {
		const secretPass = "DB_OPEN_MALFORMED_CANARY_883322"
		for _, badDSN := range []string{
			"postgres://quasarank:" + secretPass + "@[invalid-host/quasarank_test",
			"host=127.0.0.1 port=1 user=quasarank password=" + secretPass + " dbname=quasarank_test",
		} {
			cfg := config.DefaultConfig()
			cfg.DataDir = t.TempDir()
			cfg.DBProvider = config.DBProviderPostgres
			cfg.DatabaseURL = badDSN

			bundle, err := db.Open(ctx, cfg, 2)
			if err == nil {
				bundle.Close()
				t.Fatalf("expected error for bad DSN, got nil")
			}
			if bundle != nil {
				t.Fatalf("expected nil bundle on error")
			}
			if strings.Contains(err.Error(), secretPass) {
				t.Fatalf("db.Open error leaked DSN password: %v", err)
			}
		}
	})

	t.Run("explicit postgres without database_url fails validation", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderPostgres
		cfg.DatabaseURL = ""

		bundle, err := db.Open(ctx, cfg, 0)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want domain.ErrValidation", err)
		}
		if bundle != nil {
			bundle.Close()
			t.Fatalf("expected nil bundle on error")
		}
	})

	t.Run("unknown db_provider fails validation", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = "mysql"

		bundle, err := db.Open(ctx, cfg, 0)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want domain.ErrValidation", err)
		}
		if bundle != nil {
			bundle.Close()
			t.Fatalf("expected nil bundle on error")
		}
	})

	t.Run("symlink sqlite path fails closed with validation error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "real.db")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(dir, "link.db")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("create symlink: %v", err)
		}

		cfg := config.DefaultConfig()
		cfg.DataDir = dir
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = link

		bundle, err := db.Open(ctx, cfg, 0)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("symlink sqlite err = %v, want domain.ErrValidation", err)
		}
		if bundle != nil {
			bundle.Close()
			t.Fatalf("expected nil bundle on symlink error")
		}
	})
}

func TestSanitizeDBError_QuotedLibpqPasswordsAndContextSentinels(t *testing.T) {
	t.Run("redacts single-quoted libpq password with spaces and escaped quotes", func(t *testing.T) {
		cases := []struct {
			name        string
			rawErr      string
			dsn         string
			forbidParts []string
			wantKeep    string
		}{
			{
				name:        "single quoted with spaces",
				rawErr:      `connect failed for host=127.0.0.1 password='my secret phrase' dbname=quasarank_test`,
				dsn:         `host=127.0.0.1 port=5432 password='my secret phrase' dbname=quasarank_test`,
				forbidParts: []string{"my", "secret", "phrase"},
				wantKeep:    "dbname=quasarank_test",
			},
			{
				name:        "single quoted with backslash-escaped quote",
				rawErr:      `parse error near password='it\'s top secret' dbname=quasarank_test`,
				dsn:         "",
				forbidParts: []string{"it", "top", "secret"},
				wantKeep:    "dbname=quasarank_test",
			},
			{
				name:        "single quoted with doubled single quote",
				rawErr:      `parse error near password='it''s top secret' dbname=quasarank_test`,
				dsn:         "",
				forbidParts: []string{"it", "top", "secret"},
				wantKeep:    "dbname=quasarank_test",
			},
			{
				name:        "double quoted with spaces and escaped quotes",
				rawErr:      `parse error near password="my \"top secret\" phrase" dbname=quasarank_test`,
				dsn:         "",
				forbidParts: []string{"top", "secret", "phrase"},
				wantKeep:    "dbname=quasarank_test",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := db.SanitizeDBErrorForTest(errors.New(tc.rawErr), tc.dsn)
				if got == nil {
					t.Fatal("expected non-nil error")
				}
				msg := got.Error()
				if !strings.Contains(msg, "password="+config.RedactedValue) {
					t.Fatalf("scrubbed error %q did not redact password field", msg)
				}
				for _, part := range tc.forbidParts {
					if strings.Contains(msg, part) {
						t.Fatalf("scrubbed error %q leaked password fragment %q", msg, part)
					}
				}
				if !strings.Contains(msg, tc.wantKeep) {
					t.Fatalf("scrubbed error %q dropped non-secret suffix %q", msg, tc.wantKeep)
				}
			})
		}
	})

	t.Run("preserves context and domain sentinels on scrubbed errors", func(t *testing.T) {
		const dsn = `host=127.0.0.1 password='my secret phrase' dbname=quasarank_test`

		canceledErr := fmt.Errorf("open database pool: host=127.0.0.1 password='my secret phrase': %w", context.Canceled)
		gotCanceled := db.SanitizeDBErrorForTest(canceledErr, dsn)
		if strings.Contains(gotCanceled.Error(), "secret") || strings.Contains(gotCanceled.Error(), "phrase") {
			t.Fatalf("scrubbed canceled error leaked password: %v", gotCanceled)
		}
		if !errors.Is(gotCanceled, context.Canceled) {
			t.Fatalf("errors.Is(gotCanceled, context.Canceled) = false, err=%v", gotCanceled)
		}

		deadlineErr := fmt.Errorf("migrate database: %w: host=127.0.0.1 password='my secret phrase': %w", domain.ErrDatabase, context.DeadlineExceeded)
		gotDeadline := db.SanitizeDBErrorForTest(deadlineErr, dsn)
		if strings.Contains(gotDeadline.Error(), "secret") || strings.Contains(gotDeadline.Error(), "phrase") {
			t.Fatalf("scrubbed deadline error leaked password: %v", gotDeadline)
		}
		if !errors.Is(gotDeadline, domain.ErrDatabase) {
			t.Fatalf("errors.Is(gotDeadline, domain.ErrDatabase) = false, err=%v", gotDeadline)
		}
		if !errors.Is(gotDeadline, context.DeadlineExceeded) {
			t.Fatalf("errors.Is(gotDeadline, context.DeadlineExceeded) = false, err=%v", gotDeadline)
		}

		validationCanceledErr := fmt.Errorf("%w: invalid password='my secret phrase': %w", domain.ErrValidation, context.Canceled)
		gotValCanceled := db.SanitizeDBErrorForTest(validationCanceledErr, dsn)
		if !errors.Is(gotValCanceled, domain.ErrValidation) || !errors.Is(gotValCanceled, context.Canceled) {
			t.Fatalf("expected both ErrValidation and context.Canceled preserved, got %v", gotValCanceled)
		}
	})
}

func TestOpen_WiresBacklinkSnapshots(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	assertRoundTrip := func(t *testing.T, bundle *db.Bundle) {
		t.Helper()
		if bundle.BacklinkSnapshots == nil {
			t.Fatal("bundle.BacklinkSnapshots is nil")
		}
		dom := "wired.example.com"
		proj, err := bundle.Projects.Create(ctx, projects.Project{
			Name:            "Bundle Backlinks " + bundle.Provider,
			Domain:          &dom,
			DefaultCountry:  projects.DefaultCountry,
			LocationCode:    projects.DefaultLocationCode,
			DefaultLanguage: projects.DefaultLanguage,
		})
		if err != nil {
			t.Fatalf("create project: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			_ = bundle.Projects.Delete(cleanCtx, proj.ID)
		})

		rank := 64
		inserted, err := bundle.BacklinkSnapshots.Insert(ctx, backlinks.BacklinkSnapshot{
			ProjectID: proj.ID,
			Domain:    dom,
			Rank:      &rank,
		})
		if err != nil {
			t.Fatalf("BacklinkSnapshots.Insert: %v", err)
		}
		got, err := bundle.BacklinkSnapshots.List(ctx, backlinks.SnapshotListFilter{
			ProjectID: proj.ID,
			Domain:    dom,
		})
		if err != nil {
			t.Fatalf("BacklinkSnapshots.List: %v", err)
		}
		if len(got) != 1 || got[0].ID != inserted.ID || got[0].Rank == nil || *got[0].Rank != rank {
			t.Fatalf("BacklinkSnapshots.List = %+v, want single snapshot %s with rank %d", got, inserted.ID, rank)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = testutil.NewTempSQLitePath(t)
		cfg.DatabaseURL = ""

		bundle, err := db.Open(ctx, cfg, 2)
		if err != nil {
			t.Fatalf("db.Open sqlite: %v", err)
		}
		t.Cleanup(bundle.Close)
		assertRoundTrip(t, bundle)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)

		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderPostgres
		cfg.DatabaseURL = dsn

		bundle, err := db.Open(ctx, cfg, 4)
		if err != nil {
			t.Fatalf("db.Open postgres: %v", err)
		}
		t.Cleanup(bundle.Close)
		assertRoundTrip(t, bundle)
	})
}

func TestOpen_WiresGA4ConnectionsToGoogleStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	assertShared := func(t *testing.T, bundle *db.Bundle) {
		t.Helper()
		if bundle.GA4Connections == nil {
			t.Fatal("bundle.GA4Connections is nil")
		}
		if any(bundle.GA4Connections) != any(bundle.GoogleConnections) {
			t.Fatalf("bundle.GA4Connections (%T) is not the GoogleConnections instance (%T)", bundle.GA4Connections, bundle.GoogleConnections)
		}
		dom := "ga4-wired.example.com"
		proj, err := bundle.Projects.Create(ctx, projects.Project{
			Name:            "Bundle GA4 " + bundle.Provider,
			Domain:          &dom,
			DefaultCountry:  projects.DefaultCountry,
			LocationCode:    projects.DefaultLocationCode,
			DefaultLanguage: projects.DefaultLanguage,
		})
		if err != nil {
			t.Fatalf("create project: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			_ = bundle.Projects.Delete(cleanCtx, proj.ID)
		})
		got, err := bundle.GA4Connections.GetProjectDomain(ctx, proj.ID)
		if err != nil {
			t.Fatalf("GA4Connections.GetProjectDomain: %v", err)
		}
		if got == nil || *got != dom {
			t.Fatalf("GA4Connections.GetProjectDomain = %v, want %s", got, dom)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = testutil.NewTempSQLitePath(t)
		cfg.DatabaseURL = ""

		bundle, err := db.Open(ctx, cfg, 2)
		if err != nil {
			t.Fatalf("db.Open sqlite: %v", err)
		}
		t.Cleanup(bundle.Close)
		assertShared(t, bundle)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)

		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderPostgres
		cfg.DatabaseURL = dsn

		bundle, err := db.Open(ctx, cfg, 4)
		if err != nil {
			t.Fatalf("db.Open postgres: %v", err)
		}
		t.Cleanup(bundle.Close)
		assertShared(t, bundle)
	})
}

func TestOpen_WiresReportRepositories(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	assertWired := func(t *testing.T, bundle *db.Bundle) {
		t.Helper()
		if bundle.Reports == nil || bundle.ReportTemplates == nil {
			t.Fatalf("bundle report repositories not wired: Reports=%v ReportTemplates=%v", bundle.Reports, bundle.ReportTemplates)
		}
		dom := "reports-wired.example.com"
		proj, err := bundle.Projects.Create(ctx, projects.Project{
			Name:            "Bundle Reports " + bundle.Provider,
			Domain:          &dom,
			DefaultCountry:  projects.DefaultCountry,
			LocationCode:    projects.DefaultLocationCode,
			DefaultLanguage: projects.DefaultLanguage,
		})
		if err != nil {
			t.Fatalf("create project: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			_ = bundle.Projects.Delete(cleanCtx, proj.ID)
		})

		templates, err := bundle.ReportTemplates.ListVisible(ctx, proj.ID)
		if err != nil || len(templates) != 3 {
			t.Fatalf("ReportTemplates.ListVisible = %d, %v; want the 3 built-ins", len(templates), err)
		}
		html := "<html><body>wired</body></html>"
		at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		meta, err := bundle.Reports.Insert(ctx, reports.ReportRecord{
			ReportMetadata: reports.ReportMetadata{
				ID:        uuid.New(),
				ProjectID: proj.ID,
				Title:     "Wired",
				SizeBytes: len(html),
				CreatedBy: reports.CreatedByUser,
				CreatedAt: at,
				UpdatedAt: at,
			},
			HTML: html,
		})
		if err != nil {
			t.Fatalf("Reports.Insert: %v", err)
		}
		listed, err := bundle.Reports.List(ctx, proj.ID, 10, 0)
		if err != nil || len(listed) != 1 || listed[0].ID != meta.ID {
			t.Fatalf("Reports.List = %+v, %v; want the inserted report", listed, err)
		}

		if bundle.Embeds == nil {
			t.Fatal("bundle embed repository not wired")
		}
		embedHash := strings.Repeat("ab", 32)
		emb, err := bundle.Embeds.Insert(ctx, embeds.Embed{
			ID: uuid.New(), ProjectID: proj.ID, WidgetType: embeds.WidgetRankOverview, Title: "Wired", CreatedAt: at,
		}, embedHash)
		if err != nil {
			t.Fatalf("Embeds.Insert: %v", err)
		}
		if got, err := bundle.Embeds.GetActiveByTokenHash(ctx, embedHash); err != nil || got.ID != emb.ID {
			t.Fatalf("Embeds.GetActiveByTokenHash = %+v, %v; want the inserted embed", got, err)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderSQLite
		cfg.SQLitePath = testutil.NewTempSQLitePath(t)
		cfg.DatabaseURL = ""

		bundle, err := db.Open(ctx, cfg, 2)
		if err != nil {
			t.Fatalf("db.Open sqlite: %v", err)
		}
		t.Cleanup(bundle.Close)
		assertWired(t, bundle)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)

		cfg := config.DefaultConfig()
		cfg.DataDir = t.TempDir()
		cfg.DBProvider = config.DBProviderPostgres
		cfg.DatabaseURL = dsn

		bundle, err := db.Open(ctx, cfg, 4)
		if err != nil {
			t.Fatalf("db.Open postgres: %v", err)
		}
		t.Cleanup(bundle.Close)
		assertWired(t, bundle)
	})
}
