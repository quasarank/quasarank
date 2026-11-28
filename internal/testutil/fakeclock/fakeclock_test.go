package fakeclock_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

var t0 = time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

func TestClock_NowAdvanceSet(t *testing.T) {
	clk := fakeclock.New(t0)
	if got := clk.Now(); !got.Equal(t0) {
		t.Fatalf("Now() = %v, want %v", got, t0)
	}
	clk.Advance(90 * time.Second)
	if got, want := clk.Now(), t0.Add(90*time.Second); !got.Equal(want) {
		t.Fatalf("Now() after Advance = %v, want %v", got, want)
	}
	t1 := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	clk.Set(t1)
	if got := clk.Now(); !got.Equal(t1) {
		t.Fatalf("Now() after Set = %v, want %v", got, t1)
	}
}

func TestClock_SleepAdvancesAndCountsWithoutBlocking(t *testing.T) {
	clk := fakeclock.New(t0)
	ctx := context.Background()
	for _, d := range []time.Duration{50 * time.Second, 60 * time.Second, 0} {
		if err := clk.Sleep(ctx, d); err != nil {
			t.Fatalf("Sleep(%v) = %v, want nil", d, err)
		}
	}
	if got, want := clk.Now(), t0.Add(110*time.Second); !got.Equal(want) {
		t.Fatalf("Now() = %v, want %v", got, want)
	}
	if got := clk.TotalSlept(); got != 110*time.Second {
		t.Fatalf("TotalSlept() = %v, want 110s", got)
	}
	if got := clk.SleepCalls(); got != 3 {
		t.Fatalf("SleepCalls() = %d, want 3", got)
	}
}

func TestClock_SleepOnCancelledContextReturnsErrWithoutAdvancing(t *testing.T) {
	clk := fakeclock.New(t0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := clk.Sleep(ctx, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Sleep on cancelled ctx = %v, want context.Canceled", err)
	}
	if got := clk.Now(); !got.Equal(t0) {
		t.Fatalf("Now() = %v, want %v (no advance)", got, t0)
	}
	if got := clk.SleepCalls(); got != 0 {
		t.Fatalf("SleepCalls() = %d, want 0", got)
	}
	if got := clk.TotalSlept(); got != 0 {
		t.Fatalf("TotalSlept() = %v, want 0", got)
	}
}

func TestClock_ConcurrentAdvanceIsRaceFree(t *testing.T) {
	clk := fakeclock.New(t0)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				clk.Advance(time.Millisecond)
				_ = clk.Now()
			}
		}()
	}
	wg.Wait()
	if got, want := clk.Now(), t0.Add(800*time.Millisecond); !got.Equal(want) {
		t.Fatalf("Now() = %v, want %v", got, want)
	}
}
