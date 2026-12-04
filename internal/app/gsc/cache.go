package gsc

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"
)

// versionedPrefix is the O(1)-invalidating key prefix shared by gsc_analytics,
// gsc_inspect and gsc_seeds (Spec 4.6). A disconnect changes the connection id
// and a rebind bumps updated_at, so stale entries are never read again and age
// out through maintenance pruning.
func versionedPrefix(b binding) string {
	return fmt.Sprintf("v1:project:%s:conn:%s:v:%d:site:%s",
		b.projectID, b.conn.ID, b.conn.UpdatedAt.UTC().UnixNano(), b.siteURL)
}

// analyticsCacheKey is the gsc_analytics key for one normalized upstream
// request: v1:project:{p}:conn:{id}:v:{nano}:site:{site}:req:{canonicalJSON}.
// canonicalJSON marshals the request with Refresh cleared.
func analyticsCacheKey(b binding, req PerformanceRequest) (string, error) {
	req.Refresh = false
	canonical, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("gsc: encode cache key: %w", err)
	}
	return versionedPrefix(b) + ":req:" + string(canonical), nil
}

// cacheGet reads a cache entry into out. A disabled cache or a read failure
// (logged) is a miss.
func (s *Service) cacheGet(ctx context.Context, namespace, key string, out any) bool {
	if s.cache == nil {
		return false
	}
	ok, err := s.cache.Get(namespace, key, CacheSchemaVersion, out)
	if err != nil {
		s.logger.WarnContext(ctx, "gsc cache read failed", slog.String("namespace", namespace), slog.String("cause", err.Error()))
		return false
	}
	return ok
}

// cacheSet writes a cache entry. A write failure is logged and never fails the read.
func (s *Service) cacheSet(ctx context.Context, namespace, key string, ttl time.Duration, value any) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Set(namespace, key, CacheSchemaVersion, ttl, value); err != nil {
		s.logger.WarnContext(ctx, "gsc cache write failed", slog.String("namespace", namespace), slog.String("cause", err.Error()))
	}
}
