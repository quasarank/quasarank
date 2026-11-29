package projects

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// DefaultClaimLease is the default deduplication lock lease duration (180 seconds),
// exceeding upstream provider timeouts so failed requests back off safely.
const DefaultClaimLease = 180 * time.Second

const maxClaimKeyRunes = 255

// ClaimStore provides concurrent refresh deduplication with fencing tokens.
type ClaimStore interface {
	Claim(ctx context.Context, claimKey string, projectID *uuid.UUID, lease time.Duration) (uuid.UUID, bool, error)
	Finish(ctx context.Context, claimKey string, token uuid.UUID, cooldown time.Duration) error
	Release(ctx context.Context, claimKey string, token uuid.UUID) error
}

// NormalizeClaimKey sanitizes NUL bytes, trims whitespace, and enforces the
// 1..255 character bound for refresh claim keys.
func NormalizeClaimKey(raw string) (string, error) {
	clean := strings.TrimSpace(domain.SanitizeNUL(raw))
	n := utf8.RuneCountInString(clean)
	if n < 1 || n > maxClaimKeyRunes {
		return "", fmt.Errorf("%w: claim_key must be between 1 and %d characters", domain.ErrValidation, maxClaimKeyRunes)
	}
	return clean, nil
}
