package google

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

// RefreshSkew is how long before expiry a stored access token is refreshed.
const RefreshSkew = 30 * time.Second

// TokenProvider mints usable access tokens for a project's Google connection.
type TokenProvider interface {
	GetAccessToken(ctx context.Context, provider string, projectID uuid.UUID) (string, error)
}

var _ TokenProvider = (*Service)(nil)

// validateConnectionProvider accepts the two persisted providers, gsc and ga4.
func validateConnectionProvider(provider string) error {
	if provider != ProviderGSC && provider != ProviderGA4 {
		return fmt.Errorf("%w: provider must be one of gsc or ga4", domain.ErrValidation)
	}
	return nil
}

// notConnected maps a store domain.ErrNotFound to domain.ErrNotConnected and
// passes every other error through.
func notConnected(err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ErrNotConnected
	}
	return err
}

// GetConnection loads the connection for provider and project. A missing row
// returns domain.ErrNotConnected; an unknown provider returns domain.ErrValidation.
func (s *Service) GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (Connection, error) {
	if err := validateConnectionProvider(provider); err != nil {
		return Connection{}, err
	}
	conn, err := s.store.GetConnection(ctx, provider, projectID)
	if err != nil {
		return Connection{}, notConnected(err)
	}
	return conn, nil
}

// GetAccessToken returns a plaintext access token for provider and project,
// following Spec 3.5: a stored token valid beyond RefreshSkew is returned as is;
// otherwise one singleflight refresh per provider and project runs. It returns
// domain.ErrNotConnected without a row, domain.ErrRequiresReconnect (as an
// *APIError carrying the reason) for an unusable grant, and
// domain.ErrTransientUpstream for timeouts, network errors and 5xx, which never
// change auth_status.
func (s *Service) GetAccessToken(ctx context.Context, provider string, projectID uuid.UUID) (string, error) {
	conn, err := s.GetConnection(ctx, provider, projectID)
	if err != nil {
		return "", err
	}
	if conn.AuthStatus == AuthStatusRequiresReconnect {
		return "", reconnectError(conn)
	}
	if token, ok := s.freshAccessToken(conn); ok {
		return token, nil
	}

	// The flight runs detached from any single caller's cancellation, bounded by
	// the OAuth client timeout; each caller still stops waiting on its own ctx.
	flightCtx := context.WithoutCancel(ctx)
	ch := s.refreshes.DoChan(provider+":"+projectID.String(), func() (any, error) {
		return s.refreshInFlight(flightCtx, provider, projectID)
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		return res.Val.(string), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// refreshInFlight runs inside the singleflight. It re-reads the row because a
// preceding flight may have refreshed it already.
func (s *Service) refreshInFlight(ctx context.Context, provider string, projectID uuid.UUID) (string, error) {
	conn, err := s.GetConnection(ctx, provider, projectID)
	if err != nil {
		return "", err
	}
	if conn.AuthStatus == AuthStatusRequiresReconnect {
		return "", reconnectError(conn)
	}
	if token, ok := s.freshAccessToken(conn); ok {
		return token, nil
	}
	if conn.RefreshTokenEnc == "" {
		return "", s.markReconnect(ctx, provider, projectID, &APIError{
			Sentinel: domain.ErrRequiresReconnect,
			API:      ResourceOAuthToken.apiName(),
			Reason:   ReasonMissingRefreshToken,
		})
	}
	refreshToken, err := s.open(conn.RefreshTokenEnc)
	if err != nil {
		return "", fmt.Errorf("google: decrypt stored refresh token: %w", err)
	}

	issuedAt := s.now()
	tok, err := s.client.refreshAccessToken(ctx, refreshToken)
	if err != nil {
		if errors.Is(err, domain.ErrRequiresReconnect) {
			return "", s.markReconnect(ctx, provider, projectID, err)
		}
		// Timeouts, network errors, 5xx and malformed bodies leave auth_status alone.
		return "", err
	}

	accessEnc, err := s.seal(tok.AccessToken)
	if err != nil {
		return "", fmt.Errorf("google: seal refreshed access token: %w", err)
	}
	refreshEnc := ""
	if tok.RefreshToken != "" {
		if refreshEnc, err = s.seal(tok.RefreshToken); err != nil {
			return "", fmt.Errorf("google: seal rotated refresh token: %w", err)
		}
	}
	// UpdateTokens touches only an existing row, so a disconnect that raced the
	// refresh surfaces as ErrNotConnected and never resurrects the row.
	if err := s.store.UpdateTokens(ctx, provider, projectID, TokenUpdate{
		AccessTokenEnc:  accessEnc,
		RefreshTokenEnc: refreshEnc,
		TokenExpiresAt:  issuedAt.Add(time.Duration(tok.ExpiresIn) * time.Second),
		Now:             s.now(),
	}); err != nil {
		return "", notConnected(err)
	}
	return tok.AccessToken, nil
}

// freshAccessToken decrypts the stored access token when it is valid beyond
// RefreshSkew. An undecryptable token is treated as stale.
func (s *Service) freshAccessToken(conn Connection) (string, bool) {
	if conn.AccessTokenEnc == "" || !conn.TokenExpiresAt.After(s.now().Add(RefreshSkew)) {
		return "", false
	}
	token, err := s.open(conn.AccessTokenEnc)
	if err != nil || token == "" {
		return "", false
	}
	return token, true
}

func (s *Service) open(ciphertext string) (string, error) {
	return config.DecryptSecretWithAAD(s.masterKey, ciphertext, []byte(config.GoogleOAuthTokensAAD))
}

// reconnectError is returned for a row already marked requires_reconnect.
func reconnectError(conn Connection) error {
	reason := ""
	if conn.LastErrorCode != nil {
		reason = *conn.LastErrorCode
	}
	return &APIError{Sentinel: domain.ErrRequiresReconnect, Reason: reason}
}

// markReconnect persists requires_reconnect with the error's reason and returns
// cause. A row deleted meanwhile yields domain.ErrNotConnected; any other store
// failure is logged and cause is still returned.
func (s *Service) markReconnect(ctx context.Context, provider string, projectID uuid.UUID, cause error) error {
	if err := s.setAuthStatus(ctx, provider, projectID, AuthStatusRequiresReconnect, reasonOf(cause, ReasonInvalidGrant)); err != nil {
		if errors.Is(err, domain.ErrNotConnected) {
			return err
		}
		s.logger.WarnContext(ctx, "google auth status update failed",
			slog.String("provider", provider), slog.String("project_id", projectID.String()),
			slog.String("cause", err.Error()))
	}
	return cause
}

// setAuthStatus writes status and its last_error_code (nil for an empty code).
func (s *Service) setAuthStatus(ctx context.Context, provider string, projectID uuid.UUID, status, code string) error {
	var lastErrorCode *string
	if code = strings.TrimSpace(domain.SanitizeNUL(code)); code != "" {
		lastErrorCode = &code
	}
	return notConnected(s.store.UpdateAuthStatus(ctx, provider, projectID, status, lastErrorCode, s.now()))
}

// reasonOf returns the *APIError reason in err, or fallback when there is none.
func reasonOf(err error, fallback string) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Reason != "" {
		return apiErr.Reason
	}
	return fallback
}
