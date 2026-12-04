// Package google owns the local Google OAuth 2.0 connections for Search Console and GA4.
package google

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Connection providers. ProviderBoth is a consent-flow value only; stores accept gsc and ga4.
const (
	ProviderGSC  = "gsc"
	ProviderGA4  = "ga4"
	ProviderBoth = "both"
)

// Connection auth statuses, mirroring the auth_status CHECK constraint of 00008.
const (
	AuthStatusActive            = "active"
	AuthStatusRequiresReconnect = "requires_reconnect"
	AuthStatusAPIDisabled       = "api_disabled"
)

// ValidAuthStatus reports whether status is one of the three persisted auth statuses.
func ValidAuthStatus(status string) bool {
	switch status {
	case AuthStatusActive, AuthStatusRequiresReconnect, AuthStatusAPIDisabled:
		return true
	default:
		return false
	}
}

// Connection is one gsc_connections or ga4_connections row. Token fields hold
// "enc:v1:" ciphertexts sealed with config.GoogleOAuthTokensAAD. GSC rows leave the
// Property* fields nil; GA4 rows leave SiteURL and PermissionLevel nil.
type Connection struct {
	ID                   uuid.UUID
	ProjectID            uuid.UUID
	Provider             string
	GoogleAccountID      string
	AccountEmail         *string
	SiteURL              *string
	PermissionLevel      *string
	PropertyID           *string
	PropertyDisplayName  *string
	PropertyTimeZone     *string
	PropertyCurrencyCode *string
	AccessTokenEnc       string
	RefreshTokenEnc      string
	TokenExpiresAt       time.Time
	GrantedScopes        string
	AuthStatus           string
	LastErrorCode        *string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// UpsertConnectionInput carries one OAuth consent result. ID is used only on insert.
// An empty RefreshTokenEnc keeps the stored refresh token only when GoogleAccountID
// matches the existing row; otherwise "" is stored (cross-account protection).
// A same-account upsert keeps the site or property binding and a nil AccountEmail
// keeps the stored email; an account switch clears the binding.
type UpsertConnectionInput struct {
	ID              uuid.UUID
	ProjectID       uuid.UUID
	Provider        string
	GoogleAccountID string
	AccountEmail    *string
	AccessTokenEnc  string
	RefreshTokenEnc string
	TokenExpiresAt  time.Time
	GrantedScopes   string
	Now             time.Time
}

// TokenUpdate carries a refreshed token pair. An empty RefreshTokenEnc keeps the
// stored value. Applying it sets auth_status active and clears last_error_code,
// and never bumps updated_at.
type TokenUpdate struct {
	AccessTokenEnc  string
	RefreshTokenEnc string
	TokenExpiresAt  time.Time
	Now             time.Time
}

// GA4PropertyBinding binds all four GA4 property columns atomically.
type GA4PropertyBinding struct {
	PropertyID   string
	DisplayName  string
	TimeZone     string
	CurrencyCode string
	Now          time.Time
}

// ConnectionStore persists Google connections per project and provider. Unknown
// providers return domain.ErrValidation, zero-row writes and missing rows return
// domain.ErrNotFound. Only UpsertConnection, BindGSCSite and BindGA4Property bump
// updated_at, and they bump it monotonically even under a frozen clock.
type ConnectionStore interface {
	GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (Connection, error)
	UpsertConnection(ctx context.Context, in UpsertConnectionInput) (Connection, error)
	UpdateTokens(ctx context.Context, provider string, projectID uuid.UUID, in TokenUpdate) error
	UpdateAuthStatus(ctx context.Context, provider string, projectID uuid.UUID, status string, lastErrorCode *string, now time.Time) error
	BindGSCSite(ctx context.Context, projectID uuid.UUID, siteURL, permissionLevel string, now time.Time) (Connection, error)
	BindGA4Property(ctx context.Context, projectID uuid.UUID, in GA4PropertyBinding) (Connection, error)
	DeleteConnection(ctx context.Context, provider string, projectID uuid.UUID) error
	HasAnyConnectionForAccount(ctx context.Context, googleAccountID string) (bool, error)
}
