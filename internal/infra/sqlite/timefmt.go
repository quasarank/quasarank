package sqlite

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/quasarank/quasarank/internal/domain"
)

// TimestampLayout is the fixed-width 9-digit UTC nanosecond layout used for all
// SQLite TEXT timestamps so SQL lexicographical comparisons match time.Time order.
const TimestampLayout = "2006-01-02T15:04:05.000000000Z"

// FormatTime formats t in UTC using TimestampLayout (exact 30-char width).
func FormatTime(t time.Time) string {
	return t.UTC().Format(TimestampLayout)
}

// FormatNullTime returns nil for a nil pointer or FormatTime(*t) otherwise.
func FormatNullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return FormatTime(*t)
}

// ParseTime parses a fixed-width UTC timestamp or standard RFC3339Nano/RFC3339 value into UTC.
func ParseTime(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("%w: sqlite empty timestamp", domain.ErrDatabase)
	}
	if t, err := time.Parse(TimestampLayout, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("%w: sqlite parse timestamp %q: invalid format", domain.ErrDatabase, raw)
}

// ParseNullTime parses a nullable TEXT timestamp column.
func ParseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid {
		return nil, nil
	}
	t, err := ParseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
