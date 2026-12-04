package google

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// StateTTL bounds how long a consent state stays redeemable.
const StateTTL = 10 * time.Minute

// PendingState is one in-flight consent, keyed by its single-use state.
type PendingState struct {
	State        string
	ProjectID    uuid.UUID
	Provider     string
	RedirectURI  string
	ReturnPath   string
	CodeVerifier string
	ExpiresAt    time.Time
	// ResultCh is non-nil only for a CLI or dedicated-port waiter. It is buffered (1)
	// and receives the callback outcome through a non-blocking send.
	ResultCh chan CallbackOutcome
}

// StateStore is the in-memory, mutex-guarded single-use state store.
type StateStore struct {
	mu      sync.Mutex
	now     func() time.Time
	pending map[string]PendingState
}

// NewStateStore returns an empty store reading time from now (time.Now when nil).
func NewStateStore(now func() time.Time) *StateStore {
	if now == nil {
		now = time.Now
	}
	return &StateStore{now: now, pending: make(map[string]PendingState)}
}

// Put purges expired states, then stores p under p.State.
func (s *StateStore) Put(p PendingState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, v := range s.pending {
		if now.After(v.ExpiresAt) {
			delete(s.pending, k)
		}
	}
	s.pending[p.State] = p
}

// Consume deletes state on first presentation, burning replays. It reports true only
// when the state existed and has not expired. An expired entry is still returned
// (with false) so the caller can notify its waiter.
func (s *StateStore) Consume(state string) (PendingState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[state]
	if !ok {
		return PendingState{}, false
	}
	delete(s.pending, state)
	return p, !s.now().After(p.ExpiresAt)
}
