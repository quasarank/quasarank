package ga4

import (
	"context"
	"net/url"
	"time"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// ClientOptionsForTest configures the unexported GA4 client for external tests.
type ClientOptionsForTest struct {
	Google    GoogleAccess
	HTTP      *netguard.Client
	Endpoints Endpoints
	Timeout   time.Duration
	Now       func() time.Time
}

// ClientForTest exposes the unexported GA4 request helpers to external tests.
type ClientForTest struct{ c *client }

// NewClientForTest builds the GA4 client from o.
func NewClientForTest(o ClientOptionsForTest) ClientForTest {
	return ClientForTest{c: newClient(clientOptions{
		Google:    o.Google,
		HTTP:      o.HTTP,
		Endpoints: o.Endpoints,
		Timeout:   o.Timeout,
		Now:       o.Now,
	})}
}

// Endpoints returns the resolved base URLs.
func (e ClientForTest) Endpoints() Endpoints { return e.c.endpoints }

// Timeout returns the resolved per-request timeout.
func (e ClientForTest) Timeout() time.Duration { return e.c.timeout }

// GetJSON calls getJSON.
func (e ClientForTest) GetJSON(ctx context.Context, conn google.Connection, api API, base, path string, q url.Values, out any) error {
	return e.c.getJSON(ctx, conn, api, base, path, q, out)
}

// PostJSON calls postJSON.
func (e ClientForTest) PostJSON(ctx context.Context, conn google.Connection, api API, base, path string, body, out any) error {
	return e.c.postJSON(ctx, conn, api, base, path, body, out)
}
