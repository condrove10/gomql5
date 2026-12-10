package mt5

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/condrove10/gomql5/protocol"
)

// countLink counts round trips and fails each one as timed out.
type countLink struct{ n atomic.Int32 }

func (l *countLink) RoundTrip(context.Context, []byte) ([]byte, error) {
	l.n.Add(1)
	return nil, context.DeadlineExceeded
}
func (l *countLink) RemoteAddr() net.Addr { return &net.UnixAddr{Name: "count", Net: "count"} }
func (l *countLink) Close() error         { return nil }

// A call whose deadline has passed, but whose context has not reported it
// yet, is not sent over a Link either.
func TestLinkCallPastDeadlineNotSent(t *testing.T) {
	l := &countLink{}
	term, _ := NewLinkTerminal(l, protocol.Hello{}, Config{RequestTimeout: time.Minute, PingInterval: -1})
	defer term.Close()
	ctx := lagCtx{context.Background(), time.Now().Add(-time.Millisecond)}
	if err := term.Call(ctx, "ping", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
	if n := l.n.Load(); n != 0 {
		t.Fatalf("expired call was sent (%d round trips)", n)
	}
	if err := term.Err(); err != nil {
		t.Fatalf("terminal failed: %v", err)
	}
}
