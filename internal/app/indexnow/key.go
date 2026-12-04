package indexnow

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/domain"
)

// keyBytes is the random length of a key; hex-encoded it is 32 characters.
const keyBytes = 16

// errDomainRequired is the Spec 6.1 step 1 rejection.
var errDomainRequired = fmt.Errorf("%w: Add the project's website before using IndexNow.", domain.ErrValidation)

// GetKey returns the project's domain and key without writing. Key is nil when
// no key has been created yet.
func (s *Service) GetKey(ctx context.Context, projectID uuid.UUID) (KeyInfo, error) {
	pk, err := s.keys.GetProjectKey(ctx, projectID)
	if err != nil {
		return KeyInfo{}, err
	}
	info := KeyInfo{Domain: pk.Domain}
	if pk.Key != "" {
		key := pk.Key
		info.Key = &key
	}
	return info, nil
}

// EnsureKey returns the project's key, creating it on first use (Spec 6.1).
// The project must have a domain. An existing key is returned with Created
// false and no write; otherwise a fresh 32-hex candidate goes through the
// store's atomic conditional update, so concurrent callers converge on one key
// and only the winner sees Created true.
func (s *Service) EnsureKey(ctx context.Context, projectID uuid.UUID) (KeyInfo, error) {
	pk, err := s.keys.GetProjectKey(ctx, projectID)
	if err != nil {
		return KeyInfo{}, err
	}
	if strings.TrimSpace(pk.Domain) == "" {
		return KeyInfo{}, errDomainRequired
	}
	if pk.Key != "" {
		key := pk.Key
		return KeyInfo{Domain: pk.Domain, Key: &key}, nil
	}

	candidate, err := s.generateKey()
	if err != nil {
		return KeyInfo{}, err
	}
	saved, created, err := s.keys.EnsureKey(ctx, projectID, candidate, s.now())
	if err != nil {
		return KeyInfo{}, err
	}
	key := saved.Key
	return KeyInfo{Domain: saved.Domain, Key: &key, Created: created}, nil
}

// generateKey reads keyBytes from the configured source and hex-encodes them.
func (s *Service) generateKey() (string, error) {
	buf := make([]byte, keyBytes)
	s.randMu.Lock()
	_, err := io.ReadFull(s.rand, buf)
	s.randMu.Unlock()
	if err != nil {
		return "", fmt.Errorf("indexnow: generate key: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
