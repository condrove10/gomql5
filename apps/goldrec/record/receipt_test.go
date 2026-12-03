package record

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/protocol"
)

func TestQueuedTickKeepsTransportReceiptTime(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "tok", Logger: quiet(), PingInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	r, err := New(Config{Store: st, Log: quiet(), Server: srv, HealthEvery: 10 * time.Millisecond, ResyncQuiet: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ea := mt5test.New("tok")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	subscribed := make(chan struct{}, 8)
	var selects atomic.Int32
	ea.Handlers["account_info"] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"login": 7, "server": "Broker-Live"}, nil
	}
	ea.Handlers["terminal_info"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{"connected": true}, nil }
	ea.Handlers["symbol_select"] = func(map[string]any) (any, *protocol.Error) {
		if selects.Add(1) == 2 {
			entered <- struct{}{}
			<-release
		}
		return true, nil
	}
	ea.Handlers["symbol_info"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{"name": "XAUUSD"}, nil }
	ea.Handlers["symbol_info_tick"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{}, nil }
	ea.Handlers["subscribe_ticks"] = func(map[string]any) (any, *protocol.Error) { subscribed <- struct{}{}; return true, nil }
	if err := ea.Dial(srv.Addr().String()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.serveTerminal(ctx, term) }()
	// Always release the fake RPC before closing its connection, even if an
	// assertion fails, so Windows cleanup cannot leave a serving goroutine.
	released := false
	defer func() {
		if !released {
			close(release)
		}
		cancel()
		term.Close()
		ea.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}()
	recvOrFail(t, subscribed)
	recvOrFail(t, entered)
	sentAt := time.Now().UTC()
	if err := ea.SendEvent("tick", map[string]any{"symbol": "XAUUSD", "time_msc": sentAt.UnixMilli(), "bid": 4000, "ask": 4001}); err != nil {
		t.Fatal(err)
	}
	// Observe the tick in the transport queue while the recorder is still
	// blocked inside resync; this avoids relying on scheduling sleeps.
	waitUntil(t, "the queued tick", func() bool { return len(term.Ticks()) == 1 })
	releasedAt := time.Now().UTC()
	close(release)
	released = true
	waitUntil(t, "the stored tick", func() bool { return r.Snapshot().Ticks == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Signal the cleanup that serveTerminal has already finished.
	done <- nil
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "prices.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var p PriceRecord
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.ReceivedAt.Before(sentAt) || !p.ReceivedAt.Before(releasedAt) {
		t.Fatalf("received_at=%s, want transport arrival between send=%s and resync release=%s", p.ReceivedAt, sentAt, releasedAt)
	}
}

// A tick queued while a resync is blocked carries a receipt time from before
// the resync ended. Consuming it must not move the no_ticks quiet clock back
// to that time, or the next no_ticks resync fires well before ResyncQuiet of
// silence has passed.
func TestQueuedTickDoesNotRewindQuietClock(t *testing.T) {
	const quietFor = 500 * time.Millisecond
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv, err := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "tok", Logger: quiet(), PingInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	r, err := New(Config{Store: st, Log: quiet(), Server: srv, HealthEvery: 10 * time.Millisecond, ResyncQuiet: quietFor})
	if err != nil {
		t.Fatal(err)
	}
	ea := mt5test.New("tok")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	subscribed := make(chan struct{}, 8)
	var selects atomic.Int32
	var nextResyncAt atomic.Int64 // UnixNano of the select after the blocked one
	ea.Handlers["account_info"] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"login": 7, "server": "Broker-Live"}, nil
	}
	ea.Handlers["terminal_info"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{"connected": true}, nil }
	ea.Handlers["symbol_select"] = func(map[string]any) (any, *protocol.Error) {
		switch selects.Add(1) {
		case 2:
			entered <- struct{}{}
			<-release
		case 3:
			nextResyncAt.Store(time.Now().UnixNano())
		}
		return true, nil
	}
	ea.Handlers["symbol_info"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{"name": "XAUUSD"}, nil }
	ea.Handlers["symbol_info_tick"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{}, nil }
	ea.Handlers["subscribe_ticks"] = func(map[string]any) (any, *protocol.Error) { subscribed <- struct{}{}; return true, nil }
	if err := ea.Dial(srv.Addr().String()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.serveTerminal(ctx, term) }()
	released := false
	defer func() {
		if !released {
			close(release)
		}
		cancel()
		term.Close()
		ea.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}()
	recvOrFail(t, subscribed)
	recvOrFail(t, entered)
	if err := ea.SendEvent("tick", map[string]any{"symbol": "XAUUSD", "time_msc": time.Now().UnixMilli(), "bid": 4000, "ask": 4001}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the queued tick", func() bool { return len(term.Ticks()) == 1 })
	// Keep the resync blocked until the queued tick's receipt time is a full
	// ResyncQuiet old: a quiet clock rewound to it is then already expired.
	time.Sleep(quietFor)
	close(release)
	released = true
	waitUntil(t, "the stored tick", func() bool { return r.Snapshot().Ticks == 1 })
	// The tick was consumed (and the quiet clock reset) no later than now.
	storedSeen := time.Now()
	waitUntil(t, "the next no_ticks resync", func() bool { return nextResyncAt.Load() != 0 })
	if gap := time.Unix(0, nextResyncAt.Load()).Sub(storedSeen); gap < quietFor/2 {
		t.Fatalf("next no_ticks resync %s after the queued tick was stored, want about ResyncQuiet=%s", gap, quietFor)
	}
}
