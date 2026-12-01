package external

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const defaultSettleTimeout = 5 * time.Second

type callOptionsContextKey struct{}

// CallOptions carries per-invocation attribution and cost-control hooks via context.
type CallOptions struct {
	ProjectID      *uuid.UUID
	EstimateOnly   bool     // Dry-run: computes cost + headroom, writes 0 rows, makes 0 HTTP calls
	MaxCostUSD     *float64 // Optional per-invocation cap tightening QUASARANK_BUDGET_SINGLE_CALL_USD_LIMIT
	IdempotencyKey string   // Optional unique key rejecting duplicate paid reservations
}

func cloneCallOptions(opts CallOptions) CallOptions {
	out := opts
	if opts.ProjectID != nil {
		id := *opts.ProjectID
		out.ProjectID = &id
	}
	if opts.MaxCostUSD != nil {
		v := *opts.MaxCostUSD
		out.MaxCostUSD = &v
	}
	return out
}

// WithCallOptions stores a copy of opts on ctx.
func WithCallOptions(ctx context.Context, opts CallOptions) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, callOptionsContextKey{}, cloneCallOptions(opts))
}

// CallOptionsFromContext retrieves a defensive copy of CallOptions stored on ctx.
func CallOptionsFromContext(ctx context.Context) CallOptions {
	if ctx == nil {
		return CallOptions{}
	}
	if v, ok := ctx.Value(callOptionsContextKey{}).(CallOptions); ok {
		return cloneCallOptions(v)
	}
	return CallOptions{}
}

// WithProjectID attaches a project UUID attribution to ctx while preserving existing CallOptions.
func WithProjectID(ctx context.Context, projectID uuid.UUID) context.Context {
	opts := CallOptionsFromContext(ctx)
	id := projectID
	opts.ProjectID = &id
	return WithCallOptions(ctx, opts)
}

// WithEstimateOnly toggles dry-run estimation mode on ctx while preserving existing CallOptions.
func WithEstimateOnly(ctx context.Context, enabled bool) context.Context {
	opts := CallOptionsFromContext(ctx)
	opts.EstimateOnly = enabled
	return WithCallOptions(ctx, opts)
}

// WithMaxCostUSD attaches a per-invocation USD cost ceiling to ctx while preserving existing CallOptions.
func WithMaxCostUSD(ctx context.Context, maxUSD float64) context.Context {
	opts := CallOptionsFromContext(ctx)
	v := maxUSD
	opts.MaxCostUSD = &v
	return WithCallOptions(ctx, opts)
}

// WithIdempotencyKey attaches an idempotency key to ctx while preserving existing CallOptions.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	opts := CallOptionsFromContext(ctx)
	opts.IdempotencyKey = key
	return WithCallOptions(ctx, opts)
}

// BudgetOption configures optional dependencies on BudgetGuard.
type BudgetOption func(*BudgetGuard)

// WithBudgetClock overrides the UTC wall clock used for daily boundaries and timestamps.
func WithBudgetClock(now func() time.Time) BudgetOption {
	return func(g *BudgetGuard) {
		if now != nil {
			g.now = now
		}
	}
}

// ReserveRequest describes a paid external API call to pre-flight and reserve in spend_ledger.
type ReserveRequest struct {
	ProjectID      *uuid.UUID
	Provider       string
	Endpoint       string
	Operation      string
	RequestID      string
	IdempotencyKey string
	EstimatedUSD   float64
}

// Reservation represents an active paid reservation row awaiting settlement.
type Reservation struct {
	ID                uuid.UUID
	RequestID         string
	EstimatedUSD      float64
	EstimatedMicroUSD int64
	Provider          string
	Endpoint          string
	Operation         string
}

// Settlement carries the final actual cost and HTTP/upstream outcomes for a paid reservation.
type Settlement struct {
	ActualUSD           float64
	ChargedOnParseError bool
	HTTPStatus          *int
	UpstreamStatusCode  *int
}

// FreeLedgerEntry describes a zero-cost auxiliary channel call to record in spend_ledger.
type FreeLedgerEntry struct {
	ProjectID          *uuid.UUID
	Provider           string
	Endpoint           string
	Operation          string
	RequestID          string
	HTTPStatus         *int
	UpstreamStatusCode *int
}

// BudgetSummaryQuery filters and paginates a BudgetGuard.Summary request.
type BudgetSummaryQuery struct {
	ProjectID *uuid.UUID
	Provider  string
	Channel   string
	Limit     int
	Offset    int
}

// DataForSEOReadiness describes redacted DataForSEO direct configuration state.
type DataForSEOReadiness struct {
	Configured bool   `json:"configured"`
	Mode       string `json:"mode"` // "direct" | "none"
}

// OpenRouterReadiness describes redacted OpenRouter / OpenAI-compatible LLM configuration state.
type OpenRouterReadiness struct {
	Configured bool   `json:"configured"`
	BaseURL    string `json:"base_url"`
	Model      string `json:"model"`
}

// ProviderReadiness groups redacted readiness badges for external providers.
type ProviderReadiness struct {
	DataForSEO DataForSEOReadiness `json:"dataforseo"`
	OpenRouter OpenRouterReadiness `json:"openrouter"`
}

// ProviderSpend30d summarizes rolling 30-day paid spend and call volume for one provider.
type ProviderSpend30d struct {
	Provider  string  `json:"provider"`
	SpendUSD  float64 `json:"spend_usd"`
	CallCount int     `json:"call_count"`
}

// BudgetSummary represents the canonical local budget and spend ledger summary response.
type BudgetSummary struct {
	UTCDay             string                    `json:"utc_day"`
	SingleCallUSDLimit float64                   `json:"single_call_usd_limit"`
	DailyUSDLimit      float64                   `json:"daily_usd_limit"`
	TodaySpendUSD      float64                   `json:"today_spend_usd"`
	TodaySettledUSD    float64                   `json:"today_settled_usd"`
	TodayReservedUSD   float64                   `json:"today_reserved_usd"`
	RemainingDailyUSD  float64                   `json:"remaining_daily_usd"`
	Rolling30dSpendUSD float64                   `json:"rolling_30d_spend_usd"`
	TodayPaidCallCount int                       `json:"today_paid_call_count"`
	TodayFreeCallCount int                       `json:"today_free_call_count"`
	Providers          ProviderReadiness         `json:"providers"`
	ByProvider30d      []ProviderSpend30d        `json:"by_provider_30d"`
	TotalEntries       int                       `json:"total_entries"`
	RecentEntries      []domain.SpendLedgerEntry `json:"recent_entries"`
}

// LedgerListQuery filters and paginates spend_ledger inspection queries.
type LedgerListQuery struct {
	ProjectID *uuid.UUID
	Provider  string
	Channel   string
	Limit     int
	Offset    int
}

// LedgerListPage holds one page of spend_ledger rows plus the total matching count.
type LedgerListPage struct {
	Entries []domain.SpendLedgerEntry `json:"entries"`
	Total   int                       `json:"total"`
}

// BudgetGuard enforces fail-closed local USD single-call and daily caps over domain.SpendLedgerStore.
type BudgetGuard struct {
	store    domain.SpendLedgerStore
	settings SettingsProvider
	now      func() time.Time
}

// NewBudgetGuard constructs a BudgetGuard backed by store and settings.
func NewBudgetGuard(store domain.SpendLedgerStore, settings SettingsProvider, opts ...BudgetOption) *BudgetGuard {
	g := &BudgetGuard{
		store:    store,
		settings: settings,
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g
}

func (g *BudgetGuard) nowUTC() time.Time {
	if g != nil && g.now != nil {
		return g.now().UTC()
	}
	return time.Now().UTC()
}

func utcStartOfDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func remainingMicro(dailyLimitMicro, todayEffectiveMicro int64) int64 {
	rem := dailyLimitMicro - todayEffectiveMicro
	if rem < 0 {
		return 0
	}
	return rem
}

func exceedsDailyCap(todayEffectiveMicro, estMicro, dailyLimitMicro int64) bool {
	return todayEffectiveMicro > dailyLimitMicro || estMicro > dailyLimitMicro-todayEffectiveMicro
}

func resolveEffectiveCaps(
	ctx context.Context,
	settingsProvider SettingsProvider,
	opts CallOptions,
) (effectiveSingleMicro int64, singleScope string, dailyLimitMicro int64, err error) {
	var (
		hasMaxCost   bool
		maxCostMicro int64
	)
	if opts.MaxCostUSD != nil {
		maxCostMicro, err = USDToMicro(*opts.MaxCostUSD)
		if err != nil {
			return 0, "", 0, fmt.Errorf("%w: invalid max_cost_usd", err)
		}
		hasMaxCost = true
	}
	settings, err := settingsProvider.ResolveExternalSettings(ctx)
	if err != nil {
		return 0, "", 0, err
	}
	singleLimitMicro, err := USDToMicro(settings.SingleCallUSDLimit)
	if err != nil {
		return 0, "", 0, fmt.Errorf("%w: invalid single_call_usd_limit", err)
	}
	dailyLimitMicro, err = USDToMicro(settings.DailyUSDLimit)
	if err != nil {
		return 0, "", 0, fmt.Errorf("%w: invalid daily_usd_limit", err)
	}

	effectiveSingleMicro = singleLimitMicro
	singleScope = "single_call"
	if hasMaxCost && maxCostMicro < effectiveSingleMicro {
		effectiveSingleMicro = maxCostMicro
		singleScope = "max_cost_override"
	}
	return effectiveSingleMicro, singleScope, dailyLimitMicro, nil
}

func buildProviderReadiness(settings RuntimeSettings) ProviderReadiness {
	login := strings.TrimSpace(settings.DataForSEOLogin)
	password := strings.TrimSpace(settings.DataForSEOPassword)

	dfs := DataForSEOReadiness{Configured: false, Mode: "none"}
	if login != "" && password != "" {
		dfs = DataForSEOReadiness{Configured: true, Mode: "direct"}
	}

	openRouterBaseURL := strings.TrimSpace(settings.OpenRouterBaseURL)
	if openRouterBaseURL == "" {
		openRouterBaseURL = config.DefaultOpenRouterBaseURL
	}
	openRouterModel := strings.TrimSpace(settings.OpenRouterModel)
	if openRouterModel == "" {
		openRouterModel = DefaultOpenRouterModel
	}

	return ProviderReadiness{
		DataForSEO: dfs,
		OpenRouter: OpenRouterReadiness{
			Configured: strings.TrimSpace(settings.OpenRouterAPIKey) != "",
			BaseURL:    openRouterBaseURL,
			Model:      openRouterModel,
		},
	}
}

// CheckBudget performs a non-mutating pre-flight admission check (honoring --estimate-only,
// --max-cost-usd, single-call cap, and daily headroom) without writing to spend_ledger.
func (g *BudgetGuard) CheckBudget(ctx context.Context, operation string, totalEstimatedUSD float64) error {
	if g == nil || g.store == nil || g.settings == nil {
		return fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	estMicro, err := USDToMicro(totalEstimatedUSD)
	if err != nil {
		return fmt.Errorf("%w: invalid estimated_usd", err)
	}
	opts := CallOptionsFromContext(ctx)
	effectiveSingleMicro, singleScope, dailyLimitMicro, err := resolveEffectiveCaps(ctx, g.settings, opts)
	if err != nil {
		return err
	}

	utcDayStart := utcStartOfDay(g.nowUTC())
	totals, err := g.store.TodaySpend(ctx, utcDayStart, nil)
	if err != nil {
		return err
	}
	remMicro := remainingMicro(dailyLimitMicro, totals.EffectiveMicroUSD)
	wouldExceedSingle := estMicro > effectiveSingleMicro
	wouldExceedDaily := exceedsDailyCap(totals.EffectiveMicroUSD, estMicro, dailyLimitMicro)

	if opts.EstimateOnly {
		return &EstimateOnlyError{
			Estimate: CostEstimateReport{
				Operation:             operation,
				EstimatedUSD:          MicroToUSD(estMicro),
				SingleCallLimitUSD:    MicroToUSD(effectiveSingleMicro),
				DailyLimitUSD:         MicroToUSD(dailyLimitMicro),
				TodaySpendUSD:         MicroToUSD(totals.EffectiveMicroUSD),
				RemainingDailyUSD:     MicroToUSD(remMicro),
				WouldExceedSingleCall: wouldExceedSingle,
				WouldExceedDaily:      wouldExceedDaily,
			},
		}
	}
	if wouldExceedSingle {
		return &BudgetExceededError{
			Scope:             singleScope,
			Operation:         operation,
			EstimatedUSD:      MicroToUSD(estMicro),
			LimitUSD:          MicroToUSD(effectiveSingleMicro),
			TodaySpendUSD:     MicroToUSD(totals.EffectiveMicroUSD),
			RemainingDailyUSD: MicroToUSD(remMicro),
		}
	}
	if wouldExceedDaily {
		return &BudgetExceededError{
			Scope:             "daily",
			Operation:         operation,
			EstimatedUSD:      MicroToUSD(estMicro),
			LimitUSD:          MicroToUSD(dailyLimitMicro),
			TodaySpendUSD:     MicroToUSD(totals.EffectiveMicroUSD),
			RemainingDailyUSD: MicroToUSD(remMicro),
		}
	}
	return nil
}

// Reserve atomically enforces single-call, --max-cost-usd, --estimate-only, and daily USD caps,
// inserting a pending paid reservation row into spend_ledger before any outbound network I/O.
func (g *BudgetGuard) Reserve(ctx context.Context, req ReserveRequest) (*Reservation, error) {
	if g == nil || g.store == nil || g.settings == nil {
		return nil, fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	estMicro, err := USDToMicro(req.EstimatedUSD)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid estimated_usd", err)
	}
	opts := CallOptionsFromContext(ctx)
	effectiveSingleMicro, singleScope, dailyLimitMicro, err := resolveEffectiveCaps(ctx, g.settings, opts)
	if err != nil {
		return nil, err
	}

	now := g.nowUTC()
	utcDayStart := utcStartOfDay(now)

	if opts.EstimateOnly {
		totals, err := g.store.TodaySpend(ctx, utcDayStart, nil)
		if err != nil {
			return nil, err
		}
		remMicro := remainingMicro(dailyLimitMicro, totals.EffectiveMicroUSD)
		return nil, &EstimateOnlyError{
			Estimate: CostEstimateReport{
				Operation:             req.Operation,
				Provider:              req.Provider,
				Endpoint:              req.Endpoint,
				EstimatedUSD:          MicroToUSD(estMicro),
				SingleCallLimitUSD:    MicroToUSD(effectiveSingleMicro),
				DailyLimitUSD:         MicroToUSD(dailyLimitMicro),
				TodaySpendUSD:         MicroToUSD(totals.EffectiveMicroUSD),
				RemainingDailyUSD:     MicroToUSD(remMicro),
				WouldExceedSingleCall: estMicro > effectiveSingleMicro,
				WouldExceedDaily:      exceedsDailyCap(totals.EffectiveMicroUSD, estMicro, dailyLimitMicro),
			},
		}
	}

	if estMicro > effectiveSingleMicro {
		todaySpendUSD := 0.0
		remainingDailyUSD := MicroToUSD(dailyLimitMicro)
		if totals, tErr := g.store.TodaySpend(ctx, utcDayStart, nil); tErr == nil {
			todaySpendUSD = MicroToUSD(totals.EffectiveMicroUSD)
			remainingDailyUSD = MicroToUSD(remainingMicro(dailyLimitMicro, totals.EffectiveMicroUSD))
		}
		return nil, &BudgetExceededError{
			Scope:             singleScope,
			Operation:         req.Operation,
			EstimatedUSD:      MicroToUSD(estMicro),
			LimitUSD:          MicroToUSD(effectiveSingleMicro),
			TodaySpendUSD:     todaySpendUSD,
			RemainingDailyUSD: remainingDailyUSD,
		}
	}

	projectID := req.ProjectID
	if projectID == nil {
		projectID = opts.ProjectID
	}
	idemStr := strings.TrimSpace(req.IdempotencyKey)
	if idemStr == "" {
		idemStr = strings.TrimSpace(opts.IdempotencyKey)
	}
	var idemPtr *string
	if idemStr != "" {
		idemPtr = &idemStr
	}
	requestID := strings.TrimSpace(req.RequestID)
	if requestID == "" {
		requestID = "req_" + uuid.NewString()
	}

	res, err := g.store.ReservePaid(ctx, domain.ReservePaidParams{
		ProjectID:          projectID,
		Provider:           req.Provider,
		Endpoint:           req.Endpoint,
		Operation:          req.Operation,
		RequestID:          requestID,
		IdempotencyKey:     idemPtr,
		EstimatedMicroUSD:  estMicro,
		DailyLimitMicroUSD: dailyLimitMicro,
		UTCDayStart:        utcDayStart,
		CreatedAt:          now,
	})
	if err != nil {
		if errors.Is(err, domain.ErrBudgetExceeded) {
			remMicro := remainingMicro(dailyLimitMicro, res.TodayEffectiveMicroUSD)
			return nil, &BudgetExceededError{
				Scope:             "daily",
				Operation:         req.Operation,
				EstimatedUSD:      MicroToUSD(estMicro),
				LimitUSD:          MicroToUSD(dailyLimitMicro),
				TodaySpendUSD:     MicroToUSD(res.TodayEffectiveMicroUSD),
				RemainingDailyUSD: MicroToUSD(remMicro),
			}
		}
		return nil, err
	}

	return &Reservation{
		ID:                res.ID,
		RequestID:         requestID,
		EstimatedUSD:      MicroToUSD(estMicro),
		EstimatedMicroUSD: estMicro,
		Provider:          req.Provider,
		Endpoint:          req.Endpoint,
		Operation:         req.Operation,
	}, nil
}

// Settle updates a paid reservation with its final actual cost and HTTP/upstream outcomes.
// Settlement executes with a detached 5-second timeout so caller context cancellation cannot skip accounting.
func (g *BudgetGuard) Settle(ctx context.Context, res *Reservation, settlement Settlement) error {
	if g == nil || g.store == nil {
		return fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	if res == nil {
		return fmt.Errorf("%w: reservation must not be nil", domain.ErrValidation)
	}
	actualMicro, err := USDToMicro(settlement.ActualUSD)
	if err != nil {
		return fmt.Errorf("%w: invalid actual_usd", err)
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), defaultSettleTimeout)
	defer cancel()

	return g.store.SettlePaid(settleCtx, res.ID, domain.SettlePaidParams{
		ActualMicroUSD:      actualMicro,
		ChargedOnParseError: settlement.ChargedOnParseError,
		HTTPStatus:          settlement.HTTPStatus,
		UpstreamStatusCode:  settlement.UpstreamStatusCode,
	})
}

// RecordFree appends a zero-cost auxiliary channel audit entry to spend_ledger.
func (g *BudgetGuard) RecordFree(ctx context.Context, entry FreeLedgerEntry) error {
	if g == nil || g.store == nil {
		return fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	opts := CallOptionsFromContext(ctx)
	projectID := entry.ProjectID
	if projectID == nil {
		projectID = opts.ProjectID
	}
	requestID := strings.TrimSpace(entry.RequestID)
	if requestID == "" {
		requestID = "req_" + uuid.NewString()
	}

	_, err := g.store.RecordFree(ctx, domain.RecordFreeParams{
		ProjectID:          projectID,
		Provider:           entry.Provider,
		Endpoint:           entry.Endpoint,
		Operation:          entry.Operation,
		RequestID:          requestID,
		HTTPStatus:         entry.HTTPStatus,
		UpstreamStatusCode: entry.UpstreamStatusCode,
		CreatedAt:          g.nowUTC(),
	})
	return err
}

// Summary aggregates UTC-day spend, rolling 30-day spend, redacted provider readiness, and recent ledger entries.
func (g *BudgetGuard) Summary(ctx context.Context, q BudgetSummaryQuery) (BudgetSummary, error) {
	if g == nil || g.store == nil || g.settings == nil {
		return BudgetSummary{}, fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	settings, err := g.settings.ResolveExternalSettings(ctx)
	if err != nil {
		return BudgetSummary{}, err
	}
	singleLimitMicro, err := USDToMicro(settings.SingleCallUSDLimit)
	if err != nil {
		return BudgetSummary{}, fmt.Errorf("%w: invalid single_call_usd_limit", err)
	}
	dailyLimitMicro, err := USDToMicro(settings.DailyUSDLimit)
	if err != nil {
		return BudgetSummary{}, fmt.Errorf("%w: invalid daily_usd_limit", err)
	}

	now := g.nowUTC()
	utcDayStart := utcStartOfDay(now)
	window30dStart := now.Add(-30 * 24 * time.Hour)

	totals, err := g.store.TodaySpend(ctx, utcDayStart, q.ProjectID)
	if err != nil {
		return BudgetSummary{}, err
	}
	rollingTotalMicro, byProviderRaw, err := g.store.RollingSpend(ctx, window30dStart, q.ProjectID)
	if err != nil {
		return BudgetSummary{}, err
	}
	entries, totalEntries, err := g.store.ListEntries(ctx, domain.LedgerListFilter{
		ProjectID: q.ProjectID,
		Provider:  q.Provider,
		Channel:   q.Channel,
		Limit:     q.Limit,
		Offset:    q.Offset,
	})
	if err != nil {
		return BudgetSummary{}, err
	}

	byProvider := make([]ProviderSpend30d, 0, len(byProviderRaw))
	for _, row := range byProviderRaw {
		byProvider = append(byProvider, ProviderSpend30d{
			Provider:  row.Provider,
			SpendUSD:  MicroToUSD(row.SpendMicroUSD),
			CallCount: row.CallCount,
		})
	}
	if entries == nil {
		entries = make([]domain.SpendLedgerEntry, 0)
	}

	return BudgetSummary{
		UTCDay:             now.Format("2006-01-02"),
		SingleCallUSDLimit: MicroToUSD(singleLimitMicro),
		DailyUSDLimit:      MicroToUSD(dailyLimitMicro),
		TodaySpendUSD:      MicroToUSD(totals.EffectiveMicroUSD),
		TodaySettledUSD:    MicroToUSD(totals.SettledMicroUSD),
		TodayReservedUSD:   MicroToUSD(totals.ReservedMicroUSD),
		RemainingDailyUSD:  MicroToUSD(remainingMicro(dailyLimitMicro, totals.EffectiveMicroUSD)),
		Rolling30dSpendUSD: MicroToUSD(rollingTotalMicro),
		TodayPaidCallCount: totals.PaidCallCount,
		TodayFreeCallCount: totals.FreeCallCount,
		Providers:          buildProviderReadiness(settings),
		ByProvider30d:      byProvider,
		TotalEntries:       totalEntries,
		RecentEntries:      entries,
	}, nil
}

// ListLedger returns a paginated page of spend_ledger rows ordered by created_at DESC, id DESC.
func (g *BudgetGuard) ListLedger(ctx context.Context, q LedgerListQuery) (LedgerListPage, error) {
	if g == nil || g.store == nil {
		return LedgerListPage{}, fmt.Errorf("%w: budget guard is not initialized", domain.ErrValidation)
	}
	entries, total, err := g.store.ListEntries(ctx, domain.LedgerListFilter{
		ProjectID: q.ProjectID,
		Provider:  q.Provider,
		Channel:   q.Channel,
		Limit:     q.Limit,
		Offset:    q.Offset,
	})
	if err != nil {
		return LedgerListPage{}, err
	}
	if entries == nil {
		entries = make([]domain.SpendLedgerEntry, 0)
	}
	return LedgerListPage{
		Entries: entries,
		Total:   total,
	}, nil
}
