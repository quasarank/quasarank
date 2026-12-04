// Package indexnow owns the per-project IndexNow key, key-file verification and submission.
package indexnow

import (
	"context"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// keyPattern is the only accepted IndexNow key shape: 32 lowercase hex characters.
var keyPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidKey reports whether key matches ^[0-9a-f]{32}$.
func ValidKey(key string) bool {
	return keyPattern.MatchString(key)
}

// ProjectKey is an active project's domain and IndexNow key. Domain and Key are
// "" when the column is NULL.
type ProjectKey struct {
	Domain string
	Key    string
}

// KeyStore persists projects.indexnow_key.
type KeyStore interface {
	// GetProjectKey returns the active project's domain and key, or domain.ErrNotFound
	// when the project is missing or archived.
	GetProjectKey(ctx context.Context, projectID uuid.UUID) (ProjectKey, error)
	// EnsureKey atomically stores candidateKey when the active project has no key yet.
	// It returns created=true only for the call that stored it; concurrent losers get
	// the winning key with created=false. A malformed candidate is domain.ErrValidation;
	// a missing or archived project is domain.ErrNotFound.
	EnsureKey(ctx context.Context, projectID uuid.UUID, candidateKey string, now time.Time) (ProjectKey, bool, error)
}
