package google_test

import (
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/app/google"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// ga4FixedKey is one fixed-key GA4 cache entry (Spec 20 2.2).
type ga4FixedKey struct{ namespace, key string }

func (h *harness) seedGA4Keys(t *testing.T, keys ...ga4FixedKey) {
	t.Helper()
	for _, k := range keys {
		if err := h.cache.Set(k.namespace, k.key, 1, time.Hour, map[string]string{"k": "v"}); err != nil {
			t.Fatalf("seed %s %s: %v", k.namespace, k.key, err)
		}
	}
}

// requireGA4Keys asserts each key is cached (want true) or gone (want false).
func (h *harness) requireGA4Keys(t *testing.T, want bool, keys ...ga4FixedKey) {
	t.Helper()
	for _, k := range keys {
		var out map[string]string
		hit, err := h.cache.Get(k.namespace, k.key, 1, &out)
		if err != nil {
			t.Fatalf("cache get %s %s: %v", k.namespace, k.key, err)
		}
		if hit != want {
			t.Fatalf("%s %s cached = %v, want %v", k.namespace, k.key, hit, want)
		}
	}
}

func (h *harness) bindGA4(t *testing.T, propertyID string) {
	t.Helper()
	if _, err := h.store.ConnectionStore.BindGA4Property(h.ctx, h.projectID, google.GA4PropertyBinding{
		PropertyID: propertyID, DisplayName: "Acme", TimeZone: "UTC", CurrencyCode: "USD", Now: h.clk.Now(),
	}); err != nil {
		t.Fatalf("BindGA4Property: %v", err)
	}
}

func TestGA4FixedCacheKeys_SpecFormats(t *testing.T) {
	h := newHarness(t, nil)
	pid := h.projectID.String()
	if google.GA4PropertiesCacheNamespace != "ga4_properties" || google.GA4HealthCacheNamespace != "ga4_health" {
		t.Fatalf("namespaces = %q %q", google.GA4PropertiesCacheNamespace, google.GA4HealthCacheNamespace)
	}
	if got, want := google.GA4PropertiesCacheKey(h.projectID, accountA), "v1:project:"+pid+":acct:"+accountA+":properties"; got != want {
		t.Fatalf("GA4PropertiesCacheKey = %q, want %q", got, want)
	}
	if got, want := google.GA4HealthCacheKey(h.projectID, "properties/123"), "v1:project:"+pid+":prop:properties/123:health"; got != want {
		t.Fatalf("GA4HealthCacheKey = %q, want %q", got, want)
	}
}

// TestGoogleService_ConnectAndDisconnectDeleteGA4FixedCaches pins A20-5 and
// R20-F4: a GA4 consent deletes the previous and new account's ga4_properties
// keys and the previously bound property's ga4_health key; Disconnect("ga4")
// deletes the account's ga4_properties key and the bound property's
// ga4_health key. GSC-only consent and Disconnect("gsc") leave them alone.
func TestGoogleService_ConnectAndDisconnectDeleteGA4FixedCaches(t *testing.T) {
	const bound = "properties/111"

	t.Run("ga4 consent switching accounts deletes both accounts and the old property health", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(t, google.ProviderGA4, accountA, "refresh-of-account-a")
		h.bindGA4(t, bound)
		keys := []ga4FixedKey{
			{google.GA4PropertiesCacheNamespace, google.GA4PropertiesCacheKey(h.projectID, accountA)},
			{google.GA4PropertiesCacheNamespace, google.GA4PropertiesCacheKey(h.projectID, accountB)},
			{google.GA4HealthCacheNamespace, google.GA4HealthCacheKey(h.projectID, bound)},
		}
		h.seedGA4Keys(t, keys...)

		state := h.start(t, google.ProviderGA4, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "connected", "", h.integrationsPath()+"?google_link=ga4&status=connected")
		if conn := h.get(t, google.ProviderGA4); conn.GoogleAccountID != accountB || conn.PropertyID != nil {
			t.Fatalf("ga4 row = account %q property %v, want %q and a cleared binding", conn.GoogleAccountID, conn.PropertyID, accountB)
		}
		h.requireGA4Keys(t, false, keys...)
	})

	t.Run("same-account both consent deletes the kept property health", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(t, google.ProviderGA4, accountB, "refresh-of-account-b")
		h.bindGA4(t, bound)
		keys := []ga4FixedKey{
			{google.GA4PropertiesCacheNamespace, google.GA4PropertiesCacheKey(h.projectID, accountB)},
			{google.GA4HealthCacheNamespace, google.GA4HealthCacheKey(h.projectID, bound)},
		}
		h.seedGA4Keys(t, keys...)

		state := h.start(t, google.ProviderBoth, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "connected", "", h.integrationsPath()+"?google_link=both&status=connected")
		if conn := h.get(t, google.ProviderGA4); conn.PropertyID == nil || *conn.PropertyID != bound {
			t.Fatalf("ga4 property = %v, want the kept %q", conn.PropertyID, bound)
		}
		h.requireGA4Keys(t, false, keys...)
	})

	t.Run("gsc consent leaves ga4 keys", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(t, google.ProviderGA4, accountB, "refresh-of-account-b")
		h.bindGA4(t, bound)
		keys := []ga4FixedKey{
			{google.GA4PropertiesCacheNamespace, google.GA4PropertiesCacheKey(h.projectID, accountB)},
			{google.GA4HealthCacheNamespace, google.GA4HealthCacheKey(h.projectID, bound)},
		}
		h.seedGA4Keys(t, keys...)

		state := h.start(t, google.ProviderGSC, h.integrationsPath())
		requireOutcome(t, h.callback(state, testCode, ""), "connected", "", h.integrationsPath()+"?google_link=gsc&status=connected")
		h.requireGA4Keys(t, true, keys...)
	})

	t.Run("disconnect gsc keeps and disconnect ga4 deletes", func(t *testing.T) {
		srv := dummyvendor.New(t)
		h := newHarness(t, withEndpoints(srv.URL(), 0))
		h.seedConn(t, google.ProviderGSC, accountA, "ya29-gsc-A", "refresh-A", h.clk.Now().Add(time.Hour))
		h.seedConn(t, google.ProviderGA4, accountA, "ya29-ga4-A", "refresh-A", h.clk.Now().Add(time.Hour))
		h.bindGA4(t, bound)
		keys := []ga4FixedKey{
			{google.GA4PropertiesCacheNamespace, google.GA4PropertiesCacheKey(h.projectID, accountA)},
			{google.GA4HealthCacheNamespace, google.GA4HealthCacheKey(h.projectID, bound)},
		}
		h.seedGA4Keys(t, keys...)

		if _, err := h.svc.Disconnect(h.ctx, google.ProviderGSC, h.projectID); err != nil {
			t.Fatalf("Disconnect(gsc): %v", err)
		}
		h.requireGA4Keys(t, true, keys...)

		srv.Enqueue(dummyvendor.Load(t, goldenVendor, "revoke-200"))
		if _, err := h.svc.Disconnect(h.ctx, google.ProviderGA4, h.projectID); err != nil {
			t.Fatalf("Disconnect(ga4): %v", err)
		}
		h.requireGA4Keys(t, false, keys...)
	})
}
