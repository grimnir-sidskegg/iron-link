package ipc

import (
	"sync"

	"ironlink/daemon/internal/api"
)

// Hub fans daemon-side events out to all active Subscribe connections.
//
// A subscriber gets two buffered channels: one for log events, one for
// everything else (state, traffic, subscription and update events). If it
// lags past a buffer the Hub DROPS events for that subscriber rather than
// blocking the daemon (the stream is best-effort and lossy under load by
// design) — and because the log lines queue separately, a log flood never
// evicts a state transition. Drops are silent on the wire: a log line's seq
// gap is the client's signal. The snapshot func supplies the first `State`
// frame every subscriber receives.
type Hub struct {
	mu       sync.Mutex
	subs     map[int]subscriber
	next     int
	snapshot func() api.Event
}

// subscriber is one Subscribe connection's queues.
type subscriber struct {
	events chan api.Event
	logs   chan api.Event
}

// Per-subscriber buffer sizes: log lines arrive in bursts (a debug-level
// core under load), the other events are rare.
const (
	eventBuffer = 64
	logBuffer   = 1024
)

// NewHub builds a Hub. snapshot returns the current session `State` event sent
// as the first frame on every new subscription.
func NewHub(snapshot func() api.Event) *Hub {
	return &Hub{subs: make(map[int]subscriber), snapshot: snapshot}
}

// subscribe registers a new subscriber and returns its event and log channels
// plus a cancel func that unregisters and closes them. Internal: the server
// calls this.
func (h *Hub) subscribe() (events, logs <-chan api.Event, cancel func()) {
	sub := subscriber{
		events: make(chan api.Event, eventBuffer),
		logs:   make(chan api.Event, logBuffer),
	}
	h.mu.Lock()
	id := h.next
	h.next++
	h.subs[id] = sub
	h.mu.Unlock()

	return sub.events, sub.logs, func() {
		h.mu.Lock()
		if s, ok := h.subs[id]; ok {
			delete(h.subs, id)
			close(s.events)
			close(s.logs)
		}
		h.mu.Unlock()
	}
}

// Snapshot returns the current `State` frame (the first frame a subscriber
// receives).
func (h *Hub) Snapshot() api.Event { return h.snapshot() }

// Broadcast delivers ev to every subscriber, dropping it for any subscriber
// whose buffer for that kind of event is full (best-effort). It never logs:
// the daemon's logger broadcasts every line it records, so a log call from
// here would loop.
func (h *Hub) Broadcast(ev api.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.subs {
		ch := s.events
		if ev.Event == api.EventLog {
			ch = s.logs
		}
		select {
		case ch <- ev:
		default: // subscriber is lagging — drop rather than stall the daemon
		}
	}
}

// SubscriberCount reports the number of active subscribers (for tests / metrics).
func (h *Hub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}
