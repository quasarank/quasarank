package rank

import (
	"context"
	"fmt"
	"math"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/external"
)

// BudgetReader is the slice of external.BudgetGuard the rank pre-flight needs.
type BudgetReader interface {
	CheckBudget(ctx context.Context, operation string, totalEstimatedUSD float64) error
	Summary(ctx context.Context, q external.BudgetSummaryQuery) (external.BudgetSummary, error)
}

// CostEstimate is the worst-case pre-flight estimate for one rank check (Spec 3.2).
// EstimatedCostUSD covers MaxReadsPerCheck reads of every (keyword, device) task;
// MaxBatchUSD is the single-read cost of the largest <= MaxTasksPerPost batch.
type CostEstimate struct {
	EstimatedCostUSD     float64  `json:"estimated_cost_usd"`
	EstimatedCostCredits int      `json:"estimated_cost_credits"`
	KeywordCount         int      `json:"keyword_count"`
	DevicesCount         int      `json:"devices_count"`
	TotalTasks           int      `json:"total_tasks"`
	MaxReads             int      `json:"max_reads"`
	MonthlyProjectionUSD *float64 `json:"monthly_projection_usd,omitempty"`
	MaxBatchUSD          float64  `json:"-"`
}

// runsPerMonth maps a schedule interval to the run count used for the monthly
// projection; manual has no projection.
var runsPerMonth = map[string]float64{
	IntervalDaily:   30,
	IntervalWeekly:  4,
	IntervalMonthly: 1,
}

// DevicesFor expands a devices selection into the per-task devices, desktop first.
// It returns nil for an unknown selection.
func DevicesFor(devices string) []string {
	switch devices {
	case DevicesBoth:
		return []string{DeviceDesktop, DeviceMobile}
	case DeviceDesktop:
		return []string{DeviceDesktop}
	case DeviceMobile:
		return []string{DeviceMobile}
	}
	return nil
}

// ExpandTasks expands keywords into one task per (keyword, device) in keyword-major
// order (k0/desktop, k0/mobile, k1/desktop, ...). TaskID stays empty until posted.
func ExpandTasks(keywords []KeywordRef, devices string) []PostedTask {
	devs := DevicesFor(devices)
	out := make([]PostedTask, 0, len(keywords)*len(devs))
	for _, kw := range keywords {
		for _, dev := range devs {
			out = append(out, PostedTask{KeywordID: kw.ID, Keyword: kw.Keyword, Device: dev})
		}
	}
	return out
}

// EstimateCostUSD returns the worst-case estimate for checking keywords on devices at
// depth: the external single-read estimate summed over MaxTasksPerPost batches of the
// keyword-major task list, times MaxReadsPerCheck. interval drives the monthly projection.
func EstimateCostUSD(keywords []string, devices string, depth int, interval string) (CostEstimate, error) {
	devs := DevicesFor(devices)
	if devs == nil {
		return CostEstimate{}, fmt.Errorf("%w: devices must be one of desktop, mobile or both, got %q", domain.ErrValidation, devices)
	}
	if err := ValidateSERPDepth(depth); err != nil {
		return CostEstimate{}, err
	}
	runs, scheduled := runsPerMonth[interval]
	if !scheduled && interval != IntervalManual {
		return CostEstimate{}, fmt.Errorf("%w: schedule_interval must be one of manual, daily, weekly or monthly, got %q", domain.ErrValidation, interval)
	}

	taskKeywords := make([]string, 0, len(keywords)*len(devs))
	for _, kw := range keywords {
		for range devs {
			taskKeywords = append(taskKeywords, kw)
		}
	}

	var oneRead, maxBatch float64
	for start := 0; start < len(taskKeywords); start += MaxTasksPerPost {
		end := min(start+MaxTasksPerPost, len(taskKeywords))
		batchUSD, err := external.EstimateCostUSD(external.OperationSERPRankCheckTaskPost, external.EstimateInput{
			Keywords: taskKeywords[start:end],
			Depth:    depth,
		})
		if err != nil {
			return CostEstimate{}, err
		}
		oneRead += batchUSD
		maxBatch = max(maxBatch, batchUSD)
	}

	total := round6(MaxReadsPerCheck * oneRead)
	est := CostEstimate{
		EstimatedCostUSD:     total,
		EstimatedCostCredits: Credits(total),
		KeywordCount:         len(keywords),
		DevicesCount:         len(devs),
		TotalTasks:           len(taskKeywords),
		MaxReads:             MaxReadsPerCheck,
		MaxBatchUSD:          round6(maxBatch),
	}
	if scheduled {
		est.MonthlyProjectionUSD = ptr(round6(total * runs))
	}
	return est, nil
}

// Credits converts USD to credits (1 credit = $0.001), rounding up: ceil(round6(usd)*1000).
// It works in integer micro-dollars so float noise never adds a credit to an exact value.
func Credits(usd float64) int {
	micro := int64(math.Round(usd * 1e6))
	if micro <= 0 {
		return 0
	}
	return int((micro + 999) / 1000)
}

// round6 rounds a USD amount to 6 decimals, the scale of the stored cost columns.
func round6(usd float64) float64 {
	return RoundCostUSD(usd)
}

// EnforceBudgetGuards runs the three pre-flight guards in order:
//  1. the caller ceiling maxCostUSD (domain.ErrValidation);
//  2. the global daily headroom from an unfiltered Summary (domain.ErrBudgetExceeded),
//     because the daily limit spans every project;
//  3. CheckBudget on the largest single batch, whose error is returned unchanged.
//
// projectID only labels the daily-headroom error.
func EnforceBudgetGuards(ctx context.Context, budget BudgetReader, projectID uuid.UUID, est CostEstimate, maxCostUSD *float64) error {
	if maxCostUSD != nil && est.EstimatedCostUSD > round6(*maxCostUSD) {
		return fmt.Errorf("%w: estimated cost $%.6f exceeds max_cost_usd $%.6f", domain.ErrValidation, est.EstimatedCostUSD, *maxCostUSD)
	}

	summary, err := budget.Summary(ctx, external.BudgetSummaryQuery{})
	if err != nil {
		return err
	}
	if est.EstimatedCostUSD > summary.RemainingDailyUSD {
		return fmt.Errorf("%w: rank check for project %s needs up to $%.6f but $%.6f of the daily budget remains",
			domain.ErrBudgetExceeded, projectID, est.EstimatedCostUSD, summary.RemainingDailyUSD)
	}

	return budget.CheckBudget(ctx, string(external.OperationSERPRankCheckTaskPost), est.MaxBatchUSD)
}

func ptr[T any](v T) *T {
	return &v
}
