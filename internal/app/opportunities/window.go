package opportunities

import (
	"fmt"
	"time"

	// Static builds may ship without system zoneinfo (D14).
	_ "time/tzdata"

	"github.com/quasarank/quasarank/internal/domain"
)

// DefaultAnchorTimeZone anchors the default window when no GA4 property time zone
// applies. Search Console reports its days in Pacific Time.
const DefaultAnchorTimeZone = "America/Los_Angeles"

// Opportunity result cache.
const (
	CacheNamespace     = "search_opportunities"
	CacheTTL           = time.Hour
	cacheSchemaVersion = 1
)

// Default window shape: [T-30, T-3], 28 inclusive days ending three days before
// today in the anchor time zone (Spec 5.2.2).
const (
	windowLagDays = 3
	windowDays    = 28
)

// ResolveWindow returns the default inclusive 28-day window ending three days before
// today in tz, as YYYY-MM-DD dates. An empty tz means DefaultAnchorTimeZone; an
// unknown zone is a domain.ErrValidation.
func ResolveWindow(now time.Time, tz string) (startDate, endDate string, err error) {
	if tz == "" {
		tz = DefaultAnchorTimeZone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", "", fmt.Errorf("%w: unknown time zone %q", domain.ErrValidation, tz)
	}
	y, m, d := now.In(loc).Date()
	end := time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -windowLagDays)
	start := end.AddDate(0, 0, -(windowDays - 1))
	return start.Format(time.DateOnly), end.Format(time.DateOnly), nil
}
