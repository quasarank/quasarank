package ga4

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// Cache namespaces, schema version and TTLs (Spec 20 2.2). The fixed-key
// namespaces ga4_properties and ga4_health and their key builders live in the
// google package (google.GA4PropertiesCacheNamespace, google.GA4HealthCacheKey
// and so on), because the Google connection service deletes them on OAuth
// connect and disconnect (R20-F4).
const (
	CacheSchemaVersion = 1
	NamespaceReports   = "ga4_reports"
	NamespaceOverview  = "ga4_overview"

	PropertiesTTL = 15 * time.Minute
	ReportsTTL    = time.Hour
	OverviewTTL   = time.Hour
	HealthTTL     = 6 * time.Hour
)

// versionedPrefix is the O(1)-invalidating prefix of the parameterized keys: a
// rebind bumps the connection's updated_at, so stale entries are never read again.
func versionedPrefix(projectID uuid.UUID, propertyID string, ver time.Time) string {
	return fmt.Sprintf("v1:project:%s:prop:%s:ver:%d", projectID, propertyID, ver.UTC().UnixNano())
}

// ReportsCacheKey is the ga4_reports key:
// v1:project:{p}:prop:{prop}:ver:{UnixNano}:kind:{kind}:req:{canonicalJSON}.
func ReportsCacheKey(projectID uuid.UUID, propertyID string, ver time.Time, kind string, canonicalReq []byte) string {
	return versionedPrefix(projectID, propertyID, ver) + ":kind:" + kind + ":req:" + string(canonicalReq)
}

// OverviewCacheKey is the ga4_overview key:
// v1:project:{p}:prop:{prop}:ver:{UnixNano}:overview:req:{canonicalJSON}.
func OverviewCacheKey(projectID uuid.UUID, propertyID string, ver time.Time, canonicalReq []byte) string {
	return versionedPrefix(projectID, propertyID, ver) + ":overview:req:" + string(canonicalReq)
}

// cacheGet reads a cache entry into out. A disabled cache or a read failure
// (logged) is a miss.
func (s *Service) cacheGet(ctx context.Context, namespace, key string, out any) bool {
	if s.cache == nil {
		return false
	}
	ok, err := s.cache.Get(namespace, key, CacheSchemaVersion, out)
	if err != nil {
		s.logger.WarnContext(ctx, "ga4 cache read failed", slog.String("namespace", namespace), slog.String("cause", err.Error()))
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
		s.logger.WarnContext(ctx, "ga4 cache write failed", slog.String("namespace", namespace), slog.String("cause", err.Error()))
	}
}

// cacheDelete removes a cache entry. A failure is logged and never fails the caller.
func (s *Service) cacheDelete(ctx context.Context, namespace, key string) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Delete(namespace, key); err != nil {
		s.logger.WarnContext(ctx, "ga4 cache delete failed", slog.String("namespace", namespace), slog.String("cause", err.Error()))
	}
}
