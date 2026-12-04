package rank_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/app/rank"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func nKeywords(n int, prefix string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return out
}

func TestEstimateCost_ExactCeilingsAndOperators(t *testing.T) {
	cases := []struct {
		name      string
		keywords  []string
		devices   string
		depth     int
		wantUSD   float64
		wantCreds int
		wantTasks int
	}{
		{"one keyword desktop depth 10", []string{"crm"}, rank.DeviceDesktop, 10, 0.0024, 3, 1},
		{"ten keywords both depth 20", nKeywords(10, "kw"), rank.DevicesBoth, 20, 0.0660, 66, 20},
		{"site operator 5x", []string{"site:example.com"}, rank.DeviceDesktop, 10, 0.0120, 12, 1},
		{"depth 50 single read 0.0030", []string{"crm"}, rank.DeviceMobile, 50, 2 * 0.0030, 6, 1},
		{"depth 100 single read 0.00525", []string{"crm"}, rank.DeviceMobile, 100, 2 * 0.00525, 11, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			est, err := rank.EstimateCostUSD(tc.keywords, tc.devices, tc.depth, rank.IntervalManual)
			if err != nil {
				t.Fatalf("EstimateCostUSD: %v", err)
			}
			if est.EstimatedCostUSD != tc.wantUSD {
				t.Errorf("EstimatedCostUSD = %v, want %v", est.EstimatedCostUSD, tc.wantUSD)
			}
			if est.EstimatedCostCredits != tc.wantCreds {
				t.Errorf("EstimatedCostCredits = %d, want %d", est.EstimatedCostCredits, tc.wantCreds)
			}
			if est.TotalTasks != tc.wantTasks {
				t.Errorf("TotalTasks = %d, want %d", est.TotalTasks, tc.wantTasks)
			}
			if est.MaxReads != 2 {
				t.Errorf("MaxReads = %d, want 2", est.MaxReads)
			}
			if est.KeywordCount != len(tc.keywords) {
				t.Errorf("KeywordCount = %d, want %d", est.KeywordCount, len(tc.keywords))
			}
		})
	}

	t.Run("devices count", func(t *testing.T) {
		est, err := rank.EstimateCostUSD(nKeywords(10, "kw"), rank.DevicesBoth, 20, rank.IntervalManual)
		if err != nil {
			t.Fatalf("EstimateCostUSD: %v", err)
		}
		if est.DevicesCount != 2 {
			t.Errorf("DevicesCount = %d, want 2", est.DevicesCount)
		}
	})

	for _, bad := range []struct {
		name    string
		devices string
		depth   int
	}{
		{"depth 15", rank.DeviceDesktop, 15},
		{"depth 110", rank.DeviceDesktop, 110},
		{"depth 0", rank.DeviceDesktop, 0},
		{"tablet", "tablet", 10},
	} {
		t.Run("rejects "+bad.name, func(t *testing.T) {
			_, err := rank.EstimateCostUSD([]string{"crm"}, bad.devices, bad.depth, rank.IntervalManual)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("err = %v, want ErrValidation", err)
			}
		})
	}

	t.Run("rejects unknown interval", func(t *testing.T) {
		_, err := rank.EstimateCostUSD([]string{"crm"}, rank.DeviceDesktop, 10, "hourly")
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want ErrValidation", err)
		}
	})
}

func TestCredits_NoFloatNoiseCeiling(t *testing.T) {
	for _, tc := range []struct {
		usd  float64
		want int
	}{
		{0, 0},
		{-1, 0},
		{0.0660, 66},
		{0.0024, 3},
		{0.033 * 2, 66},
		{0.00165 * 40, 66},
		{0.001, 1},
		{0.001001, 2},
		{0.0010000004, 1}, // below the 6-decimal scale, rounded away
		{2.625, 2625},
	} {
		if got := rank.Credits(tc.usd); got != tc.want {
			t.Errorf("Credits(%v) = %d, want %d", tc.usd, got, tc.want)
		}
	}
}

func TestEstimateCost_BatchesKeywordMajorAndMonthlyProjection(t *testing.T) {
	t.Run("keyword-major expansion", func(t *testing.T) {
		refs := make([]rank.KeywordRef, 60)
		for i := range refs {
			refs[i] = rank.KeywordRef{ID: uuid.New(), Keyword: fmt.Sprintf("k%d", i)}
		}
		tasks := rank.ExpandTasks(refs, rank.DevicesBoth)
		if len(tasks) != 120 {
			t.Fatalf("len(tasks) = %d, want 120", len(tasks))
		}
		for i, task := range tasks {
			ref := refs[i/2]
			wantDevice := rank.DeviceDesktop
			if i%2 == 1 {
				wantDevice = rank.DeviceMobile
			}
			if task.KeywordID != ref.ID || task.Keyword != ref.Keyword || task.Device != wantDevice || task.TaskID != "" {
				t.Fatalf("tasks[%d] = %+v, want %s/%s", i, task, ref.Keyword, wantDevice)
			}
		}

		single := rank.ExpandTasks(refs[:2], rank.DeviceMobile)
		if len(single) != 2 || single[0].Device != rank.DeviceMobile || single[1].Keyword != "k1" {
			t.Fatalf("mobile expansion = %+v", single)
		}
		if got := rank.ExpandTasks(refs[:2], "tablet"); len(got) != 0 {
			t.Fatalf("unknown devices expansion = %+v, want empty", got)
		}
	})

	t.Run("batches of 100 then 20", func(t *testing.T) {
		est, err := rank.EstimateCostUSD(nKeywords(60, "k"), rank.DevicesBoth, 20, rank.IntervalManual)
		if err != nil {
			t.Fatalf("EstimateCostUSD: %v", err)
		}
		if est.TotalTasks != 120 {
			t.Errorf("TotalTasks = %d, want 120", est.TotalTasks)
		}
		if want := rank.RoundCostUSD(100 * 0.00165); est.MaxBatchUSD != want {
			t.Errorf("MaxBatchUSD = %v, want %v", est.MaxBatchUSD, want)
		}
		if want := 0.396; est.EstimatedCostUSD != want { // 120 * 0.00165 * 2
			t.Errorf("EstimatedCostUSD = %v, want %v", est.EstimatedCostUSD, want)
		}
	})

	t.Run("operator keyword lands in the larger batch", func(t *testing.T) {
		kws := nKeywords(101, "k")
		kws[100] = "site:example.com"
		est, err := rank.EstimateCostUSD(kws, rank.DeviceDesktop, 10, rank.IntervalManual)
		if err != nil {
			t.Fatalf("EstimateCostUSD: %v", err)
		}
		// batch 1: 100 x 0.0012 = 0.12; batch 2: 1 operator x 0.0012 x 5 = 0.006.
		if est.MaxBatchUSD != 0.12 {
			t.Errorf("MaxBatchUSD = %v, want 0.12", est.MaxBatchUSD)
		}
		if est.EstimatedCostUSD != 0.252 {
			t.Errorf("EstimatedCostUSD = %v, want 0.252", est.EstimatedCostUSD)
		}
	})

	for _, tc := range []struct {
		interval string
		want     *float64
	}{
		{rank.IntervalWeekly, ptrF(0.264)},
		{rank.IntervalDaily, ptrF(1.98)},
		{rank.IntervalMonthly, ptrF(0.066)},
		{rank.IntervalManual, nil},
	} {
		t.Run("monthly projection "+tc.interval, func(t *testing.T) {
			est, err := rank.EstimateCostUSD(nKeywords(10, "kw"), rank.DevicesBoth, 20, tc.interval)
			if err != nil {
				t.Fatalf("EstimateCostUSD: %v", err)
			}
			switch {
			case tc.want == nil && est.MonthlyProjectionUSD != nil:
				t.Fatalf("MonthlyProjectionUSD = %v, want nil", *est.MonthlyProjectionUSD)
			case tc.want != nil && (est.MonthlyProjectionUSD == nil || *est.MonthlyProjectionUSD != *tc.want):
				t.Fatalf("MonthlyProjectionUSD = %v, want %v", est.MonthlyProjectionUSD, *tc.want)
			}
		})
	}

	t.Run("devices helper", func(t *testing.T) {
		if got := rank.DevicesFor(rank.DevicesBoth); len(got) != 2 || got[0] != rank.DeviceDesktop || got[1] != rank.DeviceMobile {
			t.Errorf("DevicesFor(both) = %v", got)
		}
		if got := rank.DevicesFor(rank.DeviceMobile); len(got) != 1 || got[0] != rank.DeviceMobile {
			t.Errorf("DevicesFor(mobile) = %v", got)
		}
		if got := rank.DevicesFor("tablet"); got != nil {
			t.Errorf("DevicesFor(tablet) = %v, want nil", got)
		}
	})
}

func ptrF(v float64) *float64 { return &v }

type fakeBudget struct {
	remaining  float64
	checkErr   error
	checkOps   []string
	checkUSD   []float64
	summaryQ   []external.BudgetSummaryQuery
	summaryErr error
}

func (f *fakeBudget) CheckBudget(_ context.Context, op string, usd float64) error {
	f.checkOps = append(f.checkOps, op)
	f.checkUSD = append(f.checkUSD, usd)
	return f.checkErr
}

func (f *fakeBudget) Summary(_ context.Context, q external.BudgetSummaryQuery) (external.BudgetSummary, error) {
	f.summaryQ = append(f.summaryQ, q)
	return external.BudgetSummary{RemainingDailyUSD: f.remaining}, f.summaryErr
}

func TestEnforceBudgetGuards_ThreeGuards(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.New()

	big, err := rank.EstimateCostUSD(nKeywords(1000, "kw"), rank.DeviceDesktop, 10, rank.IntervalManual)
	if err != nil {
		t.Fatalf("EstimateCostUSD: %v", err)
	}
	if big.EstimatedCostUSD != 2.40 || big.MaxBatchUSD != 0.12 {
		t.Fatalf("estimate = %v total / %v batch, want 2.40 / 0.12", big.EstimatedCostUSD, big.MaxBatchUSD)
	}

	t.Run("multi-batch over single-call limit passes", func(t *testing.T) {
		fb := &fakeBudget{remaining: 10}
		if err := rank.EnforceBudgetGuards(ctx, fb, projectID, big, nil); err != nil {
			t.Fatalf("EnforceBudgetGuards: %v", err)
		}
		if len(fb.checkUSD) != 1 || fb.checkUSD[0] != 0.12 || fb.checkOps[0] != string(external.OperationSERPRankCheckTaskPost) {
			t.Fatalf("CheckBudget calls = %v %v, want one call (serp.rank_check_task_post, 0.12)", fb.checkOps, fb.checkUSD)
		}
		if len(fb.summaryQ) != 1 || fb.summaryQ[0].ProjectID != nil {
			t.Fatalf("Summary queries = %+v, want one unfiltered query", fb.summaryQ)
		}
	})

	t.Run("caller ceiling", func(t *testing.T) {
		fb := &fakeBudget{remaining: 10}
		maxCost := 1.00
		err := rank.EnforceBudgetGuards(ctx, fb, projectID, big, &maxCost)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want ErrValidation", err)
		}
		if len(fb.summaryQ) != 0 || len(fb.checkUSD) != 0 {
			t.Fatalf("budget consulted before the caller ceiling: %d summaries, %d checks", len(fb.summaryQ), len(fb.checkUSD))
		}
	})

	t.Run("caller ceiling equal to estimate passes", func(t *testing.T) {
		fb := &fakeBudget{remaining: 10}
		maxCost := 2.40
		if err := rank.EnforceBudgetGuards(ctx, fb, projectID, big, &maxCost); err != nil {
			t.Fatalf("EnforceBudgetGuards: %v", err)
		}
	})

	t.Run("caller ceiling compares USD", func(t *testing.T) {
		// Spec 3.2 guard 1 compares max_cost_usd in USD: round6 absorbs float noise, but a
		// sub-credit shortfall (2.3995 against 2.40) still refuses.
		noisy := 2.4 - 1e-12
		if err := rank.EnforceBudgetGuards(ctx, &fakeBudget{remaining: 10}, projectID, big, &noisy); err != nil {
			t.Fatalf("max %v: %v, want pass (float noise)", noisy, err)
		}
		maxCost := 2.3995
		if err := rank.EnforceBudgetGuards(ctx, &fakeBudget{remaining: 10}, projectID, big, &maxCost); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("max 2.3995 err = %v, want ErrValidation", err)
		}
	})

	t.Run("daily headroom", func(t *testing.T) {
		fb := &fakeBudget{remaining: 1.00}
		err := rank.EnforceBudgetGuards(ctx, fb, projectID, big, nil)
		if !errors.Is(err, domain.ErrBudgetExceeded) {
			t.Fatalf("err = %v, want ErrBudgetExceeded", err)
		}
		if len(fb.checkUSD) != 0 {
			t.Fatalf("CheckBudget called after daily headroom failure: %v", fb.checkUSD)
		}
	})

	t.Run("summary error is returned", func(t *testing.T) {
		sentinel := errors.New("summary down")
		fb := &fakeBudget{summaryErr: sentinel}
		if err := rank.EnforceBudgetGuards(ctx, fb, projectID, big, nil); !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want summary error", err)
		}
	})

	t.Run("oversized batch returns CheckBudget error unchanged", func(t *testing.T) {
		est, err := rank.EstimateCostUSD(nKeywords(100, "site:example.com/p"), rank.DeviceDesktop, 100, rank.IntervalManual)
		if err != nil {
			t.Fatalf("EstimateCostUSD: %v", err)
		}
		if est.MaxBatchUSD != 2.625 {
			t.Fatalf("MaxBatchUSD = %v, want 2.625", est.MaxBatchUSD)
		}
		sentinel := fmt.Errorf("%w: single call limit", domain.ErrBudgetExceeded)
		fb := &fakeBudget{remaining: 100, checkErr: sentinel}
		got := rank.EnforceBudgetGuards(ctx, fb, projectID, est, nil)
		if got != sentinel { // identity is the contract: the error is returned unchanged
			t.Fatalf("err = %v, want the CheckBudget error unchanged", got)
		}
		if len(fb.checkUSD) != 1 || fb.checkUSD[0] != 2.625 {
			t.Fatalf("CheckBudget calls = %v, want [2.625]", fb.checkUSD)
		}
	})
}

type staticSettings struct{ s external.RuntimeSettings }

func (s staticSettings) ResolveExternalSettings(context.Context) (external.RuntimeSettings, error) {
	return s.s, nil
}

// TestEnforceBudgetGuards_DailyHeadroomIsGlobal pins R30-F3: the daily limit is global,
// so spend recorded under another project consumes the headroom guard 2 checks.
func TestEnforceBudgetGuards_DailyHeadroomIsGlobal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })

	projSvc := projects.NewService(sqlite.NewProjectRepository(sdb))
	projA, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Project A"})
	if err != nil {
		t.Fatalf("Create A: %v", err)
	}
	projB, err := projSvc.Create(ctx, projects.CreateProjectInput{Name: "Project B"})
	if err != nil {
		t.Fatalf("Create B: %v", err)
	}

	clk := fakeclock.New(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC))
	guard := external.NewBudgetGuard(sqlite.NewSpendLedgerStore(sdb), staticSettings{external.RuntimeSettings{
		DataForSEOLogin:    "test-login@example.com",
		DataForSEOPassword: "test-password",
		SingleCallUSDLimit: 2.00,
		DailyUSDLimit:      2.50,
	}}, external.WithBudgetClock(clk.Now))

	est, err := rank.EstimateCostUSD(nKeywords(1000, "kw"), rank.DeviceDesktop, 10, rank.IntervalManual)
	if err != nil {
		t.Fatalf("EstimateCostUSD: %v", err)
	}

	// Baseline: with an empty ledger the 2.40 estimate fits the 2.50 daily limit.
	if err := rank.EnforceBudgetGuards(ctx, guard, projA.ID, est, nil); err != nil {
		t.Fatalf("baseline EnforceBudgetGuards: %v", err)
	}

	res, err := guard.Reserve(ctx, external.ReserveRequest{
		ProjectID:    &projB.ID,
		Provider:     "dataforseo",
		Endpoint:     "/v3/serp/google/organic/task_post",
		Operation:    string(external.OperationSERPRankCheckTaskPost),
		RequestID:    "req-other-project",
		EstimatedUSD: 1.50,
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := guard.Settle(ctx, res, external.Settlement{ActualUSD: 1.50}); err != nil {
		t.Fatalf("Settle: %v", err)
	}

	// Project A has no spend of its own; a project-filtered summary would still show 2.50.
	err = rank.EnforceBudgetGuards(ctx, guard, projA.ID, est, nil)
	if !errors.Is(err, domain.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded from global daily headroom", err)
	}
}
