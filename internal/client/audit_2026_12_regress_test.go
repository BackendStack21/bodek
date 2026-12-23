package client

import (
	"net/http"
	"testing"
	"time"

	ws "golang.org/x/net/websocket"
)

func TestReadLoopCloseCompletesPromptly(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/ws", ws.Handler(func(c *ws.Conn) {
		var buf [64]byte
		for {
			if _, err := c.Read(buf[:]); err != nil {
				return
			}
		}
	}))
	cl, _ := newTestServer(t, mux)

	done := make(chan struct{})
	go func() {
		_ = cl.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not complete promptly")
	}

	// readLoop must exit and close Events promptly (optionally delivering EventDisconnected).
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-cl.Events:
			if !ok {
				return
			}
			if ev.Type != EventDisconnected {
				t.Fatalf("unexpected event after Close: %q", ev.Type)
			}
		case <-deadline:
			t.Fatal("readLoop did not exit and close Events promptly")
		}
	}
}
