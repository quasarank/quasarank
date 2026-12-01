package domain

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// SpendLedgerEntry represents a single persisted row in spend_ledger.
type SpendLedgerEntry struct {
	ID                  uuid.UUID  `json:"id"`
	ProjectID           *uuid.UUID `json:"project_id"`
	Provider            string     `json:"provider"`
	Endpoint            string     `json:"endpoint"`
	Operation           string     `json:"operation"`
	Channel             string     `json:"channel"`
	EstimatedUSD        float64    `json:"estimated_usd"`
	ActualUSD           *float64   `json:"actual_usd"`
	ChargedOnParseError bool       `json:"charged_on_parse_error"`
	HTTPStatus          *int       `json:"http_status"`
	UpstreamStatusCode  *int       `json:"upstream_status_code"`
	RequestID           string     `json:"request_id"`
	IdempotencyKey      *string    `json:"idempotency_key,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
}

// ReservePaidParams holds inputs for an atomic paid reservation in spend_ledger.
type ReservePaidParams struct {
	ProjectID          *uuid.UUID
	Provider           string
	Endpoint           string
	Operation          string
	RequestID          string
	IdempotencyKey     *string
	EstimatedMicroUSD  int64
	DailyLimitMicroUSD int64
	UTCDayStart        time.Time
	CreatedAt          time.Time
}

// ReservePaidResult holds the persisted reservation ID and post-reservation
// UTC-day effective spend in integer micro-dollars.
type ReservePaidResult struct {
	ID                     uuid.UUID
	TodayEffectiveMicroUSD int64
}

// SettlePaidParams holds settlement updates applied to an existing paid row.
type SettlePaidParams struct {
	ActualMicroUSD      int64
	ChargedOnParseError bool
	HTTPStatus          *int
	UpstreamStatusCode  *int
}

// RecordFreeParams holds inputs for recording a zero-cost free channel call.
type RecordFreeParams struct {
	ProjectID          *uuid.UUID
	Provider           string
	Endpoint           string
	Operation          string
	RequestID          string
	HTTPStatus         *int
	UpstreamStatusCode *int
	CreatedAt          time.Time
}

// TodaySpendTotals holds exact micro-dollar spend totals and call counts for a UTC day.
type TodaySpendTotals struct {
	SettledMicroUSD   int64
	ReservedMicroUSD  int64
	EffectiveMicroUSD int64
	PaidCallCount     int
	FreeCallCount     int
}

// ProviderSpendTotal holds exact micro-dollar rolling spend grouped by provider.
type ProviderSpendTotal struct {
	Provider      string
	SpendMicroUSD int64
	CallCount     int
}

// LedgerListFilter scopes paginated queries over spend_ledger.
type LedgerListFilter struct {
	ProjectID *uuid.UUID
	Provider  string
	Channel   string
	Limit     int
	Offset    int
}

// SpendLedgerStore is the dual-backend persistence port for spend_ledger.
type SpendLedgerStore interface {
	ReservePaid(ctx context.Context, p ReservePaidParams) (ReservePaidResult, error)
	SettlePaid(ctx context.Context, id uuid.UUID, p SettlePaidParams) error
	RecordFree(ctx context.Context, p RecordFreeParams) (uuid.UUID, error)
	TodaySpend(ctx context.Context, utcDayStart time.Time, projectID *uuid.UUID) (TodaySpendTotals, error)
	RollingSpend(ctx context.Context, since time.Time, projectID *uuid.UUID) (totalMicro int64, byProvider []ProviderSpendTotal, err error)
	ListEntries(ctx context.Context, filter LedgerListFilter) ([]SpendLedgerEntry, int, error)
}
