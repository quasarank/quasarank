package filecache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// KindValue identifies a finalized cached payload envelope.
	KindValue = "value"
	// KindReceipt identifies a stage-1 asynchronous receipt envelope.
	KindReceipt = "receipt"
)

var (
	// ErrInvalidNamespace is returned when a namespace fails the
	// ^[a-z0-9][a-z0-9_-]{0,63}$ validation guard.
	ErrInvalidNamespace = errors.New("filecache: invalid namespace")
	// ErrEmptyRootDir is returned when Store is configured with an empty root directory.
	ErrEmptyRootDir = errors.New("filecache: root directory must not be empty")
)

// Envelope wraps a cached value or receipt with schema version and TTL metadata.
type Envelope struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          string          `json:"kind"`
	CachedAt      time.Time       `json:"cached_at"`
	ExpiresAt     time.Time       `json:"expires_at"`
	Payload       json.RawMessage `json:"payload"`
}

// Option configures a Store during construction.
type Option func(*Store)

// WithClock overrides the clock used for TTL calculations and expiration checks.
func WithClock(clock func() time.Time) Option {
	return func(s *Store) {
		if clock != nil {
			s.now = clock
		}
	}
}

// Store implements an atomic, SHA-256 sharded local file cache with two-stage
// receipt upgrade primitives.
type Store struct {
	rootDir string
	now     func() time.Time
}

// New constructs a Store rooted at rootDir.
func New(rootDir string, opts ...Option) *Store {
	cleaned := strings.TrimSpace(rootDir)
	if cleaned != "" {
		cleaned = filepath.Clean(cleaned)
	}
	s := &Store{
		rootDir: cleaned,
		now:     time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// PathFor returns the deterministic sharded path
// <rootDir>/cache/<namespace>/<sha256[0:2]>/<sha256>.json.
// It returns an empty string when rootDir is empty or namespace is invalid.
func (s *Store) PathFor(namespace, key string) string {
	p, err := s.resolvePath(namespace, key)
	if err != nil {
		return ""
	}
	return p
}

// Set atomically stores a finalized value envelope under (namespace, key).
func (s *Store) Set(namespace, key string, schemaVersion int, ttl time.Duration, payload any) error {
	return s.writeEnvelope(namespace, key, KindValue, schemaVersion, ttl, payload)
}

// Get reads a finalized value envelope matching expectedSchemaVersion and not expired.
// Missing entries, expired entries, kind/version mismatches, corrupted JSON, or payload
// unmarshal mismatches return (false, nil).
func (s *Store) Get(namespace, key string, expectedSchemaVersion int, out any) (bool, error) {
	return s.readEnvelope(namespace, key, KindValue, expectedSchemaVersion, out)
}

// PutReceipt atomically stores a stage-1 receipt envelope under (namespace, key).
func (s *Store) PutReceipt(namespace, key string, schemaVersion int, ttl time.Duration, receipt any) error {
	return s.writeEnvelope(namespace, key, KindReceipt, schemaVersion, ttl, receipt)
}

// GetReceipt reads a stage-1 receipt envelope matching expectedSchemaVersion and not expired.
// Missing entries, expired entries, kind/version mismatches, corrupted JSON, or payload
// unmarshal mismatches return (false, nil).
func (s *Store) GetReceipt(namespace, key string, expectedSchemaVersion int, out any) (bool, error) {
	return s.readEnvelope(namespace, key, KindReceipt, expectedSchemaVersion, out)
}

// UpgradeReceipt atomically replaces any existing receipt (or writes a fresh key) with
// a finalized value envelope under (namespace, key).
func (s *Store) UpgradeReceipt(namespace, key string, schemaVersion int, ttl time.Duration, payload any) error {
	return s.writeEnvelope(namespace, key, KindValue, schemaVersion, ttl, payload)
}

// Delete removes any cached value or receipt stored under (namespace, key).
// Missing entries return nil; invalid namespace or empty root directory return
// ErrInvalidNamespace or ErrEmptyRootDir respectively.
func (s *Store) Delete(namespace, key string) error {
	path, err := s.resolvePath(namespace, key)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("filecache: delete cache entry: %w", err)
	}
	return nil
}

// PruneExpired walks <rootDir>/cache and removes expired, unreadable, or corrupt .json
// entries while ignoring active .tmp-* files.
func (s *Store) PruneExpired() (int, error) {
	if s.rootDir == "" {
		return 0, ErrEmptyRootDir
	}

	cacheRoot := filepath.Join(s.rootDir, "cache")
	now := s.now().UTC()
	removed := 0

	err := filepath.WalkDir(cacheRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		name := d.Name()
		if strings.HasPrefix(name, ".tmp-") || !strings.HasSuffix(name, ".json") {
			return nil
		}

		data, readErr := os.ReadFile(path)
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}

		if !isStaleEntry(data, readErr, now) {
			return nil
		}

		if rmErr := os.Remove(path); rmErr != nil {
			if errors.Is(rmErr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("filecache: remove stale entry %s: %w", path, rmErr)
		}
		removed++
		return nil
	})
	if err != nil {
		return removed, fmt.Errorf("filecache: prune expired: %w", err)
	}
	return removed, nil
}

func isStaleEntry(data []byte, readErr error, now time.Time) bool {
	if readErr != nil {
		return true
	}
	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return true
	}
	if env.Kind != KindValue && env.Kind != KindReceipt {
		return true
	}
	if env.ExpiresAt.IsZero() || len(env.Payload) == 0 {
		return true
	}
	return now.After(env.ExpiresAt)
}

func (s *Store) resolvePath(namespace, key string) (string, error) {
	if s.rootDir == "" {
		return "", ErrEmptyRootDir
	}
	if !isValidNamespace(namespace) {
		return "", fmt.Errorf("%w: %q", ErrInvalidNamespace, namespace)
	}
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(s.rootDir, "cache", namespace, h[:2], h+".json"), nil
}

func (s *Store) writeEnvelope(namespace, key, kind string, schemaVersion int, ttl time.Duration, payload any) error {
	finalPath, err := s.resolvePath(namespace, key)
	if err != nil {
		return err
	}

	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("filecache: marshal payload: %w", err)
	}

	now := s.now().UTC()
	env := Envelope{
		SchemaVersion: schemaVersion,
		Kind:          kind,
		CachedAt:      now,
		ExpiresAt:     now.Add(ttl),
		Payload:       json.RawMessage(rawPayload),
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("filecache: marshal envelope: %w", err)
	}

	dir := filepath.Dir(finalPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("filecache: create shard directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("filecache: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	closed := false
	committed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("filecache: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("filecache: sync temp file: %w", err)
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("filecache: close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("filecache: atomic rename: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) readEnvelope(namespace, key, expectedKind string, expectedSchemaVersion int, out any) (bool, error) {
	path, err := s.resolvePath(namespace, key)
	if err != nil {
		return false, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("filecache: read cache entry: %w", err)
	}

	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return false, nil
	}
	if env.Kind != expectedKind || env.SchemaVersion != expectedSchemaVersion {
		return false, nil
	}
	if env.ExpiresAt.IsZero() || s.now().UTC().After(env.ExpiresAt) {
		return false, nil
	}
	if len(env.Payload) == 0 {
		return false, nil
	}
	if out != nil {
		if err := json.Unmarshal(env.Payload, out); err != nil {
			var invalidUnmarshalErr *json.InvalidUnmarshalError
			if errors.As(err, &invalidUnmarshalErr) {
				return false, err
			}
			return false, nil
		}
	}
	return true, nil
}

// isValidNamespace enforces ^[a-z0-9][a-z0-9_-]{0,63}$ to prevent path traversal.
func isValidNamespace(namespace string) bool {
	if len(namespace) == 0 || len(namespace) > 64 {
		return false
	}
	for i := 0; i < len(namespace); i++ {
		c := namespace[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && c != '_' && c != '-' {
			return false
		}
	}
	return true
}
