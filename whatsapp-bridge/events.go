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
// falls behind is disconnected rather than slowing the bridge down; it reconnects
// and catches up with the read tools.
type EventHub struct {
	mu     sync.Mutex
	subs   map[chan []byte]struct{}
	closed bool
}

func NewEventHub() *EventHub {
	return &EventHub{subs: make(map[chan []byte]struct{})}
}

// Subscribe returns a channel of encoded event lines and a function that ends the subscription.
func (h *EventHub) Subscribe() (<-chan []byte, func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, ErrClosed
	}
	if len(h.subs) >= maxEventSubscribers {
		return nil, nil, ErrBusy
	}
	ch := make(chan []byte, eventBuffer)
	h.subs[ch] = struct{}{}
	return ch, func() { h.drop(ch) }, nil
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
	for ch := range h.subs {
		select {
		case ch <- line:
		default:
			delete(h.subs, ch)
			close(ch)
		}
	}
}

// Close ends every stream; later subscriptions fail with ErrClosed.
func (h *EventHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for ch := range h.subs {
		delete(h.subs, ch)
		close(ch)
	}
}

func (h *EventHub) drop(ch chan []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[ch]; ok {
		delete(h.subs, ch)
		close(ch)
	}
}

// events streams the current state, then every published event, with a ping when idle.
func (a *api) events(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Events == nil {
		writeError(w, ErrClosed)
		return
	}
	lines, unsubscribe, err := a.cfg.Events.Subscribe()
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
	runtime := RuntimeStatus{State: "offline"}
	if a.cfg.Status != nil {
		runtime = a.cfg.Status()
	}
	first, _ := json.Marshal(StateEvent{Type: "state", State: runtime.State, Connected: runtime.Connected})
	if !write(append(first, '\n')) {
		return
	}
	ping := time.NewTicker(eventPingInterval)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-lines:
			if !ok || !write(line) {
				return
			}
		case <-ping.C:
			if !write(pingLine) {
				return
			}
		}
	}
}
