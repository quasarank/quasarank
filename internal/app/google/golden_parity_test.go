package google_test

import (
	"context"
	"errors"
	"net/url"
	"sort"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

const goldenVendor = "google_oauth"

// goldenOutcome is what the OAuth endpoint client must produce for one cassette.
type goldenOutcome struct {
	op           string // exchange, refresh, userinfo or revoke
	wantErr      error
	wantReason   string
	wantAccess   string
	wantRefresh  string
	wantExpires  int64
	wantSub      string
	wantEmail    string
	clientSecret string
}

// goldenWant pins every google_oauth cassette to its expected client outcome.
var goldenWant = map[string]goldenOutcome{
	"token-exchange-200":            {op: "exchange", wantAccess: "ya29-synthetic-access", wantRefresh: "synthetic-refresh", wantExpires: 3599, clientSecret: "golden-client-secret"},
	"token-exchange-no-refresh-200": {op: "exchange", wantAccess: "ya29-synthetic-access", wantExpires: 3599},
	"token-refresh-200":             {op: "refresh", wantAccess: "ya29-refreshed", wantExpires: 3599},
	"token-invalid-grant-400":       {op: "refresh", wantErr: domain.ErrRequiresReconnect, wantReason: google.ReasonInvalidGrant},
	"token-unavailable-503":         {op: "exchange", wantErr: domain.ErrTransientUpstream},
	"userinfo-200":                  {op: "userinfo", wantSub: "112233445566", wantEmail: "owner@example.com"},
	"userinfo-missing-sub-200":      {op: "userinfo", wantErr: domain.ErrMalformedResponse},
	"revoke-200":                    {op: "revoke"},
	"revoke-invalid-token-400":      {op: "revoke"},
}

func TestGoogleOAuthGolden_EveryCassettePinned(t *testing.T) {
	names := dummyvendor.Names(t, goldenVendor)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
		if _, ok := goldenWant[name]; !ok {
			t.Errorf("cassette %s/%s has no expected outcome in goldenWant", goldenVendor, name)
		}
	}
	var missing []string
	for name := range goldenWant {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	for _, name := range missing {
		t.Errorf("goldenWant row %q has no cassette %s/%s.json", name, goldenVendor, name)
	}

	for _, name := range names {
		want, ok := goldenWant[name]
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			srv := dummyvendor.New(t)
			srv.Enqueue(dummyvendor.Load(t, goldenVendor, name))
			client := google.NewOAuthClientForTest(google.ClientOptions{
				AuthURL:     "https://accounts.example.com/o/oauth2/v2/auth",
				TokenURL:    srv.URL() + "/token",
				RevokeURL:   srv.URL() + "/revoke",
				UserinfoURL: srv.URL() + "/v1/userinfo",
				Timeout:     5 * time.Second,
			}, netguard.NewTestClientAllowLoopback(), config.GoogleOAuthConfig{ClientID: "golden-client", ClientSecret: want.clientSecret})
			ctx := context.Background()

			var (
				tok        google.TokenForTest
				sub, email string
				err        error
			)
			switch want.op {
			case "exchange":
				tok, err = client.Exchange(ctx, "golden-code", "golden-verifier", "http://127.0.0.1:7812/oauth/google/callback")
			case "refresh":
				tok, err = client.Refresh(ctx, "golden-refresh")
			case "userinfo":
				sub, email, err = client.Userinfo(ctx, "golden-access")
			case "revoke":
				err = client.Revoke(ctx, "golden-access")
			default:
				t.Fatalf("unknown op %q", want.op)
			}

			if want.wantErr != nil {
				if !errors.Is(err, want.wantErr) {
					t.Fatalf("error = %v, want %v", err, want.wantErr)
				}
				var apiErr *google.APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("error %T is not an *APIError", err)
				}
				if apiErr.Reason != want.wantReason {
					t.Fatalf("Reason = %q, want %q", apiErr.Reason, want.wantReason)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tok.AccessToken != want.wantAccess || tok.RefreshToken != want.wantRefresh || tok.ExpiresIn != want.wantExpires {
				t.Fatalf("token = %+v, want access %q refresh %q expires %d", tok, want.wantAccess, want.wantRefresh, want.wantExpires)
			}
			if sub != want.wantSub || email != want.wantEmail {
				t.Fatalf("userinfo = %q/%q, want %q/%q", sub, email, want.wantSub, want.wantEmail)
			}

			calls := srv.Calls()
			if len(calls) != 1 || calls[0].Served != name {
				t.Fatalf("calls = %+v, want exactly one serving %s", calls, name)
			}
			form, perr := url.ParseQuery(string(calls[0].Body))
			if perr != nil {
				t.Fatalf("parse form body: %v", perr)
			}
			wantForm := map[string]string{}
			switch want.op {
			case "exchange":
				wantForm = map[string]string{
					"grant_type": "authorization_code", "code": "golden-code", "code_verifier": "golden-verifier",
					"redirect_uri": "http://127.0.0.1:7812/oauth/google/callback", "client_id": "golden-client",
				}
			case "refresh":
				wantForm = map[string]string{"grant_type": "refresh_token", "refresh_token": "golden-refresh", "client_id": "golden-client"}
			case "revoke":
				wantForm = map[string]string{"token": "golden-access"}
			}
			if want.clientSecret != "" {
				wantForm["client_secret"] = want.clientSecret
			}
			if len(form) != len(wantForm) {
				t.Fatalf("form = %v, want exactly %v", form, wantForm)
			}
			for k, v := range wantForm {
				if form.Get(k) != v {
					t.Fatalf("form %s = %q, want %q", k, form.Get(k), v)
				}
			}
		})
	}
}
