package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultHeartbeatInterval is the canonical SSE keepalive heartbeat interval.
	DefaultHeartbeatInterval = 15 * time.Second

	subscriberBufferSize = 64
)

// SSEEvent represents a single named Server-Sent Event frame emitted over /api/v1/events.
type SSEEvent struct {
	ID    uint64
	Event string
	Data  []byte
}

// EventBroker fans out named SSE events to active subscribers using bounded non-blocking queues.
// It implements jobs.EventPublisher directly.
type EventBroker struct {
	mu     sync.RWMutex
	seq    atomic.Uint64
	subs   map[chan SSEEvent]struct{}
	closed bool
}

// NewEventBroker constructs a ready-to-use EventBroker.
func NewEventBroker() *EventBroker {
	return &EventBroker{
		subs: make(map[chan SSEEvent]struct{}),
	}
}

// Publish encodes payload as compact JSON and delivers a named SSEEvent to all active
// subscribers without blocking slow consumers.
func (b *EventBroker) Publish(event string, payload any) {
	if b == nil {
		return
	}
	eventName := strings.TrimSpace(event)
	if eventName == "" || strings.ContainsAny(eventName, "\r\n") {
		return
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}

	ev := SSEEvent{
		ID:    b.seq.Add(1),
		Event: eventName,
		Data:  data,
	}
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// Subscribe registers a buffered subscriber channel (capacity 64) and returns an idempotent
// unsubscribe function that removes and closes the channel.
func (b *EventBroker) Subscribe() (<-chan SSEEvent, func()) {
	if b == nil {
		closedCh := make(chan SSEEvent)
		close(closedCh)
		return closedCh, func() {}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		closedCh := make(chan SSEEvent)
		close(closedCh)
		return closedCh, func() {}
	}

	ch := make(chan SSEEvent, subscriberBufferSize)
	b.subs[ch] = struct{}{}

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if _, ok := b.subs[ch]; ok {
				delete(b.subs, ch)
				close(ch)
			}
		})
	}
	return ch, unsub
}

// Close closes all active subscriber channels and makes future Publish/Subscribe calls no-ops.
func (b *EventBroker) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for ch := range b.subs {
		delete(b.subs, ch)
		close(ch)
	}
}

type sseHandler struct {
	heartbeatInterval time.Duration
	closing           <-chan struct{}
	broker            *EventBroker
}

func newSSEHandler(interval time.Duration, closing <-chan struct{}, broker *EventBroker) *sseHandler {
	if interval <= 0 {
		interval = DefaultHeartbeatInterval
	}
	return &sseHandler{
		heartbeatInterval: interval,
		closing:           closing,
		broker:            broker,
	}
}

func (h *sseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	var subCh <-chan SSEEvent
	if h.broker != nil {
		var unsub func()
		subCh, unsub = h.broker.Subscribe()
		defer unsub()
	}

	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		return
	}

	ticker := time.NewTicker(h.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.closing:
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case ev, ok := <-subCh:
			if !ok {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Event, ev.Data); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}
