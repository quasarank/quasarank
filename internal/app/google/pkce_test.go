package google_test

import (
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

var urlSafe43 = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func TestPKCE_S256VectorStateAndScopes(t *testing.T) {
	// RFC 7636 Appendix B test vector.
	if got := google.CodeChallengeS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("CodeChallengeS256(RFC 7636 vector) = %q", got)
	}

	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		v, err := google.NewCodeVerifier()
		if err != nil {
			t.Fatalf("NewCodeVerifier: %v", err)
		}
		s, err := google.NewState()
		if err != nil {
			t.Fatalf("NewState: %v", err)
		}
		for _, got := range []string{v, s} {
			if !urlSafe43.MatchString(got) {
				t.Fatalf("value %q is not 43 URL-safe characters", got)
			}
			if seen[got] {
				t.Fatalf("value %q repeated", got)
			}
			seen[got] = true
		}
	}

	cases := []struct {
		provider  string
		requested string
		mandatory []string
	}{
		{google.ProviderGSC, "openid email profile " + google.ScopeWebmastersReadonly, []string{google.ScopeWebmastersReadonly}},
		{google.ProviderGA4, "openid email profile " + google.ScopeAnalyticsReadonly, []string{google.ScopeAnalyticsReadonly}},
		{google.ProviderBoth, "openid email profile " + google.ScopeWebmastersReadonly + " " + google.ScopeAnalyticsReadonly, []string{google.ScopeWebmastersReadonly, google.ScopeAnalyticsReadonly}},
	}
	for _, tc := range cases {
		requested, mandatory, err := google.ScopesFor(tc.provider)
		if err != nil {
			t.Fatalf("ScopesFor(%q): %v", tc.provider, err)
		}
		if requested != tc.requested || !slices.Equal(mandatory, tc.mandatory) {
			t.Fatalf("ScopesFor(%q) = %q %q, want %q %q", tc.provider, requested, mandatory, tc.requested, tc.mandatory)
		}
	}
	if google.ScopeWebmastersReadonly != "https://www.googleapis.com/auth/webmasters.readonly" ||
		google.ScopeAnalyticsReadonly != "https://www.googleapis.com/auth/analytics.readonly" {
		t.Fatalf("read-only scope constants drifted: %q %q", google.ScopeWebmastersReadonly, google.ScopeAnalyticsReadonly)
	}
	for _, bad := range []string{"webmasters", "", "GSC"} {
		if _, _, err := google.ScopesFor(bad); !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("ScopesFor(%q) error = %v, want ErrValidation", bad, err)
		}
	}
}

func TestSanitizeReturnPath_OpenRedirect(t *testing.T) {
	pid := uuid.MustParse("4b0f3a51-2c1e-4d6f-9a7b-1e2d3c4b5a69")
	fallback := "/projects/" + pid.String() + "/search-performance"
	for _, raw := range []string{
		"//evil.example/x",
		"https://evil.example",
		"javascript:alert(1)",
		"projects/x",
		"",
		"/\\evil.example",
		"\\\\evil.example",
		"/projects/x\x00y",
	} {
		if got := google.SanitizeReturnPath(raw, pid); got != fallback {
			t.Errorf("SanitizeReturnPath(%q) = %q, want fallback %q", raw, got, fallback)
		}
	}
	keep := "/projects/" + pid.String() + "/integrations?tab=x"
	if got := google.SanitizeReturnPath(keep, pid); got != keep {
		t.Fatalf("SanitizeReturnPath(%q) = %q, want it kept", keep, got)
	}
}

func TestStateStore_SingleUseExpiryAndLazyPurge(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
	store := google.NewStateStore(clk.Now)
	if google.StateTTL != 10*time.Minute {
		t.Fatalf("StateTTL = %v, want 10m", google.StateTTL)
	}

	put := func(state string) {
		store.Put(google.PendingState{State: state, ProjectID: uuid.New(), Provider: google.ProviderGSC, ExpiresAt: clk.Now().Add(google.StateTTL)})
	}

	put("single-use")
	got, ok := store.Consume("single-use")
	if !ok || got.State != "single-use" || got.Provider != google.ProviderGSC {
		t.Fatalf("first Consume = %+v, %v; want the entry and true", got, ok)
	}
	if _, ok := store.Consume("single-use"); ok {
		t.Fatal("second Consume returned true; states must be single-use")
	}
	if _, ok := store.Consume("never-issued"); ok {
		t.Fatal("Consume of an unknown state returned true")
	}

	put("at-ttl")
	clk.Advance(google.StateTTL)
	if _, ok := store.Consume("at-ttl"); !ok {
		t.Fatal("Consume exactly at ExpiresAt returned false; only now.After(ExpiresAt) expires")
	}

	put("expired")
	clk.Advance(10*time.Minute + time.Second)
	if _, ok := store.Consume("expired"); ok {
		t.Fatal("Consume after 10m1s returned true")
	}
	if n := store.LenForTest(); n != 0 {
		t.Fatalf("after expired Consume the store holds %d states, want 0 (consumed state is gone)", n)
	}

	put("stale-1")
	put("stale-2")
	clk.Advance(10*time.Minute + time.Second)
	put("fresh")
	if n := store.LenForTest(); n != 1 {
		t.Fatalf("after Put with two expired states the store holds %d, want 1 (lazy purge)", n)
	}
	if _, ok := store.Consume("fresh"); !ok {
		t.Fatal("fresh state was purged")
	}
}
