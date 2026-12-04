package google

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/quasarank/quasarank/internal/app/projects"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// GSCSitesCacheNamespace holds the per-account Search Console site list.
const GSCSitesCacheNamespace = "gsc_sites"

// GSCSitesCacheKey is the fixed gsc_sites key for one project and Google account.
func GSCSitesCacheKey(projectID uuid.UUID, googleAccountID string) string {
	return fmt.Sprintf("v1:project:%s:acct:%s:sites", projectID, googleAccountID)
}

// Fixed-key GA4 cache namespaces (Spec 20 2.2). The ga4 package reads and
// writes them; this service deletes them on OAuth connect and disconnect.
const (
	GA4PropertiesCacheNamespace = "ga4_properties"
	GA4HealthCacheNamespace     = "ga4_health"
)

// GA4PropertiesCacheKey is the fixed ga4_properties key for one project and
// Google account.
func GA4PropertiesCacheKey(projectID uuid.UUID, googleAccountID string) string {
	return fmt.Sprintf("v1:project:%s:acct:%s:properties", projectID, googleAccountID)
}

// GA4HealthCacheKey is the fixed ga4_health key for one project and GA4 property.
func GA4HealthCacheKey(projectID uuid.UUID, propertyID string) string {
	return fmt.Sprintf("v1:project:%s:prop:%s:health", projectID, propertyID)
}

// ProjectLookup resolves projects; *projects.Service satisfies it.
type ProjectLookup interface {
	Get(ctx context.Context, id uuid.UUID, includeArchived bool) (projects.Project, error)
}

// ServiceOptions wires a Service. OAuth comes from cfg.External.GoogleOAuth, MasterKey
// from config.ResolveMasterKey and HTTP from the outbound egress guard. Empty
// Endpoints fields fall back to DefaultClientOptions; nil States, Now and Logger
// fall back to a fresh store, time.Now and a discarding logger.
type ServiceOptions struct {
	OAuth     config.GoogleOAuthConfig
	MasterKey []byte
	Store     ConnectionStore
	Projects  ProjectLookup
	Cache     *filecache.Store
	HTTP      *netguard.Client
	Endpoints ClientOptions
	States    *StateStore
	Now       func() time.Time
	Logger    *slog.Logger
}

// Service owns the local Google OAuth 2.0 + PKCE consent flow and the encrypted
// gsc_connections and ga4_connections rows it produces.
type Service struct {
	oauth     config.GoogleOAuthConfig
	masterKey []byte
	store     ConnectionStore
	projects  ProjectLookup
	cache     *filecache.Store
	endpoints ClientOptions
	client    *oauthClient
	states    *StateStore
	now       func() time.Time
	logger    *slog.Logger
	// refreshes coalesces concurrent token refreshes per provider and project.
	refreshes singleflight.Group
}

// NewService builds a Service from opts.
func NewService(opts ServiceOptions) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	states := opts.States
	if states == nil {
		states = NewStateStore(now)
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	endpoints := opts.Endpoints.withDefaults()
	client := newOAuthClient(endpoints, opts.HTTP, opts.OAuth)
	client.now = now
	return &Service{
		oauth:     opts.OAuth,
		masterKey: opts.MasterKey,
		store:     opts.Store,
		projects:  opts.Projects,
		cache:     opts.Cache,
		endpoints: endpoints,
		client:    client,
		states:    states,
		now:       now,
		logger:    logger,
	}
}

// OAuthConfigured reports whether a Google OAuth client id is set.
func (s *Service) OAuthConfigured() bool {
	return strings.TrimSpace(s.oauth.ClientID) != ""
}
