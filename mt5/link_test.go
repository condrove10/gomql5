package mt5_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/protocol"
)

// scriptLink is an mt5.Link whose RoundTrip is a test function.
type scriptLink struct {
	rt      func(ctx context.Context, req []byte) ([]byte, error)
	onClose func() // optional, runs inside Close
	closes  atomic.Int32
}

func (l *scriptLink) RoundTrip(ctx context.Context, req []byte) ([]byte, error) {
	return l.rt(ctx, req)
}
func (l *scriptLink) RemoteAddr() net.Addr { return &net.UnixAddr{Name: "script", Net: "script"} }
func (l *scriptLink) Close() error {
	l.closes.Add(1)
	if l.onClose != nil {
		l.onClose()
	}
	return nil
}

// echoOK answers every request with ok:true and result true, echoing the id.
func echoOK(_ context.Context, req []byte) ([]byte, error) {
	var r struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(req, &r); err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, `{"type":"res","id":%d,"ok":true,"result":true}`, r.ID), nil
}

func linkTerminal(t *testing.T, l *scriptLink, cfg mt5.Config) (*mt5.Terminal, *mt5.LinkFeed) {
	t.Helper()
	if cfg.PingInterval == 0 {
		cfg.PingInterval = -1
	}
	term, feed := mt5.NewLinkTerminal(l, protocol.Hello{Type: protocol.TypeHello, Proto: 1, Token: "x", Login: 7}, cfg)
	t.Cleanup(func() { term.Close() })
	return term, feed
}

func TestLinkCallAndHello(t *testing.T) {
	l := &scriptLink{rt: echoOK}
	term, _ := linkTerminal(t, l, mt5.Config{})
	var ok bool
	if err := term.Call(context.Background(), "x", map[string]any{"a": 1}, &ok); err != nil || !ok {
		t.Fatalf("Call = %v, %v", ok, err)
	}
	if h := term.Hello(); h.Token != "" || h.Login != 7 {
		t.Fatalf("hello %+v", h)
	}
	if term.RemoteAddr().String() != "script" {
		t.Fatalf("RemoteAddr %v", term.RemoteAddr())
	}
}

func TestLinkRequestsStayFlat(t *testing.T) {
	l := &scriptLink{rt: echoOK}
	term, _ := linkTerminal(t, l, mt5.Config{})
	if err := term.Call(context.Background(), "x", map[string]any{"nested": map[string]any{}}, nil); err == nil {
		t.Fatal("nested param sent over a Link")
	}
}

func TestLinkCloseFailsInFlightCall(t *testing.T) {
	started := make(chan struct{})
	l := &scriptLink{rt: func(ctx context.Context, _ []byte) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	term, feed := linkTerminal(t, l, mt5.Config{RequestTimeout: time.Minute})
	errc := make(chan error, 1)
	go func() { errc <- term.Call(context.Background(), "x", nil, nil) }()
	<-started
	feed.Close(nil)
	select {
	case err := <-errc:
		if !errors.Is(err, mt5.ErrClosed) {
			t.Fatalf("in-flight call: %v, want ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight call not released by Close")
	}
	<-term.Done()
	if _, ok := <-term.Ticks(); ok {
		t.Fatal("Ticks() open after close")
	}
	if n := l.closes.Load(); n != 1 {
		t.Fatalf("Link.Close called %d times", n)
	}
	if err := term.Call(context.Background(), "x", nil, nil); !errors.Is(err, mt5.ErrClosed) {
		t.Fatalf("call after close: %v", err)
	}
}

// A Terminal that closes cancels the calls in flight first, then calls
// Link.Close, then closes Done(). A call released in that window must still
// return why the Terminal closed, not its own cancellation. Link.Close here
// waits for the call to return, which holds the Terminal in that window.
func TestLinkCloseFailsInFlightCallBeforeDone(t *testing.T) {
	started := make(chan struct{})
	errc := make(chan error, 1)
	var got error
	l := &scriptLink{rt: func(ctx context.Context, _ []byte) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	l.onClose = func() {
		select {
		case got = <-errc:
		case <-time.After(5 * time.Second):
		}
	}
	term, feed := linkTerminal(t, l, mt5.Config{RequestTimeout: time.Minute})
	go func() { errc <- term.Call(context.Background(), "x", nil, nil) }()
	<-started
	feed.Close(nil)
	if got == nil {
		t.Fatal("in-flight call did not return while the Terminal was closing")
	}
	if !errors.Is(got, mt5.ErrClosed) {
		t.Fatalf("in-flight call released by Close: %v, want ErrClosed", got)
	}
}

func TestLinkErrClosedClosesTerminal(t *testing.T) {
	l := &scriptLink{rt: func(context.Context, []byte) ([]byte, error) {
		return nil, fmt.Errorf("%w: peer gone", mt5.ErrClosed)
	}}
	term, _ := linkTerminal(t, l, mt5.Config{})
	if err := term.Call(context.Background(), "x", nil, nil); !errors.Is(err, mt5.ErrClosed) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-term.Done():
	default:
		t.Fatal("terminal still open")
	}
	if !errors.Is(term.Err(), mt5.ErrClosed) {
		t.Fatalf("Err() = %v", term.Err())
	}
}

func TestLinkOtherErrorKeepsTerminal(t *testing.T) {
	boom := errors.New("boom")
	l := &scriptLink{rt: func(context.Context, []byte) ([]byte, error) { return nil, boom }}
	term, _ := linkTerminal(t, l, mt5.Config{})
	if err := term.Call(context.Background(), "x", nil, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-term.Done():
		t.Fatalf("terminal closed: %v", term.Err())
	default:
	}
}

func TestLinkResponseMustMatchRequest(t *testing.T) {
	l := &scriptLink{rt: func(context.Context, []byte) ([]byte, error) {
		return []byte(`{"type":"res","id":999999999,"ok":true,"result":1}`), nil
	}}
	term, _ := linkTerminal(t, l, mt5.Config{})
	if err := term.Call(context.Background(), "x", nil, nil); err == nil {
		t.Fatal("response with a foreign id accepted")
	}
}

func TestLinkExpiredCallNotSent(t *testing.T) {
	var sent atomic.Int32
	l := &scriptLink{rt: func(ctx context.Context, req []byte) ([]byte, error) { sent.Add(1); return echoOK(ctx, req) }}
	term, _ := linkTerminal(t, l, mt5.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := term.Call(ctx, "x", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if sent.Load() != 0 {
		t.Fatal("cancelled call was sent")
	}
}

func TestLinkRequestIDsUniqueAcrossTerminals(t *testing.T) {
	ids := make(chan uint64, 2)
	rt := func(ctx context.Context, req []byte) ([]byte, error) {
		var r struct {
			ID uint64 `json:"id"`
		}
		_ = json.Unmarshal(req, &r)
		ids <- r.ID
		return echoOK(ctx, req)
	}
	a, _ := linkTerminal(t, &scriptLink{rt: rt}, mt5.Config{})
	b, _ := linkTerminal(t, &scriptLink{rt: rt}, mt5.Config{})
	for _, term := range []*mt5.Terminal{a, b} {
		if err := term.Call(context.Background(), "x", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if x, y := <-ids, <-ids; x == y {
		t.Fatalf("two Link terminals both used request id %d", x)
	}
}

func TestLinkEvents(t *testing.T) {
	term, feed := linkTerminal(t, &scriptLink{rt: echoOK}, mt5.Config{TickBuffer: 1})
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tick := []byte(`{"type":"event","event":"tick","data":{"symbol":"EURUSD","bid":1.5,"time_msc":42}}`)
	feed.Event(tick, at)
	feed.Event(tick, at) // buffer full: dropped
	feed.Event([]byte(`{"type":"res","id":1}`), at)
	feed.Event([]byte(`not json`), at)
	tk := <-term.Ticks()
	if tk.Symbol != "EURUSD" || tk.Bid != 1.5 || tk.TimeMsc != 42 || !tk.ReceivedAt.Equal(at) {
		t.Fatalf("tick %+v", tk)
	}
	if term.DroppedTicks() != 1 {
		t.Fatalf("DroppedTicks = %d, want 1", term.DroppedTicks())
	}
}

func TestLinkEventAfterCloseIsDropped(t *testing.T) {
	term, feed := linkTerminal(t, &scriptLink{rt: echoOK}, mt5.Config{})
	feed.Close(nil)
	<-term.Done()
	// Must not panic (send on the closed Ticks channel).
	feed.Event([]byte(`{"type":"event","event":"tick","data":{"symbol":"EURUSD"}}`), time.Now())
}
