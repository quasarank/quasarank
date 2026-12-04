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

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// googleTable describes one provider's connection table. selectCols always yields the
// same column shape so GSC and GA4 rows share a single scanner.
type googleTable struct {
	provider     string
	name         string
	bindingCols  []string
	selectCols   string
	notFoundText string
}

const googleCommonColsPG = `id, project_id, google_account_id, account_email`

const googleTokenColsPG = `access_token_enc, refresh_token_enc, token_expires_at,
	granted_scopes, auth_status, last_error_code, created_at, updated_at`

// googleTablesPG is the fixed provider -> table map; table names never come from input.
var googleTablesPG = map[string]googleTable{
	google.ProviderGSC: {
		provider:    google.ProviderGSC,
		name:        "public.gsc_connections",
		bindingCols: []string{"site_url", "permission_level"},
		selectCols: googleCommonColsPG + `,
	site_url, permission_level, NULL::text, NULL::text, NULL::text, NULL::text,
	` + googleTokenColsPG,
		notFoundText: "gsc connection not found",
	},
	google.ProviderGA4: {
		provider:    google.ProviderGA4,
		name:        "public.ga4_connections",
		bindingCols: []string{"property_id", "property_display_name", "property_time_zone", "property_currency_code"},
		selectCols: googleCommonColsPG + `,
	NULL::text, NULL::text, property_id, property_display_name, property_time_zone, property_currency_code,
	` + googleTokenColsPG,
		notFoundText: "ga4 connection not found",
	},
}

func googleTableForPG(provider string) (googleTable, error) {
	tbl, ok := googleTablesPG[provider]
	if !ok {
		return googleTable{}, fmt.Errorf("%w: unsupported google connection provider %q", domain.ErrValidation, provider)
	}
	return tbl, nil
}

// GoogleConnectionStore implements google.ConnectionStore over PostgreSQL. With
// GetProjectDomain it also satisfies the ga4.ConnectionRepository port.
type GoogleConnectionStore struct {
	pool *pgxpool.Pool
}

var _ google.ConnectionStore = (*GoogleConnectionStore)(nil)

// NewGoogleConnectionStore constructs a PostgreSQL-backed Google connection store. It
// returns the concrete type so db.Open can share one instance across both ports.
func NewGoogleConnectionStore(pool *pgxpool.Pool) *GoogleConnectionStore {
	return &GoogleConnectionStore{pool: pool}
}

// GetProjectDomain returns the project's domain, or nil when it is NULL. A missing
// project returns domain.ErrNotFound.
func (s *GoogleConnectionStore) GetProjectDomain(ctx context.Context, projectID uuid.UUID) (*string, error) {
	var dom *string
	if err := s.pool.QueryRow(ctx, `SELECT domain FROM public.projects WHERE id = $1`, projectID).Scan(&dom); err != nil {
		return nil, mapGooglePGError(err, "project not found")
	}
	return dom, nil
}

func mapGooglePGError(err error, notFoundMsg string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, notFoundMsg)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgCodeCheckViolation:
			return fmt.Errorf("%w: google connection constraint violated (%s)", domain.ErrValidation, pgErr.ConstraintName)
		case pgCodeForeignKeyViolation:
			return fmt.Errorf("%w: project not found", domain.ErrNotFound)
		case pgCodeUniqueViolation:
			return fmt.Errorf("%w: google connection conflict (%s)", domain.ErrConflict, pgErr.ConstraintName)
		default:
			return fmt.Errorf("%w: %w", domain.ErrDatabase, err)
		}
	}
	return err
}

func scanGoogleConnectionPG(row pgx.Row, provider string) (google.Connection, error) {
	var c google.Connection
	if err := row.Scan(
		&c.ID,
		&c.ProjectID,
		&c.GoogleAccountID,
		&c.AccountEmail,
		&c.SiteURL,
		&c.PermissionLevel,
		&c.PropertyID,
		&c.PropertyDisplayName,
		&c.PropertyTimeZone,
		&c.PropertyCurrencyCode,
		&c.AccessTokenEnc,
		&c.RefreshTokenEnc,
		&c.TokenExpiresAt,
		&c.GrantedScopes,
		&c.AuthStatus,
		&c.LastErrorCode,
		&c.CreatedAt,
		&c.UpdatedAt,
	); err != nil {
		return google.Connection{}, err
	}
	c.Provider = provider
	c.TokenExpiresAt = c.TokenExpiresAt.UTC()
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, nil
}

func sanitizeOptionalPG(s *string) *string {
	if s == nil {
		return nil
	}
	v := domain.SanitizeNUL(*s)
	return &v
}

// GetConnection returns the project's connection for provider.
func (s *GoogleConnectionStore) GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (google.Connection, error) {
	tbl, err := googleTableForPG(provider)
	if err != nil {
		return google.Connection{}, err
	}
	row := s.pool.QueryRow(ctx, `SELECT `+tbl.selectCols+` FROM `+tbl.name+` WHERE project_id = $1`, projectID)
	c, err := scanGoogleConnectionPG(row, tbl.provider)
	if err != nil {
		return google.Connection{}, mapGooglePGError(err, tbl.notFoundText)
	}
	return c, nil
}

// UpsertConnection inserts or updates the project's connection with the Spec 2.3.2
// refresh-token CASE, same-account binding preservation and monotonic updated_at.
func (s *GoogleConnectionStore) UpsertConnection(ctx context.Context, in google.UpsertConnectionInput) (google.Connection, error) {
	tbl, err := googleTableForPG(in.Provider)
	if err != nil {
		return google.Connection{}, err
	}
	id := in.ID
	if id == uuid.Nil {
		id = uuid.New()
	}

	sameAccount := `t.google_account_id = EXCLUDED.google_account_id`
	bindingSets := make([]string, 0, len(tbl.bindingCols))
	for _, col := range tbl.bindingCols {
		bindingSets = append(bindingSets, col+` = CASE WHEN `+sameAccount+` THEN t.`+col+` ELSE NULL END`)
	}

	query := `
		INSERT INTO ` + tbl.name + ` AS t (
			id, project_id, google_account_id, account_email,
			access_token_enc, refresh_token_enc, token_expires_at, granted_scopes,
			auth_status, last_error_code, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active', NULL, $9, $9)
		ON CONFLICT (project_id) DO UPDATE SET
			google_account_id = EXCLUDED.google_account_id,
			account_email = CASE WHEN ` + sameAccount + `
				THEN COALESCE(EXCLUDED.account_email, t.account_email)
				ELSE EXCLUDED.account_email END,
			` + strings.Join(bindingSets, ",\n\t\t\t") + `,
			access_token_enc = EXCLUDED.access_token_enc,
			refresh_token_enc = CASE
				WHEN EXCLUDED.refresh_token_enc <> '' THEN EXCLUDED.refresh_token_enc
				WHEN ` + sameAccount + ` THEN t.refresh_token_enc
				ELSE '' END,
			token_expires_at = EXCLUDED.token_expires_at,
			granted_scopes = EXCLUDED.granted_scopes,
			auth_status = 'active',
			last_error_code = NULL,
			updated_at = GREATEST(EXCLUDED.updated_at, t.updated_at + interval '1 microsecond')
		RETURNING ` + tbl.selectCols

	row := s.pool.QueryRow(ctx, query,
		id,
		in.ProjectID,
		domain.SanitizeNUL(in.GoogleAccountID),
		sanitizeOptionalPG(in.AccountEmail),
		in.AccessTokenEnc,
		in.RefreshTokenEnc,
		in.TokenExpiresAt.UTC(),
		domain.SanitizeNUL(in.GrantedScopes),
		in.Now.UTC(),
	)
	c, err := scanGoogleConnectionPG(row, tbl.provider)
	if err != nil {
		return google.Connection{}, mapGooglePGError(err, tbl.notFoundText)
	}
	return c, nil
}

// UpdateTokens stores a refreshed token pair, resets auth status and never bumps updated_at.
func (s *GoogleConnectionStore) UpdateTokens(ctx context.Context, provider string, projectID uuid.UUID, in google.TokenUpdate) error {
	tbl, err := googleTableForPG(provider)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE `+tbl.name+` SET
			access_token_enc = $2,
			refresh_token_enc = CASE WHEN $3 <> '' THEN $3 ELSE refresh_token_enc END,
			token_expires_at = $4,
			auth_status = 'active',
			last_error_code = NULL
		WHERE project_id = $1
	`, projectID, in.AccessTokenEnc, in.RefreshTokenEnc, in.TokenExpiresAt.UTC())
	if err != nil {
		return mapGooglePGError(err, tbl.notFoundText)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, tbl.notFoundText)
	}
	return nil
}

// UpdateAuthStatus records an auth status and error code without bumping updated_at.
func (s *GoogleConnectionStore) UpdateAuthStatus(ctx context.Context, provider string, projectID uuid.UUID, status string, lastErrorCode *string, _ time.Time) error {
	tbl, err := googleTableForPG(provider)
	if err != nil {
		return err
	}
	if !google.ValidAuthStatus(status) {
		return fmt.Errorf("%w: unsupported auth status %q", domain.ErrValidation, status)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE `+tbl.name+` SET auth_status = $2, last_error_code = $3
		WHERE project_id = $1
	`, projectID, status, sanitizeOptionalPG(lastErrorCode))
	if err != nil {
		return mapGooglePGError(err, tbl.notFoundText)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, tbl.notFoundText)
	}
	return nil
}

// BindGSCSite stores the verbatim Search Console site URL and permission level.
func (s *GoogleConnectionStore) BindGSCSite(ctx context.Context, projectID uuid.UUID, siteURL, permissionLevel string, now time.Time) (google.Connection, error) {
	tbl := googleTablesPG[google.ProviderGSC]
	row := s.pool.QueryRow(ctx, `
		UPDATE `+tbl.name+` SET
			site_url = $2,
			permission_level = $3,
			updated_at = GREATEST($4, updated_at + interval '1 microsecond')
		WHERE project_id = $1
		RETURNING `+tbl.selectCols,
		projectID, domain.SanitizeNUL(siteURL), domain.SanitizeNUL(permissionLevel), now.UTC())
	c, err := scanGoogleConnectionPG(row, tbl.provider)
	if err != nil {
		return google.Connection{}, mapGooglePGError(err, tbl.notFoundText)
	}
	return c, nil
}

// BindGA4Property stores all four GA4 property columns atomically.
func (s *GoogleConnectionStore) BindGA4Property(ctx context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error) {
	tbl := googleTablesPG[google.ProviderGA4]
	row := s.pool.QueryRow(ctx, `
		UPDATE `+tbl.name+` SET
			property_id = $2,
			property_display_name = $3,
			property_time_zone = $4,
			property_currency_code = $5,
			updated_at = GREATEST($6, updated_at + interval '1 microsecond')
		WHERE project_id = $1
		RETURNING `+tbl.selectCols,
		projectID,
		domain.SanitizeNUL(in.PropertyID),
		domain.SanitizeNUL(in.DisplayName),
		domain.SanitizeNUL(in.TimeZone),
		domain.SanitizeNUL(in.CurrencyCode),
		in.Now.UTC(),
	)
	c, err := scanGoogleConnectionPG(row, tbl.provider)
	if err != nil {
		return google.Connection{}, mapGooglePGError(err, tbl.notFoundText)
	}
	return c, nil
}

// DeleteConnection removes the project's connection for provider.
func (s *GoogleConnectionStore) DeleteConnection(ctx context.Context, provider string, projectID uuid.UUID) error {
	tbl, err := googleTableForPG(provider)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM `+tbl.name+` WHERE project_id = $1`, projectID)
	if err != nil {
		return mapGooglePGError(err, tbl.notFoundText)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", domain.ErrNotFound, tbl.notFoundText)
	}
	return nil
}

// HasAnyConnectionForAccount reports whether any GSC or GA4 row uses googleAccountID.
func (s *GoogleConnectionStore) HasAnyConnectionForAccount(ctx context.Context, googleAccountID string) (bool, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM public.gsc_connections WHERE google_account_id = $1
			UNION ALL
			SELECT 1 FROM public.ga4_connections WHERE google_account_id = $1
		)
	`, googleAccountID).Scan(&exists); err != nil {
		return false, mapGooglePGError(err, "google connection not found")
	}
	return exists, nil
}
