package gsc

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
)

// GSCReader is the narrow read-only Search Console port that other services
// (the opportunity scorer, and the Wave 50 dashboard and embeds) bind to
// instead of the gsc caches (Spec 4.3.8).
type GSCReader interface {
	GetConnectionSummary(ctx context.Context, projectID uuid.UUID) (ConnectionSummary, error)
	GetOverview(ctx context.Context, projectID uuid.UUID, q OverviewQuery) (Overview, error)
	QueryPerformance(ctx context.Context, projectID uuid.UUID, req PerformanceRequest) (PerformanceResult, error)
}

var _ GSCReader = (*Service)(nil)

// GetConnectionSummary describes the project's Search Console connection for
// readers such as the dashboard and the opportunity scorer. An unconnected
// project returns Connected false and a nil error; it makes no upstream call.
func (s *Service) GetConnectionSummary(ctx context.Context, projectID uuid.UUID) (ConnectionSummary, error) {
	conn, err := s.google.GetConnection(ctx, google.ProviderGSC, projectID)
	if errors.Is(err, domain.ErrNotConnected) {
		return ConnectionSummary{}, nil
	}
	if err != nil {
		return ConnectionSummary{}, err
	}
	return ConnectionSummary{
		Connected:       true,
		ConnectionID:    conn.ID,
		UpdatedAt:       conn.UpdatedAt,
		AuthStatus:      conn.AuthStatus,
		SiteURL:         conn.SiteURL,
		AccountEmail:    conn.AccountEmail,
		PermissionLevel: conn.PermissionLevel,
		LastErrorCode:   conn.LastErrorCode,
	}, nil
}
