package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// googleTableSQ describes one provider's connection table. selectCols always yields the
// same column shape so GSC and GA4 rows share a single scanner.
type googleTableSQ struct {
	provider     string
	name         string
	bindingCols  []string
	selectCols   string
	notFoundText string
}

const googleCommonColsSQ = `id, project_id, google_account_id, account_email`

const googleTokenColsSQ = `access_token_enc, refresh_token_enc, token_expires_at,
	granted_scopes, auth_status, last_error_code, created_at, updated_at`

// googleTablesSQ is the fixed provider -> table map; table names never come from input.
var googleTablesSQ = map[string]googleTableSQ{
	google.ProviderGSC: {
		provider:    google.ProviderGSC,
		name:        "gsc_connections",
		bindingCols: []string{"site_url", "permission_level"},
		selectCols: googleCommonColsSQ + `,
	site_url, permission_level, NULL, NULL, NULL, NULL,
	` + googleTokenColsSQ,
		notFoundText: "gsc connection not found",
	},
	google.ProviderGA4: {
		provider:    google.ProviderGA4,
		name:        "ga4_connections",
		bindingCols: []string{"property_id", "property_display_name", "property_time_zone", "property_currency_code"},
		selectCols: googleCommonColsSQ + `,
	NULL, NULL, property_id, property_display_name, property_time_zone, property_currency_code,
	` + googleTokenColsSQ,
		notFoundText: "ga4 connection not found",
	},
}

// monotonicStep mirrors the PostgreSQL rule GREATEST(now, updated_at + 1 microsecond).
const monotonicStep = time.Microsecond

func googleTableForSQ(provider string) (googleTableSQ, error) {
	tbl, ok := googleTablesSQ[provider]
	if !ok {
		return googleTableSQ{}, fmt.Errorf("%w: unsupported google connection provider %q", domain.ErrValidation, provider)
	}
	return tbl, nil
}

// GoogleConnectionStore implements google.ConnectionStore over SQLite WAL. With
// GetProjectDomain it also satisfies the ga4.ConnectionRepository port.
type GoogleConnectionStore struct {
	db *DB
}

var _ google.ConnectionStore = (*GoogleConnectionStore)(nil)

// NewGoogleConnectionStore constructs a SQLite-backed Google connection store. It
// returns the concrete type so db.Open can share one instance across both ports.
func NewGoogleConnectionStore(db *DB) *GoogleConnectionStore {
	return &GoogleConnectionStore{db: db}
}

// GetProjectDomain returns the project's domain, or nil when it is NULL. A missing
// project returns domain.ErrNotFound.
func (s *GoogleConnectionStore) GetProjectDomain(ctx context.Context, projectID uuid.UUID) (*string, error) {
	var dom sql.NullString
	if err := s.db.ReadDB().QueryRowContext(ctx, `SELECT domain FROM projects WHERE id = ?`, projectID.String()).Scan(&dom); err != nil {
		return nil, MapError(err, "project not found")
	}
	return nullStringPtr(dom), nil
}

func scanGoogleConnectionSQ(row rowScanner, tbl googleTableSQ) (google.Connection, error) {
	var (
		idStr, projectStr      string
		accountID              string
		email, site, perm      sql.NullString
		propID, propName       sql.NullString
		propTZ, propCurrency   sql.NullString
		accessEnc, refreshEnc  string
		expiresStr, scopes     string
		status                 string
		lastErr                sql.NullString
		createdStr, updatedStr string
	)
	if err := row.Scan(
		&idStr, &projectStr, &accountID, &email,
		&site, &perm, &propID, &propName, &propTZ, &propCurrency,
		&accessEnc, &refreshEnc, &expiresStr, &scopes, &status, &lastErr,
		&createdStr, &updatedStr,
	); err != nil {
		return google.Connection{}, MapError(err, tbl.notFoundText)
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return google.Connection{}, fmt.Errorf("%w: parse connection id %q: %v", domain.ErrDatabase, idStr, err)
	}
	projectID, err := uuid.Parse(projectStr)
	if err != nil {
		return google.Connection{}, fmt.Errorf("%w: parse connection project_id %q: %v", domain.ErrDatabase, projectStr, err)
	}
	expires, err := ParseTime(expiresStr)
	if err != nil {
		return google.Connection{}, fmt.Errorf("%w: parse token_expires_at: %v", domain.ErrDatabase, err)
	}
	created, err := ParseTime(createdStr)
	if err != nil {
		return google.Connection{}, fmt.Errorf("%w: parse created_at: %v", domain.ErrDatabase, err)
	}
	updated, err := ParseTime(updatedStr)
	if err != nil {
		return google.Connection{}, fmt.Errorf("%w: parse updated_at: %v", domain.ErrDatabase, err)
	}
	return google.Connection{
		ID:                   id,
		ProjectID:            projectID,
		Provider:             tbl.provider,
		GoogleAccountID:      accountID,
		AccountEmail:         nullStringPtr(email),
		SiteURL:              nullStringPtr(site),
		PermissionLevel:      nullStringPtr(perm),
		PropertyID:           nullStringPtr(propID),
		PropertyDisplayName:  nullStringPtr(propName),
		PropertyTimeZone:     nullStringPtr(propTZ),
		PropertyCurrencyCode: nullStringPtr(propCurrency),
		AccessTokenEnc:       accessEnc,
		RefreshTokenEnc:      refreshEnc,
		TokenExpiresAt:       expires,
		GrantedScopes:        scopes,
		AuthStatus:           status,
		LastErrorCode:        nullStringPtr(lastErr),
		CreatedAt:            created,
		UpdatedAt:            updated,
	}, nil
}

// nextUpdatedAt reads the row's current updated_at inside tx and returns
// max(now, current + 1 microsecond). found is false when the row does not exist.
func nextUpdatedAt(ctx context.Context, tx *sql.Tx, table string, projectID uuid.UUID, now time.Time) (time.Time, bool, error) {
	var current string
	err := tx.QueryRowContext(ctx, `SELECT updated_at FROM `+table+` WHERE project_id = ?`, projectID.String()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return now.UTC(), false, nil
	}
	if err != nil {
		return time.Time{}, false, MapError(err, "")
	}
	prev, err := ParseTime(current)
	if err != nil {
		return time.Time{}, false, err
	}
	next := now.UTC()
	if floor := prev.Add(monotonicStep); next.Before(floor) {
		next = floor
	}
	return next, true, nil
}

// GetConnection returns the project's connection for provider.
func (s *GoogleConnectionStore) GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (google.Connection, error) {
	tbl, err := googleTableForSQ(provider)
	if err != nil {
		return google.Connection{}, err
	}
	row := s.db.ReadDB().QueryRowContext(ctx, `SELECT `+tbl.selectCols+` FROM `+tbl.name+` WHERE project_id = ?`, projectID.String())
	return scanGoogleConnectionSQ(row, tbl)
}

// UpsertConnection inserts or updates the project's connection inside one WriteDB
// transaction with the Spec 2.3.2 refresh-token CASE, same-account binding
// preservation and monotonic updated_at.
func (s *GoogleConnectionStore) UpsertConnection(ctx context.Context, in google.UpsertConnectionInput) (google.Connection, error) {
	tbl, err := googleTableForSQ(in.Provider)
	if err != nil {
		return google.Connection{}, err
	}
	id := in.ID
	if id == uuid.Nil {
		id = uuid.New()
	}

	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return google.Connection{}, MapError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	updatedAt, _, err := nextUpdatedAt(ctx, tx, tbl.name, in.ProjectID, in.Now)
	if err != nil {
		return google.Connection{}, err
	}

	sameAccount := `t.google_account_id = excluded.google_account_id`
	bindingSets := make([]string, 0, len(tbl.bindingCols))
	for _, col := range tbl.bindingCols {
		bindingSets = append(bindingSets, col+` = CASE WHEN `+sameAccount+` THEN t.`+col+` ELSE NULL END`)
	}

	query := `
		INSERT INTO ` + tbl.name + ` AS t (
			id, project_id, google_account_id, account_email,
			access_token_enc, refresh_token_enc, token_expires_at, granted_scopes,
			auth_status, last_error_code, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', NULL, ?, ?)
		ON CONFLICT (project_id) DO UPDATE SET
			google_account_id = excluded.google_account_id,
			account_email = CASE WHEN ` + sameAccount + `
				THEN COALESCE(excluded.account_email, t.account_email)
				ELSE excluded.account_email END,
			` + strings.Join(bindingSets, ",\n\t\t\t") + `,
			access_token_enc = excluded.access_token_enc,
			refresh_token_enc = CASE
				WHEN excluded.refresh_token_enc <> '' THEN excluded.refresh_token_enc
				WHEN ` + sameAccount + ` THEN t.refresh_token_enc
				ELSE '' END,
			token_expires_at = excluded.token_expires_at,
			granted_scopes = excluded.granted_scopes,
			auth_status = 'active',
			last_error_code = NULL,
			updated_at = excluded.updated_at
		RETURNING ` + tbl.selectCols

	row := tx.QueryRowContext(ctx, query,
		id.String(),
		in.ProjectID.String(),
		domain.SanitizeNUL(in.GoogleAccountID),
		sanitizeNullableString(in.AccountEmail),
		in.AccessTokenEnc,
		in.RefreshTokenEnc,
		FormatTime(in.TokenExpiresAt),
		domain.SanitizeNUL(in.GrantedScopes),
		FormatTime(in.Now),
		FormatTime(updatedAt),
	)
	c, err := scanGoogleConnectionSQ(row, googleTableSQ{provider: tbl.provider, notFoundText: "project not found"})
	if err != nil {
		return google.Connection{}, err
	}
	if err := tx.Commit(); err != nil {
		return google.Connection{}, MapError(err, "")
	}
	return c, nil
}

// UpdateTokens stores a refreshed token pair, resets auth status and never bumps updated_at.
func (s *GoogleConnectionStore) UpdateTokens(ctx context.Context, provider string, projectID uuid.UUID, in google.TokenUpdate) error {
	tbl, err := googleTableForSQ(provider)
	if err != nil {
		return err
	}
	res, err := s.db.WriteDB().ExecContext(ctx, `
		UPDATE `+tbl.name+` SET
			access_token_enc = ?,
			refresh_token_enc = CASE WHEN ? <> '' THEN ? ELSE refresh_token_enc END,
			token_expires_at = ?,
			auth_status = 'active',
			last_error_code = NULL
		WHERE project_id = ?
	`, in.AccessTokenEnc, in.RefreshTokenEnc, in.RefreshTokenEnc, FormatTime(in.TokenExpiresAt), projectID.String())
	return requireAffected(res, err, tbl.notFoundText)
}

// UpdateAuthStatus records an auth status and error code without bumping updated_at.
func (s *GoogleConnectionStore) UpdateAuthStatus(ctx context.Context, provider string, projectID uuid.UUID, status string, lastErrorCode *string, _ time.Time) error {
	tbl, err := googleTableForSQ(provider)
	if err != nil {
		return err
	}
	if !google.ValidAuthStatus(status) {
		return fmt.Errorf("%w: unsupported auth status %q", domain.ErrValidation, status)
	}
	res, err := s.db.WriteDB().ExecContext(ctx, `
		UPDATE `+tbl.name+` SET auth_status = ?, last_error_code = ? WHERE project_id = ?
	`, status, sanitizeNullableString(lastErrorCode), projectID.String())
	return requireAffected(res, err, tbl.notFoundText)
}

// BindGSCSite stores the verbatim Search Console site URL and permission level.
func (s *GoogleConnectionStore) BindGSCSite(ctx context.Context, projectID uuid.UUID, siteURL, permissionLevel string, now time.Time) (google.Connection, error) {
	tbl := googleTablesSQ[google.ProviderGSC]
	return s.bind(ctx, tbl, projectID, now,
		`site_url = ?, permission_level = ?`,
		domain.SanitizeNUL(siteURL), domain.SanitizeNUL(permissionLevel))
}

// BindGA4Property stores all four GA4 property columns atomically.
func (s *GoogleConnectionStore) BindGA4Property(ctx context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error) {
	tbl := googleTablesSQ[google.ProviderGA4]
	return s.bind(ctx, tbl, projectID, in.Now,
		`property_id = ?, property_display_name = ?, property_time_zone = ?, property_currency_code = ?`,
		domain.SanitizeNUL(in.PropertyID), domain.SanitizeNUL(in.DisplayName),
		domain.SanitizeNUL(in.TimeZone), domain.SanitizeNUL(in.CurrencyCode))
}

func (s *GoogleConnectionStore) bind(ctx context.Context, tbl googleTableSQ, projectID uuid.UUID, now time.Time, setClause string, args ...any) (google.Connection, error) {
	tx, err := s.db.WriteDB().BeginTx(ctx, nil)
	if err != nil {
		return google.Connection{}, MapError(err, "")
	}
	defer func() { _ = tx.Rollback() }()

	updatedAt, found, err := nextUpdatedAt(ctx, tx, tbl.name, projectID, now)
	if err != nil {
		return google.Connection{}, err
	}
	if !found {
		return google.Connection{}, fmt.Errorf("%w: %s", domain.ErrNotFound, tbl.notFoundText)
	}
	args = append(args, FormatTime(updatedAt), projectID.String())
	row := tx.QueryRowContext(ctx, `
		UPDATE `+tbl.name+` SET `+setClause+`, updated_at = ?
		WHERE project_id = ?
		RETURNING `+tbl.selectCols, args...)
	c, err := scanGoogleConnectionSQ(row, tbl)
	if err != nil {
		return google.Connection{}, err
	}
	if err := tx.Commit(); err != nil {
		return google.Connection{}, MapError(err, "")
	}
	return c, nil
}

// DeleteConnection removes the project's connection for provider.
func (s *GoogleConnectionStore) DeleteConnection(ctx context.Context, provider string, projectID uuid.UUID) error {
	tbl, err := googleTableForSQ(provider)
	if err != nil {
		return err
	}
	res, err := s.db.WriteDB().ExecContext(ctx, `DELETE FROM `+tbl.name+` WHERE project_id = ?`, projectID.String())
	return requireAffected(res, err, tbl.notFoundText)
}

// HasAnyConnectionForAccount reports whether any GSC or GA4 row uses googleAccountID.
func (s *GoogleConnectionStore) HasAnyConnectionForAccount(ctx context.Context, googleAccountID string) (bool, error) {
	var exists int
	if err := s.db.ReadDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM gsc_connections WHERE google_account_id = ?
			UNION ALL
			SELECT 1 FROM ga4_connections WHERE google_account_id = ?
		)
	`, googleAccountID, googleAccountID).Scan(&exists); err != nil {
		return false, MapError(err, "")
	}
	return exists == 1, nil
}

func requireAffected(res sql.Result, err error, notFoundText string) error {
	if err != nil {
		return MapError(err, notFoundText)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return MapError(err, notFoundText)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, notFoundText)
	}
	return nil
}
