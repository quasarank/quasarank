package postgres_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/app/ga4"
	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

var indexNowKeyPatternPG = regexp.MustCompile(`^[0-9a-f]{32}$`)

func openGoogleTestPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 10)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func insertGoogleTestProjectPG(t *testing.T, ctx context.Context, pool *pgxpool.Pool, dom string, archived bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var archivedAt any
	if archived {
		archivedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain, archived_at)
		VALUES ($1, $2, $3, $4)
	`, id, "Loop3 "+id.String()[:8], dom, archivedAt); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, id)
	})
	return id
}

func pgTableExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = $1
		)
	`, table).Scan(&exists); err != nil {
		t.Fatalf("check table %s: %v", table, err)
	}
	return exists
}

func pgColumnExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, column string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2
		)
	`, table, column).Scan(&exists); err != nil {
		t.Fatalf("check column %s.%s: %v", table, column, err)
	}
	return exists
}

func pgSchemaVersion(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var v int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&v); err != nil {
		t.Fatalf("query schema_version: %v", err)
	}
	return v
}

func TestMigration00008_UpDownUp_AndSchemaVersionFreeze(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	dsn := testutil.LoadTestDatabaseURL(t)
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	newTables := []string{"gsc_connections", "ga4_connections"}
	for _, tbl := range newTables {
		if !pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to exist after MigrateUp", tbl)
		}
	}
	if !pgColumnExists(t, ctx, pool, "projects", "indexnow_key") {
		t.Fatal("expected public.projects.indexnow_key to exist after MigrateUp")
	}
	if got := pgSchemaVersion(t, ctx, pool); got != 2 {
		t.Fatalf("schema_version before down = %d, want 2", got)
	}

	projID := insertGoogleTestProjectPG(t, ctx, pool, "example.com", false)
	if _, err := pool.Exec(ctx, `UPDATE public.projects SET indexnow_key = $2 WHERE id = $1`, projID, strings.Repeat("a", 32)); err != nil {
		t.Fatalf("set indexnow_key: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.saved_keywords (id, project_id, keyword)
		VALUES ($1, $2, 'b2b saas seo')
	`, uuid.New(), projID); err != nil {
		t.Fatalf("insert saved keyword: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.gsc_connections (id, project_id, google_account_id, access_token_enc, refresh_token_enc, token_expires_at, granted_scopes)
		VALUES ($1, $2, 'acct-mig', 'enc:v1:A', 'enc:v1:R', NOW(), 'openid')
	`, uuid.New(), projID); err != nil {
		t.Fatalf("insert gsc connection: %v", err)
	}

	var prevVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(version_id), 0)
		FROM public.goose_db_version
		WHERE version_id < 8 AND is_applied = true
	`).Scan(&prevVersion); err != nil {
		t.Fatalf("query prevVersion: %v", err)
	}
	if prevVersion != 7 {
		t.Fatalf("prevVersion = %d, want 7", prevVersion)
	}

	if err := postgres.MigrateDownTo(ctx, dsn, prevVersion); err != nil {
		t.Fatalf("MigrateDownTo(%d) failed: %v", prevVersion, err)
	}
	for _, tbl := range newTables {
		if pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to be dropped after MigrateDownTo(%d)", tbl, prevVersion)
		}
	}
	if pgColumnExists(t, ctx, pool, "projects", "indexnow_key") {
		t.Fatal("expected public.projects.indexnow_key to be dropped after down")
	}
	var projCount, kwCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.projects WHERE id = $1`, projID).Scan(&projCount); err != nil {
		t.Fatalf("count project after down: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.saved_keywords WHERE project_id = $1`, projID).Scan(&kwCount); err != nil {
		t.Fatalf("count saved keywords after down: %v", err)
	}
	if projCount != 1 || kwCount != 1 {
		t.Fatalf("after down project=%d saved_keywords=%d, want 1 and 1", projCount, kwCount)
	}
	if got := pgSchemaVersion(t, ctx, pool); got != 2 {
		t.Fatalf("schema_version after down = %d, want 2", got)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}
	for _, tbl := range newTables {
		if !pgTableExists(t, ctx, pool, tbl) {
			t.Fatalf("expected public.%s to exist after re-up", tbl)
		}
	}
	if !pgColumnExists(t, ctx, pool, "projects", "indexnow_key") {
		t.Fatal("expected public.projects.indexnow_key to exist after re-up")
	}
	if got := pgSchemaVersion(t, ctx, pool); got != 2 {
		t.Fatalf("schema_version after re-up = %d, want 2", got)
	}
	var v8Applied int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 8 AND is_applied = true`).Scan(&v8Applied); err != nil {
		t.Fatalf("query goose_db_version for v8: %v", err)
	}
	if v8Applied != 1 {
		t.Fatalf("goose_db_version applied count for version 8 = %d, want 1", v8Applied)
	}
}

func TestGoogleRepo_UpsertSemanticsAndCascade(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	store := postgres.NewGoogleConnectionStore(pool)
	pid := insertGoogleTestProjectPG(t, ctx, pool, "example.com", false)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	expires := now.Add(time.Hour)

	// Missing rows return ErrNotFound.
	if _, err := store.GetConnection(ctx, google.ProviderGSC, pid); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetConnection(missing) err = %v, want ErrNotFound", err)
	}
	if err := store.UpdateTokens(ctx, google.ProviderGSC, pid, google.TokenUpdate{AccessTokenEnc: "enc:v1:X", TokenExpiresAt: expires, Now: now}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpdateTokens(missing) err = %v, want ErrNotFound", err)
	}
	if err := store.UpdateAuthStatus(ctx, google.ProviderGA4, pid, google.AuthStatusActive, nil, now); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpdateAuthStatus(missing) err = %v, want ErrNotFound", err)
	}
	if _, err := store.BindGSCSite(ctx, pid, "sc-domain:example.com", "siteOwner", now); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("BindGSCSite(missing) err = %v, want ErrNotFound", err)
	}
	if _, err := store.BindGA4Property(ctx, pid, google.GA4PropertyBinding{PropertyID: "properties/1", DisplayName: "A", TimeZone: "UTC", CurrencyCode: "USD", Now: now}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("BindGA4Property(missing) err = %v, want ErrNotFound", err)
	}
	if err := store.DeleteConnection(ctx, google.ProviderGSC, pid); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeleteConnection(missing) err = %v, want ErrNotFound", err)
	}
	if _, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: uuid.New(), Provider: google.ProviderGSC, GoogleAccountID: "acct-a",
		AccessTokenEnc: "enc:v1:A", RefreshTokenEnc: "enc:v1:R", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpsertConnection(unknown project) err = %v, want ErrNotFound", err)
	}

	// Unknown providers are rejected before any SQL.
	for _, provider := range []string{google.ProviderBoth, "gsc_connections", ""} {
		if _, err := store.GetConnection(ctx, provider, pid); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("GetConnection(%q) err = %v, want ErrValidation", provider, err)
		}
	}

	email := "owner@example.com"
	first, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGSC, GoogleAccountID: "acct-a",
		AccountEmail: &email, AccessTokenEnc: "enc:v1:A1", RefreshTokenEnc: "enc:v1:R1",
		TokenExpiresAt: expires, GrantedScopes: "openid email profile webmasters.readonly", Now: now,
	})
	if err != nil {
		t.Fatalf("UpsertConnection(acct-a) failed: %v", err)
	}
	if first.Provider != google.ProviderGSC || first.AuthStatus != google.AuthStatusActive || first.RefreshTokenEnc != "enc:v1:R1" {
		t.Fatalf("first upsert = %+v", first)
	}
	if !first.TokenExpiresAt.Equal(expires) {
		t.Fatalf("TokenExpiresAt = %v, want %v", first.TokenExpiresAt, expires)
	}

	if _, err := store.BindGSCSite(ctx, pid, "   ", "siteOwner", now); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("BindGSCSite(blank) err = %v, want ErrValidation", err)
	}
	bound, err := store.BindGSCSite(ctx, pid, "sc-domain:example.com", "siteOwner", now)
	if err != nil {
		t.Fatalf("BindGSCSite failed: %v", err)
	}
	if bound.SiteURL == nil || *bound.SiteURL != "sc-domain:example.com" || bound.PermissionLevel == nil || *bound.PermissionLevel != "siteOwner" {
		t.Fatalf("BindGSCSite = %+v", bound)
	}
	if err := store.UpdateAuthStatus(ctx, google.ProviderGSC, pid, google.AuthStatusRequiresReconnect, strPtr("invalid_grant"), now); err != nil {
		t.Fatalf("UpdateAuthStatus failed: %v", err)
	}
	if err := store.UpdateAuthStatus(ctx, google.ProviderGSC, pid, "bogus", nil, now); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("UpdateAuthStatus(bogus) err = %v, want ErrValidation", err)
	}

	// Same-account reconnect without refresh token keeps R1, binding and email; resets status.
	same, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGSC, GoogleAccountID: "acct-a",
		AccessTokenEnc: "enc:v1:A2", RefreshTokenEnc: "", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	})
	if err != nil {
		t.Fatalf("UpsertConnection(acct-a again) failed: %v", err)
	}
	if same.ID != first.ID {
		t.Fatalf("same-account upsert changed id %s -> %s", first.ID, same.ID)
	}
	if same.RefreshTokenEnc != "enc:v1:R1" || same.AccessTokenEnc != "enc:v1:A2" {
		t.Fatalf("same-account tokens = (%q, %q), want (enc:v1:A2, enc:v1:R1)", same.AccessTokenEnc, same.RefreshTokenEnc)
	}
	if same.SiteURL == nil || *same.SiteURL != "sc-domain:example.com" || same.PermissionLevel == nil || *same.PermissionLevel != "siteOwner" {
		t.Fatalf("same-account binding lost: %+v", same)
	}
	if same.AccountEmail == nil || *same.AccountEmail != email {
		t.Fatalf("same-account email = %v, want %s", same.AccountEmail, email)
	}
	if same.AuthStatus != google.AuthStatusActive || same.LastErrorCode != nil {
		t.Fatalf("same-account status = %q / %v, want active / nil", same.AuthStatus, same.LastErrorCode)
	}

	// Account switch with a new refresh token clears the site binding.
	switched, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGSC, GoogleAccountID: "acct-b",
		AccessTokenEnc: "enc:v1:B1", RefreshTokenEnc: "enc:v1:R2", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	})
	if err != nil {
		t.Fatalf("UpsertConnection(acct-b) failed: %v", err)
	}
	if switched.GoogleAccountID != "acct-b" || switched.RefreshTokenEnc != "enc:v1:R2" {
		t.Fatalf("acct-b upsert = %+v", switched)
	}
	if switched.SiteURL != nil || switched.PermissionLevel != nil {
		t.Fatalf("acct-b kept binding: site=%v perm=%v", switched.SiteURL, switched.PermissionLevel)
	}
	if switched.AccountEmail != nil {
		t.Fatalf("acct-b inherited email %q from acct-a", *switched.AccountEmail)
	}

	// Account switch without a refresh token stores "" and never R2.
	acctC, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGSC, GoogleAccountID: "acct-c",
		AccessTokenEnc: "enc:v1:C1", RefreshTokenEnc: "", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	})
	if err != nil {
		t.Fatalf("UpsertConnection(acct-c) failed: %v", err)
	}
	if acctC.RefreshTokenEnc != "" {
		t.Fatalf("acct-c refresh token = %q, want empty", acctC.RefreshTokenEnc)
	}

	// GA4: bind, CHECK enforcement and cross-table account lookup.
	if _, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGA4, GoogleAccountID: "acct-ga4-only",
		AccessTokenEnc: "enc:v1:G1", RefreshTokenEnc: "enc:v1:GR1", TokenExpiresAt: expires, GrantedScopes: "openid analytics.readonly", Now: now,
	}); err != nil {
		t.Fatalf("UpsertConnection(ga4) failed: %v", err)
	}
	if _, err := store.BindGA4Property(ctx, pid, google.GA4PropertyBinding{PropertyID: "props/1", DisplayName: "A", TimeZone: "UTC", CurrencyCode: "USD", Now: now}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("BindGA4Property(bad id) err = %v, want ErrValidation", err)
	}
	ga4Bound, err := store.BindGA4Property(ctx, pid, google.GA4PropertyBinding{
		PropertyID: "properties/123456", DisplayName: "Acme Analytics", TimeZone: "Europe/Berlin", CurrencyCode: "EUR", Now: now,
	})
	if err != nil {
		t.Fatalf("BindGA4Property failed: %v", err)
	}
	if ga4Bound.Provider != google.ProviderGA4 || ga4Bound.PropertyID == nil || *ga4Bound.PropertyID != "properties/123456" ||
		ga4Bound.PropertyDisplayName == nil || *ga4Bound.PropertyDisplayName != "Acme Analytics" ||
		ga4Bound.PropertyTimeZone == nil || *ga4Bound.PropertyTimeZone != "Europe/Berlin" ||
		ga4Bound.PropertyCurrencyCode == nil || *ga4Bound.PropertyCurrencyCode != "EUR" || ga4Bound.SiteURL != nil {
		t.Fatalf("BindGA4Property = %+v", ga4Bound)
	}
	_, rawErr := pool.Exec(ctx, `UPDATE public.ga4_connections SET property_display_name = NULL WHERE project_id = $1`, pid)
	var pgErr *pgconn.PgError
	if !errors.As(rawErr, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("raw ga4 UPDATE err = %v, want SQLSTATE 23514", rawErr)
	}

	for account, want := range map[string]bool{"acct-ga4-only": true, "acct-c": true, "acct-a": false, "acct-b": false} {
		got, err := store.HasAnyConnectionForAccount(ctx, account)
		if err != nil {
			t.Fatalf("HasAnyConnectionForAccount(%s) failed: %v", account, err)
		}
		if got != want {
			t.Fatalf("HasAnyConnectionForAccount(%s) = %v, want %v", account, got, want)
		}
	}

	ga4Switched, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGA4, GoogleAccountID: "acct-ga4-other",
		AccessTokenEnc: "enc:v1:G2", RefreshTokenEnc: "enc:v1:GR2", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	})
	if err != nil {
		t.Fatalf("UpsertConnection(ga4 switch) failed: %v", err)
	}
	if ga4Switched.PropertyID != nil || ga4Switched.PropertyDisplayName != nil || ga4Switched.PropertyTimeZone != nil || ga4Switched.PropertyCurrencyCode != nil {
		t.Fatalf("ga4 account switch kept property binding: %+v", ga4Switched)
	}

	// DeleteConnection on a second project.
	pid2 := insertGoogleTestProjectPG(t, ctx, pool, "example.org", false)
	if _, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid2, Provider: google.ProviderGSC, GoogleAccountID: "acct-d",
		AccessTokenEnc: "enc:v1:D1", RefreshTokenEnc: "enc:v1:DR1", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	}); err != nil {
		t.Fatalf("UpsertConnection(pid2) failed: %v", err)
	}
	if err := store.DeleteConnection(ctx, google.ProviderGSC, pid2); err != nil {
		t.Fatalf("DeleteConnection(pid2) failed: %v", err)
	}
	if _, err := store.GetConnection(ctx, google.ProviderGSC, pid2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetConnection(after delete) err = %v, want ErrNotFound", err)
	}

	// Deleting the project cascades to both connection tables.
	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, pid); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	for _, tbl := range []string{"gsc_connections", "ga4_connections"} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.`+tbl+` WHERE project_id = $1`, pid).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if n != 0 {
			t.Fatalf("%s rows after project delete = %d, want 0", tbl, n)
		}
	}
}

func TestGoogleRepo_MonotonicUpdatedAtOnRebind(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	store := postgres.NewGoogleConnectionStore(pool)
	pid := insertGoogleTestProjectPG(t, ctx, pool, "example.com", false)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	expires := now.Add(time.Hour)

	created, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGSC, GoogleAccountID: "acct-a",
		AccessTokenEnc: "enc:v1:A1", RefreshTokenEnc: "enc:v1:R1", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	})
	if err != nil {
		t.Fatalf("UpsertConnection failed: %v", err)
	}
	b1, err := store.BindGSCSite(ctx, pid, "sc-domain:example.com", "siteOwner", now)
	if err != nil {
		t.Fatalf("BindGSCSite(1) failed: %v", err)
	}
	b2, err := store.BindGSCSite(ctx, pid, "https://example.com/", "siteFullUser", now)
	if err != nil {
		t.Fatalf("BindGSCSite(2) failed: %v", err)
	}
	if !b1.UpdatedAt.After(created.UpdatedAt) || !b2.UpdatedAt.After(b1.UpdatedAt) {
		t.Fatalf("updated_at not strictly increasing: created=%v b1=%v b2=%v", created.UpdatedAt, b1.UpdatedAt, b2.UpdatedAt)
	}

	if err := store.UpdateTokens(ctx, google.ProviderGSC, pid, google.TokenUpdate{
		AccessTokenEnc: "enc:v1:A9", RefreshTokenEnc: "", TokenExpiresAt: expires.Add(time.Hour), Now: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("UpdateTokens failed: %v", err)
	}
	afterTokens, err := store.GetConnection(ctx, google.ProviderGSC, pid)
	if err != nil {
		t.Fatalf("GetConnection failed: %v", err)
	}
	if !afterTokens.UpdatedAt.Equal(b2.UpdatedAt) {
		t.Fatalf("UpdateTokens moved updated_at %v -> %v", b2.UpdatedAt, afterTokens.UpdatedAt)
	}
	if afterTokens.AccessTokenEnc != "enc:v1:A9" || afterTokens.RefreshTokenEnc != "enc:v1:R1" || !afterTokens.TokenExpiresAt.Equal(expires.Add(time.Hour)) {
		t.Fatalf("UpdateTokens result = %+v", afterTokens)
	}

	if err := store.UpdateAuthStatus(ctx, google.ProviderGSC, pid, google.AuthStatusAPIDisabled, strPtr("SERVICE_DISABLED"), now.Add(3*time.Hour)); err != nil {
		t.Fatalf("UpdateAuthStatus failed: %v", err)
	}
	afterStatus, err := store.GetConnection(ctx, google.ProviderGSC, pid)
	if err != nil {
		t.Fatalf("GetConnection failed: %v", err)
	}
	if !afterStatus.UpdatedAt.Equal(b2.UpdatedAt) {
		t.Fatalf("UpdateAuthStatus moved updated_at %v -> %v", b2.UpdatedAt, afterStatus.UpdatedAt)
	}
	if afterStatus.AuthStatus != google.AuthStatusAPIDisabled || afterStatus.LastErrorCode == nil || *afterStatus.LastErrorCode != "SERVICE_DISABLED" {
		t.Fatalf("UpdateAuthStatus result = %+v", afterStatus)
	}

	if err := store.UpdateTokens(ctx, google.ProviderGSC, pid, google.TokenUpdate{
		AccessTokenEnc: "enc:v1:A10", RefreshTokenEnc: "enc:v1:R5", TokenExpiresAt: expires, Now: now,
	}); err != nil {
		t.Fatalf("UpdateTokens(2) failed: %v", err)
	}
	recovered, err := store.GetConnection(ctx, google.ProviderGSC, pid)
	if err != nil {
		t.Fatalf("GetConnection failed: %v", err)
	}
	if recovered.AuthStatus != google.AuthStatusActive || recovered.LastErrorCode != nil || recovered.RefreshTokenEnc != "enc:v1:R5" {
		t.Fatalf("UpdateTokens(2) result = %+v", recovered)
	}

	// GA4 property rebinds follow the same monotonic rule.
	if _, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGA4, GoogleAccountID: "acct-a",
		AccessTokenEnc: "enc:v1:G1", RefreshTokenEnc: "enc:v1:GR1", TokenExpiresAt: expires, GrantedScopes: "openid", Now: now,
	}); err != nil {
		t.Fatalf("UpsertConnection(ga4) failed: %v", err)
	}
	binding := google.GA4PropertyBinding{PropertyID: "properties/1", DisplayName: "One", TimeZone: "UTC", CurrencyCode: "USD", Now: now}
	g1, err := store.BindGA4Property(ctx, pid, binding)
	if err != nil {
		t.Fatalf("BindGA4Property(1) failed: %v", err)
	}
	binding.PropertyID = "properties/2"
	g2, err := store.BindGA4Property(ctx, pid, binding)
	if err != nil {
		t.Fatalf("BindGA4Property(2) failed: %v", err)
	}
	if !g2.UpdatedAt.After(g1.UpdatedAt) {
		t.Fatalf("ga4 updated_at not strictly increasing: %v then %v", g1.UpdatedAt, g2.UpdatedAt)
	}
}

func TestIndexNowKeyStore_EnsureKeyRace(t *testing.T) {
	ctx, pool := openGoogleTestPool(t)
	store := postgres.NewIndexNowKeyStore(pool)
	pid := insertGoogleTestProjectPG(t, ctx, pool, "example.com", false)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	initial, err := store.GetProjectKey(ctx, pid)
	if err != nil {
		t.Fatalf("GetProjectKey failed: %v", err)
	}
	if initial.Domain != "example.com" || initial.Key != "" {
		t.Fatalf("GetProjectKey = %+v, want {example.com, \"\"}", initial)
	}

	if _, _, err := store.EnsureKey(ctx, pid, strings.Repeat("A", 32), now); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("EnsureKey(uppercase) err = %v, want ErrValidation", err)
	}
	if _, _, err := store.EnsureKey(ctx, pid, "abc", now); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("EnsureKey(short) err = %v, want ErrValidation", err)
	}

	const workers = 10
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		keys    = map[string]int{}
		errs    []error
	)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			candidate := strings.Repeat(string("0123456789abcdef"[i]), 32)
			got, wasCreated, err := store.EnsureKey(ctx, pid, candidate, now)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			if wasCreated {
				created++
			}
			if got.Domain != "example.com" {
				errs = append(errs, errors.New("unexpected domain "+got.Domain))
			}
			keys[got.Key]++
		}(i)
	}
	wg.Wait()
	if len(errs) != 0 {
		t.Fatalf("EnsureKey errors: %v", errs)
	}
	if created != 1 {
		t.Fatalf("created count = %d, want 1", created)
	}
	if len(keys) != 1 {
		t.Fatalf("distinct keys = %v, want exactly one", keys)
	}
	var winner string
	for k := range keys {
		winner = k
	}
	if !indexNowKeyPatternPG.MatchString(winner) {
		t.Fatalf("key %q does not match ^[0-9a-f]{32}$", winner)
	}
	after, err := store.GetProjectKey(ctx, pid)
	if err != nil {
		t.Fatalf("GetProjectKey(after) failed: %v", err)
	}
	if after.Key != winner {
		t.Fatalf("GetProjectKey(after).Key = %q, want %q", after.Key, winner)
	}
	again, wasCreated, err := store.EnsureKey(ctx, pid, strings.Repeat("f", 32), now)
	if err != nil || wasCreated || again.Key != winner {
		t.Fatalf("EnsureKey(again) = (%+v, %v, %v), want existing key, created=false", again, wasCreated, err)
	}

	archived := insertGoogleTestProjectPG(t, ctx, pool, "example.net", true)
	if _, _, err := store.EnsureKey(ctx, archived, strings.Repeat("1", 32), now); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("EnsureKey(archived) err = %v, want ErrNotFound", err)
	}
	if _, err := store.GetProjectKey(ctx, archived); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetProjectKey(archived) err = %v, want ErrNotFound", err)
	}
	if _, _, err := store.EnsureKey(ctx, uuid.New(), strings.Repeat("2", 32), now); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("EnsureKey(missing) err = %v, want ErrNotFound", err)
	}
}

// TestGoogleConnectionStore_SatisfiesGA4Port pins the ga4.ConnectionRepository port on
// the W10 Google connection store (A20-1, R20-F1, R20-F2).
func TestGoogleConnectionStore_SatisfiesGA4Port(t *testing.T) {
	var _ ga4.ConnectionRepository = (*postgres.GoogleConnectionStore)(nil)

	ctx, pool := openGoogleTestPool(t)
	store := postgres.NewGoogleConnectionStore(pool)
	var repo ga4.ConnectionRepository = store
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("bind round trip", func(t *testing.T) {
		pid := insertGoogleTestProjectPG(t, ctx, pool, "acme.io", false)
		created, err := store.UpsertConnection(ctx, google.UpsertConnectionInput{
			ID: uuid.New(), ProjectID: pid, Provider: google.ProviderGA4, GoogleAccountID: "acct-ga4",
			AccessTokenEnc: "enc:v1:A1", RefreshTokenEnc: "enc:v1:R1", TokenExpiresAt: now.Add(time.Hour),
			GrantedScopes: "openid", Now: now,
		})
		if err != nil {
			t.Fatalf("UpsertConnection failed: %v", err)
		}

		unbound, err := repo.GetConnection(ctx, google.ProviderGA4, pid)
		if err != nil {
			t.Fatalf("GetConnection(unbound) failed: %v", err)
		}
		if unbound.PropertyID != nil || !unbound.UpdatedAt.Equal(created.UpdatedAt) {
			t.Fatalf("unbound = property %v updated_at %v, want nil and %v", unbound.PropertyID, unbound.UpdatedAt, created.UpdatedAt)
		}

		bound, err := repo.BindGA4Property(ctx, pid, google.GA4PropertyBinding{
			PropertyID: "properties/123456", DisplayName: "Acme Prod",
			TimeZone: "America/New_York", CurrencyCode: "USD", Now: now,
		})
		if err != nil {
			t.Fatalf("BindGA4Property failed: %v", err)
		}
		if !bound.UpdatedAt.After(created.UpdatedAt) {
			t.Fatalf("bind updated_at = %v, want after %v", bound.UpdatedAt, created.UpdatedAt)
		}

		// Token and status writes never move updated_at (W10 D8).
		if err := store.UpdateTokens(ctx, google.ProviderGA4, pid, google.TokenUpdate{
			AccessTokenEnc: "enc:v1:A2", TokenExpiresAt: now.Add(2 * time.Hour), Now: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("UpdateTokens failed: %v", err)
		}
		code := "service_disabled"
		if err := store.UpdateAuthStatus(ctx, google.ProviderGA4, pid, google.AuthStatusAPIDisabled, &code, now.Add(time.Hour)); err != nil {
			t.Fatalf("UpdateAuthStatus failed: %v", err)
		}

		got, err := repo.GetConnection(ctx, google.ProviderGA4, pid)
		if err != nil {
			t.Fatalf("GetConnection(bound) failed: %v", err)
		}
		if got.PropertyID == nil || *got.PropertyID != "properties/123456" ||
			got.PropertyDisplayName == nil || *got.PropertyDisplayName != "Acme Prod" ||
			got.PropertyTimeZone == nil || *got.PropertyTimeZone != "America/New_York" ||
			got.PropertyCurrencyCode == nil || *got.PropertyCurrencyCode != "USD" {
			t.Fatalf("bound property fields = %+v", got)
		}
		if !got.UpdatedAt.Equal(bound.UpdatedAt) {
			t.Fatalf("updated_at after token/status writes = %v, want %v", got.UpdatedAt, bound.UpdatedAt)
		}

		if _, err := repo.BindGA4Property(ctx, uuid.New(), google.GA4PropertyBinding{
			PropertyID: "properties/1", DisplayName: "X", TimeZone: "UTC", CurrencyCode: "USD", Now: now,
		}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("BindGA4Property(unknown project) err = %v, want ErrNotFound", err)
		}
	})

	t.Run("project domain", func(t *testing.T) {
		withDomain := insertGoogleTestProjectPG(t, ctx, pool, "acme.io", false)
		dom, err := repo.GetProjectDomain(ctx, withDomain)
		if err != nil {
			t.Fatalf("GetProjectDomain(set) failed: %v", err)
		}
		if dom == nil || *dom != "acme.io" {
			t.Fatalf("GetProjectDomain(set) = %v, want acme.io", dom)
		}

		nullDomain := insertGoogleTestProjectPG(t, ctx, pool, "null.example.com", false)
		if _, err := pool.Exec(ctx, `UPDATE public.projects SET domain = NULL WHERE id = $1`, nullDomain); err != nil {
			t.Fatalf("clear project domain: %v", err)
		}
		dom, err = repo.GetProjectDomain(ctx, nullDomain)
		if err != nil {
			t.Fatalf("GetProjectDomain(NULL) failed: %v", err)
		}
		if dom != nil {
			t.Fatalf("GetProjectDomain(NULL) = %q, want nil", *dom)
		}

		if _, err := repo.GetProjectDomain(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("GetProjectDomain(unknown) err = %v, want ErrNotFound", err)
		}
	})
}
