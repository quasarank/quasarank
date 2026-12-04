package ga4

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// ServiceOptions wires a Service. Repo, Google and Projects are required; HTTP
// comes from the outbound egress guard. Empty Endpoints fields fall back to
// DefaultEndpoints and a zero UpstreamTimeout to UpstreamTimeout; nil Now and
// Logger fall back to time.Now and a discarding logger. A nil Cache disables
// caching.
type ServiceOptions struct {
	Repo            ConnectionRepository
	Google          GoogleAccess
	Projects        google.ProjectLookup
	HTTP            *netguard.Client
	Cache           *filecache.Store
	Endpoints       Endpoints
	Now             func() time.Time
	UpstreamTimeout time.Duration
	Logger          *slog.Logger
}

// Service discovers and binds a project's GA4 property and serves its read-only
// reports behind versioned file caches.
type Service struct {
	repo     ConnectionRepository
	projects google.ProjectLookup
	client   *client
	cache    *filecache.Store
	now      func() time.Time
	logger   *slog.Logger
}

// NewService builds a Service from opts.
func NewService(opts ServiceOptions) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{
		repo:     opts.Repo,
		projects: opts.Projects,
		client: newClient(clientOptions{
			Google:    opts.Google,
			HTTP:      opts.HTTP,
			Endpoints: opts.Endpoints,
			Timeout:   opts.UpstreamTimeout,
			Now:       now,
			Logger:    logger,
		}),
		cache:  opts.Cache,
		now:    now,
		logger: logger,
	}
}

// ConnectionSummary describes a project's GA4 connection for readers such as
// the status views, MCP account checks and the opportunity scorer. Pointer
// fields are nil when the column is NULL. The not-connected summary has a zero
// UpdatedAt, which the wire omits rather than presenting as a timestamp.
type ConnectionSummary struct {
	Connected            bool      `json:"connected"`
	GoogleAccountID      string    `json:"google_account_id"`
	AuthStatus           string    `json:"auth_status"`
	AccountEmail         *string   `json:"account_email"`
	PropertyID           *string   `json:"property_id"`
	PropertyDisplayName  *string   `json:"property_display_name"`
	PropertyTimeZone     *string   `json:"property_time_zone"`
	PropertyCurrencyCode *string   `json:"property_currency_code"`
	UpdatedAt            time.Time `json:"updated_at,omitzero"`
}

// GetConnectionSummary reads the project's GA4 connection without any upstream
// call. A project with no GA4 row returns the zero summary (Connected false)
// and a nil error; an unknown or archived project returns domain.ErrNotFound.
func (s *Service) GetConnectionSummary(ctx context.Context, projectID uuid.UUID) (ConnectionSummary, error) {
	conn, err := s.connection(ctx, projectID)
	if errors.Is(err, domain.ErrNotConnected) {
		return ConnectionSummary{}, nil
	}
	if err != nil {
		return ConnectionSummary{}, err
	}
	return ConnectionSummary{
		Connected:            true,
		GoogleAccountID:      conn.GoogleAccountID,
		AuthStatus:           conn.AuthStatus,
		AccountEmail:         conn.AccountEmail,
		PropertyID:           conn.PropertyID,
		PropertyDisplayName:  conn.PropertyDisplayName,
		PropertyTimeZone:     conn.PropertyTimeZone,
		PropertyCurrencyCode: conn.PropertyCurrencyCode,
		UpdatedAt:            conn.UpdatedAt,
	}, nil
}

// connection resolves the project, rejecting unknown and archived projects
// with domain.ErrNotFound, and then loads its GA4 row. A missing row is
// domain.ErrNotConnected (R20-F1).
func (s *Service) connection(ctx context.Context, projectID uuid.UUID) (google.Connection, error) {
	if _, err := s.projects.Get(ctx, projectID, false); err != nil {
		return google.Connection{}, err
	}
	conn, err := s.repo.GetConnection(ctx, google.ProviderGA4, projectID)
	if err != nil {
		return google.Connection{}, notConnected(err)
	}
	return conn, nil
}

// notConnected maps the port's domain.ErrNotFound for a missing GA4 row to
// domain.ErrNotConnected.
func notConnected(err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ErrNotConnected
	}
	return err
}
