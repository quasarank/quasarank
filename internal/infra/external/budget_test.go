package external_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/postgres"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"

	"github.com/quasarank/quasarank/internal/infra/external"
)

func intPtr(v int) *int { return &v }

type staticSettingsProvider struct {
	settings external.RuntimeSettings
}

func (s staticSettingsProvider) ResolveExternalSettings(_ context.Context) (external.RuntimeSettings, error) {
	return s.settings, nil
}

func forEachSpendLedgerBackend(t *testing.T, fn func(t *testing.T, backend string, store domain.SpendLedgerStore)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		dbPath := testutil.NewTempSQLitePath(t)
		if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
			t.Fatalf("sqlite MigrateUp failed: %v", err)
		}
		sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
		if err != nil {
			t.Fatalf("sqlite OpenDB failed: %v", err)
		}
		t.Cleanup(func() { _ = sdb.Close() })

		fn(t, "sqlite", sqlite.NewSpendLedgerStore(sdb))
	})

	t.Run("postgres", func(t *testing.T) {
		dsn := testutil.LoadTestDatabaseURL(t)
		postgres.AcquireTestDBLock(t, dsn)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if err := postgres.MigrateUp(ctx, dsn); err != nil {
			t.Fatalf("postgres MigrateUp failed: %v", err)
		}
		pool, err := postgres.OpenPool(ctx, dsn, 8)
		if err != nil {
			t.Fatalf("postgres OpenPool failed: %v", err)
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

		fn(t, "postgres", postgres.NewSpendLedgerStore(pool))
	})
}

func TestBudgetGuard_ConcurrentDailyCapRace_20Goroutines(t *testing.T) {
	forEachSpendLedgerBackend(t, func(t *testing.T, backend string, store domain.SpendLedgerStore) {
		clk := fakeclock.New(time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC))
		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				DataForSEOLogin:    "acct@example.com",
				DataForSEOPassword: "secret-password",
				OpenRouterAPIKey:   "golden-canary-openrouter-key-0000",
				OpenRouterBaseURL:  config.DefaultOpenRouterBaseURL,
				OpenRouterModel:    "openai/gpt-5.6-luna",
				SingleCallUSDLimit: 0.02,
				DailyUSDLimit:      0.05,
			},
		}
		guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))

		estUSD, err := external.EstimateCostUSD(external.OperationLabsDomainRankOverview, external.EstimateInput{})
		if err != nil {
			t.Fatalf("EstimateCostUSD: %v", err)
		}
		assertFloatEqual(t, "labs.domain_rank_overview", estUSD, 0.01212)

		const workers = 20
		start := make(chan struct{})
		var (
			wg         sync.WaitGroup
			admitted   atomic.Int32
			rejected   atomic.Int32
			unexpected atomic.Int32
			errCh      = make(chan error, workers)
		)

		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				res, rErr := guard.Reserve(context.Background(), external.ReserveRequest{
					Provider:     "dataforseo",
					Endpoint:     "/v3/dataforseo_labs/google/domain_rank_overview/live",
					Operation:    string(external.OperationLabsDomainRankOverview),
					RequestID:    fmt.Sprintf("req-race-%d", idx),
					EstimatedUSD: estUSD,
				})
				if rErr == nil {
					if res == nil || res.ID == uuid.Nil {
						unexpected.Add(1)
						errCh <- fmt.Errorf("worker %d: nil reservation on success", idx)
						return
					}
					admitted.Add(1)
					return
				}
				var be *external.BudgetExceededError
				if !errors.Is(rErr, domain.ErrBudgetExceeded) || !errors.As(rErr, &be) {
					unexpected.Add(1)
					errCh <- fmt.Errorf("worker %d: unexpected error %T: %v", idx, rErr, rErr)
					return
				}
				if be.Scope != "daily" {
					unexpected.Add(1)
					errCh <- fmt.Errorf("worker %d: BudgetExceededError.Scope = %q, want daily", idx, be.Scope)
					return
				}
				rejected.Add(1)
			}(i)
		}

		close(start)
		wg.Wait()
		close(errCh)

		for e := range errCh {
			t.Errorf("[%s] %v", backend, e)
		}
		if unexpected.Load() != 0 {
			t.Fatalf("[%s] unexpected errors = %d", backend, unexpected.Load())
		}
		// 4 * 0.01212 = 0.04848 <= 0.05; 5 * 0.01212 = 0.06060 > 0.05.
		if got := admitted.Load(); got != 4 {
			t.Fatalf("[%s] admitted = %d, want 4", backend, got)
		}
		if got := rejected.Load(); got != 16 {
			t.Fatalf("[%s] rejected = %d, want 16", backend, got)
		}

		summary, err := guard.Summary(context.Background(), external.BudgetSummaryQuery{Limit: 10})
		if err != nil {
			t.Fatalf("[%s] Summary: %v", backend, err)
		}
		if summary.TodaySpendUSD > 0.05 {
			t.Fatalf("[%s] TodaySpendUSD = %.6f exceeds daily limit 0.05", backend, summary.TodaySpendUSD)
		}
		assertFloatEqual(t, backend+"_today_spend", summary.TodaySpendUSD, 0.04848)
		assertFloatEqual(t, backend+"_today_reserved", summary.TodayReservedUSD, 0.04848)
		assertFloatEqual(t, backend+"_today_settled", summary.TodaySettledUSD, 0.0)
		assertFloatEqual(t, backend+"_remaining_daily", summary.RemainingDailyUSD, 0.00152)
		if summary.TodayPaidCallCount != 4 {
			t.Fatalf("[%s] TodayPaidCallCount = %d, want 4", backend, summary.TodayPaidCallCount)
		}
		if summary.UTCDay != "2026-11-24" {
			t.Fatalf("[%s] UTCDay = %q, want 2026-11-24", backend, summary.UTCDay)
		}
		if !summary.Providers.DataForSEO.Configured || summary.Providers.DataForSEO.Mode != "direct" {
			t.Fatalf("[%s] DataForSEO readiness = %+v, want configured direct", backend, summary.Providers.DataForSEO)
		}
		if !summary.Providers.OpenRouter.Configured || summary.Providers.OpenRouter.Model != "openai/gpt-5.6-luna" {
			t.Fatalf("[%s] OpenRouter readiness = %+v, want configured", backend, summary.Providers.OpenRouter)
		}
	})
}

func TestBudgetGuard_SingleCall_MaxCostOverride_EstimateOnly_CheckBudget_Idempotency(t *testing.T) {
	forEachSpendLedgerBackend(t, func(t *testing.T, backend string, store domain.SpendLedgerStore) {
		clk := fakeclock.New(time.Date(2026, 11, 24, 15, 30, 0, 0, time.UTC))
		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				OpenRouterBaseURL:  config.DefaultOpenRouterBaseURL,
				OpenRouterModel:    "openai/gpt-5.6-luna",
				SingleCallUSDLimit: 0.50,
				DailyUSDLimit:      1.00,
			},
		}
		guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))
		ctx := context.Background()

		// 1. Single-call limit rejection (Scope: "single_call").
		_, err := guard.Reserve(ctx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/ai_optimization/llm_mentions/search/live",
			Operation:    string(external.OperationAIMentionsSearch),
			RequestID:    "req-single-cap",
			EstimatedUSD: 0.75,
		})
		var be *external.BudgetExceededError
		if !errors.Is(err, domain.ErrBudgetExceeded) || !errors.As(err, &be) || be.Scope != "single_call" {
			t.Fatalf("[%s] single-call rejection = (%T, %v), want BudgetExceededError{Scope: single_call}", backend, err, err)
		}

		// 2. WithMaxCostUSD tightening (Scope: "max_cost_override").
		tightCtx := external.WithMaxCostUSD(ctx, 0.10)
		_, err = guard.Reserve(tightCtx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/ai_optimization/llm_mentions/search/live",
			Operation:    string(external.OperationAIMentionsSearch),
			RequestID:    "req-max-cost",
			EstimatedUSD: 0.20,
		})
		be = nil
		if !errors.Is(err, domain.ErrBudgetExceeded) || !errors.As(err, &be) || be.Scope != "max_cost_override" {
			t.Fatalf("[%s] max_cost_override rejection = (%T, %v), want BudgetExceededError{Scope: max_cost_override}", backend, err, err)
		}
		assertFloatEqual(t, "max_cost_override_limit", be.LimitUSD, 0.10)

		// WithMaxCostUSD above SingleCallUSDLimit MUST NOT loosen the configured cap.
		looseCtx := external.WithMaxCostUSD(ctx, 5.00)
		_, err = guard.Reserve(looseCtx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/ai_optimization/llm_mentions/search/live",
			Operation:    string(external.OperationAIMentionsSearch),
			RequestID:    "req-loose-cap",
			EstimatedUSD: 0.75,
		})
		be = nil
		if !errors.Is(err, domain.ErrBudgetExceeded) || !errors.As(err, &be) || be.Scope != "single_call" {
			t.Fatalf("[%s] loose max_cost rejection = (%T, %v), want BudgetExceededError{Scope: single_call}", backend, err, err)
		}

		// 3. WithEstimateOnly returns *EstimateOnlyError wrapping domain.ErrEstimateOnly with 0 rows written.
		estCtx := external.WithEstimateOnly(ctx, true)
		_, err = guard.Reserve(estCtx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/backlinks/summary/live",
			Operation:    string(external.OperationBacklinksSummary),
			RequestID:    "req-estimate-only",
			EstimatedUSD: 0.024036,
		})
		var eo *external.EstimateOnlyError
		if !errors.Is(err, domain.ErrEstimateOnly) || !errors.As(err, &eo) {
			t.Fatalf("[%s] estimate-only = (%T, %v), want *EstimateOnlyError", backend, err, err)
		}
		assertFloatEqual(t, "estimate_only_usd", eo.Estimate.EstimatedUSD, 0.024036)
		if eo.Estimate.WouldExceedSingleCall || eo.Estimate.WouldExceedDaily {
			t.Fatalf("[%s] unexpected exceedance flags in EstimateOnlyError: %+v", backend, eo.Estimate)
		}

		// 4. CheckBudget read-only admission (success, estimate-only, and cap rejection) inserts 0 rows.
		if err := guard.CheckBudget(ctx, string(external.OperationKeywordsAdsSearchVolume), 0.18); err != nil {
			t.Fatalf("[%s] CheckBudget valid = %v, want nil", backend, err)
		}
		if err := guard.CheckBudget(estCtx, string(external.OperationKeywordsAdsSearchVolume), 0.18); !errors.Is(err, domain.ErrEstimateOnly) {
			t.Fatalf("[%s] CheckBudget estimate-only = %v, want ErrEstimateOnly", backend, err)
		}
		if err := guard.CheckBudget(tightCtx, string(external.OperationKeywordsAdsSearchVolume), 0.18); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("[%s] CheckBudget tight cap = %v, want ErrBudgetExceeded", backend, err)
		}

		// Verify CallOptions composition preserves all fields cleanly.
		pid := uuid.New()
		composedCtx := external.WithIdempotencyKey(external.WithMaxCostUSD(external.WithEstimateOnly(external.WithProjectID(ctx, pid), true), 0.25), "k-compose")
		gotOpts := external.CallOptionsFromContext(composedCtx)
		if gotOpts.ProjectID == nil || *gotOpts.ProjectID != pid || !gotOpts.EstimateOnly || gotOpts.MaxCostUSD == nil || *gotOpts.MaxCostUSD != 0.25 || gotOpts.IdempotencyKey != "k-compose" {
			t.Fatalf("[%s] CallOptions composition mismatch: %+v", backend, gotOpts)
		}

		page, err := guard.ListLedger(ctx, external.LedgerListQuery{Limit: 10})
		if err != nil {
			t.Fatalf("[%s] ListLedger: %v", backend, err)
		}
		if page.Total != 0 || len(page.Entries) != 0 {
			t.Fatalf("[%s] expected 0 ledger rows after rejections/estimate-only/CheckBudget, got total=%d", backend, page.Total)
		}

		// 5. Duplicate WithIdempotencyKey -> domain.ErrConflict.
		idemCtx := external.WithIdempotencyKey(ctx, "idem-key-unique-001")
		res1, err := guard.Reserve(idemCtx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/backlinks/summary/live",
			Operation:    string(external.OperationBacklinksSummary),
			RequestID:    "req-idem-1",
			EstimatedUSD: 0.024036,
		})
		if err != nil || res1 == nil {
			t.Fatalf("[%s] first Reserve with idempotency key failed: %v", backend, err)
		}
		_, err = guard.Reserve(idemCtx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/backlinks/summary/live",
			Operation:    string(external.OperationBacklinksSummary),
			RequestID:    "req-idem-2",
			EstimatedUSD: 0.024036,
		})
		if !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("[%s] duplicate idempotency key err = %v, want domain.ErrConflict", backend, err)
		}

		// 6. RecordFree writes free row and summary reflects unconfigured readiness when credentials are absent.
		if err := guard.RecordFree(ctx, external.FreeLedgerEntry{
			Provider:   "dataforseo",
			Endpoint:   "/v3/appendix/user_data",
			Operation:  "free.user_data",
			RequestID:  "req-free-1",
			HTTPStatus: intPtr(200),
		}); err != nil {
			t.Fatalf("[%s] RecordFree: %v", backend, err)
		}
		summary, err := guard.Summary(ctx, external.BudgetSummaryQuery{Limit: 10})
		if err != nil {
			t.Fatalf("[%s] Summary: %v", backend, err)
		}
		if summary.TodayFreeCallCount != 1 || summary.TodayPaidCallCount != 1 {
			t.Fatalf("[%s] counts = (paid=%d, free=%d), want (1, 1)", backend, summary.TodayPaidCallCount, summary.TodayFreeCallCount)
		}
		if summary.Providers.DataForSEO.Configured || summary.Providers.DataForSEO.Mode != "none" {
			t.Fatalf("[%s] DataForSEO readiness = %+v, want unconfigured none", backend, summary.Providers.DataForSEO)
		}
		if summary.Providers.OpenRouter.Configured {
			t.Fatalf("[%s] OpenRouter readiness should be unconfigured: %+v", backend, summary.Providers.OpenRouter)
		}
	})
}

func TestBudgetGuard_SettleSurvivesCanceledCallerContext(t *testing.T) {
	forEachSpendLedgerBackend(t, func(t *testing.T, backend string, store domain.SpendLedgerStore) {
		clk := fakeclock.New(time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC))
		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				SingleCallUSDLimit: 2.00,
				DailyUSDLimit:      10.00,
			},
		}
		guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))

		res, err := guard.Reserve(context.Background(), external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/dataforseo_labs/google/keyword_overview/live",
			Operation:    string(external.OperationLabsKeywordOverview),
			RequestID:    "req-cancel-settle",
			EstimatedUSD: 0.025,
		})
		if err != nil {
			t.Fatalf("[%s] Reserve: %v", backend, err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		if err := guard.Settle(canceledCtx, res, external.Settlement{
			ActualUSD:           0.0126,
			ChargedOnParseError: false,
			HTTPStatus:          intPtr(200),
			UpstreamStatusCode:  intPtr(20000),
		}); err != nil {
			t.Fatalf("[%s] Settle with canceled caller ctx failed: %v", backend, err)
		}

		page, err := guard.ListLedger(context.Background(), external.LedgerListQuery{Limit: 10})
		if err != nil {
			t.Fatalf("[%s] ListLedger: %v", backend, err)
		}
		if len(page.Entries) != 1 {
			t.Fatalf("[%s] entries len = %d, want 1", backend, len(page.Entries))
		}
		entry := page.Entries[0]
		if entry.ActualUSD == nil {
			t.Fatalf("[%s] expected settled actual_usd, got nil", backend)
		}
		assertFloatEqual(t, backend+"_settled_actual_usd", *entry.ActualUSD, 0.0126)
		if entry.HTTPStatus == nil || *entry.HTTPStatus != 200 {
			t.Fatalf("[%s] http_status = %v, want 200", backend, entry.HTTPStatus)
		}
	})
}

func TestBudgetGuard_UTCMidnightRolloverAndInvalidAmounts(t *testing.T) {
	forEachSpendLedgerBackend(t, func(t *testing.T, backend string, store domain.SpendLedgerStore) {
		clk := fakeclock.New(time.Date(2026, 11, 24, 23, 59, 50, 0, time.UTC))
		settings := staticSettingsProvider{
			settings: external.RuntimeSettings{
				SingleCallUSDLimit: 0.10,
				DailyUSDLimit:      0.10,
			},
		}
		guard := external.NewBudgetGuard(store, settings, external.WithBudgetClock(clk.Now))
		ctx := context.Background()

		// Exhaust daily cap at 23:59:50Z.
		if _, err := guard.Reserve(ctx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/keywords_data/google_ads/search_volume/live",
			Operation:    string(external.OperationKeywordsAdsSearchVolume),
			RequestID:    "req-day1-1",
			EstimatedUSD: 0.09,
		}); err != nil {
			t.Fatalf("[%s] day1 Reserve: %v", backend, err)
		}
		if _, err := guard.Reserve(ctx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Operation:    string(external.OperationLabsDomainRankOverview),
			RequestID:    "req-day1-2",
			EstimatedUSD: 0.01212,
		}); !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("[%s] day1 second Reserve = %v, want ErrBudgetExceeded", backend, err)
		}
		var dailyBE *external.BudgetExceededError
		if err := guard.CheckBudget(ctx, string(external.OperationLabsDomainRankOverview), 0.01212); !errors.Is(err, domain.ErrBudgetExceeded) || !errors.As(err, &dailyBE) || dailyBE.Scope != "daily" {
			t.Fatalf("[%s] day1 CheckBudget daily cap = %v, want BudgetExceededError{Scope: daily}", backend, err)
		}

		// Advance clock 20s across UTC midnight (2026-11-25T00:00:10Z).
		clk.Advance(20 * time.Second)

		resDay2, err := guard.Reserve(ctx, external.ReserveRequest{
			Provider:     "dataforseo",
			Endpoint:     "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Operation:    string(external.OperationLabsDomainRankOverview),
			RequestID:    "req-day2-1",
			EstimatedUSD: 0.01212,
		})
		if err != nil || resDay2 == nil {
			t.Fatalf("[%s] day2 Reserve after UTC midnight rollover failed: %v", backend, err)
		}

		summary, err := guard.Summary(ctx, external.BudgetSummaryQuery{Limit: 10})
		if err != nil {
			t.Fatalf("[%s] day2 Summary: %v", backend, err)
		}
		if summary.UTCDay != "2026-11-25" {
			t.Fatalf("[%s] UTCDay = %q, want 2026-11-25", backend, summary.UTCDay)
		}
		assertFloatEqual(t, backend+"_day2_spend", summary.TodaySpendUSD, 0.01212)
		assertFloatEqual(t, backend+"_rolling_30d_spend", summary.Rolling30dSpendUSD, 0.10212)

		// Invalid amounts (negative, NaN, +Inf, -Inf) must return domain.ErrValidation.
		for _, bad := range []float64{-0.01, math.NaN(), math.Inf(1), math.Inf(-1)} {
			if _, err := guard.Reserve(ctx, external.ReserveRequest{
				Provider:     "dataforseo",
				Endpoint:     "/v3/test",
				Operation:    string(external.OperationLighthouseLive),
				RequestID:    "req-bad-est",
				EstimatedUSD: bad,
			}); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("[%s] Reserve(EstimatedUSD=%v) err = %v, want domain.ErrValidation", backend, bad, err)
			}
			if err := guard.CheckBudget(ctx, string(external.OperationLighthouseLive), bad); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("[%s] CheckBudget(%v) err = %v, want domain.ErrValidation", backend, bad, err)
			}
			badMaxCtx := external.WithMaxCostUSD(ctx, bad)
			if _, err := guard.Reserve(badMaxCtx, external.ReserveRequest{
				Provider:     "dataforseo",
				Endpoint:     "/v3/test",
				Operation:    string(external.OperationLighthouseLive),
				RequestID:    "req-bad-max",
				EstimatedUSD: 0.005,
			}); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("[%s] Reserve(MaxCostUSD=%v) err = %v, want domain.ErrValidation", backend, bad, err)
			}
			if err := guard.Settle(ctx, resDay2, external.Settlement{ActualUSD: bad}); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("[%s] Settle(ActualUSD=%v) err = %v, want domain.ErrValidation", backend, bad, err)
			}
		}
	})
}
