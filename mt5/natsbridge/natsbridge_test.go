package natsbridge_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

const node = "12345"

// runNATS starts an embedded nats-server on a random local port.
// maxPayload 0 keeps the server default (1 MB).
func runNATS(t *testing.T, maxPayload int32) string {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, MaxPayload: maxPayload})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	return ns.ClientURL()
}

func dial(t *testing.T, url string) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func newServer(t *testing.T, url string, cfg natsbridge.Config) *natsbridge.Server {
	t.Helper()
	srv, err := natsbridge.NewServer(dial(t, url), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

func connectEA(t *testing.T, url string, ea *mt5test.NATSFakeEA) {
	t.Helper()
	if err := ea.Connect(url); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ea.Close() })
}

func accept(t *testing.T, srv *natsbridge.Server) *mt5.Terminal {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { term.Close() })
	return term
}

// setup: NATS server, Go side, then the EA (its connect hello is the one accepted).
func setup(t *testing.T, cfg natsbridge.Config, ea *mt5test.NATSFakeEA) (string, *natsbridge.Server, *mt5.Terminal) {
	t.Helper()
	url := runNATS(t, 0)
	srv := newServer(t, url, cfg)
	connectEA(t, url, ea)
	return url, srv, accept(t, srv)
}

func waitDone(t *testing.T, term *mt5.Terminal, within time.Duration) {
	t.Helper()
	select {
	case <-term.Done():
	case <-time.After(within):
		t.Fatalf("terminal still open after %v", within)
	}
	if !errors.Is(term.Err(), mt5.ErrClosed) {
		t.Fatalf("Err() = %v, want ErrClosed", term.Err())
	}
}

func assertOpen(t *testing.T, term *mt5.Terminal) {
	t.Helper()
	select {
	case <-term.Done():
		t.Fatalf("terminal closed: %v", term.Err())
	default:
	}
}

func TestHelloAccept(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, _, term := setup(t, natsbridge.Config{}, ea)
	h := term.Hello()
	if h.Node != node || h.Session != ea.Hello.Session || h.Transport != "nats-tcp" || h.Login != 12345 || h.Token != "" {
		t.Fatalf("unexpected hello %+v", h)
	}
	if got, want := term.RemoteAddr().String(), "nats:"+node+"/"+ea.Hello.Session; got != want {
		t.Fatalf("RemoteAddr = %q, want %q", got, want)
	}
	if term.RemoteAddr().Network() != "nats" {
		t.Fatalf("Network = %q", term.RemoteAddr().Network())
	}
}

func TestHelloRejected(t *testing.T) {
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{})
	for name, mut := range map[string]func(*protocol.Hello){
		"proto": func(h *protocol.Hello) { h.Proto = 99 },
		"type":  func(h *protocol.Hello) { h.Type = "event" },
		"node":  func(h *protocol.Hello) { h.Node = "a.b" },
		// Published on gomql5.hello.hello, which the wildcard does match.
		"reserved node": func(h *protocol.Hello) { h.Node = "hello" },
		"no-session":    func(h *protocol.Hello) { h.Session = "" },
	} {
		ea := mt5test.NewNATS(node)
		mut(&ea.Hello)
		connectEA(t, url, ea)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		term, err := srv.Accept(ctx)
		cancel()
		if err == nil {
			t.Fatalf("%s: bad hello accepted: %+v", name, term.Hello())
		}
	}
}

func TestCallRoundTrip(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) {
		return map[string]any{"symbol": p["symbol"], "n": p["n"]}, nil
	}
	_, _, term := setup(t, natsbridge.Config{}, ea)
	var out struct {
		Symbol string `json:"symbol"`
		N      int    `json:"n"`
	}
	if err := term.Call(context.Background(), "echo", map[string]any{"symbol": "EURUSD", "n": 7}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Symbol != "EURUSD" || out.N != 7 {
		t.Fatalf("got %+v", out)
	}
	reqs := ea.Requests()
	if len(reqs) != 1 || reqs[0]["method"] != "echo" || reqs[0]["id"] == nil {
		t.Fatalf("requests %v", reqs)
	}
}

func TestErrorResponse(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, _, term := setup(t, natsbridge.Config{}, ea)
	err := term.Call(context.Background(), "nope", nil, nil)
	var perr *protocol.Error
	if !errors.As(err, &perr) || perr.Code != protocol.ErrCodeUnsupported {
		t.Fatalf("err = %v, want *protocol.Error -7", err)
	}
	assertOpen(t, term)
}

func TestConcurrentCallsUniqueIDs(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) { return p["n"], nil }
	_, _, term := setup(t, natsbridge.Config{}, ea)
	var wg sync.WaitGroup
	errs := make(chan error, 50)
	for i := range 50 {
		wg.Go(func() {
			var n int
			if err := term.Call(context.Background(), "echo", map[string]any{"n": i}, &n); err != nil {
				errs <- err
			} else if n != i {
				errs <- errors.New("mismatched response")
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	seen := map[float64]bool{}
	for _, r := range ea.Requests() {
		id := r["id"].(float64)
		if seen[id] {
			t.Fatalf("duplicate id %v", id)
		}
		seen[id] = true
	}
}

func TestSymbolInfoTick(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.Handlers[mt5.MethodSymbolInfoTick] = func(p map[string]any) (any, *protocol.Error) {
		if p["symbol"] != "EURUSD" {
			return nil, &protocol.Error{Code: protocol.ErrCodeNotFound, Message: "no symbol"}
		}
		return json.RawMessage(`{"time":1700000000,"bid":1.1,"ask":1.2,"last":0,"volume":0,"time_msc":1700000000123,"flags":6,"volume_real":0}`), nil
	}
	_, _, term := setup(t, natsbridge.Config{}, ea)
	tk, err := term.SymbolInfoTick(context.Background(), "EURUSD")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Bid != 1.1 || tk.Ask != 1.2 || tk.TimeMsc != 1700000000123 || tk.Flags != 6 || !tk.ReceivedAt.IsZero() {
		t.Fatalf("bad tick %+v", tk)
	}
}

func TestRequestTimeout(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.Handlers["slow"] = func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }
	_, _, term := setup(t, natsbridge.Config{Config: mt5.Config{RequestTimeout: 100 * time.Millisecond}}, ea)
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- term.Call(context.Background(), "slow", nil, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("timeout took %v", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Call ignored RequestTimeout")
	}
	assertOpen(t, term)
}

func TestTicks(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) { return true, nil }
	_, _, term := setup(t, natsbridge.Config{}, ea)
	if err := term.SubscribeTicks(context.Background(), "EURUSD"); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time": 1700000000, "bid": 1.1, "ask": 1.2, "time_msc": 1700000000123, "flags": 6}); err != nil {
		t.Fatal(err)
	}
	select {
	case tk := <-term.Ticks():
		if tk.Symbol != "EURUSD" || tk.Bid != 1.1 || tk.Ask != 1.2 || tk.TimeMsc != 1700000000123 {
			t.Fatalf("bad tick %+v", tk)
		}
		if tk.ReceivedAt.Before(before) || tk.ReceivedAt.After(time.Now().UTC()) || tk.ReceivedAt.Location() != time.UTC {
			t.Fatalf("ReceivedAt %v not set at receipt (sent after %v)", tk.ReceivedAt, before)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no tick")
	}
}

func TestTickOverflowDropsNotBlocks(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, _, term := setup(t, natsbridge.Config{Config: mt5.Config{TickBuffer: 1}}, ea)
	for i := range 5 {
		if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": i}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for term.DroppedTicks() != 4 {
		if time.Now().After(deadline) {
			t.Fatalf("DroppedTicks = %d, want 4", term.DroppedTicks())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tk := <-term.Ticks(); tk.TimeMsc != 0 {
		t.Fatalf("kept tick %+v, want the first", tk)
	}
	// The event path did not block: calls still work.
	if _, err := term.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTicksClosedWithTerminal(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, _, term := setup(t, natsbridge.Config{}, ea)
	term.Close()
	select {
	case _, ok := <-term.Ticks():
		if ok {
			t.Fatal("tick after close")
		}
	case <-time.After(time.Second):
		t.Fatal("Ticks() not closed")
	}
	// Events after close are dropped, not sent on the closed channel.
	if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD"}); err != nil {
		t.Fatal(err)
	}
	if err := ea.Flush(); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverFindsRunningEA(t *testing.T) {
	url := runNATS(t, 0)
	ea := mt5test.NewNATS(node) // no periodic hello: only discover can reveal it
	connectEA(t, url, ea)
	srv := newServer(t, url, natsbridge.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatalf("running EA not discovered: %v", err)
	}
	defer term.Close()
	if term.Hello().Session != ea.Hello.Session {
		t.Fatalf("hello %+v", term.Hello())
	}
}

func TestNewSessionReplacesOld(t *testing.T) {
	ea1 := mt5test.NewNATS(node)
	url, srv, term1 := setup(t, natsbridge.Config{}, ea1)
	ea2 := mt5test.NewNATS(node)
	connectEA(t, url, ea2)
	term2 := accept(t, srv)
	if term2.Hello().Session != ea2.Hello.Session {
		t.Fatalf("accepted %+v", term2.Hello())
	}
	// The old Terminal closes before the new one is offered.
	select {
	case <-term1.Done():
	default:
		t.Fatal("new session offered by Accept while the replaced Terminal is still open")
	}
	waitDone(t, term1, time.Second)
	if err := term1.Call(context.Background(), "ping", nil, nil); !errors.Is(err, mt5.ErrClosed) {
		t.Fatalf("call on replaced terminal: %v", err)
	}
	if _, err := term2.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A repeated hello of the current session is a heartbeat, not a new Terminal.
	if err := ea2.PublishHello(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if extra, err := srv.Accept(ctx); err == nil {
		t.Fatalf("heartbeat created a terminal: %+v", extra.Hello())
	}
	assertOpen(t, term2)
}

func TestHeartbeatTimeout(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 50 * time.Millisecond
	url, _, term := setup(t, natsbridge.Config{HeartbeatTimeout: 300 * time.Millisecond}, ea)
	// > 2 x timeout of the EA's own heartbeats: hellos must keep it open.
	waitHellos(t, url, ea.Hello.Session, 13, 5*time.Second)
	assertOpen(t, term)
	ea.StopHeartbeat()
	waitDone(t, term, 2*time.Second)
}

func TestBye(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, srv, term := setup(t, natsbridge.Config{}, ea)
	if err := ea.Bye(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term, time.Second)
	// A late hello from the session that said bye does not revive it.
	if err := ea.PublishHello(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if extra, err := srv.Accept(ctx); err == nil {
		t.Fatalf("session revived after bye: %+v", extra.Hello())
	}
}

func TestNoRespondersClosesTerminal(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, _, term := setup(t, natsbridge.Config{Config: mt5.Config{RequestTimeout: 5 * time.Second}}, ea)
	if err := ea.StopServing(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := term.Ping(context.Background())
	if !errors.Is(err, mt5.ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("no responders took %v, want at once", d)
	}
	waitDone(t, term, time.Second)
}

func TestLargePayload(t *testing.T) {
	big := strings.Repeat("x", 3<<20) // 3 MiB > nats-server's 1 MB default
	handler := func(map[string]any) (any, *protocol.Error) { return big, nil }

	t.Run("raised max_payload", func(t *testing.T) {
		url := runNATS(t, 32<<20)
		srv := newServer(t, url, natsbridge.Config{})
		ea := mt5test.NewNATS(node)
		ea.Handlers["big"] = handler
		connectEA(t, url, ea)
		term := accept(t, srv)
		var got string
		if err := term.Call(context.Background(), "big", nil, &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(big) {
			t.Fatalf("got %d bytes, want %d", len(got), len(big))
		}
	})
	t.Run("default max_payload", func(t *testing.T) {
		url := runNATS(t, 0)
		srv := newServer(t, url, natsbridge.Config{})
		ea := mt5test.NewNATS(node)
		ea.Handlers["big"] = handler
		connectEA(t, url, ea)
		term := accept(t, srv)
		// The EA cannot publish the response and answers with an error
		// instead (GoBridge.mq5 NatsRpc), well before the deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var perr *protocol.Error
		if err := term.Call(ctx, "big", nil, nil); !errors.As(err, &perr) || perr.Code != protocol.ErrCodeFail || !strings.Contains(perr.Message, "response too large") {
			t.Fatalf("err = %v, want *protocol.Error code -1 \"response too large: ...\"", err)
		}
	})
	t.Run("MaxFrame", func(t *testing.T) {
		url := runNATS(t, 32<<20)
		srv := newServer(t, url, natsbridge.Config{Config: mt5.Config{MaxFrame: 1 << 20}})
		ea := mt5test.NewNATS(node)
		ea.Handlers["big"] = handler
		connectEA(t, url, ea)
		term := accept(t, srv)
		if err := term.Call(context.Background(), "big", nil, nil); !errors.Is(err, protocol.ErrFrameTooLarge) {
			t.Fatalf("err = %v, want ErrFrameTooLarge", err)
		}
	})
}

func TestServerClose(t *testing.T) {
	ea := mt5test.NewNATS(node)
	_, srv, term := setup(t, natsbridge.Config{}, ea)
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term, time.Second)
	if _, err := srv.Accept(context.Background()); !errors.Is(err, mt5.ErrServerClosed) {
		t.Fatalf("Accept after Close: %v", err)
	}
}

func TestSubjects(t *testing.T) {
	if got := natsbridge.RPCSubject("n1"); got != "gomql5.n1.rpc" {
		t.Fatal(got)
	}
	if got := natsbridge.EventSubject("n1", "tick"); got != "gomql5.n1.evt.tick" {
		t.Fatal(got)
	}
}
