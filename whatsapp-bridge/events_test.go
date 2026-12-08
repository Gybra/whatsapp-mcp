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
	var subs []<-chan []byte
	for range maxEventSubscribers {
		lines, _, err := hub.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		subs = append(subs, lines)
	}
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrBusy) {
		t.Fatalf("subscriber over the limit: %v", err)
	}

	// A subscriber that stops reading is disconnected instead of blocking the others.
	for range eventBuffer + 1 {
		hub.Publish(StateEvent{Type: "state", State: "online", Connected: true})
	}
	for _, lines := range subs {
		count := 0
		for range lines {
			count++
		}
		if count != eventBuffer {
			t.Fatalf("slow subscriber got %d buffered events before being dropped", count)
		}
	}
	lines, unsubscribe, err := hub.Subscribe()
	if err != nil {
		t.Fatalf("dropped subscribers still count: %v", err)
	}
	unsubscribe()
	unsubscribe() // idempotent
	if _, ok := <-lines; ok {
		t.Fatal("unsubscribed channel still open")
	}

	hub.Close()
	if _, _, err := hub.Subscribe(); !errors.Is(err, ErrClosed) {
		t.Fatalf("subscribe after close: %v", err)
	}
	var nilHub *EventHub
	nilHub.Publish(StateEvent{}) // must not panic
}

func TestRuntimeAnnouncesLiveMessagesAndStates(t *testing.T) {
	runtime, _ := newTestRuntime(t, nil)
	hub := NewEventHub()
	runtime.cfg.Events = hub
	lines, unsubscribe, err := hub.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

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
	if line, _ := bufio.NewReader(res.Body).ReadString('\n'); !strings.Contains(line, `"type":"state"`) {
		t.Fatalf("stream not open: %q", line)
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil || time.Since(start) > 2*time.Second {
			t.Fatalf("RunHTTP: %v after %s", err, time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunHTTP did not stop")
	}
}
