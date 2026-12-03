package mt5

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/condrove10/gomql5/protocol"
)

func TestCallCancelsWhileWaitingForWriter(t *testing.T) {
	term := &Terminal{
		cfg:       Config{RequestTimeout: time.Second},
		pending:   make(map[uint64]chan *protocol.Envelope),
		writeGate: make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	term.writeGate <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- term.Call(ctx, "order_send", nil, nil) }()
	deadline := time.Now().Add(time.Second)
	for {
		term.mu.Lock()
		registered := len(term.pending) == 1
		term.mu.Unlock()
		if registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("call did not register")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not stop while writer was unavailable")
	}
	term.mu.Lock()
	defer term.mu.Unlock()
	if len(term.pending) != 0 {
		t.Fatalf("leaked %d pending requests", len(term.pending))
	}
}
