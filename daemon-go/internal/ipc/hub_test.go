package ipc

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
)

// TestHubLogFloodKeepsState: a log flood far past every buffer must not evict
// a state event broadcast in the middle of it — logs queue separately — and
// the overflow is dropped silently (each subscriber's log queue holds at
// most logBuffer lines).
func TestHubLogFloodKeepsState(t *testing.T) {
	hub := NewHub(func() api.Event { return api.Event{Event: api.EventState} })
	events, logs, cancel := hub.subscribe()
	defer cancel()

	for i := range 3 * logBuffer {
		hub.Broadcast(api.Event{Event: api.EventLog, Seq: uint64(i + 1), Level: "debug", Message: "flood"})
		if i == logBuffer+10 {
			hub.Broadcast(api.Event{Event: api.EventState})
		}
	}
	for range 2 * eventBuffer {
		hub.Broadcast(api.Event{Event: api.EventLog, Message: "more flood"})
	}

	select {
	case ev := <-events:
		if ev.Event != api.EventState {
			t.Fatalf("event queue head = %q, want state", ev.Event)
		}
	default:
		t.Fatal("the state event was evicted by the log flood")
	}
	if n := len(logs); n != logBuffer {
		t.Fatalf("log queue holds %d lines, want it capped at %d", n, logBuffer)
	}
	if first := <-logs; first.Seq != 1 {
		t.Fatalf("first queued log seq = %d, want 1 (later lines are the ones dropped)", first.Seq)
	}
}

// TestServerErrorLog: a request frame that cannot be decoded reaches
// ErrorLog; a connection closed before any byte does not.
func TestServerErrorLog(t *testing.T) {
	got := make(chan error, 4)
	srv := NewServer(HandlerFunc(func(api.Request) api.Response { return api.Response{Status: api.StatusOk} }),
		NewHub(func() api.Event { return api.Event{Event: api.EventState} }))
	srv.ErrorLog = func(err error) { got <- err }

	a, b := net.Pipe()
	go srv.handleConn(a)
	b.Close() // clean close: no line

	a, b = net.Pipe()
	go srv.handleConn(a)
	if _, err := b.Write([]byte{0, 0, 0, 3, 'x', 'y', 'z'}); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, b)
	b.Close()

	select {
	case err := <-got:
		if errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "decode") {
			t.Fatalf("ErrorLog got %v, want the decode failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ErrorLog was not called for a garbage frame")
	}
	select {
	case err := <-got:
		t.Fatalf("unexpected second ErrorLog call: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}
