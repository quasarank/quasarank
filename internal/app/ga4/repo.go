// Package ga4 owns the read-only GA4 property discovery, binding and report suite.
package ga4

import (
	"context"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
)

// ConnectionRepository is the backend-neutral GA4 persistence port (Spec 20 2.1). It
// reuses the Wave 10 ga4_connections row through the Google connection store, so
// BindGA4Property keeps that store's monotonic updated_at rule, and it reads
// projects.domain for self-referral checks.
//
// Callers always pass google.ProviderGA4 to GetConnection. A missing connection or
// project returns domain.ErrNotFound; GetProjectDomain returns nil for a NULL domain.
type ConnectionRepository interface {
	GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (google.Connection, error)
	BindGA4Property(ctx context.Context, projectID uuid.UUID, in google.GA4PropertyBinding) (google.Connection, error)
	GetProjectDomain(ctx context.Context, projectID uuid.UUID) (*string, error)
}
