package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// SpendLedgerStore implements domain.SpendLedgerStore over SQLite WAL using
// WriteDB() BEGIN IMMEDIATE transactions for atomic daily cap enforcement and
// ReadDB() for concurrent read queries.
type SpendLedgerStore struct {
	db *DB
}

var _ domain.SpendLedgerStore = (*SpendLedgerStore)(nil)

// NewSpendLedgerStore constructs a SQLite-backed domain.SpendLedgerStore.
func NewSpendLedgerStore(db *DB) domain.SpendLedgerStore {
	return &SpendLedgerStore{db: db}
}

func spendLedgerResolveTimes(createdAt, utcDayStart time.Time) (time.Time, time.Time) {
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

func spendLedgerNullableUUID(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

func spendLedgerBoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func spendLedgerNullFloat64Ptr(nf sql.NullFloat64) *float64 {
	if !nf.Valid {
		return nil
	}
	v := nf.Float64
	return &v
}

func spendLedgerNullIntPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

// ReservePaid atomically verifies today's effective paid spend plus EstimatedMicroUSD
// does not exceed DailyLimitMicroUSD inside a BEGIN IMMEDIATE transaction on WriteDB(),
// then inserts a pending paid reservation row.
func (s *SpendLedgerStore) ReservePaid(ctx context.Context, p domain.ReservePaidParams) (domain.ReservePaidResult, error) {
	if p.EstimatedMicroUSD < 0 {
		return domain.ReservePaidResult{}, fmt.Errorf("%w: estimated_micro_usd must be >= 0", domain.ErrValidation)
	}
	if p.DailyLimitMicroUSD < 0 {
		return domain.ReservePaidResult{}, fmt.Errorf("%w: daily_limit_micro_usd must be >= 0", domain.ErrValidation)
	}
	createdAt, utcDayStart := spendLedgerResolveTimes(p.CreatedAt, p.UTCDayStart)

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: begin reserve tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	var effectiveMicro int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(CAST(ROUND(COALESCE(actual_usd, estimated_usd) * 1000000) AS INTEGER)), 0) AS effective_micro
		FROM spend_ledger
		WHERE channel = 'paid'
		  AND created_at >= ?
	`, FormatTime(utcDayStart)).Scan(&effectiveMicro); err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: sum today effective spend: %w", MapError(err, ""))
	}

	if effectiveMicro > p.DailyLimitMicroUSD || p.EstimatedMicroUSD > p.DailyLimitMicroUSD-effectiveMicro {
		return domain.ReservePaidResult{
				TodayEffectiveMicroUSD: effectiveMicro,
			}, fmt.Errorf("%w: daily spend %d + estimated %d exceeds daily limit %d microUSD",
				domain.ErrBudgetExceeded, effectiveMicro, p.EstimatedMicroUSD, p.DailyLimitMicroUSD)
	}

	id := uuid.New()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO spend_ledger (
			id, project_id, provider, endpoint, operation, channel,
			estimated_usd, actual_usd, charged_on_parse_error,
			http_status, upstream_status_code, request_id, idempotency_key, created_at
		) VALUES (
			?, ?, ?, ?, ?, 'paid',
			?, NULL, 0,
			NULL, NULL, ?, ?, ?
		)
	`,
		id.String(),
		spendLedgerNullableUUID(p.ProjectID),
		domain.SanitizeNUL(p.Provider),
		domain.SanitizeNUL(p.Endpoint),
		domain.SanitizeNUL(p.Operation),
		float64(p.EstimatedMicroUSD)/1e6,
		domain.SanitizeNUL(p.RequestID),
		sanitizeNullableString(p.IdempotencyKey),
		FormatTime(createdAt),
	); err != nil {
		return domain.ReservePaidResult{}, MapError(err, "referenced project not found")
	}

	if err := tx.Commit(); err != nil {
		return domain.ReservePaidResult{}, fmt.Errorf("spend_ledger: commit reserve tx: %w", MapError(err, ""))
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

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("spend_ledger: begin settle tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE spend_ledger
		SET actual_usd = ?,
		    charged_on_parse_error = ?,
		    http_status = ?,
		    upstream_status_code = ?
		WHERE id = ?
		  AND channel = 'paid'
	`,
		float64(p.ActualMicroUSD)/1e6,
		spendLedgerBoolInt(p.ChargedOnParseError),
		p.HTTPStatus,
		p.UpstreamStatusCode,
		id.String(),
	)
	if err != nil {
		return MapError(err, "")
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("spend_ledger: settle rows affected: %w", MapError(err, ""))
	}
	if affected == 0 {
		return fmt.Errorf("%w: spend ledger paid entry %s not found", domain.ErrNotFound, id)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("spend_ledger: commit settle tx: %w", MapError(err, ""))
	}
	return nil
}

// RecordFree appends a zero-cost free auxiliary channel audit row.
func (s *SpendLedgerStore) RecordFree(ctx context.Context, p domain.RecordFreeParams) (uuid.UUID, error) {
	createdAt := p.CreatedAt.UTC()
	if p.CreatedAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, fmt.Errorf("spend_ledger: begin record free tx: %w", MapError(err, ""))
	}
	defer func() { _ = tx.Rollback() }()

	id := uuid.New()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO spend_ledger (
			id, project_id, provider, endpoint, operation, channel,
			estimated_usd, actual_usd, charged_on_parse_error,
			http_status, upstream_status_code, request_id, idempotency_key, created_at
		) VALUES (
			?, ?, ?, ?, ?, 'free',
			0, 0, 0,
			?, ?, ?, NULL, ?
		)
	`,
		id.String(),
		spendLedgerNullableUUID(p.ProjectID),
		domain.SanitizeNUL(p.Provider),
		domain.SanitizeNUL(p.Endpoint),
		domain.SanitizeNUL(p.Operation),
		p.HTTPStatus,
		p.UpstreamStatusCode,
		domain.SanitizeNUL(p.RequestID),
		FormatTime(createdAt),
	); err != nil {
		return uuid.Nil, MapError(err, "referenced project not found")
	}

	if err := tx.Commit(); err != nil {
		return uuid.Nil, fmt.Errorf("spend_ledger: commit record free tx: %w", MapError(err, ""))
	}
	return id, nil
}

// TodaySpend returns settled, reserved, and effective micro-dollar spend plus
// paid and free call counts since utcDayStart (optionally scoped to projectID).
func (s *SpendLedgerStore) TodaySpend(ctx context.Context, utcDayStart time.Time, projectID *uuid.UUID) (domain.TodaySpendTotals, error) {
	var totals domain.TodaySpendTotals
	query := `
		SELECT
			COALESCE(SUM(CASE WHEN channel = 'paid' AND actual_usd IS NOT NULL THEN CAST(ROUND(actual_usd * 1000000) AS INTEGER) ELSE 0 END), 0) AS settled_micro,
			COALESCE(SUM(CASE WHEN channel = 'paid' AND actual_usd IS NULL     THEN CAST(ROUND(estimated_usd * 1000000) AS INTEGER) ELSE 0 END), 0) AS reserved_micro,
			COALESCE(SUM(CASE WHEN channel = 'paid' THEN CAST(ROUND(COALESCE(actual_usd, estimated_usd) * 1000000) AS INTEGER) ELSE 0 END), 0) AS effective_micro,
			COALESCE(SUM(CASE WHEN channel = 'paid' THEN 1 ELSE 0 END), 0) AS paid_calls,
			COALESCE(SUM(CASE WHEN channel = 'free' THEN 1 ELSE 0 END), 0) AS free_calls
		FROM spend_ledger
		WHERE created_at >= ?
	`
	args := []any{FormatTime(utcDayStart)}
	if projectID != nil {
		query += ` AND project_id = ?`
		args = append(args, projectID.String())
	}

	if err := s.db.ReadDB().QueryRowContext(ctx, query, args...).Scan(
		&totals.SettledMicroUSD,
		&totals.ReservedMicroUSD,
		&totals.EffectiveMicroUSD,
		&totals.PaidCallCount,
		&totals.FreeCallCount,
	); err != nil {
		return domain.TodaySpendTotals{}, MapError(err, "")
	}
	return totals, nil
}

// RollingSpend returns total paid micro-dollar spend since since and per-provider
// breakdowns ordered by spend descending, provider ascending.
func (s *SpendLedgerStore) RollingSpend(ctx context.Context, since time.Time, projectID *uuid.UUID) (int64, []domain.ProviderSpendTotal, error) {
	query := `
		SELECT
			provider,
			COALESCE(SUM(CAST(ROUND(COALESCE(actual_usd, estimated_usd) * 1000000) AS INTEGER)), 0) AS spend_micro,
			COUNT(*) AS call_count
		FROM spend_ledger
		WHERE channel = 'paid'
		  AND created_at >= ?
	`
	args := []any{FormatTime(since)}
	if projectID != nil {
		query += ` AND project_id = ?`
		args = append(args, projectID.String())
	}
	query += `
		GROUP BY provider
		ORDER BY spend_micro DESC, provider ASC
	`

	rows, err := s.db.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return 0, nil, MapError(err, "")
	}
	defer rows.Close()

	var totalMicro int64
	byProvider := make([]domain.ProviderSpendTotal, 0)
	for rows.Next() {
		var row domain.ProviderSpendTotal
		if err := rows.Scan(&row.Provider, &row.SpendMicroUSD, &row.CallCount); err != nil {
			return 0, nil, MapError(err, "")
		}
		totalMicro += row.SpendMicroUSD
		byProvider = append(byProvider, row)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, MapError(err, "")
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

	if filter.ProjectID != nil {
		conditions = append(conditions, "project_id = ?")
		args = append(args, filter.ProjectID.String())
	}
	if prov := strings.TrimSpace(domain.SanitizeNUL(filter.Provider)); prov != "" {
		conditions = append(conditions, "provider = ?")
		args = append(args, prov)
	}
	if ch := strings.TrimSpace(domain.SanitizeNUL(filter.Channel)); ch != "" && ch != "all" {
		conditions = append(conditions, "channel = ?")
		args = append(args, ch)
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	var total int
	countSQL := fmt.Sprintf("SELECT COUNT(*) FROM spend_ledger %s", whereClause)
	if err := s.db.ReadDB().QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, MapError(err, "")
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
			estimated_usd, actual_usd,
			charged_on_parse_error, http_status, upstream_status_code,
			request_id, idempotency_key, created_at
		FROM spend_ledger
		%s
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?
	`, whereClause)

	rows, err := s.db.ReadDB().QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, MapError(err, "")
	}
	defer rows.Close()

	for rows.Next() {
		var (
			idStr      string
			projStr    sql.NullString
			e          domain.SpendLedgerEntry
			actualNull sql.NullFloat64
			chargedInt int
			httpNull   sql.NullInt64
			upNull     sql.NullInt64
			idemNull   sql.NullString
			createdStr string
		)
		if err := rows.Scan(
			&idStr,
			&projStr,
			&e.Provider,
			&e.Endpoint,
			&e.Operation,
			&e.Channel,
			&e.EstimatedUSD,
			&actualNull,
			&chargedInt,
			&httpNull,
			&upNull,
			&e.RequestID,
			&idemNull,
			&createdStr,
		); err != nil {
			return nil, 0, MapError(err, "")
		}

		id, err := uuid.Parse(idStr)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: parse spend_ledger id %q: %v", domain.ErrDatabase, idStr, err)
		}
		e.ID = id
		if projStr.Valid {
			pid, err := uuid.Parse(projStr.String)
			if err != nil {
				return nil, 0, fmt.Errorf("%w: parse spend_ledger project_id %q: %v", domain.ErrDatabase, projStr.String, err)
			}
			e.ProjectID = &pid
		}
		e.ActualUSD = spendLedgerNullFloat64Ptr(actualNull)
		e.ChargedOnParseError = chargedInt != 0
		e.HTTPStatus = spendLedgerNullIntPtr(httpNull)
		e.UpstreamStatusCode = spendLedgerNullIntPtr(upNull)
		e.IdempotencyKey = nullStringPtr(idemNull)
		createdAt, err := ParseTime(createdStr)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: parse spend_ledger created_at: %v", domain.ErrDatabase, err)
		}
		e.CreatedAt = createdAt
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, MapError(err, "")
	}
	return out, total, nil
}
