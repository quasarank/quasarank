package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMigration00004_UpDownUp_AndSchemaVersionFreeze(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("initial MigrateUp failed: %v", err)
	}
	if err := postgres.MigrateDownTo(ctx, dsn, 3); err != nil {
		t.Fatalf("MigrateDownTo(3) failed: %v", err)
	}
	// Guarantee the shared test DB is always restored to latest migration on exit.
	t.Cleanup(func() {
		recoverCtx, recoverCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer recoverCancel()
		if err := postgres.MigrateUp(recoverCtx, dsn); err != nil {
			t.Errorf("recovery MigrateUp failed: %v", err)
		}
	})

	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'spend_ledger'
		)
	`).Scan(&exists); err != nil {
		t.Fatalf("check spend_ledger absence after down: %v", err)
	}
	if exists {
		t.Fatal("expected public.spend_ledger to be dropped after MigrateDownTo(3)")
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after down to 3: %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after MigrateDownTo(3) = %d, want 2", schemaVersion)
	}

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("re-apply MigrateUp failed: %v", err)
	}

	// Hard Gate G1 invariant: 00004 MUST NOT touch public.lab_schema_meta.
	if err := pool.QueryRow(ctx, `SELECT schema_version FROM public.lab_schema_meta WHERE id = 1`).Scan(&schemaVersion); err != nil {
		t.Fatalf("query schema_version after MigrateUp(00004): %v", err)
	}
	if schemaVersion != 2 {
		t.Fatalf("schema_version after migration 00004 = %d, want 2 (frozen)", schemaVersion)
	}

	var v4Applied int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM public.goose_db_version WHERE version_id = 4 AND is_applied = true`).Scan(&v4Applied); err != nil {
		t.Fatalf("query goose_db_version for v4: %v", err)
	}
	if v4Applied != 1 {
		t.Fatalf("goose_db_version applied count for version 4 = %d, want 1", v4Applied)
	}

	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'spend_ledger'
		)
	`).Scan(&exists); err != nil {
		t.Fatalf("check spend_ledger existence after up: %v", err)
	}
	if !exists {
		t.Fatal("expected public.spend_ledger to exist after MigrateUp")
	}

	expectedIndexes := []string{
		"spend_ledger_created_at_idx",
		"spend_ledger_paid_created_at_idx",
		"spend_ledger_project_created_at_idx",
		"spend_ledger_idempotency_key_idx",
	}
	idxRows, err := pool.Query(ctx, `
		SELECT indexname
		FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'spend_ledger'
	`)
	if err != nil {
		t.Fatalf("query pg_indexes for spend_ledger: %v", err)
	}
	defer idxRows.Close()

	actualIndexes := make(map[string]bool)
	for idxRows.Next() {
		var name string
		if err := idxRows.Scan(&name); err != nil {
			t.Fatalf("scan indexname: %v", err)
		}
		actualIndexes[name] = true
	}
	if err := idxRows.Err(); err != nil {
		t.Fatalf("iterate pg_indexes: %v", err)
	}
	for _, idxName := range expectedIndexes {
		if !actualIndexes[idxName] {
			t.Fatalf("expected index public.%s to exist in pg_indexes after migration 00004", idxName)
		}
	}
}

func TestSpendLedger_ConstraintsAndFKSetNull(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, `DELETE FROM public.spend_ledger`); err != nil {
		t.Fatalf("clean spend_ledger: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.spend_ledger`)
	})

	assertCheckViolation := func(name string, query string, args ...any) {
		t.Helper()
		_, execErr := pool.Exec(ctx, query, args...)
		if execErr == nil {
			t.Fatalf("CHECK case %q succeeded unexpectedly; expected PostgreSQL check violation (23514)", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(execErr, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("CHECK case %q error = %v, want pgErr code 23514", name, execErr)
		}
	}

	baseInsert := `
		INSERT INTO public.spend_ledger (
			id, provider, endpoint, operation, channel,
			estimated_usd, actual_usd, charged_on_parse_error,
			http_status, request_id, idempotency_key
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`

	assertCheckViolation("negative_estimated_usd", baseInsert,
		uuid.New(), "dataforseo", "/v3/test", "labs.keyword_overview", "paid", -0.01, nil, false, nil, "req-1", nil)
	assertCheckViolation("negative_actual_usd", baseInsert,
		uuid.New(), "dataforseo", "/v3/test", "labs.keyword_overview", "paid", 0.01, -0.001, false, nil, "req-2", nil)
	assertCheckViolation("unknown_provider", baseInsert,
		uuid.New(), "unknown", "/v3/test", "labs.keyword_overview", "paid", 0.01, nil, false, nil, "req-3", nil)
	assertCheckViolation("non_supported_proxy_provider", baseInsert,
		uuid.New(), "tr"+"eg", "/v3/test", "labs.keyword_overview", "paid", 0.01, nil, false, nil, "req-3b", nil)
	assertCheckViolation("invalid_channel", baseInsert,
		uuid.New(), "dataforseo", "/v3/test", "labs.keyword_overview", "trial", 0.01, nil, false, nil, "req-4", nil)
	assertCheckViolation("free_with_positive_estimated", baseInsert,
		uuid.New(), "dataforseo", "/v3/appendix/user_data", "free.user_data", "free", 0.001, 0, false, 200, "req-5", nil)
	assertCheckViolation("free_with_positive_actual", baseInsert,
		uuid.New(), "dataforseo", "/v3/appendix/user_data", "free.user_data", "free", 0, 0.001, false, 200, "req-6", nil)
	assertCheckViolation("free_with_charged_on_parse_error", baseInsert,
		uuid.New(), "dataforseo", "/v3/appendix/user_data", "free.user_data", "free", 0, 0, true, 200, "req-7", nil)
	assertCheckViolation("http_status_above_599", baseInsert,
		uuid.New(), "dataforseo", "/v3/test", "labs.keyword_overview", "paid", 0.01, nil, false, 600, "req-8", nil)
	assertCheckViolation("blank_endpoint", baseInsert,
		uuid.New(), "dataforseo", "   ", "labs.keyword_overview", "paid", 0.01, nil, false, nil, "req-9", nil)
	assertCheckViolation("blank_idempotency_key", baseInsert,
		uuid.New(), "dataforseo", "/v3/test", "labs.keyword_overview", "paid", 0.01, nil, false, nil, "req-10", "   ")

	// Duplicate non-null idempotency_key must map to domain.ErrConflict via store.
	store := postgres.NewSpendLedgerStore(pool)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	dayStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	idemKey := "pg-idem-" + uuid.NewString()

	if _, err := store.ReservePaid(ctx, domain.ReservePaidParams{
		Provider:           "dataforseo",
		Endpoint:           "/v3/dataforseo_labs/google/domain_rank_overview/live",
		Operation:          "labs.domain_rank_overview",
		RequestID:          "req-idem-1",
		IdempotencyKey:     &idemKey,
		EstimatedMicroUSD:  12120,
		DailyLimitMicroUSD: 10_000_000,
		UTCDayStart:        dayStart,
		CreatedAt:          now,
	}); err != nil {
		t.Fatalf("first ReservePaid with idempotency_key failed: %v", err)
	}
	if _, err := store.ReservePaid(ctx, domain.ReservePaidParams{
		Provider:           "dataforseo",
		Endpoint:           "/v3/dataforseo_labs/google/domain_rank_overview/live",
		Operation:          "labs.domain_rank_overview",
		RequestID:          "req-idem-2",
		IdempotencyKey:     &idemKey,
		EstimatedMicroUSD:  12120,
		DailyLimitMicroUSD: 10_000_000,
		UTCDayStart:        dayStart,
		CreatedAt:          now.Add(time.Second),
	}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate idempotency_key error = %v, want domain.ErrConflict", err)
	}

	// ON DELETE SET NULL: project deletion retains spend_ledger row with project_id IS NULL.
	projID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO public.projects (id, name, domain)
		VALUES ($1, 'Spend Ledger FK Test', $2)
	`, projID, "spend-fk-"+projID.String()[:8]+".example.com"); err != nil {
		t.Fatalf("insert test project: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = $1`, projID)
	})

	res, err := store.ReservePaid(ctx, domain.ReservePaidParams{
		ProjectID:          &projID,
		Provider:           "openrouter",
		Endpoint:           "/chat/completions",
		Operation:          "llm.chat_completions",
		RequestID:          "req-fk-1",
		EstimatedMicroUSD:  50000,
		DailyLimitMicroUSD: 10_000_000,
		UTCDayStart:        dayStart,
		CreatedAt:          now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("ReservePaid with project_id failed: %v", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM public.projects WHERE id = $1`, projID); err != nil {
		t.Fatalf("delete project: %v", err)
	}

	var storedProjID *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT project_id FROM public.spend_ledger WHERE id = $1`, res.ID).Scan(&storedProjID); err != nil {
		t.Fatalf("query spend_ledger row after project delete: %v", err)
	}
	if storedProjID != nil {
		t.Fatalf("spend_ledger.project_id after project delete = %v, want nil (ON DELETE SET NULL)", storedProjID)
	}
}

func TestSpendLedgerStore_ReserveSettleFreeTotalsAndList(t *testing.T) {
	dsn := testutil.LoadTestDatabaseURL(t)
	postgres.AcquireTestDBLock(t, dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := postgres.MigrateUp(ctx, dsn); err != nil {
		t.Fatalf("MigrateUp failed: %v", err)
	}
	pool, err := postgres.OpenPool(ctx, dsn, 6)
	if err != nil {
		t.Fatalf("OpenPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, `DELETE FROM public.spend_ledger`); err != nil {
		t.Fatalf("clean spend_ledger: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.spend_ledger`)
	})

	projA := uuid.New()
	projB := uuid.New()
	for idx, pid := range []uuid.UUID{projA, projB} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.projects (id, name, domain)
			VALUES ($1, $2, $3)
		`, pid, fmt.Sprintf("Spend Project %d", idx), fmt.Sprintf("spend-%d-%s.example.com", idx, pid.String()[:8])); err != nil {
			t.Fatalf("insert project %d: %v", idx, err)
		}
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = pool.Exec(cleanCtx, `DELETE FROM public.projects WHERE id = ANY($1)`, []uuid.UUID{projA, projB})
	})

	store := postgres.NewSpendLedgerStore(pool)
	dayStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

	// Insert a yesterday row (should be excluded from TodaySpend, included in RollingSpend).
	yesterdayRes, err := store.ReservePaid(ctx, domain.ReservePaidParams{
		ProjectID:          &projA,
		Provider:           "dataforseo",
		Endpoint:           "/v3/serp/google/organic/live/advanced",
		Operation:          "serp.live_organic",
		RequestID:          "req-yesterday",
		EstimatedMicroUSD:  2000,
		DailyLimitMicroUSD: 1_000_000,
		UTCDayStart:        dayStart.Add(-24 * time.Hour),
		CreatedAt:          dayStart.Add(-2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("yesterday ReservePaid failed: %v", err)
	}
	status200 := 200
	up20000 := 20000
	if err := store.SettlePaid(ctx, yesterdayRes.ID, domain.SettlePaidParams{
		ActualMicroUSD:     2000,
		HTTPStatus:         &status200,
		UpstreamStatusCode: &up20000,
	}); err != nil {
		t.Fatalf("yesterday SettlePaid failed: %v", err)
	}

	// Micro-dollar precision check: 4 reservations of $0.01212 (12120 microUSD) = 48480 microUSD exact.
	const unitMicro int64 = 12120
	const dailyLimitMicro int64 = 50000
	reservedIDs := make([]uuid.UUID, 0, 4)
	for i := 0; i < 4; i++ {
		pid := &projA
		if i == 3 {
			pid = &projB
		}
		res, err := store.ReservePaid(ctx, domain.ReservePaidParams{
			ProjectID:          pid,
			Provider:           "dataforseo",
			Endpoint:           "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Operation:          "labs.domain_rank_overview",
			RequestID:          fmt.Sprintf("req-today-%d", i),
			EstimatedMicroUSD:  unitMicro,
			DailyLimitMicroUSD: dailyLimitMicro,
			UTCDayStart:        dayStart,
			CreatedAt:          dayStart.Add(time.Duration(i+1) * time.Minute),
		})
		if err != nil {
			t.Fatalf("ReservePaid #%d failed: %v", i, err)
		}
		if res.ID == uuid.Nil {
			t.Fatalf("ReservePaid #%d returned nil UUID", i)
		}
		wantEffective := int64(i+1) * unitMicro
		if res.TodayEffectiveMicroUSD != wantEffective {
			t.Fatalf("ReservePaid #%d TodayEffectiveMicroUSD = %d, want %d", i, res.TodayEffectiveMicroUSD, wantEffective)
		}
		reservedIDs = append(reservedIDs, res.ID)
	}

	// 5th reservation pushes 48480 + 12120 = 60600 > 50000 -> ErrBudgetExceeded, 0 rows committed.
	if _, err := store.ReservePaid(ctx, domain.ReservePaidParams{
		ProjectID:          &projA,
		Provider:           "dataforseo",
		Endpoint:           "/v3/dataforseo_labs/google/domain_rank_overview/live",
		Operation:          "labs.domain_rank_overview",
		RequestID:          "req-over-cap",
		EstimatedMicroUSD:  unitMicro,
		DailyLimitMicroUSD: dailyLimitMicro,
		UTCDayStart:        dayStart,
		CreatedAt:          dayStart.Add(5 * time.Minute),
	}); !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("over-cap ReservePaid error = %v, want domain.ErrBudgetExceeded", err)
	}

	// Verify TodaySpend before settlement: 48480 reserved, 0 settled, 4 paid calls.
	totals, err := store.TodaySpend(ctx, dayStart, nil)
	if err != nil {
		t.Fatalf("TodaySpend before settle failed: %v", err)
	}
	if totals.SettledMicroUSD != 0 || totals.ReservedMicroUSD != 48480 || totals.EffectiveMicroUSD != 48480 || totals.PaidCallCount != 4 || totals.FreeCallCount != 0 {
		t.Fatalf("TodaySpend before settle = %+v, want {Settled:0 Reserved:48480 Effective:48480 Paid:4 Free:0}", totals)
	}

	// Settle #0 with exact actual cost and charged_on_parse_error=true, settle #1 as unbilled ($0).
	status502 := 502
	up50000 := 50000
	if err := store.SettlePaid(ctx, reservedIDs[0], domain.SettlePaidParams{
		ActualMicroUSD:      12120,
		ChargedOnParseError: true,
		HTTPStatus:          &status502,
		UpstreamStatusCode:  &up50000,
	}); err != nil {
		t.Fatalf("SettlePaid #0 failed: %v", err)
	}
	if err := store.SettlePaid(ctx, reservedIDs[1], domain.SettlePaidParams{
		ActualMicroUSD: 0,
		HTTPStatus:     &status200,
	}); err != nil {
		t.Fatalf("SettlePaid #1 failed: %v", err)
	}

	// SettlePaid on unknown ID returns ErrNotFound; negative actual returns ErrValidation.
	if err := store.SettlePaid(ctx, uuid.New(), domain.SettlePaidParams{ActualMicroUSD: 100}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SettlePaid missing id error = %v, want domain.ErrNotFound", err)
	}
	if err := store.SettlePaid(ctx, reservedIDs[2], domain.SettlePaidParams{ActualMicroUSD: -1}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("SettlePaid negative actual error = %v, want domain.ErrValidation", err)
	}

	// Record a free call with NUL bytes in text fields to verify domain.SanitizeNUL.
	freeID, err := store.RecordFree(ctx, domain.RecordFreeParams{
		ProjectID:          &projA,
		Provider:           "dataforseo",
		Endpoint:           "/v3/appendix/\x00user_data",
		Operation:          "free.\x00user_data",
		RequestID:          "req-free-\x001",
		HTTPStatus:         &status200,
		UpstreamStatusCode: &up20000,
		CreatedAt:          dayStart.Add(6 * time.Minute),
	})
	if err != nil {
		t.Fatalf("RecordFree failed: %v", err)
	}
	if freeID == uuid.Nil {
		t.Fatal("RecordFree returned nil UUID")
	}
	// SettlePaid must refuse mutating a free row.
	if err := store.SettlePaid(ctx, freeID, domain.SettlePaidParams{ActualMicroUSD: 100}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SettlePaid on free row error = %v, want domain.ErrNotFound", err)
	}

	// Also verify ReservePaid strips NUL bytes from endpoint, operation, request_id, and idempotency_key.
	nulIdem := "idem-\x00clean"
	nulRes, err := store.ReservePaid(ctx, domain.ReservePaidParams{
		ProjectID:          &projB,
		Provider:           "openrouter",
		Endpoint:           "/chat/\x00completions",
		Operation:          "llm.\x00chat_completions",
		RequestID:          "req-nul-\x00paid",
		IdempotencyKey:     &nulIdem,
		EstimatedMicroUSD:  5000,
		DailyLimitMicroUSD: dailyLimitMicro,
		UTCDayStart:        dayStart,
		CreatedAt:          dayStart.Add(7 * time.Minute),
	})
	if err != nil {
		t.Fatalf("ReservePaid with NUL bytes failed: %v", err)
	}

	// Re-check TodaySpend (all projects):
	// Settled: 12120 (#0) + 0 (#1) = 12120
	// Reserved: 12120 (#2) + 12120 (#3) + 5000 (openrouter) = 29240
	// Effective: 41360, Paid: 5, Free: 1
	totals, err = store.TodaySpend(ctx, dayStart, nil)
	if err != nil {
		t.Fatalf("TodaySpend after settle failed: %v", err)
	}
	if totals.SettledMicroUSD != 12120 || totals.ReservedMicroUSD != 29240 || totals.EffectiveMicroUSD != 41360 || totals.PaidCallCount != 5 || totals.FreeCallCount != 1 {
		t.Fatalf("TodaySpend after settle = %+v, want {Settled:12120 Reserved:29240 Effective:41360 Paid:5 Free:1}", totals)
	}

	// TodaySpend filtered to projB: #3 (12120 reserved) + openrouter (5000 reserved) = 17120, Paid: 2, Free: 0.
	projBTotals, err := store.TodaySpend(ctx, dayStart, &projB)
	if err != nil {
		t.Fatalf("TodaySpend(projB) failed: %v", err)
	}
	if projBTotals.SettledMicroUSD != 0 || projBTotals.ReservedMicroUSD != 17120 || projBTotals.EffectiveMicroUSD != 17120 || projBTotals.PaidCallCount != 2 || projBTotals.FreeCallCount != 0 {
		t.Fatalf("TodaySpend(projB) = %+v, want {Settled:0 Reserved:17120 Effective:17120 Paid:2 Free:0}", projBTotals)
	}

	// RollingSpend over 30d includes yesterday's dataforseo (2000) + today's dataforseo (36360) + openrouter (5000) = 43360.
	rollingTotal, byProvider, err := store.RollingSpend(ctx, dayStart.Add(-30*24*time.Hour), nil)
	if err != nil {
		t.Fatalf("RollingSpend failed: %v", err)
	}
	if rollingTotal != 43360 {
		t.Fatalf("RollingSpend total = %d, want 43360", rollingTotal)
	}
	gotByProv := make(map[string]domain.ProviderSpendTotal, len(byProvider))
	for _, p := range byProvider {
		gotByProv[p.Provider] = p
	}
	if gotByProv["dataforseo"].SpendMicroUSD != 38360 || gotByProv["dataforseo"].CallCount != 5 {
		t.Fatalf("RollingSpend dataforseo = %+v, want {38360, 5}", gotByProv["dataforseo"])
	}
	if gotByProv["openrouter"].SpendMicroUSD != 5000 || gotByProv["openrouter"].CallCount != 1 {
		t.Fatalf("RollingSpend openrouter = %+v, want {5000, 1}", gotByProv["openrouter"])
	}
	if len(gotByProv) != 2 {
		t.Fatalf("RollingSpend providers = %+v, want 2 providers (dataforseo, openrouter)", gotByProv)
	}

	// ListEntries ordering (created_at DESC, id DESC) + NUL sanitization verification.
	entries, total, err := store.ListEntries(ctx, domain.LedgerListFilter{Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	if total != 7 || len(entries) != 7 {
		t.Fatalf("ListEntries got len=%d total=%d, want 7/7", len(entries), total)
	}
	if entries[0].ID != nulRes.ID {
		t.Fatalf("entries[0].ID = %s, want newest entry %s", entries[0].ID, nulRes.ID)
	}
	if entries[0].Endpoint != "/chat/completions" || entries[0].Operation != "llm.chat_completions" || entries[0].RequestID != "req-nul-paid" || entries[0].IdempotencyKey == nil || *entries[0].IdempotencyKey != "idem-clean" {
		t.Fatalf("NUL sanitization on ReservePaid entry failed: %+v", entries[0])
	}
	if entries[1].ID != freeID {
		t.Fatalf("entries[1].ID = %s, want free entry %s", entries[1].ID, freeID)
	}
	if entries[1].Endpoint != "/v3/appendix/user_data" || entries[1].Operation != "free.user_data" || entries[1].RequestID != "req-free-1" || entries[1].EstimatedUSD != 0 || entries[1].ActualUSD == nil || *entries[1].ActualUSD != 0 {
		t.Fatalf("free entry mismatch: %+v", entries[1])
	}

	// Verify settled charged_on_parse_error row persisted all fields.
	var foundSettled *domain.SpendLedgerEntry
	for i := range entries {
		if entries[i].ID == reservedIDs[0] {
			foundSettled = &entries[i]
			break
		}
	}
	if foundSettled == nil || !foundSettled.ChargedOnParseError || foundSettled.HTTPStatus == nil || *foundSettled.HTTPStatus != 502 || foundSettled.UpstreamStatusCode == nil || *foundSettled.UpstreamStatusCode != 50000 || foundSettled.ActualUSD == nil || *foundSettled.ActualUSD != 0.01212 {
		t.Fatalf("settled entry #0 mismatch: %+v", foundSettled)
	}

	// Filtering by project_id, provider, channel, and pagination.
	projBEntries, projBTotal, err := store.ListEntries(ctx, domain.LedgerListFilter{
		ProjectID: &projB,
		Provider:  "openrouter",
		Channel:   "paid",
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("ListEntries filtered failed: %v", err)
	}
	if projBTotal != 1 || len(projBEntries) != 1 || projBEntries[0].ID != nulRes.ID {
		t.Fatalf("ListEntries filtered got %+v (total %d), want single openrouter entry", projBEntries, projBTotal)
	}

	freeOnly, freeTotal, err := store.ListEntries(ctx, domain.LedgerListFilter{Channel: "free", Limit: 10})
	if err != nil {
		t.Fatalf("ListEntries(free) failed: %v", err)
	}
	if freeTotal != 1 || len(freeOnly) != 1 || freeOnly[0].ID != freeID {
		t.Fatalf("ListEntries(free) got %+v (total %d), want single free entry", freeOnly, freeTotal)
	}

	zeroEntries, zeroTotal, err := store.ListEntries(ctx, domain.LedgerListFilter{Limit: 0, Offset: 0})
	if err != nil {
		t.Fatalf("ListEntries(Limit:0) failed: %v", err)
	}
	if zeroTotal != 7 || len(zeroEntries) != 0 {
		t.Fatalf("ListEntries(Limit:0) = len %d / total %d, want 0 / 7", len(zeroEntries), zeroTotal)
	}
	if _, _, err := store.ListEntries(ctx, domain.LedgerListFilter{Limit: -1}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ListEntries(Limit:-1) error = %v, want domain.ErrValidation", err)
	}
	if _, _, err := store.ListEntries(ctx, domain.LedgerListFilter{Limit: 10, Offset: -1}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ListEntries(Offset:-1) error = %v, want domain.ErrValidation", err)
	}
	if _, err := store.ReservePaid(ctx, domain.ReservePaidParams{EstimatedMicroUSD: -1, DailyLimitMicroUSD: 1000}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ReservePaid(EstimatedMicroUSD:-1) error = %v, want domain.ErrValidation", err)
	}
	if _, err := store.ReservePaid(ctx, domain.ReservePaidParams{EstimatedMicroUSD: 100, DailyLimitMicroUSD: -1}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("ReservePaid(DailyLimitMicroUSD:-1) error = %v, want domain.ErrValidation", err)
	}
	projBRolling, projBByProv, err := store.RollingSpend(ctx, dayStart.Add(-30*24*time.Hour), &projB)
	if err != nil {
		t.Fatalf("RollingSpend(projB) failed: %v", err)
	}
	if projBRolling != 17120 || len(projBByProv) != 2 {
		t.Fatalf("RollingSpend(projB) = (%d, %+v), want (17120, 2 providers)", projBRolling, projBByProv)
	}

	// Concurrent ReservePaid serialization via pg_advisory_xact_lock.
	if _, err := pool.Exec(ctx, `DELETE FROM public.spend_ledger`); err != nil {
		t.Fatalf("reset spend_ledger for concurrency test: %v", err)
	}
	const workers = 12
	var okCount, budgetErrCount atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			_, rErr := store.ReservePaid(ctx, domain.ReservePaidParams{
				Provider:           "dataforseo",
				Endpoint:           "/v3/serp/google/organic/live/advanced",
				Operation:          "serp.live_organic",
				RequestID:          fmt.Sprintf("req-conc-%d", idx),
				EstimatedMicroUSD:  10000,
				DailyLimitMicroUSD: 30000, // Allows exactly 3 reservations
				UTCDayStart:        dayStart,
				CreatedAt:          dayStart.Add(10 * time.Minute),
			})
			switch {
			case rErr == nil:
				okCount.Add(1)
			case errors.Is(rErr, domain.ErrBudgetExceeded):
				budgetErrCount.Add(1)
			default:
				t.Errorf("concurrent ReservePaid #%d unexpected error: %v", idx, rErr)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 3 || budgetErrCount.Load() != workers-3 {
		t.Fatalf("concurrent ReservePaid ok=%d budgetExceeded=%d, want 3 / %d", okCount.Load(), budgetErrCount.Load(), workers-3)
	}
}
