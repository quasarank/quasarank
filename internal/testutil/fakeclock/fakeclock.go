// Package fakeclock provides a mutex-guarded virtual clock for tests.
//
// Clock.Now and Clock.Sleep are shaped to be passed as method values to the
// production clock seams (for example audit.WithThrottleClock(clk.Now,
// clk.Sleep) and filecache.WithClock(clk.Now)). Sleep never blocks: it
// advances the virtual time instead.
package fakeclock

import (
	"context"
	"sync"
	"time"
)

// Clock is a settable virtual clock that is safe for concurrent use.
type Clock struct {
	mu         sync.Mutex
	now        time.Time
	sleepCalls int
	totalSlept time.Duration
}

// New returns a Clock whose current time is start, stored unchanged.
func New(start time.Time) *Clock {
	return &Clock{now: start}
}

// Now returns the current virtual time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set replaces the current virtual time with t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// Advance moves the current virtual time forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Sleep simulates a context-aware sleep without blocking. If ctx is already
// done it returns ctx.Err() without counting the call or advancing time.
// Otherwise it counts the call and, when d > 0, advances the virtual time and
// the total slept duration by d, then returns ctx.Err().
func (c *Clock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleepCalls++
	if d > 0 {
		c.now = c.now.Add(d)
		c.totalSlept += d
	}
	c.mu.Unlock()
	return ctx.Err()
}

// SleepCalls reports how many Sleep calls were counted.
func (c *Clock) SleepCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sleepCalls
}

// TotalSlept reports the sum of all positive durations passed to counted
// Sleep calls.
func (c *Clock) TotalSlept() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalSlept
}
