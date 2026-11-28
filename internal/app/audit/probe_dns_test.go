package audit

import (
	"context"
	"net/http/httptrace"
	"testing"
	"time"
)

// failOnRealDNS returns a context whose httptrace hook fails t as soon as a
// real net.Resolver starts a lookup. The hook runs synchronously on the
// calling goroutine before any query is sent, so t.Fatalf stops the lookup.
func failOnRealDNS(t *testing.T) context.Context {
	t.Helper()
	return httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			t.Fatalf("real DNS lookup started for %q", info.Host)
		},
	})
}

func TestProbeDNS_NilLookupUsesGuardedResolverUnderGoTest(t *testing.T) {
	t.Parallel()
	ctx := failOnRealDNS(t)
	start := time.Now()

	// The guarded resolver refuses the public name; NormalizeAndValidateStartURL
	// keeps its existing contract of ignoring lookup errors and returns the
	// normalized URL.
	got, err := NormalizeAndValidateStartURL(ctx, "https://public.example/path", false, nil)
	if err != nil {
		t.Fatalf("NormalizeAndValidateStartURL(nil lookup) error: %v", err)
	}
	if want := "https://public.example/path"; got != want {
		t.Fatalf("NormalizeAndValidateStartURL(nil lookup) = %q, want %q", got, want)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("NormalizeAndValidateStartURL(nil lookup) took %v, want a prompt refusal without DNS", elapsed)
	}
}
