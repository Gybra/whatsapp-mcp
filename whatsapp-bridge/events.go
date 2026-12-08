package main

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Events protocol v1 (docs/events-protocol-v1.md): GET /api/events streams one JSON
// object per line. Events carry identifiers and states, never message contents.
const (
	maxEventSubscribers = 4
	eventBuffer         = 64
	eventPingInterval   = 25 * time.Second
	eventWriteTimeout   = 10 * time.Second
)

type StateEvent struct {
	Type      string `json:"type"` // "state"
	State     string `json:"state"`
	Connected bool   `json:"connected"`
}

type MessageEvent struct {
	Type      string    `json:"type"` // "message"
	ChatJID   string    `json:"chat_jid"`
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	IsFromMe  bool      `json:"is_from_me"`
}

var pingLine = []byte("{\"type\":\"ping\"}\n")

// EventHub fans events out to the local API's event streams. A subscriber that
// falls behind is stopped rather than slowing the bridge down; it reconnects and
// catches up with the read tools.
type EventHub struct {
	mu     sync.Mutex
	subs   map[*subscriber]struct{}
	state  []byte // the last announced state line
	closed bool
}

type subscriber struct {
	lines   chan []byte
	stop    chan struct{}
	stopped bool
}

// Subscription is one open event stream.
type Subscription struct {
	Lines <-chan []byte
	// Stop is closed when the subscriber fell behind or the hub closed; queued lines are then abandoned.
	Stop <-chan struct{}
	// State is the last announced state line, taken together with the registration so that
	// no older state can follow it on Lines; nil before the first announcement.
	State []byte
}

func NewEventHub() *EventHub {
	return &EventHub{subs: make(map[*subscriber]struct{})}
}

// Subscribe registers a stream and returns the function that ends it. A stream keeps its
// slot until that function runs, even after it was stopped.
func (h *EventHub) Subscribe() (Subscription, func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return Subscription{}, nil, ErrClosed
	}
	if len(h.subs) >= maxEventSubscribers {
		return Subscription{}, nil, ErrBusy
	}
	s := &subscriber{lines: make(chan []byte, eventBuffer), stop: make(chan struct{})}
	h.subs[s] = struct{}{}
	return Subscription{Lines: s.lines, Stop: s.stop, State: h.state}, func() { h.remove(s) }, nil
}

// Publish never blocks. It is a no-op on a nil hub, so runtimes built without one stay silent.
func (h *EventHub) Publish(event any) {
	if h == nil {
		return
	}
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	line = append(line, '\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := event.(StateEvent); ok {
		h.state = line
	}
	for s := range h.subs {
		if s.stopped {
			continue
		}
		select {
		case s.lines <- line:
		default:
			h.stopLocked(s)
		}
	}
}

// Close stops every stream; later subscriptions fail with ErrClosed.
func (h *EventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for s := range h.subs {
		h.stopLocked(s)
	}
}

func (h *EventHub) stopLocked(s *subscriber) {
	if !s.stopped {
		s.stopped = true
		close(s.stop)
	}
}

func (h *EventHub) remove(s *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, s)
	h.stopLocked(s)
}

// events streams the current state, then every published event, with a ping when idle.
func (a *api) events(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Events == nil {
		writeError(w, ErrClosed)
		return
	}
	sub, unsubscribe, err := a.cfg.Events.Subscribe()
	if err != nil {
		writeError(w, err)
		return
	}
	defer unsubscribe()
	rc := http.NewResponseController(w)
	// The stream outlives the server's write timeout: each write gets its own deadline.
	// Recorders used in tests do not support deadlines, so that error is ignored.
	write := func(line []byte) bool {
		rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout))
		if _, err := w.Write(line); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	first := sub.State
	if first == nil { // no state announced yet: nothing older can be queued
		runtime := RuntimeStatus{State: "offline"}
		if a.cfg.Status != nil {
			runtime = a.cfg.Status()
		}
		first, _ = json.Marshal(StateEvent{Type: "state", State: runtime.State, Connected: runtime.Connected})
		first = append(first, '\n')
	}
	if !write(first) {
		return
	}
	ping := time.NewTicker(eventPingInterval)
	defer ping.Stop()
	for {
		select {
		case <-sub.Stop: // checked first, so a stopped stream writes nothing more
			return
		default:
		}
		select {
		case <-sub.Stop:
			return
		case <-r.Context().Done():
			return
		case line := <-sub.Lines:
			if !write(line) {
				return
			}
		case <-ping.C:
			if !write(pingLine) {
				return
			}
		}
	}
}
