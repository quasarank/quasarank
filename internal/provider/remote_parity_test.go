package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/provider"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

const (
	goldenVendor  = "remote_capability"
	goldenAPIKey  = "golden-canary-api-key-0000"
	goldenCapPath = "/v1/capabilities/" + domain.CapSearchOpportunityScorer
)

// goldenWant maps every remote_capability cassette to the sentinel error
// Invoke must return for it (nil means success).
var goldenWant = map[string]error{
	"ok-200":               nil,
	"error-envelope-200":   domain.ErrInvalidResponse,
	"unknown-status-200":   domain.ErrInvalidResponse,
	"schema-v2-200":        domain.ErrInvalidResponse,
	"malformed-200":        domain.ErrInvalidResponse,
	"unauthorized-401":     domain.ErrRemoteAuth,
	"forbidden-403":        domain.ErrRemoteAuth,
	"payment-required-402": domain.ErrRemoteQuota,
	"rate-limited-429":     domain.ErrRemoteQuota,
	"unprocessable-422":    domain.ErrInvalidResponse,
	"bad-gateway-502":      domain.ErrRemoteUnavailable,
	"gateway-timeout-504":  domain.ErrRemoteUnavailable,
}

func invokeGolden(c *provider.RemoteSwapClient) (domain.CapabilityResult, error) {
	return c.Invoke(context.Background(), domain.CapSearchOpportunityScorer, "",
		domain.ProjectContextMeta{Domain: "example.com"},
		map[string]any{"candidates": []map[string]string{{"url": "https://example.com/guide"}}})
}

func TestRemoteSwapClient_GoldenParity(t *testing.T) {
	t.Parallel()

	names := dummyvendor.Names(t, goldenVendor)
	have := make(map[string]bool, len(names))
	for _, name := range names {
		have[name] = true
		if _, ok := goldenWant[name]; !ok {
			t.Errorf("cassette %s/%s has no expected outcome in goldenWant", goldenVendor, name)
		}
	}
	missing := make([]string, 0)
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
			t.Parallel()

			cassette := dummyvendor.Load(t, goldenVendor, name)
			srv := dummyvendor.New(t)
			srv.Enqueue(cassette)
			c := provider.NewRemoteSwapClient(srv.URL(), goldenAPIKey, 2*time.Second, netguard.NewTestClientAllowLoopback())

			res, err := invokeGolden(c)
			if want == nil {
				if err != nil {
					t.Fatalf("Invoke() error = %v, want nil", err)
				}
				assertGoldenOK(t, cassette, res)
			} else if !errors.Is(err, want) {
				t.Fatalf("Invoke() error = %v, want errors.Is %v", err, want)
			}
			if err != nil && strings.Contains(err.Error(), goldenAPIKey) {
				t.Errorf("Invoke() error leaks the API key: %v", err)
			}
			if calls := srv.Calls(); len(calls) != 1 {
				t.Errorf("server received %d calls, want exactly 1 (the client never retries)", len(calls))
			}
			srv.AssertPositiveCallBudget(t, 1)
		})
	}
}

func assertGoldenOK(t *testing.T, cassette dummyvendor.Cassette, res domain.CapabilityResult) {
	t.Helper()
	if res.Status != domain.StatusOK {
		t.Errorf("Status = %q, want %q", res.Status, domain.StatusOK)
	}
	if res.SchemaVersion != domain.SchemaVersionV1 {
		t.Errorf("SchemaVersion = %q, want %q", res.SchemaVersion, domain.SchemaVersionV1)
	}
	if res.Meta.ProviderVersion != "golden-v1" {
		t.Errorf("Meta.ProviderVersion = %q, want %q", res.Meta.ProviderVersion, "golden-v1")
	}
	if res.Meta.Degraded {
		t.Error("Meta.Degraded = true, want false")
	}

	var body struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(cassette.Response.Body, &body); err != nil {
		t.Fatalf("decode cassette response body: %v", err)
	}
	if !jsonEqual(t, body.Result, res.Result) {
		t.Errorf("Result = %s, want JSON-equal to %s", res.Result, body.Result)
	}
}

func jsonEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	canon := func(raw json.RawMessage) []byte {
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("re-encode %s: %v", raw, err)
		}
		return out
	}
	return bytes.Equal(canon(a), canon(b))
}

func TestRemoteSwapClient_GoldenFaults(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		fault   dummyvendor.Fault
		timeout time.Duration
	}{
		{name: "reset", fault: dummyvendor.FaultReset, timeout: 2 * time.Second},
		{name: "hang", fault: dummyvendor.FaultHang, timeout: 200 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := dummyvendor.New(t)
			srv.EnqueueFault(http.MethodPost, goldenCapPath, tc.fault)
			c := provider.NewRemoteSwapClient(srv.URL(), goldenAPIKey, tc.timeout, netguard.NewTestClientAllowLoopback())

			_, err := invokeGolden(c)
			if !errors.Is(err, domain.ErrRemoteUnavailable) {
				t.Fatalf("Invoke() error = %v, want errors.Is %v", err, domain.ErrRemoteUnavailable)
			}
			if strings.Contains(err.Error(), goldenAPIKey) {
				t.Errorf("Invoke() error leaks the API key: %v", err)
			}
			if calls := srv.Calls(); len(calls) != 1 {
				t.Errorf("server received %d calls, want exactly 1 (the client never retries)", len(calls))
			}
			srv.AssertPositiveCallBudget(t, 1)
		})
	}
}
