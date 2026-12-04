package indexnow_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/app/indexnow"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"
)

// fakeKeyStore is an in-memory indexnow.KeyStore that counts EnsureKey calls.
// When winnerKey is set, EnsureKey behaves as if a concurrent caller stored
// winnerKey first.
type fakeKeyStore struct {
	mu          sync.Mutex
	domain      string
	key         string
	winnerKey   string
	getErr      error
	ensureCalls int
	ensureArgs  []string
	ensureTimes []time.Time
}

var _ indexnow.KeyStore = (*fakeKeyStore)(nil)

func (f *fakeKeyStore) GetProjectKey(_ context.Context, _ uuid.UUID) (indexnow.ProjectKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return indexnow.ProjectKey{}, f.getErr
	}
	return indexnow.ProjectKey{Domain: f.domain, Key: f.key}, nil
}

func (f *fakeKeyStore) EnsureKey(_ context.Context, _ uuid.UUID, candidate string, now time.Time) (indexnow.ProjectKey, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	f.ensureArgs = append(f.ensureArgs, candidate)
	f.ensureTimes = append(f.ensureTimes, now)
	if f.winnerKey != "" && f.key == "" {
		f.key = f.winnerKey
	}
	if f.key != "" {
		return indexnow.ProjectKey{Domain: f.domain, Key: f.key}, false, nil
	}
	f.key = candidate
	return indexnow.ProjectKey{Domain: f.domain, Key: f.key}, true, nil
}

func (f *fakeKeyStore) EnsureCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensureCalls
}

var hexKeyRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestIndexNowKey_GenerationAndDomainRequired(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()
	clock := fakeclock.New(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))

	t.Run("deterministic rand generates a 32-hex key", func(t *testing.T) {
		store := &fakeKeyStore{domain: "example.com"}
		seed := bytes.Repeat([]byte{0xab, 0x01}, 8)
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store, Rand: bytes.NewReader(seed), Now: clock.Now})

		info, err := svc.EnsureKey(ctx, pid)
		if err != nil {
			t.Fatalf("EnsureKey: %v", err)
		}
		want := hex.EncodeToString(seed)
		if info.Key == nil || *info.Key != want {
			t.Fatalf("Key = %v, want %q", info.Key, want)
		}
		if !hexKeyRe.MatchString(*info.Key) {
			t.Fatalf("Key %q does not match ^[0-9a-f]{32}$", *info.Key)
		}
		if !info.Created || info.Domain != "example.com" {
			t.Fatalf("info = %+v, want Created true and Domain example.com", info)
		}
		if store.EnsureCalls() != 1 || store.ensureArgs[0] != want {
			t.Fatalf("EnsureKey calls = %d args %v, want one call with %q", store.ensureCalls, store.ensureArgs, want)
		}
		if !store.ensureTimes[0].Equal(clock.Now()) {
			t.Fatalf("EnsureKey now = %v, want the injected clock %v", store.ensureTimes[0], clock.Now())
		}
	})

	t.Run("crypto rand default produces distinct valid keys", func(t *testing.T) {
		a := &fakeKeyStore{domain: "example.com"}
		b := &fakeKeyStore{domain: "example.com"}
		ka, err := indexnow.NewService(indexnow.ServiceOptions{Keys: a}).EnsureKey(ctx, pid)
		if err != nil {
			t.Fatalf("EnsureKey a: %v", err)
		}
		kb, err := indexnow.NewService(indexnow.ServiceOptions{Keys: b}).EnsureKey(ctx, pid)
		if err != nil {
			t.Fatalf("EnsureKey b: %v", err)
		}
		if !hexKeyRe.MatchString(*ka.Key) || !hexKeyRe.MatchString(*kb.Key) || *ka.Key == *kb.Key {
			t.Fatalf("keys %q and %q must be distinct 32-hex strings", *ka.Key, *kb.Key)
		}
	})

	t.Run("existing key returns created false with zero EnsureKey calls", func(t *testing.T) {
		existing := "0123456789abcdef0123456789abcdef"
		store := &fakeKeyStore{domain: "example.com", key: existing}
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store, Now: clock.Now})
		info, err := svc.EnsureKey(ctx, pid)
		if err != nil {
			t.Fatalf("EnsureKey: %v", err)
		}
		if info.Created || info.Key == nil || *info.Key != existing {
			t.Fatalf("info = %+v, want existing key with Created false", info)
		}
		if n := store.EnsureCalls(); n != 0 {
			t.Fatalf("EnsureKey calls = %d, want 0", n)
		}
	})

	t.Run("concurrent winner key is returned with created false", func(t *testing.T) {
		winner := "ffffffffffffffffffffffffffffffff"
		store := &fakeKeyStore{domain: "example.com", winnerKey: winner}
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store, Rand: bytes.NewReader(make([]byte, 16)), Now: clock.Now})
		info, err := svc.EnsureKey(ctx, pid)
		if err != nil {
			t.Fatalf("EnsureKey: %v", err)
		}
		if info.Created || *info.Key != winner {
			t.Fatalf("info = %+v, want winner %q with Created false", info, winner)
		}
	})

	t.Run("empty domain is a validation error", func(t *testing.T) {
		store := &fakeKeyStore{}
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store, Now: clock.Now})
		_, err := svc.EnsureKey(ctx, pid)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want ErrValidation", err)
		}
		if got, want := domain.UserMessage(err), "Add the project's website before using IndexNow."; got != want {
			t.Fatalf("UserMessage = %q, want %q", got, want)
		}
		if n := store.EnsureCalls(); n != 0 {
			t.Fatalf("EnsureKey calls = %d, want 0", n)
		}
	})

	t.Run("rand failure surfaces as an error without a store write", func(t *testing.T) {
		store := &fakeKeyStore{domain: "example.com"}
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store, Rand: bytes.NewReader([]byte{1, 2, 3}), Now: clock.Now})
		if _, err := svc.EnsureKey(ctx, pid); err == nil {
			t.Fatal("EnsureKey with a short Rand: want error")
		}
		if n := store.EnsureCalls(); n != 0 {
			t.Fatalf("EnsureKey calls = %d, want 0", n)
		}
	})

	t.Run("missing project propagates not found", func(t *testing.T) {
		store := &fakeKeyStore{getErr: domain.ErrNotFound}
		svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store})
		if _, err := svc.EnsureKey(ctx, pid); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("EnsureKey err = %v, want ErrNotFound", err)
		}
		if _, err := svc.GetKey(ctx, pid); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("GetKey err = %v, want ErrNotFound", err)
		}
	})
}

func TestIndexNowKey_GetKeyNullWhenAbsent(t *testing.T) {
	ctx := context.Background()
	pid := uuid.New()

	store := &fakeKeyStore{domain: "example.com"}
	svc := indexnow.NewService(indexnow.ServiceOptions{Keys: store})
	info, err := svc.GetKey(ctx, pid)
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got, want := string(raw), `{"domain":"example.com","key":null,"created":false}`; got != want {
		t.Fatalf("GetKey JSON = %s, want %s", got, want)
	}
	if store.EnsureCalls() != 0 {
		t.Fatal("GetKey must never write")
	}

	store.key = "0123456789abcdef0123456789abcdef"
	info, err = svc.GetKey(ctx, pid)
	if err != nil {
		t.Fatalf("GetKey: %v", err)
	}
	raw, _ = json.Marshal(info)
	if got, want := string(raw), `{"domain":"example.com","key":"0123456789abcdef0123456789abcdef","created":false}`; got != want {
		t.Fatalf("GetKey JSON = %s, want %s", got, want)
	}
}
