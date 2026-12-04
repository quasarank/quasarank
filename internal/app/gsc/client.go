package gsc

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// searchConsoleAPI is the human API name carried on every *google.APIError this
// package returns.
const searchConsoleAPI = "Search Console API"

// defaultGSCTimeout bounds every Search Console round trip (D3).
const defaultGSCTimeout = 60 * time.Second

// Endpoints holds the Search Console base URLs and the per-request timeout.
// Tests point the URLs at loopback fakes; production uses DefaultEndpoints.
type Endpoints struct {
	WebmastersBaseURL string
	InspectionBaseURL string
	Timeout           time.Duration
}

// DefaultEndpoints returns the Spec 4.1 production base URLs and the 60s timeout.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		WebmastersBaseURL: "https://www.googleapis.com/webmasters/v3",
		InspectionBaseURL: "https://searchconsole.googleapis.com/v1",
		Timeout:           defaultGSCTimeout,
	}
}

// withDefaults fills every empty field from DefaultEndpoints and trims trailing slashes.
func (e Endpoints) withDefaults() Endpoints {
	d := DefaultEndpoints()
	if e.WebmastersBaseURL == "" {
		e.WebmastersBaseURL = d.WebmastersBaseURL
	}
	if e.InspectionBaseURL == "" {
		e.InspectionBaseURL = d.InspectionBaseURL
	}
	if e.Timeout <= 0 {
		e.Timeout = d.Timeout
	}
	e.WebmastersBaseURL = strings.TrimRight(e.WebmastersBaseURL, "/")
	e.InspectionBaseURL = strings.TrimRight(e.InspectionBaseURL, "/")
	return e
}

// GoogleAccess is the narrow slice of the Google connection service this
// package needs; *google.Service satisfies it.
type GoogleAccess interface {
	google.TokenProvider
	GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (google.Connection, error)
	BindGSCSite(ctx context.Context, projectID uuid.UUID, siteURL, permissionLevel string) (google.Connection, error)
	RecordAPIOutcome(ctx context.Context, provider string, projectID uuid.UUID, err error) error
}

var _ GoogleAccess = (*google.Service)(nil)

// ServiceOptions wires a Service. HTTP comes from the outbound egress guard.
// Empty Endpoints fields fall back to DefaultEndpoints; a zero
// InspectConcurrency means InspectConcurrency and larger values are capped at
// MaxInspectConcurrency; nil Now and Logger fall back to time.Now and a
// discarding logger. A nil Cache disables caching.
type ServiceOptions struct {
	Google             GoogleAccess
	Cache              *filecache.Store
	HTTP               *netguard.Client
	Endpoints          Endpoints
	InspectConcurrency int
	Now                func() time.Time
	Logger             *slog.Logger
}

// Service reads Search Console data for a project's bound site.
type Service struct {
	google             GoogleAccess
	cache              *filecache.Store
	http               *netguard.Client
	endpoints          Endpoints
	inspectConcurrency int
	now                func() time.Time
	logger             *slog.Logger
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
	concurrency := opts.InspectConcurrency
	switch {
	case concurrency <= 0:
		concurrency = InspectConcurrency
	case concurrency > MaxInspectConcurrency:
		concurrency = MaxInspectConcurrency
	}
	return &Service{
		google:             opts.Google,
		cache:              opts.Cache,
		http:               opts.HTTP,
		endpoints:          opts.Endpoints.withDefaults(),
		inspectConcurrency: concurrency,
		now:                now,
		logger:             logger,
	}
}

// today returns the current UTC calendar day.
func (s *Service) today() time.Time {
	return utcDay(s.now())
}

// binding is a project's GSC connection together with its bound site.
type binding struct {
	projectID uuid.UUID
	conn      google.Connection
	siteURL   string
}

// boundSite loads the project's gsc connection and requires a bound site:
// no row is domain.ErrNotConnected, a NULL site_url is domain.ErrPropertyNotSelected.
func (s *Service) boundSite(ctx context.Context, projectID uuid.UUID) (binding, error) {
	conn, err := s.google.GetConnection(ctx, google.ProviderGSC, projectID)
	if err != nil {
		return binding{}, err
	}
	if conn.SiteURL == nil || *conn.SiteURL == "" {
		return binding{}, domain.ErrPropertyNotSelected
	}
	return binding{projectID: projectID, conn: conn, siteURL: *conn.SiteURL}, nil
}

// apiResponse is one completed upstream round trip.
type apiResponse struct {
	status int
	header http.Header
	body   []byte
}

// call runs one authorized Search Console request (Spec 4.2): it mints an
// access token, sends the request under the GSC timeout, classifies the status
// against res, and records the outcome on the connection so auth_status follows
// it (D10). decode validates a 2xx body; its error should come from
// google.MalformedResponse with google.ResourceGSCSite. Token-mint failures are
// returned as is, because GetAccessToken already recorded them. Every
// *google.APIError returned names the Search Console API.
func (s *Service) call(ctx context.Context, projectID uuid.UUID, method, endpoint string, payload []byte, res google.Resource, decode func(apiResponse) error) error {
	token, err := s.google.GetAccessToken(ctx, google.ProviderGSC, projectID)
	if err != nil {
		return err
	}
	status, header, body, err := google.DoJSON(ctx, s.http, s.endpoints.Timeout, method, endpoint, payload, token)
	resp := apiResponse{status: status, header: header, body: body}
	if err == nil {
		err = google.ClassifyAPIResponse(resp.status, resp.header, resp.body, res, s.now())
	}
	err = google.WithAPIName(err, searchConsoleAPI)
	// Transport failures and caller cancellations say nothing about the grant;
	// RecordAPIOutcome ignores them, so only reached responses are recorded (D10).
	if resp.status != 0 {
		google.RecordOutcomeBestEffort(ctx, s.google, s.logger, google.ProviderGSC, projectID, err)
	}
	if err != nil {
		return err
	}
	return decode(resp)
}
