package audit

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
)

const (
	// Max429Retries is the number of retries allowed per URL after its first 429 response.
	Max429Retries = 1
	// MaxRefusedURLs is consecutive URLs given up on without a served page between them before stopping.
	MaxRefusedURLs = 3
	// First429DelayMs is the base cooldown when a 429 omits Retry-After (30s).
	First429DelayMs int64 = 30_000
	// MinThrottleIntervalMs is the baseline spacing between requests to the origin (1s).
	MinThrottleIntervalMs int64 = 1_000
	// MaxThrottleIntervalMs is the maximum pacing interval between requests (10s).
	MaxThrottleIntervalMs int64 = 10_000
	// ThrottleRecoveryPages is consecutive non-429 responses required to restore baseline pacing.
	ThrottleRecoveryPages = 20
	// MaxCrawlCooldownMs is the cumulative 429 wait budget across an entire audit (2h).
	MaxCrawlCooldownMs int64 = 2 * 60 * 60_000
	// DiscoveryWaitMs is the maximum single 429 pause during Phase 1 discovery (60s).
	DiscoveryWaitMs int64 = 60_000
	// DiscoveryWaitBudgetMs is the cumulative 429 wait budget across Phase 1 discovery (120s).
	DiscoveryWaitBudgetMs int64 = 120_000
)

type throttleConfig struct {
	nowFn   func() time.Time
	sleepFn func(context.Context, time.Duration) error
}

// ThrottleOption configures clock and sleep hooks for CrawlThrottle and DiscoveryRateLimitWait.
type ThrottleOption func(*throttleConfig)

// WithThrottleClock injects custom clock and sleep functions for deterministic tests.
func WithThrottleClock(nowFn func() time.Time, sleepFn func(context.Context, time.Duration) error) ThrottleOption {
	return func(cfg *throttleConfig) {
		if nowFn != nil {
			cfg.nowFn = nowFn
		}
		if sleepFn != nil {
			cfg.sleepFn = sleepFn
		}
	}
}

func defaultThrottleConfig(opts ...ThrottleOption) throttleConfig {
	cfg := throttleConfig{
		nowFn:   time.Now,
		sleepFn: defaultThrottleSleep,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func defaultThrottleSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ParseRetryAfterMs parses an HTTP Retry-After header as either non-negative
// integer delay-seconds (capped finite at MaxCrawlCooldownMs+1) or an RFC 9110
// HTTP-date relative to now.
func ParseRetryAfterMs(header string, now time.Time) (int64, bool) {
	value := strings.TrimSpace(header)
	if value == "" {
		return 0, false
	}

	if isAllDigits(value) {
		secs, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return MaxCrawlCooldownMs + 1, true
			}
			return 0, false
		}
		if secs > MaxCrawlCooldownMs/1_000 {
			return MaxCrawlCooldownMs + 1, true
		}
		return secs * 1_000, true
	}

	at, err := http.ParseTime(value)
	if err != nil {
		at, err = time.Parse(time.RFC1123Z, value)
		if err != nil {
			return 0, false
		}
	}
	if !at.After(now) {
		return 0, true
	}
	if at.Year()-now.Year() > 100 {
		return MaxCrawlCooldownMs + 1, true
	}
	deltaMs := at.UnixMilli() - now.UnixMilli()
	if deltaMs < 0 {
		return 0, true
	}
	return deltaMs, true
}

// CrawlThrottle enforces per-origin request pacing, 429 exponential cooldowns,
// per-URL retry caps, cumulative wait budgets, and serialized state checkpointing.
// All exported methods are safe for concurrent use by multiple crawl workers.
type CrawlThrottle struct {
	mu               sync.Mutex
	deadlineAtMs     int64
	state            domain.CrawlThrottleState
	persist          func(domain.CrawlThrottleState) error
	nowFn            func() time.Time
	sleepFn          func(context.Context, time.Duration) error
	checkpointFailed bool
	checkpointErr    error
	lastCheckpoint   chan struct{}
}

// NewCrawlThrottle constructs a goroutine-safe CrawlThrottle bounded by deadlineAt,
// optionally resuming from prev and persisting state changes through persist.
func NewCrawlThrottle(
	deadlineAt time.Time,
	prev *domain.CrawlThrottleState,
	persist func(domain.CrawlThrottleState) error,
	opts ...ThrottleOption,
) *CrawlThrottle {
	cfg := defaultThrottleConfig(opts...)
	state := domain.CrawlThrottleState{
		IntervalMs: MinThrottleIntervalMs,
		Refusals:   make(map[string]int),
	}
	if prev != nil {
		state = *prev
		if state.IntervalMs <= 0 {
			state.IntervalMs = MinThrottleIntervalMs
		}
		state.Refusals = make(map[string]int, len(prev.Refusals))
		for k, v := range prev.Refusals {
			state.Refusals[k] = v
		}
	}
	return &CrawlThrottle{
		deadlineAtMs: deadlineAt.UnixMilli(),
		state:        state,
		persist:      persist,
		nowFn:        cfg.nowFn,
		sleepFn:      cfg.sleepFn,
	}
}

// Ready waits until any in-flight checkpoint completes and the next request slot
// opens, reserving the slot atomically. It returns false immediately if the
// throttle is stopped, ctx is cancelled, or the next slot is at or past deadlineAt.
func (t *CrawlThrottle) Ready(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}

		t.mu.Lock()
		if t.stoppedLocked() {
			t.mu.Unlock()
			return false
		}

		pending := t.lastCheckpoint
		if pending != nil {
			select {
			case <-pending:
				pending = nil
			default:
			}
		}
		if pending != nil {
			t.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return false
			}
		}

		nowMs := t.nowFn().UnixMilli()
		readyAt := max(t.state.PausedUntil, t.state.NextRequestAt)
		if nowMs >= t.deadlineAtMs || readyAt >= t.deadlineAtMs {
			t.mu.Unlock()
			return false
		}
		if readyAt <= nowMs {
			// Reserve synchronously so concurrent waiters take spaced turns.
			t.state.NextRequestAt = nowMs + t.state.IntervalMs
			t.mu.Unlock()
			return true
		}

		waitDur := time.Duration(readyAt-nowMs) * time.Millisecond
		t.mu.Unlock()

		if err := t.sleepFn(ctx, waitDur); err != nil {
			return false
		}
	}
}

// Backoff records a 429 response for rawURL, pauses the origin, checkpoints state,
// and reports whether rawURL may be retried (true only while not stopped and within Max429Retries).
func (t *CrawlThrottle) Backoff(rawURL, retryAfter string) (bool, error) {
	t.mu.Lock()
	count := t.state.Refusals[rawURL] + 1
	snap, prevDone, myDone := t.applyPauseLocked(rawURL, count, retryAfter)
	t.mu.Unlock()

	err := t.finishCheckpoint(snap, prevDone, myDone)
	if err != nil {
		return false, err
	}
	return !t.Stopped() && count <= Max429Retries, nil
}

// Refuse records rawURL as permanently refused on 429 (skipping per-URL retries),
// pauses the origin, and checkpoints state.
func (t *CrawlThrottle) Refuse(rawURL, retryAfter string) error {
	t.mu.Lock()
	snap, prevDone, myDone := t.applyPauseLocked(rawURL, Max429Retries+1, retryAfter)
	t.mu.Unlock()

	return t.finishCheckpoint(snap, prevDone, myDone)
}

// Recovered records a non-429 response for rawURL, clearing any refusal run and
// restoring MinThrottleIntervalMs after ThrottleRecoveryPages consecutive responses.
func (t *CrawlThrottle) Recovered(rawURL string) error {
	t.mu.Lock()
	t.state.Served++
	delete(t.state.Refusals, rawURL)
	normalPace := t.state.Served >= ThrottleRecoveryPages && t.state.IntervalMs > MinThrottleIntervalMs
	if normalPace {
		t.state.IntervalMs = MinThrottleIntervalMs
	}
	if t.state.GivenUpRun == 0 && !normalPace {
		t.mu.Unlock()
		return nil
	}
	t.state.GivenUpRun = 0
	snap, prevDone, myDone := t.enqueueCheckpointLocked()
	t.mu.Unlock()

	return t.finishCheckpoint(snap, prevDone, myDone)
}

// Stopped reports whether the crawl must halt due to a checkpoint failure,
// MaxRefusedURLs consecutive refusals, or exceeding MaxCrawlCooldownMs.
func (t *CrawlThrottle) Stopped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stoppedLocked()
}

// CheckpointFailed reports whether persisting throttle state has failed.
func (t *CrawlThrottle) CheckpointFailed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.checkpointFailed
}

// CheckpointErr returns the first persist error encountered, if any.
func (t *CrawlThrottle) CheckpointErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.checkpointErr
}

// State returns a deep-copied snapshot of the current CrawlThrottleState.
func (t *CrawlThrottle) State() domain.CrawlThrottleState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}

func (t *CrawlThrottle) stoppedLocked() bool {
	return t.checkpointFailed ||
		t.state.GivenUpRun >= MaxRefusedURLs ||
		t.state.CooldownMs > MaxCrawlCooldownMs
}

func (t *CrawlThrottle) snapshotLocked() domain.CrawlThrottleState {
	cp := t.state
	cp.Refusals = make(map[string]int, len(t.state.Refusals))
	for k, v := range t.state.Refusals {
		cp.Refusals[k] = v
	}
	return cp
}

func (t *CrawlThrottle) applyPauseLocked(
	rawURL string,
	count int,
	retryAfter string,
) (domain.CrawlThrottleState, chan struct{}, chan struct{}) {
	t.state.Served = 0
	// Only a fresh URL's first 429 slows origin pacing; repeat refusals on the same URL do not.
	if count == 1 {
		t.state.IntervalMs = min(MaxThrottleIntervalMs, t.state.IntervalMs*2)
	}
	if count > Max429Retries {
		delete(t.state.Refusals, rawURL)
		t.state.GivenUpRun++
	} else {
		t.state.Refusals[rawURL] = count
	}

	now := t.nowFn()
	nowMs := now.UnixMilli()
	delayMs, ok := ParseRetryAfterMs(retryAfter, now)
	if !ok {
		delayMs = default429DelayMs(t.state.GivenUpRun)
	}
	if delayMs < t.state.IntervalMs {
		delayMs = t.state.IntervalMs
	}

	pausedUntil := max(t.state.PausedUntil, nowMs+delayMs)
	t.state.CooldownMs += pausedUntil - max(nowMs, t.state.PausedUntil)
	t.state.PausedUntil = pausedUntil

	return t.enqueueCheckpointLocked()
}

func (t *CrawlThrottle) enqueueCheckpointLocked() (domain.CrawlThrottleState, chan struct{}, chan struct{}) {
	snap := t.snapshotLocked()
	if t.persist == nil {
		return snap, nil, nil
	}
	prev := t.lastCheckpoint
	done := make(chan struct{})
	t.lastCheckpoint = done
	return snap, prev, done
}

func (t *CrawlThrottle) finishCheckpoint(
	snap domain.CrawlThrottleState,
	prevDone chan struct{},
	myDone chan struct{},
) error {
	if myDone == nil {
		return nil
	}
	defer close(myDone)

	if prevDone != nil {
		<-prevDone
	}

	t.mu.Lock()
	if t.checkpointFailed {
		err := t.checkpointErr
		t.mu.Unlock()
		return err
	}
	persistFn := t.persist
	t.mu.Unlock()

	if err := persistFn(snap); err != nil {
		t.mu.Lock()
		t.checkpointFailed = true
		if t.checkpointErr == nil {
			t.checkpointErr = err
		}
		t.mu.Unlock()
		return err
	}
	return nil
}

func default429DelayMs(givenUpRun int) int64 {
	if givenUpRun <= 0 {
		return First429DelayMs
	}
	if givenUpRun >= 10 {
		return MaxCrawlCooldownMs + 1
	}
	d := First429DelayMs << uint(givenUpRun)
	if d > MaxCrawlCooldownMs+1 {
		return MaxCrawlCooldownMs + 1
	}
	return d
}

// NewDiscoveryRateLimitWait returns a goroutine-safe shared 429 wait coordinator
// for Phase 1 discovery (robots.txt and concurrent sitemap fetches), bounding
// each wait at DiscoveryWaitMs (60s) and cumulative waits at DiscoveryWaitBudgetMs (120s).
func NewDiscoveryRateLimitWait(opts ...ThrottleOption) func(ctx context.Context, retryAfter string) bool {
	cfg := defaultThrottleConfig(opts...)
	var (
		mu          sync.Mutex
		pausedUntil int64
		waitedMs    int64
	)
	return func(ctx context.Context, retryAfter string) bool {
		if ctx.Err() != nil {
			return false
		}

		mu.Lock()
		now := cfg.nowFn()
		nowMs := now.UnixMilli()
		delayMs := DiscoveryWaitMs
		if parsed, ok := ParseRetryAfterMs(retryAfter, now); ok && parsed < delayMs {
			delayMs = parsed
		}
		until := max(pausedUntil, nowMs+delayMs)
		added := until - max(nowMs, pausedUntil)
		if waitedMs+added > DiscoveryWaitBudgetMs {
			mu.Unlock()
			return false
		}
		waitedMs += added
		pausedUntil = until
		waitMs := until - nowMs
		mu.Unlock()

		if waitMs <= 0 {
			return ctx.Err() == nil
		}
		if err := cfg.sleepFn(ctx, time.Duration(waitMs)*time.Millisecond); err != nil {
			return false
		}
		return ctx.Err() == nil
	}
}
