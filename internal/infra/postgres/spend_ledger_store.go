package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/quasarank/quasarank/internal/domain"
)

// AdvisoryLockBudget serializes daily paid budget reservation checks across
// concurrent goroutines and processes in PostgreSQL.
const AdvisoryLockBudget int64 = 0x5153524B00000010

// SpendLedgerStore implements domain.SpendLedgerStore over PostgreSQL public.spend_ledger.
type SpendLedgerStore struct {
	pool *pgxpool.Pool
}

var _ domain.SpendLedgerStore = (*SpendLedgerStore)(nil)

// NewSpendLedgerStore constructs a PostgreSQL-backed domain.SpendLedgerStore.
func NewSpendLedgerStore(pool *pgxpool.Pool) domain.SpendLedgerStore {
	return &SpendLedgerStore{pool: pool}
}

func mapSpendLedgerPGError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: spend ledger entry not found", domain.ErrNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: spend ledger conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: referenced record not found (%s)", domain.ErrNotFound, pgErr.ConstraintName)
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: spend ledger constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
}

func resolveCreatedAndDayStart(createdAt, utcDayStart time.Time) (time.Time, time.Time) {
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}
	if utcDayStart.IsZero() {
		utcDayStart = time.Date(createdAt.Year(), createdAt.Month(), createdAt.Day(), 0, 0, 0, 0, time.UTC)
	} else {
		utcDayStart = utcDayStart.UTC()
	}
	return createdAt, utcDayStart
}

// ReservePaid atomically acquires AdvisoryLockBudget, verifies today's effective
// paid spend plus EstimatedMicroUSD does not exceed DailyLimitMicroUSD, and inserts
// a pending paid reservation row.
func (s *SpendLedgerStore) ReservePaid(ctx context.Context, p domain.ReservePaidParams) (domain.ReservePaidResult, error) {
	if p.EstimatedMicroUSD < 0 {
		return domain.ReservePaidResult{}, fmt.Errorf("%w: estimated_micro_usd must be >= 0", domain.ErrValidation)
	}
	if p.DailyLimitMicroUSD < 0 {
		return domain.ReservePaidResult{}, fmt.Errorf("%w: daily_limit_micro_usd must be >= 0", domain.ErrValidation)
	}
	createdAt, utcDayStart := resolveCreatedAndDayStart(p.CreatedAt, p.UTCDayStart)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: begin reserve tx: %w", mapSpendLedgerPGError(err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, AdvisoryLockBudget); err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: acquire budget lock: %w", mapSpendLedgerPGError(err))
	}

	var effectiveMicro int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(ROUND(COALESCE(actual_usd, estimated_usd) * 1000000)::bigint), 0) AS effective_micro
		FROM public.spend_ledger
		WHERE channel = 'paid'
		  AND created_at >= $1
	`, utcDayStart).Scan(&effectiveMicro); err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: sum today effective spend: %w", mapSpendLedgerPGError(err))
	}

	if effectiveMicro > p.DailyLimitMicroUSD || p.EstimatedMicroUSD > p.DailyLimitMicroUSD-effectiveMicro {
		return domain.ReservePaidResult{
				TodayEffectiveMicroUSD: effectiveMicro,
			}, fmt.Errorf("%w: daily spend %d + estimated %d exceeds daily limit %d microUSD",
				domain.ErrBudgetExceeded, effectiveMicro, p.EstimatedMicroUSD, p.DailyLimitMicroUSD)
	}

	id := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.spend_ledger (
			id, project_id, provider, endpoint, operation, channel,
			estimated_usd, actual_usd, charged_on_parse_error,
			http_status, upstream_status_code, request_id, idempotency_key, created_at
		) VALUES (
			$1, $2, $3, $4, $5, 'paid',
			$6::bigint::numeric / 1000000, NULL, FALSE,
			NULL, NULL, $7, $8, $9
		)
	`,
		id,
		p.ProjectID,
		domain.SanitizeNUL(p.Provider),
		domain.SanitizeNUL(p.Endpoint),
		domain.SanitizeNUL(p.Operation),
		p.EstimatedMicroUSD,
		domain.SanitizeNUL(p.RequestID),
		sanitizeStringPtr(p.IdempotencyKey),
		createdAt,
	); err != nil {
		return domain.ReservePaidResult{}, mapSpendLedgerPGError(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: commit reserve tx: %w", mapSpendLedgerPGError(err))
	}

	return domain.ReservePaidResult{
		ID:                     id,
		TodayEffectiveMicroUSD: effectiveMicro + p.EstimatedMicroUSD,
	}, nil
}

// SettlePaid records the settled actual USD cost and HTTP/upstream status codes
// for an existing paid reservation row.
func (s *SpendLedgerStore) SettlePaid(ctx context.Context, id uuid.UUID, p domain.SettlePaidParams) error {
	if p.ActualMicroUSD < 0 {
		return fmt.Errorf("%w: actual_micro_usd must be >= 0", domain.ErrValidation)
	}

	tag, err := s.pool.Exec(ctx, `
		UPDATE public.spend_ledger
		SET actual_usd = $1::bigint::numeric / 1000000,
		    charged_on_parse_error = $2,
		    http_status = $3,
		    upstream_status_code = $4
		WHERE id = $5
		  AND channel = 'paid'
	`,
		p.ActualMicroUSD,
		p.ChargedOnParseError,
		p.HTTPStatus,
		p.UpstreamStatusCode,
		id,
	)
	if err != nil {
		return mapSpendLedgerPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: spend ledger paid entry %s not found", domain.ErrNotFound, id)
	}
	return nil
}

// RecordFree appends a zero-cost free auxiliary channel audit row.
func (s *SpendLedgerStore) RecordFree(ctx context.Context, p domain.RecordFreeParams) (uuid.UUID, error) {
	createdAt := p.CreatedAt.UTC()
	if p.CreatedAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	id := uuid.New()
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO public.spend_ledger (
			id, project_id, provider, endpoint, operation, channel,
			estimated_usd, actual_usd, charged_on_parse_error,
			http_status, upstream_status_code, request_id, idempotency_key, created_at
		) VALUES (
			$1, $2, $3, $4, $5, 'free',
			0, 0, FALSE,
			$6, $7, $8, NULL, $9
		)
	`,
		id,
		p.ProjectID,
		domain.SanitizeNUL(p.Provider),
		domain.SanitizeNUL(p.Endpoint),
		domain.SanitizeNUL(p.Operation),
		p.HTTPStatus,
		p.UpstreamStatusCode,
		domain.SanitizeNUL(p.RequestID),
		createdAt,
	); err != nil {
		return uuid.Nil, mapSpendLedgerPGError(err)
	}
	return id, nil
}

// TodaySpend returns settled, reserved, and effective micro-dollar spend plus
// paid and free call counts since utcDayStart (optionally scoped to projectID).
func (s *SpendLedgerStore) TodaySpend(ctx context.Context, utcDayStart time.Time, projectID *uuid.UUID) (domain.TodaySpendTotals, error) {
	var totals domain.TodaySpendTotals
	query := `
		SELECT
			COALESCE(SUM(CASE WHEN channel = 'paid' AND actual_usd IS NOT NULL THEN ROUND(actual_usd * 1000000)::bigint ELSE 0 END), 0) AS settled_micro,
			COALESCE(SUM(CASE WHEN channel = 'paid' AND actual_usd IS NULL     THEN ROUND(estimated_usd * 1000000)::bigint ELSE 0 END), 0) AS reserved_micro,
			COALESCE(SUM(CASE WHEN channel = 'paid' THEN ROUND(COALESCE(actual_usd, estimated_usd) * 1000000)::bigint ELSE 0 END), 0) AS effective_micro,
			COUNT(*) FILTER (WHERE channel = 'paid') AS paid_calls,
			COUNT(*) FILTER (WHERE channel = 'free') AS free_calls
		FROM public.spend_ledger
		WHERE created_at >= $1
	`
	args := []any{utcDayStart.UTC()}
	if projectID != nil {
		query += ` AND project_id = $2`
		args = append(args, *projectID)
	}

	if err := s.pool.QueryRow(ctx, query, args...).Scan(
		&totals.SettledMicroUSD,
		&totals.ReservedMicroUSD,
		&totals.EffectiveMicroUSD,
		&totals.PaidCallCount,
		&totals.FreeCallCount,
	); err != nil {
		return domain.TodaySpendTotals{}, mapSpendLedgerPGError(err)
	}
	return totals, nil
}

// RollingSpend returns total paid micro-dollar spend since since and per-provider
// breakdowns ordered by spend descending, provider ascending.
func (s *SpendLedgerStore) RollingSpend(ctx context.Context, since time.Time, projectID *uuid.UUID) (int64, []domain.ProviderSpendTotal, error) {
	query := `
		SELECT
			provider,
			COALESCE(SUM(ROUND(COALESCE(actual_usd, estimated_usd) * 1000000)::bigint), 0) AS spend_micro,
			COUNT(*) AS call_count
		FROM public.spend_ledger
		WHERE channel = 'paid'
		  AND created_at >= $1
	`
	args := []any{since.UTC()}
	if projectID != nil {
		query += ` AND project_id = $2`
		args = append(args, *projectID)
	}
	query += `
		GROUP BY provider
		ORDER BY spend_micro DESC, provider ASC
	`

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return 0, nil, mapSpendLedgerPGError(err)
	}
	defer rows.Close()

	var totalMicro int64
	byProvider := make([]domain.ProviderSpendTotal, 0)
	for rows.Next() {
		var row domain.ProviderSpendTotal
		if err := rows.Scan(&row.Provider, &row.SpendMicroUSD, &row.CallCount); err != nil {
			return 0, nil, mapSpendLedgerPGError(err)
		}
		totalMicro += row.SpendMicroUSD
		byProvider = append(byProvider, row)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, mapSpendLedgerPGError(err)
	}
	return totalMicro, byProvider, nil
}

// ListEntries returns paginated spend_ledger rows ordered by created_at DESC, id DESC
// alongside the total matching row count.
func (s *SpendLedgerStore) ListEntries(ctx context.Context, filter domain.LedgerListFilter) ([]domain.SpendLedgerEntry, int, error) {
	if filter.Limit < 0 {
		return nil, 0, fmt.Errorf("%w: limit must be >= 0", domain.ErrValidation)
	}
	if filter.Offset < 0 {
		return nil, 0, fmt.Errorf("%w: offset must be >= 0", domain.ErrValidation)
	}

	var conditions []string
	var args []any
	addCond := func(expr string, val any) {
		args = append(args, val)
		conditions = append(conditions, fmt.Sprintf(expr, len(args)))
	}

	if filter.ProjectID != nil {
		addCond("project_id = $%d", *filter.ProjectID)
	}
	if prov := strings.TrimSpace(domain.SanitizeNUL(filter.Provider)); prov != "" {
		addCond("provider = $%d", prov)
	}
	if ch := strings.TrimSpace(domain.SanitizeNUL(filter.Channel)); ch != "" && ch != "all" {
		addCond("channel = $%d", ch)
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	var total int
	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM public.spend_ledger %s", whereClause)
	if err := s.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, mapSpendLedgerPGError(err)
	}

	out := make([]domain.SpendLedgerEntry, 0)
	if filter.Limit == 0 {
		return out, total, nil
	}

	listArgs := make([]any, len(args), len(args)+2)
	copy(listArgs, args)
	listArgs = append(listArgs, filter.Limit, filter.Offset)
	listSQL := fmt.Sprintf(`
		SELECT
			id, project_id, provider, endpoint, operation, channel,
			estimated_usd::double precision, actual_usd::double precision,
			charged_on_parse_error, http_status, upstream_status_code,
			request_id, idempotency_key, created_at
		FROM public.spend_ledger
		%s
		ORDER BY created_at DESC, id DESC
		LIMIT $%d OFFSET $%d
	`, whereClause, len(args)+1, len(args)+2)

	rows, err := s.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, mapSpendLedgerPGError(err)
	}
	defer rows.Close()

	for rows.Next() {
		var e domain.SpendLedgerEntry
		if err := rows.Scan(
			&e.ID,
			&e.ProjectID,
			&e.Provider,
			&e.Endpoint,
			&e.Operation,
			&e.Channel,
			&e.EstimatedUSD,
			&e.ActualUSD,
			&e.ChargedOnParseError,
			&e.HTTPStatus,
			&e.UpstreamStatusCode,
			&e.RequestID,
			&e.IdempotencyKey,
			&e.CreatedAt,
		); err != nil {
			return nil, 0, mapSpendLedgerPGError(err)
		}
		e.CreatedAt = e.CreatedAt.UTC()
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, mapSpendLedgerPGError(err)
	}
	return out, total, nil
}
