package dashboard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Read-through cache and refresh-deduplication constants (spec 3.3).
const (
	// CacheNamespace is the filecache namespace for dashboard cards.
	CacheNamespace = "dashboard_agg"
	// CacheSchemaVersion is the filecache schema version of CacheEntry.
	CacheSchemaVersion = 1
	// DiskTTL keeps entries long enough for stale fallback during outages.
	DiskTTL = 90 * 24 * time.Hour
	// LocalMaxAge is the freshness window of the database-backed cards.
	LocalMaxAge = 5 * time.Minute
	// SearchMaxAge is the freshness window of the search card.
	SearchMaxAge = 24 * time.Hour
	// DefaultClaimLease is the refresh claim lease.
	DefaultClaimLease = 180 * time.Second
	// FailureBackoff is the claim cooldown after a loader failure.
	FailureBackoff = 5 * time.Minute
	// DefaultCardTimeout bounds each card loader.
	DefaultCardTimeout = 5 * time.Second
	// EmergingBaselineRowLimit is the 28-day baseline row cap; a baseline
	// that fills it is treated as truncated.
	EmergingBaselineRowLimit = 25000
)

// Fixed, sanitized card messages. Raw upstream or driver error text never
// reaches a response.
const (
	MsgContendedStale  = "Refresh already in progress or temporarily backed off."
	MsgContendedEmpty  = "Refresh already in progress; retry shortly."
	MsgRefreshFailed   = "Refresh failed; try again later."
	MsgRefreshTimedOut = "Refresh timed out; try again later."
)

const (
	keyPrefix       = "dashboard:v1:"
	maxClaimKeyRune = 255
	noneSegment     = "none"
)

// CacheEntry is the value stored under CacheNamespace.
type CacheEntry[T any] struct {
	Status    CardStatus `json:"status"`
	Value     *T         `json:"value"`
	FetchedAt time.Time  `json:"fetched_at"`
}

// CacheKey builds the canonical card cache key:
// dashboard:v1:<section>:project:<uuid>:domain:<domain|none>:loc:<code>:lang:<lang|none>.
// Editing the project's domain, location or language changes the key.
func CacheKey(section Section, p ProjectMeta) string {
	return fmt.Sprintf("%s%s:project:%s:domain:%s:loc:%d:lang:%s",
		keyPrefix, section, p.ID, normalizeDomain(p.Domain), p.LocationCode, normalizeSegment(p.DefaultLanguage))
}

// SearchCacheKey is the search card key: CacheKey(SectionSearch, p) plus
// ":conn:<fingerprint>". The fingerprint folds in each source's connected
// state, row version (connection id plus updated_at) and bound site or
// property, so a disconnect, a reconnect-required state, a rebind or a new
// connection row is a cache miss, as in the GSC, GA4 and opportunities caches.
func SearchCacheKey(p ProjectMeta, c SearchConnections) string {
	fp := fmt.Sprintf("gsc|%t|%s|%s|ga4|%t|%s|%s",
		c.GSCConnected, c.GSCVersion, derefOrEmpty(c.GSCSiteURL),
		c.GA4Connected, c.GA4Version, derefOrEmpty(c.GA4PropertyID))
	sum := sha256.Sum256([]byte(fp))
	return CacheKey(SectionSearch, p) + ":conn:" + hex.EncodeToString(sum[:8])
}

func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ClaimKey maps a cache key to its refresh claim key. Keys within 255 runes
// are used unchanged. Longer keys (D22) become
// dashboard:v1:<section>:project:<uuid>:h:<sha256hex(cacheKey)>.
func ClaimKey(cacheKey string) string {
	if utf8.RuneCountInString(cacheKey) <= maxClaimKeyRune {
		return cacheKey
	}
	sum := sha256.Sum256([]byte(cacheKey))
	h := hex.EncodeToString(sum[:])
	prefix := keyPrefix
	if i := strings.Index(cacheKey, ":domain:"); i > 0 {
		prefix = cacheKey[:i] + ":"
	}
	return prefix + "h:" + h
}

func normalizeDomain(d *string) string {
	if d == nil {
		return noneSegment
	}
	return normalizeSegment(strings.TrimSuffix(strings.TrimSpace(*d), "."))
}

func normalizeSegment(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return noneSegment
	}
	return s
}

// ReadThroughOptions configures one ReadThrough call.
type ReadThroughOptions[T any] struct {
	Key          string
	ProjectID    uuid.UUID
	MaxAge       time.Duration
	ForceRefresh bool
	// ShouldCache, when set, is evaluated on a successful load; false skips
	// the cache write (the claim is still finished).
	ShouldCache func(CardStatus, *T) bool
	Load        func(context.Context) (CardStatus, *T, error)
	// Logger receives warn-level diagnostics (raw error text stays here and
	// never reaches the envelope). Nil discards them.
	Logger *slog.Logger
}

// ReadThrough serves one card through the claim-deduplicated cache (spec
// 3.3). It never returns an error: failures degrade to a stale or error
// envelope with a fixed message.
//
// A load that ends because ctx was cancelled releases the claim. Any other
// load failure, including ctx reaching its own deadline, finishes the claim
// with FailureBackoff. Claim cleanup always runs on a detached context.
func ReadThrough[T any](ctx context.Context, claims RefreshClaimer, cache CacheStore, now func() time.Time, o ReadThroughOptions[T]) CardEnvelope[T] {
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("cache_key", o.Key)

	entry, hit := readEntry[T](cache, o.Key, log)
	if !o.ForceRefresh && hit && isFresh(entry, now(), o.MaxAge) {
		return freshEnvelope(entry)
	}

	claimKey := ClaimKey(o.Key)
	projectID := o.ProjectID
	token, acquired, err := claims.Claim(ctx, claimKey, &projectID, DefaultClaimLease)
	if err != nil {
		log.Warn("dashboard refresh claim failed", "error", err)
		return failedEnvelope(entry, hit, MsgRefreshFailed)
	}
	if !acquired {
		if hit {
			env := staleEnvelope(entry, MsgContendedStale)
			env.RefreshInProgress = true
			return env
		}
		msg := MsgContendedEmpty
		return CardEnvelope[T]{Status: CardStatusEmpty, RefreshInProgress: true, RefreshError: &msg}
	}

	detached := context.WithoutCancel(ctx)
	if again, ok := readEntry[T](cache, o.Key, log); ok {
		entry, hit = again, true
		if !o.ForceRefresh && isFresh(again, now(), o.MaxAge) {
			finishClaim(detached, claims, claimKey, token, 0, log)
			return freshEnvelope(again)
		}
	}

	status, value, loadErr := o.Load(ctx)
	if loadErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			if err := claims.Release(detached, claimKey, token); err != nil {
				log.Warn("dashboard refresh claim release failed", "error", err)
			}
			return failedEnvelope(entry, hit, MsgRefreshFailed)
		}
		msg := MsgRefreshFailed
		if errors.Is(loadErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = MsgRefreshTimedOut
		}
		log.Warn("dashboard card load failed", "error", loadErr)
		finishClaim(detached, claims, claimKey, token, FailureBackoff, log)
		return failedEnvelope(entry, hit, msg)
	}

	if status == "" {
		status = CardStatusOK
		if value == nil {
			status = CardStatusEmpty
		}
	}
	fetchedAt := now()
	if o.ShouldCache == nil || o.ShouldCache(status, value) {
		fresh := CacheEntry[T]{Status: status, Value: value, FetchedAt: fetchedAt}
		if err := cache.Set(CacheNamespace, o.Key, CacheSchemaVersion, DiskTTL, fresh); err != nil {
			log.Warn("dashboard cache write failed", "error", err)
		}
	}
	finishClaim(detached, claims, claimKey, token, 0, log)
	return CardEnvelope[T]{Status: status, FetchedAt: &fetchedAt, Data: value}
}

func readEntry[T any](cache CacheStore, key string, log *slog.Logger) (CacheEntry[T], bool) {
	var entry CacheEntry[T]
	ok, err := cache.Get(CacheNamespace, key, CacheSchemaVersion, &entry)
	if err != nil {
		log.Warn("dashboard cache read failed", "error", err)
		return CacheEntry[T]{}, false
	}
	if !ok {
		return CacheEntry[T]{}, false
	}
	return entry, true
}

func isFresh[T any](e CacheEntry[T], now time.Time, maxAge time.Duration) bool {
	return now.Sub(e.FetchedAt) < maxAge
}

func finishClaim(ctx context.Context, claims RefreshClaimer, key string, token uuid.UUID, cooldown time.Duration, log *slog.Logger) {
	if err := claims.Finish(ctx, key, token, cooldown); err != nil {
		log.Warn("dashboard refresh claim finish failed", "error", err)
	}
}

func freshEnvelope[T any](e CacheEntry[T]) CardEnvelope[T] {
	fetchedAt := e.FetchedAt
	return CardEnvelope[T]{Status: e.Status, FetchedAt: &fetchedAt, Data: e.Value}
}

func staleEnvelope[T any](e CacheEntry[T], msg string) CardEnvelope[T] {
	fetchedAt := e.FetchedAt
	return CardEnvelope[T]{Status: CardStatusStale, FetchedAt: &fetchedAt, Stale: true, RefreshError: &msg, Data: e.Value}
}

// failedEnvelope serves the cached entry as stale when one exists, and an
// error card otherwise.
func failedEnvelope[T any](e CacheEntry[T], hit bool, msg string) CardEnvelope[T] {
	if hit {
		return staleEnvelope(e, msg)
	}
	return CardEnvelope[T]{Status: CardStatusError, RefreshError: &msg}
}
