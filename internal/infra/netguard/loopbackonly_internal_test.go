package netguard

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestLoopbackOnlyModeDial_RejectsBeforeInnerDial(t *testing.T) {
	calls := 0
	inner := func(_ context.Context, _, _ string) (net.Conn, error) {
		calls++
		return nil, errors.New("inner reached")
	}
	dial := loopbackOnlyModeDial(inner)

	for _, tc := range []struct {
		addr string
		want error
	}{
		{"10.0.0.1:80", ErrBlockedIP},
		{"[::ffff:127.0.0.1]:80", ErrBlockedIP},
		{"[fe80::1%eth0]:80", ErrBlockedIP},
		{"nonsense", ErrBlockedHost},
	} {
		_, err := dial(context.Background(), "tcp", tc.addr)
		if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "loopback_only") {
			t.Fatalf("dial %q err = %v, want %v naming loopback_only", tc.addr, err, tc.want)
		}
	}
	if calls != 0 {
		t.Fatalf("inner dial called %d times for rejected addresses, want 0", calls)
	}

	for _, addr := range []string{"127.0.0.1:80", "[::1]:80"} {
		_, err := dial(context.Background(), "tcp", addr)
		if err == nil || err.Error() != "inner reached" {
			t.Fatalf("dial %q err = %v, want the inner dial error", addr, err)
		}
	}
	if calls != 2 {
		t.Fatalf("inner dial called %d times for loopback addresses, want 2", calls)
	}
}
