package ga4

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// clientOptions wires a client. Empty Endpoints fields fall back to
// DefaultEndpoints, a zero Timeout to UpstreamTimeout, and nil Now and Logger
// to time.Now and a discarding logger.
type clientOptions struct {
	Google    GoogleAccess
	HTTP      *netguard.Client
	Endpoints Endpoints
	Timeout   time.Duration
	Now       func() time.Time
	Logger    *slog.Logger
}

// client sends authorized, read-only GA4 Admin and Data API requests through
// the outbound egress guard.
type client struct {
	google    GoogleAccess
	http      *netguard.Client
	endpoints Endpoints
	timeout   time.Duration
	now       func() time.Time
	logger    *slog.Logger
}

func newClient(o clientOptions) *client {
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = UpstreamTimeout
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &client{
		google:    o.Google,
		http:      o.HTTP,
		endpoints: o.Endpoints.withDefaults(),
		timeout:   timeout,
		now:       now,
		logger:    logger,
	}
}

// getJSON GETs base/path?q from api and decodes a 2xx body into out.
func (c *client) getJSON(ctx context.Context, conn google.Connection, api API, base, path string, q url.Values, out any) error {
	endpoint := joinEndpoint(base, path)
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	return c.call(ctx, conn.ProjectID, api, http.MethodGet, endpoint, nil, out)
}

// postJSON POSTs body, encoded as JSON, to base/path on api and decodes a 2xx
// body into out.
func (c *client) postJSON(ctx context.Context, conn google.Connection, api API, base, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return errors.New("ga4: encode request body: " + err.Error())
	}
	return c.call(ctx, conn.ProjectID, api, http.MethodPost, joinEndpoint(base, path), payload, out)
}

// joinEndpoint joins a base URL and a resource path such as
// "properties/123:runReport". Callers validate resource names first.
func joinEndpoint(base, path string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
}

// call runs one authorized GA4 request (Spec 3.1). It mints a "ga4" access
// token, sends the request under the upstream timeout, classifies the status
// with the single Google classifier against api's resource, and reports every
// reached response through RecordAPIOutcome: nil on 2xx, the classified
// *google.APIError otherwise. Token errors come back unchanged (GetAccessToken
// already recorded them), and transport failures are never reported. A 2xx body
// that does not decode into out is ErrMalformedResponse.
func (c *client) call(ctx context.Context, projectID uuid.UUID, api API, method, endpoint string, payload []byte, out any) error {
	token, err := c.google.GetAccessToken(ctx, google.ProviderGA4, projectID)
	if err != nil {
		return err
	}
	status, header, body, err := google.DoJSON(ctx, c.http, c.timeout, method, endpoint, payload, token)
	if err != nil {
		return google.WithAPIName(err, string(api))
	}
	err = google.WithAPIName(google.ClassifyAPIResponse(status, header, body, api.resource(), c.now()), string(api))
	google.RecordOutcomeBestEffort(ctx, c.google, c.logger, google.ProviderGA4, projectID, err)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if json.Unmarshal(body, out) != nil {
		return google.MalformedResponse(api.resource(), status, "GA4 response body does not match the expected JSON shape")
	}
	return nil
}
