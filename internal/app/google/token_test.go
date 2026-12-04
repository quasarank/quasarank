package google_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

var _ google.TokenProvider = (*google.Service)(nil)

// withEndpoints points the token and revoke endpoints at base and, when timeout
// is positive, shortens the per-request OAuth timeout.
func withEndpoints(base string, timeout time.Duration) func(*google.ServiceOptions) {
	return func(o *google.ServiceOptions) {
		o.Endpoints.TokenURL = base + "/token"
		o.Endpoints.RevokeURL = base + "/revoke"
		if timeout > 0 {
			o.Endpoints.Timeout = timeout
		}
	}
}

// seedConn stores a connection whose plaintext access token is accessPlain and
// whose token expires at expiresAt. An empty refreshPlain stores no refresh token.
func (h *harness) seedConn(t *testing.T, provider, account, accessPlain, refreshPlain string, expiresAt time.Time) google.Connection {
	t.Helper()
	access, err := config.EncryptSecretWithAAD(testMasterKey, accessPlain, []byte(config.GoogleOAuthTokensAAD))
	if err != nil {
		t.Fatalf("encrypt access: %v", err)
	}
	refresh := ""
	if refreshPlain != "" {
		if refresh, err = config.EncryptSecretWithAAD(testMasterKey, refreshPlain, []byte(config.GoogleOAuthTokensAAD)); err != nil {
			t.Fatalf("encrypt refresh: %v", err)
		}
	}
	conn, err := h.store.ConnectionStore.UpsertConnection(h.ctx, google.UpsertConnectionInput{
		ID: uuid.New(), ProjectID: h.projectID, Provider: provider, GoogleAccountID: account,
		AccessTokenEnc: access, RefreshTokenEnc: refresh, TokenExpiresAt: expiresAt,
		GrantedScopes: "seeded", Now: h.clk.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("seed %s connection: %v", provider, err)
	}
	return conn
}

func pathCalls(srv *dummyvendor.Server, path string) []dummyvendor.Call {
	var out []dummyvendor.Call
	for _, c := range srv.Calls() {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func requireStatus(t *testing.T, conn google.Connection, status string, lastErrorCode *string) {
	t.Helper()
	if conn.AuthStatus != status {
		t.Fatalf("auth_status = %q, want %q", conn.AuthStatus, status)
	}
	switch {
	case lastErrorCode == nil && conn.LastErrorCode != nil:
		t.Fatalf("last_error_code = %q, want NULL", *conn.LastErrorCode)
	case lastErrorCode != nil && (conn.LastErrorCode == nil || *conn.LastErrorCode != *lastErrorCode):
		t.Fatalf("last_error_code = %v, want %q", conn.LastErrorCode, *lastErrorCode)
	}
}

func strPtr(s string) *string { return &s }

// gatedStore closes ready once GetConnection has been called want times.
type gatedStore struct {
	google.ConnectionStore
	gets  atomic.Int32
	want  int32
	once  sync.Once
	ready chan struct{}
}

func (g *gatedStore) GetConnection(ctx context.Context, provider string, projectID uuid.UUID) (google.Connection, error) {
	if g.gets.Add(1) >= g.want {
		g.once.Do(func() { close(g.ready) })
	}
	return g.ConnectionStore.GetConnection(ctx, provider, projectID)
}

func TestTokenProvider_SingleflightRefreshAndClassification(t *testing.T) {
	t.Run("token valid beyond the skew makes zero token calls", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-still-valid", "refresh-A", h.clk.Now().Add(5*time.Minute))

		got, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
		if err != nil || got != "ya29-still-valid" {
			t.Fatalf("GetAccessToken = %q, %v; want ya29-still-valid, nil", got, err)
		}
		if n := len(pathCalls(srv, "/token")); n != 0 {
			t.Fatalf("token calls = %d, want 0", n)
		}
		if google.RefreshSkew != 30*time.Second {
			t.Fatalf("RefreshSkew = %v, want 30s", google.RefreshSkew)
		}
	})

	t.Run("token inside the skew refreshes once and persists the new token", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, goldenVendor, "token-refresh-200"))
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-expiring", "refresh-A", h.clk.Now().Add(20*time.Second))

		got, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
		if err != nil || got != "ya29-refreshed" {
			t.Fatalf("GetAccessToken = %q, %v; want ya29-refreshed, nil", got, err)
		}
		calls := pathCalls(srv, "/token")
		if len(calls) != 1 {
			t.Fatalf("token calls = %d, want 1", len(calls))
		}
		form, _ := url.ParseQuery(string(calls[0].Body))
		if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "refresh-A" {
			t.Fatalf("refresh form = %v", form)
		}
		conn := h.get(t, google.ProviderGSC)
		if decryptToken(t, conn.AccessTokenEnc) != "ya29-refreshed" {
			t.Fatal("stored access token is not the refreshed token")
		}
		if decryptToken(t, conn.RefreshTokenEnc) != "refresh-A" {
			t.Fatal("refresh token without rotation must be kept")
		}
		if want := h.clk.Now().Add(3599 * time.Second); !conn.TokenExpiresAt.Equal(want) {
			t.Fatalf("token_expires_at = %v, want %v", conn.TokenExpiresAt, want)
		}
		requireStatus(t, conn, google.AuthStatusActive, nil)

		// The refreshed token is now fresh: no further token call.
		if got, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID); err != nil || got != "ya29-refreshed" {
			t.Fatalf("second GetAccessToken = %q, %v", got, err)
		}
		if n := len(pathCalls(srv, "/token")); n != 1 {
			t.Fatalf("token calls after second read = %d, want 1", n)
		}
	})

	t.Run("ten concurrent callers share one refresh and a rotated refresh token is re-encrypted", func(t *testing.T) {
		const callers = 10
		gate := &gatedStore{want: callers + 1, ready: make(chan struct{})}
		var tokenCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/token" {
				http.NotFound(w, r)
				return
			}
			tokenCalls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			// Hold the refresh until every caller has read the stale row.
			select {
			case <-gate.ready:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, tokenJSON("ya29-refreshed", "rotated-refresh", ""))
		}))
		t.Cleanup(srv.Close)
		h := newHarness(t, func(o *google.ServiceOptions) {
			withEndpoints(srv.URL, 0)(o)
			gate.ConnectionStore = o.Store
			o.Store = gate
		})
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-expiring", "refresh-A", h.clk.Now().Add(20*time.Second))

		var wg sync.WaitGroup
		results := make([]string, callers)
		errs := make([]error, callers)
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
			}()
		}
		wg.Wait()
		for i := range callers {
			if errs[i] != nil || results[i] != "ya29-refreshed" {
				t.Fatalf("caller %d: %q, %v; want ya29-refreshed, nil", i, results[i], errs[i])
			}
		}
		if n := tokenCalls.Load(); n != 1 {
			t.Fatalf("token calls = %d, want exactly 1", n)
		}
		conn := h.get(t, google.ProviderGSC)
		if conn.RefreshTokenEnc == "rotated-refresh" || decryptToken(t, conn.RefreshTokenEnc) != "rotated-refresh" {
			t.Fatal("rotated refresh token must be stored encrypted")
		}
		if decryptToken(t, conn.AccessTokenEnc) != "ya29-refreshed" {
			t.Fatal("stored access token is not the refreshed token")
		}
	})

	transient := []struct {
		name    string
		enqueue func(*dummyvendor.Server)
		timeout bool
	}{
		{"503", func(s *dummyvendor.Server) { s.Enqueue(dummyvendor.Load(t, goldenVendor, "token-unavailable-503")) }, false},
		{"hang", func(s *dummyvendor.Server) { s.EnqueueFault(http.MethodPost, "/token", dummyvendor.FaultHang) }, true},
	}
	for _, tc := range transient {
		t.Run(tc.name+" is transient and leaves auth_status untouched", func(t *testing.T) {
			srv := dummyvendor.New(t)
			tc.enqueue(srv)
			h := newHarness(t, withEndpoints(srv.URL(), 150*time.Millisecond))
			h.seedConn(t, google.ProviderGSC, accountA, "ya29-expired", "refresh-A", h.clk.Now().Add(-time.Minute))

			_, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
			if !errors.Is(err, domain.ErrTransientUpstream) {
				t.Fatalf("error = %v, want ErrTransientUpstream", err)
			}
			var apiErr *google.APIError
			if !errors.As(err, &apiErr) || apiErr.Timeout != tc.timeout {
				t.Fatalf("APIError = %+v, want Timeout %v", apiErr, tc.timeout)
			}
			requireStatus(t, h.get(t, google.ProviderGSC), google.AuthStatusActive, nil)
			for _, w := range h.store.writes() {
				if w == "update_auth_status:gsc" || w == "update_tokens:gsc" {
					t.Fatalf("transient failure wrote %s", w)
				}
			}
		})
	}

	t.Run("invalid_grant requires reconnect and later calls skip the token endpoint", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, goldenVendor, "token-invalid-grant-400"))
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-expired", "refresh-A", h.clk.Now().Add(-time.Minute))

		_, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
		if !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Fatalf("error = %v, want ErrRequiresReconnect", err)
		}
		requireStatus(t, h.get(t, google.ProviderGSC), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInvalidGrant))

		_, err = h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
		if !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Fatalf("second error = %v, want ErrRequiresReconnect", err)
		}
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || apiErr.Reason != google.ReasonInvalidGrant {
			t.Fatalf("second error = %#v, want reason invalid_grant", err)
		}
		if n := len(pathCalls(srv, "/token")); n != 1 {
			t.Fatalf("token calls = %d, want 1", n)
		}
	})

	t.Run("requires_reconnect blocks even a fresh token", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-fresh", "refresh-A", h.clk.Now().Add(time.Hour))
		if err := h.store.ConnectionStore.UpdateAuthStatus(h.ctx, google.ProviderGSC, h.projectID,
			google.AuthStatusRequiresReconnect, strPtr(google.ReasonInsufficientScope), h.clk.Now()); err != nil {
			t.Fatalf("UpdateAuthStatus: %v", err)
		}
		_, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
		if !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Fatalf("error = %v, want ErrRequiresReconnect", err)
		}
		if n := len(srv.Calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})

	t.Run("empty refresh token records missing_refresh_token", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGA4, accountA, "ya29-expired", "", h.clk.Now().Add(-time.Minute))

		_, err := h.svc.GetAccessToken(h.ctx, google.ProviderGA4, h.projectID)
		if !errors.Is(err, domain.ErrRequiresReconnect) {
			t.Fatalf("error = %v, want ErrRequiresReconnect", err)
		}
		var apiErr *google.APIError
		if !errors.As(err, &apiErr) || apiErr.Reason != google.ReasonMissingRefreshToken {
			t.Fatalf("error = %#v, want reason missing_refresh_token", err)
		}
		requireStatus(t, h.get(t, google.ProviderGA4), google.AuthStatusRequiresReconnect, strPtr(google.ReasonMissingRefreshToken))
		if n := len(srv.Calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})

	t.Run("no row is not connected and a bad provider is a validation error", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		if _, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID); !errors.Is(err, domain.ErrNotConnected) {
			t.Fatalf("error = %v, want ErrNotConnected", err)
		}
		if _, err := h.svc.GetConnection(h.ctx, google.ProviderGA4, h.projectID); !errors.Is(err, domain.ErrNotConnected) {
			t.Fatalf("GetConnection error = %v, want ErrNotConnected", err)
		}
		if _, err := h.svc.GetAccessToken(h.ctx, google.ProviderBoth, h.projectID); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("both error = %v, want ErrValidation", err)
		}
	})
}

func TestTokenProvider_RefreshAfterDisconnectDoesNotResurrectRow(t *testing.T) {
	var h *harness
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if err := h.store.ConnectionStore.DeleteConnection(r.Context(), google.ProviderGSC, h.projectID); err != nil {
			t.Errorf("delete inside token handler: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, tokenJSON("ya29-refreshed", "rotated-refresh", ""))
	}))
	t.Cleanup(srv.Close)
	h = newHarness(t, withEndpoints(srv.URL, 0))
	h.seedConn(t, google.ProviderGSC, accountA, "ya29-expired", "refresh-A", h.clk.Now().Add(-time.Minute))

	_, err := h.svc.GetAccessToken(h.ctx, google.ProviderGSC, h.projectID)
	if !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("error = %v, want ErrNotConnected", err)
	}
	if _, err := h.store.ConnectionStore.GetConnection(h.ctx, google.ProviderGSC, h.projectID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("row after refresh = %v, want ErrNotFound (row must stay deleted)", err)
	}
}

func TestDisconnect_RevokesOnlyLastGrant(t *testing.T) {
	t.Run("sibling grant skips revoke and the last grant revokes once", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
		h.seedConn(t, google.ProviderGA4, accountA, "ya29-ga4-A", "refresh-A", h.clk.Now().Add(time.Hour))
		sitesKey := google.GSCSitesCacheKey(h.projectID, accountA)
		if err := h.cache.Set(google.GSCSitesCacheNamespace, sitesKey, 1, time.Hour, map[string]string{"k": "v"}); err != nil {
			t.Fatalf("seed sites cache: %v", err)
		}

		res, err := h.svc.Disconnect(h.ctx, google.ProviderGSC, h.projectID)
		if err != nil || res != (google.DisconnectResult{Disconnected: true, TokenRevoked: false}) {
			t.Fatalf("Disconnect(gsc) = %+v, %v; want {true false}, nil", res, err)
		}
		if n := len(pathCalls(srv, "/revoke")); n != 0 {
			t.Fatalf("revoke calls = %d, want 0 while a ga4 grant remains", n)
		}
		if _, err := h.store.ConnectionStore.GetConnection(h.ctx, google.ProviderGSC, h.projectID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("gsc row after disconnect: %v, want ErrNotFound", err)
		}
		var cached map[string]string
		if hit, _ := h.cache.Get(google.GSCSitesCacheNamespace, sitesKey, 1, &cached); hit {
			t.Fatal("gsc_sites cache entry survived disconnect")
		}
		h.get(t, google.ProviderGA4)

		srv.Enqueue(dummyvendor.Load(t, goldenVendor, "revoke-200"))
		res, err = h.svc.Disconnect(h.ctx, google.ProviderGA4, h.projectID)
		if err != nil || res != (google.DisconnectResult{Disconnected: true, TokenRevoked: true}) {
			t.Fatalf("Disconnect(ga4) = %+v, %v; want {true true}, nil", res, err)
		}
		revokes := pathCalls(srv, "/revoke")
		if len(revokes) != 1 {
			t.Fatalf("revoke calls = %d, want 1", len(revokes))
		}
		form, _ := url.ParseQuery(string(revokes[0].Body))
		if form.Get("token") != "ya29-ga4-A" {
			t.Fatal("revoke must send the minted access token of the deleted grant")
		}
		if n := len(pathCalls(srv, "/token")); n != 0 {
			t.Fatalf("token calls = %d, want 0 for a fresh access token", n)
		}
		if _, err := h.store.ConnectionStore.GetConnection(h.ctx, google.ProviderGA4, h.projectID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("ga4 row after disconnect: %v, want ErrNotFound", err)
		}
	})

	t.Run("revoke invalid_token 400 counts as revoked", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, goldenVendor, "revoke-invalid-token-400"))
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))

		res, err := h.svc.Disconnect(h.ctx, google.ProviderGSC, h.projectID)
		if err != nil || res != (google.DisconnectResult{Disconnected: true, TokenRevoked: true}) {
			t.Fatalf("Disconnect = %+v, %v; want {true true}, nil", res, err)
		}
	})

	t.Run("reconnect-blocked row still revokes with the stored refresh token", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, goldenVendor, "revoke-200"))
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
		if err := h.store.ConnectionStore.UpdateAuthStatus(h.ctx, google.ProviderGSC, h.projectID,
			google.AuthStatusRequiresReconnect, strPtr(google.ReasonInsufficientScope), h.clk.Now()); err != nil {
			t.Fatalf("UpdateAuthStatus: %v", err)
		}

		res, err := h.svc.Disconnect(h.ctx, google.ProviderGSC, h.projectID)
		if err != nil || res != (google.DisconnectResult{Disconnected: true, TokenRevoked: true}) {
			t.Fatalf("Disconnect = %+v, %v; want {true true}, nil", res, err)
		}
		revokes := pathCalls(srv, "/revoke")
		if len(revokes) != 1 {
			t.Fatalf("revoke calls = %d, want 1", len(revokes))
		}
		if form, _ := url.ParseQuery(string(revokes[0].Body)); form.Get("token") != "refresh-A" {
			t.Fatal("revoke must fall back to the stored refresh token")
		}
	})

	t.Run("revoke transport error still disconnects", func(t *testing.T) {
		srv := dummyvendor.New(t)
		srv.EnqueueFault(http.MethodPost, "/revoke", dummyvendor.FaultReset)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))

		res, err := h.svc.Disconnect(h.ctx, google.ProviderGSC, h.projectID)
		if err != nil || res != (google.DisconnectResult{Disconnected: true, TokenRevoked: false}) {
			t.Fatalf("Disconnect = %+v, %v; want {true false}, nil", res, err)
		}
		if _, err := h.store.ConnectionStore.GetConnection(h.ctx, google.ProviderGSC, h.projectID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("row after disconnect: %v, want ErrNotFound", err)
		}
	})

	t.Run("both is a validation error and no row is not connected", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		if _, err := h.svc.Disconnect(h.ctx, google.ProviderBoth, h.projectID); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("Disconnect(both) = %v, want ErrValidation", err)
		}
		if _, err := h.svc.Disconnect(h.ctx, google.ProviderGSC, h.projectID); !errors.Is(err, domain.ErrNotConnected) {
			t.Fatalf("Disconnect(no row) = %v, want ErrNotConnected", err)
		}
		if n := len(srv.Calls()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})

	t.Run("result JSON uses snake_case", func(t *testing.T) {
		raw, err := json.Marshal(google.DisconnectResult{Disconnected: true, TokenRevoked: true})
		if err != nil || string(raw) != `{"disconnected":true,"token_revoked":true}` {
			t.Fatalf("json = %s, %v", raw, err)
		}
	})
}

func TestStatus_UnconfiguredReturnsShape(t *testing.T) {
	h := newHarness(t, func(o *google.ServiceOptions) { o.OAuth = config.GoogleOAuthConfig{} })
	st, err := h.svc.Status(h.ctx, h.projectID)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.OAuthConfigured || st.GSC.Connected || st.GA4.Connected {
		t.Fatalf("status = %+v, want unconfigured and disconnected", st)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"oauth_configured":false,` +
		`"gsc":{"connected":false,"auth_status":null,"site_url":null,"account_email":null,"last_error_code":null},` +
		`"ga4":{"connected":false,"auth_status":null,"property_id":null,"property_display_name":null,"property_time_zone":null,"property_currency_code":null,"account_email":null,"last_error_code":null}}`
	if string(raw) != want {
		t.Fatalf("json =\n%s\nwant\n%s", raw, want)
	}
}

func TestStatus_ConnectedRowsMapped(t *testing.T) {
	h := newHarness(t, nil)
	h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
	h.seedConn(t, google.ProviderGA4, accountA, "ya29-ga4-A", "refresh-A", h.clk.Now().Add(time.Hour))
	if _, err := h.svc.BindGSCSite(h.ctx, h.projectID, "sc-domain:example.com", "siteOwner"); err != nil {
		t.Fatalf("BindGSCSite: %v", err)
	}
	if _, err := h.store.ConnectionStore.BindGA4Property(h.ctx, h.projectID, google.GA4PropertyBinding{
		PropertyID: "properties/123456", DisplayName: "Example", TimeZone: "Europe/Berlin", CurrencyCode: "EUR", Now: h.clk.Now(),
	}); err != nil {
		t.Fatalf("BindGA4Property: %v", err)
	}
	if err := h.store.ConnectionStore.UpdateAuthStatus(h.ctx, google.ProviderGA4, h.projectID,
		google.AuthStatusAPIDisabled, strPtr(google.ReasonServiceDisabled), h.clk.Now()); err != nil {
		t.Fatalf("UpdateAuthStatus: %v", err)
	}

	st, err := h.svc.Status(h.ctx, h.projectID)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.OAuthConfigured || !st.GSC.Connected || !st.GA4.Connected {
		t.Fatalf("status = %+v", st)
	}
	if *st.GSC.AuthStatus != google.AuthStatusActive || *st.GSC.SiteURL != "sc-domain:example.com" || st.GSC.LastErrorCode != nil {
		t.Fatalf("gsc status = %+v", st.GSC)
	}
	if *st.GA4.AuthStatus != google.AuthStatusAPIDisabled || *st.GA4.PropertyID != "properties/123456" ||
		*st.GA4.PropertyDisplayName != "Example" || *st.GA4.PropertyTimeZone != "Europe/Berlin" ||
		st.GA4.PropertyCurrencyCode == nil || *st.GA4.PropertyCurrencyCode != "EUR" ||
		*st.GA4.LastErrorCode != google.ReasonServiceDisabled {
		t.Fatalf("ga4 status = %+v", st.GA4)
	}

	if _, err := h.svc.Status(h.ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Status(unknown project) = %v, want ErrNotFound", err)
	}
}

func TestBindGSCSite_SanitizesAndDropsSitesCache(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.svc.BindGSCSite(h.ctx, h.projectID, "sc-domain:example.com", "siteOwner"); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("BindGSCSite(no row) = %v, want ErrNotConnected", err)
	}
	h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
	if _, err := h.svc.BindGSCSite(h.ctx, h.projectID, " \x00 ", "siteOwner"); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("BindGSCSite(blank) = %v, want ErrValidation", err)
	}
	sitesKey := google.GSCSitesCacheKey(h.projectID, accountA)
	if err := h.cache.Set(google.GSCSitesCacheNamespace, sitesKey, 1, time.Hour, map[string]string{"k": "v"}); err != nil {
		t.Fatalf("seed sites cache: %v", err)
	}

	conn, err := h.svc.BindGSCSite(h.ctx, h.projectID, " sc-domain:exa\x00mple.com ", "site\x00Owner")
	if err != nil {
		t.Fatalf("BindGSCSite: %v", err)
	}
	if conn.SiteURL == nil || *conn.SiteURL != "sc-domain:example.com" || conn.PermissionLevel == nil || *conn.PermissionLevel != "siteOwner" {
		t.Fatalf("bound = %v / %v", conn.SiteURL, conn.PermissionLevel)
	}
	var cached map[string]string
	if hit, _ := h.cache.Get(google.GSCSitesCacheNamespace, sitesKey, 1, &cached); hit {
		t.Fatal("gsc_sites cache entry survived the bind")
	}
}

func TestRecordAPIOutcome_SetsAndClearsStatus(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)
	serviceDisabled := google.ClassifyAPIResponse(http.StatusForbidden, nil,
		[]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`), google.ResourceGSCSite, now)
	invalidAccess := google.ClassifyAPIResponse(http.StatusUnauthorized, nil,
		[]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), google.ResourceGSCSite, now)
	siteInaccessible := google.ClassifyAPIResponse(http.StatusForbidden, nil,
		[]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`), google.ResourceGSCSite, now)
	transientErr := google.ClassifyAPIResponse(http.StatusServiceUnavailable, nil, nil, google.ResourceGSCSite, now)
	if !errors.Is(serviceDisabled, domain.ErrAPIDisabled) || !errors.Is(invalidAccess, domain.ErrRequiresReconnect) ||
		!errors.Is(siteInaccessible, domain.ErrSiteInaccessible) || !errors.Is(transientErr, domain.ErrTransientUpstream) {
		t.Fatal("fixture classification drifted")
	}

	t.Run("api_disabled is set and the next success resets it", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))

		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, nil); err != nil {
			t.Fatalf("RecordAPIOutcome(nil on active): %v", err)
		}
		for _, w := range h.store.writes() {
			if w == "update_auth_status:gsc" {
				t.Fatal("success on an active row must not write")
			}
		}
		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, serviceDisabled); err != nil {
			t.Fatalf("RecordAPIOutcome(service disabled): %v", err)
		}
		requireStatus(t, h.get(t, google.ProviderGSC), google.AuthStatusAPIDisabled, strPtr(google.ReasonServiceDisabled))

		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, nil); err != nil {
			t.Fatalf("RecordAPIOutcome(nil): %v", err)
		}
		requireStatus(t, h.get(t, google.ProviderGSC), google.AuthStatusActive, nil)
	})

	t.Run("invalid access token requires reconnect", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, invalidAccess); err != nil {
			t.Fatalf("RecordAPIOutcome: %v", err)
		}
		requireStatus(t, h.get(t, google.ProviderGSC), google.AuthStatusRequiresReconnect, strPtr(google.ReasonInvalidAccessToken))
	})

	t.Run("site inaccessible and transient errors leave status untouched", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, serviceDisabled); err != nil {
			t.Fatalf("RecordAPIOutcome(service disabled): %v", err)
		}
		before := len(h.store.writes())
		for _, e := range []error{siteInaccessible, transientErr, domain.ErrNotConnected} {
			if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, e); err != nil {
				t.Fatalf("RecordAPIOutcome(%v): %v", e, err)
			}
		}
		if after := len(h.store.writes()); after != before {
			t.Fatalf("writes = %v, want none after the api_disabled write", h.store.writes()[before:])
		}
		requireStatus(t, h.get(t, google.ProviderGSC), google.AuthStatusAPIDisabled, strPtr(google.ReasonServiceDisabled))
	})

	t.Run("missing row is a no-op", func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, serviceDisabled); err != nil {
			t.Fatalf("RecordAPIOutcome(no row): %v", err)
		}
		if err := h.svc.RecordAPIOutcome(h.ctx, google.ProviderGSC, h.projectID, nil); err != nil {
			t.Fatalf("RecordAPIOutcome(nil, no row): %v", err)
		}
	})
}
