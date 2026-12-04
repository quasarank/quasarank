package google

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
)

// DisconnectResult reports a disconnect. TokenRevoked is true only when this was
// the account's last grant and Google confirmed the revocation.
type DisconnectResult struct {
	Disconnected bool `json:"disconnected"`
	TokenRevoked bool `json:"token_revoked"`
}

// Disconnect removes the gsc or ga4 connection of a project, following Spec 3.5:
// it mints a token best-effort, deletes the row and the provider's fixed-key
// cache entries (gsc_sites, or ga4_properties and ga4_health), and revokes the grant at Google only when no other gsc or ga4 row still
// holds the same Google account. Revocation is best-effort: its failure keeps
// TokenRevoked false and never fails the disconnect. A missing row returns
// domain.ErrNotConnected; any provider other than gsc or ga4 returns
// domain.ErrValidation.
func (s *Service) Disconnect(ctx context.Context, provider string, projectID uuid.UUID) (DisconnectResult, error) {
	conn, err := s.GetConnection(ctx, provider, projectID)
	if err != nil {
		return DisconnectResult{}, err
	}
	token := s.revocationToken(ctx, conn)

	if err := s.store.DeleteConnection(ctx, provider, projectID); err != nil {
		return DisconnectResult{}, notConnected(err)
	}
	switch provider {
	case ProviderGSC:
		s.dropSitesCache(ctx, projectID, conn.GoogleAccountID)
	case ProviderGA4:
		s.dropGA4Caches(ctx, projectID, []string{conn.GoogleAccountID}, []string{derefString(conn.PropertyID)})
	}
	res := DisconnectResult{Disconnected: true}

	warn := func(msg string, err error) {
		attrs := []any{slog.String("provider", provider), slog.String("project_id", projectID.String())}
		if err != nil {
			attrs = append(attrs, slog.String("cause", err.Error()))
		}
		s.logger.WarnContext(ctx, msg, attrs...)
	}
	if token == "" {
		warn("google disconnect: no usable token to revoke", nil)
		return res, nil
	}
	shared, err := s.store.HasAnyConnectionForAccount(ctx, conn.GoogleAccountID)
	if err != nil {
		// Never revoke a grant another connection might still rely on.
		warn("google disconnect: sibling grant check failed; revocation skipped", err)
		return res, nil
	}
	if shared {
		return res, nil
	}
	if err := s.client.revokeToken(ctx, token); err != nil {
		warn("google disconnect: token revocation failed", err)
		return res, nil
	}
	res.TokenRevoked = true
	return res, nil
}

// revocationToken mints an access token best-effort and falls back to the stored
// refresh token, so a grant blocked for reconnect (for example by a missing
// scope) is still revoked. It returns "" when neither is usable.
func (s *Service) revocationToken(ctx context.Context, conn Connection) string {
	if token, err := s.GetAccessToken(ctx, conn.Provider, conn.ProjectID); err == nil {
		return token
	}
	if conn.RefreshTokenEnc == "" {
		return ""
	}
	token, err := s.open(conn.RefreshTokenEnc)
	if err != nil {
		return ""
	}
	return token
}
