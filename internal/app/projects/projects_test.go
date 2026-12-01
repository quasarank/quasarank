package projects_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func ptr[T any](v T) *T {
	return &v
}

type projectTestBackend struct {
	name           string
	repo           projects.Repository
	claims         projects.ClaimStore
	cleanProjects  func(ctx context.Context) error
	countActiveDB  func(ctx context.Context) (int, error)
	cleanClaim     func(ctx context.Context, claimKey string) error
	cleanProjectID func(ctx context.Context, id uuid.UUID) error
	readClaimState func(ctx context.Context, claimKey string) (uuid.UUID, time.Time, error)
	expireClaim    func(ctx context.Context, claimKey string) error
}

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	// Acquire the shared test DB advisory lock FIRST so LIFO t.Cleanup executes
	// row cleanups -> pool.Close() -> pg_advisory_unlock + lock conn close LAST.
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("postgres.MigrateUp failed: %v", err)
	}

	pool, err := postgres.OpenPool(ctx, dsn, 6)
	if err != nil {
		t.Fatalf("postgres.OpenPool failed: %v", err)
	}
	// Register pool.Close FIRST so LIFO executes row cleanups before closing pool.
	t.Cleanup(pool.Close)
	return pool
}

func openTestSQLite(t *testing.T) *sqlite.DB {
	t.Helper()
	dbPath := testutil.NewTempSQLitePath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite.MigrateUp failed: %v", err)
	}

	db, err := sqlite.OpenDB(ctx, dbPath, 6)
	if err != nil {
		t.Fatalf("sqlite.OpenDB failed: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func forEachBackend(t *testing.T, fn func(t *testing.T, name string, b projectTestBackend)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := openTestSQLite(t)
		b := projectTestBackend{
			name:   "sqlite",
			repo:   sqlite.NewProjectRepository(db),
			claims: sqlite.NewClaimStore(db),
			cleanProjects: func(ctx context.Context) error {
				_, err := db.WriteDB().ExecContext(ctx, `DELETE FROM projects`)
				return err
			},
			countActiveDB: func(ctx context.Context) (int, error) {
				var count int
				err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE archived_at IS NULL`).Scan(&count)
				return count, err
			},
			cleanClaim: func(ctx context.Context, claimKey string) error {
				_, err := db.WriteDB().ExecContext(ctx, `DELETE FROM data_refresh_claims WHERE claim_key = ?`, claimKey)
				return err
			},
			cleanProjectID: func(ctx context.Context, id uuid.UUID) error {
				_, err := db.WriteDB().ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id.String())
				return err
			},
			readClaimState: func(ctx context.Context, claimKey string) (uuid.UUID, time.Time, error) {
				var tokStr, nextStr string
				if err := db.ReadDB().QueryRowContext(
					ctx,
					`SELECT fence_token, next_attempt_at FROM data_refresh_claims WHERE claim_key = ?`,
					claimKey,
				).Scan(&tokStr, &nextStr); err != nil {
					return uuid.Nil, time.Time{}, err
				}
				tok, err := uuid.Parse(tokStr)
				if err != nil {
					return uuid.Nil, time.Time{}, err
				}
				nextAt, err := sqlite.ParseTime(nextStr)
				if err != nil {
					return uuid.Nil, time.Time{}, err
				}
				return tok, nextAt, nil
			},
			expireClaim: func(ctx context.Context, claimKey string) error {
				past := sqlite.FormatTime(time.Now().UTC().Add(-2 * time.Second))
				_, err := db.WriteDB().ExecContext(
					ctx,
					`UPDATE data_refresh_claims SET next_attempt_at = ? WHERE claim_key = ?`,
					past,
					claimKey,
				)
				return err
			},
		}
		fn(t, "sqlite", b)
	})

	t.Run("postgres", func(t *testing.T) {
		pool := openTestPool(t)
		b := projectTestBackend{
			name:   "postgres",
			repo:   postgres.NewProjectRepository(pool),
			claims: postgres.NewClaimStore(pool),
			cleanProjects: func(ctx context.Context) error {
				_, err := pool.Exec(ctx, `DELETE FROM public.projects`)
				return err
			},
			countActiveDB: func(ctx context.Context) (int, error) {
				var count int
				err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE archived_at IS NULL`).Scan(&count)
				return count, err
			},
			cleanClaim: func(ctx context.Context, claimKey string) error {
				_, err := pool.Exec(ctx, `DELETE FROM public.data_refresh_claims WHERE claim_key = $1`, claimKey)
				return err
			},
			cleanProjectID: func(ctx context.Context, id uuid.UUID) error {
				_, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, id)
				return err
			},
			readClaimState: func(ctx context.Context, claimKey string) (uuid.UUID, time.Time, error) {
				var tok uuid.UUID
				var nextAt time.Time
				err := pool.QueryRow(
					ctx,
					`SELECT fence_token, next_attempt_at FROM public.data_refresh_claims WHERE claim_key = $1`,
					claimKey,
				).Scan(&tok, &nextAt)
				return tok, nextAt, err
			},
			expireClaim: func(ctx context.Context, claimKey string) error {
				_, err := pool.Exec(
					ctx,
					`UPDATE public.data_refresh_claims SET next_attempt_at = NOW() - INTERVAL '1 second' WHERE claim_key = $1`,
					claimKey,
				)
				return err
			},
		}
		fn(t, "postgres", b)
	})
}

func TestNormalizeDomain(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{in: "  HTTPS://WWW.Example.COM./path?q=1 ", want: "example.com"},
		{in: "sub.example.co.uk", want: "sub.example.co.uk"},
		{in: "http://example.org:8080/a/b#c", want: "example.org"},
		{in: "WWW.ExampleSaaS.io", want: "examplesaas.io"},
		{in: "myblog.github.io", want: "myblog.github.io"},
	}
	for _, tc := range validCases {
		got, err := projects.NormalizeDomain(tc.in)
		if err != nil {
			t.Errorf("NormalizeDomain(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"127.0.0.1",
		"192.168.1.1",
		"[::1]",
		"http://[::1]/test",
		"localhost",
		"foo.localhost",
		"app.local",
		"svc.internal",
		"box.localdomain",
		"router.home.arpa",
		"example.por",
		"user:pass@example.com",
		"https://user:pass@example.com/path",
		"co.uk",
		"my_site.com",
		"exa mple.com",
		"ftp://example.com",
	}
	for _, raw := range invalidCases {
		got, err := projects.NormalizeDomain(raw)
		if !errors.Is(err, domain.ErrValidation) {
			t.Errorf("NormalizeDomain(%q) = (%q, %v), want domain.ErrValidation", raw, got, err)
		}
	}
}

func TestResolveMarket_ReviewFocusUKAndCaseSensitiveLanguages(t *testing.T) {
	markets := projects.AllMarkets()
	if len(markets) != 211 {
		t.Fatalf("len(AllMarkets()) = %d, want 211", len(markets))
	}

	// Empty input -> ("US", 2840, "en")
	country, loc, lang, err := projects.ResolveMarket(nil, nil, nil, nil)
	if err != nil || country != "US" || loc != 2840 || lang != "en" {
		t.Fatalf("ResolveMarket(empty) = (%q, %d, %q, %v), want (US, 2840, en, nil)", country, loc, lang, err)
	}

	// Review Focus #1: Country "UK" or "gb" or locationCode=2826 -> ("GB", 2826, "en")
	for _, tc := range []struct {
		name string
		c    *string
		l    *int
	}{
		{name: "country_UK", c: ptr("UK")},
		{name: "country_gb", c: ptr("gb")},
		{name: "location_2826", l: ptr(2826)},
		{name: "country_UK_and_2826", c: ptr("UK"), l: ptr(2826)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, code, lg, err := projects.ResolveMarket(tc.c, tc.l, nil, nil)
			if err != nil {
				t.Fatalf("ResolveMarket failed: %v", err)
			}
			if c != "GB" || code != 2826 || lg != "en" {
				t.Fatalf("got (%q, %d, %q), want (GB, 2826, en)", c, code, lg)
			}
		})
	}

	// Country "VN" -> ("VN", 2704, "vi")
	country, loc, lang, err = projects.ResolveMarket(ptr("VN"), nil, nil, nil)
	if err != nil || country != "VN" || loc != 2704 || lang != "vi" {
		t.Fatalf("ResolveMarket(VN) = (%q, %d, %q, %v), want (VN, 2704, vi, nil)", country, loc, lang, err)
	}

	// Country "HK" + language "zh-TW" -> ("HK", 2344, "zh-TW")
	country, loc, lang, err = projects.ResolveMarket(ptr("HK"), nil, ptr("zh-TW"), nil)
	if err != nil || country != "HK" || loc != 2344 || lang != "zh-TW" {
		t.Fatalf("ResolveMarket(HK, zh-TW) = (%q, %d, %q, %v), want (HK, 2344, zh-TW, nil)", country, loc, lang, err)
	}

	// Fallback behavior: changing country snaps language to new country's default; keeping country keeps custom language.
	hkFallback := &projects.MarketDefaults{Country: "HK", LocationCode: 2344, Language: "en"}
	country, loc, lang, err = projects.ResolveMarket(nil, nil, nil, hkFallback)
	if err != nil || country != "HK" || loc != 2344 || lang != "en" {
		t.Fatalf("ResolveMarket(fallback preserve) = (%q, %d, %q, %v), want (HK, 2344, en, nil)", country, loc, lang, err)
	}
	country, loc, lang, err = projects.ResolveMarket(ptr("DE"), nil, nil, hkFallback)
	if err != nil || country != "DE" || loc != 2276 || lang != "de" {
		t.Fatalf("ResolveMarket(fallback snap) = (%q, %d, %q, %v), want (DE, 2276, de, nil)", country, loc, lang, err)
	}

	// Invalid cases: mismatched pair, wrong-case zh-tw, en-US, english, unsupported lang on Labs country DE (2276)
	badCases := []struct {
		name string
		c    *string
		l    *int
		lang *string
	}{
		{name: "mismatch_DE_2840", c: ptr("DE"), l: ptr(2840)},
		{name: "wrong_case_zh-tw", c: ptr("HK"), lang: ptr("zh-tw")},
		{name: "unsupported_en-US", c: ptr("US"), lang: ptr("en-US")},
		{name: "unsupported_english", c: ptr("US"), lang: ptr("english")},
		{name: "vi_on_germany_2276", l: ptr(2276), lang: ptr("vi")},
		{name: "unknown_country", c: ptr("ZZ")},
		{name: "unknown_location", l: ptr(999999)},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c, code, lg, err := projects.ResolveMarket(tc.c, tc.l, tc.lang, nil)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("ResolveMarket(%s) = (%q, %d, %q, %v), want domain.ErrValidation", tc.name, c, code, lg, err)
			}
		})
	}
}

func TestProjectService_LifecycleAndConcurrentDefault(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b projectTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		// Ensure clean projects table before and after test.
		if err := b.cleanProjects(ctx); err != nil {
			t.Fatalf("clean projects: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			if err := b.cleanProjects(cleanCtx); err != nil {
				t.Errorf("cleanup projects: %v", err)
			}
		})

		svc := projects.NewService(b.repo)

		// Verify repository implements GuardedLifecycleRepository on both backends.
		if _, ok := b.repo.(projects.GuardedLifecycleRepository); !ok {
			t.Fatalf("backend %s repo does not implement projects.GuardedLifecycleRepository", b.name)
		}

		// 16 goroutines concurrently calling EnsureDefault on empty table -> exactly 1 active "Default" (Domain == nil) row.
		const workers = 16
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		listCh := make(chan []projects.Project, workers)

		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				items, err := svc.EnsureDefault(ctx)
				if err != nil {
					errCh <- err
					return
				}
				listCh <- items
			}()
		}
		close(startCh)
		wg.Wait()
		close(errCh)
		close(listCh)

		for err := range errCh {
			t.Fatalf("concurrent EnsureDefault error: %v", err)
		}

		var defaultID uuid.UUID
		for items := range listCh {
			if len(items) != 1 {
				t.Fatalf("concurrent EnsureDefault returned %d rows, want 1", len(items))
			}
			if items[0].Name != "Default" || items[0].Domain != nil {
				t.Fatalf("unexpected default project: %+v", items[0])
			}
			if defaultID == uuid.Nil {
				defaultID = items[0].ID
			} else if items[0].ID != defaultID {
				t.Fatalf("concurrent EnsureDefault observed divergent IDs %s vs %s", defaultID, items[0].ID)
			}
		}

		// Verify DB really has exactly 1 active row.
		dbCount, err := b.countActiveDB(ctx)
		if err != nil {
			t.Fatalf("count active projects: %v", err)
		}
		if dbCount != 1 {
			t.Fatalf("active project count in DB = %d, want 1", dbCount)
		}

		// Archive and Delete(force=false) on sole active project fail with domain.ErrConflict.
		if _, err := svc.Archive(ctx, defaultID); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Archive(sole active) err = %v, want domain.ErrConflict", err)
		}
		if err := svc.Delete(ctx, defaultID, false); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Delete(sole active, force=false) err = %v, want domain.ErrConflict", err)
		}

		// Create a second active project with UK country override and normalized domain.
		second, err := svc.Create(ctx, projects.CreateProjectInput{
			Name:           "Acme\x00 UK",
			BrandName:      ptr("Acme Brand"),
			Domain:         ptr("HTTPS://WWW.Acme.CO.UK./pricing"),
			DefaultCountry: ptr("UK"),
		})
		if err != nil {
			t.Fatalf("Create second project failed: %v", err)
		}
		if second.Name != "Acme UK" {
			t.Errorf("second.Name = %q, want %q", second.Name, "Acme UK")
		}
		if second.Domain == nil || *second.Domain != "acme.co.uk" {
			t.Errorf("second.Domain = %v, want acme.co.uk", second.Domain)
		}
		if second.DefaultCountry != "GB" || second.LocationCode != 2826 || second.DefaultLanguage != "en" {
			t.Errorf("second market = (%q, %d, %q), want (GB, 2826, en)", second.DefaultCountry, second.LocationCode, second.DefaultLanguage)
		}

		// Update second project (clear brand_name via OptionalString null, switch market to VN).
		updated, err := svc.Update(ctx, second.ID, projects.ProjectUpdate{
			BrandName:      projects.OptionalString{Set: true, Value: nil},
			DefaultCountry: ptr("VN"),
		})
		if err != nil {
			t.Fatalf("Update second project failed: %v", err)
		}
		if updated.BrandName != nil {
			t.Errorf("updated.BrandName = %v, want nil", updated.BrandName)
		}
		if updated.DefaultCountry != "VN" || updated.LocationCode != 2704 || updated.DefaultLanguage != "vi" {
			t.Errorf("updated market = (%q, %d, %q), want (VN, 2704, vi)", updated.DefaultCountry, updated.LocationCode, updated.DefaultLanguage)
		}

		// Empty update patch is a no-op returning the current active row.
		noOp, err := svc.Update(ctx, second.ID, projects.ProjectUpdate{})
		if err != nil || noOp.ID != second.ID || noOp.DefaultCountry != "VN" {
			t.Fatalf("empty Update = (%+v, %v), want unchanged second project", noOp, err)
		}

		// Now archiving the first project succeeds.
		archived, err := svc.Archive(ctx, defaultID)
		if err != nil {
			t.Fatalf("Archive first project failed: %v", err)
		}
		if archived.ArchivedAt == nil {
			t.Fatalf("expected non-nil ArchivedAt after Archive")
		}

		// List respects includeArchived flag.
		activeOnly, err := svc.List(ctx, false, false)
		if err != nil || len(activeOnly) != 1 || activeOnly[0].ID != second.ID {
			t.Fatalf("List(includeArchived=false) = (%+v, %v), want only second project", activeOnly, err)
		}
		allRows, err := svc.List(ctx, true, false)
		if err != nil || len(allRows) != 2 {
			t.Fatalf("List(includeArchived=true) = (%d rows, %v), want 2 rows", len(allRows), err)
		}

		// Get with includeArchived=false fails with ErrNotFound; includeArchived=true succeeds.
		if _, err := svc.Get(ctx, defaultID, false); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("Get(archived, includeArchived=false) err = %v, want domain.ErrNotFound", err)
		}
		if got, err := svc.Get(ctx, defaultID, true); err != nil || got.ID != defaultID {
			t.Fatalf("Get(archived, includeArchived=true) = (%+v, %v), want ID %s", got, err, defaultID)
		}

		// Restore default-singleton conflict: creating another active ("Default", domain=nil)
		// causes Restore(defaultID) to fail with domain.ErrConflict until the duplicate is removed.
		dupDefault, err := svc.Create(ctx, projects.CreateProjectInput{Name: "Default"})
		if err != nil {
			t.Fatalf("Create replacement Default while original is archived failed: %v", err)
		}
		if _, err := svc.Restore(ctx, defaultID); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Restore(archived Default) with active Default present err = %v, want domain.ErrConflict", err)
		}
		if err := svc.Delete(ctx, dupDefault.ID, false); err != nil {
			t.Fatalf("Delete duplicate Default failed: %v", err)
		}

		// Restore brings original Default back once conflict is cleared.
		restored, err := svc.Restore(ctx, defaultID)
		if err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		if restored.ArchivedAt != nil {
			t.Fatalf("expected nil ArchivedAt after Restore, got %v", restored.ArchivedAt)
		}

		// Concurrent archive of the only two remaining active projects must succeed for exactly 1
		// and fail with domain.ErrConflict for the other (active count never drops to 0).
		raceStart := make(chan struct{})
		var raceWG sync.WaitGroup
		raceResults := make(chan error, 2)
		for _, targetID := range []uuid.UUID{defaultID, second.ID} {
			raceWG.Add(1)
			go func(id uuid.UUID) {
				defer raceWG.Done()
				<-raceStart
				_, archErr := svc.Archive(ctx, id)
				raceResults <- archErr
			}(targetID)
		}
		close(raceStart)
		raceWG.Wait()
		close(raceResults)

		archOK, archConflict := 0, 0
		for rErr := range raceResults {
			switch {
			case rErr == nil:
				archOK++
			case errors.Is(rErr, domain.ErrConflict):
				archConflict++
			default:
				t.Fatalf("unexpected concurrent archive error: %v", rErr)
			}
		}
		if archOK != 1 || archConflict != 1 {
			t.Fatalf("concurrent archive of 2 projects: ok=%d conflict=%d, want 1 and 1", archOK, archConflict)
		}
		// Restore whichever one was archived so both are active again.
		for _, targetID := range []uuid.UUID{defaultID, second.ID} {
			if _, err := svc.Restore(ctx, targetID); err != nil {
				t.Fatalf("Restore(%s) after concurrent archive failed: %v", targetID, err)
			}
		}

		// Delete second project (force=false allowed since 2 active projects exist).
		if err := svc.Delete(ctx, second.ID, false); err != nil {
			t.Fatalf("Delete(second, force=false) failed: %v", err)
		}

		// Delete last remaining active project with force=true succeeds.
		if err := svc.Delete(ctx, defaultID, true); err != nil {
			t.Fatalf("Delete(last active, force=true) failed: %v", err)
		}
		remaining, err := svc.List(ctx, true, false)
		if err != nil {
			t.Fatalf("List after force delete failed: %v", err)
		}
		if len(remaining) != 0 {
			t.Fatalf("expected 0 remaining projects, got %d", len(remaining))
		}
	})
}

func TestRefreshClaimStore_ConcurrentFencing(t *testing.T) {
	forEachBackend(t, func(t *testing.T, _ string, b projectTestBackend) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		claimKey := "gsc:proj1-" + uuid.NewString()
		svc := projects.NewService(b.repo)
		proj, err := svc.Create(ctx, projects.CreateProjectInput{
			Name:   "Claim Test Project",
			Domain: ptr("claimtest.example.com"),
		})
		if err != nil {
			t.Fatalf("create project for claim test: %v", err)
		}
		t.Cleanup(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanCancel()
			if err := b.cleanClaim(cleanCtx, claimKey); err != nil {
				t.Errorf("cleanup claim %s: %v", claimKey, err)
			}
			if err := b.cleanProjectID(cleanCtx, proj.ID); err != nil {
				t.Errorf("cleanup project %s: %v", proj.ID, err)
			}
		})

		store := b.claims
		if projects.DefaultClaimLease != 180*time.Second {
			t.Fatalf("DefaultClaimLease = %v, want 180s", projects.DefaultClaimLease)
		}

		// Invalid claim key rejected with ErrValidation.
		if _, _, err := store.Claim(ctx, "   \x00  ", &proj.ID, 5*time.Second); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Claim(blank key) err = %v, want domain.ErrValidation", err)
		}

		// 16 goroutines call Claim simultaneously -> exactly 1 wins.
		const workers = 16
		startCh := make(chan struct{})
		type claimResult struct {
			token    uuid.UUID
			acquired bool
			err      error
		}
		resCh := make(chan claimResult, workers)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				tok, ok, err := store.Claim(ctx, claimKey, &proj.ID, 5*time.Second)
				resCh <- claimResult{token: tok, acquired: ok, err: err}
			}()
		}
		close(startCh)
		wg.Wait()
		close(resCh)

		winners := 0
		var winnerToken uuid.UUID
		for res := range resCh {
			if res.err != nil {
				t.Fatalf("Claim returned error: %v", res.err)
			}
			if res.acquired {
				winners++
				winnerToken = res.token
			}
		}
		if winners != 1 || winnerToken == uuid.Nil {
			t.Fatalf("winners = %d (token=%s), want 1 with non-nil token", winners, winnerToken)
		}

		// Stale random token calling Finish or Release is a no-op.
		_, beforeNext, err := b.readClaimState(ctx, claimKey)
		if err != nil {
			t.Fatalf("query next_attempt_at: %v", err)
		}
		staleToken := uuid.New()
		if err := store.Finish(ctx, claimKey, staleToken, 1*time.Hour); err != nil {
			t.Fatalf("stale Finish returned error: %v", err)
		}
		if err := store.Release(ctx, claimKey, staleToken); err != nil {
			t.Fatalf("stale Release returned error: %v", err)
		}
		afterStaleToken, afterStaleNext, err := b.readClaimState(ctx, claimKey)
		if err != nil {
			t.Fatalf("claim row unexpectedly missing after stale Release: %v", err)
		}
		if afterStaleToken != winnerToken || !afterStaleNext.Equal(beforeNext) {
			t.Fatalf("stale Finish/Release mutated claim: token=%s (want %s) next=%v (want %v)", afterStaleToken, winnerToken, afterStaleNext, beforeNext)
		}

		// Expire the claim -> new caller acquires with fresh fence_token.
		if err := b.expireClaim(ctx, claimKey); err != nil {
			t.Fatalf("expire claim: %v", err)
		}
		newToken, acquired, err := store.Claim(ctx, claimKey, &proj.ID, 5*time.Second)
		if err != nil {
			t.Fatalf("re-acquire expired claim failed: %v", err)
		}
		if !acquired || newToken == uuid.Nil || newToken == winnerToken {
			t.Fatalf("re-acquire = (acquired=%v, token=%s, old=%s), want acquired=true with fresh token", acquired, newToken, winnerToken)
		}

		// Valid owner Finish updates cooldown, and valid owner Release deletes the lock so it can be acquired immediately.
		if err := store.Finish(ctx, claimKey, newToken, 10*time.Minute); err != nil {
			t.Fatalf("owner Finish failed: %v", err)
		}
		if _, acq, err := store.Claim(ctx, claimKey, &proj.ID, 5*time.Second); err != nil || acq {
			t.Fatalf("Claim during cooldown = (acquired=%v, err=%v), want false, nil", acq, err)
		}
		if err := store.Release(ctx, claimKey, newToken); err != nil {
			t.Fatalf("owner Release failed: %v", err)
		}
		if tok3, acq, err := store.Claim(ctx, claimKey, &proj.ID, 5*time.Second); err != nil || !acq || tok3 == uuid.Nil {
			t.Fatalf("Claim after Release = (token=%s, acquired=%v, err=%v), want acquired=true", tok3, acq, err)
		}
	})
}
