package embeds

import (
	"sync"
	"time"
)

// idleBucketTTL is how long an untouched bucket survives before it is pruned (D27).
const idleBucketTTL = 2 * time.Minute

// RateLimiter is an in-memory, per-process sliding-window limiter keyed by
// token hash. Denied requests are not recorded, so a flood cannot extend its
// own lockout.
type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	now       func() time.Time
	buckets   map[string]*rateBucket
	lastSweep time.Time
}

type rateBucket struct {
	hits     []time.Time // ascending, all inside the window
	lastSeen time.Time
}

// NewRateLimiter builds a limiter allowing limit requests per window. Non-
// positive values fall back to DefaultRateLimit and DefaultRateWindow, and a
// nil now falls back to time.Now.
func NewRateLimiter(limit int, window time.Duration, now func() time.Time) *RateLimiter {
	if limit <= 0 {
		limit = DefaultRateLimit
	}
	if window <= 0 {
		window = DefaultRateWindow
	}
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{limit: limit, window: window, now: now, buckets: map[string]*rateBucket{}}
}

// Allow records and admits one request for key, or denies it when key already
// has limit requests inside the trailing window.
func (l *RateLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweepLocked(now)

	b := l.buckets[key]
	if b == nil {
		b = &rateBucket{}
		l.buckets[key] = b
	}
	b.lastSeen = now
	cutoff := now.Add(-l.window)
	keep := 0
	for keep < len(b.hits) && !b.hits[keep].After(cutoff) {
		keep++
	}
	b.hits = b.hits[keep:]
	if len(b.hits) >= l.limit {
		return false
	}
	b.hits = append(b.hits, now)
	return true
}

// sweepLocked drops buckets idle for idleBucketTTL, at most once per window.
func (l *RateLimiter) sweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) < l.window {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.lastSeen) >= idleBucketTTL {
			delete(l.buckets, k)
		}
	}
}
