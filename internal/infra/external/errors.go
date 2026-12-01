package external

import (
	"fmt"
	"strings"

	"github.com/quasarank/quasarank/internal/domain"
)

// CostEstimateReport carries dry-run cost and budget headroom details for a paid call.
type CostEstimateReport struct {
	Operation             string  `json:"operation"`
	Provider              string  `json:"provider"`
	Endpoint              string  `json:"endpoint"`
	EstimatedUSD          float64 `json:"estimated_usd"`
	SingleCallLimitUSD    float64 `json:"single_call_limit_usd"`
	DailyLimitUSD         float64 `json:"daily_limit_usd"`
	TodaySpendUSD         float64 `json:"today_spend_usd"`
	RemainingDailyUSD     float64 `json:"remaining_daily_usd"`
	WouldExceedSingleCall bool    `json:"would_exceed_single_call"`
	WouldExceedDaily      bool    `json:"would_exceed_daily"`
}

// ChargedTaskError represents a DataForSEO task failure or decode error after billing.
// Returned when DataForSEO returned a task failure or downstream decoding failed AFTER upstream billed cost > 0.
type ChargedTaskError struct {
	Endpoint           string
	TaskID             string
	CostUSD            float64
	HTTPStatus         int
	UpstreamStatusCode int
	StatusMessage      string
	IsInvalidField     bool
	InvalidFieldName   string
	ParseError         bool
	Sentinel           error // ErrExternalUnavailable | ErrValidation (cost==0 invalid field) | ErrInvalidResponse
	Cause              error
}

// Error formats a secret-free summary of the billed upstream task or decode failure.
func (e *ChargedTaskError) Error() string {
	if e == nil {
		return "charged task error"
	}
	var b strings.Builder
	if e.ParseError {
		b.WriteString("charged upstream parse failure")
	} else {
		b.WriteString("charged upstream task failure")
	}
	if e.Endpoint != "" {
		fmt.Fprintf(&b, " on %s", e.Endpoint)
	}
	if e.TaskID != "" {
		fmt.Fprintf(&b, " (task %s)", e.TaskID)
	}
	fmt.Fprintf(&b, " [cost=$%.6f, http=%d, upstream=%d]", e.CostUSD, e.HTTPStatus, e.UpstreamStatusCode)
	if msg := strings.TrimSpace(e.StatusMessage); msg != "" {
		fmt.Fprintf(&b, ": %s", msg)
	}
	if e.Cause != nil {
		fmt.Fprintf(&b, ": %v", e.Cause)
	}
	return b.String()
}

// Unwrap returns the canonical domain sentinel (or underlying cause when Sentinel is unset).
func (e *ChargedTaskError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Sentinel != nil {
		return e.Sentinel
	}
	if e.Cause != nil {
		return e.Cause
	}
	if e.ParseError {
		return domain.ErrInvalidResponse
	}
	return domain.ErrExternalUnavailable
}

// BudgetExceededError carries actionable limit details when BudgetGuard rejects a paid call Fail-Closed.
type BudgetExceededError struct {
	Scope             string // "single_call" | "daily" | "max_cost_override"
	Operation         string
	EstimatedUSD      float64
	LimitUSD          float64
	TodaySpendUSD     float64
	RemainingDailyUSD float64
}

// Error formats an actionable fail-closed budget refusal message.
func (e *BudgetExceededError) Error() string {
	if e == nil {
		return domain.ErrBudgetExceeded.Error()
	}
	if e.Scope == "daily" {
		return fmt.Sprintf(
			"budget exceeded (%s) for %s: estimated $%.6f exceeds remaining daily budget $%.6f (today $%.6f / limit $%.6f)",
			e.Scope, e.Operation, e.EstimatedUSD, e.RemainingDailyUSD, e.TodaySpendUSD, e.LimitUSD,
		)
	}
	return fmt.Sprintf(
		"budget exceeded (%s) for %s: estimated $%.6f exceeds limit $%.6f",
		e.Scope, e.Operation, e.EstimatedUSD, e.LimitUSD,
	)
}

// Unwrap returns domain.ErrBudgetExceeded.
func (e *BudgetExceededError) Unwrap() error {
	if e == nil {
		return nil
	}
	return domain.ErrBudgetExceeded
}

// EstimateOnlyError wraps domain.ErrEstimateOnly with structured dry-run cost details.
type EstimateOnlyError struct {
	Estimate CostEstimateReport
}

// Error formats a concise dry-run cost estimate summary.
func (e *EstimateOnlyError) Error() string {
	if e == nil {
		return domain.ErrEstimateOnly.Error()
	}
	return fmt.Sprintf(
		"estimate only for %s: estimated $%.6f (today $%.6f / daily limit $%.6f, remaining $%.6f)",
		e.Estimate.Operation,
		e.Estimate.EstimatedUSD,
		e.Estimate.TodaySpendUSD,
		e.Estimate.DailyLimitUSD,
		e.Estimate.RemainingDailyUSD,
	)
}

// Unwrap returns domain.ErrEstimateOnly.
func (e *EstimateOnlyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return domain.ErrEstimateOnly
}
