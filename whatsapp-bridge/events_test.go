package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func nextLine(t *testing.T, lines <-chan []byte) string {
	t.Helper()
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatal("subscription closed")
		}
		return string(line)
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
	return ""
}

func expectNoLine(t *testing.T, lines <-chan []byte) {
	t.Helper()
	select {
	case line := <-lines:
		t.Fatalf("unexpected event %s", line)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestEventHubLimits(t *testing.T) {
	hub := NewEventHub()
	var subs []Subscription
	var ends []func()
	for range maxEventSubscribers {
		sub, end, err := hub.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		subs, ends = append(subs, sub), append(ends, end)
	}
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrBusy) {
		t.Fatalf("subscriber over the limit: %v", err)
	}

	// A subscriber that stops reading is stopped instead of blocking the others...
	for range eventBuffer + 1 {
		hub.Publish(MessageEvent{Type: "message", ID: "M"})
	}
	for _, sub := range subs {
		select {
		case <-sub.Stop:
		default:
			t.Fatal("a full subscriber was not stopped")
		}
	}
	// ...but keeps its slot until its stream really ends.
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrBusy) {
		t.Fatalf("a stopped stream that is still open freed its slot: %v", err)
	}
	ends[0]()
	ends[0]() // idempotent
	sub, end, err := hub.Subscribe()
	if err != nil {
		t.Fatalf("an ended stream still holds its slot: %v", err)
	}
	end()

	hub.Close()
	select {
	case <-sub.Stop:
	default:
		t.Fatal("close did not stop the stream")
	}
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrClosed) {
		t.Fatalf("subscribe after close: %v", err)
	}
	var nilHub *EventHub
	nilHub.Publish(StateEvent{}) // must not panic
}

func TestEventHubStateSnapshot(t *testing.T) {
	hub := NewEventHub()
	if sub, end, _ := hub.Subscribe(); sub.State != nil {
		t.Fatalf("state before any announcement: %s", sub.State)
	} else {
		end()
	}
	hub.Publish(StateEvent{Type: "state", State: "offline"})
	hub.Publish(StateEvent{Type: "state", State: "online", Connected: true})
	hub.Publish(MessageEvent{Type: "message", ID: "M1"})
	// The snapshot is the latest state, and nothing older is queued behind it.
	sub, end, _ := hub.Subscribe()
	defer end()
	if string(sub.State) != `{"type":"state","state":"online","connected":true}`+"\n" {
		t.Fatalf("snapshot: %s", sub.State)
	}
	expectNoLine(t, sub.Lines)
}

func TestRuntimeAnnouncesLiveMessagesAndStates(t *testing.T) {
	runtime, _ := newTestRuntime(t, nil)
	hub := NewEventHub()
	runtime.cfg.Events = hub
	sub, unsubscribe, err := hub.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	lines := sub.Lines

	runtime.handleEvent(&events.Connected{})
	if got := nextLine(t, lines); got != `{"type":"state","state":"online","connected":true}`+"\n" {
		t.Fatalf("connected: %s", got)
	}
	runtime.handleEvent(&events.Connected{}) // no change, no event
	expectNoLine(t, lines)

	// A LID chat is announced under the phone-number chat it is stored in; the text is never included.
	runtime.handleEvent(textEvent("L1", adaLID, adaLID, "secret plans", t0))
	var message MessageEvent
	line := nextLine(t, lines)
	if strings.Contains(line, "secret plans") || json.Unmarshal([]byte(line), &message) != nil {
		t.Fatalf("message event: %s", line)
	}
	if message != (MessageEvent{Type: "message", ChatJID: adaPN.String(), ID: "L1", Timestamp: t0, IsFromMe: false}) {
		t.Fatalf("message event: %+v", message)
	}

	// Nothing stored, nothing announced: reactions, and history replayed by WhatsApp.
	runtime.handleEvent(&events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: adaPN, Sender: adaPN}, ID: "R1", Timestamp: t0}, Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}})
	expectNoLine(t, lines)

	runtime.handleEvent(&events.LoggedOut{})
	if got := nextLine(t, lines); got != `{"type":"state","state":"action_required","connected":false}`+"\n" {
		t.Fatalf("logged out: %s", got)
	}
	runtime.handleEvent(&events.Disconnected{}) // action_required sticks until stopped
	expectNoLine(t, lines)
}

func TestRuntimeAnnouncesOwnSends(t *testing.T) {
	runtime, _ := newTestRuntime(t, nil)
	hub := NewEventHub()
	runtime.cfg.Events = hub
	sub, unsubscribe, _ := hub.Subscribe()
	defer unsubscribe()
	// WhatsApp sends no echo of this device's messages, so the bridge announces what it sent.
	runtime.recordOutgoing(context.Background(), adaPN, whatsmeow.SendResponse{ID: "3EB0SENT", Timestamp: t0}, StoredMessage{Content: "secret reply"})
	line := nextLine(t, sub.Lines)
	var message MessageEvent
	if strings.Contains(line, "secret reply") || json.Unmarshal([]byte(line), &message) != nil {
		t.Fatalf("sent event: %s", line)
	}
	if message != (MessageEvent{Type: "message", ChatJID: adaPN.String(), ID: "3EB0SENT", Timestamp: t0, IsFromMe: true}) {
		t.Fatalf("sent event: %+v", message)
	}
}

func TestAPIEventStream(t *testing.T) {
	a := newAPITest(t)
	hub := NewEventHub()
	cfg := APIConfig{Token: make([]byte, 32), Status: func() RuntimeStatus { return RuntimeStatus{State: "online", Connected: true} }, Events: hub}
	for i := range cfg.Token {
		cfg.Token[i] = byte(i + 1)
	}
	handler := NewAPI(cfg, a.manager, fakeFreeze, a.sender, a.reads)
	server := httptest.NewUnstartedServer(handler)
	server.Config = newHTTPServer(handler)
	// Short server timeouts prove the stream outlives them.
	server.Config.ReadTimeout, server.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	server.Start()
	defer server.Close()

	req, _ := http.NewRequestWithContext(context.Background(), "GET", server.URL+"/api/events", nil)
	req.Host = apiAddress
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("events: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(res.Body)
	if first, _ := reader.ReadString('\n'); first != `{"type":"state","state":"online","connected":true}`+"\n" {
		t.Fatalf("first event: %q", first)
	}
	time.Sleep(500 * time.Millisecond)
	hub.Publish(MessageEvent{Type: "message", ChatJID: adaPN.String(), ID: "M1", Timestamp: t0})
	if line, err := reader.ReadString('\n'); err != nil || !strings.Contains(line, `"id":"M1"`) {
		t.Fatalf("event after the server timeouts: %q %v", line, err)
	}
	hub.Close()
	if _, err := reader.ReadString('\n'); err == nil {
		t.Fatal("stream still open after the hub closed")
	}
}

func TestAPIEventStreamUnavailable(t *testing.T) {
	a := newAPITest(t) // no hub configured
	if rec := a.request("GET", "/api/events", ""); rec.Code != http.StatusServiceUnavailable || errorCode(t, rec) != "offline" {
		t.Fatalf("events without a hub: %d %s", rec.Code, rec.Body)
	}
}

func TestEventStreamDoesNotDelayShutdown(t *testing.T) {
	a := newAPITest(t)
	hub := NewEventHub()
	token := make([]byte, 32)
	for i := range token {
		token[i] = byte(i + 1)
	}
	handler := NewAPI(APIConfig{Token: token, Events: hub}, a.manager, fakeFreeze, a.sender, a.reads)
	l, err := listenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	context.AfterFunc(ctx, hub.Close) // as runBridge does
	done := make(chan error, 1)
	go func() { done <- RunHTTP(ctx, l, handler) }()

	req, _ := http.NewRequest("GET", "http://"+l.Addr().String()+"/api/events", nil)
	req.Host = apiAddress
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	if line, _ := reader.ReadString('\n'); !strings.Contains(line, `"type":"state"`) {
		t.Fatalf("stream not open: %q", line)
	}
	start := time.Now()
	cancel()
	// The stream itself must end, not only the listener.
	eof := make(chan error, 1)
	go func() { _, err := reader.ReadString('\n'); eof <- err }()
	select {
	case err := <-eof:
		if err == nil || time.Since(start) > 2*time.Second {
			t.Fatalf("stream after cancellation: %v after %s", err, time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event stream stayed open after the bridge stopped")
	}
	select {
	case err := <-done:
		if err != nil || time.Since(start) > 2*time.Second {
			t.Fatalf("RunHTTP: %v after %s", err, time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunHTTP did not stop")
	}
}
